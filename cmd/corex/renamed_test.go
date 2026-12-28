package main

import (
	"encoding/json"
	"go/scanner"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/loaful/corex/internal/crew"
	"github.com/loaful/corex/internal/guide"
	"github.com/loaful/corex/internal/out"
)

// An invocation in the words of v1.12.0 runs nothing. It is refused with the
// same command in today's words, whatever else is on the line.
func TestAnOldWordIsRefusedWithTheCommandOfToday(t *testing.T) {
	isolate(t)
	stubTools(t)
	long := strings.Repeat("x", renamedLong)
	for _, c := range []struct {
		args []string
		next string
	}{
		{[]string{"desk"}, "corex project"},
		{[]string{"desk", "--help"}, "corex project --help"},
		{[]string{"desk", "list"}, "corex project list"},
		{[]string{"--json", "desk", "list", "--desk", "site"}, "corex --json project list --project site"},
		{[]string{"desk", "list", "--desk=site"}, "corex project list --project=site"},
		{[]string{"desk", "send", "desk", "--body", "it's --desk", "--asked", "--no-desk"}, `corex project send desk --body 'it'\''s --desk' --asked --no-desk`},
		{[]string{"desk", "send", "site", "--body", long}, "corex project send --help"},
		{[]string{"--json", "desk", "send", "desk", "--body", "--text", "--dry-run"}, "corex --json project send desk --body --text --dry-run"},
		{[]string{"epic", "open", "x", "--cwd", ".", "--asked", "x", "--desk", "--text"}, "corex epic open x --cwd . --asked x --project --text"},
		{[]string{"desk", "send", "site", "--body", "=ls"}, "corex project send site --body '=ls'"},
		{[]string{"desk", "appoint", "site", "--repo", "none", "--asked", "x"}, "corex project appoint site --repo none --asked x"},
		{[]string{"desk", "dismiss", "site", "--asked", "x"}, "corex project dismiss site --asked x"},
		{[]string{"epic", "open", "desk", "--cwd", ".", "--asked", "x", "--desk", "site"}, "corex epic open desk --cwd . --asked x --project site"},
		{[]string{"epic", "open", "login", "--cwd", ".", "--asked", "x", "--no-desk"}, "corex epic open login --cwd . --asked x --no-project"},
		{[]string{"epic", "open", "login", "--input", `{"cwd":".","asked":"it's desk","no_desk":true}`}, `corex epic open login --input '{"asked":"it'\''s desk","cwd":".","no_project":true}'`},
		{[]string{"epic", "open", "login", `--input={"no_desk":true}`}, `corex epic open login '--input={"no_project":true}'`},
		{[]string{"epic", "open", "login", "--input", `{"no_desk":true,"asked":"` + long + `"}`}, "corex epic open --help"},
		{[]string{"epic", "list", "--fields", "name,desk"}, "corex epic list --fields name,project"},
		{[]string{"epic", "list", "--fields", "name, desk"}, "corex epic list --fields name,project"},
		{[]string{"help", "desk"}, "corex help project"},
		{[]string{"help", "--", "desk", "send"}, "corex help -- project send"},
		{[]string{"schema", "--", "desk", "send"}, "corex schema -- project send"},
		{[]string{"schema", "desk", "send"}, "corex schema project send"},
	} {
		code, env := machine(t, c.args...)
		if code != 2 || env.Error == nil || env.Error.Code != "usage" || nextOf(env.Error.NextAction) != c.next || !strings.Contains(env.Error.Message, " is now ") {
			t.Errorf("corex %.80q: exit %d %+v, next %s, want exit 2 and the next step %s", c.args, code, env.Error, nextOf(env.Error.NextAction), c.next)
		}
	}
	if code, env := machine(t, "skill", "show", "desk"); code != 4 || env.Error == nil || nextOf(env.Error.NextAction) != "corex skill show project --text" {
		t.Errorf("the old topic: exit %d %+v", code, env.Error)
	}
	file := filepath.Join(t.TempDir(), "in.json")
	if err := os.WriteFile(file, []byte(`{"cwd":".","asked":"x","no_desk":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, env := machine(t, "epic", "open", "login", "--input", "@"+file); code != 2 || env.Error == nil || env.Error.Message != `--input "no_desk" is now "no_project"` || !strings.Contains(env.Error.Hint, "with the key \"no_project\"") {
		t.Errorf("the old key in a file: exit %d %+v", code, env.Error)
	}
	if r := invoke(t, "", "desk", "list", "--text"); r.code != 2 || !strings.Contains(r.stderr, `"desk" is now "project"`) || !strings.Contains(r.stderr, "corex project list --text") {
		t.Errorf("for a person: exit %d %q", r.code, r.stderr)
	}
	// A value that is an old word is the caller's own.
	if code, env := machine(t, "epic", "list", "--hub", "desk"); env.Error != nil && strings.Contains(env.Error.Message, " is now ") {
		t.Errorf("a value taken for a flag: exit %d %+v", code, env.Error)
	}
}

func nextOf(next *string) string {
	if next == nil {
		return ""
	}
	return *next
}

// renamedLong is a message body that no next step repeats.
const renamedLong = 2 << 10

// Nothing corex says calls a project a desk: not the commands, the guide, the
// briefings, or any text in the code, but for the names of the records on the
// disk, which processes of v1.12.0 share, and the words refused above.
func TestNothingSaysDesk(t *testing.T) {
	desktop := regexp.MustCompile(`(?i)desktops?`)
	says := func(s string) bool { return strings.Contains(strings.ToLower(desktop.ReplaceAllString(s, "")), "desk") }
	schema, err := json.Marshal(registry().Schema())
	if err != nil {
		t.Fatal(err)
	}
	if says(string(schema)) {
		t.Error("corex schema says desk")
	}
	for _, name := range guide.Names() {
		if topic, _ := guide.Find(name); says(topic.Markdown) {
			t.Errorf("the guide's topic %s says desk", name)
		}
	}
	lib := crew.Builtin()
	entries, err := lib.List()
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		for _, r := range e.Roles {
			if p, _, _ := lib.Role(e.Crew, r); says(p.Text) {
				t.Errorf("the briefing of %s says desk", r)
			}
		}
	}
	records := []string{`"desks"`, `"desk-keep"`, "`json:\"desk\"`", "`json:\"desk,omitempty\"`", "`json:\"desk,omitzero\"`", "`json:\"from_desk,omitempty\"`", "`json:\"holds_desk,omitempty\"`"}
	for _, root := range []string{"../../internal", "."} {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			src, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			var s scanner.Scanner
			fset := token.NewFileSet()
			s.Init(fset.AddFile(path, -1, len(src)), src, nil, 0)
			old := false // inside the table of old words
			for {
				pos, tok, lit := s.Scan()
				if tok == token.EOF {
					return nil
				}
				old = tok == token.IDENT && lit == "renamed" || old && tok != token.RBRACE
				if tok == token.STRING && !old && says(lit) && !slices.Contains(records, lit) {
					t.Errorf("%s says %s", fset.Position(pos), out.Visible(lit))
				}
			}
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
