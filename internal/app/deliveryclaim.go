package app

import (
	"context"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// The delivery claim: one Control-Plane seat's claim on landing an Epic's
// verified hand-back. Under LockEpicLifecycle the claim verifies the grant
// chain and the hand-back it names — a closed or closing Epic is refused
// before the hand-back is judged at all — requires the hand-back to have been
// verified against the grant's head revision, and takes the Epic's
// publication_in_flight mutex against a second claim. A claim that no longer
// matches the Epic's hand-back, grant head, or owner stands for nothing: an
// amendment, a new hand-back, or a takeover ends it.

// DeliveryClaimRequest is what `corex epic delivery-claim` asks: the Epic, the
// hand-back it lands, and, on an automated path, the work epoch the claim is
// taken under.
type DeliveryClaimRequest struct {
	Session        string
	Hub            string
	ExpectedSeq    int
	ExpectedDigest string
	// WorkEpoch is the work epoch the claim is taken under: the occurrence's
	// as it stands (the highest of the Epic's). Required of a seat (an
	// automated path); the user's own shell may omit it, and takes the epoch
	// as it stands.
	WorkEpoch *int64
	OpID      string
	DryRun    bool
}

// DeliveryClaimResult is the claim taken.
type DeliveryClaimResult struct {
	SessionID      string    `json:"session_id"`
	Seat           core.Seat `json:"seat,omitempty"`
	Handle         string    `json:"handle,omitempty"`
	State          string    `json:"state"`
	WorkEpoch      int64     `json:"work_epoch"`
	HandBackSeq    int       `json:"hand_back_seq"`
	HandBackDigest string    `json:"hand_back_digest"`
	GrantRevision  int       `json:"grant_revision"`
	GrantSHA256    string    `json:"grant_sha256,omitempty"`
	OpID           string    `json:"op_id,omitempty"`
	Replayed       bool      `json:"replayed,omitempty"`
	Changed        bool      `json:"changed"`
	DryRun         bool      `json:"dry_run,omitempty"`
}

// deliveryEpoch is the Epic's work epoch: the highest an escalation reached
// over its occurrences, 0 for an Epic none escalated.
func deliveryEpoch(st store.EpicState) int64 {
	var epoch int64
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

// deliveryClaimStands reports whether the claim c still names the Epic's
// hand-back, grant head, and owner as they stand: an amendment, a new
// hand-back, or a takeover of the Epic leaves it naming none of them.
func deliveryClaimStands(c store.DeliveryClaim, hb store.HandBack, head store.RevisionLink, owner core.Seat) bool {
	return c.HandBackSeq == hb.Seq && c.HandBackDigest == hb.Digest && c.GrantRevision == head.Revision &&
		c.GrantSHA256 == head.SHA256 && c.EpicSeat == string(owner)
}

// DeliveryClaim claims the delivery of an Epic's verified hand-back: a
// Control-Plane seat's alone, under LockEpicLifecycle. The Epic must be open
// (not closed, not closing), the grant chain must hold, the hand-back must be
// the published one, verified against the grant's head revision, and the work
// epoch the claim is taken under must still be the Epic's. While the claim
// stands the publication is in flight: a second claim is refused
// publication_in_flight, and the same request again (same op id) is replayed.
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
	lc, hasLC, err := e.Store.EpicLifecycle(r.Session)
	if err != nil {
		return res, err
	}
	if !hasLC {
		return res, refusal(fault.NotFound, "no_epic", "%s is no Epic corex knows: it has no lifecycle", r.Session).With("kind", "session")
	}
	// A seat of a Hub claims the delivery of its own Hub's Epics alone: the
	// Epic's lifecycle names the Hub the seat speaks for. (A channel seat's
	// target is checked by authorizeEpic the same way; a pane personal
	// agent's link checks are this command's own.)
	if dir, ok := op.seatHub(); ok && (lc.Hub == "" || !sameHubDir(lc.Hub.Dir(), dir)) {
		return res, refusal(fault.PermissionDenied, "refused", "%s speaks for the Hub %s, and %s is no Epic of it", op.Seat(), dir, r.Session)
	}
	if lc.State == store.EpicClosed {
		return res, refusal(fault.Conflict, "epic_closed", "%s is closed: there is nothing to deliver", r.Session)
	}
	if _, closing, err := e.Store.ClosingOf(r.Session); err != nil {
		return res, err
	} else if closing {
		return res, refusal(fault.Conflict, "epic_closing", "%s is closing: its delivery is no longer claimed, only finished", r.Session)
	}
	if err := e.refuseStaleHandBack(r.Session, HandBackPin{Seq: r.ExpectedSeq, Digest: r.ExpectedDigest}); err != nil {
		return res, err
	}
	chain, hasChain, err := e.Store.GrantChain(r.Session)
	if err != nil {
		return res, err
	}
	if !hasChain {
		return res, refusal(fault.FailedPrecondition, "no_grant", "%s has no grant: there is no revision its hand-back was verified against", r.Session)
	}
	if !chain.OK {
		return res, refusal(fault.Conflict, "grant_chain_broken", "the grant chain of %s does not hold: the delivery is not claimed on it", r.Session)
	}
	head := chain.Head()
	hb, hasHB, err := e.Store.HandBack(r.Session)
	if err != nil {
		return res, err
	}
	if !hasHB {
		return res, refusal(fault.Conflict, "no_hand_back", "%s has no hand-back to deliver", r.Session)
	}
	if rev := hb.DeclaredRevision(); rev != head.Revision {
		return res, refusal(fault.Conflict, "stale_hand_back", "the Epic's hand-back was verified against grant r%d, and the grant's head is r%d: the lead verifies DONE WHEN under r%d and hands back again", rev, head.Revision, head.Revision).
			With("head_revision", head.Revision).With("hand_back_revision", rev).With("hand_back_seq", hb.Seq)
	}
	st, ok, err := e.Store.EpicStateOf(r.Session)
	if err != nil {
		return res, err
	}
	epoch := int64(0)
	if ok {
		epoch = deliveryEpoch(st)
	}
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
	owner := epicOwnerSeat(lc)
	cur, has, err := e.Store.DeliveryClaim(r.Session)
	if err != nil {
		return res, err
	}
	if has && deliveryClaimStands(cur, hb, head, owner) {
		if cur.OpID != "" && cur.OpID == r.OpID && cur.WorkEpoch == epoch {
			res.State, res.Seat, res.Handle, res.Replayed = cur.State, core.Seat(cur.Seat), string(cur.Handle), true
			return res, nil
		}
		return res, refusal(fault.Conflict, "publication_in_flight", "the delivery of %s is in flight: %s claimed it (publication_in_flight)", r.Session, cur.Seat).
			With("owner", cur.Seat).With("op_id", cur.OpID)
	}
	if r.DryRun {
		res.State = store.DeliveryInFlight
		return res, nil
	}
	c := store.DeliveryClaim{SessionID: r.Session, Seat: string(op.Seat()), EpicSeat: string(owner), Handle: op.By(), OpID: r.OpID, WorkEpoch: epoch,
		HandBackSeq: hb.Seq, HandBackDigest: hb.Digest, GrantRevision: head.Revision, GrantSHA256: head.SHA256,
		State: store.DeliveryInFlight, At: e.Now().UTC()}
	if err := e.Store.PutDeliveryClaim(c); err != nil {
		return res, err
	}
	res.State, res.Changed = store.DeliveryInFlight, true
	return res, nil
}
