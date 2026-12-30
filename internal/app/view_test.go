package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fsutil"
	"github.com/loaful/corex/internal/store"
)

// viewWorld is Epic session:a (its lead claude-01, an implementer, and a
// reviewer), a personal agent linked to it in session:p, and an unlinked one
// in session:q, on a real amq.
func viewWorld(t *testing.T) Env {
	t.Helper()
	e := realAmqEnv(t, &fakeTerm{sessionLabel: "auth-refresh"})
	put(t, e,
		seed{Handle: "claude-01", Kind: core.Claude, Role: implementerRole, SessionID: "session:a"},
		seed{Handle: "claude-02", Kind: core.Claude, Role: "implementer", SessionID: "session:a", Task: "token refresh"},
		seed{Handle: "codex-03", Kind: core.Codex, Role: "reviewer", SessionID: "session:a"},
		seed{Handle: "pi-05", Kind: core.Pi, Role: core.PersonalRole, SessionID: "session:p"},
		seed{Handle: "pi-06", Kind: core.Pi, Role: core.PersonalRole, SessionID: "session:q"},
	)
	for _, h := range []string{"claude-01", "claude-02", "codex-03", "pi-05", "pi-06"} {
		if err := e.AMQ.EnsureMailbox(context.Background(), e.Paths.Root(), h); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.Store.PutLink(core.Link{Personal: core.SessionKey{Server: fakeServer, SessionID: "session:p"}, Epic: core.SessionKey{Server: fakeServer, SessionID: "session:a"}}); err != nil {
		t.Fatal(err)
	}
	p := epicPolicy("session:a", fakeServer, "", "pi-05", e.Now())
	p.LeadHandle = "claude-01"
	if err := e.Store.PutSessionPolicy(p); err != nil {
		t.Fatal(err)
	}
	return e
}

func sendID(t *testing.T, e Env, as core.Handle, args ...string) string {
	t.Helper()
	out, _, err := run(t, e, context.Background(), as, "send", append(args, "--json")...)
	if err != nil {
		t.Fatalf("%s send: %v %s", as, err, out)
	}
	var s amq.Sent
	if err := json.Unmarshal([]byte(out), &s); err != nil || s.ID == "" {
		t.Fatalf("send output %q", out)
	}
	return s.ID
}

// mailTree lists every mailbox file under the AMQ root with its size: what a
// read that moved, drained, or acknowledged mail would change.
func mailTree(t *testing.T, e Env) string {
	t.Helper()
	var b strings.Builder
	_ = filepath.WalkDir(filepath.Join(e.Paths.Root(), "agents"), func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && !strings.HasPrefix(d.Name(), ".wake") {
			info, _ := d.Info()
			fmt.Fprintf(&b, "%s %d\n", strings.TrimPrefix(p, e.Paths.Root()), info.Size())
		}
		return nil
	})
	return b.String()
}

func gapRefs(gs []CoverageGap, kind string) []string {
	for _, g := range gs {
		if g.Kind == kind {
			return g.Refs
		}
	}
	return nil
}

func refs(ms []ViewMessage) []string {
	var out []string
	for _, m := range ms {
		out = append(out, m.Ref)
	}
	return out
}

// The lead's refresh reads envelopes and open obligations (tier 1) and
// the lead's control-plane bodies by id (tier 2) into view.json
// under the extension area, moving no mail and writing no receipt. Peer mail
// that bypassed the lead and mail without the adapter's provenance
// are coverage gaps, never read.
func TestSessionViewTwoTierRefresh(t *testing.T) {
	e := viewWorld(t)
	needsAmq(t, e, "amq's open-obligation scan")
	ctx := context.Background()
	report := sendID(t, e, "claude-02", "--to", "claude-01", "--kind", "status", "--notify", "wake", "--subject", "done", "--body", "CONTROL: tests pass on token refresh")
	review := sendID(t, e, "claude-01", "--to", "codex-03", "--kind", "review_request", "--subject", "review token refresh", "--body", "CONTROL: please review")
	peer := sendID(t, e, "claude-02", "--to", "codex-03", "--subject", "handoff", "--body", "PEER: the diff is on the branch")
	if err := amq.Send(ctx, e.AMQ, e.Paths.Root(), "codex-03", "claude-02", "raw", "RAW: sent without the adapter"); err != nil {
		t.Fatal(err)
	}
	raw := unread(t, e, "claude-02")[0]
	before := mailTree(t, e)

	if _, err := e.RecordProgress(ctx, Location{Block: "block:claude-02"}, ProgressReport{}); !errors.Is(err, ErrRefused) {
		t.Fatalf("a worker refreshed the view: %v", err)
	}
	if _, err := e.RecordProgress(ctx, Location{Block: "block:claude-01"}, ProgressReport{Summary: "implementer done; review pending on codex-03"}); err != nil {
		t.Fatal(err)
	}
	if after := mailTree(t, e); after != before {
		t.Fatalf("observing moved or wrote mail:\nbefore\n%s\nafter\n%s", before, after)
	}
	for _, h := range []string{"claude-01", "claude-02", "codex-03"} {
		noReceipts(t, e, h)
	}
	path := e.Paths.ViewPath("session:a")
	if !strings.HasPrefix(path, filepath.Join(e.Paths.Root(), "extensions", "corex", "sessions")+string(filepath.Separator)) || filepath.Base(path) != "view.json" {
		t.Fatalf("view path %s", path)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var v SessionView
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	if v.Schema != ViewSchema || v.Session.Epic != "auth-refresh" || v.AsOf.Pulse == "" || v.AsOf.LastMessage == "" || v.AsOf.At.IsZero() {
		t.Fatalf("header: %+v %+v", v.Session, v.AsOf)
	}
	if v.Narrative == nil || v.Narrative.Text != "implementer done; review pending on codex-03" {
		t.Fatalf("narrative %+v", v.Narrative)
	}
	var members []core.Handle
	for _, m := range v.Members {
		members = append(members, m.Handle)
	}
	if !slices.Equal(members, []core.Handle{"claude-01", "claude-02", "codex-03"}) {
		t.Fatalf("members %v", members)
	}
	var owed bool
	for _, o := range v.Obligations {
		owed = owed || o.Ref == review && o.OwedBy == "codex-03" && o.OwedTo == "claude-01" && o.Provenance == "corex"
	}
	if !owed {
		t.Fatalf("the open review is missing: %+v", v.Obligations)
	}
	if !slices.Contains(v.Sources, "corex records") {
		t.Fatalf("sources %v do not name corex records", v.Sources)
	}
	if got := refs(v.ControlPlane); !slices.Equal(got, []string{review, report}) {
		t.Fatalf("control-plane bodies %v, want %v", got, []string{review, report})
	}
	for _, m := range v.ControlPlane {
		if !strings.HasPrefix(m.Body, "CONTROL:") {
			t.Fatalf("control-plane body %q", m.Body)
		}
	}
	if strings.Contains(string(b), "PEER: the diff") || strings.Contains(string(b), "RAW:") {
		t.Fatalf("a body outside the control plane reached the view")
	}
	if !slices.Contains(gapRefs(v.CoverageGaps, GapPeerBody), peer) || !slices.Contains(gapRefs(v.CoverageGaps, GapUnverified), raw) {
		t.Fatalf("coverage gaps %+v", v.CoverageGaps)
	}
	if len(refs(v.Activity)) != 4 || v.Limits.RecentMessages != viewMessages || v.Limits.ExcerptChars != viewExcerpt {
		t.Fatalf("activity %v limits %+v", refs(v.Activity), v.Limits)
	}

	// A refresh without a summary keeps the lead's last one.
	if v2, err := e.RecordProgress(ctx, Location{Block: "block:claude-01"}, ProgressReport{}); err != nil || v2.Narrative == nil || v2.Narrative.Text != v.Narrative.Text {
		t.Fatalf("narrative not kept: %+v %v", v2.Narrative, err)
	}
}

// The view is its lead's and a linked personal agent's to read; a worker
// and an unlinked personal agent are refused.
func TestSessionViewReadAccess(t *testing.T) {
	e := viewWorld(t)
	noOpenObligations(e) // access is the point here, not obligations
	ctx := context.Background()
	if _, err := e.ReadSessionView(ctx, Location{Block: "block:pi-05"}, ""); !errors.Is(err, ErrNoView) {
		t.Fatalf("before any refresh: %v", err)
	}
	if _, err := e.RecordProgress(ctx, Location{Block: "block:claude-01"}, ProgressReport{Summary: "quiet"}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		who     core.Handle
		session string
		ok      bool
	}{
		{"claude-01", "", true},
		{"pi-05", "", true},
		{"pi-05", "session:a", true},
		{"pi-05", "session:q", false},
		{"pi-06", "session:a", false},
		{"pi-06", "", false},
		{"claude-02", "", false},
		{"claude-01", "session:q", false},
	} {
		b, err := e.ReadSessionView(ctx, Location{Block: "block:" + string(c.who)}, c.session)
		if c.ok != (err == nil) {
			t.Errorf("%s reading %q: %v", c.who, c.session, err)
		}
		if c.ok && !strings.Contains(string(b), `"session_id":"session:a"`) {
			t.Errorf("%s read %s", c.who, b)
		}
	}
	if _, err := e.Store.DeleteLink(core.Link{Personal: core.SessionKey{Server: fakeServer, SessionID: "session:p"}, Epic: core.SessionKey{Server: fakeServer, SessionID: "session:a"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ReadSessionView(ctx, Location{Block: "block:pi-05"}, "session:a"); !errors.Is(err, ErrRefused) {
		t.Fatalf("an unlinked personal agent read the view: %v", err)
	}
}

// The lead reads the body of a message of its session by id, peer mail
// included, without a receipt; mail without the adapter's provenance, from
// another session, or that names a path outside a mailbox is a gap, unread.
func TestSessionViewLeadReadsByID(t *testing.T) {
	e := viewWorld(t)
	ctx := context.Background()
	peer := sendID(t, e, "claude-02", "--to", "codex-03", "--subject", "handoff", "--body", "PEER: the diff is on the branch")
	if err := amq.Send(ctx, e.AMQ, e.Paths.Root(), "codex-03", "claude-02", "raw", "RAW: sent without the adapter"); err != nil {
		t.Fatal(err)
	}
	raw := unread(t, e, "claude-02")[0]
	before := mailTree(t, e)
	if _, err := e.ReadSessionMessages(ctx, Location{Block: "block:claude-02"}, []string{peer}); !errors.Is(err, ErrRefused) {
		t.Fatalf("a worker read by id as the lead: %v", err)
	}
	r, err := e.ReadSessionMessages(ctx, Location{Block: "block:claude-01"}, []string{peer, raw, "../../config", "2026-01-01T00-00-00.000Z_pid1_00000000"})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Messages) != 1 || r.Messages[0].Ref != peer || !strings.HasPrefix(r.Messages[0].Body, "PEER:") {
		t.Fatalf("messages %+v", r.Messages)
	}
	if !slices.Contains(gapRefs(r.CoverageGaps, GapUnverified), raw) || len(gapRefs(r.CoverageGaps, GapNotFound)) != 2 {
		t.Fatalf("gaps %+v", r.CoverageGaps)
	}
	if after := mailTree(t, e); after != before {
		t.Fatalf("reading by id moved or wrote mail")
	}
	for _, h := range []string{"claude-02", "codex-03"} {
		noReceipts(t, e, h)
	}
}

// The view carries the lead's recorded hand-back whole, past the excerpt
// limit, for the lead and a linked personal agent to read; a refresh after a new one shows the new one.
func TestHandBackInTheViewWhole(t *testing.T) {
	e := viewWorld(t)
	noOpenObligations(e)
	ctx := context.Background()
	body := "## Review queue\n- https://github.com/loaful/corex/pull/18\n## Blocked on me\n- merge #18\n" + strings.Repeat("Found: 一行说明。", viewExcerpt)
	if _, err := e.RecordProgress(ctx, Location{Block: "block:claude-01"}, ProgressReport{Summary: "before"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.RecordHandBackWith(ctx, Location{Block: "block:claude-01"}, HandBackRequest{Body: body}); err != nil {
		t.Fatal(err)
	}
	written, _, _ := e.Store.ReadView("session:a")
	// Read at once, before the lead refreshes, then after.
	for i, who := range []string{"pi-05", "claude-01", "claude-01", "pi-05"} {
		if i == 3 {
			if _, err := e.RecordProgress(ctx, Location{Block: "block:claude-01"}, ProgressReport{}); err != nil {
				t.Fatal(err)
			}
		} else if after, _, _ := e.Store.ReadView("session:a"); string(after) != string(written) {
			t.Fatal("reading the view wrote it")
		}
		b, err := e.ReadSessionView(ctx, Location{Block: "block:" + who}, "")
		if err != nil {
			t.Fatal(err)
		}
		var v SessionView
		if err := json.Unmarshal(b, &v); err != nil {
			t.Fatal(err)
		}
		if v.HandBack == nil || v.HandBack.By != "claude-01" || v.HandBack.Body != body || v.HandBack.At.IsZero() {
			t.Fatalf("%s read the hand-back %+v", who, v.HandBack)
		}
	}
	e.Now = func() time.Time { return time.Now().Add(time.Hour) }
	if _, _, err := e.RecordHandBackWith(ctx, Location{Block: "block:claude-01"}, HandBackRequest{Body: "Goal 2"}); err != nil {
		t.Fatal(err)
	}
	v, err := e.RecordProgress(ctx, Location{Block: "block:claude-01"}, ProgressReport{})
	if err != nil || v.HandBack == nil || v.HandBack.Body != "Goal 2" {
		t.Fatalf("the next hand-back: %+v %v", v.HandBack, err)
	}
}

// cockpitWorld is viewWorld with the personal agent pi-05 working in a hub
// directory and linked to a second Epic, session:b, whose lead has not
// written a view yet but whose lifecycle is recorded; pi-06 is linked to
// session:c. The agents of session:a run as agent processes 701 to 703.
func cockpitWorld(t *testing.T) (Env, string) {
	t.Helper()
	e := viewWorld(t)
	noOpenObligations(e)
	hub := t.TempDir()
	if err := os.MkdirAll(filepath.Join(hub, "work"), 0o700); err != nil {
		t.Fatal(err)
	}
	for h, pid := range map[core.Handle]int{"claude-01": 701, "claude-02": 702, "codex-03": 703} {
		r := recordOf(t, e, h)
		rSeed := seedOf(r)
		rSeed.AgentPID, rSeed.AgentSessionID = pid, "harness-"+string(h)
		put(t, e, rSeed)
	}
	r := recordOf(t, e, "pi-05")
	rSeed := seedOf(r)
	rSeed.Cwd, rSeed.AgentPID, rSeed.AgentSessionID = filepath.Join(hub, "work"), 705, "harness-pi-05"
	put(t, e, rSeed)
	put(t, e, seed{Handle: "claude-07", Kind: core.Claude, SessionID: "session:a", AgentPID: exitedPID, AgentSessionID: "harness-claude-07"})
	for _, l := range []core.Link{
		{Personal: core.SessionKey{Server: fakeServer, SessionID: "session:p"}, Epic: core.SessionKey{Server: fakeServer, SessionID: "session:b"}},
		{Personal: core.SessionKey{Server: fakeServer, SessionID: "session:q"}, Epic: core.SessionKey{Server: fakeServer, SessionID: "session:c"}},
	} {
		if err := e.Store.PutLink(l); err != nil {
			t.Fatal(err)
		}
	}
	for _, lc := range []store.EpicLifecycle{
		{SessionID: "session:a", Server: fakeServer, Name: "auth-refresh", State: store.EpicOpened, PersonalHandle: "pi-05"},
		{SessionID: "session:b", Server: fakeServer, Name: "billing", Dir: hub, State: store.EpicPartialStart, PersonalHandle: "pi-05", OpenOpID: "op-b"},
		{SessionID: "session:c", Server: fakeServer, Name: "secret", State: store.EpicOpened, PersonalHandle: "pi-06"},
	} {
		if err := e.Store.PutEpicLifecycle(lc); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.RecordProgress(context.Background(), Location{Block: "block:claude-01"}, ProgressReport{Summary: "quiet"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.RecordHandBackWith(context.Background(), Location{Block: "block:claude-01"}, HandBackRequest{Body: "## Review queue\nPR #3"}); err != nil {
		t.Fatal(err)
	}
	// The test process stands for whatever runs the command: by default no
	// agent's.
	e.Ancestors = func() ([]proc, error) { return []proc{{PID: fakePID + 9001}, {PID: fakePID + 9000}}, nil }
	return e, hub
}

func cockpitEnv(vars map[string]string) func(string) string {
	return func(k string) string { return vars[k] }
}

// A worker, the lead, a roleless agent, a harness
// session no hook adopted, a delegated shell under one, a child an agent started
// with its environment stripped, and a shell that names no personal agent
// are all refused the cockpit, with and without --session or a scope that
// would otherwise match; nothing is read for them.
func TestCockpitViewRefusesEveryoneButThePersonalScope(t *testing.T) {
	e, hub := cockpitWorld(t)
	ctx := context.Background()
	scoped := []CockpitViewRequest{{}, {Session: "session:a"}, {Session: "session:c"}, {Personal: "pi-05"}, {Personal: "pi-05", Session: "session:a"}, {Hub: hub}}
	for _, c := range []struct {
		name      string
		env       map[string]string
		ancestors []proc
		reqs      []CockpitViewRequest
		want      error
	}{
		{"an implementer's pane", map[string]string{"REX_BLOCK": "block:claude-02"}, nil, scoped, ErrRefused},
		{"a reviewer's tool shell", map[string]string{"CODEX_THREAD_ID": "harness-codex-03"}, nil, scoped, ErrRefused},
		{"a reviewer's tool shell in the personal pane", map[string]string{"CODEX_THREAD_ID": "harness-codex-03", "REX_BLOCK": "block:pi-05"}, nil, scoped, ErrRefused},
		{"a roleless agent", map[string]string{"REX_BLOCK": "block:claude-07"}, nil, scoped, ErrRefused},
		{"the lead", map[string]string{"REX_BLOCK": "block:claude-01"}, nil, scoped, ErrRefused},
		{"the lead's tool shell", map[string]string{"CLAUDE_CODE_SESSION_ID": "harness-claude-01"}, []proc{{PID: 701}}, scoped, ErrRefused},
		{"an unadopted claude -p", map[string]string{"CLAUDE_CODE_SESSION_ID": "nobody", "REX_BLOCK": "block:pi-05"}, nil, scoped, ErrRefused},
		{"a reviewer's session beside the personal agent's", map[string]string{"PI_SESSION_ID": "harness-pi-05", "CODEX_THREAD_ID": "harness-codex-03"}, []proc{{PID: 705}}, scoped, ErrRefused},
		{"a delegated shell under an implementer", map[string]string{"ME_LANE": "delegated"}, []proc{{PID: fakePID + 9001}, {PID: 702}, {PID: 1}}, scoped[3:], ErrRefused},
		{"env -i under an implementer", nil, []proc{{PID: fakePID + 9001}, {PID: 702}, {PID: 1}}, scoped[3:], ErrRefused},
		{"env -i under a roleless agent", nil, []proc{{PID: exitedPID}}, scoped[3:], ErrRefused},
		{"a shell naming a session with no Hub", nil, nil, scoped[1:3], ErrUsage},
		{"a shell naming an unknown agent", nil, nil, []CockpitViewRequest{{Personal: "pi-99"}}, ErrRefused},
	} {
		e := asCommand(e, cockpitEnv(c.env))
		if c.ancestors != nil {
			e.Ancestors = func() ([]proc, error) { return c.ancestors, nil }
		}
		for _, r := range c.reqs {
			b, err := e.ReadCockpitView(ctx, cockpitEnv(c.env), r)
			if !errors.Is(err, c.want) || b != nil {
				t.Errorf("%s %+v: %v, read %s; want %v", c.name, r, err, b, c.want)
			}
		}
	}
	// With no agent above it, that shell is refused for its lane alone: the
	// same shell with no ME_LANE is the user's, and reads.
	for _, r := range scoped[3:] {
		if user, err := e.ReadCockpitView(ctx, cockpitEnv(nil), r); err != nil || !strings.Contains(string(user), "session:a") {
			t.Errorf("the user %+v: %s %v", r, user, err)
		}
		if b, err := e.ReadCockpitView(ctx, cockpitEnv(map[string]string{"ME_LANE": "delegated"}), r); operatorReason(err) != GuardDelegated || b != nil {
			t.Errorf("a run in the delegated lane %+v: read %s %v", r, b, err)
		}
	}
	// The personal agent's own scope is its own: another hub, and an Epic
	// linked to another personal agent, are refused; --personal is only a
	// filter inside that scope (§4.2(8)), so another's handle reads the
	// empty subset, never that agent's Epics.
	for _, r := range []CockpitViewRequest{{Hub: t.TempDir()}, {Session: "session:c"}, {Session: "session:q"}, {Personal: "pi-06", Session: "session:c"}} {
		if _, err := asPane(e, "block:pi-05").ReadCockpitView(ctx, cockpitEnv(map[string]string{"REX_BLOCK": "block:pi-05"}), r); !errors.Is(err, ErrRefused) {
			t.Errorf("pi-05 reading %+v: %v", r, err)
		}
	}
	if b, err := asPane(e, "block:pi-05").ReadCockpitView(ctx, cockpitEnv(map[string]string{"REX_BLOCK": "block:pi-05"}), CockpitViewRequest{Personal: "pi-06"}); err != nil || !strings.Contains(string(b), `"epics": []`) {
		t.Errorf("pi-05 --personal pi-06: %s %v; want the empty subset", b, err)
	}
	// A shell with no agent names one even when only one personal agent is
	// live: being outside every agent is no grant by itself.
	gone := recordOf(t, e, "pi-06")
	put(t, e, departed(seedOf(gone), time.Now()))
	// With no Hub configured it reads no Hub's Epics, only its own
	// unlinked Epic worktrees (none here).
	if b, err := e.ReadCockpitView(ctx, cockpitEnv(nil), CockpitViewRequest{}); err != nil || !strings.Contains(string(b), `"epics": []`) || strings.Contains(string(b), `"slots"`) {
		t.Errorf("a bare shell with one personal agent live: %s %v; want no Epic", b, err)
	}
	put(t, e, seedOf(gone))
	// Gate 3 against the real process table: this test process is an
	// implementer's agent.
	real := e
	real.Ancestors = nil
	put(t, real, seed{Handle: "claude-08", Kind: core.Claude, Role: "implementer", SessionID: "session:a", AgentPID: os.Getpid()})
	if _, err := real.ReadCockpitView(ctx, cockpitEnv(nil), CockpitViewRequest{Personal: "pi-05"}); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "claude-08") {
		t.Errorf("a command under an implementer, by the real process table: %v", err)
	}
	r8 := recordOf(t, e, "claude-08")
	put(t, e, departed(seedOf(r8), time.Now()))
	// A Hub is read whole however many of its personal agents are live
	// (C26): none, and two, are no refusal.
	if b, err := e.ReadCockpitView(ctx, cockpitEnv(nil), CockpitViewRequest{Hub: t.TempDir()}); err != nil || !strings.Contains(string(b), `"epics": []`) {
		t.Errorf("a Hub with no live personal agent: %s %v", b, err)
	}
	r := recordOf(t, e, "pi-06")
	r.Cwd = hub
	put(t, e, seedOf(r))
	b, err := e.ReadCockpitView(ctx, cockpitEnv(nil), CockpitViewRequest{Hub: hub})
	var v CockpitView
	if err == nil {
		err = json.Unmarshal(b, &v)
	}
	if err != nil || len(v.Epics) != 3 || v.Personal != "" {
		t.Errorf("a Hub with two live personal agents: %+v %v", v, err)
	}
}

// The personal agent (even carrying an inherited ME_LANE=delegated), and the
// human outside Rex naming it by handle or by hub, read the summary of its
// linked Epics only, and one of them whole with --session: a view with its
// stored hand-back and lifecycle, or for an Epic whose lead has not
// written one, its lifecycle alone. Reading moves no mail.
func TestCockpitViewReadsOnlyThePersonalAgentsLinkedEpics(t *testing.T) {
	e, hub := cockpitWorld(t)
	ctx := context.Background()
	before := mailTree(t, e)
	for name, c := range map[string]struct {
		env map[string]string
		req CockpitViewRequest
	}{
		"its pane, delegated":    {map[string]string{"REX_BLOCK": "block:pi-05", "ME_LANE": "delegated"}, CockpitViewRequest{}},
		"its tool shell":         {map[string]string{"PI_SESSION_ID": "harness-pi-05"}, CockpitViewRequest{Personal: "pi-05", Hub: hub}},
		"outside Rex, by handle": {nil, CockpitViewRequest{Personal: "pi-05"}},
		"outside Rex, by hub":    {nil, CockpitViewRequest{Hub: hub}},
		"a plain Rex pane":       {map[string]string{"REX_BLOCK": "block:shell"}, CockpitViewRequest{Hub: hub}},
	} {
		on := asCommand(e, cockpitEnv(c.env))
		if c.env["PI_SESSION_ID"] != "" {
			// Its tool shell runs under its harness's process (pid 705).
			on.Ancestors = func() ([]proc, error) {
				return []proc{{PID: fakePID + 9001}, {PID: 705, Name: "pi"}, {PID: fakePID + 9000}}, nil
			}
		}
		b, err := on.ReadCockpitView(ctx, cockpitEnv(c.env), c.req)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var v CockpitView
		if err := json.Unmarshal(b, &v); err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, ep := range v.Epics {
			ids = append(ids, ep.SessionID)
		}
		slices.Sort(ids)
		if v.Personal != "pi-05" || v.SessionID != "session:p" || !slices.Equal(ids, []string{"session:a", "session:b"}) {
			t.Fatalf("%s: %+v", name, v)
		}
		for _, ep := range v.Epics {
			switch ep.SessionID {
			case "session:a":
				if !ep.HasView || ep.Name != "auth-refresh" || ep.HandBack == nil || ep.HandBack.Seq != 1 || ep.Lifecycle == nil || ep.Lifecycle.State != store.EpicHandBack {
					t.Errorf("%s: session:a %+v", name, ep)
				}
			case "session:b":
				if ep.HasView || ep.Name != "billing" || ep.Lifecycle == nil || ep.Lifecycle.State != store.EpicPartialStart || ep.HandBack != nil {
					t.Errorf("%s: session:b %+v", name, ep)
				}
			}
		}
	}
	b, err := e.ReadCockpitView(ctx, cockpitEnv(nil), CockpitViewRequest{Personal: "pi-05", Session: "session:a"})
	if err != nil {
		t.Fatal(err)
	}
	var v SessionView
	if err := json.Unmarshal(b, &v); err != nil || v.Session.SessionID != "session:a" || v.HandBack == nil || v.HandBack.Body != "## Review queue\nPR #3" || v.Lifecycle == nil || v.Lifecycle.State != store.EpicHandBack || len(v.Members) == 0 {
		t.Fatalf("session:a whole: %+v %v", v, err)
	}
	b, err = e.ReadCockpitView(ctx, cockpitEnv(nil), CockpitViewRequest{Hub: hub, Session: "session:b"})
	if err != nil {
		t.Fatal(err)
	}
	v = SessionView{}
	if err := json.Unmarshal(b, &v); err != nil || v.Session.Epic != "billing" || v.Lifecycle == nil || v.Lifecycle.OpenOpID != "op-b" || v.Members == nil || gapRefs(v.CoverageGaps, GapNoView) != nil || len(v.CoverageGaps) != 1 || v.CoverageGaps[0].Kind != GapNoView {
		t.Fatalf("session:b before its view: %s %v", b, err)
	}
	if after := mailTree(t, e); after != before {
		t.Fatal("reading the cockpit moved or wrote mail")
	}
	// The plain view carries the lifecycle too, for those it already lets read.
	b, err = e.ReadSessionView(ctx, Location{Block: "block:pi-05"}, "session:a")
	if err != nil || !strings.Contains(string(b), `"lifecycle":{"session_id":"session:a"`) {
		t.Fatalf("the view without --cockpit: %s %v", b, err)
	}
	if _, err := e.ReadSessionView(ctx, Location{Block: "block:pi-05"}, "session:b"); !errors.Is(err, ErrNoView) {
		t.Errorf("the plain view of an Epic with no view yet: %v", err)
	}
}

// The plain view keeps refusing an Epic's workers, and a roleless agent,
// another Epic's view and their own: the cockpit opened no way around it.
func TestSessionViewStillRefusesWorkersAcrossEpics(t *testing.T) {
	e, _ := cockpitWorld(t)
	ctx := context.Background()
	for _, h := range []string{"claude-02", "codex-03", "claude-07"} {
		for _, session := range []string{"", "session:a", "session:b", "session:c"} {
			if b, err := e.ReadSessionView(ctx, Location{Block: "block:" + h}, session); !errors.Is(err, ErrRefused) || b != nil {
				t.Errorf("%s reading %q: %v %s", h, session, err, b)
			}
		}
	}
}

// The lead is the control plane: its review traffic reaches
// view.control_plane, while mail between two workers it summoned stays a
// coverage gap, unread.
func TestSessionViewLeadIsTheControlPlane(t *testing.T) {
	e := viewWorld(t)
	noOpenObligations(e)
	ctx := context.Background()
	put(t, e, seed{Handle: "claude-07", Kind: core.Claude, Role: "implementer", SessionID: "session:a", Parent: "claude-01", Depth: 1})
	if err := e.AMQ.EnsureMailbox(ctx, e.Paths.Root(), "claude-07"); err != nil {
		t.Fatal(err)
	}
	review := sendID(t, e, "claude-01", "--to", "codex-03", "--kind", "review_request", "--subject", "review", "--body", "CONTROL: please review")
	report := sendID(t, e, "claude-07", "--to", "claude-01", "--kind", "status", "--notify", "wake", "--subject", "done", "--body", "CONTROL: done")
	peer := sendID(t, e, "codex-03", "--to", "claude-07", "--subject", "aside", "--body", "PEER: between workers")
	v, err := e.RecordProgress(ctx, Location{Block: "block:claude-01"}, ProgressReport{})
	if err != nil {
		t.Fatal(err)
	}
	if got := refs(v.ControlPlane); !slices.Contains(got, report) || !slices.Contains(got, review) || slices.Contains(got, peer) {
		t.Fatalf("control plane %v: want the report %s and the review %s, not the peer mail %s", got, report, review, peer)
	}
	if !slices.Contains(gapRefs(v.CoverageGaps, GapPeerBody), peer) {
		t.Fatalf("worker-to-worker mail is not a gap: %+v", v.CoverageGaps)
	}
}

// mail read caps and spills bodies itself (16 KiB, 0600 blob), so the
// lead's read by id returns each authorized body whole: a 20 KiB one
// is not cut to the view's excerpt first.
func TestSessionMessagesAreWhole(t *testing.T) {
	e := viewWorld(t)
	ctx := context.Background()
	long := "BIG:" + strings.Repeat("长文本 ", 20<<10/10)
	id := sendID(t, e, "claude-02", "--to", "codex-03", "--subject", "big", "--body", long)
	r, err := e.ReadSessionMessages(ctx, Location{Block: "block:claude-01"}, []string{id})
	if err != nil || len(r.Messages) != 1 {
		t.Fatalf("%+v %v", r, err)
	}
	if m := r.Messages[0]; m.Truncated || strings.TrimRight(m.Body, "\n") != long {
		t.Fatalf("read %d of %d bytes, truncated=%v", len(m.Body), len(long), m.Truncated)
	}
	if got := excerpt(amq.ThreadMessage{Body: long}); !got.Truncated || len([]rune(got.Body)) != viewExcerpt {
		t.Errorf("the stored view's excerpt is no longer bounded: %d runes", len([]rune(got.Body)))
	}
}

// Before the lead writes view.json, cockpitSession still populates
// goal_path and grant_path from a notarized grant (matching withStored),
// leaving goal_path empty for an asked-only grant and both empty when no grant
// exists.
func TestCockpitSessionIncludesGrantBeforeFirstView(t *testing.T) {
	e, hub := cockpitWorld(t)
	ctx := context.Background()

	// session:b has lifecycle.json and no view.json. Without a grant, both paths stay empty.
	raw, err := e.ReadCockpitView(ctx, cockpitEnv(nil), CockpitViewRequest{Hub: hub, Session: "session:b"})
	if err != nil {
		t.Fatal(err)
	}
	var bare SessionView
	if err := json.Unmarshal(raw, &bare); err != nil {
		t.Fatal(err)
	}
	if bare.GoalPath != "" || bare.GrantPath != "" || slices.Contains(bare.Sources, "grant.json") {
		t.Fatalf("without grant: goal=%q grant=%q sources=%v", bare.GoalPath, bare.GrantPath, bare.Sources)
	}

	// With a notarized grant carrying a contract, both goal_path and grant_path are populated.
	if _, err := e.Store.PutGrant(store.Grant{
		SessionID: "session:b", RelayedBy: "pi-05", RelayedAt: time.Now().UTC(),
		Asked: "fix it", Contract: "/me/epics/billing.md", ContractSHA256: "abc123",
	}); err != nil {
		t.Fatal(err)
	}
	raw, err = e.ReadCockpitView(ctx, cockpitEnv(nil), CockpitViewRequest{Hub: hub, Session: "session:b"})
	if err != nil {
		t.Fatal(err)
	}
	var withContract SessionView
	if err := json.Unmarshal(raw, &withContract); err != nil {
		t.Fatal(err)
	}
	if withContract.GoalPath != "/me/epics/billing.md" || withContract.GrantPath != e.Paths.GrantPath("session:b") {
		t.Fatalf("with contract grant: goal=%q grant=%q, want %q %q", withContract.GoalPath, withContract.GrantPath, "/me/epics/billing.md", e.Paths.GrantPath("session:b"))
	}
	if !slices.Contains(withContract.Sources, "lifecycle.json") || !slices.Contains(withContract.Sources, "grant.json") {
		t.Errorf("with contract grant sources: %v", withContract.Sources)
	}

	// Asked-only grant (no contract file): grant_path is populated, goal_path stays omitted.
	e2, hub2 := cockpitWorld(t)
	if _, err := e2.Store.PutGrant(store.Grant{
		SessionID: "session:b", RelayedBy: "pi-05", RelayedAt: time.Now().UTC(),
		Asked: "just fix it",
	}); err != nil {
		t.Fatal(err)
	}
	raw2, err := e2.ReadCockpitView(ctx, cockpitEnv(nil), CockpitViewRequest{Hub: hub2, Session: "session:b"})
	if err != nil {
		t.Fatal(err)
	}
	var askedOnly SessionView
	if err := json.Unmarshal(raw2, &askedOnly); err != nil {
		t.Fatal(err)
	}
	if askedOnly.GoalPath != "" || askedOnly.GrantPath != e2.Paths.GrantPath("session:b") {
		t.Fatalf("asked-only grant: goal=%q grant=%q", askedOnly.GoalPath, askedOnly.GrantPath)
	}
	if strings.Contains(string(raw2), `"goal_path"`) {
		t.Errorf("asked-only grant serialized empty goal_path: %s", raw2)
	}
}

// The list says what waits on the Operator, each with the command that comes
// next: a hand-back, a question until it is answered, an amendment until it is
// settled; an Epic that waits on nothing says so.
func TestTheListSaysWhatWaitsAndWhatComesNext(t *testing.T) {
	e, hub := cockpitWorld(t)
	dir, err := fsutil.ResolvePath(hub)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	hubKey := core.NewHubKey(fakeServer, dir)
	add := func(x store.HubInboxEntry) store.HubInboxEntry {
		t.Helper()
		x.Epic, x.HubKey, x.By, x.DedupeKey = "session:a", hubKey, "claude-01", fmt.Sprint("w", x.Kind, x.Subject, x.InReplyTo, x.Body)
		got, _, err := e.Store.AppendHubInbox(ctx, dir, x, e.now())
		if err != nil {
			t.Fatal(err)
		}
		switch got.Kind {
		case store.InboxHandBack:
			e.noteHandBackIntervention(ctx, "session:a", store.HandBackRef{Seq: got.HandBackSeq, Digest: fmt.Sprintf("sha256:hb%d", got.HandBackSeq), By: got.By, At: got.At}, &got, got.At)
		case store.InboxAttention:
			if err := e.noteInterventionOfAttention(ctx, "session:a", got); err != nil {
				t.Fatal(err)
			}
		}
		return got
	}
	waits := func() []EpicWait {
		t.Helper()
		epics := []CockpitEpic{{SessionID: "session:a"}, {SessionID: "session:b"}, {SessionID: "session:a", Lifecycle: &ShownLifecycle{State: store.EpicClosed}}}
		if err := e.WaitsOf(dir, false, epics); err != nil {
			t.Fatal(err)
		}
		if epics[1].Waits == nil || len(epics[1].Waits)+len(epics[2].Waits) != 0 {
			t.Errorf("an Epic that waits on nothing, and a closed one: %+v %+v", epics[1].Waits, epics[2].Waits)
		}
		return epics[0].Waits
	}
	before := len(waits())
	hb := add(store.HubInboxEntry{Kind: store.InboxHandBack, HandBackSeq: 2, Body: strings.Repeat("长", handBackTextMax+1)})
	q := add(store.HubInboxEntry{Kind: store.InboxAttention, Subject: attentionQuestion, Body: "Which one?", Choices: []string{"a", "b"}})
	got := waits()[before:]
	if len(got) != 2 || got[0].Kind != "hand_back" || got[0].Seq != hb.Seq || got[0].Next != "corex epic show session:a" || got[0].Text != strings.Repeat("长", handBackTextMax)+"…" {
		t.Fatalf("the hand-back: %+v", got)
	}
	if w := got[1]; w.Kind != "question" || w.Seq != q.Seq || w.Text != "Which one?" || len(w.Choices) != 2 || !strings.HasPrefix(w.Next, fmt.Sprintf("corex hub reply %d ", q.Seq)) {
		t.Errorf("the question: %+v", w)
	}
	// A question answered by targeted reply resolves while the hand-back stays open.
	add(store.HubInboxEntry{Kind: store.InboxOperator, InReplyTo: q.Seq, Body: "a"})
	e.resolveInterventionOfReply(ctx, "session:a", q, e.now())
	for _, w := range waits() {
		if w.Seq == q.Seq {
			t.Errorf("an answered question still waits: %+v", w)
		}
	}
	// Of a report it says what is blocked on the user, however far down, and
	// supersedes the prior hand-back.
	add(store.HubInboxEntry{Kind: store.InboxHandBack, HandBackSeq: 3, Body: strings.Repeat("Long.\n", handBackTextMax) + "## Blocked on me\n- The logo.\n\n## Found\nnone"})
	if w := waits(); len(w) != 1 || w[0].Text != "Blocked on me:\n- The logo." {
		t.Errorf("the report: %+v", w)
	}
	// Of a Hub the caller named, the next command names it too.
	named := []CockpitEpic{{SessionID: "session:a"}}
	if err := e.WaitsOf(dir, true, named); err != nil {
		t.Fatal(err)
	}
	for _, w := range named[0].Waits {
		if !strings.HasSuffix(w.Next, " --hub "+core.ShellWord(dir)) {
			t.Errorf("the next command loses the Hub: %+v", w)
		}
	}
}
