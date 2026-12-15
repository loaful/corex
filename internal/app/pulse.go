package app

import (
	"crypto/sha256"
	"encoding/hex"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// A session's pulse is what its view reports as current (ViewCursor.Pulse)
// and what the session's watcher reads attention from (watchAttention).

// sessionPulse is session key's pulse now: its agents other than the stealth
// ones, from their records, mailbox listings, health marks, and the
// session's recorded hand-back with its artifacts.
func (e Env) sessionPulse(key core.SessionKey) (core.SessionPulse, error) {
	recs, err := e.agents()
	if err != nil {
		return core.SessionPulse{}, err
	}
	hb, hasHB, err := e.Store.HandBack(key.SessionID)
	if err != nil {
		return core.SessionPulse{}, err
	}
	var p core.SessionPulse
	for _, r := range recs {
		if r.Server != key.Server || r.SessionID != key.SessionID || !core.RoleCaps(r.Role).Crew() {
			continue
		}
		m := core.PulseMember{Handle: r.Handle, Role: r.Role, Live: r.Live(), Task: r.Task, Retired: !r.Live() && r.departReason() == store.DepartRetired}
		if hasHB && hb.By == r.Handle {
			// The hand-back's digest folds in its artifacts' manifest, so a
			// revision of the artifacts alone changes the pulse too.
			sum := sha256.Sum256([]byte(numbered(hb).Digest))
			m.HandBack = hb.At.UTC().Format(time.RFC3339Nano) + "#" + hex.EncodeToString(sum[:4])
		}
		if m.LastMail, err = e.lastMail(r.Handle); err != nil {
			return p, err
		}
		if r.Live() {
			if m.Attention, err = e.attention(r); err != nil {
				return p, err
			}
		}
		p.Members = append(p.Members, m)
	}
	return p.Normalize(), nil
}

// lastMail is the newest message id h holds or sent; ids sort by time.
func (e Env) lastMail(h core.Handle) (string, error) {
	newest := ""
	for _, box := range []amq.Box{amq.BoxUnread, amq.BoxDrained, amq.BoxSent} {
		ids, err := amq.IDs(e.Paths.Root(), string(h), box)
		if err != nil {
			return "", err
		}
		if n := len(ids); n > 0 && ids[n-1] > newest {
			newest = ids[n-1]
		}
	}
	return newest, nil
}

// attention is what waits on someone in r's block: its own turn that ended in
// an error, its own run waiting on the human, a stall.
func (e Env) attention(r agent) ([]string, error) {
	out, _, err := e.attentionWithDeadline(r)
	return out, err
}

// attentionWithDeadline is attention, also returning the earliest future time
// when a currently-below-threshold BlockedSince mark will cross core.StuckFor
// and start emitting waiting_on_the_human (zero when none is pending).
func (e Env) attentionWithDeadline(r agent) (out []string, pendingBlocked time.Time, err error) {
	mark, err := e.Store.HealthMark(r.BlockID)
	if err != nil {
		return nil, time.Time{}, err
	}
	te, hasErr, err := e.Store.TurnError(r.Handle)
	if err != nil {
		return nil, time.Time{}, err
	}
	now := e.Now()
	at := func(what string, t time.Time) { out = append(out, what+"@"+t.UTC().Format(time.RFC3339)) }
	if hasErr && te.By == turnKey(r) {
		at("turn_error", te.At)
	}
	// Only a block held for core.StuckFor waits on the human; a shorter one is
	// a blip. It is the wait's age that says so, not whether the watchdog's
	// notice to the lead went out (tellBlocked), so a failed send hides no
	// wait from the Hub.
	if !mark.BlockedSince.IsZero() && mark.BlockedBy == turnKey(r) {
		if now.Sub(mark.BlockedSince) >= core.StuckFor {
			at("waiting_on_the_human", mark.BlockedSince)
		} else {
			pendingBlocked = mark.BlockedSince.Add(core.StuckFor)
		}
	}
	if !mark.LastStallAt.IsZero() && (mark.HealthBy == "" || mark.HealthBy == turnKey(r)) {
		at("stalled", mark.LastStallAt)
	}
	return out, pendingBlocked, nil
}
