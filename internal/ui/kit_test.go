package ui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
)

func TestPanelRendersTitleAndContent(t *testing.T) {
	p := Panel{Title: "stats", Content: "HP 10/10", Width: 10}
	out := p.Render()
	if !strings.Contains(out, "stats") || !strings.Contains(out, "HP 10/10") {
		t.Fatalf("panel missing title/content: %q", out)
	}
	if !strings.Contains(out, "╭") || !strings.Contains(out, "╰") {
		t.Fatal("panel should have rounded borders")
	}
	// Panel.Width is honored: inner content width 10 + borders (2) +
	// horizontal padding (6) on every row, with short content padded.
	assertEveryLineWidth(t, out, 10+2+6)
	if !strings.Contains(out, "stats     ") {
		t.Fatalf("title row not padded to inner width: %q", out)
	}
	if !strings.Contains(out, "HP 10/10  ") {
		t.Fatalf("content row not padded to inner width: %q", out)
	}
}

func TestBarProportions(t *testing.T) {
	b := Bar("HP", 10, 10, 10)
	if !strings.Contains(b, "██████████") || strings.Contains(b, "░") {
		t.Fatalf("full bar wrong: %q", b)
	}
	b = Bar("HP", 4, 10, 10)
	if !strings.Contains(b, "████") || !strings.Contains(b, "░░░░░░") {
		t.Fatalf("half bar wrong: %q", b)
	}
	b = Bar("HP", 0, 10, 10)
	if strings.Contains(b, "█") {
		t.Fatalf("empty bar wrong: %q", b)
	}
	// clamping
	b = Bar("HP", 99, 10, 10)
	if !strings.Contains(b, "██████████") {
		t.Fatalf("overfill should clamp: %q", b)
	}
}

func TestOverlayCentersForeground(t *testing.T) {
	bg := strings.Join([]string{
		"..........",
		"..........",
		"..........",
		"..........",
		"..........",
	}, "\n")
	fg := strings.Join([]string{
		"+----+",
		"| inv |",
		"+----+",
	}, "\n")

	out := Overlay(bg, fg)
	lines := strings.Split(out, "\n")

	wantH := bgLinesOf(bg)
	if len(lines) != wantH {
		t.Fatalf("overlay must not change bg height: got %d want %d", len(lines), wantH)
	}
	if !strings.Contains(out, "inv") {
		t.Fatal("overlay content missing")
	}
	// centered: the + of row 0 of fg should start around column 2-3
	y := 1 // (5-3)/2
	idx := strings.Index(lines[y], "+----+")
	if idx < 1 || idx > 3 {
		t.Fatalf("overlay not horizontally centered: col=%d", idx)
	}
	// background preserved around the overlay
	if !strings.Contains(lines[4], "....") {
		t.Fatal("background rows should survive")
	}
}

func TestOverlayTallerThanBackground(t *testing.T) {
	bg := "abc"
	fg := "x\ny\nz\nw\nv\nu\n"
	out := Overlay(bg, fg)
	if !strings.Contains(out, "u") {
		t.Fatal("overlay taller than bg must still render fully")
	}
}

func TestOverlayPreservesAnsiInBackground(t *testing.T) {
	// background with a colored span that the overlay splices THROUGH
	bg := "\x1b[31maaaaaaaaaa\x1b[0m\nbbbbbbbbbb\ncccccccccc"
	fg := "XY\nZZ"
	out := Overlay(bg, fg)

	if !strings.Contains(out, "XY") || !strings.Contains(out, "ZZ") {
		t.Fatalf("overlay content missing: %q", out)
	}
	if !strings.Contains(out, "\x1b[31m") || !strings.Contains(out, "\x1b[0m") {
		t.Fatalf("background color sequences were dropped: %q", out)
	}
	// Behavior: the visible (ANSI-stripped) rows keep the centered
	// foreground and original background cells; widths/heights unchanged.
	if got, want := ansi.Strip(out), "aaaaXYaaaa\nbbbbZZbbbb\ncccccccccc"; got != want {
		t.Fatalf("visible overlay content:\n got: %q\nwant: %q", got, want)
	}
	for i, line := range strings.Split(out, "\n") {
		if w := ansi.StringWidth(line); w != 10 {
			t.Fatalf("visible width of line %d = %d, want 10", i, w)
		}
	}
	if got := len(strings.Split(out, "\n")); got != 3 {
		t.Fatalf("bg height changed: %d lines, want 3", got)
	}
}

func bgLinesOf(s string) int { return len(strings.Split(s, "\n")) }

// --- WP-08 layout width / overlay clamping -----------------------------------

func assertEveryLineWidth(t *testing.T, out string, want int) {
	t.Helper()
	for i, line := range strings.Split(out, "\n") {
		if got := ansi.StringWidth(line); got != want {
			t.Fatalf("line %d width=%d want %d: %q", i, got, want, line)
		}
	}
}

func assertNoLineWiderThan(t *testing.T, out string, limit int) {
	t.Helper()
	for i, line := range strings.Split(out, "\n") {
		if got := ansi.StringWidth(line); got > limit {
			t.Fatalf("line %d width=%d exceeds limit %d: %q", i, got, limit, line)
		}
	}
}

func TestPanelWidthWrapsAndPadsContent(t *testing.T) {
	p := Panel{Title: "stats", Content: "abcdefghijklmnopqrstuvwxyz", Width: 10}
	out := p.Render()
	// inner width 10 + left/right border (2) + horizontal padding (6)
	wantW := 10 + 2 + 6
	assertEveryLineWidth(t, out, wantW)
	for _, frag := range []string{"stats", "abcdefghij", "klmnopqrst", "uvwxyz"} {
		if !strings.Contains(out, frag) {
			t.Fatalf("panel output missing %q: %q", frag, out)
		}
	}
	if !strings.Contains(out, "stats     ") {
		t.Fatalf("title line should be padded to inner width: %q", out)
	}
	if !strings.Contains(out, "╭") || !strings.Contains(out, "╰") {
		t.Fatalf("panel borders missing: %q", out)
	}
}

func TestPanelWidthHandlesMultilineAndEmptyContent(t *testing.T) {
	p := Panel{Title: "T", Content: "one\n\ntwo\nthree four", Width: 12}
	out := p.Render()
	assertEveryLineWidth(t, out, 12+2+6)
	lines := strings.Split(out, "\n")
	// border top/bottom + vertical padding top/bottom + title + 4 content lines
	if len(lines) != 1+1+1+4+1+1 {
		t.Fatalf("multiline panel line count wrong: got %d: %q", len(lines), out)
	}
	for _, frag := range []string{"one", "two", "three four"} {
		if !strings.Contains(out, frag) {
			t.Fatalf("multiline panel missing %q: %q", frag, out)
		}
	}

	empty := Panel{Content: "", Width: 9}.Render()
	assertEveryLineWidth(t, empty, 9+2+6)
	if !strings.Contains(empty, "╭") || !strings.Contains(empty, "╰") {
		t.Fatalf("empty panel lost borders: %q", empty)
	}
}

func TestPanelWidthClampsToMinimum(t *testing.T) {
	p := Panel{Content: "abcdefghij", Width: 1}
	out := p.Render()
	assertEveryLineWidth(t, out, minPanelWidth+2+6)
	if !strings.Contains(out, "abcdefgh") {
		t.Fatalf("clamped panel should wrap at minPanelWidth=%d: %q", minPanelWidth, out)
	}
	if strings.Count(out, "\n") < 4 {
		t.Fatalf("content should wrap instead of collapsing to 1 cell: %q", out)
	}
}

func TestPanelWidthPreservesANSIAndWideGlyphs(t *testing.T) {
	colored := "\x1b[31m" + strings.Repeat("町", 5) + "\x1b[0m" // width 10
	out := Panel{Content: colored, Width: 8}.Render()
	assertEveryLineWidth(t, out, 8+2+6)
	if !strings.Contains(out, "\x1b[31m") || !strings.Contains(out, "\x1b[0m") {
		t.Fatalf("ANSI color sequences should be preserved: %q", out)
	}
	if stripped := ansi.Strip(out); !strings.Contains(stripped, "町町町町") || !strings.Contains(stripped, "町") {
		t.Fatalf("wide glyph content missing: %q", out)
	}
	// No raw wide-glyph layout overflow: every visible row fits the
	// clamped panel width.
	assertNoLineWiderThan(t, out, 8+2+6)
}

func TestSanitizeCellTextStripsControlsKeepsSGR(t *testing.T) {
	in := "\x1b[31mred\x1b[0m\x07\x1b]52;c;Zg==\x07\x1b[2Jok\r\nnext\tx"
	got := sanitizeCellText(in)
	want := "\x1b[31mred\x1b[0mok\nnext    x"
	if got != want {
		t.Fatalf("sanitizeCellText mismatch:\n got: %q\nwant: %q", got, want)
	}
}

func TestOverlayWrapsForegroundWiderThanBackground(t *testing.T) {
	bg := strings.Join([]string{
		"..........",
		"..........",
		"..........",
		"..........",
		"..........",
	}, "\n")
	fg := "abcdefghijklmnopqrstuvwxyz" // width 26 > bg width 10
	out := Overlay(bg, fg)
	lines := strings.Split(out, "\n")
	if len(lines) != 5 {
		t.Fatalf("wrapped fg should fit existing bg height: got %d lines: %q", len(lines), out)
	}
	assertEveryLineWidth(t, out, 10)
	for _, frag := range []string{"abcdefghij", "klmnopqrst", "uvwxyz"} {
		if !strings.Contains(out, frag) {
			t.Fatalf("overlay missing wrapped fragment %q: %q", frag, out)
		}
	}
	if lines[1] != "abcdefghij" {
		t.Fatalf("fg wider than bg should clamp x0 to 0: line=%q", lines[1])
	}
}

func TestOverlayWrapsWideANSIWithoutOverflow(t *testing.T) {
	bg := strings.Join([]string{
		"............",
		"............",
		"............",
		"............",
		"............",
	}, "\n")
	fg := "\x1b[31m" + strings.Repeat("町", 7) + "\x1b[0m" // width 14 > bg width 12
	out := Overlay(bg, fg)
	lines := strings.Split(out, "\n")
	if len(lines) != 5 {
		t.Fatalf("wrapped wide fg changed bg height: got %d: %q", len(lines), out)
	}
	assertNoLineWiderThan(t, out, 12)
	if !strings.Contains(out, "町") {
		t.Fatalf("wide glyph foreground missing: %q", out)
	}
	stripped := ansi.Strip(out)
	if got := strings.Count(stripped, "町"); got != 7 {
		t.Fatalf("wrapped foreground lost glyphs: %d visible 町, want 7: %q", got, stripped)
	}
	if !strings.Contains(out, "\x1b[31m") || !strings.Contains(out, "\x1b[0m") {
		t.Fatalf("ANSI sequences must stay preserved: %q", out)
	}
}

func TestOverlayHandlesUnequalBackgroundRowWidths(t *testing.T) {
	bg := strings.Join([]string{
		"..........",
		"....",
		"..........",
	}, "\n")
	out := Overlay(bg, "HELLO")
	lines := strings.Split(out, "\n")
	if len(lines) != 3 {
		t.Fatalf("overlay changed bg height: got %d lines: %q", len(lines), out)
	}
	assertNoLineWiderThan(t, out, 10)
	if stripped := ansi.Strip(out); !strings.Contains(stripped, "HELLO") {
		t.Fatalf("overlay content lost on ragged background: %q", out)
	}
}

func TestOverlayWideBackgroundStaysAligned(t *testing.T) {
	row := strings.Repeat("町", 6) // width 12
	bg := strings.Join([]string{row, row, row}, "\n")
	out := Overlay(bg, "ab")
	lines := strings.Split(out, "\n")
	if len(lines) != 3 {
		t.Fatalf("overlay changed bg height: got %d", len(lines))
	}
	for i, line := range lines {
		if got := ansi.StringWidth(line); got != 12 {
			t.Fatalf("wide bg line %d width=%d want 12: %q", i, got, line)
		}
	}
	if !strings.Contains(lines[1], "ab") {
		t.Fatalf("fg missing from wide bg line: %q", lines[1])
	}
}

func TestOverlayStripsControlCharactersInForeground(t *testing.T) {
	bg := "..........\n..........\n.........."
	fg := "A\x07B\x1b]52;c;Zg==\x07C\rD\x1b[2J"
	out := Overlay(bg, fg)
	assertEveryLineWidth(t, out, 10)
	if !strings.Contains(out, "ABCD") {
		t.Fatalf("sanitized fg text missing: %q", out)
	}
	for _, bad := range []string{"\x07", "\r", "52;c", "\x1b[2J"} {
		if strings.Contains(out, bad) {
			t.Fatalf("overlay leaked control sequence %q: %q", bad, out)
		}
	}
}

func TestOverlayTallWiderForegroundStaysWithinWidth(t *testing.T) {
	bg := "..........\n.........."
	fg := strings.Join([]string{
		"123456789012345",
		"123456789012345",
		"123456789012345",
		"123456789012345",
		"123456789012345",
	}, "\n")
	out := Overlay(bg, fg)
	lines := strings.Split(out, "\n")
	if len(lines) != 10 {
		t.Fatalf("tall fg wrapping height wrong: got %d lines", len(lines))
	}
	assertNoLineWiderThan(t, out, 10)
}
