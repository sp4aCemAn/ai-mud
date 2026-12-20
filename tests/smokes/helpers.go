package smokes

import (
	crand "crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sp4aceman/ai-mud/internal/game"
	"github.com/sp4aceman/ai-mud/tests/smoketest"
)

// runPrefix is regenerated for every TestSmokeSuite run. Every authored
// name (enemy/object/village/edit) is namespaced under it so concurrent
// or repeated runs against the same live stack cannot collide, and the
// suite can prove it left no residue behind.
var runPrefix = newRunPrefix()

func newRunPrefix() string {
	var b [4]byte
	if _, err := crand.Read(b[:]); err == nil {
		return "smk" + hex.EncodeToString(b[:])
	}
	return fmt.Sprintf("smk%08x", uint32(time.Now().UnixNano()))
}

// uniqueName returns a run-scoped authored display name.
func uniqueName(suffix string) string { return runPrefix + ":" + suffix }

// readback helpers -------------------------------------------------------------

// worldEnemies snapshots the live enemy rows via the tool readback.
func worldEnemies(t *testing.T, env smoketest.Env) []game.EnemySummary {
	t.Helper()
	var rows []game.EnemySummary
	env.Do(http.MethodGet, "/api/world/enemies", nil, &rows)
	return rows
}

// envWorld snapshots the world summary.
func envWorld(t *testing.T, env smoketest.Env) game.WorldSummary {
	t.Helper()
	var sum game.WorldSummary
	env.Do(http.MethodGet, "/api/world", nil, &sum)
	return sum
}

// spawnRef performs a POST spawn, returns the created row, and registers
// cleanup that despawns exactly that group (idempotent: already gone is
// accepted by cleanup). Env.Do fails the test on a non-2xx, so only the
// success path reaches here.
func spawnRef(t *testing.T, env smoketest.Env, spec game.SpawnEnemyGroupSpec) game.Enemy {
	t.Helper()
	var e game.Enemy
	env.Do(http.MethodPost, "/api/world/enemies", spec, &e)
	cleanupEnemy(t, env, e.ID)
	return e
}

// cleanupEnemy removes one live group at test end, tolerating a test
// that already despawned it (404). Any other failure is reported.
func cleanupEnemy(t *testing.T, env smoketest.Env, id int) {
	t.Helper()
	t.Cleanup(func() {
		status, body, err := env.Request(http.MethodDelete, "/api/world/enemies/"+int64String(id), nil)
		if err != nil {
			t.Errorf("cleanup enemy %d: %v", id, err)
			return
		}
		if status != http.StatusNoContent && status != http.StatusNotFound {
			t.Errorf("cleanup enemy %d: DELETE -> %d: %s", id, status, strings.TrimSpace(string(body)))
		}
	})
}

// cleanupObject removes one authored placement at test end, tolerating a
// test that already removed it (404). Any other failure is reported.
func cleanupObject(t *testing.T, env smoketest.Env, id int64) {
	t.Helper()
	t.Cleanup(func() {
		status, body, err := env.Request(http.MethodDelete, "/api/world/objects/"+int64String(id), nil)
		if err != nil {
			t.Errorf("cleanup object %d: %v", id, err)
			return
		}
		if status != http.StatusNoContent && status != http.StatusNotFound {
			t.Errorf("cleanup object %d: DELETE -> %d: %s", id, status, strings.TrimSpace(string(body)))
		}
	})
}

// int64String formats an id of either width for path building.
func int64String[T ~int | ~int64](n T) string { return fmt.Sprintf("%d", n) }

// worldObjects snapshots the authored placements via the objects route.
func worldObjects(t *testing.T, env smoketest.Env, kinds ...string) []game.ObjectSummary {
	t.Helper()
	path := "/api/world/objects"
	if len(kinds) > 0 && kinds[0] != "" {
		path += "?kind=" + kinds[0]
	}
	var rows []game.ObjectSummary
	env.Do(http.MethodGet, path, nil, &rows)
	return rows
}

// placeObject places one authored row, returns its readback, and
// registers cleanup for the created row. The ID must be nonzero (real
// storage IDs are positive; standalone memory IDs are negative).
func placeObject(t *testing.T, env smoketest.Env, body map[string]any) game.ObjectSummary {
	t.Helper()
	var obj game.ObjectSummary
	env.Do(http.MethodPost, "/api/world/objects", body, &obj)
	if obj.ID != 0 {
		cleanupObject(t, env, obj.ID)
	}
	if obj.ID == 0 {
		t.Fatalf("placed object has no id: %+v", obj)
	}
	return obj
}

// smokePlaceReadbackObj is the patch/remove smokes' lean helper: place
// one anchored enemy group under a distinctive name.
func smokePlaceReadbackObj(t *testing.T, env smoketest.Env, name string) game.ObjectSummary {
	t.Helper()
	return placeObject(t, env, map[string]any{
		"kind": "enemy_group", "name": name,
		"data": map[string]int{"count": 2, "level": 1},
	})
}

// placeVillage places a village at a freshly probed open world tile and
// registers cleanup that removes the village row AND restores the tile's
// prior glyph (village placement paints the 町 gate over the terrain, so
// deleting the row alone is not enough to restore the shared world).
func placeVillage(t *testing.T, env smoketest.Env, name string, radius int, data map[string]any) game.ObjectSummary {
	t.Helper()
	x, y, original := pickOpenTile(t, env)
	body := map[string]any{
		"kind": "village", "name": name, "x": x, "y": y, "radius": radius,
	}
	if data != nil {
		body["data"] = data
	}
	var obj game.ObjectSummary
	env.Do(http.MethodPost, "/api/world/objects", body, &obj)
	if obj.ID != 0 {
		t.Cleanup(func() {
			status, respBody, err := env.Request(http.MethodDelete, "/api/world/objects/"+int64String(obj.ID), nil)
			if err != nil {
				t.Errorf("cleanup village %d: %v", obj.ID, err)
				return
			}
			if status != http.StatusNoContent && status != http.StatusNotFound {
				t.Errorf("cleanup village %d: DELETE -> %d: %s", obj.ID, status, strings.TrimSpace(string(respBody)))
				return
			}
			status, respBody, err = env.Request(http.MethodPost, "/api/world/terrain", map[string]any{
				"name":  uniqueName("restore"),
				"tiles": []game.TileEdit{{X: x, Y: y, G: original}},
			})
			if err != nil || status != http.StatusCreated {
				t.Errorf("restore village tile after %d: status=%d err=%v body=%s", obj.ID, status, err, strings.TrimSpace(string(respBody)))
				return
			}
			var restore game.ObjectSummary
			if err := json.Unmarshal(respBody, &restore); err != nil || restore.ID == 0 {
				t.Errorf("decode village tile restore row: id=%d err=%v body=%s", restore.ID, err, strings.TrimSpace(string(respBody)))
				return
			}
			status, respBody, err = env.Request(http.MethodDelete, "/api/world/objects/"+int64String(restore.ID), nil)
			if err != nil || (status != http.StatusNoContent && status != http.StatusNotFound) {
				t.Errorf("delete village tile restore row %d: status=%d err=%v body=%s", restore.ID, status, err, strings.TrimSpace(string(respBody)))
				return
			}
			got, err := requestTile(env, x, y)
			if err != nil {
				t.Errorf("verify restored village tile %d,%d: %v", x, y, err)
			} else if got != original {
				t.Errorf("village cleanup left tile %d,%d changed: got %q want %q", x, y, got, original)
			}
		})
	}
	if obj.ID == 0 {
		t.Fatalf("placed village has no id: %+v", obj)
	}
	return obj
}

// pickOpenTile finds an in-rect walkable, non-gate tile that is not
// occupied by a live enemy, the merchant, or an existing village anchor.
// It prefers spawn's carved ring and then scans the served rect.
func pickOpenTile(t *testing.T, env smoketest.Env) (int, int, string) {
	t.Helper()
	sum := envWorld(t, env)
	blocked := make(map[[2]int]bool)
	if sum.MerchantX >= 0 && sum.MerchantY >= 0 {
		blocked[[2]int{sum.MerchantX, sum.MerchantY}] = true
	}
	for _, e := range worldEnemies(t, env) {
		blocked[[2]int{e.X, e.Y}] = true
	}
	for _, o := range worldObjects(t, env, "village") {
		blocked[[2]int{o.X, o.Y}] = true
	}

	inRect := func(x, y int) bool {
		return x >= sum.OriginX && y >= sum.OriginY &&
			x < sum.OriginX+sum.W && y < sum.OriginY+sum.H
	}
	var candidates [][2]int
	for _, d := range [][2]int{{1, 0}, {-1, 0}, {0, 1}, {0, -1}} {
		c := [2]int{sum.SpawnX + d[0], sum.SpawnY + d[1]}
		if inRect(c[0], c[1]) {
			candidates = append(candidates, c)
		}
	}
	for y := sum.OriginY; y < sum.OriginY+sum.H; y++ {
		for x := sum.OriginX; x < sum.OriginX+sum.W; x++ {
			candidates = append(candidates, [2]int{x, y})
		}
	}
	for _, c := range candidates {
		if blocked[c] {
			continue
		}
		glyph, err := requestTile(env, c[0], c[1])
		if err != nil {
			continue
		}
		if glyph == "" || glyph == " " || glyph == "町" {
			continue
		}
		return c[0], c[1], glyph
	}
	t.Fatalf("no open walkable tile for village anchor in served rect %dx%d", sum.W, sum.H)
	return 0, 0, ""
}

// placeTerrainEdit applies a kind=edit terrain patch and registers cleanup
// that removes the authored row AND restores every touched tile's prior
// glyph. (Deleting an edit row drops the row but terrain mutations are not
// auto-reverted, so cleanup creates a temporary restore row with the
// originals, then deletes it — leaving zero rows and the original terrain.)
func placeTerrainEdit(t *testing.T, env smoketest.Env, name string, tiles []game.TileEdit) game.ObjectSummary {
	t.Helper()
	originals := make([]game.TileEdit, len(tiles))
	for i, te := range tiles {
		glyph, err := requestTile(env, te.X, te.Y)
		if err != nil {
			t.Fatalf("read original tile %d,%d: %v", te.X, te.Y, err)
		}
		originals[i] = game.TileEdit{X: te.X, Y: te.Y, G: glyph}
	}

	var obj game.ObjectSummary
	env.Do(http.MethodPost, "/api/world/terrain", map[string]any{
		"name":  name,
		"tiles": tiles,
	}, &obj)
	if obj.ID != 0 {
		t.Cleanup(func() {
			status, body, err := env.Request(http.MethodDelete, "/api/world/objects/"+int64String(obj.ID), nil)
			if err != nil {
				t.Errorf("cleanup terrain edit %d: %v", obj.ID, err)
				return
			}
			if status != http.StatusNoContent && status != http.StatusNotFound {
				t.Errorf("cleanup terrain edit %d: DELETE -> %d: %s", obj.ID, status, strings.TrimSpace(string(body)))
				return
			}

			status, body, err = env.Request(http.MethodPost, "/api/world/terrain", map[string]any{
				"name":  uniqueName("restore"),
				"tiles": originals,
			})
			if err != nil || status != http.StatusCreated {
				t.Errorf("restore terrain after edit %d: status=%d err=%v body=%s", obj.ID, status, err, strings.TrimSpace(string(body)))
				return
			}
			var restore game.ObjectSummary
			if err := json.Unmarshal(body, &restore); err != nil || restore.ID == 0 {
				t.Errorf("decode restore edit row: id=%d err=%v body=%s", restore.ID, err, strings.TrimSpace(string(body)))
				return
			}
			status, body, err = env.Request(http.MethodDelete, "/api/world/objects/"+int64String(restore.ID), nil)
			if err != nil || (status != http.StatusNoContent && status != http.StatusNotFound) {
				t.Errorf("delete restore edit row %d: status=%d err=%v body=%s", restore.ID, status, err, strings.TrimSpace(string(body)))
				return
			}
			for _, orig := range originals {
				got, err := requestTile(env, orig.X, orig.Y)
				if err != nil {
					t.Errorf("verify restored tile %d,%d: %v", orig.X, orig.Y, err)
				} else if got != orig.G {
					t.Errorf("terrain cleanup left tile %d,%d changed: got %q want %q", orig.X, orig.Y, got, orig.G)
				}
			}
		})
	}
	if obj.ID == 0 {
		t.Fatalf("terrain edit row has no id: %+v", obj)
	}
	return obj
}

// windowTile reads one absolute tile's data glyph through the HTTP probe.
func windowTile(t *testing.T, env smoketest.Env, x, y int) string {
	t.Helper()
	glyph, err := requestTile(env, x, y)
	if err != nil {
		t.Fatalf("read tile %d,%d: %v", x, y, err)
	}
	return glyph
}

func requestTile(env smoketest.Env, x, y int) (string, error) {
	status, body, err := env.Request(http.MethodGet, fmt.Sprintf("/api/world/tile?x=%d&y=%d", x, y), nil)
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("GET tile -> %d: %s", status, strings.TrimSpace(string(body)))
	}
	var out struct {
		Tile string `json:"tile"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "", fmt.Errorf("decode tile: %w", err)
	}
	return out.Tile, nil
}

// lookup helpers ---------------------------------------------------------------

func findObject(rows []game.ObjectSummary, id int64) (game.ObjectSummary, bool) {
	for _, r := range rows {
		if r.ID == id {
			return r, true
		}
	}
	return game.ObjectSummary{}, false
}

func findObjectByName(rows []game.ObjectSummary, name string) (game.ObjectSummary, bool) {
	for _, r := range rows {
		if r.Name == name {
			return r, true
		}
	}
	return game.ObjectSummary{}, false
}

func findEnemy(rows []game.EnemySummary, name string) (game.EnemySummary, bool) {
	for _, r := range rows {
		if r.Name == name {
			return r, true
		}
	}
	return game.EnemySummary{}, false
}

func findEnemyByID(rows []game.EnemySummary, id int) (game.EnemySummary, bool) {
	for _, r := range rows {
		if r.ID == id {
			return r, true
		}
	}
	return game.EnemySummary{}, false
}

func enemyIDSet(rows []game.EnemySummary) map[int]struct{} {
	ids := make(map[int]struct{}, len(rows))
	for _, r := range rows {
		ids[r.ID] = struct{}{}
	}
	return ids
}

func countName(names []string, target string) int {
	n := 0
	for _, name := range names {
		if name == target {
			n++
		}
	}
	return n
}

// assertion helpers ------------------------------------------------------------

type apiError struct {
	Error string `json:"error"`
}

// expectAPIError asserts a response status and a non-empty JSON error
// reason containing wantSubstr (when non-empty). It returns the reason.
func expectAPIError(t *testing.T, env smoketest.Env, method, path string, body any, wantStatus int, wantSubstr string) string {
	t.Helper()
	var e apiError
	env.DoStatus(method, path, body, &e, wantStatus)
	if strings.TrimSpace(e.Error) == "" {
		t.Fatalf("%s %s -> %d: missing JSON error body", method, path, wantStatus)
	}
	if wantSubstr != "" && !strings.Contains(e.Error, wantSubstr) {
		t.Fatalf("%s %s -> %d: error %q does not contain %q", method, path, wantStatus, e.Error, wantSubstr)
	}
	return e.Error
}

// assertInServedRect checks both lower and upper edges of the served rect.
func assertInServedRect(t *testing.T, sum game.WorldSummary, what string, x, y int) {
	t.Helper()
	if sum.W <= 0 || sum.H <= 0 {
		t.Fatalf("%s: invalid served rect dims %dx%d (origin %d,%d)", what, sum.W, sum.H, sum.OriginX, sum.OriginY)
	}
	if x < sum.OriginX || y < sum.OriginY || x >= sum.OriginX+sum.W || y >= sum.OriginY+sum.H {
		t.Fatalf("%s at %d,%d outside served rect [%d,%d) x [%d,%d)",
			what, x, y,
			sum.OriginX, sum.OriginX+sum.W,
			sum.OriginY, sum.OriginY+sum.H)
	}
}

// assertNoResidue proves the suite cleaned up every run-scoped enemy and
// authored object (including terrain edits, which are objects too).
func assertNoResidue(t *testing.T, env smoketest.Env) {
	t.Helper()
	rows := worldObjects(t, env)
	for _, r := range rows {
		if strings.HasPrefix(r.Name, runPrefix) {
			t.Errorf("leftover authored object id=%d kind=%q name=%q", r.ID, r.Kind, r.Name)
		}
	}
	enemies := worldEnemies(t, env)
	for _, e := range enemies {
		if strings.HasPrefix(e.Name, runPrefix) {
			t.Errorf("leftover live enemy id=%d name=%q", e.ID, e.Name)
		}
	}
	sum := envWorld(t, env)
	for _, name := range sum.EnemyNames {
		if strings.HasPrefix(name, runPrefix) {
			t.Errorf("leftover enemy name in world summary: %q", name)
		}
	}
}
