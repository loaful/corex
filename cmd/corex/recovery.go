package main

import (
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"strings"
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

// partialStartHint is the hint for an Epic whose session started (verb
// open) or revived (verb revive) but not whole: data shows each agent, and
// with the same --op-id a retry reconciles this Epic rather than starting
// another.
func partialStartHint(verb, opID string) string {
	hint := "the session stays up: data says what each agent's startup showed, and the user should look at the panes that did not start"
	switch {
	case opID != "":
		hint += "; epic " + verb + " with the same --op-id " + opID + " finishes what is still down"
	case verb == "open":
		hint += "; epic open again without an --op-id opens another Epic"
	}
	return hint
}

// epicShowNext is the command that shows a partly started Epic to the
// Operator that started it, "" when none would be let in. An Operator's view
// is scoped by the Epic's links: a personal agent's pane resolves its Hub;
// anyone else names the Hub (--hub), since the default Hub may be another
// one. An Epic opened with no Hub and no personal agent (noHub) is shown by
// its id alone; one whose link failed is shown to nobody.
func epicShowNext(session, hub string, linked, noHub, personal bool) string {
	show := "corex epic show " + session
	switch {
	case personal && linked, !personal && linked && hub == "", !personal && noHub:
		return show
	case !personal && linked:
		return show + " --hub " + shellWord(hub)
	}
	return ""
}

// shellWord is s as one POSIX shell word: as is when it holds only
// characters no shell treats specially, otherwise single-quoted.
func shellWord(s string) string {
	plain := s != "" && strings.IndexFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("/._-+,:@%=", r))
	}) < 0
	if plain {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// partialStart is a partial_start failure with its recovery: next is
// epicShowNext's, "" for none.
func partialStart(verb, session, opID, next, format string, a ...any) *fault.Error {
	return fault.New(fault.PartialStart, format, a...).With("session_id", session).WithHint(partialStartHint(verb, opID)).WithNext(next)
}
