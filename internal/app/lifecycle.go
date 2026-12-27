package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fsutil"
	"github.com/loaful/corex/internal/store"
)

// Diagnostics receives problems that do not fail the entry point and must
// not reach the agent's context. Hooks point it at logs/hooks.log, because
// they run with stderr discarded.
var Diagnostics io.Writer = os.Stderr

// ReserveFor is how long a departed agent's handle stays reserved for its
// session to resume.
const ReserveFor = 7 * 24 * time.Hour

// superviseFor bounds waker supervision inside a Stop hook and after a send,
// and how long an agent collect holds one handle's lock in one turn at bringing
// back its waker (bringBack).
const superviseFor = 1500 * time.Millisecond

// superviseTurns is how many turns a collect takes at a waker that is not up
// when one ends (bringBack). Time that ran out says only that the host is slow.
const superviseTurns = 3

// silentFor is how long a running waker may answer nothing (WakeState.Silent)
// before a collect says it hangs: a doorbell's whole time, and some to spare.
var silentFor = amq.InjectTimeout + 2*time.Second

// finishDepartureFor bounds one retry of an unfinished departure during
// collection.
const finishDepartureFor = time.Second

// waker is the amq waker that wakes rec's agent. It names the handle, not
// a block: the injector reads the handle's lease when a doorbell fires, so a
// lease that moves keeps its waker.
func (e Env) waker(rec agent) amq.Waker {
	return amq.Waker{InjectVia: e.injector(), Handle: string(rec.Handle), Root: e.Paths.Root()}
}

// injector is the --inject-via every waker runs: a wrapper in the private
// state directory that execs this binary. amq refuses an --inject-via under a
// group- or world-writable directory, which Homebrew's Cellar is; and the
// wrapper's path does not change when the binary moves (go install to brew,
// brew upgrade), so running wakers keep working and need no replacement.
func (e Env) injector() string { return filepath.Join(e.Paths.Home, "bin", "inject") }

// prepareInjector writes the wrapper for the binary that is running now, when
// it differs; it is normally a no-op.
func (e Env) prepareInjector() error {
	want := "#!/bin/sh\n# Written by corex: amq wake runs this to deliver a doorbell.\nexec " + shellQuote(e.SelfBin) + " \"$@\"\n"
	path := e.injector()
	if b, err := os.ReadFile(path); err == nil && string(b) == want {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	// A waker starting now checks that the wrapper it sees is executable.
	return fsutil.WriteAtomicMode(path, []byte(want), 0o700)
}

// SuperviseWaker keeps the waker of the agent in loc alive. amq wake has no
// supervisor of its own, and an agent ending its turn is the moment it starts
// depending on its waker: a dead one would leave it deaf until it restarts.
// Keeping a live waker costs one amq wake check. A waker running an older
// adapter or amq binary is replaced on the way. The hook in of kind must be
// that agent's own (recordFit): what this starts inherits the hook's
// environment.
func (e Env) SuperviseWaker(ctx context.Context, kind core.Kind, loc Location, in HookInput) error {
	ctx, cancel := context.WithTimeout(ctx, superviseFor)
	defer cancel()
	rec, ok, err := e.agentIn(loc)
	if err != nil || !ok || !rec.Live() || e.recordFit(kind, rec, in) == foreign {
		return err
	}
	if err := e.ensureSessionWatcher(rec); err != nil {
		fmt.Fprintf(Diagnostics, "%v\n", err)
	}
	return e.ensureWaker(ctx, rec)
}

// ensureWaker brings back rec's waker if it died. An in-process agent has none.
func (e Env) ensureWaker(ctx context.Context, rec agent) error {
	_, err := e.reconcileWaker(ctx, rec.Handle)
	return err
}

// lookAtWaker reports whether the live rec's waker is already what followLease
// would leave (none for an in-process agent, else a live one with the wanted
// target), with the state it saw. It is a look: only followLease, under the
// handle's lock, may act on what it saw.
func (e Env) lookAtWaker(ctx context.Context, rec agent) (amq.WakeState, bool, error) {
	if !rec.Kind.InProcess() {
		// A running waker execs the wrapper, so it must name the binary that
		// is running now.
		if err := e.prepareInjector(); err != nil {
			return amq.WakeState{}, false, fmt.Errorf("write the injector wrapper for %s's waker: %w", rec.Handle, err)
		}
	}
	st, err := e.AMQ.WakeCheck(ctx, e.Paths.Root(), string(rec.Handle))
	if err != nil {
		return st, false, err
	}
	if rec.Kind.InProcess() {
		return st, st.Status == "missing", nil
	}
	return st, amq.DecideWake(st, e.waker(rec).Target()) == amq.DecisionKeep, nil
}

// wakerFollows is lookAtWaker for a caller with time to tell a waker that is
// ringing a doorbell from one that hangs: it looks at a silent one until it
// answers, and one silent for longer than silentFor is an error. It holds no
// lock.
func (e Env) wakerFollows(ctx context.Context, rec agent) (bool, error) {
	var silent amq.WakeState
	var since time.Time
	for {
		st, follows, err := e.lookAtWaker(ctx, rec)
		if err != nil && ctx.Err() != nil && !since.IsZero() {
			return true, nil // no time left to learn more of a waker that runs
		}
		if err != nil || !follows || !st.Silent {
			return follows, err
		}
		if since.IsZero() || st.Generation != silent.Generation {
			silent, since = st, time.Now()
		}
		if quiet := time.Since(since); quiet > silentFor {
			return true, fmt.Errorf("its waker (pid %d) runs but has answered nothing for %v, longer than a doorbell takes: it hangs, and rings for no mail", st.PID, quiet.Round(time.Second))
		}
		select {
		case <-ctx.Done():
			return true, nil
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// wakerLives is lookAtWaker for a caller without the time to tell a ringing
// waker from one that hangs: one that runs is enough.
func (e Env) wakerLives(ctx context.Context, rec agent) (bool, error) {
	_, follows, err := e.lookAtWaker(ctx, rec)
	return follows, err
}

// bringBack leaves each of recs, live agents, with the waker its lease asks
// for, and returns for each what kept it from one, or nil.
//
// It looks at every waker at once, with no lock held and all of ctx's time: a
// busy host may take seconds to answer for a healthy one, and an answer that
// never comes keeps no other agent waiting. Those not as their leases ask are
// brought back one at a time as the looks come in, each in at most turns turns
// under its handle's lock, which the agent's own hook waits for, of no longer
// than superviseFor. A turn that ran out of time says nothing of the waker,
// which may be starting still: it is looked at again, after the others' turns.
// One that amq refused, or that ended as it started, is told at once.
func (e Env) bringBack(ctx context.Context, recs []agent, turns int, look func(context.Context, agent) (bool, error)) []error {
	turn := make(chan struct{}, 1)
	one := func(rec agent) (err error) {
		for taken := 0; ; taken++ {
			follows, lookErr := look(ctx, rec)
			if lookErr != nil || follows {
				return lookErr
			}
			if taken == turns {
				return err
			}
			select {
			case turn <- struct{}{}:
			case <-ctx.Done():
				return errors.Join(err, context.Cause(ctx))
			}
			repair, cancel := context.WithTimeout(ctx, superviseFor)
			err = e.ensureWaker(repair, rec)
			late := repair.Err() != nil
			cancel()
			<-turn
			if err == nil || !late {
				return err
			}
		}
	}
	errs := make([]error, len(recs))
	var wg sync.WaitGroup
	for i, r := range recs {
		wg.Go(func() { errs[i] = one(r) })
	}
	wg.Wait()
	return errs
}

// reconcileWaker makes h's waker follow h's lease, which the lifecycle lock
// guards and the waker is derived from: a live lease of an agent that is not
// in-process keeps exactly one live waker, and any other state (departed,
// in-process, forgotten) keeps none. It runs under h's own lock, and reads
// the lease under it, so of an adoption and a departure that race, the one
// that reconciles last leaves the waker matching the lease they both wrote
// (each writer reconciles after its write). The lifecycle lock is never held
// while waiting for it: amq wake check and start take seconds under load.
//
// Lock order: epic-lifecycle, epic-opening, handles/<h>, lifecycle, ledger.
// A holder of the lifecycle lock never waits for a handle's lock.
func (e Env) reconcileWaker(ctx context.Context, h core.Handle) (amq.WakeDecision, error) {
	unlock, err := e.Store.LockHandle(ctx, h)
	if err != nil {
		return 0, err
	}
	defer unlock()
	return e.reconcileWakerHeld(ctx, h)
}

// reconcileWakerHeld is reconcileWaker for a caller holding h's lock.
func (e Env) reconcileWakerHeld(ctx context.Context, h core.Handle) (amq.WakeDecision, error) {
	o, err := e.followLease(ctx, h)
	return o.decision, err
}

// wakerOutcome is what following a lease did to its handle's waker: kept
// or brought to the lease (follows, with Ensure's decision), or retired
// for want of a live lease (retired: whether there was one to retire).
type wakerOutcome struct {
	follows  bool
	decision amq.WakeDecision
	retired  bool
}

// followLease is reconcileWakerHeld with what it did.
func (e Env) followLease(ctx context.Context, h core.Handle) (wakerOutcome, error) {
	rec, ok, err := e.agentOf(h)
	if err != nil {
		return wakerOutcome{}, err
	}
	keep := ok && rec.Live() && !rec.Kind.InProcess()
	if !ok || !rec.Kind.InProcess() {
		// amq wake retire checks the waker's --inject-via path exists; a
		// wrapper that was removed (or never written, as when an adoption
		// failed on it) would make the retire fail and keep the waker.
		if err := e.prepareInjector(); err != nil {
			return wakerOutcome{}, fmt.Errorf("write the injector wrapper for %s's waker: %w", h, err)
		}
	}
	if !keep {
		retired, err := e.AMQ.RetireHandle(ctx, e.Paths.Root(), string(h))
		return wakerOutcome{retired: retired}, err
	}
	_, decision, err := e.AMQ.Ensure(ctx, e.waker(rec), e.Paths.Logs())
	return wakerOutcome{follows: true, decision: decision}, err
}

// Depart releases the lease of the agent that ended in loc (by its epoch, I4)
// and retires its waker; its identity stays a reservation for its session.
// A SessionEnd from an agent session other than the recorded one (a late hook
// from a replaced agent), or that does not prove it comes from the lease's
// process (endsOwnLease), changes nothing: collection releases a lease whose
// process is gone.
func (e Env) Depart(ctx context.Context, loc Location, in HookInput) error {
	rec, ok, err := e.agentIn(loc)
	if err != nil || !ok || !rec.Live() {
		return err
	}
	if in.SessionID != "" && rec.Session() != "" && in.SessionID != rec.Session() {
		return nil
	}
	if !e.endsOwnLease(rec, in) {
		return nil
	}
	return e.park(ctx, rec, store.DepartSessionEnd)
}

// park retires rec's waker and ends its lease for reason
// (store.Placement.DepartReason), if rec still holds the binding it was read
// with, and settles the departure. A waker that cannot be retired fails the
// park, and the record stays live for the next hook or collection to try
// again. The release is the departure: what follows can fail without undoing
// it, and the departure stays unfinished for collection to finish. A binding
// that changed since rec was read (a takeover, a move, a new process, a new
// conversation in the same process) is left alone: whatever rec's reader
// observed was about another one.
func (e Env) park(ctx context.Context, rec agent, reason string) error {
	left, released, err := e.departHeld(ctx, rec, reason)
	if err != nil || !released {
		return err
	}
	e.settleDeparture(ctx, left)
	return nil
}

// departHeld, under rec's handle lock so no waker comes back in between,
// retires rec's waker and then, under the lifecycle lock, releases its lease
// as unfinished, each only while rec still holds the binding it was read
// with (sameBinding). A retire that succeeds before a binding that changed
// meanwhile is left to the newer binding's adoption, which reconciles its
// waker after this lock is released.
func (e Env) departHeld(ctx context.Context, rec agent, reason string) (agent, bool, error) {
	unlockHandle, err := e.Store.LockHandle(ctx, rec.Handle)
	if err != nil {
		return rec, false, err
	}
	defer unlockHandle()
	if now, ok, err := e.agentOf(rec.Handle); err != nil || !ok || !sameBinding(now, rec) {
		return rec, false, err
	}
	if !rec.Kind.InProcess() {
		if err := e.prepareInjector(); err != nil {
			return rec, false, fmt.Errorf("restore the injector wrapper to retire %s's waker: %w", rec.Handle, err)
		}
	}
	if _, err := e.AMQ.RetireHandle(ctx, e.Paths.Root(), string(rec.Handle)); err != nil {
		return rec, false, err
	}
	left, released, err := e.releaseBound(ctx, rec, reason)
	if !released {
		// The lease stays live (its binding changed, or the lock could not be
		// had): its waker follows it again, within a bound of its own, since
		// the caller's context may be what ended.
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), superviseFor)
		defer cancel()
		if _, rerr := e.reconcileWakerHeld(rctx, rec.Handle); rerr != nil {
			fmt.Fprintf(Diagnostics, "bring back the waker of %s, whose lease stays: %v\n", rec.Handle, rerr)
		}
	}
	return left, released, err
}

// releaseBound releases rec's lease as departed for reason, unfinished,
// under the lifecycle lock, while rec still holds its binding.
func (e Env) releaseBound(ctx context.Context, rec agent, reason string) (agent, bool, error) {
	unlock, err := e.Store.LockLifecycle(ctx)
	if err != nil {
		return rec, false, err
	}
	defer unlock()
	now, ok, err := e.agentOf(rec.Handle)
	if err != nil || !ok || !sameBinding(now, rec) {
		return rec, false, err
	}
	left, err := e.releaseLease(now, store.Departure{Reason: reason, At: e.Now().UTC(), Unfinished: true})
	return left, err == nil, err
}

// sameBinding reports whether now, read again, is still live in the binding
// rec was read with: the same lease and the same conversation. A process
// keeps its lease's epoch across a new conversation (/clear), so the lease
// alone does not tell the old conversation's SessionEnd from the new one.
func sameBinding(now, rec agent) bool {
	return now.Live() && rec.lease != nil && sameLease(*now.lease, *rec.lease) && now.Session() == rec.Session()
}

// sameLease reports whether a and b are one lease: one epoch, in one block,
// held by one process.
func sameLease(a, b store.Lease) bool {
	return a.Epoch == b.Epoch && a.Server == b.Server && a.BlockID == b.BlockID && a.Incarnation == b.Incarnation
}

// settleDeparture does what follows a released lease, outside the lifecycle
// lock: the session hears that left's agent left, a tab it shared follows
// the agent left in it, and the departure is finished.
func (e Env) settleDeparture(ctx context.Context, left agent) {
	e.leaveSession(ctx, left)
	// The tab is on the record's server, which collection may not be on.
	if on, err := e.envOn(left.Server); err != nil {
		fmt.Fprintf(Diagnostics, "follow the tab %s of %s: %v\n", left.WindowID, left.Handle, err)
	} else {
		on.followTab(ctx, left.Server, left.SessionID, left.WindowID)
	}
	if err := e.finishDeparture(ctx, left); err != nil {
		fmt.Fprintf(Diagnostics, "finish the departure of %s: %v\n", left.Handle, err)
	}
}

// finishDeparture does what a departure must not lose: its waker retired,
// its window notes cleared, and, unless it was quiet (quietDeparture), its
// session told (wakeForDeparture), a lead's departure kept in its Hub's
// inbox. Nothing else would ever tell an idle lead, so this runs until it
// succeeds, which may tell it twice. Notes about leaving are advice and are
// not repeated here. It runs under the handle's lock, so two finishers of
// one departure do not interleave, and only for the departure rec read
// (sameDeparture): a handle taken back, or forgotten and named afresh, since
// owes nothing for it. The Hub's personal agent is rung after the lock is
// released, and a personal agent's departure rings its Hub's rings it left
// unread again (strandedRings).
func (e Env) finishDeparture(ctx context.Context, rec agent) error {
	ring, err := e.finishDepartureLocked(ctx, rec)
	if ring != nil {
		e.ringHub(ctx, *ring)
	}
	e.personalMoved(ctx, rec, false)
	return err
}

func (e Env) finishDepartureLocked(ctx context.Context, rec agent) (*store.HubInboxEntry, error) {
	unlockHandle, err := e.Store.LockHandle(ctx, rec.Handle)
	if err != nil {
		return nil, err
	}
	defer unlockHandle()
	if _, err := e.reconcileWakerHeld(ctx, rec.Handle); err != nil {
		return nil, fmt.Errorf("retire the waker: %w", err)
	}
	// A second finisher of the same departure (two collectors from one
	// snapshot) finds it finished and owes nothing.
	if now, ok, err := e.agentOf(rec.Handle); err != nil || !ok || !sameDeparture(now, rec) || !now.departure().Unfinished {
		return nil, err
	}
	// Notes about who joined are about the session it was in; a resume may
	// be elsewhere, much later.
	if err := e.clearWindowNotes(ctx, rec.Handle); err != nil {
		return nil, err
	}
	var ring *store.HubInboxEntry
	if !quietDeparture(rec.departReason()) {
		if ring, err = e.wakeForDeparture(ctx, rec); err != nil {
			return ring, err
		}
	}
	unlock, err := e.Store.LockLifecycle(ctx)
	if err != nil {
		return ring, err
	}
	defer unlock()
	if now, ok, err := e.agentOf(rec.Handle); err != nil || !ok || !sameDeparture(now, rec) {
		return ring, err
	}
	return ring, e.Store.FinishDeparture(rec.Handle)
}

// quietDeparture reports whether a departure for reason tells nobody: an
// Epic closed (everyone it would tell was in the session just killed) or a
// peer retired as finished (Retiring a peer).
func quietDeparture(reason string) bool {
	return reason == store.DepartEpicClosed || reason == store.DepartRetired
}

// sameDeparture reports whether now is still departed from the placement
// rec departed from. A handle forgotten and named afresh starts its epochs
// over, so the placement's start and the departure's time tell them apart.
func sameDeparture(now, rec agent) bool {
	a, b := now.departure(), rec.departure()
	return a != nil && b != nil && a.Epoch == b.Epoch && a.AcquiredAt.Equal(b.AcquiredAt) && a.DepartedAt.Equal(b.DepartedAt)
}

func (e Env) clearWindowNotes(ctx context.Context, h core.Handle) error {
	unlock, err := e.Store.LockLedger(ctx, h)
	if err != nil {
		return err
	}
	defer unlock()
	return e.Store.ClearWindowNotes(h)
}

// leaveSession queues, for each live agent recorded in rec's session, a note
// that rec's agent left. It reads only records, so a crash found by
// collection, whose block is gone, is told like a SessionEnd. Like a join
// it is advice: a failure is reported, and the departure stands. An agent
// its role does not announce (RoleCaps) neither is told nor tells.
func (e Env) leaveSession(ctx context.Context, rec agent) {
	if !placed(rec) || !core.RoleCaps(rec.Role).Announced {
		return
	}
	recs, err := e.agents()
	if err != nil {
		fmt.Fprintf(Diagnostics, "tell the session that %s left: %v\n", rec.Handle, err)
		return
	}
	note := core.LeftNotice(peerOf(rec))
	for _, r := range recs {
		if r.Live() && r.Handle != rec.Handle && together(r, rec) && core.RoleCaps(r.Role).Announced {
			if err := e.noteWindow(ctx, r, note); err != nil {
				fmt.Fprintf(Diagnostics, "tell %s that %s left: %v\n", r.Handle, rec.Handle, err)
			}
		}
	}
}

// Collect reconciles records with Rex: an agent whose block is gone or whose
// process exited departed without a SessionEnd (it crashed, or its pane was
// closed) and is parked like a departure; an unfinished departure is
// finished, and a departed record past its reservation is then forgotten. An agent
// that is alive but not in the foreground (an editor it opened) stays live,
// and a server that cannot be reached leaves its records alone: absence
// cannot be proven. Rex is asked with no lock held; each change is made
// under the lifecycle lock only if the record is still what was observed.
//
// It is housekeeping, run on the way to something else: what Rex could not
// say is not its failure. Reconcile is the same for a caller that asked for it.
func (e Env) Collect(ctx context.Context) error {
	_, err := e.collectAll(ctx)
	return err
}

// Reconcile is Collect for a person or agent that asked for it (agent
// collect): a live agent whose record stands only because Rex could not say
// whether it still runs is an error too, since nothing was settled for it.
func (e Env) Reconcile(ctx context.Context) error {
	unseen, err := e.collectAll(ctx)
	return errors.Join(err, unseen)
}

func (e Env) collectAll(ctx context.Context) (unseen, err error) {
	unseen, err = e.collect(ctx, func(agent) bool { return true })
	return unseen, errors.Join(err, e.dropExpiredReservations())
}

// dropExpiredReservations deletes the handle reservations whose launches
// were not adopted in time (provision.go); they no longer keep their names.
func (e Env) dropExpiredReservations() error {
	rs, err := e.Store.Reservations()
	if err != nil {
		return err
	}
	var errs []error
	for token, r := range rs {
		if r.Expired(e.Now()) {
			errs = append(errs, e.Store.DeleteReservation(token))
		}
	}
	return errors.Join(errs...)
}

// CollectPlan is what a collect would do now, found by the same checks and
// changing nothing: the live agents Rex shows gone, each with why; the
// departures left unfinished; the departed identities past their
// reservation; and the launch reservations that expired. Unobserved lists
// the live agents Rex could not say anything about, which a collect leaves
// alone.
type CollectPlan struct {
	Park             []PlannedPark `json:"would_park"`
	Finish           []core.Handle `json:"would_finish"`
	Forget           []core.Handle `json:"would_forget"`
	DropReservations []core.Handle `json:"would_drop_reservations"`
	Unobserved       []core.Handle `json:"unobserved"`
}

// PlannedPark is one agent a collect would park, and the reason it would
// record.
type PlannedPark struct {
	Handle core.Handle `json:"handle"`
	Reason string      `json:"reason"`
}

// PlanCollect is what Collect would do now (CollectPlan).
func (e Env) PlanCollect(ctx context.Context) (CollectPlan, error) {
	plan, err := e.planCollect(ctx, func(agent) bool { return true })
	if err != nil {
		return plan, err
	}
	rs, err := e.Store.Reservations()
	if err != nil {
		return plan, err
	}
	for _, r := range rs {
		if r.Expired(e.Now()) {
			plan.DropReservations = append(plan.DropReservations, r.Handle)
		}
	}
	slices.Sort(plan.DropReservations)
	return plan, nil
}

// planCollect is what collect would do with the records covers selects:
// collectOne's checks, each answered without its change.
func (e Env) planCollect(ctx context.Context, covers func(agent) bool) (CollectPlan, error) {
	plan := CollectPlan{Park: []PlannedPark{}, Finish: []core.Handle{}, Forget: []core.Handle{}, DropReservations: []core.Handle{}, Unobserved: []core.Handle{}}
	recs, err := e.agents()
	if err != nil {
		return plan, err
	}
	for _, rec := range recs {
		if !covers(rec) {
			continue
		}
		if rec.Live() {
			switch code, gone, unseen := e.goneFor(ctx, rec); {
			case gone:
				plan.Park = append(plan.Park, PlannedPark{Handle: rec.Handle, Reason: code})
			case unseen != nil:
				plan.Unobserved = append(plan.Unobserved, rec.Handle)
			}
			continue
		}
		if p := rec.departure(); p != nil && p.Unfinished {
			plan.Finish = append(plan.Finish, rec.Handle)
		}
		if e.reservationOver(rec) {
			plan.Forget = append(plan.Forget, rec.Handle)
		}
	}
	return plan, nil
}

// collect reconciles the records covers selects. A failed record does not
// stop the rest. unseen names, apart from err, each live agent Rex could not
// say anything about, whose record stands, and why.
func (e Env) collect(ctx context.Context, covers func(agent) bool) (unseen, err error) {
	recs, err := e.agents()
	if err != nil {
		return nil, err
	}
	var errs, unknown []error
	for _, rec := range recs {
		if !covers(rec) {
			continue
		}
		why, err := e.collectOne(ctx, rec)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", rec.Handle, err))
		}
		if why != nil {
			unknown = append(unknown, fmt.Errorf("%s: Rex could not say whether it still runs: %w", rec.Handle, why))
		}
	}
	return errors.Join(unknown...), errors.Join(errs...)
}

// collectOne parks the live rec if Rex shows it gone. A departed rec is
// finished first, if it still owes anything (its waker, its window notes,
// its notice), with a waker that came up after it left retired
// (retireLateWaker), and forgotten only after that, once past its reservation: a
// departure's obligations do not lapse with its reservation, and once the
// identity is gone nothing would meet them. A finish that fails keeps the
// record for the next pass. unseen is why Rex could not say whether the live
// rec is gone (parkIfGone).
func (e Env) collectOne(ctx context.Context, rec agent) (unseen, err error) {
	if rec.Live() {
		return e.parkIfGone(ctx, rec)
	}
	if p := rec.departure(); p != nil && p.Unfinished {
		fctx, cancel := context.WithTimeout(ctx, finishDepartureFor)
		defer cancel()
		if err := e.finishDeparture(fctx, rec); err != nil {
			return nil, err
		}
	}
	e.retireLateWaker(ctx, rec)
	if e.reservationOver(rec) {
		return nil, e.forgetIfOver(ctx, rec.Handle)
	}
	return nil, nil
}

// retireLateWaker stops the waker that the departed rec left behind: one that
// was still starting when rec left held no lock yet (amq.ErrStarting), so its
// departure found none to retire, and it came up for nobody. The departure is
// complete without it, so a failure is logged and the next pass tries again.
func (e Env) retireLateWaker(ctx context.Context, rec agent) {
	left, err := e.AMQ.HoldsWakeLock(e.Paths.Root(), string(rec.Handle))
	if err == nil && left {
		ctx, cancel := context.WithTimeout(ctx, finishDepartureFor)
		defer cancel()
		err = e.ensureWaker(ctx, rec)
	}
	if err != nil {
		fmt.Fprintf(Diagnostics, "retire the waker %s left: %v\n", rec.Handle, err)
	}
}

// reservationOver reports whether the departed rec's handle is no longer
// reserved for a resume: ReserveFor after it departed, or after it was first
// adopted when an adoption died between writing the identity and acquiring
// its lease (it was never placed anywhere).
func (e Env) reservationOver(rec agent) bool {
	if rec.Live() {
		return false
	}
	if p := rec.departure(); p != nil {
		return e.Now().Sub(p.DepartedAt) > ReserveFor
	}
	return e.Now().Sub(rec.FirstAdoptedAt) > ReserveFor
}

// forgetIfOver forgets h, under the lifecycle lock, when its record read
// there is still past its reservation and owes nothing: a resume, a new
// identity of the same name, or a departure not yet finished, since the
// unlocked read keeps it. A never-placed identity has no departure to
// finish.
func (e Env) forgetIfOver(ctx context.Context, h core.Handle) error {
	unlock, err := e.Store.LockLifecycle(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	now, ok, err := e.agentOf(h)
	if err != nil || !ok || !e.reservationOver(now) {
		return err
	}
	if p := now.departure(); p != nil && p.Unfinished {
		return nil
	}
	return e.forgetIdentity(ctx, h)
}

// forgetIdentity forgets h (Store.ForgetIdentity) under its ledger lock,
// which the writers of its window notes and titles hold: one that read h
// live either wrote before the forget, which removes what it wrote, or
// finds h gone (noteWindow). The caller holds the lifecycle lock.
func (e Env) forgetIdentity(ctx context.Context, h core.Handle) error {
	unlock, err := e.Store.LockLedger(ctx, h)
	if err != nil {
		return err
	}
	defer unlock()
	return e.Store.ForgetIdentity(h)
}

// parkIfGone parks the live agent of rec if Rex shows it is gone. unseen is
// why Rex could not say: an unreachable or failing server cannot prove the
// agent is gone, and the record stands.
func (e Env) parkIfGone(ctx context.Context, rec agent) (unseen, err error) {
	code, gone, unseen := e.goneFor(ctx, rec)
	if gone {
		return nil, e.park(ctx, rec, code)
	}
	return unseen, nil
}

// goneFor reports whether Rex shows the live agent of rec gone, and why
// (code, the departure's reason). unseen is why Rex could not say.
func (e Env) goneFor(ctx context.Context, rec agent) (code string, gone bool, unseen error) {
	on, err := e.envOn(rec.Server)
	if err != nil {
		return "", false, err
	}
	return on.goneIn(ctx, rec)
}

// goneIn is goneFor on an Env already bound to rec's server.
func (e Env) goneIn(ctx context.Context, rec agent) (code string, gone bool, unseen error) {
	b, err := e.observeBinding(ctx, rec)
	if err != nil {
		return "", false, err
	}
	if o, bound := core.CheckBinding(b); !bound && o.Progress == core.Failed {
		return o.Code, true, nil
	}
	return "", false, nil
}
