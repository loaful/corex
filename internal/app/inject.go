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
	ConfirmBudget    = 4 * time.Second
	confirmFor       = 3 * time.Second
	confirmRelockFor = 2 * time.Second
	// confirmLeaseFor covers the full post-write ConfirmBudget plus the
	// LockInject re-acquisition window (confirmRelockFor) and safety margin.
	confirmLeaseFor = ConfirmBudget + confirmRelockFor + time.Second
	pollEvery       = 150 * time.Millisecond
)

// Inject types a doorbell into an agent at rest and confirms it started.
// Every outcome, including errors, is reported as a progress marker: amq
// needs one to decide whether to retry.
func (e Env) Inject(ctx context.Context, r InjectRequest) core.Outcome {
	o, rang := e.injectLeased(ctx, r)
	e.recordInject(ctx, r.Handle, rang, o) // the log is diagnostic; the marker is the contract
	e.checkUnsupervisedStuck(ctx, r, o)
	return o
}

// recordInjectFor bounds taking h's ledger lock to log an attempt, whatever
// is left of the caller's deadline.
const recordInjectFor = time.Second

// recordInject logs o in h's inject history under h's ledger lock, which
// forgetting h takes, and only while h is still the occupant the attempt
// saw: holding the lease it rang (rang), or, when it found none, running
// nowhere still. An attempt that outlived its occupant (the handle forgotten
// meanwhile) leaves nothing for the handle's next holder.
func (e Env) recordInject(ctx context.Context, h core.Handle, rang *agent, o core.Outcome) {
	lctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordInjectFor)
	defer cancel()
	unlock, err := e.Store.LockLedger(lctx, h)
	if err != nil {
		return
	}
	defer unlock()
	if rang != nil {
		if held, _ := e.stillLeased(*rang); !held {
			return
		}
	} else if now, ok, err := e.agentOf(h); err != nil || !ok || now.Live() {
		return
	}
	_ = e.Store.RecordInject(h, o, e.Now())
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
// writes the doorbell under LockInject with an in-flight pending lease, and
// then releases LockInject during the confirm polling loop. It only reads the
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
	var (
		now       agent
		on        Env
		doorbell  string
		token     string
		pre       confirmBaseline
		wake      []admitted
		written   bool
		confirmed bool
	)
	o, rang = func() (core.Outcome, *agent) {
		unlock, err := e.Store.LockInject(ctx, rec.BlockID)
		if err != nil {
			return deferredErr("inject_locked", err), &rec
		}
		defer unlock()
		// The lease may have moved while this waited for the block: the block
		// locked is then not the agent's, and the doorbell is rung again there.
		var ok bool
		now, o, ok = e.leasedAgent(r.Handle)
		if !ok {
			return o, nil
		}
		if now.Server != rec.Server || now.BlockID != rec.BlockID {
			return core.Outcome{Progress: core.Deferred, Code: "lease_moved", Note: "the lease moved from " + rec.BlockID + " to " + now.BlockID}, &now
		}
		var err2 error
		on, err2 = e.envOn(now.Server)
		if err2 != nil {
			return deferredErr("no_rex_client", err2), &now
		}
		var leaseRefreshed bool
		doorbell, token, pre, wake, o, written, leaseRefreshed = on.writeDoorbell(ctx, now)
		if written && !leaseRefreshed {
			// Refreshing the confirm lease on disk failed after a successful
			// write; complete confirmation serially while still holding
			// LockInject so a concurrent injector cannot observe an expired
			// pre-write lease and erase this doorbell mid-confirmation.
			cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ConfirmBudget)
			defer cancel()
			o = on.confirmLocked(cctx, now, doorbell, pre)
			confirmed = true
		}
		return o, &now
	}()
	if !written {
		return o, rang
	}
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ConfirmBudget)
	defer cancel()
	if !confirmed {
		o = on.confirm(cctx, now, doorbell, token, pre)
	}
	if o.Progress == core.Accepted {
		on.markAnnounced(cctx, r.Root, now, admittedIDs(wake))
	}
	return o, &now
}

// leasedAgent is h with its lease; ok is false with the outcome to report
// when h runs nowhere or its state cannot be read.
func (e Env) leasedAgent(h core.Handle) (agent, core.Outcome, bool) {
	rec, ok, err := e.agentOf(h)
	switch {
	case err != nil:
		return agent{}, deferredErr("state_unreadable", err), false
	case !ok || !rec.Live():
		return agent{}, core.Outcome{Progress: core.Failed, Code: "no_lease", Note: "the handle runs nowhere; its next adoption announces the mail"}, false
	}
	return rec, core.Outcome{}, true
}

func (e Env) writeDoorbell(ctx context.Context, rec agent) (doorbell, token string, pre confirmBaseline, wake []admitted, o core.Outcome, written, leaseRefreshed bool) {
	if o, ok := e.checkBinding(ctx, rec); !ok {
		return "", "", pre, nil, o, false, false
	}
	if o, ok := e.clearLeftover(ctx, rec); !ok {
		return "", "", pre, nil, o, false, false
	}
	snap, err := e.assessActivity(ctx, activityRequest{Agent: &rec, Block: rec.BlockID, Policy: FullScreen})
	if err != nil {
		var jerr jobStateError
		if errors.As(err, &jerr) {
			return "", "", pre, nil, deferredErr("state_unreadable", jerr.err), false, false
		}
		return "", "", pre, nil, rexOutcome(err), false, false
	}
	if o, ok := core.DecideWrite(snap.Activity); !ok {
		return "", "", pre, nil, o, false, false
	}
	pre = confirmBaseline{
		oscWorking: snap.External.Present() && snap.External.State == core.StateWorking,
		oscReports: snap.External.ReportsStatus(),
	}
	if snap.Turn != nil {
		pre.turnSeq = snap.Turn.Seq
	}
	unread, held, err := e.admitMailWithHeld(ctx, rec)
	if err != nil {
		return "", "", pre, nil, deferredErr("inbox_unreadable", err), false, false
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
		return "", "", pre, nil, core.Outcome{Progress: core.Deferred, Code: "reminder_settling", Note: "waiting for parent send to settle reminder provenance"}, false, false
	}
	wake = wakeEligible(unread)
	if len(wake) == 0 {
		note := "the mail was drained before delivery"
		if len(unread) > 0 {
			note = "only passive mail unread"
		}
		return "", "", pre, nil, core.Outcome{Progress: core.Accepted, Code: "nothing_unread", Note: note}, false, false
	}

	doorbell, err = e.mailSentence(wake)
	if err != nil {
		return "", "", pre, nil, core.Outcome{Progress: core.Failed, Code: core.CodeInvalidDoorbell, Note: err.Error()}, false, false
	}
	token, err = newToken()
	if err != nil {
		return "", "", pre, nil, deferredErr("state_unwritable", err), false, false
	}
	// Recorded before the write with an in-flight confirm lease: if this
	// process is confirming outside LockInject, concurrent injectors defer
	// instead of erasing the active doorbell; if it dies after writing, the
	// next attempt cleans it up once the lease expires.
	expiresAt := e.Now().UTC().Add(confirmLeaseFor)
	if err := e.Store.SetPendingRecord(rec.BlockID, store.PendingDoorbell{Doorbell: doorbell, Token: token, ExpiresAt: expiresAt}); err != nil {
		return "", "", pre, nil, deferredErr("state_unwritable", err), false, false
	}
	// Re-check readiness and refresh the edge baseline at the write boundary
	// (after admission and pending-state sync) so a competing prompt or status
	// rise submitted meanwhile aborts before typing instead of spoofing a
	// post-write transition.
	if cur, err := e.assessActivity(ctx, activityRequest{Agent: &rec, Block: rec.BlockID, Policy: NoScreen}); err == nil {
		if _, working := cur.Activity.(core.InTurn); working || (cur.Turn != nil && cur.Turn.Seq > pre.turnSeq) {
			_ = e.Store.ClearPending(rec.BlockID)
			if o, ok := core.DecideWrite(cur.Activity); !ok {
				return "", "", pre, nil, o, false, false
			}
			return "", "", pre, nil, core.Outcome{Progress: core.Deferred, Code: core.CodeAgentWorking, Note: "the agent started working before the doorbell was written"}, false, false
		}
		pre.oscWorking = cur.External.Present() && cur.External.State == core.StateWorking
		pre.oscReports = cur.External.ReportsStatus()
		if cur.Turn != nil {
			pre.turnSeq = cur.Turn.Seq
		}
	} else if tr := e.readTurn(rec); tr != nil && (tr.Seq > pre.turnSeq || ((snap.Turn == nil || snap.Turn.Phase != core.TurnWorking) && tr.Phase == core.TurnWorking)) {
		_ = e.Store.ClearPending(rec.BlockID)
		return "", "", pre, nil, core.Outcome{Progress: core.Deferred, Code: core.CodeAgentWorking, Note: "the agent started working before the doorbell was written"}, false, false
	}
	// One write, bracketed: Codex treats a burst of typed text followed by
	// Enter as a paste and swallows the Enter.
	if err := e.Rex.Write(ctx, rec.BlockID, bracketedPasteStart+doorbell+bracketedPasteEnd+"\r"); err != nil {
		// Drop the active lease so a retry can clean up immediately without
		// waiting for expiry, while preserving the pending text in case Rex
		// accepted the write before failing.
		_ = e.Store.SetPending(rec.BlockID, doorbell)
		return "", "", pre, nil, rexOutcome(err), false, false
	}
	// Refresh the lease after Rex.Write succeeds and before releasing LockInject
	// so a slow write cannot consume the post-write ConfirmBudget and re-lock
	// window. If refreshing fails, the caller keeps LockInject held and runs
	// confirmLocked serially.
	refreshed := e.Now().UTC().Add(confirmLeaseFor)
	leaseRefreshed = e.Store.SetPendingRecord(rec.BlockID, store.PendingDoorbell{Doorbell: doorbell, Token: token, ExpiresAt: refreshed}) == nil
	return doorbell, token, pre, wake, core.Outcome{}, true, leaseRefreshed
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
// the box that is not exactly that doorbell is someone's draft and stays. When
// an active in-flight confirm lease is present, the caller defers instead of
// erasing the active doorbell.
func (e Env) clearLeftover(ctx context.Context, rec agent) (core.Outcome, bool) {
	pending, ok, err := e.Store.PendingRecord(rec.BlockID)
	if err != nil {
		return deferredErr("state_unreadable", err), false
	}
	if !ok {
		return core.Outcome{}, true
	}
	if pending.Active(e.Now()) {
		return core.Outcome{Progress: core.Deferred, Code: "confirm_in_flight", Note: "another doorbell delivery is confirming in this box"}, false
	}
	erased, s, o, ok := e.eraseIfOurs(ctx, rec, pending.Doorbell)
	if !ok {
		return o, false
	}
	if !erased && s.Box == detect.BoxDraft && s.MayHoldDoorbell {
		return core.Outcome{}, true // it may still be there: its record stays
	}
	if err := e.Store.ClearPending(rec.BlockID); err != nil {
		return deferredErr("state_unwritable", err), false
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
	if !sleep(ctx, pollEvery) {
		return false, s, deferredErr("cleanup_unverified", ctx.Err()), false
	}
	after, err := e.inspectBox(ctx, e.Rex, rec.Kind, rec.BlockID, "")
	if err != nil {
		return false, s, rexOutcome(err), false
	}
	if after.Box != detect.BoxEmpty {
		return false, s, core.Outcome{Progress: core.Deferred, Code: "cleanup_unverified", Note: "the input box did not empty after erasing the doorbell"}, false
	}
	return true, s, core.Outcome{}, true
}

func (e Env) pollConfirm(ctx context.Context, rec agent, doorbell string, pre confirmBaseline) (core.Confirmation, error) {
	c := core.Confirmation{
		PreTurnSeq:    pre.turnSeq,
		PreOSCWorking: pre.oscWorking,
		PreOSCReports: pre.oscReports,
		PostTurnSeq:   pre.turnSeq,
	}
	needScreen := !c.PreOSCReports || c.PreOSCWorking
	empties := 0
	for deadline := time.Now().Add(confirmFor); time.Now().Before(deadline) && !c.Confirmed(); {
		if !sleep(ctx, pollEvery) {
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
			if snap.External.Present() && snap.External.State == core.StateWorking && !c.PreOSCWorking {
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
			return c, err
		}
		c.Box = surf.Box
		c.OursInBox, c.MayRemain = surf.OursInBox, surf.MayHoldDoorbell
	}
	return c, nil
}

// confirm waits for causal evidence that the doorbell was submitted (outside
// LockInject), then briefly re-acquires LockInject to erase an unsubmitted
// doorbell or clear/demote the pending record owned by token.
func (e Env) confirm(ctx context.Context, rec agent, doorbell, token string, pre confirmBaseline) core.Outcome {
	c, err := e.pollConfirm(ctx, rec, doorbell, pre)
	if err != nil {
		e.demotePendingLease(ctx, rec.BlockID, doorbell, token)
		return rexOutcome(err) // pending stays: the next attempt clears it
	}
	o, cleanup := core.DecideConfirm(c)
	lctx, lcancel := context.WithTimeout(context.WithoutCancel(ctx), confirmRelockFor)
	defer lcancel()
	unlock, err := e.Store.LockInject(lctx, rec.BlockID)
	if err != nil {
		return o
	}
	defer unlock()
	cur, ok, rerr := e.Store.PendingRecord(rec.BlockID)
	if rerr != nil || !ok || token == "" || cur.Token != token {
		// Only erase, clear, or demote when we can positively verify this
		// attempt still owns the pending record. If reading failed, the record
		// is gone, or a successor replaced or demoted it after lease expiry,
		// leave the box and pending record untouched.
		return o
	}
	return e.finalizeConfirmLocked(ctx, rec, doorbell, c, o, cleanup)
}

// confirmLocked completes confirmation serially while the caller already holds
// LockInject (fallback when refreshing the post-write confirm lease on disk
// failed). Because LockInject was never released after writeDoorbell, no
// concurrent injector can interleave or take over the pending record.
func (e Env) confirmLocked(ctx context.Context, rec agent, doorbell string, pre confirmBaseline) core.Outcome {
	c, err := e.pollConfirm(ctx, rec, doorbell, pre)
	if err != nil {
		_ = e.Store.SetPending(rec.BlockID, doorbell) // best-effort demote; pending stays for next attempt
		return rexOutcome(err)
	}
	o, cleanup := core.DecideConfirm(c)
	return e.finalizeConfirmLocked(ctx, rec, doorbell, c, o, cleanup)
}

func (e Env) finalizeConfirmLocked(ctx context.Context, rec agent, doorbell string, c core.Confirmation, o core.Outcome, cleanup core.Cleanup) core.Outcome {
	if cleanup == core.ClearOurText {
		erased, fresh, eo, ok := e.eraseIfOurs(ctx, rec, doorbell)
		if !ok {
			_ = e.Store.SetPending(rec.BlockID, doorbell) // drop active lease; pending stays for next attempt
			return eo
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
		_ = e.Store.SetPending(rec.BlockID, doorbell) // drop active lease; doorbell may still be in the box
		return o
	}
	// Here the doorbell was submitted, erased, or is not in the box.
	_ = e.Store.ClearPending(rec.BlockID) // a stale pending only costs one extra screen check
	return o
}

// demotePendingLease drops the active in-flight lease token while keeping the
// pending doorbell text on disk (if token still owns it), so the next injector
// attempt can run clearLeftover immediately without waiting for ExpiresAt.
func (e Env) demotePendingLease(ctx context.Context, block, doorbell, token string) {
	lctx, lcancel := context.WithTimeout(context.WithoutCancel(ctx), confirmRelockFor)
	defer lcancel()
	unlock, err := e.Store.LockInject(lctx, block)
	if err != nil {
		return
	}
	defer unlock()
	if cur, ok, rerr := e.Store.PendingRecord(block); rerr == nil && ok && token != "" && cur.Token == token {
		_ = e.Store.SetPending(block, doorbell)
	}
}

// markAnnounced records ids as announced to rec, keeping only ids still
// unread, while rec's handle still holds the lease rec was read with
// (stillLeased). Failure to update the ledger only risks a repeated
// announcement.
func (e Env) markAnnounced(ctx context.Context, root string, rec agent, ids []string) {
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
	_ = e.Store.SetAnnounced(h, core.MergeAnnounced(prior.IDs, ids, still), e.Now())
}

// rexOutcome maps a rex failure: a vanished block is terminal for this
// cohort, anything else (server unreachable, timeout) is retried.
func rexOutcome(err error) core.Outcome {
	if errors.Is(err, rex.ErrNotFound) {
		return core.Outcome{Progress: core.Failed, Code: core.CodeBlockGone, Note: err.Error()}
	}
	return deferredErr("rex_error", err)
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
