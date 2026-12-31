package app

import (
	"errors"
	"fmt"
	"os"
	"slices"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/fsutil"
	"github.com/loaful/corex/internal/store"
)

// The Operator is the one principal corex takes commands of the user's from:
// an Epic's lifecycle, a Hub's Epics and inbox, folder trust, the install, and
// the logs. It is the user, their own programs, and their agents. It is a
// positive allowlist, failing closed: everything it does not name is refused,
// whatever its environment says.
//
//  1. A live personal agent with no live agent of another role, and none of
//     another Hub, above it.
//  2. A top-level attended standalone agent: no role, depth 0, no parent,
//     not launched, not delegated, in a session with no recorded policy,
//     crew, or Epic lifecycle, and with no other live agent above it. Those
//     are persisted records only: an Epic whose lead crashed is still an
//     Epic.
//  3. No agent on record: a shell outside Rex or in a Rex pane with no live
//     agent, or a harness session no hook adopted (a Desktop app's agent)
//     outside any agent's pane, and with no live agent above it. Harness
//     tells the two apart: a harness that names no session of its own is
//     found in the process tree (harnessAncestor), so its command is never
//     taken for the user's.
//
// It is decided from the adapter's records, the environment's session
// variable, and this process's ancestors alone, before any Rex
// or amq I/O, so the refusal of a caller is the same inside Rex and out,
// and does not wait on, or hide behind, a missing dependency. Nothing reads
// the command line.
//
// The one exception is a read of its own Epic by an Epic's agent (SelfReads).

// Operator is a caller the allowlist admits.
type Operator struct {
	// Agent is the live agent the command runs as (rules 1 and 2); nil for
	// the user (rule 3) and for an endpoint's seat (rule 2 of the seat
	// order, see Endpoint).
	Agent *agent
	// Endpoint is the registered endpoint whose bound process the command
	// descends from, when no pane's agent does: a seat of the Hub it was
	// registered for, evaluated as a personal seat of that Hub (channel:<id>).
	Endpoint *store.Endpoint
	// HubDir is the Hub directory the seat is linked to: a pane personal
	// agent's session's Hub, or the Hub an endpoint is registered for. Empty
	// for the user and for a seat linked to no Hub.
	HubDir string
	// Harness is the kind of the harness no hook adopted that runs the
	// command (a Desktop app's agent, a headless session); "" for none.
	Harness core.Kind
	// Loc is Agent's pane, or the Rex pane the user runs in (Block "" outside
	// Rex; Server is REX_SERVER, "" when unset).
	Loc Location
}

// User reports whether the Operator is the user: their shell, or a program
// they run with no seat of its own (no agent, no endpoint's binding, no
// harness above it).
func (o Operator) User() bool { return o.Agent == nil && o.Endpoint == nil && o.Harness == "" }

// Personal reports whether the Operator is a personal agent of a pane, whose
// scope is its own Hub's (or session's) links. It is about a pane's agent
// only: an endpoint's seat is Channel, and both are seats of the control
// plane (Seat, seatHub).
func (o Operator) Personal() bool { return o.Agent != nil && core.IsPersonal(o.Agent.Role) }

// Channel reports whether the Operator is a registered endpoint's seat: the
// command descends from the process the endpoint's open bound, and no pane's
// agent runs it.
func (o Operator) Channel() bool { return o.Agent == nil && o.Endpoint != nil }

// Seat names who the Operator speaks for in the control plane: pane:<handle>
// for a personal agent adopted in a Rex pane, channel:<id> for a registered
// endpoint, or user for the user's own shell.
func (o Operator) Seat() core.Seat {
	switch {
	case o.Agent != nil:
		return core.PaneSeat(o.Agent.Handle)
	case o.Endpoint != nil:
		return core.ChannelSeat(o.Endpoint.ID)
	}
	return core.UserSeat
}

// Seated reports whether the Operator is a seat of a Hub: a pane's personal
// agent linked to one, or a registered endpoint. A seat's say is its own
// Hub's alone (Authorize).
func (o Operator) Seated() bool { _, ok := o.seatHub(); return ok }

// seatHub is the Hub directory the Operator's seat is linked to, and whether
// its say is limited to that Hub: a pane personal agent's session's Hub, or
// the Hub an endpoint was registered for. A seat linked to no Hub reports
// false: its scope is its session's links, or none. HubDir is set for no
// other Operator: operatorOf gives it to a personal agent of a Hub and to an
// endpoint's seat alone.
func (o Operator) seatHub() (string, bool) {
	if o.Agent != nil {
		return o.HubDir, o.HubDir != ""
	}
	if o.Endpoint != nil {
		return o.Endpoint.HubDir, o.Endpoint.HubDir != ""
	}
	return "", false
}

// callerName is the Operator as a refusal names it: the agent's handle, the
// endpoint's seat, a harness no hook adopted, or the user.
func callerName(o Operator) string {
	switch {
	case o.Agent != nil:
		return string(o.Agent.Handle)
	case o.Endpoint != nil:
		return string(o.Seat())
	case o.Harness != "":
		return "a " + string(o.Harness) + " session no hook adopted"
	}
	return "the user"
}

// By is who the Operator is in a grant's relayed_by: the agent's handle, the
// endpoint's id, an external harness's kind, or core.UserHandle.
func (o Operator) By() core.Handle {
	switch {
	case o.Agent != nil:
		return o.Agent.Handle
	case o.Endpoint != nil:
		return core.Handle(o.Endpoint.ID)
	case o.Harness != "":
		return core.Handle(o.Harness)
	}
	return core.UserHandle
}

// GrantRole is how a grant names the Operator that relayed it.
func (o Operator) GrantRole() string {
	switch {
	case o.Personal(), o.Channel():
		return core.GrantRolePersonal
	case o.Agent != nil, o.Harness != "":
		return core.GrantRoleInteractive
	}
	return core.GrantRoleUser
}

// runner is who runs a command, as the records and the process tree show.
type runner struct {
	rec     *agent    // the live agent the command runs as; nil for none
	harness core.Kind // the harness no hook adopted that runs it, when rec is nil
	loc     Location
	// others are the live agents other than rec that the session variables
	// name or that run above this process.
	others []agent
	// deep is a walk up the process tree that stopped at its bound: an
	// agent above it may have gone unread.
	deep bool
	// fence is the execution-plane launch this command descends from, when
	// it does: Rule 0, which no environment and no seat overrides.
	fence *fenceEntry
	// endpoint is the registered endpoint whose bound process this command
	// descends from, when no pane's agent runs it: Rule 2 of the seat order.
	endpoint *store.Endpoint
	// retired is the binding a process above this command had to an
	// endpoint, ended (closed, revoked, or exited): the incarnation lost its
	// say and is not the user's shell either.
	retired *store.EndpointBinding
	// retiredOf is the endpoint the retired binding was made for.
	retiredOf *store.Endpoint
}

// whoRuns identifies the caller from getenv, the records, and the process
// tree. The command is the nearest adopted session's the environment names
// (as Caller decides, with its incarnation checked), else REX_BLOCK's live
// agent, whose process it must run under just the same (verifiedInBlock);
// a harness session no hook adopted is no agent, and refused in a
// live agent's pane (a worker's nested `claude -p`). A Claude Code
// background job with no record is refused: no pane shows it.
func (e Env) whoRuns(getenv func(string) string) (runner, error) {
	ancestors, err := e.ancestors()
	if err != nil {
		return runner{}, fmt.Errorf("tell which agent runs this command: %w", err)
	}
	r := runner{loc: Location{Server: getenv("REX_SERVER"), Block: getenv("REX_BLOCK")}, deep: len(ancestors) >= maxAncestors}
	// Rule 0 is read from the process tree and the fence registry alone: a
	// command descending from an execution-plane launch is refused before
	// any agent record, session, or seat is read.
	if f, ok, err := e.fencedLaunch(ancestors); err != nil {
		return runner{}, operatorRefused(GuardOperatorOnly, "%v", err)
	} else if ok {
		r.fence = &f
		return r, nil
	}
	recs, err := e.agents()
	if err != nil {
		return runner{}, err
	}
	res := matchEnvSessions(recs, getenv)
	if len(res.ambiguous) > 0 {
		a := res.ambiguous[0]
		return runner{}, operatorRefused(GuardOperatorOnly, "more than one live agent matches %s=%q", a.envVar, a.session)
	}
	for _, u := range res.unadopted {
		if isJob, err := e.isClaudeBackgroundJob(u.kind, u.session); err != nil {
			return runner{}, err
		} else if isJob {
			return runner{}, operatorRefused(GuardOperatorOnly, "this command runs in a Claude Code background session (%s) that no pane shows, so it has no identity", u.session)
		}
		if r.harness == "" {
			r.harness = u.kind
		}
	}
	named := make([]agent, len(res.matched))
	for i, m := range res.matched {
		named[i] = m.rec
	}
	var inBlock *agent
	if r.loc.Block != "" {
		if a, ok, err := e.agentAt(r.loc.Block); err != nil {
			return runner{}, err
		} else if ok && a.Live() {
			inBlock = &a
		}
	}
	switch {
	case len(named) > 0 && r.harness != "":
		// A harness session no hook adopted beside an adopted one: an agent
		// started under that agent (a nested `claude -p`), whose command is
		// not the adopted agent's.
		return runner{}, operatorRefused(GuardOperatorOnly, "this command runs in a %s session that has no AMQ identity, under %s", r.harness, named[0].Handle)
	case len(named) > 0:
		rec, session := res.matched[0].rec, res.matched[0].session
		if len(named) > 1 {
			if rec, err = nearestInAncestors(named, ancestors); err != nil {
				return runner{}, operatorRefused(GuardOperatorOnly, "%v", err)
			}
			session = res.matched[slices.IndexFunc(res.matched, func(m sessionMatch) bool { return m.rec.Handle == rec.Handle })].session
		}
		if err := verifiedUnder(rec, session, ancestors); err != nil {
			return runner{}, err
		}
		r.rec = &rec
	case r.harness != "" && inBlock != nil:
		return runner{}, operatorRefused(GuardOperatorOnly, "this %s session has no AMQ identity and runs in %s's pane (%s)", r.harness, inBlock.Handle, whoIs(*inBlock))
	case inBlock != nil:
		if err := verifiedInBlock(*inBlock, recs, ancestors); err != nil {
			return runner{}, err
		}
		r.rec = inBlock
	}
	if r.rec != nil {
		r.loc = Location{Server: r.rec.Server, Block: r.rec.BlockID}
	} else {
		// Rule 2 of the seat order: an endpoint's bound process, and every
		// process under it, is the endpoint's seat. It comes before a harness
		// no hook adopted (rule 3), which such a process may itself run.
		seat, ok, err := e.endpointSeatOf(ancestors)
		if err != nil {
			return runner{}, operatorRefused(GuardOperatorOnly, "%v", err)
		}
		if ok && seat.open {
			r.endpoint, r.harness = &seat.ep, ""
		} else if ok {
			// A process bound once and no longer is neither a seat nor the
			// user's own shell.
			r.retired, r.retiredOf, r.harness = &seat.binding, &seat.ep, ""
		} else if r.harness == "" {
			// No session variable names a harness, and one may still run the
			// command: its tool shell can drop the variable (env -i).
			if _, kind, ok := harnessAncestor(ancestors); ok {
				r.harness = kind
			}
		}
	}
	var selfHandle core.Handle
	if r.rec != nil {
		selfHandle = r.rec.Handle
	}
	for _, a := range named {
		if a.Handle != selfHandle {
			r.others = append(r.others, a)
		}
	}
	for _, a := range liveAgentAncestors(ancestors, recs, false, selfHandle) {
		if !slices.ContainsFunc(r.others, func(o agent) bool { return o.Handle == a.Handle }) {
			r.others = append(r.others, a)
		}
	}
	fenced, err := e.fencedAgents(ancestors)
	if err != nil {
		return runner{}, operatorRefused(GuardOperatorOnly, "%v", err)
	}
	for _, f := range fenced {
		a := f.asAgent()
		sameSelf := r.rec != nil && f.Handle == r.rec.Handle && core.StandingRole(f.Role, false) == core.StandingRole(r.rec.Role, false)
		if !sameSelf && !slices.ContainsFunc(r.others, func(o agent) bool { return o.Handle == a.Handle }) {
			r.others = append(r.others, a)
		}
	}
	return r, nil
}

// verifiedInBlock checks that the command runs as rec, the live agent of the
// pane REX_BLOCK names. The variable is the caller's to set: an agent that
// unsets its harness's session variable and names another agent's pane (a
// personal agent another Hub's, whose Epics it would then run) is not that
// agent. As Caller's callerFromBlock, the nearest live agent above the
// command must be rec.
func verifiedInBlock(rec agent, recs []agent, ancestors []proc) error {
	if above := liveAgentAncestors(ancestors, recs, true, ""); len(above) > 0 && above[0].pid() != rec.pid() {
		return operatorRefused(GuardOperatorOnly, "this command runs under %s (%s), and REX_BLOCK names %s's pane (%s)", above[0].Handle, whoIs(above[0]), rec.Handle, rec.BlockID)
	}
	return verifiedUnder(rec, rec.Session(), ancestors)
}

// verifiedUnder checks, from this machine's facts alone, that the command
// runs under rec's agent process, the incarnation its lease records: a pane
// that resumed the conversation another pane's agent holds names the same
// session and does not speak for it. Nor does a harness no hook adopted that
// rec started, whose commands inherit rec's session variable and can drop
// their own (nestedHarness). Unlike Caller's check
// (callerUnderAncestors), a lease it cannot verify here (on another machine's
// Rex server, or with no process recorded) is refused: the Operator is decided
// locally or not at all.
func verifiedUnder(rec agent, session string, ancestors []proc) error {
	if !localServer(rec.Server) || rec.pid() <= 0 {
		return operatorRefused(GuardOperatorOnly, "the agent this command's session names (%s) runs where this machine cannot tell that the command runs under it", rec.Handle)
	}
	err := checkLocalLeaseAncestry(rec, session, ancestors, false)
	if err == nil {
		if p, kind, nested := nestedHarness(ancestors, rec); nested {
			return operatorRefused(GuardOperatorOnly, "this command runs in a %s (pid %d) that has no AMQ identity, under %s", kind, p.PID, rec.Handle)
		}
		return nil
	}
	var stale *StaleLeaseError
	if errors.As(err, &stale) {
		return attachStaleLeaseDetails(
			operatorRefused(GuardOperatorOnly, "%v", stale).
				WithHint("the previous agent process exited before its lease was released; let the next hook take it over, or run `corex agent collect` in the lease's recorded Rex session or outside Rex"),
			stale,
		)
	}
	return operatorRefused(GuardOperatorOnly, "%v", err).
		WithCause(errors.Join(ErrRefused, err))
}

// operatorOf is r as an Operator, or the guard_denied refusal of the rule
// that does not admit it.
func (e Env) operatorOf(r runner) (Operator, error) {
	// Rule 0: the execution-plane fence comes before every record and every
	// seat. A command that descends from a launch of an Epic or a summon is
	// the execution plane's, whatever its environment names and whatever
	// endpoint it claims.
	if r.fence != nil {
		return Operator{}, executionFenceRefused(*r.fence)
	}
	if r.deep {
		return Operator{}, operatorRefused(GuardOperatorOnly, "this command runs at least %d processes deep, too deep to tell which agent started it", maxAncestors)
	}
	if r.retired != nil {
		return Operator{}, endpointRetiredRefused(*r.retiredOf, *r.retired)
	}
	if r.rec == nil {
		if len(r.others) > 0 {
			return Operator{}, operatorUnder(r.others[0])
		}
		if r.endpoint != nil {
			return Operator{Endpoint: r.endpoint, HubDir: EndpointHubDir(*r.endpoint), Loc: r.loc}, nil
		}
		return Operator{Harness: r.harness, Loc: r.loc}, nil
	}
	rec := *r.rec
	if store.RetiredDelegated(rec.Unknown) {
		return Operator{}, operatorRetiredDelegated(rec)
	}
	if core.IsPersonal(rec.Role) {
		for _, a := range r.others {
			if same, err := e.sameHub(rec, a); err != nil {
				return Operator{}, err
			} else if !core.IsPersonal(a.Role) || !same {
				return Operator{}, operatorUnder(a)
			}
		}
		key, err := e.hubOfSession(rec.SessionID)
		if err != nil {
			return Operator{}, err
		}
		dir := key.Dir()
		if rec.holds(rec.Project) && rec.Project.Hub != "" {
			// A Coordinator speaks for its project's Hub, and no other: it
			// does not fall back to the Hub of the session it runs in.
			dir = rec.Project.Hub
		}
		return Operator{Agent: &rec, HubDir: dir, Loc: r.loc}, nil
	}
	if err := e.standalone(rec); err != nil {
		return Operator{}, err
	}
	if len(r.others) > 0 {
		return Operator{}, operatorUnder(r.others[0])
	}
	return Operator{Agent: &rec, Loc: r.loc}, nil
}

// sameHub reports whether the personal agents a and b speak for the same Hub:
// their sessions' (hubOfSession), or, with no Hub, the same session.
func (e Env) sameHub(a, b agent) (bool, error) {
	if a.SessionID != "" && a.SessionID == b.SessionID {
		return true, nil
	}
	ha, err := e.hubOfSession(a.SessionID)
	if err != nil || ha == "" {
		return false, err
	}
	hb, err := e.hubOfSession(b.SessionID)
	return ha == hb, err
}

// standalone admits rec, an agent that is not a personal one, under rule 2:
// the user started it, with no role, in a session nothing records as an
// Epic's, a Hub's, or a crew's.
func (e Env) standalone(rec agent) error {
	switch {
	case rec.Role != "":
		return operatorRefused(GuardOperatorOnly, "the Operator is the user, a personal agent, or a top-level agent of no role, and %s is %s", rec.Handle, whoIs(rec))
	case rec.Parent != "" || rec.Depth > 0 || rec.Launched:
		return operatorRefused(GuardOperatorOnly, "an agent is the Operator only when the user started it, and %s was launched or summoned", rec.Handle)
	case !placed(rec):
		return operatorRefused(GuardOperatorOnly, "%s is in no Rex session, so nothing tells its session is no Epic's", rec.Handle)
	}
	if _, ok, err := e.Store.SessionPolicy(rec.SessionID); err != nil {
		return err
	} else if ok {
		return operatorRefused(GuardOperatorOnly, "%s runs in a Rex session with a recorded policy (a Hub's or an Epic's), where only a personal agent operates", rec.Handle)
	}
	if _, ok, err := e.Store.SessionCrew(rec.SessionID); err != nil {
		return err
	} else if ok {
		return operatorRefused(GuardOperatorOnly, "%s runs in a crew's Rex session", rec.Handle)
	}
	if _, ok, err := e.Store.EpicLifecycle(rec.SessionID); err != nil {
		return err
	} else if ok {
		return operatorRefused(GuardOperatorOnly, "%s runs in an Epic's Rex session", rec.Handle)
	}
	return nil
}

// ResolveOperator is the Operator that runs the command whose environment
// getenv reads, or the guard_denied refusal (exit 6) of a caller that is
// none. It reads the records and the process tree only.
func (e Env) ResolveOperator(getenv func(string) string) (Operator, error) {
	if err := e.fenceConsult(); err != nil {
		return Operator{}, err
	}
	r, err := e.whoRuns(getenv)
	if err != nil {
		return Operator{}, err
	}
	return e.operatorOf(r)
}

// hubFlagDir is the Hub directory a --hub flag names, resolved; "" for
// none. One that is not a directory is ErrUsage.
func hubFlagDir(flag string) (string, error) {
	if flag == "" {
		return "", nil
	}
	dir, err := fsutil.ResolvePath(flag)
	if err != nil {
		return "", fmt.Errorf("%w: --hub %s: %v", ErrUsage, flag, err)
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return "", fmt.Errorf("%w: --hub %s is not a directory", ErrUsage, flag)
	}
	return dir, nil
}

// OperatorGate admits an Operator (ResolveOperator) and, as self says, an
// Epic's own lead or any live agent of it, whose command then reads its own
// session only. Every other caller is refused with guard_denied.
func (e Env) OperatorGate(getenv func(string) string, self core.SelfReads) error {
	if err := e.fenceConsult(); err != nil {
		return err
	}
	r, err := e.whoRuns(getenv)
	if err != nil {
		return err
	}
	_, opErr := e.operatorOf(r)
	if opErr == nil {
		return nil
	}
	if self == core.NoSelfReads || r.deep {
		return opErr
	}
	if r.fence != nil {
		// Rule 0 refuses the execution plane the Operator's commands and
		// every seat. The one read it keeps is an Epic's own, for the agent
		// the launch adopted: the launch names its handle, and the record
		// must name the launch's own process.
		rec, err := e.fencedSelf(*r.fence)
		if err != nil || rec == nil {
			if err != nil {
				return err
			}
			return opErr
		}
		r.rec = rec
	}
	if r.rec == nil {
		return opErr
	}
	admit := e.sessionLead
	if self == core.MemberSelfReads {
		admit = e.epicMember
	}
	if ok, err := admit(*r.rec); err != nil || ok {
		return err
	}
	return opErr
}

// fencedSelf is the agent a fenced command runs as. What a launch names and
// what it adopted are one thing: the agent whose lease names the launch's own
// process. A launch of an Epic's lead or a revive names the handle it runs
// under (f.Handle, or f.ID when that is a handle); a summon names its token,
// which is no handle and names no agent, and the agent it started is the
// record of that process just the same. A launch that adopted nobody yet has
// no record of its process, and a record of another process is none of its:
// nil for both.
func (e Env) fencedSelf(f fenceEntry) (*agent, error) {
	h := f.Handle
	if h == "" && f.Kind != FenceSummon {
		if _, err := core.ParseHandle(f.ID); err == nil {
			h = core.Handle(f.ID)
		}
	}
	recs, err := e.agents()
	if err != nil {
		return nil, err
	}
	for i := range recs {
		r := recs[i]
		if !r.Live() || !placed(r) {
			continue
		}
		if h != "" && r.Handle != h {
			continue
		}
		if r.lease.Incarnation.Same(f.Process) {
			return &recs[i], nil
		}
	}
	return nil, nil
}

// OperatorGate is Env.OperatorGate on the default state directory. It needs
// no Rex or amq binary: a refusal must not wait on, or be hidden by, a missing
// dependency.
func OperatorGate(getenv func(string) string, self core.SelfReads) error {
	e, fence, err := guardEnv()
	if err != nil {
		return err
	}
	if fence != nil && (self == core.NoSelfReads || e.Store.P.Home == "") {
		// Rule 0, before any state directory is read: a command under a
		// launch is the execution plane's. Only an Epic's own agent reading
		// its own Epic is admitted beside it (OperatorGate), and that read
		// needs the records the state directory holds.
		return executionFenceRefused(*fence)
	}
	return e.OperatorGate(getenv, self)
}

// epicMember reports whether rec is a live agent of an Epic, placed in its
// session: its lead or any agent working in it (an architect, a reviewer,
// an implementer), never a personal agent or a consultant, and never one
// in a Hub's session.
func (e Env) epicMember(rec agent) (bool, error) {
	if !rec.Live() || !placed(rec) || core.IsPersonal(rec.Role) || rec.Role == core.ConsultantRole {
		return false, nil
	}
	pol, hasPol, err := e.Store.SessionPolicy(rec.SessionID)
	if err != nil || hasPol && pol.Hub() {
		return false, err
	}
	if hasPol && pol.Epic() {
		return true, nil
	}
	_, hasLC, err := e.Store.EpicLifecycle(rec.SessionID)
	return hasLC, err
}

const operatorGuardHint = "this command is for the user, their personal agent, or a top-level agent they started; an agent working in an Epic asks its lead instead"

func operatorRefused(reason, format string, a ...any) *fault.Error {
	return guardRefused(reason, operatorGuardHint, format, a...)
}

func operatorRetiredDelegated(rec agent) error {
	return operatorRefused(GuardDelegated, "an earlier version recorded %s in the execution plane, and such a record never becomes the Operator's", rec.Handle)
}

func operatorUnder(rec agent) error {
	return operatorRefused(GuardOperatorOnly, "the Operator runs under no other agent, and this command runs under %s (%s)", rec.Handle, whoIs(rec))
}
