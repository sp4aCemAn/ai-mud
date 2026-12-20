package game

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/sp4aceman/ai-mud/internal/storage"
)

// testWorldSeed is the fixed seed used by deterministic test worlds.
// Tests must never rely on NewServer()'s wall-clock/W_SEED seed.
const testWorldSeed int64 = 20260909

// newSeedServer mirrors NewServer's classic seed-env construction
// (populated default world + spawn ring) with an explicit fixed seed.
func newSeedServer(seed int64) *Server {
	s := &Server{
		sessions:  make(map[string]Session),
		tickEvery: 500 * time.Millisecond,
		players:   make(map[string]*Player),
		gmWake:    make(chan struct{}, 1),
	}
	spawnWorld(s, seed, WorldW, WorldH, 0)
	s.landSpawnRing()
	return s
}

// newTestServer returns a deterministic classic seed-env server.
func newTestServer(t *testing.T) *Server {
	t.Helper()
	return newSeedServer(testWorldSeed)
}

// newTestWorld returns a deterministic persisted-style world (no
// autoplay content) with the shared test seed.
func newTestWorld(t *testing.T, name string) *Server {
	t.Helper()
	return NewServerWorld(WorldSpec{Name: name, Seed: testWorldSeed, WW: WorldW, WH: WorldH})
}

const defaultInnkeepPayload = `{"npcs":[{"type":"innkeep","name":"Dunna","x":3,"y":2}]}`

// cradleholdRow builds the shared cradlehold village row (id 7) with
// the given authored payload.
func cradleholdRow(payload string) storage.WorldObject {
	return storage.WorldObject{
		ID: 7, Kind: storage.ObjectVillage, Name: "cradlehold",
		HomeX: 50, HomeY: 12, Radius: 4,
		Payload: json.RawMessage(payload),
	}
}

// newCradleholdTown builds the shared inn fixture: a fixed-seed world
// with player fp inside town 7 ("cradlehold") carrying payload.
func newCradleholdTown(t *testing.T, payload string) (*Server, *Player, *TownState) {
	t.Helper()
	s := NewServerWorld(WorldSpec{Name: "cradlehold", Seed: testWorldSeed, WW: WorldW, WH: WorldH})
	s.Join("fp", "guest")
	p := s.players["fp"]
	s.registerTown(cradleholdRow(payload))
	s.enterTown(p, 7)
	tc := s.townOrBuild(7)
	if tc == nil {
		t.Fatal("cradlehold fixture town did not build")
	}
	return s, p, tc
}

// storeTownRow is the shared supplyhold fixture (global + local wares,
// an unresolvable-ware keeper, and a villager).
func storeTownRow(t *testing.T) storage.WorldObject {
	t.Helper()
	return storage.WorldObject{
		ID: 9, Kind: storage.ObjectVillage, Name: "supplyhold",
		HomeX: 50, HomeY: 12, Radius: 4,
		Payload: json.RawMessage(`{
			"items":[{"id":"supplyhold:emberblade","name":"ember blade",
			          "desc":"cuts warm","price":22,"kind":"gear","effect":"atk:+3"}],
			"npcs":[
				{"type":"storekeep","name":"Vex","x":4,"y":3,
				 "wares":["potion:dark","supplyhold:emberblade"]},
				{"type":"storekeep","name":"Empty Marta","x":8,"y":2,
				 "wares":["nowhere:ghostref"]},
				{"type":"villager","name":"Mira","x":6,"y":5}
			]}`),
	}
}

// newSupplyholdWorld builds a deterministic fixed-seed world with the
// supplyhold village registered (players/town entry are per-test).
func newSupplyholdWorld(t *testing.T) (*Server, storage.WorldObject) {
	t.Helper()
	s := NewServerWorld(WorldSpec{Name: "supplyworld", Seed: testWorldSeed, WW: WorldW, WH: WorldH})
	row := storeTownRow(t)
	s.registerTown(row)
	return s, row
}

// joinTown joins fp and enters the given registered town.
func joinTown(t *testing.T, s *Server, fp, name string, townID int64) *Player {
	t.Helper()
	s.Join(fp, name)
	p := s.players[fp]
	s.enterTown(p, townID)
	if p.townRef == nil {
		t.Fatalf("joinTown(%q): player did not enter town %d", fp, townID)
	}
	return p
}
