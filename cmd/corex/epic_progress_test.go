package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/app"
	"github.com/loaful/corex/internal/cli"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// epic progress is validated before any caller lookup or disk I/O: a report
// that says nothing it can record exits 2 with neither Rex nor amq asked nor
// the state directory made.
func TestEpicProgressIsValidatedFirst(t *testing.T) {
	isolate(t)
	marker := filepath.Join(t.TempDir(), "touched")
	stub := filepath.Join(t.TempDir(), "stub")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\ntouch "+marker+"\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COREX_REX", stub)
	t.Setenv("COREX_AMQ", stub)
	state := filepath.Join(t.TempDir(), "state-never-made")
	t.Setenv("COREX_HOME", state)
	check(t, []want{
		{[]string{"epic", "progress", "S1"}, 2, "invalid_input"},
		{[]string{"epic", "progress", "S1=wip"}, 2, "invalid_input"},
		{[]string{"epic", "progress", "S1=done", "S1=review"}, 2, "invalid_input"},
		{[]string{"epic", "progress", "S1=done:a\u202eb"}, 2, "invalid_input"},
		{[]string{"epic", "progress", "--branch", "x/s1"}, 2, "invalid_input"},
		{[]string{"epic", "progress", "--plan", "most"}, 2, "invalid_input"},
		{[]string{"epic", "progress", "S1=done", "--clear"}, 2, "usage"},
		// A branch among the Slices is one only behind --branch, and a stage that is misspelled is never one.
		{[]string{"epic", "progress", "S1=done", "S2=x/s2"}, 2, "invalid_input"},
		{[]string{"epic", "progress", "S2=implementng", "--branch", "S1=x/s1"}, 2, "invalid_input"},
		{[]string{"epic", "progress", "S2=implementng:Read a/b", "--branch", "S1=x/s1"}, 2, "invalid_input"},
		{[]string{"epic", "progress", "--input", `{"unknown":1}`}, 2, "usage"},
		{[]string{"mail", "send", "--to", "codex-01", "--subject", "s", "--body", "b", "--progress", "S1=wip"}, 2, "invalid_input"},
	})
	for _, f := range []string{marker, state} {
		if _, err := os.Stat(f); err == nil {
			t.Errorf("a refused report made %s", f)
		}
	}
	// What is valid reaches the caller lookup, and outside Rex ends there.
	check(t, []want{
		{[]string{"epic", "progress"}, 5, "failed_precondition"},
		{[]string{"epic", "progress", "S1=implementing:Core", "S2=queued", "--branch", "S1=x/s1", "--note", "S2=later", "--summary", "S1 is in hand", "--plan", "open", "--dry-run"}, 5, "failed_precondition"},
		{[]string{"epic", "progress", "--input", `{"slice":["S1=done"],"summary":"done"}`}, 5, "failed_precondition"},
		{[]string{"epic", "progress", "--clear"}, 5, "failed_precondition"},
		{[]string{"mail", "send", "--to", "codex-01", "--subject", "s", "--body", "b", "--progress", "S1=review"}, 5, "failed_precondition"},
	})
}

// An implementer that is not its Epic's lead, beside the implementer the
// policy names lead, calling epic progress, or another command with
// --progress (live or --dry-run), exits 3 permission_denied and writes
// no view.json.
func TestOnlyTheLeadReportsProgress(t *testing.T) {
	isolate(t)
	stubTools(t)
	home := os.Getenv("COREX_HOME")
	s := store.Store{P: store.Paths{Home: home}}
	for _, a := range []testAgent{
		{Handle: "agy-02", Kind: core.Agy, Role: "implementer", Server: "unix:///t.sock", BlockID: "block:impl", SessionID: "session:e1", WindowID: "window:1", AgentPID: exitedPID},
		{Handle: "agy-01", Kind: core.Agy, Role: "implementer", Server: "unix:///t.sock", BlockID: "block:lead", SessionID: "session:e1", WindowID: "window:1", AgentPID: 999998},
	} {
		if err := putAgent(s, a); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.PutSessionPolicy(store.SessionPolicy{Kind: store.PolicyEpic, SessionID: "session:e1", Server: "unix:///t.sock", LeadRole: "implementer", LeadHandle: "agy-01", Delegated: true, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REX_BLOCK", "block:impl")
	check(t, []want{
		{[]string{"epic", "progress", "S1=implementing"}, 3, "permission_denied"},
		{[]string{"epic", "progress", "S1=implementing", "--dry-run"}, 3, "permission_denied"},
		{[]string{"epic", "progress", "--clear"}, 3, "permission_denied"},
		{[]string{"mail", "send", "--to", "agy-01", "--subject", "s", "--body", "b", "--progress", "S1=review"}, 3, "permission_denied"},
	})
	if _, ok, _ := s.ReadView("session:e1"); ok {
		t.Error("an implementer that is not the lead wrote view.json")
	}
}

// An unknown --fields name on mutating `epic progress` is rejected BEFORE
// the handler runs, so an existing view.json (and its progress snapshot)
// survives byte-for-byte untouched.
func TestEpicProgressRejectsUnknownFieldsBeforeMutation(t *testing.T) {
	isolate(t)
	stubTools(t)
	home := os.Getenv("COREX_HOME")
	s := store.Store{P: store.Paths{Home: home}}
	if err := putAgent(s, testAgent{
		Handle: "agy-04", Kind: core.Agy, Role: "implementer",
		Server: "unix:///t.sock", BlockID: "block:narr", SessionID: "session:e1",
		WindowID: "window:2", AgentPID: 999997,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutSessionPolicy(store.SessionPolicy{Kind: store.PolicyEpic, SessionID: "session:e1", Server: "unix:///t.sock", LeadRole: "implementer", LeadHandle: "agy-04"}); err != nil {
		t.Fatal(err)
	}
	pct := 100
	saved := app.SessionView{
		Schema:  app.ViewSchema,
		Session: app.ViewSession{Server: "unix:///t.sock", SessionID: "session:e1", Epic: "demo"},
		Progress: &store.EpicProgress{
			PlanComplete: true,
			Slices:       []store.SliceProgress{{ID: "S1", Title: "Core", Stage: store.StageDone}},
			TotalSlices:  1,
			DoneSlices:   1,
			Counts:       store.StageCounts{Done: 1},
			Percent:      &pct,
			Revision:     2,
		},
	}
	if err := s.PutView("session:e1", saved); err != nil {
		t.Fatal(err)
	}
	before, ok, err := s.ReadView("session:e1")
	if err != nil || !ok {
		t.Fatalf("seed view: ok=%v err=%v", ok, err)
	}
	t.Setenv("REX_BLOCK", "block:narr")

	code, env := machine(t, "epic", "progress", "--clear", "--fields", "as_of,progres")
	if code != 2 || env.code() != "invalid_input" {
		t.Fatalf("bad --fields: exit %d %q (%+v), want 2 invalid_input", code, env.code(), env.Error)
	}
	after, ok, err := s.ReadView("session:e1")
	if err != nil || !ok {
		t.Fatalf("read view after error: ok=%v err=%v", ok, err)
	}
	if string(after) != string(before) {
		t.Fatalf("epic progress mutated view.json before rejecting --fields:\nbefore: %s\nafter:  %s", before, after)
	}
}

// epic list projects goal_path, narrative, and progress (null when absent)
// in one call with zero Rex/amq fan-out, supports --fields including optional
// omitted fields, and filters closed Epics with --include-closed / --closed-within.
func TestEpicListCLIProgressProjectionAndClosedFiltering(t *testing.T) {
	isolate(t)
	marker := filepath.Join(t.TempDir(), "touched")
	stub := filepath.Join(t.TempDir(), "stub")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\ntouch "+marker+"\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COREX_REX", stub)
	t.Setenv("COREX_AMQ", stub)

	hub, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := store.Store{P: store.Paths{Home: os.Getenv("COREX_HOME")}}
	srv := "unix:///t.sock"
	hubKey := core.NewHubKey(srv, hub)
	otherHub, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	otherHubKey := core.NewHubKey(srv, otherHub)

	sLive1 := "session:01a1eac4-f222-7d79-9291-9a8a86d39e01"
	sLive2 := "session:01a1eac4-f222-7d79-9291-9a8a86d39e02"
	sClosedRecent := "session:01a1eac4-f222-7d79-9291-9a8a86d39e03"
	sClosedOld := "session:01a1eac4-f222-7d79-9291-9a8a86d39e04"
	sClosedOther := "session:01a1eac4-f222-7d79-9291-9a8a86d39e05"
	sClosedLegacy := "session:01a1eac4-f222-7d79-9291-9a8a86d39e06"

	now := time.Now().UTC()
	recentAt := now.Add(-2 * time.Hour)
	oldAt := now.Add(-48 * time.Hour)

	for _, l := range []core.Link{
		{Hub: hubKey, Epic: core.SessionKey{Server: srv, SessionID: sLive1}},
		{Hub: hubKey, Epic: core.SessionKey{Server: srv, SessionID: sLive2}},
	} {
		if err := s.PutLink(l); err != nil {
			t.Fatal(err)
		}
	}
	for _, lc := range []store.EpicLifecycle{
		{SessionID: sLive1, Server: srv, Hub: hubKey, Name: "live-with-progress", Dir: "/repo/a", State: store.EpicOpened, UpdatedAt: now},
		{SessionID: sLive2, Server: srv, Hub: hubKey, Name: "live-no-progress", Dir: "/repo/b", State: store.EpicOpened, UpdatedAt: now},
		{SessionID: sClosedRecent, Server: srv, Hub: hubKey, Name: "closed-recent", Dir: "/repo/c", State: store.EpicClosed, ClosedAt: &recentAt, UpdatedAt: recentAt, ClosedLinks: []core.Link{{Hub: hubKey, Epic: core.SessionKey{Server: srv, SessionID: sClosedRecent}}}},
		{SessionID: sClosedOld, Server: srv, Hub: hubKey, Name: "closed-old", Dir: "/repo/d", State: store.EpicClosed, ClosedAt: &oldAt, UpdatedAt: oldAt, ClosedLinks: []core.Link{{Hub: hubKey, Epic: core.SessionKey{Server: srv, SessionID: sClosedOld}}}},
		{SessionID: sClosedOther, Server: srv, Hub: otherHubKey, Name: "closed-other-hub", Dir: "/repo/e", State: store.EpicClosed, ClosedAt: &recentAt, UpdatedAt: recentAt, ClosedLinks: []core.Link{{Hub: otherHubKey, Epic: core.SessionKey{Server: srv, SessionID: sClosedOther}}}},
		{SessionID: sClosedLegacy, Server: srv, Hub: hubKey, Name: "closed-legacy-no-grant", Dir: "/repo/f", State: store.EpicClosed, ClosedAt: &recentAt, UpdatedAt: recentAt},
	} {
		if err := s.PutEpicLifecycle(lc); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.PutGrant(store.Grant{SessionID: sLive1, RelayedBy: "agy-01", RelayedAt: now, Contract: "/me/epics/01.md", ContractSHA256: "abc"}); err != nil {
		t.Fatal(err)
	}
	pct30, pct100 := 30, 100
	if err := s.PutView(sLive1, app.SessionView{
		Schema:    app.ViewSchema,
		Session:   app.ViewSession{Server: srv, SessionID: sLive1, Epic: "live-with-progress"},
		Narrative: &app.ViewNarrative{Text: "S1 implementing", At: now},
		Progress: &store.EpicProgress{
			PlanComplete: true,
			Slices:       []store.SliceProgress{{ID: "S1", Title: "Core", Stage: store.StageImplementing}},
			TotalSlices:  1,
			Counts:       store.StageCounts{Implementing: 1},
			Percent:      &pct30,
			Revision:     1,
			UpdatedAt:    now,
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutView(sClosedRecent, app.SessionView{
		Schema:  app.ViewSchema,
		Session: app.ViewSession{Server: srv, SessionID: sClosedRecent, Epic: "closed-recent"},
		Progress: &store.EpicProgress{
			PlanComplete: true,
			Slices:       []store.SliceProgress{{ID: "S1", Title: "Done", Stage: store.StageDone}},
			TotalSlices:  1,
			DoneSlices:   1,
			Counts:       store.StageCounts{Done: 1},
			Percent:      &pct100,
			Revision:     2,
			UpdatedAt:    recentAt,
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Flag validation errors.
	check(t, []want{
		{[]string{"epic", "list", "--hub", hub, "--closed-within", "12h"}, 2, "usage"},
		{[]string{"epic", "list", "--hub", hub, "--include-closed", "--closed-within", "721h"}, 2, "invalid_input"},
		{[]string{"epic", "list", "--hub", hub, "--include-closed", "--closed-within", "0"}, 2, "invalid_input"},
		{[]string{"epic", "list", "--hub", hub, "--fields", "session_id,nonesuch"}, 2, "invalid_input"},
	})

	// Single-call projected read of live Epics: --fields works with omitted optional fields and explicit null progress.
	code, env := machine(t, "epic", "list", "--hub", hub, "--fields", "session_id,name,dir,lifecycle,goal_path,narrative,progress")
	if code != 0 {
		t.Fatalf("epic list --fields: exit %d %+v", code, env.Error)
	}
	var page struct {
		Items []map[string]any `json:"items"`
		Total int              `json:"total"`
	}
	if err := json.Unmarshal(env.Data, &page); err != nil || page.Total != 2 || len(page.Items) != 2 {
		t.Fatalf("live page: %s %v", env.Data, err)
	}
	for _, it := range page.Items {
		switch it["session_id"] {
		case sLive1:
			p, _ := it["progress"].(map[string]any)
			if it["goal_path"] != "/me/epics/01.md" || p == nil || p["percent"] != float64(30) {
				t.Errorf("live1 item: %+v", it)
			}
		case sLive2:
			val, present := it["progress"]
			if !present || val != nil {
				t.Errorf("live2 progress present=%v val=%v, want explicit null", present, val)
			}
		default:
			t.Errorf("unexpected live item: %v", it["session_id"])
		}
	}

	// --include-closed defaults to 24h: includes sClosedRecent, excludes sClosedOld and sClosedOther.
	code, env = machine(t, "epic", "list", "--hub", hub, "--include-closed", "--fields", "session_id,lifecycle,progress")
	if code != 0 {
		t.Fatalf("epic list --include-closed: exit %d %+v", code, env.Error)
	}
	page.Items, page.Total = nil, 0
	if err := json.Unmarshal(env.Data, &page); err != nil || page.Total != 3 {
		t.Fatalf("include-closed 24h: %s %v", env.Data, err)
	}
	if page.Items[2]["session_id"] != sClosedRecent {
		t.Errorf("expected sClosedRecent third, got %+v", page.Items)
	}

	// --include-closed --closed-within 72h includes sClosedOld too (still excludes sClosedOther).
	code, env = machine(t, "epic", "list", "--hub", hub, "--include-closed", "--closed-within", "72h", "--fields", "session_id")
	if code != 0 {
		t.Fatalf("epic list --include-closed 72h: exit %d %+v", code, env.Error)
	}
	page.Items, page.Total = nil, 0
	if err := json.Unmarshal(env.Data, &page); err != nil || page.Total != 4 {
		t.Fatalf("include-closed 72h: %s %v", env.Data, err)
	}

	// Cursor from live-only listing is rejected on --include-closed listing.
	code, env = machine(t, "epic", "list", "--hub", hub, "--limit", "1")
	if code != 0 {
		t.Fatalf("live page 1: exit %d %+v", code, env.Error)
	}
	var paged struct {
		NextCursor string `json:"next_cursor"`
	}
	if err := json.Unmarshal(env.Data, &paged); err != nil || paged.NextCursor == "" {
		t.Fatalf("missing next_cursor: %s", env.Data)
	}
	check(t, []want{{[]string{"epic", "list", "--hub", hub, "--include-closed", "--limit", "1", "--cursor", paged.NextCursor}, 2, "invalid_input"}})

	if _, err := os.Stat(marker); err == nil {
		t.Error("epic list invoked rex or amq")
	}
}

// A hand-back run again under its op id leaves a later report as it is, and
// one whose report never got recorded still records it. A command of which only
// a part took effect says which report waits.
func TestAReportBesideACommandThatRanBefore(t *testing.T) {
	s, session, _ := epicAttentionWorld(t, "claude-01")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "cli-lead")
	amq := filepath.Join(t.TempDir(), "amq") // nothing is owed in any thread
	if err := os.WriteFile(amq, []byte("#!/bin/sh\necho '{}'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COREX_AMQ", amq)
	stage := func() store.SliceStage {
		t.Helper()
		b, ok, err := s.ReadView(session)
		var v app.SessionView
		if err != nil || !ok || json.Unmarshal(b, &v) != nil || v.Progress == nil {
			t.Fatalf("the view: %v %v %s", ok, err, b)
		}
		return v.Progress.Slices[0].Stage
	}
	handBack := func(op, stage string) []string {
		t.Helper()
		code, env := machine(t, "epic", "handback", "## Review queue\n- "+op+"\n", "--op-id", op, "--progress", "S1="+stage+":One")
		if code != 0 {
			t.Fatalf("%s: exit %d %+v", op, code, env.Error)
		}
		return slices.DeleteFunc(env.Warnings, func(w string) bool { return strings.Contains(w, "stub called") }) // Rex's
	}
	handBack("op-1", "approved")
	if w := handBack("op-1", "approved"); len(w) != 0 || stage() != store.StageApproved {
		t.Errorf("run again at once: %q, stage %s", w, stage())
	}
	handBack("op-2", "done")
	if w := handBack("op-1", "approved"); len(w) != 1 || !strings.Contains(w[0], "moved on") || stage() != store.StageDone {
		t.Errorf("run again after a later one: %q, stage %s", w, stage())
	}

	part := func(*cli.Ctx, cli.Input) (cli.Result, error) {
		return cli.Result{Data: map[string]any{"seats": 2}}, fault.New(fault.SeatFailed, "one of three")
	}
	c := &cli.Ctx{Context: context.Background(), Getenv: os.Getenv}
	res, err := reporting(part)(c, cli.Input{Flags: map[string][]string{"progress": {"S1=review"}}})
	if err == nil || len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "`corex epic progress S1=review`") || stage() != store.StageDone {
		t.Errorf("part of it took effect: %+v %v, stage %s", res, err, stage())
	}
}

// Several values may follow one --branch or --progress, as agents write them;
// what is no value of the flag is still an argument, and refused as one.
func TestOneFlagTakesSeveral(t *testing.T) {
	for _, c := range []struct {
		args []string
		ok   bool
	}{
		{[]string{"epic", "progress", "S1=done", "--branch", "S1=x/s1", "S2=x/s2", "S2=implementing:Read a/b"}, true},
		{[]string{"epic", "handback", "text", "--progress", "S1=done", "S2=done"}, true},
		{[]string{"epic", "handback", "--progress", "S1=done", "S2=done", "text"}, true},
		{[]string{"epic", "handback", "text", "--progress", "S1=done", "S2=dnoe"}, false},
		{[]string{"epic", "handback", "text", "--progress", "S1=done", "more text"}, false},
	} {
		if err := registry().Parses(c.args); (err == nil) != c.ok {
			t.Errorf("%q: %v", c.args, err)
		}
	}
	// A stage behind --branch stays a stage.
	if isBranch("S2=done") || isBranch("S2=implementing:Read a/b") || isBranch("S2=implementng") || !isBranch("S2=x/s2") {
		t.Error("isBranch takes a stage for a branch")
	}
}
