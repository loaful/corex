package app

import (
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
)

// The producer gate (hub notify) admits an outside producer's job, me's
// timer LaunchAgent included, whose environment carries ME_UNATTENDED=1
// and whose process tree holds no agent, where the human gate refuses it.
// Every caller an agent runs is still refused: its harness session, an agy
// unattended run or Owl dispatch, a pane holding a live agent, a live agent
// or an unrecorded harness above it, and a tree too deep to read.
func TestProducerGateAdmitsTheTimerAndRefusesAgents(t *testing.T) {
	e := agentEnv(t, time.Now())
	put(t, e, seed{Handle: "codex-02", Kind: core.Codex, Role: implementerRole, SessionID: "session:e", BlockID: "block:w", AgentPID: 7100, Unattended: true})
	launchd := func() ([]proc, error) {
		return []proc{{PID: 7001, Name: "corex"}, {PID: 7002, Name: "me"}, {PID: 1, Name: "launchd"}}, nil
	}
	env := func(kv ...string) func(string) string {
		m := map[string]string{}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return func(k string) string { return m[k] }
	}

	e.Ancestors = launchd
	timer := env("ME_UNATTENDED", "1", "ME_HUB", "/hub")
	if err := e.ProducerGate(timer); err != nil {
		t.Fatalf("me's timer job (ME_UNATTENDED=1, launchd above it) refused: %v", err)
	}
	if err := e.ProducerGate(env()); err != nil {
		t.Fatalf("an outside producer with a bare environment refused: %v", err)
	}
	if code, reason := faultOf(e.HumanGate(timer)); code != fault.GuardDenied || reason != GuardUnattended {
		t.Fatalf("the human gate admitted ME_UNATTENDED=1: %s %s", code, reason)
	}

	refused := func(label string, getenv func(string) string, want string) {
		t.Helper()
		code, reason := faultOf(e.ProducerGate(getenv))
		if code != fault.GuardDenied || fault.ExitCode(code) != 6 || reason != want {
			t.Errorf("%s: %s %q, want guard_denied %q", label, code, reason, want)
		}
	}
	refused("a Codex session", env("CODEX_THREAD_ID", "t-1", "ME_UNATTENDED", "1"), GuardHumanOnly)
	refused("a Claude Code session", env("CLAUDE_CODE_SESSION_ID", "s-1"), GuardHumanOnly)
	refused("an agy unattended run", env("AGY_UNATTENDED", "1", "ME_UNATTENDED", "1"), GuardUnattended)
	refused("an Owl dispatch", env("OWL_DISPATCH_RUN", "r-1"), GuardUnattended)
	refused("the worker's pane", env("REX_BLOCK", "block:w", "ME_UNATTENDED", "1"), GuardHumanOnly)

	e.Ancestors = func() ([]proc, error) {
		return []proc{{PID: 7001, Name: "corex"}, {PID: 7050, Name: "sh"}, {PID: 7100, Name: "worker"}}, nil
	}
	refused("under the worker's process, env -i", env(), GuardHumanOnly)
	refused("under the worker's process, ME_UNATTENDED=1", env("ME_UNATTENDED", "1"), GuardHumanOnly)
	for _, k := range core.Kinds() {
		e.Ancestors = func() ([]proc, error) {
			return []proc{{PID: 7001, Name: "corex"}, {PID: 7060, Name: "sh"}, {PID: 7061, Name: string(k)}}, nil
		}
		refused("under an unrecorded "+string(k), env("ME_UNATTENDED", "1"), GuardHumanOnly)
	}
	e.Ancestors = func() ([]proc, error) {
		deep := make([]proc, maxAncestors)
		for i := range deep {
			deep[i] = proc{PID: 8000 + i, Name: "sh"}
		}
		return deep, nil
	}
	refused("too deep a tree", env("ME_UNATTENDED", "1"), GuardHumanOnly)
}
