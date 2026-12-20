package ui

import (
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"

	"github.com/sp4aceman/ai-mud/internal/auth"
)

// UI-local login limits. The name limit matches the account-name bound;
// the password limit is a generous ceiling that still stops a paste from
// feeding unbounded memory into Argon2id.
const (
	loginMaxNameLen     = 32
	loginMaxPasswordLen = 128
)

// UI-local login backoff defaults (approved OQ-7: 5 failures → 30s,
// increasing, configurable). WP-10 owns the shared auth throttle policy;
// it can replace the per-session hook below with an account+source policy
// without changing the async login flow here.
const (
	loginBackoffThreshold = 5
	loginBackoffBaseDelay = 30 * time.Second
	loginBackoffMaxDelay  = 5 * time.Minute
)

// loginBackoff is the per-session retry throttle. Failures below the
// threshold are free; once the threshold is reached each further failure
// doubles the block (30s, 60s, 2m, …) up to maxDelay. A successful login
// resets it. The clock and limits are fields so tests stay deterministic
// and WP-10 can swap in a shared policy.
type loginBackoff struct {
	threshold int
	baseDelay time.Duration
	maxDelay  time.Duration
	now       func() time.Time

	failures     int
	blockedUntil time.Time
}

func defaultLoginBackoff() loginBackoff {
	return loginBackoff{
		threshold: loginBackoffThreshold,
		baseDelay: loginBackoffBaseDelay,
		maxDelay:  loginBackoffMaxDelay,
		now:       time.Now,
	}
}

func (b *loginBackoff) nowTime() time.Time {
	if b.now != nil {
		return b.now()
	}
	return time.Now()
}

func (b *loginBackoff) remainingWait() time.Duration {
	if b.blockedUntil.IsZero() {
		return 0
	}
	if rem := b.blockedUntil.Sub(b.nowTime()); rem > 0 {
		return rem
	}
	return 0
}

// recordFailure increments the consecutive-failure count and returns the
// delay applied (0 while still below the threshold).
func (b *loginBackoff) recordFailure() time.Duration {
	b.failures++
	delay := b.delayForFailure(b.failures)
	if delay > 0 {
		b.blockedUntil = b.nowTime().Add(delay)
	}
	return delay
}

func (b *loginBackoff) delayForFailure(failures int) time.Duration {
	if b.threshold <= 0 || failures < b.threshold || b.baseDelay <= 0 {
		return 0
	}
	delay := b.baseDelay
	for i := 0; i < failures-b.threshold; i++ {
		if b.maxDelay > 0 && delay >= b.maxDelay/2 {
			delay = b.maxDelay
			break
		}
		delay *= 2
	}
	if b.maxDelay > 0 && delay > b.maxDelay {
		delay = b.maxDelay
	}
	return delay
}

func (b *loginBackoff) reset() {
	b.failures = 0
	b.blockedUntil = time.Time{}
}

// formatLoginWait renders a wait duration as whole seconds, rounding up
// so "try again in 0s" never appears.
func formatLoginWait(d time.Duration) string {
	secs := int((d + time.Second - 1) / time.Second)
	if secs < 1 {
		secs = 1
	}
	return fmt.Sprintf("%ds", secs)
}

// loginResultMsg is the typed result of an off-loop password verification.
// It intentionally carries no plaintext password.
type loginResultMsg struct {
	id  auth.Identity
	err error
}

// loginCmd authenticates by name + password away from the Bubble Tea
// Update loop. tea.Cmd functions are run by the Bubble Tea runtime in
// their own goroutine; the Argon2id work happens there, and the typed
// result message is delivered back to Update on success or failure.
func loginCmd(accts *auth.Accounts, name, password string, base auth.Identity) tea.Cmd {
	return func() tea.Msg {
		if accts == nil {
			return loginResultMsg{err: fmt.Errorf("auth unavailable")}
		}
		acc, err := accts.Login(name, password, "ssh", base.Fingerprint)
		if err != nil {
			return loginResultMsg{err: err}
		}
		id := accts.IdentityForAccount(acc)
		id.Fingerprint = base.Fingerprint
		return loginResultMsg{id: id}
	}
}

// loginScreen: name + password for a returning player whose hands
// wander between machines. On success the account owns this
// connection's key too — the fingerprint is now one of its
// credentials, and the session lands in the world as that account.
type loginScreen struct {
	accts *auth.Accounts
	id    auth.Identity
	// throttle is the per-session login backoff hook (see loginBackoff).
	throttle loginBackoff

	nameIn, passIn textinput.Model
	focusIx        int // 0 = name, 1 = password
	errMsg         string
	pending        bool
	width, height  int
}

func newLoginScreen(accts *auth.Accounts, id auth.Identity) loginScreen {
	name := textinput.New()
	name.Placeholder = "account name"
	name.CharLimit = loginMaxNameLen
	name.Focus()

	pass := textinput.New()
	pass.Placeholder = "password"
	pass.EchoMode = textinput.EchoPassword
	pass.EchoCharacter = '•'
	pass.CharLimit = loginMaxPasswordLen

	return loginScreen{
		accts:    accts,
		id:       id,
		throttle: defaultLoginBackoff(),
		nameIn:   name,
		passIn:   pass,
	}
}

func (l loginScreen) Init() tea.Cmd { return textinput.Blink }

func (l loginScreen) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		l.width = msg.Width
		l.height = msg.Height
		return l, nil
	case loginResultMsg:
		return l.handleLoginResult(msg)
	case tea.KeyMsg:
		if msg.String() == "ctrl+c" {
			return l, tea.Quit
		}
		// While a login is in flight, swallow field edits, focus changes,
		// esc and duplicate enters. ctrl+c still quits above.
		if l.pending {
			return l, nil
		}
		switch msg.String() {
		case "esc":
			return l, gotoScreen(ScreenLanding)
		case "tab", "down":
			l.errMsg = ""
			l.focusIx = (l.focusIx + 1) % 2
			l.applyFocus()
			return l, nil
		case "up":
			l.errMsg = ""
			l.focusIx = (l.focusIx + 1) % 2
			l.applyFocus()
			return l, nil
		case "enter":
			return l.submit()
		}

		// Editing a field clears any stale validation/login error.
		l.errMsg = ""
		// route input into the focused field
		var cmd tea.Cmd
		if l.focusIx == 0 {
			l.nameIn, cmd = l.nameIn.Update(msg)
		} else {
			l.passIn, cmd = l.passIn.Update(msg)
		}
		return l, cmd
	}
	return l, nil
}

func (l loginScreen) handleLoginResult(msg loginResultMsg) (tea.Model, tea.Cmd) {
	if !l.pending {
		return l, nil // stale/duplicate result
	}
	l.pending = false
	if msg.err != nil {
		l.errMsg = "no such account — or the password slipped"
		if delay := l.throttle.recordFailure(); delay > 0 {
			l.errMsg = fmt.Sprintf("%s — try again in %s", l.errMsg, formatLoginWait(delay))
		}
		l.applyFocus()
		return l, nil
	}
	l.throttle.reset()
	l.errMsg = ""
	return l, swapIdentity(msg.id, ScreenGame)
}

// applyFocus syncs the two inputs' focus state with focusIx —
// textinput.Update drops keystrokes while blurred, so this is the
// authority on who receives typing.
func (l *loginScreen) applyFocus() {
	if l.focusIx == 1 {
		l.nameIn.Blur()
		l.passIn.Focus()
	} else {
		l.passIn.Blur()
		l.nameIn.Focus()
	}
}

// submit validates credentials and starts an async login; on success the
// result message swaps identity and lands in the world as the account.
func (l loginScreen) submit() (tea.Model, tea.Cmd) {
	if l.pending {
		return l, nil
	}
	if wait := l.throttle.remainingWait(); wait > 0 {
		l.errMsg = fmt.Sprintf("too many attempts — try again in %s", formatLoginWait(wait))
		return l, nil
	}
	name := strings.TrimSpace(l.nameIn.Value())
	password := l.passIn.Value()
	if name == "" || password == "" {
		l.errMsg = "both a name and a password, please"
		if name == "" {
			l.passIn.Blur()
			l.nameIn.Focus()
			l.focusIx = 0
		}
		return l, nil
	}
	if l.accts == nil {
		l.errMsg = "login is unavailable right now"
		return l, nil
	}

	l.pending = true
	l.errMsg = ""
	l.nameIn.Blur()
	l.passIn.Blur()
	return l, loginCmd(l.accts, name, password, l.id)
}

func (l loginScreen) View() string {
	var b strings.Builder
	b.WriteString("log in\n\n")
	b.WriteString("welcome back, denizen.\n\n")

	b.WriteString(l.nameIn.View() + "\n")
	b.WriteString(l.passIn.View() + "\n")

	if l.errMsg != "" {
		fmt.Fprintf(&b, "\n✗ %s\n", l.errMsg)
	}

	if l.pending {
		b.WriteString("\nchecking...")
	} else {
		b.WriteString("\nenter log in · tab next field · esc back")
	}
	return frame(l.width, l.height, b.String())
}
