package game

import (
	"strings"
	"testing"
)

func TestSpawnEnemyGroupRejectsGarbage(t *testing.T) {
	s := newTestServer(t)
	s.DebugFlattenWorld()

	_, err := s.SpawnEnemyGroup(SpawnEnemyGroupSpec{Name: "", Count: 2, Level: 1})
	if err == nil || err.Error() != "name required" {
		t.Fatalf("empty name should fail with 'name required', got %v", err)
	}

	for _, tc := range []struct {
		name  string
		spec  SpawnEnemyGroupSpec
		field string
	}{
		{"count_zero", SpawnEnemyGroupSpec{Name: "x", Count: 0, Level: 1}, "count"},
		{"count_negative", SpawnEnemyGroupSpec{Name: "x", Count: -2, Level: 1}, "count"},
		{"count_over", SpawnEnemyGroupSpec{Name: "x", Count: 13, Level: 1}, "count"},
		{"level_zero", SpawnEnemyGroupSpec{Name: "x", Count: 1, Level: 0}, "level"},
		{"level_over", SpawnEnemyGroupSpec{Name: "x", Count: 1, Level: 100}, "level"},
	} {
		if _, err := s.SpawnEnemyGroup(tc.spec); err == nil {
			t.Fatalf("%s: %+v must fail", tc.name, tc.spec)
		} else if !strings.Contains(err.Error(), tc.field) {
			t.Fatalf("%s: error should mention %s, got %v", tc.name, tc.field, err)
		}
	}

	if _, err := s.SpawnEnemyGroup(SpawnEnemyGroupSpec{
		Name: "half anchor", Count: 2, Level: 1, X: intPtr(3),
	}); err == nil || err.Error() != "both anchor coords required (or neither)" {
		t.Fatalf("half anchor must be rejected, got %v", err)
	}
	_, err = s.SpawnEnemyGroup(SpawnEnemyGroupSpec{Name: "x", Count: 2, Level: 1, X: intPtr(9999), Y: intPtr(3)})
	if err == nil {
		t.Fatal("out-of-world anchor must fail")
	}

	// Inclusive upper boundaries are valid and clamp/derive stats.
	edge, err := s.SpawnEnemyGroup(SpawnEnemyGroupSpec{Name: "boundary band", Count: 12, Level: 99})
	if err != nil {
		t.Fatalf("count=12 level=99 boundary spawn rejected: %v", err)
	}
	if edge.Count != 12 || edge.Level != 99 {
		t.Fatalf("boundary spec not honored: %+v", edge)
	}
	wantMax := 5*edge.Count + 2*edge.Level
	if edge.MaxHP != wantMax || edge.HP < wantMax/2 || edge.HP > wantMax {
		t.Fatalf("boundary HP out of derived bounds [%d,%d]: %+v", wantMax/2, wantMax, edge)
	}
}

func TestSpawnEnemyGroupAnchoredAndRandom(t *testing.T) {
	s := newTestServer(t)
	s.DebugFlattenWorld() // empty walkable field, deterministic

	e, err := s.SpawnEnemyGroup(SpawnEnemyGroupSpec{Name: "black choir", Count: 2, Level: 1, X: intPtr(3), Y: intPtr(7)})
	if err != nil {
		t.Fatalf("anchored spawn: %v", err)
	}
	if e.X != 3 || e.Y != 7 {
		t.Fatalf("anchored spawn misplaced: %d,%d", e.X, e.Y)
	}
	if e.Count != 2 || e.Level != 1 {
		t.Fatalf("spec not honored: %+v", e)
	}
	wantMax := 5*2 + 2*1
	if e.MaxHP != wantMax || e.HP <= 0 || e.HP < wantMax/2 || e.HP > wantMax {
		t.Fatalf("anchored HP bounds wrong (max=%d): %+v", wantMax, e)
	}

	// nil anchors take the real random branch: in-bounds, walkable, not
	// stacked on the anchored group, and with derived HP bounds.
	rest, err := s.SpawnEnemyGroup(SpawnEnemyGroupSpec{Name: "rust hounds", Count: 4, Level: 3})
	if err != nil {
		t.Fatalf("random spawn: %v", err)
	}
	w := s.state
	if rest.X < 0 || rest.Y < 0 || rest.X >= w.ww || rest.Y >= w.wh {
		t.Fatalf("random spawn out of world: %d,%d", rest.X, rest.Y)
	}
	if rest.X == e.X && rest.Y == e.Y {
		t.Fatalf("random spawn stacked on anchored group at (%d,%d)", rest.X, rest.Y)
	}
	if !w.walkableAt(rest.X, rest.Y) {
		t.Fatalf("random spawn landed in water at %d,%d", rest.X, rest.Y)
	}
	if rest.Count != 4 || rest.Level != 3 {
		t.Fatalf("random spec not honored: %+v", rest)
	}
	wantRestMax := 5*4 + 2*3
	if rest.MaxHP != wantRestMax || rest.HP <= 0 || rest.HP < wantRestMax/2 || rest.HP > wantRestMax {
		t.Fatalf("random HP bounds wrong (max=%d): %+v", wantRestMax, rest)
	}

	// the readback sees both
	rows := s.Enemies()
	if len(rows) != 2 {
		t.Fatalf("Enemies() should report 1 anchored + 1 random group, got %+v", rows)
	}

	// the world version moved (renderers pick it up next frame)
	before := s.WorldSummary("").Version
	des := s.DespawnEnemy(e.ID)
	if !des {
		t.Fatal("despawn of a live group must report true")
	}
	if s.WorldSummary("").Version <= before {
		t.Fatal("despawn must bump the render version")
	}
	after := s.Enemies()
	if len(after) != 1 || after[0].ID == e.ID {
		t.Fatalf("despawn did not remove the group: %+v", after)
	}
	if s.DespawnEnemy(e.ID) {
		t.Fatal("second despawn must report false")
	}
}

func TestSpawnRejectsWaterAnchorAndAcceptsDryReplacement(t *testing.T) {
	s := newTestServer(t)
	s.DebugFlattenWorld()
	sum := s.WorldSummary("")
	wx, wy := sum.SpawnX+1, sum.SpawnY
	s.playersMu.Lock()
	s.state.setTileAbsolute(wx, wy, tileWater)
	s.playersMu.Unlock()

	if _, err := s.SpawnEnemyGroup(SpawnEnemyGroupSpec{
		Name: "wet ghouls", Count: 1, Level: 1, X: &wx, Y: &wy,
	}); err == nil {
		t.Fatal("water anchor must be rejected")
	} else if !strings.Contains(err.Error(), "walkable") {
		t.Fatalf("water anchor rejection should name walkability: %v", err)
	}

	s.playersMu.Lock()
	s.state.setTileAbsolute(wx, wy, tileField)
	s.playersMu.Unlock()
	dry, err := s.SpawnEnemyGroup(SpawnEnemyGroupSpec{
		Name: "dry ghouls", Count: 1, Level: 1, X: &wx, Y: &wy,
	})
	if err != nil {
		t.Fatalf("dry anchor rejected: %v", err)
	}
	if dry.X != wx || dry.Y != wy {
		t.Fatalf("dry anchor placed at (%d,%d), want (%d,%d)", dry.X, dry.Y, wx, wy)
	}
}

func TestAnnounceAndWorldSummary(t *testing.T) {
	s := newTestServer(t)
	sum := s.WorldSummary("")
	if sum.W != WorldW || sum.H != WorldH {
		t.Fatalf("summary dims = %dx%d, want %dx%d", sum.W, sum.H, WorldW, WorldH)
	}
	if sum.EnemyCount == 0 || len(sum.EnemyNames) != sum.EnemyCount {
		t.Fatalf("summary should see default enemy groups: %+v", sum)
	}
	for _, name := range sum.EnemyNames {
		if name == "" {
			t.Fatalf("summary enemy with empty name: %+v", sum.EnemyNames)
		}
	}
	if sum.MerchantX < 0 || sum.MerchantY < 0 {
		t.Fatalf("merchant dot missing: %+v", sum)
	}
	s.playersMu.Lock()
	walkableMerchant := s.state.walkableAt(sum.MerchantX, sum.MerchantY)
	s.playersMu.Unlock()
	if !walkableMerchant {
		t.Fatalf("merchant dot not on walkable terrain: (%d,%d)", sum.MerchantX, sum.MerchantY)
	}
	s.Announce("") // no-op, must not panic
}

func intPtr(n int) *int { return &n }

// --- WP-06 fight lifecycle ----------------------------------------------------

func TestDespawnEnemyDuringFightClearsFight(t *testing.T) {
	s := newTestServer(t)
	s.DebugFlattenWorld()
	s.Join("fp", "guest")
	sum := s.WorldSummary("")
	ex, ey := sum.SpawnX+2, sum.SpawnY
	e, err := s.SpawnEnemyGroup(SpawnEnemyGroupSpec{
		Name: "doomed choir", Count: 2, Level: 1, X: &ex, Y: &ey,
	})
	if err != nil {
		t.Fatalf("spawn enemy: %v", err)
	}
	s.playersMu.Lock()
	s.players["fp"].X, s.players["fp"].Y = ex-1, ey
	s.playersMu.Unlock()
	if _, ok := s.Move("fp", 1, 0); !ok {
		t.Fatal("move onto enemy failed")
	}
	before := s.Command("fp", "noop", 0)
	if before.Fight == nil || before.Fight.EnemyID != e.ID {
		t.Fatalf("fight not opened against spawned enemy %d: %+v", e.ID, before.Fight)
	}

	if !s.DespawnEnemy(e.ID) {
		t.Fatal("despawn of live enemy must succeed")
	}
	s.playersMu.Lock()
	_, open := s.state.fights["fp"]
	fightCount := len(s.state.fights)
	s.playersMu.Unlock()
	if open || fightCount != 0 {
		t.Fatalf("despawn left stale fights: open=%v count=%d", open, fightCount)
	}

	// The next fight action returns a clean result instead of panicking.
	after := s.Command("fp", "attack", 0)
	if after.Fight != nil {
		t.Fatalf("fight should be ended after despawn: %+v", after.Fight)
	}
	if len(after.Events) == 0 {
		t.Fatal("attack after despawn should return an event")
	}
	if joined := strings.Join(after.Events, "\n"); !strings.Contains(joined, "nothing hostile") &&
		!strings.Contains(joined, "gone") {
		t.Fatalf("unexpected attack event after despawn: %v", after.Events)
	}
}
