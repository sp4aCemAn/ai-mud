package game

import (
	"errors"
	"fmt"
	"log/slog"

	"github.com/sp4aceman/ai-mud/internal/storage"
)

// Slice 3: NPC conversations. Bumping a town NPC opens a talk session
// (the same shared-Result machinery as fights and shops). Lines load:
// the narration commit chain (slice 5: relational revisions, tip
// read) → the village row's payload → the canned pool. A convo's
// final line may carry a quest spec; the grant lands when the talk
// closes.

// (NarrStore + TalkLine + QuestSpec + Talk live in town.go next to the
// narration key namespace.)

// cannedConvo is the ALWAYS-available pool: role-and-name flavored
// one-liners — the game master degrades gracefully, never blocking.
func cannedConvo(role, npc, town string) []TalkLine {
	var pool []string
	switch role {
	case "innkeep":
		pool = []string{
			fmt.Sprintf("%s wipes the bar — beds are short, coin is shorter.", npc),
			"rest soon, traveler; the dark takes the bold after dark",
		}
	case "storekeep":
		pool = []string{
			fmt.Sprintf("%s taps the counter — \"wares when the doors open\"", npc),
			"no browsing before dawn, outlander",
		}
	default: // villager
		pool = []string{
			fmt.Sprintf("%s measures you with one glance — then points at the world's edge", npc),
			"stay near the lamps",
		}
	}
	lines := make([]TalkLine, len(pool))
	for i, l := range pool {
		lines[i] = TalkLine{Text: l}
	}
	return lines
}

// narrWaiter is one open talk waiting for the in-flight narration tip
// read for its key. Guarded by playersMu.
type narrWaiter struct {
	fp   string
	talk *Talk
}

// openTalk materializes the NPC's conversation: the narration commit
// tip → the authored row payload → the canned pool. Assumes playersMu
// is held. Storage reads/seeds are dispatched to refreshNarrTip and run
// OFF-LOCK with a bounded context; the talk opens immediately with the
// cached tip or authored/canned fallback and hydrates in place when the
// refresh lands.
func (s *Server) openTalk(p *Player, t *TownState, i int) {
	npc := t.Dots[i]
	role := npc.Role
	if role == "" {
		role = "villager"
	}
	var lines []TalkLine

	sk := narrKey(s.worldID(), t.ID, npc.Name)
	narrStore := s.narr
	narrGen := s.narrGen
	var authored []TalkLine
	if narrStore != nil {
		// 1: cached narration tip (kept fresh by async revalidation)
		if cached := s.narrCache[sk]; len(cached) > 0 {
			lines = sanitizeTalkLines(cached)
		}
		// 2: the authored row payload's npc convo entries
		if len(lines) == 0 {
			authored = sanitizeTalkLines(t.talkLines(i))
			lines = authored
		}
	} else {
		lines = sanitizeTalkLines(t.talkLines(i))
	}
	// 3: the canned pool
	if len(lines) == 0 {
		lines = cannedConvo(role, npc.Name, t.Name)
	}
	lines = append([]TalkLine(nil), lines...)

	if s.talks == nil {
		s.talks = make(map[string]*Talk)
	}
	talk := &Talk{
		TownName: t.Name, Name: npc.Name, Role: role,
		Lines: lines,
	}
	s.talks[p.Fingerprint] = talk
	w := s.state
	w.setEvent(p.Fingerprint, fmt.Sprintf("%s looks at you — [enter] to listen", npc.Name))

	if narrStore != nil {
		if s.narrWaiters == nil {
			s.narrWaiters = make(map[string][]narrWaiter)
		}
		if s.narrLoading == nil {
			s.narrLoading = make(map[string]bool)
		}
		s.narrWaiters[sk] = append(s.narrWaiters[sk], narrWaiter{fp: p.Fingerprint, talk: talk})
		if !s.narrLoading[sk] {
			s.narrLoading[sk] = true
			seedLines := append([]TalkLine(nil), authored...)
			go s.refreshNarrTip(narrStore, narrGen, sk, seedLines)
		}
	}
}

// refreshNarrTip reads the narration commit tip and, only on a clear
// not-found/empty tip, commits the authored payload as the seed. Runs
// without playersMu; all storage calls are bounded by ioContext.
func (s *Server) refreshNarrTip(store NarrStore, gen uint64, key string, authored []TalkLine) {
	ctx, cancel := s.ioContext()
	defer cancel()
	var doc struct {
		Lines []TalkLine `json:"lines"`
	}
	err := store.NarrDocByKey(ctx, key, &doc)
	var lines []TalkLine
	switch {
	case err == nil:
		if len(doc.Lines) > 0 {
			lines = sanitizeTalkLines(doc.Lines)
		}
		if len(lines) == 0 && len(authored) > 0 {
			lines = s.seedNarr(store, key, authored)
		}
	case errors.Is(err, storage.ErrNotFound):
		// the commit chain seeds here: an authored convo with no
		// commits yet becomes revision 1, and every later harness edit
		// builds on top (restart replays the chain, nothing goes hot)
		if len(authored) > 0 {
			lines = s.seedNarr(store, key, authored)
		}
	default:
		// transient read error: keep cached/authored fallback and never
		// seed over a narration tip that may already exist.
		slog.Warn("narration tip read failed", "key", key, "err", err)
	}
	s.finishNarrRefresh(gen, key, lines)
}

// finishNarrRefresh publishes a fetched narration tip into the cache
// and hydrates still-open talks at line 0. Takes playersMu. Hydration
// replaces the map entry with a fresh Talk copy rather than mutating a
// *Talk that a caller/Result may already hold (WP-12 deep-copies
// Results; until then this keeps returned pointers immutable).
func (s *Server) finishNarrRefresh(gen uint64, key string, lines []TalkLine) {
	s.playersMu.Lock()
	defer s.playersMu.Unlock()
	if s.narrGen != gen {
		return // the narration store was swapped while this read ran
	}
	delete(s.narrLoading, key)
	waiters := s.narrWaiters[key]
	delete(s.narrWaiters, key)
	if len(lines) == 0 {
		return
	}
	if s.narrCache == nil {
		s.narrCache = make(map[string][]TalkLine)
	}
	s.narrCache[key] = append([]TalkLine(nil), lines...)
	for _, w := range waiters {
		if w.talk != nil && s.talks[w.fp] == w.talk && w.talk.Line == 0 {
			updated := *w.talk
			updated.Lines = append([]TalkLine(nil), lines...)
			s.talks[w.fp] = &updated
		}
	}
}

// seedNarr commits revision 1 from an authored convo (best-effort:
// a committed ply is only a seed; the fallback chain already has the
// row's payload so failure changes nothing live). Runs without
// playersMu; narrWriteMu serializes the re-check + commit so in-process
// seeds cannot overwrite a tip that landed between the initial read and
// the seed. (Residual multi-process check-vs-commit gap is deferred to
// WP-16's narration seed policy.)
func (s *Server) seedNarr(store NarrStore, key string, lines []TalkLine) []TalkLine {
	s.narrWriteMu.Lock()
	defer s.narrWriteMu.Unlock()
	ctx, cancel := s.ioContext()
	defer cancel()

	// Re-check under the serialized writer: if another commit (GM edit
	// or seed) landed while we raced here, use it and never overwrite.
	var existing struct {
		Lines []TalkLine `json:"lines"`
	}
	switch err := store.NarrDocByKey(ctx, key, &existing); {
	case err == nil:
		if clean := sanitizeTalkLines(existing.Lines); len(clean) > 0 {
			return clean
		}
	case !errors.Is(err, storage.ErrNotFound):
		slog.Warn("narration seed check failed", "key", key, "err", err)
		return nil
	}

	var doc struct {
		Lines []TalkLine `json:"lines"`
	}
	doc.Lines = append([]TalkLine(nil), lines...)
	if err := store.PutNarrDoc(ctx, key, &doc); err != nil {
		slog.Warn("narration seed commit failed", "key", key, "err", err)
		return nil
	}
	slog.Info("narration seeded (revision 1)", "key", key)
	return lines
}

// advanceTalk: enter advances the shown line; once the convo runs dry
// the session closes and any final-line quest grants.
func (s *Server) advanceTalk(p *Player) {
	talk := s.talks[p.Fingerprint]
	if talk == nil {
		return
	}
	talk.Line++
	if talk.Line < len(talk.Lines) {
		return // the next line shows
	}
	// the convo ends: grant the tail quest if the last line carried one
	if last := talk.Lines[len(talk.Lines)-1]; last.Quest != nil {
		s.grantQuest(p, last.Quest)
	}
	delete(s.talks, p.Fingerprint)
	w := s.state
	w.setEvent(p.Fingerprint, fmt.Sprintf("%s nods — the talk ends", talk.Name))
}

// sanitizeTalkLines is the read-path defense for authored/narrated
// conversations: strip controls/escapes and cap each line, dropping
// lines that sanitize away to empty so a hostile seed can't display.
func sanitizeTalkLines(lines []TalkLine) []TalkLine {
	if len(lines) == 0 {
		return nil
	}
	out := make([]TalkLine, 0, len(lines))
	for _, line := range lines {
		text := sanitizeFreeText(line.Text, displayTextMaxRunes)
		if text == "" {
			continue
		}
		clean := line
		clean.Text = text
		if line.Quest != nil {
			q := sanitizeQuestSpec(*line.Quest)
			clean.Quest = &q
		}
		out = append(out, clean)
	}
	return out
}

// sanitizeQuestSpec is the read-path defense for quest text fields.
func sanitizeQuestSpec(q QuestSpec) QuestSpec {
	q.Title = sanitizeFreeText(q.Title, displayTextMaxRunes)
	q.Objective = sanitizeFreeText(q.Objective, displayTextMaxRunes)
	q.Target = sanitizeFreeText(q.Target, displayNameMaxRunes)
	return q
}

// grantQuest: one active copy per title (the giver's line is the
// source; re-talk refreshes nothing yet — slice 6's policy).
func (s *Server) grantQuest(p *Player, q *QuestSpec) {
	if q == nil {
		return
	}
	clean := sanitizeQuestSpec(*q)
	if clean.Title == "" || clean.Target == "" {
		slog.Warn("quest refused: empty title or target after sanitization", "fp", p.Fingerprint)
		return
	}
	for _, have := range p.quests {
		if have.Title == clean.Title {
			s.state.setEvent(p.Fingerprint, fmt.Sprintf("%q still stands", clean.Title))
			return
		}
	}
	need := clean.Count
	if need < 1 {
		need = 1
	}
	p.quests = append(p.quests, Quest{
		Title: clean.Title, Objective: clean.Objective, Target: clean.Target,
		Need: need, Coins: clean.RewardCoins, XP: clean.RewardXP,
	})
	s.state.setEvent(p.Fingerprint, fmt.Sprintf("%q — task accepted: %s the %s (x%d)",
		clean.Title, verbFor(clean.Objective), clean.Target, need))
	slog.Info("quest granted", "title", clean.Title, "fp", p.Fingerprint)
}

// questKill: one kill of a named enemy group jumps every matching
// bounty's progress by one; the last one pays out.
func (s *Server) questKill(p *Player, enemyName string) {
	w := s.state
	for i := range p.quests {
		q := &p.quests[i]
		if q.Done || q.Target != enemyName {
			continue
		}
		q.Done = q.Have+1 >= q.Need
		q.Have++
		if !q.Done {
			w.setEvent(p.Fingerprint, fmt.Sprintf("%s: %d/%d", q.Title, q.Have, q.Need))
			continue
		}
		p.Coins += q.Coins
		p.XP += q.XP
		var events []string
		p.checkLevel(w.rnd, &events)
		for _, e := range events {
			w.setEvent(p.Fingerprint, e)
		}
		w.setEvent(p.Fingerprint, fmt.Sprintf("%s COMPLETE — %d coins, %d xp", q.Title, q.Coins, q.XP))
		s.gmNote("quest", fmt.Sprintf("%s completed %q", p.Name, q.Title))
		slog.Info("quest completed", "title", q.Title, "fp", p.Fingerprint)
	}
}

// talkLines looks the roster entry's authored convo up in the town's
// per-NPC map (populated by buildTown from the row's NPC payload).
func (t *TownState) talkLines(i int) []TalkLine {
	if t.NPCConvo == nil || i >= len(t.Dots) {
		return nil
	}
	return t.NPCConvo[t.Dots[i].Name]
}

// verbFor shapes the acceptance log ("slay" beats "resolve").
func verbFor(objective string) string {
	if objective == "kill" {
		return "slay"
	}
	return "resolve"
}

// Quest is one player-tracked bounty granted by a talk's final line.
type Quest struct {
	Title     string
	Objective string // "kill"
	Target    string // the enemy group name
	Need      int
	Have      int
	Done      bool
	Coins     int
	XP        int
}
