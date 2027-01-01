package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/fsutil"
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
	if core.IsPersonal(rec.Role) {
		if rec.Live() && placed(rec) && rec.Server == ep.Server && rec.SessionID == ep.SessionID {
			hub, err := e.hubOfSession(ep.SessionID)
			ep.Hub, ep.OffProject = hub, rec.offProject()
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
	id       string
	priority string
	passive  bool
	readable bool
	verdict  core.SenderVerdict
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
		Source:    p.Source,
	}
}

// judge decides whether reader may see a message it received, by what the
// adapter recorded at sending. A message whose embedded header id differs from
// its filename id, or that the adapter has no record of (sent with amq
// directly), is judged as an unverified send: its header's labels and sender
// name prove nothing, so it never reaches a personal or consultant agent and
// never names a sender (S3). A pending-only provenance record requires the
// send-time content digest to match and binds write-once to at most one
// concrete message id for admission (when claim is true), and still never
// names a sender (Committed == false).
func (e Env) judge(reader core.Endpoint, box amq.Box, fileID string, h amq.Header, links []core.Link, claim bool) (core.Decision, core.Endpoint, core.SenderVerdict, error) {
	j, err := e.judgeMessage(reader, box, fileID, h, links, claim)
	return j.d, j.from, j.verdict, err
}

// judgement is judge's answer with the provenance it was made from.
type judgement struct {
	d         core.Decision
	from      core.Endpoint
	verdict   core.SenderVerdict
	p         store.Provenance
	committed bool // p is the message's committed provenance
}

// judgeMessage is judge, also returning the provenance it judged by.
func (e Env) judgeMessage(reader core.Endpoint, box amq.Box, fileID string, h amq.Header, links []core.Link, claim bool) (judgement, error) {
	p, ok, committed, err := e.lookupProvenance(reader.Handle, box, fileID, h, claim)
	if err != nil {
		return judgement{}, err
	}
	if ok {
		d, from := decideByProvenance(reader, p, links)
		return judgement{d: d, from: from, verdict: senderVerdict(p, committed), p: p, committed: committed}, nil
	}
	from, err := e.endpointOf(core.Handle(h.From))
	if err != nil {
		return judgement{}, err
	}
	op := core.Operation{Kind: core.OpSend, Unverified: true}
	return judgement{d: core.CanExchange(from, reader, op, links), from: from, verdict: senderVerdict(p, false)}, nil
}

// decideByProvenance decides whether reader may see a message the adapter
// sent as p records, with links as they are.
func decideByProvenance(reader core.Endpoint, p store.Provenance, links []core.Link) (core.Decision, core.Endpoint) {
	op := p.Operation(reader.Handle)
	if op.Addressed == nil {
		// The adapter sent it to others: it is in this inbox by no send of
		// the adapter's.
		op.Addressed = &core.Endpoint{}
	}
	return core.CanExchange(p.From, reader, op, links), p.From
}

// lookupProvenance resolves message provenance for fileID in owner's box,
// preferring committed provenance (without reading the message body) and
// verifying the send-time content digest on any active pending record.
// Callers on read-only paths pass claim=false so lookups never write
// pending/<token>.id as a side effect.
func (e Env) lookupProvenance(owner core.Handle, box amq.Box, fileID string, h amq.Header, claim bool) (store.Provenance, bool, bool, error) {
	if fileID == "" || h.ID != fileID {
		return store.Provenance{}, false, false, nil
	}
	if p, ok, err := e.Store.CommittedProvenance(fileID); err != nil || ok {
		return p, ok, ok, err
	}
	var ac adapterContext
	if !h.ContextOf(store.ProvenanceContextKey, &ac) || ac.Token == "" {
		return store.Provenance{}, false, false, nil
	}
	hasPending, err := e.Store.HasPendingProvenance(ac.Token)
	if err != nil {
		return store.Provenance{}, false, false, err
	}
	if !hasPending {
		if p, ok, cerr := e.Store.CommittedProvenance(fileID); cerr != nil || ok {
			return p, ok, ok, cerr
		}
		return store.Provenance{}, false, false, nil
	}
	digest, err := e.contentDigestAt(owner, box, fileID)
	if err != nil {
		return store.Provenance{}, false, false, err
	}
	return e.Store.LookupProvenanceForMessage(fileID, ac.Token, core.Handle(h.From), h.To, digest, claim)
}

func (e Env) contentDigestAt(owner core.Handle, box amq.Box, fileID string) (string, error) {
	if owner == "" || box == "" || fileID == "" {
		return "", nil
	}
	hdr, body, err := amq.ReadMessageBody(e.Paths.Root(), string(owner), box, fileID)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if hdr.ID != fileID {
		return "", nil
	}
	return store.PendingContentDigest(hdr.Subject, hdr.Thread, body), nil
}

func (e Env) pendingSenderLive(p store.Provenance) bool {
	if p.SenderPID <= 0 || processGone(p.SenderPID) {
		return false
	}
	now := e.Now().UTC()
	return now.Sub(p.At) < pendingReminderGrace && !p.At.After(now.Add(time.Minute))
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
	parent, awaited, ok := remindsOf(h)
	if !ok || h.From != string(reader.Handle) {
		return false
	}
	reqHdr, reqOwner, reqBox, found := e.readReminderParentHeader(reader.Handle, awaited, parent)
	if !found || reqHdr.ID != parent || reqHdr.From != h.From || !slices.Equal(reqHdr.To, []string{string(awaited)}) {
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
	hasPending, err := e.Store.HasPendingProvenance(reqAC.Token)
	if err != nil || !hasPending {
		return false
	}
	digest, err := e.contentDigestAt(reqOwner, reqBox, reqHdr.ID)
	if err != nil {
		return false
	}
	reqProv, ok, err := e.Store.PendingProvenanceOf(reqHdr.ID, reqAC.Token, core.Handle(reqHdr.From), reqHdr.To, digest)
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

func (e Env) readReminderParentHeader(sender, recipient core.Handle, reqID string) (amq.Header, core.Handle, amq.Box, bool) {
	root := e.Paths.Root()
	if hdr, err := amq.ReadHeader(root, string(sender), amq.BoxSent, reqID); err == nil {
		return hdr, sender, amq.BoxSent, true
	}
	for _, box := range []amq.Box{amq.BoxUnread, amq.BoxDrained} {
		if hdr, err := amq.ReadHeader(root, string(recipient), box, reqID); err == nil {
			return hdr, recipient, box, true
		}
	}
	return amq.Header{}, "", "", false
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

// admitMail is admit for a hook about to tell rec of its mail: the messages
// it may tell of, none while a stop of rec's Epic stands. Those wait unread
// and unannounced, as inject keeps their doorbell.
func (e Env) admitMail(ctx context.Context, rec agent) ([]admitted, error) {
	kept, _, err := e.admitMailWithHeld(ctx, rec)
	if err != nil || len(kept) == 0 {
		return kept, err
	}
	if stopped, err := e.stopped(rec); err != nil {
		fmt.Fprintf(Diagnostics, "read whether the Epic of %s is stopped: %v\n", rec.Handle, err)
	} else if stopped {
		return nil, nil
	}
	return kept, nil
}

// admitMailWithHeld is admit, returning each kept message's header metadata
// and provenance verdict in one I/O pass, plus held unverified reminder-shaped
// candidates deferred while a live parent Env.post has not yet settled
// authoritative notice_id provenance (kept unread and unexposed).
//
// A message it admitted before by committed provenance is not read again
// while neither its file nor its provenance file has changed (the admission
// cache, store.AdmitCacheEntry): it is decided again from what was read,
// with the links and reader as they are now, and read in full only when
// that decision is not an allow.
func (e Env) admitMailWithHeld(ctx context.Context, rec agent) ([]admitted, []admitted, error) {
	root, h := e.Paths.Root(), string(rec.Handle)
	ids, err := amq.Unread(root, h)
	if err != nil {
		return nil, nil, err
	}
	cache := e.Store.AdmitCache(rec.Handle)
	if len(ids) == 0 {
		if len(cache) > 0 {
			_ = e.Store.PutAdmitCache(rec.Handle, nil)
		}
		return nil, nil, nil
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
	var cached []store.AdmitCacheEntry
	dirty := false
	inbox := amq.Inbox(root, h)
	for _, id := range ids {
		if c, ok := cache[id]; ok {
			if m, ok := e.admitCached(reader, links, filepath.Join(inbox, id+".md"), c); ok {
				kept, cached = append(kept, m), append(cached, c)
				continue
			}
		}
		var d core.Decision
		var from core.Endpoint
		var verdict core.SenderVerdict
		hdr, file, err := amq.ReadHeaderKeyed(root, h, amq.BoxUnread, id)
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
			j, err := e.judgeMessage(reader, amq.BoxUnread, id, hdr, links, true)
			if err != nil {
				return nil, nil, err
			}
			d, from, verdict = j.d, j.from, j.verdict
			if d.Allow && j.committed && hdr.ID == id {
				if c, ok := e.admitCacheEntry(id, hdr, file, j.p); ok {
					cached, dirty = append(cached, c), true
				}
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
			held = append(held, admitted{id: id, priority: hdr.Priority, passive: hdr.Passive(), readable: true})
			continue
		}
		quarantined, liveVerdict, err := e.quarantineFenced(ctx, rec, id, hdr, from, d)
		if err != nil {
			return nil, nil, err
		}
		if !quarantined {
			kept = append(kept, admitted{id: id, priority: hdr.Priority, passive: hdr.Passive(), readable: true, verdict: liveVerdict})
		}
	}
	if dirty || len(cached) != len(cache) {
		// Best effort, and only when it changed: the next gate reads the
		// files of whatever is missing from it.
		_ = e.Store.PutAdmitCache(rec.Handle, cached)
	}
	return kept, held, nil
}

// admitCached is the admission of the message at path from its cache entry
// c: while the message file and its committed provenance file are the
// versions c was read from, the decision made again from c's provenance
// with links and reader as they are now. ok is false when either file
// changed or the decision is not an allow; the gate then reads the files.
func (e Env) admitCached(reader core.Endpoint, links []core.Link, path string, c store.AdmitCacheEntry) (admitted, bool) {
	if k, err := fsutil.StatKey(path); err != nil || k != c.File {
		return admitted{}, false
	}
	if k, err := e.Store.ProvenanceFileKey(c.ID); err != nil || k != c.ProvenanceFile {
		return admitted{}, false
	}
	if d, _ := decideByProvenance(reader, c.Provenance, links); !d.Allow {
		return admitted{}, false
	}
	return admitted{id: c.ID, priority: c.Priority, passive: c.Passive, readable: true, verdict: senderVerdict(c.Provenance, true)}, true
}

// admitCacheEntry is the cache entry of message id, admitted by its
// committed provenance p from header hdr read from file version file: the
// provenance file is read once more for its version, and only a record
// equal to p is cached.
func (e Env) admitCacheEntry(id string, hdr amq.Header, file fsutil.FileKey, p store.Provenance) (store.AdmitCacheEntry, bool) {
	again, key, ok, err := e.Store.CommittedProvenanceKeyed(id)
	if err != nil || !ok || !reflect.DeepEqual(again, p) {
		return store.AdmitCacheEntry{}, false
	}
	return store.AdmitCacheEntry{ID: id, File: file, ProvenanceFile: key, Priority: hdr.Priority, Passive: hdr.Passive(), Provenance: p}, true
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
func (e Env) quarantineFenced(ctx context.Context, rec agent, id string, hdr amq.Header, from core.Endpoint, d core.Decision) (bool, core.SenderVerdict, error) {
	root, h := e.Paths.Root(), string(rec.Handle)
	reader, err := e.gatewayEndpoint(rec)
	if err != nil {
		return false, core.SenderVerdict{}, err
	}
	q := store.Quarantined{ID: id, Handle: rec.Handle, From: from, To: reader, Decision: d, At: e.Now().UTC()}
	if err := e.Store.PrepareQuarantine(q); err != nil {
		return false, core.SenderVerdict{}, fmt.Errorf("quarantine %s for %s: %w", id, h, err)
	}
	unlock, err := e.Store.LockLifecycle(ctx)
	if err != nil {
		return false, core.SenderVerdict{}, err
	}
	defer unlock()
	now, ok, err := e.agentOf(rec.Handle)
	if err != nil {
		return false, core.SenderVerdict{}, err
	}
	if !ok || !placedAsRead(now, rec) {
		_ = e.Store.DropQuarantineReason(rec.Handle, id)
		return false, core.SenderVerdict{}, errReaderMoved
	}
	liveReader, err := e.gatewayEndpoint(now)
	if err != nil {
		return false, core.SenderVerdict{}, err
	}
	updated := liveReader != q.To
	q.To = liveReader
	if d.Reason != core.ReasonUnreadableHeader {
		links, err := e.Store.Links()
		if err != nil {
			return false, core.SenderVerdict{}, err
		}
		again, liveFrom, liveVerdict, err := e.judge(liveReader, amq.BoxUnread, id, hdr, links, true)
		if err != nil {
			return false, core.SenderVerdict{}, err
		}
		if again.Allow {
			return false, liveVerdict, e.Store.DropQuarantineReason(rec.Handle, id)
		}
		if again != d || liveFrom != from {
			q.Decision, q.From = again, liveFrom
			updated = true
		}
	}
	if updated {
		// What decided changed meanwhile: the reason says what did.
		if err := e.Store.PrepareQuarantine(q); err != nil {
			return false, core.SenderVerdict{}, err
		}
	}
	if _, err := e.Store.MoveToQuarantine(filepath.Join(amq.Inbox(root, h), id+".md"), q); err != nil {
		return false, core.SenderVerdict{}, fmt.Errorf("quarantine %s for %s: %w", id, h, err)
	}
	fmt.Fprintf(Diagnostics, "quarantined %s for %s from %s: %s\n", id, h, hdr.From, q.Decision.Reason)
	return true, core.SenderVerdict{}, nil
}

// placedAsRead reports whether now, read again, is placed as rec was read:
// the same live placement (samePlacement), or for a departed record the
// same last place.
func placedAsRead(now, rec agent) bool {
	if rec.Live() {
		return samePlacement(now, rec)
	}
	return !now.Live() && now.Place == rec.Place && now.Fence.Equal(rec.Fence)
}

// ErrRefused is a send or read the gateway refused.
var ErrRefused = errors.New("refused by the gateway")

func refused(what string, d core.Decision) error {
	return refusal(fault.PermissionDenied, string(d.Reason), "%s (%s)", what, d.Reason)
}

// refusal is a refusal carrying its code and details.reason from where it
// is decided: its message says what was refused, and ErrRefused is its
// cause, so errors.Is still matches.
func refusal(code fault.Code, reason, format string, a ...any) *fault.Error {
	return fault.New(code, format, a...).WithCause(ErrRefused).With("reason", reason)
}

// refusedSend is refused for from's send to to, pointing a member that tried
// to mail a personal agent at the path that reaches one: an Epic lead's
// hand-back, which the Hub's inbox keeps and rings the personal agent for.
func refusedSend(from, to core.Endpoint, d core.Decision) error {
	err := refused(fmt.Sprintf("%s to %s", from.Handle, to.Handle), d)
	if d.Reason == core.ReasonPersonalOnly && core.IsPersonal(to.Role) && !core.IsPersonal(from.Role) {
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
	// Source is a system notify's principal (core.NotifySource), recorded
	// in its provenance for the reader's mail notice; "" otherwise.
	Source core.NotifySource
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

func (e Env) post(ctx context.Context, o Outgoing) (amq.Sent, []byte, error) {
	pp, err := e.preparePost(o)
	if err != nil {
		return amq.Sent{}, nil, err
	}
	return e.sendPending(ctx, pp)
}

// pendingPost is a post whose provenance is pended under Token, the one its
// message will carry: sendPending sends it. A caller that must journal the
// send before amq can deliver it (ringEntry) does so in between.
type pendingPost struct {
	Token string
	from  core.Endpoint
	p     store.Provenance
	verb  string
	args  []string
	o     Outgoing
}

// preparePost resolves o's recipients through the gateway and pends its
// provenance; nothing is sent.
func (e Env) preparePost(o Outgoing) (pendingPost, error) {
	from, err := e.endpointOf(o.From)
	if err != nil {
		return pendingPost{}, err
	}
	to := o.To
	verb, args := "send", []string{"--me", string(o.From)}
	var replyOrig amq.Header
	if o.ReplyTo != "" {
		verb = "reply"
		args = append(args, "--id", o.ReplyTo)
		orig, sender, err := e.answerable(o.From, o.ReplyTo)
		if err != nil {
			return pendingPost{}, err
		}
		if orig.hub.Seq != 0 {
			return pendingPost{}, fmt.Errorf("message %s came from the Hub, whose inbox keeps the answer; amq cannot carry it", o.ReplyTo)
		}
		replyOrig, to = orig.header, sender
	} else {
		args = append(args, "--to", joinHandles(to))
	}
	links, err := e.Store.Links()
	if err != nil {
		return pendingPost{}, err
	}
	token, err := newToken()
	if err != nil {
		return pendingPost{}, err
	}
	p := store.Provenance{
		Token: token, Op: o.Op.Kind, ControlRequestID: o.Op.ControlRequestID,
		System: o.Op.System, Hub: o.Op.Hub, Source: o.Source,
		HasFollowUp: o.HasFollowUp, HasNewsWithin: o.HasNewsWithin,
		SenderPID: os.Getpid(),
		From:      from, At: e.Now().UTC(),
	}
	if p.To, err = e.checkedRecipients(from, to, o, links); err != nil {
		return pendingPost{}, err
	}
	p.ContentSHA256 = pendingContentDigestForPost(o.From, p.To, o.ReplyTo != "", replyOrig, o.Args)
	ctxJSON, err := withToken(o.Context, p.Token)
	if err != nil {
		return pendingPost{}, err
	}
	if err := e.Store.PendProvenance(p); err != nil {
		return pendingPost{}, err
	}
	return pendingPost{Token: p.Token, from: from, p: p, verb: verb, args: append(args, "--context", string(ctxJSON)), o: o}, nil
}

// sendPending sends pp through amq: its id, once amq gives it, commits the
// pended provenance. AMQ.Post returns only once amq's process is reaped.
func (e Env) sendPending(ctx context.Context, pp pendingPost) (amq.Sent, []byte, error) {
	from, p, o := pp.from, pp.p, pp.o
	sent, out, err := e.AMQ.Post(ctx, e.Paths.Root(), pp.verb, append(append([]string(nil), pp.args...), o.Args...)...)
	if err != nil && sent.ID == "" {
		// amq may have failed after delivering (it delivers before it
		// writes the outbox copy): the copy carries the token and matches
		// the send-time content digest if it exists.
		if hdr, ok := e.sentHeaderWithToken(o.From, p.Token, endpointHandles(p.To), p.ContentSHA256); ok {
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

// pendingContentDigestForPost computes the send-time content digest of an
// Outgoing post from its parsed subject, thread (defaulting as amq does), and
// literal body.
func pendingContentDigestForPost(from core.Handle, to []core.Endpoint, isReply bool, orig amq.Header, args []string) string {
	var subject, thread, body string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		if !strings.HasPrefix(a, "-") {
			continue
		}
		name, value, inline := strings.Cut(strings.TrimLeft(a, "-"), "=")
		switch name {
		case "allow-empty", "allow-self", "strict", "json":
			continue
		}
		if !inline {
			if i+1 >= len(args) {
				break
			}
			i++
			value = args[i]
		}
		switch name {
		case "subject":
			subject = value
		case "thread":
			thread = value
		case "body":
			body = value
		}
	}
	subject = strings.TrimSpace(subject)
	thread = strings.TrimSpace(thread)
	if isReply {
		thread = orig.Thread
		if subject == "" {
			subject = amq.ReplySubject(orig.Subject)
		}
	} else if thread == "" && len(to) == 1 {
		thread = amq.P2PThread(string(from), endpointHandles(to))
	}
	return store.PendingContentDigest(subject, thread, []byte(body))
}

// sentHeaderWithToken finds the earliest message header in h's outbox whose
// filename matches its embedded id and whose sender, recipients, adapter
// context token, and (when provided) send-time content digest match the
// pending send.
func (e Env) sentHeaderWithToken(h core.Handle, token string, to []string, contentSHA256 string) (amq.Header, bool) {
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
		if !hdr.ContextOf(store.ProvenanceContextKey, &ac) || ac.Token != token {
			continue
		}
		if contentSHA256 != "" {
			digest, derr := e.contentDigestAt(h, amq.BoxSent, id)
			if derr != nil || digest != contentSHA256 {
				continue
			}
		}
		return hdr, true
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
func (e Env) mailAs(ctx context.Context, from, to core.Handle, kind, subject, body string, newsWithin time.Duration) error {
	args := []string{"--kind", kind, "--priority", "normal", "--subject", subject, "--body", body}
	if newsWithin > 0 {
		args = append(args, "--news-within", newsWithin.String())
	}
	_, _, err := e.post(ctx, Outgoing{Op: core.Operation{Kind: core.OpSend}, From: from, To: []core.Handle{to}, Check: true,
		HasNewsWithin: newsWithin > 0, Args: args})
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
	// hub is the Hub's inbox entry the message carries, when answerable found
	// it to be the Operator's.
	hub relayContext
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
		return refusal(fault.PermissionDenied, "refused", "%s has no record", reader)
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
	d, _, _, err := e.judge(ep, m.box, m.id, m.header, links, false)
	if err != nil {
		return err
	}
	if !d.Allow {
		return refused(fmt.Sprintf("%s reading %s", reader, m.id), d)
	}
	return nil
}

// answerable is message id of from's mailbox and whom a reply of from's to it
// goes to: its sender, or, for one from sent, its recipients. One the Operator
// wrote (orig.hub) has the Hub's inbox at its other end, and no agent (answerHub).
// A message from may not see now has none (exposed), nor has any other that
// corex sent in from's own name, a reminder it armed included: the reply would
// come back to from.
func (e Env) answerable(from core.Handle, id string) (orig located, to []core.Handle, err error) {
	orig, ok, err := e.findMessage(from, id)
	if err != nil {
		return orig, nil, err
	}
	if !ok {
		return orig, nil, fault.New(fault.NotFound, "no message %s in the mailbox of %s", id, from).With("kind", "message")
	}
	if err := e.exposed(from, orig); err != nil {
		return orig, nil, err
	}
	p, _, known, err := e.lookupProvenance(from, orig.box, id, orig.header, false)
	if err != nil {
		return orig, nil, err
	}
	if parent, awaited, ok := remindsOf(orig.header); ok && core.Handle(orig.header.From) == from {
		return orig, nil, refusal(fault.PermissionDenied, reasonMailFromCorex, "corex reminded you in your own name that %s has yet to answer %s, so a reply would come back to you: a reply to %s itself reaches %s", awaited, parent, parent, awaited).
			WithNext(`corex mail reply ` + parent + ` --body "<what to ask>" --notify wake`)
	}
	// Without its provenance, mail to itself is corex's when it is shaped as
	// corex's own: a sender may set the label, so that alone is no sign.
	system := known && p.System || !known && shapedByCorex(orig.header)
	if system && core.Handle(orig.header.From) == from && !slices.ContainsFunc(orig.header.To, func(t string) bool { return core.Handle(t) != from }) {
		if orig.header.ContextOf(relayContextKey, &orig.hub) && orig.hub.Seq > 0 {
			return orig, nil, nil
		}
		return orig, nil, noReplyToCorex(orig.header)
	}
	if orig.box == amq.BoxSent {
		return orig, handles(orig.header.To), nil
	}
	return orig, []core.Handle{core.Handle(orig.header.From)}, nil
}

// remindsOf is the message a reminder amq promoted (--follow-up,
// --news-within) is about and whom it awaits; ok is false for other mail. amq
// writes a reminder itself, in its reader's own name, so it carries no token of
// the adapter's; mail an agent sends itself does, whatever labels and context
// it was given.
func remindsOf(h amq.Header) (parent string, awaited core.Handle, ok bool) {
	var fu followUpNoticeContext
	var ac adapterContext
	if !slices.Equal(h.To, []string{h.From}) || !slices.Contains(h.Labels, "follow-up") ||
		h.ContextOf(store.ProvenanceContextKey, &ac) && ac.Token != "" ||
		!h.ContextOf("follow_up", &fu) || fu.RequestID == "" || fu.To == "" || !slices.Contains(h.Refs, fu.RequestID) {
		return "", "", false
	}
	return fu.RequestID, core.Handle(fu.To), true
}

// shapedByCorex reports whether h looks like mail corex sends in its reader's
// own name: its label, and the Operator's relay context or a doorbell's subject.
func shapedByCorex(h amq.Header) bool {
	var rc relayContext
	relayed := h.ContextOf(relayContextKey, &rc) && rc.Seq > 0
	return slices.Contains(h.Labels, amq.SystemLabel) && (relayed || strings.HasPrefix(h.Subject, "notify "))
}

// reasonMailFromCorex refuses a reply to mail corex sent in its reader's own
// name (a ring, a reminder): it names nobody who could read one.
const reasonMailFromCorex = "mail_from_corex"

// noReplyToCorex refuses a reply to h, which corex sent in its reader's own
// name, naming the command that reaches whom it is about.
func noReplyToCorex(h amq.Header) error {
	if seq, ok := strings.CutPrefix(h.Subject, ringSubject); ok {
		return refusal(fault.PermissionDenied, reasonMailFromCorex, "corex rang you in your own name for entry %s of the Hub's inbox, so a reply would come back to you: `corex hub reply` answers the entry's lead", seq).
			WithNext(`corex hub reply ` + seq + ` --body "<the answer>" --op-id <id>`)
	}
	return refusal(fault.PermissionDenied, reasonMailFromCorex, "corex sent you %q in your own name, so a reply would come back to you", h.Subject)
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
// agent of the Hub shares it (core.LinkMatchesPersonal), and it or the project
// it holds owns it when nobody else does (ownerOf); one of no Hub links its
// own session.
// Linking an Epic its Hub already has changes nothing. Unlinking removes
// every link that grants the caller the Epic: its Hub's and its session's.
func (e Env) link(ctx context.Context, loc Location, epic string, link, dryRun bool) (l core.Link, changed bool, err error) {
	l, changed, err = e.linkLocked(ctx, loc, epic, link, dryRun)
	if err != nil || dryRun || (!changed && !link) {
		return l, changed, err
	}
	// Link/Unlink can change the canonical supervisor owner of a Hub-less
	// Epic (or attach a secondary Hub needing local ring/journal recovery).
	// Start the responsible supervisor(s) AFTER releasing LockEpicLifecycle so
	// epic_lifecycle -> supervisor never enters the flock lock order. Even on
	// an idempotent link replay (changed == false), ensure coverage is live.
	if serr := e.ensureSupervisorForEpic(epic, ""); serr != nil {
		fmt.Fprintf(Diagnostics, "start supervisor for %s after link change: %v\n", epic, serr)
	}
	if link && l.Hub != "" {
		if serr := e.ensureSupervisor(l.Hub.Dir()); serr != nil {
			fmt.Fprintf(Diagnostics, "start supervisor for Hub %s after link: %v\n", l.Hub.Dir(), serr)
		}
	}
	return l, changed, nil
}

func (e Env) linkLocked(ctx context.Context, loc Location, epic string, link, dryRun bool) (l core.Link, changed bool, err error) {
	rec, ok, err := e.agentIn(loc)
	if err != nil {
		return l, false, err
	}
	if !ok || !rec.Live() {
		return l, false, errors.New("no AMQ identity for this pane")
	}
	if !core.IsPersonal(rec.Role) {
		return l, false, refusal(fault.PermissionDenied, "refused", "only a %s agent links Epics, and %s is %q", core.PersonalRole, rec.Handle, rec.Role)
	}
	if epic == "" || epic == rec.SessionID {
		return l, false, fmt.Errorf("%w: name an Epic session other than your own", ErrUsage)
	}
	me, err := e.gatewayEndpoint(rec)
	if err != nil {
		return l, false, err
	}
	by := rec.owning()
	l = core.Link{Hub: me.Hub, Personal: me.Session(), Project: by.Project.Name, PreferredPersonal: by.Handle, Seat: by.seat(), Epic: core.SessionKey{Server: rec.Server, SessionID: epic}, CreatedBy: rec.Handle, CreatedAt: e.Now().UTC()}
	if !dryRun {
		unlock, err := e.Store.LockEpicLifecycle(ctx)
		if err != nil {
			return l, false, err
		}
		defer unlock()
	}
	if !link {
		if err := e.refuseCoordinatedEpic(Operator{Agent: &rec, Loc: loc}, epic); err != nil {
			return l, false, err
		}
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
	if owner, err := e.ownerOf(l.Hub, epic); err != nil {
		return l, false, err
	} else if !owner.none() {
		// The Epic has its owner: a link shares it and takes nothing over.
		l.Project, l.PreferredPersonal, l.Seat = "", "", ""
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

// sentHere reports whether rec sent h from where it is now: its provenance
// names rec's current placement, or, without provenance, it was created
// after rec's last move.
func (e Env) sentHere(rec agent, fileID string, h amq.Header) bool {
	if h.ID != "" && h.ID == fileID {
		p, ok, _, err := e.lookupProvenance(rec.Handle, amq.BoxSent, fileID, h, false)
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
