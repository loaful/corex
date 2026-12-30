package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fsutil"
	"github.com/loaful/corex/internal/store"
)

// placeLead lists the lead's pane in its session, so a look that succeeds
// finds the lead where it runs.
func placeLead(term *fakeTerm, session string) {
	term.mu.Lock()
	defer term.mu.Unlock()
	term.windows["block:lead"] = "window:epic"
	if term.sessions == nil {
		term.sessions = map[string]string{}
	}
	term.sessions["window:epic"] = session
}

func openDegradedInterventions(st store.EpicState) []store.Intervention {
	var out []store.Intervention
	for _, it := range st.Interventions {
		if it.Kind == store.InterventionReconcilerDegraded && it.Status == store.InterventionOpen {
			out = append(out, it)
		}
	}
	return out
}

func allDegradedInterventions(st store.EpicState) []store.Intervention {
	var out []store.Intervention
	for _, it := range st.Interventions {
		if it.Kind == store.InterventionReconcilerDegraded {
			out = append(out, it)
		}
	}
	return out
}

// HubSupervisor never permanently exits on transient Rex failures: it isolates
// failures and exponential backoff per session, publishes explicit
// checked_at + TTL health onto EpicState, opens/resolves reconciler_degraded,
// and survives restarts without duplicating open degraded interventions.
func TestHubSupervisorIsolationBackoffHealthAndRecovery(t *testing.T) {
	wasEvery, wasBase, wasMax := watchEvery, supervisorBaseBackoff, supervisorMaxBackoff
	watchEvery = time.Millisecond
	supervisorBaseBackoff = 2 * time.Millisecond
	supervisorMaxBackoff = 8 * time.Millisecond
	t.Cleanup(func() {
		watchEvery = wasEvery
		supervisorBaseBackoff = wasBase
		supervisorMaxBackoff = wasMax
	})

	t.Run("survives repeated Rex failures without exiting and publishes health TTL", func(t *testing.T) {
		e, key, hub := leadAttentionWorld(t)
		term := e.Rex.(*fakeTerm)
		term.listErr = errors.New("rex: no server")
		var looks atomic.Int32
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		term.listing = func(string) {
			if looks.Add(1) >= 15 {
				cancel()
			}
		}
		err := e.RunSupervisor(ctx, hub)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("supervisor exited early with %v after %d looks, want context.Canceled", err, looks.Load())
		}
		if got := looks.Load(); got < 15 {
			t.Fatalf("looks = %d, want >= 15 (supervisor must not permanently give up after 12 failures)", got)
		}
		if rows, _ := attentionRows(t, e, hub); len(rows) != 0 {
			t.Fatalf("rows=%+v, want zero watcher_stopped rows", rows)
		}
		st, ok, err := e.Store.EpicStateOf(key.SessionID)
		if err != nil || !ok {
			t.Fatalf("EpicStateOf: ok=%v err=%v", ok, err)
		}
		if st.Health == nil || st.Health.RexReachable || st.Health.TTLSeconds != int(SupervisorHealthTTL/time.Second) || st.Health.CheckedAt.IsZero() {
			t.Fatalf("Health = %+v, want RexReachable=false TTL=%d CheckedAt!=0", st.Health, int(SupervisorHealthTTL/time.Second))
		}
		if !strings.Contains(st.Health.DegradedReason, "rex: no server") {
			t.Fatalf("DegradedReason = %q, want rex: no server", st.Health.DegradedReason)
		}
		open := openDegradedInterventions(st)
		if len(open) != 1 || open[0].Audience.Tier != store.TierHumanOnly {
			t.Fatalf("open reconciler_degraded = %+v, want 1 human_only intervention", open)
		}
		// EpicStateView exposes Health verbatim.
		v, err := e.EpicStateOf(key.SessionID)
		if err != nil || v.Health == nil || v.Health.RexReachable || v.Health.TTLSeconds != int(SupervisorHealthTTL/time.Second) {
			t.Fatalf("EpicStateView.Health = %+v err=%v", v.Health, err)
		}
	})

	t.Run("isolates session failure and backoff within the same Hub", func(t *testing.T) {
		e, keyA, hub := leadAttentionWorld(t)
		now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
		e.Now = func() time.Time { return now }

		// Put Epic A on server-a (broken) and Epic B on server-b (healthy).
		lcA, _, err := e.Store.EpicLifecycle(keyA.SessionID)
		if err != nil {
			t.Fatal(err)
		}
		lcA.Server = "server-a"
		if err := e.Store.PutEpicLifecycle(lcA); err != nil {
			t.Fatal(err)
		}
		lcB := store.EpicLifecycle{
			SessionID: "session:epic-b", Server: "server-b", Name: "epic-b",
			Hub: core.NewHubKey("server-b", hub), PersonalHandle: "claude-09", State: store.EpicOpened, OpenedAt: now.Add(-time.Minute),
		}
		if err := e.Store.PutEpicLifecycle(lcB); err != nil {
			t.Fatal(err)
		}
		pB := epicPolicy("session:epic-b", "server-b", "epic-b", "claude-09", now)
		pB.LeadHandle = "claude-02"
		if err := e.Store.PutSessionPolicy(pB); err != nil {
			t.Fatal(err)
		}
		add(t, e, seed{
			Handle: "claude-02", Kind: core.Claude, Role: implementerRole,
			Server: "server-b", SessionID: "session:epic-b", BlockID: "block:lead-b",
			AgentPID: os.Getpid(), AdoptedAt: now,
		})
		termA := &fakeTerm{listErr: errors.New("rex: server-a down"), windows: map[string]string{}}
		termB := &fakeTerm{
			state: "idle", fgPID: os.Getpid(),
			windows:  map[string]string{"block:lead-b": "window:b"},
			sessions: map[string]string{"window:b": "session:epic-b"},
		}
		var looksA, looksB atomic.Int32
		termA.listing = func(string) { looksA.Add(1) }
		termB.listing = func(string) { looksB.Add(1) }
		e.RexOn = func(server string) Terminal {
			switch server {
			case "server-a":
				return termA
			case "server-b":
				return termB
			default:
				return e.Rex
			}
		}

		supervisorBaseBackoff = 10 * time.Second
		supervisorMaxBackoff = 60 * time.Second
		active, err := e.supervisedSessions(hub)
		if err != nil || len(active) != 2 {
			t.Fatalf("supervisedSessions = %+v err=%v, want 2 sessions", active, err)
		}
		states := map[core.SessionKey]*sessionSupervisorState{}
		tracker := newAttentionRingTracker()

		// Pass 1: A fails and enters 10s backoff; B succeeds.
		if err := e.superviseOnce(context.Background(), hub, active, states, tracker); err != nil {
			t.Fatal(err)
		}
		looksBPass1 := looksB.Load()
		// Pass 2 at +1s: A is skipped due to per-session backoff; B runs again!
		now = now.Add(time.Second)
		if err := e.superviseOnce(context.Background(), hub, active, states, tracker); err != nil {
			t.Fatal(err)
		}
		if looksA.Load() != 1 || looksBPass1 == 0 || looksB.Load() <= looksBPass1 {
			t.Fatalf("looksA=%d looksB(pass1=%d, pass2=%d), want A=1 (backed off) and B advancing independently", looksA.Load(), looksBPass1, looksB.Load())
		}
		stA, okA, err := e.Store.EpicStateOf(keyA.SessionID)
		if err != nil || !okA || stA.Health == nil || stA.Health.RexReachable {
			t.Fatalf("Epic A state = %+v ok=%v err=%v, want degraded", stA.Health, okA, err)
		}
		if len(openDegradedInterventions(stA)) != 1 {
			t.Fatalf("Epic A open degraded = %+v, want 1", openDegradedInterventions(stA))
		}
		stB, okB, err := e.Store.EpicStateOf("session:epic-b")
		if err != nil || !okB || stB.Health == nil || !stB.Health.RexReachable || stB.Health.LastReconciledAt == nil {
			t.Fatalf("Epic B state = %+v ok=%v err=%v, want healthy", stB.Health, okB, err)
		}
		if len(allDegradedInterventions(stB)) != 0 {
			t.Fatalf("Epic B degraded = %+v, want 0", allDegradedInterventions(stB))
		}
	})

	t.Run("recovery resolves reconciler_degraded and restarts preserve LastReconciledAt", func(t *testing.T) {
		e, key, hub := leadAttentionWorld(t)
		term := e.Rex.(*fakeTerm)
		placeLead(term, key.SessionID)
		now := time.Date(2026, 12, 30, 13, 0, 0, 0, time.UTC)
		e.Now = func() time.Time { return now }
		active := []core.SessionKey{key}
		states := map[core.SessionKey]*sessionSupervisorState{}
		tracker := newAttentionRingTracker()

		// Pass 1: healthy reconcile sets LastReconciledAt = t0.
		t0 := now
		if err := e.superviseOnce(context.Background(), hub, active, states, tracker); err != nil {
			t.Fatal(err)
		}
		st, _, err := e.Store.EpicStateOf(key.SessionID)
		if err != nil || st.Health == nil || !st.Health.RexReachable || st.Health.LastReconciledAt == nil || !st.Health.LastReconciledAt.Equal(t0) {
			t.Fatalf("healthy pass: %+v err=%v", st.Health, err)
		}

		// Pass 2: outage starts -> opens one reconciler_degraded, keeps LastReconciledAt = t0.
		now = now.Add(time.Minute)
		term.listErr = errors.New("rex: transient outage 1")
		if err := e.superviseOnce(context.Background(), hub, active, states, tracker); err != nil {
			t.Fatal(err)
		}
		// Simulate supervisor process restart mid-outage (fresh states map).
		now = now.Add(time.Minute)
		term.listErr = errors.New("rex: transient outage 1 still down")
		restartedStates := map[core.SessionKey]*sessionSupervisorState{}
		if err := e.superviseOnce(context.Background(), hub, active, restartedStates, newAttentionRingTracker()); err != nil {
			t.Fatal(err)
		}
		st, _, err = e.Store.EpicStateOf(key.SessionID)
		if err != nil {
			t.Fatal(err)
		}
		if st.Health == nil || st.Health.LastReconciledAt == nil || !st.Health.LastReconciledAt.Equal(t0) {
			t.Fatalf("restart wiped LastReconciledAt: %+v, want %s", st.Health, t0)
		}
		if open := openDegradedInterventions(st); len(open) != 1 || !strings.Contains(open[0].Summary, "still down") {
			t.Fatalf("open degraded after restart = %+v, want exactly 1 updated intervention", open)
		}

		// Pass 3: recovery resolves reconciler_degraded with reason "recovered".
		now = now.Add(time.Minute)
		tRec := now
		term.listErr = nil
		restartedStates[key].nextTry = time.Time{}
		if err := e.superviseOnce(context.Background(), hub, active, restartedStates, newAttentionRingTracker()); err != nil {
			t.Fatal(err)
		}
		st, _, err = e.Store.EpicStateOf(key.SessionID)
		if err != nil {
			t.Fatal(err)
		}
		if st.Health == nil || !st.Health.RexReachable || st.Health.DegradedReason != "" || st.Health.LastReconciledAt == nil || !st.Health.LastReconciledAt.Equal(tRec) {
			t.Fatalf("recovered health = %+v, want reachable at %s", st.Health, tRec)
		}
		all := allDegradedInterventions(st)
		if len(all) != 1 || all[0].Status != store.InterventionResolved || all[0].ResolvedReason != resolveRecovered {
			t.Fatalf("degraded after recovery = %+v, want 1 resolved(recovered)", all)
		}

		// Pass 4: a second outage after recovery opens a distinct second intervention.
		now = now.Add(time.Minute)
		term.listErr = errors.New("rex: outage 2")
		if err := e.superviseOnce(context.Background(), hub, active, restartedStates, newAttentionRingTracker()); err != nil {
			t.Fatal(err)
		}
		st, _, err = e.Store.EpicStateOf(key.SessionID)
		if err != nil {
			t.Fatal(err)
		}
		if all := allDegradedInterventions(st); len(all) != 2 || len(openDegradedInterventions(st)) != 1 {
			t.Fatalf("after second outage: all=%+v, want 2 total (1 open)", all)
		}
	})

	t.Run("closing Epic does not open reconciler_degraded", func(t *testing.T) {
		e, key, hub := leadAttentionWorld(t)
		if err := e.Store.MarkClosing(key.SessionID, store.Closing{At: e.Now()}); err != nil {
			t.Fatal(err)
		}
		e.Rex.(*fakeTerm).listErr = errors.New("rex: no server")
		if err := e.superviseOnce(context.Background(), hub, []core.SessionKey{key}, map[core.SessionKey]*sessionSupervisorState{}, newAttentionRingTracker()); err != nil {
			t.Fatal(err)
		}
		if st, ok, err := e.Store.EpicStateOf(key.SessionID); err != nil {
			t.Fatal(err)
		} else if ok && len(allDegradedInterventions(st)) != 0 {
			t.Fatalf("closing Epic opened reconciler_degraded: %+v", st.Interventions)
		}
	})

	t.Run("Hub-less Epic supervised under empty hubDir", func(t *testing.T) {
		e, key, _ := leadAttentionWorld(t)
		term := e.Rex.(*fakeTerm)
		placeLead(term, key.SessionID)
		// Strip Hub and links so this Epic is Hub-less.
		lc, _, err := e.Store.EpicLifecycle(key.SessionID)
		if err != nil {
			t.Fatal(err)
		}
		lc.Hub = ""
		if err := e.Store.PutEpicLifecycle(lc); err != nil {
			t.Fatal(err)
		}
		links, err := e.Store.Links()
		if err != nil {
			t.Fatal(err)
		}
		for _, l := range links {
			if l.Epic.SessionID == key.SessionID {
				_, _ = e.Store.DeleteLink(l)
			}
		}
		active, err := e.supervisedSessions("")
		if err != nil || len(active) != 1 || active[0] != key {
			t.Fatalf("supervisedSessions(\"\") = %+v err=%v, want [%+v]", active, err, key)
		}
		if err := e.superviseOnce(context.Background(), "", active, map[core.SessionKey]*sessionSupervisorState{}, newAttentionRingTracker()); err != nil {
			t.Fatal(err)
		}
		st, ok, err := e.Store.EpicStateOf(key.SessionID)
		if err != nil || !ok || st.Health == nil || !st.Health.RexReachable {
			t.Fatalf("Hub-less Epic Health = %+v ok=%v err=%v", st.Health, ok, err)
		}
	})
}

// The roster sweep a supervisor starts beside its looks ends with the
// supervisor: nothing of it writes to the state directory once RunSupervisor
// returned.
func TestAWatchersSweepEndsWithIt(t *testing.T) {
	was := watchEvery
	watchEvery = time.Millisecond
	t.Cleanup(func() { watchEvery = was })

	e, _, hub := leadAttentionWorld(t)
	e.Rex.(*fakeTerm).listErr = errors.New("rex: no server")
	sweeping := make(chan struct{})
	e.AMQ = hookQueue{
		Queue: e.AMQ,
		beforeCleanupHistory: func(string, time.Duration, string) error {
			close(sweeping)
			time.Sleep(500 * time.Millisecond) // a sweep slower than the look
			return nil
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.Rex.(*fakeTerm).listing = func(string) {
		<-sweeping
		cancel()
	}
	if err := e.RunSupervisor(ctx, hub); !errors.Is(err, context.Canceled) {
		t.Fatalf("supervisor ended with %v, want context.Canceled", err)
	}
	once, cancel2 := context.WithCancel(context.Background())
	cancel2() // a cancelled context tries the lock once
	unlock, err := fsutil.Flock(once, filepath.Join(e.Paths.Home, "roster-sweep.lock"))
	if err != nil {
		t.Fatal("the supervisor returned while its roster sweep still ran")
	}
	unlock()
}

// A sweep the supervisor cut short leaves the next one due.
func TestASweepCutShortIsStillDue(t *testing.T) {
	e := fixture(t, &fakeTerm{})
	stamp := filepath.Join(e.Paths.Home, "roster-swept")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	e.sweepIfDue(ctx)
	if _, err := os.Stat(stamp); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a cancelled sweep left its stamp (%v): the next supervisor waits out the interval", err)
	}
	e.sweepIfDue(context.Background())
	if _, err := os.Stat(stamp); err != nil {
		t.Fatalf("a finished sweep left no stamp: %v", err)
	}
}
