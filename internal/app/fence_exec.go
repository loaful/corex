package app

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"

	"github.com/loaful/corex/internal/store"
)

// FenceVerb is the internal verb of the execution-plane fence bootstrap:
// `corex __internal fence-exec <kind> <id> -- <argv>`.
const FenceVerb = "fence-exec"

// FenceExec is the bootstrap of a launch in the execution plane: it records
// this process (pid and start time) in the fence registry as the launch of
// kind and id, then executes argv in place, so the harness is that same
// process and nothing stays resident. From its first instruction everything
// that descends from it is the execution plane's, whatever its environment
// says. It returns only on failure.
func (e Env) FenceExec(kind, id string, argv []string) error {
	if len(argv) == 0 {
		return fmt.Errorf("%w: %s needs a command", ErrUsage, FenceVerb)
	}
	switch kind {
	case FenceEpic, FenceSummon, FenceRevive:
	default:
		return fmt.Errorf("%w: %s: unknown launch kind %q", ErrUsage, FenceVerb, kind)
	}
	path, err := exec.LookPath(argv[0])
	if err != nil {
		return err
	}
	pid := os.Getpid()
	start, err := processStartTime(pid)
	if err != nil {
		return fmt.Errorf("read the start time of pid %d: %w", pid, err)
	}
	if err := e.registerLaunch(kind, id, store.Incarnation{PID: pid, StartTime: start}); err != nil {
		return fmt.Errorf("record the launch in the fence registry: %w", err)
	}
	return syscall.Exec(path, argv, os.Environ())
}

// fenceLaunch puts cmd behind the fence bootstrap of a launch of kind, named
// id. A launch with no bootstrap is not fenced before its adoption.
func (e Env) fenceLaunch(kind, id string, cmd []string) []string {
	if e.SelfBin == "" || len(cmd) == 0 {
		return cmd
	}
	return append([]string{e.SelfBin, "__internal", FenceVerb, kind, id, "--"}, cmd...)
}

// launchID is the name a launch of cmd is fenced under: its summon token when
// it carries one, else the pane's label.
func launchID(token, label string) string {
	if token != "" {
		return token
	}
	if label != "" {
		return label
	}
	return "launch"
}
