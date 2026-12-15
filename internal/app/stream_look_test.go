package app

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/rex"
)

// lingerTerm slows or stalls chosen Rex reads. A slow read takes delay and
// honors its context; a stalled one ignores its context and returns only
// when the test ends, as rex's client does while a child holds its output
// open.
type lingerTerm struct {
	*fakeTerm
	mu      sync.Mutex
	delay   map[string]time.Duration
	stall   map[string]bool // a method, or "ListBlocks <session>"
	release chan struct{}
}

func newLingerTerm(t *testing.T, f *fakeTerm) *lingerTerm {
	l := &lingerTerm{fakeTerm: f, delay: map[string]time.Duration{}, stall: map[string]bool{}, release: make(chan struct{})}
	t.Cleanup(func() { close(l.release) })
	return l
}

func (l *lingerTerm) set(f func(l *lingerTerm)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	f(l)
}

func (l *lingerTerm) wait(ctx context.Context, keys ...string) error {
	l.mu.Lock()
	var stall bool
	var d time.Duration
	for _, k := range keys {
		stall = stall || l.stall[k]
		d = max(d, l.delay[k])
	}
	l.mu.Unlock()
	if stall {
		<-l.release
		return context.DeadlineExceeded
	}
	if d > 0 {
		select {
		case <-time.After(d):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (l *lingerTerm) ProgramStatus(ctx context.Context, block string) (rex.Status, bool, error) {
	if err := l.wait(ctx, "ProgramStatus"); err != nil {
		return rex.Status{}, false, err
	}
	return l.fakeTerm.ProgramStatus(ctx, block)
}

func (l *lingerTerm) CaptureVT(ctx context.Context, block string) (string, error) {
	if err := l.wait(ctx, "CaptureVT"); err != nil {
		return "", err
	}
	return l.fakeTerm.CaptureVT(ctx, block)
}

func (l *lingerTerm) InspectSession(ctx context.Context, id string) (rex.Session, error) {
	if err := l.wait(ctx, "InspectSession"); err != nil {
		return rex.Session{}, err
	}
	return l.fakeTerm.InspectSession(ctx, id)
}

func (l *lingerTerm) ListBlocks(ctx context.Context, session string) ([]rex.Block, error) {
	if err := l.wait(ctx, "ListBlocks", "ListBlocks "+session); err != nil {
		return nil, err
	}
	return l.fakeTerm.ListBlocks(ctx, session)
}

func streamWith(t *testing.T, e Env, sc Scope, ticks StreamTicks) (*syncBuffer, func()) {
	t.Helper()
	out := &syncBuffer{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- e.Stream(ctx, out, sc, ticks) }()
	stop := func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("stream: %v", err)
		}
	}
	t.Cleanup(cancel)
	return out, stop
}

func lingerWorld(t *testing.T) (Env, *lingerTerm) {
	e, term := eventsWorld(t)
	l := newLingerTerm(t, term)
	e.Rex, e.RexOn = l, func(string) Terminal { return l }
	return e, l
}

// heartbeatGaps are the gaps between the heartbeats out holds, by their at.
func heartbeatGaps(t *testing.T, out *syncBuffer) []time.Duration {
	var last time.Time
	var gaps []time.Duration
	for _, f := range out.frames(t) {
		if f["type"] != "heartbeat" {
			continue
		}
		at, err := time.Parse(time.RFC3339Nano, f["at"].(string))
		if err != nil {
			t.Fatal(err)
		}
		if !last.IsZero() {
			gaps = append(gaps, at.Sub(last))
		}
		last = at
	}
	return gaps
}

var lookTicks = StreamTicks{Local: 15 * time.Millisecond, Rex: 30 * time.Millisecond, Heartbeat: 200 * time.Millisecond}

// Each Rex read of a stream has its own bound (half a heartbeat, here
// 100 ms): agents whose status takes 70 ms each are all observed, which a
// budget shared by the roster would not allow (Stitch PR #29's failed the
// start), and a session label that never comes neither holds the first
// frame nor fails it.
func TestStreamReadsAreBoundedOneByOne(t *testing.T) {
	sc := Scope{Kind: ScopeSession, Server: "unix:///fake.sock", SessionID: "session:s"}
	t.Run("slow agents", func(t *testing.T) {
		e, l := lingerWorld(t)
		l.set(func(l *lingerTerm) { l.delay["ProgramStatus"] = 70 * time.Millisecond })
		out, stop := streamWith(t, e, sc, lookTicks)
		defer stop()
		snap := await(t, out, "the snapshot", func(f map[string]any) bool { return f["type"] == "snapshot" })
		agents := snap["agents"].([]any)
		if len(agents) != 2 {
			t.Fatalf("snapshot of %d agents, want 2:\n%s", len(agents), dumpFrames(t, out))
		}
		for _, x := range agents {
			a := x.(map[string]any)
			if field(a, "activity", "kind") == "observe_failed" || field(a, "activity", "state") != "idle" {
				t.Errorf("%v: activity %v, want each 70 ms look to succeed", field(a, "handle"), field(a, "activity"))
			}
		}
	})
	t.Run("a stalled session label", func(t *testing.T) {
		e, l := lingerWorld(t)
		l.set(func(l *lingerTerm) { l.stall["InspectSession"] = true })
		start := time.Now()
		out, stop := streamWith(t, e, sc, lookTicks)
		defer stop()
		await(t, out, "the snapshot", func(f map[string]any) bool { return f["type"] == "snapshot" })
		if took := time.Since(start); took > time.Second {
			t.Fatalf("the snapshot took %s behind a stalled label read", took)
		}
	})
}

// A Rex that stops answering, every read stalled past its context, holds
// back neither heartbeats nor what the stream reads locally: the Rex poll
// runs beside the emitter (Stitch PR #29's stream went quiet for the sum of
// its looks).
func TestStreamKeepsItsCadenceWhileRexStalls(t *testing.T) {
	sc := Scope{Kind: ScopeSession, Server: "unix:///fake.sock", SessionID: "session:s"}
	e, l := lingerWorld(t)
	out, stop := streamWith(t, e, sc, lookTicks)
	defer stop()
	await(t, out, "the snapshot", func(f map[string]any) bool { return f["type"] == "snapshot" })
	l.set(func(l *lingerTerm) {
		for _, m := range []string{"ProgramStatus", "CaptureVT", "InspectSession", "ListBlocks"} {
			l.stall[m] = true
		}
	})
	if err := e.Store.RecordInject("pi-01", core.Outcome{Progress: core.Deferred, Code: "box_not_found"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	await(t, out, "pi-01's doorbell, read locally", func(f map[string]any) bool {
		return f["type"] == "upsert" && f["key"] == "pi-01"
	})
	time.Sleep(1500 * time.Millisecond)
	gaps := heartbeatGaps(t, out)
	if len(gaps) < 5 {
		t.Fatalf("%d heartbeat gaps in 1.5 s with Rex stalled, want 5 or more:\n%s", len(gaps), dumpFrames(t, out))
	}
	for _, g := range gaps {
		if g > 2*lookTicks.Heartbeat {
			t.Errorf("a heartbeat gap of %s (heartbeat %s): %v", g, lookTicks.Heartbeat, gaps)
		}
	}
}

// With --all, a session whose layout stalls keeps its last layout while the
// others are read anew: a tab renamed in a healthy session is told.
func TestStreamAllKeepsAStalledSessionAndReadsTheRest(t *testing.T) {
	e, l := lingerWorld(t)
	out, stop := streamWith(t, e, Scope{Kind: ScopeAll, Server: "unix:///fake.sock"}, lookTicks)
	defer stop()
	await(t, out, "the snapshot", func(f map[string]any) bool { return f["type"] == "snapshot" })
	l.set(func(l *lingerTerm) { l.stall["ListBlocks session:t"] = true })
	l.fakeTerm.mu.Lock()
	l.fakeTerm.tabs["window:1"] = "Renamed"
	l.fakeTerm.mu.Unlock()
	await(t, out, "the renamed tab in session:s", func(f map[string]any) bool {
		return f["type"] == "upsert" && f["key"] == "codex-reviewer-01" && field(f["value"].(map[string]any), "tab") == "Renamed"
	})
	time.Sleep(300 * time.Millisecond)
	for _, f := range out.frames(t) {
		if f["type"] == "upsert" && f["key"] == "claude-01" && field(f["value"].(map[string]any), "pane") != "present" {
			t.Errorf("claude-01 in the stalled session:t lost its pane: %v", f)
		}
	}
}

// A screen capture that runs out while it decides an agent's activity
// fails the look, rather than leave a verdict drawn without it: agy's
// passive Approve plan reads as a permission prompt until its screen says
// otherwise.
func TestAStreamLookWhoseCaptureRunsOutFailed(t *testing.T) {
	e, term := agyEnv(t, core.Agy, approvePlan, agyArtifactViewer)
	l := newLingerTerm(t, term.fakeTerm)
	stalled := &agyCaptureStall{agyTerm: term, l: l}
	e.Rex, e.RexOn = stalled, func(string) Terminal { return stalled }
	l.set(func(l *lingerTerm) { l.stall["CaptureVT"] = true })
	rec := recordNamed(t, e, "codex")
	act := e.lookEnv(time.Second, 50*time.Millisecond).observeActivity(context.Background(), []agent{rec}, LazyScreen)
	if o := act[rec.Handle]; o == nil || !o.Err {
		t.Fatalf("activity %+v, want a failed look", o)
	}
}

// agyCaptureStall is agy's status with its screen capture stalled.
type agyCaptureStall struct {
	*agyTerm
	l *lingerTerm
}

func (a *agyCaptureStall) CaptureVT(ctx context.Context, block string) (string, error) {
	if err := a.l.wait(ctx, "CaptureVT"); err != nil {
		return "", err
	}
	return a.agyTerm.CaptureVT(ctx, block)
}
