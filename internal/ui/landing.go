package ui

import (
	"fmt"
	"strings"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/sp4aceman/ai-mud/internal/auth"
	"github.com/sp4aceman/ai-mud/internal/game"
)

// logo is the landing screen title. ASCII art is required (per design).
const logo = "" +
	"           █████╗ ██╗    ███╗   ███╗██╗   ██╗██████╗\n" +
	"          ██╔══██╗██║    ████╗ ████║██║   ██║██╔══██╗\n" +
	"          ███████║██║    ██╔████╔██║██║   ██║██║  ██║\n" +
	"          ██╔══██║██║    ██║╚██╔╝██║██║   ██║██║  ██║\n" +
	"          ██║  ██║██║    ██║ ╚═╝ ██║╚██████╔╝██████╔╝\n" +
	"          ╚═╝  ╚═╝╚═╝    ╚═╝     ╚═╝ ╚═════╝ ╚═════╝\n" +
	"                                                /===-_---~~~~~~~~~------____\n" +
	"                                                |===-~___                _,-'\n" +
	"                 -==\\\\                         `//~\\\\   ~~~~`---.___.-~~\n" +
	"             ______-==|                         | |  \\\\           _-~`\n" +
	"       __--~~~  ,-/-==\\\\                        | |   `\\        ,'\n" +
	"    _-~       /'    |  \\\\                      / /      \\      /\n" +
	"  .'        /       |   \\\\                   /' /        \\   /'\n" +
	" /  ____  /         |    \\`\\.__/-~~ ~ \\ _ _/'  /          \\/'\n" +
	"/-'~    ~~~~~---__  |     ~-/~         ( )   /'        _--~`\n" +
	"                  \\_|      /        _)   ;  ),   __--~~\n" +
	"                    '~~--_/      _-~/-  / \\   '-~ \\\n" +
	"                   {\\__--_/}    / \\\\_>- )<__\\      \\\n" +
	"                   /'   (_/  _-~  | |__>--<__|      |\n" +
	"                  |0  0 _/) )-~     | |__>--<__|     |\n" +
	"                  / /~ ,_/       / /__>---<__/      |\n" +
	"                 o o _//        /-~_>---<__-~      /\n" +
	"                 (^(~          /~_>---<__-      _-~\n" +
	"                ,/|           /__>--<__/     _-~\n" +
	"             ,//('(          |__>--<__|     /                  .----_\n" +
	"            ( ( '))          |__>--<__|    |                 /' _---_~\\\n" +
	"         `-)) )) (           |__>--<__|    |               /'  /     ~\\`\\\n" +
	"        ,/,'//( (             \\__>--<__\\    \\            /'  //        ||\n" +
	"      ,( ( ((, ))              ~-__>--<_~-_  ~--____---~' _/'/        /'\n" +
	"    `~/  )` ) ,/|                 ~-_~>--<_/-__       __-~ _/\n" +
	"  ._-~//( )/ )) `                    ~~-'_/_/ /~~~~~~~__--~\n" +
	"   ;'( ')/ ,)(                              ~~~~~~~~~~\n" +
	"  ' ') '( (/\n" +
	"    '   '  `\n"

type landingOption struct {
	key   string // direct-select key
	label string
	id    ScreenID
}

// isGuestIdentity is a temporary local stand-in for auth.Identity.IsGuest
// (WP-10 adds the explicit flag). It must not treat a keyed account that
// happens to be named "guest" as the anonymous guest session: a guest has
// no SSH fingerprint and none of the account lifecycle flags.
// Follow-up for WP-10: replace this with id.IsGuest() and delete the
// name/fingerprint heuristic.
func isGuestIdentity(id auth.Identity) bool {
	if id.Fingerprint != "" || id.Verified || id.AccountFresh || id.NewPassword != "" {
		return false
	}
	return id.User.Name == "guest"
}

// landingOptions adapts to the session state: a guest gets the plain
// menu; a real account swaps "Join World" for "Play as <name>".
func landingOptions(id auth.Identity) []landingOption {
	if !isGuestIdentity(id) {
		name := game.SanitizeText(id.User.Name)
		return []landingOption{
			{key: "1", label: "Play as " + name, id: ScreenAuth},
			{key: "2", label: "New Character", id: ScreenNewChar},
			{key: "3", label: "Switch account", id: ScreenLogin},
		}
	}
	return []landingOption{
		{key: "1", label: "Join World", id: ScreenAuth},
		{key: "2", label: "New Character", id: ScreenNewChar},
		{key: "3", label: "Log in", id: ScreenLogin},
	}
}

// Landing is the first screen a connected player sees.
type Landing struct {
	id     auth.Identity
	accts  *auth.Accounts
	notice string // one-shot status line (e.g. reveal skipped)
	width  int
	height int
	cursor int
}

func newLanding(id auth.Identity, accts *auth.Accounts) Landing {
	return Landing{id: id, accts: accts}
}

func (l Landing) Init() tea.Cmd { return nil }

func (l Landing) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		l.width = msg.Width
		l.height = msg.Height
	case tea.KeyMsg:
		opts := landingOptions(l.id)
		switch msg.String() {
		case "q", "esc":
			return l, tea.Quit
		case "up", "k":
			if l.cursor > 0 {
				l.cursor--
			}
		case "down", "j":
			if l.cursor < len(opts)-1 {
				l.cursor++
			}
		case "enter":
			return l, gotoScreen(opts[l.cursor].id)
		default:
			// direct-select keys
			for i, opt := range opts {
				if msg.String() == opt.key {
					l.cursor = i
					return l, gotoScreen(opt.id)
				}
			}
		}
	}
	return l, nil
}

func (l Landing) View() string {
	var b strings.Builder
	b.WriteString(logo)
	b.WriteString("\n\n")

	fmt.Fprintf(&b, "connected as %s\n", game.SanitizeText(l.id.User.Name))
	if l.id.Fingerprint == "" {
		b.WriteString("(anonymous — no SSH key presented)\n")
	}
	if l.notice != "" {
		fmt.Fprintf(&b, "\n%s\n", game.SanitizeText(l.notice))
	} else if !isGuestIdentity(l.id) && !l.id.Verified {
		b.WriteString("\naccount is unverified — join and open [v]erify to set or copy a password\n")
	}

	b.WriteString("\n")
	opts := landingOptions(l.id)
	if l.cursor >= len(opts) {
		l.cursor = len(opts) - 1
	}
	for i, opt := range opts {
		marker := "  "
		if i == l.cursor {
			marker = "▸ "
		}
		fmt.Fprintf(&b, "%s[%s] %s\n", marker, opt.key, opt.label)
	}

	b.WriteString("\n↑/↓ move · enter select · q quit")
	return frame(l.width, l.height, b.String())
}
