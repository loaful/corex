package app

import (
	"context"
	"errors"
	"fmt"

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
	// loaded is true when Session was populated by loadSession for server.
	loaded bool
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

// loadSession reads the layout of session id on server. ListBlocks and
// InspectSession run concurrently; if ListBlocks fails, loadSession returns
// immediately to preserve rex.ErrNotFound handling, while InspectSession
// errors are ignored as display-only metadata.
func (e Env) loadSession(ctx context.Context, server, id string) (Session, error) {
	inspectCtx, cancelInspect := context.WithCancel(ctx)
	defer cancelInspect()

	type inspectResult struct {
		sess rex.Session
		err  error
	}
	inspectCh := make(chan inspectResult, 1)
	go func() {
		rs, err := e.Rex.InspectSession(inspectCtx, id)
		inspectCh <- inspectResult{sess: rs, err: err}
	}()

	blocks, err := e.Rex.ListBlocks(ctx, id)
	if err != nil {
		return Session{}, err
	}
	windowOf := make(map[string]string, len(blocks))
	tabs := map[string]string{}
	for _, b := range blocks {
		windowOf[b.ID] = b.WindowID
		tabs[b.WindowID] = ""
	}
	// Tab labels are for display; a session Rex cannot describe still has
	// its layout, and its tabs show by id.
	s := Session{server: server, id: id, windowOf: windowOf, tabs: tabs, loaded: true}
	if res := <-inspectCh; res.err == nil {
		for _, w := range res.sess.Windows {
			tabs[w.ID] = w.Label
		}
		s.label, s.described = res.sess.Label, true
	}
	return s, nil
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
// each follower tab of s to the agent left in it.
func (e Env) CollectSession(ctx context.Context, s Session) error {
	ferr := e.followMoves(ctx, s)
	parked, cerr := e.collectReporting(ctx, s.reconciles)
	err := errors.Join(ferr, cerr)
	on, oerr := e.envOn(s.server)
	if oerr != nil {
		return errors.Join(err, oerr)
	}
	refreshed := false
	if parked || !s.loaded {
		if fresh, lerr := on.loadSession(ctx, s.server, s.id); lerr == nil {
			s = fresh
			refreshed = true
		}
	}
	return errors.Join(err, on.followTabsChecked(ctx, s, !refreshed))
}

// followMoves records the session and window each agent's block is in now. A
// departure is told to the recorded session, so a record must not lag a move
// for longer than it takes someone to look. A block that left s's layout was
// closed or moved to another session (rex window move --to keeps its blocks
// and their agents running): Rex is asked where it is, before the lock, and
// a move is recorded unless the record changed meanwhile. A closed block is
// collect's to find; any other block outside s keeps its record.
func (e Env) followMoves(ctx context.Context, s Session) error {
	before, err := e.agents()
	if err != nil {
		return err
	}
	type away struct {
		rec agent
		to  rex.Block
	}
	left := map[core.Handle]away{}
	for _, r := range before {
		if _, placed := s.windowOf[r.BlockID]; !r.Live() || !s.recorded(r) || placed {
			continue
		}
		if to, moved := e.movedOut(ctx, s.server, r); moved {
			left[r.Handle] = away{rec: r, to: to}
		}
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
		if r.Server != s.server {
			continue
		}
		session, window := s.id, ""
		if a, ok := left[r.Handle]; ok {
			if !r.Live() || !samePlacement(r, a.rec) {
				continue
			}
			session, window = a.to.SessionID, a.to.WindowID
		} else {
			placed, ok := s.windowOf[r.BlockID]
			if !ok {
				continue
			}
			window = placed
		}
		if r.WindowID == window && r.SessionID == session {
			continue
		}
		if err := e.Store.Moved(r.Handle, session, window, e.Now()); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", r.Handle, err))
		}
	}
	return errors.Join(errs...)
}

// SuperviseSession brings back the dead wakers of the live agents s holds. The
// Stop hook cannot: an idle agent runs no hooks, so mail to it would wait unseen
// until the agent's next turn. `agent collect` runs it for its session.
func (e Env) SuperviseSession(ctx context.Context, s Session) error {
	ctx, cancel := context.WithTimeout(ctx, superviseFor)
	defer cancel()
	recs, err := e.agents()
	if err != nil {
		return err
	}
	var errs []error
	for _, r := range recs {
		if r.Live() && s.holds(r) {
			if err := e.ensureWaker(ctx, r); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", r.Handle, err))
			}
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
