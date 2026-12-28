package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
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
	for _, c := range []struct {
		waker   string // what the waker says of its timeout
		budget  time.Duration
		observe time.Duration
	}{
		{amq.InjectTimeout.String(), InjectBudget, 12 * time.Second},
		{"", untoldBudget, 2 * time.Second},
		{"soon", untoldBudget, 2 * time.Second},
		{"-1s", untoldBudget, 2 * time.Second},
		{"1h", InjectBudget, 12 * time.Second},
	} {
		budget := InjectBudgetFrom(func(k string) string {
			if k != amq.InjectTimeoutEnv {
				return ""
			}
			return c.waker
		})
		if budget != c.budget {
			t.Errorf("the budget under a waker that says %q is %s, want %s", c.waker, budget, c.budget)
		}
		var production Env
		start := time.Unix(0, 0)
		end := start.Add(budget)
		by := production.injectDeadlines(end)
		if observe := by.write.Sub(start); observe < c.observe {
			t.Errorf("observing before the write gets %s of %s, want at least %s", observe, budget, c.observe)
		}
		if confirm := by.confirm.Sub(by.write.Add(rex.CancelGrace)); confirm < ConfirmBudget {
			t.Errorf("confirming gets %s after a write that took its grace, want ConfirmBudget %s", confirm, ConfirmBudget)
		}
		if !by.write.Before(by.confirm) || !by.confirm.Add(rex.CancelGrace).Before(by.record) || !by.record.Before(by.escalate) || by.escalate.Add(rex.CancelGrace).After(end) {
			t.Errorf("step deadlines out of order or past the end: %+v, end %s", by, end)
		}
	}
}

// untoldBudget is Inject's under a waker with amq's --inject-timeout 10s,
// which corex passed before a waker said its own.
const untoldBudget = 9 * time.Second

// busyTerm is a Rex on a busy host: each call takes its time, and one whose
// context ends first fails.
type busyTerm struct {
	ctxTerm
	each time.Duration
}

func (b busyTerm) wait(ctx context.Context) {
	select {
	case <-ctx.Done():
	case <-time.After(b.each):
	}
}

func (b busyTerm) Foreground(ctx context.Context, id string) (rex.Process, bool, error) {
	b.wait(ctx)
	return b.ctxTerm.Foreground(ctx, id)
}

func (b busyTerm) ProgramStatus(ctx context.Context, id string) (rex.Status, bool, error) {
	b.wait(ctx)
	return b.ctxTerm.ProgramStatus(ctx, id)
}

func (b busyTerm) CaptureVT(ctx context.Context, id string) (string, error) {
	b.wait(ctx)
	return b.ctxTerm.CaptureVT(ctx, id)
}

func (b busyTerm) InspectBlock(ctx context.Context, id string) (rex.Block, error) {
	b.wait(ctx)
	return b.ctxTerm.InspectBlock(ctx, id)
}

func (b busyTerm) Write(ctx context.Context, id, data string) error {
	b.wait(ctx)
	return b.ctxTerm.Write(ctx, id, data)
}

// On a busy Mac each question to Rex takes most of a second. The doorbell is
// written all the same: put off, it rings only when amq tries again, after up
// to two minutes.
func TestADoorbellRingsThoughRexAnswersSlowly(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for a slow Rex in wall-clock time")
	}
	f := &fakeTerm{state: "idle", submit: true}
	e := fixture(t, f, "m1")
	e.timings = appTimings{} // the production budgets, not the test polls
	busy := busyTerm{ctxTerm{f}, 700 * time.Millisecond}
	e.Rex = busy
	e.RexOn = func(string) Terminal { return busy }
	start := time.Now()
	o := e.Inject(context.Background(), InjectRequest{Handle: "codex", Root: e.Paths.Root()})
	if o.Progress != core.Accepted || len(f.writes) != 1 {
		t.Fatalf("the doorbell was not rung: %+v, writes %q", o, f.writes)
	}
	t.Logf("rung in %s", time.Since(start))
}

// stallTerm is a Rex that answers as slowly as it may: before the doorbell
// is written each call takes all but a moment of its context's time, and
// after it each call is a real rex call whose wrapper's child holds rex's
// output open, so it ends only when its context does, and its grace after.
type stallTerm struct {
	*fakeTerm
	real    rex.Client
	mu      sync.Mutex
	written bool
}

const stallSpare = 150 * time.Millisecond

func (s *stallTerm) stall(ctx context.Context) error {
	s.mu.Lock()
	written := s.written
	s.mu.Unlock()
	if written {
		_, err := s.real.CaptureVT(ctx, "block:stall")
		if err == nil {
			err = errors.New("the stalled rex answered")
		}
		return err
	}
	if d, ok := ctx.Deadline(); ok {
		time.Sleep(time.Until(d.Add(-stallSpare)))
	}
	return nil
}

// heldOutputRex is a rex wrapper whose child outlives it holding its output.
func heldOutputRex(t *testing.T) rex.Client {
	t.Helper()
	dir := t.TempDir()
	pids := filepath.Join(dir, "pids")
	bin := filepath.Join(dir, "rex")
	script := "#!/bin/sh\nsleep 20 &\necho $! >> " + pids + "\nwait\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		b, _ := os.ReadFile(pids)
		for _, f := range strings.Fields(string(b)) {
			if pid, err := strconv.Atoi(f); err == nil {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
	return rex.Client{Bin: bin}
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
// observation that uses all its time and still writes, a confirmation whose
// rex calls end only with their context and its grace (a wrapper's child
// holding rex's output), and a ledger lock held elsewhere, so logging the
// attempt waits its whole bound. It reports its outcome within InjectBudget,
// so the progress line is out before amq's --inject-timeout (Finding 5's
// corex side; with each step's budget counted from its own start, as
// before, it took 9.9 s of amq's 10). It runs under a waker that gives 10 s,
// where the least is left over.
func TestTheSlowestInjectReportsWithinItsBudget(t *testing.T) {
	if testing.Short() {
		t.Skip("runs the production budgets in wall-clock time")
	}
	f := &fakeTerm{state: "idle"}
	e := fixture(t, f, "m1")
	e.timings = appTimings{} // the production budgets, not the test polls
	slow := &stallTerm{fakeTerm: f, real: heldOutputRex(t)}
	e.Rex = slow
	e.RexOn = func(string) Terminal { return slow }
	unlock, err := e.Store.LockLedger(context.Background(), "codex")
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), untoldBudget)
	defer cancel()
	o := e.Inject(ctx, InjectRequest{Handle: "codex", Root: e.Paths.Root()})
	took := time.Since(start)
	if len(f.writes) != 1 {
		t.Fatalf("setup: the doorbell was not written (%+v, writes %q): the slowest path was not taken", o, f.writes)
	}
	if o.Progress == core.Accepted {
		t.Fatalf("a confirmation that heard nothing accepted: %+v", o)
	}
	if took > untoldBudget+100*time.Millisecond {
		t.Errorf("Inject took %s, over its %s budget (amq kills it at %s)", took, untoldBudget, untoldBudget+injectHeadroom)
	}
	t.Logf("slowest inject: %s, %+v", took, o)
}

// The watchdog's handoff of a pane it found ready rings it with Inject's own
// budget, not what is left of the watcher's tick: Inject keeps most of its
// budget for the steps after the write, so a short tick would defer every
// delivery before observing.
func TestAReadyHandOffLateInATickStillRings(t *testing.T) {
	f := &fakeTerm{state: "idle", submit: true}
	e := fixture(t, f, "m1")
	live := ctxTerm{f}
	e.Rex = live
	e.RexOn = func(string) Terminal { return live }
	rec, ok, err := e.agentOf("codex")
	if err != nil || !ok {
		t.Fatalf("setup: agentOf codex: %v %v", ok, err)
	}
	tick, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	ep := core.Episode{ID: "codex-1", Handle: rec.Handle, Block: rec.BlockID}
	if err := e.handOff(tick, agent{}, rec, &ep, ready, nil); err != nil {
		t.Fatal(err)
	}
	if len(f.writes) != 1 {
		t.Fatalf("a ready pane with 1s of the tick left was not rung: writes %q", f.writes)
	}
}

// ctxTerm fails a call whose context has ended, as a real rex call does.
type ctxTerm struct{ *fakeTerm }

func (c ctxTerm) Foreground(ctx context.Context, b string) (rex.Process, bool, error) {
	if err := ctx.Err(); err != nil {
		return rex.Process{}, false, err
	}
	return c.fakeTerm.Foreground(ctx, b)
}

func (c ctxTerm) ProgramStatus(ctx context.Context, b string) (rex.Status, bool, error) {
	if err := ctx.Err(); err != nil {
		return rex.Status{}, false, err
	}
	return c.fakeTerm.ProgramStatus(ctx, b)
}

func (c ctxTerm) CaptureVT(ctx context.Context, b string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return c.fakeTerm.CaptureVT(ctx, b)
}

func (c ctxTerm) InspectBlock(ctx context.Context, b string) (rex.Block, error) {
	if err := ctx.Err(); err != nil {
		return rex.Block{}, err
	}
	return c.fakeTerm.InspectBlock(ctx, b)
}

func (c ctxTerm) Write(ctx context.Context, b, data string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return c.fakeTerm.Write(ctx, b, data)
}
