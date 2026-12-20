// Package smokes keeps the stored API-level smoke tests. A smoke is a
// plain Go test composable with the smoketest.Env runner. By default the
// suite runs against an in-process standalone stack with a pinned seed
// (no server needed); set GAME_SMOKE_URL (and AIMUD_ADMIN_TOKEN) to run
// against a deployed server, or GAME_SMOKE_LIVE_ONLY=1 to forbid the
// standalone fallback. Unreachable live targets fail loudly.
package smokes

import (
	"net/http"
	"testing"

	"github.com/sp4aceman/ai-mud/internal/game"
	"github.com/sp4aceman/ai-mud/tests/smoketest"
)

// Smoke is one registered scenario. Registration order is display order
// only: every scenario is self-contained and cleans up its own mutations.
type Smoke struct {
	Name string
	Run  func(t *testing.T, env smoketest.Env)
}

var registry = []Smoke{
	{"healthz_and_world_summary", smokeHealthAndSummary},
	{"spawn_group_reflects_world", smokeSpawnReflects},
	{"announce_accepted", smokeAnnounce},
	{"despawn_removed", smokeDespawn},
	{"persisted_world_marker", smokePersistedWorldMarker},
	// Part 3: authored placements (world_objects) over the tool surface
	{"place_object_readback", smokePlaceReadback},
	{"terrain_edit_applies", smokeTerrainEdit},
	{"patch_update_replays", smokePatchUpdate},
	{"remove_object_roundtrip", smokeRemoveRoundtrip},
	// Slice 5: the item registry + town store authoring surface
	{"town_store_authored_counter", smokeTownStoreAuthoring},
	{"town_store_namespace_rejected", smokeTownStoreNamespaceRejected},
	{"door_tile_rejects_hostile_anchor", smokeDoorTileRejectsHostileAnchor},
}

func TestSmokeSuite(t *testing.T) {
	runPrefix = newRunPrefix()
	env := smoketest.New(t)
	for _, s := range registry {
		s := s
		t.Run(s.Name, func(t *testing.T) {
			s.Run(t, env.WithT(t))
		})
	}
	t.Run("no_residue_after_run", func(t *testing.T) {
		assertNoResidue(t, env.WithT(t))
	})
}

// smokeHealthAndSummary: the live server answers both reads.
func smokeHealthAndSummary(t *testing.T, env smoketest.Env) {
	status := env.Do("GET", "/healthz", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("healthz status = %d, want 200", status)
	}
	sum := envWorld(t, env)
	if sum.W <= 0 || sum.H <= 0 {
		t.Fatalf("world dims: %+v", sum)
	}
	if sum.EnemyCount == 0 {
		t.Fatalf("world has no hostile groups (spawn doors opened?): %+v", sum)
	}
	if len(sum.EnemyNames) != sum.EnemyCount {
		t.Fatalf("world summary enemy names (%d) disagree with enemy count %d", len(sum.EnemyNames), sum.EnemyCount)
	}
}

// smokeSpawnReflects: a tool-spawned group becomes visible in the
// world readback with exactly the spec'd name/count/level, as a real
// new live row (asserted by ID, not by absolute enemy-count arithmetic).
func smokeSpawnReflects(t *testing.T, env smoketest.Env) {
	before := worldEnemies(t, env)
	beforeIDs := enemyIDSet(before)

	name := uniqueName("group")
	e := spawnRef(t, env, game.SpawnEnemyGroupSpec{Name: name, Count: 2, Level: 1})
	if e.Name != name || e.Count != 2 || e.Level != 1 {
		t.Fatalf("spec not honored: %+v", e)
	}
	if _, existed := beforeIDs[e.ID]; existed {
		t.Fatalf("spawn reused an existing enemy id %d", e.ID)
	}

	after := worldEnemies(t, env)
	row, ok := findEnemyByID(after, e.ID)
	if !ok {
		t.Fatalf("spawned group id=%d missing from readback: %+v", e.ID, after)
	}
	if row.Name != name || row.Count != 2 || row.Level != 1 {
		t.Fatalf("readback disagrees with spawn spec: %+v", row)
	}

	sum := envWorld(t, env)
	assertInServedRect(t, sum, "spawned group", row.X, row.Y)
	if countName(sum.EnemyNames, name) != 1 {
		t.Fatalf("spawned group name %q appears %d times in summary, want 1: %+v",
			name, countName(sum.EnemyNames, name), sum.EnemyNames)
	}
	env.Log("spawned and read back id=%d", e.ID)
}

// smokeAnnounce: the announce tool returns accepted (visible to players)
// and rejects an empty announcement with a reason. Announcements are
// transient world events with no readback/delete API, so the text is
// namespaced by the run prefix instead.
func smokeAnnounce(t *testing.T, env smoketest.Env) {
	var ack struct {
		Status string `json:"status"`
	}
	status := env.Do("POST", "/api/world/announce",
		map[string]string{"text": uniqueName("announce") + " smoke suite passed through"}, &ack)
	if status != http.StatusAccepted {
		t.Fatalf("announce status = %d, want 202", status)
	}
	if ack.Status != "announced" {
		t.Fatalf("announce reply = %+v, want status=announced", ack)
	}
	expectAPIError(t, env, http.MethodPost, "/api/world/announce",
		map[string]string{"text": ""}, http.StatusBadRequest, "text required")
}

// smokeDespawn: despawning removes the exact group the test spawned,
// leaves other groups alone, and a second despawn is a clean 404.
func smokeDespawn(t *testing.T, env smoketest.Env) {
	before := worldEnemies(t, env)
	name := uniqueName("despawn")
	e := spawnRef(t, env, game.SpawnEnemyGroupSpec{Name: name, Count: 1, Level: 1})
	if _, ok := findEnemyByID(worldEnemies(t, env), e.ID); !ok {
		t.Fatalf("spawned group id=%d missing before despawn", e.ID)
	}

	status := env.Do("DELETE", "/api/world/enemies/"+int64String(e.ID), nil, nil)
	if status != http.StatusNoContent {
		t.Fatalf("despawn status = %d, want 204", status)
	}
	after := worldEnemies(t, env)
	if _, ok := findEnemyByID(after, e.ID); ok {
		t.Fatalf("group %d survived despawn", e.ID)
	}
	for _, r := range before {
		if r.ID == e.ID {
			continue
		}
		if _, ok := findEnemyByID(after, r.ID); !ok {
			t.Fatalf("despawn removed unrelated group %d (%s)", r.ID, r.Name)
		}
	}
	if sum := envWorld(t, env); countName(sum.EnemyNames, name) != 0 {
		t.Fatalf("despawned group name %q still in world summary: %+v", name, sum.EnemyNames)
	}

	expectAPIError(t, env, http.MethodDelete, "/api/world/enemies/"+int64String(e.ID),
		nil, http.StatusNotFound, "enemy group not found")
	if after2 := worldEnemies(t, env); len(after2) != len(after) {
		t.Fatalf("failed second despawn changed enemy roster: %d -> %d", len(after), len(after2))
	}
}

// smokePersistedWorldMarker proves authored rows actually round-trip
// through the HTTP surface: create → readback + live apply + version
// bump, update → readback + live re-apply + version bump, remove →
// absent from readback/live world + version bump. (The HTTP API has no
// restart/replay endpoint; full persisted-restart replay is covered by
// the game package persistence tests.)
func smokePersistedWorldMarker(t *testing.T, env smoketest.Env) {
	before := envWorld(t, env)
	name := uniqueName("pm-marker")
	obj := placeObject(t, env, map[string]any{
		"kind": "enemy_group", "name": name,
		"data": map[string]int{"count": 2, "level": 1},
	})

	rows := worldObjects(t, env, "enemy_group")
	row, ok := findObject(rows, obj.ID)
	if !ok || row.Name != name || row.Kind != "enemy_group" {
		t.Fatalf("created marker row missing/mismatched: %+v (want id=%d name=%q)", rows, obj.ID, name)
	}
	enemies := worldEnemies(t, env)
	en, ok := findEnemy(enemies, name)
	if !ok || en.Count != 2 || en.Level != 1 {
		t.Fatalf("created marker not applied live: %+v", enemies)
	}
	afterCreate := envWorld(t, env)
	if afterCreate.Version <= before.Version {
		t.Fatalf("create did not bump world version: %d -> %d", before.Version, afterCreate.Version)
	}
	assertInServedRect(t, afterCreate, "persisted marker", row.X, row.Y)

	updatedName := uniqueName("pm-updated")
	env.Do(http.MethodPatch, "/api/world/objects/"+int64String(obj.ID), map[string]any{
		"name": updatedName,
		"data": map[string]int{"count": 4, "level": 3},
	}, nil)
	rows = worldObjects(t, env, "enemy_group")
	row, ok = findObject(rows, obj.ID)
	if !ok || row.Name != updatedName || row.Kind != "enemy_group" {
		t.Fatalf("updated marker row missing/mismatched: %+v", rows)
	}
	enemies = worldEnemies(t, env)
	en, ok = findEnemy(enemies, updatedName)
	if !ok || en.Count != 4 || en.Level != 3 {
		t.Fatalf("updated marker not re-applied live: %+v", enemies)
	}
	if _, stale := findEnemy(enemies, name); stale {
		t.Fatalf("old marker name %q survived update: %+v", name, enemies)
	}
	afterUpdate := envWorld(t, env)
	if afterUpdate.Version <= afterCreate.Version {
		t.Fatalf("update did not bump world version: %d -> %d", afterCreate.Version, afterUpdate.Version)
	}

	status := env.Do(http.MethodDelete, "/api/world/objects/"+int64String(obj.ID), nil, nil)
	if status != http.StatusNoContent {
		t.Fatalf("remove marker status = %d, want 204", status)
	}
	if _, ok := findObject(worldObjects(t, env, "enemy_group"), obj.ID); ok {
		t.Fatal("removed marker row still listed")
	}
	if _, ok := findEnemy(worldEnemies(t, env), updatedName); ok {
		t.Fatal("removed marker still live")
	}
	afterDelete := envWorld(t, env)
	if afterDelete.Version <= afterUpdate.Version {
		t.Fatalf("remove did not bump world version: %d -> %d", afterUpdate.Version, afterDelete.Version)
	}
	env.Log("marker cycle id=%d create/update/remove reflected", obj.ID)
}

// smokePlaceReadback: a placed object comes back through the objects
// route with its kind/name/anchor, shows up applied in the live world,
// and sits inside the served rect (including the upper edge).
func smokePlaceReadback(t *testing.T, env smoketest.Env) {
	name := uniqueName("authored-band")
	obj := placeObject(t, env, map[string]any{
		"kind": "enemy_group", "name": name,
		"data": map[string]int{"count": 2, "level": 1},
	})
	if obj.ID == 0 {
		t.Fatal("placed object has no id")
	}
	if obj.Kind != "enemy_group" || obj.Name != name {
		t.Fatalf("placement summary mismatch: %+v", obj)
	}

	sum := envWorld(t, env)
	assertInServedRect(t, sum, "placed object", obj.X, obj.Y)

	rows := worldObjects(t, env, "enemy_group")
	row, ok := findObject(rows, obj.ID)
	if !ok {
		t.Fatalf("placed object missing from readback: %+v", rows)
	}
	if row.Name != name || row.Kind != "enemy_group" {
		t.Fatalf("placed object readback mismatch: %+v", row)
	}
	assertInServedRect(t, sum, "place readback row", row.X, row.Y)

	en, ok := findEnemy(worldEnemies(t, env), name)
	if !ok || en.Count != 2 || en.Level != 1 {
		t.Fatalf("placed enemy group not applied live: %+v", en)
	}
	assertInServedRect(t, sum, "placed live enemy", en.X, en.Y)
	env.Log("authored %s id=%d at %d,%d", obj.Kind, obj.ID, obj.X, obj.Y)
}

// smokeTerrainEdit: the terrain verb accepts a glyph patch, the tile
// actually changes, the edit row is listed, and a bad payload is a 400
// with an error reason and no state change.
func smokeTerrainEdit(t *testing.T, env smoketest.Env) {
	sum := envWorld(t, env)
	x, y := sum.SpawnX, sum.SpawnY
	assertInServedRect(t, sum, "terrain probe tile", x, y)
	original := windowTile(t, env, x, y)
	marker := "T"
	if original == marker {
		marker = "="
	}

	name := uniqueName("terrain-edit")
	obj := placeTerrainEdit(t, env, name, []game.TileEdit{{X: x, Y: y, G: marker}})
	if obj.ID == 0 {
		t.Fatal("edit row has no id")
	}
	if obj.Kind != "edit" || obj.Name != name {
		t.Fatalf("edit readback mismatch: %+v", obj)
	}
	if got := windowTile(t, env, x, y); got != marker {
		t.Fatalf("terrain tile %d,%d = %q, want patched glyph %q (original %q)", x, y, got, marker, original)
	}
	rows := worldObjects(t, env, "edit")
	row, ok := findObject(rows, obj.ID)
	if !ok || row.Name != name || row.Kind != "edit" {
		t.Fatalf("edit row missing from readback: %+v", rows)
	}

	expectAPIError(t, env, http.MethodPost, "/api/world/terrain",
		map[string]any{"name": uniqueName("bad-edit")}, http.StatusBadRequest, "tiles must be a non-empty")
	if got := windowTile(t, env, x, y); got != marker {
		t.Fatalf("rejected terrain edit changed tile %d,%d: %q, want %q", x, y, got, marker)
	}
	afterRows := worldObjects(t, env, "edit")
	if len(afterRows) != len(rows) {
		t.Fatalf("rejected terrain edit changed edit rows: %d -> %d", len(rows), len(afterRows))
	}
	if _, ok := findObject(afterRows, obj.ID); !ok {
		t.Fatalf("rejected terrain edit removed the existing edit row: %+v", afterRows)
	}
	env.Log("edit row id=%d patched tile %d,%d to %q", obj.ID, x, y, marker)
}

// smokePatchUpdate: an update lands, the readback shows the patched
// name/content, and the live enemy group reflects the patched payload.
func smokePatchUpdate(t *testing.T, env smoketest.Env) {
	name := uniqueName("patchable-band")
	obj := smokePlaceReadbackObj(t, env, name)
	en, ok := findEnemy(worldEnemies(t, env), name)
	if !ok || en.Count != 2 || en.Level != 1 {
		t.Fatalf("initial placed enemy missing/mismatched: %+v", en)
	}

	updatedName := uniqueName("patched-band")
	env.Do(http.MethodPatch, "/api/world/objects/"+int64String(obj.ID), map[string]any{
		"name": updatedName,
		"data": map[string]int{"count": 4, "level": 3},
	}, nil)

	rows := worldObjects(t, env, "enemy_group")
	row, ok := findObject(rows, obj.ID)
	if !ok {
		t.Fatalf("patched object vanished from readback: %+v", rows)
	}
	if row.Name != updatedName || row.Kind != "enemy_group" {
		t.Fatalf("patched row readback mismatch: %+v", row)
	}
	assertInServedRect(t, envWorld(t, env), "patched object", row.X, row.Y)

	enemies := worldEnemies(t, env)
	en, ok = findEnemy(enemies, updatedName)
	if !ok || en.Count != 4 || en.Level != 3 {
		t.Fatalf("patched payload not reflected live: %+v", enemies)
	}
	if _, stale := findEnemy(enemies, name); stale {
		t.Fatalf("old patched name %q still live: %+v", name, enemies)
	}

	expectAPIError(t, env, http.MethodPatch, "/api/world/objects/999999999999",
		map[string]any{"radius": 1}, http.StatusNotFound, "authored object not found")
	rowAfter, ok := findObject(worldObjects(t, env, "enemy_group"), obj.ID)
	if !ok || rowAfter.Name != updatedName {
		t.Fatalf("failed patch changed existing row: %+v", rowAfter)
	}
	env.Log("patched id=%d name=%q", row.ID, row.Name)
}

// smokeRemoveRoundtrip: removing a placement kills the row and its live
// dot, and a second removal is a clean not-found that changes nothing.
func smokeRemoveRoundtrip(t *testing.T, env smoketest.Env) {
	name := uniqueName("remove-me")
	obj := smokePlaceReadbackObj(t, env, name)
	if _, ok := findEnemy(worldEnemies(t, env), name); !ok {
		t.Fatalf("placed enemy %q missing before removal", name)
	}

	status := env.Do(http.MethodDelete, "/api/world/objects/"+int64String(obj.ID), nil, nil)
	if status != http.StatusNoContent {
		t.Fatalf("remove object status = %d, want 204", status)
	}
	if _, ok := findObject(worldObjects(t, env), obj.ID); ok {
		t.Fatalf("removed object still listed: %+v", obj)
	}
	if _, ok := findEnemy(worldEnemies(t, env), name); ok {
		t.Fatalf("removed object's live enemy %q still present", name)
	}

	expectAPIError(t, env, http.MethodDelete, "/api/world/objects/"+int64String(obj.ID),
		nil, http.StatusNotFound, "authored object not found")
	if _, ok := findObject(worldObjects(t, env), obj.ID); ok {
		t.Fatalf("failed second removal resurrected/listed object %d", obj.ID)
	}
	if _, ok := findEnemy(worldEnemies(t, env), name); ok {
		t.Fatalf("failed second removal resurrected enemy %q", name)
	}
	env.Log("removed cleanly id=%d", obj.ID)
}

// smokeTownStoreAuthoring (slice 5): a village row carries ONE item
// registry shape — town-local specs (ids prefixed by the row's own
// name) plus per-NPC wares refs resolving through the global list.
// The smoke authors the full items/npcs/wares payload, asserts the row
// and its painted town gate are visible, then removes its own row.
func smokeTownStoreAuthoring(t *testing.T, env smoketest.Env) {
	town := uniqueName("quay")
	itemID := town + ":embercask"
	// The helper probes an open tile for the anchor (never a seed-pinned
	// coordinate) and restores the tile's prior glyph on cleanup.
	obj := placeVillage(t, env, town, 4, map[string]any{
		"items": []map[string]any{
			{"id": itemID, "name": "ember cask",
				"desc": "pours slow", "price": 15,
				"kind": "potion", "effect": "hp:+6", "inv": "ember casks"},
		},
		"npcs": []map[string]any{
			{"type": "storekeep", "name": "Quinn", "x": 4, "y": 3,
				"wares": []string{"potion:dark", itemID}},
		},
	})
	if obj.Kind != "village" || obj.Name != town {
		t.Fatalf("village placement summary mismatch: %+v", obj)
	}
	sum := envWorld(t, env)
	assertInServedRect(t, sum, "village row", obj.X, obj.Y)

	rows := worldObjects(t, env, "village")
	row, ok := findObject(rows, obj.ID)
	if !ok || row.Name != town || row.Kind != "village" {
		t.Fatalf("village row missing from readback: %+v", rows)
	}
	assertInServedRect(t, sum, "village readback", row.X, row.Y)

	if got := windowTile(t, env, obj.X, obj.Y); got != "町" {
		t.Fatalf("village gate at %d,%d = %q, want 町", obj.X, obj.Y, got)
	}

	status := env.Do(http.MethodDelete, "/api/world/objects/"+int64String(obj.ID), nil, nil)
	if status != http.StatusNoContent {
		t.Fatalf("remove village status = %d, want 204", status)
	}
	after := worldObjects(t, env, "village")
	if _, ok := findObject(after, obj.ID); ok {
		t.Fatalf("the authored row survived its own removal: %+v", after)
	}
	if _, ok := findObjectByName(after, town); ok {
		t.Fatalf("the authored village name %q survived removal: %+v", town, after)
	}
	env.Log("town-store row authored and removed id=%d", obj.ID)
}

// smokeTownStoreNamespaceRejected: the no-collision rule is tool-time.
// A local item whose ID lacks the row's own town prefix must fail with
// a clear reason and leave the world unchanged.
func smokeTownStoreNamespaceRejected(t *testing.T, env smoketest.Env) {
	town := uniqueName("nohold")
	before := worldObjects(t, env, "village")
	try := map[string]any{
		"kind": "village", "name": town, "radius": 3,
		"data": map[string]any{
			"items": []map[string]any{
				{"id": "wardmail", "name": "ward mail", "price": 3,
					"kind": "gear", "effect": "def:+1"},
			},
		},
	}
	expectAPIError(t, env, http.MethodPost, "/api/world/objects", try,
		http.StatusBadRequest, "must be namespaced")
	after := worldObjects(t, env, "village")
	if len(after) != len(before) {
		t.Fatalf("rejected village changed village rows: %d -> %d", len(before), len(after))
	}
	if _, ok := findObjectByName(after, town); ok {
		t.Fatalf("rejected village %q was persisted: %+v", town, after)
	}
	env.Log("unprefixed local item rejected at tool time")
}

// smokeDoorTileRejectsHostile: the no-door-squatting rule (the enemy
// dot composites over the gate glyph — the door renders as an enemy
// while its tile data stays honest). A door anchor is a tool-time 400
// with a reason and no authored/live enemy row.
func smokeDoorTileRejectsHostileAnchor(t *testing.T, env smoketest.Env) {
	town := uniqueName("doorgate")
	v := placeVillage(t, env, town, 4, nil)
	if v.Kind != "village" || v.Name != town {
		t.Fatalf("door village placement mismatch: %+v", v)
	}
	assertInServedRect(t, envWorld(t, env), "door village", v.X, v.Y)
	if got := windowTile(t, env, v.X, v.Y); got != "町" {
		t.Fatalf("village door tile %d,%d = %q, want 町", v.X, v.Y, got)
	}

	enemyName := uniqueName("door-squatter")
	before := worldObjects(t, env, "enemy_group")
	try := map[string]any{
		"kind": "enemy_group", "name": enemyName,
		"x": v.X, "y": v.Y,
		"data": map[string]int{"count": 1, "level": 1},
	}
	expectAPIError(t, env, http.MethodPost, "/api/world/objects", try,
		http.StatusBadRequest, "door claims that tile")
	after := worldObjects(t, env, "enemy_group")
	if len(after) != len(before) {
		t.Fatalf("rejected door squatter changed enemy_group rows: %d -> %d", len(before), len(after))
	}
	if _, ok := findObjectByName(after, enemyName); ok {
		t.Fatalf("rejected door squatter row appeared: %+v", after)
	}
	if _, ok := findEnemy(worldEnemies(t, env), enemyName); ok {
		t.Fatalf("rejected door squatter appeared live: %q", enemyName)
	}
	if got := windowTile(t, env, v.X, v.Y); got != "町" {
		t.Fatalf("rejected door squatter changed gate tile: %q", got)
	}
	env.Log("door anchor rejected at world tile")
}
