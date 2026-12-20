package game

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"unicode/utf8"

	"github.com/sp4aceman/ai-mud/internal/storage"
)

// The game-master seam (harness slice 1). The AI observer reads a
// COMPACT readout of the world and a drained event ring; the verbs it
// may call already exist and carry their own rails (validation, caps,
// the door-claim reject). The harness never touches server internals.

// GMEvent is one world event the game master's roundup may observe.
type GMEvent struct {
	Kind string `json:"kind"` // login | death | kill | quest | loot | spawn | world | tool
	Text string `json:"text"`

	// seq is an internal monotonic cursor used by AckGMEvents to remove
	// exactly the peeked batch even if producers appended (or the ring
	// overflowed) between Peek and Ack. Never serialized.
	seq uint64
}

// gmEventCap bounds the event ring — the oldest lines fall off. 256
// gives the harness a few failed cycles of headroom while keeping
// memory bounded.
const gmEventCap = 256

// gmEventSeq orders events across all servers (only relative order per
// server ring matters for prefix acking).
var gmEventSeq atomic.Uint64

// cloneGMEvents returns an independent copy so readers can never alias
// the live ring backing array.
func cloneGMEvents(in []GMEvent) []GMEvent {
	if len(in) == 0 {
		return nil
	}
	out := make([]GMEvent, len(in))
	copy(out, in)
	return out
}

// gmNote records one event into the roundup ring (playersMu held).
// Frontier pokes ALSO signal the harness door (the queue's trigger —
// the explore event wakes the game master without a timer poll).
func (s *Server) gmNote(kind, text string) {
	s.state.gmEvents = append(s.state.gmEvents, GMEvent{
		Kind: kind, Text: text, seq: gmEventSeq.Add(1),
	})
	if len(s.state.gmEvents) > gmEventCap {
		s.state.gmEvents = s.state.gmEvents[len(s.state.gmEvents)-gmEventCap:]
	}
	if kind == "explore" {
		select {
		case s.gmWake <- struct{}{}: // coalesces: the door is a 1-buffer
		default:
		}
	}
}

// DrainGMEvents hands the roundup to the game master and clears the
// ring (the observer is the only reader; legacy draining API).
func (s *Server) DrainGMEvents() []GMEvent {
	s.playersMu.Lock()
	defer s.playersMu.Unlock()
	out := cloneGMEvents(s.state.gmEvents)
	s.state.gmEvents = nil
	return out
}

// PeekGMEvents snapshots the roundup ring WITHOUT clearing it. The
// harness pairs this with AckGMEvents after a model turn succeeds so a
// failed/cancelled turn never loses events.
func (s *Server) PeekGMEvents() []GMEvent {
	s.playersMu.Lock()
	defer s.playersMu.Unlock()
	return cloneGMEvents(s.state.gmEvents)
}

// AckGMEvents removes events acknowledged by the caller (the slice
// returned from PeekGMEvents/PeekReadout). Removal is cursor-based on
// the internal sequence, so events appended after the peek survive and
// duplicates/overflow cannot over-delete newer lines. Under
// playersMu, so it serializes cleanly with gmNote producers.
func (s *Server) AckGMEvents(acked []GMEvent) {
	if len(acked) == 0 {
		return
	}
	var maxSeq uint64
	for _, e := range acked {
		if e.seq > maxSeq {
			maxSeq = e.seq
		}
	}
	if maxSeq == 0 {
		return
	}
	s.playersMu.Lock()
	defer s.playersMu.Unlock()
	ring := s.state.gmEvents
	keep := 0
	for _, e := range ring {
		if e.seq > maxSeq {
			ring[keep] = e
			keep++
		}
	}
	if keep == 0 {
		s.state.gmEvents = nil
		return
	}
	s.state.gmEvents = append([]GMEvent(nil), ring[:keep]...)
}

// TownCard is one town's readout line for the game master's prompt.
type TownCard struct {
	ID    int64    `json:"id"`
	Name  string   `json:"name"`
	Door  [2]int   `json:"door"`
	Dots  int      `json:"npcs"`
	Roles []string `json:"roles"`
}

// TerrainCard is the frontier readout: which chunks are settled vs
// still dark, and the population cap the rails enforce (the model
// reads facts; the settle-degree lives here, not in prose guesswork).
type TerrainCard struct {
	Settled  int    `json:"settled_chunks"`  // chunks at/over the cap
	Frontier int    `json:"frontier_chunks"` // unexplored, touching settled
	Cap      int    `json:"settle_cap"`      // entities per chunk before "full"
	Chunk    [2]int `json:"player_chunk"`    // where the player stands now
}

// Poke is the frontier door (the harness's queue trigger). The door
// coalesces (1-buffer) — multiple explorations per cadence = one wake.
func (s *Server) Poke() <-chan struct{} { return s.gmWake }

// Towns snapshots the village registry (the world's town cards).
func (s *Server) Towns() []TownCard {
	s.playersMu.Lock()
	defer s.playersMu.Unlock()
	out := make([]TownCard, 0, len(s.townRows))
	for id, row := range s.townRows {
		t := s.towns[id]
		card := TownCard{ID: id, Name: row.Name,
			Door:  [2]int{row.HomeX, row.HomeY},
			Roles: []string{}}
		if t != nil {
			card.Dots = len(t.Dots)
			for _, d := range t.Dots {
				if d.Role != "" {
					card.Roles = append(card.Roles, d.Role)
				}
			}
		}
		out = append(out, card)
	}
	return out
}

// TrackSpawn finds a town's live layout for the GM (nil when unbuilt).
// Returns an independent copy so callers cannot mutate live town state.
func (s *Server) TrackSpawn(townID int64) *TownState {
	s.playersMu.Lock()
	defer s.playersMu.Unlock()
	return copyTownState(s.towns[townID])
}

// GMReadout is the observational readout the harness takes each cycle:
// the world card, the town cards, the drained events. Small on purpose —
// the local model gets short, structured context.
type GMReadout struct {
	World   WorldSummary `json:"world"`
	Towns   []TownCard   `json:"towns"`
	Terrain TerrainCard  `json:"terrain"`
	Events  []GMEvent    `json:"events"`
}

// Observe snapshots the game master's readout and drains the event
// ring (legacy draining API — the harness prefers PeekReadout +
// AckGMEvents for durability). NO lock is held across the inner calls:
// WorldSummary/takePlayers take playersMu themselves (non-reentrant —
// a double-lock here would freeze the harness goroutine).
func (s *Server) Observe() GMReadout {
	out := GMReadout{World: s.WorldSummary(""), Towns: s.Towns()}
	s.playersMu.Lock()
	defer s.playersMu.Unlock()
	out.Events = cloneGMEvents(s.state.gmEvents)
	s.state.gmEvents = nil
	out.Terrain = s.Terrain()
	return out
}

// PeekReadout snapshots the readout without draining the event ring.
// Callers ack the peeked Events with AckGMEvents once the turn commits.
func (s *Server) PeekReadout() GMReadout {
	out := GMReadout{World: s.WorldSummary(""), Towns: s.Towns()}
	s.playersMu.Lock()
	defer s.playersMu.Unlock()
	out.Events = cloneGMEvents(s.state.gmEvents)
	out.Terrain = s.Terrain()
	return out
}

// Terrain builds the frontier card (playersMu held).
func (s *Server) Terrain() TerrainCard {
	w := s.state
	card := TerrainCard{Cap: settleCap}
	if w == nil {
		return card
	}
	Pcx, Pcy := chunkOf(w.spawnX, w.spawnY)
	if p, ok := s.playerFrontier(); ok {
		Pcx, Pcy = chunkOf(p.X, p.Y)
	}
	card.Chunk = [2]int{Pcx, Pcy}
	if w.ww <= 0 || w.wh <= 0 {
		return card
	}
	// Count every unique chunk overlapping the served rect, not just
	// keys already present in w.settled: an unexplored neighbor chunk
	// touching settled country is a frontier chunk even before its key
	// is materialized (the old map-only walk undercounted it).
	cx0, cy0 := chunkOf(w.wx0, w.wy0)
	cx1, cy1 := chunkOf(w.wx0+w.ww-1, w.wy0+w.wh-1)
	for cy := cy0; cy <= cy1; cy++ {
		for cx := cx0; cx <= cx1; cx++ {
			k := chunkKey{cx, cy}
			if n := w.settled[k]; n >= settleCap {
				card.Settled++
			} else if frontierNeighbor(w, k) {
				card.Frontier++
			}
		}
	}
	return card
}

// playerFrontier selects a deterministic live overworld player for the
// terrain card: the lexicographically smallest fingerprint among live,
// non-town-nested (overworld-coordinate) players. Empty/town-only
// worlds report false so callers fall back to the spawn chunk.
func (s *Server) playerFrontier() (*Player, bool) {
	var best *Player
	bestFP := ""
	for fp, p := range s.players {
		if p == nil || p.townRef != nil {
			continue
		}
		if best == nil || fp < bestFP {
			best, bestFP = p, fp
		}
	}
	return best, best != nil
}

// GMAnnounce: the one verb the harness slice 1 contract carries. The
// shared Announce path sanitizes terminal controls and caps at 200
// bytes on a UTF-8 rune boundary (never a raw byte slice); this rail
// only refuses an announcement that sanitizes away to empty so a
// rambling model can't flood event lines.
func (s *Server) GMAnnounce(text string) error {
	clean := sanitizeAnnounce(text)
	if clean == "" {
		return fmt.Errorf("empty announcement")
	}
	s.Announce(clean)
	return nil
}

// AnnounceLocation: the DEBUG rail — every content verb announces its
// own coordinates, so a player (and the operator) can FIND what the
// GM just built among the map's commas. The GM speaks in fiction;
// the rails speak the truth of the world.
func (s *Server) AnnounceLocation(what string, x, y int) {
	s.GMAnnounce(fmt.Sprintf("(at %d,%d) %s", x, y, what))
}

// GMSpawnEnemies: the frontier spawn verb — the GM says WHAT and HOW
// tough; the rails pick WHERE (a walkable, unoccupied tile on the
// settled border — the model never does coordinates) and cap the size.
// When a frontier chunk reaches settleCap the rail defers to the next
// frontier chunk (growing east if needed); if no legal tile exists the
// error explains why.
func (s *Server) GMSpawnEnemies(count, level int) error {
	if count < 1 {
		count = 1
	}
	if count > 4 {
		count = 4
	}
	if level < 1 {
		level = 1
	}
	if level > 3 {
		level = 3
	}
	var lastErr error
	for attempt := 0; attempt <= settleCap; attempt++ {
		x, y, ok := s.GMFrontierSpot()
		if !ok {
			if lastErr != nil {
				return fmt.Errorf("no frontier country to settle: %w", lastErr)
			}
			return fmt.Errorf("no frontier country to settle (nearby chunks at cap %d or every frontier tile is blocked)", settleCap)
		}
		name := pickNameSeed(gmBandNamePool(), s.gmSelector())
		_, err := s.SpawnEnemyGroup(SpawnEnemyGroupSpec{
			Name: name, Count: count, Level: level, X: &x, Y: &y,
		})
		if err == nil {
			s.AnnounceLocation(fmt.Sprintf("a band of %s stirs (enemies ahead)", name), x, y)
			slog.Info("gm spawned", "name", name, "count", count, "level", level,
				"at", fmt.Sprintf("%d,%d", x, y))
			return nil
		}
		lastErr = err
		// Only retry transient frontier/occupancy/cap refusals produced
		// by a concurrent actor taking the chosen tile; validation
		// errors surface immediately.
		msg := err.Error()
		if !strings.Contains(msg, "occupied") &&
			!strings.Contains(msg, "population cap") &&
			!strings.Contains(msg, "no free") &&
			!strings.Contains(msg, "not walkable") {
			return fmt.Errorf("spawn refused: %w", err)
		}
	}
	return fmt.Errorf("spawn refused after %d frontier attempts: %w", settleCap+1, lastErr)
}

// uniqueVillageName resolves a case-insensitive collision against the
// current town list by appending a roman/numeric suffix, re-checking
// after each suffix (so an existing "X II" cannot be collided with
// either), and keeping the base truncated so the final name stays
// inside displayNameMaxRunes.
func uniqueVillageName(name string, existing []TownCard) (string, error) {
	taken := func(candidate string) bool {
		for _, t := range existing {
			if strings.EqualFold(t.Name, candidate) {
				return true
			}
		}
		return false
	}
	if !taken(name) {
		return name, nil
	}
	roman := []string{" II", " III", " IV", " V", " VI", " VII", " VIII", " IX", " X"}
	trySuffix := func(suffix string) (string, bool) {
		maxBase := displayNameMaxRunes - utf8.RuneCountInString(suffix)
		if maxBase < 1 {
			return "", false
		}
		base := strings.TrimSpace(TruncateRunes(name, maxBase))
		if base == "" {
			return "", false
		}
		candidate := base + suffix
		if utf8.RuneCountInString(candidate) > displayNameMaxRunes {
			return "", false
		}
		if _, err := sanitizeDisplayName(candidate, displayNameMaxRunes); err != nil {
			return "", false
		}
		if taken(candidate) {
			return "", false
		}
		return candidate, true
	}
	for _, suffix := range roman {
		if candidate, ok := trySuffix(suffix); ok {
			return candidate, nil
		}
	}
	for n := 11; n < 1000; n++ {
		if candidate, ok := trySuffix(fmt.Sprintf(" %d", n)); ok {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("no free village name for %q", name)
}

// GMRaiseVillage: the GM names a settlement; the rails land it on the
// frontier with a DEFAULT roster (innkeep + storekeep + villager, the
// store wired to the global catalog) — so every village the GM invents
// is real: enterable, talkable, tradeable. Nothing destructive rides
// this path (raising is additive; removal stays admin-only).
func (s *Server) GMRaiseVillage(name string) error {
	clean, err := sanitizeDisplayName(name, displayNameMaxRunes)
	if err != nil {
		if errors.Is(err, errDisplayNameRequired) {
			return fmt.Errorf("a village needs a name")
		}
		return fmt.Errorf("village name refused: %w", err)
	}
	name = clean
	// name collisions: suffix repeatedly until unique, staying inside
	// the display-name rune cap (WP-04 cap preserved).
	name, err = uniqueVillageName(name, s.Towns())
	if err != nil {
		return err
	}
	x, y, ok := s.GMFrontierSpot()
	if !ok {
		return fmt.Errorf("no frontier country to raise a town on (nearby chunks at cap %d or every frontier tile is blocked)", settleCap)
	}
	// Never land a village on an occupied tile or a town gate/door even
	// if another actor moved between frontier selection and placement.
	s.playersMu.Lock()
	blocked := s.tileOccupiedForSpawnLocked(s.state, x, y)
	s.playersMu.Unlock()
	if blocked {
		return fmt.Errorf("no free frontier tile to raise a town on at %d,%d", x, y)
	}
	payload, err := buildDefaultVillagePayload(s.gmSelector())
	if err != nil {
		return fmt.Errorf("the village roster could not be built: %w", err)
	}
	obj, err := s.PlaceObject(ObjectSpec{
		Kind: storage.ObjectVillage, Name: name, Radius: 4,
		X: &x, Y: &y, Data: payload,
	})
	if err != nil {
		return fmt.Errorf("the village could not be raised: %w", err)
	}
	s.AnnounceLocation(fmt.Sprintf(
		"the gates of %s rise at the frontier — a gate, an inn, a store",
		name), x, y)
	// Read the door glyph through the locking accessor (PlaceObject has
	// released playersMu by the time we log).
	slog.Info("gm raised a village", "name", name, "id", obj.ID,
		"at", fmt.Sprintf("%d,%d", x, y), "door_tile", s.TileAt(x, y))
	return nil
}
