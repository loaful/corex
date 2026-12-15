package app

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/store"
)

// A session watcher that gives up keeps watcher_stopped in the Epic's Hub
// inbox and rings the Hub once: nothing else says that departures and the
// lead's attention are no longer watched. A second give-up under the same
// lead lease keeps nothing more; a closing Epic keeps nothing (the close
// fence, as for every automatic attention row).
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
}
