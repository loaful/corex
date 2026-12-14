package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
)

// sessionVars are the variables each harness sets afresh in its tool shells,
// naming the session that runs the command: an inherited value is
// overwritten. REX_BLOCK there is inherited, so it names whichever pane
// started the process that hosts the session: for a Claude Code background
// job the supervisor's first terminal, for a command run by a nested agent
// the outer agent's pane.
var sessionVars = []struct {
	name string
	kind core.Kind
}{
	{"CLAUDE_CODE_SESSION_ID", core.Claude},
	{"CODEX_THREAD_ID", core.Codex},
	{"PI_SESSION_ID", core.Pi},
	{"ANTIGRAVITY_CONVERSATION_ID", core.Agy},
}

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
// and is refused (callerUnder), so its env, drain, and send fail and never
// touch the incumbent's mailbox. Only a command no harness runs is located by
// REX_BLOCK, and even then REX_BLOCK is checked against this process's
// ancestry, consult fence, and live local leases so a worker, consultant, or
// unrelated process cannot impersonate another live agent by unsetting
// sessionVars.
func (e Env) Caller(ctx context.Context, getenv func(string) string) (Location, error) {
	type named struct {
		kind    core.Kind
		session string
	}
	var sessions []named
	for _, v := range sessionVars {
		if id := getenv(v.name); id != "" {
			sessions = append(sessions, named{v.kind, id})
		}
	}
	if len(sessions) == 0 {
		return e.callerFromBlock(getenv)
	}
	var found []agent
	for _, s := range sessions {
		rec, err := e.sessionRecord(ctx, s.kind, s.session)
		if err != nil {
			return Location{}, err
		}
		found = append(found, rec)
	}
	rec, session := found[0], sessions[0].session
	if len(found) > 1 {
		var err error
		if rec, err = e.nearest(found); err != nil {
			return Location{}, err
		}
		session = sessions[slices.IndexFunc(found, func(r agent) bool { return r.Handle == rec.Handle })].session
	}
	if err := e.callerUnder(rec, session); err != nil {
		return Location{}, err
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
	if fenced {
		if err := e.verifyConsultBlock(f, loc, ancestors); err != nil {
			return Location{}, err
		}
	}
	target, hasTarget, err := e.agentIn(loc)
	if err != nil {
		return Location{}, err
	}
	targetLive := hasTarget && target.Live()
	recs, err := e.agents()
	if err != nil {
		return Location{}, err
	}
	if anc, ok := localAgentAncestor(ancestors, recs, target, targetLive); ok {
		if !targetLive || target.Handle != anc.Handle {
			if targetLive {
				return Location{}, fault.New(fault.PermissionDenied, "%s: this command runs under %s (%s), so it cannot use REX_BLOCK %s (%s)", ErrRefused, anc.Handle, anc.BlockID, loc.Block, target.Handle).
					WithCause(ErrRefused).With("reason", "agent_mismatch").
					WithHint("run commands with your own harness session variable set or from your own agent's pane")
			}
			return Location{}, fault.New(fault.PermissionDenied, "%s: this command runs under %s (%s), so it cannot use REX_BLOCK %s", ErrRefused, anc.Handle, anc.BlockID, loc.Block).
				WithCause(ErrRefused).With("reason", "agent_mismatch").
				WithHint("run commands with your own harness session variable set or from your own agent's pane")
		}
		if err := callerUnderAncestors(target, target.Session(), ancestors); err != nil {
			return Location{}, err
		}
		return Location{Server: target.Server, Block: target.BlockID}, nil
	}
	if !targetLive {
		return loc, nil
	}
	if !localServer(target.Server) {
		if target.Server != "" && loc.Server != target.Server {
			return Location{}, fault.New(fault.PermissionDenied, "%s: REX_BLOCK %s belongs to %s on %s, not %q", ErrRefused, loc.Block, target.Handle, target.Server, loc.Server).
				WithCause(ErrRefused).With("reason", "server_mismatch").
				WithHint("set REX_SERVER to the remote Rex server or run from that agent's tool shell")
		}
		return Location{Server: target.Server, Block: target.BlockID}, nil
	}
	if target.pid() <= 0 {
		return Location{}, fault.New(fault.NoIdentity, "REX_BLOCK %s holds live agent %s with no recorded process incarnation, so it cannot be verified without a harness session variable", loc.Block, target.Handle).
			With("reason", "unverified_lease").
			WithHint("run commands from the agent's tool shell with its harness session variable set")
	}
	if err := callerUnderAncestors(target, target.Session(), ancestors); err != nil {
		return Location{}, err
	}
	return Location{Server: target.Server, Block: target.BlockID}, nil
}

// verifyConsultBlock ensures a process descending from a fenced consult only
// resolves REX_BLOCK when it names that consult's own open, bound pane and
// live consultant process.
func (e Env) verifyConsultBlock(f fenceEntry, loc Location, ancestors []proc) error {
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
	rec, ok, err := e.agentIn(Location{Server: r.Server, Block: r.Block})
	if err != nil {
		return err
	}
	if !ok || !rec.Live() || (r.Handle != "" && rec.Handle != r.Handle) {
		return consultFenceRefused("this command runs in consult %s's process (pid %d), whose bound block %s has no live consultant agent", f.Receipt, f.Process.PID, r.Block)
	}
	if !localServer(rec.Server) || rec.pid() <= 0 {
		return consultFenceRefused("this command runs in consult %s's process (pid %d), whose live agent %s cannot be verified on this host", f.Receipt, f.Process.PID, rec.Handle)
	}
	if err := callerUnderAncestors(rec, rec.Session(), ancestors); err != nil {
		return consultFenceRefused("this command runs in consult %s's process (pid %d), which does not run under consultant %s's live process (%v)", f.Receipt, f.Process.PID, rec.Handle, err)
	}
	return nil
}

// localAgentAncestor returns the nearest live local agent in recs whose
// recorded process incarnation appears in ancestors. If multiple live local
// agents share that same nearest ancestor PID and target is among them, target
// is returned so tie-breaking does not falsely reject a process running under
// target's own PID.
func localAgentAncestor(ancestors []proc, recs []agent, target agent, targetLive bool) (agent, bool) {
	for _, p := range ancestors {
		var first agent
		found := false
		for _, r := range recs {
			if r.Live() && localServer(r.Server) && r.pid() > 1 && r.pid() == p.PID && sameStart(r.lease.Incarnation) {
				if targetLive && r.Handle == target.Handle {
					return r, true
				}
				if !found {
					first, found = r, true
				}
			}
		}
		if found {
			return first, true
		}
	}
	return agent{}, false
}

// sessionRecord is the live record of a harness session a command's
// environment names.
func (e Env) sessionRecord(ctx context.Context, kind core.Kind, session string) (agent, error) {
	rec, hasRec, err := e.liveRecordOf(kind, session)
	if err != nil {
		return agent{}, err
	}
	if kind == core.Claude {
		job, isJob, err := e.claudeJob(session)
		if err != nil {
			return agent{}, err
		}
		switch {
		case isJob && hasRec:
			on, err := e.envOn(rec.Server)
			if err != nil {
				return agent{}, err
			}
			if shown, err := on.showsJob(ctx, rec.BlockID, rec, job); err != nil || !shown {
				return agent{}, fmt.Errorf("%w now (it was last in %s), so it has no AMQ identity until one does", ErrJobNotShown, rec.BlockID)
			}
		case isJob:
			return agent{}, fmt.Errorf("%w yet, so it has no AMQ identity; it gets one at its next prompt once a pane shows it", ErrJobNotShown)
		}
	}
	if !hasRec {
		return agent{}, fmt.Errorf("this %s session (%s) has no AMQ identity: its hooks have not adopted it, and no other agent's identity is its own", kind, session)
	}
	return rec, nil
}

// nearest is the record in recs of the agent nearest this process: the
// command runs in that agent's tool shell, and the others are agents it was
// started under.
func (e Env) nearest(recs []agent) (agent, error) {
	ancestors, err := e.ancestors()
	if err != nil {
		return agent{}, fmt.Errorf("tell which of several agents runs this command: %w", err)
	}
	for _, p := range ancestors {
		if i := slices.IndexFunc(recs, func(r agent) bool { return r.pid() == p.PID }); i >= 0 {
			return recs[i], nil
		}
	}
	handles := make([]string, len(recs))
	for i, r := range recs {
		handles[i] = string(r.Handle)
	}
	return agent{}, fmt.Errorf("this command's environment names the sessions of %v, and it descends from none of their agents", handles)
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
