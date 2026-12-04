package domain

import (
	"testing"
	"time"
)

func TestGoesFirstPriorityThenAge(t *testing.T) {
	t0 := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	oldP2 := &Item{ID: "I-231", Priority: P2, CreatedAt: t0}
	newP0 := &Item{ID: "I-232", Priority: P0, CreatedAt: t0.Add(time.Hour)}
	if !GoesFirst(newP0, oldP2) || GoesFirst(oldP2, newP0) {
		t.Fatal("the P0 must go before the older P2")
	}
	newP2 := &Item{ID: "I-240", Priority: P2, CreatedAt: t0.Add(time.Hour)}
	if !GoesFirst(oldP2, newP2) || GoesFirst(newP2, oldP2) {
		t.Fatal("same priority: the older goes first")
	}
	twin := &Item{ID: "I-230", Priority: P2, CreatedAt: t0}
	if !GoesFirst(twin, oldP2) || GoesFirst(oldP2, twin) {
		t.Fatal("same priority and age: the id decides, one way only")
	}
}

func TestProposalsOnDifferentFilesAreNotDuplicates(t *testing.T) {
	a := &Proposal{ID: "P-2", Area: "arena", Title: "Narrow run_flow.gd and horde_march.gd to their state groups",
		Problem: "run_flow.gd and horde_march.gd take the whole Arena. Mark them in concept/state-ownership.md."}
	b := &Proposal{ID: "P-1", Area: "arena", Status: ProposalOpen, Title: "Narrow keeper_combat.gd and field_militia.gd to their state groups",
		Problem: "keeper_combat.gd and field_militia.gd take the whole Arena. Mark them in concept/state-ownership.md."}
	if m, dup := FindDuplicate(a, []*Proposal{b}, nil); dup {
		t.Fatalf("different scripts matched %v", m)
	}
	c := &Proposal{ID: "P-3", Area: "arena", Title: "Narrow keeper_combat.gd and field_militia.gd to state groups",
		Problem: "keeper_combat.gd and field_militia.gd take the whole Arena. Mark them in concept/state-ownership.md."}
	if _, dup := FindDuplicate(c, []*Proposal{b}, nil); !dup {
		t.Fatal("the same scripts and words must still match")
	}
	it := &Item{ID: "I-1", Area: "arena", Status: StatusReady, Title: "Narrow keeper_combat.gd and field_militia.gd to state groups", Body: b.Problem}
	if _, dup := FindDuplicate(a, nil, []*Item{it}); dup {
		t.Fatal("an item on other scripts matched")
	}
	if !apartFiles("fix a.gd", "fix b.gd") || apartFiles("no files", "fix b.gd") {
		t.Fatal("apartFiles")
	}
}

func TestGrantedDenyWriteFiles(t *testing.T) {
	pol := DefaultPolicy()
	pol.Worktree = "/wt"
	pol.DenyWrite = append(pol.DenyWrite, "scripts/etapas-por-caminho")
	edit := func(rel string) Decision {
		return pol.Decide(ToolCall{Tool: "Edit", Paths: []string{"/wt/" + rel}, Write: true}, func(string) bool { return true })
	}
	if edit("scripts/etapas-por-caminho").Allow {
		t.Fatal("the project's deny_write holds without a grant")
	}
	pol.Granted = []string{"scripts/etapas-por-caminho", ".barnraise/roles/a.md", ".github/workflows/ci.yml"}
	if !edit("scripts/etapas-por-caminho").Allow {
		t.Fatal("the owner's grant opens the project's own file")
	}
	if edit(".barnraise/roles/a.md").Allow || edit(".github/workflows/ci.yml").Allow {
		t.Fatal("Barnraise's fixed paths stay denied whatever is granted")
	}
	if Grantable(nil, "x") || !Grantable([]string{"x"}, "x") || Grantable([]string{".barnraise/a"}, ".barnraise/a") {
		t.Fatal("Grantable")
	}
}
