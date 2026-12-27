package app

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
)

// bellWorld is a session of live agents whose doorbells ring until release:
// a waker answers no check meanwhile. Call ring once the waker of h runs.
type bellWorld struct {
	e       Env
	s       Session
	ring    func(h core.Handle)
	release func()
}

func newBellWorld(t *testing.T, ctx context.Context, handles ...core.Handle) *bellWorld {
	t.Helper()
	w := &bellWorld{e: realAmqEnv(t, &fakeTerm{state: "idle"}), s: Session{windowOf: map[string]string{}}}
	for _, h := range handles {
		r := windowAgent(t, w.e, h, core.Codex, "reviewer")
		w.s.server, w.s.id, w.s.windowOf[r.BlockID] = r.Server, r.SessionID, r.WindowID
	}
	root := w.e.Paths.Root()
	if f, ok := w.e.AMQ.(*amq.Fake); ok {
		w.ring = func(h core.Handle) { f.Ring(root, string(h), true) }
		w.release = func() {
			for _, h := range handles {
				f.Ring(root, string(h), false)
			}
		}
		return w
	}
	dir := t.TempDir()
	rang, done := filepath.Join(dir, "rang-"), filepath.Join(dir, "done")
	// Its arguments are: inject <handle> <root> <payload>.
	script := "#!/bin/sh\n: > '" + rang + "'\"$2\"\nwhile [ -d '" + dir + "' ] && [ ! -e '" + done + "' ]; do sleep 0.05; done\necho AMQ_INJECT_PROGRESS=accepted >&2\n"
	if err := os.WriteFile(w.e.SelfBin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	w.release = func() { _ = os.WriteFile(done, nil, 0o600) }
	t.Cleanup(w.release)
	w.ring = func(h core.Handle) {
		t.Helper()
		w.mail(t, ctx, h)
		for {
			if _, err := os.Stat(rang + string(h)); err == nil {
				return
			}
			if err := slowly(ctx, 20*time.Millisecond); err != nil {
				t.Fatalf("setup: the waker of %s rang no doorbell: %v", h, err)
			}
		}
	}
	return w
}

// releaseAfter ends the doorbells after d, or with the test.
func (w *bellWorld) releaseAfter(t *testing.T, d time.Duration) {
	timer := time.AfterFunc(d, w.release)
	t.Cleanup(func() { timer.Stop() })
}

func (w *bellWorld) mail(t *testing.T, ctx context.Context, h core.Handle) {
	t.Helper()
	const from = "sender"
	if err := w.e.AMQ.EnsureMailbox(ctx, w.e.Paths.Root(), from); err != nil {
		t.Fatal(err)
	}
	if err := amq.SendKind(ctx, w.e.AMQ, w.e.Paths.Root(), from, string(h), "todo", "s", "b"); err != nil {
		t.Fatal(err)
	}
}

// A waker that rings a doorbell answers no check for longer than a turn. A
// collect keeps it, and says nothing is wrong.
func TestACollectKeepsAWakerThatIsRinging(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	const h = "codex-reviewer-01"
	w := newBellWorld(t, ctx, h)
	if err := w.e.SuperviseSession(ctx, w.s); err != nil {
		t.Fatal(err)
	}
	before := wakeState(t, w.e, h)
	w.ring(h)
	w.releaseAfter(t, 3*superviseFor)
	if err := w.e.SuperviseSession(ctx, w.s); err != nil {
		t.Fatalf("a collect during a doorbell: %v", err)
	}
	if st := wakeState(t, w.e, h); !st.Live || st.Generation != before.Generation {
		t.Fatalf("the ringing waker was replaced: %+v, was %+v", st, before)
	}
}

// A waker brought back while mail waits rings at once, and answers no check
// until it has. It is back all the same.
func TestACollectBringsBackAWakerThatRingsAtOnce(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	const h = "codex-reviewer-01"
	w := newBellWorld(t, ctx, h)
	if err := w.e.SuperviseSession(ctx, w.s); err != nil {
		t.Fatal(err)
	}
	killWaker(t, w.e, h)
	w.mail(t, ctx, h)
	w.releaseAfter(t, 2*superviseFor)
	if err := w.e.SuperviseSession(ctx, w.s); err != nil {
		t.Fatalf("a collect that brought the waker back: %v", err)
	}
	if !wakerLive(t, w.e, h) {
		t.Fatal("the waker is still dead")
	}
}

// A waker silent for longer than any doorbell takes hangs. The collect says
// so, and serves the agent after it.
func TestACollectTellsAWakerThatHangs(t *testing.T) {
	defer func(d time.Duration) { silentFor = d }(silentFor)
	silentFor = 300 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	const hung, next = "codex-reviewer-01", "codex-reviewer-02"
	w := newBellWorld(t, ctx, hung, next)
	if _, fake := w.e.AMQ.(*amq.Fake); !fake && runtime.GOOS == "linux" {
		t.Skip("amq on Linux asks the kernel about a waker, not the waker itself, so it sees no hanging one")
	}
	if err := w.e.ensureWaker(ctx, recordNamed(t, w.e, hung)); err != nil {
		t.Fatal(err)
	}
	w.ring(hung)
	err := w.e.SuperviseSession(ctx, w.s)
	if err == nil || !strings.Contains(err.Error(), hung) || !strings.Contains(err.Error(), "hangs") || strings.Contains(err.Error(), next) {
		t.Fatalf("the error does not say that %s alone hangs: %v", hung, err)
	}
	if !wakerLive(t, w.e, next) {
		t.Fatalf("%s got no waker", next)
	}
}

// A start that outlasts one turn on a slow host is given another, and is no
// failure once the waker is up.
func TestAStartThatOutlastsATurnIsNoFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	const h = "codex-reviewer-01"
	w := newBellWorld(t, ctx, h)
	turns := 0
	w.e.AMQ = hookQueue{Queue: w.e.AMQ, beforeEnsure: func(ctx context.Context, _ string) error {
		if turns++; turns == 1 {
			<-ctx.Done()
		}
		return ctx.Err()
	}}
	if err := w.e.SuperviseSession(ctx, w.s); err != nil {
		t.Fatalf("a waker that took two turns to start: %v", err)
	}
	if !wakerLive(t, w.e, h) {
		t.Fatal("the waker is not up")
	}
}

// What a Stop hook does for its agent's waker keeps one that is ringing. The
// caller has more time than a hook: enough to replace it, were it taken for
// dead.
func TestStopKeepsAWakerThatIsRinging(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	const h = "codex-reviewer-01"
	w := newBellWorld(t, ctx, h)
	rec := recordNamed(t, w.e, h)
	if err := w.e.ensureWaker(ctx, rec); err != nil {
		t.Fatal(err)
	}
	before := wakeState(t, w.e, h)
	w.ring(h)
	if err := w.e.ensureWaker(ctx, rec); err != nil {
		t.Fatalf("supervising a ringing waker: %v", err)
	}
	if st := wakeState(t, w.e, h); st.Generation != before.Generation {
		t.Fatalf("the ringing waker was replaced: %+v, was %+v", st, before)
	}
}

// stuckEnsure is e with an amq that brings back no waker of h while its caller
// has time left.
func stuckEnsure(e Env, h core.Handle) Env {
	e.AMQ = hookQueue{Queue: e.AMQ, beforeEnsure: func(ctx context.Context, handle string) error {
		if handle == string(h) {
			<-ctx.Done()
		}
		return ctx.Err()
	}}
	return e
}

// One waker the session watcher cannot bring back costs neither the next one
// its turn nor the look its watchdog.
func TestAWakerThatCannotStartLeavesTheWatchersLookItsTime(t *testing.T) {
	e, term, key, _ := watchedSix(t)
	keepers := []agent{recordOf(t, e, "codex-01"), recordOf(t, e, "codex-02")}
	screens := &badPane{Terminal: term} // none is bad: it notes the screens read
	e.Rex, e.RexOn = screens, func(string) Terminal { return screens }
	diag := captureDiagnostics(t)
	if err := stuckEnsure(e, "codex-01").watchOnce(context.Background(), key, keepers); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(diag.String(), "supervise the waker of codex-01") || strings.Contains(diag.String(), "codex-02") {
		t.Errorf("the log does not name codex-01 alone:\n%s", diag)
	}
	if !wakerLive(t, e, "codex-02") {
		t.Error("codex-02 got no waker")
	}
	if !screens.captured("block:w") {
		t.Error("the look did not reach its watchdog")
	}
}

// A recipient whose waker cannot start costs the next recipient of the same
// mail nothing.
func TestAMailSendGivesEachRecipientsWakerItsTurn(t *testing.T) {
	e := realAmqEnv(t, &fakeTerm{})
	const stuck, next = "codex-reviewer-01", "codex-reviewer-02"
	windowAgent(t, e, stuck, core.Codex, "reviewer")
	windowAgent(t, e, next, core.Codex, "reviewer")
	diag := captureDiagnostics(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	stuckEnsure(e, stuck).repairWakers(ctx, []string{stuck, next})
	if !strings.Contains(diag.String(), stuck) || strings.Contains(diag.String(), next) {
		t.Errorf("the log does not name %s alone:\n%s", stuck, diag)
	}
	if !wakerLive(t, e, next) {
		t.Errorf("%s got no waker", next)
	}
}
