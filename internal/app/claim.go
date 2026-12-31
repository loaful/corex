package app

import (
	"context"
	"encoding/json"
	"slices"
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
// and while an active claim stands the human queue is not pushed. Every
// escalation edge — an explicit `corex hub escalate`, a route that proves no
// owner, the ceiling passed, and the sweep that finds the ceiling passed — is
// one atomic commit of the Epic's state: the occurrence enters the human
// queue, its work epoch advances (a worker holding the epoch from before cannot
// dispose of it after: stale_work_epoch), its claim is cleared, the handoff is
// attached, and one delivery slot is chosen. Choosing the slot is not sending
// it: the endpoint's own begin CAS comes before anything leaves, and an
// attempt whose outcome is not known is reconciled as that attempt, never sent
// to a second endpoint.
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

// openClaim is the claim an owner_then_human occurrence opens with: offered to
// its owner under the occurrence's work epoch, ending at its ceiling.
func openClaim(at time.Time, aud store.InterventionAudience) *store.InterventionClaim {
	c := &store.InterventionClaim{State: store.ClaimOffered, ExpiresAt: ptrTime(at.Add(claimLeaseTTL))}
	if aud.EscalateAt != nil {
		c.HardDeadline = ptrTime(*aud.EscalateAt)
	}
	return c
}

// humanEndpoints is the endpoints of the Hub directories dirs the delivery
// slot may pick: registered, open, a human surface, told about something
// (notify all or owned), and bound to a live process. Sorted by endpoint id,
// then by Hub, so the choice is deterministic.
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
			if ep.State != store.EndpointOpen || !ep.HumanSurface || ep.Notify == NotifyNone || !endpointLive(ep) {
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

// endpointOwns reports whether the endpoint ep is the seat an occurrence is
// the owner's: the seat its claim was offered to, or the owner it was routed
// to (a channel seat has no handle, so its target is the seat).
func endpointOwns(ep store.Endpoint, it store.Intervention) bool {
	seat := string(core.ChannelSeat(ep.ID))
	return it.Claim != nil && it.Claim.Seat == seat || it.Audience.OwnerTarget == seat
}

// slotFor picks the one delivery slot of the occurrence it among the
// endpoints eps, at at: an endpoint told everything of its Hub first, then one
// told what it owns while it is the occurrence's owner seat. nil when no
// endpoint can be told.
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
	best, bestRank := -1, 0
	for i := range eps {
		r := rank(eps[i])
		if r < 0 || (best >= 0 && r >= bestRank) {
			continue
		}
		best, bestRank = i, r
	}
	if best < 0 {
		return nil
	}
	ep := eps[best]
	return &store.InterventionDelivery{Endpoint: ep.ID, Generation: ep.Generation, State: store.SlotChosen, ChosenAt: at, ExpiresAt: ptrTime(at.Add(deliverySlotTTL))}
}

// escalateLocked is the one escalation edge of the open occurrence x, in the
// commit that reads it: the occurrence enters the human queue, its work epoch
// advances, its claim is cleared, the handoff h is attached when there is one,
// and a delivery slot is chosen when none stands (or when the slot chosen was
// never begun and its lease ran out). It reports whether the occurrence
// entered the human queue now.
func escalateLocked(x *store.Intervention, at time.Time, h *store.InterventionHandoff, slot func(store.Intervention) *store.InterventionDelivery) bool {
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
	if h != nil {
		x.Handoff = h
	}
	if slot != nil && (x.Delivery == nil || (x.Delivery.State == store.SlotChosen && x.Delivery.ExpiresAt != nil && at.After(*x.Delivery.ExpiresAt))) {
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
// seat holds it while it stands. A claim another seat holds that has not run
// out is a conflict (intervention_claimed); an occurrence already in the human
// queue (intervention_escalated) is the human queue's, and one resolved is
// already_resolved.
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
		res.State = store.ClaimOffered
		return res, refusal(fault.Conflict, "intervention_escalated", "%s is in the human queue: no owner's claim stands on it", it.ID)
	}
	at := e.Now().UTC()
	if cur := it.Claim; cur != nil && cur.State == store.ClaimActive && cur.Seat != "" && cur.Seat != string(seat) && !claimLapsed(*cur, at) {
		return res, refusal(fault.Conflict, "intervention_claimed", "%s is claimed by %s", it.ID, cur.Seat).With("owner", cur.Seat)
	}
	if r.DryRun {
		return res, nil
	}
	targets, err := e.hubTargets(session)
	if err != nil {
		return res, err
	}
	var changed bool
	st, err := e.Store.CommitEpicState(ctx, session, at, func(st *store.EpicState) error {
		x := st.Intervention(it.ID)
		if x == nil || x.Status != store.InterventionOpen {
			return refusal(fault.Conflict, "already_resolved", "%s was resolved before the claim was taken", it.ID)
		}
		if x.Audience.EscalatedToHuman || x.Audience.Tier == store.TierHumanOnly {
			return refusal(fault.Conflict, "intervention_escalated", "%s entered the human queue before the claim was taken", it.ID)
		}
		if cur := x.Claim; cur != nil && cur.State == store.ClaimActive && cur.Seat == string(seat) && cur.WorkEpoch == x.WorkEpoch {
			return nil
		}
		if cur := x.Claim; cur != nil && cur.State == store.ClaimActive && cur.Seat != "" && cur.Seat != string(seat) && !claimLapsed(*cur, at) {
			return refusal(fault.Conflict, "intervention_claimed", "%s is claimed by %s", x.ID, cur.Seat).With("owner", cur.Seat)
		}
		c := &store.InterventionClaim{Seat: string(seat), Generation: gen, WorkEpoch: x.WorkEpoch, State: store.ClaimActive,
			ClaimedAt: ptrTime(at), ExpiresAt: ptrTime(at.Add(claimLeaseTTL))}
		if x.Audience.EscalateAt != nil {
			c.HardDeadline = ptrTime(*x.Audience.EscalateAt)
		}
		x.Claim = c
		changed = true
		st.Note(at, targets, store.Change{Kind: store.JournalUpsert, Event: "intervention_claimed", Updated: []string{x.ID}})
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
		res.State, res.WorkEpoch = claimState(x.Claim), x.WorkEpoch
		if x.Claim != nil {
			res.ExpiresAt = x.Claim.ExpiresAt
		}
	}
	return res, nil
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
	// HandBack is the hand-back the handoff rests on, when there is one.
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
// commit: its work epoch advances, its claim is cleared, the handoff is
// attached, and one delivery slot is chosen. A worker holding the epoch from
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
	at := e.Now().UTC()
	h := &store.InterventionHandoff{By: string(op.Seat()), Summary: r.Summary, Choices: slices.Clip(r.Choices), Blocked: slices.Clip(r.Blocked),
		Checks: slices.Clip(r.Checks), ChecksOK: r.ChecksOK, HandBackSeq: r.HandBackSeq, HandBackDigest: r.HandBackDigest}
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
		if h2.HandBackSeq == 0 {
			h2.HandBackSeq, h2.HandBackDigest = x.HandBackSeq, ""
		}
		entered := escalateLocked(x, at, &h2, func(cur store.Intervention) *store.InterventionDelivery { return slotFor(cur, eps, at) })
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

// DeliveryRequest is what `corex hub delivery` asks: the occurrence whose
// delivery slot the caller's endpoint is working, and what it says of the
// attempt.
type DeliveryRequest struct {
	Hub        string
	Occurrence string
	// State is what the endpoint says of the attempt: begun (the begin CAS:
	// the slot is still this endpoint's, the occurrence is still open, and
	// the endpoint's binding is still the generation the slot was chosen
	// under, before anything leaves), accepted (it went out; Ref is the
	// endpoint's own reference), or uncertain (it may have gone out and the
	// endpoint cannot say: the same attempt is reconciled, never sent again
	// to a second endpoint).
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
// Only the endpoint the slot was chosen for, at the generation it was chosen
// under, may report it; an occurrence resolved in between is already_resolved,
// and the begin CAS then sends nothing.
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
	if op.Endpoint != nil {
		if op.Endpoint.ID != d.Endpoint {
			return res, refusal(fault.Conflict, "delivery_not_yours", "the delivery slot of %s is %s's, not %s's", it.ID, d.Endpoint, op.Endpoint.ID)
		}
		if op.Endpoint.Generation != d.Generation {
			return res, refusal(fault.Conflict, "stale_generation", "the delivery slot of %s was chosen under generation %d, and this binding is generation %d", it.ID, d.Generation, op.Endpoint.Generation)
		}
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
		x := st.Intervention(it.ID)
		if x == nil || x.Status != store.InterventionOpen {
			return refusal(fault.Conflict, "already_resolved", "%s was resolved before the delivery was reported", it.ID)
		}
		cur := x.Delivery
		if cur == nil {
			return refusal(fault.Conflict, "no_delivery_slot", "%s has no delivery slot now", it.ID)
		}
		if cur.Endpoint != d.Endpoint || cur.Generation != d.Generation {
			return refusal(fault.Conflict, "delivery_not_yours", "the delivery slot of %s is another endpoint's now", it.ID)
		}
		switch r.State {
		case store.SlotBegun:
			switch cur.State {
			case store.SlotChosen:
				cur.State, cur.BegunAt, cur.Attempt = store.SlotBegun, ptrTime(at), cur.Attempt+1
				cur.ExpiresAt = nil
				changed = true
			case store.SlotBegun:
				// The same begin again: the attempt that is out is the one.
				return nil
			default:
				return refusal(fault.Conflict, "delivery_already_begun", "%s's delivery is %s already: no second attempt is begun", it.ID, cur.State)
			}
		case store.SlotAccepted, store.SlotUncertain:
			if cur.State != store.SlotBegun && !(r.State == store.SlotUncertain && cur.State == store.SlotUncertain) && !(r.State == store.SlotAccepted && cur.State == store.SlotAccepted) {
				return refusal(fault.Conflict, "delivery_not_begun", "%s's delivery is %s: %s is reported only of an attempt that was begun", it.ID, cur.State, r.State)
			}
			if cur.State != r.State || r.Ref != "" && cur.Ref != r.Ref {
				cur.State, cur.Ref = r.State, r.Ref
				changed = true
			}
		}
		if !changed {
			return nil
		}
		st.Note(at, targets, store.Change{Kind: store.JournalUpsert, Event: "intervention_delivery", Updated: []string{x.ID}})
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
