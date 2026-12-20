package game

import (
	"math/rand"
	"strings"
	"testing"
)

// TestSharedEnemyKillRewardsOnce guards the approved shared-kill policy
// (OQ-9 default): one reward per enemy-group kill, credited to the
// killer. A second player already circling the same group must not get
// duplicate coins/XP/quest credit, must not retain a stale fight that
// could later pay out (e.g. after respawn), and must receive a clean
// event instead of a panic.
func TestSharedEnemyKillRewardsOnce(t *testing.T) {
	s := newTestServer(t)
	flatten(s)
	s.playersMu.Lock()
	s.state.rnd = rand.New(rand.NewSource(7))
	s.playersMu.Unlock()

	s.Join("a", "killer")
	s.Join("b", "bystander")

	sum := s.WorldSummary("")
	ex, ey := sum.SpawnX+1, sum.SpawnY

	s.playersMu.Lock()
	e := &Enemy{ID: 500, Name: "shared wights", X: ex, Y: ey, Count: 2, HP: 1, MaxHP: 10, Level: 1}
	s.state.enemies[e.ID] = e
	s.grantQuest(s.players["a"], &QuestSpec{
		Title: "the wights", Objective: "kill", Target: "shared wights",
		Count: 1, RewardCoins: 20, RewardXP: 30,
	})
	s.grantQuest(s.players["b"], &QuestSpec{
		Title: "the wights", Objective: "kill", Target: "shared wights",
		Count: 1, RewardCoins: 20, RewardXP: 30,
	})
	s.playersMu.Unlock()

	// both players bump the same enemy dot and open a fight
	if _, ok := s.Move("a", 1, 0); !ok {
		t.Fatal("move a onto enemy failed")
	}
	if _, ok := s.Move("b", 1, 0); !ok {
		t.Fatal("move b onto enemy failed")
	}
	fightA := s.Command("a", "noop", 0)
	fightB := s.Command("b", "noop", 0)
	if fightA.Fight == nil || fightA.Fight.EnemyID != e.ID {
		t.Fatalf("player a fight not opened against %d: %+v", e.ID, fightA.Fight)
	}
	if fightB.Fight == nil || fightB.Fight.EnemyID != e.ID {
		t.Fatalf("player b fight not opened against %d: %+v", e.ID, fightB.Fight)
	}
	beforeCoinsA, beforeXPA := fightA.Player.Coins, fightA.Player.XP
	beforeCoinsB, beforeXPB := fightB.Player.Coins, fightB.Player.XP

	kill := s.Command("a", "attack", 0)
	if kill.Fight != nil {
		t.Fatalf("killer's fight should end on the kill: %+v", kill.Fight)
	}
	// Seed 7 deterministic rolls: kill coins = Intn(8)=6 + 3 + 3*2 = 15,
	// kill xp = 5+6*2 = 17, quest reward = 20 coins / 30 xp.
	if kill.Player.Coins != beforeCoinsA+15+20 {
		t.Fatalf("killer coins = %d, want %d", kill.Player.Coins, beforeCoinsA+15+20)
	}
	if kill.Player.XP != beforeXPA+17+30 {
		t.Fatalf("killer xp = %d, want %d", kill.Player.XP, beforeXPA+17+30)
	}
	if len(kill.Quests) != 1 || !kill.Quests[0].Done {
		t.Fatalf("killer quest should complete once: %+v", kill.Quests)
	}

	// every fight attached to the dead group must be gone immediately so
	// the other player cannot keep a stale duel alive into a respawn.
	s.playersMu.Lock()
	_, aOpen := s.state.fights["a"]
	_, bOpen := s.state.fights["b"]
	enemyHP := e.HP
	s.playersMu.Unlock()
	if aOpen || bOpen {
		t.Fatalf("kill left stale fights for shared enemy: a=%v b=%v", aOpen, bOpen)
	}
	if enemyHP != 0 {
		t.Fatalf("killed enemy hp should be 0, got %d", enemyHP)
	}

	// the second player's next action is clean and pays nothing.
	afterB := s.Command("b", "attack", 0)
	if afterB.Fight != nil {
		t.Fatalf("bystander should have no fight after kill: %+v", afterB.Fight)
	}
	if len(afterB.Events) == 0 {
		t.Fatal("bystander should get a clean event after the group dies")
	}
	if joined := strings.Join(afterB.Events, "\n"); !strings.Contains(joined, "nothing hostile") &&
		!strings.Contains(joined, "gone") {
		t.Fatalf("unexpected bystander event: %v", afterB.Events)
	}
	if afterB.Player.Coins != beforeCoinsB || afterB.Player.XP != beforeXPB {
		t.Fatalf("bystander received duplicate kill rewards: coins %d→%d xp %d→%d",
			beforeCoinsB, afterB.Player.Coins, beforeXPB, afterB.Player.XP)
	}
	if len(afterB.Quests) != 1 || afterB.Quests[0].Have != 0 || afterB.Quests[0].Done {
		t.Fatalf("bystander received duplicate quest credit: %+v", afterB.Quests)
	}
}

// TestStaleDeadEnemyFightPaysNoReward covers the manual/stale record
// case: a fight pointing at an already-dead enemy ends cleanly without
// any reward or panic.
func TestStaleDeadEnemyFightPaysNoReward(t *testing.T) {
	s := newTestServer(t)
	flatten(s)
	s.playersMu.Lock()
	s.state.rnd = rand.New(rand.NewSource(11))
	s.playersMu.Unlock()
	joined := s.Join("fp", "guest")

	s.playersMu.Lock()
	w := s.state
	e := &Enemy{ID: 700, Name: "dead choir", X: w.spawnX + 1, Y: w.spawnY, Count: 2, HP: 0, MaxHP: 10, Level: 1}
	w.enemies[e.ID] = e
	w.fights["fp"] = &Fight{EnemyID: e.ID, Name: e.Name, PlayerHP: joined.HP, PlayerMaxHP: joined.MaxHP}
	s.grantQuest(s.players["fp"], &QuestSpec{
		Title: "choir bounty", Objective: "kill", Target: "dead choir",
		Count: 1, RewardCoins: 20, RewardXP: 30,
	})
	s.playersMu.Unlock()

	res := s.Command("fp", "attack", 0)
	if res.Fight != nil {
		t.Fatalf("stale dead-enemy fight should end: %+v", res.Fight)
	}
	if res.Player.Coins != joined.Coins || res.Player.XP != joined.XP {
		t.Fatalf("stale fight paid rewards: coins %d→%d xp %d→%d",
			joined.Coins, res.Player.Coins, joined.XP, res.Player.XP)
	}
	if len(res.Quests) != 1 || res.Quests[0].Have != 0 || res.Quests[0].Done {
		t.Fatalf("stale fight advanced a quest: %+v", res.Quests)
	}
	s.playersMu.Lock()
	_, stillOpen := s.state.fights["fp"]
	s.playersMu.Unlock()
	if stillOpen {
		t.Fatal("stale fight record survived the action")
	}
}

// TestOpenFightIgnoresMissingOrDeadEnemy ensures a vanished/dead target
// never creates a nil-deref or stale duel record.
func TestOpenFightIgnoresMissingOrDeadEnemy(t *testing.T) {
	s := newTestServer(t)
	flatten(s)
	s.Join("fp", "guest")

	s.playersMu.Lock()
	p := s.players["fp"]
	w := s.state
	s.openFight(p, 987654) // missing enemy
	dead := &Enemy{ID: 321, Name: "corpse", X: w.spawnX + 1, Y: w.spawnY, Count: 1, HP: 0, MaxHP: 5, Level: 1}
	w.enemies[dead.ID] = dead
	s.openFight(p, dead.ID)
	_, hasFight := w.fights["fp"]
	s.playersMu.Unlock()
	if hasFight {
		t.Fatal("openFight must not open a duel against a missing/dead enemy")
	}
	if res := s.Command("fp", "noop", 0); res.Fight != nil {
		t.Fatalf("noop reported a nonexistent fight: %+v", res.Fight)
	}
}
