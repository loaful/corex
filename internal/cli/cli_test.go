package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/out"
)

func file(t *testing.T, text string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "f.md")
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// command is a small declaration exercising each value form: a body, a
// handle, a repeatable artifact, and --input.
func command() *Command {
	return &Command{Path: []string{"t"}, Input: true,
		Args: []Arg{{Name: "report", Value: Value{Kind: KindBody}}},
		Flags: []Flag{
			{Name: "body", Value: Value{Kind: KindBody}},
			{Name: "to", Value: Value{Kind: KindHandle}},
			{Name: "artifact", Repeat: true, Value: Value{Kind: KindArtifact}},
			{Name: "limit", Value: Value{Kind: KindInt, Min: 1, Max: 5}},
			{Name: "input", Value: Value{Kind: KindInput}},
		}}
}

// A body given as @FILE is checked as a path before any read, and read
// whole afterwards: what reaches the command is the file's text, never its
// path. - reads stdin, and inline text is itself.
func TestBodyAtFileReadsTheFile(t *testing.T) {
	p := file(t, "CONTENTS\n")
	in, err := command().parse([]string{"@" + p, "--body", "@" + p})
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{in.Arg("report"), in.Str("body")} {
		got, err := ReadBody(v, nil)
		if err != nil || got != "CONTENTS\n" {
			t.Errorf("ReadBody(%q) = %q, %v; want the file's text", v, got, err)
		}
	}
	if got, err := ReadBody("-", strings.NewReader("from stdin")); err != nil || got != "from stdin" {
		t.Errorf("- = %q, %v", got, err)
	}
	if got, err := ReadBody("inline", nil); err != nil || got != "inline" {
		t.Errorf("inline = %q, %v", got, err)
	}
	if _, err := command().parse([]string{"--body", "@" + p + ".missing"}); err == nil {
		t.Error("a missing @FILE passed validation")
	}
	bad := file(t, "a\x1b[31mb")
	in, err = command().parse([]string{"--body", "@" + bad})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ReadBody(in.Str("body"), nil); err == nil {
		t.Error("an ANSI escape read from @FILE was accepted")
	}
}

// --input is one JSON object whose keys are the command's args and flags:
// @FILE, -, or inline. Its values meet the same checks as flags; an unknown
// key, a key also on the command line, or a second object is usage.
func TestInputMergesLikeFlags(t *testing.T) {
	c := command()
	merge := func(raw string, args ...string) (Input, error) {
		in, err := c.parse(append(args, "--input", raw))
		if err != nil {
			return in, err
		}
		b, err := readInput(in.Str("input"), strings.NewReader(raw))
		if err != nil {
			return in, err
		}
		return c.mergeInput(in, b)
	}
	in, err := merge(`{"to":"claude-02","body":"hi","limit":3,"artifact":["a.md=@` + file(t, "x") + `"]}`)
	if err != nil || in.Str("to") != "claude-02" || in.Str("body") != "hi" || in.Int("limit") != 3 || len(in.All("artifact")) != 1 {
		t.Fatalf("inline: %+v %v", in, err)
	}
	p := file(t, `{"to":"codex-01"}`)
	if in, err := merge("@" + p); err != nil || in.Str("to") != "codex-01" {
		t.Fatalf("@FILE: %+v %v", in, err)
	}
	in, err = c.parse([]string{"--input", "-"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := readInput(in.Str("input"), strings.NewReader(`{"to":"agy-03"}`))
	if in, err = c.mergeInput(in, b); err != nil || in.Str("to") != "agy-03" {
		t.Fatalf("stdin: %+v %v", in, err)
	}
	for raw, code := range map[string]fault.Code{
		`{"nope":1}`:            fault.Usage,
		`{"to":"a"} {"to":"b"}`: fault.Usage,
		`{"to":"../x"}`:         fault.InvalidInput,
		`{"limit":9}`:           fault.InvalidInput,
		`{"input":"{}"}`:        fault.Usage,
		`[1]`:                   fault.InvalidInput,
	} {
		if _, err := merge(raw); err == nil {
			t.Errorf("%s was merged", raw)
		} else if f, ok := fault.As(err); !ok || f.Code != code {
			t.Errorf("%s: %v, want %s", raw, err, code)
		}
	}
	if _, err := merge(`{"to":"codex-01"}`, "--to", "claude-02"); err == nil {
		t.Error("a key given on the command line and in --input was merged")
	}
}

// Durations take a Go duration or bare seconds, positive and at most a day.
func TestParseDuration(t *testing.T) {
	for in, want := range map[string]time.Duration{"60": time.Minute, "90s": 90 * time.Second, "2m": 2 * time.Minute, "1.5": 1500 * time.Millisecond} {
		if d, err := ParseDuration(in); err != nil || d != want {
			t.Errorf("%q = %v, %v; want %v", in, d, err, want)
		}
	}
	for _, in := range []string{"", "abc", "-5", "0", "-1s", "25h"} {
		if d, err := ParseDuration(in); err == nil {
			t.Errorf("%q accepted as %v", in, d)
		}
	}
	if d, err := ParseDurationBounded("168h", 720*time.Hour); err != nil || d != 168*time.Hour {
		t.Errorf("ParseDurationBounded(168h, 720h) = %v, %v", d, err)
	}
	if _, err := ParseDurationBounded("721h", 720*time.Hour); err == nil {
		t.Error("ParseDurationBounded accepted 721h over 720h cap")
	}
}

// A list's snippet is one clean line of at most n runes: control, ANSI,
// bidi, and zero-width characters gone, whitespace folded.
func TestSnippet(t *testing.T) {
	for in, want := range map[string]string{
		"hello\n\nworld":                 "hello world",
		"a\x1b[31mred\x1b[0m b":          "ared b",
		"x‮evil​!":                       "xevil!",
		"a\u200eb\u200fc\u061cd":         "abcd",
		strings.Repeat("é", 300):         strings.Repeat("é", 200),
		"  lead\ttab ":                   "lead tab",
		"bell\x07 and \x1b]0;title\x07x": "bell and x",
	} {
		if got := Snippet(in, 200); got != want {
			t.Errorf("Snippet(%q) = %q, want %q", in, got, want)
		}
	}
}

// A page is --limit items from the cursor's offset, says whether more
// remain, and its cursor works only for the listing it came from.
func TestPageAndCursor(t *testing.T) {
	c := &Command{Path: []string{"t"}, Flags: []Flag{{Name: "limit", Value: Value{Kind: KindInt, Min: 1, Max: 100}}, {Name: "cursor", Value: Value{Kind: KindCursor}}}}
	items := []int{1, 2, 3, 4, 5}
	in, _ := c.parse([]string{"--limit", "2"})
	p, err := Page(items, in, "a")
	if err != nil || len(p.Items) != 2 || p.Total != 5 || !p.Truncated || p.NextCursor == "" {
		t.Fatalf("page 1: %+v %v", p, err)
	}
	in, _ = c.parse([]string{"--limit", "2", "--cursor", p.NextCursor})
	if p2, err := Page(items, in, "a"); err != nil || p2.Items[0] != 3 {
		t.Fatalf("page 2: %+v %v", p2, err)
	}
	if _, err := Page(items, in, "b"); err == nil {
		t.Error("a cursor of listing a paged listing b")
	}
	in, _ = c.parse(nil)
	if p, err := Page([]int(nil), in, "a"); err != nil || p.Items == nil || p.Total != 0 || p.Truncated {
		t.Errorf("empty: %+v %v", p, err)
	}
}

// --fields keeps the named fields of data or of each item; a field no item
// has is invalid_input only when the caller named it.
func TestProject(t *testing.T) {
	data := List[map[string]any]{Items: []map[string]any{{"a": 1, "b": 2}}, Total: 1}
	got, err := Project(data, []string{"a"}, true)
	var buf bytes.Buffer
	if err != nil || !strings.Contains(sprint(&buf, got), `"items":[{"a":1}]`) {
		t.Fatalf("items: %s %v", buf.String(), err)
	}
	if _, err := Project(data, []string{"zz"}, true); err == nil {
		t.Error("an unknown field the caller named was dropped silently")
	}
	if _, err := Project(data, []string{"zz"}, false); err != nil {
		t.Errorf("a default projection failed: %v", err)
	}
	if got, err := Project(map[string]any{"x": 1, "y": 2}, []string{"y"}, true); err != nil || sprint(&buf, got) != `{"y":2}` {
		t.Errorf("object: %v %v", got, err)
	}
	type item struct {
		ID   string `json:"id"`
		Note string `json:"note,omitempty"`
	}
	list := List[item]{Items: []item{{ID: "1"}}, Total: 1}
	if _, err := Project(list, []string{"id", "note"}, true); err != nil {
		t.Errorf("declared omitempty field on list item rejected: %v", err)
	}
	if _, err := Project(list, []string{"id", "nope"}, true); err == nil {
		t.Error("undeclared field on list item accepted")
	}
}

func TestInputJSONObjectAndSnakeCaseFlag(t *testing.T) {
	c := &Command{Path: []string{"t"}, Input: true,
		Flags: []Flag{
			{Name: "progress", Value: Value{Kind: KindJSON}},
			{Name: "clear-progress", Value: Value{Kind: KindBool}},
			{Name: "input", Value: Value{Kind: KindInput}},
		}}
	merge := func(raw string, args ...string) (Input, error) {
		in, err := c.parse(append(args, "--input", raw))
		if err != nil {
			return in, err
		}
		b, err := readInput(in.Str("input"), strings.NewReader(raw))
		if err != nil {
			return in, err
		}
		return c.mergeInput(in, b)
	}
	in, err := merge(`{"progress":{"plan_complete":true,"slices":[]}}`)
	if err != nil || in.Str("progress") != `{"plan_complete":true,"slices":[]}` {
		t.Fatalf("json object in --input: %+v %v", in, err)
	}
	in, err = merge(`{"clear_progress":true}`)
	if err != nil || !in.Bool("clear-progress") {
		t.Fatalf("snake_case bool flag in --input: %+v %v", in, err)
	}
	if _, err := merge(`{"clear_progress":true,"clear-progress":false}`); err == nil {
		t.Error("duplicate snake/kebab flag in --input accepted")
	}
	if _, err := merge(`{"clear_progress":true}`, "--clear-progress"); err == nil {
		t.Error("flag on CLI and snake_case in --input accepted")
	}
	if _, err := merge(`{"progress":null}`); err == nil {
		t.Error("null progress in --input accepted")
	}
	if _, err := merge(`{"clear_progress":null}`); err == nil {
		t.Error("null clear_progress in --input accepted")
	}
	if _, err := ReadJSON("-", strings.NewReader("   ")); err == nil {
		t.Error("empty stdin accepted by ReadJSON")
	}
	p := file(t, `{"plan_complete":false,"slices":[]}`)
	if b, err := ReadJSON("@"+p, nil); err != nil || string(b) != `{"plan_complete":false,"slices":[]}` {
		t.Fatalf("ReadJSON @file: %q %v", b, err)
	}
}

func sprint(b *bytes.Buffer, v any) string {
	b.Reset()
	s, _ := marshalCompact(v)
	b.WriteString(s)
	return s
}

func marshalCompact(v any) (string, error) {
	b, err := json.Marshal(v)
	return string(b), err
}

// A command a signal cancelled answers with the signal's code, whatever it
// returned while it cleaned up; a stream that already wrote frames prints
// nothing more and exits with the signal's status.
func TestSignalledCommandAnswersWithTheSignal(t *testing.T) {
	for _, c := range []struct {
		code   fault.Code
		exit   int
		stream bool
	}{{fault.Terminated, 143, false}, {fault.Interrupted, 130, false}, {fault.Terminated, 143, true}} {
		cmd := &Command{Path: []string{"wait"}, Tier: TierRead, Examples: []string{"a", "b"}, Stream: c.stream,
			Run: func(ctx *Ctx, in Input) (Result, error) {
				<-ctx.Done()
				// What a command returns as it cleans up: here a finite failure.
				return Result{Streamed: c.stream}, fault.New(fault.NotAdopted, "gave up")
			}}
		r := &Registry{Commands: []*Command{cmd}}
		if err := r.Finish(); err != nil {
			t.Fatal(err)
		}
		var o, e bytes.Buffer
		ctx, cancel := context.WithCancelCause(context.Background())
		cancel(fault.New(c.code, "signal"))
		p := out.Printer{Streams: out.Streams{Stdout: &o, Stderr: &e}, Mode: out.Machine}
		code := r.Execute(&Ctx{Context: ctx, Getenv: func(string) string { return "" }, Out: p}, []string{"wait"})
		if code != c.exit || e.Len() != 0 {
			t.Errorf("%s stream=%v: exit %d stderr %q", c.code, c.stream, code, e.String())
		}
		switch {
		case c.stream && o.Len() != 0:
			t.Errorf("a stream printed after its signal: %q", o.String())
		case !c.stream && !strings.Contains(o.String(), `"code":"`+string(c.code)+`"`):
			t.Errorf("%s: envelope %q", c.code, o.String())
		}
	}
}

// --json, --text, and --help are global only where a flag stands: as the
// value of a flag that takes one, or after --, they are that value.
func TestGlobalsAreNotFlagValues(t *testing.T) {
	r := &Registry{
		Groups: []Group{{Path: []string{"mail"}, Summary: "mail commands"}},
		Commands: []*Command{{Path: []string{"mail", "send"}, Tier: TierRead, Examples: []string{"a", "b"},
			Flags: []Flag{{Name: "body", Value: Value{Kind: KindBody}}, {Name: "to", Value: Value{Kind: KindHandle}}, {Name: "dry-run", Value: Value{Kind: KindBool}}},
			Run:   func(*Ctx, Input) (Result, error) { return Result{}, nil }}},
	}
	if err := r.Finish(); err != nil {
		t.Fatal(err)
	}
	for args, want := range map[string]Globals{
		"mail send --body --help":           {},
		"mail send --body --text --to x":    {},
		"mail send --to x --body=--json":    {},
		"mail send --dry-run --help":        {Help: true},
		"mail send --to x --json":           {JSON: true},
		"mail send --to x -- --text":        {},
		"nonesuch --help":                   {Help: true},
		"mail send --body x --text --to -h": {Text: true},
	} {
		if got := r.ScanGlobals(strings.Fields(args)); got != want {
			t.Errorf("%q: %+v, want %+v", args, got, want)
		}
	}
}

// When FieldModel is declared, CLI --fields is validated inside parse/check
// before OperatorGate runs, while valid --fields still hits the
// guard and --input fields is still validated before Run.
func TestAllowedFieldsCheckedBeforeGuard(t *testing.T) {
	type model struct {
		ID   string `json:"id"`
		Note string `json:"note,omitempty"`
	}
	guardCalls, runCalls := 0, 0
	cmd := &Command{
		Path:       []string{"demo", "show"},
		Tier:       TierRead,
		Guard:      GuardOperatorOrSelf,
		Input:      true,
		Fields:     true,
		FieldModel: model{},
		Examples:   []string{"a", "b"},
		Run: func(*Ctx, Input) (Result, error) {
			runCalls++
			return Result{Data: model{ID: "1"}}, nil
		},
	}
	r := &Registry{
		Groups:   []Group{{Path: []string{"demo"}, Summary: "demo commands"}},
		Commands: []*Command{cmd},
		OperatorGate: func(func(string) string, core.SelfReads) error {
			guardCalls++
			return fault.New(fault.GuardDenied, "denied")
		},
	}
	if err := r.Finish(); err != nil {
		t.Fatal(err)
	}
	exec := func(args ...string) (int, string) {
		var o, e bytes.Buffer
		p := out.Printer{Streams: out.Streams{Stdout: &o, Stderr: &e}, Mode: out.Machine}
		code := r.Execute(&Ctx{Context: context.Background(), Getenv: func(string) string { return "" }, Out: p}, args)
		return code, o.String()
	}

	// Unknown CLI --fields is rejected before OperatorGate runs.
	if code, body := exec("demo", "show", "--fields", "id,bogus"); code != 2 || !strings.Contains(body, `"code":"invalid_input"`) || guardCalls != 0 || runCalls != 0 {
		t.Fatalf("bad CLI --fields: code=%d guardCalls=%d runCalls=%d body=%s", code, guardCalls, runCalls, body)
	}

	// Valid CLI --fields reaches OperatorGate and is denied before Run.
	if code, body := exec("demo", "show", "--fields", "id,note"); code != 6 || !strings.Contains(body, `"code":"guard_denied"`) || guardCalls != 1 || runCalls != 0 {
		t.Fatalf("valid CLI --fields: code=%d guardCalls=%d runCalls=%d body=%s", code, guardCalls, runCalls, body)
	}

	// Unknown --fields supplied via --input is rejected after mergeInput, before Run.
	r.OperatorGate = func(func(string) string, core.SelfReads) error { return nil }
	if code, body := exec("demo", "show", "--input", `{"fields":"id,bogus"}`); code != 2 || !strings.Contains(body, `"code":"invalid_input"`) || runCalls != 0 {
		t.Fatalf("bad --input fields: code=%d runCalls=%d body=%s", code, runCalls, body)
	}
}

func TestRegistryFinishValidatesGroups(t *testing.T) {
	noop := func(*Ctx, Input) (Result, error) { return Result{}, nil }
	cmd := func(path ...string) *Command {
		return &Command{Path: path, Tier: TierRead, Examples: []string{"a", "b"}, Run: noop}
	}

	// Missing intermediate group prefix fails.
	r := &Registry{
		Groups:   []Group{{Path: []string{"epic"}, Summary: "Epics"}},
		Commands: []*Command{cmd("epic", "amend"), cmd("epic", "amend", "list")},
	}
	if err := r.Finish(); err == nil || !strings.Contains(err.Error(), `missing group declaration for "epic amend"`) {
		t.Fatalf("missing group prefix: got %v, want missing group declaration", err)
	}

	// Declared group with empty or whitespace summary fails.
	r = &Registry{
		Groups: []Group{
			{Path: []string{"epic"}, Summary: "Epics"},
			{Path: []string{"epic", "amend"}, Summary: "   "},
		},
		Commands: []*Command{cmd("epic", "amend"), cmd("epic", "amend", "list")},
	}
	if err := r.Finish(); err == nil || !strings.Contains(err.Error(), `empty summary`) {
		t.Fatalf("empty group summary: got %v, want empty summary error", err)
	}

	// Duplicate group fails.
	r = &Registry{
		Groups: []Group{
			{Path: []string{"epic"}, Summary: "Epics"},
			{Path: []string{"epic"}, Summary: "Duplicate"},
		},
		Commands: []*Command{cmd("epic", "list")},
	}
	if err := r.Finish(); err == nil || !strings.Contains(err.Error(), `duplicate group`) {
		t.Fatalf("duplicate group: got %v, want duplicate group error", err)
	}

	// All prefixes declared with non-empty summaries succeeds.
	r = &Registry{
		Groups: []Group{
			{Path: []string{"epic"}, Summary: "Epics"},
			{Path: []string{"epic", "amend"}, Summary: "Grant amendments"},
		},
		Commands: []*Command{cmd("epic", "amend"), cmd("epic", "amend", "list")},
	}
	if err := r.Finish(); err != nil {
		t.Fatalf("valid multi-level groups failed: %v", err)
	}
}

func TestCommandHelpSubcommandsFlagsAndBareParent(t *testing.T) {
	noop := func(*Ctx, Input) (Result, error) { return Result{}, nil }
	r := &Registry{
		Groups: []Group{
			{Path: []string{"epic"}, Summary: "Epics"},
			{Path: []string{"epic", "amend"}, Summary: "Grant amendments"},
		},
		Commands: []*Command{
			{
				Path:     []string{"epic", "amend"},
				Summary:  "propose an amendment",
				Args:     []Arg{{Name: "session", Required: true, Value: Value{Kind: KindSessionID}, Help: "the Epic"}},
				Flags:    []Flag{{Name: "op-id", Required: true, Value: Value{Kind: KindOpID}, Help: "operation id"}, {Name: "hub", Value: Value{Kind: KindDir}, Help: "hub dir"}},
				Tier:     TierUndoable,
				Examples: []string{"a", "b"},
				Run:      noop,
			},
			{
				Path:     []string{"epic", "amend", "list"},
				Summary:  "list amendments",
				Tier:     TierRead,
				Examples: []string{"a", "b"},
				Run:      noop,
			},
			{
				Path:     []string{"epic", "amend", "approve"},
				Summary:  "approve an amendment",
				Tier:     TierOutward,
				Examples: []string{"a", "b"},
				Run:      noop,
			},
			{
				Path:     []string{"version"},
				Summary:  "print version",
				Tier:     TierRead,
				Examples: []string{"a", "b"},
				Run:      noop,
			},
		},
	}
	if err := r.Finish(); err != nil {
		t.Fatal(err)
	}

	// Parent command help renders Subcommands, populates Help.Commands, aligns flags, and marks required flags.
	amendHelp := r.commandHelp(r.Find("epic", "amend"))
	if len(amendHelp.Commands) != 2 || amendHelp.Commands[0].Name != "epic amend list" || amendHelp.Commands[1].Name != "epic amend approve" {
		t.Fatalf("amendHelp.Commands = %+v", amendHelp.Commands)
	}
	for _, want := range []string{
		"\nSubcommands:\n",
		"  list     list amendments\n",
		"  approve  approve an amendment\n",
		"\nFlags:\n",
		"  --op-id          (op_id) operation id (required)\n",
		"  --hub            (dir) hub dir\n",
		"  --json | --text  output mode (default: text on a terminal, JSON otherwise)\n",
	} {
		if !strings.Contains(amendHelp.Text, want) {
			t.Errorf("amendHelp.Text missing %q:\n%s", want, amendHelp.Text)
		}
	}

	// Zero-flag leaf command still prints Flags: heading and omits commands in JSON.
	verHelp := r.commandHelp(r.Find("version"))
	if len(verHelp.Commands) != 0 {
		t.Fatalf("leaf command populated Commands: %+v", verHelp.Commands)
	}
	raw, err := json.Marshal(verHelp)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"commands"`) {
		t.Errorf("leaf command Help JSON should omit commands: %s", raw)
	}
	if !strings.Contains(verHelp.Text, "\nFlags:\n  --json | --text  output mode") {
		t.Errorf("zero-flag command missing Flags heading:\n%s", verHelp.Text)
	}

	// Bare invocation of parent command reports subcommands and signature; non-bare keeps normal parse error.
	exec := func(args ...string) (int, string) {
		var o, e bytes.Buffer
		p := out.Printer{Streams: out.Streams{Stdout: &o, Stderr: &e}, Mode: out.Machine}
		code := r.Execute(&Ctx{Context: context.Background(), Getenv: func(string) string { return "" }, Out: p}, args)
		return code, o.String()
	}
	code, body := exec("epic", "amend")
	var env struct {
		Error *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(body), &env); err != nil {
		t.Fatalf("decode bare epic amend: %v (%s)", err, body)
	}
	if code != 2 || env.Error == nil || env.Error.Code != "usage" || !strings.Contains(env.Error.Message, "list, approve") || !strings.Contains(env.Error.Message, "corex epic amend <session>") {
		t.Errorf("bare epic amend: code=%d err=%+v", code, env.Error)
	}
	code, body = exec("epic", "amend", "session:01a1eac4-f222-7d79-9291-9a8a86d39ec3")
	if code != 2 || !strings.Contains(body, "--op-id is required") {
		t.Errorf("non-bare epic amend: code=%d body=%s", code, body)
	}
}

// A flag answers to its aliases as to its name, on the command line and in
// --input, never both at once; Finish refuses aliases that collide.
func TestFlagAliasesAndFinishGuardrails(t *testing.T) {
	sid := "session:01a1eac4-f222-7d79-9291-9a8a86d39ec3"
	cmd := &Command{
		Path:  []string{"demo", "list"},
		Tier:  TierRead,
		Input: true,
		Args:  []Arg{{Name: "seq", Value: Value{Kind: KindInt, Min: 1, Max: 100}}},
		Flags: []Flag{
			{Name: "session", Aliases: []string{"epic"}, Value: Value{Kind: KindSessionID}, Help: "filter by session"},
		},
		Examples: []string{"corex demo list", "corex demo list --session " + sid},
		Run:      func(*Ctx, Input) (Result, error) { return Result{}, nil },
	}
	r := &Registry{
		Groups:   []Group{{Path: []string{"demo"}, Summary: "demo commands"}},
		Commands: []*Command{cmd},
	}
	if err := r.Finish(); err != nil {
		t.Fatalf("Finish: %v", err)
	}

	// Canonical and alias both populate in.Str("session").
	inCanon, err := cmd.parse([]string{"--session", sid})
	if err != nil || inCanon.Str("session") != sid {
		t.Fatalf("canonical flag: %+v %v", inCanon, err)
	}
	inAlias, err := cmd.parse([]string{"--epic", sid})
	if err != nil || inAlias.Str("session") != sid {
		t.Fatalf("alias flag: %+v %v", inAlias, err)
	}
	// Passing both canonical and alias on the CLI is a usage error.
	if _, err := cmd.parse([]string{"--session", sid, "--epic", sid}); err == nil {
		t.Error("passing both --session and --epic on CLI was accepted")
	} else if f, ok := fault.As(err); !ok || f.Code != fault.Usage {
		t.Errorf("both --session and --epic: got %v, want usage", err)
	}
	// ScanGlobals recognizes aliased value flags so --epic --help is not --help.
	if g := r.ScanGlobals([]string{"demo", "list", "--epic", "--help"}); g.Help {
		t.Errorf("ScanGlobals treated aliased flag value --help as global: %+v", g)
	}

	// mergeInput accepts alias, accepts KindInt positional arg, and rejects canonical+alias duplicates.
	merge := func(raw string, args ...string) (Input, error) {
		in, err := cmd.parse(append(args, "--input", raw))
		if err != nil {
			return in, err
		}
		return cmd.mergeInput(in, []byte(raw))
	}
	if in, err := merge(`{"epic":"` + sid + `","seq":42}`); err != nil || in.Str("session") != sid || in.Arg("seq") != "42" {
		t.Fatalf("mergeInput alias + int arg: %+v %v", in, err)
	}
	if _, err := merge(`{"session":"` + sid + `","epic":"` + sid + `"}`); err == nil {
		t.Error("mergeInput accepted both canonical flag and alias in same JSON object")
	} else if f, ok := fault.As(err); !ok || f.Code != fault.Usage {
		t.Errorf("canonical+alias JSON: got %v, want usage", err)
	}
	if _, err := merge(`{"session":"`+sid+`"}`, "--epic", sid); err == nil {
		t.Error("mergeInput accepted alias on CLI and canonical flag in --input")
	} else if f, ok := fault.As(err); !ok || f.Code != fault.Usage {
		t.Errorf("CLI alias + JSON canonical: got %v, want usage", err)
	}
	if _, err := merge(`{"seq":null}`); err == nil {
		t.Error("mergeInput accepted null for KindInt positional arg")
	}

	// Help text names each alias.
	if h := r.commandHelp(cmd); !strings.Contains(h.Text, "(alias: --epic)") {
		t.Errorf("commandHelp missing alias note:\n%s", h.Text)
	}

	// Registry.Finish rejects duplicate, colliding, reserved, and empty aliases.
	badSpecs := []struct {
		name  string
		flags []Flag
	}{
		{"duplicate alias on same flag", []Flag{{Name: "session", Aliases: []string{"epic", "epic"}, Value: Value{Kind: KindSessionID}}}},
		{"alias equals own name", []Flag{{Name: "session", Aliases: []string{"session"}, Value: Value{Kind: KindSessionID}}}},
		{"alias collides with another flag", []Flag{{Name: "session", Aliases: []string{"hub"}, Value: Value{Kind: KindSessionID}}, {Name: "hub", Value: Value{Kind: KindDir}}}},
		{"reserved alias", []Flag{{Name: "session", Aliases: []string{"help"}, Value: Value{Kind: KindSessionID}}}},
		{"empty alias", []Flag{{Name: "session", Aliases: []string{""}, Value: Value{Kind: KindSessionID}}}},
	}
	for _, tc := range badSpecs {
		bad := &Registry{
			Groups: []Group{{Path: []string{"bad"}, Summary: "bad commands"}},
			Commands: []*Command{{
				Path:     []string{"bad", "cmd"},
				Tier:     TierRead,
				Flags:    tc.flags,
				Examples: []string{"a", "b"},
				Run:      func(*Ctx, Input) (Result, error) { return Result{}, nil },
			}},
		}
		if err := bad.Finish(); err == nil {
			t.Errorf("Finish accepted %s", tc.name)
		}
	}
}

// A guard that admits an Epic's own agents admits them to read their Epic, so
// Finish keeps it on commands that only read; the Operator's own guard takes
// a read and a write alike.
func TestSelfReadGuardsKeepReadsOnly(t *testing.T) {
	finish := func(g Guard, tier Tier, mutating bool) error {
		c := &Command{Path: []string{"demo", "run"}, Tier: tier, Mutating: mutating, DryRun: mutating, Guard: g, Examples: []string{"a", "b"},
			Run: func(*Ctx, Input) (Result, error) { return Result{}, nil }}
		return (&Registry{Groups: []Group{{Path: []string{"demo"}, Summary: "demo commands"}}, Commands: []*Command{c}}).Finish()
	}
	for _, g := range []Guard{GuardOperatorOrSelf, GuardOperatorOrMember} {
		if err := finish(g, TierRead, false); err != nil {
			t.Errorf("%s on a read: %v", g, err)
		}
		for _, tier := range []Tier{TierRead, TierUndoable, TierOutward, TierLaunch} {
			if err := finish(g, tier, true); err == nil {
				t.Errorf("%s was taken on a mutating %s command", g, tier)
			}
		}
		if err := finish(g, TierOutward, false); err == nil {
			t.Errorf("%s was taken on an outward command", g)
		}
	}
	for _, c := range []struct {
		tier     Tier
		mutating bool
	}{{TierRead, false}, {TierOutward, true}} {
		if err := finish(GuardOperator, c.tier, c.mutating); err != nil {
			t.Errorf("the Operator guard on a %s command: %v", c.tier, err)
		}
	}
}

// A path flag may take a word in place of a path: it stays as it is, and the
// folder of that name is ./<word>.
func TestAPathMayBeAWordInstead(t *testing.T) {
	v := Value{Kind: KindPath, Enum: []string{"none"}}
	if got, err := v.check("none"); err != nil || got != "none" {
		t.Fatalf("none is %q, %v", got, err)
	}
	if got, err := v.check("./none"); err != nil || !filepath.IsAbs(got) {
		t.Fatalf("./none is %q, %v", got, err)
	}
	if got, err := (Value{Kind: KindPath}).check("none"); err != nil || !filepath.IsAbs(got) {
		t.Fatalf("with no such word, none is %q, %v", got, err)
	}
}
