package main

import (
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

// Every next step above parses: a refusal that sends the caller to another
// refusal would be worse than none. Each form of the table is tried with every
// flag it names.
func TestEveryMovedFormLeadsToACommandThatParses(t *testing.T) {
	isolate(t)
	stubTools(t)
	for _, m := range moved {
		args := slices.Clone(m.Path)
		now := registry().Find(m.Path...)
		if m.Now != nil {
			now = registry().Find(m.Now...)
		}
		if cmd := registry().Find(m.Path...); cmd != nil {
			for _, a := range cmd.Args {
				if _, isFlag := m.Flags[a.Name]; a.Required && !isFlag {
					args = append(args, sampleOf(a.Kind))
				}
			}
			for _, f := range cmd.Flags {
				if f.Required {
					args = append(args, "--"+f.Name, sampleOf(f.Kind))
				}
			}
		}
		for name, f := range m.Flags {
			args = append(args, "--"+name)
			switch {
			case f.Bool:
			case f.JSON:
				args = append(args, sampleObject)
			case f.Arg:
				args = append(args, sampleOf(now.Args[0].Kind))
			default:
				args = append(args, "1")
			}
		}
		_, env := machine(t, args...)
		next := nextOf(env.Error.NextAction)
		if !strings.HasPrefix(next, "corex ") {
			t.Errorf("%v: next step %q", args, next)
			continue
		}
		words := shellWords(t, strings.TrimPrefix(next, "corex "))
		if err := registry().Parses(words); err != nil {
			t.Errorf("%v: its next step %q does not parse: %v", args, next, err)
		}
	}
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
