package out

import (
	"strings"
	"testing"
)

// Each secret shape is hidden, and what names it stays readable.
func TestRedactHidesEverySecretShape(t *testing.T) {
	for _, c := range []struct{ in, secret, keep string }{
		{`token=abc123`, "abc123", "token=<redacted>"},
		{`password: "hunter two"`, "hunter two", "password: <redacted>"},
		{`{"token":"tok-json-1","handle":"claude-02"}`, "tok-json-1", `"token":"<redacted>"`},
		{`{"api_key": "k-json-2"}`, "k-json-2", `"api_key": "<redacted>"`},
		{`{"Authorization":"Basic dXNlcjpwYXNz"}`, "dXNlcjpwYXNz", `"Authorization":"<redacted>"`},
		{`{"refresh_token":"r\"t-3"}`, `r\"t-3`, `"refresh_token":"<redacted>"`},
		{`{"detail":"{\"client_secret\":\"cs-4\"}"}`, "cs-4", `\"client_secret\":\"<redacted>\"`},
		{`curl -H "Authorization: Bearer eyJhbGciOi.payload.sig"`, "eyJhbGciOi", `"Authorization: <redacted>"`},
		{`Authorization: Basic dXNlcjpwYXNz`, "dXNlcjpwYXNz", "Authorization: <redacted>"},
		{`Proxy-Authorization: Token abc123def`, "abc123def", "Proxy-Authorization: <redacted>"},
		{`{"detail":"authorization: Digest xyz789 rest","handle":"claude-02"}`, "xyz789", `authorization: <redacted>","handle":"claude-02"`},
		{`{"detail":"curl -H \"Authorization: Basic dXNlcjpwYXNz\""}`, "dXNlcjpwYXNz", `Authorization: <redacted>`},
		{`send Bearer eyJhbGciOi.payload.sig now`, "eyJhbGciOi", "Bearer <redacted> now"},
		{`bearer abcdefghij`, "abcdefghij", "bearer <redacted>"},
		{`GITHUB_TOKEN=gh-env-5 next`, "gh-env-5", "GITHUB_TOKEN=<redacted> next"},
		{`AWS_SECRET_ACCESS_KEY=wJalrXUtnFEMI`, "wJalrXUtnFEMI", "AWS_SECRET_ACCESS_KEY=<redacted>"},
		{`OPENAI_APIKEY=oa-6`, "oa-6", "OPENAI_APIKEY=<redacted>"},
		{`DB_PASSWD='p w 7'`, "p w 7", "DB_PASSWD=<redacted>"},
		{`{"detail":"env GH_TOKEN=\"g h 8\" set"}`, "g h 8", `GH_TOKEN=<redacted>`},
		{`push with ghp_ABCDEFGHIJKLMNOPQRSTuvwxyz0123456789`, "ABCDEFGHIJKLMNOP", "ghp_<redacted>"},
		{`gho_ABCDEFGHIJKLMNOPQRST`, "ABCDEFGHIJKLMNOPQRST", "gho_<redacted>"},
		{`ghs_ABCDEFGHIJKLMNOPQRST`, "ABCDEFGHIJKLMNOPQRST", "ghs_<redacted>"},
		{`ghu_ABCDEFGHIJKLMNOPQRST`, "ABCDEFGHIJKLMNOPQRST", "ghu_<redacted>"},
		{`github_pat_11ABCDEFG0123456789_abcdefghijklmnop`, "11ABCDEFG0123456789", "github_pat_<redacted>"},
		{`glpat-abcdefghij0123456789`, "abcdefghij0123456789", "glpat-<redacted>"},
		{`key sk-ant-api03-abcdefghijklmnopqrstuv`, "api03-abcdefghij", "sk-ant-<redacted>"},
		{`key sk-proj0123456789abcdefghij`, "proj0123456789", "sk-<redacted>"},
		{`slack xoxb-1234567890-abcdefghij`, "1234567890-abcdefghij", "xoxb-<redacted>"},
		{`slack xoxp-1234567890-abcdefghij`, "1234567890-abcdefghij", "xoxp-<redacted>"},
		{`aws AKIAIOSFODNN7EXAMPLE id`, "IOSFODNN7EXAMPLE", "AKIA<redacted> id"},
		{`push https://oauth2:pw-u1@gitlab.example.com/x.git`, "pw-u1", "https://<redacted>@gitlab.example.com/x.git"},
		{`clone https://tok-u2@github.com/x`, "tok-u2", "https://<redacted>@github.com/x"},
		{`tool --token a-1 next`, "a-1", "--token <redacted> next"},
		{`tool --password=a-2`, "a-2", "--password=<redacted>"},
		{`tool --api-key a-3`, "a-3", "--api-key <redacted>"},
		{`tool --secret "a 4"`, "a 4", "--secret <redacted>"},
		{`tool --auth a-5`, "a-5", "--auth <redacted>"},
		{`["tool","--token","a-6"]`, "a-6", `"--token","<redacted>"`},
		{`{"access_token": 987654}`, "987654", `"access_token": "<redacted>"`},
		{`{"client_secret":{"v":"n-7"}}`, "n-7", `"client_secret":"<redacted>"`},
		{`{"api_key":["n-8"],"x":1}`, "n-8", `"api_key":"<redacted>","x":1`},
		{`{"refresh_token":true}`, "true", `"refresh_token":"<redacted>"`},
		{`AWS_ACCESS_KEY_ID=e-9 MY_CREDENTIALS=e-10 GH_AUTH=e-11`, "e-1", "AWS_ACCESS_KEY_ID=<redacted> MY_CREDENTIALS=<redacted> GH_AUTH=<redacted>"},
		{`COREX_RESERVATION=r-12 COREX_CONSULT=c-13`, "-1", "COREX_RESERVATION=<redacted> COREX_CONSULT=<redacted>"},
		{`{"COREX_RESERVATION":"r-14"}`, "r-14", `"COREX_RESERVATION":"<redacted>"`},
		{"-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEA\nabcdef\n-----END RSA PRIVATE KEY-----\nafter", "MIIEowIBAAKCAQEA", "-----BEGIN RSA PRIVATE KEY-----<redacted>\nafter"},
		{`{"detail":"-----BEGIN OPENSSH PRIVATE KEY-----\nb3BlbnNzaC1rZXk\n-----END OPENSSH PRIVATE KEY-----"}`, "b3BlbnNzaC1rZXk", "-----BEGIN OPENSSH PRIVATE KEY-----<redacted>"},
		{"screen: -----BEGIN PRIVATE KEY----- MIIEvQIBADANBg cut", "MIIEvQIBADANBg", "screen: -----BEGIN PRIVATE KEY-----<redacted>"},
	} {
		got := Redact(c.in)
		if strings.Contains(got, c.secret) || !strings.Contains(got, c.keep) {
			t.Errorf("Redact(%q) = %q: want %q kept and %q gone", c.in, got, c.keep, c.secret)
		}
	}
}

// Ordinary log lines (handles, block and session ids, paths, counters,
// words that only start like a token) pass unchanged.
func TestRedactKeepsOrdinaryLines(t *testing.T) {
	for _, s := range []string{
		`{"at":"2026-12-18T10:00:00Z","orchestrator":"claude-01","handle":"codex-02","block":"block:01a1eac4-f234-7985-8bef-2ea92c753265","step":"blocked","detail":"box_not_found"}`,
		`2026-12-18T10:00:00Z since 2026-12-18T09:59:30Z: codex-02 (lead claude-01) permission | Allow edit? | 1. Yes`,
		`=== 2026-12-18T10:00:00+08:00 spawn handle=claude-02`,
		`2026-12-18T10:00:00+08:00 SessionStart block=block:01a1eac4-f234-7985-8bef-2ea92c753265: rex unavailable`,
		`{"at":"2026-12-18T10:00:00Z","summoner":"claude-01","target":"reviewer","grant":"/Users/me/epics/grant.md","asked":"review it","session":"session:01a1eac4-f222-7d79-9291-9a8a86d39ec3"}`,
		`/Users/me/.local/state/corex/task-asked/session_01a1eac4-f222-7d79-9291-9a8a86d39ec3 and logs/watch-session_01a1.log`,
		`{"input_tokens":1234,"output_tokens":56}`,
		`task-0123456789abcdefghijklmnop risk-0123456789abcdefghijklmnop desk_ghp_0123456789abcdefghij`,
		`the skill sk-short is fine; AKIA alone too; a BEGIN PUBLIC KEY is not private`,
		"tab\tseparated line",
		`see https://github.com/loaful/corex and git@github.com:loaful/corex.git; corex agent list --harness codex --fields name,kind`,
		`{"input_tokens":1234,"output_tokens":56,"tokens":3}`,
	} {
		if got := Redact(s); got != s {
			t.Errorf("Redact changed an ordinary line:\n got %q\nwant %q", got, s)
		}
	}
}

// redactLines runs lines through one LineRedactor and returns what it
// emitted, in order, by line.
func redactLines(t *testing.T, lines ...string) []string {
	t.Helper()
	var r LineRedactor[int]
	got := make([]string, len(lines))
	next := 0
	emit := func(i int, text string) {
		if i != next {
			t.Fatalf("line %d emitted before line %d", i, next)
		}
		got[i] = text
		next++
	}
	for i, l := range lines {
		r.Line(l, i, emit)
	}
	r.Reset(emit)
	if next != len(lines) {
		t.Fatalf("%d of %d lines emitted", next, len(lines))
	}
	return got
}

// A private key block that spans lines hides every line of it when the
// text is redacted one line at a time.
func TestLineRedactorCarriesAKeyBlock(t *testing.T) {
	got := redactLines(t, "before token=x1", "-----BEGIN EC PRIVATE KEY-----", "MHcCAQEEIBody1", "Body2Body2", "-----END EC PRIVATE KEY----- after password=x2", "plain")
	joined := strings.Join(got, "\n")
	for _, secret := range []string{"x1", "MHcCAQEEIBody1", "Body2Body2", "x2"} {
		if strings.Contains(joined, secret) {
			t.Errorf("line redaction leaked %q:\n%s", secret, joined)
		}
	}
	if got[0] != "before token=<redacted>" || got[2] != "<redacted>" || got[4] != "<redacted> after password=<redacted>" || got[5] != "plain" {
		t.Errorf("lines %q", got)
	}
	// A block cut short hides the rest of the text.
	if got := redactLines(t, "x -----BEGIN PRIVATE KEY----- MIIE", "MIIEmore"); strings.Contains(got[0]+got[1], "MIIE") {
		t.Errorf("cut block leaked: %q", got)
	}
}

// A key block whose BEGIN is gone fails closed: the body-looking lines
// before an END with no BEGIN, and the END, are hidden; body-looking lines
// that reach no END, and ordinary lines, are shown.
func TestLineRedactorHidesABodyBeforeAnOrphanEnd(t *testing.T) {
	body1, body2 := "MIIEowIBAAKCAQEAorphanBodyLine0001", "QyZXYAbC+/ab=="
	got := redactLines(t, "plain before", body1, body2, "-----END RSA PRIVATE KEY----- then token=x3", "after")
	if got[0] != "plain before" || got[1] != "<redacted>" || got[2] != "<redacted>" || got[3] != "<redacted> then token=<redacted>" || got[4] != "after" {
		t.Errorf("lines %q", got)
	}
	// No END follows: a base64-looking line is just a line.
	if got := redactLines(t, "plain", body1, "next plain"); got[1] != body1 {
		t.Errorf("lines %q", got)
	}
}

// JSON is redacted by structure: whole values of secret keys at any depth
// and of any type, JSON inside strings, argv arrays; undecodable JSON
// fails closed; JSON without a secret keeps every byte.
func TestRedactJSONByStructure(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{`{"a": {"b": 1}, "token": [1, {"x": 2}], "c": "d"}`, `{"a": {"b": 1}, "token": "<redacted>", "c": "d"}`},
		{`x {"l1":{"l2":{"l3":{"client_secret":{"v":[1,2]}}}}} y`, `x {"l1":{"l2":{"l3":{"client_secret":"<redacted>"}}}} y`},
		{`{"d":"{\"access_token\":42}"}`, `{"d":"{\"access_token\":\"<redacted>\"}"}`},
		{`{"d":"{\"w\":\"{\\\"password\\\":7}\"}"}`, `{"d":"{\"w\":\"{\\\"password\\\":\\\"<redacted>\\\"}\"}"}`},
		{`["tool","--token","a-1","--x"]`, `["tool","--token","<redacted>","--x"]`},
		{`{"cmd":"tool --token \"a\\\"b c\" --x"}`, `{"cmd":"tool --token <redacted> --x"}`},
		{`{"at":"t","client_secret":{"v":"cut`, `{"at":"t","client_secret":<redacted>`},
		{`error parsing "token": unexpected end`, `error parsing "token":<redacted>`},
		{`token={"a":"b"} rest`, `token="<redacted>" rest`},
		{`{"tokens":5,"max_tokens":10, "input_tokens" : 3}`, `{"tokens":5,"max_tokens":10, "input_tokens" : 3}`},
		{`[AMQ] {not json} and [1/3]`, `[AMQ] {not json} and [1/3]`},
	} {
		if got := Redact(c.in); got != c.want {
			t.Errorf("Redact(%s)\n got %s\nwant %s", c.in, got, c.want)
		}
	}
}
