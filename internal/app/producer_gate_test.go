package app

import (
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
)

// The producer gate (hub notify) admits an outside producer's job, me's
// timer LaunchAgent included, whose environment carries ME_LANE=delegated
// and whose process tree holds no agent, where the human gate refuses it.
// The retired markers (AGY_UNATTENDED, OWL_DISPATCH_RUN) change nothing.
// Every caller an agent runs is still refused: its harness session, a pane
// holding a live agent, a live agent or an unrecorded harness above it, and
// a tree too deep to read.
func TestProducerGateAdmitsTheTimerAndRefusesAgents(t *testing.T) {
	e := agentEnv(t, time.Now())
	put(t, e, seed{Handle: "codex-02", Kind: core.Codex, Role: implementerRole, SessionID: "session:e", BlockID: "block:w", AgentPID: fakePID + 7100, Delegated: true})
	launchd := func() ([]proc, error) {
		return []proc{{PID: fakePID + 7001, Name: "corex"}, {PID: fakePID + 7002, Name: "me"}, {PID: 1, Name: "launchd"}}, nil
	}
	env := func(kv ...string) func(string) string {
		m := map[string]string{}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return func(k string) string { return m[k] }
	}

	e.Ancestors = launchd
	timer := env("ME_LANE", "delegated", "ME_HUB", "/hub")
	if err := e.ProducerGate(timer); err != nil {
		t.Fatalf("me's timer job (ME_LANE=delegated, launchd above it) refused: %v", err)
	}
	if err := e.ProducerGate(env()); err != nil {
		t.Fatalf("an outside producer with a bare environment refused: %v", err)
	}
	for _, kv := range [][2]string{{"AGY_UNATTENDED", "1"}, {"OWL_DISPATCH_RUN", "r-1"}} {
		if err := e.ProducerGate(env(kv[0], kv[1], "ME_LANE", "delegated")); err != nil {
			t.Errorf("a producer job with the retired %s refused: %v", kv[0], err)
		}
	}
	if code, reason := faultOf(e.HumanGate(timer)); code != fault.GuardDenied || reason != GuardDelegated {
		t.Fatalf("the human gate admitted ME_LANE=delegated: %s %s", code, reason)
	}

	refused := func(label string, getenv func(string) string, want string) {
		t.Helper()
		code, reason := faultOf(e.ProducerGate(getenv))
		if code != fault.GuardDenied || fault.ExitCode(code) != 6 || reason != want {
			t.Errorf("%s: %s %q, want guard_denied %q", label, code, reason, want)
		}
	}
	refused("a Codex session", env("CODEX_THREAD_ID", "t-1", "ME_LANE", "delegated"), GuardHumanOnly)
	refused("a Claude Code session", env("CLAUDE_CODE_SESSION_ID", "s-1"), GuardHumanOnly)
	refused("the worker's pane", env("REX_BLOCK", "block:w", "ME_LANE", "delegated"), GuardHumanOnly)

	e.Ancestors = func() ([]proc, error) {
		return []proc{{PID: fakePID + 7001, Name: "corex"}, {PID: fakePID + 7050, Name: "sh"}, {PID: fakePID + 7100, Name: "worker"}}, nil
	}
	refused("under the worker's process, env -i", env(), GuardHumanOnly)
	refused("under the worker's process, ME_LANE=delegated", env("ME_LANE", "delegated"), GuardHumanOnly)
	for _, k := range core.Kinds() {
		e.Ancestors = func() ([]proc, error) {
			return []proc{{PID: fakePID + 7001, Name: "corex"}, {PID: fakePID + 7060, Name: "sh"}, {PID: fakePID + 7061, Name: string(k)}}, nil
		}
		refused("under an unrecorded "+string(k), env("ME_LANE", "delegated"), GuardHumanOnly)
	}
	e.Ancestors = func() ([]proc, error) {
		deep := make([]proc, maxAncestors)
		for i := range deep {
			deep[i] = proc{PID: fakePID + 8000 + i, Name: "sh"}
		}
		return deep, nil
	}
	refused("too deep a tree", env("ME_LANE", "delegated"), GuardHumanOnly)
}
