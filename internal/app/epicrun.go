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
	epicEventProgress = "epic_progress"
	epicEventObserved = "epic_observed"
	epicEventHealth   = "epic_health"
	epicEventGrant    = "epic_grant"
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
// publishes the change apply noted with it. apply gets the targets to note a
// change for, which it may replace (a close reaches the Hubs the Epic left).
// A record apply changes nothing of is not written and keeps its revision.
func (e Env) commitProjection(ctx context.Context, session string, at time.Time, apply func(*store.EpicState, []string) error) error {
	st, err := e.Store.CommitEpicState(ctx, session, at, func(x *store.EpicState) error {
		targets, err := e.hubTargets(session)
		if err != nil {
			return err
		}
		return apply(x, targets)
	})
	if err != nil {
		return err
	}
	return e.publishPending(ctx, st)
}

// projectLifecycle commits the Epic's lifecycle, as the store holds it, to its
// state record and notes it, when the record does not hold it already: the
// projection shows the lifecycle the record holds, so a lifecycle no commit
// recorded is one no consumer sees. The lifecycle is read again inside the
// commit, never a caller's copy: a sweep that read it before a close or a
// hand-back committed must not write the older lifecycle over the newer
// record, and a record that has said closed never goes back to open. A close
// — one the close wrote, one a replay finds, one the sweep reconciles — is
// one transition: every open intervention of the Epic is resolved closed, and
// the removal from every Hub the Epic was of is noted, in the same commit and
// so at the same revision.
func (e Env) projectLifecycle(ctx context.Context, session string, at time.Time) error {
	return e.commitProjection(ctx, session, at, func(x *store.EpicState, targets []string) error {
		lc, ok, err := e.Store.EpicLifecycle(session)
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
		closed := lc.State == store.EpicClosed
		if x.Lifecycle != nil && x.Lifecycle.State == store.EpicClosed && !closed {
			return nil
		}
		lifecycleSame := x.Lifecycle != nil && sameLifecycle(*x.Lifecycle, lc)
		if lifecycleSame && closed {
			return nil
		}
		// projectLifecycle seeds r1 origin grant metadata on opening; grant
		// revision advancement past r1 belongs solely to reconcileAmendments so
		// GrantRevision never publishes ahead of settling its approved
		// amendment and invalidated siblings.
		grantChanged := false
		if x.OriginContract == "" || x.GrantRevision == 0 {
			if g, ok, err := e.Store.Grant(session); err == nil && ok {
				if x.OriginContract == "" && (g.Contract != "" || g.ContractSHA256 != "") {
					x.OriginContract, x.OriginContractSHA256 = g.Contract, g.ContractSHA256
					grantChanged = true
				}
				if x.GrantRevision == 0 {
					x.GrantRevision = 1
					grantChanged = true
				}
			}
		}
		if lifecycleSame && !grantChanged {
			return nil
		}
		if lifecycleSame {
			x.Note(at, targets, store.Change{Kind: store.JournalUpsert, Event: epicEventGrant})
			return nil
		}
		if closed {
			// The links are gone by the time a close is projected: every Hub
			// the Epic was of — its lifecycle's own and the grants the close
			// archived (ClosedLinks) — hears of the removal.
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
		shown := lc
		x.Lifecycle = &shown
		voidStaleDelivery(x, lc)
		if closed {
			var resolved []store.Resolution
			for i := range x.Interventions {
				it := &x.Interventions[i]
				if it.Status != store.InterventionOpen {
					continue
				}
				t := at
				it.Status, it.ResolvedAt, it.ResolvedReason = store.InterventionResolved, &t, resolveClosed
				resolved = append(resolved, store.Resolution{ID: it.ID, Reason: resolveClosed})
			}
			if len(resolved) > 0 {
				x.Note(at, targets, store.Change{Kind: store.JournalUpsert, Event: "intervention_resolved", Resolved: resolved})
			}
			x.Note(at, targets, store.Change{Kind: store.JournalRemove, Event: epicEventClosed})
			return nil
		}
		x.Note(at, targets, store.Change{Kind: store.JournalUpsert, Event: epicEventOf(lc.State)})
		return nil
	})
}

// projectStop commits the Epic's stop latch as it stands now, when the record
// does not say so already: a stop that began is `epic_stopped`, one that ended
// is `epic_resumed`. The latch and the lifecycle are read inside the commit,
// and a record whose Epic is closed takes no stop change: a close is terminal,
// so a stop latch a failed projection left behind never becomes an upsert
// after the Epic's removal. The latch itself stays where the writers read it
// (store.EpicStop); what this adds is the commit that makes it a change of the
// projection.
func (e Env) projectStop(ctx context.Context, session string, at time.Time) error {
	return e.commitProjection(ctx, session, at, func(x *store.EpicState, targets []string) error {
		lc, ok, err := e.Store.EpicLifecycle(session)
		if err != nil {
			return err
		}
		if ok && lc.State == store.EpicClosed {
			return nil
		}
		stop, stands, err := e.Store.EpicStop(session)
		if err != nil {
			return err
		}
		// The durable epoch: the stop standing, or the clear that ended it.
		// A stop set and cleared again is another epoch, and a fence
		// expecting the Epic not stopped tells the two apart; the epoch is
		// projected even when the latch's shape is one the record holds
		// already (a stop and its clear both committed before either was
		// projected), so no recovery leaves the record behind the latch.
		var epoch int64
		if stands {
			epoch = stop.Epoch
		} else {
			end, has, err := e.Store.EpicStopEnd(session)
			if err != nil {
				return err
			}
			if has {
				epoch = end.Epoch
			}
		}
		change, applies := stopChange(stands, stop, x.Stopped)
		if !applies && x.StopEpoch == epoch {
			return nil
		}
		if !applies {
			// The shape is what the record holds; the epoch caught up.
			change = store.Change{Kind: store.JournalUpsert, Event: epicEventResumed}
		}
		if !stands {
			x.Stopped = nil
		} else {
			standing := stop
			x.Stopped = &standing
		}
		x.StopEpoch = epoch
		x.Note(at, targets, change)
		return nil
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
	case stands && (was.By != stop.By || !was.At.Equal(stop.At) || was.Epoch != stop.Epoch):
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

// projectProgress commits the lead's declared Slice progress, re-read from the
// persisted view.json inside the state commit, to the Epic's state record and
// notes it when it changed. Re-reading inside LockEpicState guarantees an older
// writer or sweep can never overwrite a newer report or clear while keeping
// LockView a leaf lock. A closed Epic takes no progress update.
func (e Env) projectProgress(ctx context.Context, session string, at time.Time) error {
	return e.commitProjection(ctx, session, at, func(x *store.EpicState, targets []string) error {
		if x.Lifecycle != nil && x.Lifecycle.State == store.EpicClosed {
			return nil
		}
		if lc, ok, err := e.Store.EpicLifecycle(session); err != nil {
			return err
		} else if ok && lc.State == store.EpicClosed {
			return nil
		}
		b, ok, err := e.Store.ReadView(session)
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
		var v SessionView
		if err := json.Unmarshal(b, &v); err != nil || v.Schema != ViewSchema {
			return nil
		}
		if sameProgress(x.Progress, v.Progress) {
			return nil
		}
		x.Progress = cloneProgress(v.Progress)
		if x.Observed != nil && (x.Progress == nil || !x.Observed.Since.Equal(x.Progress.UpdatedAt)) {
			x.Observed = nil
		}
		x.Note(at, targets, store.Change{Kind: store.JournalUpsert, Event: epicEventProgress})
		return nil
	})
}

// projectHealth commits HubSupervisor's freshness/reachability health record
// onto session's EpicState, opens or resolves reconciler_degraded on
// degradation/recovery transitions, and emits a bounded epic_health journal
// upsert whenever Health updates so watch-only consumers receive both the
// initial healthy record and periodic TTL refreshes.
func (e Env) projectHealth(ctx context.Context, session string, h store.SupervisorHealth, outageKey string, at time.Time) error {
	return e.projectHealthOwned(ctx, session, "", false, h, outageKey, at)
}

func (e Env) projectHealthOwned(ctx context.Context, session, ownerHub string, checkOwner bool, h store.SupervisorHealth, outageKey string, at time.Time) error {
	at = at.UTC()
	if at.IsZero() {
		at = e.Now().UTC()
	}
	return e.commitProjection(ctx, session, at, func(x *store.EpicState, targets []string) error {
		if x.Lifecycle != nil && x.Lifecycle.State == store.EpicClosed {
			return nil
		}
		if lc, ok, err := e.Store.EpicLifecycle(session); err != nil {
			return err
		} else if ok {
			if lc.State == store.EpicClosed {
				return nil
			}
			if checkOwner {
				if owner, oerr := e.canonicalSupervisorHub(lc); oerr != nil || owner != ownerHub {
					return nil
				}
			}
		}
		if _, closing, err := e.Store.ClosingOf(session); err != nil {
			return err
		} else if closing {
			return nil
		}
		cp := h
		if x.Health != nil && !cp.CheckedAt.IsZero() && cp.CheckedAt.Before(x.Health.CheckedAt) {
			return nil
		}
		degraded := !cp.RexReachable || cp.DegradedReason != ""
		if degraded && cp.LastReconciledAt == nil && x.Health != nil && x.Health.LastReconciledAt != nil {
			t := *x.Health.LastReconciledAt
			cp.LastReconciledAt = &t
		}
		if sameHealth(x.Health, &cp) {
			return nil
		}
		x.Health = &cp
		if degraded {
			for i := range x.Interventions {
				it := &x.Interventions[i]
				if it.Status == store.InterventionOpen && it.Kind == store.InterventionReconcilerDegraded {
					if it.Summary != cp.DegradedReason {
						it.Summary = cp.DegradedReason
						x.Note(at, targets, store.Change{Kind: store.JournalUpsert, Event: epicEventHealth, Updated: []string{it.ID}})
					} else {
						x.Note(at, targets, store.Change{Kind: store.JournalUpsert, Event: epicEventHealth})
					}
					return nil
				}
			}
			occ := outageKey
			if cp.LastReconciledAt != nil {
				occ = cp.LastReconciledAt.UTC().Format(time.RFC3339Nano)
			}
			if occ == "" {
				occ = "supervisor"
			}
			id := InterventionID(store.InterventionReconcilerDegraded, occ)
			if x.Intervention(id) != nil {
				id = InterventionID(store.InterventionReconcilerDegraded, at.Format(time.RFC3339Nano))
			}
			sev, aud := interventionPolicy(store.InterventionReconcilerDegraded, at)
			x.Interventions = append(x.Interventions, store.Intervention{
				ID: id, Kind: store.InterventionReconcilerDegraded, Severity: sev, Status: store.InterventionOpen,
				Audience: aud, Summary: cp.DegradedReason, OpenedAt: at,
			})
			x.Note(at, targets, store.Change{Kind: store.JournalUpsert, Event: "intervention_opened", Opened: []string{id}})
			return nil
		}
		var resolved []store.Resolution
		for i := range x.Interventions {
			it := &x.Interventions[i]
			if it.Status == store.InterventionOpen && it.Kind == store.InterventionReconcilerDegraded {
				t := at
				it.Status, it.ResolvedAt, it.ResolvedReason = store.InterventionResolved, &t, resolveRecovered
				resolved = append(resolved, store.Resolution{ID: it.ID, Reason: resolveRecovered})
			}
		}
		if len(resolved) > 0 {
			x.Note(at, targets, store.Change{Kind: store.JournalUpsert, Event: "intervention_resolved", Resolved: resolved})
		} else {
			x.Note(at, targets, store.Change{Kind: store.JournalUpsert, Event: epicEventHealth})
		}
		return nil
	})
}

func sameHealth(a, b *store.SupervisorHealth) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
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

func sameObserved(a, b *store.ObservedProgress) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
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

func sameProgress(a, b *store.EpicProgress) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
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

func cloneProgress(p *store.EpicProgress) *store.EpicProgress {
	if p == nil {
		return nil
	}
	cp := *p
	cp.Slices = slices.Clone(p.Slices)
	return &cp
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
	lcs, errs, err := e.Store.EpicLifecyclesLenient()
	if err != nil {
		fmt.Fprintf(Diagnostics, "reconcile the projection of %s: %v\n", hub, err)
		return
	}
	for _, err := range errs {
		fmt.Fprintf(Diagnostics, "reconcile the projection of %s: %v\n", hub, err)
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
		e.reconcileSessionProjection(ctx, lc, now)
	}
}

func (e Env) reconcileSessionProjection(ctx context.Context, lc store.EpicLifecycle, now time.Time) {
	record, has, err := e.Store.EpicStateOf(lc.SessionID)
	if err != nil {
		fmt.Fprintf(Diagnostics, "reconcile the projection of %s: %v\n", lc.SessionID, err)
		return
	}
	closed := lc.State == store.EpicClosed
	if (has || !closed) && (record.Lifecycle == nil || !sameLifecycle(*record.Lifecycle, lc)) {
		if err := e.projectLifecycle(ctx, lc.SessionID, now); err != nil {
			fmt.Fprintf(Diagnostics, "reconcile the lifecycle of %s: %v\n", lc.SessionID, err)
			return
		}
	}
	if !closed || has {
		if err := e.projectStop(ctx, lc.SessionID, now); err != nil {
			fmt.Fprintf(Diagnostics, "reconcile the stop of %s: %v\n", lc.SessionID, err)
		}
	}
	if !closed {
		if err := e.reconcileAmendments(ctx, lc.SessionID, now); err != nil {
			fmt.Fprintf(Diagnostics, "reconcile the amendments of %s: %v\n", lc.SessionID, err)
		}
		if b, ok, err := e.Store.ReadView(lc.SessionID); err == nil && ok {
			var v SessionView
			if json.Unmarshal(b, &v) == nil && !sameProgress(record.Progress, v.Progress) {
				if err := e.projectProgress(ctx, lc.SessionID, now); err != nil {
					fmt.Fprintf(Diagnostics, "reconcile the progress of %s: %v\n", lc.SessionID, err)
				}
			}
		}
	}
	if has && len(record.PendingOutbox) > 0 {
		if err := e.publishPending(ctx, record); err != nil {
			fmt.Fprintf(Diagnostics, "reconcile the outbox of %s: %v\n", lc.SessionID, err)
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
