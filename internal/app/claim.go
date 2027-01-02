package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// The human queue: one claim on an occurrence and one delivery slot.
//
// An owner_then_human occurrence opens with a claim offered to its owner under
// the occurrence's work epoch; the owner's `corex hub claim` makes it active,
// and while a claim stands the human queue is not pushed. Every escalation
// edge — an explicit `corex hub escalate`, a route that proves no owner, a
// ring to the owner that failed, the owner's seat departing, the owner's turn
// ending with the occurrence still open, and the ceiling passed — is one
// atomic commit of the Epic's state: the occurrence enters the human queue,
// its work epoch advances (a worker holding the epoch from before cannot
// dispose of it after: stale_work_epoch), its claim is cleared, a handoff is
// attached, and one delivery slot is chosen. Choosing the slot is not sending
// it: the endpoint's own begin CAS comes before anything leaves, and an
// attempt whose outcome is not known is reconciled as that attempt, never
// sent to a second endpoint.
//
// A human_only occurrence (a lead's question, a dialog wait, an amendment
// request) enters the human queue at T=0, with no offered claim before it.

const (
	// claimLeaseTTL is how long an offered or active claim stands. It bounds
	// the fault a holder that went away leaves, and is no contract: the
	// occurrence's ceiling (its hard deadline) is set when it opens and no
	// re-ring, heartbeat, or state read extends it.
	claimLeaseTTL = 180 * time.Second
	// deliverySlotTTL bounds one chosen slot: an endpoint that has not begun
	// the send by then leaves the slot to be chosen again. A slot that was
	// begun is never chosen again.
	deliverySlotTTL = 180 * time.Second
)

// The reasons a handoff records for an escalation no owner handed off (the
// handoff's By is handoffAutoBy then).
const (
	handoffAutoBy        = "corex"
	reasonCeiling        = "ceiling"
	reasonNoLiveOwner    = "no_live_owner"
	reasonRingFailed     = "ring_failed"
	reasonOwnerGone      = "owner_departed"
	reasonTurnEnded      = "turn_ended"
	reasonOwnerEscalated = "owner_escalated"
)

// claimPin is the identity of the owner an occurrence is offered to: its
// seat, and the binding that seat holds now — for a channel seat the
// generation of its endpoint binding in the Hub of that endpoint, for a pane
// seat the incarnation of the agent running its handle. A claim is taken up
// at that binding alone: another seat is not the offer's, and the same seat
// at another binding is another lease. The zero pin names no owner.
type claimPin struct {
	Seat core.Seat
	Gen  int
	Hub  string
	Inc  string
}

// openClaim is the claim an owner_then_human occurrence opens with: offered
// to its owner under the occurrence's work epoch, ending at its ceiling, and
// pinned to the binding the owner holds then (claimPin): another seat cannot
// take the offer up, and the owner's seat at another binding is another
// lease. nil when no owner can be pinned.
func openClaim(at time.Time, aud store.InterventionAudience, pin claimPin) *store.InterventionClaim {
	if pin.Seat == "" {
		return nil
	}
	if pin.Seat.Kind() != "channel" {
		pin.Hub = ""
	}
	c := &store.InterventionClaim{Seat: string(pin.Seat), Generation: pin.Gen, Hub: pin.Hub, Incarnation: pin.Inc, State: store.ClaimOffered,
		ExpiresAt: ptrTime(at.Add(claimLeaseTTL))}
	if aud.EscalateAt != nil {
		c.HardDeadline = ptrTime(*aud.EscalateAt)
	}
	return c
}

// humanEndpoints is the endpoints of the Hub directories dirs the delivery
// slot may pick: registered, open, a human surface, told about something
// (notify all or owned), bound to a live process, and neither reported
// unreachable nor held. Sorted by endpoint id, then by Hub, so the choice is
// deterministic.
func (e Env) humanEndpoints(dirs []string) ([]store.Endpoint, error) {
	var out []store.Endpoint
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		eps, err := e.Store.Endpoints(dir)
		if err != nil {
			return nil, err
		}
		for _, ep := range eps {
			if !slotReachable(ep) {
				continue
			}
			out = append(out, ep)
		}
	}
	slices.SortFunc(out, func(a, b store.Endpoint) int {
		if c := strings.Compare(a.ID, b.ID); c != 0 {
			return c
		}
		return strings.Compare(a.HubDir, b.HubDir)
	})
	return out, nil
}

// slotReachable reports whether the endpoint ep may be chosen for a delivery
// slot at all: open, a human surface, told about something, bound to a live
// process, and not reported unreachable or held. What the endpoint reports of
// itself (reachable, hold_reason) is the adapter's fact, never a platform
// probe of corex's own; an unknown reachability blocks nothing.
func slotReachable(ep store.Endpoint) bool {
	if ep.State != store.EndpointOpen || !ep.HumanSurface || ep.Notify == NotifyNone || !endpointLive(ep) {
		return false
	}
	if ep.Reachable != nil && !*ep.Reachable {
		return false
	}
	return ep.HoldReason == ""
}

// endpointOwns reports whether the endpoint ep is the seat an occurrence is
// the owner's: the seat its claim was offered to, or the owner it was routed
// to (a channel seat has no handle, so its target is the seat), in the Hub of
// the endpoint — an endpoint id is of one Hub, and an endpoint of another Hub
// with the same id is another seat. The owner the occurrence was opened with
// or routed to stands after an escalation clears the claim, so a slot chosen
// for an endpoint told what it owns keeps its owner across the escalation.
func endpointOwns(ep store.Endpoint, it store.Intervention) bool {
	seat := string(core.ChannelSeat(ep.ID))
	dir := EndpointHubDir(ep)
	owns := func(target, hub string) bool {
		return target == seat && hub != "" && sameHubDir(hub, dir)
	}
	if it.Claim != nil && owns(it.Claim.Seat, it.Claim.Hub) {
		return true
	}
	return owns(it.Audience.OwnerTarget, it.Audience.OwnerHub)
}

// slotRank is the notify scope ep is told the occurrence it in: 0 for an
// endpoint told everything of its Hub, 1 for one told what it owns while it
// is the occurrence's owner seat, and -1 for one that is not told of it at
// all. The same rank decides which slot is chosen and whether a slot chosen
// before still stands: an endpoint whose scope no longer covers the
// occurrence is no slot of it.
func slotRank(ep store.Endpoint, it store.Intervention) int {
	switch {
	case ep.Notify == NotifyAll:
		return 0
	case ep.Notify == NotifyOwned && endpointOwns(ep, it):
		return 1
	}
	return -1
}

// slotFor picks the one delivery slot of the occurrence it among the
// endpoints eps, at at: an endpoint told everything of its Hub first, then one
// told what it owns while it is the occurrence's owner seat; within that, the
// user's preference (Priority), then the endpoint the human was last at
// (LastHumanAt), then the endpoint's id. nil when no endpoint can be told.
// Each choice is another selection: the token the slot carries is what the
// begin CAS of that choice compares, so the begin of a choice chosen again
// sends nothing.
func slotFor(it store.Intervention, eps []store.Endpoint, at time.Time) *store.InterventionDelivery {
	best := -1
	for i := range eps {
		if slotRank(eps[i], it) < 0 {
			continue
		}
		if best < 0 || slotBefore(eps[i], eps[best], it) {
			best = i
		}
	}
	if best < 0 {
		return nil
	}
	ep := eps[best]
	return &store.InterventionDelivery{Hub: EndpointHubDir(ep), Endpoint: ep.ID, Generation: ep.Generation, Selection: newSelection(at),
		State: store.SlotChosen, ChosenAt: at, ExpiresAt: ptrTime(at.Add(deliverySlotTTL))}
}

// selectionSeq orders the selections one process makes, so two choices of one
// endpoint within one clock tick are still two choices.
var selectionSeq atomic.Uint64

// newSelection mints the token of one choice of a delivery slot: the random
// part tells it from the choices another process made, the counter from the
// ones this process made in the same tick.
func newSelection(at time.Time) string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "sel-" + strconv.FormatInt(at.UnixNano(), 36) + "-" + strconv.FormatUint(selectionSeq.Add(1), 36)
	}
	return hex.EncodeToString(b)
}

// slotBefore reports whether the endpoint a is chosen before b for the
// occurrence it: the notify scope first, then Priority (the higher first),
// then LastHumanAt (the more recent first), then the id and the Hub.
func slotBefore(a, b store.Endpoint, it store.Intervention) bool {
	ra, rb := 0, 0
	if a.Notify == NotifyAll {
		ra = 1
	}
	if b.Notify == NotifyAll {
		rb = 1
	}
	if ra != rb {
		return ra > rb
	}
	if a.Priority != b.Priority {
		return a.Priority > b.Priority
	}
	ta, tb := time.Time{}, time.Time{}
	if a.LastHumanAt != nil {
		ta = *a.LastHumanAt
	}
	if b.LastHumanAt != nil {
		tb = *b.LastHumanAt
	}
	if !ta.Equal(tb) {
		return ta.After(tb)
	}
	if a.ID != b.ID {
		return a.ID < b.ID
	}
	return EndpointHubDir(a) < EndpointHubDir(b)
}

// slotLapsed reports whether the chosen slot d has run out at at.
func slotLapsed(d store.InterventionDelivery, at time.Time) bool {
	return d.ExpiresAt != nil && at.After(*d.ExpiresAt)
}

// slotEligible reports whether the slot d still names an endpoint that can be
// told the occurrence it now: the same Hub, id, and generation among the
// endpoints eps, and one whose notify scope covers this occurrence — the same
// predicate slotFor picks by, so a slot is kept only while the choice would
// still be made.
func slotEligible(d *store.InterventionDelivery, it store.Intervention, eps []store.Endpoint) bool {
	for _, ep := range eps {
		if ep.ID == d.Endpoint && ep.Generation == d.Generation && sameHubDir(EndpointHubDir(ep), d.Hub) && slotRank(ep, it) >= 0 {
			return true
		}
	}
	return false
}

// reconcileDelivery is the sweep's work on an occurrence already in the human
// queue: a missing slot is chosen when an endpoint can be told, and a chosen
// slot whose endpoint can no longer be told (closed, revoked, another
// generation, unreachable, held) or whose lease ran out is chosen again, or
// dropped when no endpoint can be told. A begun, accepted, or uncertain
// attempt is pinned: it is never moved. It reports whether the slot changed.
func reconcileDelivery(x *store.Intervention, at time.Time, eps []store.Endpoint) bool {
	if x.Status != store.InterventionOpen || !x.Audience.EscalatedToHuman {
		return false
	}
	d := x.Delivery
	if d != nil && d.State != store.SlotChosen {
		return false
	}
	if d != nil && !slotLapsed(*d, at) && slotEligible(d, *x, eps) {
		return false
	}
	s := slotFor(*x, eps, at)
	if s == nil {
		if d == nil {
			return false
		}
		x.Delivery = nil
		return true
	}
	x.Delivery = s
	return true
}

// factualHandoff is the handoff corex commits for an escalation no owner
// handed off: what the occurrence says of itself, resting on the publication
// tuple the occurrence recorded when it opened (its hand-back, the digest of
// that report, and the grant revision it declared). A tuple the occurrence
// holds no digest for stays unknown: the grant head of the moment is never
// taken for the revision the evidence was verified against.
func factualHandoff(x store.Intervention, reason string) *store.InterventionHandoff {
	h := &store.InterventionHandoff{By: handoffAutoBy, Reason: reason, Summary: x.Summary, Choices: slices.Clip(x.Choices),
		HandBackSeq: x.HandBackSeq, HandBackDigest: x.HandBackDigest, GrantRevision: x.GrantRevision}
	if h.Summary == "" {
		h.Summary = x.Subject
	}
	return h
}

// escalateLocked is the one escalation edge of the open occurrence x, in the
// commit that reads it: the occurrence enters the human queue, its work epoch
// advances, its claim is cleared, a handoff is attached, and a delivery slot
// is chosen when none stands or the one chosen was never begun and its lease
// ran out. h is the owner's handoff, nil for an edge no owner handed off (a
// factual handoff is committed for it, from what the occurrence records of
// itself); a handoff that stands is never replaced by another owner's, and an
// automatic one is replaced by the owner's. It reports whether the occurrence
// entered the human queue now.
func escalateLocked(st *store.EpicState, x *store.Intervention, at time.Time, h *store.InterventionHandoff, slot func(store.Intervention) *store.InterventionDelivery) bool {
	if x.Status != store.InterventionOpen {
		return false
	}
	entered := false
	if !x.Audience.EscalatedToHuman {
		x.Audience.EscalatedToHuman = true
		// The Epic's work epoch is the monotonic token: every escalation of
		// any of its occurrences advances it in this same commit, so a
		// delivery claim taken under the epoch before is stale after it,
		// whichever occurrence escalated.
		next := epicWorkEpoch(*st) + 1
		x.WorkEpoch++
		st.WorkEpoch = next
		x.Claim = nil
		voidDeliveryClaim(st)
		entered = true
	}
	if h == nil {
		h = factualHandoff(*x, reasonCeiling)
	}
	if x.Handoff == nil || (x.Handoff.By == handoffAutoBy && h.By != handoffAutoBy) {
		x.Handoff = h
	}
	if slot != nil && (x.Delivery == nil || (x.Delivery.State == store.SlotChosen && slotLapsed(*x.Delivery, at))) {
		if s := slot(*x); s != nil {
			x.Delivery = s
		}
	}
	return entered
}

// occurrenceOf finds the occurrence id among the Epics of the Hub directory
// dir, and the Epic that holds it. An occurrence id is unique within its Epic
// alone (every Epic's first hand-back is hand_back:1), so session, the Epic it
// is of, is what addresses it: with session named, that Epic's occurrence is
// the one, or none is. Without it the id must be held by one Epic of the Hub;
// an id several hold is refused (several_epics) with the Epics that hold it.
// Every holder counts, whatever became of its occurrence or of the Epic (a
// closed Epic keeps its Hub): the one still open is not known to be the one
// the caller observed.
func (e Env) occurrenceOf(dir, session, id string) (string, store.Intervention, error) {
	none := store.Intervention{}
	if id == "" {
		return "", none, refusal(fault.FailedPrecondition, "no_occurrence", "an occurrence id is needed: what `epic state` names (lead_question:<occurrence>)")
	}
	if session != "" {
		ok, err := e.hubHoldsEpic(dir, session)
		if err != nil {
			return "", none, err
		}
		if !ok {
			return "", none, refused(fmt.Sprintf("the occurrence %s of %s in the Hub %s", id, session, dir), core.Decision{Reason: core.ReasonNotLinked})
		}
		st, _, err := e.Store.EpicStateOf(session)
		if err != nil {
			return "", none, err
		}
		x := st.Intervention(id)
		if x == nil {
			return "", none, refusal(fault.NotFound, "no_intervention", "the Epic %s has no occurrence %s", session, id).
				WithNext("corex epic state " + session)
		}
		return session, *x, nil
	}
	states, err := e.Store.EpicStates()
	if err != nil {
		return "", none, err
	}
	var found store.Intervention
	var holders []string
	for i := range states {
		x := states[i].Intervention(id)
		if x == nil {
			continue
		}
		ok, err := e.hubHoldsEpic(dir, states[i].SessionID)
		if err != nil {
			return "", none, err
		}
		if ok {
			found, holders = *x, append(holders, states[i].SessionID)
		}
	}
	switch len(holders) {
	case 0:
		return "", none, refusal(fault.NotFound, "no_intervention", "the Hub %s has no occurrence %s", dir, id).
			WithNext("corex epic state --all")
	case 1:
		return holders[0], found, nil
	}
	return "", none, refusal(fault.Conflict, "several_epics", "%d Epics of the Hub %s have an occurrence %s: name the Epic with --session", len(holders), dir, id).
		With("candidates", holders).
		WithHint("run the same command again with --session set to the Epic the occurrence was read from, one of details.candidates")
}

// hubHoldsEpic reports whether the Hub directory dir is one of the Epic
// session's, a closed Epic's included: its close takes its links away and
// archives them (ClosedLinks), so a Hub it was linked to held it as its own.
func (e Env) hubHoldsEpic(dir, session string) (bool, error) {
	dirs, err := e.hubTargets(session)
	if err != nil {
		return false, err
	}
	lc, _, err := e.Store.EpicLifecycle(session)
	if err != nil {
		return false, err
	}
	for _, l := range lc.ClosedLinks {
		dirs = append(dirs, e.linkHubDir(l))
	}
	return slices.ContainsFunc(dirs, func(d string) bool { return sameHubDir(d, dir) }), nil
}

// InterventionClaimRequest is what `corex hub claim` asks: the occurrence to
// claim, in the Hub named. Session is the Epic the occurrence is of; "" is the
// one Epic of the Hub that holds the id (occurrenceOf).
type InterventionClaimRequest struct {
	Hub        string
	Session    string
	Occurrence string
	DryRun     bool
}

// InterventionClaimResult is what became of the claim.
type InterventionClaimResult struct {
	Hub        string     `json:"hub"`
	Session    string     `json:"session"`
	Occurrence string     `json:"intervention"`
	Seat       core.Seat  `json:"seat,omitempty"`
	State      string     `json:"state"`
	WorkEpoch  int64      `json:"work_epoch"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
	Changed    bool       `json:"changed"`
	DryRun     bool       `json:"dry_run,omitempty"`
}

// ClaimIntervention claims an open occurrence for the caller's seat: the one
// claim on it becomes active under the occurrence's work epoch, and no other
// seat holds it while it stands. The offer an owner_then_human occurrence
// opens with names the owner's seat and the binding it holds then — for a
// channel seat the generation of its binding in the Hub of its endpoint, for
// a pane seat the incarnation of the agent running its handle: another seat
// may not take it up (claim_not_yours), and the same seat at another binding
// is another lease (stale_generation, stale_incarnation). The binding is read
// again at activation, under the lock of its Hub's seats for a channel seat,
// so a claim is never taken up at a binding that closed, was bound again, or
// departed since the caller resolved (stale_generation, stale_incarnation). A
// claim another seat holds that has not run out is a conflict
// (intervention_claimed); one whose lease ran out or whose seat is gone is
// taken under the next work epoch, so the holder before cannot use the epoch
// it held. A claim is never taken up past the occurrence's ceiling: the
// ceiling's escalation commits instead (intervention_escalated). An
// occurrence already in the human queue is intervention_escalated, and one
// resolved is already_resolved.
func (e Env) ClaimIntervention(ctx context.Context, getenv func(string) string, r InterventionClaimRequest) (InterventionClaimResult, error) {
	op, err := e.ResolveOperator(getenv)
	if err != nil {
		return InterventionClaimResult{}, err
	}
	dir, err := e.authorizeHub(op, CapIntervention, r.Hub)
	if err != nil {
		return InterventionClaimResult{}, err
	}
	if dir == "" {
		return InterventionClaimResult{}, refusal(fault.FailedPrecondition, "no_hub", "an occurrence is claimed within its Hub, and none was named").
			WithNext("corex hub list")
	}
	session, it, err := e.occurrenceOf(dir, r.Session, r.Occurrence)
	if err != nil {
		return InterventionClaimResult{}, err
	}
	pin := claimantPin(op)
	seat := pin.Seat
	res := InterventionClaimResult{Hub: dir, Session: session, Occurrence: it.ID, Seat: seat, State: claimState(it.Claim), WorkEpoch: it.WorkEpoch, DryRun: r.DryRun}
	if it.Status != store.InterventionOpen {
		return res, refusal(fault.Conflict, "already_resolved", "%s is resolved already (%s)", it.ID, it.ResolvedReason)
	}
	if it.Audience.EscalatedToHuman || it.Audience.Tier == store.TierHumanOnly {
		return res, refusal(fault.Conflict, "intervention_escalated", "%s is in the human queue: no owner's claim stands on it", it.ID)
	}
	if err := claimOfferRefuses(it, pin); err != nil {
		return res, err
	}
	if r.DryRun {
		return res, nil
	}
	targets, err := e.hubTargets(session)
	if err != nil {
		return res, err
	}
	eps, err := e.humanEndpoints(targets)
	if err != nil {
		return res, err
	}
	// A channel seat's binding is read again under the lock of its Hub's
	// seats, held across the commit: the endpoint's own transitions (a
	// close, a revoke, a binding opened again) cannot fall between the read
	// that judges the claim and the state record that keeps it.
	if seat.Kind() == "channel" && pin.Hub != "" {
		unlockSeats, err := e.Store.LockSeats(ctx, pin.Hub)
		if err != nil {
			return res, err
		}
		defer unlockSeats()
	}
	var changed bool
	var dueBy string
	st, err := e.Store.CommitEpicState(ctx, session, e.Now().UTC(), func(st *store.EpicState) error {
		now := e.Now().UTC()
		x := st.Intervention(it.ID)
		if x == nil || x.Status != store.InterventionOpen {
			return refusal(fault.Conflict, "already_resolved", "%s was resolved before the claim was taken", it.ID)
		}
		if x.Audience.EscalatedToHuman || x.Audience.Tier == store.TierHumanOnly {
			return refusal(fault.Conflict, "intervention_escalated", "%s entered the human queue before the claim was taken", it.ID)
		}
		// The escalation an ask commits in place of the claim it asked for:
		// the ceiling, the end of the turn that took the occurrence up, and
		// the departure of the owner's binding each commit the human-queue
		// transition instead, and the ask is refused intervention_escalated.
		escalate := func(reason string) error {
			dueBy = reason
			h := factualHandoff(*x, reason)
			if escalateLocked(st, x, now, h, func(cur store.Intervention) *store.InterventionDelivery { return slotFor(cur, eps, now) }) {
				st.Note(now, targets, store.Change{Kind: store.JournalUpsert, Event: "intervention_escalated", Escalated: []string{x.ID}})
			}
			return nil
		}
		// The ceiling: a claim taken up past it is no claim — the escalation
		// transition commits in its place, and the claim is refused.
		if x.Audience.EscalateAt != nil && !now.Before(*x.Audience.EscalateAt) {
			return escalate(reasonCeiling)
		}
		if err := claimOfferRefuses(*x, pin); err != nil {
			return err
		}
		if err := e.claimantStands(pin); err != nil {
			return err
		}
		// The turn the owner takes the occurrence up in: the one its ledger
		// says it is running now, if any. That very turn ending with the
		// occurrence still open escalates it; the end of any other turn
		// does not.
		turn, hasTurn := store.InterventionTurn{}, false
		if seat.Kind() == "pane" {
			turn, hasTurn = e.ownerTurnOf(seat.PaneHandle())
		}
		cur := x.Claim
		if cur != nil && cur.State == store.ClaimActive && cur.Seat != "" {
			// The end of the turn that took the occurrence up escalates it in
			// the claim's place, whichever seat asks: a retry of the holder
			// is no renewal and a contending claim is no replacement, and the
			// association stands until the escalation commits — another turn
			// does not replace it.
			if ended, err := e.ownerTurnEnded(*x); err != nil {
				return err
			} else if ended {
				return escalate(reasonTurnEnded)
			}
			// The owner's binding as the claim recorded it: a binding that
			// ended or was bound again is the owner's seat departed, and the
			// departure escalates before any replacement claim — whether the
			// sweep or a contending claim observes it first.
			live, err := e.bindingStands(claimPinOf(*cur))
			if err != nil {
				return err
			}
			if !live {
				return escalate(reasonOwnerGone)
			}
			if cur.Seat == string(seat) && cur.WorkEpoch == x.WorkEpoch {
				if cur.Generation != pin.Gen || seat.Kind() == "channel" && cur.Hub != "" && !sameHubDir(cur.Hub, pin.Hub) ||
					seat.Kind() == "pane" && cur.Incarnation != "" && cur.Incarnation != pin.Inc {
					return refusal(fault.Conflict, "stale_generation", "%s is claimed by %s at generation %d, and this binding is generation %d", x.ID, cur.Seat, cur.Generation, pin.Gen).
						With("generation", cur.Generation)
				}
				// The same lease taking its claim up again: the lease is
				// renewed when it ran out, and the turn it is taken up in is
				// the one that ends it.
				if claimLapsed(*cur, now) {
					cur.ExpiresAt, cur.ClaimedAt = ptrTime(now.Add(claimLeaseTTL)), ptrTime(now)
					changed = true
				}
				if hasTurn && !sameTurn(x.OwnerTurn, turn) {
					x.OwnerTurn = &turn
					changed = true
				}
				return nil
			}
			if !claimLapsed(*cur, now) {
				return refusal(fault.Conflict, "intervention_claimed", "%s is claimed by %s", x.ID, cur.Seat).With("owner", cur.Seat)
			}
			// The holder's lease ran out and its binding stands, with no
			// escalation trigger fired: another lease takes the occurrence
			// over under the next work epoch, so the holder before cannot
			// use the epoch it held.
			x.WorkEpoch++
		}
		hub, inc := "", ""
		if seat.Kind() == "channel" {
			hub = pin.Hub
		}
		if seat.Kind() == "pane" {
			inc = pin.Inc
		}
		c := &store.InterventionClaim{Seat: string(seat), Generation: pin.Gen, Hub: hub, Incarnation: inc, WorkEpoch: x.WorkEpoch, State: store.ClaimActive,
			ClaimedAt: ptrTime(now), ExpiresAt: ptrTime(now.Add(claimLeaseTTL))}
		if x.Audience.EscalateAt != nil {
			c.HardDeadline = ptrTime(*x.Audience.EscalateAt)
		}
		x.Claim = c
		if hasTurn {
			x.OwnerTurn = &turn
		} else {
			x.OwnerTurn = nil
		}
		changed = true
		st.Note(now, targets, store.Change{Kind: store.JournalUpsert, Event: "intervention_claimed", Updated: []string{x.ID}})
		return nil
	})
	if err != nil {
		return res, err
	}
	if err := e.publishPending(ctx, st); err != nil {
		return res, err
	}
	if x := st.Intervention(it.ID); x != nil {
		res.State, res.WorkEpoch = claimState(x.Claim), x.WorkEpoch
		if x.Claim != nil {
			res.ExpiresAt = x.Claim.ExpiresAt
		}
	}
	if dueBy != "" {
		return res, refusal(fault.Conflict, "intervention_escalated", "%s is in the human queue before the claim was taken (%s): no claim stands on it", it.ID, dueBy).
			With("escalated_by", dueBy)
	}
	res.Changed = changed
	return res, nil
}

// claimOfferRefuses refuses a claim that no offer stands for, and a seat that
// is not the one the offer names: the claim an occurrence opens with is
// pinned to its owner's seat and binding — for a channel seat the Hub of the
// endpoint and the generation of the binding it was offered under, for a pane
// seat the incarnation of the agent that ran its handle then. An occurrence
// that opened with no offer standing (no live owner to offer it to) has
// entered the human queue and is refused before this; a missing offer is
// never authority to activate. A claim already active is judged by the
// caller: renewed by its holder, refused or taken over by another.
func claimOfferRefuses(it store.Intervention, pin claimPin) error {
	c := it.Claim
	if c == nil || c.Seat == "" {
		return refusal(fault.Conflict, "no_offer", "%s has no offer standing: a claim is taken up only on the offer the occurrence opened with", it.ID)
	}
	if c.State == store.ClaimActive {
		return nil
	}
	seat := pin.Seat
	if c.Seat != string(seat) || seat.Kind() == "channel" && c.Hub != "" && !sameHubDir(c.Hub, pin.Hub) {
		return refusal(fault.Conflict, "claim_not_yours", "%s is offered to %s, not to %s", it.ID, c.Seat, seat).With("owner", c.Seat)
	}
	if seat.Kind() == "channel" && c.Generation != pin.Gen {
		return refusal(fault.Conflict, "stale_generation", "%s is offered to %s at generation %d, and this binding is generation %d", it.ID, c.Seat, c.Generation, pin.Gen).
			With("generation", c.Generation)
	}
	if seat.Kind() == "pane" && c.Incarnation != "" && c.Incarnation != pin.Inc {
		return refusal(fault.Conflict, "stale_incarnation", "%s is offered to %s as the agent of %s ran then, and this is another process of the handle", it.ID, c.Seat, seat.PaneHandle()).
			With("incarnation", c.Incarnation)
	}
	return nil
}

// claimantPin is the binding the Operator op takes a claim up at: its seat,
// and the binding that seat holds now — the generation and Hub of an
// endpoint's binding, or the incarnation of a pane agent's lease.
func claimantPin(op Operator) claimPin {
	pin := claimPin{Seat: op.Seat()}
	if op.Endpoint != nil {
		pin.Gen, pin.Hub = op.Endpoint.Generation, EndpointHubDir(*op.Endpoint)
	}
	if op.Agent != nil && op.Agent.lease != nil {
		pin.Inc = incarnationKey(op.Agent.lease.Incarnation)
	}
	return pin
}

// claimantStands revalidates the binding pin names as the stores hold it
// inside the commit: a channel seat's endpoint is open, bound at the same
// generation, and its process runs as the one it bound (the caller holds the
// seats lock of its Hub); a pane seat's handle is still run by the agent of
// that incarnation. A binding that ended since the caller resolved is no
// seat to take an offer up at.
func (e Env) claimantStands(pin claimPin) error {
	switch pin.Seat.Kind() {
	case "channel":
		if pin.Hub == "" {
			return refusal(fault.Conflict, "claim_not_yours", "%s names no Hub of its endpoint: an endpoint id is of one Hub", pin.Seat)
		}
		stands, err := e.bindingStands(pin)
		if err != nil {
			return err
		}
		if !stands {
			return refusal(fault.Conflict, "stale_generation", "the binding of %s is no longer the one this claim is taken up at: the endpoint is closed, revoked, or bound again", pin.Seat).
				With("generation", pin.Gen)
		}
	case "pane":
		if pin.Inc == "" {
			return nil
		}
		stands, err := e.bindingStands(pin)
		if err != nil {
			return err
		}
		if !stands {
			return refusal(fault.Conflict, "stale_incarnation", "the agent of %s is no longer the one this claim is taken up at: the pane's agent departed or is another process", pin.Seat.PaneHandle())
		}
	}
	return nil
}

// seatLive reports whether the seat s of the Hub hub is live now: a channel
// seat's endpoint binding open with its process running, a pane seat's agent
// lease live. A seat whose record names nothing live is not live.
func (e Env) seatLive(hub core.HubKey, s core.Seat) (bool, error) {
	switch s.Kind() {
	case "channel":
		return e.channelLive(hub, s.ChannelID())
	case "pane":
		a, ok, err := e.agentOf(s.PaneHandle())
		if err != nil || !ok {
			return false, err
		}
		return a.Live(), nil
	}
	return false, nil
}

// claimPinOf is the binding a claim record names, as the seat's identity is
// checked: the claim's own Hub and generation for a channel seat, its
// incarnation for a pane seat.
func claimPinOf(c store.InterventionClaim) claimPin {
	return claimPin{Seat: core.Seat(c.Seat), Gen: c.Generation, Hub: c.Hub, Inc: c.Incarnation}
}

// ownerPinOf is the binding an occurrence's owner stands at: the claim's own
// while the occurrence names one (an offer is a claim record too), else the
// owner it was opened with or routed to, in the Hub that owner is of.
func ownerPinOf(it store.Intervention) (claimPin, bool) {
	if it.Claim != nil && it.Claim.Seat != "" {
		return claimPinOf(*it.Claim), true
	}
	if s := core.Seat(it.Audience.OwnerTarget); s.Valid() {
		return claimPin{Seat: s, Hub: it.Audience.OwnerHub}, true
	}
	return claimPin{}, false
}

// bindingStands reports whether the seat of pin still stands at the very
// binding pin names: a channel seat's endpoint of pin.Hub is open, at
// pin.Generation, bound to a live process; a pane seat's handle is run by the
// agent of pin.Inc. It is the one identity check the claim of an offer, the
// conflict with a claim another seat holds, and the sweep's departure all
// read: a binding that ended, or was bound again, is the same ended binding
// to each, and a seat's liveness is its binding's, never a bare seat id's in
// whichever Hub happens to be swept.
func (e Env) bindingStands(pin claimPin) (bool, error) {
	switch pin.Seat.Kind() {
	case "channel":
		if pin.Hub == "" {
			return false, nil
		}
		ep, ok, err := e.Store.EndpointOf(pin.Hub, pin.Seat.ChannelID())
		if err != nil {
			return false, err
		}
		if !ok || ep.State != store.EndpointOpen || ep.Generation != pin.Gen || !endpointLive(ep) {
			return false, nil
		}
		return true, nil
	case "pane":
		a, ok, err := e.agentOf(pin.Seat.PaneHandle())
		if err != nil {
			return false, err
		}
		if !ok || a.lease == nil {
			return false, nil
		}
		if pin.Inc != "" {
			return incarnationKey(a.lease.Incarnation) == pin.Inc, nil
		}
		return a.Live(), nil
	}
	return false, nil
}

// ownerSeatOf is the seat an occurrence's owner is pinned to: the claim's
// seat while it names one, else the route's owner target when it is a seat.
func ownerSeatOf(it store.Intervention) core.Seat {
	if it.Claim != nil && it.Claim.Seat != "" {
		return core.Seat(it.Claim.Seat)
	}
	if s := core.Seat(it.Audience.OwnerTarget); s.Valid() {
		return s
	}
	return ""
}

// claimState is the state of the claim c, "" when there is none.
func claimState(c *store.InterventionClaim) string {
	if c == nil {
		return ""
	}
	return c.State
}

// sameHandoff and sameDelivery report whether two handoffs or delivery slots
// say the same thing.
func sameHandoff(a, b *store.InterventionHandoff) bool   { return sameJSON(a, b) }
func sameDelivery(a, b *store.InterventionDelivery) bool { return sameJSON(a, b) }

func sameJSON(a, b any) bool {
	x, err := json.Marshal(a)
	if err != nil {
		return false
	}
	y, err := json.Marshal(b)
	if err != nil {
		return false
	}
	return string(x) == string(y)
}

// claimLapsed reports whether the claim c has run out at at.
func claimLapsed(c store.InterventionClaim, at time.Time) bool {
	return c.ExpiresAt != nil && at.After(*c.ExpiresAt)
}

// InterventionEscalateRequest is what `corex hub escalate` asks: the
// occurrence, and the handoff the owner leaves the human queue. Session is the
// Epic the occurrence is of; "" is the one Epic of the Hub that holds the id
// (occurrenceOf).
type InterventionEscalateRequest struct {
	Hub        string
	Session    string
	Occurrence string
	Summary    string
	Choices    []string
	Blocked    []string
	Checks     []string
	ChecksOK   bool
	// HandBackSeq and HandBackDigest name the hand-back the handoff rests on:
	// the one the Epic published, and no other. When both are empty the
	// handoff rests on the occurrence's hand-back, or none.
	HandBackSeq    int
	HandBackDigest string
	DryRun         bool
}

// InterventionEscalateResult is what became of the escalation.
type InterventionEscalateResult struct {
	Hub        string                      `json:"hub"`
	Session    string                      `json:"session"`
	Occurrence string                      `json:"intervention"`
	WorkEpoch  int64                       `json:"work_epoch"`
	Escalated  bool                        `json:"escalated"`
	Handoff    *store.InterventionHandoff  `json:"handoff,omitempty"`
	Delivery   *store.InterventionDelivery `json:"delivery,omitempty"`
	Changed    bool                        `json:"changed"`
	DryRun     bool                        `json:"dry_run,omitempty"`
}

// EscalateIntervention hands an open occurrence to the human queue in one
// commit: its work epoch advances, its claim is cleared, the owner's handoff
// is attached, and one delivery slot is chosen. The handoff names the
// hand-back it rests on, which must be the one the Epic published
// (hand_back_mismatch), and the grant revision it was verified against (the
// Epic's head revision). A handoff that stands is never replaced: an
// occurrence already escalated keeps the handoff it entered the queue with,
// an automatic one only by the owner's. A worker holding the epoch from
// before the escalation cannot dispose of the occurrence afterwards.
func (e Env) EscalateIntervention(ctx context.Context, getenv func(string) string, r InterventionEscalateRequest) (InterventionEscalateResult, error) {
	op, err := e.ResolveOperator(getenv)
	if err != nil {
		return InterventionEscalateResult{}, err
	}
	dir, err := e.authorizeHub(op, CapIntervention, r.Hub)
	if err != nil {
		return InterventionEscalateResult{}, err
	}
	if dir == "" {
		return InterventionEscalateResult{}, refusal(fault.FailedPrecondition, "no_hub", "an occurrence is escalated within its Hub, and none was named").
			WithNext("corex hub list")
	}
	if strings.TrimSpace(r.Summary) == "" {
		return InterventionEscalateResult{}, refusal(fault.FailedPrecondition, "no_summary", "an escalation leaves a handoff: say what the human queue is asked (--summary)")
	}
	session, it, err := e.occurrenceOf(dir, r.Session, r.Occurrence)
	if err != nil {
		return InterventionEscalateResult{}, err
	}
	res := InterventionEscalateResult{Hub: dir, Session: session, Occurrence: it.ID, WorkEpoch: it.WorkEpoch, DryRun: r.DryRun}
	if it.Status != store.InterventionOpen {
		return res, refusal(fault.Conflict, "already_resolved", "%s is resolved already (%s)", it.ID, it.ResolvedReason)
	}
	hb, hasHB, err := e.Store.HandBack(session)
	if err != nil {
		return res, err
	}
	// The hand-back the handoff rests on: the one named, or the occurrence's
	// own; it must be the one the Epic published, and the digest must be that
	// hand-back's.
	seq, digest := r.HandBackSeq, r.HandBackDigest
	if seq == 0 {
		seq = it.HandBackSeq
	}
	if seq == 0 && hasHB && (digest != "" || it.HandBackSeq == 0) {
		seq = hb.Seq
	}
	if seq != 0 {
		if !hasHB || hb.Seq != seq {
			return res, refusal(fault.Conflict, "hand_back_mismatch", "%s's handoff names hand-back %d, and the Epic's published hand-back is %s", it.ID, seq, handBackSeqName(hb, hasHB)).
				With("hand_back_seq", seq)
		}
		if digest != "" && digest != hb.Digest {
			return res, refusal(fault.Conflict, "hand_back_mismatch", "%s's handoff names hand-back %d with another digest than the one the Epic published", it.ID, seq).
				With("hand_back_seq", seq)
		}
		digest = hb.Digest
	} else if digest != "" {
		return res, refusal(fault.Conflict, "hand_back_mismatch", "%s's handoff names a digest and no hand-back seq", it.ID)
	}
	at := e.Now().UTC()
	h := &store.InterventionHandoff{By: string(op.Seat()), Reason: reasonOwnerEscalated, Summary: r.Summary, Choices: slices.Clip(r.Choices), Blocked: slices.Clip(r.Blocked),
		Checks: slices.Clip(r.Checks), ChecksOK: r.ChecksOK, HandBackSeq: seq, HandBackDigest: digest}
	if r.DryRun {
		return res, nil
	}
	targets, err := e.hubTargets(session)
	if err != nil {
		return res, err
	}
	eps, err := e.humanEndpoints(targets)
	if err != nil {
		return res, err
	}
	var changed bool
	st, err := e.Store.CommitEpicState(ctx, session, at, func(st *store.EpicState) error {
		x := st.Intervention(it.ID)
		if x == nil || x.Status != store.InterventionOpen {
			return refusal(fault.Conflict, "already_resolved", "%s was resolved before it was escalated", it.ID)
		}
		before := *x
		h2 := *h
		// The evidence the handoff rests on, judged again inside the commit:
		// the hand-back named is the one the Epic published, and its declared
		// grant revision is the grant head as the state holds it now — a
		// hand-back a revision has since invalidated is stale evidence and is
		// refused, and one that holds keeps its own revision in the handoff.
		h2.GrantRevision = st.GrantRevision
		if h2.HandBackSeq != 0 {
			hb, has, err := e.Store.HandBack(session)
			if err != nil {
				return err
			}
			if !has || hb.Seq != h2.HandBackSeq || h2.HandBackDigest != "" && h2.HandBackDigest != hb.Digest {
				return refusal(fault.Conflict, "hand_back_mismatch", "%s's handoff names hand-back %d, and the Epic's published hand-back is %s", it.ID, h2.HandBackSeq, handBackSeqName(hb, has)).
					With("hand_back_seq", h2.HandBackSeq)
			}
			if hb.DeclaredRevision() != st.GrantRevision {
				return refusal(fault.Conflict, "stale_hand_back", "%s's handoff rests on hand-back %d, verified against grant revision %d, and the Epic's grant head is %d: the evidence is stale", it.ID, hb.Seq, hb.DeclaredRevision(), st.GrantRevision).
					With("grant_revision", st.GrantRevision)
			}
			h2.HandBackDigest, h2.GrantRevision = hb.Digest, hb.DeclaredRevision()
		}
		entered := escalateLocked(st, x, at, &h2, func(cur store.Intervention) *store.InterventionDelivery { return slotFor(cur, eps, at) })
		changed = entered || !sameHandoff(before.Handoff, x.Handoff) || !sameDelivery(before.Delivery, x.Delivery)
		if !changed {
			return nil
		}
		ev := "intervention_escalated"
		if !entered {
			ev = "intervention_handoff"
		}
		st.Note(at, targets, store.Change{Kind: store.JournalUpsert, Event: ev, Escalated: []string{x.ID}, Updated: []string{x.ID}})
		return nil
	})
	if err != nil {
		return res, err
	}
	if err := e.publishPending(ctx, st); err != nil {
		return res, err
	}
	res.Changed = changed
	if x := st.Intervention(it.ID); x != nil {
		res.WorkEpoch, res.Escalated, res.Handoff, res.Delivery = x.WorkEpoch, x.Audience.EscalatedToHuman, x.Handoff, x.Delivery
	}
	return res, nil
}

// handBackSeqName is the Epic's published hand-back as a refusal names it.
func handBackSeqName(hb store.HandBack, has bool) string {
	if !has {
		return "none"
	}
	return "hand-back " + strconv.Itoa(hb.Seq)
}

// DeliveryRequest is what `corex hub delivery` asks: the occurrence whose
// delivery slot the caller's endpoint is working, and what it says of the
// attempt. Session is the Epic the occurrence is of; "" is the one Epic of the
// Hub that holds the id (occurrenceOf).
type DeliveryRequest struct {
	Hub        string
	Session    string
	Occurrence string
	// State is what the endpoint says of the attempt: begun (the begin CAS:
	// the slot is still the choice the endpoint observed — the same
	// Selection, endpoint, generation, and Hub — the occurrence is still
	// open, the slot has not run out, the endpoint is still one the slot
	// may pick (reachable, unheld, its notify scope covering the
	// occurrence), and its binding is still the generation the slot was
	// chosen under, before anything leaves), accepted (it went out; Ref is
	// the endpoint's own reference), or uncertain (it may have gone out and
	// the endpoint cannot say: the same attempt is reconciled, never sent
	// again to a second endpoint, and an attempt reported uncertain may be
	// confirmed accepted later).
	State string
	// Selection is the token of the slot the endpoint observed, which the
	// begin compares: a slot chosen again since (its lease ran out, its
	// endpoint could not be told, its facts changed) is another choice, and
	// the begin of the one before it sends nothing.
	Selection string
	Ref       string
	DryRun    bool
}

// DeliveryResult is what became of the attempt.
type DeliveryResult struct {
	Hub        string     `json:"hub"`
	Session    string     `json:"session"`
	Occurrence string     `json:"intervention"`
	Endpoint   string     `json:"endpoint,omitempty"`
	Generation int        `json:"generation,omitempty"`
	Selection  string     `json:"selection,omitempty"`
	Attempt    int        `json:"attempt,omitempty"`
	State      string     `json:"state"`
	Ref        string     `json:"ref,omitempty"`
	BegunAt    *time.Time `json:"begun_at,omitempty"`
	Changed    bool       `json:"changed"`
	DryRun     bool       `json:"dry_run,omitempty"`
}

// ReportDelivery advances the one delivery slot of an open occurrence: the
// endpoint's begin CAS before it sends, and what came of the attempt after.
// Only the endpoint seat the slot was chosen for, at the generation it was
// chosen under, reports it: the user and a pane seat hold no delivery slot
// (delivery_not_yours). The endpoint's binding is read again inside the
// commit, so a binding closed, revoked, or rebound since is refused. A slot
// whose lease ran out is refused before the begin (delivery_slot_expired) —
// the Hub's sweep chooses it again. An occurrence resolved in between is
// already_resolved, and the begin CAS then sends nothing.
func (e Env) ReportDelivery(ctx context.Context, getenv func(string) string, r DeliveryRequest) (DeliveryResult, error) {
	op, err := e.ResolveOperator(getenv)
	if err != nil {
		return DeliveryResult{}, err
	}
	dir, err := e.authorizeHub(op, CapIntervention, r.Hub)
	if err != nil {
		return DeliveryResult{}, err
	}
	if dir == "" {
		return DeliveryResult{}, refusal(fault.FailedPrecondition, "no_hub", "a delivery is reported within its Hub, and none was named").
			WithNext("corex hub list")
	}
	switch r.State {
	case store.SlotBegun, store.SlotAccepted, store.SlotUncertain:
	default:
		return DeliveryResult{}, refusal(fault.FailedPrecondition, "bad_delivery_state", "the delivery state is %s, %s, or %s", store.SlotBegun, store.SlotAccepted, store.SlotUncertain)
	}
	session, it, err := e.occurrenceOf(dir, r.Session, r.Occurrence)
	if err != nil {
		return DeliveryResult{}, err
	}
	res := DeliveryResult{Hub: dir, Session: session, Occurrence: it.ID, DryRun: r.DryRun}
	if it.Status != store.InterventionOpen {
		return res, refusal(fault.Conflict, "already_resolved", "%s is resolved already (%s): nothing is sent for it", it.ID, it.ResolvedReason)
	}
	d := it.Delivery
	if d == nil {
		return res, refusal(fault.Conflict, "no_delivery_slot", "%s has no delivery slot: it is not in the human queue, or no endpoint can be told of it", it.ID)
	}
	res.Endpoint, res.Generation, res.Selection, res.Attempt, res.State, res.Ref, res.BegunAt = d.Endpoint, d.Generation, d.Selection, d.Attempt, d.State, d.Ref, d.BegunAt
	if op.Endpoint == nil {
		return res, refusal(fault.Conflict, "delivery_not_yours", "the delivery slot of %s is %s's, and only an endpoint seat reports its slot", it.ID, d.Endpoint)
	}
	if op.Endpoint.ID != d.Endpoint || !sameHubDir(EndpointHubDir(*op.Endpoint), d.Hub) {
		return res, refusal(fault.Conflict, "delivery_not_yours", "the delivery slot of %s is %s's, not %s's", it.ID, d.Endpoint, op.Endpoint.ID)
	}
	if op.Endpoint.Generation != d.Generation {
		return res, refusal(fault.Conflict, "stale_generation", "the delivery slot of %s was chosen under generation %d, and this binding is generation %d", it.ID, d.Generation, op.Endpoint.Generation)
	}
	at := e.Now().UTC()
	if r.DryRun {
		return res, nil
	}
	targets, err := e.hubTargets(session)
	if err != nil {
		return res, err
	}
	var changed bool
	st, err := e.Store.CommitEpicState(ctx, session, at, func(st *store.EpicState) error {
		now := e.Now().UTC()
		x := st.Intervention(it.ID)
		if x == nil || x.Status != store.InterventionOpen {
			return refusal(fault.Conflict, "already_resolved", "%s was resolved before the delivery was reported", it.ID)
		}
		cur := x.Delivery
		if cur == nil {
			return refusal(fault.Conflict, "no_delivery_slot", "%s has no delivery slot now", it.ID)
		}
		if cur.Endpoint != d.Endpoint || cur.Generation != d.Generation || !sameHubDir(cur.Hub, d.Hub) {
			return refusal(fault.Conflict, "delivery_not_yours", "the delivery slot of %s is another endpoint's now", it.ID)
		}
		if r.State == store.SlotBegun && cur.Selection != r.Selection {
			return refusal(fault.Conflict, "delivery_slot_moved", "the delivery slot of %s was chosen again since: the choice you observed is no longer the slot", it.ID).
				With("selection", cur.Selection)
		}
		// The binding the slot was chosen under, read again inside the
		// commit: an endpoint closed, revoked, or rebound since is refused.
		ep, ok, err := e.Store.EndpointOf(cur.Hub, cur.Endpoint)
		if err != nil {
			return err
		}
		if !ok || ep.State != store.EndpointOpen || ep.Generation != cur.Generation || !endpointLive(ep) {
			return refusal(fault.Conflict, "delivery_not_yours", "endpoint %s of %s is not open at generation %d: the slot of %s is no longer its", cur.Endpoint, cur.Hub, cur.Generation, it.ID).
				With("generation", cur.Generation)
		}
		switch r.State {
		case store.SlotBegun:
			switch cur.State {
			case store.SlotChosen:
				if slotLapsed(*cur, now) {
					return refusal(fault.Conflict, "delivery_slot_expired", "the delivery slot of %s ran out at %s: the Hub chooses it again", it.ID, cur.ExpiresAt.Format(time.RFC3339))
				}
				// The facts the slot was chosen on, read again inside the
				// commit: an endpoint that reports itself held or
				// unreachable, or whose notify scope no longer covers this
				// occurrence, takes no slot of it — the Hub chooses again.
				if !slotReachable(ep) || slotRank(ep, *x) < 0 {
					return refusal(fault.Conflict, "delivery_not_eligible", "endpoint %s is not told of %s now (held, unreachable, or outside its notify scope): the Hub chooses the slot again", cur.Endpoint, it.ID)
				}
				cur.State, cur.BegunAt, cur.Attempt = store.SlotBegun, ptrTime(now), cur.Attempt+1
				cur.ExpiresAt = nil
				changed = true
			case store.SlotBegun:
				// The same begin again: the attempt that is out is the one.
				return nil
			default:
				return refusal(fault.Conflict, "delivery_already_begun", "%s's delivery is %s already: no second attempt is begun", it.ID, cur.State)
			}
		case store.SlotAccepted, store.SlotUncertain:
			switch cur.State {
			case store.SlotBegun, store.SlotUncertain, store.SlotAccepted:
				// accepted confirms a begun or an uncertain attempt (the
				// same attempt, never a new begin); an accepted attempt
				// never turns uncertain again.
				if cur.State == store.SlotAccepted && r.State == store.SlotUncertain {
					return refusal(fault.Conflict, "delivery_already_accepted", "%s's delivery is accepted already: it does not turn uncertain", it.ID)
				}
				if cur.State != r.State || (r.Ref != "" && cur.Ref != r.Ref) {
					cur.State, cur.Ref = r.State, r.Ref
					changed = true
				}
			default:
				return refusal(fault.Conflict, "delivery_not_begun", "%s's delivery is %s: %s is reported only of an attempt that was begun", it.ID, cur.State, r.State)
			}
		}
		if !changed {
			return nil
		}
		st.Note(now, targets, store.Change{Kind: store.JournalUpsert, Event: "intervention_delivery", Updated: []string{x.ID}})
		return nil
	})
	if err != nil {
		return res, err
	}
	if err := e.publishPending(ctx, st); err != nil {
		return res, err
	}
	res.Changed = changed
	if x := st.Intervention(it.ID); x != nil && x.Delivery != nil {
		res.Attempt, res.State, res.Ref, res.BegunAt = x.Delivery.Attempt, x.Delivery.State, x.Delivery.Ref, x.Delivery.BegunAt
	}
	return res, nil
}

// reasonHumanOnly is the handoff reason of an occurrence that enters the human
// queue when it opens: a lead's question, a dialog wait, an amendment request.
const reasonHumanOnly = "human_only"

// ownerClaimFor is the offered claim an owner_then_human occurrence opens
// with, pinned to the Epic's live owner in the Hub dir: its seat and the
// binding it holds then — the generation and Hub of a channel seat's endpoint
// binding, or the incarnation of a pane seat's agent. The claim and the pin
// it was made from are nil and zero when no owner seat is live to pin.
func (e Env) ownerClaimFor(session, dir string, at time.Time, aud store.InterventionAudience) (*store.InterventionClaim, claimPin, error) {
	if dir == "" {
		return nil, claimPin{}, nil
	}
	hubKey, err := e.hubKeyFor(dir, session)
	if err != nil {
		return nil, claimPin{}, err
	}
	owner, err := e.ownerOf(hubKey, session)
	if err != nil {
		return nil, claimPin{}, err
	}
	seat := owner.seat()
	if seat == "" {
		return nil, claimPin{}, nil
	}
	live, err := e.seatLive(hubKey, seat)
	if err != nil || !live {
		return nil, claimPin{}, err
	}
	pin := claimPin{Seat: seat}
	switch seat.Kind() {
	case "channel":
		ep, ok, err := e.endpointOfHub(hubKey, seat.ChannelID())
		if err != nil || !ok {
			return nil, claimPin{}, err
		}
		pin.Gen, pin.Hub = ep.Generation, EndpointHubDir(ep)
	case "pane":
		a, ok, err := e.agentOf(seat.PaneHandle())
		if err != nil || !ok || a.lease == nil {
			return nil, claimPin{}, err
		}
		pin.Inc = incarnationKey(a.lease.Incarnation)
	}
	return openClaim(at, aud, pin), pin, nil
}

// ownerTurnEnded reports whether the turn the occurrence records as the one
// that took it up has ended, as the turn ledger of its handle stands now: the
// ledger names another turn, another incarnation, or none, or the handle is
// idle. The end of a turn is durable in the ledger, so an escalation its end
// could not commit — a read that failed, a process gone before the commit —
// is made good by the sweep that reads the ledger again. ok is false for an
// occurrence no turn took up.
func (e Env) ownerTurnEnded(x store.Intervention) (bool, error) {
	t := x.OwnerTurn
	if t == nil || t.Handle == "" || t.Seq == 0 || x.Claim == nil || x.Claim.State != store.ClaimActive {
		return false, nil
	}
	rec, ok, err := e.Store.Turn(t.Handle)
	if err != nil {
		return false, err
	}
	return !ok || rec.Phase != core.TurnWorking || rec.Seq != t.Seq || incarnationKey(rec.Incarnation) != t.Incarnation, nil
}

// incarnationKey is the incarnation of a turn record as the occurrence
// records it: the pid and the process start time the ledger kept.
func incarnationKey(inc store.Incarnation) string {
	return fmt.Sprintf("%d:%d", inc.PID, inc.StartTime)
}

// ownerTurnOf is the turn the owner handle is running now, as the occurrence
// records the one that took it up: ok is false when no turn of handle is
// running (a turn that ended is no turn to bind an occurrence to).
func (e Env) ownerTurnOf(handle core.Handle) (store.InterventionTurn, bool) {
	rec, ok, err := e.Store.Turn(handle)
	if err != nil || !ok || rec.Seq == 0 || rec.Phase != core.TurnWorking {
		return store.InterventionTurn{}, false
	}
	return store.InterventionTurn{Handle: handle, Seq: rec.Seq, Incarnation: incarnationKey(rec.Incarnation)}, true
}

// sameTurn reports whether x and t name one turn of one process.
func sameTurn(x *store.InterventionTurn, t store.InterventionTurn) bool {
	return x != nil && x.Handle == t.Handle && x.Seq == t.Seq && x.Incarnation == t.Incarnation
}

// turnEndsOccurrence reports whether the end of the turn (seq, inc) of the
// handle handle escalates the occurrence x: an open owner_then_human
// occurrence that very turn took up (the owner's claim was taken in it) and
// that is still open when it ends. A turn that only ran beside the
// occurrence — one the owner never took it up in, of another handle, of
// another incarnation, or another seq — ends nothing.
func turnEndsOccurrence(x store.Intervention, handle core.Handle, seq uint64, inc string) bool {
	return x.Status == store.InterventionOpen && !x.Audience.EscalatedToHuman && x.Audience.Tier == store.TierOwnerThenHuman &&
		x.Claim != nil && x.Claim.State == store.ClaimActive &&
		x.OwnerTurn != nil && x.OwnerTurn.Handle == handle && x.OwnerTurn.Seq == seq && x.OwnerTurn.Incarnation == inc
}

// turnEnded escalates the open owner_then_human occurrences the turn that
// just ended had taken up and left open: the owner claimed the occurrence in
// that very turn (same handle, seq, and incarnation) and resolved nothing in
// it.
func (e Env) turnEnded(ctx context.Context, handle core.Handle, seq uint64, inc string) {
	states, err := e.Store.EpicStates()
	if err != nil {
		fmt.Fprintf(Diagnostics, "the Epics for the end of %s's turn: %v\n", handle, err)
		return
	}
	at := e.Now().UTC()
	for i := range states {
		st := states[i]
		due := false
		for _, x := range st.Interventions {
			if turnEndsOccurrence(x, handle, seq, inc) {
				due = true
				break
			}
		}
		if !due {
			continue
		}
		dirs, err := e.hubTargets(st.SessionID)
		if err != nil {
			fmt.Fprintf(Diagnostics, "the Hubs of %s for the end of %s's turn: %v\n", st.SessionID, handle, err)
			continue
		}
		eps, err := e.humanEndpoints(dirs)
		if err != nil {
			fmt.Fprintf(Diagnostics, "the endpoints of %s for the end of %s's turn: %v\n", st.SessionID, handle, err)
			continue
		}
		var escalated []string
		after, err := e.Store.CommitEpicState(ctx, st.SessionID, at, func(st *store.EpicState) error {
			escalated = escalated[:0]
			for j := range st.Interventions {
				it := &st.Interventions[j]
				if !turnEndsOccurrence(*it, handle, seq, inc) {
					continue
				}
				h := factualHandoff(*it, reasonTurnEnded)
				if escalateLocked(st, it, at, h, func(cur store.Intervention) *store.InterventionDelivery { return slotFor(cur, eps, at) }) {
					escalated = append(escalated, it.ID)
				}
			}
			if len(escalated) > 0 {
				st.Note(at, dirs, store.Change{Kind: store.JournalUpsert, Event: "intervention_escalated", Escalated: escalated})
			}
			return nil
		})
		if err != nil {
			fmt.Fprintf(Diagnostics, "escalate %s for the end of %s's turn: %v\n", st.SessionID, handle, err)
			continue
		}
		if err := e.publishPending(ctx, after); err != nil {
			fmt.Fprintf(Diagnostics, "publish the escalation of %s: %v\n", st.SessionID, err)
		}
	}
}
