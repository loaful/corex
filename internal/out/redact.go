package out

import (
	"regexp"
	"strings"
)

// secretKeys are the names whose values Redact hides: in key=value and
// key: value pairs, and as JSON keys.
const secretKeys = `token|secret|password|passwd|api[_-]?key|authorization|private[_-]?key|COREX_SUMMON`

// A value as it appears after a key: a quoted string, a string whose quotes
// are escaped (a value inside a JSON string), or a word.
const secretValue = `("[^"]*"|'[^']*'|\\"(?:[^"\\]|\\[^"])*\\"|\S+)`

var (
	// A private key block, to its end or, cut short, to the end of the text.
	privateKeyRe = regexp.MustCompile(`(?s)-----BEGIN ([A-Z0-9 ]*)PRIVATE KEY-----.*?(?:-----END [A-Z0-9 ]*PRIVATE KEY-----|\z)`)
	keyBeginRe   = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`)
	keyEndRe     = regexp.MustCompile(`-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	// "token": "…" and, inside a JSON string, \"token\": \"…\".
	jsonSecretRe        = regexp.MustCompile(`(?i)("[\w.-]*(?:` + secretKeys + `)[\w.-]*"\s*:\s*)"(?:[^"\\]|\\.)*"`)
	escapedJSONSecretRe = regexp.MustCompile(`(?i)(\\"[\w.-]*(?:` + secretKeys + `)[\w.-]*\\"\s*:\s*)\\"(?:[^"\\]|\\[^"])*\\"`)
	bearerRe            = regexp.MustCompile(`(?i)\b(Bearer)\s+[A-Za-z0-9._~+/=-]+`)
	// Provider token shapes, whatever key they sit under.
	providerTokenRe = regexp.MustCompile(`\b(gh[opsur]_|github_pat_|glpat-|sk-ant-)[A-Za-z0-9_-]{16,}|\b(sk-)[A-Za-z0-9_-]{20,}|\b(xox[abprs]-)[A-Za-z0-9-]{10,}|\b(AKIA)[0-9A-Z]{16}\b`)
	// An environment variable whose name says it holds a secret: FOO_TOKEN=…,
	// AWS_SECRET_ACCESS_KEY=…, OPENAI_API_KEY=….
	envSecretRe = regexp.MustCompile(`(?i)\b([A-Z0-9_]*(?:TOKEN|SECRET|PASSWORD|PASSWD|API_?KEY)[A-Z0-9_]*=)` + secretValue)
	// An Authorization header, whatever its scheme (Basic, Digest, Token):
	// the rest of its line, or of the quoted string it sits in.
	authHeaderRe = regexp.MustCompile(`(?i)\b((?:proxy-)?authorization\s*[=:]\s*)(?:"[^"]*"|[^\r\n"]+)`)
	// token=…, password: ….
	secretRe = regexp.MustCompile(`(?i)((?:` + secretKeys + `)\s*[=:]\s*)` + secretValue)
)

// Redact hides values that look like secrets in s: key=value and key: value
// pairs and JSON keys named like a secret (token, secret, password,
// api_key, authorization, ...), Bearer tokens, environment variables
// named like one (FOO_TOKEN=…), provider token shapes (ghp_…, sk-…,
// xoxb-…, AKIA…), and private key blocks. Crash dumps and logs go through it.
func Redact(s string) string {
	s = privateKeyRe.ReplaceAllString(s, "-----BEGIN ${1}PRIVATE KEY-----<redacted>")
	s = jsonSecretRe.ReplaceAllString(s, `${1}"<redacted>"`)
	s = escapedJSONSecretRe.ReplaceAllString(s, `${1}\"<redacted>\"`)
	s = bearerRe.ReplaceAllString(s, "${1} <redacted>")
	s = providerTokenRe.ReplaceAllString(s, "${1}${2}${3}${4}<redacted>")
	s = envSecretRe.ReplaceAllString(s, "${1}<redacted>")
	s = secretRe.ReplaceAllString(s, "${1}<redacted>")
	return authHeaderRe.ReplaceAllString(s, "${1}<redacted>")
}

// LineRedactor redacts a text one line at a time, as Redact would redact
// the whole text: a private key block that opens on one line hides every
// line up to the one that closes it. The zero value is ready.
type LineRedactor struct{ inKey bool }

// Line is line (without its newline) redacted.
func (r *LineRedactor) Line(line string) string {
	if r.inKey {
		loc := keyEndRe.FindStringIndex(line)
		if loc == nil {
			return "<redacted>"
		}
		r.inKey = false
		return "<redacted>" + r.Line(line[loc[1]:])
	}
	r.inKey = keyOpen(line)
	return Redact(line)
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
