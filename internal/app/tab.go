package app

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/loaful/corex/internal/core"
)

// A Rex tab (window) is named by whoever the tab ledger (store.Tab) says owns
// it: a follower tab shows the pane label of the one agent in it, behind the
// desk that agent holds, if any, and a tab the user renamed keeps its name. A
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
	want, agents := "", 0
	for _, r := range recs {
		if !r.Live() || r.Server != s.server || !slices.Contains(blocks, r.BlockID) {
			continue
		}
		agents++
		want = core.PaneLabel(r.Handle, r.Role, r.Task)
		if r.holds(r.Desk) {
			want = core.DeskTabLabel(r.Desk, want)
		}
	}
	t, _, err := e.Store.Tab(window)
	if err != nil {
		return err
	}
	next, rename := core.FollowTab(t.State(), label, agents, want)
	if rename != "" {
		if err := e.Rex.RenameWindow(ctx, window, rename); err != nil {
			return err
		}
	}
	if next == t.State() {
		return nil
	}
	t.WindowID, t.SessionID, t.Mode, t.LastLabel = window, s.id, next.Mode, next.Last
	return e.Store.PutTab(t)
}
