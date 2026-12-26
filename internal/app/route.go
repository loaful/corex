package app

import (
	"context"
	"fmt"
	"time"

	"github.com/loaful/corex/internal/core"
)

// A Hub's personal agents share its Epics (C26): a doorbell no Epic owns
// (`hub notify`) rings whichever of them was last with the user (recency).
// An Epic's reports ring its owner alone (ringHub).

// TouchActivity records that the user spoke to personal agent rec now (its
// user-prompt-submit hook): what makes it the Hub's most recent. A failure
// only leaves the recency older, so it is reported, never returned.
func (e Env) touchActivity(ctx context.Context, rec agent) {
	if rec.Role != core.PersonalRole {
		return
	}
	if err := e.writeOccupied(ctx, rec, func() error { return e.Store.TouchActivity(rec.Handle, e.Now()) }); err != nil {
		fmt.Fprintf(Diagnostics, "record the activity of %s: %v\n", rec.Handle, err)
	}
}

// recency is when personal agent r was last known to be with the user: its
// last prompt, or when its lease was taken, whichever is later.
func (e Env) recency(r agent) time.Time {
	at := r.adoptedAt()
	if a, ok, err := e.Store.ActivityAt(r.Handle); err == nil && ok && a.After(at) {
		at = a
	}
	return at
}

// mostRecent is the candidate of the latest recency, ties going to the
// lexicographically first handle; ok is false with no candidate.
func (e Env) mostRecent(cands []agent) (best agent, ok bool) {
	var bestAt time.Time
	for _, r := range cands {
		at := e.recency(r)
		if !ok || at.After(bestAt) || at.Equal(bestAt) && r.Handle < best.Handle {
			best, bestAt, ok = r, at, true
		}
	}
	return best, ok
}
