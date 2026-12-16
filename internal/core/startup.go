package core

import (
	"fmt"

	"github.com/loaful/corex/internal/detect"
)

// StartupStatus is what became of an agent started in a block.
type StartupStatus string

const (
	// StartupAdopted: it has a mailbox and a waker, so mail is safe. Its first
	// prompt may be unread.
	StartupAdopted StartupStatus = "adopted"
	// StartupTrust: a trust or hook-approval dialog needs the user.
	StartupTrust StartupStatus = "trust_screen"
	// StartupBlocked: the agent waits on the user.
	StartupBlocked StartupStatus = "blocked"
	// StartupExited: the block is gone.
	StartupExited StartupStatus = "exited"
	// StartupTimeout: none of these was seen in time.
	StartupTimeout StartupStatus = "timeout"
)

// Startup is the observed outcome of starting an agent.
type Startup struct {
	Status StartupStatus `json:"status"`
	Handle Handle        `json:"handle,omitempty"`
	Note   string        `json:"note,omitempty"`
}

// StartupObservation is one look at a block an agent was started in.
type StartupObservation struct {
	Handle    Handle // of the block's live record, if any
	BlockGone bool
	Activity  AgentActivity // assessed activity before adoption, if observed
}

// StartupWatch folds the successive looks of one startup wait into its
// outcome. What the screen shows (a trust dialog, a self-denying countdown)
// and adoption or exit end the wait on the look that sees them. A blocked
// status with nothing on screen to back it is reported only when the next look
// reports it again with the same kind: an agent may report blocked for a
// moment while it starts (Antigravity's silent sign-in reports blocked (auth)
// for ~16ms), and two looks are a poll interval apart. A look that is not
// blocked, or blocked with another kind, starts over.
type StartupWatch struct {
	pending bool   // the previous look was a status-only blocker
	kind    string // its kind as reported; "" is a kind
}

// Look takes the wait's next look and says whether the startup has an outcome
// yet.
func (w *StartupWatch) Look(o StartupObservation) (Startup, bool) {
	switch {
	case o.Handle != "":
		return Startup{Status: StartupAdopted, Handle: o.Handle}, true
	case o.BlockGone:
		return Startup{Status: StartupExited, Note: "the block closed before the agent was adopted"}, true
	}
	awaiting, ok := o.Activity.(AwaitingUser)
	if !ok {
		w.pending = false
		return Startup{}, false
	}
	switch {
	case awaiting.Trust == detect.TrustHooks:
		return Startup{Status: StartupTrust, Note: "Codex stopped on \"Hooks need review\": the user must approve the hooks with /hooks in that pane (nobody approves them for the user); until then it runs none of corex's hooks and is never adopted. A summon without --harness passes over a Codex whose hooks are unapproved"}, true
	case awaiting.Trust != "":
		return Startup{Status: StartupTrust, Note: fmt.Sprintf("the user must answer %q in that pane", awaiting.TrustText)}, true
	case awaiting.Cause == AwaitStatus && !awaiting.SelfDenying && !(w.pending && w.kind == awaiting.Kind):
		w.pending, w.kind = true, awaiting.Kind
		return Startup{}, false
	}
	note := "the agent waits on the user"
	if awaiting.Kind != "" {
		note += " (" + awaiting.Kind + ")"
	}
	return Startup{Status: StartupBlocked, Note: note}, true
}

// StartupTimedOut is the outcome when nothing was decided in time.
func StartupTimedOut() Startup {
	return Startup{Status: StartupTimeout, Note: "no adoption finished: the agent is still starting, or its hooks were never approved (Codex: /hooks)"}
}
