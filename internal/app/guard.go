package app

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// Reasons a guard_denied refusal of the Operator gate names in details.reason,
// beside GuardConsult.
const (
	// GuardOperatorOnly: the Operator allowlist does not admit the caller.
	GuardOperatorOnly = "operator_only"
	// GuardDelegated: the caller's record was marked by an earlier version as
	// working in the execution plane (the retired delegated bit), and such a
	// record never becomes the Operator's.
	GuardDelegated = "delegated"
	// GuardUserOnly: the command is the user's alone (a change to their own
	// settings: cli.TierUser), and the caller is a personal agent, another
	// agent, or a harness no hook adopted.
	GuardUserOnly = "user_only"
	// GuardExecutionFence: the command descends from a launch in the
	// execution plane (Rule 0 of the gate), which never acts as the user or
	// a control-plane seat.
	GuardExecutionFence = "execution_fence"
	// GuardEndpointRetired: the command descends from a process that was
	// bound to an endpoint whose binding ended (closed, or revoked): it lost
	// its say and is not the user's own shell either.
	GuardEndpointRetired = "endpoint_retired"
)

// endpointRetiredRefused is the refusal of a command descending from a
// process bound to an endpoint whose binding ended: it is no seat, and it is
// not the user's shell while that incarnation lives.
func endpointRetiredRefused(ep store.Endpoint, b store.EndpointBinding) *fault.Error {
	how := "its binding was closed"
	switch b.End {
	case store.BindingRevoked:
		how = "the user revoked the endpoint"
	case store.BindingExited:
		how = "its binding ended when its process was gone"
	}
	return guardRefused(GuardEndpointRetired,
		"a process that was bound to an endpoint speaks for nothing once that binding ends; run the command from the user's own shell, or bind the endpoint again",
		"this command descends from pid %d, which was bound to the endpoint %s of %s, and %s", b.Process.PID, ep.ID, ep.HubDir, how)
}

// UserGate refuses a caller that is not the user's bare shell to a command of
// tier TierUser (cli.TierUser): those change the user's own settings and are
// the user's alone, never a personal agent's, another agent's, or a harness
// no hook adopted. It needs no Rex or amq binary.
func UserGate(getenv func(string) string) error {
	e, fence, err := guardEnv()
	if err != nil {
		return err
	}
	if fence != nil {
		return guardRefused(GuardUserOnly, "this command changes the user's own settings, and only the user's own shell runs it; ask the user to run it",
			"this command changes the user's own settings, and it descends from the execution plane's %s launch (%s)", fence.Kind, fence.ID)
	}
	return e.UserGate(getenv)
}

// UserGate is UserGate on e: the user's own shell, with no agent record
// above it and no harness session no hook adopted.
func (e Env) UserGate(getenv func(string) string) error {
	if err := e.fenceConsult(); err != nil {
		return err
	}
	hint := "this command changes the user's own settings, and only the user's own shell runs it; ask the user to run it"
	r, err := e.whoRuns(getenv)
	if err != nil {
		// whoRuns refuses a caller it cannot identify as the Operator's; the
		// reason here is this gate's own.
		var fe *fault.Error
		if errors.As(err, &fe) && fe.Code == fault.GuardDenied {
			return guardRefused(GuardUserOnly, hint, "%s", fe.Message)
		}
		return err
	}
	switch {
	case r.fence != nil:
		return guardRefused(GuardUserOnly, hint, "this command changes the user's own settings, and it descends from the execution plane's launch (%s)", r.fence.ID)
	case r.deep:
		return guardRefused(GuardUserOnly, hint, "this command runs at least %d processes deep, too deep to tell which agent started it", maxAncestors)
	case r.rec != nil:
		return guardRefused(GuardUserOnly, hint, "this command changes the user's own settings, and it runs under %s", r.rec.Handle)
	case r.endpoint != nil:
		return guardRefused(GuardUserOnly, hint, "this command changes the user's own settings, and it runs under the endpoint %s", r.endpoint.ID)
	case r.retired != nil:
		return guardRefused(GuardUserOnly, hint, "this command changes the user's own settings, and it runs under pid %d, a process once bound to the endpoint %s", r.retired.Process.PID, r.retiredOf.ID)
	case len(r.others) > 0:
		return guardRefused(GuardUserOnly, hint, "this command changes the user's own settings, and it runs under %s", r.others[0].Handle)
	case r.harness != "":
		return guardRefused(GuardUserOnly, hint, "this command changes the user's own settings, and it runs in a %s session no hook adopted", r.harness)
	}
	return nil
}

// guardRefused builds a guard_denied error that wraps ErrRefused, names
// reason in details.reason, and carries hint.
func guardRefused(reason, hint, format string, a ...any) *fault.Error {
	return fault.New(fault.GuardDenied, "%s", fmt.Sprintf(format, a...)).
		WithCause(ErrRefused).With("reason", reason).WithHint(hint)
}

// guardEnv prepares the minimal Env of the exported gate (OperatorGate).
// It runs the consult fence before reading any state directory so a consult's
// env -i child is always refused as GuardConsult, and needs no Rex or amq
// binary.
func guardEnv() (Env, *fenceEntry, error) {
	// The fence needs no state directory: a consult's env -i child has none.
	if err := (Env{}).fenceConsult(); err != nil {
		return Env{}, nil, err
	}
	// Rule 0's launch fence is read from the process tree and the registry
	// alone, before any state directory: a command under a launch is refused
	// as the execution plane's whether or not it can find corex's state.
	ancestors, err := (Env{}).ancestors()
	if err != nil {
		return Env{}, nil, operatorRefused(GuardOperatorOnly, "tell which agent runs this command: %v", err)
	}
	f, launched, err := (Env{}).fencedLaunch(ancestors)
	if err != nil {
		return Env{}, nil, operatorRefused(GuardOperatorOnly, "%v", err)
	}
	var fence *fenceEntry
	if launched {
		fence = &f
	}
	paths, err := store.DefaultPaths()
	if err != nil {
		if fence != nil {
			// The gate refuses the launch before it needs the state; an Epic's
			// own agent reading its own Epic needs the records, and there are
			// none to read.
			return Env{}, fence, nil
		}
		return Env{}, nil, operatorRefused(GuardOperatorOnly, "corex's state cannot be found (%v), so nothing tells who runs this command", err)
	}
	return Env{
		Paths:     paths,
		Store:     store.Store{P: paths},
		Now:       time.Now,
		Getenv:    os.Getenv,
		LookPath:  exec.LookPath,
		ClaudeDir: core.HarnessDirs(userHome(), os.Getenv).Claude,
	}, fence, nil
}

// executionFenceRefused is the refusal of a command whose ancestry holds an
// execution-plane launch: guard_denied (exit 6), whatever the environment
// names and whatever seat the process claims.
func executionFenceRefused(f fenceEntry) *fault.Error {
	return guardRefused(GuardExecutionFence,
		"the execution plane never acts as the user or a control-plane seat; an Epic's agent reads its own Epic's grant, and mails its lead",
		"this command descends from the execution plane's %s launch (%s, pid %d), so it is not the user's and no seat's",
		f.Kind, f.ID, f.Process.PID)
}
