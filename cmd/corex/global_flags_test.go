package main

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

// --json, --text, and --help (-h) take no value, so they may stand before
// or between a command's words as well as after them: at every place of
// every command and group, the invocation answers byte for byte as with
// the flags last.
func TestGlobalFlagsStandAnywhere(t *testing.T) {
	isolate(t)
	stubTools(t)
	paths := map[string][]string{"": nil}
	for _, cmd := range registry().Commands {
		for i := range cmd.Path {
			paths[strings.Join(cmd.Path[:i+1], " ")] = cmd.Path[:i+1]
		}
	}
	for _, words := range paths {
		for _, mode := range []string{"--json", "--text"} {
			want := invoke(t, "", slices.Concat(words, []string{mode, "--help"})...)
			if want.code != 0 || !strings.Contains(want.stdout, strings.Join(words, " ")) {
				t.Fatalf("%q %s --help: exit %d %q", words, mode, want.code, want.stdout)
			}
			for i := range len(words) + 1 {
				for _, args := range [][]string{
					slices.Insert(slices.Concat(words, []string{"--help"}), i, mode),
					slices.Insert(slices.Concat(words, []string{mode}), i, "-h"),
					slices.Insert(slices.Clone(words), i, mode, "--help"),
				} {
					if got := invoke(t, "", args...); got != want {
						t.Errorf("%q: exit %d %.120q, want as %q %s --help: exit %d %.120q", args, got.code, got.stdout, words, mode, want.code, want.stdout)
					}
				}
			}
		}
	}
}

// Past help, an invocation with the flags first or between its words runs
// the same command, fails the same way, and gets the same suggestions; a
// flag that is not global still ends the command's words, and the value of
// one that takes a value is never read as a global.
func TestGlobalFlagsRouteTheSameCommand(t *testing.T) {
	isolate(t)
	stubTools(t)
	asTheUser(t)
	for _, c := range []struct {
		args, last []string
		verb       string
	}{
		{[]string{"--json", "version"}, []string{"version", "--json"}, "version"},
		{[]string{"--json", "schema", "epic", "list"}, []string{"schema", "epic", "list", "--json"}, "schema"},
		{[]string{"help", "--json", "epic", "close"}, []string{"help", "epic", "close", "--json"}, "help"},
		{[]string{"--json", "--version"}, []string{"version", "--json"}, "version"},
		{[]string{"trust", "--json", "root", "list"}, []string{"trust", "root", "list", "--json"}, "trust root list"},
		// epic amend is a command and holds others: the flag between them
		// leaves the longer name whole.
		{[]string{"epic", "amend", "--json", "list", "--bogus"}, []string{"epic", "amend", "list", "--json", "--bogus"}, "epic amend list"},
		{[]string{"--json", "epic", "amend"}, []string{"epic", "amend", "--json"}, "epic amend"},
		{[]string{"epic", "--json", "amend", "aprove", "am-1"}, []string{"epic", "amend", "aprove", "am-1", "--json"}, "epic amend"},
		{[]string{"--json", "agent", "list", "--limt", "3"}, []string{"agent", "list", "--limt", "3", "--json"}, "agent list"},
		{[]string{"--json", "epic", "opne"}, []string{"epic", "opne", "--json"}, "epic"},
		{[]string{"--json", "epic"}, []string{"epic", "--json"}, "epic"},
		{[]string{"--json", "epic", "--bogus", "list"}, []string{"epic", "--bogus", "list", "--json"}, "epic"},
		{[]string{"--json", "--bogus", "epic", "list"}, []string{"--bogus", "epic", "list", "--json"}, ""},
		{[]string{"--json", "mail", "send", "--to", "codex-01", "--subject", "s", "--body", "--text"}, []string{"mail", "send", "--to", "codex-01", "--subject", "s", "--body", "--text", "--json"}, "mail send"},
	} {
		got, want := invoke(t, "", c.args...), invoke(t, "", c.last...)
		var env struct{ Meta struct{ Verb string } }
		if err := json.Unmarshal([]byte(got.stdout), &env); err != nil || env.Meta.Verb != c.verb {
			t.Errorf("%q ran %q (%v): %.200q, want %q", c.args, env.Meta.Verb, err, got.stdout, c.verb)
		}
		if got != want {
			t.Errorf("%q: exit %d %.300q\nwant as %q: exit %d %.300q", c.args, got.code, got.stdout, c.last, want.code, want.stdout)
		}
	}
	// In text, a bare noun lists its verbs wherever the flag stands.
	if got, want := invoke(t, "", "--text", "epic"), invoke(t, "", "epic", "--text"); got != want || !strings.Contains(got.stdout, "Verbs:") {
		t.Errorf("--text epic: exit %d %.120q", got.code, got.stdout)
	}
	// After --, they are words.
	if r := invoke(t, "", "--json", "epic", "show", "--", "--text"); r.code != 2 || !strings.HasPrefix(r.stdout, "{") {
		t.Errorf("a word after --: exit %d %q", r.code, r.stdout)
	}
}
