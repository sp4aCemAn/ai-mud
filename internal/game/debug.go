package game

import (
	"strings"
	"time"
)

// flatten normalizes the world into an empty walkable field so
// positional tests don't depend on terrain RNG. Flat mode stays on:
// absorbed chunk growth (the infinite plane) also lands empty.
//
// Test-only full reset (WP-15): clears fights, enemies/NPC dots,
// per-player overlays (talks/stays/offers/store refs), player townRefs
// and positions, shared stores/talk/stay maps, warm town state, the
// frontier ledger, player event logs and the GM event ring, then bumps
// w.version so render caches refresh. Authored rows (s.objects/s.loaded
// /townRows) are preserved so persisted-world replay semantics keep
// working after flatten (replay tests rely on the live rows surviving).
func flatten(s *Server) {
	if s == nil {
		return
	}
	// Serialize with authoring verbs (lock order: toolMu before playersMu).
	s.toolMu.Lock()
	defer s.toolMu.Unlock()
	s.playersMu.Lock()
	defer s.playersMu.Unlock()
	w := s.state
	if w == nil {
		return
	}
	w.flat = true
	w.wx0, w.wy0 = 0, 0
	w.ww, w.wh = WorldW, WorldH
	w.enemies = map[int]*Enemy{}
	w.npcDot = Dot{X: -1, Y: -1}
	w.tiles = nil
	for y := 0; y < w.wh; y++ {
		w.tiles = append(w.tiles, strings.Repeat(",", w.ww))
	}
	w.spawnX, w.spawnY = WorldW/2, WorldH/2
	w.region = mainRegion(w.tiles)
	w.settled = map[chunkKey]int{}
	w.lastEvents = make(map[string][]string)
	w.gmEvents = nil
	s.clearFightsLocked()

	// shared session maps + warm town state
	s.talks = make(map[string]*Talk)
	s.stays = make(map[string]*Stay)
	s.stayOffers = make(map[string]*Stay)
	s.stores = make(map[string]*Store)
	s.storeOf = make(map[string]string)
	s.towns = make(map[int64]*TownState)

	// players too — some joined before this call (route A joins early):
	// drop overlays/town refs and recenter at spawn.
	for fp, p := range s.players {
		if p == nil {
			continue
		}
		s.clearPlayerOverlaysLocked(fp)
		p.townRef = nil
		p.X, p.Y = w.spawnX, w.spawnY
	}
	w.changed()
}

// DebugFlattenWorld is the exported test hook for cross-package tests
// (ui drives a real server): empty walkable field, no dots, centered
// spawn, and all transient per-player/session state reset. Gameplay
// never calls it.
func (s *Server) DebugFlattenWorld() { flatten(s) }

// DebugSetPlayer is the cross-package teleport hook: deep-copies p into
// the server's player slot (using copyPlayer so Inventory/quests/townRef
// never alias the caller), sets Fingerprint=fp, and initializes
// lastSeen/Inventory. Gameplay never calls it.
func (s *Server) DebugSetPlayer(fp string, p Player) {
	s.playersMu.Lock()
	defer s.playersMu.Unlock()
	if s.players == nil {
		s.players = make(map[string]*Player)
	}
	cp := copyPlayer(&p)
	cp.Fingerprint = fp
	old := s.players[fp]
	switch {
	case old != nil && !old.lastSeen.IsZero():
		cp.lastSeen = old.lastSeen
	case cp.lastSeen.IsZero():
		cp.lastSeen = time.Now()
	}
	if cp.Inventory == nil {
		cp.Inventory = make(map[string]int)
	}
	s.players[fp] = &cp
}

// DebugTownRef exposes a COPY of the fingerprint's nesting state
// (cross-package assertions; gameplay never calls it). Mutating the
// returned pointer never touches live server state.
func (s *Server) DebugTownRef(fp string) *townRef {
	s.playersMu.Lock()
	defer s.playersMu.Unlock()
	if p := s.players[fp]; p != nil && p.townRef != nil {
		tr := *p.townRef
		return &tr
	}
	return nil
}

// copyTownState deep-copies a TownState (tiles, dots/wares, convo lines
// and their quest specs) so debug readers never alias live state.
func copyTownState(t *TownState) *TownState {
	if t == nil {
		return nil
	}
	cp := *t
	cp.Tiles = copyStrings(t.Tiles)
	if t.Dots != nil {
		cp.Dots = make([]Dot, len(t.Dots))
		for i, d := range t.Dots {
			cp.Dots[i] = d
			cp.Dots[i].Wares = copyStrings(d.Wares)
		}
	}
	if t.NPCConvo != nil {
		cp.NPCConvo = make(map[string][]TalkLine, len(t.NPCConvo))
		for name, lines := range t.NPCConvo {
			if lines == nil {
				cp.NPCConvo[name] = nil
				continue
			}
			cl := make([]TalkLine, len(lines))
			for i, line := range lines {
				cl[i] = line
				if line.Quest != nil {
					q := *line.Quest
					cl[i].Quest = &q
				}
			}
			cp.NPCConvo[name] = cl
		}
	}
	return &cp
}

// DebugTown exposes a built TownState COPY (cross-package assertions on
// the roster grid; gameplay never calls it). Nil before the town builds.
// It never mutates server state: a warm town is copied; a cold authored
// row is built locally with an isolated item registry so s.towns is not
// lazily mutated by a read hook.
func (s *Server) DebugTown(townID int64) *TownState {
	s.playersMu.Lock()
	defer s.playersMu.Unlock()
	if t := s.towns[townID]; t != nil {
		return copyTownState(t)
	}
	row, ok := s.townRows[townID]
	if !ok {
		return nil
	}
	return copyTownState(buildTownWith(row, newItemRegistry()))
}
