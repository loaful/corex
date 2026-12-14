package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// The gateway applies core.CanExchange on the paths the adapter owns: the
// mail it sends (post), the mail an agent finds in its inbox (admit, before
// any doorbell or hook notice), and the managed read commands (exposed).

// adapterContext is the adapter's object in a message's context.
type adapterContext struct {
	Token string `json:"token"`
}

// endpointOf is h as the gateway sees it now; a handle without a record is
// in no session.
func (e Env) endpointOf(h core.Handle) (core.Endpoint, error) {
	r, ok, err := e.agentOf(h)
	if err != nil || !ok {
		return core.Endpoint{Handle: h}, err
	}
	return e.gatewayEndpoint(r)
}

// gatewayEndpoint is rec as the gateway sees it now: its endpoint, marked
// Lead when rec leads its Epic (sessionLead), which is whom the Operator's
// relay may reach.
//
// A personal agent with a valid lease in a Hub session is a member of that
// Hub (Endpoint.Hub), from the session's recorded policy alone: never from
// an environment variable or a mail header. A move publishes the fence (the
// endpoint's session) before the lease's place (store.Moved); while the two
// disagree the agent is a member of no Hub, so it never carries the Hub of
// the session it left into the one it entered.
func (e Env) gatewayEndpoint(rec agent) (core.Endpoint, error) {
	ep := rec.Endpoint()
	if rec.Role == core.ConsultantRole {
		return e.consultantEndpoint(rec, ep)
	}
	if rec.Role == core.PersonalRole {
		if rec.Live() && placed(rec) && rec.Server == ep.Server && rec.SessionID == ep.SessionID {
			hub, err := e.hubOfSession(ep.SessionID)
			ep.Hub = hub
			return ep, err
		}
		return ep, nil
	}
	lead, err := e.sessionLead(rec)
	ep.Lead = lead
	return ep, err
}

// admitted is one unread message kept by the arrival gate, carrying the header
// metadata and provenance verdict collected in the gate's single pass.
type admitted struct {
	id         string
	priority   string
	passive    bool
	readable   bool
	verdict    core.SenderVerdict
	holdReason string
}

func admittedIDs(msgs []admitted) []string {
	if len(msgs) == 0 {
		return nil
	}
	ids := make([]string, len(msgs))
	for i, m := range msgs {
		ids[i] = m.id
	}
	return ids
}

func sendersOf(msgs []admitted) []core.Sender {
	if len(msgs) == 0 {
		return nil
	}
	out := make([]core.Sender, len(msgs))
	for i, m := range msgs {
		out[i] = core.ClassifySender(m.verdict)
	}
	return out
}

func senderVerdict(p store.Provenance, committed bool) core.SenderVerdict {
	if !committed {
		return core.SenderVerdict{}
	}
	to := make([]core.Handle, len(p.To))
	for i, ep := range p.To {
		to[i] = ep.Handle
	}
	return core.SenderVerdict{
		Committed: true,
		Op:        p.Op,
		System:    p.System,
		HasToken:  p.Token != "",
		From:      p.From.Handle,
		To:        to,
	}
}

// judge decides whether reader may see a message it received, by what the
// adapter recorded at sending. A message whose embedded header id differs from
// its filename id, or that the adapter has no record of (sent with amq
// directly), is judged as an unverified send: its header's labels and sender
// name prove nothing, so it never reaches a personal or consultant agent and
// never names a sender (S3). A pending-only provenance record binds to at most
// one concrete message id for admission, and still never names a sender
// (Committed == false).
func (e Env) judge(reader core.Endpoint, fileID string, h amq.Header, links []core.Link) (core.Decision, core.Endpoint, core.SenderVerdict, error) {
	var p store.Provenance
	var ok, committed bool
	var err error
	if h.ID != "" && h.ID == fileID {
		var ac adapterContext
		h.ContextOf(store.ProvenanceContextKey, &ac)
		p, ok, committed, err = e.lookupProvenance(fileID, ac.Token, core.Handle(h.From), h.To)
		if err != nil {
			return core.Decision{}, core.Endpoint{}, core.SenderVerdict{}, err
		}
	}
	from, op := p.From, p.Operation(reader.Handle)
	if !ok {
		if from, err = e.endpointOf(core.Handle(h.From)); err != nil {
			return core.Decision{}, core.Endpoint{}, core.SenderVerdict{}, err
		}
		op = core.Operation{Kind: core.OpSend, Unverified: true}
	} else if op.Addressed == nil {
		// The adapter sent it to others: it is in this inbox by no send of
		// the adapter's.
		op.Addressed = &core.Endpoint{}
	}
	return core.CanExchange(from, reader, op, links), from, senderVerdict(p, committed), nil
}

// lookupProvenance resolves message provenance for id, preferring committed
// provenance and anchoring any unbound pending token against the sender's
// earliest matching outbox copy. While a live local Env.post has not yet
// written its outbox copy, an unbound pending token is never auto-claimed so a
// forged copy sorting ahead of the genuine message cannot steal the binding.
func (e Env) lookupProvenance(id, token string, from core.Handle, to []string) (store.Provenance, bool, bool, error) {
	if p, ok, err := e.Store.CommittedProvenance(id); err != nil || ok {
		return p, ok, ok, err
	}
	if id == "" || token == "" {
		return store.Provenance{}, false, false, nil
	}
	if err := e.bindPendingFromOutbox(token, from, to); err != nil {
		return store.Provenance{}, false, false, err
	}
	if p, unbound, err := e.Store.UnboundPendingProvenance(token, from, to); err != nil {
		return store.Provenance{}, false, false, err
	} else if unbound && e.pendingSenderLive(p) {
		return store.Provenance{}, false, false, nil
	}
	return e.Store.LookupProvenance(id, token, from, to)
}

// pendingProvenance resolves an active pending provenance record for message
// id, anchoring any unbound pending token against the sender's earliest
// matching outbox copy first and refusing to auto-claim while a live parent
// send has not yet written its outbox copy.
func (e Env) pendingProvenance(id, token string, from core.Handle, to []string) (store.Provenance, bool, error) {
	if id == "" || token == "" {
		return store.Provenance{}, false, nil
	}
	if err := e.bindPendingFromOutbox(token, from, to); err != nil {
		return store.Provenance{}, false, err
	}
	if p, unbound, err := e.Store.UnboundPendingProvenance(token, from, to); err != nil {
		return store.Provenance{}, false, err
	} else if unbound && e.pendingSenderLive(p) {
		return store.Provenance{}, false, nil
	}
	return e.Store.PendingProvenanceOf(id, token, from, to)
}

func (e Env) pendingSenderLive(p store.Provenance) bool {
	if p.SenderPID <= 0 || processGone(p.SenderPID) {
		return false
	}
	now := e.Now().UTC()
	return now.Sub(p.At) < pendingReminderGrace && !p.At.After(now.Add(time.Minute))
}

// pendingSendInFlight reports whether h carries an unbound pending token of a
// live in-flight Env.post whose send-time provenance would allow reader. While
// amq is between delivering inbox/new and writing outbox/sent, admit holds
// such candidates unread and unexposed rather than auto-claiming an arbitrary
// id or prematurely quarantining the legitimate message.
func (e Env) pendingSendInFlight(reader core.Endpoint, fileID string, h amq.Header, links []core.Link) bool {
	if h.ID == "" || h.ID != fileID {
		return false
	}
	var ac adapterContext
	if !h.ContextOf(store.ProvenanceContextKey, &ac) || ac.Token == "" {
		return false
	}
	p, unbound, err := e.Store.UnboundPendingProvenance(ac.Token, core.Handle(h.From), h.To)
	if err != nil || !unbound || !e.pendingSenderLive(p) {
		return false
	}
	op := p.Operation(reader.Handle)
	return op.Addressed != nil && core.CanExchange(p.From, reader, op, links).Allow
}

func (e Env) bindPendingFromOutbox(token string, from core.Handle, to []string) error {
	if token == "" || from == "" {
		return nil
	}
	needs, err := e.Store.PendingNeedsAuthoritativeBinding(token, from, to)
	if err != nil || !needs {
		return err
	}
	if hdr, ok := e.sentHeaderWithToken(from, token, to); ok {
		return e.Store.BindPendingProvenance(token, hdr.ID)
	}
	return nil
}

// pendingReminderGrace bounds how long admit defers quarantining an unverified
// reminder-shaped candidate while its live parent Env.post call has not yet
// returned to commit authoritative notice_id provenance. Once the sender PID
// exits or the grace window elapses, admit fails closed and quarantines it.
const pendingReminderGrace = 3 * time.Minute

type followUpNoticeContext struct {
	RequestID string `json:"request_id"`
	To        string `json:"to"`
}

// pendingReminderInFlight reports whether h matches an actively in-flight
// parent send (live SenderPID within pendingReminderGrace, same placement,
// matching pending token and armed timer type) whose authoritative notice_id
// provenance has not been committed yet. It NEVER grants provenance or exposes
// h: admit uses it only to avoid prematurely quarantining a notice promoted
// before Queue.Post returned. Once Env.post commits provenance/<notice_id>.json
// and removes pending/<token>.json, the genuine notice authenticates by its
// exact AMQ-issued notice_id while any forged candidate fails closed.
func (e Env) pendingReminderInFlight(reader core.Endpoint, fileID string, h amq.Header) bool {
	if h.ID == "" || h.ID != fileID {
		return false
	}
	if h.From == "" || h.From != string(reader.Handle) || !slices.Equal(h.To, []string{h.From}) {
		return false
	}
	if !slices.Contains(h.Labels, "follow-up") {
		return false
	}
	var fu followUpNoticeContext
	if !h.ContextOf("follow_up", &fu) || fu.RequestID == "" || fu.To == "" || !slices.Contains(h.Refs, fu.RequestID) {
		return false
	}
	reqHdr, found := e.readReminderParentHeader(reader.Handle, core.Handle(fu.To), fu.RequestID)
	if !found || reqHdr.ID != fu.RequestID || reqHdr.From != h.From || !slices.Equal(reqHdr.To, []string{fu.To}) {
		return false
	}
	isNoNews := slices.Contains(h.Labels, "no-news")
	if isNoNews {
		if reqHdr.NewsBy == nil {
			return false
		}
	} else if reqHdr.ReplyBy == nil {
		return false
	}
	var reqAC adapterContext
	if !reqHdr.ContextOf(store.ProvenanceContextKey, &reqAC) || reqAC.Token == "" {
		return false
	}
	reqProv, ok, err := e.pendingProvenance(reqHdr.ID, reqAC.Token, core.Handle(reqHdr.From), reqHdr.To)
	if err != nil || !ok {
		return false
	}
	if reqProv.From.Handle != reader.Handle ||
		reqProv.From.Server != reader.Server ||
		reqProv.From.SessionID != reader.SessionID ||
		reqProv.From.Generation != reader.Generation {
		return false
	}
	if isNoNews && !reqProv.HasNewsWithin {
		return false
	}
	if !isNoNews && !reqProv.HasFollowUp {
		return false
	}
	return e.pendingSenderLive(reqProv)
}

func (e Env) readReminderParentHeader(sender, recipient core.Handle, reqID string) (amq.Header, bool) {
	root := e.Paths.Root()
	if hdr, err := amq.ReadHeader(root, string(sender), amq.BoxSent, reqID); err == nil {
		return hdr, true
	}
	for _, box := range []amq.Box{amq.BoxUnread, amq.BoxDrained} {
		if hdr, err := amq.ReadHeader(root, string(recipient), box, reqID); err == nil {
			return hdr, true
		}
	}
	return amq.Header{}, false
}

// admit is the arrival gate: it moves the unread mail rec may not receive
// into the quarantine, unread and without a receipt, and returns the ids
// left. For an agent in a session it fails closed: a file whose header
// cannot be read (corrupt, unclosed, of another schema) names no sender to
// judge, and is quarantined too. amq renames whole files into place, so none
// is read mid-write. The caller holds no lock the lifecycle lock is taken
// under (a handle's, an injector's, or a consumer's may be held; the ledger's
// may not: `agent join` takes it under the lifecycle lock).
func (e Env) admit(ctx context.Context, rec agent) ([]string, error) {
	kept, _, err := e.admitMailWithHeld(ctx, rec)
	return admittedIDs(kept), err
}

func (e Env) admitMail(ctx context.Context, rec agent) ([]admitted, error) {
	kept, _, err := e.admitMailWithHeld(ctx, rec)
	return kept, err
}

// admitMailWithHeld is admit, returning each kept message's header metadata
// and provenance verdict in one I/O pass, plus held unverified reminder-shaped
// candidates deferred while a live parent Env.post has not yet settled
// authoritative notice_id provenance (kept unread and unexposed).
func (e Env) admitMailWithHeld(ctx context.Context, rec agent) ([]admitted, []admitted, error) {
	root, h := e.Paths.Root(), string(rec.Handle)
	ids, err := amq.Unread(root, h)
	if err != nil || len(ids) == 0 {
		return nil, nil, err
	}
	links, err := e.Store.Links()
	if err != nil {
		return nil, nil, err
	}
	reader, err := e.gatewayEndpoint(rec)
	if err != nil {
		return nil, nil, err
	}
	var kept, held []admitted
	for _, id := range ids {
		var d core.Decision
		var from core.Endpoint
		var verdict core.SenderVerdict
		hdr, err := amq.ReadHeader(root, h, amq.BoxUnread, id)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			continue // drained or quarantined by another reader
		case err != nil && !rec.Endpoint().Placed():
			// A record in no session (a test's synthetic one) keeps it:
			// every readable sender is refused to it anyway.
			kept = append(kept, admitted{id: id})
			continue
		case err != nil:
			d = core.Decision{Reason: core.ReasonUnreadableHeader}
		default:
			if d, from, verdict, err = e.judge(reader, id, hdr, links); err != nil {
				return nil, nil, err
			}
		}
		if d.Allow {
			kept = append(kept, admitted{id: id, priority: hdr.Priority, passive: hdr.Passive(), readable: true, verdict: verdict})
			continue
		}
		if d.Reason == core.ReasonUnverified && e.pendingReminderInFlight(reader, id, hdr) {
			// Parent Env.post is still live and has not yet committed
			// authoritative notice_id provenance: leave unread and unexposed
			// instead of admitting an unauthenticated ID or quarantining early.
			held = append(held, admitted{id: id, priority: hdr.Priority, passive: hdr.Passive(), readable: true, holdReason: "reminder_settling"})
			continue
		}
		if e.pendingSendInFlight(reader, id, hdr, links) {
			// Parent Env.post is still live between inbox delivery and outbox
			// write: hold unread and unexposed until outbox or commit anchors
			// the real message ID.
			held = append(held, admitted{id: id, priority: hdr.Priority, passive: hdr.Passive(), readable: true, holdReason: "pending_settling"})
			continue
		}
		quarantined, holdReason, liveVerdict, err := e.quarantineFenced(ctx, rec, id, hdr, from, d)
		if err != nil {
			return nil, nil, err
		}
		if holdReason != "" {
			held = append(held, admitted{id: id, priority: hdr.Priority, passive: hdr.Passive(), readable: true, holdReason: holdReason})
			continue
		}
		if !quarantined {
			kept = append(kept, admitted{id: id, priority: hdr.Priority, passive: hdr.Passive(), readable: true, verdict: liveVerdict})
		}
	}
	return kept, held, nil
}

// errReaderMoved is an arrival gate whose reader was moved, or replaced,
// while it judged: what is left unread is judged again by the next gate.
var errReaderMoved = errors.New("the reader's placement changed during the arrival gate")

// quarantineFenced moves message id out of rec's inbox for denial d. Its
// reason is written first with no lock (the fsync is the slow part); the
// move itself, which cannot be undone, happens under the lifecycle lock that
// every placement writer holds, only while rec is still placed as it was
// read, and after a readable message is judged again there by the endpoints
// and links as they are then: one they allow is kept with the re-judged
// verdict, its reason dropped.
func (e Env) quarantineFenced(ctx context.Context, rec agent, id string, hdr amq.Header, from core.Endpoint, d core.Decision) (bool, string, core.SenderVerdict, error) {
	root, h := e.Paths.Root(), string(rec.Handle)
	reader, err := e.gatewayEndpoint(rec)
	if err != nil {
		return false, "", core.SenderVerdict{}, err
	}
	q := store.Quarantined{ID: id, Handle: rec.Handle, From: from, To: reader, Decision: d, At: e.Now().UTC()}
	if err := e.Store.PrepareQuarantine(q); err != nil {
		return false, "", core.SenderVerdict{}, fmt.Errorf("quarantine %s for %s: %w", id, h, err)
	}
	unlock, err := e.Store.LockLifecycle(ctx)
	if err != nil {
		return false, "", core.SenderVerdict{}, err
	}
	defer unlock()
	now, ok, err := e.agentOf(rec.Handle)
	if err != nil {
		return false, "", core.SenderVerdict{}, err
	}
	if !ok || !placedAsRead(now, rec) {
		_ = e.Store.DropQuarantineReason(rec.Handle, id)
		return false, "", core.SenderVerdict{}, errReaderMoved
	}
	liveReader, err := e.gatewayEndpoint(now)
	if err != nil {
		return false, "", core.SenderVerdict{}, err
	}
	updated := liveReader != q.To
	q.To = liveReader
	if d.Reason != core.ReasonUnreadableHeader {
		links, err := e.Store.Links()
		if err != nil {
			return false, "", core.SenderVerdict{}, err
		}
		again, liveFrom, liveVerdict, err := e.judge(liveReader, id, hdr, links)
		if err != nil {
			return false, "", core.SenderVerdict{}, err
		}
		if again.Allow {
			return false, "", liveVerdict, e.Store.DropQuarantineReason(rec.Handle, id)
		}
		if again.Reason == core.ReasonUnverified && e.pendingReminderInFlight(liveReader, id, hdr) {
			return false, "reminder_settling", core.SenderVerdict{}, e.Store.DropQuarantineReason(rec.Handle, id)
		}
		if e.pendingSendInFlight(liveReader, id, hdr, links) {
			return false, "pending_settling", core.SenderVerdict{}, e.Store.DropQuarantineReason(rec.Handle, id)
		}
		if again != d || liveFrom != from {
			q.Decision, q.From = again, liveFrom
			updated = true
		}
	}
	if updated {
		// What decided changed meanwhile: the reason says what did.
		if err := e.Store.PrepareQuarantine(q); err != nil {
			return false, "", core.SenderVerdict{}, err
		}
	}
	if _, err := e.Store.MoveToQuarantine(filepath.Join(amq.Inbox(root, h), id+".md"), q); err != nil {
		return false, "", core.SenderVerdict{}, fmt.Errorf("quarantine %s for %s: %w", id, h, err)
	}
	fmt.Fprintf(Diagnostics, "quarantined %s for %s from %s: %s\n", id, h, hdr.From, q.Decision.Reason)
	return true, "", core.SenderVerdict{}, nil
}

// placedAsRead reports whether now, read again, is placed as rec was read:
// the same live placement (samePlacement), or for a departed record the
// same last place.
func placedAsRead(now, rec agent) bool {
	if rec.Live() {
		return samePlacement(now, rec)
	}
	return !now.Live() && now.Place == rec.Place && now.Fence == rec.Fence
}

// ErrRefused is a send or read the gateway refused.
var ErrRefused = errors.New("refused by the gateway")

func refused(what string, d core.Decision) error {
	return refusal(fault.PermissionDenied, string(d.Reason), "%s (%s)", what, d.Reason)
}

// refusal is a refusal carrying its code and details.reason from where it
// is decided, its message the same "refused by the gateway: …" text, and
// still matching ErrRefused.
func refusal(code fault.Code, reason, format string, a ...any) *fault.Error {
	return fault.New(code, "%s: %s", ErrRefused, fmt.Sprintf(format, a...)).WithCause(ErrRefused).With("reason", reason)
}

// refusedSend is refused for from's send to to, pointing a member that tried
// to mail a personal agent at the path that reaches one: an Epic lead's
// hand-back, which the Hub's inbox keeps and rings the personal agent for.
func refusedSend(from, to core.Endpoint, d core.Decision) error {
	err := refused(fmt.Sprintf("%s to %s", from.Handle, to.Handle), d)
	if d.Reason == core.ReasonPersonalOnly && to.Role == core.PersonalRole && from.Role != core.PersonalRole {
		return fmt.Errorf(`%w: report with "corex epic handback @<file>" (an Epic lead's path; the Hub's inbox keeps it and rings the personal agent)`, err)
	}
	return err
}

// Outgoing is a message the adapter sends: To for a send, ReplyTo (a message
// id in From's mailbox) for a reply. Args are the rest of amq's flags;
// Context is the sender's own context object, if any.
type Outgoing struct {
	Op      core.Operation
	From    core.Handle
	To      []core.Handle
	ReplyTo string
	Args    []string
	Context json.RawMessage
	// Check applies the gateway before sending: an agent's own send. The
	// adapter's notices in an agent's name are judged on arrival only.
	Check bool
	// HasFollowUp and HasNewsWithin record which native AMQ reminder timers
	// this send requested in pending provenance before AMQ.Post runs.
	HasFollowUp   bool
	HasNewsWithin bool
}

// post sends o through amq, recording its provenance first under a token
// the message carries, so the arrival gate can judge it before amq returns
// its id.
// checkedRecipients are to as the gateway sees them, each checked for o's sender
// (from) when o.Check: the first one it refuses is the error.
func (e Env) checkedRecipients(from core.Endpoint, to []core.Handle, o Outgoing, links []core.Link) ([]core.Endpoint, error) {
	var eps []core.Endpoint
	for _, h := range to {
		ep, err := e.endpointOf(h)
		if err != nil {
			return nil, err
		}
		if o.Check {
			if d := core.CanExchange(from, ep, o.Op, links); !d.Allow {
				return nil, refusedSend(from, ep, d)
			}
		}
		eps = append(eps, ep)
	}
	return eps, nil
}

// admits is post's gateway check of send o, run before anything is sent.
func (e Env) admits(o Outgoing) error {
	from, err := e.endpointOf(o.From)
	if err != nil {
		return err
	}
	links, err := e.Store.Links()
	if err != nil {
		return err
	}
	_, err = e.checkedRecipients(from, o.To, o, links)
	return err
}

func (e Env) post(ctx context.Context, o Outgoing) (amq.Sent, []byte, error) {
	from, err := e.endpointOf(o.From)
	if err != nil {
		return amq.Sent{}, nil, err
	}
	to := o.To
	verb, args := "send", []string{"--me", string(o.From)}
	if o.ReplyTo != "" {
		verb = "reply"
		args = append(args, "--id", o.ReplyTo)
		orig, ok, err := e.findMessage(o.From, o.ReplyTo)
		if err != nil {
			return amq.Sent{}, nil, err
		}
		if !ok {
			return amq.Sent{}, nil, fault.New(fault.NotFound, "no message %s in the mailbox of %s", o.ReplyTo, o.From).With("kind", "message")
		}
		if o.Check {
			if err := e.exposed(o.From, orig); err != nil {
				return amq.Sent{}, nil, err
			}
		}
		to = []core.Handle{core.Handle(orig.header.From)}
		if orig.box == amq.BoxSent {
			to = handles(orig.header.To)
		}
	} else {
		args = append(args, "--to", joinHandles(to))
	}
	links, err := e.Store.Links()
	if err != nil {
		return amq.Sent{}, nil, err
	}
	token, err := newToken()
	if err != nil {
		return amq.Sent{}, nil, err
	}
	p := store.Provenance{
		Token: token, Op: o.Op.Kind, ControlRequestID: o.Op.ControlRequestID,
		System: o.Op.System, Hub: o.Op.Hub,
		HasFollowUp: o.HasFollowUp, HasNewsWithin: o.HasNewsWithin,
		SenderPID: os.Getpid(),
		From:      from, At: e.Now().UTC(),
	}
	if p.To, err = e.checkedRecipients(from, to, o, links); err != nil {
		return amq.Sent{}, nil, err
	}
	ctxJSON, err := withToken(o.Context, p.Token)
	if err != nil {
		return amq.Sent{}, nil, err
	}
	if err := e.Store.PendProvenance(p); err != nil {
		return amq.Sent{}, nil, err
	}
	sent, out, err := e.AMQ.Post(ctx, e.Paths.Root(), verb, append(append(args, "--context", string(ctxJSON)), o.Args...)...)
	if err != nil && sent.ID == "" {
		// amq may have failed after delivering (it delivers before it
		// writes the outbox copy): the copy carries the token if it exists.
		if hdr, ok := e.sentHeaderWithToken(o.From, p.Token, endpointHandles(p.To)); ok {
			sent = amq.Sent{ID: hdr.ID, Thread: hdr.Thread, To: hdr.To}
		}
	}
	if sent.ID == "" {
		// Delivery cannot be ruled out: the pending record stays, and
		// vouches for a delivered copy by the token it carries.
		return sent, out, err
	}
	// Bind pending provenance to the authoritative AMQ-issued message id as
	// soon as it is known so neither reminder promotion nor a CommitProvenance
	// failure can leave the pending token open to forged copies.
	if berr := e.Store.BindPendingProvenance(p.Token, sent.ID); berr != nil {
		fmt.Fprintf(Diagnostics, "bind pending provenance of %s: %v\n", sent.ID, berr)
	}
	// Commit reminder notice provenance BEFORE CommitProvenance(p) removes the
	// pending record so a concurrently promoted notice never sees a gap.
	e.commitReminderProvenance(from, sent)
	p.ID = sent.ID
	if cerr := e.Store.CommitProvenance(p); cerr != nil {
		// Delivered: the pending record still vouches for sent.ID.
		fmt.Fprintf(Diagnostics, "record the provenance of %s: %v\n", sent.ID, cerr)
	}
	return sent, out, err
}

// commitReminderProvenance records self-addressed provenance for any
// deterministic follow-up or news-within notice IDs amq armed for sent.
// Real AMQ promotes due timers directly into the sender's inbox/new without
// an adapter context token; committing provenance by notice_id admits those
// reminders for the same placed sender while keeping unverified raw self-mail
// quarantined and fencing reminders if the sender moves before they fire.
func (e Env) commitReminderProvenance(from core.Endpoint, sent amq.Sent) {
	var ids []string
	for _, rem := range []*amq.SentReminder{sent.FollowUp, sent.News} {
		if rem != nil && rem.NoticeID != "" {
			ids = append(ids, rem.NoticeID)
		}
	}
	if len(ids) == 0 {
		ids = amq.ReminderNoticeIDs(e.Paths.Root(), string(from.Handle), sent.ID)
	}
	for _, nid := range ids {
		rp := store.Provenance{
			ID:   nid,
			Op:   core.OpSend,
			From: from,
			To:   []core.Endpoint{from},
			At:   e.Now().UTC(),
		}
		if cerr := e.Store.CommitProvenance(rp); cerr != nil {
			fmt.Fprintf(Diagnostics, "record the reminder provenance of %s: %v\n", nid, cerr)
		}
	}
}

// sentHeaderWithToken finds the earliest message header in h's outbox whose
// filename matches its embedded id and whose sender, recipients, and adapter
// context token match the pending send.
func (e Env) sentHeaderWithToken(h core.Handle, token string, to []string) (amq.Header, bool) {
	if h == "" || token == "" {
		return amq.Header{}, false
	}
	ids, err := amq.IDs(e.Paths.Root(), string(h), amq.BoxSent)
	if err != nil {
		return amq.Header{}, false
	}
	for _, id := range ids {
		hdr, err := amq.ReadHeader(e.Paths.Root(), string(h), amq.BoxSent, id)
		if err != nil || hdr.ID != id || core.Handle(hdr.From) != h || !sameStringMultiset(to, hdr.To) {
			continue
		}
		var ac adapterContext
		if hdr.ContextOf(store.ProvenanceContextKey, &ac) && ac.Token == token {
			return hdr, true
		}
	}
	return amq.Header{}, false
}

func endpointHandles(eps []core.Endpoint) []string {
	out := make([]string, len(eps))
	for i, ep := range eps {
		out[i] = string(ep.Handle)
	}
	return out
}

func sameStringMultiset(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	counts := make(map[string]int, len(a))
	for _, s := range a {
		counts[s]++
	}
	for _, s := range b {
		if counts[s] == 0 {
			return false
		}
		counts[s]--
	}
	return true
}

// sendAs is the adapter's own send in from's name: a notice (system) or an
// agent's summon (not system).
func (e Env) sendAs(ctx context.Context, from, to core.Handle, system bool, args ...string) error {
	_, _, err := e.post(ctx, Outgoing{Op: core.Operation{Kind: core.OpSend, System: system}, From: from, To: []core.Handle{to}, Args: args})
	return err
}

// mailAs is an agent's own message sent through the adapter (summon): the
// gateway applies.
func (e Env) mailAs(ctx context.Context, from, to core.Handle, kind, subject, body string) error {
	_, _, err := e.post(ctx, Outgoing{Op: core.Operation{Kind: core.OpSend}, From: from, To: []core.Handle{to}, Check: true,
		Args: []string{"--kind", kind, "--priority", "normal", "--subject", subject, "--body", body}})
	return err
}

// withToken adds the adapter's object, carrying token, to a sender's
// context object.
func withToken(own json.RawMessage, token string) ([]byte, error) {
	obj := map[string]json.RawMessage{}
	if len(own) > 0 {
		// null decodes into a nil map without an error: refused too.
		if err := json.Unmarshal(own, &obj); err != nil || obj == nil {
			return nil, fmt.Errorf("--context must be a JSON object, not %.40q", own)
		}
	}
	ac, err := json.Marshal(adapterContext{Token: token})
	if err != nil {
		return nil, err
	}
	obj[store.ProvenanceContextKey] = ac
	return json.Marshal(obj)
}

// located is a message in an agent's mailbox.
type located struct {
	id     string
	box    amq.Box
	header amq.Header
}

// findMessage finds message id in h's mailbox: received, dead-lettered, or
// sent.
func (e Env) findMessage(h core.Handle, id string) (located, bool, error) {
	for _, box := range []amq.Box{amq.BoxUnread, amq.BoxDrained, amq.BoxDLQNew, amq.BoxDLQCur, amq.BoxSent} {
		hdr, err := amq.ReadHeader(e.Paths.Root(), string(h), box, id)
		if err == nil {
			return located{id: id, box: box, header: hdr}, true, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return located{}, false, err
		}
	}
	return located{}, false, nil
}

// exposed refuses reader a message in its mailbox that the gateway would not
// show it now: one received that it would not deliver to it now (from
// another or an earlier session, or one it may not receive at all), or one
// it sent from a placement it has since left.
func (e Env) exposed(reader core.Handle, m located) error {
	rec, ok, err := e.agentOf(reader)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: %s has no record", ErrRefused, reader)
	}
	if m.box == amq.BoxSent {
		if !e.sentHere(rec, m.id, m.header) {
			return refused(fmt.Sprintf("%s reading %s, sent before it moved", reader, m.id), core.Decision{Reason: core.ReasonFenced})
		}
		return nil
	}
	links, err := e.Store.Links()
	if err != nil {
		return err
	}
	ep, err := e.gatewayEndpoint(rec)
	if err != nil {
		return err
	}
	d, _, _, err := e.judge(ep, m.id, m.header, links)
	if err != nil {
		return err
	}
	if !d.Allow {
		return refused(fmt.Sprintf("%s reading %s", reader, m.id), d)
	}
	return nil
}

func handles(ss []string) []core.Handle {
	out := make([]core.Handle, len(ss))
	for i, s := range ss {
		out[i] = core.Handle(s)
	}
	return out
}

func joinHandles(hs []core.Handle) string {
	s := ""
	for i, h := range hs {
		if i > 0 {
			s += ","
		}
		s += string(h)
	}
	return s
}

// Link grants the Personal agent in loc's session Epic session epic (on the
// same server): its view, its close, and the Operator's relay to its lead;
// unlink
// (link false) revokes it. Either takes effect on the next decision, for
// running wakers and hooks too. changed is false when nothing changed.
func (e Env) Link(ctx context.Context, loc Location, epic string, link bool) (l core.Link, changed bool, err error) {
	return e.link(ctx, loc, epic, link, false)
}

// PreviewLink is Link's every check with nothing written: changed says
// whether Link would change the record.
func (e Env) PreviewLink(ctx context.Context, loc Location, epic string, link bool) (core.Link, bool, error) {
	return e.link(ctx, loc, epic, link, true)
}

// A personal agent of a Hub links the Epic to its Hub, so every personal
// agent of the Hub shares it (core.LinkMatchesPersonal), naming itself the
// preferred one to ring; one of no Hub links its own session.
// Linking an Epic its Hub already has changes nothing. Unlinking removes
// every link that grants the caller the Epic: its Hub's and its session's.
func (e Env) link(ctx context.Context, loc Location, epic string, link, dryRun bool) (l core.Link, changed bool, err error) {
	rec, ok, err := e.agentIn(loc)
	if err != nil {
		return l, false, err
	}
	if !ok || !rec.Live() {
		return l, false, errors.New("no AMQ identity for this pane")
	}
	if rec.Role != core.PersonalRole {
		return l, false, fmt.Errorf("%w: only a %s agent links Epics, and %s is %q", ErrRefused, core.PersonalRole, rec.Handle, rec.Role)
	}
	if epic == "" || epic == rec.SessionID {
		return l, false, fmt.Errorf("%w: name an Epic session other than your own", ErrUsage)
	}
	me, err := e.gatewayEndpoint(rec)
	if err != nil {
		return l, false, err
	}
	l = core.Link{Hub: me.Hub, Personal: me.Session(), PreferredPersonal: rec.Handle, Epic: core.SessionKey{Server: rec.Server, SessionID: epic}, CreatedBy: rec.Handle, CreatedAt: e.Now().UTC()}
	if !link {
		held, err := e.linksFor(me, l.Epic)
		if err != nil {
			return l, false, err
		}
		if dryRun || len(held) == 0 {
			return l, len(held) > 0, nil
		}
		for _, h := range held {
			if _, err := e.Store.DeleteLink(h); err != nil {
				return l, true, err
			}
		}
		return held[0], true, nil
	}
	if !dryRun {
		unlock, err := e.Store.LockEpicLifecycle(ctx)
		if err != nil {
			return l, false, err
		}
		defer unlock()
	}
	held, err := e.linksFor(me, l.Epic)
	if err != nil {
		return l, false, err
	}
	if len(held) > 0 {
		return held[0], false, nil
	}
	on, err := e.rexOf(l.Epic.Server)
	if err != nil {
		return l, false, err
	}
	if err := e.checkLinkableEpic(ctx, on, epic); err != nil {
		return l, false, err
	}
	if dryRun {
		return l, true, nil
	}
	return l, true, e.Store.PutLink(l)
}

// linksFor is every recorded link that grants personal agent p the Epic
// epic (core.LinkMatchesPersonal).
func (e Env) linksFor(p core.Endpoint, epic core.SessionKey) ([]core.Link, error) {
	all, err := e.Store.Links()
	if err != nil {
		return nil, err
	}
	var out []core.Link
	for _, l := range all {
		if l.Epic == epic && core.LinkMatchesPersonal(l, p) {
			out = append(out, l)
		}
	}
	return out, nil
}

// linkedEpics is every Epic linked to personal agent p, once each, with the
// link that grants it (a Hub's before a session's).
func (e Env) linkedEpics(p core.Endpoint) ([]core.Link, error) {
	all, err := e.Store.Links()
	if err != nil {
		return nil, err
	}
	var out []core.Link
	seen := map[core.SessionKey]int{}
	for _, l := range all {
		if !core.LinkMatchesPersonal(l, p) {
			continue
		}
		if i, ok := seen[l.Epic]; ok {
			if out[i].Hub == "" && l.Hub != "" {
				out[i] = l
			}
			continue
		}
		seen[l.Epic] = len(out)
		out = append(out, l)
	}
	return out, nil
}

// personalLinked reports whether personal agent rec may reach the Epic
// session (core.LinkMatchesPersonal), on any server.
func (e Env) personalLinked(rec agent, session string) (bool, error) {
	me, err := e.gatewayEndpoint(rec)
	if err != nil {
		return false, err
	}
	links, err := e.linkedEpics(me)
	if err != nil {
		return false, err
	}
	for _, l := range links {
		if l.Epic.SessionID == session {
			return true, nil
		}
	}
	return false, nil
}

// LinksOf lists the links of the Personal agent in loc.
func (e Env) LinksOf(loc Location) ([]core.Link, error) {
	rec, ok, err := e.agentIn(loc)
	if err != nil || !ok {
		return nil, err
	}
	me, err := e.gatewayEndpoint(rec)
	if err != nil {
		return nil, err
	}
	return e.linkedEpics(me)
}

// sentHere reports whether rec sent h from where it is now: its provenance
// names rec's current placement, or, without provenance, it was created
// after rec's last move.
func (e Env) sentHere(rec agent, fileID string, h amq.Header) bool {
	if h.ID != "" && h.ID == fileID {
		var ac adapterContext
		h.ContextOf(store.ProvenanceContextKey, &ac)
		p, ok, _, err := e.lookupProvenance(fileID, ac.Token, rec.Handle, h.To)
		if err != nil {
			return false
		}
		if ok {
			now := rec.Endpoint()
			return p.From.Server == now.Server && p.From.SessionID == now.SessionID && p.From.Generation == now.Generation
		}
	}
	return rec.Fence.Generation == 0 || !h.Created.Before(rec.Fence.PlacedAt)
}

// consultantEndpoint is a consultant as the gateway sees it now: placed in
// its Hub session, a member of the Hub its launch receipt names, only while
// it is live there and its receipt is open; otherwise unplaced, so nothing
// new reaches it or leaves it (mail it sent before keeps its send-time
// provenance).
func (e Env) consultantEndpoint(rec agent, ep core.Endpoint) (core.Endpoint, error) {
	r, ok, err := e.consultOf(rec.Handle)
	if err != nil {
		return core.Endpoint{Handle: rec.Handle, Role: rec.Role}, err
	}
	if !ok || !r.Open() || !rec.Live() || !placed(rec) || rec.Server != ep.Server || rec.SessionID != ep.SessionID || r.SessionID != ep.SessionID {
		return core.Endpoint{Handle: rec.Handle, Role: rec.Role}, nil
	}
	ep.Hub = r.Hub
	return ep, nil
}

// consultOf is the newest receipt that names h as its consultant.
func (e Env) consultOf(h core.Handle) (store.ConsultReceipt, bool, error) {
	rs, err := e.Store.Consults()
	if err != nil {
		return store.ConsultReceipt{}, false, err
	}
	for i := len(rs) - 1; i >= 0; i-- {
		if rs[i].Handle == h {
			return rs[i], true, nil
		}
	}
	return store.ConsultReceipt{}, false, nil
}
