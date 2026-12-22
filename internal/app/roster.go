package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fsutil"
	"github.com/loaful/corex/internal/store"
)

// A handle whose agent will never be resumed loses its mailbox, so a mailbox
// directory exists only for agents that may still run (internal/amq/roster.go).
// Its roster entry in meta/config.json stays: amq owns that file, `amq init
// --add` never reads the entries it was not asked about, and a handle with
// no identity can be mailed by no one (core.CanExchange). Unresumable is a
// terminal departure: an Epic closed (`epic revive` never revives a closed
// Epic) or a peer retired as finished. Each leaves on its event (Epic close,
// agent retire) and a sweep (agent collect, and the session watchers every
// rosterSweepEvery) takes whatever is left, the mailboxes of identities
// collection forgot included. A personal agent's or a free session's
// departure stays reserved for a resume (ReserveFor), and its mailbox with
// it, until collection forgets it; the sweep then takes the mailbox.

// rosterSweepEvery is how often a session watcher sweeps the roster.
// historyCleanupEvery is how often the same periodic maintenance pass prunes
// read/sent AMQ history older than historyOlderThan or above historyMaxSize
// per mailbox (unread mail, DLQ, extension data, open obligations, and armed
// follow-ups are preserved by amq itself). It matches ReserveFor (7d) so
// periodic history pruning runs on an Epic-scale cadence.
const (
	rosterSweepEvery    = 10 * time.Minute
	historyCleanupEvery = ReserveFor          // 7d (168h)
	historyOlderThan    = 30 * 24 * time.Hour // 720h
	historyMaxSize      = "100MB"
)

// RosterReport is what a roster retirement did.
type RosterReport struct {
	// Pruned had their mailboxes removed by this retirement.
	Pruned []core.Handle `json:"pruned"`
	// Forgotten lost their identity records too.
	Forgotten []core.Handle `json:"forgotten"`
	// Kept stayed, each with why: its mailbox holds mail (amq's reason), it
	// runs again, its departure is unfinished, or a launch reserved it.
	Kept map[core.Handle]string `json:"kept,omitempty"`
}

func (r *RosterReport) keep(h core.Handle, why string) {
	if r.Kept == nil {
		r.Kept = map[core.Handle]string{}
	}
	r.Kept[h] = why
}

// retireRoster takes hs out of the amq root one handle at a time: under its
// handle's lock (which every mailbox maker holds), it checks that the handle
// still may leave (unresumable, departure finished, not reserved) and
// removes its mailbox through amq (which keeps one holding mail); once the
// mailbox is gone it forgets, under the lifecycle lock, the identity forget
// selects, if the record is still the one read. A handle with no identity
// (forgotten already) leaves unless a launch reserved it.
func (e Env) retireRoster(ctx context.Context, hs []core.Handle, forget func(agent) bool) (RosterReport, error) {
	var rep RosterReport
	hs = slices.Clone(hs)
	slices.Sort(hs)
	hs = slices.Compact(hs)
	var errs []error
	for _, h := range hs {
		if err := e.retireHandle(ctx, h, forget, &rep); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", h, err))
		}
	}
	slices.Sort(rep.Forgotten)
	return rep, errors.Join(errs...)
}

func (e Env) retireHandle(ctx context.Context, h core.Handle, forget func(agent) bool, rep *RosterReport) error {
	unlock, err := e.Store.LockHandle(ctx, h)
	if err != nil {
		return err
	}
	defer unlock()
	reserved, err := e.reservedNames()
	if err != nil {
		return err
	}
	rec, ok, err := e.agentOf(h)
	if err != nil {
		return err
	}
	if why := mayLeave(rec, ok, reserved[h]); why != "" {
		rep.keep(h, why)
		return nil
	}
	r, err := e.AMQ.RemoveMailbox(ctx, e.Paths.Root(), string(h))
	if err != nil {
		return err
	}
	if !r.Gone() {
		rep.keep(h, r.Refusal)
		return nil
	}
	if r.Removed {
		rep.Pruned = append(rep.Pruned, h)
	}
	if !ok {
		return nil
	}
	gone, err := e.forgetRetired(ctx, map[core.Handle]agent{h: rec}, forget)
	rep.Forgotten = append(rep.Forgotten, gone...)
	return err
}

// mayLeave is why h, read as rec (ok false: no identity), stays in the
// roster; "" when it may leave.
func mayLeave(rec agent, ok, reserved bool) string {
	switch {
	case reserved:
		return "reserved for a launch"
	case !ok:
		return ""
	case rec.Live():
		return "running"
	}
	p := rec.departure()
	switch {
	case p == nil:
		return "never placed"
	case p.Unfinished:
		return "departure unfinished"
	case !quietDeparture(p.DepartReason):
		return "reserved for a resume"
	}
	return ""
}

// forgetRetired forgets, under the lifecycle lock, the identity of each
// record of read that forget selects and that is still departed from the
// same placement.
func (e Env) forgetRetired(ctx context.Context, read map[core.Handle]agent, forget func(agent) bool) ([]core.Handle, error) {
	if forget == nil || len(read) == 0 {
		return nil, nil
	}
	unlock, err := e.Store.LockLifecycle(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	var gone []core.Handle
	var errs []error
	for h, rec := range read {
		if !forget(rec) {
			continue
		}
		now, ok, err := e.agentOf(h)
		if err != nil || !ok || !sameDeparture(now, rec) {
			errs = append(errs, err)
			continue
		}
		if err := e.forgetIdentity(ctx, h); err != nil {
			errs = append(errs, err)
			continue
		}
		gone = append(gone, h)
	}
	slices.Sort(gone)
	return gone, errors.Join(errs...)
}

// reservedNames are the handles unexpired launch reservations keep.
func (e Env) reservedNames() (map[core.Handle]bool, error) {
	rs, err := e.Store.Reservations()
	if err != nil {
		return nil, err
	}
	out := map[core.Handle]bool{}
	for _, r := range rs {
		if !r.Expired(e.Now()) {
			out[r.Handle] = true
		}
	}
	return out, nil
}

// retireEpicRoster takes the handles of the closed Epic session out of the
// root, forgetting their identities: every agent of it that departed for
// epic_closed or retired.
func (e Env) retireEpicRoster(ctx context.Context, epic core.SessionKey) (RosterReport, error) {
	recs, err := e.agents()
	if err != nil {
		return RosterReport{}, err
	}
	var hs []core.Handle
	for _, r := range recs {
		if p := r.departure(); p != nil && r.Server == epic.Server && r.SessionID == epic.SessionID && quietDeparture(p.DepartReason) {
			hs = append(hs, r.Handle)
		}
	}
	return e.retireRoster(ctx, hs, func(agent) bool { return true })
}

// SweepRoster takes every handle that will never be resumed out of the root:
// the records departed for epic_closed (identities forgotten), those retired
// (identities forgotten once their Epic is closed, kept for its view's
// pulse until then), and mailboxes of handles with no identity that the
// adapter named (core.LooksLikeHandle). Mailboxes of other names are left.
func (e Env) SweepRoster(ctx context.Context) (RosterReport, error) {
	hs, err := e.rosterCandidates()
	if err != nil {
		return RosterReport{}, err
	}
	return e.retireRoster(ctx, hs, e.epicOver)
}

// PlanRosterSweep is the handles SweepRoster would try to retire now; amq
// keeps each whose mailbox still holds mail, and corex each that runs
// again or a launch reserved.
func (e Env) PlanRosterSweep() ([]core.Handle, error) {
	hs, err := e.rosterCandidates()
	if hs == nil {
		hs = []core.Handle{}
	}
	return hs, err
}

// rosterCandidates is SweepRoster's handles: those departed quietly whose
// mailbox remains or whose Epic is over, and every mailbox the roster does
// not name.
func (e Env) rosterCandidates() ([]core.Handle, error) {
	recs, err := e.agents()
	if err != nil {
		return nil, err
	}
	boxes, err := mailboxDirs(e.Paths.Root())
	if err != nil {
		return nil, err
	}
	var hs []core.Handle
	known := map[core.Handle]bool{}
	for _, r := range recs {
		known[r.Handle] = true
		p := r.departure()
		if p == nil || !quietDeparture(p.DepartReason) {
			continue
		}
		// One whose mailbox is gone already (a peer retired from an Epic
		// still open) is looked at again only to forget it.
		if mailboxExists(e.Paths.Root(), r.Handle) || e.epicOver(r) {
			hs = append(hs, r.Handle)
		}
	}
	for _, b := range boxes {
		if h := core.Handle(b); !known[h] && core.LooksLikeHandle(b) {
			hs = append(hs, h)
		}
	}
	return hs, nil
}

// mailboxDirs lists the names of the mailbox directories under root
// (agents/<handle>), whatever meta/config.json lists: a mailbox amq made for
// a handle the roster does not name holds mail all the same. An
// uninitialised root has none; a symlink is not a mailbox.
func mailboxDirs(root string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(root, "agents"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, entry := range entries {
		if entry.IsDir() {
			out = append(out, entry.Name())
		}
	}
	return out, nil
}

// mailboxExists reports whether h has a mailbox directory under root.
func mailboxExists(root string, h core.Handle) bool {
	_, err := os.Stat(filepath.Join(root, "agents", string(h)))
	return err == nil
}

// epicOver reports whether rec's departure ends its identity: an Epic closed
// with it, or a retirement from an Epic since closed.
func (e Env) epicOver(rec agent) bool {
	p := rec.departure()
	if p == nil {
		return false
	}
	if p.DepartReason == store.DepartEpicClosed {
		return true
	}
	lc, ok, err := e.Store.EpicLifecycle(rec.SessionID)
	return err == nil && ok && lc.State == store.EpicClosed
}

// CleanupHistory prunes bounded read/sent history across mailboxes under the
// AMQ root via `amq cleanup --history-older-than --history-max-size`. Unread
// mail, dead letters, extension data, open obligations, and armed follow-ups
// are preserved by amq itself.
func (e Env) CleanupHistory(ctx context.Context) (amq.HistoryCleanup, error) {
	return e.AMQ.CleanupHistory(ctx, e.Paths.Root(), historyOlderThan, historyMaxSize, false)
}

// PlanHistoryCleanup is what CleanupHistory would remove now: amq cleanup's
// dry run, under the same bounds.
func (e Env) PlanHistoryCleanup(ctx context.Context) (amq.HistoryCleanup, error) {
	return e.AMQ.CleanupHistory(ctx, e.Paths.Root(), historyOlderThan, historyMaxSize, true)
}

// sweepIfDue sweeps the roster when no sweep ran for rosterSweepEvery and
// no other process sweeps now; the session watchers call it on each look.
// When due (at most once per historyCleanupEvery), it also runs bounded AMQ
// history cleanup under the same roster-sweep lock.
func (e Env) sweepIfDue(ctx context.Context) {
	stamp := filepath.Join(e.Paths.Home, "roster-swept")
	if st, err := os.Stat(stamp); err == nil && e.Now().Sub(st.ModTime()) < rosterSweepEvery {
		return
	}
	once, cancel := context.WithCancel(ctx)
	cancel() // a cancelled context tries the lock once
	unlock, err := fsutil.Flock(once, filepath.Join(e.Paths.Home, "roster-sweep.lock"))
	if err != nil {
		return // another process sweeps
	}
	defer unlock()
	if err := fsutil.WriteAtomic(stamp, []byte(e.Now().UTC().Format(time.RFC3339)+"\n")); err != nil {
		fmt.Fprintf(Diagnostics, "sweep the roster: %v\n", err)
		return
	}
	if rep, err := e.SweepRoster(ctx); err != nil || len(rep.Pruned) > 0 {
		fmt.Fprintf(Diagnostics, "swept the roster: pruned %d, forgot %d, kept %d: %v\n", len(rep.Pruned), len(rep.Forgotten), len(rep.Kept), err)
	}
	if ctx.Err() != nil {
		// Cut short by the watcher that started it: the next one sweeps
		// again rather than wait out rosterSweepEvery.
		if err := os.Remove(stamp); err != nil {
			fmt.Fprintf(Diagnostics, "sweep the roster: %v\n", err)
		}
		return
	}
	e.cleanupHistoryIfDue(ctx)
}

func (e Env) cleanupHistoryIfDue(ctx context.Context) {
	historyStamp := filepath.Join(e.Paths.Home, "history-cleaned")
	if st, err := os.Stat(historyStamp); err == nil && e.Now().Sub(st.ModTime()) < historyCleanupEvery {
		return
	}
	rep, err := e.CleanupHistory(ctx)
	if err != nil {
		fmt.Fprintf(Diagnostics, "cleanup amq history: %v\n", err)
		return
	}
	if err := fsutil.WriteAtomic(historyStamp, []byte(e.Now().UTC().Format(time.RFC3339)+"\n")); err != nil {
		fmt.Fprintf(Diagnostics, "record amq history cleanup: %v\n", err)
	}
	if rep.Removed > 0 {
		fmt.Fprintf(Diagnostics, "cleaned amq history: removed %d (%d bytes)\n", rep.Removed, rep.HistoryBytes)
	}
}
