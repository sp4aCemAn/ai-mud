package game

import (
	"fmt"
	"log/slog"
)

// Slice 4: the innkeeper's stay. Bump the innkeeper → the stay opens
// with an offer price taken from the town/offer (default stayCost = 5,
// paid up front on accept); the game tick advances the sleep sequence
// (a staged line every ~2s, ~10s total); at completion the inn heals HP
// and mana fully. ESC cancels — the coins already changed hands (the
// bed was taken).

const stayCost = 5 // default authored stay price
const maxStayCost = 10000
const stayTicksPerStage = 4 // 500ms tick cadence → a stage each ~2s

var stayLines = []string{
	"you curl up in the straw bed by the hearth",
	"the town's night sounds settle — sleep takes hold",
	"a dream of dark roads you didn't take",
	"dawn creeps through the shutters",
}

// Stay is the UI-facing sleep state (mirrors Fight/Shop/Talk). With
// Offer set it's the innkeeper's STANDING MENU — the coin hasn't
// changed hands yet; enter accepts, esc declines.
type Stay struct {
	TownName string
	Keeper   string
	Cost     int // the door price (offer; also carried on the active stay)
	Offer    bool
	Stage    int  // the currently shown line index (0..len-1)
	Ticked   int  // ticks accumulated in the current stage (per-stay)
	Healed   bool // completion flag (kept for the UI's renderStay)
	Lines    []string

	// townID binds the offer/stay to the town that issued it (0 only
	// for legacy/manually seeded test states).
	townID int64
}

// HealedOut keeps the tick loop clean (no mixed-case two-truths).
func (st *Stay) HealedOut() bool { return st != nil && st.Healed }

// offerStay: bumping the innkeep opens the standing menu — no coin
// moves until the player accepts. The bed price comes from the town's
// authored stay cost (default stayCost), clamped to a safe range.
func (s *Server) offerStay(p *Player, t *TownState, i int) {
	if s == nil || p == nil || t == nil || i < 0 || i >= len(t.Dots) {
		return
	}
	if s.stays[p.Fingerprint] != nil {
		return // already asleep: don't replace a paid sleep with an offer
	}
	npc := t.Dots[i]
	cost := t.StayCost
	if cost == 0 && !t.stayCostSet {
		cost = stayCost // zero-value/manual TownState defaults to the standard price
	}
	if cost < 0 || cost > maxStayCost {
		cost = stayCost
	}
	if s.stayOffers == nil {
		s.stayOffers = make(map[string]*Stay)
	}
	// the inn menu is modal: retire any talk/counter browse behind it
	delete(s.talks, p.Fingerprint)
	delete(s.storeOf, p.Fingerprint)
	s.stayOffers[p.Fingerprint] = &Stay{
		TownName: t.Name, Keeper: npc.Name, Cost: cost, Offer: true, townID: t.ID,
	}
	if s.state != nil {
		s.state.setEvent(p.Fingerprint, fmt.Sprintf("%s: \"a bed takes %d coins\"", npc.Name, cost))
	}
}

// deleteStayOfferLocked clears one player's standing offer/menu entry.
func (s *Server) deleteStayOfferLocked(fp string) {
	if s == nil {
		return
	}
	delete(s.stayOffers, fp)
}

// acceptStay: [enter] on the offer — the bed is bought and the sleep
// sequence starts. The current offer is consumed atomically (deleted on
// every path), charged at the offer's Cost exactly once, and rejected
// when stale/mismatched (already sleeping, wrong/left town, town gone,
// keeper gone, insufficient coin).
func (s *Server) acceptStay(p *Player, off *Stay) {
	if s == nil || p == nil {
		return
	}
	fp := p.Fingerprint
	w := s.state
	clrOffer := func() { s.deleteStayOfferLocked(fp) }
	event := func(msg string) {
		if w != nil {
			w.setEvent(fp, msg)
		}
	}
	// Already sleeping/resting: never charge a second time.
	if s.stays[fp] != nil {
		clrOffer()
		event("you're already resting — [esc] climbs out")
		return
	}
	// The offer must be the CURRENT offer for this player. A stale
	// caller pointer is refused without cancelling a newer live offer.
	cur := s.stayOffers[fp]
	if off == nil || cur == nil || cur != off || !cur.Offer {
		if cur == nil || cur == off {
			clrOffer()
		}
		event("the innkeeper's offer has passed")
		return
	}
	// The player must still be inside the offer's town, and that town
	// must still be live with the same keeper. Legacy/manually seeded
	// offers without a townID derive the current town from townRef.
	townID := off.townID
	if p.townRef == nil {
		clrOffer()
		event("the innkeeper's offer has passed")
		return
	}
	if townID == 0 {
		townID = p.townRef.TownID
	}
	if p.townRef.TownID != townID {
		clrOffer()
		event("the innkeeper's offer has passed")
		return
	}
	t := s.townOrBuild(townID)
	if t == nil || (off.TownName != "" && t.Name != off.TownName) {
		clrOffer()
		event("the inn is gone — the offer fades")
		return
	}
	townName, keeper := off.TownName, off.Keeper
	if townName == "" {
		townName = t.Name
	}
	if keeper == "" {
		for _, d := range t.Dots {
			if d.Role == "innkeep" {
				keeper = d.Name
				break
			}
		}
	}
	if keeper != "" {
		keeperOK := false
		for _, d := range t.Dots {
			if d.Name == keeper && d.Role == "innkeep" {
				keeperOK = true
				break
			}
		}
		if !keeperOK {
			clrOffer()
			event(fmt.Sprintf("%s is no longer at the counter — the offer fades", keeper))
			return
		}
	}
	cost := off.Cost
	if cost < 0 || cost > maxStayCost {
		clrOffer()
		event("the innkeeper's offer has passed")
		return
	}
	// Consume the offer atomically before charging/starting.
	clrOffer()
	if p.Coins < cost {
		event(fmt.Sprintf("%s: \"the bed takes %d coins — you're short\"", keeper, cost))
		return
	}
	p.Coins -= cost
	if s.stays == nil {
		s.stays = make(map[string]*Stay)
	}
	s.stays[fp] = &Stay{
		TownName: townName, Keeper: keeper, Cost: cost,
		Lines:  append([]string{"you curl up in the straw by the hearth…"}, stayLines...),
		townID: townID,
	}
	delete(s.talks, fp)
	delete(s.storeOf, fp)
	event(fmt.Sprintf("%s takes %d coins — \"sleep well\"", keeper, cost))
}

// commandAcceptStay is the Command path for "stay-accept": safe against
// double-accept / missing offer and never charges twice.
func (s *Server) commandAcceptStay(p *Player) {
	if s == nil || p == nil {
		return
	}
	if s.stays[p.Fingerprint] != nil {
		if s.state != nil {
			s.state.setEvent(p.Fingerprint, "you're already resting — [esc] climbs out")
		}
		s.deleteStayOfferLocked(p.Fingerprint)
		return
	}
	off := s.stayOffers[p.Fingerprint]
	if off == nil {
		if s.state != nil {
			s.state.setEvent(p.Fingerprint, "no bed is offered here")
		}
		return
	}
	s.acceptStay(p, off)
}

// declineStay: [esc] on the offer — nobody was committed to a bed, so
// nothing was ever spent.
func (s *Server) declineStay(p *Player) {
	if s == nil || p == nil {
		return
	}
	off, ok := s.stayOffers[p.Fingerprint]
	s.deleteStayOfferLocked(p.Fingerprint)
	if !ok || off == nil {
		return
	}
	if s.state != nil {
		s.state.setEvent(p.Fingerprint, fmt.Sprintf("you keep your coin — %s goes back to wiping the bar", off.Keeper))
	}
}

// stayTownValidLocked revalidates an active paid stay against the live
// town/innkeeper before advancing or healing. Legacy/manually seeded
// states without townID skip the check. Assumes playersMu is held.
func (s *Server) stayTownValidLocked(p *Player, stay *Stay) bool {
	if s == nil || p == nil || stay == nil {
		return false
	}
	townID := stay.townID
	legacy := townID == 0
	if legacy {
		if p.townRef == nil {
			return true // legacy/manual no-town fixture: keep old behavior
		}
		townID = p.townRef.TownID
	}
	if p.townRef == nil || p.townRef.TownID != townID {
		return false
	}
	if s.townRows == nil {
		return false
	}
	if _, ok := s.townRows[townID]; !ok {
		return false
	}
	t := s.townOrBuild(townID)
	if t == nil {
		return false
	}
	if stay.TownName != "" && t.Name != stay.TownName {
		return false
	}
	if stay.Keeper == "" && legacy {
		return true
	}
	for _, d := range t.Dots {
		if d.Name == stay.Keeper && d.Role == "innkeep" {
			return true
		}
	}
	return false
}

// advanceStaysLocked: the tick's sleep hook (called with the players
// lock held from tick()). Stages are tracked per-stay (Ticked) so a stay
// accepted just before a global tick boundary never advances
// immediately; a town/inn removed mid-sleep cancels cleanly without a
// phantom heal.
func (s *Server) advanceStaysLocked() {
	if s == nil {
		return
	}
	w := s.state
	for fp, stay := range s.stays {
		if stay == nil || stay.HealedOut() {
			delete(s.stays, fp)
			continue
		}
		p := s.players[fp]
		if p == nil { // left mid-sleep: nothing owed beyond the coins
			delete(s.stays, fp)
			continue
		}
		if !s.stayTownValidLocked(p, stay) {
			delete(s.stays, fp)
			if w != nil {
				w.setEvent(fp, "the inn is gone — you wake on the road, unrested")
			}
			continue
		}
		stay.Ticked++
		if stay.Ticked < stayTicksPerStage {
			continue
		}
		stay.Ticked = 0
		stay.Stage++
		if stay.Stage < len(stay.Lines) {
			if w != nil && stay.Stage >= 0 {
				w.setEvent(fp, stay.Lines[stay.Stage])
			}
			continue
		}
		// the stay completes: full restore (stay revalidated above)
		stay.Healed = true
		p.HP = p.MaxHP
		p.Mana = p.MaxMana
		if w != nil {
			w.setEvent(fp, "you wake to the hearth's embers — fully restored")
		}
		delete(s.stays, fp)
		slog.Info("stay completed", "town", stay.TownName, "fp", fp)
	}
}

// lastStayEventLocked reads the newest event line for one player.
// Assumes playersMu is held.
func (s *Server) lastStayEventLocked(fp string) string {
	if s == nil || s.state == nil {
		return ""
	}
	ev := s.state.lastEvents[fp]
	if len(ev) == 0 {
		return ""
	}
	return ev[len(ev)-1]
}

// stayMirror: the running sleep sequence wins; otherwise the standing
// offer. The Result channels the right state to the UI's overlay.
func (s *Server) stayMirror(fp string) *Stay {
	if s == nil {
		return nil
	}
	if stay := s.stays[fp]; stay != nil {
		return stay
	}
	return s.stayOffers[fp]
}

// cancelStay: ESC; the coins stay spent (the bed was taken), the rest
// of the night doesn't happen. Clears both the active stay and any
// standing offer.
func (s *Server) cancelStay(p *Player) {
	if s == nil || p == nil {
		return
	}
	fp := p.Fingerprint
	hadStay := s.stays[fp] != nil
	hadOffer := s.stayOffers[fp] != nil
	delete(s.stays, fp)
	delete(s.stayOffers, fp)
	if hadStay {
		if s.state != nil {
			s.state.setEvent(fp, "you climb out of bed mid-rest — mind the hangover")
		}
		slog.Info("stay cancelled", "fp", fp)
	} else if hadOffer && s.state != nil {
		s.state.setEvent(fp, "you wave off the bed — nothing was spent")
	}
}

// sleepLocked: the movement/hover pin — resting players can't walk
// (isBubble the same way the fight pin holds).
func (s *Server) sleepingLocked(p *Player) bool {
	if s == nil || p == nil {
		return false
	}
	_, asleep := s.stays[p.Fingerprint]
	return asleep
}

// stayCommandBlockLocked gates Command actions while an inn offer or a
// paid sleep is active; returns the player-visible refusal line ("" =
// allowed). A stuck pre-existing fight may still be resolved (corrupt
// legacy state recovery; WP-12 cleanup), but no new action can start.
func (s *Server) stayCommandBlockLocked(p *Player, cmd string) string {
	if s == nil || p == nil {
		return ""
	}
	switch cmd {
	case "noop", "stay-accept", "stay-cancel", "stay-decline":
		return ""
	}
	fp := p.Fingerprint
	if s.stays[fp] != nil {
		if (cmd == "attack" || cmd == "cast" || cmd == "flee") && s.state != nil {
			if f := s.state.fights[fp]; f != nil {
				// Legacy/manually seeded corrupted state (WP-12 respawn
				// cleanup test): resolve an already-open duel instead of
				// wedging; a real town-bound paid sleep always blocks.
				if st := s.stays[fp]; st != nil && st.townID == 0 {
					return ""
				}
			}
		}
		return "you're mid-sleep — [esc] climbs out"
	}
	if s.stayOffers[fp] != nil {
		return "the innkeeper waits for your answer — [enter] rest · [esc] decline"
	}
	return ""
}
