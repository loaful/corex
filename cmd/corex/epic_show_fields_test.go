package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/loaful/corex/internal/app"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// epic show declares FieldModel: app.SessionView{} so unknown --fields names
// are rejected pre-I/O with exit 2 (invalid_input) before OperatorGate reads
// adapter state, invokes Rex/amq, or creates the state directory; valid
// --fields still reaches OperatorGate and is refused for delegated callers.
func TestEpicShowFieldsRejectsUnknownPreIO(t *testing.T) {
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

	s := "session:01a1eac4-f222-7d79-9291-9a8a86d39ec3"
	checkUnknown := func(label string) {
		t.Helper()
		for _, tc := range []struct {
			name     string
			args     []string
			badField string
		}{
			{"no_session_unknown", []string{"epic", "show", "--fields", "nonesuch"}, "nonesuch"},
			{"with_session_unknown", []string{"epic", "show", s, "--fields", "lifecycle,nonesuch"}, "nonesuch"},
			{"optional_and_typo", []string{"epic", "show", s, "--fields", "hand_back,goal_pth"}, "goal_pth"},
		} {
			code, env := machine(t, tc.args...)
			if code != 2 || env.code() != "invalid_input" {
				t.Errorf("%s/%s: exit %d %q (%+v), want 2 invalid_input", label, tc.name, code, env.code(), env.Error)
				continue
			}
			if env.Error == nil || env.Error.Details["field"] != tc.badField {
				t.Errorf("%s/%s: error details %+v, want field=%q", label, tc.name, env.Error, tc.badField)
			}
			avail, _ := env.Error.Details["available"].([]any)
			var gotAvail []string
			for _, a := range avail {
				if str, ok := a.(string); ok {
					gotAvail = append(gotAvail, str)
				}
			}
			for _, wantField := range []string{"lifecycle", "obligations", "hand_back", "progress", "narrative", "goal_path", "grant_path"} {
				if !slices.Contains(gotAvail, wantField) {
					t.Errorf("%s/%s: available %v missing %q", label, tc.name, gotAvail, wantField)
				}
			}
		}
	}
	checkUnknown("absent_state")
	if _, err := os.Stat(marker); err == nil {
		t.Error("a rejected epic show --fields invoked rex or amq")
	}
	if _, err := os.Stat(state); err == nil {
		t.Errorf("a rejected epic show --fields created state dir %s", state)
	}

	// Poison $COREX_HOME/leases with a regular file: any state read
	// inside OperatorGate would fail with exit 1 internal ("not a directory"),
	// proving --fields allowlist validation finishes strictly before state I/O.
	brokenState := t.TempDir()
	if err := os.WriteFile(filepath.Join(brokenState, "leases"), []byte("not a dir"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COREX_HOME", brokenState)
	checkUnknown("poisoned_leases")

	// Valid --fields still hits OperatorGate: an Epic's worker is refused
	// (exit 6 guard_denied) before anything else it would read.
	t.Setenv("COREX_HOME", filepath.Join(t.TempDir(), "state-worker"))
	st := store.Store{P: store.Paths{Home: os.Getenv("COREX_HOME")}}
	if err := putAgent(st, testAgent{Handle: "codex-08", Kind: core.Codex, Role: "implementer", Server: "unix:///t.sock", BlockID: "block:above",
		SessionID: s, WindowID: "window:1", AgentPID: os.Getpid()}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REX_BLOCK", "block:above")
	check(t, []want{{[]string{"epic", "show", s, "--fields", "lifecycle,hand_back"}, 6, "guard_denied"}})
	t.Setenv("REX_BLOCK", "")
}

// epic show --fields accepts every declared app.SessionView field even when
// omitempty omits nil/empty values (hand_back, progress, narrative, lifecycle,
// goal_path, grant_path), across both the cockpit path (with view.json and
// before the first narrator refresh) and the in-pane ReadSessionView path,
// without fabricating omitted fields.
func TestEpicShowFieldsOmittedAndPopulated(t *testing.T) {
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
	now := time.Now().UTC().Truncate(time.Second)

	sViewSparse := "session:01a1eac4-f222-7d79-9291-9a8a86d39f01"
	sViewFull := "session:01a1eac4-f222-7d79-9291-9a8a86d39f02"
	sNoViewGrant := "session:01a1eac4-f222-7d79-9291-9a8a86d39f03"
	sNoViewBare := "session:01a1eac4-f222-7d79-9291-9a8a86d39f04"
	sNoLifecycle := "session:01a1eac4-f222-7d79-9291-9a8a86d39f05"

	for _, sid := range []string{sViewSparse, sViewFull, sNoViewGrant, sNoViewBare} {
		if err := s.PutLink(core.Link{Hub: hubKey, Epic: core.SessionKey{Server: srv, SessionID: sid}}); err != nil {
			t.Fatal(err)
		}
		if err := s.PutEpicLifecycle(store.EpicLifecycle{
			SessionID: sid, Server: srv, Hub: hubKey, Name: "epic-" + sid[len(sid)-4:], Dir: "/repo",
			State: store.EpicOpened, UpdatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Sparse view.json: hand_back, progress, narrative, goal_path, grant_path all nil/empty.
	if err := s.PutView(sViewSparse, app.SessionView{
		Schema:       app.ViewSchema,
		Session:      app.ViewSession{Server: srv, SessionID: sViewSparse, Epic: "epic-9f01"},
		Members:      []app.ViewMember{},
		Obligations:  []app.ViewObligation{},
		Activity:     []app.ViewMessage{},
		ControlPlane: []app.ViewMessage{},
		CoverageGaps: []app.CoverageGap{},
		Sources:      []string{"corex records"},
	}); err != nil {
		t.Fatal(err)
	}

	// Full view.json with narrative, progress, hand_back, and grant.
	pct := 50
	if err := s.PutView(sViewFull, app.SessionView{
		Schema:    app.ViewSchema,
		Session:   app.ViewSession{Server: srv, SessionID: sViewFull, Epic: "epic-9f02"},
		Narrative: &app.ViewNarrative{Text: "S1 in review", At: now},
		Progress: &store.EpicProgress{
			PlanComplete: true,
			Slices:       []store.SliceProgress{{ID: "S1", Title: "Fix", Stage: store.StageImplementing}},
			TotalSlices:  1,
			Counts:       store.StageCounts{Implementing: 1},
			Percent:      &pct,
			Revision:     1,
			UpdatedAt:    now,
		},
		Members:      []app.ViewMember{},
		Obligations:  []app.ViewObligation{},
		Activity:     []app.ViewMessage{},
		ControlPlane: []app.ViewMessage{},
		CoverageGaps: []app.CoverageGap{},
		Sources:      []string{"corex records"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutHandBack(sViewFull, store.HandBack{By: "agy-02", At: now, Body: "## Review queue\nOK", Seq: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PutGrant(store.Grant{
		SessionID: sViewFull, RelayedBy: "agy-01", RelayedAt: now,
		Contract: "/me/epics/full.md", ContractSHA256: "deadbeef",
	}); err != nil {
		t.Fatal(err)
	}

	// No view.json yet, but lifecycle + grant exist.
	if _, err := s.PutGrant(store.Grant{
		SessionID: sNoViewGrant, RelayedBy: "agy-01", RelayedAt: now,
		Contract: "/me/epics/pre-refresh.md", ContractSHA256: "cafebabe",
	}); err != nil {
		t.Fatal(err)
	}

	// Session with view.json and no lifecycle.json at all (a plain session read by its lead).
	if err := s.PutView(sNoLifecycle, app.SessionView{
		Schema:       app.ViewSchema,
		Session:      app.ViewSession{Server: srv, SessionID: sNoLifecycle},
		Members:      []app.ViewMember{},
		Obligations:  []app.ViewObligation{},
		Activity:     []app.ViewMessage{},
		ControlPlane: []app.ViewMessage{},
		CoverageGaps: []app.CoverageGap{},
		Sources:      []string{"corex records"},
	}); err != nil {
		t.Fatal(err)
	}

	if err := s.PutSessionPolicy(store.SessionPolicy{Kind: store.PolicyHub, SessionID: "session:hub-1", Server: srv, HubKey: hubKey}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutIdentity(store.Identity{Handle: "pi-05", Kind: core.Pi, Role: core.PersonalRole, Cwd: hub}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AcquireLease(store.Lease{
		Handle:      "pi-05",
		Place:       store.Place{Server: srv, SessionID: "session:hub-1", WindowID: "window:3", BlockID: "block:personal"},
		Incarnation: store.Incarnation{PID: 999993},
		AcquiredAt:  now,
	}, now); err != nil {
		t.Fatal(err)
	}

	allOptional := "lifecycle,obligations,hand_back,progress,narrative,goal_path,grant_path"
	onlyOmitted := "hand_back,progress,narrative,goal_path,grant_path"

	// 1. Cockpit path with view.json and omitted optional fields.
	code, env := machine(t, "epic", "show", sViewSparse, "--hub", hub, "--fields", allOptional)
	if code != 0 {
		t.Fatalf("cockpit sparse view: exit %d %+v", code, env.Error)
	}
	var got map[string]any
	if err := json.Unmarshal(env.Data, &got); err != nil {
		t.Fatal(err)
	}
	if _, ok := got["lifecycle"]; !ok {
		t.Errorf("cockpit sparse view missing lifecycle: %+v", got)
	}
	if _, ok := got["obligations"]; !ok {
		t.Errorf("cockpit sparse view missing obligations: %+v", got)
	}
	for _, absent := range []string{"hand_back", "progress", "narrative", "goal_path", "grant_path"} {
		if v, present := got[absent]; present {
			t.Errorf("cockpit sparse view fabricated %s=%v", absent, v)
		}
	}

	// Requesting ONLY omitted optional fields succeeds with an empty object.
	code, env = machine(t, "epic", "show", sViewSparse, "--hub", hub, "--fields", onlyOmitted)
	if code != 0 {
		t.Fatalf("cockpit sparse view only-omitted: exit %d %+v", code, env.Error)
	}
	got = nil
	if err := json.Unmarshal(env.Data, &got); err != nil || len(got) != 0 {
		t.Errorf("cockpit sparse view only-omitted: got %s (%v), want {}", env.Data, err)
	}

	// 2. Cockpit path with view.json and ALL optional fields populated.
	code, env = machine(t, "epic", "show", sViewFull, "--hub", hub, "--fields", allOptional)
	if code != 0 {
		t.Fatalf("cockpit full view: exit %d %+v", code, env.Error)
	}
	got = nil
	if err := json.Unmarshal(env.Data, &got); err != nil {
		t.Fatal(err)
	}
	for _, wantKey := range []string{"lifecycle", "obligations", "hand_back", "progress", "narrative", "goal_path", "grant_path"} {
		if _, ok := got[wantKey]; !ok {
			t.Errorf("cockpit full view missing %s: %+v", wantKey, got)
		}
	}
	if got["goal_path"] != "/me/epics/full.md" || got["grant_path"] != s.P.GrantPath(sViewFull) {
		t.Errorf("cockpit full view paths: goal=%v grant=%v", got["goal_path"], got["grant_path"])
	}

	// 3. Cockpit path BEFORE first narrator refresh (GapNoView) with grant:
	// lifecycle, obligations, goal_path, grant_path, sources, and no_view gap
	// are populated; hand_back/progress/narrative stay omitted.
	code, env = machine(t, "epic", "show", sNoViewGrant, "--hub", hub, "--fields", allOptional+",sources,coverage_gaps")
	if code != 0 {
		t.Fatalf("pre-refresh with grant: exit %d %+v", code, env.Error)
	}
	got = nil
	if err := json.Unmarshal(env.Data, &got); err != nil {
		t.Fatal(err)
	}
	if _, ok := got["lifecycle"]; !ok {
		t.Errorf("pre-refresh with grant missing lifecycle: %+v", got)
	}
	if _, ok := got["obligations"]; !ok {
		t.Errorf("pre-refresh with grant missing obligations: %+v", got)
	}
	if got["goal_path"] != "/me/epics/pre-refresh.md" || got["grant_path"] != s.P.GrantPath(sNoViewGrant) {
		t.Errorf("pre-refresh with grant paths: goal=%v grant=%v, want %q %q", got["goal_path"], got["grant_path"], "/me/epics/pre-refresh.md", s.P.GrantPath(sNoViewGrant))
	}
	for _, absent := range []string{"hand_back", "progress", "narrative"} {
		if v, present := got[absent]; present {
			t.Errorf("pre-refresh with grant fabricated %s=%v", absent, v)
		}
	}
	var preMeta struct {
		Sources      []string          `json:"sources"`
		CoverageGaps []app.CoverageGap `json:"coverage_gaps"`
	}
	if err := json.Unmarshal(env.Data, &preMeta); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(preMeta.Sources, "lifecycle.json") || !slices.Contains(preMeta.Sources, "grant.json") {
		t.Errorf("pre-refresh sources %v, want lifecycle.json and grant.json", preMeta.Sources)
	}
	if len(preMeta.CoverageGaps) != 1 || preMeta.CoverageGaps[0].Kind != app.GapNoView {
		t.Errorf("pre-refresh coverage_gaps %+v, want single %s gap", preMeta.CoverageGaps, app.GapNoView)
	}

	// 4. Cockpit path BEFORE first narrator refresh WITHOUT grant:
	// goal_path and grant_path stay omitted rather than fabricated.
	code, env = machine(t, "epic", "show", sNoViewBare, "--hub", hub, "--fields", allOptional)
	if code != 0 {
		t.Fatalf("pre-refresh bare: exit %d %+v", code, env.Error)
	}
	got = nil
	if err := json.Unmarshal(env.Data, &got); err != nil {
		t.Fatal(err)
	}
	if _, ok := got["lifecycle"]; !ok {
		t.Errorf("pre-refresh bare missing lifecycle: %+v", got)
	}
	for _, absent := range []string{"hand_back", "progress", "narrative", "goal_path", "grant_path"} {
		if v, present := got[absent]; present {
			t.Errorf("pre-refresh bare fabricated %s=%v", absent, v)
		}
	}

	// 5. In-pane ReadSessionView path: narrator reading own sparse view.
	// Register live narrator agents with this process's PID so REX_BLOCK
	// ancestry verification recognizes the in-pane subprocesses.
	for _, a := range []testAgent{
		{Handle: "agy-11", Kind: core.Agy, Role: "implementer", Server: srv, BlockID: "block:narr-sparse", SessionID: sViewSparse, WindowID: "window:1", AgentPID: os.Getpid()},
		{Handle: "agy-15", Kind: core.Agy, Role: "implementer", Server: srv, BlockID: "block:narr-nolc", SessionID: sNoLifecycle, WindowID: "window:2", AgentPID: os.Getpid()},
	} {
		if err := putAgent(s, a); err != nil {
			t.Fatal(err)
		}
		if err := s.PutSessionPolicy(store.SessionPolicy{Kind: store.PolicyEpic, SessionID: a.SessionID, Server: srv, LeadRole: "implementer", LeadHandle: a.Handle}); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("REX_SERVER", srv)
	t.Setenv("REX_BLOCK", "block:narr-sparse")
	code, env = machine(t, "epic", "show", "--fields", allOptional)
	if code != 0 {
		t.Fatalf("narrator ReadSessionView sparse: exit %d %+v", code, env.Error)
	}
	got = nil
	if err := json.Unmarshal(env.Data, &got); err != nil {
		t.Fatal(err)
	}
	if _, ok := got["lifecycle"]; !ok {
		t.Errorf("narrator sparse view missing lifecycle: %+v", got)
	}
	for _, absent := range []string{"hand_back", "progress", "narrative", "goal_path", "grant_path"} {
		if v, present := got[absent]; present {
			t.Errorf("narrator sparse view fabricated %s=%v", absent, v)
		}
	}

	// 6. In-pane ReadSessionView path: narrator reading a view with lifecycle omitted too.
	t.Setenv("REX_BLOCK", "block:narr-nolc")
	code, env = machine(t, "epic", "show", "--fields", "lifecycle,obligations,hand_back")
	if code != 0 {
		t.Fatalf("narrator no-lifecycle view: exit %d %+v", code, env.Error)
	}
	got = nil
	if err := json.Unmarshal(env.Data, &got); err != nil {
		t.Fatal(err)
	}
	if _, ok := got["obligations"]; !ok {
		t.Errorf("narrator no-lifecycle view missing obligations: %+v", got)
	}
	for _, absent := range []string{"lifecycle", "hand_back"} {
		if v, present := got[absent]; present {
			t.Errorf("narrator no-lifecycle view fabricated %s=%v", absent, v)
		}
	}

	// 7. In-pane ReadSessionView path: personal agent reading linked Epic sparse view.
	// Release the narrator leases and bind pi-05 to this process so the subprocess
	// genuinely runs as the personal agent rather than an implementer spoofing REX_BLOCK.
	for _, h := range []core.Handle{"agy-11", "agy-15"} {
		if l, ok, err := s.LeaseOf(h); err != nil {
			t.Fatal(err)
		} else if ok {
			if _, err := s.ReleaseLease(h, l.Epoch, store.Departure{Reason: store.DepartSessionEnd, At: now}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if l, ok, err := s.LeaseOf("pi-05"); err != nil {
		t.Fatal(err)
	} else if ok {
		if _, err := s.ReleaseLease("pi-05", l.Epoch, store.Departure{Reason: store.DepartSessionEnd, At: now}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.AcquireLease(store.Lease{
		Handle:      "pi-05",
		Place:       store.Place{Server: srv, SessionID: "session:hub-1", WindowID: "window:3", BlockID: "block:personal"},
		Incarnation: store.Incarnation{PID: os.Getpid()},
		AcquiredAt:  now,
	}, now); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REX_BLOCK", "block:personal")
	code, env = machine(t, "epic", "show", sViewSparse, "--fields", allOptional)
	if code != 0 {
		t.Fatalf("personal ReadSessionView sparse: exit %d %+v", code, env.Error)
	}
	got = nil
	if err := json.Unmarshal(env.Data, &got); err != nil {
		t.Fatal(err)
	}
	if _, ok := got["lifecycle"]; !ok {
		t.Errorf("personal sparse view missing lifecycle: %+v", got)
	}
	for _, absent := range []string{"hand_back", "progress", "narrative", "goal_path", "grant_path"} {
		if v, present := got[absent]; present {
			t.Errorf("personal sparse view fabricated %s=%v", absent, v)
		}
	}

	if _, err := os.Stat(marker); err == nil {
		t.Error("epic show invoked rex or amq")
	}
}
