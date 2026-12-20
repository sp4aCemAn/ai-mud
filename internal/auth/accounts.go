package auth

import (
	"context"
	"crypto/hmac"
	crand "crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"

	"github.com/sp4aceman/ai-mud/internal/storage"
)

const (
	// storageOpTimeout bounds every account-store round trip so a stalled
	// backend cannot hold the auth lock (or a login) forever.
	storageOpTimeout = 5 * time.Second

	// MinPasswordLength is the minimum length for a user-chosen password.
	// Generated one-time passwords use passwordLen (25) instead.
	MinPasswordLength = 12

	// GuestKeyPrefix marks synthetic per-session guest player keys. These
	// keys are never persisted as account credentials.
	GuestKeyPrefix = "guest:"
)

// ErrWeakPassword is returned when a user-chosen password fails policy.
var ErrWeakPassword = errors.New("auth: password does not meet policy")

// ErrInvalidCredentials is the single generic login failure returned for
// unknown accounts, wrong passwords, and throttled attempts alike. It
// deliberately does not reveal whether an account exists.
var ErrInvalidCredentials = errors.New("auth: invalid credentials")

// ErrGuestCredential is returned when a synthetic guest key is offered
// where a persistent account credential is required.
var ErrGuestCredential = errors.New("auth: guest session keys cannot be account credentials")

// Accounts is the real auth service: named player accounts with one
// or more credentials (the SSH fingerprint today), passwords for
// cross-device login, and the verify-now flow (ack the generated
// password or set your own to become verified).
//
// Backing store is the document store when provided; with a nil DB
// everything lives in memory — tests and `go run` without databases.
// In DB mode the store is authoritative and the in-memory mirrors stay
// unused; memory mode uses them exclusively.
type Accounts struct {
	mu      sync.Mutex
	DB      storage.DocumentStore
	mem     map[string]storage.Account // name → account (memory mode)
	memCred map[string]string          // "type:id" → account name (memory mode)

	throttleMu  sync.Mutex
	throttleCfg LoginThrottleConfig
	attempts    map[loginThrottleKey]loginAttempt
	throttleOps uint64
}

func NewAccounts(db storage.DocumentStore) *Accounts {
	cfg := defaultLoginThrottleConfig()
	return &Accounts{
		DB:          db,
		mem:         map[string]storage.Account{},
		memCred:     map[string]string{},
		throttleCfg: cfg,
		attempts:    map[loginThrottleKey]loginAttempt{},
	}
}

// Identity is who is connected, enriched with account state.
// NewPassword is the freshly generated one shown exactly once (never
// persisted again); non-empty only right after account creation.
type Identity struct {
	Fingerprint  string // SSH fingerprint, or "guest:<random>" for guests
	User         User
	Verified     bool   // the account was password-acked (or key-backed)
	IsGuest      bool   // ephemeral per-session guest (no account)
	NewPassword  string // one-shot reveal at account creation
	AccountFresh bool   // the connect flow just created this account
}

// IsGuestKey reports whether key is a synthetic per-session guest key
// rather than a real SSH key fingerprint.
func IsGuestKey(key string) bool {
	return strings.HasPrefix(key, GuestKeyPrefix)
}

// NewGuestIdentity mints a fresh per-session guest identity with a
// unique synthetic player key. Guests never share a player slot.
func NewGuestIdentity() (Identity, error) {
	b := make([]byte, 16)
	if _, err := crand.Read(b); err != nil {
		return Identity{}, fmt.Errorf("auth: generate guest key: %w", err)
	}
	return Identity{
		Fingerprint: GuestKeyPrefix + hex.EncodeToString(b),
		User:        User{ID: "guest", Name: "guest"},
		IsGuest:     true,
	}, nil
}

// Identify runs the canonical connect sequence: lookup by credential,
// auto-account on a miss (keyed connections only — guests stay guests
// and get a unique per-session key).
func (a *Accounts) Identify(fp string) (Identity, error) {
	if fp == "" || IsGuestKey(fp) {
		return NewGuestIdentity()
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	acc, err := a.lookupByCredentialLocked("ssh", fp)
	switch {
	case errors.Is(err, storage.ErrNotFound):
		acc, password, err := a.autoAccountLocked("ssh", fp)
		if err != nil {
			return Identity{}, err
		}
		return a.identityFor(acc, password, true), nil
	case err != nil:
		return Identity{}, err
	}
	return a.identityFor(acc, "", false), nil
}

// identityFor derives the UI identity from an account. Verification is
// derived, never stored: the SSH key itself is primary (pubkey auth
// proven at connect == verified); the acked/set password is the
// fallback credential's route to the same status — either-or.
func (a *Accounts) identityFor(acc storage.Account, newPassword string, fresh bool) Identity {
	return Identity{
		Fingerprint:  fpOf(acc),
		User:         User{ID: acc.Name, Name: acc.Name},
		Verified:     acc.PasswordAcked || fpOf(acc) != "",
		IsGuest:      false,
		NewPassword:  newPassword,
		AccountFresh: fresh,
	}
}

func fpOf(acc storage.Account) string {
	for _, c := range acc.Credentials {
		if c.Type == "ssh" {
			return c.ID
		}
	}
	return ""
}

// LookupByCredential finds the account owning a credential.
func (a *Accounts) LookupByCredential(credType, id string) (storage.Account, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.lookupByCredentialLocked(credType, id)
}

func (a *Accounts) lookupByCredentialLocked(credType, id string) (storage.Account, error) {
	if a.DB != nil {
		ctx, cancel := storageContext()
		defer cancel()
		return a.DB.AccountByCredential(ctx, credType, id)
	}
	name, ok := a.memCred[credType+":"+id]
	if !ok {
		return storage.Account{}, storage.ErrNotFound
	}
	acc, ok := a.mem[name]
	if !ok {
		return storage.Account{}, storage.ErrNotFound
	}
	return acc, nil
}

// AutoAccount mints a fresh account with an auto-generated callsign
// and a generated password. The plaintext password is returned for the
// one-shot reveal; only the hash is stored.
func (a *Accounts) AutoAccount(credType, fpID string) (storage.Account, string, error) {
	if IsGuestKey(fpID) {
		return storage.Account{}, "", ErrGuestCredential
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.autoAccountLocked(credType, fpID)
}

func (a *Accounts) autoAccountLocked(credType, fpID string) (storage.Account, string, error) {
	acc := storage.Account{
		Credentials: []storage.Credential{},
	}
	if fpID != "" {
		acc.Credentials = append(acc.Credentials, storage.Credential{Type: credType, ID: fpID, Added: time.Now().UTC()})
	}
	password, err := genPasswordErr()
	if err != nil {
		return storage.Account{}, "", err
	}
	hash, err := hashPasswordErr(password)
	if err != nil {
		return storage.Account{}, "", err
	}
	acc.PasswordHash = hash

	for tries := 0; tries < 64; tries++ {
		name, err := genNameErr()
		if err != nil {
			return storage.Account{}, "", err
		}
		acc.Name = name
		if err := a.saveAccount(acc); err == nil {
			return acc, password, nil
		} else if !errors.Is(err, storage.ErrConflict) {
			return storage.Account{}, "", err
		}
	}
	return storage.Account{}, "", fmt.Errorf("auth: no free names after 64 tries")
}

// CreateNamed registers the wizard's chosen callsign with a generated
// password (revealed to the caller exactly once).
func (a *Accounts) CreateNamed(name string) (storage.Account, string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	password, err := genPasswordErr()
	if err != nil {
		return storage.Account{}, "", err
	}
	hash, err := hashPasswordErr(password)
	if err != nil {
		return storage.Account{}, "", err
	}
	acc := storage.Account{
		Name:         name,
		PasswordHash: hash,
		Credentials:  []storage.Credential{},
	}
	if err := a.saveAccount(acc); err != nil {
		return storage.Account{}, "", err
	}
	return acc, password, nil
}

// Login authenticates by name + password, then attaches this
// connection's credential when new (multi-device support). Unknown
// accounts, wrong passwords, and throttled attempts all return the
// same generic ErrInvalidCredentials.
func (a *Accounts) Login(name, password, credType, fpID string) (storage.Account, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	sourceID := fpID
	attachID := fpID
	if IsGuestKey(attachID) {
		attachID = "" // never persist a synthetic per-session guest key
	}

	if a.loginBlocked(name, credType, sourceID) {
		return storage.Account{}, ErrInvalidCredentials
	}

	acc, err := a.loadAccount(name)
	found := true
	if err != nil {
		if !errors.Is(err, storage.ErrNotFound) {
			return storage.Account{}, err
		}
		found = false
	}

	// Run the same Argon2id work for a missing account as for a real
	// one so response timing does not enumerate account names.
	verifyHash := acc.PasswordHash
	usableHash := found && verifyHash != ""
	if !usableHash {
		verifyHash = dummyPasswordHash()
	}
	match := checkPassword(verifyHash, password)
	if !usableHash || !match {
		a.recordLoginFailure(name, credType, sourceID)
		return storage.Account{}, ErrInvalidCredentials
	}

	if attachID != "" && !a.hasCredential(acc, credType, attachID) {
		if err := a.attachCredentialLocked(name, credType, attachID); err != nil {
			return storage.Account{}, err
		}
	}
	a.clearLoginFailures(name, credType, sourceID)
	return a.loadAccount(name)
}

// --- password policy ---------------------------------------------------------

// ValidatePassword enforces the policy for user-chosen passwords:
// at least MinPasswordLength characters of non-blank password with some
// variation. Generated one-time passwords bypass this check.
func ValidatePassword(password string) error {
	if strings.TrimSpace(password) == "" {
		return fmt.Errorf("%w: password cannot be empty or whitespace", ErrWeakPassword)
	}
	if utf8.RuneCountInString(password) < MinPasswordLength {
		return fmt.Errorf("%w: use at least %d characters", ErrWeakPassword, MinPasswordLength)
	}
	distinct := map[rune]struct{}{}
	for _, r := range password {
		distinct[r] = struct{}{}
	}
	if len(distinct) < 4 {
		return fmt.Errorf("%w: password is too repetitive", ErrWeakPassword)
	}
	return nil
}

// --- login throttling --------------------------------------------------------

// LoginThrottleConfig tunes the per-account + per-source login backoff.
// Zero values fall back to the defaults (5 failures → 30s increasing up
// to 5m). Threshold <= 0 disables throttling.
type LoginThrottleConfig struct {
	Threshold  int
	BaseDelay  time.Duration
	MaxDelay   time.Duration
	Window     time.Duration // failure state decays after this idle window
	MaxEntries int
	Now        func() time.Time
}

const (
	DefaultLoginFailureThreshold = 5
	DefaultLoginBaseDelay        = 30 * time.Second
	DefaultLoginMaxDelay         = 5 * time.Minute
	DefaultLoginFailureWindow    = 30 * time.Minute
	defaultLoginThrottleEntries  = 4096
)

func DefaultLoginThrottleConfig() LoginThrottleConfig {
	return normalizeLoginThrottle(LoginThrottleConfig{
		Threshold:  DefaultLoginFailureThreshold,
		BaseDelay:  DefaultLoginBaseDelay,
		MaxDelay:   DefaultLoginMaxDelay,
		Window:     DefaultLoginFailureWindow,
		MaxEntries: defaultLoginThrottleEntries,
		Now:        time.Now,
	})
}

func defaultLoginThrottleConfig() LoginThrottleConfig {
	cfg := DefaultLoginThrottleConfig()
	if v := strings.TrimSpace(os.Getenv("AIMUD_LOGIN_MAX_FAILURES")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			cfg.Threshold = n
		}
	}
	if v := strings.TrimSpace(os.Getenv("AIMUD_LOGIN_LOCKOUT_BASE")); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			cfg.BaseDelay = d
		}
	}
	if v := strings.TrimSpace(os.Getenv("AIMUD_LOGIN_LOCKOUT_MAX")); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			cfg.MaxDelay = d
		}
	}
	if v := strings.TrimSpace(os.Getenv("AIMUD_LOGIN_FAILURE_WINDOW")); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			cfg.Window = d
		}
	}
	return normalizeLoginThrottle(cfg)
}

func normalizeLoginThrottle(cfg LoginThrottleConfig) LoginThrottleConfig {
	if cfg.Threshold == 0 {
		cfg.Threshold = DefaultLoginFailureThreshold
	}
	if cfg.BaseDelay == 0 {
		cfg.BaseDelay = DefaultLoginBaseDelay
	}
	if cfg.MaxDelay == 0 {
		cfg.MaxDelay = DefaultLoginMaxDelay
	}
	if cfg.MaxDelay < cfg.BaseDelay {
		cfg.MaxDelay = cfg.BaseDelay
	}
	if cfg.Window == 0 {
		cfg.Window = DefaultLoginFailureWindow
	}
	if cfg.Window < cfg.MaxDelay {
		cfg.Window = cfg.MaxDelay
	}
	if cfg.MaxEntries <= 0 {
		cfg.MaxEntries = defaultLoginThrottleEntries
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return cfg
}

// SetLoginThrottle replaces the throttle policy and clears existing
// attempt state. Intended for startup wiring and deterministic tests.
func (a *Accounts) SetLoginThrottle(cfg LoginThrottleConfig) {
	a.throttleMu.Lock()
	defer a.throttleMu.Unlock()
	a.throttleCfg = normalizeLoginThrottle(cfg)
	a.attempts = map[loginThrottleKey]loginAttempt{}
	a.throttleOps = 0
}

type loginThrottleScope uint8

const (
	throttleAccount loginThrottleScope = iota + 1
	throttleSource
)

type loginThrottleKey struct {
	scope loginThrottleScope
	a     string
	b     string
}

type loginAttempt struct {
	failures     int
	lastFailure  time.Time
	blockedUntil time.Time
}

func loginThrottleKeys(name, credType, source string) [2]loginThrottleKey {
	return [2]loginThrottleKey{
		{scope: throttleAccount, a: name},
		{scope: throttleSource, a: credType, b: source},
	}
}

func loginThrottleDelay(cfg LoginThrottleConfig, failures int) time.Duration {
	if cfg.Threshold <= 0 || failures < cfg.Threshold || cfg.BaseDelay <= 0 {
		return 0
	}
	delay := cfg.BaseDelay
	for i := 0; i < failures-cfg.Threshold; i++ {
		if cfg.MaxDelay > 0 && delay >= cfg.MaxDelay/2 {
			return cfg.MaxDelay
		}
		delay *= 2
	}
	if cfg.MaxDelay > 0 && delay > cfg.MaxDelay {
		delay = cfg.MaxDelay
	}
	return delay
}

func (a *Accounts) loginBlocked(name, credType, source string) bool {
	a.throttleMu.Lock()
	defer a.throttleMu.Unlock()
	cfg := a.throttleCfg
	if cfg.Threshold <= 0 {
		return false
	}
	now := cfg.Now()
	for _, k := range loginThrottleKeys(name, credType, source) {
		e, ok := a.attempts[k]
		if !ok {
			continue
		}
		if now.Before(e.blockedUntil) {
			return true
		}
		if now.Sub(e.lastFailure) >= cfg.Window {
			delete(a.attempts, k)
		}
	}
	return false
}

func (a *Accounts) recordLoginFailure(name, credType, source string) {
	a.throttleMu.Lock()
	defer a.throttleMu.Unlock()
	cfg := a.throttleCfg
	if cfg.Threshold <= 0 {
		return
	}
	now := cfg.Now()
	for _, k := range loginThrottleKeys(name, credType, source) {
		e := a.attempts[k]
		if !e.lastFailure.IsZero() && !now.Before(e.blockedUntil) && now.Sub(e.lastFailure) >= cfg.Window {
			e = loginAttempt{}
		}
		e.failures++
		e.lastFailure = now
		if d := loginThrottleDelay(cfg, e.failures); d > 0 {
			e.blockedUntil = now.Add(d)
		}
		a.attempts[k] = e
	}
	a.throttleOps++
	if a.throttleOps%64 == 0 || len(a.attempts) > cfg.MaxEntries {
		a.pruneExpiredLocked(now, cfg)
	}
	for len(a.attempts) > cfg.MaxEntries {
		var oldestKey loginThrottleKey
		var oldest time.Time
		first := true
		for k, e := range a.attempts {
			if first || e.lastFailure.Before(oldest) {
				oldestKey, oldest, first = k, e.lastFailure, false
			}
		}
		if first {
			break
		}
		delete(a.attempts, oldestKey)
	}
}

func (a *Accounts) pruneExpiredLocked(now time.Time, cfg LoginThrottleConfig) {
	for k, e := range a.attempts {
		if !now.Before(e.blockedUntil) && now.Sub(e.lastFailure) >= cfg.Window {
			delete(a.attempts, k)
		}
	}
}

func (a *Accounts) clearLoginFailures(name, credType, source string) {
	a.throttleMu.Lock()
	defer a.throttleMu.Unlock()
	for _, k := range loginThrottleKeys(name, credType, source) {
		delete(a.attempts, k)
	}
}

// --- storage-mode-agnostic helpers -------------------------------------------
//
// Every operation dispatches to the real DB when present; memory mode
// keeps the maps above as the source of truth. DB mode never touches the
// memory mirrors, so a store-backed service is restart-consistent.

func storageContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), storageOpTimeout)
}

func (a *Accounts) saveAccount(acc storage.Account) error {
	if a.DB != nil {
		ctx, cancel := storageContext()
		defer cancel()
		return a.DB.CreateAccount(ctx, acc)
	}
	if _, exists := a.mem[acc.Name]; exists {
		return storage.ErrConflict
	}
	for _, c := range acc.Credentials {
		key := c.Type + ":" + c.ID
		if owner, ok := a.memCred[key]; ok && owner != acc.Name {
			return storage.ErrConflict
		}
	}
	a.mem[acc.Name] = acc
	for _, c := range acc.Credentials {
		a.memCred[c.Type+":"+c.ID] = acc.Name
	}
	return nil
}

func (a *Accounts) loadAccount(name string) (storage.Account, error) {
	if a.DB != nil {
		ctx, cancel := storageContext()
		defer cancel()
		return a.DB.AccountByName(ctx, name)
	}
	acc, ok := a.mem[name]
	if !ok {
		return storage.Account{}, storage.ErrNotFound
	}
	return acc, nil
}

func (a *Accounts) hasCredential(acc storage.Account, credType, id string) bool {
	for _, c := range acc.Credentials {
		if c.Type == credType && c.ID == id {
			return true
		}
	}
	return false
}

// RenameAccount changes the account name; conflicts fail cleanly.
func (a *Accounts) RenameAccount(oldName, newName string) error {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.DB != nil {
		ctx, cancel := storageContext()
		defer cancel()
		return a.DB.RenameAccount(ctx, oldName, newName)
	}
	if _, exists := a.mem[newName]; exists {
		return storage.ErrConflict
	}
	acc, ok := a.mem[oldName]
	if !ok {
		return storage.ErrNotFound
	}
	delete(a.mem, oldName)
	for k, n := range a.memCred {
		if n == oldName {
			a.memCred[k] = newName
		}
	}
	acc.Name = newName
	a.mem[newName] = acc
	return nil
}

// SetPassword replaces the hash and marks the account verified
// (typing your own is the ack). One hash, one atomic store write.
func (a *Accounts) SetPassword(name, password string) error {
	if err := ValidatePassword(password); err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()

	acc, err := a.loadAccount(name)
	if err != nil {
		return err
	}
	hash, err := hashPasswordErr(password)
	if err != nil {
		return err
	}
	if a.DB != nil {
		ctx, cancel := storageContext()
		defer cancel()
		return a.DB.SetPassword(ctx, name, hash, true)
	}
	acc.PasswordHash = hash
	acc.PasswordAcked = true
	a.mem[name] = acc
	return nil
}

// AckPassword marks the account verified (generated password copied).
func (a *Accounts) AckPassword(name string) error {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.DB != nil {
		ctx, cancel := storageContext()
		defer cancel()
		return a.DB.AckPassword(ctx, name)
	}
	acc, err := a.loadAccount(name)
	if err != nil {
		return err
	}
	acc.PasswordAcked = true
	a.mem[name] = acc
	return nil
}

// IdentityForAccount builds a session identity for an account — the
// login/wizard/verify flows' post-mutation identity source.
func (a *Accounts) IdentityForAccount(acc storage.Account) Identity {
	return a.identityFor(acc, "", false)
}

// Account fetches an account by name.
func (a *Accounts) Account(name string) (storage.Account, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.loadAccount(name)
}

// Verified reports the account's password-acked state.
func (a *Accounts) Verified(name string) (bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	acc, err := a.loadAccount(name)
	if err != nil {
		return false, err
	}
	return acc.PasswordAcked, nil
}

// AttachCredential appends the credential to the account.
func (a *Accounts) AttachCredential(name, credType, fpID string) error {
	if fpID == "" {
		return errors.New("auth: empty credential id")
	}
	if IsGuestKey(fpID) {
		return ErrGuestCredential
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.attachCredentialLocked(name, credType, fpID)
}

// attachCredentialLocked is the lock-held variant — Login calls this
// directly; relocking here would deadlock.
func (a *Accounts) attachCredentialLocked(name, credType, fpID string) error {
	if fpID == "" {
		return errors.New("auth: empty credential id")
	}
	if IsGuestKey(fpID) {
		return ErrGuestCredential
	}
	if a.DB != nil {
		ctx, cancel := storageContext()
		defer cancel()
		return a.DB.AttachCredential(ctx, name, storage.Credential{Type: credType, ID: fpID, Added: time.Now().UTC()})
	}
	acc, err := a.loadAccount(name)
	if err != nil {
		return err
	}
	// steal: drop the credential from whoever held it
	if oldName, ok := a.memCred[credType+":"+fpID]; ok && oldName != name {
		a.stripCredentialLocked(oldName, credType, fpID)
	}
	acc.Credentials = append(acc.Credentials, storage.Credential{Type: credType, ID: fpID, Added: time.Now().UTC()})
	a.mem[name] = acc
	a.memCred[credType+":"+fpID] = name
	return nil
}

// stripCredentialLocked removes a credential from an account's in-memory
// doc (steal path); silence on misses — the borrow is authoritative.
func (a *Accounts) stripCredentialLocked(name, credType, fpID string) {
	acc, ok := a.mem[name]
	if !ok {
		return
	}
	kept := acc.Credentials[:0]
	for _, c := range acc.Credentials {
		if c.Type == credType && c.ID == fpID {
			continue
		}
		kept = append(kept, c)
	}
	acc.Credentials = kept
	a.mem[name] = acc
}

// --- auto names ---------------------------------------------------------------

// MUD-tilt callsign: adjective-noun-suffix, e.g. "grim-thistle-91".
var nameAdjectives = []string{"grim", "iron", "sooty", "dread", "hoar", "splint", "hollow", "baleful", "cinder", "murk"}
var nameNouns = []string{"thistle", "fir", "raven", "ember", "shroud", "tooth", "bell", "pit", "pyre", "anchor"}

func genName() string {
	name, err := genNameErr()
	if err != nil {
		panic("auth: " + err.Error())
	}
	return name
}

func genNameErr() (string, error) {
	adj, err := randIndex(len(nameAdjectives))
	if err != nil {
		return "", err
	}
	noun, err := randIndex(len(nameNouns))
	if err != nil {
		return "", err
	}
	suffix, err := randIndex(90)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s-%s-%d", nameAdjectives[adj], nameNouns[noun], suffix+10), nil
}

func randIndex(n int) (int, error) {
	if n <= 0 {
		return 0, errors.New("auth: empty random range")
	}
	v, err := crand.Int(crand.Reader, big.NewInt(int64(n)))
	if err != nil {
		return 0, fmt.Errorf("auth: crypto/rand: %w", err)
	}
	return int(v.Int64()), nil
}

// --- passwords ---------------------------------------------------------------

// passwordSymbols is a shell-safe symbol set (no quotes/backslash/space —
// copy-paste through SSH never mangles). Passwords are 25 chars drawn
// uniformly with crypto/rand.
var passwordSymbols = []rune(`!#$%&()*+,-./:;<=>?@[]^_{|}~`)

const passwordLen = 25

func genPassword() string {
	pw, err := genPasswordErr()
	if err != nil {
		panic("auth: " + err.Error())
	}
	return pw
}

func genPasswordErr() (string, error) {
	max := big.NewInt(int64(len(passwordSymbols)))
	b := make([]rune, passwordLen)
	for i := range b {
		idx, err := crand.Int(crand.Reader, max)
		if err != nil {
			return "", fmt.Errorf("auth: generate password: %w", err)
		}
		b[i] = passwordSymbols[idx.Int64()]
	}
	return string(b), nil
}

// hashPassword — argon2id with a random salt, stored as
// "argon2id$<salthex>$<hashhex>".
func hashPassword(pw string) string {
	hash, err := hashPasswordErr(pw)
	if err != nil {
		panic("auth: " + err.Error())
	}
	return hash
}

func hashPasswordErr(pw string) (string, error) {
	salt := make([]byte, 16)
	if _, err := crand.Read(salt); err != nil {
		return "", fmt.Errorf("auth: generate salt: %w", err)
	}
	h := argon2.IDKey([]byte(pw), salt, 1, 64*1024, 4, 32)
	return fmt.Sprintf("argon2id$%s$%s", hex.EncodeToString(salt), hex.EncodeToString(h)), nil
}

func checkPassword(stored, pw string) bool {
	parts := strings.Split(stored, "$")
	if len(parts) != 3 || parts[0] != "argon2id" {
		return false
	}
	salt, err := hex.DecodeString(parts[1])
	if err != nil {
		return false
	}
	want, err := hex.DecodeString(parts[2])
	if err != nil {
		return false
	}
	got := argon2.IDKey([]byte(pw), salt, 1, 64*1024, 4, 32)
	return hmac.Equal(got, want)
}

var dummyPasswordHash = sync.OnceValue(func() string {
	hash, err := hashPasswordErr("auth-dummy-password-for-timing")
	if err != nil {
		panic("auth: " + err.Error())
	}
	return hash
})
