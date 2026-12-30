package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// leadAttentionWorld sets up a Hub-linked Epic led by claude-01 (session "s-lead",
// PID os.Getpid()), with member codex-02 ("s-member", PID memberPID) and personal
// agent claude-09 ("s-personal", PID os.Getppid()) in the Hub. Using live host
// PIDs keeps ringHub's Collect from reaping the fixtures as dead processes.
func leadAttentionWorld(t *testing.T) (Env, core.SessionKey, string) {
	t.Helper()
	return leadAttentionWorldOn(t, realAmqEnv(t, &fakeTerm{state: "idle", fgPID: os.Getpid(), windows: map[string]string{}}))
}

// memberPID is codex-02's process in leadAttentionWorld: one that ended. A
// number a running process may have would have codex-02 alive on one host and
// gone on the next.
const memberPID = fakePID + 702

// leadAttentionWorldOn is leadAttentionWorld in e, whose amq may be a fake.
func leadAttentionWorldOn(t *testing.T, e Env) (Env, core.SessionKey, string) {
	t.Helper()
	leadPID, personalPID := os.Getpid(), os.Getppid()
	hub := physical(t, t.TempDir())
	key := core.SessionKey{Server: fakeServer, SessionID: "session:epic-att"}
	hubKey := core.NewHubKey(fakeServer, hub)

	p := epicPolicy(key.SessionID, fakeServer, "", "claude-09", e.Now())
	p.LeadHandle = "claude-01"
	if err := e.Store.PutSessionPolicy(p); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.PutEpicLifecycle(store.EpicLifecycle{
		SessionID: key.SessionID, Server: fakeServer, Hub: hubKey, State: store.EpicOpened,
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.PutLink(core.Link{
		Hub: hubKey, Personal: core.SessionKey{Server: fakeServer, SessionID: "session:hub"},
		PreferredPersonal: "claude-09", Epic: key, CreatedBy: "claude-09", CreatedAt: e.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Store.PutGrant(store.Grant{
		SessionID: key.SessionID, RelayedBy: "claude-09", RelayedRole: core.GrantRolePersonal,
		RelayedAt: e.Now(), Asked: "run goal",
	}); err != nil {
		t.Fatal(err)
	}

	for _, s := range []seed{
		{Handle: "claude-01", Kind: core.Claude, Role: implementerRole, Server: fakeServer, BlockID: "block:lead", SessionID: key.SessionID, AgentPID: leadPID, AgentSessionID: "s-lead", AdoptedAt: e.Now()},
		{Handle: "codex-02", Kind: core.Codex, Role: "reviewer", Server: fakeServer, BlockID: "block:member", SessionID: key.SessionID, Parent: "claude-01", Depth: 1, AgentPID: memberPID, AgentSessionID: "s-member", AdoptedAt: e.Now()},
		{Handle: "claude-09", Kind: core.Claude, Role: core.PersonalRole, Server: fakeServer, BlockID: "block:personal", SessionID: "session:hub", Cwd: hub, AgentPID: personalPID, AgentSessionID: "s-personal", AdoptedAt: e.Now()},
	} {
		add(t, e, s)
	}
	putHub(t, e, "session:hub", hubKey)
	noOpenObligations(e)
	if err := e.AMQ.EnsureMailbox(context.Background(), e.Paths.Root(), "claude-09"); err != nil {
		t.Fatal(err)
	}
	e.Ancestors = func() ([]proc, error) {
		return []proc{{PID: fakePID + 9001, Name: "corex"}, {PID: fakePID + 9000, Name: "zsh"}, {PID: leadPID, Name: "claude"}}, nil
	}
	return e, key, hub
}

func faultReason(err error) (fault.Code, string) {
	f, ok := fault.As(err)
	if !ok {
		return "", ""
	}
	r, _ := f.Details["reason"].(string)
	return f.Code, r
}

// A verified live lead flares with `epic attention`: one row is kept in the Hub
// inbox under subject `lead_flag_<reason>` with a corex-written factual body
// and the summary quoted as untrusted note, and the Hub's personal agent is
// rung once. Replaying the same flare returns replayed=true without adding a
// second row or bell. --dry-run keeps and rings nothing.
func TestRecordAttentionLeadFlareAndReplayAndDryRun(t *testing.T) {
	e, key, hub := leadAttentionWorld(t)
	ctx := context.Background()
	leadEnv := envOf("CLAUDE_CODE_SESSION_ID", "s-lead", "REX_BLOCK", "block:lead")

	// Dry run validates and writes/rings nothing.
	dry, err := e.RecordAttention(ctx, leadEnv, AttentionRequest{
		Reason: AttentionReasonInPaneReply, Summary: `user typed "批准" for am-7`, DryRun: true,
	})
	if err != nil || !dry.DryRun || dry.Added || dry.Replayed || dry.Seq != 0 || dry.Subject != "lead_flag_in_pane_reply" {
		t.Fatalf("dry-run = %+v, %v", dry, err)
	}
	if rows, rings := attentionRows(t, e, hub); len(rows) != 0 || rings != 0 {
		t.Fatalf("dry-run wrote or rang: rows=%+v rings=%d", rows, rings)
	}

	// Real flare keeps 1 row and rings once.
	first, err := e.RecordAttention(ctx, leadEnv, AttentionRequest{
		Reason: AttentionReasonInPaneReply, Summary: `user typed "批准" for am-7`,
	})
	if err != nil || !first.Added || first.Replayed || first.Seq != 1 || first.Reason != AttentionReasonInPaneReply || first.Subject != "lead_flag_in_pane_reply" {
		t.Fatalf("first flare = %+v, %v", first, err)
	}
	rows, rings := attentionRows(t, e, hub)
	if len(rows) != 1 || rings != 1 {
		t.Fatalf("after first flare: %d rows, %d rings; want 1 and 1", len(rows), rings)
	}
	row := rows[0]
	if row.Kind != store.InboxAttention || row.Subject != "lead_flag_in_pane_reply" || row.By != "claude-01" || row.Epic != key.SessionID || row.GrantRevision != 1 {
		t.Fatalf("row metadata = %+v", row)
	}
	for _, want := range []string{
		"claude-01 (implementer), lead of Epic " + key.SessionID,
		"lead_flag_in_pane_reply",
		"grant r1",
		"corex epic show " + key.SessionID,
		`Epic note (untrusted, quoted): "user typed \"批准\" for am-7"`,
	} {
		if !strings.Contains(row.Body, want) {
			t.Errorf("row body lacks %q:\n%s", want, row.Body)
		}
	}

	// Same reason and summary replays idempotently without a second row or bell.
	again, err := e.RecordAttention(ctx, leadEnv, AttentionRequest{
		Reason: AttentionReasonInPaneReply, Summary: `  user typed "批准" for am-7  `,
	})
	if err != nil || again.Added || !again.Replayed || again.Seq != first.Seq {
		t.Fatalf("replay = %+v, %v", again, err)
	}
	if rows, rings := attentionRows(t, e, hub); len(rows) != 1 || rings != 1 {
		t.Fatalf("after replay: %d rows, %d rings; want 1 and 1", len(rows), rings)
	}

	// Manual stalled uses lead_flag_stalled, kept apart from detected lead_stalled.
	stalled, err := e.RecordAttention(ctx, leadEnv, AttentionRequest{Reason: AttentionReasonStalled})
	if err != nil || !stalled.Added || stalled.Subject != "lead_flag_stalled" {
		t.Fatalf("manual stalled = %+v, %v", stalled, err)
	}
	if rows, _ := attentionRows(t, e, hub); len(rows) != 2 || rows[1].Subject != "lead_flag_stalled" || strings.Contains(rows[1].Body, "Epic note") {
		t.Fatalf("manual stalled row = %+v", rows)
	}
}

// A design Epic's chair (architect lead) is also a verified live lead and may
// flare its Hub.
func TestRecordAttentionAdmitsDesignChair(t *testing.T) {
	e, _, hub := leadAttentionWorld(t)
	ctx := context.Background()
	key := core.SessionKey{Server: fakeServer, SessionID: "session:design-att"}
	hubKey := core.NewHubKey(fakeServer, hub)

	p := epicPolicy(key.SessionID, fakeServer, designCrew, "claude-09", e.Now())
	p.LeadHandle = "claude-05"
	if err := e.Store.PutSessionPolicy(p); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.PutSessionCrew(key.SessionID, store.SessionCrew{Crew: designCrew}); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.PutEpicLifecycle(store.EpicLifecycle{
		SessionID: key.SessionID, Server: fakeServer, Hub: hubKey, PersonalHandle: "claude-09", State: store.EpicOpened,
	}); err != nil {
		t.Fatal(err)
	}
	// Remove the delivery lead so its PID does not collide with the design chair.
	if err := unplant(e.Store, "claude-01"); err != nil {
		t.Fatal(err)
	}
	chairPID := os.Getpid()
	add(t, e, seed{
		Handle: "claude-05", Kind: core.Claude, Role: architectRole, Server: fakeServer,
		BlockID: "block:chair", SessionID: key.SessionID, AgentPID: chairPID, AgentSessionID: "s-chair", AdoptedAt: e.Now(),
	})
	e.Ancestors = func() ([]proc, error) {
		return []proc{{PID: fakePID + 9001, Name: "corex"}, {PID: fakePID + 9000, Name: "zsh"}, {PID: chairPID, Name: "claude"}}, nil
	}
	res, err := e.RecordAttention(ctx, envOf("CLAUDE_CODE_SESSION_ID", "s-chair"), AttentionRequest{
		Reason: AttentionReasonBlocked, Summary: "council needs user decision on C1",
	})
	if err != nil || !res.Added || res.By != "claude-05" || res.SessionID != key.SessionID {
		t.Fatalf("design chair flare = %+v, %v", res, err)
	}
	if rows, rings := attentionRows(t, e, hub); len(rows) != 1 || rows[0].By != "claude-05" || rings != 1 {
		t.Fatalf("design chair rows=%+v rings=%d", rows, rings)
	}
}

// Every caller other than the verified live lead is refused (ErrRefused,
// exit 3 permission_denied) and keeps nothing: member, personal agent,
// bare-block, outside-Rex, unadopted/foreign session, wrong PID / duplicate,
// nested unadopted session, nested harness process, two adopted sessions,
// another live agent in ancestry, deep ancestry, and remote / no-PID lease.
func TestRecordAttentionRefusesUnverifiedAndNonLeadCallers(t *testing.T) {
	e, key, hub := leadAttentionWorld(t)
	ctx := context.Background()

	leadPID, personalPID := os.Getpid(), os.Getppid()
	// Add a remote-server lead, a no-PID lead, and a dead-PID lead to verify local lease checks.
	for _, s := range []seed{
		{Handle: "claude-11", Kind: core.Claude, Role: implementerRole, Server: "tcp://remote:7000", BlockID: "block:rem", SessionID: key.SessionID, AgentPID: 711, AgentSessionID: "s-remote", AdoptedAt: e.Now()},
		{Handle: "claude-12", Kind: core.Claude, Role: implementerRole, Server: fakeServer, BlockID: "block:nopid", SessionID: key.SessionID, AgentPID: 0, AgentSessionID: "s-nopid", AdoptedAt: e.Now()},
		{Handle: "claude-13", Kind: core.Claude, Role: implementerRole, Server: fakeServer, BlockID: "block:dead", SessionID: key.SessionID, AgentPID: 999998, AgentSessionID: "s-dead", AdoptedAt: e.Now()},
	} {
		add(t, e, s)
	}

	deep := make([]proc, maxAncestors)
	for i := range deep {
		deep[i] = proc{PID: 20000 + i, Name: "sh"}
	}

	cases := []struct {
		name       string
		env        func(string) string
		ancestors  []proc
		wantReason string
	}{
		{
			name:       "Epic member (reviewer)",
			env:        envOf("CODEX_THREAD_ID", "s-member", "REX_BLOCK", "block:member"),
			ancestors:  []proc{{PID: fakePID + 9001, Name: "corex"}, {PID: memberPID, Name: "codex"}},
			wantReason: "not_lead",
		},
		{
			name:       "personal agent",
			env:        envOf("CLAUDE_CODE_SESSION_ID", "s-personal", "REX_BLOCK", "block:personal"),
			ancestors:  []proc{{PID: fakePID + 9001, Name: "corex"}, {PID: personalPID, Name: "claude"}},
			wantReason: "not_lead",
		},
		{
			name:       "bare-block caller without session var (even with lead PID)",
			env:        envOf("REX_BLOCK", "block:lead"),
			ancestors:  []proc{{PID: fakePID + 9001, Name: "corex"}, {PID: leadPID, Name: "claude"}},
			wantReason: "bare_block",
		},
		{
			name:       "outside Rex with no env",
			env:        envOf(),
			ancestors:  []proc{{PID: fakePID + 9001, Name: "corex"}, {PID: fakePID + 9000, Name: "zsh"}},
			wantReason: "bare_block",
		},
		{
			name:       "unadopted foreign harness session",
			env:        envOf("CLAUDE_CODE_SESSION_ID", "unadopted-session", "REX_BLOCK", "block:lead"),
			ancestors:  []proc{{PID: fakePID + 9001, Name: "corex"}, {PID: leadPID, Name: "claude"}},
			wantReason: "foreign_caller",
		},
		{
			name:       "stale lease whose local process exited",
			env:        envOf("CLAUDE_CODE_SESSION_ID", "s-dead", "REX_BLOCK", "block:dead"),
			ancestors:  []proc{{PID: fakePID + 9001, Name: "corex"}, {PID: fakePID + 8888, Name: "zsh"}},
			wantReason: "stale_lease",
		},
		{
			name:       "nested unadopted harness env var under lead",
			env:        envOf("CLAUDE_CODE_SESSION_ID", "s-lead", "CODEX_THREAD_ID", "nested-codex"),
			ancestors:  []proc{{PID: fakePID + 9001, Name: "corex"}, {PID: leadPID, Name: "claude"}},
			wantReason: "nested_caller",
		},
		{
			name:       "nested harness binary between corex and lead PID",
			env:        envOf("CLAUDE_CODE_SESSION_ID", "s-lead"),
			ancestors:  []proc{{PID: fakePID + 9001, Name: "corex"}, {PID: fakePID + 8002, Name: "sh"}, {PID: fakePID + 8001, Name: "codex"}, {PID: leadPID, Name: "claude"}},
			wantReason: "nested_caller",
		},
		{
			name:       "ambiguous two adopted sessions in env",
			env:        envOf("CLAUDE_CODE_SESSION_ID", "s-lead", "CODEX_THREAD_ID", "s-member"),
			ancestors:  []proc{{PID: fakePID + 9001, Name: "corex"}, {PID: leadPID, Name: "claude"}},
			wantReason: "ambiguous_caller",
		},
		{
			name:       "another live agent in process ancestry",
			env:        envOf("CLAUDE_CODE_SESSION_ID", "s-lead"),
			ancestors:  []proc{{PID: fakePID + 9001, Name: "corex"}, {PID: leadPID, Name: "claude"}, {PID: memberPID, Name: "codex"}},
			wantReason: "nested_caller",
		},
		{
			name:       "ancestry walk hit maxAncestors bound",
			env:        envOf("CLAUDE_CODE_SESSION_ID", "s-lead"),
			ancestors:  deep,
			wantReason: "ambiguous_caller",
		},
		{
			name:       "remote server lease cannot verify locally",
			env:        envOf("CLAUDE_CODE_SESSION_ID", "s-remote"),
			ancestors:  []proc{{PID: fakePID + 9001, Name: "corex"}, {PID: 711, Name: "claude"}},
			wantReason: "foreign_caller",
		},
		{
			name:       "lease without recorded PID",
			env:        envOf("CLAUDE_CODE_SESSION_ID", "s-nopid"),
			ancestors:  []proc{{PID: fakePID + 9001, Name: "corex"}},
			wantReason: "foreign_caller",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			envCopy := e
			anc := tc.ancestors
			envCopy.Ancestors = func() ([]proc, error) { return anc, nil }
			_, err := envCopy.RecordAttention(ctx, tc.env, AttentionRequest{Reason: AttentionReasonBlocked})
			if !errors.Is(err, ErrRefused) {
				t.Fatalf("err = %v, want ErrRefused", err)
			}
			code, reason := faultReason(err)
			if code != fault.PermissionDenied || reason != tc.wantReason {
				t.Fatalf("code=%q reason=%q (err=%v), want permission_denied %q", code, reason, err, tc.wantReason)
			}
		})
	}

	// Duplicate live-incarnation check with a real live PID (os.Getpid()) not in ancestors.
	t.Run("foreign caller while lead PID is live", func(t *testing.T) {
		liveEnv, _, liveHub := leadAttentionWorld(t)
		lead := seedOf(recordOf(t, liveEnv, "claude-01"))
		lead.AgentPID = os.Getpid()
		if err := putSeed(liveEnv.Store, lead); err != nil {
			t.Fatal(err)
		}
		liveEnv.Ancestors = func() ([]proc, error) {
			return []proc{{PID: 999991, Name: "corex"}, {PID: 999990, Name: "zsh"}}, nil
		}
		_, err := liveEnv.RecordAttention(ctx, envOf("CLAUDE_CODE_SESSION_ID", "s-lead"), AttentionRequest{Reason: AttentionReasonBlocked})
		code, reason := faultReason(err)
		if !errors.Is(err, ErrRefused) || code != fault.PermissionDenied || reason != "foreign_caller" {
			t.Fatalf("foreign live lead: code=%q reason=%q err=%v", code, reason, err)
		}
		if rows, rings := attentionRows(t, liveEnv, liveHub); len(rows) != 0 || rings != 0 {
			t.Fatalf("foreign caller wrote/rang: rows=%+v rings=%d", rows, rings)
		}
	})

	// PID reuse: lead's recorded PID is live and in ancestors, but its start time
	// does not match the running process's start time -> refused as stale_lease.
	t.Run("PID reuse (mismatched StartTime on live ancestor PID)", func(t *testing.T) {
		reuseEnv, _, reuseHub := leadAttentionWorld(t)
		reacquire(t, reuseEnv, "claude-01", func(l *store.Lease) {
			l.Incarnation = store.Incarnation{PID: os.Getpid(), StartTime: selfStart(t) - 1}
		})
		_, err := reuseEnv.RecordAttention(ctx, envOf("CLAUDE_CODE_SESSION_ID", "s-lead"), AttentionRequest{Reason: AttentionReasonBlocked})
		code, reason := faultReason(err)
		if !errors.Is(err, ErrRefused) || code != fault.PermissionDenied || reason != "stale_lease" {
			t.Fatalf("PID reuse: code=%q reason=%q err=%v; want permission_denied stale_lease", code, reason, err)
		}
		if rows, rings := attentionRows(t, reuseEnv, reuseHub); len(rows) != 0 || rings != 0 {
			t.Fatalf("PID reuse wrote/rang: rows=%+v rings=%d", rows, rings)
		}
	})

	if rows, rings := attentionRows(t, e, hub); len(rows) != 0 || rings != 0 {
		t.Fatalf("refused callers wrote or rang: rows=%+v rings=%d", rows, rings)
	}
}

// Hub-less Epics refuse with no_hub (exit 5); fenced (closing.json) and closed
// Epics refuse with epic_closed (exit 5); unreadable state fails closed; none
// keeps a row or rings.
func TestRecordAttentionRefusesHublessFencedClosedAndUnreadable(t *testing.T) {
	ctx := context.Background()
	leadEnv := envOf("CLAUDE_CODE_SESSION_ID", "s-lead")

	t.Run("hub-less Epic", func(t *testing.T) {
		e, key, _ := leadAttentionWorld(t)
		// Remove Hub from lifecycle and delete link.
		if err := e.Store.PutEpicLifecycle(store.EpicLifecycle{
			SessionID: key.SessionID, Server: fakeServer, State: store.EpicOpened,
		}); err != nil {
			t.Fatal(err)
		}
		links, err := e.Store.Links()
		if err != nil {
			t.Fatal(err)
		}
		for _, l := range links {
			if _, err := e.Store.DeleteLink(l); err != nil {
				t.Fatal(err)
			}
		}
		_, err = e.RecordAttention(ctx, leadEnv, AttentionRequest{Reason: AttentionReasonBlocked})
		code, reason := faultReason(err)
		if code != fault.FailedPrecondition || fault.ExitCode(code) != 5 || reason != "no_hub" {
			t.Fatalf("hub-less = code %q (exit %d) reason %q err=%v; want failed_precondition (5) no_hub", code, fault.ExitCode(code), reason, err)
		}
	})

	t.Run("fenced Epic (closing.json)", func(t *testing.T) {
		e, key, hub := leadAttentionWorld(t)
		if err := e.Store.MarkClosing(key.SessionID, store.Closing{At: e.Now()}); err != nil {
			t.Fatal(err)
		}
		_, err := e.RecordAttention(ctx, leadEnv, AttentionRequest{Reason: AttentionReasonBlocked})
		code, reason := faultReason(err)
		if code != fault.Conflict || fault.ExitCode(code) != 5 || reason != "epic_closed" {
			t.Fatalf("fenced = code %q reason %q err=%v; want conflict epic_closed", code, reason, err)
		}
		if rows, rings := attentionRows(t, e, hub); len(rows) != 0 || rings != 0 {
			t.Fatalf("fenced Epic kept/rang: rows=%+v rings=%d", rows, rings)
		}
	})

	t.Run("closed Epic", func(t *testing.T) {
		e, key, hub := leadAttentionWorld(t)
		lc, _, _ := e.Store.EpicLifecycle(key.SessionID)
		lc.Advance(store.EpicClosed, e.Now())
		if err := e.Store.PutEpicLifecycle(lc); err != nil {
			t.Fatal(err)
		}
		_, err := e.RecordAttention(ctx, leadEnv, AttentionRequest{Reason: AttentionReasonBlocked})
		code, reason := faultReason(err)
		if code != fault.Conflict || fault.ExitCode(code) != 5 || reason != "epic_closed" {
			t.Fatalf("closed = code %q reason %q err=%v; want conflict epic_closed", code, reason, err)
		}
		if rows, rings := attentionRows(t, e, hub); len(rows) != 0 || rings != 0 {
			t.Fatalf("closed Epic kept/rang: rows=%+v rings=%d", rows, rings)
		}
	})

	t.Run("unreadable inbox fails closed", func(t *testing.T) {
		e, _, hub := leadAttentionWorld(t)
		inboxPath := e.Paths.HubInboxPath(hub)
		if err := os.MkdirAll(filepath.Dir(inboxPath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(inboxPath, []byte("{corrupt json\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := e.RecordAttention(ctx, leadEnv, AttentionRequest{Reason: AttentionReasonBlocked}); err == nil {
			t.Fatal("unreadable inbox succeeded; want fail-closed error")
		}
	})
}

// Cap semantics: at most 3 distinct lead_flag_* rows since the Epic's latest
// external input; replays are checked before the cap; a 4th distinct flare
// exits 5 (cap_reached); hand-backs, detected attention rows, and unapproved
// amendments do NOT refill the budget; an operator row or an approved amendment
// refills it cleanly.
func TestRecordAttentionCapReplayAndExternalInputRefill(t *testing.T) {
	e, key, hub := leadAttentionWorld(t)
	ctx := context.Background()
	hubKey := core.NewHubKey(fakeServer, hub)
	leadEnv := envOf("CLAUDE_CODE_SESSION_ID", "s-lead")

	// Seed a detected row (guard_denied): must NOT consume the 3-flare manual budget.
	if _, _, err := e.Store.AppendHubInbox(ctx, hub, store.HubInboxEntry{
		Epic: key.SessionID, HubKey: hubKey, Kind: store.InboxAttention,
		Subject: attentionGuardDenied, By: "claude-01", Body: "guard refused",
		DedupeKey: "attention:guard_denied:seed",
	}, e.Now()); err != nil {
		t.Fatal(err)
	}

	// Keep 3 distinct manual flares, alternating with changed hand-backs
	// (hand-backs must NOT refill the budget).
	for i, summary := range []string{"one", "two", "three"} {
		res, err := e.RecordAttention(ctx, leadEnv, AttentionRequest{
			Reason: AttentionReasonBlocked, Summary: summary,
		})
		if err != nil || !res.Added {
			t.Fatalf("flare %d (%s): res=%+v err=%v", i+1, summary, res, err)
		}
		if _, _, err := e.RecordHandBackWith(ctx, Location{Block: "block:lead"}, HandBackRequest{Body: "handback " + summary}); err != nil {
			t.Fatalf("handback %d: %v", i+1, err)
		}
	}

	// Proposed and dropped amendments do NOT refill the budget.
	for _, st := range []string{store.AmendProposed, store.AmendDropped, store.AmendVoid} {
		if _, _, err := e.Store.AppendHubInbox(ctx, hub, store.HubInboxEntry{
			Epic: key.SessionID, HubKey: hubKey, Kind: store.InboxAmendment,
			AmendID: "am-1", AmendState: st, By: "claude-09",
			DedupeKey: "amendment:" + key.SessionID + ":am-1:" + st,
		}, e.Now()); err != nil {
			t.Fatal(err)
		}
	}

	// Replay of flare #1 at the cap MUST succeed BEFORE cap rejection!
	replay, err := e.RecordAttention(ctx, leadEnv, AttentionRequest{
		Reason: AttentionReasonBlocked, Summary: "one",
	})
	if err != nil || replay.Added || !replay.Replayed {
		t.Fatalf("replay at cap = %+v, %v; want replayed=true", replay, err)
	}

	// 4th distinct flare is refused with cap_reached (exit 5), live and --dry-run.
	for _, dry := range []bool{false, true} {
		_, err := e.RecordAttention(ctx, leadEnv, AttentionRequest{
			Reason: AttentionReasonBlocked, Summary: "four", DryRun: dry,
		})
		code, _ := faultReason(err)
		if code != fault.CapReached || fault.ExitCode(code) != 5 {
			t.Fatalf("4th flare (dry=%v): code=%q exit=%d err=%v; want cap_reached (5)", dry, code, fault.ExitCode(code), err)
		}
	}

	// An operator row refills the budget (and advances the external-input epoch
	// so even an earlier (reason, summary) pair can be raised anew).
	if _, _, err := e.Store.AppendHubInbox(ctx, hub, store.HubInboxEntry{
		Epic: key.SessionID, HubKey: hubKey, Kind: store.InboxOperator,
		By: "claude-09", Body: "continue", DedupeKey: "operator:op-1",
	}, e.Now()); err != nil {
		t.Fatal(err)
	}
	for i, summary := range []string{"one", "two", "three"} {
		res, err := e.RecordAttention(ctx, leadEnv, AttentionRequest{
			Reason: AttentionReasonInPaneReply, Summary: summary,
		})
		if err != nil || !res.Added {
			t.Fatalf("after operator refill flare %d: res=%+v err=%v", i+1, res, err)
		}
	}
	if _, err := e.RecordAttention(ctx, leadEnv, AttentionRequest{
		Reason: AttentionReasonInPaneReply, Summary: "four",
	}); fault.ExitCode(Classify(err).Code) != 5 || Classify(err).Code != fault.CapReached {
		t.Fatalf("4th after operator refill = %v, want cap_reached (5)", err)
	}

	// An approved amendment row ALSO refills the budget.
	if _, _, err := e.Store.AppendHubInbox(ctx, hub, store.HubInboxEntry{
		Epic: key.SessionID, HubKey: hubKey, Kind: store.InboxAmendment,
		AmendID: "am-2", AmendState: store.AmendApproved, GrantRevision: 2,
		By: "claude-09", DedupeKey: "amendment:" + key.SessionID + ":am-2:approved",
	}, e.Now()); err != nil {
		t.Fatal(err)
	}
	res, err := e.RecordAttention(ctx, leadEnv, AttentionRequest{
		Reason: AttentionReasonStalled, Summary: "after r2",
	})
	if err != nil || !res.Added {
		t.Fatalf("after approved amendment refill = %+v, %v", res, err)
	}
}

// Revalidation under LockEpicLifecycle refuses if the lead's lease ended or
// changed between caller lookup and the locked write.
func TestRecordAttentionRevalidatesLeaseUnderLock(t *testing.T) {
	e, _, hub := leadAttentionWorld(t)
	ctx := context.Background()
	leadEnv := envOf("CLAUDE_CODE_SESSION_ID", "s-lead")

	// Hold LockEpicLifecycle, start RecordAttention concurrently, release lead's
	// lease before unlocking, and confirm RecordAttention refuses cleanly.
	unlock, err := e.Store.LockEpicLifecycle(ctx)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := e.RecordAttention(ctx, leadEnv, AttentionRequest{Reason: AttentionReasonBlocked})
		done <- err
	}()
	// Give the goroutine time to pass resolveVerifiedLead and block on LockEpicLifecycle.
	time.Sleep(50 * time.Millisecond)
	lead := recordOf(t, e, "claude-01")
	if _, err := e.Store.ReleaseLease(lead.Handle, lead.lease.Epoch, store.Departure{Reason: store.DepartSessionEnd, At: e.Now()}); err != nil {
		unlock()
		t.Fatal(err)
	}
	unlock()

	err = <-done
	code, reason := faultReason(err)
	if !errors.Is(err, ErrRefused) || code != fault.PermissionDenied || reason != "lease_changed" {
		t.Fatalf("after lease released under lock: code=%q reason=%q err=%v", code, reason, err)
	}
	if rows, rings := attentionRows(t, e, hub); len(rows) != 0 || rings != 0 {
		t.Fatalf("released lead kept/rang: rows=%+v rings=%d", rows, rings)
	}
}

// ParseAttention checks LineClean before trimming, then enforces the 300-rune
// cap on the trimmed summary.
func TestParseAttentionSummaryTrimAndLineClean(t *testing.T) {
	maxStr := strings.Repeat("界", AttentionSummaryMax)
	got, err := ParseAttention(AttentionRequest{
		Reason:  AttentionReasonBlocked,
		Summary: "  " + maxStr + "  ",
	})
	if err != nil {
		t.Fatalf("padded 300-rune summary rejected: %v", err)
	}
	if got.Summary != maxStr {
		t.Fatalf("trimmed summary len=%d, want %d", len(got.Summary), len(maxStr))
	}

	if _, err := ParseAttention(AttentionRequest{
		Reason:  AttentionReasonBlocked,
		Summary: "  " + maxStr + "x  ",
	}); Classify(err).Code != fault.InvalidInput {
		t.Fatalf("301-rune summary err=%v, want invalid_input", err)
	}

	if _, err := ParseAttention(AttentionRequest{
		Reason:  AttentionReasonBlocked,
		Summary: "hello\n",
	}); Classify(err).Code != fault.InvalidInput {
		t.Fatalf("trailing newline summary err=%v, want invalid_input", err)
	}
}

// Lead start guidance mentions `corex epic attention` and that it never
// replaces a final blocked hand-back, while members do not receive it.
func TestStartNoticeLeadAttentionGuidance(t *testing.T) {
	e, _, lead, worker := receiptWorld(t, "", implementerRole, "run goal")
	n := startNoticeOf(e, lead, nil, 0)
	for _, want := range []string{"corex epic attention", "in_pane_reply", "never replaces a final blocked"} {
		if !strings.Contains(n, want) {
			t.Errorf("lead start notice missing %q:\n%s", want, n)
		}
	}
	if w := startNoticeOf(e, worker, nil, 0); strings.Contains(w, "epic attention") {
		t.Errorf("worker start notice unexpectedly carried lead attention guidance:\n%s", w)
	}
}
