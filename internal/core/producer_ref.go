package core

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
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
// the cursor is non-empty UTF-8 without control or format characters and
// may hold ':'. The whole ref is at most ProducerRefMax bytes. Every other
// kind, hub:<seq> (the adapter's own) included, is refused.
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
		case !utf8.ValidString(cursor):
			return errors.New("holds a cursor that is not UTF-8")
		case strings.ContainsFunc(cursor, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }):
			return fmt.Errorf("holds a control or format character in its cursor: %q", cursor)
		}
		return nil
	}
	return errors.New("is not inbox:<id>, timer:<id>, or feed:<source>:<cursor>")
}
