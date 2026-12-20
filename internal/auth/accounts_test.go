package auth

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sp4aceman/ai-mud/internal/storage"
)

// Memory-mode accounts (nil DB): the shape every DB-backed test path
// exercises mirrors what these assert.

func TestAutoAccountMintsNamesAndPasswords(t *testing.T) {
	a := NewAccounts(nil)

	acc, password, err := a.AutoAccount("ssh", "SHA256:abc")
	if err != nil {
		t.Fatalf("AutoAccount: %v", err)
	}
	if len(acc.Name) < 3 {
		t.Fatalf("auto name too short: %q", acc.Name)
	}
	if len(password) != passwordLen {
		t.Fatalf("generated password must be %d chars, got %d", passwordLen, len(password))
	}
	for _, r := range password {
		if !strings.ContainsRune(string(passwordSymbols), r) {
			t.Fatalf("password contains non-symbol %q", r)
		}
	}
	if len(acc.Credentials) != 1 || acc.Credentials[0].ID != "SHA256:abc" {
		t.Fatalf("credential must be attached at mint: %+v", acc.Credentials)
	}

	got, err := a.LookupByCredential("ssh", "SHA256:abc")
	if err != nil || got.Name != acc.Name {
		t.Fatalf("credential lookup after mint: %+v err=%v", got, err)
	}
}

func TestGeneratedPasswordsAreCryptoRandomAndVaried(t *testing.T) {
	if len(passwordSymbols) < 25 {
		t.Fatalf("password alphabet too small: %d symbols", len(passwordSymbols))
	}
	seen := map[string]bool{}
	runesSeen := map[rune]bool{}
	for i := 0; i < 64; i++ {
		pw, err := genPasswordErr()
		if err != nil {
			t.Fatalf("genPasswordErr: %v", err)
		}
		if len(pw) != passwordLen {
			t.Fatalf("generated password must be %d chars, got %d", passwordLen, len(pw))
		}
		allSame := true
		for j, r := range pw {
			if !strings.ContainsRune(string(passwordSymbols), r) {
				t.Fatalf("password contains non-symbol %q", r)
			}
			if j > 0 && r != rune(pw[0]) {
				allSame = false
			}
			runesSeen[r] = true
		}
		if allSame {
			t.Fatalf("generated password is all one character: %q", pw)
		}
		if seen[pw] {
			t.Fatalf("duplicate generated password: %q", pw)
		}
		seen[pw] = true
	}
	if len(runesSeen) < len(passwordSymbols)/2 {
		t.Fatalf("generated passwords are not varied enough: saw %d of %d symbols", len(runesSeen), len(passwordSymbols))
	}
	// Auto-generated names also come from crypto/rand and vary.
	names := map[string]bool{}
	for i := 0; i < 32; i++ {
		name, err := genNameErr()
		if err != nil {
			t.Fatalf("genNameErr: %v", err)
		}
		if len(name) < 3 || names[name] {
			// name collisions are possible in a tiny space; allow one retry
			name, err = genNameErr()
			if err != nil {
				t.Fatalf("genNameErr retry: %v", err)
			}
		}
		names[name] = true
	}
	if len(names) < 8 {
		t.Fatalf("generated names are not varied: %v", names)
	}
}

func TestIdentifyAutoCreatesAndRecalls(t *testing.T) {
	a := NewAccounts(nil)

	id, err := a.Identify("SHA256:newkey")
	if err != nil {
		t.Fatalf("Identify: %v", err)
	}
	if !id.AccountFresh {
		t.Fatal("first sighting of a key must mint a fresh account")
	}
	if !id.Verified {
		t.Fatal("key-backed accounts are verified by the handshake itself")
	}
	if id.IsGuest {
		t.Fatal("key-backed account must not be marked guest")
	}
	if id.NewPassword == "" {
		t.Fatal("fresh accounts must carry the one-time password (fallback credential, revealed only via [v])")
	}

	again, err := a.Identify("SHA256:newkey")
	if err != nil {
		t.Fatalf("Identify again: %v", err)
	}
	if again.AccountFresh || again.NewPassword != "" {
		t.Fatalf("second sighting must be a recall, not a mint: %+v", again)
	}
	if again.User.Name != id.User.Name {
		t.Fatalf("same key should resolve the same account: %q vs %q", id.User.Name, again.User.Name)
	}
	if again.IsGuest {
		t.Fatal("recalled keyed account must not be marked guest")
	}
}

func TestGuestIdentitiesAreUniquePerSession(t *testing.T) {
	a := NewAccounts(nil)
	seen := map[string]bool{}
	for i := 0; i < 32; i++ {
		id, err := a.Identify("")
		if err != nil {
			t.Fatalf("Identify guest: %v", err)
		}
		if !id.IsGuest {
			t.Fatal("keyless identity must set IsGuest")
		}
		if id.User.Name != "guest" || id.User.ID != "guest" {
			t.Fatalf("anonymous connections stay guests, got %+v", id.User)
		}
		if !strings.HasPrefix(id.Fingerprint, GuestKeyPrefix) {
			t.Fatalf("guest fingerprint must carry %q prefix: %q", GuestKeyPrefix, id.Fingerprint)
		}
		if id.Fingerprint == "" || seen[id.Fingerprint] {
			t.Fatalf("guest identity must be unique per session, duplicate/empty %q", id.Fingerprint)
		}
		seen[id.Fingerprint] = true
		if id.Verified || id.AccountFresh || id.NewPassword != "" {
			t.Fatalf("guest identity must be ephemeral, got %+v", id)
		}
	}
	// Passing a synthetic guest key to Identify must not mint/attach an account.
	guest, err := NewGuestIdentity()
	if err != nil {
		t.Fatalf("NewGuestIdentity: %v", err)
	}
	next, err := a.Identify(guest.Fingerprint)
	if err != nil || !next.IsGuest || next.Fingerprint == guest.Fingerprint {
		t.Fatalf("Identify(guest key) should yield another guest identity: %+v err=%v", next, err)
	}
	if _, err := a.LookupByCredential("ssh", guest.Fingerprint); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("guest keys must never resolve to accounts, got %v", err)
	}
}

func TestConcurrentGuestIdentitiesAreDistinct(t *testing.T) {
	a := NewAccounts(nil)
	const n = 64
	ids := make(chan Identity, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id, err := a.Identify("")
			if err != nil {
				t.Errorf("Identify guest: %v", err)
				return
			}
			ids <- id
		}()
	}
	wg.Wait()
	close(ids)
	seen := map[string]bool{}
	for id := range ids {
		if !id.IsGuest || !strings.HasPrefix(id.Fingerprint, GuestKeyPrefix) {
			t.Fatalf("bad guest identity: %+v", id)
		}
		if seen[id.Fingerprint] {
			t.Fatalf("two keyless sessions shared guest key %q", id.Fingerprint)
		}
		seen[id.Fingerprint] = true
	}
	if len(seen) != n {
		t.Fatalf("expected %d distinct guest keys, got %d", n, len(seen))
	}
}

func TestLoginPasswordFlow(t *testing.T) {
	a := NewAccounts(nil)

	acc, password, err := a.AutoAccount("ssh", "SHA256:seed")
	if err != nil {
		t.Fatalf("seed account: %v", err)
	}

	if _, err := a.Login(acc.Name, "not-it", "ssh", "SHA256:other"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("wrong password must fail generically, got %v", err)
	}
	if _, err := a.Login("no-such-user", "whatever", "ssh", ""); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("unknown account must fail generically, got %v", err)
	}

	// correct password from another machine: attaches the new key
	other, err := a.Login(acc.Name, password, "ssh", "SHA256:newmachine")
	if err != nil {
		t.Fatalf("login with right password: %v", err)
	}
	if !a.hasCredential(other, "ssh", "SHA256:newmachine") {
		t.Fatal("login from a fresh machine should attach that key")
	}

	// and the attached key now identifies the same account
	got, err := a.LookupByCredential("ssh", "SHA256:newmachine")
	if err != nil || got.Name != acc.Name {
		t.Fatalf("attached key should resolve: %+v err=%v", got, err)
	}
}

func TestLoginFromGuestNeverAttachesGuestKey(t *testing.T) {
	a := NewAccounts(nil)
	acc, password, err := a.AutoAccount("ssh", "SHA256:owner")
	if err != nil {
		t.Fatalf("seed account: %v", err)
	}
	guest, err := NewGuestIdentity()
	if err != nil {
		t.Fatalf("NewGuestIdentity: %v", err)
	}

	got, err := a.Login(acc.Name, password, "ssh", guest.Fingerprint)
	if err != nil {
		t.Fatalf("guest password login: %v", err)
	}
	if a.hasCredential(got, "ssh", guest.Fingerprint) {
		t.Fatalf("guest key must not attach to account: %+v", got.Credentials)
	}
	if _, err := a.LookupByCredential("ssh", guest.Fingerprint); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("guest key must not resolve to account, got %v", err)
	}
	if err := a.AttachCredential(acc.Name, "ssh", guest.Fingerprint); !errors.Is(err, ErrGuestCredential) {
		t.Fatalf("AttachCredential must reject guest keys, got %v", err)
	}
	if _, _, err := a.AutoAccount("ssh", guest.Fingerprint); !errors.Is(err, ErrGuestCredential) {
		t.Fatalf("AutoAccount must reject guest keys, got %v", err)
	}
}

func TestSetPasswordPolicy(t *testing.T) {
	valid := []string{
		"mine-own-!12",
		"correct horse battery",
		"café-café-123",
		"abcdefghijkl1",
	}
	for _, pw := range valid {
		if err := ValidatePassword(pw); err != nil {
			t.Errorf("ValidatePassword(%q) = %v, want ok", pw, err)
		}
	}
	invalid := []string{
		"",
		"            ",
		"\t\n        ",
		"short1!",
		"elevenchars",
		"aaaaaaaaaaaa",
		"!!!!!!!!!!!!",
		"abababababab",
		"aaaaaaaaaaab",
	}
	for _, pw := range invalid {
		if err := ValidatePassword(pw); !errors.Is(err, ErrWeakPassword) {
			t.Errorf("ValidatePassword(%q) = %v, want ErrWeakPassword", pw, err)
		}
	}

	a := NewAccounts(nil)
	acc, genPw, err := a.AutoAccount("ssh", "SHA256:policy")
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	// Generated passwords bypass user-chosen policy and are already strong.
	if err := ValidatePassword(genPw); err != nil {
		// 25 chars from a 28-symbol alphabet will virtually never be all
		// identical; a failure here would indicate a broken generator.
		t.Fatalf("generated password failed policy: %v", err)
	}
	before, _ := a.Account(acc.Name)
	for _, pw := range []string{"", "   ", "short", "aaaaaaaaaaaa", "abababababab"} {
		if err := a.SetPassword(acc.Name, pw); !errors.Is(err, ErrWeakPassword) {
			t.Fatalf("SetPassword(%q) = %v, want ErrWeakPassword", pw, err)
		}
	}
	after, _ := a.Account(acc.Name)
	if after.PasswordHash != before.PasswordHash || after.PasswordAcked != before.PasswordAcked {
		t.Fatalf("rejected SetPassword must not mutate account: before=%+v after=%+v", before, after)
	}
	if err := a.SetPassword(acc.Name, "mine-own-!12"); err != nil {
		t.Fatalf("SetPassword valid: %v", err)
	}
	if verified, _ := a.Verified(acc.Name); !verified {
		t.Fatal("SetPassword must mark the account verified")
	}
	if _, err := a.Login(acc.Name, "mine-own-!12", "ssh", ""); err != nil {
		t.Fatalf("new password must work: %v", err)
	}
}

func TestSetPasswordAndAck(t *testing.T) {
	a := NewAccounts(nil)

	acc, _, err := a.AutoAccount("ssh", "SHA256:abc")
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	if acc.PasswordAcked {
		t.Fatal("fresh accounts are unverified")
	}

	// setting your own counts as the ack + replaces the hash
	if err := a.SetPassword(acc.Name, "mine-own-!12"); err != nil {
		t.Fatalf("SetPassword: %v", err)
	}
	if verified, _ := a.Verified(acc.Name); !verified {
		t.Fatal("SetPassword must mark the account verified")
	}
	if _, err := a.Login(acc.Name, "mine-own-!12", "ssh", ""); err != nil {
		t.Fatalf("old generated password must stop working, new one must work: %v", err)
	}
	if err := a.AckPassword(acc.Name); err != nil {
		t.Fatalf("AckPassword after SetPassword: %v", err)
	}
	if verified, _ := a.Verified(acc.Name); !verified {
		t.Fatal("AckPassword must keep account verified")
	}
}

func TestLoginThrottleBackoffResetAndGenericError(t *testing.T) {
	a := NewAccounts(nil)
	now := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	a.SetLoginThrottle(LoginThrottleConfig{
		Threshold: DefaultLoginFailureThreshold,
		BaseDelay: DefaultLoginBaseDelay,
		MaxDelay:  DefaultLoginMaxDelay,
		Now:       func() time.Time { return now },
	})
	acc, password, err := a.AutoAccount("ssh", "SHA256:throttle")
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	const src = "SHA256:throttle-src"

	wrongPwErr := func() error {
		_, err := a.Login(acc.Name, "wrong-password", "ssh", src)
		return err
	}
	_, missingErr := a.Login("no-such-account", "wrong-password", "ssh", "SHA256:missing-src")
	if !errors.Is(missingErr, ErrInvalidCredentials) {
		t.Fatalf("missing account error = %v", missingErr)
	}

	for i := 1; i < DefaultLoginFailureThreshold; i++ {
		if err := wrongPwErr(); !errors.Is(err, ErrInvalidCredentials) {
			t.Fatalf("failure %d: %v", i, err)
		}
		if a.loginBlocked(acc.Name, "ssh", src) {
			t.Fatalf("failure %d below threshold must not block", i)
		}
	}
	// Threshold failure locks for base delay.
	if err := wrongPwErr(); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("threshold failure: %v", err)
	}
	if !a.loginBlocked(acc.Name, "ssh", src) {
		t.Fatal("threshold failure must lock the account/source")
	}
	if _, err := a.Login(acc.Name, password, "ssh", src); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("correct password during lockout must fail generically, got %v", err)
	}
	// The missing-account error and wrong-password error are identical.
	if missingErr.Error() != ErrInvalidCredentials.Error() {
		t.Fatalf("enumeration leak: missing=%q wrong=%q", missingErr, ErrInvalidCredentials)
	}

	// Lockout expires exactly at the fake-clock boundary.
	now = now.Add(DefaultLoginBaseDelay)
	if a.loginBlocked(acc.Name, "ssh", src) {
		t.Fatal("lockout should expire at the base delay boundary")
	}
	if _, err := a.Login(acc.Name, password, "ssh", src); err != nil {
		t.Fatalf("login after lockout window must succeed: %v", err)
	}
	// Success reset counters: one fresh failure is free again.
	if err := wrongPwErr(); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("failure after reset: %v", err)
	}
	if blocked := a.loginBlocked(acc.Name, "ssh", src); blocked {
		t.Fatal("success must reset failure counters")
	}

	// Increasing delays: after threshold, each extra failure doubles up to max.
	for i := 0; i < DefaultLoginFailureThreshold-1; i++ {
		_ = wrongPwErr()
	}
	// Now at threshold-1 failures? We already had 1 after reset, so this
	// loop reaches threshold. Verify the base lockout then double it.
	if !a.loginBlocked(acc.Name, "ssh", src) {
		t.Fatal("expected account to be locked at threshold")
	}
	// Advance to expiry, fail once more: delay doubles to 60s.
	now = now.Add(DefaultLoginBaseDelay)
	_ = wrongPwErr()
	if a.loginBlocked(acc.Name, "ssh", src) != true {
		t.Fatal("extra failure past threshold should lock again")
	}
	now = now.Add(DefaultLoginBaseDelay)
	if !a.loginBlocked(acc.Name, "ssh", src) {
		t.Fatal("second lockout must be longer than the base delay")
	}
	now = now.Add(DefaultLoginBaseDelay) // total 60s from failure
	if a.loginBlocked(acc.Name, "ssh", src) {
		t.Fatal("second lockout should expire after 60s")
	}
	// Push failures until the max cap applies.
	for i := 0; i < 8; i++ {
		_ = wrongPwErr()
		now = now.Add(DefaultLoginMaxDelay)
	}
	if a.loginBlocked(acc.Name, "ssh", src) {
		t.Fatal("lockout should expire after at most the max delay")
	}
}

func TestLoginThrottlePerAccountAndPerSource(t *testing.T) {
	a := NewAccounts(nil)
	now := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	a.SetLoginThrottle(LoginThrottleConfig{
		Threshold: 3,
		BaseDelay: time.Minute,
		MaxDelay:  time.Hour,
		Now:       func() time.Time { return now },
	})
	acc, password, err := a.AutoAccount("ssh", "SHA256:acct")
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	for i := 0; i < 3; i++ {
		if _, err := a.Login(acc.Name, "wrong-password", "ssh", "SHA256:attacker"); !errors.Is(err, ErrInvalidCredentials) {
			t.Fatalf("wrong login %d: %v", i, err)
		}
	}
	if !a.loginBlocked(acc.Name, "ssh", "SHA256:other-source") {
		t.Fatal("failed attempts on an account must block the account regardless of source")
	}
	if !a.loginBlocked("someone-else", "ssh", "SHA256:attacker") {
		t.Fatal("failed attempts from a source must block that source across accounts")
	}
	if a.loginBlocked("someone-else", "ssh", "SHA256:innocent-source") {
		t.Fatal("unrelated account/source pair must not be blocked")
	}
	// Success on the account from another source resets the account key;
	// after the lockout window expires the legitimate source can clear its key.
	now = now.Add(time.Minute)
	if _, err := a.Login(acc.Name, password, "ssh", "SHA256:other-source"); err != nil {
		t.Fatalf("login after expiry: %v", err)
	}
	if a.loginBlocked("someone-else", "ssh", "SHA256:other-source") {
		t.Fatal("successful login must clear its source/account counters")
	}
}

func TestLoginThrottleBoundedMemoryAndDecay(t *testing.T) {
	a := NewAccounts(nil)
	now := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	a.SetLoginThrottle(LoginThrottleConfig{
		Threshold:  10,
		BaseDelay:  time.Second,
		MaxDelay:   time.Minute,
		Window:     2 * time.Minute,
		MaxEntries: 8,
		Now:        func() time.Time { return now },
	})
	for i := 0; i < 100; i++ {
		a.recordLoginFailure("missing-"+string(rune('a'+i%26))+"-"+time.Duration(i).String(),
			"ssh", "SHA256:src-"+time.Duration(i).String())
	}
	a.throttleMu.Lock()
	n := len(a.attempts)
	a.throttleMu.Unlock()
	if n > 8 {
		t.Fatalf("throttle map grew past bound: %d > 8", n)
	}

	// Expired entries are pruned once the idle window passes.
	a.SetLoginThrottle(LoginThrottleConfig{
		Threshold:  10,
		BaseDelay:  time.Second,
		MaxDelay:   time.Minute,
		Window:     2 * time.Minute,
		MaxEntries: 256,
		Now:        func() time.Time { return now },
	})
	oldKey := loginThrottleKey{scope: throttleAccount, a: "old-name"}
	a.recordLoginFailure("old-name", "ssh", "SHA256:old-src")
	now = now.Add(10 * time.Minute)
	for i := 0; i < 63; i++ {
		a.recordLoginFailure("fresh-"+time.Duration(i).String(), "ssh", "SHA256:fresh-"+time.Duration(i).String())
	}
	a.throttleMu.Lock()
	_, oldPresent := a.attempts[oldKey]
	n = len(a.attempts)
	a.throttleMu.Unlock()
	if oldPresent {
		t.Fatal("expired throttle entry should be pruned")
	}
	if n > 256 {
		t.Fatalf("throttle map grew past bound: %d", n)
	}
}

func TestLoginThrottleEnvConfigAndSetter(t *testing.T) {
	t.Setenv("AIMUD_LOGIN_MAX_FAILURES", "2")
	t.Setenv("AIMUD_LOGIN_LOCKOUT_BASE", "5s")
	t.Setenv("AIMUD_LOGIN_LOCKOUT_MAX", "20s")
	t.Setenv("AIMUD_LOGIN_FAILURE_WINDOW", "1m")
	a := NewAccounts(nil)
	if a.throttleCfg.Threshold != 2 || a.throttleCfg.BaseDelay != 5*time.Second ||
		a.throttleCfg.MaxDelay != 20*time.Second || a.throttleCfg.Window != time.Minute {
		t.Fatalf("env throttle config not applied: %+v", a.throttleCfg)
	}
	a.SetLoginThrottle(DefaultLoginThrottleConfig())
	if a.throttleCfg.Threshold != DefaultLoginFailureThreshold || a.throttleCfg.BaseDelay != DefaultLoginBaseDelay {
		t.Fatalf("setter did not restore defaults: %+v", a.throttleCfg)
	}
}

func TestConcurrentVerifiedIdentifyLogin(t *testing.T) {
	a := NewAccounts(nil)
	a.SetLoginThrottle(LoginThrottleConfig{Threshold: 1000, BaseDelay: time.Second, MaxDelay: time.Minute})
	acc, password, err := a.AutoAccount("ssh", "SHA256:concurrent")
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	var wg sync.WaitGroup
	run := func(fn func()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			fn()
		}()
	}
	for i := 0; i < 4; i++ {
		run(func() {
			if _, err := a.Verified(acc.Name); err != nil {
				t.Errorf("Verified: %v", err)
			}
			if _, err := a.Account(acc.Name); err != nil {
				t.Errorf("Account: %v", err)
			}
			if _, err := a.Identify(""); err != nil {
				t.Errorf("guest Identify: %v", err)
			}
		})
	}
	run(func() {
		if _, err := a.Identify("SHA256:concurrent-other"); err != nil {
			t.Errorf("Identify new key: %v", err)
		}
	})
	run(func() {
		if _, err := a.Identify("SHA256:concurrent"); err != nil {
			t.Errorf("Identify existing key: %v", err)
		}
	})
	run(func() {
		if _, err := a.Login(acc.Name, password, "ssh", "SHA256:concurrent-login"); err != nil {
			t.Errorf("Login: %v", err)
		}
	})
	wg.Wait()
}

// --- DB-mode atomic SetPassword with a recording fake ------------------------

type fakeDocStore struct {
	mu sync.Mutex

	accounts map[string]storage.Account

	setPasswordCalls     int
	setPasswordHashCalls int
	ackPasswordCalls     int
	lastHash             string
	lastAcked            bool
	sawDeadline          bool
	setPasswordErr       error
}

func newFakeDocStore() *fakeDocStore {
	return &fakeDocStore{accounts: map[string]storage.Account{}}
}

func (f *fakeDocStore) Ping(context.Context) error { return nil }

func (f *fakeDocStore) CreateAccount(ctx context.Context, a storage.Account) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := ctx.Deadline()
	f.sawDeadline = f.sawDeadline || ok
	if _, exists := f.accounts[a.Name]; exists {
		return storage.ErrConflict
	}
	f.accounts[a.Name] = a
	return nil
}

func (f *fakeDocStore) AccountByName(ctx context.Context, name string) (storage.Account, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := ctx.Deadline(); ok {
		f.sawDeadline = true
	}
	a, ok := f.accounts[name]
	if !ok {
		return storage.Account{}, storage.ErrNotFound
	}
	return a, nil
}

func (f *fakeDocStore) AccountByCredential(context.Context, string, string) (storage.Account, error) {
	return storage.Account{}, storage.ErrNotFound
}
func (f *fakeDocStore) NameFree(context.Context, string) (bool, error) { return true, nil }
func (f *fakeDocStore) RenameAccount(context.Context, string, string) error {
	return storage.ErrNotAvailable
}

func (f *fakeDocStore) SetPassword(ctx context.Context, name, hash string, acked bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := ctx.Deadline(); ok {
		f.sawDeadline = true
	}
	f.setPasswordCalls++
	if f.setPasswordErr != nil {
		return f.setPasswordErr
	}
	a, ok := f.accounts[name]
	if !ok {
		return storage.ErrNotFound
	}
	a.PasswordHash = hash
	a.PasswordAcked = acked
	f.accounts[name] = a
	f.lastHash = hash
	f.lastAcked = acked
	return nil
}

func (f *fakeDocStore) SetPasswordHash(ctx context.Context, name, hash string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.setPasswordHashCalls++
	return nil
}

func (f *fakeDocStore) AckPassword(context.Context, string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ackPasswordCalls++
	return nil
}

func (f *fakeDocStore) AttachCredential(context.Context, string, storage.Credential) error {
	return storage.ErrNotAvailable
}
func (f *fakeDocStore) ListUnverifiedBefore(context.Context, time.Time, int) ([]storage.Account, error) {
	return nil, nil
}
func (f *fakeDocStore) Close() {}

func TestSetPasswordUsesSingleHashAndAtomicWrite(t *testing.T) {
	fake := newFakeDocStore()
	fake.accounts["Thor"] = storage.Account{Name: "Thor"}
	a := NewAccounts(fake)

	if err := a.SetPassword("Thor", "short"); !errors.Is(err, ErrWeakPassword) {
		t.Fatalf("weak password = %v, want ErrWeakPassword", err)
	}
	if fake.setPasswordCalls != 0 {
		t.Fatalf("weak password must not hit store: calls=%d", fake.setPasswordCalls)
	}

	const pw = "correct-horse-battery"
	if err := a.SetPassword("Thor", pw); err != nil {
		t.Fatalf("SetPassword: %v", err)
	}
	fake.mu.Lock()
	calls := fake.setPasswordCalls
	hash := fake.lastHash
	acked := fake.lastAcked
	hashCalls := fake.setPasswordHashCalls
	ackCalls := fake.ackPasswordCalls
	deadline := fake.sawDeadline
	account := fake.accounts["Thor"]
	fake.mu.Unlock()

	if calls != 1 || hashCalls != 0 || ackCalls != 0 {
		t.Fatalf("SetPassword must use one atomic SetPassword call: set=%d hash=%d ack=%d", calls, hashCalls, ackCalls)
	}
	if !acked || !account.PasswordAcked {
		t.Fatalf("SetPassword must set acked atomically: lastAcked=%v account=%+v", acked, account)
	}
	if hash == "" || !checkPassword(hash, pw) || checkPassword(hash, "wrong") || hash != account.PasswordHash {
		t.Fatalf("stored hash must be single hash of new password: %q", hash)
	}
	if !deadline {
		t.Fatal("store calls must carry a bounded context deadline")
	}
}

func TestRenameAccount(t *testing.T) {
	a := NewAccounts(nil)

	acc, _, err := a.AutoAccount("ssh", "SHA256:abc")
	if err != nil {
		t.Fatalf("mint: %v", err)
	}

	// taken name conflicts
	other, _, _ := a.AutoAccount("ssh", "SHA256:def")
	if err := a.RenameAccount(acc.Name, other.Name); err == nil {
		t.Fatal("rename onto a taken name must fail")
	}

	// free rename reindexes the credential
	if err := a.RenameAccount(acc.Name, "grim-fir-55"); err != nil {
		t.Fatalf("rename: %v", err)
	}
	got, err := a.LookupByCredential("ssh", "SHA256:abc")
	if err != nil || got.Name != "grim-fir-55" {
		t.Fatalf("credential must follow the rename: %+v err=%v", got, err)
	}
	if _, err := a.Account(acc.Name); err != storage.ErrNotFound {
		t.Fatalf("old name should be gone, got %v", err)
	}
}

func TestLoginStealsKeyBoundToAnotherAccount(t *testing.T) {
	a := NewAccounts(nil)

	seed, _, err := a.AutoAccount("ssh", "SHA256:bound-to-seed")
	if err != nil {
		t.Fatalf("seed auto-account: %v", err)
	}

	// a named account created keyless: no key attached yet
	acc, namedPw, err := a.CreateNamed("kil-named-01")
	if err != nil {
		t.Fatalf("CreateNamed: %v", err)
	}

	// login with the named account's password FROM the device whose
	// fingerprint is bound to the seed account: the key binding must
	// move (steal) and the login must succeed
	got, err := a.Login(acc.Name, namedPw, "ssh", "SHA256:bound-to-seed")
	if err != nil {
		t.Fatalf("steal login: %v", err)
	}
	if got.Name != acc.Name {
		t.Fatalf("steal login returned wrong account: %s", got.Name)
	}
	if owner, err := a.LookupByCredential("ssh", "SHA256:bound-to-seed"); err != nil || owner.Name != acc.Name {
		t.Fatalf("fingerprint should now resolve to %s, got %+v err=%v", acc.Name, owner, err)
	}
	if holder, err := a.Account(seed.Name); err == nil {
		for _, c := range holder.Credentials {
			if c.ID == "SHA256:bound-to-seed" {
				t.Fatalf("old account still holds the stolen key: %+v", holder.Credentials)
			}
		}
	}
	holder, err := a.Account(acc.Name)
	if err != nil || !a.hasCredential(holder, "ssh", "SHA256:bound-to-seed") {
		t.Fatalf("steal target should hold the key: %+v err=%v", holder, err)
	}
}
