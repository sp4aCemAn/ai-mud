package storage

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// --- unit tests (no database required) --------------------------------------

func TestRetryNonPositiveAttempts(t *testing.T) {
	for _, attempts := range []int{0, -1, -100} {
		called := false
		err := retry(context.Background(), "postgres", attempts, time.Millisecond, func() error {
			called = true
			return nil
		})
		if err == nil {
			t.Fatalf("attempts=%d: expected configuration error", attempts)
		}
		if called {
			t.Fatalf("attempts=%d: fn must not run", attempts)
		}
		if !strings.Contains(err.Error(), "no connection attempts") {
			t.Fatalf("attempts=%d: error should explain bad attempts, got %v", attempts, err)
		}
	}
}

func TestRetryCancelledContextWrapped(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	called := false
	err := retry(ctx, "docdb", 3, time.Hour, func() error {
		called = true
		return errors.New("dial failed")
	})
	if err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled retry should wrap context.Canceled, got %v", err)
	}
	if called {
		t.Fatal("already-cancelled context should fail before calling fn")
	}
}

func TestConnectZeroAttemptsReturnsErrorNotPanic(t *testing.T) {
	cfg := Config{
		PostgresDSN: "postgres://invalid:invalid@127.0.0.1:1/none?sslmode=disable",
		DocumentDSN: "postgres://invalid:invalid@127.0.0.1:1/none?sslmode=disable",
		MaxRetries:  0,
		RetryWait:   time.Millisecond,
	}
	if _, err := connectPostgres(context.Background(), cfg.PostgresDSN, cfg); err == nil {
		t.Fatal("connectPostgres with MaxRetries=0 should fail")
	}
	if _, err := connectDocument(context.Background(), cfg.DocumentDSN, cfg); err == nil {
		t.Fatal("connectDocument with MaxRetries=0 should fail")
	}
	if _, err := Connect(context.Background(), cfg); err == nil {
		t.Fatal("Connect with MaxRetries=0 should fail")
	}
}

func TestClampListLimit(t *testing.T) {
	cases := map[int]int{
		-5: 0, -1: 0, 0: 0, 1: 1, 42: 42,
		maxListLimit: maxListLimit, maxListLimit + 1: maxListLimit, 1 << 20: maxListLimit,
	}
	for in, want := range cases {
		if got := clampListLimit(in); got != want {
			t.Fatalf("clampListLimit(%d) = %d, want %d", in, got, want)
		}
	}
}

func TestNilBackendGuards(t *testing.T) {
	ctx := context.Background()
	var d *Document
	if _, err := d.AccountByName(ctx, "x"); !errors.Is(err, ErrNotAvailable) {
		t.Fatalf("nil Document AccountByName: %v", err)
	}
	if err := d.SetPassword(ctx, "x", "h", true); !errors.Is(err, ErrNotAvailable) {
		t.Fatalf("nil Document SetPassword: %v", err)
	}
	if _, err := d.ListUnverifiedBefore(ctx, time.Now(), 10); !errors.Is(err, ErrNotAvailable) {
		t.Fatalf("nil Document ListUnverifiedBefore: %v", err)
	}
	var r *Relational
	if err := r.CreateWorld(ctx, nil); !errors.Is(err, ErrNotAvailable) {
		t.Fatalf("nil Relational CreateWorld: %v", err)
	}
	if err := r.UpsertObject(ctx, nil); !errors.Is(err, ErrNotAvailable) {
		t.Fatalf("nil Relational UpsertObject: %v", err)
	}
	if _, err := r.RecentGenerations(ctx, 0); !errors.Is(err, ErrNotAvailable) {
		t.Fatalf("nil Relational RecentGenerations: %v", err)
	}
	var n *NarrCommits
	if err := n.PutNarrDoc(ctx, "k", map[string]int{"n": 1}); !errors.Is(err, ErrNotAvailable) {
		t.Fatalf("nil NarrCommits PutNarrDoc: %v", err)
	}
}

// concurrentCall runs n invocations simultaneously behind a start
// barrier and returns their errors (timeout-protected against deadlock).
func concurrentCall(t *testing.T, n int, fn func(i int) error) []error {
	t.Helper()
	errs := make([]error, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			errs[i] = fn(i)
		}(i)
	}
	close(start)
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("concurrent calls timed out (possible deadlock/lock wait)")
	}
	return errs
}

// Integration tests against the real containers. Every test runs in its own
// isolated schema (created and dropped by testutil_test.go); default unit runs
// skip unless STORAGE_INTEGRATION=1 is set:
//
//	STORAGE_INTEGRATION=1 go test ./internal/storage -count=1
func TestIntegrationRelational(t *testing.T) {
	integrationEnabled(t)
	r := isolatedRelational(t)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	g, err := r.SaveGeneration(ctx, Generation{
		Kind: "test", Model: "stub-model", Prompt: "describe a tavern", Output: "a dimly lit room",
	})
	if err != nil {
		t.Fatalf("SaveGeneration: %v", err)
	}
	if g.ID == 0 || g.CreatedAt.IsZero() {
		t.Fatalf("returned generation missing id/created_at: %+v", g)
	}

	rec, err := r.RecentGenerations(ctx, 5)
	if err != nil || len(rec) == 0 {
		t.Fatalf("RecentGenerations: %v", err)
	}
	if rec[0].ID != g.ID {
		t.Fatalf("newest-first ordering broken: first id %d, saved %d", rec[0].ID, g.ID)
	}
	for _, limit := range []int{0, -3} {
		out, err := r.RecentGenerations(ctx, limit)
		if err != nil || len(out) != 0 {
			t.Fatalf("RecentGenerations(%d): len=%d err=%v (want empty/nil)", limit, len(out), err)
		}
	}
	if huge, err := r.RecentGenerations(ctx, 1<<20); err != nil || len(huge) > maxListLimit {
		t.Fatalf("RecentGenerations(huge): len=%d err=%v", len(huge), err)
	}
}

func TestIntegrationDocument(t *testing.T) {
	integrationEnabled(t)
	d := isolatedDocument(t)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// --- create + lookups ---
	a := Account{
		Name:          "grim-thistle-91",
		PasswordAcked: false,
		Credentials:   []Credential{{Type: "ssh", ID: "SHA256:testkey123", Added: time.Now().UTC()}},
	}
	if err := d.CreateAccount(ctx, a); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}

	got, err := d.AccountByName(ctx, a.Name)
	if err != nil || got.Name != a.Name {
		t.Fatalf("AccountByName: %+v err=%v", got, err)
	}
	if got.CreatedAt.IsZero() || got.Credentials[0].ID != "SHA256:testkey123" {
		t.Fatalf("stored account malformed: %+v", got)
	}

	cred, err := d.AccountByCredential(ctx, "ssh", "SHA256:testkey123")
	if err != nil || cred.Name != a.Name {
		t.Fatalf("AccountByCredential: %+v err=%v", cred, err)
	}

	if _, err := d.AccountByCredential(ctx, "ssh", "SHA256:missing"); err != ErrNotFound {
		t.Fatalf("missing credential should be ErrNotFound, got %v", err)
	}
	if free, err := d.NameFree(ctx, "grim-thistle-91"); err != nil || free {
		t.Fatalf("NameFree on taken name: free=%v err=%v", free, err)
	}

	// --- conflicts ---
	if err := d.CreateAccount(ctx, a); err != ErrConflict {
		t.Fatalf("duplicate name should be ErrConflict, got %v", err)
	}
	dup := a
	dup.Name = "grim-thistle-92"
	if err := d.CreateAccount(ctx, dup); err != ErrConflict {
		t.Fatalf("re-used credential should be ErrConflict, got %v", err)
	}

	// --- password lifecycle (verified == PasswordAcked) ---
	if err := d.AckPassword(ctx, a.Name); err != nil {
		t.Fatalf("AckPassword: %v", err)
	}
	if got, _ := d.AccountByName(ctx, a.Name); !got.PasswordAcked {
		t.Fatal("AckPassword did not persist")
	}
	if err := d.SetPasswordHash(ctx, a.Name, "$argon2id$test-hash"); err != nil {
		t.Fatalf("SetPasswordHash: %v", err)
	}
	if got, _ := d.AccountByName(ctx, a.Name); got.PasswordHash != "$argon2id$test-hash" {
		t.Fatalf("hash not persisted: %q", got.PasswordHash)
	}

	// --- attach a second credential ---
	if err := d.AttachCredential(ctx, a.Name, Credential{Type: "ssh", ID: "SHA256:laptop2", Added: time.Now().UTC()}); err != nil {
		t.Fatalf("AttachCredential: %v", err)
	}
	cred, err = d.AccountByCredential(ctx, "ssh", "SHA256:laptop2")
	if err != nil || cred.Name != a.Name {
		t.Fatalf("attached credential lookup: %+v err=%v", cred, err)
	}
	// re-attaching to the same owner is idempotent (no-op success)
	if err := d.AttachCredential(ctx, a.Name, Credential{Type: "ssh", ID: "SHA256:laptop2"}); err != nil {
		t.Fatalf("same-owner re-attach should be a no-op, got %v", err)
	}

	// --- rename rekeys account + all indexes ---
	if err := d.RenameAccount(ctx, a.Name, "icy-fir-374"); err != nil {
		t.Fatalf("RenameAccount: %v", err)
	}
	if _, err := d.AccountByName(ctx, a.Name); err != ErrNotFound {
		t.Fatalf("old name should be gone, got %v", err)
	}
	renamed, err := d.AccountByName(ctx, "icy-fir-374")
	if err != nil || len(renamed.Credentials) != 2 {
		t.Fatalf("renamed account: %+v err=%v", renamed, err)
	}
	for _, c := range renamed.Credentials {
		cred, err := d.AccountByCredential(ctx, c.Type, c.ID)
		if err != nil || cred.Name != "icy-fir-374" {
			t.Fatalf("index not rekeyed: %s err=%v", c.ID, err)
		}
	}
	if err := d.RenameAccount(ctx, "icy-fir-374", "grim-thistle-91"); err != nil {
		// free again after the first rename, must succeed
		t.Fatalf("rename to reclaimed name: %v", err)
	}

	// --- key steal: a successful password login proves the player owns
	// the NAME, so the fingerprint binding MOVES: the old account loses
	// the credential, the index re-points (single-owner invariant held).
	other := a
	other.Name = "reap-target-01"
	other.Credentials = []Credential{}
	if err := d.CreateAccount(ctx, other); err != nil {
		t.Fatalf("create steal target: %v", err)
	}
	if err := d.AttachCredential(ctx, other.Name, Credential{Type: "ssh", ID: "SHA256:laptop2", Added: time.Now().UTC()}); err != nil {
		t.Fatalf("steal attach: %v", err)
	}
	if owner, err := d.AccountByCredential(ctx, "ssh", "SHA256:laptop2"); err != nil || owner.Name != other.Name {
		t.Fatalf("steal index re-point: %+v err=%v", owner, err)
	}
	stripped, err := d.AccountByName(ctx, "grim-thistle-91")
	if err != nil {
		t.Fatalf("fetch stripped account: %v", err)
	}
	for _, c := range stripped.Credentials {
		if c.ID == "SHA256:laptop2" {
			t.Fatalf("old account still holds the stolen credential: %+v", stripped.Credentials)
		}
	}
	got, err = d.AccountByName(ctx, "reap-target-01")
	if err != nil || len(got.Credentials) != 1 {
		t.Fatalf("steal target credentials: %+v err=%v", got, err)
	}
}

func TestIntegrationUnverifiedReaperList(t *testing.T) {
	integrationEnabled(t)
	d := isolatedDocument(t)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	old := time.Now().UTC().Add(-48 * time.Hour)
	a := Account{Name: "reap-target-01", CreatedAt: old}
	if err := d.CreateAccount(ctx, a); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}

	got, err := d.ListUnverifiedBefore(ctx, time.Now().UTC(), 100)
	if err != nil {
		t.Fatalf("ListUnverifiedBefore: %v", err)
	}
	found := false
	for _, acc := range got {
		if acc.Name == "reap-target-01" {
			found = true
		}
	}
	if !found {
		t.Fatalf("old unverified account not listed: %+v", got)
	}
}

func TestIntegrationBothBackendsAreSeparateContainers(t *testing.T) {
	integrationEnabled(t)
	s := isolatedStore(t)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := s.Relational.Ping(ctx); err != nil {
		t.Fatalf("relational ping: %v", err)
	}
	if err := s.Document.Ping(ctx); err != nil {
		t.Fatalf("document ping: %v", err)
	}
}

// TestIntegrationDocumentConcurrentAtomicity exercises the atomic
// create/rename/attach/password paths under real concurrency.
//
//	STORAGE_INTEGRATION=1 go test ./internal/storage -run TestIntegrationDocumentConcurrentAtomicity -count=1
func TestIntegrationDocumentConcurrentAtomicity(t *testing.T) {
	integrationEnabled(t)
	d := isolatedDocument(t)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	// --- concurrent create: one winner, no overwrite ---
	createName := "wp09-create-" + suffix
	createCred := "SHA256:wp09-create-" + suffix
	errs := concurrentCall(t, 8, func(i int) error {
		return d.CreateAccount(ctx, Account{
			Name:        createName,
			Credentials: []Credential{{Type: "ssh", ID: createCred, Added: time.Now().UTC()}},
		})
	})
	wins := 0
	for _, err := range errs {
		switch {
		case err == nil:
			wins++
		case errors.Is(err, ErrConflict):
		default:
			t.Fatalf("concurrent create returned unexpected error: %v", err)
		}
	}
	if wins != 1 {
		t.Fatalf("concurrent create: got %d winners, want 1 (errs=%v)", wins, errs)
	}
	if got, err := d.AccountByCredential(ctx, "ssh", createCred); err != nil || got.Name != createName {
		t.Fatalf("created account/credential lookup: %+v err=%v", got, err)
	}

	// --- concurrent rename to the same target: one winner, no lost account ---
	nameA := "wp09-ren-a-" + suffix
	nameB := "wp09-ren-b-" + suffix
	nameT := "wp09-ren-t-" + suffix
	for _, n := range []string{nameA, nameB} {
		if err := d.CreateAccount(ctx, Account{Name: n, Credentials: []Credential{}}); err != nil {
			t.Fatalf("create rename fixture %s: %v", n, err)
		}
	}
	renErrs := concurrentCall(t, 2, func(i int) error {
		if i == 0 {
			return d.RenameAccount(ctx, nameA, nameT)
		}
		return d.RenameAccount(ctx, nameB, nameT)
	})
	renWins := 0
	for _, err := range renErrs {
		switch {
		case err == nil:
			renWins++
		case errors.Is(err, ErrConflict):
		default:
			t.Fatalf("concurrent rename unexpected error: %v", err)
		}
	}
	if renWins != 1 {
		t.Fatalf("concurrent rename: got %d winners, want 1 (errs=%v)", renWins, renErrs)
	}
	if _, err := d.AccountByName(ctx, nameT); err != nil {
		t.Fatalf("rename target missing: %v", err)
	}
	_, errA := d.AccountByName(ctx, nameA)
	_, errB := d.AccountByName(ctx, nameB)
	if errors.Is(errA, ErrNotFound) == errors.Is(errB, ErrNotFound) {
		t.Fatalf("rename should move exactly one source: errA=%v errB=%v", errA, errB)
	}

	// --- concurrent attach (steals): single credential owner invariant ---
	sharedCred := "SHA256:wp09-shared-" + suffix
	targets := make([]string, 4)
	for i := range targets {
		targets[i] = fmt.Sprintf("wp09-attach-%d-%s", i, suffix)
		if err := d.CreateAccount(ctx, Account{Name: targets[i], Credentials: []Credential{}}); err != nil {
			t.Fatalf("create attach fixture: %v", err)
		}
	}
	attErrs := concurrentCall(t, len(targets), func(i int) error {
		return d.AttachCredential(ctx, targets[i], Credential{Type: "ssh", ID: sharedCred, Added: time.Now().UTC()})
	})
	for _, err := range attErrs {
		if err != nil {
			t.Fatalf("concurrent attach failed: %v", err)
		}
	}
	owner, err := d.AccountByCredential(ctx, "ssh", sharedCred)
	if err != nil {
		t.Fatalf("credential owner lookup after steals: %v", err)
	}
	holders := 0
	for _, n := range targets {
		acc, err := d.AccountByName(ctx, n)
		if err != nil {
			t.Fatalf("fetch attach target: %v", err)
		}
		for _, c := range acc.Credentials {
			if c.Type == "ssh" && c.ID == sharedCred {
				holders++
				if n != owner.Name {
					t.Fatalf("credential listed by non-owner %s (owner=%s)", n, owner.Name)
				}
			}
		}
	}
	if holders != 1 {
		t.Fatalf("single-owner invariant broken: credential listed %d times", holders)
	}

	// --- password: SetPassword writes hash+acked atomically; concurrent
	// SetPassword/Ack/SetPasswordHash never loses either field ---
	passName := "wp09-pass-" + suffix
	if err := d.CreateAccount(ctx, Account{
		Name:        passName,
		Credentials: []Credential{{Type: "ssh", ID: "SHA256:wp09-pass-" + suffix, Added: time.Now().UTC()}},
		Body:        map[string]any{"class": "ranger"},
	}); err != nil {
		t.Fatalf("create password fixture: %v", err)
	}
	if err := d.SetPassword(ctx, "wp09-missing-"+suffix, "hash", true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("SetPassword missing account should ErrNotFound, got %v", err)
	}
	if err := d.SetPassword(ctx, passName, "hash-1", true); err != nil {
		t.Fatalf("SetPassword: %v", err)
	}
	got, err := d.AccountByName(ctx, passName)
	if err != nil || got.PasswordHash != "hash-1" || !got.PasswordAcked {
		t.Fatalf("SetPassword did not write both fields atomically: %+v err=%v", got, err)
	}
	if got.Body["class"] != "ranger" || len(got.Credentials) != 1 {
		t.Fatalf("SetPassword clobbered unrelated account fields: %+v", got)
	}
	if err := d.SetPassword(ctx, passName, "hash-2", false); err != nil {
		t.Fatalf("SetPassword unacked: %v", err)
	}
	got, err = d.AccountByName(ctx, passName)
	if err != nil || got.PasswordHash != "hash-2" || got.PasswordAcked {
		t.Fatalf("SetPassword(false) did not update both fields: %+v err=%v", got, err)
	}
	if got.Body["class"] != "ranger" || len(got.Credentials) != 1 {
		t.Fatalf("SetPassword(false) clobbered unrelated account fields: %+v", got)
	}

	// Concurrent AckPassword + SetPasswordHash: neither update is lost.
	ackName := "wp09-ack-" + suffix
	if err := d.CreateAccount(ctx, Account{Name: ackName, Credentials: []Credential{}}); err != nil {
		t.Fatalf("create ack fixture: %v", err)
	}
	pwErrs := concurrentCall(t, 2, func(i int) error {
		if i == 0 {
			return d.AckPassword(ctx, ackName)
		}
		return d.SetPasswordHash(ctx, ackName, "hash-concurrent")
	})
	for _, err := range pwErrs {
		if err != nil {
			t.Fatalf("concurrent password/ack failed: %v", err)
		}
	}
	got, err = d.AccountByName(ctx, ackName)
	if err != nil || !got.PasswordAcked || got.PasswordHash != "hash-concurrent" {
		t.Fatalf("lost password/ack update: %+v err=%v", got, err)
	}

	// Concurrent SetPassword calls: one complete hash wins, acked stays true.
	setErrs := concurrentCall(t, 4, func(i int) error {
		return d.SetPassword(ctx, ackName, fmt.Sprintf("hash-race-%d", i), true)
	})
	for _, err := range setErrs {
		if err != nil {
			t.Fatalf("concurrent SetPassword failed: %v", err)
		}
	}
	got, err = d.AccountByName(ctx, ackName)
	if err != nil || !got.PasswordAcked || !strings.HasPrefix(got.PasswordHash, "hash-race-") {
		t.Fatalf("concurrent SetPassword produced bad state: %+v err=%v", got, err)
	}
	for _, err := range []error{
		d.SetPasswordHash(ctx, "wp09-missing-"+suffix, "h"),
		d.AckPassword(ctx, "wp09-missing-"+suffix),
		d.AttachCredential(ctx, "wp09-missing-"+suffix, Credential{Type: "ssh", ID: "SHA256:none"}),
		d.RenameAccount(ctx, "wp09-missing-"+suffix, "wp09-missing-2-"+suffix),
	} {
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("missing-account mutation should ErrNotFound, got %v", err)
		}
	}
}

// TestIntegrationDocumentConstraintAndRenameConflict covers credential-index
// uniqueness under concurrent distinct-name creates, duplicate-credential
// rejection without partial writes, and rename-onto-taken-name rollback.
func TestIntegrationDocumentConstraintAndRenameConflict(t *testing.T) {
	integrationEnabled(t)
	d := isolatedDocument(t)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	if err := d.migrate(ctx); err != nil {
		t.Fatalf("idempotent document migrate: %v", err)
	}
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())

	// Same credential on distinct account names: exactly one winner, no
	// dangling credential index or partially created accounts.
	sharedCred := "SHA256:wp09-shared-create-" + suffix
	names := make([]string, 6)
	for i := range names {
		names[i] = fmt.Sprintf("wp09-credrace-%d-%s", i, suffix)
	}
	createErrs := concurrentCall(t, len(names), func(i int) error {
		return d.CreateAccount(ctx, Account{
			Name:        names[i],
			Credentials: []Credential{{Type: "ssh", ID: sharedCred, Added: time.Now().UTC()}},
		})
	})
	winner := ""
	wins := 0
	for i, err := range createErrs {
		switch {
		case err == nil:
			wins++
			winner = names[i]
		case errors.Is(err, ErrConflict):
		default:
			t.Fatalf("concurrent credential create %d unexpected error: %v", i, err)
		}
	}
	if wins != 1 || winner == "" {
		t.Fatalf("concurrent credential create: wins=%d errs=%v", wins, createErrs)
	}
	owner, err := d.AccountByCredential(ctx, "ssh", sharedCred)
	if err != nil || owner.Name != winner {
		t.Fatalf("credential owner after race: %+v err=%v (winner=%s)", owner, err, winner)
	}
	for _, name := range names {
		acc, err := d.AccountByName(ctx, name)
		if name == winner {
			if err != nil || len(acc.Credentials) != 1 || acc.Credentials[0].ID != sharedCred {
				t.Fatalf("winner account malformed: %+v err=%v", acc, err)
			}
			continue
		}
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("losing account %s should not exist, got %+v err=%v", name, acc, err)
		}
	}

	// Duplicate credential on an existing different account is rejected and
	// leaves the owner/account rows untouched.
	cred2 := "SHA256:wp09-dup-" + suffix
	nameA := "wp09-owner-a-" + suffix
	nameB := "wp09-owner-b-" + suffix
	if err := d.CreateAccount(ctx, Account{
		Name:        nameA,
		Credentials: []Credential{{Type: "ssh", ID: cred2, Added: time.Now().UTC()}},
		Body:        map[string]any{"class": "mage"},
	}); err != nil {
		t.Fatalf("create owner a: %v", err)
	}
	if err := d.CreateAccount(ctx, Account{Name: nameB, Credentials: []Credential{}}); err != nil {
		t.Fatalf("create owner b: %v", err)
	}
	if err := d.CreateAccount(ctx, Account{
		Name:        "wp09-dup-target-" + suffix,
		Credentials: []Credential{{Type: "ssh", ID: cred2, Added: time.Now().UTC()}},
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate credential create should ErrConflict, got %v", err)
	}
	if owner, err := d.AccountByCredential(ctx, "ssh", cred2); err != nil || owner.Name != nameA {
		t.Fatalf("duplicate credential create changed owner: %+v err=%v", owner, err)
	}
	if _, err := d.AccountByName(ctx, "wp09-dup-target-"+suffix); !errors.Is(err, ErrNotFound) {
		t.Fatalf("failed duplicate create left account behind: %v", err)
	}

	// Rename onto an existing name is rejected atomically; both accounts and
	// indexes remain intact.
	if err := d.RenameAccount(ctx, nameB, nameA); !errors.Is(err, ErrConflict) {
		t.Fatalf("rename onto existing account should ErrConflict, got %v", err)
	}
	if gotA, err := d.AccountByName(ctx, nameA); err != nil || gotA.Body["class"] != "mage" {
		t.Fatalf("conflicting rename mutated target: %+v err=%v", gotA, err)
	}
	if _, err := d.AccountByName(ctx, nameB); err != nil {
		t.Fatalf("conflicting rename lost source: %v", err)
	}
	renamedTo := "wp09-renamed-a-" + suffix
	if err := d.RenameAccount(ctx, nameA, renamedTo); err != nil {
		t.Fatalf("rename owner a: %v", err)
	}
	if owner, err := d.AccountByCredential(ctx, "ssh", cred2); err != nil || owner.Name != renamedTo {
		t.Fatalf("rename did not rekey credential index: %+v err=%v", owner, err)
	}
	if got, err := d.AccountByName(ctx, renamedTo); err != nil || got.Body["class"] != "mage" {
		t.Fatalf("rename lost account fields: %+v err=%v", got, err)
	}
}

// TestIntegrationDocumentUnverifiedBeforeTypedTime checks typed
// timestamptz comparison, timezone handling, missing-acked handling,
// ordering, and bounded scans.
func TestIntegrationDocumentUnverifiedBeforeTypedTime(t *testing.T) {
	integrationEnabled(t)
	d := isolatedDocument(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	oldName := "wp09-old-" + suffix
	recentName := "wp09-recent-" + suffix
	ackedName := "wp09-acked-" + suffix
	rawName := "wp09-raw-" + suffix

	tz := time.FixedZone("testzone", -7*3600)
	old := time.Now().UTC().Add(-48 * time.Hour).In(tz)
	if err := d.CreateAccount(ctx, Account{Name: oldName, CreatedAt: old}); err != nil {
		t.Fatalf("create old unverified: %v", err)
	}
	if err := d.CreateAccount(ctx, Account{Name: recentName, CreatedAt: time.Now().UTC().Add(-1 * time.Hour)}); err != nil {
		t.Fatalf("create recent unverified: %v", err)
	}
	if err := d.CreateAccount(ctx, Account{Name: ackedName, CreatedAt: old, PasswordAcked: true}); err != nil {
		t.Fatalf("create old acked: %v", err)
	}
	rawDoc := fmt.Sprintf(`{"name":%q,"credentials":[],"created_at":%q}`, rawName, old.Format(time.RFC3339Nano))
	if _, err := d.pool.Exec(ctx, `
		INSERT INTO documents (key, doc, created_at, updated_at)
		VALUES ($1, $2::jsonb, $3, now())`, accountKey(rawName), rawDoc, old); err != nil {
		t.Fatalf("insert raw missing-acked doc: %v", err)
	}

	cutoff := time.Now().UTC().Add(-24 * time.Hour).In(time.FixedZone("cut", 5*3600))
	// limit 2 (oldest first): raw inserted slightly after old? both use old; key tiebreak.
	got, err := d.ListUnverifiedBefore(ctx, cutoff, 100)
	if err != nil {
		t.Fatalf("ListUnverifiedBefore: %v", err)
	}
	seen := map[string]bool{}
	for _, acc := range got {
		seen[acc.Name] = true
		if acc.Name == recentName {
			t.Fatalf("recent account should not be listed: %+v", got)
		}
		if acc.Name == ackedName {
			t.Fatalf("acked account should not be listed: %+v", got)
		}
	}
	if !seen[oldName] {
		t.Fatalf("old unverified account missing: %+v", got)
	}
	if !seen[rawName] {
		t.Fatalf("doc missing password_acked should count as unverified: %+v", got)
	}
	if len(got) < 2 || got[0].CreatedAt.After(got[1].CreatedAt) {
		t.Fatalf("ListUnverifiedBefore not oldest-first: %+v", got)
	}
	if one, err := d.ListUnverifiedBefore(ctx, cutoff, 1); err != nil || len(one) != 1 {
		t.Fatalf("limit=1: len=%d err=%v", len(one), err)
	}
	for _, limit := range []int{0, -5} {
		if none, err := d.ListUnverifiedBefore(ctx, cutoff, limit); err != nil || len(none) != 0 {
			t.Fatalf("limit=%d: len=%d err=%v (want empty/nil)", limit, len(none), err)
		}
	}
}
