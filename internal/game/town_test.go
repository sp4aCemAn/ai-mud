package game

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/sp4aceman/ai-mud/internal/storage"
)

func gateTownRow(t *testing.T, id int64, name string, homeX, homeY int) storage.WorldObject {
	t.Helper()
	return storage.WorldObject{
		ID: id, Kind: storage.ObjectVillage, Name: name,
		HomeX: homeX, HomeY: homeY, Radius: 4,
		Payload: json.RawMessage(`{"npcs":[
			{"type":"innkeep","name":"Harl the keeper","x":3,"y":2},
			{"type":"villager","name":"Rosie","x":6,"y":3}
		]}`),
	}
}

func TestBuildTownLayout(t *testing.T) {
	tc := buildTown(gateTownRow(t, 7, "ashfen", 50, 20))

	// deterministic fixed rect walled on the entire rim except the
	// single west-rim exit doorway.
	if tc.TW < 11 || tc.TH < 5 { // the clamp floor
		t.Fatalf("town dims: %dx%d", tc.TW, tc.TH)
	}
	if got := tc.Tiles[0]; got != strings.Repeat("╬", tc.TW) {
		t.Fatalf("north rim not walled: %q", got)
	}
	if got := tc.Tiles[tc.TH-1]; got != strings.Repeat("╬", tc.TW) {
		t.Fatalf("south rim not walled: %q", got)
	}
	// the doorway pair: Exit on the rim, Entry one inside, both land
	if tc.ExitX != 0 || tc.ExitY != tc.TH/2 || tc.EntryX != 1 || tc.EntryY != tc.TH/2 {
		t.Fatalf("doorways: entry(%d,%d) exit(%d,%d)", tc.EntryX, tc.EntryY, tc.ExitX, tc.ExitY)
	}
	for y := 1; y < tc.TH-1; y++ {
		row := []rune(tc.Tiles[y])
		if row[tc.TW-1] != '╬' {
			t.Fatalf("east rim row %d not walled: %q", y, tc.Tiles[y])
		}
		if y == tc.ExitY {
			if row[0] != '=' {
				t.Fatalf("exit doorway at (%d,%d) = %q, want '='", tc.ExitX, y, string(row[0]))
			}
		} else if row[0] != '╬' {
			t.Fatalf("west rim row %d not walled: %q", y, tc.Tiles[y])
		}
	}
	if !townWalkable(tc, tc.EntryX, tc.EntryY) || !townWalkable(tc, tc.ExitX+1, tc.ExitY) {
		t.Fatal("doorway tiles must be walkable")
	}
	// the NPC roster projected onto walkable dots
	for _, d := range tc.Dots {
		if !townWalkable(tc, d.X, d.Y) {
			t.Fatalf("npc %q landed on a wall: (%d,%d)", d.Name, d.X, d.Y)
		}
	}
	if len(tc.Dots) != 2 {
		t.Fatalf("roster: %v", tc.Dots)
	}
}

func TestTownEnterExitRoundtrip(t *testing.T) {
	s := NewServerWorld(WorldSpec{Name: "gateworld", Seed: 20260909, WW: WorldW, WH: WorldH})
	s.Join("fp", "guest")
	w := s.state
	row := gateTownRow(t, 7, "ashfen", 50, 20)
	s.registerTown(row)

	// dampen the door: the gate 町 must be painted for the door to read
	gx, gy := row.HomeX, row.HomeY
	if gx >= w.ww || gy >= w.wh {
		// grow the plane out to the gate (world is infinite)
		s.absorbInto(gx, gy, 1, 1)
		w = s.state
	}
	if _, err := s.PlaceObject(ObjectSpec{Kind: storage.ObjectEdit, Name: "gate",
		Tiles: json.RawMessage(`[{"x":` + strconv.Itoa(gx) + `,"y":` + strconv.Itoa(gy) + `,"g":"町"}]`)}); err != nil {
		t.Fatalf("paint town gate edit: %v", err)
	}

	// walk to the door: teleport-safe (walk back to spawn, spawn just by
	// putting the player adjacent). Cheaper: set the position directly.
	p := s.players["fp"]
	p.X = gx - 1
	p.Y = gy

	// step onto 町 → inside the town
	if _, ok := s.Move("fp", 1, 0); !ok {
		t.Fatal("move toward the gate")
	}
	if p.townRef == nil || p.townRef.TownID != 7 {
		t.Fatalf("player should be inside town 7: %+v", p.townRef)
	}
	tc := s.townOrBuild(7)
	if p.X != tc.EntryX || p.Y != tc.EntryY {
		t.Fatalf("player materialized at (%d,%d), want entry (%d,%d)",
			p.X, p.Y, tc.EntryX, tc.EntryY)
	}

	// the town view shape: small rect, NPC dots present
	inside := s.WorldView("fp")
	if inside.W == WorldW || inside.H == WorldH {
		t.Fatalf("town view shape was the world rect: %+v", inside.W)
	}
	foundNPC := false
	for _, d := range inside.Dots {
		if d.Kind == "npc_town" && d.Name == "Harl the keeper" {
			foundNPC = true
		}
	}
	if !foundNPC {
		t.Fatalf("town view missing the innkeep dot: %+v", inside.Dots)
	}

	// walk west one step: over the rim tile (x=0) → OUT through the door
	if _, ok := s.Move("fp", -1, 0); !ok {
		t.Fatal("exit move should succeed")
	}
	if p.townRef != nil {
		t.Fatalf("exit should clear the nesting ref: %+v", p.townRef)
	}
	// EXACT world coords restored
	if p.X != gx-1 || p.Y != gy {
		t.Fatalf("return coords wrong: (%d,%d) want (%d,%d)", p.X, p.Y, gx-1, gy)
	}

	// and the summary now reports the outside truth again
}

func TestTownCoPresenceAndFightBlock(t *testing.T) {
	s := NewServerWorld(WorldSpec{Name: "crowd", Seed: testWorldSeed, WW: WorldW, WH: WorldH})
	s.Join("fpA", "Ada")
	s.Join("fpB", "Bo")
	row := gateTownRow(t, 11, "harborgate", 30, 10)
	s.registerTown(row)

	// both enter through the door directly; the entry spread keeps them
	// on distinct tiles rather than stacking.
	s.enterTown(s.players["fpA"], 11)
	s.enterTown(s.players["fpB"], 11)
	a, b := s.players["fpA"], s.players["fpB"]
	tc := s.townOrBuild(11)
	if a.townRef == nil || a.townRef.TownID != 11 || b.townRef == nil || b.townRef.TownID != 11 {
		t.Fatalf("players did not enter town 11: A=%+v B=%+v", a.townRef, b.townRef)
	}
	if a.X == b.X && a.Y == b.Y {
		t.Fatalf("enterTown stacked players at (%d,%d)", a.X, a.Y)
	}

	// Put them on known walkable non-door, non-NPC tiles for the
	// co-presence + same-tile blocking checks.
	s.playersMu.Lock()
	a.X, a.Y = tc.EntryX, tc.EntryY
	b.X, b.Y = tc.EntryX+1, tc.EntryY
	s.playersMu.Unlock()

	// co-presence: each view composites the other player's dot at their
	// actual tile.
	viewA := s.TownView("fpA", 11)
	foundB := false
	for _, d := range viewA.Dots {
		if d.Kind == "player_town" && d.Name == "Bo" && d.X == b.X && d.Y == b.Y {
			foundB = true
		}
	}
	if !foundB {
		t.Fatalf("Bo's co-presence dot missing/wrong in Ada's view (%d,%d): %+v",
			b.X, b.Y, viewA.Dots)
	}
	viewB := s.TownView("fpB", 11)
	foundA := false
	for _, d := range viewB.Dots {
		if d.Kind == "player_town" && d.Name == "Ada" && d.X == a.X && d.Y == a.Y {
			foundA = true
		}
	}
	if !foundA {
		t.Fatalf("Ada's co-presence dot missing/wrong in Bo's view (%d,%d): %+v",
			a.X, a.Y, viewB.Dots)
	}

	// B stepping west onto A's tile is blocked (occupancy), not stacked.
	bStartX, bStartY := b.X, b.Y
	if _, ok := s.Move("fpB", -1, 0); !ok {
		t.Fatal("blocked town step should still report ok")
	}
	if b.X != bStartX || b.Y != bStartY {
		t.Fatalf("players stacked on the same town tile: B moved to (%d,%d), A at (%d,%d)",
			b.X, b.Y, a.X, a.Y)
	}
	if ev := lastEventFor(s, "fpB"); !strings.Contains(ev, "Ada stands in your way") {
		t.Fatalf("same-tile block event missing: %q", ev)
	}
	// A free neighbouring tile still moves.
	if _, ok := s.Move("fpB", 1, 0); !ok {
		t.Fatal("free town step failed")
	}
	if b.X != bStartX+1 || b.Y != bStartY {
		t.Fatalf("free town step landed at (%d,%d), want (%d,%d)",
			b.X, b.Y, bStartX+1, bStartY)
	}
}

func inTown(p *Player) bool { return p.townRef != nil }

func TestEnterBlockedMidFight(t *testing.T) {
	s := NewServerWorld(WorldSpec{Name: "duel", Seed: testWorldSeed, WW: WorldW, WH: WorldH})
	s.DebugFlattenWorld()
	s.Join("fp", "guest")

	sum := s.WorldSummary("")
	doorX, doorY := sum.SpawnX+1, sum.SpawnY
	// A real registered village door immediately east of the player.
	village, err := s.PlaceObject(ObjectSpec{
		Kind: storage.ObjectVillage, Name: "duelhold", Radius: 4,
		X: &doorX, Y: &doorY, Data: json.RawMessage(`{"npcs":[]}`),
	})
	if err != nil {
		t.Fatalf("place village: %v", err)
	}
	if got := s.townAt(doorX, doorY); got != village.ID {
		t.Fatalf("village door not registered: townAt=%d want %d", got, village.ID)
	}
	// A real enemy directly north opens a genuine fight on bump; the
	// player stays on spawn, adjacent to the door.
	enemyX, enemyY := sum.SpawnX, sum.SpawnY-1
	if _, err := s.SpawnEnemyGroup(SpawnEnemyGroupSpec{
		Name: "duel wights", Count: 1, Level: 1, X: &enemyX, Y: &enemyY,
	}); err != nil {
		t.Fatalf("spawn enemy: %v", err)
	}
	if _, ok := s.Move("fp", 0, -1); !ok {
		t.Fatal("move into enemy failed")
	}
	if res := s.Command("fp", "noop", 0); res.Fight == nil {
		t.Fatal("bump did not open a real fight")
	}
	p, _ := s.State("fp")
	x0, y0 := p.X, p.Y

	if _, ok := s.Move("fp", 1, 0); !ok {
		t.Fatal("move toward door should report ok")
	}
	got, _ := s.State("fp")
	if got.X != x0 || got.Y != y0 {
		t.Fatalf("the fight should pin the player: moved to (%d,%d) from (%d,%d)",
			got.X, got.Y, x0, y0)
	}
	if got.townRef != nil {
		t.Fatalf("a mid-fight step onto the door entered the town: %+v", got.townRef)
	}
	if ev := lastEventFor(s, "fp"); !strings.Contains(ev, "fight holds you") {
		t.Fatalf("mid-fight door bump event wrong: %q", ev)
	}
}

// TestRuntimePlacedTownIsEnterable guards the tool-path gap: villages
// placed through the tool surface at runtime (not at boot) must be
// enterable too.
func TestTownEnterRoundtripPlacedFromTool(t *testing.T) {
	s := NewServerWorld(WorldSpec{Name: "tool town", Seed: 20260909, WW: WorldW, WH: WorldH})
	s.Join("fp", "guest")
	p := s.players["fp"]

	obj, err := s.PlaceObject(ObjectSpec{Kind: storage.ObjectVillage,
		Name: "runtime hold", Radius: 4})
	gave(t, err, "place village")
	if s.townAt(obj.X+1, obj.Y) != 0 {
		// the row's home is the only claimed tile
		t.Fatal("neighbor tiles must not register as doors")
	}
	if s.townAt(obj.X, obj.Y) != obj.ID {
		t.Fatalf("runtime village row must register: %+v", s.townRows)
	}

	// walk INTO the door: the entry covers from the anchored side
	p.X, p.Y = obj.X-1, obj.Y
	if _, ok := s.Move("fp", 1, 0); !ok {
		t.Fatal("move onto the door")
	}
	if !inTown(p) {
		t.Fatal("runtime village is not enterable (townRows gap)")
	}
	if _, ok := s.Move("fp", -1, 0); !ok {
		t.Fatal("exit move")
	}
	if inTown(p) || p.X != obj.X-1 {
		t.Fatalf("round trip: (%d,%d) ref=%+v", p.X, p.Y, p.townRef)
	}
}

func TestGatesSurviveGrowth(t *testing.T) {
	// A village row registered just beyond the served rect has no tile
	// yet (tileAt is water/off-rect). Growth to include it must re-stamp
	// its door from the registry itself — not merely preserve a tile that
	// happened to be painted before growth.
	s := NewServerWorld(WorldSpec{Name: "grow gate", Seed: testWorldSeed, WW: WorldW, WH: WorldH})
	w := s.state
	row := gateTownRow(t, 7, "farhold", WorldW+20, WorldH+8)
	s.registerTown(row)
	if got := w.tileAt(row.HomeX, row.HomeY); got != tileWater {
		t.Fatalf("fixture door should be outside the served rect pre-growth, got %q", string(got))
	}
	s.absorbInto(row.HomeX+5, row.HomeY+5, 1, 1)
	if !w.inRect(row.HomeX, row.HomeY) {
		t.Fatalf("growth did not absorb the village anchor (%d,%d)", row.HomeX, row.HomeY)
	}
	if got := w.tileAt(row.HomeX, row.HomeY); got != tileGate {
		t.Fatalf("growth did not re-paint the registered village door at (%d,%d): %q",
			row.HomeX, row.HomeY, string(got))
	}
	if tid := s.townAt(row.HomeX, row.HomeY); tid != 7 {
		t.Fatalf("grown door resolves to town %d, want 7", tid)
	}
}

// --- WP-16 town correctness regressions ---------------------------------------

func TestTownVersionDistinctCollisionSafeAndStateSensitive(t *testing.T) {
	s := NewServerWorld(WorldSpec{Name: "versions", Seed: 20260909, WW: WorldW, WH: WorldH})
	s.Join("a", "A")
	s.Join("b", "B")
	s.Join("c", "C")
	row1 := storage.WorldObject{ID: 21, Kind: storage.ObjectVillage, Name: "one", HomeX: 30, HomeY: 10, Radius: 4}
	row2 := storage.WorldObject{ID: 22, Kind: storage.ObjectVillage, Name: "two", HomeX: 20, HomeY: 10, Radius: 4}
	s.registerTown(row1)
	s.registerTown(row2)
	s.enterTown(s.players["a"], 21)
	s.enterTown(s.players["b"], 22)

	// two towns with identical dims and player counts still get distinct
	// collision-safe versions.
	v1 := s.TownView("a", 21).Version
	v2 := s.TownView("b", 22).Version
	if v1 == 0 || v2 == 0 || v1 == v2 {
		t.Fatalf("distinct towns collided on version: town1=%d town2=%d", v1, v2)
	}
	// repeated view with unchanged state must not churn the version.
	if again := s.TownView("a", 21).Version; again != v1 {
		t.Fatalf("unchanged town view churned version: %d -> %d", v1, again)
	}
	// moving a player within the town bumps that town's version, not the
	// other town's.
	if _, ok := s.Move("a", 1, 0); !ok {
		t.Fatal("move inside town failed")
	}
	v1b := s.TownView("a", 21).Version
	if v1b == v1 {
		t.Fatalf("player movement inside town did not bump version: %d", v1b)
	}
	if v2b := s.TownView("b", 22).Version; v2b != v2 {
		t.Fatalf("unrelated town version changed: %d -> %d", v2, v2b)
	}
	// co-presence roster change bumps too.
	s.enterTown(s.players["c"], 21)
	v1c := s.TownView("a", 21).Version
	if v1c == v1b {
		t.Fatalf("co-present player enter did not bump version: %d", v1c)
	}
	// leaving the town drops the player dot and bumps.
	if _, ok := s.Move("c", -1, 0); !ok {
		t.Fatal("exit move failed")
	}
	// c may have entered at a non-entry tile; force return via town ref
	// if the step did not hit the door.
	s.playersMu.Lock()
	if s.players["c"].townRef != nil {
		s.players["c"].X, s.players["c"].Y = s.players["c"].townRef.ReturnX, s.players["c"].townRef.ReturnY
		s.players["c"].townRef = nil
	}
	s.playersMu.Unlock()
	v1d := s.TownView("a", 21).Version
	if v1d == v1c {
		t.Fatalf("co-present player leave did not bump version: %d", v1d)
	}
}

func TestTownRosterCapDedupeBoundsAndTrafficFree(t *testing.T) {
	// oversized roster: 40 authored entries clamp to maxTownNPCs.
	many := make([]map[string]any, 0, 40)
	for i := 0; i < 40; i++ {
		many = append(many, map[string]any{
			"type": "villager", "name": fmt.Sprintf("Folk %02d", i),
			"x": 2 + i%8, "y": 2 + i%3,
		})
	}
	raw, err := json.Marshal(map[string]any{"npcs": many})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	tc := buildTown(storage.WorldObject{ID: 30, Kind: storage.ObjectVillage,
		Name: "capped", Radius: 4, Payload: raw})
	if len(tc.Dots) > maxTownNPCs {
		t.Fatalf("roster not capped: %d > %d", len(tc.Dots), maxTownNPCs)
	}
	if len(tc.Dots) != maxTownNPCs {
		t.Fatalf("expected full capped roster of %d, got %d", maxTownNPCs, len(tc.Dots))
	}

	// duplicates, empty names, door tiles and out-of-bounds anchors all
	// resolve safely to unique, walkable, traffic-free tiles.
	bad := json.RawMessage(`{"npcs":[
		{"type":"innkeep","name":"Dup","x":1,"y":3},
		{"type":"villager","name":"Dup","x":4,"y":2},
		{"type":"villager","name":"Doorstep","x":0,"y":3},
		{"type":"","name":"","x":999,"y":-999},
		{"type":"villager","name":"Tiny","x":3,"y":3}
	]}`)
	tc2 := buildTown(storage.WorldObject{ID: 31, Kind: storage.ObjectVillage,
		Name: "checked", Radius: 4, Payload: bad})
	seen := map[string]bool{}
	seenPos := map[[2]int]bool{}
	dups := 0
	for _, d := range tc2.Dots {
		if d.Name == "" {
			t.Fatalf("roster has empty name: %+v", tc2.Dots)
		}
		if seen[d.Name] {
			dups++
		}
		seen[d.Name] = true
		if isTownDoorTile(tc2, d.X, d.Y) {
			t.Fatalf("npc %q landed on entry/exit door tile (%d,%d)", d.Name, d.X, d.Y)
		}
		if d.X < 0 || d.Y < 0 || d.X >= tc2.TW || d.Y >= tc2.TH || !townWalkable(tc2, d.X, d.Y) {
			t.Fatalf("npc %q landed on invalid tile (%d,%d)", d.Name, d.X, d.Y)
		}
		pos := [2]int{d.X, d.Y}
		if seenPos[pos] {
			t.Fatalf("two npcs stacked at (%d,%d)", d.X, d.Y)
		}
		seenPos[pos] = true
	}
	if dups != 0 {
		t.Fatalf("duplicate npc names survived roster build")
	}
	if !seen["Dup"] || seen[""] {
		t.Fatalf("expected sanitized unique roster, got %+v", tc2.Dots)
	}
	for name := range tc2.NPCConvo {
		if !seen[name] {
			t.Fatalf("NPCConvo key %q has no roster entry", name)
		}
	}
	// duplicate authored name must not share narration namespace
	dupRow := storage.WorldObject{ID: 32, Kind: storage.ObjectVillage, Name: "dupes", Radius: 4,
		Payload: json.RawMessage(`{"npcs":[
			{"type":"villager","name":"Echo","x":3,"y":2,"convo":[{"text":"first"}]},
			{"type":"villager","name":"Echo","x":5,"y":2,"convo":[{"text":"second"}]}
		]}`)}
	tcDup := buildTown(dupRow)
	if len(tcDup.Dots) != 1 || len(tcDup.NPCConvo) != 1 {
		t.Fatalf("duplicate names must collapse to one roster entry: dots=%+v convo=%+v", tcDup.Dots, tcDup.NPCConvo)
	}
	if got := tcDup.talkLines(0); len(got) != 1 || got[0].Text != "first" {
		t.Fatalf("duplicate name convo not deterministic: %+v", got)
	}
}

func TestTownMalformedPayloadTilesAndHugeRadiusSafe(t *testing.T) {
	row := storage.WorldObject{
		ID: 33, Kind: storage.ObjectVillage, Name: "broken",
		Radius:  1 << 40,
		Tiles:   json.RawMessage(`{"not":"tiles"}`),
		Payload: json.RawMessage(`{"npcs":`),
	}
	tc := buildTown(row)
	if tc == nil {
		t.Fatal("malformed village must build a safe base state")
	}
	if tc.TW < 11 || tc.TW > 49 || tc.TH < 7 || tc.TH > 19 {
		t.Fatalf("huge radius not clamped: %dx%d", tc.TW, tc.TH)
	}
	if len(tc.Dots) != 0 {
		t.Fatalf("malformed payload should yield no roster: %+v", tc.Dots)
	}
	if !townWalkable(tc, tc.EntryX, tc.EntryY) || []rune(tc.Tiles[0])[0] != '╬' {
		t.Fatalf("safe base layout missing: %+v", tc.Tiles)
	}
	// control/invalid glyph patches never paint into the grid.
	patch := storage.WorldObject{
		ID: 34, Kind: storage.ObjectVillage, Name: "patchy", Radius: 4,
		Tiles:   json.RawMessage(`[{"x":2,"y":2,"g":"\u001b"},{"x":3,"y":2,"g":"T"},{"x":99,"y":2,"g":"X"}]`),
		Payload: json.RawMessage(`{"stay_cost":-3,"npcs":[]}`),
	}
	tc2 := buildTown(patch)
	for _, r := range tc2.Tiles {
		if strings.ContainsRune(r, '\x1b') {
			t.Fatalf("control glyph painted into town grid: %q", r)
		}
	}
	if got := []rune(tc2.Tiles[2])[3]; got != 'T' {
		t.Fatalf("valid authored patch missing: %q", string(got))
	}
	if tc2.StayCost != stayCost {
		t.Fatalf("negative stay_cost must fall back to default %d, got %d", stayCost, tc2.StayCost)
	}
}

func TestTownFreeSpotFallbackFindsRemainingValidTile(t *testing.T) {
	tc := buildTown(gateTownRow(t, 35, "spots", 51, 12))
	var free [][2]int
	for y := 0; y < tc.TH; y++ {
		for x := 0; x < tc.TW; x++ {
			if townCanHostNPC(tc, x, y) {
				free = append(free, [2]int{x, y})
			}
		}
	}
	if len(free) < 2 {
		t.Fatalf("fixture town too small for free-spot test: %d", len(free))
	}
	// Block every valid tile except one far from an off-grid anchor; the
	// spiral must fail over to the deterministic full-grid scan.
	keep := free[len(free)-1]
	for _, p := range free {
		if p != keep {
			tc.Dots = append(tc.Dots, Dot{X: p[0], Y: p[1], Kind: "npc_town", Name: "blocker", Count: 1})
		}
	}
	x, y := townFreeSpot(tc, 1<<20, -(1 << 20))
	if x != keep[0] || y != keep[1] {
		t.Fatalf("fallback free spot = (%d,%d), want %v", x, y, keep)
	}
	if !townCanHostNPC(tc, x, y) {
		t.Fatalf("free spot returned invalid tile (%d,%d)", x, y)
	}
	// Completely full grid returns a safe sentinel, never off-grid/wall.
	tc.Dots = append(tc.Dots, Dot{X: keep[0], Y: keep[1], Kind: "npc_town", Name: "blocker2", Count: 1})
	if fx, fy := townFreeSpot(tc, 3, 3); fx != -1 || fy != -1 {
		t.Fatalf("full town free spot = (%d,%d), want (-1,-1)", fx, fy)
	}
}

func TestEnterTownSpreadsPlayersAcrossFreeTiles(t *testing.T) {
	s := NewServerWorld(WorldSpec{Name: "crowd2", Seed: 20260909, WW: WorldW, WH: WorldH})
	s.Join("a", "A")
	s.Join("b", "B")
	s.Join("c", "C")
	row := storage.WorldObject{ID: 36, Kind: storage.ObjectVillage, Name: "crowdhold", HomeX: 40, HomeY: 10, Radius: 4}
	s.registerTown(row)
	s.enterTown(s.players["a"], 36)
	s.enterTown(s.players["b"], 36)
	s.enterTown(s.players["c"], 36)
	tc := s.townOrBuild(36)
	seen := map[[2]int]bool{}
	for fp, p := range s.players {
		if p.townRef == nil || p.townRef.TownID != 36 {
			t.Fatalf("%s did not enter town: %+v", fp, p.townRef)
		}
		if p.X < 0 || p.Y < 0 || p.X >= tc.TW || p.Y >= tc.TH || !townWalkable(tc, p.X, p.Y) {
			t.Fatalf("%s landed on invalid town tile (%d,%d)", fp, p.X, p.Y)
		}
		if p.X == tc.ExitX && p.Y == tc.ExitY {
			t.Fatalf("%s materialized on the exit door", fp)
		}
		pos := [2]int{p.X, p.Y}
		if seen[pos] {
			t.Fatalf("players stacked on entry tile (%d,%d)", p.X, p.Y)
		}
		seen[pos] = true
	}
}

func TestTownRefreshAndDropClearTownBoundState(t *testing.T) {
	row := storage.WorldObject{
		ID: 37, Kind: storage.ObjectVillage, Name: "cleanhold", HomeX: 50, HomeY: 15, Radius: 4,
		Payload: json.RawMessage(`{"npcs":[
			{"type":"innkeep","name":"Dunna","x":3,"y":2},
			{"type":"storekeep","name":"Vex","x":4,"y":3,"wares":["potion:dark"]},
			{"type":"villager","name":"Rosie","x":6,"y":3}
		]}`),
	}
	// refresh clears talk + store storeOf/stores while leaving the player
	// inside the (rebuilt) town.
	t.Run("refresh talk and store", func(t *testing.T) {
		s := NewServerWorld(WorldSpec{Name: "refresh1", Seed: 20260909, WW: WorldW, WH: WorldH})
		s.Join("fp", "guest")
		p := s.players["fp"]
		s.registerTown(row)
		s.enterTown(p, 37)
		tc := s.townOrBuild(37)
		var talkIdx, shopIdx = -1, -1
		for i, d := range tc.Dots {
			if d.Name == "Rosie" {
				talkIdx = i
			}
			if d.Name == "Vex" {
				shopIdx = i
			}
		}
		if talkIdx < 0 || shopIdx < 0 {
			t.Fatalf("fixture roster missing: %+v", tc.Dots)
		}
		s.openStore(p, townStoreKey(37, "Vex"), s.tshopFor(tc, shopIdx))
		s.openTalk(p, tc, talkIdx)
		if s.talks["fp"] == nil || s.storeOf["fp"] == "" || s.stores[townStoreKey(37, "Vex")] == nil {
			t.Fatal("fixture overlays not open")
		}
		fresh := row
		fresh.Payload = json.RawMessage(`{"npcs":[{"type":"villager","name":"Rosie","x":6,"y":3}]}`)
		s.registerTown(fresh)
		if len(s.talks) != 0 || len(s.stayOffers) != 0 || len(s.stays) != 0 {
			t.Fatalf("refresh left town overlays: talks=%v offers=%v stays=%v", s.talks, s.stayOffers, s.stays)
		}
		if len(s.storeOf) != 0 {
			t.Fatalf("refresh left storeOf refs: %v", s.storeOf)
		}
		for k := range s.stores {
			if strings.HasPrefix(k, "town:37:") {
				t.Fatalf("refresh left town store %q", k)
			}
		}
		if p.townRef == nil || p.townRef.TownID != 37 {
			t.Fatalf("direct refresh should keep the player inside: %+v", p.townRef)
		}
	})

	// refresh clears a standing offer and an active paid stay.
	t.Run("refresh offer and stay", func(t *testing.T) {
		s := NewServerWorld(WorldSpec{Name: "refresh2", Seed: 20260909, WW: WorldW, WH: WorldH})
		s.Join("fp", "guest")
		p := s.players["fp"]
		s.registerTown(row)
		s.enterTown(p, 37)
		tc := s.townOrBuild(37)
		innIdx := -1
		for i, d := range tc.Dots {
			if d.Name == "Dunna" {
				innIdx = i
			}
		}
		s.offerStay(p, tc, innIdx)
		if s.stayOffers["fp"] == nil {
			t.Fatal("offer did not open")
		}
		s.registerTown(row)
		if s.stayOffers["fp"] != nil {
			t.Fatal("refresh did not clear standing offer")
		}
		tc = s.townOrBuild(37)
		s.offerStay(p, tc, innIdx)
		p.Coins = 20
		s.acceptStay(p, s.stayOffers["fp"])
		if s.stays["fp"] == nil {
			t.Fatal("stay did not start")
		}
		s.registerTown(row)
		if s.stays["fp"] != nil {
			t.Fatal("refresh did not clear active stay")
		}
		if s.stayOffers["fp"] != nil {
			t.Fatal("refresh did not clear offers")
		}
	})

	// dropTownStores clears keys, storeOf refs and overlays by town id.
	t.Run("dropTownStores", func(t *testing.T) {
		s := NewServerWorld(WorldSpec{Name: "refresh3", Seed: 20260909, WW: WorldW, WH: WorldH})
		s.Join("fp", "guest")
		s.playersMu.Lock()
		s.stores = map[string]*Store{
			townStoreKey(37, "Vex"): {Keeper: "Vex"},
			"wander:other":          {Keeper: "other"},
		}
		s.storeOf = map[string]string{"fp": townStoreKey(37, "Vex"), "other": "wander:other"}
		s.talks = map[string]*Talk{"fp": {Name: "Rosie", townID: 37}, "other": {Name: "keep", townID: 38}}
		s.stays = map[string]*Stay{"fp": {TownName: "cleanhold", townID: 37}}
		s.stayOffers = map[string]*Stay{"fp": {Offer: true, townID: 37}}
		s.playersMu.Unlock()
		s.dropTownStores(37)
		if len(s.talks) != 1 || s.talks["other"] == nil {
			t.Fatalf("dropTownStores touched unrelated talk: %v", s.talks)
		}
		if len(s.stays) != 0 || len(s.stayOffers) != 0 {
			t.Fatalf("dropTownStores left town stays/offers: %v / %v", s.stays, s.stayOffers)
		}
		if _, ok := s.storeOf["fp"]; ok {
			t.Fatalf("dropTownStores left town storeOf: %v", s.storeOf)
		}
		if _, ok := s.storeOf["other"]; !ok {
			t.Fatalf("dropTownStores touched unrelated storeOf: %v", s.storeOf)
		}
		if _, ok := s.stores["wander:other"]; !ok {
			t.Fatalf("dropTownStores touched unrelated store: %v", s.stores)
		}
		if len(s.stores) != 1 {
			t.Fatalf("dropTownStores left town store keys: %v", s.stores)
		}
	})
}

func TestTownDoorwayExitAndVanishClearOverlays(t *testing.T) {
	s := NewServerWorld(WorldSpec{Name: "exitclean", Seed: 20260909, WW: WorldW, WH: WorldH})
	s.Join("fp", "guest")
	p := s.players["fp"]
	row := storage.WorldObject{
		ID: 38, Kind: storage.ObjectVillage, Name: "exitville", HomeX: 45, HomeY: 12, Radius: 4,
		Payload: json.RawMessage(`{"npcs":[{"type":"villager","name":"Rosie","x":4,"y":2}]}`),
	}
	s.registerTown(row)
	s.enterTown(p, 38)
	s.talks = map[string]*Talk{"fp": {Name: "Rosie", townID: 38}}
	s.stayOffers = map[string]*Stay{"fp": {Offer: true, TownName: "exitville", townID: 38}}
	s.storeOf = map[string]string{"fp": townStoreKey(38, "Vex")}
	if _, ok := s.Move("fp", -1, 0); !ok {
		t.Fatal("exit move failed")
	}
	// entry is at (1,mid); stepping west lands on the exit doorway.
	if p.townRef != nil {
		t.Fatalf("doorway exit left townRef: %+v", p.townRef)
	}
	if s.talks["fp"] != nil || s.stayOffers["fp"] != nil || s.storeOf["fp"] != "" {
		t.Fatalf("doorway exit left overlays: talk=%v offer=%v storeOf=%q",
			s.talks["fp"], s.stayOffers["fp"], s.storeOf["fp"])
	}

	// vanished-town lazy path clears every town-bound overlay incl. stays.
	s.enterTown(p, 38)
	s.talks = map[string]*Talk{"fp": {Name: "Rosie", townID: 38}}
	s.stayOffers = map[string]*Stay{"fp": {Offer: true, TownName: "exitville", townID: 38}}
	s.stays = map[string]*Stay{"fp": {TownName: "exitville", townID: 38, Lines: []string{"rest"}}}
	s.storeOf = map[string]string{"fp": townStoreKey(38, "Vex")}
	s.playersMu.Lock()
	delete(s.townRows, 38)
	delete(s.towns, 38)
	s.inTownInteract(p, 1, 0)
	s.playersMu.Unlock()
	if p.townRef != nil {
		t.Fatalf("vanished town left townRef: %+v", p.townRef)
	}
	if s.talks["fp"] != nil || s.stayOffers["fp"] != nil || s.stays["fp"] != nil || s.storeOf["fp"] != "" {
		t.Fatalf("vanished-town recovery left overlays: talk=%v offer=%v stay=%v storeOf=%q",
			s.talks["fp"], s.stayOffers["fp"], s.stays["fp"], s.storeOf["fp"])
	}
}

func TestTownAtDeterministicOnAnchorCollision(t *testing.T) {
	s := NewServerWorld(WorldSpec{Name: "collide", Seed: 20260909, WW: WorldW, WH: WorldH})
	for _, id := range []int64{8, 3, 5} {
		s.registerTown(storage.WorldObject{
			ID: id, Kind: storage.ObjectVillage, Name: fmt.Sprintf("town%d", id),
			HomeX: 50, HomeY: 20, Radius: 4,
		})
	}
	// non-village rows registered in the map must never claim a door
	s.registerTown(storage.WorldObject{ID: 1, Kind: storage.ObjectMerchant, Name: "not a town", HomeX: 50, HomeY: 20})
	for i := 0; i < 100; i++ {
		if got := s.townAt(50, 20); got != 3 {
			t.Fatalf("colliding townAt nondeterministic: got %d want lowest village id 3", got)
		}
	}
}

func TestTownRefreshAssignsFreshVersion(t *testing.T) {
	s := NewServerWorld(WorldSpec{Name: "verrefresh", Seed: 20260909, WW: WorldW, WH: WorldH})
	s.Join("fp", "guest")
	row := storage.WorldObject{ID: 39, Kind: storage.ObjectVillage, Name: "verhold", HomeX: 50, HomeY: 20, Radius: 4}
	s.registerTown(row)
	v1 := s.TownView("fp", 39).Version
	row.Payload = json.RawMessage(`{"npcs":[{"type":"villager","name":"Newcomer","x":4,"y":2}]}`)
	s.registerTown(row)
	v2 := s.TownView("fp", 39).Version
	if v1 == 0 || v2 == 0 || v1 == v2 {
		t.Fatalf("town refresh did not assign a fresh version: %d -> %d", v1, v2)
	}
}
