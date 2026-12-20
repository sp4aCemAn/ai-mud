package game

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sp4aceman/ai-mud/internal/storage"
)

func townRowWithConvo(t *testing.T, id int64, name string) storage.WorldObject {
	t.Helper()
	return storage.WorldObject{
		ID: id, Kind: storage.ObjectVillage, Name: name,
		HomeX: 50, HomeY: 20, Radius: 4,
		Payload: json.RawMessage(`{"npcs":[
			{"type":"villager","name":"Rosie","x":3,"y":2,
			 "convo":[{"text":"the lamps died at the crossroads three nights back"},
			          {"text":"a bounty would see them raised",
			           "quest":{"title":"the lamps of rosie","objective":"kill",
			                    "target":"test wights","count":2,
			                    "reward_coins":20,"reward_xp":30}}]},
			{"type":"villager","name":"Chatter","x":5,"y":2}
		]}`),
	}
}

func enterTalkTown(t *testing.T) (*Server, *Player, *TownState) {
	t.Helper()
	s := NewServerWorld(WorldSpec{Name: "talkville", Seed: 20260909, WW: WorldW, WH: WorldH})
	s.Join("fp", "guest")
	row := townRowWithConvo(t, 7, "talkville")
	s.registerTown(row)
	s.enterTown(s.players["fp"], 7)
	tc := s.townOrBuild(7)
	return s, s.players["fp"], tc
}

func TestTalkFlowCannedFallback(t *testing.T) {
	s, _, tc := enterTalkTown(t)
	// Chatter has NO authored convo: the canned pool speaks
	for i := range tc.Dots {
		if tc.Dots[i].Name == "Chatter" {
			s.openTalk(s.players["fp"], tc, i)
			break
		}
	}
	talk := s.talks["fp"]
	if talk == nil || len(talk.Lines) == 0 {
		t.Fatalf("canned talk missing: %+v", talk)
	}
	if talk.Role != "villager" || talk.TownName != "talkville" {
		t.Fatalf("talk shape: %+v", talk)
	}
	// enter through the lines: the session closes; no quest rides it
	s.advanceTalk(s.players["fp"])
	if s.talks["fp"] == nil {
		t.Fatal("multi-line convo should still be open right after line 1")
	}
	s.advanceTalk(s.players["fp"])
	if s.talks["fp"] != nil {
		t.Fatal("the convo should close once the lines run out")
	}
	if len(s.players["fp"].quests) != 0 {
		t.Fatalf("no quest rides Chatter: %+v", s.players["fp"].quests)
	}
}

func TestTalkPayloadConvoGrantsQuest(t *testing.T) {
	s, p, tc := enterTalkTown(t)
	for i := range tc.Dots {
		if tc.Dots[i].Name == "Rosie" {
			s.openTalk(p, tc, i)
			break
		}
	}
	// line 1 shows; entering again GRANTS the authored quest
	s.advanceTalk(p)
	talk := s.talks["fp"]
	if talk == nil || len(p.quests) != 0 {
		t.Fatalf("line 1 should show the second line's talk: %+v talk=%+v", p.quests, talk)
	}
	s.advanceTalk(p)
	if s.talks["fp"] != nil {
		t.Fatal("the convo should lance the quest and close")
	}
	if len(p.quests) != 1 || p.quests[0].Title != "the lamps of rosie" || p.quests[0].Need != 2 {
		t.Fatalf("quest grant: %+v", p.quests)
	}
}

func TestQuestKillTracksAndCompletes(t *testing.T) {
	s, p, _ := enterTalkTown(t)
	coinsBefore, xpBefore := p.Coins, p.XP
	s.grantQuest(p, &QuestSpec{Title: "the lamps", Objective: "kill",
		Target: "test wights", Count: 2, RewardCoins: 20, RewardXP: 30})

	// A non-target kill before any progress counts nothing and pays nothing.
	s.questKill(p, "carrion ghouls")
	if p.quests[0].Have != 0 || p.quests[0].Done {
		t.Fatalf("stray kill advanced bounty: %+v", p.quests[0])
	}
	if p.Coins != coinsBefore || p.XP != xpBefore {
		t.Fatalf("stray kill paid out: coins %d->%d xp %d->%d",
			coinsBefore, p.Coins, xpBefore, p.XP)
	}

	// First target kill: progress 1/2, no partial reward.
	s.questKill(p, "test wights")
	if p.quests[0].Done || p.quests[0].Have != 1 {
		t.Fatalf("progress after first kill: %+v", p.quests[0])
	}
	if p.Coins != coinsBefore || p.XP != xpBefore {
		t.Fatalf("partial quest paid early: coins %d->%d xp %d->%d",
			coinsBefore, p.Coins, xpBefore, p.XP)
	}

	// Second target kill completes and pays exact coins + xp once.
	s.questKill(p, "test wights")
	if !p.quests[0].Done || p.quests[0].Have != 2 {
		t.Fatalf("the bounty should complete on the second kill: %+v", p.quests[0])
	}
	if p.Coins != coinsBefore+20 {
		t.Fatalf("coin reward: %d (want %d)", p.Coins, coinsBefore+20)
	}
	if p.XP != xpBefore+30 {
		t.Fatalf("xp reward: %d (want %d)", p.XP, xpBefore+30)
	}

	// Non-target and repeat target kills after completion pay nothing more.
	coinsDone, xpDone := p.Coins, p.XP
	s.questKill(p, "test wights")
	s.questKill(p, "carrion ghouls")
	if p.Coins != coinsDone || p.XP != xpDone {
		t.Fatalf("completed quest paid twice: coins %d->%d xp %d->%d",
			coinsDone, p.Coins, xpDone, p.XP)
	}
	if p.quests[0].Have != 2 {
		t.Fatalf("completed quest progress drifted: %+v", p.quests[0])
	}
}

// fakeNarrStore: the docdb layer overrides the payload's lines.
type fakeNarrStore struct {
	mu   sync.Mutex
	docs map[string]string
}

func (f *fakeNarrStore) PutNarrDoc(_ context.Context, key string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	f.mu.Lock()
	f.docs[key] = string(b)
	f.mu.Unlock()
	return nil
}

func (f *fakeNarrStore) NarrDocByKey(_ context.Context, key string, v any) error {
	f.mu.Lock()
	raw, ok := f.docs[key]
	f.mu.Unlock()
	if !ok {
		return storage.ErrNotFound
	}
	return json.Unmarshal([]byte(raw), v)
}

// waitTalkLines waits for the async narration tip refresh to hydrate
// the player's open talk (bounded so a regression fails, not hangs).
func waitTalkLines(t *testing.T, s *Server, fp string, match func(*Talk) bool) *Talk {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		s.playersMu.Lock()
		talk := s.talks[fp]
		if talk != nil && match(talk) {
			copied := *talk
			s.playersMu.Unlock()
			return &copied
		}
		s.playersMu.Unlock()
		if time.Now().After(deadline) {
			t.Fatalf("talk %q never hydrated to expected narration", fp)
		}
		runtime.Gosched()
	}
}

func TestTalkDocdbOverridesPayload(t *testing.T) {
	s, _, tc := enterTalkTown(t)
	narr := &fakeNarrStore{docs: map[string]string{}}
	s.AttachNarrStore(narr)
	s.AttachNarrStore(narr) // idempotent re-attach stays put

	_ = narr.PutNarrDoc(context.Background(),
		narrKey(s.worldID(), 7, "Rosie"),
		map[string]any{"lines": []map[string]any{
			{"text": "narr display pattern: the harness wrote this"},
		}})
	s.playersMu.Lock()
	for i := range tc.Dots {
		if tc.Dots[i].Name == "Rosie" {
			s.openTalk(s.players["fp"], tc, i)
			break
		}
	}
	s.playersMu.Unlock()
	talk := waitTalkLines(t, s, "fp", func(talk *Talk) bool {
		return len(talk.Lines) == 1 &&
			talk.Lines[0].Text == "narr display pattern: the harness wrote this"
	})
	if talk == nil || len(talk.Lines) != 1 ||
		talk.Lines[0].Text != "narr display pattern: the harness wrote this" {
		t.Fatalf("docdb narration must win: %+v", talk)
	}
}

// --- WP-16 talk/quest correctness regressions ---------------------------------

func talkNpcIndex(t *testing.T, tc *TownState, name string) int {
	t.Helper()
	for i := range tc.Dots {
		if tc.Dots[i].Name == name {
			return i
		}
	}
	t.Fatalf("town npc %q missing: %+v", name, tc.Dots)
	return -1
}

func TestQuestGrantBoundsWhitelistAndNegativeRejection(t *testing.T) {
	s, p, _ := enterTalkTown(t)

	// raw negative rewards are rejected (no quest appended, no exploit).
	s.grantQuest(p, &QuestSpec{Title: "neg coins", Objective: "kill", Target: "wights",
		Count: 1, RewardCoins: -5, RewardXP: 10})
	s.grantQuest(p, &QuestSpec{Title: "neg xp", Objective: "kill", Target: "wights",
		Count: 1, RewardCoins: 10, RewardXP: -1})
	// unknown/empty objective, empty title/target rejected.
	s.grantQuest(p, &QuestSpec{Title: "bad obj", Objective: "dance", Target: "wights", Count: 1})
	s.grantQuest(p, &QuestSpec{Title: "no obj", Objective: "", Target: "wights", Count: 1})
	s.grantQuest(p, &QuestSpec{Title: " \x1b[31m ", Objective: "kill", Target: "wights", Count: 1})
	s.grantQuest(p, &QuestSpec{Title: "no target", Objective: "kill", Target: "\x1b]52;c;x\x07", Count: 1})
	if len(p.quests) != 0 {
		t.Fatalf("invalid quests were granted: %+v", p.quests)
	}

	// huge bounds clamp into the approved ranges; tiny counts clamp to 1.
	s.grantQuest(p, &QuestSpec{Title: "huge", Objective: "kill", Target: "wights",
		Count: 999, RewardCoins: 99999, RewardXP: 54321})
	if len(p.quests) != 1 {
		t.Fatalf("huge quest not clamped/granted: %+v", p.quests)
	}
	q := p.quests[0]
	if q.Need != maxQuestCount || q.Coins != maxQuestReward || q.XP != maxQuestReward {
		t.Fatalf("huge quest bounds not clamped: %+v", q)
	}
	if q.Coins < 0 || q.XP < 0 {
		t.Fatalf("negative reward leaked: %+v", q)
	}
	s.grantQuest(p, &QuestSpec{Title: "tiny", Objective: "kill", Target: "wights",
		Count: 0, RewardCoins: 0, RewardXP: 0})
	if len(p.quests) != 2 || p.quests[1].Need != 1 {
		t.Fatalf("zero count should clamp to 1: %+v", p.quests)
	}
	s.grantQuest(p, &QuestSpec{Title: "neg count", Objective: "kill", Target: "wights",
		Count: -7, RewardCoins: 0, RewardXP: 0})
	if len(p.quests) != 3 || p.quests[2].Need != 1 {
		t.Fatalf("negative count should clamp to 1: %+v", p.quests)
	}
}

func TestQuestActiveDuplicateDoneAndLogCap(t *testing.T) {
	s, p, _ := enterTalkTown(t)
	s.grantQuest(p, &QuestSpec{Title: "the lamps", Objective: "kill", Target: "wights",
		Count: 1, RewardCoins: 20, RewardXP: 30})
	if len(p.quests) != 1 {
		t.Fatalf("quest grant failed: %+v", p.quests)
	}
	// duplicate active title refused with "still stands".
	s.grantQuest(p, &QuestSpec{Title: "the lamps", Objective: "kill", Target: "wights",
		Count: 1, RewardCoins: 20, RewardXP: 30})
	if len(p.quests) != 1 {
		t.Fatalf("duplicate active quest appended: %+v", p.quests)
	}
	if ev := lastEventFor(s, "fp"); !strings.Contains(ev, "still stands") {
		t.Fatalf("active duplicate event wrong: %q", ev)
	}
	// complete once; repeated kills don't pay twice.
	s.questKill(p, "wights")
	if !p.quests[0].Done {
		t.Fatalf("quest not complete: %+v", p.quests[0])
	}
	coinsAfter, xpAfter := p.Coins, p.XP
	// completed title refused cleanly (not "still stands") without growth.
	s.grantQuest(p, &QuestSpec{Title: "the lamps", Objective: "kill", Target: "wights",
		Count: 1, RewardCoins: 20, RewardXP: 30})
	if len(p.quests) != 1 {
		t.Fatalf("completed title re-granted: %+v", p.quests)
	}
	ev := lastEventFor(s, "fp")
	if !strings.Contains(ev, "complete") || strings.Contains(ev, "still stands") {
		t.Fatalf("completed duplicate event wrong: %q", ev)
	}
	s.questKill(p, "wights")
	if p.Coins != coinsAfter || p.XP != xpAfter {
		t.Fatalf("completed quest paid twice: coins %d->%d xp %d->%d",
			coinsAfter, p.Coins, xpAfter, p.XP)
	}

	// log is bounded when completed entries accumulate.
	s2, p2, _ := enterTalkTown(t)
	for i := 0; i < maxQuestLog+5; i++ {
		title := fmt.Sprintf("bounty %d", i)
		s2.grantQuest(p2, &QuestSpec{Title: title, Objective: "kill", Target: "wights",
			Count: 1, RewardCoins: 1, RewardXP: 0})
		s2.questKill(p2, "wights")
		if len(p2.quests) > maxQuestLog {
			t.Fatalf("quest log grew to %d > %d", len(p2.quests), maxQuestLog)
		}
	}
	if len(p2.quests) != maxQuestLog {
		t.Fatalf("quest log cap not maintained: %d", len(p2.quests))
	}

	// all-active log refuses a new bounty once full.
	s3 := NewServerWorld(WorldSpec{Name: "qcap", Seed: 20260909, WW: WorldW, WH: WorldH})
	s3.Join("q", "guest")
	qp := s3.players["q"]
	for i := 0; i < maxQuestLog; i++ {
		s3.grantQuest(qp, &QuestSpec{Title: fmt.Sprintf("active %d", i), Objective: "kill",
			Target: "wights", Count: 1, RewardCoins: 0, RewardXP: 0})
	}
	if len(qp.quests) != maxQuestLog {
		t.Fatalf("active log fill: %d", len(qp.quests))
	}
	s3.grantQuest(qp, &QuestSpec{Title: "one too many", Objective: "kill",
		Target: "wights", Count: 1, RewardCoins: 0, RewardXP: 0})
	if len(qp.quests) != maxQuestLog {
		t.Fatalf("full active log accepted extra quest: %d", len(qp.quests))
	}
	if ev := lastEventFor(s3, "q"); !strings.Contains(ev, "full") {
		t.Fatalf("full-log event wrong: %q", ev)
	}
}

func TestAdvanceTalkEmptyLinesAndOpenTalkGuards(t *testing.T) {
	s, p, tc := enterTalkTown(t)
	s.talks = map[string]*Talk{"fp": {Name: "ghost"}}
	s.advanceTalk(p)
	if s.talks["fp"] != nil {
		t.Fatal("empty-line talk did not close cleanly")
	}
	if ev := lastEventFor(s, "fp"); !strings.Contains(ev, "talk ends") {
		t.Fatalf("empty-line talk close event missing: %q", ev)
	}
	// nil/missing talk and bad indices are no-ops, never panics.
	s.advanceTalk(&Player{Fingerprint: "nobody"})
	s.openTalk(p, tc, -1)
	s.openTalk(p, tc, len(tc.Dots))
	if s.talks["fp"] != nil {
		t.Fatal("out-of-range openTalk created a talk")
	}
	if got := tc.talkLines(-1); got != nil {
		t.Fatalf("negative talkLines index returned %+v", got)
	}
	// convo that sanitizes away to nothing falls back to canned lines and
	// advances/closes without indexing empty Lines.
	idx := talkNpcIndex(t, tc, "Rosie")
	tc.NPCConvo["Rosie"] = []TalkLine{{Text: "\x1b]52;c;x\x07\x1b[31m"}}
	s.openTalk(p, tc, idx)
	talk := s.talks["fp"]
	if talk == nil || len(talk.Lines) == 0 {
		t.Fatalf("empty authored convo should fall back to canned lines: %+v", talk)
	}
	for i := 0; i < len(talk.Lines)+1; i++ {
		s.advanceTalk(p)
	}
	if s.talks["fp"] != nil {
		t.Fatal("fallback convo did not close")
	}
}

func TestTalkSeedPolicyPreservesExistingNarrationAndHandlesErrors(t *testing.T) {
	openRosie := func(t *testing.T, s *Server, p *Player, tc *TownState) {
		t.Helper()
		idx := talkNpcIndex(t, tc, "Rosie")
		s.playersMu.Lock()
		s.openTalk(p, tc, idx)
		s.playersMu.Unlock()
	}
	firstLine := func(s *Server) string {
		s.playersMu.Lock()
		defer s.playersMu.Unlock()
		if talk := s.talks["fp"]; talk != nil && len(talk.Lines) > 0 {
			return talk.Lines[0].Text
		}
		return ""
	}

	t.Run("existing empty tip is not seeded over", func(t *testing.T) {
		s, p, tc := enterTalkTown(t)
		n := newTestNarrStore()
		key := narrKey(s.worldID(), 7, "Rosie")
		n.mu.Lock()
		n.docs[key] = `{"lines":[]}`
		n.mu.Unlock()
		s.AttachNarrStore(n)
		openRosie(t, s, p, tc)
		waitNarrIdle(t, s, n)
		if n.putCount() != 0 {
			t.Fatalf("existing empty tip was overwritten with a seed: puts=%d", n.putCount())
		}
		n.mu.Lock()
		raw := n.docs[key]
		n.mu.Unlock()
		if raw != `{"lines":[]}` {
			t.Fatalf("existing empty tip changed: %q", raw)
		}
		if got := firstLine(s); got != "the lamps died at the crossroads three nights back" {
			t.Fatalf("authored fallback missing after empty tip: %q", got)
		}
	})

	t.Run("transient read error keeps existing GM narration", func(t *testing.T) {
		s, p, tc := enterTalkTown(t)
		n := newTestNarrStore()
		key := narrKey(s.worldID(), 7, "Rosie")
		gmDoc := `{"lines":[{"text":"gm authored line"}]}`
		n.mu.Lock()
		n.docs[key] = gmDoc
		n.mu.Unlock()
		n.readErr = errors.New("storage temporarily unavailable")
		s.AttachNarrStore(n)
		openRosie(t, s, p, tc)
		waitNarrIdle(t, s, n)
		if n.putCount() != 0 {
			t.Fatalf("transient read error wrote a seed: puts=%d", n.putCount())
		}
		n.mu.Lock()
		raw := n.docs[key]
		n.mu.Unlock()
		if raw != gmDoc {
			t.Fatalf("existing GM narration clobbered: %q", raw)
		}
		if got := firstLine(s); got != "the lamps died at the crossroads three nights back" {
			t.Fatalf("authored fallback missing after read error: %q", got)
		}
		// Once the store recovers, the GM tip hydrates and remains intact.
		n.readErr = nil
		openRosie(t, s, p, tc)
		_ = waitTalkLines(t, s, "fp", func(talk *Talk) bool {
			return len(talk.Lines) > 0 && talk.Lines[0].Text == "gm authored line"
		})
		if n.putCount() != 0 {
			t.Fatalf("recovery wrote a seed over GM narration: puts=%d", n.putCount())
		}
		n.mu.Lock()
		raw = n.docs[key]
		n.mu.Unlock()
		if raw != gmDoc {
			t.Fatalf("GM narration changed after recovery: %q", raw)
		}
	})

	t.Run("seed write failure leaves fallback and no doc", func(t *testing.T) {
		s, p, tc := enterTalkTown(t)
		n := newTestNarrStore()
		key := narrKey(s.worldID(), 7, "Rosie")
		n.prePut = func(context.Context) error { return errors.New("commit failed") }
		s.AttachNarrStore(n)
		openRosie(t, s, p, tc)
		waitNarrIdle(t, s, n)
		if n.putCount() != 0 || n.hasDoc(key) {
			t.Fatalf("failed seed mutated store: puts=%d hasDoc=%v", n.putCount(), n.hasDoc(key))
		}
		if got := firstLine(s); got != "the lamps died at the crossroads three nights back" {
			t.Fatalf("authored fallback lost after seed failure: %q", got)
		}
	})

	t.Run("seed recheck read failure marks nothing and keeps fallback", func(t *testing.T) {
		s, p, tc := enterTalkTown(t)
		n := newTestNarrStore()
		key := narrKey(s.worldID(), 7, "Rosie")
		var mu sync.Mutex
		reads := 0
		n.preRead = func(context.Context) error {
			mu.Lock()
			reads++
			call := reads
			mu.Unlock()
			if call == 2 {
				return errors.New("recheck read failed")
			}
			return nil
		}
		s.AttachNarrStore(n)
		openRosie(t, s, p, tc)
		waitNarrIdle(t, s, n)
		if n.putCount() != 0 || n.hasDoc(key) {
			t.Fatalf("failed seed recheck still wrote: puts=%d hasDoc=%v", n.putCount(), n.hasDoc(key))
		}
		if got := firstLine(s); got != "the lamps died at the crossroads three nights back" {
			t.Fatalf("authored fallback lost after recheck failure: %q", got)
		}
	})

	t.Run("seed recheck adopts a raced GM tip instead of overwriting", func(t *testing.T) {
		s, p, tc := enterTalkTown(t)
		n := newTestNarrStore()
		key := narrKey(s.worldID(), 7, "Rosie")
		var mu sync.Mutex
		reads := 0
		n.preRead = func(context.Context) error {
			mu.Lock()
			reads++
			call := reads
			mu.Unlock()
			if call == 2 {
				n.mu.Lock()
				n.docs[key] = `{"lines":[{"text":"raced gm line"}]}`
				n.mu.Unlock()
			}
			return nil
		}
		s.AttachNarrStore(n)
		openRosie(t, s, p, tc)
		_ = waitTalkLines(t, s, "fp", func(talk *Talk) bool {
			return len(talk.Lines) > 0 && talk.Lines[0].Text == "raced gm line"
		})
		waitNarrIdle(t, s, n)
		if n.putCount() != 0 {
			t.Fatalf("seed overwrote raced GM tip: puts=%d", n.putCount())
		}
		n.mu.Lock()
		raw := n.docs[key]
		n.mu.Unlock()
		if raw != `{"lines":[{"text":"raced gm line"}]}` {
			t.Fatalf("raced GM tip clobbered: %q", raw)
		}
	})
}

// bumpTownNPC places the player on a free cardinal neighbour of name
// and bumps through the public Interact path (real inTownInteract).
func bumpTownNPC(t *testing.T, s *Server, p *Player, tc *TownState, name string) Result {
	t.Helper()
	dx, dy := npcXY(t, tc, name)
	for _, d := range [][2]int{{-1, 0}, {1, 0}, {0, -1}, {0, 1}} {
		nx, ny := dx+d[0], dy+d[1]
		if !townWalkable(tc, nx, ny) || isTownDoorTile(tc, nx, ny) {
			continue
		}
		occupied := false
		for _, dot := range tc.Dots {
			if dot.X == nx && dot.Y == ny {
				occupied = true
			}
		}
		if occupied {
			continue
		}
		s.playersMu.Lock()
		p.X, p.Y = nx, ny
		s.playersMu.Unlock()
		res := s.Interact(p.Fingerprint, -d[0], -d[1])
		if res.Player.X != nx || res.Player.Y != ny {
			t.Fatalf("bump at %s moved the player to (%d,%d)", name, res.Player.X, res.Player.Y)
		}
		return res
	}
	t.Fatalf("no free tile adjacent to %q in %+v", name, tc.Dots)
	return Result{}
}

// TestTalkBumpAndCommandDispatch drives the real bump/Interact entry and
// Command dispatch instead of calling private openTalk/advanceTalk.
func TestTalkBumpAndCommandDispatch(t *testing.T) {
	s, p, tc := enterTalkTown(t)

	// Chatter has canned two-line talk: bump opens it, Command advances
	// and closes with no quest.
	bump := bumpTownNPC(t, s, p, tc, "Chatter")
	if bump.Talk == nil || bump.Talk.Name != "Chatter" || len(bump.Talk.Lines) == 0 {
		t.Fatalf("Chatter bump did not open talk: %+v", bump.Talk)
	}
	adv := s.Command("fp", "talk-advance", 0)
	if adv.Talk == nil {
		t.Fatal("first talk-advance closed a multi-line convo too early")
	}
	adv = s.Command("fp", "talk-advance", 0)
	if adv.Talk != nil || len(p.quests) != 0 {
		t.Fatalf("completed canned talk state wrong: talk=%+v quests=%+v", adv.Talk, p.quests)
	}

	// Rosie: bump, close via Command talk-close -> no quest.
	res := bumpTownNPC(t, s, p, tc, "Rosie")
	if res.Talk == nil || res.Talk.Name != "Rosie" || len(res.Talk.Lines) != 2 {
		t.Fatalf("Rosie bump did not open authored talk: %+v", res.Talk)
	}
	closed := s.Command("fp", "talk-close", 0)
	if closed.Talk != nil || len(p.quests) != 0 {
		t.Fatalf("talk-close still granted/changed state: talk=%+v quests=%+v", closed.Talk, p.quests)
	}

	// Rosie again: two Command advances grant the tail quest exactly once.
	if res := bumpTownNPC(t, s, p, tc, "Rosie"); res.Talk == nil {
		t.Fatal("Rosie re-bump did not open talk")
	}
	first := s.Command("fp", "talk-advance", 0)
	if first.Talk == nil || len(p.quests) != 0 {
		t.Fatalf("after line 1: talk=%+v quests=%+v", first.Talk, p.quests)
	}
	second := s.Command("fp", "talk-advance", 0)
	if second.Talk != nil {
		t.Fatalf("talk should close after final line: %+v", second.Talk)
	}
	if len(second.Quests) != 1 || second.Quests[0].Title != "the lamps of rosie" || second.Quests[0].Need != 2 {
		t.Fatalf("bump/Command quest grant wrong: %+v", second.Quests)
	}
}

func TestTalkCloseNoGrantAndDoneQuestTalkFlow(t *testing.T) {
	s, p, tc := enterTalkTown(t)
	idx := talkNpcIndex(t, tc, "Rosie")
	s.playersMu.Lock()
	s.openTalk(p, tc, idx)
	s.playersMu.Unlock()
	s.Command("fp", "talk-close", 0)
	if s.talks["fp"] != nil || len(p.quests) != 0 {
		t.Fatalf("talk-close changed state: talk=%v quests=%+v", s.talks["fp"], p.quests)
	}
	// full talk flow grants once; completing then re-talking doesn't regrant.
	s.playersMu.Lock()
	s.openTalk(p, tc, idx)
	s.playersMu.Unlock()
	s.Command("fp", "talk-advance", 0)
	s.Command("fp", "talk-advance", 0)
	if len(p.quests) != 1 {
		t.Fatalf("talk grant missing: %+v", p.quests)
	}
	s.questKill(p, "test wights")
	s.questKill(p, "test wights")
	if !p.quests[0].Done {
		t.Fatalf("talk quest did not complete: %+v", p.quests[0])
	}
	s.playersMu.Lock()
	s.openTalk(p, tc, idx)
	s.playersMu.Unlock()
	s.Command("fp", "talk-advance", 0)
	s.Command("fp", "talk-advance", 0)
	if len(p.quests) != 1 {
		t.Fatalf("completed talk quest re-granted: %+v", p.quests)
	}
	if ev := strings.Join(s.state.lastEvents["fp"], " | "); !strings.Contains(ev, "complete") {
		t.Fatalf("re-talk completed event missing: %q", ev)
	}
}
