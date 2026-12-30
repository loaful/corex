package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// The projection of an Epic's run state has one commit point: the Epic's state
// record (store.EpicState, sessions/<id>/state.json), whose revision and
// pending outbox every change of it is committed with. What the Epic's run
// state is — its lifecycle, its stop latch, its interventions — is therefore
// written there by the commands that change it, and the snapshot and the
// change stream read it from there alone. A fact recorded only in the
// lifecycle file or the stop latch would be one no consumer of the projection
// sees, and one a subscriber would never hear of.

// The events a lifecycle or stop change is noted with, for the Hubs the Epic
// is of.
const (
	epicEventStarted  = "epic_started"
	epicEventOpened   = "epic_opened"
	epicEventHanded   = "epic_handed_back"
	epicEventClosed   = "epic_closed"
	epicEventStopped  = "epic_stopped"
	epicEventResumed  = "epic_resumed"
	epicEventReplaced = "epic_replaced"
)

// epicEventOf is the event a lifecycle state is noted with.
func epicEventOf(state string) string {
	switch state {
	case store.EpicPartialStart:
		return epicEventStarted
	case store.EpicHandBack:
		return epicEventHanded
	case store.EpicClosed:
		return epicEventClosed
	}
	return epicEventOpened
}

// commitProjection commits what apply changes of the Epic's state record and
// publishes the change apply noted with it, for the Hubs the Epic is of. A
// record apply changes nothing of is not written and keeps its revision.
func (e Env) commitProjection(ctx context.Context, session string, at time.Time, targets []string, apply func(*store.EpicState, []string)) error {
	if targets == nil {
		var err error
		if targets, err = e.hubTargets(session); err != nil {
			return err
		}
	}
	st, err := e.Store.CommitEpicState(ctx, session, at, func(x *store.EpicState) error {
		apply(x, targets)
		return nil
	})
	if err != nil {
		return err
	}
	return e.publishPending(ctx, st)
}

// projectLifecycle commits lc as the Epic's lifecycle in its state record and
// notes it, when the record does not hold it already: the projection shows the
// lifecycle the record holds, so a lifecycle no commit recorded is one no
// consumer sees. removed says the Epic left the Hubs the change goes to (its
// close), which is a removal there.
func (e Env) projectLifecycle(ctx context.Context, lc store.EpicLifecycle, at time.Time, event string, removed bool) error {
	targets, err := e.hubTargets(lc.SessionID)
	if err != nil {
		return err
	}
	if removed {
		// The links are gone by the time a close is projected: every Hub the
		// Epic was of — its lifecycle's own and the grants the close archived
		// (ClosedLinks) — hears of the removal.
		add := func(d string) {
			if d != "" && !slices.Contains(targets, d) {
				targets = append(targets, d)
			}
		}
		if lc.Hub != "" {
			add(lc.Hub.Dir())
		}
		for _, l := range lc.ClosedLinks {
			if l.Hub != "" {
				add(l.Hub.Dir())
				continue
			}
			if key, err := e.hubOfSession(l.Personal.SessionID); err == nil && key != "" {
				add(key.Dir())
			}
		}
	}
	return e.commitProjection(ctx, lc.SessionID, at, targets, func(x *store.EpicState, targets []string) {
		if x.Lifecycle != nil && sameLifecycle(*x.Lifecycle, lc) {
			return
		}
		shown := lc
		x.Lifecycle = &shown
		kind := store.JournalUpsert
		if removed {
			kind = store.JournalRemove
		}
		x.Note(at, targets, store.Change{Kind: kind, Event: event})
	})
}

// projectStop commits the Epic's stop latch as it stands now, when the record
// does not say so already: a stop that began is `epic_stopped`, one that ended
// is `epic_resumed`. The latch itself stays where the writers read it
// (store.EpicStop); what this adds is the commit that makes it a change of the
// projection.
func (e Env) projectStop(ctx context.Context, session string, at time.Time) error {
	stop, stands, err := e.Store.EpicStop(session)
	if err != nil {
		return err
	}
	state, _, err := e.Store.EpicStateOf(session)
	if err != nil {
		return err
	}
	change, applies := stopChange(stands, stop, state.Stopped)
	if !applies {
		return nil
	}
	return e.commitProjection(ctx, session, at, nil, func(x *store.EpicState, targets []string) {
		if !stands {
			x.Stopped = nil
		} else {
			standing := stop
			x.Stopped = &standing
		}
		x.Note(at, targets, change)
	})
}

// stopChange is the change that takes the record from having held was to
// holding the standing stop (stop, stands), and whether it changes anything.
func stopChange(stands bool, stop store.EpicStop, was *store.EpicStop) (store.Change, bool) {
	switch {
	case stands && was == nil:
		return store.Change{Kind: store.JournalUpsert, Event: epicEventStopped}, true
	case !stands && was != nil:
		return store.Change{Kind: store.JournalUpsert, Event: epicEventResumed}, true
	case stands && (was.By != stop.By || !was.At.Equal(stop.At)):
		return store.Change{Kind: store.JournalUpsert, Event: epicEventReplaced}, true
	}
	return store.Change{}, false
}

// sameLifecycle reports whether a and b say the same of the Epic's lifecycle.
func sameLifecycle(a, b store.EpicLifecycle) bool {
	x, err := json.Marshal(a)
	if err != nil {
		return false
	}
	y, err := json.Marshal(b)
	if err != nil {
		return false
	}
	return bytes.Equal(x, y)
}

// reconcileProjection commits to the Epic's state record the lifecycle and
// stop a Hub's Epics have but their records do not: a projection commit that
// failed after the write it projects (the lifecycle file, the stop latch)
// leaves the record behind, and the Hub's sweep makes it good, so a consumer
// reading the snapshot never stays behind what the lifecycle and the latch
// say. A closed Epic's record that does not exist is left alone: no record
// was ever committed of it, and its close is history.
func (e Env) reconcileProjection(ctx context.Context, hub core.HubKey) {
	if hub == "" {
		return
	}
	lcs, err := e.Store.EpicLifecycles()
	if err != nil {
		fmt.Fprintf(Diagnostics, "reconcile the projection of %s: %v\n", hub, err)
		return
	}
	now := e.Now().UTC()
	for _, lc := range lcs {
		of, err := e.lifecycleOfHub(lc, hub.Dir())
		if err != nil {
			fmt.Fprintf(Diagnostics, "reconcile the projection of %s: %v\n", lc.SessionID, err)
			continue
		}
		if !of {
			continue
		}
		record, has, err := e.Store.EpicStateOf(lc.SessionID)
		if err != nil {
			fmt.Fprintf(Diagnostics, "reconcile the projection of %s: %v\n", lc.SessionID, err)
			continue
		}
		closed := lc.State == store.EpicClosed
		if (has || !closed) && (record.Lifecycle == nil || !sameLifecycle(*record.Lifecycle, lc)) {
			if err := e.projectLifecycle(ctx, lc, now, epicEventOf(lc.State), closed); err != nil {
				fmt.Fprintf(Diagnostics, "reconcile the lifecycle of %s: %v\n", lc.SessionID, err)
				continue
			}
		}
		if !closed || has {
			if err := e.projectStop(ctx, lc.SessionID, now); err != nil {
				fmt.Fprintf(Diagnostics, "reconcile the stop of %s: %v\n", lc.SessionID, err)
			}
		}
	}
}

// lifecycleOfHub reports whether the Epic the lifecycle lc is of belongs to
// the Hub directory dir: its lifecycle's Hub, a link that stands, or a grant
// a close archived.
func (e Env) lifecycleOfHub(lc store.EpicLifecycle, dir string) (bool, error) {
	if lc.Hub != "" && lc.Hub.Dir() == dir {
		return true, nil
	}
	for _, l := range lc.ClosedLinks {
		if l.Hub != "" && l.Hub.Dir() == dir {
			return true, nil
		}
	}
	links, err := e.linksToEpic(lc.SessionID)
	if err != nil {
		return false, err
	}
	for _, l := range links {
		if l.Hub != "" && l.Hub.Dir() == dir {
			return true, nil
		}
		if l.Hub == "" {
			if key, err := e.hubOfSession(l.Personal.SessionID); err == nil && key != "" && key.Dir() == dir {
				return true, nil
			}
		}
	}
	return false, nil
}
