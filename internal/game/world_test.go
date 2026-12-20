package game

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"strings"
	"testing"

	"github.com/sp4aceman/ai-mud/internal/storage"
)

// TestTerrainEverythingReachable generates worlds repeatedly and
// asserts every dot lies in the same connected region as spawn — the
// no-dead-ends guarantee.
func TestTerrainEverythingReachable(t *testing.T) {
	for run := 0; run < 30; run++ {
		s := NewServer()
		w := s.state

		if !walkable(w.tiles, w.spawnX, w.spawnY) {
			t.Fatalf("spawn (%d,%d) is not walkable", w.spawnX, w.spawnY)
		}
		if !walkable(w.tiles, w.npcDot.X, w.npcDot.Y) {
			t.Fatalf("merchant at (%d,%d) is in the lake", w.npcDot.X, w.npcDot.Y)
		}

		// flood fill from spawn over the full snapshot's dots
		seen := map[[2]int]bool{{w.spawnX, w.spawnY}: true}
		frontier := [][2]int{{w.spawnX, w.spawnY}}
		for len(frontier) > 0 {
			c := frontier[len(frontier)-1]
			frontier = frontier[:len(frontier)-1]
			for _, d := range [4][2]int{{1, 0}, {-1, 0}, {0, 1}, {0, -1}} {
				nx, ny := c[0]+d[0], c[1]+d[1]
				if walkable(w.tiles, nx, ny) && !seen[[2]int{nx, ny}] {
					seen[[2]int{nx, ny}] = true
					frontier = append(frontier, [2]int{nx, ny})
				}
			}
		}
		for _, e := range w.enemies {
			if !seen[[2]int{e.X, e.Y}] {
				t.Fatalf("enemy group unreachable at (%d,%d)", e.X, e.Y)
			}
		}
		if !seen[[2]int{w.npcDot.X, w.npcDot.Y}] {
			t.Fatalf("merchant unreachable at (%d,%d)", w.npcDot.X, w.npcDot.Y)
		}
	}
}

// TestWaterBlocksMovement: water is impassable and the log says so.
func TestWaterBlocksMovement(t *testing.T) {
	s := NewServer()
	flatten(s)
	p := s.Join("fp", "guest")

	s.state.tiles[p.Y] = strings.Repeat(",", WorldW)
	row := []rune(s.state.tiles[p.Y])
	tilepos := p.X + 1
	if tilepos >= WorldW { // keep the east neighbour open elsewhere
		tilepos = p.X - 1
	}
	row[tilepos] = tileWater
	s.state.tiles[p.Y] = string(row)

	if tilepos > p.X {
		r := s.Interact("fp", 1, 0)
		if r.Player.X != p.X {
			t.Fatal("movement into water must not move the player")
		}
		if len(r.Events) == 0 || !strings.Contains(r.Events[len(r.Events)-1], "water") {
			t.Fatalf("water block should log why: %v", r.Events)
		}
	}
}

// TestFightLifecycle: bump → fight, attack kills, loot arrives, fight
// over. Seeded RNG keeps it deterministic.
func TestFightLifecycle(t *testing.T) {
	s := NewServer()
	flatten(s)
	s.state.rnd = rand.New(rand.NewSource(1))
	p := s.Join("fp", "guest")

	e := &Enemy{ID: 1, Name: "rust hounds", X: p.X + 1, Y: p.Y, Count: 2, HP: 1, MaxHP: 10, Level: 1}
	s.state.enemies[1] = e

	r := s.Interact("fp", 1, 0)
	if r.Fight == nil {
		t.Fatal("bumping an enemy dot must open a fight")
	}

	r = s.Command("fp", "attack", 0)
	if r.Fight != nil {
		t.Fatal("enemy with 1 hp must die on the first attack")
	}
	if r.Player.XP == 0 || r.Player.Coins <= p.Coins {
		t.Fatalf("kill should pay out: xp=%d coins=%d", r.Player.XP, r.Player.Coins)
	}
	if e.HP != 0 {
		t.Fatalf("dead enemy hp should be 0, got %d", e.HP)
	}

	// walking away is free again
	r = s.Interact("fp", 1, 0)
	if r.Fight != nil {
		t.Fatal("bumping the dead dot must not reopen a fight")
	}
}

// TestFightDeathRespawn: losing returns the player to spawn, halves
// the purse, and clears the fight — never a dead end.
func TestFightDeathRespawn(t *testing.T) {
	s := NewServer()
	flatten(s)
	s.state.rnd = rand.New(rand.NewSource(2))
	p := s.Join("fp", "guest")
	coinsBefore := p.Coins

	e := &Enemy{ID: 9, Name: "black choir", X: p.X + 1, Y: p.Y, Count: 4, HP: 1_000_000, MaxHP: 1_000_000, Level: 9}
	s.state.enemies[9] = e
	s.playersMu.Lock()
	s.players["fp"].HP = 1 // barely standing — one answering blow kills
	s.playersMu.Unlock()
	s.Interact("fp", 1, 0)

	r := s.Command("fp", "attack", 0)
	if r.Fight != nil {
		t.Fatal("death must clear the fight")
	}
	got := r.Player
	if got.X != WorldW/2 || got.Y != WorldH/2 {
		t.Fatalf("death should respawn at spawn, got (%d,%d)", got.X, got.Y)
	}
	if got.HP != got.MaxHP || got.Coins > coinsBefore/2+coinsBefore%2 {
		t.Fatalf("death should restore health and halve the purse: %+v", got)
	}
}

// TestStorePurchase: coin out, potion in; and closing works.
func TestStorePurchase(t *testing.T) {
	s := NewServer()
	flatten(s)
	p := s.Join("fp", "guest")
	s.playersMu.Lock()
	s.players["fp"].Coins = 50 // the starting purse can't afford much
	s.playersMu.Unlock()
	s.Command("fp", "buy", 1)

	got, _ := s.State("fp")
	if got.Coins != 38 || got.Inventory["dark potions"] != 1 {
		t.Fatalf("purchase failed: %+v", got)
	}

	r := s.Command("fp", "buy", 1)
	if r.Player.Coins != 26 || r.Player.Inventory["dark potions"] != 2 {
		t.Fatalf("after second purchase: %+v", r.Player)
	}

	r = s.Command("fp", "close", 0)
	if r.Shop != nil {
		t.Fatal("close must leave the store")
	}
	if got, _ := s.State("fp"); got.Coins != 26 {
		t.Fatalf("coins after close: %d", got.Coins)
	}
	_ = p
}

// TestTickRegen: wound players heal on the slow clock.
func TestTickRegen(t *testing.T) {
	s := NewServer()
	flatten(s)
	p := s.Join("fp", "guest")
	p.HP = 3
	p.Mana = 0
	s.playersMu.Lock()
	sp := s.players["fp"]
	sp.HP, sp.Mana = 3, 0
	s.playersMu.Unlock()

	for i := 0; i < 32; i++ {
		s.tick(i)
	}
	got, _ := s.State("fp")
	if got.HP <= 3 || got.Mana <= 0 {
		t.Fatalf("regen broken: %+v", got)
	}
}

// --- WP-13 growth/terrain/region/spawn regressions ---------------------------

func TestGrowthPreservesMemoryModeEditsAndGates(t *testing.T) {
	s := NewServer() // classic seed-env server: loaded == nil (memory mode)
	flatten(s)
	w := s.state

	// Seed authored rows for tiles just beyond the served rect without
	// applying/painting them yet: memory-mode growth must re-apply both
	// the terrain edit and the village gate on the rebuilt world.
	editX, editY := WorldW+13, 3
	editRow := storage.WorldObject{
		ID: 78, Kind: storage.ObjectEdit, Name: "future marker",
		Tiles: json.RawMessage(fmt.Sprintf(`[{"x":%d,"y":%d,"g":"T"}]`, editX, editY)),
	}
	s.objects = append(s.objects, editRow)
	if got := w.tileAt(editX, editY); got == 'T' {
		t.Fatal("edit should start outside the served rect before growth")
	}

	// Register an authored village row without painting first; growth in
	// memory mode must stamp its intrinsic gate on the rebuilt world.
	villageRow := storage.WorldObject{
		ID: 77, Kind: storage.ObjectVillage, Name: "memory hold",
		HomeX: WorldW + 8, HomeY: 3, Radius: 4,
	}
	s.objects = append(s.objects, villageRow)
	s.registerTown(villageRow)
	if got := w.tileAt(villageRow.HomeX, villageRow.HomeY); got == tileGate {
		t.Fatal("gate should not exist before growth paints it")
	}

	s.absorbInto(editX, editY, 1, 0)

	if got := w.tileAt(editX, editY); got != 'T' {
		t.Fatalf("memory-mode growth dropped authored terrain edit at %d,%d: %q",
			editX, editY, string(got))
	}
	if got := w.tileAt(villageRow.HomeX, villageRow.HomeY); got != tileGate {
		t.Fatalf("memory-mode growth dropped authored village gate at %d,%d: %q",
			villageRow.HomeX, villageRow.HomeY, string(got))
	}
}

func TestAllWaterSpawnFallbackNeverPanics(t *testing.T) {
	allWater := func(ww, wh int) []string {
		rows := make([]string, wh)
		for y := range rows {
			rows[y] = strings.Repeat(" ", ww)
		}
		return rows
	}

	// landSpawnRing carves the spawn tile itself (plus ring), updates the
	// region, and does not bump the version when called again unchanged.
	w := &worldState{
		ww: WorldW, wh: WorldH, tiles: allWater(WorldW, WorldH),
		chunks: map[chunkKey][]string{}, enemies: map[int]*Enemy{},
		fights: map[string]*Fight{}, rnd: rand.New(rand.NewSource(1)),
		maxGroups: 2, spawnX: 5, spawnY: 4,
	}
	s := &Server{state: w}
	if w.walkableAt(w.spawnX, w.spawnY) {
		t.Fatal("test setup: spawn should start as water")
	}
	s.landSpawnRing()
	if !w.walkableAt(w.spawnX, w.spawnY) {
		t.Fatalf("landSpawnRing did not carve spawn tile: (%d,%d)", w.spawnX, w.spawnY)
	}
	for _, d := range [][2]int{{1, 0}, {-1, 0}, {0, 1}, {0, -1}} {
		if !w.walkableAt(w.spawnX+d[0], w.spawnY+d[1]) {
			t.Fatalf("landSpawnRing did not carve neighbor %v", d)
		}
	}
	if len(w.region) == 0 || !w.regionContains(w.spawnX, w.spawnY) {
		t.Fatalf("region after all-water landSpawnRing invalid: len=%d spawn=%d,%d",
			len(w.region), w.spawnX, w.spawnY)
	}
	v := w.version
	s.landSpawnRing()
	if w.version != v {
		t.Fatalf("landSpawnRing bumped version with nothing to change: %d -> %d", v, w.version)
	}

	// pickSpawn carves on an all-water board so the returned tile is
	// walkable even before a ring pass.
	fresh := allWater(WorldW, WorldH)
	sx, sy := pickSpawn(fresh, WorldW, WorldH)
	if !walkable(fresh, sx, sy) {
		t.Fatalf("pickSpawn returned water on all-water board: (%d,%d)", sx, sy)
	}

	// recomputeRegion carves a fallback cell when every served tile is water.
	rw := &worldState{
		ww: 4, wh: 4, tiles: allWater(4, 4),
		enemies: map[int]*Enemy{}, fights: map[string]*Fight{},
	}
	rw.recomputeRegion(2, 2)
	if !rw.walkableAt(2, 2) || len(rw.region) == 0 || !rw.regionContains(2, 2) {
		t.Fatalf("recomputeRegion failed all-water fallback: walkable=%v region=%v",
			rw.walkableAt(2, 2), rw.region)
	}

	// Default world population on the carved all-water world cannot hit
	// Intn(0) and places dots on the carved land.
	populateDefaultWorld(s)
	if !w.walkableAt(w.npcDot.X, w.npcDot.Y) {
		t.Fatalf("merchant placed off carved land: %+v", w.npcDot)
	}
}

func TestRegionPrefersSpawnComponent(t *testing.T) {
	tiles := []string{
		",  ,,",
		",  ,,",
		",  ,,",
	}
	w := &worldState{ww: 5, wh: 3, tiles: tiles}
	w.recomputeRegion(0, 0)
	if len(w.region) != 3 || !w.regionContains(0, 0) || w.regionContains(3, 0) {
		t.Fatalf("region did not prefer spawn component: %v", w.region)
	}
	w.recomputeRegion(3, 0)
	if len(w.region) != 6 || !w.regionContains(3, 0) {
		t.Fatalf("region did not follow preferred origin: %v", w.region)
	}
}

func TestDiagonalGrowthOnlyCarvesFreshBand(t *testing.T) {
	dirs := []struct {
		name   string
		dx, dy int
	}{
		{"east-south", 1, 1},
		{"west-south", -1, 1},
		{"east-north", 1, -1},
		{"west-north", -1, -1},
	}
	for _, d := range dirs {
		t.Run(d.name, func(t *testing.T) {
			s := NewServer()
			w := s.state
			// Make all OLD terrain water; diagonal growth must not
			// terraform any tile inside the old rect.
			for y := range w.tiles {
				w.tiles[y] = strings.Repeat(" ", w.ww)
			}
			old := w.rect()
			nx, ny := old.right, old.bottom
			if d.dx < 0 {
				nx = old.left - 1
			}
			if d.dy < 0 {
				ny = old.top - 1
			}
			s.absorbInto(nx, ny, d.dx, d.dy)
			if !w.walkableAt(nx, ny) {
				t.Fatalf("diagonal %s target (%d,%d) not carved walkable",
					d.name, nx, ny)
			}
			for y := old.top; y < old.bottom; y++ {
				for x := old.left; x < old.right; x++ {
					if got := w.tileAt(x, y); got != tileWater {
						t.Fatalf("diagonal %s terraformed old terrain at (%d,%d): %q",
							d.name, x, y, string(got))
					}
				}
			}
		})
	}
}

func TestAbsorbRejectsHugeGrowthTarget(t *testing.T) {
	s := NewServer()
	w := s.state
	before := w.rect()
	v := w.version
	s.absorbInto(1<<30, -(1 << 30), 1, -1)
	if w.rect() != before {
		t.Fatalf("huge absorb target grew rect: %+v -> %+v", before, w.rect())
	}
	if w.version != v {
		t.Fatalf("huge absorb target bumped version: %d -> %d", v, w.version)
	}
	s.absorbInto(w.spawnX+1, w.spawnY, 1<<30, 0) // inside target, huge delta
	if w.rect() != before || w.version != v {
		t.Fatalf("huge move delta with inside target changed world: rect=%+v version=%d",
			w.rect(), w.version)
	}
}

func TestTerrainDeterministicNegativeSeamsAndEviction(t *testing.T) {
	seed := int64(20260909)
	spec := WorldSpec{Name: "terrain det", Seed: seed, WW: WorldW, WH: WorldH}
	s1 := NewServerWorld(spec)
	s2 := NewServerWorld(spec)
	s1.absorbInto(-70, -70, 0, 0)
	s2.absorbInto(-70, -70, 0, 0)
	if s1.state.rect() != s2.state.rect() {
		t.Fatalf("same seed grew to different rects: %+v vs %+v",
			s1.state.rect(), s2.state.rect())
	}
	for y := range s1.state.tiles {
		if s1.state.tiles[y] != s2.state.tiles[y] {
			t.Fatalf("same seed produced different terrain row %d", y)
		}
	}

	// Negative absolute tiles (including chunk seams) match the pure
	// chunk generator exactly.
	cache := map[chunkKey][]string{}
	samples := [][2]int{{-1, -1}, {-32, -1}, {-33, -1}, {-64, 5}, {-5, -32}, {5, -64}, {-69, -69}}
	for _, p := range samples {
		ccx, ccy := chunkOf(p[0], p[1])
		rows := genChunk(seed, cache, ccx, ccy)
		want := []rune(rows[floorMod(p[1], chunkSize)])[floorMod(p[0], chunkSize)]
		if got := s1.state.tileAt(p[0], p[1]); got != want {
			t.Fatalf("negative tile (%d,%d) = %q, generator = %q",
				p[0], p[1], string(got), string(want))
		}
	}

	// Cache size is bounded under many distinct chunks and eviction
	// regenerates identical rows deterministically.
	bounded := map[chunkKey][]string{}
	target := chunkKey{cx: -3, cy: 2}
	targetRows := append([]string(nil), genChunk(seed, bounded, target.cx, target.cy)...)
	for i := 0; i < chunkCacheCap*3; i++ {
		genChunk(seed, bounded, i-100, -(i/3)+7)
		if len(bounded) > chunkCacheCap {
			t.Fatalf("chunk cache exceeded cap %d: len=%d", chunkCacheCap, len(bounded))
		}
	}
	if len(bounded) == 0 || len(bounded) > chunkCacheCap {
		t.Fatalf("chunk cache size invalid: len=%d", len(bounded))
	}
	again := genChunk(seed, bounded, target.cx, target.cy)
	for i := range targetRows {
		if again[i] != targetRows[i] {
			t.Fatalf("evicted chunk regenerated differently at row %d: %q vs %q",
				i, again[i], targetRows[i])
		}
	}
}

func TestBlurPassGuardsRaggedFields(t *testing.T) {
	if got := blurPass(nil, 0); len(got) != 0 {
		t.Fatalf("nil blurPass returned %d rows", len(got))
	}
	ragged := [][]float64{{1, 2}, {3}}
	out := blurPass(ragged, 0)
	if len(out) != 2 || len(out[0]) != 2 || len(out[1]) != 1 {
		t.Fatalf("ragged horizontal blur shape: %+v", out)
	}
	out = blurPass(ragged, 1)
	if len(out) != 2 || len(out[0]) != 2 || len(out[1]) != 1 {
		t.Fatalf("ragged vertical blur shape: %+v", out)
	}
}

func TestRuntimeNegativeTerrainEditApplies(t *testing.T) {
	s := NewServerWorld(WorldSpec{
		Name: "runtime negative edit", Seed: 20260909, WW: WorldW, WH: WorldH,
	})
	if _, err := s.TerrainEdit(TerrainEditSpec{
		Name: "west marker", Tiles: []TileEdit{{X: -2, Y: 3, G: "T"}},
	}); err != nil {
		t.Fatalf("TerrainEdit at negative coord: %v", err)
	}
	if got := s.state.tileAt(-2, 3); got != 'T' {
		t.Fatalf("runtime negative edit not applied at -2,3: %q", string(got))
	}
	if s.state.wx0 > -2 {
		t.Fatalf("rect did not expand west for negative edit: origin %d", s.state.wx0)
	}
	if s.state.spawnX < 0 || s.state.spawnY < 0 || !s.state.walkableAt(s.state.spawnX, s.state.spawnY) {
		t.Fatalf("spawn became invalid after negative edit growth: (%d,%d)",
			s.state.spawnX, s.state.spawnY)
	}
}
