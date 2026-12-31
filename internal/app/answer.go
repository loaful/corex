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
// The answer is one record of the occurrence's intervention
// (store.InterventionAnswer): the first reply admitted takes it for its
// operation, together with the fence the reply came with — what it expects of
// the Epic's stop (store.AnswerFence) — and every later answer to the same
// occurrence, of another operation or of another channel such as a card
// besides the pane, takes nothing and sends nothing, learning what became of
// the answer that holds it (claimState).
//
// Everything a reply's answer is decided by is decided in one place, from
// the occurrence's record and the Epic's stop: whether the operation is
// bound, whether another operation's answer holds it, whether the fence
// still stands, and — a fence that no longer stands and nothing attempted —
// the refusal recorded for good (store.InterventionRefusal) and the stale
// answer retired so the occurrence waits for another operation's answer. The
// decision is taken in one commit of the Epic's state (CommitEpicState) under
// the Epic's stop lock, so two answers cannot both take the occurrence, and a
// reply whose answer cannot be committed sends nothing. A preview reads the
// same decision and writes nothing.

// What became of the answer that holds an occurrence (HubSendResult.Claim).
const (
	// claimSending: the occurrence is held and its reply is kept, and its
	// delivery to the lead is not confirmed.
	claimSending = "sending"
	// claimConfirmed: the lead has the reply.
	claimConfirmed = "confirmed"
	// claimUncertain: the reply's delivery was attempted and whether the
	// lead has it is not known.
	claimUncertain = "uncertain"
)

// Refusals of an answer whose fence no longer stands, of an answer to an
// occurrence no longer open, and of a fenced reply whose entry is not the one
// the fence names.
const (
	// reasonStaleSource: the entry is not the one the fence names: another
	// store numbers it now, or it raised no such intervention.
	reasonStaleSource = "stale_source"
	// reasonStoppedChanged: the Epic's stop is not what the fence expected.
	reasonStoppedChanged = "stopped_changed"
	// reasonInterventionGone: the occurrence the reply answers is resolved
	// and waits for no answer.
	reasonInterventionGone = "intervention_resolved"
	// reasonStoreUnsettled: a preview of a fenced reply to an inbox whose
	// store has never been settled: the generation the fence names cannot
	// be verified, and a preview settles none.
	reasonStoreUnsettled = "store_unsettled"
)

// The journal events a reply's decision records: its answer taken, a stale
// answer retired, a stale refusal kept.
const (
	eventAnswerClaimed  = "intervention_claimed"
	eventAnswerReleased = "intervention_released"
	eventAnswerRefused  = "intervention_refused"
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
// its receipt or its answer.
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

// digest is the request's identity, as the answer record keeps it
// (InterventionAnswer.Request) and an operation is bound to.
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
// its answer record and its reply row, and a send that proved undelivered can
// be sent again by running the same command again.
func answerOperation(id string) string {
	sum := sha256.Sum256([]byte("corex answer " + id))
	return "answer-" + hex.EncodeToString(sum[:12])
}

// stopSnapshot is an Epic's stop as the decision about an answer to it sees
// it: the stop that stands, or, when none stands, the record of the last
// stop that was cleared (which stop, and what cleared it).
type stopSnapshot struct {
	Stop *store.EpicStop
	End  *store.EpicStopEnd
	// Epoch is the stop transition the Epic is at: the standing stop's, or
	// the clear's when none stands.
	Epoch int64
}

func (e Env) stopSnapshot(session string) (stopSnapshot, error) {
	st, stands, err := e.Store.EpicStop(session)
	if err != nil {
		return stopSnapshot{}, err
	}
	if stands {
		return stopSnapshot{Stop: &st, Epoch: st.Epoch}, nil
	}
	end, has, err := e.Store.EpicStopEnd(session)
	if err != nil || !has {
		return stopSnapshot{}, err
	}
	return stopSnapshot{End: &end, Epoch: end.Epoch}, nil
}

// clearedBy reports whether the stop stop of the snapshot was cleared by the
// operation op of the Hub hub itself — an answer's own send — rather than by
// a prompt that resumed the Epic, or anything else.
func (s stopSnapshot) clearedBy(op, hub string, stop store.EpicStop) bool {
	return op != "" && hub != "" && s.End != nil && s.End.Stop.Same(stop) &&
		s.End.Cleared.Op == op && s.End.Cleared.Hub == hub && s.End.Cleared.Agent == ""
}

// fenceFor is the fence a new answer to the request q takes from the stop as
// it stands (s): none for an unfenced reply; expecting the Epic stopped, the
// stop that stands, as the stop it accepts; expecting it running, no stop. ok
// is false when the stop as it stands is not what the fence expects, and then
// no answer is taken under it.
func fenceFor(q replyRequest, s stopSnapshot) (f *store.AnswerFence, ok bool) {
	if !q.Fenced || q.Stopped == nil {
		return nil, true
	}
	if *q.Stopped {
		if s.Stop == nil {
			return nil, false
		}
		st := *s.Stop
		return &store.AnswerFence{Stopped: true, Against: &st}, true
	}
	if s.Stop != nil {
		return nil, false
	}
	return &store.AnswerFence{Stopped: false, Epoch: s.Epoch}, true
}

// fenceStands reports whether the fence of the answer a — the stop the
// request accepted when it was taken — still accepts the stop as it stands
// (s): an unfenced answer stands whatever the stop is; a fence expecting the
// Epic stopped stands while that very stop stands, or when the stop is gone
// because this operation itself cleared it (a send that ended the stop and
// died before its reply was kept or mailed); a fence expecting it running
// stands while no stop stands.
func fenceStands(a store.InterventionAnswer, s stopSnapshot) bool {
	f := a.Fence
	switch {
	case f == nil:
		return true
	case f.Stopped:
		if f.Against == nil {
			return false
		}
		if s.Stop != nil {
			return s.Stop.Same(*f.Against)
		}
		return s.clearedBy(a.Op, a.Hub, *f.Against)
	default:
		// Expecting the Epic not stopped: no stop stands, and the clear it
		// stands at is the one the fence was taken at — a stop set and
		// cleared again since is another transition, and the fence is stale.
		return s.Stop == nil && (f.Epoch == 0 || f.Epoch == s.Epoch)
	}
}

// answerOutcome is what a reply asking to answer an occurrence got.
type answerOutcome int

const (
	// answerTake: the reply may answer — it holds the occurrence's answer,
	// its own or one it just took — and its send goes on.
	answerTake answerOutcome = iota
	// answerHeld: another operation's answer holds the occurrence; this
	// reply takes nothing and sends nothing, and learns what became of that
	// answer (claimState).
	answerHeld
	// answerRefused: the reply is refused; refusal says why, and the record
	// is left as the decision says.
	answerRefused
)

// answerDecision is what the decision about a reply to an occurrence is: its
// outcome, the record of the answer that holds the occurrence (the reply's
// own when the outcome is answerTake), the refusal when it is refused, and
// the journal events the decision's change of the record takes, in order.
type answerDecision struct {
	outcome answerOutcome
	answer  *store.InterventionAnswer
	refusal error
	events  []string
}

// decideAnswer is the one decision about a reply of operation op (of the Hub
// hub, of the request digest request) asking to answer the occurrence it:
// from the occurrence's record as it stands, the Epic's stop snapshot s, and
// attempted (whether the reply of an answer's operation has a delivery
// attempt recorded), it says whether the reply may answer, whether another
// operation's answer holds the occurrence, or why it is refused. It changes
// it to the state the decision leaves — a new answer taken, a stale answer
// retired and its operation refused, a stale refusal kept — and touches
// nothing else.
//
// A refusal is kept for good: an operation refused as stale (its fence no
// longer stood, or it held an answer under a fence that no longer stands,
// with nothing attempted) stays refused whatever stop stands later, and under
// another request its name is refused as taken. An answer whose reply may
// have been delivered — an attempt recorded — is never retired: its outcome
// is not known, so the occurrence waits on it (answerHeld) and is never
// answered again. An unfenced answer has no fence to lose and is never
// retired by a stop's change.
func decideAnswer(it *store.Intervention, session, op string, q replyRequest, request string, s stopSnapshot, attempted func(store.InterventionAnswer) (bool, error), at time.Time) (answerDecision, error) {
	hub := q.Hub
	for _, r := range it.Refused {
		if r.Op != op || r.Hub != hub {
			continue
		}
		if r.Request != "" && r.Request != request {
			return answerDecision{outcome: answerRefused, refusal: refusal(fault.Conflict, "op_id_reused",
				"the operation %q of this Hub's inbox was refused as stale answering %s, and is no operation of another request", op, it.ID).
				With("intervention", it.ID)}, nil
		}
		return answerDecision{outcome: answerRefused, refusal: refusal(fault.Conflict, reasonStoppedChanged,
			"the reply of operation %q to %s was refused as stale before anything was delivered, and it stays refused", op, it.ID).
			With("stopped", s.Stop != nil)}, nil
	}
	// The answer this request's own operation holds: a retry of that very
	// request, under the fence it was taken under.
	if a := it.Answer; a != nil && a.Op == op && a.Hub == hub {
		if a.Request != "" && a.Request != request {
			return answerDecision{outcome: answerRefused, refusal: refusal(fault.Conflict, "op_id_reused",
				"the operation %q already holds the answer to %s for another request", op, it.ID).
				With("intervention", it.ID)}, nil
		}
		if fenceStands(*a, s) {
			return answerDecision{outcome: answerTake, answer: a}, nil
		}
		// The fence it was taken under no longer stands. A reply whose
		// delivery may have happened stays (its outcome is not known, and the
		// caller reconciles the attempt); one with nothing attempted is
		// retired, and its operation refused for good.
		sent, err := attempted(*a)
		if err != nil {
			return answerDecision{}, err
		}
		if sent {
			return answerDecision{outcome: answerTake, answer: a}, nil
		}
		retireAnswer(it, *a, at)
		return answerDecision{outcome: answerRefused, events: []string{eventAnswerReleased},
			refusal: refusal(fault.Conflict, reasonStoppedChanged,
				"Epic %s is not stopped as this reply expected: what it answered has changed since", session).
				With("stopped", s.Stop != nil)}, nil
	}
	// A fence is checked before the occurrence is answered by anyone: a reply
	// whose stop is no longer what it expected answers nothing — not even
	// another operation's answer — and its refusal is kept for good.
	f, ok := fenceFor(q, s)
	if !ok {
		recordRefusal(it, op, hub, request, at)
		return answerDecision{outcome: answerRefused, events: []string{eventAnswerRefused}, refusal: fenceRefusal(session, s)}, nil
	}
	var events []string
	if a := it.Answer; a != nil {
		// Another operation's answer holds the occurrence, unless its own
		// fence no longer stands and nothing of its reply was attempted: then
		// it is retired, its operation refused for good, and the occurrence
		// waits for another operation's answer.
		held := fenceStands(*a, s)
		if !held {
			sent, err := attempted(*a)
			if err != nil {
				return answerDecision{}, err
			}
			held = sent
		}
		if held {
			return answerDecision{outcome: answerHeld, answer: a}, nil
		}
		retireAnswer(it, *a, at)
		events = append(events, eventAnswerReleased)
	}
	if it.Status != store.InterventionOpen {
		return answerDecision{outcome: answerRefused, events: events, refusal: refusal(fault.Conflict, reasonInterventionGone,
			"the intervention %s of %s was resolved (%s): it waits for no answer", it.ID, session, it.ResolvedReason)}, nil
	}
	a := &store.InterventionAnswer{Op: op, Hub: hub, Request: request, At: at, Fence: f}
	it.Answer = a
	return answerDecision{outcome: answerTake, answer: a, events: append(events, eventAnswerClaimed)}, nil
}

// fenceRefusal is the refusal of a reply whose fence the Epic's stop as it
// stands (s) does not meet.
func fenceRefusal(session string, s stopSnapshot) error {
	if s.Stop != nil {
		return refusal(fault.Conflict, reasonStoppedChanged,
			"Epic %s is stopped now, and this reply expected it not stopped: an answer ends a stop only when the stop is one it was asked for", session).
			With("stopped", true)
	}
	return refusal(fault.Conflict, reasonStoppedChanged,
		"Epic %s is no longer stopped, and this reply expected it stopped: what it answered has changed since", session).
		With("stopped", false)
}

// retireAnswer retires the answer a of it: the occurrence waits for another
// operation's answer, and the operation's refusal is kept for good.
func retireAnswer(it *store.Intervention, a store.InterventionAnswer, at time.Time) {
	it.Answer = nil
	recordRefusal(it, a.Op, a.Hub, a.Request, at)
}

// recordRefusal keeps the refusal of the operation op of the Hub hub for the
// request request with the occurrence it: it stays refused for good and
// cannot answer or take the occurrence again, whatever stop stands later.
func recordRefusal(it *store.Intervention, op, hub, request string, at time.Time) {
	if slices.ContainsFunc(it.Refused, func(r store.InterventionRefusal) bool {
		return r.Op == op && r.Hub == hub && r.Request == request
	}) {
		return
	}
	it.Refused = append(it.Refused, store.InterventionRefusal{Op: op, Hub: hub, Request: request, At: at})
}

// attemptedAnswer reports whether the reply of the answer a has a delivery
// attempt recorded: its row exists in the Hub's inbox and is not merely kept
// (pending). The row is read from the log alone: the decision is taken under
// the Epic's stop lock, and this read takes no lock and writes nothing.
func (e Env) attemptedAnswer(a store.InterventionAnswer) (bool, error) {
	x, has, err := e.Store.ReadOnly().HubInboxByKey(a.Hub, "operator:"+a.Op)
	if err != nil {
		return false, err
	}
	return has && x.DeliveryState != store.DeliveryNone && x.DeliveryState != store.DeliveryPending, nil
}

// claimAnswer is the decision (decideAnswer) about a reply of operation op
// that asks to answer occurrence id of the Epic session, committed: the
// occurrence's record is read and changed — an answer taken, a stale answer
// retired, a refusal kept — in one commit of the Epic's state, under the
// Epic's stop lock, and each change is noted for the Hub's journal. A change
// that cannot be committed returns its error and changes nothing.
func (e Env) claimAnswer(ctx context.Context, session, id, op string, q replyRequest, at time.Time) (answerDecision, error) {
	at = at.UTC()
	if at.IsZero() {
		at = e.Now().UTC()
	}
	snap, err := e.stopSnapshot(session)
	if err != nil {
		return answerDecision{}, err
	}
	targets, err := e.hubTargets(session)
	if err != nil {
		return answerDecision{}, err
	}
	request := q.digest()
	var dec answerDecision
	var derr error
	st, err := e.Store.CommitEpicState(ctx, session, at, func(st *store.EpicState) error {
		dec, derr = answerDecision{}, nil
		it := st.Intervention(id)
		if it == nil {
			return refusal(fault.FailedPrecondition, reasonInterventionGone,
				"Epic %s holds no intervention %s to answer", session, id)
		}
		if dec, derr = decideAnswer(it, session, op, q, request, snap, e.attemptedAnswer, at); derr != nil {
			return derr
		}
		for _, ev := range dec.events {
			st.Note(at, targets, store.Change{Kind: store.JournalUpsert, Event: ev, Updated: []string{id}})
		}
		return nil
	})
	if err != nil {
		return answerDecision{}, err
	}
	// The answer's change is a change of the Epic: whatever else its outbox
	// holds goes out with it. A publish that fails leaves the change pending
	// for the next commit or sweep.
	if err := e.publishPending(ctx, st); err != nil {
		fmt.Fprintf(Diagnostics, "publish the answer to %s for %s: %v\n", id, session, err)
	}
	return dec, nil
}

// previewAnswer is the decision (decideAnswer) about a reply of operation op
// that asks to answer occurrence id of the Epic session, read as the answer
// would be met and written nowhere: the occurrence's record it is decided
// from is a copy, the stop is read as it stands, and an occurrence a send
// would open first is decided on as open.
func (e Env) previewAnswer(session, id, op string, q replyRequest, at time.Time) (answerDecision, error) {
	var it store.Intervention
	st, ok, err := e.Store.EpicStateOf(session)
	if err != nil {
		return answerDecision{}, err
	}
	if ok {
		if x := st.Intervention(id); x != nil {
			it = *x
			it.Refused = slices.Clone(x.Refused)
		} else {
			it = store.Intervention{ID: id, Status: store.InterventionOpen}
		}
	} else {
		it = store.Intervention{ID: id, Status: store.InterventionOpen}
	}
	snap, err := e.stopSnapshot(session)
	if err != nil {
		return answerDecision{}, err
	}
	return decideAnswer(&it, session, op, q, q.digest(), snap, e.attemptedAnswer, at)
}

// refuseAnswer retires the answer record that the operation op of the Hub hub
// took for occurrence id, when its send is refused as stale before anything
// was delivered (the stop it accepted changed meanwhile), and keeps the
// refusal with the occurrence: the operation stays refused for good, and the
// occurrence waits for another operation's answer. The record is left as it
// is when it is not this request's (another operation's, or already retired).
func (e Env) refuseAnswer(ctx context.Context, session, id, op, hub, request string, at time.Time) error {
	at = at.UTC()
	if at.IsZero() {
		at = e.Now().UTC()
	}
	targets, err := e.hubTargets(session)
	if err != nil {
		return err
	}
	st, err := e.Store.CommitEpicState(ctx, session, at, func(st *store.EpicState) error {
		it := st.Intervention(id)
		if it == nil || it.Answer == nil || it.Answer.Op != op || it.Answer.Hub != hub || it.Answer.Request != request {
			return nil
		}
		retireAnswer(it, *it.Answer, at)
		st.Note(at, targets, store.Change{Kind: store.JournalUpsert, Event: eventAnswerReleased, Updated: []string{id}})
		return nil
	})
	if err != nil {
		return err
	}
	if err := e.publishPending(ctx, st); err != nil {
		fmt.Fprintf(Diagnostics, "publish the refusal of %s for %s: %v\n", id, session, err)
	}
	return nil
}

// checkOperation refuses the operation of the Hub hubDir when it is bound
// there to another request. An operation is one request in one Hub's
// operator namespace — the same scope as the inbox key operator:<op> that
// every operator send of it writes under — so an operation that holds the
// answer to an occurrence, or was refused as stale for one, is bound to that
// request there, whichever kind of send asks: another answer, on this
// occurrence or another, or a plain message. The request it is bound to
// passes; a refusal kept for it is that refusal.
func (e Env) checkOperation(hubDir, op string, q replyRequest) error {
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
			if a := it.Answer; a != nil && a.Op == op && a.Hub == hubDir {
				if a.Request == "" || a.Request == request {
					return nil
				}
				return refusal(fault.Conflict, "op_id_reused",
					"the operation %q of this Hub's inbox already holds the answer to %s, another request than this one", op, it.ID).
					With("intervention", it.ID)
			}
			for _, r := range it.Refused {
				if r.Op != op || r.Hub != hubDir {
					continue
				}
				if r.Request != "" && r.Request != request {
					return refusal(fault.Conflict, "op_id_reused",
						"the operation %q of this Hub's inbox was refused as stale answering %s, and is no operation of another request", op, it.ID).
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

// claimState is what became of the answer that holds an occurrence (a), read
// from the Hub inbox entry the answer's operation kept and its delivery
// record: sending while it is not delivered for good, confirmed once the lead
// has it, and uncertain when a delivery was attempted and not reconciled. An
// answer whose reply was never kept is sending.
func (e Env) claimState(dir string, a *store.InterventionAnswer) string {
	if a == nil || a.Op == "" {
		return claimSending
	}
	x, ok, err := e.Store.HubInboxByKey(dir, "operator:"+a.Op)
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
