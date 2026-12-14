package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// A Rex tab (window) is named by whoever the tab ledger (store.Tab) says owns
// it: a follower tab shows the pane label of the one agent in it, and a tab
// the user renamed keeps its name. A crew is the Rex session's
// (store.SessionCrew), never a tab's. The ledger is best effort: a rename
// racing a split, or a user renaming a tab to the very label the adapter
// would give it, is not told apart.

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
	return e.followTabsChecked(ctx, s, false, windows...)
}

// followTabsChecked follows each window of s's layout (all of them when none
// is named). When refreshOnChange is true, s was loaded before a collection
// pass and may carry stale tab labels or layout; before renaming any tab or
// updating the tab ledger, the session layout and labels are re-read once
// via loadSession and FollowTab is recomputed so a manual rename made in the
// meantime is preserved while steady-state ticks skip the extra loadSession.
func (e Env) followTabsChecked(ctx context.Context, s Session, refreshOnChange bool, windows ...string) error {
	recs, err := e.agents()
	if err != nil {
		return err
	}
	if len(windows) == 0 {
		for w := range s.tabs {
			windows = append(windows, w)
		}
		sort.Strings(windows)
	}
	refreshed := !refreshOnChange
	var errs []error
	for _, w := range windows {
		t, _, err := e.Store.Tab(w)
		if err != nil {
			errs = append(errs, fmt.Errorf("tab %s: %w", w, err))
			continue
		}
		next, rename, ok := planTabFollow(s, w, recs, t)
		if !ok || (rename == "" && next == t.State()) {
			continue
		}
		if !refreshed {
			fresh, lerr := e.loadSession(ctx, s.server, s.id)
			if lerr != nil {
				errs = append(errs, fmt.Errorf("tab %s: %w", w, lerr))
				return errors.Join(errs...)
			}
			freshRecs, rerr := e.agents()
			if rerr != nil {
				errs = append(errs, fmt.Errorf("tab %s: %w", w, rerr))
				return errors.Join(errs...)
			}
			s = fresh
			recs = freshRecs
			refreshed = true
			freshTab, _, terr := e.Store.Tab(w)
			if terr != nil {
				errs = append(errs, fmt.Errorf("tab %s: %w", w, terr))
				continue
			}
			t = freshTab
			next, rename, ok = planTabFollow(s, w, recs, t)
			if !ok || (rename == "" && next == t.State()) {
				continue
			}
		}
		if err := e.applyTabFollow(ctx, s, w, t, next, rename); err != nil {
			errs = append(errs, fmt.Errorf("tab %s: %w", w, err))
		}
	}
	return errors.Join(errs...)
}

// planTabFollow computes the next tab ledger state and optional rename for
// window given s's layout, the agent records recs, and the current ledger t.
func planTabFollow(s Session, window string, recs []agent, t store.Tab) (core.TabState, string, bool) {
	label := s.tabs[window]
	if label == "" { // Rex did not describe it
		return t.State(), "", false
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
	}
	next, rename := core.FollowTab(t.State(), label, agents, want)
	return next, rename, true
}

func (e Env) applyTabFollow(ctx context.Context, s Session, window string, t store.Tab, next core.TabState, rename string) error {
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
