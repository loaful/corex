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
	"strings"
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
	// watchGiveUp is how many looks in a row may fail before the watcher
	// exits: without a Rex server it would otherwise run forever. The
	// next turn of the session's lead starts a new one.
	watchGiveUp = 12

	// Exponential backoff of a watcher's retries of an inbox entry nobody
	// has heard: never given up, since a ring or a notice stays owed.
	attentionRingBaseBackoff = 10 * time.Second
	attentionRingMaxBackoff  = 5 * time.Minute

	// attentionRecoverEvery spaces a watcher's pass that confirms every row
	// of its Hub's inbox has its occurrence in its Epic's state
	// (recoverInterventions): the pass reads the whole inbox, and a row
	// whose occurrence never committed is rare.
	attentionRecoverEvery = 10 * time.Minute
)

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

// ensureSessionWatcher starts the watcher of rec's session unless one runs.
// An agent that departs without a hook leaves nothing to react to, and a
// lead is often idle, so its session needs a process of its own. Hooks call
// this; the watcher is the session's, not rec's, and ends once the lead is
// gone.
func (e Env) ensureSessionWatcher(rec agent) error {
	if !rec.Live() || !placed(rec) {
		return nil
	}
	lead, err := e.leadRuleOf(rec.Endpoint().Session())
	if err != nil {
		return err
	}
	if !watches(rec, lead) {
		return nil
	}
	key := core.SessionKey{Server: rec.Server, SessionID: rec.SessionID}
	done, cancel := context.WithCancel(context.Background())
	cancel() // a cancelled context tries the lock once
	unlock, err := e.Store.LockWatch(done, key)
	if err != nil {
		return nil // held: a watcher runs
	}
	unlock()
	logf, err := logs.Open(filepath.Join(e.Paths.Logs(), "watch-"+fileName(rec.SessionID)+".log"))
	if err != nil {
		return err
	}
	defer logf.Close()
	cmd := exec.Command(e.SelfBin, "__internal", "watch", rec.Server, rec.SessionID)
	cmd.Stdout, cmd.Stderr = logf, logf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start the session watcher: %w", err)
	}
	return cmd.Process.Release()
}

// fileName makes a session id safe as part of a file name.
func fileName(id string) string { return strings.NewReplacer(":", "_", "/", "_").Replace(id) }

// WatchSession reconciles session key until its lead is no longer live in
// it, so departures are noticed without a hook, the lead's watchdog runs,
// and the session's view follows what changed. A second watcher finds
// the lock held and returns. The roster sweeps it starts end with it.
func (e Env) WatchSession(ctx context.Context, key core.SessionKey) error {
	sweepCtx, stopSweeps := context.WithCancel(ctx)
	var sweeps sync.WaitGroup
	defer sweeps.Wait()
	defer stopSweeps()
	stop, err := e.watchSession(ctx, key, func() {
		sweeps.Go(func() { e.sweepIfDue(sweepCtx) })
	})
	if stop != nil {
		// After the session's lock is released, so a lead's turn meanwhile
		// starts the next watcher rather than find this one still there.
		e.noteWatcherStopped(ctx, key, *stop, err)
	}
	return err
}

// watcherStop is what a watcher that gave up knows of its outage, read
// under the session's lock: the next watcher may write a newer answer
// before this one's row is kept.
type watcherStop struct {
	keepers  []agent
	answered time.Time // store.WatchAnswered as the watcher gave up
}

// watchSession is WatchSession's loop under the session's lock; sweep starts
// a roster sweep beside it, and stop is set when it ended on watchGiveUp
// failed looks.
func (e Env) watchSession(ctx context.Context, key core.SessionKey, sweep func()) (stop *watcherStop, err error) {
	lockCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	unlock, err := e.Store.LockWatch(lockCtx, key)
	if err != nil {
		return nil, nil
	}
	defer unlock()
	followCtx, stopFollowing := context.WithCancel(ctx)
	var following sync.WaitGroup
	defer following.Wait()
	defer stopFollowing()
	following.Go(func() { e.followDialogs(followCtx, key) })
	tracker := newAttentionRingTracker()
	answered := false // a look has succeeded since this watcher's start or its last failure
	var keepers []agent
	for failures := 0; ; {
		recs, err := e.agents()
		if err != nil {
			return nil, err
		}
		lead, err := e.leadRuleOf(key)
		if err != nil {
			return nil, err
		}
		keepers = keepers[:0]
		for _, r := range recs {
			if watches(r, lead) && r.Server == key.Server && r.SessionID == key.SessionID {
				keepers = append(keepers, r)
			}
		}
		if len(keepers) == 0 {
			return nil, nil // nobody left to report to
		}
		// The roster sweep is host-wide and may take a while the first time:
		// it runs beside the looks, one process at a time (sweepIfDue).
		sweep()
		if err := e.watchOnceWithTracker(ctx, key, keepers, tracker); err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err() // stopped, not failed
			}
			fmt.Fprintf(Diagnostics, "watch %s: %v\n", key.SessionID, err)
			answered = false
			if failures++; failures >= watchGiveUp {
				at, aerr := e.Store.WatchAnswered(key)
				if aerr != nil {
					fmt.Fprintf(Diagnostics, "watch %s: %v\n", key.SessionID, aerr)
				}
				return &watcherStop{keepers: keepers, answered: at}, err
			}
		} else {
			failures = 0
			if !answered {
				answered = true
				if err := e.Store.SetWatchAnswered(key, e.Now()); err != nil {
					fmt.Fprintf(Diagnostics, "watch %s: %v\n", key.SessionID, err)
				}
			}
		}
		if !sleep(ctx, watchEvery) {
			return nil, ctx.Err()
		}
	}
}

// noteWatcherStopped keeps watcher_stopped in the Epic's Hub inbox as the
// watcher gives up: departures, the lead's watchdog, and its attention rows
// stop until the lead's next turn starts a watcher again. It is kept once
// per outage: per lead lease and the watcher's last successful look, so the
// watchers that fail one after another without a look between tell it
// once, and a later outage after a look is told anew. It goes under the
// close fence (keepFencedAttentionInHub), so a closing or closed Epic keeps
// nothing; the row is rung as any other, and caught up when that fails.
func (e Env) noteWatcherStopped(ctx context.Context, key core.SessionKey, stop watcherStop, cause error) {
	if len(stop.keepers) == 0 {
		return
	}
	lead, answered := stop.keepers[0], stop.answered
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), watchBudget)
	defer cancel()
	body := fmt.Sprintf("The session watcher of Epic %s stopped after %d failed looks in a row (last: %s): departures, the lead's watchdog, and its attention are not reconciled until %s (%s) starts a turn. Check `rex whoami` and `corex epic show %s --fields lifecycle,members`.",
		lead.SessionID, watchGiveUp, oneLine(cause.Error(), 300), lead.Handle, lead.Role, lead.SessionID)
	occurrence := lead.adoptedAt().UTC().Format(time.RFC3339Nano) + "/" + answered.UTC().Format(time.RFC3339Nano)
	kept, added, err := e.keepFencedAttentionInHub(ctx, lead, attentionWatcherStopped, occurrence, body)
	if err != nil {
		fmt.Fprintf(Diagnostics, "keep %s of %s in the Hub's inbox: %v\n", attentionWatcherStopped, lead.Handle, err)
	} else if kept != nil && added {
		e.ringHub(ctx, *kept)
	}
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
func (e Env) watchOnce(ctx context.Context, key core.SessionKey, keepers []agent) error {
	return e.watchOnceWithTracker(ctx, key, keepers, newAttentionRingTracker())
}

func (e Env) watchOnceWithTracker(ctx context.Context, key core.SessionKey, keepers []agent, tracker *attentionRingTracker) (err error) {
	ctx, cancel := context.WithTimeout(ctx, watchBudget)
	defer cancel()
	// cut is why the look left out what it still had to do for the session's
	// agents: its time ran out. It is logged once, with the time each phase
	// took, and never counted against the watcher.
	var cut error
	phases := startPhases()
	defer func() { e.logLook(keepers, phases, cmp.Or(err, cut)) }()
	lead, err := e.leadRuleOf(key)
	if err != nil {
		return err
	}
	s, programs, err := e.glancePrograms(ctx, key)
	phases.end("programs")
	if errors.Is(err, rex.ErrNotFound) {
		// The session itself is gone: its agents' blocks went with it.
		_, err := e.collect(ctx, func(r agent) bool { return r.Server == key.Server && r.SessionID == key.SessionID })
		phases.end("collect")
		return err
	}
	if err != nil {
		return err
	}
	err = errors.Join(e.followMoves(ctx, s), e.collectUnsettled(ctx, s, programs))
	phases.end("collect")
	if err != nil {
		return err
	}
	cut = e.superviseWatched(ctx, key, keepers)
	phases.end("wakers")
	var screens glanceTerm
	var tabErr error
	if cut == nil {
		// Read after what may have taken a while, so the tabs follow the
		// labels as they are and the watchdog sees the panes as they are.
		if s, screens, cut = e.glanceScreens(ctx, s, programs); cut == nil {
			tabErr = e.followTabs(ctx, s)
		}
	}
	phases.end("screens")
	for _, r := range keepers {
		// The watchdog's own failures are logged, never counted against the
		// watcher: a layout call that times out must not end the session's watch.
		if cut == nil && lead.holds(r) {
			cut = e.watchdogWithTracker(ctx, r, s, screens, tracker)
		}
	}
	phases.end("watchdog")
	// Like the watchdog's, a failed rebuild is logged, never counted against
	// the watcher. A look out of time leaves it to the next one: the pulse
	// still differs then.
	var view SessionView
	if ctx.Err() == nil {
		var err error
		if view, err = e.refreshMovedView(ctx, key); err != nil {
			fmt.Fprintf(Diagnostics, "rebuild the view of %s: %v\n", key.SessionID, err)
		}
	}
	phases.end("view")
	attErr := e.watchAttention(ctx, key)
	// Failures in the new lead-turn and catch-up paths are isolated from
	// watchGiveUp and from the existing member-wait path above.
	e.watchLeadTurnAttention(ctx, key, tracker)
	if cut == nil && ctx.Err() == nil {
		e.watchStandstill(ctx, key, view, screens, tracker)
	}
	e.catchUpHubRings(ctx, key, tracker)
	phases.end("attention")
	// Last, so that a waker that is slow to start costs none of the above.
	if cut == nil && ctx.Err() == nil {
		e.superviseAtRest(ctx, key, keepers, tracker)
		phases.end("rest")
	}
	return errors.Join(tabErr, attErr)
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
	pulse, err := e.sessionPulse(key)
	if err != nil {
		return SessionView{}, err
	}
	if b, ok, err := e.Store.ReadView(key.SessionID); err != nil {
		return SessionView{}, err
	} else if ok {
		var prev SessionView
		if json.Unmarshal(b, &prev) == nil && prev.AsOf.Pulse == pulse.Digest() {
			prev.ageTo(e.Now())
			return prev, nil
		}
	}
	r, err := e.refreshView(ctx, key, ProgressReport{})
	return r.SessionView, err
}

// watchAttention keeps in the Epic's Hub inbox, once per wait, each live
// member of session key whose attention marks a wait on the user (attention),
// rings the Hub's personal agent for it, and resolves any open dialog_wait
// intervention whose dialog cleared, whose member moved to a newer dialog,
// turn, or incarnation, or whose member departed. When evidence for a member
// cannot be read, its open dialog_wait interventions are preserved.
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
		marks, err := e.attention(r)
		if err != nil {
			errs = append(errs, err)
			unreadable[r.Handle] = true
			continue
		}
		for _, m := range marks {
			since, ok := strings.CutPrefix(m, attentionWaiting+"@")
			if !ok {
				continue
			}
			hasActiveMark[r.Handle] = true
			body := fmt.Sprintf("%s (%s) in Epic %s has waited on the user since %s: a prompt or dialog in its pane needs an answer only the user gives. `corex epic show %s --fields members` shows it.", r.Handle, r.Role, r.SessionID, since, r.SessionID)
			kept, err := e.keepAttentionInHub(ctx, r, attentionWaiting, since, body)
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
// untouched, and errors are logged rather than returned to watchGiveUp.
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

// catchUpHubRings sweeps this active Epic's Hub (sweepHub): every entry
// still owed a ring there, of any open Epic of the Hub, with bounded retries
// and exponential backoff.
func (e Env) catchUpHubRings(ctx context.Context, key core.SessionKey, tracker *attentionRingTracker) {
	if err := e.refuseClosed(key.SessionID); err != nil {
		if !isEpicClosedRefusal(err) {
			fmt.Fprintf(Diagnostics, "catch-up ring close check for %s: %v\n", key.SessionID, err)
		}
		return
	}
	hub, err := e.epicHub(key.SessionID)
	if err != nil {
		fmt.Fprintf(Diagnostics, "catch-up ring hub lookup for %s: %v\n", key.SessionID, err)
		return
	}
	if err := e.sweepHub(ctx, hub, tracker); err != nil {
		fmt.Fprintf(Diagnostics, "catch-up ring sweep of %s: %v\n", hub, err)
	}
}
