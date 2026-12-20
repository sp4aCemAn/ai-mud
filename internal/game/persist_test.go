package game

import (
	"encoding/json"
	"testing"

	"github.com/sp4aceman/ai-mud/internal/storage"
)

func TestNewServerWorldReplaysObjects(t *testing.T) {
	s := NewServerWorld(WorldSpec{
		Name: "ashfen",
		Seed: 20260909,
		WW:   WorldW,
		WH:   WorldH,
		Objects: []storage.WorldObject{
			{
				Kind:    storage.ObjectEnemyGroup,
				Name:    "black choir",
				HomeX:   5,
				HomeY:   5,
				Payload: json.RawMessage(`{"count":2,"level":2}`),
			},
			{
				Kind:    storage.ObjectMerchant,
				Name:    "ashfen peddler",
				HomeX:   3, // deliberately unfriendly spawn — engine should pick a spot
				HomeY:   3,
				Payload: json.RawMessage(`{"wares":["rope"]}`),
			},
		},
	})

	// the authored enemy group is live with its authored stats
	rows := s.Enemies()
	found := false
	for _, e := range rows {
		if e.Name == "black choir" {
			found = true
			if e.Count != 2 || e.Level != 2 {
				t.Fatalf("spec not honored: %+v", e)
			}
			if e.X < 0 || e.Y < 0 || e.X >= s.state.ww || e.Y >= s.state.wh {
				t.Fatalf("authored group out of world: %d,%d", e.X, e.Y)
			}
		}
	}
	if !found {
		t.Fatalf("authored group missing from readback: %+v", rows)
	}

	// the first friendly placement took the merchant dot
	if s.state.npcDot.Name != "ashfen peddler" {
		t.Fatalf("merchant not placed: %+v", s.state.npcDot)
	}
	if s.state.npcDot.X < 0 || !walkable(s.state.tiles, s.state.npcDot.X, s.state.npcDot.Y) {
		t.Fatalf("merchant not on a walkable tile: %+v", s.state.npcDot)
	}

	// summary agrees
	sum := s.WorldSummary("")
	if sum.MerchantX != s.state.npcDot.X || sum.EnemyCount < 1 {
		t.Fatalf("summary mismatch: %+v", sum)
	}
}

func hasEnemyNamed(sum WorldSummary, name string) bool {
	for _, n := range sum.EnemyNames {
		if n == name {
			return true
		}
	}
	return false
}

func TestPersistedSpawnNeverWater(t *testing.T) {
	// a rescued row that THOUGHT the spawn was walkable may be stale —
	// the chunk plane's look differs from the old finite generator's
	spec := WorldSpec{Name: "wet gate", Seed: 990099, WW: WorldW, WH: WorldH}
	s := NewServerWorld(spec)
	// find SOME water on the plane; pin the record's spawn there
	wx, wy := -1, -1
	for y := 0; y < s.state.wh && wx < 0; y++ {
		for x := 0; x < s.state.ww && wx < 0; x++ {
			if !s.state.walkableAt(x, y) {
				wx, wy = x, y
			}
		}
	}
	if wx < 0 {
		t.Skip("seed's boot rect has no water")
	}
	wc := WorldSpec{Name: "wet gate", Seed: spec.Seed, WW: spec.WW, WH: spec.WH,
		SpawnX: wx, SpawnY: wy}
	s2 := NewServerWorld(wc)
	if !s2.state.walkableAt(s2.state.spawnX, s2.state.spawnY) {
		t.Fatalf("boot spawned in water at %d,%d", s2.state.spawnX, s2.state.spawnY)
	}
}

func TestResizeKeepsPersistedContent(t *testing.T) {
	w := WorldSpec{
		Name: "held-field",
		Seed: 1001,
		WW:   WorldW,
		WH:   WorldH,
		Objects: []storage.WorldObject{
			{
				Kind:  storage.ObjectEnemyGroup,
				Name:  "held group",
				HomeX: 4,
				HomeY: 2,
			},
		},
	}
	s := NewServerWorld(w)
	sum := s.WorldSummary("")
	if !hasEnemyNamed(sum, "held group") {
		t.Fatal("authored group should be present at boot")
	}
	vBefore := sum.Version

	// resize to a bigger board: content must come back, same name
	s.Resize("fp", WorldW+10, WorldH+4)
	sum = s.WorldSummary("")
	if !hasEnemyNamed(sum, "held group") {
		t.Fatal("authored group must survive resize replay")
	}
	if sum.W == 40 || sum.H == 12 {
		t.Fatalf("world did not resize: %+v", sum)
	}

	// a second resize keeps it as well (seed replay is idempotent)
	s.Resize("fp", WorldW-8, WorldH-2)
	sum = s.WorldSummary("")
	if !hasEnemyNamed(sum, "held group") {
		t.Fatal("authored group must survive repeated resizes")
	}
	if sum.Version <= vBefore {
		t.Fatal("resize must bump the render version")
	}
}

// --- WP-06 replay/fight lifecycle --------------------------------------------

func startReplayFight(t *testing.T, s *Server, fp string) (enemyID int, fight int) {
	t.Helper()
	s.Join(fp, "guest")
	rows := s.Enemies()
	if len(rows) == 0 {
		t.Fatal("no live enemy to fight")
	}
	e := rows[0]
	s.playersMu.Lock()
	s.players[fp].X, s.players[fp].Y = e.X-1, e.Y
	s.playersMu.Unlock()
	if _, ok := s.Move(fp, 1, 0); !ok {
		t.Fatal("move onto enemy failed")
	}
	res := s.Command(fp, "noop", 0)
	if res.Fight == nil {
		t.Fatal("fight did not open")
	}
	return e.ID, res.Fight.EnemyID
}

// assertFightsPointLive fails if any fight is nil or references an enemy
// that is not in the live map, and returns the caller's fight record.
func assertFightsPointLive(t *testing.T, s *Server, fp string) *Fight {
	t.Helper()
	s.playersMu.Lock()
	defer s.playersMu.Unlock()
	for id, f := range s.state.fights {
		if f == nil || s.state.enemies[f.EnemyID] == nil {
			t.Fatalf("stale fight %q -> %+v (live enemies=%+v)", id, f, s.state.enemies)
		}
	}
	return s.state.fights[fp]
}

func TestReplayDuringFightPreservesLiveEnemyIDs(t *testing.T) {
	s := NewServerWorld(WorldSpec{
		ID: 9, Name: "replay fight", Seed: 20260909, WW: WorldW, WH: WorldH,
		Objects: []storage.WorldObject{{
			ID: 7, Kind: storage.ObjectEnemyGroup, Name: "held group",
			HomeX: 10, HomeY: 5, Payload: json.RawMessage(`{"count":2,"level":1}`),
		}},
	})
	// grow the plane after flattening? flatten keeps the world rect and
	// this authored row remains live; a resize triggers replayContentReared.
	s.DebugFlattenWorld()
	s.replayContent()
	enemyID, fightEnemyID := startReplayFight(t, s, "fp")
	if fightEnemyID != enemyID {
		t.Fatalf("fight enemy ID = %d, want live id %d", fightEnemyID, enemyID)
	}

	s.Resize("fp", WorldW+6, WorldH+2)
	live := s.Enemies()
	found := false
	for _, e := range live {
		if e.ID == enemyID && e.Name == "held group" {
			found = true
		}
	}
	if !found {
		t.Fatalf("replay did not preserve authored enemy id %d: %+v", enemyID, live)
	}
	f := assertFightsPointLive(t, s, "fp")
	if f == nil || f.EnemyID != enemyID {
		t.Fatalf("fight after replay = %+v, want enemy %d", f, enemyID)
	}

	// The next attack still resolves against the live enemy cleanly.
	act := s.Command("fp", "attack", 0)
	if len(act.Events) == 0 || act.Fight == nil || act.Fight.EnemyID != enemyID {
		t.Fatalf("attack after replay failed: fight=%+v events=%v", act.Fight, act.Events)
	}
	assertFightsPointLive(t, s, "fp")

	// Removing the authored enemy row replays without it: the fight must
	// be cleared and the next action must be a clean no-hostile result.
	if err := s.RemoveObject(7); err != nil {
		t.Fatalf("remove authored enemy row: %v", err)
	}
	s.playersMu.Lock()
	openCount := len(s.state.fights)
	_, hadFight := s.state.fights["fp"]
	s.playersMu.Unlock()
	if openCount != 0 || hadFight {
		t.Fatalf("removal replay left stale fights: %+v", s.state.fights)
	}
	after := s.Command("fp", "attack", 0)
	if after.Fight != nil || len(after.Events) == 0 {
		t.Fatalf("attack after removal replay: fight=%+v events=%v", after.Fight, after.Events)
	}
}

func TestReplayVillageGateSurvivesTerrainEdit(t *testing.T) {
	orders := []struct {
		name    string
		objects []storage.WorldObject
	}{
		{
			name: "village then edit",
			objects: []storage.WorldObject{
				{ID: 10, Kind: storage.ObjectVillage, Name: "gatehold", HomeX: 15, HomeY: 5, Radius: 4},
				{ID: 11, Kind: storage.ObjectEdit, Name: "road", Tiles: json.RawMessage(`[{"x":15,"y":5,"g":","},{"x":16,"y":6,"g":"T"}]`)},
			},
		},
		{
			name: "edit then village",
			objects: []storage.WorldObject{
				{ID: 11, Kind: storage.ObjectEdit, Name: "road", Tiles: json.RawMessage(`[{"x":15,"y":5,"g":","},{"x":16,"y":6,"g":"T"}]`)},
				{ID: 10, Kind: storage.ObjectVillage, Name: "gatehold", HomeX: 15, HomeY: 5, Radius: 4},
			},
		},
	}
	for _, ord := range orders {
		t.Run(ord.name, func(t *testing.T) {
			s := NewServerWorld(WorldSpec{
				Name: "gate replay", Seed: 20260909, WW: WorldW, WH: WorldH, Objects: ord.objects,
			})
			if got := s.state.tileAt(15, 5); got != tileGate {
				t.Fatalf("village gate overwritten by terrain edit: tile %q", string(got))
			}
			if got := s.state.tileAt(16, 6); got != 'T' {
				t.Fatalf("terrain edit not applied beside the gate: tile %q", string(got))
			}
			if tid := s.townAt(15, 5); tid != 10 {
				t.Fatalf("gate tile does not resolve to town 10: got %d", tid)
			}
		})
	}
}

// --- WP-13 replay validation & negative coordinates ---------------------------

func TestReplayPreservesNegativeAnchorAndTerrainEdit(t *testing.T) {
	s := NewServerWorld(WorldSpec{
		Name: "negative replay", Seed: 20260909, WW: WorldW, WH: WorldH,
		Objects: []storage.WorldObject{
			{
				ID: 31, Kind: storage.ObjectEdit, Name: "neg road",
				Tiles: json.RawMessage(`[{"x":-2,"y":-3,"g":","},{"x":-3,"y":-3,"g":"."}]`),
			},
			{
				ID: 32, Kind: storage.ObjectEnemyGroup, Name: "negative band",
				HomeX: -2, HomeY: -3, Payload: json.RawMessage(`{"count":1,"level":1}`),
			},
		},
	})

	if got := s.state.tileAt(-2, -3); got != ',' {
		t.Fatalf("negative terrain edit not applied at -2,-3: tile %q", string(got))
	}
	if got := s.state.tileAt(-3, -3); got != '.' {
		t.Fatalf("second negative terrain edit not applied at -3,-3: tile %q", string(got))
	}
	if s.state.wx0 > -2 || s.state.wy0 > -3 {
		t.Fatalf("served rect did not expand to negative content: origin (%d,%d)",
			s.state.wx0, s.state.wy0)
	}

	sum := s.WorldSummary("")
	found := false
	for _, e := range s.Enemies() {
		if e.Name != "negative band" {
			continue
		}
		found = true
		if e.X != -2 || e.Y != -3 {
			t.Fatalf("negative authored anchor relocated: got (%d,%d), want (-2,-3) (spawn %d,%d)",
				e.X, e.Y, sum.SpawnX, sum.SpawnY)
		}
	}
	if !found {
		t.Fatal("negative authored enemy group missing from replay")
	}
}

func TestPersistedDimsClampedSafely(t *testing.T) {
	cases := []struct {
		name   string
		ww, wh int
	}{
		{name: "zero", ww: 0, wh: 0},
		{name: "negative", ww: -50, wh: -20},
		{name: "oversized", ww: MaxW + 50, wh: MaxH + 50},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := NewServerWorld(WorldSpec{
				Name: "dim " + tc.name, Seed: 20260909, WW: tc.ww, WH: tc.wh,
			})
			w := s.state
			if w.ww < MinW || w.ww > MaxW || w.wh < MinH || w.wh > MaxH {
				t.Fatalf("dims not clamped: got %dx%d", w.ww, w.wh)
			}
			if len(w.tiles) != w.wh {
				t.Fatalf("tile rows mismatch: %d rows for height %d", len(w.tiles), w.wh)
			}
			if !w.walkableAt(w.spawnX, w.spawnY) {
				t.Fatalf("spawn not walkable after dim clamp: (%d,%d)", w.spawnX, w.spawnY)
			}
			if len(w.region) == 0 || !w.regionContains(w.spawnX, w.spawnY) {
				t.Fatalf("region invalid after dim clamp: len=%d spawn=(%d,%d)",
					len(w.region), w.spawnX, w.spawnY)
			}
		})
	}
}

func TestPersistedMalformedRowsAndSpawnSafe(t *testing.T) {
	s := NewServerWorld(WorldSpec{
		Name: "malformed rows", Seed: 20260909, WW: WorldW, WH: WorldH,
		SpawnX: -9, SpawnY: 1 << 20, // out-of-range persisted spawn
		Objects: []storage.WorldObject{
			{ID: 1, Kind: storage.ObjectEdit, Name: "bad json", Tiles: json.RawMessage(`{"not":"array"}`)},
			{ID: 2, Kind: storage.ObjectEdit, Name: "bad glyph", Tiles: json.RawMessage(`[{"x":0,"y":0,"g":"\u001b"}]`)},
			{ID: 3, Kind: storage.ObjectEnemyGroup, Name: "far group", HomeX: 1 << 30, HomeY: -(1 << 30), Payload: json.RawMessage(`not-json`)},
			{ID: 4, Kind: storage.ObjectVillage, Name: "huge radius", HomeX: 8, HomeY: 4, Radius: 1 << 40, Payload: json.RawMessage(`{}`)},
			{ID: 5, Kind: "bogus", Name: "unknown kind"},
		},
	})
	w := s.state
	if !w.walkableAt(w.spawnX, w.spawnY) {
		t.Fatalf("invalid persisted spawn was not repaired to walkable: (%d,%d)", w.spawnX, w.spawnY)
	}
	if w.spawnX < 0 || w.spawnY < 0 || w.spawnX >= WorldW || w.spawnY >= WorldH {
		t.Fatalf("repaired spawn outside boot rect: (%d,%d)", w.spawnX, w.spawnY)
	}
	if w.ww > MaxW || w.wh > MaxH {
		t.Fatalf("malformed far anchor forced unbounded growth: %dx%d", w.ww, w.wh)
	}
	for _, row := range w.tiles {
		for _, r := range row {
			if r == '\x1b' {
				t.Fatal("malformed control glyph was applied to terrain")
			}
		}
	}
	for _, o := range s.Objects() {
		if o.Kind == "bogus" {
			t.Fatalf("unknown persisted object kind survived replay: %+v", o)
		}
	}
	row, ok := s.townRows[4]
	if !ok || row.Radius > maxReplayObjectRadius {
		t.Fatalf("persisted village radius not clamped: ok=%v radius=%d", ok, row.Radius)
	}
	if tc := s.DebugTown(4); tc == nil {
		t.Fatal("clamped persisted village failed to build")
	}
}
