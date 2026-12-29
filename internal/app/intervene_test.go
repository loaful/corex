package app

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// interventionWorld is an Epic of a Hub (ownerWorld: claude-09 owns it, the
// lead is codex-01) with the session and the Hub directory named.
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

// A lead's question is a first-class intervention of its own, of a source
// (Hub, inbox store, seq): answering it by that source resolves that question
// alone, a second question stays open, and an entry of another Hub with the
// same seq resolves nothing. A lead flag is disposed of the same way, and
// only by its own source.
func TestAQuestionsInterventionResolvesOnlyForItsOwnAnswer(t *testing.T) {
	e, session, hub := interventionWorld(t)
	ctx := context.Background()
	at := e.Now().UTC()
	other := physical(t, t.TempDir())
	q1 := keepAttentionRow(t, e, hub, session, attentionQuestion, "Which one?\n\n1. a\n2. b", at, "ask-1")
	q2 := keepAttentionRow(t, e, hub, session, attentionQuestion, "And when?", at.Add(time.Second), "ask-2")
	flag := keepAttentionRow(t, e, hub, session, attentionLeadFlagPfx+AttentionReasonBlocked, "blocked", at.Add(2*time.Second), "flag-1")

	a := interventionOf(t, e, session, store.InterventionLeadQuestion, itoa(q1.Seq))
	if a.Status != store.InterventionOpen || a.Audience.Tier != store.TierHumanOnly || a.Severity != store.SeverityActionRequired {
		t.Fatalf("the question's intervention: %+v", a)
	}
	storeID, err := e.Store.HubInboxStoreID(ctx, hub)
	if err != nil || storeID == "" {
		t.Fatalf("the inbox store of %s: %q %v", hub, storeID, err)
	}
	if !a.SourceIs(hub, storeID, q1.Seq) || a.Source.Hub != hub || a.Source.Seq != q1.Seq {
		t.Fatalf("the question's source: %+v, want %s %s %d", a.Source, hub, storeID, q1.Seq)
	}
	if f := interventionOf(t, e, session, store.InterventionLeadFlag, itoa(flag.Seq)); f.Audience.EscalateAt != nil || f.Audience.Tier != store.TierOwnerThenHuman {
		t.Fatalf("the flag's intervention: %+v (a flag is non-escalating)", f)
	}

	// An entry of another Hub that happens to have the same seq is another
	// object: its reply resolves nothing here.
	e.resolveInterventionOfReply(ctx, session, store.HubInboxEntry{Seq: q2.Seq, HubKey: core.NewHubKey(fakeServer, other)}, at.Add(3*time.Second))
	// So is another seq of this Hub, and the seq of another store.
	e.resolveInterventionOfReply(ctx, session, store.HubInboxEntry{Seq: q2.Seq + 100, HubKey: core.NewHubKey(fakeServer, hub)}, at.Add(3*time.Second))
	for _, id := range []string{InterventionID(store.InterventionLeadQuestion, itoa(q1.Seq)), InterventionID(store.InterventionLeadQuestion, itoa(q2.Seq)),
		InterventionID(store.InterventionLeadFlag, itoa(flag.Seq))} {
		st, _, _ := e.Store.EpicStateOf(session)
		if x := st.Intervention(id); x == nil || x.Status != store.InterventionOpen {
			t.Fatalf("a reply to another object resolved %s: %+v", id, x)
		}
	}

	// A reply to the first question, by its source, resolves that one and no
	// other.
	e.resolveInterventionOfReply(ctx, session, q1, at.Add(4*time.Second))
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
	e.resolveInterventionOfReply(ctx, session, flag, at.Add(5*time.Second))
	if f := interventionOf(t, e, session, store.InterventionLeadFlag, itoa(flag.Seq)); f.Status != store.InterventionResolved || f.ResolvedReason != resolveDisposed {
		t.Fatalf("the flag after its reply: %+v", f)
	}
	// An occurrence recorded once is not opened again, even after it resolved.
	_, added, err := e.openIntervention(ctx, InterventionRequest{Session: session, Kind: store.InterventionLeadQuestion, Occurrence: itoa(q1.Seq),
		Source: &store.InterventionSource{Hub: hub, StoreID: storeID, Seq: q1.Seq}, At: at})
	if err != nil || added {
		t.Fatalf("reopening an occurrence: added %v %v", added, err)
	}
}

// Through the real send: a word to the Epic that names no entry leaves every
// question open; a reply names the entry it answers and resolves what that
// entry raised; a reply whose mailing fails resolves nothing, and the retry
// that mails it resolves it once, one change per thing that happened.
func TestAQuestionIsResolvedOnlyByAConfirmedReply(t *testing.T) {
	e, hub := relayWorld(t)
	ctx := context.Background()
	key := core.NewHubKey(fakeServer, hub)
	keep := func(dedupe string) store.HubInboxEntry {
		t.Helper()
		x, _, err := e.Store.AppendHubInbox(ctx, hub, store.HubInboxEntry{Epic: "session:e", HubKey: key, Kind: store.InboxAttention,
			Subject: attentionQuestion, Body: "Which branch?", By: "agy-05", DedupeKey: dedupe}, e.Now())
		if err != nil {
			t.Fatal(err)
		}
		e.noteInterventionOfAttention(ctx, "session:e", x)
		return x
	}
	q1, q2 := keep("ask-1"), keep("ask-2")
	open := func(what string) {
		t.Helper()
		for _, q := range []store.HubInboxEntry{q1, q2} {
			if x := interventionOf(t, e, "session:e", store.InterventionLeadQuestion, itoa(q.Seq)); x.Status != store.InterventionOpen {
				t.Fatalf("%s: %+v", what, x)
			}
		}
	}
	// A word to the Epic answers nothing (P1).
	if _, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, Session: "session:e", Body: "carry on", OpID: "word-1"}); err != nil {
		t.Fatal(err)
	}
	open("after an untargeted hub send")

	// A reply whose mailing fails answers nothing.
	real := e.AMQ
	e.AMQ = failingPost{Queue: real}
	if _, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q1.Seq, Body: "1. main", OpID: "answer-1"}); err == nil {
		t.Fatal("the reply was sent under a failing amq")
	}
	open("after a reply that failed to mail")
	e.AMQ = real

	// The same reply, sent: it answers q1 by its source, and leaves q2.
	res, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q1.Seq, Body: "1. main", OpID: "answer-1"})
	if err != nil || res.MsgID == "" || res.InReplyTo != q1.Seq {
		t.Fatalf("the reply: %+v %v", res, err)
	}
	if x := interventionOf(t, e, "session:e", store.InterventionLeadQuestion, itoa(q1.Seq)); x.Status != store.InterventionResolved || x.ResolvedReason != resolveAnswered {
		t.Fatalf("the answered question: %+v", x)
	}
	if x := interventionOf(t, e, "session:e", store.InterventionLeadQuestion, itoa(q2.Seq)); x.Status != store.InterventionOpen {
		t.Fatalf("answering the first question resolved the second: %+v", x)
	}
}

// A hand-back waits as an intervention until a newer one replaces it, and an
// amendment's resolves by its outcome.
func TestHandBackAndAmendmentInterventionsResolveByTheirOwnObject(t *testing.T) {
	e, session, hub := interventionWorld(t)
	ctx := context.Background()
	at := e.Now().UTC()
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

// An owner_then_human intervention is routed to its owner first: the ring
// says who heard it and why nobody did (route_reason), and every visible
// change of it is a change of the Epic's journal. Once the route proves no
// usable owner it escalates to the human queue — once per occurrence, whatever
// the later rings say — and the journal carries the escalation. A lead_flag,
// ratified non-escalating, never escalates for any route.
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
	changes := func() []store.JournalEntry {
		t.Helper()
		entries, _, _, err := e.Store.JournalSince(hub, before, 0)
		if err != nil {
			t.Fatal(err)
		}
		return entries
	}

	// The owner heard it: nothing escalates, the owner is recorded, and the
	// change is on the journal.
	e.noteInterventionRoute(ctx, row, ringOutcome{Status: ringDelivered, To: "claude-09", Route: routeOwnerHeard})
	it := interventionOf(t, e, session, store.InterventionLeadTurnError, itoa(row.Seq))
	if it.Audience.OwnerTarget != "claude-09" || it.Audience.RouteReason != routeOwnerHeard || it.Audience.EscalatedToHuman {
		t.Fatalf("after the owner heard it: %+v", it.Audience)
	}
	if got := changes(); len(got) != 1 || got[0].Event != "intervention_routed" || !slices.Equal(got[0].Updated, []string{errID}) {
		t.Fatalf("the journal after the owner heard it: %+v", got)
	}
	// Waiting for an Epic that is closing is not a missing owner; it is
	// recorded, and escalates nothing.
	e.noteInterventionRoute(ctx, row, ringOutcome{Status: ringWaiting, Route: routeEpicClosing})
	if it := interventionOf(t, e, session, store.InterventionLeadTurnError, itoa(row.Seq)); it.Audience.EscalatedToHuman || it.Audience.RouteReason != routeEpicClosing {
		t.Fatalf("an Epic closing escalated: %+v", it.Audience)
	}
	// A lookup that could not be read proves nothing either.
	e.noteInterventionRoute(ctx, row, ringOutcome{Status: ringWaiting, Route: routeLookupFailed})
	if it := interventionOf(t, e, session, store.InterventionLeadTurnError, itoa(row.Seq)); it.Audience.EscalatedToHuman || it.Audience.RouteReason != routeLookupFailed {
		t.Fatalf("a lookup that failed escalated: %+v", it.Audience)
	}
	// No owner can hear it: it escalates to the human queue.
	e.noteInterventionRoute(ctx, row, ringOutcome{Status: ringWaiting, Route: routeNoLiveOwner})
	it = interventionOf(t, e, session, store.InterventionLeadTurnError, itoa(row.Seq))
	if !it.Audience.EscalatedToHuman || it.Audience.RouteReason != routeNoLiveOwner || it.Audience.EscalateAt == nil {
		t.Fatalf("no owner, and it did not escalate: %+v", it.Audience)
	}
	all := changes()
	last := all[len(all)-1]
	if last.Event != "intervention_escalated" || !slices.Equal(last.Escalated, []string{errID}) {
		t.Fatalf("the journal after the escalation: %+v", all)
	}
	// A later route of the same occurrence never escalates it again, nor
	// notes a change the projection does not show.
	_, cursor, _, err := e.Store.JournalSince(hub, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	e.noteInterventionRoute(ctx, row, ringOutcome{Status: ringWaiting, Route: routeNoLiveOwner})
	e.noteInterventionRoute(ctx, row, ringOutcome{Status: ringDelivered, To: "claude-09", Route: routeOwnerHeard})
	if after := changes(); len(after) != len(all)+1 || after[len(after)-1].Event != "intervention_routed" {
		t.Fatalf("the journal after the later rings: %+v", after)
	}
	if _, at, _, err := e.Store.JournalSince(hub, 0, 0); err != nil || at < cursor {
		t.Fatalf("journal cursor %d, want at least %d: %v", at, cursor, err)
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

// An owner_then_human intervention still open when its ceiling has passed
// escalates then — on the Hub's sweep, even though its owner heard it and the
// delivered ring is settled — once, and the ceiling is never moved. An
// intervention with no ceiling (a flag) has none to pass.
func TestAnOwnerThenHumanInterventionEscalatesWhenItsTimeIsUp(t *testing.T) {
	e, session, hub := interventionWorld(t)
	ctx := context.Background()
	at := e.Now().UTC()
	row := keepAttentionRow(t, e, hub, session, attentionStandsStill, "stands still", at, "still-1")
	flag := keepAttentionRow(t, e, hub, session, attentionLeadFlagPfx+AttentionReasonBlocked, "blocked", at, "flag-1")
	it := interventionOf(t, e, session, store.InterventionStandstill, itoa(row.Seq))
	if it.Audience.EscalateAt == nil || !it.Audience.EscalateAt.Equal(at.Add(interventionEscalateAfter)) {
		t.Fatalf("the ceiling of a standstill: %+v", it.Audience)
	}
	key := core.NewHubKey(fakeServer, hub)
	// Still within the ceiling, and the owner heard it: no escalation.
	e.noteInterventionRoute(ctx, row, ringOutcome{Status: ringDelivered, To: "claude-09", Route: routeOwnerHeard})
	if err := e.escalateDueInterventions(ctx, key, at.Add(interventionEscalateAfter-time.Second)); err != nil {
		t.Fatal(err)
	}
	if it := interventionOf(t, e, session, store.InterventionStandstill, itoa(row.Seq)); it.Audience.EscalatedToHuman {
		t.Fatalf("escalated before its time: %+v", it.Audience)
	}
	// At the ceiling, the sweep escalates it, and notes the change.
	_, before, _, err := e.Store.JournalSince(hub, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	e.Now = func() time.Time { return at.Add(interventionEscalateAfter) }
	if err := e.escalateDueInterventions(ctx, key, e.Now()); err != nil {
		t.Fatal(err)
	}
	it = interventionOf(t, e, session, store.InterventionStandstill, itoa(row.Seq))
	if !it.Audience.EscalatedToHuman || !it.Audience.EscalateAt.Equal(at.Add(interventionEscalateAfter)) || it.Audience.OwnerTarget != "claude-09" {
		t.Fatalf("at its time: %+v", it.Audience)
	}
	got, _, _, err := e.Store.JournalSince(hub, before, 0)
	if err != nil || len(got) != 1 || got[0].Event != "intervention_escalated" || !slices.Equal(got[0].Escalated, []string{it.ID}) {
		t.Fatalf("the journal of the ceiling: %+v %v", got, err)
	}
	// A second sweep escalates nothing more and notes nothing more.
	if err := e.escalateDueInterventions(ctx, key, e.Now()); err != nil {
		t.Fatal(err)
	}
	if got2, _, _, _ := e.Store.JournalSince(hub, before, 0); len(got2) != 1 {
		t.Fatalf("a second sweep noted %d changes: %+v", len(got2), got2)
	}
	if f := interventionOf(t, e, session, store.InterventionLeadFlag, itoa(flag.Seq)); f.Audience.EscalatedToHuman {
		t.Fatalf("a flag escalated at the sweep: %+v", f)
	}
}

// An owner that Rex could not be asked about is not an absent owner: the ring
// persists the failed lookup as the route, escalates nothing, and a ring whose
// owner can be read again records what that ring found.
func TestALookupThatFailedIsNotAMissingOwner(t *testing.T) {
	e, session, hub := interventionWorld(t)
	ctx := context.Background()
	at := e.Now().UTC()
	row := keepAttentionRow(t, e, hub, session, attentionLeadError, "the lead's turn failed", at, "err-1")
	term := e.Rex.(*fakeTerm)
	term.inspectErr = errors.New("rex timed out")
	out, err := e.ringEntry(ctx, row, false)
	if err == nil {
		t.Fatal("the ring reported no failure though Rex could not be read")
	}
	if out.Route != routeLookupFailed {
		t.Fatalf("the route of a failed lookup: %+v", out)
	}
	it := interventionOf(t, e, session, store.InterventionLeadTurnError, itoa(row.Seq))
	if it.Audience.EscalatedToHuman || it.Audience.RouteReason != routeLookupFailed {
		t.Fatalf("a failed lookup escalated: %+v", it.Audience)
	}
	// Rex reads again, and the owner hears it: the route says so.
	term.inspectErr = nil
	if out, err := e.ringEntry(ctx, row, false); err != nil {
		t.Fatalf("the ring after Rex recovered: %+v %v", out, err)
	}
	it = interventionOf(t, e, session, store.InterventionLeadTurnError, itoa(row.Seq))
	if it.Audience.RouteReason != routeOwnerHeard || it.Audience.OwnerTarget != "claude-09" {
		t.Fatalf("the route after Rex recovered: %+v", it.Audience)
	}
}

// A publish that failed leaves the change pending, and the next attempt —
// an operator replaying the same call, not a new change — makes it good: the
// journal gets it once, the outbox empties, and no intervention is opened
// twice.
func TestAPendingChangeIsPublishedAfterAFailedPublish(t *testing.T) {
	e, session, hub := interventionWorld(t)
	ctx := context.Background()
	at := e.Now().UTC()
	real := publishEpicState
	failed := errors.New("the journal could not be written")
	publishEpicState = func(ctx context.Context, s store.Store, id string) (int, error) { return 0, failed }
	t.Cleanup(func() { publishEpicState = real })

	x, _, err := e.Store.AppendHubInbox(ctx, hub, store.HubInboxEntry{Epic: session, HubKey: core.NewHubKey(fakeServer, hub), Kind: store.InboxAttention,
		Subject: attentionQuestion, Body: "Which one?", By: "codex-01", DedupeKey: "ask-1"}, at)
	if err != nil {
		t.Fatal(err)
	}
	e.noteInterventionOfAttention(ctx, session, x)
	st, _, err := e.Store.EpicStateOf(session)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Interventions) != 1 || len(st.PendingOutbox) != 1 {
		t.Fatalf("after the failed publish: %+v", st)
	}
	if _, cursor, _, _ := e.Store.JournalSince(hub, 0, 0); cursor != 0 {
		t.Fatalf("the journal got what the publish failed to write: cursor %d", cursor)
	}
	// The operator's retry: the same row, already there, recorded again.
	publishEpicState = real
	e.noteInterventionOfAttention(ctx, session, x)
	st, _, err = e.Store.EpicStateOf(session)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Interventions) != 1 || len(st.PendingOutbox) != 0 {
		t.Fatalf("after the retry: %+v", st)
	}
	got, cursor, _, err := e.Store.JournalSince(hub, 0, 0)
	if err != nil || cursor != 1 || len(got) != 1 || got[0].Event != "intervention_opened" || !slices.Equal(got[0].Opened, []string{st.Interventions[0].ID}) {
		t.Fatalf("the journal after the retry: %+v %v", got, err)
	}
}

// A continuous fault of the lead's turn is one intervention for the whole
// unrecovered segment, however many raw reports the segment makes — each its
// own row and its own seq, all of them routed to the one occurrence; the
// segment ends when the lead's marks are cleared by a new turn, and a fault
// after that, or of another lead, is a segment of its own.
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
	if len(errors) != 1 || errors[0].ID != InterventionID(store.InterventionLeadTurnError, itoa(first.Seq)) ||
		errors[0].Source == nil || errors[0].Source.Seq != first.Seq ||
		errors[0].Severity != store.SeverityActionRequired || errors[0].Audience.Tier != store.TierOwnerThenHuman {
		t.Fatalf("the segment's error intervention: %+v (second report was %d)", errors, second.Seq)
	}
	if len(limits) != 1 || limits[0].ID != InterventionID(store.InterventionLeadTurnLimit, itoa(limit.Seq)) {
		t.Fatalf("the limit's intervention: %+v", limits)
	}
	// A later report of the same segment routes its own row to that one
	// occurrence: the route of the segment is the route of its last report.
	e.noteInterventionRoute(ctx, second, ringOutcome{Status: ringWaiting, Route: routeNoLiveOwner})
	seg := interventionOf(t, e, session, store.InterventionLeadTurnError, itoa(first.Seq))
	if seg.Audience.RouteReason != routeNoLiveOwner || !seg.Audience.EscalatedToHuman || seg.ID != errors[0].ID {
		t.Fatalf("the segment after its second report: %+v", seg)
	}
	// The lead turns again: the error segment of that lead recovers, the
	// limit's stays until its own mark clears.
	e.resolveFaultInterventions(ctx, session, "codex-01", e.incarnationOf("codex-01"), at.Add(2*time.Minute))
	if x := interventionOf(t, e, session, store.InterventionLeadTurnError, itoa(first.Seq)); x.Status != store.InterventionResolved ||
		x.ResolvedReason != resolveRecovered || x.ResolvedAt == nil {
		t.Fatalf("after the lead turned: %+v", x)
	}
	if x := interventionOf(t, e, session, store.InterventionLeadTurnLimit, itoa(limit.Seq)); x.Status != store.InterventionResolved {
		t.Fatalf("the limit after a recovery: %+v", x)
	}
	// A new fault after the recovery is a segment of its own.
	third := keepAttentionRow(t, e, hub, session, attentionLeadError, "turn failed at t3", at.Add(3*time.Minute), "err-3")
	if x := interventionOf(t, e, session, store.InterventionLeadTurnError, itoa(third.Seq)); x.Status != store.InterventionOpen {
		t.Fatalf("the new segment: %+v", x)
	}
	// A recovery of another lead's process leaves this segment open.
	e.resolveFaultInterventions(ctx, session, "codex-01", "1:2", at.Add(4*time.Minute))
	if x := interventionOf(t, e, session, store.InterventionLeadTurnError, itoa(third.Seq)); x.Status != store.InterventionOpen {
		t.Fatalf("another process's recovery closed the segment: %+v", x)
	}
}

// Reviving an Epic whose lead is back resolves what the lead before it left:
// the departure, and any fault of its turns — a new lead's fault is its own
// segment, not the stale one.
func TestReviveResolvesTheDepartedInterventionAndTheOldLeadsFault(t *testing.T) {
	e, session, hub := interventionWorld(t)
	ctx := context.Background()
	at := e.Now().UTC()
	left := keepAttentionRow(t, e, hub, session, attentionLeadLeft, "the lead left", at, "left-1")
	fault := keepAttentionRow(t, e, hub, session, attentionLeadError, "the lead's turn failed", at, "err-1")
	if x := interventionOf(t, e, session, store.InterventionLeadDeparted, itoa(left.Seq)); x.Status != store.InterventionOpen {
		t.Fatalf("the departure: %+v", x)
	}
	if x := interventionOf(t, e, session, store.InterventionLeadTurnError, itoa(fault.Seq)); x.Status != store.InterventionOpen {
		t.Fatalf("the fault: %+v", x)
	}
	e.resolveFaultInterventions(ctx, session, "", "", at.Add(time.Minute))
	e.resolveDepartedOnRevive(ctx, session, at.Add(time.Minute))
	if x := interventionOf(t, e, session, store.InterventionLeadDeparted, itoa(left.Seq)); x.Status != store.InterventionResolved || x.ResolvedReason != resolveTakenOver {
		t.Fatalf("the departure after the revive: %+v", x)
	}
	if x := interventionOf(t, e, session, store.InterventionLeadTurnError, itoa(fault.Seq)); x.Status != store.InterventionResolved || x.ResolvedReason != resolveRecovered {
		t.Fatalf("the old lead's fault after the revive: %+v", x)
	}
	// The lead's next fault is a segment of its own.
	next := keepAttentionRow(t, e, hub, session, attentionLeadError, "turn failed again", at.Add(2*time.Minute), "err-2")
	if x := interventionOf(t, e, session, store.InterventionLeadTurnError, itoa(next.Seq)); x.Status != store.InterventionOpen || x.ID != InterventionID(store.InterventionLeadTurnError, itoa(next.Seq)) {
		t.Fatalf("the fault after the revive: %+v", x)
	}
}

// consumer is a consumer of the projection, holding what it has read: the
// Epics by session id and the Hub journal cursor it read them through. Its
// one rule is the contract of `hub watch`: a change whose rev is not newer
// than the revision the consumer holds of that Epic is one it already has
// (the snapshot it took committed before its publish), so it adds nothing; a
// change that is newer is made good by re-reading that Epic (`corex epic
// state <session>`), whose revision is the state it shows.
type consumer struct {
	e      Env
	hub    string
	views  map[string]EpicStateView
	cursor int64
}

// apply reads the changes after the cursor (at most limit of them, 0 for
// all), takes what the contract says to take, and returns the changes it
// passed over as already held.
func (c *consumer) apply(t *testing.T, limit int) (refetched, held []store.JournalEntry) {
	t.Helper()
	w, err := c.e.WatchHub(context.Background(), userEnv, HubWatchRequest{Hub: c.hub, Since: c.cursor, Limit: limit})
	if err != nil || w.Gap {
		t.Fatalf("the changes after %d: %+v %v", c.cursor, w, err)
	}
	for _, ch := range w.Changes {
		if v, ok := c.views[ch.Session]; ok && ch.Rev <= v.StateSeq {
			held = append(held, ch)
			continue
		}
		refetched = append(refetched, ch)
		v, err := c.e.EpicStateOf(ch.Session)
		if err != nil {
			delete(c.views, ch.Session)
			continue
		}
		c.views[ch.Session] = v
	}
	c.cursor = w.NextCursor
	return refetched, held
}

// sameViews reports whether two projections show the same Epics, with the
// same revisions and interventions, whatever the time of the read.
func sameViews(a, b map[string]EpicStateView) bool {
	norm := func(v EpicStateView) EpicStateView {
		v.AsOf = time.Time{}
		return v
	}
	if len(a) != len(b) {
		return false
	}
	for k, x := range a {
		y, ok := b[k]
		if !ok || !reflect.DeepEqual(norm(x), norm(y)) {
			return false
		}
	}
	return true
}

// The snapshot names the cursor it was taken at, the changes after that
// cursor are the very next ones in journal order, a cursor the journal cannot
// honour is a gap with no changes, and a consumer following the contract
// (consumer.apply) holds the projection a fresh snapshot shows — through a
// change published after its snapshot, a change whose rev the snapshot
// already has, an Epic the snapshot did not hold, a route change and an
// escalation — with the pages it is given.
func TestEpicStateSnapshotAndHubWatch(t *testing.T) {
	e, session, hub := interventionWorld(t)
	ctx := context.Background()
	at := e.Now().UTC()
	key := core.NewHubKey(fakeServer, hub)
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
	// carries the change, with the revision of the state that made it.
	q := keepAttentionRow(t, e, hub, session, attentionQuestion, "Which one?", at, "ask-1")
	s1 := snap()
	if s1.Total != 1 || s1.Cursor != 1 || len(s1.Items[0].Interventions) != 1 || s1.Items[0].Interventions[0].ID != InterventionID(store.InterventionLeadQuestion, itoa(q.Seq)) {
		t.Fatalf("after one question: %+v", s1)
	}
	w1 := watch(s0.Cursor)
	if w1.Gap || len(w1.Changes) != 1 || w1.NextCursor != 1 || w1.Changes[0].Session != session || w1.Changes[0].Kind != store.JournalUpsert ||
		!slices.Equal(w1.Changes[0].Opened, []string{s1.Items[0].Interventions[0].ID}) || w1.Changes[0].Rev != s1.Items[0].StateSeq {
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
	e.resolveInterventionOfReply(ctx, session, q, at.Add(time.Minute))
	s2 := snap()
	if s2.Cursor != 2 || s2.Items[0].Interventions[0].Status != store.InterventionResolved || s2.Items[0].Interventions[0].ResolvedReason != resolveAnswered {
		t.Fatalf("after the answer: %+v", s2)
	}
	w2 := watch(s1.Cursor)
	if w2.Gap || len(w2.Changes) != 1 || w2.Changes[0].Seq != 2 || len(w2.Changes[0].Resolved) != 1 ||
		w2.Changes[0].Resolved[0].ID != s2.Items[0].Interventions[0].ID || w2.Changes[0].Resolved[0].Reason != resolveAnswered {
		t.Fatalf("the change of the answer: %+v", w2)
	}

	// A consumer that read the first snapshot and follows the contract holds
	// the later projection, one page of one change at a time.
	c := consumerAt(t, e, hub, s1)
	if refetched, held := c.apply(t, 1); len(refetched) != 1 || len(held) != 0 {
		t.Fatalf("the answer's change: refetched %+v held %+v", refetched, held)
	}
	if !sameViews(c.views, map[string]EpicStateView{session: s2.Items[0]}) || c.cursor != s2.Cursor {
		t.Fatalf("the consumer after the answer: %+v at %d", c.views, c.cursor)
	}

	// A change committed but not yet published is already in the snapshot
	// taken after it: the consumer's snapshot holds the newer revision, and
	// when the publish comes the change is one it already has.
	real := publishEpicState
	publishEpicState = func(context.Context, store.Store, string) (int, error) { return 0, errors.New("the journal is down") }
	t.Cleanup(func() { publishEpicState = real })
	still := keepAttentionRow(t, e, hub, session, attentionStandsStill, "stands still", at.Add(2*time.Minute), "still-1")
	publishEpicState = real
	s3 := snap()
	if s3.Cursor != 2 || s3.Items[0].StateSeq != s2.Items[0].StateSeq+1 || len(s3.Items[0].Interventions) != 2 {
		t.Fatalf("the snapshot with a change pending: %+v", s3)
	}
	// The consumer holding s2 has read the changes through cursor 2; the
	// pending change is not in the journal yet.
	if refetched, held := c.apply(t, 0); len(refetched) != 0 || len(held) != 0 || c.cursor != 2 {
		t.Fatalf("changes before the publish: refetched %+v held %+v cursor %d", refetched, held, c.cursor)
	}
	// The publish makes it good: the standstill's own open, at the
	// revision of the state that holds it.
	if err := e.publishPendingNow(ctx, still.Epic); err != nil {
		t.Fatal(err)
	}
	w3 := watch(s2.Cursor)
	if w3.Gap || len(w3.Changes) != 1 || w3.Changes[0].Rev != s3.Items[0].StateSeq || w3.Changes[0].Session != session {
		t.Fatalf("the changes of the pending publish: %+v", w3)
	}
	// A consumer whose snapshot already has that revision (it was taken
	// after the commit, before the publish) passes the change over as one it
	// already has, and its projection is the snapshot's.
	c = consumerAt(t, e, hub, s3)
	if refetched, held := c.apply(t, 0); len(refetched) != 0 || len(held) != 1 || c.cursor != w3.NextCursor {
		t.Fatalf("the delayed change: refetched %+v held %+v cursor %d", refetched, held, c.cursor)
	}
	if !sameViews(c.views, map[string]EpicStateView{session: s3.Items[0]}) {
		t.Fatalf("the consumer after the delayed change: %+v", c.views)
	}
	// A consumer that had read up to s2 (rev 2) refetches on the change and
	// holds the snapshot's projection.
	old := consumerAt(t, e, hub, s2)
	if refetched, _ := old.apply(t, 0); len(refetched) != 1 {
		t.Fatalf("an older consumer refetched %+v", refetched)
	}
	if !sameViews(old.views, map[string]EpicStateView{session: s3.Items[0]}) {
		t.Fatalf("the older consumer after the change: %+v", old.views)
	}

	// A route change and an escalation are changes of the journal too: the
	// consumer refetches on each and holds what the projection shows.
	e.noteInterventionRoute(ctx, still, ringOutcome{Status: ringDelivered, To: "claude-09", Route: routeOwnerHeard})
	refetched, _ := c.apply(t, 0)
	if len(refetched) != 1 || refetched[0].Event != "intervention_routed" || !slices.Equal(refetched[0].Updated, []string{InterventionID(store.InterventionStandstill, itoa(still.Seq))}) {
		t.Fatalf("the route's change: %+v", refetched)
	}
	e.noteInterventionRoute(ctx, still, ringOutcome{Status: ringWaiting, Route: routeNoLiveOwner})
	refetched, _ = c.apply(t, 0)
	if len(refetched) != 1 || refetched[0].Event != "intervention_escalated" || refetched[0].Rev <= s3.Items[0].StateSeq {
		t.Fatalf("the escalation's change: %+v", refetched)
	}
	if s4 := snap(); !sameViews(c.views, map[string]EpicStateView{session: s4.Items[0]}) {
		t.Fatalf("after the escalation: consumer %+v, snapshot %+v", c.views, s4.Items[0])
	}

	// An Epic the consumer's snapshot did not hold is added by its first
	// change: nothing of it is behind the cursor.
	other := "session:other"
	if err := e.Store.PutEpicLifecycle(store.EpicLifecycle{SessionID: other, Server: fakeServer, Hub: key, State: store.EpicOpened}); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.PutLink(core.Link{Hub: key, Epic: core.SessionKey{Server: fakeServer, SessionID: other}}); err != nil {
		t.Fatal(err)
	}
	row := keepAttentionRow(t, e, hub, other, attentionLeadError, "the lead's turn failed", at.Add(3*time.Minute), "err-1")
	refetched, _ = c.apply(t, 0)
	if len(refetched) != 1 || refetched[0].Session != other || !slices.Equal(refetched[0].Opened, []string{InterventionID(store.InterventionLeadTurnError, itoa(row.Seq))}) {
		t.Fatalf("the absent Epic's first change: %+v", refetched)
	}
	s5 := snap()
	want := map[string]EpicStateView{}
	for _, v := range s5.Items {
		want[v.SessionID] = v
	}
	if !sameViews(c.views, want) {
		t.Fatalf("after the absent Epic: consumer %+v", c.views)
	}
}

// consumerAt is a consumer holding snap and the cursor it was taken at.
func consumerAt(t *testing.T, e Env, hub string, snap EpicStatesResult) *consumer {
	t.Helper()
	c := &consumer{e: e, hub: hub, views: map[string]EpicStateView{}, cursor: snap.Cursor}
	for _, v := range snap.Items {
		c.views[v.SessionID] = v
	}
	return c
}

// publishPendingNow publishes the Epic's pending outbox as its writer would.
func (e Env) publishPendingNow(ctx context.Context, session string) error {
	_, err := publishEpicState(ctx, e.Store, session)
	return err
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// An Epic linked to two Hubs publishes its changes to both: the snapshot of
// the second Hub holds the Epic (epicOfHub), and its journal carries the
// changes, its cursor moving with them.
func TestAnEpicOfTwoHubsChangesBothJournals(t *testing.T) {
	e, session, hubA := interventionWorld(t)
	ctx := context.Background()
	hubB := physical(t, t.TempDir())
	keyB := core.NewHubKey(fakeServer, hubB)
	if err := e.Store.PutLink(core.Link{Hub: keyB, Epic: core.SessionKey{Server: fakeServer, SessionID: session}}); err != nil {
		t.Fatal(err)
	}
	before, err := e.EpicStates(ctx, userEnv, EpicStateRequest{All: true, Hub: hubB})
	if err != nil || before.Total != 0 || before.Cursor != 0 {
		t.Fatalf("the second Hub before the change: %+v %v", before, err)
	}
	q := keepAttentionRow(t, e, hubA, session, attentionQuestion, "Which one?", e.Now().UTC(), "ask-1")
	after, err := e.EpicStates(ctx, userEnv, EpicStateRequest{All: true, Hub: hubB})
	if err != nil || after.Total != 1 || after.Cursor != 1 || after.Items[0].SessionID != session {
		t.Fatalf("the second Hub after the change: %+v %v", after, err)
	}
	w, err := e.WatchHub(ctx, userEnv, HubWatchRequest{Hub: hubB, Since: 0})
	if err != nil || w.Gap || len(w.Changes) != 1 || !slices.Equal(w.Changes[0].Opened, []string{InterventionID(store.InterventionLeadQuestion, itoa(q.Seq))}) {
		t.Fatalf("the second Hub's changes: %+v %v", w, err)
	}
	// The first Hub's journal carries the same change at its own cursor.
	wA, err := e.WatchHub(ctx, userEnv, HubWatchRequest{Hub: hubA, Since: 0})
	if err != nil || wA.Gap || len(wA.Changes) != 1 || wA.Changes[0].OutSeq != w.Changes[0].OutSeq || wA.Changes[0].Event != "intervention_opened" {
		t.Fatalf("the first Hub's changes: %+v %v", wA, err)
	}
}
