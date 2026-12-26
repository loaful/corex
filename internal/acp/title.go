package acp

import (
	"regexp"
	"strings"
	"unicode"
)

// titleScan bounds how much of a line is read for its marks, in characters: a
// line may be as long as a message, and each mark looks for its end.
const titleScan = 1000

// title is the first line of text that says something, without its Markdown
// marks and shortened: the session's title and its Epic's name. A text of
// marks alone keeps its first line as it is, so a title is never empty.
func title(text string) string {
	name := ""
	for line := range strings.Lines(text) {
		if line = strings.TrimSpace(line); markLine.MatchString(line) {
			continue
		}
		if r := []rune(line); len(r) > titleScan {
			line = string(r[:titleScan])
		}
		if name = oneLine(plain(unmarked(line))); name != "" {
			break
		}
	}
	if name == "" {
		name, _, _ = strings.Cut(strings.TrimSpace(text), "\n")
		name = oneLine(name)
	}
	if r := []rune(name); len(r) > titleMax {
		name = strings.TrimSpace(string(r[:titleMax-1])) + "…"
	}
	return name
}

var (
	// markLine is a line that is Markdown and no text: a code fence, a rule,
	// or a heading's underline.
	markLine = regexp.MustCompile("^(?:`{3,}[^`]*|~{3,}[^~]*|(?:[-*_=]\\s*){3,})$")
	// blockMark opens a heading, a quote, or a list item. All but a quote need
	// the blank after it that Markdown wants, so `#12` and `-v` stay.
	blockMark = regexp.MustCompile(`^(?:#{1,6}(?:\s+|$)|>\s*|[-*+](?:\s+|$)(?:\[[ xX]\]\s+)?|\d{1,3}[.)]\s+)`)
	// headingEnd is what may close a heading.
	headingEnd = regexp.MustCompile(`\s+#+$`)
	// comparison starts with a `>` that quotes nothing: `>= 3`, `>5`.
	comparison = regexp.MustCompile(`^>[=\d]`)
)

// unmarked is line without the marks of the blocks it opens, nested ones
// included.
func unmarked(line string) string {
	for {
		mark := blockMark.FindString(line)
		if mark == "" || comparison.MatchString(line) {
			return line
		}
		if line = line[len(mark):]; mark[0] == '#' {
			return headingEnd.ReplaceAllString(line, "")
		}
	}
}

// plain is a line of Markdown as it reads: code, emphasized, and
// struck-through text without its marks, and a link or an image as its text.
// A mark that opens nothing is text: `a * b`, `*.go`, `snake_case`.
func plain(line string) string {
	var b strings.Builder
	s := []rune(line)
	for i := 0; i < len(s); {
		inner, next, code := span(s, i)
		switch {
		case next == 0:
			// The whole run is text, so its rest opens nothing either.
			n := run(s, i)
			b.WriteString(string(s[i : i+n]))
			i += n
			continue
		case code:
			b.WriteString(string(inner))
		default:
			b.WriteString(plain(string(inner)))
		}
		i = next
	}
	return b.String()
}

// span is what the marks at s[i] enclose and where the text goes on after
// them, 0 when they enclose nothing; code says it is to be read as it is.
func span(s []rune, i int) (inner []rune, next int, code bool) {
	n := run(s, i)
	from := i + n
	switch c := s[i]; {
	case c == '`':
		for j := from; j < len(s); j += run(s, j) {
			if s[j] == '`' && run(s, j) == n {
				return s[from:j], j + n, true
			}
		}
	case c == '[' || c == '!' && n == 1 && from < len(s) && s[from] == '[':
		if c == '!' {
			from++
		} else {
			from = i + 1
		}
		return link(s, from)
	case (c == '*' || c == '_') && n <= 3 || c == '~' && n == 2:
		if from == len(s) || i > 0 && word(s[i-1]) || unicode.IsSpace(s[from]) || s[from] == '.' || s[from] == '/' {
			return nil, 0, false
		}
		for j := from; j < len(s); j += run(s, j) {
			if end := j + n; s[j] == c && run(s, j) == n && !unicode.IsSpace(s[j-1]) && s[j-1] != '/' && !joined(s[end:]) {
				return s[from:j], end, false
			}
		}
	}
	return nil, 0, false
}

// link is the text of the link whose text starts at s[from].
func link(s []rune, from int) (inner []rune, next int, code bool) {
	depth := 0
	for j := from; j < len(s); j++ {
		switch s[j] {
		case '[':
			depth++
		case ']':
			if depth--; depth >= 0 {
				continue
			}
			if j+1 == len(s) || s[j+1] != '(' {
				return nil, 0, false
			}
			open := 0
			for k := j + 1; k < len(s); k++ {
				switch s[k] {
				case '(':
					open++
				case ')':
					if open--; open == 0 {
						return s[from:j], k + 1, false
					}
				}
			}
			return nil, 0, false
		}
	}
	return nil, 0, false
}

// run is how many times s[i] stands there in a row.
func run(s []rune, i int) int {
	n := 1
	for i+n < len(s) && s[i+n] == s[i] {
		n++
	}
	return n
}

// joined reports whether rest goes on with the word before it, at once or
// after a dot, as in `__init__.py`. A word is ASCII here: Chinese has marks
// inside a sentence with no blank around them.
func joined(rest []rune) bool {
	if len(rest) > 1 && rest[0] == '.' {
		rest = rest[1:]
	}
	return len(rest) > 0 && word(rest[0])
}

func word(r rune) bool {
	return r == '_' || r < unicode.MaxASCII && (unicode.IsLetter(r) || unicode.IsDigit(r))
}
