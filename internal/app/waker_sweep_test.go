package app

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// install setup's sweep brings every waker under the root to its lease: a
// live agent's waker that an earlier install started with another injector
// is replaced, a current one kept, and one no live lease owns retired; a
// mailbox with neither is left alone, and the mail in the inbox stays byte
// for byte (OWL-30, C-31).
func TestSweepWakersFollowsEachLease(t *testing.T) {
	e := realAmqEnv(t, &fakeTerm{state: "idle"})
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if _, err := e.Adopt(ctx, Location{Block: block}, core.Codex, HookInput{SessionID: "s1"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = e.AMQ.RetireHandle(context.Background(), e.Paths.Root(), "codex-01") })
	unread := filepath.Join(e.Paths.Root(), "agents", "codex-01", "inbox", "new", "2026-12-18T00-00-00.000Z_pid1_aaaaaaaa.md")
	body := []byte("---json\n{\"schema\":1,\"id\":\"a\"}\n---\nunread\n")
	if err := os.MkdirAll(filepath.Dir(unread), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unread, body, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(e.Paths.Root(), "agents", "claude-09", "inbox", "new"), 0o700); err != nil {
		t.Fatal(err)
	}
	sweep := func(kept, replaced, retired []core.Handle) {
		t.Helper()
		sw, err := e.SweepWakers(ctx)
		if err != nil || len(sw.Failed) != 0 {
			t.Fatalf("sweep: %+v %v", sw, err)
		}
		if !slices.Equal(sw.Kept, kept) || !slices.Equal(sw.Replaced, replaced) || !slices.Equal(sw.Retired, retired) {
			t.Fatalf("sweep: %+v, want kept %v replaced %v retired %v", sw, kept, replaced, retired)
		}
		if b, err := os.ReadFile(unread); err != nil || string(b) != string(body) {
			t.Fatalf("the unread message after the sweep: %q %v", b, err)
		}
	}
	rec, _, _ := e.agentOf("codex-01")
	want := e.waker(rec).Target()

	// An earlier install's waker: another injector.
	old := filepath.Join(t.TempDir(), "inject-old.sh")
	if err := os.WriteFile(old, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	w := e.waker(rec)
	w.InjectVia = old
	if _, _, err := e.AMQ.Ensure(ctx, w, e.Paths.Logs()); err != nil {
		t.Fatal(err)
	}
	if st := wakeState(t, e, "codex-01"); st.Target.Equal(want) {
		t.Fatalf("setup: the waker already runs the current injector: %+v", st)
	}
	sweep(nil, []core.Handle{"codex-01"}, nil)
	if st := wakeState(t, e, "codex-01"); !st.Live || !st.Target.Equal(want) {
		t.Fatalf("the replaced waker: %+v", st)
	}
	sweep([]core.Handle{"codex-01"}, nil, nil)

	// The agent leaves and its waker is left running.
	if _, err := e.Store.ReleaseLease(rec.Handle, rec.lease.Epoch, store.Departure{Reason: store.DepartSessionEnd, At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if !wakerLive(t, e, "codex-01") {
		t.Fatal("setup: releasing the lease stopped the waker")
	}
	sweep(nil, nil, []core.Handle{"codex-01"})
	if wakerLive(t, e, "codex-01") {
		t.Fatal("a waker no live lease owns survived the sweep")
	}
	sweep(nil, nil, nil)
}
