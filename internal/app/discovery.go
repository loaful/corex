package app

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/rex"
)

// Session is a Rex session as its layout stands now, the boundary of
// discovery: the agents of one task, in any of its tabs. FindSession and
// SessionByID are the only ways to get one.
type Session struct {
	server string
	id     string
	// windowOf places every block of the session.
	windowOf map[string]string
	// tabs labels the session's windows.
	tabs map[string]string
	// label is the session's own label (an Epic's name); described is false
	// when Rex could not describe the session, so label says nothing.
	label     string
	described bool
}

// FindSession resolves the session block is in now. Discovery has no global
// fallback, so an unknown session is an error.
func (e Env) FindSession(ctx context.Context, block string) (Session, error) {
	srv, err := e.Rex.Whoami(ctx)
	if err != nil {
		return Session{}, err
	}
	blk, err := e.Rex.InspectBlock(ctx, block)
	if err != nil {
		return Session{}, err
	}
	if srv.Endpoint == "" || blk.SessionID == "" || blk.WindowID == "" && blk.Placement != "detached" {
		return Session{}, errors.New("cannot determine this Rex session")
	}
	return e.loadSession(ctx, srv.Endpoint, blk.SessionID)
}

// SessionByID resolves Rex session id on the Env's server.
func (e Env) SessionByID(ctx context.Context, id string) (Session, error) {
	srv, err := e.Rex.Whoami(ctx)
	if err != nil {
		return Session{}, err
	}
	if srv.Endpoint == "" {
		return Session{}, errors.New("the Rex server reports no endpoint")
	}
	return e.loadSession(ctx, srv.Endpoint, id)
}

// ID is the session's Rex id.
func (s Session) ID() string { return s.id }

// loadSession reads the layout of session id on server.
func (e Env) loadSession(ctx context.Context, server, id string) (Session, error) {
	blocks, err := e.Rex.ListBlocks(ctx, id)
	if err != nil {
		return Session{}, err
	}
	rs, err := e.Rex.InspectSession(ctx, id)
	return sessionOf(server, id, blocks, rex.Seen[rex.Session]{Value: rs, Read: err == nil}), nil
}

// sessionOf is the Session with these blocks, described by rs when Rex could
// describe it. Tab labels are for display; a session Rex cannot describe
// still has its layout, and its tabs show by id.
func sessionOf(server, id string, blocks []rex.Block, rs rex.Seen[rex.Session]) Session {
	s := Session{server: server, id: id, windowOf: make(map[string]string, len(blocks)), tabs: map[string]string{}}
	for _, b := range blocks {
		s.windowOf[b.ID] = b.WindowID
		s.tabs[b.WindowID] = ""
	}
	if rs.Read {
		for _, w := range rs.Value.Windows {
			s.tabs[w.ID] = w.Label
		}
		s.label, s.described = rs.Value.Label, true
	}
	return s
}

// recorded reports whether r's agent was last recorded here. A record is only
// as current as the last reconciliation of its session, so a moved agent's
// may be out of date.
func (s Session) recorded(r agent) bool {
	return r.Server == s.server && r.SessionID == s.id
}

// holds reports whether r belongs to this session: a live agent by the
// layout, a departed one, which has no block to place, by its record.
func (s Session) holds(r agent) bool {
	if r.Live() {
		_, placed := s.windowOf[r.BlockID]
		return r.Server == s.server && placed
	}
	return s.recorded(r)
}

// reconciles reports whether collecting in this session covers r: everything
// it holds, and an agent recorded here whose block left the session's layout.
// That block closed or moved to another session; collectOne tells which.
func (s Session) reconciles(r agent) bool {
	_, placed := s.windowOf[r.BlockID]
	return s.holds(r) || (s.recorded(r) && !placed)
}

// together reports whether a and b were last recorded in the same Rex
// session: one session id on one server, since two servers may each have a
// session of the same id.
func together(a, b agent) bool { return a.SessionID != "" && a.sessionKey() == b.sessionKey() }

// placed reports whether r was recorded anywhere it can be told about.
func placed(r agent) bool { return r.SessionID != "" }

// tab is how agent list names window w: its label, else its id.
func (s Session) tab(w string) string {
	if l := s.tabs[w]; l != "" {
		return l
	}
	return w
}

// CollectSession reconciles records with Rex as Collect does, for s only,
// brings the records of s's agents up to date with its layout, and then
// each follower tab of s to the agent left in it. Like Collect it is
// housekeeping; ReconcileSession is the same for a caller that asked for it.
func (e Env) CollectSession(ctx context.Context, s Session) error {
	_, err := e.collectSession(ctx, s)
	return err
}

// ReconcileSession is CollectSession as Reconcile is Collect.
func (e Env) ReconcileSession(ctx context.Context, s Session) error {
	unseen, err := e.collectSession(ctx, s)
	return errors.Join(err, unseen)
}

func (e Env) collectSession(ctx context.Context, s Session) (unseen, err error) {
	moved := e.followMoves(ctx, s)
	unseen, err = e.collect(ctx, s.reconciles)
	err = errors.Join(moved, err)
	on, oerr := e.envOn(s.server)
	if oerr != nil {
		return unseen, errors.Join(err, oerr)
	}
	if fresh, lerr := on.loadSession(ctx, s.server, s.id); lerr == nil {
		s = fresh
	}
	return unseen, errors.Join(err, on.followTabs(ctx, s))
}

// PlanCollectSession is what CollectSession would do now with s's records
// (CollectPlan); the moves it would record and the follower tabs it would
// bring along are not part of it.
func (e Env) PlanCollectSession(ctx context.Context, s Session) (CollectPlan, error) {
	return e.planCollect(ctx, s.reconciles)
}

// followMoves records the session and window each agent's block is in now. A
// departure is told to the recorded session, so a record must not lag a move
// for longer than it takes someone to look. s's layout, read before this
// runs, only says which records to look at: one whose block left it (closed,
// or moved to another session: rex window move --to keeps its blocks and
// their agents running), and one whose block it places elsewhere than the
// record does. Each is looked up in Rex after the records are read, before
// the lock, and written under the lock only while the record is still the
// one read (unmoved): a move recorded meanwhile, by another session's
// collector, is newer than what this one saw and is never written back. A
// closed block is collect's to find; any other block outside s keeps its
// record.
func (e Env) followMoves(ctx context.Context, s Session) error {
	before, err := e.agents()
	if err != nil {
		return err
	}
	type move struct {
		rec             agent
		session, window string
	}
	moves := map[core.Handle]move{}
	for _, r := range before {
		if r.Server != s.server {
			continue
		}
		window, placed := s.windowOf[r.BlockID]
		switch {
		case !placed:
			if !r.Live() || !s.recorded(r) {
				continue
			}
			if to, moved := e.movedOut(ctx, r); moved {
				moves[r.Handle] = move{rec: r, session: to.SessionID, window: to.WindowID}
			}
		case r.SessionID != s.id || r.WindowID != window:
			if b, in := e.blockIn(ctx, r, s.id); in {
				moves[r.Handle] = move{rec: r, session: s.id, window: b.WindowID}
			}
		}
	}
	if len(moves) == 0 {
		return nil
	}
	unlock, err := e.Store.LockLifecycle(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	recs, err := e.agents()
	if err != nil {
		return err
	}
	var errs []error
	for _, r := range recs {
		m, ok := moves[r.Handle]
		if !ok || !unmoved(r, m.rec) || r.SessionID == m.session && r.WindowID == m.window {
			continue
		}
		if err := e.Store.Moved(r.Handle, m.session, m.window, e.Now()); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", r.Handle, err))
		}
	}
	return errors.Join(errs...)
}

// blockIn is the block r's agent runs in, or last ran in, as Rex shows it
// now, when Rex shows it in session (detached there included); in is false
// when Rex cannot say or shows it elsewhere.
func (e Env) blockIn(ctx context.Context, r agent, session string) (b rex.Block, in bool) {
	on, err := e.rexOf(r.Server)
	if err != nil {
		return rex.Block{}, false
	}
	b, err = on.InspectBlock(ctx, r.BlockID)
	return b, err == nil && b.SessionID == session
}

// unmoved reports whether now, a record read under the lifecycle lock, is
// still read, the record followMoves looked up before the lock: a live one
// placed as read (samePlacement), or a departed one with the same last
// placement and fence.
func unmoved(now, read agent) bool {
	if read.Live() {
		return samePlacement(now, read)
	}
	return !now.Live() && now.Place == read.Place && now.Fence == read.Fence &&
		now.LastPlacement != nil && read.LastPlacement != nil && now.LastPlacement.Epoch == read.LastPlacement.Epoch
}

// SuperviseSession brings back the dead wakers of the live agents s holds. The
// Stop hook cannot: an idle agent runs no hooks, so mail to it would wait unseen
// until the agent's next turn. `agent collect` runs it for its session.
//
// It looks at every waker at once, with no lock held and all of ctx's time: a
// busy host may take seconds to answer for a healthy one, and an answer that
// never comes keeps no other agent waiting. Those not as their leases ask are
// brought back one at a time as the looks come in, each under its handle's
// lock, which the agent's own hook waits for, for no longer than superviseFor.
func (e Env) SuperviseSession(ctx context.Context, s Session) error {
	recs, err := e.agents()
	if err != nil {
		return err
	}
	recs = slices.DeleteFunc(recs, func(r agent) bool { return !r.Live() || !s.holds(r) })
	type look struct {
		i       int
		follows bool
		err     error
	}
	looks := make(chan look, len(recs))
	for i, r := range recs {
		go func() {
			follows, err := e.wakerFollows(ctx, r)
			looks <- look{i, follows, err}
		}()
	}
	errs := make([]error, len(recs))
	for range recs {
		l := <-looks
		err := l.err
		if err == nil && !l.follows {
			repair, cancel := context.WithTimeout(ctx, superviseFor)
			err = e.ensureWaker(repair, recs[l.i])
			cancel()
		}
		if err != nil {
			errs[l.i] = fmt.Errorf("%s: %w", recs[l.i].Handle, err)
		}
	}
	return errors.Join(errs...)
}

// SessionAgents projects the running agents s holds: agent list's rows. With all,
// the admin view, it adds the ones reserved for a resume and the agents
// the ordinary view does not list (RoleCaps: a personal agent). It
// reads records and mailboxes only.
func (e Env) SessionAgents(s Session, all bool) ([]core.Agent, error) {
	return e.sessionAgents(context.Background(), s, all, false)
}

// SessionAgentsObserved is SessionAgents with each live agent's activity
// observed: a full look (status and screen) per agent, so the projection's
// activity names the detect rule behind it. agent list takes it only when
// its caller asks for the activity field.
func (e Env) SessionAgentsObserved(ctx context.Context, s Session, all bool) ([]core.Agent, error) {
	return e.sessionAgents(ctx, s, all, true)
}

func (e Env) sessionAgents(ctx context.Context, s Session, all, observe bool) ([]core.Agent, error) {
	recs, err := e.agents()
	if err != nil {
		return nil, err
	}
	v := view{scope: Scope{Kind: ScopeSession, Server: s.server, SessionID: s.id}, sessions: []Session{s}}
	var held []agent
	for _, r := range recs {
		if v.holds(r) && (r.Live() || all) && (all || core.RoleCaps(r.Role).Listed) {
			held = append(held, r)
		}
	}
	var activity map[core.Handle]*core.ActivityObservation
	if observe {
		activity = e.observeActivity(ctx, held, FullScreen)
	}
	agents, err := e.observeAgents(v, held, activity)
	if err != nil {
		return nil, err
	}
	return core.Project(core.Observations{Agents: agents}).Agents, nil
}
