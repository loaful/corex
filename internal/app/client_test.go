package app

import (
	"errors"
	"testing"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// Who a client program acts for. Without --dangerously-skip-permissions it is
// the ordinary gate's Operator or a refusal. With it, whoever started the
// program is the user, ME_LANE set or not; an Epic's agent, an agent nested
// under one, and an agent recorded in the delegated lane are refused with it
// too (a consult's process: TestConsultProcessIsFenced).
func TestClientOperator(t *testing.T) {
	e := operatorWorld(t)
	put(t, e,
		seed{Handle: "claude-01", Kind: core.Claude, Role: core.PersonalRole, BlockID: "block:personal", SessionID: "session:hub", AgentPID: 701, AgentSessionID: "s-personal"},
		seed{Handle: "codex-02", Kind: core.Codex, BlockID: "block:alone", SessionID: "session:plain", AgentPID: 702, AgentSessionID: "s-alone"},
		seed{Handle: "codex-03", Kind: core.Codex, Role: "implementer", BlockID: "block:lead", SessionID: "session:epic", AgentPID: 703, AgentSessionID: "s-lead"},
		seed{Handle: "codex-04", Kind: core.Codex, Role: "reviewer", BlockID: "block:member", SessionID: "session:epic", AgentPID: 704, Parent: "codex-03", Depth: 1},
		seed{Handle: "codex-06", Kind: core.Codex, BlockID: "block:unattended", SessionID: "session:plain4", AgentPID: 706, Delegated: true},
	)
	if err := e.Store.PutEpicLifecycle(store.EpicLifecycle{SessionID: "session:epic", Server: fakeServer, State: store.EpicOpened}); err != nil {
		t.Fatal(err)
	}
	const user = string(core.UserHandle)
	for _, c := range []struct {
		name         string
		env          map[string]string
		ancestors    []proc
		plain, skips string // the Operator's By, or the refusal's reason
	}{
		{"the user's shell", nil, nil, user, user},
		{"a program under an app's agent", map[string]string{"CLAUDE_CODE_SESSION_ID": "desktop"}, nil, "claude", user},
		{"a personal agent", map[string]string{"REX_BLOCK": "block:personal"}, nil, "claude-01", user},
		{"an agent the user started", map[string]string{"REX_BLOCK": "block:alone"}, nil, "codex-02", user},

		{"ME_LANE set", map[string]string{"ME_LANE": "delegated"}, nil, GuardDelegated, user},
		{"ME_LANE set under an app's agent", map[string]string{"CODEX_THREAD_ID": "desktop", "ME_LANE": "x"}, nil, GuardDelegated, user},
		{"ME_LANE set under an agent the user started", map[string]string{"REX_BLOCK": "block:alone", "ME_LANE": "delegated"}, nil, GuardDelegated, user},

		{"an Epic's lead", map[string]string{"REX_BLOCK": "block:lead"}, nil, GuardOperatorOnly, GuardOperatorOnly},
		{"an Epic's lead with ME_LANE", map[string]string{"REX_BLOCK": "block:lead", "ME_LANE": "delegated"}, nil, GuardOperatorOnly, GuardOperatorOnly},
		{"an Epic's reviewer", map[string]string{"REX_BLOCK": "block:member"}, nil, GuardOperatorOnly, GuardOperatorOnly},
		{"an Epic's agent that dropped its environment", nil, []proc{{PID: 9001}, {PID: 703}}, GuardOperatorOnly, GuardOperatorOnly},
		{"a nested agent in an Epic's pane", map[string]string{"CLAUDE_CODE_SESSION_ID": "nested", "REX_BLOCK": "block:lead"}, nil, GuardOperatorOnly, GuardOperatorOnly},
		{"a nested agent under a personal one", map[string]string{"CLAUDE_CODE_SESSION_ID": "s-personal", "CODEX_THREAD_ID": "nested"}, []proc{{PID: 9001}, {PID: 701}}, GuardOperatorOnly, GuardOperatorOnly},
		{"an agent recorded in the delegated lane", map[string]string{"REX_BLOCK": "block:unattended"}, nil, GuardDelegated, GuardDelegated},
	} {
		e := asPane(e, c.env["REX_BLOCK"])
		if c.ancestors != nil {
			e.Ancestors = func() ([]proc, error) { return c.ancestors, nil }
		}
		for skip, want := range map[bool]string{false: c.plain, true: c.skips} {
			op, err := e.clientOperator(func(k string) string { return c.env[k] }, skip)
			if want == GuardDelegated || want == GuardOperatorOnly {
				if operatorReason(err) != want || !errors.Is(err, ErrRefused) {
					t.Errorf("%s, skip %v: %+v %v, want guard_denied %s", c.name, skip, op, err, want)
				}
			} else if err != nil || string(op.By()) != want || skip && !op.User() {
				t.Errorf("%s, skip %v: %+v %v, want the Operator %s", c.name, skip, op, err, want)
			}
		}
	}
}
