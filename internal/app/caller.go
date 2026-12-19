package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"

	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// Caller is where the agent running a command is, from getenv, the command's
// environment. A command that runs in a harness's tool shell is that
// session's: it is where the session's live record is, and for a Claude Code
// background job only while that pane shows it. Every harness session the
// environment names must have one: a session no hook adopted (a `claude -p`
// another agent runs, an Antigravity subagent) or a job no pane shows has no
// identity, and is refused rather than given the outer agent's or REX_BLOCK's.
// When several adopted sessions are named (an agent another agent started),
// the command is the nearest one's. On this machine the command must run under
// that agent's process, the incarnation its lease records: a pane that resumed
// the conversation while another pane's agent holds it names the same session
// and is refused (callerUnderAncestors), so its env, drain, and send fail and
// never touch the incumbent's mailbox. A nested harness running below that
// local agent is also refused so an unadopted child cannot borrow its parent's
// session. Only a command no harness runs is located by
// REX_BLOCK, and even then REX_BLOCK is checked against this process's
// ancestry, consult fence, and live local leases so a worker, consultant, or
// unrelated process cannot impersonate another live agent by unsetting
// sessionVars.
func (e Env) Caller(ctx context.Context, getenv func(string) string) (Location, error) {
	if len(envSessions(getenv)) == 0 {
		return e.callerFromBlock(getenv)
	}
	recs, err := e.agents()
	if err != nil {
		return Location{}, err
	}
	res := matchEnvSessions(recs, getenv)
	if len(res.ambiguous) > 0 {
		a := res.ambiguous[0]
		return Location{}, fmt.Errorf("more than one live agent matches %s=%q", a.envVar, a.session)
	}
	for _, u := range res.unadopted {
		if isJob, err := e.isClaudeBackgroundJob(u.kind, u.session); err != nil {
			return Location{}, err
		} else if isJob {
			return Location{}, fmt.Errorf("%w yet, so it has no AMQ identity; it gets one at its next prompt once a pane shows it", ErrJobNotShown)
		}
		return Location{}, fmt.Errorf("this %s session (%s) has no AMQ identity: its hooks have not adopted it, and no other agent's identity is its own", u.kind, u.session)
	}
	for _, m := range res.matched {
		status, err := e.verifyClaudeJobShown(ctx, m.rec, m.session)
		if status == claudeJobNotShown {
			return Location{}, fmt.Errorf("%w now (it was last in %s), so it has no AMQ identity until one does", ErrJobNotShown, m.rec.BlockID)
		}
		if err != nil {
			return Location{}, err
		}
	}
	var (
		rec       agent
		session   string
		ancestors []proc
	)
	if len(res.matched) == 1 {
		rec, session = res.matched[0].rec, res.matched[0].session
		if rec.Live() && localServer(rec.Server) && rec.pid() > 0 {
			ancestors, err = e.ancestors()
			if err != nil {
				return Location{}, fmt.Errorf("tell whether this command runs under %s's agent: %w", rec.Handle, err)
			}
		}
	} else {
		ancestors, err = e.ancestors()
		if err != nil {
			return Location{}, fmt.Errorf("tell which of several agents runs this command: %w", err)
		}
		found := make([]agent, len(res.matched))
		for i, m := range res.matched {
			found[i] = m.rec
		}
		if rec, err = nearestInAncestors(found, ancestors); err != nil {
			return Location{}, err
		}
		session = res.matched[slices.IndexFunc(res.matched, func(m sessionMatch) bool { return m.rec.Handle == rec.Handle })].session
	}
	if err := callerUnderAncestors(rec, session, ancestors); err != nil {
		return Location{}, err
	}
	if rec.Live() && localServer(rec.Server) && rec.pid() > 0 {
		if p, kind, nested := nestedHarness(ancestors, rec); nested {
			return Location{}, fault.New(fault.PermissionDenied, "this command runs under a nested %s harness (pid %d) below %s, so it cannot use %s's session", kind, p.PID, rec.Handle, rec.Handle).
				WithCause(ErrRefused).With("reason", "nested_caller").
				WithHint("a nested agent has no identity of its own until a hook adopts it in a pane; its parent agent runs the command")
		}
	}
	return Location{Server: rec.Server, Block: rec.BlockID}, nil
}

// callerFromBlock resolves REX_BLOCK when no harness session variable is set,
// failing closed if process ancestry cannot be verified, if the process is
// fenced to a consult or descends from another live local agent, or if the
// target block holds a live local agent that this process does not descend from.
func (e Env) callerFromBlock(getenv func(string) string) (Location, error) {
	loc, err := here(getenv)
	if err != nil {
		return Location{}, err
	}
	ancestors, err := e.ancestors()
	if err != nil {
		return Location{}, fault.New(fault.NoIdentity, "cannot verify REX_BLOCK %s: process ancestry cannot be read (%v)", loc.Block, err).
			With("reason", "ancestry_unavailable").
			WithHint("run commands from an agent's tool shell with its session variable set, or from a Rex pane shell on this host")
	}
	if len(ancestors) >= maxAncestors {
		return Location{}, fault.New(fault.NoIdentity, "cannot verify REX_BLOCK %s: process ancestry is at least %d processes deep, too deep to verify caller identity", loc.Block, maxAncestors).
			With("reason", "ancestry_too_deep").
			WithHint("run commands from a shallower shell or with the harness session variable set")
	}
	f, fenced, err := e.fencedAncestor(ancestors)
	if err != nil {
		return Location{}, consultFenceRefused("%v", err)
	}
	leases, err := e.Store.Leases()
	if err != nil {
		return Location{}, err
	}
	if fenced {
		if err := e.verifyConsultBlock(f, loc, ancestors, leases); err != nil {
			return Location{}, err
		}
	}
	target, hasTarget := leaseIn(leases, loc)
	if anc, ok := localAgentAncestor(ancestors, leases, target, hasTarget); ok {
		if !hasTarget || target.Handle != anc.Handle {
			if hasTarget {
				return Location{}, fault.New(fault.PermissionDenied, "this command runs under %s (%s), so it cannot use REX_BLOCK %s (%s)", anc.Handle, anc.BlockID, loc.Block, target.Handle).
					WithCause(ErrRefused).With("reason", "agent_mismatch").
					WithHint("run commands with your own harness session variable set or from your own agent's pane")
			}
			return Location{}, fault.New(fault.PermissionDenied, "this command runs under %s (%s), so it cannot use REX_BLOCK %s", anc.Handle, anc.BlockID, loc.Block).
				WithCause(ErrRefused).With("reason", "agent_mismatch").
				WithHint("run commands with your own harness session variable set or from your own agent's pane")
		}
		rec, err := e.agentForLease(target)
		if err != nil {
			return Location{}, err
		}
		if p, _, nested := nestedHarness(ancestors, rec); nested {
			return Location{}, fault.New(fault.PermissionDenied, "this command runs under a nested %s harness (pid %d) below %s, so it cannot use %s's REX_BLOCK %s", p.Name, p.PID, rec.Handle, rec.Handle, loc.Block).
				WithCause(ErrRefused).With("reason", "nested_caller").
				WithHint("a nested agent has no identity of its own until a hook adopts it in a pane; its parent agent runs the command")
		}
		if err := callerUnderAncestors(rec, rec.Session(), ancestors); err != nil {
			return Location{}, err
		}
		return Location{Server: target.Server, Block: target.BlockID}, nil
	}
	if !hasTarget {
		return loc, nil
	}
	// Another machine's processes cannot be checked here, and REX_SERVER is
	// the caller's to set: a remote agent's identity comes from its harness
	// session variable, never from REX_BLOCK alone (as the Operator gate's
	// verifiedUnder refuses a remote lease).
	if !localServer(target.Server) {
		return Location{}, fault.New(fault.NoIdentity, "REX_BLOCK %s holds live agent %s on another machine's Rex (%s), which this machine cannot verify without a harness session variable", loc.Block, target.Handle, target.Server).
			With("reason", "unverified_lease").
			WithHint("run commands from the agent's tool shell with its harness session variable set")
	}
	if target.Incarnation.PID <= 0 {
		return Location{}, fault.New(fault.NoIdentity, "REX_BLOCK %s holds live agent %s with no recorded process incarnation, so it cannot be verified without a harness session variable", loc.Block, target.Handle).
			With("reason", "unverified_lease").
			WithHint("run commands from the agent's tool shell with its harness session variable set")
	}
	rec, err := e.agentForLease(target)
	if err != nil {
		return Location{}, err
	}
	if err := callerUnderAncestors(rec, rec.Session(), ancestors); err != nil {
		return Location{}, err
	}
	return Location{Server: target.Server, Block: target.BlockID}, nil
}

// verifyConsultBlock ensures a process descending from a fenced consult only
// resolves REX_BLOCK once adoption has completed: its receipt must be open,
// bound to this process, and name the consultant handle, and that handle must
// hold an adopted local lease in the consult's bound pane under ancestors.
func (e Env) verifyConsultBlock(f fenceEntry, loc Location, ancestors []proc, leases []store.Lease) error {
	r, found, err := e.Store.Consult(f.Receipt)
	if err != nil {
		return err
	}
	if !found || !r.Open() || !r.Bound() || r.Process != f.Process {
		return consultFenceRefused("this command runs in consult %s's process (pid %d), which has no active bound pane for REX_BLOCK %s", f.Receipt, f.Process.PID, loc.Block)
	}
	if loc.Block != r.Block || (loc.Server != "" && loc.Server != r.Server) {
		return consultFenceRefused("this command runs in consult %s's process (pid %d), which cannot use REX_BLOCK %s (its bound block is %s)", f.Receipt, f.Process.PID, loc.Block, r.Block)
	}
	if r.Handle == "" {
		return consultFenceRefused("this command runs in consult %s's process (pid %d), whose consultant has not been adopted in %s yet", f.Receipt, f.Process.PID, r.Block)
	}
	l, ok := leaseIn(leases, Location{Server: r.Server, Block: r.Block})
	if !ok || l.Handle != r.Handle || l.Adopting {
		return consultFenceRefused("this command runs in consult %s's process (pid %d), whose bound block %s has no adopted consultant %s", f.Receipt, f.Process.PID, r.Block, r.Handle)
	}
	if !localServer(l.Server) || l.Incarnation.PID <= 0 {
		return consultFenceRefused("this command runs in consult %s's process (pid %d), whose live agent %s cannot be verified on this host", f.Receipt, f.Process.PID, l.Handle)
	}
	rec, err := e.agentForLease(l)
	if err != nil {
		return err
	}
	if err := callerUnderAncestors(rec, rec.Session(), ancestors); err != nil {
		return consultFenceRefused("this command runs in consult %s's process (pid %d), which does not run under consultant %s's live process (%v)", f.Receipt, f.Process.PID, rec.Handle, err)
	}
	return nil
}

// leaseIn finds the active lease in loc's block (and server, if specified).
func leaseIn(leases []store.Lease, loc Location) (store.Lease, bool) {
	for _, l := range leases {
		if l.BlockID == loc.Block && (loc.Server == "" || l.Server == loc.Server) {
			return l, true
		}
	}
	return store.Lease{}, false
}

// agentForLease loads the identity for an active lease on demand.
func (e Env) agentForLease(l store.Lease) (agent, error) {
	id, ok, err := e.Store.IdentityOf(l.Handle)
	if err != nil {
		return agent{}, err
	}
	if !ok {
		return agent{}, fmt.Errorf("the lease of %s has no identity", l.Handle)
	}
	return newAgent(id, &l), nil
}

// localAgentAncestor returns the nearest live local lease in leases whose
// recorded process incarnation appears in ancestors. If multiple live local
// leases share that same nearest ancestor PID and target is among them, target
// is returned so tie-breaking does not falsely reject a process running under
// target's own PID.
func localAgentAncestor(ancestors []proc, leases []store.Lease, target store.Lease, hasTarget bool) (store.Lease, bool) {
	for _, p := range ancestors {
		var first store.Lease
		found := false
		for _, l := range leases {
			if localServer(l.Server) && l.Incarnation.PID > 1 && l.Incarnation.PID == p.PID && sameStart(l.Incarnation) {
				if hasTarget && l.Handle == target.Handle {
					return l, true
				}
				if !found {
					first, found = l, true
				}
			}
		}
		if found {
			return first, true
		}
	}
	return store.Lease{}, false
}

// ErrNotInRex: the caller's terminal is not a Rex block.
var ErrNotInRex = errors.New("not running in a Rex terminal (REX_BLOCK is unset)")

// Location is the Rex terminal the caller runs in.
type Location struct {
	Server string
	Block  string
}

// Here reads the caller's Rex location from the environment Rex sets.
func Here() (Location, error) { return here(os.Getenv) }

func here(getenv func(string) string) (Location, error) {
	l := Location{Server: getenv("REX_SERVER"), Block: getenv("REX_BLOCK")}
	if l.Block == "" {
		return Location{}, ErrNotInRex
	}
	return l, nil
}

// RexExports is the shell text that points rex at block and the session Rex
// places it in now, and that session: an inherited REX_BLOCK can name another
// pane, and an inherited REX_SESSION goes stale when the pane's window moves.
func (e Env) RexExports(ctx context.Context, block string) (exports, session string, err error) {
	if session, err = e.SessionOfBlock(ctx, block); err != nil {
		return "", "", err
	}
	return fmt.Sprintf("export REX_BLOCK=%s REX_SESSION=%s\n", shellQuote(block), shellQuote(session)), session, nil
}

// SessionOfBlock is the Rex session block is in now.
func (e Env) SessionOfBlock(ctx context.Context, block string) (string, error) {
	b, err := e.Rex.InspectBlock(ctx, block)
	if err != nil {
		return "", err
	}
	return b.SessionID, nil
}
