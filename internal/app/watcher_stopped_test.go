package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fsutil"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
)

type splitGlanceTerm struct {
	*fakeTerm
	screensErr error
}

func (s *splitGlanceTerm) Glance(ctx context.Context, session string, blocks []string, reads rex.GlanceReads) (rex.Glance, error) {
	if reads == rex.GlanceScreens && s.screensErr != nil {
		return rex.Glance{}, s.screensErr
	}
	return s.fakeTerm.Glance(ctx, session, blocks, reads)
}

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

	// S2-1: Slow failing Rex sibling does not age healthy sibling's CheckedAt
	// or consume its own retry backoff, and a corrupt lifecycle does not abort
	// supervisedSessions for healthy Epics.
	t.Run("slow Rex sibling does not age healthy CheckedAt and corrupt lifecycle is skipped", func(t *testing.T) {
		e, keySlow, hub := leadAttentionWorld(t)
		var clockMu sync.Mutex
		now := time.Date(2026, 12, 30, 14, 0, 0, 0, time.UTC)
		e.Now = func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		}
		advance := func(d time.Duration) time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			now = now.Add(d)
			return now
		}
		// Add corrupt lifecycle in another session dir.
		corruptDir := e.Paths.SessionDir("session:corrupt")
		must(t, os.MkdirAll(corruptDir, 0o700))
		must(t, os.WriteFile(filepath.Join(corruptDir, "lifecycle.json"), []byte("{corrupt"), 0o600))

		// Slow failing Epic A and fast healthy Epic B.
		lcSlow, _, err := e.Store.EpicLifecycle(keySlow.SessionID)
		must(t, err)
		lcSlow.Server = "server-slow"
		must(t, e.Store.PutEpicLifecycle(lcSlow))
		lcFast := store.EpicLifecycle{
			SessionID: "session:epic-fast", Server: "server-fast", Name: "epic-fast",
			Hub: core.NewHubKey("server-fast", hub), PersonalHandle: "claude-09", State: store.EpicOpened, OpenedAt: now.Add(-time.Minute),
		}
		must(t, e.Store.PutEpicLifecycle(lcFast))
		pFast := epicPolicy("session:epic-fast", "server-fast", "epic-fast", "claude-09", now)
		pFast.LeadHandle = "claude-02"
		must(t, e.Store.PutSessionPolicy(pFast))
		add(t, e, seed{
			Handle: "claude-02", Kind: core.Claude, Role: implementerRole,
			Server: "server-fast", SessionID: "session:epic-fast", BlockID: "block:lead-fast",
			AgentPID: os.Getpid(), AdoptedAt: now,
		})

		fastDone := make(chan struct{})
		var slowFinishedAt time.Time
		termSlow := &fakeTerm{listErr: errors.New("rex: slow timeout"), windows: map[string]string{}}
		termSlow.listing = func(string) {
			<-fastDone // waits until fast session has finished, simulating slow Rex
			slowFinishedAt = advance(10 * time.Second)
		}
		termFast := &fakeTerm{
			state: "idle", fgPID: os.Getpid(),
			windows:  map[string]string{"block:lead-fast": "window:f"},
			sessions: map[string]string{"window:f": "session:epic-fast"},
		}
		var fastOnce sync.Once
		termFast.listing = func(string) {
			fastOnce.Do(func() { close(fastDone) })
		}
		e.RexOn = func(server string) Terminal {
			switch server {
			case "server-slow":
				return termSlow
			case "server-fast":
				return termFast
			default:
				return e.Rex
			}
		}

		supervisorBaseBackoff = 5 * time.Second
		supervisorMaxBackoff = 60 * time.Second
		active, err := e.supervisedSessions(hub)
		if err != nil || len(active) != 2 {
			t.Fatalf("supervisedSessions with corrupt sibling = %+v err=%v, want 2 healthy sessions", active, err)
		}
		states := map[core.SessionKey]*sessionSupervisorState{}
		must(t, e.superviseOnce(context.Background(), hub, active, states, newAttentionRingTracker()))

		stFast, ok, err := e.Store.EpicStateOf("session:epic-fast")
		if err != nil || !ok || stFast.Health == nil || !stFast.Health.RexReachable {
			t.Fatalf("fast session health = %+v ok=%v err=%v", stFast.Health, ok, err)
		}
		// Slow session's nextTry must be measured from its completion time (+5s),
		// not already expired by its own 10s duration.
		slowKey := core.SessionKey{Server: "server-slow", SessionID: keySlow.SessionID}
		if stSlow := states[slowKey]; stSlow == nil || !stSlow.nextTry.Equal(slowFinishedAt.Add(5*time.Second)) {
			t.Fatalf("slow nextTry = %v, want completion(%v)+5s", stSlow.nextTry, slowFinishedAt)
		}
	})

	// S2-2: An incomplete Rex screens glance must not clear an open
	// reconciler_degraded or advance LastReconciledAt.
	t.Run("incomplete screens glance never clears reconciler_degraded", func(t *testing.T) {
		e, key, hub := leadAttentionWorld(t)
		base := e.Rex.(*fakeTerm)
		placeLead(base, key.SessionID)
		split := &splitGlanceTerm{fakeTerm: base}
		e.Rex, e.RexOn = split, func(string) Terminal { return split }
		now := time.Date(2026, 12, 30, 15, 0, 0, 0, time.UTC)
		e.Now = func() time.Time { return now }
		states := map[core.SessionKey]*sessionSupervisorState{}

		// Initial outage opens reconciler_degraded.
		base.listErr = errors.New("rex: down")
		must(t, e.superviseOnce(context.Background(), hub, []core.SessionKey{key}, states, newAttentionRingTracker()))
		st, _, err := e.Store.EpicStateOf(key.SessionID)
		must(t, err)
		if len(openDegradedInterventions(st)) != 1 {
			t.Fatalf("expected 1 open degraded, got %+v", st.Interventions)
		}

		// Layout glance succeeds, screens glance disconnects: must stay degraded.
		now = now.Add(time.Minute)
		base.listErr = nil
		split.screensErr = errors.New("rex: screens disconnected")
		states[key].nextTry = time.Time{}
		must(t, e.superviseOnce(context.Background(), hub, []core.SessionKey{key}, states, newAttentionRingTracker()))
		st, _, err = e.Store.EpicStateOf(key.SessionID)
		must(t, err)
		if st.Health == nil || st.Health.RexReachable || st.Health.LastReconciledAt != nil {
			t.Fatalf("screens failure cleared outage: health=%+v", st.Health)
		}
		if len(openDegradedInterventions(st)) != 1 {
			t.Fatalf("screens failure resolved reconciler_degraded: %+v", st.Interventions)
		}
	})

	// S2-3: Local durable crash recovery (amendment outcomes, projections) runs
	// during a total Rex outage.
	t.Run("local durable amendment recovery runs during total Rex outage", func(t *testing.T) {
		e, key, hub := leadAttentionWorld(t)
		now := time.Date(2026, 12, 30, 16, 0, 0, 0, time.UTC)
		e.Now = func() time.Time { return now }
		must(t, e.projectLifecycle(context.Background(), key.SessionID, now))
		// Persist a proposed amendment and open its intervention, then write a
		// durable dropped outcome without projecting (simulating pre-projection crash).
		am := store.Amendment{AmID: "am-1", SessionID: key.SessionID, HubDir: hub, Words: "expand", ProposedAt: now, BaseRevision: 1}
		am.ProposalSHA256 = am.Digest()
		must(t, e.Store.PutAmendment(am, nil))
		must(t, e.reconcileAmendments(context.Background(), key.SessionID, now))
		st, _, err := e.Store.EpicStateOf(key.SessionID)
		must(t, err)
		if len(st.OpenInterventions()) != 1 || st.OpenInterventions()[0].Kind != store.InterventionAmendment {
			t.Fatalf("setup: open interventions = %+v, want 1 amendment", st.OpenInterventions())
		}
		_, err = e.Store.PutAmendOutcome(key.SessionID, hub, "am-1", store.AmendOutcome{
			State: store.AmendDropped, At: now.Add(time.Second),
		})
		must(t, err)
		// Rex is totally unreachable; supervisor local recovery must still settle am-1.
		e.Rex.(*fakeTerm).listErr = errors.New("rex: total outage")
		must(t, e.superviseOnce(context.Background(), hub, []core.SessionKey{key}, map[core.SessionKey]*sessionSupervisorState{}, newAttentionRingTracker()))
		st, _, err = e.Store.EpicStateOf(key.SessionID)
		must(t, err)
		for _, it := range st.Interventions {
			if it.Kind == store.InterventionAmendment && it.Status == store.InterventionOpen {
				t.Fatalf("amendment stayed open despite durable dropped outcome during Rex outage: %+v", it)
			}
		}
	})

	// S2-6: An Epic linked to multiple Hubs has one canonical supervisor owner.
	t.Run("multi-Hub Epic has one canonical supervisor owner", func(t *testing.T) {
		e, key, hubA := leadAttentionWorld(t)
		hubB := filepath.Join(t.TempDir(), "hub-b")
		must(t, os.MkdirAll(hubB, 0o700))
		must(t, e.Store.PutLink(core.Link{
			Hub:  core.NewHubKey(fakeServer, hubB),
			Epic: key,
		}))
		activeA, err := e.supervisedSessions(hubA)
		must(t, err)
		activeB, err := e.supervisedSessions(hubB)
		must(t, err)
		if len(activeA) != 1 || activeA[0] != key {
			t.Fatalf("primary Hub active = %+v, want [%+v]", activeA, key)
		}
		if len(activeB) != 0 {
			t.Fatalf("secondary Hub also claimed session reconciliation: %+v", activeB)
		}
		// Secondary Hub still knows it has a linked open Epic for its own local sweep.
		_, hasLinkedB, err := e.hubHasWork(hubB)
		must(t, err)
		if !hasLinkedB {
			t.Fatal("secondary Hub did not report linked open Epic for local recovery")
		}
	})

	// S2-9: Healthy health updates reach watch-only journal consumers and cold
	// views (cockpitSession / panel).
	t.Run("healthy health updates reach hub watch journal and cold SessionView", func(t *testing.T) {
		e, key, hub := leadAttentionWorld(t)
		term := e.Rex.(*fakeTerm)
		placeLead(term, key.SessionID)
		now := time.Date(2026, 12, 30, 17, 0, 0, 0, time.UTC)
		e.Now = func() time.Time { return now }
		must(t, e.projectLifecycle(context.Background(), key.SessionID, now))

		// Snapshot cursor before first healthy supervisor pass.
		_, cursor0, _, err := e.Store.JournalSince(hub, 0, 0)
		must(t, err)
		states := map[core.SessionKey]*sessionSupervisorState{}
		must(t, e.superviseOnce(context.Background(), hub, []core.SessionKey{key}, states, newAttentionRingTracker()))
		entries1, cursor1, gap, err := e.Store.JournalSince(hub, cursor0, 0)
		must(t, err)
		if gap || len(entries1) == 0 || entries1[len(entries1)-1].Event != epicEventHealth {
			t.Fatalf("first healthy pass journal = %+v gap=%v, want epic_health", entries1, gap)
		}
		// Next refresh at +TTL/2 also publishes to journal.
		now = now.Add(SupervisorHealthTTL / 2)
		must(t, e.superviseOnce(context.Background(), hub, []core.SessionKey{key}, states, newAttentionRingTracker()))
		entries2, _, gap, err := e.Store.JournalSince(hub, cursor1, 0)
		must(t, err)
		if gap || len(entries2) == 0 || entries2[len(entries2)-1].Event != epicEventHealth {
			t.Fatalf("TTL refresh journal = %+v gap=%v, want epic_health", entries2, gap)
		}
		// cockpitSession (epic show / panel) exposes Health too.
		raw, err := e.cockpitSession(key)
		must(t, err)
		var sv SessionView
		must(t, json.Unmarshal(raw, &sv))
		if sv.Health == nil || !sv.Health.RexReachable || !sv.Health.CheckedAt.Equal(now) {
			t.Fatalf("cockpitSession Health = %+v, want reachable at %v", sv.Health, now)
		}
	})

	// S2-1 (R2): An unreadable sessions directory is a root enumeration error,
	// not an empty Hub: RunSupervisor keeps existing workers alive and retries
	// instead of returning nil.
	t.Run("unreadable sessions root keeps RunSupervisor alive and retries", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses directory mode 0000")
		}
		was := watchEvery
		watchEvery = 20 * time.Millisecond
		t.Cleanup(func() { watchEvery = was })

		e, _, hub := leadAttentionWorld(t)
		sessionsDir := e.Paths.SessionsDir()
		must(t, os.Chmod(sessionsDir, 0o000))
		t.Cleanup(func() { _ = os.Chmod(sessionsDir, 0o700) })

		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()
		err := e.RunSupervisor(ctx, hub)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("RunSupervisor with unreadable sessions dir returned %v, want context.DeadlineExceeded", err)
		}
	})

	// S2-2 (R2): Restoring Rex while AMQ ThreadOpen fails must publish
	// RexReachable=true with DegradedReason, preserve LastReconciledAt, and
	// keep reconciler_degraded open until positive reconciliation succeeds.
	t.Run("AMQ ThreadOpen failure keeps reconciler_degraded open while Rex is reachable", func(t *testing.T) {
		e, key, hub := leadAttentionWorld(t)
		term := e.Rex.(*fakeTerm)
		placeLead(term, key.SessionID)
		now := time.Date(2026, 12, 30, 18, 0, 0, 0, time.UTC)
		e.Now = func() time.Time { return now }
		states := map[core.SessionKey]*sessionSupervisorState{}

		// Pass 1: healthy baseline establishes LastReconciledAt = t0.
		t0 := now
		must(t, e.superviseOnce(context.Background(), hub, []core.SessionKey{key}, states, newAttentionRingTracker()))
		st, _, err := e.Store.EpicStateOf(key.SessionID)
		must(t, err)
		if st.Health == nil || !st.Health.RexReachable || st.Health.LastReconciledAt == nil || !st.Health.LastReconciledAt.Equal(t0) {
			t.Fatalf("baseline health = %+v, want reachable at %v", st.Health, t0)
		}

		// Pass 2: Rex outage opens reconciler_degraded.
		now = now.Add(time.Minute)
		term.listErr = errors.New("rex: down")
		must(t, e.superviseOnce(context.Background(), hub, []core.SessionKey{key}, states, newAttentionRingTracker()))

		// Pass 3: Rex returns, AMQ ThreadOpen fails -> RexReachable=true, but
		// DegradedReason stays set, LastReconciledAt stays t0, outage stays open.
		now = now.Add(time.Minute)
		term.listErr = nil
		states[key].nextTry = time.Time{}
		fakeAMQ, ok := e.AMQ.(*amq.Fake)
		if !ok {
			t.Skip("requires amq.Fake")
		}
		fakeAMQ.Fail = func(op string, _ []string) error {
			if op == "thread open" {
				return errors.New("amq: thread open failed")
			}
			return nil
		}
		must(t, e.superviseOnce(context.Background(), hub, []core.SessionKey{key}, states, newAttentionRingTracker()))
		st, _, err = e.Store.EpicStateOf(key.SessionID)
		must(t, err)
		if st.Health == nil || !st.Health.RexReachable || !strings.Contains(st.Health.DegradedReason, "thread open failed") {
			t.Fatalf("AMQ-degraded health = %+v, want RexReachable=true + thread open reason", st.Health)
		}
		if st.Health.LastReconciledAt == nil || !st.Health.LastReconciledAt.Equal(t0) {
			t.Fatalf("AMQ failure advanced LastReconciledAt = %v, want preserved %v", st.Health.LastReconciledAt, t0)
		}
		if len(openDegradedInterventions(st)) != 1 {
			t.Fatalf("AMQ failure closed reconciler_degraded: %+v", st.Interventions)
		}

		// Pass 3b: fresh supervisor state (simulating process restart or owner
		// handoff mid-outage) must derive recovery from persisted degraded
		// Health/intervention and still refuse to clear the outage while AMQ
		// ThreadOpen fails.
		now = now.Add(time.Minute)
		restartedStates := map[core.SessionKey]*sessionSupervisorState{}
		must(t, e.superviseOnce(context.Background(), hub, []core.SessionKey{key}, restartedStates, newAttentionRingTracker()))
		st, _, err = e.Store.EpicStateOf(key.SessionID)
		must(t, err)
		if st.Health == nil || !st.Health.RexReachable || !strings.Contains(st.Health.DegradedReason, "thread open failed") {
			t.Fatalf("post-restart AMQ-degraded health = %+v, want RexReachable=true + thread open reason", st.Health)
		}
		if st.Health.LastReconciledAt == nil || !st.Health.LastReconciledAt.Equal(t0) {
			t.Fatalf("post-restart AMQ failure advanced LastReconciledAt = %v, want preserved %v", st.Health.LastReconciledAt, t0)
		}
		if len(openDegradedInterventions(st)) != 1 {
			t.Fatalf("post-restart AMQ failure closed reconciler_degraded: %+v", st.Interventions)
		}

		// Pass 4: AMQ recovers -> reconciler_degraded resolves and LastReconciledAt advances.
		now = now.Add(time.Minute)
		tRec := now
		fakeAMQ.Fail = nil
		restartedStates[key].nextTry = time.Time{}
		must(t, e.superviseOnce(context.Background(), hub, []core.SessionKey{key}, restartedStates, newAttentionRingTracker()))
		st, _, err = e.Store.EpicStateOf(key.SessionID)
		must(t, err)
		if st.Health == nil || !st.Health.RexReachable || st.Health.DegradedReason != "" || st.Health.LastReconciledAt == nil || !st.Health.LastReconciledAt.Equal(tRec) {
			t.Fatalf("post-AMQ recovery health = %+v, want healthy at %v", st.Health, tRec)
		}
		if len(openDegradedInterventions(st)) != 0 {
			t.Fatalf("post-AMQ recovery left reconciler_degraded open: %+v", st.Interventions)
		}
	})

	// S2-6 (R2): Link and Unlink on a Hub-less Epic launch the newly responsible
	// canonical supervisor owner, and an outgoing supervisor's stale write is
	// fenced out under LockEpicState.
	t.Run("Link and Unlink launch new canonical supervisor owner and fence stale writes", func(t *testing.T) {
		e, key, hub := leadAttentionWorld(t)
		term := e.Rex.(*fakeTerm)
		placeLead(term, key.SessionID)
		term.windows["block:personal"] = "window:hub"
		term.sessions["window:hub"] = "session:hub"
		// Make the Epic Hub-less with no existing links.
		lc, _, err := e.Store.EpicLifecycle(key.SessionID)
		must(t, err)
		lc.Hub = ""
		must(t, e.Store.PutEpicLifecycle(lc))
		links, err := e.Store.Links()
		must(t, err)
		for _, l := range links {
			if l.Epic.SessionID == key.SessionID {
				_, _ = e.Store.DeleteLink(l)
			}
		}

		started := filepath.Join(t.TempDir(), "started-link")
		self := filepath.Join(t.TempDir(), "self-link.sh")
		must(t, os.WriteFile(self, []byte("#!/bin/sh\necho \"$*\" >>'"+started+"'\n"), 0o700))
		e.SelfBin = self

		// Link moves canonical ownership from "" to hub and launches hub's supervisor.
		_, changed, err := e.Link(context.Background(), Location{Server: fakeServer, Block: "block:personal"}, key.SessionID, true)
		must(t, err)
		if !changed {
			t.Fatal("expected Link to change link state")
		}
		for end := time.Now().Add(3 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			if b, _ := os.ReadFile(started); strings.Contains(string(b), "__internal supervise "+hub) {
				break
			}
			if time.Now().After(end) {
				b, _ := os.ReadFile(started)
				t.Fatalf("Link did not launch Hub supervisor %s; started=%q", hub, string(b))
			}
		}
		// Hub publishes healthy state at tNew; outgoing no-hub supervisor cannot
		// overwrite it even if it races with an in-flight failure.
		tNew := time.Date(2026, 12, 30, 19, 0, 0, 0, time.UTC)
		e.Now = func() time.Time { return tNew }
		must(t, e.superviseOnce(context.Background(), hub, []core.SessionKey{key}, map[core.SessionKey]*sessionSupervisorState{}, newAttentionRingTracker()))
		staleHealth := store.SupervisorHealth{
			CheckedAt:      tNew.Add(time.Second),
			TTLSeconds:     30,
			RexReachable:   false,
			DegradedReason: "stale outgoing owner",
		}
		must(t, e.projectHealthOwned(context.Background(), key.SessionID, "", true, staleHealth, "stale", tNew.Add(time.Second)))
		st, _, err := e.Store.EpicStateOf(key.SessionID)
		must(t, err)
		if st.Health == nil || !st.Health.RexReachable || st.Health.DegradedReason != "" {
			t.Fatalf("outgoing supervisor overwrote new owner health: %+v", st.Health)
		}

		// Unlink returns canonical ownership to "" and launches no-hub supervisor.
		_, changed, err = e.Link(context.Background(), Location{Server: fakeServer, Block: "block:personal"}, key.SessionID, false)
		must(t, err)
		if !changed {
			t.Fatal("expected Unlink to change link state")
		}
		for end := time.Now().Add(3 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			if b, _ := os.ReadFile(started); strings.Contains(string(b), "__internal supervise -") {
				break
			}
			if time.Now().After(end) {
				b, _ := os.ReadFile(started)
				t.Fatalf("Unlink did not launch no-hub supervisor; started=%q", string(b))
			}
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
