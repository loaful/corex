package app

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// Rule 0: a command that descends from a launch of the execution plane (an
// Epic's lead, a summon, a revive) is refused by every gate first, whatever
// its environment names and whatever records another state directory holds:
// an empty environment (env -i), a rewritten COREX_HOME with a record that
// would make this process a live personal agent, all of them.
func TestRule0FenceWinsOverRecordsAndEnvironment(t *testing.T) {
	pid := os.Getpid()
	st, err := processStartTime(pid)
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{FenceEpic, FenceSummon, FenceRevive} {
		t.Run(kind, func(t *testing.T) {
			orig := FenceRoot
			FenceRoot = t.TempDir()
			t.Cleanup(func() { FenceRoot = orig })
			if err := (Env{}).registerLaunch(kind, "launch-1", store.Incarnation{PID: pid, StartTime: st}); err != nil {
				t.Fatalf("registerLaunch: %v", err)
			}
			ancestors := func() ([]proc, error) { return []proc{{PID: pid, Name: "claude"}}, nil }

			// A state directory that would otherwise make this process a
			// personal agent of a Hub: Rule 0 comes before every record.
			p := store.Paths{Home: t.TempDir()}
			e := Env{Paths: p, Store: store.Store{P: p}, Now: time.Now, Ancestors: ancestors}
			put(t, e, seed{Handle: "claude-01", Kind: core.Claude, Role: core.PersonalRole, BlockID: "block:p",
				SessionID: "session:hub", AgentPID: pid, AgentSessionID: "s-personal"})
			env := func(k string) string {
				return map[string]string{"CLAUDE_CODE_SESSION_ID": "s-personal", "REX_BLOCK": "block:p"}[k]
			}
			if code, reason := faultOf(e.OperatorGate(env, core.NoSelfReads)); code != fault.GuardDenied || reason != GuardExecutionFence {
				t.Errorf("OperatorGate of a personal agent's record under the %s fence: %s/%s, want guard_denied/%s", kind, code, reason, GuardExecutionFence)
			}
			if code, reason := faultOf(e.UserGate(env)); code != fault.GuardDenied || reason != GuardUserOnly {
				t.Errorf("UserGate under the %s fence: %s/%s, want guard_denied/%s", kind, code, reason, GuardUserOnly)
			}
			// env -i: no variable at all, and an empty state directory.
			empty := store.Paths{Home: t.TempDir()}
			bare := Env{Paths: empty, Store: store.Store{P: empty}, Now: time.Now, Ancestors: ancestors}
			if code, reason := faultOf(bare.OperatorGate(func(string) string { return "" }, core.LeadSelfReads)); code != fault.GuardDenied || reason != GuardExecutionFence {
				t.Errorf("OperatorGate(self) with env -i under the %s fence: %s/%s, want guard_denied/%s", kind, code, reason, GuardExecutionFence)
			}
			if code, reason := faultOf(bare.UserGate(func(string) string { return "" })); code != fault.GuardDenied || reason != GuardUserOnly {
				t.Errorf("UserGate with env -i under the %s fence: %s/%s, want guard_denied/%s", kind, code, reason, GuardUserOnly)
			}
			// The fence entry gone (its process exited), the same caller is
			// the personal agent again: the fence is what refused it.
			if err := os.Remove(filepath.Join(fenceDir(), fenceName(kind, store.Incarnation{PID: pid, StartTime: st}))); err != nil {
				t.Fatal(err)
			}
			if err := e.OperatorGate(env, core.NoSelfReads); err != nil {
				t.Errorf("OperatorGate after the fence entry is gone: %v", err)
			}
		})
	}
}

// TestRule0FenceOfAConsultIsTheConsultRefusal: a consult's bootstrap is a
// launch of the execution plane too, and keeps its own reason.
func TestRule0FenceOfAConsultIsTheConsultRefusal(t *testing.T) {
	pid := os.Getpid()
	st, err := processStartTime(pid)
	if err != nil {
		t.Fatal(err)
	}
	orig := FenceRoot
	FenceRoot = t.TempDir()
	t.Cleanup(func() { FenceRoot = orig })
	if err := (Env{}).registerFence("consult-1", store.Incarnation{PID: pid, StartTime: st}); err != nil {
		t.Fatal(err)
	}
	ancestors := func() ([]proc, error) { return []proc{{PID: pid, Name: "claude"}}, nil }
	p := store.Paths{Home: t.TempDir()}
	e := Env{Paths: p, Store: store.Store{P: p}, Now: time.Now, Ancestors: ancestors}
	noEnv := func(string) string { return "" }
	if code, reason := faultOf(e.OperatorGate(noEnv, core.NoSelfReads)); code != fault.GuardDenied || reason != GuardConsult {
		t.Errorf("OperatorGate under a consult fence: %s/%s, want guard_denied/%s", code, reason, GuardConsult)
	}
	if code, reason := faultOf(e.UserGate(noEnv)); code != fault.GuardDenied || reason != GuardConsult {
		t.Errorf("UserGate under a consult fence: %s/%s, want guard_denied/%s", code, reason, GuardConsult)
	}
}

// The bootstrap of a launch records the process that execs the harness: the
// same pid, before the exec, so the launch is the execution plane's from its
// first instruction, and every process under it is refused.
func TestFenceExecRecordsBeforeItExecs(t *testing.T) {
	if os.Getenv("COREX_FENCE_TEST_ROLE") == "" {
		t.Setenv("COREX_FENCE_TEST_ROLE", "parent")
		root := t.TempDir()
		state := t.TempDir()
		cmd := exec.Command(os.Args[0], "-test.run=^TestFenceExecRecordsBeforeItExecs$", "-test.v")
		cmd.Env = append(os.Environ(), "COREX_FENCE_TEST_ROLE=bootstrap", "COREX_FENCE_TEST_ROOT="+root,
			"COREX_FENCE_TEST_STATE="+state, "COREX_HOME="+state, "HOME="+state)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("the launch failed: %v\n%s", err, out)
		}
		if !strings.Contains(string(out), "PASS") || !strings.Contains(string(out), "fenced") {
			t.Fatalf("the launch did not report the fence:\n%s", out)
		}
		return
	}
	FenceRoot = os.Getenv("COREX_FENCE_TEST_ROOT")
	switch os.Getenv("COREX_FENCE_TEST_ROLE") {
	case "bootstrap":
		// As `corex __internal fence-exec summon tok-1 -- <cmd>` runs: the
		// bootstrap records this process, then execs the launch's command.
		t.Setenv("COREX_FENCE_TEST_ROLE", "launched")
		err := (Env{}).FenceExec(FenceSummon, "tok-1", []string{os.Args[0], "-test.run=^TestFenceExecRecordsBeforeItExecs$", "-test.v"})
		t.Fatalf("FenceExec returned: %v", err)
	case "launched":
		pid := os.Getpid()
		st, err := processStartTime(pid)
		if err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(filepath.Join(fenceDir(), fenceName(FenceSummon, store.Incarnation{PID: pid, StartTime: st})))
		if err != nil {
			t.Fatalf("the launch's fence entry: %v", err)
		}
		var f fenceEntry
		if err := json.Unmarshal(b, &f); err != nil || f.Kind != FenceSummon || f.ID != "tok-1" || f.Process.PID != pid || f.Process.StartTime != st {
			t.Fatalf("fence entry %s: %+v (%v)", b, f, err)
		}
		p := store.Paths{Home: os.Getenv("COREX_FENCE_TEST_STATE")}
		e := Env{Paths: p, Store: store.Store{P: p}, Now: time.Now}
		if code, reason := faultOf(e.OperatorGate(func(string) string { return "" }, core.NoSelfReads)); code != fault.GuardDenied || reason != GuardExecutionFence {
			t.Fatalf("OperatorGate under the launch: %s/%s, want guard_denied/%s", code, reason, GuardExecutionFence)
		}
		t.Log("fenced: the launch's own process is the execution plane's")
	}
}

// A launch's own agent keeps the read the execution plane never lost: an
// Epic's lead reads its own Epic (GuardOperatorOrSelf) and its grant
// (GuardOperatorOrMember), and any other agent of the Epic reads the grant;
// the launch names the handle, and the record must name the launch's own
// process. The Operator's commands, the user's settings, and a launch that
// names another handle or a record of another process stay refused.
func TestAFencedAgentReadsItsOwnEpic(t *testing.T) {
	pid := os.Getpid()
	st, err := processStartTime(pid)
	if err != nil {
		t.Fatal(err)
	}
	orig := FenceRoot
	FenceRoot = t.TempDir()
	t.Cleanup(func() { FenceRoot = orig })
	ancestors := func() ([]proc, error) { return []proc{{PID: pid, Name: "claude"}}, nil }
	p := store.Paths{Home: t.TempDir()}
	e := Env{Paths: p, Store: store.Store{P: p}, Now: time.Now, Ancestors: ancestors}
	// The Epic's lead, adopted in its Epic's session, its lease naming the
	// process the launch is.
	put(t, e, seed{Handle: "claude-05", Kind: core.Claude, Role: "implementer", BlockID: "block:l",
		SessionID: "session:epic", WindowID: "window:l", AgentPID: pid})
	if err := e.Store.PutSessionPolicy(store.SessionPolicy{Kind: store.PolicyEpic, SessionID: "session:epic",
		LeadRole: "implementer", LeadHandle: "claude-05", CreatedBy: "claude-09"}); err != nil {
		t.Fatal(err)
	}
	noEnv := func(string) string { return "" }
	register := func(id string) {
		t.Helper()
		if err := (Env{}).registerLaunch(FenceEpic, id, store.Incarnation{PID: pid, StartTime: st}); err != nil {
			t.Fatalf("registerLaunch: %v", err)
		}
	}
	register("claude-05")
	if err := e.OperatorGate(noEnv, core.LeadSelfReads); err != nil {
		t.Errorf("the launch's own lead reading its own Epic: %v", err)
	}
	if err := e.OperatorGate(noEnv, core.MemberSelfReads); err != nil {
		t.Errorf("the launch's own lead reading its own grant: %v", err)
	}
	// The Operator's commands stay refused, and so do the user's settings.
	if code, reason := faultOf(e.OperatorGate(noEnv, core.NoSelfReads)); code != fault.GuardDenied || reason != GuardExecutionFence {
		t.Errorf("the Operator's commands under the launch: %s/%s, want guard_denied/%s", code, reason, GuardExecutionFence)
	}
	if code, reason := faultOf(e.UserGate(noEnv)); code != fault.GuardDenied || reason != GuardUserOnly {
		t.Errorf("the user's settings under the launch: %s/%s, want guard_denied/%s", code, reason, GuardUserOnly)
	}
	// A launch naming a handle no record names is refused.
	register("claude-07")
	if code, reason := faultOf(e.OperatorGate(noEnv, core.LeadSelfReads)); code != fault.GuardDenied || reason != GuardExecutionFence {
		t.Errorf("a launch naming no record: %s/%s, want guard_denied/%s", code, reason, GuardExecutionFence)
	}
	// A record of another process is no proof that this launch's process is
	// the agent: the lease names another pid.
	register("claude-05")
	s := seedOf(recordOf(t, e, "claude-05"))
	s.AgentPID = pid + 1
	if err := putSeed(e.Store, s); err != nil {
		t.Fatal(err)
	}
	if code, reason := faultOf(e.OperatorGate(noEnv, core.LeadSelfReads)); code != fault.GuardDenied || reason != GuardExecutionFence {
		t.Errorf("a record of another process: %s/%s, want guard_denied/%s", code, reason, GuardExecutionFence)
	}
	// A summon launches under its token, which is no handle: the agent it
	// started is the record whose lease names the launch's own process,
	// whatever that agent's handle. It reads its own Epic's grant, and
	// another Epic's is none of its.
	clearFence(t)
	put(t, e, seed{Handle: "codex-06", Kind: core.Codex, Role: "reviewer", BlockID: "block:m",
		SessionID: "session:epic", WindowID: "window:m", AgentPID: pid})
	if err := (Env{}).registerLaunch(FenceSummon, "9f3ac1d2e4b5a607", store.Incarnation{PID: pid, StartTime: st}); err != nil {
		t.Fatalf("registerLaunch: %v", err)
	}
	if err := e.OperatorGate(noEnv, core.MemberSelfReads); err != nil {
		t.Errorf("the summoned member reading its own grant: %v", err)
	}
	if err := e.mayReadGrant(recordOf(t, e, "codex-06"), "session:other"); err == nil {
		t.Errorf("the summoned member read the grant of another Epic")
	}
	if code, reason := faultOf(e.OperatorGate(noEnv, core.NoSelfReads)); code != fault.GuardDenied || reason != GuardExecutionFence {
		t.Errorf("the Operator's commands under a summon: %s/%s, want guard_denied/%s", code, reason, GuardExecutionFence)
	}
}

// clearFence removes every launch the registry holds, so the next launch of
// the same process is the only one there.
func clearFence(t *testing.T) {
	t.Helper()
	entries, err := os.ReadDir(fenceDir())
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	for _, d := range entries {
		if err := os.Remove(filepath.Join(fenceDir(), d.Name())); err != nil {
			t.Fatal(err)
		}
	}
}

// Rule 0's launch fence is read from the process tree and the registry
// alone, before any state directory: a command under a launch is refused as
// the execution plane's, and the user's settings as the user's alone, even
// when no state directory can be found at all.
func TestTheLaunchFenceIsRefusedWithNoStateDirectory(t *testing.T) {
	pid := os.Getpid()
	st, err := processStartTime(pid)
	if err != nil {
		t.Fatal(err)
	}
	orig := FenceRoot
	FenceRoot = t.TempDir()
	t.Cleanup(func() { FenceRoot = orig })
	if err := (Env{}).registerLaunch(FenceEpic, "claude-05", store.Incarnation{PID: pid, StartTime: st}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COREX_HOME", "")
	t.Setenv("HOME", "")
	noEnv := func(string) string { return "" }
	if code, reason := faultOf(OperatorGate(noEnv, core.NoSelfReads)); code != fault.GuardDenied || reason != GuardExecutionFence {
		t.Errorf("OperatorGate under a launch with no state: %s/%s, want guard_denied/%s", code, reason, GuardExecutionFence)
	}
	if code, reason := faultOf(UserGate(noEnv)); code != fault.GuardDenied || reason != GuardUserOnly {
		t.Errorf("UserGate under a launch with no state: %s/%s, want guard_denied/%s", code, reason, GuardUserOnly)
	}
	if code, reason := faultOf(OperatorGate(noEnv, core.LeadSelfReads)); code != fault.GuardDenied || reason != GuardExecutionFence {
		t.Errorf("OperatorGate(self) under a launch with no state: %s/%s, want guard_denied/%s", code, reason, GuardExecutionFence)
	}
}
