package app

import (
	"errors"
	"fmt"
	"os"
	"slices"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/fsutil"
)

// The Operator is the one principal that runs an Epic's lifecycle (epic
// open, close, revive) and changes a Hub's Epics (amend, materialize, hub
// send, reply). Reading them is the Reader's, below. It is a positive
// allowlist, failing closed: everything it does not name is refused,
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
//     outside any agent's pane; never in the delegated lane (laneMarker),
//     and with no live agent above it. Harness tells the two apart: a
//     harness that names no session of its own is found in the process tree
//     (harnessAncestor), so its command is never taken for the user's.
//
// A record in the delegated lane is refused under every rule. A marker the
// environment holds is not the record: a live personal agent that inherited
// one stays personal.
//
// It is decided from the adapter's records, the environment's session and
// lane variable, and this process's ancestors alone, before any Rex
// or amq I/O, so the refusal of a caller is the same inside Rex and out,
// and does not wait on, or hide behind, a missing dependency. Nothing reads
// the command line.
//
// A Reader is who may read a Hub's Epics: the Operator, or the user's own
// background job (backgroundJob: a LaunchAgent's `me work sync`), which
// rule 3 refuses for its lane alone. The job reads as the user does and
// changes no record of an Epic's or a Hub's: no Reader is an Operator (they are two types), and every
// command that writes, mails, or rings resolves an Operator.

// Operator is a caller the allowlist admits.
type Operator struct {
	// Agent is the live agent the command runs as (rules 1 and 2); nil for
	// the user (rule 3).
	Agent *agent
	// Harness is the kind of the harness no hook adopted that runs the
	// command (a Desktop app's agent, a headless session); "" for none.
	Harness core.Kind
	// Loc is Agent's pane, or the Rex pane the user runs in (Block "" outside
	// Rex; Server is REX_SERVER, "" when unset).
	Loc Location
}

// User reports whether the Operator is the user: their shell, or a program
// they run (the WeChat bridge), with no agent and no harness above it.
func (o Operator) User() bool { return o.Agent == nil && o.Harness == "" }

// Personal reports whether the Operator is a personal agent, whose scope is
// its own Hub's (or session's) links.
func (o Operator) Personal() bool { return o.Agent != nil && o.Agent.Role == core.PersonalRole }

// By is who the Operator is in a grant's relayed_by: the agent's handle, an
// external harness's kind, or core.UserHandle.
func (o Operator) By() core.Handle {
	switch {
	case o.Agent != nil:
		return o.Agent.Handle
	case o.Harness != "":
		return core.Handle(o.Harness)
	}
	return core.UserHandle
}

// GrantRole is how a grant names the Operator that relayed it.
func (o Operator) GrantRole() string {
	switch {
	case o.Personal():
		return core.GrantRolePersonal
	case o.Agent != nil, o.Harness != "":
		return core.GrantRoleInteractive
	}
	return core.GrantRoleUser
}

// Reader is a caller that may read a Hub's Epics: an Operator, as
// Reader(op), or the user's background job, whose Agent is nil and Harness
// "" as the user's are. Nothing turns one back into an Operator.
type Reader struct {
	Agent   *agent
	Harness core.Kind
	Loc     Location
}

// Personal reports whether the Reader is a personal agent, whose scope is
// its own Hub's (or session's) links.
func (r Reader) Personal() bool { return r.Agent != nil && r.Agent.Role == core.PersonalRole }

// GuardOperatorOnly is the details.reason of a caller the Operator
// allowlist does not admit.
const GuardOperatorOnly = "operator_only"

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
}

// whoRuns identifies the caller from getenv, the records, and the process
// tree. The command is the nearest adopted session's the environment names
// (as Caller decides, with its incarnation checked), else REX_BLOCK's live
// agent, whose process it must run under just the same (verifiedInBlock);
// a harness session no hook adopted is no agent, and refused in a
// live agent's pane (a worker's nested `claude -p`). A Claude Code
// background job with no record is refused: no pane shows it.
func (e Env) whoRuns(getenv func(string) string) (runner, error) {
	recs, err := e.agents()
	if err != nil {
		return runner{}, err
	}
	ancestors, err := e.ancestors()
	if err != nil {
		return runner{}, fmt.Errorf("tell which agent runs this command: %w", err)
	}
	r := runner{loc: Location{Server: getenv("REX_SERVER"), Block: getenv("REX_BLOCK")}, deep: len(ancestors) >= maxAncestors}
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
	} else if r.harness == "" {
		// No session variable names a harness, and one may still run the
		// command: its tool shell can drop the variable (env -i).
		if _, kind, ok := harnessAncestor(ancestors); ok {
			r.harness = kind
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
		sameSelf := r.rec != nil && f.Handle == r.rec.Handle && f.Role == r.rec.Role && (!f.Delegated || r.rec.Delegated)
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
func (e Env) operatorOf(r runner, getenv func(string) string) (Operator, error) {
	if r.deep {
		return Operator{}, operatorRefused(GuardOperatorOnly, "this command runs at least %d processes deep, too deep to tell which agent started it", maxAncestors)
	}
	if r.rec == nil {
		if len(r.others) > 0 {
			return Operator{}, operatorUnder(r.others[0])
		}
		if m := laneMarker(getenv); m != "" {
			return Operator{}, operatorRefused(GuardDelegated, "an Epic's operator is in the personal lane, and this command runs in the delegated lane (%s)", m)
		}
		return Operator{Harness: r.harness, Loc: r.loc}, nil
	}
	rec := *r.rec
	if rec.Role == core.PersonalRole {
		for _, a := range r.others {
			if same, err := e.sameHub(rec, a); err != nil {
				return Operator{}, err
			} else if a.Role != core.PersonalRole || !same {
				return Operator{}, operatorUnder(a)
			}
		}
		if rec.Delegated {
			return Operator{}, operatorDelegated(rec)
		}
		return Operator{Agent: &rec, Loc: r.loc}, nil
	}
	if err := e.standalone(rec); err != nil {
		return Operator{}, err
	}
	if len(r.others) > 0 {
		return Operator{}, operatorUnder(r.others[0])
	}
	if rec.Delegated {
		return Operator{}, operatorDelegated(rec)
	}
	if m := laneMarker(getenv); m != "" {
		return Operator{}, operatorRefused(GuardDelegated, "an Epic's operator is in the personal lane, and this command runs in the delegated lane (%s)", m)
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
		return operatorRefused(GuardOperatorOnly, "an Epic's operator is the user, a personal agent, or a top-level agent of no role, and %s is %s", rec.Handle, whoIs(rec))
	case rec.Parent != "" || rec.Depth > 0 || rec.Launched:
		return operatorRefused(GuardOperatorOnly, "an Epic's operator is an agent the user started, and %s was launched or summoned", rec.Handle)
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
	return e.operatorOf(r, getenv)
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

// readerOf is r as a Reader: an Operator, else the user's background job.
// Every other caller gets the Operator's refusal, unchanged.
func (e Env) readerOf(r runner, getenv func(string) string) (Reader, error) {
	op, err := e.operatorOf(r, getenv)
	if err == nil {
		return Reader(op), nil
	}
	if r.rec == nil && e.backgroundJob(getenv) {
		return Reader{Loc: r.loc}, nil
	}
	return Reader{}, err
}

// backgroundJob reports whether the command is a job the user's own
// background launcher (a LaunchAgent) started: in the delegated lane, which
// every such launcher exports, and admitted by the producer gate, so no
// harness session, live agent, harness process, or consult is it or runs
// above it. A caller that gate cannot tell is none.
func (e Env) backgroundJob(getenv func(string) string) bool {
	return laneMarker(getenv) != "" && e.ProducerGate(getenv) == nil
}

// ResolveReader is the Reader that runs the command whose environment
// getenv reads, or the guard_denied refusal (exit 6) of a caller that is
// none. Only a command that changes nothing may ask for it.
func (e Env) ResolveReader(getenv func(string) string) (Reader, error) {
	if err := e.fenceConsult(); err != nil {
		return Reader{}, err
	}
	r, err := e.whoRuns(getenv)
	if err != nil {
		return Reader{}, err
	}
	return e.readerOf(r, getenv)
}

// OperatorGate admits an Operator (ResolveOperator). Every other caller is
// refused with guard_denied.
func (e Env) OperatorGate(getenv func(string) string) error {
	_, err := e.ResolveOperator(getenv)
	return err
}

// ReaderGate admits a Reader (ResolveReader) and, as self says, an Epic's
// own lead or any live agent of it, whose command then reads its own
// session only. Every other caller is refused with guard_denied.
func (e Env) ReaderGate(getenv func(string) string, self core.SelfReads) error {
	if err := e.fenceConsult(); err != nil {
		return err
	}
	r, err := e.whoRuns(getenv)
	if err != nil {
		return err
	}
	_, readErr := e.readerOf(r, getenv)
	if readErr == nil || self == core.NoSelfReads || r.rec == nil || r.deep {
		return readErr
	}
	admit := e.sessionLead
	if self == core.MemberSelfReads {
		admit = e.epicMember
	}
	if ok, err := admit(*r.rec); err != nil || ok {
		return err
	}
	return readErr
}

// OperatorGate is Env.OperatorGate on the default state directory. Like
// HumanGate it needs no Rex or amq binary.
func OperatorGate(getenv func(string) string) error {
	e, err := guardEnv(GuardOperatorOnly, operatorGuardHint)
	if err != nil {
		return err
	}
	return e.OperatorGate(getenv)
}

// ReaderGate is Env.ReaderGate on the default state directory. Like
// HumanGate it needs no Rex or amq binary.
func ReaderGate(getenv func(string) string, self core.SelfReads) error {
	e, err := guardEnv(GuardOperatorOnly, operatorGuardHint)
	if err != nil {
		return err
	}
	return e.ReaderGate(getenv, self)
}

// epicMember reports whether rec is a live agent of an Epic, placed in its
// session: its lead or any agent working in it (an architect, a reviewer,
// an implementer), never a personal agent or a consultant, and never one
// in a Hub's session.
func (e Env) epicMember(rec agent) (bool, error) {
	if !rec.Live() || !placed(rec) || rec.Role == core.PersonalRole || rec.Role == core.ConsultantRole {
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

const operatorGuardHint = "an Epic is operated by the user, their personal agent, or a top-level agent they started; an agent working in an Epic asks its lead instead"

func operatorRefused(reason, format string, a ...any) *fault.Error {
	return guardRefused(reason, operatorGuardHint, format, a...)
}

func operatorUnder(rec agent) error {
	return operatorRefused(GuardOperatorOnly, "an Epic's operator runs under no other agent, and this command runs under %s (%s)", rec.Handle, whoIs(rec))
}

func operatorDelegated(rec agent) error {
	return operatorRefused(GuardDelegated, "an Epic's operator is in the personal lane, and %s is recorded in the delegated lane", rec.Handle)
}
