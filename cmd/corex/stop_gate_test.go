package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/app"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/out"
	"github.com/loaful/corex/internal/store"
)

// End-to-end CLI hook test: `corex hook stop --agent claude` prints exact
// {"continue":false,"stopReason":"corex: ..."} on a forced re-stop after the
// lead recorded a head hand-back in the same prompt generation.
func TestCLIStopHookRendersContinueFalseForClaudeLead(t *testing.T) {
	dir := t.TempDir()
	clearHarnessSessions(t)
	hub := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(hub); err == nil {
		hub = resolved
	}
	rexBin := filepath.Join(dir, "rex")
	// Minimal fake rex returning the pane's foreground process (our own pid)
	// and window/session info so hook adopt/recordFit/supervise work offline.
	rexScript := `#!/bin/sh
exit 0
`
	if err := os.WriteFile(rexBin, []byte(rexScript), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COREX_REX", rexBin)
	t.Setenv("COREX_AMQ", "/usr/bin/false")
	t.Setenv("COREX_HOME", dir)
	t.Setenv("REX_SERVER", "unix:///test.sock")
	t.Setenv("REX_SESSION", "session:e")
	t.Setenv("REX_BLOCK", "block:lead")
	t.Setenv("CLAUDE_PID", "")
	t.Cleanup(func() { app.Diagnostics = os.Stderr })

	paths := store.Paths{Home: dir}
	s := store.Store{P: paths}
	now := time.Now().UTC()
	const server = "unix:///test.sock"
	hubKey := core.NewHubKey(server, hub)

	// Plant Claude lead claude-01 whose PID is our own process (passed via agent_pid).
	lead := testAgent{
		Handle: "claude-01", Kind: core.Claude, Role: "implementer",
		Server: server, BlockID: "block:lead", SessionID: "session:e", WindowID: "window:1",
		AgentPID: os.Getpid(), AgentSessionID: "claude-s1", AdoptedAt: now, FirstAdoptedAt: now,
	}
	if err := putAgent(s, lead); err != nil {
		t.Fatal(err)
	}
	if err := s.PutSessionPolicy(store.SessionPolicy{
		Kind: store.PolicyEpic, SessionID: "session:e", Server: server,
		LeadRole: "implementer", LeadHandle: "claude-01", CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutLink(core.Link{
		Hub: hubKey, Epic: core.SessionKey{Server: server, SessionID: "session:e"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutEpicLifecycle(store.EpicLifecycle{
		SessionID: "session:e", Server: server, Hub: hubKey, State: store.EpicOpened, OpenedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PutGrant(store.Grant{
		Asked: "ship it", RelayedBy: "claude-09", RelayedRole: core.GrantRolePersonal,
		RelayedAt: now, SessionID: "session:e",
	}); err != nil {
		t.Fatal(err)
	}
	// Ensure empty mailbox directory for claude-01.
	if err := os.MkdirAll(filepath.Join(paths.Root(), "agents", "claude-01", "inbox", "new"), 0o700); err != nil {
		t.Fatal(err)
	}

	callHook := func(event string, payload map[string]any) string {
		t.Helper()
		payload["session_id"] = "claude-s1"
		payload["agent_pid"] = os.Getpid()
		b, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		var stdout, stderr bytes.Buffer
		code := runHook([]string{event, "--agent", "claude"}, out.Streams{Stdout: &stdout, Stderr: &stderr}, os.Getenv, bytes.NewReader(b))
		if code != 0 {
			log, _ := os.ReadFile(filepath.Join(dir, "logs", "hooks.log"))
			t.Fatalf("runHook(%s) exited %d: stderr=%q log=%s", event, code, stderr.String(), log)
		}
		return stdout.String()
	}

	callHook("user-prompt-submit", map[string]any{"prompt_id": "p-cli-1"})

	env := app.Env{Paths: paths, Store: s, Now: func() time.Time { return now }}
	if _, _, err := env.RecordHandBackWith(context.Background(), app.Location{Server: server, Block: "block:lead"}, app.HandBackRequest{
		Body: "Blocked on me: awaiting sign-off",
	}); err != nil {
		t.Fatalf("RecordHandBackWith: %v", err)
	}

	callHook("post-tool-use", map[string]any{"prompt_id": "p-cli-1"})
	if out1 := callHook("stop", map[string]any{"prompt_id": "p-cli-1", "stop_hook_active": false}); out1 != "" {
		t.Fatalf("first Stop stdout = %q, want empty", out1)
	}
	out2 := callHook("stop", map[string]any{"prompt_id": "p-cli-1", "stop_hook_active": true})
	want := `{"continue":false,"stopReason":"corex: hand-back 1 recorded at grant r1; the run waits on the Hub"}` + "\n"
	if out2 != want {
		t.Fatalf("forced Stop stdout = %q, want %q", out2, want)
	}
	if !strings.HasPrefix(out2, `{"continue":false,"stopReason":"corex: `) {
		t.Fatalf("unexpected format: %q", out2)
	}
}
