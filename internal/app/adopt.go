package app

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fsutil"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
)

// Adoption is the result of adopting the agent in a block.
type Adoption struct {
	Agent      agent
	Unread     int
	unreadMail []admitted
	// Decision is what happened to the waker; zero for in-process kinds,
	// which have none.
	Decision amq.WakeDecision
	// Known is set when this agent session already held the handle: it was
	// told the handle when it first took it, so it needs no identity notice.
	Known bool
	// Mates are the live agents in the same Rex session.
	Mates []core.Peer
	// Role is what the pane label said the agent is for; Window and
	// Session are where its block is. The role and the session's crew choose
	// its briefing.
	Role, Window, Session string
	// LabelErr is set when the handle could not be shown as the block
	// label. The handle works regardless; callers report it.
	LabelErr error
}

// Adopt gives the agent running in loc a handle, a mailbox, and a live
// waker, and records the binding. The handle follows the agent session (see
// resolveIdentity): a session resumed in a new pane gets its handle back, and
// adopting an agent already adopted keeps everything as is. A session another
// pane's live agent runs is refused with a *DuplicateSessionError, before
// anything changes.
//
// It runs in three phases so that the lifecycle lock, which every hook on the
// host waits for, holds local file I/O only: Probe asks Rex (and reads the
// process table) with no lock; Commit decides and writes the records under
// the lock; Reconcile makes the mailbox, the waker, the labels, and the
// notes follow, with no lock. Commit marks the lease adopting, so a hook cut
// short in Reconcile leaves the next hook to finish it. A probe the records
// moved away from while it ran (errStaleProbe) is taken again.
func (e Env) Adopt(ctx context.Context, loc Location, kind core.Kind, in HookInput) (Adoption, error) {
	for attempt := 1; ; attempt++ {
		p, err := e.probeAdoption(ctx, loc, kind, in)
		if err != nil {
			return Adoption{}, err
		}
		c, err := e.commitAdoption(ctx, p, kind, in)
		if err != nil {
			for _, r := range c.reaped {
				e.settleDeparture(ctx, r)
			}
		} else {
			var a Adoption
			if a, err = e.reconcileAdoption(ctx, p, c); err == nil {
				return a, nil
			}
		}
		if !errors.Is(err, errStaleProbe) || attempt >= adoptProbes {
			return Adoption{}, err
		}
	}
}

// adoptProbes bounds how often an adoption probes Rex again because the
// records changed under it.
const adoptProbes = 3

// errStaleProbe is a Commit that found the records no longer those its
// probe judged: another adoption or departure of the same handle ran in
// between.
var errStaleProbe = errors.New("the records changed while this adoption asked Rex; probe again")

// errSuperseded is a Reconcile whose binding another adoption or a
// departure replaced before it finished: it neither labels the pane nor
// reports the agent adopted.
var errSuperseded = errors.New("another adoption or a departure replaced this adoption's binding before it finished")

// samePlacement reports whether now is still the record probed was, as
// placed: the same binding (sameBinding), in the same Rex session and window,
// behind the same fence. A session reconciliation (followMoves) that moved
// the record since makes a probe of it stale, so Commit never writes back a
// placement older than one Rex reported later.
func samePlacement(now, probed agent) bool {
	return now.Handle == probed.Handle &&
		sameBinding(now, probed) &&
		now.Place == probed.Place &&
		now.Fence.Equal(probed.Fence) &&
		now.lease.ServerInstance == probed.lease.ServerInstance
}

// liveIn is the agent live in block of server among recs (I3: at most one).
func liveIn(recs []agent, server, block string) (agent, bool) {
	for _, r := range recs {
		if r.Live() && r.Server == server && r.BlockID == block {
			return r, true
		}
	}
	return agent{}, false
}

// piInProcessSubagent reports whether an incoming Pi hook is from an
// in-process subagent (e.g. createAgentSession) sharing the live pane
// incumbent's process rather than the pane's own session or interactive switch.
func (e Env) piInProcessSubagent(event string, loc Location, in HookInput) bool {
	rec, ok, err := e.agentIn(loc)
	if err != nil || !ok || !rec.Live() || rec.Kind != core.Pi || rec.lease == nil {
		return false
	}
	if !e.sameProcess(rec, in) {
		return false
	}
	if !isPiInProcessSubagent(rec, rec.lease.Incarnation, in) {
		return false
	}
	if event == EventSessionStart || event == EventSessionEnd {
		fmt.Fprintf(Diagnostics, "ignored in-process Pi subagent %s under live %s session %s (%s)\n", in.SessionID, rec.Handle, rec.Session(), event)
	}
	return true
}

// isPiInProcessSubagent guards a live same-PID Pi incumbent against in-process
// subagents whose hooks arrive without has_ui=false:
//   - source == "startup" with a different session_id in the same Pi process; or
//   - parent_session matching the incumbent's transcript_path, unless the event
//     is an explicit interactive /fork or /resume carrying matching
//     previous_session_file.
func isPiInProcessSubagent(occ agent, inc store.Incarnation, in HookInput) bool {
	if !occ.Live() || occ.Kind != core.Pi || occ.lease == nil || !occ.lease.Incarnation.Same(inc) {
		return false
	}
	if in.SessionID == "" || occ.Session() == "" || in.SessionID == occ.Session() {
		return false
	}
	if in.Source == "startup" {
		return true
	}
	if in.ParentSession != "" && sameTranscriptPath(in.ParentSession, occ.lease.TranscriptPath) {
		if (in.Source == "fork" || in.Source == "resume") && in.PreviousSessionFile != "" && sameTranscriptPath(in.PreviousSessionFile, occ.lease.TranscriptPath) {
			return false
		}
		return true
	}
	return false
}

func sameTranscriptPath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	ra, errA := fsutil.ResolvePath(a)
	rb, errB := fsutil.ResolvePath(b)
	return errA == nil && errB == nil && ra == rb
}

// adoptionProbe is what Rex and the process table said about the agent in
// loc, gathered with no lock held.
type adoptionProbe struct {
	loc    Location
	srv    rex.Server
	server string
	// occupant is the agent live in the block before Rex was asked; nil
	// when none was.
	occupant *agent
	agentPID int
	inc      store.Incarnation
	cwd      string
	blk      rex.Block
	// holder judges the lease the conversation's handle had when probed, held
	// by another process; nil when it was not.
	holder *holderVerdict
	// ghosts are other live leases in blk.SessionID, contesting admission by
	// their standing, that Probe proved dead or found moved to another
	// session (a window the operator moved out): under LockLifecycle each is
	// released, or its move recorded, only if that lets admission succeed or
	// changes its outcome.
	ghosts          []holderVerdict
	probedSession   string
	probedStandings core.Standings
	// projectHolder judges the other agent that held this agent's project when
	// probed; nil when none did (sitDown).
	projectHolder *holderVerdict
	// layout places every block of blk.SessionID in its window, as Rex
	// listed the session when admission was contested; nil when it was not,
	// or Rex could not list it. A refusal reads it to tell whether a blocker
	// is alone in its window.
	layout map[string]string
	// jobShown is, for a background job, whether loc's block shows it, as
	// judged with the record of jobOf ("" for none).
	jobShown bool
	jobOf    core.Handle
}

// holderVerdict is holderGone's answer about one lease.
type holderVerdict struct {
	holder agent // the record judged, its lease and placement as probed
	reason string
	gone   bool
	// to is where Rex shows the holder's block now, a window of another
	// session than its record's; nil when it was not moved. A moved agent
	// keeps its lease, handle, and mail: it is not departing.
	to *rex.Block
}

// whoamiBy is adoption's first question to Rex, answered by ctx's deadline
// even when rex's client lingers past it (a child holding its output open):
// unanswered by then, Rex is, as far as this agent can tell, not answering,
// and the hook keeps the time to tell a SessionStart so
// (PrerequisiteNotice).
func whoamiBy(ctx context.Context, t Terminal) (rex.Server, error) {
	type answer struct {
		srv rex.Server
		err error
	}
	done := make(chan answer, 1)
	go func() {
		srv, err := t.Whoami(ctx)
		done <- answer{srv, err}
	}()
	var a answer
	select {
	case a = <-done:
	case <-ctx.Done():
		select {
		case a = <-done:
		default:
			a.err = ctx.Err()
		}
	}
	if a.err != nil && ctx.Err() != nil {
		a.err = fmt.Errorf("%w: rex whoami did not answer in time: %w", rex.ErrUnreachable, a.err)
	}
	return a.srv, a.err
}

// probeAdoption asks Rex where the agent of loc runs and what holds its
// conversation, without the lifecycle lock: each question can take seconds
// on a loaded server.
func (e Env) probeAdoption(ctx context.Context, loc Location, kind core.Kind, in HookInput) (adoptionProbe, error) {
	p := adoptionProbe{loc: loc}
	srv, err := whoamiBy(ctx, e.Rex)
	if err != nil {
		return p, err
	}
	p.srv, p.server = srv, serverOf(srv, loc)
	// The records as they are before Rex is asked about the block: Commit
	// reads them again under the lock, and what changed in between (the
	// block taken by another agent, the conversation's lease moved) makes
	// this probe stale.
	recs, err := e.agents()
	if err != nil {
		return p, err
	}
	if r, ok := liveIn(recs, p.server, loc.Block); ok {
		p.occupant = &r
	}
	// The agent is the block's foreground process, and this hook runs in it.
	// Both are checked, since the block and the pid a hook names are the
	// caller's to write: the hook's own ancestry says which agent it is, and
	// Rex says which agent the block shows. So a `claude -p` that a command
	// in the pane runs is not the pane's agent, a shared Codex daemon is not
	// the agent of the pane it inherited, and an agent elsewhere cannot take
	// this pane's handle and mail by naming it (resolveIdentity matches the
	// pane's agent by process). A background job is no pane's foreground: a
	// terminal client is, and its title placed the job (jobLocation). The
	// same answer gives the directory it works in, for admission and a later
	// resume.
	fg, fgOK, fgErr := e.Rex.Foreground(ctx, loc.Block)
	agentPID := in.AgentPID
	if agentPID <= 0 || !in.Job {
		if fgErr != nil {
			return p, fgErr
		}
		if !fgOK {
			return p, fmt.Errorf("block %s reports no foreground process", loc.Block)
		}
	}
	if agentPID > 0 {
		if err := e.hookRunsUnder(kind, agentPID); err != nil {
			return p, fmt.Errorf("the hook names pid %d as its agent: %w", agentPID, err)
		}
		if !in.Job && !holdsForeground(kind, p.server, fg.PID, agentPID) {
			return p, fmt.Errorf("the hook's agent (pid %d) is not the foreground of block %s (pid %d), so it is not that pane's agent", agentPID, loc.Block, fg.PID)
		}
	} else if agentPID = fg.PID; localServer(p.server) {
		if err := e.hookRunsUnder(kind, agentPID); err != nil {
			return p, fmt.Errorf("block %s: its foreground (pid %d) is not this hook's agent: %w", loc.Block, agentPID, err)
		}
	}
	if fgErr == nil && fgOK {
		p.cwd = fg.Cwd
	}
	if p.blk, err = e.Rex.InspectBlock(ctx, loc.Block); err != nil {
		return p, err
	}
	if err := e.awaitEpicPolicy(ctx, p.blk.SessionID); err != nil {
		return p, err
	}
	p.agentPID = agentPID
	p.inc = incarnation(p.server, agentPID)
	if kind == core.Pi && p.occupant != nil && isPiInProcessSubagent(*p.occupant, p.inc, in) {
		return p, fmt.Errorf("%w (Pi session %s shares pid %d with live %s session %s)", ErrStartedInPane, in.SessionID, p.inc.PID, p.occupant.Handle, p.occupant.Session())
	}
	own, hasOwn := resolveIdentity(recs, p.server, loc.Block, p.inc, kind, e.lineage(recs, kind, in))
	if hasOwn && heldElsewhere(own, p.server, loc.Block, p.inc) {
		reason, gone := e.holderGone(ctx, own)
		p.holder = &holderVerdict{holder: own, reason: reason, gone: gone}
	}
	_, isConsult, cerr := e.consultOfAdoption(in.Consult, p.server, p.blk, kind)
	if cerr == nil && p.blk.SessionID != "" && needsAdmission(own, hasOwn, p.server, p.blk, isConsult) {
		probeCwd := p.cwd
		if probeCwd == "" && hasOwn {
			probeCwd = own.Cwd
		}
		probeRole := adoptRole(own, hasOwn, p.blk)
		if isConsult {
			probeRole = core.ConsultantRole
		}
		var self core.Handle
		if hasOwn {
			self = own.Handle
		}
		if f, _, ferr := e.sessionFacts(core.SessionKey{Server: p.server, SessionID: p.blk.SessionID}, recs, self); ferr == nil {
			if _, inHub, herr := e.hubOf(p.server, probeCwd); herr == nil {
				need := contestedStandings(f, probeRole, in.SummonToken != "", in.Delegated, inHub, isConsult)
				p.probedSession, p.probedStandings = p.blk.SessionID, need
				if need != 0 {
					for _, r := range recs {
						if !r.Live() || r.sessionKey() != (core.SessionKey{Server: p.server, SessionID: p.blk.SessionID}) || (hasOwn && r.Handle == own.Handle) {
							continue
						}
						if !need.Has(core.RoleCaps(r.Role).Standing) {
							continue
						}
						if reason, gone := e.ghostReason(ctx, r); gone {
							p.ghosts = append(p.ghosts, holderVerdict{holder: r, reason: reason, gone: true})
						} else if to, moved := e.movedOut(ctx, r); moved {
							p.ghosts = append(p.ghosts, holderVerdict{holder: r, to: &to})
						}
					}
					if blocks, err := e.Rex.ListBlocks(ctx, p.blk.SessionID); err == nil {
						p.layout = make(map[string]string, len(blocks))
						for _, b := range blocks {
							p.layout[b.ID] = b.WindowID
						}
					}
					// A move counts only while this server's session, listed
					// after the block was inspected, no longer holds the block:
					// a window moved back, or a session Rex could not list,
					// proves no move.
					p.ghosts = slices.DeleteFunc(p.ghosts, func(g holderVerdict) bool {
						if g.to == nil || g.holder.Server != "" && g.holder.Server != p.server {
							return false
						}
						_, here := p.layout[g.holder.BlockID]
						return p.layout == nil || here
					})
				}
			}
		}
	}
	project := own.Project
	if !hasOwn {
		// The Hub and the project admission will find, or none: Commit takes a
		// holder this probe did not judge for a live one.
		if key, inHub, err := e.hubOf(p.server, p.cwd); err == nil && inHub {
			project, _, _ = projectIn(key.Dir(), p.cwd)
		}
	}
	p.projectHolder = e.probeProjectHolder(ctx, recs, project, own.Handle)
	// A background job is adopted only into a pane that shows it: a hook on
	// every tool call trusts the block of the job's record, and that record
	// may be stale or an older adapter's.
	if in.Job {
		if fgErr != nil {
			return p, fgErr
		}
		job, _, err := e.claudeJob(in.SessionID)
		if err != nil {
			return p, err
		}
		if p.jobShown, err = e.showsJobWith(ctx, loc.Block, fg, fgErr == nil && fgOK, own, job); err != nil {
			return p, err
		}
		p.jobOf = own.Handle
	}
	return p, nil
}

// awaitEpicPolicy waits, when session has no policy, until no Epic is being
// opened: its agents start as Rex creates its session, and one adopted
// before the Epic's policy, crew, and grant are recorded would be briefed
// without them and never lead (newEpicSession).
func (e Env) awaitEpicPolicy(ctx context.Context, session string) error {
	if session == "" {
		return nil
	}
	if _, ok, err := e.Store.SessionPolicy(session); err != nil || ok {
		return err
	}
	return e.Store.AwaitEpicOpenings(ctx)
}

// adoptionCommit is what Commit recorded, for Reconcile to make follow.
type adoptionCommit struct {
	rec     agent
	own     agent
	recs    []agent // the records Commit decided on, before its writes
	arrived bool
	known   bool
	// leftOwn: the agent moved here from a session it is no longer in.
	leftOwn bool
	// reaped are provably dead leases released on the way: those in
	// blk.SessionID before admission, so they cannot poison sessionFacts, and
	// the one that held this agent's project.
	reaped []agent
	// replaced are the agents this one replaced in its block, departed.
	replaced []agent
}

// commitAdoption decides the adoption and writes it, under the lifecycle
// lock, reading and writing local files only. The probe's verdicts count
// only for the records they were made about: a takeover verdict about
// another lease than the one held now, or a job judged with another record,
// is errStaleProbe.
func (e Env) commitAdoption(ctx context.Context, p adoptionProbe, kind core.Kind, in HookInput) (adoptionCommit, error) {
	var c adoptionCommit
	unlock, err := e.Store.LockLifecycle(ctx)
	if err != nil {
		return c, err
	}
	defer unlock()
	loc, blk, server, inc := p.loc, p.blk, p.server, p.inc
	recs, err := e.agents()
	if err != nil {
		return c, err
	}
	// The block's agent changed since the probe began: what the probe saw
	// of the block's foreground may be that agent's, not this hook's.
	occupant, hasOccupant := liveIn(recs, server, loc.Block)
	if hasOccupant != (p.occupant != nil) || hasOccupant && !samePlacement(occupant, *p.occupant) {
		return c, errStaleProbe
	}
	if kind == core.Pi && hasOccupant && isPiInProcessSubagent(occupant, inc, in) {
		return c, fmt.Errorf("%w (Pi session %s shares pid %d with live %s session %s)", ErrStartedInPane, in.SessionID, inc.PID, occupant.Handle, occupant.Session())
	}
	own, hasOwn := resolveIdentity(recs, server, loc.Block, inc, kind, e.lineage(recs, kind, in))
	// Who speaks for the conversation is settled before anything changes: a
	// refused pane parks no agent, names no handle, and makes no mailbox.
	takeover := false
	if hasOwn && heldElsewhere(own, server, loc.Block, inc) {
		if p.holder == nil || !samePlacement(own, p.holder.holder) {
			return c, errStaleProbe
		}
		if !p.holder.gone {
			return c, duplicateOf(in.SessionID, own)
		}
		takeover = true
	}
	if in.Job {
		if p.jobOf != own.Handle {
			return c, errStaleProbe
		}
		if !p.jobShown {
			return c, fmt.Errorf("%w: block %s shows something else", ErrJobNotShown, loc.Block)
		}
	}
	// The lease follows the agent to this block: a background job shown in
	// another pane than its lease's (jobLocation), or a takeover from a
	// process gone from another pane. It keeps its handle and is not
	// departing anywhere.
	moved := hasOwn && own.Live() && own.BlockID != loc.Block
	handle, launch := own.Handle, ""
	if !hasOwn {
		// A launcher's reservation names it, when it still holds; otherwise
		// it is named afresh.
		taken, err := e.takenHandles(recs, in.Reservation)
		if err != nil {
			return c, err
		}
		reserved, ok, err := e.reservedHandle(in.Reservation, kind, taken)
		if err != nil {
			return c, err
		}
		if handle = reserved; !ok {
			handle = core.NameHandle(kind, taken)
		} else {
			launch = store.LaunchID(in.Reservation)
		}
	}
	// Where it runs, for admission and a later resume; and who summoned it,
	// for admission and the guards.
	cwd := p.cwd
	if cwd == "" && hasOwn {
		cwd = own.Cwd
	}
	sm, summoned, err := e.Store.Summon(in.SummonToken)
	if err != nil {
		fmt.Fprintf(Diagnostics, "read the summon of %s: %v\n", in.SummonToken, err)
		summoned = false
	}
	// Admission (C25) before anything changes: a refused agent parks no live
	// agent, and gets no mailbox, identity, or lease.
	role := adoptRole(own, hasOwn, blk)
	// An agent that stays in its session keeps its admission, unless the role
	// it takes now is not the one it was admitted with (a launcher label that
	// names a role for an agent that had none): that is admitted again, and a
	// refusal leaves its identity and lease as they were.
	stays := hasOwn && own.Live() && own.sessionKey() == (core.SessionKey{Server: server, SessionID: blk.SessionID})
	admits := !stays || role != own.Role
	hubKey := core.HubKey("")
	// A consult's process is admitted from its launch receipt alone, as its
	// consultant, whatever its label says; the evidence is its ancestry.
	consult, isConsult, err := e.consultOfAdoption(in.Consult, server, blk, kind)
	switch {
	case errors.Is(err, ErrConsultForged):
		return c, &HubRefusal{Reason: core.ReasonSessionPure, Notice: core.HubRefusalNotice}
	case err != nil:
		return c, err
	case isConsult:
		role, admits = core.ConsultantRole, !stays || own.Role != core.ConsultantRole
		if consult.Handle != "" && consult.Handle != handle {
			return c, &HubRefusal{Reason: core.ReasonSessionPure, Notice: core.HubRefusalNotice}
		}
	}
	now := e.Now().UTC()
	if admits {
		role, hubKey, c.reaped, err = e.admitWithGhostReap(recs, p, server, blk.SessionID, handle, own, hasOwn, role, cwd, summoned || in.SummonToken != "", in.Delegated, isConsult, now)
		if err != nil {
			return c, err
		}
	}
	// Any other live record of this block is an agent this one replaced, or
	// the session this process switched away from: it keeps its handle as a
	// reservation for a resume. Reconcile retires its waker and tells its
	// session.
	for _, r := range recs {
		if r.BlockID == loc.Block && r.Server == server && r.Live() && r.Handle != handle {
			left, err := e.releaseLease(r, store.Departure{Reason: store.DepartReplaced, At: now, Unfinished: true})
			if err != nil {
				return c, fmt.Errorf("release %s, replaced in this block: %w", r.Handle, err)
			}
			c.replaced = append(c.replaced, left)
		}
	}
	shownAt := agent{Place: store.Place{Server: server, SessionID: blk.SessionID}}
	c.leftOwn = moved && !together(own, shownAt)
	if !hasOwn {
		e.seedSentCursor(handle)
	}
	// What this adoption means. The live agent of this block coming back is a
	// repeated start hook or a compaction: nothing changes, unless the adoption
	// that leased it never finished. Then the agent was not told, and nor was
	// its window. One that departed was announced as gone, so taking its handle
	// back is news again. A handle never placed (its adoption died before its
	// lease) was never told either.
	again := hasOwn && own.Live() && own.BlockID == loc.Block
	unfinished := hasOwn && !own.Adopted() && own.departure() == nil
	c.arrived = !again || unfinished
	if moved {
		c.arrived = !together(own, shownAt) || unfinished // a move within the session is no news
	}
	c.known = hasOwn && in.SessionID != "" && own.Session() == in.SessionID && !unfinished
	// A resumed agent keeps who it is: its task and role, in any pane, and
	// the sessions and placements it ran as. One without a role takes the one
	// its launcher wrote in the label; a label the adapter wrote is an earlier
	// agent's and gives it nothing. A new agent takes the role the pane is
	// labelled with, whoever wrote it, so a pane keeps its purpose across
	// agents.
	id := store.Identity{Handle: handle, Kind: kind, FirstAdoptedAt: now}
	if hasOwn {
		id = own.Identity
		id.FirstAdoptedAt = own.InitialAdoptedAt()
	} else {
		id.Task, id.Launch = core.InitialTask(blk.Label), launch
		if launch != "" {
			id.LaunchedIn = store.Place{Server: server, SessionID: blk.SessionID, WindowID: blk.WindowID, BlockID: loc.Block}
		}
	}
	id.Role = role
	if !hasOwn && core.IsPersonal(role) {
		// Once, here: a handle made without a project never gets one.
		if id.Project, _, err = projectIn(hubKey.Dir(), cwd); err != nil {
			return c, fmt.Errorf("tell which project's folder %s is: %w", cwd, err)
		}
	}
	id = id.WithSession(in.SessionID)
	lease := store.Lease{
		Handle:         handle,
		Place:          store.Place{Server: server, SessionID: blk.SessionID, WindowID: blk.WindowID, BlockID: loc.Block},
		ServerInstance: p.srv.InstanceID,
		Incarnation:    inc,
		AcquiredAt:     now,
		// Unfinished until the waker and label follow: a move within the tab,
		// or a new process that takes over the lease of one that ended in
		// this block, tells no one but is a transition all the same.
		Adopting: !again || unfinished || own.pid() != p.agentPID,
	}
	if again && own.pid() == p.agentPID {
		lease.AcquiredAt = own.adoptedAt()
	}
	if kind == core.Pi {
		// Pi's sessions live where its flags and settings put them; its
		// extension reports the file (agentTail). A payload without one keeps
		// the path of the same session.
		if tp, err := in.transcript(); err == nil && tp != "" {
			lease.TranscriptPath = tp
		} else if again && own.lease != nil && own.Session() == in.SessionID {
			lease.TranscriptPath = own.lease.TranscriptPath
		}
	}
	if cwd != "" {
		id.Cwd = cwd
	}
	// What the adapter launched it on; an agent started by hand, or a
	// repeated hook of one launched before this version, keeps its own.
	if in.Launch != nil {
		id.Launched, id.Model, id.Effort = true, in.Launch.Model, in.Launch.Effort
	}
	if id.Delegated, err = e.adoptDelegated(id.Role, blk.SessionID, in, hasOwn && own.Delegated); err != nil {
		return c, err
	}
	if summoned && !again {
		id.Parent, id.Depth, id.SummonedFor = sm.Parent, sm.Depth, sm.For
	}
	// A personal agent makes its session a Hub's before it is published, so
	// no admission ever sees it in a session of no policy.
	if core.IsPersonal(id.Role) && admits {
		if err := e.ensureHubPolicy(blk.SessionID, server, hubKey, handle); err != nil {
			return c, err
		}
	}
	// A project is held in a session of its own Hub, whose rings reach it there.
	if key, err := e.hubOfSession(blk.SessionID); err != nil {
		return c, err
	} else if core.IsPersonal(role) && !id.Project.IsZero() && key.Dir() == id.Project.Hub {
		holds, left, err := e.sitDown(id.Project, lease, p.projectHolder, now)
		if err != nil {
			return c, err
		}
		if left != nil {
			c.reaped = append(c.reaped, *left)
		}
		lease.HoldsProject = holds
	}
	id.Role = e.standingRole(id.Role, id.Project, lease.HoldsProject)
	id.Task = core.CleanTask(id.Task, core.TaskHead{Project: id.Project.Name, Role: id.Role, Handle: id.Handle})
	// Register the local agent process in the per-UID fence before committing
	// the identity/lease so a fence write failure leaves no half-committed
	// lease behind and can be retried cleanly. If the subsequent store commit
	// fails, roll back the fence change.
	registered, regInc, err := e.registerAgentFence(id, lease)
	if err != nil {
		return c, fmt.Errorf("record %s in the agent fence registry: %w", handle, err)
	}
	if registered {
		lease.Incarnation = regInc
	}
	sameLocalOwn := hasOwn && own.Live() && own.lease != nil &&
		localServer(own.lease.Server) && own.lease.Server == lease.Server &&
		own.lease.Incarnation.PID == lease.Incarnation.PID &&
		own.lease.Incarnation.StartTime == lease.Incarnation.StartTime
	registeredLease := lease
	rollbackFence := func() {
		if !registered {
			return
		}
		if sameLocalOwn {
			if _, _, rerr := e.registerAgentFence(own.Identity, *own.lease); rerr != nil {
				fmt.Fprintf(Diagnostics, "restore agent fence for %s after commit failure: %v\n", own.Handle, rerr)
			}
			return
		}
		if rerr := e.unregisterAgentFence(registeredLease); rerr != nil {
			fmt.Fprintf(Diagnostics, "rollback agent fence for %s after commit failure: %v\n", handle, rerr)
		}
	}
	// Leased before the waker starts: whatever happens next, departure and
	// collection find this lease and retire the handle's waker, which amq
	// identifies by the handle its saved target names, and a later hook
	// finishes the adoption.
	if err := e.Store.PutIdentity(id); err != nil {
		rollbackFence()
		return c, err
	}
	acquired, err := e.Store.AcquireLease(lease, now)
	if err != nil {
		rollbackFence()
		return c, err
	}
	lease = acquired
	if hasOwn && own.Live() && own.lease != nil && !sameLocalOwn {
		if err := e.unregisterAgentFence(*own.lease); err != nil {
			fmt.Fprintf(Diagnostics, "unregister replaced agent fence for %s: %v\n", own.Handle, err)
		}
	}
	if takeover {
		// AcquireLease gave this process the next epoch, so a late release
		// by the old one is a no-op (I4).
		fmt.Fprintf(Diagnostics, "%s takes over %s from pid %d in %s (%s)\n", loc.Block, own.Handle, own.pid(), own.BlockID, p.holder.reason)
	}
	rec, _, err := e.agentOf(handle)
	if err != nil {
		return c, err
	}
	// The receipt names its consultant from now on: a replay reports it,
	// and close finds it.
	if isConsult {
		if err := e.Store.PutConsultHandle(consult.ID, handle); err != nil {
			return c, err
		}
	}
	// The first agent of the Epic's lead role nobody summoned becomes its
	// lead, before anything reads who leads (its watcher, its notice).
	if err := e.claimLead(rec); err != nil {
		return c, err
	}
	// The launch's reservation is spent, whichever handle it got.
	if err := e.Store.DeleteReservation(in.Reservation); err != nil {
		return c, fmt.Errorf("consume the reservation %s: %w", in.Reservation, err)
	}
	// The committed identity preserves lineage if token cleanup fails or the
	// process exits here; a retry keeps that lineage and finishes cleanup.
	if summoned {
		if err := e.Store.DeleteSummon(in.SummonToken); err != nil {
			return c, fmt.Errorf("consume committed summon %s: %w", in.SummonToken, err)
		}
	}
	c.rec, c.own, c.recs = rec, own, recs
	return c, nil
}

// reconcileAdoption makes everything that follows the committed records
// follow them, with no lifecycle lock: the replaced agents' departures, the
// mailbox, the doorbell holds, the waker, the session watcher, the mates'
// notes, the labels, and the arrival gate; then it marks the lease adopted.
func (e Env) reconcileAdoption(ctx context.Context, p adoptionProbe, c adoptionCommit) (Adoption, error) {
	rec, blk := c.rec, p.blk
	for _, r := range c.reaped {
		e.settleDeparture(ctx, r)
	}
	for _, r := range c.replaced {
		e.settleDeparture(ctx, r)
	}
	if c.leftOwn {
		e.leaveSession(ctx, c.own)
	}
	// Before the mailbox and the waker, which can run out of the hook's
	// time: a lead's watcher then finishes its waker
	// (superviseWatched) though the idle agent runs no further hook.
	if err := e.ensureSupervisorFor(rec); err != nil {
		fmt.Fprintf(Diagnostics, "%v\n", err)
	}
	// A personal agent's arrival owes its Hub's rings a sweep, in a process
	// of its own.
	e.personalMoved(ctx, rec, true)
	decision, err := e.provisionHeld(ctx, rec)
	if err != nil {
		return Adoption{}, err
	}
	out := Adoption{Decision: decision, Known: c.known}
	out.Mates = e.joinSession(ctx, rec, blk, c.recs, c.arrived)
	if out.LabelErr, err = e.labelPane(ctx, c, p.loc.Block); err != nil {
		return Adoption{}, err
	}
	// The tab follows even when the pane label was right already: Rex names
	// a new tab "Window <8-hex>", and a summoned agent's tab its launch label.
	e.followTab(ctx, rec.Server, blk.SessionID, blk.WindowID)
	// The arrival gate, then the lease marked adopted, both only while the
	// record is still the one this adoption committed, placement included:
	// a gate that fails leaves the adoption unfinished for the next hook, a
	// superseded one reports failure (its hook tells nobody of anything),
	// and one moved meanwhile is adopted again from a new probe.
	admitted, unread, err := e.admitHeld(ctx, c)
	if err != nil {
		return Adoption{}, err
	}
	if rec, err = e.finishAdoption(ctx, admitted); err != nil {
		return Adoption{}, err
	}
	// The identity carries the role, so briefing and lead behaviour
	// read one fact: the label was overwritten above, and a resumed agent
	// may land in any pane. Where it is comes from the same record.
	out.Unread, out.unreadMail, out.Role, out.Window, out.Session = len(unread), unread, rec.Role, rec.WindowID, rec.SessionID
	out.Agent = rec
	return out, nil
}

// provisionHeld makes rec's mailbox and its waker follow its lease, under its
// handle's lock: a roster sweep removes a mailbox only under that lock and
// only while the lease is not live (roster.go), so a mailbox made here after
// this adoption's commit is never removed under the agent.
func (e Env) provisionHeld(ctx context.Context, rec agent) (amq.WakeDecision, error) {
	unlock, err := e.Store.LockHandle(ctx, rec.Handle)
	if err != nil {
		return 0, err
	}
	defer unlock()
	if err := e.AMQ.EnsureMailbox(ctx, e.Paths.Root(), string(rec.Handle)); err != nil {
		return 0, err
	}
	// The moved agent keeps its waker: the waker names the handle, and finds
	// the block from the lease when it rings. An in-process agent's own
	// extension delivers, and a waker left for its handle would type
	// doorbells into it: the reconcile removes it.
	return e.startWakerHeld(ctx, rec.Handle)
}

// startWakerHeld is reconcileWakerHeld for an adoption, which needs h's waker
// started and not seen to hold its lock: one that is slow to is as good, and
// must not cost the agent its identity. It waits for half of ctx's time, so
// the rest of the adoption has the other half, and for all of it only when
// the first half was too short to start one. A waker that amq refused, or
// that ended as it started, is an error; one that ends later is found by the
// agent's next Stop, a collect, or the next mail sent to it.
func (e Env) startWakerHeld(ctx context.Context, h core.Handle) (amq.WakeDecision, error) {
	half, cancel := ctx, context.CancelFunc(func() {})
	if end, ok := ctx.Deadline(); ok {
		half, cancel = context.WithTimeout(ctx, time.Until(end)/2)
	}
	defer cancel()
	decision, err := e.reconcileWakerHeld(half, h)
	if err != nil && !errors.Is(err, amq.ErrStarting) && half.Err() != nil && ctx.Err() == nil {
		decision, err = e.reconcileWakerHeld(ctx, h)
	}
	if errors.Is(err, amq.ErrStarting) {
		fmt.Fprintf(Diagnostics, "adopted %s meanwhile: %v\n", h, err)
		return decision, nil
	}
	return decision, err
}

// labelPane shows the handle of c's agent, with the role and task its
// record has now, as block's label, under the block's pane lock and only
// while c's binding holds the block: the last writer of the label (this
// adoption, a replacement's, an `agent title`) reads the record under the
// same lock and writes it whatever the pane showed before, so the pane never
// ends on an older handle or task. The first error is Rex's, reported, never
// fatal; the second is errSuperseded.
func (e Env) labelPane(ctx context.Context, c adoptionCommit, block string) (error, error) {
	unlock, err := e.Store.LockPane(ctx, block)
	if err != nil {
		return nil, err
	}
	defer unlock()
	now, ok, err := e.agentOf(c.rec.Handle)
	if err != nil {
		return nil, err
	}
	if !ok || !sameBinding(now, c.rec) {
		return nil, errSuperseded
	}
	return e.Rex.RenameBlock(ctx, block, core.PaneLabel(now.Handle, now.Role, now.Task)), nil
}

// stillCommitted is nil when now is the record c committed, placement
// included; errStaleProbe when the same binding moved since (a session
// reconciliation), so the adoption is taken again; errSuperseded otherwise.
func stillCommitted(now agent, ok bool, c adoptionCommit) error {
	switch {
	case ok && samePlacement(now, c.rec):
		return nil
	case ok && sameBinding(now, c.rec):
		return errStaleProbe
	}
	return errSuperseded
}

// admitHeld runs the arrival gate (admit) on c's agent under its handle's
// lock, so its departure cannot run meanwhile, while it is still the record
// c committed. The gate reads every unread message and may quarantine each,
// so it holds no lock every hook on the host waits for. It returns the record
// the gate judged with and how much mail it left unread.
func (e Env) admitHeld(ctx context.Context, c adoptionCommit) (agent, []admitted, error) {
	unlock, err := e.Store.LockHandle(ctx, c.rec.Handle)
	if err != nil {
		return agent{}, nil, err
	}
	defer unlock()
	now, ok, err := e.agentOf(c.rec.Handle)
	if err != nil {
		return agent{}, nil, err
	}
	if err := stillCommitted(now, ok, c); err != nil {
		return agent{}, nil, err
	}
	unread, err := e.admitMail(ctx, now)
	if errors.Is(err, errReaderMoved) {
		err = errStaleProbe
	}
	return now, unread, err
}

// finishAdoption marks the lease of admitted (the record the arrival gate
// judged with) adopted, under the lifecycle lock, while the record is still
// that one, placement included; otherwise it is stillCommitted's error. It
// returns the record as it is now.
func (e Env) finishAdoption(ctx context.Context, admitted agent) (agent, error) {
	unlock, err := e.Store.LockLifecycle(ctx)
	if err != nil {
		return admitted, err
	}
	defer unlock()
	now, ok, err := e.agentOf(admitted.Handle)
	if err != nil {
		return admitted, err
	}
	if err := stillCommitted(now, ok, adoptionCommit{rec: admitted}); err != nil {
		return admitted, err
	}
	if now.lease.Adopting {
		if err := e.Store.FinishAdoption(now.Handle, now.lease.Epoch); err != nil {
			return now, err
		}
		now.lease.Adopting = false
	}
	return now, nil
}

// adoptRole resolves the role an adopting agent carries before admission. The
// name in the pane head may be that of the agent before it there: one that
// coordinated a project says nothing of the next.
func adoptRole(own agent, hasOwn bool, blk rex.Block) string {
	if hasOwn {
		if own.Role == "" && core.LauncherLabel(blk.Label) {
			return core.StandingRole(core.Role(blk.Label), false)
		}
		return own.Role
	}
	return core.StandingRole(core.Role(blk.Label), false)
}

// needsAdmission reports whether an adoption in blk, on server, will run
// session admission.
func needsAdmission(own agent, hasOwn bool, server string, blk rex.Block, isConsult bool) bool {
	stays := hasOwn && own.Live() && own.sessionKey() == (core.SessionKey{Server: server, SessionID: blk.SessionID})
	if isConsult {
		return !stays || own.Role != core.ConsultantRole
	}
	return !stays || adoptRole(own, hasOwn, blk) != own.Role
}

// contestedStandings returns the live standings in f that could block or alter
// admission of an agent with (role, summoned, delegated, inHub, isConsult),
// excluding cases already decided by persisted session policy or crew. Only
// leases whose standing is in this set are probed as potential ghosts during
// Adopt, so uncontested adoptions perform no extra Rex RPCs and never reap
// unrelated peers (which collection and undelivered-mail checks own).
func contestedStandings(f core.SessionFacts, role string, summoned, delegated, inHub, isConsult bool) core.Standings {
	var need core.Standings
	// A plain agent (RoleNone) holds the crew row's standing
	// (core.RoleCaps), so probing StandCrew probes it too.
	worker := f.Live.Has(core.StandCrew) || f.Plain
	if f.Policy != core.HostEpic && !f.Crew {
		switch {
		case core.IsPersonal(role) && worker:
			need.Add(core.StandCrew)
		case isConsult && f.Hub() && f.Conflict(), role == core.RoleNone && !isConsult && !summoned && !delegated && (inHub || f.Hub()):
			if worker {
				need.Add(core.StandCrew)
			}
		}
	}
	autoPersonalFromHubDir := role == "" && !isConsult && !summoned && !delegated && inHub
	if f.Policy != core.HostHub && f.Live.Has(core.StandPersonal) && !isConsult && ((!core.IsPersonal(role) && !autoPersonalFromHubDir) || summoned) {
		need.Add(core.StandPersonal)
	}
	return need
}

// sameGhost reports whether now is still the exact live lease and role Probe
// judged as a ghost, fencing Role in addition to samePlacement (which covers
// Epoch, Incarnation, Place, Fence, and ServerInstance).
func sameGhost(now, probed agent) bool {
	return samePlacement(now, probed) && now.Role == probed.Role
}

// admitWithGhostReap runs admission under LockLifecycle, first checking
// whether any live leases in session contest admission. If none do, it runs
// admitAdoption directly with no mutations. If live leases contest admission,
// it verifies Probe judged the contesting standings and that every probed
// ghost still holds its exact probed state (sameGhost), compares original and
// ghost-filtered admission in memory, and only releases ghosts on disk when
// clearing them unblocks admission or changes the admitted role/Hub result —
// preserving C25's zero-mutation refusal guarantee and leaving non-blocking
// ghosts for Collect.
func (e Env) admitWithGhostReap(recs []agent, p adoptionProbe, server, session string, h core.Handle, own agent, hasOwn bool, role, cwd string, summoned, delegated, isConsult bool, at time.Time) (string, core.HubKey, []agent, error) {
	f, _, err := e.sessionFacts(core.SessionKey{Server: server, SessionID: session}, recs, h)
	if err != nil {
		return "", "", nil, err
	}
	_, inHub, err := e.hubOf(server, cwd)
	if err != nil {
		return "", "", nil, fmt.Errorf("resolve the Hub directories: %w", err)
	}
	need := contestedStandings(f, role, summoned, delegated, inHub, isConsult)
	if need == 0 {
		r, key, err := e.admitAdoption(recs, server, session, h, own, hasOwn, role, cwd, summoned, delegated, isConsult, nil)
		return r, key, nil, err
	}
	if p.probedSession != session || (need&^p.probedStandings) != 0 {
		return "", "", nil, errStaleProbe
	}
	type ghostTarget struct {
		idx    int
		reason string
		to     *rex.Block
	}
	var targets []ghostTarget
	for _, g := range p.ghosts {
		if g.holder.Handle == h {
			continue
		}
		idx := slices.IndexFunc(recs, func(r agent) bool { return r.Handle == g.holder.Handle })
		if idx < 0 || !recs[idx].Live() {
			continue
		}
		if !sameGhost(recs[idx], g.holder) {
			return "", "", nil, errStaleProbe
		}
		if !need.Has(core.RoleCaps(recs[idx].Role).Standing) {
			continue
		}
		targets = append(targets, ghostTarget{idx: idx, reason: g.reason, to: g.to})
	}
	if len(targets) == 0 {
		r, key, err := e.admitAdoption(recs, server, session, h, own, hasOwn, role, cwd, summoned, delegated, isConsult, p.layout)
		return r, key, nil, err
	}
	orig, err := e.evaluateAdmission(recs, server, session, h, own, hasOwn, role, cwd, summoned, delegated, isConsult, p.layout)
	if err != nil {
		return "", "", nil, err
	}
	trialRecs := slices.Clone(recs)
	for _, t := range targets {
		if t.to != nil {
			trialRecs[t.idx].SessionID, trialRecs[t.idx].WindowID = t.to.SessionID, t.to.WindowID
			continue
		}
		trialRecs[t.idx].lease = nil
	}
	trial, err := e.evaluateAdmission(trialRecs, server, session, h, own, hasOwn, role, cwd, summoned, delegated, isConsult, p.layout)
	if err != nil {
		return "", "", nil, err
	}
	if trial.refusal != nil {
		warnConflict(session, orig.facts)
		return "", "", nil, orig.refusal
	}
	unblocked := orig.refusal != nil
	outcomeChanged := trial.role != orig.role || trial.hubKey != orig.hubKey
	if !unblocked && !outcomeChanged {
		warnConflict(session, orig.facts)
		return orig.role, orig.hubKey, nil, nil
	}
	var reaped []agent
	for _, t := range targets {
		r := recs[t.idx]
		if t.to != nil {
			// A live transfer: the agent keeps its handle, lease, and mail in
			// the session its window moved to.
			if err := e.Store.Moved(r.Handle, t.to.SessionID, t.to.WindowID, at); err != nil {
				return "", "", reaped, fmt.Errorf("record the move of %s: %w", r.Handle, err)
			}
			recs[t.idx].SessionID, recs[t.idx].WindowID = t.to.SessionID, t.to.WindowID
			fmt.Fprintf(Diagnostics, "recorded %s moved from %s to %s (%s)\n", r.Handle, r.SessionID, t.to.SessionID, t.to.WindowID)
			continue
		}
		left, err := e.releaseLease(r, store.Departure{Reason: t.reason, At: at, Unfinished: true})
		if err != nil {
			return "", "", reaped, fmt.Errorf("release stale lease %s: %w", r.Handle, err)
		}
		recs[t.idx] = left
		reaped = append(reaped, left)
		fmt.Fprintf(Diagnostics, "reaped stale lease %s from %s (%s)\n", r.Handle, r.BlockID, t.reason)
	}
	warnConflict(session, trial.facts)
	return trial.role, trial.hubKey, reaped, nil
}

// ghostReason reports whether live lease r is provably dead (its local process
// exited or was reused, its block no longer exists, its conversation left its
// pane, or its Rex server restarted without a positively bound local
// foreground), and the departure reason. Server-restart evidence is gathered
// only inside observeBinding after r was read (never from a pre-read Whoami
// snapshot), and a live local foreground or Deferred (agent_not_foreground)
// outcome is never treated as gone, matching Collect's parkIfGone. An
// unreachable server proves nothing.
func (e Env) ghostReason(ctx context.Context, r agent) (string, bool) {
	if reason, gone := incarnationGone(r.Server, r.lease.Incarnation); gone {
		return reason, true
	}
	on, err := e.envOn(r.Server)
	if err != nil {
		return "", false
	}
	return on.wouldPark(ctx, r)
}

type admissionOutcome struct {
	role    string
	hubKey  core.HubKey
	facts   core.SessionFacts
	refusal *HubRefusal
}

// evaluateAdmission computes the admission decision without mutating records
// or emitting diagnostics.
func (e Env) evaluateAdmission(recs []agent, server, session string, h core.Handle, own agent, hasOwn bool, role, cwd string, summoned, delegated, consult bool, layout map[string]string) (admissionOutcome, error) {
	f, p, err := e.sessionFacts(core.SessionKey{Server: server, SessionID: session}, recs, h)
	if err != nil {
		return admissionOutcome{}, err
	}
	key, inHub, err := e.hubOf(server, cwd)
	if err != nil {
		return admissionOutcome{}, fmt.Errorf("resolve the Hub directories: %w", err)
	}
	if !consult {
		role = core.IntendedRole(f, role, summoned, delegated, inHub)
	}
	from := ""
	if hasOwn {
		from = own.Role
	}
	reason := core.AdmitRole(f, from, role)
	if consult {
		reason = core.AdmitConsultant(f, from)
	}
	if reason == "" && summoned && f.Hub() {
		reason = core.ReasonSessionPure
	}
	if reason != "" {
		notice := core.HubRefusalNotice
		switch {
		case reason == core.ReasonPlainSession, reason == core.ReasonNoPersonal && f.Policy != core.HostEpic && !f.Crew:
			// Refused for the agents that run here, not for what the session
			// is: name them, and the move that frees the session.
			notice = core.PersonalRefusalNotice(server, session, blockers(recs, core.SessionKey{Server: server, SessionID: session}, h, layout))
		case reason == core.ReasonNoPersonal:
			notice = "AMQ: this Rex session is an Epic's, and a personal agent lives only in a Hub session, so this agent got no AMQ identity, mailbox, or lease. Start the personal agent in a Rex session of its own, in the Hub directory."
		}
		return admissionOutcome{facts: f, refusal: &HubRefusal{Reason: reason, Notice: notice}}, nil
	}
	if p.Hub() && p.HubKey != "" {
		key = p.HubKey
	}
	return admissionOutcome{role: role, hubKey: key, facts: f}, nil
}

// blockers are the live agents of session (on its server), other than h, that keep a
// newcomer from the personal role there (core.Blocker): plain agents and
// workers. layout (block -> window, nil when unknown) tells whether each is
// alone in its window.
func blockers(recs []agent, session core.SessionKey, h core.Handle, layout map[string]string) []core.Blocker {
	var out []core.Blocker
	for _, r := range recs {
		if !r.Live() || r.Handle == h || r.sessionKey() != session || !core.RoleCaps(r.Role).Crew() {
			continue
		}
		b := core.Blocker{Handle: r.Handle, Role: r.Role, Window: r.WindowID}
		if w, ok := layout[r.BlockID]; ok && w != "" {
			b.Window, b.Alone = w, true
			for id, other := range layout {
				if id != r.BlockID && other == w {
					b.Alone = false
				}
			}
		}
		out = append(out, b)
	}
	slices.SortFunc(out, func(a, b core.Blocker) int { return strings.Compare(string(a.Handle), string(b.Handle)) })
	return out
}

// movedOut reports where Rex shows r's block now when that is a window of
// another session than r's record names: the operator moved its window out
// (rex window move --to keeps the block, its process, and its agent). An
// unreachable server, or a block Rex no longer places, proves no move.
func (e Env) movedOut(ctx context.Context, r agent) (rex.Block, bool) {
	on, err := e.rexOf(r.Server)
	if err != nil {
		return rex.Block{}, false
	}
	b, err := on.InspectBlock(ctx, r.BlockID)
	if err != nil || b.SessionID == "" || b.WindowID == "" || b.SessionID == r.SessionID {
		return rex.Block{}, false
	}
	return b, true
}

// admitAdoption decides, under the lifecycle lock, the role of an agent
// arriving in session (a new one, or one resumed or moved there): role is
// what its record or its pane label says, which an unlabelled launch in a
// Hub directory (or a Hub session) turns into personal (core.IntendedRole).
// A summoned agent never enters a Hub session. A refusal is a *HubRefusal;
// hubKey is the Hub a personal agent joins.
func (e Env) admitAdoption(recs []agent, server, session string, h core.Handle, own agent, hasOwn bool, role, cwd string, summoned, delegated, consult bool, layout map[string]string) (string, core.HubKey, error) {
	out, err := e.evaluateAdmission(recs, server, session, h, own, hasOwn, role, cwd, summoned, delegated, consult, layout)
	if err != nil {
		return "", "", err
	}
	warnConflict(session, out.facts)
	if out.refusal != nil {
		return "", "", out.refusal
	}
	return out.role, out.hubKey, nil
}

// leadPeerOf is peerOf(r), marked Lead when r leads its session under rule.
func leadPeerOf(r agent, rule leadRule) core.Peer {
	p := peerOf(r)
	p.Lead = rule.holds(r)
	return p
}

// peerOf is r's agent as the session policy sees it.
func peerOf(r agent) core.Peer {
	return core.Peer{
		Handle:    r.Handle,
		Kind:      r.Kind,
		Role:      r.Role,
		Block:     r.BlockID,
		Window:    r.WindowID,
		Parent:    r.Parent,
		AdoptedAt: r.InitialAdoptedAt(),
	}
}

// serverOf is the address a record names: the server's own endpoint, else
// the caller's.
func serverOf(srv rex.Server, loc Location) string {
	if srv.Endpoint != "" {
		return srv.Endpoint
	}
	return loc.Server
}

// joinSession returns the live agents in the session of rec's block and,
// when the agent has just arrived in its block, queues a note for each of them
// that it started beside them. The session is advice, not a binding: when Rex
// cannot list it, adoption stands without mates and the failure is reported.
func (e Env) joinSession(ctx context.Context, rec agent, blk rex.Block, recs []agent, arrived bool) []core.Peer {
	if blk.SessionID == "" {
		return nil
	}
	blocks, err := e.Rex.ListBlocks(ctx, blk.SessionID)
	if err != nil {
		fmt.Fprintf(Diagnostics, "list the blocks of %s: %v\n", blk.SessionID, err)
		return nil
	}
	windowOf := make(map[string]string, len(blocks))
	for _, b := range blocks {
		windowOf[b.ID] = b.WindowID
	}
	rule, err := e.leadRuleOf(rec.Endpoint().Session())
	if err != nil {
		fmt.Fprintf(Diagnostics, "tell who leads %s: %v\n", blk.SessionID, err)
	}
	var peers []core.Peer
	// The layout is this server's: a block id of another server's agent
	// names another pane.
	for _, r := range recs {
		if r.Live() && r.Handle != rec.Handle && r.Server == rec.Server {
			peers = append(peers, leadPeerOf(r, rule))
		}
	}
	mates := core.SessionMates(rec.BlockID, windowOf, peers)
	if !arrived || !core.RoleCaps(rec.Role).Announced {
		// A personal agent or a consultant arrives unannounced.
		return mates
	}
	e.tellMates(ctx, leadPeerOf(rec, rule), mates, recs, core.JoinedNotice(peerOf(rec)))
	return mates
}

// tellMates queues note for each of mates, saying of joined, which just
// started or took a role, as each was read in recs. When joined leads the
// Epic (Peer.Lead), each mate also hears that the lead now stands in for
// the human.
func (e Env) tellMates(ctx context.Context, joined core.Peer, mates []core.Peer, recs []agent, note string) {
	lead := ""
	if joined.Lead {
		lead = core.LeadNotice([]core.Peer{joined})
	}
	for _, m := range mates {
		n := note
		if lead != "" {
			n = joinNotices(n, lead)
		}
		if n == "" {
			continue
		}
		i := slices.IndexFunc(recs, func(r agent) bool { return r.Handle == m.Handle })
		if i < 0 {
			continue
		}
		if err := e.noteWindow(ctx, recs[i], n); err != nil {
			fmt.Fprintf(Diagnostics, "tell %s about %s: %v\n", m.Handle, joined.Handle, err)
		}
	}
}

// noteWindow queues note for to, the live agent as read, under its ledger
// lock and only while it still holds the lease it was read with: a note
// meant for one occupant is never left for the next holder of the handle.
// Forgetting a handle takes the same lock (forgetIdentity), so a note
// either is written before the forget, which removes it, or finds the
// handle gone.
func (e Env) noteWindow(ctx context.Context, to agent, note string) error {
	unlock, err := e.Store.LockLedger(ctx, to.Handle)
	if err != nil {
		return err
	}
	defer unlock()
	if held, err := e.stillLeased(to); err != nil || !held {
		return err
	}
	return e.Store.AddWindowNote(to.Handle, note)
}

// takenHandles are the handles a new name must avoid: every record's (live,
// or reserved for a departed session), every launcher's unexpired
// reservation but except's (the adopting agent's own), and every mailbox
// directory holding undrained mail, listed or not in amq's roster, so a new
// agent never inherits someone else's unread messages.
func (e Env) takenHandles(recs []agent, except string) (map[core.Handle]bool, error) {
	taken := map[core.Handle]bool{}
	for _, r := range recs {
		taken[r.Handle] = true
	}
	reservations, err := e.Store.Reservations()
	if err != nil {
		return nil, err
	}
	for token, r := range reservations {
		if token != except && !r.Expired(e.Now()) {
			taken[r.Handle] = true
		}
	}
	boxes, err := mailboxDirs(e.Paths.Root())
	if err != nil {
		return nil, err
	}
	for _, a := range boxes {
		h := core.Handle(a)
		if taken[h] {
			continue
		}
		unread, err := amq.Unread(e.Paths.Root(), a)
		if err != nil {
			return nil, err
		}
		if len(unread) > 0 {
			taken[h] = true
		}
	}
	return taken, nil
}

// SetTask records what the agent in loc says it is doing and shows it after
// its handle in the pane label. A blank task clears it. It returns the label.
// The record is the source: adoption draws the label from it again, so a
// resumed agent shows its task in whichever pane it lands.
func (e Env) SetTask(ctx context.Context, loc Location, task string) (string, error) {
	return e.setTask(ctx, loc, func(core.TaskHead) string { return task })
}

// SetTaskSubject is SetTask for a task taken from a message subject: subject
// is made one clean line, its repeated label-head prefixes are stripped, and
// only then is it cut to at most max runes, so a stack of prefixes never
// leaves only its own beginning as the task.
func (e Env) SetTaskSubject(ctx context.Context, loc Location, subject string, max int) (string, error) {
	return e.setTask(ctx, loc, func(head core.TaskHead) string {
		line := core.SnippetLine(subject, len([]rune(subject)))
		return core.SnippetLine(core.CleanTask(line, head), max)
	})
}

// setTask records the task shape makes for the live agent in loc and shows it
// after its handle in the pane label. It returns the label.
func (e Env) setTask(ctx context.Context, loc Location, shape func(core.TaskHead) string) (string, error) {
	rec, err := e.recordTask(ctx, loc, shape)
	if err != nil {
		return "", err
	}
	label, err := e.labelCurrent(ctx, loc.Block, rec.Handle)
	if err != nil {
		return "", fmt.Errorf("the task is recorded, but the pane label could not be set: %w", err)
	}
	e.followBlockTab(ctx, rec.Server, loc.Block)
	return label, nil
}

// labelCurrent sets block's label from h's record as it is under the
// block's pane lock, so of two overlapping label writers the last one shows
// the latest task (labelPane). It returns the label.
func (e Env) labelCurrent(ctx context.Context, block string, h core.Handle) (string, error) {
	unlock, err := e.Store.LockPane(ctx, block)
	if err != nil {
		return "", err
	}
	defer unlock()
	now, ok, err := e.agentOf(h)
	if err != nil {
		return "", err
	}
	if !ok || !now.Live() || now.BlockID != block {
		return "", fmt.Errorf("%s no longer runs in %s", h, block)
	}
	label := core.PaneLabel(now.Handle, now.Role, now.Task)
	return label, e.Rex.RenameBlock(ctx, block, label)
}

// recordTask records the task shape makes for the live agent in loc, under
// the lifecycle lock, and returns its record.
func (e Env) recordTask(ctx context.Context, loc Location, shape func(core.TaskHead) string) (agent, error) {
	unlock, err := e.Store.LockLifecycle(ctx)
	if err != nil {
		return agent{}, err
	}
	defer unlock()
	rec, ok, err := e.agentIn(loc)
	if err != nil {
		return agent{}, err
	}
	if !ok || !rec.Live() {
		return agent{}, fmt.Errorf("no AMQ identity for this Rex block (%s), so there is no pane label to set", loc.Block)
	}
	head := core.TaskHead{Project: rec.Project.Name, Role: rec.Role, Handle: rec.Handle}
	rec.Task = core.Task(core.CleanTask(shape(head), head))
	return rec, e.Store.PutIdentity(rec.Identity)
}

// Exports is the shell text `corex agent env --sh` prints for the agent in loc.
func (e Env) Exports(loc Location) (string, error) {
	se, err := e.ShellEnvOf(loc)
	if err != nil {
		return "", err
	}
	lane := ""
	if se.Lane == LaneDelegated {
		lane = " " + LaneEnv + "=" + LaneDelegated
	}
	return fmt.Sprintf("export AM_ROOT=%s AM_ME=%s%s\n", shellQuote(se.AMRoot), shellQuote(se.AMMe), lane), nil
}

// ShellEnv is the AMQ identity an agent's shell takes: its amq root and
// handle, its role, and its lane (laneOf).
type ShellEnv struct {
	AMRoot string `json:"AM_ROOT"`
	AMMe   string `json:"AM_ME"`
	Role   string `json:"role"`
	Lane   string `json:"lane"`
}

// ShellEnvOf is the shell identity of the live agent in loc. Its lane reads
// the record and, for an agent of no role, this command's environment
// (e.Getenv): a hook that asks passes its own.
func (e Env) ShellEnvOf(loc Location) (ShellEnv, error) {
	rec, ok, err := e.agentIn(loc)
	if err != nil {
		return ShellEnv{}, err
	}
	if !ok || !rec.Live() {
		return ShellEnv{}, fmt.Errorf("no AMQ identity for this Rex block (%s); it is assigned when an agent's first turn starts here with corex's hooks installed", loc.Block)
	}
	// A delegated agent's shells carry the marker even when its harness
	// dropped it; nothing here ever clears it (lane.go).
	return ShellEnv{AMRoot: e.Paths.Root(), AMMe: string(rec.Handle), Role: rec.Role, Lane: laneOf(rec.Role, rec.Delegated, e.Getenv)}, nil
}

func shellQuote(s string) string {
	out := "'"
	for _, r := range s {
		if r == '\'' {
			out += `'\''`
			continue
		}
		out += string(r)
	}
	return out + "'"
}
