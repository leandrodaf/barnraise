// Package checks implements ports.CheckRunner: it runs a check locally,
// hands it to an external plugin, or dispatches it to another machine, to
// GitHub Actions or to a webhook and reports it as pending. Local runs
// retry flaky failures on the branch and on main (domain.FlakyVerdict) and
// keep the full log next to a short summary for the agent.
package checks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/leandrodaf/barnraise/internal/adapters/out/execx"
	"github.com/leandrodaf/barnraise/internal/adapters/out/outfilter"
	"github.com/leandrodaf/barnraise/internal/adapters/out/webhook"
	"github.com/leandrodaf/barnraise/internal/domain"
	"github.com/leandrodaf/barnraise/internal/ports"
)

// Options configures the runner. Callbacks left nil make the matching
// runs_on kind return an error.
type Options struct {
	// Exec runs local commands (default execx.New()).
	Exec ports.Exec
	// LogDir receives the full log of every local run (default: temp dir).
	LogDir string
	// Blobs, when set, also stores each kept log and fills LogHash.
	Blobs ports.BlobStore
	// MainDir returns a checkout of main to tell a failure of the item from
	// one main has too ("" = none), and what to call once done with it.
	MainDir func(spec ports.CheckSpec) (string, func())
	// MainHead is main's commit now, "" when unknown: runs of one check on
	// one main commit are shared.
	MainHead func() string
	// AreaOf resolves a touched file to its area ("" = no area).
	AreaOf func(file string) string
	// Remote dispatches a check to a machine with the label.
	Remote func(ctx context.Context, label string, spec ports.CheckSpec) error
	// Dispatch starts a GitHub Actions workflow on branch with inputs
	// item, commit and check.
	Dispatch func(ctx context.Context, workflow, branch string, inputs map[string]string) error
	// Plugin runs a check on an external plugin (runs_on: plugin:<name>).
	Plugin func(ctx context.Context, name string, spec ports.CheckSpec) (domain.CheckResult, bool, error)
	// CallbackURL is sent to webhook checks so they can report back.
	CallbackURL string
	// WebhookSecret signs webhook check requests (webhook package scheme).
	WebhookSecret string
	// HTTPClient posts webhook checks (default 30s timeout).
	HTTPClient *http.Client
	// DefaultTimeout applies when Def.Timeout is zero (default 30m).
	DefaultTimeout time.Duration
	// Confine, when set, says how a local run is confined on this machine
	// (its sandbox profile through Landlock or a microVM): the wrapper (nil
	// runs it unconfined) and variables to add (the egress proxy).
	Confine func(spec ports.CheckSpec, dir string, env map[string]string) (*ports.Confine, map[string]string, error)
	// Now and NewID are injectable for tests.
	Now   func() time.Time
	NewID func() string
	// Dependencies is the project's policy for the built-in dependencies
	// check; MainRefs are the refs tried for main when a check comes
	// without its base; Machine names this machine in messages.
	Dependencies domain.DependencyPolicy
	MainRefs     []string
	Machine      string
	// Builtin runs the built-in check kinds (default: dependencies and
	// ast-grep), by runs_on.
	Builtin map[string]Builtin
	// Turns, shared by every project's runner on the machine, bounds the
	// local runs at once (nil = no bound).
	Turns *Turns
}

// Runner implements ports.CheckRunner.
type Runner struct {
	o Options

	mainMu   sync.Mutex
	mainRuns map[string]*mainRun // check and main commit -> its run on main
}

// mainRun is one run of a check on a main commit, shared by the items that
// ask for it while it runs and for mainReuse after.
type mainRun struct {
	done chan struct{}
	out  runOutcome
	ran  bool
	err  error
	at   time.Time
}

// mainReuse is how long a check's result on a main commit is reused.
const mainReuse = 6 * time.Hour

var _ ports.CheckRunner = (*Runner)(nil)

// MaxFlakyRuns caps runs per side (the doc: up to 3 on branch and main).
const MaxFlakyRuns = 3

// NewRunner returns a check runner.
func NewRunner(o Options) *Runner {
	if o.Exec == nil {
		o.Exec = execx.New()
	}
	if o.LogDir == "" {
		o.LogDir = filepath.Join(os.TempDir(), "barnraise-checks")
	}
	if o.HTTPClient == nil {
		o.HTTPClient = &http.Client{Timeout: 30 * time.Second}
	}
	if o.DefaultTimeout <= 0 {
		o.DefaultTimeout = 30 * time.Minute
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.NewID == nil {
		o.NewID = func() string { return fmt.Sprintf("chk-%d", time.Now().UnixNano()) }
	}
	if o.Builtin == nil {
		o.Builtin = defaultBuiltins(o)
	}
	return &Runner{o: o}
}

// Run runs or dispatches spec.
func (r *Runner) Run(ctx context.Context, spec ports.CheckSpec) (domain.CheckResult, bool, error) {
	def := spec.Def
	res := domain.CheckResult{
		ID: r.o.NewID(), ItemID: spec.ItemID, Check: def.Name, Commit: spec.Commit,
		RunsOn: def.RunsOn, At: r.o.Now().UTC(),
	}
	if skip, why := r.outOfScope(spec); skip {
		res.Passed = true
		res.Summary = why
		return res, false, nil
	}
	switch {
	case def.RunsOn == "local" || def.RunsOn == "":
		res.RunsOn = "local"
		err := r.runLocal(ctx, spec, &res)
		return res, false, err
	case strings.HasPrefix(def.RunsOn, "machine:"):
		label := strings.TrimPrefix(def.RunsOn, "machine:")
		if r.o.Remote == nil {
			return res, false, fmt.Errorf("check %s runs on a machine with label %q, but no remote dispatch is configured", def.Name, label)
		}
		if err := r.o.Remote(ctx, label, spec); err != nil {
			return res, false, fmt.Errorf("dispatch check %s to machine %s: %w", def.Name, label, err)
		}
		res.Summary = "dispatched to a machine with label " + label
		return res, true, nil
	case def.RunsOn == "github-actions":
		if r.o.Dispatch == nil {
			return res, false, fmt.Errorf("check %s runs on GitHub Actions, but no workflow dispatch is configured", def.Name)
		}
		inputs := map[string]string{"item": spec.ItemID, "commit": spec.Commit, "check": def.Name}
		if err := r.o.Dispatch(ctx, def.Workflow, spec.Branch, inputs); err != nil {
			return res, false, fmt.Errorf("dispatch workflow %s for check %s: %w", def.Workflow, def.Name, err)
		}
		res.Summary = "dispatched workflow " + def.Workflow + " on " + spec.Branch
		return res, true, nil
	case def.RunsOn == "webhook":
		if err := r.postWebhook(ctx, spec); err != nil {
			return res, false, err
		}
		res.Summary = "sent to " + def.URL
		return res, true, nil
	case strings.HasPrefix(def.RunsOn, "builtin:"):
		err := r.runBuiltin(ctx, spec, &res)
		return res, false, err
	case strings.HasPrefix(def.RunsOn, "plugin:"):
		name := strings.TrimPrefix(def.RunsOn, "plugin:")
		if r.o.Plugin == nil {
			return res, false, fmt.Errorf("check %s runs on plugin %s, but no plugins are configured", def.Name, name)
		}
		out, pending, err := r.o.Plugin(ctx, name, spec)
		if err != nil {
			return res, false, fmt.Errorf("check %s on plugin %s: %w", def.Name, name, err)
		}
		res.Passed, res.Flaky, res.Summary, res.Artifacts = out.Passed, out.Flaky, out.Summary, out.Artifacts
		res.LogPath, res.Duration, res.Criteria = out.LogPath, out.Duration, out.Criteria
		if r.o.Blobs != nil && res.LogPath != "" {
			if f, err := os.Open(res.LogPath); err == nil {
				if h, err := r.o.Blobs.Put(ctx, f); err == nil {
					res.LogHash = h
				}
				f.Close()
			}
		}
		return res, pending, nil
	}
	return res, false, fmt.Errorf("check %s: runs_on %q must be local, github-actions, machine:<label>, webhook, plugin:<name> or builtin:<kind>", def.Name, def.RunsOn)
}

// outOfScope skips a check the change does not concern (see CheckDef.Applies).
func (r *Runner) outOfScope(spec ports.CheckSpec) (bool, string) {
	ok, why := spec.Def.Applies(spec.Touched, spec.Areas, r.o.AreaOf)
	return !ok, why
}

type runOutcome struct {
	passed   bool
	summary  string
	logPath  string
	duration time.Duration
}

func (r *Runner) runLocal(ctx context.Context, spec ports.CheckSpec, res *domain.CheckResult) error {
	def := spec.Def
	if strings.TrimSpace(def.Run) == "" {
		return fmt.Errorf("check %s runs locally but has no command", def.Name)
	}
	runs := 1
	if def.FlakyRetries > 0 {
		runs = min(def.FlakyRetries, MaxFlakyRuns)
	}
	var branch, main []bool
	var last, firstFail, mainOut runOutcome
	var total time.Duration

	prevFail := ""
	var failedRuns []string // each failed branch run's summary, in order
	for i := 0; i < runs; i++ {
		out, err := r.once(ctx, spec, spec.Dir, false, i+1)
		if err != nil {
			return err
		}
		total += out.duration
		branch = append(branch, out.passed)
		if !out.passed {
			failedRuns = append(failedRuns, out.summary)
		}
		last = out
		if !out.passed && firstFail.logPath == "" {
			firstFail = out
		}
		if out.passed || def.FlakyRetries <= 0 {
			break
		}
		// Two failures alike (the same tests, the same messages) are not a
		// flake: running the whole check again would only say it once more.
		sig := failureSignature(out.summary)
		if sig != "" && sig == prevFail {
			break
		}
		prevFail = sig
	}
	branchFailedAll := !last.passed
	if branchFailedAll && def.FlakyRetries > 0 && r.o.MainDir != nil {
		mainSpec := spec
		mainSpec.Main = true
		// Once on main is enough: red there too says the item is not at
		// fault; green says it is. One run per check and main commit serves
		// every item that asks (several items failing the same check each
		// ran their own: nobira queued four Android builds of one main).
		out, ran, err := r.onMain(r.mainKey(def), func() (runOutcome, bool, error) {
			dir, done := r.o.MainDir(mainSpec)
			if dir == "" {
				return runOutcome{}, false, nil
			}
			if done != nil {
				defer done()
			}
			o, err := r.once(ctx, mainSpec, dir, true, 1)
			return o, err == nil, err
		})
		if err != nil {
			return err
		}
		if ran {
			total += out.duration
			main = append(main, out.passed)
			mainOut = out
		}
	}
	passed, flaky := domain.FlakyVerdict(branch, main)
	res.Passed, res.Flaky, res.Duration = passed, flaky, total
	res.MainRed = domain.MainRedVerdict(branch, main)

	report := last
	if last.passed && firstFail.logPath != "" {
		report = firstFail // show what failed before it passed
	}
	res.Summary = report.summary
	if flaky {
		res.Summary = fmt.Sprintf("flaky: branch %s, main %s\n%s", runsText(branch), runsText(main), report.summary)
	}
	if res.MainRed {
		res.Summary = fmt.Sprintf("red on main too: branch %s, main %s\n%s", runsText(branch), runsText(main), report.summary)
		// Main red for another reason says nothing about the branch's own
		// failures: a test that fails only on the branch is the item's
		// (nobira I-124: main was red on lint-web, the branch on a test of
		// its own, and 24 'repair main' items were opened for it).
		if own := onlyOnBranch(last.summary, mainOut); len(own) > 0 {
			res.MainRed = false
			res.Summary = fmt.Sprintf("main is red too, but not with these failures, which come from this branch:\n%s\n\n%s", strings.Join(own, "\n"), last.summary)
		}
	}
	if !passed && !res.MainRed {
		if note := changingFailures(failedRuns, main); note != "" {
			res.Summary = note + "\n" + res.Summary
		}
	}
	res.LogPath = report.logPath
	if r.o.Blobs != nil && report.logPath != "" {
		if f, err := os.Open(report.logPath); err == nil {
			h, perr := r.o.Blobs.Put(ctx, f)
			f.Close()
			if perr == nil {
				res.LogHash = h
			}
		}
	}
	return nil
}

func runsText(rs []bool) string {
	if len(rs) == 0 {
		return "not run"
	}
	p := 0
	for _, x := range rs {
		if x {
			p++
		}
	}
	return fmt.Sprintf("%d/%d passed", p, len(rs))
}

// once runs the command a single time. Timeouts are failed runs, not
// errors; only start failures and cancellation are errors.
func (r *Runner) once(ctx context.Context, spec ports.CheckSpec, dir string, onMain bool, n int) (runOutcome, error) {
	def := spec.Def
	timeout := def.Timeout
	if timeout <= 0 {
		timeout = r.o.DefaultTimeout
	}
	env := os.Environ()
	for k, v := range spec.Env {
		env = append(env, k+"="+v)
	}
	branch := spec.Branch
	if onMain {
		branch = "main"
		env = append(env, "BARNRAISE_MAIN=1")
	}
	// The touched files go in a variable, one per line. A change of
	// hundreds of files (a sprite set) passed Linux's limit for one variable
	// (128 KiB) and the check could not even start: past touchedInline the
	// list is a file in the worktree, named by BARNRAISE_TOUCHED_FILE, and
	// the variable is left empty.
	touched := strings.Join(spec.Touched, "\n")
	touchedFile := ""
	if len(touched) > touchedInline {
		touchedFile = filepath.Join(dir, fmt.Sprintf(".barnraise-touched-%s-%d", safe(def.Name), n))
		if err := os.WriteFile(touchedFile, []byte(touched+"\n"), 0o600); err != nil {
			return runOutcome{}, fmt.Errorf("check %s: write the touched files: %w", def.Name, err)
		}
		defer os.Remove(touchedFile)
		touched = ""
		env = append(env, "BARNRAISE_TOUCHED_FILE="+touchedFile)
	}
	env = append(env,
		"BARNRAISE_ITEM="+spec.ItemID,
		"BARNRAISE_CHECK="+def.Name,
		"BARNRAISE_TOUCHED="+touched,
		"BARNRAISE_AREAS="+strings.Join(spec.Areas, "\n"),
		"BARNRAISE_BRANCH="+branch,
		"BARNRAISE_COMMIT="+spec.Commit,
	)
	// Merge stderr into stdout inside the shell so the log keeps the order.
	// A check of one part of the repository runs inside its folder.
	cmd := ports.Cmd{Name: "sh", Args: []string{"-c", "exec 2>&1\n" + def.Run}, Dir: filepath.Join(dir, def.Dir), Env: env, Timeout: timeout}
	if r.o.Confine != nil {
		cf, extra, err := r.o.Confine(spec, dir, spec.Env)
		if err != nil {
			return runOutcome{}, fmt.Errorf("check %s: sandbox: %w", def.Name, err)
		}
		for k, v := range extra {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
		if cmd.Name, cmd.Args, err = cf.Apply(cmd.Name, cmd.Args); err != nil {
			return runOutcome{}, fmt.Errorf("check %s: sandbox: %w", def.Name, err)
		}
	}
	release, err := r.o.Turns.Acquire(ctx, spec.Urgent)
	if err != nil {
		return runOutcome{}, fmt.Errorf("check %s: %w", def.Name, err)
	}
	res, err := r.o.Exec.Run(ctx, cmd)
	release()
	timedOut := errors.Is(err, execx.ErrTimeout)
	if err != nil && !timedOut {
		return runOutcome{}, fmt.Errorf("check %s: %w", def.Name, err)
	}
	output := append(append([]byte(nil), res.Stdout...), res.Stderr...)
	side := "branch"
	if onMain {
		side = "main"
	}
	logPath, lerr := r.saveLog(spec, side, n, output)
	if lerr != nil {
		return runOutcome{}, lerr
	}
	tool := outfilter.Detect(def.Run)
	summary := outfilter.FilterWithLog(tool, output, res.ExitCode, logPath)
	passed := res.ExitCode == 0 && !timedOut
	if timedOut {
		summary = fmt.Sprintf("timed out after %s\n%s", timeout, summary)
	}
	if !passed {
		summary += referencedLogs(output, spec.LogRoots, logPath)
	}
	return runOutcome{passed: passed, summary: summary, logPath: logPath, duration: res.Duration}, nil
}

// touchedInline is the longest touched list passed in the variable itself.
const touchedInline = 32 << 10

func (r *Runner) saveLog(spec ports.CheckSpec, side string, n int, out []byte) (string, error) {
	if err := os.MkdirAll(r.o.LogDir, 0o700); err != nil {
		return "", err
	}
	name := fmt.Sprintf("%s-%s-%s-%s-%d.log", r.o.Now().UTC().Format("20060102T150405.000000000Z"),
		safe(spec.ItemID), safe(spec.Def.Name), side, n)
	p := filepath.Join(r.o.LogDir, name)
	return p, os.WriteFile(p, out, 0o600)
}

func safe(s string) string {
	if s == "" {
		return "none"
	}
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			return r
		}
		return '_'
	}, s)
}

// WebhookRequest is the body posted to a webhook check.
type WebhookRequest struct {
	Item        string `json:"item"`
	Check       string `json:"check"`
	Branch      string `json:"branch"`
	Commit      string `json:"commit"`
	CallbackURL string `json:"callback_url,omitempty"`
}

func (r *Runner) postWebhook(ctx context.Context, spec ports.CheckSpec) error {
	def := spec.Def
	if def.URL == "" {
		return fmt.Errorf("check %s runs on a webhook but has no url", def.Name)
	}
	body, _ := json.Marshal(WebhookRequest{Item: spec.ItemID, Check: def.Name, Branch: spec.Branch, Commit: spec.Commit, CallbackURL: r.o.CallbackURL})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, def.URL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "barnraise-check")
	webhook.SignRequest(req, r.o.WebhookSecret, body, r.o.Now())
	resp, err := r.o.HTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("check %s: post to %s: %w", def.Name, def.URL, err)
	}
	defer resp.Body.Close()
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("check %s: %s answered %d: %s", def.Name, def.URL, resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return nil
}

var digitsRe = regexp.MustCompile(`[0-9]+`)

// failureSignature is a failure's summary without what changes from run to
// run (times, counts, temporary names, the order a parallel pool finishes
// in), "" when there is none: the set of its failure lines when it has
// any. one-more-bastion I-220 failed the same two tests on three runs, but
// the pool printed its lines in another order each time, and the agent was
// told its change brought in chance.
func failureSignature(summary string) string {
	var lines []string
	for l := range strings.SplitSeq(summary, "\n") {
		if t := strings.TrimSpace(l); failLineRe.MatchString(t) {
			lines = append(lines, digitsRe.ReplaceAllString(t, "#"))
		}
	}
	if len(lines) == 0 {
		return strings.TrimSpace(digitsRe.ReplaceAllString(summary, "#"))
	}
	slices.Sort(lines)
	return strings.Join(slices.Compact(lines), "\n")
}

// onlyOnBranch: the failure lines of the branch's summary that main's run
// did not print (in its summary or its log), digits aside. Empty when the
// branch named no failure or main failed the same way.
func onlyOnBranch(branchSummary string, main runOutcome) []string {
	mainText := main.summary
	if main.logPath != "" {
		if b, err := readHead(main.logPath, 64<<20); err == nil {
			mainText += "\n" + string(b)
		}
	}
	mainText = digitsRe.ReplaceAllString(mainText, "#")
	var own []string
	for l := range strings.SplitSeq(branchSummary, "\n") {
		t := strings.TrimSpace(l)
		if !failLineRe.MatchString(t) || !namesSomething(failLineRe.ReplaceAllString(t, "")) {
			continue // "FAIL" or "FAIL (×2)" names no test
		}
		if !strings.Contains(mainText, digitsRe.ReplaceAllString(t, "#")) && !slices.Contains(own, t) {
			own = append(own, t)
		}
	}
	return own
}

func namesSomething(s string) bool {
	return strings.IndexFunc(s, unicode.IsLetter) >= 0
}

func readHead(path string, n int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, n))
}

// changingFailures says, when the branch failed every run but not the same
// way twice on the same commit, that the failures come from chance, with
// what failed each time. The agent saw only the last run and fixed one test
// after another while a random roll its change introduced moved the failure
// around (one-more-bastion I-124, round after round). "" when the runs
// failed alike or only one failed.
func changingFailures(failed []string, main []bool) string {
	if len(failed) < 2 {
		return ""
	}
	seen := map[string]bool{}
	for _, f := range failed {
		seen[failureSignature(f)] = true
	}
	if len(seen) < 2 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Fails differently from run to run on the same commit (%d runs)", len(failed))
	if len(main) > 0 && main[len(main)-1] {
		b.WriteString(", and main passes")
	}
	b.WriteString(": the outcome depends on chance your change brought in (a random roll, timing, test order, shared state). Make it deterministic for the tests rather than fixing the test that failed last.")
	for i, f := range failed {
		fmt.Fprintf(&b, "\nrun %d: %s", i+1, strings.Join(failLines(f, 3), " | "))
	}
	return b.String()
}

// failLines picks up to n lines of a run's summary that name a failure.
func failLines(summary string, n int) []string {
	var out []string
	for l := range strings.SplitSeq(summary, "\n") {
		t := strings.TrimSpace(l)
		if failLineRe.MatchString(t) {
			out = append(out, truncateLine(t, 120))
			if len(out) == n {
				break
			}
		}
	}
	if len(out) == 0 {
		for l := range strings.SplitSeq(summary, "\n") {
			if t := strings.TrimSpace(l); t != "" && !strings.Contains(t, ": failed (exit") {
				return []string{truncateLine(t, 120)}
			}
		}
	}
	return out
}

var failLineRe = regexp.MustCompile(`^(FAIL|FAILED|--- FAIL|ERROR|SCRIPT ERROR|Error|error|FALHOU|✗|✘)\b`)

func truncateLine(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// logRefRe finds the log files a check's output points at.
var logRefRe = regexp.MustCompile(`(/[^\s'"<>|]+\.log)\b`)

// referencedLogs gives the failure lines of the log files a failing check's
// output names, when they sit under roots (the worktree, the folders the
// check may write). A project's check script often prints only its stages
// and "full log: <path>"; the path is outside the agent's sandbox, so the
// agent saw "maestro-android failed" and could not tell why (nobira I-73,
// three rounds). The runner reads it outside the sandbox and appends what
// failed, filtered like the check's own output, at most three logs.
func referencedLogs(output []byte, roots []string, own string) string {
	if len(roots) == 0 {
		return ""
	}
	var b strings.Builder
	seen := map[string]bool{}
	for _, m := range logRefRe.FindAllString(string(output), -1) {
		path := filepath.Clean(m)
		if seen[path] || path == filepath.Clean(own) || !underAny(path, roots) {
			continue
		}
		seen[path] = true
		tail, err := readTail(path, 256<<10)
		if err != nil {
			continue
		}
		b.WriteString("\n\nFrom " + path + ":\n" + outfilter.Filter("generic", tail, 1))
		if len(seen) == 3 {
			break
		}
	}
	return b.String()
}

func underAny(path string, roots []string) bool {
	for _, r := range roots {
		if rel, err := filepath.Rel(filepath.Clean(r), path); err == nil && rel != ".." && !strings.HasPrefix(rel, "../") {
			return true
		}
	}
	return false
}

// readTail reads at most n bytes from the end of the file at path.
func readTail(path string, n int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if st.Size() > n {
		if _, err := f.Seek(st.Size()-n, io.SeekStart); err != nil {
			return nil, err
		}
	}
	return io.ReadAll(f)
}

// mainKey names a check's run on main as it is now; "" when main is unknown.
func (r *Runner) mainKey(def domain.CheckDef) string {
	if r.o.MainHead == nil {
		return ""
	}
	h := r.o.MainHead()
	if h == "" {
		return ""
	}
	return def.Name + "\x00" + def.Fingerprint() + "\x00" + h
}

// onMain runs fn once per key: a caller that comes while it runs waits for
// it, one that comes after reuses it for mainReuse. An empty key runs fn.
func (r *Runner) onMain(key string, fn func() (runOutcome, bool, error)) (runOutcome, bool, error) {
	if key == "" {
		return fn()
	}
	r.mainMu.Lock()
	if r.mainRuns == nil {
		r.mainRuns = map[string]*mainRun{}
	}
	for k, m := range r.mainRuns { // forget old runs
		select {
		case <-m.done:
			if time.Since(m.at) > mainReuse {
				delete(r.mainRuns, k)
			}
		default:
		}
	}
	if m, ok := r.mainRuns[key]; ok {
		r.mainMu.Unlock()
		<-m.done
		if m.err == nil && m.ran {
			return m.out, true, nil
		}
		return fn() // the shared run failed to start: try on our own
	}
	m := &mainRun{done: make(chan struct{})}
	r.mainRuns[key] = m
	r.mainMu.Unlock()
	m.out, m.ran, m.err = fn()
	m.at = time.Now()
	close(m.done)
	if m.err != nil || !m.ran {
		r.mainMu.Lock()
		delete(r.mainRuns, key)
		r.mainMu.Unlock()
	}
	return m.out, m.ran, m.err
}
