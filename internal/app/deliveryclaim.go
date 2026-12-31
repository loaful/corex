package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// The delivery claim: one Control-Plane seat's claim on landing an Epic's
// verified hand-back, and the durable record of the publication it makes. The
// claim is taken under LockEpicLifecycle (the Epic must be open, not closing,
// the grant chain must hold, and the hand-back must be the published one
// verified against the grant's head) and committed to the Epic's state record
// with the Epic's other transitions (store.EpicState.Delivery), so an
// escalation and a claim serialize in one transaction.
//
// The record separates what may be revoked from what may not:
//
//   - The claim (ClaimState held/voided/done) freezes the grant head, the
//     hand-back, the work epoch, and the ownership (OwnerRev, EpicSeat) it was
//     taken under. It is voided in the same commit as every authority-revoking
//     event (an escalation, an amendment, a new hand-back, a takeover, the
//     close), so no stale worker may publish. Its own token (ClaimID) names
//     the claim one publication act belongs to, and only its claimant — the
//     seat, handle, and binding it recorded, still standing — writes the
//     intent and the dispatch fence.
//   - The attempt separates the durable pre-dispatch intent (revocable: no
//     external effect is possible from it) from the dispatch fence (written
//     before the external call and never re-entered) and from the remote's
//     authoritative outcome. Each intent mints its own token (AttemptID): the
//     fence is written for that attempt alone, and the remote's answer is
//     recorded for it alone, so a receipt of an earlier attempt never settles
//     a later one. An attempt already dispatched is reconciled, never
//     dispatched again, and it keeps the publication_in_flight reservation up
//     across the claim's invalidation until its outcome is recorded.
//
// The external call itself is the publishing adapter's: DeliveryDispatch only
// writes the fence the adapter reads before it calls out, and DeliveryObserve
// records the remote's answer, whatever the claim's state.

// DeliveryClaimRequest is what `corex epic delivery-claim` asks: the Epic, the
// hand-back it lands, and, on an automated path, the work epoch the claim is
// taken under.
type DeliveryClaimRequest struct {
	Session        string
	Hub            string
	ExpectedSeq    int
	ExpectedDigest string
	// WorkEpoch is the Epic's work epoch the claim is taken under: every
	// escalation of any of its occurrences advances it. Required of a seat
	// (an automated path); the user's own shell may omit it, and takes the
	// epoch as it stands.
	WorkEpoch *int64
	OpID      string
	DryRun    bool
}

// DeliveryClaimResult is the claim taken. ClaimID is the claim's token: the
// publication's intent names it.
type DeliveryClaimResult struct {
	SessionID           string    `json:"session_id"`
	Seat                core.Seat `json:"seat,omitempty"`
	Handle              string    `json:"handle,omitempty"`
	State               string    `json:"state"`
	ClaimID             string    `json:"claim_id,omitempty"`
	PublicationInFlight bool      `json:"publication_in_flight,omitempty"`
	WorkEpoch           int64     `json:"work_epoch"`
	HandBackSeq         int       `json:"hand_back_seq"`
	HandBackDigest      string    `json:"hand_back_digest"`
	GrantRevision       int       `json:"grant_revision"`
	GrantSHA256         string    `json:"grant_sha256,omitempty"`
	OpID                string    `json:"op_id,omitempty"`
	Replayed            bool      `json:"replayed,omitempty"`
	Changed             bool      `json:"changed"`
	DryRun              bool      `json:"dry_run,omitempty"`
}

// DeliveryBeginRequest writes the durable pre-dispatch intent of the held
// claim's publication (the model's BeginPublication): the claim it belongs to
// (ClaimID, as DeliveryClaim returned it) and the op id that names the call.
type DeliveryBeginRequest struct {
	Session string
	Hub     string
	ClaimID string
	OpID    string
	DryRun  bool
}

// DeliveryDispatchRequest writes the durable dispatch fence of the held
// claim's intent (the model's DispatchFence): the attempt (AttemptID, as
// DeliveryBegin returned it) and the op id that names the call.
type DeliveryDispatchRequest struct {
	Session   string
	Hub       string
	AttemptID string
	OpID      string
	DryRun    bool
}

// DeliveryObserveRequest records the remote's authoritative outcome of the
// dispatched attempt: the attempt (AttemptID) and the outcome, "accepted"
// (the external effect happened) or "rejected" (the remote answered that it
// did not and cannot apply).
type DeliveryObserveRequest struct {
	Session   string
	Hub       string
	AttemptID string
	Outcome   string
	OpID      string
	DryRun    bool
}

// DeliveryReconcileRequest applies the record's reconciliation transitions.
type DeliveryReconcileRequest struct {
	Session string
	Hub     string
	OpID    string
	DryRun  bool
}

// DeliveryPublicationResult is the record of the Epic's delivery as the
// transition left it.
type DeliveryPublicationResult struct {
	SessionID     string            `json:"session_id"`
	State         string            `json:"state,omitempty"`
	ClaimID       string            `json:"claim_id,omitempty"`
	Attempt       string            `json:"attempt,omitempty"`
	AttemptID     string            `json:"attempt_id,omitempty"`
	AttemptOpID   string            `json:"attempt_op_id,omitempty"`
	RemoteOutcome string            `json:"remote_outcome,omitempty"`
	InFlight      bool              `json:"publication_in_flight,omitempty"`
	WorkEpoch     int64             `json:"work_epoch"`
	Claim         store.DeliveryKey `json:"claim,omitempty"`
	Landed        store.DeliveryKey `json:"landed,omitempty"`
	PubOutcome    string            `json:"pub_outcome,omitempty"`
	OpID          string            `json:"op_id,omitempty"`
	Replayed      bool              `json:"replayed,omitempty"`
	Changed       bool              `json:"changed"`
	DryRun        bool              `json:"dry_run,omitempty"`
}

// newDeliveryToken mints the token of a claim or of an attempt: 16 random hex
// digits, so it names that one claim or attempt alone.
func newDeliveryToken() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// epicWorkEpoch is the Epic's work epoch: the highest an escalation of any of
// its occurrences reached. The record's own field is the monotonic one; the
// occurrences' own epochs are read too so a record an earlier version wrote
// (per-occurrence epochs only) is never behind them.
func epicWorkEpoch(st store.EpicState) int64 {
	epoch := st.WorkEpoch
	for _, x := range st.Interventions {
		if x.WorkEpoch > epoch {
			epoch = x.WorkEpoch
		}
	}
	return epoch
}

// epicOwnerSeat is the seat that owns the Epic of the lifecycle lc: its seat,
// or the pane seat of the personal handle a record an earlier version wrote
// names.
func epicOwnerSeat(lc store.EpicLifecycle) core.Seat {
	if lc.Seat != "" {
		return lc.Seat
	}
	if lc.PersonalHandle != "" {
		return core.PaneSeat(lc.PersonalHandle)
	}
	return ""
}

// deliveryClaimStands reports whether the held claim of d still names the
// delivery key, hand-back, and ownership as they stand: an amendment, a new
// hand-back, a takeover, or an escalation leaves it naming none of them. A
// claim a record from before claim tokens wrote names no claim, and stands
// for nothing: the delivery is claimed again.
func deliveryClaimStands(d store.DeliveryPublication, key store.DeliveryKey, hb store.HandBack, owner core.Seat, ownerRev int64) bool {
	return d.ClaimID != "" && d.Claim.Same(key) && d.Claim.Seq == hb.Seq && d.Claim.Digest == hb.Digest &&
		d.OwnerRev == ownerRev && d.EpicSeat == string(owner)
}

// voidDeliveryClaim voids a held claim: what it froze moved on (an escalation,
// an amendment, a new hand-back, a takeover, or the close). The attempt is
// left as it stands — a dispatched one keeps the reservation until its
// outcome is recorded — and the publication is reconciled around it.
func voidDeliveryClaim(st *store.EpicState) {
	if st.Delivery != nil && st.Delivery.Held() {
		st.Delivery.ClaimState = store.DeliveryVoided
	}
	reconcilePublication(st)
}

// voidStaleDelivery voids a held delivery claim the lifecycle lc left behind:
// the Epic closed, its hand-back is no longer the one the claim names, or it
// changed hands (the claim names the owner and its revision as they stood).
func voidStaleDelivery(st *store.EpicState, lc store.EpicLifecycle) {
	d := st.Delivery
	if d == nil || !d.Held() {
		return
	}
	latest, hasLatest := lc.LatestHandBack()
	if lc.State == store.EpicClosed || !hasLatest || latest.Seq != d.Claim.Seq || latest.Digest != d.Claim.Digest ||
		lc.OwnerRev != d.OwnerRev || epicOwnerSeat(lc) != core.Seat(d.EpicSeat) {
		voidDeliveryClaim(st)
	}
}

// reconcilePublication applies the reconciliation transitions of the delivery
// record (the model's ReconcileLanding, ReconcileIntent, and
// ReconcilePublication): a landed attempt's slot clears (its attempt token and
// the landed identity stay, so a repeated observation still answers for it);
// an intent whose claim is no longer held is dropped (no external effect was
// possible from it, and its token names nothing); and the
// publication_in_flight reservation clears once the claim is voided or done
// and no attempt is in flight. A dispatched attempt is never reconciled
// locally: only the remote's authoritative outcome moves it. It reports
// whether it changed anything.
func reconcilePublication(st *store.EpicState) bool {
	d := st.Delivery
	if d == nil {
		return false
	}
	changed := false
	if d.Attempt == store.AttemptLanded {
		d.Attempt, d.AttemptKey = store.AttemptNone, store.DeliveryKey{}
		d.PubInFlight = false
		changed = true
	}
	if d.Attempt == store.AttemptIntent && !d.Held() {
		d.Attempt, d.AttemptKey = store.AttemptNone, store.DeliveryKey{}
		d.AttemptID, d.AttemptOpID = "", ""
		changed = true
	}
	if d.PubInFlight && d.ClaimState != store.DeliveryHeld && (d.Attempt == store.AttemptNone || d.Attempt == store.AttemptNotLanded) {
		d.PubInFlight = false
		changed = true
	}
	return changed
}

// deliveryNeedsReconcile reports whether reconcilePublication would change d.
func deliveryNeedsReconcile(d *store.DeliveryPublication) bool {
	if d == nil {
		return false
	}
	if d.Attempt == store.AttemptLanded {
		return true
	}
	if d.Attempt == store.AttemptIntent && !d.Held() {
		return true
	}
	return d.PubInFlight && d.ClaimState != store.DeliveryHeld && (d.Attempt == store.AttemptNone || d.Attempt == store.AttemptNotLanded)
}

// deliveryLifecycle is the Epic's lifecycle and the caller's Hub scope over
// it: every publication act — the claim, the intent, the fence, the remote's
// outcome, and reconciliation — is a seat's act on an Epic of its own Hub
// alone. A seat of a Hub speaks for its own Hub's Epics: the Epic's lifecycle
// names the Hub the seat speaks for. (A channel seat's target is checked by
// authorizeEpic the same way; a pane personal agent's link checks are this
// command's own.) The Epic being closed or closing is not judged here: the
// remote's outcome and reconciliation must still be recordable after a close
// won, by a seat of the Epic's Hub.
func (e Env) deliveryLifecycle(op Operator, session string) (store.EpicLifecycle, error) {
	lc, hasLC, err := e.Store.EpicLifecycle(session)
	if err != nil {
		return lc, err
	}
	if !hasLC {
		return lc, refusal(fault.NotFound, "no_epic", "%s is no Epic corex knows: it has no lifecycle", session).With("kind", "session")
	}
	if dir, ok := op.seatHub(); ok && (lc.Hub == "" || !sameHubDir(lc.Hub.Dir(), dir)) {
		return lc, refusal(fault.PermissionDenied, "refused", "%s speaks for the Hub %s, and %s is no Epic of it", op.Seat(), dir, session)
	}
	return lc, nil
}

// deliveryTarget is what every publication transition checks of the Epic
// under LockEpicLifecycle: the Epic is open and not closing (before anything
// of the hand-back is judged), the seat speaks for the Hub of its own, the
// grant chain holds, and the hand-back is the published one verified against
// the grant's head.
func (e Env) deliveryTarget(ctx context.Context, op Operator, session, hub string) (lc store.EpicLifecycle, hb store.HandBack, head store.RevisionLink, err error) {
	lc, err = e.deliveryLifecycle(op, session)
	if err != nil {
		return lc, hb, head, err
	}
	if lc.State == store.EpicClosed {
		return lc, hb, head, refusal(fault.Conflict, "epic_closed", "%s is closed: there is nothing to deliver", session)
	}
	if _, closing, err := e.Store.ClosingOf(session); err != nil {
		return lc, hb, head, err
	} else if closing {
		return lc, hb, head, refusal(fault.Conflict, "epic_closing", "%s is closing: its delivery is no longer claimed, only finished", session)
	}
	chain, hasChain, err := e.Store.GrantChain(session)
	if err != nil {
		return lc, hb, head, err
	}
	if !hasChain {
		return lc, hb, head, refusal(fault.FailedPrecondition, "no_grant", "%s has no grant: there is no revision its hand-back was verified against", session)
	}
	if !chain.OK {
		return lc, hb, head, refusal(fault.Conflict, "grant_chain_broken", "the grant chain of %s does not hold: the delivery is not claimed on it", session)
	}
	head = chain.Head()
	// A valid chain record is not proof the contract on disk still matches
	// the digest its revision notarized: the head's contract is checked now,
	// and one that moved is the typed drift refusal.
	if g := e.grantRead(chain); g.Contract != nil && !g.ContractSHA256OK {
		return lc, hb, head, refusal(fault.Conflict, "contract_drift", "the contract of %s (%s) no longer matches the digest its revision r%d recorded: the hand-back was verified against a contract that changed since", session, *g.Contract, head.Revision).
			With("contract", *g.Contract).With("grant_revision", head.Revision)
	}
	hb, hasHB, err := e.Store.HandBack(session)
	if err != nil {
		return lc, hb, head, err
	}
	if !hasHB {
		return lc, hb, head, refusal(fault.Conflict, "no_hand_back", "%s has no hand-back to deliver", session)
	}
	if rev := hb.DeclaredRevision(); rev != head.Revision {
		return lc, hb, head, refusal(fault.Conflict, "stale_hand_back", "the Epic's hand-back was verified against grant r%d, and the grant's head is r%d: the lead verifies DONE WHEN under r%d and hands back again", rev, head.Revision, head.Revision).
			With("head_revision", head.Revision).With("hand_back_revision", rev).With("hand_back_seq", hb.Seq)
	}
	return lc, hb, head, nil
}

// DeliveryClaim claims the delivery of an Epic's verified hand-back: a
// Control-Plane seat's alone, under LockEpicLifecycle. The Epic must be open
// (not closed, not closing), the grant chain must hold and its head's
// contract still match its notarized digest, the hand-back must be the
// published one the caller names and verified against the grant's head, and
// the work epoch the claim is taken under must still be the Epic's. A held
// claim that no longer names what stands is void first; a delivery identity
// that already landed is never claimed again; and while any attempt is
// unresolved (intent or dispatched) no claim is admitted. The claim takes the
// publication_in_flight reservation and mints its own ClaimID: a second claim
// is refused publication_in_flight, and the same request again (same op id,
// same claimant at the same binding) is replayed.
func (e Env) DeliveryClaim(ctx context.Context, getenv func(string) string, r DeliveryClaimRequest) (DeliveryClaimResult, error) {
	op, err := e.ResolveOperator(getenv)
	if err != nil {
		return DeliveryClaimResult{}, err
	}
	if _, err := e.authorizeHub(op, CapDeliveryClaim, r.Hub); err != nil {
		return DeliveryClaimResult{}, err
	}
	if err := e.authorizeEpic(op, CapDeliveryClaim, r.Session); err != nil {
		return DeliveryClaimResult{}, err
	}
	res := DeliveryClaimResult{SessionID: r.Session, Seat: op.Seat(), DryRun: r.DryRun}
	unlock, err := e.Store.LockEpicLifecycle(ctx)
	if err != nil {
		return res, err
	}
	defer unlock()
	lc, hb, head, err := e.deliveryTarget(ctx, op, r.Session, r.Hub)
	if err != nil {
		return res, err
	}
	// The pin the caller verified DONE WHEN against is required: a claim on
	// the hand-back as it happens to stand is no claim on a verified one.
	if r.ExpectedSeq <= 0 || r.ExpectedDigest == "" {
		return res, refusal(fault.InvalidInput, "hand_back_pin_required", "a delivery claim names the hand-back it lands: --expected-seq and --expected-digest (hand_back.seq and hand_back.digest from epic show)").
			With("hand_back_seq", hb.Seq).With("hand_back_digest", hb.Digest)
	}
	if err := e.refuseStaleHandBack(r.Session, HandBackPin{Seq: r.ExpectedSeq, Digest: r.ExpectedDigest}); err != nil {
		return res, err
	}
	// A channel seat's binding is read again under the lock of its Hub's
	// seats, held across the commit: the endpoint's own transitions (a
	// close, a revoke, a binding opened again) cannot fall between the read
	// that judges the claim and the state record that keeps it.
	pin, unlockSeats, err := e.deliverySeatLock(ctx, op)
	if err != nil {
		return res, err
	}
	defer unlockSeats()
	st0, _, err := e.Store.EpicStateOf(r.Session)
	if err != nil {
		return res, err
	}
	epoch := epicWorkEpoch(st0)
	res.HandBackSeq, res.HandBackDigest, res.GrantRevision, res.GrantSHA256, res.OpID = hb.Seq, hb.Digest, head.Revision, head.SHA256, r.OpID
	res.Handle = string(op.By())
	if r.WorkEpoch == nil {
		if !op.User() {
			return res, refusal(fault.Conflict, "work_epoch_required", "an automated delivery names the work epoch it was taken under (--work-epoch %d): an escalation since would refuse it as stale_work_epoch", epoch).
				With("work_epoch", epoch)
		}
	} else if *r.WorkEpoch != epoch {
		return res, refusal(fault.Conflict, "stale_work_epoch", "%s is at work epoch %d, and the claim was taken at %d: an escalation since has the occurrence", r.Session, epoch, *r.WorkEpoch).
			With("work_epoch", epoch).With("claimed_epoch", *r.WorkEpoch)
	}
	res.WorkEpoch = epoch
	key := store.DeliveryKey{Revision: head.Revision, Seq: hb.Seq, Digest: hb.Digest, Epoch: epoch}
	owner := epicOwnerSeat(lc)
	now := e.Now().UTC()
	var refused error
	apply := func(st *store.EpicState) error {
		if got := epicWorkEpoch(*st); got != epoch {
			refused = refusal(fault.Conflict, "stale_work_epoch", "%s is at work epoch %d, and the claim was taken at %d: an escalation since has the occurrence", r.Session, got, epoch).
				With("work_epoch", got).With("claimed_epoch", epoch)
			return nil
		}
		// The claimant's binding stands as it was resolved: a channel seat's
		// endpoint is open at the generation it was bound at, a pane seat's
		// handle is still run by that incarnation.
		if err := e.claimantStands(pin); err != nil {
			refused = err
			return nil
		}
		if d := st.Delivery; d != nil && d.Held() {
			stands, err := e.deliveryClaimantStands(*d)
			if err != nil {
				return err
			}
			if !stands || !deliveryClaimStands(*d, key, hb, owner, lc.OwnerRev) {
				voidDeliveryClaim(st)
			}
		}
		reconcilePublication(st)
		d := st.Delivery
		if d != nil && d.Landed.SameDelivery(key) {
			refused = refusal(fault.Conflict, "delivery_landed", "the delivery of %s (hand-back %d, grant r%d) already landed: it is never claimed again", r.Session, key.Seq, key.Revision).
				With("hand_back_seq", key.Seq).With("grant_revision", key.Revision).With("landed_digest", key.Digest)
			return nil
		}
		if d != nil && (d.Attempt == store.AttemptIntent || d.Attempt == store.AttemptDispatched) {
			refused = refusal(fault.Conflict, "publication_unreconciled", "an attempt of %s's delivery is unresolved (%s): it is reconciled against the remote before any claim is taken", r.Session, d.Attempt).
				With("attempt", d.Attempt).With("remote_outcome", d.RemoteOutcome).With("attempt_id", d.AttemptID).With("op_id", d.AttemptOpID)
			return nil
		}
		if d != nil && d.Held() {
			// A replay is the same claimant, at the same binding, with the
			// same op id and delivery key: another authorized seat gets the
			// in-flight response, never the first seat's claim.
			if d.OpID != "" && d.OpID == r.OpID && d.Claim.Epoch == epoch && deliveryClaimantIs(*d, op, pin) {
				res.State, res.PublicationInFlight, res.Replayed, res.ClaimID = store.DeliveryHeld, d.PubInFlight, true, d.ClaimID
				return nil
			}
			refused = refusal(fault.Conflict, "publication_in_flight", "the delivery of %s is in flight: %s claimed it (publication_in_flight)", r.Session, d.Seat).
				With("owner", d.Seat).With("op_id", d.OpID).With("claim_id", d.ClaimID)
			return nil
		}
		if r.DryRun {
			res.State, res.PublicationInFlight = store.DeliveryHeld, true
			return nil
		}
		id, err := newDeliveryToken()
		if err != nil {
			return err
		}
		next := store.DeliveryPublication{}
		if d != nil {
			next = *d
		}
		at := now
		next.ClaimID = id
		next.ClaimState, next.Claim, next.Seat, next.Handle, next.OpID = store.DeliveryHeld, key, string(op.Seat()), op.By(), r.OpID
		next.Generation, next.Hub, next.Incarnation = pin.Gen, pin.Hub, pin.Inc
		next.OwnerRev, next.EpicSeat, next.ClaimedAt = lc.OwnerRev, string(owner), &at
		next.Attempt, next.AttemptKey, next.AttemptID, next.AttemptOpID = store.AttemptNone, store.DeliveryKey{}, "", ""
		next.RemoteOutcome, next.PubOutcome = "", ""
		next.PubInFlight = true
		st.Delivery = &next
		res.State, res.PublicationInFlight, res.Changed, res.ClaimID = store.DeliveryHeld, true, true, id
		return nil
	}
	if r.DryRun {
		st, err := cloneEpicState(st0)
		if err != nil {
			return res, err
		}
		if err := apply(&st); err != nil {
			return res, err
		}
		return res, refused
	}
	if _, err := e.Store.CommitEpicState(ctx, r.Session, now, apply); err != nil {
		return res, err
	}
	return res, refused
}

// cloneEpicState is st as an independent copy: a dry run applies the
// transitions to a copy and writes nothing.
func cloneEpicState(st store.EpicState) (store.EpicState, error) {
	b, err := json.Marshal(st)
	if err != nil {
		return st, err
	}
	var out store.EpicState
	if err := json.Unmarshal(b, &out); err != nil {
		return st, err
	}
	return out, nil
}

// deliverySeatLock takes the seats lock of a channel seat's Hub (a pane seat
// and the user's own shell hold no endpoint binding) and returns the seat's
// binding pin and the unlock.
func (e Env) deliverySeatLock(ctx context.Context, op Operator) (claimPin, func(), error) {
	pin := claimantPin(op)
	if pin.Seat.Kind() == "channel" && pin.Hub != "" {
		unlock, err := e.Store.LockSeats(ctx, pin.Hub)
		if err != nil {
			return pin, func() {}, err
		}
		return pin, unlock, nil
	}
	return pin, func() {}, nil
}

// deliveryClaimantIs reports whether d was taken by this caller at this
// binding: the same seat, handle, and binding pin.
func deliveryClaimantIs(d store.DeliveryPublication, op Operator, pin claimPin) bool {
	return d.Seat == string(op.Seat()) && string(d.Handle) == string(op.By()) &&
		d.Generation == pin.Gen && d.Hub == pin.Hub && d.Incarnation == pin.Inc
}

// deliveryClaimantStands reports whether the binding a held claim was taken
// at still stands: a channel seat's endpoint is open at that generation in
// that Hub, a pane seat's handle is still run by that incarnation. A claim of
// the user's own shell names no binding and stands.
func (e Env) deliveryClaimantStands(d store.DeliveryPublication) (bool, error) {
	s := core.Seat(d.Seat)
	switch s.Kind() {
	case "channel", "pane":
		return e.bindingStands(claimPin{Seat: s, Gen: d.Generation, Hub: d.Hub, Inc: d.Incarnation})
	}
	return true, nil
}

// deliveryClaimantGate is what the publication acts of a claim's claimant
// (the intent, the dispatch fence) check inside the state commit: the held
// claim stands as the record has it, its claimant is the caller at the
// binding the claim names, and that binding still stands. A claim whose
// claimant's binding no longer stands is voided in the same commit, and the
// refusal says so; another seat is claim_not_yours. It returns the held
// record and the refusal (nil when the claim is the caller's to act on).
func (e Env) deliveryClaimantGate(st *store.EpicState, key store.DeliveryKey, hb store.HandBack, owner core.Seat, ownerRev int64, session string, op Operator, pin claimPin) (*store.DeliveryPublication, error) {
	d, ok := heldClaim(st, key, hb, owner, ownerRev)
	if !ok {
		return d, refusal(fault.Conflict, "no_delivery_claim", "%s has no delivery claim held for hand-back %d at grant r%d: the claim comes first (epic delivery-claim)", session, key.Seq, key.Revision).
			With("hand_back_seq", key.Seq).With("grant_revision", key.Revision)
	}
	stands, err := e.deliveryClaimantStands(*d)
	if err != nil {
		return d, err
	}
	if !stands {
		voidDeliveryClaim(st)
		return nil, refusal(fault.Conflict, "claimant_gone", "the claimant of %s (%s) is bound no more: its claim is void, and the delivery is claimed again", session, d.Seat).
			With("owner", d.Seat)
	}
	if !deliveryClaimantIs(*d, op, pin) {
		return d, refusal(fault.Conflict, "claim_not_yours", "the delivery claim of %s is %s's, not %s's: its claimant alone writes the intent and the fence", session, d.Seat, op.Seat()).
			With("owner", d.Seat)
	}
	return d, nil
}

// deliveryLandedRefusal is the refusal of a publication act on a delivery
// identity that already landed: it is never claimed or dispatched again.
func deliveryLandedRefusal(session string, key store.DeliveryKey) error {
	return refusal(fault.Conflict, "delivery_landed", "the delivery of %s (hand-back %d, grant r%d) already landed: it is never claimed or dispatched again", session, key.Seq, key.Revision).
		With("hand_back_seq", key.Seq).With("grant_revision", key.Revision).With("landed_digest", key.Digest)
}

// deliveryOp resolves the seat and checks its authority over the Epic, the
// way DeliveryClaim does.
func (e Env) deliveryOp(getenv func(string) string, session, hub string, cap Cap) (Operator, error) {
	op, err := e.ResolveOperator(getenv)
	if err != nil {
		return op, err
	}
	if _, err := e.authorizeHub(op, cap, hub); err != nil {
		return op, err
	}
	if err := e.authorizeEpic(op, cap, session); err != nil {
		return op, err
	}
	return op, nil
}

// publicationResult is st's delivery record as the transitions report it.
func publicationResult(session string, st store.EpicState, opID string, dryRun bool) DeliveryPublicationResult {
	res := DeliveryPublicationResult{SessionID: session, WorkEpoch: epicWorkEpoch(st), OpID: opID, DryRun: dryRun}
	if d := st.Delivery; d != nil {
		res.State, res.Attempt, res.AttemptID, res.AttemptOpID = d.ClaimState, d.Attempt, d.AttemptID, d.AttemptOpID
		res.RemoteOutcome, res.InFlight, res.ClaimID = d.RemoteOutcome, d.PubInFlight, d.ClaimID
		res.Claim, res.Landed, res.PubOutcome = d.Claim, d.Landed, d.PubOutcome
	}
	return res
}

// heldClaim is the delivery record of st when a claim is held and still names
// the delivery key, hand-back, and ownership as they stand; a held claim that
// no longer does is voided first. It returns the record and whether a claim
// stands.
func heldClaim(st *store.EpicState, key store.DeliveryKey, hb store.HandBack, owner core.Seat, ownerRev int64) (*store.DeliveryPublication, bool) {
	if d := st.Delivery; d != nil && d.Held() && !deliveryClaimStands(*d, key, hb, owner, ownerRev) {
		voidDeliveryClaim(st)
	}
	reconcilePublication(st)
	d := st.Delivery
	if d == nil || !d.Held() {
		return d, false
	}
	return d, true
}

// DeliveryBegin writes the durable pre-dispatch intent of the held claim's
// publication (the model's BeginPublication), under LockEpicLifecycle: no
// external effect is possible from it, so it is revocable — a claim voided
// while the intent stands drops it in the same commit. It is the claim's
// claimant's own (claim_not_yours for another seat, claimant_gone when that
// binding closed, claim_mismatch for another claim's token), and it mints the
// attempt's token: a retry with the same op id under the same claim and
// claimant replays that attempt, and nothing else is written.
func (e Env) DeliveryBegin(ctx context.Context, getenv func(string) string, r DeliveryBeginRequest) (DeliveryPublicationResult, error) {
	op, err := e.deliveryOp(getenv, r.Session, r.Hub, CapDeliveryClaim)
	if err != nil {
		return DeliveryPublicationResult{}, err
	}
	res := DeliveryPublicationResult{SessionID: r.Session, OpID: r.OpID, DryRun: r.DryRun}
	unlock, err := e.Store.LockEpicLifecycle(ctx)
	if err != nil {
		return res, err
	}
	defer unlock()
	lc, hb, head, err := e.deliveryTarget(ctx, op, r.Session, r.Hub)
	if err != nil {
		return res, err
	}
	pin, unlockSeats, err := e.deliverySeatLock(ctx, op)
	if err != nil {
		return res, err
	}
	defer unlockSeats()
	st0, _, err := e.Store.EpicStateOf(r.Session)
	if err != nil {
		return res, err
	}
	key := store.DeliveryKey{Revision: head.Revision, Seq: hb.Seq, Digest: hb.Digest, Epoch: epicWorkEpoch(st0)}
	owner := epicOwnerSeat(lc)
	now := e.Now().UTC()
	var refused error
	// answered fills the result from the record the commit leaves (the
	// snapshot apply holds), never from a read after the lock is released,
	// which another act may have moved on.
	answered := func(st *store.EpicState) {
		after := publicationResult(r.Session, *st, r.OpID, r.DryRun)
		after.Replayed, after.Changed = res.Replayed, res.Changed
		res = after
	}
	apply := func(st *store.EpicState) error {
		d, refuse := e.deliveryClaimantGate(st, key, hb, owner, lc.OwnerRev, r.Session, op, pin)
		if refuse != nil {
			refused = refuse
			return nil
		}
		if r.ClaimID == "" || d.ClaimID != r.ClaimID {
			refused = refusal(fault.Conflict, "claim_mismatch", "the delivery claim of %s is %q, not %q: name the claim_id epic delivery-claim returned", r.Session, d.ClaimID, r.ClaimID).
				With("claim_id", d.ClaimID)
			return nil
		}
		if d.Landed.SameDelivery(key) {
			refused = deliveryLandedRefusal(r.Session, key)
			return nil
		}
		switch d.Attempt {
		case store.AttemptNone, store.AttemptNotLanded:
		case store.AttemptIntent:
			if d.AttemptOpID != "" && d.AttemptOpID == r.OpID {
				res.Replayed = true
				answered(st)
				return nil
			}
			refused = refusal(fault.Conflict, "attempt_in_flight", "the publication intent of %s is already written (attempt %q, op %q): it is dispatched, or dropped when the claim is voided", r.Session, d.AttemptID, d.AttemptOpID).
				With("attempt_id", d.AttemptID).With("op_id", d.AttemptOpID)
			return nil
		case store.AttemptDispatched:
			refused = refusal(fault.Conflict, "publication_unreconciled", "the publication of %s was dispatched (attempt %q) and its outcome is not recorded: it is reconciled against the remote", r.Session, d.AttemptID).
				With("remote_outcome", d.RemoteOutcome).With("attempt_id", d.AttemptID).With("op_id", d.AttemptOpID)
			return nil
		default:
			refused = refusal(fault.Conflict, "no_publication_intent", "%s has no publication to begin (attempt %q)", r.Session, d.Attempt).
				With("attempt", d.Attempt)
			return nil
		}
		if r.DryRun {
			return nil
		}
		id, err := newDeliveryToken()
		if err != nil {
			return err
		}
		d.Attempt, d.AttemptID, d.AttemptOpID, d.AttemptKey = store.AttemptIntent, id, r.OpID, key
		res.Changed = true
		answered(st)
		return nil
	}
	if err := e.deliveryTransition(ctx, r.Session, now, st0, r.DryRun, apply); err != nil {
		return res, err
	}
	if refused != nil {
		return res, refused
	}
	return res, nil
}

// DeliveryDispatch writes the durable dispatch fence of the held claim's
// intent (the model's DispatchFence), under LockEpicLifecycle, before the
// publishing adapter makes the external call: the attempt becomes dispatched
// with the remote's outcome pending. One dispatch right per attempt:
// dispatched is reached from intent alone and is never re-entered, the fence
// is written for the attempt the caller names alone (attempt_mismatch for
// another, no_publication_intent for none), and it is written only while the
// claim is still held at the current head, the current work epoch, the fresh
// published hand-back, and the ownership as it stands, by the claim's own
// claimant at the binding the claim names, still standing.
func (e Env) DeliveryDispatch(ctx context.Context, getenv func(string) string, r DeliveryDispatchRequest) (DeliveryPublicationResult, error) {
	op, err := e.deliveryOp(getenv, r.Session, r.Hub, CapDeliveryClaim)
	if err != nil {
		return DeliveryPublicationResult{}, err
	}
	res := DeliveryPublicationResult{SessionID: r.Session, OpID: r.OpID, DryRun: r.DryRun}
	unlock, err := e.Store.LockEpicLifecycle(ctx)
	if err != nil {
		return res, err
	}
	defer unlock()
	lc, hb, head, err := e.deliveryTarget(ctx, op, r.Session, r.Hub)
	if err != nil {
		return res, err
	}
	pin, unlockSeats, err := e.deliverySeatLock(ctx, op)
	if err != nil {
		return res, err
	}
	defer unlockSeats()
	st0, _, err := e.Store.EpicStateOf(r.Session)
	if err != nil {
		return res, err
	}
	key := store.DeliveryKey{Revision: head.Revision, Seq: hb.Seq, Digest: hb.Digest, Epoch: epicWorkEpoch(st0)}
	owner := epicOwnerSeat(lc)
	// The hand-back the claim froze is checked as the close checks it: the
	// published one, not reworked, at the grant's head.
	if err := e.refuseStaleHandBack(r.Session, HandBackPin{Seq: key.Seq, Digest: key.Digest}); err != nil {
		return res, err
	}
	now := e.Now().UTC()
	var refused error
	answered := func(st *store.EpicState) {
		after := publicationResult(r.Session, *st, r.OpID, r.DryRun)
		after.Replayed, after.Changed = res.Replayed, res.Changed
		res = after
	}
	apply := func(st *store.EpicState) error {
		d, refuse := e.deliveryClaimantGate(st, key, hb, owner, lc.OwnerRev, r.Session, op, pin)
		if refuse != nil {
			refused = refuse
			return nil
		}
		// The fence is the attempt the intent minted, and only that one: the
		// token is minted under a claim and a voided claim drops its intent,
		// so a token that stands names the claim that stands.
		switch d.Attempt {
		case store.AttemptIntent:
			if r.AttemptID == "" || d.AttemptID != r.AttemptID {
				refused = refusal(fault.Conflict, "attempt_mismatch", "the publication intent of %s is %q, not %q: the fence is written for the attempt epic delivery begin returned", r.Session, d.AttemptID, r.AttemptID).
					With("attempt", d.Attempt).With("attempt_id", d.AttemptID)
				return nil
			}
		case store.AttemptDispatched:
			if r.AttemptID != "" && d.AttemptID == r.AttemptID {
				refused = refusal(fault.Conflict, "publication_unreconciled", "the publication of %s was already dispatched: one dispatch right per attempt, and its outcome is reconciled against the remote", r.Session).
					With("remote_outcome", d.RemoteOutcome).With("attempt_id", d.AttemptID).With("op_id", d.AttemptOpID)
				return nil
			}
			refused = refusal(fault.Conflict, "attempt_mismatch", "the attempt of %s is %q, not %q: the dispatch of another attempt fences nothing", r.Session, d.AttemptID, r.AttemptID).
				With("attempt", d.Attempt).With("attempt_id", d.AttemptID)
			return nil
		default:
			refused = refusal(fault.Conflict, "no_publication_intent", "%s has no publication intent to dispatch (attempt %q): the intent is written first (epic delivery begin)", r.Session, d.Attempt).
				With("attempt", d.Attempt)
			return nil
		}
		if r.DryRun {
			return nil
		}
		d.Attempt, d.RemoteOutcome = store.AttemptDispatched, store.RemotePending
		res.Changed = true
		answered(st)
		return nil
	}
	if err := e.deliveryTransition(ctx, r.Session, now, st0, r.DryRun, apply); err != nil {
		return res, err
	}
	if refused != nil {
		return res, refused
	}
	return res, nil
}

// DeliveryObserve records the remote's authoritative outcome of the
// dispatched attempt: accepted (the external effect happened) or rejected
// (the remote answered that it did not and cannot apply). It is recorded for
// the attempt the caller names alone (attempt_mismatch for another) and
// whatever the claim's state — the outcome may arrive after an escalation or
// a close won, and after the local record of the dispatch was lost, so it
// asks nothing of the claimant's binding: only the seat's authority over the
// Epic. It moves the attempt to landed or not_landed: a landed observation
// records the delivery identity durably (Landed), which is never claimed or
// dispatched again in any epoch, and a repeated observation of the same
// attempt answers with what is recorded.
func (e Env) DeliveryObserve(ctx context.Context, getenv func(string) string, r DeliveryObserveRequest) (DeliveryPublicationResult, error) {
	op, err := e.deliveryOp(getenv, r.Session, r.Hub, CapDeliveryClaim)
	if err != nil {
		return DeliveryPublicationResult{}, err
	}
	res := DeliveryPublicationResult{SessionID: r.Session, OpID: r.OpID, DryRun: r.DryRun}
	if r.Outcome != store.RemoteAccepted && r.Outcome != store.RemoteRejected {
		return res, refusal(fault.InvalidInput, "bad_outcome", "the remote's outcome is accepted or rejected, not %q", r.Outcome)
	}
	if _, err := e.deliveryLifecycle(op, r.Session); err != nil {
		return res, err
	}
	st0, _, err := e.Store.EpicStateOf(r.Session)
	if err != nil {
		return res, err
	}
	now := e.Now().UTC()
	var refused error
	answered := func(st *store.EpicState) {
		after := publicationResult(r.Session, *st, r.OpID, r.DryRun)
		after.Replayed, after.Changed = res.Replayed, res.Changed
		res = after
	}
	apply := func(st *store.EpicState) error {
		d := st.Delivery
		if d == nil {
			refused = refusal(fault.Conflict, "no_dispatched_attempt", "%s has no publication attempt to observe", r.Session)
			return nil
		}
		if r.AttemptID == "" || d.AttemptID != r.AttemptID {
			refused = refusal(fault.Conflict, "attempt_mismatch", "the attempt of %s is %q, not %q: an outcome is recorded for the attempt its dispatch fenced", r.Session, d.AttemptID, r.AttemptID).
				With("attempt", d.Attempt).With("attempt_id", d.AttemptID)
			return nil
		}
		// landed answers for the attempt after its slot cleared (reconcile):
		// the recorded outcome stands and the same answer replays.
		landed := d.Attempt == store.AttemptLanded || d.Attempt == store.AttemptNone && d.PubOutcome == store.PubOutcomeLanded
		switch {
		case d.Attempt == store.AttemptDispatched:
		case landed:
			if r.Outcome == store.RemoteAccepted {
				res.Replayed = true
				answered(st)
				return nil
			}
			refused = refusal(fault.Conflict, "remote_outcome_conflict", "the delivery of %s is recorded landed; the remote rejected it", r.Session)
			return nil
		case d.Attempt == store.AttemptNotLanded:
			if r.Outcome == store.RemoteRejected {
				res.Replayed = true
				answered(st)
				return nil
			}
			refused = refusal(fault.Conflict, "remote_outcome_conflict", "the delivery of %s is recorded not landed; the remote accepted it", r.Session)
			return nil
		default:
			refused = refusal(fault.Conflict, "no_dispatched_attempt", "%s has no dispatched publication attempt (attempt %q): its outcome is the remote's alone to give", r.Session, d.Attempt).
				With("attempt", d.Attempt)
			return nil
		}
		if d.RemoteOutcome != store.RemotePending {
			if d.RemoteOutcome == r.Outcome {
				res.Replayed = true
				answered(st)
				return nil
			}
			refused = refusal(fault.Conflict, "remote_outcome_conflict", "the remote's outcome of %s is recorded %q, not %q", r.Session, d.RemoteOutcome, r.Outcome).
				With("remote_outcome", d.RemoteOutcome)
			return nil
		}
		if r.DryRun {
			return nil
		}
		d.RemoteOutcome = r.Outcome
		switch r.Outcome {
		case store.RemoteAccepted:
			d.Attempt, d.RemoteOutcome = store.AttemptLanded, ""
			d.PubOutcome = store.PubOutcomeLanded
			d.Landed = d.Claim
			if d.ClaimState == store.DeliveryHeld {
				d.ClaimState = store.DeliveryDone
			}
		case store.RemoteRejected:
			d.Attempt, d.RemoteOutcome = store.AttemptNotLanded, ""
		}
		res.Changed = true
		answered(st)
		return nil
	}
	if err := e.deliveryTransition(ctx, r.Session, now, st0, r.DryRun, apply); err != nil {
		return res, err
	}
	if refused != nil {
		return res, refused
	}
	return res, nil
}

// DeliveryReconcile applies the delivery record's reconciliation transitions
// under the Epic's state lock: a landed attempt's slot clears (its token and
// the landed identity stay), an intent whose claim is no longer held is
// dropped, and the publication_in_flight reservation clears once the claim is
// voided or done and no attempt is in flight. A dispatched attempt is left
// for its remote outcome.
func (e Env) DeliveryReconcile(ctx context.Context, getenv func(string) string, r DeliveryReconcileRequest) (DeliveryPublicationResult, error) {
	op, err := e.deliveryOp(getenv, r.Session, r.Hub, CapDeliveryClaim)
	if err != nil {
		return DeliveryPublicationResult{}, err
	}
	res := DeliveryPublicationResult{SessionID: r.Session, OpID: r.OpID, DryRun: r.DryRun}
	if _, err := e.deliveryLifecycle(op, r.Session); err != nil {
		return res, err
	}
	st0, _, err := e.Store.EpicStateOf(r.Session)
	if err != nil {
		return res, err
	}
	now := e.Now().UTC()
	apply := func(st *store.EpicState) error {
		if reconcilePublication(st) {
			res.Changed = true
		}
		after := publicationResult(r.Session, *st, r.OpID, r.DryRun)
		after.Replayed, after.Changed = res.Replayed, res.Changed
		res = after
		return nil
	}
	if err := e.deliveryTransition(ctx, r.Session, now, st0, r.DryRun, apply); err != nil {
		return res, err
	}
	return res, nil
}

// deliveryCommitHook runs right after a delivery transition commits and
// before its result is built (a seam for a test that interleaves another act
// with it).
var deliveryCommitHook func()

// deliveryTransition runs apply in the Epic's state commit (or, for a dry
// run, on a copy of the record read before).
func (e Env) deliveryTransition(ctx context.Context, session string, at time.Time, st0 store.EpicState, dryRun bool, apply func(*store.EpicState) error) error {
	if !dryRun {
		_, err := e.Store.CommitEpicState(ctx, session, at, apply)
		if err == nil && deliveryCommitHook != nil {
			deliveryCommitHook()
		}
		return err
	}
	st, err := cloneEpicState(st0)
	if err != nil {
		return err
	}
	return apply(&st)
}
