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

// relayContext is what a relay message names in its context.
type relayContext struct {
	Hub string `json:"hub"`
	Seq int64  `json:"seq"`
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
	Kind   string
	DryRun bool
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
	if strings.TrimSpace(r.Body) == "" {
		return HubSendResult{}, fmt.Errorf("%w: a message to the Epic's lead needs a body", ErrUsage)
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
	if r.ReplyTo == 0 && r.Kind != "" {
		return res, refusal(fault.FailedPrecondition, reasonNoTask, "--kind names what a reply to a task asks, and this is no reply")
	}
	if r.ReplyTo > 0 {
		got, ok, err := e.Store.HubInboxAt(ctx, scope.hubDir, r.ReplyTo)
		if err != nil {
			return res, err
		}
		if !ok {
			return res, fault.New(fault.NotFound, "the inbox of the Hub %s has no entry %d", scope.hubDir, r.ReplyTo).With("kind", "inbox_entry")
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
	if r.OpID != "" && !r.DryRun {
		// Serialise lookup, append, delivery check, and AMQ relay per
		// (Hub, opID) while keeping inbox.lock strictly a leaf lock off AMQ.
		unlockOp, err := e.Store.LockHubInboxOp(ctx, scope.hubDir, "operator", r.OpID)
		if err != nil {
			return res, err
		}
		defer unlockOp()
		// A relay this op id already delivered replays with no live lead
		// needed: one that has left since got the message.
		x, d, ok, err := e.settledRelay(scope.hubDir, "operator:"+r.OpID)
		if err != nil {
			return res, err
		}
		if ok {
			if x.Epic != res.Epic || x.Body != r.Body || x.InReplyTo != res.InReplyTo {
				return res, refusal(fault.Conflict, "op_id_reused", "--op-id %q already sent another message (inbox entry %d)", r.OpID, x.Seq)
			}
			res.Seq, res.Replayed, res.Control, res.MsgID, res.Thread = x.Seq, true, "hub:"+strconv.FormatInt(x.Seq, 10), d.MsgID, cmp.Or(d.Thread, x.Thread, res.Thread)
			res.Lead = d.RoutedTo
			// The receipt is the delivery of this very parent (x.InReplyTo
			// checked above): what it answers is answered.
			confirmReply()
			return res, nil
		}
	}
	// A new message needs a live lead to take it; a retry of one already
	// sent may find it in the mailbox of a lead that has left since.
	lead, leadErr := e.liveLead(link.Epic)
	if leadErr != nil && (r.OpID == "" || r.DryRun) {
		return res, leadErr
	}
	res.Lead = lead.Handle
	if r.DryRun {
		return res, nil
	}
	unlockStop, err := e.Store.LockEpicStop(ctx, res.Epic)
	if err != nil {
		return res, err
	}
	defer unlockStop()
	name := r.OpID
	if name == "" {
		if name, err = newToken(); err != nil {
			return res, err
		}
	}
	key := "operator:" + name
	if res.Thread == "" {
		// A new topic's own thread, the same for its retries.
		sum := sha256.Sum256([]byte(key))
		res.Thread = "hub/" + strings.TrimPrefix(res.Epic, "session:") + "/" + hex.EncodeToString(sum[:6])
	}
	token, err := newToken()
	if err != nil {
		return res, err
	}
	var x store.HubInboxEntry
	added := false
	if leadErr != nil {
		var ok bool
		if x, ok, err = e.Store.HubInboxByKey(scope.hubDir, key); err != nil {
			return res, err
		} else if !ok {
			return res, leadErr
		}
	} else if x, added, err = e.Store.AppendHubInbox(ctx, scope.hubDir, store.HubInboxEntry{Epic: res.Epic, HubKey: link.Hub, Kind: store.InboxOperator,
		Thread: res.Thread, Body: r.Body, InReplyTo: res.InReplyTo, By: op.By(), DedupeKey: key, Delivery: token}, e.Now()); err != nil {
		return res, err
	}
	if !added && (x.Epic != res.Epic || x.Body != r.Body || x.InReplyTo != res.InReplyTo) {
		return res, refusal(fault.Conflict, "op_id_reused", "--op-id %q already sent another message (inbox entry %d)", r.OpID, x.Seq)
	}
	res.Seq, res.Replayed, res.Control = x.Seq, !added, "hub:"+strconv.FormatInt(x.Seq, 10)
	if !added {
		if x.Thread != "" {
			res.Thread = x.Thread
		}
		d, hasSidecar, sidecarErr := e.Store.HubInboxDelivery(scope.hubDir, x.Delivery)
		if sidecarErr == nil && hasSidecar && d.State == store.DeliveryDelivered && d.MsgID != "" {
			if d.Thread != "" {
				res.Thread = d.Thread
			}
			res.MsgID = d.MsgID
			confirmReply()
			return res, nil
		}
		var live []core.Handle
		if leadErr == nil {
			live = []core.Handle{lead.Handle}
		}
		scanHandles := live
		if sidecarErr == nil {
			scanHandles = uniqueHandles(d.AttemptedTo, live)
		}
		if holder, id, thread, ok, uncertain := e.relayedAlready(scanHandles, scope.hubDir, x.Seq, x.Delivery); ok {
			res.MsgID, res.Lead = id, holder
			if thread != "" {
				res.Thread = thread
			}
			if x.Delivery != "" {
				_ = e.Store.PutHubInboxDelivery(scope.hubDir, x.Delivery, store.HubInboxDelivery{
					State: store.DeliveryDelivered, MsgID: id, Thread: res.Thread, To: []string{string(holder)}, RoutedTo: holder,
				})
			}
			confirmReply()
			return res, nil
		} else if uncertain || sidecarErr != nil || hasSidecar {
			return res, fault.New(fault.FailedPrecondition, "inbox entry %d relay to %s has an unresolved previous attempt; refusing automatic resend", x.Seq, cmp.Or(lead.Handle, "its lead")).
				With("reason", "relay_delivery_pending")
		}
	}
	if leadErr != nil {
		// Never sent: it needs a live lead to take it.
		return res, leadErr
	}
	note, restoreStop, err := e.liftStop(res.Epic)
	if err != nil {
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
			if r.OpID != "" {
				return res, fmt.Errorf("the message is inbox entry %d; recording relay attempt before mailing %s failed (rerun with the same --op-id): %w", x.Seq, lead.Handle, aerr)
			}
			fmt.Fprintf(Diagnostics, "record relay attempt for Hub inbox entry %d: %v\n", x.Seq, aerr)
		}
	}
	ctxObj := map[string]any{relayContextKey: relayContext{Hub: scope.hubDir, Seq: x.Seq}}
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
		if _, id, thread, ok, uncertain := e.relayedAlready([]core.Handle{lead.Handle}, scope.hubDir, x.Seq, x.Delivery); ok {
			sent.ID = id
			if thread != "" {
				res.Thread = thread
			}
		} else {
			if !uncertain && x.Delivery != "" {
				_ = e.Store.ClearHubInboxAttempt(scope.hubDir, x.Delivery)
			}
			if err == nil {
				err = fmt.Errorf("amq returned no message id")
			}
			return res, fmt.Errorf("the message is inbox entry %d; mailing it to %s failed (run the same command with the same --op-id to send it): %w", x.Seq, lead.Handle, err)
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
func (e Env) relayedAlready(leads []core.Handle, dir string, seq int64, token string) (core.Handle, string, string, bool, bool) {
	root := e.Paths.Root()
	uncertain := false
	matches := func(n core.Handle, h amq.Header) bool {
		if h.From != string(n) {
			return false
		}
		var rc relayContext
		if h.ContextOf(relayContextKey, &rc) && rc.Hub == dir && rc.Seq == seq {
			return true
		}
		var dc deliveryContext
		return token != "" && h.ContextOf(deliveryContextKey, &dc) && dc.Token == token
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
				if matches(n, h) {
					return n, id, h.Thread, true, false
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
			if matches(n, h) {
				return n, h.ID, h.Thread, true, false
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
