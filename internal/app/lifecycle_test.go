package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
)

// realAmqEnv is fixture plus an amq Queue and an injector script, for the
// paths that send mail and start and retire wakers. The Queue is amq.Fake, so
// these tests run where amq is not installed (CI); COREX_REAL=1 runs them
// against amq itself, the oracle the fake is held to.
func realAmqEnv(t *testing.T, term *fakeTerm) Env {
	t.Helper()
	e := fixture(t, term)
	if err := unplant(e.Store, "codex"); err != nil {
		t.Fatal(err)
	}
	injector := filepath.Join(t.TempDir(), "inject.sh")
	if err := os.WriteFile(injector, []byte("#!/bin/sh\necho AMQ_INJECT_PROGRESS=deferred >&2\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	e.SelfBin = injector
	// The injector is on PATH as corex, as an installed adapter is, so a
	// doorbell names the bare command and fits one row (core.Doorbell).
	e.LookPath = onPathAs(injector)
	if os.Getenv("COREX_REAL") != "1" {
		e.AMQ = &amq.Fake{}
		return e
	}
	amqBin, err := amq.ResolveBin()
	if err != nil {
		t.Fatalf("COREX_REAL=1 but %v", err)
	}
	e.AMQ = realQueue(amqBin)
	cleanupRealAmqWakers(t, e.Paths.Root(), amqBin)
	return e
}

// onPathAs is a LookPath that finds self as corex and every other CLI
// installed, as a nil LookPath assumes.
func onPathAs(self string) func(string) (string, error) {
	return func(bin string) (string, error) {
		if bin == bareAdapterCmd {
			return self, nil
		}
		return "/bin/" + bin, nil
	}
}

// realAmqFor bounds one use of the real amq by a test that set no deadline:
// amq wake retire can fail to return, and would hang the whole suite.
const realAmqFor = 30 * time.Second

// realQueue is the amq binary at bin as a test's Queue.
func realQueue(bin string) Queue { return boundedQueue{amq.CLI{Bin: bin}} }

// boundedQueue gives a call whose context has no deadline realAmqFor,
// so every helper and cleanup of a test has one.
type boundedQueue struct{ Queue }

func (q boundedQueue) unwrapQueue() Queue { return q.Queue }

func withDeadline(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, realAmqFor)
}

func (q boundedQueue) EnsureMailbox(ctx context.Context, root, handle string) error {
	ctx, cancel := withDeadline(ctx)
	defer cancel()
	return q.Queue.EnsureMailbox(ctx, root, handle)
}

func (q boundedQueue) RemoveMailbox(ctx context.Context, root, handle string) (amq.MailboxRemoval, error) {
	ctx, cancel := withDeadline(ctx)
	defer cancel()
	return q.Queue.RemoveMailbox(ctx, root, handle)
}

func (q boundedQueue) CleanupHistory(ctx context.Context, root string, olderThan time.Duration, maxSize string, dryRun bool) (amq.HistoryCleanup, error) {
	ctx, cancel := withDeadline(ctx)
	defer cancel()
	return q.Queue.CleanupHistory(ctx, root, olderThan, maxSize, dryRun)
}

func (q boundedQueue) WakeCheck(ctx context.Context, root, handle string) (amq.WakeState, error) {
	ctx, cancel := withDeadline(ctx)
	defer cancel()
	return q.Queue.WakeCheck(ctx, root, handle)
}

func (q boundedQueue) Ensure(ctx context.Context, w amq.Waker, logDir string) (amq.WakeState, amq.WakeDecision, error) {
	ctx, cancel := withDeadline(ctx)
	defer cancel()
	return q.Queue.Ensure(ctx, w, logDir)
}

func (q boundedQueue) RetireHandle(ctx context.Context, root, handle string) (bool, error) {
	ctx, cancel := withDeadline(ctx)
	defer cancel()
	return q.Queue.RetireHandle(ctx, root, handle)
}

func (q boundedQueue) ConfigureHolds(ctx context.Context, root, handle string, normal, low time.Duration) error {
	ctx, cancel := withDeadline(ctx)
	defer cancel()
	return q.Queue.ConfigureHolds(ctx, root, handle, normal, low)
}

func (q boundedQueue) Post(ctx context.Context, root, verb string, args ...string) (amq.Sent, []byte, error) {
	ctx, cancel := withDeadline(ctx)
	defer cancel()
	return q.Queue.Post(ctx, root, verb, args...)
}

func (q boundedQueue) ThreadOpen(ctx context.Context, root, me string, handles []string) (amq.OpenObligations, error) {
	ctx, cancel := withDeadline(ctx)
	defer cancel()
	return q.Queue.ThreadOpen(ctx, root, me, handles)
}

func (q boundedQueue) ThreadRead(ctx context.Context, root, me, thread string, agents, ids []string) ([]amq.ThreadMessage, error) {
	ctx, cancel := withDeadline(ctx)
	defer cancel()
	return q.Queue.ThreadRead(ctx, root, me, thread, agents, ids)
}

func (q boundedQueue) Run(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer, args ...string) (int, error) {
	ctx, cancel := withDeadline(ctx)
	defer cancel()
	return q.Queue.Run(ctx, stdin, stdout, stderr, args...)
}

// wakeCheck is amq.WakeCheck within realAmqFor.
func wakeCheck(bin, root, handle string) (amq.WakeState, error) {
	ctx, cancel := context.WithTimeout(context.Background(), realAmqFor)
	defer cancel()
	return amq.WakeCheck(ctx, bin, root, handle)
}

// awaitWakersStarted returns once every amq waker that runs under e's root has
// made the last write of its start. An agent is adopted while its waker still
// starts, so a test that compares the state directory calls this before the
// command under test: what the waker writes must not count as the command's.
// A waker is found by its command line, since it holds no lock at first. amq
// names its generation in .wake.prepared, mirrors that in .wake.state, touches
// presence.json, and then rings for the mail that is unread, logging each
// attempt and its result.
func awaitWakersStarted(t *testing.T, e Env) {
	t.Helper()
	if os.Getenv("COREX_REAL") != "1" {
		return
	}
	root := e.Paths.Root()
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		out, err := exec.Command("pgrep", "-f", "wake --root "+root+" ").Output()
		var exit *exec.ExitError
		if err != nil && !(errors.As(err, &exit) && exit.ExitCode() == 1) {
			t.Fatalf("list the wakers: %v", err)
		}
		starting := slices.DeleteFunc(strings.Fields(string(out)), func(pid string) bool { return wakerStarted(root, pid) })
		if len(starting) == 0 {
			return
		}
		if time.Now().After(end) {
			t.Logf("wakers %v still start", starting)
			return
		}
	}
}

// wakerStarted reports whether the waker pid under root has made the writes
// awaitWakersStarted waits for.
func wakerStarted(root, pid string) bool {
	read := func(path string, into any) (time.Time, bool) {
		info, err := os.Stat(path)
		if err != nil {
			return time.Time{}, false
		}
		b, err := os.ReadFile(path)
		return info.ModTime(), err == nil && json.Unmarshal(b, into) == nil
	}
	locks, _ := filepath.Glob(filepath.Join(root, "agents", "*", ".wake.lock"))
	for _, lock := range locks {
		var held struct {
			PID        int    `json:"pid"`
			Generation string `json:"generation"`
		}
		if _, ok := read(lock, &held); !ok || strconv.Itoa(held.PID) != pid {
			continue
		}
		dir := filepath.Dir(lock)
		var state struct {
			Prepared struct {
				Generation string `json:"generation"`
			} `json:"prepared"`
		}
		mirrored, ok := read(filepath.Join(dir, ".wake.state"), &state)
		if !ok || state.Prepared.Generation != held.Generation {
			return false
		}
		touched, ok := read(filepath.Join(dir, "presence.json"), &struct{}{})
		return ok && !touched.Before(mirrored) && rang(dir, mirrored)
	}
	return false
}

// rang reports whether amq has logged, after since, the result of a ring for
// each unread message of the mailbox dir, and no attempt without its result.
func rang(dir string, since time.Time) bool {
	unread, _ := os.ReadDir(filepath.Join(dir, "inbox", "new"))
	log, _ := os.ReadFile(filepath.Join(dir, "receipts", "notification-attempts.jsonl"))
	answered, pending := map[string]bool{}, false
	for line := range strings.Lines(string(log)) {
		var event struct {
			State      string    `json:"state"`
			RecordedAt time.Time `json:"recorded_at"`
			MessageIDs []string  `json:"message_ids"`
		}
		if json.Unmarshal([]byte(line), &event) != nil {
			return false
		}
		if event.RecordedAt.Before(since) {
			continue
		}
		pending = event.State == "attempt"
		for _, id := range event.MessageIDs {
			answered[id+".md"] = !pending
		}
	}
	return !pending && !slices.ContainsFunc(unread, func(m os.DirEntry) bool { return !answered[m.Name()] })
}

// cleanupRealAmqWakers stops every amq wake daemon started under root when
// the test ends, so tests that exercise the real amq binary leave no orphaned
// wakers behind: one still starting holds no lock yet, and is found by its
// command line.
func cleanupRealAmqWakers(t *testing.T, root, amqBin string) {
	t.Helper()
	t.Cleanup(func() {
		entries, _ := os.ReadDir(filepath.Join(root, "agents"))
		for _, entry := range entries {
			var pid int
			if st, err := wakeCheck(amqBin, root, entry.Name()); err == nil && st.PID > 0 {
				pid = st.PID
			}
			_, _ = realQueue(amqBin).RetireHandle(context.Background(), root, entry.Name())
			if st, err := wakeCheck(amqBin, root, entry.Name()); err == nil && st.PID > 0 {
				pid = st.PID
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
			if pid > 0 {
				var ws syscall.WaitStatus
				for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
					n, err := syscall.Wait4(pid, &ws, syscall.WNOHANG, nil)
					if n == pid || errors.Is(err, syscall.ECHILD) {
						break
					}
				}
			}
		}
		_ = exec.Command("pkill", "-KILL", "-f", "wake --root "+root+" ").Run()
	})
}

func unwrapQueue(q Queue) Queue {
	for {
		u, ok := q.(interface{ unwrapQueue() Queue })
		if !ok {
			return q
		}
		q = u.unwrapQueue()
	}
}

// hookQueue intercepts selected Queue operations on any Queue implementation
// (amq.Fake or amq.CLI) so fault-injection and race-scheduling tests run under
// both the default fake and COREX_REAL=1.
type hookQueue struct {
	Queue
	beforeEnsureMailbox  func(root, handle string) error
	beforeRemoveMailbox  func(root, handle string) error
	beforeCleanupHistory func(root string, olderThan time.Duration, maxSize string) error
	beforeWakeCheck      func(ctx context.Context, handle string) error
	beforeEnsure         func(ctx context.Context, handle string) error
	beforeRetireHandle   func(root, handle string) error
	afterRetireHandle    func(root, handle string) error
	beforePost           func(verb string, args []string) error
}

func (h hookQueue) unwrapQueue() Queue { return h.Queue }

func (h hookQueue) EnsureMailbox(ctx context.Context, root, handle string) error {
	if h.beforeEnsureMailbox != nil {
		if err := h.beforeEnsureMailbox(root, handle); err != nil {
			return err
		}
	}
	return h.Queue.EnsureMailbox(ctx, root, handle)
}

func (h hookQueue) RemoveMailbox(ctx context.Context, root, handle string) (amq.MailboxRemoval, error) {
	if h.beforeRemoveMailbox != nil {
		if err := h.beforeRemoveMailbox(root, handle); err != nil {
			return amq.MailboxRemoval{}, err
		}
	}
	return h.Queue.RemoveMailbox(ctx, root, handle)
}

func (h hookQueue) CleanupHistory(ctx context.Context, root string, olderThan time.Duration, maxSize string, dryRun bool) (amq.HistoryCleanup, error) {
	if h.beforeCleanupHistory != nil {
		if err := h.beforeCleanupHistory(root, olderThan, maxSize); err != nil {
			return amq.HistoryCleanup{}, err
		}
	}
	return h.Queue.CleanupHistory(ctx, root, olderThan, maxSize, dryRun)
}

func (h hookQueue) WakeCheck(ctx context.Context, root, handle string) (amq.WakeState, error) {
	if h.beforeWakeCheck != nil {
		if err := h.beforeWakeCheck(ctx, handle); err != nil {
			return amq.WakeState{}, err
		}
	}
	return h.Queue.WakeCheck(ctx, root, handle)
}

func (h hookQueue) Ensure(ctx context.Context, w amq.Waker, logDir string) (amq.WakeState, amq.WakeDecision, error) {
	if h.beforeEnsure != nil {
		if err := h.beforeEnsure(ctx, w.Handle); err != nil {
			return amq.WakeState{}, 0, err
		}
	}
	return h.Queue.Ensure(ctx, w, logDir)
}

func (h hookQueue) RetireHandle(ctx context.Context, root, handle string) (bool, error) {
	if h.beforeRetireHandle != nil {
		if err := h.beforeRetireHandle(root, handle); err != nil {
			return false, err
		}
	}
	retired, err := h.Queue.RetireHandle(ctx, root, handle)
	if err != nil {
		return retired, err
	}
	if retired && h.afterRetireHandle != nil {
		if err := h.afterRetireHandle(root, handle); err != nil {
			return retired, err
		}
	}
	return retired, nil
}

func (h hookQueue) Post(ctx context.Context, root, verb string, args ...string) (amq.Sent, []byte, error) {
	if h.beforePost != nil {
		if err := h.beforePost(verb, args); err != nil {
			return amq.Sent{}, nil, err
		}
	}
	return h.Queue.Post(ctx, root, verb, args...)
}

func wakeState(t *testing.T, e Env, h string) amq.WakeState {
	t.Helper()
	if f, ok := unwrapQueue(e.AMQ).(*amq.Fake); ok {
		return f.Waker(e.Paths.Root(), h)
	}
	st, err := wakeCheck(realBin(t, e), e.Paths.Root(), h)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// killWaker kills h's waker as a crash would, leaving its lock stale.
func killWaker(t *testing.T, e Env, h string) {
	t.Helper()
	if f, ok := unwrapQueue(e.AMQ).(*amq.Fake); ok {
		f.Kill(e.Paths.Root(), h)
		return
	}
	if err := syscall.Kill(wakeState(t, e, h).PID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
}

func wakerLive(t *testing.T, e Env, h string) bool { return wakeState(t, e, h).Live }

func TestAdoptThenDepartRetiresTheWaker(t *testing.T) {
	e := realAmqEnv(t, &fakeTerm{})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	a, err := e.Adopt(ctx, Location{Block: block}, core.Codex, HookInput{SessionID: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = e.AMQ.RetireHandle(context.Background(), e.Paths.Root(), "codex-01") })
	first := wakeState(t, e, "codex-01")
	if a.Agent.Handle != "codex-01" || !first.Live || first.Generation == "" {
		t.Fatalf("adoption: %+v waker %+v", a.Agent, first)
	}
	again, err := e.Adopt(ctx, Location{Block: block}, core.Codex, HookInput{SessionID: "s1"})
	if err != nil || again.Decision != amq.DecisionKeep || wakeState(t, e, "codex-01").Generation != first.Generation {
		t.Fatalf("re-adopting the same agent must keep its waker: %+v %v", again, err)
	}
	if err := e.Depart(ctx, Location{Block: block}, HookInput{SessionID: "another-session"}); err != nil {
		t.Fatal(err)
	}
	if !wakerLive(t, e, "codex-01") {
		t.Fatal("a SessionEnd from another agent session must change nothing")
	}
	if err := e.Depart(ctx, Location{Block: block}, HookInput{SessionID: "s1"}); err != nil {
		t.Fatal(err)
	}
	rec, _, _ := e.agentAt(block)
	if rec.Live() || wakerLive(t, e, "codex-01") {
		t.Fatalf("after departure: live=%v waker live=%v", rec.Live(), wakerLive(t, e, "codex-01"))
	}
}

// The record is written before the waker starts, so an adoption that fails
// while starting it still leaves the record departure and collection use.
func TestFailedWakerStartLeavesTheRecord(t *testing.T) {
	e := realAmqEnv(t, &fakeTerm{})
	// Make the waker unstartable: the injector wrapper's directory is a file.
	if err := os.MkdirAll(e.Paths.Home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Dir(e.injector()), []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := e.Adopt(ctx, Location{Block: block}, core.Codex, HookInput{}); err == nil {
		t.Fatal("adoption with a missing injector succeeded")
	}
	if rec, ok, err := e.agentAt(block); err != nil || !ok || !rec.Live() {
		t.Fatalf("no record left by a failed adoption: %+v %v %v", rec, ok, err)
	}
}

func TestCollectParksOnlyProvablyGoneAgents(t *testing.T) {
	term := &fakeTerm{}
	e := realAmqEnv(t, term)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := e.Adopt(ctx, Location{Block: block}, core.Codex, HookInput{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = e.AMQ.RetireHandle(context.Background(), e.Paths.Root(), "codex-01") })

	term.fgPID = 1 // an editor in front of a live agent
	if err := e.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	if rec, _, _ := e.agentAt(block); !rec.Live() || !wakerLive(t, e, "codex-01") {
		t.Fatal("a live agent behind another process was collected")
	}

	term.gone = true
	if err := e.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	if rec, _, _ := e.agentAt(block); rec.Live() || wakerLive(t, e, "codex-01") {
		t.Fatal("an agent whose block is gone was not collected")
	}

	// The reservation ends after ReserveFor.
	e.Now = func() time.Time { return time.Now().Add(ReserveFor + time.Hour) }
	if err := e.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := e.agentAt(block); ok {
		t.Fatal("an expired reservation was kept")
	}
}

// Pi delivers in-process: adopting it starts no waker, and retires one an
// earlier agent left in the same block so nothing types into Pi.
func TestPiAdoptionHasNoWaker(t *testing.T) {
	term := &fakeTerm{}
	e := realAmqEnv(t, term)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := e.Adopt(ctx, Location{Block: block}, core.Codex, HookInput{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = e.AMQ.RetireHandle(context.Background(), e.Paths.Root(), "codex-01") })
	if !wakerLive(t, e, "codex-01") {
		t.Fatal("setup: codex waker not live")
	}
	defer showing(term, block, exitedPID)()
	a, err := asAgent(e, exitedPID).Adopt(ctx, Location{Block: block}, core.Pi, HookInput{AgentPID: exitedPID})
	if err != nil {
		t.Fatal(err)
	}
	if a.Agent.Handle != "pi-01" || a.Agent.Kind != core.Pi || a.Agent.pid() != exitedPID {
		t.Fatalf("pi record: %+v", a.Agent)
	}
	if wakerLive(t, e, "codex-01") {
		t.Fatal("the previous agent's waker survived; it would type into Pi")
	}
}

// amq wake has no supervisor of its own. An agent ending its turn is the
// moment it starts depending on its waker, so Stop brings a dead one back.
func TestStopRevivesADeadWaker(t *testing.T) {
	e := realAmqEnv(t, &fakeTerm{state: "idle"})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := e.Adopt(ctx, Location{Block: block}, core.Codex, HookInput{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = e.AMQ.RetireHandle(context.Background(), e.Paths.Root(), "codex-01") })
	dead := wakeState(t, e, "codex-01")
	killWaker(t, e, "codex-01")
	for i := 0; i < 50 && wakerLive(t, e, "codex-01"); i++ {
		time.Sleep(100 * time.Millisecond)
	}
	if wakerLive(t, e, "codex-01") {
		t.Fatal("setup: the killed waker still reports live")
	}
	if _, err := e.Hook(ctx, EventStop, core.Codex, Location{Block: block}, HookInput{}); err != nil {
		t.Fatal(err)
	}
	if st := wakeState(t, e, "codex-01"); !st.Live || st.PID == dead.PID {
		t.Fatalf("Stop left the waker dead: %+v", st)
	}
}

// Pi has no waker; ending its run must not start one.
func TestStopStartsNoWakerForPi(t *testing.T) {
	e := realAmqEnv(t, &fakeTerm{state: "idle"})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := e.Adopt(ctx, Location{Block: block}, core.Pi, HookInput{AgentPID: os.Getpid()}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Hook(ctx, EventSettle, core.Pi, Location{Block: block}, HookInput{}); err != nil {
		t.Fatal(err)
	}
	if wakerLive(t, e, "pi-01") {
		_, _ = e.AMQ.RetireHandle(context.Background(), e.Paths.Root(), "pi-01")
		t.Fatal("a waker was started for Pi")
	}
}

// Homebrew installs into group-writable directories (Cellar is 0775), and
// amq refuses an --inject-via under one. Adoption must still start a waker:
// amq runs a wrapper from the private state directory instead.
func TestWakerStartsWhenTheBinaryLivesInAGroupWritableDir(t *testing.T) {
	e := realAmqEnv(t, &fakeTerm{})
	cellar := filepath.Join(t.TempDir(), "Cellar")
	if err := os.MkdirAll(cellar, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(cellar, 0o775); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(cellar, "inject.sh")
	script, err := os.ReadFile(e.SelfBin)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, script, 0o755); err != nil {
		t.Fatal(err)
	}
	e.SelfBin = bin
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := e.Adopt(ctx, Location{Block: block}, core.Codex, HookInput{}); err != nil {
		t.Fatalf("adoption with the binary under a group-writable dir: %v", err)
	}
	t.Cleanup(func() { _, _ = e.AMQ.RetireHandle(context.Background(), e.Paths.Root(), "codex-01") })
	st := wakeState(t, e, "codex-01")
	if !st.Live {
		t.Fatalf("waker not live: %+v", st)
	}
	// The binary moves (go install to brew, or an upgrade): the waker's
	// target stays the wrapper, so supervision keeps the same waker.
	moved := filepath.Join(t.TempDir(), "moved.sh")
	if err := os.WriteFile(moved, script, 0o755); err != nil {
		t.Fatal(err)
	}
	e.SelfBin = moved
	if err := e.SuperviseWaker(ctx, core.Codex, Location{Block: block}, HookInput{}); err != nil {
		t.Fatal(err)
	}
	if again := wakeState(t, e, "codex-01"); !again.Live || again.Generation != st.Generation {
		t.Fatalf("a moved binary replaced the waker: %+v -> %+v", st, again)
	}
	w, err := os.ReadFile(e.injector())
	if err != nil || !strings.Contains(string(w), moved) {
		t.Fatalf("the wrapper does not run the moved binary: %q %v", w, err)
	}
}

// needsAmq skips a test that exercises what only amq does (why), not the
// adapter's use of the Queue, unless it runs against amq (COREX_REAL=1).
func needsAmq(t *testing.T, e Env, why string) {
	t.Helper()
	if _, ok := unwrapQueue(e.AMQ).(*amq.Fake); ok {
		t.Skip("needs " + why + ", which amq.Fake does not emulate: run with COREX_REAL=1")
	}
}

// noOpenObligations states, for amq.Fake, that the test's world has no open
// obligations (the fake cannot compute them); amq itself computes them.
func noOpenObligations(e Env) {
	if f, ok := unwrapQueue(e.AMQ).(*amq.Fake); ok {
		f.OpenObligations = &amq.OpenObligations{}
	}
}

// realBin is the amq binary e runs, for a test that calls amq itself or wraps
// it in a fault-injecting script; under the fake such a test is skipped and
// runs with COREX_REAL=1.
func realBin(t *testing.T, e Env) string {
	t.Helper()
	c, ok := unwrapQueue(e.AMQ).(amq.CLI)
	if !ok {
		t.Skip("needs amq itself (it runs or wraps the binary): run with COREX_REAL=1")
	}
	return c.Bin
}
