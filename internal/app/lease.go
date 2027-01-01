package app

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// maxAncestors bounds the walk up the process tree.
const maxAncestors = 64

// fit is how the block's record compares with what a hook knows first-hand:
// the kind it was installed for, the session in its payload, and the process
// it descends from. The record is a lease taken at adoption; a harness that
// does not announce a change leaves it stale, and only a hook can tell.
type fit int

const (
	// own: the record is this agent's, held by its current process.
	own fit = iota
	// staleLease: the record's own process, which resumed an earlier
	// conversation of its own. Adopt again; the mailbox is still its own.
	staleLease
	// foreign: nothing proves the hook is the record's agent: another kind
	// replaced it in the block, or the hook does not run in the recorded
	// process. That holds when it names the record's own session too: the
	// conversation was resumed in a new process (agy fires no SessionStart
	// for that), or an agent elsewhere wrote that id. Adopt again, which
	// tells the two apart, and never use its mailbox before that.
	foreign
)

// recordFit compares rec, this block's record, with the hook's evidence.
func (e Env) recordFit(kind core.Kind, rec agent, in HookInput) fit {
	if rec.Kind != kind {
		return foreign
	}
	if !e.sameProcess(rec, in) {
		return foreign
	}
	// Another session from the record's own process is not taken as a
	// switch: agy runs each subagent as a conversation of its own in the same
	// process, and its hooks carry the subagent's id from the parent's pane.
	// A session the record knows, or another identity holds, is: the process
	// switched to that conversation (an in-process resume). An earlier one of
	// its own becomes its current session again; another identity's decides
	// who speaks for it (Adopt). Not for agy: a subagent's SessionStart
	// records the subagent's id among the parent's sessions, so its hooks and
	// the parent's would take the pane in turns.
	switch {
	case in.SessionID == "" || in.SessionID == rec.Session():
		return own
	case slices.Contains(rec.Sessions, in.SessionID):
		if kind == core.Agy {
			return own
		}
		return staleLease
	case e.heldByAnother(kind, rec.Handle, in.SessionID):
		return foreign
	}
	return own
}

// heldByAnother reports whether an identity of kind other than h holds
// session. Identities that cannot be read are reported and taken as none: the
// record stays the hook's, as before the conversation switched.
func (e Env) heldByAnother(kind core.Kind, h core.Handle, session string) bool {
	ids, err := e.Store.Identities()
	if err != nil {
		fmt.Fprintf(Diagnostics, "identities holding %s: %v\n", session, err)
		return false
	}
	return slices.ContainsFunc(ids, func(id store.Identity) bool {
		return id.Handle != h && id.Kind == kind && slices.Contains(id.Sessions, session)
	})
}

// sameProcess reports whether the hook comes from rec's agent process. The
// hook's ancestry is what proves it. A pid the harness reports (Claude Code's
// CLAUDE_PID, Pi's process.pid) is a claim anyone can write in a payload: one
// that is not rec's says the hook is another agent's (a `claude -p` the agent
// runs descends from it but is not it), and one that is rec's proves nothing
// by itself. The pid must still be the process that started at the lease's
// start time: a reused pid is another process.
func (e Env) sameProcess(rec agent, in HookInput) bool {
	if in.AgentPID > 0 && rec.pid() > 0 && in.AgentPID != rec.pid() {
		return false
	}
	return e.descendsFrom(rec)
}

// endsOwnLease reports whether a SessionEnd hook proves it comes from rec's
// agent process: the authority to release its lease at once. A local lease's
// process is known as sameProcess knows it. For a remote lease, which
// descendsFrom takes as is, the hook must report that very pid and run under
// it here; without that proof the release is collection's.
func (e Env) endsOwnLease(rec agent, in HookInput) bool {
	if !localServer(rec.Server) {
		return in.AgentPID > 0 && in.AgentPID == rec.pid() && e.hookRunsUnder(rec.Kind, in.AgentPID) == nil
	}
	return e.sameProcess(rec, in)
}

// descendsFrom reports whether this process descends from rec's agent
// process, the incarnation its lease records. Only a local server's pids are this machine's; a remote record
// cannot be checked and is taken as is. Unreadable ancestry is not taken as a
// match: adopting again costs one hook's time, trusting a stale record costs
// the agent its mail.
func (e Env) descendsFrom(rec agent) bool {
	if !localServer(rec.Server) || rec.pid() <= 0 {
		return true
	}
	err := e.hookRunsUnder(rec.Kind, rec.pid())
	if errors.Is(err, ErrSharedHarness) || errors.Is(err, errAncestryUnread) {
		fmt.Fprintf(Diagnostics, "%s: %v\n", rec.Handle, err)
	}
	return err == nil && sameStart(rec.lease.Incarnation)
}

// errAncestryUnread: this hook's process ancestry could not be read as far
// as the answer needs.
var errAncestryUnread = errors.New("cannot read this hook's process ancestry")

// hookRunsUnder is nil when this hook runs in the agent process pid itself,
// as runsUnder tells from the hook's own ancestry: the one proof of which
// agent a hook is, since its environment and payload are the caller's to
// write. A walk that failed part way (an ancestor exited meanwhile) still
// proves what it reached, and nothing beyond it.
func (e Env) hookRunsUnder(kind core.Kind, pid int) error {
	ancestors, readErr := e.ancestors()
	err := runsUnder(kind, ancestors, pid)
	if readErr != nil && errors.Is(err, errNotUnder) {
		return fmt.Errorf("%w: %w", errAncestryUnread, readErr)
	}
	return err
}

// holdsForeground reports whether the agent process pid is what a pane of
// server shows, whose foreground process is fg: fg itself, or for a harness
// other than Claude Code a process it started (an editor) or its launcher.
// Claude Code's own pid is the pane's foreground (a background job, which is
// not, is placed by its title).
func holdsForeground(kind core.Kind, server string, fg, pid int) bool {
	if fg == pid {
		return true
	}
	if kind == core.Claude || !localServer(server) {
		return false
	}
	if under, err := descendsFromPID(fg, pid); err == nil && under {
		return true
	}
	over, err := descendsFromPID(pid, fg)
	return err == nil && over
}

// ErrSharedHarness: a Codex hook descends from the pane's agent through
// another Codex process, the shared daemon that runs other panes' threads.
var ErrSharedHarness = errors.New("this Codex hook does not run directly under the pane's agent (a shared Codex daemon?); restart Codex with codex --no-daemon")

// proc is one process of an ancestry.
type proc struct {
	PID  int
	Name string
	// Exe is the kernel's executable path when read (for example
	// /proc/<pid>/exe on Linux), immune to process.title / comm rewrites.
	Exe string
	// ExeUnreadable is true when the OS attempted to read Exe and could not
	// (for example EACCES on /proc/<pid>/exe).
	ExeUnreadable bool
	Args          []string
}

// runsUnder reports whether ancestors, this process first, place the hook
// in the agent process agent itself: the first process above the hook's own
// shells must be agent, or a launcher of agent's that runs it without a
// shell (node running a native codex is the agent itself).
//
// A harness between them is another agent. One under a shell of the agent's
// was started by a command in the pane: a tool shell's `codex exec`,
// `claude -p`, `agy -p`, or `pi -p`, which inherits REX_BLOCK and so names
// the agent's pane (observed: hook ← sh ← codex exec ← bash ← claude, F14;
// hook ← sh ← agy -p ← timeout ← bash ← claude). A Codex hook under another
// Codex process with no shell between is Codex's shared daemon: without
// --no-daemon, Codex runs every pane's threads in one daemon, which the first
// terminal client started and which inherited that pane's Rex location
// (observed: hook ← zsh ← codex ← codex). Another kind's harness of its own
// name with no shell between was started by the agent itself.
//
// agy is a native binary the pane runs directly, so no launcher is allowed:
// one that spawns agy without a shell (a program's subprocess, `sh -c`
// exec'ing its only command) looks the same as the pane's agent running
// `agy -p`.
func runsUnder(kind core.Kind, ancestors []proc, agent int) error {
	if !slices.ContainsFunc(ancestors, func(p proc) bool { return p.PID == agent }) {
		return errNotUnder
	}
	var harness *proc
	for i, p := range ancestors {
		if harness == nil {
			if p.PID == agent {
				return nil
			}
			if i == 0 || isShell(p.Name) {
				continue
			}
			harness = &ancestors[i]
			if kind == core.Agy {
				break
			}
			continue
		}
		switch {
		case p.Name == harness.Name && kind == core.Codex:
			return fmt.Errorf("%w (%s pid %d runs under %s pid %d; the agent is pid %d)", ErrSharedHarness, harness.Name, harness.PID, p.Name, p.PID, agent)
		case p.Name == harness.Name:
			return fmt.Errorf("%w (%s pid %d runs under %s pid %d; the pane's agent is pid %d)", ErrStartedInPane, harness.Name, harness.PID, p.Name, p.PID, agent)
		case p.PID == agent:
			return nil
		case isShell(p.Name):
			return fmt.Errorf("%w (%s pid %d runs under the shell %s pid %d; the pane's agent is pid %d)", ErrStartedInPane, harness.Name, harness.PID, p.Name, p.PID, agent)
		}
	}
	return fmt.Errorf("%w (%s pid %d runs the hook; the pane's agent is pid %d)", ErrStartedInPane, harness.Name, harness.PID, agent)
}

// ErrStartedInPane: a hook comes from a harness that a command in the pane
// started (a headless `agy -p`, `codex exec`, `claude -p`, `pi -p`), not
// from the pane's agent.
var ErrStartedInPane = errors.New("this hook comes from a harness a command in the pane started (agy -p, codex exec, claude -p, pi -p?), not from the pane's agent")

// startedUnderOwner reports whether this hook comes from a harness that a
// command started under the live agent recorded in block: its tool shell's
// `codex exec`, `claude -p`, `agy -p`, or `pi -p`, whose hooks name the
// agent's pane because they inherit REX_BLOCK. Such a hook is no agent of the
// pane's: it must not adopt, park, flag, or read anything there (F14), and
// answers nothing, successfully. The agent's own hooks and a harness that
// does not run under the agent are not; nor is a hook whose ancestry cannot be
// read, which adoption then refuses out loud (hookRunsUnder).
func (e Env) startedUnderOwner(kind core.Kind, loc Location) (agent, bool) {
	rec, ok, err := e.agentIn(loc)
	if err != nil || !ok || !rec.Live() || rec.pid() <= 0 || !localServer(rec.Server) {
		return rec, false
	}
	ancestors, err := e.ancestors()
	if err != nil || len(ancestors) < 2 {
		return rec, false
	}
	// The hook itself is never its own agent: a test process standing in
	// for an agent is ancestors[0].
	if !slices.ContainsFunc(ancestors[1:], func(p proc) bool { return p.PID == rec.pid() }) {
		return rec, false
	}
	if kind != rec.Kind {
		return rec, true
	}
	return rec, errors.Is(runsUnder(kind, ancestors, rec.pid()), ErrStartedInPane)
}

var errNotUnder = errors.New("this hook does not descend from the agent")

// isShell reports whether name is a shell's process name. A login shell's
// name starts with a dash.
func isShell(name string) bool {
	switch strings.TrimPrefix(name, "-") {
	case "sh", "bash", "zsh", "dash", "fish", "ksh", "mksh", "tcsh", "csh", "ash", "busybox":
		return true
	}
	return false
}

// AncestryStopPID, when non-empty, bounds processAncestors at that PID
// (inclusive, stopping before walking to its parent). It is set only by Go
// test wiring or build-time -ldflags -X on test binaries (like FenceRoot),
// never by an environment variable.
var AncestryStopPID string

func ancestryStopPID() (int, error) {
	if AncestryStopPID == "" {
		return 0, nil
	}
	pid, err := strconv.Atoi(AncestryStopPID)
	if err != nil || pid <= 0 {
		return 0, fmt.Errorf("invalid AncestryStopPID %q", AncestryStopPID)
	}
	return pid, nil
}

// processAncestors is this process and its ancestors, nearest first, bounded
// at AncestryStopPID when set.
func processAncestors() ([]proc, error) {
	stop, err := ancestryStopPID()
	if err != nil {
		return nil, err
	}
	return processAncestorsUntil(os.Getpid(), stop)
}

func (e Env) ancestors() ([]proc, error) {
	if e.Ancestors != nil {
		return e.Ancestors()
	}
	return processAncestors()
}
