package app

import (
	"context"
	"errors"
	"syscall"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/detect"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
)

// InjectRequest is what amq wake passes the injector: the handle to wake and
// its mailbox root. Where the handle runs is its lease's, read when the
// doorbell fires, so a waker survives its agent moving between blocks. amq's
// notification payload is not used: it previews the sender's subject, which
// must not be typed into a prompt (see core.MailSentence).
type InjectRequest struct {
	Handle core.Handle
	Root   string
}

const (
	bracketedPasteStart = "\x1b[200~"
	bracketedPasteEnd   = "\x1b[201~"
	// ConfirmBudget bounds confirming and cleaning up after a write. It is
	// separate from the caller's deadline so a slow observation before the
	// write cannot leave a doorbell in the box uncleaned.
	ConfirmBudget = 4 * time.Second
	confirmFor    = 3 * time.Second
	pollEvery     = 150 * time.Millisecond
)

// Inject's deadline. amq wake kills an injector still running at its
// --inject-timeout (amq.InjectTimeout) and holds the cohort as failed, even
// after a progress line, so every outcome must be reported, and the process
// gone, before it.
const (
	// InjectBudget bounds one Inject run whole: observing before the write,
	// typing, confirming and cleaning up, logging the attempt, and the
	// unsupervised stuck check. An injector whose waker gives it less ends
	// sooner (InjectBudgetFrom).
	InjectBudget = amq.InjectTimeout - injectHeadroom
	// injectHeadroom is what InjectBudget leaves of amq's timeout for the
	// rest of the process: starting, loading its environment, printing the
	// progress line, and exiting.
	injectHeadroom = time.Second
	// recordInjectFor bounds taking h's ledger lock to log an attempt.
	recordInjectFor = time.Second
	// escalateFor bounds the unsupervised stuck check after the attempt is
	// logged (checkUnsupervisedStuck): a desktop alert at most.
	escalateFor = time.Second
)

// InjectBudgetFrom is how long the injector with this environment may run.
func InjectBudgetFrom(getenv func(string) string) time.Duration {
	return min(InjectBudget, amq.InjectTimeoutFrom(getenv)-injectHeadroom)
}

// Inject types a doorbell into an agent at rest and confirms it started.
// Every outcome, including errors, is reported as a progress marker: amq
// needs one to decide whether to retry. It ends within InjectBudget, or by
// ctx's deadline when that comes first. Each step has a deadline counted
// back from that end (injectDeadlines), so a slow step defers or gives up
// its own share instead of pushing the confirmation past amq's timeout.
func (e Env) Inject(ctx context.Context, r InjectRequest) core.Outcome {
	ctx, cancel := context.WithTimeout(ctx, InjectBudget)
	defer cancel()
	end, _ := ctx.Deadline()
	by := e.injectDeadlines(end)
	octx, ocancel := context.WithDeadline(ctx, by.write)
	o, rang := e.injectLeased(octx, r)
	ocancel()
	a := core.Attempt{At: e.Now(), Outcome: o}
	logged := e.recordInject(ctx, r.Handle, rang, a, by.record) // the log is diagnostic; the marker is the contract
	sctx, scancel := context.WithDeadline(ctx, earlier(time.Now().Add(escalateFor), by.escalate))
	defer scancel()
	e.checkUnsupervisedStuck(sctx, r, a, logged, rang)
	return o
}

// injectDeadlines is when each step of an Inject ending at end must be done,
// counted back from end. A Rex call may outlive its context by
// rex.CancelGrace, so a step that ends in one keeps that grace before the
// next step's share.
type injectDeadlines struct {
	write    time.Time // observing before the write, and the write
	confirm  time.Time // confirming and cleaning up after it
	record   time.Time // logging the attempt (recordInjectFor at most)
	escalate time.Time // the unsupervised stuck check (escalateFor at most)
}

func (e Env) injectDeadlines(end time.Time) injectDeadlines {
	var by injectDeadlines
	by.escalate = end.Add(-rex.CancelGrace)
	by.record = end.Add(-escalateFor)
	by.confirm = by.record.Add(-recordInjectFor - rex.CancelGrace)
	by.write = by.confirm.Add(-e.confirmBudget() - rex.CancelGrace)
	return by
}

func earlier(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

// recordInject logs attempt a in h's inject history under h's ledger lock,
// which forgetting h takes, and only while h is still the occupant the
// attempt saw: holding the lease it rang (rang), or, when it found none,
// running nowhere still. An attempt that outlived its occupant (the handle
// forgotten meanwhile) leaves nothing for the handle's next holder. It waits
// for the lock recordInjectFor at most, and never past by. It reports
// whether the history now says what a reader needs: false only when the
// lock or the write failed for an occupant still there.
func (e Env) recordInject(ctx context.Context, h core.Handle, rang *agent, a core.Attempt, by time.Time) bool {
	lctx, cancel := context.WithDeadline(context.WithoutCancel(ctx), earlier(time.Now().Add(recordInjectFor), by))
	defer cancel()
	unlock, err := e.Store.LockLedger(lctx, h)
	if err != nil {
		return false
	}
	defer unlock()
	if rang != nil {
		if held, _ := e.stillLeased(*rang); !held {
			return true
		}
	} else if now, ok, err := e.agentOf(h); err != nil || !ok || now.Live() {
		return true
	}
	return e.Store.RecordInject(h, a.Outcome, a.At) == nil
}

// stillLeased reports whether rec's handle, read again, is live in the
// lease rec was read with: one epoch, block and process, acquired at one
// time (a handle forgotten and taken again starts its epochs over, even by
// the same process in the same block). Every writer of an occupant's state
// checks this under the handle's ledger lock (writeOccupied), which
// forgetting takes (forgetIdentity): a write never lands after the handle
// was forgotten or taken by another.
func (e Env) stillLeased(rec agent) (bool, error) {
	now, ok, err := e.agentOf(rec.Handle)
	if err != nil || !ok {
		return false, err
	}
	return now.Live() && rec.lease != nil && sameLease(*now.lease, *rec.lease) && now.lease.AcquiredAt.Equal(rec.lease.AcquiredAt), nil
}

// writeOccupied runs write, a write of rec's occupant state, under rec's
// ledger lock while rec still holds its lease (stillLeased); otherwise it
// writes nothing.
func (e Env) writeOccupied(ctx context.Context, rec agent, write func() error) error {
	unlock, err := e.Store.LockLedger(ctx, rec.Handle)
	if err != nil {
		return err
	}
	defer unlock()
	if held, err := e.stillLeased(rec); err != nil || !held {
		return err
	}
	return write()
}

// injectLeased finds the block r's handle runs in from its lease (spec §4.3),
// and rings the doorbell there under that block's lock. It only reads the
// lease: a holder found gone is the collector's to release. rang is the
// record whose lease the attempt used, nil when it found none.
func (e Env) injectLeased(ctx context.Context, r InjectRequest) (o core.Outcome, rang *agent) {
	rec, o, ok := e.leasedAgent(r.Handle)
	if !ok {
		return o, nil
	}
	if reason, gone := incarnationGone(rec.Server, rec.lease.Incarnation); gone {
		return core.Outcome{Progress: core.Failed, Code: "holder_gone", Note: "the lease's process is gone (" + reason + "); collection releases it"}, &rec
	}
	unlock, err := e.Store.LockInject(ctx, rec.BlockID)
	if err != nil {
		return deferredErr(core.CodeInjectLocked, err), &rec
	}
	defer unlock()
	// The lease may have moved while this waited for the block: the block
	// locked is then not the agent's, and the doorbell is rung again there.
	now, o, ok := e.leasedAgent(r.Handle)
	if !ok {
		return o, nil
	}
	if now.Server != rec.Server || now.BlockID != rec.BlockID {
		return core.Outcome{Progress: core.Deferred, Code: core.CodeLeaseMoved, Note: "the lease moved from " + rec.BlockID + " to " + now.BlockID}, &now
	}
	on, err := e.envOn(now.Server)
	if err != nil {
		return deferredErr(core.CodeNoRexClient, err), &now
	}
	return on.inject(ctx, r, now), &now
}

// leasedAgent is h with its lease; ok is false with the outcome to report
// when h runs nowhere or its state cannot be read.
func (e Env) leasedAgent(h core.Handle) (agent, core.Outcome, bool) {
	rec, ok, err := e.agentOf(h)
	switch {
	case err != nil:
		return agent{}, deferredErr(core.CodeStateUnreadable, err), false
	case !ok || !rec.Live():
		return agent{}, core.Outcome{Progress: core.Failed, Code: "no_lease", Note: "the handle runs nowhere; its next adoption announces the mail"}, false
	}
	return rec, core.Outcome{}, true
}

// inject rings r's doorbell in rec's pane. An outcome reached after the look
// at the agent carries what that look saw.
func (e Env) inject(ctx context.Context, r InjectRequest, rec agent) core.Outcome {
	if o, ok := e.checkBinding(ctx, rec); !ok {
		return o
	}
	if stopped, err := e.stopped(rec); err != nil {
		return deferredErr(core.CodeStateUnreadable, err)
	} else if stopped {
		return core.Outcome{Progress: core.Deferred, Code: core.CodeEpicStopped, Note: "the Operator stopped the Epic; its mail waits until the lead is written to again"}
	}
	if o, ok := e.clearLeftover(ctx, rec); !ok {
		return o
	}
	snap, err := e.assessActivity(ctx, activityRequest{Agent: &rec, Block: rec.BlockID, Policy: FullScreen})
	if err != nil {
		return unassessed(err)
	}
	o := e.ring(ctx, r, rec, snap)
	o.Seen = core.SeenOf(snap.External, snap.Verdict, rec.pid())
	return o
}

// ring types the doorbell into rec's pane, seen as snap, and confirms it.
func (e Env) ring(ctx context.Context, r InjectRequest, rec agent, snap activitySnapshot) core.Outcome {
	if o, ok := core.DecideWrite(snap.Activity); !ok {
		return o
	}
	pre := confirmBaseline{
		oscWorking: snap.statusWorking(),
		oscReports: snap.External.ReportsStatus(),
	}
	if snap.Turn != nil {
		pre.turnSeq = snap.Turn.Seq
	}
	unread, held, err := e.admitMailWithHeld(ctx, rec)
	if err != nil {
		return deferredErr(core.CodeInboxUnreadable, err)
	}
	// Drop any message drained or quarantined since admission with one
	// directory read (no second header or provenance read).
	if live, uerr := amq.Unread(e.Paths.Root(), string(rec.Handle)); uerr == nil {
		held = intersectUnread(held, live)
		unread = intersectUnread(unread, live)
	}
	if len(wakeEligible(held)) > 0 {
		// A waking reminder candidate is held unread/unexposed while its
		// live parent Env.post settles exact notice_id provenance: defer
		// before ringing or accepting even in a mixed cohort with other
		// admitted waking mail, so amq wake --retry-until injected retains
		// the cohort and retries instead of marking the cohort injected and
		// stranding the reminder once ordinary mail is drained.
		return core.Outcome{Progress: core.Deferred, Code: core.CodeReminderSettling, Note: "waiting for parent send to settle reminder provenance"}
	}
	wake := wakeEligible(unread)
	if len(wake) == 0 {
		note := "the mail was drained before delivery"
		if len(unread) > 0 {
			note = "only passive mail unread"
		}
		return core.Outcome{Progress: core.Accepted, Code: "nothing_unread", Note: note, Basis: core.ByNothingUnread}
	}

	doorbell, err := core.Doorbell(len(wake), sendersOf(wake), e.noticeCmd())
	switch {
	case errors.Is(err, core.ErrDoorbellTooWide):
		// Nothing fits one row: nothing is typed, and the mail stays unread
		// for the hooks, whose notices name the drain command whole.
		return core.Outcome{Progress: core.Failed, Code: core.CodeDoorbellTooWide, Note: err.Error()}
	case err != nil:
		return core.Outcome{Progress: core.Failed, Code: core.CodeInvalidDoorbell, Note: err.Error()}
	}
	// Recorded before the write: if this process dies after writing, the
	// next attempt still knows which text in the box is ours.
	if err := e.Store.SetPending(rec.BlockID, doorbell); err != nil {
		return deferredErr(core.CodeStateUnwritable, err)
	}
	// Re-check readiness and refresh the edge baseline at the write boundary
	// (after admission and pending-state sync) so a competing prompt or status
	// rise submitted meanwhile aborts before typing instead of spoofing a
	// post-write transition.
	cur, err := e.assessActivity(ctx, activityRequest{Agent: &rec, Block: rec.BlockID, Policy: NoScreen})
	if rec.Kind == core.Claude && (err != nil || snap.External.Present() && !cur.External.Present()) {
		// Until its first hook writes, only the status shows a new Claude
		// turn, so a look without one types nothing. The other harnesses
		// fall back to the ledger alone.
		_ = e.Store.ClearPending(rec.BlockID)
		if err != nil {
			return unassessed(err)
		}
		return core.Outcome{Progress: core.Deferred, Code: core.CodeAgentStateUnknown, Why: core.WhyStatusGone, Note: "the program status was gone right before the doorbell was written"}
	}
	if err == nil {
		if _, working := cur.Activity.(core.InTurn); working || (cur.Turn != nil && cur.Turn.Seq > pre.turnSeq) {
			_ = e.Store.ClearPending(rec.BlockID)
			if o, ok := core.DecideWrite(cur.Activity); !ok {
				return o
			}
			return core.Outcome{Progress: core.Deferred, Code: core.CodeAgentWorking, Note: "the agent started working before the doorbell was written"}
		}
		pre.oscWorking = cur.statusWorking()
		pre.oscReports = cur.External.ReportsStatus()
		if cur.Turn != nil {
			pre.turnSeq = cur.Turn.Seq
		}
	} else if tr := e.readTurn(rec); tr != nil && (tr.Seq > pre.turnSeq || ((snap.Turn == nil || snap.Turn.Phase != core.TurnWorking) && tr.Phase == core.TurnWorking)) {
		_ = e.Store.ClearPending(rec.BlockID)
		return core.Outcome{Progress: core.Deferred, Code: core.CodeAgentWorking, Note: "the agent started working before the doorbell was written"}
	}
	// One write, bracketed: Codex treats a burst of typed text followed by
	// Enter as a paste and swallows the Enter.
	typed := e.Now()
	if err := e.Rex.Write(ctx, rec.BlockID, bracketedPasteStart+doorbell+bracketedPasteEnd+"\r"); err != nil {
		return rexOutcome(err)
	}
	cctx, cancel := context.WithDeadline(context.WithoutCancel(ctx), e.confirmBy(ctx))
	defer cancel()
	o := e.confirm(cctx, rec, doorbell, pre)
	if o.Progress == core.Accepted {
		e.markAnnounced(cctx, r.Root, rec, admittedIDs(wake), typed)
	}
	return o
}

// unassessed is the outcome of an attempt whose look at the agent failed.
func unassessed(err error) core.Outcome {
	var jerr jobStateError
	if errors.As(err, &jerr) {
		return deferredErr(core.CodeStateUnreadable, jerr.err)
	}
	return rexOutcome(err)
}

// confirmBy is when confirming a write made under ctx must end: on a
// context of its own, so a slow observation cannot leave a doorbell in the
// box uncleaned, and confirmBudget after the write's own deadline (the
// write may have taken until then, and rex.CancelGrace past it).
func (e Env) confirmBy(ctx context.Context) time.Time {
	if d, ok := ctx.Deadline(); ok {
		return d.Add(rex.CancelGrace + e.confirmBudget())
	}
	return time.Now().Add(e.confirmBudget())
}

type confirmBaseline struct {
	turnSeq    uint64
	oscWorking bool
	oscReports bool
}

// checkBinding confirms the block still runs the adopted agent process.
func (e Env) checkBinding(ctx context.Context, rec agent) (core.Outcome, bool) {
	b, err := e.observeBinding(ctx, rec)
	if err != nil {
		return rexOutcome(err), false
	}
	return core.CheckBinding(b)
}

// observeBinding reads what CheckBinding decides on. The agent is gone when
// its lease's process is (a local server's pid exited, or names a process
// that started at another time), or when the lease's Rex server restarted
// since: a restored block keeps its id but runs none of the old processes.
// The server is not asked when the block's foreground is the lease's own
// live local process, which it shows whatever the server's instance.
func (e Env) observeBinding(ctx context.Context, rec agent) (core.Binding, error) {
	fg, ok, err := e.Rex.Foreground(ctx, rec.BlockID)
	if errors.Is(err, rex.ErrNotFound) {
		return core.Binding{BlockGone: true}, nil
	}
	if err != nil {
		return core.Binding{}, err
	}
	var inc store.Incarnation
	if rec.lease != nil {
		inc = rec.lease.Incarnation
	}
	_, gone := incarnationGone(rec.Server, inc)
	b := core.Binding{RecordPID: rec.pid(), AgentGone: gone}
	if ok {
		b.ForegroundPID = fg.PID
	}
	shown := localServer(rec.Server) && b.RecordPID > 0 && b.ForegroundPID == b.RecordPID
	if !b.AgentGone && !shown {
		if b.AgentGone, err = e.serverRestarted(ctx, rec); err != nil {
			return core.Binding{}, err
		}
	}
	if rec.Kind == core.Claude && ok {
		if err := e.claudeBinding(ctx, rec, &b); err != nil {
			return core.Binding{}, err
		}
	}
	return b, nil
}

// serverRestarted reports whether rec's Rex server is another instance than
// the one its lease was acquired on. A lease that recorded none cannot tell.
func (e Env) serverRestarted(ctx context.Context, rec agent) (bool, error) {
	if rec.lease == nil || rec.lease.ServerInstance == "" {
		return false, nil
	}
	srv, err := e.Rex.Whoami(ctx)
	if err != nil {
		return false, err
	}
	return srv.InstanceID != "" && srv.InstanceID != rec.lease.ServerInstance, nil
}

// clearLeftover erases a doorbell an earlier attempt left in the box. Text in
// the box that is not exactly that doorbell is someone's draft and stays.
func (e Env) clearLeftover(ctx context.Context, rec agent) (core.Outcome, bool) {
	pending, ok, err := e.Store.Pending(rec.BlockID)
	if err != nil {
		return deferredErr(core.CodeStateUnreadable, err), false
	}
	if !ok {
		return core.Outcome{}, true
	}
	erased, s, o, ok := e.eraseIfOurs(ctx, rec, pending)
	if !ok {
		return o, false
	}
	if !erased && s.Box == detect.BoxDraft && s.MayHoldDoorbell {
		return core.Outcome{}, true // it may still be there: its record stays
	}
	if err := e.Store.ClearPending(rec.BlockID); err != nil {
		return deferredErr(core.CodeStateUnwritable, err), false
	}
	return core.Outcome{}, true
}

// eraseIfOurs verifies immediately before sending ctrl+u (with zero intervening
// I/O, locks, or sleeps) that the input box still holds exactly expected, then
// sends ctrl+u and confirms the box emptied. If the box no longer holds
// expected (submitted or replaced by a user draft), it sends no keystrokes and
// returns erased=false with the fresh verdict.
//
// External Rex boundary: Rex exposes CaptureVT (com.superlogical.terminal.format)
// and SendKeys (block.event) as separate stateless RPCs with no atomic
// compare-and-erase or screen-generation precondition, so a user keystroke
// arriving in the residual IPC gap between CaptureVT returning and ctrl+u
// landing cannot be fenced inside corex alone.
func (e Env) eraseIfOurs(ctx context.Context, rec agent, expected string) (erased bool, surf detect.Verdict, o core.Outcome, ok bool) {
	if expected == "" {
		return false, detect.Verdict{}, core.Outcome{}, true
	}
	s, err := e.inspectBox(ctx, e.Rex, rec.Kind, rec.BlockID, expected)
	if err != nil {
		return false, detect.Verdict{}, rexOutcome(err), false
	}
	if s.Box != detect.BoxDraft || !s.OursInBox {
		return false, s, core.Outcome{}, true
	}
	if err := e.Rex.SendKeys(ctx, rec.BlockID, "ctrl+u"); err != nil {
		return false, s, rexOutcome(err), false
	}
	if !sleep(ctx, e.pollInterval()) {
		return false, s, deferredErr(core.CodeCleanupUnverified, ctx.Err()), false
	}
	after, err := e.inspectBox(ctx, e.Rex, rec.Kind, rec.BlockID, "")
	if err != nil {
		return false, s, rexOutcome(err), false
	}
	if after.Box != detect.BoxEmpty {
		return false, s, core.Outcome{Progress: core.Deferred, Code: core.CodeCleanupUnverified, Note: "the input box did not empty after erasing the doorbell"}, false
	}
	return true, s, core.Outcome{}, true
}

// confirm waits for causal evidence that the doorbell was submitted, and
// erases a doorbell left unsubmitted in the box. The pending record is dropped
// once the doorbell is known to be submitted or erased.
func (e Env) confirm(ctx context.Context, rec agent, doorbell string, pre confirmBaseline) core.Outcome {
	c := core.Confirmation{
		PreTurnSeq:    pre.turnSeq,
		PreOSCWorking: pre.oscWorking,
		PreOSCReports: pre.oscReports,
		PostTurnSeq:   pre.turnSeq,
	}
	needScreen := !c.PreOSCReports || c.PreOSCWorking
	empties := 0
	deadline := time.Now().Add(confirmFor)
	for polls := 0; !c.Confirmed(); polls++ {
		if e.timings.confirmPolls > 0 {
			if polls >= e.timings.confirmPolls {
				break
			}
		} else if !time.Now().Before(deadline) {
			break
		}
		if !sleep(ctx, e.pollInterval()) {
			break
		}
		// 1. Causal hook turn-ledger edge (lock-free, independent of Rex RPCs),
		// promoted only once a live surface capture proves our doorbell is no
		// longer sitting unsubmitted in the input box. A capture error leaves
		// the edge unpromoted so Pending stays intact if the box stays unreadable.
		if tr := e.readTurn(rec); tr != nil && tr.Seq > c.PreTurnSeq {
			if surf, err := e.inspectBox(ctx, e.Rex, rec.Kind, rec.BlockID, doorbell); err == nil {
				if surf.Box == detect.BoxDraft && surf.MayHoldDoorbell {
					c.Box, c.OursInBox, c.MayRemain = surf.Box, surf.OursInBox, true
				} else {
					c.PostTurnSeq = tr.Seq
					c.Box = detect.BoxMissing
					c.OursInBox, c.MayRemain = false, false
					break
				}
			}
		}
		// 2. Causal external status rising edge, using the same live surface
		// fence so a competing rise or capture error cannot drop Pending.
		if snap, err := e.assessActivity(ctx, activityRequest{Agent: &rec, Block: rec.BlockID, Policy: NoScreen}); err == nil {
			if snap.statusWorking() && !c.PreOSCWorking {
				if surf, err := e.inspectBox(ctx, e.Rex, rec.Kind, rec.BlockID, doorbell); err == nil {
					if surf.Box == detect.BoxDraft && surf.MayHoldDoorbell {
						c.Box, c.OursInBox, c.MayRemain = surf.Box, surf.OursInBox, true
					} else {
						c.PostOSCWorking = true
						c.Box = detect.BoxMissing
						c.OursInBox, c.MayRemain = false, false
						break
					}
				}
			}
		}
		// 3. Two-empty-box fallback when external status is absent or was
		// already stuck working before the write.
		if needScreen {
			if surf, err := e.inspectBox(ctx, e.Rex, rec.Kind, rec.BlockID, ""); err == nil && surf.Box == detect.BoxEmpty {
				empties++
			} else {
				empties = 0
			}
			c.EmptiedTwice = empties >= 2
		}
	}
	if !c.Confirmed() {
		surf, err := e.inspectBox(ctx, e.Rex, rec.Kind, rec.BlockID, doorbell)
		if err != nil {
			return rexOutcome(err) // pending stays: the next attempt clears it
		}
		c.Box = surf.Box
		c.OursInBox, c.MayRemain = surf.OursInBox, surf.MayHoldDoorbell
	}
	o, cleanup := core.DecideConfirm(c)
	if cleanup == core.ClearOurText {
		erased, fresh, eo, ok := e.eraseIfOurs(ctx, rec, doorbell)
		if !ok {
			return eo // pending stays: the next attempt clears it
		}
		if !erased {
			// Between DecideConfirm's capture and the fresh pre-erase capture,
			// our doorbell disappeared (submitted or replaced by a user draft).
			// Re-classify conservatively without sending ctrl+u and without
			// promoting any pre-timeout EmptiedTwice count.
			c.EmptiedTwice = false
			c.Box = fresh.Box
			c.OursInBox, c.MayRemain = fresh.OursInBox, fresh.MayHoldDoorbell
			o, cleanup = core.DecideConfirm(c)
		}
	}
	if cleanup == core.KeepPending {
		return o // the doorbell may still be in the box: its record stays
	}
	// Here the doorbell was submitted, erased, or is not in the box.
	_ = e.Store.ClearPending(rec.BlockID) // a stale pending only costs one extra screen check
	return o
}

// markAnnounced records ids as announced to rec, keeping only ids still
// unread, while rec's handle still holds the lease rec was read with
// (stillLeased). at is when rec was told, not when that was confirmed: the turn it
// started may have ended by then (doorbellComing). Failure to update the ledger only
// risks a repeated announcement.
func (e Env) markAnnounced(ctx context.Context, root string, rec agent, ids []string, at time.Time) {
	h := rec.Handle
	unlock, err := e.Store.LockLedger(ctx, h)
	if err != nil {
		return
	}
	defer unlock()
	if held, _ := e.stillLeased(rec); !held {
		return
	}
	prior, err := e.Store.Announced(h)
	if err != nil {
		return
	}
	still, err := amq.Unread(root, string(h))
	if err != nil {
		return
	}
	_ = e.Store.SetAnnounced(h, core.MergeAnnounced(prior.IDs, ids, still), later(prior.At, at))
}

// rexOutcome maps a rex failure: a vanished block is terminal for this
// cohort, anything else (server unreachable, timeout) is retried.
func rexOutcome(err error) core.Outcome {
	if errors.Is(err, rex.ErrNotFound) {
		return core.Outcome{Progress: core.Failed, Code: core.CodeBlockGone, Note: err.Error()}
	}
	return deferredErr(core.CodeRexError, err)
}

func deferredErr(code string, err error) core.Outcome {
	note := "unknown error"
	if err != nil {
		note = err.Error()
	}
	return core.Outcome{Progress: core.Deferred, Code: code, Note: note}
}

func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// localServer reports whether a Rex address is a Unix socket on this machine,
// where agent pids can be probed.
func localServer(server string) bool {
	return len(server) >= 7 && server[:7] == "unix://"
}

// processGone reports whether pid is known not to exist. Permission errors
// mean it exists.
func processGone(pid int) bool {
	if pid <= 0 {
		return false
	}
	return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
}
