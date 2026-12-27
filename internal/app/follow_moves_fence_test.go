package app

import (
	"context"
	"testing"
	"time"

	"github.com/loaful/corex/internal/rex"
)

// A collector whose layout was read before its window moved does not write
// the session the window left back over the move another session's
// collector recorded meanwhile (formal/adopt-lease-fencing FINDINGS.md,
// Finding 3): the record, and its fence, stay where Rex shows the block.
func TestAStaleLayoutDoesNotWriteAMovedLeaseBack(t *testing.T) {
	e, term, _ := hubWorld(t)
	incumbent := plainIncumbent(t, e, term)
	ctx := context.Background()
	stale, err := e.SessionByID(ctx, "session:s")
	if err != nil {
		t.Fatal(err)
	}
	// rex window move --to session:u, and session:u's collector records it.
	term.mu.Lock()
	term.sessions["window:1"] = "session:u"
	term.mu.Unlock()
	to, err := e.SessionByID(ctx, "session:u")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.CollectSession(ctx, to); err != nil {
		t.Fatal(err)
	}
	moved := recordOf(t, e, incumbent.Handle)
	if moved.SessionID != "session:u" || moved.Fence.SessionID != "session:u" {
		t.Fatalf("setup: the move was not recorded: %+v fence %+v", moved.Place, moved.Fence)
	}
	// session:s's collector resumes with the layout it read before the move.
	if err := e.CollectSession(ctx, stale); err != nil {
		t.Fatal(err)
	}
	now := recordOf(t, e, incumbent.Handle)
	if !now.Live() || now.Place != moved.Place || !now.Fence.Equal(moved.Fence) {
		t.Errorf("the stale layout wrote the move back: place %+v fence %+v, want place %+v fence %+v", now.Place, now.Fence, moved.Place, moved.Fence)
	}
}

// inspectThenTerm runs then after InspectBlock read Rex and before it
// returns, so a test acts between followMoves' pre-lock look at a block and
// its write under the lifecycle lock.
type inspectThenTerm struct {
	*fakeTerm
	then func(block string)
}

func (i *inspectThenTerm) InspectBlock(ctx context.Context, id string) (rex.Block, error) {
	b, err := i.fakeTerm.InspectBlock(ctx, id)
	if i.then != nil {
		i.then(id)
	}
	return b, err
}

// A move recorded after followMoves looked at a block and before it takes
// the lifecycle lock wins: what followMoves saw is older than the record,
// so it writes nothing.
func TestAMoveRecordedWhileFollowMovesLooksIsKept(t *testing.T) {
	e, term, _ := hubWorld(t)
	incumbent := plainIncumbent(t, e, term)
	ctx := context.Background()
	// The block's tab moved within session:s: the record lags the layout,
	// so session:s's collector asks Rex where the block is.
	term.mu.Lock()
	term.windows["block:a"] = "window:2"
	term.mu.Unlock()
	s, err := e.SessionByID(ctx, "session:s")
	if err != nil {
		t.Fatal(err)
	}
	wrapped := &inspectThenTerm{fakeTerm: term}
	var moved bool
	wrapped.then = func(block string) {
		if block != "block:a" || moved {
			return
		}
		moved = true
		// Rex has answered session:s; the window now moves to session:u,
		// and session:u's collector records it first.
		term.mu.Lock()
		term.sessions["window:2"] = "session:u"
		term.mu.Unlock()
		unlock, err := e.Store.LockLifecycle(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
		if err := e.Store.Moved(incumbent.Handle, "session:u", "window:2", time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	e.Rex = wrapped
	e.RexOn = func(string) Terminal { return wrapped }
	if err := e.followMoves(ctx, s); err != nil {
		t.Fatal(err)
	}
	if !moved {
		t.Fatal("setup: followMoves never asked Rex about block:a")
	}
	now := recordOf(t, e, incumbent.Handle)
	if now.SessionID != "session:u" || now.WindowID != "window:2" || now.Fence.SessionID != "session:u" {
		t.Errorf("followMoves wrote over the move recorded meanwhile: place %+v fence %+v", now.Place, now.Fence)
	}
}
