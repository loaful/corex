package amq

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestLifecycleAgainstRealAmq exercises the amq contract the adapter relies
// on: mailbox registration appends handles in order, Unread sees a sent message, the
// waker amq starts calls the injector with exactly the target's argv, Ensure
// keeps a matching live waker, and RetireHandle stops the handle's waker.
func TestLifecycleAgainstRealAmq(t *testing.T) {
	amqBin := realAmq(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	dir := t.TempDir()
	root := filepath.Join(dir, "root")
	logs := filepath.Join(dir, "logs")

	for _, h := range []string{"bob", "alice"} {
		if err := EnsureMailbox(ctx, amqBin, root, h); err != nil {
			t.Fatalf("mailbox %s: %v", h, err)
		}
	}
	var cfg struct{ Agents []string }
	b, _ := os.ReadFile(filepath.Join(root, "meta", "config.json"))
	if err := json.Unmarshal(b, &cfg); err != nil || strings.Join(cfg.Agents, ",") != "bob,alice" {
		t.Fatalf("agent list in the order registered: %v %v", cfg.Agents, err)
	}

	send := exec.CommandContext(ctx, amqBin, "--no-update-check", "send", "--root", root, "--me", "alice", "--to", "bob", "--subject", "s", "--body", "hello")
	if out, err := send.CombinedOutput(); err != nil {
		t.Fatalf("amq send: %v: %s", err, out)
	}
	ids, err := Unread(root, "bob")
	if err != nil || len(ids) != 1 {
		t.Fatalf("unread: %v %v", ids, err)
	}

	argvFile := filepath.Join(dir, "argv")
	injector := filepath.Join(dir, "inject.sh")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > '" + argvFile + "'\necho AMQ_INJECT_PROGRESS=accepted >&2\nexit 0\n"
	if err := os.WriteFile(injector, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	w := Waker{InjectVia: injector, Handle: "bob", Root: root}

	st, decision, err := Ensure(ctx, amqBin, w, logs)
	if err != nil || decision != DecisionStart || !st.Live || st.Generation == "" {
		t.Fatalf("first ensure: %+v %s %v", st, decision, err)
	}
	t.Cleanup(func() { _, _ = RetireHandle(context.Background(), amqBin, root, "bob") })
	again, decision, err := Ensure(ctx, amqBin, w, logs)
	if err != nil || decision != DecisionKeep || again.Generation != st.Generation || again.PID != st.PID {
		t.Fatalf("second ensure must keep the same waker: %+v %s %v", again, decision, err)
	}

	var argv []string
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		if b, err := os.ReadFile(argvFile); err == nil {
			argv = strings.Split(strings.TrimRight(string(b), "\n"), "\n")
			break
		}
	}
	want := w.Target().InjectArgs
	if len(argv) != len(want)+1 {
		t.Fatalf("injector argv %q, want %q plus the payload", argv, want)
	}
	for i := range want {
		if argv[i] != want[i] {
			t.Fatalf("injector arg %d: got %q want %q", i, argv[i], want[i])
		}
	}
	if argv[len(argv)-1] == "" {
		t.Fatal("amq passed an empty payload")
	}

	if retired, err := RetireHandle(ctx, amqBin, root, "alice"); err != nil || retired {
		t.Fatalf("another handle's (missing) waker: %v %v", retired, err)
	}
	if retired, err := RetireHandle(ctx, amqBin, root, "bob"); err != nil || !retired {
		t.Fatalf("the handle's own waker must retire: %v %v", retired, err)
	}
	after, err := WakeCheck(ctx, amqBin, root, "bob")
	if err != nil || after.Live {
		t.Fatalf("waker still live after retire: %+v %v", after, err)
	}
}

// An agent that loaded its identity (AM_ROOT names its own tree) and then
// runs the adapter against another root, as `go test` does, must not have
// amq refuse the send: every call names its root.
func TestSendIgnoresAnInheritedRoot(t *testing.T) {
	bin, err := ResolveBin()
	if err != nil {
		t.Skip("amq is not installed")
	}
	ctx := context.Background()
	dir := t.TempDir()
	own, other := filepath.Join(dir, "root"), filepath.Join(dir, "other")
	for _, r := range []string{own, other} {
		if err := EnsureMailbox(ctx, bin, r, "a"); err != nil {
			t.Fatal(err)
		}
		if err := EnsureMailbox(ctx, bin, r, "b"); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("AM_ROOT", other)
	t.Setenv("AM_ME", "a")
	if _, _, err := (CLI{Bin: bin}).Post(ctx, own, "send", "--me", "a", "--to", "b", "--kind", "status", "--priority", "normal", "--subject", "s", "--body", "x"); err != nil {
		t.Fatalf("send with an inherited AM_ROOT: %v", err)
	}
	if ids, err := Unread(own, "b"); err != nil || len(ids) != 1 {
		t.Fatalf("delivered to %v (%v), want one message in the named root", ids, err)
	}
}

// amqAgents lists the handles registered in root; an uninitialised root has none.
func amqAgents(root string) ([]string, error) {
	b, err := os.ReadFile(configPath(root))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var cfg struct {
		Agents []string `json:"agents"`
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		return nil, fmt.Errorf("decode amq config: %w", err)
	}
	return cfg.Agents, nil
}
