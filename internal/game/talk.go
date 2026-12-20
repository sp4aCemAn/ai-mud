package game

import (
	"context"
	"fmt"
	"log/slog"
	"time"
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

// openTalk materializes the NPC's conversation: the narration commit
// tip → the authored row payload → the canned pool.
func (s *Server) openTalk(p *Player, t *TownState, i int) {
	npc := t.Dots[i]
	role := npc.Role
	if role == "" {
		role = "villager"
	}
	var lines []TalkLine

	// 1: the narration commit chain (the GM's newest committed edit)
	sk := narrKey(s.worldID(), t.ID, npc.Name)
	if s.narr != nil {
		var doc struct {
			Lines []TalkLine `json:"lines"`
		}
		if err := s.narr.NarrDocByKey(context.Background(), sk, &doc); err == nil && len(doc.Lines) > 0 {
			lines = sanitizeTalkLines(doc.Lines)
		}
	}
	// 2: the authored row payload's npc convo entries
	if len(lines) == 0 {
		lines = sanitizeTalkLines(t.talkLines(i))
		// the commit chain seeds here: an authored convo with no
		// commits yet becomes revision 1, and every later harness edit
		// builds on top (restart replays the chain, nothing goes hot)
		if len(lines) > 0 && s.narr != nil {
			s.seedNarr(sk, lines)
		}
	}
	// 3: the canned pool
	if len(lines) == 0 {
		lines = cannedConvo(role, npc.Name, t.Name)
	}

	if s.talks == nil {
		s.talks = make(map[string]*Talk)
	}
	s.talks[p.Fingerprint] = &Talk{
		TownName: t.Name, Name: npc.Name, Role: role,
		Lines: lines,
	}
	w := s.state
	w.setEvent(p.Fingerprint, fmt.Sprintf("%s looks at you — [enter] to listen", npc.Name))
}

// seedNarr commits revision 1 from an authored convo (best-effort:
// a committed ply is only a seed; the fallback chain already has the
// row's payload so failure changes nothing live).
func (s *Server) seedNarr(key string, lines []TalkLine) {
	ctx, done := context.WithTimeout(context.Background(), 2*time.Second)
	defer done()
	var doc struct {
		Lines []TalkLine `json:"lines"`
	}
	doc.Lines = lines
	if err := s.narr.PutNarrDoc(ctx, key, &doc); err != nil {
		slog.Warn("narration seed commit failed", "key", key, "err", err)
	} else {
		slog.Info("narration seeded (revision 1)", "key", key)
	}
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
