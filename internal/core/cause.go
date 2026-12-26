package core

import (
	"fmt"
	"strings"
	"time"

	"github.com/loaful/corex/internal/detect"
)

// Why mail is stuck. A report code (ReportUndelivered, ...) names the kind of
// alert; the Cause beside it says why the doorbells did not get through, or
// that corex does not know. It is built from the injector's own record of
// each attempt, so telling it costs no further look at the pane, and it holds
// fixed words, codes, times and process ids only: never an Outcome's Note
// (a failed Rex call quotes its arguments there), a status message, or
// anything read off the screen.

// Why refines CodeAgentStateUnknown, which defers for unrelated reasons.
type Why string

const (
	// WhyStaleQuiet: a hook opened a turn that has been silent past the
	// harness's MaxQuiet.
	WhyStaleQuiet Why = "stale_quiet"
	// WhyUnrecognisedStatus: the program status is none corex knows.
	WhyUnrecognisedStatus Why = "unrecognised_status"
	// WhyStatusGone: the program status vanished right before the write.
	WhyStatusGone Why = "status_gone"
)

// AcceptBasis is what an accepted doorbell was accepted on.
type AcceptBasis string

const (
	// ByTurnLedger: the agent's hooks opened a new turn after the write.
	ByTurnLedger AcceptBasis = "turn_ledger"
	// ByStatusEdge: the program status rose to working after the write.
	ByStatusEdge AcceptBasis = "status_edge"
	// ByBoxEmptied: only the input box emptied; no turn was seen to start.
	ByBoxEmptied AcceptBasis = "box_emptied"
	// ByNothingUnread: nothing was typed, for no unread mail called for it.
	ByNothingUnread AcceptBasis = "nothing_unread"
)

// Delivered reports whether an acceptance on b may be worded as delivered:
// only when a turn or status edge followed the doorbell. An acceptance that
// recorded no basis may not.
func (b AcceptBasis) Delivered() bool { return b == ByTurnLedger || b == ByStatusEdge }

func (b AcceptBasis) words() string {
	switch b {
	case ByTurnLedger:
		return "its hooks then opened a turn"
	case ByStatusEdge:
		return "its status then rose to working"
	case ByBoxEmptied:
		return "only its input box emptied, which does not show that the agent took it"
	case ByNothingUnread:
		return "nothing was typed, because no unread mail called for a doorbell"
	}
	return "what confirmed it was not recorded"
}

// ScreenKind is what kind of screen an attempt saw.
type ScreenKind string

const (
	ScreenNotRead    ScreenKind = "not_read"
	ScreenTrust      ScreenKind = "trust_dialog"
	ScreenPermission ScreenKind = "permission_countdown"
	ScreenEmptyBox   ScreenKind = "empty_box"
	ScreenDraft      ScreenKind = "draft"
	// ScreenNoBox: no input box, and no dialog the harness's profile knows.
	ScreenNoBox ScreenKind = "no_box"
)

func (k ScreenKind) words() string {
	switch k {
	case ScreenTrust:
		return "a trust dialog"
	case ScreenPermission:
		return "a permission dialog counting down"
	case ScreenEmptyBox:
		return "an empty input box"
	case ScreenDraft:
		return "an input box holding unsent text"
	case ScreenNoBox:
		return "no input box and no dialog corex recognises"
	}
	return ""
}

func screenKind(v detect.Verdict) ScreenKind {
	switch {
	case !v.Screen:
		return ScreenNotRead
	case v.Dialog.Kind == detect.DialogTrust:
		return ScreenTrust
	case v.Dialog.Kind == detect.DialogPermissionCountdown:
		return ScreenPermission
	case v.Box == detect.BoxEmpty:
		return ScreenEmptyBox
	case v.Box == detect.BoxDraft:
		return ScreenDraft
	}
	return ScreenNoBox
}

// statusUnrecognised stands for a program status corex does not know: the
// program chose that text, so it is not repeated.
const statusUnrecognised = "unrecognised"

// Seen is what a doorbell attempt saw of the agent before it decided.
type Seen struct {
	// Status is the agent's reported state, "" for none.
	Status string       `json:"status,omitempty"`
	Source SignalSource `json:"status_source,omitempty"`
	// StatusPID is the process that owns the status record, 0 when Rex named
	// none; AgentPID is the adopted agent's. They are recorded, not judged:
	// a wrapper or a background task may own the record of a live agent.
	StatusPID int        `json:"status_pid,omitempty"`
	AgentPID  int        `json:"agent_pid,omitempty"`
	Screen    ScreenKind `json:"screen"`
	// Rule is the detect rule that decided the look.
	Rule string `json:"rule,omitempty"`
}

// SeenOf is the record of one look at the agent running as agentPID.
func SeenOf(sig ExternalSignal, v detect.Verdict, agentPID int) *Seen {
	s := &Seen{AgentPID: agentPID, Screen: screenKind(v), Rule: v.RuleID}
	if !sig.Present() {
		return s
	}
	s.Status, s.Source, s.StatusPID = statusUnrecognised, sig.Source, sig.OwnerPID
	switch sig.State {
	case StateIdle, StateWorking, StateDone, StateBlocked, StateError:
		s.Status = string(sig.State)
	}
	return s
}

func (s Seen) words() string {
	status := "it reported no status"
	switch {
	case s.Status == "":
	case s.Source == SignalSupervisor:
		status = "Claude Code's supervisor reported it " + s.Status
	default:
		status = "its status was " + s.Status
		switch s.StatusPID {
		case 0:
			status += ", from a process Rex did not name"
		case s.AgentPID:
			status += fmt.Sprintf(", from its own process (pid %d)", s.StatusPID)
		default:
			status += fmt.Sprintf(", from process %d, not its own (pid %d)", s.StatusPID, s.AgentPID)
		}
	}
	if s.Screen == ScreenNotRead {
		return status + "; its screen was not read"
	}
	screen := "; its screen showed " + s.Screen.words()
	if s.Rule != "" {
		screen += " (rule " + s.Rule + ")"
	}
	return status + screen
}

// Reason is one stable reason a doorbell did not ring.
type Reason struct {
	Code string `json:"code"`
	Why  Why    `json:"why,omitempty"`
}

// reasonWords says each reason in plain words. A reason missing here is told
// as unknown; TestEveryDeferralIsExplainedInItsAlert holds it to the codes
// the injector can emit.
var reasonWords = map[Reason]string{
	{Code: CodeAgentWorking}:                                  "The agent was working; its own hooks tell it of mail during a turn.",
	{Code: CodeEpicStopped}:                                   "The user had stopped the Epic; its agents' mail waits until its lead is written to again.",
	{Code: CodeWorkingUnconfirmed}:                            "Its status says it is working, but no hook record shows a turn, so corex cannot tell a real turn from a status left behind.",
	{Code: CodeBoxNotFound}:                                   "No input box was on its screen, so nothing could be typed.",
	{Code: CodeDraftInBox}:                                    "Its input box holds unsent text that is not corex's, and corex never types over it.",
	{Code: CodeAgentBlocked}:                                  "The agent waits for the user to answer a prompt.",
	{Code: CodeTrustScreen}:                                   "A trust dialog waits for the user.",
	{Code: CodeAgentNotForeground}:                            "Another program held the agent's terminal.",
	{Code: CodeAgentStateUnknown, Why: WhyStaleQuiet}:         "Its hooks opened a turn and then went silent for longer than corex trusts a turn to run, with no sign that it ended.",
	{Code: CodeAgentStateUnknown, Why: WhyUnrecognisedStatus}: "It reports a program status corex does not recognise.",
	{Code: CodeAgentStateUnknown, Why: WhyStatusGone}:         "Its program status disappeared right before the doorbell was typed, so a new turn could not be ruled out.",
	{Code: CodeNotSubmitted}:                                  "The doorbell was typed, but it stayed, or may have stayed, in the input box, so it was not submitted.",
	{Code: CodeUnconfirmed}:                                   "The doorbell was typed, but no turn was seen to start.",
	{Code: CodeCleanupUnverified}:                             "A doorbell left in the input box was erased, but the box was not seen to empty.",
	{Code: CodeRexError}:                                      "A call to Rex failed or timed out, so the pane could not be read or typed into.",
	{Code: CodeInjectLocked}:                                  "Another corex process held the lock on the agent's pane.",
	{Code: CodeLeaseMoved}:                                    "The agent moved to another pane while its doorbell waited.",
	{Code: CodeNoRexClient}:                                   "corex could not set up a client for the agent's Rex server.",
	{Code: CodeStateUnreadable}:                               "corex could not read its own record of the agent.",
	{Code: CodeStateUnwritable}:                               "corex could not write its own record of the doorbell.",
	{Code: CodeInboxUnreadable}:                               "corex could not read the agent's inbox.",
	{Code: CodeReminderSettling}:                              "A reminder in its inbox was still being recorded by the corex that sent it.",
	{Code: CodeDoorbellTooWide}:                               "corex's install path is too long for a one-line doorbell, so none can be typed on this install.",
	{Code: CodeInvalidDoorbell}:                               "corex's install path holds characters that cannot be typed, so no doorbell can be typed on this install.",
}

func (r Reason) name() string {
	if r.Why == "" {
		return r.Code
	}
	return r.Code + " (" + string(r.Why) + ")"
}

func (r Reason) words() string {
	if w, ok := reasonWords[r]; ok {
		return w
	}
	return "The cause is unknown: corex recorded this code with no explanation."
}

// Acceptance is an accepted doorbell: when, and on what basis ("" when the
// record names none).
type Acceptance struct {
	At    time.Time   `json:"at"`
	Basis AcceptBasis `json:"basis,omitempty"`
}

// Cause is why an agent's mail is stuck.
type Cause struct {
	// Reasons are the distinct reasons its doorbells did not ring, latest
	// first; none when no doorbell is on record or the last was accepted.
	Reasons []Reason `json:"reasons,omitempty"`
	// Known: corex can explain every one of Reasons.
	Known bool `json:"known"`
	// LastTried is when the last doorbell was tried, and Seen what it saw;
	// Seen is nil when it ended before it looked at the pane.
	LastTried time.Time `json:"last_tried,omitzero"`
	Seen      *Seen     `json:"seen,omitempty"`
	// Accepted is the latest accepted doorbell on record, if any.
	Accepted *Acceptance `json:"last_accepted,omitempty"`
}

// CauseOf explains a run of doorbells that began at since (Stuck's), from
// history, oldest first. The last attempt always counts.
func CauseOf(history []Attempt, since time.Time) Cause {
	var c Cause
	last := len(history) - 1
	if last < 0 {
		return c
	}
	c.LastTried, c.Seen = history[last].At, history[last].Seen
	told := map[Reason]bool{}
	for i := last; i >= 0; i-- {
		a := history[i]
		if a.Progress == Accepted {
			c.Accepted = &Acceptance{At: a.At, Basis: a.Basis}
			break
		}
		r := Reason{Code: a.Code, Why: a.Why}
		if (i == last || !a.At.Before(since)) && !told[r] {
			told[r] = true
			c.Reasons = append(c.Reasons, r)
		}
	}
	c.Known = len(c.Reasons) > 0
	for _, r := range c.Reasons {
		if _, ok := reasonWords[r]; !ok {
			c.Known = false
		}
	}
	return c
}

// Codes names the reasons' codes, for a sentence; "unknown" when there is
// none.
func (c Cause) Codes() string {
	var codes []string
	told := map[string]bool{}
	for _, r := range c.Reasons {
		if !told[r.Code] {
			told[r.Code] = true
			codes = append(codes, r.Code)
		}
	}
	if len(codes) == 0 {
		return "unknown"
	}
	return strings.Join(codes, ", ")
}

// Sentence is the cause in one line, for a desktop notification.
func (c Cause) Sentence() string {
	switch {
	case len(c.Reasons) == 0 && c.Accepted != nil:
		return "No doorbell is failing now: the last one was accepted, and " + c.Accepted.Basis.words() + "."
	case len(c.Reasons) == 0:
		return "The cause is unknown: no doorbell is on record."
	case len(c.Reasons) == 1:
		return c.Reasons[0].words()
	}
	said := make([]string, len(c.Reasons))
	for i, r := range c.Reasons {
		said[i] = r.name() + ": " + r.words()
	}
	return "Doorbells failed for different reasons. " + strings.Join(said, " ")
}

// lines are the cause as a report's paragraph.
func (c Cause) lines(now time.Time) string {
	var b strings.Builder
	switch {
	case len(c.Reasons) == 1:
		fmt.Fprintf(&b, "Cause: %s. %s\n", c.Reasons[0].name(), c.Reasons[0].words())
	case len(c.Reasons) > 1:
		b.WriteString("Cause: doorbells failed for different reasons, latest first.\n")
		for _, r := range c.Reasons {
			fmt.Fprintf(&b, "  - %s. %s\n", r.name(), r.words())
		}
	default:
		fmt.Fprintf(&b, "Cause: %s\n", c.Sentence())
	}
	if len(c.Reasons) > 0 {
		if c.Seen != nil {
			fmt.Fprintf(&b, "At the last doorbell (%s ago): %s.\n", Ago(now.Sub(c.LastTried)), c.Seen.words())
		} else {
			fmt.Fprintf(&b, "At the last doorbell (%s ago): no look at the pane was recorded.\n", Ago(now.Sub(c.LastTried)))
		}
		if c.Accepted != nil {
			fmt.Fprintf(&b, "Last accepted doorbell: %s ago; %s.\n", Ago(now.Sub(c.Accepted.At)), c.Accepted.Basis.words())
		} else {
			b.WriteString("Last accepted doorbell: none on record.\n")
		}
	}
	return b.String()
}

// EpisodeEnd reports whether a stuck episode is over, and why: no mail is
// left unread, or the last doorbell of history was accepted. Only a turn or
// status edge is worded as a delivery.
func EpisodeEnd(unread int, history []Attempt) (why string, over bool) {
	if unread == 0 {
		return "no mail is left unread", true
	}
	if len(history) == 0 || history[len(history)-1].Progress != Accepted {
		return "", false
	}
	switch basis := history[len(history)-1].Basis; {
	case basis.Delivered():
		return "mail delivered (" + string(basis) + ")", true
	case basis == "":
		return "doorbell accepted (basis not recorded), delivery not confirmed", true
	default:
		return "doorbell accepted (" + string(basis) + "), delivery not confirmed", true
	}
}
