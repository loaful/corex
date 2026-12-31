package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/crew"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/fsutil"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
	"github.com/loaful/corex/internal/trust"
)

// An Epic is one Rex session: a lead that owns its goal and starts any peers
// it needs. What the Epic tells the user reaches the Hub's inbox from the
// adapter itself (hubinbox.go), and the Operator's word reaches the lead the
// same way (hubsend.go): no agent watches the Epic for the user. OpenEpicFor is
// the whole start, so a personal agent runs one command and tells the user
// only that the Epic started.

// EpicRequest is what the Operator asks for.
type EpicRequest struct {
	Name string // the Epic: its Rex session's label
	Dir  string // the repository its agents work in
	// Goal is the file of the goal contract the lead runs (its grant), and
	// GoalText the text of one piped in (epic --goal -), which the Epic keeps
	// as its goal.md; at most one of them. Asked is the user's own words
	// asking for the Epic: the lead's brief when there is no contract, and
	// notarized beside one when there is (store.Grant). Starting agents needs
	// a contract or the words, as summon does, and takes both.
	Goal, GoalText, Asked string
	// ExpectedGoalSHA256, when set, requires the --goal contract bytes'
	// lowercase SHA-256 digest to match before anything is allocated or opened.
	ExpectedGoalSHA256 string
	// Ref is an optional opaque external reference persisted to lifecycle.json
	// and state.json; corex never parses or interprets its value.
	Ref     string
	Harness string // the lead's CLI; "" is the role's default
	// Crew is the crew the Epic's session works as (Env.Join); "" for none.
	Crew string
	// Hub is the Hub directory to link the Epic to: a personal agent's own
	// (also when "": its session's Hub), else any directory; "" for any
	// other Operator is the default Hub.
	Hub string
	// Project is the project of that Hub the Epic is for, by its name; "" is the
	// one its opener holds, or none. NoProject says that it is for none, also in a
	// repository of a project that has a Coordinator (refuseOpen).
	Project   string
	NoProject bool
	// For is the task the Epic is for (refuseTask).
	For TaskRef
	// OpenedBy is the program that opens the Epic for the Operator
	// (store.OriginACP), "" for the Operator's own command: the Epic keeps it
	// (store.EpicOrigin), and its lead works in Dir itself and answers that
	// program's user (clientBrief). SkipPermissions is kept beside it.
	OpenedBy        string
	SkipPermissions bool
	// OpID names this request, so a retry with the same OpID reconciles the
	// Epic the first run started instead of starting another; "" for none.
	OpID string
	// DryRun runs the caller, name, directory, routing, grant, and crew
	// checks, then reports the plan: no session, op record, trust grant,
	// or link is made.
	DryRun bool
}

// EpicPlan is what a dry run of OpenEpicFor would start.
type EpicPlan struct {
	Name        string       `json:"name"`
	Dir         string       `json:"dir"`
	Crew        string       `json:"crew,omitempty"`
	Ref         string       `json:"ref,omitempty"`
	Hub         string       `json:"hub,omitempty"`
	Project     *ProjectSeat `json:"project,omitempty"`
	For         int64        `json:"for,omitempty"`
	LeadHarness core.Kind    `json:"lead_harness"`
	// LeadModel and LeadEffort are what the lead would start on, from its
	// role's routing (empty: the CLI's own default).
	LeadModel  string `json:"lead_model"`
	LeadEffort string `json:"lead_effort"`
	// NoWorktree says why the lead would start in the main checkout; ""
	// means epic open would ask git-slot for a worktree (worktree.go).
	NoWorktree string `json:"no_worktree,omitempty"`
	// WorktreeBase is the commit a new worktree's branch would start at and
	// where it came from, as the remote advertises it now with nothing
	// fetched (worktree.go freshBase); nil with NoWorktree or for a slot a
	// keyed retry would find.
	WorktreeBase *WorktreeBase `json:"worktree_base,omitempty"`
}

// EpicAgent is where one of the Epic's agents was started and how its
// startup ended.
type EpicAgent struct {
	Block string `json:"block"`
	core.Startup
	// harness is the CLI started in Block, so its startup is judged by that
	// harness's profile; "" when a retry no longer knows it.
	harness core.Kind
}

// EpicResult is what was started. A failure part way leaves what started
// running: nothing is torn down. Replayed says a retry of OpID found the Epic
// its first run started and started nothing; LifecycleState is the Epic's
// lifecycle state when the command ended (store.EpicLifecycle).
type EpicResult struct {
	SessionID string `json:"session_id"`
	// Lead is the agent that runs the goal (epicLead): an implementer, or a
	// design Epic's architect.
	Lead EpicLead `json:"lead"`
	// Worktree is where the lead started when git-slot gave it a worktree
	// (worktree.go); otherwise NoWorktree says why it started in Dir.
	Worktree   *EpicWorktree `json:"worktree,omitempty"`
	NoWorktree string        `json:"no_worktree,omitempty"`
	// WorktreeBase is the commit Worktree's branch started at and where it
	// came from, when this run asked git-slot for it (worktree.go freshBase);
	// nil for a slot a keyed retry found.
	WorktreeBase *WorktreeBase `json:"worktree_base,omitempty"`
	Linked       bool          `json:"linked"`
	// Hub is the Hub directory the Epic is linked to; NoHub says no Hub
	// directory is configured, so the Epic of an Operator that is no
	// personal agent opened unlinked: its hand-backs reach no Hub inbox, and
	// the Operator reads it with `epic show`.
	Hub   string `json:"hub,omitempty"`
	NoHub bool   `json:"no_hub,omitempty"`
	// Project is the project the Epic belongs to, with its holder, whom its reports
	// ring, or nobody and the folder to open an agent in; nil for no project.
	Project *ProjectSeat `json:"project,omitempty"`
	// For is the task the Epic is for, answered once its last Epic closes; 0 for
	// none.
	For int64 `json:"for,omitempty"`
	// Ref is the optional opaque external reference passed to `epic open --ref`.
	Ref string `json:"ref,omitempty"`
	// AlsoOpen are the open Epics others of the Hub have in the same repository.
	AlsoOpen       []EpicBeside `json:"also_open,omitempty"`
	OpID           string       `json:"op_id,omitempty"`
	LifecycleState string       `json:"lifecycle_state,omitempty"`
	Replayed       bool         `json:"replayed,omitempty"`
	// GoalPath is the goal contract the lead runs, and GrantPath the Epic's
	// notarized grant (grant.md), once written.
	GoalPath  string `json:"goal_path,omitempty"`
	GrantPath string `json:"grant_path,omitempty"`
	// DryRun marks a preview, and Plan is what it would start.
	DryRun bool      `json:"dry_run,omitempty"`
	Plan   *EpicPlan `json:"plan,omitempty"`
}

// EpicLead is the Epic's lead: its role, and where it was started and how
// its startup ended.
type EpicLead struct {
	Role string `json:"role"`
	EpicAgent
}

// EpicGoalMax bounds a goal contract piped in with --goal -, as handBackMax
// bounds a hand-back.
const EpicGoalMax = handBackMax

// A delivery Epic is led by an implementer, which runs the goal itself and
// summons any peer it needs. A design Epic (epic --crew design) argues a
// design instead: its architect chairs the council and hands back the drafts
// (sessionLead).
const (
	designCrew      = "design"
	implementerRole = "implementer"
	architectRole   = "architect"
)

// epicLead is the role of the agent that leads an Epic of crewName: a design
// Epic's architect, else an implementer.
// OpenEpicFor records it as the session's lead_role (store.SessionPolicy).
func epicLead(crewName string) string {
	if crewName == designCrew {
		return architectRole
	}
	return implementerRole
}

// Ready reports whether the Epic is fully up: its lead adopted, and the
// Epic linked to its Hub (or its personal agent's session), unless no Hub
// is configured to link it to.
func (r EpicResult) Ready() bool {
	return (r.Linked || r.NoHub) && r.Lead.Status == core.StartupAdopted
}

// opener is the Operator opening an Epic, with the Rex server its session
// is created on and the Hub it is linked to ("" for none).
type opener struct {
	op     Operator
	server string
	hub    core.HubKey
	// project is the project the Epic is for, zero for none.
	project core.Project
	// task is the task the Epic is for, 0 for none.
	task int64
	// handle and session are the personal agent it is opened for, "" for any
	// other Operator. seat is the seat it is opened for: the pane agent's, or
	// a registered endpoint's (channel:<id>), which has no handle.
	handle  core.Handle
	session string
	seat    core.Seat
	// openedBy and skipPermissions are the request's (EpicRequest.OpenedBy).
	openedBy        string
	skipPermissions bool
	ref             string
}

// alsoOpen is epicsBeside for the Epic o opens in dir; what cannot be read is
// reported and left out, since it stops no Epic.
func (e Env) alsoOpen(ctx context.Context, o opener, dir, session string) []EpicBeside {
	mine := epicOwner{Project: o.project}
	if o.project.IsZero() {
		mine.Handle = o.handle
	}
	out, err := e.epicsBeside(ctx, o.hub, mine, dir, session)
	if err != nil {
		fmt.Fprintf(Diagnostics, "the other open Epics in %s: %v\n", dir, err)
	}
	return out
}

// putOrigin records what opened session, once; nothing for the Operator's own
// command.
func (e Env) putOrigin(o opener, session string) error {
	if o.openedBy == "" {
		return nil
	}
	if _, ok, err := e.Store.EpicOrigin(session); err != nil || ok {
		return err
	}
	return e.Store.PutEpicOrigin(store.EpicOrigin{SessionID: session, OpenedBy: o.openedBy, SkipPermissions: o.skipPermissions, OpenedAt: e.Now().UTC()})
}

// openHubDir is the Hub directory op links an Epic to: a personal agent's
// session's Hub, which --hub may name and nothing else; a seat of a Hub (a
// pane's personal agent, or an endpoint) links its Epics to its own Hub and
// is refused --hub naming another (Authorize); for any other Operator --hub,
// else the default Hub, else "".
func (e Env) openHubDir(op Operator, flag string) (string, error) {
	dir, err := hubFlagDir(flag)
	if err != nil {
		return "", err
	}
	if op.Personal() {
		// The Hub the Operator speaks for, as operatorOf derived it: the
		// session's, or the Hub of the project the agent holds as its
		// Coordinator (never a fallback to the session's).
		own := op.HubDir
		if own == "" {
			key, err := e.hubOfSession(op.Agent.SessionID)
			if err != nil {
				return "", err
			}
			own = key.Dir()
		}
		if dir != "" && own != dir && !sameHubDir(dir, own) && !fsutil.DirWithin(op.Agent.Cwd, dir) {
			return "", refusal(fault.PermissionDenied, "refused", "%s does not work in %s, and links its Epics to its own Hub", op.Agent.Handle, flag)
		}
		return own, nil
	}
	if own, ok := op.seatHub(); ok {
		if dir != "" && !sameHubDir(dir, own) {
			return "", e.Authorize(op, CapEpicOpen, Target{HubDir: dir})
		}
		return own, nil
	}
	if dir != "" {
		return dir, nil
	}
	return e.defaultHubDir()
}

// newOpener is op opening an Epic linked to hubDir: on its agent's Rex
// server, else REX_SERVER's, else the one rex reaches by default.
func (e Env) newOpener(ctx context.Context, op Operator, hubDir string) (opener, error) {
	o := opener{op: op, server: op.Loc.Server}
	if op.Personal() {
		o.handle, o.session, o.seat = op.Agent.Handle, op.Agent.SessionID, op.Seat()
	} else if op.Channel() {
		o.seat = op.Seat()
	}
	if op.Agent != nil {
		o.server = op.Agent.Server
	}
	if o.server == "" {
		srv, err := e.Rex.Whoami(ctx)
		if err != nil {
			return o, fmt.Errorf("tell which Rex server opens the Epic: %w", err)
		}
		o.server = srv.Endpoint
	}
	if op.Personal() {
		key, err := e.hubOfSession(op.Agent.SessionID)
		o.hub = key
		return o, err
	}
	o.hub = core.NewHubKey(o.server, hubDir)
	return o, nil
}

// noHub reports whether o links its Epic nowhere: an Operator that is no
// personal agent, with no Hub directory configured.
func (o opener) noHub() bool { return !o.op.Personal() && o.hub == "" }

// openFor makes o the opener of the open op prev's first run: the Epic is
// whoever's that run opened it for, whoever retries, whether or not it got as
// far as a session.
func (o *opener) openFor(prev store.EpicOpRecord) {
	o.project = core.Project{}
	if prev.Project != "" {
		o.project = core.Project{Hub: o.hub.Dir(), Name: prev.Project}
	}
	o.handle, o.session, o.seat, o.task, o.ref = prev.PersonalHandle, prev.PersonalSessionID, prev.Seat, prev.For, prev.Ref
}

// lifecycle is the record the Epic's lifecycle starts from: whose it is, a
// project's and the personal agent that opened it, or an agent's, and what it
// was opened with. The handle beside a project is who hears its reports while
// nobody holds the project and it has no Coordinator to look after it.
// project's or an agent's and never both, and what it was opened with.
func (o opener) lifecycle(session, name, dir, crew, opID string) store.EpicLifecycle {
	lc := store.EpicLifecycle{SessionID: session, Name: name, Dir: dir, Hub: o.hub, Project: o.project.Name, PersonalHandle: o.handle, PersonalSessionID: o.session, Seat: o.seat, Server: o.server, Crew: crew, Ref: o.ref, OpenOpID: opID, For: o.task}
	return lc
}

// hash is the openIdentity hash of id for o.
func (o opener) hash(id openIdentity) string {
	id.HubDir = o.hub.Dir()
	if o.op.Personal() && o.hub == "" {
		id.Personal = o.op.Agent.Endpoint().Session()
	}
	return requestHash(id)
}

// sameOpenOp refuses a retry of the open op prev that is another request (its
// request hash differs, or it is for another project or task) or reaches another Rex server than the one
// prev opened its Epic on: it reconciles it there, or nowhere, never by
// starting another.
func sameOpenOp(prev store.EpicOpRecord, hash, server string, project projectChoice, task TaskRef) error {
	// A project the request names is part of it. One it only has from its opener
	// contradicts the project of the first run, and says nothing against an Epic
	// opened for none.
	other := project.Name != prev.Project && (project.Named || project.Name != "" && prev.Project != "")
	if !opHashMatches(prev, hash) || other || task != (TaskRef{}) && task.Seq != prev.For {
		return errOpConflict(store.EpicOpOpen, prev.OpID)
	}
	if prev.Server != "" && prev.Server != server {
		return refusal(fault.Conflict, "op_id_other_server", "--op-id %q opened its Epic on the Rex server %s, and this run reaches %s: retry it with REX_SERVER=%s", prev.OpID, prev.Server, server, prev.Server)
	}
	return nil
}

// checkLinkableEpic refuses attaching a live link to a session whose Epic
// lifecycle is already closed or that Rex no longer has. Writers hold
// LockEpicLifecycle so this check and Store.PutLink execute atomically against
// CloseEpicFor.
func (e Env) checkLinkableEpic(ctx context.Context, on Terminal, session string) error {
	if lc, ok, err := e.Store.EpicLifecycle(session); err != nil {
		return err
	} else if ok && lc.State == store.EpicClosed {
		return refusal(fault.Conflict, "epic_closed", "Epic %s is closed and cannot be linked", session)
	}
	if _, err := on.InspectSession(ctx, session); err != nil {
		return fmt.Errorf("Epic session %s: %w", session, err)
	}
	return nil
}

// linkEpic links the Epic session to o: a personal agent's as `epic link`
// does (Link); any other Operator's to its Hub, with no preferred personal
// agent. With no Hub there is nothing to link to: linked is false.
func (e Env) linkEpic(ctx context.Context, o opener, session string) (linked bool, err error) {
	if o.op.Personal() {
		_, _, err := e.Link(ctx, o.op.Loc, session, true)
		return err == nil, err
	}
	if o.hub == "" {
		return false, nil
	}
	unlock, err := e.Store.LockEpicLifecycle(ctx)
	if err != nil {
		return false, err
	}
	defer unlock()
	on, err := e.rexOf(o.server)
	if err != nil {
		return false, err
	}
	if err := e.checkLinkableEpic(ctx, on, session); err != nil {
		return false, err
	}
	l := core.Link{Hub: o.hub, Epic: core.SessionKey{Server: o.server, SessionID: session}, Seat: o.seat, CreatedBy: o.op.By(), CreatedAt: e.Now().UTC()}
	if err := e.Store.PutLink(l); err != nil {
		return false, err
	}
	return true, nil
}

// OpenEpicFor starts an Epic for the Operator op: a session labelled
// r.Name with a tab for its lead, briefed with the goal contract or the
// user's words; then it links the session to the caller and waits, until
// ctx ends, for the lead to be adopted. The Epic's lifecycle is
// partial_start from the moment its session exists, opened once the lead is
// adopted. With r.OpID, the op is recorded before Rex is asked
// for the session (store.EpicCreating, with the sessions Rex had then) and
// again with the session and its blocks before any wait, so a retry of the
// same request, however the first run ended, reconciles that session
// (adoptCreated, reconcileOpen) and never creates another; the op id reused
// for another request is refused.
func (e Env) OpenEpicFor(ctx context.Context, op Operator, r EpicRequest) (EpicResult, error) {
	// The session carries the Epic's whole name (Rex takes up to 128
	// characters); pane labels carry it shortened to their task width.
	name := strings.Join(strings.Fields(r.Name), " ")
	if name == "" {
		return EpicResult{}, fmt.Errorf("%w: name the Epic", ErrUsage)
	}
	if utf8.RuneCountInString(name) > maxSessionLabel {
		return EpicResult{}, fmt.Errorf("%w: an Epic's name is at most %d characters", ErrUsage, maxSessionLabel)
	}
	if err := ValidOpID(r.OpID); err != nil {
		return EpicResult{}, err
	}
	if err := ValidEpicRef(r.Ref); err != nil {
		return EpicResult{}, err
	}
	task := core.Task(name)
	dir, err := filepath.Abs(r.Dir)
	if err != nil {
		return EpicResult{}, err
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return EpicResult{}, fmt.Errorf("%w: %s is not a directory", ErrUsage, r.Dir)
	}
	crewName := crew.Name(r.Crew)
	lead := epicLead(crewName)
	// The lead starts on its role's first harness (--harness overrides it),
	// with that harness's model and effort.
	leadRoute, err := e.route(dir, lead)
	if err != nil {
		return EpicResult{}, fmt.Errorf("%w: %v", ErrUsage, err)
	}
	kind := leadRoute.Harnesses[0]
	if r.Harness != "" {
		if kind, err = core.ParseKind(r.Harness); err != nil {
			return EpicResult{}, fmt.Errorf("%w: %v", ErrUsage, err)
		}
	}
	// A harness with no start command opens nothing (MAINT-1): checked before
	// any effect, as summon and consult open check theirs.
	if len(startCommand(kind, "")) == 0 {
		return EpicResult{}, fmt.Errorf("%w: unsupported harness %q; no Epic was opened", ErrUsage, kind)
	}
	leadLaunch := leadRoute.Launch(kind)
	grant, err := readEpicGrant(r)
	if err != nil {
		return EpicResult{}, err
	}
	brief := leadBrief(grant, crewName, dir)
	if r.OpenedBy != "" {
		brief = clientBrief(grant, brief)
	}
	if crewName != "" {
		if e.Crews == nil {
			return EpicResult{}, fmt.Errorf("%w: no crews are available", ErrUsage)
		}
		if _, found, err := e.Crews(dir).Crew(crewName); err != nil {
			return EpicResult{}, err
		} else if !found {
			return EpicResult{}, fmt.Errorf("%w: no crew %q in %s: `corex crew list` lists them", ErrUsage, crewName, dir)
		}
	}
	physical, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return EpicResult{}, err
	}
	hubDir, err := e.openHubDir(op, r.Hub)
	if err != nil {
		return EpicResult{}, err
	}
	project, err := e.openProject(op, hubDir, r.Project, r.NoProject)
	if err != nil {
		return EpicResult{}, err
	}
	// A client program has no word for either way out of refuseOpen, and its own
	// user hears what the Epic says: it opens for no project.
	allowed := func() error {
		if err := e.refuseOpen(ctx, op, hubDir, physical, project.Project, r.NoProject || r.OpenedBy != ""); err != nil {
			return err
		}
		return e.refuseTask(project.Project, r.For)
	}
	// Every check whose evidence exists before anything is allocated, for
	// a dry run as for the open: the opener may open for the Epic's project, the
	// Epic's directory passes the trust gate
	// (a dry run's grants nothing a root would), Rex answers, and the
	// worktree's Git lookups and git-slot's capabilities hold. A refused
	// open takes no slot. An open runs them after its op id's look-up, so
	// a retry of an op that opened its Epic replays it whatever they say
	// now.
	precheck := func() (worktreePlan, error) {
		if project.Refused != nil {
			return worktreePlan{}, project.Refused
		}
		if err := allowed(); err != nil {
			return worktreePlan{}, err
		}
		preflight := func() error { return e.trustGate().Preflight(ctx, dir, kind) }
		if r.DryRun {
			preflight = func() error { return e.trustGate().PreviewPreflight(dir, kind) }
		}
		if err := preflight(); err != nil {
			if trust.Refusal(err) {
				return worktreePlan{}, refusal(fault.PermissionDenied, "refused", "%v", err)
			}
			return worktreePlan{}, fmt.Errorf("trust preflight: %w", err)
		}
		if _, err := e.Rex.ListSessions(ctx); err != nil {
			return worktreePlan{}, fmt.Errorf("list Rex's sessions before creating the Epic's: %w", err)
		}
		if r.OpenedBy != "" {
			return worktreePlan{none: noWorktreeInPlace}, nil
		}
		return e.planWorktree(ctx, crewName, physical)
	}
	o, err := e.newOpener(ctx, op, hubDir)
	if err != nil {
		return EpicResult{}, err
	}
	o.project, o.task, o.openedBy, o.skipPermissions, o.ref = project.Project, r.For.Seq, r.OpenedBy, r.SkipPermissions, r.Ref
	var hash string
	if r.OpID != "" {
		id := openIdentity{Name: name, Dir: physical, Asked: r.Asked, Crew: crewName, Goal: grant.goal, ExpectedGoalSHA256: r.ExpectedGoalSHA256, Ref: r.Ref, OpenedBy: r.OpenedBy}
		if grant.piped {
			id.GoalSHA256 = store.ContractDigest([]byte(grant.text))
		}
		if r.Harness != "" {
			id.Harness = string(kind)
		}
		hash = o.hash(id)
	}
	by := acquirer{hub: o.hub.Dir(), server: o.server, hash: hash}
	if op.Agent != nil {
		by.session = op.Agent.SessionID
	}
	if r.DryRun {
		// The open's checks in its order, writing nothing: the op id's
		// record first, then what an allocation needs.
		preview := EpicResult{OpID: r.OpID, Ref: r.Ref, Lead: EpicLead{Role: lead}, DryRun: true,
			Plan: &EpicPlan{Name: name, Dir: physical, Crew: crewName, Ref: r.Ref, Hub: hubDir, LeadHarness: kind, LeadModel: leadLaunch.Model, LeadEffort: leadLaunch.Effort}}
		if r.OpID != "" {
			prev, found, err := e.Store.EpicOp(store.EpicOpOpen, r.OpID)
			if err != nil {
				return EpicResult{OpID: r.OpID}, err
			}
			if found {
				if err := sameOpenOp(prev, hash, o.server, project, r.For); err != nil {
					return EpicResult{OpID: r.OpID}, err
				}
				o.openFor(prev)
				session := prev.SessionID
				if session == "" {
					// What the retry would find its first run created.
					if session, _, err = e.createdSession(ctx, prev, name); err != nil {
						return EpicResult{OpID: r.OpID}, err
					}
				}
				if session != "" {
					// The retry reconciles the Epic its first run opened.
					preview.Replayed, preview.Plan.For, preview.Plan.Ref, preview.Ref = true, prev.For, prev.Ref, prev.Ref
					owner, err := e.ownerOf(o.hub, session)
					preview.Plan.Project = e.seatNamed(ctx, owner.Project)
					return preview, err
				}
			}
		}
		plan, err := precheck()
		if err != nil {
			return EpicResult{OpID: r.OpID}, err
		}
		_, _, base, err := e.acquireWorktree(ctx, by, plan, name, physical, r.OpID, true)
		if err != nil {
			return EpicResult{OpID: r.OpID}, err
		}
		preview.Plan.For = o.task
		preview.Plan.NoWorktree, preview.Plan.WorktreeBase, preview.Plan.Project = plan.none, base, e.seatNamed(ctx, o.project)
		preview.AlsoOpen = e.alsoOpen(ctx, o, physical, "")
		return preview, nil
	}
	var rec *store.EpicOpRecord
	// release frees LockEpicLifecycle, which an op id takes from its look-up on
	// and every other open just before it asks Rex: once the new session is
	// recorded, or on any return before.
	release := func() {}
	defer func() { release() }()
	if r.OpID != "" {
		// Held from the look-up until the new session is recorded, so two
		// runs of one op id create one session between them.
		unlock, err := e.Store.LockEpicLifecycle(ctx)
		if err != nil {
			return EpicResult{}, err
		}
		prev, found, err := e.Store.EpicOp(store.EpicOpOpen, r.OpID)
		if err != nil {
			unlock()
			return EpicResult{}, err
		}
		if found {
			if err := sameOpenOp(prev, hash, o.server, project, r.For); err != nil {
				unlock()
				return EpicResult{OpID: r.OpID}, err
			}
			o.openFor(prev)
		}
		switch {
		case found && prev.SessionID == "":
			// The first run asked Rex for its session and ended before
			// recording which: find it, or learn that there is none.
			if found, err = e.adoptCreated(ctx, &prev, crewName, name); err != nil {
				unlock()
				return EpicResult{OpID: r.OpID}, err
			}
		}
		if found {
			unlock()
			return e.reconcileOpen(ctx, o, prev, o.lifecycle(prev.SessionID, name, physical, crewName, r.OpID), grant)
		}
		release = unlock
		rec = &store.EpicOpRecord{Kind: store.EpicOpOpen, OpID: r.OpID, RequestHash: hash, Name: name, Ref: o.ref, Server: o.server, Project: o.project.Name, For: o.task, PersonalHandle: o.handle, PersonalSessionID: o.session, Seat: o.seat, CreatedAt: e.Now().UTC()}
	}
	plan, err := precheck()
	if err != nil {
		return EpicResult{OpID: r.OpID}, err
	}
	// The lead's worktree, before its trust and its pane: a retry of the op
	// gets the slot its first run took, while git-slot holds its lease.
	var wt *EpicWorktree
	var acq *store.SlotAcquisition
	var wtBase *WorktreeBase
	if plan.none == "" || r.OpID != "" {
		// With no worktree planned, a keyed retry still refuses while its
		// first run's slot is not released.
		wt, acq, wtBase, err = e.acquireWorktree(ctx, by, plan, name, physical, r.OpID, false)
		if err != nil {
			return EpicResult{OpID: r.OpID}, err
		}
	}
	// abandon is a failure from here until Rex is asked for the session:
	// none was started, so the slot is released (releaseSlot).
	abandon := func(err error) error {
		if acq == nil || acq.State != store.AcqHeld {
			return err
		}
		rel := e.releaseSlot(ctx, acq)
		return fmt.Errorf("%w (the Epic's worktree %s: %s)", err, acq.Slot, rel.Outcome)
	}
	start := dir
	if wt != nil {
		start = wt.Dir
		brief += worktreeBrief(wt, physical, "")
		if wtBase != nil && wtBase.Fallback != "" && wtBase.Fallback != baseNoRemote {
			fmt.Fprintf(Diagnostics, "the Epic's worktree starts at HEAD %s, not its remote's default branch: %s\n", wtBase.Commit, wtBase.Fallback)
		}
	} else {
		brief += worktreeBrief(nil, dir, plan.none)
		fmt.Fprintf(Diagnostics, "the Epic's lead starts in %s: %s\n", dir, plan.none)
	}
	// The lead's folder trust before the session exists: an Epic either
	// starts with no dialog in its pane or does not start.
	if err := e.trustGate().Preflight(ctx, start, kind); err != nil {
		if trust.Refusal(err) {
			return EpicResult{OpID: r.OpID}, abandon(refusal(fault.PermissionDenied, "refused", "%v", err))
		}
		return EpicResult{OpID: r.OpID}, abandon(fmt.Errorf("trust preflight: %w", err))
	}
	// The lead's tab keeps Rex's placeholder name, so it follows its agent
	// (core.FollowTab). Its handle is reserved and its mailbox made before
	// the session starts it (provision.go).
	leadRes, leadHandle, err := e.reserveHandle(ctx, kind)
	if err != nil {
		return EpicResult{OpID: r.OpID}, abandon(fmt.Errorf("reserve the %s's handle: %w", lead, err))
	}
	// The lead is the execution plane's from its first instruction: the fence
	// bootstrap records its process before it execs the harness (Rule 0).
	leadCmd := withReservation(leadRes, withLaunchEnv(leadLaunch, e.withTrust(start, leadLaunch.Args(kind, startCommand(kind, brief)))))
	panes := []rex.Pane{
		{Label: lead + core.PaneSeparator + task, Dir: start, Command: e.fenceLaunch(FenceEpic, string(leadHandle), leadCmd)},
	}
	if acq != nil {
		// The lead's launch, so a close finds this slot even if the run
		// dies before recording the session it creates.
		acq.LeadHandle, acq.LeadLaunch, acq.UpdatedAt = leadHandle, store.LaunchID(leadRes), e.Now().UTC()
		if err := e.Store.PutSlotAcquisition(*acq); err != nil {
			e.dropReservation(leadRes)
			return EpicResult{OpID: r.OpID}, abandon(fmt.Errorf("record the lead's launch in the Epic's worktree: %w", err))
		}
	}
	if rec == nil {
		// Asked again where nobody can appoint, dismiss, or take the project's
		// Epics meanwhile; an op id asked it under the lock it holds.
		unlock, err := e.Store.LockEpicLifecycle(ctx)
		if err == nil {
			release = unlock
			err = allowed()
		}
		if err != nil {
			e.dropReservation(leadRes)
			return EpicResult{}, abandon(err)
		}
	}
	// The sessions Rex has, just before it is asked for the Epic's, so a
	// failure tells whether this run started one, and a retry which it was.
	prior, err := e.Rex.ListSessions(ctx)
	if err != nil {
		e.dropReservation(leadRes)
		return EpicResult{OpID: r.OpID}, abandon(fmt.Errorf("list Rex's sessions before creating the Epic's: %w", err))
	}
	if rec != nil {
		// Recorded before Rex is asked, with the sessions it had, so a retry
		// after any failure from here tells the session this run creates.
		rec.State, rec.PriorSessions, rec.LeadHandle, rec.LeadLaunch, rec.UpdatedAt = store.EpicCreating, prior, leadHandle, store.LaunchID(leadRes), e.Now().UTC()
		if wt != nil {
			rec.WorktreeDir, rec.WorktreeBranch = wt.Dir, wt.Branch
		}
		if err := e.Store.PutEpicOp(*rec); err != nil {
			e.dropReservation(leadRes)
			return EpicResult{OpID: r.OpID}, abandon(fmt.Errorf("record --op-id %q before creating the Epic's session: %w", r.OpID, err))
		}
	}
	session, blocks, policyErr, crewErr, notaryErr, err := e.newEpicSession(ctx, name, panes, crewName, o, grant, r.OpID, acq)
	if err != nil {
		// Rex was not asked: the names are free again. After an ambiguous
		// reply (it may have started the panes) they stay reserved until
		// they expire, so the panes it did start still take them.
		notAsked := errors.Is(err, errEpicNotAsked)
		if notAsked {
			e.dropReservation(leadRes)
		}
		unstarted := notAsked || e.noNewSession(ctx, prior)
		if rec != nil && unstarted {
			e.dropUnstartedOp(*rec)
		}
		err = fmt.Errorf("create the Epic's session: %w", err)
		if unstarted {
			// No session was started: its slot is released.
			err = abandon(err)
		}
		return EpicResult{OpID: r.OpID}, err
	}
	res := EpicResult{SessionID: session, Lead: EpicLead{Role: lead, EpicAgent: EpicAgent{Block: blocks[0], harness: kind}}, OpID: r.OpID, Ref: o.ref, Hub: o.hub.Dir(), NoHub: o.noHub(),
		Project: e.seatNamed(ctx, o.project), For: o.task, Worktree: wt, NoWorktree: plan.none, WorktreeBase: wtBase}
	if res.NoHub {
		fmt.Fprintf(Diagnostics, "no Hub directory is configured: the Epic %s opened unlinked (--hub DIR, `corex hub add DIR`, or ~/me links one)\n", session)
	}
	var errs []error
	if policyErr != nil {
		errs = append(errs, fmt.Errorf("record the Epic policy: %w", policyErr))
	}
	if crewErr != nil {
		errs = append(errs, fmt.Errorf("record the crew: %w", crewErr))
	}
	if notaryErr != nil {
		errs = append(errs, fmt.Errorf("notarize the grant: %w", notaryErr))
	} else {
		res.GoalPath, res.GrantPath = e.grantPaths(session)
	}
	// Recorded before any wait, so a run that dies or times out from here on
	// leaves the session to reconcile.
	seed := o.lifecycle(session, name, physical, crewName, r.OpID)
	if rec != nil {
		rec.SessionID, rec.LeadBlock, rec.PriorSessions = session, blocks[0], nil
	}
	lc, err := e.startEpic(ctx, o, seed, blocks[0], op.By(), rec)
	release()
	release = func() {}
	switch {
	case err == nil:
		res.LifecycleState = lc.State
	case rec != nil:
		// Not waited on: a retry of the same op id finds this session in
		// Rex (adoptCreated) and carries on from there.
		return res, fmt.Errorf("the Epic session %s started, but recording it under --op-id %q failed (retry with the same op id to carry on with it): %w", session, r.OpID, err)
	default:
		errs = append(errs, fmt.Errorf("record the lifecycle: %w", err))
	}
	// Linked before the lead is adopted, so the Operator can write to it the
	// moment it is.
	if res.Linked, err = e.linkEpic(ctx, o, session); err != nil {
		errs = append(errs, fmt.Errorf("link: %w", err))
	}
	if err := e.ensureSupervisorForEpic(session, o.hub.Dir()); err != nil {
		fmt.Fprintf(Diagnostics, "start supervisor for %s: %v\n", session, err)
	}
	res.AlsoOpen = e.alsoOpen(ctx, o, physical, session)
	errs = append(errs, e.awaitEpicAgents(ctx, &res)...)
	if res.Lead.Status == core.StartupAdopted {
		if lc, err := e.lockedAdvanceEpic(ctx, seed, store.EpicOpened, rec); err != nil {
			errs = append(errs, fmt.Errorf("record the lifecycle: %w", err))
		} else {
			res.LifecycleState = lc.State
		}
	}
	return res, errors.Join(errs...)
}

// newEpicSession creates the Epic's session, records its delegated Epic
// policy (every Epic's, whoever asked for it: Claim C23), with crewName
// records it as the session's crew, and notarizes grant (notarize). The
// panes' agents start as the session is created, before its id is known
// here, so the steps run under the Epic-opening lock, which an adoption in a
// session of no policy waits for (awaitEpicPolicy): the lead is not adopted,
// and briefed, before its crew and the grant its start notice names are
// recorded. The lifecycle lock is taken only for the records, after Rex
// created the session. policyErr, crewErr, and notaryErr are what could not
// be recorded; the session stands.
func (e Env) newEpicSession(ctx context.Context, name string, panes []rex.Pane, crewName string, by opener, grant epicGrant, openOpID string, acq *store.SlotAcquisition) (session string, blocks []string, policyErr, crewErr, notaryErr, err error) {
	unlockOpening, err := e.Store.LockEpicOpening(ctx)
	if err != nil {
		return "", nil, nil, nil, nil, fmt.Errorf("%w: %v", errEpicNotAsked, err)
	}
	defer unlockOpening()
	session, _, blocks, err = e.Rex.NewSession(ctx, name, panes)
	if err != nil {
		return session, blocks, nil, nil, nil, err
	}
	if acq != nil {
		// The Epic's worktree names the session first, before anything else
		// does: the close takes a slot by its own record (or its lead's
		// launch), never by a record a replay could write as well.
		acq.SessionID, acq.UpdatedAt = session, e.Now().UTC()
		if err := e.Store.PutSlotAcquisition(*acq); err != nil {
			fmt.Fprintf(Diagnostics, "record the session %s in the Epic's worktree %s: %v\n", session, acq.Path, err)
		}
	}
	// The session runs now: its records are written even when the caller's
	// context ends meanwhile, within a bound, since its agents' adoptions
	// stop waiting for them once the opening lock is released.
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), epicRecordFor)
	defer cancel()
	unlock, err := e.Store.LockLifecycle(rctx)
	if err != nil {
		err = fmt.Errorf("the session was created, but its records were not: %w", err)
		if crewName != "" {
			crewErr = err
		}
		return session, blocks, err, crewErr, err, nil
	}
	defer unlock()
	now := e.Now().UTC()
	p := epicPolicy(session, by.server, crewName, by.op.By(), now)
	p.OpenOpID = openOpID
	policyErr = errors.Join(e.Store.PutSessionPolicy(p), e.putOrigin(by, session))
	if crewName != "" {
		crewErr = e.Store.PutSessionCrew(session, store.SessionCrew{Crew: crewName, ClaimedBy: by.op.By(), ClaimedAt: now})
	}
	return session, blocks, policyErr, crewErr, e.notarize(session, by.op, grant), nil
}

// errEpicNotAsked is an Epic whose session Rex was never asked to create.
var errEpicNotAsked = errors.New("Rex was not asked for the session")

// epicRecordFor bounds recording a created Epic session's policy, crew, and
// grant: the lifecycle lock is held for local file I/O only.
const epicRecordFor = 10 * time.Second

// epicPolicy is the policy of an Epic's session: led by its crew's lead role
// (epicLead).
func epicPolicy(session, server, crewName string, by core.Handle, at time.Time) store.SessionPolicy {
	return store.SessionPolicy{Kind: store.PolicyEpic, SessionID: session, Server: server, LeadRole: epicLead(crewName), Crew: crewName, CreatedBy: by, CreatedAt: at}
}

// maxSessionLabel is the longest session label Rex takes (session.create).
const maxSessionLabel = 128

// epicGrant is what an Epic is opened on, read once before its session
// exists: the user's words and the goal contract, from its file (goal) or
// piped in (piped), with the contract's text as read then.
type epicGrant struct {
	asked string
	goal  string // the contract file's absolute path; "" when piped or none
	text  string // the contract's text; "" when there is none
	piped bool
}

// readEpicGrant reads r's grant: a contract file must be a readable regular
// file, a piped contract non-blank UTF-8 of at most EpicGoalMax bytes, and
// one of a contract or the user's words is needed.
func readEpicGrant(r EpicRequest) (epicGrant, error) {
	g := epicGrant{asked: r.Asked}
	switch {
	case r.Goal != "" && r.GoalText != "":
		return g, fmt.Errorf("%w: pass the goal contract as a file or piped in (--goal -), not both", ErrUsage)
	case r.GoalText != "":
		if len(r.GoalText) > EpicGoalMax || !utf8.ValidString(r.GoalText) || strings.TrimSpace(r.GoalText) == "" {
			return g, fmt.Errorf("%w: a goal contract piped in with --goal - is non-blank UTF-8 of at most %d bytes", ErrUsage, EpicGoalMax)
		}
		g.text, g.piped = r.GoalText, true
	case r.Goal != "":
		goal, err := filepath.Abs(r.Goal)
		if err != nil {
			return g, err
		}
		info, err := os.Stat(goal)
		if err != nil || !info.Mode().IsRegular() {
			return g, refusal(fault.PermissionDenied, "refused", "the goal contract %s is not a readable file, so it grants nothing", r.Goal)
		}
		b, err := os.ReadFile(goal)
		if err != nil {
			return g, refusal(fault.PermissionDenied, "refused", "the goal contract %s is not a readable file, so it grants nothing", r.Goal)
		}
		g.goal, g.text = goal, string(b)
	case r.Asked == "":
		return g, refusal(fault.PermissionDenied, "refused", "starting an Epic needs its goal contract (--goal <file>, or --goal - to pipe it in) or the user's own words asking for it (--asked \"<their words>\"), or both")
	}
	if r.ExpectedGoalSHA256 != "" {
		if !validSHA256Hex(r.ExpectedGoalSHA256) {
			return g, fmt.Errorf("%w: --expected-goal-sha256 must be 64 lowercase hex digits", ErrUsage)
		}
		if g.goal == "" && !g.piped {
			return g, fmt.Errorf("%w: --expected-goal-sha256 requires --goal", ErrUsage)
		}
		if actual := store.ContractDigest([]byte(g.text)); actual != r.ExpectedGoalSHA256 {
			return g, refusal(fault.Conflict, "goal_sha256_mismatch", "the goal contract digest is %s, not the expected %s", actual, r.ExpectedGoalSHA256).
				With("expected_goal_sha256", r.ExpectedGoalSHA256).With("actual_goal_sha256", actual)
		}
	}
	return g, nil
}

// leadBrief is the lead's first prompt: run the goal contract, which
// is its grant, or the user's words as they asked. A piped contract has no
// path until the session exists, so the lead finds it on the Goal: line of
// its start notice (grantLines), which adoption gives it only once the
// grant is notarized. A design Epic's lead runs no goal: it gets the
// read-only deliberation brief (designBrief) instead.
func leadBrief(g epicGrant, crewName, dir string) string {
	if crewName == designCrew {
		return designBrief(g, dir)
	}
	var at string
	switch {
	case g.goal != "":
		at = "at " + g.goal
	case g.piped:
		at = "at the path on the `Goal:` line of your AMQ start notice"
	default:
		return g.asked
	}
	// make-goal's prompt for a contract kept in a file, whole: run-goal ends
	// at either exit, so a run whose Slices are all blocked hands back. The
	// rest is only what the adapter knows (how to summon the reviewer, the
	// hand-back, the view); run-goal alone owns how many Slices run, in what
	// order, and how review findings are ruled.
	return "Load skill run-goal. Execute the goal contract " + at + "; it is the grant. " +
		"Done when every DONE WHEN line holds on fresh evidence, or when every Slice left is blocked " +
		"(a thrash fuse, a Boundaries item, or a Slice it builds on) and the hand-back lists each under Blocked on me. " +
		"The grant receipt in your start notice is that grant, checked: with `complete: true` you need no `corex epic grant` before you begin. " +
		"run-goal sets the Slices and their review; when it calls for a reviewer, summon it with its first range, " +
		"`corex agent summon reviewer --subject \"<Slice>\" --body @<file> --progress S1=review`, naming each branch and its base (it cites the grant by itself), " +
		"send later ranges with `corex mail reply <id of its answer> --kind review_request --body @<file> --progress S1=review`, end your turn after each (its answer arrives as a notice), close it with `corex agent retire <handle>`, " +
		"and end with `corex epic handback @<file>`. " +
		"The user sees each Slice's stage: name them once they are split, `corex epic progress \"S1=implementing:<title>\" \"S2=queued:<title>\" --branch S1=<branch>`, " +
		"which keeps title and branch from then on. A message that changes a stage records it with its `--progress`, epic handback too: run no `epic progress` beside it. " +
		"When no message does: `corex epic progress S1=done S2=implementing --branch S2=<branch>`. " +
		"These commands are whole: none needs its --help read first. The stages are " + store.Stages + ". " +
		"That and the hand-back are your whole report: the personal agent reads them, and takes no mail from you."
}

// clientBrief is brief for the lead of an Epic a client program opened
// (EpicRequest.OpenedBy). Its user reads nothing but the lead's questions and
// hand-backs, so it says how each is made. The user's words, when they are
// the whole grant, come after it: a message that starts with "/" is then no
// command of the lead's harness.
func clientBrief(g epicGrant, brief string) string {
	const rules = "You work for someone who talks to you through a client program, not in this pane: they see only your questions and your hand-backs. " +
		"When you need an answer only they can give, run `corex epic ask \"<question>\" [--choice \"<answer>\"]…` and end your turn; the answer arrives as the Operator's message. " +
		"When a piece of work they asked for is finished, or cannot go on, end it with `corex epic handback @<file>`: its text is your whole reply to them, so write it for them to read. " +
		"Their later messages ask for more work or for changes, and each piece ends in a hand-back of its own."
	if g.goal != "" || g.piped {
		return rules + " The goal contract says what to ask: a call it reserves and does not tell you to ask is no question, and goes under Blocked on me in the hand-back.\n\n" + brief
	}
	return rules + "\n\nTheir message:\n\n" + brief + "\n\n(End of their message.)"
}

// designCloseSteps names the design crew conventions' steps that hold the
// closing round and the report. designBrief points at them instead of
// restating them, so a user's own conventions and the built-in ones are the
// only copy of those rules.
const designCloseSteps = "Close and Report"

// designBrief is a design Epic's lead's first prompt. A design Epic writes
// no product code and runs no goal contract (so never run-goal): its lead
// chairs the design crew's deliberation, seats a council of architects
// beside itself, drafts the spec and goal files outside the repository,
// checks each goal file, and hands the drafts back as byte-for-byte
// artifacts, which the user's personal agent materializes. The grant's path
// exists only once the session does, so the lead reads it on the Grant:
// line of its start notice.
func designBrief(g epicGrant, dir string) string {
	var ask string
	switch {
	case g.goal != "":
		ask = "The question is the brief at " + g.goal + " (the path on the `Goal:` line of your AMQ start notice)."
	case g.piped:
		ask = "The question is the brief at the path on the `Goal:` line of your AMQ start notice."
	default:
		ask = "The question, in the user's words: " + g.asked
	}
	return "You lead a design Epic: a read-only deliberation that ends in drafts, not code. " + ask + "\n\n" +
		"1. Chair it by the design crew's conventions (your start notice carries them): seal your own proposal first, broadcast every proposal verbatim, relay the debate, and draft `spec.md`.\n" +
		"2. Convene the council of architects beside you: `corex agent summon architect --council --cwd " + dir + " --grant <the path on the Grant: line of your start notice> --kind brainstorm --subject \"<the question in a few words>\" --body @<the question file>`. You hold your own harness's seat; one architect starts on each other harness.\n" +
		"3. Edit nothing in " + dir + ", and let no member edit it: read it, and probe only outside it. Draft `spec.md` and one goal file per Goal (`NN-<slug>.md`) in a run directory or a temporary directory of your own, never in the repository.\n" +
		"4. Check each goal file with make-goal's linter (`python3 <make-goal skill dir>/scripts/lint_goal.py <file>`) and fix every FAIL.\n" +
		"5. Close and report exactly as the conventions' " + designCloseSteps + " steps say; this brief does not restate them.\n" +
		"6. Hand back the report and the drafts byte for byte: `corex epic handback @<report file> --artifact spec.md=@<draft dir>/spec.r<N>.md --artifact 01-<slug>.md=@<draft dir>/01-<slug>.md` (one --artifact per file; `spec.md` is the last round's snapshot). The user's personal agent materializes them; a revision the user asks for comes back to you, and you hand back again.\n" +
		"7. Report each deliberation round and stage as it moves so the user can follow progress: `corex epic progress \"R1=implementing:Proposals\" \"R2=queued:Debate\" \"R3=queued:Draft spec\"` (the stages are " + store.Stages + "), or pass `--progress` on `agent summon`, `mail send`/`mail reply`, and `epic handback`."
}

// notarize keeps g for session as the personal agent by relayed it: a piped
// contract as the session's goal.md, then the read-only grant
// (store.PutGrant), once; a retry keeps what the first run wrote.
func (e Env) notarize(session string, by Operator, g epicGrant) error {
	contract := g.goal
	if g.piped {
		if err := e.Store.PutGoal(session, g.text); err != nil {
			return err
		}
		contract = e.Paths.GoalPath(session)
	}
	rec := store.Grant{Asked: g.asked, RelayedBy: by.By(), RelayedRole: by.GrantRole(), RelayedAt: e.Now().UTC(), SessionID: session, Contract: contract}
	if contract != "" {
		rec.ContractSHA256 = store.ContractDigest([]byte(g.text))
	}
	_, err := e.Store.PutGrant(rec)
	return err
}

// grantPaths are the goal contract and readable grant of session's
// notarized grant, at its head revision; both "" when it has none (or it
// cannot be read).
func (e Env) grantPaths(session string) (goal, grant string) {
	g, ok, err := e.grantHead(session)
	if err != nil || !ok {
		return "", ""
	}
	return g.Goal, g.Grant
}

// grantHead is where session's grant stands: its head Revision, the
// readable Grant of it (grant.md for r1, grants/r<K>.md after), and the
// Goal contract it runs ("" for words alone). ok is false when the Epic
// has no grant. Each reader of an Epic's goal or grant (epic show, epic
// list, the start notice) names this one, never the opening alone.
type grantHeadPaths struct {
	Revision    int
	Goal, Grant string
}

func (e Env) grantHead(session string) (grantHeadPaths, bool, error) {
	chain, ok, err := e.Store.GrantChain(session)
	if err != nil || !ok {
		return grantHeadPaths{}, false, err
	}
	k := chain.Head().Revision
	goal, _ := contractOf(chain, k)
	return grantHeadPaths{Revision: k, Goal: goal, Grant: e.Paths.RevisionMarkdownPath(session, k)}, true, nil
}

// withTrust carries into an Antigravity or Pi session in dir the trust the
// user gave its project (trust.Gate.Args); any other command is unchanged.
func (e Env) withTrust(dir string, cmd []string) []string {
	return e.trustGate().Args(dir, cmd)
}

// trustGate is folder trust under the harnesses' home, the adapter's config
// directory (its book), and its state directory (logs/trust.log).
func (e Env) trustGate() trust.Gate {
	return trust.Gate{Stores: trust.StoresFor(e.TranscriptHome, e.Getenv), Config: e.ConfigDir, State: e.Paths.Home, Now: e.Now, Codex: e.Codex, Diagnostics: Diagnostics}
}
