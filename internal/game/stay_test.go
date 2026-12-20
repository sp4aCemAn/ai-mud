package game

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/sp4aceman/ai-mud/internal/storage"
)

// TestStaySequenceHeals drives the FULL sleep sequence through the
// real tick and Command paths: the 5-coin bill up front, staged lines
// one per ~2s, then the full HP/mana restore — pinning the sleep pin
// en route and asserting the pin lifts afterwards.
func TestStaySequenceHeals(t *testing.T) {
	s, p, tc := newCradleholdTown(t, defaultInnkeepPayload)

	p.Coins = 9
	p.HP = 3
	p.MaxHP = 40
	p.Mana = 1
	startX, startY := p.X, p.Y
	// the offer first: the coin waits for the accept
	s.offerStay(p, tc, 0)
	if p.Coins != 9 {
		t.Fatalf("the offer must not take the coin yet: %d", p.Coins)
	}
	off := s.stayOffers["fp"]
	if off == nil || !off.Offer || off.Cost != stayCost {
		t.Fatalf("the standing menu should be open at %dc: %+v", stayCost, off)
	}
	// the public Command path consumes the offer and charges once
	res := s.Command("fp", "stay-accept", 0)
	if p.Coins != 4 {
		t.Fatalf("coin charge: %d", p.Coins)
	}
	if res.Stay == nil || res.Stay.Offer || res.Stay.Cost != stayCost {
		t.Fatalf("accepted stay mirror wrong: %+v", res.Stay)
	}
	if s.stayOffers["fp"] != nil {
		t.Fatal("accept must consume the standing offer")
	}
	if s.stays["fp"] == nil {
		t.Fatal("the sleep sequence should be open")
	}

	// the sleep pin: movement holds while asleep
	if np := s.lockedInteract(p, 1, 0); np.X != startX || np.Y != startY {
		t.Fatalf("the sleep pin failed (%d,%d)", np.X, np.Y)
	}
	if ev := lastEventFor(s, "fp"); !strings.Contains(ev, "mid-sleep") {
		t.Fatalf("sleep pin event missing: %q", ev)
	}

	// one stage per 4 ticks: 5 stages × 4 ≈ the 10s sequence
	for i := 0; i < 25; i++ {
		s.tick(i)
	}
	if s.stays["fp"] != nil {
		t.Fatal("the stay should have closed by now (healed)")
	}
	if p.HP != p.MaxHP || p.Mana != p.MaxMana {
		t.Fatalf("the inn's heal: hp=%d/%d mana=%d/%d", p.HP, p.MaxHP, p.Mana, p.MaxMana)
	}
	// the walk pin lifts with the sleep: an adjacent open town tile moves
	// (entry (1,mid) -> east (2,mid) is free of walls/NPCs).
	res = s.Interact("fp", 1, 0)
	if res.Player.X != startX+1 || res.Player.Y != startY {
		t.Fatalf("walk pin survived the stay: moved to (%d,%d), want (%d,%d)",
			res.Player.X, res.Player.Y, startX+1, startY)
	}
}

// TestStayCancelEarly: Command stay-cancel mid-sequence stops the heals
// (the coins stay spent) and restores the movement pin right away.
func TestStayCancelEarly(t *testing.T) {
	s, p, tc := newCradleholdTown(t, defaultInnkeepPayload)

	p.Coins = 9
	p.HP = 3
	p.MaxHP = 40
	p.Mana = 1
	s.offerStay(p, tc, 0)
	s.Command("fp", "stay-accept", 0)
	if p.Coins != 4 || s.stays["fp"] == nil || s.stayOffers["fp"] != nil {
		t.Fatalf("accept fixture wrong: coins=%d stay=%v offer=%v",
			p.Coins, s.stays["fp"] != nil, s.stayOffers["fp"] != nil)
	}

	// a few ticks in, then ESC via the Command dispatch
	for i := 0; i < 6; i++ {
		s.tick(i)
	}
	s.Command("fp", "stay-cancel", 0)
	if s.stays["fp"] != nil {
		t.Fatal("the stay should be cancelled")
	}
	if p.HP == p.MaxHP {
		t.Fatal("an early escape must not heal")
	}
	if p.Coins != 4 {
		t.Fatalf("cancel must keep spent coins at 4, got %d", p.Coins)
	}
	if ev := lastEventFor(s, "fp"); !strings.Contains(ev, "climb out of bed") {
		t.Fatalf("cancel event wrong: %q", ev)
	}
}

// TestInnkeepBumpBuysTheStay: the REAL in-town bump path — the innkeep
// dot opens the standing menu (coins up front via Command accept), NOT
// the talk modal; the villager beside her still talks.
func TestInnkeepBumpBuysTheStay(t *testing.T) {
	s, p, tc := newCradleholdTown(t, `{"npcs":[
		{"type":"innkeep","name":"Dunna","x":3,"y":2},
		{"type":"villager","name":"Old Bren","x":3,"y":5}]}`)

	forceTownLand(tc, 2, 2)
	forceTownLand(tc, 2, 5)
	forceTownLand(tc, 1, 2)

	// the innkeep: a bump from the west opens the standing menu
	p.Coins = 9
	p.X, p.Y = 2, 2
	res := s.Interact("fp", 1, 0)
	if res.Player.X != 2 || res.Player.Y != 2 {
		t.Fatal("the bump must hold the player on the innkeep")
	}
	if p.Coins != 9 {
		t.Fatalf("the offer must not take the coin yet: %d", p.Coins)
	}
	off := s.stayOffers["fp"]
	if off == nil || !off.Offer {
		t.Fatal("the standing menu should have opened on the bump")
	}
	if s.talks["fp"] != nil {
		t.Fatal("the innkeep must not open a talk modal")
	}
	s.Command("fp", "stay-accept", 0)
	if p.Coins != 4 {
		t.Fatalf("the accept should charge %d coins: %d", stayCost, p.Coins)
	}
	if s.stays["fp"] == nil || s.stayOffers["fp"] != nil {
		t.Fatalf("sleep state wrong after accept: stay=%v offer=%v",
			s.stays["fp"] != nil, s.stayOffers["fp"] != nil)
	}
	s.Command("fp", "stay-cancel", 0)

	// the offer on the menu: Command stay-decline spends nothing
	p.Coins = 9
	p.X, p.Y = 2, 2
	s.Interact("fp", 1, 0)
	if s.stayOffers["fp"] == nil {
		t.Fatal("the standing menu should be open again")
	}
	s.Command("fp", "stay-decline", 0)
	if s.stayOffers["fp"] != nil {
		t.Fatal("the decline should clear the offer")
	}
	if p.Coins != 9 {
		t.Fatalf("a decline never spends the coin: %d", p.Coins)
	}
	if ev := lastEventFor(s, "fp"); !strings.Contains(ev, "keep your coin") {
		t.Fatalf("decline event wrong: %q", ev)
	}

	// a step away clears the standing menu
	p.X, p.Y = 2, 2
	s.Interact("fp", 1, 0)
	if s.stayOffers["fp"] == nil {
		t.Fatal("the standing menu should be open")
	}
	if np := s.lockedInteract(p, -1, 0); np.X != 1 || np.Y != 2 {
		t.Fatalf("the west step should have been plain walking, got (%d,%d)", np.X, np.Y)
	}
	if s.stayOffers["fp"] != nil {
		t.Fatal("walking away must clear the offer")
	}

	// the villager: same bump semantics, the talk modal opens instead
	delete(s.talks, p.Fingerprint)
	p.Coins = 9
	p.X, p.Y = 2, 5
	s.lockedInteract(p, 1, 0)
	if s.talks["fp"] == nil {
		t.Fatal("the villager bump should open the talk")
	}
	if s.stays["fp"] != nil || s.stayOffers["fp"] != nil {
		t.Fatal("a villager cannot take your coin for a bed")
	}
	if p.Coins != 9 {
		t.Fatalf("villager bump changed coins: %d", p.Coins)
	}
}

// --- WP-16 stay correctness regressions ---------------------------------------

func innkeepIndex(t *testing.T, tc *TownState) int {
	t.Helper()
	for i, d := range tc.Dots {
		if d.Role == "innkeep" {
			return i
		}
	}
	t.Fatalf("fixture town has no innkeep: %+v", tc.Dots)
	return -1
}

func TestStayAcceptCommandUsesOfferCostOnce(t *testing.T) {
	s, p, tc := newCradleholdTown(t, `{"stay_cost":12,"npcs":[
		{"type":"innkeep","name":"Dunna","x":3,"y":2}]}`)
	inn := innkeepIndex(t, tc)
	if tc.StayCost != 12 {
		t.Fatalf("authored stay cost not parsed: %d", tc.StayCost)
	}
	s.offerStay(p, tc, inn)
	off := s.stayOffers["fp"]
	if off == nil || off.Cost != 12 {
		t.Fatalf("offer should carry town cost 12: %+v", off)
	}
	p.Coins = 20
	res := s.Command("fp", "stay-accept", 0)
	if p.Coins != 8 {
		t.Fatalf("accept should charge offer cost 12 once: coins=%d", p.Coins)
	}
	if res.Stay == nil || res.Stay.Offer || res.Stay.Cost != 12 {
		t.Fatalf("running stay mirror wrong: %+v", res.Stay)
	}
	if s.stayOffers["fp"] != nil {
		t.Fatal("offer must be consumed by accept")
	}
	if s.stays["fp"] == nil {
		t.Fatal("paid sleep missing")
	}
	// double Command accept: no second charge, paid sleep preserved.
	s.Command("fp", "stay-accept", 0)
	if p.Coins != 8 {
		t.Fatalf("double Command accept charged again: %d", p.Coins)
	}
	if s.stays["fp"] == nil {
		t.Fatal("double accept lost the paid sleep")
	}
	// stale direct pointer accept: no charge, no overwrite.
	s.acceptStay(p, off)
	if p.Coins != 8 || s.stays["fp"] == nil {
		t.Fatalf("stale direct accept changed state: coins=%d stay=%v", p.Coins, s.stays["fp"] != nil)
	}
	// direct pointer accept of an already-consumed offer is stale: no
	// charge and the current sleep stays intact.
	s.acceptStay(p, off)
	if p.Coins != 8 || s.stays["fp"] == nil {
		t.Fatalf("replayed offer accept changed state: coins=%d stay=%v", p.Coins, s.stays["fp"] != nil)
	}
}

func TestStayAcceptRejectsInsufficientStaleAndMismatched(t *testing.T) {
	t.Run("insufficient", func(t *testing.T) {
		s, p, tc := newCradleholdTown(t, defaultInnkeepPayload)
		inn := innkeepIndex(t, tc)
		s.offerStay(p, tc, inn)
		p.Coins = 3
		s.Command("fp", "stay-accept", 0)
		if p.Coins != 3 {
			t.Fatalf("insufficient accept charged coins: %d", p.Coins)
		}
		if s.stays["fp"] != nil {
			t.Fatal("insufficient accept started a stay")
		}
		if s.stayOffers["fp"] != nil {
			t.Fatal("insufficient accept left offer open")
		}
		if ev := lastEventFor(s, "fp"); !strings.Contains(ev, "short") || !strings.Contains(ev, "5") {
			t.Fatalf("insufficient event missing price/short: %q", ev)
		}

		// The direct acceptStay path must also refuse short coin, consume
		// the offer atomically, and never start a bed.
		s.offerStay(p, tc, inn)
		short := s.stayOffers["fp"]
		if short == nil {
			t.Fatal("fixture did not mint a fresh offer")
		}
		p.Coins = 3
		s.acceptStay(p, short)
		if p.Coins != 3 || s.stays["fp"] != nil {
			t.Fatalf("direct insufficient accept changed state: coins=%d stay=%v",
				p.Coins, s.stays["fp"] != nil)
		}
		if s.stayOffers["fp"] != nil {
			t.Fatal("direct insufficient accept left offer open")
		}
		if ev := lastEventFor(s, "fp"); !strings.Contains(ev, "short") || !strings.Contains(ev, "5") {
			t.Fatalf("direct insufficient event wrong: %q", ev)
		}
	})

	t.Run("stale pointer preserves newer offer", func(t *testing.T) {
		s, p, tc := newCradleholdTown(t, defaultInnkeepPayload)
		inn := innkeepIndex(t, tc)
		s.offerStay(p, tc, inn)
		stale := s.stayOffers["fp"]
		s.offerStay(p, tc, inn)
		cur := s.stayOffers["fp"]
		if stale == nil || cur == nil || stale == cur {
			t.Fatal("fixture did not mint a fresh offer")
		}
		p.Coins = 20
		s.acceptStay(p, stale)
		if p.Coins != 20 || s.stays["fp"] != nil {
			t.Fatalf("stale accept charged/started: coins=%d stay=%v", p.Coins, s.stays["fp"] != nil)
		}
		if s.stayOffers["fp"] != cur {
			t.Fatal("stale pointer cancelled the current live offer")
		}
		if ev := lastEventFor(s, "fp"); !strings.Contains(ev, "passed") {
			t.Fatalf("stale offer event wrong: %q", ev)
		}
	})

	t.Run("left town", func(t *testing.T) {
		s, p, tc := newCradleholdTown(t, defaultInnkeepPayload)
		s.offerStay(p, tc, innkeepIndex(t, tc))
		s.playersMu.Lock()
		p.X, p.Y = p.townRef.ReturnX, p.townRef.ReturnY
		p.townRef = nil
		s.playersMu.Unlock()
		p.Coins = 20
		s.Command("fp", "stay-accept", 0)
		if p.Coins != 20 || s.stays["fp"] != nil || s.stayOffers["fp"] != nil {
			t.Fatalf("left-town accept changed state: coins=%d stay=%v offer=%v",
				p.Coins, s.stays["fp"] != nil, s.stayOffers["fp"] != nil)
		}
	})

	t.Run("wrong town and wrong name", func(t *testing.T) {
		s, p, tc := newCradleholdTown(t, defaultInnkeepPayload)
		otherRow := storage.WorldObject{
			ID: 8, Kind: storage.ObjectVillage, Name: "otherhold",
			HomeX: 44, HomeY: 12, Radius: 4,
			Payload: json.RawMessage(`{"npcs":[{"type":"innkeep","name":"Other","x":3,"y":2}]}`),
		}
		s.registerTown(otherRow)
		other := s.townOrBuild(8)
		s.offerStay(p, other, innkeepIndex(t, other))
		p.Coins = 20
		s.Command("fp", "stay-accept", 0)
		if p.Coins != 20 || s.stays["fp"] != nil || s.stayOffers["fp"] != nil {
			t.Fatalf("wrong-town accept changed state: coins=%d stay=%v offer=%v",
				p.Coins, s.stays["fp"] != nil, s.stayOffers["fp"] != nil)
		}
		// current offer with mismatched town name rejects too.
		s.offerStay(p, tc, innkeepIndex(t, tc))
		s.stayOffers["fp"].TownName = "elsewhere"
		s.Command("fp", "stay-accept", 0)
		if p.Coins != 20 || s.stays["fp"] != nil || s.stayOffers["fp"] != nil {
			t.Fatalf("mismatched offer accepted: coins=%d stay=%v offer=%v",
				p.Coins, s.stays["fp"] != nil, s.stayOffers["fp"] != nil)
		}
	})
}

func TestStayStageUsesPerStayTicksNotGlobalBoundary(t *testing.T) {
	s, p, tc := newCradleholdTown(t, defaultInnkeepPayload)
	// Advance the global tick counter to 3 (one tick before boundary 4).
	for i := 0; i < 3; i++ {
		s.tick(i)
	}
	s.offerStay(p, tc, innkeepIndex(t, tc))
	s.Command("fp", "stay-accept", 0)
	stay := s.stays["fp"]
	if stay == nil {
		t.Fatal("stay did not start")
	}
	// The next global tick (w.ticks = 4) must NOT advance a stage yet.
	s.tick(0)
	if stay.Stage != 0 || stay.Ticked != 1 {
		t.Fatalf("stay advanced on global tick boundary: stage=%d ticked=%d", stay.Stage, stay.Ticked)
	}
	for i := 0; i < 3; i++ {
		s.tick(i)
	}
	if stay.Stage != 1 || stay.Ticked != 0 {
		t.Fatalf("stay stage after 4 own ticks: stage=%d ticked=%d", stay.Stage, stay.Ticked)
	}
}

func TestStayCancelCommandClearsOfferAndStay(t *testing.T) {
	s, p, tc := newCradleholdTown(t, defaultInnkeepPayload)
	inn := innkeepIndex(t, tc)
	s.offerStay(p, tc, inn)
	p.Coins = 20
	s.Command("fp", "stay-cancel", 0)
	if s.stayOffers["fp"] != nil || s.stays["fp"] != nil || p.Coins != 20 {
		t.Fatalf("cancel of offer wrong: offer=%v stay=%v coins=%d",
			s.stayOffers["fp"] != nil, s.stays["fp"] != nil, p.Coins)
	}
	s.offerStay(p, tc, inn)
	s.Command("fp", "stay-accept", 0)
	if s.stays["fp"] == nil || p.Coins != 15 {
		t.Fatalf("accept before cancel failed: stay=%v coins=%d", s.stays["fp"] != nil, p.Coins)
	}
	p.HP, p.MaxHP, p.Mana, p.MaxMana = 3, 40, 1, 20
	s.Command("fp", "stay-cancel", 0)
	if s.stays["fp"] != nil || s.stayOffers["fp"] != nil {
		t.Fatal("cancel command left stay/offer state")
	}
	if p.Coins != 15 || p.HP != 3 || p.Mana != 1 {
		t.Fatalf("cancel changed coins/healed: coins=%d hp=%d mana=%d", p.Coins, p.HP, p.Mana)
	}
}

func TestStayGatingBlocksCommandsAndMovement(t *testing.T) {
	s, p, tc := newCradleholdTown(t, defaultInnkeepPayload)
	inn := innkeepIndex(t, tc)
	p.Coins = 30
	p.Inventory = map[string]int{"potion:dark": 1}

	// Offer active: buy/use/close/attack/cast/flee/talk blocked, walking away clears.
	s.offerStay(p, tc, inn)
	beforeCoins, beforeInv := p.Coins, p.Inventory["potion:dark"]
	for _, cmd := range []string{"buy", "use", "close", "attack", "cast", "flee", "talk-advance", "talk-close"} {
		res := s.Command("fp", cmd, 1)
		if len(res.Events) == 0 || !strings.Contains(strings.Join(res.Events, " "), "innkeeper waits") {
			t.Fatalf("offer should block %s: %v", cmd, res.Events)
		}
	}
	if p.Coins != beforeCoins || p.Inventory["potion:dark"] != beforeInv {
		t.Fatalf("offer gating leaked buy/use: coins=%d inv=%d", p.Coins, p.Inventory["potion:dark"])
	}
	if s.stayOffers["fp"] == nil {
		t.Fatal("blocked commands consumed the standing offer")
	}
	startX, startY := p.X, p.Y
	if _, ok := s.Move("fp", 1, 0); !ok {
		t.Fatal("walking away from offer failed")
	}
	if p.X == startX && p.Y == startY {
		t.Fatal("walking away from offer did not move")
	}
	if s.stayOffers["fp"] != nil {
		t.Fatal("walking away did not clear offer")
	}

	// Active sleep: commands + movement/interact blocked; paid sleep intact.
	s.offerStay(p, tc, inn)
	s.Command("fp", "stay-accept", 0)
	if s.stays["fp"] == nil || p.Coins != 25 {
		t.Fatalf("sleep fixture failed: stay=%v coins=%d", s.stays["fp"] != nil, p.Coins)
	}
	sleepX, sleepY := p.X, p.Y
	for _, cmd := range []string{"buy", "use", "close", "attack", "cast", "flee", "talk-advance", "talk-close"} {
		res := s.Command("fp", cmd, 1)
		if len(res.Events) == 0 || !strings.Contains(strings.Join(res.Events, " "), "mid-sleep") {
			t.Fatalf("sleep should block %s: %v", cmd, res.Events)
		}
	}
	if p.Coins != 25 || p.Inventory["potion:dark"] != 1 {
		t.Fatalf("sleep gating changed coins/inventory: coins=%d inv=%d", p.Coins, p.Inventory["potion:dark"])
	}
	if _, ok := s.Move("fp", 0, 1); !ok {
		t.Fatal("sleep-pinned move returned ok=false")
	}
	if p.X != sleepX || p.Y != sleepY {
		t.Fatalf("sleep pin failed: (%d,%d) -> (%d,%d)", sleepX, sleepY, p.X, p.Y)
	}
	s.Interact("fp", 0, 1)
	if p.X != sleepX || p.Y != sleepY {
		t.Fatalf("sleep Interact pin failed: (%d,%d) -> (%d,%d)", sleepX, sleepY, p.X, p.Y)
	}
	if s.stays["fp"] == nil {
		t.Fatal("gated commands consumed the paid sleep")
	}
}

func TestStayMidSleepTownRemovalDoesNotHeal(t *testing.T) {
	t.Run("town row vanished", func(t *testing.T) {
		s, p, tc := newCradleholdTown(t, defaultInnkeepPayload)
		s.offerStay(p, tc, innkeepIndex(t, tc))
		p.Coins = 20
		p.HP, p.MaxHP, p.Mana, p.MaxMana = 3, 40, 1, 20
		s.Command("fp", "stay-accept", 0)
		if s.stays["fp"] == nil {
			t.Fatal("stay did not start")
		}
		s.playersMu.Lock()
		delete(s.townRows, 7)
		delete(s.towns, 7)
		s.playersMu.Unlock()
		for i := 0; i < 25; i++ {
			s.tick(i)
		}
		if p.HP >= p.MaxHP || p.Mana >= p.MaxMana {
			t.Fatalf("vanished town still healed: hp=%d/%d mana=%d/%d", p.HP, p.MaxHP, p.Mana, p.MaxMana)
		}
		if s.stays["fp"] != nil {
			t.Fatal("vanished-town stay not cleaned")
		}
		if ev := lastEventFor(s, "fp"); !strings.Contains(ev, "inn is gone") {
			t.Fatalf("missing vanished-inn event: %q", ev)
		}
	})

	t.Run("refresh removes innkeeper", func(t *testing.T) {
		s, p, tc := newCradleholdTown(t, defaultInnkeepPayload)
		s.offerStay(p, tc, innkeepIndex(t, tc))
		p.Coins = 20
		p.HP, p.MaxHP, p.Mana, p.MaxMana = 3, 40, 1, 20
		s.Command("fp", "stay-accept", 0)
		fresh := storage.WorldObject{
			ID: 7, Kind: storage.ObjectVillage, Name: "cradlehold",
			HomeX: 50, HomeY: 12, Radius: 4,
			Payload: json.RawMessage(`{"npcs":[{"type":"villager","name":"Rosie","x":3,"y":2}]}`),
		}
		s.registerTown(fresh)
		if s.stays["fp"] != nil {
			t.Fatal("refresh with removed innkeep left sleep active")
		}
		for i := 0; i < 25; i++ {
			s.tick(i)
		}
		if p.HP >= p.MaxHP || p.Mana >= p.MaxMana {
			t.Fatalf("removed innkeeper still healed: hp=%d/%d mana=%d/%d", p.HP, p.MaxHP, p.Mana, p.MaxMana)
		}
	})
}

func TestTownStayCostParsingAndOfferUse(t *testing.T) {
	cases := []struct {
		name    string
		payload string
		want    int
	}{
		{"default", `{"npcs":[]}`, stayCost},
		{"authored", `{"stay_cost":17,"npcs":[]}`, 17},
		{"zero", `{"stay_cost":0,"npcs":[]}`, 0},
		{"negative", `{"stay_cost":-9,"npcs":[]}`, stayCost},
		{"huge", `{"stay_cost":999999,"npcs":[]}`, maxStayCost},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			town := buildTown(storage.WorldObject{
				ID: 71, Kind: storage.ObjectVillage, Name: "costhold", Radius: 4,
				Payload: json.RawMessage(tc.payload),
			})
			if town.StayCost != tc.want {
				t.Fatalf("StayCost = %d, want %d", town.StayCost, tc.want)
			}
		})
	}

	// Explicit authored zero is a free bed: the offer carries 0 and
	// accepting charges nothing (never falls back to the default).
	t.Run("zero cost offer accepts free", func(t *testing.T) {
		s, p, tc := newCradleholdTown(t, `{"stay_cost":0,"npcs":[
			{"type":"innkeep","name":"Dunna","x":3,"y":2}]}`)
		if tc.StayCost != 0 {
			t.Fatalf("explicit zero stay cost parsed as %d", tc.StayCost)
		}
		s.offerStay(p, tc, innkeepIndex(t, tc))
		off := s.stayOffers["fp"]
		if off == nil || off.Cost != 0 || !off.Offer {
			t.Fatalf("free-bed offer wrong: %+v", off)
		}
		p.Coins = 0
		res := s.Command("fp", "stay-accept", 0)
		if p.Coins != 0 {
			t.Fatalf("free bed charged coins: %d", p.Coins)
		}
		if s.stays["fp"] == nil || res.Stay == nil || res.Stay.Cost != 0 {
			t.Fatalf("free bed did not start: stay=%v mirror=%+v", s.stays["fp"] != nil, res.Stay)
		}
	})
}
