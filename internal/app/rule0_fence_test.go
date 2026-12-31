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
