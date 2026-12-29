package app

import (
	"fmt"
	"slices"
	"strings"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// The Hub's bell: whether a new entry of its inbox rings a personal agent of
// the Hub (Bell) or only stays in the inbox, read there with `hub inbox`,
// `/catchup`, and Her (Silent). hubBell decides it from the stored entry
// alone, so the immediate ring, a producer's retry, and every catch-up give
// the same answer; ringHub is its only caller. It takes no lock.

// bell is a Hub inbox entry's ring policy.
type bell int

const (
	bellSilent bell = iota
	bellRing
)

// hubBell is the ring policy of an entry of kind, subject, and amendState:
//
//   - every hand-back, and every attention row but guard_denied and
//     epic_stopped, rings (the refused command already returned its hint
//     in-band, and the agent's next move, a flare or a blocked hand-back,
//     rings; a stop is the Operator's own);
//   - an amendment rings while proposed; approved, void, and dropped stay
//     silent (the lead hears an approval as an Operator relay);
//   - a program's event (hub notify) rings: of no Epic, it has no owner, so
//     the desktop hears it (carryRing);
//   - a message to a project, and the answer to one, rings;
//   - the Operator's own messages (hub send, hub reply) stay silent.
//
// known is false for a kind, subject, or state it does not name (an older
// version's narrator or reply rows, a lead_flag_ of no AttentionReasons
// reason): those stay silent, and the caller reports them. What no field of
// the entry says (a proposal is a personal agent's own, the Epic is a
// client's) is ringSuppression's.
func hubBell(kind, subject, amendState string) (b bell, known bool) {
	switch kind {
	case store.InboxHandBack:
		return bellRing, true
	case store.InboxAttention:
		switch subject {
		case attentionWaiting, attentionLeadLeft, attentionStopThrash, attentionLeadStalled, attentionLeadError, attentionLeadLimit, attentionWatcherStopped, attentionStandsStill, attentionQuestion, attentionAnswer:
			return bellRing, true
		case attentionGuardDenied, attentionStopped:
			return bellSilent, true
		}
		if reason, ok := strings.CutPrefix(subject, attentionLeadFlagPfx); ok && slices.Contains(AttentionReasons, reason) {
			return bellRing, true
		}
	case store.InboxAmendment:
		switch amendState {
		case store.AmendProposed:
			return bellRing, true
		case store.AmendApproved, store.AmendVoid, store.AmendDropped:
			return bellSilent, true
		}
	case store.InboxNotice, store.InboxMessage:
		return bellRing, true
	case store.InboxOperator:
		return bellSilent, true
	}
	return bellSilent, false
}

// rings reports whether x, an entry of a Hub's inbox, rings a personal agent
// of the Hub: its kind's bell (hubBell), unless ringSuppression names why
// not. An entry of no kind the bell knows is
// reported, and stays silent.
func (e Env) rings(x store.HubInboxEntry) bool {
	b, known := hubBell(x.Kind, x.Subject, x.AmendState)
	if !known {
		fmt.Fprintf(Diagnostics, "inbox entry %d (%s %q) is of no kind the Hub's bell knows: it stays in the inbox, unrung\n", x.Seq, x.Kind, x.Subject)
	}
	return b == bellRing && e.ringSuppression(x) == ""
}

// ringSuppression is why x, whose kind rings, rings nobody (HubRing.Suppressed),
// "" when it does ring: it is a personal agent's own proposal, a word on the way
// that the project's Coordinator looks after (quietWord), or a hand-back
// or attention row of an Epic a client program opened, whose user hears it
// there. An amendment of such an Epic still rings, since no client approves one.
func (e Env) ringSuppression(x store.HubInboxEntry) string {
	if e.ownProposal(x) {
		return store.RingOwnProposal
	}
	if why := e.quietWord(x); why != "" {
		return why
	}
	if x.Kind != store.InboxHandBack && x.Kind != store.InboxAttention {
		return ""
	}
	_, driven, err := e.Store.EpicOrigin(x.Epic)
	if err != nil {
		fmt.Fprintf(Diagnostics, "inbox entry %d: what opened %s: %v; it rings\n", x.Seq, x.Epic, err)
		return ""
	}
	if driven {
		return store.RingClientDriven
	}
	return ""
}

// quietWord is why x, a reply to a task, rings nobody (RingProgress), "" when it
// rings: it is a word on the way (ReplyProgress), or an answer to a message that
// only informs (Informs), and the project the message was sent to has a Coordinator
// to look after it. The sender is rung by the settled answer to a task, by a
// question, and by a word that it cannot be done; and corex's own words (late,
// gone) ring too, which carry no Reply.
func (e Env) quietWord(x store.HubInboxEntry) string {
	if x.Kind != store.InboxMessage || x.InReplyTo == 0 || x.Reply != store.ReplyProgress && x.Reply != "" {
		return ""
	}
	got, ok, err := e.Store.HubInboxBySeq(x.HubKey.Dir(), x.InReplyTo)
	if err != nil {
		fmt.Fprintf(Diagnostics, "inbox entry %d: the message it answers: %v; it rings\n", x.Seq, err)
		return ""
	}
	if !ok || got.Project == "" || x.Reply == "" && !got.Informs {
		return ""
	}
	there, err := e.coordinatorThere(core.Project{Hub: x.HubKey.Dir(), Name: got.Project}, got.Seq)
	if err != nil {
		fmt.Fprintf(Diagnostics, "inbox entry %d: whether a Coordinator looks after %s: %v; it rings\n", x.Seq, got.Project, err)
		return ""
	}
	if !there {
		return ""
	}
	return store.RingProgress
}

// ownProposal reports whether x, an amendment's proposed entry, records a
// proposal a personal agent made: it rings nobody in the Hub. Any attended
// personal agent may approve it (approver), the proposer finishes it in its
// own pane, and Her pushes every proposal itself; a sibling pane woken for it
// has no job. It reads the sealed proposal, which is stored before its entry
// (propose), and never the caller, so a retry from anywhere answers the same.
// A proposal it cannot read, or whose digest does not verify, is never taken
// for a personal agent's: it rings, and is reported.
func (e Env) ownProposal(x store.HubInboxEntry) bool {
	if x.Kind != store.InboxAmendment || x.AmendState != store.AmendProposed {
		return false
	}
	a, ok, err := e.Store.Amendment(x.Epic, x.HubKey.Dir(), x.AmendID)
	switch {
	case err != nil:
		fmt.Fprintf(Diagnostics, "inbox entry %d: who proposed %s: %v; it rings\n", x.Seq, x.AmendID, err)
		return false
	case !ok:
		fmt.Fprintf(Diagnostics, "inbox entry %d: the proposal %s of %s is not stored; it rings\n", x.Seq, x.AmendID, x.Epic)
		return false
	case a.AmID != x.AmendID || a.SessionID != x.Epic || a.ProposalSHA256 == "" || a.ProposalSHA256 != a.Digest():
		fmt.Fprintf(Diagnostics, "inbox entry %d: the proposal %s of %s does not verify; it rings\n", x.Seq, x.AmendID, x.Epic)
		return false
	}
	return a.ProposedRole == core.GrantRolePersonal
}
