package game

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

// The GM seam pins (harness slice 1). Observe must NEVER double-take
// playersMu — non-reentrant locks freeze the whole harness goroutine,
// and a freeze looks like "no cycles, no logs, no crash" in prod.

func TestGMRoundupRing(t *testing.T) {
	s := newTestServer(t)
	flatten(s)
	for i := 0; i < gmEventCap+10; i++ { // overflow drains the oldest
		s.Join(fmt.Sprintf("fp%02d", i), "walker")
	}
	events := s.DrainGMEvents()
	if len(events) != gmEventCap {
		t.Fatalf("ring cap: %d (want %d)", len(events), gmEventCap)
	}
	s.Join("fp2", "last")
	events = s.DrainGMEvents()
	if len(events) != 1 || events[0].Kind != "login" || events[0].Text != "last enters the world" {
		t.Fatalf("drain: %+v", events)
	}
	if again := s.DrainGMEvents(); len(again) != 0 {
		t.Fatalf("drain must clear the ring: %+v", again)
	}
}

func TestGMObserveDoesNotDeadlock(t *testing.T) {
	s := newTestServer(t)
	flatten(s)
	s.Join("fp", "Rae")

	out := lockTimeout(t, "first Observe", func() GMReadout { return s.Observe() })
	if out.World.W != WorldW || out.World.H != WorldH {
		t.Fatalf("summary: %+v", out.World)
	}
	if len(out.Towns) != 0 {
		t.Fatalf("a seed world has no towns: %+v", out.Towns)
	}
	if len(out.Events) != 1 || out.Events[0].Kind != "login" {
		t.Fatalf("first Observe should drain the login note: %+v", out.Events)
	}

	// The second Observe must also be guarded by the timeout: a
	// re-locking regression here would hang the test forever.
	again := lockTimeout(t, "second Observe", func() GMReadout { return s.Observe() })
	if len(again.Events) != 0 {
		t.Fatalf("the drained events should stay drained: %+v", again.Events)
	}
	if again.World.W != WorldW || again.World.H != WorldH {
		t.Fatalf("second summary: %+v", again.World)
	}
}

func TestGMTownsCards(t *testing.T) {
	s := newTestWorld(t, "supplyworld")
	s.Join("fp", "guest")
	s.registerTown(storeTownRow(t))
	_ = s.townOrBuild(9) // warm the roster

	towns := s.Towns()
	if len(towns) != 1 {
		t.Fatalf("towns: %+v", towns)
	}
	card := towns[0]
	if card.ID != 9 || card.Name != "supplyhold" || card.Dots != 3 {
		t.Fatalf("town card: %+v", card)
	}
	if card.Door != [2]int{50, 12} {
		t.Fatalf("town door card = %v, want [50 12]", card.Door)
	}
	for _, want := range []string{"storekeep", "villager"} {
		found := false
		for _, have := range card.Roles {
			if have == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("card missing role %q: %+v", want, card.Roles)
		}
	}
}

func TestGMAnnounceCap(t *testing.T) {
	s := newTestServer(t)
	flatten(s)
	s.Join("fp", "guest")
	if err := s.GMAnnounce("   "); err == nil {
		t.Fatal("an empty announce must refuse")
	}

	// ASCII over-cap line is truncated to the shared 200-byte cap.
	long := strings.Repeat("x", 250)
	if err := s.GMAnnounce(long); err != nil {
		t.Fatalf("announced cap: %v", err)
	}
	got := lastEventFor(s, "fp")
	if got != strings.Repeat("x", announceMaxBytes) {
		t.Fatalf("ASCII announce cap = %d bytes (%q...), want %d x's",
			len(got), got[:min(len(got), 12)], announceMaxBytes)
	}

	// Multi-byte UTF-8 is truncated on a rune boundary and stays valid.
	longUTF8 := strings.Repeat("é", 150) // 300 bytes -> 100 runes / 200 bytes
	if err := s.GMAnnounce(longUTF8); err != nil {
		t.Fatalf("announced multibyte cap: %v", err)
	}
	gotUTF8 := lastEventFor(s, "fp")
	if !utf8.ValidString(gotUTF8) {
		t.Fatalf("GMAnnounce split a UTF-8 rune: %q", gotUTF8)
	}
	if len(gotUTF8) > announceMaxBytes || len(gotUTF8) != announceMaxBytes {
		t.Fatalf("multibyte announce length = %d bytes, want %d", len(gotUTF8), announceMaxBytes)
	}
	if utf8.RuneCountInString(gotUTF8) != 100 || gotUTF8 != strings.Repeat("é", 100) {
		t.Fatalf("multibyte announce runes = %d (%q...), want 100 é",
			utf8.RuneCountInString(gotUTF8), gotUTF8[:min(len(gotUTF8), 12)])
	}

	// the feedback rule: announces do NOT note the GM's ring (the GM
	// must never react to its own voice — the runaway cycle once
	// shipped); players felt the line instead (lastEvents fanned out)
	ev := s.DrainGMEvents()
	if len(ev) != 1 || ev[0].Kind != "login" {
		t.Fatalf("announces ride the fan-out, not the ring: %+v", ev)
	}
	s.playersMu.Lock()
	playerLog := append([]string(nil), s.state.lastEvents["fp"]...)
	s.playersMu.Unlock()
	if len(playerLog) != 2 || playerLog[0] != got || playerLog[1] != gotUTF8 {
		t.Fatalf("the capped lines did not land on the player's log: %q", playerLog)
	}
}

func TestGMAnnounceLocationSpeaksCoordinates(t *testing.T) {
	s := newTestServer(t)
	flatten(s)
	s.Join("fp", "guest")
	s.DrainGMEvents()

	s.AnnounceLocation("a band of ash stirs", 7, 8)
	want := "(at 7,8) a band of ash stirs"
	if got := lastEventFor(s, "fp"); got != want {
		t.Fatalf("AnnounceLocation event = %q, want %q", got, want)
	}
	if ev := s.DrainGMEvents(); len(ev) != 0 {
		t.Fatalf("location announcement polluted the GM ring: %+v", ev)
	}
}

func TestGMSpawnEnemiesClampsAndAnnouncesLocation(t *testing.T) {
	s := newFlatFrontierServer(t, testWorldSeed)
	s.Join("fp", "guest")

	// Out-of-range GM arguments clamp to the approved bands (count
	// 1..4, level 1..3) instead of failing or spawning huge groups.
	if err := s.GMSpawnEnemies(99, 99); err != nil {
		t.Fatalf("high-bound GMSpawnEnemies: %v", err)
	}
	if err := s.GMSpawnEnemies(0, 0); err != nil {
		t.Fatalf("low-bound GMSpawnEnemies: %v", err)
	}
	rows := s.Enemies()
	if len(rows) != 2 {
		t.Fatalf("GMSpawnEnemies spawned %d groups, want 2: %+v", len(rows), rows)
	}
	wantCounts := map[int]bool{4: true, 1: true}
	wantLevels := map[int]bool{3: true, 1: true}
	for _, e := range rows {
		if !wantCounts[e.Count] || !wantLevels[e.Level] {
			t.Fatalf("GM spawn not clamped to count 1..4 / level 1..3: %+v", e)
		}
	}
	// The location line names the actual frontier coordinates.
	messages := 0
	for _, line := range s.state.lastEvents["fp"] {
		if strings.Contains(line, "(at ") && strings.Contains(line, "stirs (enemies ahead)") {
			messages++
		}
	}
	if messages != 2 {
		t.Fatalf("expected two announced spawn locations, got %d: %v",
			messages, s.state.lastEvents["fp"])
	}
}

func TestGMRaiseVillageAndTrackSpawnCopy(t *testing.T) {
	s := newFlatFrontierServer(t, testWorldSeed)
	s.Join("fp", "guest")
	s.DrainGMEvents()

	if err := s.GMRaiseVillage("Frontierholm"); err != nil {
		t.Fatalf("GMRaiseVillage: %v", err)
	}
	cards := s.Towns()
	if len(cards) != 1 || cards[0].Name != "Frontierholm" {
		t.Fatalf("raised village card missing: %+v", cards)
	}
	card := cards[0]
	doorX, doorY := card.Door[0], card.Door[1]
	if got := s.TileAt(doorX, doorY); got != tileGate {
		t.Fatalf("raised village gate not painted at (%d,%d): %q", doorX, doorY, string(got))
	}
	if tid := s.townAt(doorX, doorY); tid != card.ID {
		t.Fatalf("raised village door resolves to %d, want %d", tid, card.ID)
	}
	// The announce line names the gate and coordinates.
	joined := strings.Join(s.state.lastEvents["fp"], "\n")
	if !strings.Contains(joined, fmt.Sprintf("(at %d,%d)", doorX, doorY)) ||
		!strings.Contains(joined, "Frontierholm") {
		t.Fatalf("raised village announcement missing coords/name: %q", joined)
	}
	// The default roster makes the GM village real: enterable/talkable/tradeable.
	tc := s.townOrBuild(card.ID)
	if tc == nil {
		t.Fatal("raised village did not build a TownState")
	}
	roles := map[string]bool{}
	for _, d := range tc.Dots {
		roles[d.Role] = true
	}
	for _, role := range []string{"innkeep", "storekeep", "villager"} {
		if !roles[role] {
			t.Fatalf("raised village missing default %q: %+v", role, tc.Dots)
		}
	}

	// TrackSpawn returns an independent copy and nil for unknown towns.
	tracked := s.TrackSpawn(card.ID)
	if tracked == nil || tracked.ID != card.ID || tracked.Name != "Frontierholm" || len(tracked.Dots) != len(tc.Dots) {
		t.Fatalf("TrackSpawn copy wrong: %+v", tracked)
	}
	tracked.Name = "mutated"
	tracked.Dots[0].Name = "mutated"
	if again := s.TrackSpawn(card.ID); again == nil || again.Name != "Frontierholm" ||
		again.Dots[0].Name == "mutated" {
		t.Fatalf("TrackSpawn returned live/aliased state: %+v", again)
	}
	if unknown := s.TrackSpawn(987654); unknown != nil {
		t.Fatalf("TrackSpawn unknown town = %+v, want nil", unknown)
	}
}

func TestFrontierChunkVisitWakesGM(t *testing.T) {
	s := newTestWorld(t, "supplyworld")
	s.DebugFlattenWorld()
	s.seedSettled() // boot-rect chunks start settled; fresh country beyond is frontier
	s.Join("fp", "guest")
	s.DrainGMEvents()

	// the boot rect covers chunks (0,0) and (1,0); both start settled
	s.playersMu.Lock()
	got := s.state.settled[chunkKey{1, 0}]
	s.playersMu.Unlock()
	if got != settleCap {
		t.Fatalf("boot rect should start settled: got %d", got)
	}

	// Walk real eastward steps out of the boot rect into fresh chunk (2,0).
	steps := chunkSize*2 - (WorldW / 2)
	for i := 0; i < steps; i++ {
		if _, ok := s.Move("fp", 1, 0); !ok {
			t.Fatalf("east walk step %d failed", i)
		}
	}
	s.playersMu.Lock()
	px := s.players["fp"].X
	_, visited := s.state.settled[chunkKey{2, 0}]
	s.playersMu.Unlock()
	if px != chunkSize*2 {
		t.Fatalf("player x = %d, want chunk 2 boundary %d", px, chunkSize*2)
	}
	if !visited {
		t.Fatal("the move into fresh country must register chunk (2,0)")
	}

	events := s.DrainGMEvents()
	found := false
	for _, e := range events {
		if e.Kind == "explore" {
			found = true
		}
	}
	if !found {
		t.Fatalf("the first chunk visit must trigger the explore event: %+v", events)
	}
	select {
	case <-s.Poke():
		// the door woke — good
	default:
		t.Fatal("the frontier must poke the harness door on first visit")
	}

	// a revisit is quiet (the frontier only fires once per chunk)
	if _, ok := s.Move("fp", 1, 0); !ok {
		t.Fatal("revisit step failed")
	}
	if ev := s.DrainGMEvents(); len(ev) != 0 {
		t.Fatalf("a revisit must stay silent: %+v", ev)
	}
	select {
	case <-s.Poke():
		t.Fatal("a revisit must not re-poke the door")
	default:
	}
}

func TestFrontierSpotsRidesTheDeck(t *testing.T) {
	s := newTestWorld(t, "supplyworld")
	s.Join("fp", "guest")

	// The mediator grows the plane a chunk east and hands back a
	// walkable, unoccupied frontier spot beyond the settled boot chunks.
	x, y, ok := s.GMFrontierSpot()
	if !ok {
		t.Fatal("the mediator must grow the plane and find a frontier spot")
	}
	scx, _ := chunkOf(x, y)
	if scx < 2 { // chunk 0 and 1 are the boot rect's — frontier lies beyond
		t.Fatalf("a spot inside the settled boot chunks: %v", [2]int{x, y})
	}
	s.playersMu.Lock()
	walkableSpot := s.state.walkableAt(x, y)
	occupied := s.tileOccupiedForSpawnLocked(s.state, x, y)
	s.playersMu.Unlock()
	if !walkableSpot {
		t.Fatal("frontier spots must be walkable")
	}
	if occupied {
		t.Fatalf("GMFrontierSpot returned occupied tile %d,%d", x, y)
	}

	// settled rejections ride the same ledger: a spawn in the boot rect
	// bumps its count (the authoring surface stays admin-tools-open)
	s.playersMu.Lock()
	s.state.settled[chunkKey{0, 0}] = settleCap - 1
	nBefore := s.state.settled[chunkKey{0, 0}]
	s.bumpSettled(2, 2)
	n := s.state.settled[chunkKey{0, 0}]
	s.playersMu.Unlock()
	if nBefore != settleCap-1 || n != settleCap {
		t.Fatalf("the bump must count toward settling: %d -> %d (want %d)", nBefore, n, settleCap)
	}
}
