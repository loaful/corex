package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"syscall"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
)

// The pre-adoption fence. A consult's tab runs the adapter's bootstrap
// (`corex __internal consult-exec <receipt> -- <harness argv>`),
// which records its own process (pid and start time) on the launch receipt
// and in the fence registry (consult_registry.go), then executes the
// harness in place: the harness is that same process, so nothing stays
// resident. From then on, every process descending from it is the
// consult's, however its environment was rewritten (`env -i`, another
// COREX_HOME): GuardOperator and the human-only gate refuse one
// before its adoption, after a refused adoption, after it, and after its
// consult closed, while that process lives. Its adoption is authenticated
// by the same ancestry against the receipt.

// ConsultEnv names the launch receipt a consult's process runs under. It is
// only a pointer: what admits the consultant is the bootstrap's process
// binding on that receipt, which a copied variable does not carry.
const ConsultEnv = "COREX_CONSULT"

// GuardConsult is the details.reason of a command refused because it runs
// in a consult's process tree.
const GuardConsult = "consult_process"

// ConsultExec is the bootstrap: it binds this process to the open receipt
// id, then executes argv in place. It returns only on failure.
func (e Env) ConsultExec(ctx context.Context, id string, argv []string) error {
	if len(argv) == 0 {
		return fmt.Errorf("%w: consult-exec needs a command", ErrUsage)
	}
	path, err := exec.LookPath(argv[0])
	if err != nil {
		return err
	}
	if err := e.bindConsultProcess(ctx, id, os.Getpid()); err != nil {
		return err
	}
	env := append(slices.DeleteFunc(os.Environ(), func(kv string) bool { return len(kv) > len(ConsultEnv) && kv[:len(ConsultEnv)+1] == ConsultEnv+"=" }), ConsultEnv+"="+id)
	return syscall.Exec(path, argv, env)
}

// bindConsultProcess records pid as the receipt's bootstrap process, once:
// a receipt bound already, closed, or unknown refuses, so no second process
// takes over a launch.
func (e Env) bindConsultProcess(ctx context.Context, id string, pid int) error {
	unlock, err := e.Store.LockConsult(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()
	r, ok, err := e.Store.Consult(id)
	switch {
	case err != nil:
		return err
	case !ok:
		return fmt.Errorf("no consult launch %s", id)
	case !r.Open():
		return fmt.Errorf("the consult launch %s is closed", id)
	case r.Process.PID != 0:
		return fmt.Errorf("the consult launch %s already runs as pid %d", id, r.Process.PID)
	}
	start, err := processStartTime(pid)
	if err != nil {
		return fmt.Errorf("read the start time of pid %d: %w", pid, err)
	}
	r.Process = store.Incarnation{PID: pid, StartTime: start}
	// The fence first: a process the registry does not name is the user's.
	if err := e.registerFence(id, r.Process); err != nil {
		return fmt.Errorf("record the consult's process in the fence registry: %w", err)
	}
	return e.Store.PutConsult(r)
}

// startTimeOf is processStartTime (a seam for tests).
var startTimeOf = processStartTime

// sameStartStrict reports whether inc's process still runs as the one
// recorded: unlike sameStart, a start time that cannot be read now does not
// match (the bootstrap always records one).
func sameStartStrict(inc store.Incarnation) bool {
	st, err := startTimeOf(inc.PID)
	return err == nil && st == inc.StartTime
}

// fenceConsult refuses a command whose process descends from a consult's
// bootstrap, as the fence registry records it: guard_denied (exit 6),
// before anything else is read. A registry or an ancestry that cannot be
// read is refused too: nothing then tells the command is no consult's.
func (e Env) fenceConsult() error {
	ancestors, err := e.ancestors()
	if err != nil {
		return consultFenceRefused("this command's process ancestry cannot be read (%v), so nothing tells it runs in no consult", err)
	}
	f, ok, err := e.fencedAncestor(ancestors)
	if err != nil {
		return consultFenceRefused("%v", err)
	}
	if !ok {
		return nil
	}
	return consultFenceRefused("this command runs in consult %s's process (pid %d), which never acts as the Operator or the user", f.Receipt, f.Process.PID)
}

func consultFenceRefused(format string, a ...any) error {
	return fault.New(fault.GuardDenied, format, a...).
		WithCause(ErrRefused).With("reason", GuardConsult).
		WithHint("a consultant answers in its pane and mails its Hub's personal agents; the user or a personal agent runs this command")
}

// consultOfAdoption is the consult an adopting hook in blk on server belongs
// to: the receipt of the fence entry its ancestry names, which must be
// open, bound by Rex to that very block, window, session, and server, and
// of the hook's harness. ok is false for a hook of no consult. A hook with
// consult evidence that does not match (a token no ancestry confirms, a
// receipt not bound, another block) is refused (ErrConsultForged), and
// never adopted otherwise. An ancestry that cannot be read proves nothing:
// with a token the hook is refused; without one it is treated as no
// consult's, and its tab's label still keeps it from becoming personal.
func (e Env) consultOfAdoption(token, server string, blk rex.Block, kind core.Kind) (store.ConsultReceipt, bool, error) {
	ancestors, err := e.ancestors()
	if err != nil {
		if token != "" {
			return store.ConsultReceipt{}, true, ErrConsultForged
		}
		return store.ConsultReceipt{}, false, nil
	}
	f, ok, err := e.fencedAncestor(ancestors)
	if err != nil {
		return store.ConsultReceipt{}, true, ErrConsultForged
	}
	if !ok {
		if token != "" {
			return store.ConsultReceipt{}, true, ErrConsultForged
		}
		return store.ConsultReceipt{}, false, nil
	}
	r, found, err := e.Store.Consult(f.Receipt)
	if err != nil {
		return r, true, err
	}
	switch {
	case !found, !r.Open(), !r.Bound(), r.Process != f.Process,
		token != "" && token != r.ID,
		r.Server != server, r.SessionID != blk.SessionID, r.Window != blk.WindowID, r.Block != blk.ID,
		r.Harness != kind:
		return r, true, ErrConsultForged
	}
	return r, true, nil
}

// ErrConsultForged is an adoption whose consult evidence does not hold: a
// launch token no bootstrap of its ancestry recorded, or a consult process
// outside the session its receipt names.
var ErrConsultForged = errors.New("consult launch evidence does not match this process")
