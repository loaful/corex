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
	return e.notAgentGate(getenv, humanOwner)
}

// ProducerGate is HumanGate for a command an outside producer runs (`hub
// notify`): an Inbox entry's or a launchd Timer tick's job is no agent, and
// me's timer LaunchAgent runs it with ME_UNATTENDED=1, so that marker alone
// is no refusal here. Every other rule holds: a harness session, an agy
// unattended run or an Owl dispatch, a pane or process tree holding a live
// agent or a harness, too deep a tree, and a consult's process are refused,
// so an Epic's worker cannot ring a personal agent past the gateway, which
// refuses it that mail.
func (e Env) ProducerGate(getenv func(string) string) error {
	return e.notAgentGate(getenv, producerOwner)
}

// owner is whose command a not-agent gate keeps it for, as its refusals say.
type owner struct {
	whose string
	// unattended is whether ME_UNATTENDED=1 alone refuses the caller.
	unattended bool
	hint       string
}

var (
	humanOwner    = owner{whose: "the human's", unattended: true, hint: "the user runs this command in a terminal of their own; an agent asks the user instead"}
	producerOwner = owner{whose: "an outside producer's (an Inbox entry's or a Timer tick's)", hint: "an outside producer runs this command outside any agent's process tree; an agent tells its lead or the user instead"}
)

func (e Env) notAgentGate(getenv func(string) string, o owner) error {
	if err := e.fenceConsult(); err != nil {
		return o.fenced(err)
	}
	for _, v := range sessionVars {
		if getenv(v.name) != "" {
			return o.refused(GuardHumanOnly, "this command is %s, and it runs in a %s session (%s is set)", o.whose, v.kind, v.name)
		}
	}
	markers := getenv
	if !o.unattended {
		markers = func(name string) string {
			if name == UnattendedEnv {
				return ""
			}
			return getenv(name)
		}
	}
	if m := unattendedMarker(markers); m != "" {
		return o.refused(GuardUnattended, "this command is %s, and it runs unattended (%s)", o.whose, m)
	}
	if block := getenv("REX_BLOCK"); block != "" {
		rec, ok, err := e.agentAt(block)
		if err != nil {
			return err
		}
		if ok && rec.Live() {
			return o.agentRefused(rec)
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
		return o.agentRefused(rec)
	}
	if p, ok := harnessAncestor(ancestors); ok {
		return o.refused(GuardHumanOnly, "this command is %s, and it runs under the %s harness (pid %d), recorded as an agent or not", o.whose, p.Name, p.PID)
	}
	// The walkers stop at maxAncestors without an error, so a full walk may
	// have left an agent above it unread. A chain that reaches the root in
	// exactly maxAncestors steps is refused too: no human's pane is that deep.
	if len(ancestors) >= maxAncestors {
		return o.refused(GuardHumanOnly, "this command is %s, and it runs at least %d processes deep, too deep to tell that no agent started it", o.whose, maxAncestors)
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
	return defaultGateEnv(paths).HumanGate(getenv)
}

// ProducerGate is Env.ProducerGate on the default state directory; like
// HumanGate it needs no Rex or amq binary.
func ProducerGate(getenv func(string) string) error {
	if err := (Env{}).fenceConsult(); err != nil {
		return producerOwner.fenced(err)
	}
	paths, err := store.DefaultPaths()
	if err != nil {
		return producerOwner.refused(GuardHumanOnly, "the adapter's state cannot be found (%v), so nothing tells who runs this command", err)
	}
	return defaultGateEnv(paths).ProducerGate(getenv)
}

// defaultGateEnv is the store-only Env a gate runs on.
func defaultGateEnv(paths store.Paths) Env {
	return Env{Paths: paths, Store: store.Store{P: paths}, Now: time.Now, Getenv: os.Getenv, LookPath: exec.LookPath}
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
	return humanOwner.refused(reason, format, a...)
}

func (o owner) refused(reason, format string, a ...any) error {
	return fault.New(fault.GuardDenied, "%s: %s", ErrRefused, fmt.Sprintf(format, a...)).
		WithCause(ErrRefused).With("reason", reason).
		WithHint(o.hint)
}

// fenced is a consult fence refusal with the owner's hint: the fence's own
// names a personal agent, which the producer gate refuses too.
func (o owner) fenced(err error) error {
	if f, ok := fault.As(err); ok && o != humanOwner {
		return f.WithHint(o.hint)
	}
	return err
}

func (o owner) agentRefused(rec agent) error {
	role := rec.Role
	if role == "" {
		role = "no role"
	}
	return o.refused(GuardHumanOnly, "this command is %s, and it runs as or under %s (%s)", o.whose, rec.Handle, role)
}
