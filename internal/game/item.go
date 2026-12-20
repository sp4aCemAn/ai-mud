package game

import (
	"fmt"
	"log/slog"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"weak"
)

// The item registry (slice 5; WP-14: per-Server ownership). ONE shape
// for every item in the game; the global list covers the world's
// evergreen goods, a village row's data.items may declare town-local
// ones (IDs prefix-qualified by the town name — the no-collision rule).
// Wares on any store counter are REFERENCES into a scope, never inline
// effect blobs.
//
// The registry is owned by a Server/worldState (lazily created per
// Server) rather than a package-global map: concurrent servers, worlds
// and tests never share or leak town-local goods. The immutable global
// templates are copied into every new registry.

const (
	// Economy bounds (owner-approved defaults, OA-7/OQ-8).
	maxItemPrice    = 10000
	maxVillageItems = 32
	maxGearEffect   = 5  // atk/def +1..+5
	maxPotionEffect = 50 // hp/mana +1..+50
	itemKindPotion  = "potion"
	itemKindGear    = "gear"
)

// ItemSpec is the canonical item definition.
type ItemSpec struct {
	ID     string `json:"id"` // "potion:dark" | "ashfen:wardmail"
	Name   string `json:"name"`
	Desc   string `json:"desc"`
	Price  int    `json:"price"`
	Kind   string `json:"kind"`   // "potion" (pack-applied) | "gear" (immediate)
	Effect string `json:"effect"` // "stat:+n" — resolved for gear buys
	Inv    string `json:"inv"`    // the pack's inventory key (potions)
}

// globalItemSpecs returns fresh copies of the immutable global catalog
// templates: the wander store's stock and the fallback for unknown
// counters (the four Old Marren goods). IDs stable — the display entries
// are materialized into ShopItem lines. Returning a new slice each call
// keeps every registry independent (no package-global mutable map).
func globalItemSpecs() []ItemSpec {
	return []ItemSpec{
		{ID: "potion:dark", Name: "dark potions", Desc: "mends 8 health", Price: 12,
			Kind: itemKindPotion, Effect: "hp:+8", Inv: "dark potions"},
		{ID: "draught:mana", Name: "mana draughts", Desc: "eases 4 mana", Price: 10,
			Kind: itemKindPotion, Effect: "mana:+4", Inv: "mana draughts"},
		{ID: "sword:blackiron", Name: "black iron sword", Desc: "+2 to every slash", Price: 40,
			Kind: itemKindGear, Effect: "atk:+2"},
		{ID: "shroud:ursa", Name: "ursa shroud", Desc: "+1 beats off a blow", Price: 35,
			Kind: itemKindGear, Effect: "def:+1"},
	}
}

// ItemRegistry is the per-Server item catalog: globals seeded plus the
// town-local goods resolved from authored village rows. Its methods are
// safe for concurrent use (the registry is guarded independently of the
// server's player lock so concurrent server creation/reads never race).
type ItemRegistry struct {
	mu    sync.RWMutex
	items map[string]ItemSpec // all resolvable refs (global + local)
	local map[string]ItemSpec // town-local entries only (for reset/replace)
	order []string            // local ids in registration order (stable indices)
}

// newItemRegistry builds an isolated registry seeded with copies of the
// immutable global templates.
func newItemRegistry() *ItemRegistry {
	r := &ItemRegistry{
		items: make(map[string]ItemSpec, len(globalItemSpecs())),
		local: make(map[string]ItemSpec),
	}
	for _, it := range globalItemSpecs() {
		r.items[it.ID] = it
	}
	return r
}

// itemRegistry returns the Server's item catalog, creating it lazily so
// every constructor path (NewServer and NewServerWorld) gets an isolated
// per-server scope without touching shared package state.
func (s *Server) itemRegistry() *ItemRegistry {
	if s == nil {
		return newItemRegistry()
	}
	s.itemsOnce.Do(func() {
		s.items = newItemRegistry()
	})
	return s.items
}

// spec resolves one ref against the registry. Town-local items are
// registered into this server's registry by buildTownWith BEFORE any
// counter builds — the namespace rule (global vs "<town>:" prefixes)
// plus the collision guard guarantees no shadowing.
func (r *ItemRegistry) spec(ref string) (ItemSpec, bool) {
	if r == nil {
		return ItemSpec{}, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	it, ok := r.items[ref]
	return it, ok
}

// knownItem reports whether a ref resolves in this registry — used by
// buildTown to skip unknown authored refs (a GM typo must never block a
// town) and by the local-item validator.
func (r *ItemRegistry) knownItem(ref string) bool {
	_, ok := r.spec(ref)
	return ok
}

// shopLines materializes registry refs into the counter's display lines
// (skip-and-warn is the caller's policy; unknown refs never land). The
// returned slice is freshly allocated, never shared registry storage.
func (r *ItemRegistry) shopLines(refs []string) []ShopItem {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	lines := make([]ShopItem, 0, len(refs))
	for _, ref := range refs {
		it, ok := r.items[ref]
		if !ok {
			continue
		}
		lines = append(lines, ShopItem{Name: it.Name, Desc: it.Desc, Price: it.Price, Ref: it.ID})
	}
	return lines
}

// potions returns the pack's potion order for this registry: globals
// first (in fixed PackPotions order) then town-local potions in
// registration order (stable indices as new towns append). Returns
// copies, never registry storage.
func (r *ItemRegistry) potions() []ItemSpec {
	out := make([]ItemSpec, 0, len(globalItemSpecs()))
	for _, it := range globalItemSpecs() {
		if it.Kind == itemKindPotion {
			out = append(out, it)
		}
	}
	if r == nil {
		return out
	}
	r.mu.RLock()
	for _, id := range r.order {
		if it, ok := r.local[id]; ok && it.Kind == itemKindPotion {
			out = append(out, it)
		}
	}
	r.mu.RUnlock()
	return out
}

// clearTownItems retires every town-local item namespace-qualified by
// town (used when a village row is refreshed or removed). Global items
// are never touched.
func (r *ItemRegistry) clearTownItems(town string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.clearTownLocked(town)
}

func (r *ItemRegistry) clearTownLocked(town string) {
	if town == "" {
		return
	}
	prefix := town + ":"
	for id := range r.local {
		if strings.HasPrefix(id, prefix) {
			delete(r.items, id)
			delete(r.local, id)
		}
	}
	kept := r.order[:0]
	for _, id := range r.order {
		if !strings.HasPrefix(id, prefix) {
			kept = append(kept, id)
		}
	}
	r.order = kept
}

// replaceTownItems resets this town's local goods and registers the
// authored payload entries that survive read-path validation. Tool-write
// validation rejects malformed rows; persisted/legacy rows reach here
// without that gate, so invalid entries are logged and skipped instead of
// crashing or shadowing globals. Unknown-stat gear effects are kept as
// inert counter entries because Store.buyFrom refuses/refunds unsupported
// effects (legacy authored-shape compatibility).
func (r *ItemRegistry) replaceTownItems(town string, raw []ItemSpec) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.clearTownLocked(town)

	if len(raw) > maxVillageItems {
		slog.Warn("village item list over limit; extra entries ignored",
			"town", town, "items", len(raw), "max", maxVillageItems)
		raw = raw[:maxVillageItems]
	}
	// Inventory keys already claimed by global potions or other towns'
	// local potions cannot be reused (cross-item inventory confusion).
	seenInv := make(map[string]bool)
	for _, it := range globalItemSpecs() {
		if it.Kind == itemKindPotion && it.Inv != "" {
			seenInv[it.Inv] = true
		}
	}
	for _, it := range r.local {
		if it.Kind == itemKindPotion && it.Inv != "" {
			seenInv[it.Inv] = true
		}
	}

	for _, it := range raw {
		if _, exists := r.items[it.ID]; exists {
			slog.Warn("village item skipped on load: duplicate id", "town", town, "id", it.ID)
			continue
		}
		spec, inert, err := sanitizeItemForRead(town, it)
		if err != nil {
			slog.Warn("village item skipped on load", "town", town, "id", it.ID, "err", err)
			continue
		}
		if spec.Kind == itemKindPotion {
			if seenInv[spec.Inv] {
				slog.Warn("village item skipped on load: duplicate inventory key",
					"town", town, "id", spec.ID, "inv", spec.Inv)
				continue
			}
			seenInv[spec.Inv] = true
		}
		if inert {
			slog.Warn("village item has unsupported gear effect; kept inert",
				"town", town, "id", spec.ID, "effect", spec.Effect)
		}
		r.items[spec.ID] = spec
		r.local[spec.ID] = spec
		r.order = append(r.order, spec.ID)
	}
}

// isLocalItemID holds the no-collision shape for town-scoped goods:
// "<town>:<thing>". The town prefix comes from the row's own name.
func isLocalItemID(town, id string) bool {
	if town == "" || id == "" {
		return false
	}
	p := town + ":"
	return len(id) > len(p) && id[:len(p)] == p
}

// parseEffect parses the strict "stat:+n" effect shape (positive integer
// with an explicit '+'). Returns ok=false for malformed, zero, negative
// or trailing-sign forms.
func parseEffect(effect string) (stat string, n int, ok bool) {
	i := strings.IndexByte(effect, ':')
	if i <= 0 {
		return "", 0, false
	}
	stat, num := effect[:i], effect[i+1:]
	if stat == "" || num == "" || num[0] != '+' {
		return "", 0, false
	}
	digits := num[1:]
	if digits == "" {
		return "", 0, false
	}
	for _, r := range digits {
		if r < '0' || r > '9' {
			return "", 0, false
		}
	}
	if len(digits) > 1 && digits[0] == '0' {
		return "", 0, false // reject non-canonical leading zeros
	}
	n, err := strconv.Atoi(digits)
	if err != nil || n <= 0 {
		return "", 0, false
	}
	return stat, n, true
}

// validGearEffect reports whether effect is an allowed immediate gear
// stat bonus (atk/def +1..+5).
func validGearEffect(effect string) bool {
	stat, n, ok := parseEffect(effect)
	if !ok {
		return false
	}
	switch stat {
	case "atk", "def":
		return n >= 1 && n <= maxGearEffect
	}
	return false
}

// validPotionEffect reports whether effect is an allowed pack-applied
// potion effect (hp/mana +1..+50).
func validPotionEffect(effect string) bool {
	stat, n, ok := parseEffect(effect)
	if !ok {
		return false
	}
	switch stat {
	case "hp", "mana":
		return n >= 1 && n <= maxPotionEffect
	}
	return false
}

// unknownStatGearEffect reports an effect with a syntactically valid
// "stat:+n" shape whose stat is not a gear stat (legacy authored rows).
// Such goods stay displayable/inert: buyFrom refuses and never applies or
// keeps coin, preserving the old "beyond this counter's smith" voice.
func unknownStatGearEffect(effect string) bool {
	stat, _, ok := parseEffect(effect)
	if !ok {
		return false
	}
	return stat != "atk" && stat != "def"
}

// validateVillageItemSpec is the strict tool-write validator for one
// village data.items entry (WP-04 text checks retained + WP-14 economy
// bounds/effect whitelist/inventory-key rules).
func validateVillageItemSpec(town string, it ItemSpec) error {
	if !isLocalItemID(town, it.ID) {
		return fmt.Errorf("local item %q must be namespaced as %s:<thing>", it.ID, town)
	}
	if err := validateDisplayText("item id", it.ID, displayTextMaxRunes, true); err != nil {
		return fmt.Errorf("local item %q: %w", it.ID, err)
	}
	if err := validateDisplayText("item name", it.Name, displayTextMaxRunes, true); err != nil {
		return fmt.Errorf("local item %q: %w", it.ID, err)
	}
	if err := validateDisplayText("item description", it.Desc, displayTextMaxRunes, false); err != nil {
		return fmt.Errorf("local item %q: %w", it.ID, err)
	}
	for _, g := range globalItemSpecs() {
		if g.ID == it.ID {
			return fmt.Errorf("local item %q collides with a global item id", it.ID)
		}
	}
	if it.Price < 0 || it.Price > maxItemPrice {
		return fmt.Errorf("local item %q price %d out of range [0,%d]", it.ID, it.Price, maxItemPrice)
	}
	switch it.Kind {
	case itemKindPotion:
		if !validPotionEffect(it.Effect) {
			return fmt.Errorf("local item %q has invalid potion effect %q", it.ID, it.Effect)
		}
		if it.Inv == "" {
			return fmt.Errorf("local item %q potion requires an inventory key", it.ID)
		}
		if err := validateDisplayText("item inventory key", it.Inv, displayNameMaxRunes, true); err != nil {
			return fmt.Errorf("local item %q: %w", it.ID, err)
		}
	case itemKindGear:
		if !validGearEffect(it.Effect) {
			return fmt.Errorf("local item %q has invalid gear effect %q", it.ID, it.Effect)
		}
		if it.Inv != "" {
			return fmt.Errorf("local item %q gear must not declare an inventory key", it.ID)
		}
	default:
		return fmt.Errorf("local item %q has unknown kind %q", it.ID, it.Kind)
	}
	return nil
}

// globalPotionInvKey reports whether inv is reserved by a global potion
// (local goods may not reuse it or inventories would merge/confuse).
func globalPotionInvKey(inv string) bool {
	for _, g := range globalItemSpecs() {
		if g.Kind == itemKindPotion && g.Inv == inv {
			return true
		}
	}
	return false
}

// sanitizeItemForRead validates a persisted/authored local item without
// the tool gate. Structural/security/economy-bounds violations are
// rejected (caller logs and skips); safe text and stats are normalized.
// Unknown-stat gear effects are returned inert=true so the counter still
// refuses the purchase rather than silently dropping a legacy ware.
func sanitizeItemForRead(town string, it ItemSpec) (spec ItemSpec, inert bool, err error) {
	if !isLocalItemID(town, it.ID) {
		return ItemSpec{}, false, fmt.Errorf("id must be namespaced as %s:<thing>", town)
	}
	for _, g := range globalItemSpecs() {
		if g.ID == it.ID {
			return ItemSpec{}, false, fmt.Errorf("id collides with global item")
		}
	}
	if err := validateDisplayText("item id", it.ID, displayTextMaxRunes, true); err != nil {
		return ItemSpec{}, false, err
	}
	if err := validateDisplayText("item name", it.Name, displayTextMaxRunes, true); err != nil {
		return ItemSpec{}, false, err
	}
	if err := validateDisplayText("item description", it.Desc, displayTextMaxRunes, false); err != nil {
		return ItemSpec{}, false, err
	}
	if it.Price < 0 || it.Price > maxItemPrice {
		return ItemSpec{}, false, fmt.Errorf("price %d out of range [0,%d]", it.Price, maxItemPrice)
	}
	spec = it
	switch it.Kind {
	case itemKindPotion:
		if !validPotionEffect(it.Effect) {
			return ItemSpec{}, false, fmt.Errorf("invalid potion effect %q", it.Effect)
		}
		if it.Inv == "" {
			return ItemSpec{}, false, fmt.Errorf("potion missing inventory key")
		}
		if err := validateDisplayText("item inventory key", it.Inv, displayNameMaxRunes, true); err != nil {
			return ItemSpec{}, false, err
		}
	case itemKindGear:
		spec.Inv = "" // gear has no inventory shape
		if validGearEffect(it.Effect) {
			break
		}
		if unknownStatGearEffect(it.Effect) {
			inert = true
			break
		}
		return ItemSpec{}, false, fmt.Errorf("invalid gear effect %q", it.Effect)
	default:
		return ItemSpec{}, false, fmt.Errorf("unknown kind %q", it.Kind)
	}
	spec.Name = strings.Join(strings.Fields(spec.Name), " ")
	return spec, inert, nil
}

// applyEffect mutates the player by one gear spec effect ("stat:+n");
// gear effects land immediately (potions carry their effect onto
// useItem instead). Only bounded atk/def +1..+5 effects apply. Returns
// the resolved effect string, "" when unsupported/out-of-bounds.
func applyEffect(p *Player, effect string) string {
	if p == nil || !validGearEffect(effect) {
		return ""
	}
	stat, n, _ := parseEffect(effect)
	switch stat {
	case "atk":
		p.Atk += n
	case "def":
		p.Def += n
	default:
		return ""
	}
	return effect
}

// playerRegistries binds a live *Player to the per-Server registry that
// sold them town-local goods, so the package-level useItem(p, arg) path
// called from Command resolves the same scope as the counter. Weak keys
// plus runtime cleanup mean disposed players never leak registries or
// create cross-server catalog visibility.
var playerRegistries sync.Map // map[weak.Pointer[Player]]*ItemRegistry

func bindPlayerRegistry(p *Player, reg *ItemRegistry) {
	if p == nil || reg == nil {
		return
	}
	key := weak.Make(p)
	if _, loaded := playerRegistries.LoadOrStore(key, reg); loaded {
		playerRegistries.Store(key, reg)
		return
	}
	runtime.AddCleanup(p, func(k weak.Pointer[Player]) {
		playerRegistries.Delete(k)
	}, key)
}

func registryForPlayer(p *Player) *ItemRegistry {
	if p == nil {
		return nil
	}
	if v, ok := playerRegistries.Load(weak.Make(p)); ok {
		if reg, _ := v.(*ItemRegistry); reg != nil {
			return reg
		}
	}
	return nil
}
