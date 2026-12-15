package core

import (
	"errors"
	"fmt"
	"unicode/utf8"
)

// cfBidi and zeroWidth are the format characters that hide or reorder text.
func cfBidi(r rune) bool    { return r >= 0x202a && r <= 0x202e || r >= 0x2066 && r <= 0x2069 }
func zeroWidth(r rune) bool { return r >= 0x200b && r <= 0x200d || r == 0x2060 || r == 0xfeff }
func c1(r rune) bool        { return r >= 0x80 && r < 0xa0 }

// cleanText validates UTF-8 and rejects unsafe control, bidi, and (for single
// lines) zero-width or Unicode line/paragraph separator characters.
func cleanText(s string, multiline bool) error {
	if !utf8.ValidString(s) {
		return errors.New("is not valid UTF-8")
	}
	for _, r := range s {
		switch {
		case multiline && (r == '\t' || r == '\n'):
		case r < 0x20 || r == 0x7f || c1(r) || (!multiline && (r == 0x2028 || r == 0x2029)):
			return fmt.Errorf("holds a control character (%U)", r)
		case cfBidi(r):
			return fmt.Errorf("holds a bidi control (%U)", r)
		case !multiline && zeroWidth(r):
			return fmt.Errorf("holds a zero-width character (%U)", r)
		}
	}
	return nil
}

// LineClean refuses what one line of text may not hold: C0 and C1 controls
// (newlines and ANSI escapes included), Unicode line/paragraph separators
// (U+2028, U+2029), bidi controls, zero-width characters, and invalid UTF-8.
func LineClean(s string) error {
	return cleanText(s, false)
}

// BodyClean refuses what a body may not hold: ANSI escapes and every other
// C0 control but tab and newline (a CR too), C1 controls, bidi controls, and
// invalid UTF-8. Joiners and the LRM/RLM marks stay.
func BodyClean(s string) error {
	return cleanText(s, true)
}

// IsUnsafeLineRune reports whether r is a C0/DEL/C1 control, bidi control, or
// zero-width character that must be stripped from a single-line snippet.
// Unlike LineClean, it returns false for Unicode line and paragraph separators
// (U+2028, U+2029), which callers such as Snippet handle via unicode.IsSpace;
// use LineClean for full single-line validation.
func IsUnsafeLineRune(r rune) bool {
	return r < 0x20 || r == 0x7f || c1(r) || cfBidi(r) || zeroWidth(r)
}
