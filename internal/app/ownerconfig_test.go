package app

import (
	"strings"
	"testing"

	"github.com/leandrodaf/barnraise/internal/config"
	"github.com/leandrodaf/barnraise/internal/domain"
	"github.com/leandrodaf/barnraise/internal/testkit"
)

// An agent changes barnraise.yaml on its branch like any file (a check's
// command), but a change to what widens its reach (the sandbox) goes back
// to it with what to do.
func TestAnItemMayChangeTheConfigButNotItsOwnReach(t *testing.T) {
	const yml = "project: demo\nchecks:\n  gate: {run: make check}\nsandbox:\n  ports: [8081]\n"
	for _, c := range []struct {
		name, after string
		sentBack    bool
	}{
		{"a check's command", strings.Replace(yml, "make check", "bash scripts/check.sh", 1), false},
		{"the sandbox", strings.Replace(yml, "[8081]", "[8081, 22]", 1), true},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, withGit(), withFiles(map[string]string{"README.md": "# demo\n", "barnraise.yaml": yml}))
			e.svc.d.OwnerSections = config.OwnerSectionChanges
			it := e.ready("simple", "change the config", "x")
			e.next("implementer", it.ID)
			e.workspace(it.ID, map[string]string{"barnraise.yaml": c.after, "app.go": "package app\n"})
			e.mustDeliver(it.ID, domain.Delivery{})
			e.drive(it.ID)
			got := e.item(it.ID)
			back := false
			for _, r := range got.Rework {
				if strings.Contains(r.Reason, "sandbox") && strings.Contains(r.Reason, "owner") {
					back = true
				}
			}
			if back != c.sentBack {
				t.Fatalf("sent back %v, want %v: %+v", back, c.sentBack, got.Rework)
			}
		})
	}
}

// A barnraise.yaml that came through main is read again by itself; one
// edited by hand in the root still waits for the owner.
func TestConfigFollowsMain(t *testing.T) {
	e := newEnv(t, withGit(), withFiles(map[string]string{"barnraise.yaml": "project: demo\n"}))
	if err := e.svc.RecordTrust(e.ctx, "demo", "test"); err != nil {
		t.Fatal(err)
	}
	if e.svc.ConfigFollowsMain(e.ctx, "demo") {
		t.Fatal("nothing changed")
	}
	testkit.WriteFile(t, e.repo.Root, "barnraise.yaml", "project: demo\nquestions: {decide_after: 20m}\n")
	if e.svc.ConfigFollowsMain(e.ctx, "demo") {
		t.Fatal("a hand edit is not main's")
	}
	testkit.RunGit(t, e.repo.Root, "commit", "-qam", "merged")
	testkit.RunGit(t, e.repo.Root, "push", "-q", "origin", "main")
	if !e.svc.ConfigFollowsMain(e.ctx, "demo") {
		t.Fatal("main's barnraise.yaml is read again")
	}
}
