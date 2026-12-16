package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/loaful/corex/internal/out"
)

// A SessionStart whose amq is missing tells the agent so in its reply and
// exits 0, so the harness reads the reply, and still logs the failure; any
// other hook keeps the log-only failure with an empty reply.
func TestSessionStartPrerequisiteFailureIsANotice(t *testing.T) {
	home := isolate(t)
	stubTools(t)
	t.Setenv("COREX_AMQ", filepath.Join(home, "no-amq"))
	t.Setenv("REX_BLOCK", "block:x")
	hookAs := func(event, kind, payload string) (int, string) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		code := runHook([]string{event, "--agent", kind}, out.Streams{Stdout: &stdout, Stderr: &stderr}, os.Getenv, strings.NewReader(payload))
		return code, stdout.String()
	}
	hook := func(event string) (int, string) { return hookAs(event, "claude", `{"session_id":"s1"}`) }
	// A Codex internal worker (no transcript) is never seated, so it is told
	// nothing either (review S1-6).
	if code, reply := hookAs("session-start", "codex", `{"session_id":"w1","transcript_path":null}`); code != 0 || strings.Contains(reply, "did not adopt") {
		t.Fatalf("a Codex worker's session-start exited %d with reply %q", code, reply)
	}
	code, reply := hook("session-start")
	if code != 0 || !strings.Contains(reply, "did not adopt") || !strings.Contains(reply, "COREX_AMQ") {
		t.Fatalf("session-start exited %d with reply %q", code, reply)
	}
	log, _ := os.ReadFile(filepath.Join(home, "state", "logs", "hooks.log"))
	if !strings.Contains(string(log), "amq not found") {
		t.Fatalf("hooks.log lacks the failure:\n%s", log)
	}
	code, reply = hook("user-prompt-submit")
	if code != 1 || strings.Contains(reply, "did not adopt") {
		t.Fatalf("user-prompt-submit exited %d with reply %q, want the log-only failure", code, reply)
	}
}
