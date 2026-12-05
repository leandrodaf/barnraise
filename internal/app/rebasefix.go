package app

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/leandrodaf/barnraise/internal/domain"
	"github.com/leandrodaf/barnraise/internal/ports"
)

// An agent cannot rebase its own branch: its sandbox keeps .barnraise/
// read only, and main changes .barnraise/map.md at every integration, so
// git stops halfway and leaves the worktree broken. When the merge queue
// sends an item back for a rebase conflict, Barnraise rebases the branch
// itself before the session, outside the sandbox, and leaves it stopped at
// the conflicts the agent must resolve. When the session ends Barnraise
// finishes the rebase, or undoes it: a step's commit never records a
// rebase left halfway.

// rebaseSides resolves Barnraise's own files to main and keeps the item's
// memory from the branch: neither is the agent's to resolve.
func rebaseSides() ports.RebaseSides {
	return ports.RebaseSides{Onto: []string{".barnraise/"}, Own: ItemFiles}
}

// conflictRebaser is the Git that can leave a rebase stopped, or nil.
func conflictRebaser(p *Project) ports.ConflictRebaser {
	cr, _ := p.Ports().Git.(ports.ConflictRebaser)
	return cr
}

// sentBackForConflict reports whether the item's last rework round came
// from the merge queue failing to rebase it on main, and sent it back to step.
func sentBackForConflict(it *domain.Item, step string) bool {
	if it == nil || len(it.Rework) == 0 {
		return false
	}
	last := it.Rework[len(it.Rework)-1]
	return strings.Contains(last.Reason, "rebase on main conflicts") && (last.To == "" || last.To == step)
}

// prepareRebase puts the item's branch on main before a session when the
// merge queue sent it back for a conflict, and returns the files the
// agent has to resolve (none: nothing is left to resolve).
func (s *Service) prepareRebase(ctx context.Context, p *Project, it *domain.Item, step, dir string) []string {
	cr := conflictRebaser(p)
	if cr == nil || it == nil || dir == "" {
		return nil
	}
	if cr.Unfinished(ctx, dir) {
		// An earlier session left the rebase stopped: what it resolved is
		// staged, the rest is this session's.
		left, err := cr.ContinueRebase(ctx, dir, rebaseSides())
		if err != nil {
			s.d.Log.Warn("continue a stopped rebase", "item", it.ID, "err", err)
			_ = cr.AbortUnfinished(ctx, dir)
			return nil
		}
		if len(left) == 0 {
			s.pushRebased(ctx, p, it, dir)
		}
		return left
	}
	sentBack := sentBackForConflict(it, step)
	g := p.Ports().Git
	if err := g.Fetch(ctx); err != nil {
		s.d.Log.Debug("fetch before a rebase for the agent", "err", err)
	}
	main, err := g.MainHead(ctx)
	if err != nil || main == "" {
		return nil
	}
	head, err := g.Head(ctx, dir)
	if err != nil || head == "" {
		return nil
	}
	base, err := g.MergeBase(ctx, head, main)
	if err == nil && base == main {
		return nil // already on main
	}
	if !sentBack && (err != nil || writesNoCode(p, it, step) || !s.mainMovedUnder(ctx, p, base, main, head)) {
		return nil
	}
	// What the last session left uncommitted rides on the branch first.
	if _, err := s.commitStep(ctx, p, it.ID, "chore("+it.ID+"): pending changes before a rebase on main"); err != nil {
		s.d.Log.Warn("commit before a rebase for the agent", "item", it.ID, "err", err)
		return nil
	}
	left, err := cr.StartRebase(ctx, dir, main, rebaseSides())
	if err != nil {
		s.d.Log.Warn("rebase for the agent", "item", it.ID, "err", err)
		_ = cr.AbortUnfinished(ctx, dir)
		return nil
	}
	note := "Barnraise rebased the branch on main " + short(main)
	if len(left) > 0 {
		note += "; it stopped at conflicts in " + strings.Join(left, ", ")
	} else {
		s.pushRebased(ctx, p, it, dir)
	}
	_, _ = s.emit(ctx, p, domain.EvItemUpdated, it.ID, "barnraise", domain.Payload{Note: note, Extra: map[string]any{"rebase_on": main, "conflicts": left}})
	return left
}

func (s *Service) pushRebased(ctx context.Context, p *Project, it *domain.Item, dir string) {
	if it.Branch == "" {
		return
	}
	if err := p.Ports().Git.Push(ctx, dir, it.Branch); err != nil {
		s.d.Log.Debug("push after a rebase for the agent", "item", it.ID, "err", err)
	}
}

// mainMovedUnder reports whether main, since the branch left it at base,
// changed files the branch changes, or the branch changes nothing yet: its
// session then starts on main as it is now. An agent cannot rebase in its
// sandbox; left on an old main it worked on stale code, or copied main's
// files into its worktree and the step's commit took them for its own work
// (one-more-bastion I-157: 109 files past the size limit, three rounds, the
// owner asked to rebase "outside the sandbox", which nobody does).
func (s *Service) mainMovedUnder(ctx context.Context, p *Project, base, main, head string) bool {
	g := p.Ports().Git
	mine, err := g.ChangedFiles(ctx, base, head)
	if err != nil {
		return false
	}
	var own []string
	for _, f := range mine {
		if !domain.Contains(ItemFiles, f) && !strings.HasPrefix(f, ".barnraise/") {
			own = append(own, f)
		}
	}
	if len(own) == 0 {
		return true
	}
	theirs, err := g.ChangedFiles(ctx, base, main)
	if err != nil {
		return false
	}
	return domain.FilesOverlap(own, theirs)
}

// rebaseBrief tells the agent what Barnraise did with its branch.
func rebaseBrief(conflicts []string) string {
	if len(conflicts) == 0 {
		return ""
	}
	return "\n\nBarnraise has already rebased this branch on main for you, and the rebase is stopped at conflicts in: " +
		strings.Join(conflicts, ", ") + ".\n" +
		"- Resolve each of those files by editing it: remove every conflict marker (<<<<<<<, =======, >>>>>>>) and keep main's change together with this item's change.\n" +
		"- Do not run git rebase, git reset, git checkout, git stash or git commit: Barnraise stages your resolution and finishes the rebase when your step ends. Files under .barnraise/ and the item's plan.md and criteria.json were resolved already.\n" +
		"- Then run the checks on the result and deliver as usual."
}

// settleUnfinished finishes, or undoes, a rebase, merge or cherry-pick
// left in dir before anything there is committed. live: a session still
// works in dir, so a rebase still waiting for it is left alone and false
// says not to commit now.
func (s *Service) settleUnfinished(ctx context.Context, p *Project, itemID, dir string, live bool) bool {
	cr := conflictRebaser(p)
	if cr == nil || !cr.Unfinished(ctx, dir) {
		return true
	}
	left, err := cr.ContinueRebase(ctx, dir, rebaseSides())
	if err == nil && len(left) == 0 && !cr.Unfinished(ctx, dir) {
		return true
	}
	if live {
		return false
	}
	why := "conflicts left in " + strings.Join(left, ", ")
	if err != nil {
		why = err.Error()
	}
	if aerr := cr.AbortUnfinished(ctx, dir); aerr != nil {
		s.d.Log.Warn("undo an unfinished rebase", "item", itemID, "err", aerr)
		return false
	}
	_, _ = s.emit(ctx, p, domain.EvItemUpdated, itemID, "barnraise", domain.Payload{Note: "an unfinished rebase was undone before the step's commit: " + truncate(why, 300)})
	return true
}

// sandboxMountNames are the paths the agent's sandbox protects by mounting
// an empty read-only file over them in the working folder. Left behind,
// they are not the item's work.
var sandboxMountNames = map[string]bool{
	".bashrc": true, ".bash_profile": true, ".bash_login": true, ".profile": true, ".zshrc": true, ".zprofile": true,
	".zshenv": true, ".zlogin": true, ".gitconfig": true, ".gitmodules": true, ".ripgreprc": true, ".mcp.json": true,
	".idea": true, ".vscode": true, ".claude": true, ".cc-writes": true,
}

// dropSandboxMounts removes from dir the untracked, empty, read-only files
// the sandbox leaves at protected paths (and its .claude/.cc-writes log),
// so `git add -A` never puts them on the branch.
func (s *Service) dropSandboxMounts(ctx context.Context, p *Project, dir string) {
	g := p.Ports().Git
	if g == nil || dir == "" || filepath.Clean(dir) == filepath.Clean(p.Cfg().Root) {
		return
	}
	head, err := g.Head(ctx, dir)
	if err != nil || head == "" {
		return
	}
	tracked := func(rel string) bool { return g.ExistsAt(ctx, head, rel) }
	drop := func(path, rel string, info fs.FileInfo) {
		if info.Mode().IsRegular() && info.Size() == 0 && info.Mode().Perm()&0o222 == 0 && !tracked(rel) {
			_ = os.Remove(path)
		}
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		name := e.Name()
		if !sandboxMountNames[name] {
			continue
		}
		path := filepath.Join(dir, name)
		info, err := os.Lstat(path)
		if err != nil {
			continue
		}
		if !info.IsDir() {
			drop(path, name, info)
			continue
		}
		if name != ".claude" || tracked(".claude") {
			continue
		}
		sub, _ := os.ReadDir(path)
		for _, c := range sub {
			cp := filepath.Join(path, c.Name())
			rel := ".claude/" + c.Name()
			if c.Name() == ".cc-writes" && c.IsDir() && !tracked(rel) {
				_ = os.RemoveAll(cp)
				continue
			}
			if ci, err := os.Lstat(cp); err == nil {
				drop(cp, rel, ci)
			}
		}
		_ = os.Remove(path) // only when nothing is left in it
	}
}

// mainRepairTitle names the one item that repairs a check red on main.
func mainRepairTitle(check string) string {
	return "Make check " + check + " pass on main again"
}

// isMainRepair reports whether it is the item that repairs check: its own
// check failing is its work not being done yet, not a reason to wait.
func isMainRepair(it *domain.Item, check string) bool {
	return it != nil && it.Title == mainRepairTitle(check)
}

// openMainRepair finds the open item that repairs main under title. A repair
// item an analyst closed as a duplicate of (or done by) other work points at
// that work: the chain is followed to the open item, so the next red run
// waits for it instead of opening the same repair again.
func openMainRepair(list []*domain.Item, items map[string]*domain.Item, title string) string {
	for _, it := range list {
		if it.Title != title {
			continue
		}
		cur := it
		for hops := 0; cur != nil && hops < 8; hops++ {
			if !cur.Status.Terminal() {
				return cur.ID
			}
			if cur.Status != domain.StatusClosed || (cur.ClosedReason != "duplicate" && cur.ClosedReason != "done_by") || cur.ClosedBy == "" {
				break
			}
			cur = items[cur.ClosedBy]
		}
	}
	return ""
}

// refutedMainRepair names a repair of check opened for item and closed as
// obsolete: its analyst found main green, so the item's red is its own.
func (s *Service) refutedMainRepair(p *Project, item, check string) string {
	title := mainRepairTitle(check)
	seen := "it failed on " + item + " and"
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, r := range p.state.ItemList() {
		if r.Title == title && r.Status == domain.StatusClosed && r.ClosedReason == "obsolete" && strings.Contains(r.Body, seen) {
			return r.ID
		}
	}
	return ""
}

// repairsMainItself reports whether it is the open item the repair of check
// was handed to (closed as its duplicate): its check failing is its own work
// not done yet. It waited for itself instead (nobira I-73, held "until I-73
// lands" at its own device check).
func (s *Service) repairsMainItself(p *Project, it *domain.Item, check string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return openMainRepair(p.state.ItemList(), p.state.Items, mainRepairTitle(check)) == it.ID
}

// mainRepairItem returns the open item that repairs check on main, and
// creates it when there is none. Every item held by the same red check
// waits for that one item, instead of each agent repairing main on its own.
func (s *Service) mainRepairItem(ctx context.Context, p *Project, check, seenOn, summary string) string {
	title := mainRepairTitle(check)
	s.repairMu.Lock()
	defer s.repairMu.Unlock()
	p.mu.Lock()
	if id := openMainRepair(p.state.ItemList(), p.state.Items, title); id != "" {
		p.mu.Unlock()
		return id
	}
	p.mu.Unlock()
	area := "general"
	if def, ok := p.Cfg().Checks[check]; ok && len(def.Areas) == 1 {
		area = def.Areas[0]
	}
	body := "Check " + check + " fails on main too: it failed on " + seenOn + " and on the main that item branched from, so the items behind it wait for this one.\n\n" +
		"Find why it fails on main, on this machine or on every machine (a test that depends on the locale, the user's data folder, a tool version, a missing build artifact), " +
		"and make it pass without weakening it: no test is removed, skipped or loosened. When the cause is the environment, make the check hermetic instead of changing the machine.\n\n" +
		"What the check printed:\n\n```\n" + truncate(summary, 3000) + "\n```"
	res, err := s.CreateItem(ctx, p.Name, System(), NewItem{Title: title, Body: body, Kind: "bug", Priority: "P0", Area: area, Size: "1h"})
	if err != nil || res.Item == nil {
		s.d.Log.Warn("create the item that repairs main", "check", check, "err", err)
		return ""
	}
	return res.Item.ID
}

// catchUpWithDeps puts the branch on main before a check when an item it
// waited for has landed and the branch does not hold it yet: the wait was
// for what that item brings. nobira I-6 waited for I-73, the repair of its
// device check; I-73 landed, and the check ran again on I-6's old branch,
// failed on the very line I-73 fixed, and went back to I-6's agent. A clean
// rebase is pushed; one that conflicts is undone and the check runs as before.
func (s *Service) catchUpWithDeps(ctx context.Context, p *Project, it *domain.Item, dir string) {
	cr := conflictRebaser(p)
	g := p.Ports().Git
	if cr == nil || it == nil || len(it.Deps) == 0 {
		return
	}
	head, err := g.Head(ctx, dir)
	if err != nil || head == "" {
		return
	}
	snap := p.Snapshot()
	behind := false
	for _, id := range it.Deps {
		d := snap.Items[id]
		if d == nil || d.Status != domain.StatusIntegrated || d.MergeCommit == "" {
			continue
		}
		if base, err := g.MergeBase(ctx, d.MergeCommit, head); err != nil || base != d.MergeCommit {
			behind = true
			break
		}
	}
	if !behind {
		return
	}
	if err := g.Fetch(ctx); err != nil {
		s.d.Log.Debug("fetch before catching up with landed dependencies", "err", err)
	}
	main, err := g.MainHead(ctx)
	if err != nil || main == "" {
		return
	}
	if _, err := s.commitStep(ctx, p, it.ID, "chore("+it.ID+"): pending changes before catching up with main"); err != nil {
		return
	}
	left, err := cr.StartRebase(ctx, dir, main, rebaseSides())
	if err != nil || len(left) > 0 {
		_ = cr.AbortUnfinished(ctx, dir)
		return
	}
	s.pushRebased(ctx, p, it, dir)
	_, _ = s.emit(ctx, p, domain.EvItemUpdated, it.ID, "barnraise", domain.Payload{Note: "Barnraise put the branch on main " + short(main) + " before the check: the items it waited for have landed"})
}

// writesNoCode reports whether the step's agent only reviews: a rebase that
// stops at conflicts is never left to a reviewer, who does not resolve them
// and sends the item back for them (one-more-bastion I-185's quick-look).
func writesNoCode(p *Project, it *domain.Item, step string) bool {
	f, err := p.Cfg().FlowOf(it.Kind, it.Area)
	if err != nil {
		return true
	}
	st, ok := f.Step(step)
	return !ok || st.Review || st.Type != domain.StepAgent
}
