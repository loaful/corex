package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
)

// startPiAs starts a Pi session in b whose pane label (and so its role) is
// label.
func startPiAs(t *testing.T, e Env, term *fakeTerm, b, session, label string) (core.Handle, string) {
	t.Helper()
	term.mu.Lock()
	term.label = label
	term.mu.Unlock()
	defer func() {
		term.mu.Lock()
		term.label = ""
		term.mu.Unlock()
	}()
	return startPi(t, e, b, session)
}

func handlesOf(agents []core.Agent) []core.Handle {
	var out []core.Handle
	for _, a := range agents {
		out = append(out, a.Handle)
	}
	return out
}

// watcherWorld is an Epic, session:s, led by implementer codex-01 (its
// policy names it), with reviewer codex-02 and implementer codex-03, on a
// real amq.
func watcherWorld(t *testing.T) (Env, *fakeTerm, core.SessionKey) {
	t.Helper()
	term := &fakeTerm{state: "idle", fgPID: os.Getpid(), windows: map[string]string{}}
	e := realAmqEnv(t, term)
	p := epicPolicy("session:s", fakeServer, "", "claude-90", e.Now())
	p.LeadHandle = "codex-01"
	if err := e.Store.PutSessionPolicy(p); err != nil {
		t.Fatal(err)
	}
	for _, r := range []seed{
		{Handle: "codex-01", Role: implementerRole, BlockID: "block:o"},
		{Handle: "codex-02", Role: "reviewer", BlockID: "block:n"},
		{Handle: "codex-03", Role: implementerRole, BlockID: "block:w"},
	} {
		r.Kind, r.Server, r.SessionID, r.AgentPID, r.AdoptedAt = core.Codex, fakeServer, "session:s", os.Getpid(), e.Now()
		add(t, e, r)
	}
	return e, term, core.SessionKey{Server: fakeServer, SessionID: "session:s"}
}

func leave(t *testing.T, e Env, h core.Handle) {
	t.Helper()
	if err := putSeed(e.Store, departed(seedOf(recordOf(t, e, h)), e.Now())); err != nil {
		t.Fatal(err)
	}
}

// The watcher is the session's and watches while its lead is live: a
// second one finds the session's lock held, it ends once the lead left, and
// the lead's hooks start it. No other member keeps it running.
func TestSessionWatcherLivesWithTheLead(t *testing.T) {
	e, _, key := watcherWorld(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	defer cancel()
	first := make(chan error, 1)
	go func() { first <- e.WatchSession(ctx, key) }()
	time.Sleep(200 * time.Millisecond)
	// The second waits a second for the lock, finds it held, and returns.
	second, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel2()
	if err := e.WatchSession(second, key); err != nil {
		t.Fatalf("a second watcher: %v", err)
	}
	select {
	case err := <-first:
		t.Fatalf("the watcher ended with the lead live: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if err := <-first; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("the watcher ended on its own: %v", err)
	}

	leave(t, e, "codex-01")
	done := make(chan error, 1)
	go func() { done <- e.WatchSession(context.Background(), key) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the watcher outlived the lead, kept by a worker")
	}

	started := filepath.Join(t.TempDir(), "started")
	self := filepath.Join(t.TempDir(), "self.sh")
	if err := os.WriteFile(self, []byte("#!/bin/sh\necho \"$*\" >>'"+started+"'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	e.SelfBin = self
	if err := e.ensureSessionWatcher(recordOf(t, e, "codex-03")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if b, _ := os.ReadFile(started); len(b) != 0 {
		t.Fatalf("a worker started its session's watcher: %s", b)
	}
	lead := seedOf(recordOf(t, e, "codex-01"))
	lead.DepartedAt = nil
	if err := e.ensureSessionWatcher(lead.asAgent()); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(3 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if b, _ := os.ReadFile(started); strings.Contains(string(b), "__internal watch "+fakeServer+" session:s") {
			break
		}
		if time.Now().After(end) {
			t.Fatal("the lead did not start its session's watcher")
		}
	}
}

// Only a live lead placed in a session records its hand-back, and
// only a non-empty one the view can hold whole; nothing is stored otherwise.
func TestHandBackOnlyTheLeadRecords(t *testing.T) {
	e, _, key := watcherWorld(t)
	ctx := context.Background()
	add(t, e, seed{Handle: "pi-04", Kind: core.Pi, Role: core.PersonalRole, BlockID: "block:p", Server: fakeServer, SessionID: "session:s", AgentPID: os.Getpid(), AdoptedAt: e.Now()})
	for _, b := range []string{"block:n", "block:w", "block:p"} {
		if _, _, err := e.RecordHandBackWith(ctx, Location{Block: b}, HandBackRequest{Body: "report"}); !errors.Is(err, ErrRefused) {
			t.Fatalf("%s recorded a hand-back: %v", b, err)
		}
	}
	if _, _, err := e.RecordHandBackWith(ctx, Location{Block: "block:none"}, HandBackRequest{Body: "report"}); err == nil {
		t.Fatal("a pane without an agent recorded a hand-back")
	}
	for _, body := range []string{"", " \n\t", strings.Repeat("x", handBackMax+1)} {
		if _, _, err := e.RecordHandBackWith(ctx, Location{Block: "block:o"}, HandBackRequest{Body: body}); err == nil {
			t.Fatalf("a hand-back of %d bytes was recorded", len(body))
		}
	}
	if _, ok, err := e.Store.HandBack(key.SessionID); ok || err != nil {
		t.Fatalf("a refused hand-back was stored: %v %v", ok, err)
	}
	h, _, err := e.RecordHandBackWith(ctx, Location{Block: "block:o"}, HandBackRequest{Body: "report"})
	if err != nil || h.By != "codex-01" || h.Body != "report" || h.At.IsZero() {
		t.Fatalf("the lead's hand-back: %+v %v", h, err)
	}
	if got, ok, err := e.Store.HandBack(key.SessionID); !ok || err != nil || got.Body != "report" {
		t.Fatalf("stored %+v %v %v", got, ok, err)
	}
	leave(t, e, "codex-01")
	if _, _, err := e.RecordHandBackWith(ctx, Location{Block: "block:o"}, HandBackRequest{Body: "late"}); err == nil {
		t.Fatal("a departed lead recorded a hand-back")
	}
	if got, _, _ := e.Store.HandBack(key.SessionID); got.Body != "report" {
		t.Fatalf("a refused hand-back replaced the stored one: %+v", got)
	}
}
