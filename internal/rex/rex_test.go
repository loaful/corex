package rex

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestVersionOfPicksTheNumericDirectory(t *testing.T) {
	newer := "/h/Library/Application Support/com.superlogical.rex/RexServer/Versions/1210/Rex Server.app/Contents/MacOS/rex"
	older := "/h/Library/Application Support/com.superlogical.rex/RexServer/Versions/987/Rex Server.app/Contents/MacOS/rex"
	if versionOf(newer) != 1210 || versionOf(older) != 987 {
		t.Fatalf("got %d, %d", versionOf(newer), versionOf(older))
	}
	if versionOf("/usr/bin/rex") != -1 {
		t.Fatal("unversioned path must sort last")
	}
}

// TestLiveClient runs against the Rex server of the terminal running the
// tests. Set COREX_LIVE=1 inside a Rex terminal.
func TestLiveClient(t *testing.T) {
	block := os.Getenv("REX_BLOCK")
	if os.Getenv("COREX_LIVE") != "1" || block == "" {
		t.Skip("set COREX_LIVE=1 inside a Rex terminal")
	}
	bin, err := ResolveBin()
	if err != nil {
		t.Fatal(err)
	}
	c := Client{Bin: bin, Server: os.Getenv("REX_SERVER")}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	srv, err := c.Whoami(ctx)
	if err != nil || srv.InstanceID == "" {
		t.Fatalf("whoami: %+v %v", srv, err)
	}
	b, err := c.InspectBlock(ctx, block)
	if err != nil || b.ID != block || b.SessionID == "" || b.WindowID == "" {
		t.Fatalf("inspect: %+v %v", b, err)
	}
	s, err := c.InspectSession(ctx, b.SessionID)
	if err != nil || s.ID != b.SessionID || s.Label == "" {
		t.Fatalf("inspect session: %+v %v", s, err)
	}
	inSession := false
	for _, w := range s.Windows {
		inSession = inSession || w.ID == b.WindowID
	}
	if !inSession {
		t.Fatalf("block's window %s not among the session's windows %+v", b.WindowID, s.Windows)
	}
	blocks, err := c.ListBlocks(ctx, b.SessionID)
	listed := false
	for _, x := range blocks {
		listed = listed || (x.ID == block && x.WindowID == b.WindowID)
	}
	if err != nil || !listed {
		t.Fatalf("list blocks: %s in %s not among %+v (%v)", block, b.WindowID, blocks, err)
	}
	w, nb, err := c.NewWindow(ctx, b.SessionID, "corex-live-test", "probe", os.TempDir(), []string{"sleep", "20"})
	if err != nil {
		t.Fatalf("new window: %v", err)
	}
	defer func() { _, _ = c.run(context.Background(), nil, "window", "close", "-s", b.SessionID, w) }()
	nbl, err := c.InspectBlock(ctx, nb)
	tabs, _ := c.InspectSession(ctx, b.SessionID)
	tab := ""
	for _, x := range tabs.Windows {
		if x.ID == w {
			tab = x.Label
		}
	}
	if err != nil || nbl.Label != "probe" || nbl.WindowID != w || tab != "corex-live-test" {
		t.Fatalf("new window: block %+v (%v), tab %q", nbl, err, tab)
	}
	p, ok, err := c.Foreground(ctx, block)
	if err != nil || !ok || p.PID == 0 {
		t.Fatalf("foreground: %+v %v %v", p, ok, err)
	}
	if _, _, err := c.ProgramStatus(ctx, block); err != nil {
		t.Fatalf("program status: %v", err)
	}
	_, _, err = c.Foreground(ctx, "block:01a15999-0000-7000-8000-000000000000")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing block: want ErrNotFound, got %v", err)
	}
	// What Notify asks before it writes; it shows nothing.
	np, _, err := c.Foreground(ctx, nb)
	if pid, nerr := c.noticePane(ctx, nb); err != nil || nerr != nil || pid != np.PID {
		t.Fatalf("the pane of a notice: %d %v, want %d (%v)", pid, nerr, np.PID, err)
	}
	if _, err := c.noticePane(ctx, "block:01a15999-0000-7000-8000-000000000000"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a notice of a missing block: want ErrNotFound, got %v", err)
	}
	unreachable := Client{Bin: bin, Server: "unix:///nonexistent-corex.sock"}
	if _, err := unreachable.Whoami(ctx); !errors.Is(err, ErrUnreachable) {
		t.Fatalf("unreachable server: want ErrUnreachable, got %v", err)
	}
}

// TestBlockOutsideCallersSessionIsFound guards against the caller's own
// REX_SESSION scoping lookups. rex resolves -b within $REX_SESSION when it is
// set, so a hook running in one session saw every agent in another session as
// gone (exit 3), and collection parked live agents and retired their wakers.
// The fake rex answers like a real one asked from a different session.
func TestBlockOutsideCallersSessionIsFound(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "rex")
	script := `#!/bin/sh
if [ -n "$REX_SESSION" ]; then echo "block target not found" >&2; exit 3; fi
echo '{"foreground":{"pid":4242,"name":"claude"}}'
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REX_SESSION", "session:caller")

	p, ok, err := Client{Bin: bin}.Foreground(context.Background(), "block:elsewhere")
	if err != nil || !ok || p.PID != 4242 {
		t.Fatalf("foreground of a block in another session: %+v %v %v", p, ok, err)
	}
}

func TestWithoutEnv(t *testing.T) {
	in := []string{
		"PATH=/usr/bin",
		"REX_SESSION=session:caller",
		"REX_WINDOW=window:caller",
		"REX_BLOCK=block:caller",
		"REX_BLOCK=",
		"REX_CLIENT=client:caller",
		"REX_BLOCK_EXTRA=keep-prefix-neighbor",
		"REX_SERVER=unix:///rex.sock",
		"REX_CONFIG=/tmp/init.lua",
		"REX_HOME=/tmp/rex-home",
		"REX_RUNTIME_DIR=/tmp/rex-run",
	}
	orig := append([]string(nil), in...)

	got := withoutEnv(in, "REX_SESSION", "REX_WINDOW", "REX_BLOCK", "REX_CLIENT")
	want := []string{
		"PATH=/usr/bin",
		"REX_BLOCK_EXTRA=keep-prefix-neighbor",
		"REX_SERVER=unix:///rex.sock",
		"REX_CONFIG=/tmp/init.lua",
		"REX_HOME=/tmp/rex-home",
		"REX_RUNTIME_DIR=/tmp/rex-run",
	}
	if len(got) != len(want) {
		t.Fatalf("withoutEnv = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("withoutEnv[%d] = %q, want %q (all=%v)", i, got[i], want[i], got)
		}
	}
	for i := range orig {
		if in[i] != orig[i] {
			t.Fatalf("withoutEnv mutated input slice at %d: got %q want %q", i, in[i], orig[i])
		}
	}
}

// TestRunStripsScopedRexEnv verifies that Client.run strips all caller-scoped
// Rex targeting variables (REX_SESSION, REX_WINDOW, REX_BLOCK, REX_CLIENT) so
// cross-session block/window lookups are not narrowed to the caller's pane,
// while preserving server/runtime/config environment variables.
func TestRunStripsScopedRexEnv(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "rex")
	script := `#!/bin/sh
for v in REX_SESSION REX_WINDOW REX_BLOCK REX_CLIENT; do
  eval "state=\${$v+set}"
  if [ "$state" = "set" ]; then
    echo "leaked scoped env $v" >&2
    exit 3
  fi
done
for v in REX_SERVER REX_CONFIG REX_HOME REX_RUNTIME_DIR; do
  eval "val=\${$v}"
  if [ -z "$val" ]; then
    echo "missing preserved env $v" >&2
    exit 1
  fi
done
case "$*" in
  *"block inspect"*)
    echo '{"session_id":"session:other","block":{"block_id":"block:elsewhere","label":"peer","window_id":"window:other","placement":"placed"}}'
    ;;
  *"window rename"*)
    ;;
  *)
    echo '{"foreground":{"pid":5150,"name":"codex"}}'
    ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REX_SESSION", "session:caller")
	t.Setenv("REX_WINDOW", "window:caller")
	t.Setenv("REX_BLOCK", "block:caller")
	t.Setenv("REX_CLIENT", "client:caller")
	t.Setenv("REX_SERVER", "unix:///rex.sock")
	t.Setenv("REX_CONFIG", "/tmp/init.lua")
	t.Setenv("REX_HOME", "/tmp/rex-home")
	t.Setenv("REX_RUNTIME_DIR", "/tmp/rex-run")

	c := Client{Bin: bin}
	b, err := c.InspectBlock(context.Background(), "block:elsewhere")
	if err != nil || b.ID != "block:elsewhere" || b.SessionID != "session:other" || b.WindowID != "window:other" {
		t.Fatalf("InspectBlock cross-session: %+v %v", b, err)
	}
	p, ok, err := c.Foreground(context.Background(), "block:elsewhere")
	if err != nil || !ok || p.PID != 5150 {
		t.Fatalf("Foreground cross-session: %+v %v %v", p, ok, err)
	}
	if err := c.RenameWindow(context.Background(), "window:other", "renamed"); err != nil {
		t.Fatalf("RenameWindow cross-session: %v", err)
	}
}
