package game

import (
	"fmt"
	"math/rand"
	"time"
)

// Enemy is one hostile dot — a group of baddies sharing a single tile
// in the zoomed-out view. HP is the whole group's.
type Enemy struct {
	ID        int
	Name      string
	X, Y      int
	Count     int
	HP, MaxHP int
	Level     int
	ObjID     int64     // authored world_objects row (0 = live-only spawn)
	respawnAt time.Time // zero while alive
}

// fightNames are the dark themed group baddies.
var fightNames = []string{
	"carrion ghouls", "black choir", "rust hounds", "skeletal wardens",
	"grinning phantasms", "the unshriven",
}

// Fight is the UI-facing combat state. Turn-based: the player acts,
// then the enemy strikes (unless it died or the player slipped away).
type Fight struct {
	EnemyID       int
	Name          string
	Count         int
	Round         int
	PlayerHP      int
	PlayerMaxHP   int
	EnemyHP       int
	EnemyMaxHP    int
	Last, LastFor string // one-line log of what the enemy just did
}

// worldState is everything the Server owns beyond players. Guarded by
// the same mutex as the player map.
type worldState struct {
	ww, wh   int                   // the currently served rect's SPAN (goes only up)
	wx0, wy0 int                   // absolute coords of tiles[0][0] (infinite-plane math)
	seed     int64                 // the world's generation seed
	chunks   map[chunkKey][]string // chunk cache (genChunk memo)
	// settled: per-chunk population ledger (frontier queue) — values
	// count authored entities; a chunk reaching settleCap is quiet ground
	settled     map[chunkKey]int
	tiles       []string
	spawnX      int
	spawnY      int
	region      [][2]int // the main land region — where dots may live
	npcDot      Dot
	enemies     map[int]*Enemy
	nextEnemyID int
	version     uint64              // bumps when the terrain/dot picture changes
	fights      map[string]*Fight   // fingerprint → open fight
	lastEvents  map[string][]string // fingerprint → latest log lines
	// gmEvents: the game master's roundup ring (harness slice 1: the
	// observer drains it; the oldest note falls off past the cap)
	gmEvents  []GMEvent
	flat      bool // debug flat mode (all walkable floor; growth too)
	rnd       *rand.Rand
	maxGroups int
	ticks     int
}

// changed bumps the render version — call wherever tiles/dots mutate.
func (w *worldState) changed() { w.version++ }

// setEvent stores the latest line or two per player — the UI shows
// these as a small log under the field.
func (w *worldState) setEvent(fp, line string) {
	if w.lastEvents == nil {
		w.lastEvents = make(map[string][]string)
	}
	log := w.lastEvents[fp]
	log = append(log, line)
	if len(log) > 3 {
		log = log[len(log)-3:]
	}
	w.lastEvents[fp] = log
}

// enemyGroupHP scales with the group size so a dot of five bites.
func enemyHP(r *rand.Rand, count, level int) (int, int) {
	max := 5*count + level*2
	return r.Intn(max/2+1) + max/2, max
}

// spawnWorld generates terrain (at ww×wh) and populates it with the
// default autoplay content (merchant near spawn + a few groups).
// Called at server construction for seed-env worlds; persisted worlds
// route through spawnWorldBase + replayContent.
func spawnWorld(s *Server, seed int64, ww, wh int, genBase uint64) {
	spawnWorldBase(s, seed, ww, wh)
	populateDefaultWorld(s)
	s.seedSettled() // the boot rect starts settled; the frontier opens beyond
	w := s.state
	w.version = genBase
	w.changed()
}

// seedSettled marks every chunk of the boot rect at the settle cap
// — the world's starting ground stays quiet; the frontier opens only
// as players walk past the record rect (both boot paths share this).
func (s *Server) seedSettled() {
	w := s.state
	if w.settled == nil {
		w.settled = map[chunkKey]int{}
	}
	for y := w.wy0; y < w.wy0+w.wh; y++ {
		for x := w.wx0; x < w.wx0+w.ww; x++ {
			cx, cy := chunkOf(x, y)
			w.settled[chunkKey{cx, cy}] = settleCap
		}
	}
}

// populateDefaultWorld adds the autoplay content set to the world:
// the merchant dot and the starting enemy groups.
func populateDefaultWorld(s *Server) {
	w := s.state
	w.changed()
	w.npcDot = newMerchant(w, w.spawnX, w.spawnY)
	for i := 0; i < w.maxGroups; i++ {
		w.spawnEnemy()
	}
}

// spawnEnemy creates one live group on a free walkable tile (the
// autoplay variant — random spot, random band, themed name).
func (w *worldState) spawnEnemy() {
	x, y := w.randomSpot()
	w.spawnEnemyAt("", 0, 0, x, y)
}

// spawnEnemyAt is spawnEnemy parameterized: authored name/count/level
// at a specific tile (tools place groups precisely; autoplay spawns
// use the random variant). Bumps nothing — callers bump on batch.
func (w *worldState) spawnEnemyAt(name string, count, level, x, y int) (*Enemy, bool) {
	if name == "" {
		name = fightNames[w.rnd.Intn(len(fightNames))]
	}
	if count <= 0 {
		count = w.rnd.Intn(4) + 1
	}
	if level <= 0 {
		level = w.rnd.Intn(3) + 1
	}
	hp, max := enemyHP(w.rnd, count, level)
	id := w.nextEnemyID
	e := &Enemy{
		ID:   id,
		Name: name,
		X:    x, Y: y,
		Count: count, Level: level,
		HP: hp, MaxHP: max,
	}
	w.nextEnemyID++
	w.enemies[id] = e
	return e, true
}

func (w *worldState) randomSpot() (int, int) {
	return w.pickRegionSpot(w.spawnX, w.spawnY, 4)
}

// pickRegionSpot picks an unoccupied main-region tile at least dist
// steps from (sx, sy) — fallback relaxes distance until any free cell.
func (w *worldState) pickRegionSpot(sx, sy, dist int) (int, int) {
	for d := dist; d >= 0; d-- {
		for tries := 0; tries < 200; tries++ {
			cell := w.region[w.rnd.Intn(len(w.region))]
			if abs(cell[0]-sx)+abs(cell[1]-sy) >= d && !w.occupiedBy(cell[0], cell[1]) {
				return cell[0], cell[1]
			}
		}
	}
	// any free region cell
	for _, cell := range w.region {
		if !w.occupiedBy(cell[0], cell[1]) {
			return cell[0], cell[1]
		}
	}
	return sx, sy
}

// occupiedBy reports a live enemy or the merchant on the tile.
func (w *worldState) occupiedBy(x, y int) bool {
	if w.npcDot.X == x && w.npcDot.Y == y {
		return true
	}
	return w.enemyAt(x, y) != nil
}

// occupied reports any dot on the tile.
func (w *worldState) occupied(x, y int) (occupant string, id int) {
	if w.npcDot.X == x && w.npcDot.Y == y {
		return "npc", 0
	}
	for id, e := range w.enemies {
		if e.HP > 0 && e.X == x && e.Y == y {
			return "enemy", id
		}
	}
	return "", 0
}

// enemyAt finds the live enemy at coordinates.
func (w *worldState) enemyAt(x, y int) *Enemy {
	for _, e := range w.enemies {
		if e.HP > 0 && e.X == x && e.Y == y {
			return e
		}
	}
	return nil
}

// CombatView is the richer optional interface: movement into things
// becomes combat and stores, and turn-based actions resolve on demand.
// *Server implements both this and PlayerView.
type CombatView interface {
	// WorldView snapshots terrain + dots for rendering.
	WorldView(fp string) World
	// Interact is PlayerView.Move with world consequences. Bump into
	// water (blocked), the merchant (opens the store), or an enemy
	// dot (opens combat).
	Interact(fp string, dx, dy int) Result
	// Command dispatches everything but movement:
	//   "attack" | "cast" | "flee" — fight actions
	//   "buy", arg = shop line index
	//   "use", arg = pack item (1 potion, 2 draught)
	//   "close"  — leave the store
	Command(fp string, cmd string, arg int) Result

	// Resize regenerates the world at the client's terminal size
	// (WindowSizeMsg only — the world remakes, fights end).
	Resize(fp string, w, h int) Result
}

// Result carries everything a UI action might change at once.
// All pointers/slices in a returned Result are independent copies of
// live state (see resultLocked): callers may safely retain or mutate
// them without touching the server.
type Result struct {
	Player Player
	World  World
	Fight  *Fight // current combat, nil when out of it
	Shop   *Shop  // open store, nil when none
	Talk   *Talk  // open conversation, nil when none
	Stay   *Stay  // the sleep sequence (slice 4), nil when awake
	Quests []Quest
	Events []string
}

// clearFightsForEnemyLocked drops every open fight that references
// enemyID (plus any nil stale fight record). Assumes playersMu is held.
func (s *Server) clearFightsForEnemyLocked(enemyID int) {
	if s.state == nil || s.state.fights == nil {
		return
	}
	for fp, f := range s.state.fights {
		if f == nil || f.EnemyID == enemyID {
			delete(s.state.fights, fp)
		}
	}
}

// clearFightsLocked drops every open fight. Assumes playersMu is held.
func (s *Server) clearFightsLocked() {
	if s.state == nil {
		return
	}
	if s.state.fights == nil {
		s.state.fights = make(map[string]*Fight)
		return
	}
	clear(s.state.fights)
}

// --- turn-based combat -------------------------------------------------------

// FightCmd implements Command's fight actions and keeps the fighter's
// side of each duel honest: the player acts, the baddies respond.
// Assumes playersMu is held.
func (s *Server) runFight(fp, action string, w *worldState, p *Player) ([]string, *Fight) {
	f, open := w.fights[fp]
	if !open || f == nil {
		if open {
			delete(w.fights, fp) // stale nil record: drop it and end cleanly
		}
		return []string{"nothing hostile here — you strike the dark air"}, nil
	}

	enemy := w.enemies[f.EnemyID]
	if enemy == nil || enemy.HP <= 0 {
		// stale fight after the enemy vanished (despawn/removal/replay):
		// end the fight and return a clean event instead of panicking.
		delete(w.fights, fp)
		name := f.Name
		if name == "" {
			name = "enemy"
		}
		return []string{fmt.Sprintf("the %s are gone — the fight ends", name)}, nil
	}
	events := []string{}

	// the player's half of the round
	switch action {
	case "attack":
		dmg := w.rnd.Intn(3) + 1 + p.Atk
		enemy.HP = max(0, enemy.HP-dmg)
		formatEvent(&events, fmt.Sprintf("you carve into the %s (-%d)", f.Name, dmg))
		f.PlayerHP, f.PlayerMaxHP = p.HP, p.MaxHP
	case "cast":
		if p.Mana < 3 {
			formatEvent(&events, "mana is spent — you cannot cast")
			f.Last, f.LastFor = "you fumble a spell, no mana", f.Name
			return events, fightCopy(f)
		}
		p.Mana -= 3
		dmg := w.rnd.Intn(6) + 4 + p.Atk/2
		enemy.HP = max(0, enemy.HP-dmg)
		formatEvent(&events, fmt.Sprintf("a bolt of fire sears the %s (-%d)", f.Name, dmg))
	case "flee":
		if w.rnd.Intn(5) < 3 {
			delete(w.fights, fp)
			formatEvent(&events, fmt.Sprintf("you slip from the %s's reach", f.Name))
			return events, nil
		}
		formatEvent(&events, "you turn — the pack closes on you")
	default:
		return events, fightCopy(f)
	}

	f.Round++

	if enemy.HP <= 0 {
		// killed: rewards + respawn timer + close fight.
		//
		// Shared-kill policy (WP-12 / OQ-9 default): one reward per
		// enemy-group kill, credited to the player who lands the
		// killing blow. enemy.HP is checked > 0 at the top of this
		// round under playersMu, so only one fighter can transition it
		// to 0; every other open fight attached to this group is ended
		// right here so no stale duel can outlive the kill (and later
		// claim a second payout, quest credit, or crash on EnemyID).
		coins := w.rnd.Intn(8) + 3 + 3*enemy.Count
		xp := 5 + 6*enemy.Count
		p.Coins += coins
		p.XP += xp
		if p.Inventory == nil {
			p.Inventory = make(map[string]int)
		}
		if pot := w.rnd.Intn(5); pot < 2 {
			// authoritative registry ref: drop key matches ItemSpec.Inv
			// (the same key PackPotions/useItem use), never a literal.
			if spec, ok := s.itemRegistry().spec("potion:dark"); ok && spec.Kind == itemKindPotion && spec.Inv != "" {
				p.Inventory[spec.Inv]++
				formatEvent(&events, "you pocket a dark potion from the remains")
			}
		}
		res := []string{
			fmt.Sprintf("the %s fall silent (+%dc +%dx)", f.Name, coins, xp),
		}
		res = append(res, events...)
		p.checkLevel(w.rnd, &events)
		s.questKill(p, f.Name) // slice 3: bounty progress on the group's name
		s.gmNote("kill", fmt.Sprintf("%s slew the %s", p.Name, f.Name))
		enemy.respawnAt = time.Now().Add(60 * time.Second)
		enemy.HP = 0
		w.changed()
		s.clearFightsForEnemyLocked(enemy.ID)
		return res, nil
	}

	// the enemy's half — a beating if you lingered
	edmg := w.rnd.Intn(3) + 1 + enemy.Level - p.Def
	if edmg < 1 {
		edmg = 1
	}
	p.HP = max(0, p.HP-edmg)
	f.Last = fmt.Sprintf("the %s strike (%d you)", f.Name, edmg)
	f.LastFor = f.Name
	if p.HP <= 0 {
		events = append(events, fmt.Sprintf("the %s put you in the cold dirt…", f.Name))
		s.gmNote("death", fmt.Sprintf("%s fell to the %s", p.Name, f.Name))
		s.respawn(w, p)
		events = append(events, "…but the dark wakes you by the road, half your coin gone")
		delete(w.fights, fp)
		return events, nil
	}
	formatEvent(&events, f.Last)
	f.PlayerHP, f.PlayerMaxHP = p.HP, p.MaxHP
	f.EnemyHP = enemy.HP
	return events, fightCopy(f)
}

// formatEvent renders fmt strings after events is filled. Wrapper
// kept tiny on purpose.
func formatEvent(events *[]string, line string) {
	*events = append(*events, line)
}

// respawn drops a dead player back at spawn, poorer. Town-nested
// players die in the world door's coords: the ref clears with them
// (the town's doorway isn't a respawn anchor — that's the world's).
func (s *Server) respawn(w *worldState, p *Player) {
	p.X = w.spawnX
	p.Y = w.spawnY
	p.HP = p.MaxHP
	p.Mana = p.MaxMana
	half := p.Coins / 2
	p.Coins -= half
	if p.townRef != nil {
		p.townRef = nil
		w.setEvent(p.Fingerprint, "you fell inside a town — the dark pulls you to the spawn")
	}
	// session hygiene: death closes every transient overlay/fight and
	// unminds a counter browse, a sleep sequence/offer, or a talk
	// (the inn takes nothing for your night).
	s.clearPlayerOverlaysLocked(p.Fingerprint)
}

// checkLevel rolls XP thresholds and hits the player up.
func (p *Player) checkLevel(r *rand.Rand, events *[]string) {
	for p.XP >= p.Level*25 {
		p.Level++
		p.MaxHP += 4
		p.MaxMana += 2
		p.HP = p.MaxHP
		p.Mana = p.MaxMana
		formatEvent(events, fmt.Sprintf("the dark hardens you — level %d", p.Level))
	}
}

// --- view + wire into PlayerView ----

// worldSnapshot builds the render snapshot; assumes the lock is held.
func (s *Server) worldSnapshot() World {
	w := s.state
	out := World{
		W:       w.ww,
		H:       w.wh,
		OriginX: w.wx0,
		OriginY: w.wy0,
		Version: w.version,
		Tiles:   make([]string, len(w.tiles)),
		SpawnX:  w.spawnX,
		SpawnY:  w.spawnY,
	}
	copy(out.Tiles, w.tiles)
	for _, e := range w.enemies {
		if e.HP > 0 {
			out.Dots = append(out.Dots, Dot{X: e.X, Y: e.Y, Kind: "enemy", Count: e.Count, Name: e.Name})
		}
	}
	out.Dots = append(out.Dots, w.npcDot)
	return out
}

// WorldView implements CombatView. It takes playersMu and delegates to
// worldViewLocked; callers that already hold the lock use the locked
// helpers directly.
func (s *Server) WorldView(fp string) World {
	s.playersMu.Lock()
	defer s.playersMu.Unlock()
	return copyWorld(s.worldViewLocked(fp))
}

// worldViewLocked resolves the nested-room dispatch: a town player's
// view is the TOWN rect, everyone else gets the outside snapshot.
// Assumes playersMu is held and never re-locks it.
func (s *Server) worldViewLocked(fp string) World {
	if p := s.players[fp]; p != nil && p.townRef != nil {
		return s.townViewLocked(fp, p.townRef.TownID)
	}
	return s.worldSnapshot()
}

// currentWorld: nested dispatch for Result payloads (interact, fight,
// store paths) — the same TownView seam WorldView uses. Assumes
// playersMu is already held by the Result builder.
func (s *Server) currentWorld(fp string) World {
	return s.worldViewLocked(fp)
}

func fightCopy(f *Fight) *Fight {
	if f == nil {
		return nil
	}
	c := *f
	return &c
}
