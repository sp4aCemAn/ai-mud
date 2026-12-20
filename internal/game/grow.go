package game

import "strings"

// absorbInto absorbs the absolute tile (nx, ny) into the world grid:
// growth happens in whole chunks per direction (only the FRESH bands
// are generated — old tiles are copied verbatim), absolute coordinates
// never shift, and authored terrain edits/gates re-apply after the
// rebuild in BOTH memory and persisted modes (the world stays honest).
// Growth is bounded per call so a huge move delta or persisted anchor
// cannot trigger an unbounded allocation.
func (s *Server) absorbInto(nx, ny, dx, dy int) {
	w := s.state
	if w == nil {
		return
	}
	old := w.rect()
	if !w.growRectTo(nx, ny) {
		return // inside the served rect (or beyond the safety bound)
	}

	// absolute coordinates NEVER shift — the rect moves around the
	// world; players, enemies and dots keep their tile positions.
	// Authored terrain edits + gates survive the rebuild on top in
	// memory mode too (previously only persisted worlds re-applied).
	s.reapplyAuthored(w)

	// Guarantee the roam: a landing beach runs through the FRESH band
	// along the step's direction so an unbroken ocean wall at the seam
	// cannot pin the player. Only newly generated bands are carved —
	// old terrain is never terraformed by a diagonal growth step.
	w.guaranteeBeach(old, nx, ny, dx, dy)

	// Recompute after carving so guaranteed beach cells are part of
	// the region and a disconnected fresh continent cannot steal the
	// region from spawn.
	w.recomputeRegion(w.spawnX, w.spawnY)
	w.changed()
}

// growRectTo grows the served rect in whole chunks to include absolute
// tile (nx, ny), generating only fresh bands and preserving old rows
// verbatim. It refuses targets farther than maxAbsorbExtend per side so
// a huge coordinate cannot force a giant allocation. Reports whether
// the rect grew.
func (w *worldState) growRectTo(nx, ny int) bool {
	if w == nil || w.ww <= 0 || w.wh <= 0 || len(w.tiles) == 0 {
		return false
	}
	left, top := w.wx0, w.wy0
	right, bottom := w.wx0+w.ww, w.wy0+w.wh
	if nx >= left && nx < right && ny >= top && ny < bottom {
		return false // inside; nothing to grow
	}
	// Bound the target relative to the current rect before doing any
	// chunk-align multiplication/allocation.
	if nx < left-maxAbsorbExtend || nx >= right+maxAbsorbExtend ||
		ny < top-maxAbsorbExtend || ny >= bottom+maxAbsorbExtend {
		return false
	}
	if nx < left {
		left = floorDiv(nx, chunkSize) * chunkSize
	}
	if ny < top {
		top = floorDiv(ny, chunkSize) * chunkSize
	}
	if nx >= right {
		right = (floorDiv(nx, chunkSize) + 1) * chunkSize
	}
	if ny >= bottom {
		bottom = (floorDiv(ny, chunkSize) + 1) * chunkSize
	}
	if left == w.wx0 && top == w.wy0 && right == w.wx0+w.ww && bottom == w.wy0+w.wh {
		return false
	}
	if right <= left || bottom <= top {
		return false
	}

	// build the new rows: fresh chunk bands west/east + the preserved
	// old row in the middle; north/south row bands are all-new rows
	rows := make([]string, bottom-top)
	for y := top; y < bottom; y++ {
		oldY := y - w.wy0 // the row's index in the OLD grid (abs)
		var b strings.Builder
		if oldY < 0 || oldY >= len(w.tiles) {
			// a brand-new row band (north/south): full-width fresh band
			b.WriteString(bandRow(w, y, left, right-1))
		} else {
			if left < w.wx0 { // west band (may span chunks)
				b.WriteString(bandRow(w, y, left, w.wx0-1))
			}
			b.WriteString(w.tiles[oldY])
			if w.wx0+w.ww <= right-1 { // east band
				b.WriteString(bandRow(w, y, w.wx0+w.ww, right-1))
			}
		}
		rows[y-top] = b.String()
	}

	w.tiles = rows
	w.wx0, w.wy0 = left, top
	w.ww, w.wh = right-left, bottom-top
	return true
}

// guaranteeBeach carves a walkable strip through the fresh band(s) in
// the step's direction using absolute band coordinates derived from the
// pre-growth rect. It only touches fresh tiles (never old terrain), so
// diagonal growth no longer terraforms old terrain far from the seam.
func (w *worldState) guaranteeBeach(old rectBounds, nx, ny, dx, dy int) {
	fresh := w.rect()
	carve := func(x, y int) {
		_ = w.carveWaterAbsolute(x, y, tileField)
	}
	if dx < 0 && fresh.left < old.left {
		// west fresh band: cols [fresh.left..old.left-1], rows ny±2
		for x := fresh.left; x < old.left; x++ {
			for yy := ny - 2; yy <= ny+2; yy++ {
				carve(x, yy)
			}
		}
	}
	if dx > 0 && fresh.right > old.right {
		// east fresh band: cols [old.right..fresh.right-1], rows ny±2
		for x := old.right; x < fresh.right; x++ {
			for yy := ny - 2; yy <= ny+2; yy++ {
				carve(x, yy)
			}
		}
	}
	if dy < 0 && fresh.top < old.top {
		// north fresh band: rows [fresh.top..old.top-1], cols nx±2
		for yy := fresh.top; yy < old.top; yy++ {
			for x := nx - 2; x <= nx+2; x++ {
				carve(x, yy)
			}
		}
	}
	if dy > 0 && fresh.bottom > old.bottom {
		// south fresh band: rows [old.bottom..fresh.bottom-1], cols nx±2
		for yy := old.bottom; yy < fresh.bottom; yy++ {
			for x := nx - 2; x <= nx+2; x++ {
				carve(x, yy)
			}
		}
	}
}

// landSpawnRing guarantees the spawn tile and its 4-neighborhood are
// land: the centroid pick can sit on a 1-tile tongue surrounded by lake
// (which pinned the SSH movement smoke deterministically), and roams
// need a walkable direction out of spawn the moment they connect. It
// also carves the spawn tile itself for all-water fallback worlds,
// refreshes the region, and avoids a version bump when nothing changed.
func (s *Server) landSpawnRing() {
	w := s.state
	if w == nil {
		return
	}
	changed := false
	land := func(x, y int) {
		if w.carveWaterAbsolute(x, y, tileField) {
			changed = true
		}
	}
	land(w.spawnX, w.spawnY)
	land(w.spawnX, w.spawnY-1)
	land(w.spawnX, w.spawnY+1)
	land(w.spawnX-1, w.spawnY)
	land(w.spawnX+1, w.spawnY)
	if changed {
		w.recomputeRegion(w.spawnX, w.spawnY)
		w.changed()
	}
}

// bandRow assembles one absolute row's glyph string across [left..right]
// from the chunk generator (all fresh band content).
func bandRow(w *worldState, y, left, right int) string {
	if w.flat { // debug mode: growth lands as empty floor too
		return strings.Repeat(",", right-left+1)
	}
	var b strings.Builder
	for x := left; x <= right; x++ {
		ccx, ccy := chunkOf(x, y)
		chunk := genChunk(w.seed, w.chunks, ccx, ccy)
		b.WriteRune([]rune(chunk[floorMod(y, chunkSize)])[floorMod(x, chunkSize)])
	}
	return b.String()
}
