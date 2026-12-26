package app

import (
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
	// GuardDelegated: the caller runs, or is recorded, in the delegated lane.
	GuardDelegated = "delegated"
)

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
func guardEnv() (Env, error) {
	// The fence needs no state directory: a consult's env -i child has none.
	if err := (Env{}).fenceConsult(); err != nil {
		return Env{}, err
	}
	paths, err := store.DefaultPaths()
	if err != nil {
		return Env{}, operatorRefused(GuardOperatorOnly, "corex's state cannot be found (%v), so nothing tells who runs this command", err)
	}
	return Env{
		Paths:     paths,
		Store:     store.Store{P: paths},
		Now:       time.Now,
		Getenv:    os.Getenv,
		LookPath:  exec.LookPath,
		ClaudeDir: core.HarnessDirs(userHome(), os.Getenv).Claude,
	}, nil
}
