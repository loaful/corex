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

// LineClean refuses what one line of text may not hold: C0 and C1 controls
// (newlines and ANSI escapes included), bidi controls, zero-width characters,
// and invalid UTF-8.
func LineClean(s string) error {
	if !utf8.ValidString(s) {
		return errors.New("is not valid UTF-8")
	}
	for _, r := range s {
		switch {
		case r < 0x20 || r == 0x7f || c1(r) || r == 0x2028 || r == 0x2029:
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
		case r < 0x20 || r == 0x7f || c1(r):
			return fmt.Errorf("holds a control character (%U)", r)
		case cfBidi(r):
			return fmt.Errorf("holds a bidi control (%U)", r)
		}
	}
	return nil
}

// HidesText reports whether r is a C0 or C1 control, DEL, a bidi control,
// or a zero-width character: what a one-line snippet drops. LineClean refuses
// these and U+2028/U+2029 too, which a snippet folds as spaces instead.
func HidesText(r rune) bool {
	return r < 0x20 || r == 0x7f || c1(r) || cfBidi(r) || zeroWidth(r)
}
