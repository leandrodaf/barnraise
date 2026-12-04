package app

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/leandrodaf/barnraise/internal/domain"
	"github.com/leandrodaf/barnraise/internal/ports"
)

// olderCollision finds the item that goes before it (domain.GoesFirst: the
// higher priority, then the older) and is not on main yet, whose branch
// cannot land together with head: the two change the same lines. That one
// goes first and this one waits for it, instead of both
// going on and the later one being sent back round after round to resolve
// against each new state of the other (one-more-bastion I-124 lost hours
// to items that kept changing its files). Mechanical conflicts do not count,
// nor do the project's shared files (scheduling.shared_files): the merge
// queue settles those, and waiting on a generated contract every item
// rewrites held nobira I-92, I-52 and I-46 behind I-4 for five days.
func (s *Service) olderCollision(ctx context.Context, p *Project, it *domain.Item, head string, files []string) (string, []string) {
	col, ok := p.Ports().Git.(ports.Collider)
	if !ok || head == "" || len(files) == 0 {
		return "", nil
	}
	snap := p.Snapshot()
	var others []*domain.Item
	for _, o := range snap.ItemList() {
		if o.ID == it.ID || o.Branch == "" || (o.Status != domain.StatusInProgress && o.Status != domain.StatusQueued && o.Status != domain.StatusBlocked) {
			continue
		}
		if !domain.GoesFirst(o, it) || reaches(snap.Items, o.ID, it.ID, map[string]bool{}) {
			// One order for all: never two items waiting for each other, also
			// through a third (nobira I-106 waited for I-92, which waited for
			// I-4, which waited for I-106: a question to the owner every 20 min).
			continue
		}
		if len(o.FilesTouched) > 0 && !domain.FilesOverlap(files, o.FilesTouched) {
			continue // what it delivered so far touches none of these files
		}
		others = append(others, o)
	}
	sort.Slice(others, func(i, j int) bool { return domain.GoesFirst(others[i], others[j]) })
	for _, o := range others {
		for _, ref := range []string{o.Branch, "origin/" + o.Branch} {
			if left, err := col.Collisions(ctx, ref, head); err == nil {
				if left = p.Cfg().Scheduling.Exclusive(codeOnly(left)); len(left) > 0 {
					return o.ID, left
				}
				break
			}
		}
	}
	return "", nil
}

// collisionReason is the blocked step's reason, one sentence.
func collisionReason(other string, files []string) string {
	return fmt.Sprintf("its changes collide with %s, which goes first (higher priority or started earlier) and is not on main yet, in %s: it waits for %s to land, then this step runs again and the merge queue settles the rest",
		other, strings.Join(files, ", "), other)
}

// docExt are prose files: two items rewriting one sentence of a document
// resolve it in a minute at the rebase, while waiting held one-more-bastion's
// I-238 for hours behind I-234 behind I-231 (still being written) over a
// sentence of concept/state-ownership.md every refactoring item edits.
var docExt = map[string]bool{".md": true, ".rst": true, ".adoc": true}

// codeOnly drops the prose files from a collision: only code makes an item wait.
func codeOnly(files []string) []string {
	var out []string
	for _, f := range files {
		if !docExt[strings.ToLower(filepath.Ext(f))] {
			out = append(out, f)
		}
	}
	return out
}

// proseOnly reports conflicts that are all in prose files (none: false).
func proseOnly(files []string) bool {
	return len(files) > 0 && len(codeOnly(files)) == 0
}
