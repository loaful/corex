package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// amqThat makes one of amq's commands fail while the file fail exists. The
// condition is a shell pattern over amq's argv: under amq itself a wrapper
// script applies it; under amq.Fake it names the fake's step that runs the
// same command, so the test's assertions run in both.
func amqThat(t *testing.T, e *Env, fail, condition string) {
	t.Helper()
	if f, ok := e.AMQ.(*amq.Fake); ok {
		step, known := map[string]string{
			`*" send "*`:        "send",
			`*" check "*`:       "wake check",
			`*" wake --root "*`: "wake start",
		}[condition]
		if !known {
			t.Fatalf("amqThat: no fake step for condition %s", condition)
		}
		e.AMQ = f.WithFail(func(op string, _ []string) error {
			if _, err := os.Stat(fail); err == nil && op == step {
				return fmt.Errorf("amq %s: injected failure", op)
			}
			return nil
		})
		return
	}
	script := filepath.Join(t.TempDir(), "amq.sh")
	text := "#!/bin/sh\nif [ -e '" + fail + "' ]; then case \" $* \" in " + condition + ") exit 1 ;; esac; fi\nexec '" + realBin(t, *e) + "' \"$@\"\n"
	if err := os.WriteFile(script, []byte(text), 0o700); err != nil {
		t.Fatal(err)
	}
	e.AMQ = realQueue(script)
}

func windowAgent(t *testing.T, e Env, h core.Handle, kind core.Kind, role string) agent {
	t.Helper()
	if err := e.AMQ.EnsureMailbox(context.Background(), e.Paths.Root(), string(h)); err != nil {
		t.Fatal(err)
	}
	r := seed{Handle: h, Kind: kind, Role: role, Server: "unix:///fake.sock", BlockID: "block:" + string(h), SessionID: "session:s", WindowID: "window:1", AgentPID: os.Getpid(), AgentSessionID: "s-" + string(h)}
	return plant(t, e, r)
}

func unreadOf(t *testing.T, e Env, h string) int {
	t.Helper()
	ids, err := amq.Unread(e.Paths.Root(), h)
	if err != nil {
		t.Fatal(err)
	}
	return len(ids)
}

func recordNamed(t *testing.T, e Env, h core.Handle) agent {
	t.Helper()
	recs, err := e.agents()
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range recs {
		if r.Handle == h {
			return r
		}
	}
	t.Fatalf("no record for %s", h)
	return agent{}
}

// One failed send must not leave an idle lead unaware that its peer left:
// nothing else would ever tell it.
func TestADepartureFinishesAfterItsMailFailed(t *testing.T) {
	e := realAmqEnv(t, &fakeTerm{})
	ctx := context.Background()
	fail := filepath.Join(t.TempDir(), "fail")
	if err := os.WriteFile(fail, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	windowAgent(t, e, "claude-orch-01", core.Claude, implementerRole)
	putLead(t, e, "session:s", "claude-orch-01")
	peer := windowAgent(t, e, "codex-reviewer-01", core.Codex, "reviewer")
	amqThat(t, &e, fail, `*" send "*`)

	if err := e.park(ctx, peer, store.DepartSessionEnd); err != nil {
		t.Fatalf("a failed notice must not fail the departure: %v", err)
	}
	if r := recordNamed(t, e, peer.Handle); r.Live() || r.unfinished() != departing {
		t.Fatalf("after the failed send: live=%v unfinished=%q", r.Live(), r.unfinished())
	}
	if err := e.Collect(ctx); err == nil {
		t.Fatal("collection hid that the departure is still unfinished")
	}
	if n := unreadOf(t, e, "claude-orch-01"); n != 0 {
		t.Fatalf("setup: %d messages arrived while send failed", n)
	}
	if err := os.Remove(fail); err != nil {
		t.Fatal(err)
	}
	if err := e.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	if n := unreadOf(t, e, "claude-orch-01"); n != 1 {
		t.Fatalf("the orchestrator got %d messages after the retry", n)
	}
	if r := recordNamed(t, e, peer.Handle); r.unfinished() != "" {
		t.Fatalf("the departure stayed unfinished: %q", r.unfinished())
	}
	if err := e.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	if n := unreadOf(t, e, "claude-orch-01"); n != 1 {
		t.Fatalf("a finished departure was told again: %d messages", n)
	}
}

// An ordinary tab has nothing to finish, whatever the mailers do.
func TestADepartureWithoutAnOrchestratorFinishesAtOnce(t *testing.T) {
	e := realAmqEnv(t, &fakeTerm{})
	windowAgent(t, e, "claude-01", core.Claude, "")
	peer := windowAgent(t, e, "codex-reviewer-01", core.Codex, "reviewer")
	if err := e.park(context.Background(), peer, store.DepartSessionEnd); err != nil {
		t.Fatal(err)
	}
	if r := recordNamed(t, e, peer.Handle); r.Live() || r.unfinished() != "" {
		t.Fatalf("live=%v unfinished=%q", r.Live(), r.unfinished())
	}
}

// An adoption that fails after its record is written is finished by the next
// hook, a tool call included: the agent still learns who it is.
func TestAnInterruptedAdoptionFinishesOnTheNextHook(t *testing.T) {
	term := &fakeTerm{state: "idle", label: "reviewer"}
	e := realAmqEnv(t, term)
	mate := windowAgent(t, e, "claude-01", core.Claude, "")
	term.windows = map[string]string{block: mate.WindowID, mate.BlockID: mate.WindowID}
	ctx := context.Background()
	loc := Location{Block: block}
	in := HookInput{SessionID: "s1", TranscriptPath: []byte(`"/tmp/t.jsonl"`)}

	// The waker cannot start: its injector's directory is a file.
	if err := os.MkdirAll(e.Paths.Home, 0o700); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(e.injector())
	if err := os.WriteFile(dir, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Hook(ctx, EventSessionStart, core.Codex, loc, in); err == nil {
		t.Fatal("setup: the adoption should fail")
	}
	rec, ok, _ := e.agentAt(block)
	if !ok || !rec.Live() || rec.unfinished() != adopting {
		t.Fatalf("after the failure: %+v", rec)
	}
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Depart(ctx, loc, HookInput{}) })

	r, err := e.Hook(ctx, EventPostTool, core.Codex, loc, in)
	if err != nil || !strings.Contains(r.Notice, "you are "+string(rec.Handle)) {
		t.Fatalf("the next hook must finish the adoption: %q %v", r.Notice, err)
	}
	if got := recordNamed(t, e, rec.Handle); got.unfinished() != "" {
		t.Fatalf("the adoption stayed unfinished: %q", got.unfinished())
	}
	if want := core.PaneLabel(rec.Handle, "reviewer", ""); term.label != want {
		t.Fatalf("pane label %q, want %q", term.label, want)
	}
	if !wakerLive(t, e, string(rec.Handle)) {
		t.Fatal("no waker after the adoption finished")
	}
	notes, err := e.Store.TakeWindowNotes(mate.Handle)
	if err != nil || len(notes) != 1 || !strings.Contains(notes[0], "joined") {
		t.Fatalf("the mate's notes: %q %v", notes, err)
	}
}

// An adoption repeated for an agent that already finished one tells nobody,
// even when an attempt fails and the next one has to come back to it.
func TestARepeatedAdoptionThatFailsIsNotAnArrival(t *testing.T) {
	term := &fakeTerm{state: "idle", label: "reviewer"}
	e := realAmqEnv(t, term)
	mate := windowAgent(t, e, "claude-01", core.Claude, "")
	term.windows = map[string]string{block: mate.WindowID, mate.BlockID: mate.WindowID}
	ctx := context.Background()
	loc := Location{Block: block}
	in := HookInput{SessionID: "s1"}
	first, err := e.Adopt(ctx, loc, core.Codex, in)
	if err != nil {
		t.Fatal(err)
	}
	clean := e // the cleanup must not meet the fault injected below
	t.Cleanup(func() { _ = clean.Depart(ctx, loc, HookInput{}) })
	if _, err := e.Store.TakeWindowNotes(mate.Handle); err != nil {
		t.Fatal(err)
	}
	if got := recordNamed(t, e, first.Agent.Handle); got.unfinished() != "" {
		t.Fatalf("a finished adoption is marked %q", got.unfinished())
	}
	fail := filepath.Join(t.TempDir(), "fail")
	if err := os.WriteFile(fail, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	amqThat(t, &e, fail, `*" check "*`)
	short, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if _, err := e.Adopt(short, loc, core.Codex, in); err == nil {
		t.Fatal("setup: the repeat should fail")
	}
	if got := recordNamed(t, e, first.Agent.Handle); !got.Adopted() {
		t.Fatalf("a failed repeat undid the adoption: %q", got.unfinished())
	}
	again, err := clean.Adopt(ctx, loc, core.Codex, in)
	if err != nil || !again.Known {
		t.Fatalf("repeat: %+v %v", again, err)
	}
	if notes, _ := e.Store.TakeWindowNotes(mate.Handle); len(notes) != 0 {
		t.Fatalf("a repeat told the window: %q", notes)
	}
}

// An agent whose adoption cannot finish has a mailbox: its hooks must keep
// announcing mail however long the waker stays down.
func TestAnUnfinishedAdoptionStillHearsItsMail(t *testing.T) {
	term := &fakeTerm{state: "idle"}
	e := realAmqEnv(t, term)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	loc := Location{Block: block}
	in := HookInput{SessionID: "s1", TranscriptPath: []byte(`"/tmp/t.jsonl"`)}
	if err := os.MkdirAll(e.Paths.Home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Dir(e.injector()), []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Hook(ctx, EventSessionStart, core.Codex, loc, in); err == nil {
		t.Fatal("setup: the adoption should fail")
	}
	rec, _, _ := e.agentAt(block)
	if err := os.WriteFile(filepath.Join(amq.Inbox(e.Paths.Root(), string(rec.Handle)), "m1.md"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, event := range []string{EventPostTool, EventPrompt} {
		r, err := e.Hook(ctx, event, core.Codex, loc, in)
		if err != nil || !strings.Contains(r.Notice, "unread") {
			t.Fatalf("%s: %q %v", event, r.Notice, err)
		}
		if err := e.Store.SetAnnounced(rec.Handle, nil, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
}

// who runs when a peer is silent, which may be because a waker cannot start.
// It must not hold the lock every tab's adoption needs for its whole budget.
func TestSupervisingAWindowHoldsTheLockBriefly(t *testing.T) {
	e := realAmqEnv(t, &fakeTerm{})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	r := windowAgent(t, e, "codex-reviewer-01", core.Codex, "reviewer")
	// A started waker exits at once, so it never comes up.
	flag := filepath.Join(t.TempDir(), "on")
	if err := os.WriteFile(flag, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	amqThat(t, &e, flag, `*" wake --root "*`)
	s := Session{server: r.Server, id: r.SessionID, windowOf: map[string]string{r.BlockID: r.WindowID}}
	start := time.Now()
	err := e.SuperviseSession(ctx, s)
	if took := time.Since(start); took > 2*superviseFor {
		t.Fatalf("held the lifecycle lock for %v", took)
	}
	if err == nil {
		t.Fatal("a waker that never came up was reported as fine")
	}
}

// One agent whose waker cannot start gives up its handle's lock after its own
// time, and the agents after it are still served.
func TestAWakerThatCannotStartCostsOnlyItsOwnAgent(t *testing.T) {
	e := realAmqEnv(t, &fakeTerm{})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	const stuck, second, third = "codex-reviewer-01", "codex-reviewer-02", "codex-reviewer-03"
	s := Session{windowOf: map[string]string{}}
	for _, h := range []core.Handle{stuck, second, third} {
		r := windowAgent(t, e, h, core.Codex, "reviewer")
		s.server, s.id, s.windowOf[r.BlockID] = r.Server, r.SessionID, r.WindowID
	}
	var held time.Duration
	e.AMQ = hookQueue{Queue: e.AMQ, beforeEnsure: func(ctx context.Context, h string) error {
		if h == stuck {
			start := time.Now()
			<-ctx.Done()
			held = time.Since(start)
			return ctx.Err()
		}
		if err := ctx.Err(); err != nil {
			return err // no turn was left for h
		}
		free, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		defer cancel()
		unlock, err := e.Store.LockHandle(free, stuck)
		if err != nil {
			t.Errorf("%s's lock is still held at %s's turn: %v", stuck, h, err)
			return nil
		}
		unlock()
		return nil
	}}
	err := e.SuperviseSession(ctx, s)
	if held == 0 || held > 2*superviseFor {
		t.Errorf("held the lock of %s for %v", stuck, held)
	}
	if err == nil || !strings.Contains(err.Error(), stuck) || strings.Contains(err.Error(), second) || strings.Contains(err.Error(), third) {
		t.Errorf("the error does not name %s alone: %v", stuck, err)
	}
	for _, h := range []string{second, third} {
		if !wakerLive(t, e, h) {
			t.Errorf("%s got no waker", h)
		}
	}
}

// slowly delays a call by d, or until its context ends.
func slowly(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// On a busy host amq may take longer than superviseFor to say that a waker is
// alive. That is no failure, and the look keeps no hook of the agent waiting.
func TestASlowLookAtHealthyWakersDoesNotFailASupervision(t *testing.T) {
	e := realAmqEnv(t, &fakeTerm{})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	s := Session{windowOf: map[string]string{}}
	for h, kind := range map[core.Handle]core.Kind{"codex-reviewer-01": core.Codex, "codex-reviewer-02": core.Codex, "pi-reviewer-01": core.Pi} {
		r := windowAgent(t, e, h, kind, "reviewer")
		s.server, s.id, s.windowOf[r.BlockID] = r.Server, r.SessionID, r.WindowID
		if err := e.ensureWaker(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	var looked atomic.Int64
	e.AMQ = hookQueue{Queue: e.AMQ,
		beforeWakeCheck: func(ctx context.Context, h string) error {
			looked.Add(1)
			free, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
			defer cancel()
			if unlock, err := e.Store.LockHandle(free, core.Handle(h)); err != nil {
				t.Errorf("the look at %s holds its lock: %v", h, err)
			} else {
				unlock()
			}
			return slowly(ctx, 4*superviseFor)
		},
		beforeEnsure: func(_ context.Context, h string) error {
			t.Errorf("the live waker of %s was taken for a dead one", h)
			return nil
		},
	}
	if err := e.SuperviseSession(ctx, s); err != nil {
		t.Fatalf("supervising slow healthy wakers failed: %v", err)
	}
	if n := looked.Load(); n != 3 {
		t.Fatalf("setup: looked at %d wakers, want 3", n)
	}
}

// Several wakers that each start late take longer than superviseFor together,
// and none of them has failed.
func TestSlowStartsDoNotUseUpOneAnothersTime(t *testing.T) {
	e := realAmqEnv(t, &fakeTerm{})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	handles := []core.Handle{"codex-reviewer-01", "codex-reviewer-02", "codex-reviewer-03", "codex-reviewer-04"}
	s := Session{windowOf: map[string]string{}}
	for _, h := range handles {
		r := windowAgent(t, e, h, core.Codex, "reviewer")
		s.server, s.id, s.windowOf[r.BlockID] = r.Server, r.SessionID, r.WindowID
	}
	e.AMQ = hookQueue{Queue: e.AMQ, beforeEnsure: func(ctx context.Context, _ string) error {
		return slowly(ctx, superviseFor/3)
	}}
	start := time.Now()
	if err := e.SuperviseSession(ctx, s); err != nil {
		t.Fatalf("supervising wakers that start late failed: %v", err)
	}
	if took := time.Since(start); took <= superviseFor {
		t.Fatalf("setup: the wakers took %v together, not longer than %v", took, superviseFor)
	}
	for _, h := range handles {
		if !wakerLive(t, e, string(h)) {
			t.Errorf("%s got no waker", h)
		}
	}
}

// An amq that never answers for one agent keeps no other waiting, even with all
// of the collect's time.
func TestALookThatNeverAnswersLeavesTheOthersTheirTurn(t *testing.T) {
	e := realAmqEnv(t, &fakeTerm{})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	const stuck, next = "codex-reviewer-01", "codex-reviewer-02"
	s := Session{windowOf: map[string]string{}}
	for _, h := range []core.Handle{stuck, next} {
		r := windowAgent(t, e, h, core.Codex, "reviewer")
		s.server, s.id, s.windowOf[r.BlockID] = r.Server, r.SessionID, r.WindowID
	}
	e.AMQ = hookQueue{Queue: e.AMQ, beforeWakeCheck: func(ctx context.Context, h string) error {
		if h == stuck {
			<-ctx.Done()
		}
		return ctx.Err()
	}}
	err := e.SuperviseSession(ctx, s)
	if err == nil || !strings.Contains(err.Error(), stuck) || strings.Contains(err.Error(), next) {
		t.Errorf("the error does not name %s alone: %v", stuck, err)
	}
	if !wakerLive(t, e, next) {
		t.Errorf("%s got no waker", next)
	}
}

// A waker that starts while the wrapper is replaced finds it executable: amq
// refuses an injector that is not, and the waker would never come up.
func TestTheInjectorWrapperIsExecutableWheneverItIsThere(t *testing.T) {
	e := realAmqEnv(t, &fakeTerm{})
	if err := e.prepareInjector(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func(moved Env) {
		for i := range 200 {
			moved.SelfBin = fmt.Sprintf("/bin/corex-%d", i)
			if err := moved.prepareInjector(); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}(e)
	path := e.injector()
	for {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			return
		default:
		}
		st, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != 0o700 {
			t.Fatalf("the wrapper was seen with mode %v", st.Mode())
		}
	}
}

// Pi has no Stop hook: settling is the end of its turn, so a lead's watcher
// that gave up comes back there.
func TestAPiLeadsWatcherComesBackWhenItSettles(t *testing.T) {
	term := &fakeTerm{state: "idle"}
	e := realAmqEnv(t, term)
	ctx := context.Background()
	started := filepath.Join(t.TempDir(), "started")
	self := filepath.Join(t.TempDir(), "self.sh")
	if err := os.WriteFile(self, []byte("#!/bin/sh\necho \"$*\" >>'"+started+"'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	e.SelfBin = self
	r := windowAgent(t, e, "pi-orch-01", core.Pi, implementerRole)
	putLead(t, e, "session:s", "pi-orch-01")
	r.BlockID = block
	if err := putSeed(e.Store, seedOf(r)); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Hook(ctx, EventSettle, core.Pi, Location{Block: block}, HookInput{SessionID: r.Session()}); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(3 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		b, _ := os.ReadFile(started)
		if strings.Contains(string(b), "supervise") {
			return
		}
		if time.Now().After(end) {
			t.Fatal("settling did not start the lead's supervisor")
		}
	}
}

// The role that briefs an agent is the one its record carries, which is the
// one every other rule reads: a pane's label is overwritten at adoption and a
// resumed session may land in a pane labelled for something else.
func TestAResumedAgentKeepsItsRoleWhateverThePaneSays(t *testing.T) {
	term := &fakeTerm{state: "idle", label: "orchestrator"}
	e := realAmqEnv(t, term)
	ctx := context.Background()
	loc := Location{Block: block}
	departed := time.Now().Add(-time.Hour)
	if err := e.AMQ.EnsureMailbox(ctx, e.Paths.Root(), "codex-01"); err != nil {
		t.Fatal(err)
	}
	if err := putSeed(e.Store, seed{Handle: "codex-01", Kind: core.Codex, Role: "reviewer", Server: "unix:///fake.sock", BlockID: "block:gone", AgentSessionID: "s1", DepartedAt: &departed}); err != nil {
		t.Fatal(err)
	}
	a, err := e.Adopt(ctx, loc, core.Codex, HookInput{SessionID: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Depart(ctx, loc, HookInput{}) })
	if a.Agent.Handle != "codex-01" || a.Role != "reviewer" {
		t.Fatalf("handle %s role %q", a.Agent.Handle, a.Role)
	}
}

func TestAwaitWaitsForTheAdoptionToFinish(t *testing.T) {
	term := &fakeTerm{state: "idle"}
	e := realAmqEnv(t, term)
	if err := putSeed(e.Store, seed{Handle: "codex-01", Kind: core.Codex, BlockID: block, Adopting: true}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	s, err := e.AwaitStartup(ctx, block, core.Codex)
	if err != nil || s.Status != core.StartupTimeout {
		t.Fatalf("got %+v %v", s, err)
	}
}

// An Epic's lead owns its session's task, so it hears of a departure from any
// tab of the session and from none outside it.
func TestALeadHearsOfADepartureAnywhereInItsSession(t *testing.T) {
	for _, c := range []struct {
		name                    string
		goalSession, goalWindow string
		peerSession, peerWindow string
		want                    int
	}{
		{"another tab", "session:s", "window:1", "session:s", "window:2", 1},
		{"another session", "session:s", "window:1", "session:t", "window:1", 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := realAmqEnv(t, &fakeTerm{})
			orch := windowAgent(t, e, "claude-orch-01", core.Claude, implementerRole)
			putLead(t, e, "session:s", "claude-orch-01")
			orch.SessionID, orch.WindowID = c.goalSession, c.goalWindow
			peer := windowAgent(t, e, "codex-reviewer-01", core.Codex, "reviewer")
			peer.SessionID, peer.WindowID = c.peerSession, c.peerWindow
			for _, r := range []seed{seedOf(orch), seedOf(peer)} {
				if err := putSeed(e.Store, r); err != nil {
					t.Fatal(err)
				}
			}
			if err := e.park(context.Background(), peer, store.DepartSessionEnd); err != nil {
				t.Fatal(err)
			}
			if n := unreadOf(t, e, "claude-orch-01"); n != c.want {
				t.Errorf("the lead got %d messages, want %d", n, c.want)
			}
		})
	}
}
