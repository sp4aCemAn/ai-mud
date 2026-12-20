package game

import (
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Display-text sanitization and validation (WP-04).
//
// Everything players, operators, harnesses and authored rows can write
// into a display line funnels through here: terminal escape sequences
// (CSI, OSC incl. OSC 52, DCS/APC/PM/SOS), C0/C1 control runes, DEL and
// invalid UTF-8 never survive into names, announcements, talk lines or
// quest text. Truncation is rune-aware (or rune-boundary-aware for a
// byte cap) so multi-byte UTF-8 is never split into invalid bytes.

const (
	// displayNameMaxRunes caps authored display names (enemies, objects,
	// villages, NPCs). The UI keeps player names tighter (3..16).
	displayNameMaxRunes = 32

	// displayTextMaxRunes caps one free-form display line (announcements
	// use the stricter byte cap below; talk/quest/item text uses this).
	displayTextMaxRunes = 200

	// announceMaxBytes is the shared Announce/GMAnnounce cap, enforced on
	// a UTF-8 rune boundary.
	announceMaxBytes = 200

	// maxTerrainEditTiles bounds one kind=edit delta list.
	maxTerrainEditTiles = 4096
)

var errDisplayNameRequired = errors.New("name required")

// SanitizeText makes arbitrary input safe to place in a terminal-facing
// display line: strips ANSI/VT escape sequences (CSI, OSC including
// OSC 52, DCS/APC/PM/SOS), removes invalid UTF-8 and C0/C1/DEL control
// runes, and collapses whitespace runs to single spaces. The result is
// always valid UTF-8 and contains no control characters or escapes.
func SanitizeText(s string) string {
	if s == "" {
		return ""
	}
	// Remove invalid byte sequences up front; the rest of the scanner
	// works on runes and every rune below maps back to valid UTF-8.
	s = strings.ToValidUTF8(s, "")
	rs := []rune(s)
	out := make([]rune, 0, len(rs))
	pendingSpace := false
	for i := 0; i < len(rs); {
		r := rs[i]
		// Escape/control sequences first so their payload bytes are
		// dropped whole rather than leaking as literal text.
		if r == 0x1b { // ESC
			i = skipEscapeSequence(rs, i)
			continue
		}
		if r == 0x9b { // C1 CSI
			i = skipCSI(rs, i+1)
			continue
		}
		if isC1StringIntroducer(r) {
			i = skipStringSequence(rs, i+1)
			continue
		}
		i++
		if unicode.IsSpace(r) {
			if len(out) > 0 {
				pendingSpace = true
			}
			continue
		}
		if unicode.IsControl(r) { // C0, DEL, other C1
			continue
		}
		if pendingSpace {
			out = append(out, ' ')
			pendingSpace = false
		}
		out = append(out, r)
	}
	return string(out)
}

// isC1StringIntroducer reports whether r opens a C1 control-string
// sequence (DCS/SOS/OSC/PM/APC).
func isC1StringIntroducer(r rune) bool {
	switch r {
	case 0x90, 0x98, 0x9d, 0x9e, 0x9f:
		return true
	}
	return false
}

// skipEscapeSequence returns the index just past the escape sequence
// starting at rs[i] == ESC.
func skipEscapeSequence(rs []rune, i int) int {
	i++ // consume ESC
	if i >= len(rs) {
		return i
	}
	switch rs[i] {
	case '[': // CSI: ESC [ parameters intermediates final
		return skipCSI(rs, i+1)
	case ']', 'P', 'X', '^', '_': // OSC/DCS/SOS/PM/APC string
		return skipStringSequence(rs, i+1)
	default:
		// Two-byte / nF escape (e.g. ESC c, ESC ( B): skip optional
		// intermediate bytes plus one final byte.
		for i < len(rs) && rs[i] >= 0x20 && rs[i] <= 0x2f {
			i++
		}
		if i < len(rs) && rs[i] >= 0x30 && rs[i] <= 0x7e {
			i++
		}
		return i
	}
}

// skipCSI advances through CSI parameter bytes (0x30-0x3F), intermediate
// bytes (0x20-0x2F) and the final byte (0x40-0x7E).
func skipCSI(rs []rune, i int) int {
	for i < len(rs) && rs[i] >= 0x30 && rs[i] <= 0x3f {
		i++
	}
	for i < len(rs) && rs[i] >= 0x20 && rs[i] <= 0x2f {
		i++
	}
	if i < len(rs) && rs[i] >= 0x40 && rs[i] <= 0x7e {
		i++
	}
	return i
}

// skipStringSequence advances through an OSC/DCS/SOS/PM/APC body until
// BEL, ST (ESC \), C1 ST, or end of input.
func skipStringSequence(rs []rune, i int) int {
	for i < len(rs) {
		r := rs[i]
		if r == 0x07 || r == 0x9c { // BEL or C1 ST
			return i + 1
		}
		if r == 0x1b && i+1 < len(rs) && rs[i+1] == '\\' { // ST
			return i + 2
		}
		i++
	}
	return i
}

// TruncateRunes returns s limited to at most max runes. It is rune-safe:
// truncation never splits a multi-byte UTF-8 sequence and the result is
// always valid UTF-8.
func TruncateRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	s = strings.ToValidUTF8(s, "")
	rs := []rune(s)
	if len(rs) <= max {
		return s
	}
	return string(rs[:max])
}

// truncateUTF8Bytes limits s to at most max bytes without splitting a
// rune. The result is valid UTF-8 when s is valid.
func truncateUTF8Bytes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	s = strings.ToValidUTF8(s, "")
	if len(s) <= max {
		return s
	}
	cut := 0
	for _, r := range s {
		size := utf8.RuneLen(r)
		if size < 1 {
			size = 1
		}
		if cut+size > max {
			break
		}
		cut += size
	}
	return s[:cut]
}

// sanitizeAnnounce is the single shared announce transform: strip
// controls/escapes, normalize whitespace, cap at announceMaxBytes on a
// rune boundary. HTTP Announce and GMAnnounce both land here.
func sanitizeAnnounce(text string) string {
	clean := truncateUTF8Bytes(SanitizeText(text), announceMaxBytes)
	return strings.TrimRight(clean, " ")
}

// sanitizeDisplayName validates and normalizes an authored display
// name. Control/escape/invalid-UTF-8 input is rejected (names must not
// rewrite themselves), whitespace is trimmed/collapsed, empty names
// report "name required", and the rune cap is enforced.
func sanitizeDisplayName(name string, maxRunes int) (string, error) {
	if !utf8.ValidString(name) {
		return "", errors.New("name is not valid UTF-8")
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return "", errors.New("name contains control characters")
		}
	}
	clean := strings.Join(strings.Fields(name), " ")
	if clean == "" {
		return "", errDisplayNameRequired
	}
	if maxRunes > 0 && utf8.RuneCountInString(clean) > maxRunes {
		return "", fmt.Errorf("name too long (max %d characters)", maxRunes)
	}
	return clean, nil
}

// ValidDisplayName reports whether name is safe and bounded for use as
// a display name: valid UTF-8, no control/escape characters, non-empty,
// and within the authored-name rune cap.
func ValidDisplayName(name string) bool {
	_, err := sanitizeDisplayName(name, displayNameMaxRunes)
	return err == nil
}

// validateDisplayText rejects invalid UTF-8, control/escape runes and
// over-long authored text. Required text must be non-empty after
// whitespace normalization. Validation is fail-closed at write time;
// render/read paths additionally SanitizeText for older persisted data.
func validateDisplayText(field, value string, maxRunes int, required bool) error {
	if !utf8.ValidString(value) {
		return fmt.Errorf("%s is not valid UTF-8", field)
	}
	for _, r := range value {
		if unicode.IsControl(r) {
			return fmt.Errorf("%s contains control characters", field)
		}
	}
	clean := strings.Join(strings.Fields(value), " ")
	if required && clean == "" {
		return fmt.Errorf("%s required", field)
	}
	if maxRunes > 0 && utf8.RuneCountInString(clean) > maxRunes {
		return fmt.Errorf("%s too long (max %d characters)", field, maxRunes)
	}
	return nil
}

// sanitizeFreeText is the read-path counterpart of validateDisplayText
// for text that may already be persisted or come from narration: strip
// controls/escapes and cap to maxRunes runes.
func sanitizeFreeText(s string, maxRunes int) string {
	return TruncateRunes(SanitizeText(s), maxRunes)
}
