package app

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sort"
	"strings"
	"time"

	"github.com/leandrodaf/barnraise/internal/domain"
	"github.com/leandrodaf/barnraise/internal/ports"
)

// Slot is an agent position on this machine: a role, ready to run.
type Slot struct {
	Agent    string         `json:"agent"`
	Role     string         `json:"role"`
	Machine  domain.Machine `json:"machine"`
	Reviewer bool           `json:"reviewer"`
}

// Assignment is the work handed to an agent slot.
type Assignment struct {
	Project string         `json:"project"`
	Item    *domain.Item   `json:"item"`
	Step    domain.StepDef `json:"step"`
	New     bool           `json:"new"` // freshly claimed
}

// laneWindow is how far back the scheduler counts claims per lane.
const laneWindow = 7 * 24 * time.Hour

// stepRole returns the role that works on a step (agent steps and
// approvals by a role), or "" for steps the driver runs.
func stepRole(st domain.StepDef) string {
	switch st.Type {
	case domain.StepAgent:
		return st.Role
	case domain.StepApproval:
		if st.Approver != "owner" {
			return st.Approver
		}
	}
	return ""
}

// NextWork picks the next work for a slot: first a step of an item this
// machine already holds, then a new item by capacity split, focus,
// dependencies and file overlap, reserved atomically in the arbiter.
func (s *Service) NextWork(ctx context.Context, project string, slot Slot) (*Assignment, error) {
	return s.nextWorkSkipping(ctx, project, slot, nil)
}

// nextWorkSkipping is NextWork that leaves out the items in skip: the ones
// whose session could not start in this pass, so the slot takes the next
// one instead of standing behind them.
func (s *Service) nextWorkSkipping(ctx context.Context, project string, slot Slot, skip map[string]bool) (*Assignment, error) {
	p, err := s.Project(project)
	if err != nil {
		return nil, err
	}
	if on, _ := s.runtime.StandbyIn(p.Name); on {
		return nil, ErrStandby
	}
	p.mu.Lock()
	if p.state.Paused {
		p.mu.Unlock()
		return nil, ErrPaused
	}
	if a := s.heldWorkLocked(p, slot, skip); a != nil {
		p.running[a.Item.ID] = slot.Agent
		p.mu.Unlock()
		return a, nil
	}
	cands := s.candidatesLocked(p, slot)
	p.mu.Unlock()

	// The analyst refines drafts when nothing else is there for it, and
	// before anything less urgent than a P0 draft: an urgent draft (a
	// broken main, a repair) no longer waits behind a P2 plan to approve.
	if slot.Role == "analyst" && (len(cands) == 0 || (cands[0].Priority != domain.P0 && s.hasP0Draft(p))) {
		if a := s.refineWork(p, slot); a != nil {
			return a, nil
		}
	}
	for _, it := range cands {
		if skip[it.ID] {
			continue
		}
		if ok := s.validBeforeStart(ctx, p, it); !ok {
			p.mu.Lock()
			s.noteWaitLocked(p, it.ID, slot.Role, "the check before start found it no longer valid")
			p.mu.Unlock()
			continue
		}
		a, err := s.claim(ctx, p, it.ID, slot)
		if errors.Is(err, ports.ErrTaken) || errors.Is(err, ErrConflict) {
			p.mu.Lock()
			s.noteWaitLocked(p, it.ID, slot.Role, "claim refused: "+err.Error())
			p.mu.Unlock()
			continue
		}
		if err != nil {
			return nil, err
		}
		return a, nil
	}
	// Every candidate was skipped (stale before start, its claim refused):
	// the analyst refines a draft instead of standing idle. Before, a ready
	// item that kept being skipped held every draft back forever.
	if slot.Role == "analyst" && len(cands) > 0 {
		if a := s.refineWork(p, slot); a != nil {
			return a, nil
		}
	}
	return nil, ErrNoWork
}

// hasP0Draft reports a P0 draft that waits for its refine.
func (s *Service) hasP0Draft(p *Project) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, it := range p.state.Items {
		if it.Status == domain.StatusDraft && it.Priority == domain.P0 && it.WaitingQuestion == "" {
			if v, ok := p.refined[it.ID]; !ok || v != it.Version {
				return true
			}
		}
	}
	return false
}

// RefineStep is the analyst's work on draft items: EARS criteria tied to
// checks, anchors, and questions to the owner instead of guesses.
const RefineStep = "refine"

// refineWork hands a draft item to an idle analyst, at most once per version.
// Drafts have no claim: refining them is a duty of the cluster, done only
// by the machine that holds the housekeeping lease. Otherwise every
// machine's analyst refined the same draft at once.
func (s *Service) refineWork(p *Project, slot Slot) *Assignment {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.Ports().Arbiter != nil {
		if _, held := p.leases[HousekeepingKey]; !held {
			return nil
		}
	}
	if p.refined == nil {
		p.refined = map[string]int{}
	}
	var best *domain.Item
	for _, it := range p.state.Items {
		if it.Status != domain.StatusDraft || it.WaitingQuestion != "" {
			continue
		}
		if _, busy := p.running[it.ID]; busy {
			continue
		}
		if v, ok := p.refined[it.ID]; ok && v == it.Version {
			continue // already refined at this version; it waits for a person
		}
		if best == nil || it.Priority < best.Priority || (it.Priority == best.Priority && it.CreatedAt.Before(best.CreatedAt)) {
			best = it
		}
	}
	if best == nil {
		return nil
	}
	p.refined[best.ID] = best.Version
	p.running[best.ID] = slot.Agent
	return &Assignment{Project: p.Name, Item: best.Clone(), Step: domain.StepDef{Name: RefineStep, Type: domain.StepAgent, Role: "analyst"}}
}

// forgetRefine lets a draft be refined again at its current version: the
// refine that was handed out never started (no account with capacity, a
// workspace error), and otherwise the draft would wait for a person to edit
// it before any analyst looked at it again.
func (s *Service) forgetRefine(p *Project, itemID string) {
	p.mu.Lock()
	delete(p.refined, itemID)
	p.mu.Unlock()
}

// heldWorkLocked finds a step of a held item that wants this role.
func (s *Service) heldWorkLocked(p *Project, slot Slot, skip map[string]bool) *Assignment {
	var best *domain.Item
	var bestStep domain.StepDef
	blocks := blockingCounts(p.state.Items)
	for _, it := range p.state.Items {
		if skip[it.ID] {
			continue
		}
		// A ready item this machine holds is its work too: no other machine
		// may claim it, so nobody ran nobira I-68 for four days.
		if (it.Status != domain.StatusInProgress && it.Status != domain.StatusReady) || it.Claim == nil || it.Claim.Machine != s.d.Machine || it.Parked {
			continue
		}
		if _, busy := p.running[it.ID]; busy {
			continue
		}
		if it.Alt != nil && it.Alt.A != nil {
			continue // attempt a delivered; the second attempt decides when it ends
		}
		if !it.DepsSatisfied(func(id string) *domain.Item { return p.state.Items[id] }) {
			continue // its step waits for other items to land
		}
		f, err := p.Cfg().FlowOf(it.Kind, it.Area)
		if err != nil {
			continue
		}
		st, ok := f.Step(it.Step)
		if !ok || stepRole(st) != slot.Role {
			continue
		}
		if !s.machineFits(p, slot.Role, slot.Machine) || !itemFits(p.Cfg(), it, slot.Role, slot.Machine) {
			continue
		}
		// The most urgent first; among equals, the one more items wait for,
		// then the one waiting longest.
		if best == nil || it.Priority < best.Priority ||
			(it.Priority == best.Priority && (blocks[it.ID] > blocks[best.ID] ||
				blocks[it.ID] == blocks[best.ID] && it.StepStartedAt.Before(best.StepStartedAt))) {
			best, bestStep = it, st
		}
	}
	if best == nil {
		return nil
	}
	return &Assignment{Project: p.Name, Item: best.Clone(), Step: bestStep}
}

func (s *Service) machineFits(p *Project, role string, m domain.Machine) bool {
	r, ok := p.Cfg().Roles[role]
	if !ok {
		return false
	}
	for _, need := range r.Needs {
		if !m.HasLabel(need) {
			return false
		}
	}
	return true
}

// candidatesLocked returns new items whose first step this role runs,
// ordered by lane choice and priority.
func (s *Service) candidatesLocked(p *Project, slot Slot) []*domain.Item {
	if !s.machineFits(p, slot.Role, slot.Machine) {
		return nil
	}
	now := s.d.Clock.Now()
	items := p.state.ItemList()
	focus := p.state.Focus
	focusActive := focus.Active(items, now)
	type held struct {
		it    *domain.Item
		files []string
	}
	var inProgressFiles []held
	for _, it := range items {
		if it.Status != domain.StatusInProgress && it.Status != domain.StatusQueued {
			continue
		}
		// An item parked behind another one (its dependencies or a collision
		// have not landed) and with no agent on it (a machine's lease is not an agent) holds no files: nobira's
		// ready items waited for days behind items that themselves waited for
		// a third. If both end up changing the same lines, the collision check
		// orders them then.
		if it.Status == domain.StatusInProgress && (it.Claim == nil || it.Claim.Agent == "") && (len(it.CollisionWaits) > 0 ||
			!it.DepsSatisfied(func(id string) *domain.Item { return p.state.Items[id] })) {
			continue
		}
		inProgressFiles = append(inProgressFiles, held{it, p.Cfg().Scheduling.Exclusive(domain.PredictedFiles(it))})
	}
	byLane := map[domain.Lane][]*domain.Item{}
	hasP0 := false
	for _, it := range items {
		if it.Status != domain.StatusReady || it.Claim != nil {
			continue
		}
		watch := it.Priority == domain.P0 || (focusActive && focus.Includes(it))
		why := func(reason string) {
			if watch {
				s.noteWaitLocked(p, it.ID, slot.Role, reason)
			}
		}
		if len(it.HeldBy) > 0 {
			why("a person holds its issue in the tracker")
			continue // a person took its issue in the tracker
		}
		if !itemFits(p.Cfg(), it, slot.Role, slot.Machine) {
			why("this machine lacks what it needs: " + strings.Join(itemNeeds(p.Cfg(), it), ", "))
			continue // it needs what this machine lacks (a virtual display)
		}
		if it.Parked && focusActive && !focus.Includes(it) {
			continue
		}
		if !it.DepsSatisfied(func(id string) *domain.Item { return p.state.Items[id] }) {
			why("its dependencies have not landed")
			continue
		}
		f, err := p.Cfg().FlowOf(it.Kind, it.Area)
		if err != nil {
			why("no flow: " + err.Error())
			continue
		}
		start := it.Step
		if start == "" {
			start = f.First()
		}
		st, ok := f.Step(start)
		if !ok {
			continue
		}
		role := stepRole(st)
		if role != "" && role != slot.Role {
			why("its step " + start + " is for the " + role)
			continue
		}
		if role == "" && slot.Role != firstAgentRole(f) {
			continue // driver steps first: any implementer may claim it
		}
		pf := p.Cfg().Scheduling.Exclusive(domain.PredictedFiles(it))
		overlap := false
		overlapWith := ""
		for _, other := range inProgressFiles {
			// An item that waits for this one to land cannot hold its files
			// against it: each would wait for the other forever.
			if dependsOn(p.state.Items, other.it, it.ID) {
				continue
			}
			if domain.FilesOverlap(pf, other.files) {
				overlap = true
				overlapWith = other.it.ID
				break
			}
		}
		if overlap {
			// Said for every item, not only the watched ones: in nobira eight
			// ready items waited in silence behind items parked at a step
			// that touch the same hot files (docs, a generated contract); the
			// fix is scheduling.shared_files, and the owner only finds it here.
			s.noteWaitLocked(p, it.ID, slot.Role, "files in use by "+overlapWith+" (a file many items touch can go in scheduling.shared_files)")
			continue
		}
		if their := s.foreignOverlapLocked(p, pf); their != "" {
			s.noteForeignWaitLocked(p, it.ID, their)
			continue
		}
		// Self-improvement only runs with the owner's approval (it came from an approved proposal).
		byLane[it.Lane] = append(byLane[it.Lane], it)
		if it.Lane == domain.LaneBugs && it.Priority == domain.P0 {
			hasP0 = true
		}
	}
	usage := domain.LaneUsage{}
	selfWeek := 0
	for _, it := range items {
		// Count only items that actually started.
		started := firstStart(it)
		if started.IsZero() || now.Sub(started) > laneWindow {
			continue
		}
		usage[it.Lane]++
		if it.Lane == domain.LaneSelf && now.Sub(started) <= 7*24*time.Hour {
			selfWeek++
		}
	}
	capacity := p.Cfg().Capacity
	if focusActive && focus.Share > 0 && focus.Share != capacity.Goal {
		// The focus takes its share from the goal lane; the rest is split proportionally.
		rest := 100 - focus.Share
		other := capacity.Bugs + capacity.Improvements
		if other > 0 {
			capacity.Bugs = capacity.Bugs * rest / other
			capacity.Improvements = rest - capacity.Bugs
		}
		capacity.Goal = focus.Share
	}
	// In each lane, the item more open items wait for goes first: one that
	// unblocks three others is worth more now than one nobody waits for. A
	// P0 still comes before everything.
	blocks := blockingCounts(p.state.Items)
	for _, list := range byLane {
		sort.SliceStable(list, func(i, j int) bool {
			a, b := list[i], list[j]
			if (a.Priority == domain.P0) != (b.Priority == domain.P0) {
				return a.Priority == domain.P0
			}
			if blocks[a.ID] != blocks[b.ID] {
				return blocks[a.ID] > blocks[b.ID]
			}
			return a.Priority < b.Priority
		})
	}
	var out []*domain.Item
	remaining := map[domain.Lane][]*domain.Item{}
	maps.Copy(remaining, byLane)
	for len(remaining) > 0 {
		avail := map[domain.Lane]bool{}
		for l, list := range remaining {
			if len(list) > 0 {
				avail[l] = true
			}
		}
		lane, ok := domain.PickLane(capacity, usage, avail, selfWeek, hasP0)
		if !ok {
			break
		}
		list := remaining[lane]
		if lane == domain.LaneGoal && focusActive {
			list = focusFirst(list, focus)
		}
		out = append(out, list...)
		delete(remaining, lane)
		hasP0 = false
	}
	return out
}

func focusFirst(list []*domain.Item, f *domain.Focus) []*domain.Item {
	var in, rest []*domain.Item
	for _, it := range list {
		if f.Includes(it) {
			in = append(in, it)
		} else {
			rest = append(rest, it)
		}
	}
	return append(in, rest...)
}

func firstStart(it *domain.Item) time.Time {
	if it.Claim != nil && !it.Claim.Since.IsZero() {
		return it.Claim.Since
	}
	if !it.IntegratedAt.IsZero() {
		return it.IntegratedAt
	}
	return time.Time{}
}

func firstAgentRole(f *domain.Flow) string {
	for _, st := range f.Steps {
		if r := stepRole(st); r != "" {
			return r
		}
	}
	return ""
}

// claim reserves the item in the arbiter and starts its first step.
func (s *Service) claim(ctx context.Context, p *Project, id string, slot Slot) (*Assignment, error) {
	var lease, issue ports.Lease
	if p.Ports().Arbiter != nil {
		l, err := p.Ports().Arbiter.Claim(ctx, claimKey(id), s.d.Machine)
		if errors.Is(err, ports.ErrTaken) {
			// The item is ready and nobody claims it in the state, yet its
			// lease is still there: one a machine left behind (a restart lost
			// the lease before the step released it). Nobody renews it, so it
			// is taken over once unchanged for a ttl; before, the item waited
			// forever ("claim refused: already held by another machine").
			if snap := p.Snapshot().Items[id]; snap != nil && snap.Status == domain.StatusReady && snap.Claim == nil {
				l, err = p.Ports().Arbiter.TakeOver(ctx, claimKey(id), s.d.Machine, p.Cfg().Lease.TTL)
			}
		}
		if err != nil {
			return nil, err
		}
		lease = l
		// The tracker entry too: a Barnraise not paired with this one may
		// have adopted the same issue under another id.
		if snap := p.Snapshot().Items[id]; snap != nil {
			if key := issueClaimKey(snap.TrackerRef); key != "" {
				il, err := p.Ports().Arbiter.Claim(ctx, key, s.d.Machine)
				if errors.Is(err, ports.ErrTaken) {
					// One that nobody renewed for a whole ttl was left by a
					// machine that stopped: it is free.
					if il, err = p.Ports().Arbiter.TakeOver(ctx, key, s.d.Machine, p.Cfg().Lease.TTL); err != nil {
						s.releaseLeaseValue(ctx, p, lease)
						s.d.Log.Info("the issue is taken by another Barnraise; the item waits", "project", p.Name, "item", id, "issue", snap.TrackerRef)
						return nil, ErrConflict
					}
				}
				if err != nil {
					s.releaseLeaseValue(ctx, p, lease)
					return nil, err
				}
				issue = il
			}
		}
	}
	release := func() {
		s.releaseLeaseValue(ctx, p, lease)
		s.releaseLeaseValue(ctx, p, issue)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	cur, ok := p.state.Items[id]
	if !ok || cur.Status != domain.StatusReady || cur.Claim != nil {
		release()
		return nil, ErrConflict
	}
	f, err := p.Cfg().FlowOf(cur.Kind, cur.Area)
	if err != nil {
		release()
		return nil, err
	}
	now := s.d.Clock.Now().UTC()
	var attached []*domain.Tweak
	if p.Cfg().Tweaks.AttachOnClaim && cur.Area != "" {
		attached = domain.PendingTweaks(p.state.TweakList(), cur.Area)
	}
	it, err := s.mutateItemLocked(ctx, p, id, domain.EvItemClaimed, slot.Agent, func(it *domain.Item) error {
		it.Status = domain.StatusInProgress
		it.Claim = &domain.Claim{Machine: s.d.Machine, Agent: slot.Agent, Since: now}
		it.Parked = false
		if it.Step == "" {
			it.Step = f.First()
		}
		it.StepStartedAt = now
		it.Attempts = 0
		if it.Branch == "" {
			it.Branch = domain.BranchName(it.ID, it.Title)
		}
		for _, t := range attached {
			it.Tweaks = append(it.Tweaks, t.Text)
		}
		return nil
	}, domain.Payload{})
	if err != nil {
		release()
		return nil, err
	}
	for _, t := range attached {
		tt := *t
		tt.ItemID = id
		_, _ = s.emitLocked(ctx, p, domain.EvTweakAttached, t.ID, "barnraise", domain.Payload{Tweak: &tt})
	}
	if p.Ports().Arbiter != nil {
		p.leases[id] = lease
		if issue.Key != "" {
			p.issueLeases[id] = issue
		}
	}
	st, _ := f.Step(it.Step)
	if stepRole(st) == slot.Role {
		p.running[id] = slot.Agent
	}
	s.announceClaim(p, it)
	return &Assignment{Project: p.Name, Item: it, Step: st, New: true}, nil
}

// validBeforeStart compares the item's validation base with main: if its
// anchors changed since, it goes through triage first.
func (s *Service) validBeforeStart(ctx context.Context, p *Project, it *domain.Item) bool {
	if p.Ports().Git == nil || it.Anchors.Base == "" || it.Anchors.Empty() {
		return true
	}
	main, err := p.Ports().Git.MainHead(ctx)
	if err != nil || main == it.Anchors.Base {
		return true
	}
	files, err := p.Ports().Git.ChangedFiles(ctx, it.Anchors.Base, main)
	if err != nil {
		return true
	}
	ch := domain.Change{Kind: "integration", Cause: "main " + short(main), Commit: main, Files: files}
	var graph domain.CallGraph
	if s.d.Knowledge != nil {
		graph = s.d.Knowledge.Graph()
	}
	if len(domain.FindImpacted(ch, []*domain.Item{it}, graph)) == 0 {
		_, _ = s.mutateItem(ctx, p, it.ID, domain.EvItemRevalidated, "barnraise", func(x *domain.Item) error {
			x.Anchors.Base = main
			x.ValidatedAt = s.d.Clock.Now().UTC()
			return nil
		}, domain.Payload{Note: "anchors untouched since the last validation"})
		return true
	}
	res, err := s.triageItems(ctx, p, ch, []*domain.Item{it})
	if err != nil {
		s.d.Log.Warn("triage before start failed; starting anyway", "item", it.ID, "err", err)
		return true
	}
	for _, r := range res {
		if r.ItemID == it.ID && r.Verdict != domain.TriageStillValid && r.Verdict != domain.TriageNeedsUpdate {
			return false
		}
	}
	return true
}

func short(sha string) string {
	if len(sha) > 8 {
		return sha[:8]
	}
	return sha
}

// releaseLease frees this machine's claim of an item.
func (s *Service) releaseLease(ctx context.Context, p *Project, id string) {
	p.mu.Lock()
	l, ok := p.leases[id]
	il, iok := p.issueLeases[id]
	delete(p.leases, id)
	delete(p.issueLeases, id)
	delete(p.running, id)
	p.mu.Unlock()
	if ok {
		s.releaseLeaseValue(ctx, p, l)
	}
	if iok {
		s.releaseLeaseValue(ctx, p, il)
	}
}

func (s *Service) releaseLeaseValue(ctx context.Context, p *Project, l ports.Lease) {
	if p.Ports().Arbiter == nil || l.Key == "" {
		return
	}
	if err := p.Ports().Arbiter.Release(ctx, l); err != nil && !errors.Is(err, ports.ErrNotHeld) {
		s.d.Log.Warn("release lease", "key", l.Key, "err", err)
	}
}

// doneRunning frees a held item for its next step, only if owner still holds the marker.
func (s *Service) doneRunning(p *Project, id, owner string) {
	p.mu.Lock()
	if cur, ok := p.running[id]; ok && (owner == "" || cur == owner) {
		delete(p.running, id)
	}
	p.mu.Unlock()
}

// ClaimForAgent is the MCP next_item: the agent's current item, or a new one.
func (s *Service) ClaimForAgent(ctx context.Context, project string, a Actor, m domain.Machine) (*Assignment, error) {
	if err := a.Require(ScopeClaim, project); err != nil {
		return nil, err
	}
	p, err := s.Project(project)
	if err != nil {
		return nil, err
	}
	if a.ItemID != "" {
		p.mu.Lock()
		it, ok := p.state.Items[a.ItemID]
		p.mu.Unlock()
		if ok && !it.Status.Terminal() {
			f, err := p.Cfg().FlowOf(it.Kind, it.Area)
			if err != nil {
				return nil, err
			}
			st, _ := f.Step(it.Step)
			return &Assignment{Project: p.Name, Item: it.Clone(), Step: st}, nil
		}
	}
	if a.Role == "" {
		return nil, fmt.Errorf("%w: next_item needs a role", ErrInvalid)
	}
	m.Name = s.d.Machine
	return s.NextWork(ctx, p.Name, Slot{Agent: a.Name, Role: a.Role, Machine: m})
}

// blockingCounts tells, for each item, how many open items wait for it,
// directly or through others.
func blockingCounts(items map[string]*domain.Item) map[string]int {
	dependents := map[string][]string{}
	for _, it := range items {
		if it.Status.Terminal() {
			continue
		}
		for _, d := range it.Deps {
			dependents[d] = append(dependents[d], it.ID)
		}
	}
	out := map[string]int{}
	for id := range items {
		seen := map[string]bool{}
		stack := append([]string(nil), dependents[id]...)
		for len(stack) > 0 {
			n := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if seen[n] || n == id {
				continue
			}
			seen[n] = true
			stack = append(stack, dependents[n]...)
		}
		out[id] = len(seen)
	}
	return out
}

// dependsOn reports whether item waits, directly or through other items,
// for the item with id to land.
func dependsOn(items map[string]*domain.Item, it *domain.Item, id string) bool {
	seen := map[string]bool{}
	stack := append([]string(nil), it.Deps...)
	for len(stack) > 0 {
		d := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if d == id {
			return true
		}
		if seen[d] {
			continue
		}
		seen[d] = true
		if dep := items[d]; dep != nil {
			stack = append(stack, dep.Deps...)
		}
	}
	return false
}

// noteWaitLocked logs once why a P0 or focus item that is ready does not
// start for a role: without it such an item waited in silence, "ready",
// while the whole project stood behind it.
func (s *Service) noteWaitLocked(p *Project, itemID, role, reason string) {
	if p.readyWaits == nil {
		p.readyWaits = map[string]string{}
	}
	key := itemID + "/" + role
	if p.readyWaits[key] == reason {
		return
	}
	p.readyWaits[key] = reason
	s.d.Log.Info("a ready item does not start", "project", p.Name, "item", itemID, "role", role, "why", reason)
}
