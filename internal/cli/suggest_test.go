package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/out"
)

func TestSuggest(t *testing.T) {
	nouns := []string{"agent", "mail", "consult", "epic", "hub", "crew", "trust", "stream", "install", "skill", "schema", "version"}
	for _, c := range []struct {
		word string
		want []string
	}{
		{"agnet", []string{"agent"}},
		{"epik", []string{"epic"}},
		{"mial", []string{"mail"}},
		{"ins", []string{"install"}},
		{"sk", []string{"skill"}},
		{"s", nil},
		{"zzzzzz", nil},
		{"agent", nil},
	} {
		if got := suggest(c.word, nouns); !slices.Equal(got, c.want) {
			t.Errorf("suggest(%q) = %q, want %q", c.word, got, c.want)
		}
	}
	if got := suggest("sesion", []string{"json", "text", "help", "session", "all"}); !slices.Equal(got, []string{"session"}) {
		t.Errorf("flag suggestion %q", got)
	}
}

func ergonomicRegistry(t *testing.T) *Registry {
	t.Helper()
	noop := func(*Ctx, Input) (Result, error) { return Result{Data: map[string]any{"ran": true}}, nil }
	r := &Registry{
		Groups: []Group{{Path: []string{"agent"}, Summary: "agents"}},
		Commands: []*Command{
			{Path: []string{"agent", "list"}, Summary: "list agents", Tier: TierRead, Examples: []string{"a", "b"}, Run: noop,
				Flags: []Flag{{Name: "session", Aliases: []string{"epic"}, Value: Value{Kind: KindSingleLine}}}},
			{Path: []string{"version"}, Summary: "the version", Tier: TierRead, Examples: []string{"a", "b"},
				Run: func(*Ctx, Input) (Result, error) { return Result{Data: map[string]any{"version": "v9"}}, nil }},
		},
	}
	if err := r.Finish(); err != nil {
		t.Fatal(err)
	}
	return r
}

type outcome struct {
	code           int
	stdout, stderr string
	env            struct {
		Data  map[string]any `json:"data"`
		Error *struct {
			Code    string         `json:"code"`
			Message string         `json:"message"`
			Hint    string         `json:"hint"`
			Next    string         `json:"next_action"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
}

func execIn(r *Registry, mode out.Mode, args ...string) outcome {
	var o, e bytes.Buffer
	p := out.Printer{Streams: out.Streams{Stdout: &o, Stderr: &e}, Mode: mode}
	var res outcome
	res.code = r.Execute(&Ctx{Context: context.Background(), Getenv: func(string) string { return "" }, Out: p}, args)
	res.stdout, res.stderr = o.String(), e.String()
	if mode == out.Machine {
		_ = json.Unmarshal(o.Bytes(), &res.env)
	}
	return res
}

// `ls` is `list` where a command lists, and keeps its own meaning where one is
// named ls, where none lists, and where it is an argument.
func TestLsIsList(t *testing.T) {
	said := func(what string) func(*Ctx, Input) (Result, error) {
		return func(_ *Ctx, in Input) (Result, error) {
			return Result{Data: map[string]any{"ran": what, "arg": in.Arg("name")}}, nil
		}
	}
	cmd := func(path ...string) *Command {
		return &Command{Path: path, Summary: "s", Tier: TierRead, Examples: []string{"a", "b"}, Run: said(strings.Join(path, " ")),
			Args: []Arg{{Name: "name", Value: Value{Kind: KindSingleLine}}}}
	}
	r := &Registry{
		Groups:   []Group{{Path: []string{"agent"}, Summary: "agents"}, {Path: []string{"files"}, Summary: "files"}, {Path: []string{"mail"}, Summary: "mail"}},
		Commands: []*Command{cmd("agent", "list"), cmd("files", "list"), cmd("files", "ls"), cmd("mail", "send")},
	}
	if err := r.Finish(); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ args, ran, arg string }{
		{"agent ls", "agent list", ""},
		{"--json agent --json ls ls", "agent list", "ls"},
		{"agent list ls", "agent list", "ls"},
		{"files ls", "files ls", ""},
		{"files list", "files list", ""},
		{"mail send ls", "mail send", "ls"},
	} {
		if res := execIn(r, out.Machine, strings.Fields(c.args)...); res.code != 0 || res.env.Data["ran"] != c.ran || res.env.Data["arg"] != c.arg {
			t.Errorf("%s: exit %d %s, want %s %q", c.args, res.code, res.stdout, c.ran, c.arg)
		}
	}
	for _, args := range []string{"ls", "mail ls"} {
		if res := execIn(r, out.Machine, strings.Fields(args)...); res.code != 2 {
			t.Errorf("%s: exit %d %s, want 2", args, res.code, res.stdout)
		}
	}
}

// --version and -V before any command word run `version`; anywhere else
// they are what they always were.
func TestVersionFlag(t *testing.T) {
	r := ergonomicRegistry(t)
	for _, args := range [][]string{{"--version"}, {"-V"}, {"--json", "--version"}, {"-V", "--json"}} {
		if res := execIn(r, out.Machine, args...); res.code != 0 || res.env.Data["version"] != "v9" {
			t.Errorf("%q: exit %d %s", args, res.code, res.stdout)
		}
	}
	if res := execIn(r, out.Human, "-V"); res.code != 0 || !strings.Contains(res.stdout, "v9") {
		t.Errorf("-V in text: %d %q", res.code, res.stdout)
	}
	for _, args := range [][]string{{"agent", "list", "--version"}, {"agent", "list", "-V"}, {"--version", "extra"}} {
		if res := execIn(r, out.Machine, args...); res.code != 2 || res.env.Error == nil || res.env.Error.Code != "usage" {
			t.Errorf("%q: exit %d %s, want 2 usage", args, res.code, res.stdout)
		}
	}
	// A flag's value is never the version flag.
	if res := execIn(r, out.Machine, "agent", "list", "--session", "-V"); res.code != 0 || res.env.Data["ran"] != true {
		t.Errorf("--session -V: exit %d %s", res.code, res.stdout)
	}
}

// A bare noun or a bare corex prints the help, exit 0, to a person and to a
// program alike.
func TestBareGroupHelp(t *testing.T) {
	r := ergonomicRegistry(t)
	for _, args := range [][]string{{"agent"}, {}} {
		res := execIn(r, out.Human, args...)
		if res.code != 0 || !strings.Contains(res.stdout, "list") || res.stderr != "" {
			t.Errorf("%q in text: exit %d %q %q", args, res.code, res.stdout, res.stderr)
		}
		m := execIn(r, out.Machine, args...)
		if m.code != 0 || m.env.Data["help"] != res.stdout {
			t.Errorf("%q in JSON: exit %d %s", args, m.code, m.stdout)
		}
	}
}

// When one thing alone can have been meant, the next step is the whole command
// with it, the caller's other words as they were; otherwise it is the help.
func TestATypoIsAnsweredWithTheWholeCommand(t *testing.T) {
	r := ergonomicRegistry(t)
	for _, c := range []struct {
		args []string
		next string
	}{
		{[]string{"agent", "lsit", "--session", "it's mine"}, `corex agent list --session 'it'\''s mine'`},
		{[]string{"--json", "agent", "list", "--sesion", "a b"}, "corex agent list --session 'a b'"},
		{[]string{"agent", "list", "--session", "--json", "--sesion=x"}, "corex agent list --session --json --session x"},
		{[]string{"agent", "lsit", "--session", strings.Repeat("x", 9<<10)}, "corex agent list --session " + strings.Repeat("x", 9<<10)},
		{[]string{"agent", "zzzzzz"}, "corex agent --help"},
	} {
		if res := execIn(r, out.Machine, c.args...); res.code != 2 || res.env.Error == nil || res.env.Error.Next != c.next {
			t.Errorf("%q: exit %d %s\nwant the next step %s", c.args, res.code, res.stdout, c.next)
		}
	}
}

// An unknown command, verb, or flag keeps its usage error and exit 2, and
// says what it may have meant in the hint and details.suggestions.
func TestTypoSuggestions(t *testing.T) {
	r := ergonomicRegistry(t)
	for _, c := range []struct {
		args    []string
		message string
		want    string
	}{
		{[]string{"agnet", "list"}, `unknown command "agnet"`, "corex agent"},
		{[]string{"agent", "lsit"}, `unknown verb for corex agent "lsit"`, "corex agent list"},
		{[]string{"agent", "list", "--sesion", "x"}, "unknown flag --sesion", "--session"},
		{[]string{"agent", "list", "--epc", "x"}, "unknown flag --epc", "--epic"},
	} {
		res := execIn(r, out.Machine, c.args...)
		e := res.env.Error
		if res.code != 2 || e == nil || e.Code != "usage" || e.Message != c.message {
			t.Errorf("%q: exit %d %s", c.args, res.code, res.stdout)
			continue
		}
		sugg, _ := e.Details["suggestions"].([]any)
		if len(sugg) == 0 || sugg[0] != c.want || !strings.Contains(e.Hint, "did you mean `"+c.want+"`?") {
			t.Errorf("%q: hint %q, suggestions %v, want %q", c.args, e.Hint, sugg, c.want)
		}
	}
	if res := execIn(r, out.Machine, "zzzzzz"); res.env.Error == nil || res.env.Error.Details["suggestions"] != nil || strings.Contains(res.env.Error.Hint, "did you mean") {
		t.Errorf("a word close to nothing got suggestions: %s", res.stdout)
	}
	if res := execIn(r, out.Human, "agnet"); res.code != 2 || !strings.Contains(res.stderr, "did you mean `corex agent`?") {
		t.Errorf("text: %d %q", res.code, res.stderr)
	}
}

// A bare noun with a flag it does not take is no request for help: it is
// an unknown flag, with what it may have meant.
func TestBareGroupRefusesStrayFlags(t *testing.T) {
	r := ergonomicRegistry(t)
	for _, c := range []struct {
		args []string
		want string
	}{{[]string{"--versoin"}, "--version"}, {[]string{"agent", "--jsno"}, "--json"}, {[]string{"agent", "--text", "--limti"}, ""}} {
		for _, mode := range []out.Mode{out.Human, out.Machine} {
			res := execIn(r, mode, c.args...)
			if res.code != 2 || mode == out.Machine && (res.env.Error == nil || res.env.Error.Code != "usage") {
				t.Errorf("%q (mode %v): exit %d %s %s", c.args, mode, res.code, res.stdout, res.stderr)
				continue
			}
			if c.want != "" && mode == out.Machine && !strings.Contains(res.env.Error.Hint, "did you mean `"+c.want+"`?") {
				t.Errorf("%q: hint %q, want %s", c.args, res.env.Error.Hint, c.want)
			}
		}
	}
}

// A mistyped verb of a command that also takes an argument keeps the
// argument's error, and says which verb it may have meant.
func TestHybridCommandSuggestsItsVerbs(t *testing.T) {
	noop := func(*Ctx, Input) (Result, error) { return Result{Data: map[string]any{}}, nil }
	r := &Registry{Groups: []Group{{Path: []string{"epic"}, Summary: "epics"}, {Path: []string{"epic", "amend"}, Summary: "amendments"}}, Commands: []*Command{
		{Path: []string{"epic", "amend"}, Summary: "propose", Tier: TierRead, Examples: []string{"a", "b"}, Run: noop,
			Args: []Arg{{Name: "session", Required: true, Value: Value{Kind: KindSessionID}}}},
		{Path: []string{"epic", "amend", "approve"}, Summary: "approve", Tier: TierRead, Examples: []string{"a", "b"}, Run: noop},
	}}
	if err := r.Finish(); err != nil {
		t.Fatal(err)
	}
	// A word that passes as a reference reaches the resolver, which finds
	// nothing: the same suggestion, with the resolver's code.
	r.Resolve = func(*Ctx, Kind, string) (string, error) { return "", fault.New(fault.NotFound, "no session aprove") }
	if res := execIn(r, out.Machine, "epic", "amend", "aprove"); res.code != 4 || res.env.Error == nil || !strings.Contains(res.env.Error.Hint, "did you mean `corex epic amend approve`?") {
		t.Errorf("a resolved typo: exit %d %s", res.code, res.stdout)
	}
	res := execIn(r, out.Machine, "epic", "amend", "aprove!")
	if res.code != 2 || res.env.Error == nil || res.env.Error.Code != "invalid_input" || !strings.Contains(res.env.Error.Hint, "did you mean `corex epic amend approve`?") {
		t.Errorf("exit %d %s", res.code, res.stdout)
	}
}

func TestHelpFor(t *testing.T) {
	r := ergonomicRegistry(t)
	for _, words := range [][]string{nil, {"agent"}, {"agent", "list"}} {
		h, err := r.HelpFor(words)
		if err != nil || h.Command != strings.Join(words, " ") || h.Text == "" {
			t.Errorf("HelpFor(%q) = %+v, %v", words, h, err)
		}
	}
	for _, c := range []struct {
		words []string
		want  string
	}{{[]string{"agnet"}, "corex agent"}, {[]string{"agent", "lst"}, "corex agent list"}} {
		_, err := r.HelpFor(c.words)
		if err == nil || !strings.Contains(asFault(err).Hint, c.want) {
			t.Errorf("HelpFor(%q): %v, want a suggestion of %q", c.words, err, c.want)
		}
	}
}
