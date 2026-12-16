package app

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/loaful/corex/internal/rex"
)

// streamLook is how long one Rex read of a stream may take: half a
// heartbeat, at most 4 s.
func streamLook(ticks StreamTicks) time.Duration {
	return min(ticks.Heartbeat/2, 4*time.Second)
}

// lookTerm bounds a stream's Rex reads one call at a time. Each read
// answers within look, or fails as having run out, and the caller does not
// wait for the call past that: rex's client can outlast its context while
// a child holds its output open. layout bounds the reads a stream needs to
// start (the session list, a session's blocks); 0 leaves them to the
// caller's context. ranOut records that a read ran out, so a look that
// recovered from a failed optional read (a screen capture) still counts as
// failed. Every other call passes through.
type lookTerm struct {
	Terminal
	look, layout time.Duration
	ranOut       atomic.Bool
}

// lookEnv is e with its Rex reads bounded as lookTerm says.
func (e Env) lookEnv(layout, look time.Duration) Env {
	if e.Rex != nil {
		e.Rex = &lookTerm{Terminal: e.Rex, look: look, layout: layout}
	}
	if on := e.RexOn; on != nil {
		e.RexOn = func(server string) Terminal {
			t := on(server)
			if t == nil {
				return nil
			}
			return &lookTerm{Terminal: t, look: look, layout: layout}
		}
	}
	return e
}

// perLook is t with a record of its own of whether a read ran out, for one
// agent's look; t itself when it bounds nothing.
func perLook(t Terminal) Terminal {
	if lt, ok := t.(*lookTerm); ok {
		return &lookTerm{Terminal: lt.Terminal, look: lt.look, layout: lt.layout}
	}
	return t
}

// ranOut reports whether a bounded read of t ran out.
func ranOut(t Terminal) bool {
	lt, ok := t.(*lookTerm)
	return ok && lt.ranOut.Load()
}

type answer[T any] struct {
	v   T
	err error
}

func bounded[T any](ctx context.Context, t *lookTerm, d time.Duration, call func(context.Context) (T, error)) (T, error) {
	if d <= 0 {
		return call(ctx)
	}
	cctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	done := make(chan answer[T], 1)
	go func() {
		v, err := call(cctx)
		done <- answer[T]{v, err}
	}()
	var a answer[T]
	select {
	case a = <-done:
	case <-cctx.Done():
		select {
		case a = <-done: // it answered as the time ran out
		default:
			if ctx.Err() != nil {
				return a.v, ctx.Err()
			}
			t.ranOut.Store(true)
			return a.v, fmt.Errorf("rex did not answer within %s: %w", d, cctx.Err())
		}
	}
	if a.err != nil && cctx.Err() != nil && ctx.Err() == nil {
		t.ranOut.Store(true)
	}
	return a.v, a.err
}

func (t *lookTerm) ListSessions(ctx context.Context) ([]string, error) {
	return bounded(ctx, t, t.layout, t.Terminal.ListSessions)
}

func (t *lookTerm) ListBlocks(ctx context.Context, session string) ([]rex.Block, error) {
	return bounded(ctx, t, t.layout, func(ctx context.Context) ([]rex.Block, error) { return t.Terminal.ListBlocks(ctx, session) })
}

func (t *lookTerm) InspectSession(ctx context.Context, session string) (rex.Session, error) {
	return bounded(ctx, t, t.look, func(ctx context.Context) (rex.Session, error) { return t.Terminal.InspectSession(ctx, session) })
}

// rereadView rereads the layout sc covers, keeping what it can: a session
// whose layout cannot be read this time keeps the one prev has, and the
// others are read anew; a session the list no longer names is dropped, and
// a list that cannot be read keeps prev. Each failed read is returned.
func (e Env) rereadView(ctx context.Context, sc Scope, prev view) (view, []error) {
	ids := []string{sc.SessionID}
	if sc.Kind == ScopeAll {
		var err error
		if ids, err = e.Rex.ListSessions(ctx); err != nil {
			return prev, []error{fmt.Errorf("list the sessions: %w", err)}
		}
	}
	v := view{scope: sc}
	var errs []error
	for _, id := range ids {
		s, err := e.loadSession(ctx, sc.Server, id)
		if err != nil {
			errs = append(errs, fmt.Errorf("read the layout of %s: %w", id, err))
			var kept bool
			if s, kept = prev.session(id); !kept {
				continue
			}
		}
		v.sessions = append(v.sessions, s)
	}
	return v, errs
}

// session is the layout v holds of session id.
func (v view) session(id string) (Session, bool) {
	for _, s := range v.sessions {
		if s.id == id {
			return s, true
		}
	}
	return Session{}, false
}
