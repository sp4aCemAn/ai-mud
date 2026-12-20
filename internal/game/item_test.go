package game

import (
	"strings"
	"sync"
	"testing"
)

// WP-14 item catalog/effect validation and per-registry behavior.

func TestItemEffectBounds(t *testing.T) {
	gearValid := []string{"atk:+1", "atk:+5", "def:+1", "def:+5"}
	for _, e := range gearValid {
		if !validGearEffect(e) {
			t.Errorf("validGearEffect(%q) = false", e)
		}
	}
	gearBad := []string{
		"", "atk", "atk:", "atk:+0", "atk:-1", "atk:3", "atk:+6", "def:+6",
		"def:+9", "hp:+3", "mana:+3", "luck:+2", "atk:+05", "atk:abc", "ATK:+2",
	}
	for _, e := range gearBad {
		if validGearEffect(e) {
			t.Errorf("validGearEffect(%q) = true, want false", e)
		}
	}
	potionValid := []string{"hp:+1", "hp:+50", "mana:+1", "mana:+50"}
	for _, e := range potionValid {
		if !validPotionEffect(e) {
			t.Errorf("validPotionEffect(%q) = false", e)
		}
	}
	potionBad := []string{
		"", "hp:+0", "hp:-2", "hp:+51", "mana:+51", "mana:+0", "atk:+2",
		"luck:+2", "hp:8", "hp:+08", "hp:+x", "mana:+999",
	}
	for _, e := range potionBad {
		if validPotionEffect(e) {
			t.Errorf("validPotionEffect(%q) = true, want false", e)
		}
	}
}

func TestApplyEffectBounded(t *testing.T) {
	p := &Player{Atk: 10, Def: 10}
	if got := applyEffect(p, "atk:+5"); got != "atk:+5" || p.Atk != 15 {
		t.Fatalf("atk:+5: got=%q atk=%d", got, p.Atk)
	}
	if got := applyEffect(p, "def:+2"); got != "def:+2" || p.Def != 12 {
		t.Fatalf("def:+2: got=%q def=%d", got, p.Def)
	}
	for _, e := range []string{"atk:+6", "def:-1", "atk:+0", "luck:+2", "atk:3", ""} {
		atk, def := p.Atk, p.Def
		if got := applyEffect(p, e); got != "" {
			t.Errorf("applyEffect(%q) = %q, want empty", e, got)
		}
		if p.Atk != atk || p.Def != def {
			t.Errorf("applyEffect(%q) mutated stats: atk %d→%d def %d→%d", e, atk, p.Atk, def, p.Def)
		}
	}
	if got := applyEffect(nil, "atk:+1"); got != "" {
		t.Errorf("applyEffect(nil) = %q, want empty", got)
	}
}

func TestValidateVillageItemSpecBounds(t *testing.T) {
	basePotion := ItemSpec{
		ID: "ashfen:tincture", Name: "tincture", Desc: "heals", Price: 5,
		Kind: itemKindPotion, Effect: "hp:+8", Inv: "ashfen tinctures",
	}
	baseGear := ItemSpec{
		ID: "ashfen:ward", Name: "ward", Desc: "guards", Price: 5,
		Kind: itemKindGear, Effect: "def:+1",
	}
	if err := validateVillageItemSpec("ashfen", basePotion); err != nil {
		t.Fatalf("valid potion rejected: %v", err)
	}
	if err := validateVillageItemSpec("ashfen", baseGear); err != nil {
		t.Fatalf("valid gear rejected: %v", err)
	}
	// Boundary values accepted: price 0 and 10000, extreme effects.
	p0 := basePotion
	p0.Price = 0
	p0.Effect = "hp:+50"
	if err := validateVillageItemSpec("ashfen", p0); err != nil {
		t.Errorf("price 0 / hp:+50 rejected: %v", err)
	}
	gMax := baseGear
	gMax.Price = maxItemPrice
	gMax.Effect = "atk:+5"
	if err := validateVillageItemSpec("ashfen", gMax); err != nil {
		t.Errorf("max price / atk:+5 rejected: %v", err)
	}

	bad := []struct {
		name string
		mod  func(*ItemSpec)
	}{
		{"negative_price", func(s *ItemSpec) { s.Price = -1 }},
		{"price_over_max", func(s *ItemSpec) { s.Price = maxItemPrice + 1 }},
		{"unknown_kind", func(s *ItemSpec) { s.Kind = "relic" }},
		{"empty_name", func(s *ItemSpec) { s.Name = "  " }},
		{"oversized_name", func(s *ItemSpec) { s.Name = strings.Repeat("x", displayTextMaxRunes+1) }},
		{"oversized_desc", func(s *ItemSpec) { s.Desc = strings.Repeat("y", displayTextMaxRunes+1) }},
		{"unsafe_name", func(s *ItemSpec) { s.Name = "bad\x1b[31m" }},
		{"bad_gear_effect_bounds", func(s *ItemSpec) { s.Effect = "atk:+6" }},
		{"bad_gear_effect_negative", func(s *ItemSpec) { s.Effect = "def:-1" }},
		{"bad_gear_effect_unknown", func(s *ItemSpec) { s.Effect = "luck:+2" }},
		{"bad_gear_effect_malformed", func(s *ItemSpec) { s.Effect = "atk:2" }},
	}
	for _, tc := range bad {
		s := baseGear
		tc.mod(&s)
		if err := validateVillageItemSpec("ashfen", s); err == nil {
			t.Errorf("%s: accepted malformed gear %+v", tc.name, s)
		}
	}

	potionBad := []struct {
		name string
		mod  func(*ItemSpec)
	}{
		{"empty_inv", func(s *ItemSpec) { s.Inv = "  " }},
		{"control_inv", func(s *ItemSpec) { s.Inv = "bad\x00key" }},
		{"oversized_inv", func(s *ItemSpec) { s.Inv = strings.Repeat("k", displayNameMaxRunes+1) }},
		{"bad_potion_effect_zero", func(s *ItemSpec) { s.Effect = "hp:+0" }},
		{"bad_potion_effect_over", func(s *ItemSpec) { s.Effect = "hp:+51" }},
		{"bad_potion_effect_mana_over", func(s *ItemSpec) { s.Effect = "mana:+51" }},
		{"bad_potion_effect_unknown", func(s *ItemSpec) { s.Effect = "luck:+2" }},
		{"bad_potion_effect_gear_stat", func(s *ItemSpec) { s.Effect = "atk:+1" }},
		{"potion_without_prefix", func(s *ItemSpec) { s.ID = "tincture" }},
		{"potion_wrong_prefix", func(s *ItemSpec) { s.ID = "other:tincture" }},
	}
	for _, tc := range potionBad {
		s := basePotion
		tc.mod(&s)
		if err := validateVillageItemSpec("ashfen", s); err == nil {
			t.Errorf("%s: accepted malformed potion %+v", tc.name, s)
		}
	}

	gearWithInv := baseGear
	gearWithInv.Inv = "should not exist"
	if err := validateVillageItemSpec("ashfen", gearWithInv); err == nil {
		t.Error("gear with an inventory key must be rejected")
	}
	// A village named "potion" cannot shadow the global potion:dark id.
	shadow := basePotion
	shadow.ID = "potion:dark"
	if err := validateVillageItemSpec("potion", shadow); err == nil {
		t.Error("local item shadowing a global id must be rejected")
	}
}

func TestItemRegistryIsolationAndReadDefense(t *testing.T) {
	r1 := newItemRegistry()
	r2 := newItemRegistry()

	// globals are seeded independently as copies
	if _, ok := r1.spec("potion:dark"); !ok {
		t.Fatal("r1 missing global potion:dark")
	}
	if _, ok := r2.spec("potion:dark"); !ok {
		t.Fatal("r2 missing global potion:dark")
	}

	r1.replaceTownItems("ashfen", []ItemSpec{
		{ID: "ashfen:emberblade", Name: "ember blade", Desc: "warm", Price: 22,
			Kind: itemKindGear, Effect: "atk:+3"},
		{ID: "ashfen:tincture", Name: "tincture", Desc: "heals", Price: 3,
			Kind: itemKindPotion, Effect: "hp:+12", Inv: "ashfen tinctures"},
	})
	if _, ok := r1.spec("ashfen:emberblade"); !ok {
		t.Fatal("r1 missing its local item")
	}
	if _, ok := r2.spec("ashfen:emberblade"); ok {
		t.Fatal("r1 local item leaked into r2")
	}
	if _, ok := r2.spec("ashfen:tincture"); ok {
		t.Fatal("r1 local potion leaked into r2")
	}

	// read-path defense: malformed persisted rows are skipped, invalid
	// gear effects out of bounds skipped, unknown-stat legacy gear inert.
	r2.replaceTownItems("ashfen", []ItemSpec{
		{ID: "ashfen:badprice", Name: "bad price", Price: -5, Kind: itemKindGear, Effect: "atk:+1"},
		{ID: "ashfen:toomuch", Name: "too much", Price: maxItemPrice + 1, Kind: itemKindGear, Effect: "atk:+1"},
		{ID: "ashfen:badkind", Name: "bad kind", Price: 1, Kind: "relic", Effect: "atk:+1"},
		{ID: "ashfen:badpotion", Name: "bad potion", Price: 1, Kind: itemKindPotion, Effect: "hp:+51", Inv: "bad pot"},
		{ID: "ashfen:badgear", Name: "bad gear", Price: 1, Kind: itemKindGear, Effect: "atk:+6"},
		{ID: "ashfen:noinv", Name: "no inv", Price: 1, Kind: itemKindPotion, Effect: "hp:+5"},
		{ID: "ashfen:reservedinv", Name: "reserved", Price: 1, Kind: itemKindPotion, Effect: "hp:+5", Inv: "dark potions"},
		{ID: "ashfen:dup1", Name: "dup one", Price: 1, Kind: itemKindPotion, Effect: "hp:+5", Inv: "same key"},
		{ID: "ashfen:dup2", Name: "dup two", Price: 1, Kind: itemKindPotion, Effect: "mana:+5", Inv: "same key"},
		{ID: "ashfen:legacyinert", Name: "legacy", Price: 9, Kind: itemKindGear, Effect: "luck:+2"},
		{ID: "ashfen:good", Name: "good", Price: 4, Kind: itemKindGear, Effect: "def:+2"},
		{ID: "ashfen:good", Name: "duplicate id", Price: 4, Kind: itemKindGear, Effect: "def:+4"},
	})
	for _, id := range []string{
		"ashfen:badprice", "ashfen:toomuch", "ashfen:badkind",
		"ashfen:badpotion", "ashfen:badgear", "ashfen:noinv",
		"ashfen:reservedinv", "ashfen:dup2",
	} {
		if _, ok := r2.spec(id); ok {
			t.Errorf("invalid persisted item %q was registered", id)
		}
	}
	if _, ok := r2.spec("ashfen:dup1"); !ok {
		t.Error("first valid duplicate-inventory item should register")
	}
	if it, ok := r2.spec("ashfen:legacyinert"); !ok || it.Effect != "luck:+2" {
		t.Errorf("legacy inert gear should remain displayable: %+v ok=%v", it, ok)
	}
	if it, ok := r2.spec("ashfen:good"); !ok || it.Effect != "def:+2" || it.Name != "good" {
		t.Errorf("valid item wrong or shadowed by duplicate id: %+v ok=%v", it, ok)
	}

	// >32 entries: only first 32 considered. Replace town also retires
	// the town's previous local scope cleanly.
	many := make([]ItemSpec, 0, maxVillageItems+5)
	for i := 0; i < maxVillageItems+5; i++ {
		many = append(many, ItemSpec{
			ID: "many:item" + string(rune('a'+i%26)) + string(rune('a'+i/26)), Name: "thing", Price: 1,
			Kind: itemKindGear, Effect: "atk:+1",
		})
	}
	r2.replaceTownItems("many", many)
	registered := 0
	r2.mu.RLock()
	for _, it := range r2.local {
		if strings.HasPrefix(it.ID, "many:") {
			registered++
		}
	}
	r2.mu.RUnlock()
	if registered != maxVillageItems {
		t.Fatalf("registry accepted %d local items, want capped %d", registered, maxVillageItems)
	}

	r1.replaceTownItems("ashfen", nil)
	if _, ok := r1.spec("ashfen:emberblade"); ok {
		t.Fatal("replaceTownItems with empty list left stale local item")
	}
	if _, ok := r1.spec("ashfen:tincture"); ok {
		t.Fatal("replaceTownItems left stale local potion")
	}
	if _, ok := r1.spec("potion:dark"); !ok {
		t.Fatal("clearing a town removed a global item")
	}
}

func TestPackPotionsAndUseItemConsistency(t *testing.T) {
	pack := PackPotions()
	if len(pack) != 2 {
		t.Fatalf("PackPotions len = %d, want 2", len(pack))
	}
	if pack[0].ID != "potion:dark" || pack[0].Inv != "dark potions" ||
		pack[1].ID != "draught:mana" || pack[1].Inv != "mana draughts" {
		t.Fatalf("unexpected global pack order: %+v", pack)
	}
	// returned slice is a copy: mutation must not leak into catalog
	pack[0].Name = "tampered"
	pack[0].Inv = "tampered"
	again := PackPotions()
	if again[0].Name != "dark potions" || again[0].Inv != "dark potions" {
		t.Fatalf("PackPotions exposed mutable catalog state: %+v", again)
	}

	reg := newItemRegistry()
	reg.replaceTownItems("ashfen", []ItemSpec{
		{ID: "ashfen:embercask", Name: "ember cask", Desc: "heals", Price: 4,
			Kind: itemKindPotion, Effect: "hp:+50", Inv: "ember casks"},
	})
	potions := reg.potions()
	if len(potions) != 3 || potions[0].ID != pack[0].ID || potions[1].ID != pack[1].ID ||
		potions[2].ID != "ashfen:embercask" {
		t.Fatalf("registry potion order must extend PackPotions order: %+v", potions)
	}

	// nil Inventory is safe
	nilP := &Player{}
	if ev := useItemFrom(nilP, reg, 1); len(ev) == 0 {
		t.Fatal("use with nil Inventory returned no event")
	}

	// local potion heals and consumes only its own Inv key (not globals)
	p := &Player{
		HP: 1, MaxHP: 60, Mana: 2, MaxMana: 10,
		Inventory: map[string]int{"dark potions": 1, "mana draughts": 1, "ember casks": 1},
	}
	ev := useItemFrom(p, reg, 3)
	if len(ev) == 0 {
		t.Fatal("local potion use returned no event")
	}
	if p.HP != 51 {
		t.Fatalf("local hp:+50 potion healed to %d, want 51", p.HP)
	}
	if p.Inventory["ember casks"] != 0 {
		t.Fatalf("local potion wasn't consumed: %+v", p.Inventory)
	}
	if p.Inventory["dark potions"] != 1 {
		t.Fatalf("local potion consumed a global inventory key: %+v", p.Inventory)
	}
	// mana global still works through PackPotions-aligned index 2
	if ev := useItemFrom(p, reg, 2); len(ev) == 0 || p.Mana != 6 {
		t.Fatalf("mana potion use failed: mana=%d ev=%v", p.Mana, ev)
	}
	if p.Inventory["mana draughts"] != 0 {
		t.Fatalf("mana draught wasn't consumed: %+v", p.Inventory)
	}

	// Out-of-range args leave inventory untouched.
	for _, arg := range []int{-1, 0, 4, 99} {
		before := len(p.Inventory)
		if ev := useItemFrom(p, reg, arg); len(ev) == 0 {
			t.Fatalf("arg %d returned no graceful event", arg)
		}
		if len(p.Inventory) != before {
			t.Fatalf("arg %d changed inventory", arg)
		}
	}

	// Unsupported/unknown potion effects are not silently consumed.
	bad := newItemRegistry()
	bad.mu.Lock()
	spec := ItemSpec{ID: "ashfen:weird", Name: "weird brew", Price: 1,
		Kind: itemKindPotion, Effect: "luck:+2", Inv: "weird brews"}
	bad.items[spec.ID] = spec
	bad.local[spec.ID] = spec
	bad.order = append(bad.order, spec.ID)
	bad.mu.Unlock()
	ip := &Player{HP: 5, MaxHP: 20, Inventory: map[string]int{"weird brews": 1}}
	ev = useItemFrom(ip, bad, 3)
	if ip.Inventory["weird brews"] != 1 || ip.HP != 5 {
		t.Fatalf("unknown-effect potion was consumed or applied: hp=%d inv=%+v ev=%v",
			ip.HP, ip.Inventory, ev)
	}
	if len(ev) == 0 || !strings.Contains(ev[0], "inert") {
		t.Fatalf("unknown-effect potion should return inert error event: %v", ev)
	}
}

func TestItemRegistryConcurrentAccessRaceSafe(t *testing.T) {
	reg := newItemRegistry()
	var wg sync.WaitGroup
	start := make(chan struct{})
	for g := 0; g < 8; g++ {
		g := g
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for i := 0; i < 30; i++ {
				_, _ = reg.spec("potion:dark")
				_ = reg.potions()
				_ = reg.shopLines([]string{"potion:dark"})
				if g == 0 {
					reg.replaceTownItems("ashfen", []ItemSpec{{
						ID: "ashfen:ward", Name: "ward", Price: 3,
						Kind: itemKindGear, Effect: "def:+1",
					}})
				}
			}
		}()
	}
	close(start)
	wg.Wait()
}
