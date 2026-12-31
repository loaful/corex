package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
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
	// A row whose publish fails is the row's to keep and the sweep's to make
	// good (a hook reports it again), so the failure is logged, not fatal.
	if err := e.noteInterventionOfAttention(context.Background(), session, x); err != nil {
		t.Logf("%v", err)
	}
	return x
}

// sourceOfRow is the source of x, a row of its Hub's inbox (rowSource).
func sourceOfRow(t *testing.T, x store.HubInboxEntry) store.InterventionSource {
	t.Helper()
	src, ok := rowSource(x)
	if !ok {
		t.Fatalf("inbox entry %d of %q carries no store id", x.Seq, x.HubKey)
	}
	return src
}

// rowOccurrence is the occurrence id of the intervention the row x raises.
func rowOccurrence(t *testing.T, x store.HubInboxEntry) string {
	t.Helper()
	return sourceOfRow(t, x).Key()
}

// rowIntervention is the intervention of kind the row x raises.
func rowIntervention(t *testing.T, e Env, session, kind string, x store.HubInboxEntry) store.Intervention {
	t.Helper()
	return interventionOf(t, e, session, kind, rowOccurrence(t, x))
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

	a := rowIntervention(t, e, session, store.InterventionLeadQuestion, q1)
	if a.Status != store.InterventionOpen || a.Audience.Tier != store.TierHumanOnly || a.Severity != store.SeverityActionRequired {
		t.Fatalf("the question's intervention: %+v", a)
	}
	src := sourceOfRow(t, q1)
	if len(a.Sources) != 1 || !a.HasSource(src.Hub, src.StoreID, src.Seq) || a.ID != InterventionID(store.InterventionLeadQuestion, src.Key()) {
		t.Fatalf("the question's source: %+v in %q", a.Sources, a.ID)
	}
	if f := rowIntervention(t, e, session, store.InterventionLeadFlag, flag); f.Audience.EscalateAt != nil || f.Audience.Tier != store.TierOwnerThenHuman {
		t.Fatalf("the flag's intervention: %+v (a flag is non-escalating)", f)
	}

	// An entry of another Hub that happens to have the same seq is another
	// object: its reply resolves nothing here.
	foreign := store.HubInboxEntry{Seq: q2.Seq, HubKey: core.NewHubKey(fakeServer, other), StoreID: src.StoreID}
	e.resolveInterventionOfReply(ctx, session, foreign, at.Add(3*time.Second))
	// So is another seq of this Hub, and the seq of another store.
	e.resolveInterventionOfReply(ctx, session, withSeq(q2, q2.Seq+100), at.Add(3*time.Second))
	e.resolveInterventionOfReply(ctx, session, withStore(q2, "another-store"), at.Add(3*time.Second))
	for _, x := range []store.HubInboxEntry{q1, q2, flag} {
		if got := rowIntervention(t, e, session, kindOfRow(x), x); got.Status != store.InterventionOpen {
			t.Fatalf("a reply to another object resolved %s: %+v", got.ID, got)
		}
	}

	// A reply to the first question, by its source, resolves that one and no
	// other.
	e.resolveInterventionOfReply(ctx, session, q1, at.Add(4*time.Second))
	r1 := rowIntervention(t, e, session, store.InterventionLeadQuestion, q1)
	if r1.Status != store.InterventionResolved || r1.ResolvedReason != resolveAnswered || r1.ResolvedAt == nil || !r1.ResolvedAt.Equal(at.Add(4*time.Second)) {
		t.Fatalf("the answered question: %+v", r1)
	}
	if r2 := rowIntervention(t, e, session, store.InterventionLeadQuestion, q2); r2.Status != store.InterventionOpen {
		t.Fatalf("answering the first question resolved the second: %+v", r2)
	}
	if f := rowIntervention(t, e, session, store.InterventionLeadFlag, flag); f.Status != store.InterventionOpen {
		t.Fatalf("answering a question disposed of the flag: %+v", f)
	}
	// A reply to the flag is its disposition.
	e.resolveInterventionOfReply(ctx, session, flag, at.Add(5*time.Second))
	if f := rowIntervention(t, e, session, store.InterventionLeadFlag, flag); f.Status != store.InterventionResolved || f.ResolvedReason != resolveDisposed {
		t.Fatalf("the flag after its reply: %+v", f)
	}
	// An occurrence recorded once is not opened again, even after it resolved.
	q1src := sourceOfRow(t, q1)
	_, added, err := e.openIntervention(ctx, InterventionRequest{Session: session, Kind: store.InterventionLeadQuestion, Occurrence: rowOccurrence(t, q1),
		Source: &q1src, At: at})
	if err != nil || added {
		t.Fatalf("reopening an occurrence: added %v %v", added, err)
	}
}

func kindOfRow(x store.HubInboxEntry) string {
	if k, ok := interventionOfAttention(x.Subject); ok {
		return k
	}
	return ""
}

func withSeq(x store.HubInboxEntry, seq int64) store.HubInboxEntry { x.Seq = seq; return x }
func withStore(x store.HubInboxEntry, id string) store.HubInboxEntry {
	x.StoreID = id
	return x
}

// Two Hubs can each keep an entry at seq 1 for one Epic: the occurrence of an
// intervention is its source (Hub, store, seq), so both questions are
// interventions of their own and each is answered by its own entry. A store
// that started over numbers its first entry 1 again: that is another source,
// and another intervention.
func TestTwoSourcesNeverShareAnOccurrence(t *testing.T) {
	e, session, hubA := interventionWorld(t)
	ctx := context.Background()
	at := e.Now().UTC()
	hubB := physical(t, t.TempDir())
	if err := e.Store.PutLink(core.Link{Hub: core.NewHubKey(fakeServer, hubB), Epic: core.SessionKey{Server: fakeServer, SessionID: session}}); err != nil {
		t.Fatal(err)
	}
	qA := keepAttentionRow(t, e, hubA, session, attentionQuestion, "From A?", at, "ask-a")
	qB := keepAttentionRow(t, e, hubB, session, attentionQuestion, "From B?", at, "ask-b")
	if qA.Seq != 1 || qB.Seq != 1 {
		t.Fatalf("the two rows: %d and %d", qA.Seq, qB.Seq)
	}
	if rowOccurrence(t, qA) == rowOccurrence(t, qB) {
		t.Fatalf("two Hubs' seq 1 share an occurrence: %q", rowOccurrence(t, qA))
	}
	a, b := rowIntervention(t, e, session, store.InterventionLeadQuestion, qA), rowIntervention(t, e, session, store.InterventionLeadQuestion, qB)
	if a.ID == b.ID || a.Summary != "From A?" || b.Summary != "From B?" {
		t.Fatalf("the two questions: %+v %+v", a, b)
	}
	// B's reply answers B's question alone.
	e.resolveInterventionOfReply(ctx, session, qB, at.Add(time.Minute))
	if x := rowIntervention(t, e, session, store.InterventionLeadQuestion, qB); x.Status != store.InterventionResolved || x.ResolvedReason != resolveAnswered {
		t.Fatalf("B's question after B's reply: %+v", x)
	}
	if x := rowIntervention(t, e, session, store.InterventionLeadQuestion, qA); x.Status != store.InterventionOpen {
		t.Fatalf("B's reply answered A's question: %+v", x)
	}
	// A store that began again (its log and record gone) numbers 1 again: the
	// row it gives is another source, and a question of its own.
	if err := os.RemoveAll(filepath.Dir(e.Paths.HubInboxPath(hubA))); err != nil {
		t.Fatal(err)
	}
	again := keepAttentionRow(t, e, hubA, session, attentionQuestion, "From A again?", at.Add(2*time.Minute), "ask-a2")
	if again.Seq != 1 || rowOccurrence(t, again) == rowOccurrence(t, qA) {
		t.Fatalf("the new store's seq %d: occurrence %q, was %q", again.Seq, rowOccurrence(t, again), rowOccurrence(t, qA))
	}
	if x := rowIntervention(t, e, session, store.InterventionLeadQuestion, again); x.Status != store.InterventionOpen || x.Summary != "From A again?" {
		t.Fatalf("the new store's question: %+v", x)
	}
}

// Through the real send: a word to the Epic that names no entry leaves every
// question open; a reply names the entry it answers and resolves what that
// entry raised; a reply whose mailing fails resolves nothing, and the retry
// that mails it resolves it once. A reply whose resolution could not be
// written is made good by the retry too, though its receipt says it was sent.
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
		if err := e.noteInterventionOfAttention(ctx, "session:e", x); err != nil {
			t.Fatal(err)
		}
		return x
	}
	q1, q2 := keep("ask-1"), keep("ask-2")
	open := func(what string) {
		t.Helper()
		for _, q := range []store.HubInboxEntry{q1, q2} {
			if x := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q); x.Status != store.InterventionOpen {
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
	if x := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q1); x.Status != store.InterventionResolved || x.ResolvedReason != resolveAnswered {
		t.Fatalf("the answered question: %+v", x)
	}
	if x := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q2); x.Status != store.InterventionOpen {
		t.Fatalf("answering the first question resolved the second: %+v", x)
	}

	// A reply whose claim the state cannot take sends nothing: the claim is
	// the answer's, committed before the reply is kept or mailed.
	dir := e.Paths.SessionDir("session:e")
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	before, _ := e.Store.HubInbox(hub)
	if _, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q2.Seq, Body: "main", OpID: "answer-2"}); err == nil {
		t.Fatal("a reply whose claim could not be committed was sent")
	}
	if after, _ := e.Store.HubInbox(hub); len(after) != len(before) {
		t.Fatalf("a reply whose claim could not be committed was kept: %+v", after)
	}
	if x := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q2); x.Status != store.InterventionOpen || x.Answer != nil {
		t.Fatalf("a reply with no claim answered q2: %+v", x)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	// A reply delivered whose resolution the state lost (a crash between the
	// delivery record and the resolution): the same op id's replay of the
	// delivered reply answers q2.
	res2, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q2.Seq, Body: "main", OpID: "answer-2"})
	if err != nil || res2.MsgID == "" || !res2.Claimed || res2.Claim != claimConfirmed {
		t.Fatalf("the reply to q2: %+v %v", res2, err)
	}
	if x := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q2); x.Status != store.InterventionResolved || x.Answer == nil {
		t.Fatalf("q2 after its reply: %+v", x)
	}
	q2ID := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q2).ID
	if _, err := e.Store.CommitEpicState(ctx, "session:e", e.Now(), func(st *store.EpicState) error {
		it := st.Intervention(q2ID)
		it.Status, it.ResolvedAt, it.ResolvedReason = store.InterventionOpen, nil, ""
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if x := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q2); x.Status != store.InterventionOpen {
		t.Fatalf("the rewound state: %+v", x)
	}
	again, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q2.Seq, Body: "main", OpID: "answer-2"})
	if err != nil || !again.Replayed || again.MsgID != res2.MsgID || again.Claim != claimConfirmed || !again.Claimed {
		t.Fatalf("the replay of the delivered reply: %+v %v", again, err)
	}
	if x := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q2); x.Status != store.InterventionResolved || x.ResolvedReason != resolveAnswered {
		t.Fatalf("q2 after the replay of its reply: %+v", x)
	}
}

// A hand-back waits as an intervention until a newer one replaces it, and an
// amendment's resolves by its outcome.
func TestHandBackAndAmendmentInterventionsResolveByTheirOwnObject(t *testing.T) {
	e, session, hub := interventionWorld(t)
	ctx := context.Background()
	at := e.Now().UTC()
	e.noteHandBackIntervention(ctx, session, store.HandBackRef{Seq: 1, Digest: "sha256:a", By: "codex-01", At: at}, nil, at)
	e.noteHandBackIntervention(ctx, session, store.HandBackRef{Seq: 2, Digest: "sha256:b", By: "codex-01", At: at.Add(time.Minute)}, nil, at.Add(time.Minute))
	h1 := interventionOf(t, e, session, store.InterventionHandBack, "1")
	if h1.Status != store.InterventionResolved || h1.ResolvedReason != resolveSuperseded {
		t.Fatalf("the first hand-back: %+v", h1)
	}
	if h2 := interventionOf(t, e, session, store.InterventionHandBack, "2"); h2.Status != store.InterventionOpen || h2.HandBackSeq != 2 ||
		h2.Audience.Tier != store.TierHumanOnly {
		t.Fatalf("the second hand-back: %+v", h2)
	}

	if _, err := e.Store.PutGrant(store.Grant{Asked: "go", RelayedBy: "claude-09", RelayedRole: core.GrantRolePersonal, RelayedAt: at, SessionID: session}); err != nil {
		t.Fatal(err)
	}
	chain, _, err := e.Store.GrantChain(session)
	if err != nil {
		t.Fatal(err)
	}
	head := chain.Head()
	a := store.Amendment{AmID: "am-1", SessionID: session, HubDir: hub, BaseRevision: head.Revision, BaseGrantSHA256: head.SHA256,
		Words: "also cover logout", ProposedAt: at.Add(2 * time.Minute)}.Sealed()
	if err := e.Store.PutAmendment(a, nil); err != nil {
		t.Fatal(err)
	}
	occ := amendmentOccurrence(hub, "am-1")
	if err := e.reconcileAmendments(ctx, session, at.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if x := interventionOf(t, e, session, store.InterventionAmendment, occ); x.Status != store.InterventionOpen || x.AmendID != "am-1" {
		t.Fatalf("the proposed amendment: %+v", x)
	}
	if err := e.Store.PutRevision(store.Revision{
		Revision: 2, SessionID: session,
		Supersedes: store.Supersedes{Revision: head.Revision, Path: head.Path, SHA256: head.SHA256},
		Proposal:   a,
		Approval:   &store.Approval{ApprovedVia: store.ApprovedHumanGate, ApprovedAt: at.Add(3 * time.Minute)},
	}, nil, ""); err != nil {
		t.Fatal(err)
	}
	if err := e.reconcileAmendments(ctx, session, at.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if x := interventionOf(t, e, session, store.InterventionAmendment, occ); x.Status != store.InterventionResolved || x.ResolvedReason != resolveApproved {
		t.Fatalf("the approved amendment: %+v", x)
	}
	if st, _, err := e.Store.EpicStateOf(session); err != nil || st.GrantRevision != 2 {
		t.Fatalf("grant revision after approval: %+v %v", st, err)
	}
}

// Closing an Epic resolves every open intervention of it, keeping what was
// recorded: closing ends what waited. A question a kept hand-back already
// superseded stays superseded, and the hand-back itself is what the close
// ends.
func TestClosingAnEpicResolvesItsInterventions(t *testing.T) {
	e, session, hub := interventionWorld(t)
	ctx := context.Background()
	at := e.Now().UTC()
	q := keepAttentionRow(t, e, hub, session, attentionQuestion, "Which one?", at, "ask-1")
	e.noteHandBackIntervention(ctx, session, store.HandBackRef{Seq: 1, Digest: "sha256:a", By: "codex-01", At: at}, nil, at)
	lc, _, err := e.Store.EpicLifecycle(session)
	if err != nil {
		t.Fatal(err)
	}
	lc.SessionID, lc.State = session, store.EpicClosed
	if err := e.Store.PutEpicLifecycle(lc); err != nil {
		t.Fatal(err)
	}
	if err := e.projectLifecycle(ctx, session, at.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	st, _, _ := e.Store.EpicStateOf(session)
	if len(st.Interventions) != 2 {
		t.Fatalf("the interventions: %+v", st.Interventions)
	}
	want := map[string]string{
		InterventionID(store.InterventionLeadQuestion, sourceOfRow(t, q).Key()): resolveSuperseded,
		InterventionID(store.InterventionHandBack, "1"):                         resolveClosed,
	}
	for _, x := range st.Interventions {
		if x.Status != store.InterventionResolved || x.ResolvedReason != want[x.ID] {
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
	errID := rowInterventionID(store.InterventionLeadTurnError, sourceOfRow(t, row))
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
	it := rowIntervention(t, e, session, store.InterventionLeadTurnError, row)
	if it.Audience.OwnerTarget != string(core.PaneSeat("claude-09")) || it.Audience.RouteReason != routeOwnerHeard || it.Audience.EscalatedToHuman {
		t.Fatalf("after the owner heard it: %+v", it.Audience)
	}
	if got := changes(); len(got) != 1 || got[0].Event != "intervention_routed" || !slices.Equal(got[0].Updated, []string{errID}) {
		t.Fatalf("the journal after the owner heard it: %+v", got)
	}
	// Waiting for an Epic that is closing is not a missing owner; it is
	// recorded, and escalates nothing.
	e.noteInterventionRoute(ctx, row, ringOutcome{Status: ringWaiting, Route: routeEpicClosing})
	if it := rowIntervention(t, e, session, store.InterventionLeadTurnError, row); it.Audience.EscalatedToHuman || it.Audience.RouteReason != routeEpicClosing {
		t.Fatalf("an Epic closing escalated: %+v", it.Audience)
	}
	// A lookup that could not be read proves nothing either.
	e.noteInterventionRoute(ctx, row, ringOutcome{Status: ringWaiting, Route: routeLookupFailed})
	if it := rowIntervention(t, e, session, store.InterventionLeadTurnError, row); it.Audience.EscalatedToHuman || it.Audience.RouteReason != routeLookupFailed {
		t.Fatalf("a lookup that failed escalated: %+v", it.Audience)
	}
	// No owner can hear it: it escalates to the human queue.
	e.noteInterventionRoute(ctx, row, ringOutcome{Status: ringWaiting, Route: routeNoLiveOwner})
	it = rowIntervention(t, e, session, store.InterventionLeadTurnError, row)
	if !it.Audience.EscalatedToHuman || it.Audience.RouteReason != routeNoLiveOwner || it.Audience.EscalateAt == nil {
		t.Fatalf("no owner, and it did not escalate: %+v", it.Audience)
	}
	all := changes()
	last := all[len(all)-1]
	if last.Event != "intervention_escalated" || !slices.Equal(last.Escalated, []string{errID}) {
		t.Fatalf("the journal after the escalation: %+v", all)
	}
	// A later route of the same occurrence never escalates it again.
	e.noteInterventionRoute(ctx, row, ringOutcome{Status: ringWaiting, Route: routeNoLiveOwner})
	e.noteInterventionRoute(ctx, row, ringOutcome{Status: ringDelivered, To: "claude-09", Route: routeOwnerHeard})
	if after := changes(); len(after) != len(all)+1 || after[len(after)-1].Event != "intervention_routed" {
		t.Fatalf("the journal after the later rings: %+v", after)
	}
	// A flagged Epic that nobody can hear is not escalated: no ceiling.
	e.noteInterventionRoute(ctx, flag, ringOutcome{Status: ringWaiting, Route: routeNoLiveOwner})
	f := rowIntervention(t, e, session, store.InterventionLeadFlag, flag)
	if f.Audience.EscalatedToHuman || f.Audience.EscalateAt != nil || f.Audience.RouteReason != routeNoLiveOwner {
		t.Fatalf("the flag: %+v", f.Audience)
	}
}

// An owner_then_human intervention still open when its ceiling has passed
// escalates then — on the Hub's sweep, even though its owner heard it and the
// delivered ring is settled — once, and the ceiling is never moved. A publish
// that failed after the state already said escalated is made good by the next
// sweep, which is the only one that will look at it.
func TestAnOwnerThenHumanInterventionEscalatesWhenItsTimeIsUp(t *testing.T) {
	e, session, hub := interventionWorld(t)
	ctx := context.Background()
	at := e.Now().UTC()
	row := keepAttentionRow(t, e, hub, session, attentionStandsStill, "stands still", at, "still-1")
	flag := keepAttentionRow(t, e, hub, session, attentionLeadFlagPfx+AttentionReasonBlocked, "blocked", at, "flag-1")
	it := rowIntervention(t, e, session, store.InterventionStandstill, row)
	if it.Audience.EscalateAt == nil || !it.Audience.EscalateAt.Equal(at.Add(interventionEscalateAfter)) {
		t.Fatalf("the ceiling of a standstill: %+v", it.Audience)
	}
	key := core.NewHubKey(fakeServer, hub)
	// Still within the ceiling, and the owner heard it: no escalation.
	e.noteInterventionRoute(ctx, row, ringOutcome{Status: ringDelivered, To: "claude-09", Route: routeOwnerHeard})
	if err := e.escalateDueInterventions(ctx, key, at.Add(interventionEscalateAfter-time.Second)); err != nil {
		t.Fatal(err)
	}
	if it := rowIntervention(t, e, session, store.InterventionStandstill, row); it.Audience.EscalatedToHuman {
		t.Fatalf("escalated before its time: %+v", it.Audience)
	}
	// At the ceiling the sweep escalates it, but its publish fails: the state
	// says escalated and the change is still pending.
	_, before, _, err := e.Store.JournalSince(hub, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	e.Now = func() time.Time { return at.Add(interventionEscalateAfter) }
	real := publishEpicState
	publishEpicState = func(context.Context, store.Store, string) (int, error) { return 0, errors.New("the journal is down") }
	if err := e.escalateDueInterventions(ctx, key, e.Now()); err == nil {
		t.Fatal("the sweep reported no failure though its publish failed")
	}
	publishEpicState = real
	it = rowIntervention(t, e, session, store.InterventionStandstill, row)
	if !it.Audience.EscalatedToHuman || !it.Audience.EscalateAt.Equal(at.Add(interventionEscalateAfter)) || it.Audience.OwnerTarget != string(core.PaneSeat("claude-09")) {
		t.Fatalf("at its time: %+v", it.Audience)
	}
	// Nothing is due any more; the next sweep publishes what is pending.
	if err := e.escalateDueInterventions(ctx, key, e.Now()); err != nil {
		t.Fatal(err)
	}
	got, _, _, err := e.Store.JournalSince(hub, before, 0)
	if err != nil || len(got) != 1 || got[0].Event != "intervention_escalated" || !slices.Equal(got[0].Escalated, []string{it.ID}) {
		t.Fatalf("the journal of the ceiling: %+v %v", got, err)
	}
	if st, _, _ := e.Store.EpicStateOf(session); len(st.PendingOutbox) != 0 {
		t.Fatalf("the outbox after the sweep published it: %+v", st.PendingOutbox)
	}
	// A further sweep escalates nothing more and notes nothing more.
	if err := e.escalateDueInterventions(ctx, key, e.Now()); err != nil {
		t.Fatal(err)
	}
	if got2, _, _, _ := e.Store.JournalSince(hub, before, 0); len(got2) != 1 {
		t.Fatalf("a further sweep noted %d changes: %+v", len(got2), got2)
	}
	if f := rowIntervention(t, e, session, store.InterventionLeadFlag, flag); f.Audience.EscalatedToHuman {
		t.Fatalf("a flag escalated at the sweep: %+v", f)
	}
}

// An owner that Rex could not be asked about is not an absent owner: the ring
// persists the failed lookup as the route, escalates nothing, and a ring whose
// owner can be read again records what that ring found. A block Rex says is
// gone is an owner that is really not there: the ring records no_live_owner
// and the intervention escalates.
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
	it := rowIntervention(t, e, session, store.InterventionLeadTurnError, row)
	if it.Audience.EscalatedToHuman || it.Audience.RouteReason != routeLookupFailed {
		t.Fatalf("a failed lookup escalated: %+v", it.Audience)
	}
	// Rex reads again, and the owner is not there: the block is gone, which is
	// an owner absent for good.
	term.inspectErr = nil
	term.mu.Lock()
	term.gone = true
	term.mu.Unlock()
	if _, err := e.ringEntry(ctx, row, false); err != nil {
		t.Fatalf("the ring with the owner's block gone: %v", err)
	}
	it = rowIntervention(t, e, session, store.InterventionLeadTurnError, row)
	if it.Audience.RouteReason != routeNoLiveOwner || !it.Audience.EscalatedToHuman {
		t.Fatalf("the route with the owner's block gone: %+v", it.Audience)
	}
}

// A publish that failed leaves the change pending and fails the call that
// made it, since the command that accepted the occurrence reports only what
// the Hub can read. The next attempt — the same row recorded again, not a new
// change — makes it good: the journal gets it once, the outbox empties, and
// no intervention is opened twice.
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
	if err := e.noteInterventionOfAttention(ctx, session, x); !errors.Is(err, failed) {
		t.Fatalf("the record whose publish failed reported %v", err)
	}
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
	if err := e.noteInterventionOfAttention(ctx, session, x); err != nil {
		t.Fatal(err)
	}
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

// The sweep a Hub runs makes good what an Epic's outbox still owes that Hub:
// what to publish is read from the outbox's own targets, so a change kept for
// the Hub before the Epic was unlinked from it still reaches its journal,
// once — the Epic's links now say nothing of it. A pending change of no
// target (an Epic of no Hub) is dropped by any Hub's sweep.
func TestASweepPublishesWhatTheOutboxStillOwes(t *testing.T) {
	e, session, hub := interventionWorld(t)
	ctx := context.Background()
	at := e.Now().UTC()
	key := core.NewHubKey(fakeServer, hub)
	// The Epic's only Hub is its link's: its lifecycle names none.
	if err := e.Store.PutEpicLifecycle(store.EpicLifecycle{SessionID: session, Server: fakeServer, State: store.EpicOpened}); err != nil {
		t.Fatal(err)
	}
	link := core.Link{Hub: key, Epic: core.SessionKey{Server: fakeServer, SessionID: session}}
	if err := e.Store.PutLink(link); err != nil {
		t.Fatal(err)
	}
	real := publishEpicState
	failed := errors.New("the journal could not be written")
	publishEpicState = func(context.Context, store.Store, string) (int, error) { return 0, failed }
	t.Cleanup(func() { publishEpicState = real })
	keepAttentionRow(t, e, hub, session, attentionQuestion, "Which one?", at, "ask-1")
	st, _, err := e.Store.EpicStateOf(session)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.PendingOutbox) != 1 || !slices.Equal(st.PendingOutbox[0].Targets, []string{hub}) {
		t.Fatalf("after the failed publish: %+v", st.PendingOutbox)
	}
	// The link is gone: the Epic is of no Hub now, and the change it accepted
	// is still the Hub's to keep.
	if _, err := e.Store.DeleteLink(link); err != nil {
		t.Fatal(err)
	}
	if dirs, err := e.epicHubs(session); err != nil || len(dirs) != 0 {
		t.Fatalf("the unlinked Epic's Hubs: %v %v", dirs, err)
	}
	publishEpicState = real
	if err := e.sweepHub(ctx, key, nil); err != nil {
		t.Fatalf("the sweep of the Hub the Epic left: %v", err)
	}
	st, _, err = e.Store.EpicStateOf(session)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.PendingOutbox) != 0 {
		t.Fatalf("the outbox after the sweep: %+v", st.PendingOutbox)
	}
	got, cursor, _, err := e.Store.JournalSince(hub, 0, 0)
	if err != nil || cursor != 1 || len(got) != 1 || got[0].Session != session || got[0].Event != "intervention_opened" {
		t.Fatalf("the journal after the sweep: %+v %v", got, err)
	}

	// A change of no target (an Epic of no Hub) is only dropped: any Hub's
	// sweep drops it.
	publishEpicState = func(context.Context, store.Store, string) (int, error) { return 0, failed }
	e.noteHandBackIntervention(ctx, "session:nohub", store.HandBackRef{Seq: 1, Digest: "sha256:a", By: "codex-01", At: at}, nil, at)
	if st, _, _ := e.Store.EpicStateOf("session:nohub"); len(st.PendingOutbox) != 1 || len(st.PendingOutbox[0].Targets) != 0 {
		t.Fatalf("the Epic of no Hub's outbox: %+v", st.PendingOutbox)
	}
	publishEpicState = real
	if err := e.sweepHub(ctx, key, nil); err != nil {
		t.Fatalf("the sweep that drops what has no target: %v", err)
	}
	if st, _, _ := e.Store.EpicStateOf("session:nohub"); len(st.PendingOutbox) != 0 {
		t.Fatalf("the Epic of no Hub after the sweep: %+v", st.PendingOutbox)
	}
}

// An ask whose occurrence the Epic's state could not hold fails, and its row
// stays the record the Hub reads: the Hub's sweep opens the occurrence from
// the row's committed source, once, and the lead's replay of the same ask
// finds it there. The same holds for a flag of the lead's attention.
func TestTheSweepRecordsWhatAnAskCouldNotHold(t *testing.T) {
	e, _, key, hub := askWorld(t)
	ctx := context.Background()
	dir := e.Paths.SessionDir(key.SessionID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	req := AskRequest{Question: "Which database?"}
	if _, err := e.AskUser(ctx, leadShell, req); err == nil {
		t.Fatalf("the ask reported success while the state could not hold its occurrence")
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if st, ok, _ := e.Store.EpicStateOf(key.SessionID); ok && len(st.Interventions) != 0 {
		t.Fatalf("the state recorded an intervention it could not write: %+v", st)
	}
	entries, _, _, err := e.Store.HubInboxIn(ctx, hub, store.HubInboxQuery{})
	if err != nil {
		t.Fatal(err)
	}
	var row store.HubInboxEntry
	if i := slices.IndexFunc(entries, func(x store.HubInboxEntry) bool { return x.Subject == attentionQuestion }); i < 0 {
		t.Fatalf("the row the ask kept is gone: %+v", entries)
	} else {
		row = entries[i]
	}

	// The Hub's sweep opens the occurrence the ask could not, from the row's
	// own source, and a second pass over the recorded row opens nothing.
	if err := e.sweepHub(ctx, core.NewHubKey(fakeServer, hub), nil); err != nil {
		t.Fatalf("the sweep: %v", err)
	}
	x := rowIntervention(t, e, key.SessionID, store.InterventionLeadQuestion, row)
	if x.Status != store.InterventionOpen || x.Summary != "Which database?" {
		t.Fatalf("the question the sweep recovered: %+v", x)
	}
	if err := e.sweepHub(ctx, core.NewHubKey(fakeServer, hub), nil); err != nil {
		t.Fatalf("the second sweep: %v", err)
	}
	st, _, err := e.Store.EpicStateOf(key.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Interventions) != 1 {
		t.Fatalf("the state after two sweeps: %+v", st.Interventions)
	}
	got, cursor, _, err := e.Store.JournalSince(hub, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	opened := 0
	for _, c := range got {
		if c.Event == "intervention_opened" {
			opened++
			if !slices.Equal(c.Opened, []string{x.ID}) {
				t.Fatalf("the journal after two sweeps: %+v", got)
			}
		}
	}
	if opened != 1 || cursor < 1 {
		t.Fatalf("the journal after two sweeps: %+v %d", got, cursor)
	}

	// The lead's replay of the same ask finds the occurrence there.
	again, err := e.AskUser(ctx, leadShell, req)
	if err != nil || !again.Replayed || again.Seq != row.Seq {
		t.Fatalf("the replay of the ask: %+v %v", again, err)
	}
	if x2 := rowIntervention(t, e, key.SessionID, store.InterventionLeadQuestion, row); x2.ID != x.ID || x2.Status != store.InterventionOpen {
		t.Fatalf("the question after the replay: %+v", x2)
	}

	// The same for a flag of the lead's attention.
	flagReq := AttentionRequest{Reason: AttentionReasonBlocked}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	if _, err := e.RecordAttention(ctx, leadShell, flagReq); err == nil {
		t.Fatalf("the flag reported success while the state could not hold its occurrence")
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := e.sweepHub(ctx, core.NewHubKey(fakeServer, hub), nil); err != nil {
		t.Fatalf("the sweep of the flag: %v", err)
	}
	flagRows, _, _, err := e.Store.HubInboxIn(ctx, hub, store.HubInboxQuery{})
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(flagRows, func(x store.HubInboxEntry) bool { return x.Subject == attentionLeadFlagPfx+AttentionReasonBlocked })
	if i < 0 {
		t.Fatalf("the flag's row is gone: %+v", flagRows)
	}
	if x := rowIntervention(t, e, key.SessionID, store.InterventionLeadFlag, flagRows[i]); x.Status != store.InterventionOpen {
		t.Fatalf("the flag the sweep recovered: %+v", x)
	}
}

// A continuous fault of the lead's turn is one intervention for the whole
// unrecovered segment, however many raw reports the segment makes — each its
// own row and its own seq, all of them sources of the one occurrence, and each
// routed to it; the segment ends when the lead's marks are cleared by a new
// turn, and a fault after that, or of another lead, is a segment of its own.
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
	if len(errors) != 1 || errors[0].ID != rowInterventionID(store.InterventionLeadTurnError, sourceOfRow(t, first)) ||
		len(errors[0].Sources) != 2 ||
		!errors[0].HasSource(sourceOfRow(t, first).Hub, sourceOfRow(t, first).StoreID, first.Seq) ||
		!errors[0].HasSource(sourceOfRow(t, second).Hub, sourceOfRow(t, second).StoreID, second.Seq) ||
		errors[0].Severity != store.SeverityActionRequired || errors[0].Audience.Tier != store.TierOwnerThenHuman {
		t.Fatalf("the segment's error intervention: %+v (second report was %d)", errors, second.Seq)
	}
	if len(limits) != 1 || limits[0].ID != rowInterventionID(store.InterventionLeadTurnLimit, sourceOfRow(t, limit)) {
		t.Fatalf("the limit's intervention: %+v", limits)
	}
	// A later report of the same segment routes its own row to that one
	// occurrence: the route of the segment is the route of its last report.
	e.noteInterventionRoute(ctx, second, ringOutcome{Status: ringWaiting, Route: routeNoLiveOwner})
	seg := rowIntervention(t, e, session, store.InterventionLeadTurnError, first)
	if seg.Audience.RouteReason != routeNoLiveOwner || !seg.Audience.EscalatedToHuman || seg.ID != errors[0].ID {
		t.Fatalf("the segment after its second report: %+v", seg)
	}
	// The lead turns again: the error segment of that lead recovers, the
	// limit's stays until its own mark clears.
	e.resolveFaultInterventions(ctx, session, "codex-01", e.incarnationOf("codex-01"), at.Add(2*time.Minute))
	if x := rowIntervention(t, e, session, store.InterventionLeadTurnError, first); x.Status != store.InterventionResolved ||
		x.ResolvedReason != resolveRecovered || x.ResolvedAt == nil {
		t.Fatalf("after the lead turned: %+v", x)
	}
	if x := rowIntervention(t, e, session, store.InterventionLeadTurnLimit, limit); x.Status != store.InterventionResolved {
		t.Fatalf("the limit after a recovery: %+v", x)
	}
	// A new fault after the recovery is a segment of its own.
	third := keepAttentionRow(t, e, hub, session, attentionLeadError, "turn failed at t3", at.Add(3*time.Minute), "err-3")
	if x := rowIntervention(t, e, session, store.InterventionLeadTurnError, third); x.Status != store.InterventionOpen {
		t.Fatalf("the new segment: %+v", x)
	}
	// A recovery of another lead's process leaves this segment open.
	e.resolveFaultInterventions(ctx, session, "codex-01", "1:2", at.Add(4*time.Minute))
	if x := rowIntervention(t, e, session, store.InterventionLeadTurnError, third); x.Status != store.InterventionOpen {
		t.Fatalf("another process's recovery closed the segment: %+v", x)
	}
}

// A route that comes late for a report of a segment already recovered reaches
// the segment that accepted it, and no later one of the same lead process: the
// first report's row says nothing of the segment opened after it.
func TestADelayedRouteReachesOnlyTheSegmentThatAcceptedItsReport(t *testing.T) {
	e, session, hub := interventionWorld(t)
	ctx := context.Background()
	at := e.Now().UTC()
	old := keepAttentionRow(t, e, hub, session, attentionLeadError, "turn failed at t1", at, "err-1")
	e.noteInterventionRoute(ctx, old, ringOutcome{Status: ringDelivered, To: "claude-09", Route: routeOwnerHeard})
	e.resolveFaultInterventions(ctx, session, "codex-01", e.incarnationOf("codex-01"), at.Add(time.Minute))
	fresh := keepAttentionRow(t, e, hub, session, attentionLeadError, "turn failed at t2", at.Add(2*time.Minute), "err-2")
	e.noteInterventionRoute(ctx, fresh, ringOutcome{Status: ringDelivered, To: "claude-09", Route: routeOwnerHeard})
	// The earlier report's row is read and recorded again (a sweep reading
	// the row again, a replay): its source is already the recovered
	// segment's, so it extends no segment opened after it.
	if err := e.noteInterventionOfAttention(ctx, session, old); err != nil {
		t.Fatal(err)
	}
	seg1 := rowIntervention(t, e, session, store.InterventionLeadTurnError, old)
	if len(seg1.Sources) != 1 || !seg1.HasSource(sourceOfRow(t, old).Hub, sourceOfRow(t, old).StoreID, old.Seq) {
		t.Fatalf("the recovered segment after its report was recorded again: %+v", seg1)
	}
	if now := rowIntervention(t, e, session, store.InterventionLeadTurnError, fresh); len(now.Sources) != 1 ||
		now.HasSource(sourceOfRow(t, old).Hub, sourceOfRow(t, old).StoreID, old.Seq) || now.Sources[0].Seq != fresh.Seq {
		t.Fatalf("the live segment took the earlier report's source: %+v", now.Sources)
	}
	// The delayed outcome of the recovered segment's report arrives now.
	e.noteInterventionRoute(ctx, old, ringOutcome{Status: ringWaiting, Route: routeNoLiveOwner})
	if x := rowIntervention(t, e, session, store.InterventionLeadTurnError, old); x.Status != store.InterventionResolved || x.Audience.RouteReason != routeOwnerHeard ||
		x.Audience.EscalatedToHuman {
		t.Fatalf("the recovered segment took the delayed route: %+v", x)
	}
	now := rowIntervention(t, e, session, store.InterventionLeadTurnError, fresh)
	if now.Audience.RouteReason != routeOwnerHeard || now.Audience.EscalatedToHuman {
		t.Fatalf("the live segment took the delayed route of the one before it: %+v", now.Audience)
	}
}

// Reviving an Epic whose lead is back settles what the lead before it left: the
// departure, and a fault of the lead before it — another process's segment
// ends at the takeover. A live lead's own open fault stands: a revive that
// finds the lead running is no new turn of it.
func TestReviveSettlesTheOldLeadsFaultAndKeepsTheLiveLeads(t *testing.T) {
	e, session, hub := interventionWorld(t)
	ctx := context.Background()
	at := e.Now().UTC()
	key := core.SessionKey{Server: fakeServer, SessionID: session}
	// The lead runs as one process, with a fault segment open.
	old := keepAttentionRow(t, e, hub, session, attentionLeadError, "turn failed at t1", at, "err-old")
	// A new process of the same lead took over: another incarnation, and a
	// segment of its own that is open now.
	seedL := seedOf(recordOf(t, e, "codex-01"))
	seedL.AgentPID = os.Getpid() + 1
	plant(t, e, seedL)
	mine := keepAttentionRow(t, e, hub, session, attentionLeadError, "turn failed at t2", at.Add(time.Minute), "err-mine")
	if x, y := rowIntervention(t, e, session, store.InterventionLeadTurnError, old), rowIntervention(t, e, session, store.InterventionLeadTurnError, mine); x.ID == y.ID {
		t.Fatalf("two incarnations share a segment: %+v %+v", x, y)
	}
	// The revive settles what the lead before left, and leaves the live
	// lead's own segment as it stands.
	e.settleRevived(ctx, key, &ReviveResult{})
	if x := rowIntervention(t, e, session, store.InterventionLeadTurnError, old); x.Status != store.InterventionResolved || x.ResolvedReason != resolveTakenOver {
		t.Fatalf("the predecessor's segment after the revive: %+v", x)
	}
	if x := rowIntervention(t, e, session, store.InterventionLeadTurnError, mine); x.Status != store.InterventionOpen {
		t.Fatalf("the live lead's segment after the revive: %+v", x)
	}
	// A revive of an Epic whose lead runs on (no takeover) leaves its segment
	// open too.
	e.settleRevived(ctx, key, &ReviveResult{})
	if x := rowIntervention(t, e, session, store.InterventionLeadTurnError, mine); x.Status != store.InterventionOpen {
		t.Fatalf("the live lead's segment after a second revive: %+v", x)
	}
}

// Reviving an Epic whose lead is back resolves the departure it recorded: the
// intervention of a lead_departed entry ends when a lead of the Epic is live.
func TestReviveResolvesTheDepartedIntervention(t *testing.T) {
	e, session, hub := interventionWorld(t)
	ctx := context.Background()
	at := e.Now().UTC()
	row := keepAttentionRow(t, e, hub, session, attentionLeadLeft, "the lead left", at, "left-1")
	if x := rowIntervention(t, e, session, store.InterventionLeadDeparted, row); x.Status != store.InterventionOpen {
		t.Fatalf("the departure: %+v", x)
	}
	e.resolveDepartedOnRevive(ctx, session, at.Add(time.Minute))
	if x := rowIntervention(t, e, session, store.InterventionLeadDeparted, row); x.Status != store.InterventionResolved || x.ResolvedReason != resolveTakenOver {
		t.Fatalf("the departure after the revive: %+v", x)
	}
}

// consumer holds what it has read of a Hub's projection: each Epic as the
// Hub's own read of it gave it (EpicStates, scoped to the Hub), and the
// journal cursor it read through. It follows the contract of `hub watch`:
// every change is an edge, taken in cursor order whatever the revision; a
// change's rev only says whether a copy needs re-reading (not newer than the
// state_seq held: no; newer, or none held: re-read that Epic through the
// Hub's read, which drops an Epic the Hub no longer holds).
type consumer struct {
	e      Env
	hub    string
	views  map[string]EpicStateView
	cursor int64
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

// processedChange is a change the consumer took, and whether it re-read its
// Epic.
type processedChange struct {
	store.JournalEntry
	Refetched bool
}

// process reads the changes after the cursor (at most limit of them, 0 for
// all), takes each edge, and re-reads the Epic of a change whose rev is newer
// than the copy it holds (or of a change of an Epic it holds none of).
func (c *consumer) process(t *testing.T, limit int) []processedChange {
	t.Helper()
	w, err := c.e.WatchHub(context.Background(), userEnv, HubWatchRequest{Hub: c.hub, Since: c.cursor, Limit: limit})
	if err != nil || w.Gap {
		t.Fatalf("the changes after %d: %+v %v", c.cursor, w, err)
	}
	var out []processedChange
	for _, ch := range w.Changes {
		pc := processedChange{JournalEntry: ch}
		if v, ok := c.views[ch.Session]; !ok || ch.Rev > v.StateSeq {
			pc.Refetched = true
			c.refetch(t, ch.Session)
		}
		out = append(out, pc)
	}
	c.cursor = w.NextCursor
	return out
}

// refetch reads one Epic through the Hub's scoped read: an Epic the Hub no
// longer holds is refused as not linked, and the consumer drops it.
func (c *consumer) refetch(t *testing.T, session string) {
	t.Helper()
	res, err := c.e.EpicStates(context.Background(), userEnv, EpicStateRequest{Session: session, Hub: c.hub})
	if err != nil {
		if code, reason := faultReason(err); code == fault.PermissionDenied && reason == core.ReasonNotLinked {
			delete(c.views, session)
			return
		}
		t.Fatalf("the read of %s at %s: %v", session, c.hub, err)
	}
	if res.Total != 1 || res.Items[0].SessionID != session {
		t.Fatalf("the read of %s at %s: %+v", session, c.hub, res)
	}
	c.views[session] = res.Items[0]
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

// viewsOf is the projection of a snapshot's items.
func viewsOf(s EpicStatesResult) map[string]EpicStateView {
	out := map[string]EpicStateView{}
	for _, v := range s.Items {
		out[v.SessionID] = v
	}
	return out
}

// The snapshot names the cursor it was taken at, the changes after that
// cursor are the very next ones in journal order, a cursor the journal cannot
// honour is a gap with no changes, and a consumer following the contract holds
// the projection a fresh snapshot shows — through every edge, a snapshot
// taken before a change was published, an Epic the snapshot did not hold, an
// Epic the Hub no longer holds, and a change of an Epic linked to two Hubs.
func TestEpicStateSnapshotAndHubWatch(t *testing.T) {
	e, session, hub := interventionWorld(t)
	ctx := context.Background()
	at := e.Now().UTC()
	key := core.NewHubKey(fakeServer, hub)
	snap := func(h string) EpicStatesResult {
		t.Helper()
		res, err := e.EpicStates(ctx, userEnv, EpicStateRequest{All: true, Hub: h})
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

	s0 := snap(hub)
	if s0.Total != 0 || s0.Cursor != 0 {
		t.Fatalf("an empty Hub: %+v", s0)
	}
	// One question opens: the state commits the intervention and the journal
	// carries the change, with the revision of the state that made it.
	q := keepAttentionRow(t, e, hub, session, attentionQuestion, "Which one?", at, "ask-1")
	s1 := snap(hub)
	if s1.Total != 1 || s1.Cursor != 1 || len(s1.Items[0].Interventions) != 1 || s1.Items[0].Interventions[0].ID != rowInterventionID(store.InterventionLeadQuestion, sourceOfRow(t, q)) {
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

	// The answer resolves it: a second change, and a consumer that read the
	// first snapshot and follows the contract holds the later projection.
	e.resolveInterventionOfReply(ctx, session, q, at.Add(time.Minute))
	s2 := snap(hub)
	if s2.Cursor != 2 || s2.Items[0].Interventions[0].Status != store.InterventionResolved || s2.Items[0].Interventions[0].ResolvedReason != resolveAnswered {
		t.Fatalf("after the answer: %+v", s2)
	}
	w2 := watch(s1.Cursor)
	if w2.Gap || len(w2.Changes) != 1 || w2.Changes[0].Seq != 2 || len(w2.Changes[0].Resolved) != 1 ||
		w2.Changes[0].Resolved[0].ID != s2.Items[0].Interventions[0].ID || w2.Changes[0].Resolved[0].Reason != resolveAnswered {
		t.Fatalf("the change of the answer: %+v", w2)
	}
	c := consumerAt(t, e, hub, s1)
	got := c.process(t, 1)
	if len(got) != 1 || !got[0].Refetched || got[0].Event != "intervention_resolved" {
		t.Fatalf("the answer's edge: %+v", got)
	}
	if !sameViews(c.views, viewsOf(s2)) || c.cursor != s2.Cursor {
		t.Fatalf("the consumer after the answer: %+v at %d", c.views, c.cursor)
	}

	// Route, escalation, and recovery all happen before the consumer polls:
	// it takes all three edges (paged one at a time), and re-reads the Epic
	// only when its copy is older than the change.
	fault := keepAttentionRow(t, e, hub, session, attentionLeadError, "the lead's turn failed", at.Add(time.Minute), "err-1")
	e.noteInterventionRoute(ctx, fault, ringOutcome{Status: ringDelivered, To: "claude-09", Route: routeOwnerHeard})
	e.noteInterventionRoute(ctx, fault, ringOutcome{Status: ringWaiting, Route: routeNoLiveOwner})
	e.resolveFaultInterventions(ctx, session, "codex-01", e.incarnationOf("codex-01"), at.Add(2*time.Minute))
	s3 := snap(hub)
	if s3.Cursor != 6 || s3.Items[0].StateSeq != 6 {
		t.Fatalf("the snapshot after the four changes: cursor %d rev %d", s3.Cursor, s3.Items[0].StateSeq)
	}
	var edges []processedChange
	for range 4 {
		edges = append(edges, c.process(t, 1)...)
	}
	if len(edges) != 4 || edges[0].Event != "intervention_opened" || edges[1].Event != "intervention_routed" ||
		edges[2].Event != "intervention_escalated" || edges[3].Event != "intervention_resolved" {
		t.Fatalf("the edges: %+v", edges)
	}
	if !edges[0].Refetched || edges[1].Refetched || edges[2].Refetched || edges[3].Refetched {
		t.Fatalf("the re-reads: %v %v %v %v (the first re-read already holds the last revision)", edges[0].Refetched, edges[1].Refetched, edges[2].Refetched, edges[3].Refetched)
	}
	segID := rowInterventionID(store.InterventionLeadTurnError, sourceOfRow(t, fault))
	if !slices.Equal(edges[0].Opened, []string{segID}) || !slices.Equal(edges[1].Updated, []string{segID}) ||
		!slices.Equal(edges[2].Escalated, []string{segID}) || len(edges[3].Resolved) != 1 || edges[3].Resolved[0].ID != segID || edges[3].Resolved[0].Reason != resolveRecovered {
		t.Fatalf("the edges' ids: %+v", edges)
	}
	if !sameViews(c.views, viewsOf(s3)) || c.cursor != s3.Cursor {
		t.Fatalf("the consumer after the four edges: %+v at %d", c.views, c.cursor)
	}

	// A change committed but not yet published is already in the snapshot
	// taken after it: a consumer that reads that snapshot needs no re-read on
	// the change when it is published, and one that read before it does.
	real := publishEpicState
	publishEpicState = func(context.Context, store.Store, string) (int, error) { return 0, errors.New("the journal is down") }
	t.Cleanup(func() { publishEpicState = real })
	keepAttentionRow(t, e, hub, session, attentionStandsStill, "stands still", at.Add(3*time.Minute), "still-1")
	publishEpicState = real
	s4 := snap(hub)
	if s4.Cursor != s3.Cursor || s4.Items[0].StateSeq != s3.Items[0].StateSeq+1 {
		t.Fatalf("the snapshot with a change pending: cursor %d rev %d", s4.Cursor, s4.Items[0].StateSeq)
	}
	if got := c.process(t, 0); len(got) != 0 {
		t.Fatalf("changes before the publish: %+v", got)
	}
	if err := e.publishPendingNow(ctx, session); err != nil {
		t.Fatal(err)
	}
	w4 := watch(s3.Cursor)
	if w4.Gap || len(w4.Changes) != 1 || w4.Changes[0].Rev != s4.Items[0].StateSeq {
		t.Fatalf("the publish of the pending change: %+v", w4)
	}
	ahead := consumerAt(t, e, hub, s4)
	if got := ahead.process(t, 0); len(got) != 1 || got[0].Refetched || got[0].Event != "intervention_opened" {
		t.Fatalf("the change against a snapshot that already holds it: %+v", got)
	}
	if !sameViews(ahead.views, viewsOf(s4)) {
		t.Fatalf("the consumer whose snapshot already held it: %+v", ahead.views)
	}
	if got := c.process(t, 0); len(got) != 1 || !got[0].Refetched || got[0].Event != "intervention_opened" {
		t.Fatalf("the change against a copy that does not: %+v", got)
	}
	if !sameViews(c.views, viewsOf(s4)) || c.cursor != w4.NextCursor {
		t.Fatalf("the consumer after the pending publish: %+v", c.views)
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
	row := keepAttentionRow(t, e, hub, other, attentionLeadError, "the lead's turn failed", at.Add(4*time.Minute), "err-1")
	got = c.process(t, 0)
	if len(got) != 1 || !got[0].Refetched || got[0].Session != other || !slices.Equal(got[0].Opened, []string{rowInterventionID(store.InterventionLeadTurnError, sourceOfRow(t, row))}) {
		t.Fatalf("the absent Epic's first change: %+v", got)
	}
	if s5 := snap(hub); !sameViews(c.views, viewsOf(s5)) {
		t.Fatalf("after the absent Epic: consumer %+v, snapshot %+v", c.views, s5.Items)
	}

	// A change may name an Epic the Hub no longer holds: committed while the
	// Epic was linked to a second Hub, published after the link was gone. The
	// Hub's own read refuses the Epic, and the consumer drops it.
	hubB := physical(t, t.TempDir())
	keyB := core.NewHubKey(fakeServer, hubB)
	linkB := core.Link{Hub: keyB, Epic: core.SessionKey{Server: fakeServer, SessionID: session}}
	if err := e.Store.PutLink(linkB); err != nil {
		t.Fatal(err)
	}
	publishEpicState = func(context.Context, store.Store, string) (int, error) { return 0, errors.New("the journal is down") }
	lost := keepAttentionRow(t, e, hub, session, attentionQuestion, "For the second Hub?", at.Add(5*time.Minute), "ask-b")
	publishEpicState = real
	if _, err := e.Store.DeleteLink(linkB); err != nil {
		t.Fatal(err)
	}
	b0 := snap(hubB)
	if b0.Total != 0 || b0.Cursor != 0 {
		t.Fatalf("the second Hub after the unlink: %+v", b0)
	}
	if err := e.publishPendingNow(ctx, session); err != nil {
		t.Fatal(err)
	}
	if w := watch(s3.Cursor); w.Gap {
		t.Fatalf("the first Hub's journal: %+v", w)
	}
	cb := consumerAt(t, e, hubB, b0)
	wB, err := e.WatchHub(ctx, userEnv, HubWatchRequest{Hub: hubB, Since: 0})
	if err != nil || wB.Gap || len(wB.Changes) != 1 || wB.Changes[0].Session != session ||
		!slices.Equal(wB.Changes[0].Opened, []string{rowInterventionID(store.InterventionLeadQuestion, sourceOfRow(t, lost))}) {
		t.Fatalf("the second Hub's change: %+v %v", wB, err)
	}
	gotB := cb.process(t, 0)
	if len(gotB) != 1 || !gotB[0].Refetched || len(cb.views) != 0 {
		t.Fatalf("the consumer of the second Hub: %+v %+v", gotB, cb.views)
	}
	if b1 := snap(hubB); b1.Total != 0 || b1.Cursor != 1 {
		t.Fatalf("the second Hub's snapshot after the publish: %+v", b1)
	}
}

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
	if err != nil || w.Gap || len(w.Changes) != 1 || !slices.Equal(w.Changes[0].Opened, []string{rowInterventionID(store.InterventionLeadQuestion, sourceOfRow(t, q))}) {
		t.Fatalf("the second Hub's changes: %+v %v", w, err)
	}
	// The first Hub's journal carries the same change at its own cursor.
	wA, err := e.WatchHub(ctx, userEnv, HubWatchRequest{Hub: hubA, Since: 0})
	if err != nil || wA.Gap || len(wA.Changes) != 1 || wA.Changes[0].OutSeq != w.Changes[0].OutSeq || wA.Changes[0].Event != "intervention_opened" {
		t.Fatalf("the first Hub's changes: %+v %v", wA, err)
	}
}

// An Epic granted to a personal agent of a Hub by an older session-keyed link
// (one that names no Hub) is of that Hub as much as of its own: its snapshot
// holds the Epic and its journal carries its changes.
func TestASessionKeyedLinkCountsItsHubsSession(t *testing.T) {
	e, session, hubA := interventionWorld(t)
	ctx := context.Background()
	hubB := physical(t, t.TempDir())
	putHub(t, e, "session:p2", core.NewHubKey(fakeServer, hubB))
	add(t, e, seed{Handle: "claude-10", Kind: core.Claude, Role: core.PersonalRole, Server: fakeServer, BlockID: "block:p2",
		SessionID: "session:p2", Cwd: hubB, AgentPID: os.Getpid(), AdoptedAt: e.Now()})
	if err := e.Store.PutLink(core.Link{Personal: core.SessionKey{Server: fakeServer, SessionID: "session:p2"},
		Epic: core.SessionKey{Server: fakeServer, SessionID: session}}); err != nil {
		t.Fatal(err)
	}
	q := keepAttentionRow(t, e, hubA, session, attentionQuestion, "Which one?", e.Now().UTC(), "ask-1")
	got, err := e.EpicStates(ctx, userEnv, EpicStateRequest{All: true, Hub: hubB})
	if err != nil || got.Total != 1 || got.Items[0].SessionID != session || got.Cursor != 1 ||
		len(got.Items[0].Interventions) != 1 || got.Items[0].Interventions[0].ID != rowInterventionID(store.InterventionLeadQuestion, sourceOfRow(t, q)) {
		t.Fatalf("the Hub of the linked personal session: %+v %v", got, err)
	}
	w, err := e.WatchHub(ctx, userEnv, HubWatchRequest{Hub: hubB, Since: 0})
	if err != nil || w.Gap || len(w.Changes) != 1 || w.Changes[0].Event != "intervention_opened" {
		t.Fatalf("the journal of the linked personal session's Hub: %+v %v", w, err)
	}
}

// publishPendingNow publishes the Epic's pending outbox as its writer would.
func (e Env) publishPendingNow(ctx context.Context, session string) error {
	_, err := publishEpicState(ctx, e.Store, session)
	return err
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// explain is the string of a value for a failure message.
func explain(v any) string { return fmt.Sprintf("%+v", v) }

// A sweep makes good what an outbox owes a Hub even when the Epic's Hubs
// cannot be read now: the destinations are the outbox's own record, and a
// membership read that fails only says nothing can be escalated by it.
func TestASweepPublishesWhatItOwesEvenWhenTheEpicsHubsCannotBeRead(t *testing.T) {
	e, session, hub := interventionWorld(t)
	ctx := context.Background()
	at := e.Now().UTC()
	key := core.NewHubKey(fakeServer, hub)
	real := publishEpicState
	publishEpicState = func(context.Context, store.Store, string) (int, error) {
		return 0, errors.New("the journal could not be written")
	}
	t.Cleanup(func() { publishEpicState = real })
	row := keepAttentionRow(t, e, hub, session, attentionStandsStill, "stands still", at, "still-1")
	if st, _, _ := e.Store.EpicStateOf(session); len(st.PendingOutbox) != 1 || !slices.Equal(st.PendingOutbox[0].Targets, []string{hub}) {
		t.Fatalf("the pending outbox after the failed publish: %+v", st.PendingOutbox)
	}
	// Which Hubs hold the Epic cannot be read now.
	path := filepath.Join(e.Paths.SessionDir(session), "lifecycle.json")
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
	publishEpicState = real
	// After the ceiling: the deadline is due, the membership read fails, and
	// what the outbox owes the Hub is published all the same.
	if err := e.escalateDueInterventions(ctx, key, at.Add(interventionEscalateAfter)); err == nil {
		t.Fatal("the sweep reported no failure though the Epic's Hubs could not be read")
	}
	if st, _, _ := e.Store.EpicStateOf(session); len(st.PendingOutbox) != 0 {
		t.Fatalf("the outbox after the sweep: %+v", st.PendingOutbox)
	}
	got, cursor, _, err := e.Store.JournalSince(hub, 0, 0)
	if err != nil || cursor != 1 || len(got) != 1 || got[0].Event != "intervention_opened" {
		t.Fatalf("the journal after the sweep: %+v %v", got, err)
	}
	if x := rowIntervention(t, e, session, store.InterventionStandstill, row); x.Audience.EscalatedToHuman {
		t.Fatalf("an Epic whose Hubs could not be read escalated: %+v", x.Audience)
	}
}

// A hand-back kept for a lead's Epic ends the questions and flags the lead had
// already raised (their rows are older than the hand-back's): they resolve as
// superseded, and the journal holds the resolutions. Replaying the same
// hand-back leaves a question raised after it open.
func TestANewHandBackSupersedesTheQuestionsBeforeIt(t *testing.T) {
	e, session, hub := interventionWorld(t)
	ctx := context.Background()
	at := e.Now().UTC()
	q1 := keepAttentionRow(t, e, hub, session, attentionQuestion, "Which one?", at, "ask-1")
	key := core.NewHubKey(fakeServer, hub)
	ref := store.HandBackRef{Seq: 1, Digest: "sha256:a", By: "codex-01", At: at.Add(time.Second)}
	if _, err := e.noteHandBackRefInHub(ctx, session, key, ref, "done"); err != nil {
		t.Fatal(err)
	}
	q1ID := rowIntervention(t, e, session, store.InterventionLeadQuestion, q1).ID
	if x := rowIntervention(t, e, session, store.InterventionLeadQuestion, q1); x.Status != store.InterventionResolved || x.ResolvedReason != resolveSuperseded {
		t.Fatalf("the question before the hand-back: %+v", x)
	}
	entries, _, _, err := e.Store.JournalSince(hub, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	published := false
	for _, c := range entries {
		for _, r := range c.Resolved {
			if r.ID == q1ID && r.Reason == resolveSuperseded {
				published = true
			}
		}
	}
	if !published {
		t.Fatalf("the journal holds no resolution of %s: %+v", q1ID, entries)
	}

	q2 := keepAttentionRow(t, e, hub, session, attentionQuestion, "And which one after?", at.Add(2*time.Second), "ask-2")
	if _, err := e.noteHandBackRefInHub(ctx, session, key, ref, "done"); err != nil {
		t.Fatal(err)
	}
	if x := rowIntervention(t, e, session, store.InterventionLeadQuestion, q2); x.Status != store.InterventionOpen {
		t.Fatalf("the question raised after the hand-back: %+v", x)
	}
	if x := interventionOf(t, e, session, store.InterventionHandBack, "1"); x.Status != store.InterventionOpen {
		t.Fatalf("the replayed hand-back: %+v", x)
	}
}

// A lead's recovery is recorded in the Epic's state before the health mark
// that witnessed its fault segment is cleared: when that commit fails, the
// mark stays, and the next healthy hook records the same recovery. The
// segment is never left open to be escalated as still broken.
func TestARecoveredLeadKeepsItsMarkUntilItsRecoveryIsRecorded(t *testing.T) {
	e, session, hub := interventionWorld(t)
	ctx := context.Background()
	at := e.Now().UTC()
	row := keepAttentionRow(t, e, hub, session, attentionLeadError, "turn failed", at, "err-1")
	seg := rowIntervention(t, e, session, store.InterventionLeadTurnError, row)
	if seg.Status != store.InterventionOpen {
		t.Fatalf("the fault segment: %+v", seg)
	}
	lead := recordOf(t, e, "codex-01")
	if err := e.Store.PutTurnError("codex-01", store.TurnError{At: at, By: turnKey(lead), Detail: "turn failed"}); err != nil {
		t.Fatal(err)
	}
	loc := Location{Block: "block:o"}
	in := HookInput{SessionID: "s-lead"}
	e.Ancestors = func() ([]proc, error) {
		return []proc{{PID: fakePID + 9001, Name: "corex"}, {PID: fakePID + 9000, Name: "zsh"}, {PID: os.Getpid(), Name: "codex"}}, nil
	}
	dir := e.Paths.SessionDir(session)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if _, err := e.Hook(ctx, EventPrompt, core.Codex, loc, in); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := e.Store.TurnError("codex-01"); err != nil || !ok {
		t.Fatalf("the mark after a recovery that could not be recorded: ok=%v err=%v", ok, err)
	}
	if x := rowIntervention(t, e, session, store.InterventionLeadTurnError, row); x.Status != store.InterventionOpen {
		t.Fatalf("the segment after a recovery that could not be recorded: %+v", x)
	}
	if _, err := e.Hook(ctx, EventPrompt, core.Codex, loc, in); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := e.Store.TurnError("codex-01"); err != nil || ok {
		t.Fatalf("the mark after the healthy hook: ok=%v err=%v", ok, err)
	}
	if x := rowIntervention(t, e, session, store.InterventionLeadTurnError, row); x.Status != store.InterventionResolved || x.ResolvedReason != resolveRecovered {
		t.Fatalf("the segment after the healthy hook: %+v", x)
	}
}

// A sweep that recovers an older question row never reopens what the inbox
// itself shows was answered: a delivered operator reply to the row settles
// the occurrence as answered, recorded as it ended, so a consumer cutting
// over to the human queue is not offered a question that is done.
func TestASweepDoesNotReopenALegacyAnsweredQuestion(t *testing.T) {
	e, _, key, hub := askWorld(t)
	ctx := context.Background()
	dir := e.Paths.SessionDir(key.SessionID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if _, err := e.AskUser(ctx, leadShell, AskRequest{Question: "Which database?"}); err == nil {
		t.Fatal("the ask reported success while the state could not hold its occurrence")
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	entries, _, _, err := e.Store.HubInboxIn(ctx, hub, store.HubInboxQuery{})
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(entries, func(x store.HubInboxEntry) bool { return x.Subject == attentionQuestion })
	if i < 0 {
		t.Fatalf("the row the ask kept is gone: %+v", entries)
	}
	q := entries[i]
	if _, _, err := e.Store.AppendHubInbox(ctx, hub, store.HubInboxEntry{Epic: key.SessionID, HubKey: core.NewHubKey(fakeServer, hub),
		Kind: store.InboxOperator, Body: "postgres", InReplyTo: q.Seq, By: core.UserHandle, DedupeKey: "operator:card-1", Delivery: "tok-legacy-1"}, e.Now()); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.PutHubInboxDelivery(hub, "tok-legacy-1", store.HubInboxDelivery{State: store.DeliveryDelivered, MsgID: "msg-legacy-1"}); err != nil {
		t.Fatal(err)
	}
	if err := e.sweepHub(ctx, core.NewHubKey(fakeServer, hub), nil); err != nil {
		t.Fatalf("the sweep: %v", err)
	}
	x := rowIntervention(t, e, key.SessionID, store.InterventionLeadQuestion, q)
	if x.Status != store.InterventionResolved || x.ResolvedReason != resolveAnswered {
		t.Fatalf("the question the sweep recovered from an answered row: %+v", x)
	}
}

// A sweep that recovers an older question row never undoes a hand-back
// recorded after it: the occurrence is recorded superseded, so the hand-back
// stays the last word on the Epic.
func TestARecoveredQuestionAfterAHandBackIsSuperseded(t *testing.T) {
	e, _, key, hub := askWorld(t)
	ctx := context.Background()
	dir := e.Paths.SessionDir(key.SessionID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if _, err := e.AskUser(ctx, leadShell, AskRequest{Question: "Which database?"}); err == nil {
		t.Fatal("the ask reported success while the state could not hold its occurrence")
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.RecordHandBackWith(ctx, Location{Block: "block:lead"}, HandBackRequest{Body: "Done."}); err != nil {
		t.Fatal(err)
	}
	entries, _, _, err := e.Store.HubInboxIn(ctx, hub, store.HubInboxQuery{})
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(entries, func(x store.HubInboxEntry) bool { return x.Subject == attentionQuestion })
	if i < 0 {
		t.Fatalf("the row the ask kept is gone: %+v", entries)
	}
	q := entries[i]
	if err := e.sweepHub(ctx, core.NewHubKey(fakeServer, hub), nil); err != nil {
		t.Fatalf("the sweep: %v", err)
	}
	x := rowIntervention(t, e, key.SessionID, store.InterventionLeadQuestion, q)
	if x.Status != store.InterventionResolved || x.ResolvedReason != resolveSuperseded {
		t.Fatalf("the question the sweep recovered after a hand-back: %+v", x)
	}
}

// stageUnrecordedQuestion keeps a question row for the Epic with no
// occurrence in its state (an ask that could not commit), and returns the row.
func stageUnrecordedQuestion(t *testing.T, e Env, session, hub string) store.HubInboxEntry {
	t.Helper()
	ctx := context.Background()
	dir := e.Paths.SessionDir(session)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if _, err := e.AskUser(ctx, leadShell, AskRequest{Question: "Which database?"}); err == nil {
		t.Fatal("the ask reported success while the state could not hold its occurrence")
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	entries, _, _, err := e.Store.HubInboxIn(ctx, hub, store.HubInboxQuery{Epic: session})
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(entries, func(x store.HubInboxEntry) bool { return x.Subject == attentionQuestion })
	if i < 0 {
		t.Fatalf("the row the ask kept is gone: %+v", entries)
	}
	return entries[i]
}

// A sweep that recovers a question whose targeted reply's sidecar still says
// attempted finds the reply's relay in the lead's mailbox by its delivery
// token: the question is recorded answered, and no second answer is offered.
func TestARecoveredQuestionWhoseReplyWasMailedIsAnswered(t *testing.T) {
	e, _, key, hub := askWorld(t)
	ctx := context.Background()
	q := stageUnrecordedQuestion(t, e, key.SessionID, hub)
	if _, _, err := e.Store.AppendHubInbox(ctx, hub, store.HubInboxEntry{Epic: key.SessionID, HubKey: core.NewHubKey(fakeServer, hub),
		Kind: store.InboxOperator, Body: "postgres", InReplyTo: q.Seq, By: core.UserHandle, DedupeKey: "operator:card-9", Delivery: "tok-r15-1"}, e.Now()); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.PutHubInboxDelivery(hub, "tok-r15-1", store.HubInboxDelivery{State: store.DeliveryAttempted, AttemptedTo: []core.Handle{"claude-01"}}); err != nil {
		t.Fatal(err)
	}
	// The relay the send made before it died is in the lead's mailbox.
	box := filepath.Join(e.Paths.Root(), "agents", "claude-01", "outbox", "sent")
	if err := os.MkdirAll(box, 0o700); err != nil {
		t.Fatal(err)
	}
	msg := "---json\n{\"schema\":1,\"id\":\"relay-r15-1\",\"from\":\"claude-01\",\"to\":[\"codex-02\"],\"thread\":\"t\",\"subject\":\"s\",\"created\":\"2026-12-30T00:00:00Z\",\"context\":{\"corex_delivery\":{\"token\":\"tok-r15-1\"}}}\n---\npostgres\n"
	if err := os.WriteFile(filepath.Join(box, "relay-r15-1.md"), []byte(msg), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := e.sweepHub(ctx, core.NewHubKey(fakeServer, hub), nil); err != nil {
		t.Fatalf("the sweep: %v", err)
	}
	x := rowIntervention(t, e, key.SessionID, store.InterventionLeadQuestion, q)
	if x.Status != store.InterventionResolved || x.ResolvedReason != resolveAnswered {
		t.Fatalf("the question the sweep recovered from a mailed reply: %+v", x)
	}
}

// A sweep that recovers a question whose targeted reply may have been mailed
// but whose outcome is not known leaves the reply's operation holding the
// occurrence: a fresh fenced answer of another operation sends nothing.
func TestARecoveredQuestionKeepsAReplyOfUnknownOutcome(t *testing.T) {
	e, _, key, hub := askWorld(t)
	ctx := context.Background()
	q := stageUnrecordedQuestion(t, e, key.SessionID, hub)
	if _, _, err := e.Store.AppendHubInbox(ctx, hub, store.HubInboxEntry{Epic: key.SessionID, HubKey: core.NewHubKey(fakeServer, hub),
		Kind: store.InboxOperator, Body: "postgres", InReplyTo: q.Seq, By: core.UserHandle, DedupeKey: "operator:card-9", Delivery: "tok-r15-2"}, e.Now()); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.PutHubInboxDelivery(hub, "tok-r15-2", store.HubInboxDelivery{State: store.DeliveryAttempted, AttemptedTo: []core.Handle{"claude-01"}}); err != nil {
		t.Fatal(err)
	}
	if err := e.sweepHub(ctx, core.NewHubKey(fakeServer, hub), nil); err != nil {
		t.Fatalf("the sweep: %v", err)
	}
	x := rowIntervention(t, e, key.SessionID, store.InterventionLeadQuestion, q)
	if x.Status != store.InterventionOpen || x.Answer == nil || x.Answer.Op != "card-9" {
		t.Fatalf("the question the sweep recovered beside an unresolved reply: %+v", x)
	}
	src := sourceOfRow(t, q)
	e.Ancestors = func() ([]proc, error) { return []proc{{PID: 1 << 29, Name: "corex"}}, nil }
	res, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "sqlite", OpID: "card-10",
		Expect: fence(src, x.ID, false)})
	if err != nil || res.Claimed || res.MsgID != "" {
		t.Fatalf("another operation's answer beside an unresolved reply: %+v %v", res, err)
	}
	rows, _, _, err := e.Store.HubInboxIn(ctx, hub, store.HubInboxQuery{Epic: key.SessionID})
	if err != nil {
		t.Fatal(err)
	}
	if n := len(slices.DeleteFunc(slices.Clone(rows), func(r store.HubInboxEntry) bool { return r.Kind != store.InboxOperator })); n != 1 {
		t.Fatalf("another answer was kept beside the unresolved reply: %+v", rows)
	}
}

// The lead's own retry of an ask whose occurrence never committed opens the
// occurrence with the terminal state the inbox proves: a hand-back recorded
// after the row supersedes the question, so the retry cannot reopen it for a
// fresh fenced answer.
func TestAnAskRetryCannotUndoAHandBack(t *testing.T) {
	e, _, key, hub := askWorld(t)
	ctx := context.Background()
	stageUnrecordedQuestion(t, e, key.SessionID, hub)
	if _, _, err := e.RecordHandBackWith(ctx, Location{Block: "block:lead"}, HandBackRequest{Body: "Done."}); err != nil {
		t.Fatal(err)
	}
	again, err := e.AskUser(ctx, leadShell, AskRequest{Question: "Which database?"})
	if err != nil || !again.Replayed {
		t.Fatalf("the retry of the ask: %+v %v", again, err)
	}
	entries, _, _, err := e.Store.HubInboxIn(ctx, hub, store.HubInboxQuery{Epic: key.SessionID})
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(entries, func(x store.HubInboxEntry) bool { return x.Subject == attentionQuestion })
	if i < 0 {
		t.Fatalf("the question row is gone: %+v", entries)
	}
	q := entries[i]
	x := rowIntervention(t, e, key.SessionID, store.InterventionLeadQuestion, q)
	if x.Status != store.InterventionResolved || x.ResolvedReason != resolveSuperseded {
		t.Fatalf("the question after the retry of the ask: %+v", x)
	}
	src := sourceOfRow(t, q)
	e.Ancestors = func() ([]proc, error) { return []proc{{PID: 1 << 29, Name: "corex"}}, nil }
	res, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "sqlite", OpID: "card-11",
		Expect: fence(src, x.ID, false)})
	if err == nil || !strings.Contains(err.Error(), "was resolved (superseded)") || res.Claimed || res.MsgID != "" {
		t.Fatalf("a fresh fenced answer to the superseded question: %+v %v", res, err)
	}
}

// legacyRelay stages an operator row kept before delivery tokens (no token,
// no receipt) answering q, and in the lead's mailbox the relay it made.
func legacyRelay(t *testing.T, e Env, key core.SessionKey, hub string, q store.HubInboxEntry, withStore bool) store.HubInboxEntry {
	t.Helper()
	ctx := context.Background()
	r, _, err := e.Store.AppendHubInbox(ctx, hub, store.HubInboxEntry{Epic: key.SessionID, HubKey: core.NewHubKey(fakeServer, hub),
		Kind: store.InboxOperator, Body: "postgres", InReplyTo: q.Seq, By: core.UserHandle, DedupeKey: "operator:old-reply"}, e.Now())
	if err != nil || r.Delivery != "" {
		t.Fatalf("the legacy reply row: %+v %v", r, err)
	}
	rc := map[string]any{relayContextKey: map[string]any{"hub": hub, "seq": r.Seq}}
	if withStore {
		gen, err := e.Store.HubInboxStoreID(ctx, hub)
		if err != nil {
			t.Fatal(err)
		}
		rc[relayContextKey].(map[string]any)["store"] = gen
	}
	raw, err := json.Marshal(rc)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.post(ctx, Outgoing{From: q.By, To: []core.Handle{q.By}, Check: true, Context: raw,
		Op:   core.Operation{Kind: core.OpOperatorRelay, System: true, Hub: core.NewHubKey(fakeServer, hub)},
		Args: []string{"--allow-self", "--labels", amq.SystemLabel, "--thread", "hub/e/legacy", "--subject", "operator hub:1: postgres", "--body", "postgres"},
	}); err != nil {
		t.Fatal(err)
	}
	return r
}

// A sweep that recovers a question whose legacy reply has no token finds the
// relay it made in the lead's mailbox by the Hub, seq and generation the
// relay names: the question is recorded answered and takes no second answer.
func TestARecoveredQuestionWhoseLegacyReplyWasMailedIsAnswered(t *testing.T) {
	e, _, key, hub := askWorld(t)
	ctx := context.Background()
	q := stageUnrecordedQuestion(t, e, key.SessionID, hub)
	legacyRelay(t, e, key, hub, q, true)
	if err := e.sweepHub(ctx, core.NewHubKey(fakeServer, hub), nil); err != nil {
		t.Fatalf("the sweep: %v", err)
	}
	x := rowIntervention(t, e, key.SessionID, store.InterventionLeadQuestion, q)
	if x.Status != store.InterventionResolved || x.ResolvedReason != resolveAnswered {
		t.Fatalf("the question the sweep recovered from a legacy mailed reply: %+v", x)
	}
	e.Ancestors = func() ([]proc, error) { return []proc{{PID: 1 << 29, Name: "corex"}}, nil }
	src := sourceOfRow(t, q)
	res, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "sqlite", OpID: "card-20", Expect: fence(src, x.ID, false)})
	if err == nil || !strings.Contains(err.Error(), "was resolved (answered)") || res.MsgID != "" {
		t.Fatalf("a fresh fenced answer to the answered question: %+v %v", res, err)
	}
}

// A legacy relay that names no inbox generation is ambiguous: the sweep keeps
// the reply's operation holding the occurrence, and a fresh fenced answer
// sends nothing.
func TestARecoveredQuestionWhoseLegacyRelayIsAmbiguousKeepsTheClaim(t *testing.T) {
	e, _, key, hub := askWorld(t)
	ctx := context.Background()
	q := stageUnrecordedQuestion(t, e, key.SessionID, hub)
	legacyRelay(t, e, key, hub, q, false)
	if err := e.sweepHub(ctx, core.NewHubKey(fakeServer, hub), nil); err != nil {
		t.Fatalf("the sweep: %v", err)
	}
	x := rowIntervention(t, e, key.SessionID, store.InterventionLeadQuestion, q)
	if x.Status != store.InterventionOpen || x.Answer == nil || x.Answer.Op != "old-reply" {
		t.Fatalf("the question the sweep recovered beside an ambiguous legacy relay: %+v", x)
	}
	e.Ancestors = func() ([]proc, error) { return []proc{{PID: 1 << 29, Name: "corex"}}, nil }
	src := sourceOfRow(t, q)
	res, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "sqlite", OpID: "card-21", Expect: fence(src, x.ID, false)})
	if err != nil || res.Claimed || res.MsgID != "" {
		t.Fatalf("another operation's answer beside an ambiguous legacy relay: %+v %v", res, err)
	}
}

// A targeted reply of unknown outcome is provisional: a hand-back numbered
// after the question it answers still supersedes it, so the sweep records the
// question resolved and the human is not asked it again.
func TestAHandBackSupersedesAQuestionWithAnUncertainAttempt(t *testing.T) {
	e, _, key, hub := askWorld(t)
	ctx := context.Background()
	q := stageUnrecordedQuestion(t, e, key.SessionID, hub)
	if _, _, err := e.Store.AppendHubInbox(ctx, hub, store.HubInboxEntry{Epic: key.SessionID, HubKey: core.NewHubKey(fakeServer, hub),
		Kind: store.InboxOperator, Body: "postgres", InReplyTo: q.Seq, By: core.UserHandle, DedupeKey: "operator:card-30", Delivery: "tok-r16-1"}, e.Now()); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.PutHubInboxDelivery(hub, "tok-r16-1", store.HubInboxDelivery{State: store.DeliveryAttempted, AttemptedTo: []core.Handle{q.By}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.RecordHandBackWith(ctx, Location{Block: "block:lead"}, HandBackRequest{Body: "Done."}); err != nil {
		t.Fatal(err)
	}
	if err := e.sweepHub(ctx, core.NewHubKey(fakeServer, hub), nil); err != nil {
		t.Fatalf("the sweep: %v", err)
	}
	x := rowIntervention(t, e, key.SessionID, store.InterventionLeadQuestion, q)
	if x.Status != store.InterventionResolved || x.ResolvedReason != resolveSuperseded {
		t.Fatalf("the question the sweep recovered after a hand-back: %+v", x)
	}
}

// A question asked by a lead since replaced is answered by the relay its old
// reply made to the Epic's live lead: the sweep asks the live lead's mailbox
// beside the asker's, records the question answered, and a fresh fenced reply
// sends nothing.
func TestARecoveredQuestionWhoseLegacyRelayWentToTheSuccessorLeadIsAnswered(t *testing.T) {
	e, _, key, hub := askWorld(t)
	ctx := context.Background()
	q, _, err := e.Store.AppendHubInbox(ctx, hub, store.HubInboxEntry{Epic: key.SessionID, HubKey: core.NewHubKey(fakeServer, hub),
		Kind: store.InboxAttention, Subject: attentionQuestion, Body: "Which database?", By: "agy-04", DedupeKey: "question:old-lead"}, e.Now())
	if err != nil {
		t.Fatal(err)
	}
	r, _, err := e.Store.AppendHubInbox(ctx, hub, store.HubInboxEntry{Epic: key.SessionID, HubKey: core.NewHubKey(fakeServer, hub),
		Kind: store.InboxOperator, Body: "postgres", InReplyTo: q.Seq, By: core.UserHandle, DedupeKey: "operator:old-reply"}, e.Now())
	if err != nil || r.Delivery != "" {
		t.Fatalf("the legacy reply row: %+v %v", r, err)
	}
	gen, err := e.Store.HubInboxStoreID(ctx, hub)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(map[string]any{relayContextKey: map[string]any{"hub": hub, "seq": r.Seq, "store": gen}})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.post(ctx, Outgoing{From: "claude-01", To: []core.Handle{"claude-01"}, Check: true, Context: raw,
		Op:   core.Operation{Kind: core.OpOperatorRelay, System: true, Hub: core.NewHubKey(fakeServer, hub)},
		Args: []string{"--allow-self", "--labels", amq.SystemLabel, "--thread", "hub/e/legacy", "--subject", "operator hub:1: postgres", "--body", "postgres"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.sweepHub(ctx, core.NewHubKey(fakeServer, hub), nil); err != nil {
		t.Fatalf("the sweep: %v", err)
	}
	row, _, err := e.Store.HubInboxAt(ctx, hub, q.Seq)
	if err != nil {
		t.Fatal(err)
	}
	x := rowIntervention(t, e, key.SessionID, store.InterventionLeadQuestion, row)
	if x.Status != store.InterventionResolved || x.ResolvedReason != resolveAnswered {
		t.Fatalf("the question the sweep recovered from the successor's mailbox: %+v", x)
	}
	e.Ancestors = func() ([]proc, error) { return []proc{{PID: 1 << 29, Name: "corex"}}, nil }
	src := sourceOfRow(t, row)
	res, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "sqlite", OpID: "card-40", Expect: fence(src, x.ID, false)})
	if err == nil || !strings.Contains(err.Error(), "was resolved (answered)") || res.MsgID != "" {
		t.Fatalf("a fresh fenced answer to the answered question: %+v %v", res, err)
	}
}

// Cold readers (WaitsOf, unowned, takePacket, panelEpic, and EpicState) agree
// on the exact set of open interventions and declared progress committed to
// EpicState, and targeted replies resolve only the named intervention.
func TestColdReadersAgreeWithEpicState(t *testing.T) {
	e, key, hub, _ := takeWorld(t)
	if f, ok := unwrapQueue(e.AMQ).(*amq.Fake); ok {
		f.OpenObligations = &amq.OpenObligations{}
	}
	ctx := context.Background()
	onDesktop(&e)
	leave(t, e, "claude-09")

	// Record progress and verify it projects onto EpicState and cockpitEpic.
	if _, err := e.RecordProgress(ctx, Location{Block: "block:o"}, ProgressReport{Change: whole(store.ProgressInput{
		PlanComplete: true,
		Slices:       []store.SliceProgress{{ID: "S1", Title: "Cutover", Stage: store.StageImplementing}},
	})}); err != nil {
		t.Fatal(err)
	}
	stView, err := e.EpicStateOf(key.SessionID)
	if err != nil || stView.Progress == nil || len(stView.Progress.Slices) != 1 || stView.Progress.Slices[0].ID != "S1" {
		t.Fatalf("EpicState progress: %+v %v", stView, err)
	}
	c, err := e.cockpitEpic(key)
	if err != nil || c.Progress == nil || len(c.Progress.Slices) != 1 || c.Progress.Slices[0].ID != "S1" {
		t.Fatalf("cockpitEpic progress: %+v %v", c, err)
	}

	// Open two questions and one hand-back, then answer only the first question.
	handBackNow(t, e, "## Blocked on me\n- Confirm rollout.\n")
	q1 := keepAttentionRow(t, e, hub, key.SessionID, attentionQuestion, "Pick one?", e.Now(), "q-1")
	q2 := keepAttentionRow(t, e, hub, key.SessionID, attentionQuestion, "Pick two?", e.Now().Add(time.Second), "q-2")
	e.resolveInterventionOfReply(ctx, key.SessionID, q1, e.Now().Add(2*time.Second))

	epics := []CockpitEpic{{SessionID: key.SessionID}}
	if err := e.WaitsOf(hub, false, epics); err != nil {
		t.Fatal(err)
	}
	unowned := unownedOf(t, e, hub)
	if len(unowned) != 1 {
		t.Fatalf("unowned=%+v, want 1", unowned)
	}
	recs, err := e.agents()
	if err != nil {
		t.Fatal(err)
	}
	pe, err := e.panelEpic(key, hub, recs)
	if err != nil {
		t.Fatal(err)
	}
	st, ok, err := e.Store.EpicStateOf(key.SessionID)
	if err != nil || !ok {
		t.Fatalf("EpicStateOf: %v %v", ok, err)
	}
	openCount := len(st.OpenInterventions())
	if openCount != 2 || len(epics[0].Waits) != 2 || len(unowned[0].Waits) != 2 || pe.OpenAttention != 2 || len(pe.Waits) != 2 {
		t.Fatalf("cold readers disagree: state=%d waits=%+v unowned=%+v panel=%d/%+v",
			openCount, epics[0].Waits, unowned[0].Waits, pe.OpenAttention, pe.Waits)
	}
	if epics[0].Waits[0].Kind != "hand_back" || epics[0].Waits[1].Kind != "question" || epics[0].Waits[1].Seq != q2.Seq {
		t.Fatalf("unexpected waits order/content: %+v", epics[0].Waits)
	}
	// TakeEpic commits the new owner into EpicState via projectLifecycle.
	res, err := takeAs(t, e, "claude-05", TakeRequest{Session: key.SessionID})
	if err != nil || !res.Changed || len(res.Questions) != 1 || res.Questions[0].Seq != q2.Seq {
		t.Fatalf("take result: %+v %v", res, err)
	}
	after, _, err := e.Store.EpicStateOf(key.SessionID)
	if err != nil || after.Lifecycle == nil || after.Lifecycle.PersonalHandle != "claude-05" {
		t.Fatalf("EpicState after take: %+v %v", after, err)
	}
}

// S1-1: WaitsOf carries StoreID through the wait adapter, emits fenced reply
// commands for active questions and flags, and withholds numeric reply actions
// when an inbox was recreated under a new StoreID so an old wait can never
// target a different entry in the new generation.
func TestWaitsOfFencesReplyAndWithholdsStaleStoreGeneration(t *testing.T) {
	e, _, key, hub := askWorld(t)
	ctx := context.Background()

	asked, err := e.AskUser(ctx, leadShell, AskRequest{Question: "Old question?"})
	if err != nil {
		t.Fatal(err)
	}
	oldStoreID, err := e.Store.HubInboxStoreID(ctx, hub)
	if err != nil || oldStoreID == "" {
		t.Fatalf("old store id: %q %v", oldStoreID, err)
	}
	epics := []CockpitEpic{{SessionID: key.SessionID}}
	if err := e.WaitsOf(hub, false, epics); err != nil {
		t.Fatal(err)
	}
	if len(epics[0].Waits) != 1 {
		t.Fatalf("waits before reset: %+v", epics[0].Waits)
	}
	oldWait := epics[0].Waits[0]
	wantFence := fmt.Sprintf("corex hub reply %d --expect-store-id %s --expect-intervention %s --expect-stopped running --op-id <op-id> --body",
		asked.Seq, core.ShellWord(oldStoreID), core.ShellWord(InterventionID(store.InterventionLeadQuestion, store.InterventionSource{Hub: hub, StoreID: oldStoreID, Seq: asked.Seq}.Key())))
	if oldWait.Seq != asked.Seq || !strings.HasPrefix(oldWait.Next, wantFence) {
		t.Fatalf("active wait next=%q, want prefix %q", oldWait.Next, wantFence)
	}

	// Recreate the Hub inbox under a fresh StoreID and ask a different question at seq 1.
	if err := os.RemoveAll(filepath.Dir(e.Paths.HubInboxPath(hub))); err != nil {
		t.Fatal(err)
	}
	asked2, err := e.AskUser(ctx, leadShell, AskRequest{Question: "New question?"})
	if err != nil || asked2.Seq != 1 {
		t.Fatalf("second question after inbox recreation: %+v %v", asked2, err)
	}
	newStoreID, err := e.Store.HubInboxStoreID(ctx, hub)
	if err != nil || newStoreID == oldStoreID {
		t.Fatalf("new store id=%q old=%q err=%v", newStoreID, oldStoreID, err)
	}

	// WaitsOf withholds any numeric reply command for the stale generation and
	// emits a fenced command only for the current generation's question.
	epics = []CockpitEpic{{SessionID: key.SessionID}}
	if err := e.WaitsOf(hub, false, epics); err != nil {
		t.Fatal(err)
	}
	if len(epics[0].Waits) != 2 {
		t.Fatalf("waits after reset: %+v", epics[0].Waits)
	}
	var staleW, freshW *EpicWait
	for i := range epics[0].Waits {
		w := &epics[0].Waits[i]
		if w.Text == "Old question?" {
			staleW = w
		} else if w.Text == "New question?" {
			freshW = w
		}
	}
	if staleW == nil || staleW.Seq != 0 || staleW.Next != "corex epic show "+key.SessionID {
		t.Fatalf("stale wait must withhold numeric reply: %+v", staleW)
	}
	if freshW == nil || freshW.Seq != asked2.Seq || !strings.Contains(freshW.Next, "--expect-store-id "+core.ShellWord(newStoreID)) {
		t.Fatalf("fresh wait must carry current store fence: %+v", freshW)
	}
	// Running the old fenced reply against the recreated inbox fails stale_source
	// and never resolves the new question.
	oldID := InterventionID(store.InterventionLeadQuestion, store.InterventionSource{Hub: hub, StoreID: oldStoreID, Seq: asked.Seq}.Key())
	user := fromUser(e)
	if _, err := user.SendToLead(ctx, userEnv, HubSendRequest{
		Hub: hub, ReplyTo: asked.Seq, Body: "yes", OpID: "stale-op-1",
		Expect: fence(store.InterventionSource{Hub: hub, StoreID: oldStoreID, Seq: asked.Seq}, oldID, false),
	}); err == nil || !strings.Contains(err.Error(), "began again") {
		t.Fatalf("stale fenced reply should fail stale_source, got %v", err)
	}
	newID := InterventionID(store.InterventionLeadQuestion, store.InterventionSource{Hub: hub, StoreID: newStoreID, Seq: asked2.Seq}.Key())
	st, _, _ := e.Store.EpicStateOf(key.SessionID)
	if it := st.Intervention(newID); it == nil || it.Status != store.InterventionOpen {
		t.Fatalf("new question must remain open after stale reply: %+v", it)
	}
}

// S1-2: Two Hubs linked to one Epic each keep their own am-1 intervention;
// dropping Hub A's am-1 leaves Hub B's am-1 open, and legacy unscoped Phase A
// occurrences reconcile cleanly.
func TestTwoHubAmendmentsKeepIndependentWaits(t *testing.T) {
	e, hubA, _ := amendWorld(t)
	ctx := context.Background()
	hubB := physical(t, t.TempDir())
	if err := e.Store.PutLink(core.Link{Hub: core.NewHubKey(fakeServer, hubB), Epic: core.SessionKey{Server: fakeServer, SessionID: "session:e"}}); err != nil {
		t.Fatal(err)
	}
	// Seed a legacy unscoped Phase A occurrence to verify migration during reconciliation.
	if _, _, err := e.openIntervention(ctx, InterventionRequest{
		Session: "session:e", Kind: store.InterventionAmendment, Occurrence: "am-1", AmendID: "am-1", By: core.UserHandle, At: e.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	lead := requester(t, e)
	a := askOK(t, e, lead, AmendRequest{Hub: hubA, Asked: "from hub A", OpID: "op-a"})
	b := askOK(t, e, lead, AmendRequest{Hub: hubB, Asked: "from hub B", OpID: "op-b"})
	if a.AmID != "am-1" || b.AmID != "am-1" {
		t.Fatalf("expected Hub-local am-1 in both Hubs: %+v %+v", a, b)
	}
	if _, err := e.DropAmendment(ctx, userEnv, hubA, a.AmID, false); err != nil {
		t.Fatal(err)
	}
	waitsA, err := e.openWaits(hubA, "session:e")
	if err != nil || len(waitsA) != 0 {
		t.Fatalf("hub A waits after drop: %+v %v", waitsA, err)
	}
	waitsB, err := e.openWaits(hubB, "session:e")
	if err != nil || len(waitsB) != 1 || waitsB[0].Intervention.AmendID != "am-1" || waitsB[0].Intervention.Hub != hubB {
		t.Fatalf("hub B waits after hub A dropped its am-1: %+v %v", waitsB, err)
	}
	st, _, _ := e.Store.EpicStateOf("session:e")
	if legacy := st.Intervention(InterventionID(store.InterventionAmendment, "am-1")); legacy == nil || legacy.Status != store.InterventionResolved || legacy.ResolvedReason != resolveSuperseded {
		t.Fatalf("legacy unscoped occurrence should be superseded: %+v", legacy)
	}
}

// S1-3: A durable amendment outcome written before noteAmendment / state
// projection (simulated crash boundary after PutAmendOutcome) is recovered by
// sweepHub so openWaits clears and standstill is no longer suppressed.
func TestAmendmentOutcomeReconcilesAfterProjectionCrash(t *testing.T) {
	e, hub, _ := amendWorld(t)
	ctx := context.Background()
	hubKey := core.NewHubKey(fakeServer, hub)
	a := askOK(t, e, requester(t, e), AmendRequest{Hub: hub, Asked: "add scope", OpID: "op-crash"})
	if waits, err := e.openWaits(hub, "session:e"); err != nil || len(waits) != 1 {
		t.Fatalf("before crash: waits=%+v err=%v", waits, err)
	}
	// Simulate crash right after PutAmendOutcome before noteAmendment runs.
	if _, err := e.Store.PutAmendOutcome("session:e", hub, a.AmID, store.AmendOutcome{State: store.AmendDropped, At: e.Now().Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if err := e.sweepHub(ctx, hubKey, nil); err != nil {
		t.Fatal(err)
	}
	if waits, err := e.openWaits(hub, "session:e"); err != nil || len(waits) != 0 {
		t.Fatalf("after sweepHub recovery: waits=%+v err=%v", waits, err)
	}
	st, _, _ := e.Store.EpicStateOf("session:e")
	if it := st.Intervention(amendmentInterventionID(hub, a.AmID)); it == nil || it.Status != store.InterventionResolved || it.ResolvedReason != resolveDropped {
		t.Fatalf("recovered amendment intervention: %+v", it)
	}
}

// S1-4: Because projectProgress re-reads view.json inside LockEpicState, an
// older writer resuming after a newer Clear committed never resurrects old
// progress in EpicState or the Hub journal.
func TestOlderProgressProjectionDoesNotUndoClear(t *testing.T) {
	e, key, hub, _ := takeWorld(t)
	if f, ok := unwrapQueue(e.AMQ).(*amq.Fake); ok {
		f.OpenObligations = &amq.OpenObligations{}
	}
	ctx := context.Background()
	v, err := e.buildView(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	// Writer A writes S1 to view.json (before calling projectProgress).
	if _, changed, err := e.writeViewLocked(ctx, key.SessionID, v, ProgressReport{Change: whole(store.ProgressInput{
		PlanComplete: true,
		Slices:       []store.SliceProgress{{ID: "S1", Title: "Cutover", Stage: store.StageImplementing}},
	})}); err != nil || !changed {
		t.Fatalf("writer A writeViewLocked: changed=%v err=%v", changed, err)
	}
	// Writer B writes Clear to view.json and projects it to EpicState.
	if _, changed, err := e.writeViewLocked(ctx, key.SessionID, v, ProgressReport{Clear: true}); err != nil || !changed {
		t.Fatalf("writer B clear writeViewLocked: changed=%v err=%v", changed, err)
	}
	if err := e.projectProgress(ctx, key.SessionID, e.Now()); err != nil {
		t.Fatal(err)
	}
	before, _, _, err := e.Store.JournalSince(hub, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	// Writer A now resumes projectProgress: it must see the cleared view.json
	// inside LockEpicState and emit nothing.
	if err := e.projectProgress(ctx, key.SessionID, e.Now()); err != nil {
		t.Fatal(err)
	}
	st, _, err := e.Store.EpicStateOf(key.SessionID)
	if err != nil || st.Progress != nil {
		t.Fatalf("stale writer resurrected progress: %+v %v", st.Progress, err)
	}
	after, _, _, err := e.Store.JournalSince(hub, 0, 100)
	if err != nil || len(after) != len(before) {
		t.Fatalf("stale writer appended journal change: before=%d after=%d err=%v", len(before), len(after), err)
	}
}

// S1-5: watchAttention resolves an open dialog_wait when its HealthMark clears
// or the member departs (so standstill and wait listings clear), and preserves
// it when evidence is unreadable.
func TestClearedDialogWaitResolvesBeforeStandstill(t *testing.T) {
	w := newStillWorld(t)
	ctx := context.Background()
	reviewer := recordOf(t, w.Env, "codex-02")
	w.clock = w.asked.Add(time.Minute)
	if err := w.Store.PutHealthMark(reviewer.BlockID, store.HealthMark{
		BlockedSince: w.clock.Add(-core.StuckFor - time.Second),
		BlockedBy:    turnKey(reviewer),
		BlockedOn:    "status:1",
	}); err != nil {
		t.Fatal(err)
	}
	if err := w.watchAttention(ctx, w.key); err != nil {
		t.Fatal(err)
	}
	waits, err := w.openWaits(w.hub, w.key.SessionID)
	if err != nil || len(waits) != 1 || waits[0].Intervention.Kind != store.InterventionDialogWait {
		t.Fatalf("expected open dialog_wait: %+v %v", waits, err)
	}
	// While open, standstill is suppressed.
	w.clock = w.clock.Add(standsStillAfter + time.Minute)
	if _, _, body, err := w.standstill(ctx, w.key, SessionView{Obligations: []ViewObligation{{
		Ref: w.ref, Kind: "todo", Subject: "Review S1", OwedBy: "codex-02", OwedTo: "codex-01", OpenedAt: w.asked,
	}}}, w.term); err != nil || body != "" {
		t.Fatalf("standstill fired while dialog_wait open: %q %v", body, err)
	}
	// Clearing HealthMark and running watchAttention resolves the dialog_wait.
	if err := w.Store.PutHealthMark(reviewer.BlockID, store.HealthMark{}); err != nil {
		t.Fatal(err)
	}
	if err := w.watchAttention(ctx, w.key); err != nil {
		t.Fatal(err)
	}
	if waits, err := w.openWaits(w.hub, w.key.SessionID); err != nil || len(waits) != 0 {
		t.Fatalf("cleared dialog_wait stayed open: %+v %v", waits, err)
	}
	st, _, _ := w.Store.EpicStateOf(w.key.SessionID)
	if len(st.Interventions) != 1 || st.Interventions[0].Status != store.InterventionResolved || st.Interventions[0].ResolvedReason != resolveCleared {
		t.Fatalf("dialog_wait resolution: %+v", st.Interventions)
	}
	if _, _, body, err := w.standstill(ctx, w.key, SessionView{Obligations: []ViewObligation{{
		Ref: w.ref, Kind: "todo", Subject: "Review S1", OwedBy: "codex-02", OwedTo: "codex-01", OpenedAt: w.asked,
	}}}, w.term); err != nil || body == "" {
		t.Fatalf("standstill should fire once dialog_wait cleared: %q %v", body, err)
	}
}

// S1-6: Existing Phase A state records whose lifecycle already matches but lack
// OriginContract/GrantRevision are backfilled by sweepHub and publish an
// epic_grant journal entry; projectLifecycle never bumps StateSeq silently, and
// approval without an open amendment intervention still publishes epic_grant.
func TestLegacyGrantMetadataBackfillsWithJournalEvent(t *testing.T) {
	e, key, hub, _ := takeWorld(t)
	ctx := context.Background()
	hubKey := core.NewHubKey(fakeServer, hub)
	lc, ok, err := e.Store.EpicLifecycle(key.SessionID)
	if err != nil || !ok {
		t.Fatalf("lifecycle: %v %v", ok, err)
	}
	// Seed a Phase A state.json with matching lifecycle and missing grant metadata.
	if _, err := e.Store.CommitEpicState(ctx, key.SessionID, e.Now(), func(st *store.EpicState) error {
		cp := lc
		st.Lifecycle = &cp
		st.OriginContract, st.OriginContractSHA256, st.GrantRevision = "", "", 0
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.sweepHub(ctx, hubKey, nil); err != nil {
		t.Fatal(err)
	}
	st, _, err := e.Store.EpicStateOf(key.SessionID)
	if err != nil || st.OriginContract == "" || st.GrantRevision != 1 {
		t.Fatalf("sweep did not backfill grant metadata: %+v %v", st, err)
	}
	changes, _, _, err := e.Store.JournalSince(hub, 0, 100)
	if err != nil || !slices.ContainsFunc(changes, func(c store.JournalEntry) bool {
		return c.Session == key.SessionID && c.Event == epicEventGrant && c.Rev == st.StateSeq
	}) {
		t.Fatalf("expected epic_grant journal entry at rev %d, got %+v (%v)", st.StateSeq, changes, err)
	}
	// Direct projectLifecycle with matching lifecycle and already-populated grant is a no-op.
	seqBefore := st.StateSeq
	if err := e.projectLifecycle(ctx, key.SessionID, e.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	stAfter, _, _ := e.Store.EpicStateOf(key.SessionID)
	if stAfter.StateSeq != seqBefore {
		t.Fatalf("no-op projectLifecycle bumped StateSeq from %d to %d", seqBefore, stAfter.StateSeq)
	}
	// Notarizing a revision when no open amendment intervention was present
	// still advances GrantRevision and publishes epic_grant through the real
	// reconcileAmendments / sweepHub path.
	chain, _, err := e.Store.GrantChain(key.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	head := chain.Head()
	a := store.Amendment{AmID: "am-9", SessionID: key.SessionID, HubDir: hub, BaseRevision: 1, BaseGrantSHA256: head.SHA256, Words: "r2", ProposedAt: e.Now().Add(time.Minute)}.Sealed()
	if err := e.Store.PutRevision(store.Revision{
		Revision: 2, SessionID: key.SessionID,
		Supersedes: store.Supersedes{Revision: head.Revision, Path: head.Path, SHA256: head.SHA256},
		Proposal:   a,
		Approval:   &store.Approval{ApprovedVia: store.ApprovedHumanGate, ApprovedAt: e.Now().Add(2 * time.Minute)},
	}, nil, ""); err != nil {
		t.Fatal(err)
	}
	if err := e.reconcileAmendments(ctx, key.SessionID, e.Now().Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	st2, _, _ := e.Store.EpicStateOf(key.SessionID)
	changes2, _, _, _ := e.Store.JournalSince(hub, changes[len(changes)-1].Seq, 100)
	if st2.GrantRevision != 2 || !slices.ContainsFunc(changes2, func(c store.JournalEntry) bool { return c.Event == epicEventGrant && c.Rev == st2.StateSeq }) {
		t.Fatalf("approval without open intervention did not publish epic_grant: st=%+v changes=%+v", st2, changes2)
	}
}

// S1-3 (Round 2): Crashing right after PutRevision(r2) — before noteRevision
// and resolveRequests — leaves both the approved amendment and its r1 sibling
// unprojected. Even if lifecycle.json also requires reconciliation first,
// projectLifecycle never publishes GrantRevision=2 ahead of settling
// amendments, and sweepHub's reconcileAmendments advances GrantRevision to 2
// while settling both the approved proposal and its stale_base sibling in one
// atomic state commit.
func TestPutRevisionCrashRecoverySettlesApprovedAndSiblingsTogether(t *testing.T) {
	e, hubA, _ := amendWorld(t)
	ctx := context.Background()
	hubB := physical(t, t.TempDir())
	if err := e.Store.PutLink(core.Link{Hub: core.NewHubKey(fakeServer, hubB), Epic: core.SessionKey{Server: fakeServer, SessionID: "session:e"}}); err != nil {
		t.Fatal(err)
	}
	lead := requester(t, e)
	pA := askOK(t, e, lead, AmendRequest{Hub: hubA, Asked: "approve A", OpID: "op-a"})
	pB := askOK(t, e, lead, AmendRequest{Hub: hubB, Asked: "sibling B", OpID: "op-b"})

	// Simulate crash right after PutRevision(r2) for pA before noteRevision/resolveRequests,
	// and also dirty lifecycle.json so projectLifecycle runs before reconcileAmendments.
	chain, _, err := e.Store.GrantChain("session:e")
	if err != nil {
		t.Fatal(err)
	}
	head := chain.Head()
	aA, ok, err := e.Store.Amendment("session:e", hubA, pA.AmID)
	if err != nil || !ok {
		t.Fatalf("load amendment A: %v %v", ok, err)
	}
	if err := e.Store.PutRevision(store.Revision{
		Revision: 2, SessionID: "session:e",
		Supersedes: store.Supersedes{Revision: head.Revision, Path: head.Path, SHA256: head.SHA256},
		Proposal:   aA,
		Approval:   &store.Approval{ApprovedVia: store.ApprovedHumanGate, ApprovedAt: e.Now().Add(time.Minute)},
	}, nil, ""); err != nil {
		t.Fatal(err)
	}
	lc, _, _ := e.Store.EpicLifecycle("session:e")
	lc.UpdatedAt = e.Now().Add(2 * time.Minute)
	if err := e.Store.PutEpicLifecycle(lc); err != nil {
		t.Fatal(err)
	}

	// projectLifecycle alone must NOT advance GrantRevision past r1 while amendments are unsettled.
	if err := e.projectLifecycle(ctx, "session:e", e.Now().Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	stMid, _, _ := e.Store.EpicStateOf("session:e")
	if stMid.GrantRevision >= 2 {
		t.Fatalf("projectLifecycle published r%d ahead of settling amendments: %+v", stMid.GrantRevision, stMid)
	}

	// Hub sweep settles r2, the approved amendment, and the stale_base sibling in one commit.
	if err := e.sweepHub(ctx, core.NewHubKey(fakeServer, hubA), nil); err != nil {
		t.Fatal(err)
	}
	stAfter, _, _ := e.Store.EpicStateOf("session:e")
	if stAfter.GrantRevision != 2 {
		t.Fatalf("expected GrantRevision=2 after sweep, got %+v", stAfter)
	}
	itA := stAfter.Intervention(amendmentInterventionID(hubA, pA.AmID))
	itB := stAfter.Intervention(amendmentInterventionID(hubB, pB.AmID))
	if itA == nil || itA.Status != store.InterventionResolved || itA.ResolvedReason != resolveApproved {
		t.Fatalf("approved amendment after crash recovery: %+v", itA)
	}
	if itB == nil || itB.Status != store.InterventionResolved || itB.ResolvedReason != resolveVoid {
		t.Fatalf("stale_base sibling after crash recovery: %+v", itB)
	}
	if waitsB, err := e.openWaits(hubB, "session:e"); err != nil || len(waitsB) != 0 {
		t.Fatalf("stale_base sibling remained in Hub B waits: %+v %v", waitsB, err)
	}
	// ListAmendments and DropAmendment must agree with EpicState that pB is void.
	if pending, err := e.ListAmendments(userEnv, AmendListRequest{Hub: hubB}); err != nil || len(pending) != 0 {
		t.Fatalf("stale_base sibling still listed pending: %+v %v", pending, err)
	}
	if _, err := e.DropAmendment(ctx, userEnv, hubB, pB.AmID, false); reasonOf(err) != "amend_void" {
		t.Fatalf("DropAmendment on recovered stale_base sibling: %v, want amend_void", err)
	}
}

// S1-5 (Round 2): Hub inbox recovery settles a historical waiting_on_the_human
// row as resolved when the dialog has already cleared (never advertising it as
// open), and two distinct BlockedOn dialogs starting within the same second
// receive distinct occurrence keys and do not collide.
func TestDialogRecoveryDoesNotReopenClearedDialogAndSeparatesSameSecondDialogs(t *testing.T) {
	w := newStillWorld(t)
	ctx := context.Background()
	reviewer := recordOf(t, w.Env, "codex-02")
	hubKey := core.NewHubKey(fakeServer, w.hub)

	// Part A: append-before-projection crash boundary — row in inbox, no state
	// intervention yet, dialog already cleared in HealthMark -> sweepHub must
	// recover it already resolved, never open.
	if _, _, err := w.Store.AppendHubInbox(ctx, w.hub, store.HubInboxEntry{
		Epic: w.key.SessionID, HubKey: hubKey, Kind: store.InboxAttention, Subject: attentionWaiting,
		By: reviewer.Handle, Body: "historical wait", DedupeKey: attentionDedupeKey(w.key.SessionID, reviewer.Handle, attentionWaiting, "old-cleared"),
	}, w.clock); err != nil {
		t.Fatal(err)
	}
	if err := w.sweepHub(ctx, hubKey, nil); err != nil {
		t.Fatal(err)
	}
	if waits, err := w.openWaits(w.hub, w.key.SessionID); err != nil || len(waits) != 0 {
		t.Fatalf("recovered cleared dialog_wait was opened: %+v %v", waits, err)
	}

	// Part B: two distinct BlockedOn dialogs whose start times fall in the same
	// second produce distinct occurrences; clearing the first and starting the
	// second opens a new dialog_wait instead of reusing the resolved one.
	base := w.asked.Truncate(time.Second).Add(2 * time.Minute)
	w.clock = base.Add(core.StuckFor + 2*time.Second)
	if err := w.Store.PutHealthMark(reviewer.BlockID, store.HealthMark{
		BlockedSince: base.Add(100 * time.Millisecond),
		BlockedBy:    turnKey(reviewer),
		BlockedOn:    "status:dialog-a",
	}); err != nil {
		t.Fatal(err)
	}
	if err := w.watchAttention(ctx, w.key); err != nil {
		t.Fatal(err)
	}
	waits1, err := w.openWaits(w.hub, w.key.SessionID)
	if err != nil || len(waits1) != 1 {
		t.Fatalf("first dialog_wait: %+v %v", waits1, err)
	}
	// Clear first dialog.
	if err := w.Store.PutHealthMark(reviewer.BlockID, store.HealthMark{}); err != nil {
		t.Fatal(err)
	}
	if err := w.watchAttention(ctx, w.key); err != nil {
		t.Fatal(err)
	}
	// Start second distinct dialog within the exact same second as the first.
	if err := w.Store.PutHealthMark(reviewer.BlockID, store.HealthMark{
		BlockedSince: base.Add(500 * time.Millisecond),
		BlockedBy:    turnKey(reviewer),
		BlockedOn:    "status:dialog-b",
	}); err != nil {
		t.Fatal(err)
	}
	if err := w.watchAttention(ctx, w.key); err != nil {
		t.Fatal(err)
	}
	waits2, err := w.openWaits(w.hub, w.key.SessionID)
	if err != nil || len(waits2) != 1 || waits2[0].Intervention.ID == waits1[0].Intervention.ID {
		t.Fatalf("second same-second dialog_wait collided with first: first=%+v second=%+v err=%v", waits1, waits2, err)
	}
}
