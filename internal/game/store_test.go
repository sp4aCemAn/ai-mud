package game

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"testing"

	"github.com/sp4aceman/ai-mud/internal/storage"
)

// WP-14 economy/store/potion regression tests.

func economyTownRow(id int64, name, itemID string, effect string) storage.WorldObject {
	return storage.WorldObject{
		ID: id, Kind: storage.ObjectVillage, Name: name,
		HomeX: 50, HomeY: 12, Radius: 4,
		Payload: json.RawMessage(fmt.Sprintf(`{
			"items":[{"id":%q,"name":"ember cask","desc":"warms",
			          "price":3,"kind":"potion","effect":%q,"inv":%q}],
			"npcs":[{"type":"storekeep","name":"Vex","x":4,"y":3,
			          "wares":["potion:dark",%q]}]}`,
			itemID, effect, name+" casks", itemID)),
	}
}

func TestBuyNegativePriceAddsNoCoins(t *testing.T) {
	s := NewServerWorld(WorldSpec{Name: "econ", Seed: 20260909, WW: WorldW, WH: WorldH})
	flatten(s)
	s.Join("fp", "guest")
	s.playersMu.Lock()
	p := s.players["fp"]
	p.Coins = 50
	s.playersMu.Unlock()

	// Negative display-line price (tampered/stale counter row).
	sh := &Store{
		Keeper: "Vex",
		Lines:  []ShopItem{{Name: "dark potions", Price: -5, Ref: "potion:dark"}},
		items:  s.itemRegistry(),
	}
	ev := sh.buyFrom(s.state, p, 1)
	if len(ev) == 0 {
		t.Fatal("negative-price buy returned no event")
	}
	if p.Coins != 50 {
		t.Fatalf("negative-price buy minted/changed coins: 50→%d", p.Coins)
	}
	if len(p.Inventory) != 0 {
		t.Fatalf("negative-price buy granted an item: %+v", p.Inventory)
	}

	// Negative authoritative spec price (defense in depth: even if a
	// registry entry were corrupted, the buy path refuses).
	reg := newItemRegistry()
	reg.mu.Lock()
	spec := reg.items["potion:dark"]
	spec.Price = -12
	reg.items["potion:dark"] = spec
	reg.mu.Unlock()
	sh2 := &Store{
		Keeper: "Vex",
		Lines:  []ShopItem{{Name: "dark potions", Price: 0, Ref: "potion:dark"}},
		items:  reg,
	}
	_ = sh2.buyFrom(s.state, p, 1)
	if p.Coins != 50 {
		t.Fatalf("negative spec price changed coins: %d", p.Coins)
	}
	if len(p.Inventory) != 0 {
		t.Fatalf("negative spec price granted an item: %+v", p.Inventory)
	}
}

func TestBuyNilInventoryAndStacking(t *testing.T) {
	s := NewServerWorld(WorldSpec{Name: "econ", Seed: 20260909, WW: WorldW, WH: WorldH})
	flatten(s)
	s.Join("fp", "guest")
	s.playersMu.Lock()
	p := s.players["fp"]
	p.Coins = 50
	p.Inventory = nil
	s.playersMu.Unlock()

	sh := wanderStore()
	if ev := sh.buyFrom(s.state, p, 1); len(ev) == 0 {
		t.Fatal("potion buy returned no event")
	}
	if p.Inventory == nil || p.Inventory["dark potions"] != 1 || p.Coins != 38 {
		t.Fatalf("potion buy with nil Inventory: coins=%d inv=%+v", p.Coins, p.Inventory)
	}
	sh.buyFrom(s.state, p, 1)
	if p.Inventory["dark potions"] != 2 || p.Coins != 26 {
		t.Fatalf("potions did not stack/deduct once: coins=%d inv=%+v", p.Coins, p.Inventory)
	}

	// invalid index / nil counter are graceful (no panic, no coin change)
	for _, tc := range []struct {
		name string
		sh   *Store
		arg  int
	}{
		{"nil_counter", nil, 1},
		{"zero_index", sh, 0},
		{"past_end", sh, 99},
	} {
		before := p.Coins
		if ev := tc.sh.buyFrom(s.state, p, tc.arg); len(ev) == 0 {
			t.Fatalf("%s returned no event", tc.name)
		}
		if p.Coins != before {
			t.Fatalf("%s changed coins", tc.name)
		}
	}
}

func TestServersIsolatedCatalogs(t *testing.T) {
	s1 := NewServerWorld(WorldSpec{Name: "one", Seed: 20260909, WW: WorldW, WH: WorldH})
	s2 := NewServerWorld(WorldSpec{Name: "two", Seed: 20260909, WW: WorldW, WH: WorldH})
	s1.Join("fp", "guest")
	s2.Join("fp", "guest")

	row1 := economyTownRow(9, "supplyhold", "supplyhold:embercask", "hp:+8")
	row2 := economyTownRow(9, "supplyhold", "supplyhold:embercask", "mana:+4")
	s1.registerTown(row1)
	s2.registerTown(row2)
	tc1 := s1.townOrBuild(9)
	tc2 := s2.townOrBuild(9)

	it1, ok := s1.itemRegistry().spec("supplyhold:embercask")
	if !ok || it1.Effect != "hp:+8" {
		t.Fatalf("s1 local item wrong: %+v ok=%v", it1, ok)
	}
	it2, ok := s2.itemRegistry().spec("supplyhold:embercask")
	if !ok || it2.Effect != "mana:+4" {
		t.Fatalf("s2 local item wrong: %+v ok=%v", it2, ok)
	}

	// A town item authored only on s1 never resolves on a third server.
	s3 := NewServerWorld(WorldSpec{Name: "three", Seed: 20260909, WW: WorldW, WH: WorldH})
	if _, leaked := s3.itemRegistry().spec("supplyhold:embercask"); leaked {
		t.Fatal("s1 local item leaked into fresh server s3")
	}
	if _, leaked := s3.itemRegistry().spec("ashfen:onlyone"); leaked {
		t.Fatal("unexpected local item in s3")
	}
	s3.Join("fp", "guest")
	p3 := s3.players["fp"]
	p3.Coins = 50
	// Buying from the wander cart on s3 cannot resolve s1's local ref.
	sh3 := &Store{
		Keeper: "Vex",
		Lines:  []ShopItem{{Name: "s1 local", Price: 3, Ref: "supplyhold:embercask"}},
	}
	sh3.buyFrom(s3.state, p3, 1)
	if p3.Coins != 50 || len(p3.Inventory) != 0 {
		t.Fatalf("s3 bought/leaked s1 local item: coins=%d inv=%+v", p3.Coins, p3.Inventory)
	}

	// Each server's counter resolves inside its own registry scope.
	for i, tc := range []*TownState{tc1, tc2} {
		var sh *Store
		for j, d := range tc.Dots {
			if d.Role == "storekeep" {
				if i == 0 {
					sh = s1.tshopFor(tc, j)
				} else {
					sh = s2.tshopFor(tc, j)
				}
			}
		}
		if sh == nil || len(sh.Lines) != 2 {
			t.Fatalf("server %d counter wrong: %+v", i+1, sh)
		}
	}
}

func TestServerCreationAndCatalogReadsConcurrent(t *testing.T) {
	const workers = 6
	const rounds = 4
	start := make(chan struct{})
	errCh := make(chan error, workers)
	var wg sync.WaitGroup
	for g := 0; g < workers; g++ {
		g := g
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			id := fmt.Sprintf("worker%d:item", g)
			for i := 0; i < rounds; i++ {
				s := NewServerWorld(WorldSpec{
					Name: fmt.Sprintf("world-%d-%d", g, i),
					Seed: 20260909, WW: WorldW, WH: WorldH,
				})
				s.registerTown(storage.WorldObject{
					ID: 9, Kind: storage.ObjectVillage,
					Name:  fmt.Sprintf("worker%d", g),
					HomeX: 50, HomeY: 12, Radius: 4,
					Payload: json.RawMessage(fmt.Sprintf(`{
						"items":[{"id":%q,"name":"thing","desc":"d","price":2,
						          "kind":"gear","effect":"atk:+1"}],
						"npcs":[]}`, id)),
				})
				s.townOrBuild(9)
				if _, ok := s.itemRegistry().spec(id); !ok {
					errCh <- fmt.Errorf("worker %d missing its own item", g)
					return
				}
				for other := 0; other < workers; other++ {
					if other == g {
						continue
					}
					oid := fmt.Sprintf("worker%d:item", other)
					if _, leaked := s.itemRegistry().spec(oid); leaked {
						errCh <- fmt.Errorf("worker %d server saw %s", g, oid)
						return
					}
				}
				if _, ok := s.itemRegistry().spec("potion:dark"); !ok {
					errCh <- fmt.Errorf("worker %d missing global item", g)
					return
				}
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func TestGlobalPotionBuyDropUseConsistent(t *testing.T) {
	s := newTestServer(t)
	flatten(s)
	s.Join("fp", "guest")
	s.playersMu.Lock()
	p := s.players["fp"]
	p.Coins = 50
	s.playersMu.Unlock()

	// buy global potion (wander cart fallback)
	s.Command("fp", "buy", 1)
	spec, ok := s.itemRegistry().spec("potion:dark")
	if !ok {
		t.Fatal("global potion:dark missing")
	}
	pack := PackPotions()
	if spec.Inv != "dark potions" || pack[0].ID != spec.ID || pack[0].Inv != spec.Inv {
		t.Fatalf("pack/registry mismatch: spec=%+v pack=%+v", spec, pack)
	}
	if p.Inventory[spec.Inv] != 1 || p.Coins != 38 {
		t.Fatalf("global potion buy failed: coins=%d inv=%+v", p.Coins, p.Inventory)
	}

	// A kill that drops a potion uses the authoritative Inv key.
	var dropSeed int64
	for seed := int64(0); seed < 500; seed++ {
		r := rand.New(rand.NewSource(seed))
		r.Intn(3) // damage roll
		r.Intn(8) // coin roll
		if r.Intn(5) < 2 {
			dropSeed = seed
			break
		}
	}
	s.playersMu.Lock()
	s.state.rnd = rand.New(rand.NewSource(dropSeed))
	e := &Enemy{ID: 611, Name: "ash wights", X: p.X + 1, Y: p.Y,
		Count: 1, HP: 1, MaxHP: 10, Level: 1}
	s.state.enemies[e.ID] = e
	s.playersMu.Unlock()
	if _, ok := s.Move("fp", 1, 0); !ok {
		t.Fatal("move onto enemy failed")
	}
	kill := s.Command("fp", "attack", 0)
	joined := strings.Join(kill.Events, "\n")
	if !strings.Contains(joined, "pocket a dark potion") {
		t.Fatalf("expected potion drop for seed %d, events: %v", dropSeed, kill.Events)
	}
	if p.Inventory[spec.Inv] != 2 {
		t.Fatalf("drop did not use spec.Inv %q: %+v", spec.Inv, p.Inventory)
	}
	if _, legacy := p.Inventory["potion"]; legacy {
		t.Fatalf("combat drop wrote legacy literal 'potion' key: %+v", p.Inventory)
	}

	// use 1 consumes the same key and heals (bounded).
	s.playersMu.Lock()
	p.HP = 5
	p.MaxHP = 12
	s.playersMu.Unlock()
	res := s.Command("fp", "use", 1)
	if res.Player.HP != 12 {
		t.Fatalf("use potion did not heal: hp=%d events=%v", res.Player.HP, res.Events)
	}
	if res.Player.Inventory[spec.Inv] != 1 {
		t.Fatalf("use potion did not consume spec.Inv key: %+v", res.Player.Inventory)
	}
}

func TestLocalPotionBuyUseConsistent(t *testing.T) {
	s := NewServerWorld(WorldSpec{Name: "econ", Seed: 20260909, WW: WorldW, WH: WorldH})
	flatten(s)
	s.Join("fp", "guest")
	s.playersMu.Lock()
	p := s.players["fp"]
	p.Coins = 10
	p.HP = 1
	p.MaxHP = 20
	s.playersMu.Unlock()

	row := economyTownRow(9, "supplyhold", "supplyhold:embercask", "hp:+12")
	s.registerTown(row)
	tc := s.townOrBuild(9)
	var sh *Store
	for i, d := range tc.Dots {
		if d.Role == "storekeep" {
			sh = s.tshopFor(tc, i)
		}
	}
	if sh == nil || len(sh.Lines) != 2 || sh.Lines[1].Ref != "supplyhold:embercask" {
		t.Fatalf("local counter wrong: %+v", sh)
	}
	ev := sh.buyFrom(s.state, p, 2)
	if len(ev) == 0 {
		t.Fatal("local potion buy returned no event")
	}
	if p.Coins != 7 || p.Inventory["supplyhold casks"] != 1 || len(p.Inventory) != 1 {
		t.Fatalf("local potion buy wrong: coins=%d inv=%+v", p.Coins, p.Inventory)
	}

	// Registry potion order aligns with PackPotions for globals and
	// appends local potions after them; use 3 applies the local effect.
	reg := s.itemRegistry()
	potions := reg.potions()
	if len(potions) != 3 || potions[2].ID != "supplyhold:embercask" {
		t.Fatalf("local potion not in registry pack order: %+v", potions)
	}
	if got := PackPotions(); len(got) != 2 || got[0].ID != potions[0].ID || got[1].ID != potions[1].ID {
		t.Fatalf("PackPotions no longer matches registry prefix: %+v", got)
	}
	res := s.Command("fp", "use", 3)
	if res.Player.HP != 13 {
		t.Fatalf("local potion did not heal +12: hp=%d events=%v", res.Player.HP, res.Events)
	}
	if res.Player.Inventory["supplyhold casks"] != 0 {
		t.Fatalf("local potion not consumed: %+v", res.Player.Inventory)
	}
	if res.Player.Inventory["dark potions"] != 0 {
		t.Fatalf("local potion use touched global key: %+v", res.Player.Inventory)
	}
}

func TestPersistedVillageInvalidItemSkippedOnReplay(t *testing.T) {
	row := storage.WorldObject{
		ID: 9, Kind: storage.ObjectVillage, Name: "ashdell",
		HomeX: 50, HomeY: 12, Radius: 4,
		Payload: json.RawMessage(`{
			"items":[
				{"id":"ashdell:bad","name":"bad","desc":"negative","price":-4,
				 "kind":"gear","effect":"atk:+1"},
				{"id":"ashdell:over","name":"over","desc":"cue","price":5,
				 "kind":"gear","effect":"atk:+9"},
				{"id":"ashdell:good","name":"good","desc":"guard","price":5,
				 "kind":"gear","effect":"def:+2"}
			],
			"npcs":[{"type":"storekeep","name":"Vex","x":4,"y":3,
			         "wares":["ashdell:bad","ashdell:over","ashdell:good"]}]}`),
	}
	s := NewServerWorld(WorldSpec{
		ID: 3, Name: "persisted", Seed: 20260909, WW: WorldW, WH: WorldH,
		Objects: []storage.WorldObject{row},
	})
	tc := s.townOrBuild(9)
	if tc == nil {
		t.Fatal("persisted village did not build")
	}
	if _, ok := s.itemRegistry().spec("ashdell:bad"); ok {
		t.Fatal("invalid negative-price persisted item was registered")
	}
	if _, ok := s.itemRegistry().spec("ashdell:over"); ok {
		t.Fatal("out-of-bounds persisted gear effect was registered")
	}
	if it, ok := s.itemRegistry().spec("ashdell:good"); !ok || it.Effect != "def:+2" {
		t.Fatalf("valid persisted item missing: %+v ok=%v", it, ok)
	}
	var sh *Store
	for i, d := range tc.Dots {
		if d.Role == "storekeep" {
			sh = s.tshopFor(tc, i)
		}
	}
	if sh == nil || len(sh.Lines) != 1 || sh.Lines[0].Ref != "ashdell:good" {
		t.Fatalf("counter should only list the valid persisted item: %+v", sh)
	}
}

func TestBuyUnsupportedGearRefundsNoConsume(t *testing.T) {
	s := NewServerWorld(WorldSpec{Name: "econ", Seed: 20260909, WW: WorldW, WH: WorldH})
	flatten(s)
	s.Join("fp", "guest")
	s.playersMu.Lock()
	p := s.players["fp"]
	p.Coins = 20
	p.Atk = startAtk
	p.Def = startDef
	s.playersMu.Unlock()

	// Bypass tool validation to simulate a legacy persisted row.
	s.registerTown(storage.WorldObject{
		ID: 10, Kind: storage.ObjectVillage, Name: "legacyhold",
		HomeX: 50, HomeY: 12, Radius: 4,
		Payload: json.RawMessage(`{
			"items":[{"id":"legacyhold:cauldron","name":"cauldron","desc":"decor",
			          "price":9,"kind":"gear","effect":"luck:+2"}],
			"npcs":[{"type":"storekeep","name":"Vex","x":4,"y":3,
			          "wares":["legacyhold:cauldron"]}]}`),
	})
	tc := s.townOrBuild(10)
	sh := s.tshopFor(tc, 0)
	if sh == nil || len(sh.Lines) != 1 {
		t.Fatalf("legacy gear counter missing: %+v", sh)
	}
	ev := sh.buyFrom(s.state, p, 1)
	if p.Coins != 20 || p.Atk != startAtk || p.Def != startDef {
		t.Fatalf("unsupported gear changed coins/stats: coins=%d atk=%d def=%d",
			p.Coins, p.Atk, p.Def)
	}
	if len(ev) == 0 || !strings.Contains(ev[0], "beyond this counter's smith") {
		t.Fatalf("refusal voice wrong: %v", ev)
	}

	// Legacy inert potion cannot consume coin either.
	s.registerTown(storage.WorldObject{
		ID: 11, Kind: storage.ObjectVillage, Name: "legacybrew",
		HomeX: 51, HomeY: 12, Radius: 4,
		Payload: json.RawMessage(`{
			"items":[{"id":"legacybrew:brew","name":"brew","desc":"odd",
			          "price":4,"kind":"potion","effect":"hp:+51","inv":"odd brews"}],
			"npcs":[{"type":"storekeep","name":"Vex","x":4,"y":3,
			          "wares":["legacybrew:brew"]}]}`),
	})
	tc2 := s.townOrBuild(11)
	if sh2 := s.tshopFor(tc2, 0); sh2 != nil && len(sh2.Lines) != 0 {
		t.Fatalf("invalid legacy potion should be skipped from wares: %+v", sh2)
	}
}

func TestPitchForCopiesLines(t *testing.T) {
	sh := &Store{
		Keeper: "Vex", Town: "supplyhold", Pitch: "hi",
		Lines: []ShopItem{{Name: "dark potions", Desc: "mends", Price: 12, Ref: "potion:dark"}},
	}
	p := &Player{Coins: 7}
	mirror := sh.pitchFor(p)
	if mirror == nil || mirror.Pitch != "hi (you carry 7c)" {
		t.Fatalf("pitch mirror wrong: %+v", mirror)
	}
	mirror.Lines[0].Name = "mutated"
	if sh.Lines[0].Name != "dark potions" {
		t.Fatal("pitchFor exposed shared Store.Lines slice")
	}
	if (&Store{}).pitchFor(p) == nil {
		t.Fatal("pitchFor on empty store should still return a mirror")
	}
}
