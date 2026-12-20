package game

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/sp4aceman/ai-mud/internal/storage"
)

// Slice 5 in-package pins: the town store counter. The dot IS the
// broker — buildTown lifts the row's authored wares onto the storekeep
// dot; the bump opens the PUBLIC store (store-keyed sessions, many
// players browse concurrently); buys run the shared Store.buyFrom
// through the public Command path.

// npcXY reads where buildTown actually landed a roster dot (the sheet
// anchor is only preferred — townFreeSpot may have moved it).
func npcXY(t *testing.T, tc *TownState, name string) (int, int) {
	t.Helper()
	for _, d := range tc.Dots {
		if d.Name == name {
			return d.X, d.Y
		}
	}
	t.Fatalf("roster dot %q missing", name)
	return 0, 0
}

func TestTownStoreAuthoredWares(t *testing.T) {
	s, _ := newSupplyholdWorld(t)
	p := joinTown(t, s, "fp", "guest", 9)
	tc := s.townOrBuild(9)

	// stand next to Vex wherever buildTown landed him
	vx, vy := npcXY(t, tc, "Vex")
	forceTownLand(tc, vx-1, vy)
	forceTownLand(tc, vx-2, vy)
	p.Coins = 50
	p.X, p.Y = vx-1, vy
	res := s.Interact("fp", 1, 0)
	sh := res.Shop
	if sh == nil {
		t.Fatalf("the storekeep bump must open the counter: %+v", res.Events)
	}
	if sh.Keeper != "Vex" || sh.Town != "supplyhold" {
		t.Fatalf("counter identity: %+v", sh)
	}
	if len(sh.Lines) != 2 {
		t.Fatalf("authored wares line count: %+v", sh.Lines)
	}
	if sh.Lines[1].Ref != "supplyhold:emberblade" || sh.Lines[1].Price != 22 {
		t.Fatalf("local item didn't resolve: %+v", sh.Lines[1])
	}

	// the second line (a gear buy) applies the registry effect via Command
	buy := s.Command("fp", "buy", 2)
	if len(buy.Events) == 0 {
		t.Fatal("buy produced no line")
	}
	if buy.Shop == nil {
		t.Fatal("buying must keep the counter mounted")
	}
	if buy.Player.Coins != 28 || buy.Player.Atk != startAtk+3 {
		t.Fatalf("gear buy: coins=%d atk=%d", buy.Player.Coins, buy.Player.Atk)
	}
	got, _ := s.State("fp")
	if got.Coins != 28 {
		t.Fatalf("buy did not persist player state: coins=%d", got.Coins)
	}

	// a step away dismisses the counter (the store itself stays put)
	forceTownLand(tc, vx-2, vy)
	walk := s.Interact("fp", -1, 0)
	if walk.Player.X != vx-2 || walk.Player.Y != vy {
		t.Fatalf("walk should have been plain stepping (%d,%d)", walk.Player.X, walk.Player.Y)
	}
	if walk.Shop != nil || s.activeShopFor(p) != nil {
		t.Fatal("walking away must clear the browsing ref and Shop mirror")
	}
	if len(s.stores) == 0 {
		t.Fatal("public store object should remain mounted for other browsers")
	}
}

func TestTownStoreEmptyCounterFallsToTalk(t *testing.T) {
	s, _ := newSupplyholdWorld(t)
	p := joinTown(t, s, "fp", "guest", 9)
	tc := s.townOrBuild(9)
	mx, my := npcXY(t, tc, "Empty Marta")
	forceTownLand(tc, mx-1, my)
	p.X, p.Y = mx-1, my
	res := s.Interact("fp", 1, 0)
	if res.Shop != nil || s.activeShopFor(p) != nil {
		t.Fatal("a storekeep with no resolvable wares must not mount a counter")
	}
	if s.talks["fp"] == nil || res.Talk == nil {
		t.Fatal("the empty storekeep still talks (the canned pool)")
	}
}

func TestTownStorePublicSessions(t *testing.T) {
	s, _ := newSupplyholdWorld(t)
	pa := joinTown(t, s, "a", "punch", 9)
	pb := joinTown(t, s, "b", "counter", 9)
	tc := s.townOrBuild(9)
	ax, ay := npcXY(t, tc, "Vex")
	forceTownLand(tc, ax-1, ay)
	forceTownLand(tc, ax+1, ay)

	// both stand beside the counter and bump East / West
	pa.Coins = 50
	pb.Coins = 50
	pa.X, pa.Y = ax-1, ay
	pb.X, pb.Y = ax+1, ay
	ra := s.Interact("a", 1, 0)
	rb := s.Interact("b", -1, 0)
	if ra.Shop == nil || rb.Shop == nil {
		t.Fatalf("both bumps should mount the counter: a=%+v b=%+v", ra.Shop, rb.Shop)
	}

	if ka, kb := s.storeOf["a"], s.storeOf["b"]; ka == "" || ka != kb {
		t.Fatalf("both should browse the SAME public counter: %q / %q", ka, kb)
	}
	// the store is one object; buying is per-player via Command
	buy := s.Command("a", "buy", 1)
	if buy.Player.Coins != 38 || buy.Shop == nil {
		t.Fatalf("buy a: coins=%d shop=%v", buy.Player.Coins, buy.Shop != nil)
	}
	s.playersMu.Lock()
	bCoins := s.players["b"].Coins
	bStoreMounted := s.stores[s.storeOf["b"]] != nil
	s.playersMu.Unlock()
	if bCoins != 50 {
		t.Fatalf("buy is per-fingerprint: b coins=%d", bCoins)
	}
	if !bStoreMounted {
		t.Fatal("b's mounted store vanished while browsing")
	}
	if bResult := s.Command("b", "noop", 0); bResult.Shop == nil {
		t.Fatal("b no longer sees the shared counter")
	}
}

func TestTownStoreNamespaceRejected(t *testing.T) {
	s := newTestWorld(t, "supplyworld")
	x, y := 50, 12
	// an unprefixed local item must never leave the tools API
	if _, err := s.PlaceObject(ObjectSpec{
		Kind: storage.ObjectVillage, Name: "supplyhold", X: &x, Y: &y, Radius: 4,
		Data: json.RawMessage(`{"items":[{"id":"wardmail","name":"ward mail","price":3,"kind":"gear","effect":"def:+1"}]}`),
	}); err == nil {
		t.Fatal("a non-namespaced local item must be rejected at tool time")
	}
	if len(s.Objects()) != 0 {
		t.Fatalf("rejected village persisted rows: %+v", s.Objects())
	}
}

// TestTownStorePatchRefreshesCounter: a real tool PATCH (UpdateObject)
// to the village row persists the new payload, retires the warm counter,
// evicts the nested player, and the next bump re-opens the FRESH wares.
func TestTownStorePatchRefreshesCounter(t *testing.T) {
	fs := newFakeStore(9)
	s := fs.startWorld(t, 9)
	s.DebugFlattenWorld()
	s.Join("fp", "guest")
	sum := s.WorldSummary("")
	doorX, doorY := sum.SpawnX+2, sum.SpawnY
	row := storeTownRow(t)
	obj, err := s.PlaceObject(ObjectSpec{
		Kind: storage.ObjectVillage, Name: "supplyhold", Radius: 4,
		X: &doorX, Y: &doorY, Data: append(json.RawMessage(nil), row.Payload...),
	})
	if err != nil {
		t.Fatalf("place village: %v", err)
	}
	if obj.ID <= 0 {
		t.Fatalf("persisted village missing store id: %+v", obj)
	}
	// Enter through the real claimed door.
	s.playersMu.Lock()
	p := s.players["fp"]
	p.X, p.Y = doorX-1, doorY
	s.playersMu.Unlock()
	if _, ok := s.Move("fp", 1, 0); !ok {
		t.Fatal("move through village door failed")
	}
	if s.DebugTownRef("fp") == nil {
		t.Fatal("player did not nest in placed village")
	}
	tc := s.townOrBuild(obj.ID)
	vx, vy := npcXY(t, tc, "Vex")
	snap, _ := s.State("fp")
	snap.X, snap.Y = vx-1, vy
	s.DebugSetPlayer("fp", snap)
	initial := s.Interact("fp", 1, 0)
	if initial.Shop == nil || len(initial.Shop.Lines) != 2 {
		t.Fatalf("initial counter: %+v", initial.Shop)
	}
	oldKey := s.storeOf["fp"]
	if oldKey == "" {
		t.Fatal("initial counter did not set storeOf")
	}

	// PATCH through the real tool surface: wares shrink to one ref.
	freshPayload := json.RawMessage(`{
		"npcs":[{"type":"storekeep","name":"Vex","x":4,"y":3,
		         "wares":["potion:dark"]}]}`)
	updated, err := s.UpdateObject(obj.ID, ObjectPatch{Data: &freshPayload})
	if err != nil {
		t.Fatalf("UpdateObject village PATCH: %v", err)
	}
	if updated.ID != obj.ID || updated.Name != "supplyhold" {
		t.Fatalf("update readback wrong: %+v", updated)
	}
	var persisted struct {
		NPCs []struct {
			Wares []string `json:"wares"`
		} `json:"npcs"`
	}
	if err := json.Unmarshal(fs.rows[obj.ID].Payload, &persisted); err != nil {
		t.Fatalf("patched payload not persisted as JSON: %v (raw=%s)", err, fs.rows[obj.ID].Payload)
	}
	if len(persisted.NPCs) != 1 || len(persisted.NPCs[0].Wares) != 1 ||
		persisted.NPCs[0].Wares[0] != "potion:dark" {
		t.Fatalf("patched payload content wrong: %s", fs.rows[obj.ID].Payload)
	}

	// The stale counter and browsing ref retired; the player was evicted
	// back to the world anchor.
	if s.storeOf["fp"] != "" {
		t.Fatalf("stale storeOf survived PATCH: %q", s.storeOf["fp"])
	}
	if s.stores[oldKey] != nil {
		t.Fatalf("stale counter %q survived PATCH", oldKey)
	}
	noop := s.Command("fp", "noop", 0)
	if noop.Shop != nil {
		t.Fatalf("stale shop mirror resurrected: %+v", noop.Shop)
	}
	if gotTown := s.DebugTownRef("fp"); gotTown != nil {
		t.Fatalf("player stayed nested in patched town: %+v", gotTown)
	}

	// Re-enter the rebuilt town and re-bump: fresh one-line counter.
	if _, ok := s.Move("fp", 1, 0); !ok {
		t.Fatal("re-enter rebuilt village failed")
	}
	if s.DebugTownRef("fp") == nil {
		t.Fatal("player did not re-enter rebuilt village")
	}
	tc2 := s.townOrBuild(obj.ID)
	vx2, vy2 := npcXY(t, tc2, "Vex")
	snap, _ = s.State("fp")
	snap.X, snap.Y = vx2-1, vy2
	s.DebugSetPlayer("fp", snap)
	fresh := s.Interact("fp", 1, 0)
	if fresh.Shop == nil || len(fresh.Shop.Lines) != 1 || fresh.Shop.Lines[0].Ref != "potion:dark" {
		t.Fatalf("the fresh counter must carry 1 line: %+v", fresh.Shop)
	}
}

// TestTownStoreUnsortableGearRefused: an authored gear effect the
// registry can't carry is refused with the vendor line via Command —
// the coin never quietly vanishes (no silent no-op buys).
func TestTownStoreUnsortableGearRefused(t *testing.T) {
	s := newTestWorld(t, "supplyworld")
	row := storeTownRow(t)
	row.ID = 10
	row.Name = "legacyhold"
	row.Payload = json.RawMessage(`{
		"items":[{"id":"legacyhold:strangecauldron","name":"cauldron",
		          "desc":"largely decorative","price":9,"kind":"gear","effect":"luck:+2"}],
		"npcs":[{"type":"storekeep","name":"Vex","x":4,"y":3,
		         "wares":["legacyhold:strangecauldron"]}]}`)
	s.registerTown(row)
	p := joinTown(t, s, "fp", "guest", 10)
	tc := s.townOrBuild(10)
	vx, vy := npcXY(t, tc, "Vex")
	forceTownLand(tc, vx-1, vy)
	p.Coins = 20
	p.X, p.Y = vx-1, vy
	bump := s.Interact("fp", 1, 0)
	if bump.Shop == nil || len(bump.Shop.Lines) != 1 {
		t.Fatalf("legacy gear counter missing: %+v", bump.Shop)
	}
	res := s.Command("fp", "buy", 1)
	if res.Player.Coins != 20 {
		t.Fatalf("the refusal must return the coin: %d", res.Player.Coins)
	}
	if len(res.Events) == 0 || !strings.Contains(res.Events[0], "beyond this counter's smith") {
		t.Fatalf("refusal voice: %v", res.Events)
	}
}

// TestDoorTileRejectsHostileAnchor: every hostile placement family on a
// town-claimed 町 is a tool-time reject; plain tiles still accept.
func TestDoorTileRejectsHostileAnchor(t *testing.T) {
	s, row := newSupplyholdWorld(t)
	s.DebugFlattenWorld()
	s.paintGate(row)
	if s.state.tileAt(50, 12) != tileGate {
		t.Fatalf("gate should have painted: %q", string(s.state.tileAt(50, 12)))
	}
	if got := s.townAt(50, 12); got != row.ID {
		t.Fatalf("door resolution = %d, want %d", got, row.ID)
	}

	hostile := []struct {
		kind string
		data json.RawMessage
	}{
		{storage.ObjectEnemyGroup, json.RawMessage(`{"count":1,"level":1}`)},
		{storage.ObjectMerchant, nil},
		{storage.ObjectNPCGroup, nil},
	}
	for i, hc := range hostile {
		t.Run(hc.kind, func(t *testing.T) {
			if _, err := s.PlaceObject(ObjectSpec{
				Kind: hc.kind, Name: "door squatter",
				X: intPtr(50), Y: intPtr(12), Data: hc.data,
			}); err == nil {
				t.Fatalf("%s anchor on a town-claimed door must reject", hc.kind)
			} else if !strings.Contains(err.Error(), "town door claims that tile") {
				t.Fatalf("%s door rejection text changed: %v", hc.kind, err)
			}
			// A non-door tile still takes the placement (no over-reach).
			plainX, plainY := 30+i, 12
			if _, err := s.PlaceObject(ObjectSpec{
				Kind: hc.kind, Name: "plain squatter",
				X: &plainX, Y: &plainY, Data: hc.data,
			}); err != nil {
				t.Fatalf("%s plain anchor rejected: %v", hc.kind, err)
			}
		})
	}
	if got := len(s.Objects()); got != len(hostile) {
		t.Fatalf("door rejections persisted rows: got %d objects, want %d", got, len(hostile))
	}
}
