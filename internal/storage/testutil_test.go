package storage

// Real-database integration test harness (WP-19).
//
// Isolation & safety:
//   - STORAGE_INTEGRATION=1 gates the integration suite. Unit tests never need
//     a database; with the gate enabled, tests fail loudly (never skip) if the
//     configured databases are unreachable or the DSN guard rejects them.
//   - Every integration test gets its own PostgreSQL schema on the target
//     database. The schema name is generated per process/run/test
//     (wp19_test_<pid>_<start-nanos>_<seq>) and production connectPostgres/
//     connectDocument run against it with `search_path` set to that schema, so
//     migrations and all test writes/reads stay inside the private schema. The
//     public/live schema (including any active world) is never modified.
//   - Cleanup closes pools and runs `DROP SCHEMA IF EXISTS <exact generated
//     schema> CASCADE` on a fresh bounded background context. It never deletes
//     rows by shared name prefixes or LIKE patterns, and refuses to drop any
//     schema name that does not match the generated test-schema pattern.
//   - DSN guard: the gate requires explicit DSNs (POSTGRES_DSN/DOCUMENT_DSN or
//     the optional STORAGE_TEST_POSTGRES_DSN/STORAGE_TEST_DOCUMENT_DSN
//     overrides). Non-loopback hosts are refused unless
//     STORAGE_TEST_ALLOW_REMOTE_DSN=1 is set for an explicitly test-scoped
//     database; system databases (postgres/template0/template1) are refused.
//   - TestMain verifies that no schema with this run's exact prefix survived
//     the test run when the integration gate was exercised.
//
// Local run (against the repo-pinned postgres:17-alpine containers):
//
//	STORAGE_INTEGRATION=1 go test ./internal/storage -count=1
//
// Optional overrides for an explicitly test-scoped database:
//
//	STORAGE_TEST_POSTGRES_DSN=... STORAGE_TEST_DOCUMENT_DSN=... \
//	  STORAGE_INTEGRATION=1 go test ./internal/storage -count=1

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	integrationEnv        = "STORAGE_INTEGRATION"
	testPostgresDSNEnv    = "STORAGE_TEST_POSTGRES_DSN"
	testDocumentDSNEnv    = "STORAGE_TEST_DOCUMENT_DSN"
	allowRemoteTestDSNEnv = "STORAGE_TEST_ALLOW_REMOTE_DSN"
	testSchemaPrefix      = "wp19_test_"
	roleRelational        = "relational"
	roleDocument          = "document"
)

var (
	testRunID        = fmt.Sprintf("%d_%x", os.Getpid(), time.Now().UnixNano())
	testSchemaSeq    atomic.Uint64
	testSchemaNameRe = regexp.MustCompile(`^wp19_test_[0-9]+_[0-9a-f]+_[0-9]+$`)

	testSchemasCreated atomic.Int64
	testSchemaRolesMu  sync.Mutex
	testSchemaRoles    = map[string]bool{}
)

// TestMain adds a run-scoped leftover-schema check after integration tests.
// It only talks to the database when at least one isolated schema was created
// (i.e. the integration gate actually ran tests).
func TestMain(m *testing.M) {
	code := m.Run()
	if os.Getenv(integrationEnv) == "1" && testSchemasCreated.Load() > 0 {
		if err := verifyNoLeftoverTestSchemas(); err != nil {
			fmt.Fprintf(os.Stderr, "storage integration cleanup verification failed: %v\n", err)
			if code == 0 {
				code = 1
			}
		}
	}
	os.Exit(code)
}

// integrationEnabled keeps the local default (no database) green and ensures
// gate-enabled runs never silently skip. Callers use the isolated* helpers,
// which also fail with a clear message if the database is unreachable.
func integrationEnabled(t *testing.T) {
	t.Helper()
	if os.Getenv(integrationEnv) != "1" {
		t.Skip("set STORAGE_INTEGRATION=1 to run against real databases")
	}
}

// integrationTestConfig resolves the integration config once with fail-fast
// retry values (no slow startup retries in tests) and optional explicit
// test-scoped DSN overrides.
func integrationTestConfig() Config {
	cfg := ConfigFromEnv()
	if v := os.Getenv(testPostgresDSNEnv); v != "" {
		cfg.PostgresDSN = v
	}
	if v := os.Getenv(testDocumentDSNEnv); v != "" {
		cfg.DocumentDSN = v
	}
	cfg.MaxRetries = 1
	cfg.RetryWait = 50 * time.Millisecond
	return cfg
}

// validateIntegrationDSN enforces the destructive-safety guard: tests only
// create/drop an isolated schema on an explicit, non-system, loopback/dev
// database unless the operator explicitly opts into a test-scoped remote DB.
func validateIntegrationDSN(role, dsn string, allowRemote bool) error {
	if strings.TrimSpace(dsn) == "" {
		return fmt.Errorf("%s DSN is empty (set POSTGRES_DSN/DOCUMENT_DSN or STORAGE_TEST_POSTGRES_DSN/STORAGE_TEST_DOCUMENT_DSN)", role)
	}
	pc, err := pgconn.ParseConfig(dsn)
	if err != nil {
		return fmt.Errorf("invalid %s DSN: %w", role, err)
	}
	host := strings.ToLower(pc.Host)
	loopback := host == "localhost" || host == "127.0.0.1" || host == "::1" || strings.HasPrefix(host, "/")
	if !loopback && !allowRemote {
		return fmt.Errorf("refusing non-loopback %s host %q (set STORAGE_TEST_ALLOW_REMOTE_DSN=1 only for an explicitly test-scoped remote database)", role, pc.Host)
	}
	switch strings.ToLower(strings.TrimSpace(pc.Database)) {
	case "":
		return fmt.Errorf("%s DSN must name a database", role)
	case "postgres", "template0", "template1":
		return fmt.Errorf("%s DSN targets system database %q; use a test/dev database", role, pc.Database)
	}
	return nil
}

func guardIntegrationDSN(t *testing.T, role, dsn string) {
	t.Helper()
	if err := validateIntegrationDSN(role, dsn, os.Getenv(allowRemoteTestDSNEnv) == "1"); err != nil {
		t.Fatalf("storage integration gate (%s=1): %v", integrationEnv, err)
	}
}

func nextTestSchemaName() string {
	return fmt.Sprintf("%s%s_%d", testSchemaPrefix, testRunID, testSchemaSeq.Add(1))
}

func isTestSchemaName(name string) bool {
	return len(name) <= 63 && testSchemaNameRe.MatchString(name)
}

// addSearchPathToDSN injects the private schema as a pgx runtime parameter.
// pgx sends unknown DSN query parameters as startup RuntimeParams, so every
// pooled connection starts with search_path set to the isolated schema.
func addSearchPathToDSN(baseDSN, schema string) (string, error) {
	if !isTestSchemaName(schema) {
		return "", fmt.Errorf("refusing unsafe test schema name %q", schema)
	}
	if strings.TrimSpace(baseDSN) == "" {
		return "", errors.New("base DSN is empty")
	}
	if strings.HasPrefix(baseDSN, "postgres://") || strings.HasPrefix(baseDSN, "postgresql://") {
		u, err := url.Parse(baseDSN)
		if err != nil {
			return "", fmt.Errorf("parse DSN: %w", err)
		}
		q := u.Query()
		q.Set("search_path", schema)
		u.RawQuery = q.Encode()
		return u.String(), nil
	}
	return strings.TrimSpace(baseDSN) + " search_path=" + schema, nil
}

// createIsolatedSchema creates the per-test private schema under a fresh
// bounded context, registers its exact-name cleanup immediately (so failed
// setup/migration still drops it), and verifies search_path actually resolves
// to it before production migrations run.
func createIsolatedSchema(t *testing.T, role, baseDSN string) string {
	t.Helper()
	guardIntegrationDSN(t, role, baseDSN)

	schema := nextTestSchemaName()
	if !isTestSchemaName(schema) {
		t.Fatalf("internal error: generated unsafe test schema name %q", schema)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, baseDSN)
	if err != nil {
		t.Fatalf("storage integration gate (%s=1) but %s database is unreachable: %v", integrationEnv, role, err)
	}
	defer conn.Close(ctx)

	if _, err := conn.Exec(ctx, `CREATE SCHEMA `+pgx.Identifier{schema}.Sanitize()); err != nil {
		t.Fatalf("storage integration: create isolated %s schema %s: %v", role, schema, err)
	}
	testSchemasCreated.Add(1)
	testSchemaRolesMu.Lock()
	testSchemaRoles[role] = true
	testSchemaRolesMu.Unlock()
	t.Cleanup(func() { dropIsolatedSchema(t, role, baseDSN, schema) })

	dsn, err := addSearchPathToDSN(baseDSN, schema)
	if err != nil {
		t.Fatalf("storage integration: build isolated %s DSN: %v", role, err)
	}
	probe, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("storage integration gate (%s=1): preflight connect isolated %s schema %s: %v", integrationEnv, role, schema, err)
	}
	var current string
	err = probe.QueryRow(ctx, `SELECT current_schema()`).Scan(&current)
	_ = probe.Close(ctx)
	if err != nil {
		t.Fatalf("storage integration: verify isolated %s search_path: %v", role, err)
	}
	if current != schema {
		t.Fatalf("storage integration: isolated %s search_path resolved to %q, want %q", role, current, schema)
	}
	return schema
}

func dropIsolatedSchema(t *testing.T, role, baseDSN, schema string) {
	t.Helper()
	if err := dropIsolatedSchemaChecked(role, baseDSN, schema); err != nil {
		t.Errorf("storage integration cleanup: %v", err)
	}
}

// dropIsolatedSchemaChecked drops exactly one generated private schema using a
// fresh bounded context and verifies it is gone. It is the only destructive
// operation in the integration suite.
func dropIsolatedSchemaChecked(role, baseDSN, schema string) error {
	if !isTestSchemaName(schema) {
		return fmt.Errorf("refusing to drop schema with unexpected name %q", schema)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, baseDSN)
	if err != nil {
		return fmt.Errorf("%s database unreachable while dropping isolated schema %s: %w", role, schema, err)
	}
	defer conn.Close(ctx)

	if _, err := conn.Exec(ctx, `DROP SCHEMA IF EXISTS `+pgx.Identifier{schema}.Sanitize()+` CASCADE`); err != nil {
		return fmt.Errorf("drop isolated %s schema %s: %w", role, schema, err)
	}
	var exists bool
	if err := conn.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM information_schema.schemata WHERE schema_name = $1)`,
		schema).Scan(&exists); err != nil {
		return fmt.Errorf("verify isolated %s schema %s dropped: %w", role, schema, err)
	}
	if exists {
		return fmt.Errorf("isolated %s schema %s still exists after drop", role, schema)
	}
	return nil
}

// verifyNoLeftoverTestSchemas checks only schemas carrying this exact test-run
// prefix (no broad shared-prefix scan) and fails if any survived cleanup.
func verifyNoLeftoverTestSchemas() error {
	cfg := integrationTestConfig()
	testSchemaRolesMu.Lock()
	roles := make([]string, 0, len(testSchemaRoles))
	for role := range testSchemaRoles {
		roles = append(roles, role)
	}
	testSchemaRolesMu.Unlock()

	prefix := testSchemaPrefix + testRunID + "_"
	for _, role := range roles {
		dsn := cfg.PostgresDSN
		if role == roleDocument {
			dsn = cfg.DocumentDSN
		}
		allowRemote := os.Getenv(allowRemoteTestDSNEnv) == "1"
		if err := validateIntegrationDSN(role, dsn, allowRemote); err != nil {
			return err
		}
		left, err := schemasWithPrefix(dsn, prefix)
		if err != nil {
			return fmt.Errorf("verify %s test schemas: %w", role, err)
		}
		if len(left) > 0 {
			return fmt.Errorf("%s leftover isolated test schema(s): %s", role, strings.Join(left, ", "))
		}
	}
	return nil
}

func schemasWithPrefix(dsn, prefix string) ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return nil, fmt.Errorf("database unreachable: %w", err)
	}
	defer conn.Close(ctx)
	rows, err := conn.Query(ctx,
		`SELECT schema_name FROM information_schema.schemata
		 WHERE left(schema_name, length($1::text)) = $1::text ORDER BY schema_name`, prefix)
	if err != nil {
		return nil, fmt.Errorf("list schemas: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("scan schema: %w", err)
		}
		out = append(out, name)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("schema rows: %w", err)
	}
	return out, nil
}

// isolatedRelationalWithSchema connects production connectPostgres against a
// fresh private schema (so migrations run there) and registers close+drop
// cleanup in the right order (pool closes first, then the exact schema drops).
func isolatedRelationalWithSchema(t *testing.T) (*Relational, string) {
	t.Helper()
	integrationEnabled(t)
	cfg := integrationTestConfig()
	schema := createIsolatedSchema(t, roleRelational, cfg.PostgresDSN)
	dsn, err := addSearchPathToDSN(cfg.PostgresDSN, schema)
	if err != nil {
		t.Fatalf("storage integration: build isolated relational DSN: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	rel, err := connectPostgres(ctx, dsn, cfg)
	if err != nil {
		t.Fatalf("storage integration gate (%s=1): connect isolated relational schema %s: %v", integrationEnv, schema, err)
	}
	t.Cleanup(rel.Close)
	return rel, schema
}

func isolatedRelational(t *testing.T) *Relational {
	t.Helper()
	rel, _ := isolatedRelationalWithSchema(t)
	return rel
}

func isolatedDocumentWithSchema(t *testing.T) (*Document, string) {
	t.Helper()
	integrationEnabled(t)
	cfg := integrationTestConfig()
	schema := createIsolatedSchema(t, roleDocument, cfg.DocumentDSN)
	dsn, err := addSearchPathToDSN(cfg.DocumentDSN, schema)
	if err != nil {
		t.Fatalf("storage integration: build isolated document DSN: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	doc, err := connectDocument(ctx, dsn, cfg)
	if err != nil {
		t.Fatalf("storage integration gate (%s=1): connect isolated document schema %s: %v", integrationEnv, schema, err)
	}
	t.Cleanup(doc.Close)
	return doc, schema
}

func isolatedDocument(t *testing.T) *Document {
	t.Helper()
	doc, _ := isolatedDocumentWithSchema(t)
	return doc
}

func isolatedStore(t *testing.T) *Store {
	t.Helper()
	integrationEnabled(t)
	cfg := integrationTestConfig()
	pgSchema := createIsolatedSchema(t, roleRelational, cfg.PostgresDSN)
	docSchema := createIsolatedSchema(t, roleDocument, cfg.DocumentDSN)
	pgDSN, err := addSearchPathToDSN(cfg.PostgresDSN, pgSchema)
	if err != nil {
		t.Fatalf("storage integration: build isolated relational DSN: %v", err)
	}
	docDSN, err := addSearchPathToDSN(cfg.DocumentDSN, docSchema)
	if err != nil {
		t.Fatalf("storage integration: build isolated document DSN: %v", err)
	}
	cfg.PostgresDSN = pgDSN
	cfg.DocumentDSN = docDSN
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	s, err := Connect(ctx, cfg)
	if err != nil {
		t.Fatalf("storage integration gate (%s=1): connect isolated schemas: %v", integrationEnv, err)
	}
	t.Cleanup(s.Close)
	return s
}

// --- unit tests for the isolation helpers (no database required) ------------

func TestTestSchemaNameValidation(t *testing.T) {
	got := nextTestSchemaName()
	if !isTestSchemaName(got) {
		t.Fatalf("generated schema name %q rejected", got)
	}
	bad := []string{
		"",
		"public",
		"wp19_test_",
		"wp19_test_1_1_1; DROP SCHEMA public CASCADE",
		"WP19_TEST_1_1a_1",
		"wp19_test_1_1a_1_1_extra",
		"wp19_test_123_1a2b",
		strings.Repeat("a", 64),
	}
	for _, name := range bad {
		if isTestSchemaName(name) {
			t.Fatalf("unsafe schema name accepted: %q", name)
		}
	}
	// exact generated pattern is accepted
	if !isTestSchemaName("wp19_test_123_1a2b3c_42") {
		t.Fatal("valid generated schema name rejected")
	}
}

func TestDropIsolatedSchemaRejectsUnsafeNames(t *testing.T) {
	for _, name := range []string{"public", "pg_catalog", "wp19_test_x", "wp19_test_1_1a_1; DROP TABLE worlds"} {
		if err := dropIsolatedSchemaChecked(roleRelational, "postgres://u:p@127.0.0.1:1/db?sslmode=disable", name); err == nil || !strings.Contains(err.Error(), "refusing") {
			t.Fatalf("drop schema %q should be refused without connecting, got %v", name, err)
		}
	}
}

func TestAddSearchPathToDSN(t *testing.T) {
	schema := "wp19_test_123_1a2b_1"

	uriDSN, err := addSearchPathToDSN("postgres://aimud:secret@localhost:5432/aimud?sslmode=disable", schema)
	if err != nil {
		t.Fatalf("URI DSN: %v", err)
	}
	u, err := url.Parse(uriDSN)
	if err != nil {
		t.Fatalf("parse rewritten URI: %v", err)
	}
	if u.Query().Get("search_path") != schema {
		t.Fatalf("search_path = %q, want %q (%s)", u.Query().Get("search_path"), schema, uriDSN)
	}
	if u.Query().Get("sslmode") != "disable" || u.User.Username() != "aimud" || u.Path != "/aimud" {
		t.Fatalf("rewritten URI lost connection fields: %s", uriDSN)
	}
	// Production connectPostgres/connectDocument use pgxpool.New(dsn): verify
	// the isolated search_path survives pgxpool's DSN parsing as a runtime
	// startup parameter on every pooled connection.
	poolCfg, err := pgxpool.ParseConfig(uriDSN)
	if err != nil {
		t.Fatalf("pgxpool.ParseConfig rewritten URI: %v", err)
	}
	if poolCfg.ConnConfig.RuntimeParams["search_path"] != schema {
		t.Fatalf("pgxpool runtime search_path = %q, want %q",
			poolCfg.ConnConfig.RuntimeParams["search_path"], schema)
	}

	kwDSN, err := addSearchPathToDSN("host=localhost port=5432 user=aimud dbname=aimud sslmode=disable", schema)
	if err != nil {
		t.Fatalf("keyword DSN: %v", err)
	}
	pc, err := pgconn.ParseConfig(kwDSN)
	if err != nil {
		t.Fatalf("parse rewritten keyword DSN: %v", err)
	}
	if pc.RuntimeParams["search_path"] != schema {
		t.Fatalf("keyword search_path = %q, want %q", pc.RuntimeParams["search_path"], schema)
	}

	if _, err := addSearchPathToDSN("postgres://localhost/aimud", "public"); err == nil {
		t.Fatal("unsafe schema name should be rejected")
	}
}

func TestValidateIntegrationDSN(t *testing.T) {
	if err := validateIntegrationDSN(roleRelational, "", false); err == nil {
		t.Fatal("empty DSN must be rejected")
	}
	if err := validateIntegrationDSN(roleRelational, "://not-a-dsn", false); err == nil {
		t.Fatal("malformed DSN must be rejected")
	}
	for _, dsn := range []string{
		"postgres://aimud:aimud@localhost:5432/aimud?sslmode=disable",
		"postgres://aimud:aimud@127.0.0.1:5432/aimud?sslmode=disable",
		"postgres://aimud:aimud@[::1]:5432/aimud?sslmode=disable",
	} {
		if err := validateIntegrationDSN(roleRelational, dsn, false); err != nil {
			t.Fatalf("loopback DSN rejected: %s: %v", dsn, err)
		}
	}
	remote := "postgres://aimud:aimud@db.example.invalid:5432/aimud?sslmode=disable"
	if err := validateIntegrationDSN(roleRelational, remote, false); err == nil {
		t.Fatal("non-loopback DSN must be rejected without explicit override")
	}
	if err := validateIntegrationDSN(roleRelational, remote, true); err != nil {
		t.Fatalf("explicit remote override should allow test-scoped DSN: %v", err)
	}
	for _, db := range []string{"postgres", "template0", "template1"} {
		dsn := "postgres://aimud:aimud@localhost:5432/" + db + "?sslmode=disable"
		if err := validateIntegrationDSN(roleRelational, dsn, false); err == nil {
			t.Fatalf("system database %s must be rejected", db)
		}
	}
}

// TestIntegrationSchemaIsolationAndCleanup proves the isolation/cleanup
// contract against a real database: writes happen only in the private schema,
// pool close + exact-schema drop remove every object, and the public schema's
// active world / test-unrelated rows are untouched. It also leaves zero
// leftovers for TestMain's run-scoped verification.
func TestIntegrationSchemaIsolationAndCleanup(t *testing.T) {
	integrationEnabled(t)
	cfg := integrationTestConfig()
	guardIntegrationDSN(t, roleRelational, cfg.PostgresDSN)
	guardIntegrationDSN(t, roleDocument, cfg.DocumentDSN)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	baseRel, err := pgx.Connect(ctx, cfg.PostgresDSN)
	if err != nil {
		t.Fatalf("storage integration gate (%s=1) but relational database is unreachable: %v", integrationEnv, err)
	}
	defer baseRel.Close(ctx)
	baseDoc, err := pgx.Connect(ctx, cfg.DocumentDSN)
	if err != nil {
		t.Fatalf("storage integration gate (%s=1) but document database is unreachable: %v", integrationEnv, err)
	}
	defer baseDoc.Close(ctx)

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	isoWorldName := "wp19-iso-world-" + suffix
	isoAccountName := "wp19-iso-account-" + suffix
	isoCredID := "SHA256:wp19-iso-" + suffix

	// Capture the live/public state we promise not to disturb.
	var publicWorlds bool
	if err := baseRel.QueryRow(ctx, `SELECT to_regclass('public.worlds') IS NOT NULL`).Scan(&publicWorlds); err != nil {
		t.Fatalf("inspect public.worlds: %v", err)
	}
	var priorActiveID int64
	var priorActiveName string
	priorActiveFound := false
	if publicWorlds {
		err := baseRel.QueryRow(ctx,
			`SELECT id, name FROM public.worlds WHERE is_active`).Scan(&priorActiveID, &priorActiveName)
		switch {
		case err == nil:
			priorActiveFound = true
		case errors.Is(err, pgx.ErrNoRows):
		default:
			t.Fatalf("read public active world: %v", err)
		}
	}
	publicWorldLeaked := func() bool {
		if !publicWorlds {
			return false
		}
		var exists bool
		if err := baseRel.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM public.worlds WHERE name = $1)`, isoWorldName).Scan(&exists); err != nil {
			t.Fatalf("check public.worlds for leaked test row: %v", err)
		}
		return exists
	}
	if publicWorldLeaked() {
		t.Fatalf("pre-existing public world row with isolated test name %q", isoWorldName)
	}

	var publicDocs bool
	if err := baseDoc.QueryRow(ctx, `SELECT to_regclass('public.documents') IS NOT NULL`).Scan(&publicDocs); err != nil {
		t.Fatalf("inspect public.documents: %v", err)
	}
	publicDocKeys := func() int {
		if !publicDocs {
			return 0
		}
		var n int
		if err := baseDoc.QueryRow(ctx,
			`SELECT count(*) FROM public.documents WHERE key = ANY($1::text[])`,
			[]string{accountKey(isoAccountName), credentialKey("ssh", isoCredID)}).Scan(&n); err != nil {
			t.Fatalf("check public.documents for leaked test rows: %v", err)
		}
		return n
	}
	if n := publicDocKeys(); n != 0 {
		t.Fatalf("pre-existing public document rows for isolated test keys: %d", n)
	}

	var relSchema, docSchema string
	t.Run("relational", func(t *testing.T) {
		rel, schema := isolatedRelationalWithSchema(t)
		relSchema = schema
		subCtx, subCancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer subCancel()
		var current string
		if err := rel.pool.QueryRow(subCtx, `SELECT current_schema()`).Scan(&current); err != nil {
			t.Fatalf("current_schema: %v", err)
		}
		if current != schema {
			t.Fatalf("production pool current_schema=%q want isolated %q", current, schema)
		}
		w := &World{Name: isoWorldName, Seed: 1, WW: 40, WH: 12, SpawnX: 0, SpawnY: 0}
		if err := rel.CreateWorld(subCtx, w); err != nil {
			t.Fatalf("create isolated world: %v", err)
		}
		if err := rel.ActivateWorld(subCtx, w.ID); err != nil {
			t.Fatalf("activate isolated world: %v", err)
		}
		obj := &WorldObject{WorldID: w.ID, Kind: ObjectVillage, Name: "iso-hold", Radius: 4}
		if err := rel.UpsertObject(subCtx, obj); err != nil {
			t.Fatalf("insert isolated object: %v", err)
		}
		if err := rel.PutObjectState(subCtx, &ObjectState{ObjectID: obj.ID, State: []byte(`{"hp":1}`)}); err != nil {
			t.Fatalf("put isolated object state: %v", err)
		}
		if err := rel.SaveSnapshot(subCtx, &WorldSnapshot{WorldID: w.ID, Label: "iso", Terrain: ".."}); err != nil {
			t.Fatalf("save isolated snapshot: %v", err)
		}
		if err := NewNarrCommits(rel, w.ID).PutNarrDoc(subCtx, "narr:iso", map[string]string{"line": "hi"}); err != nil {
			t.Fatalf("put isolated narr doc: %v", err)
		}
		// While the subtest is active the isolated schema exists and the live
		// public schema still has no test row.
		var exists bool
		if err := baseRel.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM information_schema.schemata WHERE schema_name = $1)`, schema).Scan(&exists); err != nil {
			t.Fatalf("check isolated schema existence: %v", err)
		}
		if !exists {
			t.Fatalf("isolated schema %s not created", schema)
		}
		if publicWorldLeaked() {
			t.Fatalf("isolated test world leaked into public.worlds")
		}
	})

	t.Run("document", func(t *testing.T) {
		doc, schema := isolatedDocumentWithSchema(t)
		docSchema = schema
		subCtx, subCancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer subCancel()
		var current string
		if err := doc.pool.QueryRow(subCtx, `SELECT current_schema()`).Scan(&current); err != nil {
			t.Fatalf("current_schema: %v", err)
		}
		if current != schema {
			t.Fatalf("document pool current_schema=%q want isolated %q", current, schema)
		}
		a := Account{
			Name:        isoAccountName,
			Credentials: []Credential{{Type: "ssh", ID: isoCredID, Added: time.Now().UTC()}},
		}
		if err := doc.CreateAccount(subCtx, a); err != nil {
			t.Fatalf("create isolated account: %v", err)
		}
		if err := doc.PutNarrDoc(subCtx, "narr:iso", map[string]string{"line": "hi"}); err != nil {
			t.Fatalf("put isolated narr document: %v", err)
		}
		if n := publicDocKeys(); n != 0 {
			t.Fatalf("isolated document rows leaked into public.documents: %d", n)
		}
	})

	// Subtest cleanups have run by now: both exact schemas must be gone and
	// the public schema must be exactly as we found it.
	for _, tc := range []struct {
		role   string
		conn   *pgx.Conn
		schema string
	}{
		{roleRelational, baseRel, relSchema},
		{roleDocument, baseDoc, docSchema},
	} {
		if tc.schema == "" {
			t.Fatalf("%s isolated schema name not recorded", tc.role)
		}
		var exists bool
		if err := tc.conn.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM information_schema.schemata WHERE schema_name = $1)`, tc.schema).Scan(&exists); err != nil {
			t.Fatalf("check %s cleanup: %v", tc.role, err)
		}
		if exists {
			t.Fatalf("%s isolated schema %s survived cleanup", tc.role, tc.schema)
		}
	}
	if publicWorldLeaked() {
		t.Fatalf("isolated test world leaked into public.worlds")
	}
	if publicWorlds {
		var activeID int64
		var activeName string
		err := baseRel.QueryRow(ctx, `SELECT id, name FROM public.worlds WHERE is_active`).Scan(&activeID, &activeName)
		switch {
		case priorActiveFound:
			if err != nil || activeID != priorActiveID || activeName != priorActiveName {
				t.Fatalf("public active world changed: got (%d,%q,err=%v), want (%d,%q)",
					activeID, activeName, err, priorActiveID, priorActiveName)
			}
		default:
			if !errors.Is(err, pgx.ErrNoRows) {
				t.Fatalf("public active world state changed: err=%v", err)
			}
		}
	} else if priorActiveFound {
		t.Fatal("public.worlds disappeared during isolated test")
	}
	if n := publicDocKeys(); n != 0 {
		t.Fatalf("isolated document rows leaked into public.documents: %d", n)
	}
}
