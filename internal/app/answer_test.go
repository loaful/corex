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
