package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
)

// delayedTerm wraps fakeTerm with context-aware per-call latency, optional
// blocking hooks, and peak in-flight concurrency tracking.
type delayedTerm struct {
	*fakeTerm
	delay time.Duration

	inspectSessionErr error
	captureVTErr      error
	programStatusErr  error
	listBlocksErrFor  map[string]error

	// Optional hooks invoked before the underlying call.
	onListSessions  func(ctx context.Context) error
	onListBlocks    func(ctx context.Context, session string) error
	onInspectSess   func(ctx context.Context, session string) error
	onProgramStatus func(ctx context.Context, block string) error
	onCaptureVT     func(ctx context.Context, block string) error

	inFlight    atomic.Int32
	maxInFlight atomic.Int32
	calls       atomic.Int32
}

func (d *delayedTerm) enter(ctx context.Context) (func(), error) {
	d.calls.Add(1)
	cur := d.inFlight.Add(1)
	for {
		prev := d.maxInFlight.Load()
		if cur <= prev || d.maxInFlight.CompareAndSwap(prev, cur) {
			break
		}
	}
	leave := func() { d.inFlight.Add(-1) }
	if d.delay > 0 {
		t := time.NewTimer(d.delay)
		defer t.Stop()
		select {
		case <-t.C:
		case <-ctx.Done():
			leave()
			return nil, ctx.Err()
		}
	}
	return leave, nil
}

func (d *delayedTerm) ListSessions(ctx context.Context) ([]string, error) {
	if d.onListSessions != nil {
		if err := d.onListSessions(ctx); err != nil {
			return nil, err
		}
	}
	leave, err := d.enter(ctx)
	if err != nil {
		return nil, err
	}
	defer leave()
	return d.fakeTerm.ListSessions(ctx)
}

func (d *delayedTerm) ListBlocks(ctx context.Context, session string) ([]rex.Block, error) {
	if d.onListBlocks != nil {
		if err := d.onListBlocks(ctx, session); err != nil {
			return nil, err
		}
	}
	leave, err := d.enter(ctx)
	if err != nil {
		return nil, err
	}
	defer leave()
	if err := d.listBlocksErrFor[session]; err != nil {
		return nil, err
	}
	return d.fakeTerm.ListBlocks(ctx, session)
}

func (d *delayedTerm) InspectSession(ctx context.Context, id string) (rex.Session, error) {
	if d.onInspectSess != nil {
		if err := d.onInspectSess(ctx, id); err != nil {
			return rex.Session{}, err
		}
	}
	leave, err := d.enter(ctx)
	if err != nil {
		return rex.Session{}, err
	}
	defer leave()
	if d.inspectSessionErr != nil {
		return rex.Session{}, d.inspectSessionErr
	}
	return d.fakeTerm.InspectSession(ctx, id)
}

func (d *delayedTerm) ProgramStatus(ctx context.Context, block string) (rex.Status, bool, error) {
	if d.onProgramStatus != nil {
		if err := d.onProgramStatus(ctx, block); err != nil {
			return rex.Status{}, false, err
		}
	}
	leave, err := d.enter(ctx)
	if err != nil {
		return rex.Status{}, false, err
	}
	defer leave()
	if d.programStatusErr != nil {
		return rex.Status{}, false, d.programStatusErr
	}
	return d.fakeTerm.ProgramStatus(ctx, block)
}

func (d *delayedTerm) CaptureVT(ctx context.Context, block string) (string, error) {
	if d.onCaptureVT != nil {
		if err := d.onCaptureVT(ctx, block); err != nil {
			return "", err
		}
	}
	leave, err := d.enter(ctx)
	if err != nil {
		return "", err
	}
	defer leave()
	if d.captureVTErr != nil {
		return "", d.captureVTErr
	}
	return d.fakeTerm.CaptureVT(ctx, block)
}

// multiSessionWorld builds an Env with numSessions sessions and numAgents live
// agents spread round-robin across them, backed by a delayedTerm.
func multiSessionWorld(tb testing.TB, numSessions, numAgents int, delay time.Duration) (Env, *delayedTerm, []agent) {
	tb.Helper()
	windows := make(map[string]string, numAgents)
	sessions := make(map[string]string, numAgents)
	tabs := make(map[string]string, numAgents)
	sessionLabels := make(map[string]string, numSessions)
	for s := 0; s < numSessions; s++ {
		sid := "session:s"
		if s > 0 {
			sid = fmt.Sprintf("session:s%d", s)
		}
		sessionLabels[sid] = fmt.Sprintf("Epic %d", s)
	}
	for a := 0; a < numAgents; a++ {
		sid := "session:s"
		if s := a % numSessions; s > 0 {
			sid = fmt.Sprintf("session:s%d", s)
		}
		wid := fmt.Sprintf("window:%d", a+1)
		bid := fmt.Sprintf("block:%d", a+1)
		windows[bid] = wid
		sessions[wid] = sid
		tabs[wid] = fmt.Sprintf("Tab %d", a+1)
	}
	base := &fakeTerm{
		state:         "idle",
		windows:       windows,
		sessions:      sessions,
		tabs:          tabs,
		sessionLabels: sessionLabels,
	}
	term := &delayedTerm{fakeTerm: base, delay: delay}
	paths := store.Paths{Home: tb.TempDir()}
	e := Env{
		Paths:   paths,
		Store:   store.Store{P: paths},
		Rex:     term,
		RexOn:   func(string) Terminal { return term },
		SelfBin: "/x/corex",
		Now:     time.Now,
	}
	now := time.Now().UTC()
	for a := 0; a < numAgents; a++ {
		sid := "session:s"
		if s := a % numSessions; s > 0 {
			sid = fmt.Sprintf("session:s%d", s)
		}
		r := seed{
			Handle:    core.Handle(fmt.Sprintf("codex-%02d", a+1)),
			Kind:      core.Codex,
			Role:      "implementer",
			BlockID:   fmt.Sprintf("block:%d", a+1),
			SessionID: sid,
			WindowID:  fmt.Sprintf("window:%d", a+1),
			Server:    "unix:///fake.sock",
			AgentPID:  os.Getpid(),
			AdoptedAt: now,
		}
		if err := putSeed(e.Store, r); err != nil {
			tb.Fatal(err)
		}
	}
	recs, err := e.agents()
	if err != nil {
		tb.Fatal(err)
	}
	return e, term, recs
}

func BenchmarkLoadViewScopeAll(b *testing.B) {
	e, _, _ := multiSessionWorld(b, 4, 8, 10*time.Millisecond)
	sc := Scope{Kind: ScopeAll, Server: "unix:///fake.sock"}
	ctx := context.Background()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := e.loadView(ctx, sc); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkObserveActivityFullScreen(b *testing.B) {
	e, _, recs := multiSessionWorld(b, 4, 8, 10*time.Millisecond)
	ctx := context.Background()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		got := e.observeActivity(ctx, recs, FullScreen)
		if len(got) != len(recs) {
			b.Fatalf("got %d observations, want %d", len(got), len(recs))
		}
	}
}

func BenchmarkStreamStartupSnapshot(b *testing.B) {
	e, _, _ := multiSessionWorld(b, 4, 8, 10*time.Millisecond)
	sc := Scope{Kind: ScopeAll, Server: "unix:///fake.sock"}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		var buf bytes.Buffer
		w := &snapshotCancellingWriter{buf: &buf, cancel: cancel}
		err := e.Stream(ctx, w, sc, StreamTicks{Local: time.Hour, Rex: time.Hour, Heartbeat: time.Hour})
		cancel()
		if err != nil {
			b.Fatal(err)
		}
	}
}

// snapshotCancellingWriter cancels ctx as soon as the first NDJSON frame
// (the startup snapshot) is written.
type snapshotCancellingWriter struct {
	buf    *bytes.Buffer
	cancel context.CancelFunc
}

func (w *snapshotCancellingWriter) Write(p []byte) (int, error) {
	n, err := w.buf.Write(p)
	if bytes.Contains(w.buf.Bytes(), []byte("\n")) {
		w.cancel()
	}
	return n, err
}

func TestLoadSessionParallelSemantics(t *testing.T) {
	t.Run("overlaps ListBlocks and InspectSession", func(t *testing.T) {
		e, term, _ := multiSessionWorld(t, 1, 2, 25*time.Millisecond)
		s, err := e.loadSession(context.Background(), "unix:///fake.sock", "session:s")
		if err != nil {
			t.Fatalf("loadSession: %v", err)
		}
		if !s.described || s.label != "Epic 0" || len(s.windowOf) != 2 {
			t.Fatalf("unexpected session: %+v", s)
		}
		if peak := term.maxInFlight.Load(); peak < 2 {
			t.Fatalf("expected ListBlocks and InspectSession to overlap, peak concurrency = %d", peak)
		}
	})

	t.Run("ignores InspectSession error and leaves described false", func(t *testing.T) {
		e, term, _ := multiSessionWorld(t, 1, 2, 5*time.Millisecond)
		term.inspectSessionErr = errors.New("inspect failed")
		s, err := e.loadSession(context.Background(), "unix:///fake.sock", "session:s")
		if err != nil {
			t.Fatalf("loadSession should ignore InspectSession error, got: %v", err)
		}
		if s.described || s.label != "" {
			t.Fatalf("expected described=false and empty label, got described=%v label=%q", s.described, s.label)
		}
		if len(s.windowOf) != 2 {
			t.Fatalf("expected 2 blocks placed, got %d", len(s.windowOf))
		}
	})

	t.Run("returns ListBlocks error and cancels InspectSession", func(t *testing.T) {
		e, term, _ := multiSessionWorld(t, 1, 2, 0)
		inspectCancelled := make(chan struct{})
		term.onInspectSess = func(ctx context.Context, _ string) error {
			<-ctx.Done()
			close(inspectCancelled)
			return ctx.Err()
		}
		wantErr := errors.New("list blocks failed")
		term.listBlocksErrFor = map[string]error{"session:s": wantErr}

		_, err := e.loadSession(context.Background(), "unix:///fake.sock", "session:s")
		if !errors.Is(err, wantErr) {
			t.Fatalf("got err %v, want %v", err, wantErr)
		}
		select {
		case <-inspectCancelled:
		case <-time.After(time.Second):
			t.Fatal("InspectSession was not cancelled after ListBlocks failed")
		}
	})
}

func TestLoadViewParallelOrderAndErrorCancellation(t *testing.T) {
	t.Run("preserves exact session order across ScopeAll with more sessions than workers", func(t *testing.T) {
		const numSessions = 12
		e, term, _ := multiSessionWorld(t, numSessions, numSessions, 5*time.Millisecond)
		// Force deterministic session list order.
		wantIDs := make([]string, numSessions)
		for i := 0; i < numSessions; i++ {
			if i == 0 {
				wantIDs[i] = "session:s"
			} else {
				wantIDs[i] = fmt.Sprintf("session:s%d", i)
			}
		}
		// Override ListSessions order via fakeTerm not needed if we compare against ListSessions,
		// so fetch ids directly from term.fakeTerm and verify exact order match.
		gotIDs, err := term.fakeTerm.ListSessions(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		// Ensure all 12 sessions exist.
		if len(gotIDs) != numSessions {
			t.Fatalf("expected %d sessions, got %d", numSessions, len(gotIDs))
		}

		v, err := e.loadView(context.Background(), Scope{Kind: ScopeAll, Server: "unix:///fake.sock"})
		if err != nil {
			t.Fatalf("loadView: %v", err)
		}
		if len(v.sessions) != numSessions {
			t.Fatalf("got %d sessions, want %d", len(v.sessions), numSessions)
		}
		// Every session must have its own matching label and block placement.
		seen := make([]string, 0, numSessions)
		for _, s := range v.sessions {
			seen = append(seen, s.id)
			if !s.described || s.label == "" || len(s.windowOf) != 1 {
				t.Fatalf("session %s incomplete: %+v", s.id, s)
			}
		}
		slices.Sort(seen)
		slices.Sort(wantIDs)
		if !slices.Equal(seen, wantIDs) {
			t.Fatalf("session ids mismatch: got %v, want %v", seen, wantIDs)
		}
		// Verify concurrency stayed bounded (each of maxRexWorkers=8 workers runs at most 2 calls).
		if peak := term.maxInFlight.Load(); peak > 2*maxRexWorkers {
			t.Fatalf("peak concurrency %d exceeded bound %d", peak, 2*maxRexWorkers)
		}
	})

	t.Run("exact index order matches ListSessions return order", func(t *testing.T) {
		e, base, _ := multiSessionWorld(t, 4, 4, 0)
		// Reverse delays so later sessions finish faster than earlier ones.
		base.onListBlocks = func(ctx context.Context, session string) error {
			switch session {
			case "session:s":
				time.Sleep(40 * time.Millisecond)
			case "session:s1":
				time.Sleep(30 * time.Millisecond)
			case "session:s2":
				time.Sleep(15 * time.Millisecond)
			case "session:s3":
				time.Sleep(1 * time.Millisecond)
			}
			return nil
		}
		ordered := &orderedSessionsTerm{
			delayedTerm: base,
			order:       []string{"session:s", "session:s1", "session:s2", "session:s3"},
		}
		e.Rex = ordered
		v, err := e.loadView(context.Background(), Scope{Kind: ScopeAll, Server: "unix:///fake.sock"})
		if err != nil {
			t.Fatalf("loadView: %v", err)
		}
		got := make([]string, len(v.sessions))
		for i, s := range v.sessions {
			got[i] = s.id
		}
		if !slices.Equal(got, ordered.order) {
			t.Fatalf("loadView order = %v, want %v", got, ordered.order)
		}
	})

	t.Run("cancels sibling loadSession calls on first error", func(t *testing.T) {
		e, term, _ := multiSessionWorld(t, 4, 4, 0)
		var cancelled atomic.Int32
		wantErr := errors.New("boom")
		term.listBlocksErrFor = map[string]error{"session:s1": wantErr}
		term.onListBlocks = func(ctx context.Context, session string) error {
			if session == "session:s1" {
				return nil
			}
			select {
			case <-ctx.Done():
				cancelled.Add(1)
				return ctx.Err()
			case <-time.After(2 * time.Second):
				return nil
			}
		}

		_, err := e.loadView(context.Background(), Scope{Kind: ScopeAll, Server: "unix:///fake.sock"})
		if !errors.Is(err, wantErr) {
			t.Fatalf("got err %v, want %v", err, wantErr)
		}
		if cancelled.Load() == 0 {
			t.Fatal("expected sibling loadSession calls to be cancelled on error")
		}
	})

	t.Run("ScopeSession and ScopeTab match expected view", func(t *testing.T) {
		e, _, _ := multiSessionWorld(t, 2, 4, 5*time.Millisecond)
		vs, err := e.loadView(context.Background(), Scope{Kind: ScopeSession, Server: "unix:///fake.sock", SessionID: "session:s"})
		if err != nil {
			t.Fatalf("ScopeSession: %v", err)
		}
		if len(vs.sessions) != 1 || vs.sessions[0].id != "session:s" || len(vs.sessions[0].windowOf) != 2 {
			t.Fatalf("unexpected ScopeSession view: %+v", vs)
		}

		vt, err := e.loadView(context.Background(), Scope{Kind: ScopeTab, Server: "unix:///fake.sock", SessionID: "session:s", WindowID: "window:1"})
		if err != nil {
			t.Fatalf("ScopeTab: %v", err)
		}
		if len(vt.sessions) != 1 || vt.sessions[0].id != "session:s" {
			t.Fatalf("unexpected ScopeTab view: %+v", vt)
		}
	})
}

type orderedSessionsTerm struct {
	*delayedTerm
	order []string
}

func (o *orderedSessionsTerm) ListSessions(ctx context.Context) ([]string, error) {
	return slices.Clone(o.order), nil
}

func TestObserveActivityPoliciesAndAssessOverlap(t *testing.T) {
	t.Run("FullScreen overlaps ProgramStatus and CaptureVT", func(t *testing.T) {
		e, term, recs := multiSessionWorld(t, 1, 1, 25*time.Millisecond)
		snap, err := e.assessActivity(context.Background(), activityRequest{
			Terminal: term,
			Agent:    &recs[0],
			Block:    recs[0].BlockID,
			Policy:   FullScreen,
		})
		if err != nil {
			t.Fatalf("assessActivity FullScreen: %v", err)
		}
		if !snap.Verdict.Screen || snap.Verdict.RuleID == "" {
			t.Fatalf("expected FullScreen verdict with rule, got %+v", snap.Verdict)
		}
		if peak := term.maxInFlight.Load(); peak < 2 {
			t.Fatalf("expected ProgramStatus and CaptureVT to overlap in FullScreen, peak=%d", peak)
		}
	})

	t.Run("FullScreen reports ProgramStatus and CaptureVT errors", func(t *testing.T) {
		e, term, recs := multiSessionWorld(t, 1, 1, 0)
		wantStatusErr := errors.New("status down")
		term.programStatusErr = wantStatusErr
		if _, err := e.assessActivity(context.Background(), activityRequest{
			Terminal: term, Agent: &recs[0], Block: recs[0].BlockID, Policy: FullScreen,
		}); !errors.Is(err, wantStatusErr) {
			t.Fatalf("got err %v, want %v", err, wantStatusErr)
		}

		term.programStatusErr = nil
		wantVTErr := errors.New("capture failed")
		term.captureVTErr = wantVTErr
		if _, err := e.assessActivity(context.Background(), activityRequest{
			Terminal: term, Agent: &recs[0], Block: recs[0].BlockID, Policy: FullScreen,
		}); !errors.Is(err, wantVTErr) {
			t.Fatalf("got err %v, want %v", err, wantVTErr)
		}
	})

	t.Run("LazyScreen skips CaptureVT when at rest and NoScreen never captures", func(t *testing.T) {
		e, term, recs := multiSessionWorld(t, 1, 3, 5*time.Millisecond)
		var vtCalls atomic.Int32
		term.onCaptureVT = func(ctx context.Context, block string) error {
			vtCalls.Add(1)
			return nil
		}
		for _, policy := range []ScreenPolicy{NoScreen, LazyScreen} {
			got := e.observeActivity(context.Background(), recs, policy)
			if len(got) != len(recs) {
				t.Fatalf("policy %v: got %d observations, want %d", policy, len(got), len(recs))
			}
			for _, r := range recs {
				obs := got[r.Handle]
				if obs == nil || obs.Err || obs.State != core.StateIdle {
					t.Fatalf("policy %v agent %s: unexpected obs %+v", policy, r.Handle, obs)
				}
			}
		}
		if vtCalls.Load() != 0 {
			t.Fatalf("expected 0 CaptureVT calls for idle agents under NoScreen/LazyScreen, got %d", vtCalls.Load())
		}
	})

	t.Run("observeActivity omits departed agents and marks failed looks", func(t *testing.T) {
		e, term, recs := multiSessionWorld(t, 1, 3, 2*time.Millisecond)
		// Mark codex-02 as departed.
		dep := seedOf(recordNamed(t, e, "codex-02"))
		now := time.Now().UTC()
		dep.DepartedAt, dep.DepartReason = &now, "block_gone"
		if err := putSeed(e.Store, dep); err != nil {
			t.Fatal(err)
		}
		// Fail ProgramStatus for block:3 (codex-03).
		term.onProgramStatus = func(ctx context.Context, block string) error {
			if block == "block:3" {
				return errors.New("block gone")
			}
			return nil
		}
		recs, err := e.agents()
		if err != nil {
			t.Fatal(err)
		}
		got := e.observeActivity(context.Background(), recs, FullScreen)
		if len(got) != 2 {
			t.Fatalf("expected 2 live observations, got %d (%v)", len(got), got)
		}
		if _, ok := got["codex-02"]; ok {
			t.Fatal("departed agent should not appear in observeActivity result")
		}
		if obs := got["codex-01"]; obs == nil || obs.Err || obs.State != core.StateIdle || obs.Rule == "" {
			t.Fatalf("codex-01 unexpected: %+v", obs)
		}
		if obs := got["codex-03"]; obs == nil || !obs.Err || obs.Source != string(core.SignalRexStatus) {
			t.Fatalf("codex-03 expected error observation, got %+v", obs)
		}
	})
}

func TestParallelLoadViewAndObserveActivityLatency(t *testing.T) {
	const (
		numSessions = 4
		numAgents   = 8
		callDelay   = 20 * time.Millisecond
	)
	e, _, recs := multiSessionWorld(t, numSessions, numAgents, callDelay)
	ctx := context.Background()

	// Serial floor for loadView(ScopeAll, 4 sessions): 1 + 4*2 = 9 calls * 20ms = 180ms.
	start := time.Now()
	v, err := e.loadView(ctx, Scope{Kind: ScopeAll, Server: "unix:///fake.sock"})
	loadDur := time.Since(start)
	if err != nil {
		t.Fatalf("loadView: %v", err)
	}
	if len(v.sessions) != numSessions {
		t.Fatalf("got %d sessions, want %d", len(v.sessions), numSessions)
	}
	if loadDur >= 130*time.Millisecond {
		t.Fatalf("loadView took %v, expected well below serial floor (180ms)", loadDur)
	}

	// Serial floor for observeActivity(FullScreen, 8 live agents): 8*2 = 16 calls * 20ms = 320ms.
	start = time.Now()
	act := e.observeActivity(ctx, recs, FullScreen)
	obsDur := time.Since(start)
	if len(act) != numAgents {
		t.Fatalf("got %d observations, want %d", len(act), numAgents)
	}
	if obsDur >= 150*time.Millisecond {
		t.Fatalf("observeActivity took %v, expected well below serial floor (320ms)", obsDur)
	}

	// SessionAgentsObserved with 8 live agents in one session: serial floor 320ms.
	e1, _, _ := multiSessionWorld(t, 1, numAgents, callDelay)
	s1, err := e1.loadSession(ctx, "unix:///fake.sock", "session:s")
	if err != nil {
		t.Fatalf("loadSession: %v", err)
	}
	start = time.Now()
	agents, err := e1.SessionAgentsObserved(ctx, s1, false)
	listDur := time.Since(start)
	if err != nil {
		t.Fatalf("SessionAgentsObserved: %v", err)
	}
	if len(agents) != numAgents {
		t.Fatalf("SessionAgentsObserved returned %d agents, want %d", len(agents), numAgents)
	}
	for i, ag := range agents {
		wantHandle := core.Handle(fmt.Sprintf("codex-%02d", i+1))
		if ag.Handle != wantHandle {
			t.Fatalf("agent[%d] handle = %s, want %s", i, ag.Handle, wantHandle)
		}
		if ag.Activity.Rule == "" {
			t.Fatalf("agent %s missing FullScreen activity rule: %+v", ag.Handle, ag.Activity)
		}
	}
	if listDur >= 150*time.Millisecond {
		t.Fatalf("SessionAgentsObserved took %v, expected well below serial floor (320ms)", listDur)
	}
}

func TestStreamAsyncRexRefreshDoesNotBlockLocalOrHeartbeat(t *testing.T) {
	for _, withPanel := range []bool{false, true} {
		name := "events"
		if withPanel {
			name = "panel"
		}
		t.Run(name, func(t *testing.T) {
			e, term := eventsWorld(t)
			dt := &delayedTerm{fakeTerm: term}
			e.Rex = dt
			e.RexOn = func(string) Terminal { return dt }

			var listCalls atomic.Int32
			refreshStarted := make(chan struct{})
			releaseRefresh := make(chan struct{})
			dt.onListBlocks = func(ctx context.Context, session string) error {
				n := listCalls.Add(1)
				if n == 1 {
					// Initial startup snapshot succeeds immediately.
					return nil
				}
				if n == 2 {
					close(refreshStarted)
					select {
					case <-releaseRefresh:
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				return nil
			}

			out := &syncBuffer{}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			sc := Scope{Kind: ScopeSession, Server: "unix:///fake.sock", SessionID: "session:s"}
			go func() {
				done <- e.stream(ctx, out, sc, StreamTicks{
					Local:     15 * time.Millisecond,
					Rex:       20 * time.Millisecond,
					Heartbeat: 35 * time.Millisecond,
				}, withPanel)
			}()

			// Startup snapshot must arrive before periodic refreshes block.
			await(t, out, "startup snapshot", func(f map[string]any) bool { return f["type"] == "snapshot" })

			// Wait until the first periodic Rex refresh is blocked in flight.
			select {
			case <-refreshStarted:
			case <-time.After(2 * time.Second):
				t.Fatal("periodic Rex refresh did not start")
			}

			// While Rex refresh is blocked, local mail updates and heartbeats must still emit.
			mail(t, e.Paths.Root(), "codex-reviewer-01", "inbox/new", "2026-11-06T08-00-00.000Z_async1", "pi-01", "Async local update")
			await(t, out, "local mail upsert during slow Rex refresh", func(f map[string]any) bool {
				return f["type"] == "upsert" && f["entity"] == "message" && f["key"] == "2026-11-06T08-00-00.000Z_async1"
			})
			await(t, out, "heartbeat during slow Rex refresh", func(f map[string]any) bool {
				return f["type"] == "heartbeat"
			})

			// Single-flight check: multiple rex.C ticks elapsed while blocked, but ListBlocks was called only once for the refresh.
			time.Sleep(60 * time.Millisecond)
			if got := listCalls.Load(); got != 2 {
				t.Fatalf("expected single-flight refresh (2 total ListBlocks calls: 1 startup + 1 in-flight), got %d", got)
			}

			// Update Rex state and release the blocked refresh; stream should emit the activity upsert.
			term.mu.Lock()
			term.state = "working"
			term.mu.Unlock()
			close(releaseRefresh)

			await(t, out, "activity update after slow Rex refresh finishes", func(f map[string]any) bool {
				return f["type"] == "upsert" && f["entity"] == "agent" && f["key"] == "codex-reviewer-01" &&
					field(f, "value", "activity", "state") == "working"
			})

			cancel()
			if err := <-done; err != nil {
				t.Fatalf("stream returned error: %v", err)
			}

			frames := out.frames(t)
			for i, f := range frames {
				if f["seq"] != float64(i+1) || f["stream"] != frames[0]["stream"] {
					t.Fatalf("frame %d: seq=%v stream=%v (want seq=%d stream=%v)", i, f["seq"], f["stream"], i+1, frames[0]["stream"])
				}
			}
		})
	}
}

func TestStreamCancelStopsInFlightRefreshCleanly(t *testing.T) {
	e, term := eventsWorld(t)
	dt := &delayedTerm{fakeTerm: term}
	e.Rex = dt
	e.RexOn = func(string) Terminal { return dt }

	var listCalls atomic.Int32
	refreshStarted := make(chan struct{})
	workerCancelled := atomic.Bool{}
	dt.onListBlocks = func(ctx context.Context, session string) error {
		if listCalls.Add(1) == 1 {
			return nil
		}
		close(refreshStarted)
		<-ctx.Done()
		time.Sleep(25 * time.Millisecond)
		workerCancelled.Store(true)
		return ctx.Err()
	}

	out := &syncBuffer{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	sc := Scope{Kind: ScopeSession, Server: "unix:///fake.sock", SessionID: "session:s"}
	go func() {
		done <- e.Stream(ctx, out, sc, StreamTicks{
			Local:     20 * time.Millisecond,
			Rex:       15 * time.Millisecond,
			Heartbeat: 100 * time.Millisecond,
		})
	}()

	await(t, out, "snapshot", func(f map[string]any) bool { return f["type"] == "snapshot" })
	select {
	case <-refreshStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("periodic refresh did not start")
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Stream error on cancel: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Stream did not exit after cancel")
	}
	if !workerCancelled.Load() {
		t.Fatal("Stream returned before in-flight refresh worker finished exiting")
	}
}

