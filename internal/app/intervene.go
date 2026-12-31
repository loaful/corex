package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// Interventions are the first-class record of what an Epic waits on or
// suffers: each is kept in the Epic's state record (store.EpicState) under a
// stable occurrence id, opened by the thing that raised it (a Hub inbox
// attention row, a lead's question or flag, an amendment, a hand-back) and
// resolved by corex alone, for the object it is about (resolveFor) — a plain
// message, another object's approval, or a peer-woken turn resolves nothing.
//
// Every change of an intervention is committed with the facts it describes
// (CommitEpicState) and published to the Hubs' journals (PublishEpicState):
// the projection a consumer reads (state.json and the journal) is the only
// authority for what is open.

// interventionEscalateAfter is how long an owner_then_human intervention may
// stay open before it asks the human queue as well (store.InterventionAudience
// EscalateAt). It is the ceiling of I6's bounded escalation: the recorded
// route_reason says why an owner was not reached; the TTL bounds how long the
// wait may last.
const interventionEscalateAfter = 30 * time.Minute

// resolution reasons, what a resolved_reson says closed the intervention.
const (
	resolveAnswered   = "answered"        // the Operator answered this question
	resolveDisposed   = "disposed"        // the Operator answered this flag in place
	resolveApproved   = "approved"        // the amendment was approved
	resolveDropped    = "dropped"         // the amendment was dropped
	resolveVoid       = "void"            // the amendment became void
	resolveSuperseded = "superseded"      // a newer hand-back replaced it
	resolveClosed     = "epic_closed"     // the Epic closed
	resolveWithdrawn  = "withdrawn"       // the leader withdrew it
	resolveRecovered  = "recovered"       // the fault ended: the lead took a new turn
	resolveTakenOver  = "taken_over"      // revive brought a lead back
	resolveCleared    = "cleared"         // the dialog cleared or the member moved on
	resolveDeparted   = "member_departed" // the member waiting at the dialog departed
)

// interventionPolicy is the severity and audience of a new intervention of
// kind, opened at at: which queue it asks first, and when it also asks the
// human queue if still open. lead_flag is ratified non-escalating, and
// stop_thrash is advisory, so neither carries an escalation time.
func interventionPolicy(kind string, at time.Time) (severity string, aud store.InterventionAudience) {
	severity = store.SeverityActionRequired
	aud = store.InterventionAudience{Tier: store.TierOwnerThenHuman, EscalateAt: ptrTime(at.Add(interventionEscalateAfter))}
	switch kind {
	case store.InterventionStopThrash:
		return store.SeverityWarning, store.InterventionAudience{Tier: store.TierOwnerThenHuman}
	case store.InterventionLeadFlag:
		return severity, store.InterventionAudience{Tier: store.TierOwnerThenHuman}
	case store.InterventionDialogWait, store.InterventionLeadQuestion, store.InterventionAmendment, store.InterventionHandBack,
		store.InterventionReconcilerDegraded:
		return severity, store.InterventionAudience{Tier: store.TierHumanOnly}
	}
	return severity, aud
}

func ptrTime(t time.Time) *time.Time {
	u := t.UTC()
	return &u
}

// phase is the intervention kind a Hub inbox attention subject raises. A
// subject the closed set does not name (a guard refusal, the stop notice, the
// watcher's own leave) raises no intervention.
func interventionOfAttention(event string) (kind string, ok bool) {
	switch {
	case event == attentionWaiting:
		return store.InterventionDialogWait, true
	case event == attentionLeadLeft:
		return store.InterventionLeadDeparted, true
	case event == attentionStopThrash:
		return store.InterventionStopThrash, true
	case event == attentionLeadStalled:
		return store.InterventionLeadStalled, true
	case event == attentionLeadError:
		return store.InterventionLeadTurnError, true
	case event == attentionLeadLimit:
		return store.InterventionLeadTurnLimit, true
	case event == attentionStandsStill:
		return store.InterventionStandstill, true
	case event == attentionQuestion:
		return store.InterventionLeadQuestion, true
	case strings.HasPrefix(event, attentionLeadFlagPfx):
		return store.InterventionLeadFlag, true
	}
	return "", false
}

// InterventionRequest is an intervention to open: the Epic, its kind, the
// occurrence id that is stable within the kind (the source object's own
// identity), and where its evidence is.
type InterventionRequest struct {
	Session     string
	Kind        string
	Occurrence  string
	By          core.Handle
	Incarnation string
	Pane        string
	Hub         string
	Source      *store.InterventionSource
	AmendID     string
	HandBackSeq int
	// HandBackDigest and HandBackRevision are the tuple the named hand-back
	// was published under, carried with it from its ref: the digest of the
	// report and the grant revision it declared. A hand-back whose ref
	// carries no digest is evidence unknown: digest "" and revision 0.
	HandBackDigest   string
	HandBackRevision int
	Subject          string
	Summary          string
	Choices          []string
	At               time.Time
	// ResolvedReason, with ResolvedAt, records the occurrence already
	// resolved when it is first written: an occurrence recovered from an
	// older inbox row whose terminal state the inbox itself proves (a
	// delivered reply answered it, a later hand-back superseded it) is
	// recorded as it ended, never opened as actionable.
	ResolvedReason string
	ResolvedAt     time.Time
	// Answer, on an occurrence that opens still claimed by an operator
	// reply whose delivery is not known, is that reply's operation: it keeps
	// the occurrence, so no second operation sends another answer.
	Answer *store.InterventionAnswer
}

// InterventionID is the stable id of the intervention of kind and occurrence.
func InterventionID(kind, occurrence string) string { return kind + ":" + occurrence }

// rowSource is the source of x, a row of a Hub's inbox: its Hub directory,
// the id of the store whose read produced x (x.StoreID), and its seq. ok is
// false for a row no read of an inbox store stood behind.
func rowSource(x store.HubInboxEntry) (store.InterventionSource, bool) {
	dir := x.HubKey.Dir()
	if dir == "" || x.StoreID == "" || x.Seq == 0 {
		return store.InterventionSource{}, false
	}
	return store.InterventionSource{Hub: dir, StoreID: x.StoreID, Seq: x.Seq}, true
}

// rowInterventionID is the intervention id of kind for the inbox entry src:
// its occurrence is the source itself, keyed, so that two entries (of
// different Hubs, or of two generations of one store) never share an id.
func rowInterventionID(kind string, src store.InterventionSource) string {
	return InterventionID(kind, src.Key())
}

// hubTargets are the Hub directories an Epic's changes go to: every Hub it
// is of now (epicHubDirs: its lifecycle's and its links'), none for an Epic
// of no Hub (its state is its only record). A Hub whose snapshot holds the
// Epic (epicOfHub) is always one of them, so its stream carries the Epic's
// changes too.
func (e Env) hubTargets(session string) ([]string, error) {
	return e.epicHubs(session)
}

// publishEpicState publishes an Epic's pending outbox to its Hubs' journals.
// It is a variable so a test can fail one publish and prove the recovery
// path (TestAPendingChangeIsPublishedAfterAFailedPublish).
var publishEpicState = func(ctx context.Context, s store.Store, id string) (int, error) {
	return s.PublishEpicState(ctx, id)
}

// openIntervention records a new open intervention of an Epic, committing the
// change with the state and publishing it to the Epic's Hub journal. An
// occurrence already recorded (open or resolved) is not opened again: an
// occurrence id is one intervention for good. It returns the intervention's id
// and whether this call opened it.
func (e Env) openIntervention(ctx context.Context, r InterventionRequest) (id string, added bool, err error) {
	return e.openInterventionUnless(ctx, r, nil)
}

// openInterventionUnless is openIntervention, but an open intervention of the
// Epic that standsFor names is the one the request is about: it is returned as
// it stands and nothing is opened. That is how a continuous fault keeps one
// intervention per segment, however many raw reports it makes
// (openFaultIntervention).
func (e Env) openInterventionUnless(ctx context.Context, r InterventionRequest, standsFor func(store.Intervention) bool) (id string, added bool, err error) {
	if r.Session == "" || r.Kind == "" || r.Occurrence == "" {
		return "", false, fmt.Errorf("an intervention needs its Epic, kind, and occurrence")
	}
	id = InterventionID(r.Kind, r.Occurrence)
	at := r.At.UTC()
	if at.IsZero() {
		at = e.Now().UTC()
	}
	targets, err := e.hubTargets(r.Session)
	if err != nil {
		return id, false, err
	}
	severity, aud := interventionPolicy(r.Kind, at)
	var sources []store.InterventionSource
	if r.Source != nil {
		sources = []store.InterventionSource{*r.Source}
	}
	// The endpoints that could be told of the occurrence, read before the
	// commit: a human_only occurrence enters the human queue with its slot
	// chosen in the same commit that opens it.
	eps, err := e.humanEndpoints(targets)
	if err != nil {
		return id, false, err
	}
	// The owner an owner_then_human occurrence is offered to, read before the
	// commit: the claim is pinned to its live owner's seat (and, for a
	// channel seat, the generation of the binding it holds then) in the
	// commit that opens the occurrence.
	var claim *store.InterventionClaim
	var owner claimPin
	if aud.Tier == store.TierOwnerThenHuman {
		dir := r.Hub
		if dir == "" && r.Source != nil {
			dir = r.Source.Hub
		}
		if dir == "" && len(targets) > 0 {
			dir = targets[0]
		}
		if claim, owner, err = e.ownerClaimFor(r.Session, dir, at, aud); err != nil {
			return id, false, err
		}
	}
	st, err := e.Store.CommitEpicState(ctx, r.Session, at, func(st *store.EpicState) error {
		id, added = InterventionID(r.Kind, r.Occurrence), false
		// A source the Epic has recorded on an intervention already — an
		// open one or a resolved one — is of that occurrence and of no other:
		// a report kept again (a replay, or a sweep reading the row again)
		// extends no segment that opened after it, and opens nothing.
		if r.Source != nil {
			for i := range st.Interventions {
				if x := &st.Interventions[i]; x.Kind == r.Kind && x.HasSource(r.Source.Hub, r.Source.StoreID, r.Source.Seq) {
					id = x.ID
					return nil
				}
			}
		}
		if standsFor != nil {
			for i := range st.Interventions {
				x := &st.Interventions[i]
				if x.Status != store.InterventionOpen || !standsFor(*x) {
					continue
				}
				// The occurrence that accepted an earlier report of this
				// segment: this report is of it too, recorded now, so what
				// this report's row later says is bound to it (and to no
				// segment opened after it).
				id = x.ID
				if r.Source != nil && !x.HasSource(r.Source.Hub, r.Source.StoreID, r.Source.Seq) {
					x.Sources = append(x.Sources, *r.Source)
					st.Note(at, targets, store.Change{Kind: store.JournalUpsert, Event: "intervention_reported", Updated: []string{id}})
				}
				return nil
			}
		}
		if existing := st.Intervention(id); existing != nil {
			changed := false
			if existing.Hub == "" && r.Hub != "" {
				existing.Hub = r.Hub
				changed = true
			}
			if r.Source != nil && !existing.HasSource(r.Source.Hub, r.Source.StoreID, r.Source.Seq) {
				existing.Sources = append(existing.Sources, *r.Source)
				changed = true
			}
			if existing.Subject == "" && r.Subject != "" {
				existing.Subject = r.Subject
				changed = true
			}
			if existing.Summary == "" && r.Summary != "" {
				existing.Summary = r.Summary
				changed = true
			}
			if changed && existing.Status == store.InterventionOpen {
				st.Note(at, targets, store.Change{Kind: store.JournalUpsert, Event: "intervention_reported", Updated: []string{id}})
			}
			return nil
		}
		it := store.Intervention{
			ID: id, Kind: r.Kind, Severity: severity, Status: store.InterventionOpen, Audience: aud,
			By: r.By, Incarnation: r.Incarnation, Pane: r.Pane, Hub: r.Hub, Sources: sources, AmendID: r.AmendID, HandBackSeq: r.HandBackSeq,
			Subject: r.Subject, Summary: r.Summary, Choices: slices.Clip(r.Choices), OpenedAt: at,
		}
		// The publication tuple the occurrence is about, recorded once as it
		// opened: for a hand-back, the tuple its ref was published under —
		// the report's digest and the grant revision it declared — carried
		// together so a handoff later names the evidence as it was rather
		// than as the grant head stands then. A ref that carries no digest
		// names evidence unknown (no digest, no revision): the grant head is
		// never taken for the revision a hand-back was verified against.
		it.GrantRevision = st.GrantRevision
		if r.HandBackSeq != 0 {
			it.HandBackDigest, it.GrantRevision = "", 0
			if r.HandBackDigest != "" {
				it.HandBackDigest, it.GrantRevision = r.HandBackDigest, max(r.HandBackRevision, 1)
			}
		}
		if r.ResolvedReason == "" {
			it.Answer = r.Answer
			switch aud.Tier {
			case store.TierOwnerThenHuman:
				// Offered to the occurrence's owner in the commit that opens
				// it, pinned to the owner's seat and binding: the owner need
				// not call `hub claim` to have the one claim; it takes it up,
				// and no other seat can. An occurrence no live owner can be
				// offered to enters the human queue in the same commit: an
				// open occurrence with no offer standing would name no one
				// who may take it up.
				if claim == nil {
					it.Audience.EscalatedToHuman = true
					it.Handoff = factualHandoff(it, reasonNoLiveOwner)
					it.Delivery = slotFor(it, eps, at)
					break
				}
				it.Claim = claim
				if owner.Seat != "" {
					it.Audience.OwnerTarget, it.Audience.OwnerHub = string(owner.Seat), owner.Hub
				}
			case store.TierHumanOnly:
				it.Audience.EscalatedToHuman = true
				it.Handoff = factualHandoff(it, reasonHumanOnly)
				it.Delivery = slotFor(it, eps, at)
			}
		}
		if r.ResolvedReason != "" {
			// An occurrence recorded as it ended: the terminal state is
			// derived before publication, so no consumer ever sees it open.
			resolvedAt := r.ResolvedAt.UTC()
			if resolvedAt.IsZero() {
				resolvedAt = at
			}
			it.Status, it.ResolvedAt, it.ResolvedReason = store.InterventionResolved, &resolvedAt, r.ResolvedReason
			st.Interventions = append(st.Interventions, it)
			st.Note(at, targets, store.Change{Kind: store.JournalUpsert, Event: "intervention_resolved",
				Resolved: []store.Resolution{{ID: id, Reason: r.ResolvedReason}}})
			added = true
			return nil
		}
		st.Interventions = append(st.Interventions, it)
		st.Note(at, targets, store.Change{Kind: store.JournalUpsert, Event: "intervention_opened", Opened: []string{id}})
		added = true
		return nil
	})
	if err != nil {
		return id, false, err
	}
	// A change this Epic has pending goes out too when this call added
	// nothing: a publish that failed after the commit is made good by the
	// next attempt, whatever brought it.
	if err := e.publishPending(ctx, st); err != nil {
		return id, added, err
	}
	return id, added, nil
}

// publishPending publishes what the Epic's state has pending for its Hubs:
// after a commit, the change just made and any earlier one whose publish
// failed. Nothing pending is nothing to do.
func (e Env) publishPending(ctx context.Context, st store.EpicState) error {
	if len(st.PendingOutbox) == 0 {
		return nil
	}
	_, err := publishEpicState(ctx, e.Store, st.SessionID)
	return err
}

// isFaultKind reports whether kind is a continuous fault of the lead's turns:
// one intervention stands for one unrecovered segment of it, not for each raw
// error the segment reports.
func isFaultKind(kind string) bool {
	return kind == store.InterventionLeadTurnError || kind == store.InterventionLeadTurnLimit
}

// openFaultIntervention opens the intervention of a continuous fault segment
// of kind: the first raw report of the segment names its occurrence, and each
// further report of the segment, while the intervention is open, opens nothing.
func (e Env) openFaultIntervention(ctx context.Context, r InterventionRequest) (string, bool, error) {
	return e.openInterventionUnless(ctx, r, func(x store.Intervention) bool {
		return x.Kind == r.Kind && x.By == r.By && x.Incarnation == r.Incarnation
	})
}

// noteInterventionRoute records what became of routing the Hub inbox entry x to
// the owner of its Epic, on the open owner_then_human intervention it is
// about: the one whose source is x (SourceIs), or, for a fault of the lead's
// turns, the open fault segment of the lead x names (the row of another
// report of the same segment is not another intervention). It records the
// owner that heard it and the reason of the route; an intervention no owner
// can be told of (routeProvesNoOwner) escalates to the human queue here. The
// ceiling is not checked here: a doorbell that was delivered is settled, so
// the Hub's sweep checks the stored deadline (escalateDueInterventions). A
// change of the route, and an escalation, each note a change of the Epic, so
// a consumer of the journal sees what `epic state` shows.
func (e Env) noteInterventionRoute(ctx context.Context, x store.HubInboxEntry, o ringOutcome) {
	if x.Kind != store.InboxAttention || x.Epic == "" || o.Route == "" {
		return
	}
	kind, ok := interventionOfAttention(x.Subject)
	if !ok {
		return
	}
	src, ok := rowSource(x)
	if !ok {
		// A row from a read that did not carry its store: nothing can be
		// said of which occurrence it is of.
		return
	}
	at := e.Now().UTC()
	targets, err := e.hubTargets(x.Epic)
	if err != nil {
		fmt.Fprintf(Diagnostics, "the Hubs of %s for the route of inbox entry %d: %v\n", x.Epic, x.Seq, err)
		return
	}
	eps, err := e.humanEndpoints(targets)
	if err != nil {
		fmt.Fprintf(Diagnostics, "the endpoints of %s for the route of inbox entry %d: %v\n", x.Epic, x.Seq, err)
		return
	}
	var updated, escalated []string
	st, err := e.Store.CommitEpicState(ctx, x.Epic, at, func(st *store.EpicState) error {
		updated, escalated = updated[:0], escalated[:0]
		for i := range st.Interventions {
			it := &st.Interventions[i]
			if it.Status != store.InterventionOpen || it.Audience.Tier != store.TierOwnerThenHuman || it.Kind != kind {
				continue
			}
			// The occurrence that accepted this report (Sources records it
			// when the report arrives): a row that is no source of the
			// intervention says nothing of it.
			if !it.HasSource(src.Hub, src.StoreID, src.Seq) {
				continue
			}
			owner, reason := it.Audience.OwnerTarget, it.Audience.RouteReason
			// The owner the route reached: a seat the route named, or the
			// pane seat of the handle it named. A channel seat is pinned to
			// the endpoint of this row's Hub — an endpoint id is of one Hub —
			// at the generation of the binding it holds now; a pane seat to
			// the incarnation of the agent that runs its handle now. The
			// route's owner is recorded with its Hub: the delivery slot ranks
			// an endpoint told what it owns by it, after the claim is cleared.
			ownerPin := claimPin{Seat: core.Seat(owner)}
			if o.ToSeat != "" {
				ownerPin.Seat = o.ToSeat
			} else if o.To != "" {
				ownerPin.Seat = core.PaneSeat(o.To)
			}
			if ownerPin.Seat != "" {
				owner = string(ownerPin.Seat)
				switch ownerPin.Seat.Kind() {
				case "channel":
					ep, ok, err := e.endpointOfHub(x.HubKey, ownerPin.Seat.ChannelID())
					if err != nil {
						return err
					}
					if ok {
						ownerPin.Gen, ownerPin.Hub = ep.Generation, EndpointHubDir(ep)
					} else {
						ownerPin.Seat = ""
					}
				case "pane":
					if a, ok, err := e.agentOf(ownerPin.Seat.PaneHandle()); err != nil {
						return err
					} else if ok && a.lease != nil {
						ownerPin.Inc = incarnationKey(a.lease.Incarnation)
					}
				}
			}
			reason = o.Route
			if reason != it.Audience.RouteReason || owner != it.Audience.OwnerTarget || ownerPin.Hub != it.Audience.OwnerHub {
				it.Audience.OwnerTarget, it.Audience.OwnerHub, it.Audience.RouteReason = owner, ownerPin.Hub, reason
				updated = append(updated, it.ID)
			}
			if it.Claim != nil && it.Claim.State == store.ClaimOffered && ownerPin.Seat != "" {
				// The owner the route reached is who the offer is pinned to,
				// while the offer stands.
				if ownerPin.Seat != core.Seat(it.Claim.Seat) || ownerPin.Gen != it.Claim.Generation || !sameHubDir(ownerPin.Hub, it.Claim.Hub) ||
					ownerPin.Inc != "" && ownerPin.Inc != it.Claim.Incarnation {
					it.Claim.Seat, it.Claim.Generation, it.Claim.Hub, it.Claim.Incarnation = string(ownerPin.Seat), ownerPin.Gen, ownerPin.Hub, ownerPin.Inc
					if !slices.Contains(updated, it.ID) {
						updated = append(updated, it.ID)
					}
				}
			}
			if it.Audience.EscalateAt != nil && !it.Audience.EscalatedToHuman && (routeProvesNoOwner(o.Route) || o.Route == routeRingFailed) {
				reason := reasonNoLiveOwner
				if o.Route == routeRingFailed {
					reason = reasonRingFailed
				}
				h := factualHandoff(*it, reason)
				if escalateLocked(st, it, at, h, func(cur store.Intervention) *store.InterventionDelivery { return slotFor(cur, eps, at) }) {
					escalated = append(escalated, it.ID)
				}
			}
		}
		switch {
		case len(escalated) > 0:
			st.Note(at, targets, store.Change{Kind: store.JournalUpsert, Event: "intervention_escalated", Escalated: escalated, Updated: updated})
		case len(updated) > 0:
			st.Note(at, targets, store.Change{Kind: store.JournalUpsert, Event: "intervention_routed", Updated: updated})
		}
		return nil
	})
	if err != nil {
		fmt.Fprintf(Diagnostics, "note the route of inbox entry %d for %s: %v\n", x.Seq, x.Epic, err)
		return
	}
	if err := e.publishPending(ctx, st); err != nil {
		fmt.Fprintf(Diagnostics, "publish the route of inbox entry %d for %s: %v\n", x.Seq, x.Epic, err)
	}
}

// escalateDueInterventions carries on what a Hub's sweep owes the Epic
// states, in two steps that do not depend on each other:
//
//  1. Publish what an Epic's outbox still owes this Hub's journal (or owes no
//     one: an entry of no target, an Epic of no Hub, which any sweep drops).
//     What to publish is read from the outbox entries' own Targets, never
//     from the Epic's links now: a change committed for this Hub stays to be
//     published after the Epic is unlinked from it, and a membership read
//     that fails holds none of it back.
//  2. Escalate and reconcile — in one commit and one published change per
//     Epic — each open owner_then_human intervention of the Epics this Hub
//     holds now whose ceiling (EscalateAt) has passed without an escalation,
//     whose owner's turn that took it up has ended (as the turn ledger of its
//     handle stands now: the end a turn's own callback could not commit is
//     made good here), or whose pinned owner's seat has departed, and each open intervention
//     already in the human queue whose delivery slot is missing or whose
//     chosen endpoint can no longer be told (closed, another generation,
//     unreachable, held) or whose slot lease ran out: the slot is chosen
//     again (or dropped when no endpoint can be told). A begun, accepted, or
//     uncertain attempt is pinned. The deadline is the Epic's; which Hub
//     escalates it is the one that holds the Epic now, so a membership read
//     that fails is reported and escalates nothing.
//
// A doorbell that was delivered is settled and no longer swept, so the Hub's
// periodic sweep is what keeps a ceiling that no re-ring moves; an
// intervention with no ceiling (lead_flag, stop_thrash) has none to pass.
func (e Env) escalateDueInterventions(ctx context.Context, hub core.HubKey, at time.Time) error {
	if hub == "" {
		return nil
	}
	states, err := e.Store.EpicStates()
	if err != nil {
		return err
	}
	var errs []error
	for i := range states {
		st := states[i]
		if slices.ContainsFunc(st.PendingOutbox, func(x store.OutboxEntry) bool {
			return len(x.Targets) == 0 || slices.Contains(x.Targets, hub.Dir())
		}) {
			if err := e.publishPending(ctx, st); err != nil {
				errs = append(errs, fmt.Errorf("publish the pending changes of %s: %w", st.SessionID, err))
			}
		}
		work := false
		for _, x := range st.Interventions {
			if x.Status != store.InterventionOpen {
				continue
			}
			if x.Audience.EscalatedToHuman {
				if x.Delivery == nil || x.Delivery.State == store.SlotChosen {
					work = true
				}
				continue
			}
			if x.Audience.Tier != store.TierOwnerThenHuman {
				continue
			}
			if x.Audience.EscalateAt != nil && !at.Before(*x.Audience.EscalateAt) || ownerSeatOf(x) != "" || x.OwnerTurn != nil {
				work = true
			}
		}
		if deliveryNeedsReconcile(st.Delivery) {
			work = true
		}
		if !work {
			continue
		}
		dirs, err := e.hubTargets(st.SessionID)
		if err != nil {
			errs = append(errs, fmt.Errorf("the Hubs of %s: %w", st.SessionID, err))
			continue
		}
		if !slices.Contains(dirs, hub.Dir()) {
			continue
		}
		eps, err := e.humanEndpoints(dirs)
		if err != nil {
			errs = append(errs, fmt.Errorf("the endpoints of %s: %w", st.SessionID, err))
			continue
		}
		var escalated, moved []string
		after, err := e.Store.CommitEpicState(ctx, st.SessionID, at, func(st *store.EpicState) error {
			escalated, moved = escalated[:0], moved[:0]
			for i := range st.Interventions {
				it := &st.Interventions[i]
				if it.Status != store.InterventionOpen {
					continue
				}
				if !it.Audience.EscalatedToHuman {
					if it.Audience.Tier != store.TierOwnerThenHuman {
						continue
					}
					reason := ""
					if it.Audience.EscalateAt != nil && !at.Before(*it.Audience.EscalateAt) {
						reason = reasonCeiling
					} else if ended, err := e.ownerTurnEnded(*it); err != nil {
						return err
					} else if ended {
						reason = reasonTurnEnded
					} else if pin, ok := ownerPinOf(*it); ok {
						// The owner's departure is its binding's: the Hub and
						// generation of a channel seat's claim, the
						// incarnation of a pane seat's, never a bare seat id
						// looked up in whichever Hub is being swept.
						live, err := e.bindingStands(pin)
						if err != nil {
							return err
						}
						if !live {
							reason = reasonOwnerGone
						}
					}
					if reason == "" {
						continue
					}
					h := factualHandoff(*it, reason)
					if escalateLocked(st, it, at, h, func(cur store.Intervention) *store.InterventionDelivery { return slotFor(cur, eps, at) }) {
						escalated = append(escalated, it.ID)
					}
					continue
				}
				if reconcileDelivery(it, at, eps) {
					moved = append(moved, it.ID)
				}
			}
			reconcilePublication(st)
			switch {
			case len(escalated) > 0:
				st.Note(at, dirs, store.Change{Kind: store.JournalUpsert, Event: "intervention_escalated", Escalated: escalated, Updated: moved})
			case len(moved) > 0:
				st.Note(at, dirs, store.Change{Kind: store.JournalUpsert, Event: "intervention_delivery", Updated: moved})
			}
			return nil
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("the ceiling of %s: %w", st.SessionID, err))
			continue
		}
		if err := e.publishPending(ctx, after); err != nil {
			errs = append(errs, fmt.Errorf("publish the ceiling of %s: %w", st.SessionID, err))
		}
	}
	return errors.Join(errs...)
}

// resolveFaultInterventions resolves the Epic's open continuous-fault
// interventions for the lead that recovered (handle and its incarnation):
// the segment ends when its lead takes a new effective turn or another lead
// takes over. A handle of "" is every lead of the Epic: a takeover ends what
// the lead before it left open.
func (e Env) resolveFaultInterventions(ctx context.Context, session string, handle core.Handle, incarnation string, at time.Time) error {
	_, err := e.resolveInterventions(ctx, session, at, func(x store.Intervention) string {
		if !isFaultKind(x.Kind) {
			return ""
		}
		if handle != "" && (x.By != handle || incarnation != "" && x.Incarnation != incarnation) {
			return ""
		}
		return resolveRecovered
	})
	return err
}

// faultLead is a live lead of an Epic, as the fault segments of its process
// are told apart.
type faultLead struct {
	By          core.Handle
	Incarnation string
}

// resolveTakenOverFaults resolves the Epic's open continuous-fault and
// lead_stalled interventions that are not a live lead's own (by handle and
// incarnation): a lead that took over ends what the lead before it left open,
// while a live lead's own segment (an Epic revived while its lead still runs)
// stands.
func (e Env) resolveTakenOverFaults(ctx context.Context, session string, live []faultLead, at time.Time) {
	_, err := e.resolveInterventions(ctx, session, at, func(x store.Intervention) string {
		if !isFaultKind(x.Kind) && x.Kind != store.InterventionLeadStalled {
			return ""
		}
		for _, l := range live {
			if x.By == l.By && (l.Incarnation == "" || x.Incarnation == l.Incarnation) {
				return ""
			}
		}
		return resolveTakenOver
	})
	if err != nil {
		fmt.Fprintf(Diagnostics, "resolve the taken-over faults of %s: %v\n", session, err)
	}
}

// resolveLeadStalled resolves open lead_stalled interventions for handle (and
// incarnation when recorded) once the lead recovers.
func (e Env) resolveLeadStalled(ctx context.Context, session string, handle core.Handle, incarnation string, at time.Time) error {
	_, err := e.resolveInterventions(ctx, session, at, func(x store.Intervention) string {
		if x.Kind != store.InterventionLeadStalled {
			return ""
		}
		if handle != "" && (x.By != handle || (incarnation != "" && x.Incarnation != "" && x.Incarnation != incarnation)) {
			return ""
		}
		return resolveRecovered
	})
	return err
}

// resolveStandstill resolves open standstill interventions of session once
// debts clear or real activity resumes.
func (e Env) resolveStandstill(ctx context.Context, session string, at time.Time) error {
	_, err := e.resolveInterventions(ctx, session, at, func(x store.Intervention) string {
		if x.Kind == store.InterventionStandstill {
			return resolveRecovered
		}
		return ""
	})
	return err
}

// resolveDepartedOnRevive resolves the open lead_departed intervention of an
// Epic whose lead is back: a revive brought a live lead of it back.
func (e Env) resolveDepartedOnRevive(ctx context.Context, session string, at time.Time) {
	if _, err := e.resolveInterventions(ctx, session, at, func(x store.Intervention) string {
		if x.Kind == store.InterventionLeadDeparted {
			return resolveTakenOver
		}
		return ""
	}); err != nil {
		fmt.Fprintf(Diagnostics, "resolve the departed intervention of %s: %v\n", session, err)
	}
}

// resolveInterventions resolves every open intervention of the Epic that
// reasonFor gives a reason for, in one commit and one published change. It
// returns the ids it resolved.
func (e Env) resolveInterventions(ctx context.Context, session string, at time.Time, reasonFor func(store.Intervention) string) ([]string, error) {
	at = at.UTC()
	if at.IsZero() {
		at = e.Now().UTC()
	}
	targets, err := e.hubTargets(session)
	if err != nil {
		return nil, err
	}
	var ids []string
	st, err := e.Store.CommitEpicState(ctx, session, at, func(st *store.EpicState) error {
		ids = ids[:0]
		var res []store.Resolution
		for i := range st.Interventions {
			x := &st.Interventions[i]
			if x.Status != store.InterventionOpen {
				continue
			}
			reason := reasonFor(*x)
			if reason == "" {
				continue
			}
			t := at
			x.Status, x.ResolvedAt, x.ResolvedReason = store.InterventionResolved, &t, reason
			ids = append(ids, x.ID)
			res = append(res, store.Resolution{ID: x.ID, Reason: reason})
		}
		if len(res) == 0 {
			return nil
		}
		st.Note(at, targets, store.Change{Kind: store.JournalUpsert, Event: "intervention_resolved", Resolved: res})
		return nil
	})
	if err != nil {
		return nil, err
	}
	if err := e.publishPending(ctx, st); err != nil {
		return ids, err
	}
	return ids, nil
}

// resolveInterventionByID resolves the one intervention of id, when it is open.
func (e Env) resolveInterventionByID(ctx context.Context, session, id, reason string, at time.Time) error {
	_, err := e.resolveInterventions(ctx, session, at, func(x store.Intervention) string {
		if x.ID == id {
			return reason
		}
		return ""
	})
	return err
}

// noteInterventionOfAttention opens the intervention of an attention row that
// was kept for an Epic, when its subject names one. The occurrence is the
// row's committed source (its Hub, the store that numbered it, its seq):
// noting the same row again opens nothing new and publishes what an earlier
// attempt left pending. A caller whose command is the only producer of the
// row — the lead's question or flag — returns its error, so the occurrence is
// durable before the command reports success; a hook that reports the row
// again logs it, and the Hub's sweep recovers a row whose occurrence never
// committed (recoverInterventions).
func (e Env) noteInterventionOfAttention(ctx context.Context, session string, x store.HubInboxEntry) error {
	req, names, err := e.attentionIntervention(session, x)
	if err != nil || !names {
		return err
	}
	e.settleAttentionRow(ctx, &req, x, nil)
	return e.openAttentionIntervention(ctx, req)
}

// settleAttentionRow decides the state the occurrence of an inbox row opens
// in, before anything is published or claimed, from authoritative current
// state: for dialog_wait, whether that exact dialog is still active on its
// live member; for questions and flags, whether a delivered operator reply
// already answered it, a later hand-back superseded it, or a reply whose
// delivery is not known still holds it (recoveredResolution).
// Every path that first materializes an existing row asks this — the lead's
// command and its retry, a hub reply, the Hub's sweep — so none of them can
// reopen what already ended, or answer past a reply that may have landed.
// entries, when given, are the Epic's rows of x's Hub.
func (e Env) settleAttentionRow(ctx context.Context, req *InterventionRequest, x store.HubInboxEntry, entries []store.HubInboxEntry) {
	if isFaultKind(req.Kind) {
		// A continuous fault is settled by its lead's recovery, not by the
		// inbox rows around it.
		return
	}
	if st, found, err := e.Store.EpicStateOf(req.Session); err == nil && found && st.Intervention(InterventionID(req.Kind, req.Occurrence)) != nil {
		return
	}
	if req.Kind == store.InterventionDialogWait {
		if reason, at := e.dialogSettled(req.Session, x); reason != "" {
			req.ResolvedReason, req.ResolvedAt = reason, at
		}
		return
	}
	dir := x.HubKey.Dir()
	if dir == "" {
		return
	}
	if entries == nil {
		got, _, _, err := e.Store.HubInboxIn(ctx, dir, store.HubInboxQuery{Epic: req.Session})
		if err != nil {
			fmt.Fprintf(Diagnostics, "settle the %s intervention of %s: %v\n", req.Kind, req.Session, err)
			return
		}
		entries = got
	}
	reason, at, claim := e.recoveredResolution(ctx, dir, x, entries)
	if reason != "" {
		req.ResolvedReason, req.ResolvedAt = reason, at
		return
	}
	req.Answer = claim
}

// dialogOccurrenceKey uniquely names an agent's waiting dialog episode from
// its exact HealthMark timestamp, dialog key, pane block, and process
// incarnation so distinct dialogs within the same second never collide.
func (e Env) dialogOccurrenceKey(r agent, mark store.HealthMark) string {
	parts := []string{mark.BlockedSince.UTC().Format(time.RFC3339Nano)}
	if mark.BlockedOn != "" {
		parts = append(parts, mark.BlockedOn)
	}
	if r.BlockID != "" {
		parts = append(parts, r.BlockID)
	}
	if inc := e.incarnationOf(r.Handle); inc != "" {
		parts = append(parts, inc)
	}
	return strings.Join(parts, "|")
}

// activeDialogOf reports whether live member r currently has an active
// waiting-on-human dialog in its HealthMark, returning the mark and exact
// occurrence key. A read error returns err so callers preserve open records.
func (e Env) activeDialogOf(r agent) (mark store.HealthMark, occKey string, active bool, err error) {
	mark, err = e.Store.HealthMark(r.BlockID)
	if err != nil {
		return mark, "", false, err
	}
	if mark.BlockedSince.IsZero() || mark.BlockedBy != turnKey(r) || e.Now().Sub(mark.BlockedSince) < core.StuckFor {
		return mark, "", false, nil
	}
	return mark, e.dialogOccurrenceKey(r, mark), true, nil
}

// dialogSettled reports whether the waiting_on_the_human row x of session is
// already over according to current member and HealthMark evidence. Returns
// "" when the dialog is still active or evidence could not be read.
func (e Env) dialogSettled(session string, x store.HubInboxEntry) (string, time.Time) {
	now := e.Now().UTC()
	r, ok, err := e.agentOf(x.By)
	if err != nil {
		return "", time.Time{}
	}
	if !ok || !r.Live() || r.SessionID != session {
		return resolveDeparted, now
	}
	mark, occKey, active, err := e.activeDialogOf(r)
	if err != nil {
		return "", time.Time{}
	}
	if !active {
		return resolveCleared, now
	}
	wantKey := attentionDedupeKey(session, r.Handle, attentionWaiting, occKey)
	legacyKey := attentionDedupeKey(session, r.Handle, attentionWaiting, mark.BlockedSince.UTC().Format(time.RFC3339))
	if x.DedupeKey != wantKey && x.DedupeKey != legacyKey {
		return resolveCleared, now
	}
	return "", time.Time{}
}

// attentionIntervention is the request that records the intervention of the
// attention row x of session, and whether x names one at all.
func (e Env) attentionIntervention(session string, x store.HubInboxEntry) (InterventionRequest, bool, error) {
	kind, ok := interventionOfAttention(x.Subject)
	if !ok {
		return InterventionRequest{}, false, nil
	}
	src, ok := rowSource(x)
	if !ok {
		return InterventionRequest{}, true, fmt.Errorf("the %s intervention of %s: inbox entry %d was read without the store that numbers it", kind, session, x.Seq)
	}
	req := InterventionRequest{Session: session, Kind: kind, Occurrence: src.Key(), By: x.By,
		Source: &src, At: x.At, Subject: x.Subject, Summary: oneLine(x.Body, 300)}
	switch kind {
	case store.InterventionLeadQuestion:
		req.Summary, req.Choices = x.Body, x.Choices
	case store.InterventionDialogWait:
		req.Incarnation, req.Pane = e.incarnationOf(x.By), e.paneOf(x.By)
	case store.InterventionLeadTurnError, store.InterventionLeadTurnLimit, store.InterventionLeadStalled:
		// Bound to the lead's process incarnation so recovery or takeover
		// resolves the exact lead's stall/fault segment.
		req.Incarnation = e.incarnationOf(x.By)
	}
	return req, true, nil
}

// openAttentionIntervention records the intervention req names: a continuous
// fault through its segment's one occurrence, any other as the occurrence
// itself.
func (e Env) openAttentionIntervention(ctx context.Context, req InterventionRequest) error {
	var err error
	if isFaultKind(req.Kind) {
		_, _, err = e.openFaultIntervention(ctx, req)
	} else {
		_, _, err = e.openIntervention(ctx, req)
	}
	if err != nil {
		return fmt.Errorf("keep the %s intervention of %s in its state: %w", req.Kind, req.Session, err)
	}
	return nil
}

// recoverInterventions opens the intervention of each row of hub's inbox that
// names one and has none in its Epic's state: the command that kept the row
// (the lead's question or flag) failed between the inbox and the state, and
// the row is all that is left. Each row comes with the id of the store that
// numbers it (HubInboxIn), so the occurrence it opens is the one the command
// would have: a row already recorded, open or resolved, opens nothing, and a
// pass over recorded rows changes nothing. A fault row is left to its hook,
// which reports the segment again, and a closed or closing Epic's rows wait
// on nothing. The Epic's state is only read here; opening is the idempotent
// commit (openIntervention).
func (e Env) recoverInterventions(ctx context.Context, hub core.HubKey) {
	if hub == "" {
		return
	}
	entries, _, _, err := e.Store.HubInboxIn(ctx, hub.Dir(), store.HubInboxQuery{})
	if err != nil {
		fmt.Fprintf(Diagnostics, "recover the interventions of %s: %v\n", hub, err)
		return
	}
	// One read of the state and of the lifecycle per Epic, not per row.
	states := map[string]*store.EpicState{}
	open := map[string]bool{}
	for _, x := range entries {
		if x.Kind != store.InboxAttention || x.Epic == "" {
			continue
		}
		kind, ok := interventionOfAttention(x.Subject)
		if !ok || isFaultKind(kind) {
			continue
		}
		src, ok := rowSource(x)
		if !ok {
			continue
		}
		st, seen := states[x.Epic]
		if !seen {
			got, found, err := e.Store.EpicStateOf(x.Epic)
			if err != nil {
				fmt.Fprintf(Diagnostics, "recover the %s intervention of %s: %v\n", kind, x.Epic, err)
				continue
			}
			if found {
				st = &got
			}
			states[x.Epic] = st
		}
		if st != nil && st.Intervention(InterventionID(kind, src.Key())) != nil {
			continue
		}
		isOpen, seen := open[x.Epic]
		if !seen {
			if h, err := e.epicHub(x.Epic); err == nil && h.Dir() == hub.Dir() {
				if state, err := e.epicStateOf(x.Epic); err == nil && state == epicOpen {
					isOpen = true
				}
			}
			open[x.Epic] = isOpen
		}
		if !isOpen {
			continue
		}
		// The terminal state the inbox itself proves is derived before the
		// occurrence is published: an older row a delivered reply already
		// answered, or one a later hand-back superseded, is recorded as it
		// ended and never opened as actionable.
		req, names, err := e.attentionIntervention(x.Epic, x)
		if err != nil {
			fmt.Fprintf(Diagnostics, "%v\n", err)
			continue
		}
		if !names {
			continue
		}
		e.settleAttentionRow(ctx, &req, x, entries)
		if err := e.openAttentionIntervention(ctx, req); err != nil {
			fmt.Fprintf(Diagnostics, "%v\n", err)
			continue
		}
		if got, found, err := e.Store.EpicStateOf(x.Epic); err == nil && found {
			states[x.Epic] = &got
		}
	}
}

// recoveredResolution is the state the inbox itself proves for the attention
// row x whose occurrence was never recorded: the reason it resolved with and
// when ("" when nothing settles it), or the claim an operator reply whose
// delivery is not known still holds on it. A delivered operator reply
// answering x settles it — answered, or disposed of for a flag, as
// resolveInterventionOfReply settles a recorded one; a reply whose attempt may
// have landed but whose outcome is not known is reconciled against the lead's
// mailbox first (reconcileReply), and settles it when the relay is found; when
// it stays unknown, its operation keeps the occurrence, so no second operation
// sends another answer. A hand-back row numbered after x by the same inbox
// store supersedes it, as handBackSupersedes does for a recorded question or
// flag. Without this, a recovered row would reopen a question a reply already
// answered, undo the hand-back that superseded it, or take a second answer to
// a question the first answer may have delivered.
func (e Env) recoveredResolution(ctx context.Context, dir string, x store.HubInboxEntry, entries []store.HubInboxEntry) (string, time.Time, *store.InterventionAnswer) {
	kind, _ := interventionOfAttention(x.Subject)
	settles := ""
	switch kind {
	case store.InterventionLeadQuestion:
		settles = resolveAnswered
	case store.InterventionLeadFlag:
		settles = resolveDisposed
	default:
		return "", time.Time{}, nil
	}
	// A reply that reached its lead answers the row, whatever came after: it
	// is definitive. One whose outcome is not known only holds the occurrence
	// while nothing since settles it — a hand-back numbered after the row is
	// the later word, and supersedes the question it was asked about.
	var claim *store.InterventionAnswer
	for _, r := range entries {
		if r.Kind != store.InboxOperator || r.Epic != x.Epic || r.InReplyTo != x.Seq {
			continue
		}
		delivered, held := e.replySettled(ctx, dir, x, r)
		if delivered {
			return settles, r.At, nil
		}
		if held != nil && claim == nil {
			claim = held
		}
	}
	for _, r := range entries {
		if r.Kind == store.InboxHandBack && r.Epic == x.Epic && r.StoreID == x.StoreID && r.Seq > x.Seq {
			return resolveSuperseded, r.At, nil
		}
	}
	if claim != nil {
		return "", time.Time{}, claim
	}
	return "", time.Time{}, nil
}

// replySettled reports whether the operator reply r to an attention row x of
// the Epic reached its lead: its delivery record or its message id says so,
// or an attempt whose sidecar says it may have been mailed is found in a
// lead's mailbox — the Epic's live lead, the lead that asked, or the handles
// the delivery record names — by its delivery token (reconcileReply records
// the proof). A legacy reply (no token, no receipt) is matched on the Hub,
// seq and inbox generation of the relay the lead made. When the outcome stays
// unknown, or no mailbox could be asked, claim is the reply's operation,
// holding the occurrence against another operation's answer.
func (e Env) replySettled(ctx context.Context, dir string, x store.HubInboxEntry, r store.HubInboxEntry) (bool, *store.InterventionAnswer) {
	if r.DeliveryState == store.DeliveryDelivered || r.MsgID != "" {
		return true, nil
	}
	if r.Delivery != "" && r.DeliveryState != store.DeliveryAttempted && r.DeliveryState != store.DeliveryUncertain {
		// Kept before delivery and never attempted: nothing was mailed.
		return false, nil
	}
	// The reply may have reached the lead of the moment: a lead can have been
	// taken over since the row was kept, so the Epic's live lead now is a
	// candidate beside the one that asked and the ones the delivery names.
	var leads []core.Handle
	if live, err := e.liveLead(core.SessionKey{Server: x.HubKey.Server(), SessionID: x.Epic}); err == nil {
		leads = append(leads, live.Handle)
	}
	leads = append(leads, x.By)
	if d, has, err := e.Store.HubInboxDelivery(dir, r.Delivery); err == nil && has {
		leads = append(leads, d.AttemptedTo...)
		if d.RoutedTo != "" {
			leads = append(leads, d.RoutedTo)
		}
	}
	live := uniqueHandles(leads)
	unresolved := len(live) == 0
	if !unresolved {
		var recovered bool
		_, _, _, recovered, _, unresolved = e.reconcileReply(ctx, dir, r, live)
		if recovered {
			return true, nil
		}
	}
	if !unresolved {
		return false, nil
	}
	op := strings.TrimPrefix(r.DedupeKey, "operator:")
	if op == r.DedupeKey || op == "" {
		return false, nil
	}
	return false, &store.InterventionAnswer{Op: op, Hub: dir, At: r.At}
}

// incarnationOf is the process the live agent h runs as, as its lease names
// it (pid:start), "" when h does not run.
func (e Env) incarnationOf(h core.Handle) string {
	a, ok, err := e.agentOf(h)
	if err != nil || !ok || a.lease == nil {
		return ""
	}
	return fmt.Sprintf("%d:%d", a.lease.Incarnation.PID, a.lease.Incarnation.StartTime)
}

// paneOf is the Rex block of the live agent h, "" when h does not run.
func (e Env) paneOf(h core.Handle) string {
	a, ok, err := e.agentOf(h)
	if err != nil || !ok || !a.Live() {
		return ""
	}
	return a.BlockID
}

// resolveInterventionOfReply resolves the intervention a confirmed reply to
// the Hub inbox entry parent answers, when that entry raised one: a
// lead_question is answered, a lead_flag is disposed of in place. The object
// is the entry itself — its Hub, the store that numbered it (as the read that
// produced parent saw it), and its seq: a reply to another Hub's entry, or to
// a seq of another store, is another object and resolves nothing. An
// untargeted message has no parent and resolves nothing.
func (e Env) resolveInterventionOfReply(ctx context.Context, session string, parent store.HubInboxEntry, at time.Time) {
	src, ok := rowSource(parent)
	if !ok {
		return
	}
	_, err := e.resolveInterventions(ctx, session, at, func(x store.Intervention) string {
		if !x.HasSource(src.Hub, src.StoreID, src.Seq) {
			return ""
		}
		switch x.Kind {
		case store.InterventionLeadQuestion:
			return resolveAnswered
		case store.InterventionLeadFlag:
			return resolveDisposed
		}
		return ""
	})
	if err != nil {
		fmt.Fprintf(Diagnostics, "resolve the intervention of hub:%d of %s: %v\n", parent.Seq, session, err)
	}
}

// amendmentResolution is the reason an amendment outcome resolves its
// intervention with, "" for a state that does not resolve one.
func amendmentResolution(state string) string {
	switch state {
	case store.AmendApproved:
		return resolveApproved
	case store.AmendDropped:
		return resolveDropped
	case store.AmendVoid:
		return resolveVoid
	}
	return ""
}

// amendmentOccurrence scopes an amendment's occurrence id to its Hub because
// amendment numbers (am-1, am-2, ...) are Hub-local.
func amendmentOccurrence(hubDir, amID string) string {
	if hubDir == "" {
		return amID
	}
	return store.HubDirHash(hubDir) + ":" + amID
}

// amendmentInterventionID is the stable intervention id for amendment amID in
// the Hub directory hubDir.
func amendmentInterventionID(hubDir, amID string) string {
	return InterventionID(store.InterventionAmendment, amendmentOccurrence(hubDir, amID))
}

// reconcileAmendments acquires LockEpicLifecycle and projects every sealed
// amendment proposal, its outcome, invalidated stale_base siblings, and the
// notarized grant chain of session onto EpicState in one atomic commit,
// persisting any missing approval/stale_base outcomes left by a crash after
// PutRevision.
func (e Env) reconcileAmendments(ctx context.Context, session string, at time.Time) error {
	unlock, err := e.Store.LockEpicLifecycle(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	return e.reconcileAmendmentsLocked(ctx, session, at, true)
}

// reconcileAmendmentsLocked is reconcileAmendments when the caller already
// holds LockEpicLifecycle. When persistOutcomes is true (recovery/sweep), any
// proposal proven approved or stale_base by the notarized grant chain also has
// its durable AmendOutcome persisted so ListAmendments, DropAmendment, and
// EpicState agree; normal command writes pass false so finishDirect's
// resolveRequests still reports the requests it decided in AmendResult.Voided.
func (e Env) reconcileAmendmentsLocked(ctx context.Context, session string, at time.Time, persistOutcomes bool) error {
	all, err := e.Store.Amendments(session)
	if err != nil {
		return err
	}
	chain, hasChain, err := e.Store.GrantChain(session)
	if err != nil {
		return err
	}
	originGrant, hasOrigin, err := e.Store.Grant(session)
	if err != nil {
		return err
	}
	headRev := 0
	var headAt time.Time
	if hasChain && len(chain.Links) > 0 {
		headRev = chain.Head().Revision
		if rec := chain.RevisionOf(headRev); rec != nil {
			headAt = rec.At()
		}
	}
	type item struct {
		a          store.Amendment
		state      string
		resolvedAt time.Time
		source     *store.InterventionSource
	}
	items := make([]item, 0, len(all))
	for _, a := range all {
		it := item{a: a, state: store.AmendProposed}
		if hasChain {
			// What became of a request is derived from the revision after the
			// base it was pinned on (store.GrantChain.RequestDecision): that
			// revision approves the request it answers, whether by its am id
			// or, for a direct revision, by the same delta; the rest of that
			// base are void.
			state, k, resolvedAt, decided := chain.RequestDecision(a)
			if !decided {
				if k := chain.Approved(a.HubDir, a.AmID); k > 0 {
					state, decided = store.AmendApproved, true
					if rec := chain.RevisionOf(k); rec != nil {
						resolvedAt = rec.At()
					}
				}
			}
			if decided {
				it.state, it.resolvedAt = state, resolvedAt
				if persistOutcomes {
					want := store.AmendOutcome{State: state, At: cmp.Or(resolvedAt, at)}
					if state == store.AmendApproved {
						want.Revision = k
					} else {
						want.Reason = "stale_base"
					}
					if _, ok, err := e.Store.AmendOutcome(a.SessionID, a.HubDir, a.AmID); err != nil {
						return err
					} else if !ok {
						if _, err := e.Store.PutAmendOutcome(a.SessionID, a.HubDir, a.AmID, want); err != nil {
							return err
						}
					}
				}
			}
		}
		if it.state == store.AmendProposed {
			o, ok, err := e.Store.AmendOutcome(a.SessionID, a.HubDir, a.AmID)
			if err != nil {
				return err
			}
			if ok {
				it.state, it.resolvedAt = o.State, o.At
			} else if headRev > 0 && a.BaseRevision < headRev {
				// The notarized head already moved past this proposal's base
				// (for example after a crash between PutRevision and resolveRequests):
				// resolve as void (stale_base) and persist the durable outcome
				// during recovery so ListAmendments, DropAmendment, and
				// EpicState agree.
				it.state, it.resolvedAt = store.AmendVoid, headAt
				if persistOutcomes {
					if _, err := e.Store.PutAmendOutcome(a.SessionID, a.HubDir, a.AmID, store.AmendOutcome{
						State: store.AmendVoid, At: cmp.Or(headAt, at), Reason: "stale_base",
					}); err != nil {
						return err
					}
				}
			}
		}
		if a.HubDir != "" {
			key := "amendment:" + a.SessionID + ":" + a.AmID + ":" + store.AmendProposed
			if row, ok, err := e.Store.HubInboxByKey(a.HubDir, key); err == nil && ok && row.Seq > 0 {
				if sid, serr := e.Store.HubInboxStoreIDRead(a.HubDir); serr == nil && sid != "" {
					src := store.InterventionSource{Hub: a.HubDir, StoreID: sid, Seq: row.Seq}
					it.source = &src
				}
			}
		}
		items = append(items, it)
	}
	at = at.UTC()
	if at.IsZero() {
		at = e.Now().UTC()
	}
	return e.commitProjection(ctx, session, at, func(st *store.EpicState, targets []string) error {
		if st.Lifecycle != nil && st.Lifecycle.State == store.EpicClosed {
			return nil
		}
		if lc, ok, err := e.Store.EpicLifecycle(session); err != nil {
			return err
		} else if ok && lc.State == store.EpicClosed {
			return nil
		}
		metaChanged := false
		if st.OriginContract == "" && hasOrigin && (originGrant.Contract != "" || originGrant.ContractSHA256 != "") {
			st.OriginContract, st.OriginContractSHA256 = originGrant.Contract, originGrant.ContractSHA256
			metaChanged = true
		}
		if headRev > st.GrantRevision {
			st.GrantRevision = headRev
			metaChanged = true
		}
		// An amendment voids the delivery claim it left behind: a held claim
		// names the grant head it was taken at, and the head moved.
		if headRev > 0 && st.Delivery != nil && st.Delivery.Held() && st.Delivery.Claim.Revision != headRev {
			voidDeliveryClaim(st)
		}
		var opened, updated []string
		var resolved []store.Resolution
		for _, it := range items {
			a := it.a
			if a.HubDir != "" {
				// Migrate any legacy Phase A unscoped amendment:<amID> occurrence.
				if legacy := st.Intervention(InterventionID(store.InterventionAmendment, a.AmID)); legacy != nil && legacy.Status == store.InterventionOpen {
					t := at
					legacy.Status, legacy.ResolvedAt, legacy.ResolvedReason = store.InterventionResolved, &t, resolveSuperseded
					resolved = append(resolved, store.Resolution{ID: legacy.ID, Reason: resolveSuperseded})
				}
			}
			id := amendmentInterventionID(a.HubDir, a.AmID)
			openedAt := a.ProposedAt.UTC()
			if openedAt.IsZero() {
				openedAt = at
			}
			if it.state == store.AmendProposed {
				if existing := st.Intervention(id); existing != nil {
					changed := false
					if existing.Hub == "" && a.HubDir != "" {
						existing.Hub = a.HubDir
						changed = true
					}
					if it.source != nil && !existing.HasSource(it.source.Hub, it.source.StoreID, it.source.Seq) {
						existing.Sources = append(existing.Sources, *it.source)
						changed = true
					}
					if changed && existing.Status == store.InterventionOpen {
						updated = append(updated, id)
					}
					continue
				}
				sev, aud := interventionPolicy(store.InterventionAmendment, openedAt)
				var sources []store.InterventionSource
				if it.source != nil {
					sources = []store.InterventionSource{*it.source}
				}
				st.Interventions = append(st.Interventions, store.Intervention{
					ID: id, Kind: store.InterventionAmendment, Severity: sev, Status: store.InterventionOpen, Audience: aud,
					By: a.ProposedBy, Hub: a.HubDir, Sources: sources, AmendID: a.AmID,
					Subject: a.AmID + " " + store.AmendProposed, Summary: amendSummary(a), OpenedAt: openedAt,
				})
				opened = append(opened, id)
				continue
			}
			reason := amendmentResolution(it.state)
			if reason == "" {
				continue
			}
			resAt := it.resolvedAt.UTC()
			if resAt.IsZero() {
				resAt = at
			}
			if existing := st.Intervention(id); existing != nil {
				if existing.Status == store.InterventionOpen {
					t := resAt
					existing.Status, existing.ResolvedAt, existing.ResolvedReason = store.InterventionResolved, &t, reason
					resolved = append(resolved, store.Resolution{ID: id, Reason: reason})
				}
				continue
			}
			sev, aud := interventionPolicy(store.InterventionAmendment, openedAt)
			var sources []store.InterventionSource
			if it.source != nil {
				sources = []store.InterventionSource{*it.source}
			}
			t := resAt
			st.Interventions = append(st.Interventions, store.Intervention{
				ID: id, Kind: store.InterventionAmendment, Severity: sev, Status: store.InterventionResolved, Audience: aud,
				By: a.ProposedBy, Hub: a.HubDir, Sources: sources, AmendID: a.AmID,
				Subject: a.AmID + " " + store.AmendProposed, Summary: amendSummary(a),
				OpenedAt: openedAt, ResolvedAt: &t, ResolvedReason: reason,
			})
			resolved = append(resolved, store.Resolution{ID: id, Reason: reason})
		}
		if len(opened) > 0 {
			st.Note(at, targets, store.Change{Kind: store.JournalUpsert, Event: "intervention_opened", Opened: opened})
		}
		if len(updated) > 0 {
			st.Note(at, targets, store.Change{Kind: store.JournalUpsert, Event: "intervention_reported", Updated: updated})
		}
		if len(resolved) > 0 {
			st.Note(at, targets, store.Change{Kind: store.JournalUpsert, Event: "intervention_resolved", Resolved: resolved})
		}
		if metaChanged && len(opened) == 0 && len(updated) == 0 && len(resolved) == 0 {
			st.Note(at, targets, store.Change{Kind: store.JournalUpsert, Event: epicEventGrant})
		}
		return nil
	})
}

// noteHandBackIntervention records a newly kept hand-back as an open
// intervention and resolves any earlier hand-back's as superseded: only the
// latest hand-back waits to be accepted. A question or flag the lead raised
// before the hand-back is superseded too — the lead ended its run and waits
// on no answer — while one raised after it (a revived lead) stands: row is
// the hand-back's inbox entry, whose seq orders the rows of its store.
func (e Env) noteHandBackIntervention(ctx context.Context, session string, ref store.HandBackRef, row *store.HubInboxEntry, at time.Time) {
	_, _ = e.resolveInterventions(ctx, session, at, func(x store.Intervention) string {
		if x.Kind == store.InterventionHandBack && x.HandBackSeq != ref.Seq {
			return resolveSuperseded
		}
		if handBackSupersedes(x, ref, row) {
			return resolveSuperseded
		}
		return ""
	})
	req := InterventionRequest{Session: session, Kind: store.InterventionHandBack,
		Occurrence: strconv.Itoa(ref.Seq), HandBackSeq: ref.Seq, By: ref.By, At: ref.At}
	if ref.Digest != "" {
		// The tuple travels with the ref: the report this hand-back is of,
		// and the grant revision it declared it was verified against.
		req.HandBackDigest, req.HandBackRevision = ref.Digest, ref.DeclaredRevision()
	}
	if row != nil {
		if src, ok := rowSource(*row); ok {
			req.Source = &src
		}
		req.Summary = handBackSummary(row.Body)
	}
	if _, _, err := e.openIntervention(ctx, req); err != nil {
		fmt.Fprintf(Diagnostics, "keep the hand-back %d of %s in its state: %v\n", ref.Seq, session, err)
	}
}

// handBackSummary is what an open hand-back intervention carries as its
// summary: what is blocked on the user when the report has that section,
// else the report's start.
func handBackSummary(body string) string {
	if s := section(body, "Blocked on me"); s != "" {
		return waitText("Blocked on me:\n"+s, waitTextMax)
	}
	return waitText(body, handBackTextMax)
}

// openWait is an open intervention of an Epic paired with its Hub inbox source
// in the Hub directory read for. Addressable is true only when Source names a
// seq in the Hub inbox's current settled store generation; stale or missing
// sources carry Seq 0 and must not emit a numeric hub reply command.
type openWait struct {
	Intervention store.Intervention
	Source       *store.InterventionSource
	Seq          int64
	Addressable  bool
}

// openWaits is what the Epic session waits on in the Hub directory dir, read
// solely from its committed EpicState, ordered by inbox seq (then opened_at).
// A closed Epic, or one with no state committed yet, waits on nothing.
func (e Env) openWaits(dir, session string) ([]openWait, error) {
	waits, _, err := e.openWaitsWithStop(dir, session)
	return waits, err
}

// openWaitsWithStop is openWaits together with the Epic's committed stopped
// state from the same EpicState snapshot.
func (e Env) openWaitsWithStop(dir, session string) ([]openWait, bool, error) {
	st, ok, err := e.Store.EpicStateOf(session)
	if err != nil || !ok {
		return nil, false, err
	}
	if st.Lifecycle != nil && st.Lifecycle.State == store.EpicClosed {
		return nil, false, nil
	}
	curStoreID := ""
	if dir != "" {
		if curStoreID, err = e.Store.HubInboxStoreIDRead(dir); err != nil {
			return nil, false, err
		}
	}
	var out []openWait
	for _, it := range st.Interventions {
		if it.Status != store.InterventionOpen {
			continue
		}
		src, addressable, inHub := waitSourceInHub(it, dir, curStoreID)
		if !inHub {
			continue
		}
		seq := int64(0)
		if addressable && src != nil {
			seq = src.Seq
		}
		out = append(out, openWait{Intervention: it, Source: src, Seq: seq, Addressable: addressable})
	}
	slices.SortFunc(out, func(a, b openWait) int {
		if a.Seq != 0 && b.Seq != 0 {
			if c := cmp.Compare(a.Seq, b.Seq); c != 0 {
				return c
			}
		}
		return cmp.Or(a.Intervention.OpenedAt.Compare(b.Intervention.OpenedAt), cmp.Compare(a.Intervention.ID, b.Intervention.ID))
	})
	return out, st.Stopped != nil, nil
}

// waitSourceInHub resolves it's Hub inbox source in dir against the Hub's
// current settled store id curStoreID. An intervention scoped to another Hub
// (by it.Hub or by all of it.Sources) returns inHub=false. A source in dir
// whose StoreID differs from curStoreID (for example after inbox recreation)
// stays visible inHub=true with addressable=false so no stale numeric seq is
// bound to a different inbox generation.
func waitSourceInHub(it store.Intervention, dir, curStoreID string) (src *store.InterventionSource, addressable, inHub bool) {
	if it.Hub != "" && dir != "" && it.Hub != dir {
		return nil, false, false
	}
	if len(it.Sources) == 0 {
		return nil, false, true
	}
	var stale *store.InterventionSource
	for i := range it.Sources {
		s := it.Sources[i]
		if dir != "" && s.Hub != dir {
			continue
		}
		if s.Seq > 0 && s.StoreID != "" && (dir == "" || s.StoreID == curStoreID) {
			cp := s
			return &cp, true, true
		}
		if stale == nil {
			cp := s
			stale = &cp
		}
	}
	if stale != nil {
		return stale, false, true
	}
	return nil, false, false
}

// waitSeqInHub returns the opening Hub inbox seq of it in the Hub directory
// dir for its current store generation, 0 when none matches.
func (e Env) waitSeqInHub(it store.Intervention, dir string) (int64, bool) {
	curStoreID := ""
	if dir != "" {
		curStoreID, _ = e.Store.HubInboxStoreIDRead(dir)
	}
	src, addressable, inHub := waitSourceInHub(it, dir, curStoreID)
	if !inHub || !addressable || src == nil {
		return 0, inHub
	}
	return src.Seq, true
}

// interventionInboxKind maps an intervention kind to the inbox kind label used
// by TakeWait listings.
func interventionInboxKind(kind string) string {
	switch kind {
	case store.InterventionHandBack:
		return store.InboxHandBack
	case store.InterventionAmendment:
		return store.InboxAmendment
	}
	return store.InboxAttention
}

// interventionSubject is the inbox subject recorded on it, or the canonical
// subject of its kind for records written before Subject was stored.
func interventionSubject(it store.Intervention) string {
	if it.Subject != "" {
		return it.Subject
	}
	switch it.Kind {
	case store.InterventionHandBack:
		return ""
	case store.InterventionAmendment:
		if it.AmendID != "" {
			return it.AmendID + " " + store.AmendProposed
		}
		return store.AmendProposed
	case store.InterventionDialogWait:
		return attentionWaiting
	case store.InterventionLeadQuestion:
		return attentionQuestion
	case store.InterventionStandstill:
		return attentionStandsStill
	case store.InterventionLeadStalled:
		return attentionLeadStalled
	case store.InterventionLeadDeparted:
		return attentionLeadLeft
	case store.InterventionLeadTurnError:
		return attentionLeadError
	case store.InterventionLeadTurnLimit:
		return attentionLeadLimit
	case store.InterventionStopThrash:
		return attentionStopThrash
	case store.InterventionLeadFlag:
		return attentionLeadFlagPfx + "flag"
	}
	return it.Kind
}

// interventionWhat names an open intervention in a few words for project lists.
func interventionWhat(it store.Intervention) string {
	switch it.Kind {
	case store.InterventionHandBack:
		return fmt.Sprintf("Hand-back %d", it.HandBackSeq)
	case store.InterventionAmendment:
		return "A proposed amendment"
	case store.InterventionLeadQuestion:
		return "A question for you"
	}
	return "An alert (" + strings.ReplaceAll(strings.TrimPrefix(interventionSubject(it), attentionLeadFlagPfx), "_", " ") + ")"
}

// handBackSupersedes reports whether the open intervention x of a lead's
// question or flag is moot once the hand-back ref is kept as the row row: its
// source row was numbered before the hand-back's by the same inbox store (the
// seq orders them), or, for a source no such store numbers, it opened no
// later than the hand-back did. A question or flag raised after the hand-back
// (a revived lead) is not superseded.
func handBackSupersedes(x store.Intervention, ref store.HandBackRef, row *store.HubInboxEntry) bool {
	if x.Kind != store.InterventionLeadQuestion && x.Kind != store.InterventionLeadFlag {
		return false
	}
	if row != nil {
		if src, ok := rowSource(*row); ok {
			for _, s := range x.Sources {
				if s.Hub == src.Hub && s.StoreID == src.StoreID {
					return s.Seq < src.Seq
				}
			}
		}
	}
	return !x.OpenedAt.After(ref.At)
}
