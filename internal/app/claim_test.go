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
// told everything of its Hub, and one Epic of it.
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

// An owner_then_human occurrence opens with the one claim offered to its
// owner under the occurrence's work epoch, and its ceiling as its hard
// deadline; a human_only occurrence enters the human queue in the commit that
// opens it, with the one delivery slot chosen from the Hub's endpoints.
func TestAnOccurrenceOpensOfferedOrInTheHumanQueue(t *testing.T) {
	e, session, hub := humanQueueWorld(t)
	at := e.Now().UTC()
	row := keepAttentionRow(t, e, hub, session, attentionStandsStill, "stands still", at, "still-1")
	it := rowIntervention(t, e, session, store.InterventionStandstill, row)
	if it.Claim == nil || it.Claim.State != store.ClaimOffered || it.Claim.WorkEpoch != 0 || it.WorkEpoch != 0 {
		t.Fatalf("the claim of an owner_then_human occurrence: %+v (work epoch %d)", it.Claim, it.WorkEpoch)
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
}

// The one claim on an occurrence is a seat's alone: another seat's live claim
// is refused intervention_claimed, and an escalation clears the claim,
// advances the work epoch, attaches the handoff, and chooses the delivery
// slot in the same commit.
func TestClaimingAnOccurrenceHoldsItAgainstAnotherSeat(t *testing.T) {
	e, session, hub := humanQueueWorld(t)
	ctx := context.Background()
	at := e.Now().UTC()
	row := keepAttentionRow(t, e, hub, session, attentionStandsStill, "stands still", at, "still-1")
	id := rowIntervention(t, e, session, store.InterventionStandstill, row).ID

	res, err := e.ClaimIntervention(ctx, noEnv, InterventionClaimRequest{Hub: hub, Occurrence: id})
	if err != nil {
		t.Fatalf("the channel seat claims %s: %v", id, err)
	}
	if res.State != store.ClaimActive || res.Seat != core.ChannelSeat("notes") || res.WorkEpoch != 0 || !res.Changed {
		t.Fatalf("the claim taken up: %+v", res)
	}
	if again, err := e.ClaimIntervention(ctx, noEnv, InterventionClaimRequest{Hub: hub, Occurrence: id}); err != nil || again.Changed {
		t.Fatalf("the same seat claiming again: %+v %v", again, err)
	}
	block := recordOf(t, e, "claude-09").BlockID
	if _, err := asPane(e, block).ClaimIntervention(ctx, paneEnv(block), InterventionClaimRequest{Hub: hub, Occurrence: id}); codeOf(err) != fault.Conflict || reasonOf(err) != "intervention_claimed" {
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
	if _, err := e.ClaimIntervention(ctx, noEnv, InterventionClaimRequest{Hub: hub, Occurrence: id}); codeOf(err) != fault.Conflict || reasonOf(err) != "intervention_escalated" {
		t.Fatalf("a claim on an occurrence in the human queue: %v", err)
	}
}

// The delivery slot is chosen, not sent: the endpoint the slot was chosen for
// begins the attempt before anything leaves, and an occurrence resolved before
// the begin is refused already_resolved. Another endpoint of the Hub is not
// the slot's.
func TestTheDeliverySlotIsBegunByItsEndpointBeforeItSends(t *testing.T) {
	e, session, hub := humanQueueWorld(t)
	ctx := context.Background()
	at := e.Now().UTC()
	row := keepAttentionRow(t, e, hub, session, attentionQuestion, "Which branch?", at, "question-1")
	id := rowIntervention(t, e, session, store.InterventionLeadQuestion, row).ID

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
	acc, err := e.ReportDelivery(ctx, noEnv, DeliveryRequest{Hub: hub, Occurrence: id, State: store.SlotAccepted, Ref: "msg-31"})
	if err != nil || acc.State != store.SlotAccepted || acc.Ref != "msg-31" || !acc.Changed {
		t.Fatalf("the accepted delivery: %+v %v", acc, err)
	}
	if again, err := e.ReportDelivery(ctx, noEnv, DeliveryRequest{Hub: hub, Occurrence: id, State: store.SlotAccepted, Ref: "msg-31"}); err != nil || again.Changed {
		t.Fatalf("the same accepted report again: %+v %v", again, err)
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

// The ceiling of an owner_then_human occurrence is its hard deadline: the
// sweep that finds it passed escalates in one commit — the claim cleared, the
// work epoch advanced, the delivery slot chosen.
func TestTheCeilingEscalatesTheClaimAndChoosesTheSlot(t *testing.T) {
	e, session, hub := humanQueueWorld(t)
	ctx := context.Background()
	at := e.Now().UTC()
	row := keepAttentionRow(t, e, hub, session, attentionStandsStill, "stands still", at, "still-1")
	id := rowIntervention(t, e, session, store.InterventionStandstill, row).ID
	if _, err := e.ClaimIntervention(ctx, noEnv, InterventionClaimRequest{Hub: hub, Occurrence: id}); err != nil {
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
}
