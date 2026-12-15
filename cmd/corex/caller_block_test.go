package main

import (
	"os"
	"os/exec"
	"testing"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// A command no harness session names is located by REX_BLOCK only when its
// process tree backs that block (OWL-18, PR #3): under an Epic's worker with
// its session variable unset, naming a live personal agent's pane is refused
// (permission_denied, agent_mismatch) before Rex or amq is asked anything, so
// the worker never acts as the personal agent; naming the personal agent's
// pane from outside every agent is refused too.
func TestRexBlockFallbackRefusesAnotherAgentsPane(t *testing.T) {
	isolate(t)
	stubTools(t)
	sleeper := exec.Command("sleep", "60")
	if err := sleeper.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sleeper.Process.Kill(); _ = sleeper.Wait() })
	const srv = "unix:///t.sock"
	s := store.Store{P: store.Paths{Home: os.Getenv("COREX_HOME")}}
	for _, a := range []testAgent{
		{Handle: "claude-09", Kind: core.Claude, Role: core.PersonalRole, Server: srv, BlockID: "block:personal", SessionID: "session:hub", WindowID: "window:1", AgentPID: sleeper.Process.Pid, AgentSessionID: "personal-1"},
		{Handle: "codex-02", Kind: core.Codex, Role: "implementer", Server: srv, BlockID: "block:worker", SessionID: "session:epic", WindowID: "window:2", AgentPID: os.Getppid(), AgentSessionID: "worker-1"},
	} {
		if err := putAgent(s, a); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("REX_SERVER", srv)
	t.Setenv("REX_BLOCK", "block:personal")
	for _, args := range [][]string{{"agent", "env"}, {"mail", "send", "--to", "codex-02", "--subject", "s", "--body", "b"}} {
		code, env := machine(t, args...)
		var reason any
		if env.Error != nil {
			reason = env.Error.Details["reason"]
		}
		if code != fault.ExitCode(fault.PermissionDenied) || env.code() != "permission_denied" || reason != "agent_mismatch" {
			t.Errorf("%v under the worker: exit %d %q reason=%v, want permission_denied agent_mismatch", args, code, env.code(), reason)
		}
	}

	// Outside every agent, the personal agent's pane is still not this
	// command's: its live process is no ancestor.
	l, ok, err := s.LeaseOf("codex-02")
	if err != nil || !ok {
		t.Fatalf("the worker's lease: %v %v", ok, err)
	}
	if _, err := s.ReleaseLease("codex-02", l.Epoch, store.Departure{Reason: store.DepartSessionEnd, At: l.AcquiredAt}); err != nil {
		t.Fatal(err)
	}
	if code, env := machine(t, "agent", "env"); code != fault.ExitCode(fault.NoIdentity) || env.code() != "no_identity" {
		t.Errorf("agent env outside every agent in the personal agent's pane: exit %d %q, want no_identity", code, env.code())
	}
}
