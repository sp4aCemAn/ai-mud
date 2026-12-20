package game

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/sp4aceman/ai-mud/internal/storage"
)

// maxTownNPCs caps one village's authored roster (owner default: <=32).
// Older/oversized rows are truncated deterministically at read time.
const maxTownNPCs = 32

// townVersionSeq hands out collision-safe monotonic render versions for
// every TownState across the process. Versions are ephemeral (render
// cache invalidation only), never persisted; a monotonic counter avoids
// the old TW/TH/population arithmetic collisions between distinct towns
// and never rewinds.
var townVersionSeq atomic.Uint64

// Towns are nested coordinate spaces: one authored `village` row
// materializes as a deterministic, fixed-size grid. The row is the
// authoritative spec — nothing here opens SQL or persists runtime tile
// mutations (the grid rebuilds identically from the row at every boot).
// TownState is shared read-mostly across every player in it;
// per-player state (convos, stays) lives on Player (slice 3/4).

// townDims clamps the authored radius into a fixed town rect: never
// resized, never regenerated — a town is a town.
func townDims(o storage.WorldObject) (townW, townH int) {
	// Clamp the authored radius BEFORE the arithmetic: persisted/legacy
	// rows may carry huge or negative values that would otherwise
	// overflow the fixed town rect.
	r := clamp(o.Radius, 0, maxReplayObjectRadius)
	tw := r*2 + 5
	if tw < 11 {
		tw = 11
	}
	if tw > 49 {
		tw = 49
	}
	th := 7
	if r > 4 {
		th = r + 3
	}
	if th > 19 {
		th = 19
	}
	return tw, th
}

// TownState is one loaded town: a fixed grid with NPC dots.
type TownState struct {
	ID     int64 // the village's world_objects row id
	Name   string
	TW, TH int
	Tiles  []string
	Dots   []Dot // NPC roster (shared; never roams)

	// NPCConvo: authored per-NPC talk lines (keyed by the npc NAME;
	// populated from the row's `convo` entries)
	NPCConvo map[string][]TalkLine

	EntryX, EntryY int // inside the door (where you materialize)
	ExitX, ExitY   int // the doorway tile: stepping back through it exits

	// StayCost is the innkeeper's bed price for this town (from the
	// authored payload's optional "stay_cost"; default stayCost).
	StayCost    int
	stayCostSet bool // authored stay_cost present (explicit 0 = free bed)

	// version is the collision-safe monotonic render version for this
	// town snapshot; versionSig is the exact state signature last
	// stamped. Both are guarded by playersMu (built during lock-taking
	// townOrBuild or single-threaded tests).
	version    uint64
	versionSig string
}

// townWalkable is the town's own walk check (walls + water block).
func townWalkable(t *TownState, x, y int) bool {
	if t == nil {
		return false
	}
	if x < 0 || y < 0 || y >= len(t.Tiles) || x >= len([]rune(t.Tiles[y])) {
		return false
	}
	return []rune(t.Tiles[y])[x] != tileWater && []rune(t.Tiles[y])[x] != '╬'
}

// buildTown turns an authored village row into the deterministic grid:
// walled rect, one gate doorway on the west rim, authored interior
// patches applied over the base plate, NPC dots projected walkable.
// The package-level wrapper uses a fresh isolated registry (legacy
// callers/tests); Server paths call buildTownWith with their own scope.
func buildTown(o storage.WorldObject) *TownState {
	return buildTownWith(o, newItemRegistry())
}

// buildTownWith is the per-Server builder: local goods register into the
// Server's own ItemRegistry and wares resolve within that same scope, so
// two servers/worlds never share or leak catalogs.
func buildTownWith(o storage.WorldObject, reg *ItemRegistry) *TownState {
	if reg == nil {
		reg = newItemRegistry()
	}
	tw, th := townDims(o)
	t := &TownState{ID: o.ID,
		Name: sanitizeFreeText(o.Name, displayNameMaxRunes),
		TW:   tw, TH: th,
		Tiles:    make([]string, th),
		StayCost: stayCost}

	// base plate: walkable floor, fenced by walls on the rim
	for y := 0; y < th; y++ {
		b := []rune(strings.Repeat(",", tw))
		if y == 0 || y == th-1 {
			b = []rune(strings.Repeat("╬", tw))
		} else {
			b[0], b[tw-1] = '╬', '╬'
		}
		t.Tiles[y] = string(b)
	}

	// the west rim's mid tile is the DOOR back out; Entry sits one east
	t.ExitX, t.ExitY = 0, th/2
	t.EntryX, t.EntryY = 1, th/2
	// paint the doorway as a gap in the rim (visual '=' door face)
	col := []rune(t.Tiles[t.ExitY])
	col[t.ExitX] = '='
	t.Tiles[t.ExitY] = string(col)

	// authored interior patches — same glyph-switch edits as the world
	var deltas []struct {
		X int    `json:"x"`
		Y int    `json:"y"`
		G string `json:"g"`
	}

	if len(o.Tiles) > 0 {
		if err := json.Unmarshal(o.Tiles, &deltas); err != nil {
			slog.Warn("village tiles malformed; using base layout",
				"id", o.ID, "name", t.Name, "err", err)
		}
	}
	if len(deltas) > maxTerrainEditTiles {
		slog.Warn("village tile patches over limit; extra ignored",
			"id", o.ID, "name", t.Name, "patches", len(deltas), "max", maxTerrainEditTiles)
		deltas = deltas[:maxTerrainEditTiles]
	}
	for _, d := range deltas {
		if d.X < 1 || d.X >= tw-1 || d.Y < 1 || d.Y >= th-1 {
			continue // interior patches only: the rim stays a fence
		}
		if !utf8.ValidString(d.G) {
			continue
		}
		g := []rune(d.G)
		if len(g) == 0 || unicode.IsControl(g[0]) {
			continue // never paint controls/escapes into the town grid
		}
		col := []rune(t.Tiles[d.Y])
		col[d.X] = g[0]
		t.Tiles[d.Y] = string(col)
	}

	// guarantee the doors before the roster is placed so an authored
	// water patch can never turn the doorway into an NPC/wall conflict
	forceTownLand(t, t.EntryX, t.EntryY)
	forceTownLand(t, t.EntryX+1, t.EntryY)
	forceTownLand(t, t.ExitX+1, t.ExitY)
	forceTownLand(t, t.ExitX+2, t.ExitY)

	// NPC roster from the payload:
	// {"npcs":[{"type":"innkeep","name":"...","x":n,"y":n,
	//           "convo":[{"text":"...","quest":{...}}]}]}
	// stay_cost is an optional authored inn price (default stayCost).
	var payload struct {
		Items    []ItemSpec `json:"items"`
		StayCost *int       `json:"stay_cost"`
		NPCs     []struct {
			Type  string     `json:"type"`
			Name  string     `json:"name"`
			X     int        `json:"x"`
			Y     int        `json:"y"`
			Wares []string   `json:"wares"`
			Convo []TalkLine `json:"convo"`
		} `json:"npcs"`
	}
	if len(o.Payload) > 0 {
		if err := json.Unmarshal(o.Payload, &payload); err != nil {
			slog.Warn("village payload malformed; using safe defaults",
				"id", o.ID, "name", t.Name, "err", err)
		}
	}
	if payload.StayCost != nil {
		t.stayCostSet = true
		cost := *payload.StayCost
		if cost < 0 {
			slog.Warn("village stay_cost negative; using default",
				"id", o.ID, "name", t.Name, "cost", cost)
			cost = stayCost
		}
		if cost > maxStayCost {
			cost = maxStayCost
		}
		t.StayCost = cost
	}

	// town-local goods (slice 5 / WP-14): data.items registers into this
	// Server's registry; the namespace rule + collision checks make ids
	// unique, and read-path defense skips/logs malformed persisted rows.
	reg.replaceTownItems(t.Name, payload.Items)

	t.NPCConvo = make(map[string][]TalkLine)
	seenNames := make(map[string]bool, len(payload.NPCs))
	for _, npc := range payload.NPCs {
		if len(t.Dots) >= maxTownNPCs {
			slog.Warn("town roster capped; extra npcs ignored",
				"id", o.ID, "name", t.Name, "cap", maxTownNPCs)
			break
		}
		// defense-in-depth for authored/persisted rows: tool-write
		// validation rejects unsafe names, older rows sanitize here.
		name := sanitizeFreeText(npc.Name, displayNameMaxRunes)
		role := sanitizeFreeText(npc.Type, displayNameMaxRunes)
		if name == "" {
			name = role
		}
		if name == "" {
			name = "villager"
		}
		// One roster entry per name: duplicate authored names must never
		// silently share one NPCConvo/narrKey namespace.
		if seenNames[name] {
			slog.Warn("duplicate town npc name skipped",
				"id", o.ID, "town", t.Name, "npc", name)
			continue
		}
		x, y := npc.X, npc.Y
		if !townCanHostNPC(t, x, y) {
			fx, fy, ok := townFreeSpotOK(t, npc.X, npc.Y)
			if !ok {
				slog.Warn("town has no free tile for npc; skipped",
					"id", o.ID, "town", t.Name, "npc", name)
				continue
			}
			x, y = fx, fy
		}
		seenNames[name] = true
		dot := Dot{X: x, Y: y, Kind: "npc_town",
			Role: role, Name: name, Count: 1}
		// unknown authored refs never land (a GM typo must never
		// block a town); the counter just shows less
		for _, ref := range npc.Wares {
			if !reg.knownItem(ref) {
				slog.Warn("village wares ref unknown, dropping", "town", t.Name, "ref", ref)
				continue
			}
			dot.Wares = append(dot.Wares, ref)
		}
		t.Dots = append(t.Dots, dot)
		if len(npc.Convo) > 0 {
			t.NPCConvo[name] = npc.Convo
		}
	}

	// initial collision-safe render version + exact state signature
	t.version = nextTownVersion()
	t.versionSig = townStateSignature(t, nil)

	slog.Info("town built", "id", t.ID, "name", t.Name,
		"size", fmt.Sprintf("%dx%d", t.TW, t.TH), "npcs", len(t.Dots))
	return t
}

// nextTownVersion hands out the next process-wide monotonic town version.
func nextTownVersion() uint64 {
	return townVersionSeq.Add(1)
}

// isTownDoorTile reports whether (x,y) is the exit doorway or the
// materialization tile: no roster NPC may occupy traffic tiles.
func isTownDoorTile(t *TownState, x, y int) bool {
	if t == nil {
		return false
	}
	if y == t.ExitY && (x == t.ExitX || x == t.EntryX) {
		return true
	}
	return y == t.EntryY && x == t.EntryX
}

// townCanHostNPC reports whether (x,y) is an in-bounds, walkable,
// non-door, dot-free tile suitable for a roster NPC.
func townCanHostNPC(t *TownState, x, y int) bool {
	if t == nil || !townWalkable(t, x, y) || isTownDoorTile(t, x, y) {
		return false
	}
	for _, d := range t.Dots {
		if d.X == x && d.Y == y {
			return false
		}
	}
	return true
}

// townFreeSpot probes a spiral around an anchor for a walkable, dot-free,
// non-door tile; falls back to a deterministic full-grid scan. Returns
// (-1,-1) when the entire grid is genuinely full.
func townFreeSpot(t *TownState, sx, sy int) (int, int) {
	x, y, ok := townFreeSpotOK(t, sx, sy)
	if !ok {
		return -1, -1
	}
	return x, y
}

func townFreeSpotOK(t *TownState, sx, sy int) (int, int, bool) {
	if t == nil || t.TW <= 0 || t.TH <= 0 {
		return 0, 0, false
	}
	// Clamp the probe anchor into the grid so huge/negative authored
	// coords cannot scan off-grid or overflow the spiral offsets.
	if sx < 0 {
		sx = 0
	} else if sx >= t.TW {
		sx = t.TW - 1
	}
	if sy < 0 {
		sy = 0
	} else if sy >= t.TH {
		sy = t.TH - 1
	}
	for r := 0; r <= t.TW+t.TH; r++ {
		for dy := -r; dy <= r; dy++ {
			for dx := -r; dx <= r; dx++ {
				if dx != r && dx != -r && dy != r && dy != -r {
					continue // spiral rim only
				}
				x, y := sx+dx, sy+dy
				if townCanHostNPC(t, x, y) {
					return x, y, true
				}
			}
		}
	}
	// Deterministic full-grid fallback (covers anchors separated from
	// the only remaining free tile by a ring of walls/water/dots).
	for y := 0; y < t.TH; y++ {
		for x := 0; x < t.TW; x++ {
			if townCanHostNPC(t, x, y) {
				return x, y, true
			}
		}
	}
	return 0, 0, false
}

// forceTownLand overwrites water with field (the door-ramp guarantee).
func forceTownLand(t *TownState, x, y int) {
	if x < 0 || y < 0 || y >= len(t.Tiles) || x >= len([]rune(t.Tiles[y])) {
		return
	}
	if col := []rune(t.Tiles[y]); col[x] == tileWater {
		col[x] = tileField
		t.Tiles[y] = string(col)
	}
}

// townOrBuild resolves a loaded TownState, building it lazily from its
// authored row (the villages registry is seeded at boot replay). Safe
// on nil/empty registries.
func (s *Server) townOrBuild(townID int64) *TownState {
	if s == nil {
		return nil
	}
	if t, ok := s.towns[townID]; ok && t != nil {
		return t
	}
	if s.townRows == nil {
		return nil
	}
	row, ok := s.townRows[townID]
	if !ok {
		return nil
	}
	t := buildTownWith(row, s.itemRegistry())
	if s.towns == nil {
		s.towns = make(map[int64]*TownState)
	}
	s.towns[townID] = t
	return t
}

// registerTown seeds (or refreshes) the villages registry with an
// authored row — used by the boot replay and by the runtime tool
// surface, so every village row is equally enterable. A refreshed row
// (tool PATCH) retires its counters and town-bound player overlays
// too: the store keeper's stale wares never outlive the row (a warm
// state rebuilds from the fresh row, and the next bump re-opens the
// fresh counter).
func (s *Server) registerTown(row storage.WorldObject) {
	if s == nil {
		return
	}
	if s.townRows == nil {
		s.townRows = make(map[int64]storage.WorldObject)
	}
	// A refreshed/renamed row retires its prior local-item scope; the
	// fresh build re-registers the current payload's valid goods.
	if old, ok := s.townRows[row.ID]; ok && old.Name != row.Name {
		s.itemRegistry().clearTownItems(old.Name)
	}
	s.itemRegistry().clearTownItems(row.Name)
	s.townRows[row.ID] = row
	delete(s.towns, row.ID) // a warm state rebuilds from the fresh row
	s.dropTownStores(row.ID)
}

// dropTownStores retires every counter AND player overlay bound to one
// town: store keys, storeOf browsing refs, talks, stays and offers for
// players inside that town (or keyed to its id). Assumes playersMu is
// held (boot replay has no players; runtime paths hold the lock).
func (s *Server) dropTownStores(townID int64) {
	if s == nil {
		return
	}
	prefix := fmt.Sprintf("town:%d:", townID)
	for key := range s.stores {
		if strings.HasPrefix(key, prefix) {
			delete(s.stores, key)
		}
	}
	for fp, key := range s.storeOf {
		if strings.HasPrefix(key, prefix) {
			delete(s.storeOf, fp)
		}
	}
	belongs := func(fp string, overlayTownID int64) bool {
		if townID != 0 && overlayTownID == townID {
			return true
		}
		return s.playerInTownLocked(fp, townID)
	}
	for fp, talk := range s.talks {
		tid := int64(0)
		if talk != nil {
			tid = talk.townID
		}
		if belongs(fp, tid) {
			delete(s.talks, fp)
		}
	}
	for fp, stay := range s.stays {
		tid := int64(0)
		if stay != nil {
			tid = stay.townID
		}
		if belongs(fp, tid) {
			delete(s.stays, fp)
		}
	}
	for fp, off := range s.stayOffers {
		tid := int64(0)
		if off != nil {
			tid = off.townID
		}
		if belongs(fp, tid) {
			delete(s.stayOffers, fp)
		}
	}
}

// playerInTownLocked reports whether fp is currently inside townID.
// Assumes playersMu is held.
func (s *Server) playerInTownLocked(fp string, townID int64) bool {
	if s == nil {
		return false
	}
	p := s.players[fp]
	return p != nil && p.townRef != nil && p.townRef.TownID == townID
}

// paintGate stamps the village's own 町 onto the world grid at the
// row's home tile — the door mark is intrinsic to the village row (it
// re-lands at every boot replay too, so the doorway never dissolves).
func (s *Server) paintGate(row storage.WorldObject) {
	if s == nil || s.state == nil {
		return
	}
	w := s.state
	s.absorbInto(row.HomeX, row.HomeY, 0, 0)
	lx, ly := row.HomeX-w.wx0, row.HomeY-w.wy0
	if ly < 0 || ly >= len(w.tiles) || lx < 0 || lx >= len([]rune(w.tiles[ly])) {
		return
	}
	if col := []rune(w.tiles[ly]); col[lx] != tileGate {
		col[lx] = tileGate
		w.tiles[ly] = string(col)
		w.changed()
	}
}

// townAt resolves which town claims the absolute world tile (only
// village rows whose anchored gate — the world tile 1 tile offset from
// home — matches; a bare 町 stays paint). If legacy/duplicate rows
// collide on one anchor, the lowest row ID wins deterministically so
// map iteration order can never flip the door's owner.
func (s *Server) townAt(x, y int) int64 {
	if s == nil {
		return 0
	}
	var best int64
	found := false
	for _, o := range s.townRows {
		if o.Kind != storage.ObjectVillage {
			continue
		}
		if o.HomeX != x || o.HomeY != y {
			continue
		}
		if !found || o.ID < best {
			best = o.ID
			found = true
		}
	}
	if !found {
		return 0
	}
	return best
}

// enterTown: the 町 step materializes the player inside the town's
// doorway; the world tile they left from becomes the return anchor.
// If another player already occupies the entry tile, the newcomer lands
// on the nearest free walkable non-door tile instead of stacking.
// Assumes the caller holds playersMu.
func (s *Server) enterTown(p *Player, townID int64) {
	if s == nil || p == nil {
		return
	}
	t := s.townOrBuild(townID)
	if t == nil {
		return // the row vanished mid-step: stay put
	}
	x, y, ok := s.townEntrySpotLocked(t, p.Fingerprint)
	if !ok {
		if s.state != nil {
			s.state.setEvent(p.Fingerprint,
				fmt.Sprintf("%s's doorway is crowded — wait a breath", t.Name))
		}
		return
	}
	// entering a town swaps to the nested room: no stale world-side
	// overlays carry across the threshold
	s.clearTownOverlaysLocked(p.Fingerprint)
	delete(s.stays, p.Fingerprint)
	p.townRef = &townRef{TownID: townID, ReturnX: p.X, ReturnY: p.Y}
	p.X, p.Y = x, y
	if s.state != nil {
		s.state.setEvent(p.Fingerprint,
			fmt.Sprintf("you enter %s — the town folds itself around you", t.Name))
	}
	slog.Info("player entered town", "town", t.Name, "fp", p.Fingerprint)
}

// townEntrySpotLocked picks the entry tile when free, else the nearest
// walkable, NPC-free, unoccupied tile (never the exit door or off-grid).
// Assumes playersMu is held.
func (s *Server) townEntrySpotLocked(t *TownState, fp string) (int, int, bool) {
	if t == nil || t.TW <= 0 || t.TH <= 0 {
		return 0, 0, false
	}
	free := func(x, y int) bool {
		if !townWalkable(t, x, y) {
			return false
		}
		if x == t.ExitX && y == t.ExitY {
			return false // exit door is traffic, not a spawn slot
		}
		for _, d := range t.Dots {
			if d.X == x && d.Y == y {
				return false
			}
		}
		return s.townOccupiedByPlayer(t, fp, x, y) == ""
	}
	if free(t.EntryX, t.EntryY) {
		return t.EntryX, t.EntryY, true
	}
	sx, sy := t.EntryX, t.EntryY
	for r := 1; r <= t.TW+t.TH; r++ {
		for dy := -r; dy <= r; dy++ {
			for dx := -r; dx <= r; dx++ {
				if dx != r && dx != -r && dy != r && dy != -r {
					continue
				}
				x, y := sx+dx, sy+dy
				if x < 0 || y < 0 || y >= t.TH || x >= t.TW {
					continue
				}
				if free(x, y) {
					return x, y, true
				}
			}
		}
	}
	for y := 0; y < t.TH; y++ {
		for x := 0; x < t.TW; x++ {
			if free(x, y) {
				return x, y, true
			}
		}
	}
	return 0, 0, false
}

// clearTownOverlaysLocked drops per-player overlays that cannot survive
// crossing a town threshold. Assumes playersMu is held.
func (s *Server) clearTownOverlaysLocked(fp string) {
	if s == nil {
		return
	}
	delete(s.talks, fp)
	delete(s.stayOffers, fp)
	delete(s.storeOf, fp)
}

// --- slice 3: talk + narration ------------------------------------------------

// NarrStore is the narration-commit seam (the GM's talk lines; slice 5
// backs it with append-only relational revisions — *storage.NarrCommits).
// Wired generically so any backend (and the memory-mode nil path) fits.
type NarrStore interface {
	PutNarrDoc(ctx context.Context, key string, v any) error
	NarrDocByKey(ctx context.Context, key string, v any) error
}

// AttachNarrStore wires the conversation read path; nil = the payload
// and canned pool only (the commit chain is optional). Attach/detach is
// guarded by playersMu and bumps the narration generation so results
// from in-flight reads against a replaced store are discarded.
func (s *Server) AttachNarrStore(store NarrStore) {
	s.playersMu.Lock()
	s.narr = store
	s.narrGen++
	s.narrCache = nil
	s.narrLoading = nil
	s.narrWaiters = nil
	s.playersMu.Unlock()
	if store != nil {
		slog.Info("narration commit store attached (revisions replay from the world record)")
	}
}

// TalkLine is one line of conversation; the OPENING line of an NPC's
// talk may lead with a quest spec (the quest grant lands on close).
type TalkLine struct {
	Text  string     `json:"text"`
	Quest *QuestSpec `json:"quest,omitempty"`
}

// QuestSpec rides a talk's final line: a bounty the giver offers.
type QuestSpec struct {
	Title       string `json:"title"`
	Objective   string `json:"objective"` // "kill" for now
	Target      string `json:"target"`    // the enemy group name
	Count       int    `json:"count"`     // how many kills
	RewardCoins int    `json:"reward_coins"`
	RewardXP    int    `json:"reward_xp"`
}

// Talk is the UI-facing conversation state (mirrors Fight/Shop).
type Talk struct {
	TownName string     `json:"town"`
	Name     string     `json:"npc"`
	Role     string     `json:"role"`
	Lines    []TalkLine `json:"lines"`
	Line     int        `json:"-"`
	townID   int64      // owning town row id (0 for manually seeded talks)
}

// narrKey is the narration-commit namespace: narr:<world>:<town>:<npc>.
func narrKey(worldID, townID int64, npc string) string {
	return fmt.Sprintf("narr:%d:%d:%s", worldID, townID, npc)
}

// inTownInteract: the movement inside a nested town. Same bump
// semantics as the world, plus slice 3: the NPC bump OPENS A TALK.
// Assumes the caller holds playersMu.
func (s *Server) inTownInteract(p *Player, dx, dy int) *Player {
	if s == nil || p == nil {
		return p
	}
	r := p.townRef
	if r == nil {
		return p // defensive: callers dispatch only when townRef is set
	}
	t := s.townOrBuild(r.TownID)
	w := s.state
	if t == nil {
		// The village row vanished while the player was inside (tool
		// removal/refresh or replay): return to the world anchor and
		// drop town-bound overlays instead of dereferencing nil.
		p.X, p.Y = r.ReturnX, r.ReturnY
		p.townRef = nil
		s.clearTownOverlaysLocked(p.Fingerprint)
		delete(s.stays, p.Fingerprint)
		if w != nil {
			w.setEvent(p.Fingerprint, "the town has vanished — you stand again on the dark road")
		}
		return p
	}
	nx, ny := p.X+dx, p.Y+dy
	// the doorway check comes FIRST: the door tile sits on the rim
	if nx == t.ExitX && ny == t.ExitY {
		p.X, p.Y = r.ReturnX, r.ReturnY
		p.townRef = nil
		// leaving town drops every town-bound overlay (talk, standing
		// inn offer, counter browse) so nothing leaks onto the world
		s.clearTownOverlaysLocked(p.Fingerprint)
		if w != nil {
			w.setEvent(p.Fingerprint, fmt.Sprintf("the gate swings you back out of %s", t.Name))
		}
		return p
	}
	if !townWalkable(t, nx, ny) {
		if w != nil {
			w.setEvent(p.Fingerprint, "the house wall blocks your way")
		}
		return p
	}
	// NPC bump = the role decides (slice 4: the innkeep offers a bed
	// standing — the coin waits for the accept; slice 5: a loaded
	// storekeep opens the public counter — the dot IS the broker;
	// everyone else talks)
	for i := range t.Dots {
		if t.Dots[i].X == nx && t.Dots[i].Y == ny {
			// a standing inn offer is modal for interactions: walking
			// away clears it, but no other NPC talk/counter opens under it
			if s.stayOffers[p.Fingerprint] != nil {
				if w != nil {
					w.setEvent(p.Fingerprint,
						"the innkeeper waits for your answer — [enter] rest · [esc] decline")
				}
				return p
			}
			role, dot := t.Dots[i].Role, t.Dots[i]
			switch {
			case role == "innkeep":
				s.offerStay(p, t, i)
			case role == "storekeep" && len(dot.Wares) > 0:
				sh := s.tshopFor(t, i)
				s.openStore(p, townStoreKey(t.ID, dot.Name), sh)
				if w != nil {
					w.setEvent(p.Fingerprint, fmt.Sprintf("%s hails you — [1..%d] to trade",
						dot.Name, len(sh.Lines)))
				}
			default:
				s.openTalk(p, t, i)
			}
			return p
		}
	}
	if other := s.townOccupiedByPlayer(t, p.Fingerprint, nx, ny); other != "" {
		if w != nil {
			w.setEvent(p.Fingerprint, fmt.Sprintf("%s stands in your way — talk later", other))
		}
		return p
	}
	p.X, p.Y = nx, ny
	p.lastSeen = time.Now()
	// a step leaves the innkeeper's standing menu and any counter
	// browse behind
	delete(s.stayOffers, p.Fingerprint)
	delete(s.storeOf, p.Fingerprint)
	return p
}

// tshopFor materializes the counter for one storekeep dot — the dot
// IS the broker: wares are the refs the dot carries, resolved against
// this Server's own item registry.
func (s *Server) tshopFor(t *TownState, i int) *Store {
	dot := t.Dots[i]
	reg := s.itemRegistry()
	return &Store{
		Keeper: dot.Name,
		Town:   t.Name,
		Pitch:  fmt.Sprintf("%s runs the counter — \"no credit, outlander.\"", dot.Name),
		Lines:  reg.shopLines(dot.Wares),
		items:  reg,
	}
}

// townOccupiedByPlayer finds another player in the same town on a tile.
// Assumes the caller holds playersMu.
func (s *Server) townOccupiedByPlayer(t *TownState, fp string, x, y int) string {
	for id, other := range s.players {
		if id == fp || other == nil || other.townRef == nil || other.townRef.TownID != t.ID {
			continue
		}
		if other.X == x && other.Y == y {
			return other.Name
		}
	}
	return ""
}

// TownView builds the town-rect snapshot (same World contract as the
// outside view — the UI renders it with the same machinery; towns are
// small and fixed, so the camera just centers it, co-presence included).
// It takes playersMu and delegates to townViewLocked.
func (s *Server) TownView(fp string, townID int64) World {
	s.playersMu.Lock()
	defer s.playersMu.Unlock()
	return s.townViewLocked(fp, townID)
}

// townViewLocked builds the town-rect snapshot; assumes playersMu is
// held. A vanished town falls back to the outside world snapshot
// directly (never re-locks via WorldView).
func (s *Server) townViewLocked(fp string, townID int64) World {
	t := s.townOrBuild(townID)
	if t == nil {
		return s.worldSnapshot() // town row vanished: fall back outside
	}
	out := World{
		W: t.TW, H: t.TH,
		OriginX: 0, OriginY: 0,
		Version: s.townVersionLocked(t),
		Tiles:   append([]string{}, t.Tiles...),
		SpawnX:  t.EntryX, SpawnY: t.EntryY,
	}
	dots := outDotsLocked(s, fp, t)
	out.Dots = append(dots, t.Dots...)
	return out
}

// outDotsLocked renders the co-presence dots: every OTHER player in
// this town shows up as their own marker (the shared-room effect).
// Sorted for deterministic snapshots. Assumes playersMu is held.
func outDotsLocked(s *Server, fp string, t *TownState) []Dot {
	if s == nil || t == nil {
		return nil
	}
	type entry struct {
		fp  string
		dot Dot
	}
	var entries []entry
	for id, other := range s.players {
		if id == fp || other == nil || other.townRef == nil || other.townRef.TownID != t.ID {
			continue
		}
		entries = append(entries, entry{fp: id, dot: Dot{X: other.X, Y: other.Y,
			Kind: "player_town", Count: 1, Name: other.Name}})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].fp < entries[j].fp })
	others := make([]Dot, len(entries))
	for i, e := range entries {
		others[i] = e.dot
	}
	return others
}

// townStateSignature builds an exact, unambiguous snapshot string for
// one town: identity, dimensions, doorway, tiles, roster (names/roles/
// coords/wares), stay price, and the sorted co-presenter entries. It is
// compared byte-for-byte so render versions never depend on hashing or
// arithmetic collisions.
func townStateSignature(t *TownState, players []string) string {
	if t == nil {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d;%d;%d,%d;%d,%d,%d,%d;%d;", t.ID, len(t.Name), t.TW, t.TH,
		t.EntryX, t.EntryY, t.ExitX, t.ExitY, t.StayCost)
	b.WriteString(t.Name)
	b.WriteByte('|')
	fmt.Fprintf(&b, "%d;", len(t.Tiles))
	for _, row := range t.Tiles {
		fmt.Fprintf(&b, "%d:", len(row))
		b.WriteString(row)
		b.WriteByte('|')
	}
	fmt.Fprintf(&b, "%d;", len(t.Dots))
	for _, d := range t.Dots {
		fmt.Fprintf(&b, "%d:", len(d.Name))
		b.WriteString(d.Name)
		b.WriteByte(':')
		fmt.Fprintf(&b, "%d:", len(d.Role))
		b.WriteString(d.Role)
		b.WriteByte(':')
		fmt.Fprintf(&b, "%d,%d,%d,%d;", d.X, d.Y, d.Count, len(d.Wares))
		for _, w := range d.Wares {
			fmt.Fprintf(&b, "%d:", len(w))
			b.WriteString(w)
			b.WriteByte(',')
		}
		b.WriteByte('|')
	}
	fmt.Fprintf(&b, "%d;", len(players))
	for _, p := range players {
		b.WriteString(p)
		b.WriteByte('|')
	}
	return b.String()
}

// townVersionLocked returns the town snapshot's collision-safe,
// monotonically assigned version. Every build gets a fresh process-wide
// counter value (distinct towns with identical dims/rosters never
// collide); when ANY visible state changes (a player enters/leaves or
// moves inside the town, a roster/tile/store-cost refresh rebuilds the
// town, etc.) the exact signature differs and the town receives the next
// version. Unchanged repeated views keep the same version (no churn).
// Assumes playersMu is held.
func (s *Server) townVersionLocked(t *TownState) uint64 {
	if t == nil {
		return 0
	}
	var entries []string
	if s != nil {
		for id, p := range s.players {
			if p == nil || p.townRef == nil || p.townRef.TownID != t.ID {
				continue
			}
			entries = append(entries, fmt.Sprintf("%d:%s@%d,%d:%d:%s",
				len(id), id, p.X, p.Y, len(p.Name), p.Name))
		}
		sort.Strings(entries)
	}
	sig := townStateSignature(t, entries)
	if t.version == 0 || sig != t.versionSig {
		t.version = nextTownVersion()
		t.versionSig = sig
	}
	return t.version
}
