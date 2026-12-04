package app

import (
	"sync"
	"testing"

	"github.com/leandrodaf/barnraise/internal/domain"
	"github.com/leandrodaf/barnraise/internal/testkit"
)

func TestCollisionWaitsFollowTheOrderAndRedo(t *testing.T) {
	e := newEnv(t)
	first := e.ready("simple", "first", "x")
	second := e.ready("simple", "second", "x")
	planned := e.ready("simple", "planned", "x")
	e.start(second.ID)
	e.p.mu.Lock()
	it := e.p.state.Items[second.ID]
	it.Deps = []string{planned.ID, first.ID}
	it.CollisionWaits = []string{first.ID}
	e.p.mu.Unlock()

	// The older one still goes first: nothing changes.
	e.svc.reweighCollisionWaits(e.ctx, e.p)
	if got := e.p.Snapshot().Items[second.ID]; len(got.CollisionWaits) != 1 {
		t.Fatalf("waits dropped while the other still goes first: %+v", got.Deps)
	}
	// The waiting one becomes P0: it goes first, the planned dep stays.
	e.p.mu.Lock()
	e.p.state.Items[second.ID].Priority = domain.P0
	e.p.state.Items[first.ID].Priority = domain.P2
	e.p.mu.Unlock()
	e.svc.reweighCollisionWaits(e.ctx, e.p)
	got := e.p.Snapshot().Items[second.ID]
	if len(got.CollisionWaits) != 0 || len(got.Deps) != 1 || got.Deps[0] != planned.ID {
		t.Fatalf("deps %v, collision waits %v", got.Deps, got.CollisionWaits)
	}

	// A redo drops the collision waits, never the planned deps.
	e.p.mu.Lock()
	e.p.state.Items[second.ID].Deps = []string{planned.ID, first.ID}
	e.p.state.Items[second.ID].CollisionWaits = []string{first.ID}
	e.p.state.Items[second.ID].Priority = domain.P2
	e.p.mu.Unlock()
	red, err := e.svc.Redo(e.ctx, "demo", owner(), second.ID, "implement", "")
	if err != nil || len(red.CollisionWaits) != 0 || len(red.Deps) != 1 || red.Deps[0] != planned.ID {
		t.Fatal(red.Deps, red.CollisionWaits, err)
	}
	dropCollisionWaits(red, nil)
}

func TestCollisionBlockRecordsItsWait(t *testing.T) {
	e := newEnv(t)
	other := e.ready("simple", "other", "x")
	it := e.ready("simple", "it", "x")
	e.start(it.ID)
	got, _, err := e.svc.finishStep(e.ctx, e.p, stepOutcome{Item: it.ID, Step: e.p.Snapshot().Items[it.ID].Step, Outcome: domain.OutcomeBlocked,
		Actor: "checks", Reason: "collides", WaitsFor: []string{other.ID}, Collision: true})
	if err != nil || len(got.CollisionWaits) != 1 || got.CollisionWaits[0] != other.ID {
		t.Fatal(got, err)
	}
}

func TestCodeOnlyDropsProse(t *testing.T) {
	got := codeOnly([]string{"concept/state-ownership.md", "bastion.gd", "GUIDE.MD"})
	if len(got) != 1 || got[0] != "bastion.gd" {
		t.Fatal(got)
	}
	if codeOnly([]string{"docs/a.md"}) != nil {
		t.Fatal("prose alone makes no collision")
	}
}

func TestWithLiveItemsSkipsItemsWithASessionHere(t *testing.T) {
	e := newEnv(t)
	r := e.svc.runtime
	r.mu.Lock()
	r.running["implementer-1"] = &liveSession{agent: "implementer-1", project: "demo", itemID: "I-216"}
	r.running["implementer-2"] = &liveSession{agent: "implementer-2", project: "other", itemID: "I-9"}
	r.mu.Unlock()
	skip := map[string]bool{"I-3": true}
	got := r.withLiveItems("demo", skip)
	if !got["I-216"] || !got["I-3"] || got["I-9"] || len(skip) != 1 {
		t.Fatalf("got %v, skip %v", got, skip)
	}
	r.mu.Lock()
	delete(r.running, "implementer-1")
	delete(r.running, "implementer-2")
	r.mu.Unlock()
}

func TestProseOnlyConflicts(t *testing.T) {
	if !proseOnly([]string{"concept/state-ownership.md"}) || proseOnly(nil) || proseOnly([]string{"a.md", "bastion.gd"}) {
		t.Fatal("proseOnly")
	}
}

// nobira I-106 and I-107: two checks red on main seconds apart each made a
// repair item. Concurrent calls now agree on one.
func TestMainRepairItemIsOneUnderConcurrency(t *testing.T) {
	e := newEnv(t)
	ids := make(chan string, 8)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Go(func() { ids <- e.svc.mainRepairItem(e.ctx, e.p, "device", "I-4", "red") })
	}
	wg.Wait()
	close(ids)
	seen := map[string]bool{}
	for id := range ids {
		seen[id] = true
	}
	if len(seen) != 1 || seen[""] {
		t.Fatalf("repair items %v", seen)
	}
}

// An item never waits on a collision with one that already waits for it,
// also through a third: nobira's I-106 (the repair) waited for I-92, which
// waited for I-4, which waited for I-106, and the owner was asked every 20
// minutes. The one the others wait for goes first.
func TestCollisionNeverWaitsInACycle(t *testing.T) {
	g := &testkit.FakeGit{Collide: map[string][]string{"*": {"scripts/x.sh"}}}
	e := newEnv(t, withFakeGit(g))
	repair := e.ready("simple", "repair", "x")
	middle := e.ready("simple", "middle", "x")
	first := e.ready("simple", "goes first", "x")
	e.p.mu.Lock()
	for id, deps := range map[string][]string{first.ID: {middle.ID}, middle.ID: {repair.ID}} {
		it := e.p.state.Items[id]
		it.Status, it.Branch, it.Priority, it.Deps = domain.StatusInProgress, "barnraise/"+id, domain.P0, deps
	}
	r := e.p.state.Items[repair.ID]
	r.Status, r.Branch, r.Priority = domain.StatusInProgress, "barnraise/"+repair.ID, domain.P1
	e.p.mu.Unlock()
	snap := e.p.Snapshot()
	if other, _ := e.svc.olderCollision(e.ctx, e.p, snap.Items[repair.ID], "head", []string{"scripts/x.sh"}); other != "" {
		t.Fatalf("the repair waits for %s, which waits for it through %s", other, middle.ID)
	}
	// Without the cycle the older, higher one still goes first.
	e.p.mu.Lock()
	e.p.state.Items[middle.ID].Deps = nil
	e.p.mu.Unlock()
	if other, _ := e.svc.olderCollision(e.ctx, e.p, e.p.Snapshot().Items[repair.ID], "head", []string{"scripts/x.sh"}); other == "" {
		t.Fatal("no cycle: the repair waits for the one that goes first")
	}
}

// A collision only in the project's shared files (a generated contract every
// item rewrites) does not make an item wait: the merge queue settles it.
// nobira I-92, I-52 and I-46 waited five days behind I-4 for
// mobile/src/api/gerado/contrato.ts, listed in scheduling.shared_files.
func TestCollisionInSharedFilesDoesNotWait(t *testing.T) {
	g := &testkit.FakeGit{Collide: map[string][]string{"*": {"gen/contract.ts"}}}
	e := newEnv(t, withFakeGit(g), withCfg(func(c *domain.ProjectConfig) { c.Scheduling.SharedFiles = []string{"gen/**"} }))
	older := e.ready("simple", "older", "x")
	later := e.ready("simple", "later", "x")
	e.p.mu.Lock()
	for _, id := range []string{older.ID, later.ID} {
		it := e.p.state.Items[id]
		it.Status, it.Branch = domain.StatusInProgress, "barnraise/"+id
	}
	e.p.mu.Unlock()
	if other, files := e.svc.olderCollision(e.ctx, e.p, e.p.Snapshot().Items[later.ID], "head", []string{"gen/contract.ts"}); other != "" {
		t.Fatalf("waits for %s over the shared %v", other, files)
	}
	g.Collide = map[string][]string{"*": {"gen/contract.ts", "src/a.ts"}}
	if other, files := e.svc.olderCollision(e.ctx, e.p, e.p.Snapshot().Items[later.ID], "head", []string{"gen/contract.ts", "src/a.ts"}); other != older.ID || len(files) != 1 || files[0] != "src/a.ts" {
		t.Fatalf("a collision in code still waits, on the code alone: %s %v", other, files)
	}
}
