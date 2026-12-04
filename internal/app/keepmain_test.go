package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/leandrodaf/barnraise/internal/domain"
	"github.com/leandrodaf/barnraise/internal/testkit"
)

// An item whose worktree was made before the owner changed a CI workflow
// and a test kept the old content on disk (the sandbox shows both to the
// agent as read-only, so its rebase cannot update them), and its step
// committed that. Its delivery keeps main's workflow and test; its
// own change, a new test and an unlocked file it was given land.
func TestAnItemCannotPutBackFilesItCouldNotWrite(t *testing.T) {
	e := newEnv(t, withGit(), withFiles(map[string]string{".github/workflows/ci.yml": "old: 1\n", "tests/a.gd": "old test\n", "tests/b.gd": "b\n", "a.go": "a\n"}))
	e.cfg.Policy = domain.DefaultPolicy()
	e.cfg.Policy.LockExisting = []string{"**/tests/**"} // a project's policy.lock_existing
	it := e.create(NewItem{Title: "Change a.go", Kind: "simple", Criteria: crit(ears), Priority: "P1"})
	dir := e.workspace(it.ID, nil)
	// The owner moves main on: the CI workflow and the test change there.
	testkit.WriteFile(t, e.repo.Root, ".github/workflows/ci.yml", "new: 2\n")
	testkit.WriteFile(t, e.repo.Root, "tests/a.gd", "new test\n")
	testkit.RunGit(t, e.repo.Root, "commit", "-qam", "owner settings")
	testkit.RunGit(t, e.repo.Root, "push", "-q", "origin", "main")
	main := strings.TrimSpace(testkit.RunGit(t, e.repo.Root, "rev-parse", "HEAD"))
	// The item's branch: its change, plus the old files it carried along.
	testkit.WriteFile(t, dir, "a.go", "a changed\n")
	testkit.WriteFile(t, dir, "tests/new.gd", "a new test\n")
	testkit.WriteFile(t, dir, "tests/b.gd", "b changed (unlocked)\n")
	testkit.RunGit(t, dir, "add", "-A")
	testkit.RunGit(t, dir, "commit", "-qm", "work")
	testkit.RunGit(t, dir, "rebase", "-q", "-X", "ours", main)
	testkit.WriteFile(t, dir, ".github/workflows/ci.yml", "old: 1\n")
	testkit.WriteFile(t, dir, "tests/a.gd", "old test\n")
	testkit.RunGit(t, dir, "commit", "-qam", "safety commit")
	e.mutate(it.ID, func(x *domain.Item) { x.Unlocked = []string{"tests/b.gd"} })

	if err := e.svc.keepMainFiles(e.ctx, e.p, e.item(it.ID), dir, main); err != nil {
		t.Fatal(err)
	}
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if read(".github/workflows/ci.yml") != "new: 2\n" || read("tests/a.gd") != "new test\n" {
		t.Fatalf("main's files must stay: ci.yml %q tests/a.gd %q", read(".github/workflows/ci.yml"), read("tests/a.gd"))
	}
	if read("a.go") != "a changed\n" || read("tests/new.gd") != "a new test\n" || read("tests/b.gd") != "b changed (unlocked)\n" {
		t.Fatal("the item's own change, its new test and its unlocked file land")
	}
	if out := testkit.RunGit(t, dir, "status", "--porcelain"); strings.TrimSpace(out) != "" {
		t.Fatalf("the restore is committed: %s", out)
	}
	if got := testkit.RunGit(t, dir, "diff", "--name-only", main, "HEAD"); strings.Contains(got, ".github/workflows/ci.yml") || strings.Contains(got, "tests/a.gd") {
		t.Fatalf("the change still carries protected files:\n%s", got)
	}
}
