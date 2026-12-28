package app

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
)

// notifier puts a notify-send on PATH that records its arguments, or fails
// with fail as its output, and has notifyDesktop show on Linux.
func notifier(t *testing.T, fail string) (args string) {
	t.Helper()
	dir := t.TempDir()
	args = filepath.Join(dir, "args")
	script := "#!/bin/sh\nfor a in \"$@\"; do printf '%s\\n' \"$a\"; done >'" + args + "'\n"
	if fail != "" {
		script += "echo '" + fail + "' >&2\nexit 1\n"
	}
	if err := os.WriteFile(filepath.Join(dir, "notify-send"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("COREX_NO_DESKTOP", "")
	was := desktopOS
	desktopOS = "linux"
	t.Cleanup(func() { desktopOS = was })
	return args
}

// On Linux the desktop hears through notify-send, the title and text as
// arguments after "--", never as options.
func TestLinuxDesktopNoticesGoThroughNotifySend(t *testing.T) {
	args := notifier(t, "")
	if err := notifyDesktop(context.Background(), "corex: codex-01", "--urgency=critical turn_error"); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(args)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(b), "--app-name=corex\n--\ncorex: codex-01\n--urgency=critical turn_error\n"; got != want {
		t.Fatalf("notify-send got\n%s\nwant\n%s", got, want)
	}
}

// A notice that cannot be shown is an error the caller logs, saying why;
// COREX_NO_DESKTOP runs nothing, says so to a caller that owes the notice, and
// is not logged.
func TestADesktopNoticeNotShownIsLogged(t *testing.T) {
	args := notifier(t, "cannot open display")
	err := notifyDesktop(context.Background(), "corex", "stalled")
	if err == nil || !strings.Contains(err.Error(), "cannot open display") {
		t.Fatalf("a failing notify-send: %v", err)
	}
	var diag bytes.Buffer
	was := Diagnostics
	Diagnostics = &diag
	t.Cleanup(func() { Diagnostics = was })
	Env{}.desktop(context.Background(), Location{}, "corex: lead stalled", "stalled")
	if !strings.Contains(diag.String(), `desktop notice "corex: lead stalled" not shown`) || !strings.Contains(diag.String(), "cannot open display") {
		t.Fatalf("the failure was not logged: %q", diag.String())
	}

	t.Setenv("COREX_NO_DESKTOP", "1")
	_ = os.Remove(args)
	if err := notifyDesktop(context.Background(), "corex", "stalled"); !errors.Is(err, errDesktopOff) {
		t.Fatalf("COREX_NO_DESKTOP: %v, want errDesktopOff", err)
	}
	diag.Reset()
	Env{}.desktop(context.Background(), Location{}, "corex", "stalled")
	if diag.Len() != 0 {
		t.Fatalf("COREX_NO_DESKTOP is logged: %q", diag.String())
	}
	if _, err := os.Stat(args); !os.IsNotExist(err) {
		t.Fatal("COREX_NO_DESKTOP ran the notifier")
	}

	t.Setenv("COREX_NO_DESKTOP", "")
	desktopOS = "plan9"
	if err := notifyDesktop(context.Background(), "corex", "stalled"); err == nil {
		t.Fatal("a platform with no notifier said it showed the notice")
	}
}

// On macOS the words reach AppleScript as arguments, whatever they hold: a
// full-width space or a joined emoji, quoted into the script as Go does, is a
// syntax error, and the notice would never be shown.
func TestADesktopNoticeOnMacOSPassesItsWordsAsArguments(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "args")
	if err := os.WriteFile(filepath.Join(dir, "osascript"), []byte("#!/bin/sh\nfor a; do printf '%s\\0' \"$a\"; done >'"+out+"'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("COREX_NO_DESKTOP", "")
	was := desktopOS
	desktopOS = "darwin"
	t.Cleanup(func() { desktopOS = was })
	title, text := "-corex: 修　复", "\"quoted\" \\n\nline two 👩\u200d💻"
	if err := notifyDesktop(context.Background(), title, text); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Split(strings.TrimSuffix(string(b), "\x00"), "\x00")
	if n := len(args); n < 3 || !slices.Equal(args[n-3:], []string{"--", title, text}) {
		t.Fatalf("osascript got %q", args)
	}
	if script := strings.Join(args[:len(args)-3], "\n"); strings.Contains(script, "quoted") || strings.Contains(script, "修") {
		t.Fatalf("the words are in the script: %q", script)
	}
}

// A notifier that does not answer is given up at the caller's deadline,
// a Stop hook's budget, even when its child holds its output open.
func TestADesktopNotifierThatHangsIsGivenUpAtTheCallersDeadline(t *testing.T) {
	dir := t.TempDir()
	script := "#!/bin/sh\n/bin/sleep 5 &\nwait\n"
	if err := os.WriteFile(filepath.Join(dir, "notify-send"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("COREX_NO_DESKTOP", "")
	was := desktopOS
	desktopOS = "linux"
	t.Cleanup(func() { desktopOS = was })
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := notifyDesktop(ctx, "corex", "turn_error")
	if took := time.Since(start); took > 1500*time.Millisecond || err == nil {
		t.Fatalf("notifyDesktop took %s (%v) past a 300 ms budget", took, err)
	}
}

// stallSystemMail is a Queue whose system mail waits for its context, as a
// stalled amq send does.
type stallSystemMail struct{ Queue }

func (q stallSystemMail) Post(ctx context.Context, root, verb string, args ...string) (amq.Sent, []byte, error) {
	if slices.Contains(args, amq.SystemLabel) {
		<-ctx.Done()
		return amq.Sent{}, nil, ctx.Err()
	}
	return q.Queue.Post(ctx, root, verb, args...)
}

// When the turn_error mail takes the hook's whole budget, the desktop still
// hears within it: the send leaves it the end of the budget.
func TestATurnErrorWhoseMailStallsStillReachesTheDesktop(t *testing.T) {
	e, _, _, _, _, _ := healthWorld(t)
	e.Notify = nil
	dir := t.TempDir()
	args := filepath.Join(dir, "args")
	if err := os.WriteFile(filepath.Join(dir, "notify-send"), []byte("#!/bin/sh\necho \"$@\" >'"+args+"'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("COREX_NO_DESKTOP", "")
	// A new script's first exec is slow on macOS (its first check); run it
	// once so the hook's budget, not that, is what is measured.
	if err := exec.Command(filepath.Join(dir, "notify-send"), "warm").Run(); err != nil {
		t.Fatal(err)
	}
	must(t, os.Remove(args))
	was := desktopOS
	desktopOS = "linux"
	t.Cleanup(func() { desktopOS = was })
	e.AMQ = stallSystemMail{e.AMQ}
	writeClaude(t, e.TranscriptHome, claudeOK)
	rollout := writeRollout(t, e.TranscriptHome, codexCall, codexOut,
		`{"timestamp":"2026-11-10T01:59:59.000Z","ordinal":7,"type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-bad","error":{"message":"stream disconnected"}}}`)
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	_, _ = e.Hook(ctx, EventStop, core.Codex, Location{Server: "unix:///fake.sock", Block: block}, HookInput{
		SessionID: "thread-1", TurnID: "turn-bad", TranscriptPath: []byte(`"` + rollout + `"`),
	})
	b, err := os.ReadFile(args)
	if err != nil || !strings.Contains(string(b), "codex: turn_error") {
		t.Fatalf("the desktop heard %q (%v), want the turn_error", b, err)
	}
}
