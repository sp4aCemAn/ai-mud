package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Document is the second PostgreSQL container used AS a document store:
// rows are `key → jsonb`, so documents keep whatever shape they need
// without schema migrations. Backed by the same driver/engine as the
// relational side — one dependency, two data models.
type Document struct {
	pool *pgxpool.Pool
}

// connectDocument opens the pool for the document backend and migrates.
func connectDocument(ctx context.Context, dsn string, cfg Config) (*Document, error) {
	var pool *pgxpool.Pool
	err := retry(ctx, "docdb", cfg.MaxRetries, cfg.RetryWait, func() error {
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

	d := &Document{pool: pool}
	if err := d.migrate(ctx); err != nil {
		d.Close()
		return nil, err
	}
	return d, nil
}

// migrate creates the single documents table and the additive indexes
// needed by account queries. Idempotent — the whole point of the
// document backend is that user payloads never need a migration.
func (d *Document) migrate(ctx context.Context) error {
	_, err := d.pool.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS documents (
			key         TEXT PRIMARY KEY,
			doc         JSONB NOT NULL,
			created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
			updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
		);
		CREATE INDEX IF NOT EXISTS idx_documents_unverified_accounts
			ON documents (created_at, key)
			WHERE key LIKE 'account:%'
			  AND COALESCE(doc->>'password_acked', 'false') = 'false';
	`)
	if err != nil {
		return fmt.Errorf("storage: docdb migrate: %w", err)
	}
	return nil
}

func (d *Document) Ping(ctx context.Context) error {
	if d == nil || d.pool == nil {
		return ErrNotAvailable
	}
	return d.pool.Ping(ctx)
}

// --- accounts ---------------------------------------------------------------
//
// Layout inside the single jsonb-documents table:
//
//	account:<name>   → the Account document
//	cred:<type>:<id> → {"account": "<name>"} — the credential index
//
// All account mutations serialize on a transaction-scoped advisory lock
// (one namespace lock; account/credential keys are the only documents
// mutated through these APIs and the volume is tiny). Inside that lock
// we still use conditional SQL (`ON CONFLICT DO NOTHING` + affected-row
// checks, `SELECT ... FOR UPDATE`, and atomic jsonb field updates) so
// concurrent create/rename/attach/password/ack calls cannot lose updates
// or leave a credential pointing at two accounts. The advisory lock
// guarantees a deterministic lock order and avoids multi-row deadlocks.

func accountKey(name string) string     { return "account:" + name }
func credentialKey(t, id string) string { return "cred:" + t + ":" + id }

// accountNamespaceLock is the fixed transaction advisory-lock key for
// document account mutations.
const accountNamespaceLock int64 = 0x61696d7564616363 // "aimudacc"

func lockAccountNamespace(ctx context.Context, tx pgx.Tx) error {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, accountNamespaceLock); err != nil {
		return fmt.Errorf("storage: lock accounts: %w", err)
	}
	return nil
}

// docWriter is satisfied by both *pgxpool.Pool and *pgx.Tx, letting
// multi-document operations run on a transaction while single-document
// ones use the pool.
type docWriter interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

func marshalDoc(v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", fmt.Errorf("storage: encode document: %w", err)
	}
	return string(b), nil
}

func decodeDoc(raw string, v any) error {
	if err := json.Unmarshal([]byte(raw), v); err != nil {
		return fmt.Errorf("storage: decode document: %w", err)
	}
	return nil
}

func decodeDocCtx(op, raw string, v any) error {
	if err := json.Unmarshal([]byte(raw), v); err != nil {
		return fmt.Errorf("storage: %s: decode document: %w", op, err)
	}
	return nil
}

// insertDocOnce inserts a new document only when the key is free.
// It returns false when the key already exists (no overwrite).
func insertDocOnce(ctx context.Context, qx docWriter, key, doc string, createdAt time.Time) (bool, error) {
	tag, err := qx.Exec(ctx, `
		INSERT INTO documents (key, doc, created_at, updated_at) VALUES ($1, $2, $3, now())
		ON CONFLICT (key) DO NOTHING
	`, key, doc, createdAt)
	if err != nil {
		return false, fmt.Errorf("storage: insert document: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// updateExistingDoc atomically replaces an existing document row's doc.
// It returns false when the key no longer exists.
func updateExistingDoc(ctx context.Context, qx docWriter, key, doc string) (bool, error) {
	tag, err := qx.Exec(ctx, `
		UPDATE documents SET doc = $2, updated_at = now() WHERE key = $1
	`, key, doc)
	if err != nil {
		return false, fmt.Errorf("storage: update document: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

func upsertDoc(ctx context.Context, qx docWriter, key, doc string) error {
	_, err := qx.Exec(ctx, `
		INSERT INTO documents (key, doc, created_at, updated_at) VALUES ($1, $2, now(), now())
		ON CONFLICT (key) DO UPDATE SET doc = EXCLUDED.doc, updated_at = now()
	`, key, doc)
	if err != nil {
		return fmt.Errorf("storage: save document: %w", err)
	}
	return nil
}

func deleteDoc(ctx context.Context, qx docWriter, key string) error {
	if _, err := qx.Exec(ctx, `DELETE FROM documents WHERE key = $1`, key); err != nil {
		return fmt.Errorf("storage: delete document: %w", err)
	}
	return nil
}

// --- narration documents (legacy docdb talks; lone callers remain) ----------
//
// Slice 5 moved game narration to APPEND-ONLY COMMITS in the
// relational side (narr_revisions — see world.go NarrCommits). The
// docdb narration upserts stay only as the legacy seam for non-game
// narration documents; new game code must prefer the commit chain.
//
//	narr:... → {"lines":[{"text":...,"quest":{...}},...]}
//
// Keys are caller-owned.

// PutNarrDoc upserts one narration document by explicit key.
func (d *Document) PutNarrDoc(ctx context.Context, key string, v any) error {
	if err := d.avail(); err != nil {
		return err
	}
	raw, err := marshalDoc(v)
	if err != nil {
		return err
	}
	return upsertDoc(ctx, d.pool, key, raw)
}

// NarrDocByKey fetches one narration document; ErrNotFound when absent.
func (d *Document) NarrDocByKey(ctx context.Context, key string, v any) error {
	if err := d.avail(); err != nil {
		return err
	}
	return fetchDoc(ctx, d.pool, key, v)
}

func fetchDoc(ctx context.Context, qx docQuerier, key string, v any) error {
	var raw string
	err := qx.QueryRow(ctx, `SELECT doc::text FROM documents WHERE key = $1`, key).Scan(&raw)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return fmt.Errorf("storage: fetch document: %w", err)
	}
	return decodeDoc(raw, v)
}

// docQuerier is the read half of docWriter's pool/tx pair.
type docQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// avail guards every public operation against a nil backend.
func (d *Document) avail() error {
	if d == nil || d.pool == nil {
		return ErrNotAvailable
	}
	return nil
}

// CreateAccount persists the account and its credential index in one
// transaction using insert-if-absent writes. ErrConflict when the name
// is taken or any credential is already indexed (including owned by
// another account).
func (d *Document) CreateAccount(ctx context.Context, a Account) error {
	if err := d.avail(); err != nil {
		return err
	}
	if a.CreatedAt.IsZero() {
		a.CreatedAt = time.Now().UTC()
	}
	if a.Credentials == nil {
		a.Credentials = []Credential{}
	}

	adoc, err := marshalDoc(a)
	if err != nil {
		return err
	}

	tx, err := d.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("storage: create account: %w", err)
	}
	defer tx.Rollback(ctx)

	if err := lockAccountNamespace(ctx, tx); err != nil {
		return fmt.Errorf("storage: create account: %w", err)
	}

	created, err := insertDocOnce(ctx, tx, accountKey(a.Name), adoc, a.CreatedAt)
	if err != nil {
		return fmt.Errorf("storage: create account: %w", err)
	}
	if !created {
		return ErrConflict
	}

	// deterministic credential insert order (keys are unique).
	type credEntry struct {
		key string
		doc string
	}
	entries := make([]credEntry, 0, len(a.Credentials))
	for _, c := range a.Credentials {
		entries = append(entries, credEntry{
			key: credentialKey(c.Type, c.ID),
			doc: marshalRef(a.Name),
		})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].key < entries[j].key })
	for _, e := range entries {
		inserted, err := insertDocOnce(ctx, tx, e.key, e.doc, time.Now().UTC())
		if err != nil {
			return fmt.Errorf("storage: create account: %w", err)
		}
		if !inserted {
			return ErrConflict
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("storage: create account: %w", err)
	}
	return nil
}

// marshalRef is the credential-index payload: which account owns it.
func marshalRef(name string) string {
	b, _ := json.Marshal(struct {
		Account string `json:"account"`
	}{Account: name})
	return string(b)
}

func existsDoc(ctx context.Context, qx docQuerier, key string) (bool, error) {
	var ok bool
	err := qx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM documents WHERE key = $1)`, key).Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("storage: exists document: %w", err)
	}
	return ok, nil
}

func (d *Document) AccountByName(ctx context.Context, name string) (Account, error) {
	if err := d.avail(); err != nil {
		return Account{}, err
	}
	var a Account
	if err := fetchDoc(ctx, d.pool, accountKey(name), &a); err != nil {
		return Account{}, err
	}
	return a, nil
}

func (d *Document) AccountByCredential(ctx context.Context, credType, id string) (Account, error) {
	if err := d.avail(); err != nil {
		return Account{}, err
	}
	var idx struct {
		Account string `json:"account"`
	}
	if err := fetchDoc(ctx, d.pool, credentialKey(credType, id), &idx); err != nil {
		return Account{}, err
	}
	var a Account
	if err := fetchDoc(ctx, d.pool, accountKey(idx.Account), &a); err != nil {
		if errors.Is(err, ErrNotFound) {
			// dangling index — treat as unregistered
			return Account{}, ErrNotFound
		}
		return Account{}, err
	}
	return a, nil
}

func (d *Document) NameFree(ctx context.Context, name string) (bool, error) {
	if err := d.avail(); err != nil {
		return false, err
	}
	exists, err := existsDoc(ctx, d.pool, accountKey(name))
	if err != nil {
		return false, err
	}
	return !exists, nil
}

// fetchAccountForUpdate locks and reads one account row inside tx.
func fetchAccountForUpdate(ctx context.Context, tx pgx.Tx, key string) (Account, time.Time, error) {
	var raw string
	var createdAt time.Time
	err := tx.QueryRow(ctx,
		`SELECT doc::text, created_at FROM documents WHERE key = $1 FOR UPDATE`, key,
	).Scan(&raw, &createdAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Account{}, time.Time{}, ErrNotFound
		}
		return Account{}, time.Time{}, fmt.Errorf("storage: fetch account: %w", err)
	}
	var a Account
	if err := decodeDocCtx("fetch account", raw, &a); err != nil {
		return Account{}, time.Time{}, err
	}
	return a, createdAt, nil
}

// RenameAccount rekeys the account document and every credential index
// pointing at it, in one transaction. The new name is claimed with an
// insert-if-absent (ErrConflict if taken) and the old row is deleted
// only after the new row/indexes are in place.
func (d *Document) RenameAccount(ctx context.Context, oldName, newName string) error {
	if err := d.avail(); err != nil {
		return err
	}

	tx, err := d.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("storage: rename account: %w", err)
	}
	defer tx.Rollback(ctx)

	if err := lockAccountNamespace(ctx, tx); err != nil {
		return fmt.Errorf("storage: rename account: %w", err)
	}

	oldKey, newKey := accountKey(oldName), accountKey(newName)
	a, createdAt, err := fetchAccountForUpdate(ctx, tx, oldKey)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return ErrNotFound
		}
		return fmt.Errorf("storage: rename account: %w", err)
	}
	a.Name = newName
	adoc, err := marshalDoc(a)
	if err != nil {
		return fmt.Errorf("storage: rename account: %w", err)
	}

	created, err := insertDocOnce(ctx, tx, newKey, adoc, createdAt)
	if err != nil {
		return fmt.Errorf("storage: rename account: %w", err)
	}
	if !created {
		return ErrConflict
	}
	for _, c := range a.Credentials {
		if err := upsertDoc(ctx, tx, credentialKey(c.Type, c.ID), marshalRef(newName)); err != nil {
			return fmt.Errorf("storage: rename account: %w", err)
		}
	}
	if err := deleteDoc(ctx, tx, oldKey); err != nil {
		return fmt.Errorf("storage: rename account: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("storage: rename account: %w", err)
	}
	return nil
}

// updateAccountFields applies one atomic jsonb field update to an
// account document inside the account namespace lock. Missing account
// rows map to ErrNotFound. The SQL must update exactly one row per key.
func (d *Document) updateAccountFields(ctx context.Context, op, sql string, args ...any) error {
	if err := d.avail(); err != nil {
		return err
	}
	tx, err := d.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("storage: %s: %w", op, err)
	}
	defer tx.Rollback(ctx)
	if err := lockAccountNamespace(ctx, tx); err != nil {
		return fmt.Errorf("storage: %s: %w", op, err)
	}
	tag, err := tx.Exec(ctx, sql, args...)
	if err != nil {
		return fmt.Errorf("storage: %s: %w", op, err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("storage: %s: %w", op, err)
	}
	return nil
}

// SetPassword atomically replaces the password hash and acked flag in
// one document update (no read-modify-write race; other fields and
// credentials are preserved).
func (d *Document) SetPassword(ctx context.Context, name, hash string, acked bool) error {
	return d.updateAccountFields(ctx, "set password", `
		UPDATE documents
		SET doc = jsonb_set(
			jsonb_set(doc, '{password_hash}', to_jsonb($2::text), true),
			'{password_acked}', to_jsonb($3::boolean), true),
		    updated_at = now()
		WHERE key = $1 AND jsonb_typeof(doc) = 'object'
	`, accountKey(name), hash, acked)
}

func (d *Document) SetPasswordHash(ctx context.Context, name, hash string) error {
	return d.updateAccountFields(ctx, "set password", `
		UPDATE documents
		SET doc = jsonb_set(doc, '{password_hash}', to_jsonb($2::text), true),
		    updated_at = now()
		WHERE key = $1 AND jsonb_typeof(doc) = 'object'
	`, accountKey(name), hash)
}

// AckPassword marks the account verified — copied the generated
// password or set their own.
func (d *Document) AckPassword(ctx context.Context, name string) error {
	return d.updateAccountFields(ctx, "ack password", `
		UPDATE documents
		SET doc = jsonb_set(doc, '{password_acked}', 'true'::jsonb, true),
		    updated_at = now()
		WHERE key = $1 AND jsonb_typeof(doc) = 'object'
	`, accountKey(name))
}

func hasCredential(creds []Credential, credType, id string) bool {
	for _, c := range creds {
		if c.Type == credType && c.ID == id {
			return true
		}
	}
	return false
}

func withoutCredential(creds []Credential, credType, id string) []Credential {
	kept := make([]Credential, 0, len(creds))
	for _, c := range creds {
		if c.Type == credType && c.ID == id {
			continue
		}
		kept = append(kept, c)
	}
	return kept
}

// credentialOwnerForUpdate reads the owner of a credential index row
// inside tx (lock held; nil owner/false when unregistered).
func credentialOwnerForUpdate(ctx context.Context, tx pgx.Tx, key string) (string, bool, error) {
	var raw string
	err := tx.QueryRow(ctx,
		`SELECT doc::text FROM documents WHERE key = $1 FOR UPDATE`, key,
	).Scan(&raw)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("storage: read credential index: %w", err)
	}
	var idx struct {
		Account string `json:"account"`
	}
	if err := decodeDocCtx("read credential index", raw, &idx); err != nil {
		return "", false, err
	}
	if idx.Account == "" {
		return "", false, fmt.Errorf("storage: credential index missing account")
	}
	return idx.Account, true, nil
}

// AttachCredential atomically binds one credential to an account. A
// credential owned by a different account is stripped from the old
// account document and re-pointed in the same transaction, preserving
// the single-owner invariant.
func (d *Document) AttachCredential(ctx context.Context, name string, c Credential) error {
	if err := d.avail(); err != nil {
		return err
	}

	tx, err := d.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("storage: attach credential: %w", err)
	}
	defer tx.Rollback(ctx)

	if err := lockAccountNamespace(ctx, tx); err != nil {
		return fmt.Errorf("storage: attach credential: %w", err)
	}

	targetKey := accountKey(name)
	a, _, err := fetchAccountForUpdate(ctx, tx, targetKey)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return ErrNotFound
		}
		return fmt.Errorf("storage: attach credential: %w", err)
	}

	credKey := credentialKey(c.Type, c.ID)
	owner, found, err := credentialOwnerForUpdate(ctx, tx, credKey)
	if err != nil {
		return fmt.Errorf("storage: attach credential: %w", err)
	}
	if found && owner == name {
		if hasCredential(a.Credentials, c.Type, c.ID) {
			// already bound here; index and account doc are in place
			return nil
		}
		// repair a doc missing the listed credential
		a.Credentials = append(a.Credentials, c)
		adoc, err := marshalDoc(a)
		if err != nil {
			return fmt.Errorf("storage: attach credential: %w", err)
		}
		ok, err := updateExistingDoc(ctx, tx, targetKey, adoc)
		if err != nil {
			return fmt.Errorf("storage: attach credential: %w", err)
		}
		if !ok {
			return ErrNotFound
		}
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("storage: attach credential: %w", err)
		}
		return nil
	}

	if found && owner != name {
		// key belongs to another account: strip it there atomically.
		oldKey := accountKey(owner)
		old, _, err := fetchAccountForUpdate(ctx, tx, oldKey)
		switch {
		case errors.Is(err, ErrNotFound):
			// dangling index — re-point below
		case err != nil:
			return fmt.Errorf("storage: attach credential: %w", err)
		default:
			old.Credentials = withoutCredential(old.Credentials, c.Type, c.ID)
			odoc, err := marshalDoc(old)
			if err != nil {
				return fmt.Errorf("storage: attach credential: %w", err)
			}
			if _, err := updateExistingDoc(ctx, tx, oldKey, odoc); err != nil {
				return fmt.Errorf("storage: attach credential: %w", err)
			}
		}
	}

	if !hasCredential(a.Credentials, c.Type, c.ID) {
		if a.Credentials == nil {
			a.Credentials = []Credential{}
		}
		a.Credentials = append(a.Credentials, c)
	}
	adoc, err := marshalDoc(a)
	if err != nil {
		return fmt.Errorf("storage: attach credential: %w", err)
	}
	ok, err := updateExistingDoc(ctx, tx, targetKey, adoc)
	if err != nil {
		return fmt.Errorf("storage: attach credential: %w", err)
	}
	if !ok {
		return ErrNotFound
	}
	if err := upsertDoc(ctx, tx, credKey, marshalRef(name)); err != nil {
		return fmt.Errorf("storage: attach credential: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("storage: attach credential: %w", err)
	}
	return nil
}

// ListUnverifiedBefore returns accounts that (a) are unverified
// (missing/null acked counts as unverified) and (b) were created
// before t — the reaper's candidate set. The table envelope created_at
// is populated consistently on insert and compared as TIMESTAMPTZ;
// results are oldest-first and bounded by limit.
func (d *Document) ListUnverifiedBefore(ctx context.Context, t time.Time, limit int) ([]Account, error) {
	if err := d.avail(); err != nil {
		return nil, err
	}
	limit = clampListLimit(limit)
	out := []Account{}
	if limit == 0 {
		return out, nil
	}
	rows, err := d.pool.Query(ctx, `
		SELECT doc::text FROM documents
		WHERE key LIKE 'account:%'
		  AND COALESCE(doc->>'password_acked', 'false') = 'false'
		  AND created_at < $1
		ORDER BY created_at, key
		LIMIT $2`,
		t, limit)
	if err != nil {
		return nil, fmt.Errorf("storage: list unverified: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, fmt.Errorf("storage: list unverified: %w", err)
		}
		var a Account
		if err := decodeDocCtx("list unverified", raw, &a); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: list unverified: %w", err)
	}
	return out, nil
}

func (d *Document) Close() {
	if d != nil && d.pool != nil {
		d.pool.Close()
	}
}
