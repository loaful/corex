package app

import (
	"context"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
)

// An upgrade can leave wakers behind that the new binary would not start:
// one running an older amq (its image outdated), one whose saved target
// another injector wrote, or one whose agent is gone. `corex install
// setup` sweeps them in place (SweepWakers): each handle with a mailbox
// under the shared AMQ root has its waker brought to its lease, as every
// hook does for its own agent (followLease, under the handle's lock), so a
// live agent keeps exactly one current waker and a handle with no live
// lease keeps none. Only the wake lock changes: mail, receipts, and the
// mailbox itself stay as they are.

// sweepPerHandle bounds the sweep of one handle: amq wake check, retire,
// and start each take a second or so under load.
const sweepPerHandle = 15 * time.Second

// WakerSweep is what a sweep did, by handle.
type WakerSweep struct {
	// Kept: a live agent's waker, already current.
	Kept []core.Handle `json:"kept"`
	// Replaced: a live agent's waker started, repaired, or replaced with
	// the current one (an older amq image, another injector, a stale lock).
	Replaced []core.Handle `json:"replaced"`
	// Retired: a waker no live agent owns, stopped.
	Retired []core.Handle `json:"retired"`
	// Failed: a handle whose waker could not be settled, and why; the next
	// hook of its agent, or the next setup, tries again.
	Failed map[core.Handle]string `json:"failed,omitempty"`
}

// SweepWakers brings the waker of every handle with a mailbox under the AMQ
// root to its lease; a handle with neither a waker nor a live lease is
// left as it is.
func (e Env) SweepWakers(ctx context.Context) (WakerSweep, error) {
	sw := WakerSweep{Kept: []core.Handle{}, Replaced: []core.Handle{}, Retired: []core.Handle{}}
	boxes, err := mailboxDirs(e.Paths.Root())
	if err != nil {
		return sw, err
	}
	for _, b := range boxes {
		h := core.Handle(b)
		if !core.LooksLikeHandle(b) {
			continue
		}
		o, err := e.sweepOne(ctx, h)
		switch {
		case err != nil:
			sw.fail(h, err)
		case o.follows && o.decision == amq.DecisionKeep:
			sw.Kept = append(sw.Kept, h)
		case o.follows:
			sw.Replaced = append(sw.Replaced, h)
		case o.retired:
			sw.Retired = append(sw.Retired, h)
		}
	}
	return sw, nil
}

func (e Env) sweepOne(ctx context.Context, h core.Handle) (wakerOutcome, error) {
	ctx, cancel := context.WithTimeout(ctx, sweepPerHandle)
	defer cancel()
	unlock, err := e.Store.LockHandle(ctx, h)
	if err != nil {
		return wakerOutcome{}, err
	}
	defer unlock()
	return e.followLease(ctx, h)
}

func (sw *WakerSweep) fail(h core.Handle, err error) {
	if sw.Failed == nil {
		sw.Failed = map[core.Handle]string{}
	}
	sw.Failed[h] = err.Error()
}
