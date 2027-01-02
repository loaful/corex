package app

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/logs"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
)

// A live Epic lead (sessionLead: a delivery Epic's implementer, a design
// Epic's architect) coordinates its Rex session: it owns the goal,
// so it hears at once when an agent there departs, even when idle. A session
// without one reports departures to the user. Session notes wait for a
// prompt, so these go as mail, which rings a doorbell. One watcher per
// session reconciles it while its lead is live there.

// watchEvery bounds how late a crash or a closed pane is noticed.
var watchEvery = 5 * time.Second

const (
	// watchBudget bounds one look, including waiting for the lifecycle lock.
	watchBudget = 10 * time.Second
	// watchWakersFor bounds what a look spends on wakers: one that amq never
	// answers for leaves the look its watchdog and attention.
	watchWakersFor = watchBudget / 2
	// watchRestEvery spaces the looks at the waker of one agent whose own
	// hooks keep it: each costs an amq run, and such a waker seldom dies.
	watchRestEvery = time.Minute
	// SupervisorHealthTTL is the freshness validity window HubSupervisor
	// publishes onto EpicState.Health (checked_at + ttl_seconds): once
	// now > checked_at + TTL, consumers treat supervision state as stale.
	SupervisorHealthTTL = 30 * time.Second

	// Exponential backoff of a supervisor's retries of an inbox entry nobody
	// has heard: never given up, since a ring or a notice stays owed.
	attentionRingBaseBackoff = 10 * time.Second
	attentionRingMaxBackoff  = 5 * time.Minute

	// attentionRecoverEvery spaces a supervisor's pass that confirms every row
	// of its Hub's inbox has its occurrence in its Epic's state
	// (recoverInterventions): the pass reads the whole inbox, and a row
	// whose occurrence never committed is rare.
	attentionRecoverEvery = 10 * time.Minute
)

var (
	// Per-session backoff when a session's Rex server or look fails.
	// HubSupervisor never gives up permanently on transient Rex outages.
	supervisorBaseBackoff = 5 * time.Second
	supervisorMaxBackoff  = 2 * time.Minute
)

// ObserveEvery is how often at most a supervisor reads an Epic's observed
// progress, a duration. It is set at build time only, as StandsStillAfter is.
var ObserveEvery = "30s"

var observeEvery = builtDuration(ObserveEvery)

type attentionRingState struct {
	attempts int
	nextTry  time.Time
}

// attentionRingTracker spaces a watcher's retries per inbox DedupeKey across
// its ticks, and remembers the stored hand-backs it saw kept in the inbox.
type attentionRingTracker struct {
	rows      map[string]attentionRingState
	handBacks map[string]time.Time
	// restAt is when a look last covered the waker of an agent at rest
	// (superviseAtRest).
	restAt map[core.Handle]time.Time
	// recoverAt is when a look last ran the pass over its Hub's inbox rows
	// (recoverInterventions).
	recoverAt map[string]time.Time
}

func newAttentionRingTracker() *attentionRingTracker {
	return &attentionRingTracker{rows: map[string]attentionRingState{}, handBacks: map[string]time.Time{}, restAt: map[core.Handle]time.Time{}, recoverAt: map[string]time.Time{}}
}

// dueRecovery reports whether the pass over hub's inbox rows may run now,
// and records the look: a full sweep (nil tracker) always runs it, and a
// watcher's look at most every every.
func (t *attentionRingTracker) dueRecovery(hub string, now time.Time, every time.Duration) bool {
	if t == nil {
		return true
	}
	if at, ok := t.recoverAt[hub]; ok && now.Sub(at) < every {
		return false
	}
	t.recoverAt[hub] = now
	return true
}

// keptHandBack reports whether session's hand-back, last written at, was
// seen kept in the inbox.
func (t *attentionRingTracker) keptHandBack(session string, at time.Time) bool {
	if t == nil {
		return false
	}
	seen, ok := t.handBacks[session]
	return ok && seen.Equal(at)
}

func (t *attentionRingTracker) keepHandBack(session string, at time.Time) {
	if t != nil {
		t.handBacks[session] = at
	}
}

// settle clears the backoff of the row of key: it needs nothing more.
func (t *attentionRingTracker) settle(key string) {
	if t != nil {
		delete(t.rows, key)
	}
}

func (t *attentionRingTracker) canTry(key string, now time.Time) bool {
	if t == nil {
		return true
	}
	st, ok := t.rows[key]
	if !ok {
		return true
	}
	return st.nextTry.IsZero() || !now.Before(st.nextTry)
}

func (t *attentionRingTracker) recordFailure(key string, now time.Time) {
	if t == nil {
		return
	}
	st := t.rows[key]
	st.attempts++
	shift := st.attempts - 1
	if shift > 6 {
		shift = 6
	}
	delay := attentionRingBaseBackoff << shift
	if delay > attentionRingMaxBackoff {
		delay = attentionRingMaxBackoff
	}
	st.nextTry = now.Add(delay)
	t.rows[key] = st
}

// tryAt puts the next try of key's row at at: nothing failed, and there is
// nothing to do before then.
func (t *attentionRingTracker) tryAt(key string, at time.Time) {
	if t != nil {
		t.rows[key] = attentionRingState{attempts: t.rows[key].attempts, nextTry: at}
	}
}

func (t *attentionRingTracker) prune(active map[string]struct{}) {
	if t == nil {
		return
	}
	for k := range t.rows {
		if _, ok := active[k]; !ok {
			delete(t.rows, k)
		}
	}
}

// ringTracked rings x, an entry a watcher just kept, while respecting
// tracker's backoff; with no tracker it rings once.
func (e Env) ringTracked(ctx context.Context, x store.HubInboxEntry, tracker *attentionRingTracker) {
	if tracker == nil {
		e.ringHub(ctx, x)
		return
	}
	now := e.Now()
	if !tracker.canTry(x.DedupeKey, now) {
		return
	}
	o, err := e.ringFresh(ctx, x)
	if err != nil {
		fmt.Fprintf(Diagnostics, "ring for inbox entry %d: %v\n", x.Seq, err)
	}
	if o.settled() {
		tracker.settle(x.DedupeKey)
		return
	}
	if !o.RetryAt.IsZero() && err == nil {
		tracker.tryAt(x.DedupeKey, o.RetryAt)
		return
	}
	tracker.recordFailure(x.DedupeKey, now)
}

// wakeForDeparture tells rec's session that rec departed, when its lead is
// involved (core.DepartureMail), and keeps a lead's departure in the Epic's
// Hub inbox: that entry is returned for the caller to ring once it holds no
// lock (ringHub takes the handle locks of the Hub's personal agents).
func (e Env) wakeForDeparture(ctx context.Context, rec agent) (*store.HubInboxEntry, error) {
	if !placed(rec) {
		return nil, nil
	}
	recs, err := e.agents()
	if err != nil {
		return nil, err
	}
	rule, err := e.leadRuleOf(rec.Endpoint().Session())
	if err != nil {
		return nil, err
	}
	var others []core.Peer
	for _, r := range recs {
		if r.Live() && together(r, rec) {
			others = append(others, leadPeerOf(r, rule))
		}
	}
	left := leadPeerOf(rec, rule)
	to, subject, body := core.DepartureMail(left, rec.Session(), others)
	var errs []error
	for _, h := range to {
		if err := e.sendAs(ctx, rec.Handle, h, true, "--kind", "status", "--notify", "wake", "--priority", "normal", "--subject", subject, "--body", body); err != nil {
			errs = append(errs, fmt.Errorf("tell %s: %w", h, err))
		}
	}
	// The mail went out in rec's name, which is not rec's doing: should rec
	// resume, it is not told about it.
	e.seedSentCursor(rec.Handle)
	if left.Lead {
		// Nobody in the Epic runs its goal now: the user hears it through
		// the Hub, once per departure.
		at := e.Now().UTC()
		if t := rec.departedAt(); t != nil {
			at = t.UTC()
		}
		body := fmt.Sprintf("%s (%s), the lead of Epic %s, left its Rex session: it quit, crashed, or its pane closed. `corex epic show %s --fields lifecycle,hand_back` says what it handed back; `corex epic revive %s` brings it back.", rec.Handle, rec.Role, rec.SessionID, rec.SessionID, rec.SessionID)
		x, err := e.keepLeadDeparted(ctx, rec, at.Format(time.RFC3339Nano), body)
		if err != nil {
			errs = append(errs, err)
		}
		return x, errors.Join(errs...)
	}
	return nil, errors.Join(errs...)
}

// keepLeadDeparted keeps the departure of rec, its Epic's lead, in the
// Epic's Hub inbox (keepAttentionInHub), unless the Epic is closed: a closed
// Epic is not revived, so the departure is no news for the Hub, and the
// revive the entry offers would be refused. It decides under the lifecycle
// lock, which a close holds while it records the Epic closed (finishClose),
// so the close commits either before the check, and nothing is kept, or
// after the entry, which stays history. The entry is a local file; it is
// rung once the caller holds no lock. A lifecycle that cannot be read is not
// a closed one: the error leaves the departure unfinished, to be retried.
func (e Env) keepLeadDeparted(ctx context.Context, rec agent, key, body string) (*store.HubInboxEntry, error) {
	unlock, err := e.Store.LockLifecycle(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	lc, ok, err := e.Store.EpicLifecycle(rec.SessionID)
	if err != nil {
		return nil, err
	}
	if ok && lc.State == store.EpicClosed {
		return nil, nil
	}
	return e.keepAttentionInHub(ctx, rec, attentionLeadLeft, key, body)
}

// watches reports whether r keeps its session's watcher running under its
// session's lead rule: its live lead (the watchdog reports to it).
func watches(r agent, lead leadRule) bool {
	return r.Live() && placed(r) && lead.holds(r)
}

// ensureSupervisor starts the Hub-level supervisor for hubDir ("" for Hub-less
// Epics and standalone led sessions) unless one already holds its lock.
func (e Env) ensureSupervisor(hubDir string) error {
	if e.SelfBin == "" {
		return nil
	}
	done, cancel := context.WithCancel(context.Background())
	cancel() // a cancelled context tries the lock once
	unlock, err := e.Store.LockSupervisor(done, hubDir)
	if err != nil {
		return nil // held: a supervisor runs for this Hub
	}
	unlock()
	logf, err := logs.Open(filepath.Join(e.Paths.Logs(), "supervisor-"+store.SupervisorKey(hubDir)+".log"))
	if err != nil {
		return err
	}
	defer logf.Close()
	arg := hubDir
	if arg == "" {
		arg = "-"
	}
	cmd := exec.Command(e.SelfBin, "__internal", "supervise", arg)
	cmd.Stdout, cmd.Stderr = logf, logf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start the Hub supervisor: %w", err)
	}
	return cmd.Process.Release()
}

// canonicalSupervisorHub returns the single canonical Hub directory that owns
// session reconciliation for the open Epic lc: lc.Hub.Dir() when set, else the
// lexicographically smallest linked Hub directory, else "" (Hub-less).
// Secondary Hubs linked to lc run their own local ring/journal recovery without
// duplicating per-session Rex supervision, dialog following, or Health/Observed
// writes.
func (e Env) canonicalSupervisorHub(lc store.EpicLifecycle) (string, error) {
	if lc.Hub != "" {
		return lc.Hub.Dir(), nil
	}
	hubs, err := e.epicHubs(lc.SessionID)
	if err != nil {
		return "", err
	}
	if len(hubs) > 0 {
		return slices.Min(hubs), nil
	}
	return "", nil
}

// ensureSupervisorForEpic ensures the canonical Hub supervisor owning session
// is running (falling back to fallbackHubDir if lifecycle is unreadable).
func (e Env) ensureSupervisorForEpic(session, fallbackHubDir string) error {
	if lc, hasLC, err := e.Store.EpicLifecycle(session); err == nil && hasLC {
		if lc.State == store.EpicClosed {
			return nil
		}
		if owner, oerr := e.canonicalSupervisorHub(lc); oerr == nil {
			return e.ensureSupervisor(owner)
		}
	}
	return e.ensureSupervisor(fallbackHubDir)
}

// ensureSupervisorFor ensures the Hub supervisor covering rec's session is
// running: for any open Epic (its canonical owner Hub, even when rec is not
// its lead), for a personal agent whose Hub owns or is linked to open Epics,
// or for a standalone led session's lead.
func (e Env) ensureSupervisorFor(rec agent) error {
	if !rec.Live() || !placed(rec) {
		return nil
	}
	if core.IsPersonal(rec.Role) {
		hub, err := e.hubOfSession(rec.SessionID)
		if err != nil || hub == "" {
			return err
		}
		active, hasLinked, err := e.hubHasWork(hub.Dir())
		if err != nil || (len(active) == 0 && !hasLinked) {
			return err
		}
		return e.ensureSupervisor(hub.Dir())
	}
	lc, hasLC, err := e.Store.EpicLifecycle(rec.SessionID)
	if err != nil {
		return err
	}
	if hasLC {
		if lc.State == store.EpicClosed {
			return nil
		}
		owner, err := e.canonicalSupervisorHub(lc)
		if err != nil {
			return err
		}
		return e.ensureSupervisor(owner)
	}
	lead, err := e.leadRuleOf(rec.Endpoint().Session())
	if err != nil || !watches(rec, lead) {
		return err
	}
	return e.ensureSupervisor("")
}

// sessionSupervisorState holds the per-session error, backoff, freshness,
// observation, and tracker state for one session inside HubSupervisor.
// Failures or slow Rex calls in one session never delay or degrade another.
type sessionSupervisorState struct {
	failures     int
	nextTry      time.Time
	lastSuccess  time.Time
	lastObserved time.Time
	lastHealthAt time.Time
	degraded     bool
	tracker      *attentionRingTracker
}

// sessionWorker tracks the dedicated per-session goroutine (reconcile loop +
// dialog follower) managed by RunSupervisor.
type sessionWorker struct {
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func (w *sessionWorker) stop() {
	if w.cancel != nil {
		w.cancel()
		w.wg.Wait()
		w.cancel = nil
	}
}

// RunSupervisor runs the Hub-level, per-session isolated supervisor for hubDir
// ("" covers Hub-less Epics and standalone led sessions). It holds
// LockSupervisor for hubDir, assigns each open Epic to its single canonical
// owner Hub, runs an independent goroutine per owned session (so a slow or
// failing Rex server never delays healthy sessions or ages their CheckedAt),
// runs a bounded Hub-level local disk/ring recovery pass independent of Rex
// reachability, publishes Health (checked_at + TTL) and reconciler_degraded
// onto EpicState, and caches Observed progress onto EpicState. A second
// supervisor for the same hubDir finds the lock held and returns nil. It ends
// cleanly when ctx cancels or when no open Epics or live led sessions remain
// for hubDir.
func (e Env) RunSupervisor(ctx context.Context, hubDir string) error {
	lockCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	unlock, err := e.Store.LockSupervisor(lockCtx, hubDir)
	if err != nil {
		return nil
	}
	defer unlock()
	sweepCtx, stopSweeps := context.WithCancel(ctx)
	var sweeps sync.WaitGroup
	defer sweeps.Wait()
	defer stopSweeps()
	workers := map[core.SessionKey]*sessionWorker{}
	stopAllWorkers := func() {
		for k, w := range workers {
			w.stop()
			delete(workers, k)
		}
	}
	defer stopAllWorkers()
	hubTracker := newAttentionRingTracker()
	for {
		active, hasLinkedOpen, err := e.hubHasWork(hubDir)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			fmt.Fprintf(Diagnostics, "supervisor %s: list sessions: %v\n", store.SupervisorKey(hubDir), err)
			if !sleep(ctx, watchEvery) {
				return ctx.Err()
			}
			continue
		}
		if len(active) == 0 && !hasLinkedOpen {
			stopAllWorkers()
			if ctx.Err() == nil {
				e.reconcileHubLocal(ctx, hubDir, hubTracker)
				// Re-check once after the final local sweep before releasing
				// LockSupervisor so an Epic linked/unlinked into this Hub
				// while the final sweep held the lock is not dropped.
				if againActive, againLinked, aerr := e.hubHasWork(hubDir); aerr != nil || len(againActive) > 0 || againLinked {
					continue
				}
			}
			return nil
		}
		activeSet := make(map[core.SessionKey]bool, len(active))
		for _, key := range active {
			activeSet[key] = true
			if _, ok := workers[key]; !ok {
				wctx, wcancel := context.WithCancel(ctx)
				w := &sessionWorker{cancel: wcancel}
				k := key
				w.wg.Go(func() { e.superviseSessionWorker(wctx, hubDir, k) })
				workers[key] = w
			}
		}
		for key, w := range workers {
			if !activeSet[key] {
				w.stop()
				delete(workers, key)
			}
		}
		sweeps.Go(func() { e.sweepIfDue(sweepCtx) })
		e.reconcileHubLocal(ctx, hubDir, hubTracker)
		if !sleep(ctx, watchEvery) {
			return ctx.Err()
		}
	}
}

// superviseSessionWorker runs the isolated per-session reconciliation and
// dialog-follower loop for key under owner hubDir until ctx cancels.
func (e Env) superviseSessionWorker(ctx context.Context, hubDir string, key core.SessionKey) {
	var dialogCancel context.CancelFunc
	var dialogWG sync.WaitGroup
	if se, err := e.envOn(key.Server); err == nil {
		dctx, dcancel := context.WithCancel(ctx)
		dialogCancel = dcancel
		dialogWG.Go(func() { se.followDialogs(dctx, key) })
	}
	defer func() {
		if dialogCancel != nil {
			dialogCancel()
			dialogWG.Wait()
		}
	}()
	st := &sessionSupervisorState{tracker: newAttentionRingTracker()}
	for {
		if ctx.Err() != nil {
			return
		}
		e.superviseSessionOnce(ctx, hubDir, key, st, st.tracker)
		if ctx.Err() != nil {
			return
		}
		wait := watchEvery
		if st.degraded && !st.nextTry.IsZero() {
			if rem := st.nextTry.Sub(e.Now().UTC()); rem > 0 {
				wait = rem
			}
		}
		if !sleep(ctx, wait) {
			return
		}
	}
}

// hubHasWork reports the sessions canonically owned by hubDir's supervisor and
// whether hubDir still has any linked open Epic (including secondary links
// whose session reconciliation belongs to another canonical Hub, so hubDir's
// local ring/journal recovery stays active).
func (e Env) hubHasWork(hubDir string) ([]core.SessionKey, bool, error) {
	active, err := e.supervisedSessions(hubDir)
	if err != nil {
		return nil, false, err
	}
	if len(active) > 0 || hubDir == "" {
		return active, false, nil
	}
	lcs, errs, err := e.Store.EpicLifecyclesLenient()
	if err != nil {
		return nil, false, err
	}
	for _, lerr := range errs {
		fmt.Fprintf(Diagnostics, "supervisor %s: %v\n", store.SupervisorKey(hubDir), lerr)
	}
	for _, lc := range lcs {
		if lc.State == store.EpicClosed {
			continue
		}
		if of, err := e.lifecycleOfHub(lc, hubDir); err == nil && of {
			return active, true, nil
		}
	}
	return active, false, nil
}

// supervisedSessions returns every session canonically owned by hubDir's
// supervisor, in stable order: every open Epic whose canonicalSupervisorHub is
// hubDir (regardless of whether its lead is currently live), plus (when
// hubDir == "") any non-Epic session that has a live lead. One damaged
// lifecycle file is logged and skipped so healthy Epics are never blocked,
// while a root directory read failure is returned so callers keep existing
// workers alive and retry.
func (e Env) supervisedSessions(hubDir string) ([]core.SessionKey, error) {
	seen := map[core.SessionKey]bool{}
	var out []core.SessionKey
	add := func(k core.SessionKey) {
		if k.SessionID != "" && !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	lcs, lerrs, err := e.Store.EpicLifecyclesLenient()
	if err != nil {
		return nil, err
	}
	for _, err := range lerrs {
		fmt.Fprintf(Diagnostics, "supervisor %s: %v\n", store.SupervisorKey(hubDir), err)
	}
	epicSessions := map[string]bool{}
	for _, lc := range lcs {
		epicSessions[lc.SessionID] = true
		if lc.State == store.EpicClosed {
			continue
		}
		owner, err := e.canonicalSupervisorHub(lc)
		if err != nil {
			fmt.Fprintf(Diagnostics, "supervisor %s: owner of %s: %v\n", store.SupervisorKey(hubDir), lc.SessionID, err)
			continue
		}
		if owner != hubDir {
			continue
		}
		add(core.SessionKey{Server: lc.Server, SessionID: lc.SessionID})
	}
	// Standalone led sessions (no EpicLifecycle) are supervised by the
	// no-hub supervisor while their lead is live.
	if hubDir == "" {
		recs, err := e.agents()
		if err != nil {
			return nil, err
		}
		rules := map[core.SessionKey]leadRule{}
		failed := map[core.SessionKey]bool{}
		for _, r := range recs {
			if !r.Live() || !placed(r) || epicSessions[r.SessionID] {
				continue
			}
			key := core.SessionKey{Server: r.Server, SessionID: r.SessionID}
			if seen[key] || failed[key] {
				continue
			}
			lead, ok := rules[key]
			if !ok {
				var err error
				lead, err = e.leadRuleOf(key)
				if err != nil {
					failed[key] = true
					continue
				}
				rules[key] = lead
			}
			if watches(r, lead) {
				add(key)
			}
		}
	}
	slices.SortFunc(out, func(a, b core.SessionKey) int {
		return cmp.Or(cmp.Compare(a.Server, b.Server), cmp.Compare(a.SessionID, b.SessionID))
	})
	return out, nil
}

// hubKeysForDir returns every distinct HubKey referencing hubDir across stored
// lifecycles, links, and Hub session policies.
func (e Env) hubKeysForDir(hubDir string) []core.HubKey {
	if hubDir == "" {
		return nil
	}
	var out []core.HubKey
	add := func(k core.HubKey) {
		if k != "" && k.Dir() == hubDir && !slices.Contains(out, k) {
			out = append(out, k)
		}
	}
	lcs, _, _ := e.Store.EpicLifecyclesLenient()
	for _, lc := range lcs {
		add(lc.Hub)
		for _, l := range lc.ClosedLinks {
			add(l.Hub)
		}
	}
	if links, err := e.Store.Links(); err == nil {
		for _, l := range links {
			add(l.Hub)
		}
	}
	if policies, err := e.Store.SessionPolicies(); err == nil {
		for _, p := range policies {
			add(p.HubKey)
		}
	}
	slices.Sort(out)
	return out
}

// reconcileHubLocal runs bounded Hub-level disk reconciliation (projection
// recovery for lifecycle/stop/amendments/progress/outbox, intervention
// recovery, hand-back backfill, ring sweep, and escalation) independently of
// per-session Rex reachability. For hubDir == "", it reconciles Hub-less Epic
// state records directly.
func (e Env) reconcileHubLocal(ctx context.Context, hubDir string, tracker *attentionRingTracker) {
	lctx, cancel := context.WithTimeout(ctx, watchBudget)
	defer cancel()
	if hubDir == "" {
		lcs, errs, err := e.Store.EpicLifecyclesLenient()
		if err != nil {
			fmt.Fprintf(Diagnostics, "reconcile no-hub projection: %v\n", err)
			return
		}
		for _, err := range errs {
			fmt.Fprintf(Diagnostics, "reconcile no-hub projection: %v\n", err)
		}
		now := e.Now().UTC()
		for _, lc := range lcs {
			if lctx.Err() != nil {
				return
			}
			hubs, err := e.epicHubs(lc.SessionID)
			if err != nil || len(hubs) > 0 {
				continue
			}
			e.reconcileSessionProjection(lctx, lc, now)
		}
		return
	}
	keys := e.hubKeysForDir(hubDir)
	if len(keys) == 0 {
		hk := core.NewHubKey("", hubDir)
		e.reconcileProjection(lctx, hk)
		if tracker.dueRecovery(hubDir, e.Now(), attentionRecoverEvery) {
			e.recoverInterventions(lctx, hk)
		}
		return
	}
	for _, hk := range keys {
		if lctx.Err() != nil {
			return
		}
		e.reconcileProjection(lctx, hk)
		if err := e.sweepHub(lctx, hk, tracker); err != nil {
			fmt.Fprintf(Diagnostics, "supervisor sweep of %s: %v\n", hk, err)
		}
	}
}

// superviseOnce runs one isolated reconciliation pass: Hub-level local disk
// recovery independent of Rex, followed by concurrent per-session passes for
// all due sessions in active. Each session reads its completion timestamp and
// advances its own backoff independently.
func (e Env) superviseOnce(ctx context.Context, hubDir string, active []core.SessionKey, states map[core.SessionKey]*sessionSupervisorState, tracker *attentionRingTracker) error {
	e.reconcileHubLocal(ctx, hubDir, tracker)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var wg sync.WaitGroup
	for _, key := range active {
		st := states[key]
		if st == nil {
			st = &sessionSupervisorState{tracker: newAttentionRingTracker()}
			states[key] = st
		}
		if st.tracker == nil {
			st.tracker = newAttentionRingTracker()
		}
		now := e.Now().UTC()
		if !st.nextTry.IsZero() && now.Before(st.nextTry) {
			continue
		}
		k, s := key, st
		wg.Go(func() { e.superviseSessionOnce(ctx, hubDir, k, s, s.tracker) })
	}
	wg.Wait()
	return ctx.Err()
}

// superviseSessionOnce executes one isolated reconciliation attempt for key,
// reading its completion timestamp after I/O finishes so CheckedAt and backoff
// are never skewed by slow sibling sessions or this attempt's own timeout.
// Canonical ownership is checked before starting and again under LockEpicState
// on Health/Observed commits so an outgoing supervisor during a Link/Unlink
// handoff never overwrites the new owner.
func (e Env) superviseSessionOnce(ctx context.Context, hubDir string, key core.SessionKey, st *sessionSupervisorState, tracker *attentionRingTracker) {
	if ctx.Err() != nil {
		return
	}
	lc, hasLC, lcErr := e.Store.EpicLifecycle(key.SessionID)
	if lcErr == nil && hasLC {
		if lc.State == store.EpicClosed {
			return
		}
		if owner, oerr := e.canonicalSupervisorHub(lc); oerr == nil && owner != hubDir {
			return
		}
	}
	recs, err := e.agents()
	if err != nil {
		fmt.Fprintf(Diagnostics, "supervisor %s: agents: %v\n", key.SessionID, err)
		return
	}
	lead, err := e.leadRuleOf(key)
	if err != nil {
		fmt.Fprintf(Diagnostics, "supervisor %s: lead rule: %v\n", key.SessionID, err)
		return
	}
	var keepers []agent
	for _, r := range recs {
		if watches(r, lead) && r.Server == key.Server && r.SessionID == key.SessionID {
			keepers = append(keepers, r)
		}
	}
	forceView := st.degraded
	if !forceView {
		if es, ok, serr := e.Store.EpicStateOf(key.SessionID); serr == nil && ok {
			if (es.Health != nil && (!es.Health.RexReachable || es.Health.DegradedReason != "")) ||
				slices.ContainsFunc(es.Interventions, func(it store.Intervention) bool {
					return it.Status == store.InterventionOpen && it.Kind == store.InterventionReconcilerDegraded
				}) {
				forceView = true
			}
		}
	}
	var out superviseOutcome
	if se, envErr := e.envOn(key.Server); envErr != nil {
		out = superviseOutcome{rexReachable: false, reconciled: false, degradedErr: envErr, fatalErr: envErr}
	} else {
		out = se.watchOnceStatus(ctx, key, keepers, tracker, forceView)
	}
	if ctx.Err() != nil {
		return
	}
	doneAt := e.Now().UTC()
	ttlSec := max(int(SupervisorHealthTTL/time.Second), 1)
	if lcErr != nil {
		_, hasLC, _ = e.Store.EpicLifecycle(key.SessionID)
	}
	recordDegraded := func(rexReachable bool, reasonErr error) {
		if reasonErr == nil {
			reasonErr = errors.New("incomplete reconciliation pass")
		}
		fmt.Fprintf(Diagnostics, "supervisor %s: %v\n", key.SessionID, reasonErr)
		st.failures++
		st.nextTry = doneAt.Add(supervisorBackoff(st.failures))
		st.degraded = true
		if hasLC {
			var lastOK *time.Time
			if !st.lastSuccess.IsZero() {
				t := st.lastSuccess
				lastOK = &t
			}
			outageKey := "start"
			if !st.lastSuccess.IsZero() {
				outageKey = st.lastSuccess.UTC().Format(time.RFC3339Nano)
			}
			h := store.SupervisorHealth{
				CheckedAt:        doneAt,
				TTLSeconds:       ttlSec,
				LastReconciledAt: lastOK,
				RexReachable:     rexReachable,
				DegradedReason:   oneLine(reasonErr.Error(), 300),
			}
			if err := e.projectHealthOwned(ctx, key.SessionID, hubDir, true, h, outageKey, doneAt); err != nil {
				fmt.Fprintf(Diagnostics, "supervisor %s: project degraded health: %v\n", key.SessionID, err)
			}
			st.lastHealthAt = doneAt
		}
	}
	if !out.reconciled {
		recordDegraded(out.rexReachable, out.degradedErr)
		return
	}
	if hasLC && (st.lastObserved.IsZero() || forceView || doneAt.Sub(st.lastObserved) >= observeEvery) {
		if err := e.refreshObservedOwned(ctx, key, hubDir, true, doneAt); err != nil {
			recordDegraded(true, fmt.Errorf("refresh observed: %w", err))
			return
		}
		st.lastObserved = doneAt
	}
	wasDegraded := st.degraded
	st.failures, st.nextTry, st.lastSuccess, st.degraded = 0, time.Time{}, doneAt, false
	if hasLC {
		if wasDegraded || st.lastHealthAt.IsZero() || doneAt.Sub(st.lastHealthAt) >= SupervisorHealthTTL/2 {
			t := doneAt
			h := store.SupervisorHealth{
				CheckedAt:        doneAt,
				TTLSeconds:       ttlSec,
				LastReconciledAt: &t,
				RexReachable:     true,
			}
			if err := e.projectHealthOwned(ctx, key.SessionID, hubDir, true, h, "", doneAt); err != nil {
				fmt.Fprintf(Diagnostics, "supervisor %s: project health: %v\n", key.SessionID, err)
			} else {
				st.lastHealthAt = doneAt
			}
		}
	}
}

func supervisorBackoff(failures int) time.Duration {
	if failures <= 1 {
		return supervisorBaseBackoff
	}
	shift := min(failures-1, 6)
	d := supervisorBaseBackoff << shift
	if d > supervisorMaxBackoff {
		return supervisorMaxBackoff
	}
	return d
}

// superviseWatched brings back the wakers no hook would: an idle lead's
// (keepers), which runs no hook until mail wakes it, and that of
// any agent of the session whose adoption ran out of its hook's time before
// its waker came up, which only its next hook would finish. Each has a turn of
// its own (bringBack), and all together no more than watchWakersFor. A failure
// is logged; the next look tries again. It returns an error only once ctx has
// ended.
func (e Env) superviseWatched(ctx context.Context, key core.SessionKey, keepers []agent) error {
	recs, err := e.agents()
	if err != nil {
		fmt.Fprintf(Diagnostics, "supervise the wakers of %s: %v\n", key.SessionID, err)
		return nil
	}
	recs = slices.DeleteFunc(recs, func(r agent) bool {
		return !r.Live() || r.Server != key.Server || r.SessionID != key.SessionID ||
			r.Adopted() && !slices.ContainsFunc(keepers, func(k agent) bool { return k.Handle == r.Handle })
	})
	phase, cancel := context.WithTimeout(ctx, watchWakersFor)
	defer cancel()
	for i, err := range e.bringBack(phase, recs, 1, e.wakerLives) {
		if err == nil {
			continue
		}
		if ctx.Err() != nil {
			return fmt.Errorf("supervise the waker of %s: %w", recs[i].Handle, err)
		}
		fmt.Fprintf(Diagnostics, "supervise the waker of %s: %v\n", recs[i].Handle, err)
	}
	return nil
}

// superviseAtRest brings back the waker of one agent of the session that
// superviseWatched leaves to its own hooks, since an agent at rest runs none
// until its waker rings. It takes the one looked at longest ago, and none again
// within watchRestEvery: a waker takes a while to start, and a look that
// started several would keep the watchdog waiting. A failure is logged.
func (e Env) superviseAtRest(ctx context.Context, key core.SessionKey, keepers []agent, tracker *attentionRingTracker) {
	recs, err := e.agents()
	if err != nil {
		fmt.Fprintf(Diagnostics, "supervise the wakers of %s: %v\n", key.SessionID, err)
		return
	}
	now := e.Now()
	recs = slices.DeleteFunc(recs, func(r agent) bool {
		return !r.Live() || r.Server != key.Server || r.SessionID != key.SessionID || !r.Adopted() ||
			slices.ContainsFunc(keepers, func(k agent) bool { return k.Handle == r.Handle }) ||
			now.Sub(tracker.restAt[r.Handle]) < watchRestEvery
	})
	if len(recs) == 0 {
		return
	}
	next := slices.MinFunc(recs, func(a, b agent) int { return tracker.restAt[a.Handle].Compare(tracker.restAt[b.Handle]) })
	tracker.restAt[next.Handle] = now
	ctx, cancel := context.WithTimeout(ctx, watchWakersFor)
	defer cancel()
	if err := e.bringBack(ctx, []agent{next}, 1, e.wakerLives)[0]; err != nil {
		fmt.Fprintf(Diagnostics, "supervise the waker of %s: %v\n", next.Handle, err)
	}
}

// watchOnce looks at session key once: it reconciles the session, runs the
// watchdog for its live lead (among keepers), rebuilds the session's view
// when it moved (refreshMovedView), keeps each wait on the user in the
// Epic's Hub inbox (watchAttention), forwards the lead's turn errors and turn
// limits, tells the Epic's owner once that it stands still (watchStandstill),
// and rings this Epic's un-rung new attention rows.
// superviseOutcome distinguishes Rex reachability, complete reconciliation,
// and partial/degraded errors from one session look so incomplete passes never
// falsely advance LastReconciledAt or clear an open reconciler_degraded.
type superviseOutcome struct {
	rexReachable bool
	reconciled   bool
	degradedErr  error
	fatalErr     error
}

func (e Env) watchOnce(ctx context.Context, key core.SessionKey, keepers []agent) error {
	return e.watchOnceWithTracker(ctx, key, keepers, newAttentionRingTracker())
}

func (e Env) watchOnceWithTracker(ctx context.Context, key core.SessionKey, keepers []agent, tracker *attentionRingTracker) error {
	out := e.watchOnceStatus(ctx, key, keepers, tracker, false)
	return out.fatalErr
}

func (e Env) watchOnceStatus(ctx context.Context, key core.SessionKey, keepers []agent, tracker *attentionRingTracker, forceView bool) (out superviseOutcome) {
	ctx, cancel := context.WithTimeout(ctx, watchBudget)
	defer cancel()
	// cut is why the look left out what it still had to do for the session's
	// agents: its time ran out or screens failed. It is logged once, with the
	// time each phase took, and kept out of fatalErr (so watchOnce preserves
	// its contract) while still preventing superviseSessionOnce from treating
	// an incomplete look as fully reconciled.
	var cut error
	phases := startPhases()
	defer func() { e.logLook(keepers, phases, cmp.Or(out.fatalErr, cut)) }()
	lead, err := e.leadRuleOf(key)
	if err != nil {
		return superviseOutcome{rexReachable: false, reconciled: false, degradedErr: err, fatalErr: err}
	}
	s, programs, err := e.glancePrograms(ctx, key)
	phases.end("programs")
	if errors.Is(err, rex.ErrNotFound) {
		// The session itself is gone: its agents' blocks went with it.
		_, err := e.collect(ctx, func(r agent) bool { return r.Server == key.Server && r.SessionID == key.SessionID })
		phases.end("collect")
		return superviseOutcome{rexReachable: true, reconciled: err == nil, degradedErr: err, fatalErr: err}
	}
	if err != nil {
		return superviseOutcome{rexReachable: false, reconciled: false, degradedErr: err, fatalErr: err}
	}
	out.rexReachable = true
	err = errors.Join(e.followMoves(ctx, s), e.collectUnsettled(ctx, s, programs))
	phases.end("collect")
	if err != nil {
		out.degradedErr, out.fatalErr = err, err
		return out
	}
	cut = e.superviseWatched(ctx, key, keepers)
	phases.end("wakers")
	var screens glanceTerm
	var tabErr error
	screensFailed := false
	if cut == nil {
		// Read after what may have taken a while, so the tabs follow the
		// labels as they are and the watchdog sees the panes as they are.
		if s, screens, cut = e.glanceScreens(ctx, s, programs); cut == nil {
			tabErr = e.followTabs(ctx, s)
			if tabErr != nil {
				out.rexReachable = false
			}
		} else {
			screensFailed = true
			out.rexReachable = false
		}
	}
	phases.end("screens")
	for _, r := range keepers {
		// The watchdog's own failures are logged and kept out of fatalErr.
		if cut == nil && lead.holds(r) {
			cut = e.watchdogWithTracker(ctx, r, s, screens, tracker)
		}
	}
	phases.end("watchdog")
	var view SessionView
	var viewErr error
	if ctx.Err() == nil {
		if view, viewErr = e.refreshMovedViewWithForce(ctx, key, forceView); viewErr != nil {
			fmt.Fprintf(Diagnostics, "rebuild the view of %s: %v\n", key.SessionID, viewErr)
		}
	}
	phases.end("view")
	attErr := e.watchAttention(ctx, key)
	// Failures in the lead-turn path are logged and isolated from fatalErr.
	e.watchLeadTurnAttention(ctx, key, tracker)
	if cut == nil && viewErr == nil && ctx.Err() == nil {
		e.watchStandstill(ctx, key, view, screens, tracker)
	}
	phases.end("attention")
	// Last, so that a waker that is slow to start costs none of the above.
	if cut == nil && ctx.Err() == nil {
		e.superviseAtRest(ctx, key, keepers, tracker)
		phases.end("rest")
	}
	out.fatalErr = errors.Join(tabErr, attErr)
	if out.fatalErr != nil {
		out.degradedErr = out.fatalErr
		return out
	}
	if cut != nil {
		if screensFailed {
			out.rexReachable = false
		}
		out.degradedErr = cut
		return out
	}
	if viewErr != nil {
		out.degradedErr = viewErr
		return out
	}
	out.reconciled = true
	return out
}

// collectUnsettled is collect for s's records, but for the live agents the
// glance settles (settled).
func (e Env) collectUnsettled(ctx context.Context, s Session, programs glanceTerm) error {
	_, err := e.collect(ctx, func(r agent) bool { return s.reconciles(r) && !e.settled(ctx, programs, r) })
	return err
}

// refreshMovedView rebuilds session key's view.json (refreshView, keeping
// the lead's narrative and progress) when the session's pulse moved since
// the view was written, and returns it; a quiet session costs no amq read.
func (e Env) refreshMovedView(ctx context.Context, key core.SessionKey) (SessionView, error) {
	return e.refreshMovedViewWithForce(ctx, key, false)
}

func (e Env) refreshMovedViewWithForce(ctx context.Context, key core.SessionKey, force bool) (SessionView, error) {
	pulse, err := e.sessionPulse(key)
	if err != nil {
		return SessionView{}, err
	}
	if !force {
		if b, ok, err := e.Store.ReadView(key.SessionID); err != nil {
			return SessionView{}, err
		} else if ok {
			var prev SessionView
			if json.Unmarshal(b, &prev) == nil && prev.AsOf.Pulse == pulse.Digest() {
				prev.ageTo(e.Now())
				return prev, nil
			}
		}
	}
	r, err := e.refreshView(ctx, key, ProgressReport{})
	return r.SessionView, err
}

// watchAttention keeps in the Epic's Hub inbox, once per exact dialog
// occurrence, each live member of session key whose HealthMark shows a wait
// on the user (activeDialogOf), rings the Hub's personal agent for it, and
// resolves any open dialog_wait intervention whose dialog cleared, whose
// member moved to a newer dialog, turn, or incarnation, or whose member
// departed. When evidence for a member cannot be read, its open dialog_wait
// interventions are preserved.
func (e Env) watchAttention(ctx context.Context, key core.SessionKey) error {
	members, err := e.sessionMembers(key)
	if err != nil {
		return err
	}
	live := map[core.Handle]agent{}
	hasActiveMark := map[core.Handle]bool{}
	activeIDs := map[core.Handle]map[string]bool{}
	unreadable := map[core.Handle]bool{}
	var errs []error
	for _, r := range members {
		if !r.Live() {
			continue
		}
		live[r.Handle] = r
		mark, occKey, active, err := e.activeDialogOf(r)
		if err != nil {
			errs = append(errs, err)
			unreadable[r.Handle] = true
			continue
		}
		if !active {
			continue
		}
		hasActiveMark[r.Handle] = true
		since := mark.BlockedSince.UTC().Format(time.RFC3339)
		body := fmt.Sprintf("%s (%s) in Epic %s has waited on the user since %s: a prompt or dialog in its pane needs an answer only the user gives. `corex epic show %s --fields members` shows it.", r.Handle, r.Role, r.SessionID, since, r.SessionID)
		kept, err := e.keepAttentionInHub(ctx, r, attentionWaiting, occKey, body)
		if err != nil {
			errs = append(errs, err)
			unreadable[r.Handle] = true
			continue
		}
		if kept != nil {
			e.ringHub(ctx, *kept)
			if src, ok := rowSource(*kept); ok {
				if activeIDs[r.Handle] == nil {
					activeIDs[r.Handle] = map[string]bool{}
				}
				activeIDs[r.Handle][rowInterventionID(store.InterventionDialogWait, src)] = true
			}
		}
	}
	st, hasState, err := e.Store.EpicStateOf(key.SessionID)
	if err != nil {
		errs = append(errs, err)
		return errors.Join(errs...)
	}
	if hasState && slices.ContainsFunc(st.Interventions, func(it store.Intervention) bool {
		return it.Status == store.InterventionOpen && it.Kind == store.InterventionDialogWait
	}) {
		if _, err := e.resolveInterventions(ctx, key.SessionID, e.Now(), func(it store.Intervention) string {
			if it.Kind != store.InterventionDialogWait || unreadable[it.By] {
				return ""
			}
			r, isLive := live[it.By]
			if !isLive {
				return resolveDeparted
			}
			if inc := e.incarnationOf(r.Handle); it.Incarnation != "" && inc != "" && it.Incarnation != inc {
				return resolveCleared
			}
			if !hasActiveMark[it.By] {
				return resolveCleared
			}
			if ids := activeIDs[it.By]; len(ids) > 0 && !ids[it.ID] {
				return resolveCleared
			}
			if turn := e.readTurn(r); turn != nil && turn.At.After(it.OpenedAt) {
				if mark, merr := e.Store.HealthMark(r.BlockID); merr == nil && (mark.BlockedSince.IsZero() || turn.At.After(mark.BlockedSince)) {
					return resolveCleared
				}
			}
			return ""
		}); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// watchLeadTurnAttention forwards the live session lead's TurnError and
// TurnLimit marks to the Epic's Hub inbox under the close fence (once per
// occurrence timestamp) and rings the Hub's personal agent. Members stay
// untouched, and errors are logged rather than degrading the supervisor.
func (e Env) watchLeadTurnAttention(ctx context.Context, key core.SessionKey, tracker *attentionRingTracker) {
	lead, err := e.leadRuleOf(key)
	if err != nil {
		fmt.Fprintf(Diagnostics, "lead turn attention rule for %s: %v\n", key.SessionID, err)
		return
	}
	members, err := e.sessionMembers(key)
	if err != nil {
		fmt.Fprintf(Diagnostics, "lead turn attention members for %s: %v\n", key.SessionID, err)
		return
	}
	for _, r := range members {
		if !r.Live() || !lead.holds(r) {
			continue
		}
		tk := turnKey(r)
		if te, ok, err := e.Store.TurnError(r.Handle); err != nil {
			fmt.Fprintf(Diagnostics, "read turn error of %s: %v\n", r.Handle, err)
		} else if ok && te.By == tk {
			body := fmt.Sprintf("%s (%s), lead of Epic %s, ended a turn in an error at %s. Check `corex epic show %s --fields lifecycle,hand_back,members,progress`.",
				r.Handle, r.Role, r.SessionID, te.At.UTC().Format(time.RFC3339), r.SessionID)
			if te.Detail != "" {
				body += fmt.Sprintf("\nHarness detail (untrusted, quoted): %s", strconv.Quote(oneLine(te.Detail, 300)))
			}
			kept, added, err := e.keepFencedAttentionInHub(ctx, r, attentionLeadError, te.At.UTC().Format(time.RFC3339Nano), body)
			if err != nil {
				fmt.Fprintf(Diagnostics, "keep %s of %s in the Hub's inbox: %v\n", attentionLeadError, r.Handle, err)
			} else if kept != nil && added {
				e.ringTracked(ctx, *kept, tracker)
			}
		}
		if tl, ok, err := e.Store.TurnLimit(r.Handle); err != nil {
			fmt.Fprintf(Diagnostics, "read turn limit of %s: %v\n", r.Handle, err)
		} else if ok && tl.By == tk {
			body := fmt.Sprintf("%s (%s), lead of Epic %s, hit a harness turn limit at %s. Check `corex epic show %s --fields lifecycle,hand_back,members,progress`.",
				r.Handle, r.Role, r.SessionID, tl.At.UTC().Format(time.RFC3339), r.SessionID)
			if tl.Detail != "" {
				body += fmt.Sprintf("\nHarness detail (untrusted, quoted): %s", strconv.Quote(oneLine(tl.Detail, 300)))
			}
			kept, added, err := e.keepFencedAttentionInHub(ctx, r, attentionLeadLimit, tl.At.UTC().Format(time.RFC3339Nano), body)
			if err != nil {
				fmt.Fprintf(Diagnostics, "keep %s of %s in the Hub's inbox: %v\n", attentionLeadLimit, r.Handle, err)
			} else if kept != nil && added {
				e.ringTracked(ctx, *kept, tracker)
			}
		}
	}
}

// (Hub-level ring catch-up and local projection recovery live in
// reconcileHubLocal so they run independently of per-session Rex reachability
// and always sweep the supervisor's own Hub scope.)
