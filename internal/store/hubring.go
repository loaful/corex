package store

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/loaful/corex/internal/core"
)

// The Hub's ring store: one record per ring of a Hub inbox entry, apart
// from hub notify's notifications/ (an outside producer's event ids), so
// no event id an outside producer picks can settle or block a ring.
//
//   - hub-ring/<sha256(hub key)>/meta.json: the Hub's HubRingMeta.
//   - hub-ring/<sha256(hub key)>/waiting.json: the seqs of the entries that
//     still wait to be heard (HubWaits). A file of its own, since an older
//     version's watcher rewrites meta.json with the fields it knows.
//   - hub-ring/<sha256(hub key)>/rings/<sha256(seq, dedupe key)>.json: one
//     HubRing per entry rung.
//
// Callers hold LockNotify while they read a record to decide and write it.

func (p Paths) hubRingDir(hub core.HubKey) string {
	sum := sha256.Sum256([]byte(hub))
	return filepath.Join(p.Extensions(), "hub-ring", hex.EncodeToString(sum[:16]))
}

// HubRingMeta is a Hub's ring store's bounds. Cutoff is the last inbox seq
// before the store existed: a sweep never rings an entry at or before it,
// so the history an older version kept is not rung again. SettledThrough is
// the last seq through which every entry after Cutoff is settled (rung,
// suppressed, or silent) or listed as waiting (HubWaits), where a sweep
// starts reading: one entry nobody hears holds back none after it.
type HubRingMeta struct {
	Hub            core.HubKey `json:"hub"`
	Cutoff         int64       `json:"cutoff"`
	SettledThrough int64       `json:"settled_through"`
	CreatedAt      time.Time   `json:"created_at"`
}

// From is the seq a sweep reads after.
func (m HubRingMeta) From() int64 { return max(m.Cutoff, m.SettledThrough) }

// RingTarget is the personal agent a ring was posted to, pinned: its handle
// and the lease it ran under, so a retry reconciles that mailbox and that
// lease only.
type RingTarget struct {
	Handle     core.Handle `json:"handle"`
	Epoch      int64       `json:"epoch"`
	Server     string      `json:"server"`
	SessionID  string      `json:"session_id"`
	Generation int         `json:"generation,omitempty"`
	Role       string      `json:"role"`
}

// At reports whether t is the agent at where it is placed now, whatever lease
// it runs: mail sent to t is shown to it. A copy sent to an earlier placement
// is fenced from it (Record.Generation).
func (t RingTarget) At(at core.Endpoint) bool {
	return t.Handle == at.Handle && t.Server == at.Server && t.SessionID == at.SessionID && t.Generation == at.Generation
}

// RingSend is one post of a ring: its pinned target and the provenance
// token its message carries, then the message id once amq gave it.
// Clean marks a post its writer saw return with no id and no copy at the
// target (amq's child reaped): nothing was delivered, so it may be posted
// again.
type RingSend struct {
	Target    RingTarget `json:"target"`
	Token     string     `json:"token"`
	MessageID string     `json:"message_id,omitempty"`
	Clean     bool       `json:"clean,omitempty"`
	At        time.Time  `json:"at"`
}

// Ring states (HubRing.State).
const (
	RingNone       = ""
	RingAttempted  = "attempted"
	RingClean      = "clean"
	RingDelivered  = "delivered"
	RingSuppressed = "suppressed"
)

// Suppression reasons (HubRing.Suppressed).
const (
	RingOwnProposal  = "own_proposal"
	RingEpicClosed   = "epic_closed"
	RingClientDriven = "client_driven"
	// RingProgress: an answer to a message that only informs, while the project it
	// was sent to has a Coordinator. An earlier corex kept a word on the way to a
	// task's sender so too, and those stay silent.
	RingProgress = "progress"
)

// HubRing is the ring of one Hub inbox entry: suppressed with a reason, or
// its sends, the last of which is the ring's state. A ring its target left
// unread gets a send to the Epic's next owner; Sends never names one
// placement of a handle twice but for a clean post replaced. ShownAt is when
// the entry was shown on the user's desktop, which it is at most once; it is
// written after the desktop took the notice, so a notice that failed never
// counts as shown.
type HubRing struct {
	Hub        core.HubKey `json:"hub"`
	Seq        int64       `json:"seq"`
	DedupeKey  string      `json:"dedupe_key"`
	Suppressed string      `json:"suppressed,omitempty"`
	Sends      []RingSend  `json:"sends,omitempty"`
	// Seat is the channel seat the Hub's journal keeps the entry's event for:
	// a channel seat has no mailbox and no pane. SeatedAt is when the entry
	// counted as heard by it: the event was kept and the seat could hear;
	// zero while the seat cannot.
	Seat     core.Seat `json:"seat,omitempty"`
	SeatedAt time.Time `json:"seated_at,omitzero"`
	// OwedAt is when the user was first owed the entry while an endpoint could
	// still tell them: what the desktop waits for that endpoint is counted from
	// it, whichever endpoints are chosen in between.
	OwedAt  time.Time `json:"owed_at,omitzero"`
	ShownAt time.Time `json:"shown_at,omitzero"`
}

// State is r's state: suppressed, else its last send's (attempted while it
// has no message id, clean, delivered), else none.
func (r HubRing) State() string {
	switch {
	case r.Suppressed != "":
		return RingSuppressed
	case !r.SeatedAt.IsZero():
		return RingDelivered
	case len(r.Sends) == 0:
		return RingNone
	}
	last := r.Sends[len(r.Sends)-1]
	switch {
	case last.MessageID != "":
		return RingDelivered
	case last.Clean:
		return RingClean
	}
	return RingAttempted
}

// Last is r's last send; ok is false with none.
func (r HubRing) Last() (RingSend, bool) {
	if len(r.Sends) == 0 {
		return RingSend{}, false
	}
	return r.Sends[len(r.Sends)-1], true
}

// hubRingPath names the record of the entry seq, dedupeKey: the key comes
// from a producer, so it never becomes a path.
func (s Store) hubRingPath(hub core.HubKey, seq int64, dedupeKey string) string {
	sum := sha256.Sum256([]byte(strconv.FormatInt(seq, 10) + "\x00" + dedupeKey))
	return filepath.Join(s.P.hubRingDir(hub), "rings", hex.EncodeToString(sum[:])+".json")
}

// HubRingMeta reads hub's ring store's bounds; ok is false before the
// store exists.
func (s Store) HubRingMeta(hub core.HubKey) (m HubRingMeta, ok bool, err error) {
	ok, err = readJSON(filepath.Join(s.P.hubRingDir(hub), "meta.json"), &m)
	if err == nil && ok && m.Hub != hub {
		return HubRingMeta{}, false, fmt.Errorf("the ring store of %s records the Hub %s", hub, m.Hub)
	}
	return m, ok, err
}

// EnsureHubRingMeta reads hub's ring store's bounds, creating the store
// with cutoff when it does not exist; the caller holds LockNotify.
func (s Store) EnsureHubRingMeta(hub core.HubKey, cutoff int64, now time.Time) (HubRingMeta, error) {
	if hub == "" {
		return HubRingMeta{}, errors.New("a ring store needs its Hub")
	}
	m, ok, err := s.HubRingMeta(hub)
	if err != nil || ok {
		return m, err
	}
	m = HubRingMeta{Hub: hub, Cutoff: max(cutoff, 0), CreatedAt: now.UTC()}
	return m, writeJSON(filepath.Join(s.P.hubRingDir(hub), "meta.json"), m)
}

// SettleHubRings advances hub's SettledThrough to seq (never back); the
// caller holds LockNotify.
func (s Store) SettleHubRings(hub core.HubKey, seq int64) error {
	m, ok, err := s.HubRingMeta(hub)
	if err != nil || !ok || seq <= m.SettledThrough {
		return err
	}
	m.SettledThrough = seq
	return writeJSON(filepath.Join(s.P.hubRingDir(hub), "meta.json"), m)
}

// hubWaits is waiting.json.
type hubWaits struct {
	Hub  core.HubKey `json:"hub"`
	Seqs []int64     `json:"seqs"`
}

func (s Store) hubWaitsPath(hub core.HubKey) string {
	return filepath.Join(s.P.hubRingDir(hub), "waiting.json")
}

// HubWaits is the seqs of hub's entries that still wait to be heard, in
// order; none before the first waits.
func (s Store) HubWaits(hub core.HubKey) ([]int64, error) {
	var w hubWaits
	ok, err := readJSON(s.hubWaitsPath(hub), &w)
	if err == nil && ok && w.Hub != hub {
		return nil, fmt.Errorf("the waiting entries of %s record the Hub %s", hub, w.Hub)
	}
	return w.Seqs, err
}

// SetHubWait lists hub's entry seq as waiting, or no longer; the caller
// holds LockNotify.
func (s Store) SetHubWait(hub core.HubKey, seq int64, waits bool) error {
	seqs, err := s.HubWaits(hub)
	if err != nil {
		return err
	}
	i, listed := slices.BinarySearch(seqs, seq)
	switch {
	case waits == listed:
		return nil
	case waits:
		seqs = slices.Insert(seqs, i, seq)
	default:
		seqs = slices.Delete(seqs, i, i+1)
	}
	return writeJSON(s.hubWaitsPath(hub), hubWaits{Hub: hub, Seqs: seqs})
}

// HubRing reads the ring of hub's entry seq, dedupeKey; ok is false when it
// was never rung. An unreadable record is an error: reading it as absent
// would ring the entry twice.
func (s Store) HubRing(hub core.HubKey, seq int64, dedupeKey string) (r HubRing, ok bool, err error) {
	path := s.hubRingPath(hub, seq, dedupeKey)
	ok, err = readJSON(path, &r)
	if err != nil || !ok {
		return HubRing{}, false, err
	}
	if r.Hub != hub || r.Seq != seq || r.DedupeKey != dedupeKey {
		return HubRing{}, false, fmt.Errorf("%s records entry %d (%q) of %s, not %d (%q) of %s", path, r.Seq, r.DedupeKey, r.Hub, seq, dedupeKey, hub)
	}
	return r, true, nil
}

// PutHubRing writes r, replacing the record of its entry; the caller holds
// LockNotify.
func (s Store) PutHubRing(r HubRing) error {
	if r.Hub == "" || r.Seq <= 0 || r.DedupeKey == "" {
		return errors.New("a ring needs its Hub, seq, and dedupe key")
	}
	return writeJSON(s.hubRingPath(r.Hub, r.Seq, r.DedupeKey), r)
}

// HubRings reads every ring of hub, taking no lock, in no order. A record
// it cannot read is an error.
func (s Store) HubRings(hub core.HubKey) ([]HubRing, error) {
	dir := filepath.Join(s.P.hubRingDir(hub), "rings")
	ents, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []HubRing
	for _, d := range ents {
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".json") {
			continue
		}
		var r HubRing
		if _, err := readJSON(filepath.Join(dir, d.Name()), &r); err != nil {
			return nil, err
		}
		if r.Hub != hub {
			return nil, fmt.Errorf("%s records a ring of %s", d.Name(), r.Hub)
		}
		out = append(out, r)
	}
	return out, nil
}
