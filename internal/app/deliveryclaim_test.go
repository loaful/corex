package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// deliveryClaimWorld is an Epic of a Hub with a grant at r1 and its lead's
// hand-back recorded, the Hub's personal agent in block:me as the seat that
// claims the delivery, and the user's own shell.
func deliveryClaimWorld(t *testing.T) (Env, func(string) string, store.HandBack) {
	t.Helper()
	e, personal, lead, _ := handBackWorld(t)
	hb, _, err := recordPinned(e, lead, HandBackRequest{Body: "## Review queue\n- S1 merged\n"})
	if err != nil || hb.Seq != 1 {
		t.Fatalf("the hand-back: %+v %v", hb, err)
	}
	return e, personal, hb
}

func claimDelivery(e Env, getenv func(string) string, r DeliveryClaimRequest) (DeliveryClaimResult, error) {
	if r.Session == "" {
		r.Session = "session:epic"
	}
	return asPane(e, "block:me").DeliveryClaim(context.Background(), getenv, r)
}

func epochPtr(n int64) *int64 { return &n }

// deliveryOf is the Epic's delivery record as it stands.
func deliveryOf(t *testing.T, e Env) *store.DeliveryPublication {
	t.Helper()
	return deliveryOfEpic(t, e, "session:epic")
}

// deliveryOfEpic is session's delivery record as it stands.
func deliveryOfEpic(t *testing.T, e Env, session string) *store.DeliveryPublication {
	t.Helper()
	st, ok, err := e.Store.EpicStateOf(session)
	if err != nil || !ok {
		t.Fatalf("the Epic's state: %v %v", ok, err)
	}
	return st.Delivery
}

// appendOccurrence appends an open owner_then_human occurrence whose ceiling
// is at.
func appendOccurrence(t *testing.T, e Env, id string, at time.Time) {
	t.Helper()
	if _, err := e.Store.CommitEpicState(context.Background(), "session:epic", e.Now().UTC(), func(st *store.EpicState) error {
		ceiling := at
		st.Interventions = append(st.Interventions, store.Intervention{
			ID: id, Kind: store.InterventionStandstill, Severity: store.SeverityWarning, Status: store.InterventionOpen,
			Audience: store.InterventionAudience{Tier: store.TierOwnerThenHuman, EscalateAt: &ceiling},
			Subject:  id, OpenedAt: e.Now().UTC(),
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// sweepEpic runs the Hub's sweep over the Epic's occurrences at at.
func sweepEpic(t *testing.T, e Env, at time.Time) {
	t.Helper()
	lc, _, err := e.Store.EpicLifecycle("session:epic")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.escalateDueInterventions(context.Background(), lc.Hub, at); err != nil {
		t.Fatal(err)
	}
}

// A Control-Plane seat claims the delivery of the Epic's verified hand-back:
// the claim names the hand-back, the grant head it was verified against, and
// the work epoch it was taken under, and stands as publication in flight. The
// same request again (same op id) is replayed; a second claim while it stands
// is refused publication_in_flight, naming the claim that holds it.
func TestADeliveryClaimIsTakenAgainstTheVerifiedHandBack(t *testing.T) {
	e, personal, hb := deliveryClaimWorld(t)
	res, err := claimDelivery(e, personal, DeliveryClaimRequest{ExpectedSeq: hb.Seq, ExpectedDigest: hb.Digest, WorkEpoch: epochPtr(0), OpID: "op-1"})
	if err != nil {
		t.Fatal(err)
	}
	if res.State != store.DeliveryHeld || !res.PublicationInFlight || !res.Changed || res.Replayed || res.WorkEpoch != 0 || res.HandBackSeq != 1 || res.HandBackDigest != hb.Digest || res.GrantRevision != 1 || res.Seat != core.PaneSeat("claude-01") {
		t.Fatalf("the claim: %+v", res)
	}
	d := deliveryOf(t, e)
	if d == nil || d.ClaimState != store.DeliveryHeld || !d.PubInFlight || d.Attempt != store.AttemptNone || d.Seat != string(core.PaneSeat("claude-01")) ||
		d.Claim != (store.DeliveryKey{Revision: 1, Seq: hb.Seq, Digest: hb.Digest, Epoch: 0}) {
		t.Fatalf("the claim kept: %+v", d)
	}
	again, err := claimDelivery(e, personal, DeliveryClaimRequest{ExpectedSeq: hb.Seq, ExpectedDigest: hb.Digest, WorkEpoch: epochPtr(0), OpID: "op-1"})
	if err != nil || !again.Replayed || again.Changed || again.State != store.DeliveryHeld {
		t.Fatalf("the same claim again: %+v %v", again, err)
	}
	if _, err := claimDelivery(e, personal, DeliveryClaimRequest{ExpectedSeq: hb.Seq, ExpectedDigest: hb.Digest, WorkEpoch: epochPtr(0), OpID: "op-2"}); codeOf(err) != fault.Conflict || reasonOf(err) != "publication_in_flight" {
		t.Fatalf("a second claim while the first stands: %v", err)
	}
	// The user's own shell is a seat too: the mutex holds against its claim.
	if _, err := fromUser(e).DeliveryClaim(context.Background(), userEnv, DeliveryClaimRequest{Session: "session:epic", ExpectedSeq: hb.Seq, ExpectedDigest: hb.Digest, OpID: "op-user"}); codeOf(err) != fault.Conflict || reasonOf(err) != "publication_in_flight" {
		t.Fatalf("the user's claim while a seat's stands: %v", err)
	}
}

// The hand-back a claim names is the published one, and it must have been
// verified against the grant's head: a hand-back a revision left below the
// head is refused stale_hand_back, and the same report handed back under the
// head is a new hand-back the claim takes. A pin that names another hand-back
// than the published one is hand_back_mismatch.
func TestADeliveryClaimIsRefusedOnAHandBackBelowTheHead(t *testing.T) {
	e, personal, hb := deliveryClaimWorld(t)
	if _, err := claimDelivery(e, personal, DeliveryClaimRequest{ExpectedSeq: 2, ExpectedDigest: hb.Digest, WorkEpoch: epochPtr(0), OpID: "op-0"}); codeOf(err) != fault.Conflict || reasonOf(err) != "hand_back_mismatch" {
		t.Fatalf("a claim on another hand-back than the published one: %v", err)
	}
	p, err := asPane(e, "block:me").ProposeAmendment(context.Background(), personal, AmendRequest{Session: "session:epic", Asked: "also cover logout", OpID: "am-op-1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := asPane(e, "block:me").ApproveAmendment(context.Background(), personal, ApproveRequest{AmID: p.AmID, ExpectedSHA256: p.ProposalSHA256, Asked: "批准"}); err != nil {
		t.Fatal(err)
	}
	_, err = claimDelivery(e, personal, DeliveryClaimRequest{ExpectedSeq: hb.Seq, ExpectedDigest: hb.Digest, WorkEpoch: epochPtr(0), OpID: "op-1"})
	if codeOf(err) != fault.Conflict || reasonOf(err) != "stale_hand_back" {
		t.Fatalf("a claim on a hand-back below the grant head: %v", err)
	}
	lead := Location{Block: "block:o"}
	next, _, err := recordPinned(e, lead, HandBackRequest{Body: "## Review queue\n- S1 merged\n- logout covered\n", GrantRevision: 2})
	if err != nil || next.Seq != 2 {
		t.Fatalf("the hand-back under r2: %+v %v", next, err)
	}
	res, err := claimDelivery(e, personal, DeliveryClaimRequest{ExpectedSeq: next.Seq, ExpectedDigest: next.Digest, WorkEpoch: epochPtr(0), OpID: "op-1"})
	if err != nil || res.State != store.DeliveryHeld || res.GrantRevision != 2 || res.HandBackSeq != 2 {
		t.Fatalf("the claim on the hand-back under the head: %+v %v", res, err)
	}
}

// A closed Epic, and one whose close has begun, are refused before the
// hand-back is judged at all: the refusal is epic_closed or epic_closing,
// never a word about the pin the caller named.
func TestADeliveryClaimOfAClosedOrClosingEpicIsRefusedFirst(t *testing.T) {
	e, personal, hb := deliveryClaimWorld(t)
	if _, err := claimDelivery(e, personal, DeliveryClaimRequest{ExpectedSeq: 9, ExpectedDigest: "nope", WorkEpoch: epochPtr(0), OpID: "op-1"}); codeOf(err) != fault.Conflict || reasonOf(err) != "hand_back_mismatch" {
		t.Fatalf("a claim of an open Epic on a pin that is not the published one: %v", err)
	}
	if err := e.Store.MarkClosing("session:epic", store.Closing{At: e.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := claimDelivery(e, personal, DeliveryClaimRequest{ExpectedSeq: 9, ExpectedDigest: "nope", WorkEpoch: epochPtr(0), OpID: "op-2"}); codeOf(err) != fault.Conflict || reasonOf(err) != "epic_closing" {
		t.Fatalf("a claim of a closing Epic: %v", err)
	}
	lc, _, err := e.Store.EpicLifecycle("session:epic")
	if err != nil {
		t.Fatal(err)
	}
	lc.State = store.EpicClosed
	if err := e.Store.PutEpicLifecycle(lc); err != nil {
		t.Fatal(err)
	}
	if _, err := claimDelivery(e, personal, DeliveryClaimRequest{ExpectedSeq: hb.Seq, ExpectedDigest: hb.Digest, WorkEpoch: epochPtr(0), OpID: "op-3"}); codeOf(err) != fault.Conflict || reasonOf(err) != "epic_closed" {
		t.Fatalf("a claim of a closed Epic: %v", err)
	}
	if _, err := claimDelivery(e, personal, DeliveryClaimRequest{Session: "session:nowhere", ExpectedSeq: 1, WorkEpoch: epochPtr(0)}); codeOf(err) != fault.NotFound || reasonOf(err) != "no_epic" {
		t.Fatalf("a claim of a session no Epic is: %v", err)
	}
}

// An automated seat names the work epoch it claims under: the Epic's as it
// stands, advanced by every escalation of any of its occurrences. A claim
// with no epoch is work_epoch_required, one naming an epoch an escalation
// since advanced is stale_work_epoch, and the user's own shell may omit it.
func TestADeliveryClaimNamesTheWorkEpochAnEscalationAdvanced(t *testing.T) {
	e, personal, hb := deliveryClaimWorld(t)
	ctx := context.Background()
	at := e.Now().UTC()
	if _, err := e.Store.CommitEpicState(ctx, "session:epic", at, func(st *store.EpicState) error {
		st.Interventions = append(st.Interventions, store.Intervention{ID: "standstill:x:1", Kind: store.InterventionStandstill, Status: store.InterventionOpen, WorkEpoch: 1})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := claimDelivery(e, personal, DeliveryClaimRequest{ExpectedSeq: hb.Seq, ExpectedDigest: hb.Digest, WorkEpoch: epochPtr(0), OpID: "op-1"}); codeOf(err) != fault.Conflict || reasonOf(err) != "stale_work_epoch" {
		t.Fatalf("a claim naming the epoch before the escalation: %v", err)
	}
	if _, err := claimDelivery(e, personal, DeliveryClaimRequest{ExpectedSeq: hb.Seq, ExpectedDigest: hb.Digest, OpID: "op-2"}); codeOf(err) != fault.Conflict || reasonOf(err) != "work_epoch_required" {
		t.Fatalf("a seat's claim naming no epoch: %v", err)
	}
	res, err := fromUser(e).DeliveryClaim(ctx, userEnv, DeliveryClaimRequest{Session: "session:epic", ExpectedSeq: hb.Seq, ExpectedDigest: hb.Digest, OpID: "op-3"})
	if err != nil || res.State != store.DeliveryHeld || res.WorkEpoch != 1 {
		t.Fatalf("the user's claim naming no epoch: %+v %v", res, err)
	}
}

// The Epic's work epoch is one monotonic token, advanced in the same commit
// as each escalation: two escalations of two occurrences move it twice, so a
// worker holding the epoch before the second one cannot claim the delivery.
func TestTheEpicWorkEpochAdvancesOnEveryEscalation(t *testing.T) {
	e, personal, hb := deliveryClaimWorld(t)
	at := e.Now().UTC()
	appendOccurrence(t, e, "standstill:a", at.Add(time.Minute))
	appendOccurrence(t, e, "standstill:b", at.Add(2*time.Minute))
	sweepEpic(t, e, at.Add(90*time.Second))
	st, _, err := e.Store.EpicStateOf("session:epic")
	if err != nil || epicWorkEpoch(st) != 1 || st.WorkEpoch != 1 {
		t.Fatalf("the Epic's epoch after the first escalation: %d %d %v", epicWorkEpoch(st), st.WorkEpoch, err)
	}
	if v, err := e.EpicStateOf("session:epic"); err != nil || v.WorkEpoch != 1 {
		t.Fatalf("the projection's work_epoch: %d %v", v.WorkEpoch, err)
	}
	sweepEpic(t, e, at.Add(3*time.Minute))
	st, _, err = e.Store.EpicStateOf("session:epic")
	if err != nil || epicWorkEpoch(st) != 2 || st.WorkEpoch != 2 {
		t.Fatalf("the Epic's epoch after the second escalation: %d %d %v", epicWorkEpoch(st), st.WorkEpoch, err)
	}
	if _, err := claimDelivery(e, personal, DeliveryClaimRequest{ExpectedSeq: hb.Seq, ExpectedDigest: hb.Digest, WorkEpoch: epochPtr(1), OpID: "op-1"}); codeOf(err) != fault.Conflict || reasonOf(err) != "stale_work_epoch" {
		t.Fatalf("a claim holding the epoch before the second escalation: %v", err)
	}
	res, err := claimDelivery(e, personal, DeliveryClaimRequest{ExpectedSeq: hb.Seq, ExpectedDigest: hb.Digest, WorkEpoch: epochPtr(2), OpID: "op-2"})
	if err != nil || res.State != store.DeliveryHeld || res.WorkEpoch != 2 {
		t.Fatalf("a claim at the Epic's epoch: %+v %v", res, err)
	}
}

// A claim stands for the hand-back, grant head, and owner it was taken
// against: a new hand-back, an amendment, or a takeover of the Epic voids it
// in the commit of the event, so the delivery is claimed again by the seat
// that lands the new one.
func TestADeliveryClaimStandsForTheHandBackGrantAndOwner(t *testing.T) {
	e, personal, hb := deliveryClaimWorld(t)
	ctx := context.Background()
	if _, err := claimDelivery(e, personal, DeliveryClaimRequest{ExpectedSeq: hb.Seq, ExpectedDigest: hb.Digest, WorkEpoch: epochPtr(0), OpID: "op-1"}); err != nil {
		t.Fatal(err)
	}
	// The Epic changes hands: the claim named the owner before it.
	lc, _, err := e.Store.EpicLifecycle("session:epic")
	if err != nil {
		t.Fatal(err)
	}
	lc.Seat = core.ChannelSeat("notes")
	if err := e.Store.PutEpicLifecycle(lc); err != nil {
		t.Fatal(err)
	}
	if err := e.projectLifecycle(ctx, "session:epic", e.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if d := deliveryOf(t, e); d == nil || d.ClaimState != store.DeliveryVoided || d.PubInFlight {
		t.Fatalf("the claim after the Epic changed hands: %+v", d)
	}
	res, err := claimDelivery(e, personal, DeliveryClaimRequest{ExpectedSeq: hb.Seq, ExpectedDigest: hb.Digest, WorkEpoch: epochPtr(0), OpID: "op-2"})
	if err != nil || !res.Changed || res.Replayed {
		t.Fatalf("a claim after the Epic changed hands: %+v %v", res, err)
	}
	// A new hand-back: the claim named the one before it.
	next, _, err := recordPinned(e, Location{Block: "block:o"}, HandBackRequest{Body: "## Review queue\n- S2 merged\n"})
	if err != nil || next.Seq != 2 {
		t.Fatalf("the new hand-back: %+v %v", next, err)
	}
	if d := deliveryOf(t, e); d == nil || d.ClaimState != store.DeliveryVoided || d.PubInFlight {
		t.Fatalf("the claim after a new hand-back: %+v", d)
	}
	res, err = claimDelivery(e, personal, DeliveryClaimRequest{ExpectedSeq: next.Seq, ExpectedDigest: next.Digest, WorkEpoch: epochPtr(0), OpID: "op-3"})
	if err != nil || !res.Changed || res.HandBackSeq != 2 {
		t.Fatalf("a claim on the new hand-back: %+v %v", res, err)
	}
	if d := deliveryOf(t, e); d == nil || d.ClaimState != store.DeliveryHeld || d.Claim.Seq != 2 || d.Seat != string(core.PaneSeat("claude-01")) {
		t.Fatalf("the claim kept: %+v", d)
	}
}

// An amendment voids the delivery claim: a held claim names the grant head
// it was taken at, and the head moved.
func TestAnAmendmentVoidsTheDeliveryClaim(t *testing.T) {
	e, personal, hb := deliveryClaimWorld(t)
	ctx := context.Background()
	if _, err := claimDelivery(e, personal, DeliveryClaimRequest{ExpectedSeq: hb.Seq, ExpectedDigest: hb.Digest, WorkEpoch: epochPtr(0), OpID: "op-1"}); err != nil {
		t.Fatal(err)
	}
	p, err := asPane(e, "block:me").ProposeAmendment(ctx, personal, AmendRequest{Session: "session:epic", Asked: "also cover logout", OpID: "am-op-1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := asPane(e, "block:me").ApproveAmendment(ctx, personal, ApproveRequest{AmID: p.AmID, ExpectedSHA256: p.ProposalSHA256, Asked: "批准"}); err != nil {
		t.Fatal(err)
	}
	if d := deliveryOf(t, e); d == nil || d.ClaimState != store.DeliveryVoided || d.PubInFlight {
		t.Fatalf("the claim after the amendment: %+v", d)
	}
}

// A seat of one Hub claims no delivery of another Hub's Epic: the personal
// agent of a Hub speaks for its own Hub's Epics, and an Epic of no Hub is no
// seat's to claim.
func TestADeliveryClaimIsOfTheSeatsOwnHub(t *testing.T) {
	e, personal, hb := deliveryClaimWorld(t)
	other := physical(t, t.TempDir())
	if _, err := claimDelivery(e, personal, DeliveryClaimRequest{Hub: other, ExpectedSeq: hb.Seq, ExpectedDigest: hb.Digest, WorkEpoch: epochPtr(0), OpID: "op-1"}); codeOf(err) != fault.PermissionDenied || reasonOf(err) != "refused" {
		t.Fatalf("a seat naming another Hub: %v", err)
	}
	lc, _, err := e.Store.EpicLifecycle("session:epic")
	if err != nil {
		t.Fatal(err)
	}
	lc.Hub = ""
	if err := e.Store.PutEpicLifecycle(lc); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.PutLink(core.Link{Personal: core.SessionKey{Server: fakeServer, SessionID: "session:me"}, Epic: core.SessionKey{Server: fakeServer, SessionID: "session:epic"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := claimDelivery(e, personal, DeliveryClaimRequest{ExpectedSeq: hb.Seq, ExpectedDigest: hb.Digest, WorkEpoch: epochPtr(0), OpID: "op-2"}); err == nil {
		t.Fatal("a seat claimed the delivery of an Epic of no Hub")
	}
}

// deliveryBegin, deliveryDispatch, deliveryObserve, and deliveryReconcile
// drive the publication of the held claim as the publishing adapter does: the
// intent names the claim it is taken under (claim_mismatch for another), and
// the fence and the outcome name the attempt the intent minted.
func deliveryBegin(t *testing.T, e Env, getenv func(string) string, opID string) DeliveryPublicationResult {
	t.Helper()
	res, err := asPane(e, "block:me").DeliveryBegin(context.Background(), getenv, DeliveryBeginRequest{Session: "session:epic", ClaimID: deliveryOf(t, e).ClaimID, OpID: opID})
	if err != nil {
		t.Fatalf("the publication intent: %v", err)
	}
	return res
}

func deliveryDispatch(t *testing.T, e Env, getenv func(string) string, attemptID string) (DeliveryPublicationResult, error) {
	t.Helper()
	return asPane(e, "block:me").DeliveryDispatch(context.Background(), getenv, DeliveryDispatchRequest{Session: "session:epic", AttemptID: attemptID, OpID: "op-dispatch"})
}

func deliveryObserve(t *testing.T, e Env, getenv func(string) string, attemptID, outcome string) (DeliveryPublicationResult, error) {
	t.Helper()
	return asPane(e, "block:me").DeliveryObserve(context.Background(), getenv, DeliveryObserveRequest{Session: "session:epic", AttemptID: attemptID, Outcome: outcome, OpID: "op-1"})
}

func deliveryReconcile(t *testing.T, e Env, getenv func(string) string) (DeliveryPublicationResult, error) {
	t.Helper()
	return asPane(e, "block:me").DeliveryReconcile(context.Background(), getenv, DeliveryReconcileRequest{Session: "session:epic", OpID: "op-1"})
}

// The durable pre-dispatch intent is revocable: an escalation that voids the
// claim drops it in the same commit, and the reservation clears, so the
// delivery is claimed again at the new epoch.
func TestAPublicationIntentIsDroppedWhenTheClaimIsVoided(t *testing.T) {
	e, personal, hb := deliveryClaimWorld(t)
	at := e.Now().UTC()
	if _, err := claimDelivery(e, personal, DeliveryClaimRequest{ExpectedSeq: hb.Seq, ExpectedDigest: hb.Digest, WorkEpoch: epochPtr(0), OpID: "op-1"}); err != nil {
		t.Fatal(err)
	}
	res := deliveryBegin(t, e, personal, "op-1")
	if !res.Changed || res.Attempt != store.AttemptIntent || !res.InFlight || res.AttemptID == "" {
		t.Fatalf("the intent: %+v", res)
	}
	// A second begin while the intent stands is refused.
	if _, err := asPane(e, "block:me").DeliveryBegin(context.Background(), personal, DeliveryBeginRequest{Session: "session:epic", ClaimID: res.ClaimID, OpID: "op-2"}); codeOf(err) != fault.Conflict || reasonOf(err) != "attempt_in_flight" {
		t.Fatalf("a second intent while one stands: %v", err)
	}
	appendOccurrence(t, e, "standstill:a", at.Add(time.Minute))
	sweepEpic(t, e, at.Add(2*time.Minute))
	d := deliveryOf(t, e)
	if d == nil || d.ClaimState != store.DeliveryVoided || d.Attempt != store.AttemptNone || d.PubInFlight {
		t.Fatalf("the record after the escalation dropped the intent: %+v", d)
	}
	res2, err := claimDelivery(e, personal, DeliveryClaimRequest{ExpectedSeq: hb.Seq, ExpectedDigest: hb.Digest, WorkEpoch: epochPtr(1), OpID: "op-2"})
	if err != nil || res2.State != store.DeliveryHeld || res2.WorkEpoch != 1 {
		t.Fatalf("the claim at the new epoch: %+v %v", res2, err)
	}
}

// A dispatched attempt is never dropped locally: an escalation voids the
// claim and the reservation stays up, no second claim is admitted before the
// remote's authoritative outcome is recorded, and the fence is never
// re-entered. A rejected attempt reconciles the reservation away; the claim
// at the new epoch is then taken.
func TestADispatchedAttemptKeepsTheReservationUntilTheRemoteAnswers(t *testing.T) {
	e, personal, hb := deliveryClaimWorld(t)
	at := e.Now().UTC()
	if _, err := claimDelivery(e, personal, DeliveryClaimRequest{ExpectedSeq: hb.Seq, ExpectedDigest: hb.Digest, WorkEpoch: epochPtr(0), OpID: "op-1"}); err != nil {
		t.Fatal(err)
	}
	// A fence with no intent is refused: the intent comes first.
	if _, err := deliveryDispatch(t, e, personal, ""); codeOf(err) != fault.Conflict || reasonOf(err) != "no_publication_intent" {
		t.Fatalf("the fence with no intent: %v", err)
	}
	begun := deliveryBegin(t, e, personal, "op-1")
	if begun.AttemptID == "" {
		t.Fatalf("the intent minted no attempt token: %+v", begun)
	}
	res, err := deliveryDispatch(t, e, personal, begun.AttemptID)
	if err != nil || res.Attempt != store.AttemptDispatched || res.RemoteOutcome != store.RemotePending || res.AttemptID != begun.AttemptID {
		t.Fatalf("the fence: %+v %v", res, err)
	}
	// One dispatch right per attempt.
	if _, err := deliveryDispatch(t, e, personal, begun.AttemptID); codeOf(err) != fault.Conflict || reasonOf(err) != "publication_unreconciled" {
		t.Fatalf("a second fence: %v", err)
	}
	// The escalation voids the claim and keeps the reservation up.
	appendOccurrence(t, e, "standstill:a", at.Add(time.Minute))
	sweepEpic(t, e, at.Add(2*time.Minute))
	d := deliveryOf(t, e)
	if d == nil || d.ClaimState != store.DeliveryVoided || d.Attempt != store.AttemptDispatched || d.RemoteOutcome != store.RemotePending || !d.PubInFlight {
		t.Fatalf("the record after the escalation: %+v", d)
	}
	// No replacement claim is admitted while the attempt is unresolved.
	if _, err := claimDelivery(e, personal, DeliveryClaimRequest{ExpectedSeq: hb.Seq, ExpectedDigest: hb.Digest, WorkEpoch: epochPtr(1), OpID: "op-2"}); codeOf(err) != fault.Conflict || reasonOf(err) != "publication_unreconciled" {
		t.Fatalf("a claim over an unresolved attempt: %v", err)
	}
	// A local reconcile leaves the dispatched attempt alone.
	rec, err := deliveryReconcile(t, e, personal)
	if err != nil || rec.Changed || rec.Attempt != store.AttemptDispatched || !rec.InFlight {
		t.Fatalf("a reconcile with an attempt dispatched: %+v %v", rec, err)
	}
	// The remote rejects: the attempt is not_landed, the reservation still
	// stands until reconciled, and then the claim at the new epoch is taken.
	obs, err := deliveryObserve(t, e, personal, begun.AttemptID, store.RemoteRejected)
	if err != nil || !obs.Changed || obs.Attempt != store.AttemptNotLanded || obs.RemoteOutcome != "" || !obs.InFlight {
		t.Fatalf("the rejected observation: %+v %v", obs, err)
	}
	rec, err = deliveryReconcile(t, e, personal)
	if err != nil || !rec.Changed || rec.InFlight || rec.Attempt != store.AttemptNotLanded {
		t.Fatalf("the reconcile after the rejection: %+v %v", rec, err)
	}
	if _, err := claimDelivery(e, personal, DeliveryClaimRequest{ExpectedSeq: hb.Seq, ExpectedDigest: hb.Digest, WorkEpoch: epochPtr(1), OpID: "op-2"}); err != nil {
		t.Fatalf("the claim at the new epoch after the reconcile: %v", err)
	}
}

// A landed delivery is recorded durably and never claimed or dispatched again,
// whichever epoch it is presented in: the attempt slot clears and the
// reservation drops, and a claim on the same identity is refused
// delivery_landed.
func TestALandedDeliveryIsNeverClaimedAgain(t *testing.T) {
	e, personal, hb := deliveryClaimWorld(t)
	at := e.Now().UTC()
	if _, err := claimDelivery(e, personal, DeliveryClaimRequest{ExpectedSeq: hb.Seq, ExpectedDigest: hb.Digest, WorkEpoch: epochPtr(0), OpID: "op-1"}); err != nil {
		t.Fatal(err)
	}
	begun := deliveryBegin(t, e, personal, "op-1")
	if _, err := deliveryDispatch(t, e, personal, begun.AttemptID); err != nil {
		t.Fatal(err)
	}
	obs, err := deliveryObserve(t, e, personal, begun.AttemptID, store.RemoteAccepted)
	if err != nil || !obs.Changed || obs.Attempt != store.AttemptLanded || obs.PubOutcome != store.PubOutcomeLanded || obs.State != store.DeliveryDone {
		t.Fatalf("the accepted observation: %+v %v", obs, err)
	}
	d := deliveryOf(t, e)
	if d == nil || d.Landed != (store.DeliveryKey{Revision: 1, Seq: hb.Seq, Digest: hb.Digest}) || d.PubOutcome != store.PubOutcomeLanded || d.ClaimState != store.DeliveryDone {
		t.Fatalf("the landed record: %+v", d)
	}
	rec, err := deliveryReconcile(t, e, personal)
	if err != nil || !rec.Changed || rec.Attempt != store.AttemptNone || rec.InFlight || rec.Landed.Seq != hb.Seq {
		t.Fatalf("the reconcile of the landed attempt: %+v %v", rec, err)
	}
	// The same identity is never claimed again, in this epoch or a later one.
	if _, err := claimDelivery(e, personal, DeliveryClaimRequest{ExpectedSeq: hb.Seq, ExpectedDigest: hb.Digest, WorkEpoch: epochPtr(0), OpID: "op-2"}); codeOf(err) != fault.Conflict || reasonOf(err) != "delivery_landed" {
		t.Fatalf("a claim on the landed identity: %v", err)
	}
	appendOccurrence(t, e, "standstill:a", at.Add(time.Minute))
	sweepEpic(t, e, at.Add(2*time.Minute))
	if _, err := claimDelivery(e, personal, DeliveryClaimRequest{ExpectedSeq: hb.Seq, ExpectedDigest: hb.Digest, WorkEpoch: epochPtr(1), OpID: "op-3"}); codeOf(err) != fault.Conflict || reasonOf(err) != "delivery_landed" {
		t.Fatalf("a claim on the landed identity at a later epoch: %v", err)
	}
}

// A delivery claim names the hand-back it lands: the pin is required, and an
// Epic closed or closing is still refused before the pin is judged at all.
func TestADeliveryClaimNeedsItsHandBackPin(t *testing.T) {
	e, personal, hb := deliveryClaimWorld(t)
	if _, err := claimDelivery(e, personal, DeliveryClaimRequest{WorkEpoch: epochPtr(0), OpID: "op-1"}); codeOf(err) != fault.InvalidInput || reasonOf(err) != "hand_back_pin_required" {
		t.Fatalf("a claim with no pin: %v", err)
	}
	if _, err := claimDelivery(e, personal, DeliveryClaimRequest{ExpectedDigest: hb.Digest, WorkEpoch: epochPtr(0), OpID: "op-2"}); codeOf(err) != fault.InvalidInput || reasonOf(err) != "hand_back_pin_required" {
		t.Fatalf("a claim with no seq: %v", err)
	}
	if err := e.Store.MarkClosing("session:epic", store.Closing{At: e.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := claimDelivery(e, personal, DeliveryClaimRequest{WorkEpoch: epochPtr(0), OpID: "op-3"}); codeOf(err) != fault.Conflict || reasonOf(err) != "epic_closing" {
		t.Fatalf("a claim with no pin of a closing Epic: %v", err)
	}
}

// contractDeliveryWorld is deliveryClaimWorld with a contract on the grant:
// the grant's contract at goal, its digest as notarized.
func contractDeliveryWorld(t *testing.T) (e Env, personal func(string) string, lead Location, path, text string) {
	t.Helper()
	e, _, _ = closeWorld(t)
	e.Ancestors = func() ([]proc, error) { return []proc{{PID: fakePID + 9001}}, nil }
	hub := physical(t, t.TempDir())
	key := core.NewHubKey(fakeServer, hub)
	putHub(t, e, "session:me", key)
	if err := e.Store.PutLink(core.Link{Hub: key, Personal: core.SessionKey{Server: fakeServer, SessionID: "session:me"}, PreferredPersonal: "claude-01",
		Epic: core.SessionKey{Server: fakeServer, SessionID: "session:epic"}}); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.PutEpicLifecycle(store.EpicLifecycle{SessionID: "session:epic", Server: fakeServer, Hub: key, State: store.EpicOpened}); err != nil {
		t.Fatal(err)
	}
	path = filepath.Join(t.TempDir(), "goal.md")
	text = "GOAL: deliver\nDONE WHEN:\n- `true`\n"
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Store.PutGrant(store.Grant{Asked: "go", RelayedBy: "claude-01", RelayedAt: e.Now(), SessionID: "session:epic",
		Contract: path, ContractSHA256: store.ContractDigest([]byte(text))}); err != nil {
		t.Fatal(err)
	}
	return e, paneEnv("block:me"), Location{Block: "block:o"}, path, text
}

// The grant chain holding is not proof the contract on disk still matches the
// digest its revision notarized: a contract that moved since is the typed
// drift refusal.
func TestADeliveryClaimIsRefusedOnAContractThatMoved(t *testing.T) {
	e, personal, lead, path, text := contractDeliveryWorld(t)
	hb, _, err := recordPinned(e, lead, HandBackRequest{Body: "## Review queue\n- S1 merged\n"})
	if err != nil || hb.Seq != 1 {
		t.Fatalf("the hand-back: %+v %v", hb, err)
	}
	if _, err := claimDelivery(e, personal, DeliveryClaimRequest{ExpectedSeq: hb.Seq, ExpectedDigest: hb.Digest, WorkEpoch: epochPtr(0), OpID: "op-1"}); err != nil {
		t.Fatalf("the claim on the contract as notarized: %v", err)
	}
	if err := os.WriteFile(path, []byte(text+"- more\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A new claim, not the standing one: the standing claim is voided by the
	// new hand-back, and the claim on it is refused on the moved contract.
	next, _, err := recordPinned(e, lead, HandBackRequest{Body: "## Review queue\n- S2 merged\n"})
	if err != nil || next.Seq != 2 {
		t.Fatalf("the new hand-back: %+v %v", next, err)
	}
	if _, err := claimDelivery(e, personal, DeliveryClaimRequest{ExpectedSeq: next.Seq, ExpectedDigest: next.Digest, WorkEpoch: epochPtr(0), OpID: "op-2"}); codeOf(err) != fault.Conflict || reasonOf(err) != "contract_drift" {
		t.Fatalf("a claim on a contract that moved: %v", err)
	}
}

// An Epic that changes hands and comes back to the same seat is not the same
// ownership: the claim the seat took before the transfer names the owner
// revision it stood under, and is voided in the commit of the takeover.
func TestADeliveryClaimIsVoidedWhenTheEpicChangesHandsAndComesBack(t *testing.T) {
	e, key, hub, _ := channelSeatWorld(t)
	ctx := context.Background()
	handBackNow(t, e, "## Review queue\n- S1 merged\n")
	hb, ok, err := e.Store.HandBack(key.SessionID)
	if err != nil || !ok || hb.Seq != 1 {
		t.Fatalf("the hand-back: %+v %v %v", hb, ok, err)
	}
	// The owner seat (claude-09, the pane) claims the delivery.
	claim := func(op string) (DeliveryClaimResult, error) {
		return asPane(e, "block:p").DeliveryClaim(ctx, paneEnv("block:p"), DeliveryClaimRequest{Session: key.SessionID, ExpectedSeq: hb.Seq, ExpectedDigest: hb.Digest, WorkEpoch: epochPtr(0), OpID: op})
	}
	if res, err := claim("op-1"); err != nil || res.Seat != core.PaneSeat("claude-09") {
		t.Fatalf("the owner seat's claim: %+v %v", res, err)
	}
	// The channel seat takes the Epic over: the claim is voided in the same
	// commit as the transfer.
	if _, err := e.TakeEpic(ctx, noEnv, TakeRequest{Hub: hub, Session: key.SessionID, Force: true, Asked: "let notes own it"}); err != nil {
		t.Fatal(err)
	}
	if d := deliveryOfEpic(t, e, key.SessionID); d == nil || d.ClaimState != store.DeliveryVoided || d.PubInFlight {
		t.Fatalf("the claim after the takeover: %+v", d)
	}
	// The pane takes it back: the same seat, and another ownership revision.
	realAnc := e.Ancestors
	e.Ancestors = func() ([]proc, error) { return []proc{{PID: fakePID + 9001}}, nil }
	t.Cleanup(func() { e.Ancestors = realAnc })
	if _, err := takeAs(t, e, "claude-09", TakeRequest{Session: key.SessionID, Force: true, Asked: "the pane again"}); err != nil {
		t.Fatal(err)
	}
	lc, _, err := e.Store.EpicLifecycle(key.SessionID)
	if err != nil || lc.OwnerRev != 2 {
		t.Fatalf("the ownership revisions: %d %v", lc.OwnerRev, err)
	}
	if d := deliveryOfEpic(t, e, key.SessionID); d == nil || d.ClaimState != store.DeliveryVoided || d.OwnerRev == 2 {
		t.Fatalf("the claim after the Epic came back to the same seat: %+v", d)
	}
	res, err := claim("op-1")
	if err != nil || !res.Changed || res.Replayed {
		t.Fatalf("the same op id after the takeover: %+v %v", res, err)
	}
	if d := deliveryOfEpic(t, e, key.SessionID); d == nil || d.OwnerRev != 2 || d.ClaimState != store.DeliveryHeld {
		t.Fatalf("the claim at the new ownership revision: %+v", d)
	}
}

// A channel seat's claim is taken at its endpoint's binding, and a claim
// whose claimant's binding closed is void: the delivery is claimed again by
// another seat.
func TestAChannelSeatsClaimIsVoidWhenItsBindingClosed(t *testing.T) {
	e, personal, hb := deliveryClaimWorld(t)
	ctx := context.Background()
	lc, _, err := e.Store.EpicLifecycle("session:epic")
	if err != nil {
		t.Fatal(err)
	}
	hub := lc.Hub.Dir()
	real := startTimeOf
	startTimeOf = func(pid int) (int64, error) { return int64(pid) * 10, nil }
	t.Cleanup(func() { startTimeOf = real })
	if _, err := e.RegisterEndpoint(ctx, EndpointRequest{ID: "notes", Hub: hub}); err != nil {
		t.Fatal(err)
	}
	opened, err := e.OpenEndpoint(ctx, EndpointRequest{ID: "notes", Hub: hub, PID: channelPID})
	if err != nil {
		t.Fatal(err)
	}
	realAnc := e.Ancestors
	e.Ancestors = func() ([]proc, error) { return []proc{{PID: channelPID, Name: "notes"}}, nil }
	res, err := e.DeliveryClaim(ctx, noEnv, DeliveryClaimRequest{Session: "session:epic", ExpectedSeq: hb.Seq, ExpectedDigest: hb.Digest, WorkEpoch: epochPtr(0), OpID: "op-1"})
	if err != nil || res.Seat != core.ChannelSeat("notes") {
		t.Fatalf("the channel seat's claim: %+v %v", res, err)
	}
	d := deliveryOf(t, e)
	if d == nil || d.Seat != string(core.ChannelSeat("notes")) || d.Generation != opened.Endpoint.Generation || d.Hub != hub {
		t.Fatalf("the binding the claim was taken at: %+v", d)
	}
	// The endpoint closes: the claim it held stands for nothing, and the
	// pane's claim is taken.
	if _, err := e.CloseEndpoint(ctx, EndpointRequest{ID: "notes", Hub: hub}); err != nil {
		t.Fatal(err)
	}
	e.Ancestors = realAnc
	res2, err := claimDelivery(e, personal, DeliveryClaimRequest{ExpectedSeq: hb.Seq, ExpectedDigest: hb.Digest, WorkEpoch: epochPtr(0), OpID: "op-2"})
	if err != nil || !res2.Changed || res2.Seat != core.PaneSeat("claude-01") {
		t.Fatalf("the pane's claim after the endpoint closed: %+v %v", res2, err)
	}
}

// A replay is the claimant's own: another authorized seat submitting the same
// op id gets the in-flight response, never the first seat's claim.
func TestAReplayIsTheClaimantsOwn(t *testing.T) {
	e, personal, hb := deliveryClaimWorld(t)
	ctx := context.Background()
	if _, err := claimDelivery(e, personal, DeliveryClaimRequest{ExpectedSeq: hb.Seq, ExpectedDigest: hb.Digest, WorkEpoch: epochPtr(0), OpID: "op-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := fromUser(e).DeliveryClaim(ctx, userEnv, DeliveryClaimRequest{Session: "session:epic", ExpectedSeq: hb.Seq, ExpectedDigest: hb.Digest, WorkEpoch: epochPtr(0), OpID: "op-1"}); codeOf(err) != fault.Conflict || reasonOf(err) != "publication_in_flight" {
		t.Fatalf("another seat replaying the claimant's op id: %v", err)
	}
}

// A receipt is recorded for the attempt its dispatch fenced alone: an attempt
// that was rejected and reconciled is another attempt's history, and a late
// receipt of it neither settles a later attempt nor fences it. A retry of the
// same delivery key and the same op id is a new attempt with its own token.
func TestAReceiptSettlesOnlyItsOwnAttempt(t *testing.T) {
	e, personal, hb := deliveryClaimWorld(t)
	if _, err := claimDelivery(e, personal, DeliveryClaimRequest{ExpectedSeq: hb.Seq, ExpectedDigest: hb.Digest, WorkEpoch: epochPtr(0), OpID: "op-1"}); err != nil {
		t.Fatal(err)
	}
	a := deliveryBegin(t, e, personal, "op-1")
	if _, err := deliveryDispatch(t, e, personal, a.AttemptID); err != nil {
		t.Fatal(err)
	}
	if obs, err := deliveryObserve(t, e, personal, a.AttemptID, store.RemoteRejected); err != nil || obs.Attempt != store.AttemptNotLanded {
		t.Fatalf("the rejection of the first attempt: %+v %v", obs, err)
	}
	// The claim still stands, so the reservation does too: the rejected
	// attempt is history, and the claim may write another intent.
	if rec, err := deliveryReconcile(t, e, personal); err != nil || rec.Changed || rec.Attempt != store.AttemptNotLanded || !rec.InFlight {
		t.Fatalf("the reconcile after the rejection: %+v %v", rec, err)
	}
	// The same delivery key and the same op id again: another attempt, with
	// its own token.
	b := deliveryBegin(t, e, personal, "op-1")
	if b.AttemptID == "" || b.AttemptID == a.AttemptID || b.Replayed {
		t.Fatalf("the retry's attempt: %+v (the first was %q)", b, a.AttemptID)
	}
	if _, err := deliveryDispatch(t, e, personal, b.AttemptID); err != nil {
		t.Fatal(err)
	}
	// A late receipt of the first attempt is refused, and the second attempt
	// is left dispatched with its outcome unknown.
	for _, outcome := range []string{store.RemoteRejected, store.RemoteAccepted} {
		if _, err := deliveryObserve(t, e, personal, a.AttemptID, outcome); codeOf(err) != fault.Conflict || reasonOf(err) != "attempt_mismatch" {
			t.Fatalf("a receipt of the earlier attempt (%s): %v", outcome, err)
		}
	}
	d := deliveryOf(t, e)
	if d == nil || d.Attempt != store.AttemptDispatched || d.AttemptID != b.AttemptID || d.RemoteOutcome != store.RemotePending {
		t.Fatalf("the record after the stale receipt: %+v", d)
	}
	// The earlier attempt's dispatch fence does not reach the second attempt
	// either.
	if _, err := deliveryDispatch(t, e, personal, a.AttemptID); codeOf(err) != fault.Conflict || reasonOf(err) != "attempt_mismatch" {
		t.Fatalf("a delayed fence of the earlier attempt: %v", err)
	}
	// The second attempt's own receipt settles it.
	if obs, err := deliveryObserve(t, e, personal, b.AttemptID, store.RemoteRejected); err != nil || !obs.Changed || obs.Attempt != store.AttemptNotLanded {
		t.Fatalf("the second attempt's own rejection: %+v %v", obs, err)
	}
}

// The fence is the caller's own claim and attempt, compared inside the state
// commit: an intent written under an earlier claim is no intent of the claim
// that stands now, and a delayed dispatch of it neither succeeds nor consumes
// the current claim's fence.
func TestADelayedDispatchFencesOnlyTheAttemptItNames(t *testing.T) {
	e, personal, hb := deliveryClaimWorld(t)
	at := e.Now().UTC()
	if _, err := claimDelivery(e, personal, DeliveryClaimRequest{ExpectedSeq: hb.Seq, ExpectedDigest: hb.Digest, WorkEpoch: epochPtr(0), OpID: "op-1"}); err != nil {
		t.Fatal(err)
	}
	old := deliveryBegin(t, e, personal, "op-1")
	// An escalation voids the claim and drops the undispatched intent.
	appendOccurrence(t, e, "standstill:a", at.Add(time.Minute))
	sweepEpic(t, e, at.Add(2*time.Minute))
	if d := deliveryOf(t, e); d == nil || d.ClaimState != store.DeliveryVoided || d.Attempt != store.AttemptNone || d.PubInFlight {
		t.Fatalf("the record after the escalation: %+v", d)
	}
	if _, err := claimDelivery(e, personal, DeliveryClaimRequest{ExpectedSeq: hb.Seq, ExpectedDigest: hb.Digest, WorkEpoch: epochPtr(1), OpID: "op-2"}); err != nil {
		t.Fatal(err)
	}
	next := deliveryBegin(t, e, personal, "op-2")
	if next.AttemptID == "" || next.AttemptID == old.AttemptID {
		t.Fatalf("the replacement intent: %+v (the old attempt was %q)", next, old.AttemptID)
	}
	// A fence that names no attempt is no fence of the intent that stands.
	if _, err := deliveryDispatch(t, e, personal, ""); codeOf(err) != fault.Conflict || reasonOf(err) != "attempt_mismatch" {
		t.Fatalf("a fence naming no attempt: %v", err)
	}
	// The delayed dispatch of the earlier attempt is refused and the current
	// claim's intent is left where it stands.
	if _, err := deliveryDispatch(t, e, personal, old.AttemptID); codeOf(err) != fault.Conflict || reasonOf(err) != "attempt_mismatch" {
		t.Fatalf("the delayed fence of the earlier attempt: %v", err)
	}
	if d := deliveryOf(t, e); d == nil || d.Attempt != store.AttemptIntent || d.AttemptID != next.AttemptID || d.RemoteOutcome != "" {
		t.Fatalf("the record after the delayed fence: %+v", d)
	}
	res, err := deliveryDispatch(t, e, personal, next.AttemptID)
	if err != nil || res.Attempt != store.AttemptDispatched || res.AttemptID != next.AttemptID {
		t.Fatalf("the fence of the attempt the caller named: %+v %v", res, err)
	}
}

// The claimant's binding stands at the intent and at the fence, and the
// caller must be that claimant: a live seat that is not the claim's claimant
// writes neither, and once the claimant's binding closed the claim is void in
// that same commit (claimant_gone) — its undispatched intent fences nothing
// for anyone.
func TestAClaimantsClosedBindingFencesNothing(t *testing.T) {
	e, personal, hb := deliveryClaimWorld(t)
	ctx := context.Background()
	lc, _, err := e.Store.EpicLifecycle("session:epic")
	if err != nil {
		t.Fatal(err)
	}
	hub := lc.Hub.Dir()
	real := startTimeOf
	startTimeOf = func(pid int) (int64, error) { return int64(pid) * 10, nil }
	t.Cleanup(func() { startTimeOf = real })
	if _, err := e.RegisterEndpoint(ctx, EndpointRequest{ID: "notes", Hub: hub}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.OpenEndpoint(ctx, EndpointRequest{ID: "notes", Hub: hub, PID: channelPID}); err != nil {
		t.Fatal(err)
	}
	realAnc := e.Ancestors
	e.Ancestors = func() ([]proc, error) { return []proc{{PID: channelPID, Name: "notes"}}, nil }
	claim, err := e.DeliveryClaim(ctx, noEnv, DeliveryClaimRequest{Session: "session:epic", ExpectedSeq: hb.Seq, ExpectedDigest: hb.Digest, WorkEpoch: epochPtr(0), OpID: "op-1"})
	if err != nil || claim.Seat != core.ChannelSeat("notes") || claim.ClaimID == "" {
		t.Fatalf("the channel seat's claim: %+v %v", claim, err)
	}
	begun, err := e.DeliveryBegin(ctx, noEnv, DeliveryBeginRequest{Session: "session:epic", ClaimID: claim.ClaimID, OpID: "op-1"})
	if err != nil || begun.AttemptID == "" {
		t.Fatalf("the channel seat's intent: %+v %v", begun, err)
	}
	// A live seat that is not the claimant writes neither the intent nor the
	// fence of the channel's claim.
	if _, err := asPane(e, "block:me").DeliveryBegin(ctx, personal, DeliveryBeginRequest{Session: "session:epic", ClaimID: claim.ClaimID, OpID: "op-9"}); codeOf(err) != fault.Conflict || reasonOf(err) != "claim_not_yours" {
		t.Fatalf("another seat's intent on the channel's claim: %v", err)
	}
	if _, err := asPane(e, "block:me").DeliveryDispatch(ctx, personal, DeliveryDispatchRequest{Session: "session:epic", AttemptID: begun.AttemptID, OpID: "op-9"}); codeOf(err) != fault.Conflict || reasonOf(err) != "claim_not_yours" {
		t.Fatalf("another seat's fence on the channel's attempt: %v", err)
	}
	// The endpoint closes: the claim's binding no longer stands, and the live
	// seat's fence voids the claim and drops its intent in the same commit.
	if _, err := e.CloseEndpoint(ctx, EndpointRequest{ID: "notes", Hub: hub}); err != nil {
		t.Fatal(err)
	}
	e.Ancestors = realAnc
	if _, err := asPane(e, "block:me").DeliveryDispatch(ctx, personal, DeliveryDispatchRequest{Session: "session:epic", AttemptID: begun.AttemptID, OpID: "op-9"}); codeOf(err) != fault.Conflict || reasonOf(err) != "claimant_gone" {
		t.Fatalf("a fence of a claim whose claimant's binding closed: %v", err)
	}
	d := deliveryOf(t, e)
	if d == nil || d.ClaimState != store.DeliveryVoided || d.Attempt != store.AttemptNone || d.PubInFlight || d.AttemptID != "" {
		t.Fatalf("the record after the closed claimant's intent was dropped: %+v", d)
	}
	// The delivery is claimed again on what stands.
	if res, err := claimDelivery(e, personal, DeliveryClaimRequest{ExpectedSeq: hb.Seq, ExpectedDigest: hb.Digest, WorkEpoch: epochPtr(0), OpID: "op-2"}); err != nil || !res.Changed || res.Seat != core.PaneSeat("claude-01") {
		t.Fatalf("the pane's claim after the endpoint closed: %+v %v", res, err)
	}
}

// The intent is the claimant's own and its retry is the claimant's own too:
// the same claim, the same claimant at the same binding, the same op id
// replays that attempt; another seat with the same op id gets
// claim_not_yours, and a claim token that names another claim is
// claim_mismatch.
func TestABeginReplayIsTheClaimantsOwn(t *testing.T) {
	e, personal, hb := deliveryClaimWorld(t)
	ctx := context.Background()
	claim, err := claimDelivery(e, personal, DeliveryClaimRequest{ExpectedSeq: hb.Seq, ExpectedDigest: hb.Digest, WorkEpoch: epochPtr(0), OpID: "op-1"})
	if err != nil {
		t.Fatal(err)
	}
	first := deliveryBegin(t, e, personal, "op-1")
	again := deliveryBegin(t, e, personal, "op-1")
	if !again.Replayed || again.Changed || again.AttemptID != first.AttemptID {
		t.Fatalf("the claimant's own retry: %+v (the first was %+v)", again, first)
	}
	if _, err := asPane(e, "block:me").DeliveryBegin(ctx, personal, DeliveryBeginRequest{Session: "session:epic", ClaimID: "not-this-claim", OpID: "op-3"}); codeOf(err) != fault.Conflict || reasonOf(err) != "claim_mismatch" {
		t.Fatalf("an intent naming another claim: %v", err)
	}
	for _, opID := range []string{"op-1", "op-2"} {
		if _, err := fromUser(e).DeliveryBegin(ctx, userEnv, DeliveryBeginRequest{Session: "session:epic", ClaimID: claim.ClaimID, OpID: opID}); codeOf(err) != fault.Conflict || reasonOf(err) != "claim_not_yours" {
			t.Fatalf("the user's shell writing the pane's intent (%s): %v", opID, err)
		}
	}
	d := deliveryOf(t, e)
	if d == nil || d.Attempt != store.AttemptIntent || d.AttemptID != first.AttemptID || d.AttemptOpID != "op-1" {
		t.Fatalf("the record after another seat's attempts: %+v", d)
	}
}

// A held claim a record from before claim tokens wrote names no claim: it
// stands for nothing, and the delivery is claimed again.
func TestAClaimFromBeforeTokensIsClaimedAgain(t *testing.T) {
	e, personal, hb := deliveryClaimWorld(t)
	first, err := claimDelivery(e, personal, DeliveryClaimRequest{ExpectedSeq: hb.Seq, ExpectedDigest: hb.Digest, WorkEpoch: epochPtr(0), OpID: "op-1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Store.CommitEpicState(context.Background(), "session:epic", e.Now().UTC(), func(st *store.EpicState) error {
		st.Delivery.ClaimID = ""
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	again, err := claimDelivery(e, personal, DeliveryClaimRequest{ExpectedSeq: hb.Seq, ExpectedDigest: hb.Digest, WorkEpoch: epochPtr(0), OpID: "op-2"})
	if err != nil {
		t.Fatalf("the claim over a record from before tokens: %v", err)
	}
	if !again.Changed || again.Replayed || again.ClaimID == "" || again.ClaimID == first.ClaimID {
		t.Fatalf("the claim again: %+v (first %q)", again, first.ClaimID)
	}
}

// A receipt's result is the commit that recorded it, not a later read: a
// retry that begins the next attempt the moment the receipt's commit is done
// leaves the receipt's answer naming the attempt it settled.
func TestAReceiptsAnswerNamesItsOwnAttemptNotTheNextRetry(t *testing.T) {
	e, personal, hb := deliveryClaimWorld(t)
	if _, err := claimDelivery(e, personal, DeliveryClaimRequest{ExpectedSeq: hb.Seq, ExpectedDigest: hb.Digest, WorkEpoch: epochPtr(0), OpID: "op-1"}); err != nil {
		t.Fatal(err)
	}
	a := deliveryBegin(t, e, personal, "op-1")
	if _, err := deliveryDispatch(t, e, personal, a.AttemptID); err != nil {
		t.Fatal(err)
	}
	// The moment the receipt of A commits, another act begins the next
	// attempt of the same claim: B, with its own token.
	var b DeliveryPublicationResult
	deliveryCommitHook = func() {
		deliveryCommitHook = nil
		var err error
		b, err = asPane(e, "block:me").DeliveryBegin(context.Background(), personal, DeliveryBeginRequest{Session: "session:epic", ClaimID: deliveryOf(t, e).ClaimID, OpID: "op-2"})
		if err != nil {
			t.Errorf("the next intent: %v", err)
		}
	}
	defer func() { deliveryCommitHook = nil }()
	obs, err := deliveryObserve(t, e, personal, a.AttemptID, store.RemoteRejected)
	if err != nil {
		t.Fatalf("the receipt of A: %v", err)
	}
	if b.AttemptID == "" || b.AttemptID == a.AttemptID {
		t.Fatalf("the next intent: %+v", b)
	}
	if obs.AttemptID != a.AttemptID || obs.Attempt != store.AttemptNotLanded || !obs.Changed || obs.Replayed {
		t.Fatalf("the receipt of A answered for %q (attempt %q, changed %v), and B is %q", obs.AttemptID, obs.Attempt, obs.Changed, b.AttemptID)
	}
}

// Every publication act is a seat's act on an Epic of its own Hub alone: the
// outcome and reconciliation carry the Hub scope the claim does, and a seat
// that is no seat of a Hub (the user's shell) still records the outcome after
// the Epic closed.
func TestAPublicationActIsOfTheSeatsOwnHub(t *testing.T) {
	e, personal, hb := deliveryClaimWorld(t)
	if _, err := claimDelivery(e, personal, DeliveryClaimRequest{ExpectedSeq: hb.Seq, ExpectedDigest: hb.Digest, WorkEpoch: epochPtr(0), OpID: "op-1"}); err != nil {
		t.Fatal(err)
	}
	a := deliveryBegin(t, e, personal, "op-1")
	if _, err := deliveryDispatch(t, e, personal, a.AttemptID); err != nil {
		t.Fatal(err)
	}
	lc, _, err := e.Store.EpicLifecycle("session:epic")
	if err != nil {
		t.Fatal(err)
	}
	own := lc.Hub
	lc.Hub = core.NewHubKey(fakeServer, physical(t, t.TempDir()))
	if err := e.Store.PutEpicLifecycle(lc); err != nil {
		t.Fatal(err)
	}
	// The pane speaks for the Hub of before, and this is no Epic of it.
	if _, err := deliveryObserve(t, e, personal, a.AttemptID, store.RemoteAccepted); codeOf(err) != fault.PermissionDenied || reasonOf(err) != "refused" {
		t.Fatalf("an outcome from a seat of another Hub: %v", err)
	}
	if _, err := asPane(e, "block:me").DeliveryObserve(context.Background(), personal, DeliveryObserveRequest{Session: "session:epic", AttemptID: a.AttemptID, Outcome: store.RemoteAccepted, OpID: "op-1", DryRun: true}); codeOf(err) != fault.PermissionDenied || reasonOf(err) != "refused" {
		t.Fatalf("a dry-run outcome from a seat of another Hub: %v", err)
	}
	if _, err := deliveryReconcile(t, e, personal); codeOf(err) != fault.PermissionDenied || reasonOf(err) != "refused" {
		t.Fatalf("a reconcile from a seat of another Hub: %v", err)
	}
	if d := deliveryOf(t, e); d == nil || d.Attempt != store.AttemptDispatched || d.RemoteOutcome != store.RemotePending {
		t.Fatalf("the record after the refused acts: %+v", d)
	}
	// The user's shell is no seat of a Hub and answers for none: the outcome
	// is recorded on the closed Epic, and lands.
	lc.Hub, lc.State = own, store.EpicClosed
	if err := e.Store.PutEpicLifecycle(lc); err != nil {
		t.Fatal(err)
	}
	obs, err := fromUser(e).DeliveryObserve(context.Background(), userEnv, DeliveryObserveRequest{Session: "session:epic", AttemptID: a.AttemptID, Outcome: store.RemoteAccepted, OpID: "op-1"})
	if err != nil || obs.Attempt != store.AttemptLanded || obs.PubOutcome != store.PubOutcomeLanded {
		t.Fatalf("the outcome after the close: %+v %v", obs, err)
	}
}
