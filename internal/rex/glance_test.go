package rex

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// fakeRex is a rex that runs body, a shell script, with its stdin and
// arguments kept in dir.
func fakeRex(t *testing.T, body string) (c Client, dir string) {
	t.Helper()
	dir = t.TempDir()
	bin := filepath.Join(dir, "rex")
	script := "#!/bin/sh\ncat >'" + dir + "/stdin'\nprintf '%s\\n' \"$@\" >'" + dir + "/args'\necho x >>'" + dir + "/runs'\n" + body + "\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return Client{Bin: bin, Server: "unix:///fake.sock"}, dir
}

// What rex 1.0.2 printed for a glance: Lua has no empty list, so records and
// desired arrive as {}, and a null (no owner) is left out.
const (
	screensOutput = `{"blocks":[{"block_id":"block:a","label":"b1","placement":"placed","window_id":"window:1"},{"block_id":"block:d","label":"b2","placement":"detached"}],` +
		`"view":{"active_window_id":"window:1","label":"epic","revision":2,"session_id":"session:s","windows":[{"label":"w1","layers":[],"window_id":"window:1"}]},"panes":[` +
		`{"id":"block:a","reads":{"format":{"v":{"content":"\u001b[1mbold\u001b[0m\r\nlast"}},"program_status":{"v":{"records":{}}},"size":{"v":{"cell_height_px":16,"cell_width_px":8,"columns":80,"desired":{},"rows":24}}}},` +
		`{"id":"block:b","reads":{"format":{"refused":"stream response \"control-11\" failed: control response exceeds 1048576 bytes (status=413 code=too_large)"},"program_status":{"v":{"records":[{"app":"codex","effective_app":"codex","id":"","kind":"","msg":"hi","owner":{"name":"codex","pid":41},"state":"working","updated_at":"2026-12-26T12:35:16.324722Z"}]}},"size":{"v":{"columns":84,"owner":"client:app","rows":3}}}},` +
		`{"id":"block:c","reads":{"format":{"silent":"block.method request timed out after 2s"},"program_status":{"silent":"block.method request timed out after 2s"},"size":{"silent":"block.method request timed out after 2s"}}},` +
		`{"id":"block:d","reads":{"format":{"v":{"content":"x\n"}},"program_status":{"v":{"records":"?"}},"size":{"refused":"stream response \"control-16\" failed: block not found: block:d (status=404 code=not_found)"}}}]}`
	programsOutput = `{"blocks":{},"server":{"instance_id":"i-1","session_count":1},"panes":[` +
		`{"id":"block:a","reads":{"process":{"v":{"foreground":{"cwd":"/w","name":"codex","path":"/bin/codex","pid":41}}},"title":{"v":{"title":"t"}}}},` +
		`{"id":"block:b","reads":{"process":{"v":{"child":{"pid":7}}},"title":{"v":{"title":""}}}}]}`
)

// A glance reads every pane in one rex process, and each pane's outcome is
// its own: what it showed, that it gave no answer, or that the glance cannot
// say, which is never told as a pane that is gone.
func TestGlanceReadsEachPaneOnItsOwn(t *testing.T) {
	c, dir := fakeRex(t, "cat <<'E'\n"+screensOutput+"\nE")
	g, err := c.Glance(context.Background(), "session:s", []string{"block:a", "block:b", "block:c", "block:d"}, GlanceScreens)
	if err != nil {
		t.Fatal(err)
	}
	if runs, _ := os.ReadFile(filepath.Join(dir, "runs")); strings.Count(string(runs), "x") != 1 {
		t.Fatalf("one glance ran rex %d times", strings.Count(string(runs), "x"))
	}
	args, _ := os.ReadFile(filepath.Join(dir, "args"))
	if want := "--autostart=false\n-S\nunix:///fake.sock\n--timeout\n2s\ndo\n-s\nsession:s\n-\n--args\n"; !strings.HasPrefix(string(args), want) ||
		!strings.Contains(string(args), `"blocks":["block:a","block:b","block:c","block:d"]`) || !strings.Contains(string(args), `"reads":["program_status","size","format"]`) {
		t.Fatalf("args:\n%s", args)
	}
	if in, _ := os.ReadFile(filepath.Join(dir, "stdin")); string(in) != glanceScript {
		t.Fatalf("the script did not reach rex's stdin: %q", in)
	}
	if len(g.Blocks) != 2 || g.Blocks[0].WindowID != "window:1" || g.Blocks[0].SessionID != "session:s" || g.Blocks[1].WindowID != "" || g.Blocks[1].Placement != "detached" {
		t.Fatalf("blocks %+v", g.Blocks)
	}
	if s := g.Session; !s.Read || s.Value.ID != "session:s" || s.Value.Label != "epic" || len(s.Value.Windows) != 1 || s.Value.Windows[0] != (Window{ID: "window:1", Label: "w1"}) {
		t.Fatalf("session %+v", s)
	}
	a := g.Panes["block:a"]
	if !a.Status.Read || a.Status.Value != nil || a.Size.Value != (Size{Columns: 80, Rows: 24}) || a.Screen.Value != "\x1b[1mbold\x1b[0m\r\nlast\n" {
		t.Fatalf("block:a %+v", a)
	}
	if a.Foreground.Read || a.Foreground.Err != nil {
		t.Fatalf("a read the glance did not ask for: %+v", a.Foreground)
	}
	b := g.Panes["block:b"]
	if st := b.Status.Value; st == nil || st.State != "working" || st.Owner.PID != 41 || st.UpdatedAt.IsZero() || b.Size.Value.Owner != "client:app" {
		t.Fatalf("block:b %+v", b)
	}
	if b.Screen.Read || b.Screen.Err != nil {
		t.Fatalf("a refused screen is one the glance cannot say: %+v", b.Screen)
	}
	if p := g.Panes["block:c"]; !errors.Is(p.Status.Err, ErrSilent) || !errors.Is(p.Size.Err, ErrSilent) || !errors.Is(p.Screen.Err, ErrSilent) || errors.Is(p.Status.Err, ErrNotFound) {
		t.Fatalf("a silent pane %+v", p)
	}
	if p := g.Panes["block:d"]; p.Status.Read || p.Status.Err != nil || p.Size.Read || p.Size.Err != nil || p.Screen.Value != "x\n" {
		t.Fatalf("an undecodable status and a refused size: %+v", p)
	}

	c, _ = fakeRex(t, "cat <<'E'\n"+programsOutput+"\nE")
	if g, err = c.Glance(context.Background(), "session:s", []string{"block:a", "block:b"}, GlancePrograms); err != nil {
		t.Fatal(err)
	}
	if len(g.Blocks) != 0 || g.Session.Read || g.Instance.Value != "i-1" {
		t.Fatalf("an empty session: %+v", g)
	}
	if p := g.Panes["block:a"]; p.Foreground.Value == nil || *p.Foreground.Value != (Process{PID: 41, Name: "codex", Path: "/bin/codex", Cwd: "/w"}) || p.Title.Value != "t" {
		t.Fatalf("block:a %+v", p)
	}
	if p := g.Panes["block:b"]; !p.Foreground.Read || p.Foreground.Value != nil {
		t.Fatalf("a pane with no foreground: %+v", p.Foreground)
	}
}

// A server that is gone, or goes away while the script runs (which then
// stops with rex's own status for it), fails the glance, as does a session
// that is gone.
func TestGlanceOfAServerThatGoesAway(t *testing.T) {
	c, _ := fakeRex(t, `echo "the server stopped answering: EOF" >&2; exit 4`)
	if _, err := c.Glance(context.Background(), "session:s", []string{"block:a"}, GlanceScreens); !errors.Is(err, ErrUnreachable) || !strings.Contains(err.Error(), "stopped answering") {
		t.Fatalf("want ErrUnreachable with rex's words, got %v", err)
	}
	c, _ = fakeRex(t, `echo 'Error: session target "session:s" not found' >&2; exit 3`)
	if _, err := c.Glance(context.Background(), "session:s", nil, GlancePrograms); !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
	c, _ = fakeRex(t, `echo '{"blocks":'`)
	if _, err := c.Glance(context.Background(), "session:s", nil, GlancePrograms); err == nil {
		t.Fatal("a cut-off answer was read")
	}
}

// A glance ends with its context, and so does its process: none outlives
// the look that started it.
func TestGlanceProcessEndsWithItsLook(t *testing.T) {
	c, dir := fakeRex(t, `echo $$ >"$(dirname "$0")/pid"; exec sleep 60`)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := c.Glance(ctx, "session:s", []string{"block:a"}, GlanceScreens)
		done <- err
	}()
	pid := 0
	for end := time.Now().Add(10 * time.Second); pid == 0; time.Sleep(5 * time.Millisecond) {
		b, _ := os.ReadFile(filepath.Join(dir, "pid"))
		pid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		if time.Now().After(end) {
			t.Fatal("setup: rex did not start")
		}
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("a cancelled glance: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the glance outlived its context")
	}
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("rex (pid %d) outlived its look: %v", pid, err)
	}
}
