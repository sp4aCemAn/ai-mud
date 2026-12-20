package game

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sp4aceman/ai-mud/internal/storage"
)

// lockTimeout runs fn in a goroutine and fails if it blocks past the
// deadline (catches non-reentrant playersMu deadlocks deterministically).
func lockTimeout[T any](t *testing.T, what string, fn func() T) T {
	t.Helper()
	ch := make(chan T, 1)
	go func() { ch <- fn() }()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatalf("%s: timed out (possible playersMu deadlock)", what)
		var zero T
		return zero
	}
}

type lockedMoveResult struct {
	player Player
	ok     bool
}

func TestTownViewUnknownTownFallsBackWithoutDeadlock(t *testing.T) {
	s := NewServerWorld(WorldSpec{Name: "fallback", Seed: 20260909, WW: WorldW, WH: WorldH})
	s.Join("fp", "guest")

	view := lockTimeout(t, "TownView unknown town", func() World {
		return s.TownView("fp", 987654)
	})
	if view.W != WorldW || view.H != WorldH {
		t.Fatalf("unknown town view must fall back to world %dx%d, got %dx%d",
			WorldW, WorldH, view.W, view.H)
	}

	// A player whose townRef still names a removed town must also fall
	// back through WorldView without re-locking playersMu.
	s.playersMu.Lock()
	p := s.players["fp"]
	p.townRef = &townRef{TownID: 987654, ReturnX: p.X, ReturnY: p.Y}
	s.playersMu.Unlock()

	wv := lockTimeout(t, "WorldView vanished town", func() World {
		return s.WorldView("fp")
	})
	if wv.W != WorldW || wv.H != WorldH {
		t.Fatalf("vanished town WorldView must fall back to world %dx%d, got %dx%d",
			WorldW, WorldH, wv.W, wv.H)
	}
}

func TestTownRemovedWhileInsideReturnsPlayerWithoutDeadlock(t *testing.T) {
	s := NewServerWorld(WorldSpec{Name: "vanished town", Seed: 20260909, WW: WorldW, WH: WorldH})
	s.Join("fp", "guest")

	obj, err := s.PlaceObject(ObjectSpec{
		Kind: storage.ObjectVillage, Name: "runtime hold", Radius: 4,
	})
	if err != nil {
		t.Fatalf("place village: %v", err)
	}

	s.playersMu.Lock()
	p := s.players["fp"]
	p.X, p.Y = obj.X-1, obj.Y
	s.playersMu.Unlock()

	// Step onto the door to enter the town.
	entered := lockTimeout(t, "enter runtime village", func() lockedMoveResult {
		p, ok := s.Move("fp", 1, 0)
		return lockedMoveResult{player: p, ok: ok}
	})
	if !entered.ok || entered.player.townRef == nil || entered.player.townRef.TownID != obj.ID {
		t.Fatalf("player should be inside town %d: ok=%v ref=%+v",
			obj.ID, entered.ok, entered.player.townRef)
	}

	// Delete the village row while the player is still inside.
	if err := s.RemoveObject(obj.ID); err != nil {
		t.Fatalf("remove village: %v", err)
	}
	// WP-06 now eagerly frees townRef on removal; re-dangle it here so the
	// lazy inTownInteract defense-in-depth below stays covered.
	s.playersMu.Lock()
	s.players["fp"].townRef = &townRef{TownID: obj.ID, ReturnX: obj.X - 1, ReturnY: obj.Y}
	s.playersMu.Unlock()

	// A locked Result/Command path while townRef dangles must not panic
	// or re-lock; the view falls back to the outside world.
	res := lockTimeout(t, "Command noop after village removal", func() Result {
		return s.Command("fp", "noop", 0)
	})
	if res.World.W != WorldW || res.World.H != WorldH {
		t.Fatalf("command world after removal: got %dx%d want %dx%d",
			res.World.W, res.World.H, WorldW, WorldH)
	}

	// Direct WorldView on the dangling townRef must also fall back.
	wv := lockTimeout(t, "WorldView after village removal", func() World {
		return s.WorldView("fp")
	})
	if wv.W != WorldW || wv.H != WorldH {
		t.Fatalf("world view after removal: got %dx%d want %dx%d", wv.W, wv.H, WorldW, WorldH)
	}

	// Stand up town-bound overlays before stepping: the vanish recovery
	// must clear them along with townRef.
	s.playersMu.Lock()
	if s.talks == nil {
		s.talks = make(map[string]*Talk)
	}
	if s.stayOffers == nil {
		s.stayOffers = make(map[string]*Stay)
	}
	if s.storeOf == nil {
		s.storeOf = make(map[string]string)
	}
	s.talks["fp"] = &Talk{Name: "ghost"}
	s.stayOffers["fp"] = &Stay{Offer: true}
	s.storeOf["fp"] = "town:0:ghost"
	s.playersMu.Unlock()

	// Step through the (now vanished) doorway: return to the world anchor.
	out := lockTimeout(t, "Move out of vanished town", func() lockedMoveResult {
		p, ok := s.Move("fp", -1, 0)
		return lockedMoveResult{player: p, ok: ok}
	})
	if !out.ok {
		t.Fatal("move out of vanished town should succeed")
	}
	if out.player.townRef != nil {
		t.Fatalf("townRef should clear after vanished-town step: %+v", out.player.townRef)
	}
	if out.player.X != obj.X-1 || out.player.Y != obj.Y {
		t.Fatalf("return anchor wrong: (%d,%d) want (%d,%d)",
			out.player.X, out.player.Y, obj.X-1, obj.Y)
	}

	// The recovery emits a player-visible event and clears overlays.
	after := lockTimeout(t, "Command noop after return", func() Result {
		return s.Command("fp", "noop", 0)
	})
	if !strings.Contains(strings.Join(after.Events, "\n"), "vanished") {
		t.Fatalf("expected vanished-town event, got %v", after.Events)
	}
	s.playersMu.Lock()
	_, hasTalk := s.talks["fp"]
	_, hasOffer := s.stayOffers["fp"]
	_, hasStore := s.storeOf["fp"]
	s.playersMu.Unlock()
	if hasTalk || hasOffer || hasStore {
		t.Fatalf("town-bound overlays not cleared: talk=%v offer=%v store=%v",
			hasTalk, hasOffer, hasStore)
	}
}

func TestFightStaleAfterEnemyRemovedClearsFight(t *testing.T) {
	cases := []struct {
		name  string
		setup func(s *Server, fp string)
	}{
		{
			name: "missing enemy",
			setup: func(s *Server, fp string) {
				s.playersMu.Lock()
				defer s.playersMu.Unlock()
				s.state.fights[fp] = &Fight{EnemyID: 424242, Name: "wights", PlayerHP: 12, PlayerMaxHP: 12}
			},
		},
		{
			name: "dead enemy",
			setup: func(s *Server, fp string) {
				s.playersMu.Lock()
				defer s.playersMu.Unlock()
				w := s.state
				e, _ := w.spawnEnemyAt("wights", 2, 1, w.spawnX, w.spawnY)
				e.HP = 0
				w.fights[fp] = &Fight{EnemyID: e.ID, Name: e.Name, PlayerHP: 12, PlayerMaxHP: 12}
			},
		},
		{
			name: "nil fight record",
			setup: func(s *Server, fp string) {
				s.playersMu.Lock()
				defer s.playersMu.Unlock()
				s.state.fights[fp] = nil
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := NewServerWorld(WorldSpec{Name: "stale fight", Seed: 20260909, WW: WorldW, WH: WorldH})
			s.Join("fp", "guest")
			tc.setup(s, "fp")

			res := lockTimeout(t, "Command attack with stale fight", func() Result {
				return s.Command("fp", "attack", 0)
			})
			if res.Fight != nil {
				t.Fatalf("stale fight should end: %+v", res.Fight)
			}
			if len(res.Events) == 0 {
				t.Fatal("stale fight should return a clean event")
			}
			joined := strings.Join(res.Events, "\n")
			if !strings.Contains(joined, "gone") && !strings.Contains(joined, "nothing hostile") {
				t.Fatalf("unexpected stale fight event: %v", res.Events)
			}

			s.playersMu.Lock()
			_, open := s.state.fights["fp"]
			s.playersMu.Unlock()
			if open {
				t.Fatal("stale fight record must be removed")
			}
		})
	}
}

func TestLockClearFightHelpers(t *testing.T) {
	s := NewServerWorld(WorldSpec{Name: "clear fights", Seed: 20260909, WW: WorldW, WH: WorldH})
	s.playersMu.Lock()
	defer s.playersMu.Unlock()
	w := s.state

	w.fights["a"] = &Fight{EnemyID: 1, Name: "a"}
	w.fights["b"] = &Fight{EnemyID: 2, Name: "b"}
	w.fights["c"] = &Fight{EnemyID: 1, Name: "c"}
	w.fights["nil"] = nil

	s.clearFightsForEnemyLocked(1)
	if len(w.fights) != 1 || w.fights["b"] == nil {
		t.Fatalf("clearFightsForEnemyLocked(1): got %+v", w.fights)
	}

	w.fights["d"] = &Fight{EnemyID: 2, Name: "d"}
	w.fights["e"] = &Fight{EnemyID: 3, Name: "e"}
	s.clearFightsForEnemyLocked(999)
	if len(w.fights) != 3 {
		t.Fatalf("clearFightsForEnemyLocked(999) removed unrelated fights: %+v", w.fights)
	}

	s.clearFightsLocked()
	if len(w.fights) != 0 {
		t.Fatalf("clearFightsLocked left fights: %+v", w.fights)
	}

	w.fights = nil
	s.clearFightsLocked()
	if len(w.fights) != 0 {
		t.Fatalf("clearFightsLocked on nil map: %+v", w.fights)
	}
}

func TestLockTownViewsConcurrentRace(t *testing.T) {
	s := NewServerWorld(WorldSpec{Name: "view race", Seed: 20260909, WW: WorldW, WH: WorldH})
	s.Join("a", "guest")
	s.Join("b", "guest")
	s.registerTown(gateTownRow(t, 7, "ashfen", 50, 20))
	s.playersMu.Lock()
	s.enterTown(s.players["a"], 7)
	s.playersMu.Unlock()

	done := make(chan struct{})
	go func() {
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for j := 0; j < 25; j++ {
					_ = s.WorldView("a")
					_ = s.TownView("a", 7)
					_ = s.TownView("a", 99999)
					_ = s.Command("b", "noop", 0)
					_ = s.Command("a", "noop", 0)
				}
			}()
		}
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("concurrent view/command calls deadlocked")
	}
}
