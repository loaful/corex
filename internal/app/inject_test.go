package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
)

// Finding 1 end-to-end: when a Claude pane has an old empty input box in
// scrollback above an active self-denying permission countdown dialog,
// Env.Inject must defer with agent_blocked and write zero bytes even when
// OSC 7501 is absent or stale idle/done.
func TestInjectBlocksClaudeCountdownShadowedByScrollbackBox(t *testing.T) {
	emptyFixture, err := os.ReadFile(filepath.Join("..", "detect", "testdata", "claude-empty.ansi"))
	if err != nil {
		t.Fatal(err)
	}
	countdown := "╌╌╌╌\n│ rm -rf /tmp/x\n╌╌╌╌\n" +
		"⚠ Claude Code will automatically block this request in 1:24, to avoid holding up an unattended session\n" +
		"Do you want to proceed?\n❯ 1. Yes\n  2. No\nEsc to cancel · Tab to amend\n"
	vt := string(emptyFixture) + "\n" + countdown

	for _, oscState := range []string{"", "idle", "done"} {
		name := oscState
		if name == "" {
			name = "absent"
		}
		t.Run("osc_"+name, func(t *testing.T) {
			term := &fakeTerm{
				state:   oscState,
				fgPID:   os.Getpid(),
				windows: map[string]string{"block:c": "window:1"},
				screens: map[string]string{"block:c": vt},
			}
			e := realAmqEnv(t, term)
			now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
			e.Now = func() time.Time { return now }
			e.Notify = func(Location, string, string) error { return nil }
			if err := putSeed(e.Store, seed{
				Handle: "claude-01", Kind: core.Claude, Server: fakeServer,
				BlockID: "block:c", SessionID: "session:s", WindowID: "window:1",
				AgentPID: term.fgPID, AdoptedAt: now,
			}); err != nil {
				t.Fatal(err)
			}
			if err := e.AMQ.EnsureMailbox(context.Background(), e.Paths.Root(), "claude-01"); err != nil {
				t.Fatal(err)
			}
			if err := amq.Send(context.Background(), e.AMQ, e.Paths.Root(), "human", "claude-01", "hi", "body"); err != nil {
				t.Fatal(err)
			}
			o := e.Inject(context.Background(), InjectRequest{Handle: "claude-01", Root: e.Paths.Root()})
			if o.Progress != core.Deferred || o.Code != "agent_blocked" {
				t.Fatalf("osc=%q: got %+v, want deferred/agent_blocked", oscState, o)
			}
			if len(term.writes) != 0 || len(term.keys) != 0 {
				t.Fatalf("osc=%q: typed into active permission countdown: writes=%v keys=%v", oscState, term.writes, term.keys)
			}
		})
	}
}

// Finding 2 narrowing: if a user replaces our unsubmitted doorbell with a draft
// after confirm's timeout capture and before eraseIfOurs captures to send
// ctrl+u, eraseIfOurs must abort without sending ctrl+u and report draft_in_box.
type eraseRaceTerm struct {
	*fakeTerm
	rmu           sync.Mutex
	targetBlock   string
	captureNum    int
	switchOnCall  int
	switchedDraft string
}

func (r *eraseRaceTerm) CaptureVT(ctx context.Context, blk string) (string, error) {
	if blk == r.targetBlock {
		r.rmu.Lock()
		r.captureNum++
		if r.captureNum == r.switchOnCall {
			r.fakeTerm.mu.Lock()
			r.fakeTerm.box = r.switchedDraft
			r.fakeTerm.mu.Unlock()
		}
		r.rmu.Unlock()
	}
	return r.fakeTerm.CaptureVT(ctx, blk)
}

func TestConfirmEraseAbortsWhenUserTypesBeforePreEraseCapture(t *testing.T) {
	ft := &fakeTerm{
		state:   "idle",
		submit:  false, // doorbell stays in box until confirm times out
		fgPID:   os.Getpid(),
		windows: map[string]string{block: "window:1"},
	}
	// Call 1: assessActivity(FullScreen) -> empty box.
	// Call 2: confirm timeout inspectBox -> sees our doorbell (DecideConfirm -> ClearOurText).
	// Call 3: eraseIfOurs fresh pre-erase CaptureVT -> user replaced doorbell with draft!
	rt := &eraseRaceTerm{
		fakeTerm:      ft,
		targetBlock:   block,
		switchOnCall:  3,
		switchedDraft: "user draft typed before erase",
	}
	e := realAmqEnv(t, ft)
	e.Rex = rt
	e.RexOn = func(string) Terminal { return rt }
	e.Notify = func(Location, string, string) error { return nil }
	if err := putSeed(e.Store, seed{
		Handle: "codex", Kind: core.Codex, Server: fakeServer,
		BlockID: block, SessionID: "session:s", WindowID: "window:1",
		AgentPID: ft.fgPID, AdoptedAt: e.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.AMQ.EnsureMailbox(context.Background(), e.Paths.Root(), "codex"); err != nil {
		t.Fatal(err)
	}
	if err := amq.Send(context.Background(), e.AMQ, e.Paths.Root(), "human", "codex", "hi", "body"); err != nil {
		t.Fatal(err)
	}
	o := e.Inject(context.Background(), InjectRequest{Handle: "codex", Root: e.Paths.Root()})
	if o.Progress != core.Deferred || o.Code != core.CodeDraftInBox {
		t.Fatalf("got %+v, want deferred/%s", o, core.CodeDraftInBox)
	}
	if len(ft.keys) != 0 {
		t.Fatalf("ctrl+u was sent despite user draft replacing doorbell: keys=%v", ft.keys)
	}
	if ft.box != "user draft typed before erase" {
		t.Fatalf("user draft mutated: got %q", ft.box)
	}
	if _, ok, err := e.Store.Pending(block); err != nil || ok {
		t.Fatalf("stale pending left set: ok=%v err=%v", ok, err)
	}
}

func sendPersonalNotify(t *testing.T, e Env, h core.Handle) {
	t.Helper()
	if _, _, err := e.post(context.Background(), Outgoing{
		Op:   core.Operation{Kind: core.OpNotify, System: true},
		From: h, To: []core.Handle{h},
		Args: []string{"--allow-self", "--kind", "status", "--notify", "wake", "--priority", core.PriorityNormal, "--labels", amq.SystemLabel, "--subject", "notify", "--body", "ping"},
	}); err != nil {
		t.Fatal(err)
	}
}

// Finding 3 (Personal stealth & unsupervised handles): a personal Stealth agent
// in its own Hub session (no orchestrator, no WatchSession) or an unsupervised
// handle under frozen OSC working (Case A: missing turn ledger; Case B: settled
// TurnIdle with unsubmitted doorbell loop) must escalate once to the desktop
// after StuckFor, never alarm during backed TurnWorking within MaxQuiet, and
// reset cleanly once mail is delivered or drained.
func TestInjectEscalatesStuckStealthPersonalAndUnsupervisedHandles(t *testing.T) {
	t.Run("Case A: personal stealth agent with frozen OSC working and no turn ledger", func(t *testing.T) {
		term := &fakeTerm{
			state:   "working",
			fgPID:   os.Getpid(),
			windows: map[string]string{"block:p": "window:1"},
		}
		e := realAmqEnv(t, term)
		now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		e.Now = func() time.Time { return now }
		var desktop []string
		e.Notify = func(_ Location, _, text string) error { desktop = append(desktop, text); return nil }
		panes := noticePanes(&e)

		if err := putSeed(e.Store, seed{
			Handle: "claude-01", Kind: core.Claude, Role: core.PersonalRole,
			Server: fakeServer, BlockID: "block:p", SessionID: "session:hub",
			WindowID: "window:1", AgentPID: term.fgPID, AdoptedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
		if err := e.AMQ.EnsureMailbox(context.Background(), e.Paths.Root(), "claude-01"); err != nil {
			t.Fatal(err)
		}
		sendPersonalNotify(t, e, "claude-01")
		arrivedAt(t, e, "claude-01", now)

		// First deferral at t=0: before StuckFor, zero desktop alerts.
		o1 := e.Inject(context.Background(), InjectRequest{Handle: "claude-01", Root: e.Paths.Root()})
		if o1.Progress != core.Deferred || o1.Code != core.CodeWorkingUnconfirmed {
			t.Fatalf("o1 = %+v, want deferred/working_unconfirmed", o1)
		}
		if len(desktop) != 0 {
			t.Fatalf("alerted before StuckFor: %v", desktop)
		}

		// After StuckFor: exactly one desktop alert, deduplicated on repeat retries.
		now = now.Add(core.StuckFor + 5*time.Second)
		o2 := e.Inject(context.Background(), InjectRequest{Handle: "claude-01", Root: e.Paths.Root()})
		if o2.Progress != core.Deferred || o2.Code != core.CodeWorkingUnconfirmed {
			t.Fatalf("o2 = %+v, want deferred/working_unconfirmed", o2)
		}
		now = now.Add(core.StuckFor)
		_ = e.Inject(context.Background(), InjectRequest{Handle: "claude-01", Root: e.Paths.Root()})
		if len(desktop) != 1 || !strings.Contains(desktop[0], "claude-01") || !strings.Contains(desktop[0], core.CodeWorkingUnconfirmed) {
			t.Fatalf("desktop = %v, want 1 alert naming claude-01 and working_unconfirmed", desktop)
		}
		wantPanes(t, panes, "block:p")

		// When OSC heals and mail delivers, the episode clears so a later stuck
		// episode can alert again.
		term.state = "idle"
		term.submit = true
		term.screens = map[string]string{"block:p": strings.Repeat("─", 40) + "\n❯ \n" + strings.Repeat("─", 40) + "\n"}
		o3 := e.Inject(context.Background(), InjectRequest{Handle: "claude-01", Root: e.Paths.Root()})
		if o3.Progress != core.Accepted {
			t.Fatalf("o3 = %+v, want accepted", o3)
		}
		if _, open, err := e.Store.Episode("block:p"); err != nil || open {
			t.Fatalf("episode stayed open after delivery: open=%v err=%v", open, err)
		}
	})

	t.Run("Case B: personal agy stealth agent with settled TurnIdle and frozen OSC working loops not_submitted", func(t *testing.T) {
		emptyRule := strings.Repeat("─", 40) + "\n> \n" + strings.Repeat("─", 40) + "\n"
		ft := &frozenAgyTerm{
			fakeTerm: &fakeTerm{
				fgPID:   os.Getpid(),
				windows: map[string]string{"block:p": "window:1"},
			},
			block:  "block:p",
			st:     rex.Status{State: "working", App: "antigravity"},
			empty:  emptyRule,
			submit: false,
		}
		e := realAmqEnv(t, ft.fakeTerm)
		e.Rex = ft
		e.RexOn = func(string) Terminal { return ft }
		now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		e.Now = func() time.Time { return now }
		var desktop []string
		e.Notify = func(_ Location, _, text string) error { desktop = append(desktop, text); return nil }

		if err := putSeed(e.Store, seed{
			Handle: "agy-01", Kind: core.Agy, Role: core.PersonalRole,
			Server: fakeServer, BlockID: "block:p", SessionID: "session:hub",
			WindowID: "window:1", AgentPID: ft.fgPID, AdoptedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
		rec := recordNamed(t, e, "agy-01")
		if err := e.Store.PutTurn("agy-01", store.TurnRecord{
			Seq: 1, Phase: core.TurnIdle, At: now.Add(-time.Minute),
			Incarnation: rec.lease.Incarnation, SessionID: rec.Session(),
		}); err != nil {
			t.Fatal(err)
		}
		if err := e.AMQ.EnsureMailbox(context.Background(), e.Paths.Root(), "agy-01"); err != nil {
			t.Fatal(err)
		}
		sendPersonalNotify(t, e, "agy-01")
		arrivedAt(t, e, "agy-01", now.Add(-core.StuckFor-5*time.Second))
		// Seed first not_submitted deferral 35s ago, as the mail arrived, then run a real unsubmitted Inject.
		if err := e.Store.RecordInject("agy-01", core.Outcome{Progress: core.Deferred, Code: "not_submitted"}, now.Add(-core.StuckFor-5*time.Second)); err != nil {
			t.Fatal(err)
		}
		o := e.Inject(context.Background(), InjectRequest{Handle: "agy-01", Root: e.Paths.Root()})
		if o.Progress != core.Deferred || o.Code != "not_submitted" {
			t.Fatalf("o = %+v, want deferred/not_submitted", o)
		}
		if len(desktop) != 1 || !strings.Contains(desktop[0], "agy-01") || !strings.Contains(desktop[0], "not_submitted") {
			t.Fatalf("desktop = %v, want 1 alert naming agy-01 and not_submitted", desktop)
		}
	})

	t.Run("backed TurnWorking within MaxQuiet never alerts stealth personal agent", func(t *testing.T) {
		term := &fakeTerm{
			state:   "working",
			fgPID:   os.Getpid(),
			windows: map[string]string{"block:p": "window:1"},
		}
		e := realAmqEnv(t, term)
		now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		e.Now = func() time.Time { return now }
		var desktop []string
		e.Notify = func(_ Location, _, text string) error { desktop = append(desktop, text); return nil }

		if err := putSeed(e.Store, seed{
			Handle: "claude-01", Kind: core.Claude, Role: core.PersonalRole,
			Server: fakeServer, BlockID: "block:p", SessionID: "session:hub",
			WindowID: "window:1", AgentPID: term.fgPID, AdoptedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
		rec := recordNamed(t, e, "claude-01")
		if err := e.Store.PutTurn("claude-01", store.TurnRecord{
			Seq: 1, Phase: core.TurnWorking, At: now,
			Incarnation: rec.lease.Incarnation, SessionID: rec.Session(),
		}); err != nil {
			t.Fatal(err)
		}
		if err := e.AMQ.EnsureMailbox(context.Background(), e.Paths.Root(), "claude-01"); err != nil {
			t.Fatal(err)
		}
		sendPersonalNotify(t, e, "claude-01")
		arrivedAt(t, e, "claude-01", now)

		o1 := e.Inject(context.Background(), InjectRequest{Handle: "claude-01", Root: e.Paths.Root()})
		now = now.Add(core.StuckFor + 10*time.Second) // still well within MaxQuiet
		o2 := e.Inject(context.Background(), InjectRequest{Handle: "claude-01", Root: e.Paths.Root()})
		if o1.Code != core.CodeAgentWorking || o2.Code != core.CodeAgentWorking {
			t.Fatalf("got o1=%+v o2=%+v, want agent_working", o1, o2)
		}
		if len(desktop) != 0 {
			t.Fatalf("false alert during backed TurnWorking within MaxQuiet: %v", desktop)
		}
	})

	t.Run("unsupervised non-stealth handle with no live lead escalates stuck delivery", func(t *testing.T) {
		term := &fakeTerm{
			state:   "working",
			fgPID:   os.Getpid(),
			windows: map[string]string{"block:u": "window:1"},
		}
		e := realAmqEnv(t, term)
		now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		e.Now = func() time.Time { return now }
		var desktop []string
		e.Notify = func(_ Location, _, text string) error { desktop = append(desktop, text); return nil }

		if err := putSeed(e.Store, seed{
			Handle: "codex-solo", Kind: core.Codex, Role: "",
			Server: fakeServer, BlockID: "block:u", SessionID: "session:solo",
			WindowID: "window:1", AgentPID: term.fgPID, AdoptedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
		if err := e.AMQ.EnsureMailbox(context.Background(), e.Paths.Root(), "codex-solo"); err != nil {
			t.Fatal(err)
		}
		if err := amq.Send(context.Background(), e.AMQ, e.Paths.Root(), "human", "codex-solo", "hi", "ping"); err != nil {
			t.Fatal(err)
		}
		arrivedAt(t, e, "codex-solo", now)

		_ = e.Inject(context.Background(), InjectRequest{Handle: "codex-solo", Root: e.Paths.Root()})
		now = now.Add(core.StuckFor + 5*time.Second)
		_ = e.Inject(context.Background(), InjectRequest{Handle: "codex-solo", Root: e.Paths.Root()})
		if len(desktop) != 1 || !strings.Contains(desktop[0], "codex-solo") || !strings.Contains(desktop[0], core.CodeWorkingUnconfirmed) {
			t.Fatalf("desktop = %v, want 1 alert for unsupervised codex-solo", desktop)
		}
	})

}

// A consultant is supervised by no watchdog (RoleCaps), so inject-time
// stuck-delivery escalation covers it even in a session whose lead is live,
// while a crew member there is left to the lead's watchPeer loop.
func TestInjectEscalatesStuckConsultantBesideALiveLead(t *testing.T) {
	term := &fakeTerm{fgPID: os.Getpid()}
	e := fixture(t, term)
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	for _, s := range []seed{
		{Handle: "claude-01", Kind: core.Claude, Role: implementerRole, BlockID: "block:o", WindowID: "window:1"},
		{Handle: "codex-02", Kind: core.Codex, Role: "implementer", BlockID: "block:i", WindowID: "window:2"},
		{Handle: "agy-03", Kind: core.Agy, Role: core.ConsultantRole, BlockID: "block:c", WindowID: "window:3"},
	} {
		s.Server, s.SessionID, s.AgentPID, s.AdoptedAt = fakeServer, "$led", term.fgPID, now
		if err := putSeed(e.Store, s); err != nil {
			t.Fatal(err)
		}
	}
	putLead(t, e, "$led", "claude-01")
	if e.shouldEscalateFromInject(recordNamed(t, e, "codex-02")) {
		t.Fatal("crew member beside a live lead escalated from inject; its lead's watchdog owns it")
	}
	if !e.shouldEscalateFromInject(recordNamed(t, e, "agy-03")) {
		t.Fatal("consultant beside a live lead did not escalate from inject; no watchdog supervises it")
	}
}
