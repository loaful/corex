package app

import (
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// Reasons a guard_denied refusal names in details.reason.
const (
	GuardHumanOnly  = "human_only"
	GuardUnattended = "unattended"
)

// HumanGate refuses, failing closed, every caller but the human's, for the
// commands that act as the user or change every harness's configuration
// (trust grant, trust root add|remove, hub add|remove, install setup|remove,
// stream panel, and epic list|show from outside Rex):
//
//  1. a harness session the environment names (sessionVars), adopted or not;
//  2. a run that is unattended (unattendedMarker): ME_UNATTENDED=1, or an
//     agy unattended run or an Owl dispatch;
//  3. a REX_BLOCK holding a live agent of any role, personal and lead
//     included;
//  4. this process descending from a live agent of any role, so `env -i`
//     under an agent is refused too; a walk up the process tree that stopped
//     at its bound (maxAncestors) before the root proves nothing, so it is
//     refused as well;
//  5. this process descending from an agent harness (harnessProcess), whether
//     or not the adapter recorded it as an agent: `env -i sh -c …` from the
//     tool shell of a harness no hook adopted (Her's agy, a Desktop app's
//     agent) is refused too. A harness this process started is no
//     ancestor, so a program that runs one (Her's bridge) still passes.
//
// A refusal is guard_denied (exit 6) and still matches ErrRefused.
func (e Env) HumanGate(getenv func(string) string) error {
	if err := e.fenceConsult(); err != nil {
		return err
	}
	for _, v := range sessionVars {
		if getenv(v.name) != "" {
			return humanRefused(GuardHumanOnly, "this command is the human's, and it runs in a %s session (%s is set)", v.kind, v.name)
		}
	}
	if m := unattendedMarker(getenv); m != "" {
		return humanRefused(GuardUnattended, "this command is the human's, and it runs unattended (%s)", m)
	}
	if block := getenv("REX_BLOCK"); block != "" {
		rec, ok, err := e.agentAt(block)
		if err != nil {
			return err
		}
		if ok && rec.Live() {
			return agentRefused(rec)
		}
	}
	recs, err := e.agents()
	if err != nil {
		return err
	}
	ancestors, err := e.ancestors()
	if err != nil {
		return fmt.Errorf("tell which agent runs this command: %w", err)
	}
	if rec, ok := agentAncestor(ancestors, recs, func(agent) bool { return true }); ok {
		return agentRefused(rec)
	}
	if p, ok := harnessAncestor(ancestors); ok {
		return humanRefused(GuardHumanOnly, "this command is the human's, and it runs under the %s harness (pid %d), recorded as an agent or not", p.Name, p.PID)
	}
	// The walkers stop at maxAncestors without an error, so a full walk may
	// have left an agent above it unread. A chain that reaches the root in
	// exactly maxAncestors steps is refused too: no human's pane is that deep.
	if len(ancestors) >= maxAncestors {
		return humanRefused(GuardHumanOnly, "this command is the human's, and it runs at least %d processes deep, too deep to tell that no agent started it", maxAncestors)
	}
	return nil
}

// HumanGate is Env.HumanGate on the default state directory. It needs no
// Rex or amq binary: a refusal must not wait on, or be hidden by, a
// missing dependency.
func HumanGate(getenv func(string) string) error {
	// The fence needs no state directory: a consult's env -i child has none.
	if err := (Env{}).fenceConsult(); err != nil {
		return err
	}
	paths, err := store.DefaultPaths()
	if err != nil {
		return humanRefused(GuardHumanOnly, "the adapter's state cannot be found (%v), so nothing tells who runs this command", err)
	}
	e := Env{Paths: paths, Store: store.Store{P: paths}, Now: time.Now, Getenv: os.Getenv, LookPath: exec.LookPath}
	return e.HumanGate(getenv)
}

// harnessProcess reports whether a process of this name is an agent
// harness: the name of a harness kind (core.Kinds), as the process table
// names the binary.
func harnessProcess(name string) bool {
	return slices.Contains(core.Kinds(), core.Kind(strings.TrimPrefix(name, "-")))
}

// harnessAncestor is the nearest process above this one that is an agent
// harness; ok is false when none is.
func harnessAncestor(ancestors []proc) (proc, bool) {
	for i, p := range ancestors {
		if i > 0 && harnessProcess(p.Name) {
			return p, true
		}
	}
	return proc{}, false
}

func humanRefused(reason, format string, a ...any) error {
	return fault.New(fault.GuardDenied, format, a...).
		WithCause(ErrRefused).With("reason", reason).
		WithHint("the user runs this command in a terminal of their own; an agent asks the user instead")
}

func agentRefused(rec agent) error {
	role := rec.Role
	if role == "" {
		role = "no role"
	}
	return humanRefused(GuardHumanOnly, "this command is the human's, and it runs as or under %s (%s)", rec.Handle, role)
}
