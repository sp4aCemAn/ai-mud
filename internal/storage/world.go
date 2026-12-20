package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Validation bounds for persisted world records. World dims mirror
// internal/game/world.go MinW/MaxW/MinH/MaxH (storage cannot import
// game: game imports storage).
const (
	minWorldW = 24
	maxWorldW = 120
	minWorldH = 8
	maxWorldH = 60

	maxObjectRadius    = 64
	maxObjectJSONBytes = 256 << 10
)

// World persistence: worlds + world_objects + object_state +
// world_snapshots. The world is *seed + authored content* — terrain
// stays deterministic, content is replayed on load (see
// docs/world-persistence proposal). Layer lives in the relational
// store; every mutation is one statement.

// WorldObjectKind enumerates the authored-placement families.
const (
	ObjectVillage    = "village"
	ObjectFaction    = "faction"
	ObjectNPCGroup   = "npc_group"
	ObjectEnemyGroup = "enemy_group"
	ObjectMerchant   = "merchant"
	ObjectEdit       = "edit"
)

// KnownObjectKinds guards inserts against typos early.
func KnownObjectKind(kind string) bool {
	switch kind {
	case ObjectVillage, ObjectFaction, ObjectNPCGroup,
		ObjectEnemyGroup, ObjectMerchant, ObjectEdit:
		return true
	}
	return false
}

// World is one persistent, loadable game world.
type World struct {
	ID                   int64
	Name                 string
	Seed                 int64
	WW, WH               int
	SpawnX, SpawnY       int
	IsActive             bool
	CreatedAt, UpdatedAt time.Time
}

// WorldObject is one authored placement (village, faction, group,
// merchant, terrain edit). Payload is free-form JSON per kind.
type WorldObject struct {
	ID                   int64
	WorldID              int64
	Kind                 string
	Name                 string
	Seed                 int64
	HomeX, HomeY         int
	Radius               int
	Tiles                json.RawMessage `json:"tiles"`
	Payload              json.RawMessage `json:"data"`
	CreatedAt, UpdatedAt time.Time
}

// ObjectState is the runtime half of a placement — whatever mutates
// while the world is served (HP, respawn timers, position drift).
type ObjectState struct {
	ObjectID  int64
	State     json.RawMessage
	UpdatedAt time.Time
}

// WorldSnapshot is a checkpoint: terrain + meta at a moment.
type WorldSnapshot struct {
	ID        int64
	WorldID   int64
	Label     string
	Terrain   string
	Meta      json.RawMessage
	CreatedAt time.Time
}

// validateWorld rejects nil records, empty names, out-of-range dims,
// and spawn coordinates outside the board before any SQL runs.
func validateWorld(w *World) error {
	if w == nil {
		return errors.New("world is nil")
	}
	if strings.TrimSpace(w.Name) == "" {
		return errors.New("world name is required")
	}
	if w.WW < minWorldW || w.WW > maxWorldW {
		return fmt.Errorf("world width %d out of range [%d,%d]", w.WW, minWorldW, maxWorldW)
	}
	if w.WH < minWorldH || w.WH > maxWorldH {
		return fmt.Errorf("world height %d out of range [%d,%d]", w.WH, minWorldH, maxWorldH)
	}
	if w.SpawnX < 0 || w.SpawnX >= w.WW {
		return fmt.Errorf("spawn x %d out of range [0,%d)", w.SpawnX, w.WW)
	}
	if w.SpawnY < 0 || w.SpawnY >= w.WH {
		return fmt.Errorf("spawn y %d out of range [0,%d)", w.SpawnY, w.WH)
	}
	return nil
}

// normalizeJSONField applies a default for absent/empty/null JSON and
// validates size, syntax, and top-level shape (want '[' for arrays, '{'
// for objects). It never mutates the caller's slice.
func normalizeJSONField(raw json.RawMessage, def string, want byte, field string) (json.RawMessage, error) {
	if len(raw) == 0 {
		return json.RawMessage(def), nil
	}
	if len(raw) > maxObjectJSONBytes {
		return nil, fmt.Errorf("%s exceeds %d bytes", field, maxObjectJSONBytes)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return json.RawMessage(def), nil
	}
	if trimmed[0] != want {
		shape := "array"
		if want == '{' {
			shape = "object"
		}
		return nil, fmt.Errorf("%s must be a JSON %s", field, shape)
	}
	if !json.Valid(trimmed) {
		return nil, fmt.Errorf("%s is not valid JSON", field)
	}
	out := make(json.RawMessage, len(trimmed))
	copy(out, trimmed)
	return out, nil
}

func validateObjectInput(o *WorldObject) (tiles, payload json.RawMessage, err error) {
	if o == nil {
		return nil, nil, errors.New("object is nil")
	}
	if !KnownObjectKind(o.Kind) {
		return nil, nil, fmt.Errorf("unknown kind %q", o.Kind)
	}
	if o.WorldID <= 0 {
		return nil, nil, errors.New("world id is required")
	}
	if o.Radius < 0 || o.Radius > maxObjectRadius {
		return nil, nil, fmt.Errorf("radius %d out of range [0,%d]", o.Radius, maxObjectRadius)
	}
	tiles, err = normalizeJSONField(o.Tiles, "[]", '[', "tiles")
	if err != nil {
		return nil, nil, err
	}
	payload, err = normalizeJSONField(o.Payload, "{}", '{', "data")
	if err != nil {
		return nil, nil, err
	}
	return tiles, payload, nil
}

// --- worlds -----------------------------------------------------------------

// CreateWorld inserts a world; ErrConflict when the name is taken.
func (r *Relational) CreateWorld(ctx context.Context, w *World) error {
	if err := r.avail(); err != nil {
		return err
	}
	if err := validateWorld(w); err != nil {
		return fmt.Errorf("storage: create world: %w", err)
	}
	err := r.pool.QueryRow(ctx,
		`INSERT INTO worlds (name, seed, ww, wh, spawn_x, spawn_y)
		 VALUES ($1, $2, $3, $4, $5, $6)
		 RETURNING id, created_at, updated_at`,
		w.Name, w.Seed, w.WW, w.WH, w.SpawnX, w.SpawnY,
	).Scan(&w.ID, &w.CreatedAt, &w.UpdatedAt)
	if isUniqueViolation(err) {
		return ErrConflict
	}
	if err != nil {
		return fmt.Errorf("storage: create world: %w", err)
	}
	return nil
}

// WorldCard is the listing view of a saved world.
type WorldCard struct {
	ID        int64
	Name      string
	WW, WH    int
	IsActive  bool
	UpdatedAt time.Time
}

// ListWorlds returns every saved world (newest first).
func (r *Relational) ListWorlds(ctx context.Context) ([]WorldCard, error) {
	if err := r.avail(); err != nil {
		return nil, err
	}
	rows, err := r.pool.Query(ctx,
		`SELECT id, name, ww, wh, is_active, updated_at
		 FROM worlds ORDER BY updated_at DESC, id DESC`)
	if err != nil {
		return nil, fmt.Errorf("storage: list worlds: %w", err)
	}
	defer rows.Close()
	out := []WorldCard{}
	for rows.Next() {
		var c WorldCard
		if err := rows.Scan(&c.ID, &c.Name, &c.WW, &c.WH, &c.IsActive, &c.UpdatedAt); err != nil {
			return nil, fmt.Errorf("storage: scan world card: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: list worlds: %w", err)
	}
	return out, nil
}

// World fetches one saved world (ErrNotFound when absent).
func (r *Relational) World(ctx context.Context, id int64) (World, error) {
	if err := r.avail(); err != nil {
		return World{}, err
	}
	var w World
	err := r.pool.QueryRow(ctx,
		`SELECT id, name, seed, ww, wh, spawn_x, spawn_y, is_active, created_at, updated_at
		 FROM worlds WHERE id = $1`, id,
	).Scan(&w.ID, &w.Name, &w.Seed, &w.WW, &w.WH, &w.SpawnX, &w.SpawnY,
		&w.IsActive, &w.CreatedAt, &w.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return World{}, ErrNotFound
	}
	if err != nil {
		return World{}, fmt.Errorf("storage: fetch world: %w", err)
	}
	return w, nil
}

// ActiveWorld fetches the one world currently being served.
func (r *Relational) ActiveWorld(ctx context.Context) (World, error) {
	if err := r.avail(); err != nil {
		return World{}, err
	}
	var w World
	err := r.pool.QueryRow(ctx,
		`SELECT id, name, seed, ww, wh, spawn_x, spawn_y, is_active, created_at, updated_at
		 FROM worlds WHERE is_active = true`,
	).Scan(&w.ID, &w.Name, &w.Seed, &w.WW, &w.WH, &w.SpawnX, &w.SpawnY,
		&w.IsActive, &w.CreatedAt, &w.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return World{}, ErrNotFound
	}
	if err != nil {
		return World{}, fmt.Errorf("storage: fetch active world: %w", err)
	}
	return w, nil
}

// worldActivationLock serializes concurrent ActivateWorld transactions
// so the one-active-world invariant is never raced (backed by the
// partial unique index idx_worlds_one_active).
const worldActivationLock int64 = 0x61696d7564776c64 // "aimudwld"

// ActivateWorld makes world id the one being served (singular row
// flipped inside a transaction with a deterministic lock order).
func (r *Relational) ActivateWorld(ctx context.Context, id int64) error {
	if err := r.avail(); err != nil {
		return err
	}
	if id <= 0 {
		return ErrNotFound
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("storage: activate world: %w", err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, worldActivationLock); err != nil {
		return fmt.Errorf("storage: activate world: %w", err)
	}
	var existing int64
	if err := tx.QueryRow(ctx,
		`SELECT id FROM worlds WHERE id = $1 FOR UPDATE`, id).Scan(&existing); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return fmt.Errorf("storage: activate world: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`UPDATE worlds SET is_active = false WHERE is_active AND id <> $1`, id); err != nil {
		return fmt.Errorf("storage: activate world: %w", err)
	}
	tag, err := tx.Exec(ctx,
		`UPDATE worlds SET is_active = true, updated_at = now() WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("storage: activate world: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("storage: activate world: %w", err)
	}
	return nil
}

// DeleteWorld removes the world and cascades its content.
func (r *Relational) DeleteWorld(ctx context.Context, id int64) error {
	if err := r.avail(); err != nil {
		return err
	}
	tag, err := r.pool.Exec(ctx, `DELETE FROM worlds WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("storage: delete world: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// --- world_objects ----------------------------------------------------------

// UpsertObject inserts or edits one placement. With o.ID == 0 it's an
// insert (id assigned); with an existing o.ID the row is updated, scoped
// to o.WorldID. Validation runs before SQL; the caller's slices are not
// mutated on failure.
func (r *Relational) UpsertObject(ctx context.Context, o *WorldObject) error {
	if err := r.avail(); err != nil {
		return err
	}
	tiles, payload, verr := validateObjectInput(o)
	if verr != nil {
		return fmt.Errorf("storage: upsert object: %w", verr)
	}
	var err error
	if o.ID == 0 {
		err = r.pool.QueryRow(ctx,
			`INSERT INTO world_objects (world_id, kind, name, seed, home_x, home_y, radius, tiles, data)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8::jsonb, $9::jsonb)
			 RETURNING id, created_at, updated_at`,
			o.WorldID, o.Kind, o.Name, o.Seed, o.HomeX, o.HomeY, o.Radius, tiles, payload,
		).Scan(&o.ID, &o.CreatedAt, &o.UpdatedAt)
	} else {
		err = r.pool.QueryRow(ctx,
			`UPDATE world_objects SET kind = $1, name = $2, seed = $3, home_x = $4, home_y = $5,
			    radius = $6, tiles = $7::jsonb, data = $8::jsonb, updated_at = now()
			 WHERE id = $9 AND world_id = $10
			 RETURNING id, created_at, updated_at`,
			o.Kind, o.Name, o.Seed, o.HomeX, o.HomeY, o.Radius, tiles, payload, o.ID, o.WorldID,
		).Scan(&o.ID, &o.CreatedAt, &o.UpdatedAt)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound // editing a placement that is not there
	}
	if isForeignKeyViolation(err) {
		return ErrNotFound // parent world missing
	}
	if isUniqueViolation(err) {
		return ErrConflict
	}
	if err != nil {
		return fmt.Errorf("storage: upsert object: %w", err)
	}
	o.Tiles = tiles
	o.Payload = payload
	return nil
}

// DeleteObject removes one placement (its object_state cascades).
func (r *Relational) DeleteObject(ctx context.Context, objectID int64) error {
	if err := r.avail(); err != nil {
		return err
	}
	tag, err := r.pool.Exec(ctx, `DELETE FROM world_objects WHERE id = $1`, objectID)
	if err != nil {
		return fmt.Errorf("storage: delete object: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// ListObjects returns the world's placements, optionally filtered by
// kinds, ordered by id (creation order) so replay order is deterministic
// and stable across updates/vacuum.
func (r *Relational) ListObjects(ctx context.Context, worldID int64, kinds ...string) ([]WorldObject, error) {
	if err := r.avail(); err != nil {
		return nil, err
	}
	q := `SELECT id, world_id, kind, name, seed, home_x, home_y, radius, tiles, data, created_at, updated_at
	      FROM world_objects WHERE world_id = $1`
	args := []any{worldID}
	if len(kinds) > 0 {
		q += ` AND kind = ANY($2)`
		args = append(args, kinds)
	}
	q += ` ORDER BY id`

	rows, err := r.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("storage: list objects: %w", err)
	}
	defer rows.Close()
	out := []WorldObject{}
	for rows.Next() {
		var o WorldObject
		if err := rows.Scan(&o.ID, &o.WorldID, &o.Kind, &o.Name, &o.Seed,
			&o.HomeX, &o.HomeY, &o.Radius, &o.Tiles, &o.Payload, &o.CreatedAt, &o.UpdatedAt); err != nil {
			return nil, fmt.Errorf("storage: scan object: %w", err)
		}
		out = append(out, o)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: list objects: %w", err)
	}
	return out, nil
}

// GetObjectState reads one object's runtime half.
func (r *Relational) GetObjectState(ctx context.Context, objectID int64) (ObjectState, error) {
	if err := r.avail(); err != nil {
		return ObjectState{}, err
	}
	var st ObjectState
	err := r.pool.QueryRow(ctx,
		`SELECT object_id, cur_state, updated_at FROM object_state WHERE object_id = $1`, objectID,
	).Scan(&st.ObjectID, &st.State, &st.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return ObjectState{}, ErrNotFound
	}
	if err != nil {
		return ObjectState{}, fmt.Errorf("storage: get object state: %w", err)
	}
	return st, nil
}

// PutObjectState upserts one object's runtime half. Missing parent
// objects map to ErrNotFound; empty/null state defaults to {}.
func (r *Relational) PutObjectState(ctx context.Context, st *ObjectState) error {
	if err := r.avail(); err != nil {
		return err
	}
	if st == nil {
		return fmt.Errorf("storage: put object state: state is nil")
	}
	if st.ObjectID <= 0 {
		return ErrNotFound
	}
	state, verr := normalizeJSONField(st.State, "{}", '{', "state")
	if verr != nil {
		return fmt.Errorf("storage: put object state: %w", verr)
	}
	err := r.pool.QueryRow(ctx,
		`INSERT INTO object_state (object_id, cur_state)
		 SELECT $1::bigint, $2::jsonb
		 WHERE EXISTS (SELECT 1 FROM world_objects WHERE id = $1::bigint)
		 ON CONFLICT (object_id) DO UPDATE SET cur_state = EXCLUDED.cur_state, updated_at = now()
		 RETURNING updated_at`,
		st.ObjectID, state,
	).Scan(&st.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if isForeignKeyViolation(err) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("storage: put object state: %w", err)
	}
	st.State = state
	return nil
}

// --- snapshots ---------------------------------------------------------------

// SaveSnapshot stores a full terrain checkpoint for the world.
func (r *Relational) SaveSnapshot(ctx context.Context, s *WorldSnapshot) error {
	if err := r.avail(); err != nil {
		return err
	}
	if s == nil {
		return fmt.Errorf("storage: save snapshot: snapshot is nil")
	}
	if s.WorldID <= 0 {
		return ErrNotFound
	}
	meta, verr := normalizeJSONField(s.Meta, "{}", '{', "meta")
	if verr != nil {
		return fmt.Errorf("storage: save snapshot: %w", verr)
	}
	err := r.pool.QueryRow(ctx,
		`INSERT INTO world_snapshots (world_id, label, terrain, meta)
		 VALUES ($1, $2, $3, $4::jsonb) RETURNING id, created_at`,
		s.WorldID, s.Label, s.Terrain, meta,
	).Scan(&s.ID, &s.CreatedAt)
	if isForeignKeyViolation(err) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("storage: save snapshot: %w", err)
	}
	s.Meta = meta
	return nil
}

// Snapshot is an alias kept stable for callers naming states.
func (r *Relational) LatestSnapshot(ctx context.Context, worldID int64) (WorldSnapshot, error) {
	if err := r.avail(); err != nil {
		return WorldSnapshot{}, err
	}
	var s WorldSnapshot
	err := r.pool.QueryRow(ctx,
		`SELECT id, world_id, label, terrain, meta, created_at
		 FROM world_snapshots WHERE world_id = $1
		 ORDER BY created_at DESC, id DESC LIMIT 1`, worldID,
	).Scan(&s.ID, &s.WorldID, &s.Label, &s.Terrain, &s.Meta, &s.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return WorldSnapshot{}, ErrNotFound
	}
	if err != nil {
		return WorldSnapshot{}, fmt.Errorf("storage: latest snapshot: %w", err)
	}
	return s, nil
}

// DeleteSnapshot removes one checkpoint.
func (r *Relational) DeleteSnapshot(ctx context.Context, id int64) error {
	if err := r.avail(); err != nil {
		return err
	}
	tag, err := r.pool.Exec(ctx, `DELETE FROM world_snapshots WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("storage: delete snapshot: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// --- helpers -----------------------------------------------------------------

func (r *Relational) avail() error {
	if r == nil || r.pool == nil {
		return ErrNotAvailable
	}
	return nil
}

func sqlState(err error) string {
	var pgErr interface{ SQLState() string }
	if errors.As(err, &pgErr) {
		return pgErr.SQLState()
	}
	return ""
}

// isUniqueViolation maps pg's 23505 to the package-level ErrConflict.
func isUniqueViolation(err error) bool {
	if sqlState(err) == "23505" {
		return true
	}
	return err != nil && strings.Contains(err.Error(), "duplicate key value")
}

// isForeignKeyViolation maps pg's 23503 (missing parent row) to ErrNotFound.
func isForeignKeyViolation(err error) bool {
	if sqlState(err) == "23503" {
		return true
	}
	return err != nil && strings.Contains(err.Error(), "foreign key constraint")
}

// --- narration commits (slice 5: lore edits build on each other) ------------
//
// Narrative edits are COMMITS, not hot overwrites: each edit inserts
// revision `tip+1` over the current tip of its key. Reads return the
// TIP. Boot never trusts the hot layer — the village row's authored
// convo seeds revision 1 (base_rev = 0: the prior tip before any edit),
// and every later edit extends the chain with base_rev = prior tip.
// Restart replays the chain in-order; nothing "goes hot".

// NarrCommits is the NarrStore adapter over the relational narration
// commit chain (*storage.Document satisfies nothing here — lore lives
// in the schema'd side so revisions replay from the world record).
type NarrCommits struct {
	r       *Relational
	worldID int64
}

// NewNarrCommits binds the commit adapter to one world's rows.
func NewNarrCommits(r *Relational, worldID int64) *NarrCommits {
	return &NarrCommits{r: r, worldID: worldID}
}

func (n *NarrCommits) avail() error {
	if n == nil || n.r == nil {
		return ErrNotAvailable
	}
	return n.r.avail()
}

// tipRev reads the highest revision for a key (0 = nothing committed).
func (n *NarrCommits) tipRev(ctx context.Context, key string) (int, error) {
	var rev int
	err := n.r.pool.QueryRow(ctx,
		`SELECT COALESCE(MAX(rev), 0) FROM narr_revisions WHERE world_id = $1 AND key = $2`,
		n.worldID, key).Scan(&rev)
	if err != nil {
		return 0, fmt.Errorf("storage: narr tip: %w", err)
	}
	return rev, nil
}

// narrLockKey derives a deterministic transaction advisory-lock key for
// one (world, key) commit chain.
func narrLockKey(worldID int64, key string) int64 {
	h := fnv.New64a()
	_, _ = fmt.Fprintf(h, "%d\x00%s", worldID, key)
	return int64(h.Sum64())
}

// PutNarrDoc commits ONE revision atomically: under a per-(world,key)
// transaction advisory lock it reads the current tip and inserts
// rev = tip+1 with base_rev = tip (0 for the first revision). Concurrent
// commits serialize and produce contiguous unique revs; nothing overwrites.
func (n *NarrCommits) PutNarrDoc(ctx context.Context, key string, v any) error {
	if err := n.avail(); err != nil {
		return err
	}
	raw, err := marshalDoc(v)
	if err != nil {
		return err
	}
	tx, err := n.r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("storage: narr commit: %w", err)
	}
	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock($1)`, narrLockKey(n.worldID, key)); err != nil {
		return fmt.Errorf("storage: narr commit: %w", err)
	}
	var tip int
	if err := tx.QueryRow(ctx,
		`SELECT COALESCE(MAX(rev), 0) FROM narr_revisions WHERE world_id = $1 AND key = $2`,
		n.worldID, key).Scan(&tip); err != nil {
		return fmt.Errorf("storage: narr commit: read tip: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO narr_revisions (world_id, key, rev, base_rev, payload, author)
		 VALUES ($1, $2, $3, $4, $5::jsonb, 'harness')`,
		n.worldID, key, tip+1, tip, raw,
	); err != nil {
		return fmt.Errorf("storage: narr commit: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("storage: narr commit: %w", err)
	}
	return nil
}

// NarrDocByKey reads the tip revision's payload for a key.
// ErrNotFound when the key has no commits yet.
func (n *NarrCommits) NarrDocByKey(ctx context.Context, key string, v any) error {
	if err := n.avail(); err != nil {
		return err
	}
	var raw string
	err := n.r.pool.QueryRow(ctx,
		`SELECT payload FROM narr_revisions
		 WHERE world_id = $1 AND key = $2
		 ORDER BY rev DESC LIMIT 1`,
		n.worldID, key).Scan(&raw)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return fmt.Errorf("storage: narr tip read: %w", err)
	}
	return decodeDoc(raw, v)
}
