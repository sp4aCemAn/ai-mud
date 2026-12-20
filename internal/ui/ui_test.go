package ui

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/bubbles/spinner"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"

	"github.com/sp4aceman/ai-mud/internal/auth"
	"github.com/sp4aceman/ai-mud/internal/game"
)

func testIdentity() auth.Identity {
	return auth.Identity{
		Fingerprint: "SHA256:testfp",
		User:        auth.User{ID: "guest", Name: "guest"},
		Verified:    true, // key-backed sessions verify in the handshake
	}
}

// anonTestIdentity is a key-less guest — no credential, password-only
// account creation path.
func anonTestIdentity() auth.Identity {
	return auth.Identity{Fingerprint: "", User: auth.User{ID: "guest", Name: "guest"}}
}

// newUITestWorld builds a fixed-seed flattened game server for UI tests
// (never time-seeded / W_SEED dependent).
func newUITestWorld(t *testing.T) *game.Server {
	t.Helper()
	world := game.NewServerWorld(game.WorldSpec{
		Name: "uitest", Seed: 20260909, WW: game.WorldW, WH: game.WorldH,
	})
	world.DebugFlattenWorld()
	return world
}

// newTestRouter wires the router to a real in-process game server, so
// the gameplay flow is exercised end to end without any transport.
func newTestRouter(t *testing.T) (tea.Model, *game.Server) {
	t.Helper()
	stateTickEvery = time.Millisecond // don't sleep in tests
	world := newUITestWorld(t)
	return NewRouter(testIdentity(), world), world
}

// newTestRouterWith is the same, with a chosen identity.
func newTestRouterWith(t *testing.T, id auth.Identity) (tea.Model, *game.Server) {
	t.Helper()
	stateTickEvery = time.Millisecond
	world := newUITestWorld(t)
	return NewRouter(id, world), world
}

var specialKeys = map[string]tea.KeyType{
	"enter":     tea.KeyEnter,
	"esc":       tea.KeyEsc,
	"backspace": tea.KeyBackspace,
	"up":        tea.KeyUp,
	"down":      tea.KeyDown,
	"left":      tea.KeyLeft,
	"right":     tea.KeyRight,
	"ctrl+c":    tea.KeyCtrlC,
}

func keyMsg(k string) tea.KeyMsg {
	if kt, ok := specialKeys[k]; ok {
		return tea.KeyMsg{Type: kt}
	}
	return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(k)}
}

// testCmdTimeout bounds how long a test waits for a returned Cmd before
// treating it as a UI timer (textinput blink / spinner tick) and moving
// on without wall-clock sleeps.
const testCmdTimeout = 15 * time.Millisecond

func runCmdTimeout(cmd tea.Cmd) (tea.Msg, bool) {
	if cmd == nil {
		return nil, false
	}
	ch := make(chan tea.Msg, 1)
	go func() { ch <- cmd() }()
	select {
	case msg := <-ch:
		return msg, true
	case <-time.After(testCmdTimeout):
		return nil, false
	}
}

// drive feeds key presses to the router, resolving immediate transition
// cmds while treating blink/tick cmds as background noise.
func drive(t *testing.T, r tea.Model, keys ...string) tea.Model {
	t.Helper()
	for _, k := range keys {
		m, cmd := r.Update(keyMsg(k))
		r = m
		if msg, ok := runCmdTimeout(cmd); ok && msg != nil {
			m, _ = r.Update(msg)
			r = m
		}
	}
	return r
}

// pump feeds msg to the router and executes returned cmds recursively (a
// mini bubbletea runtime) until the queue drains. It fails if the queue
// does not drain within budget instead of silently returning a partially
// progressed model. Self-rescheduling state ticks are processed once but
// not followed forever; spinner tick timers are substituted with their
// immediate tick message shape so tests don't sleep.
func pump(t *testing.T, r tea.Model, first tea.Msg, budget int) tea.Model {
	t.Helper()
	msgs := []tea.Msg{first}
	processed := 0
	for len(msgs) > 0 {
		if processed >= budget {
			t.Fatalf("pump exhausted %d-message budget with %d messages still queued",
				budget, len(msgs))
		}
		msg := msgs[0]
		msgs = msgs[1:]
		processed++
		m, cmd := r.Update(msg)
		r = m
		if _, isStateTick := msg.(stateTickMsg); isStateTick {
			continue // don't follow the infinite tick chain in tests
		}
		if got, ok := runCmdTimeout(cmd); ok && got != nil {
			msgs = append(msgs, got)
		} else if _, isSpinner := msg.(spinner.TickMsg); isSpinner {
			msgs = append(msgs, spinner.TickMsg{})
		}
	}
	return r
}

func activeScreen(r Router) tea.Model { return r.screen } // --- router / navigation ----------------------------------------------------

func TestRouterLandingNavigation(t *testing.T) {
	r, _ := newTestRouter(t)

	// [1] → auth screen
	r = drive(t, r, "1")
	if _, ok := activeScreen(r.(Router)).(authScreen); !ok {
		t.Fatalf("key 1 should route to auth screen, got %T", activeScreen(r.(Router)))
	}

	// back to landing, [2] → wizard
	r = drive(t, r, "esc", "esc", "2")
	if _, ok := activeScreen(r.(Router)).(charWizard); !ok {
		t.Fatalf("key 2 should route to wizard, got %T", activeScreen(r.(Router)))
	}

	// back to landing, one cursor step down then enter → wizard again
	r = drive(t, r, "esc", "esc", "down", "enter")
	if _, ok := activeScreen(r.(Router)).(charWizard); !ok {
		t.Fatalf("down+enter should route to wizard, got %T", activeScreen(r.(Router)))
	}

	// cursor down twice → past wizard, onto the login screen
	r = drive(t, r, "esc", "esc", "down", "down", "enter")
	if _, ok := activeScreen(r.(Router)).(loginScreen); !ok {
		t.Fatalf("two downs should reach the login screen, got %T", activeScreen(r.(Router)))
	}
}

func TestAuthScreenRouteAEndsInGame(t *testing.T) {
	r, world := newTestRouter(t)
	r = drive(t, r, "1")

	r = pump(t, r, spinner.TickMsg{}, 300)
	gs, ok := activeScreen(r.(Router)).(GameScreen)
	if !ok {
		t.Fatalf("route A should end in the game screen, got %T", activeScreen(r.(Router)))
	}
	if _, ok := world.State(testIdentity().Fingerprint); !ok {
		t.Fatal("entering the game should have joined the player to the world")
	}
	if gs.p.Name != "guest" {
		t.Fatalf("player should be named after identity, got %q", gs.p.Name)
	}
}

// --- character wizard --------------------------------------------------------

func TestWizardFullWalk(t *testing.T) {
	// anonymous session: minting an account — the password reveal is
	// mandatory (it's the body's only credential)
	r, _ := newTestRouterWith(t, anonTestIdentity())
	r = drive(t, r, "2")

	// invalid name rejected (stays on name step)
	r = drive(t, r, "a", "b", "enter")
	w := activeScreen(r.(Router)).(charWizard)
	if w.step != stepName || w.errMsg == "" {
		t.Fatalf("invalid name should stay on stepName with error, step=%d err=%q", w.step, w.errMsg)
	}

	// valid name → class → confirm → the one-time password reveal
	r = drive(t, r, "backspace", "backspace", "T", "h", "o", "r", "enter", "enter", "y")
	w = activeScreen(r.(Router)).(charWizard)
	if w.step != stepReveal {
		t.Fatalf("finished wizard should show the password reveal, step=%d", w.step)
	}
	if w.reveal == "" || len(w.reveal) != 25 {
		t.Fatalf("reveal must carry the 25-char generated password: %q", w.reveal)
	}

	// enter marks it kept and lands in the world
	r = drive(t, r, "enter")
	if _, ok := activeScreen(r.(Router)).(GameScreen); !ok {
		t.Fatalf("after the reveal, enter should land in the game, got %T", activeScreen(r.(Router)))
	}
	gs := activeScreen(r.(Router)).(GameScreen)
	if gs.id.User.Name != "Thor" || !gs.id.Verified {
		t.Fatalf("identity should be the new account, verified: %+v", gs.id)
	}
	m, _ := r.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	r = m.(Router)
	view := r.View()
	if !strings.Contains(view, "@") || !strings.Contains(view, "hp") {
		t.Fatalf("fresh account should enter a rendered game screen: %q", view)
	}
	if strings.Contains(view, w.reveal) {
		t.Fatal("rendered game screen leaked the one-time password")
	}
}

func TestWizardKeyedFreshShowsFallbackReveal(t *testing.T) {
	// keyed fresh session: the handshake already verified the player,
	// but the generated fallback password is surfaced once rather than
	// silently dropped.
	id := testIdentity()
	id.AccountFresh = true
	id.NewPassword = "generated-never-typed-1"
	r, _ := newTestRouterWith(t, id)

	r = drive(t, r, "2", "T", "h", "o", "r", "enter", "enter", "y")
	w, ok := activeScreen(r.(Router)).(charWizard)
	if !ok || w.step != stepReveal {
		t.Fatalf("keyed fresh sessions should show the fallback password reveal, got %T", activeScreen(r.(Router)))
	}
	if w.reveal != id.NewPassword {
		t.Fatalf("reveal should carry the handshake password: %q", w.reveal)
	}
	r = drive(t, r, "enter")
	gs, ok := activeScreen(r.(Router)).(GameScreen)
	if !ok {
		t.Fatalf("enter on reveal should land in the game, got %T", activeScreen(r.(Router)))
	}
	if gs.id.User.Name != "Thor" || gs.id.NewPassword != "" || gs.id.AccountFresh {
		t.Fatalf("identity should keep chosen name and consume the one-shot password: %+v", gs.id)
	}
	m, _ := r.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	r = m.(Router)
	view := r.View()
	if !strings.Contains(view, "@") || !strings.Contains(view, "hp") {
		t.Fatalf("game view should render player + HUD: %q", view)
	}
	if strings.Contains(view, id.NewPassword) {
		t.Fatalf("game view leaked the one-shot fallback password: %q", view)
	}
}

// TestWizardKeyedExisting goes straight in as well: no reveal, no mint.
func TestWizardKeyedExisting(t *testing.T) {
	id := testIdentity() // keyed, non-fresh
	id.AccountFresh = false
	r, _ := newTestRouterWith(t, id)
	r = drive(t, r, "2", "T", "h", "o", "r", "enter", "enter", "y")
	if _, ok := activeScreen(r.(Router)).(GameScreen); !ok {
		t.Fatalf("keyed non-fresh sessions should enter the world, got %T", activeScreen(r.(Router)))
	}
}

func TestWizardEscBacksOut(t *testing.T) {
	r, _ := newTestRouter(t)
	r = drive(t, r, "2", "T", "h", "o", "r", "enter") // name → class
	r = drive(t, r, "esc")                            // class → name
	if w := activeScreen(r.(Router)).(charWizard); w.step != stepName {
		t.Fatalf("esc on class step should go back to name, step=%d", w.step)
	}
	r = drive(t, r, "esc")
	if _, ok := activeScreen(r.(Router)).(Landing); !ok {
		t.Fatalf("esc on name step should return to landing, got %T", activeScreen(r.(Router)))
	}
}

func TestWizardRestartWithN(t *testing.T) {
	r, _ := newTestRouter(t)
	r = drive(t, r, "2", "T", "h", "o", "r", "enter", "enter", "n")
	w := activeScreen(r.(Router)).(charWizard)
	if w.step != stepName || w.name != "" {
		t.Fatalf("'n' should restart the wizard, step=%d name=%q", w.step, w.name)
	}
}

func TestRevealEscReturnsToLandingWithAccountRetained(t *testing.T) {
	// approved behavior (OQ-5): confirm is the last editable step;
	// reveal Esc must never return to confirm/re-create the account.
	r, _ := newTestRouterWith(t, anonTestIdentity())
	r = drive(t, r, "2", "T", "h", "o", "r", "enter", "enter", "y", "esc")
	landing, ok := activeScreen(r.(Router)).(Landing)
	if !ok {
		t.Fatalf("esc on the reveal should return to landing, got %T", activeScreen(r.(Router)))
	}
	if landing.id.User.Name != "Thor" {
		t.Fatalf("landing should retain the created account name, got %q", landing.id.User.Name)
	}
	if landing.notice == "" || !strings.Contains(strings.ToLower(landing.notice), "verify") {
		t.Fatalf("landing should prompt to re-verify/set password, notice=%q", landing.notice)
	}
	accts := r.(Router).accts
	acc, err := accts.Account("Thor")
	if err != nil {
		t.Fatalf("created account must be retained after reveal Esc: %v", err)
	}
	if acc.PasswordAcked {
		t.Fatal("skipping the reveal must not mark the account as acked")
	}
	if verified, _ := accts.Verified("Thor"); verified {
		t.Fatal("account should remain unverified until acked/set")
	}
}

// --- gameplay ----------------------------------------------------------------

func gameScreenAfterJoin(t *testing.T) (tea.Model, *game.Server) {
	t.Helper()
	r, world := newTestRouter(t)
	r = drive(t, r, "1")
	r = pump(t, r, spinner.TickMsg{}, 300)
	world.DebugFlattenWorld() // the resize regen re-rolls terrain — flatten again
	gs, ok := activeScreen(r.(Router)).(GameScreen)
	if !ok {
		t.Fatalf("expected game screen, got %T", activeScreen(r.(Router)))
	}
	if gs.width == 0 {
		// prime it with a terminal size like bubbletea would
		m, _ := r.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
		r = m.(Router)
	}
	world.DebugFlattenWorld()
	return r, world
}

func TestGameMovement(t *testing.T) {
	r, world := gameScreenAfterJoin(t)
	fp := testIdentity().Fingerprint
	start, _ := world.State(fp)

	r = drive(t, r, "j") // down (hjkl)
	p, _ := world.State(fp)
	if p.Y != start.Y+1 || p.X != start.X {
		t.Fatalf("j should move down: start=(%d,%d) now=(%d,%d)", start.X, start.Y, p.X, p.Y)
	}

	r = drive(t, r, "h", "l", "k") // left, right, up → back to start
	p, _ = world.State(fp)
	if p.X != start.X || p.Y != start.Y {
		t.Fatalf("h+l+k should return to start: now=(%d,%d)", p.X, p.Y)
	}

	r = drive(t, r, "w") // wasd up
	p, _ = world.State(fp)
	if p.Y != start.Y-1 {
		t.Fatalf("w should move up: Y=%d", p.Y)
	}

	r = drive(t, r, "s", "d") // down (back), right
	p, _ = world.State(fp)
	if p.X != start.X+1 || p.Y != start.Y {
		t.Fatalf("s+d should land one east of start: now=(%d,%d)", p.X, p.Y)
	}
}

func TestGameMovementBlockedWhileInventoryOpen(t *testing.T) {
	r, world := gameScreenAfterJoin(t)
	fp := testIdentity().Fingerprint
	start, _ := world.State(fp)

	r = drive(t, r, "i") // open inventory
	gs := activeScreen(r.(Router)).(GameScreen)
	if !gs.inv {
		t.Fatal("i should open the inventory")
	}
	r = drive(t, r, "j", "h")
	p, _ := world.State(fp)
	if p.X != start.X || p.Y != start.Y {
		t.Fatalf("movement must not leak through the overlay: (%d,%d)", p.X, p.Y)
	}

	r = drive(t, r, "esc")
	gs = activeScreen(r.(Router)).(GameScreen)
	if gs.inv {
		t.Fatal("esc should close the inventory")
	}
	r = drive(t, r, "j")
	p, _ = world.State(fp)
	if p.Y != start.Y+1 {
		t.Fatalf("movement should work again after closing: Y=%d", p.Y)
	}
}

func TestGameViewRenders(t *testing.T) {
	r, _ := gameScreenAfterJoin(t)
	v := r.View()

	if !strings.Contains(v, "@") {
		t.Fatal("player dot @ missing from view")
	}
	if !strings.Contains(v, "hp") || !strings.Contains(v, "mp") || !strings.Contains(v, "⚔") {
		t.Fatal("HUD lines missing (hp/mana/vitals)")
	}
	if !strings.Contains(v, "██████████") {
		t.Fatal("full HP bar missing")
	}

	r = drive(t, r, "i")
	v = r.View()
	if !strings.Contains(v, "Pack") {
		t.Fatal("inventory window title missing when open")
	}
	r = drive(t, r, "esc")
	if strings.Contains(r.View(), "Pack") {
		t.Fatal("inventory should be gone after esc")
	}
}

func TestShortFP(t *testing.T) {
	const long = "SHA256:AbCdEf1234567890"
	if got, want := shortFP(long), "…"+long[len(long)-8:]; got != want {
		t.Fatalf("long fp = %q, want %q", got, want)
	}
	if got := shortFP(""); got != "anonymous" {
		t.Fatalf("empty fp should say anonymous, got %q", got)
	}
	// Boundary: exactly 12 bytes is returned untouched; 13 truncates to
	// ellipsis + last 8 bytes.
	const exact12 = "123456789012"
	if got := shortFP(exact12); got != exact12 {
		t.Fatalf("12-byte fp changed: %q", got)
	}
	const thirteen = "1234567890123"
	if got, want := shortFP(thirteen), "…"+thirteen[len(thirteen)-8:]; got != want {
		t.Fatalf("13-byte fp = %q, want %q", got, want)
	}
}

// --- name validation ----------------------------------------------------------

func TestValidName(t *testing.T) {
	valid := []string{
		"Thor", "xena1", "A0b9", "grim thistle", "Fir Two",
		"Abe",              // 3 runes (lower boundary)
		"Abcdefghijklmnop", // 16 runes (upper boundary)
		"Abc Defghijklmno", // 16 runes with one internal space
	}
	invalid := []string{
		"", "ab", "1leading", "waytoolongnameaaaa", "sym!",
		"Ab",                // 2 runes (below minimum)
		"Abcdefghijklmnopq", // 17 runes (above maximum)
		"A  B",              // double space
		"Abc-",              // stray symbol
	}
	for _, n := range valid {
		if !ValidName(n) {
			t.Errorf("%q should be valid", n)
		}
	}
	for _, n := range invalid {
		if ValidName(n) {
			t.Errorf("%q should be invalid", n)
		}
	}
}

func TestLandingViewShowsIdentity(t *testing.T) {
	l := NewRouterWithAccounts(anonTestIdentity(), nil, nil)
	m, _ := l.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	l = m.(Router)
	v := l.View()
	if !strings.Contains(v, "guest") {
		t.Error("landing should show connected identity")
	}
	if !strings.Contains(v, "Join World") || !strings.Contains(v, "New Character") {
		t.Error("landing should show both menu options")
	}
	if !strings.Contains(v, "█████╗") {
		t.Error("landing should render the ASCII logo")
	}
}

func TestLandingKeyedAccountNamedGuestIsNotGuest(t *testing.T) {
	// guest sentinel collision fix: a keyed account named "guest" is a
	// real account, not the anonymous guest session.
	id := auth.Identity{
		Fingerprint: "SHA256:keyedguest",
		User:        auth.User{ID: "guest", Name: "guest"},
		Verified:    true,
	}
	l := NewRouterWithAccounts(id, nil, nil)
	m, _ := l.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	l = m.(Router)
	v := l.View()
	if !strings.Contains(v, "Play as guest") || !strings.Contains(v, "Switch account") {
		t.Fatalf("keyed account named guest should get account menu, got %q", v)
	}
	if strings.Contains(v, "Join World") {
		t.Fatal("keyed account named guest must not be treated as anonymous guest")
	}

	// unverified guard uses the same helper, not Name == "guest"
	accts := auth.NewAccounts(nil)
	unverified := id
	unverified.Verified = false
	g := newGameScreen(unverified, nil, accts)
	if !g.unverified {
		t.Fatal("verified=false keyed identity named guest must still be unverified")
	}
	guest := newGameScreen(anonTestIdentity(), nil, accts)
	if guest.unverified {
		t.Fatal("anonymous guest identity must not carry the unverified banner")
	}
}

// --- camera (world-viewport windowing) --------------------------------------

func TestCameraPansWithPlayer(t *testing.T) {
	r, _ := gameScreenAfterJoin(t) // terminal 80×24: pane ≥ world → cam pinned

	// a small pane: the world (40×12) stays 40×12; the viewport is
	// 38×9. Spawn is inside the horizontal dead zone (no x-pan) but
	// may sit low enough for one vertical snap — the invariant that
	// matters is the player inside the visible slice
	r, _ = r.Update(tea.WindowSizeMsg{Width: 40, Height: 14})
	gs := activeScreen(r.(Router)).(GameScreen)
	vw0, vh0 := gs.fieldSize()
	if gs.camX != 0 {
		t.Fatalf("spawn inside the dead zone should not pan horizontally: cam=(%d,%d)", gs.camX, gs.camY)
	}
	if gs.p.Y < gs.camY || gs.p.Y >= gs.camY+vh0 {
		t.Fatalf("spawn left the visible slice: cam=(%d,%d) pane %dx%d player (%d,%d)",
			gs.camX, gs.camY, vw0, vh0, gs.p.X, gs.p.Y)
	}

	// walk east well past the old rect: the world grows; the camera
	// pans once the player leaves the dead zone and rides behind them
	for i := 0; i < 25; i++ { // spawn 20 → 45 (the world grows east)
		r = drive(t, r, "l")
	}
	gs = activeScreen(r.(Router)).(GameScreen)
	vw, _ := gs.fieldSize()
	wantX := clamp(gs.p.X-(vw-1-camPad), gs.world.OriginX, gs.world.OriginX+gs.world.W-vw)
	if gs.p.X <= game.WorldW {
		t.Fatalf("player should roam past the old rect: %d,%d", gs.p.X, gs.p.Y)
	}
	if gs.camX != wantX {
		t.Fatalf("camera did not ride with the player: cam=%d want=%d", gs.camX, wantX)
	}
	if gs.p.Y < gs.camY || gs.p.Y >= gs.camY+9 {
		t.Fatalf("player not visible in the slice: cam=(%d,%d) player (%d,%d)", gs.camX, gs.camY, gs.p.X, gs.p.Y)
	}

	// and back west: the dead zone is lazy — mid-panes do NOT pan
	// (the player is still comfortably visible)…
	for i := 0; i < 25; i++ {
		r = drive(t, r, "h")
	}
	gs = activeScreen(r.(Router)).(GameScreen)
	if gs.camX != wantX {
		t.Fatalf("walking inside the dead zone must not pan: cam=%d want=%d", gs.camX, wantX)
	}
	// …but far west yanks it fully back toward the old origin
	for i := 0; i < 70; i++ {
		r = drive(t, r, "h")
	}
	gs = activeScreen(r.(Router)).(GameScreen)
	if gs.camX > wantX-16 {
		t.Fatalf("reaching far west should pan back hard: cam=%d", gs.camX)
	}
}

func TestCameraSmallWorldStaysPut(t *testing.T) {
	// pane far larger than the world: full-block render, camera at 0,0
	r, _ := gameScreenAfterJoin(t)
	gs := activeScreen(r.(Router)).(GameScreen)
	r, _ = r.Update(tea.WindowSizeMsg{Width: 200, Height: 60})
	gs = activeScreen(r.(Router)).(GameScreen)
	if gs.camX != 0 || gs.camY != 0 {
		t.Fatalf("small world must not pan: cam=(%d,%d)", gs.camX, gs.camY)
	}
	vw, vh := gs.fieldSize()
	if vw != game.WorldW || vh != game.WorldH {
		t.Fatalf("viewport should equal the world: %dx%d", vw, vh)
	}
}

func TestCameraFieldRendersDots(t *testing.T) {
	r, world := gameScreenAfterJoin(t)
	gs := activeScreen(r.(Router)).(GameScreen)

	x0, y0 := 22, 4
	if _, err := world.SpawnEnemyGroup(game.SpawnEnemyGroupSpec{Name: "sighted patrol",
		Count: 1, Level: 1, X: &x0, Y: &y0}); err != nil {
		t.Fatalf("spawn: %v", err)
	}
	// a state tick pulls the snapshot (dots + version) into the screen
	r, _ = r.Update(stateTickMsg{})
	gs = activeScreen(r.(Router)).(GameScreen)
	field := gs.renderField()
	lines := strings.Split(field, "\n")
	rely := y0 - gs.camY
	reli := x0 - gs.camX
	if rely < 0 || len(lines) <= rely {
		t.Fatalf("dot row out of the viewport: %d", rely)
	}
	row := []rune(lines[rely])
	if reli < 0 || len(row) <= reli || row[reli] != 'x' {
		t.Fatalf("enemy dot missing from visible slice at %d,%d (cam %d,%d): %q",
			x0, y0, gs.camX, gs.camY, string(row))
	}
}

// --- town gate (町) ----------------------------------------------------------

func gateRow(t *testing.T, g GameScreen, yWorld int) []rune {
	t.Helper()
	lines := strings.Split(g.renderField(), "\n")
	ry := yWorld - g.camY
	if ry < 0 || len(lines) <= ry {
		t.Fatalf("gate row %d out of the viewport", yWorld)
	}
	return []rune(lines[ry])
}

func TestGateGlyphWalkableAndPainted(t *testing.T) {
	r, world := gameScreenAfterJoin(t)
	gs := activeScreen(r.(Router)).(GameScreen)
	sum := gs.world
	spawnX, spawnY := sum.SpawnX, sum.SpawnY

	// paint the kanji gate one tile east of spawn (authored edit row)
	if _, err := world.PlaceObject(game.ObjectSpec{
		Kind:  "edit",
		Tiles: json.RawMessage(fmt.Sprintf(`[{"x":%d,"y":%d,"g":"町"}]`, spawnX+1, spawnY)),
	}); err != nil {
		t.Fatalf("paint gate: %v", err)
	}
	r, _ = r.Update(stateTickMsg{}) // pull the new version into the screen
	gs = activeScreen(r.(Router)).(GameScreen)

	rowBefore := gateRow(t, gs, spawnY)
	gateIdx := spawnX + 1 - gs.camX
	// the DATA keeps the canonical wide kanji, the RENDER maps it to a
	// 1-cell block — rows render uniform width again. Measure with a
	// real terminal-width library, not the renderer's own helper.
	if rowBefore[gateIdx] != '#' {
		t.Fatalf("gate glyph not rendered as the 1-cell block: %q", string(rowBefore))
	}
	if w := ansi.StringWidth(string(rowBefore)); w != game.WorldW {
		t.Fatalf("gate row must render one cell per tile: width=%d want=%d", w, game.WorldW)
	}

	// stepping onto 町 is walkable
	r = drive(t, r, "l")
	gs = activeScreen(r.(Router)).(GameScreen)
	if gs.p.X != spawnX+1 || gs.p.Y != spawnY {
		t.Fatalf("walking onto the gate should land the player there: (%d,%d)", gs.p.X, gs.p.Y)
	}
	field := gs.renderField()
	lines := strings.Split(field, "\n")
	rowOver := []rune(lines[spawnY-gs.camY])
	// '@' composites over the gate in the render — plain one-cell math
	// (the gate renders as the 1-cell block, no wide-cell ambiguity)
	if w := ansi.StringWidth(string(rowOver)); w != game.WorldW {
		t.Fatalf("row under the player must stay aligned: %d want %d", w, game.WorldW)
	}
	overIdx := gs.p.X - gs.camX
	if overIdx >= len(rowOver) || rowOver[overIdx] != '@' {
		t.Fatalf("@ must sit over the gate tile: %q", string(rowOver))
	}
	if ansi.StringWidth(string(rowBefore)) != ansi.StringWidth(string(rowOver)) {
		t.Fatalf("splice must not change row display width")
	}
}

// TestUIDrivesTownDoor drives the real UI stack through a claimed
// 町 door: the world view swaps for the town pane, and the '='
// doorway restores the world view with exact return coords.
func TestUIDrivesTownDoor(t *testing.T) {
	r, world := gameScreenAfterJoin(t)
	gs := activeScreen(r.(Router)).(GameScreen)
	spawnX, spawnY := gs.world.SpawnX, gs.world.SpawnY

	// author a village row east of spawn; the door paints intrinsically
	doorX, doorY := spawnX+2, spawnY
	obj, err := world.PlaceObject(game.ObjectSpec{
		Kind: "village", Name: "rounder hold", Radius: 4,
		X: &doorX, Y: &doorY,
	})
	if err != nil {
		t.Fatalf("place village: %v", err)
	}
	if obj.X != doorX || obj.Y != doorY {
		t.Fatalf("door coords: %+v", obj)
	}
	if world.TileAt(doorX, doorY) != game.TileGate {
		t.Fatal("the village's 町 did not paint intrinsically")
	}

	// position the player adjacent (movement is movement-tests' job)
	if p, ok := world.State("SHA256:testfp"); ok {
		p.X, p.Y = doorX-1, doorY
		world.DebugSetPlayer("SHA256:testfp", p)
	} else {
		t.Fatal("player state")
	}
	// step EAST onto the door
	r = drive(t, r, "l")
	gs = activeScreen(r.(Router)).(GameScreen)
	if world.DebugTownRef("SHA256:testfp") == nil {
		t.Fatal("the claimed gate should nest the player")
	}
	// world coords: the town's materialized inside coords
	insideView := gs.world
	if insideView.W >= game.WorldW || insideView.H >= game.WorldH {
		t.Fatalf("town view didn't swap: %dx%d", insideView.W, insideView.H)
	}

	// walk WEST from the entry: over the '=' doorway → docked back out
	r = drive(t, r, "h")
	gs = activeScreen(r.(Router)).(GameScreen)
	if world.DebugTownRef("SHA256:testfp") != nil {
		t.Fatal("the doorway should clear the nesting")
	}
	if gs.p.X != doorX-1 || gs.p.Y != doorY {
		t.Fatalf("return coords: (%d,%d) want (%d,%d)", gs.p.X, gs.p.Y, doorX-1, doorY)
	}
	if world.WorldSummary("SHA256:testfp").InTown {
		t.Fatal("summary must report the outside truth again")
	}
}

// TestUIStoreOverlayInTown drives the real UI stack through a claimed
// town door into a storekeep bump: the shared public counter must
// mount (Result.Shop in the reply, the store overlay rendered) and a
// step of plain walking dismisses it.
func TestUIStoreOverlayInTown(t *testing.T) {
	r, world := gameScreenAfterJoin(t)
	gs := activeScreen(r.(Router)).(GameScreen)
	spawnX, spawnY := gs.world.SpawnX, gs.world.SpawnY

	// author a village east of spawn with a storekeeper whose wares
	// carry one global ref + one namespaced local item
	villX, villY := spawnX+2, spawnY
	data, _ := json.Marshal(map[string]any{
		"items": []map[string]any{{
			"id": "counterhold:embercask", "name": "ember cask",
			"desc": "pours slow", "price": 15,
			"kind": "potion", "effect": "hp:+6", "inv": "ember casks",
		}},
		"npcs": []map[string]any{
			{"type": "storekeep", "name": "Quinn", "x": 4, "y": 3,
				"wares": []string{"potion:dark", "counterhold:embercask"}},
		},
	})
	obj, err := world.PlaceObject(game.ObjectSpec{
		Kind: "village", Name: "counterhold", Radius: 4,
		X: &villX, Y: &villY, Data: data,
	})
	if err != nil {
		t.Fatalf("place village: %v", err)
	}
	if obj.ID == 0 {
		t.Fatal("placed village missing id")
	}

	// step onto the door
	if p, ok := world.State("SHA256:testfp"); !ok {
		t.Fatal("player not present")
	} else {
		p.X, p.Y = villX-1, villY
		world.DebugSetPlayer("SHA256:testfp", p)
	}
	r = drive(t, r, "l")
	if world.DebugTownRef("SHA256:testfp") == nil {
		t.Fatal("door step should nest")
	}

	// inside: find Quinn, set the testing rig beside him, bump east
	tp := world.DebugTownRef("SHA256:testfp")
	tc := world.DebugTown(tp.TownID)
	if tc == nil {
		t.Fatal("town state")
	}
	vx, vy := -1, -1
	for _, d := range tc.Dots {
		if d.Name == "Quinn" && d.Role == "storekeep" {
			vx, vy = d.X, d.Y
		}
	}
	if vx < 0 {
		t.Fatal("storekeep dot missing")
	}
	// bump east toward the counter (rig position: DebugSetPlayer path)
	if p, ok := world.State("SHA256:testfp"); ok {
		p.X, p.Y = vx-1, vy
		world.DebugSetPlayer("SHA256:testfp", p)
	}
	r = drive(t, r, "l")
	gs = activeScreen(r.(Router)).(GameScreen)
	if gs.shop == nil {
		t.Fatalf("the storekeep bump should have mounted the counter: %+v", gs.p)
	}
	if gs.shop.Keeper != "Quinn" || len(gs.shop.Lines) != 2 {
		t.Fatalf("authored counter wrong: %+v", gs.shop)
	}
}

// TestUIStoreOverlayUnmountsOnClose: the apply path mirrors the server
// truth — after ESC the server drops the browsing ref, so the next
// Result's nil Shop must unmount the overlay (no stale frame).
func TestUIStoreOverlayUnmountsOnClose(t *testing.T) {
	r, world := gameScreenAfterJoin(t)
	gs := activeScreen(r.(Router)).(GameScreen)

	// mount a counter directly on the mount surface: place the village
	// counter the same way the door test does, then bump it twice.
	spawnX, spawnY := gs.world.SpawnX, gs.world.SpawnY
	villX, villY := spawnX+2, spawnY
	data, _ := json.Marshal(map[string]any{
		"npcs": []map[string]any{
			{"type": "storekeep", "name": "Quinn", "x": 4, "y": 3,
				"wares": []string{"potion:dark"}},
		},
	})
	if _, err := world.PlaceObject(game.ObjectSpec{
		Kind: "village", Name: "unmounthold", Radius: 4, X: &villX, Y: &villY, Data: data,
	}); err != nil {
		t.Fatalf("place village: %v", err)
	}

	if p, ok := world.State("SHA256:testfp"); ok {
		p.X, p.Y = villX-1, villY
		world.DebugSetPlayer("SHA256:testfp", p)
	}
	r = drive(t, r, "l") // through the door
	if world.DebugTownRef("SHA256:testfp") == nil {
		t.Fatal("door step should nest")
	}
	tc := world.DebugTown(world.DebugTownRef("SHA256:testfp").TownID)
	if tc == nil {
		t.Fatal("town state")
	}
	vx, vy := -1, -1
	for _, d := range tc.Dots {
		if d.Name == "Quinn" && d.Role == "storekeep" {
			vx, vy = d.X, d.Y
		}
	}
	if vx < 0 {
		t.Fatal("storekeep dot missing")
	}
	if p, ok := world.State("SHA256:testfp"); ok {
		p.X, p.Y = vx-1, vy
		world.DebugSetPlayer("SHA256:testfp", p)
	}
	r = drive(t, r, "l") // bump the counter
	gs = activeScreen(r.(Router)).(GameScreen)
	if gs.shop == nil {
		t.Fatal("the counter should have mounted")
	}

	// esc closes: the apply path drops the overlay off the server truth
	r = drive(t, r, "esc")
	gs = activeScreen(r.(Router)).(GameScreen)
	if gs.shop != nil {
		t.Fatal("escaped overlay must unmount via the server mirror")
	}

	// and a second close (server already dropped the ref) stays clean
	// with no overlay resurrection
	r = drive(t, r, "esc")
	gs = activeScreen(r.(Router)).(GameScreen)
	if gs.shop != nil {
		t.Fatal("the overlay must never resurrect from a stale mirror")
	}
}

// --- WP-07 wiring, UX and sanitization regressions ---------------------------

// fakeCombat is a small PlayerView+CombatView fake that records server
// commands and returns a mutable Result snapshot.
type fakeCombat struct {
	player   game.Player
	world    game.World
	result   game.Result
	commands []string
	resizes  [][2]int
}

func newFakeCombat() *fakeCombat {
	w := game.World{W: game.WorldW, H: game.WorldH, Tiles: make([]string, game.WorldH)}
	for i := range w.Tiles {
		w.Tiles[i] = strings.Repeat(",", game.WorldW)
	}
	p := game.Player{
		Fingerprint: "SHA256:fakefp", Name: "Tester", Level: 1,
		HP: 10, MaxHP: 10, Mana: 5, MaxMana: 5, X: 5, Y: 5,
		Inventory: map[string]int{},
	}
	return &fakeCombat{player: p, world: w, result: game.Result{Player: p, World: w}}
}

func (f *fakeCombat) Join(string, string) game.Player  { return f.player }
func (f *fakeCombat) State(string) (game.Player, bool) { return f.player, true }
func (f *fakeCombat) Move(_ string, dx, dy int) (game.Player, bool) {
	f.player.X += dx
	f.player.Y += dy
	return f.player, true
}
func (f *fakeCombat) WorldView(string) game.World { return f.world }
func (f *fakeCombat) Interact(string, int, int) game.Result {
	f.commands = append(f.commands, "interact")
	return f.result
}
func (f *fakeCombat) Command(_ string, cmd string, _ int) game.Result {
	f.commands = append(f.commands, cmd)
	switch cmd {
	case "close":
		f.result.Shop = nil
	case "talk-close":
		f.result.Talk = nil
	case "stay-accept":
		if f.result.Stay != nil && f.result.Stay.Offer {
			st := *f.result.Stay
			st.Offer = false
			st.Lines = []string{"rest"}
			st.Stage = 0
			f.result.Stay = &st
		}
	case "stay-decline", "stay-cancel":
		f.result.Stay = nil
	case "flee":
		f.result.Fight = nil
	}
	return f.result
}
func (f *fakeCombat) Resize(_ string, w, h int) game.Result {
	f.resizes = append(f.resizes, [2]int{w, h})
	return f.result
}

func fakeGameIdentity() auth.Identity {
	return auth.Identity{
		Fingerprint: "SHA256:fakefp",
		User:        auth.User{ID: "Tester", Name: "Tester"},
		Verified:    true,
	}
}

func TestNewRouterDirectGameLandsInGame(t *testing.T) {
	stateTickEvery = time.Millisecond
	accts := auth.NewAccounts(nil)
	world := newUITestWorld(t)
	id := testIdentity()

	r := NewRouterDirectGame(id, world, accts)
	gs, ok := activeScreen(r).(GameScreen)
	if !ok {
		t.Fatalf("NewRouterDirectGame should land on ScreenGame, got %T", activeScreen(r))
	}
	if _, ok := world.State(id.Fingerprint); !ok {
		t.Fatal("direct game router should join the player")
	}
	if gs.accts != accts {
		t.Fatal("GameScreen must receive the router's shared Accounts")
	}
}

func TestSingleTickChainSurvivesIdentitySwapAndWindowPriming(t *testing.T) {
	stateTickEvery = time.Millisecond
	accts := auth.NewAccounts(nil)
	fc := newFakeCombat()
	id := fakeGameIdentity()

	r := NewRouterDirectGame(id, fc, accts)
	oldGS := activeScreen(r).(GameScreen)
	oldToken := oldGS.tick
	if oldToken == nil {
		t.Fatal("game screen must have a tick token")
	}

	// simulate a WindowSizeMsg primed router swap: the new screen keeps
	// the terminal dimensions
	m, _ := r.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	r = m.(Router)
	m, swapCmd := r.Update(identitySwapMsg{id: id, next: ScreenGame})
	r = m.(Router)
	newGS := activeScreen(r).(GameScreen)
	if newGS.width != 80 || newGS.height != 24 {
		t.Fatalf("identity swap should prime new GameScreen size: %dx%d", newGS.width, newGS.height)
	}
	if newGS.tick == nil || newGS.tick.seq == oldToken.seq {
		t.Fatal("identity swap should mint a fresh tick token")
	}
	if swapCmd == nil {
		t.Fatal("identity swap should schedule the new screen init")
	}

	// stale tick from the replaced screen is dropped and does not call
	// the world or schedule another tick
	fc.commands = nil
	m, staleCmd := r.Update(stateTickMsg{token: oldToken})
	r = m.(Router)
	if staleCmd != nil {
		t.Fatal("stale stateTick must not schedule a new tick chain")
	}
	if len(fc.commands) != 0 {
		t.Fatalf("stale stateTick must not refresh/call the world: %v", fc.commands)
	}

	// fresh tick refreshes exactly once and continues only its token
	gsAfter := activeScreen(r).(GameScreen)
	freshToken := gsAfter.tick
	m, nextCmd := r.Update(stateTickMsg{token: freshToken})
	r = m.(Router)
	if nextCmd == nil {
		t.Fatal("fresh stateTick must schedule the next tick")
	}
	if len(fc.commands) != 1 || fc.commands[0] != "noop" {
		t.Fatalf("fresh tick should issue one noop refresh, got %v", fc.commands)
	}
	freshMsg, ok := nextCmd().(stateTickMsg)
	if !ok || freshMsg.token == nil || freshMsg.token.seq != freshToken.seq {
		t.Fatalf("next tick should carry the active token, got %#v", freshMsg)
	}
}

func TestVerifyTypingDoesNotTriggerShortcutsOrResubmitStaleInput(t *testing.T) {
	stateTickEvery = time.Millisecond
	accts := auth.NewAccounts(nil)
	acc, _, err := accts.CreateNamed("Thor")
	if err != nil {
		t.Fatalf("CreateNamed: %v", err)
	}
	id := accts.IdentityForAccount(acc) // anonymous, unacked
	var r tea.Model = NewRouterDirectGame(id, nil, accts)

	r = drive(t, r, "v")
	gs := activeScreen(r.(Router)).(GameScreen)
	if !gs.verify {
		t.Fatal("v should open the verify overlay")
	}
	// mode-specific empty error
	r = drive(t, r, "n", "enter")
	gs = activeScreen(r.(Router)).(GameScreen)
	if !strings.Contains(gs.vErr, "name") {
		t.Fatalf("empty name error should be mode-specific, got %q", gs.vErr)
	}

	// typing c/a/t/n/p inside the name input must edit the input only
	r = drive(t, r, "c")
	gs = activeScreen(r.(Router)).(GameScreen)
	if !gs.verify || gs.vMode != "name" || gs.vInput.Value() != "c" {
		t.Fatalf("typing c in name input must not ack/close: verify=%v mode=%q val=%q",
			gs.verify, gs.vMode, gs.vInput.Value())
	}
	if verified, _ := accts.Verified("Thor"); verified {
		t.Fatal("typing c in name input must not ack the account")
	}
	r = drive(t, r, "a", "t", "n", "p")
	gs = activeScreen(r.(Router)).(GameScreen)
	if gs.vInput.Value() != "catnp" {
		t.Fatalf("typing should append to input, got %q", gs.vInput.Value())
	}
	if gs.vMode != "name" {
		t.Fatalf("typing p/n in input must not switch modes, got %q", gs.vMode)
	}

	// esc cancels input mode and clears the stale value
	r = drive(t, r, "esc")
	gs = activeScreen(r.(Router)).(GameScreen)
	if !gs.verify || gs.vMode != "" || gs.vInput.Value() != "" {
		t.Fatalf("esc in input should return to chooser with cleared input: verify=%v mode=%q val=%q",
			gs.verify, gs.vMode, gs.vInput.Value())
	}

	// password mode: c/n/p are literal characters, secret not acted on
	r = drive(t, r, "p", "c", "n", "p")
	gs = activeScreen(r.(Router)).(GameScreen)
	if gs.vMode != "pass" || gs.vInput.Value() != "cnp" {
		t.Fatalf("typing cnp in password input should stay in pass mode: mode=%q val=%q",
			gs.vMode, gs.vInput.Value())
	}
	if verified, _ := accts.Verified("Thor"); verified {
		t.Fatal("typing in password input must not set/ack the password")
	}
	r = drive(t, r, "esc")
	gs = activeScreen(r.(Router)).(GameScreen)
	if !gs.verify || gs.vMode != "" || gs.vInput.Value() != "" {
		t.Fatalf("esc in password input should clear the secret: verify=%v mode=%q val=%q",
			gs.verify, gs.vMode, gs.vInput.Value())
	}
	r = drive(t, r, "esc")
	gs = activeScreen(r.(Router)).(GameScreen)
	if gs.verify {
		t.Fatal("esc in chooser should close verify overlay")
	}
}

func TestVerifySharedAccountsPersistRenameSetPasswordAck(t *testing.T) {
	stateTickEvery = time.Millisecond
	accts := auth.NewAccounts(nil)
	acc, _, err := accts.CreateNamed("Thor")
	if err != nil {
		t.Fatalf("CreateNamed: %v", err)
	}
	id := accts.IdentityForAccount(acc)
	var r tea.Model = NewRouterDirectGame(id, nil, accts)

	// rename persists (and typing n in the name is literal)
	r = drive(t, r, "v", "n", "B", "r", "y", "n", "enter")
	gs := activeScreen(r.(Router)).(GameScreen)
	if gs.id.User.Name != "Bryn" {
		t.Fatalf("renamed identity should be Bryn, got %q", gs.id.User.Name)
	}
	if got, err := accts.Account("Bryn"); err != nil || got.Name != "Bryn" {
		t.Fatalf("rename must persist in shared Accounts: %+v err=%v", got, err)
	}
	if _, err := accts.Account("Thor"); err == nil {
		t.Fatal("old account name should be gone after rename")
	}
	if !gs.unverified {
		t.Fatal("renaming is not an ack; account stays unverified")
	}

	// set password persists + acks (12+ chars per auth password policy)
	r = drive(t, r, "v", "p", "c", "a", "t", "n", "a", "p", "1", "2", "3", "4", "5", "6", "enter")
	gs = activeScreen(r.(Router)).(GameScreen)
	if !gs.id.Verified || gs.unverified {
		t.Fatalf("set password should verify identity: %+v", gs.id)
	}
	if verified, _ := accts.Verified("Bryn"); !verified {
		t.Fatal("SetPassword must persist PasswordAcked in shared Accounts")
	}
	if _, err := accts.Login("Bryn", "catnap123456", "ssh", ""); err != nil {
		t.Fatalf("new password should log in against shared Accounts: %v", err)
	}

	// ack persists on another account
	acc2, _, err := accts.CreateNamed("Aria")
	if err != nil {
		t.Fatalf("CreateNamed Aria: %v", err)
	}
	var r2 tea.Model = NewRouterDirectGame(accts.IdentityForAccount(acc2), nil, accts)
	r2 = drive(t, r2, "v", "c")
	gs2 := activeScreen(r2.(Router)).(GameScreen)
	if gs2.verify || gs2.unverified || !gs2.id.Verified {
		t.Fatalf("ack should close overlay and verify: %+v", gs2.id)
	}
	if verified, _ := accts.Verified("Aria"); !verified {
		t.Fatal("AckPassword must persist in shared Accounts")
	}
}

func TestStateTickRefreshesStayAndClearsStaleOverlays(t *testing.T) {
	accts := auth.NewAccounts(nil)
	fc := newFakeCombat()
	gs := newGameScreen(fakeGameIdentity(), fc, accts)

	stay := &game.Stay{TownName: "Inn", Keeper: "Mira", Lines: []string{"one", "two"}, Stage: 0}
	fc.result.Stay = stay
	fc.result.Shop = &game.Shop{Keeper: "Quinn", Pitch: "hi", Lines: []game.ShopItem{{Name: "tonic"}}}
	fc.result.Talk = &game.Talk{Name: "Nia", TownName: "Inn", Lines: []game.TalkLine{{Text: "hello"}}}
	fc.result.Fight = &game.Fight{Name: "ghouls", EnemyHP: 5, EnemyMaxHP: 10, PlayerHP: 10, PlayerMaxHP: 10}

	m, cmd := gs.Update(stateTickMsg{})
	gs = m.(GameScreen)
	if cmd == nil {
		t.Fatal("state tick must reschedule")
	}
	if gs.stay == nil || gs.stay.Stage != 0 {
		t.Fatalf("stay overlay should mount on tick: %+v", gs.stay)
	}
	if gs.shop == nil || gs.talk == nil || gs.fight == nil {
		t.Fatal("talk/shop/fight overlays should mount on tick")
	}

	// server advances stay stage and closes the other overlays
	fc.result.Stay = &game.Stay{TownName: "Inn", Keeper: "Mira", Lines: []string{"one", "two"}, Stage: 1}
	fc.result.Shop = nil
	fc.result.Talk = nil
	fc.result.Fight = nil
	m, _ = gs.Update(stateTickMsg{})
	gs = m.(GameScreen)
	if gs.stay == nil || gs.stay.Stage != 1 {
		t.Fatalf("stay overlay should advance on tick, got %+v", gs.stay)
	}
	if gs.shop != nil || gs.talk != nil || gs.fight != nil {
		t.Fatalf("stale overlays must clear on tick: shop=%v talk=%v fight=%v", gs.shop, gs.talk, gs.fight)
	}
}

func TestShopIClosesServerSessionBeforePack(t *testing.T) {
	accts := auth.NewAccounts(nil)
	fc := newFakeCombat()
	gs := newGameScreen(fakeGameIdentity(), fc, accts)
	gs.shop = &game.Shop{Keeper: "Quinn", Pitch: "hi", Lines: []game.ShopItem{{Name: "tonic"}}}
	fc.result.Shop = gs.shop

	m, _ := gs.Update(keyMsg("i"))
	gs = m.(GameScreen)
	if !gs.inv || gs.shop != nil {
		t.Fatalf("i should close shop and open pack: inv=%v shop=%v", gs.inv, gs.shop)
	}
	if len(fc.commands) == 0 || fc.commands[len(fc.commands)-1] != "close" {
		t.Fatalf("shop i must send server close command, got %v", fc.commands)
	}
}

func TestWizardKeyedPersistsChosenNameAndShowsRevealOnce(t *testing.T) {
	stateTickEvery = time.Millisecond
	accts := auth.NewAccounts(nil)
	id, err := accts.Identify("SHA256:keyfresh-persist")
	if err != nil {
		t.Fatalf("Identify: %v", err)
	}
	if !id.AccountFresh || id.NewPassword == "" {
		t.Fatalf("fresh keyed identity expected: %+v", id)
	}
	orig := id.User.Name

	var r tea.Model = NewRouterWithAccounts(id, nil, accts)
	r = drive(t, r, "2", "T", "h", "o", "r", "enter", "down", "enter", "y")
	w, ok := activeScreen(r.(Router)).(charWizard)
	if !ok || w.step != stepReveal {
		t.Fatalf("keyed fresh wizard should show reveal, got %T", activeScreen(r.(Router)))
	}
	if w.reveal != id.NewPassword {
		t.Fatalf("reveal must be the generated fallback password: %q", w.reveal)
	}
	got, err := accts.Account("Thor")
	if err != nil || got.Name != "Thor" {
		t.Fatalf("chosen name must persist by rename: %+v err=%v", got, err)
	}
	if _, err := accts.Account(orig); err == nil {
		t.Fatal("original auto name should be renamed away")
	}
	credAcc, err := accts.LookupByCredential("ssh", "SHA256:keyfresh-persist")
	if err != nil || credAcc.Name != "Thor" {
		t.Fatalf("credential must follow renamed account: %+v err=%v", credAcc, err)
	}
	if credAcc.PasswordAcked {
		t.Fatal("reveal should not ack before enter")
	}

	// Esc skips the one-time reveal but keeps the account and returns to
	// landing with a re-verify/set-password prompt (never confirm)
	m, cmd := r.Update(keyMsg("esc"))
	r = m.(Router)
	if cmd != nil {
		if msg := cmd(); msg != nil {
			m, _ = r.Update(msg)
			r = m.(Router)
		}
	}
	landing, ok := activeScreen(r.(Router)).(Landing)
	if !ok {
		t.Fatalf("reveal Esc should land on Landing, got %T", activeScreen(r.(Router)))
	}
	if landing.id.User.Name != "Thor" || landing.notice == "" {
		t.Fatalf("landing should retain account + prompt: id=%+v notice=%q", landing.id.User, landing.notice)
	}
	if _, err := accts.Account("Thor"); err != nil {
		t.Fatalf("account must remain after reveal Esc: %v", err)
	}
}

func TestWizardKeyedRevealEnterAcksAndEnters(t *testing.T) {
	stateTickEvery = time.Millisecond
	accts := auth.NewAccounts(nil)
	id, err := accts.Identify("SHA256:keyfresh-enter")
	if err != nil {
		t.Fatalf("Identify: %v", err)
	}
	var r tea.Model = NewRouterWithAccounts(id, nil, accts)
	r = drive(t, r, "2", "T", "h", "o", "r", "enter", "enter", "y", "enter")
	gs, ok := activeScreen(r.(Router)).(GameScreen)
	if !ok {
		t.Fatalf("reveal enter should land in game, got %T", activeScreen(r.(Router)))
	}
	if gs.id.User.Name != "Thor" || !gs.id.Verified || gs.id.NewPassword != "" || gs.id.AccountFresh {
		t.Fatalf("upgraded identity wrong: %+v", gs.id)
	}
	if verified, _ := accts.Verified("Thor"); !verified {
		t.Fatal("reveal enter must ack the account")
	}
}

func TestRenderSanitizesDynamicText(t *testing.T) {
	bad := "Q\x1b[31m\x1b]52;c;x\x07"
	cases := map[string]string{
		"talk": renderTalk(&game.Talk{
			TownName: bad, Name: bad, Lines: []game.TalkLine{{Text: bad}},
		}),
		"shop": renderShop(&game.Shop{
			Keeper: bad, Town: bad, Pitch: bad,
			Lines: []game.ShopItem{{Name: bad, Desc: bad, Price: 1}},
		}),
		"fight": renderFight(&game.Fight{Name: bad, Last: bad, EnemyHP: 1, EnemyMaxHP: 1, PlayerHP: 1, PlayerMaxHP: 1}),
		"stay":  renderStay(&game.Stay{TownName: bad, Keeper: bad, Offer: true, Cost: 1}),
		"stay-line": renderStay(&game.Stay{
			TownName: bad, Lines: []string{bad}, Stage: 0,
		}),
		"log": func() string {
			g := GameScreen{log: []string{bad}}
			return g.renderLog()
		}(),
		"pack": renderPack(game.Player{Inventory: map[string]int{bad: 1}}),
		"verify": func() string {
			g := GameScreen{
				id:   auth.Identity{User: auth.User{ID: "x", Name: bad}},
				vErr: bad,
			}
			return g.renderVerify()
		}(),
		"landing": func() string {
			l := Landing{
				id:     auth.Identity{User: auth.User{ID: "x", Name: bad}},
				notice: bad,
			}
			return l.View()
		}(),
	}
	for name, out := range cases {
		if strings.Contains(out, "\x1b") || strings.Contains(out, "\x07") || strings.Contains(out, "\r") {
			t.Errorf("%s render leaked raw escape/control sequence: %q", name, out)
		}
		if !strings.Contains(out, "Q") {
			t.Errorf("%s render lost sanitized visible text: %q", name, out)
		}
	}
}

func TestWindowSizeDebouncesIntoOneResize(t *testing.T) {
	accts := auth.NewAccounts(nil)
	fc := newFakeCombat()
	gs := newGameScreen(fakeGameIdentity(), fc, accts)

	m, cmd := gs.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	gs = m.(GameScreen)
	if cmd == nil || !gs.resizeScheduled {
		t.Fatalf("first WindowSizeMsg should schedule one resize: cmd=%v scheduled=%v", cmd != nil, gs.resizeScheduled)
	}
	if gs.pendingResizeW != 80 || gs.pendingResizeH != 24 {
		t.Fatalf("pending resize = %dx%d, want 80x24", gs.pendingResizeW, gs.pendingResizeH)
	}
	if len(fc.resizes) != 0 {
		t.Fatalf("resize fired before debounce trail: %v", fc.resizes)
	}

	// A second WindowSizeMsg within the same burst coalesces: no second
	// timer, only the latest pending dimensions stick.
	m, cmd = gs.Update(tea.WindowSizeMsg{Width: 90, Height: 30})
	gs = m.(GameScreen)
	if cmd != nil {
		t.Fatal("coalesced WindowSizeMsg must not schedule a second resize timer")
	}
	if !gs.resizeScheduled || gs.pendingResizeW != 90 || gs.pendingResizeH != 30 {
		t.Fatalf("coalesced pending state wrong: scheduled=%v dims=%dx%d",
			gs.resizeScheduled, gs.pendingResizeW, gs.pendingResizeH)
	}
	if len(fc.resizes) != 0 {
		t.Fatalf("resize fired mid-burst: %v", fc.resizes)
	}

	// The trailing resizeDoneMsg fires exactly one Resize with the last
	// burst dimensions (world growth floor applied).
	m, cmd = gs.Update(resizeDoneMsg{})
	gs = m.(GameScreen)
	if cmd != nil || gs.resizeScheduled {
		t.Fatalf("resizeDone should clear scheduling without new cmd: cmd=%v scheduled=%v", cmd != nil, gs.resizeScheduled)
	}
	if len(fc.resizes) != 1 {
		t.Fatalf("Resize calls = %d, want 1: %v", len(fc.resizes), fc.resizes)
	}
	field := innerSize(90, 30)
	wantW, wantH := field.w, field.h
	if fc.world.W > wantW {
		wantW = fc.world.W
	}
	if fc.world.H > wantH {
		wantH = fc.world.H
	}
	if fc.resizes[0] != [2]int{wantW, wantH} {
		t.Fatalf("Resize args = %v, want [%d %d]", fc.resizes[0], wantW, wantH)
	}
}

func TestGameModalsDispatchByKey(t *testing.T) {
	accts := auth.NewAccounts(nil)

	t.Run("talk", func(t *testing.T) {
		fc := newFakeCombat()
		fc.result.Talk = &game.Talk{
			Name: "Rosie", TownName: "Inn",
			Lines: []game.TalkLine{{Text: "hello"}, {Text: "bye"}},
		}
		gs := newGameScreen(fakeGameIdentity(), fc, accts)
		m, _ := gs.Update(stateTickMsg{})
		gs = m.(GameScreen)
		fc.commands = nil // drop the tick's refresh "noop"
		if gs.talk == nil {
			t.Fatal("state tick did not mount talk overlay")
		}
		if view := renderTalk(gs.talk); !strings.Contains(view, "Rosie") ||
			!strings.Contains(view, "next (1/2)") {
			t.Fatalf("talk render missing content/pager: %q", view)
		}
		// Movement keys are swallowed while a modal is open.
		before := len(fc.commands)
		m, _ = gs.Update(keyMsg("l"))
		gs = m.(GameScreen)
		if len(fc.commands) != before {
			t.Fatalf("movement leaked through talk modal: %v", fc.commands)
		}
		m, _ = gs.Update(keyMsg("enter"))
		gs = m.(GameScreen)
		if len(fc.commands) != 1 || fc.commands[0] != "talk-advance" {
			t.Fatalf("enter did not dispatch talk-advance: %v", fc.commands)
		}
		m, _ = gs.Update(keyMsg("esc"))
		gs = m.(GameScreen)
		if len(fc.commands) != 2 || fc.commands[1] != "talk-close" {
			t.Fatalf("esc did not dispatch talk-close: %v", fc.commands)
		}
		if gs.talk != nil {
			t.Fatalf("closed talk overlay survived: %+v", gs.talk)
		}
	})

	t.Run("fight", func(t *testing.T) {
		fc := newFakeCombat()
		fc.result.Fight = &game.Fight{
			Name: "wights", Count: 1, EnemyHP: 5, EnemyMaxHP: 5,
			PlayerHP: 10, PlayerMaxHP: 10,
		}
		gs := newGameScreen(fakeGameIdentity(), fc, accts)
		m, _ := gs.Update(stateTickMsg{})
		gs = m.(GameScreen)
		fc.commands = nil // drop the tick's refresh "noop"
		if gs.fight == nil {
			t.Fatal("state tick did not mount fight overlay")
		}
		if view := renderFight(gs.fight); !strings.Contains(view, "unholy duel") ||
			!strings.Contains(view, "[a]ttack") {
			t.Fatalf("fight render missing actions: %q", view)
		}
		m, _ = gs.Update(keyMsg("a"))
		gs = m.(GameScreen)
		m, _ = gs.Update(keyMsg("c"))
		gs = m.(GameScreen)
		m, _ = gs.Update(keyMsg("esc"))
		gs = m.(GameScreen)
		want := []string{"attack", "cast", "flee"}
		if len(fc.commands) != len(want) {
			t.Fatalf("fight key dispatch = %v, want %v", fc.commands, want)
		}
		for i := range want {
			if fc.commands[i] != want[i] {
				t.Fatalf("fight command %d = %q, want %q (all=%v)",
					i, fc.commands[i], want[i], fc.commands)
			}
		}
		if gs.fight != nil {
			t.Fatalf("fled fight overlay survived: %+v", gs.fight)
		}
	})

	t.Run("stay offer accept and cancel", func(t *testing.T) {
		fc := newFakeCombat()
		fc.result.Stay = &game.Stay{TownName: "Inn", Keeper: "Dunna", Cost: 5, Offer: true}
		gs := newGameScreen(fakeGameIdentity(), fc, accts)
		m, _ := gs.Update(stateTickMsg{})
		gs = m.(GameScreen)
		fc.commands = nil // drop the tick's refresh "noop"
		if gs.stay == nil || !gs.stay.Offer {
			t.Fatalf("state tick did not mount stay offer: %+v", gs.stay)
		}
		if view := renderStay(gs.stay); !strings.Contains(view, "a bed takes 5 coins") ||
			!strings.Contains(view, "[enter] sleep") {
			t.Fatalf("offer render wrong: %q", view)
		}
		m, _ = gs.Update(keyMsg("enter"))
		gs = m.(GameScreen)
		if len(fc.commands) != 1 || fc.commands[0] != "stay-accept" {
			t.Fatalf("enter did not dispatch stay-accept: %v", fc.commands)
		}
		if gs.stay == nil || gs.stay.Offer {
			t.Fatalf("accepted sleep overlay not active: %+v", gs.stay)
		}
		if view := renderStay(gs.stay); !strings.Contains(view, "sleeping 1/1") {
			t.Fatalf("active stay render wrong: %q", view)
		}
		m, _ = gs.Update(keyMsg("esc"))
		gs = m.(GameScreen)
		if len(fc.commands) != 2 || fc.commands[1] != "stay-cancel" {
			t.Fatalf("esc did not dispatch stay-cancel: %v", fc.commands)
		}
		if gs.stay != nil {
			t.Fatalf("cancelled stay overlay survived: %+v", gs.stay)
		}
	})

	t.Run("stay offer decline", func(t *testing.T) {
		fc := newFakeCombat()
		fc.result.Stay = &game.Stay{TownName: "Inn", Keeper: "Dunna", Cost: 5, Offer: true}
		gs := newGameScreen(fakeGameIdentity(), fc, accts)
		m, _ := gs.Update(stateTickMsg{})
		gs = m.(GameScreen)
		fc.commands = nil // drop the tick's refresh "noop"
		m, _ = gs.Update(keyMsg("esc"))
		gs = m.(GameScreen)
		if len(fc.commands) != 1 || fc.commands[0] != "stay-decline" {
			t.Fatalf("esc did not dispatch stay-decline: %v", fc.commands)
		}
		if gs.stay != nil {
			t.Fatalf("declined offer overlay survived: %+v", gs.stay)
		}
	})
}

func TestVerifyOverlayErrorsAndQuitGuard(t *testing.T) {
	accts := auth.NewAccounts(nil)
	if _, _, err := accts.CreateNamed("Taken"); err != nil {
		t.Fatalf("CreateNamed Taken: %v", err)
	}
	acc, _, err := accts.CreateNamed("Thor")
	if err != nil {
		t.Fatalf("CreateNamed Thor: %v", err)
	}
	id := accts.IdentityForAccount(acc) // unacked anonymous account
	var m tea.Model = NewRouterDirectGame(id, nil, accts)
	gs := activeScreen(m.(Router)).(GameScreen)
	if !gs.unverified {
		t.Fatal("unacked account should carry unverified state")
	}

	// Unverified quit guard: first ctrl+c warns, second quits.
	m, cmd := gs.Update(keyMsg("ctrl+c"))
	gs = m.(GameScreen)
	if cmd != nil || !gs.quitAsk {
		t.Fatalf("first unverified ctrl+c should only arm quit guard: cmd=%v quitAsk=%v", cmd != nil, gs.quitAsk)
	}
	m, cmd = gs.Update(keyMsg("ctrl+c"))
	gs = m.(GameScreen)
	if cmd == nil {
		t.Fatal("second ctrl+c should return tea.Quit")
	}
	if _, ok := cmd().(tea.QuitMsg); !ok {
		t.Fatalf("second ctrl+c did not quit: %T", cmd())
	}

	// Open verify overlay and drive mode-specific validation errors.
	m, _ = gs.Update(keyMsg("v"))
	gs = m.(GameScreen)
	if !gs.verify {
		t.Fatal("v should open verify overlay")
	}
	m, _ = gs.Update(keyMsg("n"))
	gs = m.(GameScreen)
	m, _ = gs.Update(keyMsg("enter"))
	gs = m.(GameScreen)
	if !strings.Contains(gs.vErr, "name cannot be empty") {
		t.Fatalf("empty name error wrong: %q", gs.vErr)
	}
	for _, ch := range []string{"a", "b"} {
		m, _ = gs.Update(keyMsg(ch))
		gs = m.(GameScreen)
	}
	m, _ = gs.Update(keyMsg("enter"))
	gs = m.(GameScreen)
	if !strings.Contains(gs.vErr, "3–16") {
		t.Fatalf("invalid name error wrong: %q", gs.vErr)
	}

	// Renaming onto an existing account surfaces a taken error and leaves
	// both accounts intact.
	m, _ = gs.Update(keyMsg("esc"))
	gs = m.(GameScreen)
	m, _ = gs.Update(keyMsg("n"))
	gs = m.(GameScreen)
	for _, ch := range []string{"T", "a", "k", "e", "n"} {
		m, _ = gs.Update(keyMsg(ch))
		gs = m.(GameScreen)
	}
	m, _ = gs.Update(keyMsg("enter"))
	gs = m.(GameScreen)
	if !strings.Contains(gs.vErr, "taken") {
		t.Fatalf("rename conflict error wrong: %q", gs.vErr)
	}
	if _, err := accts.Account("Thor"); err != nil {
		t.Fatalf("conflicting rename lost Thor: %v", err)
	}
	if _, err := accts.Account("Taken"); err != nil {
		t.Fatalf("conflicting rename damaged Taken: %v", err)
	}

	// Weak password is rejected by the shared auth policy; account stays
	// unverified and the overlay stays open.
	m, _ = gs.Update(keyMsg("esc"))
	gs = m.(GameScreen)
	m, _ = gs.Update(keyMsg("p"))
	gs = m.(GameScreen)
	for _, ch := range []string{"s", "h", "o", "r", "t", "1", "2"} {
		m, _ = gs.Update(keyMsg(ch))
		gs = m.(GameScreen)
	}
	m, _ = gs.Update(keyMsg("enter"))
	gs = m.(GameScreen)
	if gs.vErr == "" || gs.vMode != "pass" {
		t.Fatalf("weak password should fail in place: err=%q mode=%q", gs.vErr, gs.vMode)
	}
	if verified, _ := accts.Verified("Thor"); verified {
		t.Fatal("weak password must not verify the account")
	}

	// A policy-valid password succeeds and swaps to the verified identity.
	m, _ = gs.Update(keyMsg("esc"))
	gs = m.(GameScreen)
	m, _ = gs.Update(keyMsg("p"))
	gs = m.(GameScreen)
	for _, ch := range strings.Split("catnap123456", "") {
		m, _ = gs.Update(keyMsg(ch))
		gs = m.(GameScreen)
	}
	m, swapCmd := gs.Update(keyMsg("enter"))
	gs = m.(GameScreen)
	if swapCmd == nil {
		t.Fatalf("valid password should swap identity (err=%q)", gs.vErr)
	}
	swap, ok := swapCmd().(identitySwapMsg)
	if !ok || swap.next != ScreenGame || swap.id.User.Name != "Thor" || !swap.id.Verified {
		t.Fatalf("valid password swap wrong: %#v", swapCmd())
	}
	if verified, _ := accts.Verified("Thor"); !verified {
		t.Fatal("valid password did not verify Thor")
	}

	// Verified identities never open the verify overlay and quit at once.
	verifiedGS := newGameScreen(fakeGameIdentity(), newFakeCombat(), accts)
	m, _ = verifiedGS.Update(keyMsg("v"))
	verifiedGS = m.(GameScreen)
	if verifiedGS.verify {
		t.Fatal("verified identity must not open verify overlay")
	}
	_, quitCmd := verifiedGS.Update(keyMsg("ctrl+c"))
	if quitCmd == nil {
		t.Fatal("verified ctrl+c should quit immediately")
	}
	if _, ok := quitCmd().(tea.QuitMsg); !ok {
		t.Fatalf("verified ctrl+c did not quit: %T", quitCmd())
	}
}

// --- WP-08 async login, pending state, limits and backoff --------------------

func TestLoginSubmitIsAsyncPendingAndSucceeds(t *testing.T) {
	accts := auth.NewAccounts(nil)
	_, password, err := accts.CreateNamed("Bryn")
	if err != nil {
		t.Fatalf("CreateNamed Bryn: %v", err)
	}

	id := auth.Identity{
		Fingerprint: "SHA256:login-async-fp",
		User:        auth.User{ID: "guest", Name: "guest"},
	}
	l := newLoginScreen(accts, id)
	m, _ := l.Update(keyMsg("Bryn"))
	l = m.(loginScreen)
	m, _ = l.Update(tea.KeyMsg{Type: tea.KeyTab})
	l = m.(loginScreen)
	if l.focusIx != 1 {
		t.Fatalf("tab should focus password, focusIx=%d", l.focusIx)
	}
	m, _ = l.Update(keyMsg(password))
	l = m.(loginScreen)
	if l.nameIn.Value() != "Bryn" || l.passIn.Value() != password {
		t.Fatalf("inputs not populated: name=%q pass=%q", l.nameIn.Value(), l.passIn.Value())
	}

	// Submit must return immediately with a command + pending state; it must
	// not run the Argon2 verify inside Update.
	m, login := l.Update(keyMsg("enter"))
	l = m.(loginScreen)
	if !l.pending {
		t.Fatal("submit should enter pending state")
	}
	if login == nil {
		t.Fatal("submit must return an async tea.Cmd instead of blocking Update")
	}
	if !strings.Contains(l.View(), "checking...") {
		t.Fatalf("pending view should show checking...: %q", l.View())
	}
	if strings.Contains(l.View(), password) {
		t.Fatal("pending view must never render the plaintext password")
	}
	if _, err := accts.LookupByCredential("ssh", id.Fingerprint); err == nil {
		t.Fatal("Update must not have completed the login (credential attached) synchronously")
	}

	// Duplicate submit/enter and field edits are ignored while pending.
	m, dup := l.Update(keyMsg("enter"))
	l = m.(loginScreen)
	if dup != nil || !l.pending {
		t.Fatalf("duplicate submit while pending should be ignored: cmd=%v pending=%v", dup != nil, l.pending)
	}
	beforeName := l.nameIn.Value()
	m, edit := l.Update(keyMsg("x"))
	l = m.(loginScreen)
	if edit != nil || !l.pending || l.nameIn.Value() != beforeName {
		t.Fatalf("edits while pending should be ignored: cmd=%v pending=%v name=%q", edit != nil, l.pending, l.nameIn.Value())
	}
	m, esc := l.Update(keyMsg("esc"))
	l = m.(loginScreen)
	if esc != nil || !l.pending {
		t.Fatalf("esc while pending should be ignored: cmd=%v pending=%v", esc != nil, l.pending)
	}

	// Running the returned command yields the typed result message.
	resMsg := login()
	res, ok := resMsg.(loginResultMsg)
	if !ok {
		t.Fatalf("login cmd should return typed loginResultMsg, got %T", resMsg)
	}
	if res.err != nil {
		t.Fatalf("login failed: %v", res.err)
	}
	m, swapCmd := l.Update(res)
	l = m.(loginScreen)
	if l.pending {
		t.Fatal("success result should clear pending")
	}
	if swapCmd == nil {
		t.Fatal("success result should emit identity swap")
	}
	swap, ok := swapCmd().(identitySwapMsg)
	if !ok {
		t.Fatalf("success should emit identitySwapMsg, got %T", swapCmd())
	}
	if swap.next != ScreenGame || swap.id.User.Name != "Bryn" || swap.id.Fingerprint != id.Fingerprint {
		t.Fatalf("identity swap wrong: next=%v id=%+v", swap.next, swap.id)
	}
	// Existing account-level key attach semantics stay intact.
	attached, err := accts.LookupByCredential("ssh", id.Fingerprint)
	if err != nil || attached.Name != "Bryn" {
		t.Fatalf("login should attach session key to account: %+v err=%v", attached, err)
	}
}

func TestLoginFailureShowsGenericErrorAndClearsOnEdit(t *testing.T) {
	accts := auth.NewAccounts(nil)
	if _, _, err := accts.CreateNamed("Thor"); err != nil {
		t.Fatalf("CreateNamed: %v", err)
	}
	l := newLoginScreen(accts, testIdentity())
	m, _ := l.Update(keyMsg("Thor"))
	l = m.(loginScreen)
	m, _ = l.Update(tea.KeyMsg{Type: tea.KeyTab})
	l = m.(loginScreen)
	m, _ = l.Update(keyMsg("not-the-password"))
	l = m.(loginScreen)
	m, cmd := l.Update(keyMsg("enter"))
	l = m.(loginScreen)
	if cmd == nil || !l.pending {
		t.Fatalf("submit should be pending with cmd: cmd=%v pending=%v", cmd != nil, l.pending)
	}
	res, ok := cmd().(loginResultMsg)
	if !ok || res.err == nil {
		t.Fatalf("wrong password should return loginResultMsg error, got %#v", res)
	}
	m, next := l.Update(res)
	l = m.(loginScreen)
	if next != nil || l.pending {
		t.Fatalf("failure must not transition and must clear pending: next=%v pending=%v", next != nil, l.pending)
	}
	if !strings.Contains(l.errMsg, "no such account — or the password slipped") {
		t.Fatalf("generic login error missing: %q", l.errMsg)
	}
	if l.throttle.failures != 1 || l.throttle.remainingWait() != 0 {
		t.Fatalf("first failure should count once without delay: failures=%d wait=%v",
			l.throttle.failures, l.throttle.remainingWait())
	}
	// Editing clears the stale error.
	m, _ = l.Update(keyMsg("x"))
	l = m.(loginScreen)
	if l.errMsg != "" {
		t.Fatalf("typing should clear login error, got %q", l.errMsg)
	}
}

func TestLoginErrorClearedOnFocusChange(t *testing.T) {
	l := newLoginScreen(auth.NewAccounts(nil), testIdentity())
	m, _ := l.Update(keyMsg("enter")) // empty fields → validation error
	l = m.(loginScreen)
	if l.errMsg == "" || l.focusIx != 0 {
		t.Fatalf("empty submit should set name error and focus name: err=%q focus=%d", l.errMsg, l.focusIx)
	}
	m, _ = l.Update(tea.KeyMsg{Type: tea.KeyTab})
	l = m.(loginScreen)
	if l.errMsg != "" || l.focusIx != 1 {
		t.Fatalf("tab focus change should clear error: err=%q focus=%d", l.errMsg, l.focusIx)
	}
	m, _ = l.Update(keyMsg("enter")) // name still empty
	l = m.(loginScreen)
	if l.errMsg == "" {
		t.Fatal("validation error expected when name is empty")
	}
	m, _ = l.Update(keyMsg("T"))
	l = m.(loginScreen)
	if l.errMsg != "" || l.nameIn.Value() != "T" {
		t.Fatalf("edit should clear error and append input: err=%q name=%q", l.errMsg, l.nameIn.Value())
	}
}

func TestLoginInputCharLimits(t *testing.T) {
	l := newLoginScreen(auth.NewAccounts(nil), testIdentity())
	if l.nameIn.CharLimit != 32 {
		t.Fatalf("name CharLimit = %d, want 32", l.nameIn.CharLimit)
	}
	if l.passIn.CharLimit != 128 {
		t.Fatalf("password CharLimit = %d, want 128", l.passIn.CharLimit)
	}

	m, _ := l.Update(keyMsg(strings.Repeat("a", 200)))
	l = m.(loginScreen)
	if got := len([]rune(l.nameIn.Value())); got != loginMaxNameLen {
		t.Fatalf("name should truncate to %d chars, got %d", loginMaxNameLen, got)
	}
	m, _ = l.Update(tea.KeyMsg{Type: tea.KeyTab})
	l = m.(loginScreen)
	m, _ = l.Update(keyMsg(strings.Repeat("b", 300)))
	l = m.(loginScreen)
	if got := len([]rune(l.passIn.Value())); got != loginMaxPasswordLen {
		t.Fatalf("password should truncate to %d chars, got %d", loginMaxPasswordLen, got)
	}
}

func TestLoginBackoffIncrementsCapsAndResetsOnSuccess(t *testing.T) {
	accts := auth.NewAccounts(nil)
	l := newLoginScreen(accts, testIdentity())
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	l.throttle.now = func() time.Time { return now }
	l.nameIn.SetValue("Thor")
	l.passIn.SetValue("catnap123456")

	failOnce := func() {
		t.Helper()
		m, cmd := l.Update(keyMsg("enter"))
		l = m.(loginScreen)
		if cmd == nil || !l.pending {
			t.Fatalf("retry should be allowed to start: cmd=%v pending=%v err=%q", cmd != nil, l.pending, l.errMsg)
		}
		m, next := l.Update(loginResultMsg{err: fmt.Errorf("auth: wrong password")})
		l = m.(loginScreen)
		if next != nil {
			t.Fatal("failed login must not transition")
		}
		if l.pending {
			t.Fatal("failed login must clear pending")
		}
	}

	for i := 1; i < loginBackoffThreshold; i++ {
		failOnce()
		if rem := l.throttle.remainingWait(); rem != 0 {
			t.Fatalf("failure %d below threshold should not delay, got %v", i, rem)
		}
	}

	// Threshold failure applies the base delay (30s) and blocks submit.
	failOnce()
	if got := l.throttle.remainingWait(); got != loginBackoffBaseDelay {
		t.Fatalf("failure %d delay = %v, want %v", loginBackoffThreshold, got, loginBackoffBaseDelay)
	}
	if !strings.Contains(l.errMsg, "try again in 30s") {
		t.Fatalf("threshold failure should report wait: %q", l.errMsg)
	}
	m, blocked := l.Update(keyMsg("enter"))
	l = m.(loginScreen)
	if blocked != nil || l.pending {
		t.Fatalf("submit while blocked should be ignored: cmd=%v pending=%v", blocked != nil, l.pending)
	}
	if !strings.Contains(l.errMsg, "too many attempts") || !strings.Contains(l.errMsg, "30s") {
		t.Fatalf("blocked submit should explain backoff: %q", l.errMsg)
	}

	// Successive failures double the wait up to the max cap.
	wants := []time.Duration{60 * time.Second, 120 * time.Second, 240 * time.Second, loginBackoffMaxDelay, loginBackoffMaxDelay}
	for _, want := range wants {
		now = now.Add(l.throttle.remainingWait())
		if rem := l.throttle.remainingWait(); rem != 0 {
			t.Fatalf("wait should expire at fake clock boundary: %v", rem)
		}
		failOnce()
		if got := l.throttle.remainingWait(); got != want {
			t.Fatalf("subsequent backoff delay = %v, want %v (failures=%d)", got, want, l.throttle.failures)
		}
	}

	// After the final wait, a successful result resets failure state.
	now = now.Add(l.throttle.remainingWait())
	m, cmd := l.Update(keyMsg("enter"))
	l = m.(loginScreen)
	if cmd == nil || !l.pending {
		t.Fatalf("submit should be allowed after cap wait: cmd=%v pending=%v", cmd != nil, l.pending)
	}
	id := testIdentity()
	id.User = auth.User{ID: "Thor", Name: "Thor"}
	m, swapCmd := l.Update(loginResultMsg{id: id})
	l = m.(loginScreen)
	if swapCmd == nil {
		t.Fatal("success should emit identity swap")
	}
	if swap, ok := swapCmd().(identitySwapMsg); !ok || swap.next != ScreenGame || swap.id.User.Name != "Thor" {
		t.Fatalf("success transition wrong: %#v", swapCmd())
	}
	if l.throttle.failures != 0 || l.throttle.remainingWait() != 0 || l.errMsg != "" {
		t.Fatalf("success should reset backoff/error: failures=%d wait=%v err=%q",
			l.throttle.failures, l.throttle.remainingWait(), l.errMsg)
	}
}
