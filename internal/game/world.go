package game

// The world: one bounded field drawn as ASCII. Terrain comes from a
// coarse noise grid blurred with a separable Gaussian — ' ' renders
// water (impassable), everything else is walkable. All interactive
// dots (enemies, the merchant) live on walkable tiles of the largest
// connected land region, so nothing in the world is unreachable.
//
// Dimensions are dynamic: the world re-generates at the terminal's
// size (Resize), so the playable area fills the visible space.
// WorldW/WorldH are the default size and the test fixture's size.

const (
	// WorldW/WorldH are the default world bounds in tiles — the
	// zoomed-out grid the game plays on until a terminal says otherwise.
	WorldW = 40
	WorldH = 12

	// dim caps keep pathological terminals from exploding the state.
	// Min sizes: beneath these the layout falls apart; the UI gates
	// resize calls, but the server clamps too.
	MinW = 24
	MinH = 8
	MaxW = 120
	MaxH = 60

	// maxAbsorbExtend caps how far a single growth step may extend the
	// served rect per side (in tiles). Normal movement only crosses one
	// fresh band; the cap keeps a malicious persisted anchor or huge
	// move delta from forcing an enormous terrain allocation.
	maxAbsorbExtend = 8 * chunkSize
)

// World is the UI-facing snapshot of the terrain and its dots.
type World struct {
	W, H             int // the served rect's SPAN (grows as players roam)
	OriginX, OriginY int // absolute coords of Tiles[0][0]
	Version          uint64
	Tiles            []string
	Dots             []Dot
	SpawnX, SpawnY   int
}

// Dot is one rendered world marker — a group of enemies shares one dot
// in the zoomed-out view; the merchant renders at their own tile.
type Dot struct {
	X, Y  int
	Kind  string // "enemy" | "npc" | "npc_town" | "player_town"
	Role  string // the town roster's npc type ("innkeep" | "villager" | ...)
	Count int
	Name  string
	Wares []string // storekeep counters: refs into the item registry
	ObjID int64    // authored row (tool placements; 0 = autoplay dot)
}

// dim clamps requested world dims to the play range.
func dim(v, lo, hi int) int {
	return clamp(v, lo, hi)
}

// blurKernel is a normalized 1D Gaussian applied horizontally then
// vertically; two passes turn the coarse noise into rolling land.
// The kernel is a fixed-width array so blurKernelRadius and blurMargin
// (terrain.go) are compile-time tied to its real reach: two passes per
// axis * radius taps.
const (
	blurKernelRadius = 2
	blurKernelTaps   = 2*blurKernelRadius + 1
)

var blurKernel = [blurKernelTaps]float64{0.05, 0.25, 0.40, 0.25, 0.05}

const (
	// terrain glyphs. Water is the blank space glyph: the field reads
	// as dark land gaps over a lake.
	tileWater  = ' '
	tileShore  = '.'
	tileField  = ','
	tileForest = '·'
	// tileGate is the town gate (町, machi — the town kanji). It
	// paints TWO terminal cells wide; the UI's slice renderer does
	// width-aware math for it (see internal/ui game.go). Walkable —
	// the future enter-town tile (nothing uses it yet beyond paint).
	tileGate = '町'
)

// blur2D runs the separable blur over a float field.
func blur2D(field [][]float64, kernel []float64) [][]float64 {
	h := len(field)
	if h == 0 || len(kernel) == 0 {
		return nil
	}
	w := len(field[0])
	if w == 0 {
		return make([][]float64, h)
	}
	hor := make([][]float64, h)
	for y := 0; y < h; y++ {
		hor[y] = make([]float64, w)
		for x := 0; x < w; x++ {
			acc := 0.0
			for k, kw := range kernel {
				sx := clamp(x+k-len(kernel)/2, 0, w-1)
				if y < len(field) && sx < len(field[y]) {
					acc += field[y][sx] * kw
				}
			}
			hor[y][x] = acc
		}
	}
	out := make([][]float64, h)
	for y := 0; y < h; y++ {
		out[y] = make([]float64, w)
		for x := 0; x < w; x++ {
			acc := 0.0
			for k, kw := range kernel {
				sy := clamp(y+k-len(kernel)/2, 0, h-1)
				acc += hor[sy][x] * kw
			}
			out[y][x] = acc
		}
	}
	return out
}

// upsample stretches src to w×h by nearest-neighbour sampling; the
// blur rounds out the steps.
func upsample(src [][]float64, w, h int) [][]float64 {
	if len(src) == 0 || len(src[0]) == 0 || w <= 0 || h <= 0 {
		return nil
	}
	out := make([][]float64, h)
	for y := 0; y < h; y++ {
		out[y] = make([]float64, w)
		for x := 0; x < w; x++ {
			out[y][x] = src[y*len(src)/h][x*len(src[0])/w]
		}
	}
	return out
}

// heightGlyph thresholds the blurred heightmap. Water claims the low
// end; retune the cut points here when balancing.
func heightGlyph(h float64) rune {
	switch {
	case h < 0.42:
		return tileWater
	case h < 0.47:
		return tileShore
	case h < 0.72:
		return tileField
	default:
		return tileForest
	}
}

func walkable(tiles []string, x, y int) bool {
	if x < 0 || y < 0 || y >= len(tiles) || x >= len([]rune(tiles[y])) {
		return false
	}
	return []rune(tiles[y])[x] != tileWater
}

// TileGate is the exported gate glyph (町) — the world's canonical
// authoring kanji; the UI renders it as a 1-cell '#' block (wide-cell
// paint is ambiguous across SSH clients).
const TileGate = tileGate

// tileSeen allocates a visited matrix matching the widest tile row
// (ragged-safe: short/empty rows simply never report walkable cells).
func tileSeen(tiles []string) [][]bool {
	hh := len(tiles)
	if hh == 0 {
		return nil
	}
	ww := 0
	for _, row := range tiles {
		if n := len([]rune(row)); n > ww {
			ww = n
		}
	}
	if ww == 0 {
		return nil
	}
	seen := make([][]bool, hh)
	for y := range seen {
		seen[y] = make([]bool, ww)
	}
	return seen
}

// floodRegion returns the 4-connected walkable component containing
// start (LOCAL tile coords), marking it in seen. Empty/ragged tiles are
// guarded by walkable.
func floodRegion(tiles []string, start [2]int, seen [][]bool) [][2]int {
	if len(seen) == 0 || !walkable(tiles, start[0], start[1]) {
		return nil
	}
	var cells [][2]int
	frontier := [][2]int{start}
	for len(frontier) > 0 {
		c := frontier[len(frontier)-1]
		frontier = frontier[:len(frontier)-1]
		cx, cy := c[0], c[1]
		if !walkable(tiles, cx, cy) || seen[cy][cx] {
			continue
		}
		seen[cy][cx] = true
		cells = append(cells, c)
		for _, d := range [4][2]int{{1, 0}, {-1, 0}, {0, 1}, {0, -1}} {
			frontier = append(frontier, [2]int{cx + d[0], cy + d[1]})
		}
	}
	return cells
}

// largestRegionSeen returns the largest still-unseen land component
// using an already-allocated visited matrix.
func largestRegionSeen(tiles []string, seen [][]bool) [][2]int {
	best := [][2]int(nil)
	for y := 0; y < len(tiles); y++ {
		for x := 0; x < len(seen[y]); x++ {
			if !walkable(tiles, x, y) || seen[y][x] {
				continue
			}
			cells := floodRegion(tiles, [2]int{x, y}, seen)
			if len(cells) > len(best) {
				best = cells
			}
		}
	}
	return best
}

// mainRegion returns the largest connected land region's tiles (LOCAL
// coords) — the no-dead-ends guarantee: spawn, merchant and enemies
// all place on it. Empty/ragged tile slices return nil rather than
// panicking.
func mainRegion(tiles []string) [][2]int {
	seen := tileSeen(tiles)
	if len(seen) == 0 {
		return nil
	}
	return largestRegionSeen(tiles, seen)
}

// rectBounds is the served rect in absolute coordinates (right/bottom
// exclusive).
type rectBounds struct {
	left, top, right, bottom int
}

// rect returns the current served rect's bounds.
func (w *worldState) rect() rectBounds {
	return rectBounds{w.wx0, w.wy0, w.wx0 + w.ww, w.wy0 + w.wh}
}

// inRect reports whether an absolute tile lies inside the served rect.
func (w *worldState) inRect(x, y int) bool {
	return x >= w.wx0 && x < w.wx0+w.ww && y >= w.wy0 && y < w.wy0+w.wh
}

// setTileAbsolute writes one glyph at an absolute tile inside the
// served rect, reporting whether the stored glyph changed.
func (w *worldState) setTileAbsolute(x, y int, g rune) bool {
	lx, ly := x-w.wx0, y-w.wy0
	if ly < 0 || ly >= len(w.tiles) {
		return false
	}
	row := []rune(w.tiles[ly])
	if lx < 0 || lx >= len(row) || row[lx] == g {
		return false
	}
	row[lx] = g
	w.tiles[ly] = string(row)
	return true
}

// ensureWalkableAt returns (x,y) if walkable, otherwise carves field
// there inside the served rect and falls back to the rect origin when
// the coordinate is out of bounds. Used by spawn/replay fallbacks.
func (w *worldState) ensureWalkableAt(x, y int) (int, int) {
	if w.walkableAt(x, y) {
		return x, y
	}
	if !w.setTileAbsolute(x, y, tileField) {
		x, y = w.wx0, w.wy0
		_ = w.setTileAbsolute(x, y, tileField)
	}
	return x, y
}

// carveWaterAbsolute replaces a water tile with g inside the served
// rect, reporting whether anything changed.
func (w *worldState) carveWaterAbsolute(x, y int, g rune) bool {
	if !w.inRect(x, y) {
		return false
	}
	if w.tileAt(x, y) != tileWater {
		return false
	}
	return w.setTileAbsolute(x, y, g)
}

// stampGateTile paints a village's intrinsic gate mark directly (the
// caller owns rect growth/region recompute, avoiding absorb recursion).
func (w *worldState) stampGateTile(x, y int) bool {
	return w.setTileAbsolute(x, y, tileGate)
}

// recomputeRegion recalculates w.region in ABSOLUTE coordinates. It
// prefers the connected component containing the preferred origin
// (spawn/player origin) so a fresh disconnected continent can never
// steal the dot-placement region from spawn; when the origin is not on
// land it falls back to the largest component. An all-water rect gets
// a carved fallback tile so callers (pickRegionSpot/Intn) never see an
// empty region.
func (w *worldState) recomputeRegion(preferX, preferY int) {
	if w == nil {
		return
	}
	if len(w.tiles) == 0 || w.ww <= 0 || w.wh <= 0 {
		w.region = nil
		return
	}
	var cells [][2]int
	seen := tileSeen(w.tiles)
	if len(seen) > 0 {
		lx, ly := preferX-w.wx0, preferY-w.wy0
		if walkable(w.tiles, lx, ly) {
			cells = floodRegion(w.tiles, [2]int{lx, ly}, seen)
		} else {
			cells = largestRegionSeen(w.tiles, seen)
		}
	}
	if len(cells) == 0 {
		// Degenerate all-water rect: carve a walkable fallback tile so
		// region-based placement can never hit Intn(0).
		fx, fy := preferX, preferY
		if !w.inRect(fx, fy) {
			fx, fy = w.wx0, w.wy0
		}
		if !w.setTileAbsolute(fx, fy, tileField) {
			fx, fy = w.wx0, w.wy0
			_ = w.setTileAbsolute(fx, fy, tileField)
		}
		cells = [][2]int{{fx - w.wx0, fy - w.wy0}}
	}
	out := make([][2]int, len(cells))
	for i, c := range cells {
		out[i] = [2]int{c[0] + w.wx0, c[1] + w.wy0}
	}
	w.region = out
}

// regionContains reports whether the current absolute region includes
// (x,y).
func (w *worldState) regionContains(x, y int) bool {
	for _, c := range w.region {
		if c[0] == x && c[1] == y {
			return true
		}
	}
	return false
}

// pickSpawnAbs is the absolute-coordinate wrapper around pickSpawn.
func (w *worldState) pickSpawnAbs() (int, int) {
	sx, sy := pickSpawn(w.tiles, w.ww, w.wh)
	return sx + w.wx0, sy + w.wy0
}

// pickSpawn returns the main-region tile nearest its centroid. On an
// all-water board it carves a walkable fallback tile at local (0,0)
// when possible (load paths also re-check/carve the returned tile).
func pickSpawn(tiles []string, _, _ int) (int, int) {
	cells := mainRegion(tiles)
	if len(cells) == 0 {
		// degenerate all-water world: carve a fallback tile so the
		// returned spawn is walkable even before landSpawnRing runs
		if len(tiles) > 0 {
			row := []rune(tiles[0])
			if len(row) > 0 && row[0] == tileWater {
				row[0] = tileField
				tiles[0] = string(row)
			}
		}
		return 0, 0
	}

	// the region member nearest its centroid
	cx, cy := 0, 0
	for _, c := range cells {
		cx += c[0]
		cy += c[1]
	}
	cx, cy = cx/len(cells), cy/len(cells)
	sx, sy, bestd := cells[0][0], cells[0][1], 1<<30
	for _, c := range cells {
		if d := abs(c[0]-cx) + abs(c[1]-cy); d < bestd {
			sx, sy, bestd = c[0], c[1], d
		}
	}
	return sx, sy
}

// (randomWalkable retired — the live world answers via walkableAt)
func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}
