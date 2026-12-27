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

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/fsutil"
	"github.com/loaful/corex/internal/store"
)

// A desk (core.Desk) is two facts, each written in one place. Which desk an
// agent has is its identity's, recorded at the handle's first adoption and
// never changed. Who holds a desk is a lease's: at most one live lease holds
// it, decided as the lease is committed (sitDown), so a holder that leaves or
// dies leaves the desk free with no record to clear, and an agent that found
// it held gets it at its next adoption at the earliest.

// deskIn is the desk whose folder is cwd, in the Hub directory hub; ok is
// false for every other directory, one inside a desk's folder included.
func deskIn(hub, cwd string) (d core.Desk, ok bool, err error) {
	if hub == "" || cwd == "" {
		return core.Desk{}, false, nil
	}
	dir, err := fsutil.ResolvePath(cwd)
	if err != nil {
		return core.Desk{}, false, err
	}
	desks, err := os.Stat(core.DesksDir(hub))
	if errors.Is(err, fs.ErrNotExist) {
		return core.Desk{}, false, nil
	}
	if err != nil {
		return core.Desk{}, false, err
	}
	if up, err := os.Stat(filepath.Dir(dir)); err != nil || !os.SameFile(up, desks) {
		return core.Desk{}, false, err
	}
	return deskNamed(hub, filepath.Base(dir))
}

// deskNamed is the desk name of the Hub directory hub, while it has a folder.
// On a filesystem that takes several spellings for one folder (macOS), the
// desk has the folder's own: one folder is never two desks.
func deskNamed(hub, name string) (d core.Desk, ok bool, err error) {
	if hub == "" || !core.ValidDeskName(name) {
		return core.Desk{}, false, nil
	}
	asked, err := os.Lstat(core.Desk{Hub: hub, Name: name}.Folder())
	if errors.Is(err, fs.ErrNotExist) {
		return core.Desk{}, false, nil
	}
	if err != nil || !asked.IsDir() {
		return core.Desk{}, false, err
	}
	all, err := desksOf(hub)
	if err != nil {
		return core.Desk{}, false, err
	}
	if d := (core.Desk{Hub: hub, Name: name}); slices.Contains(all, d) {
		return d, true, nil
	}
	for _, d := range all {
		if st, err := os.Lstat(d.Folder()); err == nil && os.SameFile(st, asked) {
			return d, true, nil
		}
	}
	return core.Desk{}, false, nil
}

// desksOf lists the desks of the Hub directory hub, by name: each folder
// directly under its projects directory. A link to a folder is none, since an
// agent opened there works elsewhere.
func desksOf(hub string) ([]core.Desk, error) {
	ents, err := os.ReadDir(core.DesksDir(hub))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []core.Desk
	for _, ent := range ents {
		if ent.IsDir() && core.ValidDeskName(ent.Name()) {
			out = append(out, core.Desk{Hub: hub, Name: ent.Name()})
		}
	}
	return out, nil
}

// holds reports whether a holds the desk d now.
func (a agent) holds(d core.Desk) bool {
	return !d.IsZero() && a.Live() && a.lease.HoldsDesk && a.Desk == d
}

// deskHolder is the agent among recs that holds d.
func deskHolder(recs []agent, d core.Desk) (agent, bool) {
	i := slices.IndexFunc(recs, func(r agent) bool { return r.holds(d) })
	if i < 0 {
		return agent{}, false
	}
	return recs[i], true
}

// deskProbeFor bounds how long Rex is asked whether the holder of a desk is
// still there. The one who asks is another agent, whose own start waits for
// the answer.
const deskProbeFor = time.Second

// deskHolderGone is ghostReason of cur, which holds a desk. One Rex does not
// answer for in time still holds it.
func (e Env) deskHolderGone(ctx context.Context, cur agent) (string, bool) {
	ctx, cancel := context.WithTimeout(ctx, deskProbeFor)
	defer cancel()
	return e.ghostReason(ctx, cur)
}

// probeDeskHolder judges, for a probe, the other agent that holds d; nil when
// none does.
func (e Env) probeDeskHolder(ctx context.Context, recs []agent, d core.Desk, self core.Handle) *holderVerdict {
	cur, ok := deskHolder(recs, d)
	if !ok || cur.Handle == self {
		return nil
	}
	reason, gone := e.deskHolderGone(ctx, cur)
	return &holderVerdict{holder: cur, reason: reason, gone: gone}
}

// sitDown decides whether the agent about to be leased l, whose desk is d,
// holds it from this adoption on: when nobody else does, when the one that
// does is in l's block, which l replaces, or when it was proven gone (judged,
// by the probe), which releases and returns it. A holder the probe did not
// judge was adopted or moved since, so it lives. The caller holds
// LockLifecycle and commits l before it lets go, so of two agents that sit
// down at once one finds the other.
func (e Env) sitDown(d core.Desk, l store.Lease, judged *holderVerdict, at time.Time) (holds bool, left *agent, err error) {
	recs, err := e.agents()
	if err != nil {
		return false, nil, err
	}
	cur, ok := deskHolder(recs, d)
	switch {
	case !ok || cur.Handle == l.Handle || cur.Server == l.Server && cur.BlockID == l.BlockID:
		return true, nil, nil
	case judged == nil || !judged.gone || !sameGhost(cur, judged.holder):
		return false, nil, nil
	}
	gone, err := e.releaseLease(cur, store.Departure{Reason: judged.reason, At: at, Unfinished: true})
	if err != nil {
		return false, nil, fmt.Errorf("release %s, which held the desk %s: %w", cur.Handle, d.Name, err)
	}
	fmt.Fprintf(Diagnostics, "%s left the desk %s (%s)\n", cur.Handle, d.Name, judged.reason)
	return true, &gone, nil
}

// deskNotice is what rec's start notice says of its desk, "" for an agent
// that has none.
func (e Env) deskNotice(rec agent) string {
	switch {
	case rec.Desk.IsZero():
		return ""
	case rec.holds(rec.Desk):
		return core.HolderNotice(rec.Desk)
	}
	recs, err := e.agents()
	if err != nil {
		fmt.Fprintf(Diagnostics, "who holds the desk %s: %v\n", rec.Desk.Name, err)
	}
	if holder, ok := deskHolder(recs, rec.Desk); ok {
		return core.BystanderNotice(rec.Desk, holder.Handle)
	}
	key, err := e.hubOfSession(rec.SessionID)
	if err != nil {
		fmt.Fprintf(Diagnostics, "the Hub of %s: %v\n", rec.SessionID, err)
	}
	return core.EmptyDeskNotice(rec.Desk, key.Dir() == rec.Desk.Hub)
}

// DeskSeat is a desk as a command's result names it: its folder, which an
// agent is opened in to work there, and who holds it, nil for nobody.
type DeskSeat struct {
	Name   string       `json:"name"`
	Folder string       `json:"folder"`
	Holder *core.Handle `json:"holder"`
}

// DeskView is a desk as `desk list` shows it.
type DeskView struct {
	DeskSeat
	// Page is the page of the folder, which corex does not read.
	Page string `json:"page"`
}

// seatOf is d with whoever holds it now. One whose pane or process is gone
// holds nothing, whether or not its lease was collected yet; one Rex cannot
// speak for still does.
func (e Env) seatOf(ctx context.Context, d core.Desk) (DeskSeat, error) {
	seat := DeskSeat{Name: d.Name, Folder: d.Folder()}
	recs, err := e.agents()
	if err != nil {
		return seat, err
	}
	if cur, ok := deskHolder(recs, d); ok {
		if _, gone := e.deskHolderGone(ctx, cur); !gone {
			seat.Holder = &cur.Handle
		}
	}
	return seat, nil
}

// ListDesks lists the desks of the Operator's Hub.
func (e Env) ListDesks(ctx context.Context, getenv func(string) string, hub string) ([]DeskView, error) {
	op, err := e.ResolveOperator(getenv)
	if err != nil {
		return nil, err
	}
	scope, err := e.cockpitScope(op, CockpitViewRequest{Hub: hub})
	if err != nil {
		return nil, err
	}
	if scope.hubDir == "" {
		return nil, fault.New(fault.FailedPrecondition, "a desk is a folder of a Hub, and no Hub directory is configured").
			With("reason", "no_hub").WithNext("corex hub list")
	}
	desks, err := desksOf(scope.hubDir)
	if err != nil {
		return nil, err
	}
	out := []DeskView{}
	for _, d := range desks {
		seat, err := e.seatOf(ctx, d)
		if err != nil {
			return nil, err
		}
		out = append(out, DeskView{DeskSeat: seat, Page: d.Page()})
	}
	return out, nil
}
