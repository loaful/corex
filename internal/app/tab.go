package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/loaful/corex/internal/core"
)

// A Rex tab (window) is named by whoever the tab ledger (store.Tab) says owns
// it: a follower tab shows the pane label of the one agent in it, behind the
// project that agent holds, if any, and a tab the user renamed keeps its name. A
// crew is the Rex session's (store.SessionCrew), never a tab's. The ledger is
// best effort: a rename racing a split, or a user renaming a tab to the very
// label the adapter would give it, is not told apart.

// followBlockTab follows the tab block, on server, is in now (followTab). e
// is bound to server.
func (e Env) followBlockTab(ctx context.Context, server, block string) {
	blk, err := e.Rex.InspectBlock(ctx, block)
	if err != nil {
		fmt.Fprintf(Diagnostics, "read the tab of %s: %v\n", block, err)
		return
	}
	e.followTab(ctx, server, blk.SessionID, blk.WindowID)
}

// followTab brings window, a tab of session on server, to the pane label of
// the one agent of that server in it, beside any panes without an agent,
// when it is a follower tab (core.FollowTab). e is bound to server. Like a
// pane label it is advice: a failure is reported, and nothing else depends
// on it.
func (e Env) followTab(ctx context.Context, server, session, window string) {
	if session == "" || window == "" {
		return
	}
	s, err := e.loadSession(ctx, server, session)
	if err == nil {
		err = e.followTabs(ctx, s, window)
	}
	if err != nil {
		fmt.Fprintf(Diagnostics, "follow the tab %s: %v\n", window, err)
	}
}

// followTabs follows each window of s's layout (all of them when none is
// named).
func (e Env) followTabs(ctx context.Context, s Session, windows ...string) error {
	recs, err := e.agents()
	if err != nil {
		return err
	}
	if len(windows) == 0 {
		for w := range s.tabs {
			windows = append(windows, w)
		}
		slices.Sort(windows)
	}
	var errs []error
	for _, w := range windows {
		if err := e.followTabIn(ctx, s, w, recs); err != nil {
			errs = append(errs, fmt.Errorf("tab %s: %w", w, err))
		}
	}
	return errors.Join(errs...)
}

// followTabIn follows window by s's layout and the records recs.
func (e Env) followTabIn(ctx context.Context, s Session, window string, recs []agent) error {
	label := s.tabs[window]
	if label == "" { // Rex did not describe it
		return nil
	}
	var blocks []string
	for b, w := range s.windowOf {
		if w == window {
			blocks = append(blocks, b)
		}
	}
	want, project, agents := "", "", 0
	for _, r := range recs {
		if !r.Live() || r.Server != s.server || !slices.Contains(blocks, r.BlockID) {
			continue
		}
		agents++
		project = r.Project.Name
		want = core.PaneLabel(r.Handle, r.Role, r.Task)
		if r.holds(r.Project) {
			want = core.ProjectTabLabel(r.Project, r.Handle, r.Role, r.Task)
		} else if r.offProject() {
			if _, ok, err := e.appointed(r.Project); err != nil {
				return err
			} else if ok {
				want = core.ProjectTabLabel(r.Project, r.Handle, core.StandbyTab, r.Task)
			}
		} else if core.IsPersonal(r.Role) {
			want = core.HubTabLabel(r.Handle, r.Task)
		}
	}
	t, _, err := e.Store.Tab(window)
	if err != nil {
		return err
	}
	next, rename := core.FollowTab(t.State(), label, agents, want, project)
	record := func(state core.TabState) error {
		if state == t.State() {
			return nil
		}
		t.WindowID, t.SessionID, t.Mode, t.LastLabel = window, s.id, state.Mode, state.Last
		return e.Store.PutTab(t)
	}
	if rename != "" {
		// A busy Rex may rename the tab and answer too late. The ledger must
		// not then take the adapter's own label for a name the user gave: a
		// tab it did not know is recorded as a follower first, and the label
		// of one it knew is read again.
		if t.Mode == "" {
			if err := record(core.TabState{Mode: next.Mode, Last: label}); err != nil {
				return err
			}
		}
		if err := e.Rex.RenameWindow(ctx, window, rename); err != nil && !e.tabShows(ctx, s, window, rename) {
			return err
		}
	}
	return record(next)
}

// tabShows reports whether window of s shows label now. It has a second of
// its own: ctx may be what ended.
func (e Env) tabShows(ctx context.Context, s Session, window, label string) bool {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	now, err := e.loadSession(ctx, s.server, s.id)
	return err == nil && now.tabs[window] == label
}
