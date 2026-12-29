package app

import (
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
	resolveAnswered   = "answered"    // the Operator answered this question
	resolveDisposed   = "disposed"    // the Operator answered this flag in place
	resolveApproved   = "approved"    // the amendment was approved
	resolveDropped    = "dropped"     // the amendment was dropped
	resolveVoid       = "void"        // the amendment became void
	resolveSuperseded = "superseded"  // a newer hand-back replaced it
	resolveClosed     = "epic_closed" // the Epic closed
	resolveWithdrawn  = "withdrawn"   // the leader withdrew it
	resolveRecovered  = "recovered"   // the fault ended: the lead took a new turn
	resolveTakenOver  = "taken_over"  // revive brought a lead back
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
	Source      *store.InterventionSource
	AmendID     string
	HandBackSeq int
	Summary     string
	Choices     []string
	At          time.Time
}

// InterventionID is the stable id of the intervention of kind and occurrence.
func InterventionID(kind, occurrence string) string { return kind + ":" + occurrence }

// hubTargets are the Hub directories an Epic's changes go to: every Hub it
// is of now (epicHubDirs: its lifecycle's and its links'), none for an Epic
// of no Hub (its state is its only record). A Hub whose snapshot holds the
// Epic (epicOfHub) is always one of them, so its stream carries the Epic's
// changes too.
func (e Env) hubTargets(session string) ([]string, error) {
	return e.epicHubDirs(session)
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
	st, err := e.Store.CommitEpicState(ctx, r.Session, at, func(st *store.EpicState) error {
		id, added = InterventionID(r.Kind, r.Occurrence), false
		if standsFor != nil {
			for _, x := range st.Interventions {
				if x.Status == store.InterventionOpen && standsFor(x) {
					id = x.ID
					return nil
				}
			}
		}
		if st.Intervention(id) != nil {
			return nil
		}
		st.Interventions = append(st.Interventions, store.Intervention{
			ID: id, Kind: r.Kind, Severity: severity, Status: store.InterventionOpen, Audience: aud,
			By: r.By, Incarnation: r.Incarnation, Pane: r.Pane, Source: r.Source, AmendID: r.AmendID, HandBackSeq: r.HandBackSeq,
			Summary: r.Summary, Choices: slices.Clip(r.Choices), OpenedAt: at,
		})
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
	if x.Kind != store.InboxAttention || x.Epic == "" || x.Seq == 0 || o.Route == "" {
		return
	}
	kind, ok := interventionOfAttention(x.Subject)
	if !ok {
		return
	}
	at := e.Now().UTC()
	dir := x.HubKey.Dir()
	storeID, err := e.Store.HubInboxStoreID(ctx, dir)
	if err != nil {
		fmt.Fprintf(Diagnostics, "the inbox store of %s for the route of inbox entry %d: %v\n", dir, x.Seq, err)
		return
	}
	targets, err := e.hubTargets(x.Epic)
	if err != nil {
		fmt.Fprintf(Diagnostics, "the Hubs of %s for the route of inbox entry %d: %v\n", x.Epic, x.Seq, err)
		return
	}
	inc := ""
	if isFaultKind(kind) {
		inc = e.incarnationOf(x.By)
	}
	var updated, escalated []string
	st, err := e.Store.CommitEpicState(ctx, x.Epic, at, func(st *store.EpicState) error {
		updated, escalated = updated[:0], escalated[:0]
		for i := range st.Interventions {
			it := &st.Interventions[i]
			if it.Status != store.InterventionOpen || it.Audience.Tier != store.TierOwnerThenHuman || it.Kind != kind {
				continue
			}
			if isFaultKind(kind) {
				if it.By != x.By || inc != "" && it.Incarnation != inc {
					continue
				}
			} else if !it.SourceIs(dir, storeID, x.Seq) {
				continue
			}
			owner, reason := it.Audience.OwnerTarget, it.Audience.RouteReason
			if o.To != "" {
				owner = string(o.To)
			}
			reason = o.Route
			if reason != it.Audience.RouteReason || owner != it.Audience.OwnerTarget {
				it.Audience.OwnerTarget, it.Audience.RouteReason = owner, reason
				updated = append(updated, it.ID)
			}
			if it.Audience.EscalateAt != nil && !it.Audience.EscalatedToHuman && routeProvesNoOwner(o.Route) {
				it.Audience.EscalatedToHuman = true
				escalated = append(escalated, it.ID)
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

// escalateDueInterventions escalates, in one commit and one published change
// per Epic, each open owner_then_human intervention of the Hub's Epics whose
// ceiling (EscalateAt) has passed without an escalation. A doorbell that was
// delivered is settled and no longer swept, so the Hub's periodic sweep is
// what keeps a ceiling that no re-ring moves. An intervention with no ceiling
// (lead_flag, stop_thrash) has none to pass.
func (e Env) escalateDueInterventions(ctx context.Context, hub core.HubKey, at time.Time) error {
	if hub == "" {
		return nil
	}
	states, err := e.Store.EpicStates()
	if err != nil {
		return err
	}
	var errs []error
	for _, st := range states {
		due := false
		for _, x := range st.Interventions {
			if x.Status == store.InterventionOpen && !x.Audience.EscalatedToHuman && x.Audience.EscalateAt != nil && !at.Before(*x.Audience.EscalateAt) {
				due = true
			}
		}
		if !due {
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
		var escalated []string
		after, err := e.Store.CommitEpicState(ctx, st.SessionID, at, func(st *store.EpicState) error {
			escalated = escalated[:0]
			for i := range st.Interventions {
				it := &st.Interventions[i]
				if it.Status != store.InterventionOpen || it.Audience.EscalatedToHuman || it.Audience.EscalateAt == nil || at.Before(*it.Audience.EscalateAt) {
					continue
				}
				it.Audience.EscalatedToHuman = true
				escalated = append(escalated, it.ID)
			}
			if len(escalated) > 0 {
				st.Note(at, dirs, store.Change{Kind: store.JournalUpsert, Event: "intervention_escalated", Escalated: escalated})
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
func (e Env) resolveFaultInterventions(ctx context.Context, session string, handle core.Handle, incarnation string, at time.Time) {
	if _, err := e.resolveInterventions(ctx, session, at, func(x store.Intervention) string {
		if !isFaultKind(x.Kind) {
			return ""
		}
		if handle != "" && (x.By != handle || incarnation != "" && x.Incarnation != incarnation) {
			return ""
		}
		return resolveRecovered
	}); err != nil {
		fmt.Fprintf(Diagnostics, "resolve the fault interventions of %s: %v\n", session, err)
	}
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
// was just kept for an Epic, when its subject names one. It reports nothing to
// the caller: the row is already the record the Hub reads, and a failure is
// logged, not turned into a refusal of the attention event.
func (e Env) noteInterventionOfAttention(ctx context.Context, session string, x store.HubInboxEntry) {
	kind, ok := interventionOfAttention(x.Subject)
	if !ok {
		return
	}
	dir := x.HubKey.Dir()
	storeID, err := e.Store.HubInboxStoreID(ctx, dir)
	if err != nil {
		fmt.Fprintf(Diagnostics, "the inbox store of %s for the %s intervention of %s: %v\n", dir, kind, session, err)
		return
	}
	req := InterventionRequest{Session: session, Kind: kind, Occurrence: strconv.FormatInt(x.Seq, 10), By: x.By,
		Source: &store.InterventionSource{Hub: dir, StoreID: storeID, Seq: x.Seq}, At: x.At, Summary: oneLine(x.Body, 300)}
	switch kind {
	case store.InterventionLeadQuestion:
		req.Summary = x.Body
		req.Choices = x.Choices
	case store.InterventionLeadTurnError, store.InterventionLeadTurnLimit:
		// A continuous fault: one intervention stands for the segment the
		// row reports, however many rows the segment makes, and of the lead
		// whose process it is.
		req.Incarnation = e.incarnationOf(x.By)
		if _, _, err := e.openFaultIntervention(ctx, req); err != nil {
			fmt.Fprintf(Diagnostics, "keep the %s intervention %s in the Epic's state: %v\n", kind, session, err)
		}
		return
	}
	if _, _, err := e.openIntervention(ctx, req); err != nil {
		fmt.Fprintf(Diagnostics, "keep the %s intervention %s in the Epic's state: %v\n", kind, session, err)
	}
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

// resolveInterventionOfReply resolves the intervention a confirmed reply to
// the Hub inbox entry parent answers, when that entry raised one: a
// lead_question is answered, a lead_flag is disposed of in place. The object
// is the (Hub, inbox store, seq) the entry is of (SourceIs): a reply to
// another Hub's entry, or to a seq of another store, is another object and
// resolves nothing. An untargeted message has no parent and resolves nothing.
func (e Env) resolveInterventionOfReply(ctx context.Context, session string, parent store.HubInboxEntry, at time.Time) {
	if parent.Seq == 0 {
		return
	}
	dir := parent.HubKey.Dir()
	storeID, err := e.Store.HubInboxStoreID(ctx, dir)
	if err != nil {
		fmt.Fprintf(Diagnostics, "the inbox store of %s for the reply to hub:%d of %s: %v\n", dir, parent.Seq, session, err)
		return
	}
	_, err = e.resolveInterventions(ctx, session, at, func(x store.Intervention) string {
		if !x.SourceIs(dir, storeID, parent.Seq) {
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

// noteAmendmentIntervention opens the amendment's intervention when it is
// proposed, and resolves it when it is approved, dropped, or void.
func (e Env) noteAmendmentIntervention(ctx context.Context, a store.Amendment, state string, at time.Time) {
	if state == store.AmendProposed {
		if _, _, err := e.openIntervention(ctx, InterventionRequest{Session: a.SessionID, Kind: store.InterventionAmendment,
			Occurrence: a.AmID, AmendID: a.AmID, By: a.ProposedBy, Summary: amendSummary(a), At: at}); err != nil {
			fmt.Fprintf(Diagnostics, "keep the amendment %s of %s in its state: %v\n", a.AmID, a.SessionID, err)
		}
		return
	}
	if reason := amendmentResolution(state); reason != "" {
		if err := e.resolveInterventionByID(ctx, a.SessionID, InterventionID(store.InterventionAmendment, a.AmID), reason, at); err != nil {
			fmt.Fprintf(Diagnostics, "resolve the amendment %s of %s: %v\n", a.AmID, a.SessionID, err)
		}
	}
}

// noteHandBackIntervention records a newly kept hand-back as an open
// intervention and resolves any earlier hand-back's as superseded: only the
// latest hand-back waits to be accepted.
func (e Env) noteHandBackIntervention(ctx context.Context, session string, ref store.HandBackRef, at time.Time) {
	_, _ = e.resolveInterventions(ctx, session, at, func(x store.Intervention) string {
		if x.Kind == store.InterventionHandBack && x.HandBackSeq != ref.Seq {
			return resolveSuperseded
		}
		return ""
	})
	if _, _, err := e.openIntervention(ctx, InterventionRequest{Session: session, Kind: store.InterventionHandBack,
		Occurrence: strconv.Itoa(ref.Seq), HandBackSeq: ref.Seq, By: ref.By, At: ref.At}); err != nil {
		fmt.Fprintf(Diagnostics, "keep the hand-back %d of %s in its state: %v\n", ref.Seq, session, err)
	}
}

// resolveInterventionsOnClose resolves every open intervention of a closed
// Epic: closing ends what waited, keeping what was recorded.
func (e Env) resolveInterventionsOnClose(ctx context.Context, session string, at time.Time) {
	if _, err := e.resolveInterventions(ctx, session, at, func(store.Intervention) string { return resolveClosed }); err != nil {
		fmt.Fprintf(Diagnostics, "resolve the interventions of the closed Epic %s: %v\n", session, err)
	}
}
