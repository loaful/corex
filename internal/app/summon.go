package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/crew"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
	"github.com/loaful/corex/internal/transcript"
	"github.com/loaful/corex/internal/trust"
)

// Summon on send (core/summon.go for the guards): an agent addresses a peer
// by handle or role; the adapter delivers to a live one, resumes a departed
// one of this session in a tab of its own, or starts one, then
// delivers. Mail goes out first in every case that has a mailbox, so a
// failed resume or start leaves it waiting. A launch carries a token in its
// environment (SummonEnv); the adoption that sees it takes the lineage, and
// until then the token reserves a place in the session's cap.

// SummonEnv is the environment variable a launched agent carries.
const SummonEnv = "COREX_SUMMON"

// SummonRequest is what the summoner asks.
type SummonRequest struct {
	Target  string // a handle or a role
	Kind    string // an amq message kind; requests may summon
	Subject string
	Body    string
	// Grant is the user's grant file the brief cites, Asked the user's own
	// words asking for a new agent (self-attested, logged); starting a new
	// agent needs one of them. Neither is verified here.
	Grant, Asked string
	// Harness overrides the role's default harness for a start; for a role
	// target it also passes over any agent of the role on another harness.
	Harness string
	// Cwd is the working directory of a started agent (a Slice worktree);
	// empty means the caller's. A resume keeps the departed agent's own.
	Cwd string
	// Split opens a launched agent in a pane beside the caller, which the
	// human asked for, instead of the default, a tab of its own.
	Split bool
	// Council fans a read-only role out to one seat per harness in its
	// routing (council.go): only for a read-only role, never with Harness.
	Council bool
	// DryRun resolves the target and runs the guards, then reports what
	// would happen: no mail, no reservation, no pane. The trust preflight,
	// which may grant a project under a declared root, does not run.
	DryRun bool
}

// SummonResult is what happened. Block is set when an agent was launched
// (resume or start): the caller awaits its adoption and then delivers.
type SummonResult struct {
	Action  string        `json:"action"` // deliver, resume, start, refused
	Handles []core.Handle `json:"handles,omitempty"`
	Block   string        `json:"block,omitempty"`
	Label   string        `json:"label,omitempty"`
	Token   string        `json:"-"`
	Reason  string        `json:"reason,omitempty"`
	Parent  core.Handle   `json:"parent,omitempty"`
	Depth   int           `json:"depth"`
	Mailed  bool          `json:"mailed"` // the message is in a mailbox already
	// AgentSessionID and Cwd are the reached agent's: the agent session its
	// handle runs as, or last ran as, and the directory it runs in (a launch's
	// directory until its adoption reports one). A start has no session until
	// it is adopted (Adopted).
	AgentSessionID string `json:"agent_session_id,omitempty"`
	Cwd            string `json:"cwd,omitempty"`
	// Harness is the CLI a start launched; Passed names each default
	// harness it passed over, and why (not installed, unapproved_hooks, …).
	Harness core.Kind `json:"harness,omitempty"`
	Passed  []string  `json:"passed_over,omitempty"`
	// Seats is a council's outcome, one per harness of the role's routing.
	Seats []SeatResult `json:"seats,omitempty"`
	// DryRun marks a preview: Action is what would happen, nothing did.
	DryRun bool `json:"dry_run,omitempty"`
	// brief is the body a council mailed, which AwaitCouncil mails again to
	// each seat adopted after its start.
	brief string
}

// Summon resolves r.Target in the caller's session and acts.
func (e Env) Summon(ctx context.Context, loc Location, r SummonRequest) (SummonResult, error) {
	caller, ok, err := e.agentIn(loc)
	if err != nil {
		return SummonResult{}, err
	}
	if !ok || !caller.Live() {
		return SummonResult{}, errors.New("no AMQ identity for this pane, so nothing can summon")
	}
	if r.Kind == "" {
		r.Kind = "question"
	}
	// Before any mail or pane: a refused summoner leaves nothing behind.
	if g, err := e.guardSummoner(caller); err != nil {
		return SummonResult{}, err
	} else if g.Refused {
		res := SummonResult{Action: "refused", Reason: g.Reason, Parent: caller.Handle, Depth: caller.Depth + 1, DryRun: r.DryRun}
		e.summonLog(caller, r, res)
		return res, nil
	}
	// A target is a handle, or a role in the form adoption records it.
	target, isHandle := r.Target, core.LooksLikeHandle(r.Target)
	if !isHandle {
		if target = core.Role(r.Target); target == "" {
			return SummonResult{}, fmt.Errorf("%q is neither a handle (<kind>-<NN>) nor a role", r.Target)
		}
	}
	// A dry run takes every real decision on this copy of the Env, whose
	// trust preflight only reads, and stops before it reserves, mails, or
	// launches.
	e.preview = r.DryRun
	if r.Council {
		return e.council(ctx, loc, caller, r, target)
	}
	s, err := e.FindSession(ctx, loc.Block)
	if err != nil {
		return SummonResult{}, err
	}
	recs, err := e.agents()
	if err != nil {
		return SummonResult{}, err
	}
	// An Epic's lead of a read-only role seats peers of its role one at a
	// time as well as by --council (core.GuardSummon). In its own directory
	// it holds its own harness's seat (self), as in a council: that harness
	// is never started or resumed there beside it.
	lead, err := e.leadSeats(caller, target, isHandle)
	if err != nil {
		return SummonResult{}, err
	}
	self := lead && (r.Cwd == "" || sameDir(r.Cwd, caller.Cwd))
	var live []agent
	var departed *agent
	for i, rec := range recs {
		if rec.Handle == caller.Handle || !matches(rec, target, isHandle) {
			continue // nobody summons themselves
		}
		if self && !rec.Live() && rec.Kind == caller.Kind {
			// A resume would run where this seat ran: in the lead's
			// directory, or nowhere known, it is not resumed for the seat
			// the lead holds.
			if d := e.resumeDir(ctx, rec); d == "" || sameDir(d, caller.Cwd) {
				continue
			}
		}
		// An explicit --harness for a role asks for that CLI: a peer of the
		// role on another one, departed or live and stuck, never stands in
		// for it (a handle is the agent it names, whatever --harness says).
		// With --cwd nobody stands in anyway, and every live peer of the role
		// still counts for the guard against sharing a directory.
		if !isHandle && r.Harness != "" && r.Cwd == "" && string(rec.Kind) != r.Harness {
			continue
		}
		switch {
		case rec.Live() && s.holds(rec):
			live = append(live, rec)
		case !rec.Live() && s.recorded(rec) && (departed == nil || rec.adoptedAt().After(departed.adoptedAt())):
			departed = &recs[i]
		}
	}
	res := SummonResult{Parent: caller.Handle, Depth: caller.Depth + 1, DryRun: r.DryRun}
	if r.Split && ownTabTarget(recs, target, isHandle) {
		res.Action, res.Reason = "refused", "a personal agent never shares a worker's tab: it runs in a tab of its own, so summon it without --split"
		e.summonLog(caller, r, res)
		return res, nil
	}
	var busy []core.Kind
	if r.Cwd != "" {
		// --cwd always means a new agent in that directory: a live one would get
		// the mail in its own directory and a departed one would resume in its
		// own, so neither may silently stand in. A second agent of a live role
		// starts, unless the live one already works in that directory.
		switch {
		case isHandle:
			res.Action, res.Reason = "refused", "--cwd starts a new agent for a role; "+r.Target+" names an existing agent, which keeps its own directory"
			e.summonLog(caller, r, res)
			return res, nil
		}
		// A read-only role (core.ReadOnly) only reads the checkout, so seats
		// on distinct harnesses may share it (a council): only a second live
		// seat of the same harness there is refused, and a start that names
		// no harness passes over the harnesses already seated (busy).
		for _, rec := range live {
			if !sameDir(rec.Cwd, r.Cwd) {
				continue
			}
			if core.ReadOnly(target) && (r.Harness == "" || string(rec.Kind) != r.Harness) {
				busy = append(busy, rec.Kind)
				continue
			}
			if core.ReadOnly(target) {
				res.Action, res.Reason = "refused", fmt.Sprintf("a live %s on %s (%s) already works in %s; name another harness with --harness for another seat", target, rec.Kind, rec.Handle, r.Cwd)
			} else {
				res.Action, res.Reason = "refused", fmt.Sprintf("a live %s (%s) already works in %s; two agents of one role in one directory would edit the same files", target, rec.Handle, r.Cwd)
			}
			e.summonLog(caller, r, res)
			return res, nil
		}
		live, departed = nil, nil // a second agent of the role, in its own directory or seat
	}
	if self && r.Harness == "" {
		busy = append(busy, caller.Kind)
	}
	if len(live) > 1 {
		names := make([]string, len(live))
		for i, rec := range live {
			names[i] = string(rec.Handle)
		}
		res.Action, res.Reason = "refused", fmt.Sprintf("%d live %s agents (%s) would all get this; name one by handle, or pass --cwd to start a new one", len(live), target, strings.Join(names, ", "))
		e.summonLog(caller, r, res)
		return res, nil
	}
	if len(live) > 0 {
		for _, rec := range live {
			if !r.DryRun {
				if err := e.mailAs(ctx, caller.Handle, rec.Handle, r.Kind, r.Subject, r.Body); err != nil {
					return res, err
				}
			}
			res.Handles = append(res.Handles, rec.Handle)
			res.AgentSessionID, res.Cwd = rec.Session(), rec.Cwd
		}
		res.Action, res.Mailed = "deliver", !r.DryRun
		if r.DryRun {
			return res, nil
		}
		if isHandle && len(live) == 1 {
			e.reapOrphanResumeForLiveHandle(ctx, caller, s, live[0].Handle)
		}
		e.summonLog(caller, r, res)
		return res, nil
	}
	var claim *seatClaim
	if lead {
		// Checked here so a refusal mails nobody, and again under the lock
		// in reserve, where the seat is claimed.
		claim = &seatClaim{role: target, seen: map[core.Handle]bool{}}
		for _, rec := range recs {
			if rec.Live() && s.holds(rec) && rec.Role == target {
				claim.seen[rec.Handle] = true
			}
		}
		if reason, err := e.seatTaken(s, recs, *claim); err != nil {
			return res, err
		} else if reason != "" {
			res.Action, res.Reason = "refused", reason
			e.summonLog(caller, r, res)
			return res, nil
		}
	}
	if self && departed == nil && r.Harness == string(caller.Kind) {
		res.Action, res.Reason = "refused", fmt.Sprintf("%s holds the %s seat of %s in %s itself; name another harness with --harness for another seat, or another directory with --cwd", caller.Handle, caller.Kind, target, caller.Cwd)
		e.summonLog(caller, r, res)
		return res, nil
	}
	mailDeparted := func() error {
		if departed == nil {
			return nil
		}
		if !r.DryRun {
			if err := e.mailAs(ctx, caller.Handle, departed.Handle, r.Kind, r.Subject, r.Body); err != nil {
				return err
			}
		}
		res.Mailed = !r.DryRun
		res.Handles = []core.Handle{departed.Handle}
		res.AgentSessionID, res.Cwd = departed.Session(), departed.Cwd
		return nil
	}
	// A departed agent's mailbox waits for a resume whatever the guards
	// say, so it is mailed first; a lead's seat is claimed first (reserve),
	// so a refused claim mails nobody.
	if claim == nil {
		if err := mailDeparted(); err != nil {
			return res, err
		}
	}
	chain, complete := e.chain(recs, caller)
	if !complete {
		res.Action, res.Reason = "refused", "your summon chain cannot be checked: an agent that summoned you is no longer recorded, so no new agent is started or resumed"
		return e.refused(caller, r, res, departed)
	}
	// The guards and the reservation, together under the lifecycle lock:
	// two summoners racing the cap both see the other's reservation.
	tokens, err := e.reserve(ctx, caller, s, r.Kind, chain, target, []*agent{departed}, lead, claim, r.DryRun)
	if err != nil {
		var liveNow errAlreadyLive
		if errors.As(err, &liveNow) {
			res.Action = "deliver"
			res.Handles = []core.Handle{liveNow.agent.Handle}
			res.AgentSessionID, res.Cwd = liveNow.agent.Session(), liveNow.agent.Cwd
			res.Mailed = !r.DryRun
			if !r.DryRun {
				e.summonLog(caller, r, res)
			}
			return res, nil
		}
		var refusal core.SummonCheck
		if errors.As(err, &refusal) {
			res.Action, res.Reason = "refused", refusal.Reason
			return e.refused(caller, r, res, departed)
		}
		return res, err
	}
	if !r.DryRun {
		res.Token = tokens[0]
	}
	if claim != nil {
		if err := mailDeparted(); err != nil {
			e.dropToken(res.Token)
			return res, err
		}
	}
	if departed != nil {
		return e.resume(ctx, caller, s, r, *departed, res)
	}
	return e.start(ctx, caller, s, r, target, busy, lead, res)
}

// seatClaim is a lead's single seat of its own role (leadSeats): the seat
// was chosen against seen, the live agents of role in the session then.
type seatClaim struct {
	role string
	seen map[core.Handle]bool
}

// seatTaken is why c can no longer be claimed in s, or "": a launch of the
// role is pending (a startup that timed out, a trust screen; one summoned
// by the role or by the handle of an agent of it, by anyone, since a resume
// keeps its own lineage), so a retry would open a second pane for its
// seat; or an agent of the role was adopted since the seat was chosen.
func (e Env) seatTaken(s Session, recs []agent, c seatClaim) (string, error) {
	targets := map[string]bool{c.role: true}
	for _, rec := range recs {
		if rec.Role == c.role && s.recorded(rec) {
			targets[string(rec.Handle)] = true
		}
	}
	n, err := e.Store.PendingSummonsFor(s.id, targets, e.Now())
	if err != nil {
		return "", err
	}
	if n > 0 {
		return fmt.Sprintf("%d %s seat(s) are not adopted yet; wait for the adoption, or close the pane and wait %s for its reservation to lapse, before seating another", n, c.role, store.PendingSummonFor), nil
	}
	for _, rec := range recs {
		if rec.Live() && s.holds(rec) && rec.Role == c.role && !c.seen[rec.Handle] {
			return fmt.Sprintf("%s, a %s on %s, was adopted while this seat was chosen; summon again to seat beside it", rec.Handle, c.role, rec.Kind), nil
		}
	}
	return "", nil
}

// leadSeats reports whether caller summons a peer of its own read-only role
// (core.ReadOnly) as its Epic's lead (sessionLead): a seat beside it, which
// core.GuardSummon does not count as a cycle.
func (e Env) leadSeats(caller agent, target string, isHandle bool) (bool, error) {
	if isHandle || caller.Role != target || !core.ReadOnly(target) {
		return false, nil
	}
	return e.sessionLead(caller)
}

// guardSummoner refuses a summoner by its role (core.GuardSummoner) and by
// its session (core.GuardHubSummoner): a personal agent, or any agent of a
// Hub session (its policy, or a live personal agent in it).
func (e Env) guardSummoner(caller agent) (core.SummonCheck, error) {
	if g := core.GuardSummoner(caller.Role); g.Refused {
		return g, nil
	}
	recs, err := e.agents()
	if err != nil {
		return core.SummonCheck{}, err
	}
	f, _, err := e.sessionFacts(caller.sessionKey(), recs, caller.Handle)
	if err != nil {
		return core.SummonCheck{}, err
	}
	return core.GuardHubSummoner(f.Hub()), nil
}

func (e Env) refused(caller agent, r SummonRequest, res SummonResult, departed *agent) (SummonResult, error) {
	if departed != nil && res.Mailed {
		res.Reason += "; the message waits in " + string(departed.Handle) + "'s mailbox for a resume"
	}
	e.summonLog(caller, r, res)
	return res, nil
}

// ownTabTarget reports whether target names an agent that never shares a
// worker's tab, one of no crew (RoleCaps): such a role, or a handle whose
// record, live or departed, has one.
func ownTabTarget(recs []agent, target string, isHandle bool) bool {
	if !isHandle {
		return !core.RoleCaps(target).Crew()
	}
	for _, rec := range recs {
		if string(rec.Handle) == target && !core.RoleCaps(rec.Role).Crew() {
			return true
		}
	}
	return false
}

// matches reports whether rec is addressed by target: its handle, or its
// role (in adoption's canonical form).
func matches(rec agent, target string, isHandle bool) bool {
	if isHandle {
		return string(rec.Handle) == target
	}
	return rec.Role != "" && rec.Role == target
}

// chain is the summon chain from the user's agent down to rec, rec last.
// complete is false when an ancestor is no longer recorded (collected after
// its seven days), so the chain cannot be proven.
func (e Env) chain(recs []agent, rec agent) (chain []core.Peer, complete bool) {
	byHandle := map[core.Handle]agent{}
	for _, r := range recs {
		byHandle[r.Handle] = r
	}
	cur := rec
	for len(chain) < 64 {
		chain = append([]core.Peer{peerOf(cur)}, chain...)
		if cur.Parent == "" {
			return chain, true
		}
		next, ok := byHandle[cur.Parent]
		if !ok {
			return chain, false
		}
		cur = next
	}
	return chain, false
}

// errAlreadyLive reports that a departed agent planned for resume became live
// in the session before reserve or launchLocked acquired LockLifecycle.
type errAlreadyLive struct{ agent agent }

func (e errAlreadyLive) Error() string {
	return fmt.Sprintf("%s was adopted while this summon was planned", e.agent.Handle)
}

type staleResume struct {
	token  string
	summon store.Summon
}

// reserve runs the guards against the session's live agents plus its
// pending launches, reaps any prior unadopted resume pane and stale token for
// the same departed handle(s) on retry, and on success writes one summon per
// launch under a fresh token, which reserves a place until adoption consumes
// it or it expires. Each launch is a resume of the departed agent it names, or
// a start (nil); either all of them fit the cap or none is reserved. lead says
// the caller is its Epic's lead seating peers of its own read-only role, a
// council or one seat (leadSeats, core.GuardSummon); claim, for one seat, is
// checked here, so of two such summons racing only the first to reserve claims
// it (seatTaken).
func (e Env) reserve(ctx context.Context, caller agent, s Session, kind string, chain []core.Peer, target string, launches []*agent, lead bool, claim *seatClaim, dry bool) ([]string, error) {
	unlock, err := e.Store.LockLifecycle(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	// Adoption can commit a record and remove its pending token after the
	// caller's layout snapshot. Count against a layout read under the same lock.
	s, err = e.loadSession(ctx, s.server, s.id)
	if err != nil {
		return nil, err
	}
	recs, err := e.agents()
	if err != nil {
		return nil, err
	}
	// Again under the lock: a join that made the session a Hub's since
	// the plan was read must not let a launch through.
	if g, err := e.guardSummoner(caller); err != nil {
		return nil, err
	} else if g.Refused {
		return nil, g
	}
	now := e.Now()
	allSummons, err := e.Store.Summons(s.id)
	if err != nil {
		return nil, err
	}
	// If a departed agent planned for resume adopted before we took the lock,
	// never close its pane or launch a duplicate. (For claim != nil, seatTaken
	// handles newly adopted seats below without mailing.)
	if claim == nil {
		byHandle := make(map[core.Handle]agent, len(recs))
		for _, rec := range recs {
			byHandle[rec.Handle] = rec
		}
		for _, departed := range launches {
			if departed == nil {
				continue
			}
			if cur, ok := byHandle[departed.Handle]; ok && cur.Live() && s.holds(cur) {
				if !dry {
					e.reapOrphanResumeTokens(ctx, caller, s, recs, allSummons, departed.Handle, now)
				}
				return nil, errAlreadyLive{agent: cur}
			}
		}
	}
	stale, inFlight, stalePending := planResumeCleanup(allSummons, s.server, launches, now, claim != nil)
	live := 0
	for _, rec := range recs {
		// Only a crew member takes a worker's place.
		if rec.Live() && s.holds(rec) && core.RoleCaps(rec.Role).Crew() {
			live++
		}
	}
	pending := 0
	for _, sm := range allSummons {
		if !sm.Expired(now) && core.RoleCaps(sm.For).Crew() {
			pending++
		}
	}
	effectivePending := pending - stalePending
	if g := core.GuardSummon(kind, chain, caller.Depth, target, live+effectivePending, lead); g.Refused {
		return nil, g
	}
	if claim != nil {
		if reason, err := e.seatTaken(s, recs, *claim); err != nil {
			return nil, err
		} else if reason != "" {
			return nil, core.SummonCheck{Refused: true, Reason: reason}
		}
	}
	if inFlight != "" {
		return nil, core.SummonCheck{Refused: true, Reason: fmt.Sprintf("a resume of %s is already in progress; wait for its adoption or %s for its reservation to lapse", inFlight, store.PendingSummonFor)}
	}
	if live+effectivePending+len(launches) > core.SummonCap {
		return nil, core.SummonCheck{Refused: true, Reason: fmt.Sprintf("%d new agents would take the session past its cap of %d: it already holds %d live agents and pending launches; deliver to the live ones or wait for one to finish", len(launches), core.SummonCap, live+effectivePending)}
	}
	if dry {
		return nil, nil
	}
	for _, st := range stale {
		if err := e.reapStaleResume(ctx, caller, s, recs, st); err != nil {
			return nil, err
		}
	}
	var tokens []string
	for _, departed := range launches {
		token, err := newToken()
		if err == nil {
			sm := store.Summon{Parent: caller.Handle, Depth: caller.Depth + 1, For: target, Server: s.server, Session: s.id, At: now}
			if departed != nil {
				// A resumed agent keeps its own lineage; the token only holds its place.
				sm.Parent, sm.Depth, sm.Resume = departed.Parent, departed.Depth, departed.Handle
			}
			err = e.Store.PutSummon(token, sm)
		}
		if err != nil {
			e.release(tokens)
			return nil, err
		}
		tokens = append(tokens, token)
	}
	return tokens, nil
}

// planResumeCleanup scans allSummons for tokens resuming any departed handle
// in launches on server. For lead single-seat claims (expiredOnly == true),
// non-expired tokens are left to seatTaken; otherwise any already-launched
// (Block != "") or expired token is marked stale to reap, while a non-expired
// unlaunched token (Block == "") reports an in-flight resume collision.
func planResumeCleanup(allSummons map[string]store.Summon, server string, launches []*agent, now time.Time, expiredOnly bool) (stale []staleResume, inFlight core.Handle, stalePending int) {
	if len(allSummons) == 0 {
		return nil, "", 0
	}
	keys := make([]string, 0, len(allSummons))
	for k := range allSummons {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	seen := map[string]bool{}
	for _, departed := range launches {
		if departed == nil {
			continue
		}
		for _, tok := range keys {
			if seen[tok] {
				continue
			}
			sm := allSummons[tok]
			if !sm.Resumes(departed.Handle) {
				continue
			}
			if sm.Server != "" && sm.Server != server {
				continue
			}
			expired := sm.Expired(now)
			if expiredOnly && !expired {
				continue
			}
			if !expired && sm.Block == "" {
				return nil, departed.Handle, 0
			}
			seen[tok] = true
			stale = append(stale, staleResume{token: tok, summon: sm})
			if !expired && core.RoleCaps(sm.For).Crew() {
				stalePending++
			}
		}
	}
	return stale, "", stalePending
}

// isOrphanResumeEligible reports whether sm is an orphan resume token for h in
// server that may be reaped once h is live: non-expired unlaunched reservations
// (Block == "") stay intact so an in-flight summoner cannot race a second launch.
func isOrphanResumeEligible(sm store.Summon, h core.Handle, server string, now time.Time) bool {
	if !sm.Resumes(h) || (sm.Server != "" && sm.Server != server) {
		return false
	}
	return sm.Block != "" || sm.Expired(now)
}

// reapOrphanResumeForLiveHandle cleans up same-session orphan resume tokens
// and their unadopted launch panes on explicit live-handle delivery. It checks
// the store first so live deliveries with no eligible orphan token take no lock
// and make no Rex call; when one exists, it refreshes placement under
// LockLifecycle and reuses reapOrphanResumeTokens, logging any error as
// best-effort.
func (e Env) reapOrphanResumeForLiveHandle(ctx context.Context, caller agent, s Session, h core.Handle) {
	allSummons, err := e.Store.Summons(s.id)
	if err != nil {
		fmt.Fprintf(Diagnostics, "read summon tokens for %s: %v\n", h, err)
		return
	}
	now := e.Now()
	hasOrphan := false
	for _, sm := range allSummons {
		if isOrphanResumeEligible(sm, h, s.server, now) {
			hasOrphan = true
			break
		}
	}
	if !hasOrphan {
		return
	}
	unlock, err := e.Store.LockLifecycle(ctx)
	if err != nil {
		fmt.Fprintf(Diagnostics, "lock lifecycle to reap orphan resume of %s: %v\n", h, err)
		return
	}
	defer unlock()
	s, err = e.loadSession(ctx, s.server, s.id)
	if err != nil {
		fmt.Fprintf(Diagnostics, "refresh session to reap orphan resume of %s: %v\n", h, err)
		return
	}
	recs, err := e.agents()
	if err != nil {
		fmt.Fprintf(Diagnostics, "read agents to reap orphan resume of %s: %v\n", h, err)
		return
	}
	if !slices.ContainsFunc(recs, func(rec agent) bool { return rec.Handle == h && rec.Live() && s.holds(rec) }) {
		return
	}
	allSummons, err = e.Store.Summons(s.id)
	if err != nil {
		fmt.Fprintf(Diagnostics, "reread summon tokens for %s: %v\n", h, err)
		return
	}
	e.reapOrphanResumeTokens(ctx, caller, s, recs, allSummons, h, e.Now())
}

// reapOrphanResumeTokens cleans up launched or expired summon tokens for a
// handle that is already live in s: non-expired unlaunched reservations
// (Block == "") are preserved for their in-flight summoner, and any unadopted
// launch pane is closed via reapStaleResume (which leaves panes holding live
// or adopted agents untouched). Cleanup failures are logged rather than failing
// the live delivery.
func (e Env) reapOrphanResumeTokens(ctx context.Context, caller agent, s Session, recs []agent, allSummons map[string]store.Summon, h core.Handle, now time.Time) {
	keys := make([]string, 0, len(allSummons))
	for tok := range allSummons {
		keys = append(keys, tok)
	}
	slices.Sort(keys)
	for _, tok := range keys {
		sm := allSummons[tok]
		if !isOrphanResumeEligible(sm, h, s.server, now) {
			continue
		}
		if err := e.reapStaleResume(ctx, caller, s, recs, staleResume{token: tok, summon: sm}); err != nil {
			fmt.Fprintf(Diagnostics, "reap orphan resume token %s of %s: %v\n", tok, h, err)
		}
	}
}

// reapStaleResume closes st's prior launch pane only when it is still an
// unadopted launch pane in s (never closing a pane holding a live agent, a
// pane adopted since st.summon.At, the caller's pane, or a pane outside s),
// then deletes the stale summon token. A non-ErrNotFound CloseBlock error
// aborts before deleting the token so retry does not spawn a duplicate pane.
func (e Env) reapStaleResume(ctx context.Context, caller agent, s Session, recs []agent, st staleResume) error {
	sm := st.summon
	if sm.Block != "" && !sm.At.IsZero() && (sm.Server == "" || sm.Server == s.server) && sm.Block != caller.BlockID {
		_, inSession := s.windowOf[sm.Block]
		_, occupied := liveIn(recs, s.server, sm.Block)
		if inSession && !occupied && !adoptedInBlockSince(recs, s.server, sm.Block, sm.At) {
			cctx, cancel := context.WithTimeout(ctx, retireRexFor)
			err := e.Rex.CloseBlock(cctx, sm.Block)
			cancel()
			if err != nil && !errors.Is(err, rex.ErrNotFound) {
				target := string(sm.Resume)
				if target == "" {
					target = sm.For
				}
				return fmt.Errorf("close prior unadopted resume pane %s of %s: %w", sm.Block, target, err)
			}
		}
	}
	return e.Store.DeleteSummon(st.token)
}

// adoptedInBlockSince reports whether any agent's last placement was in
// (server, block) with a lease acquired at or after since: proof that the
// pane was adopted after the summon was written, even if the token stayed on
// disk.
func adoptedInBlockSince(recs []agent, server, block string, since time.Time) bool {
	for _, r := range recs {
		if p := r.LastPlacement; p != nil && p.Server == server && p.BlockID == block && !p.AcquiredAt.Before(since) {
			return true
		}
	}
	return false
}

// dropToken gives back the reservation a summon took; a dry run took none.
func (e Env) dropToken(token string) {
	if token != "" {
		_ = e.Store.DeleteSummon(token)
	}
}

// release gives back reservations whose launches will not happen.
func (e Env) release(tokens []string) {
	for _, t := range tokens {
		_ = e.Store.DeleteSummon(t)
	}
}

func newToken() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// resume starts the departed agent's native session again in a tab of its
// own (launch), in the directory it ran in, with a fixed first prompt that
// makes it read its mailbox: a resumed session runs no start hook, so the
// prompt is what re-adopts it and delivers the waiting mail. Its record
// keeps its handle, lineage and mail. launchPlanned rechecks the guards under
// the lifecycle lock, so a refusal there (a join that made the session a
// Hub's meanwhile) is the summon's: refused, and the reservation given back.
func (e Env) resume(ctx context.Context, caller agent, s Session, r SummonRequest, departed agent, res SummonResult) (SummonResult, error) {
	p, refusal, err := e.planResume(ctx, caller, departed)
	if err != nil || refusal != "" {
		e.dropToken(res.Token)
		if err != nil {
			return res, err
		}
		res.Action, res.Reason = "refused", refusal
		if !r.DryRun {
			res.Reason += "; the message waits in " + string(departed.Handle) + "'s mailbox"
		}
		e.summonLog(caller, r, res)
		return res, nil
	}
	res.Harness = p.kind
	if r.DryRun {
		res.Action, res.Label, res.Cwd = "resume", p.label, p.cwd
		return res, nil
	}
	block, err := e.launchPlanned(ctx, caller, s, r.Split, p, res.Token)
	if err != nil {
		e.dropToken(res.Token)
		var liveNow errAlreadyLive
		if errors.As(err, &liveNow) {
			res.Action = "deliver"
			res.Handles = []core.Handle{liveNow.agent.Handle}
			res.AgentSessionID, res.Cwd = liveNow.agent.Session(), liveNow.agent.Cwd
			e.summonLog(caller, r, res)
			return res, nil
		}
		if reason, ok := launchRefusal(err); ok {
			res.Action, res.Reason = "refused", reason+"; the message waits in "+string(departed.Handle)+"'s mailbox"
			e.summonLog(caller, r, res)
			return res, nil
		}
		return res, err
	}
	res.Action, res.Block, res.Label, res.Cwd = "resume", block, p.label, p.cwd
	e.summonLog(caller, r, res)
	return res, nil
}

// errCallerGone is a launch refused because the agent that summoned it is no
// longer live: no pane opens, and a resume leaves its mail waiting.
var errCallerGone = errors.New("no longer a live agent")

// launchRefusal is the reason launchPlanned refused err's launch under the
// lifecycle lock, before any pane opened (the Hub guard, or a caller gone),
// and false for a failure.
func launchRefusal(err error) (string, bool) {
	var g core.SummonCheck
	switch {
	case errors.As(err, &g):
		return g.Reason, true
	case errors.Is(err, errCallerGone):
		return err.Error(), true
	}
	return "", false
}

// launchPlan is a launch every check has passed: what it runs, where, and
// for which role.
type launchPlan struct {
	kind       core.Kind
	role       string
	label, cwd string
	launch     core.Launch
	cmd        []string
	departed   *agent // a resume's agent; nil for a start
}

// planResume checks that departed can be resumed from outside, in the
// directory it ran in, on what it was launched on, past the preflight;
// refusal says why it cannot, err is a failure to decide.
func (e Env) planResume(ctx context.Context, caller agent, departed agent) (p launchPlan, refusal string, err error) {
	cwd := e.resumeDir(ctx, departed)
	if cwd == "" {
		return p, fmt.Sprintf("%s cannot be resumed: its working directory is not recorded and its transcript does not name one", departed.Handle), nil
	}
	bootstrap := fmt.Sprintf("Resumed by %s (summon on send): mail waits for you. Run %s mail drain --include-body and act on it.", caller.Handle, e.SelfBin)
	cmd, ok := resumeCommand(departed.Kind, departed.Session(), bootstrap)
	if !ok {
		return p, fmt.Sprintf("%s (%s) cannot be resumed from outside", departed.Handle, departed.Kind), nil
	}
	launch, err := e.resumeLaunch(cwd, departed)
	if err != nil {
		return p, fmt.Sprintf("%s cannot be resumed on what it was launched on: %v", departed.Handle, err), nil
	}
	if refusal, err := e.preflight(ctx, cwd, departed.Kind); err != nil || refusal != "" {
		return p, refusal, err
	}
	return launchPlan{kind: departed.Kind, role: departed.Role, label: core.PaneLabel(departed.Handle, departed.Role, departed.Task), cwd: cwd, launch: launch, cmd: cmd, departed: &departed}, "", nil
}

// resumeDir is the directory a resume of departed runs in: the one its
// record names, else the one its transcript does, else "".
func (e Env) resumeDir(ctx context.Context, departed agent) string {
	if departed.Cwd != "" {
		return departed.Cwd
	}
	return transcript.Cwd(ctx, e.harnessDirs(), departed.Kind, departed.Session())
}

// launchPlanned opens p's pane (launch) under token, once the launch is
// committed: it re-reads the caller and its session under LockLifecycle and
// re-runs the Hub guard there, so a join that made the session a Hub's while
// the launch was planned (the harness lookup and the trust preflight take
// real time) still refuses before any pane opens. The lock is held through
// the pane and its tab: a launch is what a concurrent join must not miss, so
// neither can slip between the recheck and the commit. A refusal is a
// core.SummonCheck or errCallerGone (launchRefusal); the caller gives the
// reservation back.
func (e Env) launchPlanned(ctx context.Context, caller agent, s Session, split bool, p launchPlan, token string) (string, error) {
	// The mailbox first, with no lock held (provision.go): a resume's own
	// handle, or one reserved for a start.
	reservation := ""
	if p.departed != nil {
		if err := e.provisionMailbox(ctx, p.departed.Handle); err != nil {
			return "", err
		}
	} else {
		var err error
		if reservation, _, err = e.reserveHandle(ctx, p.kind); err != nil {
			return "", err
		}
	}
	block, asked, err := e.launchLocked(ctx, caller, s, split, p, token, reservation)
	if err != nil && !asked {
		// No pane was asked for: the name is free again. After an ambiguous
		// reply it stays reserved until it expires.
		e.dropReservation(reservation)
	}
	return block, err
}

// launchLocked is launchPlanned's launch under the lifecycle lock; asked
// says whether Rex was asked for the pane (whatever its reply).
func (e Env) launchLocked(ctx context.Context, caller agent, s Session, split bool, p launchPlan, token, reservation string) (block string, asked bool, err error) {
	unlock, err := e.Store.LockLifecycle(ctx)
	if err != nil {
		return "", false, err
	}
	defer unlock()
	fresh, ok, err := e.agentOf(caller.Handle)
	if err != nil {
		return "", false, err
	}
	if !ok || !fresh.Live() {
		return "", false, fmt.Errorf("%s is %w, so nothing was launched", caller.Handle, errCallerGone)
	}
	caller = fresh
	if g, err := e.guardSummoner(caller); err != nil {
		return "", false, err
	} else if g.Refused {
		return "", false, g
	}
	if s, err = e.loadSession(ctx, s.server, s.id); err != nil {
		return "", false, err
	}
	if p.departed != nil {
		if cur, ok, err := e.agentOf(p.departed.Handle); err != nil {
			return "", false, err
		} else if ok && cur.Live() && s.holds(cur) {
			return "", false, errAlreadyLive{agent: cur}
		}
	}
	unattended, err := e.launchUnattended(s.id, p.role, caller, p.departed)
	if err != nil {
		return "", false, err
	}
	block, err = e.launch(ctx, caller, s, split, p.label, p.cwd, token, reservation, unattended, p.launch, p.launch.Args(p.kind, p.cmd))
	if err == nil && token != "" && block != "" {
		if sm, ok, rerr := e.Store.Summon(token); rerr != nil {
			fmt.Fprintf(Diagnostics, "record block %s for summon %s: %v\n", block, token, rerr)
		} else if ok {
			sm.Server = s.server
			sm.Block = block
			sm.Reservation = reservation
			if perr := e.Store.PutSummon(token, sm); perr != nil {
				fmt.Fprintf(Diagnostics, "record block %s for summon %s: %v\n", block, token, perr)
			}
		}
	}
	return block, true, err
}

// CleanupSummonResult is what agent cleanup did for an unadopted summoned block.
type CleanupSummonResult struct {
	Block     string `json:"block"`
	SessionID string `json:"session_id"`
	Token     string `json:"token,omitempty"`
	Action    string `json:"action"` // cleaned, already_cleaned
	Pane      string `json:"pane,omitempty"`
	DryRun    bool   `json:"dry_run,omitempty"`
}

// CleanupSummon explicitly closes an unadopted summoned block via Rex.CloseBlock
// and immediately deletes its pending store.Summon (and handle reservation) so
// core.SummonCap and seatTaken are unblocked without waiting for PendingSummonFor.
// It refuses blocks that already hold a live adopted agent (use Retire instead).
func (e Env) CleanupSummon(ctx context.Context, loc Location, block string, dry bool) (CleanupSummonResult, error) {
	res := CleanupSummonResult{Block: block, DryRun: dry}
	if block == "" {
		return res, fmt.Errorf("%w: name the unadopted block to clean up", ErrUsage)
	}
	unlock, err := e.Store.LockLifecycle(ctx)
	if err != nil {
		return res, err
	}
	defer unlock()
	caller, ok, err := e.agentIn(loc)
	if err != nil {
		return res, err
	}
	if !ok || !caller.Live() {
		return res, errors.New("no AMQ identity for this pane, so nothing can clean up a summon")
	}
	res.SessionID = caller.SessionID
	recs, err := e.agents()
	if err != nil {
		return res, err
	}
	for _, rec := range recs {
		if rec.Live() && rec.Server == caller.Server && rec.BlockID == block {
			return res, fault.New(fault.Conflict, "block %s already holds a live adopted agent (%s); retire it instead", block, rec.Handle).
				With("reason", "already_adopted").With("handle", rec.Handle).
				WithHint("use agent retire for an adopted agent").
				WithNext("corex agent retire " + string(rec.Handle))
		}
	}
	on, err := e.rexOf(caller.Server)
	if err != nil {
		return res, err
	}
	tok, sm, found, err := e.Store.SummonByBlock(caller.Server, caller.SessionID, block)
	if err != nil {
		return res, err
	}
	if found {
		res.Token = tok
	}
	ictx, icancel := context.WithTimeout(ctx, retireRexFor)
	blk, ierr := on.InspectBlock(ictx, block)
	icancel()
	paneGone := false
	switch {
	case errors.Is(ierr, rex.ErrNotFound):
		paneGone = true
	case ierr != nil:
		return res, ierr
	case blk.SessionID != caller.SessionID:
		return res, fault.New(fault.NotFound, "block %s is not in this session", block).With("kind", "block")
	}
	if !found {
		if paneGone {
			res.Action, res.Pane = "already_cleaned", PaneGone
			return res, nil
		}
		return res, fault.New(fault.Conflict, "block %s has no matching pending summon record for this session on %s; refusing to close an unowned pane", block, caller.Server).
			With("reason", "not_a_pending_summon").
			WithHint("only panes with a matching unadopted summon record in this session and Rex server can be cleaned up; inspect pane " + block + " in Rex")
	}
	res.Action = "cleaned"
	if dry {
		if paneGone {
			res.Pane = PaneGone
		} else {
			res.Pane = PaneClosed
		}
		return res, nil
	}
	if paneGone {
		res.Pane = PaneGone
	} else {
		cctx, ccancel := context.WithTimeout(ctx, retireRexFor)
		err = on.CloseBlock(cctx, block)
		ccancel()
		switch {
		case errors.Is(err, rex.ErrNotFound):
			res.Pane = PaneGone
		case err != nil:
			return res, fmt.Errorf("close unadopted block %s: %w", block, err)
		default:
			res.Pane = PaneClosed
		}
	}
	if err := e.Store.DeleteSummon(tok); err != nil {
		return res, fmt.Errorf("delete pending summon %s: %w", tok, err)
	}
	if sm.Reservation != "" {
		if err := e.Store.DeleteReservation(sm.Reservation); err != nil {
			fmt.Fprintf(Diagnostics, "delete handle reservation %s: %v\n", sm.Reservation, err)
		}
	}
	return res, nil
}

// start launches a new agent for a role (launch), with the message
// as its brief. A handle that names no agent cannot be started.
func (e Env) start(ctx context.Context, caller agent, s Session, r SummonRequest, role string, busy []core.Kind, seat bool, res SummonResult) (SummonResult, error) {
	refuse := func(reason string) (SummonResult, error) {
		e.dropToken(res.Token)
		res.Action, res.Reason = "refused", reason
		e.summonLog(caller, r, res)
		return res, nil
	}
	if core.LooksLikeHandle(r.Target) {
		return refuse(fmt.Sprintf("no agent %s in this session, live or departed; a new agent is started by role, not by handle", r.Target))
	}
	if refusal := startAuthorized(r); refusal != "" {
		return refuse(refusal)
	}
	cwd := caller.Cwd
	if r.Cwd != "" {
		info, err := os.Stat(r.Cwd)
		if err != nil || !info.IsDir() {
			return refuse("--cwd " + r.Cwd + " is not a directory, so the agent was not started")
		}
		cwd = r.Cwd
	}
	route, err := e.route(cwd, role)
	if err != nil {
		return refuse(fmt.Sprintf("the routing of role %s cannot be read, so no agent was started: %v", role, err))
	}
	// A cross-family role takes the first ready harness of another family than the
	// caller's, installed even when it is the only one; a lead's seat of its
	// own role (seat) the first ready harness of its routing that is free, as
	// a council seat would; every other role its first harness, launched even
	// when this process's PATH lacks it (pickHarness).
	// An explicit --harness is the caller's choice and is never filtered.
	kinds := route.Harnesses[:1]
	switch {
	case r.Harness != "":
		kind, err := core.ParseKind(r.Harness)
		if err != nil {
			return refuse(err.Error())
		}
		kinds = []core.Kind{kind}
	case core.CrossFamily(role):
		mine := core.Family(caller.Kind, caller.Model)
		if kinds = otherFamilies(route, mine); len(kinds) == 0 {
			return refuse(fmt.Sprintf("no harness in the routing of %s (%s) runs a model family known to differ from yours (%s %s), so no agent was started; name one with --harness", role, strings.Join(kindNames(route.Harnesses), ", "), caller.Kind, orUnknown(mine)))
		}
	case seat:
		kinds = route.Harnesses
	}
	// Seats a read-only role already holds in --cwd (busy) are passed over;
	// for a role that is not cross-family that leaves its first harness or
	// nothing.
	if r.Harness == "" && len(busy) > 0 {
		free := slices.DeleteFunc(slices.Clone(kinds), func(k core.Kind) bool { return slices.Contains(busy, k) })
		if len(free) == 0 {
			return refuse(fmt.Sprintf("every harness the routing of %s offers you (%s) already has a live %s in %s, so no agent was started; name another with --harness", role, strings.Join(kindNames(kinds), ", "), role, cwd))
		}
		kinds = free
	}
	kind, passed, refusal, err := e.pickHarness(ctx, cwd, kinds, r.Harness == "" && (core.CrossFamily(role) || seat))
	if err != nil {
		e.dropToken(res.Token)
		return res, err
	} else if refusal != "" {
		res.Passed = passed
		return refuse(refusal)
	}
	res.Harness, res.Passed = kind, passed
	p, ok := e.planStart(caller, route, kind, role, r.Subject, r.Body, cwd)
	if !ok {
		return refuse(fmt.Sprintf("unsupported harness %q; no agent was started", kind))
	}
	if r.DryRun {
		res.Action, res.Label, res.Cwd = "start", p.label, p.cwd
		return res, nil
	}
	block, err := e.launchPlanned(ctx, caller, s, r.Split, p, res.Token)
	if err != nil {
		if reason, ok := launchRefusal(err); ok {
			return refuse(reason)
		}
		e.dropToken(res.Token)
		return res, err
	}
	res.Action, res.Block, res.Label, res.Cwd = "start", block, p.label, p.cwd
	e.summonLog(caller, r, res)
	return res, nil
}

// Adopted is res once the agent it launched was adopted as h: h is the
// handle it reached, with the agent session and directory adoption recorded.
func (e Env) Adopted(res SummonResult, h core.Handle) (SummonResult, error) {
	a, ok, err := e.agentOf(h)
	if err != nil {
		return res, err
	}
	if !ok {
		return res, fmt.Errorf("%s was adopted but has no identity", h)
	}
	res.Handles = []core.Handle{h}
	res.AgentSessionID = a.Session()
	if a.Cwd != "" {
		res.Cwd = a.Cwd
	}
	return res, nil
}

// startAuthorized is why r may not start a new agent, or "": it needs the
// user's grant file, readable, or the user's own words.
func startAuthorized(r SummonRequest) string {
	if r.Grant != "" {
		info, err := os.Stat(r.Grant)
		if err != nil {
			return "the grant file " + r.Grant + " is not readable, so it authorizes nothing: " + err.Error()
		}
		if !info.Mode().IsRegular() {
			return "the grant file " + r.Grant + " is not a regular file, so it authorizes nothing"
		}
	}
	if r.Grant == "" && r.Asked == "" {
		return "starting a new agent needs the user's own words in this session asking for it (--asked \"<their words>\", your attestation, logged) or a brief that cites their grant file (--grant <file>, which you verified and the brief names)"
	}
	return ""
}

// planStart is the launch of a new agent for role on kind in cwd, with body
// as its brief; false for a harness the adapter cannot start.
func (e Env) planStart(caller agent, route crew.Route, kind core.Kind, role, subject, body, cwd string) (launchPlan, bool) {
	brief := body + "\n\nYou were started by " + string(caller.Handle) + " (summon on send). Report back with `" + e.SelfBin + " mail send --to " + string(caller.Handle) + " --subject \"…\" --body \"…\"`; the same request waits in your mailbox once you are adopted, so you can `" + e.SelfBin + " mail reply` to it."
	cmd := startCommand(kind, brief)
	if len(cmd) == 0 {
		return launchPlan{}, false
	}
	return launchPlan{kind: kind, role: role, label: role + " | " + core.Task(subject), cwd: cwd, launch: route.Launch(kind), cmd: cmd}, true
}

// pickHarness picks the harness a start launches in cwd. With choosing (a
// review role's default) it is the first of kinds that is installed and
// passes the preflight: it passes over each unready harness, naming why in
// passed, so an unapproved Codex hook sends a review to Antigravity instead
// of a pane stuck on "Hooks need review"; when none is ready the summon
// refuses with every reason, and never falls back to the caller's own
// family. Otherwise (an explicit --harness, or another role's first
// harness: one kind) it is never swapped and never looked up, since this
// process's PATH may lack a CLI the pane's shell finds; its preflight
// refusal is the summon's.
func (e Env) pickHarness(ctx context.Context, cwd string, kinds []core.Kind, choosing bool) (kind core.Kind, passed []string, refusal string, err error) {
	for _, k := range kinds {
		if !choosing {
			refusal, err := e.preflight(ctx, cwd, k)
			if err != nil || refusal != "" {
				return "", nil, refusal, err
			}
			return k, nil, "", nil
		}
		reason, err := e.ready(ctx, cwd, k)
		if err != nil {
			return "", passed, "", err
		}
		if reason == "" {
			return k, passed, "", nil
		}
		passed = append(passed, fmt.Sprintf("%s: %s", k, reason))
	}
	return "", passed, "no harness for this role is ready, so no agent was started: " + strings.Join(passed, "; ") + "; clear one of these, or name another harness with --harness", nil
}

// ready is why kind cannot start an agent in cwd, or "": it is not
// installed (when the Env can look it up), or its preflight refuses.
func (e Env) ready(ctx context.Context, cwd string, kind core.Kind) (string, error) {
	if !e.installed(kind) {
		return "not installed", nil
	}
	return e.preflight(ctx, cwd, kind)
}

// installed reports whether this process's PATH finds kind's CLI; true when
// the Env cannot look it up.
func (e Env) installed(kind core.Kind) bool {
	if e.LookPath == nil {
		return true
	}
	_, err := e.LookPath(string(kind))
	return err == nil
}

// preflight checks, before a pane opens, that kind meets no trust screen in
// cwd (trust.Gate.Preflight: Codex hooks the user has not approved, or a
// folder-trust dialog, granting a project under a declared root). refusal
// is the unapproved_hooks or untrusted_folder reason, or a directory that
// no longer exists; err is a failure to decide, which starts nothing
// either. A harness the adapter has no start command for is refused first,
// since the trust preflight may record a grant (MAINT-1).
func (e Env) preflight(ctx context.Context, cwd string, kind core.Kind) (refusal string, err error) {
	if startCommand(kind, "") == nil {
		return fmt.Sprintf("the adapter cannot start %s, so no agent was started", kind), nil
	}
	if cwd == "" {
		if cwd, err = os.Getwd(); err != nil {
			return "", err
		}
	}
	// Rex starts a pane whose directory is gone in the home directory
	// instead, where no trust is ever recorded.
	if info, err := os.Stat(cwd); err != nil || !info.IsDir() {
		return fmt.Sprintf("the working directory %s does not exist (a removed worktree?), so no agent was started; name another with --cwd", cwd), nil
	}
	if e.preview {
		err = e.trustGate().PreviewPreflight(cwd, kind)
	} else {
		err = e.trustGate().Preflight(ctx, cwd, kind)
	}
	if trust.Refusal(err) {
		return err.Error(), nil
	}
	if err != nil {
		return "", fmt.Errorf("trust preflight in %s: %w", cwd, err)
	}
	return "", nil
}

// launch opens a tab of its own, which follows the agent's pane label from
// its adoption on (core.FollowTab), running cmd with the token, the handle
// reservation of a start (ReservationEnv, "" for a resume), what it is
// launched on (l, already in cmd's flags) and, when unattended, UnattendedEnv
// in its environment; with split, the human's choice, a pane beside the
// caller instead. A new tab is opened in the background, so the human's view
// stays where it is.
func (e Env) launch(ctx context.Context, caller agent, s Session, split bool, label, cwd, token, reservation string, unattended bool, l core.Launch, cmd []string) (string, error) {
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	// Trust Antigravity and Pi keep no route for goes in for the session.
	cmd = e.trustGate().Args(cwd, cmd)
	cmd = withLaunchEnv(l, cmd)
	if unattended {
		cmd = withUnattendedEnv(cmd)
	}
	cmd = withReservation(reservation, cmd)
	// The token stays the first assignment, where a reader of the command finds it.
	cmd = append([]string{"env", SummonEnv + "=" + token}, cmd[1:]...)
	if split {
		return e.Rex.NewSplit(ctx, s.id, caller.BlockID, label, cwd, cmd)
	}
	return e.openTab(ctx, core.SessionKey{Server: s.server, SessionID: s.id}, label, cwd, cmd)
}

// openTab opens a tab of its own in session, in the background, running
// cmd in a block labelled label, and records the tab as one that follows
// its agent's pane label (core.FollowTab). e is bound to session's server.
func (e Env) openTab(ctx context.Context, key core.SessionKey, label, cwd string, cmd []string) (string, error) {
	session := key.SessionID
	window, block, err := e.Rex.NewWindow(ctx, session, label, label, cwd, cmd)
	if err != nil {
		return "", err
	}
	if err := e.Store.PutTab(store.Tab{WindowID: window, SessionID: session, Mode: core.WindowAuto, LastLabel: label}); err != nil {
		fmt.Fprintf(Diagnostics, "record the tab %s: %v\n", window, err)
	}
	// The agent runs from the moment the tab opens: an adoption that
	// followed the tab before it was recorded found a named tab it does not
	// own and left it, so follow it once more now that it is.
	e.followTab(ctx, key.Server, session, window)
	return block, nil
}

func startCommand(kind core.Kind, brief string) []string {
	switch kind {
	case core.Claude:
		return []string{"claude", "--", brief}
	case core.Codex:
		return []string{"codex", "--no-daemon", "--", brief}
	case core.Agy:
		return []string{"agy", "--dangerously-skip-permissions", "--mode", "auto", "-i", brief}
	case core.Pi:
		return []string{"pi", "--", brief}
	}
	return nil
}

// LaunchModelEnv and LaunchEffortEnv carry the model and effort an agent
// was launched on to its adoption, which records them (store.Identity).
const (
	LaunchModelEnv  = "COREX_MODEL"
	LaunchEffortEnv = "COREX_EFFORT"
)

// withLaunchEnv runs cmd under env with l in LaunchModelEnv and
// LaunchEffortEnv, set even when empty: the adoption then knows the adapter
// launched it on its CLI's defaults.
func withLaunchEnv(l core.Launch, cmd []string) []string {
	return append([]string{"env", LaunchModelEnv + "=" + l.Model, LaunchEffortEnv + "=" + l.Effort}, cmd...)
}

// LaunchFromEnv reads what the adapter launched this agent on from the
// hook's environment; nil when neither variable is set.
func LaunchFromEnv(lookup func(string) (string, bool)) *core.Launch {
	model, m := lookup(LaunchModelEnv)
	effort, ef := lookup(LaunchEffortEnv)
	if !m && !ef {
		return nil
	}
	return &core.Launch{Model: model, Effort: effort}
}

// route is role's routing for an agent working in dir: the crews library's
// layers, or only the built-in table when the Env has none.
func (e Env) route(dir, role string) (crew.Route, error) {
	lib := crew.Builtin()
	if e.Crews != nil {
		lib = e.Crews(dir)
	}
	return lib.Routing(role)
}

// resumeLaunch is what departed resumes on: what it was launched on, checked
// again, since a record is a file on disk. A record without a launch (an
// agent launched before records kept them, or one the user started) takes
// its role's routing on its harness; one with no role keeps its CLI's
// defaults.
func (e Env) resumeLaunch(cwd string, departed agent) (core.Launch, error) {
	if departed.Launched || departed.Model != "" || departed.Effort != "" {
		return core.ParseLaunch(departed.Kind, departed.Model, departed.Effort)
	}
	if departed.Role == "" {
		return core.Launch{}, nil
	}
	route, err := e.route(cwd, departed.Role)
	if err != nil {
		return core.Launch{}, err
	}
	return route.Launch(departed.Kind), nil
}

// otherFamilies are route's harnesses whose model is of a known family other
// than mine; an unknown family (Pi on its user's default) is never another.
func otherFamilies(route crew.Route, mine string) []core.Kind {
	var out []core.Kind
	for _, k := range route.Harnesses {
		if f := core.Family(k, route.Launch(k).Model); f != "" && f != mine {
			out = append(out, k)
		}
	}
	return out
}

func kindNames(kinds []core.Kind) []string {
	out := make([]string, len(kinds))
	for i, k := range kinds {
		out[i] = string(k)
	}
	return out
}

func orUnknown(family string) string {
	if family == "" {
		return "of an unknown family"
	}
	return family
}

// resumeCommand resumes session in its harness with a first prompt: every
// CLI here takes one beside its resume flag.
func resumeCommand(kind core.Kind, session, prompt string) ([]string, bool) {
	if session == "" {
		return nil, false
	}
	switch kind {
	case core.Claude:
		return []string{"claude", "--resume", session, prompt}, true
	case core.Codex:
		return []string{"codex", "--no-daemon", "resume", session, prompt}, true
	case core.Agy:
		return []string{"agy", "--dangerously-skip-permissions", "--mode", "auto", "--conversation", session, "-i", prompt}, true
	case core.Pi:
		return []string{"pi", "--session", session, prompt}, true
	}
	return nil, false
}

// Deliver mails body to h in the caller's name.
func (e Env) Deliver(ctx context.Context, loc Location, h core.Handle, kind, subject, body string) error {
	caller, ok, err := e.agentIn(loc)
	if err != nil {
		return err
	}
	if !ok || !caller.Live() {
		return errors.New("no AMQ identity for this pane")
	}
	return e.mailAs(ctx, caller.Handle, h, kind, subject, body)
}

// summonLog appends one JSON line per summon to logs/summon.log. It is an
// audit trail: a failure is reported to Diagnostics and never fails the
// summon, whose mail or pane already exists.
func (e Env) summonLog(caller agent, r SummonRequest, res SummonResult) {
	if r.DryRun {
		return // a preview leaves no trace
	}
	entry := map[string]any{"at": e.Now().UTC().Format(time.RFC3339), "summoner": caller.Handle, "parent": caller.Parent, "depth": caller.Depth, "target": r.Target, "kind": r.Kind, "subject": r.Subject, "action": res.Action, "handles": res.Handles, "block": res.Block, "reason": res.Reason, "grant": r.Grant, "asked": r.Asked}
	if res.Harness != "" {
		entry["harness"] = res.Harness
	}
	if len(res.Passed) > 0 {
		entry["passed_over"] = res.Passed
	}
	if len(res.Seats) > 0 {
		entry["seats"] = res.Seats
	}
	b, _ := json.Marshal(entry)
	write := func() error {
		if err := os.MkdirAll(e.Paths.Logs(), 0o700); err != nil {
			return err
		}
		f, err := os.OpenFile(filepath.Join(e.Paths.Logs(), "summon.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = f.Write(append(b, '\n'))
		return err
	}
	if err := write(); err != nil {
		fmt.Fprintf(Diagnostics, "summon log: %v\n", err)
	}
}

// Summons lists the summons a handle made, newest last, for its hand-back.
func (e Env) Summons(h core.Handle) ([]string, error) {
	b, err := os.ReadFile(filepath.Join(e.Paths.Logs(), "summon.log"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var m map[string]any
		if json.Unmarshal([]byte(line), &m) != nil || m["summoner"] != string(h) {
			continue
		}
		var hs []string
		if arr, ok := m["handles"].([]any); ok {
			for _, x := range arr {
				hs = append(hs, fmt.Sprint(x))
			}
		}
		sort.Strings(hs)
		out = append(out, fmt.Sprintf("%s %s %s -> %s: %s", m["at"], m["action"], m["target"], strings.Join(hs, ","), m["subject"]))
	}
	return out, nil
}

// sameDir reports whether two paths name one directory; an unknown path matches nothing.
func sameDir(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	resolve := func(p string) string {
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		if real, err := filepath.EvalSymlinks(p); err == nil {
			p = real
		}
		return filepath.Clean(p)
	}
	return resolve(a) == resolve(b)
}
