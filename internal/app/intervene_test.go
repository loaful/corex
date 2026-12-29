package app

import (
	"context"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// interventionWorld is an Epic of a Hub (ownerWorld: claude-09 owns it) with
// the session and the Hub directory named.
func interventionWorld(t *testing.T) (Env, string, string) {
	t.Helper()
	e, key, hub, _ := ownerWorld(t, "claude-09")
	// The test process is no agent of the world: the Operator it runs as is
	// the user's.
	e.Ancestors = jobAncestors
	return e, key.SessionID, hub
}

// keepAttentionRow appends one attention row to the Epic's Hub inbox, as the
// paths that keep them do, and opens the intervention it raises.
func keepAttentionRow(t *testing.T, e Env, hub, session, subject, body string, at time.Time, dedupe string) store.HubInboxEntry {
	t.Helper()
	x, _, err := e.Store.AppendHubInbox(context.Background(), hub, store.HubInboxEntry{
		Epic: session, HubKey: core.NewHubKey(fakeServer, hub), Kind: store.InboxAttention, Subject: subject, Body: body, By: "codex-01",
		DedupeKey: dedupe,
	}, at)
	if err != nil {
		t.Fatal(err)
	}
	e.noteInterventionOfAttention(context.Background(), session, x)
	return x
}

func interventionOf(t *testing.T, e Env, session, kind, occurrence string) store.Intervention {
	t.Helper()
	st, ok, err := e.Store.EpicStateOf(session)
	if err != nil || !ok {
		t.Fatalf("the state of %s: %v %v", session, ok, err)
	}
	x := st.Intervention(InterventionID(kind, occurrence))
	if x == nil {
		t.Fatalf("no %s intervention %q of %s in %+v", kind, occurrence, session, st.Interventions)
	}
	return *x
}

// A lead's question is a first-class intervention of its own: answering it by
// its object resolves that question alone, a second question stays open, and
// a message that targets nothing (an untargeted hub send) resolves neither.
// A lead flag is disposed of the same way, and only by a reply to the flag.
func TestAQuestionsInterventionResolvesOnlyForItsOwnAnswer(t *testing.T) {
	e, session, hub := interventionWorld(t)
	ctx := context.Background()
	at := e.Now().UTC()
	q1 := keepAttentionRow(t, e, hub, session, attentionQuestion, "Which one?\n\n1. a\n2. b", at, "ask-1")
	q2 := keepAttentionRow(t, e, hub, session, attentionQuestion, "And when?", at.Add(time.Second), "ask-2")
	flag := keepAttentionRow(t, e, hub, session, attentionLeadFlagPfx+AttentionReasonBlocked, "blocked", at.Add(2*time.Second), "flag-1")

	a := interventionOf(t, e, session, store.InterventionLeadQuestion, itoa(q1.Seq))
	if a.Status != store.InterventionOpen || a.InboxSeq != q1.Seq || a.Audience.Tier != store.TierHumanOnly || a.Severity != store.SeverityActionRequired {
		t.Fatalf("the question's intervention: %+v", a)
	}
	if f := interventionOf(t, e, session, store.InterventionLeadFlag, itoa(flag.Seq)); f.Audience.EscalateAt != nil || f.Audience.Tier != store.TierOwnerThenHuman {
		t.Fatalf("the flag's intervention: %+v (a flag is non-escalating)", f)
	}

	// An untargeted message resolves nothing (P1).
	e.resolveInterventionOfReply(ctx, session, 0, at.Add(3*time.Second))
	for _, id := range []string{InterventionID(store.InterventionLeadQuestion, itoa(q1.Seq)), InterventionID(store.InterventionLeadQuestion, itoa(q2.Seq)),
		InterventionID(store.InterventionLeadFlag, itoa(flag.Seq))} {
		st, _, _ := e.Store.EpicStateOf(session)
		if x := st.Intervention(id); x == nil || x.Status != store.InterventionOpen {
			t.Fatalf("an untargeted message resolved %s: %+v", id, x)
		}
	}

	// A reply to the first question resolves that one, and no other.
	e.resolveInterventionOfReply(ctx, session, q1.Seq, at.Add(4*time.Second))
	r1 := interventionOf(t, e, session, store.InterventionLeadQuestion, itoa(q1.Seq))
	if r1.Status != store.InterventionResolved || r1.ResolvedReason != resolveAnswered || r1.ResolvedAt == nil || !r1.ResolvedAt.Equal(at.Add(4*time.Second)) {
		t.Fatalf("the answered question: %+v", r1)
	}
	if r2 := interventionOf(t, e, session, store.InterventionLeadQuestion, itoa(q2.Seq)); r2.Status != store.InterventionOpen {
		t.Fatalf("answering the first question resolved the second: %+v", r2)
	}
	if f := interventionOf(t, e, session, store.InterventionLeadFlag, itoa(flag.Seq)); f.Status != store.InterventionOpen {
		t.Fatalf("answering a question disposed of the flag: %+v", f)
	}
	// A reply to the flag is its disposition.
	e.resolveInterventionOfReply(ctx, session, flag.Seq, at.Add(5*time.Second))
	if f := interventionOf(t, e, session, store.InterventionLeadFlag, itoa(flag.Seq)); f.Status != store.InterventionResolved || f.ResolvedReason != resolveDisposed {
		t.Fatalf("the flag after its reply: %+v", f)
	}
	// An occurrence recorded once is not opened again, even after it resolved.
	if _, added, err := e.openIntervention(ctx, InterventionRequest{Session: session, Kind: store.InterventionLeadQuestion, Occurrence: itoa(q1.Seq), InboxSeq: q1.Seq, At: at}); err != nil || added {
		t.Fatalf("reopening an occurrence: added %v %v", added, err)
	}
}

// A hand-back waits as an intervention until a newer one replaces it, and an
// amendment's resolves by its outcome.
func TestHandBackAndAmendmentInterventionsResolveByTheirOwnObject(t *testing.T) {
	e, session, hub := interventionWorld(t)
	ctx := context.Background()
	at := e.Now().UTC()
	_ = hub
	e.noteHandBackIntervention(ctx, session, store.HandBackRef{Seq: 1, Digest: "sha256:a", By: "codex-01", At: at}, at)
	e.noteHandBackIntervention(ctx, session, store.HandBackRef{Seq: 2, Digest: "sha256:b", By: "codex-01", At: at.Add(time.Minute)}, at.Add(time.Minute))
	h1 := interventionOf(t, e, session, store.InterventionHandBack, "1")
	if h1.Status != store.InterventionResolved || h1.ResolvedReason != resolveSuperseded {
		t.Fatalf("the first hand-back: %+v", h1)
	}
	if h2 := interventionOf(t, e, session, store.InterventionHandBack, "2"); h2.Status != store.InterventionOpen || h2.HandBackSeq != 2 ||
		h2.Audience.Tier != store.TierHumanOnly {
		t.Fatalf("the second hand-back: %+v", h2)
	}

	a := store.Amendment{AmID: "am-1", SessionID: session, HubDir: hub, BaseRevision: 1, Words: "also cover logout"}
	e.noteAmendmentIntervention(ctx, a, store.AmendProposed, at.Add(2*time.Minute))
	if x := interventionOf(t, e, session, store.InterventionAmendment, "am-1"); x.Status != store.InterventionOpen || x.AmendID != "am-1" {
		t.Fatalf("the proposed amendment: %+v", x)
	}
	e.noteAmendmentIntervention(ctx, a, store.AmendApproved, at.Add(3*time.Minute))
	if x := interventionOf(t, e, session, store.InterventionAmendment, "am-1"); x.Status != store.InterventionResolved || x.ResolvedReason != resolveApproved {
		t.Fatalf("the approved amendment: %+v", x)
	}
}

// Closing an Epic resolves every open intervention of it, keeping what was
// recorded: closing ends what waited.
func TestClosingAnEpicResolvesItsInterventions(t *testing.T) {
	e, session, hub := interventionWorld(t)
	ctx := context.Background()
	at := e.Now().UTC()
	q := keepAttentionRow(t, e, hub, session, attentionQuestion, "Which one?", at, "ask-1")
	e.noteHandBackIntervention(ctx, session, store.HandBackRef{Seq: 1, Digest: "sha256:a", By: "codex-01", At: at}, at)
	e.resolveInterventionsOnClose(ctx, session, at.Add(time.Minute))
	st, _, _ := e.Store.EpicStateOf(session)
	if len(st.Interventions) != 2 {
		t.Fatalf("the interventions: %+v", st.Interventions)
	}
	for _, x := range st.Interventions {
		if x.Status != store.InterventionResolved || x.ResolvedReason != resolveClosed {
			t.Errorf("%s after the close: %+v", x.ID, x)
		}
	}
	if q.Seq == 0 {
		t.Fatal("no question row was kept")
	}
}

// The snapshot names the cursor it was taken at, the changes after that
// cursor are the very next ones in journal order, a cursor the journal cannot
// honour is a gap with no changes, and a snapshot plus the changes since its
// cursor is the snapshot taken later — even when a change was committed
// before its publish, or published after the snapshot.
func TestEpicStateSnapshotAndHubWatch(t *testing.T) {
	e, session, hub := interventionWorld(t)
	ctx := context.Background()
	at := e.Now().UTC()
	snap := func() EpicStatesResult {
		t.Helper()
		res, err := e.EpicStates(ctx, userEnv, EpicStateRequest{All: true, Hub: hub})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	watch := func(since int64) HubWatchResult {
		t.Helper()
		res, err := e.WatchHub(ctx, userEnv, HubWatchRequest{Hub: hub, Since: since})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	s0 := snap()
	if s0.Total != 0 || s0.Cursor != 0 {
		t.Fatalf("an empty Hub: %+v", s0)
	}
	// One question opens: the state commits the intervention and the journal
	// carries the change.
	q := keepAttentionRow(t, e, hub, session, attentionQuestion, "Which one?", at, "ask-1")
	s1 := snap()
	if s1.Total != 1 || s1.Cursor != 1 || len(s1.Items[0].Interventions) != 1 || s1.Items[0].Interventions[0].ID != InterventionID(store.InterventionLeadQuestion, itoa(q.Seq)) {
		t.Fatalf("after one question: %+v", s1)
	}
	w1 := watch(s0.Cursor)
	if w1.Gap || len(w1.Changes) != 1 || w1.NextCursor != 1 || w1.Changes[0].Session != session || w1.Changes[0].Kind != store.JournalUpsert ||
		!slices.Equal(w1.Changes[0].Opened, []string{s1.Items[0].Interventions[0].ID}) {
		t.Fatalf("the changes after the first snapshot: %+v", w1)
	}
	// There is nothing more to read from the new cursor.
	if w := watch(w1.NextCursor); w.Gap || len(w.Changes) != 0 || w.NextCursor != 1 {
		t.Fatalf("at the tail: %+v", w)
	}
	// A cursor the journal cannot honour is a gap, with the journal's last
	// cursor and no changes to mistake for the whole of what was missed.
	if w := watch(9); !w.Gap || len(w.Changes) != 0 || w.NextCursor != 1 {
		t.Fatalf("a cursor past the end: %+v", w)
	}
	// The answer resolves it: a second change, and the snapshot taken at the
	// first cursor brought up to date by the changes since it is the later
	// snapshot's projection.
	e.resolveInterventionOfReply(ctx, session, q.Seq, at.Add(time.Minute))
	s2 := snap()
	if s2.Cursor != 2 || s2.Items[0].Interventions[0].Status != store.InterventionResolved || s2.Items[0].Interventions[0].ResolvedReason != resolveAnswered {
		t.Fatalf("after the answer: %+v", s2)
	}
	w2 := watch(s1.Cursor)
	if w2.Gap || len(w2.Changes) != 1 || w2.Changes[0].Seq != 2 || len(w2.Changes[0].Resolved) != 1 ||
		w2.Changes[0].Resolved[0].ID != s2.Items[0].Interventions[0].ID || w2.Changes[0].Resolved[0].Reason != resolveAnswered {
		t.Fatalf("the change of the answer: %+v", w2)
	}
	if got := applyChanges(s1, w2.Changes); !sameProjection(got, s2) {
		t.Fatalf("the first snapshot and the changes since its cursor are not the later snapshot:\n%+v\n%+v", got, s2)
	}
	// A change committed but not yet published is already in the snapshot at
	// the older cursor; when its publish comes it re-upserts what the snapshot
	// has, and the projection does not move backwards.
	_, _, err := e.openIntervention(ctx, InterventionRequest{Session: session, Kind: store.InterventionStandstill, Occurrence: "at-3", At: at.Add(2 * time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	if w := watch(s2.Cursor); w.Gap || len(w.Changes) != 1 {
		t.Fatalf("the standstill's change: %+v", w)
	}
}

// applyChanges is a consumer's whole reading: the changes after the snapshot's
// cursor applied to its projection (upsert: the Epic's interventions as the
// change names them; remove: the Epic gone).
func applyChanges(snap EpicStatesResult, changes []store.JournalEntry) EpicStatesResult {
	out := EpicStatesResult{Hub: snap.Hub, Cursor: snap.Cursor, Items: slices.Clone(snap.Items), Total: snap.Total}
	idx := func(session string) int {
		return slices.IndexFunc(out.Items, func(v EpicStateView) bool { return v.SessionID == session })
	}
	for _, ch := range changes {
		out.Cursor = ch.Seq
		if ch.Kind == store.JournalRemove {
			if i := idx(ch.Session); i >= 0 {
				out.Items = slices.Delete(out.Items, i, i+1)
			}
			continue
		}
		i := idx(ch.Session)
		if i < 0 {
			out.Items = append(out.Items, EpicStateView{SessionID: ch.Session})
			i = len(out.Items) - 1
		}
		for _, id := range ch.Opened {
			if out.Items[i].InterventionOf(id) == nil {
				out.Items[i].Interventions = append(out.Items[i].Interventions, store.Intervention{ID: id, Status: store.InterventionOpen})
			}
		}
		for _, r := range ch.Resolved {
			if x := out.Items[i].InterventionOf(r.ID); x != nil {
				x.Status, x.ResolvedReason = store.InterventionResolved, r.Reason
			}
		}
	}
	out.Total = len(out.Items)
	return out
}

// sameProjection reports whether a and b show the same Epics and the same
// interventions (open or resolved, with their reason), whatever else differs.
func sameProjection(a, b EpicStatesResult) bool {
	if len(a.Items) != len(b.Items) {
		return false
	}
	for i := range a.Items {
		x, y := a.Items[i], b.Items[i]
		if x.SessionID != y.SessionID || len(x.Interventions) != len(y.Interventions) {
			return false
		}
		for j := range x.Interventions {
			p, q := x.Interventions[j], y.Interventions[j]
			if p.ID != q.ID || p.Status != q.Status || p.ResolvedReason != q.ResolvedReason {
				return false
			}
		}
	}
	return true
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// An owner_then_human intervention is routed to its owner first: the ring
// says who heard it and why nobody did (route_reason). Once the route proves
// no usable owner, or its escalate_at has passed, it escalates to the human
// queue — once per occurrence, whatever the later rings say — and the journal
// carries the escalation. A lead_flag, which is ratified non-escalating, never
// escalates for any route.
func TestARouteWithNoOwnerEscalatesAnOwnerThenHumanInterventionOnce(t *testing.T) {
	e, session, hub := interventionWorld(t)
	ctx := context.Background()
	at := e.Now().UTC()
	row := keepAttentionRow(t, e, hub, session, attentionLeadError, "the lead's turn failed", at, "err-1")
	flag := keepAttentionRow(t, e, hub, session, attentionLeadFlagPfx+AttentionReasonBlocked, "blocked", at, "flag-1")
	errID, flagID := InterventionID(store.InterventionLeadTurnError, itoa(row.Seq)), InterventionID(store.InterventionLeadFlag, itoa(flag.Seq))
	_, before, _, err := e.Store.JournalSince(hub, 0, 0)
	if err != nil {
		t.Fatal(err)
	}

	// The owner heard it: nothing escalates, and the owner is recorded.
	e.noteInterventionRoute(ctx, row, ringOutcome{Status: ringDelivered, To: "claude-09", Route: routeOwnerHeard})
	it := interventionOf(t, e, session, store.InterventionLeadTurnError, itoa(row.Seq))
	if it.Audience.OwnerTarget != "claude-09" || it.Audience.RouteReason != routeOwnerHeard || it.Audience.EscalatedToHuman {
		t.Fatalf("after the owner heard it: %+v", it.Audience)
	}
	// Waiting for an Epic that is closing is not a missing owner.
	e.noteInterventionRoute(ctx, row, ringOutcome{Status: ringWaiting, Route: routeEpicClosing})
	if it := interventionOf(t, e, session, store.InterventionLeadTurnError, itoa(row.Seq)); it.Audience.EscalatedToHuman || it.Audience.RouteReason != routeEpicClosing {
		t.Fatalf("an Epic closing escalated: %+v", it.Audience)
	}
	// No owner can hear it: it escalates to the human queue.
	e.noteInterventionRoute(ctx, row, ringOutcome{Status: ringWaiting, Route: routeNoLiveOwner})
	it = interventionOf(t, e, session, store.InterventionLeadTurnError, itoa(row.Seq))
	if !it.Audience.EscalatedToHuman || it.Audience.RouteReason != routeNoLiveOwner || it.Audience.EscalateAt == nil {
		t.Fatalf("no owner, and it did not escalate: %+v", it.Audience)
	}
	changes, last, _, err := e.Store.JournalSince(hub, before, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 1 || changes[0].Event != "intervention_escalated" || !slices.Equal(changes[0].Escalated, []string{errID}) {
		t.Fatalf("the journal after the escalation: %+v", changes)
	}
	// A later route never escalates the same occurrence again, nor opens a
	// new change.
	e.noteInterventionRoute(ctx, row, ringOutcome{Status: ringWaiting, Route: routeNoLiveOwner})
	e.noteInterventionRoute(ctx, row, ringOutcome{Status: ringDelivered, To: "claude-09", Route: routeOwnerHeard})
	if _, after, _, err := e.Store.JournalSince(hub, 0, 0); err != nil || after != last {
		t.Fatalf("journal cursor %d, want %d: %v", after, last, err)
	}
	// A flagged Epic that nobody can hear is not escalated: no ceiling.
	e.noteInterventionRoute(ctx, flag, ringOutcome{Status: ringWaiting, Route: routeNoLiveOwner})
	f := interventionOf(t, e, session, store.InterventionLeadFlag, itoa(flag.Seq))
	if f.Audience.EscalatedToHuman || f.Audience.EscalateAt != nil || f.Audience.RouteReason != routeNoLiveOwner {
		t.Fatalf("the flag: %+v", f.Audience)
	}
	if f.ID != flagID {
		t.Fatalf("flag id %q", f.ID)
	}
}

// An owner_then_human intervention still in the owner's queue when its
// escalate_at has passed escalates then, though its owner heard it; the
// ceiling is set when the intervention opens and a re-ring never moves it.
func TestAnOwnerThenHumanInterventionEscalatesWhenItsTimeIsUp(t *testing.T) {
	e, session, hub := interventionWorld(t)
	ctx := context.Background()
	at := e.Now().UTC()
	row := keepAttentionRow(t, e, hub, session, attentionStandsStill, "stands still", at, "still-1")
	it := interventionOf(t, e, session, store.InterventionStandstill, itoa(row.Seq))
	if it.Audience.EscalateAt == nil || !it.Audience.EscalateAt.Equal(at.Add(interventionEscalateAfter)) {
		t.Fatalf("the ceiling of a standstill: %+v", it.Audience)
	}
	// Still within the ceiling, and the owner heard it: no escalation.
	e.noteInterventionRoute(ctx, row, ringOutcome{Status: ringDelivered, To: "claude-09", Route: routeOwnerHeard})
	if it := interventionOf(t, e, session, store.InterventionStandstill, itoa(row.Seq)); it.Audience.EscalatedToHuman {
		t.Fatalf("escalated before its time: %+v", it.Audience)
	}
	e.Now = func() time.Time { return at.Add(interventionEscalateAfter) }
	e.noteInterventionRoute(ctx, row, ringOutcome{Status: ringDelivered, To: "claude-09", Route: routeOwnerHeard})
	it = interventionOf(t, e, session, store.InterventionStandstill, itoa(row.Seq))
	if !it.Audience.EscalatedToHuman || !it.Audience.EscalateAt.Equal(at.Add(interventionEscalateAfter)) {
		t.Fatalf("at its time: %+v", it.Audience)
	}
	if it.Audience.OwnerTarget != "claude-09" {
		t.Fatalf("a re-ring moved the owner: %+v", it.Audience)
	}
}

// A continuous fault of the lead's turn is one intervention for the whole
// unrecovered segment, however many raw reports the segment makes; the
// segment ends when the lead's marks are cleared by a new turn, and a fault
// after that is a new segment with an intervention of its own.
func TestAFaultSegmentIsOneInterventionUntilItRecovers(t *testing.T) {
	e, session, hub := interventionWorld(t)
	ctx := context.Background()
	at := e.Now().UTC()
	first := keepAttentionRow(t, e, hub, session, attentionLeadError, "turn failed at t1", at, "err-1")
	second := keepAttentionRow(t, e, hub, session, attentionLeadError, "turn failed at t2", at.Add(time.Minute), "err-2")
	limit := keepAttentionRow(t, e, hub, session, attentionLeadLimit, "turn limit at t2", at.Add(time.Minute), "limit-1")
	st, _, _ := e.Store.EpicStateOf(session)
	var errors, limits []store.Intervention
	for _, x := range st.Interventions {
		switch x.Kind {
		case store.InterventionLeadTurnError:
			errors = append(errors, x)
		case store.InterventionLeadTurnLimit:
			limits = append(limits, x)
		}
	}
	if len(errors) != 1 || errors[0].ID != InterventionID(store.InterventionLeadTurnError, itoa(first.Seq)) || errors[0].InboxSeq != first.Seq ||
		errors[0].Severity != store.SeverityActionRequired || errors[0].Audience.Tier != store.TierOwnerThenHuman {
		t.Fatalf("the segment's error intervention: %+v (second report was %d)", errors, second.Seq)
	}
	if len(limits) != 1 || limits[0].ID != InterventionID(store.InterventionLeadTurnLimit, itoa(limit.Seq)) {
		t.Fatalf("the limit's intervention: %+v", limits)
	}
	// The lead turns again: the error segment of that lead recovers, the
	// limit's stays until its own mark clears.
	e.resolveFaultInterventions(ctx, session, "codex-01", at.Add(2*time.Minute))
	if x := interventionOf(t, e, session, store.InterventionLeadTurnError, itoa(first.Seq)); x.Status != store.InterventionResolved ||
		x.ResolvedReason != resolveRecovered || x.ResolvedAt == nil {
		t.Fatalf("after the lead turned: %+v", x)
	}
	// A limit whose mark cleared has recovered too.
	if x := interventionOf(t, e, session, store.InterventionLeadTurnLimit, itoa(limit.Seq)); x.Status != store.InterventionResolved {
		t.Fatalf("the limit after a recovery: %+v", x)
	}
	// A new fault after the recovery is a segment of its own.
	third := keepAttentionRow(t, e, hub, session, attentionLeadError, "turn failed at t3", at.Add(3*time.Minute), "err-3")
	if x := interventionOf(t, e, session, store.InterventionLeadTurnError, itoa(third.Seq)); x.Status != store.InterventionOpen {
		t.Fatalf("the new segment: %+v", x)
	}
}

// Reviving an Epic whose lead is back resolves the departure it recorded: the
// intervention of a lead_departed entry ends when a lead of the Epic is live.
func TestReviveResolvesTheDepartedIntervention(t *testing.T) {
	e, session, hub := interventionWorld(t)
	ctx := context.Background()
	at := e.Now().UTC()
	row := keepAttentionRow(t, e, hub, session, attentionLeadLeft, "the lead left", at, "left-1")
	if x := interventionOf(t, e, session, store.InterventionLeadDeparted, itoa(row.Seq)); x.Status != store.InterventionOpen {
		t.Fatalf("the departure: %+v", x)
	}
	e.resolveDepartedOnRevive(ctx, session, at.Add(time.Minute))
	if x := interventionOf(t, e, session, store.InterventionLeadDeparted, itoa(row.Seq)); x.Status != store.InterventionResolved || x.ResolvedReason != resolveTakenOver {
		t.Fatalf("the departure after the revive: %+v", x)
	}
}
