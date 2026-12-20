package game

import (
	"encoding/json"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

// newFlatFrontierServer creates a deterministic flat test world with the
// boot-rect chunks seeded at settleCap (the state seedSettled establishes
// at server construction, re-established after DebugFlattenWorld clears
// the transient ledger).
func newFlatFrontierServer(t *testing.T, seed int64) *Server {
	t.Helper()
	s := NewServerWorld(WorldSpec{Name: "frontier", Seed: seed, WW: WorldW, WH: WorldH})
	s.DebugFlattenWorld()
	s.playersMu.Lock()
	w := s.state
	for y := w.wy0; y < w.wy0+w.wh; y++ {
		for x := w.wx0; x < w.wx0+w.ww; x++ {
			cx, cy := chunkOf(x, y)
			w.settled[chunkKey{cx, cy}] = settleCap
		}
	}
	s.playersMu.Unlock()
	return s
}

func growFrontierEast(s *Server) {
	s.playersMu.Lock()
	w := s.state
	s.absorbInto(w.wx0+w.ww+chunkSize-1, w.wy0+w.wh-1, 0, 0)
	s.playersMu.Unlock()
}

func TestFrontierLateChunkCapAndTerrain(t *testing.T) {
	s := newFlatFrontierServer(t, 20260909)
	s.Join("fp", "guest")
	growFrontierEast(s) // absorb chunk (2,0): non-boot frontier country

	s.playersMu.Lock()
	w := s.state
	if _, had := w.settled[chunkKey{2, 0}]; had {
		s.playersMu.Unlock()
		t.Fatal("unvisited late chunk should not be in the ledger yet")
	}
	card := s.Terrain()
	s.playersMu.Unlock()
	if card.Cap != settleCap || card.Settled != 2 || card.Frontier != 1 {
		t.Fatalf("terrain before spawn: %+v (want settled=2 frontier=1 cap=%d)", card, settleCap)
	}

	// Three landed groups fill late/absorbed chunk (2,0) to the cap; the
	// fourth must be rejected rather than exceeding the cap.
	var ids []int
	for i, tile := range [][2]int{{65, 2}, {66, 2}, {67, 2}} {
		e, err := s.SpawnEnemyGroup(SpawnEnemyGroupSpec{
			Name: "border ghouls", Count: 1, Level: 1,
			X: intPtr(tile[0]), Y: intPtr(tile[1]),
		})
		if err != nil {
			t.Fatalf("late-chunk spawn %d: %v", i, err)
		}
		ids = append(ids, e.ID)
		s.playersMu.Lock()
		n := w.settled[chunkKey{2, 0}]
		s.playersMu.Unlock()
		if n != i+1 {
			t.Fatalf("ledger after spawn %d = %d, want %d", i, n, i+1)
		}
	}
	if _, err := s.SpawnEnemyGroup(SpawnEnemyGroupSpec{
		Name: "overflow band", Count: 1, Level: 1,
		X: intPtr(68), Y: intPtr(2),
	}); err == nil {
		t.Fatal("spawn into a capped late/absorbed chunk must be rejected")
	} else if !strings.Contains(err.Error(), "cap") {
		t.Fatalf("cap rejection should be actionable, got %v", err)
	}
	if got := len(s.Enemies()); got != settleCap {
		t.Fatalf("cap exceeded: %d live groups, want %d", got, settleCap)
	}
	s.playersMu.Lock()
	if n := w.settled[chunkKey{2, 0}]; n != settleCap {
		s.playersMu.Unlock()
		t.Fatalf("ledger exceeded cap: %d", n)
	}
	card = s.Terrain()
	s.playersMu.Unlock()
	if card.Settled != 3 || card.Frontier != 0 {
		t.Fatalf("terrain after filling frontier chunk: %+v", card)
	}

	// Despawn releases frontier capacity (no drift): count drops and the
	// chunk accepts another spawn back up to the cap.
	if !s.DespawnEnemy(ids[0]) {
		t.Fatal("despawn failed")
	}
	s.playersMu.Lock()
	n := w.settled[chunkKey{2, 0}]
	s.playersMu.Unlock()
	if n != settleCap-1 {
		t.Fatalf("despawn did not release ledger capacity: %d", n)
	}
	if _, err := s.SpawnEnemyGroup(SpawnEnemyGroupSpec{
		Name: "refill band", Count: 1, Level: 1,
		X: intPtr(68), Y: intPtr(2),
	}); err != nil {
		t.Fatalf("spawn after despawn refill: %v", err)
	}

	// Seeded boot chunks stay admin-authorable and the ledger remains
	// clamped at the cap (never exceeds it).
	if _, err := s.SpawnEnemyGroup(SpawnEnemyGroupSpec{
		Name: "boot hall", Count: 1, Level: 1,
		X: intPtr(5), Y: intPtr(5),
	}); err != nil {
		t.Fatalf("admin/tool spawn in boot chunk should remain open: %v", err)
	}
	s.playersMu.Lock()
	if n := w.settled[chunkKey{0, 0}]; n != settleCap {
		s.playersMu.Unlock()
		t.Fatalf("boot-chunk ledger exceeded/clamped wrong: %d", n)
	}
	s.playersMu.Unlock()
}

func TestFrontierSpotsExcludeOccupiedPlayersNPCEnemyGate(t *testing.T) {
	s := newFlatFrontierServer(t, 20260909)
	growFrontierEast(s)
	// Two live overworld players; "a" is in the boot chunk (used for the
	// deterministic Terrain card), "b" is in the frontier chunk.
	pb := s.Join("b", "Bee")
	pb.X, pb.Y = 66, 3
	s.DebugSetPlayer("b", pb)
	pa := s.Join("a", "Ay")
	pa.X, pa.Y = 20, 6
	s.DebugSetPlayer("a", pa)

	s.playersMu.Lock()
	w := s.state
	w.npcDot = Dot{X: 68, Y: 3, Kind: "npc", Name: merchantName}
	if _, ok := w.spawnEnemyAt("blocker", 1, 1, 69, 3); !ok {
		s.playersMu.Unlock()
		t.Fatal("setup enemy failed")
	}
	w.setTileAbsolute(70, 3, tileGate)
	spots := s.frontierSpots(2000)
	neg := s.frontierSpots(-1)
	zero := s.frontierSpots(0)
	s.playersMu.Unlock()
	if neg != nil || zero != nil {
		t.Fatalf("non-positive limit must return nil without panic: neg=%v zero=%v", neg, zero)
	}
	if len(spots) == 0 {
		t.Fatal("expected frontier spots in chunk (2,0)")
	}
	blocked := map[[2]int]bool{
		{20, 6}: true, {66, 3}: true, {68, 3}: true, {69, 3}: true, {70, 3}: true,
	}
	for _, sp := range spots {
		if blocked[sp] {
			t.Fatalf("frontier spot returned occupied/player/gate tile: %v", sp)
		}
		cx, _ := chunkOf(sp[0], sp[1])
		if cx < 2 {
			t.Fatalf("frontier spot returned inside seeded boot chunk: %v", sp)
		}
	}
	s.playersMu.Lock()
	sorted := true
	last := -1
	for _, sp := range spots {
		d := s.livePlayerDistanceLocked(sp)
		if d < last {
			sorted = false
			break
		}
		last = d
	}
	s.playersMu.Unlock()
	if !sorted {
		t.Fatal("frontier spots are not ranked by nearest live player distance")
	}

	// GMFrontierSpot itself must never hand back an occupied tile.
	x, y, ok := s.GMFrontierSpot()
	if !ok {
		t.Fatal("GMFrontierSpot failed")
	}
	if blocked[[2]int{x, y}] {
		t.Fatalf("GMFrontierSpot returned blocked tile %d,%d", x, y)
	}
	// Put a player on the chosen tile and confirm the spot moves.
	pc := s.Join("c", "Cee")
	pc.X, pc.Y = x, y
	s.DebugSetPlayer("c", pc)
	nx, ny, ok := s.GMFrontierSpot()
	if !ok {
		t.Fatal("GMFrontierSpot failed after player moved onto first tile")
	}
	if nx == x && ny == y {
		t.Fatalf("GMFrontierSpot returned a tile occupied by a player: %d,%d", nx, ny)
	}

	// Terrain's player reference is deterministic (smallest live
	// overworld fingerprint), independent of Go map iteration order.
	for i := 0; i < 50; i++ {
		s.playersMu.Lock()
		card := s.Terrain()
		s.playersMu.Unlock()
		if card.Chunk != [2]int{0, 0} {
			t.Fatalf("Terrain picked non-deterministic player chunk: %+v", card.Chunk)
		}
	}
}

func TestGMSpawnEnemiesDefersPastCapAndIsDeterministic(t *testing.T) {
	s1 := newFlatFrontierServer(t, 20260909)
	s2 := newFlatFrontierServer(t, 20260909)
	for i := 0; i < settleCap+1; i++ {
		if err := s1.GMSpawnEnemies(1, 1); err != nil {
			t.Fatalf("server1 GM spawn %d: %v", i, err)
		}
		if err := s2.GMSpawnEnemies(1, 1); err != nil {
			t.Fatalf("server2 GM spawn %d: %v", i, err)
		}
	}
	rows1, rows2 := s1.Enemies(), s2.Enemies()
	sort.Slice(rows1, func(i, j int) bool { return rows1[i].ID < rows1[j].ID })
	sort.Slice(rows2, func(i, j int) bool { return rows2[i].ID < rows2[j].ID })
	if len(rows1) != settleCap+1 || len(rows2) != len(rows1) {
		t.Fatalf("unexpected enemy counts: %d / %d", len(rows1), len(rows2))
	}
	for i := range rows1 {
		if rows1[i].Name != rows2[i].Name || rows1[i].X != rows2[i].X || rows1[i].Y != rows2[i].Y {
			t.Fatalf("GM spawn not deterministic at %d: %+v vs %+v", i, rows1[i], rows2[i])
		}
	}
	// No frontier chunk may exceed the cap, and the fourth spawn must be
	// deferred into the next grown chunk (cx >= 3).
	s1.playersMu.Lock()
	perChunk := map[chunkKey]int{}
	maxCx := 0
	for _, e := range s1.state.enemies {
		cx, cy := chunkOf(e.X, e.Y)
		perChunk[chunkKey{cx, cy}]++
		if cx > maxCx {
			maxCx = cx
		}
	}
	for k, n := range perChunk {
		if n > settleCap {
			t.Fatalf("chunk %v exceeded cap: %d", k, n)
		}
	}
	s1.playersMu.Unlock()
	if maxCx < 3 {
		t.Fatalf("GM spawn did not defer to the next frontier chunk (max cx=%d)", maxCx)
	}
}

func TestSpawnEnemyGroupOccupancyGatesAndNegativeAnchor(t *testing.T) {
	s := newTestServer(t)
	s.DebugFlattenWorld()
	// Negative/just-outside anchors now absorb (bounded) before the
	// walkability check, so negative coordinates work on the plane.
	e, err := s.SpawnEnemyGroup(SpawnEnemyGroupSpec{
		Name: "far border band", Count: 1, Level: 1,
		X: intPtr(-5), Y: intPtr(-5),
	})
	if err != nil {
		t.Fatalf("negative anchored spawn: %v", err)
	}
	if e.X != -5 || e.Y != -5 {
		t.Fatalf("negative anchored spawn misplaced: %d,%d", e.X, e.Y)
	}
	s.playersMu.Lock()
	if !s.state.inRect(-5, -5) || !s.state.walkableAt(-5, -5) {
		s.playersMu.Unlock()
		t.Fatal("negative anchor was not absorbed into the served rect")
	}
	s.playersMu.Unlock()
	if _, err := s.SpawnEnemyGroup(SpawnEnemyGroupSpec{
		Name: "stacked band", Count: 1, Level: 1,
		X: intPtr(-5), Y: intPtr(-5),
	}); err == nil {
		t.Fatal("spawn on existing enemy must be rejected")
	} else if !strings.Contains(err.Error(), "occupied") {
		t.Fatalf("occupied rejection should be actionable, got %v", err)
	}

	// Player tile.
	p := s.Join("fp", "guest")
	p.X, p.Y = 6, 6
	s.DebugSetPlayer("fp", p)
	if _, err := s.SpawnEnemyGroup(SpawnEnemyGroupSpec{
		Name: "on player", Count: 1, Level: 1,
		X: intPtr(6), Y: intPtr(6),
	}); err == nil {
		t.Fatal("spawn on a player tile must be rejected")
	}

	// Merchant/NPC dot tile.
	s.playersMu.Lock()
	s.state.npcDot = Dot{X: 7, Y: 7, Kind: "npc", Name: merchantName}
	s.playersMu.Unlock()
	if _, err := s.SpawnEnemyGroup(SpawnEnemyGroupSpec{
		Name: "on merchant", Count: 1, Level: 1,
		X: intPtr(7), Y: intPtr(7),
	}); err == nil {
		t.Fatal("spawn on the merchant/NPC dot must be rejected")
	}

	// Bare gate glyph and village-claimed door tile.
	s.playersMu.Lock()
	s.state.setTileAbsolute(8, 8, tileGate)
	s.playersMu.Unlock()
	if _, err := s.SpawnEnemyGroup(SpawnEnemyGroupSpec{
		Name: "on gate", Count: 1, Level: 1,
		X: intPtr(8), Y: intPtr(8),
	}); err == nil {
		t.Fatal("spawn on a gate tile must be rejected")
	}
	if _, err := s.PlaceObject(ObjectSpec{
		Kind: "village", Name: "doorhold", Radius: 4,
		X: intPtr(9), Y: intPtr(9),
		Data: json.RawMessage(`{"npcs":[]}`),
	}); err != nil {
		t.Fatalf("setup village: %v", err)
	}
	if _, err := s.SpawnEnemyGroup(SpawnEnemyGroupSpec{
		Name: "on door", Count: 1, Level: 1,
		X: intPtr(9), Y: intPtr(9),
	}); err == nil {
		t.Fatal("spawn on a town door must be rejected")
	}
}

func TestGMRaiseVillageCollisionSuffixAndCap(t *testing.T) {
	s := newFlatFrontierServer(t, 20260909)
	for _, name := range []string{"Twin", "Twin II", "Twin"} {
		if err := s.GMRaiseVillage(name); err != nil {
			t.Fatalf("raise %q: %v", name, err)
		}
	}
	towns := s.Towns()
	got := map[string]bool{}
	for _, tc := range towns {
		if got[strings.ToLower(tc.Name)] {
			t.Fatalf("duplicate village name: %+v", towns)
		}
		got[strings.ToLower(tc.Name)] = true
	}
	// Single suffix would collide with the existing "Twin II"; the loop
	// must skip to III.
	if !got["twin"] || !got["twin ii"] || !got["twin iii"] {
		t.Fatalf("collision suffix loop failed: %+v", towns)
	}

	long := strings.Repeat("v", displayNameMaxRunes)
	if err := s.GMRaiseVillage(long); err != nil {
		t.Fatalf("raise max-length village: %v", err)
	}
	if err := s.GMRaiseVillage(long); err != nil {
		t.Fatalf("raise colliding max-length village: %v", err)
	}
	seen := map[string]bool{}
	for _, tc := range s.Towns() {
		if utf8.RuneCountInString(tc.Name) > displayNameMaxRunes {
			t.Fatalf("raised village exceeded rune cap: %q (%d)", tc.Name, utf8.RuneCountInString(tc.Name))
		}
		if seen[strings.ToLower(tc.Name)] {
			t.Fatalf("duplicate raised village name %q", tc.Name)
		}
		seen[strings.ToLower(tc.Name)] = true
	}
}

func TestGMNamesPayloadDeterministicAndSafe(t *testing.T) {
	if got := pickName(nil); got != "Sable" {
		t.Fatalf("empty pool fallback = %q, want Sable", got)
	}
	// Pools are fresh slices, never mutable package state; typo fixed.
	p := gmBandNamePool()
	p[0] = "mutated"
	if gmBandNamePool()[0] == "mutated" {
		t.Fatal("gmBandNamePool returned shared mutable storage")
	}
	foundFixed, foundTypo := false, false
	for _, n := range gmBandNamePool() {
		if n == "farmer's-avid" {
			foundFixed = true
		}
		if n == "farmer's-avId" {
			foundTypo = true
		}
	}
	if !foundFixed || foundTypo {
		t.Fatalf("band pool typo state: fixed=%v typo=%v", foundFixed, foundTypo)
	}

	a, err := buildDefaultVillagePayload(424242)
	if err != nil {
		t.Fatalf("build payload: %v", err)
	}
	b, _ := buildDefaultVillagePayload(424242)
	if string(a) != string(b) {
		t.Fatalf("payload not deterministic: %s vs %s", a, b)
	}
	if !json.Valid(a) || !json.Valid(defaultVillagePayload()) {
		t.Fatalf("payload is not valid JSON: %s", a)
	}
	if err := validateVillageData("gmroute", a); err != nil {
		t.Fatalf("default GM village payload rejected by WP-14 validation: %v", err)
	}
	var decoded gmVillagePayload
	if err := json.Unmarshal(a, &decoded); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	if len(decoded.NPCs) != 3 {
		t.Fatalf("default roster size: %+v", decoded.NPCs)
	}
	roles := map[string]bool{}
	reg := newItemRegistry()
	for _, npc := range decoded.NPCs {
		roles[npc.Type] = true
		if _, err := sanitizeDisplayName(npc.Name, displayNameMaxRunes); err != nil {
			t.Fatalf("default NPC name invalid: %q: %v", npc.Name, err)
		}
		for _, ware := range npc.Wares {
			if !reg.knownItem(ware) {
				t.Fatalf("default ware %q does not resolve in the WP-14 registry", ware)
			}
		}
	}
	for _, role := range []string{"innkeep", "storekeep", "villager"} {
		if !roles[role] {
			t.Fatalf("default roster missing %q: %+v", role, decoded.NPCs)
		}
	}

	// JSON encoder handles quotes/backslashes/control chars safely (the
	// old fmt %q construction did not go through encoding/json).
	tricky := "quote\" back\\slash\nline\ttab"
	raw, err := marshalVillagePayload(gmVillagePayload{NPCs: []gmVillageNPC{
		{Type: "villager", Name: tricky, X: 2, Y: 3},
	}})
	if err != nil {
		t.Fatalf("marshal tricky payload: %v", err)
	}
	if !json.Valid(raw) {
		t.Fatalf("tricky payload invalid JSON: %s", raw)
	}
	if strings.Contains(string(raw), "\n") || strings.Contains(string(raw), "\t") {
		t.Fatalf("tricky payload contains raw control characters: %s", raw)
	}
	var round gmVillagePayload
	if err := json.Unmarshal(raw, &round); err != nil {
		t.Fatalf("roundtrip tricky payload: %v", err)
	}
	if len(round.NPCs) != 1 || round.NPCs[0].Name != tricky {
		t.Fatalf("tricky payload roundtrip: %+v", round)
	}
}

func TestGMVillageRosterDeterministicBySeed(t *testing.T) {
	rosterNames := func(s *Server, vendor string) []string {
		t.Helper()
		for _, tc := range s.Towns() {
			if tc.Name == vendor {
				ts := s.DebugTown(tc.ID)
				if ts == nil {
					t.Fatalf("DebugTown(%d) nil", tc.ID)
				}
				var out []string
				for _, d := range ts.Dots {
					out = append(out, d.Role+":"+d.Name+":"+strings.Join(d.Wares, ","))
				}
				return out
			}
		}
		t.Fatalf("town %q not raised", vendor)
		return nil
	}
	s1 := newFlatFrontierServer(t, 20260909)
	s2 := newFlatFrontierServer(t, 20260909)
	if err := s1.GMRaiseVillage("Riverwatch"); err != nil {
		t.Fatalf("s1 raise: %v", err)
	}
	if err := s2.GMRaiseVillage("Riverwatch"); err != nil {
		t.Fatalf("s2 raise: %v", err)
	}
	r1, r2 := rosterNames(s1, "Riverwatch"), rosterNames(s2, "Riverwatch")
	if !reflect.DeepEqual(r1, r2) {
		t.Fatalf("default village roster not deterministic: %v vs %v", r1, r2)
	}
}

func TestDebugFlattenResetsAndDebugHooksReturnCopies(t *testing.T) {
	s := NewServerWorld(WorldSpec{ID: 5, Name: "debug", Seed: 20260909, WW: WorldW, WH: WorldH})
	s.DebugFlattenWorld()
	s.Join("fp", "guest")

	// Raise a village, enter it to warm s.towns and set a townRef.
	obj, err := s.PlaceObject(ObjectSpec{
		Kind: "village", Name: "debughold", Radius: 4,
		X: intPtr(12), Y: intPtr(6), Data: json.RawMessage(`{"npcs":[]}`),
	})
	if err != nil {
		t.Fatalf("place village: %v", err)
	}
	p, _ := s.State("fp")
	p.X, p.Y = 11, 6
	s.DebugSetPlayer("fp", p)
	if _, ok := s.Move("fp", 1, 0); !ok {
		t.Fatal("move into village failed")
	}
	if s.DebugTownRef("fp") == nil {
		t.Fatal("player should be nested after entering village")
	}

	// Populate fights/overlays/stores/events/warm town state.
	s.playersMu.Lock()
	w := s.state
	w.fights["fp"] = &Fight{EnemyID: 1, Name: "ghost"}
	s.talks["fp"] = &Talk{Name: "ghost"}
	s.stays["fp"] = &Stay{}
	s.stayOffers["fp"] = &Stay{Offer: true}
	s.stores["counter"] = &Store{Keeper: "keeper"}
	s.storeOf["fp"] = "counter"
	w.lastEvents["fp"] = []string{"old event"}
	w.gmEvents = []GMEvent{{Kind: "login", Text: "old"}}
	_ = s.townOrBuild(obj.ID)
	objectsBefore := len(s.objects)
	rowsBefore := len(s.townRows)
	versionBefore := w.version
	s.playersMu.Unlock()

	flatten(s)

	s.playersMu.Lock()
	w = s.state
	if !w.flat || w.wx0 != 0 || w.wy0 != 0 || w.ww != WorldW || w.wh != WorldH {
		s.playersMu.Unlock()
		t.Fatalf("flatten world shape wrong: %+v", w)
	}
	if w.spawnX != WorldW/2 || w.spawnY != WorldH/2 {
		s.playersMu.Unlock()
		t.Fatalf("flatten spawn wrong: %d,%d", w.spawnX, w.spawnY)
	}
	if len(w.enemies) != 0 || len(w.fights) != 0 || len(w.settled) != 0 {
		s.playersMu.Unlock()
		t.Fatalf("flatten left live state: enemies=%d fights=%d settled=%d",
			len(w.enemies), len(w.fights), len(w.settled))
	}
	if len(w.lastEvents) != 0 || len(w.gmEvents) != 0 {
		s.playersMu.Unlock()
		t.Fatalf("flatten left events: last=%v ring=%v", w.lastEvents, w.gmEvents)
	}
	if w.version <= versionBefore {
		s.playersMu.Unlock()
		t.Fatalf("flatten must bump version: %d <= %d", w.version, versionBefore)
	}
	if len(s.talks) != 0 || len(s.stays) != 0 || len(s.stayOffers) != 0 ||
		len(s.stores) != 0 || len(s.storeOf) != 0 || len(s.towns) != 0 {
		s.playersMu.Unlock()
		t.Fatalf("flatten left overlays: talks=%d stays=%d offers=%d stores=%d storeOf=%d towns=%d",
			len(s.talks), len(s.stays), len(s.stayOffers), len(s.stores), len(s.storeOf), len(s.towns))
	}
	pl := s.players["fp"]
	if pl == nil || pl.townRef != nil || pl.X != w.spawnX || pl.Y != w.spawnY {
		s.playersMu.Unlock()
		t.Fatalf("flatten did not reset player nesting/position: %+v", pl)
	}
	// Authored rows/loaded replay semantics are preserved.
	if len(s.objects) != objectsBefore || len(s.townRows) != rowsBefore || s.loaded == nil {
		s.playersMu.Unlock()
		t.Fatalf("flatten dropped authored rows: objects=%d/%d rows=%d/%d loaded=%v",
			len(s.objects), objectsBefore, len(s.townRows), rowsBefore, s.loaded)
	}
	s.playersMu.Unlock()

	// DebugSetPlayer deep-copies Inventory/quests/townRef, sets fp, and
	// initializes lastSeen/Inventory for bare inputs.
	src := Player{
		Name: "clonee", Inventory: map[string]int{"dark potions": 1},
		quests:  []Quest{{Title: "lamps", Have: 1, Need: 2}},
		townRef: &townRef{TownID: 7, ReturnX: 3, ReturnY: 4},
	}
	s.DebugSetPlayer("clone", src)
	src.Inventory["dark potions"] = 99
	src.quests[0].Title = "mutated"
	src.townRef.TownID = 99
	got, ok := s.State("clone")
	if !ok {
		t.Fatal("DebugSetPlayer did not create player")
	}
	if got.Fingerprint != "clone" || got.Inventory["dark potions"] != 1 ||
		len(got.quests) != 1 || got.quests[0].Title != "lamps" ||
		got.townRef == nil || got.townRef.TownID != 7 {
		t.Fatalf("DebugSetPlayer aliased caller state or missed fields: %+v", got)
	}
	s.DebugSetPlayer("bare", Player{})
	s.playersMu.Lock()
	bare := s.players["bare"]
	if bare == nil || bare.Fingerprint != "bare" || bare.Inventory == nil || bare.lastSeen.IsZero() {
		s.playersMu.Unlock()
		t.Fatalf("DebugSetPlayer did not initialize bare player: %+v", bare)
	}
	s.playersMu.Unlock()

	// DebugTownRef returns a copy, never the live pointer.
	s.playersMu.Lock()
	s.players["fp"].townRef = &townRef{TownID: 42, ReturnX: 1, ReturnY: 2}
	s.playersMu.Unlock()
	tr := s.DebugTownRef("fp")
	if tr == nil || tr.TownID != 42 {
		t.Fatalf("DebugTownRef missing: %+v", tr)
	}
	tr.TownID = 999
	if again := s.DebugTownRef("fp"); again == nil || again.TownID != 42 {
		t.Fatalf("DebugTownRef returned live pointer: %+v", again)
	}

	// DebugTown cold read builds without mutating s.towns; returned
	// copies never alias live tiles/dots/convo state.
	s.playersMu.Lock()
	coldBefore := len(s.towns)
	s.playersMu.Unlock()
	cold := s.DebugTown(obj.ID)
	if cold == nil {
		t.Fatal("DebugTown cold build returned nil")
	}
	s.playersMu.Lock()
	if len(s.towns) != coldBefore {
		s.playersMu.Unlock()
		t.Fatalf("DebugTown mutated warm town cache: %d -> %d", coldBefore, len(s.towns))
	}
	_ = s.townOrBuild(obj.ID) // warm it explicitly for the copy check
	liveTiles := append([]string(nil), s.towns[obj.ID].Tiles...)
	s.playersMu.Unlock()
	cold.Name = "mutated"
	cold.Tiles[0] = "XXXX"
	again := s.DebugTown(obj.ID)
	if again == nil || again.Name != "debughold" {
		t.Fatalf("DebugTown returned live/aliased town state: %+v", again)
	}
	s.playersMu.Lock()
	if liveTiles[0] != s.towns[obj.ID].Tiles[0] {
		s.playersMu.Unlock()
		t.Fatalf("DebugTown copy aliased live tiles: %q vs %q", liveTiles[0], s.towns[obj.ID].Tiles[0])
	}
	s.playersMu.Unlock()
	if ts := s.TrackSpawn(obj.ID); ts == nil || ts.Name != "debughold" {
		t.Fatalf("TrackSpawn copy wrong: %+v", ts)
	} else {
		ts.Name = "mutated"
		if ts2 := s.TrackSpawn(obj.ID); ts2 == nil || ts2.Name != "debughold" {
			t.Fatalf("TrackSpawn returned live pointer: %+v", ts2)
		}
	}
}

func TestDebugHooksConcurrentRaceSafe(t *testing.T) {
	s := NewServerWorld(WorldSpec{ID: 8, Name: "race-debug", Seed: 20260909, WW: WorldW, WH: WorldH})
	s.DebugFlattenWorld()
	s.Join("fp", "guest")
	obj, err := s.PlaceObject(ObjectSpec{
		Kind: "village", Name: "racehold", Radius: 4,
		X: intPtr(10), Y: intPtr(5), Data: json.RawMessage(`{"npcs":[]}`),
	})
	if err != nil {
		t.Fatalf("place village: %v", err)
	}
	start := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		var wg sync.WaitGroup
		for i := 0; i < 20; i++ {
			wg.Add(4)
			go func() {
				defer wg.Done()
				<-start
				_ = s.DebugTownRef("fp")
				_ = s.DebugTown(obj.ID)
			}()
			go func() {
				defer wg.Done()
				<-start
				p, _ := s.State("fp")
				p.X, p.Y = 20, 6
				s.DebugSetPlayer("fp", p)
			}()
			go func() {
				defer wg.Done()
				<-start
				_, _ = s.Move("fp", 1, 0)
				_ = s.Command("fp", "noop", 0)
			}()
			go func() {
				defer wg.Done()
				<-start
				s.DebugFlattenWorld()
			}()
		}
		wg.Wait()
	}()
	close(start)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("debug hooks deadlocked under concurrent use")
	}
}
