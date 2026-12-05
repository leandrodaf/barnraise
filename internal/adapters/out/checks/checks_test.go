package checks

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/leandrodaf/barnraise/internal/adapters/out/webhook"
	"github.com/leandrodaf/barnraise/internal/domain"
	"github.com/leandrodaf/barnraise/internal/ports"
)

var now = time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)

func newRunner(t *testing.T, o Options) *Runner {
	t.Helper()
	if o.LogDir == "" {
		o.LogDir = t.TempDir()
	}
	o.Now = func() time.Time { return now }
	o.NewID = func() string { return "c1" }
	return NewRunner(o)
}

func spec(dir, run string) ports.CheckSpec {
	return ports.CheckSpec{
		Def:    domain.CheckDef{Name: "unit", Run: run, RunsOn: "local", Timeout: 10 * time.Second},
		ItemID: "I-42", Branch: "barnraise/I-42-x", Commit: "abc123", Dir: dir,
		Touched: []string{"app/a.kt", "app/b.kt"}, Areas: []string{"A-app"},
	}
}

func TestLocalPassEnvAndLog(t *testing.T) {
	dir := t.TempDir()
	r := newRunner(t, Options{})
	s := spec(dir, `echo "item=$BARNRAISE_ITEM branch=$BARNRAISE_BRANCH commit=$BARNRAISE_COMMIT areas=$BARNRAISE_AREAS"; printf '%s' "$BARNRAISE_TOUCHED" > touched.txt; pwd; echo warn >&2`)
	res, pending, err := r.Run(context.Background(), s)
	if err != nil || pending {
		t.Fatalf("err=%v pending=%v", err, pending)
	}
	if !res.Passed || res.Flaky || res.ItemID != "I-42" || res.Check != "unit" || res.Commit != "abc123" || res.RunsOn != "local" || res.ID != "c1" {
		t.Fatalf("%+v", res)
	}
	log, err := os.ReadFile(res.LogPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(log), "item=I-42 branch=barnraise/I-42-x commit=abc123 areas=A-app") || !strings.Contains(string(log), dir) || !strings.Contains(string(log), "warn") {
		t.Fatalf("log %q", log)
	}
	touched, _ := os.ReadFile(filepath.Join(dir, "touched.txt"))
	if string(touched) != "app/a.kt\napp/b.kt" {
		t.Fatalf("touched %q", touched)
	}
	if !strings.HasSuffix(res.Summary, "full log: "+res.LogPath) {
		t.Fatalf("summary %q", res.Summary)
	}
}

func TestLocalFailNoRetries(t *testing.T) {
	r := newRunner(t, Options{})
	res, _, err := r.Run(context.Background(), spec(t.TempDir(), "echo '--- FAIL: TestX (0.00s)'; exit 1"))
	if err != nil {
		t.Fatal(err)
	}
	if res.Passed || res.Flaky || !strings.Contains(res.Summary, "--- FAIL: TestX") {
		t.Fatalf("%+v", res)
	}
}

const bump = `n=$(cat count 2>/dev/null || echo 0); n=$((n+1)); echo $n > count; echo "run $n"; `

// counter makes a command that fails the first `fails` times in its dir.
func counter(fails int) string { return bump + `[ $n -gt ` + strconv.Itoa(fails) + ` ]` }

func runs(t *testing.T, dir string) string {
	b, _ := os.ReadFile(filepath.Join(dir, "count"))
	return strings.TrimSpace(string(b))
}

func TestFlakyOscillatesOnBranch(t *testing.T) {
	dir := t.TempDir()
	r := newRunner(t, Options{})
	s := spec(dir, counter(1))
	s.Def.FlakyRetries = 3
	res, _, err := r.Run(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Passed || !res.Flaky || runs(t, dir) != "2" {
		t.Fatalf("%+v runs=%s", res, runs(t, dir))
	}
	if !strings.Contains(res.Summary, "flaky: branch 1/2 passed") || !strings.Contains(res.Summary, "run 1") {
		t.Fatalf("summary %q", res.Summary)
	}
}

func TestFailsOnBranchPassesOnMain(t *testing.T) {
	dir, mainDir := t.TempDir(), t.TempDir()
	cleaned := false
	r := newRunner(t, Options{MainDir: func(s ports.CheckSpec) (string, func()) {
		if !s.Main {
			t.Error("main spec not marked")
		}
		return mainDir, func() { cleaned = true }
	}})
	s := spec(dir, bump+`[ "$BARNRAISE_MAIN" = 1 ] && [ "$BARNRAISE_BRANCH" = main ]`)
	s.Def.FlakyRetries = 3
	res, _, err := r.Run(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	if res.Passed || res.Flaky {
		t.Fatalf("real failure expected: %+v", res)
	}
	// Two failures alike end the retries; once on main says it is the item.
	if runs(t, dir) != "2" || runs(t, mainDir) != "1" || !cleaned {
		t.Fatalf("branch runs %s, main runs %s, main checkout removed %v", runs(t, dir), runs(t, mainDir), cleaned)
	}
}

// Main red for another reason (nobira I-124: lint-web on main, a test of the
// branch's own on the branch) leaves the branch's failure to the item.
func TestMainRedOtherwiseIsTheItems(t *testing.T) {
	dir, mainDir := t.TempDir(), t.TempDir()
	r := newRunner(t, Options{MainDir: func(ports.CheckSpec) (string, func()) { return mainDir, nil }})
	s := spec(dir, `if [ "$BARNRAISE_MAIN" = 1 ]; then echo "src/App.tsx: cresceu para 335 linhas"; echo "FAIL (×1)"; else echo "--- FAIL: TestRelogio (1.30s)"; echo "FAIL (×2)"; fi; exit 1`)
	s.Def.FlakyRetries = 2
	res, _, err := r.Run(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	if res.Passed || res.MainRed {
		t.Fatalf("the branch's own failure must be the item's: %+v", res)
	}
	if !strings.Contains(res.Summary, "--- FAIL: TestRelogio") || strings.Contains(res.Summary, "red on main too") {
		t.Fatalf("summary = %q", res.Summary)
	}

	// The same failure on main is main's.
	dir2, mainDir2 := t.TempDir(), t.TempDir()
	r2 := newRunner(t, Options{MainDir: func(ports.CheckSpec) (string, func()) { return mainDir2, nil }})
	s2 := spec(dir2, `echo "--- FAIL: TestRelogio (1.$RANDOM s)"; exit 1`)
	s2.Def.FlakyRetries = 2
	if res, _, err = r2.Run(context.Background(), s2); err != nil || !res.MainRed {
		t.Fatalf("alike on main: %+v %v", res, err)
	}
}

// Red on the branch and on main: not the item's fault, and not verified
// either. It neither passes nor counts as a flake; the caller holds the item.
func TestFailsOnBothIsRedOnMain(t *testing.T) {
	dir, mainDir := t.TempDir(), t.TempDir()
	r := newRunner(t, Options{MainDir: func(ports.CheckSpec) (string, func()) { return mainDir, nil }})
	s := spec(dir, counter(9))
	s.Def.FlakyRetries = 2
	res, _, err := r.Run(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	if res.Passed || res.Flaky || !res.MainRed || runs(t, dir) != "2" || runs(t, mainDir) != "1" {
		t.Fatalf("%+v branch=%s main=%s", res, runs(t, dir), runs(t, mainDir))
	}
	if !strings.HasPrefix(res.Summary, "red on main too: branch 0/2 passed, main 0/1 passed") {
		t.Fatalf("summary = %q", res.Summary)
	}
}

func TestTimeoutIsAFailedRun(t *testing.T) {
	r := newRunner(t, Options{})
	s := spec(t.TempDir(), "echo begin; sleep 20")
	s.Def.Timeout = 200 * time.Millisecond
	res, _, err := r.Run(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	if res.Passed || !strings.HasPrefix(res.Summary, "timed out after 200ms") {
		t.Fatalf("%+v", res)
	}
}

func TestScopeNotTouched(t *testing.T) {
	r := newRunner(t, Options{AreaOf: func(f string) string {
		if strings.HasPrefix(f, "app/") {
			return "app"
		}
		return ""
	}})
	s := spec(t.TempDir(), "exit 1")
	s.Areas = nil
	s.Def.Areas = []string{"A-backend"}
	res, pending, err := r.Run(context.Background(), s)
	if err != nil || pending || !res.Passed || !strings.HasPrefix(res.Summary, "skipped: ") {
		t.Fatalf("%+v %v %v", res, pending, err)
	}
	s.Def.Areas = []string{"app"}
	if res, _, _ := r.Run(context.Background(), s); res.Passed {
		t.Fatal("touched area must run")
	}
	s.Def.Areas = []string{"backend"}
	s.Def.Scope = "all"
	if res, _, _ := r.Run(context.Background(), s); res.Passed {
		t.Fatal("scope all must run")
	}
}

type memBlobs struct {
	mu sync.Mutex
	m  map[string][]byte
}

func (b *memBlobs) Put(_ context.Context, r io.Reader) (string, error) {
	data, _ := io.ReadAll(r)
	h := sha256.Sum256(data)
	k := hex.EncodeToString(h[:])
	b.mu.Lock()
	b.m[k] = data
	b.mu.Unlock()
	return k, nil
}
func (b *memBlobs) Get(context.Context, string) (io.ReadCloser, error) { return nil, nil }
func (b *memBlobs) Path(h string) string                               { return h }

func TestBlobStore(t *testing.T) {
	blobs := &memBlobs{m: map[string][]byte{}}
	r := newRunner(t, Options{Blobs: blobs})
	res, _, err := r.Run(context.Background(), spec(t.TempDir(), "echo hello"))
	if err != nil || res.LogHash == "" || string(blobs.m[res.LogHash]) != "hello\n" {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestRemoteAndActions(t *testing.T) {
	var gotLabel, gotWF, gotBranch string
	var gotInputs map[string]string
	r := newRunner(t, Options{
		Remote: func(_ context.Context, label string, s ports.CheckSpec) error { gotLabel = label; return nil },
		Dispatch: func(_ context.Context, wf, br string, in map[string]string) error {
			gotWF, gotBranch, gotInputs = wf, br, in
			return nil
		},
	})
	s := spec("", "")
	s.Def.RunsOn = "machine:emulators"
	res, pending, err := r.Run(context.Background(), s)
	if err != nil || !pending || gotLabel != "emulators" || res.RunsOn != "machine:emulators" {
		t.Fatalf("%+v %v %v", res, pending, err)
	}
	s.Def.RunsOn, s.Def.Workflow = "github-actions", "ci.yml"
	_, pending, err = r.Run(context.Background(), s)
	if err != nil || !pending || gotWF != "ci.yml" || gotBranch != "barnraise/I-42-x" ||
		gotInputs["item"] != "I-42" || gotInputs["commit"] != "abc123" || gotInputs["check"] != "unit" {
		t.Fatalf("%v %v %s %s %v", pending, err, gotWF, gotBranch, gotInputs)
	}
	if _, _, err := NewRunner(Options{}).Run(context.Background(), s); err == nil {
		t.Fatal("missing dispatch must error")
	}
	s.Def.RunsOn = "mars"
	if _, _, err := r.Run(context.Background(), s); err == nil {
		t.Fatal("unknown runs_on must error")
	}
}

func TestWebhookCheck(t *testing.T) {
	var body []byte
	var hdr http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ = io.ReadAll(req.Body)
		hdr = req.Header
		w.WriteHeader(202)
	}))
	defer srv.Close()
	r := newRunner(t, Options{CallbackURL: "https://me/api/checks", WebhookSecret: "k"})
	s := spec("", "")
	s.Def.RunsOn, s.Def.URL = "webhook", srv.URL
	_, pending, err := r.Run(context.Background(), s)
	if err != nil || !pending {
		t.Fatalf("%v %v", pending, err)
	}
	var wr WebhookRequest
	json.Unmarshal(body, &wr)
	if wr != (WebhookRequest{Item: "I-42", Check: "unit", Branch: "barnraise/I-42-x", Commit: "abc123", CallbackURL: "https://me/api/checks"}) {
		t.Fatalf("%+v", wr)
	}
	if err := webhook.VerifyAt(now, "k", body, hdr.Get(webhook.HeaderSignature), hdr.Get(webhook.HeaderTimestamp), time.Minute); err != nil {
		t.Fatal(err)
	}
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(500) }))
	defer bad.Close()
	s.Def.URL = bad.URL
	if _, _, err := r.Run(context.Background(), s); err == nil {
		t.Fatal("5xx must error")
	}
}

func TestPluginCheck(t *testing.T) {
	blobs := &memBlobs{m: map[string][]byte{}}
	logPath := filepath.Join(t.TempDir(), "farm.log")
	if err := os.WriteFile(logPath, []byte("3 devices passed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var gotName string
	r := newRunner(t, Options{Blobs: blobs, Plugin: func(_ context.Context, name string, s ports.CheckSpec) (domain.CheckResult, bool, error) {
		gotName = name
		if s.Def.Run == "boom" {
			return domain.CheckResult{}, false, errors.New("farm down")
		}
		return domain.CheckResult{Passed: true, Summary: "3 devices", LogPath: logPath, Artifacts: []string{"shot.png"}, Duration: time.Second}, s.Def.Run == "later", nil
	}})
	s := spec("", "")
	s.Def.RunsOn = "plugin:farm"
	res, pending, err := r.Run(context.Background(), s)
	if err != nil || pending || gotName != "farm" || !res.Passed || res.ID != "c1" || res.ItemID != "I-42" || res.RunsOn != "plugin:farm" ||
		res.Summary != "3 devices" || len(res.Artifacts) != 1 || string(blobs.m[res.LogHash]) != "3 devices passed\n" {
		t.Fatalf("%+v %v %v", res, pending, err)
	}
	s.Def.Run = "later"
	if _, pending, err = r.Run(context.Background(), s); err != nil || !pending {
		t.Fatalf("pending = %v %v", pending, err)
	}
	s.Def.Run = "boom"
	if _, _, err = r.Run(context.Background(), s); err == nil || !strings.Contains(err.Error(), "check unit on plugin farm: farm down") {
		t.Fatalf("err = %v", err)
	}
	if _, _, err = NewRunner(Options{}).Run(context.Background(), s); err == nil || !strings.Contains(err.Error(), "no plugins are configured") {
		t.Fatalf("err = %v", err)
	}
}

// A change of thousands of files passed Linux's limit for one variable and
// the check could not start: the list goes in a file instead.
func TestHugeTouchedListGoesInAFile(t *testing.T) {
	dir := t.TempDir()
	r := newRunner(t, Options{})
	s := spec(dir, `test -z "$BARNRAISE_TOUCHED" && wc -l < "$BARNRAISE_TOUCHED_FILE" > count.txt`)
	s.Touched = nil
	for i := range 5000 {
		s.Touched = append(s.Touched, fmt.Sprintf("art/pixel/keepers/warden/frames/run/east/frame_%04d.png", i))
	}
	res, _, err := r.Run(context.Background(), s)
	if err != nil || !res.Passed {
		t.Fatalf("%v %+v", err, res)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "count.txt")); strings.TrimSpace(string(b)) != "5000" {
		t.Fatalf("the check read %q files", b)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".barnraise-touched-*")); len(left) != 0 {
		t.Fatalf("left behind: %v", left)
	}
}

// one-more-bastion I-124: three runs on one commit failed three different
// ways and main passed; the agent saw only the last run. The summary now
// says the failure moves and what failed each time.
func TestChangingFailuresAreCalledChance(t *testing.T) {
	runs := []string{
		"generic: failed (exit 1)\nFAIL tests/building_table.gd (exit 124, 300s)\nFAIL Watch level 2 is marked\ncheck: 2 test file(s) failed",
		"generic: failed (exit 1)\nFAIL tests/watch_evolution.gd (exit 124, 300s)\ncheck: 1 test file(s) failed",
	}
	note := changingFailures(runs, []bool{true})
	for _, want := range []string{"Fails differently from run to run", "main passes", "deterministic", "run 1: FAIL tests/building_table.gd", "run 2: FAIL tests/watch_evolution.gd"} {
		if !strings.Contains(note, want) {
			t.Fatalf("missing %q in:\n%s", want, note)
		}
	}
	if changingFailures([]string{runs[0], runs[0]}, []bool{true}) != "" {
		t.Fatal("two alike failures were called chance")
	}
	if changingFailures(runs[:1], nil) != "" {
		t.Fatal("one failure was called chance")
	}
}

// A project's check prints its stages and the path of a stage's own log,
// outside the agent's sandbox: a failing run quotes that log's failure lines
// (nobira I-73's agent saw only "FALHOU maestro-android" and could not tell
// why). A log outside the check's folders is never read.
func TestFailingCheckQuotesTheLogItPointsAt(t *testing.T) {
	dir := t.TempDir()
	state := t.TempDir()
	secret := t.TempDir()
	stageLog := filepath.Join(state, "maestro.log")
	_ = os.WriteFile(stageLog, []byte("starting\nemulator: boot ok\nERROR: no device attached (adb devices is empty)\nbye\n"), 0o644)
	outside := filepath.Join(secret, "other.log")
	_ = os.WriteFile(outside, []byte("ERROR: private\n"), 0o644)
	r := newRunner(t, Options{})
	s := spec(dir, "echo 'FALHOU maestro-android'; echo 'registro completo: "+stageLog+"'; echo 'see also "+outside+"'; exit 2")
	s.LogRoots = []string{dir, state}
	res, _, err := r.Run(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	if res.Passed || !strings.Contains(res.Summary, "no device attached") || !strings.Contains(res.Summary, "From "+stageLog) {
		t.Fatalf("summary does not quote the stage's log:\n%s", res.Summary)
	}
	if strings.Contains(res.Summary, "ERROR: private") {
		t.Fatalf("a log outside the check's folders was read:\n%s", res.Summary)
	}
}

// Several items failing the same check at once each ran it on main: nobira
// queued four Android builds of one main commit for hours. One run per check
// and main commit serves them all; a new main commit runs again.
func TestRunsOnMainAreSharedPerCommit(t *testing.T) {
	var mu sync.Mutex
	checkouts := 0
	head := "aaaa1111"
	mainDir := t.TempDir()
	r := newRunner(t, Options{
		MainDir: func(ports.CheckSpec) (string, func()) {
			mu.Lock()
			checkouts++
			mu.Unlock()
			return mainDir, nil
		},
		MainHead: func() string { mu.Lock(); defer mu.Unlock(); return head },
	})
	failing := func() ports.CheckSpec {
		s := spec(t.TempDir(), `if [ -n "$BARNRAISE_MAIN" ]; then sleep 0.2; exit 1; fi; exit 1`)
		s.Def.FlakyRetries = 1
		return s
	}
	var wg sync.WaitGroup
	results := make([]domain.CheckResult, 4)
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, _, err := r.Run(context.Background(), failing())
			if err != nil {
				t.Error(err)
			}
			results[i] = res
		}()
	}
	wg.Wait()
	if checkouts != 1 {
		t.Fatalf("%d runs on main for one main commit, want 1", checkouts)
	}
	for _, res := range results {
		if !res.MainRed {
			t.Fatalf("an item did not get main's result: %+v", res)
		}
	}
	mu.Lock()
	head = "bbbb2222"
	mu.Unlock()
	if _, _, err := r.Run(context.Background(), failing()); err != nil {
		t.Fatal(err)
	}
	if checkouts != 2 {
		t.Fatalf("a new main commit did not run again (%d runs)", checkouts)
	}
}

// one-more-bastion I-220: the same failures, printed by a parallel pool in
// another order each run, are one failure, not chance.
func TestFailureSignatureIgnoresOrderAndPassingLines(t *testing.T) {
	run1 := "FAIL tests/fixture_paths.gd (exit 1, 6s)\nok   tests/frontispiece.gd (2s)\nFAIL tests/golden_replay.gd (exit 1, 142s)\nok   tests/waves.gd (3s)"
	run2 := "ok   tests/waves.gd (4s)\nFAIL tests/golden_replay.gd (exit 1, 91s)\nFAIL tests/fixture_paths.gd (exit 1, 5s)\nok   tests/frontispiece.gd (1s)"
	if failureSignature(run1) != failureSignature(run2) {
		t.Fatalf("%q\n%q", failureSignature(run1), failureSignature(run2))
	}
	if failureSignature(run1) == failureSignature("FAIL tests/other.gd (exit 1, 2s)") {
		t.Fatal("different failures matched")
	}
	if changingFailures([]string{run1, run2}, []bool{true}) != "" {
		t.Fatal("the same failures in another order were called chance")
	}
	if failureSignature("build broke at step 4") != "build broke at step #" {
		t.Fatal("no failure lines: the whole summary")
	}
}
