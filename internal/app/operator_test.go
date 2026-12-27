package app

import (
	"errors"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// operatorWorld is a state directory with no agent, whose commands run as
// process 9001 under 9000 (fakePID), no agent's.
func operatorWorld(t *testing.T) Env {
	t.Helper()
	p := store.Paths{Home: t.TempDir()}
	return Env{Paths: p, Store: store.Store{P: p}, Now: time.Now,
		Ancestors: func() ([]proc, error) { return []proc{{PID: fakePID + 9001}, {PID: fakePID + 9000}}, nil }}
}

func operatorReason(err error) string {
	f, ok := fault.As(err)
	if !ok || f.Code != fault.GuardDenied {
		return ""
	}
	r, _ := f.Details["reason"].(string)
	return r
}

// The Operator is a positive allowlist: the user with no agent above them
// and attended, a personal agent with no agent of another role above it,
// and a top-level attended agent of no role in a session nothing records.
// Every other caller is refused with guard_denied, by the rule that does not
// admit it, from the records and the process tree alone.
func TestResolveOperatorAllowlist(t *testing.T) {
	e := operatorWorld(t)
	put(t, e,
		seed{Handle: "claude-01", Kind: core.Claude, Role: core.PersonalRole, BlockID: "block:personal", SessionID: "session:hub", AgentPID: 701, AgentSessionID: "s-personal"},
		seed{Handle: "codex-02", Kind: core.Codex, BlockID: "block:alone", SessionID: "session:plain", AgentPID: 702, AgentSessionID: "s-alone"},
		seed{Handle: "codex-03", Kind: core.Codex, Role: "implementer", BlockID: "block:worker", SessionID: "session:epic", AgentPID: 703},
		seed{Handle: "codex-04", Kind: core.Codex, BlockID: "block:summoned", SessionID: "session:plain2", AgentPID: 704, Parent: "codex-02", Depth: 1},
		seed{Handle: "codex-05", Kind: core.Codex, BlockID: "block:launched", SessionID: "session:plain3", AgentPID: 705, Launched: true},
		seed{Handle: "codex-06", Kind: core.Codex, BlockID: "block:unattended", SessionID: "session:plain4", AgentPID: 706, Delegated: true},
		seed{Handle: "codex-07", Kind: core.Codex, BlockID: "block:crew", SessionID: "session:crew", AgentPID: exitedPID},
		seed{Handle: "codex-08", Kind: core.Codex, BlockID: "block:inepic", SessionID: "session:epic2", AgentPID: 708},
		seed{Handle: "codex-09", Kind: core.Codex, BlockID: "block:inhub", SessionID: "session:hub", AgentPID: 709},
		seed{Handle: "claude-10", Kind: core.Claude, Role: core.PersonalRole, Server: "tcp://remote:7000", BlockID: "block:remote", SessionID: "session:hub2", AgentPID: 710, AgentSessionID: "s-remote"},
		seed{Handle: "claude-12", Kind: core.Claude, Role: core.PersonalRole, BlockID: "block:otherhub", SessionID: "session:hub4", AgentPID: 712, AgentSessionID: "s-otherhub"},
		seed{Handle: "claude-13", Kind: core.Claude, Role: core.PersonalRole, BlockID: "block:samehub", SessionID: "session:hub5", AgentPID: 713, AgentSessionID: "s-samehub"},
		seed{Handle: "claude-14", Kind: core.Claude, Role: core.PersonalRole, BlockID: "block:exited", SessionID: "session:hub", AgentPID: exitedPID, AgentSessionID: "s-exited"},
		seed{Handle: "claude-15", Kind: core.Claude, Role: core.PersonalRole, BlockID: "block:personal-delegated", SessionID: "session:hub6", AgentPID: 715, Delegated: true},
		seed{Handle: "claude-11", Kind: core.Claude, Role: core.PersonalRole, BlockID: "block:nopid", SessionID: "session:hub3", AgentSessionID: "s-nopid"},
	)
	if err := e.Store.PutSessionCrew("session:crew", store.SessionCrew{Crew: "pair"}); err != nil {
		t.Fatal(err)
	}
	// session:epic2's narrator crashed long ago; its lifecycle stands.
	if err := e.Store.PutEpicLifecycle(store.EpicLifecycle{SessionID: "session:epic2", Server: fakeServer, State: store.EpicOpened}); err != nil {
		t.Fatal(err)
	}
	for session, hub := range map[string]core.HubKey{"session:hub": "hub-a", "session:hub5": "hub-a", "session:hub4": "hub-b"} {
		putHub(t, e, session, hub)
	}
	for _, c := range []struct {
		name      string
		env       map[string]string
		ancestors []proc
		want      string // the Operator's By, or the refusal's reason
	}{
		{"the user's shell", nil, nil, "user"},
		{"the user's empty Rex pane", map[string]string{"REX_BLOCK": "block:nobody"}, nil, "user"},
		{"a Desktop app's claude", map[string]string{"CLAUDE_CODE_SESSION_ID": "desktop"}, nil, "claude"},
		{"a Desktop app's agy", map[string]string{"ANTIGRAVITY_CONVERSATION_ID": "desktop"}, nil, "agy"},
		{"a personal agent's pane", map[string]string{"REX_BLOCK": "block:personal"}, nil, "claude-01"},
		{"a personal agent's tool shell", map[string]string{"CLAUDE_CODE_SESSION_ID": "s-personal"}, []proc{{PID: fakePID + 9001}, {PID: 701}}, "claude-01"},
		{"a personal agent inheriting ME_LANE", map[string]string{"REX_BLOCK": "block:personal", "ME_LANE": "delegated"}, nil, "claude-01"},
		{"a personal agent under another of its Hub", map[string]string{"CLAUDE_CODE_SESSION_ID": "s-personal"}, []proc{{PID: fakePID + 9001}, {PID: 701}, {PID: 713}}, "claude-01"},
		{"a standalone agent's pane", map[string]string{"REX_BLOCK": "block:alone"}, nil, "codex-02"},
		{"a standalone agent's tool shell", map[string]string{"CODEX_THREAD_ID": "s-alone"}, []proc{{PID: fakePID + 9001}, {PID: 702}}, "codex-02"},
		{"the personal agent's own tool shell", map[string]string{"CLAUDE_CODE_SESSION_ID": "s-personal"}, []proc{{PID: fakePID + 9001}, {PID: fakePID + 9003, Name: "zsh"}, {PID: 701, Name: "claude"}}, "claude-01"},
		{"a codex binary under the launcher its lease names", map[string]string{"CODEX_THREAD_ID": "s-alone"}, []proc{{PID: fakePID + 9001}, {PID: fakePID + 9003, Name: "zsh"}, {PID: fakePID + 9002, Name: "codex"}, {PID: 702, Name: "node", Args: []string{"node", "/usr/local/bin/codex"}}}, "codex-02"},

		// A harness no hook adopted, found above the command with no session
		// variable to name it, runs the command: it is not the user.
		{"a tool shell of an unrecorded agy (env -i)", nil, []proc{{PID: fakePID + 9001, Name: "corex"}, {PID: fakePID + 9002, Name: "sh"}, {PID: fakePID + 9003, Name: "agy"}, {PID: fakePID + 9004, Name: "node"}}, "agy"},
		{"a tool shell of a codex a runtime hosts (env -i)", nil, []proc{{PID: fakePID + 9001, Name: "corex"}, {PID: fakePID + 9002, Name: "sh"}, {PID: fakePID + 9003, Name: "node", Args: []string{"node", "/usr/local/bin/codex"}}}, "codex"},
		{"a session variable over the harness above it", map[string]string{"CODEX_THREAD_ID": "desktop"}, []proc{{PID: fakePID + 9001, Name: "corex"}, {PID: fakePID + 9002, Name: "codex"}, {PID: fakePID + 9003, Name: "claude"}}, "codex"},
		{"a personal agent's own harness above its pane's shell", map[string]string{"REX_BLOCK": "block:personal"}, []proc{{PID: fakePID + 9001, Name: "corex"}, {PID: fakePID + 9002, Name: "zsh"}, {PID: 701, Name: "claude"}}, "claude-01"},
		{"a program the user runs (the WeChat bridge)", nil, []proc{{PID: fakePID + 9001, Name: "corex"}, {PID: fakePID + 9002, Name: "node", Args: []string{"node", "/srv/her/bridge.js"}}}, "user"},

		{"the user's shell with the retired AGY_UNATTENDED", map[string]string{"AGY_UNATTENDED": "yes"}, nil, "user"},
		{"the user's shell with the retired OWL_DISPATCH_RUN_ID", map[string]string{"OWL_DISPATCH_RUN_ID": "r1"}, nil, "user"},
		{"a Desktop agent with the retired OWL_DISPATCH_RUN", map[string]string{"CODEX_THREAD_ID": "desktop", "OWL_DISPATCH_RUN": "x"}, nil, "codex"},

		{"ME_LANE=delegated", map[string]string{"ME_LANE": "delegated"}, nil, GuardDelegated},
		{"a misspelled ME_LANE=1", map[string]string{"ME_LANE": "1"}, nil, GuardDelegated},
		{"a Desktop agent in the delegated lane", map[string]string{"CODEX_THREAD_ID": "desktop", "ME_LANE": "delegated"}, nil, GuardDelegated},
		{"a standalone agent with the lane marker", map[string]string{"REX_BLOCK": "block:alone", "ME_LANE": "delegated"}, nil, GuardDelegated},
		{"a delegated agent of no role", map[string]string{"REX_BLOCK": "block:unattended"}, nil, GuardDelegated},
		{"an unrecorded agy's tool shell in the delegated lane", map[string]string{"ME_LANE": "delegated"}, []proc{{PID: fakePID + 9001, Name: "corex"}, {PID: fakePID + 9002, Name: "agy"}}, GuardDelegated},
		{"a personal agent recorded delegated", map[string]string{"REX_BLOCK": "block:personal-delegated"}, nil, GuardDelegated},
		{"a worker's pane", map[string]string{"REX_BLOCK": "block:worker"}, nil, GuardOperatorOnly},
		{"a summoned agent of no role", map[string]string{"REX_BLOCK": "block:summoned"}, nil, GuardOperatorOnly},
		{"a launched agent of no role", map[string]string{"REX_BLOCK": "block:launched"}, nil, GuardOperatorOnly},
		{"an agent of no role in a crew's session", map[string]string{"REX_BLOCK": "block:crew"}, nil, GuardOperatorOnly},
		{"an agent of no role in an Epic whose narrator crashed", map[string]string{"REX_BLOCK": "block:inepic"}, nil, GuardOperatorOnly},
		{"an agent of no role in a Hub session", map[string]string{"REX_BLOCK": "block:inhub"}, nil, GuardOperatorOnly},
		{"an unadopted claude -p in a worker's pane", map[string]string{"CLAUDE_CODE_SESSION_ID": "nested", "REX_BLOCK": "block:worker"}, nil, GuardOperatorOnly},
		{"the user's shell under a worker (env -i)", nil, []proc{{PID: fakePID + 9001}, {PID: 703}}, GuardOperatorOnly},
		{"a Desktop agent under a worker", map[string]string{"PI_SESSION_ID": "desktop"}, []proc{{PID: 703}}, GuardOperatorOnly},
		{"a personal agent under a worker", map[string]string{"REX_BLOCK": "block:personal"}, []proc{{PID: fakePID + 9001}, {PID: 703}}, GuardOperatorOnly},
		// REX_BLOCK is the caller's to set: it admits no one who does not run
		// under the agent of the pane it names.
		{"another Hub's personal agent naming the pane", map[string]string{"REX_BLOCK": "block:personal"}, []proc{{PID: fakePID + 9001}, {PID: 712}}, GuardOperatorOnly},
		{"a personal agent of the same Hub naming the pane", map[string]string{"REX_BLOCK": "block:personal"}, []proc{{PID: fakePID + 9001}, {PID: 713}}, GuardOperatorOnly},
		{"a process under no agent naming the pane", map[string]string{"REX_BLOCK": "block:personal"}, []proc{{PID: fakePID + 9001}, {PID: fakePID + 9000}}, GuardOperatorOnly},
		{"an unrecorded harness in the pane", map[string]string{"REX_BLOCK": "block:personal"}, []proc{{PID: fakePID + 9001, Name: "corex"}, {PID: fakePID + 9002, Name: "codex"}, {PID: fakePID + 9003, Name: "zsh"}, {PID: 701, Name: "claude"}}, GuardOperatorOnly},
		{"a pane whose personal agent exited", map[string]string{"REX_BLOCK": "block:exited"}, []proc{{PID: fakePID + 9001}, {PID: fakePID + 9000}}, GuardOperatorOnly},
		{"a personal agent under another Hub's", map[string]string{"CLAUDE_CODE_SESSION_ID": "s-personal"}, []proc{{PID: fakePID + 9001}, {PID: 701}, {PID: 712}}, GuardOperatorOnly},
		{"a personal agent's pane under another Hub's", map[string]string{"REX_BLOCK": "block:personal"}, []proc{{PID: fakePID + 9001}, {PID: 701}, {PID: 712}}, GuardOperatorOnly},
		{"a standalone agent under another agent", map[string]string{"REX_BLOCK": "block:alone"}, []proc{{PID: 702}, {PID: 701}}, GuardOperatorOnly},
		{"a worker's session named beside the personal agent's", map[string]string{"CLAUDE_CODE_SESSION_ID": "s-personal", "CODEX_THREAD_ID": "s-alone"}, []proc{{PID: 701}, {PID: 702}}, GuardOperatorOnly},
		{"a pane resuming the personal agent's conversation", map[string]string{"CLAUDE_CODE_SESSION_ID": "s-personal"}, nil, GuardOperatorOnly},
		{"a harness under the personal agent that dropped its own session", map[string]string{"CLAUDE_CODE_SESSION_ID": "s-personal"}, []proc{{PID: fakePID + 9001}, {PID: fakePID + 9002, Name: "codex"}, {PID: fakePID + 9003, Name: "zsh"}, {PID: 701, Name: "claude"}}, GuardOperatorOnly},
		{"a claude -p under the personal agent that names its session", map[string]string{"CLAUDE_CODE_SESSION_ID": "s-personal", "REX_BLOCK": "block:personal"}, []proc{{PID: fakePID + 9001}, {PID: fakePID + 9002, Name: "claude"}, {PID: fakePID + 9003, Name: "zsh"}, {PID: 701, Name: "claude"}}, GuardOperatorOnly},
		{"an unadopted codex nested under the personal agent", map[string]string{"CLAUDE_CODE_SESSION_ID": "s-personal", "CODEX_THREAD_ID": "nested"}, []proc{{PID: fakePID + 9001}, {PID: 701}}, GuardOperatorOnly},
		{"a personal agent on another machine's Rex", map[string]string{"CLAUDE_CODE_SESSION_ID": "s-remote"}, []proc{{PID: fakePID + 9001}, {PID: 710}}, GuardOperatorOnly},
		{"a personal agent whose lease records no process", map[string]string{"CLAUDE_CODE_SESSION_ID": "s-nopid"}, nil, GuardOperatorOnly},
	} {
		e := asPane(e, c.env["REX_BLOCK"])
		if c.ancestors != nil {
			anc := c.ancestors
			e.Ancestors = func() ([]proc, error) { return anc, nil }
		}
		op, err := e.ResolveOperator(func(k string) string { return c.env[k] })
		switch {
		case c.want == GuardDelegated || c.want == GuardOperatorOnly:
			if operatorReason(err) != c.want || !errors.Is(err, ErrRefused) {
				t.Errorf("%s: %+v %v, want guard_denied %s", c.name, op, err, c.want)
			}
		case err != nil || op.By() != core.Handle(c.want):
			t.Errorf("%s: %+v %v, want the Operator %s", c.name, op, err, c.want)
		}
	}
	// A walk up the process tree that stopped at its bound proves nothing.
	deep := make([]proc, maxAncestors)
	for i := range deep {
		deep[i] = proc{PID: 10000 + i}
	}
	e.Ancestors = func() ([]proc, error) { return deep, nil }
	if _, err := e.ResolveOperator(func(string) string { return "" }); operatorReason(err) != GuardOperatorOnly {
		t.Errorf("a walk at its bound: %v", err)
	}
}

// The guard's self admission is an Epic's own lead, and nobody else: a
// worker of the same Epic stays refused.
func TestOperatorGateAdmitsTheEpicsOwnLead(t *testing.T) {
	e := operatorWorld(t)
	put(t, e,
		seed{Handle: "claude-02", Kind: core.Claude, Role: implementerRole, BlockID: "block:lead", SessionID: "session:epic", AgentPID: 702},
		seed{Handle: "codex-04", Kind: core.Codex, Role: "implementer", BlockID: "block:worker", SessionID: "session:epic", AgentPID: 704},
	)
	if err := e.Store.PutSessionPolicy(store.SessionPolicy{Kind: store.PolicyEpic, SessionID: "session:epic", Server: fakeServer, LeadRole: implementerRole, LeadHandle: "claude-02"}); err != nil {
		t.Fatal(err)
	}
	for block, admitted := range map[string]bool{"block:lead": true, "block:worker": false} {
		getenv := func(k string) string { return map[string]string{"REX_BLOCK": block}[k] }
		e := asPane(e, block)
		if err := e.OperatorGate(getenv, core.NoSelfReads); operatorReason(err) != GuardOperatorOnly {
			t.Errorf("%s as the Operator: %v", block, err)
		}
		err := e.OperatorGate(getenv, core.LeadSelfReads)
		if admitted && err != nil || !admitted && operatorReason(err) != GuardOperatorOnly {
			t.Errorf("%s reading its own session: %v (admitted %v)", block, err, admitted)
		}
	}
	// A walk up the process tree that stopped at its bound proves no one, the
	// lead included.
	deep := make([]proc, maxAncestors)
	for i := range deep {
		deep[i] = proc{PID: 10000 + i}
	}
	deep[1].PID = 702
	e.Ancestors = func() ([]proc, error) { return deep, nil }
	if err := e.OperatorGate(paneEnv("block:lead"), core.LeadSelfReads); operatorReason(err) != GuardOperatorOnly {
		t.Errorf("the lead under a walk at its bound: %v", err)
	}
}
