package app

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/loaful/corex/internal/fault"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
)

// Retiring is how a session's agent closes a peer whose work is done. A raw
// `rex block close` looks like a crash to collection, which parks the record
// for block_gone and mails the lead that the peer quit or crashed. A retire
// marks the record departed for store.DepartRetired first, telling nobody,
// and only then closes the block: the SessionEnd hook and collection that
// follow find a departed record and do nothing.

// Actions a retire reports.
const (
	RetireRetired         = "retired"
	RetireAlreadyDeparted = "already_departed"
)

// What a retire did with the agent's pane.
const (
	PaneClosed   = "closed"
	PaneGone     = "gone"      // Rex no longer had the block
	PaneLeftOpen = "left_open" // it shows something else now, or did not close
)

// retireRexFor bounds each Rex call a retire makes under the lifecycle lock,
// which every adoption and departure on the host waits for.
const retireRexFor = 2 * time.Second

// RetireRequest is what the caller asks.
type RetireRequest struct {
	Handle core.Handle
	// Force retires an agent that is working, waiting on a dialog, holds
	// unread mail, or reports no state.
	Force bool
	// DryRun runs every guard, the busy check included, and stops before
	// the departure: nothing is marked, retired, or closed.
	DryRun bool
}

// RetireResult is what was retired.
type RetireResult struct {
	Handle       core.Handle `json:"handle"`
	Block        string      `json:"block"`
	Action       string      `json:"action"`
	DepartReason string      `json:"depart_reason"`
	// Pane is PaneClosed, PaneGone, or PaneLeftOpen, with PaneNote saying
	// why it was left open; both are empty when nothing was retired.
	Pane     string `json:"pane,omitempty"`
	PaneNote string `json:"pane_note,omitempty"`
	// DryRun marks a preview: Action says what would happen.
	DryRun bool `json:"dry_run,omitempty"`
}

// retireLook is how often RetireAll looks again at a peer that is not at rest.
const retireLook = 2 * time.Second

// Retired is one peer's outcome of RetireAll.
type Retired struct {
	RetireResult
	Err error
}

// RetireAll retires each of handles as Retire does, waiting up to wait for
// those that are not at rest; it waits for none with force or dryRun, which
// answer at once. The rest do not wait for the one that works.
func (e Env) RetireAll(ctx context.Context, loc Location, handles []core.Handle, force, dryRun bool, wait time.Duration) []Retired {
	out := make([]Retired, len(handles))
	left := make([]int, len(handles))
	for i := range handles {
		left[i] = i
	}
	until := e.now().Add(wait)
	for {
		var busy []int
		for _, i := range left {
			res, err := e.Retire(ctx, loc, RetireRequest{Handle: handles[i], Force: force, DryRun: dryRun})
			out[i] = Retired{RetireResult: res, Err: err}
			if f, ok := fault.As(err); ok && f.Code == fault.Busy && !dryRun {
				busy = append(busy, i)
			}
		}
		if left = busy; len(left) == 0 || !e.now().Before(until) {
			return out
		}
		select {
		case <-ctx.Done():
			return out
		case <-time.After(retireLook):
		}
	}
}

// Retire retires r.Handle for the agent in loc: it marks the record departed
// for retired, retires its waker, clears its window notes, and closes its
// block on the record's server. It refuses a caller that is not an adopted
// agent, a target outside the caller's Rex session, the caller itself, and a
// personal agent or the Epic's lead as target; unless forced, also a target
// that is not at rest. A target already departed is a no-op
// (RetireAlreadyDeparted). It checks the block before anything changes
// (spec §4.6, R19): a block that shows something else is never closed; when
// the agent still runs elsewhere (it left the pane, its background job is
// not shown there) the retire is refused (binding_changed) and nothing
// changes; when its process exited, it departs and the pane is left open.
// When the block does not close, nothing changes either, and the error says
// to retire it again.
func (e Env) Retire(ctx context.Context, loc Location, r RetireRequest) (RetireResult, error) {
	res := RetireResult{Handle: r.Handle}
	if r.Handle == "" {
		return res, fmt.Errorf("%w: name the agent to retire", ErrUsage)
	}
	target, on, left, err := e.retireLocked(ctx, loc, r, &res)
	// A retire that departed its target now, or found it retired by an
	// earlier one whose finish failed, finishes that retirement: only a
	// departure for retired, as the record was read, never a preview's.
	if !r.DryRun && (res.Action == RetireRetired || res.Action == RetireAlreadyDeparted) {
		// The departure this retire made, or (already_departed) the one its
		// guards read: never whichever departure a later read finds.
		settle := left
		if res.Action == RetireAlreadyDeparted {
			settle = target
		}
		if settle.departReason() == store.DepartRetired {
			err = errors.Join(err, e.finishQuietly(ctx, []agent{settle}))
		}
	}
	// A retired peer whose pane is closed will not take its handle back: it
	// leaves the amq root. Its identity stays for its session's view until
	// the Epic closes. A pane left open keeps it: the agent still runs.
	if res.Action == RetireRetired && !res.DryRun && (res.Pane == PaneClosed || res.Pane == PaneGone) {
		if rep, rerr := e.retireRoster(ctx, []core.Handle{r.Handle}, nil); rerr != nil || len(rep.Kept) > 0 {
			fmt.Fprintf(Diagnostics, "retire %s from the roster: kept %v: %v\n", r.Handle, rep.Kept, rerr)
		}
	}
	if err != nil || (res.Pane != PaneClosed && res.Pane != PaneGone) {
		return res, err
	}
	// Unlocked: the block is gone, so no hook of the agent can adopt it again.
	// A tab it shared may now hold one agent, whose label it then follows.
	tabs := e
	tabs.Rex = on
	tabs.followTab(ctx, target.Server, target.SessionID, target.WindowID)
	return res, nil
}

// retireLocked does a retire's work under the lifecycle lock, filling in
// res: every guard reads the records as they are under it, so a resume,
// a move, a role change, or mail arriving before it was taken is seen. The
// agent's own hooks, its SessionEnd included, wait for the close and then
// find a departed record. It returns the target and the terminal of its
// server.
func (e Env) retireLocked(ctx context.Context, loc Location, r RetireRequest, res *RetireResult) (target agent, on Terminal, left agent, err error) {
	unlock, err := e.Store.LockLifecycle(ctx)
	if err != nil {
		return agent{}, nil, left, err
	}
	defer unlock()
	caller, ok, err := e.agentIn(loc)
	if err != nil {
		return agent{}, nil, left, err
	}
	if !ok || !caller.Adopted() {
		return agent{}, nil, left, errors.New("no AMQ identity for this pane, so nothing can retire an agent")
	}
	if !core.RoleCaps(caller.Role).RetiresPeers() {
		return agent{}, nil, left, refusal(fault.PermissionDenied, "refused", "%s is a %s agent, which retires nobody", caller.Handle, caller.Role)
	}
	target, err = e.retireTarget(caller, r.Handle)
	if err != nil {
		return agent{}, nil, left, err
	}
	res.Block = target.BlockID
	if !target.Live() {
		res.Action, res.DepartReason = RetireAlreadyDeparted, target.departReason()
		return target, nil, left, nil
	}
	if on, err = e.rexOf(target.Server); err != nil {
		return target, nil, left, err
	}
	if !r.Force {
		rctx, cancel := context.WithTimeout(ctx, retireRexFor)
		why, err := e.unrest(rctx, on, target)
		cancel()
		if err != nil {
			return target, on, left, err
		}
		if why != "" {
			return target, on, left, fault.New(fault.Busy, "%s is not at rest (%s); wait for it to finish", r.Handle, why).
				WithCause(ErrRefused).With("reason", "not_at_rest").
				WithHint("run it again once it is done; --force retires it anyway, only when the user says to retire it while it works").
				WithNext("corex agent retire " + string(r.Handle))
		}
	}
	// The binding before anything changes (spec §4.6, R19): a pane that
	// shows something else is never closed, and a refused or failed close
	// never detaches an agent that still runs.
	pane, note, alive, err := e.paneOfRetired(ctx, on, target)
	if err != nil {
		return target, on, left, refusal(fault.PermissionDenied, "refused", "what %s's pane shows could not be read (%v), so nothing changed; retire it again", r.Handle, err)
	}
	if pane == PaneLeftOpen && alive {
		return target, on, left, fault.New(fault.Conflict, "%s still runs, but its pane %s shows something else (%s), so nothing changed: end it where it runs, or let it finish, then retire it again", r.Handle, target.BlockID, note).
			WithCause(ErrRefused).With("reason", "binding_changed")
	}
	if r.DryRun {
		res.Action, res.DryRun = RetireRetired, true
		return target, on, left, nil
	}
	if pane == "" {
		cctx, cancel := context.WithTimeout(ctx, retireRexFor)
		err = on.CloseBlock(cctx, target.BlockID)
		cancel()
		switch {
		case errors.Is(err, rex.ErrNotFound):
			pane = PaneGone
		case err != nil:
			return target, on, left, refusal(fault.PermissionDenied, "refused", "%s's pane did not close (%v), so it was not retired and still runs; retire it again", r.Handle, err)
		default:
			pane = PaneClosed
		}
	}
	// Its block is gone, or shows something else after its process exited:
	// the agent no longer runs, and departs as retired.
	if left, err = e.departQuietly(target, store.DepartRetired); err != nil {
		return target, on, left, fmt.Errorf("retire %s: %w", r.Handle, err)
	}
	res.Action, res.DepartReason, res.Pane, res.PaneNote = RetireRetired, store.DepartRetired, pane, note
	return target, on, left, nil
}

// paneOfRetired says what to do with rec's block, read on its server: ""
// when it still shows rec's agent, to be closed; PaneGone when Rex no longer
// has it; PaneLeftOpen, with why, when it shows something else. alive says
// the agent still runs elsewhere (its conversation moved to the background,
// its background job is not shown there), which retire never detaches.
func (e Env) paneOfRetired(ctx context.Context, on Terminal, rec agent) (pane, note string, alive bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, retireRexFor)
	defer cancel()
	probe := e
	probe.Rex = on
	b, err := probe.observeBinding(ctx, rec)
	if err != nil {
		return "", "", false, err
	}
	isJob := false
	if localServer(rec.Server) {
		if _, isJob, err = e.jobStatus(rec); err != nil {
			return "", "", false, err
		}
	}
	switch {
	case b.BlockGone:
		return PaneGone, "", false, nil
	case b.LeftPane:
		return PaneLeftOpen, "its conversation moved to the background; the pane shows something else", true, nil
	case b.AgentGone && b.ForegroundPID != 0:
		return PaneLeftOpen, "its process exited; another program holds the pane", false, nil
	case isJob && !b.JobShown:
		return PaneLeftOpen, "the pane no longer shows its background session", true, nil
	}
	return "", "", false, nil
}

// retireTarget is the record caller may retire as h, refused per Retire. A
// departed one is returned for the no-op.
func (e Env) retireTarget(caller agent, h core.Handle) (agent, error) {
	if h == caller.Handle {
		return agent{}, refusal(fault.PermissionDenied, "refused", "an agent does not retire itself; end your turn, and whoever briefed you retires you")
	}
	target, ok, err := e.recordByHandle(h)
	if err != nil {
		return agent{}, err
	}
	if !ok || !placed(caller) || !together(target, caller) {
		return agent{}, refusal(fault.NotFound, "not_in_session", "no agent %s in your Rex session (`corex agent list --all` lists them)", h).With("kind", "agent")
	}
	if !core.RoleCaps(target.Role).Retirable {
		return agent{}, refusal(fault.PermissionDenied, "refused", "%s is the session's %s agent, which retire does not close", h, target.Role)
	}
	if lead, err := e.sessionLead(target); err != nil {
		return agent{}, err
	} else if lead {
		return agent{}, refusal(fault.PermissionDenied, "refused", "%s leads its Epic, which retire does not close", h)
	}
	return target, nil
}

// recordByHandle is h's record; ok is false when there is none.
func (e Env) recordByHandle(h core.Handle) (agent, bool, error) {
	recs, err := e.agents()
	if err != nil {
		return agent{}, false, err
	}
	for _, r := range recs {
		if r.Handle == h {
			return r, true, nil
		}
	}
	return agent{}, false, nil
}
