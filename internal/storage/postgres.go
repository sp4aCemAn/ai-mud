package storage

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Relational is the PostgreSQL-backed RelationalStore — the schema'd
// side of the storage layer.
type Relational struct {
	pool *pgxpool.Pool
}

// connectPool opens a pgx pool with startup retries shared by both
// backends. The pool is only handed back after a successful ping; a
// failed/exhausted retry closes any pool it opened and returns the
// retry error (which already wraps "storage: connect <backend>").
func connectPool(ctx context.Context, backend, dsn string, cfg Config) (*pgxpool.Pool, error) {
	var pool *pgxpool.Pool
	err := retry(ctx, backend, cfg.MaxRetries, cfg.RetryWait, func() error {
		p, err := pgxpool.New(ctx, dsn)
		if err != nil {
			return err
		}
		if err := p.Ping(ctx); err != nil {
			p.Close()
			return err
		}
		pool = p
		return nil
	})
	if err != nil {
		if pool != nil {
			pool.Close()
		}
		return nil, err
	}
	return pool, nil
}

// connectPostgres opens the pool (with startup retries) and migrates.
func connectPostgres(ctx context.Context, dsn string, cfg Config) (*Relational, error) {
	pool, err := connectPool(ctx, "postgres", dsn, cfg)
	if err != nil {
		return nil, err
	}

	r := &Relational{pool: pool}
	if err := r.migrate(ctx); err != nil {
		r.Close()
		return nil, err
	}
	return r, nil
}

// migrate creates the tables the relational side owns. Idempotent.
// A real migration tool (goose/golang-migrate) can take over later —
// this stays honest until the schema grows past a couple of tables.
//
// Additive constraints/indexes only: no column drops or data rewrites.
// CHECK constraints are added NOT VALID so pre-existing rows never block
// startup; they are validated only when a precheck finds zero rows that
// would violate them. Duplicate-row prechecks run before any constraint
// is applied and stop with a clear error (never auto-delete; OA-6).
func (r *Relational) migrate(ctx context.Context) error {
	_, err := r.pool.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS generations (
			id          BIGSERIAL PRIMARY KEY,
			kind        TEXT NOT NULL,
			model       TEXT NOT NULL DEFAULT '',
			prompt      TEXT NOT NULL DEFAULT '',
			output      TEXT NOT NULL DEFAULT '',
			created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
		);
		CREATE INDEX IF NOT EXISTS idx_generations_kind_created
			ON generations (kind, created_at DESC);
		CREATE INDEX IF NOT EXISTS idx_generations_created_id
			ON generations (created_at DESC, id DESC);

		CREATE TABLE IF NOT EXISTS worlds (
			id         BIGSERIAL PRIMARY KEY,
			name       TEXT UNIQUE NOT NULL,
			seed       BIGINT NOT NULL,
			ww         INT NOT NULL,
			wh         INT NOT NULL,
			spawn_x    INT NOT NULL DEFAULT 0,
			spawn_y    INT NOT NULL DEFAULT 0,
			is_active  BOOL NOT NULL DEFAULT false,
			created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
		);
		CREATE UNIQUE INDEX IF NOT EXISTS idx_worlds_one_active
			ON worlds (is_active) WHERE is_active;

		CREATE TABLE IF NOT EXISTS world_objects (
			id         BIGSERIAL PRIMARY KEY,
			world_id   BIGINT NOT NULL REFERENCES worlds(id) ON DELETE CASCADE,
			kind       TEXT NOT NULL,
			name       TEXT NOT NULL DEFAULT '',
			seed       BIGINT NOT NULL DEFAULT 0,
			home_x     INT NOT NULL DEFAULT 0,
			home_y     INT NOT NULL DEFAULT 0,
			radius     INT NOT NULL DEFAULT 0,
			tiles      JSONB NOT NULL DEFAULT '[]',
			data       JSONB NOT NULL DEFAULT '{}',
			created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
		);
		CREATE INDEX IF NOT EXISTS idx_world_objects_world
			ON world_objects (world_id, kind);
		CREATE INDEX IF NOT EXISTS idx_world_objects_world_id_id
			ON world_objects (world_id, id);

		CREATE TABLE IF NOT EXISTS object_state (
			object_id  BIGINT PRIMARY KEY REFERENCES world_objects(id) ON DELETE CASCADE,
			cur_state  JSONB NOT NULL,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
		);

		CREATE TABLE IF NOT EXISTS world_snapshots (
			id         BIGSERIAL PRIMARY KEY,
			world_id   BIGINT NOT NULL REFERENCES worlds(id) ON DELETE CASCADE,
			label      TEXT NOT NULL DEFAULT '',
			terrain    TEXT NOT NULL,
			meta       JSONB NOT NULL DEFAULT '{}',
			created_at TIMESTAMPTZ NOT NULL DEFAULT now()
		);
		CREATE INDEX IF NOT EXISTS idx_world_snapshots_world_created
			ON world_snapshots (world_id, created_at DESC, id DESC);

		CREATE TABLE IF NOT EXISTS narr_revisions (
			id         BIGSERIAL PRIMARY KEY,
			world_id   BIGINT NOT NULL REFERENCES worlds(id) ON DELETE CASCADE,
			key        TEXT NOT NULL,
			rev        INT NOT NULL,
			base_rev   INT,
			payload    JSONB NOT NULL,
			author     TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
			UNIQUE (world_id, key, rev)
		);
		CREATE INDEX IF NOT EXISTS idx_narr_world_key
			ON narr_revisions (world_id, key, rev DESC);
	`)
	if err != nil {
		return fmt.Errorf("storage: postgres migrate: %w", err)
	}

	if err := r.precheckUniqueInvariants(ctx); err != nil {
		return err
	}

	// Additive CHECK constraints (NOT VALID first; validate only when the
	// precheck finds no violating rows). Guards make this idempotent.
	if _, err := r.pool.Exec(ctx, `
		DO $$
		BEGIN
			IF NOT EXISTS (
				SELECT 1 FROM pg_constraint
				WHERE conname = 'worlds_dims_check' AND conrelid = 'worlds'::regclass
			) THEN
				ALTER TABLE worlds ADD CONSTRAINT worlds_dims_check
					CHECK (ww BETWEEN 24 AND 120 AND wh BETWEEN 8 AND 60) NOT VALID;
			END IF;
			IF NOT EXISTS (
				SELECT 1 FROM pg_constraint
				WHERE conname = 'world_objects_radius_check' AND conrelid = 'world_objects'::regclass
			) THEN
				ALTER TABLE world_objects ADD CONSTRAINT world_objects_radius_check
					CHECK (radius BETWEEN 0 AND 64) NOT VALID;
			END IF;
		END $$;
	`); err != nil {
		return fmt.Errorf("storage: postgres migrate constraints: %w", err)
	}
	if err := r.validateCheckIfSafe(ctx, "worlds", "worlds_dims_check",
		`SELECT count(*) FROM worlds WHERE NOT (ww BETWEEN 24 AND 120 AND wh BETWEEN 8 AND 60)`); err != nil {
		return err
	}
	if err := r.validateCheckIfSafe(ctx, "world_objects", "world_objects_radius_check",
		`SELECT count(*) FROM world_objects WHERE NOT (radius BETWEEN 0 AND 64)`); err != nil {
		return err
	}
	return nil
}

// precheckUniqueInvariants refuses migration when duplicate rows would
// violate a unique invariant. Existing schema constraints normally make
// this impossible, but the check is cheap and makes the OA-6 safeguard
// explicit (report/stop; never auto-delete).
func (r *Relational) precheckUniqueInvariants(ctx context.Context) error {
	checks := []struct {
		what  string
		query string
	}{
		{"worlds.name duplicates",
			`SELECT count(*) FROM (SELECT name FROM worlds GROUP BY name HAVING count(*) > 1) d`},
		{"active worlds duplicates",
			`SELECT count(*) FROM (SELECT 1 FROM worlds WHERE is_active GROUP BY is_active HAVING count(*) > 1) d`},
		{"narr_revisions (world_id,key,rev) duplicates",
			`SELECT count(*) FROM (SELECT world_id, key, rev FROM narr_revisions GROUP BY world_id, key, rev HAVING count(*) > 1) d`},
	}
	for _, c := range checks {
		var n int64
		if err := r.pool.QueryRow(ctx, c.query).Scan(&n); err != nil {
			return fmt.Errorf("storage: postgres migrate precheck %s: %w", c.what, err)
		}
		if n > 0 {
			return fmt.Errorf("storage: postgres migrate precheck: %s: %d duplicate group(s); refusing to apply constraints without owner-approved cleanup", c.what, n)
		}
	}
	return nil
}

// validateCheckIfSafe validates a NOT VALID check constraint only when
// zero existing rows violate it, logging a warning otherwise (owner
// cleanup stays manual per OA-6).
func (r *Relational) validateCheckIfSafe(ctx context.Context, table, constraint, badCountQuery string) error {
	var validated bool
	err := r.pool.QueryRow(ctx, `
		SELECT convalidated FROM pg_constraint
		WHERE conname = $1 AND conrelid = $2::regclass
	`, constraint, table).Scan(&validated)
	if err != nil {
		return fmt.Errorf("storage: postgres migrate inspect %s: %w", constraint, err)
	}
	if validated {
		return nil
	}
	var bad int64
	if err := r.pool.QueryRow(ctx, badCountQuery).Scan(&bad); err != nil {
		return fmt.Errorf("storage: postgres migrate precheck %s: %w", constraint, err)
	}
	if bad > 0 {
		slog.Warn("storage: constraint left NOT VALID (existing rows need owner review)",
			"table", table, "constraint", constraint, "violating_rows", bad)
		return nil
	}
	if _, err := r.pool.Exec(ctx,
		fmt.Sprintf(`ALTER TABLE %s VALIDATE CONSTRAINT %s`, table, constraint)); err != nil {
		return fmt.Errorf("storage: postgres migrate validate %s: %w", constraint, err)
	}
	return nil
}

func (r *Relational) Ping(ctx context.Context) error {
	if r == nil || r.pool == nil {
		return ErrNotAvailable
	}
	return r.pool.Ping(ctx)
}

func (r *Relational) SaveGeneration(ctx context.Context, g Generation) (Generation, error) {
	if r == nil || r.pool == nil {
		return Generation{}, ErrNotAvailable
	}
	err := r.pool.QueryRow(ctx,
		`INSERT INTO generations (kind, model, prompt, output) VALUES ($1, $2, $3, $4)
		 RETURNING id, created_at`,
		g.Kind, g.Model, g.Prompt, g.Output,
	).Scan(&g.ID, &g.CreatedAt)
	if err != nil {
		return Generation{}, fmt.Errorf("storage: save generation: %w", err)
	}
	return g, nil
}

func (r *Relational) RecentGenerations(ctx context.Context, limit int) ([]Generation, error) {
	if r == nil || r.pool == nil {
		return nil, ErrNotAvailable
	}
	limit = clampListLimit(limit)
	out := []Generation{}
	if limit == 0 {
		return out, nil
	}
	rows, err := r.pool.Query(ctx,
		`SELECT id, kind, model, prompt, output, created_at
		 FROM generations ORDER BY created_at DESC, id DESC LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("storage: recent generations: %w", err)
	}
	defer rows.Close()

	out = make([]Generation, 0, limit)
	for rows.Next() {
		var g Generation
		if err := rows.Scan(&g.ID, &g.Kind, &g.Model, &g.Prompt, &g.Output, &g.CreatedAt); err != nil {
			return nil, fmt.Errorf("storage: scan generation: %w", err)
		}
		out = append(out, g)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: recent generations: %w", err)
	}
	return out, nil
}

func (r *Relational) Close() {
	if r != nil && r.pool != nil {
		r.pool.Close()
	}
}

func wrap(backend string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("storage: connect %s: %w", backend, err)
}
