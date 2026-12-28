package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/detect"
	"github.com/loaful/corex/internal/logs"
)

// The lead's watchdog runs inside the session watcher's tick (watcher.go). For every
// live agent of the lead's session it looks for mail the injector could not
// deliver for StuckFor, and acts only on the one shape it can fix without
// the user: a pane too small to draw the input box. Without touching what
// the user looks at, it detaches that block from its window (the program
// keeps running and no client owns the terminal any more), resizes it to
// RecoverColumns x RecoverRows, which a terminal nobody owns takes at once,
// verifies the size and an empty box, hands the mail to the injector, and
// places the block in the session's overflow tab, where it keeps that size
// until the user opens the tab. Every other stuck shape it only reports to
// the lead: a trust or permission dialog, a draft in the box, a box
// that stays missing at a normal size, a pane the user moved meanwhile, a
// recovery that did not take.

// actBudget bounds one layout action sequence. It is cut from the parent's
// cancellation, not its deadline: the watcher's tick budget (watchBudget)
// must not leave a block detached halfway.
const actBudget = 20 * time.Second

// settleFor bounds waiting for the agent to redraw after a resize.
const settleFor = 3 * time.Second

// watchdogWithTracker looks at every live agent in s for its lead orch. What fails for
// one agent is logged as that agent's and swallowed: a failing watchdog must
// not stop the session watcher. When ctx ends, the watchdog ends with it, and
// the error says at whom and how many agents it leaves for the next look: no
// later agent could be read either, and each would log the same stall again.
//
// The looks read the panes through term, the look's glance; what a look then
// does to a pane reads it anew.
func (e Env) watchdogWithTracker(ctx context.Context, orch agent, s Session, term Terminal, tracker *attentionRingTracker) error {
	recs, err := e.agents()
	if err != nil {
		e.wdLog(orch, agent{}, "records", "", err.Error())
		return nil
	}
	recs = slices.DeleteFunc(recs, func(r agent) bool { return !r.Live() || !s.holds(r) })
	for i, r := range recs {
		err := ctx.Err()
		if err == nil {
			err = e.watchAgent(ctx, orch, s, term, r, tracker)
		}
		if err != nil {
			return fmt.Errorf("stopped at %s, %d of %d agents not looked at: %w", r.Handle, len(recs)-i, len(recs), err)
		}
	}
	return nil
}

// watchAgent takes each of the watchdog's looks at r in turn. It returns an
// error only once ctx has ended (ownFailure).
func (e Env) watchAgent(ctx context.Context, orch agent, s Session, term Terminal, r agent, tracker *attentionRingTracker) error {
	if !core.RoleCaps(r.Role).Supervised {
		// An agent its role does not supervise is not the lead's to supervise or move,
		// and never leaks into worker mail, yet the user's desktop still hears of
		// a dialog it waits at, and once per episode of stuck delivery (e.g. frozen
		// OSC working).
		if err := e.ownFailure(ctx, orch, r, e.blocked(ctx, orch, s, term, r)); err != nil {
			return err
		}
		if r.Kind.InProcess() {
			return nil
		}
		return e.ownFailure(ctx, orch, r, e.watchStuckDelivery(ctx, orch, r, e.Paths.Root(), nil))
	}
	if !r.Kind.InProcess() {
		if err := e.ownFailure(ctx, orch, r, e.watchPeer(ctx, orch, s, term, r)); err != nil {
			return err
		}
	}
	if err := e.ownFailure(ctx, orch, r, e.healthWithTracker(ctx, orch, s, term, r, tracker)); err != nil {
		return err
	}
	return e.ownFailure(ctx, orch, r, e.blocked(ctx, orch, s, term, r))
}

// ownFailure logs err, what a look at r failed with, as r's own, and returns
// it instead once ctx has ended: then it is the look's.
func (e Env) ownFailure(ctx context.Context, orch, r agent, err error) error {
	if err == nil || ctx.Err() != nil {
		return err
	}
	e.wdLog(orch, r, "error", "", err.Error())
	return nil
}

// look is what the watchdog saw of one agent.
type look struct {
	unread   int
	code     string // the injector's deferral reason
	since    time.Time
	cause    core.Cause // why the doorbells since then did not ring
	activity core.AgentActivity
	box      detect.Box
	columns  int
	rows     int
	owner    string
	lines    []string
	window   string // "" when detached
}

func (e Env) observe(ctx context.Context, term Terminal, rec agent, unread []string, history []core.Attempt) (look, bool, error) {
	arrived, left := amq.OldestArrival(e.Paths.Root(), string(rec.Handle), unread)
	l := look{unread: left}
	var stuck bool
	if l.code, l.since, stuck = core.Stuck(history, left, arrived, e.Now()); !stuck {
		return l, false, nil
	}
	l.cause = core.CauseOf(history, l.since)
	snap, err := e.assessActivity(ctx, activityRequest{Terminal: term, Agent: &rec, Block: rec.BlockID, Policy: FullScreen})
	if err != nil {
		return l, false, err
	}
	l.activity = snap.Activity
	l.box = snap.Verdict.Box
	l.lines = lastLines(snap.VT, core.ReportLines)
	size, err := term.Size(ctx, rec.BlockID)
	if err != nil {
		return l, false, err
	}
	l.columns, l.rows, l.owner = size.Columns, size.Rows, size.Owner
	blk, err := term.InspectBlock(ctx, rec.BlockID)
	if err != nil {
		return l, false, err
	}
	l.window = blk.WindowID
	return l, true, nil
}

// watchPeer decides and acts for one agent. Whatever a step did, the look
// ends by settling the episode: a block out of every window is placed again,
// and an episode ends only once its block is in a window.
func (e Env) watchPeer(ctx context.Context, orch agent, s Session, term Terminal, rec agent) (err error) {
	defer func() {
		if serr := e.settleEpisode(ctx, orch, rec, s); serr != nil && err == nil {
			err = serr
		}
	}()
	return e.stepPeer(ctx, orch, s, term, rec)
}

func (e Env) stepPeer(ctx context.Context, orch agent, s Session, term Terminal, rec agent) error {
	unread, err := amq.Unread(e.Paths.Root(), string(rec.Handle))
	if err != nil {
		return err
	}
	history, err := e.Store.InjectHistory(rec.Handle)
	if err != nil {
		return err
	}
	ep, open, err := e.Store.Episode(rec.BlockID)
	if err != nil {
		return err
	}
	if open {
		// The journal says what was attempted; the block says what took,
		// whoever's run the episode was: a detach it did not journal still
		// leaves a block to place.
		if err := e.reconcile(ctx, orch, rec, &ep); err != nil {
			return err
		}
	}
	if open && !ep.Of(rec.Handle, rec.pid()) {
		if ep.Placement == core.Detached {
			return nil // settled (placed, then ended) before this agent gets one
		}
		e.wdLog(orch, rec, "episode-end", ep.ID, "another agent runs in the block")
		if err := e.Store.ClearEpisode(rec.BlockID); err != nil {
			return err
		}
		open = false
	}
	if _, over := core.EpisodeEnd(len(unread), history); open && over {
		return nil // settling ends the episode
	}
	l, stuck, err := e.observe(ctx, term, rec, unread, history)
	if err != nil || !stuck {
		return err
	}
	if !open {
		now := e.Now()
		ep = core.Episode{ID: fmt.Sprintf("%s-%d", rec.Handle, now.Unix()), Handle: rec.Handle, Block: rec.BlockID, PID: rec.pid(), Session: s.id, StartedAt: now, Reported: map[string]time.Time{}}
	}
	obs := core.ActivityObservationFrom(l.activity, e.Now())
	e.wdLogCause(orch, rec, "observe", ep.ID, l.cause, fmt.Sprintf("unread %d, %s %s since %s, %dx%d owner %q in %q, status %s/%s, box %s", l.unread, lastProgress(history), l.code, core.Ago(e.Now().Sub(l.since)), l.columns, l.rows, l.owner, l.window, obs.State, obs.Kind, l.box))

	_, awaiting := l.activity.(core.AwaitingUser)
	switch {
	case ep.Placement == core.Theirs:
		return e.report(ctx, orch, s, rec, &ep, core.ReportMovedByUser, fmt.Sprintf("Its pane is no longer where the watchdog put it (the %s tab), so the watchdog leaves it alone.", core.OverflowTab), l.cause, l.lines)
	// Zero keystrokes on any dialog or draft. A trust screen or a blocked
	// prompt is the blocked look's to report (blocked.go), mail or not.
	case awaiting:
		return nil
	case l.box == detect.BoxDraft:
		return e.report(ctx, orch, s, rec, &ep, core.ReportDraft, "Its input box holds a draft, so no doorbell can be typed.", l.cause, l.lines)
	case ep.Moved() && l.code == core.CodeBoxNotFound:
		return e.continueRecovery(ctx, orch, s, rec, &ep, l)
	}
	if !core.MayMove(l.code, l.columns, l.rows) {
		if last := history[len(history)-1]; core.CannotRing(last.Outcome) {
			return e.report(ctx, orch, s, rec, &ep, core.ReportUndelivered, fmt.Sprintf("No doorbell can be typed on this install (%s: %s), and amq does not ring again until new mail arrives.", last.Code, last.Note), l.cause, l.lines)
		}
		if l.code == core.CodeBoxNotFound {
			return e.report(ctx, orch, s, rec, &ep, core.ReportBoxNotFound, fmt.Sprintf("Its pane measures %dx%d, large enough, yet doorbells find no input box.", l.columns, l.rows), l.cause, l.lines)
		}
		return e.report(ctx, orch, s, rec, &ep, core.ReportUndelivered, fmt.Sprintf("Every doorbell since %s deferred with %s.", core.Ago(e.Now().Sub(l.since)), l.cause.Codes()), l.cause, l.lines)
	}
	if ep.Attempts >= core.MaxAttempts {
		return e.report(ctx, orch, s, rec, &ep, core.ReportRecoveryFailed, fmt.Sprintf("Its pane could not be recovered after %d attempts.", ep.Attempts), l.cause, l.lines)
	}
	v, err := e.recover(ctx, orch, rec, &ep, s, l)
	return e.handOff(ctx, orch, rec, &ep, v, err)
}

// continueRecovery continues a recovery whose block the watchdog moved and whose mail
// is still undelivered: resize it if that never took and nobody renders it,
// verify it, and hand the mail over. A recovery already reported failed, or
// out of attempts, is left to the injector, which keeps ringing on its own.
func (e Env) continueRecovery(ctx context.Context, orch agent, s Session, rec agent, ep *core.Episode, l look) error {
	if _, failed := ep.Reported[core.ReportRecoveryFailed]; failed {
		return nil
	}
	if ep.Attempts >= core.MaxAttempts {
		return e.report(ctx, orch, s, rec, ep, core.ReportRecoveryFailed, fmt.Sprintf("Its pane could not be recovered after %d attempts.", ep.Attempts), l.cause, l.lines)
	}
	var v verdict
	var err error
	if !ep.Resized && l.owner == "" {
		v, err = e.resize(ctx, orch, rec, ep)
	} else {
		v, err = e.verify(ctx, orch, rec, ep.ID)
	}
	if err == nil && v == notReady {
		detail := fmt.Sprintf("A client renders its pane at %dx%d, yet doorbells still find no input box.", l.columns, l.rows)
		if ep.Resized {
			detail = fmt.Sprintf("Its pane was resized to %dx%d, yet doorbells still find no input box (it measures %dx%d now).", core.RecoverColumns, core.RecoverRows, l.columns, l.rows)
		}
		return e.report(ctx, orch, s, rec, ep, core.ReportRecoveryFailed, detail, l.cause, l.lines)
	}
	return e.handOff(ctx, orch, rec, ep, v, err)
}

// handOff gives the mail to the injector once a step found the pane ready;
// a step that failed counts an attempt. It runs after that step returned, so
// the injector takes the block's lock itself. Placement and the end of the
// episode are settleEpisode's.
func (e Env) handOff(ctx context.Context, orch agent, rec agent, ep *core.Episode, v verdict, err error) error {
	if err != nil {
		ep.Attempts++
		_ = e.Store.PutEpisode(*ep)
		return err
	}
	if v != ready {
		return nil
	}
	// Like recover, the delivery takes a budget of its own (Inject's), not
	// what is left of the watcher's tick: a pane just made ready is rung.
	o := e.Inject(context.WithoutCancel(ctx), InjectRequest{Handle: rec.Handle, Root: e.Paths.Root()})
	e.wdLog(orch, rec, "inject", ep.ID, string(o.Progress)+" "+o.Code)
	return nil
}

// settleEpisode ends every look at rec: a block out of every window is
// placed (one try per look; a failure counts and is retried next look), and
// an episode whose mail arrived, or that another agent's run left, ends once
// its block is in a window.
func (e Env) settleEpisode(ctx context.Context, orch, rec agent, s Session) error {
	ep, open, err := e.Store.Episode(rec.BlockID)
	if err != nil || !open {
		return err
	}
	if ep.Placement == core.Detached {
		if err := e.place(ctx, orch, rec, &ep, s); err != nil {
			return err
		}
	}
	if !ep.Of(rec.Handle, rec.pid()) {
		e.wdLog(orch, rec, "episode-end", ep.ID, "another agent runs in the block")
		return e.Store.ClearEpisode(rec.BlockID)
	}
	unread, err := amq.Unread(e.Paths.Root(), string(rec.Handle))
	if err != nil {
		return err
	}
	history, err := e.Store.InjectHistory(rec.Handle)
	if err != nil {
		return err
	}
	if why, over := core.EpisodeEnd(len(unread), history); over {
		e.wdLog(orch, rec, "episode-end", ep.ID, why)
		return e.Store.ClearEpisode(rec.BlockID)
	}
	return nil
}

// recover detaches rec's block and resizes it, once, under the injector's
// lock and after re-reading everything the decision rested on.
func (e Env) recover(ctx context.Context, orch agent, rec agent, ep *core.Episode, s Session, l look) (v verdict, err error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), actBudget)
	defer cancel()
	unlock, err := e.Store.LockInject(ctx, rec.BlockID)
	if err != nil {
		return notReady, err
	}
	defer unlock()
	// Precondition, re-read under the lock.
	cur, ok, err := e.agentIn(Location{Server: rec.Server, Block: rec.BlockID})
	if err != nil {
		return notReady, err
	}
	if !ok || cur.Handle != rec.Handle || cur.pid() != rec.pid() || cur.Session() != rec.Session() || !cur.Live() {
		e.wdLog(orch, rec, "abort", ep.ID, "the record changed under the lock")
		return notReady, nil
	}
	if o, ok := e.checkBinding(ctx, rec); !ok {
		e.wdLog(orch, rec, "abort", ep.ID, "the pane does not show the agent: "+o.Code)
		return notReady, nil
	}
	snap, err := e.assessActivity(ctx, activityRequest{Agent: &rec, Block: rec.BlockID, Policy: FullScreen})
	if err != nil {
		return notReady, err
	}
	switch snap.Activity.(type) {
	case core.InTurn:
		e.wdLog(orch, rec, "abort", ep.ID, "the agent is working")
		return notReady, nil
	case core.AwaitingUser:
		e.wdLog(orch, rec, "abort", ep.ID, "the agent is blocked")
		return notReady, nil
	}
	// At this size the box cannot be seen, so a draft cannot be ruled out
	// here; the capture after the resize is the gate that matters (verify).
	if snap.Verdict.Box == detect.BoxDraft {
		e.wdLog(orch, rec, "abort", ep.ID, "a dialog or draft appeared")
		return notReady, nil
	}
	size, err := e.Rex.Size(ctx, rec.BlockID)
	if err != nil {
		return notReady, err
	}
	if !core.TinyPane(size.Columns, size.Rows) {
		e.wdLog(orch, rec, "abort", ep.ID, fmt.Sprintf("the pane grew to %dx%d on its own", size.Columns, size.Rows))
		return notReady, nil
	}
	if pending, ok, _ := e.Store.Pending(rec.BlockID); ok && pending != "" {
		e.wdLog(orch, rec, "abort", ep.ID, "the injector has a doorbell pending in this box")
		return notReady, nil
	}
	// The mail that made the pane stuck may have been read during the look.
	if unread, err := amq.Unread(e.Paths.Root(), string(rec.Handle)); err != nil {
		return notReady, err
	} else if len(unread) == 0 {
		e.wdLog(orch, rec, "abort", ep.ID, "the mail was read meanwhile")
		return notReady, nil
	}
	blk, err := e.Rex.InspectBlock(ctx, rec.BlockID)
	if err != nil {
		return notReady, err
	}
	if blk.WindowID != l.window {
		e.wdLog(orch, rec, "abort", ep.ID, "the pane moved between the look and the lock")
		return notReady, nil
	}
	ep.Window = blk.WindowID
	// The journal goes down before the detach, so a restart finds the block
	// either still placed (nothing happened) or detached (continue).
	if err := e.Store.PutEpisode(*ep); err != nil {
		return notReady, err
	}
	e.wdLog(orch, rec, "detach", ep.ID, fmt.Sprintf("from %s (was %dx%d, owner %q)", ep.Window, size.Columns, size.Rows, size.Owner))
	if err := e.Rex.DetachBlock(ctx, s.id, rec.BlockID); err != nil {
		return notReady, fmt.Errorf("detach: %w", err)
	}
	ep.Placement = core.Detached
	if err := e.Store.PutEpisode(*ep); err != nil {
		return notReady, err
	}
	return e.resize(ctx, orch, rec, ep)
}

// resize gives the detached block its recovery size; a terminal still owned
// by a client would ignore it, so that is checked first.
func (e Env) resize(ctx context.Context, orch agent, rec agent, ep *core.Episode) (verdict, error) {
	size, err := e.Rex.Size(ctx, rec.BlockID)
	if err != nil {
		return notReady, err
	}
	if size.Owner != "" {
		return notReady, fmt.Errorf("resize: the terminal is still owned by %s after detaching", size.Owner)
	}
	if err := e.Rex.ResizeBlock(ctx, rec.BlockID, core.RecoverColumns, core.RecoverRows); err != nil {
		return notReady, fmt.Errorf("resize: %w", err)
	}
	ep.Resized = true
	if err := e.Store.PutEpisode(*ep); err != nil {
		return notReady, err
	}
	e.wdLog(orch, rec, "resize", ep.ID, fmt.Sprintf("%dx%d requested", core.RecoverColumns, core.RecoverRows))
	return e.verify(ctx, orch, rec, ep.ID)
}

// verdict is what verify saw of a pane after a layout step.
type verdict int

const (
	// notReady: still too small, or no empty box yet.
	notReady verdict = iota
	// ready: large enough with an empty box; the mail can be handed over.
	ready
	// draftShown: the box holds a draft; the next look's observe reports
	// it, by then with the block placed.
	draftShown
)

// verify waits, briefly, for the agent to redraw at its size: large enough
// with an empty box is ready; a draft is never typed over. It only observes:
// it may run under the injector's lock, before the block is placed.
func (e Env) verify(ctx context.Context, orch agent, rec agent, epID string) (verdict, error) {
	var size rexSize
	var box detect.Box
	// Bounded by polls, not the clock: tests freeze Env.Now.
	poll := e.pollInterval()
	for left := int(e.settleWindow() / poll); ; left-- {
		sz, err := e.Rex.Size(ctx, rec.BlockID)
		if err != nil {
			return notReady, err
		}
		v, err := e.inspectBox(ctx, e.Rex, rec.Kind, rec.BlockID, "")
		if err != nil {
			return notReady, err
		}
		size, box = rexSize{sz.Columns, sz.Rows}, v.Box
		if box == detect.BoxDraft {
			e.wdLog(orch, rec, "verify", epID, fmt.Sprintf("%dx%d, a draft in the box", sz.Columns, sz.Rows))
			return draftShown, nil
		}
		if !core.TinyPane(size.columns, size.rows) && box == detect.BoxEmpty {
			break
		}
		if left <= 0 || !sleep(ctx, poll) {
			e.wdLog(orch, rec, "verify", epID, fmt.Sprintf("%dx%d, box %s: not ready", size.columns, size.rows, box))
			return notReady, nil
		}
	}
	e.wdLog(orch, rec, "verify", epID, fmt.Sprintf("%dx%d, box empty", size.columns, size.rows))
	return ready, nil
}

type rexSize struct{ columns, rows int }

// reconcile brings the journal up to what the block shows: a detach that
// took before the journal said so, a block that sits in the overflow tab, a
// block the user placed elsewhere (theirs from then on).
func (e Env) reconcile(ctx context.Context, orch agent, rec agent, ep *core.Episode) error {
	if ep.Placement == core.Theirs {
		return nil
	}
	blk, err := e.Rex.InspectBlock(ctx, rec.BlockID)
	if err != nil {
		return err
	}
	next := found(*ep, blk.WindowID, blk.Placement == "detached")
	if next == ep.Placement {
		return nil
	}
	e.wdLog(orch, rec, "reconcile", ep.ID, fmt.Sprintf("the block is %s; the journal said %s", placementName(next), placementName(ep.Placement)))
	ep.Placement = next
	return e.Store.PutEpisode(*ep)
}

// found is where ep's block is, read from Rex: out of every window, in the
// overflow tab chosen for it, still in its own window when nothing was
// moved, and otherwise wherever the user put it.
func found(ep core.Episode, window string, detached bool) core.Placement {
	switch {
	case detached || window == "":
		return core.Detached
	case ep.Placement == core.InWindow:
		return core.InWindow
	case ep.Overflow != "" && window == ep.Overflow:
		return core.InOverflow
	default:
		return core.Theirs
	}
}

func placementName(p core.Placement) string {
	if p == core.InWindow {
		return "in its window"
	}
	return string(p)
}

// place puts the detached block in the session's overflow tab, which is not
// rendered until the user opens it, so the block keeps its size. The tab is
// journaled before the move, so only a block found there counts as placed;
// one found elsewhere was placed by the user. A failure is reported once
// under its own code, closes the shell a new tab was made with, and is
// retried on every look; it spends none of the recovery's attempts.
func (e Env) place(ctx context.Context, orch agent, rec agent, ep *core.Episode, s Session) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), actBudget)
	defer cancel()
	blk, err := e.Rex.InspectBlock(ctx, rec.BlockID)
	if err != nil {
		return err
	}
	if blk.WindowID != "" {
		ep.Placement = found(*ep, blk.WindowID, false)
		if ep.Placement == core.Theirs {
			e.wdLog(orch, rec, "place", ep.ID, "the user placed the block in "+blk.WindowID+"; it is theirs")
		}
		return e.Store.PutEpisode(*ep)
	}
	overflow, anchor, shell, err := e.overflowTab(ctx, s.id)
	if err == nil {
		ep.Overflow = overflow
		err = e.Store.PutEpisode(*ep)
	}
	if err == nil {
		err = e.Rex.MoveBlock(ctx, s.id, rec.BlockID, anchor)
	}
	if shell != "" {
		// The tab's first shell only anchored the move; a later look finds
		// the tab by its label, or makes it again.
		if cerr := e.Rex.CloseBlock(ctx, shell); cerr != nil {
			e.wdLog(orch, rec, "warn", ep.ID, "the overflow tab's shell stays open: "+cerr.Error())
		}
	}
	if err != nil {
		if rerr := e.report(ctx, orch, s, rec, ep, core.ReportPlaceFailed, "Its pane is detached from every window and could not be placed in the "+core.OverflowTab+" tab: "+err.Error()+". The watchdog retries; `rex move` places it by hand.", e.causeNow(rec), nil); rerr != nil {
			return rerr
		}
		return err
	}
	ep.Placement = core.InOverflow
	e.wdLog(orch, rec, "place", ep.ID, "in "+overflow)
	return e.Store.PutEpisode(*ep)
}

// overflowTab finds the session's overflow window and a block in it to
// anchor on, creating the window (with a shell to close afterwards) when it
// does not exist.
func (e Env) overflowTab(ctx context.Context, session string) (window, anchor, shell string, err error) {
	sess, err := e.Rex.InspectSession(ctx, session)
	if err != nil {
		return "", "", "", err
	}
	for _, w := range sess.Windows {
		if w.Label != core.OverflowTab {
			continue
		}
		blocks, err := e.Rex.ListBlocks(ctx, session)
		if err != nil {
			return "", "", "", err
		}
		for _, b := range blocks {
			if b.WindowID == w.ID {
				return w.ID, b.ID, "", nil
			}
		}
	}
	window, shell, err = e.Rex.NewTab(ctx, session, core.OverflowTab)
	return window, shell, shell, err
}

// causeNow is why rec's doorbells did not ring over the last StuckFor, for a
// report about the pane rather than about a run of deferrals.
func (e Env) causeNow(rec agent) core.Cause {
	history, err := e.Store.InjectHistory(rec.Handle)
	if err != nil {
		return core.Cause{}
	}
	return core.CauseOf(history, e.Now().Add(-core.StuckFor))
}

// report tells the lead once per code per episode, in the stuck
// peer's name; a report about the lead's own pane goes where
// findingRecipient says, since its own inbox is the one that is stuck.
func (e Env) report(ctx context.Context, orch agent, s Session, rec agent, ep *core.Episode, code, detail string, cause core.Cause, lines []string) error {
	if ep.Reported == nil {
		ep.Reported = map[string]time.Time{}
	}
	if _, done := ep.Reported[code]; done {
		return nil
	}
	subject, body := core.WatchdogReport(peerOf(rec), *ep, code, detail, cause, lines, e.Now())
	to, ok := e.findingRecipient(s, rec, orch)
	if !ok {
		e.desktop(ctx, rec.pane(), "corex", string(rec.Handle)+": "+code+", and no agent of another model family is in the session. "+cause.Sentence())
		e.wdLogCause(orch, rec, "report-desktop", ep.ID, cause, code+": no other family in the session")
		ep.Reported[code] = e.Now()
		return e.Store.PutEpisode(*ep)
	}
	if to != orch.Handle {
		body += "\n\nSent to you because the finding is about the lead " + string(orch.Handle) + " itself."
	}
	if err := e.sendSystem(ctx, rec.Handle, to, subject, body); err != nil {
		return err
	}
	ep.Reported[code] = e.Now()
	if err := e.Store.PutEpisode(*ep); err != nil {
		return err
	}
	e.wdLogCause(orch, rec, "report", ep.ID, cause, code+": "+detail)
	return nil
}

// errDesktopOff is notifyDesktop's answer while COREX_NO_DESKTOP is set.
var errDesktopOff = errors.New("desktop notices are turned off (COREX_NO_DESKTOP)")

// desktopOS is the platform notifyDesktop shows notifications on.
var desktopOS = runtime.GOOS

// notifyDesktop shows text on the user's desktop: osascript on macOS,
// notify-send on Linux. Its error says the user was not shown it:
// errDesktopOff when COREX_NO_DESKTOP turns it off, else another platform, or
// a notifier that fails or does not answer within ctx (at most 5 s). A hook's caller passes what is left of its budget.
// WaitDelay bounds the wait for output a notifier's child still holds.
func notifyDesktop(ctx context.Context, title, text string) error {
	if os.Getenv("COREX_NO_DESKTOP") != "" {
		return errDesktopOff
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var cmd *exec.Cmd
	switch desktopOS {
	case "darwin":
		// The words are the script's arguments, never its source: AppleScript
		// has no escape for what Go quotes, such as a full-width space.
		cmd = exec.CommandContext(ctx, "osascript", "-e", "on run argv",
			"-e", "display notification (item 2 of argv) with title (item 1 of argv)", "-e", "end run", "--", title, text)
	case "linux":
		cmd = exec.CommandContext(ctx, "notify-send", "--app-name=corex", "--", title, text)
	default:
		return fmt.Errorf("no desktop notifier on %s", desktopOS)
	}
	cmd.WaitDelay = 100 * time.Millisecond
	if out, err := cmd.CombinedOutput(); err != nil {
		if msg := strings.TrimSpace(string(out)); msg != "" {
			return fmt.Errorf("%s: %w: %s", cmd.Args[0], err, oneLine(msg, 200))
		}
		return fmt.Errorf("%s: %w", cmd.Args[0], err)
	}
	return nil
}

// wdLog appends one JSON line per step to logs/watchdog.log: who looked,
// at whom, what was seen, what was done. Drafts and raw screens stay out.
func (e Env) wdLog(orch, rec agent, step, episode, detail string) {
	e.wdAppend(orch, rec, step, episode, detail, nil)
}

// wdLogCause is wdLog for a stuck delivery, with its cause as a field.
func (e Env) wdLogCause(orch, rec agent, step, episode string, cause core.Cause, detail string) {
	e.wdAppend(orch, rec, step, episode, detail, map[string]any{"cause": cause})
}

// wdAppend writes the line of wdLog, with the fields only some steps have.
func (e Env) wdAppend(orch, rec agent, step, episode, detail string, more map[string]any) {
	entry := map[string]any{"at": e.Now().UTC().Format(time.RFC3339), "orchestrator": orch.Handle, "handle": rec.Handle, "block": rec.BlockID, "step": step, "detail": detail}
	if episode != "" {
		entry["episode"] = episode
	}
	maps.Copy(entry, more)
	b, _ := json.Marshal(entry)
	_ = logs.Append(filepath.Join(e.Paths.Logs(), "watchdog.log"), b)
	if step == "error" {
		fmt.Fprintf(Diagnostics, "watchdog %s: %s\n", rec.Handle, detail)
	}
}

// checkUnsupervisedStuck runs after Env.Inject (outside LockInject) so roles no
// watchdog supervises (personal, consultant) and handles in sessions
// without a live lead never starve silently under frozen OSC working,
// repeated delivery deferrals, or a doorbell that cannot ring. The last is
// told by this very call: amq does not call again for that mail.
//
// a is the attempt just made, on the lease rang; logged says whether the
// handle's inject history holds it. When it does not (the ledger was busy),
// the check counts it anyway while rang still holds the handle: a doorbell
// that cannot ring is told by this call or by none, and an attempt on a
// lease since replaced says nothing about its successor's pane.
func (e Env) checkUnsupervisedStuck(ctx context.Context, r InjectRequest, a core.Attempt, logged bool, rang *agent) {
	if ctx.Err() != nil {
		return
	}
	o := a.Outcome
	if o.Progress == core.Failed && !core.CannotRing(o) || o.WaitsRightly() {
		return
	}
	rec, ok, err := e.agentOf(r.Handle)
	if err != nil || !ok || !e.shouldEscalateFromInject(rec) {
		return
	}
	if o.Progress == core.Accepted {
		why, _ := core.EpisodeEnd(1, []core.Attempt{a})
		_ = e.clearStuckDeliveryEpisode(ctx, agent{}, rec, why)
		return
	}
	root := r.Root
	if root == "" {
		root = e.Paths.Root()
	}
	var unlogged *core.Attempt
	if !logged && rang != nil {
		if held, _ := e.stillLeased(*rang); held {
			unlogged = &a
		}
	}
	_ = e.watchStuckDelivery(ctx, agent{}, rec, root, unlogged)
}

// shouldEscalateFromInject reports whether rec relies on desktop stuck-delivery
// escalation instead of a live session lead's watchPeer loop: every role no
// watchdog supervises (personal, consultant: RoleCaps) plus any
// handle whose session has no live lead.
func (e Env) shouldEscalateFromInject(rec agent) bool {
	if !rec.Live() || rec.BlockID == "" || rec.Kind.InProcess() {
		return false
	}
	if !core.RoleCaps(rec.Role).Supervised {
		return true
	}
	if !placed(rec) {
		return true
	}
	recs, err := e.agents()
	if err != nil {
		return false
	}
	rule, err := e.leadRuleOf(rec.Endpoint().Session())
	if err != nil {
		return false
	}
	for _, r := range recs {
		if r.Live() && r.Server == rec.Server && r.SessionID == rec.SessionID && rule.holds(r) {
			return false
		}
	}
	return true
}

// watchStuckDelivery escalates undelivered mail stuck for core.StuckFor on
// unsupervised roles (personal, consultant) and handles. It never moves
// panes or sends worker or lead mail; it deduplicates once per report code
// per episode under leaf LockHealth and alerts the user's desktop. unlogged,
// when set, is an attempt just made that rec's inject history could not
// record; it counts as the last.
func (e Env) watchStuckDelivery(ctx context.Context, orch agent, rec agent, root string, unlogged *core.Attempt) error {
	if !rec.Live() || rec.BlockID == "" || rec.Kind.InProcess() {
		return nil
	}
	unread, err := amq.Unread(root, string(rec.Handle))
	if err != nil {
		return err
	}
	history, err := e.Store.InjectHistory(rec.Handle)
	if err != nil {
		return err
	}
	if unlogged != nil {
		history = append(history, *unlogged)
	}
	if why, over := core.EpisodeEnd(len(unread), history); over {
		return e.clearStuckDeliveryEpisode(ctx, orch, rec, why)
	}
	arrived, left := amq.OldestArrival(root, string(rec.Handle), unread)
	if why, over := core.EpisodeEnd(left, history); over {
		return e.clearStuckDeliveryEpisode(ctx, orch, rec, why)
	}
	code, since, stuck := core.Stuck(history, left, arrived, e.Now())
	if !stuck {
		return nil
	}
	// The mail goes in once the user answers the dialog rec waits at, so the
	// notice of that dialog is the one to show, whatever held the mail up before,
	// and whoever looks next does not show it again. The mail has waited long
	// enough: the dialog need not stand.
	if code == core.CodeAgentBlocked || code == core.CodeTrustScreen {
		if mark, err := e.Store.HealthMark(rec.BlockID); err == nil && mark.BlockedOn != "" && mark.BlockedTold && mark.BlockedBy == turnKey(rec) {
			return nil
		}
	}
	if w, vt := e.dialogOf(ctx, rec); w.dialog != "" {
		return e.tellDialogOf(ctx, orch, rec, w, vt, 0)
	}
	reportCode := stuckReportCode(code)
	epID, notify, err := e.recordStuckDeliveryReport(ctx, rec, reportCode)
	if err != nil || !notify {
		return err
	}
	cause := core.CauseOf(history, since)
	detail := fmt.Sprintf("unread=%d, %s %s since %s", left, lastProgress(history), cause.Codes(), core.Ago(e.Now().Sub(since)))
	e.desktop(ctx, rec.pane(), "corex", fmt.Sprintf("%s (%s): mail stuck (%s). %s", rec.Handle, roleLabel(rec.Role), detail, cause.Sentence()))
	e.wdLogCause(orch, rec, "report-desktop", epID, cause, reportCode+": "+detail)
	return nil
}

// dialogOf is the dialog rec waits at now, with its screen; the wait is empty
// when there is none, or none can be read.
func (e Env) dialogOf(ctx context.Context, rec agent) (w wait, vt string) {
	on, err := e.envOn(rec.Server)
	if err != nil {
		return wait{}, ""
	}
	snap, err := on.assessActivity(ctx, activityRequest{Agent: &rec, Block: rec.BlockID, Policy: FullScreen})
	if err != nil {
		return wait{}, ""
	}
	return waitOf(snap.Activity), snap.VT
}

// recordStuckDeliveryReport records reportCode on rec's stuck-delivery episode
// under leaf LockHealth (no Rex or desktop I/O under the lock). It returns
// notify=true only when this call transitioned reportCode from unreported to
// reported and persisted the episode.
func (e Env) recordStuckDeliveryReport(ctx context.Context, rec agent, reportCode string) (epID string, notify bool, err error) {
	unlock, err := e.Store.LockHealth(ctx, rec.BlockID)
	if err != nil {
		return "", false, err
	}
	defer unlock()
	ep, open, err := e.Store.Episode(rec.BlockID)
	if err != nil {
		return "", false, err
	}
	now := e.Now()
	if !open || !ep.Of(rec.Handle, rec.pid()) {
		if open && ep.Placement == core.Detached {
			return "", false, nil
		}
		ep = core.Episode{
			ID:        fmt.Sprintf("%s-%d", rec.Handle, now.Unix()),
			Handle:    rec.Handle,
			Block:     rec.BlockID,
			PID:       rec.pid(),
			Session:   rec.SessionID,
			StartedAt: now,
			Reported:  map[string]time.Time{},
		}
	}
	if ep.Reported == nil {
		ep.Reported = map[string]time.Time{}
	}
	if !ep.Reported[reportCode].IsZero() {
		return ep.ID, false, nil
	}
	ep.Reported[reportCode] = now
	if err := e.Store.PutEpisode(ep); err != nil {
		return "", false, err
	}
	return ep.ID, true, nil
}

// clearStuckDeliveryEpisode ends rec's non-detached stuck-delivery episode once
// unread mail drains or delivers, so a future stall reports cleanly; why is
// what ended it (core.EpisodeEnd).
func (e Env) clearStuckDeliveryEpisode(ctx context.Context, orch agent, rec agent, why string) error {
	ep, open, err := e.Store.Episode(rec.BlockID)
	if err != nil || !open || !ep.Of(rec.Handle, rec.pid()) || ep.Placement != core.InWindow {
		return err
	}
	unlock, err := e.Store.LockHealth(ctx, rec.BlockID)
	if err != nil {
		return err
	}
	defer unlock()
	ep, open, err = e.Store.Episode(rec.BlockID)
	if err != nil || !open || !ep.Of(rec.Handle, rec.pid()) || ep.Placement != core.InWindow {
		return err
	}
	e.wdLog(orch, rec, "episode-end", ep.ID, why)
	return e.Store.ClearEpisode(rec.BlockID)
}

// lastProgress is how the last doorbell in history ended, for a stuck
// report's detail: deferred, or failed for one that cannot ring.
func lastProgress(history []core.Attempt) core.Progress {
	if len(history) == 0 {
		return core.Deferred
	}
	return history[len(history)-1].Progress
}

func stuckReportCode(code string) string {
	switch code {
	case core.CodeDraftInBox:
		return core.ReportDraft
	case core.CodeBoxNotFound:
		return core.ReportBoxNotFound
	default:
		return core.ReportUndelivered
	}
}

func roleLabel(role string) string {
	if role == "" {
		return "unsupervised"
	}
	return role
}
