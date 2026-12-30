package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/fsutil"
	"github.com/loaful/corex/internal/store"
)

// A project (core.Project) is two facts, each written in one place. Which project an
// agent has is its identity's, recorded at the handle's first adoption and
// never changed. Who holds a project is a lease's: at most one live lease holds
// it, decided as the lease is committed (sitDown), so a holder that leaves or
// dies leaves the project free with no record to clear, and an agent that found
// it held gets it at its next adoption at the earliest.

// projectIn is the project whose folder is cwd, in the Hub directory hub; ok is
// false for every other directory, one inside a project's folder included.
func projectIn(hub, cwd string) (d core.Project, ok bool, err error) {
	if hub == "" || cwd == "" {
		return core.Project{}, false, nil
	}
	dir, err := fsutil.ResolvePath(cwd)
	if err != nil {
		return core.Project{}, false, err
	}
	projects, err := os.Stat(core.ProjectsDir(hub))
	if errors.Is(err, fs.ErrNotExist) {
		return core.Project{}, false, nil
	}
	if err != nil {
		return core.Project{}, false, err
	}
	if up, err := os.Stat(filepath.Dir(dir)); err != nil || !os.SameFile(up, projects) {
		return core.Project{}, false, err
	}
	return projectNamed(hub, filepath.Base(dir))
}

// projectNamed is the project name of the Hub directory hub, while it has a folder.
// On a filesystem that takes several spellings for one folder (macOS), the
// project has the folder's own: one folder is never two projects.
func projectNamed(hub, name string) (d core.Project, ok bool, err error) {
	if hub == "" || !core.ValidProjectName(name) {
		return core.Project{}, false, nil
	}
	asked, err := os.Lstat(core.Project{Hub: hub, Name: name}.Folder())
	if errors.Is(err, fs.ErrNotExist) {
		return core.Project{}, false, nil
	}
	if err != nil || !asked.IsDir() {
		return core.Project{}, false, err
	}
	all, err := projectsOf(hub)
	if err != nil {
		return core.Project{}, false, err
	}
	if d := (core.Project{Hub: hub, Name: name}); slices.Contains(all, d) {
		return d, true, nil
	}
	for _, d := range all {
		if st, err := os.Lstat(d.Folder()); err == nil && os.SameFile(st, asked) {
			return d, true, nil
		}
	}
	return core.Project{}, false, nil
}

// projectsOf lists the projects of the Hub directory hub, by name: each folder
// directly under its projects directory. A link to a folder is none, since an
// agent opened there works elsewhere.
func projectsOf(hub string) ([]core.Project, error) {
	ents, err := os.ReadDir(core.ProjectsDir(hub))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []core.Project
	for _, ent := range ents {
		if ent.IsDir() && core.ValidProjectName(ent.Name()) {
			out = append(out, core.Project{Hub: hub, Name: ent.Name()})
		}
	}
	return out, nil
}

// holds reports whether a holds the project d now.
func (a agent) holds(d core.Project) bool {
	return !d.IsZero() && a.Live() && a.lease.HoldsProject && a.Project == d
}

// offProject reports whether a has a project and does not hold it.
func (a agent) offProject() bool { return !a.Project.IsZero() && !a.holds(a.Project) }

// projectHolder is the agent among recs that holds d.
func projectHolder(recs []agent, d core.Project) (agent, bool) {
	i := slices.IndexFunc(recs, func(r agent) bool { return r.holds(d) })
	if i < 0 {
		return agent{}, false
	}
	return recs[i], true
}

// projectProbeFor bounds how long Rex is asked whether the holder of a project is
// still there. The one who asks is another agent, whose own start waits for
// the answer.
const projectProbeFor = time.Second

// projectHolderGone is ghostReason of cur, which holds a project. One Rex does not
// answer for in time still holds it.
func (e Env) projectHolderGone(ctx context.Context, cur agent) (string, bool) {
	ctx, cancel := context.WithTimeout(ctx, projectProbeFor)
	defer cancel()
	return e.ghostReason(ctx, cur)
}

// probeProjectHolder judges, for a probe, the other agent that holds d; nil when
// none does.
func (e Env) probeProjectHolder(ctx context.Context, recs []agent, d core.Project, self core.Handle) *holderVerdict {
	cur, ok := projectHolder(recs, d)
	if !ok || cur.Handle == self {
		return nil
	}
	reason, gone := e.projectHolderGone(ctx, cur)
	return &holderVerdict{holder: cur, reason: reason, gone: gone}
}

// sitDown decides whether the agent about to be leased l, whose project is d,
// holds it from this adoption on: when nobody else does, when the one that
// does is in l's block, which l replaces, or when it was proven gone (judged,
// by the probe), which releases and returns it. A holder the probe did not
// judge was adopted or moved since, so it lives. A project whose holder is being
// replaced is kept for the agent that starts there (keptFrom). The caller holds
// LockLifecycle and commits l before it lets go, so of two agents that sit
// down at once one finds the other.
func (e Env) sitDown(d core.Project, l store.Lease, judged *holderVerdict, at time.Time) (holds bool, left *agent, err error) {
	if kept, err := e.keptFrom(d, l.Handle); err != nil || kept {
		return false, nil, err
	}
	recs, err := e.agents()
	if err != nil {
		return false, nil, err
	}
	cur, ok := projectHolder(recs, d)
	switch {
	case !ok || cur.Handle == l.Handle || cur.Server == l.Server && cur.BlockID == l.BlockID:
		return true, nil, nil
	case judged == nil || !judged.gone || !sameGhost(cur, judged.holder):
		return false, nil, nil
	}
	gone, err := e.releaseLease(cur, store.Departure{Reason: judged.reason, At: at, Unfinished: true})
	if err != nil {
		return false, nil, fmt.Errorf("release %s, which held the project %s: %w", cur.Handle, d.Name, err)
	}
	fmt.Fprintf(Diagnostics, "%s left the project %s (%s)\n", cur.Handle, d.Name, judged.reason)
	return true, &gone, nil
}

// Refusals of what a project does not let its agent do.
const (
	// reasonOffProject: the caller's own project is not its to act for.
	reasonOffProject = core.ReasonOffProject
	// reasonOtherProject: the holder of one project opens no Epic for another.
	reasonOtherProject = "other_project"
)

// refuseOffProject refuses what a, which has a project it does not hold, may not do
// until it does; nil for every other agent.
func (e Env) refuseOffProject(a agent, what string) error {
	if !a.offProject() {
		return nil
	}
	recs, err := e.agents()
	if err != nil {
		return err
	}
	holder, ok := projectHolder(recs, a.Project)
	if !ok {
		key, err := e.hubOfSession(a.SessionID)
		if err != nil {
			return err
		}
		when := "nobody holds the project now, and it gets it at its next start (/clear, or open it again)"
		if _, appointed, err := e.appointed(a.Project); err != nil {
			return err
		} else if appointed {
			when = "nobody holds the project now, and it gets it at the user's next prompt to it"
		}
		if key.Dir() != a.Project.Hub {
			when = "a project is held in a Rex session of its Hub, " + a.Project.Hub + ", which this one is not"
		}
		return refusal(fault.Conflict, reasonOffProject, "%s is of the project %s and does not hold it, so it %s: %s", a.Handle, a.Project.Name, what, when).
			With("project", a.Project.Name)
	}
	return refusal(fault.Conflict, reasonOffProject, "%s is of the project %s, which %s holds, so it %s: ask %s", a.Handle, a.Project.Name, holder.Handle, what, holder.Handle).
		With("project", a.Project.Name).With("holder", string(holder.Handle)).
		WithNext(fmt.Sprintf("corex mail send --to %s --subject \"…\" --body \"…\"", holder.Handle))
}

// projectChoice is the project an `epic open` is for: Named by --project, or the one
// its opener holds. Refused is why nothing may be opened for it, said only
// once the op id is known to have opened nothing: a retry starts nothing, so
// it is asked nothing.
type projectChoice struct {
	core.Project
	Named   bool
	Refused error
}

// openProject is the project an Epic that op opens, linked to the Hub directory
// hubDir, belongs to. A holder opens for its own project only, and an agent of a
// project it does not hold opens nothing; any other opener may name (flag) any
// project that has a folder, or say that the Epic is for none.
func (e Env) openProject(op Operator, hubDir, flag string, none bool) (c projectChoice, err error) {
	if none && flag != "" {
		return c, fmt.Errorf("%w: an Epic is for the project --project names, or with --no-project for none", ErrUsage)
	}
	c.Named = flag != ""
	if op.Personal() && !op.Agent.Project.IsZero() {
		c.Project = op.Agent.Project
		if c.Refused = e.refuseOffProject(*op.Agent, "opens no Epic"); c.Refused != nil {
			hubDir = c.Project.Hub
		} else if none {
			c.Refused = fmt.Errorf("%w: %s holds the project %s, and what it opens is for that project: leave --no-project out", ErrUsage, op.Agent.Handle, c.Project.Name)
		}
	}
	if !c.Named {
		return c, nil
	}
	if hubDir == "" {
		c.Project = core.Project{Name: flag}
		c.Refused = refusal(fault.FailedPrecondition, "no_hub", "--project names a project of a Hub, and no Hub directory is configured").WithNext("corex hub list")
		return c, nil
	}
	own := c.Project
	named, found, err := projectNamed(hubDir, flag)
	if err != nil {
		return c, fmt.Errorf("find the project %s: %w", flag, err)
	}
	if c.Project = named; !found {
		c.Project = core.Project{Hub: hubDir, Name: flag}
	}
	switch {
	case c.Refused != nil || c.Project == own:
	case !found:
		c.Refused = noSuchProject(hubDir, flag)
	case !own.IsZero():
		c.Refused = e.refuseOtherProject(*op.Agent, c.Project)
	}
	return c, nil
}

// refuseOtherProject refuses the Epic that a, the holder of a project, would open
// for the project d, and says how to reach d.
func (e Env) refuseOtherProject(a agent, d core.Project) error {
	recs, err := e.agents()
	if err != nil {
		return err
	}
	f := refusal(fault.Conflict, reasonOtherProject, "%s holds the project %s and opens Epics for no other", a.Handle, a.Project.Name).With("project", d.Name).
		WithNext("corex project send " + shellQuote(d.Name) + " --body \"…\"")
	if holder, ok := projectHolder(recs, d); ok {
		return f.With("holder", string(holder.Handle)).
			WithHint(fmt.Sprintf("write to the project %s what the Epic is for: %s holds it", d.Name, holder.Handle))
	}
	if _, ok, err := e.appointed(d); err != nil {
		return err
	} else if ok {
		return f.WithHint(fmt.Sprintf("write to the project %s what the Epic is for: nobody holds it now, and the message opens its Coordinator", d.Name))
	}
	return f.WithHint(fmt.Sprintf("write to the project %s what the Epic is for: nobody holds it now, and the message waits for the agent the user opens in %s", d.Name, d.Folder()))
}

// noSuchProject refuses a name that is no project of the Hub directory hub.
func noSuchProject(hub, name string) *fault.Error {
	return fault.New(fault.NotFound, "the Hub %s has no project %q: a project is a folder directly under %s", hub, name, core.ProjectsDir(hub)).
		With("kind", "project").WithNext("corex project list")
}

// noHubForProject refuses a project command that no Hub directory answers.
func noHubForProject() *fault.Error {
	return fault.New(fault.FailedPrecondition, "a project is a folder of a Hub, and no Hub directory is configured").
		With("reason", "no_hub").WithNext("corex hub list")
}

// projectNotice is what rec's start notice says of its project: held to its holder,
// said to an agent that has the project and does not hold it, and neither to one
// that has none.
func (e Env) projectNotice(rec agent) (said string, held *core.HeldProject) {
	switch {
	case rec.Project.IsZero():
		return "", nil
	case rec.holds(rec.Project):
		epics, err := e.projectEpics(rec.Project)
		if err != nil {
			fmt.Fprintf(Diagnostics, "the open Epics of the project %s: %v\n", rec.Project.Name, err)
		}
		lines := make([]core.ProjectItem, len(epics))
		for i, x := range epics {
			lines[i] = x.item()
		}
		open, err := e.openMessages(rec.Project.Hub)
		if err != nil {
			fmt.Fprintf(Diagnostics, "%v\n", err)
		}
		var messages []core.ProjectItem
		for _, m := range open[rec.Project.Name] {
			messages = append(messages, core.ProjectItem{Full: m.line(), Short: fmt.Sprintf("hub:%d", m.Seq)})
		}
		_, appointed, err := e.appointed(rec.Project)
		if err != nil {
			fmt.Fprintf(Diagnostics, "the appointment of the project %s: %v\n", rec.Project.Name, err)
		}
		return "", &core.HeldProject{Project: rec.Project, Appointed: appointed, Messages: messages, Epics: lines}
	}
	recs, err := e.agents()
	if err != nil {
		fmt.Fprintf(Diagnostics, "who holds the project %s: %v\n", rec.Project.Name, err)
	}
	_, appointed, err := e.appointed(rec.Project)
	if err != nil {
		fmt.Fprintf(Diagnostics, "the appointment of the project %s: %v\n", rec.Project.Name, err)
	}
	if holder, ok := projectHolder(recs, rec.Project); ok {
		return core.BystanderNotice(rec.Project, holder.Handle, appointed), nil
	}
	key, err := e.hubOfSession(rec.SessionID)
	if err != nil {
		fmt.Fprintf(Diagnostics, "the Hub of %s: %v\n", rec.SessionID, err)
	}
	return core.EmptyProjectNotice(rec.Project, key.Dir() == rec.Project.Hub, appointed), nil
}

// ProjectEpic is an open Epic of a project, and what waits on it.
type ProjectEpic struct {
	SessionID      string     `json:"session_id"`
	Name           string     `json:"name,omitempty"`
	LifecycleState string     `json:"lifecycle_state,omitempty"`
	Waits          []TakeWait `json:"waits"`
	what           []string
}

// item is x in its holder's start notice: every entry that waits, with what it
// is, and in short by its number alone.
func (x ProjectEpic) item() core.ProjectItem {
	name := func(most int) string {
		if x.Name == "" {
			return x.SessionID
		}
		return oneLine(x.Name, most) + " (" + x.SessionID + ")"
	}
	if len(x.Waits) == 0 {
		return core.ProjectItem{Full: name(notifySummaryMax) + ": nothing waits", Short: name(projectNameShort)}
	}
	var full, short []string
	for i, w := range x.Waits {
		seq := fmt.Sprintf("hub:%d", w.Seq)
		full, short = append(full, seq+" "+x.what[i]), append(short, seq)
	}
	return core.ProjectItem{Full: name(notifySummaryMax) + ": " + strings.Join(full, "; "), Short: name(projectNameShort) + ": " + strings.Join(short, " ")}
}

// projectNameShort is the length of an Epic's name in a start notice that cannot
// say everything.
const projectNameShort = 24

// projectEpics is every open Epic that belongs to d, with what it waits on
// from its committed EpicState (openWaits), those that wait first and then by
// name.
func (e Env) projectEpics(d core.Project) ([]ProjectEpic, error) {
	links, err := e.Store.Links()
	if err != nil {
		return nil, err
	}
	out := []ProjectEpic{}
	for _, l := range links {
		session := l.Epic.SessionID
		if l.Hub == "" || l.Hub.Dir() != d.Hub || slices.ContainsFunc(out, func(x ProjectEpic) bool { return x.SessionID == session }) {
			continue
		}
		if owner, err := e.ownerOf(l.Hub, session); err != nil {
			return nil, err
		} else if owner.Project != d {
			continue
		}
		if st, err := e.epicStateOf(session); err != nil {
			return nil, err
		} else if st != epicOpen {
			continue
		}
		lc, _, err := e.epicLifecycleOf(session)
		if err != nil {
			return nil, err
		}
		waits, err := e.openWaits(l.Hub.Dir(), session)
		if err != nil {
			return nil, err
		}
		x := ProjectEpic{SessionID: session, Name: lc.Name, LifecycleState: lc.State, Waits: takeWaitsOf(waits)}
		for _, w := range waits {
			x.what = append(x.what, interventionWhat(w.Intervention))
		}
		out = append(out, x)
	}
	slices.SortStableFunc(out, func(a, b ProjectEpic) int {
		return cmp.Or(cmp.Compare(min(len(b.Waits), 1), min(len(a.Waits), 1)), cmp.Compare(a.Name, b.Name))
	})
	return out, nil
}

// ProjectSeat is a project as a command's result names it: its folder, which an
// agent is opened in to work there, and who holds it, nil for nobody.
type ProjectSeat struct {
	Name   string       `json:"name"`
	Folder string       `json:"folder"`
	Holder *core.Handle `json:"holder"`
}

// ProjectView is a project as `project list` shows it.
type ProjectView struct {
	ProjectSeat
	// Page is the page of the folder, which corex does not read.
	Page string `json:"page"`
	// Missing says the folder is gone while open Epics still belong to the
	// project, or messages wait there.
	Missing bool `json:"missing,omitempty"`
	// Appointed is the user's word that the project has a Coordinator, absent
	// while it has none.
	Appointed *AppointmentView `json:"appointed,omitempty"`
	// Coordinator is who it is and, while nobody is there, why; absent like
	// Appointed.
	Coordinator *CoordinatorView `json:"coordinator,omitempty"`
	// Epics are the project's open Epics.
	Epics []ProjectEpic `json:"epics"`
	// Messages are the messages to the project that nothing has answered.
	Messages []ProjectMessage `json:"messages"`
}

// seatOf is d with whoever holds it now. One whose pane or process is gone
// holds nothing, whether or not its lease was collected yet; one Rex cannot
// speak for still does.
func (e Env) seatOf(ctx context.Context, d core.Project) (ProjectSeat, error) {
	seat := ProjectSeat{Name: d.Name, Folder: d.Folder()}
	recs, err := e.agents()
	if err != nil {
		return seat, err
	}
	if cur, ok := projectHolder(recs, d); ok {
		if _, gone := e.projectHolderGone(ctx, cur); !gone {
			seat.Holder = &cur.Handle
		}
	}
	return seat, nil
}

// seatNamed is the seat of the project name of hub for an Epic's result, nil for
// no project or one that cannot be read, which is reported.
func (e Env) seatNamed(ctx context.Context, d core.Project) *ProjectSeat {
	if d.IsZero() {
		return nil
	}
	seat, err := e.seatOf(ctx, d)
	if err != nil {
		fmt.Fprintf(Diagnostics, "who holds the project %s: %v\n", d.Name, err)
	}
	return &seat
}

// ListProjects lists the projects of the Operator's Hub: each that has a folder,
// and each that an open Epic still belongs to, a message still waits at, or an
// appointment still names. name, when given, picks one.
func (e Env) ListProjects(ctx context.Context, getenv func(string) string, hub, name string) ([]ProjectView, error) {
	op, err := e.ResolveOperator(getenv)
	if err != nil {
		return nil, err
	}
	scope, err := e.cockpitScope(op, CockpitViewRequest{Hub: hub})
	if err != nil {
		return nil, err
	}
	if scope.hubDir == "" {
		return nil, noHubForProject()
	}
	projects, err := projectsOf(scope.hubDir)
	if err != nil {
		return nil, err
	}
	folders := len(projects)
	links, err := e.Store.Links()
	if err != nil {
		return nil, err
	}
	for _, l := range links {
		if l.Hub == "" || l.Hub.Dir() != scope.hubDir {
			continue
		}
		if o := e.linkOwner(l); !o.Project.IsZero() && !slices.Contains(projects, o.Project) {
			projects = append(projects, o.Project)
		}
	}
	appointments, err := e.appointmentsOf(scope.hubDir)
	if err != nil {
		return nil, err
	}
	for _, a := range appointments {
		if !slices.Contains(projects, a.Project) {
			projects = append(projects, a.Project)
		}
	}
	messages, err := e.openMessages(scope.hubDir)
	if err != nil {
		return nil, err
	}
	for _, name := range slices.Sorted(maps.Keys(messages)) {
		if d := (core.Project{Hub: scope.hubDir, Name: name}); !slices.Contains(projects, d) {
			projects = append(projects, d)
		}
	}
	out := []ProjectView{}
	for i, d := range projects {
		if name != "" && d.Name != name {
			continue
		}
		epics, err := e.projectEpics(d)
		if err != nil {
			return nil, err
		}
		waiting := messages[d.Name]
		if waiting == nil {
			waiting = []ProjectMessage{}
		}
		var appointed *AppointmentView
		if i := slices.IndexFunc(appointments, func(a store.Appointment) bool { return a.Project == d }); i >= 0 {
			appointed = viewAppointment(appointments[i])
		}
		if i >= folders && len(epics)+len(waiting) == 0 && appointed == nil {
			continue
		}
		seat, err := e.seatOf(ctx, d)
		if err != nil {
			return nil, err
		}
		v := ProjectView{ProjectSeat: seat, Page: d.Page(), Missing: i >= folders, Appointed: appointed, Epics: epics, Messages: waiting}
		if appointed != nil {
			o, _, err := e.Store.ProjectOpening(d)
			if err != nil {
				return nil, err
			}
			c := viewCoordinator(true, seat, o, false)
			v.Coordinator = &c
		}
		out = append(out, v)
	}
	if name != "" && len(out) == 0 {
		return nil, noSuchProject(scope.hubDir, name)
	}
	return out, nil
}
