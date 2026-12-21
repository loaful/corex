package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/logs"
	"github.com/loaful/corex/internal/store"
)

// The Hub's ring: each entry of a Hub's inbox the bell rings for (rings)
// mails one live personal agent of that exact Hub, once, through the Hub's
// ring store (store.HubRing), never through hub notify's event records. A
// ring is journalled before amq can deliver it, pinned to its target:
//
//  1. Choose: the Epic's own personal agent while it runs, else the one the
//     user spoke to last, among the live, placed personal agents whose
//     session policy is the entry's exact HubKey and whose block Rex shows.
//  2. Attempt: the pinned target and the post's provenance token, written
//     after the provenance is pended and before amq runs (preparePost,
//     sendPending); a failed write posts nothing.
//  3. Deliver: the message id, written before the waker is ensured.
//  4. A retry of a record found attempted reconciles its pinned target
//     only: the token's copy in its sent box or inbox proves delivery;
//     anything else is unresolved and never posted again, since amq may
//     still deliver it. A post its writer saw return with no id and no copy
//     (AMQ.Post returns once amq's process is reaped) is a clean negative,
//     posted again to its pinned target while that lease runs.
//  5. A delivered ring whose target left with it unread is rung once more
//     for each other target (strandedRings), never removed from the
//     mailbox it was left in.
//
// Every ring runs under LockNotify, which hub notify holds too: no new
// lock order.

// Ring outcomes (ringOutcome.Status).
const (
	ringDelivered  = "delivered"
	ringSilent     = "silent"
	ringSuppressed = "suppressed"
	ringNoLive     = NotifyNoLivePersonal
	// ringFailed: a clean negative; a retry posts again.
	ringFailed = "failed"
	// ringUnresolved: a post that may still land; a retry only reconciles.
	ringUnresolved = "unresolved"
)

// ringOutcome is what one ring of an entry did.
type ringOutcome struct {
	Status    string
	To        core.Handle
	MessageID string
}

// settled reports whether the entry needs no more ringing.
func (o ringOutcome) settled() bool {
	return o.Status == ringDelivered || o.Status == ringSilent || o.Status == ringSuppressed
}

// ringHub rings a personal agent of x's Hub for x, an entry of its inbox,
// when the Hub's bell rings for it. A failure is reported, never returned:
// the inbox keeps the entry, and a sweep rings it later.
func (e Env) ringHub(ctx context.Context, x store.HubInboxEntry) {
	if _, err := e.ringFresh(ctx, x); err != nil {
		fmt.Fprintf(Diagnostics, "ring the Hub's personal agent for inbox entry %d: %v\n", x.Seq, err)
	}
}

// ringFresh is a producer's ring of x, the entry it just kept: agents
// whose panes are gone are collected first, so none is chosen.
func (e Env) ringFresh(ctx context.Context, x store.HubInboxEntry) (ringOutcome, error) {
	if b, _ := hubBell(x.Kind, x.Subject, x.AmendState); b == bellRing {
		// Failures are per record; the live check covers what it could not
		// settle. Before the lock: a departure it finishes may ring.
		_ = e.Collect(ctx)
	}
	return e.ringEntry(ctx, x, true)
}

// ringEntry rings for x once (the package comment's steps 1 to 4). fresh
// is a producer's ring of the entry it just kept, which may create the
// Hub's ring store with the cutoff just before it.
func (e Env) ringEntry(ctx context.Context, x store.HubInboxEntry, fresh bool) (ringOutcome, error) {
	if x.HubKey == "" || x.Seq == 0 || x.DedupeKey == "" {
		return ringOutcome{Status: ringSilent}, nil
	}
	b, known := hubBell(x.Kind, x.Subject, x.AmendState)
	if !known {
		fmt.Fprintf(Diagnostics, "inbox entry %d (%s %q) is of no kind the Hub's bell knows: it stays in the inbox, unrung\n", x.Seq, x.Kind, x.Subject)
	}
	if b == bellSilent {
		return ringOutcome{Status: ringSilent}, nil
	}
	own := e.ownProposal(x)
	unlock, err := e.Store.LockNotify(ctx)
	if err != nil {
		return ringOutcome{}, err
	}
	defer unlock()
	if _, err := e.ensureRingStore(x, fresh); err != nil {
		return ringOutcome{}, err
	}
	r, ok, err := e.Store.HubRing(x.HubKey, x.Seq, x.DedupeKey)
	if err != nil {
		return ringOutcome{}, err
	}
	if !ok {
		if n, ok, err := e.legacyRing(x); err != nil || ok {
			return ringOutcome{Status: ringDelivered, To: n.Handle, MessageID: n.MessageID}, err
		}
		r = store.HubRing{Hub: x.HubKey, Seq: x.Seq, DedupeKey: x.DedupeKey}
	}
	if own && r.State() == store.RingNone {
		r.Suppressed = store.RingOwnProposal
		if err := e.Store.PutHubRing(r); err != nil {
			return ringOutcome{}, err
		}
		return ringOutcome{Status: ringSuppressed}, nil
	}
	return e.ringLocked(ctx, x, r, false)
}

// ringLocked carries r, x's ring, on from its state; restrand rings a
// delivered one again (a stranded ring, checked by the caller). The caller
// holds LockNotify.
func (e Env) ringLocked(ctx context.Context, x store.HubInboxEntry, r store.HubRing, restrand bool) (ringOutcome, error) {
	last, _ := r.Last()
	switch r.State() {
	case store.RingSuppressed:
		return ringOutcome{Status: ringSuppressed}, nil
	case store.RingDelivered:
		if !restrand {
			return ringOutcome{Status: ringDelivered, To: last.Target.Handle, MessageID: last.MessageID}, nil
		}
	case store.RingAttempted:
		id, ok, err := e.ringCopy(last.Target.Handle, last.Token)
		if ok {
			r.Sends[len(r.Sends)-1].MessageID = id
			if err := e.Store.PutHubRing(r); err != nil {
				return ringOutcome{}, err
			}
			return ringOutcome{Status: ringDelivered, To: last.Target.Handle, MessageID: id}, nil
		}
		why := "its post may still land"
		if err != nil {
			why = "its target's mailbox could not be read whole (" + err.Error() + ")"
		}
		return ringOutcome{Status: ringUnresolved, To: last.Target.Handle},
			fmt.Errorf("the ring of inbox entry %d to %s is unresolved: %s, so it is not sent again (the entry stays in the Hub's inbox)", x.Seq, last.Target.Handle, why)
	}
	var target agent
	found := false
	if r.State() == store.RingClean {
		target, found = e.pinnedLive(last.Target, x.HubKey)
	}
	if !found {
		cands, err := e.hubPersonals(ctx, x.HubKey)
		if err != nil {
			return ringOutcome{}, err
		}
		cands = slices.DeleteFunc(cands, func(a agent) bool { return r.Rung(a.Handle) })
		target, found = e.ringTarget(cands, x)
	}
	if !found {
		return ringOutcome{Status: ringNoLive}, nil
	}
	return e.sendRing(ctx, x, r, target)
}

// sendRing posts x's ring to target, journalling it first (steps 2 and 3).
func (e Env) sendRing(ctx context.Context, x store.HubInboxEntry, r store.HubRing, target agent) (ringOutcome, error) {
	pp, err := e.preparePost(Outgoing{
		Op: core.Operation{Kind: core.OpNotify, System: true}, From: target.Handle, To: []core.Handle{target.Handle}, Source: ringSource(x),
		Args: []string{"--allow-self", "--kind", "status", "--notify", "wake", "--priority", "normal", "--labels", amq.SystemLabel,
			"--subject", "notify hub:" + strconv.FormatInt(x.Seq, 10), "--body", ringBody(x)},
	})
	if err != nil {
		return ringOutcome{}, fmt.Errorf("notify %s: %w", target.Handle, err)
	}
	send := store.RingSend{Target: ringPin(target), Token: pp.Token, At: e.Now().UTC()}
	if r.State() == store.RingClean {
		r.Sends[len(r.Sends)-1] = send
	} else {
		r.Sends = append(r.Sends, send)
	}
	i := len(r.Sends) - 1
	if err := e.Store.PutHubRing(r); err != nil {
		return ringOutcome{}, fmt.Errorf("journal the ring of inbox entry %d before posting it (nothing was posted): %w", x.Seq, err)
	}
	sent, _, perr := e.sendPending(ctx, pp)
	if sent.ID == "" {
		id, ok, cerr := e.ringCopy(target.Handle, pp.Token)
		if cerr != nil {
			// No copy was found, and none was proven absent: the send
			// stays attempted, never posted again.
			if perr == nil {
				perr = fmt.Errorf("amq returned no message id")
			}
			return ringOutcome{Status: ringUnresolved, To: target.Handle},
				fmt.Errorf("notify %s: %v; the ring of inbox entry %d is unresolved, since its mailbox could not be read whole: %w", target.Handle, perr, x.Seq, cerr)
		}
		if !ok {
			// amq's process is reaped and left no copy: nothing was
			// delivered, and a retry may post again.
			r.Sends[i].Clean = true
			if err := e.Store.PutHubRing(r); err != nil {
				return ringOutcome{Status: ringUnresolved, To: target.Handle}, fmt.Errorf("notify %s: %v; then recording that nothing was delivered: %w", target.Handle, perr, err)
			}
			if perr == nil {
				perr = fmt.Errorf("amq returned no message id")
			}
			return ringOutcome{Status: ringFailed, To: target.Handle}, fmt.Errorf("notify %s: %w", target.Handle, perr)
		}
		sent.ID = id
	}
	if perr != nil {
		// amq failed after delivering: the message stands.
		fmt.Fprintf(Diagnostics, "notify %s: delivered %s, then: %v\n", target.Handle, sent.ID, perr)
	}
	r.Sends[i].MessageID = sent.ID
	out := ringOutcome{Status: ringDelivered, To: target.Handle, MessageID: sent.ID}
	// The record first: a waker that fails to start must not make a retry
	// post again.
	if err := e.Store.PutHubRing(r); err != nil {
		return out, fmt.Errorf("delivered %s but could not record it (a retry finds it): %w", sent.ID, err)
	}
	if err := e.ensureWaker(ctx, target); err != nil {
		// The mail is in the inbox and recorded; the agent's next hook or
		// collection tells it.
		fmt.Fprintf(Diagnostics, "notify %s: the waker: %v\n", target.Handle, err)
	}
	return out, nil
}

// ringSource is the principal of x's ring: an Epic of the Hub, or, for a
// proposal (the only amendment that rings), the Operator who made it.
func ringSource(x store.HubInboxEntry) core.NotifySource {
	if x.Kind == store.InboxAmendment {
		return core.SourceOperator
	}
	return core.SourceEpic
}

// ringBody frames x's ring as data: the adapter's own words and a pointer
// to the entry, which the reader looks up.
func ringBody(x store.HubInboxEntry) string {
	summary := oneLine(x.Kind+" "+x.Subject+" from "+x.Epic, notifySummaryMax)
	seq := strconv.FormatInt(x.Seq, 10)
	return fmt.Sprintf("An Epic of your Hub wrote entry %s of the Hub's inbox (%s). Read it, a hand-back's report whole, with `corex hub inbox --since %s --limit 1`.\n",
		seq, summary, strconv.FormatInt(x.Seq-1, 10))
}

// ringPin is the target a ring to a pins: its handle and lease.
func ringPin(a agent) store.RingTarget {
	var epoch int64
	if a.lease != nil {
		epoch = a.lease.Epoch
	}
	return store.RingTarget{Handle: a.Handle, Epoch: epoch, Server: a.Server, SessionID: a.SessionID, Generation: a.Endpoint().Generation, Role: a.Role}
}

// pinnedLive is t's agent while it still runs the lease t pinned, in a
// session of hub.
func (e Env) pinnedLive(t store.RingTarget, hub core.HubKey) (agent, bool) {
	a, ok, err := e.agentOf(t.Handle)
	if err != nil || !ok || !a.Live() || a.lease.Epoch != t.Epoch || a.Server != t.Server || a.SessionID != t.SessionID || a.Role != core.PersonalRole {
		return agent{}, false
	}
	if h, err := e.hubOfSession(a.SessionID); err != nil || h != hub {
		return agent{}, false
	}
	return a, true
}

// hubPersonals is every live, placed personal agent of hub: its session's
// policy is hub exactly (never a directory it works in), on hub's server,
// in a block Rex still shows. Sorted by handle.
func (e Env) hubPersonals(ctx context.Context, hub core.HubKey) ([]agent, error) {
	recs, err := e.agents()
	if err != nil {
		return nil, err
	}
	var out []agent
	for _, r := range recs {
		if !r.Live() || r.Role != core.PersonalRole || !placed(r) || r.Server != hub.Server() {
			continue
		}
		h, err := e.hubOfSession(r.SessionID)
		if err != nil {
			return nil, err
		}
		if h != hub || !e.reachable(ctx, r) {
			continue
		}
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b agent) int { return strings.Compare(string(a.Handle), string(b.Handle)) })
	return out, nil
}

// reachable reports whether Rex still shows r's block; one it cannot show
// (gone, or its server unreachable) is reported and is no target.
func (e Env) reachable(ctx context.Context, r agent) bool {
	on, err := e.rexOf(r.Server)
	if err == nil {
		_, err = on.InspectBlock(ctx, r.BlockID)
	}
	if err != nil {
		fmt.Fprintf(Diagnostics, "notify: %s is not reachable: %v\n", r.Handle, err)
		return false
	}
	return true
}

// ringTarget picks x's target among cands: the Epic's own personal agent
// (epicOwner), else the one the user spoke to last.
func (e Env) ringTarget(cands []agent, x store.HubInboxEntry) (agent, bool) {
	owner, since := e.epicOwner(x)
	if a, ok := preferredTarget(cands, owner, since); ok {
		return a, true
	}
	return e.mostRecent(cands)
}

// ringCopy finds the message of h's mailbox (its sent copy, unread or read)
// that carries token, the provenance token of a ring to h, and whose
// provenance vouches for it: committed under its id with that token, or
// still pended under it. Its error says the scan could not finish (a box,
// a header, or a provenance it could not read), so the copy may be there:
// absence is proven only by a nil error. A message the scan lists and then
// cannot find was moved, unread to read, and the later box lists it.
func (e Env) ringCopy(h core.Handle, token string) (string, bool, error) {
	if h == "" || token == "" {
		return "", false, fmt.Errorf("a ring send with no target or no token")
	}
	for _, box := range []amq.Box{amq.BoxSent, amq.BoxUnread, amq.BoxDrained} {
		ids, err := amq.IDs(e.Paths.Root(), string(h), box)
		if err != nil {
			return "", false, fmt.Errorf("list %s's %s: %w", h, box, err)
		}
		for _, id := range ids {
			hdr, err := amq.ReadHeader(e.Paths.Root(), string(h), box, id)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return "", false, fmt.Errorf("read %s's message %s: %w", h, id, err)
			}
			if hdr.ID != id || core.Handle(hdr.From) != h {
				continue
			}
			var ac adapterContext
			if !hdr.ContextOf(store.ProvenanceContextKey, &ac) || ac.Token != token {
				continue
			}
			p, ok, err := e.Store.CommittedProvenance(id)
			if err != nil {
				return "", false, fmt.Errorf("read the provenance of %s: %w", id, err)
			}
			if ok && p.Token == token {
				return id, true, nil
			}
			pending, err := e.Store.HasPendingProvenance(token)
			if err != nil {
				return "", false, fmt.Errorf("read the pending provenance %s: %w", token, err)
			}
			if pending {
				return id, true, nil
			}
		}
	}
	return "", false, nil
}

// legacyRing is the notification an older version recorded for x's ring
// under hub notify's event id, read by its exact identity: an outside
// producer's event of that id names another ref, which never counts.
func (e Env) legacyRing(x store.HubInboxEntry) (store.Notification, bool, error) {
	n, ok, err := e.Store.Notification(hubInboxEventID(x))
	if err != nil || !ok {
		return store.Notification{}, false, err
	}
	if n.Ref != "hub:"+strconv.FormatInt(x.Seq, 10) || n.Hub != x.HubKey.Dir() || n.Personal != "" || n.MessageID == "" {
		return store.Notification{}, false, nil
	}
	return n, true, nil
}

// hubInboxEventID is the notification event id an older version rang
// entry x under (legacyRing).
func hubInboxEventID(x store.HubInboxEntry) string {
	return "hub-inbox:" + x.DedupeKey
}

// ensureRingStore reads x's Hub's ring store, creating it when there is
// none: its cutoff is just before x when fresh and x is the inbox's last
// entry (the producer's new entry rings), else the inbox's last seq, so
// nothing an older version kept is swept. The caller holds LockNotify.
func (e Env) ensureRingStore(x store.HubInboxEntry, fresh bool) (store.HubRingMeta, error) {
	m, ok, err := e.Store.HubRingMeta(x.HubKey)
	if err != nil || ok {
		return m, err
	}
	last, err := e.lastInboxSeq(x.HubKey.Dir())
	if err != nil {
		return m, err
	}
	cutoff := last
	if fresh && x.Seq >= last {
		cutoff = x.Seq - 1
	}
	return e.Store.EnsureHubRingMeta(x.HubKey, cutoff, e.Now())
}

// lastInboxSeq is the last seq of the Hub dir's inbox, 0 for none.
func (e Env) lastInboxSeq(dir string) (int64, error) {
	all, err := e.Store.HubInbox(dir)
	if err != nil || len(all) == 0 {
		return 0, err
	}
	return all[len(all)-1].Seq, nil
}

// epicState is whether an Epic may be rung: open, else closing (fenced, a
// close under way) or closed.
type epicState int

const (
	epicOpen epicState = iota
	epicClosing
	epicClosed
)

// epicStateOf reads session's state without a lock: its lifecycle and its
// closing fence.
func (e Env) epicStateOf(session string) (epicState, error) {
	lc, ok, err := e.Store.EpicLifecycle(session)
	if err != nil {
		return epicOpen, err
	}
	if ok && lc.State == store.EpicClosed {
		return epicClosed, nil
	}
	if _, closing, err := e.Store.ClosingOf(session); err != nil || closing {
		return epicClosing, err
	}
	return epicOpen, nil
}

// sweepHub rings every entry of hub's inbox after its ring store's settled
// seq that the bell rings for and that has no settled ring, for Epics
// neither closed nor closing; tracker (nil for one pass) bounds retries.
// An entry of a closed Epic is suppressed. The settled seq advances past
// the leading entries that need nothing more.
func (e Env) sweepHub(ctx context.Context, hub core.HubKey, tracker *attentionRingTracker) error {
	if hub == "" {
		return nil
	}
	m, ok, err := e.Store.HubRingMeta(hub)
	if err != nil {
		return err
	}
	if !ok {
		if m, err = e.createRingStore(ctx, hub); err != nil {
			return err
		}
	}
	entries, _, err := e.Store.QueryHubInbox(hub.Dir(), store.HubInboxQuery{Since: m.From()})
	if err != nil {
		return err
	}
	states := map[string]epicState{}
	active := map[string]struct{}{}
	settled, leading := m.From(), true
	for _, x := range entries {
		done := e.sweepEntry(ctx, hub, x, tracker, states, active)
		if leading && done {
			settled = x.Seq
		} else {
			leading = false
		}
	}
	tracker.prune(active)
	if settled <= m.SettledThrough {
		return nil
	}
	unlock, err := e.Store.LockNotify(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	return e.Store.SettleHubRings(hub, settled)
}

// createRingStore creates hub's ring store for a sweep: its cutoff is the
// inbox's last seq.
func (e Env) createRingStore(ctx context.Context, hub core.HubKey) (store.HubRingMeta, error) {
	unlock, err := e.Store.LockNotify(ctx)
	if err != nil {
		return store.HubRingMeta{}, err
	}
	defer unlock()
	last, err := e.lastInboxSeq(hub.Dir())
	if err != nil {
		return store.HubRingMeta{}, err
	}
	return e.Store.EnsureHubRingMeta(hub, last, e.Now())
}

// sweepEntry rings x for sweepHub and reports whether it needs nothing
// more: silent, settled, or of a closed Epic.
func (e Env) sweepEntry(ctx context.Context, hub core.HubKey, x store.HubInboxEntry, tracker *attentionRingTracker, states map[string]epicState, active map[string]struct{}) bool {
	if x.HubKey != hub || x.Seq == 0 || x.DedupeKey == "" {
		return true
	}
	if b, _ := hubBell(x.Kind, x.Subject, x.AmendState); b == bellSilent {
		return true
	}
	if tracker.settledRow(x.DedupeKey) {
		return true
	}
	st, ok := states[x.Epic]
	if !ok {
		var err error
		if st, err = e.epicStateOf(x.Epic); err != nil {
			fmt.Fprintf(Diagnostics, "sweep inbox entry %d: the state of %s: %v\n", x.Seq, x.Epic, err)
			return false
		}
		states[x.Epic] = st
	}
	switch st {
	case epicClosing:
		return false
	case epicClosed:
		if err := e.suppressClosed(ctx, x); err != nil {
			fmt.Fprintf(Diagnostics, "sweep inbox entry %d: %v\n", x.Seq, err)
			return false
		}
		return true
	}
	active[x.DedupeKey] = struct{}{}
	now := e.Now()
	if !tracker.canTry(x.DedupeKey, now) {
		return false
	}
	o, err := e.ringEntry(ctx, x, false)
	if err != nil {
		fmt.Fprintf(Diagnostics, "ring the Hub's personal agent for inbox entry %d: %v\n", x.Seq, err)
	}
	if o.settled() {
		tracker.settle(x.DedupeKey)
		return true
	}
	tracker.recordFailure(x.DedupeKey, now)
	return false
}

// suppressClosed records that x, an entry of a closed Epic, is never rung.
func (e Env) suppressClosed(ctx context.Context, x store.HubInboxEntry) error {
	unlock, err := e.Store.LockNotify(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	r, ok, err := e.Store.HubRing(x.HubKey, x.Seq, x.DedupeKey)
	if err != nil || ok && r.Terminal() {
		return err
	}
	if !ok {
		r = store.HubRing{Hub: x.HubKey, Seq: x.Seq, DedupeKey: x.DedupeKey}
	}
	r.Suppressed = store.RingEpicClosed
	return e.Store.PutHubRing(r)
}

// strandedRings rings again each delivered ring of hub whose target no
// longer runs the lease it was rung under while the ring waits unread in
// its inbox, for an open Epic: once for each other target, which is
// chosen as a new ring's is. The copy left behind stays where it is. A
// personal agent's arrival in hub or departure from it runs this.
func (e Env) strandedRings(ctx context.Context, hub core.HubKey) {
	rings, err := e.Store.HubRings(hub)
	if err != nil {
		fmt.Fprintf(Diagnostics, "stranded rings of %s: %v\n", hub, err)
		return
	}
	slices.SortFunc(rings, func(a, b store.HubRing) int { return int(a.Seq - b.Seq) })
	for _, r := range rings {
		if !e.stranded(r, hub) {
			continue
		}
		x, ok, err := e.Store.HubInboxBySeq(hub.Dir(), r.Seq)
		if err != nil || !ok || x.DedupeKey != r.DedupeKey {
			continue
		}
		if st, err := e.epicStateOf(x.Epic); err != nil || st != epicOpen {
			continue
		}
		if _, err := e.reringStranded(ctx, x); err != nil {
			fmt.Fprintf(Diagnostics, "ring stranded inbox entry %d again: %v\n", x.Seq, err)
		}
	}
}

// stranded reports whether r is a delivered ring whose target left the
// lease it was rung under with the ring still unread.
func (e Env) stranded(r store.HubRing, hub core.HubKey) bool {
	last, ok := r.Last()
	if !ok || r.State() != store.RingDelivered {
		return false
	}
	if _, live := e.pinnedLive(last.Target, hub); live {
		return false
	}
	_, err := amq.ReadHeader(e.Paths.Root(), string(last.Target.Handle), amq.BoxUnread, last.MessageID)
	return err == nil
}

// reringStranded rings x's stranded ring again under LockNotify, once its
// record still says so.
func (e Env) reringStranded(ctx context.Context, x store.HubInboxEntry) (ringOutcome, error) {
	unlock, err := e.Store.LockNotify(ctx)
	if err != nil {
		return ringOutcome{}, err
	}
	defer unlock()
	r, ok, err := e.Store.HubRing(x.HubKey, x.Seq, x.DedupeKey)
	if err != nil || !ok || !e.stranded(r, x.HubKey) {
		return ringOutcome{}, err
	}
	return e.ringLocked(ctx, x, r, true)
}

// personalMoved runs what a personal agent's arrival in or departure from
// its Hub owes the Hub's rings: the stranded ones rung again, and, on
// arrival, a sweep (in a process of its own: it is no hook's to wait on).
func (e Env) personalMoved(ctx context.Context, rec agent, arrived bool) {
	if rec.Role != core.PersonalRole || !placed(rec) {
		return
	}
	hub, err := e.hubOfSession(rec.SessionID)
	if err != nil || hub == "" {
		return
	}
	if arrived {
		if e.StartHubSweep != nil {
			if err := e.StartHubSweep(hub); err != nil {
				fmt.Fprintf(Diagnostics, "sweep the rings of %s: %v\n", hub, err)
			}
		}
		return
	}
	e.strandedRings(ctx, hub)
}

// HubSweep is the pass a personal agent's arrival in hub starts: agents
// whose panes are gone collected, the stranded rings rung again, then
// every entry still owed a ring.
func (e Env) HubSweep(ctx context.Context, hub core.HubKey) error {
	_ = e.Collect(ctx)
	e.strandedRings(ctx, hub)
	return e.sweepHub(ctx, hub, nil)
}

// spawnHubSweep starts HubSweep for hub in a process of its own
// (`corex __internal hub-sweep <server> <dir>`), logging to the Hub's
// sweep log.
func (e Env) spawnHubSweep(hub core.HubKey) error {
	logf, err := logs.Open(filepath.Join(e.Paths.Logs(), "hub-sweep.log"))
	if err != nil {
		return err
	}
	defer logf.Close()
	cmd := exec.Command(e.SelfBin, "__internal", "hub-sweep", hub.Server(), hub.Dir())
	cmd.Stdout, cmd.Stderr = logf, logf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start the Hub's ring sweep: %w", err)
	}
	return cmd.Process.Release()
}
