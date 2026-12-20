package game

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/sp4aceman/ai-mud/internal/storage"
)

// fakeStore keeps world_objects rows in memory — the tool verbs must
// treat it exactly like the Relational store: IDs assigned on insert,
// edit-by-id, not-found removals.
type fakeStore struct {
	rows    map[int64]storage.WorldObject
	nextID  int64
	worldID int64
}

func newFakeStore(worldID int64) *fakeStore {
	return &fakeStore{rows: map[int64]storage.WorldObject{}, nextID: 1, worldID: worldID}
}

func (f *fakeStore) UpsertObject(_ context.Context, o *storage.WorldObject) error {
	if o.ID == 0 {
		o.ID = f.nextID
		f.nextID++
	} else if _, ok := f.rows[o.ID]; !ok {
		return storage.ErrNotFound
	}
	o.WorldID = f.worldID
	f.rows[o.ID] = *o
	return nil
}

func (f *fakeStore) DeleteObject(_ context.Context, id int64) error {
	if _, ok := f.rows[id]; !ok {
		return storage.ErrNotFound
	}
	delete(f.rows, id)
	return nil
}

func (f *fakeStore) startWorld(t *testing.T, worldID int64) *Server {
	t.Helper()
	spec := WorldSpec{ID: worldID, Name: "ashfen", Seed: 20260909, WW: WorldW, WH: WorldH}
	s := NewServerWorld(spec)
	s.AttachWorldStore(f, worldID)
	return s
}

func (f *fakeStore) has(id int64) bool {
	_, ok := f.rows[id]
	return ok
}

func gave(t *testing.T, err error, why string) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", why, err)
	}
}

func TestPlaceObjectPersistsAndApplies(t *testing.T) {
	fs := newFakeStore(7)
	s := fs.startWorld(t, 7)

	// an enemy group placed through the tool verb: row lands + live dot
	obj, err := s.PlaceObject(ObjectSpec{Kind: storage.ObjectEnemyGroup, Name: "unshriven band",
		Data: json.RawMessage(`{"count":3,"level":2}`)})
	gave(t, err, "place enemy group")
	if obj.ID == 0 {
		t.Fatal("no ID assigned by the store")
	}
	if fs.rows[obj.ID].Name != "unshriven band" || fs.rows[obj.ID].WorldID != 7 {
		t.Fatalf("row not persisted: %+v", fs.rows[obj.ID])
	}
	var placedPayload struct {
		Count int `json:"count"`
		Level int `json:"level"`
	}
	if err := json.Unmarshal(fs.rows[obj.ID].Payload, &placedPayload); err != nil {
		t.Fatalf("placed payload not persisted as valid JSON: %v (raw=%s)", err, fs.rows[obj.ID].Payload)
	}
	if placedPayload.Count != 3 || placedPayload.Level != 2 {
		t.Fatalf("placed payload content = %+v, want count=3 level=2 (raw=%s)",
			placedPayload, fs.rows[obj.ID].Payload)
	}
	found := false
	for _, e := range s.Enemies() {
		if e.Name == "unshriven band" && e.Count == 3 && e.Level == 2 {
			found = true
		}
	}
	if !found {
		t.Fatalf("placed group missing or stats wrong: %+v", s.Enemies())
	}

	// friendly placement takes the keeper dot (first one wins)
	_, err = s.PlaceObject(ObjectSpec{Kind: storage.ObjectVillage, Name: "ashfen square"})
	gave(t, err, "place village")
	if s.state.npcDot.Name != "ashfen square" {
		t.Fatalf("village did not take the keeper dot: %+v", s.state.npcDot)
	}

	// a second friendly one stays recorded but does not steal the dot
	_, err = s.PlaceObject(ObjectSpec{Kind: storage.ObjectMerchant, Name: "second peddler"})
	gave(t, err, "place second merchant")
	if s.state.npcDot.Name != "ashfen square" {
		t.Fatalf("second friendly stole the dot: %+v", s.state.npcDot)
	}
	if len(s.Objects(storage.ObjectMerchant)) != 1 {
		t.Fatalf("merchant rows wrong: %+v", s.Objects(storage.ObjectMerchant))
	}
}

func TestTerrainEditVerb(t *testing.T) {
	fs := newFakeStore(3)
	s := fs.startWorld(t, 3)
	sum := s.WorldSummary("")
	x, y := sum.SpawnX+1, sum.SpawnY

	obj, err := s.TerrainEdit(TerrainEditSpec{Name: "marker fence", Tiles: []TileEdit{{X: x, Y: y, G: "T"}}})
	gave(t, err, "terrain edit")
	if fs.rows[obj.ID].Kind != storage.ObjectEdit {
		t.Fatalf("edit row kind wrong: %+v", fs.rows[obj.ID])
	}
	if !strings.Contains(s.state.tiles[y], "T") || s.state.tiles[y][x] != 'T' {
		t.Fatalf("glyph not applied: %q at %d", s.state.tiles[y], x)
	}

	// and a replay (resize) must re-apply it deterministically
	s.Resize("fp", WorldW+6, WorldH+2)
	if s.state.tiles[y][x] != 'T' {
		t.Fatalf("edit not replayed after resize at %d,%d", x, y)
	}
	if len(s.Objects(storage.ObjectEdit)) != 1 {
		t.Fatalf("edit row lost: %+v", s.Objects(storage.ObjectEdit))
	}
}

func TestUpdateAndRemoveObject(t *testing.T) {
	fs := newFakeStore(9)
	s := fs.startWorld(t, 9)

	obj, err := s.PlaceObject(ObjectSpec{Kind: storage.ObjectEnemyGroup, Name: "held choir",
		Data: json.RawMessage(`{"count":2,"level":1}`)})
	gave(t, err, "place")

	// update: stats change and the readback reflects the new payload
	patched, err := s.UpdateObject(obj.ID, ObjectPatch{
		Data: rawMsg(`{"count":5,"level":4}`),
	})
	gave(t, err, "update")
	if patched.ID != obj.ID {
		t.Fatalf("update landed on the wrong row: %+v", patched)
	}
	if !hasGroupWithStats(s, "held choir", 5, 4) {
		t.Fatalf("updated stats not live: %+v", s.Enemies())
	}
	var updatedPayload struct {
		Count int `json:"count"`
		Level int `json:"level"`
	}
	if err := json.Unmarshal(fs.rows[obj.ID].Payload, &updatedPayload); err != nil {
		t.Fatalf("updated payload not persisted as valid JSON: %v (raw=%s)", err, fs.rows[obj.ID].Payload)
	}
	if updatedPayload.Count != 5 || updatedPayload.Level != 4 {
		t.Fatalf("updated payload content = %+v, want count=5 level=4 (raw=%s)",
			updatedPayload, fs.rows[obj.ID].Payload)
	}

	// remove: live dot AND authored row drop together
	gave(t, s.RemoveObject(obj.ID), "remove")
	if fs.has(obj.ID) {
		t.Fatalf("row survived removal: %+v", fs.rows[obj.ID])
	}
	if hasGroupWithStats(s, "held choir", 5, 4) {
		t.Fatalf("live dot survived removal: %+v", s.Enemies())
	}
	if err := s.RemoveObject(obj.ID); err == nil {
		t.Fatal("second removal must report not-found (no double-free)")
	}

	// despawn through the enemy verb also drops the authored row
	obj2, err := s.PlaceObject(ObjectSpec{Kind: storage.ObjectEnemyGroup, Name: "rust hounds"})
	gave(t, err, "place 2")
	var liveID int
	for _, e := range s.Enemies() {
		if e.Name == "rust hounds" {
			liveID = e.ID
		}
	}
	if !s.DespawnEnemy(liveID) {
		t.Fatal("despawn failed")
	}
	if fs.has(obj2.ID) {
		t.Fatalf("despawn did not drop the authored row: %+v", fs.rows[obj2.ID])
	}
}

func TestPlaceRejectsBadSpecs(t *testing.T) {
	fs := newFakeStore(5)
	s := fs.startWorld(t, 5)

	if _, err := s.PlaceObject(ObjectSpec{Kind: "castle", Name: "x"}); err == nil {
		t.Fatal("unknown kind must be rejected")
	}
	if _, err := s.PlaceObject(ObjectSpec{Kind: storage.ObjectMerchant}); err == nil {
		t.Fatal("missing name must be rejected")
	}
	off := 99999
	if _, err := s.PlaceObject(ObjectSpec{Kind: storage.ObjectMerchant, Name: "x", X: &off, Y: &off}); err == nil {
		t.Fatal("out-of-bounds anchor must be rejected")
	}
	// water anchor rejected against a deterministic fixture tile (water
	// is the blank space glyph, not '~').
	s.DebugFlattenWorld()
	sum := s.WorldSummary("")
	wx, wy := sum.SpawnX+1, sum.SpawnY
	s.playersMu.Lock()
	s.state.setTileAbsolute(wx, wy, tileWater)
	s.playersMu.Unlock()
	if _, err := s.PlaceObject(ObjectSpec{Kind: storage.ObjectMerchant, Name: "x", X: &wx, Y: &wy}); err == nil {
		t.Fatal("water anchor must be rejected")
	} else if !strings.Contains(err.Error(), "walkable") {
		t.Fatalf("water anchor rejection should explain walkability: %v", err)
	}
	// the same anchor works once the fixture tile is dry land.
	s.playersMu.Lock()
	s.state.setTileAbsolute(wx, wy, tileField)
	s.playersMu.Unlock()
	if _, err := s.PlaceObject(ObjectSpec{Kind: storage.ObjectMerchant, Name: "dry peddler", X: &wx, Y: &wy}); err != nil {
		t.Fatalf("dry anchor rejected: %v", err)
	}
}

func TestSeedFlowStaysMemoryOnly(t *testing.T) {
	// classic seed-env server (no loaded spec, no WorldStore attached):
	// tool verbs stay live-only with negative ephemeral ids.
	s := newTestServer(t)
	if s.loaded != nil {
		t.Fatal("seed-flow server must start without a loaded spec")
	}
	if s.wstore != nil {
		t.Fatal("memory-mode fixture unexpectedly has a WorldStore")
	}
	obj, err := s.PlaceObject(ObjectSpec{Kind: storage.ObjectEnemyGroup, Name: "transient",
		Data: json.RawMessage(`{"count":2,"level":1}`)})
	if err != nil {
		t.Fatalf("memory-mode placement failed: %v", err)
	}
	if obj.ID >= 0 {
		t.Fatalf("memory-mode placement must use a negative ephemeral id, got %d", obj.ID)
	}
	obj2, err := s.PlaceObject(ObjectSpec{Kind: storage.ObjectMerchant, Name: "second transient"})
	if err != nil {
		t.Fatalf("second memory-mode placement failed: %v", err)
	}
	if obj2.ID >= 0 || obj2.ID == obj.ID {
		t.Fatalf("memory-mode ids not unique ephemeral negatives: %d / %d", obj.ID, obj2.ID)
	}
	if s.loaded != nil {
		t.Fatal("seed-flow server must not gain a loaded spec")
	}
	if s.wstore != nil {
		t.Fatal("memory-mode placement attached a store")
	}
	if len(s.Objects()) != 2 {
		t.Fatalf("memory-mode placements not listed: %+v", s.Objects())
	}
	if !hasGroupWithStats(s, "transient", 2, 1) {
		t.Fatalf("memory-mode enemy not live: %+v", s.Enemies())
	}
}

// --- helpers -----------------------------------------------------------------

func rawMsg(s string) *json.RawMessage {
	m := json.RawMessage(s)
	return &m
}

func hasGroupWithStats(s *Server, name string, count, level int) bool {
	for _, e := range s.Enemies() {
		if e.Name == name && e.Count == count && e.Level == level {
			return true
		}
	}
	return false
}

// --- WP-06 lifecycle regressions ---------------------------------------------

func TestPlaceObjectRejectsAsymmetricAnchors(t *testing.T) {
	fs := newFakeStore(11)
	s := fs.startWorld(t, 11)
	sum := s.WorldSummary("")
	sx, sy := sum.SpawnX, sum.SpawnY
	otherX, otherY := sx+1, sy

	cases := []struct {
		name string
		spec ObjectSpec
	}{
		{
			name: "x set y nil",
			spec: ObjectSpec{Kind: storage.ObjectMerchant, Name: "half anchor", X: &otherX},
		},
		{
			name: "y set x nil",
			spec: ObjectSpec{Kind: storage.ObjectMerchant, Name: "half anchor", Y: &otherY},
		},
	}
	for _, tc := range cases {
		t.Run("place/"+tc.name, func(t *testing.T) {
			if _, err := s.PlaceObject(tc.spec); err == nil {
				t.Fatalf("PlaceObject accepted asymmetric anchor: %+v", tc.spec)
			}
		})
		t.Run("row/"+tc.name, func(t *testing.T) {
			if _, err := toObjectRow(tc.spec, 11); err == nil {
				t.Fatalf("toObjectRow accepted asymmetric anchor: %+v", tc.spec)
			}
		})
	}
	if len(fs.rows) != 0 {
		t.Fatalf("rejected anchor attempts persisted rows: %+v", fs.rows)
	}

	// both-or-neither anchors are accepted.
	both, err := s.PlaceObject(ObjectSpec{Kind: storage.ObjectMerchant, Name: "anchored peddler",
		X: &sx, Y: &sy})
	gave(t, err, "place with both anchors")
	if both.X != sx || both.Y != sy {
		t.Fatalf("anchored placement landed at (%d,%d), want (%d,%d)", both.X, both.Y, sx, sy)
	}
	row, err := toObjectRow(ObjectSpec{Kind: storage.ObjectMerchant, Name: "row both", X: &sx, Y: &sy}, 11)
	if err != nil || row.HomeX != sx || row.HomeY != sy {
		t.Fatalf("toObjectRow both anchors: row=%+v err=%v", row, err)
	}
	none, err := s.PlaceObject(ObjectSpec{Kind: storage.ObjectMerchant, Name: "random peddler"})
	gave(t, err, "place with no anchor")
	if none.ID == 0 {
		t.Fatal("random placement missing ID")
	}
	row, err = toObjectRow(ObjectSpec{Kind: storage.ObjectMerchant, Name: "row none"}, 11)
	if err != nil || row.HomeX != 0 || row.HomeY != 0 {
		t.Fatalf("toObjectRow no anchors: row=%+v err=%v", row, err)
	}
}

// enterRuntimeVillage places a village and walks the player onto its
// door so tests exercise the real Move path rather than a forced ref.
func enterRuntimeVillage(t *testing.T, s *Server, fp string, data json.RawMessage) storage.WorldObject {
	t.Helper()
	if fp != "" {
		s.Join(fp, "guest")
	}
	obj, err := s.PlaceObject(ObjectSpec{
		Kind: storage.ObjectVillage, Name: "runtime hold", Radius: 4, Data: data,
	})
	gave(t, err, "place runtime village")
	s.playersMu.Lock()
	p := s.players[fp]
	p.X, p.Y = obj.X-1, obj.Y
	s.playersMu.Unlock()
	moved, ok := s.Move(fp, 1, 0)
	if !ok || moved.townRef == nil || moved.townRef.TownID != obj.ID {
		t.Fatalf("player did not enter town %d: ok=%v ref=%+v", obj.ID, ok, moved.townRef)
	}
	return storage.WorldObject{ID: obj.ID, Kind: storage.ObjectVillage, Name: obj.Name,
		HomeX: obj.X, HomeY: obj.Y, Radius: obj.Radius}
}

func seedTownOverlays(t *testing.T, s *Server, fp string) {
	t.Helper()
	s.playersMu.Lock()
	defer s.playersMu.Unlock()
	if s.talks == nil {
		s.talks = map[string]*Talk{}
	}
	if s.stayOffers == nil {
		s.stayOffers = map[string]*Stay{}
	}
	if s.storeOf == nil {
		s.storeOf = map[string]string{}
	}
	s.talks[fp] = &Talk{Name: "ghost"}
	s.stayOffers[fp] = &Stay{Offer: true}
	s.storeOf[fp] = "town:0:ghost"
}

func assertTownOverlaysCleared(t *testing.T, s *Server, fp string) {
	t.Helper()
	s.playersMu.Lock()
	defer s.playersMu.Unlock()
	_, hasTalk := s.talks[fp]
	_, hasOffer := s.stayOffers[fp]
	_, hasStore := s.storeOf[fp]
	_, hasStay := s.stays[fp]
	if hasTalk || hasOffer || hasStore || hasStay {
		t.Fatalf("town-bound overlays not cleared: talk=%v offer=%v store=%v stay=%v",
			hasTalk, hasOffer, hasStore, hasStay)
	}
}

func TestVillageRemovalFreesInsidePlayerAndClearsOverlays(t *testing.T) {
	for _, loaded := range []bool{false, true} {
		name := "memory"
		if loaded {
			name = "persisted"
		}
		t.Run(name, func(t *testing.T) {
			var s *Server
			var fs *fakeStore
			if loaded {
				fs = newFakeStore(21)
				s = fs.startWorld(t, 21)
			} else {
				s = NewServerWorld(WorldSpec{Name: "village remove memory", Seed: 20260909, WW: WorldW, WH: WorldH})
			}
			obj := enterRuntimeVillage(t, s, "fp", nil)
			seedTownOverlays(t, s, "fp")
			s.playersMu.Lock()
			if s.stays == nil {
				s.stays = map[string]*Stay{}
			}
			s.stays["fp"] = &Stay{TownName: obj.Name}
			s.playersMu.Unlock()

			if err := lockTimeout(t, "RemoveObject village", func() error {
				return s.RemoveObject(obj.ID)
			}); err != nil {
				t.Fatalf("remove village: %v", err)
			}
			if loaded && fs.has(obj.ID) {
				t.Fatalf("village row survived removal: %+v", fs.rows)
			}

			// the player is returned to the world anchor immediately, with
			// no dangling townRef.
			got, ok := s.State("fp")
			if !ok {
				t.Fatal("player vanished with the town")
			}
			if got.townRef != nil {
				t.Fatalf("townRef survived village removal: %+v", got.townRef)
			}
			if got.X != obj.HomeX-1 || got.Y != obj.HomeY {
				t.Fatalf("player not returned to world anchor: (%d,%d) want (%d,%d)",
					got.X, got.Y, obj.HomeX-1, obj.HomeY)
			}
			assertTownOverlaysCleared(t, s, "fp")

			// Command and a step after the mutation are clean and outside.
			res := lockTimeout(t, "Command noop after village removal", func() Result {
				return s.Command("fp", "noop", 0)
			})
			if res.World.W != WorldW || res.World.H != WorldH {
				t.Fatalf("command world after removal: got %dx%d want %dx%d",
					res.World.W, res.World.H, WorldW, WorldH)
			}
			if res.Fight != nil || res.Talk != nil || res.Stay != nil || res.Shop != nil {
				t.Fatalf("stale overlays after removal: %+v", res)
			}
			if !strings.Contains(strings.Join(res.Events, "\n"), "vanished") {
				t.Fatalf("expected vanished-town event, got %v", res.Events)
			}
			moved := lockTimeout(t, "Move after village removal", func() lockedMoveResult {
				p, ok := s.Move("fp", 1, 0)
				return lockedMoveResult{player: p, ok: ok}
			})
			if !moved.ok {
				t.Fatal("move after village removal failed")
			}
			if moved.player.townRef != nil {
				t.Fatalf("walking over the removed door re-entered a town: %+v", moved.player.townRef)
			}
		})
	}
}

func TestVillageUpdateFreesInsidePlayerAndClearsOverlays(t *testing.T) {
	for _, loaded := range []bool{false, true} {
		name := "memory"
		if loaded {
			name = "persisted"
		}
		t.Run(name, func(t *testing.T) {
			var s *Server
			if loaded {
				fs := newFakeStore(23)
				s = fs.startWorld(t, 23)
			} else {
				s = NewServerWorld(WorldSpec{Name: "village update memory", Seed: 20260909, WW: WorldW, WH: WorldH})
			}
			obj := enterRuntimeVillage(t, s, "fp", nil)
			seedTownOverlays(t, s, "fp")

			newName := "renamed hold"
			updated, err := s.UpdateObject(obj.ID, ObjectPatch{Name: &newName})
			if err != nil {
				t.Fatalf("update village: %v", err)
			}
			if updated.Name != newName {
				t.Fatalf("update readback name = %q, want %q", updated.Name, newName)
			}

			got, ok := s.State("fp")
			if !ok {
				t.Fatal("player vanished with the town update")
			}
			if got.townRef != nil {
				t.Fatalf("townRef survived village update: %+v", got.townRef)
			}
			if got.X != obj.HomeX-1 || got.Y != obj.HomeY {
				t.Fatalf("player not returned to world anchor: (%d,%d) want (%d,%d)",
					got.X, got.Y, obj.HomeX-1, obj.HomeY)
			}
			assertTownOverlaysCleared(t, s, "fp")

			s.playersMu.Lock()
			row, hasRow := s.townRows[obj.ID]
			s.playersMu.Unlock()
			if !hasRow || row.Name != newName {
				t.Fatalf("updated village row not registered: row=%+v has=%v", row, hasRow)
			}

			res := lockTimeout(t, "Command noop after village update", func() Result {
				return s.Command("fp", "noop", 0)
			})
			if res.World.W != WorldW || res.World.H != WorldH {
				t.Fatalf("command world after update: got %dx%d want %dx%d",
					res.World.W, res.World.H, WorldW, WorldH)
			}
			if res.Fight != nil || res.Talk != nil || res.Stay != nil || res.Shop != nil {
				t.Fatalf("stale overlays after update: %+v", res)
			}

			// Stepping onto the rebuilt door enters the updated town cleanly.
			entered := lockTimeout(t, "Move into updated village", func() lockedMoveResult {
				p, ok := s.Move("fp", 1, 0)
				return lockedMoveResult{player: p, ok: ok}
			})
			if !entered.ok || entered.player.townRef == nil || entered.player.townRef.TownID != obj.ID {
				t.Fatalf("updated village not re-enterable: ok=%v ref=%+v", entered.ok, entered.player.townRef)
			}
		})
	}
}

func TestUpdateObjectDuringFightNoStaleEnemyID(t *testing.T) {
	for _, loaded := range []bool{false, true} {
		name := "memory"
		if loaded {
			name = "persisted-replay"
		}
		t.Run(name, func(t *testing.T) {
			var s *Server
			if loaded {
				fs := newFakeStore(31)
				s = fs.startWorld(t, 31)
			} else {
				s = newTestServer(t)
			}
			s.DebugFlattenWorld()
			s.Join("fp", "guest")
			sum := s.WorldSummary("")
			ex, ey := sum.SpawnX+2, sum.SpawnY
			obj, err := s.PlaceObject(ObjectSpec{
				Kind: storage.ObjectEnemyGroup, Name: "held choir",
				X: &ex, Y: &ey, Data: json.RawMessage(`{"count":2,"level":1}`),
			})
			gave(t, err, "place enemy for fight update")

			s.playersMu.Lock()
			s.players["fp"].X, s.players["fp"].Y = ex-1, ey
			s.playersMu.Unlock()
			if _, ok := s.Move("fp", 1, 0); !ok {
				t.Fatal("move onto enemy failed")
			}
			before := s.Command("fp", "noop", 0)
			if before.Fight == nil {
				t.Fatal("fight did not open")
			}
			oldEnemyID := before.Fight.EnemyID

			if _, err := s.UpdateObject(obj.ID, ObjectPatch{
				Data: rawMsg(`{"count":4,"level":2}`),
			}); err != nil {
				t.Fatalf("update enemy row during fight: %v", err)
			}

			// Every surviving fight must point at a live enemy row, never an
			// old/new/missing ID left behind by the replay.
			s.playersMu.Lock()
			for fp, f := range s.state.fights {
				if f == nil || s.state.enemies[f.EnemyID] == nil {
					s.playersMu.Unlock()
					t.Fatalf("stale fight for %q after update: %+v (enemies=%+v)", fp, f, s.state.enemies)
				}
				if s.state.enemies[f.EnemyID].ObjID != obj.ID {
					s.playersMu.Unlock()
					t.Fatalf("fight points at unrelated enemy: %+v", f)
				}
			}
			liveFight := s.state.fights["fp"]
			s.playersMu.Unlock()
			if loaded {
				if liveFight == nil {
					t.Fatal("persisted replay unnecessarily ended an unrelated live fight")
				}
				if liveFight.EnemyID != oldEnemyID {
					t.Fatalf("replay minted new enemy ID mid-fight: old=%d new=%d",
						oldEnemyID, liveFight.EnemyID)
				}
			} else if liveFight != nil {
				t.Fatalf("memory-mode rebuild left a fight open: %+v", liveFight)
			}

			// Playing the fight after the update must not panic and any
			// returned fight must still reference a live enemy.
			act := s.Command("fp", "attack", 0)
			if len(act.Events) == 0 {
				t.Fatal("fight action returned no events")
			}
			if loaded {
				if act.Fight == nil {
					t.Fatalf("fight disappeared after valid update: %+v", act.Events)
				}
				if act.Fight.EnemyID != oldEnemyID {
					t.Fatalf("fight action changed enemy ID: got %d want %d", act.Fight.EnemyID, oldEnemyID)
				}
			} else if act.Fight != nil {
				t.Fatalf("memory-mode fight should be over: %+v", act.Fight)
			}
			if act.Fight != nil {
				s.playersMu.Lock()
				_, live := s.state.enemies[act.Fight.EnemyID]
				s.playersMu.Unlock()
				if !live {
					t.Fatalf("returned fight points at missing enemy: %+v", act.Fight)
				}
			}
		})
	}
}

// WP-06 regression: removing an authored enemy row while a player is
// fighting it clears the live enemy and the stale fight in both memory
// and persisted-replay modes.
func TestRemoveObjectEnemyDuringFightClearsFight(t *testing.T) {
	for _, loaded := range []bool{false, true} {
		name := "memory"
		if loaded {
			name = "persisted"
		}
		t.Run(name, func(t *testing.T) {
			var s *Server
			var fs *fakeStore
			if loaded {
				fs = newFakeStore(33)
				s = fs.startWorld(t, 33)
			} else {
				s = newTestServer(t)
			}
			s.DebugFlattenWorld()
			s.Join("fp", "guest")
			sum := s.WorldSummary("")
			ex, ey := sum.SpawnX+2, sum.SpawnY
			obj, err := s.PlaceObject(ObjectSpec{
				Kind: storage.ObjectEnemyGroup, Name: "removed choir",
				X: &ex, Y: &ey, Data: json.RawMessage(`{"count":2,"level":1}`),
			})
			gave(t, err, "place enemy for removal fight")
			s.playersMu.Lock()
			s.players["fp"].X, s.players["fp"].Y = ex-1, ey
			s.playersMu.Unlock()
			if _, ok := s.Move("fp", 1, 0); !ok {
				t.Fatal("move onto enemy failed")
			}
			before := s.Command("fp", "noop", 0)
			if before.Fight == nil || before.Fight.Name != "removed choir" {
				t.Fatalf("fight did not open against placed enemy: %+v", before.Fight)
			}

			if err := s.RemoveObject(obj.ID); err != nil {
				t.Fatalf("RemoveObject enemy during fight: %v", err)
			}
			s.playersMu.Lock()
			_, open := s.state.fights["fp"]
			live := len(s.state.enemies)
			s.playersMu.Unlock()
			if open || live != 0 {
				t.Fatalf("removal left stale fight/enemy: open=%v enemies=%d", open, live)
			}
			if got := len(s.Enemies()); got != 0 {
				t.Fatalf("removed enemy still listed: %+v", s.Enemies())
			}
			if loaded && fs.has(obj.ID) {
				t.Fatalf("removal left persisted enemy row: %+v", fs.rows)
			}
			if len(s.Objects()) != 0 {
				t.Fatalf("removal left authored listing: %+v", s.Objects())
			}
			after := s.Command("fp", "attack", 0)
			if after.Fight != nil || len(after.Events) == 0 {
				t.Fatalf("attack after enemy removal: fight=%+v events=%v", after.Fight, after.Events)
			}
			if joined := strings.Join(after.Events, "\n"); !strings.Contains(joined, "nothing hostile") &&
				!strings.Contains(joined, "gone") {
				t.Fatalf("unexpected post-removal attack event: %v", after.Events)
			}
		})
	}
}

// WP-14: malformed village item payloads are rejected at tool-write time
// (PlaceObject/UpdateObject -> validateVillageData), while boundary-valid
// payloads still pass. Full replay skip-on-load coverage lives in
// store_test.go/item_test.go.
func TestVillageItemValidationToolWrite(t *testing.T) {
	validGear := func() map[string]any {
		return map[string]any{
			"id": "ashfen:ward", "name": "ward", "desc": "guards",
			"price": 5, "kind": "gear", "effect": "def:+1",
		}
	}
	validPotion := func() map[string]any {
		return map[string]any{
			"id": "ashfen:tincture", "name": "tincture", "desc": "heals",
			"price": 5, "kind": "potion", "effect": "hp:+8", "inv": "ashfen tinctures",
		}
	}
	makePayload := func(items []map[string]any) json.RawMessage {
		raw, err := json.Marshal(map[string]any{"items": items})
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		return raw
	}
	// boundary-valid: price 0, max board, 32 items all unique
	if err := validateVillageData("ashfen", makePayload([]map[string]any{{
		"id": "ashfen:free", "name": "free sample", "desc": "tiny",
		"price": 0, "kind": "potion", "effect": "mana:+50", "inv": "free samples",
	}})); err != nil {
		t.Fatalf("boundary-valid price-0 potion rejected: %v", err)
	}
	many := make([]map[string]any, 0, maxVillageItems)
	for i := 0; i < maxVillageItems; i++ {
		many = append(many, map[string]any{
			"id": fmt.Sprintf("ashfen:item%d", i), "name": "thing", "desc": "d",
			"price": 1, "kind": "gear", "effect": "atk:+1",
		})
	}
	if err := validateVillageData("ashfen", makePayload(many)); err != nil {
		t.Fatalf("32-item village rejected: %v", err)
	}

	cases := []struct {
		name  string
		items []map[string]any
	}{
		{"negative_price", []map[string]any{func() map[string]any {
			it := validGear()
			it["price"] = -1
			return it
		}()}},
		{"price_over_max", []map[string]any{func() map[string]any {
			it := validGear()
			it["price"] = maxItemPrice + 1
			return it
		}()}},
		{"unknown_kind", []map[string]any{func() map[string]any {
			it := validGear()
			it["kind"] = "relic"
			return it
		}()}},
		{"gear_effect_over", []map[string]any{func() map[string]any {
			it := validGear()
			it["effect"] = "atk:+6"
			return it
		}()}},
		{"gear_effect_negative", []map[string]any{func() map[string]any {
			it := validGear()
			it["effect"] = "def:-1"
			return it
		}()}},
		{"gear_effect_unknown", []map[string]any{func() map[string]any {
			it := validGear()
			it["effect"] = "luck:+2"
			return it
		}()}},
		{"potion_effect_over", []map[string]any{func() map[string]any {
			it := validPotion()
			it["effect"] = "hp:+51"
			return it
		}()}},
		{"potion_effect_mana_over", []map[string]any{func() map[string]any {
			it := validPotion()
			it["effect"] = "mana:+51"
			return it
		}()}},
		{"potion_empty_inv", []map[string]any{func() map[string]any {
			it := validPotion()
			it["inv"] = "  "
			return it
		}()}},
		{"potion_control_inv", []map[string]any{func() map[string]any {
			it := validPotion()
			it["inv"] = "bad\x00key"
			return it
		}()}},
		{"potion_reserved_inv", []map[string]any{func() map[string]any {
			it := validPotion()
			it["inv"] = "dark potions"
			return it
		}()}},
		{"duplicate_ids", []map[string]any{validGear(), validGear()}},
		{"duplicate_inv", []map[string]any{
			func() map[string]any {
				it := validPotion()
				it["id"] = "ashfen:p1"
				it["inv"] = "same key"
				return it
			}(),
			func() map[string]any {
				it := validPotion()
				it["id"] = "ashfen:p2"
				it["inv"] = "same key"
				return it
			}(),
		}},
		{"unprefixed_id", []map[string]any{func() map[string]any {
			it := validGear()
			it["id"] = "ward"
			return it
		}()}},
		{"oversized_name", []map[string]any{func() map[string]any {
			it := validGear()
			it["name"] = strings.Repeat("x", displayTextMaxRunes+1)
			return it
		}()}},
		{"oversized_desc", []map[string]any{func() map[string]any {
			it := validGear()
			it["desc"] = strings.Repeat("y", displayTextMaxRunes+1)
			return it
		}()}},
	}
	overLimit := make([]map[string]any, 0, maxVillageItems+1)
	for i := 0; i < maxVillageItems+1; i++ {
		overLimit = append(overLimit, map[string]any{
			"id": fmt.Sprintf("ashfen:over%d", i), "name": "thing", "desc": "d",
			"price": 1, "kind": "gear", "effect": "atk:+1",
		})
	}
	cases = append(cases, struct {
		name  string
		items []map[string]any
	}{"over_32_items", overLimit})

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := validateVillageData("ashfen", makePayload(tc.items)); err == nil {
				t.Fatalf("validateVillageData accepted %s", tc.name)
			}
		})
	}

	// Global ID shadowing (village named "potion", id "potion:dark").
	if err := validateVillageData("potion", makePayload([]map[string]any{{
		"id": "potion:dark", "name": "fake dark", "desc": "d",
		"price": 1, "kind": "potion", "effect": "hp:+8", "inv": "fake darks",
	}})); err == nil {
		t.Fatal("local item shadowing a global id must be rejected")
	}

	// The same rejection rides PlaceObject's village path and leaves no
	// authored row behind.
	s := NewServerWorld(WorldSpec{Name: "ashfen", Seed: 20260909, WW: WorldW, WH: WorldH})
	fs := newFakeStore(5)
	s.AttachWorldStore(fs, 5)
	x, y := 40, 20
	bad := validGear()
	bad["price"] = -5
	if _, err := s.PlaceObject(ObjectSpec{
		Kind: storage.ObjectVillage, Name: "ashfen", X: &x, Y: &y, Radius: 4,
		Data: makePayload([]map[string]any{bad}),
	}); err == nil {
		t.Fatal("PlaceObject accepted village with negative-price item")
	}
	if len(fs.rows) != 0 {
		t.Fatalf("rejected village item still persisted a row: %+v", fs.rows)
	}
}

// --- WP-16 tools.go validation/lifecycle hunks --------------------------------

func TestVillageToolValidationRosterAndQuestBounds(t *testing.T) {
	type npcMap = map[string]any
	payloadWithNPCs := func(npcs []npcMap) json.RawMessage {
		t.Helper()
		raw, err := json.Marshal(map[string]any{"npcs": npcs})
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		return raw
	}
	questNpc := func(name string, q map[string]any) npcMap {
		return npcMap{
			"type": "villager", "name": name, "x": 3, "y": 2,
			"convo": []map[string]any{{"text": "a task", "quest": q}},
		}
	}
	validQuest := func() map[string]any {
		return map[string]any{
			"title": "lamps", "objective": "kill", "target": "wights",
			"count": 1, "reward_coins": 0, "reward_xp": 0,
		}
	}
	// Boundary-valid roster (32 unique) and boundary-valid quest (count 20,
	// reward 500 each) must pass.
	boundaryNPCs := make([]npcMap, 0, maxTownNPCs)
	for i := 0; i < maxTownNPCs; i++ {
		boundaryNPCs = append(boundaryNPCs, npcMap{
			"type": "villager", "name": fmt.Sprintf("Folk %02d", i), "x": 2, "y": 2,
		})
	}
	if err := validateVillageData("bounds", payloadWithNPCs(boundaryNPCs)); err != nil {
		t.Fatalf("boundary 32-npc village rejected: %v", err)
	}
	maxQ := validQuest()
	maxQ["count"] = maxQuestCount
	maxQ["reward_coins"] = maxQuestReward
	maxQ["reward_xp"] = maxQuestReward
	if err := validateVillageData("bounds", payloadWithNPCs([]npcMap{questNpc("Rosie", maxQ)})); err != nil {
		t.Fatalf("boundary max quest rejected: %v", err)
	}

	overNPCs := append(append([]npcMap{}, boundaryNPCs...), npcMap{
		"type": "villager", "name": "Overflow", "x": 2, "y": 2,
	})
	bad := []struct {
		name    string
		payload json.RawMessage
	}{
		{"over_32_npcs", payloadWithNPCs(overNPCs)},
		{"duplicate_npc_names", payloadWithNPCs([]npcMap{
			{"type": "villager", "name": "Rosie", "x": 2, "y": 2},
			{"type": "villager", "name": "  Rosie  ", "x": 3, "y": 2},
		})},
		{"bad_objective", payloadWithNPCs([]npcMap{questNpc("Rosie", func() map[string]any {
			q := validQuest()
			q["objective"] = "dance"
			return q
		}())})},
		{"empty_objective", payloadWithNPCs([]npcMap{questNpc("Rosie", func() map[string]any {
			q := validQuest()
			q["objective"] = " "
			return q
		}())})},
		{"count_zero", payloadWithNPCs([]npcMap{questNpc("Rosie", func() map[string]any {
			q := validQuest()
			q["count"] = 0
			return q
		}())})},
		{"count_over", payloadWithNPCs([]npcMap{questNpc("Rosie", func() map[string]any {
			q := validQuest()
			q["count"] = maxQuestCount + 1
			return q
		}())})},
		{"coins_negative", payloadWithNPCs([]npcMap{questNpc("Rosie", func() map[string]any {
			q := validQuest()
			q["reward_coins"] = -1
			return q
		}())})},
		{"coins_over", payloadWithNPCs([]npcMap{questNpc("Rosie", func() map[string]any {
			q := validQuest()
			q["reward_coins"] = maxQuestReward + 1
			return q
		}())})},
		{"xp_negative", payloadWithNPCs([]npcMap{questNpc("Rosie", func() map[string]any {
			q := validQuest()
			q["reward_xp"] = -1
			return q
		}())})},
		{"xp_over", payloadWithNPCs([]npcMap{questNpc("Rosie", func() map[string]any {
			q := validQuest()
			q["reward_xp"] = maxQuestReward + 1
			return q
		}())})},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			if err := validateVillageData("bounds", tc.payload); err == nil {
				t.Fatalf("validateVillageData accepted %s", tc.name)
			}
		})
	}

	// The same bounds reject at PlaceObject time without persisting a row.
	s := NewServerWorld(WorldSpec{Name: "bounds", Seed: 20260909, WW: WorldW, WH: WorldH})
	fs := newFakeStore(5)
	s.AttachWorldStore(fs, 5)
	x, y := 30, 6
	badPayload := payloadWithNPCs([]npcMap{questNpc("Rosie", func() map[string]any {
		q := validQuest()
		q["reward_coins"] = maxQuestReward + 1
		return q
	}())})
	if _, err := s.PlaceObject(ObjectSpec{
		Kind: storage.ObjectVillage, Name: "bounds", X: &x, Y: &y, Radius: 4, Data: badPayload,
	}); err == nil {
		t.Fatal("PlaceObject accepted out-of-bounds quest reward")
	}
	if len(fs.rows) != 0 {
		t.Fatalf("rejected quest village persisted a row: %+v", fs.rows)
	}
}

func TestVillageOnVillageAnchorRejected(t *testing.T) {
	s := NewServerWorld(WorldSpec{Name: "anchors", Seed: 20260909, WW: WorldW, WH: WorldH})
	s.DebugFlattenWorld()
	sum := s.WorldSummary("")
	x, y := sum.SpawnX+5, sum.SpawnY
	first, err := s.PlaceObject(ObjectSpec{
		Kind: storage.ObjectVillage, Name: "firsthold", X: &x, Y: &y, Radius: 4,
		Data: json.RawMessage(`{"npcs":[]}`),
	})
	if err != nil {
		t.Fatalf("place first village: %v", err)
	}
	if _, err := s.PlaceObject(ObjectSpec{
		Kind: storage.ObjectVillage, Name: "secondhold", X: &x, Y: &y, Radius: 4,
		Data: json.RawMessage(`{"npcs":[]}`),
	}); err == nil {
		t.Fatal("village-on-village anchor must be rejected")
	} else if !strings.Contains(err.Error(), "claims") {
		t.Fatalf("village anchor rejection text unexpected: %v", err)
	}
	// Hostile placement on the claimed town door stays rejected with the
	// existing compatible error text.
	if _, err := s.PlaceObject(ObjectSpec{
		Kind: storage.ObjectEnemyGroup, Name: "door squatter", X: &x, Y: &y,
		Data: json.RawMessage(`{"count":1,"level":1}`),
	}); err == nil {
		t.Fatal("hostile anchor on claimed town door must be rejected")
	} else if !strings.Contains(err.Error(), "town door claims that tile") {
		t.Fatalf("door rejection text changed: %v", err)
	}
	if len(s.Objects()) != 1 {
		t.Fatalf("rejected duplicate village left authored rows: %+v", s.Objects())
	}
	if got := s.townAt(x, y); got != first.ID {
		t.Fatalf("claimed anchor resolves to %d, want %d", got, first.ID)
	}
	// Anchorless village placement retries away from existing anchors.
	third, err := s.PlaceObject(ObjectSpec{
		Kind: storage.ObjectVillage, Name: "thirdhold", Radius: 4,
		Data: json.RawMessage(`{"npcs":[]}`),
	})
	if err != nil {
		t.Fatalf("anchorless village after existing town failed: %v", err)
	}
	if third.X == x && third.Y == y {
		t.Fatalf("anchorless village collided with existing anchor (%d,%d)", x, y)
	}
}

func TestVillageKindTransitionCleansTownState(t *testing.T) {
	s := NewServerWorld(WorldSpec{Name: "transition", Seed: 20260909, WW: WorldW, WH: WorldH})
	s.DebugFlattenWorld()
	s.Join("fp", "guest")
	p := s.players["fp"]
	row := storage.WorldObject{
		ID: 7, Kind: storage.ObjectVillage, Name: "formerhold",
		HomeX: 25, HomeY: 6, Radius: 4,
		Payload: json.RawMessage(`{
			"items":[{"id":"formerhold:embercask","name":"ember cask","desc":"warm",
			          "price":3,"kind":"potion","effect":"hp:+8","inv":"former casks"}],
			"npcs":[
				{"type":"innkeep","name":"Dunna","x":3,"y":2},
				{"type":"storekeep","name":"Vex","x":4,"y":3,"wares":["formerhold:embercask"]},
				{"type":"villager","name":"Rosie","x":6,"y":3}
			]}`),
	}
	s.registerTown(row)
	tc := s.townOrBuild(7)
	if _, ok := s.itemRegistry().spec("formerhold:embercask"); !ok {
		t.Fatal("fixture local item not registered")
	}
	s.enterTown(p, 7)
	shopIdx, innIdx := -1, -1
	for i, d := range tc.Dots {
		if d.Name == "Vex" {
			shopIdx = i
		}
		if d.Name == "Dunna" {
			innIdx = i
		}
	}
	s.offerStay(p, tc, innIdx)
	s.openStore(p, townStoreKey(7, "Vex"), s.tshopFor(tc, shopIdx))
	if s.stores[townStoreKey(7, "Vex")] == nil || s.storeOf["fp"] == "" || s.stayOffers["fp"] == nil {
		t.Fatal("fixture town-bound state not mounted")
	}
	newRow := row
	newRow.Kind = storage.ObjectMerchant
	newRow.Name = "formerhold peddler"
	s.playersMu.Lock()
	s.commitUpdatedLocked(newRow, row)
	s.playersMu.Unlock()

	if _, ok := s.townRows[7]; ok {
		t.Fatal("kind transition left townRows entry")
	}
	if _, ok := s.towns[7]; ok {
		t.Fatal("kind transition left warm TownState")
	}
	if _, ok := s.itemRegistry().spec("formerhold:embercask"); ok {
		t.Fatal("kind transition left town-local item registered")
	}
	for k := range s.stores {
		if strings.HasPrefix(k, "town:7:") {
			t.Fatalf("kind transition left store %q", k)
		}
	}
	if len(s.storeOf) != 0 || len(s.talks) != 0 || len(s.stays) != 0 || len(s.stayOffers) != 0 {
		t.Fatalf("kind transition left town overlays: storeOf=%v talks=%v stays=%v offers=%v",
			s.storeOf, s.talks, s.stays, s.stayOffers)
	}
	got, ok := s.State("fp")
	if !ok {
		t.Fatal("player vanished during kind transition")
	}
	if got.townRef != nil {
		t.Fatalf("player townRef survived kind transition: %+v", got.townRef)
	}
}
