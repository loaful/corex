package app

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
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
	if err := e.noteInterventionOfAttention(context.Background(), session, x); err != nil {
		t.Fatal(err)
	}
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
	if it.Status != store.InterventionResolved || it.ResolvedReason != resolveAnswered || it.Answer == nil || it.Answer.Op != "card-1" {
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
	if x := interventionOf(t, e, "session:e", store.InterventionLeadQuestion, src.Key()); x.Answer.Op != "card-1" || x.ResolvedReason != resolveAnswered {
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
	if it := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q1); it.Answer == nil || it.Answer.Op != "op-x" {
		t.Fatalf("the first question's claim: %+v", it)
	}
	// The same op id on the second question: refused, and no claim of op-x is
	// taken on it.
	if _, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q2.Seq, Body: "later", OpID: "op-x", Expect: fence(src2, id2, false)}); codeOf(err) != fault.Conflict || reasonOf(err) != "op_id_reused" {
		t.Fatalf("the second question under the first's op id: %v", err)
	}
	if it := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q2); it.Answer != nil || it.Status != store.InterventionOpen {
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
	if it := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q1); it.Answer == nil || it.Answer.Op != "op-x" || it.Status != store.InterventionOpen {
		t.Fatalf("the first question: %+v", it)
	}
	// A request whose lead lookup fails claims nothing: no claim is left for
	// a reply that was never sent.
	q3, src3, id3 := askRow(t, e, hub, "session:e", "Which database?", "ask-3")
	leave(t, e, "agy-05")
	if _, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q3.Seq, Body: "postgres", OpID: "op-z", Expect: fence(src3, id3, false)}); err == nil {
		t.Fatal("a reply with no live lead was sent")
	}
	if it := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q3); it.Answer != nil || it.Status != store.InterventionOpen {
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
	if it.Answer == nil || it.Answer.Op != answerOperation(id) || it.Status != store.InterventionOpen {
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
	q3req := replyRequest{Hub: hub, Epic: "session:e", Body: "redis", InReplyTo: q3.Seq, Intervention: id3, StoreID: src3.StoreID, Seq: src3.Seq}
	if dec, err := e.claimAnswer(ctx, "session:e", id3, op3, q3req, e.Now()); err != nil || dec.outcome != answerTake {
		t.Fatalf("claim the answer to the third question: %+v %v", dec, err)
	}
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
	if it := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q3); it.Status != store.InterventionOpen || it.Answer == nil || it.Answer.Op != op3 {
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

// A stopped fenced answer that reached AMQ and died before its delivery
// record is recovered on the identical retry: the relay is found in the
// mailbox the attempt named, recorded delivered, and replayed — before the
// stop the fence expects is read again, and lifting no stop: a stop that is
// there now stays.
func TestAStoppedFencedAnswerInterruptedBeforeItsRecordRecovers(t *testing.T) {
	e, hub := relayWorld(t)
	ctx := context.Background()
	q, src, id := askRow(t, e, hub, "session:e", "Which branch?", "ask-1")
	if err := e.Store.PutEpicStop(store.EpicStop{SessionID: "session:e", By: "claude-02", At: e.Now()}); err != nil {
		t.Fatal(err)
	}
	req := HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "main", OpID: "card-1", Expect: fence(src, id, true)}
	first, err := e.SendToLead(ctx, userEnv, req)
	if err != nil || first.MsgID == "" || first.Claim != claimConfirmed {
		t.Fatalf("the answer that ended the stop: %+v %v", first, err)
	}
	// The state a process dying between AMQ accepting the reply and the
	// delivery record held: the stop lifted, the attempt recorded, the reply
	// in the mailbox, the question still open, the claim kept.
	row, ok, err := e.Store.HubInboxByKey(hub, "operator:card-1")
	if err != nil || !ok || row.Delivery == "" {
		t.Fatalf("the reply's row: %+v %v %v", row, ok, err)
	}
	if err := e.Store.PutHubInboxDelivery(hub, row.Delivery, store.HubInboxDelivery{State: store.DeliveryAttempted, AttemptedTo: []core.Handle{"agy-05"}, RoutedTo: "agy-05"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Store.CommitEpicState(ctx, "session:e", e.Now(), func(st *store.EpicState) error {
		it := st.Intervention(id)
		it.Status, it.ResolvedAt, it.ResolvedReason = store.InterventionOpen, nil, ""
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// The stop the fence expected is gone — the first send ended it — and the
	// retry reconciles what that send already did instead of reading the stop
	// again: replaying the receipt it never got to record.
	again, err := e.SendToLead(ctx, userEnv, req)
	if err != nil || !again.Replayed || again.MsgID != first.MsgID || again.Claim != claimConfirmed || !again.Claimed {
		t.Fatalf("the retry of the interrupted answer: %+v %v", again, err)
	}
	if _, stopped, err := e.Store.EpicStop("session:e"); err != nil || stopped {
		t.Fatalf("the recovery put a stop back: %v %v", stopped, err)
	}
	if x := interventionOf(t, e, "session:e", store.InterventionLeadQuestion, src.Key()); x.Status != store.InterventionResolved || x.ResolvedReason != resolveAnswered {
		t.Fatalf("the question after the recovery: %+v", x)
	}
	if ids, _ := amq.IDs(e.Paths.Root(), "agy-05", amq.BoxUnread); len(ids) != 1 {
		t.Errorf("the recovery mailed the reply again: %v", ids)
	}
}

// An operation whose only durable record is its claim — the send was
// interrupted before its reply row — is still bound to that request: it
// cannot claim another occurrence, and retrying the original request answers
// its own question.
func TestAnOperationWhoseClaimIsAllItKeptStaysBoundToIt(t *testing.T) {
	e, hub := relayWorld(t)
	ctx := context.Background()
	q1, src1, id1 := askRow(t, e, hub, "session:e", "Which branch?", "ask-1")
	q2, src2, id2 := askRow(t, e, hub, "session:e", "And when?", "ask-2")
	q1req := replyRequest{Hub: hub, Epic: "session:e", Body: "main", InReplyTo: q1.Seq, Intervention: id1, StoreID: src1.StoreID, Seq: src1.Seq, Fenced: true, Stopped: boolPtr(false)}
	if dec, err := e.claimAnswer(ctx, "session:e", id1, "op-x", q1req, e.Now()); err != nil || dec.outcome != answerTake {
		t.Fatalf("claim the first answer: %+v %v", dec, err)
	}
	// The same operation on the second question: refused, claiming nothing.
	if _, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q2.Seq, Body: "friday", OpID: "op-x", Expect: fence(src2, id2, false)}); codeOf(err) != fault.Conflict || reasonOf(err) != "op_id_reused" {
		t.Fatalf("the bound operation on another question: %v", err)
	}
	if it := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q2); it.Answer != nil || it.Status != store.InterventionOpen {
		t.Fatalf("the second question after the bound operation: %+v", it)
	}
	// The original request still answers its own question.
	res, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q1.Seq, Body: "main", OpID: "op-x", Expect: fence(src1, id1, false)})
	if err != nil || res.MsgID == "" || !res.Claimed || res.Claim != claimConfirmed {
		t.Fatalf("the original request: %+v %v", res, err)
	}
	if it := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q1); it.Status != store.InterventionResolved || it.ResolvedReason != resolveAnswered {
		t.Fatalf("the first question: %+v", it)
	}
	// A fresh operation answers the second one.
	if res, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q2.Seq, Body: "friday", OpID: "op-y", Expect: fence(src2, id2, false)}); err != nil || res.MsgID == "" || !res.Claimed {
		t.Fatalf("the second question's own answer: %+v %v", res, err)
	}

	// A reply the inbox can never keep (a line past the longest one) is
	// refused before its claim is taken, so correcting the body answers the
	// question.
	q3, src3, id3 := askRow(t, e, hub, "session:e", "Which cache?", "ask-3")
	if _, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q3.Seq, Body: strings.Repeat("x", store.HubInboxMaxLine), OpID: "op-long", Expect: fence(src3, id3, false)}); err == nil {
		t.Fatal("a reply longer than a Hub inbox line was sent")
	}
	if it := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q3); it.Answer != nil || it.Status != store.InterventionOpen {
		t.Fatalf("a reply the inbox cannot keep left a claim: %+v", it)
	}
	if res, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q3.Seq, Body: "redis", OpID: "op-y2", Expect: fence(src3, id3, false)}); err != nil || res.MsgID == "" || !res.Claimed {
		t.Fatalf("the corrected reply: %+v %v", res, err)
	}
}

// An ordinary answer (no --op-id) enters AMQ only over a committed attempt
// record: when the record cannot be written, nothing is posted, the claim is
// kept for the same command, and a retry after the record can be written
// sends the answer once.
func TestAnOrdinaryAnswerEntersAMQOnlyOverAnAttemptRecord(t *testing.T) {
	e, hub := relayWorld(t)
	ctx := context.Background()
	q, _, id := askRow(t, e, hub, "session:e", "Which branch?", "ask-1")
	dir := filepath.Join(filepath.Dir(e.Paths.HubInboxPath(hub)), "delivered")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	req := HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "main"}
	if _, err := e.SendToLead(ctx, userEnv, req); err == nil {
		t.Fatal("an answer was posted with no attempt record")
	}
	if ids, _ := amq.IDs(e.Paths.Root(), "agy-05", amq.BoxUnread); len(ids) != 0 {
		t.Fatalf("an answer with no attempt record entered AMQ: %v", ids)
	}
	if it := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q); it.Status != store.InterventionOpen || it.Answer == nil || it.Answer.Op != answerOperation(id) {
		t.Fatalf("the question after the refused attempt record: %+v", it)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	res, err := e.SendToLead(ctx, userEnv, req)
	if err != nil || res.MsgID == "" || !res.Claimed || res.Claim != claimConfirmed {
		t.Fatalf("the same command once the record can be written: %+v %v", res, err)
	}
	if ids, _ := amq.IDs(e.Paths.Root(), "agy-05", amq.BoxUnread); len(ids) != 1 {
		t.Errorf("the answer was mailed %d times: %v", len(ids), ids)
	}
	if it := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q); it.Status != store.InterventionResolved || it.ResolvedReason != resolveAnswered {
		t.Fatalf("the question after the answer: %+v", it)
	}
}

// A reply preview writes nothing at all: an inbox an older corex left (a long
// log with neither a store record nor a derived index) keeps no record and no
// index after the preview, and the preview names no store and no occurrence.
// A fence on such an inbox is refused: the generation it names cannot be
// verified, and a preview writes nothing to settle one.
func TestAReplyPreviewSettlesNothing(t *testing.T) {
	e, hub := relayWorld(t)
	ctx := context.Background()
	q, src, id := askRow(t, e, hub, "session:e", "Which branch?", "ask-1")
	// A long log: past the point where some reads would build the index.
	for i := range 40 {
		if _, _, err := e.Store.AppendHubInbox(ctx, hub, store.HubInboxEntry{Epic: "session:e", HubKey: core.NewHubKey(fakeServer, hub),
			Kind: store.InboxAttention, Subject: attentionGuardDenied, Body: "noise", By: "agy-05", DedupeKey: "noise-" + strconv.Itoa(i)}, e.Now()); err != nil {
			t.Fatal(err)
		}
	}
	base := filepath.Dir(e.Paths.HubInboxPath(hub))
	// The store record and the derived index gone: an inbox as an older corex
	// left it.
	for _, name := range []string{"hub.json", "inbox.idx", "inbox.keys"} {
		if err := os.Remove(filepath.Join(base, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}
	before := tree(t, base)
	res, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "main", DryRun: true})
	if err != nil || !res.DryRun || res.MsgID != "" || res.Seq != 0 || res.Intervention != "" || res.Source != nil {
		t.Fatalf("the preview of a reply to an unsettled inbox: %+v %v", res, err)
	}
	if after := tree(t, base); len(after) != len(before) || !maps.Equal(before, after) {
		t.Fatalf("a reply preview wrote %v", after)
	}
	if _, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "main", OpID: "card-1", DryRun: true,
		Expect: fence(src, id, false)}); codeOf(err) != fault.FailedPrecondition || reasonOf(err) != reasonStoreUnsettled {
		t.Fatalf("a fenced preview of an unsettled inbox: %v", err)
	}
	if after := tree(t, base); len(after) != len(before) || !maps.Equal(before, after) {
		t.Fatalf("a fenced preview wrote %v", after)
	}
	// Settled by the reply itself.
	if _, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "main", OpID: "card-2"}); err != nil {
		t.Fatalf("the reply to an unsettled inbox: %v", err)
	}
	if _, err := os.Stat(filepath.Join(base, "hub.json")); err != nil {
		t.Fatalf("the reply settled no store: %v", err)
	}
}

// An operation that claimed an occurrence is bound to that request in its
// Hub's operator namespace — the scope of the inbox key it sends under —
// whether or not its reply row was kept: a plain message with that --op-id
// in the same Hub is refused before anything is kept or mailed, and the
// original answer still sends. The same name in another Hub's namespace is
// another operation, and is not refused.
func TestAPlainSendCannotTakeAnOperationAnAnswerClaimed(t *testing.T) {
	e, hub := relayWorld(t)
	ctx := context.Background()
	q, src, id := askRow(t, e, hub, "session:e", "Which branch?", "ask-1")
	qreq := replyRequest{Hub: hub, Epic: "session:e", Body: "main", InReplyTo: q.Seq, Intervention: id, StoreID: src.StoreID, Seq: src.Seq, Fenced: true, Stopped: boolPtr(false)}
	if dec, err := e.claimAnswer(ctx, "session:e", id, "op-shared", qreq, e.Now()); err != nil || dec.outcome != answerTake {
		t.Fatalf("claim the answer: %+v %v", dec, err)
	}
	if _, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, Session: "session:e", Body: "a note", OpID: "op-shared"}); codeOf(err) != fault.Conflict || reasonOf(err) != "op_id_reused" {
		t.Fatalf("a plain message under the claimed operation: %v", err)
	}
	if rows, _, err := e.Store.QueryHubInbox(hub, store.HubInboxQuery{Kind: store.InboxOperator}); err != nil || len(rows) != 0 {
		t.Fatalf("a plain message refused for the bound operation was kept: %+v %v", rows, err)
	}
	if ids, _ := amq.IDs(e.Paths.Root(), "agy-05", amq.BoxUnread); len(ids) != 0 {
		t.Fatalf("a plain message refused for the bound operation was mailed: %v", ids)
	}
	// Another Hub's namespace: the name is no operation of this claim's.
	if err := e.checkOperation(t.TempDir(), "op-shared", replyRequest{Hub: hub, Epic: "session:e", Body: "a note"}); err != nil {
		t.Fatalf("the operation in another Hub's namespace: %v", err)
	}
	// The original answer still claims and sends under its operation.
	res, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "main", OpID: "op-shared", Expect: fence(src, id, false)})
	if err != nil || res.MsgID == "" || !res.Claimed || res.Claim != claimConfirmed {
		t.Fatalf("the original answer under its bound operation: %+v %v", res, err)
	}
	if it := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q); it.Status != store.InterventionResolved || it.ResolvedReason != resolveAnswered {
		t.Fatalf("the question after the original answer: %+v", it)
	}
}

// A fenced answer whose send ended the Epic's stop and died before recording
// its relay attempt goes on: its claim names the stop it ended, so the
// identical retry is not refused as stopped_changed — the stop is gone
// because this answer ended it — and the answer mails once, telling the lead
// of the stop. A different stop set later stands, is refused, and is not
// lifted.
func TestAnAnswerThatEndedTheStopGoesOnAfterItsSendDied(t *testing.T) {
	crashAt := func(t *testing.T, stop store.EpicStop) (Env, store.HubInboxEntry, HubSendRequest) {
		t.Helper()
		e, hub := relayWorld(t)
		q, src, id := askRow(t, e, hub, "session:e", "Which branch?", "ask-1")
		if err := e.Store.PutEpicStop(stop); err != nil {
			t.Fatal(err)
		}
		qreq := replyRequest{Hub: hub, Epic: "session:e", Body: "main", InReplyTo: q.Seq, Intervention: id, StoreID: src.StoreID, Seq: src.Seq, Fenced: true, Stopped: boolPtr(true)}
		if dec, err := e.claimAnswer(context.Background(), "session:e", id, "card-1", qreq, e.Now()); err != nil || dec.outcome != answerTake {
			t.Fatalf("claim the answer: %+v %v", dec, err)
		}
		if _, _, err := e.Store.AppendHubInbox(context.Background(), hub, store.HubInboxEntry{Epic: "session:e", HubKey: core.NewHubKey(fakeServer, hub),
			Kind: store.InboxOperator, Body: "main", InReplyTo: q.Seq, By: core.UserHandle, DedupeKey: "operator:card-1", Delivery: "tok-card-1",
			Answer: qreq.answer()}, e.Now()); err != nil {
			t.Fatal(err)
		}
		// The process died after ending the stop, before recording any attempt:
		// the clear is the reply's own operation's.
		if err := e.Store.EndEpicStop(context.Background(), "session:e", store.StopClearer{Op: "card-1", Hub: hub}, e.Now()); err != nil {
			t.Fatal(err)
		}
		req := HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "main", OpID: "card-1", Expect: fence(src, id, true)}
		return e, q, req
	}
	// The stop this reply ended being gone: the send goes on and mails once.
	e, q, req := crashAt(t, store.EpicStop{SessionID: "session:e", By: "claude-02", At: time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)})
	res, err := e.SendToLead(context.Background(), userEnv, req)
	if err != nil || res.MsgID == "" || !res.Claimed || res.Claim != claimConfirmed {
		t.Fatalf("the retry after the send died: %+v %v", res, err)
	}
	if ids, _ := amq.IDs(e.Paths.Root(), "agy-05", amq.BoxUnread); len(ids) != 1 {
		t.Fatalf("the retry mailed %d messages: %v", len(ids), ids)
	}
	body, err := readMessage(e, "agy-05", res.MsgID)
	if err != nil || !strings.Contains(body, "the user stopped the work at 2026-12-29T10:00:00Z") {
		t.Fatalf("the message the retry mailed: %q %v", body, err)
	}
	if it := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q); it.Status != store.InterventionResolved || it.ResolvedReason != resolveAnswered {
		t.Fatalf("the question after the retry: %+v", it)
	}
	// A stop set after the reply's own: refused, still standing, nothing mailed.
	own := store.EpicStop{SessionID: "session:e", By: "claude-02", At: time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)}
	later := store.EpicStop{SessionID: "session:e", By: "claude-02", At: time.Date(2026, 12, 29, 11, 0, 0, 0, time.UTC)}
	e, q, req = crashAt(t, own)
	if err := e.Store.PutEpicStop(later); err != nil {
		t.Fatal(err)
	}
	if _, err := e.SendToLead(context.Background(), userEnv, req); codeOf(err) != fault.Conflict || reasonOf(err) != reasonStoppedChanged {
		t.Fatalf("the retry with a later stop standing: %v", err)
	}
	if st, ok, err := e.Store.EpicStop("session:e"); err != nil || !ok || !sameStop(st, later) {
		t.Fatalf("the later stop after the refusal: %+v %v %v", st, ok, err)
	}
	if ids, _ := amq.IDs(e.Paths.Root(), "agy-05", amq.BoxUnread); len(ids) != 0 {
		t.Fatalf("the refused retry mailed: %v", ids)
	}
	if it := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q); it.Status != store.InterventionOpen {
		t.Fatalf("the question after the refusal: %+v", it)
	}
	// The very stop it ended still standing (a send that died before ending
	// it, or one that failed and put it back, as restoreStop does): the retry
	// ends it and mails.
	e, q, req = crashAt(t, own)
	end, has, err := e.Store.EpicStopEnd("session:e")
	if err != nil || !has {
		t.Fatalf("the stop end record: %+v %v %v", end, has, err)
	}
	back := own
	back.Epoch = end.Stop.Epoch
	if err := e.Store.PutEpicStopIfNone(back); err != nil {
		t.Fatal(err)
	}
	res, err = e.SendToLead(context.Background(), userEnv, req)
	if err != nil || res.MsgID == "" {
		t.Fatalf("the retry of the stop it ended still standing: %+v %v", res, err)
	}
	if _, ok, err := e.Store.EpicStop("session:e"); err != nil || ok {
		t.Fatalf("the stop after the retry ended it: %v %v", ok, err)
	}
	if it := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q); it.Status != store.InterventionResolved {
		t.Fatalf("the question after the retry that lifted its stop: %+v", it)
	}
}

// A relay of the inbox generation before is no proof of a delivery now: a
// delivery token names the entry it delivers, so a reply row at the same seq
// as a message of a previous generation — its own token never mailed — is
// not recovered from that old message: its attempt is unresolved, and it is
// neither reported delivered nor sent again automatically.
func TestARelayOfAnEarlierGenerationIsNoProofOfThisDelivery(t *testing.T) {
	e, hub := relayWorld(t)
	ctx := context.Background()
	q1, src1, id1 := askRow(t, e, hub, "session:e", "Which branch?", "ask-1")
	first, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q1.Seq, Body: "main", OpID: "card-1", Expect: fence(src1, id1, false)})
	if err != nil || first.MsgID == "" || first.Seq != 2 {
		t.Fatalf("the first generation's answer: %+v %v", first, err)
	}
	// The inbox begun again: another store, its numbering from 1.
	base := filepath.Dir(e.Paths.HubInboxPath(hub))
	for _, name := range []string{"inbox.jsonl", "hub.json", "inbox.idx", "inbox.keys"} {
		if err := os.Remove(filepath.Join(base, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}
	q2, src2, id2 := askRow(t, e, hub, "session:e", "And when?", "ask-2")
	if q2.Seq != 1 || src2.StoreID == src1.StoreID {
		t.Fatalf("the inbox begun again: entry %d of store %s (was %s)", q2.Seq, src2.StoreID, src1.StoreID)
	}
	qreq := replyRequest{Hub: hub, Epic: "session:e", Body: "friday", InReplyTo: q2.Seq, Intervention: id2, StoreID: src2.StoreID, Seq: src2.Seq, Fenced: true, Stopped: boolPtr(false)}
	if dec, err := e.claimAnswer(ctx, "session:e", id2, "card-2", qreq, e.Now()); err != nil || dec.outcome != answerTake {
		t.Fatalf("claim the answer: %+v %v", dec, err)
	}
	row, _, err := e.Store.AppendHubInbox(ctx, hub, store.HubInboxEntry{Epic: "session:e", HubKey: core.NewHubKey(fakeServer, hub), Kind: store.InboxOperator,
		Body: "friday", InReplyTo: q2.Seq, By: core.UserHandle, DedupeKey: "operator:card-2", Delivery: "tok-gen-2", Answer: qreq.answer()}, e.Now())
	if err != nil || row.Seq != first.Seq {
		t.Fatalf("the reply row of the new generation: %+v %v", row, err)
	}
	// Its relay attempt was recorded, and the message it would have mailed is
	// not there; the older generation's message at that seq is.
	if err := e.Store.PutHubInboxDelivery(hub, row.Delivery, store.HubInboxDelivery{State: store.DeliveryAttempted, AttemptedTo: []core.Handle{"agy-05"}, RoutedTo: "agy-05"}); err != nil {
		t.Fatal(err)
	}
	res, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q2.Seq, Body: "friday", OpID: "card-2", Expect: fence(src2, id2, false)})
	if codeOf(err) != fault.FailedPrecondition || reasonOf(err) != "relay_delivery_pending" || res.MsgID != "" {
		t.Fatalf("the retry with only an earlier generation's message there: %+v %v", res, err)
	}
	if ids, _ := amq.IDs(e.Paths.Root(), "agy-05", amq.BoxUnread); len(ids) != 1 || ids[0] != first.MsgID {
		t.Fatalf("the mailbox after the retry: %v", ids)
	}
}

// A stop that something else ended — a prompt that resumed the Epic —
// between an answer's claim and its send is not a stop the answer ended: its
// claim names that stop, but the record of the clear names an agent and no
// operation, so the identical fenced retry is refused stopped_changed, mails
// nothing, attaches no stop note, and the question waits.
func TestAResumedStopIsNotTheAnswersToHaveEnded(t *testing.T) {
	e, hub := relayWorld(t)
	ctx := context.Background()
	q, src, id := askRow(t, e, hub, "session:e", "Which branch?", "ask-1")
	stop := store.EpicStop{SessionID: "session:e", By: "claude-02", At: time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)}
	if err := e.Store.PutEpicStop(stop); err != nil {
		t.Fatal(err)
	}
	qreq := replyRequest{Hub: hub, Epic: "session:e", Body: "main", InReplyTo: q.Seq, Intervention: id, StoreID: src.StoreID, Seq: src.Seq, Fenced: true, Stopped: boolPtr(true)}
	if dec, err := e.claimAnswer(ctx, "session:e", id, "card-1", qreq, e.Now()); err != nil || dec.outcome != answerTake || dec.answer.Fence == nil || dec.answer.Fence.Against == nil || !sameStop(*dec.answer.Fence.Against, stop) {
		t.Fatalf("claim the answer while stopped: %v %+v %v", dec, dec.answer, err)
	}
	// The Epic resumed by a prompt (resumeStopped): the clear records the
	// agent that made it, not any operation.
	if err := e.Store.EndEpicStop(ctx, "session:e", store.StopClearer{Agent: "agy-05"}, e.Now()); err != nil {
		t.Fatal(err)
	}
	res, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "main", OpID: "card-1", Expect: fence(src, id, true)})
	if codeOf(err) != fault.Conflict || reasonOf(err) != reasonStoppedChanged || res.MsgID != "" {
		t.Fatalf("the retry after a prompt resumed the Epic: %+v %v", res, err)
	}
	if ids, _ := amq.IDs(e.Paths.Root(), "agy-05", amq.BoxUnread); len(ids) != 0 {
		t.Fatalf("the refused retry mailed: %v", ids)
	}
	if rows, _, err := e.Store.QueryHubInbox(hub, store.HubInboxQuery{Kind: store.InboxOperator}); err != nil || len(rows) != 0 {
		t.Fatalf("the refused retry kept a reply: %+v %v", rows, err)
	}
	if it := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q); it.Status != store.InterventionOpen {
		t.Fatalf("the question after the refusal: %+v", it)
	}
	// A dry-run preview sees the same fence: its probe of the stop is the
	// same, and writes nothing.
	if _, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "main", OpID: "card-1", DryRun: true, Expect: fence(src, id, true)}); codeOf(err) != fault.Conflict || reasonOf(err) != reasonStoppedChanged {
		t.Fatalf("the preview after a prompt resumed the Epic: %v", err)
	}
}

// An operator row kept before delivery tokens, whose relay names only the
// Hub and the entry's seq and no inbox generation, is ambiguous: such a
// relay can neither confirm the row nor prove none was made, so the retry
// fails closed instead of mailing the message again.
func TestALegacyRelayWithoutItsGenerationFailsClosed(t *testing.T) {
	e, hub := relayWorld(t)
	ctx := context.Background()
	row, _, err := e.Store.AppendHubInbox(ctx, hub, store.HubInboxEntry{Epic: "session:e", HubKey: core.NewHubKey(fakeServer, hub),
		Kind: store.InboxOperator, Thread: "hub/e/legacy", Body: "go", By: core.UserHandle, DedupeKey: "operator:legacy-1"}, e.Now())
	if err != nil || row.Seq != 1 || row.Delivery != "" {
		t.Fatalf("the legacy row: %+v %v", row, err)
	}
	rc := []byte(`{"corex_hub":{"hub":"` + hub + `","seq":1}}`)
	if _, _, err := e.post(ctx, Outgoing{From: "agy-05", To: []core.Handle{"agy-05"}, Check: true, Context: rc,
		Op:   core.Operation{Kind: core.OpOperatorRelay, System: true, Hub: core.NewHubKey(fakeServer, hub)},
		Args: []string{"--allow-self", "--labels", amq.SystemLabel, "--thread", "hub/e/legacy", "--subject", "operator hub:1: go", "--body", "go"},
	}); err != nil {
		t.Fatal(err)
	}
	if ids, _ := amq.IDs(e.Paths.Root(), "agy-05", amq.BoxUnread); len(ids) != 1 {
		t.Fatalf("the legacy relay in the mailbox: %v", ids)
	}
	res, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, Session: "session:e", Body: "go", OpID: "legacy-1"})
	if codeOf(err) != fault.FailedPrecondition || reasonOf(err) != "relay_delivery_pending" || res.MsgID != "" {
		t.Fatalf("the retry of a legacy row with an ambiguous relay there: %+v %v", res, err)
	}
	if ids, _ := amq.IDs(e.Paths.Root(), "agy-05", amq.BoxUnread); len(ids) != 1 {
		t.Fatalf("the retry mailed again: %v", ids)
	}
}

// The clear of a stop is conditional on the stop the message read: a prompt
// that resumes the Epic between that read and the clear takes the clear, the
// record names the prompt's agent and no operation, and the message is
// refused stopped_changed before anything is mailed or noted. The retry is
// refused the same way: the stop it expected was never its to have ended.
func TestAPromptThatResumesTheStopMidSendTakesTheClear(t *testing.T) {
	e, hub := relayWorld(t)
	ctx := context.Background()
	q, src, id := askRow(t, e, hub, "session:e", "Which branch?", "ask-1")
	stop := store.EpicStop{SessionID: "session:e", By: "claude-02", At: time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)}
	if err := e.Store.PutEpicStop(stop); err != nil {
		t.Fatal(err)
	}
	now := e.Now
	prompted := false
	// The prompt resumes the Epic when the send takes the time of its clear:
	// after it read the stop, before it clears it.
	e.Now = func() time.Time {
		if !prompted {
			if _, has, err := e.Store.HubInboxByKey(hub, "operator:card-1"); err == nil && has {
				prompted = true
				if err := e.Store.EndEpicStop(context.Background(), "session:e", store.StopClearer{Agent: "agy-05"}, now()); err != nil {
					t.Errorf("the prompt's clear: %v", err)
				}
			}
		}
		return now()
	}
	req := HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "main", OpID: "card-1", Expect: fence(src, id, true)}
	res, err := e.SendToLead(ctx, userEnv, req)
	if !prompted {
		t.Fatalf("the prompt never ran mid-send: %+v %v", res, err)
	}
	if codeOf(err) != fault.Conflict || reasonOf(err) != reasonStoppedChanged || res.MsgID != "" {
		t.Fatalf("the send whose stop a prompt took meanwhile: %+v %v", res, err)
	}
	if ids, _ := amq.IDs(e.Paths.Root(), "agy-05", amq.BoxUnread); len(ids) != 0 {
		t.Fatalf("the refused send mailed: %v", ids)
	}
	end, ok, err := e.Store.EpicStopEnd("session:e")
	if err != nil || !ok || end.Cleared.Agent != "agy-05" || end.Cleared.Op != "" || !end.Stop.Same(stop) {
		t.Fatalf("the record of the clear: %+v %v %v", end, ok, err)
	}
	if _, err := e.SendToLead(ctx, userEnv, req); codeOf(err) != fault.Conflict || reasonOf(err) != reasonStoppedChanged {
		t.Fatalf("the retry after the prompt's clear: %v", err)
	}
	if ids, _ := amq.IDs(e.Paths.Root(), "agy-05", amq.BoxUnread); len(ids) != 0 {
		t.Fatalf("the retry mailed: %v", ids)
	}
	if it := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q); it.Status != store.InterventionOpen {
		t.Fatalf("the question after the refusal: %+v", it)
	}
}

// A prompt that resumes the Epic after the reply's claim and before its row
// is kept leaves a fenced send the stop its fence accepted already cleared by
// someone else: the send is refused stopped_changed before anything is
// mailed, the question waits, and the identical retry is refused the same
// way.
func TestAPromptThatResumesTheStopBeforeTheRowIsKept(t *testing.T) {
	e, hub := relayWorld(t)
	ctx := context.Background()
	q, src, id := askRow(t, e, hub, "session:e", "Which branch?", "ask-1")
	stop := store.EpicStop{SessionID: "session:e", By: "claude-02", At: time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)}
	if err := e.Store.PutEpicStop(stop); err != nil {
		t.Fatal(err)
	}
	now := e.Now
	prompted := false
	// The prompt resumes the Epic once the claim is kept and before the reply
	// row is appended: the send takes the clock for the append then.
	e.Now = func() time.Time {
		if !prompted {
			if it := interventionOf(t, e, "session:e", store.InterventionLeadQuestion, src.Key()); it.Answer != nil {
				if _, has, err := e.Store.HubInboxByKey(hub, "operator:card-1"); err == nil && !has {
					prompted = true
					if err := e.Store.EndEpicStop(context.Background(), "session:e", store.StopClearer{Agent: "agy-05"}, now()); err != nil {
						t.Errorf("the prompt's clear: %v", err)
					}
				}
			}
		}
		return now()
	}
	req := HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "main", OpID: "card-1", Expect: fence(src, id, true)}
	res, err := e.SendToLead(ctx, userEnv, req)
	if !prompted {
		t.Fatalf("the prompt never ran mid-send: %+v %v", res, err)
	}
	if codeOf(err) != fault.Conflict || reasonOf(err) != reasonStoppedChanged || res.MsgID != "" {
		t.Fatalf("the fenced send whose stop a prompt resumed before its row: %+v %v", res, err)
	}
	if ids, _ := amq.IDs(e.Paths.Root(), "agy-05", amq.BoxUnread); len(ids) != 0 {
		t.Fatalf("the refused send mailed: %v", ids)
	}
	if end, ok, err := e.Store.EpicStopEnd("session:e"); err != nil || !ok || end.Cleared.Agent != "agy-05" || end.Cleared.Op != "" {
		t.Fatalf("the record of the clear: %+v %v %v", end, ok, err)
	}
	if _, err := e.SendToLead(ctx, userEnv, req); codeOf(err) != fault.Conflict || reasonOf(err) != reasonStoppedChanged {
		t.Fatalf("the retry after the prompt's clear: %v", err)
	}
	if ids, _ := amq.IDs(e.Paths.Root(), "agy-05", amq.BoxUnread); len(ids) != 0 {
		t.Fatalf("the retry mailed: %v", ids)
	}
	if it := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q); it.Status != store.InterventionOpen {
		t.Fatalf("the question after the refusal: %+v", it)
	}
}

// A fenced answer refused as stale before anything was attempted leaves its
// claim no bar to a freshly fenced answer: when the stop it expected was
// cleared by a prompt between the fence check and the claim, and when it was
// cleared after the claim and before the row, the claim is not kept (or is
// released), the question waits, and a reply of another operation with the
// current fence claims it and delivers once.
func TestARefreshedAnswerDeliversAfterAStaleFenceRefusal(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct{ name, when string }{
		{"before the claim", "before-claim"},
		{"after the claim, before the row", "before-row"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, hub := relayWorld(t)
			q, src, id := askRow(t, e, hub, "session:e", "Which branch?", "ask-1")
			stop := store.EpicStop{SessionID: "session:e", By: "claude-02", At: time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)}
			if err := e.Store.PutEpicStop(stop); err != nil {
				t.Fatal(err)
			}
			now := e.Now
			prompted := false
			e.Now = func() time.Time {
				if !prompted {
					_, stands, _ := e.Store.EpicStop("session:e")
					_, hasRow, _ := e.Store.HubInboxByKey(hub, "operator:card-1")
					claimed := interventionOf(t, e, "session:e", store.InterventionLeadQuestion, src.Key()).Answer != nil
					if stands && (tc.when == "before-claim" && !claimed || tc.when == "before-row" && claimed && !hasRow) {
						prompted = true
						if err := e.Store.EndEpicStop(context.Background(), "session:e", store.StopClearer{Agent: "agy-05"}, now()); err != nil {
							t.Errorf("the prompt's clear: %v", err)
						}
					}
				}
				return now()
			}
			req := HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "main", OpID: "card-1", Expect: fence(src, id, true)}
			if res, err := e.SendToLead(ctx, userEnv, req); codeOf(err) != fault.Conflict || reasonOf(err) != reasonStoppedChanged || res.MsgID != "" {
				t.Fatalf("the stale fenced send: %+v %v", res, err)
			}
			if !prompted {
				t.Fatal("the prompt never ran mid-send")
			}
			if ids, _ := amq.IDs(e.Paths.Root(), "agy-05", amq.BoxUnread); len(ids) != 0 {
				t.Fatalf("the stale send mailed: %v", ids)
			}
			if it := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q); it.Answer != nil || it.Status != store.InterventionOpen {
				t.Fatalf("the question after the stale refusal: %+v", it)
			}
			// A freshly fenced answer — the Epic is not stopped now — claims
			// the question and delivers once.
			e.Now = now
			fresh, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "dev", OpID: "card-2", Expect: fence(src, id, false)})
			if err != nil || fresh.MsgID == "" || !fresh.Claimed || fresh.Claim != claimConfirmed {
				t.Fatalf("the refreshed answer: %+v %v", fresh, err)
			}
			if ids, _ := amq.IDs(e.Paths.Root(), "agy-05", amq.BoxUnread); len(ids) != 1 || ids[0] != fresh.MsgID {
				t.Fatalf("the mailbox after the refreshed answer: %v", ids)
			}
			if it := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q); it.Status != store.InterventionResolved || it.ResolvedReason != resolveAnswered || it.Answer == nil || it.Answer.Op != "card-2" {
				t.Fatalf("the question after the refreshed answer: %+v", it)
			}
		})
	}
}

// A claim left by an interrupted send (its claim only, or its claim and a
// pending row) with nothing attempted is retired when the prompt has cleared
// the stop it was fenced under: retrying the original request is refused
// stopped_changed, its claim is released and the operation retired, and a
// freshly fenced answer of another operation claims the question and
// delivers once.
func TestAnInterruptedUnsentClaimReopensAfterAPromptResumesTheStop(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		row  bool
	}{
		{"claim only", false},
		{"claim and pending row", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, hub := relayWorld(t)
			q, src, id := askRow(t, e, hub, "session:e", "Which branch?", "ask-1")
			stop := store.EpicStop{SessionID: "session:e", By: "claude-02", At: time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)}
			if err := e.Store.PutEpicStop(stop); err != nil {
				t.Fatal(err)
			}
			qreq := replyRequest{Hub: hub, Epic: "session:e", Body: "main", InReplyTo: q.Seq, Intervention: id, StoreID: src.StoreID, Seq: src.Seq, Fenced: true, Stopped: boolPtr(true)}
			if dec, err := e.claimAnswer(ctx, "session:e", id, "card-1", qreq, e.Now()); err != nil || dec.outcome != answerTake {
				t.Fatalf("claim the answer: %+v %v", dec, err)
			}
			if tc.row {
				if _, _, err := e.Store.AppendHubInbox(ctx, hub, store.HubInboxEntry{Epic: "session:e", HubKey: core.NewHubKey(fakeServer, hub),
					Kind: store.InboxOperator, Body: "main", InReplyTo: q.Seq, By: core.UserHandle, DedupeKey: "operator:card-1", Delivery: "tok-card-1",
					Answer: qreq.answer()}, e.Now()); err != nil {
					t.Fatal(err)
				}
			}
			if err := e.Store.EndEpicStop(ctx, "session:e", store.StopClearer{Agent: "agy-05"}, e.Now()); err != nil {
				t.Fatal(err)
			}
			// The original request retried: refused as stale (the stop it was
			// fenced under was a prompt's to clear), nothing mailed.
			req := HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "main", OpID: "card-1", Expect: fence(src, id, true)}
			if res, err := e.SendToLead(ctx, userEnv, req); codeOf(err) != fault.Conflict || reasonOf(err) != reasonStoppedChanged || res.MsgID != "" {
				t.Fatalf("the retry of the interrupted reply: %+v %v", res, err)
			}
			if ids, _ := amq.IDs(e.Paths.Root(), "agy-05", amq.BoxUnread); len(ids) != 0 {
				t.Fatalf("the stale retry mailed: %v", ids)
			}
			it := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q)
			if it.Answer != nil || it.Status != store.InterventionOpen || len(it.Refused) != 1 || it.Refused[0].Op != "card-1" {
				t.Fatalf("the question after the stale retry: %+v", it)
			}
			// A freshly fenced answer of another operation claims and delivers.
			fresh, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "dev", OpID: "card-2", Expect: fence(src, id, false)})
			if err != nil || fresh.MsgID == "" || !fresh.Claimed || fresh.Claim != claimConfirmed {
				t.Fatalf("the refreshed answer: %+v %v", fresh, err)
			}
			if ids, _ := amq.IDs(e.Paths.Root(), "agy-05", amq.BoxUnread); len(ids) != 1 || ids[0] != fresh.MsgID {
				t.Fatalf("the mailbox after the refreshed answer: %v", ids)
			}
			if it := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q); it.Status != store.InterventionResolved || it.ResolvedReason != resolveAnswered || it.Answer == nil || it.Answer.Op != "card-2" {
				t.Fatalf("the question after the refreshed answer: %+v", it)
			}
		})
	}
}

// An operation retired for an occurrence stays refused even when a stop
// stands again: the later stop is not its to end, no mail is sent for it,
// and the stop still stands. A fresh operation under the current fence
// answers the question and ends that stop.
func TestARetiredOperationCannotTakeALaterStop(t *testing.T) {
	e, hub := relayWorld(t)
	ctx := context.Background()
	q, src, id := askRow(t, e, hub, "session:e", "Which branch?", "ask-1")
	first := store.EpicStop{SessionID: "session:e", By: "claude-02", At: time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)}
	if err := e.Store.PutEpicStop(first); err != nil {
		t.Fatal(err)
	}
	now := e.Now
	prompted := false
	e.Now = func() time.Time {
		if !prompted {
			_, hasRow, _ := e.Store.HubInboxByKey(hub, "operator:card-1")
			if interventionOf(t, e, "session:e", store.InterventionLeadQuestion, src.Key()).Answer != nil && !hasRow {
				prompted = true
				if err := e.Store.EndEpicStop(context.Background(), "session:e", store.StopClearer{Agent: "agy-05"}, now()); err != nil {
					t.Errorf("the prompt's clear: %v", err)
				}
			}
		}
		return now()
	}
	req := HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "main", OpID: "card-1", Expect: fence(src, id, true)}
	if res, err := e.SendToLead(ctx, userEnv, req); codeOf(err) != fault.Conflict || reasonOf(err) != reasonStoppedChanged || res.MsgID != "" {
		t.Fatalf("the send whose stop a prompt took: %+v %v", res, err)
	}
	if !prompted {
		t.Fatal("the prompt never ran mid-send")
	}
	e.Now = now
	// A later stop stands: the retired operation must not end it.
	later := store.EpicStop{SessionID: "session:e", By: "claude-02", At: time.Date(2026, 12, 29, 11, 0, 0, 0, time.UTC)}
	if err := e.Store.PutEpicStop(later); err != nil {
		t.Fatal(err)
	}
	if res, err := e.SendToLead(ctx, userEnv, req); codeOf(err) != fault.Conflict || reasonOf(err) != reasonStoppedChanged || res.MsgID != "" {
		t.Fatalf("the retired operation retried under a later stop: %+v %v", res, err)
	}
	if st, ok, err := e.Store.EpicStop("session:e"); err != nil || !ok || !st.Same(later) {
		t.Fatalf("the later stop after the retired retry: %+v %v %v", st, ok, err)
	}
	if ids, _ := amq.IDs(e.Paths.Root(), "agy-05", amq.BoxUnread); len(ids) != 0 {
		t.Fatalf("the retired operation mailed: %v", ids)
	}
	// A fresh operation under the current fence answers and ends that stop.
	fresh, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "dev", OpID: "card-2", Expect: fence(src, id, true)})
	if err != nil || fresh.MsgID == "" || !fresh.Claimed || fresh.Claim != claimConfirmed {
		t.Fatalf("the fresh answer under the later stop: %+v %v", fresh, err)
	}
	if _, ok, err := e.Store.EpicStop("session:e"); err != nil || ok {
		t.Fatalf("the later stop after the fresh answer: %v %v", ok, err)
	}
	if ids, _ := amq.IDs(e.Paths.Root(), "agy-05", amq.BoxUnread); len(ids) != 1 || ids[0] != fresh.MsgID {
		t.Fatalf("the mailbox after the fresh answer: %v", ids)
	}
	if it := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q); it.Status != store.InterventionResolved || it.Answer == nil || it.Answer.Op != "card-2" {
		t.Fatalf("the question after the fresh answer: %+v", it)
	}
}

// A claimed reply whose delivery was attempted, and whose outcome is not
// known, stays the claim's: a prompt that cleared its stop does not free it,
// and another operation gets the claim's state and sends nothing.
func TestAClaimedReplyWithAnAttemptedDeliveryStaysExclusive(t *testing.T) {
	e, hub := relayWorld(t)
	ctx := context.Background()
	q, src, id := askRow(t, e, hub, "session:e", "Which branch?", "ask-1")
	stop := store.EpicStop{SessionID: "session:e", By: "claude-02", At: time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)}
	if err := e.Store.PutEpicStop(stop); err != nil {
		t.Fatal(err)
	}
	qreq := replyRequest{Hub: hub, Epic: "session:e", Body: "main", InReplyTo: q.Seq, Intervention: id, StoreID: src.StoreID, Seq: src.Seq, Fenced: true, Stopped: boolPtr(true)}
	if dec, err := e.claimAnswer(ctx, "session:e", id, "card-1", qreq, e.Now()); err != nil || dec.outcome != answerTake {
		t.Fatalf("claim the answer: %+v %v", dec, err)
	}
	if _, _, err := e.Store.AppendHubInbox(ctx, hub, store.HubInboxEntry{Epic: "session:e", HubKey: core.NewHubKey(fakeServer, hub),
		Kind: store.InboxOperator, Body: "main", InReplyTo: q.Seq, By: core.UserHandle, DedupeKey: "operator:card-1", Delivery: "tok-card-1",
		Answer: qreq.answer()}, e.Now()); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.PutHubInboxDelivery(hub, "tok-card-1", store.HubInboxDelivery{State: store.DeliveryAttempted, AttemptedTo: []core.Handle{"agy-05"}, RoutedTo: "agy-05"}); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.EndEpicStop(ctx, "session:e", store.StopClearer{Agent: "agy-05"}, e.Now()); err != nil {
		t.Fatal(err)
	}
	// The original retry finds its attempt unresolved, not stale: nothing
	// released, nothing mailed.
	req := HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "main", OpID: "card-1", Expect: fence(src, id, true)}
	if _, err := e.SendToLead(ctx, userEnv, req); codeOf(err) != fault.FailedPrecondition || reasonOf(err) != "relay_delivery_pending" {
		t.Fatalf("the retry of the attempted reply: %v", err)
	}
	// Another operation gets what became of the claim, and claims nothing.
	res, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "dev", OpID: "card-2", Expect: fence(src, id, false)})
	if err != nil || res.MsgID != "" || res.Claimed || res.Claim != claimUncertain {
		t.Fatalf("the other operation: %+v %v", res, err)
	}
	if ids, _ := amq.IDs(e.Paths.Root(), "agy-05", amq.BoxUnread); len(ids) != 0 {
		t.Fatalf("the attempted claim was mailed again: %v", ids)
	}
	if it := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q); it.Answer == nil || it.Answer.Op != "card-1" || it.Status != store.InterventionOpen || len(it.Refused) != 0 {
		t.Fatalf("the question after the other operation: %+v", it)
	}
}

// The fresh channel is the first caller after an interruption and a prompt's
// resume: a durably invalidated claim nobody attempted is retired for the
// fresh answer itself, which then claims the question and delivers once.
func TestAFreshAnswerRetiresAnInterruptedUnsentClaim(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		row  bool
	}{
		{"claim only", false},
		{"claim and pending row", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, hub := relayWorld(t)
			q, src, id := askRow(t, e, hub, "session:e", "Which branch?", "ask-1")
			stop := store.EpicStop{SessionID: "session:e", By: "claude-02", At: time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)}
			if err := e.Store.PutEpicStop(stop); err != nil {
				t.Fatal(err)
			}
			qreq := replyRequest{Hub: hub, Epic: "session:e", Body: "main", InReplyTo: q.Seq, Intervention: id, StoreID: src.StoreID, Seq: src.Seq, Fenced: true, Stopped: boolPtr(true)}
			if dec, err := e.claimAnswer(ctx, "session:e", id, "card-1", qreq, e.Now()); err != nil || dec.outcome != answerTake {
				t.Fatalf("claim the answer: %+v %v", dec, err)
			}
			if tc.row {
				if _, _, err := e.Store.AppendHubInbox(ctx, hub, store.HubInboxEntry{Epic: "session:e", HubKey: core.NewHubKey(fakeServer, hub),
					Kind: store.InboxOperator, Body: "main", InReplyTo: q.Seq, By: core.UserHandle, DedupeKey: "operator:card-1", Delivery: "tok-card-1",
					Answer: qreq.answer()}, e.Now()); err != nil {
					t.Fatal(err)
				}
			}
			if err := e.Store.EndEpicStop(ctx, "session:e", store.StopClearer{Agent: "agy-05"}, e.Now()); err != nil {
				t.Fatal(err)
			}
			// The fresh answer, without the vanished process's request ever
			// replayed: it retires the invalidated claim and claims the
			// question itself.
			fresh, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "dev", OpID: "card-2", Expect: fence(src, id, false)})
			if err != nil || fresh.MsgID == "" || !fresh.Claimed || fresh.Claim != claimConfirmed {
				t.Fatalf("the fresh answer: %+v %v", fresh, err)
			}
			if ids, _ := amq.IDs(e.Paths.Root(), "agy-05", amq.BoxUnread); len(ids) != 1 || ids[0] != fresh.MsgID {
				t.Fatalf("the mailbox after the fresh answer: %v", ids)
			}
			it := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q)
			if it.Status != store.InterventionResolved || it.ResolvedReason != resolveAnswered || it.Answer == nil || it.Answer.Op != "card-2" ||
				len(it.Refused) != 1 || it.Refused[0].Op != "card-1" || it.Refused[0].Hub != hub {
				t.Fatalf("the question after the fresh answer: %+v", it)
			}
			// The retired operation's own request stays refused.
			if _, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "main", OpID: "card-1", Expect: fence(src, id, true)}); codeOf(err) != fault.Conflict || reasonOf(err) != reasonStoppedChanged {
				t.Fatalf("the retired operation retried: %v", err)
			}
		})
	}
}

// An operation retired from an occurrence stays bound in its Hub even with no
// inbox row: a plain message or an answer to another question under its ID is
// refused op_id_reused, its own retired request keeps stopped_changed, and
// another Hub's namespace is untouched.
func TestARetiredClaimOnlyOperationStaysBoundInItsHub(t *testing.T) {
	e, hub := relayWorld(t)
	ctx := context.Background()
	q1, src1, id1 := askRow(t, e, hub, "session:e", "Which branch?", "ask-1")
	stop := store.EpicStop{SessionID: "session:e", By: "claude-02", At: time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)}
	if err := e.Store.PutEpicStop(stop); err != nil {
		t.Fatal(err)
	}
	qreq := replyRequest{Hub: hub, Epic: "session:e", Body: "main", InReplyTo: q1.Seq, Intervention: id1, StoreID: src1.StoreID, Seq: src1.Seq, Fenced: true, Stopped: boolPtr(true)}
	if dec, err := e.claimAnswer(ctx, "session:e", id1, "card-1", qreq, e.Now()); err != nil || dec.outcome != answerTake {
		t.Fatalf("claim the answer: %+v %v", dec, err)
	}
	if err := e.Store.EndEpicStop(ctx, "session:e", store.StopClearer{Agent: "agy-05"}, e.Now()); err != nil {
		t.Fatal(err)
	}
	if fresh, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q1.Seq, Body: "dev", OpID: "card-2", Expect: fence(src1, id1, false)}); err != nil || fresh.MsgID == "" {
		t.Fatalf("the fresh answer that retired card-1: %+v %v", fresh, err)
	}
	if it := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q1); it.Answer == nil || it.Answer.Op != "card-2" || len(it.Refused) != 1 || it.Refused[0].Op != "card-1" {
		t.Fatalf("the retired occurrence: %+v", it)
	}
	// A plain message under the retired ID, no row of its own: refused, kept
	// and mailed nowhere.
	if _, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, Session: "session:e", Body: "a note", OpID: "card-1"}); codeOf(err) != fault.Conflict || reasonOf(err) != "op_id_reused" {
		t.Fatalf("a plain message under the retired ID: %v", err)
	}
	// An answer to another question of the same Hub under the retired ID.
	q2, src2, id2 := askRow(t, e, hub, "session:e", "And when?", "ask-2")
	if _, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q2.Seq, Body: "friday", OpID: "card-1", Expect: fence(src2, id2, false)}); codeOf(err) != fault.Conflict || reasonOf(err) != "op_id_reused" {
		t.Fatalf("an answer to another question under the retired ID: %v", err)
	}
	if rows, _, err := e.Store.QueryHubInbox(hub, store.HubInboxQuery{Kind: store.InboxOperator}); err != nil || len(rows) != 1 || rows[0].DedupeKey != "operator:card-2" {
		t.Fatalf("the operator rows after the refusals: %+v %v", rows, err)
	}
	if ids, _ := amq.IDs(e.Paths.Root(), "agy-05", amq.BoxUnread); len(ids) != 1 {
		t.Fatalf("the mailbox after the refusals: %v", ids)
	}
	// The retired request itself keeps its own refusal.
	if _, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q1.Seq, Body: "main", OpID: "card-1", Expect: fence(src1, id1, true)}); codeOf(err) != fault.Conflict || reasonOf(err) != reasonStoppedChanged {
		t.Fatalf("the retired request retried: %v", err)
	}
	// Another Hub's namespace: the name is no operation of this retirement.
	if err := e.checkOperation(t.TempDir(), "card-1", replyRequest{Hub: hub, Epic: "session:e", Body: "a note"}); err != nil {
		t.Fatalf("the retired name in another Hub's namespace: %v", err)
	}
}

// A preview of a retired reply is refused as a send is, and writes nothing.
func TestARetiredReplyPreviewIsRefusedToo(t *testing.T) {
	e, hub := relayWorld(t)
	ctx := context.Background()
	q, src, id := askRow(t, e, hub, "session:e", "Which branch?", "ask-1")
	first := store.EpicStop{SessionID: "session:e", By: "claude-02", At: time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)}
	if err := e.Store.PutEpicStop(first); err != nil {
		t.Fatal(err)
	}
	qreq := replyRequest{Hub: hub, Epic: "session:e", Body: "main", InReplyTo: q.Seq, Intervention: id, StoreID: src.StoreID, Seq: src.Seq, Fenced: true, Stopped: boolPtr(true)}
	if dec, err := e.claimAnswer(ctx, "session:e", id, "card-1", qreq, e.Now()); err != nil || dec.outcome != answerTake {
		t.Fatalf("claim the answer: %+v %v", dec, err)
	}
	if err := e.Store.EndEpicStop(ctx, "session:e", store.StopClearer{Agent: "agy-05"}, e.Now()); err != nil {
		t.Fatal(err)
	}
	// The interrupted request retried: refused as stale, its claim released
	// and the operation retired.
	if res, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "main", OpID: "card-1", Expect: fence(src, id, true)}); codeOf(err) != fault.Conflict || reasonOf(err) != reasonStoppedChanged || res.MsgID != "" {
		t.Fatalf("the stale retry that retired card-1: %+v %v", res, err)
	}
	// A later stop stands: the exact retired request is refused live, and its
	// preview is refused the same way without writing anything.
	later := store.EpicStop{SessionID: "session:e", By: "claude-02", At: time.Date(2026, 12, 29, 11, 0, 0, 0, time.UTC)}
	if err := e.Store.PutEpicStop(later); err != nil {
		t.Fatal(err)
	}
	req := HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "main", OpID: "card-1", Expect: fence(src, id, true)}
	if _, err := e.SendToLead(ctx, userEnv, req); codeOf(err) != fault.Conflict || reasonOf(err) != reasonStoppedChanged {
		t.Fatalf("the retired request live: %v", err)
	}
	base := filepath.Dir(e.Paths.HubInboxPath(hub))
	before := tree(t, base)
	req.DryRun = true
	res, err := e.SendToLead(ctx, userEnv, req)
	if codeOf(err) != fault.Conflict || reasonOf(err) != reasonStoppedChanged || res.MsgID != "" || !res.DryRun {
		t.Fatalf("the retired request previewed: %+v %v", res, err)
	}
	if after := tree(t, base); !maps.Equal(before, after) {
		t.Fatalf("the refused preview wrote %v", after)
	}
	if st, ok, err := e.Store.EpicStop("session:e"); err != nil || !ok || !st.Same(later) {
		t.Fatalf("the later stop after the refused preview: %+v %v %v", st, ok, err)
	}
}

// The other stop-fence polarity: a claim interrupted under a fence expecting
// no stop is retired by a fresh answer once a stop stands (nothing
// attempted), whatever the vanished request would have met.
func TestAFreshAnswerRetiresAnInterruptedUnstoppedFenceClaim(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		row  bool
	}{
		{"claim only", false},
		{"claim and pending row", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, hub := relayWorld(t)
			q, src, id := askRow(t, e, hub, "session:e", "Which branch?", "ask-1")
			qreq := replyRequest{Hub: hub, Epic: "session:e", Body: "main", InReplyTo: q.Seq, Intervention: id, StoreID: src.StoreID, Seq: src.Seq, Fenced: true, Stopped: boolPtr(false)}
			if dec, err := e.claimAnswer(ctx, "session:e", id, "card-1", qreq, e.Now()); err != nil || dec.outcome != answerTake {
				t.Fatalf("claim the answer: %+v %v", dec, err)
			}
			if tc.row {
				if _, _, err := e.Store.AppendHubInbox(ctx, hub, store.HubInboxEntry{Epic: "session:e", HubKey: core.NewHubKey(fakeServer, hub),
					Kind: store.InboxOperator, Body: "main", InReplyTo: q.Seq, By: core.UserHandle, DedupeKey: "operator:card-1", Delivery: "tok-card-1",
					Answer: qreq.answer()}, e.Now()); err != nil {
					t.Fatal(err)
				}
			}
			// A stop is set while the claim waits: the fence card-1 was taken
			// under no longer holds.
			stop := store.EpicStop{SessionID: "session:e", By: "claude-02", At: time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)}
			if err := e.Store.PutEpicStop(stop); err != nil {
				t.Fatal(err)
			}
			// A fresh answer under the current fence is the first caller: it
			// retires the claim, claims the question and ends that stop.
			fresh, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "dev", OpID: "card-2", Expect: fence(src, id, true)})
			if err != nil || fresh.MsgID == "" || !fresh.Claimed || fresh.Claim != claimConfirmed {
				t.Fatalf("the fresh answer: %+v %v", fresh, err)
			}
			if _, ok, err := e.Store.EpicStop("session:e"); err != nil || ok {
				t.Fatalf("the stop after the fresh answer: %v %v", ok, err)
			}
			if ids, _ := amq.IDs(e.Paths.Root(), "agy-05", amq.BoxUnread); len(ids) != 1 || ids[0] != fresh.MsgID {
				t.Fatalf("the mailbox after the fresh answer: %v", ids)
			}
			it := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q)
			if it.Status != store.InterventionResolved || it.ResolvedReason != resolveAnswered || it.Answer == nil || it.Answer.Op != "card-2" ||
				len(it.Refused) != 1 || it.Refused[0].Op != "card-1" {
				t.Fatalf("the question after the fresh answer: %+v", it)
			}
		})
	}
}

// An ordinary answer with no fence is never retired by a stop's change: the
// stop that stood when it claimed is not one its fence requires. A prompt
// resuming the Epic leaves its claim exclusive — a fresh fenced answer gets
// the claim's state and sends nothing — and the original ordinary retry
// delivers once.
func TestAnOrdinaryAnswerKeepsItsClaimAcrossAStopTransition(t *testing.T) {
	e, hub := relayWorld(t)
	ctx := context.Background()
	q, src, id := askRow(t, e, hub, "session:e", "Which branch?", "ask-1")
	stop := store.EpicStop{SessionID: "session:e", By: "claude-02", At: time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)}
	if err := e.Store.PutEpicStop(stop); err != nil {
		t.Fatal(err)
	}
	name := answerOperation(id)
	qord := replyRequest{Hub: hub, Epic: "session:e", Body: "main", InReplyTo: q.Seq, Intervention: id, StoreID: src.StoreID, Seq: src.Seq}
	if dec, err := e.claimAnswer(ctx, "session:e", id, name, qord, e.Now()); err != nil || dec.outcome != answerTake {
		t.Fatalf("claim the answer: %+v %v", dec, err)
	}
	// The prompt resumes the Epic (the actual resumeStopped transition).
	if err := e.Store.EndEpicStop(ctx, "session:e", store.StopClearer{Agent: "agy-05"}, e.Now()); err != nil {
		t.Fatal(err)
	}
	// Another channel's valid fenced answer: the ordinary claim is no stop's
	// to retire, so it gets the claim's state and sends nothing.
	res, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "dev", OpID: "card-2", Expect: fence(src, id, false)})
	if err != nil || res.Claimed || res.MsgID != "" || res.Claim != claimSending {
		t.Fatalf("the different channel: %+v %v", res, err)
	}
	if ids, _ := amq.IDs(e.Paths.Root(), "agy-05", amq.BoxUnread); len(ids) != 0 {
		t.Fatalf("the different channel mailed: %v", ids)
	}
	if it := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q); it.Answer == nil || it.Answer.Op != name || len(it.Refused) != 0 || it.Status != store.InterventionOpen {
		t.Fatalf("the question after the different channel: %+v", it)
	}
	// The original ordinary request retried (no fence, no op id): delivers once.
	again, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "main"})
	if err != nil || again.MsgID == "" || !again.Claimed || again.Claim != claimConfirmed {
		t.Fatalf("the ordinary retry: %+v %v", again, err)
	}
	if ids, _ := amq.IDs(e.Paths.Root(), "agy-05", amq.BoxUnread); len(ids) != 1 || ids[0] != again.MsgID {
		t.Fatalf("the mailbox after the ordinary retry: %v", ids)
	}
	if it := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q); it.Status != store.InterventionResolved || it.Answer == nil || it.Answer.Op != name {
		t.Fatalf("the question after the ordinary retry: %+v", it)
	}
}

// A preview applies the Hub-wide binding of an operation too: an ID retired
// for one occurrence is refused in a fenced preview of another question of
// the same Hub as a send is, and a preview of a plain send under it is refused
// as well, without writing anything.
func TestAPreviewRefusesAnOperationBoundElsewhereInItsHub(t *testing.T) {
	e, hub := relayWorld(t)
	ctx := context.Background()
	q1, src1, id1 := askRow(t, e, hub, "session:e", "Which branch?", "ask-1")
	stop := store.EpicStop{SessionID: "session:e", By: "claude-02", At: time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)}
	if err := e.Store.PutEpicStop(stop); err != nil {
		t.Fatal(err)
	}
	qreq := replyRequest{Hub: hub, Epic: "session:e", Body: "main", InReplyTo: q1.Seq, Intervention: id1, StoreID: src1.StoreID, Seq: src1.Seq, Fenced: true, Stopped: boolPtr(true)}
	if dec, err := e.claimAnswer(ctx, "session:e", id1, "card-1", qreq, e.Now()); err != nil || dec.outcome != answerTake {
		t.Fatalf("claim the answer: %+v %v", dec, err)
	}
	if err := e.Store.EndEpicStop(ctx, "session:e", store.StopClearer{Agent: "agy-05"}, e.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q1.Seq, Body: "main", OpID: "card-1", Expect: fence(src1, id1, true)}); codeOf(err) != fault.Conflict || reasonOf(err) != reasonStoppedChanged {
		t.Fatalf("the stale retry that retired card-1: %v", err)
	}
	q2, src2, id2 := askRow(t, e, hub, "session:e", "And when?", "ask-2")
	base := filepath.Dir(e.Paths.HubInboxPath(hub))
	before := tree(t, base)
	// A fenced reply to another question under the retired ID: refused live,
	// and refused the same way on the preview.
	req := HubSendRequest{Hub: hub, ReplyTo: q2.Seq, Body: "friday", OpID: "card-1", Expect: fence(src2, id2, false)}
	if _, err := e.SendToLead(ctx, userEnv, req); codeOf(err) != fault.Conflict || reasonOf(err) != "op_id_reused" {
		t.Fatalf("the retired ID on another question, live: %v", err)
	}
	req.DryRun = true
	if res, err := e.SendToLead(ctx, userEnv, req); codeOf(err) != fault.Conflict || reasonOf(err) != "op_id_reused" || !res.DryRun || res.MsgID != "" {
		t.Fatalf("the retired ID on another question, previewed: %+v %v", res, err)
	}
	// A plain send under it, previewed: refused as well.
	if _, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, Session: "session:e", Body: "a note", OpID: "card-1", DryRun: true}); codeOf(err) != fault.Conflict || reasonOf(err) != "op_id_reused" {
		t.Fatalf("the retired ID on a plain send, previewed: %v", err)
	}
	if after := tree(t, base); !maps.Equal(before, after) {
		t.Fatalf("the refused previews wrote %v", after)
	}
}

// A fenced reply refused as stale before it took any answer is refused for
// good: the refusal is kept with the occurrence, so the identical request
// cannot answer under a stop set later, nor take that stop; a preview of it
// is refused the same way; and a fresh operation under the stop it now meets
// answers once and ends it.
func TestAStaleFenceRefusalIsKeptForGood(t *testing.T) {
	e, hub := relayWorld(t)
	ctx := context.Background()
	q, src, id := askRow(t, e, hub, "session:e", "Which branch?", "ask-1")
	_, before, _, err := e.Store.JournalSince(hub, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	req := HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "main", OpID: "card-1", Expect: fence(src, id, true)}
	// No stop stands, and the fence expects one: refused before any answer.
	if res, err := e.SendToLead(ctx, userEnv, req); codeOf(err) != fault.Conflict || reasonOf(err) != reasonStoppedChanged || res.MsgID != "" {
		t.Fatalf("a fence expecting a stop of a running Epic: %+v %v", res, err)
	}
	it := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q)
	if it.Answer != nil || it.Status != store.InterventionOpen || len(it.Refused) != 1 || it.Refused[0].Op != "card-1" || it.Refused[0].Hub != hub {
		t.Fatalf("the occurrence after the stale refusal: %+v", it)
	}
	if got, _, _, err := e.Store.JournalSince(hub, before, 0); err != nil || len(got) != 1 || got[0].Event != "intervention_refused" || !slices.Equal(got[0].Updated, []string{id}) {
		t.Fatalf("the journal of the stale refusal: %+v %v", got, err)
	}
	if ids, _ := amq.IDs(e.Paths.Root(), "agy-05", amq.BoxUnread); len(ids) != 0 {
		t.Fatalf("the refused reply mailed: %v", ids)
	}
	// A stop stands now: the refusal is kept, so the same request neither
	// answers nor ends that stop.
	stop := store.EpicStop{SessionID: "session:e", By: "claude-02", At: time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)}
	if err := e.Store.PutEpicStop(stop); err != nil {
		t.Fatal(err)
	}
	if res, err := e.SendToLead(ctx, userEnv, req); codeOf(err) != fault.Conflict || reasonOf(err) != reasonStoppedChanged || res.MsgID != "" {
		t.Fatalf("the refused request retried under a later stop: %+v %v", res, err)
	}
	state, err := os.ReadFile(e.Paths.StatePath("session:e"))
	if err != nil {
		t.Fatal(err)
	}
	req.DryRun = true
	if res, err := e.SendToLead(ctx, userEnv, req); codeOf(err) != fault.Conflict || reasonOf(err) != reasonStoppedChanged || !res.DryRun || res.MsgID != "" {
		t.Fatalf("the refused request previewed: %+v %v", res, err)
	}
	if after, err := os.ReadFile(e.Paths.StatePath("session:e")); err != nil || string(state) != string(after) {
		t.Fatalf("a preview changed the state record: %v", err)
	}
	if st, ok, err := e.Store.EpicStop("session:e"); err != nil || !ok || !st.Same(stop) {
		t.Fatalf("the later stop after the refused retry: %+v %v %v", st, ok, err)
	}
	// Another request under the refused operation's name: refused as taken.
	if _, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "dev", OpID: "card-1", Expect: fence(src, id, true)}); codeOf(err) != fault.Conflict || reasonOf(err) != "op_id_reused" {
		t.Fatalf("another request under the refused operation: %v", err)
	}
	// A fresh operation under the stop it now meets answers once, ending it.
	fresh, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "dev", OpID: "card-2", Expect: fence(src, id, true)})
	if err != nil || fresh.MsgID == "" || !fresh.Claimed || fresh.Claim != claimConfirmed {
		t.Fatalf("the fresh answer: %+v %v", fresh, err)
	}
	if _, ok, err := e.Store.EpicStop("session:e"); err != nil || ok {
		t.Fatalf("the stop after the fresh answer: %v %v", ok, err)
	}
	if ids, _ := amq.IDs(e.Paths.Root(), "agy-05", amq.BoxUnread); len(ids) != 1 || ids[0] != fresh.MsgID {
		t.Fatalf("the mailbox after the fresh answer: %v", ids)
	}
	if it := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q); it.Status != store.InterventionResolved || it.Answer == nil || it.Answer.Op != "card-2" || len(it.Refused) != 1 || it.Refused[0].Op != "card-1" {
		t.Fatalf("the occurrence after the fresh answer: %+v", it)
	}
}

// A fenced reply whose fence no longer stands is refused before another
// operation's answer is looked at: the answer that already holds the
// occurrence stands, nothing is mailed, and the stale reply's preview refuses
// the same way without writing. An unfenced answer to a held occurrence is
// still told what became of the answer that holds it.
func TestAFenceIsRefusedBeforeAnotherAnswerHoldsTheOccurrence(t *testing.T) {
	e, hub := relayWorld(t)
	ctx := context.Background()
	q, src, id := askRow(t, e, hub, "session:e", "Which branch?", "ask-1")
	first, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "main", OpID: "card-1", Expect: fence(src, id, false)})
	if err != nil || first.MsgID == "" || first.Claim != claimConfirmed {
		t.Fatalf("the answer that holds the question: %+v %v", first, err)
	}
	stop := store.EpicStop{SessionID: "session:e", By: "claude-02", At: time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)}
	if err := e.Store.PutEpicStop(stop); err != nil {
		t.Fatal(err)
	}
	state, err := os.ReadFile(e.Paths.StatePath("session:e"))
	if err != nil {
		t.Fatal(err)
	}
	stale := HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "dev", OpID: "card-2", Expect: fence(src, id, false)}
	stale.DryRun = true
	if res, err := e.SendToLead(ctx, userEnv, stale); codeOf(err) != fault.Conflict || reasonOf(err) != reasonStoppedChanged || !res.DryRun {
		t.Fatalf("the stale fence previewed while another answer holds the question: %+v %v", res, err)
	}
	if after, err := os.ReadFile(e.Paths.StatePath("session:e")); err != nil || string(state) != string(after) {
		t.Fatalf("the preview wrote the state record: %v", err)
	}
	if it := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q); it.Answer == nil || it.Answer.Op != "card-1" || len(it.Refused) != 0 {
		t.Fatalf("the occurrence after the stale preview: %+v", it)
	}
	stale.DryRun = false
	if res, err := e.SendToLead(ctx, userEnv, stale); codeOf(err) != fault.Conflict || reasonOf(err) != reasonStoppedChanged || res.MsgID != "" {
		t.Fatalf("the stale fence while another answer holds the question: %+v %v", res, err)
	}
	if ids, _ := amq.IDs(e.Paths.Root(), "agy-05", amq.BoxUnread); len(ids) != 1 || ids[0] != first.MsgID {
		t.Fatalf("the mailbox after the stale reply: %v", ids)
	}
	if st, ok, err := e.Store.EpicStop("session:e"); err != nil || !ok || !st.Same(stop) {
		t.Fatalf("the stop after the stale reply: %+v %v %v", st, ok, err)
	}
	if it := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q); it.Answer == nil || it.Answer.Op != "card-1" || len(it.Refused) != 1 || it.Refused[0].Op != "card-2" {
		t.Fatalf("the occurrence after the stale reply: %+v", it)
	}
	// An unfenced answer to the held occurrence is told what became of the
	// answer that holds it.
	held, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "dev", OpID: "card-3"})
	if err != nil || held.Claimed || held.Claim != claimConfirmed || held.MsgID != "" {
		t.Fatalf("an unfenced answer to the held question: %+v %v", held, err)
	}
	// Once the stop is cleared, the stale reply stays refused for good.
	if err := e.Store.EndEpicStop(ctx, "session:e", store.StopClearer{Agent: "agy-05"}, e.Now()); err != nil {
		t.Fatal(err)
	}
	if res, err := e.SendToLead(ctx, userEnv, stale); codeOf(err) != fault.Conflict || reasonOf(err) != reasonStoppedChanged || res.MsgID != "" {
		t.Fatalf("the stale reply retried after the stop ended: %+v %v", res, err)
	}
	if it := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q); it.Answer == nil || it.Answer.Op != "card-1" || len(it.Refused) != 1 {
		t.Fatalf("the occurrence at the end: %+v", it)
	}
}

// An ordinary answer carries no stop fence, so a stop a prompt clears after
// the send read it and before it cleared it is no fence lost: the prompt's
// clear is the one the answer wanted, and the answer goes on without a stop
// note, resolves the question, and mails once. Nothing is refused and no
// claim is retired (S2-15).
func TestAnOrdinaryAnswerGoesOnWhenAPromptClearsTheStopMidSend(t *testing.T) {
	e, hub := relayWorld(t)
	ctx := context.Background()
	q, _, id := askRow(t, e, hub, "session:e", "Which branch?", "ask-1")
	stop := store.EpicStop{SessionID: "session:e", By: "claude-02", At: time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)}
	if err := e.Store.PutEpicStop(stop); err != nil {
		t.Fatal(err)
	}
	name := answerOperation(id)
	now := e.Now
	prompted := false
	// The prompt resumes the Epic once the answer's row is kept and before the
	// send clears the stop: the send takes the clock of its clear then.
	e.Now = func() time.Time {
		if !prompted {
			if _, has, err := e.Store.HubInboxByKey(hub, "operator:"+name); err == nil && has {
				prompted = true
				if err := e.Store.EndEpicStop(context.Background(), "session:e", store.StopClearer{Agent: "agy-05"}, now()); err != nil {
					t.Errorf("the prompt's clear: %v", err)
				}
			}
		}
		return now()
	}
	res, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "main"})
	if !prompted {
		t.Fatalf("the prompt never ran mid-send: %+v %v", res, err)
	}
	if err != nil || res.MsgID == "" || !res.Claimed || res.Claim != claimConfirmed {
		t.Fatalf("the ordinary answer whose stop a prompt cleared meanwhile: %+v %v", res, err)
	}
	ids, _ := amq.IDs(e.Paths.Root(), "agy-05", amq.BoxUnread)
	if len(ids) != 1 || ids[0] != res.MsgID {
		t.Fatalf("the mailbox after the ordinary answer: %v", ids)
	}
	body, err := readMessage(e, "agy-05", res.MsgID)
	if err != nil || strings.Contains(body, "stopped the work") {
		t.Fatalf("the message carried a stop note the answer never ended: %q %v", body, err)
	}
	it := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q)
	if it.Status != store.InterventionResolved || it.ResolvedReason != resolveAnswered || it.Answer == nil || it.Answer.Op != name || len(it.Refused) != 0 {
		t.Fatalf("the question after the ordinary answer: %+v", it)
	}
	if end, ok, err := e.Store.EpicStopEnd("session:e"); err != nil || !ok || end.Cleared.Agent != "agy-05" || end.Cleared.Op != "" {
		t.Fatalf("the record of the clear: %+v %v %v", end, ok, err)
	}
}

// A plain message a Hub's inbox kept under an --op-id binds that operation in
// the Hub as a send finds it: a fenced reply to a question of the same Hub
// under the same ID is refused op_id_reused live, and refused the same way on
// the read-only preview, which writes nothing (S2-14).
func TestAPreviewRefusesAnOperationThatSentAPlainMessage(t *testing.T) {
	e, hub := relayWorld(t)
	ctx := context.Background()
	q, src, id := askRow(t, e, hub, "session:e", "Which branch?", "ask-1")
	if res, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, Session: "session:e", Body: "a note", OpID: "note-1"}); err != nil || res.MsgID == "" {
		t.Fatalf("the plain message under the ID: %+v %v", res, err)
	}
	base := filepath.Dir(e.Paths.HubInboxPath(hub))
	before := tree(t, base)
	req := HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "main", OpID: "note-1", Expect: fence(src, id, false)}
	if _, err := e.SendToLead(ctx, userEnv, req); codeOf(err) != fault.Conflict || reasonOf(err) != "op_id_reused" {
		t.Fatalf("the ID of a plain message on a fenced reply, live: %v", err)
	}
	req.DryRun = true
	if res, err := e.SendToLead(ctx, userEnv, req); codeOf(err) != fault.Conflict || reasonOf(err) != "op_id_reused" || !res.DryRun || res.MsgID != "" {
		t.Fatalf("the ID of a plain message on a fenced reply, previewed: %+v %v", res, err)
	}
	if after := tree(t, base); !maps.Equal(before, after) {
		t.Fatalf("the refused preview wrote %v", after)
	}
	if it := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q); it.Status != store.InterventionOpen || it.Answer != nil {
		t.Fatalf("the question after the refusals: %+v", it)
	}
}

// The preview decides the operation's binding in its Hub before it looks for
// a live lead, as a send does: after the lead has left, an operation already
// bound to another request is refused as op_id_reused on the preview too, and
// only an unbound operation is refused for the missing lead (S2-14).
func TestAPreviewDecidesTheOperationBindingBeforeTheLead(t *testing.T) {
	e, hub := relayWorld(t)
	ctx := context.Background()
	q, src, id := askRow(t, e, hub, "session:e", "Which branch?", "ask-1")
	if res, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, Session: "session:e", Body: "a note", OpID: "note-1"}); err != nil || res.MsgID == "" {
		t.Fatalf("the plain message under the ID: %+v %v", res, err)
	}
	leave(t, e, "agy-05")
	req := HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "main", OpID: "note-1", Expect: fence(src, id, false)}
	if _, err := e.SendToLead(ctx, userEnv, req); codeOf(err) != fault.Conflict || reasonOf(err) != "op_id_reused" {
		t.Fatalf("the ID of a plain message on a fenced reply, live, its lead gone: %v", err)
	}
	req.DryRun = true
	if res, err := e.SendToLead(ctx, userEnv, req); codeOf(err) != fault.Conflict || reasonOf(err) != "op_id_reused" || !res.DryRun || res.MsgID != "" {
		t.Fatalf("the ID of a plain message on a fenced reply, previewed, its lead gone: %+v %v", res, err)
	}
	// An operation no request has used yet still needs the lead the preview
	// would send to.
	fresh := HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "main", OpID: "card-2", Expect: fence(src, id, false), DryRun: true}
	if res, err := e.SendToLead(ctx, userEnv, fresh); codeOf(err) != fault.FailedPrecondition || reasonOf(err) != "no_live_lead" || res.MsgID != "" {
		t.Fatalf("an unbound operation, previewed, its lead gone: %+v %v", res, err)
	}
	if it := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q); it.Status != store.InterventionOpen || it.Answer != nil {
		t.Fatalf("the question after the previews: %+v", it)
	}
}

// A recovery of this operation's own stop clear carries the stop note and a
// conditional restore of the very stop it names: a send that fails cleanly
// before anything is mailed puts that stop back, and a stop set since is
// kept as it stands (S2-16).
func TestARecoveredStopClearPutsItsStopBackAfterACleanFailure(t *testing.T) {
	crashAt := func(t *testing.T, stop store.EpicStop) (Env, string, store.HubInboxEntry, HubSendRequest) {
		t.Helper()
		e, hub := relayWorld(t)
		q, src, id := askRow(t, e, hub, "session:e", "Which branch?", "ask-1")
		if err := e.Store.PutEpicStop(stop); err != nil {
			t.Fatal(err)
		}
		qreq := replyRequest{Hub: hub, Epic: "session:e", Body: "main", InReplyTo: q.Seq, Intervention: id, StoreID: src.StoreID, Seq: src.Seq, Fenced: true, Stopped: boolPtr(true)}
		if dec, err := e.claimAnswer(context.Background(), "session:e", id, "card-1", qreq, e.Now()); err != nil || dec.outcome != answerTake {
			t.Fatalf("claim the answer: %+v %v", dec, err)
		}
		if _, _, err := e.Store.AppendHubInbox(context.Background(), hub, store.HubInboxEntry{Epic: "session:e", HubKey: core.NewHubKey(fakeServer, hub),
			Kind: store.InboxOperator, Body: "main", InReplyTo: q.Seq, By: core.UserHandle, DedupeKey: "operator:card-1", Delivery: "tok-card-1",
			Answer: qreq.answer()}, e.Now()); err != nil {
			t.Fatal(err)
		}
		// The process died after ending the stop, before recording any attempt:
		// the clear is the reply's own operation's.
		if err := e.Store.EndEpicStop(context.Background(), "session:e", store.StopClearer{Op: "card-1", Hub: hub}, e.Now()); err != nil {
			t.Fatal(err)
		}
		return e, hub, q, HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "main", OpID: "card-1", Expect: fence(src, id, true)}
	}
	own := store.EpicStop{SessionID: "session:e", By: "claude-02", At: time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)}
	e, hub, q, req := crashAt(t, own)
	// The retry cannot write its attempt record: it fails before anything is
	// mailed, and the stop it ended stands again.
	dir := filepath.Join(filepath.Dir(e.Paths.HubInboxPath(hub)), "delivered")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if res, err := e.SendToLead(context.Background(), userEnv, req); err == nil || res.MsgID != "" {
		t.Fatalf("the retry over an unwritable delivery receipt: %+v %v", res, err)
	}
	if ids, _ := amq.IDs(e.Paths.Root(), "agy-05", amq.BoxUnread); len(ids) != 0 {
		t.Fatalf("the failed retry mailed: %v", ids)
	}
	if st, ok, err := e.Store.EpicStop("session:e"); err != nil || !ok || !sameStop(st, own) {
		t.Fatalf("the stop after the clean failure: %+v %v %v", st, ok, err)
	}
	if it := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q); it.Status != store.InterventionOpen || it.Answer == nil || it.Answer.Op != "card-1" {
		t.Fatalf("the question after the clean failure: %+v", it)
	}
	// Once the record can be written the identical retry ends the stop it
	// restored and mails once, with the stop note.
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	res, err := e.SendToLead(context.Background(), userEnv, req)
	if err != nil || res.MsgID == "" || !res.Claimed || res.Claim != claimConfirmed {
		t.Fatalf("the retry once the record can be written: %+v %v", res, err)
	}
	if _, ok, err := e.Store.EpicStop("session:e"); err != nil || ok {
		t.Fatalf("the stop after the retry ended it: %v %v", ok, err)
	}
	body, err := readMessage(e, "agy-05", res.MsgID)
	if err != nil || !strings.Contains(body, "the user stopped the work at 2026-12-29T10:00:00Z") {
		t.Fatalf("the message the retry mailed: %q %v", body, err)
	}

	// A stop set since the recovery's clear is the one that stands: a clean
	// failure puts back nothing over it.
	e, _, _, req = crashAt(t, own)
	later := store.EpicStop{SessionID: "session:e", By: "claude-02", At: time.Date(2026, 12, 29, 11, 0, 0, 0, time.UTC)}
	if err := e.Store.PutEpicStop(later); err != nil {
		t.Fatal(err)
	}
	if _, err := e.SendToLead(context.Background(), userEnv, req); codeOf(err) != fault.Conflict || reasonOf(err) != reasonStoppedChanged {
		t.Fatalf("the retry with a later stop standing: %v", err)
	}
	if st, ok, err := e.Store.EpicStop("session:e"); err != nil || !ok || !sameStop(st, later) {
		t.Fatalf("the later stop after the refusal: %+v %v %v", st, ok, err)
	}
	// restoreStop of the recovery is conditional: the later stop stands over
	// the one it would put back.
	restore := e.restoreStop(own)
	restore()
	if st, ok, err := e.Store.EpicStop("session:e"); err != nil || !ok || !sameStop(st, later) {
		t.Fatalf("the later stop after a restore: %+v %v %v", st, ok, err)
	}
}

// An uncertain delivery is no clean negative: when whether the reply was
// mailed cannot be told, the stop the send had ended is not put back — a
// retry that finds the message there must not meet a stop that says it was
// never sent (S2-16).
func TestAnUncertainDeliveryKeepsTheStopItsSendEnded(t *testing.T) {
	e, hub := relayWorld(t)
	ctx := context.Background()
	q, src, id := askRow(t, e, hub, "session:e", "Which branch?", "ask-1")
	own := store.EpicStop{SessionID: "session:e", By: "claude-02", At: time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)}
	if err := e.Store.PutEpicStop(own); err != nil {
		t.Fatal(err)
	}
	// The mailbox cannot be listed to tell whether the relay went out.
	box := filepath.Join(e.Paths.Root(), "agents", "agy-05")
	if err := os.Chmod(box, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(box, 0o700) })
	real := e.AMQ
	e.AMQ = failingPost{Queue: real}
	req := HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "main", OpID: "card-1", Expect: fence(src, id, true)}
	res, err := e.SendToLead(ctx, userEnv, req)
	if err == nil || res.MsgID != "" {
		t.Fatalf("the send whose delivery outcome cannot be told: %+v %v", res, err)
	}
	if err := os.Chmod(box, 0o700); err != nil {
		t.Fatal(err)
	}
	e.AMQ = real
	row, has, err := e.Store.HubInboxByKey(hub, "operator:card-1")
	if err != nil || !has || row.Delivery == "" {
		t.Fatalf("the reply row of the uncertain send: %+v %v %v", row, has, err)
	}
	if d, has, err := e.Store.HubInboxDelivery(hub, row.Delivery); err != nil || !has || d.State != store.DeliveryAttempted {
		t.Fatalf("the delivery record of the uncertain send: %+v %v %v", d, has, err)
	}
	if _, ok, err := e.Store.EpicStop("session:e"); err != nil || ok {
		t.Fatalf("the stop an uncertain delivery put back: %v %v", ok, err)
	}
	if it := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q); it.Status != store.InterventionOpen || it.Answer == nil || it.Answer.Op != "card-1" {
		t.Fatalf("the question after the uncertain delivery: %+v", it)
	}
}

// A fence taken while the Epic runs is the stop transition it was taken at:
// a stop set and cleared between the fence and the send is another
// transition, and the retry of the interrupted reply is refused
// stopped_changed before anything is mailed, while a freshly fenced answer
// goes through.
func TestAFenceOnARunningEpicIsStaleAfterAStopAndClear(t *testing.T) {
	e, hub := relayWorld(t)
	ctx := context.Background()
	q, src, id := askRow(t, e, hub, "session:e", "Which branch?", "ask-1")
	// The answer was taken while the Epic ran, and claimed its occurrence.
	qreq := replyRequest{Hub: hub, Epic: "session:e", Body: "main", InReplyTo: q.Seq, Intervention: id, StoreID: src.StoreID, Seq: src.Seq, Fenced: true, Stopped: boolPtr(false)}
	if dec, err := e.claimAnswer(ctx, "session:e", id, "card-1", qreq, e.Now()); err != nil || dec.outcome != answerTake {
		t.Fatalf("claim the answer: %+v %v", dec, err)
	}
	// A stop is set and cleared since: the Epic runs again, at another
	// transition than the one the fence was taken at.
	stop := store.EpicStop{SessionID: "session:e", By: "claude-02", At: time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)}
	if err := e.Store.PutEpicStop(stop); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.EndEpicStop(ctx, "session:e", store.StopClearer{Agent: "agy-05"}, e.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	req := HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "main", OpID: "card-1", Expect: fence(src, id, false)}
	if res, err := e.SendToLead(ctx, userEnv, req); codeOf(err) != fault.Conflict || reasonOf(err) != reasonStoppedChanged || res.MsgID != "" {
		t.Fatalf("the retry of the reply fenced before a stop and clear: %+v %v", res, err)
	}
	if ids, _ := amq.IDs(e.Paths.Root(), "agy-05", amq.BoxUnread); len(ids) != 0 {
		t.Fatalf("the refused send mailed: %v", ids)
	}
	// A freshly fenced answer — the Epic is running at the transition it is
	// at now — claims the question and delivers once.
	fresh, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "dev", OpID: "card-2", Expect: fence(src, id, false)})
	if err != nil || fresh.MsgID == "" || !fresh.Claimed || fresh.Claim != claimConfirmed {
		t.Fatalf("the refreshed answer: %+v %v", fresh, err)
	}
	if it := rowIntervention(t, e, "session:e", store.InterventionLeadQuestion, q); it.Status != store.InterventionResolved || it.Answer == nil || it.Answer.Op != "card-2" {
		t.Fatalf("the question after the refreshed answer: %+v", it)
	}
}
