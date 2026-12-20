package game

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/sp4aceman/ai-mud/internal/storage"
)

// --- test fakes ---------------------------------------------------------------

// testWorldStore is a thread-safe fake WorldStore with optional delays
// and pre-operation hooks for blocking/determinism tests.
type testWorldStore struct {
	mu      sync.Mutex
	rows    map[int64]storage.WorldObject
	nextID  int64
	worldID int64
	delay   time.Duration
	// Hooks are configured before a test triggers concurrent work.
	preUpsert func(context.Context, *storage.WorldObject) error
	preDelete func(context.Context, int64) error
}

func newTestWorldStore(worldID int64) *testWorldStore {
	return &testWorldStore{rows: map[int64]storage.WorldObject{}, worldID: worldID}
}

func (s *testWorldStore) waitDelay(ctx context.Context) error {
	if s.delay > 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(s.delay):
		}
	}
	return ctx.Err()
}

func (s *testWorldStore) UpsertObject(ctx context.Context, o *storage.WorldObject) error {
	if s.preUpsert != nil {
		if err := s.preUpsert(ctx, o); err != nil {
			return err
		}
	}
	if err := s.waitDelay(ctx); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if o.ID == 0 {
		s.nextID++
		o.ID = s.nextID
	} else if _, ok := s.rows[o.ID]; !ok {
		return storage.ErrNotFound
	}
	o.WorldID = s.worldID
	s.rows[o.ID] = *o
	return nil
}

func (s *testWorldStore) DeleteObject(ctx context.Context, id int64) error {
	if s.preDelete != nil {
		if err := s.preDelete(ctx, id); err != nil {
			return err
		}
	}
	if err := s.waitDelay(ctx); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.rows[id]; !ok {
		return storage.ErrNotFound
	}
	delete(s.rows, id)
	return nil
}

// testNarrStore is a thread-safe fake NarrStore that records commits
// and allows hooks/errors/delays.
type testNarrStore struct {
	mu      sync.Mutex
	docs    map[string]string
	puts    int
	active  int
	readErr error
	delay   time.Duration
	preRead func(context.Context) error
	prePut  func(context.Context) error
}

func newTestNarrStore() *testNarrStore {
	return &testNarrStore{docs: map[string]string{}}
}

func (n *testNarrStore) enter(ctx context.Context) error {
	n.mu.Lock()
	n.active++
	n.mu.Unlock()
	if n.delay > 0 {
		select {
		case <-ctx.Done():
			n.leave()
			return ctx.Err()
		case <-time.After(n.delay):
		}
	}
	return ctx.Err()
}

func (n *testNarrStore) leave() {
	n.mu.Lock()
	n.active--
	n.mu.Unlock()
}

func (n *testNarrStore) PutNarrDoc(ctx context.Context, key string, v any) error {
	if n.prePut != nil {
		if err := n.prePut(ctx); err != nil {
			return err
		}
	}
	if err := n.enter(ctx); err != nil {
		return err
	}
	defer n.leave()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	n.mu.Lock()
	n.docs[key] = string(b)
	n.puts++
	n.mu.Unlock()
	return nil
}

func (n *testNarrStore) NarrDocByKey(ctx context.Context, key string, v any) error {
	if n.preRead != nil {
		if err := n.preRead(ctx); err != nil {
			return err
		}
	}
	if n.readErr != nil {
		return n.readErr
	}
	if err := n.enter(ctx); err != nil {
		return err
	}
	defer n.leave()
	n.mu.Lock()
	raw, ok := n.docs[key]
	n.mu.Unlock()
	if !ok {
		return storage.ErrNotFound
	}
	return json.Unmarshal([]byte(raw), v)
}

func (n *testNarrStore) putCount() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.puts
}

func (n *testNarrStore) activeCount() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.active
}

func (n *testNarrStore) hasDoc(key string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	_, ok := n.docs[key]
	return ok
}

// testSession is a minimal Session fake for Broadcast/Attach/Detach.
type testSession struct {
	id      string
	writeFn func([]byte) (int, error)
	mu      sync.Mutex
	writes  int
}

func (t *testSession) ID() string { return t.id }

func (t *testSession) Write(p []byte) (int, error) {
	if t.writeFn != nil {
		return t.writeFn(p)
	}
	t.mu.Lock()
	t.writes++
	t.mu.Unlock()
	return len(p), nil
}

func (t *testSession) Close() error { return nil }

func (t *testSession) writeCount() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.writes
}

// --- helpers ------------------------------------------------------------------

func waitChan(t *testing.T, what string, d time.Duration, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(d):
		t.Fatalf("%s: timed out after %s", what, d)
	}
}

func waitCondition(t *testing.T, what string, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("%s: condition not met within %s", what, d)
		}
		runtime.Gosched()
	}
}

func gateHook(entered chan<- struct{}, release <-chan struct{}) func(context.Context) error {
	return func(ctx context.Context) error {
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func waitNarrIdle(t *testing.T, s *Server, stores ...*testNarrStore) {
	t.Helper()
	waitCondition(t, "narration workers idle", 3*time.Second, func() bool {
		s.playersMu.Lock()
		busy := len(s.narrLoading) > 0
		s.playersMu.Unlock()
		if busy {
			return false
		}
		for _, n := range stores {
			if n.activeCount() > 0 {
				return false
			}
		}
		return true
	})
}

// --- I/O off playersMu --------------------------------------------------------

func TestAuthoringStoreIONotUnderPlayersMu(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, s *Server, st *testWorldStore, entered chan<- struct{}, release <-chan struct{}) func() error
	}{
		{
			name: "PlaceObject",
			setup: func(t *testing.T, s *Server, st *testWorldStore, entered chan<- struct{}, release <-chan struct{}) func() error {
				st.preUpsert = func(ctx context.Context, o *storage.WorldObject) error {
					return gateHook(entered, release)(ctx)
				}
				return func() error {
					_, err := s.PlaceObject(ObjectSpec{
						Kind: storage.ObjectEnemyGroup, Name: "slow band",
						Data: json.RawMessage(`{"count":1,"level":1}`),
					})
					return err
				}
			},
		},
		{
			name: "UpdateObject",
			setup: func(t *testing.T, s *Server, st *testWorldStore, entered chan<- struct{}, release <-chan struct{}) func() error {
				obj, err := s.PlaceObject(ObjectSpec{
					Kind: storage.ObjectEnemyGroup, Name: "slow band",
					Data: json.RawMessage(`{"count":1,"level":1}`),
				})
				if err != nil {
					t.Fatalf("prepare object: %v", err)
				}
				data := json.RawMessage(`{"count":2,"level":1}`)
				st.preUpsert = func(ctx context.Context, o *storage.WorldObject) error {
					return gateHook(entered, release)(ctx)
				}
				return func() error {
					_, err := s.UpdateObject(obj.ID, ObjectPatch{Data: &data})
					return err
				}
			},
		},
		{
			name: "RemoveObject",
			setup: func(t *testing.T, s *Server, st *testWorldStore, entered chan<- struct{}, release <-chan struct{}) func() error {
				obj, err := s.PlaceObject(ObjectSpec{
					Kind: storage.ObjectEnemyGroup, Name: "slow band",
					Data: json.RawMessage(`{"count":1,"level":1}`),
				})
				if err != nil {
					t.Fatalf("prepare object: %v", err)
				}
				st.preDelete = func(ctx context.Context, id int64) error {
					return gateHook(entered, release)(ctx)
				}
				return func() error { return s.RemoveObject(obj.ID) }
			},
		},
		{
			name: "SpawnEnemyGroup",
			setup: func(t *testing.T, s *Server, st *testWorldStore, entered chan<- struct{}, release <-chan struct{}) func() error {
				st.preUpsert = func(ctx context.Context, o *storage.WorldObject) error {
					return gateHook(entered, release)(ctx)
				}
				return func() error {
					_, err := s.SpawnEnemyGroup(SpawnEnemyGroupSpec{Name: "slow group", Count: 1, Level: 1})
					return err
				}
			},
		},
		{
			name: "DespawnEnemy",
			setup: func(t *testing.T, s *Server, st *testWorldStore, entered chan<- struct{}, release <-chan struct{}) func() error {
				e, err := s.SpawnEnemyGroup(SpawnEnemyGroupSpec{Name: "slow group", Count: 1, Level: 1})
				if err != nil {
					t.Fatalf("prepare enemy: %v", err)
				}
				st.preDelete = func(ctx context.Context, id int64) error {
					return gateHook(entered, release)(ctx)
				}
				return func() error {
					if !s.DespawnEnemy(e.ID) {
						return errors.New("despawn failed")
					}
					return nil
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := NewServerWorld(WorldSpec{ID: 5, Name: "io-lock", Seed: 20260909, WW: WorldW, WH: WorldH})
			s.DebugFlattenWorld()
			s.Join("fp", "guest")
			s.ioTimeout = 2 * time.Second
			st := newTestWorldStore(5)
			s.AttachWorldStore(st, 5)

			entered := make(chan struct{}, 1)
			release := make(chan struct{})
			run := tc.setup(t, s, st, entered, release)

			resCh := make(chan error, 1)
			go func() { resCh <- run() }()
			waitChan(t, tc.name+" enters store", 2*time.Second, entered)

			// While the fake store blocks, unrelated playersMu users must
			// still complete promptly: the lock is not held across I/O.
			probe := make(chan struct{})
			go func() {
				s.State("fp")
				s.WorldSummary("")
				s.Objects()
				close(probe)
			}()
			waitChan(t, tc.name+" playersMu free during I/O", 750*time.Millisecond, probe)

			close(release)
			select {
			case err := <-resCh:
				if err != nil {
					t.Fatalf("%s failed after release: %v", tc.name, err)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("%s did not return after release", tc.name)
			}
		})
	}
}

func TestAuthoringStoreTimeoutReturnsPromptly(t *testing.T) {
	s := NewServerWorld(WorldSpec{ID: 6, Name: "io-timeout", Seed: 20260909, WW: WorldW, WH: WorldH})
	s.DebugFlattenWorld()
	s.Join("fp", "guest")
	s.ioTimeout = 40 * time.Millisecond
	st := newTestWorldStore(6)
	st.preUpsert = func(ctx context.Context, o *storage.WorldObject) error {
		<-ctx.Done()
		return ctx.Err()
	}
	s.AttachWorldStore(st, 6)

	start := time.Now()
	_, err := s.PlaceObject(ObjectSpec{
		Kind: storage.ObjectEnemyGroup, Name: "never lands",
		Data: json.RawMessage(`{"count":1,"level":1}`),
	})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("timed-out store I/O must return an error")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("store timeout should surface context deadline, got %v", err)
	}
	if elapsed > time.Second {
		t.Fatalf("store timeout took too long to return: %s", elapsed)
	}
	if got := len(s.Objects()); got != 0 {
		t.Fatalf("failed placement mutated live objects: %d", got)
	}
	if _, ok := s.State("fp"); !ok {
		t.Fatal("player state inaccessible after timed-out tool I/O")
	}
}

func TestNarrReadOffPlayersMuAndSeeds(t *testing.T) {
	s, p, tc := enterTalkTown(t)
	s.ioTimeout = 2 * time.Second
	narr := newTestNarrStore()
	readEntered := make(chan struct{}, 1)
	readRelease := make(chan struct{})
	narr.preRead = func(ctx context.Context) error {
		return gateHook(readEntered, readRelease)(ctx)
	}
	s.AttachNarrStore(narr)

	idx := -1
	for i := range tc.Dots {
		if tc.Dots[i].Name == "Rosie" {
			idx = i
		}
	}
	if idx < 0 {
		t.Fatal("Rosie missing from town")
	}
	s.playersMu.Lock()
	s.openTalk(p, tc, idx)
	s.playersMu.Unlock()

	waitChan(t, "narration read enters store", 2*time.Second, readEntered)
	probe := make(chan struct{})
	go func() {
		s.State("fp")
		s.Command("fp", "noop", 0)
		close(probe)
	}()
	waitChan(t, "playersMu free during narration read", 750*time.Millisecond, probe)
	close(readRelease)
	waitNarrIdle(t, s, narr)

	key := narrKey(s.worldID(), 7, "Rosie")
	if narr.putCount() != 1 || !narr.hasDoc(key) {
		t.Fatalf("authored convo should seed once: puts=%d hasDoc=%v", narr.putCount(), narr.hasDoc(key))
	}
}

func TestNarrSeedOffPlayersMuAndSerialized(t *testing.T) {
	s, _, tc := enterTalkTown(t)
	s.ioTimeout = 2 * time.Second
	for _, fp := range []string{"fp2", "fp3"} {
		s.Join(fp, "guest")
	}
	s.playersMu.Lock()
	for _, fp := range []string{"fp2", "fp3"} {
		s.enterTown(s.players[fp], 7)
	}
	s.playersMu.Unlock()

	narr := newTestNarrStore()
	putEntered := make(chan struct{}, 1)
	putRelease := make(chan struct{})
	narr.prePut = func(ctx context.Context) error {
		return gateHook(putEntered, putRelease)(ctx)
	}
	s.AttachNarrStore(narr)

	idx := -1
	for i := range tc.Dots {
		if tc.Dots[i].Name == "Rosie" {
			idx = i
		}
	}
	if idx < 0 {
		t.Fatal("Rosie missing from town")
	}
	// Open the same conversation for three players under one lock: one
	// refresh runs, the others join as waiters.
	s.playersMu.Lock()
	for _, fp := range []string{"fp", "fp2", "fp3"} {
		s.openTalk(s.players[fp], tc, idx)
	}
	s.playersMu.Unlock()

	waitChan(t, "narration seed Put enters store", 2*time.Second, putEntered)
	probe := make(chan struct{})
	go func() {
		s.State("fp")
		s.WorldSummary("")
		close(probe)
	}()
	waitChan(t, "playersMu free during narration seed", 750*time.Millisecond, probe)
	close(putRelease)
	waitNarrIdle(t, s, narr)

	if got := narr.putCount(); got != 1 {
		t.Fatalf("concurrent opens must seed once, got %d commits", got)
	}
	key := narrKey(s.worldID(), 7, "Rosie")
	if !narr.hasDoc(key) {
		t.Fatal("seed commit missing")
	}
	// Waiters hydrate from the single refresh result.
	for _, fp := range []string{"fp", "fp2", "fp3"} {
		s.playersMu.Lock()
		talk := s.talks[fp]
		s.playersMu.Unlock()
		if talk == nil {
			t.Fatalf("%s: talk missing after seed", fp)
		}
	}
}

func TestNarrTransientReadErrorDoesNotSeed(t *testing.T) {
	s, p, tc := enterTalkTown(t)
	s.ioTimeout = 500 * time.Millisecond
	narr := newTestNarrStore()
	narr.readErr = errors.New("storage temporarily unavailable")
	s.AttachNarrStore(narr)

	idx := -1
	for i := range tc.Dots {
		if tc.Dots[i].Name == "Rosie" {
			idx = i
		}
	}
	if idx < 0 {
		t.Fatal("Rosie missing from town")
	}
	s.playersMu.Lock()
	s.openTalk(p, tc, idx)
	s.playersMu.Unlock()
	waitNarrIdle(t, s, narr)

	if got := narr.putCount(); got != 0 {
		t.Fatalf("transient read error must not seed over narration, got %d commits", got)
	}
	key := narrKey(s.worldID(), 7, "Rosie")
	if narr.hasDoc(key) {
		t.Fatal("transient read error wrote a narration seed")
	}
	s.playersMu.Lock()
	talk := s.talks["fp"]
	var lines []TalkLine
	if talk != nil {
		lines = append(lines, talk.Lines...)
	}
	s.playersMu.Unlock()
	if len(lines) == 0 || lines[0].Text != "the lamps died at the crossroads three nights back" {
		t.Fatalf("fallback authored lines missing after read error: %+v", lines)
	}
}

func TestNarrHidesStoreReplacementWhileRefreshInFlight(t *testing.T) {
	s, p, tc := enterTalkTown(t)
	s.ioTimeout = 2 * time.Second
	oldStore := newTestNarrStore()
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	oldStore.preRead = func(ctx context.Context) error {
		return gateHook(entered, release)(ctx)
	}
	oldStore.mu.Lock()
	oldStore.docs[narrKey(s.worldID(), 7, "Rosie")] = `{"lines":[{"text":"stale store line"}]}`
	oldStore.mu.Unlock()
	s.AttachNarrStore(oldStore)

	idx := -1
	for i := range tc.Dots {
		if tc.Dots[i].Name == "Rosie" {
			idx = i
		}
	}
	s.playersMu.Lock()
	s.openTalk(p, tc, idx)
	s.playersMu.Unlock()
	waitChan(t, "old store read entered", 2*time.Second, entered)

	// Swap stores while the old refresh is blocked.
	newStore := newTestNarrStore()
	s.AttachNarrStore(newStore)
	close(release)
	// The old in-flight result must be discarded for the replaced store.
	waitCondition(t, "old refresh finished", 2*time.Second, func() bool {
		return oldStore.activeCount() == 0
	})
	key := narrKey(s.worldID(), 7, "Rosie")
	s.playersMu.Lock()
	stale := append([]TalkLine(nil), s.narrCache[key]...)
	s.playersMu.Unlock()
	if len(stale) != 0 && stale[0].Text == "stale store line" {
		t.Fatalf("result from replaced narration store leaked into cache: %+v", stale)
	}

	// A fresh openTalk against the new store populates the cache from it.
	s.playersMu.Lock()
	s.openTalk(p, tc, idx)
	s.playersMu.Unlock()
	waitCondition(t, "new store refresh populates cache", 2*time.Second, func() bool {
		s.playersMu.Lock()
		defer s.playersMu.Unlock()
		return len(s.narrCache[key]) > 0
	})
	waitNarrIdle(t, s, oldStore, newStore)
	s.playersMu.Lock()
	cached := append([]TalkLine(nil), s.narrCache[key]...)
	s.playersMu.Unlock()
	if len(cached) > 0 && cached[0].Text == "stale store line" {
		t.Fatalf("result from replaced narration store leaked into cache: %+v", cached)
	}
}

// --- Broadcast / session locking ---------------------------------------------

func TestBroadcastBlockedWriterDoesNotBlockAttachDetach(t *testing.T) {
	s := newTestServer(t)
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	slow := &testSession{
		id: "slow",
		writeFn: func(p []byte) (int, error) {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release
			return len(p), nil
		},
	}
	s.Attach(slow)

	bcastDone := make(chan struct{})
	go func() {
		s.Broadcast([]byte("hello"))
		close(bcastDone)
	}()
	waitChan(t, "broadcast enters slow writer", 2*time.Second, entered)

	opsDone := make(chan struct{})
	go func() {
		tmp := &testSession{id: "tmp"}
		s.Attach(tmp)
		s.Detach(tmp)
		close(opsDone)
	}()
	waitChan(t, "Attach/Detach while broadcast blocked", 750*time.Millisecond, opsDone)

	close(release)
	waitChan(t, "broadcast completes", 2*time.Second, bcastDone)
}

func TestDetachKeepsNewerSessionWithSameID(t *testing.T) {
	s := newTestServer(t)
	oldSess := &testSession{id: "dup"}
	newSess := &testSession{id: "dup"}
	s.Attach(oldSess)
	s.Attach(newSess)
	s.Detach(oldSess) // must not evict newSess
	s.Broadcast([]byte("ping"))
	if got := newSess.writeCount(); got != 1 {
		t.Fatalf("newer session with same ID was evicted: writes=%d", got)
	}
	if got := oldSess.writeCount(); got != 0 {
		t.Fatalf("detached stale session received broadcast: writes=%d", got)
	}
}

// --- regenWorld / resize ------------------------------------------------------

func TestResizeClearsInvalidFights(t *testing.T) {
	s := NewServerWorld(WorldSpec{Name: "resize fights", Seed: 20260909, WW: WorldW, WH: WorldH})
	s.DebugFlattenWorld()
	s.Join("fp", "guest")
	s.playersMu.Lock()
	w := s.state
	dead, _ := w.spawnEnemyAt("dead group", 1, 1, w.spawnX+1, w.spawnY)
	dead.HP = 0
	w.fights["fp"] = &Fight{EnemyID: dead.ID, Name: dead.Name, PlayerHP: 12, PlayerMaxHP: 12}
	w.fights["missing"] = &Fight{EnemyID: 999999, Name: "ghost", PlayerHP: 12, PlayerMaxHP: 12}
	w.fights["nil"] = nil
	s.playersMu.Unlock()

	res := lockTimeout(t, "Resize with invalid fights", func() Result {
		return s.Resize("fp", WorldW+6, WorldH+2)
	})
	if res.World.W <= WorldW || res.World.H <= WorldH {
		t.Fatalf("resize did not grow world: got %dx%d want larger than %dx%d",
			res.World.W, res.World.H, WorldW, WorldH)
	}
	s.playersMu.Lock()
	defer s.playersMu.Unlock()
	if len(s.state.fights) != 0 {
		t.Fatalf("invalid fights survived resize: %+v", s.state.fights)
	}
}

func TestConcurrentResizeAndReads(t *testing.T) {
	s := NewServerWorld(WorldSpec{Name: "resize race", Seed: 20260909, WW: WorldW, WH: WorldH})
	s.DebugFlattenWorld()
	s.Join("fp", "guest")
	s.ioTimeout = time.Second

	start := make(chan struct{})
	done := make(chan struct{})
	go func() {
		var wg sync.WaitGroup
		for g := 0; g < 6; g++ {
			g := g
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				for i := 0; i < 8; i++ {
					switch g % 3 {
					case 0:
						_ = s.Resize("fp", WorldW+4+g*4, WorldH+g*2)
					case 1:
						_ = s.WorldView("fp")
						_ = s.Command("fp", "noop", 0)
						_ = s.WorldSummary("fp")
					default:
						_, _ = s.PlaceObject(ObjectSpec{
							Kind: storage.ObjectMerchant, Name: fmt.Sprintf("peddler %d-%d", g, i),
						})
						_ = s.Objects()
					}
				}
			}()
		}
		wg.Wait()
		close(done)
	}()
	close(start)
	waitChan(t, "concurrent resize/read loop", 10*time.Second, done)
}

// --- concurrent mixed workload ------------------------------------------------

func TestConcurrentGameOperationsNoDeadlockOrRace(t *testing.T) {
	s := NewServerWorld(WorldSpec{ID: 7, Name: "race-world", Seed: 20260909, WW: WorldW, WH: WorldH})
	s.DebugFlattenWorld()
	s.ioTimeout = 2 * time.Second
	st := newTestWorldStore(7)
	st.delay = 200 * time.Microsecond
	s.AttachWorldStore(st, 7)
	narr := newTestNarrStore()
	s.AttachNarrStore(narr)

	sum := s.WorldSummary("")
	vx, vy := sum.SpawnX+4, sum.SpawnY
	payload := json.RawMessage(`{"npcs":[{"type":"villager","name":"Rosie","x":2,"y":2,"convo":[{"text":"the lamps are out"},{"text":"mind the dark"}]}]}`)
	village, err := s.PlaceObject(ObjectSpec{
		Kind: storage.ObjectVillage, Name: "racehold", Radius: 4,
		X: &vx, Y: &vy, Data: payload,
	})
	if err != nil {
		t.Fatalf("place village: %v", err)
	}
	tc := s.DebugTown(village.ID)
	if tc == nil {
		t.Fatal("village did not build")
	}
	dx, dy := -1, 0
	var adjX, adjY int
	found := false
	for _, d := range [][2]int{{-1, 0}, {1, 0}, {0, -1}, {0, 1}} {
		x, y := tc.Dots[0].X+d[0], tc.Dots[0].Y+d[1]
		if townWalkable(tc, x, y) {
			adjX, adjY, dx, dy, found = x, y, -d[0], -d[1], true
			break
		}
	}
	if !found {
		t.Fatal("no walkable tile next to town NPC")
	}

	var players []string
	for i := 0; i < 4; i++ {
		fp := fmt.Sprintf("p%d", i)
		players = append(players, fp)
		s.Join(fp, "guest")
	}
	s.playersMu.Lock()
	for _, fp := range players {
		p := s.players[fp]
		p.townRef = &townRef{TownID: village.ID, ReturnX: sum.SpawnX, ReturnY: sum.SpawnY}
		p.X, p.Y = adjX, adjY
		p.lastSeen = time.Now()
	}
	s.playersMu.Unlock()

	start := make(chan struct{})
	done := make(chan struct{})
	go func() {
		var wg sync.WaitGroup
		// Authoring goroutines: concurrent PlaceObject/RemoveObject plus
		// occasional village churn so replay/cleanup paths run under load.
		for g := 0; g < 2; g++ {
			g := g
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				for i := 0; i < 8; i++ {
					obj, err := s.PlaceObject(ObjectSpec{
						Kind: storage.ObjectEnemyGroup,
						Name: fmt.Sprintf("race band %d-%d", g, i),
						Data: json.RawMessage(`{"count":1,"level":1}`),
					})
					if err == nil {
						_ = s.RemoveObject(obj.ID)
					}
					_, _ = s.SpawnEnemyGroup(SpawnEnemyGroupSpec{
						Name: fmt.Sprintf("wander %d-%d", g, i), Count: 1, Level: 1,
					})
				}
			}()
		}
		// Player goroutines: move/interact/command including talk bumps.
		for _, fp := range players {
			fp := fp
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				for i := 0; i < 18; i++ {
					switch i % 6 {
					case 0:
						_, _ = s.Move(fp, dx, dy)
					case 1:
						_ = s.Interact(fp, 1, 0)
					case 2:
						_ = s.Interact(fp, -1, 0)
					case 3:
						_ = s.Command(fp, "noop", 0)
					case 4:
						_ = s.Command(fp, "talk-advance", 0)
					default:
						_ = s.Command(fp, "talk-close", 0)
					}
				}
			}()
		}
		wg.Wait()
		close(done)
	}()
	close(start)
	waitChan(t, "concurrent game operations", 15*time.Second, done)
	waitNarrIdle(t, s, narr)
}

// --- narration attach concurrency --------------------------------------------

func TestAttachNarrStoreConcurrentWithTalkRace(t *testing.T) {
	s, p, tc := enterTalkTown(t)
	s.ioTimeout = 100 * time.Millisecond
	narrA := newTestNarrStore()
	narrB := newTestNarrStore()
	idx := -1
	for i := range tc.Dots {
		if tc.Dots[i].Name == "Rosie" {
			idx = i
		}
	}
	if idx < 0 {
		t.Fatal("Rosie missing")
	}

	start := make(chan struct{})
	done := make(chan struct{})
	go func() {
		var wg sync.WaitGroup
		for g := 0; g < 3; g++ {
			g := g
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				for i := 0; i < 15; i++ {
					if (g+i)%2 == 0 {
						s.AttachNarrStore(narrA)
					} else {
						s.AttachNarrStore(narrB)
					}
				}
			}()
		}
		for g := 0; g < 3; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				for i := 0; i < 15; i++ {
					s.playersMu.Lock()
					s.openTalk(p, tc, idx)
					s.playersMu.Unlock()
				}
			}()
		}
		wg.Wait()
		close(done)
	}()
	close(start)
	waitChan(t, "concurrent AttachNarrStore/openTalk", 10*time.Second, done)
	// Let any in-flight refreshes finish against the short timeout.
	waitNarrIdle(t, s, narrA, narrB)
}
