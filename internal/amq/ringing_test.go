package amq

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// ringingWaker is a waker of bob's, held in the middle of the doorbell for a
// waiting message until release: its injector waits for that. rings is how
// many doorbells it began.
func ringingWaker(t *testing.T, bin string) (w Waker, logDir string, st WakeState, rings func() int, release func()) {
	t.Helper()
	ctx := shortly(t)
	dir := t.TempDir()
	root := filepath.Join(dir, "root")
	for _, h := range []string{"alice", "bob"} {
		if err := EnsureMailbox(ctx, bin, root, h); err != nil {
			t.Fatal(err)
		}
	}
	calls, done := filepath.Join(dir, "calls"), filepath.Join(dir, "done")
	injector := filepath.Join(dir, "inject.sh")
	script := "#!/bin/sh\necho ring >>'" + calls + "'\nwhile [ -d '" + dir + "' ] && [ ! -e '" + done + "' ]; do sleep 0.05; done\necho AMQ_INJECT_PROGRESS=accepted >&2\n"
	if err := os.WriteFile(injector, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	w, logDir = Waker{InjectVia: injector, Handle: "bob", Root: root}, filepath.Join(dir, "logs")
	st, _, err := Ensure(ctx, bin, w, logDir)
	if err != nil {
		t.Fatal(err)
	}
	rings = func() int { b, _ := os.ReadFile(calls); return strings.Count(string(b), "\n") }
	release = func() {
		if err := os.WriteFile(done, nil, 0o600); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(func() {
		release()
		_, _ = RetireHandle(shortly(t), bin, root, "bob")
	})
	if err := SendKind(ctx, CLI{Bin: bin}, root, "alice", "bob", "todo", "s", "b"); err != nil {
		t.Fatal(err)
	}
	for rings() == 0 {
		if !wait(ctx) {
			t.Fatal("setup: the waker rang no doorbell")
		}
	}
	return w, logDir, st, rings, release
}

// wait pauses a poll, and is false once ctx ended.
func wait(ctx context.Context) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(20 * time.Millisecond):
		return true
	}
}

// A waker answers no probe while it rings a doorbell. It is alive: ensuring
// it keeps it, and does not ring that doorbell again with a new one.
func TestEnsureKeepsAWakerThatIsRinging(t *testing.T) {
	bin := realAmq(t)
	w, logDir, before, rings, release := ringingWaker(t, bin)
	st, decision, err := Ensure(shortly(t), bin, w, logDir)
	if err != nil || decision != DecisionKeep || !st.Live || st.Generation != before.Generation {
		t.Fatalf("a ringing waker: %+v %s %v, want %s kept", st, decision, err, before.Generation)
	}
	release()
	ctx := shortly(t)
	for st.Silent {
		if st, err = WakeCheck(ctx, bin, w.Root, w.Handle); err != nil {
			t.Fatal(err)
		}
	}
	if st.Generation != before.Generation || rings() != 1 {
		t.Fatalf("after the doorbell: %+v, %d rings; want the same waker and one", st, rings())
	}
}

// amq repairs a dead waker only from what it saved while it ran. One that
// died before that is refused every time; it is started afresh instead.
func TestEnsureStartsAWakerAmqWillNotRepair(t *testing.T) {
	bin := realAmq(t)
	ctx := shortly(t)
	dir := t.TempDir()
	root := filepath.Join(dir, "root")
	if err := EnsureMailbox(ctx, bin, root, "bob"); err != nil {
		t.Fatal(err)
	}
	injector := filepath.Join(dir, "inject.sh")
	if err := os.WriteFile(injector, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	w := Waker{InjectVia: injector, Handle: "bob", Root: root}
	dead, _, err := Ensure(ctx, bin, w, filepath.Join(dir, "logs"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = RetireHandle(shortly(t), bin, root, "bob") })
	// What a waker killed as it starts has not saved yet.
	floor := filepath.Join(root, "agents", "bob", ".wake.repair-floor")
	for {
		if _, err := os.Stat(floor); err == nil {
			break
		}
		if !wait(ctx) {
			t.Fatal("setup: the waker saved no repair floor")
		}
	}
	if err := syscall.Kill(dead.PID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(floor); err != nil {
		t.Fatal(err)
	}
	for st := dead; st.Live; {
		if st, err = WakeCheck(ctx, bin, root, "bob"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := WakeRepair(ctx, bin, root, "bob"); !errors.Is(err, errRepairRefused) {
		t.Fatalf("setup: the repair: %v, want it refused", err)
	}
	st, _, err := Ensure(ctx, bin, w, filepath.Join(dir, "logs"))
	if err != nil || !st.Live || st.PID == dead.PID {
		t.Fatalf("the waker amq will not repair: %+v %v, want a new one", st, err)
	}
}

// A waker that ends as it starts is told by its end, with where it says why:
// no time runs out first.
func TestAWakerThatEndsAsItStartsIsToldByItsEnd(t *testing.T) {
	script, _ := stubAmq(t, `case "$*" in *"wake check"*) echo '`+checkMissing+`' ;; *) exit 3 ;; esac`)
	dir := t.TempDir()
	w := Waker{InjectVia: "/x/inject", Handle: "bob", Root: dir}
	_, _, err := Ensure(shortly(t), script, w, filepath.Join(dir, "logs"))
	if err == nil || errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "exit status 3") || !strings.Contains(err.Error(), "bob.log") {
		t.Fatalf("a waker that ended at once: %v", err)
	}
}

// A waker that is slow to take its lock has not failed: its start says so when
// the time ends, whether amq's answer or the time came first.
func TestAWakerSlowToStartIsStillStarting(t *testing.T) {
	for name, check := range map[string]string{
		"amq answers": `echo '` + checkMissing + `'`,
		"amq is slow": `if [ -e "$0.started" ]; then exec sleep 5; fi; echo '` + checkMissing + `'`,
	} {
		t.Run(name, func(t *testing.T) {
			script, _ := stubAmq(t, `case "$*" in *"wake check"*) `+check+` ;; *) : > "$0.started"; exec sleep 5 ;; esac`)
			dir := t.TempDir()
			w := Waker{InjectVia: "/x/inject", Handle: "bob", Root: dir}
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			go func() { // the time ends once the waker was started
				for wait(ctx) {
					if _, err := os.Stat(script + ".started"); err == nil {
						time.Sleep(300 * time.Millisecond)
						cancel()
					}
				}
			}()
			_, _, err := Ensure(ctx, script, w, filepath.Join(dir, "logs"))
			if !errors.Is(err, ErrStarting) || !errors.Is(err, context.Canceled) {
				t.Fatalf("a waker slow to start: %v, want ErrStarting", err)
			}
		})
	}
}
