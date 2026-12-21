package app

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/rex"
)

// Inject's budget fits amq's --inject-timeout, as WakeArgs passes it, with
// room for the process around it, and leaves the observation before the
// write a share of its own.
func TestInjectBudgetFitsAmqsInjectTimeout(t *testing.T) {
	args := amq.Waker{InjectVia: "/x/inject", Handle: "h", Root: "/r"}.WakeArgs()
	i := slices.Index(args, "--inject-timeout")
	if i < 0 || i+1 >= len(args) {
		t.Fatalf("WakeArgs passes no --inject-timeout: %q", args)
	}
	got, err := time.ParseDuration(args[i+1])
	if err != nil || got != amq.InjectTimeout {
		t.Fatalf("WakeArgs --inject-timeout %q (%v), want %s", args[i+1], err, amq.InjectTimeout)
	}
	if InjectBudget+injectHeadroom != amq.InjectTimeout || injectHeadroom < time.Second {
		t.Errorf("InjectBudget %s leaves %s of amq's %s, want at least 1s", InjectBudget, amq.InjectTimeout-InjectBudget, amq.InjectTimeout)
	}
	var production Env
	if observe := InjectBudget - production.afterWrite(); observe < 2*time.Second {
		t.Errorf("observing before the write gets %s of %s, want at least 2s", observe, InjectBudget)
	}
}

// stallTerm is a Rex that answers as slowly as it may: before the doorbell
// is written each call takes all but a moment of its context's time, and
// after it each call waits until its context ends and fails.
type stallTerm struct {
	*fakeTerm
	mu      sync.Mutex
	written bool
}

const stallSpare = 150 * time.Millisecond

func (s *stallTerm) stall(ctx context.Context) error {
	s.mu.Lock()
	written := s.written
	s.mu.Unlock()
	if written {
		<-ctx.Done()
		return ctx.Err()
	}
	if d, ok := ctx.Deadline(); ok {
		time.Sleep(time.Until(d.Add(-stallSpare)))
	}
	return nil
}

func (s *stallTerm) Foreground(ctx context.Context, b string) (rex.Process, bool, error) {
	if err := s.stall(ctx); err != nil {
		return rex.Process{}, false, err
	}
	return s.fakeTerm.Foreground(ctx, b)
}

func (s *stallTerm) ProgramStatus(ctx context.Context, b string) (rex.Status, bool, error) {
	if err := s.stall(ctx); err != nil {
		return rex.Status{}, false, err
	}
	return s.fakeTerm.ProgramStatus(ctx, b)
}

func (s *stallTerm) CaptureVT(ctx context.Context, b string) (string, error) {
	if err := s.stall(ctx); err != nil {
		return "", err
	}
	return s.fakeTerm.CaptureVT(ctx, b)
}

func (s *stallTerm) InspectBlock(ctx context.Context, b string) (rex.Block, error) {
	if err := s.stall(ctx); err != nil {
		return rex.Block{}, err
	}
	return s.fakeTerm.InspectBlock(ctx, b)
}

func (s *stallTerm) Title(ctx context.Context, b string) (string, error) {
	if err := s.stall(ctx); err != nil {
		return "", err
	}
	return s.fakeTerm.Title(ctx, b)
}

func (s *stallTerm) SendKeys(ctx context.Context, b string, keys ...string) error {
	if err := s.stall(ctx); err != nil {
		return err
	}
	return s.fakeTerm.SendKeys(ctx, b, keys...)
}

func (s *stallTerm) Write(ctx context.Context, b, data string) error {
	if err := s.stall(ctx); err != nil {
		return err
	}
	err := s.fakeTerm.Write(ctx, b, data)
	s.mu.Lock()
	s.written = true
	s.mu.Unlock()
	return err
}

// The slowest Inject amq can meet, with the production budgets: an
// observation that uses all its time and still writes, a confirmation that
// hears nothing back, and a ledger lock held elsewhere, so logging the
// attempt waits its whole bound. It reports its outcome within InjectBudget,
// so the progress line is out before amq's --inject-timeout (Finding 5's
// corex side; with 5 s to observe, as before, it took 9.9 s of amq's 10).
func TestTheSlowestInjectReportsWithinItsBudget(t *testing.T) {
	if testing.Short() {
		t.Skip("runs the production budgets in wall-clock time")
	}
	f := &fakeTerm{state: "idle"}
	e := fixture(t, f, "m1")
	e.timings = appTimings{} // the production budgets, not the test polls
	slow := &stallTerm{fakeTerm: f}
	e.Rex = slow
	e.RexOn = func(string) Terminal { return slow }
	unlock, err := e.Store.LockLedger(context.Background(), "codex")
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	start := time.Now()
	o := e.Inject(context.Background(), InjectRequest{Handle: "codex", Root: e.Paths.Root()})
	took := time.Since(start)
	if len(f.writes) != 1 {
		t.Fatalf("setup: the doorbell was not written (%+v, writes %q): the slowest path was not taken", o, f.writes)
	}
	if o.Progress == core.Accepted {
		t.Fatalf("a confirmation that heard nothing accepted: %+v", o)
	}
	if took > InjectBudget+250*time.Millisecond {
		t.Errorf("Inject took %s, over its %s budget (amq kills it at %s)", took, InjectBudget, amq.InjectTimeout)
	}
	t.Logf("slowest inject: %s, %+v", took, o)
}
