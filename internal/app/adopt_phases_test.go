package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// Adopt runs as Probe (Rex, unlocked), Commit (records, under the lifecycle
// lock), and Reconcile (mailbox, waker, labels, unlocked). These tests pin
// what each phase owes the next.

// A hook that dies after Commit leaves the lease adopting, with neither
// mailbox nor waker: the next hook finishes the adoption.
func TestAnAdoptionCutShortAfterItsCommitIsFinishedByTheNextHook(t *testing.T) {
	e := realAmqEnv(t, &fakeTerm{state: "idle"})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	loc := Location{Block: block}
	in := HookInput{SessionID: "s1"}
	p, err := e.probeAdoption(ctx, loc, core.Codex, in)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.commitAdoption(ctx, p, core.Codex, in); err != nil {
		t.Fatal(err)
	}
	rec, ok, err := e.agentAt(block)
	if err != nil || !ok || !rec.Live() || rec.Adopted() {
		t.Fatalf("after Commit alone: %+v ok=%v err=%v", rec, ok, err)
	}
	if _, err := os.Stat(amq.Inbox(e.Paths.Root(), string(rec.Handle))); err == nil || wakerLive(t, e, string(rec.Handle)) {
		t.Fatal("Commit made a mailbox or a waker: it runs no amq")
	}
	if _, err := e.Hook(ctx, EventPrompt, core.Codex, loc, in); err != nil {
		t.Fatal(err)
	}
	again, _, _ := e.agentAt(block)
	if !again.Adopted() || again.Handle != rec.Handle || again.lease.Epoch != rec.lease.Epoch || !wakerLive(t, e, string(rec.Handle)) {
		t.Fatalf("the next hook did not finish the adoption: %+v waker=%v", again, wakerLive(t, e, string(rec.Handle)))
	}
	if _, err := os.Stat(amq.Inbox(e.Paths.Root(), string(rec.Handle))); err != nil {
		t.Fatalf("no mailbox after the adoption finished: %v", err)
	}
}

// A waker slow to start costs its agent nothing: the agent is adopted and told
// who it is, within the hook's time. One that failed leaves the adoption to
// the next hook, whichever half of the time it failed in.
func TestAnAgentIsAdoptedWhileItsWakerStarts(t *testing.T) {
	failed := errors.New("the waker of codex-01 ended as it started")
	for name, tc := range map[string]struct {
		ensure  func(ctx context.Context, tries int) error
		adopted bool
	}{
		"slow to start": {func(ctx context.Context, _ int) error {
			<-ctx.Done()
			return fmt.Errorf("the waker of codex-01 %w: %w", amq.ErrStarting, ctx.Err())
		}, true},
		"amq slow to answer first": {func(ctx context.Context, tries int) error {
			if tries == 1 {
				<-ctx.Done()
				return ctx.Err()
			}
			return nil
		}, true},
		"failed": {func(context.Context, int) error { return failed }, false},
		"failed late": {func(ctx context.Context, _ int) error {
			<-ctx.Done()
			return failed
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			e := realAmqEnv(t, &fakeTerm{state: "idle"})
			tries := 0
			e.AMQ = hookQueue{Queue: e.AMQ, beforeEnsure: func(ctx context.Context, _ string) error {
				tries++
				return tc.ensure(ctx, tries)
			}}
			ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
			defer cancel()
			r, err := e.Hook(ctx, EventSessionStart, core.Codex, Location{Block: block}, HookInput{SessionID: "s1"})
			rec, _, rerr := e.agentAt(block)
			if rerr != nil || rec.Adopted() != tc.adopted {
				t.Fatalf("adopted %v (%v), want %v; the hook: %v", rec.Adopted(), rerr, tc.adopted, err)
			}
			if tc.adopted && (err != nil || !strings.Contains(r.Notice, "you are "+string(rec.Handle))) {
				t.Fatalf("the agent was not told who it is: %q %v", r.Notice, err)
			}
			if !tc.adopted && !errors.Is(err, failed) {
				t.Fatalf("the failure was not told: %v", err)
			}
		})
	}
}

// A probe's verdict that the incumbent is gone is about the lease it saw. A
// lease taken since (the incumbent came back, or a third pane took over) is
// not released on it: Commit refuses the stale probe.
func TestCommitRefusesATakeoverVerdictAboutAnOlderLease(t *testing.T) {
	term := &fakeTerm{state: "idle"}
	e := realAmqEnv(t, term)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	put(t, e, seed{Handle: "codex-01", Kind: core.Codex, BlockID: "block:old", SessionID: "session:s", AgentSessionID: "conv", AgentPID: exitedPID, AdoptedAt: time.Now()})
	in := HookInput{SessionID: "conv"}
	p, err := e.probeAdoption(ctx, Location{Block: block}, core.Codex, in)
	if err != nil {
		t.Fatal(err)
	}
	if p.holder == nil || !p.holder.gone {
		t.Fatalf("setup: the probe should find the incumbent (an exited pid) gone: %+v", p.holder)
	}
	// The incumbent's lease is taken again by another process before Commit.
	old, _, _ := e.agentOf("codex-01")
	l := *old.lease
	l.Incarnation.PID, l.BlockID = os.Getppid(), "block:third"
	if _, err := e.Store.AcquireLease(l, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := e.commitAdoption(ctx, p, core.Codex, in); err != errStaleProbe {
		t.Fatalf("Commit on a stale takeover verdict: %v, want errStaleProbe", err)
	}
	now, _, _ := e.agentOf("codex-01")
	if !now.Live() || now.BlockID != "block:third" {
		t.Fatalf("the newer lease was released or moved: %+v", now)
	}
}

// The waker is derived from the lease: reconciling a handle whose lease is
// gone retires its waker, and one whose lease is live brings it back,
// whichever order the adoption and the departure that raced ran in.
func TestReconcileWakerFollowsTheLease(t *testing.T) {
	e := realAmqEnv(t, &fakeTerm{state: "idle"})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := e.Adopt(ctx, Location{Block: block}, core.Codex, HookInput{SessionID: "s1"}); err != nil {
		t.Fatal(err)
	}
	killWaker(t, e, "codex-01")
	if _, err := e.reconcileWaker(ctx, "codex-01"); err != nil || !wakerLive(t, e, "codex-01") {
		t.Fatalf("a live lease's waker was not brought back: %v", err)
	}
	rec, _, _ := e.agentOf("codex-01")
	if _, err := e.Store.ReleaseLease(rec.Handle, rec.lease.Epoch, store.Departure{Reason: store.DepartSessionEnd, At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	// A late reconcile of the adoption that leased it runs after the release.
	if _, err := e.reconcileWaker(ctx, "codex-01"); err != nil || wakerLive(t, e, "codex-01") {
		t.Fatalf("a released lease kept its waker: %v", err)
	}
}

// An idle lead or narrator runs no hook, and an adoption whose hook ran out
// of time before its waker came up is finished only by the agent's next
// hook: the session watcher brings back both wakers on each look. One of a
// worker that finished its adoption, which its own Stop hook supervises, it
// brings back once a minute: a worker at rest ends no turn.
func TestTheSessionWatcherKeepsTheWakersNoHookWould(t *testing.T) {
	e, _, key := watcherWorld(t)
	add(t, e, seed{Handle: "codex-04", Kind: core.Codex, Role: "implementer", Server: fakeServer, SessionID: "session:s", BlockID: "block:u", AgentPID: os.Getpid(), AdoptedAt: e.Now(), Adopting: true})
	keepers := []agent{recordOf(t, e, "codex-01"), recordOf(t, e, "codex-02")}
	tracker := newAttentionRingTracker()
	look := func(worker bool) {
		t.Helper()
		if err := e.watchOnceWithTracker(context.Background(), key, keepers, tracker); err != nil {
			t.Fatal(err)
		}
		for h, want := range map[string]bool{"codex-01": true, "codex-02": true, "codex-03": worker, "codex-04": true} {
			if got := wakerLive(t, e, h); got != want {
				t.Errorf("%s waker live=%v after the watcher's look, want %v", h, got, want)
			}
		}
	}
	look(true)
	killWaker(t, e, "codex-01")
	killWaker(t, e, "codex-03")
	look(false)
	now := e.Now()
	e.Now = func() time.Time { return now.Add(watchRestEvery) }
	look(true)
}

// A look brings back the waker of one agent at rest, after all else it does:
// starting several would take the time its watchdog needs.
func TestALookBringsBackOneWakerAtRest(t *testing.T) {
	e, _, key, keepers := watchedSix(t)
	tracker := newAttentionRingTracker()
	for looks := range 6 {
		if err := e.watchOnceWithTracker(context.Background(), key, keepers, tracker); err != nil {
			t.Fatal(err)
		}
		live := 0
		for _, h := range []string{"codex-02", "codex-03", "codex-04", "codex-05", "codex-06"} {
			if wakerLive(t, e, h) {
				live++
			}
		}
		if want := min(looks+1, 5); live != want {
			t.Fatalf("%d wakers at rest live after %d looks, want %d", live, looks+1, want)
		}
	}
}

// An agent that leaves while its waker still starts has none to retire, and
// the waker comes up for nobody. The next collect stops it.
func TestACollectStopsAWakerThatCameUpAfterItsAgentLeft(t *testing.T) {
	e := realAmqEnv(t, &fakeTerm{state: "idle"})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	a, err := e.Adopt(ctx, Location{Block: block}, core.Codex, HookInput{SessionID: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	rec := a.Agent
	if err := e.park(ctx, rec, store.DepartSessionEnd); err != nil {
		t.Fatal(err)
	}
	if left := recordOf(t, e, rec.Handle); left.Live() || left.departure().Unfinished || wakerLive(t, e, string(rec.Handle)) {
		t.Fatalf("setup: the departure is not complete: %+v", left)
	}
	if _, _, err := e.AMQ.Ensure(ctx, e.waker(rec), e.Paths.Logs()); err != nil || !wakerLive(t, e, string(rec.Handle)) {
		t.Fatalf("setup: the late waker did not come up: %v", err)
	}
	if _, err := e.collect(ctx, func(agent) bool { return true }); err != nil {
		t.Fatal(err)
	}
	if wakerLive(t, e, string(rec.Handle)) {
		t.Error("the waker of an agent that left still runs after a collect")
	}
}

// A new process that takes over the lease of one that ended in the same block
// is not adopted before its waker follows, as any other is not: `agent await`
// and the watcher read that.
func TestANewProcessInItsBlockIsAdoptedOnlyOnceItsWakerFollows(t *testing.T) {
	e := realAmqEnv(t, &fakeTerm{state: "idle"})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	put(t, e, seed{Handle: "codex-01", Kind: core.Codex, BlockID: block, SessionID: "session:s", AgentSessionID: "conv", AgentPID: exitedPID, AdoptedAt: time.Now()})
	in := HookInput{SessionID: "conv"}
	p, err := e.probeAdoption(ctx, Location{Block: block}, core.Codex, in)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.commitAdoption(ctx, p, core.Codex, in); err != nil {
		t.Fatal(err)
	}
	if now := recordOf(t, e, "codex-01"); now.Adopted() || now.pid() == exitedPID {
		t.Fatalf("adopted=%v by pid %d with no waker yet", now.Adopted(), now.pid())
	}
	if _, err := e.Adopt(ctx, Location{Block: block}, core.Codex, in); err != nil {
		t.Fatal(err)
	}
	if now := recordOf(t, e, "codex-01"); !now.Adopted() || !wakerLive(t, e, "codex-01") {
		t.Fatalf("the finished adoption: adopted=%v, waker live=%v", now.Adopted(), wakerLive(t, e, "codex-01"))
	}
}

// Collection reads the records with no lock held. What it found past its
// reservation is forgotten only if the record read again under the lock is
// still past it: a handle resumed, or named afresh for a new identity, since
// the unlocked read is kept.
func TestCollectionForgetsOnlyWhatIsStillPastItsReservation(t *testing.T) {
	e := realAmqEnv(t, &fakeTerm{state: "idle"})
	ctx := context.Background()
	old := time.Now().Add(-ReserveFor - time.Hour)
	if err := e.Store.PutIdentity(store.Identity{Handle: "codex-09", Kind: core.Codex, FirstAdoptedAt: old}); err != nil {
		t.Fatal(err)
	}
	stale, _, _ := e.agentOf("codex-09")
	if !e.reservationOver(stale) {
		t.Fatal("setup: a never-placed identity adopted ReserveFor ago is past its reservation")
	}
	// The handle is named afresh before collection takes the lock.
	if err := e.Store.ForgetIdentity("codex-09"); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.PutIdentity(store.Identity{Handle: "codex-09", Kind: core.Codex, FirstAdoptedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := e.forgetIfOver(ctx, stale.Handle); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := e.agentOf("codex-09"); !ok {
		t.Fatal("the new identity of the handle was forgotten on a stale read")
	}
	if err := e.Store.PutIdentity(store.Identity{Handle: "codex-09", Kind: core.Codex, FirstAdoptedAt: old}); err != nil {
		t.Fatal(err)
	}
	if err := e.forgetIfOver(ctx, "codex-09"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := e.agentOf("codex-09"); ok {
		t.Fatal("an identity past its reservation was kept")
	}
}
