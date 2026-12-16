package app

import (
	"context"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// lines collects what an Env reports as progress.
type lines struct {
	mu  sync.Mutex
	got []string
}

func (l *lines) add(s string) { l.mu.Lock(); l.got = append(l.got, s); l.mu.Unlock() }

func (l *lines) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.got...)
}

// A wait for the Hub inbox says once that it waits and once how it ended,
// whatever its length; a read that does not wait says nothing.
func TestHubInboxWaitReportsItsStartAndEnd(t *testing.T) {
	e, hub := inboxWorld(t)
	var l lines
	e.Progress = l.add
	ctx, user := context.Background(), func(string) string { return "" }
	if _, err := e.ReadHubInbox(ctx, user, HubInboxRequest{Hub: hub}); err != nil || len(l.all()) != 0 {
		t.Fatalf("a read with no wait reported %q (%v)", l.all(), err)
	}
	if _, err := e.ReadHubInbox(ctx, user, HubInboxRequest{Hub: hub, Since: 3, Wait: 600 * time.Millisecond}); err != nil {
		t.Fatal(err)
	}
	got := l.all()
	if len(got) != 2 || !strings.HasPrefix(got[0], "waiting up to 600ms for the Hub inbox after seq 3") || !strings.HasPrefix(got[1], "no new Hub inbox entry after") {
		t.Fatalf("an empty wait reported %q", got)
	}
	// The entry arrives once the wait has said it waits: the reader has
	// taken its first look, so the append cannot win the race.
	l = lines{}
	e.Progress = func(m string) {
		l.add(m)
		if strings.HasPrefix(m, "waiting up to") {
			if _, _, err := e.Store.AppendHubInbox(ctx, hub, store.HubInboxEntry{Epic: "session:a", Kind: store.InboxAttention, By: "claude-01", DedupeKey: "p1"}, time.Now()); err != nil {
				t.Error(err)
			}
		}
	}
	if _, err := e.ReadHubInbox(ctx, user, HubInboxRequest{Hub: hub, Since: 3, Wait: 10 * time.Second}); err != nil {
		t.Fatal(err)
	}
	if got := l.all(); len(got) != 2 || got[1] != "the Hub inbox has 1 new entries" {
		t.Fatalf("a wait that got an entry reported %q", got)
	}
	// A wait whose read fails after it began says so, once.
	l = lines{}
	e.Progress = func(m string) {
		l.add(m)
		if strings.HasPrefix(m, "waiting up to") {
			if err := os.WriteFile(e.Store.P.HubInboxPath(hub), []byte("{not json\n"), 0o600); err != nil {
				t.Error(err)
			}
		}
	}
	if _, err := e.ReadHubInbox(ctx, user, HubInboxRequest{Hub: hub, Since: 99, Wait: 10 * time.Second}); err == nil {
		t.Fatal("a corrupt inbox read as fine")
	}
	if got := l.all(); len(got) != 2 || !strings.HasPrefix(got[1], "the wait for the Hub inbox failed after") {
		t.Fatalf("a failed wait reported %q", got)
	}
}

// A startup wait says what it waits for and how it ended: one line each,
// however many looks it took.
func TestAwaitStartupReportsItsStartAndEnd(t *testing.T) {
	e, term, _ := summonWorld(t)
	var l lines
	e.Progress = l.add
	term.mu.Lock()
	term.closed = append(term.closed, "block:gone")
	term.mu.Unlock()
	s, err := e.AwaitStartup(context.Background(), "block:gone", core.Codex)
	if err != nil || s.Status != core.StartupExited {
		t.Fatalf("%+v %v", s, err)
	}
	got := l.all()
	if len(got) != 2 || got[0] != "waiting for codex in block:gone to be adopted" || !strings.HasPrefix(got[1], "codex in block:gone not adopted: exited after") {
		t.Fatalf("reported %q", got)
	}
	// A dry run waits for nothing and reports nothing.
	l = lines{}
	e.preview = true
	_, _ = e.AwaitStartup(context.Background(), "block:gone", core.Codex)
	if got := l.all(); len(got) != 0 {
		t.Fatalf("a preview reported %q", got)
	}
}

// A startup wait that fails, or times out before its first look, still
// says how it ended, once.
func TestAwaitStartupReportsAFailedWait(t *testing.T) {
	e, term, _ := summonWorld(t)
	var l lines
	e.Progress = l.add
	e.Rex = blockFails{Terminal: term, block: "block:x"}
	if _, err := e.AwaitStartup(context.Background(), "block:x", core.Codex); err == nil {
		t.Fatal("a failing Rex waited fine")
	}
	if got := l.all(); len(got) != 2 || !strings.HasPrefix(got[1], "the wait for codex in block:x failed after") {
		t.Fatalf("a failed wait reported %q", got)
	}
	l = lines{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if s, err := e.AwaitStartup(ctx, "block:x", core.Codex); err != nil || s.Status != core.StartupTimeout {
		t.Fatalf("%+v %v", s, err)
	}
	if got := l.all(); len(got) != 2 || !strings.HasPrefix(got[1], "codex in block:x not adopted: timeout") {
		t.Fatalf("a wait out of time before its first look reported %q", got)
	}
}
