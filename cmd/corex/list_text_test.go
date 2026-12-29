package main

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/app"
	"github.com/loaful/corex/internal/cli"
	"github.com/loaful/corex/internal/out"
	"github.com/loaful/corex/internal/store"
)

// declared is the registry's own declaration of the command at words, its
// handler replaced by run: what a person sees of the real columns, for data
// a test chooses.
func declared(t *testing.T, run func(*cli.Ctx, cli.Input) (cli.Result, error), words ...string) *cli.Registry {
	t.Helper()
	for _, c := range commands() {
		if slices.Equal(c.Path, words) {
			c.Run, c.Guard = run, cli.GuardNone
			r := &cli.Registry{Groups: groups(), Commands: []*cli.Command{c}}
			if err := r.Finish(); err != nil {
				t.Fatal(err)
			}
			return r
		}
	}
	t.Fatalf("no command %q", words)
	return nil
}

func runAs(r *cli.Registry, mode out.Mode, args ...string) (int, string) {
	var o, e bytes.Buffer
	p := out.Printer{Streams: out.Streams{Stdout: &o, Stderr: &e}, Mode: mode}
	code := r.Execute(&cli.Ctx{Context: context.Background(), Getenv: func(string) string { return "" }, Out: p}, args)
	return code, o.String() + e.String()
}

// mail list and mail dlq list print a few columns a person reads in text,
// never the 200-character snippet, a file path, or a failure's whole
// detail; their JSON keeps every field.
func TestMailListsTextColumns(t *testing.T) {
	for _, c := range []struct {
		words     []string
		item      map[string]any
		want      []string
		hidden    []string
		jsonField string
	}{
		{[]string{"mail", "list"},
			map[string]any{"id": "2026-11-17T18-41-43.284Z_pid65763_92afbd15", "from": "codex-02", "subject": "review S1", "thread": "p2p/claude-03__codex-02",
				"created": "2026-11-17T18:41:43Z", "box": "new", "kind": "review_response", "priority": "normal", "snippet": strings.Repeat("long body text ", 13)},
			[]string{"BOX", "CREATED", "FROM", "KIND", "SUBJECT", "ID", "review S1", "2026-11-17T18-41-43.284Z_pid65763_92afbd15"},
			[]string{"long body text", "p2p/claude-03__codex-02", "SNIPPET"}, "snippet"},
		// One long subject is cut in its cell; the id beside it stays whole.
		{[]string{"mail", "list"},
			map[string]any{"id": "2026-11-17T18-41-43.284Z_pid65763_92afbd15", "from": "codex-02", "subject": "review " + strings.Repeat("s", 1000),
				"created": "2026-11-17T18:41:43Z", "box": "new", "kind": "review_response"},
			[]string{"review sss", "s…", "2026-11-17T18-41-43.284Z_pid65763_92afbd15"},
			[]string{strings.Repeat("s", 60)}, "subject"},
		{[]string{"mail", "dlq", "list"},
			map[string]any{"id": "dlq_1797627044453057000_20426_0b9e8408656d", "original_id": "bad", "original_file": "bad.md", "failure_reason": "parse_error",
				"failure_detail": "missing frontmatter start", "failure_time": "2026-12-18T20:50:44Z", "retry_count": 0, "retry_state": "ready", "retry_pending": false,
				"retry_delivered": false, "box": "new", "path": "/Users/x/.agent-mail/agents/b/dlq/new/dlq_1797627044453057000_20426_0b9e8408656d.md"},
			[]string{"FAILURE_REASON", "parse_error", "RETRY_STATE", "dlq_1797627044453057000_20426_0b9e8408656d"},
			[]string{"/Users/x/.agent-mail", "missing frontmatter start", "RETRY_PENDING"}, "path"},
		// A detail of several lines the table leaves out keeps the table.
		{[]string{"mail", "dlq", "list"},
			map[string]any{"id": "dlq_1", "original_id": "bad", "failure_reason": "parse_error", "failure_detail": "line 1\nline 2",
				"failure_time": "2026-12-18T20:50:44Z", "retry_count": 0, "retry_state": "ready", "box": "new"},
			[]string{"FAILURE_REASON", "dlq_1  "},
			[]string{"id:", "line 1", "failure_reason:"}, "failure_detail"},
	} {
		r := declared(t, func(_ *cli.Ctx, in cli.Input) (cli.Result, error) {
			page, err := cli.Page([]map[string]any{c.item, c.item}, in, "t")
			return cli.Result{Data: page}, err
		}, c.words...)
		code, text := runAs(r, out.Human, append(c.words, "--limit", "1")...)
		if code != 0 {
			t.Fatalf("%q: exit %d %s", c.words, code, text)
		}
		for _, w := range c.want {
			if !strings.Contains(text, w) {
				t.Errorf("%q text lacks %q:\n%s", c.words, w, text)
			}
		}
		for _, h := range c.hidden {
			if strings.Contains(text, h) {
				t.Errorf("%q text shows %q:\n%s", c.words, h, text)
			}
		}
		if !strings.Contains(text, "Showing 1 of 2 items (truncated); next cursor: ") {
			t.Errorf("%q text has no footer:\n%s", c.words, text)
		}
		for _, line := range strings.Split(text, "\n") {
			if len(line) > 200 {
				t.Errorf("%q: a %d-character row:\n%s", c.words, len(line), line)
			}
		}
		_, raw := runAs(r, out.Machine, c.words...)
		if !strings.Contains(raw, `"`+c.jsonField+`":`) {
			t.Errorf("%q JSON lost %s: %s", c.words, c.jsonField, raw)
		}
	}
}

// epic list draws one line per Epic from its nested records, an agent's
// narrative cut to a clean line, then the worktrees not yet released, and
// the registry's footer under it.
func TestEpicListText(t *testing.T) {
	const slotPath = "/tmp/repository name  with  spaces/corex\x1b[2J"
	slotNextAction := "the slot still holds a lease for claude-03: once it is released, run git-slot -C '/tmp/repository name  with  spaces/corex' park 'epic/x-2' --json, then corex epic refresh"
	pct, seen := 50, 69
	at := time.Date(2026, 12, 18, 9, 30, 0, 0, time.UTC)
	epics := []app.CockpitEpic{
		{SessionID: "session:01a28ae0-9008-7fe3-b4a9-859619a0f489", Name: "corex-fix-31", Lifecycle: &app.ShownLifecycle{State: store.EpicHandBack},
			Progress:  &store.EpicProgress{TotalSlices: 4, DoneSlices: 2, Percent: &pct},
			HandBack:  &store.HandBack{Seq: 3, At: at, Body: "# Hand-back\n\nmany\nlines", Digest: strings.Repeat("ab", 32)},
			Narrative: &app.ViewNarrative{Text: "S1 in review\x1b[31m\nS2 implementing " + strings.Repeat("x", 200)}},
		{SessionID: "session:01a28acc-955d-7c31-bf31-44eaba648b0e", Name: "ticker-fix-45"},
		{SessionID: "session:01a28aa5-5ce3-739d-9657-299bc562cc6b"},
	}
	epics[0].Observed = &store.ObservedProgress{Percent: &seen, Slices: []store.ObservedSlice{{ID: "S3", Stage: store.StageReview, Reported: store.StageQueued}}}
	r := declared(t, func(_ *cli.Ctx, in cli.Input) (cli.Result, error) {
		page, err := cli.Page(epics, in, "t")
		data := epicPage{List: page, Hub: "/Users/x/me", Slots: []app.EpicSlot{
			{State: "kept", Branch: "epic/x-1", Path: "/w/slot-02", SessionID: "session:01a28acc-955d-7c31-bf31-44eaba648b0e", Next: "corex epic diff"},
			{State: "held", Branch: "epic/x-2", Path: slotPath, SessionID: "session:01a28acc-955d-7c31-bf31-44eaba648b0e", Next: slotNextAction},
		}}
		return cli.Result{Data: data, Human: data.text}, err
	}, "epic", "list")
	code, text := runAs(r, out.Human, "epic", "list", "--limit", "2")
	if code != 0 {
		t.Fatalf("exit %d %s", code, text)
	}
	for _, w := range []string{"NAME", "SESSION", "PROGRESS", "corex-fix-31", "hand_back", "2/4 (50%), corex sees 69%", "#3 ", "S1 in review", "ticker-fix-45",
		"Epic worktrees not yet released:", "epic/x-1", "hub: /Users/x/me", "Showing 2 of 3 items (truncated); next cursor: ",
		// A path and a next action print whole, spaces kept, controls escaped.
		"    path: /tmp/repository name  with  spaces/corex\\u001b[2J\n", "    next: " + slotNextAction + "\n"} {
		if !strings.Contains(text, w) {
			t.Errorf("text lacks %q:\n%s", w, text)
		}
	}
	for _, h := range []string{"\x1b", "many\nlines", "abababab", strings.Repeat("x", 70)} {
		if strings.Contains(text, h) {
			t.Errorf("text shows %q:\n%s", h, text)
		}
	}
	if _, raw := runAs(r, out.Machine, "epic", "list", "--fields", "name,hand_back"); !strings.Contains(raw, `"digest":"abab`) || !strings.Contains(raw, `"slots":[`) {
		t.Errorf("the JSON lost a field: %s", raw)
	}
	empty := declared(t, func(_ *cli.Ctx, in cli.Input) (cli.Result, error) {
		page, err := cli.Page([]app.CockpitEpic{}, in, "t")
		data := epicPage{List: page}
		return cli.Result{Data: data, Human: data.text}, err
	}, "epic", "list")
	if _, text := runAs(empty, out.Human, "epic", "list"); text != "No items.\n" {
		t.Errorf("no Epics: %q", text)
	}
}
