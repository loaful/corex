package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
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
	// reasonStoreUnsettled: a preview of a fenced reply to an inbox whose
	// store has never been settled: the generation the fence names cannot be
	// verified, and a preview settles none.
	reasonStoreUnsettled = "store_unsettled"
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

// replyRequest is a reply as the request its operation is bound to: the
// Epic, the entry it names, the body as sent, and — for an answer to a lead's
// question or flag — the occurrence, the entry's source as selected, and the
// fence it came with. Two replies of one operation are the same request
// exactly when these are the same: a replay is compared whole, and another
// request under a used operation is refused (op_id_reused), never served from
// its receipt or its claim.
type replyRequest struct {
	Hub          string
	Epic         string
	Body         string
	InReplyTo    int64
	Intervention string
	StoreID      string
	Seq          int64
	Fenced       bool
	Stopped      *bool
}

// answer is the request as its reply's row records it (HubInboxAnswer), nil
// when the reply answers no occurrence.
func (q replyRequest) answer() *store.HubInboxAnswer {
	if q.Intervention == "" {
		return nil
	}
	return &store.HubInboxAnswer{Intervention: q.Intervention, StoreID: q.StoreID, Seq: q.Seq, Fenced: q.Fenced, Stopped: q.Stopped}
}

// digest is the request's identity, as the claim keeps it (InterventionClaim
// Request) and an operation is bound to.
func (q replyRequest) digest() string {
	b, _ := json.Marshal(struct {
		Hub          string `json:"hub,omitempty"`
		Epic         string `json:"epic"`
		Body         string `json:"body"`
		InReplyTo    int64  `json:"in_reply_to"`
		Intervention string `json:"intervention,omitempty"`
		StoreID      string `json:"store_id,omitempty"`
		Seq          int64  `json:"seq,omitempty"`
		Fenced       bool   `json:"fenced,omitempty"`
		Stopped      *bool  `json:"expected_stopped,omitempty"`
	}{q.Hub, q.Epic, q.Body, q.InReplyTo, q.Intervention, q.StoreID, q.Seq, q.Fenced, q.Stopped})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// sameReply reports whether x, a reply kept under the operation of the
// request q, is the receipt of q: the same Epic, body, entry, and — when q
// answers an occurrence — the same occurrence, source, and fence. A reply
// kept before answers were recorded on the row (Answer nil) can be compared
// on the entry it names alone.
func sameReply(x store.HubInboxEntry, q replyRequest) bool {
	if x.Epic != q.Epic || x.Body != q.Body || x.InReplyTo != q.InReplyTo {
		return false
	}
	want := q.answer()
	if want == nil {
		return x.Answer == nil
	}
	if x.Answer == nil {
		return x.InReplyTo == want.Seq
	}
	return x.Answer.Intervention == want.Intervention && x.Answer.StoreID == want.StoreID &&
		x.Answer.Seq == want.Seq && x.Answer.Fenced == want.Fenced && sameStopped(x.Answer.Stopped, want.Stopped)
}

func sameStopped(a, b *bool) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// answerOperation is the operation an answer to the occurrence id is named
// by when the caller gave no --op-id: the answer to one occurrence is one
// operation, so a retry of the same answer is the same operation and finds
// its claim and its reply row, and a send that proved undelivered can be sent
// again by running the same command again.
func answerOperation(id string) string {
	sum := sha256.Sum256([]byte("corex answer " + id))
	return "answer-" + hex.EncodeToString(sum[:12])
}

// claimAnswer claims the occurrence id of the Epic's state for the operation
// op, presenting the request q: the first reply to ask claims it, and the
// claim stays with that operation and that request — a retry of the same
// request is its claim again (mine), another operation's reply to it claims
// nothing (claim is the claim that stands, the caller says what became of
// it), and the same operation with another request is refused. An occurrence
// resolved without a claim waits for no answer, and is refused.
func (e Env) claimAnswer(ctx context.Context, session, id, op string, q replyRequest, at time.Time) (mine bool, claim store.InterventionClaim, err error) {
	at = at.UTC()
	if at.IsZero() {
		at = e.Now().UTC()
	}
	targets, err := e.hubTargets(session)
	if err != nil {
		return false, claim, err
	}
	request := q.digest()
	st, err := e.Store.CommitEpicState(ctx, session, at, func(st *store.EpicState) error {
		mine = false
		it := st.Intervention(id)
		if it == nil {
			return refusal(fault.FailedPrecondition, reasonInterventionGone,
				"Epic %s holds no intervention %s to answer", session, id)
		}
		if c := it.Claim; c != nil {
			if c.Op == op {
				if c.Request != "" && c.Request != request {
					return refusal(fault.Conflict, "op_id_reused",
						"the operation %q already claimed the answer to %s for another request", op, id).
						With("intervention", id)
				}
				claim, mine = *c, true
				return nil
			}
			// Another operation's claim: one whose accepted stop no longer
			// backs it, and of which no delivery was attempted, is durably
			// invalidated. It is retired here — keeping its refusal with it —
			// and this operation's claim takes the occurrence. An attempted
			// or uncertain claim, or one whose stop still stands, stays the
			// other operation's.
			stale, serr := e.staleClaim(session, *c)
			if serr != nil {
				return serr
			}
			if !stale {
				claim, mine = *c, false
				return nil
			}
			retireOperation(it, *c, at)
			st.Note(at, targets, store.Change{Kind: store.JournalUpsert, Event: "intervention_released", Updated: []string{id}})
		}
		if it.Status != store.InterventionOpen {
			return refusal(fault.Conflict, reasonInterventionGone,
				"the intervention %s of %s was resolved (%s): it waits for no answer", id, session, it.ResolvedReason)
		}
		// The stop this answer's send is about to end is named on the claim
		// before it is ended: a send that dies after ending it leaves the
		// claim naming the stop it ended, so its retry can tell that stop
		// from one set later. A fenced reply that expects its Epic stopped
		// takes its claim only while that stop still stands: a stop cleared
		// since the fence was accepted leaves nothing claimed here, and the
		// question waits for an answer again.
		stop, stands, serr := e.Store.EpicStop(session)
		if serr != nil {
			return serr
		}
		if q.Fenced && q.Stopped != nil && *q.Stopped && !stands {
			return refusal(fault.Conflict, reasonStoppedChanged,
				"Epic %s is no longer stopped, and this reply expected it stopped: what it answered has changed since", session).
				With("stopped", false)
		}
		claim = store.InterventionClaim{Op: op, Hub: q.Hub, Request: request, At: at}
		if stands {
			ended := stop
			claim.EndedStop = &ended
		}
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

// releaseClaim releases the claim of occurrence id that the operation op
// made for the request request, when the reply it was made for is refused as
// stale before any delivery was attempted: the occurrence waits for an
// answer again, so a reply of another operation, freshly fenced, may claim
// it. A claim whose reply row was attempted or delivered is never released,
// and the refused operation keeps its binding to the request (its row, when
// one was kept, and the fence it was asked under, which still refuses it).
func (e Env) releaseClaim(ctx context.Context, hubDir, session, id, op, request string) error {
	x, has, err := e.Store.HubInboxByKey(hubDir, "operator:"+op)
	if err != nil {
		return err
	}
	if has && x.DeliveryState != store.DeliveryNone && x.DeliveryState != store.DeliveryPending {
		// An attempt was made and its outcome is recorded: the claim stays
		// the operation's.
		return nil
	}
	at := e.Now().UTC()
	targets, err := e.hubTargets(session)
	if err != nil {
		return err
	}
	st, err := e.Store.CommitEpicState(ctx, session, at, func(st *store.EpicState) error {
		it := st.Intervention(id)
		if it == nil || it.Claim == nil || it.Claim.Op != op || it.Claim.Request != request {
			return nil
		}
		// The operation is retired from the occurrence for good: the refusal
		// it met is kept with it, so it stays refused even if a stop stands
		// again, and another operation may claim the occurrence.
		retireOperation(it, *it.Claim, at)
		st.Note(at, targets, store.Change{Kind: store.JournalUpsert, Event: "intervention_released", Updated: []string{id}})
		return nil
	})
	if err != nil {
		return err
	}
	if err := e.publishPending(ctx, st); err != nil {
		fmt.Fprintf(Diagnostics, "publish the release of %s for %s: %v\n", id, session, err)
	}
	return nil
}

// retireOperation moves the claim c of it to Retired: the occurrence is free
// for another operation's answer, and the retired operation's refusal is kept
// with it for good.
func retireOperation(it *store.Intervention, c store.InterventionClaim, at time.Time) {
	it.Claim = nil
	if !slices.ContainsFunc(it.Retired, func(r store.InterventionRetired) bool {
		return r.Op == c.Op && r.Hub == c.Hub && r.Request == c.Request
	}) {
		it.Retired = append(it.Retired, store.InterventionRetired{Op: c.Op, Hub: c.Hub, Request: c.Request, At: at})
	}
}

// staleClaim reports whether c, the claim of an occurrence by some
// operation, is durably invalidated: the stop its fence accepted does not
// stand (and what cleared it was not this operation itself), so the reply it
// was taken for can only be refused as stale; and the operation's reply has
// no delivery attempt recorded (no row, or one still pending). An attempted,
// uncertain, or delivered reply keeps its claim, and so does one whose stop
// still stands (a send in flight, or one that failed and put the stop back).
func (e Env) staleClaim(session string, c store.InterventionClaim) (bool, error) {
	if c.EndedStop == nil {
		return false, nil
	}
	st, stands, err := e.Store.EpicStop(session)
	if err != nil {
		return false, err
	}
	if stands {
		if st.Same(*c.EndedStop) {
			return false, nil
		}
	} else {
		end, has, err := e.Store.EpicStopEnd(session)
		if err != nil {
			return false, err
		}
		if has && end.Stop.Same(*c.EndedStop) && end.Cleared.Op == c.Op && end.Cleared.Hub == c.Hub && end.Cleared.Agent == "" {
			return false, nil
		}
	}
	// Read-only: the claim is decided under the Epic's state lock, and this
	// read takes no lock and writes nothing.
	x, has, err := e.Store.ReadOnly().HubInboxByKey(c.Hub, "operator:"+c.Op)
	if err != nil {
		return false, err
	}
	if has && x.DeliveryState != store.DeliveryNone && x.DeliveryState != store.DeliveryPending {
		return false, nil
	}
	return true, nil
}

// checkRetiredReply refuses a reply of an operation that was retired for the
// occurrence it answers: the very request that was refused as stale before
// anything was delivered is refused the same way for good, whatever stop
// stands now, and the operation under another request is refused as taken.
func (e Env) checkRetiredReply(session, id, op, hubDir, request string) error {
	if id == "" || op == "" {
		return nil
	}
	st, ok, err := e.Store.EpicStateOf(session)
	if err != nil || !ok {
		return err
	}
	it := st.Intervention(id)
	if it == nil {
		return nil
	}
	for _, r := range it.Retired {
		if r.Op != op || r.Hub != hubDir {
			continue
		}
		if r.Request == "" || r.Request == request {
			_, stands, err := e.Store.EpicStop(session)
			if err != nil {
				return err
			}
			return refusal(fault.Conflict, reasonStoppedChanged,
				"the reply of operation %q to %s was refused as stale before anything was delivered, and it stays refused", op, id).
				With("stopped", stands)
		}
		return refusal(fault.Conflict, "op_id_reused",
			"the operation %q of this Hub's inbox is retired from answering %s for another request", op, id).
			With("intervention", id)
	}
	return nil
}

// checkClaimBinding refuses the operation of the Hub hubDir when its claim,
// or its retirement from an occurrence, binds it in that Hub. An operation is
// one request in one Hub's operator namespace — the same scope as the inbox
// key operator:<op> that every operator send of it writes under — so an
// operation whose claim is recorded is bound to that request there, whichever
// kind of send asks: another answer, on this occurrence or another, or a
// plain message. An operation retired from an occurrence stays bound too: the
// very request it was retired with keeps its stale refusal for good, whatever
// stop stands now, and another request under its name is refused as taken.
func (e Env) checkClaimBinding(hubDir, op string, q replyRequest) error {
	if op == "" {
		return nil
	}
	states, err := e.Store.EpicStates()
	if err != nil {
		return err
	}
	request := q.digest()
	for _, st := range states {
		for _, it := range st.Interventions {
			if c := it.Claim; c != nil && c.Op == op && c.Hub == hubDir {
				if c.Request == "" || c.Request == request {
					return nil
				}
				return refusal(fault.Conflict, "op_id_reused",
					"the operation %q of this Hub's inbox already holds the answer to %s, another request than this one", op, it.ID).
					With("intervention", it.ID)
			}
			for _, r := range it.Retired {
				if r.Op != op || r.Hub != hubDir {
					continue
				}
				if r.Request != "" && r.Request != request {
					return refusal(fault.Conflict, "op_id_reused",
						"the operation %q of this Hub's inbox is retired from answering %s for another request than this one", op, it.ID).
						With("intervention", it.ID)
				}
				_, stands, serr := e.Store.EpicStop(st.SessionID)
				if serr != nil {
					return serr
				}
				return refusal(fault.Conflict, reasonStoppedChanged,
					"the reply of operation %q to %s was refused as stale before anything was delivered, and it stays refused", op, it.ID).
					With("stopped", stands)
			}
		}
	}
	return nil
}

// replyEndedStop is the stop this reply's own earlier send ended, as its
// claim records it: nil when the occurrence has no claim, or its claim is not
// this operation's in this Hub's namespace.
func (e Env) replyEndedStop(session, id, op, hubDir string) (*store.EpicStop, error) {
	if id == "" || op == "" {
		return nil, nil
	}
	st, ok, err := e.Store.EpicStateOf(session)
	if err != nil || !ok {
		return nil, err
	}
	it := st.Intervention(id)
	if it == nil || it.Claim == nil || it.Claim.Op != op || it.Claim.Hub != hubDir {
		return nil, nil
	}
	return it.Claim.EndedStop, nil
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
