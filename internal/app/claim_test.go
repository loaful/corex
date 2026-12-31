package app

import (
	"context"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// humanQueueWorld is a Hub with one open endpoint that is a human surface
// told everything of its Hub, and one Epic of it whose owner is the pane agent
// claude-09.
func humanQueueWorld(t *testing.T) (e Env, session, hub string) {
	t.Helper()
	var key core.SessionKey
	e, key, hub, _ = channelSeatWorld(t)
	ctx := context.Background()
	if _, err := e.RegisterEndpoint(ctx, EndpointRequest{ID: "notes", Hub: hub, HumanSurface: true, Notify: NotifyAll}); err != nil {
		t.Fatal(err)
	}
	return e, key.SessionID, hub
}

// ownerClaim is the owner pane claiming an occurrence as its seat.
func ownerClaim(t *testing.T, e Env, hub, id string) (InterventionClaimResult, error) {
	t.Helper()
	block := recordOf(t, e, "claude-09").BlockID
	return asPane(e, block).ClaimIntervention(context.Background(), paneEnv(block), InterventionClaimRequest{Hub: hub, Occurrence: id})
}

// An owner_then_human occurrence opens with the one claim offered to its
// owner under the occurrence's work epoch — pinned to the owner's seat — and
// its ceiling as its hard deadline; a human_only occurrence enters the human
// queue in the commit that opens it, with the one delivery slot chosen from
// the Hub's endpoints and a factual handoff.
func TestAnOccurrenceOpensOfferedOrInTheHumanQueue(t *testing.T) {
	e, session, hub := humanQueueWorld(t)
	at := e.Now().UTC()
	row := keepAttentionRow(t, e, hub, session, attentionStandsStill, "stands still", at, "still-1")
	it := rowIntervention(t, e, session, store.InterventionStandstill, row)
	if it.Claim == nil || it.Claim.State != store.ClaimOffered || it.Claim.WorkEpoch != 0 || it.WorkEpoch != 0 {
		t.Fatalf("the claim of an owner_then_human occurrence: %+v (work epoch %d)", it.Claim, it.WorkEpoch)
	}
	if it.Claim.Seat != string(core.PaneSeat("claude-09")) {
		t.Fatalf("the offer is pinned to %q, want the owner's seat", it.Claim.Seat)
	}
	if it.Audience.EscalateAt == nil || it.Claim.HardDeadline == nil || !it.Claim.HardDeadline.Equal(*it.Audience.EscalateAt) {
		t.Fatalf("the hard deadline of the claim: %+v (ceiling %v)", it.Claim.HardDeadline, it.Audience.EscalateAt)
	}
	if it.Delivery != nil {
		t.Fatalf("an owner_then_human occurrence chose a delivery slot at open: %+v", it.Delivery)
	}
	q := keepAttentionRow(t, e, hub, session, attentionQuestion, "Which branch?", at, "question-1")
	h := rowIntervention(t, e, session, store.InterventionLeadQuestion, q)
	if !h.Audience.EscalatedToHuman || h.Claim != nil {
		t.Fatalf("a human_only occurrence: escalated %v, claim %+v", h.Audience.EscalatedToHuman, h.Claim)
	}
	if h.Delivery == nil || h.Delivery.Endpoint != "notes" || h.Delivery.State != store.SlotChosen || h.Delivery.Attempt != 0 {
		t.Fatalf("the delivery slot of a human_only occurrence: %+v", h.Delivery)
	}
	if h.Handoff == nil || h.Handoff.By != handoffAutoBy || h.Handoff.Reason != reasonHumanOnly {
		t.Fatalf("the handoff of a human_only occurrence: %+v", h.Handoff)
	}
}

// The one claim on an occurrence is its owner's alone: another seat cannot
// take the offer up, the owner's live claim is refused intervention_claimed
// to any other seat, and an escalation clears the claim, advances the work
// epoch, attaches the owner's handoff, and chooses the delivery slot in the
// same commit.
func TestClaimingAnOccurrenceHoldsItAgainstAnotherSeat(t *testing.T) {
	e, session, hub := humanQueueWorld(t)
	ctx := context.Background()
	at := e.Now().UTC()
	row := keepAttentionRow(t, e, hub, session, attentionStandsStill, "stands still", at, "still-1")
	id := rowIntervention(t, e, session, store.InterventionStandstill, row).ID

	if _, err := e.ClaimIntervention(ctx, noEnv, InterventionClaimRequest{Hub: hub, Occurrence: id}); codeOf(err) != fault.Conflict || reasonOf(err) != "claim_not_yours" {
		t.Fatalf("a seat that is not the offer's claiming it: %v", err)
	}
	res, err := ownerClaim(t, e, hub, id)
	if err != nil {
		t.Fatalf("the owner claims %s: %v", id, err)
	}
	if res.State != store.ClaimActive || res.Seat != core.PaneSeat("claude-09") || res.WorkEpoch != 0 || !res.Changed {
		t.Fatalf("the claim taken up: %+v", res)
	}
	if again, err := ownerClaim(t, e, hub, id); err != nil || again.Changed {
		t.Fatalf("the same seat claiming again: %+v %v", again, err)
	}
	if _, err := e.ClaimIntervention(ctx, noEnv, InterventionClaimRequest{Hub: hub, Occurrence: id}); codeOf(err) != fault.Conflict || reasonOf(err) != "intervention_claimed" {
		t.Fatalf("another seat's claim on a claimed occurrence: %v", err)
	}
	esc, err := e.EscalateIntervention(ctx, noEnv, InterventionEscalateRequest{Hub: hub, Occurrence: id, Summary: "needs the user's call", ChecksOK: true, Blocked: []string{"the tag is the user's"}})
	if err != nil {
		t.Fatalf("the escalation: %v", err)
	}
	if !esc.Escalated || esc.WorkEpoch != 1 || esc.Handoff == nil || esc.Handoff.Summary != "needs the user's call" || !esc.Handoff.ChecksOK {
		t.Fatalf("the escalation: %+v (handoff %+v)", esc, esc.Handoff)
	}
	if esc.Delivery == nil || esc.Delivery.Endpoint != "notes" || esc.Delivery.State != store.SlotChosen {
		t.Fatalf("the delivery slot chosen with the escalation: %+v", esc.Delivery)
	}
	it := rowIntervention(t, e, session, store.InterventionStandstill, row)
	if it.Claim != nil || it.WorkEpoch != 1 || !it.Audience.EscalatedToHuman || it.Handoff == nil {
		t.Fatalf("the escalated occurrence: %+v", it)
	}
	if _, err := ownerClaim(t, e, hub, id); codeOf(err) != fault.Conflict || reasonOf(err) != "intervention_escalated" {
		t.Fatalf("a claim on an occurrence in the human queue: %v", err)
	}
}

// A claim is never taken up past the occurrence's ceiling: the escalation
// transition commits in the claim's place, with a factual handoff from the
// occurrence and the state, and the claim is refused intervention_escalated.
func TestAClaimIsNotTakenUpPastTheCeiling(t *testing.T) {
	e, session, hub := humanQueueWorld(t)
	at := e.Now().UTC()
	row := keepAttentionRow(t, e, hub, session, attentionStandsStill, "stands still", at, "still-1")
	id := rowIntervention(t, e, session, store.InterventionStandstill, row).ID
	e.Now = func() time.Time { return at.Add(interventionEscalateAfter + time.Second) }
	if _, err := ownerClaim(t, e, hub, id); codeOf(err) != fault.Conflict || reasonOf(err) != "intervention_escalated" {
		t.Fatalf("a claim past the ceiling: %v", err)
	}
	it := rowIntervention(t, e, session, store.InterventionStandstill, row)
	if !it.Audience.EscalatedToHuman || it.WorkEpoch != 1 || it.Claim != nil {
		t.Fatalf("the occurrence after the ceiling: %+v", it)
	}
	if it.Handoff == nil || it.Handoff.By != handoffAutoBy || it.Handoff.Reason != reasonCeiling {
		t.Fatalf("the handoff the ceiling committed: %+v", it.Handoff)
	}
	if it.Delivery == nil || it.Delivery.Endpoint != "notes" || it.Delivery.State != store.SlotChosen {
		t.Fatalf("the slot the ceiling chose: %+v", it.Delivery)
	}
}

// A claim whose lease ran out is another lease's: the next seat takes the
// occurrence over under the next work epoch, so the holder before cannot use
// the epoch it held.
func TestAClaimThatRanOutIsTakenUnderTheNextEpoch(t *testing.T) {
	e, session, hub := humanQueueWorld(t)
	ctx := context.Background()
	at := e.Now().UTC()
	row := keepAttentionRow(t, e, hub, session, attentionStandsStill, "stands still", at, "still-1")
	id := rowIntervention(t, e, session, store.InterventionStandstill, row).ID
	if _, err := ownerClaim(t, e, hub, id); err != nil {
		t.Fatal(err)
	}
	// Within the lease another seat is refused.
	if _, err := e.ClaimIntervention(ctx, noEnv, InterventionClaimRequest{Hub: hub, Occurrence: id}); codeOf(err) != fault.Conflict || reasonOf(err) != "intervention_claimed" {
		t.Fatalf("another seat within the lease: %v", err)
	}
	e.Now = func() time.Time { return at.Add(claimLeaseTTL + time.Second) }
	res, err := e.ClaimIntervention(ctx, noEnv, InterventionClaimRequest{Hub: hub, Occurrence: id})
	if err != nil {
		t.Fatalf("another seat after the lease ran out: %v", err)
	}
	if res.State != store.ClaimActive || res.Seat != core.ChannelSeat("notes") || res.WorkEpoch != 1 || !res.Changed {
		t.Fatalf("the claim taken over: %+v", res)
	}
	it := rowIntervention(t, e, session, store.InterventionStandstill, row)
	if it.Claim == nil || it.Claim.Seat != string(core.ChannelSeat("notes")) || it.Claim.WorkEpoch != 1 || it.WorkEpoch != 1 {
		t.Fatalf("the occurrence after the takeover: %+v (claim %+v)", it, it.Claim)
	}
}

// The delivery slot is chosen, not sent: the endpoint the slot was chosen for
// begins the attempt before anything leaves, and an occurrence resolved before
// the begin is refused already_resolved. A pane seat or the user holds no
// slot, another endpoint of the Hub is not the slot's, and a slot whose lease
// ran out is refused before the begin.
func TestTheDeliverySlotIsBegunByItsEndpointBeforeItSends(t *testing.T) {
	e, session, hub := humanQueueWorld(t)
	ctx := context.Background()
	at := e.Now().UTC()
	row := keepAttentionRow(t, e, hub, session, attentionQuestion, "Which branch?", at, "question-1")
	id := rowIntervention(t, e, session, store.InterventionLeadQuestion, row).ID

	realAnc := e.Ancestors
	e.Ancestors = jobAncestors
	if _, err := e.ReportDelivery(ctx, userEnv, DeliveryRequest{Hub: hub, Occurrence: id, State: store.SlotBegun}); codeOf(err) != fault.Conflict || reasonOf(err) != "delivery_not_yours" {
		t.Fatalf("the user reporting a delivery slot: %v", err)
	}
	e.Ancestors = realAnc
	block := recordOf(t, e, "claude-09").BlockID
	if _, err := asPane(e, block).ReportDelivery(ctx, paneEnv(block), DeliveryRequest{Hub: hub, Occurrence: id, State: store.SlotBegun}); codeOf(err) != fault.Conflict || reasonOf(err) != "delivery_not_yours" {
		t.Fatalf("a pane seat reporting a delivery slot: %v", err)
	}
	res, err := e.ReportDelivery(ctx, noEnv, DeliveryRequest{Hub: hub, Occurrence: id, State: store.SlotBegun})
	if err != nil {
		t.Fatalf("the endpoint begins the delivery: %v", err)
	}
	if res.State != store.SlotBegun || res.Attempt != 1 || !res.Changed || res.BegunAt == nil {
		t.Fatalf("the begin: %+v", res)
	}
	if again, err := e.ReportDelivery(ctx, noEnv, DeliveryRequest{Hub: hub, Occurrence: id, State: store.SlotBegun}); err != nil || again.Changed || again.Attempt != 1 {
		t.Fatalf("the same begin again: %+v %v", again, err)
	}
	unc, err := e.ReportDelivery(ctx, noEnv, DeliveryRequest{Hub: hub, Occurrence: id, State: store.SlotUncertain})
	if err != nil || unc.State != store.SlotUncertain || !unc.Changed {
		t.Fatalf("the uncertain attempt: %+v %v", unc, err)
	}
	acc, err := e.ReportDelivery(ctx, noEnv, DeliveryRequest{Hub: hub, Occurrence: id, State: store.SlotAccepted, Ref: "msg-31"})
	if err != nil || acc.State != store.SlotAccepted || acc.Ref != "msg-31" || !acc.Changed {
		t.Fatalf("the confirmed receipt of the uncertain attempt: %+v %v", acc, err)
	}
	if again, err := e.ReportDelivery(ctx, noEnv, DeliveryRequest{Hub: hub, Occurrence: id, State: store.SlotAccepted, Ref: "msg-31"}); err != nil || again.Changed {
		t.Fatalf("the same accepted report again: %+v %v", again, err)
	}
	if _, err := e.ReportDelivery(ctx, noEnv, DeliveryRequest{Hub: hub, Occurrence: id, State: store.SlotUncertain}); codeOf(err) != fault.Conflict || reasonOf(err) != "delivery_already_accepted" {
		t.Fatalf("an accepted attempt turning uncertain: %v", err)
	}

	// Another endpoint of the Hub is not the slot's.
	if _, err := e.RegisterEndpoint(ctx, EndpointRequest{ID: "other", Hub: hub, HumanSurface: true, Notify: NotifyAll}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.OpenEndpoint(ctx, EndpointRequest{ID: "other", Hub: hub, PID: channelPID + 7}); err != nil {
		t.Fatal(err)
	}
	real := e.Ancestors
	e.Ancestors = func() ([]proc, error) { return []proc{{PID: channelPID + 7, Name: "other"}}, nil }
	if _, err := e.ReportDelivery(ctx, noEnv, DeliveryRequest{Hub: hub, Occurrence: id, State: store.SlotUncertain}); codeOf(err) != fault.Conflict || reasonOf(err) != "delivery_not_yours" {
		t.Fatalf("another endpoint reporting the slot: %v", err)
	}
	e.Ancestors = real

	// An occurrence resolved before the begin sends nothing.
	if _, err := e.resolveInterventions(ctx, session, at, func(store.Intervention) string { return resolveDisposed }); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ReportDelivery(ctx, noEnv, DeliveryRequest{Hub: hub, Occurrence: id, State: store.SlotBegun}); codeOf(err) != fault.Conflict || reasonOf(err) != "already_resolved" {
		t.Fatalf("the begin of a resolved occurrence: %v", err)
	}
}

// A slot whose lease ran out is refused before the begin, and the Hub's sweep
// chooses the slot again: one whose endpoint was closed and whose replacement
// can be told is moved to the replacement, while a begun attempt stays
// pinned.
func TestTheSweepMovesASlotItsEndpointCannotTake(t *testing.T) {
	e, session, hub := humanQueueWorld(t)
	ctx := context.Background()
	at := e.Now().UTC()
	row := keepAttentionRow(t, e, hub, session, attentionQuestion, "Which branch?", at, "question-1")
	id := rowIntervention(t, e, session, store.InterventionLeadQuestion, row).ID
	key := core.NewHubKey(fakeServer, hub)

	// The slot's lease runs out: the begin is refused before anything leaves.
	e.Now = func() time.Time { return at.Add(deliverySlotTTL + time.Second) }
	if _, err := e.ReportDelivery(ctx, noEnv, DeliveryRequest{Hub: hub, Occurrence: id, State: store.SlotBegun}); codeOf(err) != fault.Conflict || reasonOf(err) != "delivery_slot_expired" {
		t.Fatalf("the begin of a slot that ran out: %v", err)
	}
	// The chosen endpoint is closed and a replacement opened: the sweep moves
	// the slot to the replacement.
	if _, err := e.CloseEndpoint(ctx, EndpointRequest{ID: "notes", Hub: hub}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.RegisterEndpoint(ctx, EndpointRequest{ID: "other", Hub: hub, HumanSurface: true, Notify: NotifyAll}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.OpenEndpoint(ctx, EndpointRequest{ID: "other", Hub: hub, PID: channelPID + 7}); err != nil {
		t.Fatal(err)
	}
	if err := e.escalateDueInterventions(ctx, key, e.Now()); err != nil {
		t.Fatal(err)
	}
	it := rowIntervention(t, e, session, store.InterventionLeadQuestion, row)
	if it.Delivery == nil || it.Delivery.Endpoint != "other" || it.Delivery.State != store.SlotChosen {
		t.Fatalf("the slot the sweep moved: %+v", it.Delivery)
	}
	// A begun attempt is never moved by the sweep.
	e.Ancestors = func() ([]proc, error) { return []proc{{PID: channelPID + 7, Name: "other"}}, nil }
	if _, err := e.ReportDelivery(ctx, noEnv, DeliveryRequest{Hub: hub, Occurrence: id, State: store.SlotBegun}); err != nil {
		t.Fatalf("the replacement begins the delivery: %v", err)
	}
	if _, err := e.CloseEndpoint(ctx, EndpointRequest{ID: "notes", Hub: hub}); err != nil {
		t.Fatal(err)
	}
	if err := e.escalateDueInterventions(ctx, key, e.Now()); err != nil {
		t.Fatal(err)
	}
	it = rowIntervention(t, e, session, store.InterventionLeadQuestion, row)
	if it.Delivery == nil || it.Delivery.Endpoint != "other" || it.Delivery.State != store.SlotBegun {
		t.Fatalf("the slot after the sweep, with an attempt begun: %+v", it.Delivery)
	}
}

// The ceiling of an owner_then_human occurrence is its hard deadline: the
// sweep that finds it passed escalates in one commit — the claim cleared, the
// work epoch advanced, a factual handoff attached, the delivery slot chosen.
func TestTheCeilingEscalatesTheClaimAndChoosesTheSlot(t *testing.T) {
	e, session, hub := humanQueueWorld(t)
	ctx := context.Background()
	at := e.Now().UTC()
	row := keepAttentionRow(t, e, hub, session, attentionStandsStill, "stands still", at, "still-1")
	id := rowIntervention(t, e, session, store.InterventionStandstill, row).ID
	if _, err := ownerClaim(t, e, hub, id); err != nil {
		t.Fatal(err)
	}
	e.Now = func() time.Time { return at.Add(interventionEscalateAfter) }
	if err := e.escalateDueInterventions(ctx, core.NewHubKey(fakeServer, hub), e.Now()); err != nil {
		t.Fatal(err)
	}
	it := rowIntervention(t, e, session, store.InterventionStandstill, row)
	if !it.Audience.EscalatedToHuman || it.WorkEpoch != 1 || it.Claim != nil || it.Delivery == nil || it.Delivery.Endpoint != "notes" {
		t.Fatalf("the occurrence at its ceiling: %+v (delivery %+v)", it, it.Delivery)
	}
	if it.Handoff == nil || it.Handoff.By != handoffAutoBy || it.Handoff.Reason != reasonCeiling || it.Handoff.Summary != "stands still" {
		t.Fatalf("the handoff the ceiling committed: %+v", it.Handoff)
	}
}

// An owner's handoff names the hand-back it rests on and the grant revision
// it was verified against; a hand-back the Epic did not publish is refused
// hand_back_mismatch, and a handoff that stands is not overwritten.
func TestAnOwnersHandoffNamesThePublishedHandBack(t *testing.T) {
	e, session, hub := humanQueueWorld(t)
	ctx := context.Background()
	at := e.Now().UTC()
	row := keepAttentionRow(t, e, hub, session, attentionStandsStill, "stands still", at, "still-1")
	id := rowIntervention(t, e, session, store.InterventionStandstill, row).ID
	if _, err := e.EscalateIntervention(ctx, noEnv, InterventionEscalateRequest{Hub: hub, Occurrence: id, Summary: "x", HandBackSeq: 3, HandBackDigest: "abc"}); codeOf(err) != fault.Conflict || reasonOf(err) != "hand_back_mismatch" {
		t.Fatalf("a handoff on a hand-back the Epic did not publish: %v", err)
	}
	first, err := e.EscalateIntervention(ctx, noEnv, InterventionEscalateRequest{Hub: hub, Occurrence: id, Summary: "the first handoff"})
	if err != nil || !first.Escalated {
		t.Fatalf("the escalation: %+v %v", first, err)
	}
	second, err := e.EscalateIntervention(ctx, noEnv, InterventionEscalateRequest{Hub: hub, Occurrence: id, Summary: "another handoff"})
	if err != nil {
		t.Fatalf("the second escalation: %v", err)
	}
	if second.Changed || second.Handoff == nil || second.Handoff.Summary != "the first handoff" {
		t.Fatalf("a handoff that stands was overwritten: %+v", second.Handoff)
	}
	it := rowIntervention(t, e, session, store.InterventionStandstill, row)
	if it.Handoff == nil || it.Handoff.By != string(core.ChannelSeat("notes")) || it.Handoff.Reason != reasonOwnerEscalated {
		t.Fatalf("the handoff that stands: %+v", it.Handoff)
	}
}

// The turn of the owner an occurrence was rung to: a turn that was already
// running when the ring arrived ends nothing; a turn that began after the
// ring, ending with the occurrence still open, escalates it.
func TestATurnThatBeganAfterTheRingEscalatesTheOccurrence(t *testing.T) {
	e, session, hub := humanQueueWorld(t)
	ctx := context.Background()
	at := e.Now().UTC()
	// The owner is in a turn when the ring arrives.
	owner := recordOf(t, e, "claude-09")
	if err := e.Store.PutTurn(owner.Handle, store.TurnRecord{Seq: 4, Phase: core.TurnWorking, At: at, Incarnation: owner.lease.Incarnation}); err != nil {
		t.Fatal(err)
	}
	row := keepAttentionRow(t, e, hub, session, attentionStandsStill, "stands still", at, "still-1")
	e.noteInterventionRoute(ctx, row, ringOutcome{Status: ringDelivered, To: "claude-09", Route: routeOwnerHeard})
	it := rowIntervention(t, e, session, store.InterventionStandstill, row)
	if it.OwnerTurn == nil || it.OwnerTurn.Handle != owner.Handle || it.OwnerTurn.After != 4 {
		t.Fatalf("the turn the owner was rung in: %+v", it.OwnerTurn)
	}
	// That turn ends: it began before the ring, so nothing escalates.
	e.turnEnded(ctx, owner.Handle, 4)
	if x := rowIntervention(t, e, session, store.InterventionStandstill, row); x.Audience.EscalatedToHuman {
		t.Fatalf("a turn that was already running escalated the occurrence: %+v", x)
	}
	// The next turn begins after the ring and ends with the occurrence still
	// open: it escalates, with a factual handoff and the slot chosen.
	e.turnEnded(ctx, owner.Handle, 5)
	x := rowIntervention(t, e, session, store.InterventionStandstill, row)
	if !x.Audience.EscalatedToHuman || x.WorkEpoch != 1 || x.Claim != nil {
		t.Fatalf("the occurrence after its owner's turn ended: %+v", x)
	}
	if x.Handoff == nil || x.Handoff.Reason != reasonTurnEnded || x.Handoff.By != handoffAutoBy {
		t.Fatalf("the handoff of the turn's end: %+v", x.Handoff)
	}
	if x.Delivery == nil || x.Delivery.Endpoint != "notes" {
		t.Fatalf("the slot of the turn's end: %+v", x.Delivery)
	}
}

// The owner's seat departing escalates an open owner_then_human occurrence in
// the sweep, with a factual handoff: the owner can no longer take it up.
func TestAnOwnersDepartureEscalatesTheOccurrence(t *testing.T) {
	e, session, hub := humanQueueWorld(t)
	ctx := context.Background()
	at := e.Now().UTC()
	row := keepAttentionRow(t, e, hub, session, attentionStandsStill, "stands still", at, "still-1")
	// The owner's lease ends: the seat departed.
	leave(t, e, "claude-09")
	if err := e.escalateDueInterventions(ctx, core.NewHubKey(fakeServer, hub), at.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	it := rowIntervention(t, e, session, store.InterventionStandstill, row)
	if !it.Audience.EscalatedToHuman || it.Handoff == nil || it.Handoff.Reason != reasonOwnerGone {
		t.Fatalf("the occurrence after its owner departed: %+v (handoff %+v)", it, it.Handoff)
	}
}

// The delivery slot is ranked by what the endpoints report of themselves: the
// user's preference (Priority), then the endpoint the human was last at; an
// endpoint that reported itself unreachable or held is passed over at once.
func TestTheSlotRanksTheEndpointsFacts(t *testing.T) {
	e, session, hub := humanQueueWorld(t)
	ctx := context.Background()
	at := e.Now().UTC()
	for _, id := range []string{"alpha", "beta"} {
		if _, err := e.RegisterEndpoint(ctx, EndpointRequest{ID: id, Hub: hub, HumanSurface: true, Notify: NotifyAll}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.OpenEndpoint(ctx, EndpointRequest{ID: id, Hub: hub, PID: channelPID + len(id)}); err != nil {
			t.Fatal(err)
		}
	}
	row := keepAttentionRow(t, e, hub, session, attentionQuestion, "Which branch?", at, "question-1")
	it := rowIntervention(t, e, session, store.InterventionLeadQuestion, row)
	if it.Delivery == nil || it.Delivery.Endpoint != "alpha" {
		t.Fatalf("the slot with equal facts: %+v", it.Delivery)
	}
	// beta is the user's preference.
	if _, err := e.RegisterEndpoint(ctx, EndpointRequest{ID: "beta", Hub: hub, HumanSurface: true, Notify: NotifyAll, Priority: 5}); err != nil {
		t.Fatal(err)
	}
	if err := e.escalateDueInterventions(ctx, core.NewHubKey(fakeServer, hub), at.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	// The slot stands while its endpoint can still be told.
	if x := rowIntervention(t, e, session, store.InterventionLeadQuestion, row); x.Delivery == nil || x.Delivery.Endpoint != "alpha" {
		t.Fatalf("a slot moved while its endpoint can be told: %+v", x.Delivery)
	}
	// alpha reports itself held: the sweep moves the slot to beta at once.
	e.Ancestors = func() ([]proc, error) { return []proc{{PID: channelPID + 5, Name: "alpha"}}, nil }
	op, err := e.ResolveOperator(noEnv)
	if err != nil {
		t.Fatal(err)
	}
	held := "screen_locked"
	if _, err := e.ReportEndpoint(ctx, op, EndpointReport{ID: "alpha", Hub: hub, HoldReason: &held}); err != nil {
		t.Fatal(err)
	}
	if err := e.escalateDueInterventions(ctx, core.NewHubKey(fakeServer, hub), at.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	if x := rowIntervention(t, e, session, store.InterventionLeadQuestion, row); x.Delivery == nil || x.Delivery.Endpoint != "beta" {
		t.Fatalf("the slot after alpha was held: %+v", x.Delivery)
	}
}
