package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
)

// watchdog is one look of the lead's watchdog, for tests that drive it alone.
func (e Env) watchdog(ctx context.Context, orch agent, s Session) {
	if err := e.watchdogWithTracker(ctx, orch, s, nil); err != nil {
		fmt.Fprintf(Diagnostics, "watchdog: %v\n", err)
	}
}

// silentTerm is Rex going silent: once stalled, a pane read answers only when
// its caller gives up. asked counts the reads made of a stalled Rex.
type silentTerm struct {
	*fakeTerm
	stalled atomic.Bool
	asked   atomic.Int32
}

func (s *silentTerm) wait(ctx context.Context) error {
	if !s.stalled.Load() {
		return nil
	}
	s.asked.Add(1)
	<-ctx.Done()
	return fmt.Errorf("rex block call: %w", ctx.Err())
}

func (s *silentTerm) ProgramStatus(ctx context.Context, b string) (rex.Status, bool, error) {
	if err := s.wait(ctx); err != nil {
		return rex.Status{}, false, err
	}
	return s.fakeTerm.ProgramStatus(ctx, b)
}

func (s *silentTerm) CaptureVT(ctx context.Context, b string) (string, error) {
	if err := s.wait(ctx); err != nil {
		return "", err
	}
	return s.fakeTerm.CaptureVT(ctx, b)
}

// watchedSix is watcherWorld with six agents placed in the session, on term.
func watchedSix(t *testing.T) (Env, *silentTerm, core.SessionKey, []agent) {
	t.Helper()
	e, fake, key := watcherWorld(t)
	for i, b := range []string{"block:4", "block:5", "block:6"} {
		add(t, e, seed{Handle: core.Handle(fmt.Sprintf("codex-0%d", i+4)), Kind: core.Codex, Role: implementerRole, BlockID: b,
			Server: fakeServer, SessionID: key.SessionID, AgentPID: os.Getpid(), AdoptedAt: e.Now()})
	}
	for _, b := range []string{"block:o", "block:n", "block:w", "block:4", "block:5", "block:6"} {
		fake.windows[b] = "window:1"
	}
	term := &silentTerm{fakeTerm: fake}
	e.Rex, e.RexOn = term, func(string) Terminal { return term }
	return e, term, key, []agent{recordOf(t, e, "codex-01")}
}

// logLine is what a test reads of a line of watchdog.log.
type logLine struct {
	Handle string           `json:"handle"`
	Step   string           `json:"step"`
	Detail string           `json:"detail"`
	Phases map[string]int64 `json:"phases_ms"`
}

func watchdogLines(t *testing.T, e Env) []logLine {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(e.Paths.Logs(), "watchdog.log"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var out []logLine
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if l == "" {
			continue
		}
		var x logLine
		if err := json.Unmarshal([]byte(l), &x); err != nil {
			t.Fatalf("%q: %v", l, err)
		}
		out = append(out, x)
	}
	return out
}

// A look whose budget runs out in one agent's read stops there: no later
// agent is read, and the stall is one line, which says where it stopped, how
// many agents it left, and how long each phase took. The look still counts
// as answered, as any watchdog failure does.
func TestALookOutOfBudgetStopsAndIsLoggedOnce(t *testing.T) {
	e, term, key, keepers := watchedSix(t)
	diag := captureDiagnostics(t)
	term.stalled.Store(true)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := e.watchOnce(ctx, key, keepers); err != nil {
		t.Fatalf("the look counted against the watcher: %v", err)
	}
	if ctx.Err() == nil {
		t.Fatal("setup: the budget did not run out")
	}
	lines := watchdogLines(t, e)
	if len(lines) != 1 || lines[0].Step != "look" {
		dumpLog(t, e)
		t.Fatalf("%d lines for one stall, want one look line", len(lines))
	}
	if d := lines[0].Detail; !strings.Contains(d, "stopped at codex-01, 6 of 6 agents not looked at") || !strings.Contains(d, "deadline exceeded") {
		t.Fatalf("detail: %q", d)
	}
	if p := lines[0].Phases; p["watchdog"] < 100 || p["total"] < p["watchdog"] || p["layout"] >= p["watchdog"] {
		t.Fatalf("the phases do not show the stall in the watchdog: %v", p)
	}
	if n := term.asked.Load(); n != 1 {
		t.Fatalf("a stalled Rex was asked %d times, want once", n)
	}
	if strings.Contains(diag.String(), "deadline exceeded") {
		t.Fatalf("the stall was told again in the watcher's own log:\n%s", diag)
	}
}

// The wakers phase runs before the watchdog on the same budget: one that
// ends it is told once too, and the watchdog is not started.
func TestALookOutOfBudgetAtTheWakersIsLoggedOnce(t *testing.T) {
	e, term, key, keepers := watchedSix(t)
	diag := captureDiagnostics(t)
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	fake, ok := e.AMQ.(*amq.Fake)
	if !ok {
		t.Skip("needs the amq fake")
	}
	var once sync.Once
	fake.Fail = func(op string, _ []string) error {
		if !strings.HasPrefix(op, "wake") {
			return nil
		}
		once.Do(func() { cancel(errors.New("out of time")) })
		return context.DeadlineExceeded
	}
	if err := e.watchOnce(ctx, key, keepers); err != nil {
		t.Fatalf("the look counted against the watcher: %v", err)
	}
	lines := watchdogLines(t, e)
	if len(lines) != 1 || lines[0].Step != "look" || !strings.Contains(lines[0].Detail, "supervise the waker of codex-01") {
		dumpLog(t, e)
		t.Fatalf("want one look line naming the waker, got %+v", lines)
	}
	if strings.Contains(diag.String(), "deadline exceeded") || term.asked.Load() != 0 {
		t.Fatalf("told again, or went on: %s", diag)
	}
}

// A failure that is one agent's own is that agent's line, and the look goes
// on to the others.
func TestOneAgentsFailureDoesNotStopTheLook(t *testing.T) {
	e, term, key, keepers := watchedSix(t)
	bad := &badPane{Terminal: term, block: "block:n"}
	e.Rex, e.RexOn = bad, func(string) Terminal { return bad }
	if err := e.watchOnce(context.Background(), key, keepers); err != nil {
		t.Fatal(err)
	}
	lines := watchdogLines(t, e)
	if len(lines) == 0 {
		t.Fatal("the unreadable pane was not logged")
	}
	for _, l := range lines {
		if l.Handle != "codex-02" || l.Step != "error" {
			t.Fatalf("a line for another agent: %+v", l)
		}
	}
	for _, b := range []string{"block:o", "block:w", "block:4", "block:5", "block:6"} {
		if !bad.captured(b) {
			t.Fatalf("%s was not looked at", b)
		}
	}
}

// badPane fails every status and screen read of one block.
type badPane struct {
	Terminal
	block string
	mu    sync.Mutex
	seen  []string
}

func (p *badPane) ProgramStatus(ctx context.Context, b string) (rex.Status, bool, error) {
	if b == p.block {
		return rex.Status{}, false, errors.New("rex block call: exit 1: internal error")
	}
	return p.Terminal.ProgramStatus(ctx, b)
}

func (p *badPane) CaptureVT(ctx context.Context, b string) (string, error) {
	if b == p.block {
		return "", errors.New("rex capture: exit 1: internal error")
	}
	p.mu.Lock()
	p.seen = append(p.seen, b)
	p.mu.Unlock()
	return p.Terminal.CaptureVT(ctx, b)
}

func (p *badPane) captured(b string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, s := range p.seen {
		if s == b {
			return true
		}
	}
	return false
}

// A look that finished is logged only when it was slow, with its phases.
func TestOnlyASlowLookLogsItsPhases(t *testing.T) {
	e, _, _, keepers := watchedSix(t)
	quick := startPhases()
	quick.end("layout")
	e.logLook(keepers, quick, nil)
	if l := watchdogLines(t, e); len(l) != 0 {
		t.Fatalf("a quick look was logged: %+v", l)
	}
	slow := startPhases()
	slow.began, slow.last = slow.began.Add(-slowLook), slow.last.Add(-slowLook)
	slow.end("layout")
	slow.end("collect")
	e.logLook(keepers, slow, nil)
	l := watchdogLines(t, e)
	if len(l) != 1 || l[0].Step != "look" || l[0].Phases["layout"] < slowLook.Milliseconds() || l[0].Phases["collect"] > 1000 {
		t.Fatalf("a slow look: %+v", l)
	}
	if _, ok := l[0].Phases["watchdog"]; ok {
		t.Fatalf("a phase it did not reach is reported: %+v", l[0].Phases)
	}
}
