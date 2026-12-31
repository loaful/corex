package app

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"strconv"
	"strings"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// The Operator writes to an Epic's lead from anywhere (`hub send`, a new
// topic; `hub reply`, an answer to an inbox entry): each message is kept in
// the Hub's inbox (kind operator) and then mailed to the lead in its own name
// as an OpOperatorRelay, a control directive under `hub:<seq>`, the entry's
// seq, which the message's subject names. The gateway admits it only for an
// Epic linked to that Hub (core.ReasonOperatorRelay).

// relayContextKey is the context key of the relay message: the Hub inbox
// entry it carries.
const relayContextKey = "corex_hub"

// relayContext is what a relay message names in its context: the Hub inbox
// entry it carries, and the store whose numbering that entry's seq belongs to
// (the generation of the inbox the relay was made for), which an entry kept
// before delivery tokens are matched on.
type relayContext struct {
	Hub   string `json:"hub"`
	Seq   int64  `json:"seq"`
	Store string `json:"store,omitempty"`
}

// HubSendRequest is a message of the Operator to an Epic's lead: to
// Session (hub send), or answering the inbox entry ReplyTo (hub reply),
// whose Epic, thread, and message it takes: the number of one of its choices
// is sent as that choice (PickedChoice). OpID names it, so a retry
// sends it once.
type HubSendRequest struct {
	Hub     string
	Session string
	ReplyTo int64
	Body    string
	OpID    string
	// Kind is what a reply to a task asks of its sender: progress (a word on
	// the way), answer (the task is settled), question (the sender must
	// answer), or cannot (the task is over, undone); "" takes what the task
	// and its Epics say: a word on the way while one is open, else an answer.
	Kind string
	// Expect, when set, fences a reply to the occurrence the caller read and
	// answered: the Hub inbox store that numbered the entry, the intervention
	// it raised, and whether the Epic was stopped. All of it is checked
	// before anything is kept, lifted, or mailed, and a fence that no longer
	// stands is refused (stale_source, stopped_changed). A fenced reply names
	// its entry (ReplyTo) and its operation (OpID): a retry sends it once.
	Expect *ReplyExpect
	DryRun bool
}

// ReplyExpect is what a fenced reply (HubSendRequest.Expect) expects of the
// entry it answers: the store generation of the Hub's inbox that numbered it
// (StoreID), the intervention it raised (Intervention, its occurrence id),
// and whether the Epic was stopped when the caller saw it (Stopped). The Hub
// and the session are the reply's own: the Hub it is sent in, and the entry's
// Epic (Session, when given, must be it).
//
// The fence is what an answer from elsewhere (a card of the user's other
// channel) carries so that it answers the very occurrence it was asked about
// and no other: a seq alone is another entry once the inbox began again. Its
// claim is one per occurrence (see answer.go): the answer that claims it is
// sent, and another answer to it sends nothing and says what became of that
// one (HubSendResult.Claim). A fenced reply is named by its --op-id, and the
// fence is part of what its operation is bound to: a retry of the same request
// replays its receipt before the stop it expected is read again, so the stop
// its first send ended is no reason to refuse the retry.
type ReplyExpect struct {
	StoreID      string `json:"store_id"`
	Intervention string `json:"intervention"`
	Stopped      *bool  `json:"stopped,omitempty"`
}

// HubSendResult is what was kept and sent. The answer to a message to a project
// goes to no Epic: Epic, Lead, and Thread are "", and it went to Project, or to
// the agent To, or, with neither, to the user's desktop.
type HubSendResult struct {
	Hub       string       `json:"hub"`
	Seq       int64        `json:"seq,omitempty"`
	Epic      string       `json:"epic"`
	Lead      core.Handle  `json:"lead"`
	MsgID     string       `json:"msg_id,omitempty"`
	Thread    string       `json:"thread"`
	InReplyTo int64        `json:"in_reply_to,omitempty"`
	Project   *ProjectSeat `json:"project,omitempty"`
	To        core.Handle  `json:"to,omitempty"`
	Shown     bool         `json:"shown,omitempty"`
	// OnTheWay: the message answered is a task an open Epic is for, and stays
	// unanswered until that closes.
	OnTheWay bool `json:"on_the_way,omitempty"`
	// Reply is what it asks of its sender: progress, question, cannot, or ""
	// for a settled answer (store.ReplyProgress).
	Reply    string `json:"reply,omitempty"`
	Control  string `json:"control,omitempty"`
	Replayed bool   `json:"replayed,omitempty"`
	DryRun   bool   `json:"dry_run,omitempty"`
	// Intervention is the occurrence this reply answers, when the entry it
	// names raised one a reply resolves (a lead's question, a lead's flag):
	// its stable id, and Source the entry as selected — the Hub directory,
	// the store that numbered it, and the seq.
	Intervention string                    `json:"intervention,omitempty"`
	Source       *store.InterventionSource `json:"source,omitempty"`
	// Claim is what became of the answer to that occurrence: sending (its
	// reply is kept, its delivery not confirmed), confirmed (the lead has
	// it), or uncertain (its delivery was attempted and its outcome is not
	// known). Claimed says whether this call's answer is the one that
	// claimed the occurrence; false when an earlier answer claimed it first,
	// which this call did not send again. "" and false for a reply that
	// answers no occurrence.
	Claim   string `json:"claim,omitempty"`
	Claimed bool   `json:"claimed,omitempty"`
}

// SendToLead is SendToLeadFor for the Operator getenv's caller is
// (ResolveOperator).
func (e Env) SendToLead(ctx context.Context, getenv func(string) string, r HubSendRequest) (HubSendResult, error) {
	op, err := e.ResolveOperator(getenv)
	if err != nil {
		return HubSendResult{}, err
	}
	return e.SendToLeadFor(ctx, op, r)
}

// SendToLeadFor keeps the message of the Operator op in the Hub's inbox and mails it to the lead of its Epic (an answer to a message to a project
// goes to its sender instead, answerMessage), which must be an Epic linked to
// the Hub in the Operator's scope, with a live lead. A retry under the same
// OpID finds the entry it kept, and mails it again only when the lead's
// mailbox holds no relay of it. Once mailed, it has ended the Epic's standing
// stop, and tells the lead of it.
func (e Env) SendToLeadFor(ctx context.Context, op Operator, r HubSendRequest) (HubSendResult, error) {
	if err := ValidOpID(r.OpID); err != nil {
		return HubSendResult{}, err
	}
	if r.DryRun {
		// A preview writes nothing at all: every read it makes of a Hub's
		// inbox is the log's own, with no store id settled and no derived
		// index built or repaired (a project's task and existing-operation
		// lookups included).
		e.Store = e.Store.ReadOnly()
	}
	if strings.TrimSpace(r.Body) == "" {
		return HubSendResult{}, fmt.Errorf("%w: a message to the Epic's lead needs a body", ErrUsage)
	}
	if r.Expect != nil {
		if r.ReplyTo == 0 {
			return HubSendResult{}, fmt.Errorf("%w: a fenced reply names the inbox entry it answers", ErrUsage)
		}
		if r.OpID == "" {
			return HubSendResult{}, fmt.Errorf("%w: a fenced reply names its --op-id, so a retry sends it once", ErrUsage)
		}
	}
	scope, err := e.cockpitScope(op, CockpitViewRequest{Hub: r.Hub})
	if err != nil {
		return HubSendResult{}, err
	}
	if scope.hubDir == "" {
		return HubSendResult{}, fmt.Errorf("%w: the Operator's messages go through a Hub, and %s is of no Hub", ErrUsage, cockpitWhose(scope))
	}
	res := HubSendResult{Hub: scope.hubDir, Epic: r.Session, DryRun: r.DryRun}
	var parent *store.HubInboxEntry
	var answer string
	if r.ReplyTo == 0 && r.Kind != "" {
		return res, refusal(fault.FailedPrecondition, reasonNoTask, "--kind names what a reply to a task asks, and this is no reply")
	}
	if r.ReplyTo > 0 {
		var got store.HubInboxEntry
		var ok bool
		var err error
		if r.DryRun {
			// A preview settles nothing: the store the inbox has already
			// settled names the entry, and one it has not is left as it is.
			got, ok, err = e.Store.HubInboxAtPreview(ctx, scope.hubDir, r.ReplyTo)
		} else {
			got, ok, err = e.Store.HubInboxAt(ctx, scope.hubDir, r.ReplyTo)
		}
		if err != nil {
			return res, err
		}
		if !ok {
			return res, fault.New(fault.NotFound, "the inbox of the Hub %s has no entry %d", scope.hubDir, r.ReplyTo).With("kind", "inbox_entry")
		}
		// answer is the intervention the entry raised and a reply resolves,
		// when it raised one (a lead's question, a lead's flag): its
		// occurrence id, with the source it is of in the receipt.
		if answer = answerIntervention(got); answer != "" {
			src, _ := rowSource(got)
			res.Intervention, res.Source = answer, &src
		}
		// The fence is checked before anything kind-specific: it names an
		// entry that raised an intervention a reply resolves, and an entry
		// that is not that one — a message to a project included — is
		// refused before anything is kept or mailed.
		if r.Expect != nil {
			if err := e.checkReplyExpect(scope.hubDir, got, answer, r); err != nil {
				return res, err
			}
		}
		if got.Kind == store.InboxMessage {
			return e.answerMessage(ctx, op, scope.hubDir, got, r)
		}
		if r.Kind != "" {
			return res, refusal(fault.FailedPrecondition, reasonNoTask, "entry %d is no message to a project: --kind names what a reply to a task asks", r.ReplyTo).
				WithNext(inboxNext(scope.hubDir, r.ReplyTo))
		}
		if got.Epic == "" {
			return res, refusal(fault.FailedPrecondition, "no_epic", "entry %d is %s, an event of a program of the user's, not of an Epic: no lead can be answered", r.ReplyTo, got.Subject)
		}
		parent, res.Epic, res.InReplyTo = &got, got.Epic, r.ReplyTo
		r.Body = PickedChoice(got.Choices, r.Body)
	}
	// confirmReply answers the intervention the entry this replies to raised,
	// once the lead has the reply: a send that failed answers nothing, and a
	// replay of one that did (its receipt says so) makes good a resolution a
	// crash or a failed write left undone.
	confirmReply := func() {
		if res.Intervention != "" {
			// The answer delivered is this call's: the one that claimed the
			// occurrence, or its replay.
			res.Claim, res.Claimed = claimConfirmed, true
		}
		if parent != nil {
			e.resolveInterventionOfReply(ctx, res.Epic, *parent, e.Now())
		}
	}
	link, err := e.relayLink(scope, res.Epic)
	if err != nil {
		return res, err
	}
	if parent != nil && parent.Thread != "" {
		res.Thread = parent.Thread
	}
	// The operation: --op-id names it. An answer given none is named by the
	// occurrence it answers: the answer to one occurrence is one operation,
	// so a retry of the same answer finds its claim and its receipt, and one
	// whose send proved undelivered is sent again by running the same command
	// again.
	name := r.OpID
	if name == "" && answer != "" {
		name = answerOperation(answer)
	}
	// q is the request as the operation is bound to it: a replay is compared
	// whole, and another request under a used operation is refused.
	q := replyRequest{Hub: scope.hubDir, Epic: res.Epic, Body: r.Body, InReplyTo: r.ReplyTo}
	if answer != "" && parent != nil {
		q.Intervention = answer
		if src, ok := rowSource(*parent); ok {
			q.StoreID, q.Seq = src.StoreID, src.Seq
		}
		if r.Expect != nil {
			q.Fenced, q.Stopped = true, r.Expect.Stopped
		}
	}
	locked := name != "" && !r.DryRun
	if locked {
		// Serialise lookup, append, delivery check, and AMQ relay per
		// (Hub, operation) while keeping inbox.lock strictly a leaf lock off AMQ.
		unlockOp, err := e.Store.LockHubInboxOp(ctx, scope.hubDir, "operator", name)
		if err != nil {
			return res, err
		}
		defer unlockOp()
		// A relay this operation already delivered replays with no live lead
		// and no fence needed: the receipt names the request whole, and what
		// the first send changed of the world (the stop it ended, the lead it
		// reached) is not a precondition of the request that did it.
		x, d, ok, err := e.settledRelay(scope.hubDir, "operator:"+name)
		if err != nil {
			return res, err
		}
		if ok {
			if !sameReply(x, q) {
				return res, conflictOpReused(r.OpID, x.Seq)
			}
			res.Seq, res.Replayed, res.Control, res.MsgID, res.Thread = x.Seq, true, "hub:"+strconv.FormatInt(x.Seq, 10), d.MsgID, cmp.Or(d.Thread, x.Thread, res.Thread)
			res.Lead = d.RoutedTo
			// The receipt is the delivery of this very request (sameReply
			// checked it whole): what it answers is answered.
			confirmReply()
			return res, nil
		}
		// An operation that holds the answer to an occurrence, or was refused
		// as stale for one, is bound to that request in this Hub's inbox
		// namespace (operator:<op>), whether or not the reply row it was
		// taken for was kept: no other send of that operation — a plain
		// message included — may use the ID.
		if err := e.checkOperation(scope.hubDir, name, q); err != nil {
			return res, err
		}
	}
	// A new message needs a live lead to take it; a retry of one already
	// sent may find it in the mailbox of a lead that has left since.
	lead, leadErr := e.liveLead(link.Epic)
	if r.DryRun {
		// A preview writes nothing and lights no lock: what the operation is
		// bound to in its Hub, and the decision about its answer — the
		// occurrence's record and the Epic's stop as they stand — are read
		// the same way a send reads them, so a preview refuses what a send
		// would and settles nothing.
		//
		// The operation's binding is decided before the lead is looked for,
		// as a send decides it (settledRelay, checkOperation) before it needs
		// a live lead: an operation already bound to another request is
		// refused as such even when the lead has left since.
		// An operation that already has a reply row in this Hub is bound to
		// the request that row kept, as a send finds it: another request
		// under the name is refused (op_id_reused) on the preview too.
		if name != "" {
			x, has, err := e.Store.HubInboxByKey(scope.hubDir, "operator:"+name)
			if err != nil {
				return res, err
			}
			if has && !sameReply(x, q) {
				return res, conflictOpReused(r.OpID, x.Seq)
			}
		}
		if err := e.checkOperation(scope.hubDir, name, q); err != nil {
			return res, err
		}
		if err := e.refuseClosed(res.Epic); err != nil {
			return res, err
		}
		if leadErr != nil {
			return res, leadErr
		}
		res.Lead = lead.Handle
		if answer != "" {
			dec, err := e.previewAnswer(res.Epic, answer, name, q, e.Now().UTC())
			if err != nil {
				return res, err
			}
			if dec.outcome == answerRefused {
				return res, dec.refusal
			}
		}
		return res, nil
	}
	if leadErr != nil && !locked {
		return res, leadErr
	}
	res.Lead = lead.Handle
	key := "operator:" + name
	// The operation's reply row, when it has one, is reconciled before the
	// stop is read again: what a prior send of this very request did is the
	// answer to the retry, not a reason to refuse it. A delivered receipt
	// replays; a relay a send that died before recording it left in its
	// lead's mailbox is recorded delivered and replays — a recovery lifts no
	// stop, the stop a send ended stays ended; an attempt whose outcome is
	// not known is refused and never posted again; and a reply whose send
	// proved a clean negative goes on to be sent.
	var prior *store.HubInboxEntry
	reconciled := false
	if locked {
		x, has, err := e.Store.HubInboxByKey(scope.hubDir, key)
		if err != nil {
			return res, err
		}
		if has {
			if !sameReply(x, q) {
				return res, conflictOpReused(r.OpID, x.Seq)
			}
			msgID, thread, holder, recovered, justRecovered, unresolved := e.reconcileReply(ctx, scope.hubDir, x, liveHandles(lead, leadErr))
			if recovered {
				res.Seq, res.Replayed, res.Control, res.MsgID = x.Seq, true, "hub:"+strconv.FormatInt(x.Seq, 10), msgID
				res.Lead, res.Thread = holder, cmp.Or(thread, x.Thread, res.Thread)
				if justRecovered {
					if cerr := e.settleRework(ctx, res.Epic, x.Delivery, true); cerr != nil {
						fmt.Fprintf(Diagnostics, "settle rework for %s: %v\n", res.Epic, cerr)
					}
				}
				confirmReply()
				return res, nil
			}
			if unresolved {
				return res, relayDeliveryPending(x.Seq, lead, leadErr)
			}
			prior, reconciled = &x, true
			if x.Thread != "" {
				res.Thread = x.Thread
			}
		}
	}
	if leadErr != nil && prior == nil {
		// Never sent: it needs a live lead to take it.
		return res, leadErr
	}
	if name == "" {
		if name, err = newToken(); err != nil {
			return res, err
		}
		key = "operator:" + name
	}
	if res.Thread == "" {
		// A new topic's own thread, the same for its retries.
		sum := sha256.Sum256([]byte(key))
		res.Thread = "hub/" + strings.TrimPrefix(res.Epic, "session:") + "/" + hex.EncodeToString(sum[:6])
	}
	token, err := newToken()
	if err != nil {
		return res, err
	}
	draft := store.HubInboxEntry{Epic: res.Epic, HubKey: link.Hub, Kind: store.InboxOperator,
		Thread: res.Thread, Body: r.Body, InReplyTo: res.InReplyTo, By: op.By(), FromSeat: op.Seat(), DedupeKey: key, Delivery: token, Answer: q.answer()}
	if prior == nil {
		// What the append would refuse for the reply itself (its fields, or
		// a line longer than a line may be) is refused before anything is
		// claimed for it, so a reply the inbox can never keep leaves no
		// claim behind it.
		if err := store.CheckHubInboxEntry(draft); err != nil {
			return res, fmt.Errorf("the reply cannot be kept in the Hub's inbox: %w", err)
		}
	}
	unlockStop, err := e.Store.LockEpicStop(ctx, res.Epic)
	if err != nil {
		return res, err
	}
	defer unlockStop()
	// The answer to the occurrence the reply names is decided in one commit
	// of the Epic's state, under the stop lock: whether another operation's
	// answer holds it, whether the reply's fence still stands, and the answer
	// record the decision leaves. A refused reply's refusal is the answer;
	// one held by another operation's answer takes nothing and sends nothing,
	// and says what became of that answer (claimState).
	var fence *store.AnswerFence
	if answer != "" {
		// The occurrence the reply answers is committed before the answer is
		// decided: an answer claims a question the Epic's state holds.
		if err := e.noteInterventionOfAttention(ctx, res.Epic, *parent); err != nil {
			return res, err
		}
		dec, err := e.claimAnswer(ctx, res.Epic, answer, name, q, e.Now())
		if err != nil {
			return res, err
		}
		switch dec.outcome {
		case answerRefused:
			return res, dec.refusal
		case answerHeld:
			res.Claim, res.Claimed = e.claimState(scope.hubDir, dec.answer), false
			return res, nil
		}
		fence = dec.answer.Fence
		res.Claim, res.Claimed = claimSending, true
	}
	if err := e.refuseClosed(res.Epic); err != nil {
		return res, err
	}
	var x store.HubInboxEntry
	added := false
	if prior != nil {
		x = *prior
	} else {
		if x, added, err = e.Store.AppendHubInbox(ctx, scope.hubDir, draft, e.Now()); err != nil {
			return res, err
		}
		if !added && !sameReply(x, q) {
			return res, conflictOpReused(r.OpID, x.Seq)
		}
	}
	res.Seq, res.Replayed, res.Control = x.Seq, !added, "hub:"+strconv.FormatInt(x.Seq, 10)
	if !added && !reconciled {
		// A row another process kept under this operation meanwhile: reconcile
		// it as the one looked up before would have been.
		if x.Thread != "" {
			res.Thread = x.Thread
		}
		msgID, thread, holder, recovered, justRecovered, unresolved := e.reconcileReply(ctx, scope.hubDir, x, liveHandles(lead, leadErr))
		if recovered {
			res.MsgID, res.Lead, res.Thread = msgID, holder, cmp.Or(thread, res.Thread)
			if justRecovered {
				if cerr := e.settleRework(ctx, res.Epic, x.Delivery, true); cerr != nil {
					fmt.Fprintf(Diagnostics, "settle rework for %s: %v\n", res.Epic, cerr)
				}
			}
			confirmReply()
			return res, nil
		}
		if unresolved {
			return res, relayDeliveryPending(x.Seq, lead, leadErr)
		}
	}
	if leadErr != nil {
		// Never sent: it needs a live lead to take it.
		return res, leadErr
	}
	note, restoreStop, err := e.liftStop(ctx, res.Epic, store.StopClearer{Op: name, Hub: scope.hubDir}, fence)
	if err != nil {
		if _, refused := fault.As(err); refused {
			// A stale-fence refusal before any attempt retires an answer
			// only when the request actually carried the fence that was
			// lost: an unfenced answer has no fence to lose, keeps its
			// claim, and is sent again by running the same command again.
			if answer != "" && fence != nil {
				if rerr := e.refuseAnswer(ctx, res.Epic, answer, name, scope.hubDir, q.digest(), e.Now()); rerr != nil {
					return res, fmt.Errorf("%w (keeping the stale refusal of %s: %v)", err, answer, rerr)
				}
			}
			return res, err
		}
		return res, fmt.Errorf("the message is inbox entry %d; ending the Epic's stop before mailing %s failed: %w", x.Seq, lead.Handle, err)
	}
	defer func() {
		if res.MsgID == "" {
			restoreStop()
		}
	}()
	if x.Delivery != "" {
		if aerr := e.Store.PutHubInboxDelivery(scope.hubDir, x.Delivery, store.HubInboxDelivery{
			State: store.DeliveryAttempted, AttemptedTo: []core.Handle{lead.Handle}, RoutedTo: lead.Handle,
		}); aerr != nil {
			// Every relay (keyed or unkeyed) enters AMQ only over a committed
			// attempt record so crashes and retries stay recoverable and a
			// failed attempt write never fences a hand-back or sends to AMQ.
			again := "run the same command again"
			if r.OpID != "" {
				again = "rerun with the same --op-id"
			}
			return res, fmt.Errorf("the message is inbox entry %d; recording relay attempt before mailing %s failed (%s): %w", x.Seq, lead.Handle, again, aerr)
		}
	}
	// Begin the atomic rework fence under LockEpicLifecycle right before AMQ
	// delivery (after liftStop and DeliveryAttempted succeeded): either close
	// already fenced/closed the Epic (clearing the uncommitted attempt and
	// restoring any stop without calling AMQ), or ReworkPending fences any
	// concurrent close while e.post runs. After e.post settles, delivered or
	// uncertain outcomes promote ReworkPending -> ReworkSeq, while a definite
	// clean-negative AMQ failure rolls back ReworkPending so undelivered
	// rework neither wedges close nor lets identical re-handback mint Seq+1.
	unlockLC, err := e.Store.LockEpicLifecycle(ctx)
	if err != nil {
		if x.Delivery != "" {
			_ = e.Store.ClearHubInboxAttempt(scope.hubDir, x.Delivery)
		}
		return res, err
	}
	if err := e.refuseClosed(res.Epic); err != nil {
		unlockLC()
		if x.Delivery != "" {
			_ = e.Store.ClearHubInboxAttempt(scope.hubDir, x.Delivery)
		}
		return res, err
	}
	beganRework, err := e.beginReworkLocked(ctx, res.Epic, x.Delivery)
	if err != nil {
		unlockLC()
		if x.Delivery != "" {
			_ = e.Store.ClearHubInboxAttempt(scope.hubDir, x.Delivery)
		}
		return res, err
	}
	unlockLC()
	// The relay names the generation of the inbox entry: an entry kept before
	// delivery tokens is matched on it.
	gen := x.StoreID
	if gen == "" {
		if gen, err = e.Store.HubInboxStoreID(ctx, scope.hubDir); err != nil {
			return res, err
		}
	}
	ctxObj := map[string]any{relayContextKey: relayContext{Hub: scope.hubDir, Seq: x.Seq, Store: gen}}
	if x.Delivery != "" {
		ctxObj[deliveryContextKey] = deliveryContext{Token: x.Delivery}
	}
	rc, err := json.Marshal(ctxObj)
	if err != nil {
		return res, err
	}
	args := []string{"--allow-self", "--labels", amq.SystemLabel, "--thread", res.Thread,
		"--subject", fmt.Sprintf("operator %s: %s", res.Control, summaryLine(r.Body)), "--body", note + r.Body}
	if parent != nil && parent.MsgID != "" {
		args = append(args, "--refs", parent.MsgID)
	}
	sent, _, err := e.post(ctx, Outgoing{From: lead.Handle, To: []core.Handle{lead.Handle}, Check: true, Context: rc,
		Op: core.Operation{Kind: core.OpOperatorRelay, ControlRequestID: res.Control, System: true, Hub: link.Hub}, Args: args})
	if sent.ID == "" {
		if _, id, thread, ok, uncertain := e.relayedAlready(ctx, []core.Handle{lead.Handle}, scope.hubDir, x.Seq, x.Delivery); ok {
			sent.ID = id
			if thread != "" {
				res.Thread = thread
			}
		} else {
			if uncertain {
				// Whether the message was mailed is not known: it is no
				// clean negative, so both the lifted stop and any rework fence
				// this send began stay committed.
				restoreStop = func() {}
				if beganRework {
					if cerr := e.settleRework(ctx, res.Epic, x.Delivery, true); cerr != nil {
						fmt.Fprintf(Diagnostics, "commit uncertain rework for %s: %v\n", res.Epic, cerr)
					}
				}
			} else {
				if beganRework {
					if aerr := e.settleRework(ctx, res.Epic, x.Delivery, false); aerr != nil {
						fmt.Fprintf(Diagnostics, "abort failed rework for %s: %v\n", res.Epic, aerr)
					}
				}
				if x.Delivery != "" {
					_ = e.Store.ClearHubInboxAttempt(scope.hubDir, x.Delivery)
				}
			}
			if err == nil {
				err = fmt.Errorf("amq returned no message id")
			}
			again := "run the same command with the same --op-id to send it"
			if r.OpID == "" && answer != "" {
				again = "run the same command again to send it"
			}
			return res, fmt.Errorf("the message is inbox entry %d; mailing it to %s failed (%s): %w", x.Seq, lead.Handle, again, err)
		}
	}
	if beganRework {
		if cerr := e.settleRework(ctx, res.Epic, x.Delivery, true); cerr != nil {
			fmt.Fprintf(Diagnostics, "commit delivered rework for %s: %v\n", res.Epic, cerr)
		}
	}
	if err != nil {
		fmt.Fprintf(Diagnostics, "relay %d to %s: delivered %s, then: %v\n", x.Seq, lead.Handle, sent.ID, err)
	}
	if x.Delivery != "" {
		if derr := e.Store.PutHubInboxDelivery(scope.hubDir, x.Delivery, store.HubInboxDelivery{
			State: store.DeliveryDelivered, MsgID: sent.ID, Thread: res.Thread, To: []string{string(lead.Handle)}, RoutedTo: lead.Handle,
		}); derr != nil {
			fmt.Fprintf(Diagnostics, "record relay delivery for Hub inbox entry %d: %v\n", x.Seq, derr)
		}
	}
	res.MsgID = sent.ID
	confirmReply()
	if err := e.ensureWaker(ctx, lead); err != nil {
		fmt.Fprintf(Diagnostics, "relay %d to %s: the waker: %v\n", x.Seq, lead.Handle, err)
	}
	return res, nil
}

// beginReworkLocked sets ReworkPending to session's latest hand-back bound to
// token while an operator relay is in flight, and projects the updated
// lifecycle onto EpicState. The caller holds LockEpicLifecycle.
func (e Env) beginReworkLocked(ctx context.Context, session, token string) (bool, error) {
	lc, hasLC, err := e.Store.EpicLifecycle(session)
	if err != nil || !hasLC {
		return false, err
	}
	now := e.Now().UTC()
	if !lc.BeginRework(now, token) {
		return false, nil
	}
	if err := e.Store.PutEpicLifecycle(lc); err != nil {
		return false, err
	}
	return true, e.projectLifecycle(ctx, session, now)
}

// settleRework finalizes an in-flight rework fence owned by token under
// LockEpicLifecycle: commit=true (delivered or uncertain) promotes
// ReworkPending -> ReworkSeq; commit=false (definite clean-negative AMQ
// failure) clears ReworkPending without altering ReworkSeq.
func (e Env) settleRework(ctx context.Context, session, token string, commit bool) error {
	unlockLC, err := e.Store.LockEpicLifecycle(ctx)
	if err != nil {
		return err
	}
	defer unlockLC()
	lc, hasLC, err := e.Store.EpicLifecycle(session)
	if err != nil || !hasLC || lc.State == store.EpicClosed {
		return err
	}
	now := e.Now().UTC()
	var changed bool
	if commit {
		changed = lc.CommitRework(now, token)
	} else {
		changed = lc.AbortRework(now, token)
	}
	if !changed {
		return nil
	}
	if err := e.Store.PutEpicLifecycle(lc); err != nil {
		return err
	}
	return e.projectLifecycle(ctx, session, now)
}

// conflictOpReused is the refusal of an operation that already sent (or
// claimed the answer with) another request: given is the caller's --op-id
// ("" for an answer named by its occurrence).
func conflictOpReused(given string, seq int64) error {
	if given != "" {
		return refusal(fault.Conflict, "op_id_reused", "--op-id %q already sent another message (inbox entry %d)", given, seq)
	}
	return refusal(fault.Conflict, "op_id_reused", "the answer to this entry was already sent with another request (inbox entry %d)", seq)
}

// liveHandles is the handles a reply that is being retried may scan a
// mailbox of: the live lead's, when there is one.
func liveHandles(lead agent, leadErr error) []core.Handle {
	if leadErr != nil {
		return nil
	}
	return []core.Handle{lead.Handle}
}

// relayDeliveryPending is the refusal of a reply whose earlier attempt may
// still have landed: its outcome is not known, so it is never posted again.
func relayDeliveryPending(seq int64, lead agent, leadErr error) error {
	return fault.New(fault.FailedPrecondition, "inbox entry %d relay to %s has an unresolved previous attempt; refusing automatic resend", seq, cmp.Or(lead.Handle, "its lead")).
		With("reason", "relay_delivery_pending")
}

// reconcileReply settles what a reply row x of the request says of its
// delivery, posting nothing and lifting no stop: recovered is true when the
// reply reached its lead — the delivery record says so, or the relay a send
// that died before recording it made is found in a mailbox the attempt named
// (the record is then written) — with the message id, thread, and the lead
// that holds it; unresolved is true when an attempt's outcome is not known,
// so the reply is never posted again. Neither is a reply whose send proved
// not to have landed (a clean negative) or one never attempted.
func (e Env) reconcileReply(ctx context.Context, dir string, x store.HubInboxEntry, live []core.Handle) (msgID, thread string, holder core.Handle, recovered, justRecovered, unresolved bool) {
	thread = x.Thread
	d, hasSidecar, sidecarErr := e.Store.HubInboxDelivery(dir, x.Delivery)
	if sidecarErr == nil && hasSidecar && d.State == store.DeliveryDelivered && d.MsgID != "" {
		return d.MsgID, cmp.Or(d.Thread, thread), d.RoutedTo, true, false, false
	}
	scan := live
	if sidecarErr == nil {
		scan = uniqueHandles(d.AttemptedTo, live)
	}
	if h, id, th, ok, uncertain := e.relayedAlready(ctx, scan, dir, x.Seq, x.Delivery); ok {
		if x.Delivery != "" {
			_ = e.Store.PutHubInboxDelivery(dir, x.Delivery, store.HubInboxDelivery{
				State: store.DeliveryDelivered, MsgID: id, Thread: cmp.Or(th, thread), To: []string{string(h)}, RoutedTo: h,
			})
		}
		return id, cmp.Or(th, thread), h, true, true, false
	} else if uncertain || sidecarErr != nil || hasSidecar {
		return "", thread, "", false, false, true
	}
	return "", thread, "", false, false, false
}

// checkReplyExpect checks the fence of a fenced reply (ReplyExpect) to
// parent, the Hub inbox entry reply names, which raised the intervention
// answer ("" for none). Nothing is written: the fence's store generation, the
// intervention, the session, and the Epic's stop are read as they stand, and
// a fence that does not match is refused before anything is kept, lifted, or
// mailed.
func (e Env) checkReplyExpect(hubDir string, parent store.HubInboxEntry, answer string, r HubSendRequest) error {
	x := r.Expect
	if x.Stopped == nil || x.StoreID == "" || x.Intervention == "" {
		return fmt.Errorf("%w: a fenced reply names the store that numbered entry %d, the intervention it raised, and whether the Epic is stopped", ErrUsage, parent.Seq)
	}
	if parent.StoreID == "" {
		// A preview of an inbox whose store has never been settled: the
		// generation the fence names cannot be verified, and nothing here
		// settles one.
		return refusal(fault.FailedPrecondition, reasonStoreUnsettled,
			"the inbox of %s has not settled the store that numbers its entries yet (a reply settles one; this preview writes nothing)", hubDir).
			With("expected_store_id", x.StoreID)
	}
	if parent.StoreID != x.StoreID {
		return refusal(fault.Conflict, reasonStaleSource,
			"inbox entry %d of %s is numbered by the store %s, not %s: the inbox began again since the entry was read, and %d is another entry now",
			parent.Seq, parent.HubKey.Dir(), parent.StoreID, x.StoreID, parent.Seq).
			With("store_id", parent.StoreID).With("expected_store_id", x.StoreID)
	}
	if answer != x.Intervention {
		return refusal(fault.Conflict, reasonStaleSource,
			"inbox entry %d of %s raised %s, not %s: a reply answers what the entry raised, and no other occurrence",
			parent.Seq, parent.HubKey.Dir(), cmp.Or(answer, "no intervention"), x.Intervention).
			With("intervention", answer).With("expected_intervention", x.Intervention)
	}
	if r.Session != "" && r.Session != parent.Epic {
		return refusal(fault.Conflict, reasonStaleSource,
			"inbox entry %d is of %s, not of %s", parent.Seq, parent.Epic, r.Session).
			With("session", parent.Epic)
	}
	return nil
}

// sameStop reports whether a and b are the same stop of an Epic: a stop's
// identity is when it was set and by whom.
func sameStop(a, b store.EpicStop) bool {
	return a.At.Equal(b.At) && a.By == b.By
}

// relayLink is the link of the Epic session to the Hub scope reads: the
// one an Operator's message travels under. An Epic of another Hub, or of
// none, or closed (its links gone), takes none.
func (e Env) relayLink(scope cockpitScope, session string) (core.Link, error) {
	links, err := e.linksToEpic(session)
	if err != nil {
		return core.Link{}, err
	}
	for _, l := range links {
		if l.Hub != "" && l.Hub.Dir() == scope.hubDir && scope.matches(e, l) {
			return l, nil
		}
	}
	return core.Link{}, refused(fmt.Sprintf("the Operator of %s writing to %s", cockpitWhose(scope), session), core.Decision{Reason: core.ReasonRelayNotLinked})
}

// liveLead is the live lead of the Epic session (sessionLead).
func (e Env) liveLead(epic core.SessionKey) (agent, error) {
	recs, err := e.agents()
	if err != nil {
		return agent{}, err
	}
	rule, err := e.leadRuleOf(epic)
	if err != nil {
		return agent{}, err
	}
	for _, r := range recs {
		if r.Live() && r.SessionID == epic.SessionID && (epic.Server == "" || r.Server == epic.Server) && rule.holds(r) {
			return r, nil
		}
	}
	return agent{}, fault.New(fault.FailedPrecondition, "the Epic %s has no live lead to take the message (`corex epic revive %s` brings it back)", epic.SessionID, epic.SessionID).
		With("reason", "no_live_lead")
}

// relayedAlready is the lead holding, and the id and thread of, the relay of
// inbox entry seq of the Hub dir in any candidate lead's mailbox (unread,
// drained, sent, DLQ, or quarantine): a retry that finds one sends it not
// again. uncertain is true when any box or header read failed so absence
// cannot be confirmed.
func (e Env) relayedAlready(ctx context.Context, leads []core.Handle, dir string, seq int64, token string) (core.Handle, string, string, bool, bool) {
	root := e.Paths.Root()
	uncertain := false
	// A delivery token names the entry it delivers: a message carrying this
	// entry's token is its relay, and no other message is. An entry kept
	// before tokens (token "") is matched on the Hub, the seq, and the store
	// that numbers it — the generation of the inbox it belongs to — which a
	// relay names only when it was made for that same generation. Neither
	// takes a relay of an inbox that has since begun again.
	gen := ""
	if token == "" {
		var gerr error
		if gen, gerr = e.Store.HubInboxStoreID(ctx, dir); gerr != nil {
			gen, uncertain = "", true
		}
	}
	// matches reports whether h is this entry's relay (hit), or one that
	// cannot tell: a relay of the same Hub and seq that names no inbox
	// generation at all — the context an entry kept before delivery tokens
	// was relayed under — is no proof of this delivery and no proof that
	// none was made, so it leaves the attempt uncertain.
	matches := func(n core.Handle, h amq.Header) (hit, ambiguous bool) {
		if h.From != string(n) {
			return false, false
		}
		if token != "" {
			var dc deliveryContext
			return h.ContextOf(deliveryContextKey, &dc) && dc.Token == token, false
		}
		var rc relayContext
		if !h.ContextOf(relayContextKey, &rc) || rc.Hub != dir || rc.Seq != seq {
			return false, false
		}
		if gen == "" || rc.Store == "" {
			return false, true
		}
		return rc.Store == gen, false
	}
	for _, n := range leads {
		for _, box := range []amq.Box{amq.BoxUnread, amq.BoxDrained, amq.BoxSent, amq.BoxDLQNew, amq.BoxDLQCur} {
			ids, err := amq.IDs(root, string(n), box)
			if err != nil {
				uncertain = true
				continue
			}
			for _, id := range ids {
				var h amq.Header
				if box == amq.BoxDLQNew || box == amq.BoxDLQCur {
					h, err = amq.ReadDLQHeader(root, string(n), box, id)
				} else {
					h, err = amq.ReadHeader(root, string(n), box, id)
				}
				if err != nil {
					if !errors.Is(err, fs.ErrNotExist) {
						uncertain = true
					}
					continue
				}
				if hit, ambiguous := matches(n, h); hit {
					return n, id, h.Thread, true, false
				} else if ambiguous {
					uncertain = true
				}
			}
		}
		qids, err := e.Store.QuarantinedIDs(n)
		if err != nil {
			uncertain = true
			continue
		}
		for _, qid := range qids {
			h, err := amq.ReadFileHeader(e.Store.QuarantinedMessagePath(n, qid))
			if err != nil {
				if !errors.Is(err, fs.ErrNotExist) {
					uncertain = true
				}
				continue
			}
			if hit, ambiguous := matches(n, h); hit {
				return n, h.ID, h.Thread, true, false
			} else if ambiguous {
				uncertain = true
			}
		}
	}
	return "", "", "", false, uncertain
}

// summaryLine is the first line of body, cut for a subject.
func summaryLine(body string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(body), "\n")
	if r := []rune(line); len(r) > 60 {
		line = string(r[:60]) + "…"
	}
	return line
}

// settledRelay is the Hub inbox entry kept under key and its delivery,
// when that delivery is recorded delivered; ok is false otherwise.
func (e Env) settledRelay(hubDir, key string) (x store.HubInboxEntry, d store.HubInboxDelivery, ok bool, err error) {
	x, ok, err = e.Store.HubInboxByKey(hubDir, key)
	if err != nil || !ok || x.Delivery == "" {
		return x, d, false, err
	}
	d, has, err := e.Store.HubInboxDelivery(hubDir, x.Delivery)
	if err != nil || !has || d.State != store.DeliveryDelivered || d.MsgID == "" {
		return x, d, false, nil
	}
	return x, d, true, nil
}
