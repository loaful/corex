package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/loaful/corex/internal/core"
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
	// watchGiveUp is how many looks in a row may fail before the watcher
	// exits: without a Rex server it would otherwise run forever. The
	// next turn of the session's lead starts a new one.
	watchGiveUp = 12

	// Bounded retry and exponential backoff settings for watcher catch-up
	// ringing of un-rung new attention rows.
	attentionRingMaxAttempts = 5
	attentionRingBaseBackoff = 10 * time.Second
	attentionRingMaxBackoff  = 5 * time.Minute
)

type attentionRingState struct {
	attempts int
	nextTry  time.Time
}

// attentionRingTracker bounds catch-up ringing retries and backoff per inbox
// DedupeKey across watcher ticks, and remembers, per Epic session and the
// Hub inbox its rows are in, the seq through which every attention row
// needs no more catch-up (its ring recorded, or a row catch-up never
// rings), so a tick reads only the rows after it. Seqs number one Hub's
// inbox: an Epic linked to another Hub starts from that inbox's first row.
type attentionRingTracker struct {
	rows    map[string]attentionRingState
	settled map[attentionInbox]int64
}

// attentionInbox is one Epic session's rows in one Hub's inbox.
type attentionInbox struct{ hub, session string }

func newAttentionRingTracker() *attentionRingTracker {
	return &attentionRingTracker{rows: map[string]attentionRingState{}, settled: map[attentionInbox]int64{}}
}

// settledThrough is the seq through which in's attention rows need no
// catch-up, 0 when none is known.
func (t *attentionRingTracker) settledThrough(in attentionInbox) int64 {
	if t == nil {
		return 0
	}
	return t.settled[in]
}

func (t *attentionRingTracker) settle(in attentionInbox, seq int64) {
	if t != nil && seq > t.settled[in] {
		t.settled[in] = seq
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
	if st.attempts >= attentionRingMaxAttempts {
		return false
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

func (t *attentionRingTracker) clear(key string) {
	if t == nil {
		return
	}
	delete(t.rows, key)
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

// isCatchUpAttentionSubject reports whether subject belongs to the new
// attention subjects eligible for bounded watcher catch-up ringing. Legacy
// subjects (waiting_on_the_human, lead_departed) are never swept.
func isCatchUpAttentionSubject(subject string) bool {
	if strings.HasPrefix(subject, attentionLeadFlagPfx) {
		return true
	}
	switch subject {
	case attentionGuardDenied, attentionStopThrash, attentionLeadStalled, attentionLeadError, attentionLeadLimit, attentionWatcherStopped:
		return true
	}
	return false
}

// ringTracked rings x while respecting tracker's retry bound and backoff;
// when tracker is nil, it falls back to ringHub directly.
func (e Env) ringTracked(ctx context.Context, x store.HubInboxEntry, tracker *attentionRingTracker) {
	if x.HubKey == "" || x.Seq == 0 {
		return
	}
	if tracker == nil {
		e.ringHub(ctx, x)
		return
	}
	now := e.Now()
	if !tracker.canTry(x.DedupeKey, now) {
		return
	}
	res, err := e.ringHubStatus(ctx, x)
	if err == nil && res.Status == NotifyNotified {
		tracker.clear(x.DedupeKey)
		return
	}
	if err != nil {
		fmt.Fprintf(Diagnostics, "ring the Hub's personal agent for inbox entry %d: %v\n", x.Seq, err)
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
	if err := os.MkdirAll(e.Paths.Logs(), 0o700); err != nil {
		return err
	}
	logf, err := os.OpenFile(filepath.Join(e.Paths.Logs(), "watch-"+fileName(rec.SessionID)+".log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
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
// the lock held and returns.
func (e Env) WatchSession(ctx context.Context, key core.SessionKey) error {
	stop, err := e.watchSession(ctx, key)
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

// watchSession is WatchSession's loop under the session's lock; stop is
// set when it ended on watchGiveUp failed looks.
func (e Env) watchSession(ctx context.Context, key core.SessionKey) (stop *watcherStop, err error) {
	lockCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	unlock, err := e.Store.LockWatch(lockCtx, key)
	if err != nil {
		return nil, nil
	}
	defer unlock()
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
		go e.sweepIfDue(ctx)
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
// its waker came up, which only its next hook would finish. A failure is
// logged; the next look tries again.
func (e Env) superviseWatched(ctx context.Context, key core.SessionKey, keepers []agent) {
	recs, err := e.agents()
	if err != nil {
		fmt.Fprintf(Diagnostics, "supervise the wakers of %s: %v\n", key.SessionID, err)
		return
	}
	for _, r := range recs {
		if !r.Live() || r.Server != key.Server || r.SessionID != key.SessionID {
			continue
		}
		if r.Adopted() && !slices.ContainsFunc(keepers, func(k agent) bool { return k.Handle == r.Handle }) {
			continue
		}
		if err := e.ensureWaker(ctx, r); err != nil {
			fmt.Fprintf(Diagnostics, "supervise the waker of %s: %v\n", r.Handle, err)
		}
	}
}

// watchOnce looks at session key once: it reconciles the session, runs the
// watchdog for its live lead (among keepers), rebuilds the session's view
// when it moved (refreshMovedView), keeps each wait on the user in the
// Epic's Hub inbox (watchAttention), forwards the lead's turn errors and turn
// limits, and rings this Epic's un-rung new attention rows.
func (e Env) watchOnce(ctx context.Context, key core.SessionKey, keepers []agent) error {
	return e.watchOnceWithTracker(ctx, key, keepers, newAttentionRingTracker())
}

func (e Env) watchOnceWithTracker(ctx context.Context, key core.SessionKey, keepers []agent, tracker *attentionRingTracker) error {
	ctx, cancel := context.WithTimeout(ctx, watchBudget)
	defer cancel()
	lead, err := e.leadRuleOf(key)
	if err != nil {
		return err
	}
	s, err := e.loadSession(ctx, key.Server, key.SessionID)
	if errors.Is(err, rex.ErrNotFound) {
		// The session itself is gone: its agents' blocks went with it.
		return e.collect(ctx, func(r agent) bool { return r.Server == key.Server && r.SessionID == key.SessionID })
	}
	if err != nil {
		return err
	}
	if err := e.CollectSession(ctx, s); err != nil {
		return err
	}
	e.superviseWatched(ctx, key, keepers)
	for _, r := range keepers {
		// The watchdog's own failures are logged, never counted against the
		// watcher: a layout call that times out must not end the session's watch.
		if lead.holds(r) {
			e.watchdogWithTracker(ctx, r, s, tracker)
		}
	}
	// Like the watchdog's, a failed rebuild is logged, never counted against
	// the watcher.
	if err := e.refreshMovedView(ctx, key); err != nil {
		fmt.Fprintf(Diagnostics, "rebuild the view of %s: %v\n", key.SessionID, err)
	}
	attErr := e.watchAttention(ctx, key)
	// Failures in the new lead-turn and catch-up paths are isolated from
	// watchGiveUp and from the existing member-wait path above.
	e.watchLeadTurnAttention(ctx, key, tracker)
	e.catchUpAttentionRings(ctx, key, tracker)
	return attErr
}

// refreshMovedView rebuilds session key's view.json (refreshView, keeping
// the lead's narrative and progress) when the session's pulse moved since
// the view was written; a quiet session costs no amq read.
func (e Env) refreshMovedView(ctx context.Context, key core.SessionKey) error {
	pulse, err := e.sessionPulse(key)
	if err != nil {
		return err
	}
	if b, ok, err := e.Store.ReadView(key.SessionID); err != nil {
		return err
	} else if ok {
		var prev SessionView
		if json.Unmarshal(b, &prev) == nil && prev.AsOf.Pulse == pulse.Digest() {
			return nil
		}
	}
	_, err = e.refreshView(ctx, key, RefreshRequest{})
	return err
}

// watchAttention keeps in the Epic's Hub inbox, once per wait, each live
// member of session key whose attention marks a wait on the user
// (attention), and rings the Hub's personal agent for it.
func (e Env) watchAttention(ctx context.Context, key core.SessionKey) error {
	members, err := e.sessionMembers(key)
	if err != nil {
		return err
	}
	var errs []error
	for _, r := range members {
		if !r.Live() {
			continue
		}
		marks, err := e.attention(r)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, m := range marks {
			since, ok := strings.CutPrefix(m, attentionWaiting+"@")
			if !ok {
				continue
			}
			body := fmt.Sprintf("%s (%s) in Epic %s has waited on the user since %s: a prompt or dialog in its pane needs an answer only the user gives. `corex epic show %s --fields members` shows it.", r.Handle, r.Role, r.SessionID, since, r.SessionID)
			errs = append(errs, e.noteAttentionInHub(ctx, r, attentionWaiting, since, body))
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

// catchUpAttentionRings rings this active Epic's un-rung new attention rows
// (such as guard_denied written by a store-only gate Env, or rows whose first
// ring found no live personal agent), skipping recorded notifications BEFORE
// calling ringHubStatus, with bounded retries and exponential backoff.
func (e Env) catchUpAttentionRings(ctx context.Context, key core.SessionKey, tracker *attentionRingTracker) {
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
	if hub == "" {
		return
	}
	// A recorded ring stays recorded, so the rows through the last tick's
	// settled seq are not read again.
	inbox := attentionInbox{hub: hub.Dir(), session: key.SessionID}
	entries, _, err := e.Store.QueryHubInbox(hub.Dir(), store.HubInboxQuery{Since: tracker.settledThrough(inbox), Epic: key.SessionID, Kind: store.InboxAttention})
	if err != nil {
		fmt.Fprintf(Diagnostics, "catch-up ring inbox read for %s: %v\n", key.SessionID, err)
		return
	}
	active := map[string]struct{}{}
	settled := true // every row read so far needs no more catch-up
	for _, x := range entries {
		if !isCatchUpAttentionSubject(x.Subject) || x.HubKey == "" || x.Seq == 0 || x.DedupeKey == "" {
			if settled {
				tracker.settle(inbox, x.Seq)
			}
			continue
		}
		if _, recorded, err := e.Store.Notification(hubInboxEventID(x)); err != nil {
			settled = false
			active[x.DedupeKey] = struct{}{}
			fmt.Fprintf(Diagnostics, "catch-up ring notification check for inbox entry %d: %v\n", x.Seq, err)
			continue
		} else if recorded {
			tracker.clear(x.DedupeKey)
			if settled {
				tracker.settle(inbox, x.Seq)
			}
			continue
		}
		settled = false
		active[x.DedupeKey] = struct{}{}
		e.ringTracked(ctx, x, tracker)
	}
	tracker.prune(active)
}
