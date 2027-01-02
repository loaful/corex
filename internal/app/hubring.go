package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/logs"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
)

// The Hub's ring: each entry of a Hub's inbox the bell rings for (rings) is
// heard once, by the live personal agent that owns its Epic or holds the project
// that does, or else waits for one. Its record is the Hub's ring
// store (store.HubRing). carryRing takes an entry as far as it goes:
//
//  1. Heard? A ring its target read, or holds unread while it still runs
//     the lease it was rung under, needs nothing more.
//  2. Choose: who hears for the Epic's owner (ownerOf, hearer): the agent
//     it names, or the holder of the project it names. Read again right before
//     each post, a retry included, while that agent is live and placed in a
//     session of the entry's exact HubKey and Rex shows its block
//     (liveOwner). No other agent is ever chosen, whoever the user spoke to
//     last.
//  3. Attempt: the pinned target and the post's provenance token, written
//     after the provenance is pended and before amq runs (preparePost,
//     sendPending); a failed write posts nothing.
//  4. Deliver: the message id, written before the waker is ensured.
//  5. A retry of a record found attempted reconciles its pinned target
//     only: the token's copy in its sent box or inbox proves delivery;
//     anything else is unresolved and never posted to it again, since amq
//     may still deliver it, nor to another while that target runs. A post
//     its writer saw return with no id and no copy (AMQ.Post returns once
//     amq's process is reaped) is a clean negative, which a retry posts
//     again.
//  6. Tell the user: an entry nobody heard is the user's to hear of
//     (tellUser): from the endpoint the human queue chose for it, while that
//     one takes it up, else from the desktop, the human endpoint that is
//     always there. It then waits in the Hub's inbox (store.HubWaits) until
//     an owner hears it or its Epic closes. An entry nobody heard when its
//     Epic closes is told the same way, and rings nobody. The desktop is
//     shown an entry once, recorded after it took the notice; it also shows
//     an entry for nobody, a message to the user its owner heard, and a post
//     that stays unresolved.
//
// A message to a project is of no Epic, and goes the same way to the project's
// holder (messageOwner). An entry for nobody (hub notify's, an answer to the
// user) has no one to ring: it is shown, and that is all it needs.
//
// Every ring and every notice runs under LockNotify.

// Ring outcomes (ringOutcome.Status).
const (
	ringDelivered  = "delivered"
	ringSilent     = "silent"
	ringSuppressed = "suppressed"
	// ringShown: an entry for nobody, shown on the desktop, all it needs.
	ringShown = "shown"
	// ringWaiting: nobody has heard the entry, and nobody can now.
	ringWaiting = "waiting"
	// ringFailed: a clean negative; a retry posts again.
	ringFailed = "failed"
	// ringUnresolved: a post that may still land; a retry only reconciles.
	ringUnresolved = "unresolved"
)

// ringRoute is what became of routing an entry to its owner, kept as the
// route_reason of the intervention that entry raised (routeProvesNoOwner).
// Only routeNoLiveOwner says there is no usable owner to hear it: waiting
// covers a closing Epic and an opening as well, and each has its own reason.
const (
	routeOwnerHeard   = "owner_heard"
	routeNoLiveOwner  = "no_live_owner"
	routeLookupFailed = "lookup_failed"
	routeOpeningOwner = "opening_owner"
	routeEpicClosing  = "epic_closing"
	routeEpicClosed   = "epic_closed"
	routeRingFailed   = "ring_failed"
	routeUnresolved   = "ring_unresolved"
	routeSuppressed   = "suppressed"
	routeShown        = "shown"
	routeSilent       = "silent"
)

// routeProvesNoOwner reports whether reason proves nobody could be rung for
// the entry: there is no live owner, and none may appear. Only an
// owner_then_human intervention escalates to the human queue for it. A lookup
// that could not be read (routeLookupFailed) proves nothing.
func routeProvesNoOwner(reason string) bool { return reason == routeNoLiveOwner }

// ringOutcome is what one ring of an entry did. Shown says the entry was
// shown on the user's desktop, now or before. Route says what became of
// routing it to its owner, and is kept as the route_reason of the
// intervention the entry raised.
type ringOutcome struct {
	Status string
	To     core.Handle
	// ToSeat is the channel seat a ring was kept for in the Hub's journal:
	// a channel seat has no mailbox and no pane, and hears through `hub
	// watch`.
	ToSeat    core.Seat
	MessageID string
	Shown     bool
	Route     string
	// Opening: nobody can hear the entry, and a Coordinator is opened for it.
	Opening bool
	// Unheard: no agent can hear the entry now, so the user is told (tellUser).
	// Untold is the agent that may be there all the same, when Rex could not
	// say.
	Unheard bool
	Untold  agent
	// LeftToEndpoint: an endpoint may still tell the user, so the desktop waits
	// (endpointGrace), and the next look decides again, whatever became of this
	// one's look at the owner.
	LeftToEndpoint bool
}

// settled reports whether the entry needs nothing more.
func (o ringOutcome) settled() bool {
	return o.Status == ringDelivered || o.Status == ringSilent || o.Status == ringSuppressed || o.Status == ringShown
}

// ringHub rings the owner of x's Epic for x, an entry of its Hub's inbox,
// or shows it on the desktop (carryRing), when the Hub's bell rings for it. A
// failure is reported, never returned: the inbox keeps the entry, and a sweep
// rings it later.
func (e Env) ringHub(ctx context.Context, x store.HubInboxEntry) {
	if _, err := e.ringFresh(ctx, x); err != nil {
		fmt.Fprintf(Diagnostics, "ring for inbox entry %d: %v\n", x.Seq, err)
	}
}

// ringLeadsWord is ringHub for what an Epic's lead says to the user. An entry
// left to an endpoint needs a look to come back for it, and the lead may end
// with no hook that starts the Hub's supervisor, so this does when none runs.
// The caller holds no lock.
func (e Env) ringLeadsWord(ctx context.Context, x store.HubInboxEntry) {
	e.ringHub(ctx, x)
	if err := e.ensureSupervisor(x.HubKey.Dir()); err != nil {
		fmt.Fprintf(Diagnostics, "%v\n", err)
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

// ringEntry carries x's ring on once (carryRing) and lists x as waiting while
// it is not settled. fresh is a producer's ring of the entry it just kept,
// which may create the Hub's ring store with the cutoff just before it. An
// entry that opens a Coordinator has the keeper started, with no lock held.
func (e Env) ringEntry(ctx context.Context, x store.HubInboxEntry, fresh bool) (ringOutcome, error) {
	o, err := e.ringOnce(ctx, x, fresh)
	if o.Opening {
		e.startProjectKeeper(ctx, x.HubKey.Dir())
	}
	if o.Route != "" && !o.Opening {
		// What became of the route to the entry's owner, on the intervention
		// the entry raised (noteInterventionRoute): an owner_then_human one
		// escalates to the human queue when no owner can hear it. Outside
		// LockNotify, which ringOnce held. A route that could not be read is
		// recorded too, and proves nothing.
		e.noteInterventionRoute(ctx, x, o)
	}
	if o.Unheard {
		// After the route: an occurrence it escalated has its delivery slot.
		var terr error
		o, terr = e.tellUser(ctx, x, o)
		err = errors.Join(err, terr)
	}
	return o, err
}

// endpointGrace is how long the desktop leaves an entry nobody heard to the
// endpoints the human queue chooses for it: from when the user was owed it
// (HubRing.OwedAt) until one begins the delivery, and again from the begin
// until it says that it went out. An endpoint that runs and does neither has
// told nobody, and the user is not left without the notice; one that does so
// later tells them a second time.
const endpointGrace = 30 * time.Second

// tellUser sees to it that the user hears of x, which no agent can hear (o):
// the one place that decides it, for an Epic's entry and a message alike. An
// endpoint that holds x's delivery slot has endpointGrace to tell them;
// without one, or once it let that pass, the desktop shows x, once. x waits
// on for an owner either way, but for a closed Epic's, whose ring is
// suppressed here once the user was told.
func (e Env) tellUser(ctx context.Context, x store.HubInboxEntry, o ringOutcome) (ringOutcome, error) {
	unlock, err := e.Store.LockNotify(ctx)
	if err != nil {
		return o, err
	}
	defer unlock()
	r, ok, err := e.Store.HubRing(x.HubKey, x.Seq, x.DedupeKey)
	if err != nil {
		return o, err
	}
	if !ok {
		r = store.HubRing{Hub: x.HubKey, Seq: x.Seq, DedupeKey: x.DedupeKey}
	}
	if r.State() == store.RingSuppressed {
		return ringOutcome{Status: ringSuppressed, Shown: !r.ShownAt.IsZero(), Route: routeSuppressed}, nil
	}
	if s, ok, err := e.heard(r); err != nil {
		return o, err
	} else if ok {
		// Rung by another process since.
		return ringOutcome{Status: ringDelivered, To: s.Target.Handle, MessageID: s.MessageID, Route: routeOwnerHeard}, e.Store.SetHubWait(x.HubKey, x.Seq, false)
	} else if !r.SeatedAt.IsZero() {
		return ringOutcome{Status: ringDelivered, ToSeat: r.Seat, Route: routeOwnerHeard}, e.Store.SetHubWait(x.HubKey, x.Seq, false)
	}
	closed := o.Route == routeEpicClosed
	if r.ShownAt.IsZero() {
		now := e.Now().UTC()
		told, until, err := e.endpointTells(x, cmp.Or(r.OwedAt, now))
		if err != nil {
			// A slot that cannot be read holds no notice back.
			fmt.Fprintf(Diagnostics, "the delivery slot of inbox entry %d: %v\n", x.Seq, err)
		}
		switch {
		case told:
			if !closed {
				return o, nil
			}
		case !closed && now.Before(until):
			if r.OwedAt.IsZero() {
				r.OwedAt = now
				if err := e.Store.PutHubRing(r); err != nil {
					return o, err
				}
			}
			o.LeftToEndpoint = true
			return o, nil
		default:
			why := noticeNoOwner
			switch {
			case closed:
				why = noticeClosed
			case o.Untold.Handle != "":
				why = noticeUnresolved
			}
			if shown, err := e.showEntry(ctx, x, &r, why, o.Untold); err != nil || !shown {
				return o, err
			}
		}
	}
	o.Shown = !r.ShownAt.IsZero()
	if !closed {
		return o, nil
	}
	r.Suppressed = store.RingEpicClosed
	if err := e.Store.PutHubRing(r); err != nil {
		return o, err
	}
	o.Status = ringSuppressed
	return o, e.Store.SetHubWait(x.HubKey, x.Seq, false)
}

// endpointTells reports whether an endpoint told the user of the occurrence x
// raised (its delivery was accepted), and, while one may still do so, until
// when the desktop leaves x, owed to the user since owed, to it. Both are zero
// when no endpoint does: x raised no occurrence (a message to a project), none
// can be told, the occurrence was resolved (no endpoint may report it any
// more), or the outcome is not known, which is no word that the user was told.
func (e Env) endpointTells(x store.HubInboxEntry, owed time.Time) (told bool, until time.Time, err error) {
	if x.Epic == "" {
		return false, time.Time{}, nil
	}
	st, ok, err := e.Store.EpicStateOf(x.Epic)
	if err != nil || !ok {
		return false, time.Time{}, err
	}
	src, hasSource := rowSource(x)
	for _, it := range st.Interventions {
		// An Epic of several Hubs has a row in each for one hand-back, and
		// the occurrence names the first.
		if !(hasSource && it.HasSource(src.Hub, src.StoreID, src.Seq)) &&
			!(x.Kind == store.InboxHandBack && it.Kind == store.InterventionHandBack && it.HandBackSeq == x.HandBackSeq) {
			continue
		}
		d := it.Delivery
		switch {
		case d == nil:
		case d.State == store.SlotAccepted:
			return true, time.Time{}, nil
		case it.Status != store.InterventionOpen:
		case d.State == store.SlotChosen:
			until = owed.Add(endpointGrace)
		case d.State == store.SlotBegun && d.BegunAt != nil:
			// A begin after the desktop's turn came buys no more time.
			until = owed.Add(endpointGrace)
			if d.BegunAt.Before(until) {
				until = d.BegunAt.Add(endpointGrace)
			}
		}
	}
	return false, until, nil
}

// ringOnce is ringEntry but for the keeper, the route, and the user.
func (e Env) ringOnce(ctx context.Context, x store.HubInboxEntry, fresh bool) (ringOutcome, error) {
	if x.HubKey == "" || x.Seq == 0 || x.DedupeKey == "" {
		return ringOutcome{Status: ringSilent, Route: routeSilent}, nil
	}
	b, known := hubBell(x.Kind, x.Subject, x.AmendState)
	if !known {
		fmt.Fprintf(Diagnostics, "inbox entry %d (%s %q) is of no kind the Hub's bell knows: it stays in the inbox, unrung\n", x.Seq, x.Kind, x.Subject)
	}
	if b == bellSilent {
		return ringOutcome{Status: ringSilent, Route: routeSilent}, nil
	}
	why := e.ringSuppression(x)
	unlock, err := e.Store.LockNotify(ctx)
	if err != nil {
		return ringOutcome{}, err
	}
	defer unlock()
	m, err := e.ensureRingStore(x, fresh)
	if err != nil {
		return ringOutcome{}, err
	}
	r, ok, err := e.Store.HubRing(x.HubKey, x.Seq, x.DedupeKey)
	if err != nil {
		return ringOutcome{}, err
	}
	if !ok {
		if n, ok, err := e.legacyRing(x); err != nil || ok {
			return ringOutcome{Status: ringDelivered, To: n.Handle, MessageID: n.MessageID, Route: routeOwnerHeard}, err
		}
		r = store.HubRing{Hub: x.HubKey, Seq: x.Seq, DedupeKey: x.DedupeKey}
	}
	if why != "" && r.State() == store.RingNone {
		r.Suppressed = why
		if err := e.Store.PutHubRing(r); err != nil {
			return ringOutcome{}, err
		}
	}
	if x.Seq <= m.From() {
		// A sweep reads it only while it is listed: listed before its record
		// changes, so a crash on the way loses nothing.
		if err := e.Store.SetHubWait(x.HubKey, x.Seq, true); err != nil {
			return ringOutcome{}, err
		}
	}
	o, err := e.carryRing(ctx, x, r)
	settled := o.settled()
	if err == nil && settled && tellsDesktop(x) {
		o.Shown, err = e.showToo(ctx, x)
		settled = o.Shown
	}
	return o, errors.Join(err, e.Store.SetHubWait(x.HubKey, x.Seq, !settled))
}

// showToo shows x, which its owner heard, on the desktop too. The caller holds
// LockNotify.
func (e Env) showToo(ctx context.Context, x store.HubInboxEntry) (shown bool, err error) {
	r, _, err := e.Store.HubRing(x.HubKey, x.Seq, x.DedupeKey)
	if err != nil {
		return false, err
	}
	return e.showEntry(ctx, x, &r, noticeEvent, agent{})
}

// carryRing carries r, x's ring, on from its state (the package comment's
// steps), reading every send it made: an owner that comes back may hold an
// earlier one. The caller holds LockNotify.
func (e Env) carryRing(ctx context.Context, x store.HubInboxEntry, r store.HubRing) (ringOutcome, error) {
	if r.State() == store.RingSuppressed {
		return ringOutcome{Status: ringSuppressed, Shown: !r.ShownAt.IsZero(), Route: routeSuppressed}, nil
	}
	waiting := ringOutcome{Status: ringWaiting}
	// waitingFor is waiting with the reason it waits: the Epic closing is
	// not a missing owner.
	waitingFor := func(route string) ringOutcome { return ringOutcome{Status: ringWaiting, Route: route} }
	if x.Epic == "" && messageOwner(x).none() {
		if shown, err := e.showEntry(ctx, x, &r, noticeEvent, agent{}); err != nil || !shown {
			return waiting, err
		}
		return ringOutcome{Status: ringShown, Shown: true, Route: routeShown}, nil
	}
	unresolved := map[int]error{} // by index in r.Sends
	for i, s := range r.Sends {
		if s.MessageID != "" || s.Clean {
			continue
		}
		id, ok, err := e.ringCopy(s.Target.Handle, s.Token)
		switch {
		case ok:
			r.Sends[i].MessageID = id
			if err := e.Store.PutHubRing(r); err != nil {
				return ringOutcome{}, err
			}
		case err != nil:
			unresolved[i] = fmt.Errorf("its target's mailbox could not be read whole (%w)", err)
		default:
			unresolved[i] = errors.New("its post may still land")
		}
	}
	if s, ok, err := e.heard(r); err != nil {
		return waiting, err
	} else if ok {
		return ringOutcome{Status: ringDelivered, To: s.Target.Handle, MessageID: s.MessageID, Route: routeOwnerHeard}, nil
	}
	st := epicOpen
	if x.Epic != "" {
		var err error
		if st, err = e.epicStateOf(x.Epic); err != nil {
			return waiting, fmt.Errorf("the state of %s: %w", x.Epic, err)
		}
	}
	switch st {
	case epicClosing:
		// Its close says next whether anyone may still be rung.
		return waitingFor(routeEpicClosing), nil
	case epicClosed:
		// The Epic is closed and nobody heard the entry: it rings nobody,
		// and is suppressed once the user was told (tellUser).
		return ringOutcome{Status: ringWaiting, Route: routeEpicClosed, Unheard: true}, nil
	}
	to, err := e.entryOwner(x)
	if err != nil {
		return waiting, err
	}
	if to.channel() {
		// A channel seat has no AMQ mailbox and no Rex pane: the Hub's
		// journal tells it, once. It reads the journal by its cursor, so the
		// event is kept whether or not its process runs now; the entry is
		// heard once the event is kept and the seat can hear it
		// (channelHears). Until then the user is told.
		if r.Seat == to.Seat && !r.SeatedAt.IsZero() {
			return ringOutcome{Status: ringDelivered, ToSeat: to.Seat, Route: routeOwnerHeard}, nil
		}
		if r.Seat != to.Seat {
			if err := e.noteSeatEvent(ctx, x.HubKey, x.Epic, store.Change{Event: eventSeatMessage, ToSeat: to.Seat, HubSeq: x.Seq,
				NoteKey: seatMessageKey(to.Seat, x.Seq, x.DedupeKey)}); err != nil {
				return ringOutcome{Status: ringWaiting, ToSeat: to.Seat, Route: routeLookupFailed}, err
			}
			r.Seat, r.SeatedAt = to.Seat, time.Time{}
			if err := e.Store.PutHubRing(r); err != nil {
				return ringOutcome{}, err
			}
		}
		hears, err := e.channelHears(x.HubKey, to.Seat.ChannelID())
		if err != nil {
			return waiting, err
		}
		if !hears {
			return ringOutcome{Status: ringWaiting, Route: routeNoLiveOwner, Unheard: true}, nil
		}
		r.SeatedAt = e.Now().UTC()
		if err := e.Store.PutHubRing(r); err != nil {
			return ringOutcome{}, err
		}
		return ringOutcome{Status: ringDelivered, ToSeat: to.Seat, Route: routeOwnerHeard}, nil
	}
	owner, live, err := e.hearer(x.HubKey, to, x.Seq)
	if err != nil {
		return waiting, err
	}
	if live {
		// Whether the owner can be reached now: a Rex read that fails says
		// nothing about the owner, so the route proves no missing owner. But
		// the owner is not rung, and the user is told that it may not know.
		ok, rerr := e.reachable(ctx, owner)
		if rerr != nil {
			return ringOutcome{Status: ringWaiting, Route: routeLookupFailed, Unheard: true, Untold: owner}, rerr
		}
		live = ok
	}
	for i, s := range r.Sends {
		atOwner := live && s.Target.At(owner.Endpoint())
		if why := unresolved[i]; why != nil {
			// A late copy may still reach a target that runs on, so no second
			// agent is rung beside it, a new owner included.
			target, runs := e.pinnedLive(s.Target, x.HubKey)
			if !runs && !atOwner {
				continue
			}
			if !runs {
				target = owner
			}
			shown, err := e.showEntry(ctx, x, &r, noticeUnresolved, target)
			return ringOutcome{Status: ringUnresolved, To: s.Target.Handle, Shown: shown, Route: routeUnresolved},
				errors.Join(fmt.Errorf("the ring of inbox entry %d to %s is unresolved: %w, so it is not sent again (the entry stays in the Hub's inbox)", x.Seq, s.Target.Handle, why), err)
		}
		if atOwner && s.MessageID != "" {
			// The owner is back where its copy waits for it, unless the
			// gateway took that copy from it: it came back once before, to a
			// project another held.
			gone, err := e.quarantinedFrom(s)
			if err != nil {
				return waiting, err
			}
			if !gone {
				return ringOutcome{Status: ringDelivered, To: owner.Handle, MessageID: s.MessageID, Route: routeOwnerHeard}, nil
			}
		}
	}
	if live {
		return e.sendRing(ctx, x, r, owner)
	}
	// An agent is opened first: the desktop hears of an entry only once nobody
	// comes for it.
	opening, oerr := e.opensCoordinator(x)
	if oerr != nil {
		fmt.Fprintf(Diagnostics, "whether inbox entry %d opens a Coordinator: %v\n", x.Seq, oerr)
		return ringOutcome{Status: ringWaiting, Route: routeLookupFailed, Unheard: true}, oerr
	}
	if opening {
		return ringOutcome{Status: ringWaiting, Opening: true, Shown: !r.ShownAt.IsZero(), Route: routeOpeningOwner}, nil
	}
	// No agent can hear it: the entry waits in the Hub's inbox, the
	// intervention it raised escalates to the human queue, and the user is
	// told (tellUser).
	return ringOutcome{Status: ringWaiting, Route: routeNoLiveOwner, Unheard: true}, nil
}

// heard is the send of r whose target heard it, or runs on and will.
func (e Env) heard(r store.HubRing) (store.RingSend, bool, error) {
	for _, s := range r.Sends {
		if s.MessageID == "" {
			continue
		}
		if left, err := e.leftUnread(s, r.Hub); err != nil || !left {
			return s, err == nil, err
		}
	}
	return store.RingSend{}, false, nil
}

// leftUnread reports whether s, a delivered send, was left unheard: its
// target no longer runs the lease it was rung under, and the message is still
// unread in its inbox, or was quarantined from it by the gateway after a move.
func (e Env) leftUnread(s store.RingSend, hub core.HubKey) (bool, error) {
	if _, live := e.pinnedLive(s.Target, hub); live {
		return false, nil
	}
	_, err := amq.ReadHeader(e.Paths.Root(), string(s.Target.Handle), amq.BoxUnread, s.MessageID)
	if err == nil {
		return true, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return false, fmt.Errorf("whether %s read %s: %w", s.Target.Handle, s.MessageID, err)
	}
	return e.quarantinedFrom(s)
}

// quarantinedFrom reports whether the gateway took s's message from its
// target unread.
func (e Env) quarantinedFrom(s store.RingSend) (bool, error) {
	_, err := os.Stat(e.Store.QuarantinedMessagePath(s.Target.Handle, s.MessageID))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, fmt.Errorf("whether %s was shown %s: %w", s.Target.Handle, s.MessageID, err)
	}
	return err == nil, nil
}

// sendRing posts x's ring to target, journalling it first (steps 2 and 3).
func (e Env) sendRing(ctx context.Context, x store.HubInboxEntry, r store.HubRing, target agent) (ringOutcome, error) {
	pp, err := e.preparePost(Outgoing{
		Op: core.Operation{Kind: core.OpNotify, System: true}, From: target.Handle, To: []core.Handle{target.Handle}, Source: ringSource(x),
		Args: []string{"--allow-self", "--kind", "status", "--notify", "wake", "--priority", "normal", "--labels", amq.SystemLabel,
			"--subject", ringSubject + strconv.FormatInt(x.Seq, 10), "--body", ringBody(x)},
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
			return ringOutcome{Status: ringUnresolved, To: target.Handle, Route: routeUnresolved},
				fmt.Errorf("notify %s: %v; the ring of inbox entry %d is unresolved, since its mailbox could not be read whole: %w", target.Handle, perr, x.Seq, cerr)
		}
		if !ok {
			// amq's process is reaped and left no copy: nothing was
			// delivered, and a retry may post again.
			r.Sends[i].Clean = true
			if err := e.Store.PutHubRing(r); err != nil {
				return ringOutcome{Status: ringUnresolved, To: target.Handle, Route: routeUnresolved}, fmt.Errorf("notify %s: %v; then recording that nothing was delivered: %w", target.Handle, perr, err)
			}
			if perr == nil {
				perr = fmt.Errorf("amq returned no message id")
			}
			return ringOutcome{Status: ringFailed, To: target.Handle, Route: routeRingFailed}, fmt.Errorf("notify %s: %w", target.Handle, perr)
		}
		sent.ID = id
	}
	if perr != nil {
		// amq failed after delivering: the message stands.
		fmt.Fprintf(Diagnostics, "notify %s: delivered %s, then: %v\n", target.Handle, sent.ID, perr)
	}
	r.Sends[i].MessageID = sent.ID
	out := ringOutcome{Status: ringDelivered, To: target.Handle, MessageID: sent.ID, Route: routeOwnerHeard}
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

// ringSubject starts the subject of a ring; the entry's seq follows.
const ringSubject = "notify hub:"

// ringSource is the principal of x's ring: an Epic of the Hub, or, for a
// proposal (the only amendment that rings), the Operator who made it. A
// message names none, which reads as corex: its sender is another agent more
// often than the user, and only the ring's body says which.
func ringSource(x store.HubInboxEntry) core.NotifySource {
	switch x.Kind {
	case store.InboxAmendment:
		return core.SourceOperator
	case store.InboxMessage:
		return ""
	}
	return core.SourceEpic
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
// session of hub, and holds the project it has, if any.
func (e Env) pinnedLive(t store.RingTarget, hub core.HubKey) (agent, bool) {
	a, ok, err := e.agentOf(t.Handle)
	if err != nil || !ok || !a.Live() || a.lease.Epoch != t.Epoch || a.Server != t.Server || a.SessionID != t.SessionID || !core.IsPersonal(a.Role) || a.offProject() {
		return agent{}, false
	}
	if h, err := e.hubOfSession(a.SessionID); err != nil || !inHub(h, hub) {
		return agent{}, false
	}
	return a, true
}

// inHub reports whether a session of the Hub h is of hub: hub exactly, or the
// same directory when hub names no Rex server (noticeHub).
func inHub(h, hub core.HubKey) bool {
	return h == hub || hub.Server() == "" && h != "" && h.Dir() == hub.Dir()
}

// entryOwner is whose x is: the project or agent a message names, else the owner
// of x's Epic.
func (e Env) entryOwner(x store.HubInboxEntry) (epicOwner, error) {
	if x.Kind == store.InboxMessage {
		return e.messageHearer(x)
	}
	return e.ownerOf(x.HubKey, x.Epic)
}

// liveOwner is who hears for the owner of the Epic session (hearer) while it
// can be rung: in a block Rex still shows. An error is Rex unreadable, which
// says nothing about the owner.
func (e Env) liveOwner(ctx context.Context, hub core.HubKey, session string) (agent, bool, error) {
	a, live, err := e.ownerOnRecord(hub, session)
	if err != nil || !live {
		return a, false, err
	}
	if a.Handle == "" {
		// A channel seat has no pane for Rex to be asked about: its liveness
		// is its endpoint's binding, which ownerOnRecord already read.
		return a, true, nil
	}
	ok, err := e.reachable(ctx, a)
	return a, ok, err
}

// ownerOnRecord is liveOwner by the records alone, whatever Rex shows.
func (e Env) ownerOnRecord(hub core.HubKey, session string) (agent, bool, error) {
	owner, err := e.ownerOf(hub, session)
	if err != nil {
		return agent{}, false, err
	}
	a, live, err := e.hearer(hub, owner, 0)
	if err != nil {
		return agent{}, false, fmt.Errorf("the owner of %s: %w", session, err)
	}
	return a, live, nil
}

// hearer is the personal agent that hears what reaches owner in hub, by the
// records: the holder of the project it is; while nobody holds the project,
// its Coordinator if one may come for the entry seq (coordinatorThere), else the
// personal agent that opened the Epic or last took it over; or the agent it
// names, which one that took the handle afresh after the record was made is not.
// seq is the inbox entry that wants it, 0 for none in view. It is live, and
// placed in a session whose policy is hub (inHub; never a directory it works
// in), on hub's server.
func (e Env) hearer(hub core.HubKey, owner epicOwner, seq int64) (a agent, live bool, err error) {
	if owner.none() {
		return agent{}, false, nil
	}
	if owner.channel() {
		// A channel seat has no agent record and no pane: it hears through
		// the Hub's journal, and it is live while the process its endpoint
		// bound runs.
		live, err = e.channelLive(hub, owner.Seat.ChannelID())
		return agent{}, live, err
	}
	if !owner.Project.IsZero() {
		recs, err := e.agents()
		if err != nil {
			return agent{}, false, err
		}
		if a, live = projectHolder(recs, owner.Project); !live {
			// Nobody holds the project: its Coordinator looks after it while
			// one can come; else the agent that opened the Epic hears it.
			there, err := e.coordinatorThere(owner.Project, seq)
			if err != nil || there || owner.Handle == "" {
				return agent{}, false, err
			}
			if a, live, err = e.agentOf(owner.Handle); err != nil || !live {
				return agent{}, false, err
			}
			if !owner.Since.IsZero() && a.FirstAdoptedAt.After(owner.Since) || a.offProject() {
				return agent{}, false, nil
			}
		}
	} else if a, live, err = e.agentOf(owner.Handle); err != nil {
		return agent{}, false, err
	} else if !owner.Since.IsZero() && a.FirstAdoptedAt.After(owner.Since) || a.offProject() {
		return agent{}, false, nil
	}
	if !live || !a.Live() || !core.IsPersonal(a.Role) || !placed(a) || hub.Server() != "" && a.Server != hub.Server() {
		return agent{}, false, nil
	}
	h, err := e.hubOfSession(a.SessionID)
	return a, err == nil && inHub(h, hub), err
}

// reachable reports whether Rex still shows r's block; one it cannot show
// (gone, or its server unreachable) is reported and is no target.
func (e Env) reachable(ctx context.Context, r agent) (bool, error) {
	on, err := e.rexOf(r.Server)
	if err != nil {
		return false, err
	}
	if _, err := on.InspectBlock(ctx, r.BlockID); err != nil {
		if errors.Is(err, rex.ErrNotFound) {
			// Rex answers, and the answer is that the block is gone: no
			// owner, affirmatively — not a lookup that could not be read.
			return false, nil
		}
		fmt.Fprintf(Diagnostics, "notify: %s is not reachable: %v\n", r.Handle, err)
		return false, err
	}
	return true, nil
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

// epicStateOf reads session's state without a lock: closed once either its
// committed EpicState or its lifecycle tombstone says closed (terminal even
// across a crash before projection), closing while its close fence stands,
// else open.
func (e Env) epicStateOf(session string) (epicState, error) {
	if st, ok, err := e.Store.EpicStateOf(session); err != nil {
		return epicOpen, err
	} else if ok && st.Lifecycle != nil && st.Lifecycle.State == store.EpicClosed {
		return epicClosed, nil
	}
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

// sweepHub carries on every entry of hub's inbox that nobody has heard yet,
// the notices of its directory included (noticeHub). A hand-back stored
// without its row gets the row first, and a row whose occurrence never
// committed to its Epic's state gets the occurrence (recoverInterventions).
// tracker (nil for one pass) spaces its retries.
func (e Env) sweepHub(ctx context.Context, hub core.HubKey, tracker *attentionRingTracker) error {
	if hub == "" {
		return nil
	}
	e.backfillHandBacks(ctx, hub, tracker)
	if tracker.dueRecovery(hub.Dir(), e.Now(), attentionRecoverEvery) {
		e.recoverInterventions(ctx, hub)
		e.reconcileProjection(ctx, hub)
	}
	active := map[string]struct{}{}
	err := e.sweepRings(ctx, hub, tracker, active)
	notices := noticeHub(hub.Dir())
	if _, ok, nerr := e.Store.HubRingMeta(notices); nerr != nil || ok {
		if nerr == nil {
			nerr = e.sweepRings(ctx, notices, tracker, active)
		}
		err = errors.Join(err, nerr)
	}
	tracker.prune(active)
	// The ceiling of an open intervention no re-ring moves (escalateDueInterventions).
	return errors.Join(err, e.escalateDueInterventions(ctx, hub, e.Now()))
}

// sweepRings is sweepHub for the ring store of hub: the entries after its
// settled seq, and those listed as waiting before it. The settled seq then
// passes every entry read, since each is settled or listed: none holds back
// the next. active collects the dedupe keys of those that ring.
func (e Env) sweepRings(ctx context.Context, hub core.HubKey, tracker *attentionRingTracker, active map[string]struct{}) error {
	m, ok, err := e.Store.HubRingMeta(hub)
	if err != nil {
		return err
	}
	if !ok {
		if m, err = e.createRingStore(ctx, hub); err != nil {
			return err
		}
	}
	waits, err := e.Store.HubWaits(hub)
	if err != nil {
		return err
	}
	since := m.From()
	if len(waits) > 0 {
		since = min(since, waits[0]-1)
	}
	entries, _, _, err := e.Store.HubInboxIn(ctx, hub.Dir(), store.HubInboxQuery{Since: since})
	if err != nil {
		return err
	}
	settled, passing := m.From(), true
	for _, x := range entries {
		_, listed := slices.BinarySearch(waits, x.Seq)
		if x.Seq <= m.From() && !listed {
			continue
		}
		if !e.sweepEntry(ctx, hub, x, tracker, active) && !listed {
			if err := e.listWaiting(ctx, hub, x.Seq); err != nil {
				fmt.Fprintf(Diagnostics, "sweep inbox entry %d: list it as waiting: %v\n", x.Seq, err)
				passing = false
			}
		}
		if passing && x.Seq > settled {
			settled = x.Seq
		}
	}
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

// listWaiting lists hub's entry seq as waiting under LockNotify. One another
// pass settled meanwhile is dropped by the next sweep.
func (e Env) listWaiting(ctx context.Context, hub core.HubKey, seq int64) error {
	unlock, err := e.Store.LockNotify(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	return e.Store.SetHubWait(hub, seq, true)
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

// sweepEntry carries x on for sweepHub and reports whether it needs nothing
// more.
func (e Env) sweepEntry(ctx context.Context, hub core.HubKey, x store.HubInboxEntry, tracker *attentionRingTracker, active map[string]struct{}) bool {
	if x.HubKey != hub || x.Seq == 0 || x.DedupeKey == "" {
		return true
	}
	if b, _ := hubBell(x.Kind, x.Subject, x.AmendState); b == bellSilent {
		return true
	}
	active[x.DedupeKey] = struct{}{}
	now := e.Now()
	if !tracker.canTry(x.DedupeKey, now) {
		return false
	}
	o, err := e.ringEntry(ctx, x, false)
	if err != nil {
		fmt.Fprintf(Diagnostics, "ring for inbox entry %d: %v\n", x.Seq, err)
	}
	if o.settled() && err == nil {
		tracker.settle(x.DedupeKey)
		return true
	}
	if o.LeftToEndpoint {
		// The desktop's turn comes on its own time: a failed look at the owner
		// does not put off the next one.
		return false
	}
	tracker.recordFailure(x.DedupeKey, now)
	return false
}

// strandedRings carries on each delivered ring of hub, and of the messages of
// its directory (noticeHub), that its target left unread (leftUnread), but for
// a closed Epic: to whoever hears it now when that is another agent, else onto
// the desktop. The copy left behind stays where it is. A personal agent's
// arrival in hub or departure from it runs this.
func (e Env) strandedRings(ctx context.Context, hub core.HubKey) {
	e.strandedIn(ctx, hub)
	if all := noticeHub(hub.Dir()); all != hub {
		e.strandedIn(ctx, all)
	}
}

// strandedIn is strandedRings for the ring store of hub alone.
func (e Env) strandedIn(ctx context.Context, hub core.HubKey) {
	rings, err := e.Store.HubRings(hub)
	if err != nil {
		fmt.Fprintf(Diagnostics, "stranded rings of %s: %v\n", hub, err)
		return
	}
	slices.SortFunc(rings, func(a, b store.HubRing) int { return cmp.Compare(a.Seq, b.Seq) })
	for _, r := range rings {
		last, _ := r.Last()
		if r.State() != store.RingDelivered {
			continue
		}
		if left, err := e.leftUnread(last, hub); err == nil && !left {
			continue
		}
		x, ok, err := e.Store.HubInboxAt(ctx, hub.Dir(), r.Seq)
		if err != nil || !ok || x.DedupeKey != r.DedupeKey {
			continue
		}
		if x.Epic != "" {
			if st, err := e.epicStateOf(x.Epic); err == nil && st == epicClosed {
				continue
			}
		}
		if _, err := e.ringEntry(ctx, x, false); err != nil {
			fmt.Fprintf(Diagnostics, "ring stranded inbox entry %d again: %v\n", x.Seq, err)
		}
	}
}

// personalMoved runs what a personal agent's arrival in or departure from
// its Hub owes the Hub's rings: the stranded ones rung again, and, on
// arrival, a sweep (in a process of its own: it is no hook's to wait on).
func (e Env) personalMoved(ctx context.Context, rec agent, arrived bool) {
	if !core.IsPersonal(rec.Role) || !placed(rec) {
		return
	}
	hub, err := e.hubOfSession(rec.SessionID)
	if err != nil || hub == "" {
		return
	}
	if arrived {
		e.projectTaken(ctx, rec)
		e.startHubSweep(hub)
		return
	}
	e.strandedRings(ctx, hub)
}

// startHubSweep starts HubSweep for hub in a process of its own, so its
// caller waits on no mail and no desktop.
func (e Env) startHubSweep(hub core.HubKey) {
	if hub == "" || e.StartHubSweep == nil {
		return
	}
	if err := e.StartHubSweep(hub); err != nil {
		fmt.Fprintf(Diagnostics, "sweep the rings of %s: %v\n", hub, err)
	}
}

// HubSweep is the pass a personal agent's arrival in hub, or the close of one
// of its Epics, starts: agents whose panes are gone collected, the stranded
// rings rung again, then every entry nobody has heard.
func (e Env) HubSweep(ctx context.Context, hub core.HubKey) error {
	_ = e.Collect(ctx)
	e.retryRefusedOpenings(ctx, hub.Dir())
	if waits, err := e.returnTasks(ctx, hub.Dir()); err != nil {
		fmt.Fprintf(Diagnostics, "the tasks of %s: %v\n", hub.Dir(), err)
	} else if len(waits) > 0 {
		e.startProjectKeeper(ctx, hub.Dir())
	}
	e.strandedRings(ctx, hub)
	return e.sweepHub(ctx, hub, nil)
}

// spawnHubSweep starts HubSweep for hub in a process of its own
// (`corex __internal hub-sweep <server> <dir>`), logging to the Hub's
// sweep log.
func (e Env) spawnHubSweep(hub core.HubKey) error {
	return e.spawnInternal("hub-sweep", hub.Server(), hub.Dir())
}

// spawnInternal starts `corex __internal verb args…` in a process of its own,
// which outlives this one, logging to verb's own log.
func (e Env) spawnInternal(verb string, args ...string) error {
	logf, err := logs.Open(filepath.Join(e.Paths.Logs(), verb+".log"))
	if err != nil {
		return err
	}
	defer logf.Close()
	cmd := exec.Command(e.SelfBin, append([]string{"__internal", verb}, args...)...)
	cmd.Stdout, cmd.Stderr = logf, logf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start %s: %w", verb, err)
	}
	return cmd.Process.Release()
}
