package app

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/leandrodaf/barnraise/internal/domain"
)

// The project's notes (domain/note.go): proposed by agents with the note
// tool, kept on the item, written to .barnraise/memories when the item is
// integrated, and given to the next agents whose items touch the same files
// or areas. They are read from main itself, so every machine and every
// cluster on the repository gives agents the same notes.

const (
	// notesLimit bounds the active notes; past it the least confirmed,
	// oldest ones are retired (their files stay, marked retired).
	notesLimit = 60
	// notesInPrompt and notesPromptChars bound what one prompt gets.
	notesInPrompt    = 4
	notesPromptChars = 2400
	// noteExcerpt is how much of a note's body a prompt carries; the whole
	// note is one file read away.
	noteExcerpt = 320
	// A new note is reviewed after noteFirstReview unless items confirm it;
	// each confirmation pushes the date by noteConfirmReview.
	noteFirstReview   = 60 * 24 * time.Hour
	noteConfirmReview = 120 * 24 * time.Hour
)

// RecordNote keeps a note an agent proposes on the item it works on.
func (s *Service) RecordNote(ctx context.Context, project string, a Actor, itemID string, np domain.NoteProposal) (*domain.Item, error) {
	p, err := s.Project(project)
	if err != nil {
		return nil, err
	}
	if err := a.Require(ScopeJournal, p.Name); err != nil {
		return nil, err
	}
	if itemID == "" {
		itemID = a.ItemID
	}
	id, err := domain.NormalizeItemID(itemID)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	np, err = domain.NormalizeNote(np)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	np.By, np.At = actorName(a), s.d.Clock.Now().UTC()
	return s.mutateItem(ctx, p, id, domain.EvItemUpdated, actorName(a), func(it *domain.Item) error {
		if it.Status.Terminal() {
			return fmt.Errorf("%w: %s is %s: a note lands with an item's work", ErrConflict, it.ID, it.Status)
		}
		for i, cur := range it.Notes {
			n := &domain.Note{Title: cur.Title, Body: cur.Body, Files: cur.Files, Areas: cur.Areas}
			if n.SameNote(np) {
				it.Notes[i] = np // the newer wording of the same note
				return nil
			}
		}
		if len(it.Notes) >= domain.NotesPerItem {
			return fmt.Errorf("%w: an item keeps at most %d notes; keep the ones the next agent most needs", ErrInvalid, domain.NotesPerItem)
		}
		it.Notes = append(it.Notes, np)
		return nil
	}, domain.Payload{Note: "note proposed: " + np.Title})
}

// notesCache keeps the notes read at one revision of main.
type notesCache struct {
	mu   sync.Mutex
	rev  map[string]string // project -> revision read
	list map[string][]*domain.Note
}

var readNotes = &notesCache{rev: map[string]string{}, list: map[string][]*domain.Note{}}

// notesAt reads the notes at a revision, from git itself: the notes file,
// and the markdown notes of the earlier format the file has not replaced.
func (s *Service) notesAt(ctx context.Context, p *Project, rev string) []*domain.Note {
	g := p.Ports().Git
	if g == nil || rev == "" {
		return nil
	}
	key := p.Name
	readNotes.mu.Lock()
	if readNotes.rev[key] == rev {
		out := readNotes.list[key]
		readNotes.mu.Unlock()
		return out
	}
	readNotes.mu.Unlock()
	var legacy []*domain.Note
	if files, err := g.ListFiles(ctx, rev, domain.LegacyNotesDir); err == nil {
		for _, f := range files {
			if !strings.HasSuffix(f, ".md") || strings.EqualFold(path.Base(f), "README.md") {
				continue
			}
			if b, err := g.Show(ctx, rev, f); err == nil {
				legacy = append(legacy, domain.ParseNote(f, string(b)))
			}
		}
	}
	var stored []*domain.Note
	if g.ExistsAt(ctx, rev, domain.NotesFile) {
		if b, err := g.Show(ctx, rev, domain.NotesFile); err == nil {
			stored, _ = domain.ParseNotesFile(string(b))
		}
	}
	out := mergeNotes(stored, legacy)
	readNotes.mu.Lock()
	readNotes.rev[key], readNotes.list[key] = rev, out
	readNotes.mu.Unlock()
	return out
}

// mergeNotes are the stored notes and the legacy ones the store has not
// replaced (the store wins on the same id).
func mergeNotes(stored, legacy []*domain.Note) []*domain.Note {
	have := map[string]bool{}
	out := append([]*domain.Note(nil), stored...)
	for _, n := range stored {
		have[n.ID] = true
	}
	for _, n := range legacy {
		if !have[n.ID] {
			out = append(out, n)
		}
	}
	return out
}

// notesPrompt is the prompt part with the notes that concern an item.
// When agent is set (a session's prompt, not a preview) the ranking is
// recorded as a retrieval (knowledge.go), with its whole trace.
func (s *Service) notesPrompt(ctx context.Context, p *Project, it *domain.Item, agent, step string) string {
	g := p.Ports().Git
	if g == nil {
		return ""
	}
	main, err := g.MainHead(ctx)
	if err != nil {
		return ""
	}
	notes := s.notesAt(ctx, p, main)
	if len(notes) == 0 {
		return ""
	}
	files := append(append([]string(nil), it.Anchors.Files...), it.FilesTouched...)
	files = append(files, domain.PredictedFiles(it)...)
	areas := append([]string{it.Area}, it.Anchors.Areas...)
	text := it.Title + " " + it.Body
	for _, c := range it.Criteria {
		text += " " + c.Text
	}
	snap := p.Snapshot()
	now := s.d.Clock.Now()
	q := domain.NoteQuery{Files: domain.Dedupe(files), Areas: areas, Text: text, Now: now, Limit: notesInPrompt, Stats: snap.NoteStats, Step: step}
	if fg := s.fileGraph(p); fg != nil {
		q.Neighbors = func(f string) []string { return fg.FileNeighbors(f, 8) }
	}
	picked, hits, reached := domain.RankNotesTrace(notes, q)
	// Every session's prompt is recorded, even one that got no note: the
	// notes an agent must rate are those of its own prompt, never those an
	// earlier session of the same agent got.
	if agent != "" {
		r := &domain.Retrieval{ID: fmt.Sprintf("%s#%s@%d", it.ID, agent, now.Unix()), ItemID: it.ID, Agent: agent, Step: step, At: now.UTC(),
			Seeds: q.Files, Neighbors: reached, Hits: hits}
		if len(r.Seeds) > 30 {
			r.Seeds = r.Seeds[:30]
		}
		if _, err := s.emit(ctx, p, domain.EvKnowledgeRetrieved, it.ID, agent, domain.Payload{Knowledge: &domain.KnowledgeEvent{Retrieval: r}}); err != nil {
			s.d.Log.Debug("record a retrieval", "item", it.ID, "err", err)
		}
	}
	if len(picked) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n## Notes from the project's memory about these files\n")
	for _, n := range picked {
		body := strings.Join(strings.Fields(n.Body), " ")
		if r := []rune(body); len(r) > noteExcerpt {
			body = string(r[:noteExcerpt]) + "… (whole note: " + n.ID + " in " + strings.SplitN(n.Path, "#", 2)[0] + ")"
		}
		entry := fmt.Sprintf("- [%s] %s: %s\n", n.ID, n.Title, body)
		if b.Len()+len(entry) > notesPromptChars {
			break
		}
		b.WriteString(entry)
	}
	b.WriteString("Before you deliver, rate each of these notes once with rate_notes: useful if it changed what you did or saved you a step; not useful if this step did not need it; wrong only if it is wrong or outdated.\n")
	b.WriteString("If one is wrong or outdated, say so in your delivery's concerns; if you learn something the next agent on these files would need, record it with the note tool.\n")
	return b.String()
}

// writeNotes writes the notes an item proposed into the integration
// worktree's notes file: a new line for a new note, or a new version of a
// note that says the same thing (one more confirmation). Notes retired by
// their use get a retired version, markdown notes of the earlier format
// move into the file, and past notesLimit active notes the weakest retire.
// When old versions outnumber the notes the file is rewritten folded.
func (s *Service) writeNotes(ctx context.Context, p *Project, it *domain.Item, dir string) error {
	stats := p.Snapshot().NoteStats
	store := filepath.Join(dir, domain.NotesFile)
	src, _ := os.ReadFile(store)
	stored, lines := domain.ParseNotesFile(string(src))
	legacyDir := filepath.Join(dir, domain.LegacyNotesDir)
	var legacy []*domain.Note
	var legacyFiles []string
	if entries, err := os.ReadDir(legacyDir); err == nil {
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") || strings.EqualFold(e.Name(), "README.md") {
				continue
			}
			b, err := os.ReadFile(filepath.Join(legacyDir, e.Name()))
			if err != nil {
				continue
			}
			legacy = append(legacy, domain.ParseNote(path.Join(domain.LegacyNotesDir, e.Name()), string(b)))
			legacyFiles = append(legacyFiles, filepath.Join(legacyDir, e.Name()))
		}
	}
	notes := mergeNotes(stored, legacy)
	now := s.d.Clock.Now().UTC()
	changed := map[*domain.Note]bool{}
	inStore := map[string]bool{}
	for _, n := range stored {
		inStore[n.ID] = true
	}
	for _, n := range notes {
		if !inStore[n.ID] {
			changed[n] = true // a markdown note moves into the file
		}
		if st := stats[n.ID]; st != nil && st.Retired && n.Status != "retired" {
			n.Status, n.Updated = "retired", now
			changed[n] = true
		}
		if st := stats[n.ID]; st != nil && st.Restored && !st.Retired && n.Status == "retired" {
			n.Status, n.Updated, n.ReviewBy = "active", now, now.Add(noteFirstReview)
			changed[n] = true
		}
	}
	for _, np := range it.Notes {
		var same *domain.Note
		for _, n := range notes {
			if n.Status != "retired" && n.SameNote(np) {
				same = n
				break
			}
		}
		if same != nil {
			if slices.Contains(same.Sources, it.ID) {
				continue // written by an earlier attempt to integrate this item
			}
			same.Confirmed++
			same.Sources = append(same.Sources, it.ID)
			same.Files = domain.Dedupe(append(same.Files, np.Files...))
			same.Areas = domain.Dedupe(append(same.Areas, np.Areas...))
			same.Updated, same.ReviewBy = now, now.Add(noteConfirmReview)
			changed[same] = true
			continue
		}
		n := &domain.Note{ID: domain.NewNoteID(np.Title, it.ID), Title: np.Title, Body: np.Body, Files: np.Files, Areas: np.Areas,
			Sources: []string{it.ID}, Confirmed: 1, Status: "active", Updated: now, ReviewBy: now.Add(noteFirstReview)}
		n.Path = domain.NotesFile + "#" + n.ID
		notes = append(notes, n)
		changed[n] = true
	}
	// Past the limit, the least confirmed and oldest active notes retire.
	var active []*domain.Note
	for _, n := range notes {
		if n.Active(now) {
			active = append(active, n)
		}
	}
	if extra := len(active) - notesLimit; extra > 0 {
		sort.Slice(active, func(i, j int) bool {
			if active[i].Confirmed != active[j].Confirmed {
				return active[i].Confirmed < active[j].Confirmed
			}
			return active[i].Updated.Before(active[j].Updated)
		})
		for _, n := range active[:extra] {
			n.Status, n.Updated = "retired", now
			changed[n] = true
		}
	}
	if len(changed) == 0 {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(store), 0o755); err != nil {
		return err
	}
	var ids []string
	for n := range changed {
		ids = append(ids, n.ID)
	}
	sort.Strings(ids)
	if lines+len(changed) > 2*len(notes)+20 {
		// Old versions outnumber the notes: the file, folded.
		if err := os.WriteFile(store, []byte(domain.RenderNotesFile(notes)), 0o644); err != nil {
			return err
		}
	} else {
		f, err := os.OpenFile(store, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		byID := map[string]*domain.Note{}
		for n := range changed {
			byID[n.ID] = n
		}
		for _, id := range ids {
			if _, err := f.WriteString(domain.NoteLine(byID[id])); err != nil {
				f.Close()
				return err
			}
		}
		if err := f.Close(); err != nil {
			return err
		}
	}
	for _, f := range legacyFiles {
		_ = os.Remove(f)
	}
	if _, _, err := p.Ports().Git.CommitAll(ctx, dir, it.ID+": notes "+strings.Join(ids, ", ")); err != nil {
		return err
	}
	s.d.Log.Info("notes written to the project's memory", "project", p.Name, "item", it.ID, "notes", strings.Join(ids, ","))
	return nil
}

// fileGraph is the project's code graph between files, nil when the
// knowledge index has none.
// callGraph is the project's own call graph when the index offers one: the
// whole index's graph looks a file up across every project, a full scan per
// file, and the check before an item starts did that for every file main
// changed since its base, holding the daemon's loop for minutes (nobira).
func (s *Service) callGraph(p *Project) domain.CallGraph {
	if s.d.Knowledge == nil {
		return nil
	}
	if scoped, ok := s.d.Knowledge.(interface {
		GraphFor(project string) domain.CallGraph
	}); ok {
		return scoped.GraphFor(p.Name)
	}
	return s.d.Knowledge.Graph()
}

func (s *Service) fileGraph(p *Project) domain.FileGraph {
	scoped, ok := s.d.Knowledge.(interface {
		GraphFor(project string) domain.CallGraph
	})
	if !ok || s.d.Knowledge == nil {
		return nil
	}
	fg, _ := scoped.GraphFor(p.Name).(domain.FileGraph)
	return fg
}

// NoteVerdict is an agent's rating of one note it was given.
type NoteVerdict struct {
	NoteID string `json:"note_id"`
	Useful bool   `json:"useful"`
	Wrong  bool   `json:"wrong,omitempty"`
	Why    string `json:"why,omitempty"`
}

// RateNotes records an agent's verdicts on the notes its prompt gave it. A
// note it was not given, or already rated for that prompt, is skipped. It
// returns how many verdicts were recorded.
func (s *Service) RateNotes(ctx context.Context, project string, a Actor, itemID string, verdicts []NoteVerdict) (int, error) {
	p, err := s.Project(project)
	if err != nil {
		return 0, err
	}
	if err := a.Require(ScopeJournal, p.Name); err != nil {
		return 0, err
	}
	if itemID == "" {
		itemID = a.ItemID
	}
	id, err := domain.NormalizeItemID(itemID)
	if err != nil {
		return 0, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	agent := ""
	if a.Kind == ActorAgent {
		agent = a.Name
	}
	n := 0
	var unknown []string
	for _, v := range verdicts {
		note := domain.NormalizeNoteID(v.NoteID)
		snap := p.Snapshot()
		given, hit, ok := snap.LastGiven(id, agent, note)
		if !ok {
			unknown = append(unknown, note)
			continue
		}
		if hit.Rating != "" {
			continue
		}
		r := &domain.NoteRating{NoteID: note, ItemID: id, Agent: def(agent, actorName(a)), Useful: v.Useful, Wrong: !v.Useful && v.Wrong, Why: truncate(domain.SanitizeExternal(strings.TrimSpace(v.Why)), 300),
			Via: hit.Via(), Step: given.Step, At: s.d.Clock.Now().UTC()}
		if _, err := s.emit(ctx, p, domain.EvKnowledgeRated, id, actorName(a), domain.Payload{Knowledge: &domain.KnowledgeEvent{Rating: r}}); err != nil {
			return n, err
		}
		n++
	}
	if n == 0 && len(unknown) > 0 {
		return 0, fmt.Errorf("%w: %s were not given to this step; rate the notes listed in your prompt", ErrInvalid, strings.Join(unknown, ", "))
	}
	return n, nil
}

// notesSweepEvery is how often the housekeeping retires notes by their use.
const notesSweepEvery = 6 * time.Hour

// sweepNotes retires the notes whose use says they should go
// (domain.RetireReason). The machine holding the housekeeping does it; the
// files follow at the next integration (writeNotes).
func (s *Service) sweepNotes(ctx context.Context, p *Project, now time.Time) {
	p.mu.Lock()
	_, duty := p.leases[HousekeepingKey]
	due := now.Sub(p.notesSweptAt) >= notesSweepEvery
	if duty && due {
		p.notesSweptAt = now
	}
	p.mu.Unlock()
	if !duty || !due || p.Ports().Git == nil {
		return
	}
	main, err := p.Ports().Git.MainHead(ctx)
	if err != nil {
		return
	}
	snap := p.Snapshot()
	for _, n := range s.notesAt(ctx, p, main) {
		if !n.Active(now) {
			continue
		}
		why := domain.RetireReason(n, snap.NoteStats[n.ID], now)
		if why == "" {
			continue
		}
		if _, err := s.emit(ctx, p, domain.EvKnowledgeRetired, n.ID, "barnraise", domain.Payload{Knowledge: &domain.KnowledgeEvent{NoteID: n.ID, Why: why}, Note: n.Title + ": " + why}); err == nil {
			s.d.Log.Info("a note retired", "project", p.Name, "note", n.ID, "why", why)
		}
	}
}

// KnowledgeNote is a note as the panel shows it: the note and its use.
type KnowledgeNote struct {
	ID         string    `json:"id"`
	Title      string    `json:"title"`
	Body       string    `json:"body"`
	Path       string    `json:"path"`
	Files      []string  `json:"files,omitempty"`
	Areas      []string  `json:"areas,omitempty"`
	Sources    []string  `json:"sources,omitempty"`
	Confirmed  int       `json:"confirmed"`
	Status     string    `json:"status"` // active, retired, expired
	Updated    time.Time `json:"updated,omitzero"`
	Considered int       `json:"considered"`
	Picked     int       `json:"picked"`
	Useful     int       `json:"useful"`
	Unhelpful  int       `json:"unhelpful"`
	LastPicked time.Time `json:"last_picked,omitzero"`
	RetiredWhy string    `json:"retired_why,omitempty"`
	// Paths is the net usefulness through each path step.
	Paths map[string]int `json:"paths,omitempty"`
	// Wrong counts ratings that found it wrong; Steps is its use by step
	// (Muted: that step no longer gets it); Reasons are the latest whys.
	Wrong   int                    `json:"wrong"`
	Steps   map[string]StepUseView `json:"steps,omitempty"`
	Reasons []string               `json:"reasons,omitempty"`
}

// StepUseView is a note's use in one step, as the panel shows it.
type StepUseView struct {
	domain.StepUse
	Muted bool `json:"muted"`
}

// KnowledgeView is the project's memory and how it is used.
type KnowledgeView struct {
	Notes      []KnowledgeNote     `json:"notes"`
	Retrievals []*domain.Retrieval `json:"retrievals"`
	Lessons    int                 `json:"lessons"`
}

// Knowledge lists the project's notes with their use and the latest
// retrievals (those of one item when itemID is set).
func (s *Service) Knowledge(ctx context.Context, project string, a Actor, itemID string) (*KnowledgeView, error) {
	p, err := s.Project(project)
	if err != nil {
		return nil, err
	}
	if err := a.Require(ScopeItemsRead, p.Name); err != nil {
		return nil, err
	}
	v := &KnowledgeView{Notes: []KnowledgeNote{}, Retrievals: []*domain.Retrieval{}}
	snap := p.Snapshot()
	v.Lessons = len(snap.Lessons)
	now := s.d.Clock.Now()
	if g := p.Ports().Git; g != nil {
		if main, err := g.MainHead(ctx); err == nil {
			for _, n := range s.notesAt(ctx, p, main) {
				kn := KnowledgeNote{ID: n.ID, Title: n.Title, Body: n.Body, Path: n.Path, Files: n.Files, Areas: n.Areas, Sources: n.Sources,
					Confirmed: n.Confirmed, Status: "active", Updated: n.Updated}
				switch {
				case strings.EqualFold(n.Status, "retired"):
					kn.Status = "retired"
				case !n.Active(now):
					kn.Status = "expired"
				}
				if st := snap.NoteStats[n.ID]; st != nil {
					kn.Considered, kn.Picked, kn.Useful, kn.Unhelpful, kn.LastPicked, kn.Paths = st.Considered, st.Picked, st.Useful, st.Unhelpful, st.LastPicked, st.Paths
					kn.Wrong, kn.Reasons = st.Wrong, st.Reasons
					for step, u := range st.Steps {
						if kn.Steps == nil {
							kn.Steps = map[string]StepUseView{}
						}
						kn.Steps[step] = StepUseView{StepUse: *u, Muted: st.MutedFor(step)}
					}
					switch {
					case st.Retired:
						kn.Status, kn.RetiredWhy = "retired", st.RetiredWhy
					case st.Restored:
						kn.Status, kn.RetiredWhy = "active", ""
					}
				}
				v.Notes = append(v.Notes, kn)
			}
		}
	}
	sort.Slice(v.Notes, func(i, j int) bool { return v.Notes[i].ID < v.Notes[j].ID })
	for _, r := range snap.RetrievalsOf(itemID) {
		if len(r.Hits) == 0 {
			continue // a session that got no note: kept only to know what it must rate
		}
		v.Retrievals = append(v.Retrievals, r)
		if len(v.Retrievals) == 60 {
			break
		}
	}
	return v, nil
}

// notesRated refuses an agent's delivery or review while notes its prompt
// gave for this step are not rated: the ratings are what keeps the useful
// notes coming and retires the rest, and an agent that is not asked at the
// end forgets. A note given in an earlier step was rated then, or counts as
// not needed.
func (s *Service) notesRated(p *Project, a Actor, itemID string) error {
	if a.Kind != ActorAgent || a.Name == "" {
		return nil
	}
	snap := p.Snapshot()
	it := snap.Items[itemID]
	if it == nil {
		return nil
	}
	// The latest prompt of this agent at this step, and the recalls since:
	// an earlier session's prompt is not this one's to rate.
	var given []string
	rated, seen := map[string]bool{}, map[string]bool{}
	for i := len(snap.Retrievals) - 1; i >= 0; i-- {
		r := snap.Retrievals[i]
		if r.ItemID != itemID || r.Agent != a.Name {
			continue
		}
		if r.Step != it.Step || r.At.Before(it.StepStartedAt) {
			break
		}
		for _, h := range r.Hits {
			if !h.Picked {
				continue
			}
			if h.Rating != "" {
				rated[h.ID] = true // a note given twice in the step is rated once
			}
			if !seen[h.ID] {
				seen[h.ID] = true
				given = append(given, h.ID)
			}
		}
		if !strings.HasSuffix(r.ID, "#recall") {
			break // the session's own prompt: older ones belong to earlier sessions
		}
	}
	var unrated []string
	for _, id := range given {
		if !rated[id] {
			unrated = append(unrated, id)
		}
	}
	if len(unrated) > 0 {
		return fmt.Errorf("%w: rate the notes from the project's memory you were given first, with rate_notes: %s "+
			"(useful if it changed what you did or saved a step; not useful if this step did not need it; wrong if it is wrong or outdated), then deliver again", ErrInvalid, strings.Join(unrated, ", "))
	}
	return nil
}

// RestoreNote brings a retired note back with a clean standing: it is given
// again, and the next integration writes it active in the notes file.
func (s *Service) RestoreNote(ctx context.Context, project string, a Actor, noteID string) error {
	p, err := s.Project(project)
	if err != nil {
		return err
	}
	if err := a.Require(ScopeApprove, p.Name); err != nil {
		return err
	}
	id := domain.NormalizeNoteID(noteID)
	if !strings.HasPrefix(id, "M-") {
		return fmt.Errorf("%w: %q is not a note id (M-…)", ErrInvalid, noteID)
	}
	_, err = s.emit(ctx, p, domain.EvKnowledgeRestored, id, actorName(a), domain.Payload{Knowledge: &domain.KnowledgeEvent{NoteID: id}, Note: "restored"})
	return err
}

// RetireNote takes a note out of what agents are given, on the owner's
// word: a note that teaches a workaround keeps good ratings from the very
// agents it misleads, so their ratings alone never retire it.
func (s *Service) RetireNote(ctx context.Context, project string, a Actor, noteID, why string) error {
	p, err := s.Project(project)
	if err != nil {
		return err
	}
	if err := a.Require(ScopeApprove, p.Name); err != nil {
		return err
	}
	id := domain.NormalizeNoteID(noteID)
	if !strings.HasPrefix(id, "M-") {
		return fmt.Errorf("%w: %q is not a note id (M-…)", ErrInvalid, noteID)
	}
	why = strings.TrimSpace(why)
	if why == "" {
		why = "retired by the owner"
	}
	_, err = s.emit(ctx, p, domain.EvKnowledgeRetired, id, actorName(a), domain.Payload{Knowledge: &domain.KnowledgeEvent{NoteID: id, Why: why}, Note: why})
	return err
}

// recallLimit bounds the notes one recall gives.
const recallLimit = 4

// RecallNotes gives an agent, in the middle of its step, the notes that
// concern what it asks about: the query is the text and the files it names
// the seeds (the item's files when it names none), ranked as a prompt's
// notes are and recorded the same way, so they are rated too. The notes
// come whole, not as excerpts.
func (s *Service) RecallNotes(ctx context.Context, project string, a Actor, itemID, query string, files []string) (string, []string, error) {
	p, err := s.Project(project)
	if err != nil {
		return "", nil, err
	}
	if err := a.Require(ScopeJournal, p.Name); err != nil {
		return "", nil, err
	}
	if itemID == "" {
		itemID = a.ItemID
	}
	id, err := domain.NormalizeItemID(itemID)
	if err != nil {
		return "", nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	snap := p.Snapshot()
	it := snap.Items[id]
	if it == nil {
		return "", nil, fmt.Errorf("%w: item %s", ErrNotFound, id)
	}
	query = strings.TrimSpace(query)
	if query == "" && len(files) == 0 {
		return "", nil, fmt.Errorf("%w: say what you need (query) or name the files you touch (files)", ErrInvalid)
	}
	g := p.Ports().Git
	if g == nil {
		return "No notes: this project keeps none.", nil, nil
	}
	main, err := g.MainHead(ctx)
	if err != nil {
		return "", nil, err
	}
	notes := s.notesAt(ctx, p, main)
	if len(notes) == 0 {
		return "The project's memory has no notes yet.", nil, nil
	}
	seeds := domain.Dedupe(files)
	if len(seeds) == 0 {
		seeds = domain.Dedupe(append(append([]string(nil), it.Anchors.Files...), it.FilesTouched...))
	}
	now := s.d.Clock.Now()
	q := domain.NoteQuery{Files: seeds, Areas: append([]string{it.Area}, it.Anchors.Areas...), Text: query, Now: now, Limit: recallLimit,
		Stats: snap.NoteStats, Step: it.Step}
	if fg := s.fileGraph(p); fg != nil {
		q.Neighbors = func(f string) []string { return fg.FileNeighbors(f, 8) }
	}
	picked, hits, reached := domain.RankNotesTrace(notes, q)
	agent := ""
	if a.Kind == ActorAgent {
		agent = a.Name
	}
	if agent != "" && len(hits) > 0 {
		r := &domain.Retrieval{ID: fmt.Sprintf("%s#%s@%d#recall", it.ID, agent, now.UnixNano()), ItemID: it.ID, Agent: agent, Step: it.Step, At: now.UTC(),
			Seeds: seeds, Neighbors: reached, Hits: hits}
		if _, err := s.emit(ctx, p, domain.EvKnowledgeRetrieved, it.ID, agent, domain.Payload{Knowledge: &domain.KnowledgeEvent{Retrieval: r}, Note: "recall"}); err != nil {
			s.d.Log.Debug("record a recall", "item", it.ID, "err", err)
		}
	}
	if len(picked) == 0 {
		return "No note concerns that. If you find out something the next agent would need here, record it with the note tool.", nil, nil
	}
	var b strings.Builder
	var ids []string
	for _, n := range picked {
		ids = append(ids, n.ID)
		fmt.Fprintf(&b, "[%s] %s\n%s\n(files: %s)\n\n", n.ID, n.Title, strings.TrimSpace(n.Body), strings.Join(n.Files, ", "))
	}
	b.WriteString("Rate them with rate_notes before you deliver, like the notes of your prompt.")
	return b.String(), ids, nil
}
