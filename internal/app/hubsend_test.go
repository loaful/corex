package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// relayWorld is a real amq root with the Hub hub: session:e its Epic (its
// lead agy-05 live, linked to the Hub preferring claude-02), session:x
// another Hub's Epic led by agy-06, and claude-02 and claude-03 personal
// agents of hub.
func relayWorld(t *testing.T) (Env, string) {
	t.Helper()
	e := realAmqEnv(t, &fakeTerm{})
	e.Ancestors = func() ([]proc, error) { return []proc{{PID: fakePID + 9001}}, nil }
	hub, other := physical(t, t.TempDir()), physical(t, t.TempDir())
	key := core.NewHubKey(fakeServer, hub)
	old := time.Now().Add(-time.Hour)
	for _, h := range []core.Handle{"claude-02", "claude-03"} {
		session := "session:" + string(h)
		put(t, e, seed{Handle: h, Kind: core.Claude, Role: core.PersonalRole, SessionID: session, AgentPID: agentProcess(t), AdoptedAt: old})
		putHub(t, e, session, key)
	}
	put(t, e, seed{Handle: "agy-05", Kind: core.Agy, Role: implementerRole, SessionID: "session:e", AgentPID: agentProcess(t), AdoptedAt: old},
		seed{Handle: "agy-06", Kind: core.Agy, Role: implementerRole, SessionID: "session:x", AdoptedAt: old})
	for session, lead := range map[string]core.Handle{"session:e": "agy-05", "session:x": "agy-06"} {
		p := epicPolicy(session, fakeServer, "", "claude-02", old)
		p.LeadHandle = lead
		if err := e.Store.PutSessionPolicy(p); err != nil {
			t.Fatal(err)
		}
	}
	for _, h := range []string{"claude-02", "claude-03", "agy-05", "agy-06"} {
		if err := e.AMQ.EnsureMailbox(context.Background(), e.Paths.Root(), h); err != nil {
			t.Fatal(err)
		}
	}
	for _, l := range []core.Link{
		{Hub: key, Personal: core.SessionKey{Server: fakeServer, SessionID: "session:claude-02"}, PreferredPersonal: "claude-02", Epic: core.SessionKey{Server: fakeServer, SessionID: "session:e"}},
		{Hub: core.NewHubKey(fakeServer, other), Epic: core.SessionKey{Server: fakeServer, SessionID: "session:x"}},
	} {
		if err := e.Store.PutLink(l); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.Store.PutEpicLifecycle(store.EpicLifecycle{SessionID: "session:e", Server: fakeServer, Hub: key, State: store.EpicOpened}); err != nil {
		t.Fatal(err)
	}
	return e, hub
}

var userEnv = func(string) string { return "" }

// The Operator's message to an Epic of its Hub is kept in the Hub's inbox
// (kind operator) and mailed to the Epic's lead in its own name, which the
// gateway admits on arrival as corex_operator_relay; its subject names
// hub:<seq>, the directive's request id. A retry under the same --op-id
// sends nothing again; the op id with another message is a conflict.
// Another Hub's Epic, and an Epic with no live lead, are refused before
// anything is kept.
func TestOperatorSendReachesTheLead(t *testing.T) {
	e, hub := relayWorld(t)
	ctx := context.Background()
	req := HubSendRequest{Hub: hub, Session: "session:e", Body: "also cover the logout path", OpID: "me:note-1"}
	res, err := e.SendToLead(ctx, userEnv, req)
	if err != nil || res.Seq != 1 || res.Lead != "agy-05" || res.MsgID == "" || res.Control != "hub:1" || res.Replayed {
		t.Fatalf("send: %+v %v", res, err)
	}
	x, _ := e.Store.HubInbox(hub)
	if len(x) != 1 || x[0].Kind != store.InboxOperator || x[0].By != core.UserHandle || x[0].Body != req.Body || x[0].Epic != "session:e" || x[0].Thread != res.Thread {
		t.Fatalf("inbox %+v", x)
	}
	hdr, err := amq.ReadHeader(e.Paths.Root(), "agy-05", amq.BoxUnread, res.MsgID)
	if err != nil || hdr.From != "agy-05" || !strings.HasPrefix(hdr.Subject, "operator hub:1: also cover") {
		t.Fatalf("the lead's mail %+v %v", hdr, err)
	}
	kept, err := e.admit(ctx, recordNamed(t, e, "agy-05"))
	if err != nil || len(kept) != 1 || kept[0] != res.MsgID {
		t.Fatalf("the lead's arrival gate kept %v %v", kept, err)
	}
	again, err := e.SendToLead(ctx, userEnv, req)
	if err != nil || !again.Replayed || again.Seq != 1 || again.MsgID != res.MsgID {
		t.Errorf("the retry: %+v %v", again, err)
	}
	if ids, _ := amq.IDs(e.Paths.Root(), "agy-05", amq.BoxUnread); len(ids) != 1 {
		t.Errorf("the retry mailed again: %v", ids)
	}
	other := req
	other.Body = "something else"
	if _, err := e.SendToLead(ctx, userEnv, other); !isCode(err, fault.Conflict) {
		t.Errorf("the op id with another message: %v", err)
	}
	if _, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, Session: "session:x", Body: "hi"}); !errors.Is(err, ErrRefused) {
		t.Errorf("another Hub's Epic: %v", err)
	}
	leave(t, e, "agy-05")
	if _, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, Session: "session:e", Body: "hi"}); !isCode(err, fault.FailedPrecondition) {
		t.Errorf("no live lead: %v", err)
	}
	if x, _ := e.Store.HubInbox(hub); len(x) != 1 {
		t.Errorf("a refused message was kept: %+v", x)
	}
	if _, err := e.SendToLead(ctx, func(k string) string { return map[string]string{"ME_LANE": "delegated"}[k] }, req); operatorReason(err) != GuardDelegated {
		t.Errorf("an delegated caller: %v", err)
	}
}

// hub reply answers an inbox entry: to its Epic's lead, naming the entry
// (in_reply_to), on a thread of its own when the entry has none (a
// hand-back's).
func TestOperatorReplyAnswersAnInboxEntry(t *testing.T) {
	e, hub := relayWorld(t)
	ctx := context.Background()
	if _, _, err := e.RecordHandBackWith(ctx, Location{Block: "block:agy-05"}, HandBackRequest{Body: "PR #3 is green: merge it?"}); err != nil {
		t.Fatal(err)
	}
	q, _ := e.Store.HubInbox(hub)
	if len(q) != 1 || q[0].Kind != store.InboxHandBack {
		t.Fatalf("the hand-back's entry: %+v", q)
	}
	res, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: 1, Body: "yes, merge it"})
	if err != nil || res.Epic != "session:e" || res.Lead != "agy-05" || res.InReplyTo != 1 || res.Thread == "" || res.Seq != 2 {
		t.Fatalf("reply: %+v %v", res, err)
	}
	hdr, err := amq.ReadHeader(e.Paths.Root(), "agy-05", amq.BoxUnread, res.MsgID)
	if err != nil || !strings.HasPrefix(hdr.Subject, "operator hub:2: yes, merge it") || hdr.Thread != res.Thread {
		t.Errorf("the relay %+v %v", hdr, err)
	}
	if x, _ := e.Store.HubInbox(hub); len(x) != 2 || x[1].InReplyTo != 1 || x[1].Kind != store.InboxOperator {
		t.Errorf("inbox %+v", x)
	}
	if _, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: 99, Body: "?"}); !isCode(err, fault.NotFound) {
		t.Errorf("an entry that is not there: %v", err)
	}
}

// A reply to an entry on a thread with a message of its own, as the
// narrator rows an older adapter kept, stays on that thread and names the
// message it answers.
func TestOperatorReplyKeepsTheThreadAndParentOfItsEntry(t *testing.T) {
	e, hub := relayWorld(t)
	ctx := context.Background()
	q, _, err := e.Store.AppendHubInbox(ctx, hub, store.HubInboxEntry{Epic: "session:e", HubKey: core.NewHubKey(fakeServer, hub), Kind: "narrator",
		MsgID: "2026-12-04T10-00-00.000Z_pid1_parent01", Thread: "p2p/agy-05__claude-02", Body: "PR #3 is green: merge it?", By: "agy-05", DedupeKey: "narrator:old-1"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	res, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: "yes, merge it"})
	if err != nil || res.InReplyTo != q.Seq || res.Thread != q.Thread {
		t.Fatalf("reply: %+v %v", res, err)
	}
	hdr, err := amq.ReadHeader(e.Paths.Root(), "agy-05", amq.BoxUnread, res.MsgID)
	if err != nil || hdr.Thread != q.Thread {
		t.Errorf("the relay is not on its entry's thread %s: %+v %v", q.Thread, hdr, err)
	}
	if b, err := readMessage(e, "agy-05", res.MsgID); err != nil || !strings.Contains(b, q.MsgID) {
		t.Errorf("the relay does not name the message it answers (%s): %s %v", q.MsgID, b, err)
	}
}

// A reply delivered under an op id replays after the lead leaves: the
// message reached it, and the retry reports that, mailing nothing.
func TestADeliveredReplyReplaysAfterTheLeadLeaves(t *testing.T) {
	e, hub := relayWorld(t)
	ctx := context.Background()
	req := HubSendRequest{Hub: hub, Session: "session:e", Body: "merge PR #3", OpID: "reply-gone-1"}
	first, err := e.SendToLead(ctx, userEnv, req)
	if err != nil || first.MsgID == "" {
		t.Fatalf("send: %+v %v", first, err)
	}
	leave(t, e, "agy-05")
	again, err := e.SendToLead(ctx, userEnv, req)
	if err != nil || !again.Replayed || again.MsgID != first.MsgID || again.Seq != first.Seq || again.Lead != "agy-05" {
		t.Fatalf("the replay with its lead gone: %+v %v", again, err)
	}
	other := req
	other.Body = "something else"
	if _, err := e.SendToLead(ctx, userEnv, other); !isCode(err, fault.Conflict) {
		t.Errorf("the op id with another message, its lead gone: %v", err)
	}
}

// A relay mailed under an op id whose delivery was never recorded (the run
// died after AMQ took it) is recovered from the mailbox of the lead it was
// attempted to after that lead leaves: the retry reports that message and
// that lead, mailing nothing. A new op id with no live lead keeps nothing.
func TestAnAttemptedRelayIsRecoveredAfterTheLeadLeaves(t *testing.T) {
	e, hub := relayWorld(t)
	ctx := context.Background()
	req := HubSendRequest{Hub: hub, Session: "session:e", Body: "merge PR #3", OpID: "relay-attempted-1"}
	first, err := e.SendToLead(ctx, userEnv, req)
	if err != nil || first.MsgID == "" {
		t.Fatalf("send: %+v %v", first, err)
	}
	x, _ := e.Store.HubInbox(hub)
	if err := e.Store.PutHubInboxDelivery(hub, x[0].Delivery, store.HubInboxDelivery{State: store.DeliveryAttempted, AttemptedTo: []core.Handle{"agy-05"}, RoutedTo: "agy-05"}); err != nil {
		t.Fatal(err)
	}
	leave(t, e, "agy-05")
	again, err := e.SendToLead(ctx, userEnv, req)
	if err != nil || !again.Replayed || again.MsgID != first.MsgID || again.Lead != "agy-05" {
		t.Fatalf("the retry with its lead gone: %+v %v", again, err)
	}
	if ids, _ := amq.IDs(e.Paths.Root(), "agy-05", amq.BoxUnread); len(ids) != 1 {
		t.Errorf("the retry mailed again: %v", ids)
	}
	if _, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, Session: "session:e", Body: "new", OpID: "relay-new-1"}); !isCode(err, fault.FailedPrecondition) {
		t.Errorf("a new op id with no live lead: %v", err)
	}
	if x, _ := e.Store.HubInbox(hub); len(x) != 1 {
		t.Errorf("a message with no lead to take it was kept: %+v", x)
	}
}

// readMessage is message id in h's mailbox, whole.
func readMessage(e Env, h, id string) (string, error) {
	for _, box := range []amq.Box{amq.BoxUnread, amq.BoxDrained} {
		if b, err := amq.BodyPrefix(e.Paths.Root(), h, box, id, 1<<20); err == nil {
			hdr, _ := amq.ReadHeader(e.Paths.Root(), h, box, id)
			return strings.Join(hdr.Refs, ",") + "\n" + b, nil
		}
	}
	return "", errors.New("no such message")
}

// Concurrent hub send retries with the same --op-id serialize under
// LockHubInboxOp (while keeping inbox.lock off AMQ I/O) so the lead gets
// one relay message; an unresolved DeliveryAttempted fails closed without
// auto-resending, and a crash after inbox write reconciles without duplicating.
func TestOperatorSendOpIDSerializesAndFailsClosedOnUnresolvedAttempt(t *testing.T) {
	e, hub := relayWorld(t)
	ctx := context.Background()
	real := e.AMQ
	bp := &blockingPost{Queue: real, entered: make(chan struct{}), release: make(chan struct{})}
	var relOnce sync.Once
	release := func() { relOnce.Do(func() { close(bp.release) }) }
	t.Cleanup(release)
	e.AMQ = bp
	req := HubSendRequest{Hub: hub, Session: "session:e", Body: "ship it", OpID: "op-conc-1"}
	type out struct {
		res HubSendResult
		err error
	}
	chA := make(chan out, 1)
	go func() {
		r, err := e.SendToLead(ctx, userEnv, req)
		chA <- out{r, err}
	}()
	select {
	case <-bp.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first hub send never entered AMQ Post")
	}
	// inbox.lock must stay off the AMQ path.
	appendDone := make(chan error, 1)
	go func() {
		_, _, err := e.Store.AppendHubInbox(ctx, hub, store.HubInboxEntry{
			Epic: "session:e", Kind: store.InboxHandBack, HandBackSeq: 1, By: "claude-01", DedupeKey: "handback:session:e#1",
		}, time.Now())
		appendDone <- err
	}()
	select {
	case err := <-appendDone:
		if err != nil {
			t.Fatalf("unrelated inbox append while hub send in flight: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("inbox.lock was held across hub send AMQ I/O")
	}
	chB := make(chan out, 1)
	go func() {
		r, err := e.SendToLead(ctx, userEnv, req)
		chB <- out{r, err}
	}()
	time.Sleep(100 * time.Millisecond)
	if got := bp.calls.Load(); got != 1 {
		release()
		<-chA
		<-chB
		t.Fatalf("concurrent hub send posted %d times while first was in flight", got)
	}
	release()
	rA, rB := <-chA, <-chB
	if rA.err != nil || rB.err != nil || rA.res.Seq != rB.res.Seq || rA.res.MsgID == "" || rA.res.MsgID != rB.res.MsgID {
		t.Fatalf("concurrent hub send results: A=%+v(%v) B=%+v(%v)", rA.res, rA.err, rB.res, rB.err)
	}
	if got := bp.calls.Load(); got != 1 {
		t.Errorf("AMQ Post calls = %d, want 1", got)
	}

	// Unresolved DeliveryAttempted (empty lead mailbox) fails closed
	// without auto-resending, then reconciles once the relay appears in inbox.
	e.AMQ = real
	hubKey := core.NewHubKey(fakeServer, hub)
	unres, _, err := e.Store.AppendHubInbox(ctx, hub, store.HubInboxEntry{
		Epic: "session:e", HubKey: hubKey, Kind: store.InboxOperator, Thread: "hub/e/unres", Body: "hold on",
		By: core.UserHandle, DedupeKey: "operator:op-unres", Delivery: "tok-op-unres",
	}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Store.PutHubInboxDelivery(hub, "tok-op-unres", store.HubInboxDelivery{
		State: store.DeliveryAttempted, AttemptedTo: []core.Handle{"agy-05"}, RoutedTo: "agy-05",
	}); err != nil {
		t.Fatal(err)
	}
	unresReq := HubSendRequest{Hub: hub, Session: "session:e", Body: "hold on", OpID: "op-unres"}
	if _, err := e.SendToLead(ctx, userEnv, unresReq); !isCode(err, fault.FailedPrecondition) {
		t.Fatalf("unresolved DeliveryAttempted retry: got %v, want failed_precondition", err)
	}
	// Simulate the orphan AMQ child landing the relay in agy-05's inbox.
	msg := "---json\n{\"schema\":1,\"id\":\"relay-orphan-1\",\"from\":\"agy-05\",\"to\":[\"agy-05\"],\"thread\":\"hub/e/unres\",\"subject\":\"operator hub:3: hold on\",\"created\":\"2026-11-24T00:00:00Z\",\"context\":{\"corex_delivery\":{\"token\":\"tok-op-unres\"}}}\n---\nhold on\n"
	if err := os.WriteFile(filepath.Join(amq.Inbox(e.Paths.Root(), "agy-05"), "relay-orphan-1.md"), []byte(msg), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := e.SendToLead(ctx, userEnv, unresReq)
	if err != nil || !got.Replayed || got.Seq != unres.Seq || got.MsgID != "relay-orphan-1" {
		t.Fatalf("reconciled orphan relay: %+v %v", got, err)
	}
}

// Replaying a settled hub reply --op-id returns the original thread even if
// the parent entry's delivery later populates a different thread.
func TestOperatorReplyOpIDReplayKeepsOriginalThread(t *testing.T) {
	e, hub := relayWorld(t)
	ctx := context.Background()
	key := core.NewHubKey(fakeServer, hub)
	parent, _, err := e.Store.AppendHubInbox(ctx, hub, store.HubInboxEntry{
		Epic: "session:e", HubKey: key, Kind: store.InboxAttention, Subject: attentionWaiting, Body: "merge it?",
		By: "agy-05", DedupeKey: "attention:pending-1", Delivery: "tok-parent-1",
	}, time.Now())
	if err != nil || parent.Seq != 1 || parent.Thread != "" {
		t.Fatalf("pending parent: %+v %v", parent, err)
	}
	req := HubSendRequest{Hub: hub, ReplyTo: 1, Body: "yes, merge", OpID: "reply-thread-1"}
	first, err := e.SendToLead(ctx, userEnv, req)
	if err != nil || first.MsgID == "" || !strings.HasPrefix(first.Thread, "hub/") {
		t.Fatalf("first reply while parent thread empty: %+v %v", first, err)
	}
	// Parent's AMQ delivery finishes later and fills in its p2p thread.
	if err := e.Store.PutHubInboxDelivery(hub, "tok-parent-1", store.HubInboxDelivery{
		State: store.DeliveryDelivered, MsgID: "parent-msg-1", Thread: "p2p/agy-05__claude-02", RoutedTo: "claude-02",
	}); err != nil {
		t.Fatal(err)
	}
	replay, err := e.SendToLead(ctx, userEnv, req)
	if err != nil || !replay.Replayed || replay.MsgID != first.MsgID || replay.Thread != first.Thread {
		t.Fatalf("replayed reply: %+v (%v), want msg_id=%q thread=%q", replay, err, first.MsgID, first.Thread)
	}
}

// F2b: Corrupt or structurally invalid sidecar while an orphan operator relay
// AMQ child is in flight must fail closed (FailedPrecondition /
// relay_delivery_pending) instead of auto-resending, and once the orphan lands
// its relay, a subsequent retry reconciles that single message and repairs the
// sidecar.
func TestOperatorSendOpIDCorruptSidecarWithOrphanChildFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name    string
		corrupt string
	}{
		{"corrupt_json", "{corrupt"},
		{"unknown_state", `{"state":"bogus"}`},
		{"delivered_missing_id", `{"state":"delivered"}`},
		{"invalid_attempted", `{"state":"attempted"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, hub := relayWorld(t)
			ctx := context.Background()
			real := e.AMQ
			hubKey := core.NewHubKey(fakeServer, hub)
			entry, _, err := e.Store.AppendHubInbox(ctx, hub, store.HubInboxEntry{
				Epic: "session:e", HubKey: hubKey, Kind: store.InboxOperator, Thread: "hub/e/op-orphan", Body: "go",
				By: core.UserHandle, DedupeKey: "operator:op-corrupt-orphan", Delivery: "tok-op-corrupt-orphan",
			}, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			if err := e.Store.PutHubInboxDelivery(hub, "tok-op-corrupt-orphan", store.HubInboxDelivery{
				State: store.DeliveryAttempted, AttemptedTo: []core.Handle{"agy-05"}, RoutedTo: "agy-05",
			}); err != nil {
				t.Fatal(err)
			}
			orphan := &gatedOrphanPost{Queue: real, gate: make(chan struct{}), done: make(chan error, 1)}
			var releaseOnce sync.Once
			releaseOrphan := func() error {
				var oerr error
				releaseOnce.Do(func() {
					close(orphan.gate)
					oerr = <-orphan.done
				})
				return oerr
			}
			t.Cleanup(func() { _ = releaseOrphan() })

			e.AMQ = orphan
			rc := []byte(`{"corex_hub":{"hub":"` + hub + `","seq":1},"corex_delivery":{"token":"tok-op-corrupt-orphan"}}`)
			_, _, _ = e.post(ctx, Outgoing{
				From: "agy-05", To: []core.Handle{"agy-05"}, Check: true, Context: rc,
				Op:   core.Operation{Kind: core.OpOperatorRelay, System: true, Hub: hubKey},
				Args: []string{"--allow-self", "--labels", amq.SystemLabel, "--thread", "hub/e/op-orphan", "--subject", "operator hub:1: go", "--body", "go"},
			})

			deliveredDir := filepath.Join(filepath.Dir(e.Paths.HubInboxPath(hub)), "delivered")
			entries, err := os.ReadDir(deliveredDir)
			if err != nil || len(entries) != 1 {
				t.Fatalf("delivered dir: %v %v", entries, err)
			}
			if err := os.WriteFile(filepath.Join(deliveredDir, entries[0].Name()), []byte(tc.corrupt), 0o600); err != nil {
				t.Fatal(err)
			}

			bp := &blockingPost{Queue: real, entered: make(chan struct{}), release: make(chan struct{})}
			close(bp.release)
			e.AMQ = bp
			req := HubSendRequest{Hub: hub, Session: "session:e", Body: "go", OpID: "op-corrupt-orphan"}
			if res, err := e.SendToLead(ctx, userEnv, req); !isCode(err, fault.FailedPrecondition) {
				t.Fatalf("SendToLead retry on %s sidecar: got res=%+v err=%v, want failed_precondition", tc.name, res, err)
			}
			if got := bp.calls.Load(); got != 0 {
				t.Fatalf("SendToLead retry on %s sidecar auto-resent %d time(s), want 0", tc.name, got)
			}

			if oerr := releaseOrphan(); oerr != nil {
				t.Fatalf("orphan relay post: %v", oerr)
			}
			ids, _ := amq.IDs(e.Paths.Root(), "agy-05", amq.BoxUnread)
			if len(ids) != 1 {
				t.Fatalf("agy-05 unread = %v, want exactly 1 relay message", ids)
			}

			// Subsequent retry reconciles the orphan's relay and repairs the sidecar.
			reconciled, err := e.SendToLead(ctx, userEnv, req)
			if err != nil || !reconciled.Replayed || reconciled.Seq != entry.Seq || reconciled.MsgID != ids[0] {
				t.Fatalf("post-orphan SendToLead retry: got %+v (%v), want reconciled msg_id=%s", reconciled, err, ids[0])
			}
			if got := bp.calls.Load(); got != 0 {
				t.Errorf("post-orphan SendToLead called AMQ Post %d time(s), want 0", got)
			}
			if d, ok, derr := e.Store.HubInboxDelivery(hub, "tok-op-corrupt-orphan"); derr != nil || !ok || d.State != store.DeliveryDelivered || d.MsgID != ids[0] {
				t.Errorf("repaired operator sidecar: %+v ok=%v err=%v", d, ok, derr)
			}
		})
	}
}

// F2b: When the lead changes after an attempt and the sidecar becomes
// unreadable, SendToLead --op-id retry fails closed rather than sending a
// duplicate relay to the new lead.
func TestOperatorSendOpIDCorruptSidecarAfterLeadRotationFailsClosed(t *testing.T) {
	e, hub := relayWorld(t)
	ctx := context.Background()
	real := e.AMQ
	req := HubSendRequest{Hub: hub, Session: "session:e", Body: "pause slice 2", OpID: "op-rot-corrupt"}
	first, err := e.SendToLead(ctx, userEnv, req)
	if err != nil || first.MsgID == "" {
		t.Fatalf("first relay: %+v %v", first, err)
	}
	// The lead changes from agy-05 to agy-07, and the delivery sidecar corrupts.
	leave(t, e, "agy-05")
	put(t, e, seed{Handle: "agy-07", Kind: core.Agy, Role: implementerRole, SessionID: "session:e", AdoptedAt: time.Now()})
	p := epicPolicy("session:e", fakeServer, "", "claude-02", time.Now())
	p.LeadHandle = "agy-07"
	if err := e.Store.PutSessionPolicy(p); err != nil {
		t.Fatal(err)
	}
	if err := e.AMQ.EnsureMailbox(ctx, e.Paths.Root(), "agy-07"); err != nil {
		t.Fatal(err)
	}
	deliveredDir := filepath.Join(filepath.Dir(e.Paths.HubInboxPath(hub)), "delivered")
	entries, err := os.ReadDir(deliveredDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("delivered dir: %v %v", entries, err)
	}
	if err := os.WriteFile(filepath.Join(deliveredDir, entries[0].Name()), []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}

	bp := &blockingPost{Queue: real, entered: make(chan struct{}), release: make(chan struct{})}
	close(bp.release)
	e.AMQ = bp
	if res, err := e.SendToLead(ctx, userEnv, req); !isCode(err, fault.FailedPrecondition) {
		t.Fatalf("retry after lead rotation + corrupt sidecar: got res=%+v err=%v, want failed_precondition", res, err)
	}
	if got := bp.calls.Load(); got != 0 {
		t.Fatalf("retry auto-resent %d time(s) to the new lead, want 0", got)
	}
	if ids, _ := amq.IDs(e.Paths.Root(), "agy-07", amq.BoxUnread); len(ids) != 0 {
		t.Errorf("new lead agy-07 received duplicate relay %v", ids)
	}
}

// A reply finds its entry by seq in an inbox whose seqs do not rise (one
// edited by hand), as it did by reading every entry.
func TestOperatorReplyFindsItsEntryInAnInboxOutOfOrder(t *testing.T) {
	e, hub := relayWorld(t)
	ctx := context.Background()
	path := e.Store.P.HubInboxPath(hub)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	var log []byte
	for _, seq := range []int64{5, 3} {
		line, err := json.Marshal(store.HubInboxEntry{Schema: store.HubInboxSchema, Seq: seq, At: e.Now(), Epic: "session:e", Kind: store.InboxHandBack,
			Body: fmt.Sprint("entry ", seq), By: "agy-05", DedupeKey: fmt.Sprint("legacy:", seq)})
		if err != nil {
			t.Fatal(err)
		}
		log = append(append(log, line...), '\n')
	}
	if err := os.WriteFile(path, log, 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: 3, Body: "yes"})
	if err != nil || res.InReplyTo != 3 || res.Epic != "session:e" {
		t.Fatalf("a reply to 3: %+v %v", res, err)
	}
}
