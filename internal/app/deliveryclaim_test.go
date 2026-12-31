package app

import (
	"context"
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
	if res.State != store.DeliveryInFlight || !res.Changed || res.Replayed || res.WorkEpoch != 0 || res.HandBackSeq != 1 || res.HandBackDigest != hb.Digest || res.GrantRevision != 1 || res.Seat != core.PaneSeat("claude-01") {
		t.Fatalf("the claim: %+v", res)
	}
	again, err := claimDelivery(e, personal, DeliveryClaimRequest{ExpectedSeq: hb.Seq, ExpectedDigest: hb.Digest, WorkEpoch: epochPtr(0), OpID: "op-1"})
	if err != nil || !again.Replayed || again.Changed || again.State != store.DeliveryInFlight {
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
	if err != nil || res.State != store.DeliveryInFlight || res.GrantRevision != 2 || res.HandBackSeq != 2 {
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
// stands, the highest an escalation reached. A claim with no epoch is
// work_epoch_required, one naming an epoch an escalation since advanced is
// stale_work_epoch, and the user's own shell may omit it.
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
	if err != nil || res.State != store.DeliveryInFlight || res.WorkEpoch != 1 {
		t.Fatalf("the user's claim naming no epoch: %+v %v", res, err)
	}
}

// A claim stands for the hand-back, grant head, and owner it was taken
// against: a new hand-back, an amendment, or a takeover of the Epic ends it,
// so the delivery is claimed again by the seat that lands the new one.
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
	res, err := claimDelivery(e, personal, DeliveryClaimRequest{ExpectedSeq: hb.Seq, ExpectedDigest: hb.Digest, WorkEpoch: epochPtr(0), OpID: "op-2"})
	if err != nil || !res.Changed || res.Replayed {
		t.Fatalf("a claim after the Epic changed hands: %+v %v", res, err)
	}
	// A new hand-back: the claim named the one before it.
	next, _, err := recordPinned(e, Location{Block: "block:o"}, HandBackRequest{Body: "## Review queue\n- S2 merged\n"})
	if err != nil || next.Seq != 2 {
		t.Fatalf("the new hand-back: %+v %v", next, err)
	}
	res, err = claimDelivery(e, personal, DeliveryClaimRequest{ExpectedSeq: next.Seq, ExpectedDigest: next.Digest, WorkEpoch: epochPtr(0), OpID: "op-3"})
	if err != nil || !res.Changed || res.HandBackSeq != 2 {
		t.Fatalf("a claim on the new hand-back: %+v %v", res, err)
	}
	if cur, has, err := e.Store.DeliveryClaim("session:epic"); err != nil || !has || cur.HandBackSeq != 2 || cur.Seat != string(core.PaneSeat("claude-01")) {
		t.Fatalf("the claim kept: %+v %v %v", cur, has, err)
	}
	_ = ctx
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
	_ = time.Second
}
