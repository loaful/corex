package store

import (
	"encoding/json/jsontext"
	"time"

	"github.com/loaful/corex/internal/core"
)

// A delivery claim's states (DeliveryPublication.ClaimState): held while a
// seat holds the claim on landing the Epic's verified hand-back, voided when
// what it froze moved on (an amendment, a new hand-back, an escalation, a
// takeover, or the close fence), and done once the delivery landed.
const (
	DeliveryHeld   = "held"
	DeliveryVoided = "voided"
	DeliveryDone   = "done"
)

// A publication attempt's states (DeliveryPublication.Attempt): none before
// anything is written, intent for the durable pre-dispatch intent (no
// external effect is possible from it), dispatched once the dispatch fence is
// written before the external call (an external effect is possible from here
// on), landed and not_landed for the remote's authoritative outcome.
const (
	AttemptNone       = ""
	AttemptIntent     = "intent"
	AttemptDispatched = "dispatched"
	AttemptLanded     = "landed"
	AttemptNotLanded  = "not_landed"
)

// The remote's authoritative outcome of a dispatched attempt, as the record
// holds it while it is pending: the call is out and its answer is unknown (it
// may still apply).
const (
	RemotePending  = "pending"
	RemoteAccepted = "accepted"
	RemoteRejected = "rejected"
)

// PublicationInFlight is the state of a delivery whose publication is in
// flight: the reservation is held and no second claim is taken while it is.
const PublicationInFlight = "publication_in_flight"

// PubOutcomeLanded is the remote observation of the attempt: the delivery
// landed.
const PubOutcomeLanded = "landed"

// DeliveryKey names a delivery: the grant revision, the hand-back seq and
// digest it froze, and the work epoch it was taken in (zero for none).
type DeliveryKey struct {
	Revision int    `json:"revision,omitempty"`
	Seq      int    `json:"seq,omitempty"`
	Digest   string `json:"digest,omitempty"`
	Epoch    int64  `json:"epoch,omitempty"`
}

// Zero reports whether k names nothing.
func (k DeliveryKey) Zero() bool {
	return k.Revision == 0 && k.Seq == 0 && k.Digest == "" && k.Epoch == 0
}

// Same reports whether k and o name the same delivery.
func (k DeliveryKey) Same(o DeliveryKey) bool { return k == o }

// SameDelivery reports whether k and o name the same verified delivery
// identity — the grant revision and the hand-back — whatever the work epoch
// they were presented in: the identity that landed is never claimed or
// dispatched again.
func (k DeliveryKey) SameDelivery(o DeliveryKey) bool {
	return k.Revision == o.Revision && k.Seq == o.Seq && k.Digest == o.Digest
}

// DeliveryPublication is EpicState.Delivery: the Epic's delivery claim on
// landing its verified hand-back, the publication attempt, and the
// publication_in_flight reservation, committed with the Epic's state under
// LockEpicState so an escalation and a claim serialize in one transaction.
//
// The claim freezes the grant head, the hand-back, the work epoch, and the
// ownership (OwnerRev, EpicSeat) it was taken under; a held claim that no
// longer names what stands is void, so no stale worker may publish. The
// attempt separates the durable pre-dispatch intent (revocable: no external
// effect is possible from it) from the dispatch fence (written before the
// external call, never re-entered) and from the remote's authoritative
// outcome; an attempt already dispatched is reconciled, never dispatched
// again, and it keeps the reservation up across the claim's invalidation
// until its outcome is recorded.
type DeliveryPublication struct {
	// ClaimID is the claim's own token, fresh on every claim: a claim taken
	// again by the same seat under the same op id is another claim, and a
	// publication act names the claim it is taken under (claim_mismatch for
	// another).
	ClaimID    string      `json:"claim_id,omitempty"`
	ClaimState string      `json:"claim_state,omitempty"`
	Claim      DeliveryKey `json:"claim,omitempty"`
	// Seat is the seat that holds the claim, Handle the agent it ran as,
	// OpID the request that took it; OwnerRev and EpicSeat are the ownership
	// the claim was taken under (a takeover moves OwnerRev, and the claim
	// names no owner any more even when the same seat comes back).
	Seat   string      `json:"seat,omitempty"`
	Handle core.Handle `json:"handle,omitempty"`
	OpID   string      `json:"op_id,omitempty"`
	// Generation, Hub, and Incarnation pin the binding the claimant held the
	// claim at: a channel seat's endpoint binding (its generation in the Hub
	// of the endpoint), a pane seat's agent incarnation. A replay is the same
	// claimant at the same binding, a claim whose binding no longer stands is
	// void, and the claim's claimant alone writes the publication's intent and
	// its dispatch fence.
	Generation  int        `json:"generation,omitempty"`
	Hub         string     `json:"hub,omitempty"`
	Incarnation string     `json:"incarnation,omitempty"`
	OwnerRev    int64      `json:"owner_rev,omitempty"`
	EpicSeat    string     `json:"epic_seat,omitempty"`
	ClaimedAt   *time.Time `json:"claimed_at,omitempty"`
	Attempt     string     `json:"attempt,omitempty"`
	// AttemptID is the attempt's own token, fresh on every intent: the
	// dispatch fence and the remote's outcome are given for it, so a receipt
	// of an earlier attempt never settles a later one, and a delayed dispatch
	// of an earlier attempt fences nothing. AttemptOpID is the request that
	// wrote it, replayed under the claim's own token.
	AttemptID   string      `json:"attempt_id,omitempty"`
	AttemptOpID string      `json:"attempt_op_id,omitempty"`
	AttemptKey  DeliveryKey `json:"attempt_key,omitempty"`
	// RemoteOutcome is the remote's authoritative outcome of the dispatched
	// attempt: pending while the call is out, accepted or rejected once the
	// remote answered.
	RemoteOutcome string `json:"remote_outcome,omitempty"`
	// PubInFlight is the publication_in_flight reservation: no second claim
	// is taken while it stands.
	PubInFlight bool `json:"publication_in_flight,omitempty"`
	// PubOutcome is the remote observation of the attempt, Landed the
	// delivery identity (revision, seq, digest) that landed: the same
	// identity is never claimed or dispatched again, in any epoch.
	PubOutcome string      `json:"pub_outcome,omitempty"`
	Landed     DeliveryKey `json:"landed,omitempty"`
	// Unknown is what a later corex wrote here (unknown.go).
	Unknown jsontext.Value `json:",embed"`
}

// DeliveryHeld reports whether the publication holds a live claim.
func (p DeliveryPublication) Held() bool { return p.ClaimState == DeliveryHeld }
