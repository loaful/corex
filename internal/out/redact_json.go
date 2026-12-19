package out

import (
	"encoding/json"
	"regexp"
	"strings"
)

// JSON is redacted by its structure, not by patterns over its text: each
// JSON value in a text (the whole line, or an object or array starting
// anywhere in it) is decoded; a secret key's whole value, of any type and
// at any depth, becomes the placeholder; every string value is redacted as
// a text of its own (JSON inside it included, so JSON embedded in a JSON
// string is redacted the same way); and only the bytes of what changed are
// replaced, so a JSON value without a secret keeps every byte.

const placeholder = "<redacted>"

// maxDepth bounds JSON embedded in JSON strings; past it a string gets the
// text rules only.
const maxDepth = 16

// maxCandidates bounds the '{' and '[' a text is tried at as JSON.
const maxCandidates = 64

var (
	secretKeyRe  = regexp.MustCompile(`(?i)^[\w.-]*(?:` + secretKeys + `)[\w.-]*$`)
	tokenCountRe = regexp.MustCompile(`(?i)tokens(?:$|[_.-])`)
	secretFlagRe = regexp.MustCompile(`(?i)^--?[\w-]*(?:` + argvSecretWords + `)[\w-]*$`)
	// A JSON-looking secret key in text that is not decoded JSON: "token":
	// or, escaped inside a string, \"token\":.
	quotedKeyRe = regexp.MustCompile(`(?i)\\*"([\w.-]*(?:` + secretKeys + `)[\w.-]*)\\*"\s*:`)
	// Text that ends where a secret's value begins: token=, "token":, --token.
	valueNextRe = regexp.MustCompile(`(?i)(?:\\*"?([\w.-]*(?:` + secretKeys + `)[\w.-]*)\\*"?\s*[=:]|(?:^|\s)(--?[\w-]*(?:` + argvSecretWords + `)[\w-]*)(?:=|\s+))\s*$`)
)

// isSecretKey reports whether a JSON key or key=value name names a secret:
// access_token, client_secret, api_key, but not input_tokens (a count).
func isSecretKey(name string) bool {
	return secretKeyRe.MatchString(name) && !tokenCountRe.MatchString(name)
}

// redactText redacts s: its JSON values by structure, the text between
// them by the text rules. Text holding a JSON-looking secret key that did
// not decode is hidden from that key to its end (fail closed).
func redactText(s string, depth int) string {
	var b strings.Builder
	done := 0 // s[:done] is written
	tries := 0
	for p := 0; p < len(s) && tries < maxCandidates; p++ {
		if s[p] != '{' && s[p] != '[' {
			continue
		}
		tries++
		n, red, ok := redactJSONAt(s[p:], depth)
		if !ok {
			continue
		}
		text := s[done:p]
		if failed, cut := failClosed(text); failed {
			b.WriteString(cut)
			return b.String()
		}
		b.WriteString(textRules(text))
		if m := valueNextRe.FindStringSubmatch(text); m != nil && (m[2] != "" || isSecretKey(m[1])) {
			b.WriteString(`"` + placeholder + `"`) // the whole JSON value is the secret
		} else {
			b.WriteString(red)
		}
		done = p + n
		p = done - 1
	}
	rest := s[done:]
	if failed, cut := failClosed(rest); failed {
		b.WriteString(cut)
		return b.String()
	}
	b.WriteString(textRules(rest))
	return b.String()
}

// failClosed hides text from the first JSON-looking secret key in it
// (JSON that did not decode, such as a line cut short) to its end.
func failClosed(text string) (bool, string) {
	for _, m := range quotedKeyRe.FindAllStringSubmatchIndex(text, -1) {
		if isSecretKey(text[m[2]:m[3]]) {
			return true, textRules(text[:m[0]]) + text[m[0]:m[1]] + placeholder
		}
	}
	return false, ""
}

// span is a part of a JSON value's bytes to replace.
type span struct {
	start, end int
	with       string
}

// redactJSONAt decodes the JSON value at the start of s and returns its
// length and its text redacted; ok is false when s does not start with one.
func redactJSONAt(s string, depth int) (n int, red string, ok bool) {
	w := jsonWalker{s: s, dec: json.NewDecoder(strings.NewReader(s)), depth: depth}
	w.dec.UseNumber()
	if _, _, err := w.value(); err != nil {
		return 0, "", false
	}
	n = int(w.dec.InputOffset())
	if len(w.spans) == 0 {
		return n, s[:n], true
	}
	var b strings.Builder
	at := 0
	for _, sp := range w.spans {
		b.WriteString(s[at:sp.start])
		b.WriteString(sp.with)
		at = sp.end
	}
	b.WriteString(s[at:n])
	return n, b.String(), true
}

type jsonWalker struct {
	s     string
	dec   *json.Decoder
	depth int
	spans []span // in order, not overlapping
}

// start is where the next value begins: past whitespace and the ':' or ','
// the decoder has not yet consumed.
func (w *jsonWalker) start() int {
	i := int(w.dec.InputOffset())
	for i < len(w.s) && strings.IndexByte(" \t\r\n:,", w.s[i]) >= 0 {
		i++
	}
	return i
}

// hide replaces the next value, whatever it is, with the placeholder.
func (w *jsonWalker) hide() error {
	start := w.start()
	var raw json.RawMessage
	if err := w.dec.Decode(&raw); err != nil {
		return err
	}
	w.spans = append(w.spans, span{start, int(w.dec.InputOffset()), `"` + placeholder + `"`})
	return nil
}

// value walks the next value, recording what to replace; a string value
// is returned with isString.
func (w *jsonWalker) value() (str string, isString bool, err error) {
	start := w.start()
	tok, err := w.dec.Token()
	if err != nil {
		return "", false, err
	}
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			for w.dec.More() {
				k, err := w.dec.Token()
				if err != nil {
					return "", false, err
				}
				key, _ := k.(string)
				if isSecretKey(key) {
					err = w.hide()
				} else {
					_, _, err = w.value()
				}
				if err != nil {
					return "", false, err
				}
			}
		case '[':
			for w.dec.More() {
				s, isStr, err := w.value()
				if err != nil {
					return "", false, err
				}
				// An argv array: the element after a secret flag is its value.
				if isStr && secretFlagRe.MatchString(s) && w.dec.More() {
					if err := w.hide(); err != nil {
						return "", false, err
					}
				}
			}
		}
		_, err := w.dec.Token() // the closing delimiter
		return "", false, err
	case string:
		red := t
		if w.depth < maxDepth {
			red = redactText(t, w.depth+1)
		} else {
			red = textRules(t)
		}
		if red != t {
			w.spans = append(w.spans, span{start, int(w.dec.InputOffset()), encodeString(red)})
		}
		return t, true, nil
	}
	return "", false, nil
}

func encodeString(s string) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	return strings.TrimSuffix(b.String(), "\n")
}
