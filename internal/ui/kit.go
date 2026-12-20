// Package ui — kit.go holds the reusable rendering primitives.
//
// Overlay compositing is ANSI-aware (x/ansi cell cutting), so styled
// backgrounds can be spliced through without breaking escape sequences.
// Components here are meant to be stacked and reused (inventory, trade
// windows, NPC dialogs, …).
package ui

import (
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

// minPanelWidth keeps an explicit Panel width usable: narrow enough for
// small terminals, wide enough that wrapped content is still legible.
const minPanelWidth = 8

// Panel is a bordered box with an optional title — the base for the map
// view, the stats column, floating windows, and future dialogs.
type Panel struct {
	Title   string
	Content string
	Width   int // inner content width; 0 = auto
}

func (p Panel) Render() string {
	if p.Width <= 0 {
		var b strings.Builder
		if p.Title != "" {
			b.WriteString(p.Title)
			b.WriteString("\n")
		}
		b.WriteString(p.Content)
		return boxStyle.Render(b.String())
	}

	width := p.Width
	if width < minPanelWidth {
		width = minPanelWidth
	}
	var lines []string
	if p.Title != "" {
		lines = append(lines, wrapCellLines(p.Title, width)...)
	}
	lines = append(lines, wrapCellLines(p.Content, width)...)
	for i := range lines {
		lines[i] = padCellLine(lines[i], width)
	}
	return boxStyle.Render(strings.Join(lines, "\n"))
}

// sanitizeCellText strips dangerous terminal controls while preserving
// plain text, newlines, tabs (expanded to spaces), and SGR color/style
// CSI sequences so styled content stays ANSI-aware and aligned. OSC/DCS
// and other escape sequences (including clipboard/OSC52) are dropped
// whole rather than leaking payload bytes as visible text.
func sanitizeCellText(s string) string {
	if s == "" {
		return ""
	}
	s = strings.ToValidUTF8(s, "")
	rs := []rune(s)
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(rs); {
		r := rs[i]
		switch {
		case r == '\n':
			b.WriteRune(r)
			i++
		case r == '\t':
			b.WriteString("    ")
			i++
		case r == '\r':
			i++
		case r == 0x1b: // ESC
			// CSI SGR (…m) is the only sequence UI content needs.
			if i+1 < len(rs) && rs[i+1] == '[' {
				k := i + 2
				for k < len(rs) && rs[k] >= 0x30 && rs[k] <= 0x3f {
					k++
				}
				for k < len(rs) && rs[k] >= 0x20 && rs[k] <= 0x2f {
					k++
				}
				if k < len(rs) && rs[k] >= 0x40 && rs[k] <= 0x7e {
					if rs[k] == 'm' {
						b.WriteString(string(rs[i : k+1]))
					}
					i = k + 1
					continue
				}
			}
			// OSC/DCS/SOS/PM/APC strings: skip through BEL or ST.
			if i+1 < len(rs) && (rs[i+1] == ']' || rs[i+1] == 'P' ||
				rs[i+1] == 'X' || rs[i+1] == '^' || rs[i+1] == '_') {
				k := i + 2
				for k < len(rs) {
					if rs[k] == 0x07 {
						k++
						break
					}
					if rs[k] == 0x1b && k+1 < len(rs) && rs[k+1] == '\\' {
						k += 2
						break
					}
					k++
				}
				i = k
				continue
			}
			// Other ESC sequences: skip intermediates + final byte.
			k := i + 1
			for k < len(rs) && rs[k] >= 0x20 && rs[k] <= 0x2f {
				k++
			}
			if k < len(rs) && rs[k] >= 0x30 && rs[k] <= 0x7e {
				k++
			}
			i = k
		case r == 0x9b: // C1 CSI: drop the whole sequence
			k := i + 1
			for k < len(rs) && rs[k] >= 0x30 && rs[k] <= 0x3f {
				k++
			}
			for k < len(rs) && rs[k] >= 0x20 && rs[k] <= 0x2f {
				k++
			}
			if k < len(rs) && rs[k] >= 0x40 && rs[k] <= 0x7e {
				k++
			}
			i = k
		case r == 0x90 || r == 0x98 || r == 0x9d || r == 0x9e || r == 0x9f:
			k := i + 1
			for k < len(rs) {
				if rs[k] == 0x07 || rs[k] == 0x9c {
					k++
					break
				}
				if rs[k] == 0x1b && k+1 < len(rs) && rs[k+1] == '\\' {
					k += 2
					break
				}
				k++
			}
			i = k
		case r == 0x7f || r < 0x20 || (r >= 0x80 && r <= 0x9f):
			i++ // drop other C0/C1/DEL controls
		default:
			b.WriteRune(r)
			i++
		}
	}
	return b.String()
}

// wrapCellLines sanitizes s, splits on explicit newlines, wraps each line
// to width ANSI/wide-glyph-aware, and guarantees no line exceeds width.
func wrapCellLines(s string, width int) []string {
	if width < 1 {
		width = 1
	}
	s = sanitizeCellText(s)
	var out []string
	for _, line := range strings.Split(s, "\n") {
		wrapped := ansi.Wrap(line, width, "")
		for _, wl := range strings.Split(wrapped, "\n") {
			if ansi.StringWidth(wl) > width {
				wl = ansi.Truncate(wl, width, "")
			}
			out = append(out, wl)
		}
	}
	if len(out) == 0 {
		out = []string{""}
	}
	return out
}

func padCellLine(line string, width int) string {
	w := ansi.StringWidth(line)
	if w >= width {
		return line
	}
	return line + strings.Repeat(" ", width-w)
}

// Bar renders a labeled progress bar, e.g. `HP  [████░░░░░] 4/10`.
// Reused for HP, mana, and later XP / trade progress / etc.
func Bar(label string, cur, max, width int) string {
	if width < 1 {
		width = 1
	}
	if cur < 0 {
		cur = 0
	}
	if max < 1 {
		max = 1
	}
	if cur > max {
		cur = max
	}
	filled := cur * width / max
	return label + " [" + strings.Repeat("█", filled) + strings.Repeat("░", width-filled) + "]"
}

// Overlay centers fg over bg, ANSI-aware (x/ansi cell cutting keeps
// escape sequences intact when a line is spliced through). Foreground
// lines are sanitized, wrapped/truncated to the background width, and
// clipped so they never widen the background or wrap in the terminal.
// When fg is taller than bg the background grows vertically (existing
// behavior) rather than truncating foreground content.
func Overlay(bg, fg string) string {
	rawBg := strings.Split(bg, "\n")
	bgLines := make([]string, len(rawBg))
	for i, l := range rawBg {
		bgLines[i] = sanitizeCellText(l)
	}

	bgW := maxLineWidth(bgLines)
	if bgW <= 0 {
		return strings.Join(bgLines, "\n")
	}

	fgLines := wrapCellLines(fg, bgW)
	fgW := maxLineWidth(fgLines)

	x0 := (bgW - fgW) / 2
	if x0 < 0 {
		x0 = 0
	}
	y0 := (len(bgLines) - len(fgLines)) / 2
	if y0 < 0 {
		y0 = 0
	}

	// grow the background vertically if the overlay is taller
	for len(bgLines) < y0+len(fgLines) {
		bgLines = append(bgLines, "")
	}

	for i, fl := range fgLines {
		y := y0 + i
		bgLine := bgLines[y]
		flW := ansi.StringWidth(fl)
		if flW > bgW {
			fl = ansi.Truncate(fl, bgW, "")
			flW = ansi.StringWidth(fl)
		}
		lineX := x0
		if lineX+flW > bgW {
			lineX = bgW - flW // defensive; wrapped lines should already fit
			if lineX < 0 {
				lineX = 0
			}
		}

		left := ansi.Cut(bgLine, 0, lineX)
		if pad := lineX - ansi.StringWidth(left); pad > 0 {
			left += strings.Repeat(" ", pad)
		}
		right := ansi.TruncateLeft(bgLine, lineX+flW, "")
		line := left + fl + right
		if ansi.StringWidth(line) > bgW {
			// Wide glyph boundaries can keep one extra cell on either
			// side of a splice; clamp and re-pad so the row never wraps.
			line = padCellLine(ansi.Truncate(line, bgW, ""), bgW)
		}
		bgLines[y] = line
	}
	return strings.Join(bgLines, "\n")
}

func maxLineWidth(lines []string) int {
	w := 0
	for _, l := range lines {
		if n := ansi.StringWidth(l); n > w {
			w = n
		}
	}
	return w
}

// hint renders a footer hint line, e.g. for key legends. One place so
// every screen formats hints identically.
func hint(s string) string {
	return lipgloss.NewStyle().Faint(true).Render(s)
}
