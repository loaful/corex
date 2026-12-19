package out

import (
	"regexp"
	"strings"
)

// secretKeys are the names whose values Redact hides: in key=value and
// key: value pairs, and as JSON keys.
const secretKeys = `token|secret|password|passwd|api[_-]?key|authorization|private[_-]?key|credential|COREX_SUMMON|COREX_RESERVATION|COREX_CONSULT`

// The words that name a secret in a command-line flag.
const argvSecretWords = `token|secret|password|passwd|api[_-]?key|auth|credential`

// A value as it appears after a key: a double-quoted string to its closing
// quote, backslash escapes honoured; a single-quoted one; a double-quoted
// one whose quotes are escaped, as in text that is a JSON string not
// decoded (\"a\\\"b\"); or a word.
const secretValue = `("(?:[^"\\]|\\.)*"|'[^']*'|\\"(?:\\\\\\"|\\[^"]|[^\\])*?\\"|\S+)`

var (
	// A private key block, to its end or, cut short, to the end of the text.
	privateKeyRe = regexp.MustCompile(`(?s)-----BEGIN ([A-Z0-9 ]*)PRIVATE KEY-----.*?(?:-----END [A-Z0-9 ]*PRIVATE KEY-----|\z)`)
	keyBeginRe   = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`)
	keyEndRe     = regexp.MustCompile(`-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	bearerRe     = regexp.MustCompile(`(?i)\b(Bearer)\s+[A-Za-z0-9._~+/=-]+`)
	// A URL's userinfo: https://user:pass@host, https://token@host.
	userinfoRe = regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]*://)[^/\s@"'<>]+@`)
	// A command-line flag named like a secret, its value after = or a space:
	// --token X, --password=X, --api-key X, --secret X, --auth X.
	argvSecretRe = regexp.MustCompile(`(?i)((?:^|\s|["'\[,])--?[\w-]*(?:` + argvSecretWords + `)[\w-]*)(=|\s+)` + secretValue)
	// The same flag as an element of a JSON argv array: "--token","X".
	argvJSONSecretRe = regexp.MustCompile(`(?i)("--?[\w-]*(?:` + argvSecretWords + `)[\w-]*"\s*,\s*)"(?:[^"\\]|\\.)*"`)
	// Provider token shapes, whatever key they sit under.
	providerTokenRe = regexp.MustCompile(`\b(gh[opsur]_|github_pat_|glpat-|sk-ant-)[A-Za-z0-9_-]{16,}|\b(sk-)[A-Za-z0-9_-]{20,}|\b(xox[abprs]-)[A-Za-z0-9-]{10,}|\b(AKIA)[0-9A-Z]{16}\b`)
	// An environment variable whose name says it holds a secret: FOO_TOKEN=…,
	// AWS_SECRET_ACCESS_KEY=…, OPENAI_API_KEY=….
	envSecretRe = regexp.MustCompile(`(?i)\b([A-Z0-9_]*(?:TOKEN|SECRET|PASSWORD|PASSWD|API_?KEY)[A-Z0-9_]*=)` + secretValue)
	// An upper-case environment variable naming a key, a credential, or
	// auth anywhere: AWS_ACCESS_KEY_ID=…, MY_CREDENTIALS=…, GH_AUTH=….
	envNameSecretRe = regexp.MustCompile(`\b([A-Z0-9_]*(?:KEY|CREDENTIAL|AUTH)[A-Z0-9_]*=)` + secretValue)
	// An Authorization header, whatever its scheme (Basic, Digest, Token):
	// the rest of its line, or of the quoted string it sits in.
	authHeaderRe = regexp.MustCompile(`(?i)\b((?:proxy-)?authorization\s*[=:]\s*)(?:"[^"]*"|[^\r\n"]+)`)
	// token=…, password: ….
	secretRe = regexp.MustCompile(`(?i)((?:` + secretKeys + `)\s*[=:]\s*)` + secretValue)
)

// Redact hides values that look like secrets in s (JSON by its structure,
// redact_json.go): key=value and key: value pairs and JSON keys named like
// a secret (token, secret, password,
// api_key, authorization, credential, corex's own COREX_SUMMON,
// COREX_RESERVATION, and COREX_CONSULT), whatever the JSON value's type;
// command-line flags named like one (--token X); a URL's userinfo; Bearer
// tokens and Authorization headers; environment variables named like one
// (FOO_TOKEN=…, AWS_ACCESS_KEY_ID=…); provider token shapes (ghp_…, sk-…,
// xoxb-…, AKIA…); and private key blocks. Crash dumps and logs go through it.
func Redact(s string) string { return redactText(s, 0) }

// textRules are the patterns Redact applies to text that is not JSON (and
// to every JSON string value).
func textRules(s string) string {
	s = privateKeyRe.ReplaceAllString(s, "-----BEGIN ${1}PRIVATE KEY-----<redacted>")
	s = bearerRe.ReplaceAllString(s, "${1} <redacted>")
	s = userinfoRe.ReplaceAllString(s, "${1}<redacted>@")
	s = argvJSONSecretRe.ReplaceAllString(s, `${1}"<redacted>"`)
	s = argvSecretRe.ReplaceAllString(s, "${1}${2}<redacted>")
	s = providerTokenRe.ReplaceAllString(s, "${1}${2}${3}${4}<redacted>")
	s = envSecretRe.ReplaceAllString(s, "${1}<redacted>")
	s = envNameSecretRe.ReplaceAllString(s, "${1}<redacted>")
	s = secretRe.ReplaceAllString(s, "${1}<redacted>")
	return authHeaderRe.ReplaceAllString(s, "${1}<redacted>")
}

// LineRedactor redacts a text one line at a time, as Redact would redact
// the whole text: a private key block that opens on one line hides every
// line up to the one that closes it. A key block whose BEGIN is not in the
// text (rotated away) fails closed: lines that look like a key's body are
// held until what follows decides them, and when an END comes with no
// BEGIN open, they and the END are hidden. Lines are handed to emit in
// order, with the tag each came with, possibly after later lines were
// given. The zero value is ready.
type LineRedactor[T any] struct {
	inKey bool
	held  []heldLine[T]
}

type heldLine[T any] struct {
	line string
	tag  T
}

// maxHeld bounds the body-looking lines held at once; past it the oldest
// is decided as ordinary text (no private key body is this long).
const maxHeld = 512

var keyBodyRe = regexp.MustCompile(`^[A-Za-z0-9+/=]+$`)

// Line takes line (without its newline) and hands what it can decide to
// emit.
func (r *LineRedactor[T]) Line(line string, tag T, emit func(T, string)) {
	if r.inKey {
		emit(tag, r.inside(line))
		return
	}
	if body := strings.TrimSuffix(line, "\r"); keyBodyRe.MatchString(body) && (len(body) >= 16 || len(r.held) > 0) {
		r.held = append(r.held, heldLine[T]{line, tag})
		if len(r.held) > maxHeld {
			emit(r.held[0].tag, Redact(r.held[0].line))
			r.held = r.held[1:]
		}
		return
	}
	if end := keyEndRe.FindStringIndex(line); end != nil {
		if begin := keyBeginRe.FindStringIndex(line); begin == nil || begin[0] > end[0] {
			// An END with no BEGIN open: what was held was its body.
			for _, h := range r.held {
				emit(h.tag, placeholder)
			}
			r.held = nil
			r.inKey = true
			emit(tag, r.inside(line))
			return
		}
	}
	r.Reset(emit)
	r.inKey = keyOpen(line)
	emit(tag, Redact(line))
}

// Reset decides every held line as ordinary text and forgets an open key
// block: what follows starts a new entry.
func (r *LineRedactor[T]) Reset(emit func(T, string)) {
	for _, h := range r.held {
		emit(h.tag, Redact(h.line))
	}
	r.held = nil
	r.inKey = false
}

// inside is a line of an open key block: hidden up to its END, the rest
// redacted (and opening another block, perhaps).
func (r *LineRedactor[T]) inside(line string) string {
	loc := keyEndRe.FindStringIndex(line)
	if loc == nil {
		return placeholder
	}
	rest := line[loc[1]:]
	r.inKey = keyOpen(rest)
	return placeholder + Redact(rest)
}

// keyOpen reports whether s opens a private key block it does not close.
func keyOpen(s string) bool {
	begins := keyBeginRe.FindAllStringIndex(s, -1)
	if len(begins) == 0 {
		return false
	}
	last := begins[len(begins)-1][1]
	return !strings.Contains(s[last:], "-----END ") || keyEndRe.FindStringIndex(s[last:]) == nil
}
