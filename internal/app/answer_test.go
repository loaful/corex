package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// askRow keeps a lead's question in the Hub's inbox of an Epic of the Hub and
// opens its intervention: the row as it was kept, the source that numbers it,
// and the occurrence id of the intervention it raised.
func askRow(t *testing.T, e Env, hub, session, question, dedupe string) (store.HubInboxEntry, store.InterventionSource, string) {
	t.Helper()
	x, _, err := e.Store.AppendHubInbox(context.Background(), hub, store.HubInboxEntry{Epic: session, HubKey: core.NewHubKey(fakeServer, hub),
		Kind: store.InboxAttention, Subject: attentionQuestion, Body: question, By: "agy-05", DedupeKey: dedupe}, e.Now())
	if err != nil {
		t.Fatal(err)
	}
	e.noteInterventionOfAttention(context.Background(), session, x)
	src := sourceOfRow(t, x)
	return x, src, InterventionID(store.InterventionLeadQuestion, src.Key())
}

func boolPtr(b bool) *bool { return &b }

// An answer to a lead's question claims the occurrence it answers, once: the
// reply that claims it is sent — its receipt naming the occurrence and the
// source it answered — and the claim shows in the Epic's state and on its
// Hub's journal. Another answer to the same occurrence, of another operation
// or of another channel, sends and keeps nothing: it says what became of the
// answer that claimed it.
func TestAnAnswerClaimsItsOccurrenceOnce(t *testing.T) {
	e, hub := relayWorld(t)
	ctx := context.Background()
	q, src, id := askRow(t, e, hub, "session:e", "Which branch?", "ask-1")
	_, before, _, err := e.Store.JournalSince(hub, 0, 0)
	if err != nil {
		t.Fatal(err)
	}

	first, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "main", OpID: "card-1",
		Expect: &ReplyExpect{StoreID: src.StoreID, Intervention: id, Stopped: boolPtr(false)}})
	if err != nil || first.MsgID == "" || !first.Claimed || first.Claim != claimConfirmed ||
		first.Intervention != id || first.Source == nil || first.Source.Hub != src.Hub ||
		first.Source.StoreID != src.StoreID || first.Source.Seq != src.Seq {
		t.Fatalf("the answer that claimed the question: %+v %v", first, err)
	}
	it := interventionOf(t, e, "session:e", store.InterventionLeadQuestion, src.Key())
	if it.Status != store.InterventionResolved || it.ResolvedReason != resolveAnswered || it.Claim == nil || it.Claim.Op != "card-1" {
		t.Fatalf("the answered question: %+v", it)
	}
	changes, _, _, err := e.Store.JournalSince(hub, before, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 2 || changes[0].Event != "intervention_claimed" || !slices.Equal(changes[0].Updated, []string{id}) ||
		changes[1].Event != "intervention_resolved" || len(changes[1].Resolved) != 1 || changes[1].Resolved[0].ID != id {
		t.Fatalf("the journal of the answer: %+v", changes)
	}
	kept, _ := e.Store.HubInbox(hub)
	// Another channel's answer to the same occurrence: another op, another
	// reply, sent nothing and kept nothing.
	second, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "main", OpID: "tui-2",
		Expect: &ReplyExpect{StoreID: src.StoreID, Intervention: id, Stopped: boolPtr(false)}})
	if err != nil || second.Claimed || second.Claim != claimConfirmed || second.MsgID != "" || second.Seq != 0 || second.Intervention != id {
		t.Fatalf("a second answer to the same occurrence: %+v %v", second, err)
	}
	// So did an answer without a fence, of a third op.
	third, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "main", OpID: "tui-3"})
	if err != nil || third.Claimed || third.Claim != claimConfirmed || third.MsgID != "" {
		t.Fatalf("an unfenced answer to the answered occurrence: %+v %v", third, err)
	}
	if after, _ := e.Store.HubInbox(hub); len(after) != len(kept) {
		t.Fatalf("an answer that claimed nothing was kept: %+v", after)
	}
	if x := interventionOf(t, e, "session:e", store.InterventionLeadQuestion, src.Key()); x.Claim.Op != "card-1" || x.ResolvedReason != resolveAnswered {
		t.Fatalf("the question after the answers that claimed nothing: %+v", x)
	}
}

// A fenced reply answers the occurrence it was asked about and no other. The
// entry it names must be numbered by the store the fence names (an inbox that
// began again numbers the same seq another entry: an old card's answer sends
// nothing), the entry must have raised the intervention the fence names, and
// the Epic's stop must be the one the fence expected.
func TestAFencedReplyAnswersOnlyTheOccurrenceItSaw(t *testing.T) {
	e, hub := relayWorld(t)
	ctx := context.Background()
	q, src, id := askRow(t, e, hub, "session:e", "Which branch?", "ask-1")
	other, _, oid := askRow(t, e, hub, "session:e", "And when?", "ask-2")
	open := func(what string, xs ...store.HubInboxEntry) {
		t.Helper()
		for _, x := range xs {
			if it := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, x); it.Status != store.InterventionOpen {
				t.Fatalf("%s: %+v", what, it)
			}
		}
	}
	// The fence names another entry's intervention.
	if _, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "main", OpID: "card-x",
		Expect: &ReplyExpect{StoreID: src.StoreID, Intervention: oid, Stopped: boolPtr(false)}}); codeOf(err) != fault.Conflict || reasonOf(err) != reasonStaleSource {
		t.Fatalf("a fence naming another intervention: %v", err)
	}
	// The session is not the entry's Epic.
	if _, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, Session: "session:x", ReplyTo: q.Seq, Body: "main", OpID: "card-y",
		Expect: &ReplyExpect{StoreID: src.StoreID, Intervention: id, Stopped: boolPtr(false)}}); codeOf(err) != fault.Conflict || reasonOf(err) != reasonStaleSource {
		t.Fatalf("a fence naming another Epic: %v", err)
	}
	// The Epic's stop is not what the fence expected: a stop that is there
	// now is not one the answer was asked to end.
	if _, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "main", OpID: "card-z",
		Expect: &ReplyExpect{StoreID: src.StoreID, Intervention: id, Stopped: boolPtr(true)}}); codeOf(err) != fault.Conflict || reasonOf(err) != reasonStoppedChanged {
		t.Fatalf("a fence expecting a stop: %v", err)
	}
	open("after the fences that did not match", q, other)

	// The inbox began again: its seq 1 is another entry, raised another
	// question, in another store. The old card's answer names the old store,
	// and sends nothing; the new entry's own fence answers it.
	if err := os.RemoveAll(filepath.Dir(e.Paths.HubInboxPath(hub))); err != nil {
		t.Fatal(err)
	}
	fresh, fsrc, fid := askRow(t, e, hub, "session:e", "Which branch, again?", "ask-1")
	if fresh.Seq != 1 || fsrc.StoreID == src.StoreID || fid == id {
		t.Fatalf("the new generator's entry %d: %+v %q", fresh.Seq, fsrc, fid)
	}
	if _, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: fresh.Seq, Body: "main", OpID: "card-old",
		Expect: &ReplyExpect{StoreID: src.StoreID, Intervention: id, Stopped: boolPtr(false)}}); codeOf(err) != fault.Conflict || reasonOf(err) != reasonStaleSource {
		t.Fatalf("a stale card's reply across the store reset: %v", err)
	}
	if after, _ := e.Store.HubInbox(hub); len(after) != 1 {
		t.Fatalf("a stale card's reply was kept: %+v", after)
	}
	if it := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, fresh); it.Status != store.InterventionOpen {
		t.Fatalf("the stale card's answer resolved the new question: %+v", it)
	}
	res, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: fresh.Seq, Body: "main", OpID: "card-new",
		Expect: &ReplyExpect{StoreID: fsrc.StoreID, Intervention: fid, Stopped: boolPtr(false)}})
	if err != nil || res.MsgID == "" || !res.Claimed || res.Claim != claimConfirmed || res.Intervention != fid {
		t.Fatalf("the new entry's own answer: %+v %v", res, err)
	}
	if it := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, fresh); it.Status != store.InterventionResolved {
		t.Fatalf("the new question after its own answer: %+v", it)
	}

	// A reply to a question of an Epic that is stopped now, from a fence that
	// expected it running: refused. From a fence that expected the stop: sent,
	// and the stop ends with it.
	next, nsrc, nid := askRow(t, e, hub, "session:e", "Which branch, still?", "ask-3")
	if err := e.Store.PutEpicStop(store.EpicStop{SessionID: "session:e", By: "claude-02", At: e.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: next.Seq, Body: "main", OpID: "card-s0",
		Expect: &ReplyExpect{StoreID: nsrc.StoreID, Intervention: nid, Stopped: boolPtr(false)}}); codeOf(err) != fault.Conflict || reasonOf(err) != reasonStoppedChanged {
		t.Fatalf("a fence expecting no stop of a stopped Epic: %v", err)
	}
	if _, stopped, err := e.Store.EpicStop("session:e"); err != nil || !stopped {
		t.Fatalf("a refused answer ended the stop: %v %v", stopped, err)
	}
	res2, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: next.Seq, Body: "main", OpID: "card-s1",
		Expect: &ReplyExpect{StoreID: nsrc.StoreID, Intervention: nid, Stopped: boolPtr(true)}})
	if err != nil || res2.MsgID == "" || !res2.Claimed {
		t.Fatalf("the answer a stop was expected for: %+v %v", res2, err)
	}
	if _, stopped, err := e.Store.EpicStop("session:e"); err != nil || stopped {
		t.Fatalf("the answer that was expected to end the stop left it: %v %v", stopped, err)
	}
	// A fence is a whole fence: it names its op id, its entry, the store that
	// numbered it, the intervention, and the stop.
	for _, tc := range []struct {
		what string
		r    HubSendRequest
	}{
		{"no op id", HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "a", Expect: &ReplyExpect{StoreID: src.StoreID, Intervention: id, Stopped: boolPtr(false)}}},
		{"no entry", HubSendRequest{Hub: hub, Body: "a", OpID: "card-f1", Expect: &ReplyExpect{StoreID: src.StoreID, Intervention: id, Stopped: boolPtr(false)}}},
		{"no store", HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "a", OpID: "card-f2", Expect: &ReplyExpect{Intervention: id, Stopped: boolPtr(false)}}},
		{"no intervention", HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "a", OpID: "card-f3", Expect: &ReplyExpect{StoreID: src.StoreID, Stopped: boolPtr(false)}}},
		{"no stop", HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "a", OpID: "card-f4", Expect: &ReplyExpect{StoreID: src.StoreID, Intervention: id}}},
	} {
		if _, err := e.SendToLead(ctx, userEnv, tc.r); !errors.Is(err, ErrUsage) {
			t.Errorf("a fence with %s: %v", tc.what, err)
		}
	}
}

// fence is the fence of a reply to the entry x, which raised the occurrence id
// of kind, expecting the Epic's stop to be stopped (or not).
func fence(src store.InterventionSource, id string, stopped bool) *ReplyExpect {
	return &ReplyExpect{StoreID: src.StoreID, Intervention: id, Stopped: boolPtr(stopped)}
}

// A stale fence never reaches a kind-specific dispatch: after the inbox began
// again, a message to a project at the old seq is no intervention's entry, and
// the old card's fence is refused before anything is kept. An entry that is no
// answerable attention row is refused the same way, in the same store.
func TestAFenceRefusesAnEntryThatIsNoIntervention(t *testing.T) {
	e, hub := relayWorld(t)
	ctx := context.Background()
	q, src, id := askRow(t, e, hub, "session:e", "Which branch?", "ask-1")

	// The inbox began again, and what stands at the old seq is a message to a
	// project with a Coordinator's task in it.
	if err := os.RemoveAll(filepath.Dir(e.Paths.HubInboxPath(hub))); err != nil {
		t.Fatal(err)
	}
	msg, _, err := e.Store.AppendHubInbox(ctx, hub, store.HubInboxEntry{Kind: store.InboxMessage, Project: "alpha", Body: "ship it", By: "claude-02", DedupeKey: "msg-1"}, e.Now())
	if err != nil || msg.Seq != 1 {
		t.Fatalf("the message at seq %d: %v", msg.Seq, err)
	}
	if q.Seq != msg.Seq {
		t.Fatalf("the question is at %d, the message at %d", q.Seq, msg.Seq)
	}
	if _, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: msg.Seq, Body: "main", OpID: "card-old", Expect: fence(src, id, false)}); codeOf(err) != fault.Conflict || reasonOf(err) != reasonStaleSource {
		t.Fatalf("a stale card's fence to a message: %v", err)
	}
	if after, _ := e.Store.HubInbox(hub); len(after) != 1 {
		t.Fatalf("a stale card's fence kept a row: %+v", after)
	}

	// In one store: an entry that raised no answerable occurrence — a
	// hand-back — is refused a fence that names one.
	hb, _, err := e.Store.AppendHubInbox(ctx, hub, store.HubInboxEntry{Epic: "session:e", HubKey: core.NewHubKey(fakeServer, hub), Kind: store.InboxHandBack,
		HandBackSeq: 1, Digest: "d", Body: "done", By: "agy-05", DedupeKey: "hb-1"}, e.Now())
	if err != nil {
		t.Fatal(err)
	}
	cur, _, err := e.Store.HubInboxAt(ctx, hub, hb.Seq)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: hb.Seq, Body: "ok", OpID: "card-hb", Expect: fence(src, id, false)}); codeOf(err) != fault.Conflict || reasonOf(err) != reasonStaleSource {
		t.Fatalf("a fence naming an occurrence an entry never raised: %v", err)
	}
	if cur.StoreID == "" || cur.Seq != hb.Seq {
		t.Fatalf("the hand-back's entry: %+v", cur)
	}
}

// A fenced answer that ended the Epic's stop is the same request on its
// retry: its confirmed receipt replays whatever the stop is now, and no lock
// is waited on for anything but the claim. Another request under the same op
// id is refused.
func TestAFencedAnswerThatEndedTheStopReplaysItsReceipt(t *testing.T) {
	e, hub := relayWorld(t)
	ctx := context.Background()
	q, src, id := askRow(t, e, hub, "session:e", "Which branch?", "ask-1")
	if err := e.Store.PutEpicStop(store.EpicStop{SessionID: "session:e", By: "claude-02", At: e.Now()}); err != nil {
		t.Fatal(err)
	}
	req := HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "main", OpID: "card-1", Expect: fence(src, id, true)}
	first, err := e.SendToLead(ctx, userEnv, req)
	if err != nil || first.MsgID == "" || !first.Claimed || first.Claim != claimConfirmed {
		t.Fatalf("the answer that ended the stop: %+v %v", first, err)
	}
	if _, stopped, err := e.Store.EpicStop("session:e"); err != nil || stopped {
		t.Fatalf("the stop after the answer: %v %v", stopped, err)
	}
	again, err := e.SendToLead(ctx, userEnv, req)
	if err != nil || !again.Replayed || again.MsgID != first.MsgID || again.Seq != first.Seq || again.Claimed != first.Claimed || again.Claim != first.Claim {
		t.Fatalf("the retry of the answer that ended the stop: %+v %v", again, err)
	}
	if after, _ := e.Store.HubInbox(hub); len(after) != 2 {
		t.Fatalf("the retry kept another row: %+v", after)
	}
	// The same op id with another request is refused: the receipt is not its.
	other := req
	other.Body = "release"
	if _, err := e.SendToLead(ctx, userEnv, other); codeOf(err) != fault.Conflict || reasonOf(err) != "op_id_reused" {
		t.Fatalf("another request under the op id: %v", err)
	}
	// So is one with another fence: the expected stop is part of the request.
	flipped := req
	flipped.Expect = fence(src, id, false)
	if _, err := e.SendToLead(ctx, userEnv, flipped); codeOf(err) != fault.Conflict || reasonOf(err) != "op_id_reused" {
		t.Fatalf("another fence under the op id: %v", err)
	}
}

// An operation whose reply to one question was kept (and whose delivery
// failed) is never served to another question: reusing its op id on a second
// question is refused before it claims anything, so the second question stays
// open for a fresh operation.
func TestAnOperationUsedForAnotherRequestClaimsNothing(t *testing.T) {
	e, hub := relayWorld(t)
	ctx := context.Background()
	q1, src1, id1 := askRow(t, e, hub, "session:e", "Which branch?", "ask-1")
	q2, src2, id2 := askRow(t, e, hub, "session:e", "And when?", "ask-2")
	real := e.AMQ
	e.AMQ = failingPost{Queue: real}
	if _, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q1.Seq, Body: "main", OpID: "op-x", Expect: fence(src1, id1, false)}); err == nil {
		t.Fatal("the reply to the first question was sent under a failing amq")
	}
	e.AMQ = real
	if it := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q1); it.Claim == nil || it.Claim.Op != "op-x" {
		t.Fatalf("the first question's claim: %+v", it)
	}
	// The same op id on the second question: refused, and no claim of op-x is
	// taken on it.
	if _, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q2.Seq, Body: "later", OpID: "op-x", Expect: fence(src2, id2, false)}); codeOf(err) != fault.Conflict || reasonOf(err) != "op_id_reused" {
		t.Fatalf("the second question under the first's op id: %v", err)
	}
	if it := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q2); it.Claim != nil || it.Status != store.InterventionOpen {
		t.Fatalf("the second question after the reused op id: %+v", it)
	}
	// A fresh operation answers it.
	res, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q2.Seq, Body: "friday", OpID: "op-y", Expect: fence(src2, id2, false)})
	if err != nil || res.MsgID == "" || !res.Claimed || res.Claim != claimConfirmed {
		t.Fatalf("the second question's own answer: %+v %v", res, err)
	}
	if it := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q2); it.Status != store.InterventionResolved || it.ResolvedReason != resolveAnswered {
		t.Fatalf("the second question after its own answer: %+v", it)
	}
	// The first question's own operation still has its claim, and never
	// claimed the second for another request; another operation cannot claim
	// it.
	if it := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q1); it.Claim == nil || it.Claim.Op != "op-x" || it.Status != store.InterventionOpen {
		t.Fatalf("the first question: %+v", it)
	}
	// A request whose lead lookup fails claims nothing: no claim is left for
	// a reply that was never sent.
	q3, src3, id3 := askRow(t, e, hub, "session:e", "Which database?", "ask-3")
	leave(t, e, "agy-05")
	if _, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q3.Seq, Body: "postgres", OpID: "op-z", Expect: fence(src3, id3, false)}); err == nil {
		t.Fatal("a reply with no live lead was sent")
	}
	if it := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q3); it.Claim != nil || it.Status != store.InterventionOpen {
		t.Fatalf("a reply that was never sent left a claim: %+v", it)
	}
}

// An ordinary answer (no --op-id) is named by its occurrence: a send that
// proved undelivered is sent again by running the same command again, the
// same row and the same claim, and a delivery whose outcome is not known
// keeps its claim and is never posted to twice.
func TestAnOrdinaryAnswerWithoutAnOpIDSendsAgainAfterACleanFailure(t *testing.T) {
	e, hub := relayWorld(t)
	ctx := context.Background()
	q, _, id := askRow(t, e, hub, "session:e", "Which branch?", "ask-1")
	real := e.AMQ
	e.AMQ = failingPost{Queue: real}
	req := HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "main"}
	if _, err := e.SendToLead(ctx, userEnv, req); err == nil {
		t.Fatal("the answer was sent under a failing amq")
	}
	e.AMQ = real
	it := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q)
	if it.Claim == nil || it.Claim.Op != answerOperation(id) || it.Status != store.InterventionOpen {
		t.Fatalf("after the clean failure: %+v", it)
	}
	first, err := e.SendToLead(ctx, userEnv, req)
	if err != nil || first.MsgID == "" || !first.Claimed || first.Claim != claimConfirmed {
		t.Fatalf("the same command again: %+v %v", first, err)
	}
	if it := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q); it.Status != store.InterventionResolved || it.ResolvedReason != resolveAnswered {
		t.Fatalf("the question after the answer: %+v", it)
	}
	// The same answer again is the same operation and replays its receipt.
	again, err := e.SendToLead(ctx, userEnv, req)
	if err != nil || !again.Replayed || again.MsgID != first.MsgID || again.Seq != first.Seq {
		t.Fatalf("the same answer again: %+v %v", again, err)
	}
	if after, _ := e.Store.HubInbox(hub); len(after) != 2 {
		t.Fatalf("the inbox after the retries: %+v", after)
	}

	// A delivery whose outcome is not known keeps the claim: the answer is not
	// posted again, and the claim stays with the operation.
	q3, _, id3 := askRow(t, e, hub, "session:e", "Which cache?", "ask-3")
	op3 := answerOperation(id3)
	parent, _, err := e.Store.HubInboxAt(ctx, hub, q3.Seq)
	if err != nil {
		t.Fatal(err)
	}
	src3, _ := rowSource(parent)
	if _, _, err := e.Store.AppendHubInbox(ctx, hub, store.HubInboxEntry{Epic: "session:e", HubKey: core.NewHubKey(fakeServer, hub), Kind: store.InboxOperator,
		Body: "redis", InReplyTo: q3.Seq, By: core.UserHandle, DedupeKey: "operator:" + op3, Delivery: "tok-q3",
		Answer: &store.HubInboxAnswer{Intervention: id3, StoreID: src3.StoreID, Seq: src3.Seq}}, e.Now()); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.PutHubInboxDelivery(hub, "tok-q3", store.HubInboxDelivery{State: store.DeliveryAttempted, AttemptedTo: []core.Handle{"agy-05"}, RoutedTo: "agy-05"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q3.Seq, Body: "redis"}); codeOf(err) != fault.FailedPrecondition || reasonOf(err) != "relay_delivery_pending" {
		t.Fatalf("the retry of an answer whose delivery is not known: %v", err)
	}
	if it := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q3); it.Status != store.InterventionOpen || it.Claim == nil || it.Claim.Op != op3 {
		t.Fatalf("the question whose answer is in flight: %+v", it)
	}
}

// A reply preview settles nothing: an inbox whose store was never settled (a
// log an older corex wrote, with no record of a store) keeps no record after
// the preview, and the preview names no store and no occurrence. A fence on
// such an inbox is refused: the generation it names cannot be verified, and a
// preview writes nothing to settle one. The reply itself settles the store.
func TestAReplyPreviewSettlesNoStore(t *testing.T) {
	e, hub := relayWorld(t)
	ctx := context.Background()
	q, src, id := askRow(t, e, hub, "session:e", "Which branch?", "ask-1")
	meta := filepath.Join(filepath.Dir(e.Paths.HubInboxPath(hub)), "hub.json")
	// The store record gone: an inbox as an older corex left it.
	if err := os.Remove(meta); err != nil {
		t.Fatal(err)
	}
	res, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "main", DryRun: true})
	if err != nil || !res.DryRun || res.MsgID != "" || res.Seq != 0 || res.Intervention != "" || res.Source != nil {
		t.Fatalf("the preview of a reply to an unsettled inbox: %+v %v", res, err)
	}
	if _, err := os.Stat(meta); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a reply preview settled the inbox's store: %v", err)
	}
	if _, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "main", OpID: "card-1", DryRun: true,
		Expect: fence(src, id, false)}); codeOf(err) != fault.FailedPrecondition || reasonOf(err) != reasonStoreUnsettled {
		t.Fatalf("a fenced preview of an unsettled inbox: %v", err)
	}
	if _, err := os.Stat(meta); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a fenced preview settled the inbox's store: %v", err)
	}
	// Settled by the reply itself, with the fence it was asked for.
	if _, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "main", OpID: "card-2"}); err != nil {
		t.Fatalf("the reply to an unsettled inbox: %v", err)
	}
	if _, err := os.Stat(meta); err != nil {
		t.Fatalf("the reply settled no store: %v", err)
	}
}
