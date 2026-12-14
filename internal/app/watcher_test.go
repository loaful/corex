package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
)

// startPiAs starts a Pi session in b whose pane label (and so its role) is
// label.
func startPiAs(t *testing.T, e Env, term *fakeTerm, b, session, label string) (core.Handle, string) {
	t.Helper()
	term.mu.Lock()
	term.label = label
	term.mu.Unlock()
	defer func() {
		term.mu.Lock()
		term.label = ""
		term.mu.Unlock()
	}()
	return startPi(t, e, b, session)
}

func handlesOf(agents []core.Agent) []core.Handle {
	var out []core.Handle
	for _, a := range agents {
		out = append(out, a.Handle)
	}
	return out
}

// watcherWorld is an Epic, session:s, led by implementer codex-01 (its
// policy names it), with reviewer codex-02 and implementer codex-03, on a
// real amq.
func watcherWorld(t *testing.T) (Env, *fakeTerm, core.SessionKey) {
	t.Helper()
	term := &fakeTerm{state: "idle", fgPID: os.Getpid(), windows: map[string]string{}}
	e := realAmqEnv(t, term)
	p := epicPolicy("session:s", fakeServer, "", "claude-90", e.Now())
	p.LeadHandle = "codex-01"
	if err := e.Store.PutSessionPolicy(p); err != nil {
		t.Fatal(err)
	}
	for _, r := range []seed{
		{Handle: "codex-01", Role: implementerRole, BlockID: "block:o"},
		{Handle: "codex-02", Role: "reviewer", BlockID: "block:n"},
		{Handle: "codex-03", Role: implementerRole, BlockID: "block:w"},
	} {
		r.Kind, r.Server, r.SessionID, r.AgentPID, r.AdoptedAt = core.Codex, fakeServer, "session:s", os.Getpid(), e.Now()
		add(t, e, r)
	}
	return e, term, core.SessionKey{Server: fakeServer, SessionID: "session:s"}
}

func leave(t *testing.T, e Env, h core.Handle) {
	t.Helper()
	if err := putSeed(e.Store, departed(seedOf(recordOf(t, e, h)), e.Now())); err != nil {
		t.Fatal(err)
	}
}

// The watcher is the session's and watches while its lead is live: a
// second one finds the session's lock held, it ends once the lead left, and
// the lead's hooks start it. No other member keeps it running.
func TestSessionWatcherLivesWithTheLead(t *testing.T) {
	e, _, key := watcherWorld(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	defer cancel()
	first := make(chan error, 1)
	go func() { first <- e.WatchSession(ctx, key) }()
	time.Sleep(200 * time.Millisecond)
	// The second waits a second for the lock, finds it held, and returns.
	second, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel2()
	if err := e.WatchSession(second, key); err != nil {
		t.Fatalf("a second watcher: %v", err)
	}
	select {
	case err := <-first:
		t.Fatalf("the watcher ended with the lead live: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if err := <-first; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("the watcher ended on its own: %v", err)
	}

	leave(t, e, "codex-01")
	done := make(chan error, 1)
	go func() { done <- e.WatchSession(context.Background(), key) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the watcher outlived the lead, kept by a worker")
	}

	started := filepath.Join(t.TempDir(), "started")
	self := filepath.Join(t.TempDir(), "self.sh")
	if err := os.WriteFile(self, []byte("#!/bin/sh\necho \"$*\" >>'"+started+"'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	e.SelfBin = self
	if err := e.ensureSessionWatcher(recordOf(t, e, "codex-03")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if b, _ := os.ReadFile(started); len(b) != 0 {
		t.Fatalf("a worker started its session's watcher: %s", b)
	}
	lead := seedOf(recordOf(t, e, "codex-01"))
	lead.DepartedAt = nil
	if err := e.ensureSessionWatcher(lead.asAgent()); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(3 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if b, _ := os.ReadFile(started); strings.Contains(string(b), "__internal watch "+fakeServer+" session:s") {
			break
		}
		if time.Now().After(end) {
			t.Fatal("the lead did not start its session's watcher")
		}
	}
}

// Only a live lead placed in a session records its hand-back, and
// only a non-empty one the view can hold whole; nothing is stored otherwise.
func TestHandBackOnlyTheLeadRecords(t *testing.T) {
	e, _, key := watcherWorld(t)
	ctx := context.Background()
	add(t, e, seed{Handle: "pi-04", Kind: core.Pi, Role: core.PersonalRole, BlockID: "block:p", Server: fakeServer, SessionID: "session:s", AgentPID: os.Getpid(), AdoptedAt: e.Now()})
	for _, b := range []string{"block:n", "block:w", "block:p"} {
		if _, err := e.RecordHandBack(ctx, Location{Block: b}, "report"); !errors.Is(err, ErrRefused) {
			t.Fatalf("%s recorded a hand-back: %v", b, err)
		}
	}
	if _, err := e.RecordHandBack(ctx, Location{Block: "block:none"}, "report"); err == nil {
		t.Fatal("a pane without an agent recorded a hand-back")
	}
	for _, body := range []string{"", " \n\t", strings.Repeat("x", handBackMax+1)} {
		if _, err := e.RecordHandBack(ctx, Location{Block: "block:o"}, body); err == nil {
			t.Fatalf("a hand-back of %d bytes was recorded", len(body))
		}
	}
	if _, ok, err := e.Store.HandBack(key.SessionID); ok || err != nil {
		t.Fatalf("a refused hand-back was stored: %v %v", ok, err)
	}
	h, err := e.RecordHandBack(ctx, Location{Block: "block:o"}, "report")
	if err != nil || h.By != "codex-01" || h.Body != "report" || h.At.IsZero() {
		t.Fatalf("the lead's hand-back: %+v %v", h, err)
	}
	if got, ok, err := e.Store.HandBack(key.SessionID); !ok || err != nil || got.Body != "report" {
		t.Fatalf("stored %+v %v %v", got, ok, err)
	}
	leave(t, e, "codex-01")
	if _, err := e.RecordHandBack(ctx, Location{Block: "block:o"}, "late"); err == nil {
		t.Fatal("a departed lead recorded a hand-back")
	}
	if got, _, _ := e.Store.HandBack(key.SessionID); got.Body != "report" {
		t.Fatalf("a refused hand-back replaced the stored one: %+v", got)
	}
}

// callStats records total subprocess invocations and peak in-flight concurrency
// across timedTerm and timedQueue.
type callStats struct {
	calls       atomic.Int64
	inFlight    atomic.Int64
	maxInFlight atomic.Int64
}

func (s *callStats) enter() {
	s.calls.Add(1)
	cur := s.inFlight.Add(1)
	for {
		prev := s.maxInFlight.Load()
		if cur <= prev || s.maxInFlight.CompareAndSwap(prev, cur) {
			return
		}
	}
}

func (s *callStats) leave() {
	s.inFlight.Add(-1)
}

func (s *callStats) reset() {
	s.calls.Store(0)
	s.inFlight.Store(0)
	s.maxInFlight.Store(0)
}

// timedTerm wraps a fakeTerm to count every Rex CLI subprocess call and inject
// a configurable per-call delay outside fakeTerm.mu so parallel calls overlap.
type timedTerm struct {
	*fakeTerm
	delay time.Duration
	stats *callStats
}

func (t timedTerm) step(ctx context.Context) error {
	t.stats.enter()
	defer t.stats.leave()
	if t.delay <= 0 {
		return nil
	}
	timer := time.NewTimer(t.delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (t timedTerm) Whoami(ctx context.Context) (rex.Server, error) {
	if err := t.step(ctx); err != nil {
		return rex.Server{}, err
	}
	return t.fakeTerm.Whoami(ctx)
}

func (t timedTerm) Foreground(ctx context.Context, block string) (rex.Process, bool, error) {
	if err := t.step(ctx); err != nil {
		return rex.Process{}, false, err
	}
	return t.fakeTerm.Foreground(ctx, block)
}

func (t timedTerm) ProgramStatus(ctx context.Context, block string) (rex.Status, bool, error) {
	if err := t.step(ctx); err != nil {
		return rex.Status{}, false, err
	}
	return t.fakeTerm.ProgramStatus(ctx, block)
}

func (t timedTerm) CaptureVT(ctx context.Context, block string) (string, error) {
	if err := t.step(ctx); err != nil {
		return "", err
	}
	return t.fakeTerm.CaptureVT(ctx, block)
}

func (t timedTerm) InspectBlock(ctx context.Context, block string) (rex.Block, error) {
	if err := t.step(ctx); err != nil {
		return rex.Block{}, err
	}
	return t.fakeTerm.InspectBlock(ctx, block)
}

func (t timedTerm) InspectSession(ctx context.Context, session string) (rex.Session, error) {
	if err := t.step(ctx); err != nil {
		return rex.Session{}, err
	}
	return t.fakeTerm.InspectSession(ctx, session)
}

func (t timedTerm) ListBlocks(ctx context.Context, session string) ([]rex.Block, error) {
	if err := t.step(ctx); err != nil {
		return nil, err
	}
	return t.fakeTerm.ListBlocks(ctx, session)
}

func (t timedTerm) RenameBlock(ctx context.Context, block, label string) error {
	if err := t.step(ctx); err != nil {
		return err
	}
	return t.fakeTerm.RenameBlock(ctx, block, label)
}

func (t timedTerm) RenameWindow(ctx context.Context, window, label string) error {
	if err := t.step(ctx); err != nil {
		return err
	}
	return t.fakeTerm.RenameWindow(ctx, window, label)
}

func (t timedTerm) Title(ctx context.Context, block string) (string, error) {
	if err := t.step(ctx); err != nil {
		return "", err
	}
	return t.fakeTerm.Title(ctx, block)
}

func (t timedTerm) ListSessions(ctx context.Context) ([]string, error) {
	if err := t.step(ctx); err != nil {
		return nil, err
	}
	return t.fakeTerm.ListSessions(ctx)
}

func (t timedTerm) Size(ctx context.Context, block string) (rex.Size, error) {
	if err := t.step(ctx); err != nil {
		return rex.Size{}, err
	}
	return t.fakeTerm.Size(ctx, block)
}

// timedQueue wraps amq.Fake to count amq subprocesses and inject configurable
// per-call latency. Ensure models amq.WakeCheck's two sequential wakeCheckOnce
// subprocesses per steady-state keeper check.
type timedQueue struct {
	*amq.Fake
	delay time.Duration
	stats *callStats
}

func (q timedQueue) step(ctx context.Context) error {
	q.stats.enter()
	defer q.stats.leave()
	if q.delay <= 0 {
		return nil
	}
	timer := time.NewTimer(q.delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (q timedQueue) Ensure(ctx context.Context, w amq.Waker, logDir string) (amq.WakeState, amq.WakeDecision, error) {
	for range 2 {
		if err := q.step(ctx); err != nil {
			return amq.WakeState{}, 0, err
		}
	}
	return q.Fake.Ensure(ctx, w, logDir)
}

func (q timedQueue) EnsureMailbox(ctx context.Context, root, handle string) error {
	if err := q.step(ctx); err != nil {
		return err
	}
	return q.Fake.EnsureMailbox(ctx, root, handle)
}

func (q timedQueue) RetireHandle(ctx context.Context, root, handle string) (bool, error) {
	if err := q.step(ctx); err != nil {
		return false, err
	}
	return q.Fake.RetireHandle(ctx, root, handle)
}

func (q timedQueue) Post(ctx context.Context, root, verb string, args ...string) (amq.Sent, []byte, error) {
	if err := q.step(ctx); err != nil {
		return amq.Sent{}, nil, err
	}
	return q.Fake.Post(ctx, root, verb, args...)
}

func (q timedQueue) ThreadOpen(ctx context.Context, root, me string, handles []string) (amq.OpenObligations, error) {
	if err := q.step(ctx); err != nil {
		return amq.OpenObligations{}, err
	}
	return q.Fake.ThreadOpen(ctx, root, me, handles)
}

func (q timedQueue) Run(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer, args ...string) (int, error) {
	if err := q.step(ctx); err != nil {
		return 1, err
	}
	return q.Fake.Run(ctx, stdin, stdout, stderr, args...)
}

// watchBenchWorld creates a steady-state Epic with n Claude agents (claude-01
// as the lead keeper plus n-1 supervised peers), each with a live pane, tab,
// mailbox, and recent Claude transcript so every steady-state watcher probe runs.
func watchBenchWorld(tb testing.TB, n int, delay time.Duration) (Env, core.SessionKey, []agent, *callStats) {
	tb.Helper()
	var stats callStats
	home := tb.TempDir()
	transcriptHome := tb.TempDir()
	now := time.Date(2026, 11, 10, 2, 0, 0, 0, time.UTC)

	self := filepath.Join(tb.TempDir(), "corex")
	if err := os.WriteFile(self, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		tb.Fatal(err)
	}

	ft := &fakeTerm{
		state:   "idle",
		fgPID:   os.Getpid(),
		windows: map[string]string{},
		tabs:    map[string]string{},
		titles:  map[string]string{},
		fgs:     map[string]rex.Process{},
	}
	term := timedTerm{fakeTerm: ft, delay: delay, stats: &stats}
	fq := &amq.Fake{OpenObligations: &amq.OpenObligations{}}
	queue := timedQueue{Fake: fq, delay: delay, stats: &stats}

	paths := store.Paths{Home: home}
	e := Env{
		Paths:          paths,
		Store:          store.Store{P: paths},
		Rex:            term,
		RexOn:          func(string) Terminal { return term },
		AMQ:            queue,
		SelfBin:        self,
		Now:            func() time.Time { return now },
		TranscriptHome: transcriptHome,
		Notify:         func(string, string) {},
	}

	key := core.SessionKey{Server: fakeServer, SessionID: "session:s"}
	p := epicPolicy(key.SessionID, fakeServer, "", "claude-90", now)
	p.LeadHandle = "claude-01"
	if err := e.Store.PutSessionPolicy(p); err != nil {
		tb.Fatal(err)
	}

	var keepers []agent
	for i := 1; i <= n; i++ {
		h := core.Handle(fmt.Sprintf("claude-%02d", i))
		blk := fmt.Sprintf("block:%02d", i)
		win := fmt.Sprintf("window:%02d", i)
		sid := fmt.Sprintf("sid-%02d", i)
		role := "reviewer"
		if i == 1 {
			role = implementerRole
		}
		ft.windows[blk] = win
		ft.tabs[win] = core.PaneLabel(h, role, "")
		ft.titles[blk] = "claude"
		ft.fgs[blk] = rex.Process{PID: os.Getpid(), Name: "claude"}

		s := seed{
			Handle:         h,
			Kind:           core.Claude,
			Role:           role,
			Server:         fakeServer,
			SessionID:      key.SessionID,
			WindowID:       win,
			BlockID:        blk,
			AgentPID:       os.Getpid(),
			AgentSessionID: sid,
			AdoptedAt:      now,
		}
		if err := putSeed(e.Store, s); err != nil {
			tb.Fatal(err)
		}
		if err := fq.EnsureMailbox(context.Background(), paths.Root(), string(h)); err != nil {
			tb.Fatal(err)
		}
		tp := filepath.Join(transcriptHome, ".claude", "projects", "-Users-x--app", sid+".jsonl")
		if err := os.MkdirAll(filepath.Dir(tp), 0o700); err != nil {
			tb.Fatal(err)
		}
		row := fmt.Sprintf(`{"type":"assistant","timestamp":"%s","message":{"content":[{"type":"text","text":"ok"}]}}`+"\n", now.Format(time.RFC3339))
		if err := os.WriteFile(tp, []byte(row), 0o600); err != nil {
			tb.Fatal(err)
		}
		if i == 1 {
			rec, ok, err := e.agentOf(h)
			if err != nil || !ok {
				tb.Fatalf("load lead %s: %v %v", h, ok, err)
			}
			keepers = append(keepers, rec)
		}
	}

	// Warm up one tick with zero delay so the waker is live and view.json matches
	// the steady-state pulse before measurements begin.
	warm := e
	warm.Rex = ft
	warm.RexOn = func(string) Terminal { return ft }
	warm.AMQ = fq
	if err := warm.watchOnce(context.Background(), key, keepers); err != nil {
		tb.Fatalf("warm-up watchOnce: %v", err)
	}
	stats.reset()
	return e, key, keepers, &stats
}

// BenchmarkWatchOnce measures synthetic steady-state watchOnce throughput with
// 8 Claude agents and 10 ms simulated latency per fake subprocess call (not
// live Rex end-to-end latency).
func BenchmarkWatchOnce(b *testing.B) {
	const (
		agents  = 8
		perCall = 10 * time.Millisecond
	)
	e, key, keepers, stats := watchBenchWorld(b, agents, perCall)
	ctx := context.Background()

	b.ResetTimer()
	for b.Loop() {
		if err := e.watchOnce(ctx, key, keepers); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	if b.N > 0 {
		b.ReportMetric(float64(stats.calls.Load())/float64(b.N), "subprocs/op")
	}
}

// TestWatchOnceSubprocessCountAndConcurrencyCap guards steady-state subprocess
// deduplication (<= 2 + 4N + 2K), parallel probe overlap (peak concurrency >= 2),
// and the bounded concurrency cap (<= probeConcurrency) without relying on
// wall-clock timing thresholds.
func TestWatchOnceSubprocessCountAndConcurrencyCap(t *testing.T) {
	const (
		agents      = 10 // > probeConcurrency so the semaphore cap is exercised
		keepersCnt  = 1
		maxSubprocs = 2 + 4*agents + 2*keepersCnt // 44
		perCall     = 10 * time.Millisecond
	)
	e, key, keepers, stats := watchBenchWorld(t, agents, perCall)
	if err := e.watchOnce(context.Background(), key, keepers); err != nil {
		t.Fatalf("watchOnce: %v", err)
	}
	if got := stats.calls.Load(); got > maxSubprocs {
		t.Fatalf("steady-state watchOnce ran %d subprocesses, want <= %d (2 + 4*%d + 2*%d)", got, maxSubprocs, agents, keepersCnt)
	}
	peak := stats.maxInFlight.Load()
	if peak < 2 {
		t.Fatalf("steady-state watchOnce peak in-flight concurrency = %d, want >= 2 (probes should run in parallel)", peak)
	}
	if peak > probeConcurrency {
		t.Fatalf("steady-state watchOnce peak in-flight concurrency = %d, want <= %d (probeConcurrency)", peak, probeConcurrency)
	}
}

type blockingInspectTerm struct {
	*fakeTerm
	inspectCanceled chan struct{}
}

func (b blockingInspectTerm) InspectSession(ctx context.Context, _ string) (rex.Session, error) {
	<-ctx.Done()
	close(b.inspectCanceled)
	return rex.Session{}, ctx.Err()
}

// loadSession must return immediately when ListBlocks fails with rex.ErrNotFound
// without waiting for a slow InspectSession call, cancelling InspectSession.
func TestLoadSessionReturnsImmediatelyOnListBlocksError(t *testing.T) {
	ft := &fakeTerm{listErr: rex.ErrNotFound}
	term := blockingInspectTerm{fakeTerm: ft, inspectCanceled: make(chan struct{})}
	e := Env{Rex: term}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	start := time.Now()
	_, err := e.loadSession(ctx, fakeServer, "session:s")
	elapsed := time.Since(start)
	if !errors.Is(err, rex.ErrNotFound) {
		t.Fatalf("loadSession err = %v, want rex.ErrNotFound", err)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("loadSession waited %v on InspectSession after ListBlocks failed", elapsed)
	}
	select {
	case <-term.inspectCanceled:
	case <-time.After(time.Second):
		t.Fatal("InspectSession context was not cancelled when ListBlocks failed")
	}
}

type staggeredTerm struct {
	*fakeTerm
	delays map[string]time.Duration
}

func (s staggeredTerm) sleepBlock(ctx context.Context, block string) error {
	d := s.delays[block]
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s staggeredTerm) ProgramStatus(ctx context.Context, block string) (rex.Status, bool, error) {
	if err := s.sleepBlock(ctx, block); err != nil {
		return rex.Status{}, false, err
	}
	return s.fakeTerm.ProgramStatus(ctx, block)
}

func (s staggeredTerm) CaptureVT(ctx context.Context, block string) (string, error) {
	if err := s.sleepBlock(ctx, block); err != nil {
		return "", err
	}
	return s.fakeTerm.CaptureVT(ctx, block)
}

// Even when parallel watchdog probes finish in reverse handle order, side
// effects (watchdog.log and blocked.log) must be written in deterministic
// agent order.
func TestWatchdogDeterministicLogOrder(t *testing.T) {
	now := time.Date(2026, 11, 10, 2, 0, 0, 0, time.UTC)
	ft := &fakeTerm{
		state:   "blocked",
		fgPID:   os.Getpid(),
		windows: map[string]string{},
		tabs:    map[string]string{},
		states:  map[string]rex.Status{},
	}
	st := staggeredTerm{
		fakeTerm: ft,
		delays: map[string]time.Duration{
			"block:01": 30 * time.Millisecond,
			"block:02": 20 * time.Millisecond,
			"block:03": 10 * time.Millisecond,
			"block:04": 1 * time.Millisecond,
		},
	}
	home := t.TempDir()
	paths := store.Paths{Home: home}
	fq := &amq.Fake{}
	e := Env{
		Paths:  paths,
		Store:  store.Store{P: paths},
		Rex:    st,
		RexOn:  func(string) Terminal { return st },
		AMQ:    fq,
		Now:    func() time.Time { return now },
		Notify: func(string, string) {},
	}

	key := core.SessionKey{Server: fakeServer, SessionID: "session:s"}
	p := epicPolicy(key.SessionID, fakeServer, "", "claude-90", now)
	p.LeadHandle = "claude-01"
	if err := e.Store.PutSessionPolicy(p); err != nil {
		t.Fatal(err)
	}

	for i := 1; i <= 4; i++ {
		h := core.Handle(fmt.Sprintf("claude-%02d", i))
		blk := fmt.Sprintf("block:%02d", i)
		win := fmt.Sprintf("window:%02d", i)
		role := "reviewer"
		if i == 1 {
			role = implementerRole
		}
		ft.windows[blk] = win
		ft.tabs[win] = string(h)
		ft.states[blk] = rex.Status{State: "blocked", Kind: "permission", Msg: "Allow?"}
		if err := putSeed(e.Store, seed{
			Handle:         h,
			Kind:           core.Claude,
			Role:           role,
			Server:         fakeServer,
			SessionID:      key.SessionID,
			WindowID:       win,
			BlockID:        blk,
			AgentPID:       os.Getpid(),
			AgentSessionID: fmt.Sprintf("sid-%02d", i),
			AdoptedAt:      now,
		}); err != nil {
			t.Fatal(err)
		}
		if err := fq.EnsureMailbox(context.Background(), paths.Root(), string(h)); err != nil {
			t.Fatal(err)
		}
	}

	orch, ok, err := e.agentOf("claude-01")
	if err != nil || !ok {
		t.Fatalf("load lead: %v %v", ok, err)
	}
	sess, err := e.loadSession(context.Background(), fakeServer, key.SessionID)
	if err != nil {
		t.Fatal(err)
	}

	// First look starts blocked episodes; advance past StuckFor so all four log.
	e.watchdog(context.Background(), orch, sess)
	now = now.Add(core.StuckFor + time.Second)
	e.watchdog(context.Background(), orch, sess)

	wantHandles := []string{"claude-01", "claude-02", "claude-03", "claude-04"}

	blockedBytes, err := os.ReadFile(filepath.Join(paths.Logs(), "blocked.log"))
	if err != nil {
		t.Fatalf("read blocked.log: %v", err)
	}
	blockedLines := strings.Split(strings.TrimSpace(string(blockedBytes)), "\n")
	if len(blockedLines) != len(wantHandles) {
		t.Fatalf("blocked.log has %d lines, want %d:\n%s", len(blockedLines), len(wantHandles), blockedBytes)
	}
	for i, h := range wantHandles {
		if !strings.Contains(blockedLines[i], ": "+h+" (lead claude-01)") {
			t.Errorf("blocked.log line %d = %q, want handle %s", i, blockedLines[i], h)
		}
	}

	wdBytes, err := os.ReadFile(filepath.Join(paths.Logs(), "watchdog.log"))
	if err != nil {
		t.Fatalf("read watchdog.log: %v", err)
	}
	wdLines := strings.Split(strings.TrimSpace(string(wdBytes)), "\n")
	if len(wdLines) != len(wantHandles) {
		t.Fatalf("watchdog.log has %d lines, want %d:\n%s", len(wdLines), len(wantHandles), wdBytes)
	}
	for i, h := range wantHandles {
		if !strings.Contains(wdLines[i], `"handle":"`+h+`"`) {
			t.Errorf("watchdog.log line %d = %q, want handle %s", i, wdLines[i], h)
		}
	}
}

// Concurrent prepareInjector calls (as in superviseWatched) must never expose
// the injector wrapper with non-executable permissions between rename and chmod.
func TestPrepareInjectorConcurrentAlwaysExecutable(t *testing.T) {
	home := t.TempDir()
	e := Env{
		Paths:   store.Paths{Home: home},
		SelfBin: "/usr/local/bin/corex",
	}
	const workers = 8
	for iter := 0; iter < 20; iter++ {
		_ = os.Remove(e.injector())
		var wg sync.WaitGroup
		errs := make([]error, workers)
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				if err := e.prepareInjector(); err != nil {
					errs[i] = err
					return
				}
				st, err := os.Stat(e.injector())
				if err != nil {
					errs[i] = err
					return
				}
				if st.Mode().Perm() != 0o700 {
					errs[i] = fmt.Errorf("injector mode = %o, want 0700", st.Mode().Perm())
				}
			}(i)
		}
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Fatalf("iter %d worker %d: %v", iter, i, err)
			}
		}
	}
}
