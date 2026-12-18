package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/loaful/corex/internal/out"
)

func listRegistry(t *testing.T, cmds ...*Command) *Registry {
	t.Helper()
	r := &Registry{Groups: []Group{{Path: []string{"x"}, Summary: "x"}}, Commands: cmds}
	if err := r.Finish(); err != nil {
		t.Fatal(err)
	}
	return r
}

func runIn(r *Registry, mode out.Mode, args ...string) (int, string) {
	var o, e bytes.Buffer
	p := out.Printer{Streams: out.Streams{Stdout: &o, Stderr: &e}, Mode: mode}
	code := r.Execute(&Ctx{Context: context.Background(), Getenv: func(string) string { return "" }, Out: p}, args)
	return code, o.String() + e.String()
}

// A list's HumanFields are its text columns without --fields; its JSON
// keeps every field, and --fields picks the text columns as it picks the
// JSON.
func TestHumanFieldsShapeTextOnly(t *testing.T) {
	rows := []map[string]any{{"id": "m-1", "path": "/very/long/path/to/m-1.md", "subject": "hello"}, {"id": "m-2", "path": "/p2", "subject": "again"}}
	r := listRegistry(t, &Command{
		Path: []string{"x", "list"}, Summary: "list", Tier: TierRead, List: true, Examples: []string{"a", "b"},
		HumanFields: []string{"subject", "id"},
		Run: func(c *Ctx, in Input) (Result, error) {
			page, err := Page(rows, in, "x")
			return Result{Data: page}, err
		},
	})
	code, text := runIn(r, out.Human, "x", "list")
	if code != 0 || !strings.HasPrefix(text, "SUBJECT  ID\nhello    m-1\n") || strings.Contains(text, "path") || strings.Contains(text, "/very/long") {
		t.Errorf("text columns: exit %d\n%s", code, text)
	}
	code, raw := runIn(r, out.Machine, "x", "list")
	var env struct {
		Data struct{ Items []map[string]any } `json:"data"`
	}
	if code != 0 || json.Unmarshal([]byte(raw), &env) != nil || len(env.Data.Items) != 2 || env.Data.Items[0]["path"] != "/very/long/path/to/m-1.md" {
		t.Errorf("the JSON lost a field: %s", raw)
	}
	if _, text := runIn(r, out.Human, "x", "list", "--fields", "path"); !strings.HasPrefix(text, "PATH\n/very/long/path/to/m-1.md\n") {
		t.Errorf("--fields path in text:\n%s", text)
	}
	if _, text := runIn(r, out.Human, "x", "list", "--limit", "1"); !strings.Contains(text, "\nShowing 1 of 2 items (truncated); next cursor: ") {
		t.Errorf("a truncated page has no footer:\n%s", text)
	}
}

// A list command that draws its own table gets the footer the generic
// renderer prints: the truncation note and the next cursor, after its rows.
func TestOwnListTextGetsTheFooter(t *testing.T) {
	type wrapped struct {
		List[string]
		Extra string `json:"extra"`
	}
	r := listRegistry(t, &Command{
		Path: []string{"x", "list"}, Summary: "list", Tier: TierRead, List: true, Examples: []string{"a", "b"},
		Run: func(c *Ctx, in Input) (Result, error) {
			page, err := Page([]string{"a", "b", "c"}, in, "x")
			data := wrapped{List: page, Extra: "e"}
			return Result{Data: data, Human: func(w io.Writer) error {
				_, err := io.WriteString(w, "ROWS "+strings.Join(data.Items, ",")+"\n")
				return err
			}}, err
		},
	})
	code, text := runIn(r, out.Human, "x", "list", "--limit", "2")
	if code != 0 || !strings.HasPrefix(text, "ROWS a,b\n\nShowing 2 of 3 items (truncated); next cursor: ") {
		t.Errorf("own table, truncated: exit %d\n%q", code, text)
	}
	if _, text := runIn(r, out.Human, "x", "list"); text != "ROWS a,b,c\n" {
		t.Errorf("own table, whole: %q", text)
	}
}

func TestHumanFieldsDeclaration(t *testing.T) {
	noop := func(*Ctx, Input) (Result, error) { return Result{}, nil }
	type item struct {
		ID string `json:"id"`
	}
	for name, c := range map[string]*Command{
		"not a list":  {Path: []string{"x", "show"}, Summary: "s", Tier: TierRead, Examples: []string{"a", "b"}, Run: noop, HumanFields: []string{"id"}},
		"no such one": {Path: []string{"x", "list"}, Summary: "s", Tier: TierRead, Examples: []string{"a", "b"}, Run: noop, List: true, FieldModel: List[item]{}, HumanFields: []string{"nope"}},
	} {
		r := &Registry{Groups: []Group{{Path: []string{"x"}, Summary: "x"}}, Commands: []*Command{c}}
		if err := r.Finish(); err == nil {
			t.Errorf("%s: Finish accepted HumanFields %v", name, c.HumanFields)
		}
	}
}
