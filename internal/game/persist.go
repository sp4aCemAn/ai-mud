package game

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"math/rand"
	"time"

	"github.com/sp4aceman/ai-mud/internal/storage"
)

// Bounds for replaying persisted rows safely. Game mirrors storage's
// JSON/radius validation so a malformed/legacy row can never turn into
// an unbounded allocation or town-size overflow.
const (
	maxReplayObjectJSONBytes = 256 << 10
	maxReplayObjectRadius    = 64
	projectProbeRadius       = 32
)

// terrainDelta is one authored terrain patch tile in a kind=edit row.
type terrainDelta struct {
	X int    `json:"x"`
	Y int    `json:"y"`
	G string `json:"g"`
}

// WorldSpec is one loaded persisted world: identity + authored content.
// The game never opens SQL itself — main.go fetches the active world
// and hands the record here. With no record the server falls back to
// the seed-env world (NewServer), so nothing in the game depends on a
// database being present.
type WorldSpec struct {
	ID             int64 // worlds row (tool writes land here)
	Name           string
	Seed           int64
	WW, WH         int
	SpawnX, SpawnY int
	Objects        []storage.WorldObject
}

// NewServerWorld boots the world from a persisted record: deterministic
// terrain from the record's seed, content replayed from world_objects.
// Persisted dims are clamped to the same bounds storage enforces before
// any terrain allocation, and malformed rows are normalized/skipped.
func NewServerWorld(w WorldSpec) *Server {
	ww, wh := dim(w.WW, MinW, MaxW), dim(w.WH, MinH, MaxH)
	if ww != w.WW || wh != w.WH {
		slog.Warn("persisted world dimensions out of range — clamped",
			"name", w.Name,
			"requested", fmt.Sprintf("%dx%d", w.WW, w.WH),
			"clamped", fmt.Sprintf("%dx%d", ww, wh))
		w.WW, w.WH = ww, wh
	}
	s := &Server{
		sessions:  make(map[string]Session),
		tickEvery: 500 * time.Millisecond,
		players:   make(map[string]*Player),
		gmWake:    make(chan struct{}, 1),
		loaded:    &w,
	}
	spawnWorldBase(s, w.Seed, w.WW, w.WH)

	// Copy/sanitize persisted rows before replay: unknown kinds are
	// logged and skipped, radius is clamped to storage's [0,64], and the
	// rest is left for the per-row safe decoders in replay.
	objects := make([]storage.WorldObject, 0, len(w.Objects))
	for _, o := range w.Objects {
		if !storage.KnownObjectKind(o.Kind) {
			slog.Warn("skipping persisted world object with unknown kind",
				"kind", o.Kind, "id", o.ID, "name", o.Name)
			continue
		}
		if o.Radius < 0 {
			o.Radius = 0
		}
		if o.Radius > maxReplayObjectRadius {
			o.Radius = maxReplayObjectRadius
		}
		objects = append(objects, o)
	}
	s.objects = objects
	s.replayContent()
	s.landSpawnRing()
	s.seedSettled() // the boot rect starts settled; the frontier opens beyond
	slog.Info("persisted world loaded", "name", w.Name, "seed", w.Seed,
		"size", fmt.Sprintf("%dx%d", w.WW, w.WH), "objects", len(s.objects))
	return s
}

// spawnWorldBase generates the terrain for a world without autoplay
// content: dots come from either replayContent (persisted worlds) or
// populateDefaultWorld (the classic seed-env flow). The base board is
// the first slice of the infinite chunk plane (same generator the
// absorb path uses — seams never break). Dimensions are clamped before
// genBoard allocates, and an all-water result carves a walkable spawn
// so region-based placement can never panic on an empty region.
func spawnWorldBase(s *Server, seed int64, ww, wh int) {
	ww, wh = dim(ww, MinW, MaxW), dim(wh, MinH, MaxH)
	r := rand.New(rand.NewSource(seed))
	cache := make(map[chunkKey][]string)
	w := &worldState{
		ww:        ww,
		wh:        wh,
		wx0:       0,
		wy0:       0,
		seed:      seed,
		chunks:    cache,
		tiles:     genBoard(cache, seed, ww, wh),
		region:    nil,
		enemies:   make(map[int]*Enemy),
		fights:    make(map[string]*Fight),
		rnd:       r,
		maxGroups: 4,
	}
	s.state = w

	hadLand := len(mainRegion(w.tiles)) > 0
	sx, sy := pickSpawn(w.tiles, w.ww, w.wh)
	sx, sy = sx+w.wx0, sy+w.wy0
	if !hadLand {
		// Degenerate all-water world: guarantee a walkable spawn.
		if !w.walkableAt(sx, sy) {
			if !w.setTileAbsolute(sx, sy, tileField) {
				sx, sy = w.wx0, w.wy0
				_ = w.setTileAbsolute(sx, sy, tileField)
			}
		}
		slog.Warn("world generated all water — carved a walkable spawn",
			"seed", seed, "spawn", fmt.Sprintf("%d,%d", sx, sy))
	}
	w.spawnX, w.spawnY = sx, sy
	w.recomputeRegion(sx, sy)
}

// replayContent re-places authored objects on the CURRENT terrain:
// called at load and after every terrain regen (resize). Authored
// content beats autoplay spawns — the generated sets are dropped and
// replaced, which keeps persisted worlds stable across resizes.
// replayContent is the lock-taking entry point (tool calls and boot).
func (s *Server) replayContent() {
	s.playersMu.Lock()
	defer s.playersMu.Unlock()
	s.replayContentLocked()
}

// replayContentLocked is the core; the caller holds playersMu (boot,
// regenWorld, and the tool paths use different scopes).
func (s *Server) replayContentLocked() {
	s.replayContentReared(0)
}

// replayContentContinue preserves a base version (regenWorld feeds the
// pre-regen version so the counter never rewinds across terrain swaps).
func (s *Server) replayContentReared(base uint64) {
	spec := s.loaded
	if spec == nil {
		return // not a persisted world
	}
	s.regenCount = 0 // the record's seed is authoritative from here
	w := s.state
	if w == nil {
		return
	}

	if base > w.version {
		w.version = base
	}

	// Remember existing enemy IDs by authored row so a replay can hand
	// the same live ID back to the same row; fights against surviving
	// enemies stay pointed at a real enemy instead of a missing ID.
	oldEnemyID := make(map[int64]int)
	for _, e := range w.enemies {
		if e != nil && e.ObjID != 0 {
			oldEnemyID[e.ObjID] = e.ID
		}
	}

	// Expand the served rect within a safe bound for authored negative
	// (or just-outside) anchors/edits first, so they replay at their real
	// absolute coordinates instead of being skipped or relocated.
	s.expandReplayBounds(w)

	// terrain is the infinite chunk plane (fixed by the seed) — no tile
	// regen happens anymore; the record's dims were the BOOT rect.
	w.enemies = map[int]*Enemy{}
	w.npcDot = Dot{X: -1, Y: -1}

	// villages register as towns (the lazy TownState builds on entry);
	// their gates are painted after terrain edits so an authored edit
	// can never erase the intrinsic door mark.
	for _, o := range s.objects {
		if o.Kind == storage.ObjectVillage {
			s.registerTown(o)
		}
	}

	// first pass: terrain edits (they can open or close tiles, including
	// negative absolute coords), then village door marks land on top so
	// gates always win.
	for _, o := range s.objects {
		if o.Kind == storage.ObjectEdit {
			_ = s.applyTerrainEditRow(w, o)
		}
	}
	for _, o := range s.objects {
		if o.Kind == storage.ObjectVillage {
			w.stampGateTile(o.HomeX, o.HomeY)
		}
	}
	for _, o := range s.townRows {
		if o.Kind == storage.ObjectVillage {
			w.stampGateTile(o.HomeX, o.HomeY)
		}
	}

	// Validate/repair the persisted spawn now that edits are applied:
	// bounds-check it against the clamped record dims and walkability,
	// falling back to the main-region centroid (carving on all-water).
	s.resolveReplaySpawn(w, spec)
	w.recomputeRegion(w.spawnX, w.spawnY)
	if !w.walkableAt(w.spawnX, w.spawnY) {
		if !w.setTileAbsolute(w.spawnX, w.spawnY, tileField) {
			w.spawnX, w.spawnY = w.wx0, w.wy0
			_ = w.setTileAbsolute(w.spawnX, w.spawnY, tileField)
		}
		w.recomputeRegion(w.spawnX, w.spawnY)
	}
	w.changed()

	// second pass: dots, walkable-projected around their anchors
	npcPlaced := false
	for _, o := range s.objects {
		if o.Kind == storage.ObjectEdit {
			continue
		}
		x, y := project(w, o)
		switch o.Kind {
		case storage.ObjectEnemyGroup:
			// authored rows predating the door-claiming reject: a
			// hostile dot on a claimed 町 projects off — the map must
			// never render an enemy where the town door claims (the
			// gate glyph stays honest below)
			if w.tileAt(x, y) == tileGate && s.townAt(x, y) != 0 {
				x, y = w.pickRegionSpot(w.spawnX, w.spawnY, 3)
			}
			count, level := groupStats(o)
			if e, ok := w.spawnEnemyAt(o.Name, count, level, x, y); ok {
				if oldID, reuse := oldEnemyID[o.ID]; reuse && o.ID != 0 {
					if _, taken := w.enemies[oldID]; !taken {
						delete(w.enemies, e.ID)
						e.ID = oldID
						w.enemies[oldID] = e
					}
				}
				e.ObjID = o.ID
			}
			w.changed()
		case storage.ObjectMerchant, storage.ObjectVillage, storage.ObjectNPCGroup:
			// one merchant dot is serviced by the shop engine; the
			// first friendly placement takes the keeper position and
			// later friendly rows await their own shop identities.
			if !npcPlaced {
				w.npcDot = Dot{X: x, Y: y, Kind: "npc", Count: 1, Name: o.Name, ObjID: o.ID}
				npcPlaced = true
				w.changed()
			}
		}
	}

	// Reconcile open fights with the rebuilt enemy roster: keep fights
	// whose enemy survived (refreshed to the replayed stats) and drop
	// any pointing at a vanished/removed enemy or nil record.
	if w.fights != nil {
		for fp, f := range w.fights {
			if f == nil {
				delete(w.fights, fp)
				continue
			}
			e := w.enemies[f.EnemyID]
			if e == nil || e.HP <= 0 {
				delete(w.fights, fp)
				continue
			}
			f.Name = e.Name
			f.Count = e.Count
			f.EnemyHP = e.HP
			f.EnemyMaxHP = e.MaxHP
		}
	}
	s.dropInvalidFightsLocked()
}

// expandReplayBounds grows the served rect (chunk-wise, bounded per
// side) to include authored anchors/terrain-edit coordinates that sit
// just outside the boot rect, including negative coordinates. Coordinates
// farther than maxAbsorbExtend are ignored (apply/project stay bounded).
func (s *Server) expandReplayBounds(w *worldState) {
	if w == nil {
		return
	}
	var points [][2]int
	for _, o := range s.objects {
		if o.Kind == storage.ObjectEdit {
			deltas, err := decodeTerrainDeltas(o.Tiles)
			if err != nil {
				continue // applyTerrainEditRow logs/skips malformed rows
			}
			for _, d := range deltas {
				points = append(points, [2]int{d.X, d.Y})
			}
			continue
		}
		points = append(points, [2]int{o.HomeX, o.HomeY})
	}
	s.expandWorldBounds(w, points)
}

// expandWorldBounds grows the served rect in whole chunks (bounded to
// maxAbsorbExtend per side) to include every requested point that is
// within that safe reach. It preserves old rows verbatim and reports
// whether the rect changed.
func (s *Server) expandWorldBounds(w *worldState, points [][2]int) bool {
	if w == nil || w.ww <= 0 || w.wh <= 0 || len(w.tiles) == 0 || len(points) == 0 {
		return false
	}
	orig := w.rect()
	reqLeft, reqTop, reqRight, reqBottom := false, false, false, false
	newLeft, newTop := orig.left, orig.top
	newRight, newBottom := orig.right-1, orig.bottom-1
	for _, p := range points {
		x, y := p[0], p[1]
		switch {
		case x < orig.left && x >= orig.left-maxAbsorbExtend:
			if !reqLeft || x < newLeft {
				newLeft, reqLeft = x, true
			}
		case x >= orig.right && x < orig.right+maxAbsorbExtend:
			if !reqRight || x > newRight {
				newRight, reqRight = x, true
			}
		}
		switch {
		case y < orig.top && y >= orig.top-maxAbsorbExtend:
			if !reqTop || y < newTop {
				newTop, reqTop = y, true
			}
		case y >= orig.bottom && y < orig.bottom+maxAbsorbExtend:
			if !reqBottom || y > newBottom {
				newBottom, reqBottom = y, true
			}
		}
	}
	grew := false
	if reqLeft || reqTop {
		nx, ny := w.wx0, w.wy0
		if reqLeft {
			nx = newLeft
		}
		if reqTop {
			ny = newTop
		}
		if w.growRectTo(nx, ny) {
			grew = true
		}
	}
	if reqRight || reqBottom {
		nx, ny := w.wx0+w.ww-1, w.wy0+w.wh-1
		if reqRight {
			nx = newRight
		}
		if reqBottom {
			ny = newBottom
		}
		if w.growRectTo(nx, ny) {
			grew = true
		}
	}
	return grew
}

// resolveReplaySpawn validates the persisted spawn against the clamped
// record bounds and live walkability after edits; invalid/water spawns
// fall back to the main-region centroid (with a carved fallback when the
// world is all water).
func (s *Server) resolveReplaySpawn(w *worldState, spec *WorldSpec) {
	useSpec := spec != nil && (spec.SpawnX != 0 || spec.SpawnY != 0)
	if useSpec {
		inRecord := spec.SpawnX >= 0 && spec.SpawnY >= 0 &&
			spec.SpawnX < spec.WW && spec.SpawnY < spec.WH
		if inRecord && w.inRect(spec.SpawnX, spec.SpawnY) && w.walkableAt(spec.SpawnX, spec.SpawnY) {
			w.spawnX, w.spawnY = spec.SpawnX, spec.SpawnY
			return
		}
	} else if w.inRect(w.spawnX, w.spawnY) && w.walkableAt(w.spawnX, w.spawnY) {
		return // generated spawn survived terrain edits
	}

	sx, sy := w.pickSpawnAbs()
	if !w.walkableAt(sx, sy) {
		if !w.setTileAbsolute(sx, sy, tileField) {
			sx, sy = w.wx0, w.wy0
			_ = w.setTileAbsolute(sx, sy, tileField)
		}
	}
	w.spawnX, w.spawnY = sx, sy
	badX, badY := 0, 0
	if spec != nil {
		badX, badY = spec.SpawnX, spec.SpawnY
	}
	slog.Warn("persisted spawn outside bounds or not walkable — using the region centroid",
		"spawn", fmt.Sprintf("%d,%d", badX, badY),
		"used", fmt.Sprintf("%d,%d", sx, sy))
}

// reapplyAuthored re-stamps authored terrain edits then village gates on
// the live tiles (edits first, gates on top so intrinsic doors survive).
// Used by growth in both memory and persisted modes. Assumes the caller
// holds playersMu or is in boot replay.
func (s *Server) reapplyAuthored(w *worldState) {
	if s == nil || w == nil {
		return
	}
	for _, o := range s.objects {
		if o.Kind == storage.ObjectEdit {
			_ = s.applyTerrainEditRow(w, o)
		}
	}
	for _, o := range s.objects {
		if o.Kind == storage.ObjectVillage {
			w.stampGateTile(o.HomeX, o.HomeY)
		}
	}
	for _, o := range s.townRows {
		if o.Kind == storage.ObjectVillage {
			w.stampGateTile(o.HomeX, o.HomeY)
		}
	}
}

// decodeTerrainDeltas safely parses and validates one authored edit
// row's tile deltas (shared validation rejects controls/oversize lists).
func decodeTerrainDeltas(raw json.RawMessage) ([]terrainDelta, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if len(raw) > maxReplayObjectJSONBytes {
		return nil, fmt.Errorf("tiles exceed %d bytes", maxReplayObjectJSONBytes)
	}
	var deltas []terrainDelta
	if err := json.Unmarshal(raw, &deltas); err != nil {
		return nil, err
	}
	if len(deltas) == 0 {
		return nil, nil
	}
	if err := validateTerrainTiles(raw); err != nil {
		return nil, err
	}
	return deltas, nil
}

// applyTerrainEditRow applies one edit row's deltas at their absolute
// coordinates (negative coords included). Malformed rows are logged and
// skipped; the caller owns version bumps. Reports whether any tile
// actually changed.
func (s *Server) applyTerrainEditRow(w *worldState, o storage.WorldObject) bool {
	if w == nil {
		return false
	}
	deltas, err := decodeTerrainDeltas(o.Tiles)
	if err != nil {
		slog.Warn("skipping malformed terrain edit row",
			"id", o.ID, "name", o.Name, "err", err)
		return false
	}
	return applyTerrainDeltas(w, deltas)
}

// applyTerrainDeltas writes decoded edit deltas into the grid, bounds
// checking each absolute coordinate against the current served rect.
func applyTerrainDeltas(w *worldState, deltas []terrainDelta) bool {
	changed := false
	for _, d := range deltas {
		glyph := []rune(d.G)
		if len(glyph) == 0 {
			continue
		}
		lx, ly := d.X-w.wx0, d.Y-w.wy0
		if ly < 0 || ly >= len(w.tiles) {
			continue
		}
		row := []rune(w.tiles[ly])
		if lx < 0 || lx >= len(row) || row[lx] == glyph[0] {
			continue
		}
		row[lx] = glyph[0]
		w.tiles[ly] = string(row)
		changed = true
	}
	return changed
}

// project lands an object's anchor tile on the live terrain: when the
// authored anchor is water (or outside the served rect), probe a nearby
// walkable tile around it before falling back to the main region. This
// keeps negative-authored anchors near their absolute home instead of
// relocating them to spawn.
func project(w *worldState, o storage.WorldObject) (int, int) {
	if w == nil {
		return o.HomeX, o.HomeY
	}
	x, y := o.HomeX, o.HomeY
	if w.walkableAt(x, y) {
		return x, y
	}
	if px, py, ok := nearestWalkableInRect(w, x, y); ok {
		return px, py
	}
	if len(w.region) > 0 {
		return w.pickRegionSpot(w.spawnX, w.spawnY, 3)
	}
	if w.walkableAt(w.spawnX, w.spawnY) {
		return w.spawnX, w.spawnY
	}
	if w.setTileAbsolute(w.spawnX, w.spawnY, tileField) {
		return w.spawnX, w.spawnY
	}
	if w.setTileAbsolute(w.wx0, w.wy0, tileField) {
		return w.wx0, w.wy0
	}
	return w.spawnX, w.spawnY
}

// nearestWalkableInRect spiral-probes rings around an in-rect anchor for
// the closest walkable tile (deterministic Chebyshev order). Out-of-rect
// anchors return false without scanning.
func nearestWalkableInRect(w *worldState, ax, ay int) (int, int, bool) {
	if !w.inRect(ax, ay) {
		return 0, 0, false
	}
	for r := 0; r <= projectProbeRadius; r++ {
		for dy := -r; dy <= r; dy++ {
			for dx := -r; dx <= r; dx++ {
				if abs(dx) != r && abs(dy) != r {
					continue
				}
				x, y := ax+dx, ay+dy
				if !w.inRect(x, y) || !w.walkableAt(x, y) {
					continue
				}
				return x, y, true
			}
		}
	}
	return 0, 0, false
}

// applyTerrainEdit writes one authored terrain tweak (kind=edit rows
// carry glyph patches like [{"x":y,"y":n,"g":"T"}]) into the grid,
// origin-aware because the infinite plane may be serving a rect that
// doesn't start at 0,0. Negative/near-outside deltas grow the bounded
// rect first (preserving authored negative coordinates); far deltas are
// skipped safely.
func (s *Server) applyTerrainEdit(o storage.WorldObject) {
	if s == nil || s.state == nil {
		return
	}
	w := s.state
	deltas, err := decodeTerrainDeltas(o.Tiles)
	if err != nil {
		slog.Warn("skipping malformed terrain edit row",
			"id", o.ID, "name", o.Name, "err", err)
		return
	}
	points := make([][2]int, 0, len(deltas))
	for _, d := range deltas {
		points = append(points, [2]int{d.X, d.Y})
	}
	grew := s.expandWorldBounds(w, points)
	if grew {
		// Re-stamp existing authored content over the newly generated bands.
		s.reapplyAuthored(w)
		w.recomputeRegion(w.spawnX, w.spawnY)
	}
	changed := applyTerrainDeltas(w, deltas)
	if changed || grew {
		w.changed()
	}
}

// groupStats pulls count/level out of an enemy_group payload ("data"
// jsonb: {"count":2,"level":1}) with benign defaults, clamped.
func groupStats(o storage.WorldObject) (int, int) {
	var d struct {
		Count int `json:"count"`
		Level int `json:"level"`
	}
	_ = json.Unmarshal(o.Payload, &d)
	return clamp(d.Count, 1, 12), clamp(d.Level, 1, 99)
}
