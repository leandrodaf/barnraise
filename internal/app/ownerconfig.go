package app

import (
	"context"
	"path"
)

// ownerConfigChanges lists, for every barnraise.yaml the branch changed (the
// root's and each part's), the owner-only sections it changed against main.
// Agents may edit the rest of the file (checks, flows, scheduling, roles):
// locking all of it held a one-word fix of a check command for the owner to
// push by hand (nobira I-118).
func (s *Service) ownerConfigChanges(ctx context.Context, p *Project, main, head string) []string {
	g := p.Ports().Git
	if s.d.OwnerSections == nil || g == nil || main == "" || head == "" {
		return nil
	}
	files, err := g.ChangedFiles(ctx, main, head)
	if err != nil {
		return nil
	}
	var out []string
	for _, f := range files {
		if path.Base(f) != "barnraise.yaml" {
			continue
		}
		before, _ := g.Show(ctx, main, f)
		after, err := g.Show(ctx, head, f)
		if err != nil {
			after = nil // removed: every section it had changed
		}
		for _, sec := range s.d.OwnerSections(before, after) {
			out = append(out, f+" "+sec)
		}
	}
	return out
}
