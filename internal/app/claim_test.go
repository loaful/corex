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
	it0 := rowIntervention(t, e, session, store.InterventionLeadQuestion, row)
	id := it0.ID
	if it0.Delivery == nil || it0.Delivery.Selection == "" {
		t.Fatalf("the slot chosen at open names no selection: %+v", it0.Delivery)
	}
	sel := it0.Delivery.Selection

	realAnc := e.Ancestors
	e.Ancestors = jobAncestors
	if _, err := e.ReportDelivery(ctx, userEnv, DeliveryRequest{Hub: hub, Occurrence: id, State: store.SlotBegun, Selection: sel}); codeOf(err) != fault.Conflict || reasonOf(err) != "delivery_not_yours" {
		t.Fatalf("the user reporting a delivery slot: %v", err)
	}
	e.Ancestors = realAnc
	block := recordOf(t, e, "claude-09").BlockID
	if _, err := asPane(e, block).ReportDelivery(ctx, paneEnv(block), DeliveryRequest{Hub: hub, Occurrence: id, State: store.SlotBegun, Selection: sel}); codeOf(err) != fault.Conflict || reasonOf(err) != "delivery_not_yours" {
		t.Fatalf("a pane seat reporting a delivery slot: %v", err)
	}
	// The begin of a choice other than the slot's own sends nothing.
	if _, err := e.ReportDelivery(ctx, noEnv, DeliveryRequest{Hub: hub, Occurrence: id, State: store.SlotBegun, Selection: "another-choice"}); codeOf(err) != fault.Conflict || reasonOf(err) != "delivery_slot_moved" {
		t.Fatalf("the begin of a choice the slot is not: %v", err)
	}
	res, err := e.ReportDelivery(ctx, noEnv, DeliveryRequest{Hub: hub, Occurrence: id, State: store.SlotBegun, Selection: sel})
	if err != nil {
		t.Fatalf("the endpoint begins the delivery: %v", err)
	}
	if res.State != store.SlotBegun || res.Attempt != 1 || !res.Changed || res.BegunAt == nil || res.Selection != sel {
		t.Fatalf("the begin: %+v", res)
	}
	if again, err := e.ReportDelivery(ctx, noEnv, DeliveryRequest{Hub: hub, Occurrence: id, State: store.SlotBegun, Selection: sel}); err != nil || again.Changed || again.Attempt != 1 {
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
	if _, err := e.ReportDelivery(ctx, noEnv, DeliveryRequest{Hub: hub, Occurrence: id, State: store.SlotBegun, Selection: sel}); codeOf(err) != fault.Conflict || reasonOf(err) != "already_resolved" {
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
	sel := rowIntervention(t, e, session, store.InterventionLeadQuestion, row).Delivery.Selection
	e.Now = func() time.Time { return at.Add(deliverySlotTTL + time.Second) }
	if _, err := e.ReportDelivery(ctx, noEnv, DeliveryRequest{Hub: hub, Occurrence: id, State: store.SlotBegun, Selection: sel}); codeOf(err) != fault.Conflict || reasonOf(err) != "delivery_slot_expired" {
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
	if _, err := e.ReportDelivery(ctx, noEnv, DeliveryRequest{Hub: hub, Occurrence: id, State: store.SlotBegun, Selection: it.Delivery.Selection}); err != nil {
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

// The turn of the owner that took an occurrence up: the owner's claim binds
// the occurrence to the turn it was taken in (the handle, the seq, and the
// incarnation), and the end of that very turn with the occurrence still open
// escalates it. The end of any other turn — another seq, another handle,
// another incarnation — escalates nothing, and an occurrence the owner never
// took up is bound to no turn at all.
func TestTheTurnThatTookTheOccurrenceUpEscalatesItWhenItEnds(t *testing.T) {
	e, session, hub := humanQueueWorld(t)
	ctx := context.Background()
	at := e.Now().UTC()
	owner := recordOf(t, e, "claude-09")
	inc := incarnationKey(owner.lease.Incarnation)
	other := store.Incarnation{PID: owner.lease.Incarnation.PID + 1, StartTime: owner.lease.Incarnation.StartTime}
	// The owner is in a turn when it takes the occurrence up.
	if err := e.Store.PutTurn(owner.Handle, store.TurnRecord{Seq: 4, Phase: core.TurnWorking, At: at, Incarnation: owner.lease.Incarnation}); err != nil {
		t.Fatal(err)
	}
	row := keepAttentionRow(t, e, hub, session, attentionStandsStill, "stands still", at, "still-1")
	id := rowIntervention(t, e, session, store.InterventionStandstill, row).ID
	if _, err := ownerClaim(t, e, hub, id); err != nil {
		t.Fatalf("the owner claims %s: %v", id, err)
	}
	it := rowIntervention(t, e, session, store.InterventionStandstill, row)
	if it.OwnerTurn == nil || it.OwnerTurn.Handle != owner.Handle || it.OwnerTurn.Seq != 4 || it.OwnerTurn.Incarnation != inc {
		t.Fatalf("the turn the owner took the occurrence up in: %+v", it.OwnerTurn)
	}
	// A later turn ends, another handle's turn ends, and the turn of another
	// process with the same seq ends: none of them is the turn that took the
	// occurrence up.
	e.turnEnded(ctx, owner.Handle, 5, inc)
	e.turnEnded(ctx, core.Handle("claude-10"), 4, inc)
	e.turnEnded(ctx, owner.Handle, 4, incarnationKey(other))
	if x := rowIntervention(t, e, session, store.InterventionStandstill, row); x.Audience.EscalatedToHuman {
		t.Fatalf("a turn that did not take the occurrence up escalated it: %+v", x)
	}
	// That very turn ends with the occurrence still open: it escalates, with
	// a factual handoff and the slot chosen.
	e.turnEnded(ctx, owner.Handle, 4, inc)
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

// An occurrence the owner was rung to but never took up is bound to no turn:
// the end of the owner's next turn, prompted by something else entirely,
// escalates nothing — the occurrence stays offered to its owner until its
// ceiling.
func TestATurnTheOwnerNeverTookTheOccurrenceUpInEndsNothing(t *testing.T) {
	e, session, hub := humanQueueWorld(t)
	ctx := context.Background()
	at := e.Now().UTC()
	owner := recordOf(t, e, "claude-09")
	inc := incarnationKey(owner.lease.Incarnation)
	row := keepAttentionRow(t, e, hub, session, attentionStandsStill, "stands still", at, "still-1")
	e.noteInterventionRoute(ctx, row, ringOutcome{Status: ringDelivered, To: "claude-09", Route: routeOwnerHeard})
	// The owner's next turn: an unrelated prompt, ending with the occurrence
	// unread and unclaimed.
	if err := e.Store.PutTurn(owner.Handle, store.TurnRecord{Seq: 5, Phase: core.TurnWorking, At: at, Incarnation: owner.lease.Incarnation}); err != nil {
		t.Fatal(err)
	}
	e.turnEnded(ctx, owner.Handle, 5, inc)
	x := rowIntervention(t, e, session, store.InterventionStandstill, row)
	if x.Audience.EscalatedToHuman || x.OwnerTurn != nil {
		t.Fatalf("an unread occurrence after an unrelated turn ended: %+v", x)
	}
	if x.Claim == nil || x.Claim.State != store.ClaimOffered || x.Claim.Seat != string(core.PaneSeat("claude-09")) {
		t.Fatalf("the offer the occurrence opened with: %+v", x.Claim)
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

// An owner_then_human occurrence no live owner can be offered to enters the
// human queue in the commit that opens it: no seat may take up an occurrence
// that has no offer standing, and a missing offer is refused no_offer.
func TestAnOccurrenceNoLiveOwnerCanBeOfferedToOpensInTheHumanQueue(t *testing.T) {
	e, session, hub := humanQueueWorld(t)
	ctx := context.Background()
	at := e.Now().UTC()
	// The owner departs before the occurrence opens.
	leave(t, e, "claude-09")
	row := keepAttentionRow(t, e, hub, session, attentionStandsStill, "stands still", at, "still-1")
	it := rowIntervention(t, e, session, store.InterventionStandstill, row)
	if it.Claim != nil {
		t.Fatalf("an occurrence no live owner can be offered to opened with an offer: %+v", it.Claim)
	}
	if !it.Audience.EscalatedToHuman || it.Handoff == nil || it.Handoff.Reason != reasonNoLiveOwner || it.Handoff.By != handoffAutoBy {
		t.Fatalf("the occurrence no live owner can be offered to: %+v (handoff %+v)", it, it.Handoff)
	}
	if it.Delivery == nil || it.Delivery.Endpoint != "notes" || it.Delivery.State != store.SlotChosen {
		t.Fatalf("the slot of the occurrence no live owner can be offered to: %+v", it.Delivery)
	}
	if _, err := e.ClaimIntervention(ctx, noEnv, InterventionClaimRequest{Hub: hub, Occurrence: it.ID}); codeOf(err) != fault.Conflict || reasonOf(err) != "intervention_escalated" {
		t.Fatalf("a claim on an occurrence no live owner could be offered to: %v", err)
	}
}

// A missing offer is not authority to activate: an open occurrence with no
// claim record refuses every seat no_offer.
func TestAMissingOfferIsNoAuthorityToClaim(t *testing.T) {
	e, session, hub := humanQueueWorld(t)
	ctx := context.Background()
	at := e.Now().UTC()
	row := keepAttentionRow(t, e, hub, session, attentionStandsStill, "stands still", at, "still-1")
	id := rowIntervention(t, e, session, store.InterventionStandstill, row).ID
	if _, err := e.Store.CommitEpicState(ctx, session, at, func(st *store.EpicState) error {
		st.Intervention(id).Claim = nil
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ownerClaim(t, e, hub, id); codeOf(err) != fault.Conflict || reasonOf(err) != "no_offer" {
		t.Fatalf("a claim on an occurrence with no offer standing: %v", err)
	}
}

// A channel owner's offer names the Hub of the endpoint and the generation of
// its binding: a channel seat of another Hub is not the one the offer names,
// even at the same endpoint id.
func TestAChannelOwnersOfferNamesItsHubAndGeneration(t *testing.T) {
	e, key, hub, _ := channelSeatWorld(t)
	ctx := context.Background()
	if _, err := e.RegisterEndpoint(ctx, EndpointRequest{ID: "notes", Hub: hub, HumanSurface: true, Notify: NotifyAll}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.TakeEpic(ctx, noEnv, TakeRequest{Hub: hub, Session: key.SessionID, Force: true, Asked: "let notes own it"}); err != nil {
		t.Fatal(err)
	}
	at := e.Now().UTC()
	row := keepAttentionRow(t, e, hub, key.SessionID, attentionStandsStill, "stands still", at, "still-1")
	it := rowIntervention(t, e, key.SessionID, store.InterventionStandstill, row)
	if it.Claim == nil || it.Claim.Seat != string(core.ChannelSeat("notes")) || it.Claim.Hub != hub || it.Claim.Generation == 0 {
		t.Fatalf("the offer of a channel owner: %+v", it.Claim)
	}
	if err := claimOfferRefuses(it, claimPin{Seat: core.ChannelSeat("notes"), Gen: it.Claim.Generation, Hub: t.TempDir()}); codeOf(err) != fault.Conflict || reasonOf(err) != "claim_not_yours" {
		t.Fatalf("the same endpoint id of another Hub claiming the offer: %v", err)
	}
	if err := claimOfferRefuses(it, claimPin{Seat: core.ChannelSeat("notes"), Gen: it.Claim.Generation + 1, Hub: hub}); codeOf(err) != fault.Conflict || reasonOf(err) != "stale_generation" {
		t.Fatalf("another binding generation claiming the offer: %v", err)
	}
	res, err := e.ClaimIntervention(ctx, noEnv, InterventionClaimRequest{Hub: hub, Occurrence: it.ID})
	if err != nil || res.State != store.ClaimActive || res.Seat != core.ChannelSeat("notes") {
		t.Fatalf("the channel owner taking its offer up: %+v %v", res, err)
	}
}

// A slot chosen again is another choice: the sweep chooses the same endpoint
// again when the lease ran out, and the begin of the choice before it sends
// nothing (delivery_slot_moved) while the begin of the new choice is the one.
func TestTheBeginOfASlotChosenAgainSendsNothing(t *testing.T) {
	e, session, hub := humanQueueWorld(t)
	ctx := context.Background()
	at := e.Now().UTC()
	row := keepAttentionRow(t, e, hub, session, attentionQuestion, "Which branch?", at, "question-1")
	it0 := rowIntervention(t, e, session, store.InterventionLeadQuestion, row)
	if it0.Delivery == nil || it0.Delivery.Selection == "" {
		t.Fatalf("the slot chosen at open: %+v", it0.Delivery)
	}
	sel0 := it0.Delivery.Selection
	// The lease runs out; the sweep chooses the same endpoint again.
	e.Now = func() time.Time { return at.Add(deliverySlotTTL + time.Second) }
	if err := e.escalateDueInterventions(ctx, core.NewHubKey(fakeServer, hub), e.Now()); err != nil {
		t.Fatal(err)
	}
	it1 := rowIntervention(t, e, session, store.InterventionLeadQuestion, row)
	if it1.Delivery == nil || it1.Delivery.Endpoint != "notes" || it1.Delivery.Selection == sel0 {
		t.Fatalf("the slot chosen again: %+v (was %q)", it1.Delivery, sel0)
	}
	if _, err := e.ReportDelivery(ctx, noEnv, DeliveryRequest{Hub: hub, Occurrence: it0.ID, State: store.SlotBegun, Selection: sel0}); codeOf(err) != fault.Conflict || reasonOf(err) != "delivery_slot_moved" {
		t.Fatalf("the begin of the choice before it: %v", err)
	}
	res, err := e.ReportDelivery(ctx, noEnv, DeliveryRequest{Hub: hub, Occurrence: it0.ID, State: store.SlotBegun, Selection: it1.Delivery.Selection})
	if err != nil || res.State != store.SlotBegun || res.Attempt != 1 {
		t.Fatalf("the begin of the slot chosen again: %+v %v", res, err)
	}
}

// The begin revalidates the facts the slot was chosen on: an endpoint that
// reported itself held or unreachable, or whose notify scope no longer covers
// the occurrence, takes no slot of it — the begin is refused and the sweep
// chooses again.
func TestTheBeginIsRefusedWhenTheEndpointIsNotToldOfTheOccurrence(t *testing.T) {
	e, session, hub := humanQueueWorld(t)
	ctx := context.Background()
	at := e.Now().UTC()
	row := keepAttentionRow(t, e, hub, session, attentionQuestion, "Which branch?", at, "question-1")
	it := rowIntervention(t, e, session, store.InterventionLeadQuestion, row)
	if it.Delivery == nil || it.Delivery.Endpoint != "notes" {
		t.Fatalf("the slot at open: %+v", it.Delivery)
	}
	op, err := e.ResolveOperator(noEnv)
	if err != nil {
		t.Fatal(err)
	}
	held := "screen_locked"
	if _, err := e.ReportEndpoint(ctx, op, EndpointReport{ID: "notes", Hub: hub, HoldReason: &held}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ReportDelivery(ctx, noEnv, DeliveryRequest{Hub: hub, Occurrence: it.ID, State: store.SlotBegun, Selection: it.Delivery.Selection}); codeOf(err) != fault.Conflict || reasonOf(err) != "delivery_not_eligible" {
		t.Fatalf("the begin of a held endpoint: %v", err)
	}
	none := ""
	if _, err := e.ReportEndpoint(ctx, op, EndpointReport{ID: "notes", Hub: hub, HoldReason: &none, Reachable: "false"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ReportDelivery(ctx, noEnv, DeliveryRequest{Hub: hub, Occurrence: it.ID, State: store.SlotBegun, Selection: it.Delivery.Selection}); codeOf(err) != fault.Conflict || reasonOf(err) != "delivery_not_eligible" {
		t.Fatalf("the begin of an unreachable endpoint: %v", err)
	}
	if _, err := e.ReportEndpoint(ctx, op, EndpointReport{ID: "notes", Hub: hub, Reachable: "true"}); err != nil {
		t.Fatal(err)
	}
	// The endpoint is told only what it owns, and this occurrence is not its.
	if _, err := e.RegisterEndpoint(ctx, EndpointRequest{ID: "notes", Hub: hub, HumanSurface: true, Notify: NotifyOwned}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ReportDelivery(ctx, noEnv, DeliveryRequest{Hub: hub, Occurrence: it.ID, State: store.SlotBegun, Selection: it.Delivery.Selection}); codeOf(err) != fault.Conflict || reasonOf(err) != "delivery_not_eligible" {
		t.Fatalf("the begin of an endpoint whose scope no longer covers the occurrence: %v", err)
	}
}

// The sweep keeps a slot only while the choice would still be made: an
// endpoint moved to notify=owned, not the occurrence's owner, is no slot of
// it, and the slot moves to the endpoint still told of the occurrence.
func TestASlotIsKeptOnlyWhileItsEndpointIsStillToldOfTheOccurrence(t *testing.T) {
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
		t.Fatalf("the slot at open: %+v", it.Delivery)
	}
	// alpha is told only what it owns now, and this occurrence is not its.
	if _, err := e.RegisterEndpoint(ctx, EndpointRequest{ID: "alpha", Hub: hub, HumanSurface: true, Notify: NotifyOwned}); err != nil {
		t.Fatal(err)
	}
	if err := e.escalateDueInterventions(ctx, core.NewHubKey(fakeServer, hub), at.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	x := rowIntervention(t, e, session, store.InterventionLeadQuestion, row)
	if x.Delivery == nil || x.Delivery.Endpoint != "beta" || x.Delivery.State != store.SlotChosen {
		t.Fatalf("the slot after its endpoint stopped being told of the occurrence: %+v", x.Delivery)
	}
}

// A handoff rests on a coherent publication tuple: the hand-back it names,
// its digest, and the grant revision that hand-back declared. An owner's
// handoff naming a hand-back an amendment has since invalidated is refused
// stale_hand_back, and the factual handoff an occurrence commits names the
// evidence as it was when the occurrence opened, not the grant head then.
func TestAHandoffRestsOnTheHandBacksOwnGrantRevision(t *testing.T) {
	e, session, hub := humanQueueWorld(t)
	ctx := context.Background()
	at := e.Now().UTC()
	if err := e.Store.PutHandBack(session, store.HandBack{By: "claude-09", At: at, Body: "done", Seq: 1, Digest: "d1", GrantRevision: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Store.CommitEpicState(ctx, session, at, func(st *store.EpicState) error {
		st.GrantRevision = 1
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	id, _, err := e.openIntervention(ctx, InterventionRequest{Session: session, Kind: store.InterventionHandBack, Occurrence: "1", HandBackSeq: 1,
		HandBackDigest: "d1", HandBackRevision: 1, Summary: "done", At: at})
	if err != nil {
		t.Fatal(err)
	}
	it := interventionOf(t, e, session, store.InterventionHandBack, "1")
	if it.HandBackDigest != "d1" || it.GrantRevision != 1 {
		t.Fatalf("the publication tuple the occurrence opened against: digest %q, revision %d", it.HandBackDigest, it.GrantRevision)
	}
	if it.Handoff == nil || it.Handoff.HandBackSeq != 1 || it.Handoff.HandBackDigest != "d1" || it.Handoff.GrantRevision != 1 {
		t.Fatalf("the factual handoff at open: %+v", it.Handoff)
	}
	// An amendment advanced the grant head to revision 2: the hand-back
	// declared under revision 1 is stale evidence.
	if _, err := e.Store.CommitEpicState(ctx, session, at, func(st *store.EpicState) error {
		st.GrantRevision = 2
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.EscalateIntervention(ctx, noEnv, InterventionEscalateRequest{Hub: hub, Occurrence: id, Summary: "x", HandBackSeq: 1, HandBackDigest: "d1", ChecksOK: true}); codeOf(err) != fault.Conflict || reasonOf(err) != "stale_hand_back" {
		t.Fatalf("an owner's handoff resting on stale evidence: %v", err)
	}
	// The lead handed back again under revision 2: that evidence holds, and
	// the handoff names the revision it declared.
	if err := e.Store.PutHandBack(session, store.HandBack{By: "claude-09", At: at, Body: "done again", Seq: 2, Digest: "d2", GrantRevision: 2}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.EscalateIntervention(ctx, noEnv, InterventionEscalateRequest{Hub: hub, Occurrence: id, Summary: "x", HandBackSeq: 2, HandBackDigest: "d2", ChecksOK: true}); err != nil {
		t.Fatalf("an owner's handoff on the published hand-back: %v", err)
	}
	x := interventionOf(t, e, session, store.InterventionHandBack, "1")
	if x.Handoff == nil || x.Handoff.HandBackSeq != 2 || x.Handoff.HandBackDigest != "d2" || x.Handoff.GrantRevision != 2 {
		t.Fatalf("the handoff of the owner: %+v", x.Handoff)
	}
}

// A claim is taken up at the binding the offer names, and that binding is
// read again as the claim commits: a channel endpoint whose binding closed
// after the caller resolved, or was bound again, is no seat to take the offer
// up at — the offer is of the binding that held it, and another binding is
// another lease.
func TestAClaimIsNotTakenUpAtABindingThatEnded(t *testing.T) {
	e, key, hub, _ := channelSeatWorld(t)
	ctx := context.Background()
	if _, err := e.RegisterEndpoint(ctx, EndpointRequest{ID: "notes", Hub: hub, HumanSurface: true, Notify: NotifyAll}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.TakeEpic(ctx, noEnv, TakeRequest{Hub: hub, Session: key.SessionID, Force: true, Asked: "let notes own it"}); err != nil {
		t.Fatal(err)
	}
	at := e.Now().UTC()
	row := keepAttentionRow(t, e, hub, key.SessionID, attentionStandsStill, "stands still", at, "still-1")
	it := rowIntervention(t, e, key.SessionID, store.InterventionStandstill, row)
	if it.Claim == nil || it.Claim.Seat != string(core.ChannelSeat("notes")) || it.Claim.Hub != hub {
		t.Fatalf("the offer of the channel owner: %+v", it.Claim)
	}
	// The claimant resolved at the binding that holds the offer; the binding
	// closes before the claim commits.
	op, err := e.ResolveOperator(noEnv)
	if err != nil {
		t.Fatal(err)
	}
	pin := claimantPin(op)
	if _, err := e.CloseEndpoint(ctx, EndpointRequest{ID: "notes", Hub: hub}); err != nil {
		t.Fatal(err)
	}
	if err := e.claimantStands(pin); codeOf(err) != fault.Conflict || reasonOf(err) != "stale_generation" {
		t.Fatalf("a claim taken up at a binding that closed: %v", err)
	}
	// Bound again: the new binding is another generation, and the offer is of
	// the binding before it.
	if _, err := e.OpenEndpoint(ctx, EndpointRequest{ID: "notes", Hub: hub, PID: channelPID}); err != nil {
		t.Fatal(err)
	}
	op, err = e.ResolveOperator(noEnv)
	if err != nil {
		t.Fatal(err)
	}
	if next := claimantPin(op); next.Gen == pin.Gen {
		t.Fatalf("the binding opened again is generation %d, the same as before", next.Gen)
	}
	if _, err := e.ClaimIntervention(ctx, noEnv, InterventionClaimRequest{Hub: hub, Occurrence: it.ID}); codeOf(err) != fault.Conflict || reasonOf(err) != "stale_generation" {
		t.Fatalf("the binding opened again taking the offer up: %v", err)
	}
}

// A pane offer names the agent that ran the handle when it opened: another
// process of the handle is not the agent it was offered to, and the offer
// does not bind to it, nor does a claim stand at an agent that has departed.
func TestAPaneOfferNamesTheAgentsIncarnation(t *testing.T) {
	e, session, hub := humanQueueWorld(t)
	at := e.Now().UTC()
	owner := recordOf(t, e, "claude-09")
	inc := incarnationKey(owner.lease.Incarnation)
	row := keepAttentionRow(t, e, hub, session, attentionStandsStill, "stands still", at, "still-1")
	it := rowIntervention(t, e, session, store.InterventionStandstill, row)
	if it.Claim == nil || it.Claim.Incarnation != inc {
		t.Fatalf("the offer of the pane owner: %+v (the agent runs as %s)", it.Claim, inc)
	}
	// The owner departs, and another process adopts the handle.
	leave(t, e, "claude-09")
	if err := e.claimantStands(claimPin{Seat: core.PaneSeat("claude-09"), Inc: inc}); codeOf(err) != fault.Conflict || reasonOf(err) != "stale_incarnation" {
		t.Fatalf("a claim taken up at an agent that departed: %v", err)
	}
	s := seedOf(recordOf(t, e, "claude-09"))
	s.AgentPID = owner.lease.Incarnation.PID + 100
	s.DepartedAt, s.DepartReason = nil, ""
	s.AdoptedAt = at
	put(t, e, s)
	if next := recordOf(t, e, "claude-09"); incarnationKey(next.lease.Incarnation) == inc {
		t.Fatalf("the handle is still run by %s", inc)
	}
	if _, err := ownerClaim(t, e, hub, it.ID); codeOf(err) != fault.Conflict || reasonOf(err) != "stale_incarnation" {
		t.Fatalf("another process of the handle taking the offer up: %v", err)
	}
}

// A hand-back's ref carries its publication tuple into the occurrence that
// opens for it: the callback for a report the Epic's lifecycle still lists
// records that report's digest and the grant revision it declared, not the
// grant head of the moment nor the report stored now; a ref that carries no
// digest leaves the evidence unknown.
func TestAHandBackRefCarriesItsOwnPublicationTuple(t *testing.T) {
	e, session, _ := humanQueueWorld(t)
	ctx := context.Background()
	at := e.Now().UTC()
	if _, err := e.Store.CommitEpicState(ctx, session, at, func(st *store.EpicState) error {
		st.GrantRevision = 2
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// The stored hand-back is report 2; the callback runs for report 1's ref.
	if err := e.Store.PutHandBack(session, store.HandBack{By: "claude-09", At: at, Body: "report two", Seq: 2, Digest: "d2", GrantRevision: 2}); err != nil {
		t.Fatal(err)
	}
	ref := store.HandBackRef{Seq: 1, Digest: "d1", By: "claude-09", At: at.Add(-time.Minute), GrantRevision: 1}
	e.noteHandBackIntervention(ctx, session, ref, nil, at)
	it := interventionOf(t, e, session, store.InterventionHandBack, "1")
	if it.HandBackSeq != 1 || it.HandBackDigest != "d1" || it.GrantRevision != 1 {
		t.Fatalf("the tuple the occurrence of report 1 opened against: seq %d digest %q revision %d", it.HandBackSeq, it.HandBackDigest, it.GrantRevision)
	}
	if it.Handoff == nil || it.Handoff.HandBackSeq != 1 || it.Handoff.HandBackDigest != "d1" || it.Handoff.GrantRevision != 1 {
		t.Fatalf("the factual handoff of report 1: %+v", it.Handoff)
	}
	// A ref that carries no digest names evidence unknown: the grant head is
	// not taken for the revision the hand-back was verified against.
	ref = store.HandBackRef{Seq: 3, By: "claude-09", At: at, GrantRevision: 2}
	e.noteHandBackIntervention(ctx, session, ref, nil, at)
	x := interventionOf(t, e, session, store.InterventionHandBack, "3")
	if x.HandBackDigest != "" || x.GrantRevision != 0 {
		t.Fatalf("the tuple of a ref that carries none: digest %q revision %d", x.HandBackDigest, x.GrantRevision)
	}
	if x.Handoff == nil || x.Handoff.GrantRevision != 0 || x.Handoff.HandBackDigest != "" {
		t.Fatalf("the factual handoff of a ref that carries none: %+v", x.Handoff)
	}
}

// The end of the turn that took an occurrence up is durable in the turn
// ledger, so the sweep makes it good when the turn's own callback could not:
// a claim whose turn the ledger no longer runs as working — idle, another
// seq, another incarnation — is escalated by the sweep with a factual
// handoff, while a turn still running escalates nothing.
func TestATurnThatEndedInTheLedgerEscalatesInTheSweep(t *testing.T) {
	e, session, hub := humanQueueWorld(t)
	ctx := context.Background()
	at := e.Now().UTC()
	owner := recordOf(t, e, "claude-09")
	inc := incarnationKey(owner.lease.Incarnation)
	if err := e.Store.PutTurn(owner.Handle, store.TurnRecord{Seq: 4, Phase: core.TurnWorking, At: at, Incarnation: owner.lease.Incarnation}); err != nil {
		t.Fatal(err)
	}
	row := keepAttentionRow(t, e, hub, session, attentionStandsStill, "stands still", at, "still-1")
	id := rowIntervention(t, e, session, store.InterventionStandstill, row).ID
	if _, err := ownerClaim(t, e, hub, id); err != nil {
		t.Fatalf("the owner claims %s: %v", id, err)
	}
	key := core.NewHubKey(fakeServer, hub)
	// The turn still runs: the sweep escalates nothing.
	if err := e.escalateDueInterventions(ctx, key, at.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if x := rowIntervention(t, e, session, store.InterventionStandstill, row); x.Audience.EscalatedToHuman || x.Claim == nil || x.Claim.State != store.ClaimActive {
		t.Fatalf("an occurrence whose turn still runs: %+v", x)
	}
	// The turn ends in the ledger and its own escalation commits nothing.
	if err := e.Store.PutTurn(owner.Handle, store.TurnRecord{Seq: 4, Phase: core.TurnIdle, At: at.Add(2 * time.Second), Incarnation: owner.lease.Incarnation}); err != nil {
		t.Fatal(err)
	}
	if err := e.escalateDueInterventions(ctx, key, at.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}
	x := rowIntervention(t, e, session, store.InterventionStandstill, row)
	if !x.Audience.EscalatedToHuman || x.WorkEpoch != 1 || x.Claim != nil {
		t.Fatalf("the occurrence after its owner's turn ended in the ledger: %+v", x)
	}
	if x.Handoff == nil || x.Handoff.Reason != reasonTurnEnded || x.Handoff.By != handoffAutoBy {
		t.Fatalf("the handoff of the turn's end: %+v", x.Handoff)
	}
	if x.Delivery == nil || x.Delivery.Endpoint != "notes" || x.Delivery.State != store.SlotChosen {
		t.Fatalf("the slot of the turn's end: %+v", x.Delivery)
	}
	if inc == "" {
		t.Fatal("the owner runs as no incarnation")
	}
}

// An endpoint told only what it owns is the occurrence's owner in the Hub of
// its seat: the same endpoint id in another Hub is another seat, and the
// owner an escalation cleared the claim of still stands for the slot chosen.
func TestAnOwnedOnlyEndpointIsTheOwnersInItsOwnHub(t *testing.T) {
	e, key, hub, _ := channelSeatWorld(t)
	ctx := context.Background()
	if _, err := e.RegisterEndpoint(ctx, EndpointRequest{ID: "notes", Hub: hub, HumanSurface: true, Notify: NotifyOwned}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.TakeEpic(ctx, noEnv, TakeRequest{Hub: hub, Session: key.SessionID, Force: true, Asked: "let notes own it"}); err != nil {
		t.Fatal(err)
	}
	// Another Hub of the Epic has an endpoint of the same id, told only what
	// it owns too, and the user's preference: it is no owner of this
	// occurrence, so it is told nothing of it.
	other := physical(t, t.TempDir())
	if _, err := e.RegisterEndpoint(ctx, EndpointRequest{ID: "notes", Hub: other, HumanSurface: true, Notify: NotifyOwned, Priority: 9}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.OpenEndpoint(ctx, EndpointRequest{ID: "notes", Hub: other, PID: channelPID + 1}); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.PutLink(core.Link{Hub: core.NewHubKey(fakeServer, other), Epic: core.SessionKey{Server: fakeServer, SessionID: key.SessionID}}); err != nil {
		t.Fatal(err)
	}
	at := e.Now().UTC()
	row := keepAttentionRow(t, e, hub, key.SessionID, attentionStandsStill, "stands still", at, "still-1")
	it := rowIntervention(t, e, key.SessionID, store.InterventionStandstill, row)
	if it.Audience.OwnerTarget != string(core.ChannelSeat("notes")) || it.Audience.OwnerHub != hub {
		t.Fatalf("the owner the occurrence opened with: target %q hub %q", it.Audience.OwnerTarget, it.Audience.OwnerHub)
	}
	esc, err := e.EscalateIntervention(ctx, noEnv, InterventionEscalateRequest{Hub: hub, Occurrence: it.ID, Summary: "needs the user"})
	if err != nil || !esc.Escalated {
		t.Fatalf("the escalation: %+v %v", esc, err)
	}
	x := rowIntervention(t, e, key.SessionID, store.InterventionStandstill, row)
	if x.Delivery == nil || x.Delivery.Endpoint != "notes" || x.Delivery.Hub != hub {
		t.Fatalf("the slot of the owner's own Hub: %+v", x.Delivery)
	}
	if x.Audience.OwnerTarget != string(core.ChannelSeat("notes")) || x.Audience.OwnerHub != hub {
		t.Fatalf("the owner after the escalation cleared the claim: %+v", x.Audience)
	}
}

// The sweep reads an owner's binding as the claim recorded it: a channel
// binding that closed and was opened again at a higher generation is the
// ended binding the claim named, so the sweep escalates the occurrence as
// owner_departed rather than holding a claim at a generation no process
// binds.
func TestTheSweepEscalatesAClaimWhoseBindingWasOpenedAgain(t *testing.T) {
	e, key, hub, _ := channelSeatWorld(t)
	ctx := context.Background()
	if _, err := e.RegisterEndpoint(ctx, EndpointRequest{ID: "notes", Hub: hub, HumanSurface: true, Notify: NotifyAll}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.TakeEpic(ctx, noEnv, TakeRequest{Hub: hub, Session: key.SessionID, Force: true, Asked: "let notes own it"}); err != nil {
		t.Fatal(err)
	}
	at := e.Now().UTC()
	row := keepAttentionRow(t, e, hub, key.SessionID, attentionStandsStill, "stands still", at, "still-1")
	it := rowIntervention(t, e, key.SessionID, store.InterventionStandstill, row)
	if _, err := e.ClaimIntervention(ctx, noEnv, InterventionClaimRequest{Hub: hub, Occurrence: it.ID}); err != nil {
		t.Fatal(err)
	}
	gen := rowIntervention(t, e, key.SessionID, store.InterventionStandstill, row).Claim.Generation
	if _, err := e.CloseEndpoint(ctx, EndpointRequest{ID: "notes", Hub: hub}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.OpenEndpoint(ctx, EndpointRequest{ID: "notes", Hub: hub, PID: channelPID}); err != nil {
		t.Fatal(err)
	}
	if next := rowIntervention(t, e, key.SessionID, store.InterventionStandstill, row); next.Claim == nil || next.Claim.Generation != gen {
		t.Fatalf("the claim after the binding opened again: %+v (was generation %d)", next.Claim, gen)
	}
	if err := e.escalateDueInterventions(ctx, core.NewHubKey(fakeServer, hub), at.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	x := rowIntervention(t, e, key.SessionID, store.InterventionStandstill, row)
	if !x.Audience.EscalatedToHuman || x.WorkEpoch != 1 || x.Claim != nil || x.Handoff == nil || x.Handoff.Reason != reasonOwnerGone {
		t.Fatalf("the occurrence after its binding opened again: %+v (handoff %+v)", x, x.Handoff)
	}
}

// The sweep of one Hub reads the owner's binding in the Hub the claim names:
// a same-id endpoint of another Hub the Epic is linked to, closed, is no
// departure of an owner whose binding of its own Hub is live.
func TestSweepingAnotherHubLeavesAnOwnersLiveClaimStanding(t *testing.T) {
	e, key, hub, _ := channelSeatWorld(t)
	ctx := context.Background()
	if _, err := e.RegisterEndpoint(ctx, EndpointRequest{ID: "notes", Hub: hub, HumanSurface: true, Notify: NotifyAll}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.TakeEpic(ctx, noEnv, TakeRequest{Hub: hub, Session: key.SessionID, Force: true, Asked: "let notes own it"}); err != nil {
		t.Fatal(err)
	}
	at := e.Now().UTC()
	row := keepAttentionRow(t, e, hub, key.SessionID, attentionStandsStill, "stands still", at, "still-1")
	it := rowIntervention(t, e, key.SessionID, store.InterventionStandstill, row)
	if _, err := e.ClaimIntervention(ctx, noEnv, InterventionClaimRequest{Hub: hub, Occurrence: it.ID}); err != nil {
		t.Fatal(err)
	}
	other := physical(t, t.TempDir())
	if _, err := e.RegisterEndpoint(ctx, EndpointRequest{ID: "notes", Hub: other}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.OpenEndpoint(ctx, EndpointRequest{ID: "notes", Hub: other, PID: channelPID + 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.CloseEndpoint(ctx, EndpointRequest{ID: "notes", Hub: other}); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.PutLink(core.Link{Hub: core.NewHubKey(fakeServer, other), Epic: core.SessionKey{Server: fakeServer, SessionID: key.SessionID}}); err != nil {
		t.Fatal(err)
	}
	if err := e.escalateDueInterventions(ctx, core.NewHubKey(fakeServer, other), at.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	x := rowIntervention(t, e, key.SessionID, store.InterventionStandstill, row)
	if x.Audience.EscalatedToHuman || x.Claim == nil || x.Claim.State != store.ClaimActive {
		t.Fatalf("the occurrence after another Hub was swept: %+v (claim %+v)", x, x.Claim)
	}
}

// A retry of the same claim is no renewal while the turn that took the
// occurrence up has ended: the end of that turn escalates the occurrence in
// the retry's place, and the association it was taken up under stands — the
// turn the owner runs now does not replace it.
func TestARetryOfAClaimWhoseTurnEndedEscalatesIt(t *testing.T) {
	e, session, hub := humanQueueWorld(t)
	at := e.Now().UTC()
	owner := recordOf(t, e, "claude-09")
	if err := e.Store.PutTurn(owner.Handle, store.TurnRecord{Seq: 4, Phase: core.TurnWorking, At: at, Incarnation: owner.lease.Incarnation}); err != nil {
		t.Fatal(err)
	}
	row := keepAttentionRow(t, e, hub, session, attentionStandsStill, "stands still", at, "still-1")
	id := rowIntervention(t, e, session, store.InterventionStandstill, row).ID
	if _, err := ownerClaim(t, e, hub, id); err != nil {
		t.Fatalf("the owner claims %s: %v", id, err)
	}
	if x := rowIntervention(t, e, session, store.InterventionStandstill, row); x.OwnerTurn == nil || x.OwnerTurn.Seq != 4 {
		t.Fatalf("the turn the claim bound: %+v", x.OwnerTurn)
	}
	// Turn 4 ends in the ledger without its callback, and the owner runs
	// turn 5 when it retries the claim.
	if err := e.Store.PutTurn(owner.Handle, store.TurnRecord{Seq: 4, Phase: core.TurnIdle, At: at.Add(time.Second), Incarnation: owner.lease.Incarnation}); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.PutTurn(owner.Handle, store.TurnRecord{Seq: 5, Phase: core.TurnWorking, At: at.Add(2 * time.Second), Incarnation: owner.lease.Incarnation}); err != nil {
		t.Fatal(err)
	}
	if _, err := ownerClaim(t, e, hub, id); codeOf(err) != fault.Conflict || reasonOf(err) != "intervention_escalated" {
		t.Fatalf("a retry against a claim whose turn ended: %v", err)
	}
	x := rowIntervention(t, e, session, store.InterventionStandstill, row)
	if !x.Audience.EscalatedToHuman || x.WorkEpoch != 1 || x.Claim != nil || x.OwnerTurn == nil || x.OwnerTurn.Seq != 4 {
		t.Fatalf("the occurrence after the retry: %+v (turn %+v)", x, x.OwnerTurn)
	}
	if x.Handoff == nil || x.Handoff.Reason != reasonTurnEnded {
		t.Fatalf("the handoff of the ended turn: %+v", x.Handoff)
	}
}

// The owner's binding departing is the escalation whichever observer meets it
// first: a contending claim that finds the pinned binding closed and bound
// again commits the human-queue transition in place of the replacement claim
// it asked for, and the work epoch advances.
func TestAContendingClaimEscalatesAnOwnersDepartedBinding(t *testing.T) {
	e, key, hub, _ := channelSeatWorld(t)
	ctx := context.Background()
	if _, err := e.RegisterEndpoint(ctx, EndpointRequest{ID: "notes", Hub: hub, HumanSurface: true, Notify: NotifyAll}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.TakeEpic(ctx, noEnv, TakeRequest{Hub: hub, Session: key.SessionID, Force: true, Asked: "let notes own it"}); err != nil {
		t.Fatal(err)
	}
	at := e.Now().UTC()
	row := keepAttentionRow(t, e, hub, key.SessionID, attentionStandsStill, "stands still", at, "still-1")
	id := rowIntervention(t, e, key.SessionID, store.InterventionStandstill, row).ID
	if _, err := e.ClaimIntervention(ctx, noEnv, InterventionClaimRequest{Hub: hub, Occurrence: id}); err != nil {
		t.Fatalf("the owner claims %s: %v", id, err)
	}
	// The owner's endpoint closes and opens again at the next generation,
	// and another seat of the Hub contends for the occurrence before the
	// sweep and before the lease ran out.
	if _, err := e.CloseEndpoint(ctx, EndpointRequest{ID: "notes", Hub: hub}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.OpenEndpoint(ctx, EndpointRequest{ID: "notes", Hub: hub, PID: channelPID}); err != nil {
		t.Fatal(err)
	}
	block := recordOf(t, e, "claude-07").BlockID
	_, err := asPane(e, block).ClaimIntervention(ctx, paneEnv(block), InterventionClaimRequest{Hub: hub, Occurrence: id})
	if codeOf(err) != fault.Conflict || reasonOf(err) != "intervention_escalated" {
		t.Fatalf("a contending claim on an occurrence whose owner's binding departed: %v", err)
	}
	x := rowIntervention(t, e, key.SessionID, store.InterventionStandstill, row)
	if !x.Audience.EscalatedToHuman || x.WorkEpoch != 1 || x.Claim != nil || x.Handoff == nil || x.Handoff.Reason != reasonOwnerGone {
		t.Fatalf("the occurrence after the contending claim: %+v (handoff %+v)", x, x.Handoff)
	}
}

// The end of the bound turn is the escalation whichever seat asks after the
// lease ran out: another seat's claim commits the human-queue transition in
// place of taking the occurrence over, and the association with the turn it
// was taken up under stands.
func TestACompetingClaimEscalatesAClaimWhoseTurnEnded(t *testing.T) {
	e, session, hub := humanQueueWorld(t)
	ctx := context.Background()
	at := e.Now().UTC()
	owner := recordOf(t, e, "claude-09")
	if err := e.Store.PutTurn(owner.Handle, store.TurnRecord{Seq: 4, Phase: core.TurnWorking, At: at, Incarnation: owner.lease.Incarnation}); err != nil {
		t.Fatal(err)
	}
	row := keepAttentionRow(t, e, hub, session, attentionStandsStill, "stands still", at, "still-1")
	id := rowIntervention(t, e, session, store.InterventionStandstill, row).ID
	if _, err := ownerClaim(t, e, hub, id); err != nil {
		t.Fatalf("the owner claims %s: %v", id, err)
	}
	// Turn 4 ends in the ledger without its callback, the lease runs out,
	// and the registered channel seat of the Hub claims the occurrence.
	if err := e.Store.PutTurn(owner.Handle, store.TurnRecord{Seq: 4, Phase: core.TurnIdle, At: at.Add(time.Second), Incarnation: owner.lease.Incarnation}); err != nil {
		t.Fatal(err)
	}
	e.Now = func() time.Time { return at.Add(claimLeaseTTL + time.Second) }
	if _, err := e.ClaimIntervention(ctx, noEnv, InterventionClaimRequest{Hub: hub, Occurrence: id}); codeOf(err) != fault.Conflict || reasonOf(err) != "intervention_escalated" {
		t.Fatalf("a competing claim after the bound turn ended: %v", err)
	}
	x := rowIntervention(t, e, session, store.InterventionStandstill, row)
	if !x.Audience.EscalatedToHuman || x.WorkEpoch != 1 || x.Claim != nil || x.OwnerTurn == nil || x.OwnerTurn.Seq != 4 {
		t.Fatalf("the occurrence after the competing claim: %+v (turn %+v)", x, x.OwnerTurn)
	}
	if x.Handoff == nil || x.Handoff.Reason != reasonTurnEnded {
		t.Fatalf("the handoff of the ended turn: %+v", x.Handoff)
	}
}
