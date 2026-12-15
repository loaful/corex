package app

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/corex/internal/rex"
)

// slowTerm answers each program status after delay, or, with hang set,
// only when the caller's context ends, as a stalled Rex would.
type slowTerm struct {
	*fakeTerm
	delay time.Duration
	hang  atomic.Bool
}

func (s *slowTerm) ProgramStatus(ctx context.Context, block string) (rex.Status, bool, error) {
	if s.hang.Load() {
		<-ctx.Done()
		return rex.Status{}, false, ctx.Err()
	}
	select {
	case <-time.After(s.delay):
	case <-ctx.Done():
		return rex.Status{}, false, ctx.Err()
	}
	return s.fakeTerm.ProgramStatus(ctx, block)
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
	t.Cleanup(func() { cancel() })
	return out, stop
}

func heartbeats(t *testing.T, out *syncBuffer) int {
	n := 0
	for _, f := range out.frames(t) {
		if f["type"] == "heartbeat" {
			n++
		}
	}
	return n
}

// Each agent's Rex look has its own bound: two agents at 70 ms each under a
// 200 ms heartbeat start the stream (Stitch PR #29's shared budget failed
// it with 0 frames), and a Rex that stops answering neither blocks the
// start nor stops the heartbeats.
func TestStreamLooksAreBoundedOneByOne(t *testing.T) {
	ticks := StreamTicks{Local: 15 * time.Millisecond, Rex: 30 * time.Millisecond, Heartbeat: 200 * time.Millisecond}
	sc := Scope{Kind: ScopeSession, Server: "unix:///fake.sock", SessionID: "session:s"}

	t.Run("slow agents", func(t *testing.T) {
		e, term := eventsWorld(t)
		slow := &slowTerm{fakeTerm: term, delay: 70 * time.Millisecond}
		e.Rex, e.RexOn = slow, func(string) Terminal { return slow }
		out, stop := streamWith(t, e, sc, ticks)
		snap := await(t, out, "the snapshot", func(f map[string]any) bool { return f["type"] == "snapshot" })
		if n := len(snap["agents"].([]any)); n != 2 {
			t.Fatalf("snapshot of %d agents, want 2:\n%s", n, dumpFrames(t, out))
		}
		await(t, out, "a heartbeat", func(f map[string]any) bool { return f["type"] == "heartbeat" })
		stop()
	})

	t.Run("hung Rex", func(t *testing.T) {
		e, term := eventsWorld(t)
		slow := &slowTerm{fakeTerm: term}
		slow.hang.Store(true)
		e.Rex, e.RexOn = slow, func(string) Terminal { return slow }
		out, stop := streamWith(t, e, sc, ticks)
		await(t, out, "the snapshot", func(f map[string]any) bool { return f["type"] == "snapshot" })
		deadline := time.Now().Add(3 * time.Second)
		for heartbeats(t, out) < 3 && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		if n := heartbeats(t, out); n < 3 {
			t.Fatalf("%d heartbeats in 3 s with Rex hung, want 3 or more:\n%s", n, dumpFrames(t, out))
		}
		stop()
	})
}
