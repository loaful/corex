package app

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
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

// openClaim is the claim an owner_then_human occurrence opens with: offered
// to its owner under the occurrence's work epoch, ending at its ceiling. The
// owner is pinned by its canonical seat and, for a channel seat, the
// generation of the binding it holds then: another seat cannot take the offer
// up, and the owner's seat at another binding is another lease. nil when no
// owner can be pinned.
func openClaim(at time.Time, aud store.InterventionAudience, owner core.Seat, gen int) *store.InterventionClaim {
	if owner == "" {
		return nil
	}
	c := &store.InterventionClaim{Seat: string(owner), Generation: gen, State: store.ClaimOffered, ExpiresAt: ptrTime(at.Add(claimLeaseTTL))}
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
// to (a channel seat has no handle, so its target is the seat).
func endpointOwns(ep store.Endpoint, it store.Intervention) bool {
	seat := string(core.ChannelSeat(ep.ID))
	return it.Claim != nil && it.Claim.Seat == seat || it.Audience.OwnerTarget == seat
}

// slotFor picks the one delivery slot of the occurrence it among the
// endpoints eps, at at: an endpoint told everything of its Hub first, then one
// told what it owns while it is the occurrence's owner seat; within that, the
// user's preference (Priority), then the endpoint the human was last at
// (LastHumanAt), then the endpoint's id. nil when no endpoint can be told.
func slotFor(it store.Intervention, eps []store.Endpoint, at time.Time) *store.InterventionDelivery {
	rank := func(ep store.Endpoint) int {
		switch {
		case ep.Notify == NotifyAll:
			return 0
		case ep.Notify == NotifyOwned && endpointOwns(ep, it):
			return 1
		}
		return -1
	}
	best := -1
	for i := range eps {
		if rank(eps[i]) < 0 {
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
	return &store.InterventionDelivery{Hub: EndpointHubDir(ep), Endpoint: ep.ID, Generation: ep.Generation, State: store.SlotChosen, ChosenAt: at, ExpiresAt: ptrTime(at.Add(deliverySlotTTL))}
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
// told now: the same Hub, id, and generation, among the endpoints eps the
// slot may pick.
func slotEligible(d *store.InterventionDelivery, eps []store.Endpoint) bool {
	for _, ep := range eps {
		if ep.ID == d.Endpoint && ep.Generation == d.Generation && sameHubDir(EndpointHubDir(ep), d.Hub) {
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
	if d != nil && !slotLapsed(*d, at) && slotEligible(d, eps) {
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
// handed off: what the occurrence says of itself, under the grant revision
// and the hand-back it was opened against.
func factualHandoff(x store.Intervention, st *store.EpicState, reason string) *store.InterventionHandoff {
	h := &store.InterventionHandoff{By: handoffAutoBy, Reason: reason, Summary: x.Summary, Choices: slices.Clip(x.Choices), HandBackSeq: x.HandBackSeq}
	if h.Summary == "" {
		h.Summary = x.Subject
	}
	if st != nil {
		h.GrantRevision = st.GrantRevision
	}
	return h
}

// escalateLocked is the one escalation edge of the open occurrence x, in the
// commit that reads it: the occurrence enters the human queue, its work epoch
// advances, its claim is cleared, a handoff is attached, and a delivery slot
// is chosen when none stands or the one chosen was never begun and its lease
// ran out. h is the owner's handoff, nil for an edge no owner handed off (a
// factual handoff is committed for it, from the occurrence and the state);
// a handoff that stands is never replaced by another owner's, and an
// automatic one is replaced by the owner's. It reports whether the occurrence
// entered the human queue now.
func escalateLocked(x *store.Intervention, at time.Time, h *store.InterventionHandoff, st *store.EpicState, slot func(store.Intervention) *store.InterventionDelivery) bool {
	if x.Status != store.InterventionOpen {
		return false
	}
	entered := false
	if !x.Audience.EscalatedToHuman {
		x.Audience.EscalatedToHuman = true
		x.WorkEpoch++
		x.Claim = nil
		entered = true
	}
	if h == nil {
		h = factualHandoff(*x, st, reasonCeiling)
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

// occurrenceOf finds the Epic of the Hub directory dir whose state record
// holds the occurrence id, and the occurrence.
func (e Env) occurrenceOf(dir, id string) (string, store.Intervention, error) {
	if id == "" {
		return "", store.Intervention{}, refusal(fault.FailedPrecondition, "no_occurrence", "an occurrence id is needed: what `epic state` names (lead_question:<occurrence>)")
	}
	states, err := e.Store.EpicStates()
	if err != nil {
		return "", store.Intervention{}, err
	}
	for i := range states {
		st := states[i]
		x := st.Intervention(id)
		if x == nil {
			continue
		}
		dirs, err := e.hubTargets(st.SessionID)
		if err != nil {
			return "", store.Intervention{}, err
		}
		if !slices.ContainsFunc(dirs, func(d string) bool { return sameHubDir(d, dir) }) {
			continue
		}
		return st.SessionID, *x, nil
	}
	return "", store.Intervention{}, refusal(fault.NotFound, "no_intervention", "the Hub %s has no occurrence %s", dir, id).
		WithNext("corex epic state --all")
}

// InterventionClaimRequest is what `corex hub claim` asks: the occurrence to
// claim, in the Hub named.
type InterventionClaimRequest struct {
	Hub        string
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
// opens with names the owner's seat (and, for a channel seat, the generation
// of its binding): another seat may not take it up (claim_not_yours), and a
// seat at another binding is another lease (stale_generation). A claim
// another seat holds that has not run out is a conflict (intervention_claimed);
// one whose lease ran out or whose seat is gone is taken under the next work
// epoch, so the holder before cannot use the epoch it held. A claim is never
// taken up past the occurrence's ceiling: the ceiling's escalation commits
// instead (intervention_escalated). An occurrence already in the human queue
// is intervention_escalated, and one resolved is already_resolved.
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
	session, it, err := e.occurrenceOf(dir, r.Occurrence)
	if err != nil {
		return InterventionClaimResult{}, err
	}
	seat := op.Seat()
	gen := 0
	if op.Endpoint != nil {
		gen = op.Endpoint.Generation
	}
	res := InterventionClaimResult{Hub: dir, Session: session, Occurrence: it.ID, Seat: seat, State: claimState(it.Claim), WorkEpoch: it.WorkEpoch, DryRun: r.DryRun}
	if it.Status != store.InterventionOpen {
		return res, refusal(fault.Conflict, "already_resolved", "%s is resolved already (%s)", it.ID, it.ResolvedReason)
	}
	if it.Audience.EscalatedToHuman || it.Audience.Tier == store.TierHumanOnly {
		return res, refusal(fault.Conflict, "intervention_escalated", "%s is in the human queue: no owner's claim stands on it", it.ID)
	}
	if err := claimOfferRefuses(it, seat, gen); err != nil {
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
	hubKey, err := e.hubKeyFor(dir, session)
	if err != nil {
		return res, err
	}
	var changed, due bool
	st, err := e.Store.CommitEpicState(ctx, session, e.Now().UTC(), func(st *store.EpicState) error {
		now := e.Now().UTC()
		x := st.Intervention(it.ID)
		if x == nil || x.Status != store.InterventionOpen {
			return refusal(fault.Conflict, "already_resolved", "%s was resolved before the claim was taken", it.ID)
		}
		if x.Audience.EscalatedToHuman || x.Audience.Tier == store.TierHumanOnly {
			return refusal(fault.Conflict, "intervention_escalated", "%s entered the human queue before the claim was taken", it.ID)
		}
		// The ceiling: a claim taken up past it is no claim — the escalation
		// transition commits in its place, and the claim is refused.
		if x.Audience.EscalateAt != nil && !now.Before(*x.Audience.EscalateAt) {
			due = true
			h := factualHandoff(*x, st, reasonCeiling)
			if escalateLocked(x, now, h, st, func(cur store.Intervention) *store.InterventionDelivery { return slotFor(cur, eps, now) }) {
				st.Note(now, targets, store.Change{Kind: store.JournalUpsert, Event: "intervention_escalated", Escalated: []string{x.ID}})
			}
			return nil
		}
		if err := claimOfferRefuses(*x, seat, gen); err != nil {
			return err
		}
		cur := x.Claim
		if cur != nil && cur.State == store.ClaimActive && cur.Seat != "" {
			if cur.Seat == string(seat) && cur.Generation == gen && cur.WorkEpoch == x.WorkEpoch {
				// The same lease taking its claim up again: the lease is
				// renewed when it ran out; nothing else changes.
				if claimLapsed(*cur, now) {
					cur.ExpiresAt, cur.ClaimedAt = ptrTime(now.Add(claimLeaseTTL)), ptrTime(now)
					changed = true
				}
				return nil
			}
			live, err := e.seatLive(hubKey, core.Seat(cur.Seat))
			if err != nil {
				return err
			}
			if !claimLapsed(*cur, now) && live {
				return refusal(fault.Conflict, "intervention_claimed", "%s is claimed by %s", x.ID, cur.Seat).With("owner", cur.Seat)
			}
			// The holder's lease ran out or its seat is gone: another lease
			// takes the occurrence over under the next work epoch, so the
			// holder before cannot use the epoch it held.
			x.WorkEpoch++
		}
		c := &store.InterventionClaim{Seat: string(seat), Generation: gen, WorkEpoch: x.WorkEpoch, State: store.ClaimActive,
			ClaimedAt: ptrTime(now), ExpiresAt: ptrTime(now.Add(claimLeaseTTL))}
		if x.Audience.EscalateAt != nil {
			c.HardDeadline = ptrTime(*x.Audience.EscalateAt)
		}
		x.Claim = c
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
	if due {
		return res, refusal(fault.Conflict, "intervention_escalated", "%s passed its ceiling before the claim was taken: it is in the human queue", it.ID)
	}
	res.Changed = changed
	return res, nil
}

// claimOfferRefuses refuses a seat that is not the one the offer names: the
// claim an occurrence opens with is pinned to its owner's seat, and a channel
// seat's offer to the generation of the binding it was offered under.
func claimOfferRefuses(it store.Intervention, seat core.Seat, gen int) error {
	c := it.Claim
	if c == nil || c.State != store.ClaimOffered || c.Seat == "" {
		return nil
	}
	if c.Seat != string(seat) {
		return refusal(fault.Conflict, "claim_not_yours", "%s is offered to %s, not to %s", it.ID, c.Seat, seat).With("owner", c.Seat)
	}
	if c.Generation != gen && core.Seat(c.Seat).Kind() == "channel" {
		return refusal(fault.Conflict, "stale_generation", "%s is offered to %s at generation %d, and this binding is generation %d", it.ID, c.Seat, c.Generation, gen).
			With("generation", c.Generation)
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

// seatDeparted reports whether the seat s of the Hub hub is known to have
// gone: its agent record is there and its lease ended, or its endpoint is
// there and its binding is closed or its process gone. A seat no record
// names proves nothing.
func (e Env) seatDeparted(hub core.HubKey, s core.Seat) (bool, error) {
	switch s.Kind() {
	case "channel":
		ep, ok, err := e.endpointOfHub(hub, s.ChannelID())
		if err != nil || !ok {
			return false, err
		}
		return !endpointLive(ep), nil
	case "pane":
		a, ok, err := e.agentOf(s.PaneHandle())
		if err != nil || !ok {
			return false, err
		}
		return !a.Live(), nil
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
// occurrence, and the handoff the owner leaves the human queue.
type InterventionEscalateRequest struct {
	Hub        string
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
	session, it, err := e.occurrenceOf(dir, r.Occurrence)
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
		h2.GrantRevision = st.GrantRevision
		entered := escalateLocked(x, at, &h2, st, func(cur store.Intervention) *store.InterventionDelivery { return slotFor(cur, eps, at) })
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
// attempt.
type DeliveryRequest struct {
	Hub        string
	Occurrence string
	// State is what the endpoint says of the attempt: begun (the begin CAS:
	// the slot is still this endpoint's, the occurrence is still open, the
	// slot has not run out, and the endpoint's binding is still the
	// generation the slot was chosen under, before anything leaves),
	// accepted (it went out; Ref is the endpoint's own reference), or
	// uncertain (it may have gone out and the endpoint cannot say: the same
	// attempt is reconciled, never sent again to a second endpoint, and an
	// attempt reported uncertain may be confirmed accepted later).
	State  string
	Ref    string
	DryRun bool
}

// DeliveryResult is what became of the attempt.
type DeliveryResult struct {
	Hub        string     `json:"hub"`
	Session    string     `json:"session"`
	Occurrence string     `json:"intervention"`
	Endpoint   string     `json:"endpoint,omitempty"`
	Generation int        `json:"generation,omitempty"`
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
	session, it, err := e.occurrenceOf(dir, r.Occurrence)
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
	res.Endpoint, res.Generation, res.Attempt, res.State, res.Ref, res.BegunAt = d.Endpoint, d.Generation, d.Attempt, d.State, d.Ref, d.BegunAt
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
// with, pinned to the Epic's live owner in the Hub dir: its seat and, for a
// channel seat, the generation of the binding it holds. nil when no owner
// seat is live to pin.
func (e Env) ownerClaimFor(session, dir string, at time.Time, aud store.InterventionAudience) (*store.InterventionClaim, string, error) {
	if dir == "" {
		return nil, "", nil
	}
	hubKey, err := e.hubKeyFor(dir, session)
	if err != nil {
		return nil, "", err
	}
	owner, err := e.ownerOf(hubKey, session)
	if err != nil {
		return nil, "", err
	}
	seat := owner.seat()
	if seat == "" {
		return nil, "", nil
	}
	live, err := e.seatLive(hubKey, seat)
	if err != nil || !live {
		return nil, "", err
	}
	gen := 0
	if seat.Kind() == "channel" {
		ep, ok, err := e.endpointOfHub(hubKey, seat.ChannelID())
		if err != nil || !ok {
			return nil, "", err
		}
		gen = ep.Generation
	}
	return openClaim(at, aud, seat, gen), string(seat), nil
}

// endpointGenOf is the generation of the binding in force of endpoint id, of
// whichever Hub: ok is false when no endpoint of the id is open.
func (e Env) endpointGenOf(id string) (int, bool) {
	eps, err := e.Store.SeatEndpoints()
	if err != nil {
		return 0, false
	}
	for _, ep := range eps {
		if ep.ID == id && ep.State == store.EndpointOpen {
			return ep.Generation, true
		}
	}
	return 0, false
}

// turnSeqOf is the seq of the owner's turn ledger now: the turn running or
// the last one ended; 0 for none.
func (e Env) turnSeqOf(h core.Handle) uint64 {
	rec, ok, err := e.Store.Turn(h)
	if err != nil || !ok {
		return 0
	}
	return rec.Seq
}

// turnEndsOccurrence reports whether the end of the turn seq of the handle
// handle escalates the occurrence x: an open owner_then_human occurrence whose
// owner was rung during that turn (the turn began after the ring) and which is
// still open when it ends.
func turnEndsOccurrence(x store.Intervention, handle core.Handle, seq uint64) bool {
	return x.Status == store.InterventionOpen && !x.Audience.EscalatedToHuman && x.Audience.Tier == store.TierOwnerThenHuman &&
		x.OwnerTurn != nil && x.OwnerTurn.Handle == handle && seq > x.OwnerTurn.After
}

// turnEnded escalates the open owner_then_human occurrences whose owner's
// turn ended with the occurrence still open: the turn that ended began after
// the owner was rung (OwnerTurn.After < seq), so a turn that was already
// running when the ring arrived — an unrelated piece of work — ends nothing.
func (e Env) turnEnded(ctx context.Context, handle core.Handle, seq uint64) {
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
			if turnEndsOccurrence(x, handle, seq) {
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
				if !turnEndsOccurrence(*it, handle, seq) {
					continue
				}
				h := factualHandoff(*it, st, reasonTurnEnded)
				if escalateLocked(it, at, h, st, func(cur store.Intervention) *store.InterventionDelivery { return slotFor(cur, eps, at) }) {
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
