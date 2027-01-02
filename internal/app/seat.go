package app

import (
	"context"
	"strconv"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// seatActor is who takes an Epic or a task's result over: a seat of the Hub.
// A personal agent adopted in a Rex pane is a pane seat (pane:<handle>), with
// its handle and its session; a registered endpoint is a channel seat
// (channel:<id>), which has no agent record, no pane, and no handle, and
// which is live while the process its binding names runs (channelLive).
type seatActor struct {
	seat    core.Seat
	handle  core.Handle
	session string
	project core.Project
}

// actorOf is op as the seat that takes an Epic or a task's result over: the
// personal agent of a pane, or the registered endpoint of a channel. ok is
// false for a caller that is no seat.
func actorOf(op Operator) (seatActor, bool) {
	switch {
	case op.Personal():
		a := *op.Agent
		return seatActor{seat: core.PaneSeat(a.Handle), handle: a.Handle, session: a.SessionID, project: a.Project}, true
	case op.Channel():
		return seatActor{seat: core.ChannelSeat(op.Endpoint.ID)}, true
	}
	return seatActor{}, false
}

// owning is who owns an Epic or a task's result once the actor takes it over:
// the project a pane agent holds, else the actor's seat.
func (a seatActor) owning() epicOwner {
	if !a.project.IsZero() {
		return epicOwner{Project: a.project}
	}
	if a.seat.Kind() == "channel" {
		return epicOwner{Seat: a.seat}
	}
	return epicOwner{Handle: a.handle, Seat: a.seat}
}

// channel reports whether the actor is a channel seat.
func (a seatActor) channel() bool { return a.seat.Kind() == "channel" }

// name is the actor as a refusal names it: the pane agent's handle, or the
// channel seat.
func (a seatActor) name() string {
	if a.handle != "" {
		return string(a.handle)
	}
	return string(a.seat)
}

// seatOwner is o as a seatActor: a pane owner's agent, or a channel owner.
func (o epicOwner) actor() seatActor {
	if o.channel() {
		return seatActor{seat: o.Seat}
	}
	return seatActor{seat: o.seat(), handle: o.Handle}
}

// name is the owner as a refusal names it: the handle of a pane agent, else
// the seat a channel owner is (channel:<id>), which has no handle.
func (o epicOwner) name() string {
	if o.Handle != "" {
		return string(o.Handle)
	}
	return string(o.seat())
}

// channelLive reports whether the endpoint a channel seat names, in hub, is
// live: its binding is open and the process it bound still runs as the one it
// bound.
func (e Env) channelLive(hub core.HubKey, id string) (bool, error) {
	ep, ok, err := e.endpointOfHub(hub, id)
	if err != nil || !ok {
		return false, err
	}
	return endpointLive(ep), nil
}

// channelHears reports whether the endpoint a channel seat names, in hub, can
// hear now: it is live, and it does not report itself unreachable or held.
func (e Env) channelHears(hub core.HubKey, id string) (bool, error) {
	ep, ok, err := e.endpointOfHub(hub, id)
	if err != nil || !ok {
		return false, err
	}
	return endpointLive(ep) && (ep.Reachable == nil || *ep.Reachable) && ep.HoldReason == "", nil
}

// endpointOfHub is the endpoint id of the Hub hub, whichever way the Hub's
// directory is written: a seat's record is under its Hub's resolved path.
func (e Env) endpointOfHub(hub core.HubKey, id string) (store.Endpoint, bool, error) {
	dir := hub.Dir()
	if ep, ok, err := e.Store.EndpointOf(dir, id); err != nil || ok {
		return ep, ok, err
	}
	all, err := e.Store.SeatEndpoints()
	if err != nil {
		return store.Endpoint{}, false, err
	}
	for _, ep := range all {
		if ep.ID == id && sameHubDir(EndpointHubDir(ep), dir) {
			return ep, true, nil
		}
	}
	return store.Endpoint{}, false, nil
}

// endpointLive reports whether ep's binding in force is open and its process
// still runs as the one it bound.
func endpointLive(ep store.Endpoint) bool {
	b, ok := ep.Current()
	if !ok || ep.State != store.EndpointOpen || b.Process.PID <= 1 {
		return false
	}
	st, err := startTimeOf(b.Process.PID)
	return err == nil && st == b.Process.StartTime
}

// hubKeyFor is the Hub key of the Hub directory dir for an Epic session: the
// key of the link that put the Epic in that Hub, its Rex server included,
// else the lifecycle's, else the directory alone.
func (e Env) hubKeyFor(dir, session string) (core.HubKey, error) {
	if session != "" {
		links, err := e.linksToEpic(session)
		if err != nil {
			return "", err
		}
		for _, l := range links {
			if l.Hub != "" && sameHubDir(l.Hub.Dir(), dir) {
				return l.Hub, nil
			}
		}
		if lc, ok, err := e.Store.EpicLifecycle(session); err != nil {
			return "", err
		} else if ok && lc.Hub != "" && sameHubDir(lc.Hub.Dir(), dir) {
			return lc.Hub, nil
		}
	}
	return core.NewHubKey("", dir), nil
}

// Event names of the changes a channel seat reads from its Hub's journal: a
// message for it (seat_message: the Hub's inbox has an entry for the Epic it
// owns), and the Epic it owned moving to another seat (seat_taken). A channel
// seat has no mailbox and no pane, so the journal is how it is told.
const (
	eventSeatMessage = "seat_message"
	eventSeatTaken   = "seat_taken"
)

// noteSeatTaken records in the Hub's journal that session, an Epic that was a
// channel seat's, moved from that seat to the seat to, as ownership transfer
// rev of the Epic: each transfer is a note of its own, and the recovery of one
// transfer's note is the same note.
func (e Env) noteSeatTaken(ctx context.Context, hub core.HubKey, session string, from, to core.Seat, rev int64) error {
	return e.noteSeatEvent(ctx, hub, session, store.Change{Kind: store.JournalSeat, Event: eventSeatTaken,
		ToSeat: from, FromSeat: to, NoteKey: seatTakenKey(session, from, to, rev)})
}

// seatTakenKey is the stable identity of the note that the Epic session moved
// from seat from to seat to: the ownership transfer rev makes two transfers
// between the same seats two notes, the recovery of one transfer the same
// note, and the Epic names whose transfer it is — two Epics of one Hub count
// their transfers apart.
func seatTakenKey(session string, from, to core.Seat, rev int64) string {
	return eventSeatTaken + "|epic|" + session + "|" + string(from) + "|" + string(to) + "|" + strconv.FormatInt(rev, 10)
}

// taskTakenKey is the stable identity of the note that the result of the task
// seq moved from seat from to seat to at at: a task's own namespace, its
// occurrence the take that took it over.
func taskTakenKey(seq int64, from, to core.Seat, at time.Time) string {
	return eventSeatTaken + "|task|" + strconv.FormatInt(seq, 10) + "|" + strconv.FormatInt(at.UTC().UnixNano(), 10) + "|" + string(from) + "|" + string(to)
}

// seatMessageKey is the stable identity of the note that an inbox entry of seq
// and dedupe key waits for seat to: the ring's own identity, whatever outbox
// entry or cursor publishes it.
func seatMessageKey(to core.Seat, seq int64, dedupe string) string {
	return eventSeatMessage + "|" + string(to) + "|" + strconv.FormatInt(seq, 10) + "|" + dedupe
}

// noteSeatEvent publishes c, a seat event, to the Hub's journal: one line a
// channel seat reads with `corex hub watch`. Of an Epic (session named) it is
// a change of the Epic's state, committed with it and published from its
// outbox; of no Epic it is the journal's own line (store.AppendSeatEvent).
// c.NoteKey is the note's own identity: the journal keeps one line per key,
// so a note published again by a retry after its receipt was lost is found
// there and appended no second time.
func (e Env) noteSeatEvent(ctx context.Context, hub core.HubKey, session string, c store.Change) error {
	if hub.Dir() == "" {
		return nil
	}
	c.Kind = store.JournalSeat
	at := e.Now().UTC()
	if session == "" {
		_, err := e.Store.AppendSeatEvent(ctx, hub.Dir(), store.JournalEntry{At: at, Kind: store.JournalSeat, Event: c.Event, ToSeat: c.ToSeat, FromSeat: c.FromSeat, HubSeq: c.HubSeq, NoteKey: c.NoteKey})
		return err
	}
	st, err := e.Store.CommitEpicState(ctx, session, at, func(st *store.EpicState) error {
		st.Note(at, []string{hub.Dir()}, c)
		return nil
	})
	if err != nil {
		return err
	}
	return e.publishPending(ctx, st)
}
