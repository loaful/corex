package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/corex/internal/fsutil"
	"github.com/loaful/corex/internal/store"
)

// A session watcher that gives up keeps watcher_stopped in the Epic's Hub
// inbox and rings the Hub once: nothing else says that departures and the
// lead's attention are no longer watched. A second give-up under the same
// lead lease keeps nothing more; a closing Epic keeps nothing (the close
// fence, as for every automatic attention row).
// placeLead lists the lead's pane in its session, so a look that succeeds
// finds the lead where it runs.
func placeLead(term *fakeTerm, session string) {
	term.mu.Lock()
	defer term.mu.Unlock()
	term.windows["block:lead"] = "window:epic"
	if term.sessions == nil {
		term.sessions = map[string]string{}
	}
	term.sessions["window:epic"] = session
}

func TestAWatcherThatGivesUpIsKeptInTheHub(t *testing.T) {
	was := watchEvery
	watchEvery = time.Millisecond
	t.Cleanup(func() { watchEvery = was })

	t.Run("kept once per lease and rung", func(t *testing.T) {
		e, key, hub := leadAttentionWorld(t)
		term := e.Rex.(*fakeTerm)
		term.listErr = errors.New("rex: no server")
		for i := 0; i < 2; i++ {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			err := e.WatchSession(ctx, key)
			cancel()
			if err == nil || errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("watch %d ended with %v, want it to give up on Rex", i, err)
			}
		}
		rows, rings := attentionRows(t, e, hub)
		if len(rows) != 1 || rows[0].Subject != "watcher_stopped" || rows[0].By != "claude-01" || rings != 1 {
			t.Fatalf("rows=%+v rings=%d, want one watcher_stopped row rung once", rows, rings)
		}
		if !strings.Contains(rows[0].Body, "rex: no server") || !strings.Contains(rows[0].Body, "claude-01") {
			t.Fatalf("the row does not say why or whose turn restarts it: %q", rows[0].Body)
		}
	})

	t.Run("a closing Epic keeps nothing", func(t *testing.T) {
		e, key, hub := leadAttentionWorld(t)
		if err := e.Store.MarkClosing(key.SessionID, store.Closing{At: e.Now()}); err != nil {
			t.Fatal(err)
		}
		e.Rex.(*fakeTerm).listErr = errors.New("rex: no server")
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = e.WatchSession(ctx, key)
		if rows, rings := attentionRows(t, e, hub); len(rows) != 0 || rings != 0 {
			t.Fatalf("a fenced Epic kept rows=%+v rings=%d", rows, rings)
		}
	})

	t.Run("the session's lock is free while it is kept", func(t *testing.T) {
		e, key, hub := leadAttentionWorld(t)
		term := e.Rex.(*fakeTerm)
		term.listErr = errors.New("rex: no server")
		var looks atomic.Int32
		term.listing = func(string) { looks.Add(1) }
		unlockLC, err := e.Store.LockEpicLifecycle(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- e.WatchSession(context.Background(), key) }()
		for looks.Load() < watchGiveUp {
			time.Sleep(time.Millisecond) // until the watcher has given up
		}
		free := false
		for end := time.Now().Add(3 * time.Second); time.Now().Before(end) && !free; time.Sleep(5 * time.Millisecond) {
			select {
			case err := <-done:
				unlockLC()
				t.Fatalf("the watcher ended (%v) before keeping its row", err)
			default:
			}
			once, cancel := context.WithCancel(context.Background())
			cancel()
			if unlock, err := e.Store.LockWatch(once, key); err == nil {
				unlock()
				free = true
			}
		}
		unlockLC()
		if err := <-done; err == nil {
			t.Fatal("the watcher did not give up")
		}
		if !free {
			t.Fatal("a lead's turn could not start a watcher while this one kept watcher_stopped")
		}
		if rows, _ := attentionRows(t, e, hub); len(rows) != 1 {
			t.Fatalf("rows=%+v, want the watcher_stopped row", rows)
		}
	})

	t.Run("a new outage after a good look is told again", func(t *testing.T) {
		e, key, hub := leadAttentionWorld(t)
		term := e.Rex.(*fakeTerm)
		placeLead(term, key.SessionID)
		term.listErr = errors.New("rex: no server")
		if err := e.WatchSession(context.Background(), key); err == nil {
			t.Fatal("the first watcher did not give up")
		}
		term.mu.Lock()
		term.listErr = nil
		calls := 0
		term.listing = func(string) {
			term.mu.Lock()
			defer term.mu.Unlock()
			if calls++; calls > 1 {
				term.listErr = errors.New("rex: gone again")
			}
		}
		term.mu.Unlock()
		if err := e.WatchSession(context.Background(), key); err == nil {
			t.Fatal("the second watcher did not give up")
		}
		rows, _ := attentionRows(t, e, hub)
		if len(rows) != 2 || !strings.Contains(rows[1].Body, "rex: gone again") {
			t.Fatalf("rows=%+v, want one watcher_stopped per outage", rows)
		}
	})

	t.Run("a watcher that is stopped did not fail", func(t *testing.T) {
		e, key, hub := leadAttentionWorld(t)
		term := e.Rex.(*fakeTerm)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		calls := 0
		term.listing = func(string) {
			if calls++; calls == watchGiveUp {
				cancel()
			}
		}
		term.listErr = errors.New("rex: no server")
		if err := e.WatchSession(ctx, key); !errors.Is(err, context.Canceled) {
			t.Fatalf("a stopped watcher ended with %v", err)
		}
		if rows, rings := attentionRows(t, e, hub); len(rows) != 0 || rings != 0 {
			t.Fatalf("a stopped watcher kept rows=%+v rings=%d", rows, rings)
		}
	})

	t.Run("kept when no one hears it, rung once someone does", func(t *testing.T) {
		e, key, hub := leadAttentionWorld(t)
		personal := seedOf(recordOf(t, e, "claude-09"))
		if err := unplant(e.Store, "claude-09"); err != nil {
			t.Fatal(err)
		}
		term := e.Rex.(*fakeTerm)
		placeLead(term, key.SessionID)
		term.listErr = errors.New("rex: no server")
		if err := e.WatchSession(context.Background(), key); err == nil {
			t.Fatal("the watcher did not give up")
		}
		rows, rings := attentionRows(t, e, hub)
		if len(rows) != 1 || rings != 0 {
			t.Fatalf("with no personal agent: rows=%+v rings=%d", rows, rings)
		}
		must(t, putSeed(e.Store, personal))
		must(t, e.AMQ.EnsureMailbox(context.Background(), e.Paths.Root(), "claude-09"))
		term.mu.Lock()
		term.listErr = nil
		term.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = e.WatchSession(ctx, key)
		}()
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(25 * time.Millisecond) {
			if r, ok, err := e.Store.HubRing(rows[0].HubKey, rows[0].Seq, rows[0].DedupeKey); err == nil && ok && r.State() == store.RingDelivered {
				break
			}
		}
		cancel()
		<-done
		if rows, rings := attentionRows(t, e, hub); len(rows) != 1 || rings != 1 {
			t.Fatalf("after the personal agent came back: rows=%+v rings=%d, want the row caught up", rows, rings)
		}
		if !recordOf(t, e, "claude-01").Live() {
			t.Fatal("setup: the good look took the lead for gone")
		}
	})

	t.Run("an answer written after the give-up is the next outage's", func(t *testing.T) {
		e, key, hub := leadAttentionWorld(t)
		t0 := time.Date(2026, 12, 15, 22, 0, 0, 0, time.UTC)
		e.Now = func() time.Time { return t0 }
		term := e.Rex.(*fakeTerm)
		placeLead(term, key.SessionID)
		term.listErr = errors.New("rex: no server")
		stop, err := e.watchSession(context.Background(), key, func() {})
		if stop == nil {
			t.Fatalf("the first watcher did not give up: %v", err)
		}
		// Before its row is kept, the next watcher (a lead's turn) looks
		// well and records it, as its first good look does.
		must(t, e.Store.SetWatchAnswered(key, e.Now()))
		e.noteWatcherStopped(context.Background(), key, *stop, err)
		// That watcher's own outage follows.
		term.mu.Lock()
		term.listErr = nil
		calls := 0
		term.listing = func(string) {
			term.mu.Lock()
			defer term.mu.Unlock()
			if calls++; calls > 1 {
				term.listErr = errors.New("rex: gone again")
			}
		}
		term.mu.Unlock()
		if err := e.WatchSession(context.Background(), key); err == nil {
			t.Fatal("the second watcher did not give up")
		}
		rows, _ := attentionRows(t, e, hub)
		if len(rows) != 2 || !strings.Contains(rows[1].Body, "rex: gone again") {
			t.Fatalf("rows=%+v, want each outage's own row", rows)
		}
	})
}

// The roster sweep a watcher starts beside its looks ends with the watcher:
// nothing of it writes to the state directory once WatchSession returned.
func TestAWatchersSweepEndsWithIt(t *testing.T) {
	was := watchEvery
	watchEvery = time.Millisecond
	t.Cleanup(func() { watchEvery = was })

	e, key, _ := leadAttentionWorld(t)
	e.Rex.(*fakeTerm).listErr = errors.New("rex: no server")
	sweeping := make(chan struct{})
	e.AMQ = hookQueue{
		Queue: e.AMQ,
		beforeCleanupHistory: func(string, time.Duration, string) error {
			close(sweeping)
			time.Sleep(500 * time.Millisecond) // a sweep slower than the watcher's looks
			return nil
		},
	}
	// The watcher's first look fails only once its sweep is under way.
	e.Rex.(*fakeTerm).listing = func(string) { <-sweeping }
	if err := e.WatchSession(context.Background(), key); err == nil {
		t.Fatal("the watcher did not give up")
	}
	once, cancel := context.WithCancel(context.Background())
	cancel() // a cancelled context tries the lock once
	unlock, err := fsutil.Flock(once, filepath.Join(e.Paths.Home, "roster-sweep.lock"))
	if err != nil {
		t.Fatal("the watcher returned while its roster sweep still ran")
	}
	unlock()
}

// A sweep the watcher cut short leaves the next watcher one that is due.
func TestASweepCutShortIsStillDue(t *testing.T) {
	e := fixture(t, &fakeTerm{})
	stamp := filepath.Join(e.Paths.Home, "roster-swept")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	e.sweepIfDue(ctx)
	if _, err := os.Stat(stamp); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a cancelled sweep left its stamp (%v): the next watcher waits out the interval", err)
	}
	e.sweepIfDue(context.Background())
	if _, err := os.Stat(stamp); err != nil {
		t.Fatalf("a finished sweep left no stamp: %v", err)
	}
}
