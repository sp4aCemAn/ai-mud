package game

import (
	"encoding/json"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/sp4aceman/ai-mud/internal/storage"
)

// liveEnemyByName returns a snapshot of the live enemy with name.
func liveEnemyByName(t *testing.T, s *Server, name string) Enemy {
	t.Helper()
	s.playersMu.Lock()
	defer s.playersMu.Unlock()
	for _, e := range s.state.enemies {
		if e != nil && e.Name == name {
			return *e
		}
	}
	t.Fatalf("live enemy %q missing", name)
	return Enemy{}
}

func TestNewServerWorldReplaysObjects(t *testing.T) {
	s := NewServerWorld(WorldSpec{
		Name: "ashfen",
		Seed: 20260909,
		WW:   WorldW,
		WH:   WorldH,
		Objects: []storage.WorldObject{
			{
				ID:      11,
				Kind:    storage.ObjectEnemyGroup,
				Name:    "black choir",
				HomeX:   5,
				HomeY:   5,
				Payload: json.RawMessage(`{"count":2,"level":2}`),
			},
			{
				ID:      12,
				Kind:    storage.ObjectMerchant,
				Name:    "ashfen peddler",
				HomeX:   3, // deliberately unfriendly spawn — engine should pick a spot
				HomeY:   3,
				Payload: json.RawMessage(`{"wares":["rope"]}`),
			},
			{
				ID:    13,
				Kind:  storage.ObjectEdit,
				Name:  "road",
				Tiles: json.RawMessage(`[{"x":2,"y":2,"g":"T"}]`),
			},
		},
	})

	// the authored enemy group is live with its authored stats, walkable
	// position, and row linkage preserved.
	rows := s.Enemies()
	found := false
	for _, e := range rows {
		if e.Name == "black choir" {
			found = true
			if e.Count != 2 || e.Level != 2 {
				t.Fatalf("spec not honored: %+v", e)
			}
			s.playersMu.Lock()
			walkablePos := s.state.walkableAt(e.X, e.Y)
			s.playersMu.Unlock()
			if !walkablePos {
				t.Fatalf("authored group not on walkable tile: %d,%d", e.X, e.Y)
			}
		}
	}
	if !found {
		t.Fatalf("authored group missing from readback: %+v", rows)
	}
	liveEnemy := liveEnemyByName(t, s, "black choir")
	if liveEnemy.ObjID != 11 {
		t.Fatalf("authored enemy linkage wrong: ObjID=%d want 11", liveEnemy.ObjID)
	}

	// the authored terrain edit replayed onto the grid.
	s.playersMu.Lock()
	editGlyph := s.state.tileAt(2, 2)
	npcDot := s.state.npcDot
	ww, wh := s.state.ww, s.state.wh
	s.playersMu.Unlock()
	if editGlyph != 'T' {
		t.Fatalf("authored terrain edit not replayed at 2,2: %q", string(editGlyph))
	}

	// the first friendly placement took the merchant dot and row linkage.
	if npcDot.Name != "ashfen peddler" || npcDot.ObjID != 12 {
		t.Fatalf("merchant not placed/linked: %+v", npcDot)
	}
	if npcDot.X < 0 || npcDot.Y < 0 || npcDot.X >= ww || npcDot.Y >= wh ||
		!walkable(s.state.tiles, npcDot.X, npcDot.Y) {
		t.Fatalf("merchant not on a walkable tile: %+v", npcDot)
	}

	// authored rows all replayed and read back.
	objs := s.Objects()
	if len(objs) != 3 {
		t.Fatalf("replayed objects = %d, want 3: %+v", len(objs), objs)
	}
	var objIDs []int64
	for _, o := range objs {
		objIDs = append(objIDs, o.ID)
	}
	if !reflect.DeepEqual(objIDs, []int64{11, 12, 13}) {
		t.Fatalf("replayed object ids = %v, want [11 12 13]", objIDs)
	}

	// summary agrees
	sum := s.WorldSummary("")
	if sum.MerchantX != npcDot.X || sum.EnemyCount != 1 || !hasEnemyNamed(sum, "black choir") {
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
	// A persisted record whose spawn tile is water after replay (a stale
	// rescued coordinate, or an edit row painting the tile) must fall
	// back to a walkable spawn instead of booting in the lake.
	const wx, wy = 1, 1
	s := NewServerWorld(WorldSpec{
		Name: "wet gate", Seed: testWorldSeed, WW: WorldW, WH: WorldH,
		SpawnX: wx, SpawnY: wy,
		Objects: []storage.WorldObject{{
			ID: 1, Kind: storage.ObjectEdit, Name: "lake",
			Tiles: json.RawMessage(`[{"x":1,"y":1,"g":" "}]`),
		}},
	})
	s.playersMu.Lock()
	tile := s.state.tileAt(wx, wy)
	spawnX, spawnY := s.state.spawnX, s.state.spawnY
	walkableSpawn := s.state.walkableAt(spawnX, spawnY)
	inRect := s.state.inRect(spawnX, spawnY)
	s.playersMu.Unlock()
	if tile != tileWater {
		t.Fatalf("fixture edit did not paint water at (%d,%d): %q", wx, wy, string(tile))
	}
	if !walkableSpawn || !inRect {
		t.Fatalf("boot spawned in water/off-rect at %d,%d (walkable=%v inRect=%v)",
			spawnX, spawnY, walkableSpawn, inRect)
	}
	if spawnX == wx && spawnY == wy {
		t.Fatalf("boot kept the water spawn coordinate (%d,%d)", spawnX, spawnY)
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
				ID:      41,
				Kind:    storage.ObjectEnemyGroup,
				Name:    "held group",
				HomeX:   4,
				HomeY:   2,
				Payload: json.RawMessage(`{"count":2,"level":1}`),
			},
		},
	}
	s := NewServerWorld(w)
	sum := s.WorldSummary("")
	if !hasEnemyNamed(sum, "held group") {
		t.Fatal("authored group should be present at boot")
	}
	if e := liveEnemyByName(t, s, "held group"); e.Count != 2 || e.Level != 1 || e.ObjID != 41 {
		t.Fatalf("authored group linkage/stats wrong at boot: %+v", e)
	}
	vBefore := sum.Version

	// resize to a bigger board: content must come back, same name/row id.
	s.Resize("fp", WorldW+10, WorldH+4)
	sum = s.WorldSummary("")
	if !hasEnemyNamed(sum, "held group") {
		t.Fatal("authored group must survive resize replay")
	}
	if sum.W == WorldW || sum.H == WorldH {
		t.Fatalf("world did not grow: %+v", sum)
	}
	if e := liveEnemyByName(t, s, "held group"); e.ObjID != 41 || e.Count != 2 || e.Level != 1 {
		t.Fatalf("authored group linkage/stats drifted after growth: %+v", e)
	}
	if sum.Version <= vBefore {
		t.Fatal("growth must bump the render version")
	}
	afterGrow := sum

	// A second resize requesting a smaller board is a no-op (the world
	// only grows): dims/version/content stay exactly as after the growth.
	s.Resize("fp", WorldW-8, WorldH-2)
	sum = s.WorldSummary("")
	if sum.W != afterGrow.W || sum.H != afterGrow.H {
		t.Fatalf("shrink-nop resize changed dims: %dx%d -> %dx%d",
			afterGrow.W, afterGrow.H, sum.W, sum.H)
	}
	if sum.Version != afterGrow.Version {
		t.Fatalf("shrink-noop resize bumped version: %d -> %d",
			afterGrow.Version, sum.Version)
	}
	if !hasEnemyNamed(sum, "held group") {
		t.Fatal("authored group must survive repeated resizes")
	}
	if e := liveEnemyByName(t, s, "held group"); e.ObjID != 41 {
		t.Fatalf("authored group row linkage lost after shrink-noop: %+v", e)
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
	if len(s.Enemies()) != 0 {
		t.Fatalf("removed authored enemy survived replay: %+v", s.Enemies())
	}
	if len(s.Objects()) != 0 {
		t.Fatalf("removed authored row survived: %+v", s.Objects())
	}
	after := s.Command("fp", "attack", 0)
	if after.Fight != nil || len(after.Events) == 0 {
		t.Fatalf("attack after removal replay: fight=%+v events=%v", after.Fight, after.Events)
	}
	if joined := strings.Join(after.Events, "\n"); !strings.Contains(joined, "nothing hostile") &&
		!strings.Contains(joined, "gone") {
		t.Fatalf("attack after removal event unexpected: %v", after.Events)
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
			if len(s.Objects()) != 2 {
				t.Fatalf("replayed objects = %d, want village+edit: %+v", len(s.Objects()), s.Objects())
			}
			if _, ok := s.townRows[10]; !ok {
				t.Fatalf("village row not registered in townRows: %+v", s.townRows)
			}
			tc := s.townOrBuild(10)
			if tc == nil || tc.Name != "gatehold" {
				t.Fatalf("replayed village did not build: %+v", tc)
			}
		})
	}
}

func TestReplayOrderDeterministicAcrossRepeats(t *testing.T) {
	spec := WorldSpec{
		Name: "deterministic replay", Seed: testWorldSeed, WW: WorldW, WH: WorldH,
		Objects: []storage.WorldObject{
			{ID: 21, Kind: storage.ObjectEdit, Name: "road", Tiles: json.RawMessage(`[{"x":5,"y":5,"g":"T"},{"x":6,"y":5,"g":"."}]`)},
			{ID: 22, Kind: storage.ObjectVillage, Name: "orderhold", HomeX: 7, HomeY: 5, Radius: 4},
			{ID: 23, Kind: storage.ObjectEnemyGroup, Name: "order band", HomeX: 9, HomeY: 5, Payload: json.RawMessage(`{"count":2,"level":2}`)},
		},
	}
	var baseTiles []string
	var baseObjects []ObjectSummary
	var baseEnemies []EnemySummary
	var baseTown storage.WorldObject
	for run := 0; run < 5; run++ {
		s := NewServerWorld(spec)
		s.playersMu.Lock()
		tiles := append([]string(nil), s.state.tiles...)
		townRow := s.townRows[22]
		s.playersMu.Unlock()
		objs := s.Objects()
		enemies := s.Enemies()
		sort.Slice(enemies, func(i, j int) bool {
			if enemies[i].Name != enemies[j].Name {
				return enemies[i].Name < enemies[j].Name
			}
			return enemies[i].ID < enemies[j].ID
		})
		if run == 0 {
			baseTiles, baseObjects, baseEnemies, baseTown = tiles, objs, enemies, townRow
			continue
		}
		if !reflect.DeepEqual(tiles, baseTiles) {
			t.Fatalf("run %d terrain differs across identical replays", run)
		}
		if !reflect.DeepEqual(objs, baseObjects) {
			t.Fatalf("run %d object readback differs: %+v vs %+v", run, objs, baseObjects)
		}
		if !reflect.DeepEqual(enemies, baseEnemies) {
			t.Fatalf("run %d enemies differ: %+v vs %+v", run, enemies, baseEnemies)
		}
		if !reflect.DeepEqual(townRow, baseTown) {
			t.Fatalf("run %d town row differs: %+v vs %+v", run, townRow, baseTown)
		}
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
			{
				ID: 33, Kind: storage.ObjectEnemyGroup, Name: "positive band",
				HomeX: 6, HomeY: 4, Payload: json.RawMessage(`{"count":1,"level":1}`),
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
	if e := liveEnemyByName(t, s, "negative band"); e.X != -2 || e.Y != -3 || e.ObjID != 32 {
		t.Fatalf("negative authored linkage/anchor wrong: %+v", e)
	}
	if e := liveEnemyByName(t, s, "positive band"); e.ObjID != 33 || e.Count != 1 || e.Level != 1 {
		t.Fatalf("positive authored enemy lost/wrong: %+v", e)
	}
}

func TestPersistedDimsClampedSafely(t *testing.T) {
	cases := []struct {
		name         string
		ww, wh       int
		wantW, wantH int
	}{
		{name: "zero", ww: 0, wh: 0, wantW: MinW, wantH: MinH},
		{name: "negative", ww: -50, wh: -20, wantW: MinW, wantH: MinH},
		{name: "tiny_positive", ww: 1, wh: 1, wantW: MinW, wantH: MinH},
		{name: "oversized", ww: MaxW + 50, wh: MaxH + 50, wantW: MaxW, wantH: MaxH},
		{name: "huge", ww: 1 << 30, wh: 1 << 30, wantW: MaxW, wantH: MaxH},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := NewServerWorld(WorldSpec{
				Name: "dim " + tc.name, Seed: testWorldSeed, WW: tc.ww, WH: tc.wh,
			})
			w := s.state
			if w.ww != tc.wantW || w.wh != tc.wantH {
				t.Fatalf("dims = %dx%d, want clamped %dx%d", w.ww, w.wh, tc.wantW, tc.wantH)
			}
			if len(w.tiles) != w.wh {
				t.Fatalf("tile rows mismatch: %d rows for height %d", len(w.tiles), w.wh)
			}
			for y, row := range w.tiles {
				if got := len([]rune(row)); got != w.ww {
					t.Fatalf("row %d width = %d, want %d", y, got, w.ww)
				}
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
