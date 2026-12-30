package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// epic open persists an optional opaque --ref to lifecycle.json and state.json
// without parsing it, checks --expected-goal-sha256 against contract bytes
// before allocating or starting a session, and binds both to --op-id.
func TestEpicOpenRefAndExpectedGoalSHA256(t *testing.T) {
	e, term, loc, goal := openEpicWorld(t)
	ctx := context.Background()
	op := mustResolveOperator(t, e, paneEnv(loc.Block))
	dir := filepath.Dir(goal)
	body, err := os.ReadFile(goal)
	if err != nil {
		t.Fatal(err)
	}
	wantSHA := store.ContractDigest(body)
	wrongSHA := strings.Repeat("0", 64)
	opaqueRef := "ext/work-item:opaque#42?k=v"

	// Validation errors before side effects.
	if _, err := e.OpenEpicFor(ctx, op, EpicRequest{Name: "bad-ref", Dir: dir, Asked: "go", Ref: "line1\nline2"}); !errors.Is(err, ErrUsage) {
		t.Fatalf("newline --ref = %v, want ErrUsage", err)
	}
	if _, err := e.OpenEpicFor(ctx, op, EpicRequest{Name: "no-goal", Dir: dir, Asked: "go", ExpectedGoalSHA256: wantSHA}); !errors.Is(err, ErrUsage) {
		t.Fatalf("--expected-goal-sha256 without --goal = %v, want ErrUsage", err)
	}
	if _, err := e.OpenEpicFor(ctx, op, EpicRequest{Name: "bad-hex", Dir: dir, Goal: goal, ExpectedGoalSHA256: strings.ToUpper(wantSHA)}); !errors.Is(err, ErrUsage) {
		t.Fatalf("uppercase --expected-goal-sha256 = %v, want ErrUsage", err)
	}

	// Digest mismatch fails with Conflict before any Rex session is created.
	if _, err := e.OpenEpicFor(ctx, op, EpicRequest{Name: "mismatch", Dir: dir, Goal: goal, ExpectedGoalSHA256: wrongSHA, Ref: opaqueRef}); !isCode(err, fault.Conflict) || reasonOf(err) != "goal_sha256_mismatch" {
		t.Fatalf("file digest mismatch = %v, want Conflict(goal_sha256_mismatch)", err)
	}
	if _, err := e.OpenEpicFor(ctx, op, EpicRequest{Name: "piped-mismatch", Dir: dir, GoalText: "GOAL: piped\n", ExpectedGoalSHA256: wrongSHA}); !isCode(err, fault.Conflict) || reasonOf(err) != "goal_sha256_mismatch" {
		t.Fatalf("piped digest mismatch = %v, want Conflict(goal_sha256_mismatch)", err)
	}
	if len(term.sessions_) != 0 {
		t.Fatalf("mismatched open created Rex sessions: %+v", term.sessions_)
	}

	// Dry-run echoes --ref and validates matching --expected-goal-sha256.
	dry, err := e.OpenEpicFor(ctx, op, EpicRequest{Name: "ref-epic", Dir: dir, Goal: goal, ExpectedGoalSHA256: wantSHA, Ref: opaqueRef, OpID: "op-ref-1", DryRun: true})
	if err != nil {
		t.Fatalf("dry-run open with matching sha and ref: %v", err)
	}
	if dry.Ref != opaqueRef || dry.Plan == nil || dry.Plan.Ref != opaqueRef {
		t.Fatalf("dry-run ref = %q plan=%+v, want %q", dry.Ref, dry.Plan, opaqueRef)
	}

	// Real open persists Ref to lifecycle.json and EpicState (state.json).
	res, err := openUnadopted(t, e, op, "block:epic-1-1", EpicRequest{
		Name: "ref-epic", Dir: dir, Goal: goal, ExpectedGoalSHA256: wantSHA, Ref: opaqueRef, OpID: "op-ref-1",
	})
	if res.SessionID == "" {
		t.Fatalf("open did not create session: err=%v", err)
	}
	if res.Ref != opaqueRef {
		t.Fatalf("EpicResult.Ref = %q, want %q", res.Ref, opaqueRef)
	}
	lc, ok, err := e.Store.EpicLifecycle(res.SessionID)
	if err != nil || !ok || lc.Ref != opaqueRef {
		t.Fatalf("lifecycle.json Ref = %q ok=%v err=%v, want %q", lc.Ref, ok, err, opaqueRef)
	}
	sv, err := e.EpicStateOf(res.SessionID)
	if err != nil || sv.Lifecycle == nil || sv.Lifecycle.Ref != opaqueRef {
		t.Fatalf("EpicStateOf Lifecycle.Ref = %+v err=%v, want %q", sv.Lifecycle, err, opaqueRef)
	}

	// Reusing --op-id with a different --ref or --expected-goal-sha256 is op_id_reused.
	if _, err := e.OpenEpicFor(ctx, op, EpicRequest{Name: "ref-epic", Dir: dir, Goal: goal, ExpectedGoalSHA256: wantSHA, Ref: "other-ref", OpID: "op-ref-1", DryRun: true}); !isCode(err, fault.Conflict) || reasonOf(err) != "op_id_reused" {
		t.Fatalf("different --ref on same --op-id = %v, want op_id_reused", err)
	}
	if _, err := e.OpenEpicFor(ctx, op, EpicRequest{Name: "ref-epic", Dir: dir, Goal: goal, Ref: opaqueRef, OpID: "op-ref-1", DryRun: true}); !isCode(err, fault.Conflict) || reasonOf(err) != "op_id_reused" {
		t.Fatalf("omitted --expected-goal-sha256 on same --op-id = %v, want op_id_reused", err)
	}

	// Matching replay under --op-id succeeds and preserves Ref.
	replay, err := e.OpenEpicFor(ctx, op, EpicRequest{Name: "ref-epic", Dir: dir, Goal: goal, ExpectedGoalSHA256: wantSHA, Ref: opaqueRef, OpID: "op-ref-1", DryRun: true})
	if err != nil || !replay.Replayed || replay.Ref != opaqueRef {
		t.Fatalf("dry-run replay = %+v err=%v, want Replayed with Ref %q", replay, err, opaqueRef)
	}

	// Piped contract with matching digest passes dry-run.
	piped := "GOAL: piped ok\n"
	if _, err := e.OpenEpicFor(ctx, op, EpicRequest{Name: "piped-ok", Dir: dir, GoalText: piped, ExpectedGoalSHA256: store.ContractDigest([]byte(piped)), DryRun: true}); err != nil {
		t.Fatalf("piped matching sha dry-run = %v", err)
	}
}

// Accepted post-hand-back rework invalidates any close pinned to (or unpinned
// on) the prior hand-back with Conflict, rejects replaying the old hand-back
// --op-id, and forces re-handing back identical report bytes to advance Seq
// and require fresh Hub confirmation.
func TestReworkFenceInvalidatesCloseAndAdvancesIdenticalHandBack(t *testing.T) {
	e, personal, lead, closer := handBackWorld(t)
	ctx := context.Background()
	const report = "All checks pass."

	h1, changed, err := recordPinned(e, lead, HandBackRequest{Body: report, OpID: "hb-1"})
	if err != nil || !changed || h1.Seq != 1 {
		t.Fatalf("first hand-back = %+v changed=%v err=%v", h1, changed, err)
	}
	if _, err := closeEpic(e, closer, CloseRequest{Session: "session:epic", Asked: "close it", Force: true, HandBack: 1, DryRun: true}); err != nil {
		t.Fatalf("dry close before rework: %v", err)
	}

	// Operator sends rework after hand-back 1.
	sendRes, err := asPane(e, "block:me").SendToLead(ctx, personal, HubSendRequest{Session: "session:epic", Body: "Please add regression coverage for edge X", OpID: "rework-1"})
	if err != nil || sendRes.MsgID == "" {
		t.Fatalf("SendToLead rework = %+v err=%v", sendRes, err)
	}
	lc, _, err := e.Store.EpicLifecycle("session:epic")
	if err != nil || lc.ReworkSeq != 1 {
		t.Fatalf("lifecycle ReworkSeq = %d err=%v, want 1", lc.ReworkSeq, err)
	}
	sv, err := e.EpicStateOf("session:epic")
	if err != nil || sv.Lifecycle == nil || sv.Lifecycle.ReworkSeq != 1 {
		t.Fatalf("EpicState Lifecycle.ReworkSeq = %+v err=%v, want 1", sv.Lifecycle, err)
	}

	// Both pinned (--hand-back 1) and unpinned close fail with Conflict even with --force.
	for name, req := range map[string]CloseRequest{
		"pinned":   {Session: "session:epic", Asked: "close it", Force: true, HandBack: 1},
		"unpinned": {Session: "session:epic", Asked: "close it", Force: true},
	} {
		if _, err := closeEpic(e, closer, req); !isCode(err, fault.Conflict) || reasonOf(err) != "hand_back_reworked" {
			t.Fatalf("%s close after rework = %v, want Conflict(hand_back_reworked)", name, err)
		}
	}

	// Reusing the pre-rework hand-back --op-id is refused.
	if _, _, err := recordPinned(e, lead, HandBackRequest{Body: report, OpID: "hb-1"}); !isCode(err, fault.Conflict) || reasonOf(err) != "op_id_reused" {
		t.Fatalf("reusing pre-rework hand-back op-id = %v, want Conflict(op_id_reused)", err)
	}

	// Re-handing back identical bytes advances Seq to 2 and records a fresh
	// Hub inbox entry and open hand_back:2 intervention.
	h2, changed, err := recordPinned(e, lead, HandBackRequest{Body: report, OpID: "hb-2"})
	if err != nil || !changed || h2.Seq != 2 {
		t.Fatalf("re-hand-back identical bytes after rework = %+v changed=%v err=%v, want Seq=2 changed=true", h2, changed, err)
	}
	hubDir := lc.Hub.Dir()
	entries, err := e.Store.HubInbox(hubDir)
	if err != nil {
		t.Fatal(err)
	}
	var hbSeqs []int
	for _, x := range entries {
		if x.Kind == store.InboxHandBack {
			hbSeqs = append(hbSeqs, x.HandBackSeq)
		}
	}
	if len(hbSeqs) != 2 || hbSeqs[0] != 1 || hbSeqs[1] != 2 {
		t.Fatalf("Hub inbox hand-back seqs = %v, want [1 2]", hbSeqs)
	}
	if h1Int := interventionOf(t, e, "session:epic", store.InterventionHandBack, "1"); h1Int.Status != store.InterventionResolved || h1Int.ResolvedReason != resolveSuperseded {
		t.Fatalf("hand_back:1 after Seq 2 = %+v, want resolved(superseded)", h1Int)
	}
	if h2Int := interventionOf(t, e, "session:epic", store.InterventionHandBack, "2"); h2Int.Status != store.InterventionOpen {
		t.Fatalf("hand_back:2 = %+v, want open", h2Int)
	}

	// Stale close pinned to 1 still fails (hand_back_mismatch); pinned to 2 closes cleanly.
	if _, err := closeEpic(e, closer, CloseRequest{Session: "session:epic", Asked: "close it", Force: true, HandBack: 1}); !isCode(err, fault.Conflict) || reasonOf(err) != "hand_back_mismatch" {
		t.Fatalf("close pinned to stale seq 1 = %v, want Conflict(hand_back_mismatch)", err)
	}
	res, err := closeEpic(e, closer, CloseRequest{Session: "session:epic", Asked: "close it", Force: true, HandBack: 2})
	if err != nil || res.LifecycleState != store.EpicClosed {
		t.Fatalf("close pinned to fresh seq 2 = %+v err=%v, want closed", res, err)
	}
}

// S3-2: Explicit 3-phase rework fence state machine (BeginRework ->
// CommitRework on delivered/uncertain, AbortRework on definite clean-negative
// failure) plus mandatory DeliveryAttempted for unkeyed sends.
func TestReworkFenceCommitPointAndFailedRelayRetry(t *testing.T) {
	ctx := context.Background()
	const report = "All checks pass."

	t.Run("unkeyed attempt-write failure never calls AMQ or fences close", func(t *testing.T) {
		e, personal, lead, closer := handBackWorld(t)
		if _, _, err := recordPinned(e, lead, HandBackRequest{Body: report, OpID: "hb-1"}); err != nil {
			t.Fatal(err)
		}
		lc, _, err := e.Store.EpicLifecycle("session:epic")
		if err != nil {
			t.Fatal(err)
		}
		// Make the delivered sidecar dir a regular file so PutHubInboxDelivery fails.
		delivPath := filepath.Join(filepath.Dir(e.Paths.HubInboxPath(lc.Hub.Dir())), "delivered")
		if err := os.RemoveAll(delivPath); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(delivPath, []byte("block"), 0o600); err != nil {
			t.Fatal(err)
		}
		amqCalls := 0
		if fakeAMQ, ok := e.AMQ.(*amq.Fake); ok {
			fakeAMQ.Fail = func(op string, _ []string) error {
				if op == "send" {
					amqCalls++
					return errors.New("should not call AMQ")
				}
				return nil
			}
		}
		if _, err := asPane(e, "block:me").SendToLead(ctx, personal, HubSendRequest{Session: "session:epic", Body: "unkeyed rework"}); err == nil {
			t.Fatal("expected unkeyed attempt-write failure")
		}
		if amqCalls != 0 {
			t.Fatalf("AMQ send called %d times despite attempt-write failure, want 0", amqCalls)
		}
		lcAfter, _, err := e.Store.EpicLifecycle("session:epic")
		if err != nil || lcAfter.ReworkSeq != 0 || lcAfter.ReworkPending != 0 {
			t.Fatalf("lifecycle after attempt-write failure = (rework=%d pending=%d) err=%v, want (0, 0)", lcAfter.ReworkSeq, lcAfter.ReworkPending, err)
		}
		if _, err := closeEpic(e, closer, CloseRequest{Session: "session:epic", Asked: "close it", Force: true, HandBack: 1, DryRun: true}); err != nil {
			t.Fatalf("close preview blocked after attempt-write failure: %v", err)
		}
	})

	t.Run("definite AMQ failure aborts pending fence, does not mint Seq 2, and op-id retry delivers and fences", func(t *testing.T) {
		e, personal, lead, closer := handBackWorld(t)
		if _, _, err := recordPinned(e, lead, HandBackRequest{Body: report, OpID: "hb-1"}); err != nil {
			t.Fatal(err)
		}
		fakeAMQ, ok := e.AMQ.(*amq.Fake)
		if !ok {
			t.Skip("requires amq.Fake")
		}
		// Definite clean-negative AMQ send failure rolls back ReworkPending.
		fakeAMQ.Fail = func(op string, _ []string) error {
			if op == "send" {
				return errors.New("amq: transient send error")
			}
			return nil
		}
		req := HubSendRequest{Session: "session:epic", Body: "fix edge case", OpID: "rework-retry-1"}
		if _, err := asPane(e, "block:me").SendToLead(ctx, personal, req); err == nil {
			t.Fatal("expected transient AMQ send failure")
		}
		lc, _, err := e.Store.EpicLifecycle("session:epic")
		if err != nil || lc.ReworkSeq != 0 || lc.ReworkPending != 0 {
			t.Fatalf("lifecycle after clean-negative AMQ failure = (rework=%d pending=%d) err=%v, want (0, 0)", lc.ReworkSeq, lc.ReworkPending, err)
		}
		// Re-handing back identical bytes while no rework landed is an
		// idempotent no-op (Seq stays 1; never falsely mints Seq 2).
		same, changed, err := recordPinned(e, lead, HandBackRequest{Body: report})
		if err != nil || changed || same.Seq != 1 {
			t.Fatalf("identical re-hand-back after clean-negative failure = %+v changed=%v err=%v, want Seq=1 changed=false", same, changed, err)
		}
		// Retrying with the same --op-id once AMQ recovers delivers the queued
		// row and promotes ReworkSeq=1.
		fakeAMQ.Fail = nil
		res, err := asPane(e, "block:me").SendToLead(ctx, personal, req)
		if err != nil || res.MsgID == "" || !res.Replayed {
			t.Fatalf("retry SendToLead after transient failure = %+v err=%v, want delivered replay", res, err)
		}
		lc, _, err = e.Store.EpicLifecycle("session:epic")
		if err != nil || lc.ReworkSeq != 1 || lc.ReworkPending != 0 {
			t.Fatalf("lifecycle after delivered retry = (rework=%d pending=%d) err=%v, want (1, 0)", lc.ReworkSeq, lc.ReworkPending, err)
		}
		// Stale hand-back 1 is now fenced until a fresh hand-back is recorded.
		if _, err := closeEpic(e, closer, CloseRequest{Session: "session:epic", Asked: "close it", Force: true, HandBack: 1}); !isCode(err, fault.Conflict) || reasonOf(err) != "hand_back_reworked" {
			t.Fatalf("close after delivered rework = %v, want Conflict(hand_back_reworked)", err)
		}
		// Fresh hand-back with identical bytes advances Seq to 2 and allows closing.
		h2, changed, err := recordPinned(e, lead, HandBackRequest{Body: report, OpID: "hb-2"})
		if err != nil || !changed || h2.Seq != 2 {
			t.Fatalf("fresh hand-back after delivered rework = %+v changed=%v err=%v, want Seq=2", h2, changed, err)
		}
		closed, err := closeEpic(e, closer, CloseRequest{Session: "session:epic", Asked: "close it", Force: true, HandBack: 2})
		if err != nil || closed.LifecycleState != store.EpicClosed {
			t.Fatalf("close on Seq 2 = %+v err=%v, want closed", closed, err)
		}
	})

	t.Run("mid-flight ReworkPending fences close until settled", func(t *testing.T) {
		e, _, lead, closer := handBackWorld(t)
		if _, _, err := recordPinned(e, lead, HandBackRequest{Body: report, OpID: "hb-1"}); err != nil {
			t.Fatal(err)
		}
		// Simulate crash right after BeginRework while e.post was in flight.
		lc, _, err := e.Store.EpicLifecycle("session:epic")
		if err != nil {
			t.Fatal(err)
		}
		if !lc.BeginRework(e.Now().UTC(), "tok-mid-flight") {
			t.Fatal("BeginRework returned false")
		}
		if err := e.Store.PutEpicLifecycle(lc); err != nil {
			t.Fatal(err)
		}
		if _, err := closeEpic(e, closer, CloseRequest{Session: "session:epic", Asked: "close it", Force: true, HandBack: 1}); !isCode(err, fault.Conflict) || reasonOf(err) != "hand_back_reworked" {
			t.Fatalf("close while ReworkPending=1 = %v, want Conflict(hand_back_reworked)", err)
		}
		// Committing settles ReworkPending -> ReworkSeq cleanly when token matches.
		if err := e.settleRework(ctx, "session:epic", "tok-mid-flight", true); err != nil {
			t.Fatal(err)
		}
		lc, _, err = e.Store.EpicLifecycle("session:epic")
		if err != nil || lc.ReworkSeq != 1 || lc.ReworkPending != 0 || lc.ReworkPendingToken != "" {
			t.Fatalf("lifecycle after settleRework(true) = (rework=%d pending=%d tok=%q) err=%v, want (1, 0, \"\")", lc.ReworkSeq, lc.ReworkPending, lc.ReworkPendingToken, err)
		}
	})

	t.Run("pre-hand-back send finishing after Seq 1 does not invalidate Seq 1", func(t *testing.T) {
		e, personal, lead, closer := handBackWorld(t)
		fakeAMQ, ok := e.AMQ.(*amq.Fake)
		if !ok {
			t.Skip("requires amq.Fake")
		}
		// Interleave: a plain operator send begins BEFORE any hand-back exists
		// (beganRework=false), and while AMQ delivery is in flight the lead
		// records hand-back Seq 1. Completing the send must NOT promote
		// ReworkSeq to 1 or block close on Seq 1.
		var hbErr error
		once := false
		fakeAMQ.Fail = func(op string, _ []string) error {
			if op == "send" && !once {
				once = true
				_, _, hbErr = recordPinned(e, lead, HandBackRequest{Body: report, OpID: "hb-during-send"})
			}
			return nil
		}
		if res, err := asPane(e, "block:me").SendToLead(ctx, personal, HubSendRequest{Session: "session:epic", Body: "pre-hand-back note", OpID: "note-before-hb"}); err != nil || res.MsgID == "" {
			t.Fatalf("pre-hand-back SendToLead = %+v err=%v", res, err)
		}
		if hbErr != nil {
			t.Fatalf("hand-back during send: %v", hbErr)
		}
		// Calling CommitRework directly when ReworkPending == 0 is also a no-op.
		if err := e.settleRework(ctx, "session:epic", "unrelated-tok", true); err != nil {
			t.Fatal(err)
		}
		lc, _, err := e.Store.EpicLifecycle("session:epic")
		if err != nil || lc.ReworkSeq != 0 || lc.ReworkPending != 0 {
			t.Fatalf("lifecycle after pre-hand-back send = (rework=%d pending=%d) err=%v, want (0, 0)", lc.ReworkSeq, lc.ReworkPending, err)
		}
		closed, err := closeEpic(e, closer, CloseRequest{Session: "session:epic", Asked: "close it", Force: true, HandBack: 1})
		if err != nil || closed.LifecycleState != store.EpicClosed {
			t.Fatalf("close on Seq 1 after pre-hand-back send = %+v err=%v, want closed", closed, err)
		}
	})

	t.Run("recovering an older relay never settles a newer pending rework owned by another token", func(t *testing.T) {
		e, personal, lead, _ := handBackWorld(t)
		oldReq := HubSendRequest{Session: "session:epic", Body: "early note", OpID: "old-op-1"}
		oldRes, err := asPane(e, "block:me").SendToLead(ctx, personal, oldReq)
		if err != nil || oldRes.MsgID == "" {
			t.Fatalf("initial SendToLead = %+v err=%v", oldRes, err)
		}
		lc, _, err := e.Store.EpicLifecycle("session:epic")
		if err != nil {
			t.Fatal(err)
		}
		hubDir := lc.Hub.Dir()
		// Simulate crash before DeliveryDelivered was persisted for old-op-1
		// so retrying old-op-1 takes reconcileReply's relayedAlready recovery path.
		entries, err := e.Store.HubInbox(hubDir)
		if err != nil {
			t.Fatal(err)
		}
		var oldDelivery string
		for _, x := range entries {
			if x.Seq == oldRes.Seq {
				oldDelivery = x.Delivery
			}
		}
		if oldDelivery == "" {
			t.Fatal("missing delivery token on old inbox row")
		}
		if err := e.Store.PutHubInboxDelivery(hubDir, oldDelivery, store.HubInboxDelivery{
			State: store.DeliveryAttempted, AttemptedTo: []core.Handle{oldRes.Lead}, RoutedTo: oldRes.Lead,
		}); err != nil {
			t.Fatal(err)
		}

		// Record hand-back Seq 1 and start a DIFFERENT in-flight rework fence.
		if _, _, err := recordPinned(e, lead, HandBackRequest{Body: report, OpID: "hb-1"}); err != nil {
			t.Fatal(err)
		}
		lc, _, err = e.Store.EpicLifecycle("session:epic")
		if err != nil {
			t.Fatal(err)
		}
		if !lc.BeginRework(e.Now().UTC(), "newer-rework-token") {
			t.Fatal("BeginRework for newer rework returned false")
		}
		if err := e.Store.PutEpicLifecycle(lc); err != nil {
			t.Fatal(err)
		}

		// Retrying old-op-1 recovers its delivery via relayedAlready, but must
		// NOT promote or clear the newer rework's ReworkPending.
		recovered, err := asPane(e, "block:me").SendToLead(ctx, personal, oldReq)
		if err != nil || !recovered.Replayed || recovered.MsgID != oldRes.MsgID {
			t.Fatalf("recover old-op-1 = %+v err=%v, want replay %s", recovered, err, oldRes.MsgID)
		}
		lcAfter, _, err := e.Store.EpicLifecycle("session:epic")
		if err != nil || lcAfter.ReworkPending != 1 || lcAfter.ReworkSeq != 0 || lcAfter.ReworkPendingToken != "newer-rework-token" {
			t.Fatalf("lifecycle after unrelated recovery = (rework=%d pending=%d tok=%q) err=%v, want (0, 1, newer-rework-token)",
				lcAfter.ReworkSeq, lcAfter.ReworkPending, lcAfter.ReworkPendingToken, err)
		}
		// Unrelated abort also leaves newer-rework-token untouched; matching abort clears it.
		if err := e.settleRework(ctx, "session:epic", oldDelivery, false); err != nil {
			t.Fatal(err)
		}
		lcAfter, _, _ = e.Store.EpicLifecycle("session:epic")
		if lcAfter.ReworkPending != 1 || lcAfter.ReworkPendingToken != "newer-rework-token" {
			t.Fatalf("unrelated abort altered newer pending fence: %+v", lcAfter)
		}
		if err := e.settleRework(ctx, "session:epic", "newer-rework-token", false); err != nil {
			t.Fatal(err)
		}
		lcAfter, _, _ = e.Store.EpicLifecycle("session:epic")
		if lcAfter.ReworkPending != 0 || lcAfter.ReworkSeq != 0 || lcAfter.ReworkPendingToken != "" {
			t.Fatalf("matching abort failed to clear pending fence: %+v", lcAfter)
		}
	})
}

// Concurrent rework (SendToLead) and close (CloseEpicFor), and concurrent
// amendment approval (ApproveAmendment) and close, serialize atomically under
// LockEpicLifecycle: at most one succeeds and the loser receives Conflict.
func TestConcurrentReworkAndCloseAreAtomic(t *testing.T) {
	ctx := context.Background()

	t.Run("rework vs close", func(t *testing.T) {
		for iter := range 12 {
			e, personal, lead, closer := handBackWorld(t)
			if _, _, err := recordPinned(e, lead, HandBackRequest{Body: "Done."}); err != nil {
				t.Fatal(err)
			}
			var wg sync.WaitGroup
			start := make(chan struct{})
			var sendErr, closeErr error
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				_, sendErr = asPane(e, "block:me").SendToLead(ctx, personal, HubSendRequest{Session: "session:epic", Body: "rework please", OpID: "rw-race"})
			}()
			go func() {
				defer wg.Done()
				<-start
				_, closeErr = closeEpic(e, closer, CloseRequest{Session: "session:epic", Asked: "close it", Force: true, HandBack: 1})
			}()
			close(start)
			wg.Wait()

			if sendErr == nil && closeErr == nil {
				t.Fatalf("iter %d: BOTH rework and close succeeded", iter)
			}
			if sendErr != nil && closeErr != nil {
				t.Fatalf("iter %d: BOTH failed: send=%v close=%v", iter, sendErr, closeErr)
			}
			if sendErr == nil {
				if !isCode(closeErr, fault.Conflict) || reasonOf(closeErr) != "hand_back_reworked" {
					t.Fatalf("iter %d: rework won, but close error = %v, want Conflict(hand_back_reworked)", iter, closeErr)
				}
			} else {
				// Close won: SendToLead may fail with epic_closed, not_linked, or no_live_lead.
				if !isCode(sendErr, fault.Conflict) && !isCode(sendErr, fault.PermissionDenied) && !isCode(sendErr, fault.FailedPrecondition) && !errors.Is(sendErr, ErrRefused) {
					t.Fatalf("iter %d: close won, unexpected send error = %v", iter, sendErr)
				}
			}
		}
	})

	t.Run("amend approve vs close", func(t *testing.T) {
		for iter := range 12 {
			e, personal, lead, closer := handBackWorld(t)
			if _, _, err := recordPinned(e, lead, HandBackRequest{Body: "Done."}); err != nil {
				t.Fatal(err)
			}
			prop, err := asPane(e, "block:me").ProposeAmendment(ctx, personal, AmendRequest{Session: "session:epic", Asked: "also cover Y", OpID: "am-race"})
			if err != nil {
				t.Fatal(err)
			}
			var wg sync.WaitGroup
			start := make(chan struct{})
			var approveErr, closeErr error
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				_, approveErr = asPane(e, "block:me").ApproveAmendment(ctx, personal, ApproveRequest{AmID: prop.AmID, ExpectedSHA256: prop.ProposalSHA256, Asked: "approve"})
			}()
			go func() {
				defer wg.Done()
				<-start
				_, closeErr = closeEpic(e, closer, CloseRequest{Session: "session:epic", Asked: "close it", Force: true, HandBack: 1})
			}()
			close(start)
			wg.Wait()

			if approveErr == nil && closeErr == nil {
				t.Fatalf("iter %d: BOTH approve and close succeeded", iter)
			}
			if approveErr != nil && closeErr != nil {
				t.Fatalf("iter %d: BOTH failed: approve=%v close=%v", iter, approveErr, closeErr)
			}
			if approveErr == nil {
				if !isCode(closeErr, fault.Conflict) || reasonOf(closeErr) != "stale_hand_back" {
					t.Fatalf("iter %d: approve won, but close error = %v, want Conflict(stale_hand_back)", iter, closeErr)
				}
			} else {
				if !isCode(approveErr, fault.Conflict) && !errors.Is(approveErr, ErrRefused) {
					t.Fatalf("iter %d: close won, unexpected approve error = %v", iter, approveErr)
				}
			}
		}
	})
}
