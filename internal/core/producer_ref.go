package core

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode"
)

// ProducerRefMax bounds a `hub notify --ref`: a maximal Owl feed cursor
// (feed:owlery:<128-byte instance>:<seq>) is longer than an id's 128 bytes.
const ProducerRefMax = 256

var (
	// producerIDRe is an inbox or timer entry's id.
	producerIDRe = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z_.:-]{0,127}$`)
	// feedSourceRe names the feed a cursor belongs to (owlery).
	feedSourceRe = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z_.-]*$`)
)

// CheckProducerRef checks the ref an outside producer names its entry by in
// `hub notify`: inbox:<id> or timer:<id> (an id of 1-128 of
// [0-9A-Za-z_.:-], starting with a letter or digit), or
// feed:<source>:<cursor>, where source is [0-9A-Za-z][0-9A-Za-z_.-]* and
// the cursor is one non-empty line of UTF-8 (LineClean) without any format
// character, and may hold ':'. The whole ref is at most ProducerRefMax
// bytes. Every other kind, hub:<seq> (the adapter's own) included, is
// refused.
func CheckProducerRef(ref string) error {
	if len(ref) > ProducerRefMax {
		return fmt.Errorf("is longer than %d bytes", ProducerRefMax)
	}
	kind, rest, _ := strings.Cut(ref, ":")
	switch kind {
	case "inbox", "timer":
		if !producerIDRe.MatchString(rest) {
			return errors.New("is not inbox:<id> or timer:<id>, an id of 1-128 of [0-9A-Za-z_.:-]")
		}
		return nil
	case "feed":
		source, cursor, ok := strings.Cut(rest, ":")
		switch {
		case !ok || !feedSourceRe.MatchString(source):
			return errors.New("is not feed:<source>:<cursor>, a source of [0-9A-Za-z][0-9A-Za-z_.-]*")
		case cursor == "":
			return errors.New("is feed:<source>: with no cursor")
		}
		// One line of text (LineClean: no C0 or C1 control, line or
		// paragraph separator, bidi control, or zero-width character), and
		// no other format character either.
		if err := LineClean(cursor); err != nil {
			return fmt.Errorf("holds a cursor that %v", err)
		}
		if strings.ContainsFunc(cursor, func(r rune) bool { return unicode.Is(unicode.Cf, r) }) {
			return fmt.Errorf("holds a format character in its cursor: %q", cursor)
		}
		return nil
	}
	return errors.New("is not inbox:<id>, timer:<id>, or feed:<source>:<cursor>")
}
