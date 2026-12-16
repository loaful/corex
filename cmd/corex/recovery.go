package main

import (
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
)

// One recovery design for every launch that did not end adopted: the hint
// says what the user does at the pane, and next_action, when there is one,
// is a read-only command the caller of the failed command may run. None
// offers --force, a teardown, or a command of another role: the pane, not
// the agent, decides what went wrong.

// notAdoptedRecovery is the hint and next action for an agent launched in
// block that was not adopted. A dialog (trust_screen, blocked) waits on the
// user, and a slow start may still finish: `agent await` reports either.
// An exited agent is not waited for.
func notAdoptedRecovery(block string, status core.StartupStatus) (hint, next string) {
	switch status {
	case core.StartupTrust, core.StartupBlocked:
		return "the pane waits on the user: they answer its dialog there (folder trust, a permission)", "corex agent await " + block
	case core.StartupTimeout:
		return "the agent did not report in time; the user should look at its pane", "corex agent await " + block
	}
	return "the agent's process ended before it was adopted; the user should read the error in its pane", ""
}

// notAdopted is a not_adopted failure with its recovery.
func notAdopted(block string, status core.StartupStatus, format string, a ...any) *fault.Error {
	hint, next := notAdoptedRecovery(block, status)
	return fault.New(fault.NotAdopted, format, a...).WithHint(hint).WithNext(next)
}

// partialStartRecovery is the hint and next action for an Epic whose
// session started (verb open) or revived (verb revive) but not whole: its
// view shows each agent, and with the same --op-id a retry reconciles this
// Epic rather than starting another.
func partialStartRecovery(verb, session, opID string) (hint, next string) {
	hint = "the session stays up: data says what each agent's startup showed, and the user should look at the panes that did not start"
	switch {
	case opID != "":
		hint += "; epic " + verb + " with the same --op-id " + opID + " finishes what is still down"
	case verb == "open":
		hint += "; epic open again without an --op-id opens another Epic"
	}
	return hint, "corex epic show " + session
}

// partialStart is a partial_start failure with its recovery.
func partialStart(verb, session, opID, format string, a ...any) *fault.Error {
	hint, next := partialStartRecovery(verb, session, opID)
	return fault.New(fault.PartialStart, format, a...).With("session_id", session).WithHint(hint).WithNext(next)
}
