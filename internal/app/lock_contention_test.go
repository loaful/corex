package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
)

type slowKillTerm struct {
	Terminal
	mu       sync.Mutex
	slowSess string
	delay    time.Duration
	entered  chan struct{}
	once     sync.Once
}

func (s *slowKillTerm) KillSession(ctx context.Context, sessionID string) error {
	if sessionID == s.slowSess {
		s.once.Do(func() {
			if s.entered != nil {
				close(s.entered)
			}
		})
		select {
		case <-time.After(s.delay):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return s.Terminal.KillSession(ctx, sessionID)
}

func benchCloseEnv(b *testing.B, term Terminal) Env {
	b.Helper()
	p := store.Paths{Home: b.TempDir()}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	return Env{
		Paths:   p,
		Store:   store.Store{P: p},
		Rex:     term,
		RexOn:   func(string) Terminal { return term },
		AMQ:     &amq.Fake{},
		Now:     func() time.Time { return now },
		SelfBin: "corex",
	}
}

func seedOpenEpic(tb testing.TB, e Env, sessionID string) {
	tb.Helper()
	now := e.Now().UTC()
	if err := e.Store.PutEpicLifecycle(store.EpicLifecycle{
		SessionID: sessionID,
		Server:    fakeServer,
		State:     store.EpicOpened,
		OpenedAt:  now,
		UpdatedAt: now,
	}); err != nil {
		tb.Fatal(err)
	}
}

func percentileMs(samples []time.Duration, pct float64) float64 {
	if len(samples) == 0 {
		return 0
	}
	cp := slices.Clone(samples)
	slices.Sort(cp)
	idx := int(float64(len(cp)-1) * pct)
	if idx < 0 {
		idx = 0
	}
	if idx >= len(cp) {
		idx = len(cp) - 1
	}
	return float64(cp[idx].Microseconds()) / 1000.0
}

// BenchmarkConcurrentEpicLockContention measures wait latency of an unrelated
// CloseEpicFor (Epic B) and a hook LockLifecycle acquisition while Epic A runs
// a simulated 500ms KillSession subprocess.
func BenchmarkConcurrentEpicLockContention(b *testing.B) {
	const stall = 500 * time.Millisecond

	b.Run("UnrelatedClose", func(b *testing.B) {
		latencies := make([]time.Duration, 0, b.N)
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			b.StopTimer()
			base := &fakeTerm{state: "idle", statusGone: true}
			entered := make(chan struct{})
			term := &slowKillTerm{
				Terminal: base,
				slowSess: "session:epic-a",
				delay:    stall,
				entered:  entered,
			}
			e := benchCloseEnv(b, term)
			seedOpenEpic(b, e, "session:epic-a")
			seedOpenEpic(b, e, "session:epic-b")

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			var wg sync.WaitGroup
			wg.Add(1)
			var errA error
			go func() {
				defer wg.Done()
				_, errA = e.CloseEpicFor(ctx, Operator{}, CloseRequest{Session: "session:epic-a", Asked: "close a", Force: true})
			}()
			<-entered

			b.StartTimer()
			start := time.Now()
			_, errB := e.CloseEpicFor(ctx, Operator{}, CloseRequest{Session: "session:epic-b", Asked: "close b", Force: true})
			dur := time.Since(start)
			b.StopTimer()

			if errB != nil {
				b.Fatalf("CloseEpicFor B: %v", errB)
			}
			latencies = append(latencies, dur)

			wg.Wait()
			cancel()
			if errA != nil {
				b.Fatalf("CloseEpicFor A: %v", errA)
			}
		}
		b.ReportMetric(percentileMs(latencies, 0.50), "p50-ms")
		b.ReportMetric(percentileMs(latencies, 0.95), "p95-ms")
	})

	b.Run("HookLockLifecycle", func(b *testing.B) {
		latencies := make([]time.Duration, 0, b.N)
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			b.StopTimer()
			base := &fakeTerm{state: "idle", statusGone: true}
			entered := make(chan struct{})
			term := &slowKillTerm{
				Terminal: base,
				slowSess: "session:epic-a",
				delay:    stall,
				entered:  entered,
			}
			e := benchCloseEnv(b, term)
			seedOpenEpic(b, e, "session:epic-a")

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			var wg sync.WaitGroup
			wg.Add(1)
			var errA error
			go func() {
				defer wg.Done()
				_, errA = e.CloseEpicFor(ctx, Operator{}, CloseRequest{Session: "session:epic-a", Asked: "close a", Force: true})
			}()
			<-entered

			b.StartTimer()
			start := time.Now()
			unlock, err := e.Store.LockLifecycle(ctx)
			dur := time.Since(start)
			b.StopTimer()

			if err != nil {
				b.Fatalf("LockLifecycle: %v", err)
			}
			unlock()
			latencies = append(latencies, dur)

			wg.Wait()
			cancel()
			if errA != nil {
				b.Fatalf("CloseEpicFor A: %v", errA)
			}
		}
		b.ReportMetric(percentileMs(latencies, 0.50), "p50-ms")
		b.ReportMetric(percentileMs(latencies, 0.95), "p95-ms")
	})
}

// TestUnrelatedEpicOperationsDoNotBlockBehindStalledEpic verifies that Epic B
// opens, closes, and revives in under 100ms while Epic A stalls in stubbed
// git-slot assign or KillSession, and that a hook acquires LockLifecycle in
// under 100ms.
func TestUnrelatedEpicOperationsDoNotBlockBehindStalledEpic(t *testing.T) {
	t.Run("OpenBAndHookWhileAStallsInGitSlot", func(t *testing.T) {
		e, _, loc, goal, stub := worktreeWorld(t)
		repo := physical(t, filepath.Dir(goal))
		marker := filepath.Join(t.TempDir(), "git-slot-entered")
		wrapper := filepath.Join(t.TempDir(), "slow-git-slot")
		script := fmt.Sprintf(`#!/bin/sh
case "$*" in
  *assign*epic-a*)
    : > %q
    sleep 0.5
    ;;
esac
exec %q "$@"
`, marker, stub.bin)
		if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		e.Slots = GitSlot{Bin: wrapper}

		// Non-git directory for Epic B so Epic B opens without touching git-slot.
		dirB := physical(t, t.TempDir())
		goalB := filepath.Join(dirB, "goal-b.md")
		if err := os.WriteFile(goalB, []byte("GOAL: b\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		trustAgy(t, e, dirB)

		// Pre-adopt Epic B's lead pane (first session created will be session:epic-1
		// since Epic A is stalled in git-slot assign before NewSession).
		adoptPane(t, e, "block:epic-1-1", "claude-09", implementerRole)

		ctxA, cancelA := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelA()
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Short startup wait after NewSession is fine; we only care that
			// OpenEpicFor A enters git-slot assign and stalls there.
			_, _ = e.OpenEpic(ctxA, loc, EpicRequest{Name: "epic-a", Dir: repo, Goal: goal, OpID: "op-open-a"})
		}()

		// Wait until Epic A is inside git-slot assign.
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(marker); err == nil {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if _, err := os.Stat(marker); err != nil {
			t.Fatalf("Epic A never entered stubbed git-slot assign")
		}

		// 1. Hook LockLifecycle must acquire in < 100ms.
		hookStart := time.Now()
		unlock, err := e.Store.LockLifecycle(ctxA)
		hookDur := time.Since(hookStart)
		if err != nil {
			t.Fatalf("LockLifecycle: %v", err)
		}
		unlock()
		if hookDur >= 100*time.Millisecond {
			t.Fatalf("hook LockLifecycle took %v, want < 100ms", hookDur)
		}

		// 2. Unrelated Epic B opens in < 100ms while Epic A stalls in git-slot.
		ctxB, cancelB := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancelB()
		openStart := time.Now()
		resB, err := e.OpenEpic(ctxB, loc, EpicRequest{Name: "epic-b", Dir: dirB, Goal: goalB, OpID: "op-open-b"})
		openDur := time.Since(openStart)
		if err != nil {
			t.Fatalf("OpenEpic B: %v", err)
		}
		if resB.SessionID == "" {
			t.Fatalf("OpenEpic B returned empty session ID: %+v", resB)
		}
		if openDur >= 100*time.Millisecond {
			t.Fatalf("OpenEpic B took %v while Epic A stalled in git-slot, want < 100ms", openDur)
		}

		cancelA()
		wg.Wait()
	})

	t.Run("CloseReviveBAndHookWhileAStallsInKillSession", func(t *testing.T) {
		base := &fakeTerm{
			state:      "idle",
			statusGone: true,
			windows:    map[string]string{"block:c": "window:c"},
			sessions:   map[string]string{"window:c": "session:epic-c"},
		}
		entered := make(chan struct{})
		term := &slowKillTerm{
			Terminal: base,
			slowSess: "session:epic-a",
			delay:    500 * time.Millisecond,
			entered:  entered,
		}
		e := cleanEpicEnv(t, term)
		seedOpenEpic(t, e, "session:epic-a")
		seedOpenEpic(t, e, "session:epic-b")
		seedOpenEpic(t, e, "session:epic-c")

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var wg sync.WaitGroup
		wg.Add(1)
		var errA error
		go func() {
			defer wg.Done()
			_, errA = e.CloseEpicFor(ctx, Operator{}, CloseRequest{Session: "session:epic-a", Asked: "close a", Force: true})
		}()
		<-entered

		// 1. Hook LockLifecycle acquires in < 100ms.
		hookStart := time.Now()
		unlock, err := e.Store.LockLifecycle(ctx)
		hookDur := time.Since(hookStart)
		if err != nil {
			t.Fatalf("LockLifecycle: %v", err)
		}
		unlock()
		if hookDur >= 100*time.Millisecond {
			t.Fatalf("hook LockLifecycle took %v, want < 100ms", hookDur)
		}

		// 2. Unrelated Epic B closes in < 100ms.
		closeStart := time.Now()
		resB, err := e.CloseEpicFor(ctx, Operator{}, CloseRequest{Session: "session:epic-b", Asked: "close b", Force: true})
		closeDur := time.Since(closeStart)
		if err != nil {
			t.Fatalf("CloseEpicFor B: %v", err)
		}
		if resB.LifecycleState != store.EpicClosed {
			t.Fatalf("CloseEpicFor B state=%q, want closed", resB.LifecycleState)
		}
		if closeDur >= 100*time.Millisecond {
			t.Fatalf("CloseEpicFor B took %v while Epic A stalled in KillSession, want < 100ms", closeDur)
		}

		// 3. Unrelated Epic C revives in < 100ms.
		reviveStart := time.Now()
		_, err = e.ReviveEpic(ctx, func(string) string { return "" }, ReviveRequest{Session: "session:epic-c", Asked: "revive c", Timeout: 50 * time.Millisecond})
		reviveDur := time.Since(reviveStart)
		if err != nil {
			t.Fatalf("ReviveEpic C: %v", err)
		}
		if reviveDur >= 100*time.Millisecond {
			t.Fatalf("ReviveEpic C took %v while Epic A stalled in KillSession, want < 100ms", reviveDur)
		}

		wg.Wait()
		if errA != nil {
			t.Fatalf("CloseEpicFor A: %v", errA)
		}
	})
}

type slowNewSessionTerm struct {
	Terminal
	mu    sync.Mutex
	calls int
	delay time.Duration
}

func (s *slowNewSessionTerm) NewSession(ctx context.Context, label string, panes []rex.Pane) (string, []string, []string, error) {
	s.mu.Lock()
	s.calls++
	s.mu.Unlock()
	select {
	case <-time.After(s.delay):
	case <-ctx.Done():
		return "", nil, nil, ctx.Err()
	}
	return s.Terminal.NewSession(ctx, label, panes)
}

// TestSimultaneousOpenEpicSameOpIDCreatesOneSession verifies that two
// concurrent OpenEpicFor calls with the same --op-id serialize under LockEpicOp,
// create exactly one Rex session, and return identical session IDs.
func TestSimultaneousOpenEpicSameOpIDCreatesOneSession(t *testing.T) {
	e, baseTerm, loc, goal := openEpicWorld(t)
	term := &slowNewSessionTerm{Terminal: baseTerm, delay: 80 * time.Millisecond}
	e.Rex = term
	e.RexOn = func(string) Terminal { return term }
	dir := filepath.Dir(goal)
	adoptPane(t, e, "block:epic-1-1", "claude-03", implementerRole)

	req := EpicRequest{Name: "dedup epic", Dir: dir, Goal: goal, OpID: "same-op-id-race"}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	start := make(chan struct{})
	var wg sync.WaitGroup
	results := make([]EpicResult, 2)
	errs := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			results[idx], errs[idx] = e.OpenEpic(ctx, loc, req)
		}(i)
	}
	close(start)
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("caller %d failed: %v", i, err)
		}
	}
	if results[0].SessionID == "" || results[0].SessionID != results[1].SessionID {
		t.Fatalf("session IDs differ: %q vs %q", results[0].SessionID, results[1].SessionID)
	}
	term.mu.Lock()
	calls := term.calls
	term.mu.Unlock()
	if calls != 1 {
		t.Fatalf("NewSession called %d times, want 1", calls)
	}
	if len(baseTerm.sessions_) != 1 {
		t.Fatalf("created %d sessions, want 1", len(baseTerm.sessions_))
	}
	if results[0].Replayed == results[1].Replayed {
		t.Fatalf("expected exactly one Replayed=true and one Replayed=false, got %v and %v", results[0].Replayed, results[1].Replayed)
	}
}

// TestCloseAndReviveSameSessionSerializeUnderEpicSessionLock verifies that
// closeEpic and ReviveEpic on the same session serialize cleanly under
// LockEpicSession without reviving a closed Epic.
func TestCloseAndReviveSameSessionSerializeUnderEpicSessionLock(t *testing.T) {
	base := &fakeTerm{
		state:      "idle",
		statusGone: true,
		windows:    map[string]string{"block:lead": "window:lead"},
		sessions:   map[string]string{"window:lead": "session:epic"},
	}
	entered := make(chan struct{})
	term := &slowKillTerm{
		Terminal: base,
		slowSess: "session:epic",
		delay:    120 * time.Millisecond,
		entered:  entered,
	}
	e := cleanEpicEnv(t, term)
	seedOpenEpic(t, e, "session:epic")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	wg.Add(1)
	var closeRes CloseResult
	var closeErr error
	go func() {
		defer wg.Done()
		closeRes, closeErr = e.CloseEpicFor(ctx, Operator{}, CloseRequest{Session: "session:epic", Asked: "close it", Force: true})
	}()

	// Wait until CloseEpicFor is inside KillSession (holding LockEpicSession,
	// having released LockEpicLifecycle after writing closing.json).
	<-entered

	reviveStart := time.Now()
	_, reviveErr := e.ReviveEpic(ctx, func(string) string { return "" }, ReviveRequest{Session: "session:epic", Asked: "revive it", Timeout: 50 * time.Millisecond})
	reviveWait := time.Since(reviveStart)

	wg.Wait()
	if closeErr != nil {
		t.Fatalf("CloseEpicFor failed: %v", closeErr)
	}
	if closeRes.LifecycleState != store.EpicClosed {
		t.Fatalf("close state=%q, want closed", closeRes.LifecycleState)
	}
	if reviveErr == nil {
		t.Fatal("ReviveEpic succeeded on a closing/closed Epic; want conflict refusal")
	}
	var fe *fault.Error
	if !errors.As(reviveErr, &fe) || fe.Code != fault.Conflict {
		t.Fatalf("ReviveEpic error = %v, want fault.Conflict", reviveErr)
	}
	// ReviveEpic must have waited for CloseEpicFor's LockEpicSession rather
	// than racing ahead during KillSession.
	if reviveWait < 80*time.Millisecond {
		t.Fatalf("ReviveEpic returned too quickly (%v), expected serialization behind LockEpicSession", reviveWait)
	}
	if len(base.writes) != 0 {
		t.Fatalf("ReviveEpic wrote to panes on a closed Epic: %+v", base.writes)
	}
}

type confirmRaceTerm struct {
	Terminal
	mu       sync.Mutex
	writeCh  chan struct{}
	writeOnce sync.Once
	writes   int
	sendKeys int
	detaches int
	resizes  int
	tiny     bool
	boxText  string
	oscState string
}

func (c *confirmRaceTerm) Write(ctx context.Context, block, data string) error {
	c.mu.Lock()
	c.writes++
	c.mu.Unlock()
	c.writeOnce.Do(func() {
		if c.writeCh != nil {
			close(c.writeCh)
		}
	})
	return c.Terminal.Write(ctx, block, data)
}

func (c *confirmRaceTerm) SendKeys(ctx context.Context, block string, keys ...string) error {
	c.mu.Lock()
	c.sendKeys++
	c.mu.Unlock()
	return c.Terminal.SendKeys(ctx, block, keys...)
}

func (c *confirmRaceTerm) DetachBlock(ctx context.Context, session, block string) error {
	c.mu.Lock()
	c.detaches++
	c.mu.Unlock()
	return c.Terminal.DetachBlock(ctx, session, block)
}

func (c *confirmRaceTerm) ResizeBlock(ctx context.Context, block string, cols, rows int) error {
	c.mu.Lock()
	c.resizes++
	c.mu.Unlock()
	return c.Terminal.ResizeBlock(ctx, block, cols, rows)
}

func (c *confirmRaceTerm) Size(ctx context.Context, block string) (rex.Size, error) {
	c.mu.Lock()
	tiny := c.tiny
	c.mu.Unlock()
	if tiny {
		return rex.Size{Columns: 10, Rows: 4}, nil
	}
	return c.Terminal.Size(ctx, block)
}

func (c *confirmRaceTerm) ProgramStatus(ctx context.Context, block string) (rex.Status, bool, error) {
	c.mu.Lock()
	st := c.oscState
	c.mu.Unlock()
	if st != "" {
		return rex.Status{State: st}, true, nil
	}
	return c.Terminal.ProgramStatus(ctx, block)
}

func (c *confirmRaceTerm) CaptureVT(ctx context.Context, block string) (string, error) {
	c.mu.Lock()
	box := c.boxText
	c.mu.Unlock()
	if box != "" {
		return box, nil
	}
	return c.Terminal.CaptureVT(ctx, block)
}

// TestConcurrentInjectAndWatchdogDeferDuringConfirm verifies that while an
// injector is inside confirm (outside LockInject, with an active leased
// PendingDoorbell), both a concurrent Inject and watchdog.recover complete
// quickly (<100ms), defer/abort cleanly, and neither erase the active doorbell
// nor type a second doorbell.
func TestConcurrentInjectAndWatchdogDeferDuringConfirm(t *testing.T) {
	emptyFixture, err := os.ReadFile(filepath.Join("..", "detect", "testdata", "claude-empty.ansi"))
	if err != nil {
		t.Fatal(err)
	}
	base := &fakeTerm{
		state:   "idle",
		fgPID:   os.Getpid(),
		windows: map[string]string{"block:a": "window:a"},
		screens: map[string]string{"block:a": string(emptyFixture)},
	}
	writeCh := make(chan struct{})
	term := &confirmRaceTerm{
		Terminal: base,
		writeCh:  writeCh,
		oscState: "idle",
	}
	e := realAmqEnv(t, base)
	e.Rex = term
	e.RexOn = func(string) Terminal { return term }
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	e.Now = func() time.Time { return now }
	e.Notify = func(string, string) {}
	if err := putSeed(e.Store, seed{
		Handle:    "claude-01",
		Kind:      core.Claude,
		Role:      implementerRole,
		Server:    fakeServer,
		BlockID:   "block:a",
		SessionID: "session:epic",
		WindowID:  "window:a",
		AgentPID:  os.Getpid(),
		AdoptedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.AMQ.EnsureMailbox(context.Background(), e.Paths.Root(), "claude-01"); err != nil {
		t.Fatal(err)
	}
	if err := amq.Send(context.Background(), e.AMQ, e.Paths.Root(), "human", "claude-01", "hello", "body"); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()

	// Start Injector 1: it writes the doorbell, releases LockInject, and enters
	// confirm polling (box stays with doorbell text until we advance status/empty).
	var o1 core.Outcome
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		o1 = e.Inject(ctx, InjectRequest{Handle: "claude-01", Root: e.Paths.Root()})
	}()

	<-writeCh
	// Wait briefly until LockInject is released and pending record has active token.
	var hasActive atomic.Bool
	deadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) {
		if rec, ok, err := e.Store.PendingRecord("block:a"); err == nil && ok && rec.Active(e.Now()) {
			hasActive.Store(true)
			term.mu.Lock()
			term.boxText = "❯ " + rec.Doorbell + "\n"
			term.mu.Unlock()
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !hasActive.Load() {
		t.Fatal("expected active leased PendingDoorbell while confirm polls")
	}

	// 1. Concurrent Inject must acquire LockInject quickly (<100ms), defer with
	// confirm_in_flight, send zero ctrl+u keystrokes, and not write a second doorbell.
	inj2Start := time.Now()
	o2 := e.Inject(ctx, InjectRequest{Handle: "claude-01", Root: e.Paths.Root()})
	inj2Dur := time.Since(inj2Start)
	if inj2Dur >= 100*time.Millisecond {
		t.Fatalf("concurrent Inject took %v during confirm, want < 100ms", inj2Dur)
	}
	if o2.Progress != core.Deferred || o2.Code != "confirm_in_flight" {
		t.Fatalf("concurrent Inject outcome = %+v, want Deferred confirm_in_flight", o2)
	}

	// 2. Concurrent watchdog.recover on the same block (tiny pane) must acquire
	// LockInject quickly (<100ms) and abort cleanly without detaching/resizing.
	term.mu.Lock()
	term.tiny = true
	term.mu.Unlock()
	rec, ok, err := e.agentOf("claude-01")
	if err != nil || !ok {
		t.Fatalf("agentOf: %v %v", ok, err)
	}
	ep := core.Episode{ID: "ep-1", Block: "block:a", Handle: "claude-01", PID: rec.pid()}
	wdStart := time.Now()
	v, werr := e.recover(ctx, rec, rec, &ep, Session{id: "session:epic"}, look{window: "window:a"})
	wdDur := time.Since(wdStart)
	if werr != nil {
		t.Fatalf("watchdog.recover error: %v", werr)
	}
	if v != notReady {
		t.Fatalf("watchdog.recover verdict = %v, want notReady", v)
	}
	if wdDur >= 100*time.Millisecond {
		t.Fatalf("watchdog.recover took %v during confirm, want < 100ms", wdDur)
	}

	// Now simulate the agent submitting the doorbell (empty box + OSC working)
	// so Injector 1 confirms cleanly.
	term.mu.Lock()
	term.tiny = false
	term.boxText = string(emptyFixture)
	term.oscState = "working"
	term.mu.Unlock()

	wg.Wait()
	if o1.Progress != core.Accepted {
		t.Fatalf("Injector 1 outcome = %+v, want Accepted", o1)
	}

	term.mu.Lock()
	writes, sendKeys, detaches, resizes := term.writes, term.sendKeys, term.detaches, term.resizes
	term.mu.Unlock()
	if writes != 1 {
		t.Fatalf("Rex.Write called %d times, want 1", writes)
	}
	if sendKeys != 0 {
		t.Fatalf("Rex.SendKeys (ctrl+u) called %d times, want 0", sendKeys)
	}
	if detaches != 0 || resizes != 0 {
		t.Fatalf("watchdog mutated block during confirm: detaches=%d resizes=%d", detaches, resizes)
	}
	if p, ok, err := e.Store.Pending("block:a"); err != nil || ok {
		t.Fatalf("expected Pending cleared after confirm, got %q ok=%v err=%v", p, ok, err)
	}
}

type leaseProtocolTerm struct {
	Terminal
	mu           sync.Mutex
	onWrite      func(call int, block, data string) error
	onStatus     func(block string) (rex.Status, bool, error)
	writes       int
	sendKeys     int
	boxText      string
	oscState     string
}

func (l *leaseProtocolTerm) Write(ctx context.Context, block, data string) error {
	l.mu.Lock()
	l.writes++
	call := l.writes
	fn := l.onWrite
	l.mu.Unlock()
	if fn != nil {
		if err := fn(call, block, data); err != nil {
			return err
		}
	}
	return l.Terminal.Write(ctx, block, data)
}

func (l *leaseProtocolTerm) SendKeys(ctx context.Context, block string, keys ...string) error {
	l.mu.Lock()
	l.sendKeys++
	l.mu.Unlock()
	return l.Terminal.SendKeys(ctx, block, keys...)
}

func (l *leaseProtocolTerm) ProgramStatus(ctx context.Context, block string) (rex.Status, bool, error) {
	l.mu.Lock()
	fn := l.onStatus
	st := l.oscState
	l.mu.Unlock()
	if fn != nil {
		return fn(block)
	}
	if st != "" {
		return rex.Status{State: st}, true, nil
	}
	return l.Terminal.ProgramStatus(ctx, block)
}

func (l *leaseProtocolTerm) CaptureVT(ctx context.Context, block string) (string, error) {
	l.mu.Lock()
	box := l.boxText
	l.mu.Unlock()
	if box != "" {
		return box, nil
	}
	return l.Terminal.CaptureVT(ctx, block)
}

func seedInjectLeaseWorld(t *testing.T, term Terminal, nowFn func() time.Time) (Env, string) {
	t.Helper()
	emptyFixture, err := os.ReadFile(filepath.Join("..", "detect", "testdata", "claude-empty.ansi"))
	if err != nil {
		t.Fatal(err)
	}
	base := &fakeTerm{
		state:   "idle",
		fgPID:   os.Getpid(),
		windows: map[string]string{"block:a": "window:a"},
		screens: map[string]string{"block:a": string(emptyFixture)},
	}
	if lt, ok := term.(*leaseProtocolTerm); ok {
		lt.Terminal = base
	}
	e := realAmqEnv(t, base)
	e.Rex = term
	e.RexOn = func(string) Terminal { return term }
	e.Now = nowFn
	e.Notify = func(string, string) {}
	if err := putSeed(e.Store, seed{
		Handle:    "claude-01",
		Kind:      core.Claude,
		Role:      implementerRole,
		Server:    fakeServer,
		BlockID:   "block:a",
		SessionID: "session:epic",
		WindowID:  "window:a",
		AgentPID:  os.Getpid(),
		AdoptedAt: nowFn(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.AMQ.EnsureMailbox(context.Background(), e.Paths.Root(), "claude-01"); err != nil {
		t.Fatal(err)
	}
	if err := amq.Send(context.Background(), e.AMQ, e.Paths.Root(), "human", "claude-01", "hello", "body"); err != nil {
		t.Fatal(err)
	}
	return e, string(emptyFixture)
}

// TestConfirmLeaseRefreshedAfterSlowWrite verifies that when Rex.Write is slow
// enough to consume the pre-write lease window, writeDoorbell refreshes the
// PendingDoorbell lease after Rex.Write succeeds and before releasing
// LockInject so concurrent injectors still defer across ConfirmBudget and the
// LockInject re-acquisition window.
func TestConfirmLeaseRefreshedAfterSlowWrite(t *testing.T) {
	var clockMu sync.Mutex
	curNow := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curNow
	}
	advanceClock := func(d time.Duration) time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		curNow = curNow.Add(d)
		return curNow
	}

	writeDone := make(chan struct{})
	var afterWriteTime time.Time
	term := &leaseProtocolTerm{
		oscState: "idle",
		onWrite: func(call int, block, data string) error {
			if call == 1 {
				// Simulate a slow Rex.Write that exceeds the pre-write lease.
				afterWriteTime = advanceClock(confirmLeaseFor + 2*time.Second)
				close(writeDone)
			}
			return nil
		},
	}
	e, emptyFixture := seedInjectLeaseWorld(t, term, nowFn)

	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()

	var o1 core.Outcome
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		o1 = e.Inject(ctx, InjectRequest{Handle: "claude-01", Root: e.Paths.Root()})
	}()

	waitSignal(t, ctx, writeDone, "Rex.Write")
	// Wait until writeDoorbell refreshes the lease and releases LockInject.
	var rec store.PendingDoorbell
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if r, ok, err := e.Store.PendingRecord("block:a"); err == nil && ok && !r.ExpiresAt.Before(afterWriteTime.Add(confirmLeaseFor)) {
			rec = r
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if rec.Token == "" {
		t.Fatalf("expected refreshed PendingDoorbell lease >= %v after slow write", afterWriteTime.Add(confirmLeaseFor))
	}
	term.mu.Lock()
	term.boxText = "❯ " + rec.Doorbell + "\n"
	term.mu.Unlock()

	// Even near the end of ConfirmBudget + confirmRelockFor, the refreshed lease
	// must still be active and force a concurrent injector to defer without
	// entering clearLeftover/eraseIfOurs.
	advanceClock(ConfirmBudget + confirmRelockFor)
	if !rec.Active(nowFn()) {
		t.Fatalf("refreshed lease expired before ConfirmBudget+confirmRelockFor: now=%v expires=%v", nowFn(), rec.ExpiresAt)
	}

	inj2Start := time.Now()
	o2 := e.Inject(ctx, InjectRequest{Handle: "claude-01", Root: e.Paths.Root()})
	if dur := time.Since(inj2Start); dur >= 100*time.Millisecond {
		t.Fatalf("concurrent Inject took %v during confirm, want < 100ms", dur)
	}
	if o2.Progress != core.Deferred || o2.Code != "confirm_in_flight" {
		t.Fatalf("concurrent Inject outcome = %+v, want Deferred confirm_in_flight", o2)
	}

	// Let Injector 1 confirm cleanly.
	term.mu.Lock()
	term.boxText = emptyFixture
	term.oscState = "working"
	term.mu.Unlock()

	wg.Wait()
	if o1.Progress != core.Accepted {
		t.Fatalf("Injector 1 outcome = %+v, want Accepted", o1)
	}
	term.mu.Lock()
	writes, sendKeys := term.writes, term.sendKeys
	term.mu.Unlock()
	if writes != 1 {
		t.Fatalf("Rex.Write called %d times, want 1", writes)
	}
	if sendKeys != 0 {
		t.Fatalf("Rex.SendKeys called %d times, want 0", sendKeys)
	}
}

// TestConfirmLeaseRefreshFailureFallsBackToSerialConfirm verifies that when
// Rex.Write exhausts the pre-write lease AND refreshing the post-write lease
// fails on disk, injectLeased keeps LockInject held and completes confirmation
// serially via confirmLocked so a concurrent injector cannot observe the
// expired pre-write lease and erase the in-flight doorbell.
func TestConfirmLeaseRefreshFailureFallsBackToSerialConfirm(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("cannot simulate EACCES on pending directory when running as root")
	}
	var clockMu sync.Mutex
	curNow := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curNow
	}
	advanceClock := func(d time.Duration) {
		clockMu.Lock()
		curNow = curNow.Add(d)
		clockMu.Unlock()
	}

	var pendingDir string
	writeDone := make(chan struct{})
	inConfirm1 := make(chan struct{})
	release1 := make(chan struct{})
	var statusCalls atomic.Int32
	var confirm1Once sync.Once

	term := &leaseProtocolTerm{
		oscState: "idle",
		onWrite: func(call int, block, data string) error {
			if call == 1 {
				// 1. Simulate a slow Rex.Write that exhausts the pre-write lease.
				advanceClock(confirmLeaseFor + 2*time.Second)
				// 2. Force the post-write SetPendingRecord refresh to fail on disk.
				if err := os.Chmod(pendingDir, 0o500); err != nil {
					return err
				}
				close(writeDone)
			}
			return nil
		},
		onStatus: func(block string) (rex.Status, bool, error) {
			// Calls 1 & 2 are Injector 1's pre-write assessActivity calls;
			// call 3 is Injector 1's first poll inside confirmLocked.
			n := statusCalls.Add(1)
			if n == 3 {
				confirm1Once.Do(func() { close(inConfirm1) })
				<-release1
				return rex.Status{State: "working"}, true, nil
			}
			select {
			case <-release1:
				return rex.Status{State: "working"}, true, nil
			default:
				return rex.Status{State: "idle"}, true, nil
			}
		},
	}
	e, emptyFixture := seedInjectLeaseWorld(t, term, nowFn)
	pendingDir = filepath.Join(e.Paths.Home, "pending")
	t.Cleanup(func() { _ = os.Chmod(pendingDir, 0o700) })

	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()

	var o1 core.Outcome
	var wg1 sync.WaitGroup
	wg1.Add(1)
	go func() {
		defer wg1.Done()
		o1 = e.Inject(ctx, InjectRequest{Handle: "claude-01", Root: e.Paths.Root()})
	}()

	var release1Once sync.Once
	closeRelease1 := func() { release1Once.Do(func() { close(release1) }) }
	t.Cleanup(closeRelease1)

	waitSignal(t, ctx, writeDone, "Rex.Write")
	waitSignal(t, ctx, inConfirm1, "confirmLocked status poll")

	// Confirm the on-disk pending record still holds the expired pre-write lease.
	rec, ok, err := e.Store.PendingRecord("block:a")
	if err != nil || !ok || rec.Token == "" {
		t.Fatalf("expected pre-write PendingDoorbell on disk, got %+v ok=%v err=%v", rec, ok, err)
	}
	if rec.Active(nowFn()) {
		t.Fatalf("expected pre-write lease to be expired after failed refresh: now=%v expires=%v", nowFn(), rec.ExpiresAt)
	}

	// Put our doorbell in the box so that if a concurrent injector bypassed
	// LockInject and reached clearLeftover, it would immediately erase it.
	term.mu.Lock()
	term.boxText = "❯ " + rec.Doorbell + "\n"
	term.mu.Unlock()

	// Start a concurrent injector on the same block. Because Injector 1 fell
	// back to confirmLocked under LockInject, Injector 2 must block until
	// Injector 1 finishes confirming rather than erasing the doorbell.
	inj2Done := make(chan core.Outcome, 1)
	go func() {
		inj2Done <- e.Inject(ctx, InjectRequest{Handle: "claude-01", Root: e.Paths.Root()})
	}()

	select {
	case o2 := <-inj2Done:
		t.Fatalf("concurrent Inject completed while confirmLocked held LockInject: %+v", o2)
	case <-time.After(150 * time.Millisecond):
	}

	term.mu.Lock()
	writesMid, sendKeysMid := term.writes, term.sendKeys
	term.mu.Unlock()
	if writesMid != 1 || sendKeysMid != 0 {
		t.Fatalf("concurrent Inject interfered during confirmLocked: writes=%d sendKeys=%d, want 1 and 0", writesMid, sendKeysMid)
	}

	// Restore pending directory writability (transient failure resolved) and
	// let Injector 1 observe submission and finish confirmation.
	if err := os.Chmod(pendingDir, 0o700); err != nil {
		t.Fatal(err)
	}
	term.mu.Lock()
	term.boxText = emptyFixture
	term.oscState = "working"
	term.mu.Unlock()
	closeRelease1()

	wg1.Wait()
	if o1.Progress != core.Accepted {
		t.Fatalf("Injector 1 outcome = %+v, want Accepted", o1)
	}

	var o2 core.Outcome
	select {
	case o2 = <-inj2Done:
	case <-time.After(2 * time.Second):
		t.Fatal("concurrent Inject did not unblock after confirmLocked released LockInject")
	}
	if o2.Progress != core.Deferred || o2.Code != core.CodeWorkingUnconfirmed {
		t.Fatalf("Injector 2 outcome after confirmLocked = %+v, want Deferred %q", o2, core.CodeWorkingUnconfirmed)
	}

	term.mu.Lock()
	writes, sendKeys := term.writes, term.sendKeys
	term.mu.Unlock()
	if writes != 1 {
		t.Fatalf("Rex.Write called %d times, want 1", writes)
	}
	if sendKeys != 0 {
		t.Fatalf("Rex.SendKeys called %d times, want 0", sendKeys)
	}
	if p, ok, err := e.Store.Pending("block:a"); err != nil || ok {
		t.Fatalf("expected Pending cleared after confirmLocked, got %q ok=%v err=%v", p, ok, err)
	}
}

// TestExpiredConfirmHandoffPreservesSuccessorRecord verifies that an expired
// confirm never erases, overwrites, or clears a successor's pending record —
// whether the successor holds a new active lease token or has already been
// demoted to a tokenless pending record (or cleared).
func TestExpiredConfirmHandoffPreservesSuccessorRecord(t *testing.T) {
	t.Run("ActiveSuccessor", func(t *testing.T) {
		var clockMu sync.Mutex
		curNow := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		nowFn := func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return curNow
		}
		advanceClock := func(d time.Duration) {
			clockMu.Lock()
			curNow = curNow.Add(d)
			clockMu.Unlock()
		}

		write1Done := make(chan struct{})
		write2Done := make(chan struct{})
		inConfirm1 := make(chan struct{})
		release1 := make(chan struct{})
		release2 := make(chan struct{})
		var statusCalls atomic.Int32
		var confirm1Once sync.Once

		term := &leaseProtocolTerm{
			oscState: "idle",
			onWrite: func(call int, block, data string) error {
				switch call {
				case 1:
					close(write1Done)
				case 2:
					close(write2Done)
				}
				return nil
			},
			onStatus: func(block string) (rex.Status, bool, error) {
				// Call 1 & 2 are Injector 1's pre-write assessActivity calls;
				// call 3 is Injector 1's first poll inside confirm (outside LockInject).
				n := statusCalls.Add(1)
				if n == 3 {
					confirm1Once.Do(func() { close(inConfirm1) })
					<-release1
					return rex.Status{State: "working"}, true, nil
				}
				// Wait for release2 once Injector 2 enters its confirm loop.
				select {
				case <-write2Done:
					select {
					case <-release2:
						return rex.Status{State: "working"}, true, nil
					default:
						return rex.Status{State: "idle"}, true, nil
					}
				default:
					return rex.Status{State: "idle"}, true, nil
				}
			},
		}
		e, emptyFixture := seedInjectLeaseWorld(t, term, nowFn)
		term.mu.Lock()
		term.boxText = emptyFixture
		term.mu.Unlock()

		ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
		defer cancel()

		var o1, o2 core.Outcome
		var wg1, wg2 sync.WaitGroup
		wg1.Add(1)
		go func() {
			defer wg1.Done()
			o1 = e.Inject(ctx, InjectRequest{Handle: "claude-01", Root: e.Paths.Root()})
		}()

		waitSignal(t, ctx, write1Done, "Injector 1 Rex.Write")
		waitSignal(t, ctx, inConfirm1, "Injector 1 confirm status poll")
		rec1, ok, err := e.Store.PendingRecord("block:a")
		if err != nil || !ok || rec1.Token == "" {
			t.Fatalf("expected Injector 1 leased PendingRecord, got %+v ok=%v err=%v", rec1, ok, err)
		}

		// Expire Injector 1's lease and start Injector 2.
		advanceClock(confirmLeaseFor + time.Second)
		wg2.Add(1)
		go func() {
			defer wg2.Done()
			o2 = e.Inject(ctx, InjectRequest{Handle: "claude-01", Root: e.Paths.Root()})
		}()

		waitSignal(t, ctx, write2Done, "Injector 2 Rex.Write")
		var rec2 store.PendingDoorbell
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if r, ok, err := e.Store.PendingRecord("block:a"); err == nil && ok && r.Token != "" && r.Token != rec1.Token {
				rec2 = r
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if rec2.Token == "" || rec2.Token == rec1.Token {
			t.Fatalf("expected Injector 2 to take over with a new token; rec1=%+v rec2=%+v", rec1, rec2)
		}

		// Let Injector 1 finish confirm and re-acquire LockInject while Injector 2
		// is still confirming. Injector 1 must not touch Injector 2's record.
		close(release1)
		wg1.Wait()
		if o1.Progress != core.Accepted {
			t.Fatalf("Injector 1 outcome = %+v, want Accepted", o1)
		}

		after1, ok, err := e.Store.PendingRecord("block:a")
		if err != nil || !ok {
			t.Fatalf("Injector 1 cleared successor pending record: ok=%v err=%v", ok, err)
		}
		if after1.Token != rec2.Token || after1.Doorbell != rec2.Doorbell {
			t.Fatalf("Injector 1 modified successor pending record: got %+v, want %+v", after1, rec2)
		}

		// Let Injector 2 finish confirm cleanly.
		close(release2)
		wg2.Wait()
		if o2.Progress != core.Accepted {
			t.Fatalf("Injector 2 outcome = %+v, want Accepted", o2)
		}
		term.mu.Lock()
		sendKeys := term.sendKeys
		term.mu.Unlock()
		if sendKeys != 0 {
			t.Fatalf("unexpected ctrl+u SendKeys during handoff: %d", sendKeys)
		}
	})

	t.Run("DemotedSuccessorRecord", func(t *testing.T) {
		var clockMu sync.Mutex
		curNow := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		nowFn := func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return curNow
		}
		advanceClock := func(d time.Duration) {
			clockMu.Lock()
			curNow = curNow.Add(d)
			clockMu.Unlock()
		}

		write1Done := make(chan struct{})
		inConfirm1 := make(chan struct{})
		release1 := make(chan struct{})
		var statusCalls atomic.Int32
		var confirm1Once sync.Once

		term := &leaseProtocolTerm{
			oscState: "idle",
			onWrite: func(call int, block, data string) error {
				if call == 1 {
					close(write1Done)
					return nil
				}
				// Injector 2's write fails, causing writeDoorbell to demote
				// Injector 2's pending record to tokenless plain text via SetPending.
				return errors.New("transient rex write failure")
			},
			onStatus: func(block string) (rex.Status, bool, error) {
				n := statusCalls.Add(1)
				if n == 3 {
					confirm1Once.Do(func() { close(inConfirm1) })
					<-release1
					return rex.Status{State: "working"}, true, nil
				}
				return rex.Status{State: "idle"}, true, nil
			},
		}
		e, emptyFixture := seedInjectLeaseWorld(t, term, nowFn)
		term.mu.Lock()
		term.boxText = emptyFixture
		term.mu.Unlock()

		ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
		defer cancel()

		var o1 core.Outcome
		var wg1 sync.WaitGroup
		wg1.Add(1)
		go func() {
			defer wg1.Done()
			o1 = e.Inject(ctx, InjectRequest{Handle: "claude-01", Root: e.Paths.Root()})
		}()

		waitSignal(t, ctx, write1Done, "Injector 1 Rex.Write")
		waitSignal(t, ctx, inConfirm1, "Injector 1 confirm status poll")

		// Expire Injector 1's lease and run Injector 2, which fails Rex.Write and
		// leaves a demoted (Token == "") pending record on disk.
		advanceClock(confirmLeaseFor + time.Second)
		o2 := e.Inject(ctx, InjectRequest{Handle: "claude-01", Root: e.Paths.Root()})
		if o2.Progress != core.Deferred || o2.Code != "rex_error" {
			t.Fatalf("Injector 2 outcome = %+v, want Deferred rex_error", o2)
		}
		demoted, ok, err := e.Store.PendingRecord("block:a")
		if err != nil || !ok || demoted.Token != "" || demoted.Doorbell == "" {
			t.Fatalf("expected demoted tokenless pending record after Injector 2 write error, got %+v ok=%v err=%v", demoted, ok, err)
		}

		// Now let Injector 1 finish confirm and re-acquire LockInject.
		// Because the on-disk record has Token == "" != token1, Injector 1 MUST
		// NOT clear or overwrite the successor's demoted pending record.
		close(release1)
		wg1.Wait()
		if o1.Progress != core.Accepted {
			t.Fatalf("Injector 1 outcome = %+v, want Accepted", o1)
		}
		after, ok, err := e.Store.PendingRecord("block:a")
		if err != nil || !ok {
			t.Fatalf("expired confirm cleared demoted successor pending record: ok=%v err=%v", ok, err)
		}
		if after.Token != "" || after.Doorbell != demoted.Doorbell {
			t.Fatalf("expired confirm altered demoted successor pending record: got %+v, want %+v", after, demoted)
		}
		term.mu.Lock()
		sendKeys := term.sendKeys
		term.mu.Unlock()
		if sendKeys != 0 {
			t.Fatalf("expired confirm sent %d ctrl+u keystrokes against demoted successor, want 0", sendKeys)
		}
	})

	t.Run("DemotedAndMissingSkipEraseAndOverwrite", func(t *testing.T) {
		now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		term := &leaseProtocolTerm{oscState: "idle"}
		e, _ := seedInjectLeaseWorld(t, term, func() time.Time { return now })
		rec, ok, err := e.agentOf("claude-01")
		if err != nil || !ok {
			t.Fatalf("agentOf: ok=%v err=%v", ok, err)
		}
		const (
			doorbell1 = "Check amq inbox for claude-01 (old)."
			doorbell2 = "Check amq inbox for claude-01 (successor)."
		)
		// Put doorbell1 in the input box so DecideConfirm chooses ClearOurText.
		term.mu.Lock()
		term.boxText = "❯ " + doorbell1 + "\n"
		term.mu.Unlock()

		// 1. Successor's demoted plain-text record on disk (Token == ""):
		// expired confirm with token-1 must neither send ctrl+u nor overwrite/clear.
		if err := e.Store.SetPending("block:a", doorbell2); err != nil {
			t.Fatal(err)
		}
		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		_ = e.confirm(canceledCtx, rec, doorbell1, "token-1", confirmBaseline{oscReports: true})

		after, ok, err := e.Store.PendingRecord("block:a")
		if err != nil || !ok || after.Token != "" || after.Doorbell != doorbell2 {
			t.Fatalf("confirm touched demoted successor record on ClearOurText path: got %+v ok=%v err=%v", after, ok, err)
		}
		term.mu.Lock()
		sendKeys := term.sendKeys
		term.mu.Unlock()
		if sendKeys != 0 {
			t.Fatalf("confirm sent %d ctrl+u keystrokes when successor record was demoted, want 0", sendKeys)
		}

		// 2. Pending record already cleared (!ok) on disk:
		// expired confirm must not send ctrl+u or resurrect a pending record.
		if err := e.Store.ClearPending("block:a"); err != nil {
			t.Fatal(err)
		}
		_ = e.confirm(canceledCtx, rec, doorbell1, "token-1", confirmBaseline{oscReports: true})
		if after, ok, err := e.Store.PendingRecord("block:a"); err != nil || ok {
			t.Fatalf("confirm resurrected cleared pending record: got %+v ok=%v err=%v", after, ok, err)
		}
		term.mu.Lock()
		sendKeys = term.sendKeys
		term.mu.Unlock()
		if sendKeys != 0 {
			t.Fatalf("confirm sent %d ctrl+u keystrokes when pending record was already cleared, want 0", sendKeys)
		}
	})
}

func waitSignal(t *testing.T, ctx context.Context, ch <-chan struct{}, desc string) {
	t.Helper()
	select {
	case <-ch:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for %s: %v", desc, ctx.Err())
	}
}

func cleanEpicEnv(t *testing.T, term Terminal) Env {
	t.Helper()
	p := store.Paths{Home: t.TempDir()}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	return Env{
		Paths:   p,
		Store:   store.Store{P: p},
		Rex:     term,
		RexOn:   func(string) Terminal { return term },
		AMQ:     &amq.Fake{},
		Now:     func() time.Time { return now },
		SelfBin: "corex",
	}
}

// Keep strings referenced for any future diagnostics formatting.
var _ = strings.TrimSpace
