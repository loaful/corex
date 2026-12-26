package app

import (
	"context"
	"errors"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/rex"
)

const awaitEvery = 250 * time.Millisecond

// AwaitStartup waits for an outcome of the agent started in block, until ctx
// ends. It is addressed by a block id the caller already holds, so it reveals
// nothing beyond that block and works in any tab. kind is the harness the
// caller launched there, whose profile judges the screen before adoption; ""
// when nothing launched it (`agent await`), and then only a status naming
// its app identifies it: a quoted dialog on an unknown screen is never one.
// One core.StartupWatch judges every look of the wait, so a blocked status
// is reported only when it holds from one poll to the next.
func (e Env) AwaitStartup(ctx context.Context, block string, kind core.Kind) (core.Startup, error) {
	what := block
	if kind != "" {
		what = string(kind) + " in " + block
	}
	e.progress("waiting for %s to be adopted", what)
	start := time.Now()
	s, err := e.awaitStartup(ctx, block, kind)
	switch {
	case err != nil:
		e.progress("the wait for %s failed after %s", what, time.Since(start).Round(time.Second))
	case s.Status == core.StartupAdopted:
		e.progress("%s adopted as %s", what, s.Handle)
	default:
		e.progress("%s not adopted: %s after %s", what, s.Status, time.Since(start).Round(time.Second))
	}
	return s, err
}

// awaitStartup is AwaitStartup's wait, which reports nothing itself.
func (e Env) awaitStartup(ctx context.Context, block string, kind core.Kind) (core.Startup, error) {
	// The block is one of the bound server's: a record of another server's
	// block of the same id is not the agent started here.
	srv, err := e.Rex.Whoami(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return core.StartupTimedOut(), nil
		}
		return core.Startup{}, err
	}
	if srv.Endpoint == "" {
		return core.Startup{}, errors.New("the Rex server reports no endpoint, so the block's agent cannot be told from another server's")
	}
	at := Location{Server: srv.Endpoint, Block: block}
	var watch core.StartupWatch
	for {
		o, err := e.observeStartup(ctx, at, kind)
		if err != nil {
			if ctx.Err() != nil {
				return core.StartupTimedOut(), nil
			}
			return core.Startup{}, err
		}
		if s, done := watch.Look(o); done {
			return s, nil
		}
		if !sleep(ctx, e.awaitInterval()) {
			return core.StartupTimedOut(), nil
		}
	}
}

func (e Env) observeStartup(ctx context.Context, at Location, kind core.Kind) (core.StartupObservation, error) {
	var o core.StartupObservation
	block := at.Block
	rec, ok, err := e.agentIn(at)
	if err != nil {
		return o, err
	}
	if ok && rec.Live() {
		// The lease of a process that died, not released yet, tells nothing
		// of the agent started here since.
		if _, gone := incarnationGone(rec.Server, rec.lease.Incarnation); gone {
			ok = false
		}
	}
	if ok && rec.Adopted() {
		o.Handle = rec.Handle
		return o, nil
	}
	if _, _, err := e.Rex.Foreground(ctx, block); errors.Is(err, rex.ErrNotFound) {
		o.BlockGone = true
		return o, nil
	} else if err != nil {
		return o, err
	}
	var liveRec *agent
	if ok && rec.Live() {
		liveRec = &rec
	}
	snap, err := e.assessActivity(ctx, activityRequest{Agent: liveRec, Block: block, Kind: kind, Policy: FullScreen})
	if err != nil {
		return o, err
	}
	o.Activity = snap.Activity
	return o, nil
}
