package game

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"github.com/sp4aceman/ai-mud/internal/storage"
)

// Spice is the tool-call surface: the harness (AI game master) and any
// operator tool mutate the world only through these verbs, never by
// reaching into the worldState. Every verb bumbs the render version so
// connected players see the change within one renderer frame.

// SpawnEnemyGroupSpec is one authored hostile group.
type SpawnEnemyGroupSpec struct {
	Name  string // display name, e.g. "black choir of ashfen"
	Count int    // 1-4 baddies per dot (clamped)
	Level int    // 1-3 by default bands (clamped 1-99)
	X, Y  *int   // anchor tile; nil = a random region spot (so tile 0 doesn't hide)
}

// valid clamps and checks the spec against the live world. The
// SERVER's absorb/walkable rails run here (the owner method performs
// the world touches; the value receiver only validates paths).
func (s SpawnEnemyGroupSpec) valid(w *worldState) error {
	if _, err := sanitizeDisplayName(s.Name, displayNameMaxRunes); err != nil {
		return err
	}
	if s.Count <= 0 || s.Count > 12 {
		return errors.New("count out of range 1..12")
	}
	if s.Level <= 0 || s.Level > 99 {
		return errors.New("level out of range 1..99")
	}
	if (s.X == nil) != (s.Y == nil) {
		return errors.New("both anchor coords required (or neither)")
	}
	if s.X != nil && !w.absNearServed(*s.X, *s.Y) {
		// negative coords are LEGAL absolute coords on the infinite
		// plane, but an anchor must sit AT or one chunk past the
		// served rect (a galaxy-away point must not grow the plane)
		return errors.New("anchor tile outside the world")
	}
	// tiles beyond the current rect grow in on demand (infinite plane)
	return nil
}

// SpawnEnemyGroup places one hostile group dot on the live world.
// Anchor (X, Y) is honored when in-bounds and walkable, otherwise the
// group lands on a random region spot. Returns the created group.
func (s *Server) SpawnEnemyGroup(spec SpawnEnemyGroupSpec) (Enemy, error) {
	s.toolMu.Lock()
	defer s.toolMu.Unlock()

	s.playersMu.Lock()
	w := s.state
	if err := spec.valid(w); err != nil {
		s.playersMu.Unlock()
		return Enemy{}, err
	}
	// valid() already checked the name; normalize whitespace so the live
	// dot and persisted row carry the same canonical display name.
	cleanName, err := sanitizeDisplayName(spec.Name, displayNameMaxRunes)
	if err != nil {
		s.playersMu.Unlock()
		return Enemy{}, err
	}
	spec.Name = cleanName
	x, y := 0, 0
	if spec.X == nil || spec.Y == nil {
		var ok bool
		x, y, ok = s.pickGroupSpawnLocked(w)
		if !ok {
			s.playersMu.Unlock()
			return Enemy{}, fmt.Errorf("no free spawn tile in the world region within chunk population cap %d", settleCap)
		}
	} else {
		// Anchored: valid() already bounded the anchor to at/one chunk
		// past the served rect. Absorb a negative or just-outside anchor
		// into the served rect (bounded by growRectTo) BEFORE the
		// walkability check so negative/edge anchors resolve on the
		// infinite plane; truly invalid/water anchors still refuse.
		s.absorbInto(*spec.X, *spec.Y, 0, 0)
		x, y = *spec.X, *spec.Y
		if !w.walkableAt(x, y) {
			s.playersMu.Unlock()
			return Enemy{}, errors.New("anchor tile is not walkable")
		}
		if s.tileOccupiedForSpawnLocked(w, x, y) {
			s.playersMu.Unlock()
			return Enemy{}, errors.New("anchor tile is occupied or claimed by a town door")
		}
		if s.spawnChunkCapReachedLocked(w, x, y) {
			s.playersMu.Unlock()
			return Enemy{}, fmt.Errorf("chunk population cap (%d) reached — anchor in a fresh frontier chunk", settleCap)
		}
	}
	e, ok := w.spawnEnemyAt(spec.Name, spec.Count, spec.Level, x, y)
	if !ok {
		s.playersMu.Unlock()
		return Enemy{}, errors.New("no free tile near the anchor")
	}
	s.bumpSettled(x, y) // the frontier ledger counts every landed group
	// tool spawns land in world_objects too, so resize/restart replays
	// keep them (persistence failure is soft: the group stays live)
	store := s.wstore
	var row storage.WorldObject
	persist := false
	if store != nil {
		data, _ := json.Marshal(map[string]int{"count": spec.Count, "level": spec.Level})
		row = storage.WorldObject{
			WorldID: s.worldID(), Kind: storage.ObjectEnemyGroup,
			Name: spec.Name, HomeX: x, HomeY: y, Payload: data,
		}
		persist = true
	}
	s.playersMu.Unlock()

	// Persist OFF-LOCK with a bounded context; the live group was
	// already placed and persists live-only on storage failure.
	var persistErr error
	if persist {
		ctx, cancel := s.ioContext()
		persistErr = store.UpsertObject(ctx, &row)
		cancel()
	}

	s.playersMu.Lock()
	if persist && persistErr == nil {
		if cur, live := w.enemies[e.ID]; live && cur == e {
			e.ObjID = row.ID
		}
		s.objects = append(s.objects, row)
	}
	w.changed()
	out := *e
	if cur, live := w.enemies[e.ID]; live && cur != nil {
		out = *cur
	}
	s.playersMu.Unlock()
	if persist && persistErr != nil {
		slog.Warn("enemy group persisted live-only", "err", persistErr)
	}
	slog.Info("enemy group spawned", "name", out.Name, "at", fmt.Sprintf("%d,%d", out.X, out.Y), "source", "tool")
	return out, nil
}

// DespawnEnemy removes one enemy group by id. Used by tools and
// (later) by persistence to reconcile authored content.
func (s *Server) DespawnEnemy(id int) bool {
	s.toolMu.Lock()
	defer s.toolMu.Unlock()

	s.playersMu.Lock()
	w := s.state
	e, ok := w.enemies[id]
	if !ok || e == nil {
		s.playersMu.Unlock()
		return false
	}
	name := e.Name
	objID := e.ObjID
	ex, ey := e.X, e.Y
	store := s.wstore
	delete(w.enemies, id)
	s.clearFightsForEnemyLocked(id)
	s.unbumpSettled(ex, ey) // release frontier capacity with the live group
	// the authored row drops with the live group (one authoritative
	// removal — a replay will not resurrect it)
	if objID != 0 {
		for i, o := range s.objects {
			if o.ID == objID {
				s.objects = append(s.objects[:i], s.objects[i+1:]...)
				break
			}
		}
	}
	w.changed()
	s.playersMu.Unlock()

	// Persistence failure is soft: the live group is already gone and
	// the removal is reconciled by replay. Delete OFF-LOCK with a
	// bounded context.
	if objID != 0 && store != nil {
		ctx, cancel := s.ioContext()
		err := store.DeleteObject(ctx, objID)
		cancel()
		if err != nil {
			slog.Warn("enemy row delete failed", "id", objID, "err", err)
		}
	}
	slog.Info("enemy group despawned", "id", id, "name", name, "source", "tool")
	return true
}

// Announce pushes a global line into every player's event log. The AI
// narrates through this, GMAnnounce forwards here, and the HTTP surface
// calls it directly, so the sanitize + 200-byte rune-safe cap lives on
// this path: no caller can slip terminal controls or oversized lines
// into the log. Players see the line in the world log pane.
func (s *Server) Announce(text string) {
	text = sanitizeAnnounce(text)
	if text == "" {
		return
	}
	s.playersMu.Lock()
	defer s.playersMu.Unlock()
	for fp := range s.players {
		s.state.setEvent(fp, text)
	}
	// N/B: not noted into the GM's roundup ring — the GM must never
	// react to its own voice (the announce→event→announce loop is a
	// runaway feedback cycle; the effect arrives at players, not the GM).
	slog.Info("game master announces", "text", text)
}

// WorldSummary is the harness/ops view of the live world: enough to
// verify that a tool call landed, without the full tile dump.
type WorldSummary struct {
	W           int      `json:"w"`
	H           int      `json:"h"`
	OriginX     int      `json:"originX"` // abs coord of the served rect's corner
	OriginY     int      `json:"originY"`
	SpawnX      int      `json:"spawnX"`
	SpawnY      int      `json:"spawnY"`
	Version     uint64   `json:"version"`
	InTown      bool     `json:"inTown"` // will read: who's nested where
	TownID      int64    `json:"townId,omitempty"`
	TownName    string   `json:"townName,omitempty"`
	EnemyCount  int      `json:"enemyCount"`
	EnemyNames  []string `json:"enemyNames"`
	MerchantX   int      `json:"merchantX"`
	MerchantY   int      `json:"merchantY"`
	PlayerCount int      `json:"playerCount"`
}

// TileAt returns one absolute tile's data glyph (operator/debug reads;
// the infinite plane's tiles render through OriginX/OriginY offsets).
func (s *Server) TileAt(x, y int) rune {
	s.playersMu.Lock()
	defer s.playersMu.Unlock()
	return s.state.tileAt(x, y)
}

// WorldSummary snapshots the current world for tooling and smoke tests.
func (s *Server) WorldSummary(fp string) WorldSummary {
	s.playersMu.Lock()
	defer s.playersMu.Unlock()
	w := s.state
	out := WorldSummary{
		W: w.ww, H: w.wh,
		OriginX: w.wx0, OriginY: w.wy0,
		SpawnX: w.spawnX, SpawnY: w.spawnY,
		Version:   w.version,
		MerchantX: w.npcDot.X, MerchantY: w.npcDot.Y,
		PlayerCount: len(s.players),
	}
	if p := s.players[fp]; p != nil && p.townRef != nil {
		out.InTown = true
		out.TownID = p.townRef.TownID
		if t := s.towns[p.townRef.TownID]; t != nil {
			out.TownName = t.Name
		}
	}
	out.EnemyNames = make([]string, 0, len(w.enemies))
	for _, e := range w.enemies {
		out.EnemyCount++
		out.EnemyNames = append(out.EnemyNames, e.Name)
	}
	return out
}

// EnemySummary is one group's public shape (tool-call readback).
type EnemySummary struct {
	ID    int    `json:"id"`
	Name  string `json:"name"`
	X     int    `json:"x"`
	Y     int    `json:"y"`
	Count int    `json:"count"`
	Level int    `json:"level"`
	HP    int    `json:"hp"`
	MaxHP int    `json:"maxHP"`
}

// Enemies lists the live groups (tool readback).
func (s *Server) Enemies() []EnemySummary {
	s.playersMu.Lock()
	defer s.playersMu.Unlock()
	w := s.state
	out := make([]EnemySummary, 0, len(w.enemies))
	for _, e := range w.enemies {
		out = append(out, EnemySummary{
			ID: e.ID, Name: e.Name, X: e.X, Y: e.Y,
			Count: e.Count, Level: e.Level, HP: e.HP, MaxHP: e.MaxHP,
		})
	}
	return out
}
