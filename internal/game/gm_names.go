package game

import (
	"encoding/json"
	"fmt"
	"log/slog"
)

// The GM's frontier-raising kit: default village rosters and band-name
// flavor for the mediator verbs — the model invents the NAME/WHAT, the
// rails own the roster/economy shapes (the AI never invents a tradeable
// world record wholesale; it seeds the mood).
//
// Pools are returned fresh from functions (never mutable package
// slices) and selection is deterministic: no wall-clock/time-seeded
// randomness, so two servers with the same seed and script raise the
// same bands and village rosters.

func gmBandNamePool() []string {
	return []string{
		"the ash-shanties", "border ghouls", "the pale hoof",
		"moor-slipping wights", "tin district poachers",
		"the long-house hulks", "farmer's-avid", "the gutter lantern",
	}
}

// gmKeeperNamePool/gmVendorNamePool/gmVillagerNamePool: village folk —
// a keeper, a storekeep, a villager rotate through the pools so two
// GM-villages never feel cloned.
func gmKeeperNamePool() []string {
	return []string{"Marda the keeper", "Osric by the fire", "Hulda"}
}

func gmVendorNamePool() []string {
	return []string{"Vex", "Wex", "Fenwick the counter", "Brin the stocktaker"}
}

func gmVillagerNamePool() []string {
	return []string{"Pell", "Rosie", "Dunna", "Old Thom"}
}

// gmMix64 is a splitmix64-style integer mixer: deterministic across
// runs/platforms and independent of package-global state.
func gmMix64(x uint64) uint64 {
	x += 0x9e3779b97f4a7c15
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	return x ^ (x >> 31)
}

// pickNameSeed deterministically picks one pool entry from a caller-
// supplied selector; empty pools fall back to the fixed name "Sable".
func pickNameSeed(names []string, selector uint64) string {
	if len(names) == 0 {
		return "Sable"
	}
	return names[int(gmMix64(selector)%uint64(len(names)))]
}

// pickName is the deterministic no-selector compatibility helper (same
// pool in → same name out; empty pool → "Sable").
func pickName(names []string) string {
	return pickNameSeed(names, 0)
}

// gmSelectorLocked derives a deterministic per-call selector from world
// state (seed + render version + enemy counter), all guarded by
// playersMu. Assumes playersMu is held.
func gmSelectorLocked(w *worldState) uint64 {
	if w == nil {
		return 0
	}
	return gmMix64(uint64(w.seed) ^ (uint64(w.version) * 0x9e3779b97f4a7c15) ^
		(uint64(w.nextEnemyID) * 0xbf58476d1ce4e5b9))
}

// gmSelector snapshots the deterministic selector under playersMu.
func (s *Server) gmSelector() uint64 {
	s.playersMu.Lock()
	defer s.playersMu.Unlock()
	return gmSelectorLocked(s.state)
}

// villageNPC / villagePayload are the JSON shapes defaultVillagePayload
// marshals with the standard library (not fmt %q): quotes, backslashes
// and control characters are escaped by encoding/json.
type gmVillageNPC struct {
	Type  string   `json:"type"`
	Name  string   `json:"name"`
	X     int      `json:"x"`
	Y     int      `json:"y"`
	Wares []string `json:"wares,omitempty"`
}

type gmVillagePayload struct {
	NPCs []gmVillageNPC `json:"npcs"`
}

// defaultVillageWares returns the registry refs the default storekeep
// stocks, filtered through the per-Server global item templates so the
// roster stays valid as the WP-14 catalog evolves (unknown refs are
// dropped rather than emitted as broken wares).
func defaultVillageWares() []string {
	reg := newItemRegistry()
	refs := []string{"potion:dark", "draught:mana"}
	out := make([]string, 0, len(refs))
	for _, ref := range refs {
		if reg.knownItem(ref) {
			out = append(out, ref)
		}
	}
	return out
}

// marshalVillagePayload encodes a village roster with encoding/json and
// surfaces any encoder error to the caller.
func marshalVillagePayload(p gmVillagePayload) (json.RawMessage, error) {
	b, err := json.Marshal(p)
	if err != nil {
		return nil, fmt.Errorf("marshal village payload: %w", err)
	}
	return json.RawMessage(b), nil
}

// buildDefaultVillagePayload builds one authored village with a REAL
// roster: the storekeeper sells the global catalog (registry refs since
// slice 5), the innkeep takes the stay, the villager talks (the canned
// pool resolves). The selector deterministically rotates names; the
// caller handles the (practically impossible) encoder error.
func buildDefaultVillagePayload(selector uint64) (json.RawMessage, error) {
	keeper := pickNameSeed(gmKeeperNamePool(), selector^0x1111111111111111)
	vendor := pickNameSeed(gmVendorNamePool(), selector^0x2222222222222222)
	villager := pickNameSeed(gmVillagerNamePool(), selector^0x3333333333333333)
	payload := gmVillagePayload{NPCs: []gmVillageNPC{
		{Type: "innkeep", Name: keeper, X: 3, Y: 2},
		{Type: "storekeep", Name: vendor, X: 4, Y: 3, Wares: defaultVillageWares()},
		{Type: "villager", Name: villager, X: 6, Y: 3},
	}}
	return marshalVillagePayload(payload)
}

// defaultVillagePayload is the deterministic, no-server-selector wrapper
// used by callers/tests without a live world; it logs and falls back to
// a valid empty roster shell if encoding ever fails.
func defaultVillagePayload() json.RawMessage {
	p, err := buildDefaultVillagePayload(0)
	if err != nil {
		slog.Warn("default village payload encode failed", "err", err)
		return json.RawMessage(`{"npcs":[]}`)
	}
	return p
}
