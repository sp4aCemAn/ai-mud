package game

import (
	"fmt"
	"math/rand"
	"sync"
	"testing"
	"time"
)

// flatten (defined in debug.go) normalizes the world for tests.

func TestJoinIdempotentPerFingerprint(t *testing.T) {
	s := newTestServer(t)
	flatten(s)

	p1 := s.Join("SHA256:abc", "guest")
	p2 := s.Join("SHA256:abc", "guest")
	if p1.X != p2.X || p1.Y != p2.Y || p1.Level != p2.Level {
		t.Fatalf("same fingerprint should resolve to same player: %+v vs %+v", p1, p2)
	}
	if p1.X != WorldW/2 || p1.Y != WorldH/2 {
		t.Fatalf("new player should spawn at the region spawn, got (%d,%d)", p1.X, p1.Y)
	}
	if p1.HP != p1.MaxHP || p1.Mana != p1.MaxMana || p1.Level != 1 {
		t.Fatalf("starting stats wrong: %+v", p1)
	}
}

func TestMoveExploresPastOldBounds(t *testing.T) {
	s := newTestServer(t)
	flatten(s)
	s.Join("fp", "guest")

	// the infinite plane: walking past the old rect grows the world,
	// the player never clamps
	for i := 0; i < WorldW+10; i++ {
		if _, ok := s.Move("fp", 1, 0); !ok {
			t.Fatal("move on known player should succeed")
		}
	}
	p, _ := s.State("fp")
	if p.X < 69 {
		t.Fatalf("east roam failed: X=%d (50 steps from spawn 20)", p.X)
	}
	for i := 0; i < WorldH+10; i++ {
		s.Move("fp", 0, -1)
	}
	p, _ = s.State("fp")
	if p.Y >= 6 {
		t.Fatalf("north roam failed: Y=%d", p.Y)
	}
	// and the served rect must have swallowed the new chunk span
	if s.state.ww <= WorldW {
		t.Fatalf("world did not grow: %dx%d", s.state.ww, s.state.wh)
	}
}

func TestMoveUnknownPlayer(t *testing.T) {
	s := newTestServer(t)
	if _, ok := s.Move("nobody", 1, 0); ok {
		t.Fatal("moving an unknown player should fail")
	}
	if _, ok := s.State("nobody"); ok {
		t.Fatal("state of unknown player should fail")
	}
}

func TestStaleReaper(t *testing.T) {
	s := newTestServer(t)
	s.Join("gone", "old")
	s.Join("here", "fresh")

	// age only the first player past the stale window
	s.playersMu.Lock()
	s.players["gone"].lastSeen = time.Now().Add(-staleAfter - time.Second)
	s.playersMu.Unlock()

	s.reapStale(time.Now())

	if _, ok := s.State("gone"); ok {
		t.Fatal("stale player should be reaped")
	}
	if _, ok := s.State("here"); !ok {
		t.Fatal("fresh player should survive the reaper")
	}
}

func TestLeave(t *testing.T) {
	s := newTestServer(t)
	s.Join("fp", "guest")
	s.Leave("fp")
	if _, ok := s.State("fp"); ok {
		t.Fatal("player should be gone after Leave")
	}
}

// --- WP-12 player state safety, session lifecycle, input bounds ---------------

func TestCopyPlayerDeepCopiesMutableFields(t *testing.T) {
	orig := &Player{
		Fingerprint: "fp",
		Name:        "bounder",
		Inventory:   map[string]int{"potion": 1},
		quests:      []Quest{{Title: "lamps", Have: 1, Need: 2}},
		townRef:     &townRef{TownID: 7, ReturnX: 3, ReturnY: 4},
	}
	c := copyPlayer(orig)
	c.Inventory["potion"] = 99
	c.Inventory["new"] = 1
	c.quests[0].Have = 9
	c.quests[0].Title = "changed"
	c.quests = append(c.quests, Quest{Title: "extra"})
	c.townRef.TownID = 99
	c.townRef.ReturnX = 42

	if orig.Inventory["potion"] != 1 || len(orig.Inventory) != 1 {
		t.Fatalf("Inventory aliased server state: %+v", orig.Inventory)
	}
	if len(orig.quests) != 1 || orig.quests[0].Have != 1 || orig.quests[0].Title != "lamps" {
		t.Fatalf("quests aliased server state: %+v", orig.quests)
	}
	if orig.townRef == nil || orig.townRef.TownID != 7 || orig.townRef.ReturnX != 3 || orig.townRef.ReturnY != 4 {
		t.Fatalf("townRef aliased server state: %+v", orig.townRef)
	}

	// nil mutable fields stay nil and don't crash the copier
	empty := copyPlayer(&Player{Fingerprint: "p"})
	if empty.Inventory != nil || empty.quests != nil || empty.townRef != nil {
		t.Fatalf("nil fields changed by copyPlayer: %+v", empty)
	}
}

// seedPlayerStateForTest fills every per-player side table so cleanup
// paths (Leave/reap/respawn/takeover) can be asserted exhaustively.
func seedPlayerStateForTest(t *testing.T, s *Server, fp string) {
	t.Helper()
	s.playersMu.Lock()
	defer s.playersMu.Unlock()
	if s.talks == nil {
		s.talks = make(map[string]*Talk)
	}
	if s.stays == nil {
		s.stays = make(map[string]*Stay)
	}
	if s.stayOffers == nil {
		s.stayOffers = make(map[string]*Stay)
	}
	if s.storeOf == nil {
		s.storeOf = make(map[string]string)
	}
	if s.state.fights == nil {
		s.state.fights = make(map[string]*Fight)
	}
	if s.state.lastEvents == nil {
		s.state.lastEvents = make(map[string][]string)
	}
	if p := s.players[fp]; p != nil {
		p.townRef = &townRef{TownID: 7, ReturnX: 1, ReturnY: 2}
	}
	s.talks[fp] = &Talk{Name: "ghost", Lines: []TalkLine{{Text: "boo"}}}
	s.stays[fp] = &Stay{TownName: "inn", Lines: []string{"rest"}}
	s.stayOffers[fp] = &Stay{TownName: "inn", Offer: true}
	s.storeOf[fp] = "store:test"
	if _, exists := s.state.fights[fp]; !exists {
		s.state.fights[fp] = &Fight{EnemyID: 1, Name: "ghost"}
	}
	s.state.lastEvents[fp] = []string{"old line"}
}

func assertPlayerStateGone(t *testing.T, s *Server, fp string) {
	t.Helper()
	s.playersMu.Lock()
	defer s.playersMu.Unlock()
	if _, ok := s.players[fp]; ok {
		t.Fatalf("players[%q] survived cleanup", fp)
	}
	if _, ok := s.state.fights[fp]; ok {
		t.Fatalf("fights[%q] survived cleanup", fp)
	}
	if _, ok := s.state.lastEvents[fp]; ok {
		t.Fatalf("lastEvents[%q] survived cleanup", fp)
	}
	if _, ok := s.talks[fp]; ok {
		t.Fatalf("talks[%q] survived cleanup", fp)
	}
	if _, ok := s.stays[fp]; ok {
		t.Fatalf("stays[%q] survived cleanup", fp)
	}
	if _, ok := s.stayOffers[fp]; ok {
		t.Fatalf("stayOffers[%q] survived cleanup", fp)
	}
	if _, ok := s.storeOf[fp]; ok {
		t.Fatalf("storeOf[%q] survived cleanup", fp)
	}
}

func TestLeaveCleansAllPerPlayerState(t *testing.T) {
	s := newTestServer(t)
	flatten(s)
	s.Join("fp", "guest")
	s.Join("keep", "guest")
	s.playersMu.Lock()
	p := s.players["fp"]
	s.playersMu.Unlock()
	seedPlayerStateForTest(t, s, "fp")

	s.Leave("fp")

	if p == nil || p.townRef != nil {
		t.Fatalf("left player's townRef not cleared: %+v", p)
	}
	assertPlayerStateGone(t, s, "fp")
	if _, ok := s.State("keep"); !ok {
		t.Fatal("Leave removed an unrelated player")
	}
}

func TestReapStaleCleansAllPerPlayerState(t *testing.T) {
	s := newTestServer(t)
	flatten(s)
	s.Join("stale", "old")
	s.Join("fresh", "new")
	seedPlayerStateForTest(t, s, "stale")

	s.playersMu.Lock()
	p := s.players["stale"]
	p.lastSeen = time.Now().Add(-staleAfter - time.Second)
	s.playersMu.Unlock()

	s.reapStale(time.Now())

	if p.townRef != nil {
		t.Fatalf("reaped player's townRef not cleared: %+v", p)
	}
	assertPlayerStateGone(t, s, "stale")
	if _, ok := s.State("fresh"); !ok {
		t.Fatal("reaper dropped a fresh player")
	}
}

func TestCommandRefreshesLastSeen(t *testing.T) {
	cases := []struct {
		name string
		call func(s *Server)
	}{
		{"noop", func(s *Server) { _ = s.Command("fp", "noop", 0) }},
		{"failed buy", func(s *Server) { _ = s.Command("fp", "buy", 99) }},
		{"invalid interact", func(s *Server) { _ = s.Interact("fp", 100, 0) }},
		{"invalid move", func(s *Server) { _, _ = s.Move("fp", 0, 0) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestServer(t)
			flatten(s)
			s.Join("fp", "guest")
			s.playersMu.Lock()
			s.players["fp"].lastSeen = time.Now().Add(-staleAfter - time.Second)
			s.playersMu.Unlock()

			tc.call(s)
			s.reapStale(time.Now())

			if _, ok := s.State("fp"); !ok {
				t.Fatalf("player reaped despite active %s interaction", tc.name)
			}
		})
	}
}

func TestRespawnCleansOverlaysAndTownRef(t *testing.T) {
	s := newTestServer(t)
	flatten(s)
	s.playersMu.Lock()
	s.state.rnd = rand.New(rand.NewSource(3))
	w := s.state
	e := &Enemy{ID: 77, Name: "cruel choir", X: w.spawnX + 1, Y: w.spawnY,
		Count: 4, HP: 1_000_000, MaxHP: 1_000_000, Level: 9}
	w.enemies[e.ID] = e
	s.playersMu.Unlock()
	s.Join("fp", "guest")

	if _, ok := s.Move("fp", 1, 0); !ok {
		t.Fatal("move onto enemy failed")
	}
	if res := s.Command("fp", "noop", 0); res.Fight == nil {
		t.Fatal("fight did not open")
	}
	seedPlayerStateForTest(t, s, "fp")
	s.playersMu.Lock()
	p := s.players["fp"]
	p.HP = 1 // one answering blow kills
	s.playersMu.Unlock()

	res := s.Command("fp", "attack", 0)
	if res.Fight != nil {
		t.Fatalf("death must clear the fight: %+v", res.Fight)
	}
	if res.Player.X != WorldW/2 || res.Player.Y != WorldH/2 {
		t.Fatalf("death should respawn at spawn, got (%d,%d)", res.Player.X, res.Player.Y)
	}
	if res.Player.townRef != nil {
		t.Fatalf("returned player still has townRef: %+v", res.Player.townRef)
	}
	if p.townRef != nil {
		t.Fatalf("live player still has townRef: %+v", p.townRef)
	}
	s.playersMu.Lock()
	_, fightOpen := s.state.fights["fp"]
	_, talkOpen := s.talks["fp"]
	_, stayOpen := s.stays["fp"]
	_, offerOpen := s.stayOffers["fp"]
	_, storeOpen := s.storeOf["fp"]
	s.playersMu.Unlock()
	if fightOpen || talkOpen || stayOpen || offerOpen || storeOpen {
		t.Fatalf("respawn left overlays: fight=%v talk=%v stay=%v offer=%v store=%v",
			fightOpen, talkOpen, stayOpen, offerOpen, storeOpen)
	}
}

func TestJoinTakeoverCleansSessionState(t *testing.T) {
	s := newTestServer(t)
	flatten(s)
	s.Join("fp", "guest")
	seedPlayerStateForTest(t, s, "fp")
	s.playersMu.Lock()
	s.players["fp"].X, s.players["fp"].Y = 3, 4
	s.playersMu.Unlock()

	p := s.Join("fp", "guest")
	if p.townRef != nil {
		t.Fatalf("takeover left townRef on player: %+v", p.townRef)
	}
	if p.X != 1 || p.Y != 2 {
		t.Fatalf("takeover did not restore world anchor from townRef: (%d,%d)", p.X, p.Y)
	}
	s.playersMu.Lock()
	_, fightOpen := s.state.fights["fp"]
	_, eventsLeft := s.state.lastEvents["fp"]
	_, talkOpen := s.talks["fp"]
	_, stayOpen := s.stays["fp"]
	_, offerOpen := s.stayOffers["fp"]
	_, storeOpen := s.storeOf["fp"]
	s.playersMu.Unlock()
	if fightOpen || eventsLeft || talkOpen || stayOpen || offerOpen || storeOpen {
		t.Fatalf("takeover left stale session state: fight=%v events=%v talk=%v stay=%v offer=%v store=%v",
			fightOpen, eventsLeft, talkOpen, stayOpen, offerOpen, storeOpen)
	}
}

func TestResultReturnsIndependentCopies(t *testing.T) {
	t.Run("player inventory and quests", func(t *testing.T) {
		s := newTestServer(t)
		flatten(s)
		s.Join("fp", "guest")
		s.playersMu.Lock()
		p := s.players["fp"]
		p.Inventory["potion"] = 2
		s.grantQuest(p, &QuestSpec{Title: "lamps", Objective: "kill", Target: "wights",
			Count: 2, RewardCoins: 5, RewardXP: 6})
		s.playersMu.Unlock()

		r := s.Command("fp", "noop", 0)
		if len(r.Quests) != 1 {
			t.Fatalf("noop Result missing quests: %+v", r.Quests)
		}
		if len(r.Player.quests) != 1 {
			t.Fatalf("Result.Player missing quests: %+v", r.Player.quests)
		}
		r.Quests[0].Have = 9
		r.Quests[0].Title = "hacked"
		r.Player.quests[0].Have = 8
		r.Player.Inventory["potion"] = 99
		r.Player.Inventory["new"] = 1

		s.playersMu.Lock()
		live := s.players["fp"]
		have := live.quests[0].Have
		title := live.quests[0].Title
		pot := live.Inventory["potion"]
		_, extra := live.Inventory["new"]
		s.playersMu.Unlock()
		if have != 0 || title != "lamps" || pot != 2 || extra {
			t.Fatalf("Result mutation leaked into server state: have=%d title=%q pot=%d extra=%v",
				have, title, pot, extra)
		}
	})

	t.Run("fight", func(t *testing.T) {
		s := newTestServer(t)
		flatten(s)
		s.playersMu.Lock()
		s.state.rnd = rand.New(rand.NewSource(1))
		s.playersMu.Unlock()
		s.Join("fp", "guest")
		s.playersMu.Lock()
		w := s.state
		e := &Enemy{ID: 1, Name: "rust hounds", X: w.spawnX + 1, Y: w.spawnY,
			Count: 2, HP: 10, MaxHP: 20, Level: 1}
		w.enemies[e.ID] = e
		s.playersMu.Unlock()

		r := s.Interact("fp", 1, 0)
		if r.Fight == nil {
			t.Fatal("bump did not open a fight")
		}
		origHP, origName, origPlayerHP := r.Fight.EnemyHP, r.Fight.Name, r.Fight.PlayerHP
		r.Fight.EnemyHP = 999
		r.Fight.Name = "hacked"
		r.Fight.PlayerHP = 999

		s.playersMu.Lock()
		live := w.fights["fp"]
		s.playersMu.Unlock()
		if live == nil || live.EnemyHP != origHP || live.Name != origName || live.PlayerHP != origPlayerHP {
			t.Fatalf("Result.Fight mutation leaked into server state: %+v (orig %d/%q/%d)",
				live, origHP, origName, origPlayerHP)
		}
	})

	t.Run("talk", func(t *testing.T) {
		s := newTestServer(t)
		flatten(s)
		s.Join("fp", "guest")
		s.playersMu.Lock()
		s.talks = map[string]*Talk{
			"fp": {
				TownName: "talkville", Name: "Rosie", Role: "villager",
				Lines: []TalkLine{{
					Text:  "hello",
					Quest: &QuestSpec{Title: "q", Objective: "kill", Target: "wights", Count: 1},
				}},
			},
		}
		s.playersMu.Unlock()

		r := s.Command("fp", "noop", 0)
		if r.Talk == nil || len(r.Talk.Lines) != 1 || r.Talk.Lines[0].Quest == nil {
			t.Fatalf("talk missing from Result: %+v", r.Talk)
		}
		r.Talk.Name = "hacked"
		r.Talk.Lines[0].Text = "hacked"
		r.Talk.Lines[0].Quest.Title = "hacked"

		s.playersMu.Lock()
		live := s.talks["fp"]
		name := live.Name
		text := live.Lines[0].Text
		qTitle := live.Lines[0].Quest.Title
		s.playersMu.Unlock()
		if name != "Rosie" || text != "hello" || qTitle != "q" {
			t.Fatalf("Result.Talk mutation leaked into server state: name=%q text=%q quest=%q",
				name, text, qTitle)
		}
	})

	t.Run("shop", func(t *testing.T) {
		s := newTestServer(t)
		flatten(s)
		s.Join("fp", "guest")
		s.playersMu.Lock()
		p := s.players["fp"]
		s.openStore(p, wanderStoreKey, wanderStore())
		s.playersMu.Unlock()

		r := s.Command("fp", "noop", 0)
		if r.Shop == nil || len(r.Shop.Lines) == 0 {
			t.Fatalf("shop missing from Result: %+v", r.Shop)
		}
		origName, origPrice := r.Shop.Lines[0].Name, r.Shop.Lines[0].Price
		r.Shop.Pitch = "hacked"
		r.Shop.Lines[0].Name = "hacked"
		r.Shop.Lines[0].Price = -1

		s.playersMu.Lock()
		live := s.stores[wanderStoreKey]
		liveName, livePrice := live.Lines[0].Name, live.Lines[0].Price
		mirror := s.activeShopFor(p)
		s.playersMu.Unlock()
		if liveName != origName || livePrice != origPrice {
			t.Fatalf("Result.Shop mutation leaked into shared store: name=%q price=%d (want %q/%d)",
				liveName, livePrice, origName, origPrice)
		}
		if mirror == nil || mirror.Lines[0].Name != origName || mirror.Lines[0].Price != origPrice || mirror.Pitch == "hacked" {
			t.Fatalf("activeShopFor alias leaked: %+v", mirror)
		}
	})

	t.Run("stay", func(t *testing.T) {
		s := newTestServer(t)
		flatten(s)
		s.Join("fp", "guest")
		s.playersMu.Lock()
		s.stays = map[string]*Stay{
			"fp": {TownName: "inn", Keeper: "Dunna", Lines: []string{"stage1", "stage2"}},
		}
		s.playersMu.Unlock()

		r := s.Command("fp", "noop", 0)
		if r.Stay == nil || len(r.Stay.Lines) != 2 {
			t.Fatalf("stay missing from Result: %+v", r.Stay)
		}
		r.Stay.TownName = "hacked"
		r.Stay.Lines[0] = "hacked"

		s.playersMu.Lock()
		live := s.stays["fp"]
		town := live.TownName
		line := live.Lines[0]
		s.playersMu.Unlock()
		if town != "inn" || line != "stage1" {
			t.Fatalf("Result.Stay mutation leaked into server state: town=%q line=%q", town, line)
		}
	})

	t.Run("events and world", func(t *testing.T) {
		s := newTestServer(t)
		flatten(s)
		s.Join("fp", "guest")
		s.playersMu.Lock()
		if s.state.lastEvents == nil {
			s.state.lastEvents = make(map[string][]string)
		}
		s.state.lastEvents["fp"] = []string{"one", "two"}
		tile0 := s.state.tiles[0]
		s.playersMu.Unlock()

		r := s.Command("fp", "noop", 0)
		if len(r.Events) != 2 || len(r.World.Tiles) == 0 {
			t.Fatalf("result missing events/world: events=%v tiles=%d", r.Events, len(r.World.Tiles))
		}
		r.Events[0] = "hacked"
		r.World.Tiles[0] = "hacked"

		s.playersMu.Lock()
		event0 := s.state.lastEvents["fp"][0]
		liveTile0 := s.state.tiles[0]
		s.playersMu.Unlock()
		if event0 != "one" {
			t.Fatalf("Result.Events mutation leaked: %q", event0)
		}
		if liveTile0 != tile0 {
			t.Fatalf("Result.World mutation leaked: %q want %q", liveTile0, tile0)
		}
	})
}

func TestMoveAndInteractRejectInvalidDeltas(t *testing.T) {
	s := newTestServer(t)
	flatten(s)
	start := s.Join("fp", "guest")
	before := s.WorldSummary("")

	bad := [][2]int{
		{100, 0}, {-100, 0}, {0, 100}, {0, -100},
		{1, 1}, {-1, 1}, {2, 0}, {0, 0},
	}
	for _, d := range bad {
		got, ok := s.Move("fp", d[0], d[1])
		if !ok {
			t.Fatalf("Move(%v) on known player returned ok=false", d)
		}
		if got.X != start.X || got.Y != start.Y {
			t.Fatalf("Move(%v) moved player: (%d,%d) want (%d,%d)",
				d, got.X, got.Y, start.X, start.Y)
		}
		r := s.Interact("fp", d[0], d[1])
		if r.Player.X != start.X || r.Player.Y != start.Y {
			t.Fatalf("Interact(%v) moved player: (%d,%d) want (%d,%d)",
				d, r.Player.X, r.Player.Y, start.X, start.Y)
		}
	}

	after := s.WorldSummary("")
	if after.W != before.W || after.H != before.H {
		t.Fatalf("invalid delta grew/changed world: %dx%d → %dx%d",
			before.W, before.H, after.W, after.H)
	}
	got, _ := s.State("fp")
	if got.X != start.X || got.Y != start.Y {
		t.Fatalf("player drifted after rejected deltas: (%d,%d)", got.X, got.Y)
	}
}

func TestCommandRejectsOutOfRangeBuyUseArgs(t *testing.T) {
	s := newTestServer(t)
	flatten(s)
	s.Join("fp", "guest")
	s.playersMu.Lock()
	p := s.players["fp"]
	p.Coins = 50
	p.Inventory["potion"] = 1
	s.playersMu.Unlock()

	for _, arg := range []int{-1, 0, 99, 1 << 30} {
		buy := s.Command("fp", "buy", arg)
		if buy.Player.Coins != 50 {
			t.Fatalf("buy arg %d changed coins: %d", arg, buy.Player.Coins)
		}
		if len(buy.Events) == 0 {
			t.Fatalf("buy arg %d returned no graceful event", arg)
		}
		use := s.Command("fp", "use", arg)
		if use.Player.Coins != 50 {
			t.Fatalf("use arg %d changed coins: %d", arg, use.Player.Coins)
		}
		if use.Player.Inventory["potion"] != 1 || len(use.Player.Inventory) != 1 {
			t.Fatalf("use arg %d changed inventory: %+v", arg, use.Player.Inventory)
		}
		if len(use.Events) == 0 {
			t.Fatalf("use arg %d returned no graceful event", arg)
		}
	}
}

func TestConcurrentPlayerLifecycle(t *testing.T) {
	s := newTestServer(t)
	flatten(s)
	start := make(chan struct{})
	var wg sync.WaitGroup

	for g := 0; g < 4; g++ {
		g := g
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for i := 0; i < 40; i++ {
				fp := fmt.Sprintf("p%d", (g+i)%3)
				switch (g + i) % 8 {
				case 0:
					s.Join(fp, "guest")
				case 1:
					_, _ = s.State(fp)
				case 2:
					_, _ = s.Move(fp, 1, 0)
				case 3:
					_, _ = s.Move(fp, 100, 0)
				case 4:
					_ = s.Interact(fp, -1, 0)
				case 5:
					_ = s.Command(fp, "noop", 0)
				case 6:
					s.Leave(fp)
				case 7:
					s.reapStale(time.Now())
				}
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		for i := 0; i < 30; i++ {
			s.tick(i)
		}
	}()

	close(start)
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("concurrent player lifecycle deadlocked")
	}
}
