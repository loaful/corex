package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/loaful/corex/internal/cli"
)

const mid = "2026-11-17T18-41-43.284Z_pid65763_92afbd15"

// A form of v1.13.0 that is gone runs nothing: it is a usage error whose next
// step is the whole command of today, with the caller's own arguments in place.
func TestAFormThatMovedIsRefusedWithTheCommandOfToday(t *testing.T) {
	isolate(t)
	stubTools(t)
	mid2 := strings.Replace(mid, "92afbd15", "1b2c3d4e", 1)
	long := strings.Repeat("x", 9<<10)
	plan, pin := filepath.Join(t.TempDir(), "plan.json"), filepath.Join(t.TempDir(), "pin.json")
	sid := sampleOf(cli.KindSessionID)
	const oldPin = `{"asked":"close it","expected_seq":2,"expected_digest":"sha256:ab","dry_run":true}`
	const newPin = `'{"asked":"close it","dry_run":true,"hand_back":2}'`
	for f, text := range map[string]string{plan: `{"plan_complete":true,"slices":[{"id":"S1","title":"One","stage":"done"}]}`, pin: oldPin} {
		if err := os.WriteFile(f, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		args  []string
		stdin string
		next  string
	}{
		{args: []string{"mail", "drain", "--include-body"}, next: "corex mail drain"},
		{args: []string{"mail", "--json", "drain", "--include-body", "--limit", "5"}, next: "corex mail drain --json --limit 5"},
		{args: []string{"mail", "read", "--id", mid, "--max-body-bytes", "4096"}, next: "corex mail read " + mid + " --max-body-bytes 4096"},
		{args: []string{"mail", "reply", "--id=" + mid, "--notify", "wake", "--body", "it's --id"}, next: "corex mail reply " + mid + ` --notify wake --body 'it'\''s --id'`},
		{args: []string{"mail", "reply", "--body", long, "--id", mid}, next: "corex mail reply " + mid + " --body " + long},
		{args: []string{"mail", "reply", "--id", mid, "--body=" + long}, next: "corex mail reply " + mid + " --body=" + long},
		{args: []string{"mail", "thread", "--id", "p2p/a__b", "--include-body"}, next: "corex mail thread 'p2p/a__b'"},
		{args: []string{"mail", "trace", "--id", mid, "--follow"}, next: "corex mail trace " + mid + " --follow"},
		{args: []string{"mail", "dlq", "read", "--id", mid}, next: "corex mail dlq read " + mid},
		{args: []string{"mail", "dlq", "retry", "--id", mid, "--force"}, next: "corex mail dlq retry " + mid + " --force"},
		{args: []string{"epic", "messages", "--ids", mid + "," + mid2}, next: "corex mail read " + mid + " " + mid2},
		{args: []string{"epic", "messages", "--ids", mid + ",\n\t" + mid2 + "\r\n"}, next: "corex mail read " + mid + " " + mid2},
		{args: []string{"epic", "messages", "--help"}, next: "corex mail read --help"},
		{args: []string{"schema", "epic", "messages"}, next: "corex schema mail read"},
		{args: []string{"epic", "refresh"}, next: "corex epic progress"},
		{args: []string{"epic", "refresh", "--input", "-", "--fields", "as_of"}, stdin: sampleObject,
			next: "corex epic progress 'S1=review:A name' S2=queued:French --branch 'S1=x/s1' --replace --summary 'S1 is in review' --fields as_of"},
		{args: []string{"epic", "refresh", "--progress", `{"plan_complete":false,"slices":[{"id":"S1","title":"it's","stage":"done","note":"n"}]}`, "--summary", "s"},
			next: `corex epic progress 'S1=done:it'\''s' --note S1=n --replace --plan open --summary s`},
		// What the object said beside its Slices is kept: a preview stays one.
		{args: []string{"epic", "refresh", "--input", `{"progress":"@` + plan + `","dry_run":true,"fields":"as_of"}`},
			next: "corex epic progress S1=done:One --replace --dry-run --fields as_of"},
		{args: []string{"epic", "refresh", "--input", `{"clear-progress":true,"dry-run":true}`}, next: "corex epic progress --clear --dry-run"},
		{args: []string{"epic", "refresh", "--input", `{"progress":"@` + plan + `.none"}`}, next: "corex epic progress --help"},
		{args: []string{"epic", "refresh", "--progress", `{"plan_complete":true,"slices":[]}`}, next: "corex epic progress --clear"},
		{args: []string{"epic", "refresh", "--input", `{"summary":"s","progress":{"plan_complete":true,"slices":[]}}`}, next: "corex epic progress --clear --summary s"},
		{args: []string{"epic", "refresh", "--input", `{"summary":"s"}`}, next: "corex epic progress --summary s"},
		{args: []string{"epic", "refresh", "--clear-progress"}, next: "corex epic progress --clear"},
		{args: []string{"epic", "handback", "@r.md", "--grant-revision", "2", "--grant-sha256", "ab"}, next: "corex epic handback @r.md --grant-revision 2"},
		{args: []string{"epic", "close", "session:x", "--asked", "close it", "--expected-seq", "2", "--expected-digest", "sha256:ab"}, next: "corex epic close session:x --asked 'close it' --hand-back 2"},
		// The old keys of --input, from wherever it is read.
		{args: []string{"epic", "close", "session:x", "--input", oldPin}, next: "corex epic close session:x --input " + newPin},
		{args: []string{"epic", "close", "session:x", "--input=" + oldPin}, next: "corex epic close session:x '--input=" + newPin[1:]},
		{args: []string{"epic", "close", sid, "--input", "@" + pin}, next: "corex epic close " + sid + " --input " + newPin},
		{args: []string{"epic", "close", sid, "--input", "-"}, stdin: oldPin, next: "corex epic close " + sid + " --input " + newPin},
	} {
		r := invoke(t, c.stdin, c.args...)
		code, env := r.code, decode(t, c.args, r)
		if code != 2 || env.Error == nil || env.Error.Code != "usage" || nextOf(env.Error.NextAction) != c.next || env.Error.Message == "" {
			t.Errorf("corex %.120q: exit %d %+v, next %.200s\nwant exit 2 and the next step %s", c.args, code, env.Error, nextOf(env.Error.NextAction), c.next)
		}
	}
	// A value that reads like an old flag is the caller's own.
	if code, env := machine(t, "mail", "send", "--to", "codex-01", "--subject", "--include-body", "--body", "--id"); code == 2 {
		t.Errorf("a value taken for a flag: exit %d %+v", code, env.Error)
	}
}

// The next step parses, whichever old flag was used: a refusal that sends the
// caller to another refusal would be worse than none.
func TestEveryMovedFormLeadsToACommandThatParses(t *testing.T) {
	isolate(t)
	stubTools(t)
	for _, m := range moved {
		now := registry().Find(m.Path...)
		base := slices.Clone(m.Path)
		if m.Now != nil {
			now = registry().Find(m.Now...)
		} else {
			for _, a := range now.Args {
				if a.Required {
					base = append(base, sampleOf(a.Kind))
				}
			}
		}
		for _, f := range now.Flags {
			if f.Required {
				base = append(base, "--"+f.Name, sampleOf(f.Kind))
			}
		}
		for name, f := range m.Flags {
			args := slices.Clone(base)
			switch {
			case f.Bool:
				args = append(args, "--"+name)
			case f.JSON:
				args = append(args, "--"+name, sampleObject)
			case f.Arg:
				args = append(m.Path[:len(m.Path):len(m.Path)], "--"+name, sampleOf(now.Args[0].Kind))
				args = append(args, base[min(len(base), len(m.Path)+len(now.Args)):]...)
			case f.Beside != "":
				args = append(args, "--"+name, "x")
				args = append(args, companion(m, f.Beside), "1")
			default:
				args = append(args, "--"+name, "1")
			}
			_, env := machine(t, args...)
			next := nextOf(env.Error.NextAction)
			if !strings.HasPrefix(next, "corex ") {
				t.Errorf("%v: next step %q", args, next)
				continue
			}
			if err := registry().Parses(shellWords(t, strings.TrimPrefix(next, "corex "))); err != nil {
				t.Errorf("%v: its next step %q does not parse: %v", args, next, err)
			}
		}
	}
}

// companion is the flag of the old form that carries what the flag beside does
// now: another old one, or beside itself.
func companion(m cli.Moved, beside string) string {
	for name, f := range m.Flags {
		if f.To == beside {
			return "--" + name
		}
	}
	return "--" + beside
}

const sampleObject = `{"summary":"S1 is in review","progress":{"plan_complete":true,"slices":[{"id":"S1","title":"A name","stage":"review","branch":"x/s1"},{"id":"S2","title":"French","stage":"queued"}]}}`

func sampleOf(k cli.Kind) string {
	switch k {
	case cli.KindMessageID:
		return mid
	case cli.KindThreadID:
		return "p2p/a__b"
	case cli.KindSessionID:
		return "session:01a1eac4-f222-7d79-9291-9a8a86d39ec3"
	case cli.KindSHA256:
		return strings.Repeat("0a", 32)
	case cli.KindAmendID:
		return "am-7"
	}
	return "x"
}

// shellWords splits a command corex printed as a shell would.
func shellWords(t *testing.T, s string) []string {
	t.Helper()
	var words []string
	word, open, in := strings.Builder{}, false, false
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case open && c != '\'':
			word.WriteByte(c)
		case c == '\'':
			open, in = !open, true
		case c == '\\' && i+1 < len(s):
			i++
			word.WriteByte(s[i])
			in = true
		case c == ' ':
			if in {
				words = append(words, word.String())
			}
			word.Reset()
			in = false
		default:
			word.WriteByte(c)
			in = true
		}
	}
	if in {
		words = append(words, word.String())
	}
	return words
}

// An old key that came in a file is refused by name; the file is the caller's.
func TestAnOldInputKeyInAFileIsRefused(t *testing.T) {
	isolate(t)
	stubTools(t)
	file := filepath.Join(t.TempDir(), "in.json")
	if err := os.WriteFile(file, []byte(`{"id":"`+mid+`","body":"b"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, env := machine(t, "mail", "reply", "--input", "@"+file); code != 5 {
		t.Errorf("id names the argument in --input as it did: exit %d %+v", code, env.Error)
	}
}

// Every command and flag of v1.13.0 is one of today, or is refused with the
// command that took its place (moved).
func TestNothingOfV1130IsLost(t *testing.T) {
	b, err := os.ReadFile("testdata/commands-v1.13.0.json")
	if err != nil {
		t.Fatal(err)
	}
	var then []struct {
		Name        string
		Args, Flags []string
	}
	if err := json.Unmarshal(b, &then); err != nil || len(then) < 80 {
		t.Fatalf("%d commands: %v", len(then), err)
	}
	r := registry()
	for _, c := range then {
		words := strings.Fields(c.Name)
		var m cli.Moved
		if i := slices.IndexFunc(moved, func(m cli.Moved) bool { return slices.Equal(m.Path, words) }); i >= 0 {
			m = moved[i]
		}
		now := r.Find(words...)
		if m.Now != nil {
			if now != nil {
				t.Errorf("%s stands beside the command that took its place", c.Name)
			}
			now = r.Find(m.Now...)
		}
		if now == nil {
			t.Errorf("%s is gone, and nothing says where it went", c.Name)
			continue
		}
		if len(c.Args) > len(now.Args) {
			t.Errorf("%s took %v, and takes fewer now", c.Name, c.Args)
		}
		for _, f := range c.Flags {
			_, gone := m.Flags[f]
			if has := slices.ContainsFunc(now.Flags, func(n cli.Flag) bool { return n.Name == f }); !has && !gone || has && gone && m.Now == nil {
				t.Errorf("%s --%s: taken %v, moved %v", c.Name, f, has, gone)
			}
		}
	}
}
