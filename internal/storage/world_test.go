package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// --- unit tests (no database required) --------------------------------------

func TestValidateWorld(t *testing.T) {
	if err := validateWorld(nil); err == nil {
		t.Fatal("nil world must be rejected")
	}
	valid := &World{Name: "valid", Seed: 1, WW: minWorldW, WH: minWorldH, SpawnX: 0, SpawnY: 0}
	if err := validateWorld(valid); err != nil {
		t.Fatalf("minimum valid world rejected: %v", err)
	}
	valid = &World{Name: "valid", Seed: 1, WW: maxWorldW, WH: maxWorldH,
		SpawnX: maxWorldW - 1, SpawnY: maxWorldH - 1}
	if err := validateWorld(valid); err != nil {
		t.Fatalf("maximum valid world rejected: %v", err)
	}
	bad := []*World{
		{Name: "", Seed: 1, WW: 40, WH: 12},
		{Name: "   ", Seed: 1, WW: 40, WH: 12},
		{Name: "w", Seed: 1, WW: minWorldW - 1, WH: 12},
		{Name: "w", Seed: 1, WW: maxWorldW + 1, WH: 12},
		{Name: "w", Seed: 1, WW: 40, WH: minWorldH - 1},
		{Name: "w", Seed: 1, WW: 40, WH: maxWorldH + 1},
		{Name: "w", Seed: 1, WW: 40, WH: 12, SpawnX: -1, SpawnY: 0},
		{Name: "w", Seed: 1, WW: 40, WH: 12, SpawnX: 40, SpawnY: 0},
		{Name: "w", Seed: 1, WW: 40, WH: 12, SpawnX: 0, SpawnY: -1},
		{Name: "w", Seed: 1, WW: 40, WH: 12, SpawnX: 0, SpawnY: 12},
	}
	for i, w := range bad {
		if err := validateWorld(w); err == nil {
			t.Fatalf("bad world case %d accepted: %+v", i, w)
		}
	}
}

func TestValidateObjectInput(t *testing.T) {
	if _, _, err := validateObjectInput(nil); err == nil {
		t.Fatal("nil object must be rejected")
	}
	base := func() *WorldObject {
		return &WorldObject{WorldID: 7, Kind: ObjectVillage, Name: "hold", Radius: 4}
	}
	// defaults for absent JSON and caller slices left untouched
	o := base()
	o.Tiles = nil
	o.Payload = nil
	tiles, payload, err := validateObjectInput(o)
	if err != nil || string(tiles) != "[]" || string(payload) != "{}" {
		t.Fatalf("defaults: tiles=%s payload=%s err=%v", tiles, payload, err)
	}
	if o.Tiles != nil || o.Payload != nil {
		t.Fatalf("validateObjectInput mutated caller slices: %+v", o)
	}
	// null defaults
	nullObj := base()
	nullObj.Tiles = json.RawMessage(`null`)
	nullObj.Payload = json.RawMessage(`null`)
	tiles, payload, err = validateObjectInput(nullObj)
	if err != nil || string(tiles) != "[]" || string(payload) != "{}" {
		t.Fatalf("null defaults: tiles=%s payload=%s err=%v", tiles, payload, err)
	}
	// valid shapes
	good := base()
	good.Tiles = json.RawMessage(` [{"x":1,"y":2,"g":"T"}] `)
	good.Payload = json.RawMessage(`{"wares":["rope"]}`)
	if _, _, err := validateObjectInput(good); err != nil {
		t.Fatalf("valid object rejected: %v", err)
	}
	// invalid cases
	cases := map[string]func(*WorldObject){
		"unknown kind":    func(o *WorldObject) { o.Kind = "hut" },
		"missing world":   func(o *WorldObject) { o.WorldID = 0 },
		"negative radius": func(o *WorldObject) { o.Radius = -1 },
		"oversize radius": func(o *WorldObject) { o.Radius = maxObjectRadius + 1 },
		"invalid tiles":   func(o *WorldObject) { o.Tiles = json.RawMessage(`[{"x":`) },
		"invalid data":    func(o *WorldObject) { o.Payload = json.RawMessage(`{"x":`) },
		"tiles not array": func(o *WorldObject) { o.Tiles = json.RawMessage(`{"x":1}`) },
		"data not object": func(o *WorldObject) { o.Payload = json.RawMessage(`[1,2]`) },
		"oversize payload": func(o *WorldObject) {
			o.Payload = json.RawMessage(`{"x":"` + strings.Repeat("a", maxObjectJSONBytes) + `"}`)
		},
	}
	for name, mutate := range cases {
		obj := base()
		mutate(obj)
		if _, _, err := validateObjectInput(obj); err == nil {
			t.Fatalf("%s: invalid object accepted", name)
		}
	}
}

func TestNormalizeJSONFieldLimit(t *testing.T) {
	big := json.RawMessage("[" + strings.Repeat(" ", maxObjectJSONBytes) + "]")
	if _, err := normalizeJSONField(big, "[]", '[', "tiles"); err == nil {
		t.Fatal("oversized JSON field accepted")
	}
}

func TestNarrLockKeyDeterministic(t *testing.T) {
	a := narrLockKey(1, "narr:town:1:Vex")
	b := narrLockKey(1, "narr:town:1:Vex")
	c := narrLockKey(2, "narr:town:1:Vex")
	d := narrLockKey(1, "narr:town:2:Vex")
	if a != b {
		t.Fatal("narrLockKey must be deterministic")
	}
	if a == c || a == d {
		t.Fatal("narrLockKey must depend on world and key")
	}
}

type fakePGError struct{ code string }

func (e fakePGError) Error() string    { return "pg error " + e.code }
func (e fakePGError) SQLState() string { return e.code }

func TestSQLErrorMapping(t *testing.T) {
	if !isUniqueViolation(fakePGError{"23505"}) {
		t.Fatal("23505 should map to unique violation")
	}
	if isUniqueViolation(fakePGError{"23503"}) {
		t.Fatal("23503 must not map to unique violation")
	}
	if !isForeignKeyViolation(fakePGError{"23503"}) {
		t.Fatal("23503 should map to foreign key violation")
	}
	if isForeignKeyViolation(fakePGError{"23505"}) {
		t.Fatal("23505 must not map to foreign key violation")
	}
	if isUniqueViolation(nil) || isForeignKeyViolation(nil) {
		t.Fatal("nil must not be a constraint violation")
	}
}

func TestZeroRelationalWorldGuards(t *testing.T) {
	ctx := context.Background()
	r := &Relational{}
	if err := r.CreateWorld(ctx, nil); !errors.Is(err, ErrNotAvailable) {
		t.Fatalf("zero Relational CreateWorld: %v", err)
	}
	if err := r.UpsertObject(ctx, &WorldObject{Kind: ObjectVillage, WorldID: 1}); !errors.Is(err, ErrNotAvailable) {
		t.Fatalf("zero Relational UpsertObject: %v", err)
	}
	if err := r.PutObjectState(ctx, &ObjectState{ObjectID: 1}); !errors.Is(err, ErrNotAvailable) {
		t.Fatalf("zero Relational PutObjectState: %v", err)
	}
	if err := r.SaveSnapshot(ctx, &WorldSnapshot{WorldID: 1}); !errors.Is(err, ErrNotAvailable) {
		t.Fatalf("zero Relational SaveSnapshot: %v", err)
	}
	if err := r.ActivateWorld(ctx, 1); !errors.Is(err, ErrNotAvailable) {
		t.Fatalf("zero Relational ActivateWorld: %v", err)
	}
}

// TestIntegrationWorlds covers part 1 of the world-persistence plan:
// world CRUD, content CRUD (world_objects + object_state), snapshots,
// and the one-active-world invariant — against the real relational DB.
//
//	STORAGE_INTEGRATION=1 go test ./internal/storage -v -run TestIntegrationWorlds
func TestIntegrationWorlds(t *testing.T) {
	integrationEnabled(t)
	rel := isolatedRelational(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Isolated schema per test: cleanup closes the pool and drops only the
	// exact generated schema on a fresh bounded context, so the live/public
	// world and its active flag are never touched or leaked into.
	unique := fmt.Sprintf("wp19-world-%d", time.Now().UnixNano())

	// --- create + fetch ---
	w1 := &World{Name: unique, Seed: 424242, WW: 98, WH: 25, SpawnX: 10, SpawnY: 11}
	if err := rel.CreateWorld(ctx, w1); err != nil {
		t.Fatalf("create world: %v", err)
	}
	if w1.ID == 0 {
		t.Fatal("world id not assigned")
	}
	got, err := rel.World(ctx, w1.ID)
	if err != nil {
		t.Fatalf("fetch world: %v", err)
	}
	if got.Seed != 424242 || got.WW != 98 || got.WH != 25 || got.SpawnX != 10 {
		t.Fatalf("round-trip mismatch: %+v", got)
	}

	// duplicate name → ErrConflict
	if err := rel.CreateWorld(ctx, &World{
		Name: unique, Seed: 1, WW: 40, WH: 12, SpawnX: 0, SpawnY: 0,
	}); err != ErrConflict {
		t.Fatalf("duplicate name should be ErrConflict, got %v", err)
	}

	// missing world → ErrNotFound
	if _, err := rel.World(ctx, 99999999); err != ErrNotFound {
		t.Fatalf("missing world should be ErrNotFound, got %v", err)
	}

	// --- content: insert → list → edit-by-id → kind filter ---
	obj := &WorldObject{
		WorldID: w1.ID,
		Kind:    ObjectVillage,
		Name:    "ashfen",
		Seed:    9,
		HomeX:   20,
		HomeY:   15,
		Radius:  6,
		Tiles:   json.RawMessage(`[{"x": 3, "y": 4, "kind": "house"}]`),
		Payload: json.RawMessage(`{"wares":["rope","bread"]}`),
	}
	if err := rel.UpsertObject(ctx, obj); err != nil {
		t.Fatalf("insert object: %v", err)
	}
	if obj.ID == 0 {
		t.Fatal("object id not assigned")
	}

	objs, err := rel.ListObjects(ctx, w1.ID)
	if err != nil || len(objs) != 1 {
		t.Fatalf("list objects: %+v err=%v", objs, err)
	}
	var gotTiles []map[string]any
	if err := json.Unmarshal(objs[0].Tiles, &gotTiles); err != nil {
		t.Fatalf("tiles not json: %v", err)
	}
	if len(gotTiles) != 1 || gotTiles[0]["kind"] != "house" || objs[0].Name != "ashfen" || objs[0].HomeX != 20 {
		t.Fatalf("round-trip mismatch: %+v", objs[0])
	}
	var gotData map[string]any
	if err := json.Unmarshal(objs[0].Payload, &gotData); err != nil || gotData["wares"] == nil {
		t.Fatalf("data payload: %+v", objs[0].Payload)
	}

	obj.Name = "ashfen-once"
	obj.Payload = json.RawMessage(`{"wares":["rope"]}`)
	if err := rel.UpsertObject(ctx, obj); err != nil {
		t.Fatalf("edit object: %v", err)
	}
	objs, _ = rel.ListObjects(ctx, w1.ID)
	if len(objs) != 1 || objs[0].Name != "ashfen-once" {
		t.Fatalf("edit did not persist: %+v", objs)
	}

	enemy := &WorldObject{WorldID: w1.ID, Kind: ObjectEnemyGroup, Name: "black choir", HomeX: 1, HomeY: 1}
	if err := rel.UpsertObject(ctx, enemy); err != nil {
		t.Fatalf("insert enemy group: %v", err)
	}
	villages, err := rel.ListObjects(ctx, w1.ID, ObjectVillage)
	if err != nil || len(villages) != 1 {
		t.Fatalf("kind filter should return only the village: %+v err=%v", villages, err)
	}
	bad := &WorldObject{WorldID: w1.ID, Kind: "hut", Name: "x"}
	if err := rel.UpsertObject(ctx, bad); err == nil {
		t.Fatal("unknown kind must be rejected")
	}

	// --- object runtime state (upsert + overwrite + miss) ---
	st := &ObjectState{ObjectID: obj.ID, State: json.RawMessage(`{"hp":3}`)}
	if err := rel.PutObjectState(ctx, st); err != nil {
		t.Fatalf("put state: %v", err)
	}
	gotSt, err := rel.GetObjectState(ctx, obj.ID)
	if err != nil || stateHP(t, gotSt.State) != 3 {
		t.Fatalf("get state: %+v err=%v", gotSt, err)
	}
	st.State = json.RawMessage(`{"hp":9}`)
	if err := rel.PutObjectState(ctx, st); err != nil {
		t.Fatalf("put state 2: %v", err)
	}
	gotSt, _ = rel.GetObjectState(ctx, obj.ID)
	if stateHP(t, gotSt.State) != 9 {
		t.Fatalf("state overwrite failed: %s", gotSt.State)
	}
	if _, err := rel.GetObjectState(ctx, 88888888); err != ErrNotFound {
		t.Fatalf("missing state should be ErrNotFound, got %v", err)
	}

	// --- snapshots: insert two, latest wins, delete rolls back ---
	snapA := &WorldSnapshot{WorldID: w1.ID, Label: "checkpoint a", Terrain: ",,,"}
	if err := rel.SaveSnapshot(ctx, snapA); err != nil {
		t.Fatalf("save snapshot: %v", err)
	}
	bMeta, _ := json.Marshal(map[string]int{"n": 1})
	snapB := &WorldSnapshot{WorldID: w1.ID, Label: "checkpoint b", Terrain: ".,.", Meta: bMeta}
	if err := rel.SaveSnapshot(ctx, snapB); err != nil {
		t.Fatalf("save snapshot b: %v", err)
	}
	latest, err := rel.LatestSnapshot(ctx, w1.ID)
	if err != nil || latest.Label != "checkpoint b" {
		t.Fatalf("latest snapshot: %+v err=%v", latest, err)
	}
	if err := rel.DeleteSnapshot(ctx, snapB.ID); err != nil {
		t.Fatalf("delete snapshot: %v", err)
	}
	gotLatest, err := rel.LatestSnapshot(ctx, w1.ID)
	if err != nil || gotLatest.Label != "checkpoint a" || gotLatest.Terrain != ",,," {
		t.Fatalf("latest after delete: %+v err=%v", gotLatest, err)
	}

	// --- object_state cascades with its object ---
	if err := rel.DeleteObject(ctx, obj.ID); err != nil {
		t.Fatalf("delete object: %v", err)
	}
	if err := rel.DeleteObject(ctx, obj.ID); err != ErrNotFound {
		t.Fatalf("second delete should be ErrNotFound, got %v", err)
	}
	if _, err := rel.GetObjectState(ctx, obj.ID); err != ErrNotFound {
		t.Fatalf("state should have cascaded, got %v", err)
	}

	// --- activation invariant & deletes ---
	if err := rel.ActivateWorld(ctx, w1.ID); err != nil {
		t.Fatalf("activate: %v", err)
	}
	w2 := &World{Name: unique + "-b", Seed: 777, WW: 40, WH: 12, SpawnX: 5, SpawnY: 5}
	if err := rel.CreateWorld(ctx, w2); err != nil {
		t.Fatalf("create second: %v", err)
	}
	if err := rel.ActivateWorld(ctx, w2.ID); err != nil {
		t.Fatalf("activate second: %v", err)
	}
	if n := countActiveWorlds(rel); n != 1 {
		t.Fatalf("expected exactly one active world, got %d", n)
	}
	if err := rel.DeleteWorld(ctx, w2.ID); err != nil {
		t.Fatalf("delete world: %v", err)
	}
	if err := rel.DeleteWorld(ctx, w2.ID); err != ErrNotFound {
		t.Fatalf("double delete should be ErrNotFound, got %v", err)
	}
	// deleting the ACTIVE world leaves none active (boot then has to
	// pick or keep an empty roster; operator re-activates explicitly)
	_, err = rel.ActiveWorld(ctx)
	if err != ErrNotFound {
		t.Fatalf("after deleting the active world there should be none, got err=%v", err)
	}
}

// countActiveWorlds checks the one-active invariant directly.
func countActiveWorlds(rel *Relational) int {
	cards, err := rel.ListWorlds(context.Background())
	if err != nil {
		return -1
	}
	n := 0
	for _, c := range cards {
		if c.IsActive {
			n++
		}
	}
	return n
}

// stateHP decodes `{"hp": n}`-shaped state for assertions.
func stateHP(t *testing.T, raw json.RawMessage) float64 {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("state not json: %v (%s)", err, string(raw))
	}
	n, _ := m["hp"].(float64)
	return n
}

// TestIntegrationNarrCommits pins the slice-5 narration commit chain:
// edits build on each other (rev = tip+1), the tip read returns the
// highest revision, and nothing ever overwrites (a second write is a
// NEW revision, not an upsert).
//
//	STORAGE_INTEGRATION=1 go test ./internal/storage -v -run TestIntegrationNarrCommits
func TestIntegrationNarrCommits(t *testing.T) {
	integrationEnabled(t)
	rel := isolatedRelational(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// A throwaway world row in the private schema holds the cascade; the
	// schema cleanup drops the whole isolated namespace afterwards.
	w := &World{Name: fmt.Sprintf("wp19-narr-%d", time.Now().UnixNano()),
		Seed: 1, WW: 40, WH: 12, IsActive: false}
	if err := rel.CreateWorld(ctx, w); err != nil {
		t.Fatalf("create world: %v", err)
	}

	n := NewNarrCommits(rel, w.ID)
	key := "narr:town:1:Vex"

	// 1: an empty key reads ErrNotFound
	var doc struct {
		Lines []struct{ Text string }
	}
	if err := n.NarrDocByKey(ctx, key, &doc); err != ErrNotFound {
		t.Fatalf("an uncommitted key should be ErrNotFound, got %v", err)
	}

	// 2: three commits — read returns the tip, not the seed
	for i, text := range []string{"seed line", "edit one", "edit two"} {
		v := struct {
			Lines []struct{ Text string }
		}{Lines: []struct{ Text string }{{Text: text}}}
		if err := n.PutNarrDoc(ctx, key, &v); err != nil {
			t.Fatalf("commit %d: %v", i+1, err)
		}
	}
	if err := n.NarrDocByKey(ctx, key, &doc); err != nil {
		t.Fatalf("tip read: %v", err)
	}
	if len(doc.Lines) != 1 || doc.Lines[0].Text != "edit two" {
		t.Fatalf("the tip must be the newest edit, got %+v", doc.Lines)
	}

	// 3: the chain is append-only and ordered
	var seen int
	rows, qerr := rel.pool.Query(ctx,
		`SELECT rev, COALESCE(base_rev, -1), payload->'lines' FROM narr_revisions
		 WHERE world_id = $1 AND key = $2 ORDER BY rev`, w.ID, key)
	if qerr != nil {
		t.Fatalf("chain scan: %v", qerr)
	}
	defer rows.Close()
	for rows.Next() {
		var rev, base int
		var lines json.RawMessage
		if err := rows.Scan(&rev, &base, &lines); err != nil {
			t.Fatalf("scan: %v", err)
		}
		seen++
		if rev != seen {
			t.Fatalf("revision numbering broke: rev %d after %d scans", rev, seen)
		}
		if base != rev-1 {
			t.Fatalf("base_rev must point at the prior tip: rev %d base %d", rev, base)
		}
	}
	if seen != 3 {
		t.Fatalf("expected 3 committed revisions, got %d", seen)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("chain rows: %v", err)
	}
	rows.Close()
	// 4: deleting the world cascades the lore chain away.
	if err := rel.DeleteWorld(ctx, w.ID); err != nil {
		t.Fatalf("delete world: %v", err)
	}
	var remaining int
	if err := rel.pool.QueryRow(ctx,
		`SELECT count(*) FROM narr_revisions WHERE world_id = $1`, w.ID).Scan(&remaining); err != nil {
		t.Fatalf("count narr revisions after cascade: %v", err)
	}
	if remaining != 0 {
		t.Fatalf("expected narr_revisions to cascade with world delete, got %d rows", remaining)
	}
}

// TestIntegrationNarrCommitsConcurrent pins the atomic tip commit: N
// parallel writers produce contiguous unique revisions with no gaps and
// no overwrites.
//
//	STORAGE_INTEGRATION=1 go test ./internal/storage -run TestIntegrationNarrCommitsConcurrent -count=1
func TestIntegrationNarrCommitsConcurrent(t *testing.T) {
	integrationEnabled(t)
	rel := isolatedRelational(t)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	w := &World{Name: fmt.Sprintf("wp19-narr-race-%d", time.Now().UnixNano()),
		Seed: 1, WW: 40, WH: 12, SpawnX: 0, SpawnY: 0}
	if err := rel.CreateWorld(ctx, w); err != nil {
		t.Fatalf("create world: %v", err)
	}

	n := NewNarrCommits(rel, w.ID)
	key := "narr:town:wp09:concurrent"
	const writers = 12
	errs := concurrentCall(t, writers, func(i int) error {
		return n.PutNarrDoc(ctx, key, map[string]int{"n": i})
	})
	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent commit %d: %v", i, err)
		}
	}

	rows, err := rel.pool.Query(ctx,
		`SELECT rev, COALESCE(base_rev, -1), payload->>'n' FROM narr_revisions
		 WHERE world_id = $1 AND key = $2 ORDER BY rev`, w.ID, key)
	if err != nil {
		t.Fatalf("chain scan: %v", err)
	}
	defer rows.Close()
	seen := 0
	payloads := map[string]bool{}
	for rows.Next() {
		var rev, base int
		var payload string
		if err := rows.Scan(&rev, &base, &payload); err != nil {
			t.Fatalf("scan: %v", err)
		}
		seen++
		if rev != seen {
			t.Fatalf("revision not contiguous: got rev %d at position %d", rev, seen)
		}
		if base != rev-1 {
			t.Fatalf("base_rev mismatch: rev %d base %d", rev, base)
		}
		if payloads[payload] {
			t.Fatalf("duplicate payload at rev %d: %s", rev, payload)
		}
		payloads[payload] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("chain rows: %v", err)
	}
	if seen != writers {
		t.Fatalf("expected %d revisions, got %d", writers, seen)
	}
	var tip struct {
		N int `json:"n"`
	}
	if err := n.NarrDocByKey(ctx, key, &tip); err != nil {
		t.Fatalf("tip read: %v", err)
	}
	if !payloads[fmt.Sprintf("%d", tip.N)] {
		t.Fatalf("tip payload %d not among committed payloads", tip.N)
	}
}

// TestIntegrationWorldValidationOrderingConcurrency covers WP-09 world
// validation, deterministic ListObjects ordering, world-scoped updates,
// missing-object state semantics, and concurrent ActivateWorld.
//
//	STORAGE_INTEGRATION=1 go test ./internal/storage -run TestIntegrationWorldValidationOrderingConcurrency -count=1
func TestIntegrationWorldValidationOrderingConcurrency(t *testing.T) {
	integrationEnabled(t)
	rel := isolatedRelational(t)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	// --- CreateWorld validation rejects invalid dims/spawn/nil ---
	badWorlds := []*World{
		nil,
		{Name: "", Seed: 1, WW: 40, WH: 12},
		{Name: "wp09bad-w-" + suffix, Seed: 1, WW: 10, WH: 12},
		{Name: "wp09bad-w2-" + suffix, Seed: 1, WW: 121, WH: 12},
		{Name: "wp09bad-h-" + suffix, Seed: 1, WW: 40, WH: 4},
		{Name: "wp09bad-h2-" + suffix, Seed: 1, WW: 40, WH: 61},
		{Name: "wp09bad-sx-" + suffix, Seed: 1, WW: 40, WH: 12, SpawnX: 40, SpawnY: 0},
		{Name: "wp09bad-sy-" + suffix, Seed: 1, WW: 40, WH: 12, SpawnX: 0, SpawnY: 12},
	}
	for i, w := range badWorlds {
		if err := rel.CreateWorld(ctx, w); err == nil {
			t.Fatalf("invalid world case %d accepted: %+v", i, w)
		}
	}

	// --- concurrent create of the same name: one winner ---
	raceName := "wp09-race-world-" + suffix
	ws := make([]*World, 5)
	errs := concurrentCall(t, len(ws), func(i int) error {
		ws[i] = &World{Name: raceName, Seed: int64(i + 1), WW: 40, WH: 12, SpawnX: 0, SpawnY: 0}
		return rel.CreateWorld(ctx, ws[i])
	})
	wins := 0
	var raceWorld *World
	for i, err := range errs {
		switch {
		case err == nil:
			wins++
			raceWorld = ws[i]
		case errors.Is(err, ErrConflict):
		default:
			t.Fatalf("concurrent CreateWorld unexpected error: %v", err)
		}
	}
	if wins != 1 || raceWorld == nil || raceWorld.ID == 0 {
		t.Fatalf("concurrent CreateWorld: winners=%d errs=%v", wins, errs)
	}

	w1 := &World{Name: "wp09-world-a-" + suffix, Seed: 11, WW: 40, WH: 12, SpawnX: 5, SpawnY: 5}
	if err := rel.CreateWorld(ctx, w1); err != nil {
		t.Fatalf("create world a: %v", err)
	}
	w2 := &World{Name: "wp09-world-b-" + suffix, Seed: 22, WW: 40, WH: 12, SpawnX: 5, SpawnY: 5}
	if err := rel.CreateWorld(ctx, w2); err != nil {
		t.Fatalf("create world b: %v", err)
	}

	// --- UpsertObject validation ---
	if err := rel.UpsertObject(ctx, nil); err == nil {
		t.Fatal("nil object must be rejected")
	}
	badObjects := []*WorldObject{
		{WorldID: w1.ID, Kind: "hut", Name: "x"},
		{WorldID: w1.ID, Kind: ObjectVillage, Name: "x", Radius: -1},
		{WorldID: w1.ID, Kind: ObjectVillage, Name: "x", Radius: maxObjectRadius + 1},
		{WorldID: w1.ID, Kind: ObjectEdit, Name: "x", Tiles: json.RawMessage(`[{"x":`)},
		{WorldID: w1.ID, Kind: ObjectEdit, Name: "x", Tiles: json.RawMessage(`{"x":1}`)},
		{WorldID: w1.ID, Kind: ObjectVillage, Name: "x", Payload: json.RawMessage(`[1]`)},
		{WorldID: 999999999, Kind: ObjectVillage, Name: "x"},
	}
	for i, o := range badObjects {
		if err := rel.UpsertObject(ctx, o); err == nil {
			t.Fatalf("invalid object case %d accepted: %+v", i, o)
		}
	}
	missingWorldObj := &WorldObject{WorldID: 999999999, Kind: ObjectVillage, Name: "ghost"}
	if err := rel.UpsertObject(ctx, missingWorldObj); !errors.Is(err, ErrNotFound) {
		t.Fatalf("object for missing world should ErrNotFound, got %v", err)
	}

	// --- deterministic ListObjects order + world-scoped edit ---
	objs := make([]*WorldObject, 3)
	for i := range objs {
		objs[i] = &WorldObject{
			WorldID: w1.ID, Kind: ObjectVillage, Name: fmt.Sprintf("obj-%d", i), Radius: 4,
		}
		if i == 1 {
			objs[i].Kind = ObjectEnemyGroup
		}
		if err := rel.UpsertObject(ctx, objs[i]); err != nil {
			t.Fatalf("insert object %d: %v", i, err)
		}
		if objs[i].ID == 0 {
			t.Fatalf("object %d id not assigned", i)
		}
		if string(objs[i].Tiles) != "[]" || string(objs[i].Payload) != "{}" {
			t.Fatalf("object %d defaults not applied: tiles=%s payload=%s", i, objs[i].Tiles, objs[i].Payload)
		}
	}
	// edit the first row (updated_at changes) — list order stays by id
	objs[0].Name = "obj-0-edited"
	if err := rel.UpsertObject(ctx, objs[0]); err != nil {
		t.Fatalf("edit object 0: %v", err)
	}
	listed, err := rel.ListObjects(ctx, w1.ID)
	if err != nil {
		t.Fatalf("list objects: %v", err)
	}
	if len(listed) != len(objs) {
		t.Fatalf("list objects len=%d want %d", len(listed), len(objs))
	}
	for i, o := range listed {
		if o.ID != objs[i].ID {
			t.Fatalf("ListObjects order broken at %d: got id %d want %d", i, o.ID, objs[i].ID)
		}
	}
	if listed[0].Name != "obj-0-edited" {
		t.Fatalf("edit not persisted: %+v", listed[0])
	}
	filtered, err := rel.ListObjects(ctx, w1.ID, ObjectVillage)
	if err != nil || len(filtered) != 2 {
		t.Fatalf("kind filter: len=%d err=%v", len(filtered), err)
	}
	for i := 1; i < len(filtered); i++ {
		if filtered[i-1].ID >= filtered[i].ID {
			t.Fatalf("filtered ListObjects not ordered by id: %+v", filtered)
		}
	}
	// editing a row with the wrong world_id must not touch it
	cross := *objs[0]
	cross.WorldID = w2.ID
	cross.Name = "hijacked"
	if err := rel.UpsertObject(ctx, &cross); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-world edit should ErrNotFound, got %v", err)
	}
	listed, _ = rel.ListObjects(ctx, w1.ID)
	if listed[0].Name != "obj-0-edited" {
		t.Fatalf("cross-world edit mutated row: %+v", listed[0])
	}

	// --- PutObjectState validation / missing object ---
	if err := rel.PutObjectState(ctx, nil); err == nil {
		t.Fatal("nil object state must be rejected")
	}
	if err := rel.PutObjectState(ctx, &ObjectState{ObjectID: 999999999, State: json.RawMessage(`{"hp":1}`)}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("state for missing object should ErrNotFound, got %v", err)
	}
	if err := rel.PutObjectState(ctx, &ObjectState{ObjectID: objs[1].ID, State: json.RawMessage(`[1]`)}); err == nil {
		t.Fatal("non-object state must be rejected")
	}
	st := &ObjectState{ObjectID: objs[1].ID}
	if err := rel.PutObjectState(ctx, st); err != nil {
		t.Fatalf("put default state: %v", err)
	}
	if string(st.State) != "{}" {
		t.Fatalf("empty state should default to {}, got %s", st.State)
	}

	// --- concurrent ActivateWorld: all succeed, exactly one active ---
	actErrs := concurrentCall(t, 8, func(i int) error {
		if i%2 == 0 {
			return rel.ActivateWorld(ctx, w1.ID)
		}
		return rel.ActivateWorld(ctx, w2.ID)
	})
	for i, err := range actErrs {
		if err != nil {
			t.Fatalf("concurrent ActivateWorld %d: %v", i, err)
		}
	}
	if n := countActiveWorlds(rel); n != 1 {
		t.Fatalf("expected exactly one active world after concurrent activation, got %d", n)
	}
	active, err := rel.ActiveWorld(ctx)
	if err != nil || (active.ID != w1.ID && active.ID != w2.ID) {
		t.Fatalf("active world after concurrent activation: %+v err=%v", active, err)
	}
	if err := rel.ActivateWorld(ctx, 999999999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("activating missing world should ErrNotFound, got %v", err)
	}
	still, err := rel.ActiveWorld(ctx)
	if err != nil || still.ID != active.ID {
		t.Fatalf("failed ActivateWorld changed active world: %+v err=%v", still, err)
	}
}

// TestIntegrationSchemaConstraintsAndMigration exercises the additive DB
// constraints, one-active partial unique index, narr revision uniqueness, and
// migration idempotence inside an isolated schema.
func TestIntegrationSchemaConstraintsAndMigration(t *testing.T) {
	integrationEnabled(t)
	rel := isolatedRelational(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Running migrations again on an already-migrated schema is idempotent.
	if err := rel.migrate(ctx); err != nil {
		t.Fatalf("second migrate on isolated schema: %v", err)
	}
	for _, c := range []struct {
		name  string
		table string
	}{
		{"worlds_dims_check", "worlds"},
		{"world_objects_radius_check", "world_objects"},
	} {
		var validated bool
		if err := rel.pool.QueryRow(ctx, `
			SELECT convalidated FROM pg_constraint
			WHERE conname = $1 AND conrelid = $2::regclass`, c.name, c.table).Scan(&validated); err != nil {
			t.Fatalf("inspect constraint %s: %v", c.name, err)
		}
		if !validated {
			t.Fatalf("constraint %s not validated on clean isolated schema", c.name)
		}
	}

	// DB-level CHECK constraints reject bad dims/radius even when the
	// application validation layer is bypassed.
	if _, err := rel.pool.Exec(ctx,
		`INSERT INTO worlds (name, seed, ww, wh) VALUES ($1, 1, 10, 12)`, "wp19-bad-dims"); sqlState(err) != "23514" {
		t.Fatalf("DB invalid world dims: want check violation 23514, got %v", err)
	}
	w := &World{Name: "wp19-constraint-world", Seed: 1, WW: 40, WH: 12, SpawnX: 0, SpawnY: 0}
	if err := rel.CreateWorld(ctx, w); err != nil {
		t.Fatalf("create constraint world: %v", err)
	}
	if _, err := rel.pool.Exec(ctx,
		`INSERT INTO world_objects (world_id, kind, radius) VALUES ($1, 'village', 65)`, w.ID); sqlState(err) != "23514" {
		t.Fatalf("DB invalid object radius: want check violation 23514, got %v", err)
	}

	// Partial unique index enforces at most one active world at the DB level.
	w2 := &World{Name: "wp19-constraint-world-b", Seed: 2, WW: 40, WH: 12, SpawnX: 0, SpawnY: 0}
	if err := rel.CreateWorld(ctx, w2); err != nil {
		t.Fatalf("create second constraint world: %v", err)
	}
	if err := rel.ActivateWorld(ctx, w.ID); err != nil {
		t.Fatalf("activate first constraint world: %v", err)
	}
	if _, err := rel.pool.Exec(ctx,
		`UPDATE worlds SET is_active = true WHERE id = $1`, w2.ID); sqlState(err) != "23505" {
		t.Fatalf("second active world direct update: want unique violation 23505, got %v", err)
	}
	active, err := rel.ActiveWorld(ctx)
	if err != nil || active.ID != w.ID {
		t.Fatalf("failed second activation changed active world: %+v err=%v", active, err)
	}

	// UNIQUE (world_id, key, rev) rejects a duplicate narration revision.
	if _, err := rel.pool.Exec(ctx, `
		INSERT INTO narr_revisions (world_id, key, rev, base_rev, payload)
		VALUES ($1, 'narr:constraint', 1, 0, '{}'::jsonb)`, w.ID); err != nil {
		t.Fatalf("insert first narr revision: %v", err)
	}
	if _, err := rel.pool.Exec(ctx, `
		INSERT INTO narr_revisions (world_id, key, rev, base_rev, payload)
		VALUES ($1, 'narr:constraint', 1, 0, '{}'::jsonb)`, w.ID); sqlState(err) != "23505" {
		t.Fatalf("duplicate narr revision: want unique violation 23505, got %v", err)
	}
}

// TestIntegrationMigrationPrecheckStopsOnDuplicates simulates pre-existing
// duplicate rows in an isolated schema (by dropping the unique constraint
// there) and verifies the OA-6 precheck refuses rather than deleting rows.
func TestIntegrationMigrationPrecheckStopsOnDuplicates(t *testing.T) {
	integrationEnabled(t)
	rel := isolatedRelational(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var uniqueNameConstraint string
	if err := rel.pool.QueryRow(ctx, `
		SELECT conname FROM pg_constraint
		WHERE conrelid = 'worlds'::regclass AND contype = 'u'
		ORDER BY conname LIMIT 1`).Scan(&uniqueNameConstraint); err != nil {
		t.Fatalf("find worlds unique name constraint: %v", err)
	}
	if _, err := rel.pool.Exec(ctx,
		`ALTER TABLE worlds DROP CONSTRAINT `+pgx.Identifier{uniqueNameConstraint}.Sanitize()); err != nil {
		t.Fatalf("drop unique name constraint in isolated schema: %v", err)
	}
	for _, seed := range []int64{1, 2} {
		if _, err := rel.pool.Exec(ctx, `
			INSERT INTO worlds (name, seed, ww, wh, spawn_x, spawn_y)
			VALUES ('wp19-duplicate', $1, 40, 12, 0, 0)`, seed); err != nil {
			t.Fatalf("insert duplicate world seed=%d: %v", seed, err)
		}
	}
	err := rel.precheckUniqueInvariants(ctx)
	if err == nil || !strings.Contains(err.Error(), "worlds.name duplicates") {
		t.Fatalf("precheck should refuse duplicate worlds.name, got %v", err)
	}
	var kept int
	if err := rel.pool.QueryRow(ctx,
		`SELECT count(*) FROM worlds WHERE name = 'wp19-duplicate'`).Scan(&kept); err != nil {
		t.Fatalf("count precheck rows: %v", err)
	}
	if kept != 2 {
		t.Fatalf("precheck must never delete rows: kept=%d want 2", kept)
	}
}
