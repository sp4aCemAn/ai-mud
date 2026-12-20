package game

import (
	"fmt"
	"strings"
)

// Shop is the UI-facing alias (Result.Shop keeps its name).
type Shop = Store

// The store (slice 5). ONE shape and ONE shared buy path serves both
// entrances: the wander merchant's cart and a town's storekeeper.
// Sessions are keyed by the STORE (public areas — many players browse
// the same counter at once; buys are per-player), each player holds
// one browsing ref at a time.

// ShopItem is one row on the store overlay; Ref resolves the registry.
type ShopItem struct {
	Name  string // what it is
	Desc  string // what it does
	Price int    // in coin
	Ref   string // the ItemSpec id ("potion:dark" | "ashfen:wardmail")
}

// Store is the UI-facing store snapshot (renamed from the old
// per-player machinery; the wander store is just one instance).
type Store struct {
	Keeper string     // vendor name for the dialog line
	Town   string     // "" = the wander cart
	Pitch  string     // the vendor's dialog line (authored flavor)
	Lines  []ShopItem // [1..n] buyables

	// items is the per-Server catalog this counter resolves refs against
	// (nil for the package-level wander cart: globals resolve from a
	// fresh immutable default scope or the buyer's bound scope).
	items *ItemRegistry
}

// merchantName — the wander peddler.
const merchantName = "Old Marren"

// wanderStoreKey and townStoreKey are the session keys. Stores are
// public: bumping the same counter from different fingerprints mounts
// the SAME Store session.
const wanderStoreKey = "wander:" + merchantName

func townStoreKey(townID int64, keeper string) string {
	return fmt.Sprintf("town:%d:%s", townID, keeper)
}

// wanderStore builds the peddler's cart from the immutable global
// templates — the same goods the old hardcoded table listed, by ref.
// No mutable package-global catalog is touched.
func wanderStore() *Store {
	return &Store{
		Keeper: merchantName,
		Pitch:  "Cold night for wandering... coin buys warmth.",
		Lines:  newItemRegistry().shopLines([]string{"potion:dark", "draught:mana", "sword:blackiron", "shroud:ursa"}),
	}
}

// newMerchant places the wander vendor on a main-region tile not too
// near spawn — reachable, and never on top of an enemy dot.
func newMerchant(w *worldState, sx, sy int) Dot {
	x, y := w.pickRegionSpot(sx, sy, 3)
	return Dot{X: x, Y: y, Kind: "npc", Count: 1, Name: merchantName}
}

// shopDisplay renders the vendor's opening line. The purse is the
// player's (per-player decor over the SHARED store).
func (sh *Store) pitchFor(p *Player) *Shop {
	if sh == nil {
		return nil
	}
	cp := *sh
	if sh.Lines != nil {
		// own the slice: a returned pitch mirror must never alias the
		// shared counter's Lines
		cp.Lines = make([]ShopItem, len(sh.Lines))
		copy(cp.Lines, sh.Lines)
	}
	if p != nil {
		cp.Pitch = fmt.Sprintf("%s (you carry %dc)", sh.Pitch, p.Coins)
	}
	return &cp
}

// buy resolves one purchase off a counter: registry-ref semantics, the
// shared vocabulary on failure (the headline voice is the counter's
// KEEPER, never a dead end). Assumes the caller holds the players lock.
func (sh *Store) buyFrom(w *worldState, p *Player, item int) []string {
	if sh == nil {
		return []string{"no counter is open to buy from."}
	}
	if p == nil {
		return []string{fmt.Sprintf("%s glances around: \"no one is at the counter.\"", sh.Keeper)}
	}
	if item < 1 || item > len(sh.Lines) {
		return []string{fmt.Sprintf("%s glances around: \"that shelf is empty.\"", sh.Keeper)}
	}
	ware := sh.Lines[item-1]
	reg := sh.items
	if reg == nil {
		reg = registryForPlayer(p)
	}
	if reg == nil {
		reg = newItemRegistry()
	}
	spec, ok := reg.spec(ware.Ref)
	if !ok || spec.Kind != itemKindPotion && spec.Kind != itemKindGear {
		return []string{fmt.Sprintf("%s squints at the shelf: \"restock incoming.\"",
			sh.Keeper)}
	}
	// Never mint coin through a negative/malformed price (either the
	// display line or the authoritative spec). Zero-price goods remain
	// valid per the approved [0, 10000] range.
	if ware.Price < 0 || spec.Price < 0 {
		return []string{fmt.Sprintf("%s squints at the shelf: \"restock incoming.\"",
			sh.Keeper)}
	}
	price := ware.Price
	if p.Coins < price {
		return []string{fmt.Sprintf("%s squints at your purse: \"not enough coin.\"", sh.Keeper)}
	}

	switch spec.Kind {
	case itemKindPotion:
		if !validPotionEffect(spec.Effect) || spec.Inv == "" {
			// unusable authored effect: never silently take the coin
			return []string{fmt.Sprintf("%s studies the %s: \"that %s is beyond this counter's smith.\"",
				sh.Keeper, spec.Name, spec.Name)}
		}
		// Bind the buyer to this counter's registry so the package-level
		// use path resolves local potions from the same per-Server scope.
		if sh.items != nil {
			bindPlayerRegistry(p, sh.items)
		}
		p.Coins -= price
		if p.Inventory == nil {
			p.Inventory = make(map[string]int)
		}
		p.Inventory[spec.Inv]++
		return []string{fmt.Sprintf("%s wraps %s in cloth. Use it from the pack [i].",
			sh.Keeper, spec.Name)}
	case itemKindGear:
		if !validGearEffect(spec.Effect) {
			// an authored effect the registry can't carry: never silently
			// absorb the coin for gear that does nothing
			return []string{fmt.Sprintf("%s studies the %s: \"that %s is beyond this counter's smith.\"",
				sh.Keeper, spec.Name, spec.Name)}
		}
		p.Coins -= price
		eff := applyEffect(p, spec.Effect)
		if eff == "" {
			// defensive refund path (applyEffect re-checks bounds)
			p.Coins += price
			return []string{fmt.Sprintf("%s studies the %s: \"that %s is beyond this counter's smith.\"",
				sh.Keeper, spec.Name, spec.Name)}
		}
		noun, verb := "attack", "hands over"
		if strings.HasPrefix(eff, "def") {
			noun, verb = "defence", "swings"
		}
		return []string{fmt.Sprintf("%s %s the %s (+%s %s).",
			sh.Keeper, verb, spec.Name, strings.TrimPrefix(strings.TrimPrefix(eff, "atk:"), "def:"), noun)}
	}
	return []string{fmt.Sprintf("%s squints at the shelf: \"restock incoming.\"", sh.Keeper)}
}

// PackPotions is the pack's potion order for the global templates —
// globals first in this fixed order (the per-Server registry preserves
// this prefix and appends town-local potions after it). The returned
// slice is a fresh copy; callers cannot mutate catalog state.
func PackPotions() []ItemSpec {
	var out []ItemSpec
	for _, it := range globalItemSpecs() {
		if it.Kind == itemKindPotion {
			out = append(out, it)
		}
	}
	return out
}

// useItem applies pack items: arg indexes the buyer's registry potion
// order (globals first — aligned with PackPotions — then town-local
// potions sorted by id). Unsupported/unknown effects never silently
// consume the item: they return an error-style event and leave the pack
// unchanged. A nil Inventory is safe.
func useItem(p *Player, arg int) []string {
	reg := registryForPlayer(p)
	if reg == nil {
		reg = newItemRegistry()
	}
	return useItemFrom(p, reg, arg)
}

// useItemFrom is the registry-explicit use path (also exercised directly
// by tests without needing a live server binding).
func useItemFrom(p *Player, reg *ItemRegistry, arg int) []string {
	if p == nil {
		return []string{"nothing like that in the pack"}
	}
	if reg == nil {
		reg = newItemRegistry()
	}
	potions := reg.potions()
	if arg < 1 || arg > len(potions) {
		return []string{"nothing like that in the pack"}
	}
	spec := potions[arg-1]
	if spec.Kind != itemKindPotion || spec.Inv == "" {
		return []string{"nothing like that in the pack"}
	}
	if p.Inventory == nil || p.Inventory[spec.Inv] < 1 {
		return []string{fmt.Sprintf("no %s in the pack", spec.Name)}
	}
	stat, n, ok := parseEffect(spec.Effect)
	if !ok || (stat != "hp" && stat != "mana") || n < 1 || n > maxPotionEffect {
		return []string{fmt.Sprintf("the %s is inert — it stays in the pack", spec.Name)}
	}
	p.Inventory[spec.Inv]--
	switch stat {
	case "hp":
		p.HP = min(p.HP+n, p.MaxHP)
		return []string{"the potion is bitter — wounds close (hp restored)"}
	case "mana":
		p.Mana = min(p.Mana+n, p.MaxMana)
		return []string{"the draught blurs the air — mana flows back"}
	}
	return []string{fmt.Sprintf("the %s is inert — it stays in the pack", spec.Name)}
}
