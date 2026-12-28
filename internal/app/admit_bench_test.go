package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// unreadWorld is two agents of one Epic, codex-01 and claude-02, with n
// messages codex-01 sent claude-02 through the adapter (committed
// provenance) left unread; it returns claude-02.
func unreadWorld(tb testing.TB, n int) (Env, agent) {
	tb.Helper()
	paths := store.Paths{Home: tb.TempDir()}
	term := &fakeTerm{fgPID: os.Getpid()}
	e := Env{
		Paths: paths, Store: store.Store{P: paths},
		Rex: term, RexOn: func(string) Terminal { return term },
		AMQ: &amq.Fake{}, SelfBin: "/x/corex", Now: time.Now,
		ConfigDir:      filepath.Join(tb.TempDir(), "config"),
		FenceDir:       filepath.Join(tb.TempDir(), "fence"),
		AgentFenceDir:  filepath.Join(tb.TempDir(), "agents"),
		HubRegistryDir: filepath.Join(tb.TempDir(), "hubs"),
	}
	ctx := context.Background()
	for _, h := range []string{"codex-01", "claude-02"} {
		if err := putSeed(e.Store, seed{Handle: core.Handle(h), Server: fakeServer, BlockID: "block:" + h, SessionID: "session:a"}); err != nil {
			tb.Fatal(err)
		}
		if err := e.AMQ.EnsureMailbox(ctx, paths.Root(), h); err != nil {
			tb.Fatal(err)
		}
	}
	for i := 0; i < n; i++ {
		if err := e.mailAs(ctx, "codex-01", "claude-02", "todo", fmt.Sprint("task ", i), "a body of an ordinary length, a line or two of work to do", 0); err != nil {
			tb.Fatal(err)
		}
	}
	recs, err := e.agents()
	if err != nil {
		tb.Fatal(err)
	}
	for _, r := range recs {
		if r.Handle == "claude-02" {
			return e, r
		}
	}
	tb.Fatal("no claude-02")
	return Env{}, agent{}
}

// BenchmarkAdmitMail is the arrival gate a PostToolUse hook runs, over a
// hundred unread messages it has already judged.
func BenchmarkAdmitMail(b *testing.B) {
	e, rec := unreadWorld(b, 100)
	ctx := context.Background()
	if kept, err := e.admitMail(ctx, rec); err != nil || len(kept) != 100 {
		b.Fatalf("kept %d, %v", len(kept), err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if kept, err := e.admitMail(ctx, rec); err != nil || len(kept) != 100 {
			b.Fatalf("kept %d, %v", len(kept), err)
		}
	}
}
