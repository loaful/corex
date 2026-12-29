package app

import (
	"context"
	"fmt"
	"time"

	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// A reply to an entry of a Hub's inbox that raised an answerable intervention
// (a lead's question, a lead's flag) answers that intervention's occurrence.
// The answer claims the occurrence once: the first reply to ask claims it for
// its operation (store.InterventionClaim), and every later answer to the same
// occurrence — of another operation, or of another channel such as a card
// besides the pane — claims nothing and sends nothing, learning what became
// of the answer that claimed it (claimState).
//
// The claim is part of the Epic's state record (CommitEpicState): the single
// commit point, so two answers cannot both claim the occurrence, and a reply
// whose claim cannot be committed sends nothing.

// What became of the answer that claimed an occurrence (HubSendResult.Claim).
const (
	// claimSending: the occurrence is claimed and its reply is kept, and its
	// delivery to the lead is not confirmed.
	claimSending = "sending"
	// claimConfirmed: the lead has the reply.
	claimConfirmed = "confirmed"
	// claimUncertain: the reply's delivery was attempted and whether the
	// lead has it is not known.
	claimUncertain = "uncertain"
)

// Refusals of an answer whose claim it cannot make, and of a fenced reply
// whose fence no longer stands.
const (
	// reasonStaleSource: the entry is not the one the fence names: another
	// store numbers it now, or it raised no such intervention.
	reasonStaleSource = "stale_source"
	// reasonStoppedChanged: the Epic's stop is not the one the fence expected.
	reasonStoppedChanged = "stopped_changed"
	// reasonInterventionGone: the occurrence the reply answers holds no
	// intervention that waits for an answer.
	reasonInterventionGone = "intervention_resolved"
)

// answerableIntervention is the kind of intervention a reply to an entry of
// subject answers: a lead's question is answered, a lead's flag is disposed
// of in place. "" for a subject no reply resolves.
func answerableIntervention(subject string) string {
	kind, ok := interventionOfAttention(subject)
	if ok && (kind == store.InterventionLeadQuestion || kind == store.InterventionLeadFlag) {
		return kind
	}
	return ""
}

// answerIntervention is the intervention a reply to x answers: the occurrence
// of x's source (kind:source) when x is an attention row of an answerable
// kind, and "" when the reply answers no intervention (it is a message to
// the lead).
func answerIntervention(x store.HubInboxEntry) string {
	if x.Kind != store.InboxAttention {
		return ""
	}
	kind := answerableIntervention(x.Subject)
	if kind == "" {
		return ""
	}
	src, ok := rowSource(x)
	if !ok {
		return ""
	}
	return rowInterventionID(kind, src)
}

// claimAnswer claims the occurrence id of the Epic's state for the answer of
// the operation op: the first reply to ask claims it, and the claim stays
// with that operation (a retry of the same operation is its claim again).
// mine is whether the claim is this operation's; claim is the claim as it
// stands after the call. An occurrence resolved without a claim waits for no
// answer, and is refused.
func (e Env) claimAnswer(ctx context.Context, session, id, op string, at time.Time) (mine bool, claim store.InterventionClaim, err error) {
	at = at.UTC()
	if at.IsZero() {
		at = e.Now().UTC()
	}
	targets, err := e.hubTargets(session)
	if err != nil {
		return false, claim, err
	}
	st, err := e.Store.CommitEpicState(ctx, session, at, func(st *store.EpicState) error {
		mine = false
		it := st.Intervention(id)
		if it == nil {
			return refusal(fault.FailedPrecondition, reasonInterventionGone,
				"Epic %s holds no intervention %s to answer", session, id)
		}
		if c := it.Claim; c != nil {
			claim, mine = *c, c.Op == op
			return nil
		}
		if it.Status != store.InterventionOpen {
			return refusal(fault.Conflict, reasonInterventionGone,
				"the intervention %s of %s was resolved (%s): it waits for no answer", id, session, it.ResolvedReason)
		}
		claim = store.InterventionClaim{Op: op, At: at}
		c := claim
		it.Claim = &c
		mine = true
		st.Note(at, targets, store.Change{Kind: store.JournalUpsert, Event: "intervention_claimed", Updated: []string{id}})
		return nil
	})
	if err != nil {
		return false, store.InterventionClaim{}, err
	}
	// The claim is a change of the Epic (intervention_claimed): whatever
	// else its outbox holds goes out with it. A publish that fails leaves
	// the change pending for the next commit or sweep.
	if err := e.publishPending(ctx, st); err != nil {
		fmt.Fprintf(Diagnostics, "publish the claim of %s for %s: %v\n", id, session, err)
	}
	return mine, claim, nil
}

// claimState is what became of the answer the claim c names, read from the
// Hub inbox entry that reply was kept as and its delivery record: sending
// while it is not delivered for good, confirmed once the lead has it, and
// uncertain when a delivery was attempted and not reconciled. A claim whose
// reply was never kept is sending.
func (e Env) claimState(dir string, c store.InterventionClaim) string {
	if c.Op == "" {
		return claimSending
	}
	x, ok, err := e.Store.HubInboxByKey(dir, "operator:"+c.Op)
	if err != nil {
		return claimUncertain
	}
	if !ok {
		return claimSending
	}
	switch x.DeliveryState {
	case store.DeliveryDelivered:
		return claimConfirmed
	case store.DeliveryAttempted, store.DeliveryUncertain:
		return claimUncertain
	}
	return claimSending
}
