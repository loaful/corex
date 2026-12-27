package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// fakeRex writes a rex script that logs each call's argv to calls and
// answers it from replies (a shell case body), "{}" otherwise.
func fakeRex(t *testing.T, replies string) (calls string) {
	t.Helper()
	dir := t.TempDir()
	calls = filepath.Join(dir, "calls")
	script := "#!/bin/sh\necho \"$*\" >>'" + calls + "'\ncase \"$*\" in\n" + replies + "\n*) echo '{}' ;;\nesac\n"
	if err := os.WriteFile(filepath.Join(dir, "rex"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COREX_REX", filepath.Join(dir, "rex"))
	return calls
}

func TestEpicRevivePartialStartThroughTheCLI(t *testing.T) {
	bin := realAmq(t)
	home := isolate(t)
	stubTools(t)
	const server, sess = "unix:///t.sock", "session:01a1eac4-f222-7d79-9291-9a8a86d39ec3"
	hub := filepath.Join(home, "the hub")
	if err := os.MkdirAll(hub, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COREX_AMQ", bin)
	calls := fakeRex(t, `*whoami*) echo '{"instance_id":"t","endpoint":"`+server+`"}' ;;`)
	t.Setenv("REX_SERVER", server)
	s := store.Store{P: store.Paths{Home: filepath.Join(home, "state")}}
	key := core.NewHubKey(server, hub)
	now := time.Now()
	if err := s.PutEpicLifecycle(store.EpicLifecycle{SessionID: sess, Server: server, Hub: key, State: store.EpicOpened, OpenedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutLink(core.Link{Hub: key, Epic: core.SessionKey{Server: server, SessionID: sess}}); err != nil {
		t.Fatal(err)
	}
	long := now.Add(-time.Hour)
	if err := putAgent(s, testAgent{Handle: "pi-01", Kind: core.Pi, Role: "implementer", Server: server, BlockID: "block:gone", SessionID: sess, WindowID: "window:gone", AgentPID: 2147480000, AgentSessionID: "01a1f23a-0000-7000-8000-00000000000a", AdoptedAt: long}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutSessionPolicy(store.SessionPolicy{Kind: store.PolicyEpic, SessionID: sess, Server: server, LeadRole: "implementer", LeadHandle: "pi-01", Delegated: true, CreatedAt: long}); err != nil {
		t.Fatal(err)
	}
	root := s.P.Root()
	if err := amq.EnsureMailbox(shortly(t), bin, root, "pi-01"); err != nil {
		t.Fatal(err)
	}
	retireAtCleanup(t, bin, root, "pi-01")
	code, env := machine(t, "epic", "revive", sess)
	if code != 7 || env.Error == nil || env.Error.Code != "partial_start" || env.Error.NextAction == nil || env.Data == nil {
		b, _ := os.ReadFile(calls)
		t.Fatalf("exit %d: %+v\ncalls:\n%s", code, env.Error, b)
	}
	next := *env.Error.NextAction
	if want := "corex epic show " + sess + " --hub '" + hub + "'"; next != want {
		t.Fatalf("next %q, want %q", next, want)
	}
	// The next action, as a shell reads it, is let in; without --hub the
	// same caller is not.
	args := shellArgs(t, next)
	if args[0] != "corex" {
		t.Fatalf("argv %q", args)
	}
	if code, env := machine(t, args[1:]...); code != 0 {
		t.Fatalf("%q: exit %d %+v", next, code, env.Error)
	}
	if code, _ := machine(t, "epic", "show", sess); code == 0 {
		t.Fatalf("epic show without --hub was let in too; the test proves nothing about --hub")
	}
}

// shellArgs is the argv a POSIX shell makes of line.
func shellArgs(t *testing.T, line string) []string {
	t.Helper()
	out, err := exec.Command("sh", "-c", `printf '%s\000' `+line).Output()
	if err != nil {
		t.Fatalf("%q: %v", line, err)
	}
	return strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
}

// realAmq is the installed amq for a CLI test, skipped without one.
func realAmq(t *testing.T) string {
	t.Helper()
	bin, err := amq.ResolveBin()
	if err != nil {
		if os.Getenv("COREX_REAL") == "1" {
			t.Fatalf("COREX_REAL=1 but %v", err)
		}
		t.Skipf("amq not installed: %v", err)
	}
	return bin
}

// shortly is a deadline for one use of the real amq: amq wake retire can fail
// to return, and would hang the whole suite.
func shortly(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// retireAtCleanup retires the wakers of handles when the test ends.
func retireAtCleanup(t *testing.T, bin, root string, handles ...string) {
	t.Helper()
	t.Cleanup(func() {
		for _, h := range handles {
			_, _ = amq.RetireHandle(shortly(t), bin, root, h)
		}
	})
}

// agent summon through the CLI, with explicit folder trust, on a Rex whose
// new pane runs a harness that never reports in: not_adopted (exit 7), the
// launch in data, a hint for the user, and the wait to resume as its next
// action. The same summon into an untrusted repository launches nothing.
func TestSummonNotAdoptedThroughTheCLI(t *testing.T) {
	bin := realAmq(t)
	home := isolate(t)
	stubTools(t)
	t.Setenv("COREX_AMQ", bin)
	const server = "unix:///t.sock"
	pid := strconv.Itoa(os.Getpid())
	calls := fakeRex(t, `*whoami*) echo '{"instance_id":"t","endpoint":"`+server+`"}' ;;
*"block call -b block:me process"*) echo '{"foreground":{"pid":`+pid+`,"name":"claude"}}' ;;
*"block inspect block:me"*) echo '{"session_id":"session:s","block":{"block_id":"block:me","window_id":"window:me","placement":"placed"}}' ;;
*session.new_window*) echo '{"window_id":"window:new","block_ids":["block:new"]}' ;;
*"block call -b block:new process"*) echo '{"foreground":{"pid":`+pid+`,"name":"claude"}}' ;;`)
	t.Setenv("REX_SERVER", server)
	t.Setenv("REX_BLOCK", "block:me")
	t.Setenv("REX_SESSION", "session:s")
	s := store.Store{P: store.Paths{Home: filepath.Join(home, "state")}}
	if err := putAgent(s, testAgent{Handle: "claude-01", Kind: core.Claude, Role: "implementer", Server: server, BlockID: "block:me", SessionID: "session:s", WindowID: "window:me", AgentPID: os.Getpid(), AdoptedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	root := s.P.Root()
	if err := amq.EnsureMailbox(shortly(t), bin, root, "claude-01"); err != nil {
		t.Fatal(err)
	}
	retireAtCleanup(t, bin, root, "claude-01")
	repo := filepath.Join(home, "repo")
	if out, err := exec.Command("git", "init", "-q", repo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	summon := []string{"agent", "summon", "reviewer", "--harness", "claude", "--cwd", repo, "--subject", "s", "--body", "b", "--asked", "start a reviewer", "--timeout", "1s"}
	if code, env := machine(t, summon...); code == 0 || env.Error == nil || !strings.Contains(env.Error.Message, "untrusted_folder") {
		t.Fatalf("an untrusted repo: exit %d %+v", code, env.Error)
	}
	if b, _ := os.ReadFile(calls); strings.Contains(string(b), "new_window") {
		t.Fatalf("an untrusted repo was launched:\n%s", b)
	}
	// The user grants it, from no agent's pane.
	runInPane(t, s, "")
	if code, env := machine(t, "trust", "grant", repo); code != 0 {
		t.Fatalf("trust grant: %d %+v", code, env.Error)
	}
	runInPane(t, s, "block:me")
	code, env := machine(t, summon...)
	if code != 7 || env.Error == nil || env.Error.Code != "not_adopted" || env.Error.Details["startup"] != "timeout" || env.Error.Hint == "" {
		b, _ := os.ReadFile(calls)
		t.Fatalf("exit %d: %+v\ncalls:\n%s", code, env.Error, b)
	}
	if env.Error.NextAction == nil || *env.Error.NextAction != "corex agent await block:new" {
		t.Fatalf("next %v", env.Error.NextAction)
	}
	var d map[string]any
	if err := json.Unmarshal(env.Data, &d); err != nil || d["block"] != "block:new" || d["startup"] != "timeout" {
		t.Fatalf("data %s (%v)", env.Data, err)
	}
	checkRecovery(t, "summon", env.Error.Hint, *env.Error.NextAction)
}
