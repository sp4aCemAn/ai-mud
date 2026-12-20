// Package game is the MUD game server.
//
// It owns the world state (rooms, players, entities) and the game tick
// loop. Transport layers (SSH compositor, web API, and eventually the AI
// harness) talk to it through the Session/Command interfaces below so the
// world logic never depends on how a player is connected.
package game

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"reflect"
	"strconv"
	"sync"
	"time"

	"github.com/sp4aceman/ai-mud/internal/storage"
)

// defaultIOTimeout bounds storage I/O performed on request paths when the
// Server has no explicit ioTimeout configured. Storage calls never run
// under playersMu; a bounded context keeps a slow/unreachable store from
// pinning a tool verb or narration refresh forever.
const defaultIOTimeout = 3 * time.Second

// Session is the write-end of a connected player (SSH, web, etc).
type Session interface {
	ID() string
	Write([]byte) (int, error)
	Close() error
}

// Server holds all world state.
type Server struct {
	mu        sync.RWMutex
	sessions  map[string]Session
	tickEvery time.Duration

	// state is the world: terrain, dots, fights, stores, event logs.
	state *worldState
	// regenCount folds into world seeds so resized worlds stay
	// reproducible when W_SEED is pinned.
	regenCount int64

	// players are keyed by fingerprint (the identity for now).
	playersMu sync.Mutex
	players   map[string]*Player

	// toolMu serializes mutating authoring verbs across their
	// snapshot → unlock → storage I/O → relock/revalidate windows so
	// concurrent tools cannot lost-update each other. Lock order is
	// always toolMu BEFORE playersMu; never acquire toolMu while
	// holding playersMu.
	toolMu sync.Mutex
	// ioTimeout optionally overrides defaultIOTimeout (set before serving;
	// tests use a short value). Zero means defaultIOTimeout.
	ioTimeout time.Duration

	// loaded is the persisted-world spec (nil = classic seed-env flow).
	loaded *WorldSpec

	// wstore is the tool-write path to world_objects (nil = memory mode).
	wstore WorldStore

	// nextEphemeralID numbers placements when no store is attached
	// (memory mode): negative, so they never collide with real rows.
	nextEphemeral int64

	// objects is the tool-authored placements this server owns: the
	// persisted world's rows at boot plus every tool-placed row since.
	objects []storage.WorldObject

	// towns: nested-room spaces lazily built from authored village
	// rows (townRows is the registry seeded at boot replay; TownState
	// builds on first entry and stays warm).
	townRows map[int64]storage.WorldObject
	towns    map[int64]*TownState

	// talks: per-fingerprint open conversation sessions (slice 3)
	talks map[string]*Talk

	// narr: the narration commit store (slice 5: relational revisions;
	// nil = payload + canned only). Guarded by playersMu.
	narr NarrStore
	// narrCache/narrLoading/narrWaiters/narrGen coordinate asynchronous
	// narration tip reads and seed commits so storage I/O never runs
	// under playersMu. All are guarded by playersMu.
	narrCache   map[string][]TalkLine
	narrLoading map[string]bool
	narrWaiters map[string][]narrWaiter
	narrGen     uint64
	// narrWriteMu serializes seed check+commit off-lock. Never held
	// together with playersMu.
	narrWriteMu sync.Mutex

	// stays: per-fingerprint sleep sequences (slice 4)
	stays map[string]*Stay
	// stayOffers: per-fingerprint standing menus — the innkeep's
	// offer before the coin changes hands (slice 4)
	stayOffers map[string]*Stay

	// stores (slice 5): PUBLIC counters keyed by the store, players
	// hold one browsing ref at a time. Many players may browse the
	// same counter concurrently; buys stay per-player.
	stores  map[string]*Store
	storeOf map[string]string

	// items is the per-Server item catalog (WP-14): globals seeded and
	// town-local goods registered per server, isolated from other
	// servers/worlds. Initialized lazily via itemsOnce / itemRegistry().
	items     *ItemRegistry
	itemsOnce sync.Once

	// gmWake: the frontier door (1-buffer, coalescing) — the harness
	// drains it via Poke() each cadence; explorers poke it instantly.
	gmWake chan struct{}
}

func NewServer() *Server {
	seed := worldSeed()
	s := &Server{
		sessions:  make(map[string]Session),
		tickEvery: 500 * time.Millisecond,
		players:   make(map[string]*Player),
		gmWake:    make(chan struct{}, 1),
	}
	spawnWorld(s, seed, WorldW, WorldH, 0)
	s.landSpawnRing()
	slog.Info("world generated", "size", fmt.Sprintf("%dx%d", WorldW, WorldH),
		"spawn", fmt.Sprintf("%d,%d", s.state.spawnX, s.state.spawnY),
		"seed", seed)
	return s
}

// regenWorld is retired by the infinite plane: terrain never rebuilds —
// the world grows chunk-wise when players roam past the served rect.
// The call remains as a grow-hint for legacy resize flows.
func (s *Server) regenWorld(pw, ph int) {
	ww, wh := dim(pw, MinW, MaxW), dim(ph, MinH, MaxH)
	// Take playersMu BEFORE reading world dims: the same-size early
	// return used to race the grow path's writes to ww/wh.
	s.playersMu.Lock()
	defer s.playersMu.Unlock()
	w := s.state
	if w == nil {
		return
	}
	if w.ww == ww && w.wh == wh {
		return // no-op: same size, keep the world stable
	}

	// the world GROWS to fit a bigger board and never shrinks
	wWW, wWH := w.ww, w.wh
	newW, newH := max(ww, wWW), max(wh, wWH)
	if newW == wWW && newH == wWH {
		return
	}
	versionBefore := w.version
	s.absorbInto(newW-1, newH-1, 0, 0)
	s.replayContentReared(versionBefore)
	// Resize/replay may rebuild the enemy roster; never leave a fight
	// pointing at a record that was dropped or died during the replay.
	s.dropInvalidFightsLocked()
	s.landSpawnRing()
	// players keep their positions (the world only grew)
	for fp := range s.players {
		s.state.setEvent(fp, "the land ripples — reaching farther, never smaller")
	}
	s.gmNote("world", "the world grew")
	slog.Info("world grew", "size", fmt.Sprintf("%dx%d", w.ww, w.wh))
}

// dropInvalidFightsLocked clears open fights whose enemy vanished or is
// dead (nil records too). Assumes playersMu is held.
func (s *Server) dropInvalidFightsLocked() {
	if s.state == nil || s.state.fights == nil {
		return
	}
	for fp, f := range s.state.fights {
		if f == nil {
			delete(s.state.fights, fp)
			continue
		}
		if e := s.state.enemies[f.EnemyID]; e == nil || e.HP <= 0 {
			delete(s.state.fights, fp)
		}
	}
}

// ioContext returns a bounded context for storage I/O on request paths.
func (s *Server) ioContext() (context.Context, context.CancelFunc) {
	timeout := s.ioTimeout
	if timeout <= 0 {
		timeout = defaultIOTimeout
	}
	return context.WithTimeout(context.Background(), timeout)
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// worldSeed is time-based, but W_SEED pins it for reproducible smoke
// tests against a deployed container.
func worldSeed() int64 {
	if v := os.Getenv("W_SEED"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return n
		}
	}
	return time.Now().UnixNano()
}

// Attach registers a connected client with the game server.
func (s *Server) Attach(sess Session) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessions[sess.ID()] = sess
	slog.Info("session attached", "id", sess.ID())
}

// Detach removes a connected client. If a newer session reused the same
// ID after this one was attached, the old detach must not evict it.
func (s *Server) Detach(sess Session) {
	s.mu.Lock()
	if cur, ok := s.sessions[sess.ID()]; ok && sameSession(cur, sess) {
		delete(s.sessions, sess.ID())
	}
	s.mu.Unlock()
	slog.Info("session detached", "id", sess.ID())
}

// sameSession compares session identity safely even for uncomparable
// Session implementations.
func sameSession(a, b Session) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	va, vb := reflect.ValueOf(a), reflect.ValueOf(b)
	if va.IsValid() && vb.IsValid() && va.Type() == vb.Type() && va.Type().Comparable() {
		return a == b
	}
	return reflect.DeepEqual(a, b)
}

// Broadcast sends a message to every attached session. The session
// slice is copied under the lock; Write runs unlocked so a slow client
// cannot stall Attach/Detach.
func (s *Server) Broadcast(msg []byte) {
	s.mu.RLock()
	sessions := make([]Session, 0, len(s.sessions))
	for _, sess := range s.sessions {
		sessions = append(sessions, sess)
	}
	s.mu.RUnlock()
	for _, sess := range sessions {
		if _, err := sess.Write(msg); err != nil {
			slog.Warn("broadcast write failed", "id", sess.ID(), "err", err)
		}
	}
}

// Run is the main game loop: one tick per tickEvery, driving world
// simulation, AI events, and scheduled events. Blocks until ctx done.
func (s *Server) Run(ctx context.Context) error {
	ticker := time.NewTicker(s.tickEvery)
	defer ticker.Stop()
	tick := 0
	for {
		select {
		case <-ctx.Done():
			slog.Info("game server stopping", "err", ctx.Err())
			return nil
		case <-ticker.C:
			s.tick(tick)
			tick++
		}
	}
}

// tick: slow regeneration, enemy respawns. Callable from tests.
func (s *Server) tick(n int) {
	s.reapStale(time.Now())

	s.playersMu.Lock()
	defer s.playersMu.Unlock()
	w := s.state
	w.ticks++
	s.advanceStaysLocked()

	// downtime: every 4 s, one HP; every 8 s, one mana.
	for _, p := range s.players {
		if w.ticks%8 == 0 && p.Mana < p.MaxMana {
			p.Mana++
		}
		if w.ticks%4 == 0 && p.HP < p.MaxHP {
			p.HP++
		}
	}

	// dead groups find their way back.
	now := time.Now()
	for _, e := range w.enemies {
		if e.HP <= 0 && !e.respawnAt.IsZero() && now.After(e.respawnAt) {
			x, y := w.randomSpot()
			hp, max := enemyHP(w.rnd, e.Count, e.Level)
			e.X, e.Y = x, y
			e.HP, e.MaxHP = hp, max
			e.respawnAt = time.Time{}
			w.changed()
			slog.Info("enemy group respawns", "name", e.Name)
		}
	}
}

func (s *Server) String() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return fmt.Sprintf("game server: %d session(s)", len(s.sessions))
}
