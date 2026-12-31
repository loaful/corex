package app

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
)

// `corex epic stop` stops what an Epic's agents are doing and keeps the
// Epic: every agent in a turn gets its harness's interrupt key, and until
// something is said to the lead again (the Operator's message, or a prompt
// typed in its pane) no doorbell is typed into any of them (inject) and no
// hook tells them of mail (admitMail), so mail already on its way does not
// start the work again. The mail waits.

const (
	// attentionStopped is the inbox row of a stop, kept once the agents were
	// interrupted. It rings nobody: the Operator stopped the Epic itself.
	attentionStopped = "epic_stopped"

	// interruptKey ends a turn in every harness corex starts.
	interruptKey = "escape"
	// interruptTries is how often a turn that goes on is interrupted: the
	// first key may only leave a mode inside the turn.
	interruptTries = 3
	// interruptFor is how long an interrupted turn may take to end before
	// the next key.
	interruptFor = 3 * time.Second
	// stopLiftTries is how often an unfenced message reads the stop again
	// when another transition took the one it read (a prompt that resumed the
	// Epic, or a new stop).
	stopLiftTries = 3
)

// StopRequest names the Epic an Operator stops; Hub narrows it to an Epic of
// that Hub directory, as CloseRequest.Hub does.
type StopRequest struct {
	Session string
	Hub     string
	DryRun  bool
}

// StopResult is what a stop found and did, by agent.
type StopResult struct {
	SessionID string `json:"session_id"`
	// Stopped were in a turn and are at rest now (with DryRun: would be
	// interrupted); AtRest were in none.
	Stopped []core.Handle `json:"stopped"`
	AtRest  []core.Handle `json:"at_rest"`
	// Waiting are on a trust dialog, which takes no key from corex; Unknown
	// took the key, and nothing tells whether they were in a turn; Working did
	// not end their turn.
	Waiting []core.Handle `json:"waiting"`
	Unknown []core.Handle `json:"unknown"`
	Working []core.Handle `json:"working"`
	// Seq is the stop's entry in the Hub's inbox, 0 for an Epic of no Hub.
	Seq    int64 `json:"seq,omitempty"`
	DryRun bool  `json:"dry_run,omitempty"`
}

// StopEpicFor stops the work of the Epic r.Session for the Operator op, who
// may stop an Epic it may close. An Epic whose lead is not live yet is
// refused (no_live_lead): nothing would tell its turn from its start.
func (e Env) StopEpicFor(ctx context.Context, op Operator, r StopRequest) (StopResult, error) {
	res := StopResult{SessionID: r.Session, DryRun: r.DryRun, Stopped: []core.Handle{}, AtRest: []core.Handle{}, Waiting: []core.Handle{}, Unknown: []core.Handle{}, Working: []core.Handle{}}
	c, err := e.newCloser(op, r.Session, r.Hub)
	if err != nil {
		return res, err
	}
	epic, err := e.closeTarget(c, r.Session)
	if err != nil {
		return res, err
	}
	if err := e.refuseClosed(epic.SessionID); err != nil {
		return res, err
	}
	if _, err := e.liveLead(epic); err != nil {
		return res, err
	}
	agents, err := e.epicAgents(epic)
	if err != nil {
		return res, err
	}
	stop := store.EpicStop{SessionID: epic.SessionID, By: op.By(), At: e.Now().UTC()}
	if !r.DryRun {
		unlock, err := e.Store.LockEpicStop(ctx, epic.SessionID)
		if err != nil {
			return res, err
		}
		defer unlock()
		// Before the first key: a turn that ends now must not take the next
		// doorbell.
		if err := e.Store.PutEpicStop(stop); err != nil {
			return res, fmt.Errorf("record the stop: %w", err)
		}
	}
	var errs []error
	ends := make([]turnEnd, len(agents))
	interrupt := func(i int) {
		end, err := e.interrupt(ctx, agents[i], r.DryRun)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", agents[i].Handle, err))
		}
		if end != turnNone || ends[i] == turnGoesOn {
			ends[i] = end
		}
	}
	for i := range agents {
		interrupt(i)
	}
	// A prompt that reached the lead meanwhile, a doorbell typed just before
	// the stop or the user's own, ended the stop (resumeStopped): its turn is
	// stopped too, so the lead never works under a stop that holds its mail.
	for range interruptTries {
		if _, stands, err := e.Store.EpicStop(epic.SessionID); err != nil || stands || r.DryRun || len(agents) == 0 {
			break
		}
		if err := e.Store.PutEpicStop(stop); err != nil {
			errs = append(errs, fmt.Errorf("record the stop: %w", err))
			break
		}
		interrupt(0) // the lead (epicAgents)
	}
	for i, a := range agents {
		switch ends[i] {
		case turnEnded:
			res.Stopped = append(res.Stopped, a.Handle)
		case turnNone:
			res.AtRest = append(res.AtRest, a.Handle)
		case turnWaits:
			res.Waiting = append(res.Waiting, a.Handle)
		case turnUnknown:
			res.Unknown = append(res.Unknown, a.Handle)
		case turnGoesOn:
			res.Working = append(res.Working, a.Handle)
		}
	}
	if r.DryRun {
		return res, errors.Join(errs...)
	}
	// The stop is committed to the Epic's state record with its revision and
	// Hub change (projectStop), so the projection and its subscribers see it.
	if err := e.projectStop(ctx, epic.SessionID, e.Now()); err != nil {
		errs = append(errs, fmt.Errorf("record the stop in the Epic's state: %w", err))
	}
	if res.Seq, err = e.keepStop(ctx, epic, stop, res); err != nil {
		errs = append(errs, err)
	}
	if len(res.Working) > 0 && len(errs) == 0 {
		return res, fault.New(fault.FailedPrecondition, "%s did not end their turn after %d interrupts", joinHandles(res.Working), interruptTries).
			With("reason", "still_working").With("working", res.Working).
			WithHint("look at the pane; the stop stands, so no doorbell is typed there meanwhile")
	}
	return res, errors.Join(errs...)
}

// epicAgents are the live agents working in epic, its lead first.
func (e Env) epicAgents(epic core.SessionKey) ([]agent, error) {
	recs, err := e.agents()
	if err != nil {
		return nil, err
	}
	rule, err := e.leadRuleOf(epic)
	if err != nil {
		return nil, err
	}
	var lead, rest []agent
	for _, a := range recs {
		switch {
		case !a.Live() || a.SessionID != epic.SessionID || epic.Server != "" && a.Server != epic.Server || !core.RoleCaps(a.Role).Unrest:
		case rule.holds(a):
			lead = append(lead, a)
		default:
			rest = append(rest, a)
		}
	}
	return append(lead, rest...), nil
}

// turnEnd is how a stop left one agent.
type turnEnd int

const (
	turnGoesOn turnEnd = iota
	turnEnded
	turnNone
	turnWaits
	turnUnknown
)

// interrupt ends a's turn under its block's inject lock, so no doorbell is
// typed between the look and the key. It presses nothing at a prompt, where
// the key would edit the user's draft, nor on a trust dialog, where it may end
// the harness; on a permission or question dialog it declines, and the turn
// ends with it. An agent whose activity cannot be told gets one key at most.
func (e Env) interrupt(ctx context.Context, a agent, dryRun bool) (turnEnd, error) {
	on, err := e.envOn(a.Server)
	if err != nil {
		return turnGoesOn, err
	}
	unlock, err := e.Store.LockInject(ctx, a.BlockID)
	if err != nil {
		return turnGoesOn, err
	}
	defer unlock()
	if held, err := e.stillLeased(a); err != nil || !held {
		return turnNone, err
	}
	if o, ok := on.checkBinding(ctx, a); o.Code == core.CodeBlockGone || o.Code == core.CodeAgentGone {
		return turnNone, nil // it runs no more, and its turn ended with it
	} else if !ok {
		return turnGoesOn, fmt.Errorf("its pane does not hold it: %s", o.Note)
	}
	end, err := on.turnOf(ctx, a)
	if err != nil || end == turnNone || end == turnWaits {
		return end, err
	}
	if dryRun {
		return turnEnded, nil
	}
	for range interruptTries {
		if err := on.Rex.SendKeys(ctx, a.BlockID, interruptKey); err != nil {
			return turnGoesOn, fmt.Errorf("press %s: %w", interruptKey, err)
		}
		if end == turnUnknown {
			return turnUnknown, nil
		}
		for deadline := time.Now().Add(e.interruptWindow()); time.Now().Before(deadline); {
			if !sleep(ctx, e.pollInterval()) {
				return turnGoesOn, context.Cause(ctx)
			}
			now, err := on.turnOf(ctx, a)
			if err != nil {
				return turnGoesOn, err
			}
			if now == turnNone {
				return turnEnded, nil
			}
		}
	}
	return turnGoesOn, nil
}

// turnOf is a's turn as its pane shows it: turnNone at rest (its pane gone
// included), turnWaits on a trust dialog, turnUnknown when nothing tells, else
// turnGoesOn.
func (e Env) turnOf(ctx context.Context, a agent) (turnEnd, error) {
	snap, err := e.assessActivity(ctx, activityRequest{Agent: &a, Block: a.BlockID, Policy: FullScreen})
	if errors.Is(err, rex.ErrNotFound) {
		return turnNone, nil
	}
	if err != nil {
		return turnGoesOn, err
	}
	switch act := snap.Activity.(type) {
	case core.AtPrompt:
		return turnNone, nil
	case core.AwaitingUser:
		if act.Cause == core.AwaitTrust {
			return turnWaits, nil
		}
	case core.Unknown:
		return turnUnknown, nil
	}
	return turnGoesOn, nil
}

// keepStop keeps the stop's row in the Epic's Hub inbox under the close
// fence.
func (e Env) keepStop(ctx context.Context, epic core.SessionKey, stop store.EpicStop, res StopResult) (int64, error) {
	unlock, err := e.Store.LockEpicLifecycle(ctx)
	if err != nil {
		return 0, err
	}
	defer unlock()
	if err := e.refuseClosed(epic.SessionID); err != nil {
		return 0, err
	}
	hub, err := e.epicHub(epic.SessionID)
	if err != nil || hub == "" {
		return 0, err
	}
	body := fmt.Sprintf("The Operator (%s) stopped the work of Epic %s. The Epic stays open; the next message to its lead starts it again.", stop.By, epic.SessionID)
	for _, l := range []struct {
		what string
		hs   []core.Handle
	}{{"Interrupted", res.Stopped}, {"Waiting on a trust dialog in the pane", res.Waiting}, {"Sent the interrupt key, activity unknown", res.Unknown}, {"Still working", res.Working}} {
		if len(l.hs) > 0 {
			body += "\n" + l.what + ": " + joinHandles(l.hs)
		}
	}
	x, err := e.keepAttentionInHubFor(ctx, epic.SessionID, hub, stop.By, attentionStopped, stop.At.Format(time.RFC3339Nano), body)
	if err != nil || x == nil {
		return 0, err
	}
	return x.Seq, nil
}

// stopped reports whether rec's Epic has a standing stop.
func (e Env) stopped(rec agent) (bool, error) {
	if rec.SessionID == "" {
		return false, nil
	}
	_, ok, err := e.Store.EpicStop(rec.SessionID)
	return ok, err
}

// revivedUnderStop is what the turn a revive's own prompt starts is told
// while a stop of rec's Epic stands, "" when none does. The stop may be newer
// than that prompt, which was written before the agent started.
func (e Env) revivedUnderStop(rec agent) string {
	if rec.SessionID == "" {
		return ""
	}
	st, ok, err := e.Store.EpicStop(rec.SessionID)
	if err != nil || !ok {
		return ""
	}
	return stopStands(st)
}

// stopStands tells a revived agent that stop holds, its mail included.
func stopStands(stop store.EpicStop) string {
	return fmt.Sprintf("The user stopped the Epic's work at %s, and the stop still stands: what was asked before it is cancelled, mail you have not read included. Do not resume any work and do not read your mail; end your turn now, and wait for the next message.", stop.At.Format(time.RFC3339))
}

// liftStop ends the standing stop of the Epic session for a message about to
// be mailed to its lead, by (the operation sending it): the first doorbell
// must find none, and the clear is recorded as by's own, in the one
// transition that clears the stop it read.
//
// fence is the stop fence the answer the message carries was taken under
// (store.AnswerFence), nil for an ordinary unfenced message. A fence
// expecting the Epic stopped names the stop it accepted (Against): the stop
// that stands is cleared only when it is that one, and a stop already gone
// lets the message go on only when the record of its clear names this
// operation, in this Hub, on that very stop — a prompt past the stop (or
// anything else) having cleared it is refused (stopped_changed) before
// anything is mailed. A fence expecting the Epic not stopped ends no stop: a
// stop that stands now was not one the answer was asked about, and it is
// refused (stopped_changed). Without a fence the message simply ends whatever
// stop stands, and a stop a prompt cleared meanwhile is already what it
// wants: it goes on without a note (liftStopForMessage). note is what the
// message tells the lead of the stop, "" when none stood; restore puts back
// the stop this message ended when the message was not mailed, unless
// another stop stands by then.
func (e Env) liftStop(ctx context.Context, session string, by store.StopClearer, fence *store.AnswerFence) (note string, restore func(), err error) {
	none := func() {}
	if fence == nil {
		return e.liftStopForMessage(ctx, session, by)
	}
	if !fence.Stopped {
		s, err := e.stopSnapshot(session)
		if err != nil {
			return "", none, err
		}
		if s.Stop != nil {
			return "", none, refusal(fault.Conflict, reasonStoppedChanged,
				"Epic %s is stopped now, and this reply expected it not stopped: an answer ends a stop only when the stop is one it was asked for", session).
				With("stopped", true)
		}
		if fence.Epoch != 0 && fence.Epoch != s.Epoch {
			return "", none, refusal(fault.Conflict, reasonStoppedChanged,
				"Epic %s was stopped and resumed since this reply was taken (stop transition %d, now %d): it is not the Epic the answer was asked about", session, fence.Epoch, s.Epoch).
				With("stopped", false)
		}
		return "", none, nil
	}
	expect := fence.Against
	if expect == nil {
		return "", none, refusal(fault.Conflict, reasonStoppedChanged,
			"Epic %s: the fence of this reply names no stop it accepted", session).
			With("stopped", true)
	}
	st, ok, err := e.Store.EpicStop(session)
	if err != nil {
		return "", none, err
	}
	if !ok {
		end, has, err := e.Store.EpicStopEnd(session)
		if err != nil {
			return "", none, err
		}
		if clearedByOperation(end, has, by) && end.Stop.Same(*expect) {
			if err := e.projectStop(ctx, session, e.Now()); err != nil {
				return "", none, err
			}
			return stopNote(end.Stop), e.restoreStop(end.Stop), nil
		}
		return "", none, refusal(fault.Conflict, reasonStoppedChanged,
			"Epic %s is no longer stopped: the stop the fence expected was cleared by %s, not by this message", session, clearerName(end.Cleared)).
			With("stopped", false)
	}
	if !st.Same(*expect) {
		return "", none, refusal(fault.Conflict, reasonStoppedChanged,
			"Epic %s is stopped at %s now, and the fence expected the stop of %s", session, st.At.Format(time.RFC3339), expect.At.Format(time.RFC3339)).
			With("stopped", true)
	}
	cleared, other, err := e.Store.EndEpicStopIf(ctx, session, st, by, e.Now())
	if err != nil {
		return "", none, err
	}
	if !cleared {
		return "", none, refusal(fault.Conflict, reasonStoppedChanged,
			"Epic %s is no longer stopped: the stop was cleared by %s meanwhile, not by this message", session, clearerName(other)).
			With("stopped", false)
	}
	if err := e.projectStop(ctx, session, e.Now()); err != nil {
		e.restoreStop(st)()
		return "", none, fmt.Errorf("record the end of the stop in the Epic's state: %w", err)
	}
	return stopNote(st), e.restoreStop(st), nil
}

// liftStopForMessage is liftStop for a message with no fence: the message
// ends whatever stop stands. A stop cleared meanwhile — by a prompt that
// resumed the Epic — is already what the message wants, and it goes on with
// no note; a stop set meanwhile stands in its place and is the one it ends.
// A recovery of this operation's own clear goes on telling the lead of the
// stop it ended.
func (e Env) liftStopForMessage(ctx context.Context, session string, by store.StopClearer) (note string, restore func(), err error) {
	none := func() {}
	for range stopLiftTries {
		st, ok, err := e.Store.EpicStop(session)
		if err != nil {
			return "", none, err
		}
		if !ok {
			end, has, err := e.Store.EpicStopEnd(session)
			if err != nil {
				return "", none, err
			}
			if clearedByOperation(end, has, by) {
				if err := e.projectStop(ctx, session, e.Now()); err != nil {
					return "", none, err
				}
				return stopNote(end.Stop), e.restoreStop(end.Stop), nil
			}
			return "", none, nil
		}
		cleared, _, err := e.Store.EndEpicStopIf(ctx, session, st, by, e.Now())
		if err != nil {
			return "", none, err
		}
		if cleared {
			if err := e.projectStop(ctx, session, e.Now()); err != nil {
				e.restoreStop(st)()
				return "", none, fmt.Errorf("record the end of the stop in the Epic's state: %w", err)
			}
			return stopNote(st), e.restoreStop(st), nil
		}
	}
	return "", none, refusal(fault.Conflict, reasonStoppedChanged,
		"Epic %s is stopped, and its stop kept changing as this message ended it", session).
		With("stopped", true)
}

// clearedByOperation reports whether the clear record end (has) is of this
// operation by: the stop of the Epic was cleared by an operation of its Hub,
// not by a prompt that resumed the Epic.
func clearedByOperation(end store.EpicStopEnd, has bool, by store.StopClearer) bool {
	return has && by.Op != "" && end.Cleared.Op == by.Op && end.Cleared.Hub == by.Hub && end.Cleared.Agent == ""
}

// restoreStop is what a message that was not mailed does with the stop it
// ended: the stop stands again, unless a stop set since stands — that one is
// kept.
func (e Env) restoreStop(st store.EpicStop) func() {
	return func() {
		if err := e.Store.PutEpicStopIfNone(st); err != nil {
			fmt.Fprintf(Diagnostics, "record the stop of %s again: %v\n", st.SessionID, err)
			return
		}
		if err := e.projectStop(context.Background(), st.SessionID, e.Now()); err != nil {
			fmt.Fprintf(Diagnostics, "record the stop of %s in its state: %v\n", st.SessionID, err)
		}
	}
}

// clearerName is a stop's clearer in words, for a message about a stop
// another cleared.
func clearerName(c store.StopClearer) string {
	switch {
	case c.Agent != "":
		return "a prompt of " + string(c.Agent)
	case c.Op != "":
		return "the operation " + c.Op
	}
	return "another"
}

// stopNote is what a message mailed to the lead after the stop st was ended
// tells it of the stop.
func stopNote(st store.EpicStop) string {
	return fmt.Sprintf("[corex: the user stopped the work at %s. What they asked before that and you had not finished is cancelled, messages you have not read yet included, unless this message takes it up again.]\n\n", st.At.Format(time.RFC3339))
}

// resumeStopped ends the stop of the Epic rec leads: a prompt started a turn
// of its own there.
func (e Env) resumeStopped(rec agent) {
	if ok, err := e.stopped(rec); err != nil || !ok {
		return
	}
	if lead, err := e.sessionLead(rec); err != nil || !lead {
		return
	}
	if err := e.Store.EndEpicStop(context.Background(), rec.SessionID, store.StopClearer{Agent: rec.Handle}, e.Now()); err != nil {
		fmt.Fprintf(Diagnostics, "end the stop of %s: %v\n", rec.SessionID, err)
		return
	}
	if err := e.projectStop(context.Background(), rec.SessionID, e.Now()); err != nil {
		fmt.Fprintf(Diagnostics, "record the end of the stop of %s in its state: %v\n", rec.SessionID, err)
	}
}
