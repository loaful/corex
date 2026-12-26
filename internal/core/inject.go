package core

import (
	"github.com/loaful/corex/internal/detect"
)

// AgentState is the root record of the agent's OSC 7501 program status.
// StateAbsent means the terminal holds no root record (the agent has not
// reported, or the record was cleared).
type AgentState string

const (
	StateAbsent  AgentState = ""
	StateIdle    AgentState = "idle"
	StateWorking AgentState = "working"
	StateDone    AgentState = "done"
	StateBlocked AgentState = "blocked"
	StateError   AgentState = "error"
)

// AtRest reports whether the agent sits at its prompt: the only state in
// which a doorbell is typed. Claude ends a turn in done, Codex in idle.
func (s AgentState) AtRest() bool {
	return s == StateIdle || s == StateDone || s == StateError
}

// Progress is the marker amq wake reads from the injector's stderr.
type Progress string

const (
	Accepted Progress = "accepted"
	Deferred Progress = "deferred"
	Failed   Progress = "failed"
)

// Outcome is one injector result. Code is a stable machine reason.
type Outcome struct {
	Progress Progress `json:"progress"`
	Code     string   `json:"code,omitempty"`
	Note     string   `json:"note,omitempty"`
	// Why refines Code, Basis is what an accepted doorbell was accepted on,
	// and Seen is what the attempt saw. They explain an outcome (Cause) and
	// decide nothing.
	Why   Why         `json:"why,omitempty"`
	Basis AcceptBasis `json:"basis,omitempty"`
	Seen  *Seen       `json:"seen,omitempty"`
}

// Outcome codes that more than one site emits or matches. The values are
// wire format (who, the events stream, e2e JSON).
const (
	// CodeAgentWorking is the deferral of a doorbell to a ledger- or
	// supervisor-backed working agent, which its hooks tell about mail in-band.
	CodeAgentWorking = "agent_working"
	// CodeEpicStopped is the deferral of a doorbell to an agent of an Epic
	// its Operator stopped: its mail waits, by the Operator's own act, until
	// the lead is written to again, so it is never told as undelivered.
	CodeEpicStopped = "epic_stopped"
	// CodeWorkingUnconfirmed is the deferral of a doorbell when only an
	// unbacked external status reports working (no hook turn ledger or
	// supervisor backing it); unlike CodeAgentWorking it is subject to
	// watchdog StuckFor so a frozen OSC signal never defers silently forever.
	CodeWorkingUnconfirmed = "working_unconfirmed"
	// CodeBoxNotFound: no input box is on screen, so nothing can be typed.
	CodeBoxNotFound = "box_not_found"
	// CodeDraftInBox: the input box holds text someone else typed.
	CodeDraftInBox = "draft_in_box"
	// CodeBlockGone: the agent's Rex block no longer exists.
	CodeBlockGone = "block_gone"
	// CodeAgentGone: the adopted agent process exited.
	CodeAgentGone = "agent_gone"
	// CodeAgentBlocked: the agent waits on the user (a permission, a
	// question, its own countdown).
	CodeAgentBlocked = "agent_blocked"
	// CodeTrustScreen: a trust dialog is on screen.
	CodeTrustScreen = "trust_screen"
	// CodeAgentNotForeground: another process holds the agent's terminal.
	CodeAgentNotForeground = "agent_not_foreground"
	// CodeAgentStateUnknown: what the agent is doing cannot be told; Why says
	// what was missing.
	CodeAgentStateUnknown = "agent_state_unknown"
	// CodeNotSubmitted: the written doorbell is, or may be, still in the box.
	CodeNotSubmitted = "not_submitted"
	// CodeUnconfirmed: the doorbell was written and no turn was seen to start.
	CodeUnconfirmed = "unconfirmed"
	// CodeCleanupUnverified: the box was not seen to empty after an erase.
	CodeCleanupUnverified = "cleanup_unverified"
	// CodeRexError: a Rex call failed or timed out.
	CodeRexError = "rex_error"
	// CodeInjectLocked: the block's injector lock was not got in time.
	CodeInjectLocked = "inject_locked"
	// CodeLeaseMoved: the agent moved to another block meanwhile.
	CodeLeaseMoved = "lease_moved"
	// CodeNoRexClient: no client for the agent's Rex server.
	CodeNoRexClient = "no_rex_client"
	// CodeStateUnreadable and CodeStateUnwritable: corex's own state files.
	CodeStateUnreadable = "state_unreadable"
	CodeStateUnwritable = "state_unwritable"
	// CodeInboxUnreadable: the agent's inbox could not be read.
	CodeInboxUnreadable = "inbox_unreadable"
	// CodeReminderSettling: a held reminder's provenance is still being written.
	CodeReminderSettling = "reminder_settling"
)

// ExitCode follows amq's contract: only accepted exits 0. A deferred marker
// with exit 0 is classified "uncertain", which amq never retries.
func (o Outcome) ExitCode() int {
	if o.Progress == Accepted {
		return 0
	}
	return 1
}

// Binding is what the injector observes about the block it was told to wake.
type Binding struct {
	BlockGone     bool
	ForegroundPID int
	RecordPID     int
	// AgentGone: the adopted agent process is known to have exited. Known only
	// for a local server, where the pid can be probed.
	AgentGone bool
	// JobShown: the agent is a background session hosted by its harness's
	// supervisor, and the block's foreground (a terminal client) shows it.
	JobShown bool
	// LeftPane: the block's foreground is the agent's process, but its title
	// says it shows the harness's list of background sessions, or another
	// conversation: the agent's conversation was moved to the background and
	// is no longer here.
	LeftPane bool
}

// CheckBinding fails only when the agent is provably gone: its block no
// longer exists or its process exited. A different foreground process with
// the agent still alive (an editor or pager it opened) is transient and
// deferred, because a failed cohort is not retried until new mail arrives.
// A gone agent is gone before its pid is compared: the foreground may be
// another program that reuses it.
func CheckBinding(b Binding) (Outcome, bool) {
	switch {
	case b.BlockGone:
		return Outcome{Progress: Failed, Code: CodeBlockGone, Note: "the agent's Rex block no longer exists"}, false
	case b.LeftPane:
		return Outcome{Progress: Failed, Code: "agent_left_pane", Note: "the agent's conversation was moved to the background; its pane shows something else"}, false
	case b.AgentGone:
		return Outcome{Progress: Failed, Code: CodeAgentGone, Note: "the adopted agent process exited"}, false
	case b.RecordPID > 0 && b.ForegroundPID == b.RecordPID, b.JobShown:
		return Outcome{}, true
	}
	return Outcome{Progress: Deferred, Code: CodeAgentNotForeground, Note: "another process holds the agent's terminal"}, false
}

// DecideWrite says whether a doorbell may be typed now. Typing happens only
// when the agent is at its prompt (or reports no signal at all) and its input
// box is on screen and empty. A working agent is reached by its hooks instead.
func DecideWrite(act AgentActivity) (Outcome, bool) {
	switch a := act.(type) {
	case InTurn:
		if a.Backed {
			return Outcome{Progress: Deferred, Code: CodeAgentWorking, Note: "the agent is working; its hooks announce mail in-band"}, false
		}
		return Outcome{Progress: Deferred, Code: CodeWorkingUnconfirmed, Note: "external status reports working without a hook turn ledger"}, false
	case AwaitingUser:
		if a.Cause == AwaitTrust {
			return Outcome{Progress: Deferred, Code: CodeTrustScreen, Note: "a trust dialog is on screen"}, false
		}
		note := "the agent waits on the user"
		if a.Kind != "" {
			note += " (" + a.Kind + ")"
		}
		return Outcome{Progress: Deferred, Code: CodeAgentBlocked, Note: note}, false
	case AtPrompt:
		return decideWriteBox(a.Box)
	case Unknown:
		if a.Why == "no_signal" {
			return decideWriteBox(a.Box)
		}
		if a.Unrecognized != "" {
			return Outcome{Progress: Deferred, Code: CodeAgentStateUnknown, Why: WhyUnrecognisedStatus, Note: "unrecognised program status " + string(a.Unrecognized)}, false
		}
		return Outcome{Progress: Deferred, Code: CodeAgentStateUnknown, Why: Why(a.Why), Note: "agent activity unknown: " + a.Why}, false
	default:
		return Outcome{Progress: Deferred, Code: CodeAgentStateUnknown, Note: "agent activity unknown"}, false
	}
}

func decideWriteBox(box detect.Box) (Outcome, bool) {
	switch box {
	case detect.BoxEmpty:
		return Outcome{}, true
	case detect.BoxDraft:
		return Outcome{Progress: Deferred, Code: CodeDraftInBox, Note: "the input box holds unsent text"}, false
	default:
		return Outcome{Progress: Deferred, Code: CodeBoxNotFound, Note: "the input box is not on screen"}, false
	}
}

// Confirmation is what the injector observes before and after writing the
// doorbell. Submission is confirmed only by a causal post-write transition,
// never by a pre-existing frozen OSC working level.
type Confirmation struct {
	// Pre-write snapshot captured before typing the doorbell.
	PreTurnSeq    uint64
	PreOSCWorking bool
	PreOSCReports bool

	// Post-write transitions observed while polling.
	PostTurnSeq    uint64
	PostOSCWorking bool
	// EmptiedTwice: two consecutive polls after the write saw an empty box.
	EmptiedTwice bool

	Box detect.Box
	// OursInBox: the unsent text on screen is provably the doorbell we
	// wrote, so it may be erased.
	OursInBox bool
	// MayRemain: the unsent text on screen may still be the doorbell, laid
	// out where it cannot be told from an edit (detect's MayHoldDoorbell).
	// It holds off confirmation like OursInBox, but authorizes no erase.
	MayRemain bool
}

// Confirmed reports whether a causal post-write transition proves the doorbell
// was submitted: a new turn opened in the hook ledger, external status rose
// from non-working to working, or (when external status is absent or was
// already stuck working before the write) two consecutive polls saw an empty box.
// An observed still-pending doorbell in the input box disqualifies confirmation.
func (c Confirmation) Confirmed() bool {
	if c.Box == detect.BoxDraft && (c.OursInBox || c.MayRemain) {
		return false
	}
	return c.PostTurnSeq > c.PreTurnSeq ||
		(!c.PreOSCWorking && c.PostOSCWorking) ||
		((!c.PreOSCReports || c.PreOSCWorking) && c.EmptiedTwice)
}

// Cleanup is what the injector must do after an unconfirmed write.
type Cleanup int

const (
	NoCleanup Cleanup = iota
	// ClearOurText: erase the doorbell left in the box, so the next attempt
	// does not merge with it.
	ClearOurText
	// KeepPending: the doorbell may still be in the box but is not provably
	// ours: leave it, and keep the pending record of it.
	KeepPending
)

// DecideConfirm classifies a written doorbell. Text left in the box is only
// erased when it is provably ours; anything else might be the user's.
//
// An unconfirmed write is deferred, never failed: amq does not retry a
// failed cohort until new mail arrives, and an idle agent fires no hook, so
// a failure would strand the mail. A repeated doorbell costs one empty drain.
func DecideConfirm(c Confirmation) (Outcome, Cleanup) {
	switch {
	case c.Box == detect.BoxDraft && c.OursInBox:
		return Outcome{Progress: Deferred, Code: CodeNotSubmitted, Note: "the doorbell stayed in the input box; cleared for a retry"}, ClearOurText
	case c.Box == detect.BoxDraft && c.MayRemain:
		return Outcome{Progress: Deferred, Code: CodeNotSubmitted, Note: "the doorbell may still be in the input box, wrapped where it cannot be told from an edit; left untouched"}, KeepPending
	case c.PostTurnSeq > c.PreTurnSeq:
		return Outcome{Progress: Accepted, Basis: ByTurnLedger}, NoCleanup
	case !c.PreOSCWorking && c.PostOSCWorking:
		return Outcome{Progress: Accepted, Basis: ByStatusEdge}, NoCleanup
	case (!c.PreOSCReports || c.PreOSCWorking) && c.EmptiedTwice:
		// Without an external rising edge (no OSC status, or OSC already stuck
		// working before the write), two consecutive empty-box polls confirm
		// submission while ruling out a paste the harness has not drawn yet.
		note := "submitted; the agent reports no program status"
		if c.PreOSCWorking {
			note = "submitted; input box emptied while external status stayed working"
		}
		return Outcome{Progress: Accepted, Code: "box_emptied", Note: note, Basis: ByBoxEmptied}, NoCleanup
	case c.Box == detect.BoxDraft:
		return Outcome{Progress: Deferred, Code: CodeDraftInBox, Note: "someone typed into the box during delivery; left untouched"}, NoCleanup
	}
	return Outcome{Progress: Deferred, Code: CodeUnconfirmed, Note: "the doorbell was written but the agent did not report starting"}, NoCleanup
}
