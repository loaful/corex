package store

import (
	"encoding/json/jsontext"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/loaful/corex/internal/core"
)

// A delivery claim is an Epic's claim on landing its verified hand-back: one
// seat's, under the hand-back and grant head it was taken against, and the
// work epoch of the Epic's occurrences when it was taken. While a claim
// stands and still matches the Epic's hand-back and grant head, a publication
// is in flight (DeliveryInFlight): no second seat claims the delivery, it
// reconciles with the remote instead. A later amendment, a new hand-back, or
// a takeover of the Epic makes the claim match no longer, so it stands for
// nothing.
type DeliveryClaim struct {
	SessionID string `json:"session_id"`
	// Seat is the seat that claimed the delivery; EpicSeat is the seat that
	// owned the Epic when it did, which a takeover changes.
	Seat           string      `json:"seat,omitempty"`
	EpicSeat       string      `json:"epic_seat,omitempty"`
	Handle         core.Handle `json:"handle,omitempty"`
	OpID           string      `json:"op_id,omitempty"`
	WorkEpoch      int64       `json:"work_epoch"`
	HandBackSeq    int         `json:"hand_back_seq"`
	HandBackDigest string      `json:"hand_back_digest"`
	GrantRevision  int         `json:"grant_revision"`
	GrantSHA256    string      `json:"grant_sha256,omitempty"`
	State          string      `json:"state"`
	At             time.Time   `json:"at"`
	// Unknown is what a later corex wrote here (unknown.go).
	Unknown jsontext.Value `json:",embed"`
}

// DeliveryInFlight is the state of a delivery claim whose publication is in
// flight: the claim stands, and no second one is taken while it does.
const DeliveryInFlight = "publication_in_flight"

func (p Paths) deliveryClaimPath(id string) string {
	return filepath.Join(p.SessionDir(id), "delivery.json")
}

// DeliveryClaim reads the delivery claim of the Epic session id; ok is false
// when it has none.
func (s Store) DeliveryClaim(id string) (DeliveryClaim, bool, error) {
	var c DeliveryClaim
	ok, err := readJSON(s.P.deliveryClaimPath(id), &c)
	return c, ok, err
}

// PutDeliveryClaim records c as its session's delivery claim.
func (s Store) PutDeliveryClaim(c DeliveryClaim) error {
	if c.SessionID == "" {
		return errors.New("a delivery claim needs its Epic's session")
	}
	return writeJSON(s.P.deliveryClaimPath(c.SessionID), c)
}

// EndDeliveryClaim drops the delivery claim of the Epic session id, if it has
// one.
func (s Store) EndDeliveryClaim(id string) error {
	if err := os.Remove(s.P.deliveryClaimPath(id)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
