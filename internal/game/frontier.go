package game

import "fmt"

// The frontier population machinery (cactus-integration slice): the
// world tracks WHICH chunks have been visited and how populated they
// are. The GM's queue is FRONTIER-driven — a turn rides on fresh
// country (the player pushes past the dark edge), and a settled
// (>=cap) chunk is quiet ground: the spawn rails prefer the
// settled/unexplored border, so enemies stay at the edge of the map.

// settleCap: the population degree — how many authored entities make
// a chunk "settled" enough that the GM stops generating there.
const settleCap = 3

// Frontier ledger rules (WP-15):
//   - w.settled maps a chunk to its tracked population count. Absent
//     chunks count as zero. bumpSettled always materializes the key, so
//     GM spawns in absorbed/unvisited chunks count toward the cap.
//   - The boot rect's chunks are seeded AT the cap by seedSettled (quiet
//     starting ground). The GM never selects them for frontier spawns,
//     and tool/HTTP admin spawns remain allowed there (matching the old
//     "authoring surface stays admin-tools-open" behavior); their count
//     is clamped at settleCap so the ledger never exceeds the cap.
//   - Every other (late/absorbed/new frontier) chunk enforces settleCap:
//     SpawnEnemyGroup refuses anchored spawns when the target chunk is at
//     the cap, and pickGroupSpawnLocked skips capped chunks for free
//     spawns. GMFrontierSpot only offers unsettled frontier tiles, so a
//     chunk that fills up is deferred out of the pool and the GM grows /
//     moves to the next frontier chunk.
//   - DespawnEnemy decrements the ledger (unbumpSettled) so removing a
//     live group frees capacity. Enemy respawn relocation lives in
//     game.go (WP-11-owned) and needs a matching unbump/bump hunk there.

// chunkVisit records a player's FIRST entry into a chunk: the "explore"
// event rides the harness's Poke door (playersMu held).
func (s *Server) chunkVisit(x, y int) {
	w := s.state
	if w == nil {
		return
	}
	if w.settled == nil {
		w.settled = map[chunkKey]int{}
	}
	cx, cy := chunkOf(x, y)
	key := chunkKey{cx, cy}
	if _, seen := w.settled[key]; seen {
		return
	}
	w.settled[key] = 0
	s.gmNote("explore", fmt.Sprintf("a wanderer pushed into fresh country (chunk %d,%d)", cx, cy))
}

// bumpSettled counts one authored entity landing in a chunk (playersMu
// held) — the population-degree rule's ledger. Unlike the old no-op for
// absent keys, a spawn in freshly absorbed/unvisited country creates the
// entry and counts toward the cap; the stored count is clamped at
// settleCap so it never exceeds the cap.
func (s *Server) bumpSettled(x, y int) {
	w := s.state
	if w == nil {
		return
	}
	if w.settled == nil {
		w.settled = map[chunkKey]int{}
	}
	cx, cy := chunkOf(x, y)
	key := chunkKey{cx, cy}
	if n := w.settled[key]; n < settleCap {
		w.settled[key] = n + 1
	}
}

// unbumpSettled releases one tracked entity from a chunk (playersMu
// held) — despawn/removal keeps the ledger honest instead of letting
// vanished groups permanently consume frontier capacity.
func (s *Server) unbumpSettled(x, y int) {
	w := s.state
	if w == nil || w.settled == nil {
		return
	}
	cx, cy := chunkOf(x, y)
	key := chunkKey{cx, cy}
	if n, ok := w.settled[key]; ok && n > 0 {
		w.settled[key] = n - 1
	}
}

// chunkSettled: is this abs tile's chunk already at/over the rail cap?
func (s *Server) chunkSettled(x, y int) bool {
	w := s.state
	if w == nil {
		return false
	}
	if w.settled == nil {
		return false // a young world is all frontier
	}
	cx, cy := chunkOf(x, y)
	return w.settled[chunkKey{cx, cy}] >= settleCap
}

// bootChunkKey reports whether a chunk overlaps the world's boot rect
// ([0, bootW) x [0, bootH), chunk-granular). Classic seed worlds boot at
// WorldW/WorldH; persisted worlds keep their clamped record dims in
// loaded. Used only to keep the admin authoring surface open in the
// starting ground and to keep GM frontier selection out of boot chunks.
func (s *Server) bootChunkKey(k chunkKey) bool {
	if k.cx < 0 || k.cy < 0 {
		return false
	}
	bw, bh := WorldW, WorldH
	if s.loaded != nil && s.loaded.WW > 0 && s.loaded.WH > 0 {
		bw, bh = s.loaded.WW, s.loaded.WH
	}
	return k.cx*chunkSize < bw && k.cy*chunkSize < bh
}

// spawnChunkCapReachedLocked reports whether a spawn target's chunk is
// at settleCap for the non-boot frontier ledger. Boot chunks stay
// admin-authorable (the seeded cap only quiets GM generation there).
// Assumes playersMu is held.
func (s *Server) spawnChunkCapReachedLocked(w *worldState, x, y int) bool {
	if w == nil {
		return false
	}
	cx, cy := chunkOf(x, y)
	k := chunkKey{cx, cy}
	if s.bootChunkKey(k) {
		return false
	}
	return w.settled[k] >= settleCap
}

// frontierNeighbor: chunk k touches a settled chunk in its 8-ring
// (playersMu held). The frontier ring is where new content lives.
func frontierNeighbor(w *worldState, k chunkKey) bool {
	for dx := -1; dx <= 1; dx++ {
		for dy := -1; dy <= 1; dy++ {
			if dx == 0 && dy == 0 {
				continue
			}
			if n, ok := w.settled[chunkKey{k.cx + dx, k.cy + dy}]; ok && n >= settleCap {
				return true
			}
		}
	}
	return false
}

// tileOccupiedForSpawnLocked reports whether an absolute world tile is
// unavailable for a new spawn dot: live enemies, the merchant/friendly
// NPC dot, overworld players (town-nested players live in town-space),
// and town gates/doors (町 glyph or a claimed village anchor). Assumes
// playersMu is held.
func (s *Server) tileOccupiedForSpawnLocked(w *worldState, x, y int) bool {
	if w == nil {
		return true
	}
	if w.tileAt(x, y) == tileGate {
		return true
	}
	if s.townAt(x, y) != 0 {
		return true
	}
	// npcDot uses (-1,-1) as the "no friendly dot" sentinel (flatten/
	// replay clear it); only treat it as an occupant when it names a
	// real dot so negative-coordinate spawns on (-1,-1) stay legal.
	if w.npcDot.X == x && w.npcDot.Y == y &&
		!(w.npcDot.X == -1 && w.npcDot.Y == -1 && w.npcDot.Name == "" && w.npcDot.Kind == "" && w.npcDot.Role == "" && w.npcDot.Count == 0 && w.npcDot.ObjID == 0) {
		return true
	}
	for _, e := range w.enemies {
		if e != nil && e.HP > 0 && e.X == x && e.Y == y {
			return true
		}
	}
	for _, p := range s.players {
		if p == nil || p.townRef != nil {
			continue
		}
		if p.X == x && p.Y == y {
			return true
		}
	}
	return false
}

// pickGroupSpawnLocked chooses an unoccupied, unblocked, uncapped walkable
// region tile for an anchorless SpawnEnemyGroup. It tries the deterministic
// region RNG spot first, then scans the region in order so a crowded/capped
// chunk defers to another tile instead of failing when any legal spot exists.
// Assumes playersMu is held.
func (s *Server) pickGroupSpawnLocked(w *worldState) (int, int, bool) {
	if w == nil || len(w.region) == 0 {
		return 0, 0, false
	}
	for tries := 0; tries < 64; tries++ {
		x, y := w.randomSpot()
		if s.tileOccupiedForSpawnLocked(w, x, y) {
			continue
		}
		if s.spawnChunkCapReachedLocked(w, x, y) {
			continue
		}
		return x, y, true
	}
	for _, cell := range w.region {
		x, y := cell[0], cell[1]
		if s.tileOccupiedForSpawnLocked(w, x, y) {
			continue
		}
		if s.spawnChunkCapReachedLocked(w, x, y) {
			continue
		}
		return x, y, true
	}
	return 0, 0, false
}

// livePlayerDistanceLocked returns the Manhattan distance from p to the
// nearest overworld (non-town-nested, non-nil) live player; with no live
// overworld player it measures from the world spawn. Deterministic by
// construction and safe under multiple players. Assumes playersMu held.
func (s *Server) livePlayerDistanceLocked(p [2]int) int {
	best := -1
	for _, pl := range s.players {
		if pl == nil || pl.townRef != nil {
			continue
		}
		d := abs(p[0]-pl.X) + abs(p[1]-pl.Y)
		if best < 0 || d < best {
			best = d
		}
	}
	if best < 0 && s.state != nil {
		best = abs(p[0]-s.state.spawnX) + abs(p[1]-s.state.spawnY)
	}
	if best < 0 {
		best = 0
	}
	return best
}

// frontierSpots returns walkable ABS tiles whose chunk is unsettled but
// chunk-adjacent to a settled one — the spawn mediation's pool, ranked
// NEAREST the live player(s) (the dark the explorer is pushing into;
// ties keep deterministic scan order). Occupied/player/merchant/enemy/
// gate tiles and the seeded boot chunks are excluded. playersMu held.
func (s *Server) frontierSpots(limit int) [][2]int {
	if limit <= 0 {
		return nil // guard negative/zero limit (avoid slice[:limit] panic)
	}
	w := s.state
	if w == nil {
		return nil
	}
	var cand [][2]int
	for y := w.wy0; y < w.wy0+w.wh; y++ {
		for x := w.wx0; x < w.wx0+w.ww; x++ {
			cx, cy := chunkOf(x, y)
			k := chunkKey{cx, cy}
			if s.bootChunkKey(k) {
				continue // seeded starting ground: GM must never generate there
			}
			if n, ok := w.settled[k]; ok && n >= settleCap {
				continue // settled: not frontier
			}
			if !frontierNeighbor(w, k) {
				continue // dark, but not touching the settled edge
			}
			if !w.walkableAt(x, y) {
				continue
			}
			if s.tileOccupiedForSpawnLocked(w, x, y) {
				continue // never spawn on a monster/NPC/player or town gate/door
			}
			cand = append(cand, [2]int{x, y})
		}
	}
	if len(cand) == 0 {
		return nil
	}
	// SPREAD rule: an anchor near OTHER enemy dots is out of the pool —
	// the "same spot" stacking pattern (two turns, one tile): bands
	// meet the wanderer at DIFFERENT dark-edge tiles, not the nearest
	// rank every time. Truly crowded frontier still earns content.
	clear := func(p [2]int) bool {
		for _, e := range w.enemies {
			if e != nil && e.HP > 0 && abs(e.X-p[0])+abs(e.Y-p[1]) < 6 {
				return false
			}
		}
		return true
	}
	var spread [][2]int
	for _, p := range cand {
		if clear(p) {
			spread = append(spread, p)
		}
	}
	if len(spread) == 0 {
		spread = cand
	}
	cand = spread
	// rank by walk distance to the nearest live overworld player (the
	// frontier the PLAYER sees) — spread-but-close beats random-anywhere
	dist := func(p [2]int) int {
		return s.livePlayerDistanceLocked(p)
	}
	insertionSortBy(cand, dist)
	if len(cand) > limit {
		cand = cand[:limit]
	}
	return cand
}

func insertionSortBy(v [][2]int, dist func([2]int) int) {
	for i := 1; i < len(v); i++ {
		for j := i; j > 0 && dist(v[j]) < dist(v[j-1]); j-- {
			v[j], v[j-1] = v[j-1], v[j]
		}
	}
}

// absNearServed: the anchor is inside the served rect OR within one
// chunk of its edge — the legal tool-anchor bounds on the infinite
// plane (far-off points reject instead of absorbing galaxy distance).
func (w *worldState) absNearServed(x, y int) bool {
	return x >= w.wx0-chunkSize && x < w.wx0+w.ww+chunkSize &&
		y >= w.wy0-chunkSize && y < w.wy0+w.wh+chunkSize
}

// GMFrontierSpot resolves one walkable, unoccupied, unblocked tile on the
// settled frontier (the GM spawn mediation's anchor): it grows the served
// rect a chunk east when the settled boot rect has no unsettled neighbor
// inside it. The world NEVER gets content inside known country — the
// frontier rule — and capped chunks are skipped (deferred to the next
// frontier chunk; GMFrontierSpot grows further on a later turn).
func (s *Server) GMFrontierSpot() (int, int, bool) {
	s.playersMu.Lock()
	defer s.playersMu.Unlock()
	if spots := s.frontierSpots(1); len(spots) > 0 {
		x, y := spots[0][0], spots[0][1]
		return x, y, true
	}
	// all frontier dark: grow one chunk east of the served rect (the
	// absorb machinery re-applies gates/edits and keeps ABS coords)
	w := s.state
	if w == nil {
		return 0, 0, false
	}
	s.absorbInto(w.wx0+w.ww+chunkSize-1, w.wy0+w.wh-1, 0, 0)
	if spots := s.frontierSpots(1); len(spots) > 0 {
		return spots[0][0], spots[0][1], true
	}
	return 0, 0, false
}
