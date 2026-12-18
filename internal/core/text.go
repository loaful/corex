package core

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// cfBidi, dirMark, and zeroWidth are the format characters that hide or
// reorder text.
func cfBidi(r rune) bool    { return r >= 0x202a && r <= 0x202e || r >= 0x2066 && r <= 0x2069 }
func dirMark(r rune) bool   { return r == 0x200e || r == 0x200f || r == 0x061c }
func zeroWidth(r rune) bool { return r >= 0x200b && r <= 0x200d || r == 0x2060 || r == 0xfeff }
func c1(r rune) bool        { return r >= 0x80 && r < 0xa0 }

// IsControlRune reports whether r is a C0 control, DEL, or C1 control.
func IsControlRune(r rune) bool { return r < 0x20 || r == 0x7f || c1(r) }

// IsBidiControl reports whether r is a Unicode bidi override, embedding, or
// isolate control (U+202A..U+202E, U+2066..U+2069).
func IsBidiControl(r rune) bool { return cfBidi(r) }

// IsDirectionalMark reports whether r is an implicit directional mark
// (LRM U+200E, RLM U+200F, ALM U+061C).
func IsDirectionalMark(r rune) bool { return dirMark(r) }

// IsZeroWidth reports whether r is a zero-width space/joiner/BOM character
// (U+200B..U+200D, U+2060, U+FEFF).
func IsZeroWidth(r rune) bool { return zeroWidth(r) }

// LineClean refuses what one line of text may not hold: C0 and C1 controls
// (newlines and ANSI escapes included), bidi controls, zero-width characters,
// and invalid UTF-8.
func LineClean(s string) error {
	if !utf8.ValidString(s) {
		return errors.New("is not valid UTF-8")
	}
	for _, r := range s {
		switch {
		case IsControlRune(r) || r == 0x2028 || r == 0x2029:
			return fmt.Errorf("holds a control character (%U)", r)
		case cfBidi(r):
			return fmt.Errorf("holds a bidi control (%U)", r)
		case zeroWidth(r):
			return fmt.Errorf("holds a zero-width character (%U)", r)
		}
	}
	return nil
}

// BodyClean refuses what a body may not hold: ANSI escapes and every other
// C0 control but tab and newline (a CR too), C1 controls, bidi controls, and
// invalid UTF-8. Joiners, zero-width characters, and the LRM/RLM marks stay:
// a body is text in any script, where they carry meaning.
func BodyClean(s string) error {
	if !utf8.ValidString(s) {
		return errors.New("is not valid UTF-8")
	}
	for _, r := range s {
		switch {
		case r == '\t' || r == '\n':
		case IsControlRune(r):
			return fmt.Errorf("holds a control character (%U)", r)
		case cfBidi(r):
			return fmt.Errorf("holds a bidi control (%U)", r)
		}
	}
	return nil
}

// HidesText reports whether r is a C0 or C1 control, DEL, a bidi control,
// or a zero-width character. LineClean refuses these and U+2028/U+2029 too,
// which a snippet folds as spaces instead.
func HidesText(r rune) bool {
	return IsControlRune(r) || cfBidi(r) || zeroWidth(r)
}

// IsPreviewStripRune reports whether r should be dropped from sanitized
// single-line subjects, snippets, and previews: every rune HidesText flags
// plus directional marks (LRM, RLM, ALM).
func IsPreviewStripRune(r rune) bool {
	return HidesText(r) || dirMark(r)
}

var ansiRe = regexp.MustCompile(`\x1b(\[[0-9;?]*[ -/]*[@-~]|\][^\x07\x1b]*(\x07|\x1b\\)|[@-Z\\-_])`)

// StripANSI removes ANSI CSI, OSC, and 2-byte ESC terminal control sequences
// from s.
func StripANSI(s string) string {
	return ansiRe.ReplaceAllString(s, "")
}

// PreviewLine collapses s to a single clean line of at most maxRunes runes
// (including a trailing "…" when truncated), stripping invalid UTF-8, ANSI
// escapes, control characters, bidi controls, directional marks, and
// zero-width characters, and folding whitespace runs to one space.
func PreviewLine(s string, maxRunes int) (string, bool) {
	return collapseSingleLine(s, maxRunes, true)
}

// SnippetLine collapses s to a single clean line of at most maxRunes runes
// without adding an ellipsis, applying the same sanitization and whitespace
// folding as PreviewLine.
func SnippetLine(s string, maxRunes int) string {
	out, _ := collapseSingleLine(s, maxRunes, false)
	return out
}

func collapseSingleLine(s string, maxRunes int, ellipsis bool) (string, bool) {
	if maxRunes <= 0 {
		return "", false
	}
	s = strings.ToValidUTF8(s, "")
	s = StripANSI(s)
	clean := make([]rune, 0, min(len(s), maxRunes+1))
	space := false
	for _, r := range s {
		if IsPreviewStripRune(r) || unicode.IsSpace(r) {
			if unicode.IsSpace(r) && len(clean) > 0 {
				space = true
			}
			continue
		}
		if space {
			clean = append(clean, ' ')
			space = false
			if len(clean) > maxRunes {
				break
			}
		}
		clean = append(clean, r)
		if len(clean) > maxRunes {
			break
		}
	}
	if len(clean) <= maxRunes {
		return string(clean), false
	}
	if !ellipsis {
		return string(clean[:maxRunes]), true
	}
	if maxRunes == 1 {
		return "…", true
	}
	return string(clean[:maxRunes-1]) + "…", true
}
