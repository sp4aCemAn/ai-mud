package game

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/sp4aceman/ai-mud/internal/storage"
)

// Part 3 tool surface: place/edit/remove verbs wired to world_objects.
// The game never opens SQL — the AI game master calls these verbs,
// each of which writes the authored row through WorldStore AND applies
// the change to the live world. With no store attached (memory mode,
// unit tests) the verbs stay in-memory only.

// WorldStore is the persistence half the tools need. *storage.Relational
// satisfies it; a fake covers the tests.
type WorldStore interface {
	UpsertObject(ctx context.Context, o *storage.WorldObject) error
	DeleteObject(ctx context.Context, objectID int64) error
}

// AttachWorldStore wires tool persistence: worldID is the persisted
// worlds row the live world was loaded from (0 = seed-env flow, where
// tool calls stay live-only). The swap is guarded by playersMu; tool
// verbs snapshot wstore/loaded while holding that lock and perform the
// actual storage I/O after releasing it.
func (s *Server) AttachWorldStore(store WorldStore, worldID int64) {
	s.playersMu.Lock()
	defer s.playersMu.Unlock()
	s.wstore = store
	if s.loaded != nil {
		s.loaded.ID = worldID
	}
	slog.Info("tool persistence attached", "worldID", worldID)
}

// ObjectSpec is one tool-authored placement.
type ObjectSpec struct {
	Kind   string          `json:"kind"` // village | faction | npc_group | enemy_group | merchant | edit
	Name   string          `json:"name"`
	X      *int            `json:"x,omitempty"` // anchor; nil = a region spot (or n/a for edits)
	Y      *int            `json:"y,omitempty"`
	Radius int             `json:"radius,omitempty"` // footprint hint, stored for later parts
	Tiles  json.RawMessage `json:"tiles,omitempty"`  // building/road/zone glyphs (and edit deltas)
	Data   json.RawMessage `json:"data,omitempty"`   // kind payload
}

// ObjectSummary is the placement readback: what landed, where.
type ObjectSummary struct {
	ID     int64  `json:"id"`
	Kind   string `json:"kind"`
	Name   string `json:"name"`
	X      int    `json:"x"`
	Y      int    `json:"y"`
	Radius int    `json:"radius"`
}

// ObjectPatch is an update_object body: nil fields stay as authored.
type ObjectPatch struct {
	Name   *string          `json:"name,omitempty"`
	Radius *int             `json:"radius,omitempty"`
	Tiles  *json.RawMessage `json:"tiles,omitempty"`
	Data   *json.RawMessage `json:"data,omitempty"`
}

// TerrainEditSpec patches walkable glyphs post-regen (kind=edit row).
type TerrainEditSpec struct {
	Name   string // label, e.g. "road south"
	Tiles  []TileEdit
	Radius int
}

// TileEdit writes one glyph at one tile.
type TileEdit struct {
	X int    `json:"x"`
	Y int    `json:"y"`
	G string `json:"g"`
}

// validateVillageData enforces the no-collision namespace rule at
// tool-write time: every data.items entry's ID must be namespaced by
// the row's own town name ("<town>:<thing>"). Rejected rows never
// reach buildTown, so nothing can shadow at read time. It also rejects
// unsafe/over-long authored text in items, NPC names, talk lines and
// quest specs (controls, ESC/ANSI/OSC, invalid UTF-8, empty names),
// caps/dedupes the NPC roster (maxTownNPCs), and enforces quest numeric
// bounds/objective whitelist consistently with runtime grantQuest.
func validateVillageData(name string, payload json.RawMessage) error {
	var d struct {
		Items []ItemSpec `json:"items"`
		NPCs  []struct {
			Type  string     `json:"type"`
			Name  string     `json:"name"`
			Convo []TalkLine `json:"convo"`
		} `json:"npcs"`
	}
	if err := json.Unmarshal(payload, &d); err != nil {
		return fmt.Errorf("village data is malformed: %w", err)
	}
	if len(d.Items) > maxVillageItems {
		return fmt.Errorf("village has too many items (%d; max %d)", len(d.Items), maxVillageItems)
	}
	seenIDs := make(map[string]bool, len(d.Items))
	seenInv := make(map[string]bool, len(d.Items))
	for _, it := range d.Items {
		if err := validateVillageItemSpec(name, it); err != nil {
			return err
		}
		if seenIDs[it.ID] {
			return fmt.Errorf("duplicate local item id %q", it.ID)
		}
		seenIDs[it.ID] = true
		if it.Kind == itemKindPotion {
			if seenInv[it.Inv] || globalPotionInvKey(it.Inv) {
				return fmt.Errorf("local item %q inventory key %q collides with another potion", it.ID, it.Inv)
			}
			seenInv[it.Inv] = true
		}
	}
	if len(d.NPCs) > maxTownNPCs {
		return fmt.Errorf("village has too many npcs (%d; max %d)", len(d.NPCs), maxTownNPCs)
	}
	seenNPC := make(map[string]bool, len(d.NPCs))
	for _, npc := range d.NPCs {
		npcName, err := sanitizeDisplayName(npc.Name, displayNameMaxRunes)
		if err != nil {
			return fmt.Errorf("npc name: %w", err)
		}
		if seenNPC[npcName] {
			return fmt.Errorf("duplicate npc name %q", npcName)
		}
		seenNPC[npcName] = true
		if err := validateDisplayText("npc type", npc.Type, displayNameMaxRunes, false); err != nil {
			return err
		}
		for i, line := range npc.Convo {
			if err := validateDisplayText("convo text", line.Text, displayTextMaxRunes, true); err != nil {
				return fmt.Errorf("npc %q convo line %d: %w", npc.Name, i, err)
			}
			if line.Quest != nil {
				if err := validateQuestText(*line.Quest); err != nil {
					return fmt.Errorf("npc %q convo line %d quest: %w", npc.Name, i, err)
				}
			}
		}
	}
	return nil
}

// validateQuestText rejects unsafe/empty/over-long quest fields at
// tool-write time and enforces the same bounds as runtime grantQuest:
// objective whitelist ("kill" only), count 1..maxQuestCount, rewards
// 0..maxQuestReward each (negative rewards rejected).
func validateQuestText(q QuestSpec) error {
	if err := validateDisplayText("quest title", q.Title, displayTextMaxRunes, true); err != nil {
		return err
	}
	if err := validateDisplayText("quest objective", q.Objective, displayTextMaxRunes, true); err != nil {
		return err
	}
	objective := strings.Join(strings.Fields(q.Objective), " ")
	if objective != "kill" {
		return fmt.Errorf("quest objective %q is not supported (want \"kill\")", objective)
	}
	if q.Count < 1 || q.Count > maxQuestCount {
		return fmt.Errorf("quest count out of range [1,%d]", maxQuestCount)
	}
	if q.RewardCoins < 0 || q.RewardCoins > maxQuestReward {
		return fmt.Errorf("quest reward_coins out of range [0,%d]", maxQuestReward)
	}
	if q.RewardXP < 0 || q.RewardXP > maxQuestReward {
		return fmt.Errorf("quest reward_xp out of range [0,%d]", maxQuestReward)
	}
	return validateDisplayText("quest target", q.Target, displayNameMaxRunes, true)
}

// cleanObjectName validates/normalizes an authored placement label.
// Edit rows carry an optional free label; all other kinds require a
// non-empty, control-free, bounded display name.
func cleanObjectName(kind, name string) (string, error) {
	if kind == storage.ObjectEdit && strings.TrimSpace(name) == "" {
		return "", nil
	}
	return sanitizeDisplayName(name, displayNameMaxRunes)
}

// validateTerrainTiles validates an edit row's tile deltas: a non-empty
// bounded list, each glyph exactly one safe non-control rune.
func validateTerrainTiles(raw json.RawMessage) error {
	var deltas []struct {
		X int    `json:"x"`
		Y int    `json:"y"`
		G string `json:"g"`
	}
	if err := json.Unmarshal(raw, &deltas); err != nil {
		return fmt.Errorf("edit tiles are malformed: %w", err)
	}
	if len(deltas) == 0 {
		return errors.New("edit needs tiles ({x,y,g} deltas)")
	}
	if len(deltas) > maxTerrainEditTiles {
		return fmt.Errorf("too many terrain edits (max %d)", maxTerrainEditTiles)
	}
	for i, d := range deltas {
		if !utf8.ValidString(d.G) {
			return fmt.Errorf("tile edit %d glyph is not valid UTF-8", i)
		}
		glyph := []rune(d.G)
		if len(glyph) != 1 {
			return fmt.Errorf("tile edit %d glyph must be one character", i)
		}
		if unicode.IsControl(glyph[0]) {
			return fmt.Errorf("tile edit %d glyph contains a control character", i)
		}
	}
	return nil
}

// PlaceObject authors one placement: the world_objects row is written
// first (the source of truth), then the live world reflects it. Anchor
// is honored when in-bounds and walkable, otherwise a region spot wins.
func (s *Server) PlaceObject(spec ObjectSpec) (ObjectSummary, error) {
	if !storage.KnownObjectKind(spec.Kind) {
		return ObjectSummary{}, fmt.Errorf("unknown kind %q", spec.Kind)
	}
	name, err := cleanObjectName(spec.Kind, spec.Name)
	if err != nil {
		return ObjectSummary{}, err
	}
	spec.Name = name
	if spec.Kind == storage.ObjectEdit {
		if len(spec.Tiles) == 0 {
			return ObjectSummary{}, errors.New("edit needs tiles ({x,y,g} deltas)")
		}
		if err := validateTerrainTiles(spec.Tiles); err != nil {
			return ObjectSummary{}, err
		}
	}
	if spec.Kind == storage.ObjectVillage {
		data := spec.Data
		if data == nil {
			data = json.RawMessage(`{}`)
		}
		if err := validateVillageData(spec.Name, data); err != nil {
			return ObjectSummary{}, err
		}
	}
	// an anchor is both-or-neither: reject half-anchors instead of
	// silently randomizing them (or nil-dereferencing in toObjectRow).
	if (spec.X == nil) != (spec.Y == nil) {
		return ObjectSummary{}, errors.New("both anchor coords required (or neither)")
	}

	// Serialize authoring mutations across the unlock → I/O → relock
	// window (toolMu before playersMu).
	s.toolMu.Lock()
	defer s.toolMu.Unlock()

	s.playersMu.Lock()
	x, y, row, err := s.preparePlaceLocked(spec)
	if err != nil {
		s.playersMu.Unlock()
		return ObjectSummary{}, err
	}
	store := s.wstore
	if store == nil {
		s.nextEphemeral-- // memory mode: still addressable (negative ids)
		row.ID = s.nextEphemeral
		s.commitPlacedLocked(row, spec.Kind, x, y)
		summary := ObjectSummary{ID: row.ID, Kind: row.Kind, Name: row.Name, X: x, Y: y, Radius: row.Radius}
		s.playersMu.Unlock()
		slog.Info("object placed", "kind", row.Kind, "name", row.Name,
			"at", fmt.Sprintf("%d,%d", x, y), "id", row.ID, "source", "tool")
		return summary, nil
	}
	s.playersMu.Unlock()

	// Persist OFF-LOCK with a bounded context; the live world is updated
	// only after the store confirms the row.
	ctx, cancel := s.ioContext()
	err = store.UpsertObject(ctx, &row)
	cancel()
	if err != nil {
		return ObjectSummary{}, fmt.Errorf("persistence rejected the placement: %w", err)
	}

	s.playersMu.Lock()
	// Revalidate the anchor against the current terrain before applying;
	// the world may have grown/reshaped while the store was busy.
	if spec.Kind != storage.ObjectEdit {
		w := s.state
		if !w.walkableAt(x, y) {
			x, y = project(w, row)
		}
	}
	s.commitPlacedLocked(row, spec.Kind, x, y)
	summary := ObjectSummary{ID: row.ID, Kind: row.Kind, Name: row.Name, X: x, Y: y, Radius: row.Radius}
	s.playersMu.Unlock()
	slog.Info("object placed", "kind", row.Kind, "name", row.Name,
		"at", fmt.Sprintf("%d,%d", x, y), "id", row.ID, "source", "tool")
	return summary, nil
}

// townAnchorClaimedLocked reports whether an absolute tile is already a
// village anchor or a claimed town door. Assumes playersMu is held.
func (s *Server) townAnchorClaimedLocked(x, y int) bool {
	if s == nil {
		return false
	}
	for _, o := range s.townRows {
		if o.Kind == storage.ObjectVillage && o.HomeX == x && o.HomeY == y {
			return true
		}
	}
	return s.state != nil && s.state.tileAt(x, y) == tileGate && s.townAt(x, y) != 0
}

// preparePlaceLocked resolves the placement's live anchor and shapes its
// storage row. Assumes playersMu is held.
func (s *Server) preparePlaceLocked(spec ObjectSpec) (int, int, storage.WorldObject, error) {
	w := s.state
	x, y := 0, 0
	if spec.Kind == storage.ObjectEdit {
		// edits carry their own tile deltas; the anchor is nominal
	} else if spec.X == nil {
		x, y = w.pickRegionSpot(w.spawnX, w.spawnY, 3)
		if spec.Kind == storage.ObjectVillage {
			// anchorless villages also must not land on an existing
			// town anchor/claimed door; retry the region picker a
			// bounded number of times before rejecting.
			for tries := 0; tries < 32 && s.townAnchorClaimedLocked(x, y); tries++ {
				x, y = w.pickRegionSpot(w.spawnX, w.spawnY, 3)
			}
			if s.townAnchorClaimedLocked(x, y) {
				return 0, 0, storage.WorldObject{}, errors.New("the town door claims that tile — anchor elsewhere")
			}
		}
	} else {
		// negative coords are LEGAL absolute coords on the infinite
		// plane — but an anchor must sit AT or one chunk past the
		// served rect (a galaxy-away point must not grow the plane)
		if !w.absNearServed(*spec.X, *spec.Y) {
			return 0, 0, storage.WorldObject{}, errors.New("anchor tile outside the world")
		}
		s.absorbInto(*spec.X, *spec.Y, 0, 0)
		if !w.walkableAt(*spec.X, *spec.Y) {
			return 0, 0, storage.WorldObject{}, errors.New("anchor tile is not walkable")
		}
		// A second village on an existing town's anchor is refused, and
		// a hostile dot must never claim a town's DOOR: the enemy dot
		// composites over the gate glyph (the door renders as an enemy
		// while its tile data stays 町 — the walk still enters, but the
		// map lies). Door-claiming placements are tool-time rejects.
		if spec.Kind == storage.ObjectVillage {
			for _, o := range s.townRows {
				if o.Kind == storage.ObjectVillage && o.HomeX == *spec.X && o.HomeY == *spec.Y {
					return 0, 0, storage.WorldObject{}, errors.New("a village already claims that anchor")
				}
			}
		}
		if w.tileAt(*spec.X, *spec.Y) == tileGate && s.townAt(*spec.X, *spec.Y) != 0 {
			return 0, 0, storage.WorldObject{}, errors.New("the town door claims that tile — anchor elsewhere")
		}
		x, y = *spec.X, *spec.Y
	}
	row, err := toObjectRow(spec, s.worldID())
	if err != nil {
		return 0, 0, storage.WorldObject{}, err
	}
	row.HomeX, row.HomeY = x, y // the row records where the dot really is
	return x, y, row, nil
}

// commitPlacedLocked appends a confirmed row and applies it to the live
// world. Assumes playersMu is held.
func (s *Server) commitPlacedLocked(row storage.WorldObject, kind string, x, y int) {
	s.objects = append(s.objects, row)
	// villages become towns the moment the row lands — and their
	// doorway tile paints intrinsically (the 町 is the row's door mark,
	// re-applied at every boot too)
	if kind == storage.ObjectVillage {
		s.registerTown(row)
		s.paintGate(row)
	}
	s.applyObject(row, x, y)
}

// TerrainEdit is the edit_terrain verb: deltas land as a kind=edit row
// and the glyphs are applied to the live tiles immediately.
func (s *Server) TerrainEdit(spec TerrainEditSpec) (ObjectSummary, error) {
	raw, err := json.Marshal(spec.Tiles)
	if err != nil {
		return ObjectSummary{}, err
	}
	return s.PlaceObject(ObjectSpec{
		Kind:   storage.ObjectEdit,
		Name:   spec.Name,
		Radius: spec.Radius,
		Tiles:  raw,
	})
}

// UpdateObject reshapes one authored row (edit-by-id); the live world
// then reflects it either through a record replay (persisted worlds)
// or by a direct re-apply (memory mode).
func (s *Server) UpdateObject(id int64, patch ObjectPatch) (ObjectSummary, error) {
	s.toolMu.Lock()
	defer s.toolMu.Unlock()

	s.playersMu.Lock()
	idx := s.indexOf(id)
	if idx < 0 {
		s.playersMu.Unlock()
		return ObjectSummary{}, errors.New("no such authored object")
	}
	oldRow := s.objects[idx]
	row, err := applyObjectPatch(oldRow, patch)
	if err != nil {
		s.playersMu.Unlock()
		return ObjectSummary{}, err
	}
	store := s.wstore
	if store == nil {
		out := s.commitUpdatedLocked(row, oldRow)
		s.playersMu.Unlock()
		slog.Info("object updated", "kind", row.Kind, "name", row.Name, "id", row.ID, "source", "tool")
		return out, nil
	}
	s.playersMu.Unlock()

	// Persist OFF-LOCK with a bounded context.
	ctx, cancel := s.ioContext()
	err = store.UpsertObject(ctx, &row)
	cancel()
	if err != nil {
		return ObjectSummary{}, fmt.Errorf("persistence rejected the edit: %w", err)
	}

	s.playersMu.Lock()
	// Revalidate existence after I/O before mutating live state.
	idx = s.indexOf(row.ID)
	if idx < 0 {
		s.playersMu.Unlock()
		return ObjectSummary{}, errors.New("authored object vanished during update")
	}
	// Use the current state's old row for kind-transition bookkeeping
	// (toolMu makes it identical to the snapshot; this guards against
	// direct state edits too).
	oldRow = s.objects[idx]
	out := s.commitUpdatedLocked(row, oldRow)
	s.playersMu.Unlock()
	slog.Info("object updated", "kind", row.Kind, "name", row.Name, "id", row.ID, "source", "tool")
	return out, nil
}

// applyObjectPatch validates and applies an UpdateObject patch to a row
// copy without touching shared state.
func applyObjectPatch(oldRow storage.WorldObject, patch ObjectPatch) (storage.WorldObject, error) {
	row := oldRow
	if patch.Name != nil {
		clean, err := cleanObjectName(row.Kind, *patch.Name)
		if err != nil {
			return storage.WorldObject{}, err
		}
		row.Name = clean
	}
	if patch.Radius != nil {
		row.Radius = *patch.Radius
	}
	if patch.Tiles != nil {
		row.Tiles = *patch.Tiles
	}
	if row.Kind == storage.ObjectEdit && patch.Tiles != nil {
		if err := validateTerrainTiles(row.Tiles); err != nil {
			return storage.WorldObject{}, err
		}
	}
	if patch.Data != nil {
		row.Payload = *patch.Data
	}
	if row.Kind == storage.ObjectVillage && oldRow.Kind == storage.ObjectVillage {
		if len(row.Payload) == 0 {
			row.Payload = json.RawMessage(`{}`)
		}
		if err := validateVillageData(row.Name, row.Payload); err != nil {
			return storage.WorldObject{}, err
		}
	}
	return row, nil
}

// commitUpdatedLocked applies a persisted/validated update to live
// state. Assumes playersMu is held.
func (s *Server) commitUpdatedLocked(row, oldRow storage.WorldObject) ObjectSummary {
	idx := s.indexOf(row.ID)
	if idx >= 0 {
		s.objects[idx] = row
	}

	// village edits reshape (or retire) their town; a warm TownState
	// rebuilds lazily from the new row. Players inside are returned to
	// their world anchor and town-bound overlays drop with the old form.
	if row.Kind == storage.ObjectVillage || oldRow.Kind == storage.ObjectVillage {
		s.evictTownPlayersLocked(row.ID, "the town shifts beneath you — you stand again on the dark road")
	}
	if row.Kind == storage.ObjectVillage {
		s.registerTown(row)
	} else if oldRow.Kind == storage.ObjectVillage {
		// A village converted to another kind retires every town-bound
		// artifact: local item namespace, stores/talks/stays/offers, and
		// the registry entries.
		s.itemRegistry().clearTownItems(oldRow.Name)
		s.dropTownStores(row.ID)
		delete(s.townRows, row.ID)
		delete(s.towns, row.ID)
	}

	if s.loaded != nil {
		// replay from the record: deterministic terrain, fresh content
		s.replayContentLocked()
	} else {
		// memory mode: drop the old live form, re-apply the row
		s.dropLive(oldRow.ID)
		x, y := project(s.state, row)
		s.applyObject(row, x, y)
	}
	s.dropInvalidFightsLocked()
	return ObjectSummary{ID: row.ID, Kind: row.Kind, Name: row.Name,
		X: row.HomeX, Y: row.HomeY, Radius: row.Radius}
}

// RemoveObject deletes one authored placement and drops its live form.
// Despawn-style reconciliation: no double-free when re-run (a second
// call reports not-found).
func (s *Server) RemoveObject(id int64) error {
	s.toolMu.Lock()
	defer s.toolMu.Unlock()

	s.playersMu.Lock()
	idx := s.indexOf(id)
	if idx < 0 {
		s.playersMu.Unlock()
		return errors.New("no such authored object")
	}
	row := s.objects[idx]
	store := s.wstore
	if store == nil {
		s.commitRemovedLocked(idx, row)
		s.playersMu.Unlock()
		slog.Info("object removed", "kind", row.Kind, "name", row.Name, "id", id,
			"source", "tool")
		return nil
	}
	s.playersMu.Unlock()

	// Delete OFF-LOCK with a bounded context.
	ctx, cancel := s.ioContext()
	err := store.DeleteObject(ctx, id)
	cancel()
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		// an already-gone row is fine (another tool removed it);
		// the live form still drops below — idempotent by design
		return fmt.Errorf("persistence rejected the removal: %w", err)
	}

	s.playersMu.Lock()
	// Revalidate after I/O; if a concurrent path already dropped the
	// live record the removal is already complete.
	idx = s.indexOf(id)
	if idx >= 0 {
		row = s.objects[idx]
		s.commitRemovedLocked(idx, row)
	}
	s.playersMu.Unlock()
	slog.Info("object removed", "kind", row.Kind, "name", row.Name, "id", id,
		"source", "tool")
	return nil
}

// commitRemovedLocked removes the row from the live listing and drops
// its live form. Assumes playersMu is held.
func (s *Server) commitRemovedLocked(idx int, row storage.WorldObject) {
	s.objects = append(s.objects[:idx], s.objects[idx+1:]...)
	if row.Kind == storage.ObjectVillage {
		delete(s.townRows, row.ID)
		delete(s.towns, row.ID)
		s.dropTownStores(row.ID)
		s.evictTownPlayersLocked(row.ID, "the town has vanished — you stand again on the dark road")
	}

	if s.loaded != nil {
		s.replayContentLocked() // live form drops with the row
	} else {
		s.dropLive(row.ID) // memory mode: no replay to lean on
	}
	s.dropInvalidFightsLocked()
}

// Objects readback: the authored placements (optionally by kind).
func (s *Server) Objects(kinds ...string) []ObjectSummary {
	s.playersMu.Lock()
	defer s.playersMu.Unlock()
	want := map[string]bool{}
	for _, k := range kinds {
		want[k] = true
	}
	out := []ObjectSummary{}
	for _, o := range s.objects {
		if len(want) > 0 && !want[o.Kind] {
			continue
		}
		out = append(out, ObjectSummary{ID: o.ID, Kind: o.Kind, Name: o.Name,
			X: o.HomeX, Y: o.HomeY, Radius: o.Radius})
	}
	return out
}

// --- internals ---------------------------------------------------------------

// evictTownPlayersLocked returns every player inside townID to their
// world return anchor and drops town-bound overlays so no stale townRef
// outlives the row. Assumes playersMu is held.
func (s *Server) evictTownPlayersLocked(townID int64, notice string) {
	for fp, p := range s.players {
		if p == nil || p.townRef == nil || p.townRef.TownID != townID {
			continue
		}
		r := p.townRef
		p.X, p.Y = r.ReturnX, r.ReturnY
		p.townRef = nil
		delete(s.talks, fp)
		delete(s.stayOffers, fp)
		delete(s.storeOf, fp)
		delete(s.stays, fp)
		if s.state != nil && notice != "" {
			s.state.setEvent(fp, notice)
		}
	}
}

// toObjectRow shapes a spec into the storage row (home lands at the
// applied anchor so replay finds the dot where it really is). Asymmetric
// anchors are rejected rather than nil-dereferenced.
func toObjectRow(spec ObjectSpec, worldID int64) (storage.WorldObject, error) {
	if (spec.X == nil) != (spec.Y == nil) {
		return storage.WorldObject{}, errors.New("both anchor coords required (or neither)")
	}
	x, y := 0, 0
	if spec.X != nil {
		x, y = *spec.X, *spec.Y
	}
	return storage.WorldObject{
		WorldID: worldID,
		Kind:    spec.Kind,
		Name:    spec.Name,
		Seed:    0,
		HomeX:   x,
		HomeY:   y,
		Radius:  spec.Radius,
		Tiles:   spec.Tiles,
		Payload: spec.Data,
	}, nil
}

// spawnAuthoredEnemy spawns one authored enemy_group row at (x,y) and
// stamps its row ID. When reuse is true and the row has a persisted ID,
// a surviving live enemy ID (oldID) is preserved so open fights keep
// pointing at the same enemy across replay.
func (w *worldState) spawnAuthoredEnemy(o storage.WorldObject, x, y, oldID int, reuse bool) {
	count, level := groupStats(o)
	if e, ok := w.spawnEnemyAt(o.Name, count, level, x, y); ok {
		if reuse && o.ID != 0 {
			if _, taken := w.enemies[oldID]; !taken {
				delete(w.enemies, e.ID)
				e.ID = oldID
				w.enemies[oldID] = e
			}
		}
		e.ObjID = o.ID
	}
}

// placeFriendlyDot installs the keeper dot if no friendly placement has
// claimed it yet; reports whether it was installed.
func (w *worldState) placeFriendlyDot(o storage.WorldObject, x, y int) bool {
	if w.npcDot.X >= 0 {
		return false
	}
	w.npcDot = Dot{X: x, Y: y, Kind: "npc", Count: 1, Name: o.Name, ObjID: o.ID}
	return true
}

// applyObject puts one authored row on the live world (the PlaceObject
// fast path — the same switch replayContentLocked runs after regen).
func (s *Server) applyObject(o storage.WorldObject, x, y int) {
	w := s.state
	switch o.Kind {
	case storage.ObjectEdit:
		s.applyTerrainEdit(o)
	case storage.ObjectEnemyGroup:
		w.spawnAuthoredEnemy(o, x, y, 0, false)
	case storage.ObjectMerchant, storage.ObjectVillage, storage.ObjectNPCGroup:
		// first friendly placement takes the keeper dot
		w.placeFriendlyDot(o, x, y)
	}
	w.changed()
}

// dropLive removes one placement's live form without a replay
// (memory mode): the enemy dot with a matching row, or the keeper dot.
func (s *Server) dropLive(objID int64) {
	w := s.state
	for id, e := range w.enemies {
		if e.ObjID == objID {
			delete(w.enemies, id)
			s.clearFightsForEnemyLocked(id)
		}
	}
	if w.npcDot.ObjID == objID {
		w.npcDot = Dot{X: -1, Y: -1, ObjID: 0}
	}
	w.changed()
}

// indexOf finds a tool-placed row by id on the live listing.
func (s *Server) indexOf(id int64) int {
	for i, o := range s.objects {
		if o.ID == id {
			return i
		}
	}
	return -1
}

// worldID resolves the worlds row the tool writes into (0 when none).
func (s *Server) worldID() int64 {
	if s.loaded != nil {
		return s.loaded.ID
	}
	return 0
}
