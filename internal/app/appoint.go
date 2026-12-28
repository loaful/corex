package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/fsutil"
	"github.com/loaful/corex/internal/safegit"
	"github.com/loaful/corex/internal/store"
)

// A project has a Coordinator on the user's word alone (store.Appointment).
// The word is a fact of the project; that an agent coordinates is read from it
// and from who holds the project, never from what the agent is called.

// appointed is the appointment of d while it stands; ok is false for a project
// the user appointed nobody for.
func (e Env) appointed(d core.Project) (a store.Appointment, ok bool, err error) {
	a, ok, err = e.Store.Appointment(d)
	return a, ok && a.Stands(), err
}

// appointmentsOf are the standing appointments of the Hub directory hub.
func (e Env) appointmentsOf(hub string) ([]store.Appointment, error) {
	all, err := e.Store.Appointments(hub)
	return slices.DeleteFunc(all, func(a store.Appointment) bool { return !a.Stands() }), err
}

// standingRole is what an agent of role is called while its project is d and it
// holds the project or not. While the record cannot be read, which is reported,
// the agent keeps the name it has: not knowing is no word that it ended.
func (e Env) standingRole(role string, d core.Project, holds bool) string {
	if !core.IsPersonal(role) || !holds {
		return core.StandingRole(role, false)
	}
	_, ok, err := e.appointed(d)
	if err != nil {
		fmt.Fprintf(Diagnostics, "the appointment of the project %s: %v\n", d.Name, err)
		return role
	}
	return core.StandingRole(role, ok)
}

// turnSettles reports whether the turn the user starts with rec now changes
// what rec is in its project, which an adoption then settles: the name it goes
// by, after its project was given a Coordinator or lost it, or the project itself,
// for one that stood by in an appointed project nobody holds any more. Only the
// user's own prompt does: a doorbell is one too, and what rings must not make
// an agent of another conversation the project's.
func (e Env) turnSettles(ctx context.Context, kind core.Kind, rec agent, in HookInput) bool {
	if !core.IsPersonal(rec.Role) || rec.Project.IsZero() || !userPrompt(kind, in) {
		return false
	}
	holds := rec.holds(rec.Project)
	if e.standingRole(rec.Role, rec.Project, holds) != rec.Role {
		return true
	}
	if holds {
		return false
	}
	if _, ok, err := e.appointed(rec.Project); err != nil || !ok {
		return false
	}
	if kept, err := e.keptFrom(rec.Project, rec.Handle); err != nil || kept {
		return false
	}
	if key, err := e.hubOfSession(rec.SessionID); err != nil || key.Dir() != rec.Project.Hub {
		return false
	}
	recs, err := e.agents()
	if err != nil {
		return false
	}
	cur, held := projectHolder(recs, rec.Project)
	if held {
		_, gone := e.projectHolderGone(ctx, cur)
		return gone
	}
	return true
}

// userPrompt reports whether the prompt in carries is the user's own and no
// doorbell corex typed. A harness that delivers mail in process types none, and
// says nothing of its prompt; of any other a prompt that is not told is not
// known to be the user's.
func userPrompt(kind core.Kind, in HookInput) bool {
	if in.Prompt == "" {
		return kind.InProcess()
	}
	return !core.IsDoorbell(in.Prompt) && !core.IsCoordinatorPrompt(in.Prompt)
}

// NoRepository is the --repo of a project that has none.
const NoRepository = "none"

// AppointRequest asks for a Coordinator of a project, or changes what was
// asked before.
type AppointRequest struct {
	Hub, Project string
	// Repos are directories in the project's repositories, or NoRepository.
	Repos                  []string
	Harness, Model, Effort string
	// Replace opens a new agent though one holds the project, which then holds it no
	// more.
	Replace bool
	// Asked is the user's own words.
	Asked  string
	DryRun bool
}

// AppointmentView is a standing appointment as a command shows it.
type AppointmentView struct {
	Since   time.Time   `json:"since"`
	By      core.Handle `json:"by"`
	Asked   string      `json:"asked"`
	Repos   []string    `json:"repos"`
	Harness core.Kind   `json:"harness,omitempty"`
	Model   string      `json:"model,omitempty"`
	Effort  string      `json:"effort,omitempty"`
}

func viewAppointment(a store.Appointment) *AppointmentView {
	v := &AppointmentView{Since: a.Began.At, By: a.Began.By, Asked: a.Began.Asked, Repos: []string{}, Harness: a.Harness, Model: a.Model, Effort: a.Effort}
	for _, r := range a.Repos {
		v.Repos = append(v.Repos, r.Dir)
	}
	return v
}

// AppointResult is what an appointment comes to.
type AppointResult struct {
	Hub       string           `json:"hub"`
	Project   ProjectSeat      `json:"project"`
	Appointed *AppointmentView `json:"appointed"`
	// Coordinator is who it is now, and what came of opening one when nobody was
	// there or the one there was replaced.
	Coordinator CoordinatorView `json:"coordinator"`
	// Changed: the record is new, or says something else than before.
	Changed bool `json:"changed"`
	DryRun  bool `json:"dry_run,omitempty"`
}

// appointer refuses whoever may not say that a project has a Coordinator, or
// has none any more: only the user, and a personal agent that relays their
// words, do.
func appointer(op Operator, verb, project, asked string) error {
	if !op.User() && !op.Personal() {
		return refusal(fault.PermissionDenied, "refused", "a project gets and loses its Coordinator on the user's word, from their terminal or through a personal agent of the Hub").
			WithHint("tell the user what to run in a terminal: corex project " + verb + " " + shellQuote(project))
	}
	if strings.TrimSpace(asked) == "" {
		return fault.New(fault.ConfirmationRequired, "a project gets and loses its Coordinator on the user's word: give their own words (--asked)").
			WithHint("relay the user's words verbatim; never write them yourself")
	}
	return nil
}

// projectOf is the project that name names in the Hub of op's command: one that has
// a folder, or, for a project whose folder is gone, one with a record.
func (e Env) projectOf(op Operator, hub, name string) (core.Project, error) {
	scope, err := e.cockpitScope(op, CockpitViewRequest{Hub: hub})
	if err != nil {
		return core.Project{}, err
	}
	if scope.hubDir == "" {
		return core.Project{}, noHubForProject()
	}
	d, found, err := projectNamed(scope.hubDir, name)
	if err != nil {
		return core.Project{}, fmt.Errorf("find the project %s: %w", name, err)
	}
	if !found {
		d = core.Project{Hub: scope.hubDir, Name: name}
		if _, kept, err := e.Store.Appointment(d); err != nil {
			return d, err
		} else if !kept {
			return d, noSuchProject(scope.hubDir, name)
		}
	}
	return d, nil
}

// AppointProject records the user's word that a project has a
// Coordinator, or what they change about it. Whoever holds the project is it from
// then on, by every rule at once and by name from its own next turn; with
// nobody there, or one to replace, an agent is opened.
func (e Env) AppointProject(ctx context.Context, op Operator, r AppointRequest) (AppointResult, error) {
	var res AppointResult
	if err := appointer(op, "appoint", r.Project, r.Asked); err != nil {
		return res, err
	}
	d, err := e.projectOf(op, r.Hub, r.Project)
	if err != nil {
		return res, err
	}
	if st, err := os.Stat(d.Folder()); err != nil || !st.IsDir() {
		return res, noSuchProject(d.Hub, d.Name)
	}
	repos, err := repositories(ctx, r.Repos)
	if err != nil {
		return res, err
	}
	res, a, opens, words, err := e.recordAppointment(ctx, op, d, repos, r)
	e.ringWords(ctx, words)
	if err != nil {
		return res, err
	}
	if r.DryRun {
		return res, e.previewOpening(ctx, op, a, opens, r.Replace, &res)
	}
	var o store.ProjectOpening
	if opens {
		e.startProjectKeeper(ctx, d.Hub)
		wait, cancel := context.WithTimeout(ctx, openingAnswer)
		defer cancel()
		if o, err = e.awaitOpening(wait, d, func(o store.ProjectOpening) bool { return o.Want != nil || o.State == store.OpeningStarting }); err != nil {
			return res, err
		}
	}
	e.followProject(ctx, d)
	if res.Project, err = e.seatOf(ctx, d); err == nil {
		res.Coordinator = viewCoordinator(true, res.Project, o, opens)
	}
	return res, err
}

// recordAppointment is AppointProject's change of the records, under the lock every
// rule about the project reads them under: the appointment, which it returns,
// and the opening the user's word asks for, opens when there is one. A project
// that was paused is not any more. words are what it kept for askers that an end
// or a close before had not told, still to be rung.
func (e Env) recordAppointment(ctx context.Context, op Operator, d core.Project, repos []store.Repository, r AppointRequest) (res AppointResult, now store.Appointment, opens bool, words []store.HubInboxEntry, err error) {
	unlock, err := e.Store.LockEpicLifecycle(ctx)
	if err != nil {
		return res, now, false, words, err
	}
	defer unlock()
	if !r.DryRun {
		// What an end before left unsaid is lost with its record.
		if words, err = e.keepWords(ctx, d.Hub); err != nil {
			return res, now, false, words, err
		}
	}
	was, stands, err := e.appointed(d)
	if err != nil {
		return res, now, false, words, err
	}
	now = was
	if !stands {
		if len(r.Repos) == 0 {
			return res, now, false, words, e.repositoriesNeeded(ctx, d, r)
		}
		inbox, err := e.Store.HubInbox(d.Hub)
		if err != nil {
			return res, now, false, words, err
		}
		now = store.Appointment{Project: d, Began: store.AppointmentWord{At: e.Now().UTC(), By: op.By(), Asked: r.Asked}, Unknown: was.Unknown}
		if n := len(inbox); n > 0 {
			now.SinceSeq = inbox[n-1].Seq
		}
	}
	switch {
	case len(r.Repos) > 0 && len(repos) == 0:
		now.Repos = nil
	default:
		now.Repos = slices.Clip(now.Repos)
		for _, x := range repos {
			if !slices.Contains(now.Repos, x) {
				now.Repos = append(now.Repos, x)
			}
		}
	}
	if err := e.appointLaunch(d, &now, r); err != nil {
		return res, now, false, words, err
	}
	res = AppointResult{Hub: d.Hub, Appointed: viewAppointment(now), DryRun: r.DryRun, Changed: !stands || !slices.Equal(now.Repos, was.Repos) ||
		now.Harness != was.Harness || now.Model != was.Model || now.Effort != was.Effort}
	if res.Project, err = e.seatOf(ctx, d); err != nil {
		return res, now, false, words, err
	}
	opens = res.Project.Holder == nil || r.Replace
	if r.DryRun {
		return res, now, opens, words, nil
	}
	if res.Changed {
		if err := e.Store.PutAppointment(now); err != nil {
			return res, now, false, words, fmt.Errorf("record the appointment of the project %s: %w", d.Name, err)
		}
	}
	if !opens {
		return res, now, false, words, nil
	}
	_, err = e.Store.UpdateProjectOpening(ctx, d, func(o *store.ProjectOpening) bool {
		if o.State == store.OpeningStarting && !r.Replace {
			return false // the one under way is who the user asks for
		}
		o.Want = &store.ProjectWant{At: e.Now().UTC(), By: op.By(), Replace: r.Replace}
		if o.State != store.OpeningStarting {
			o.State, o.Reason, o.Detail, o.Next = "", "", "", ""
		}
		return true
	})
	return res, now, true, words, err
}

// previewOpening says in res what an appointment that opens an agent, or not,
// would come to.
func (e Env) previewOpening(ctx context.Context, op Operator, a store.Appointment, opens, replace bool, res *AppointResult) error {
	res.Coordinator = viewCoordinator(true, res.Project, store.ProjectOpening{}, false)
	if !opens {
		return nil
	}
	e.preview = true
	p, no := e.planOpening(ctx, openingWork{appointment: a, want: &store.ProjectWant{At: e.Now(), By: op.By(), Replace: replace}})
	if no != nil {
		res.Coordinator = CoordinatorView{Status: CoordinatorNotOpened, Harness: p.kind, Reason: no.reason, Detail: no.detail, Next: no.next}
		return nil
	}
	res.Coordinator = CoordinatorView{Status: CoordinatorStarting, Harness: p.kind, Model: p.launch.Model, Effort: p.launch.Effort}
	return nil
}

// appointLaunch puts what r says of the launch in a: a harness named anew
// starts from its own routing, and a model or an effort with no harness is the
// one's a Coordinator starts on now.
func (e Env) appointLaunch(d core.Project, a *store.Appointment, r AppointRequest) error {
	if r.Harness == "" && r.Model == "" && r.Effort == "" {
		return nil
	}
	kind := a.Harness
	if r.Harness != "" {
		k, err := core.ParseKind(r.Harness)
		if err != nil {
			return fmt.Errorf("%w: --harness: %v", ErrUsage, err)
		}
		if k != kind {
			a.Harness, a.Model, a.Effort = k, "", ""
		}
		kind = k
	}
	if kind == "" {
		route, err := e.route(d.Folder(), core.CoordinatorRole)
		if err != nil {
			return err
		}
		kind = route.Harnesses[0]
	}
	if r.Model != "" {
		a.Model = r.Model
	}
	if r.Effort != "" {
		a.Effort = r.Effort
	}
	a.Harness = kind
	if _, _, err := e.coordinatorLaunch(d, *a); err != nil {
		return fmt.Errorf("%w: %v", ErrUsage, err)
	}
	return nil
}

// repositories are the ones the --repo values dirs name; none for
// NoRepository, which stands alone.
func repositories(ctx context.Context, dirs []string) ([]store.Repository, error) {
	if slices.Contains(dirs, NoRepository) {
		if len(dirs) > 1 {
			return nil, fmt.Errorf("%w: --repo %s says that the project has no repository, so it takes no other", ErrUsage, NoRepository)
		}
		return nil, nil
	}
	var out []store.Repository
	for _, dir := range dirs {
		if st, err := os.Stat(dir); err != nil || !st.IsDir() {
			return nil, fmt.Errorf("%w: --repo %s is no directory (%s says that the project has none)", ErrUsage, dir, NoRepository)
		}
		r, err := repositoryOf(ctx, dir)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(out, r) {
			out = append(out, r)
		}
	}
	return out, nil
}

// repositoryOf is the repository dir is in, a linked worktree's the same as
// its main one's; dir itself when it is in none.
func repositoryOf(ctx context.Context, dir string) (store.Repository, error) {
	physical, err := fsutil.ResolvePath(dir)
	if err != nil {
		return store.Repository{}, err
	}
	common, err := safegit.CommonDir(ctx, physical)
	switch {
	case errors.Is(err, safegit.ErrNoWorkTree):
		return store.Repository{Dir: physical}, nil
	case err != nil:
		return store.Repository{}, err
	}
	r := store.Repository{Dir: common, Common: common}
	if filepath.Base(common) == ".git" {
		r.Dir = filepath.Dir(common)
	}
	return r, nil
}

// repositoriesNeeded refuses a first appointment that names no repository,
// with the ones the project's Epics worked in.
func (e Env) repositoriesNeeded(ctx context.Context, d core.Project, r AppointRequest) error {
	past, err := e.pastRepositories(ctx, d)
	if err != nil {
		return err
	}
	f := fault.New(fault.Usage, "name the repositories of the project %s with --repo, once for each, or say --repo %s: an Epic in one of them is then its Coordinator's alone to open", d.Name, NoRepository).
		With("reason", "no_repository").With("repos", past)
	next := "corex project appoint " + shellQuote(d.Name) + " --hub " + shellQuote(d.Hub)
	if len(past) == 0 {
		return f.WithHint("no Epic of the project worked in any yet").WithNext(next + " --repo " + NoRepository + " --asked " + shellQuote(r.Asked))
	}
	for _, dir := range past {
		next += " --repo " + shellQuote(dir)
	}
	return f.WithHint("the project's Epics worked in: " + strings.Join(past, ", ")).WithNext(next + " --asked " + shellQuote(r.Asked))
}

// pastRepositories are the repositories the Epics of the project d worked in, open
// or closed, and those of an appointment that ended. One whose directory is
// gone is left out.
func (e Env) pastRepositories(ctx context.Context, d core.Project) ([]string, error) {
	out := []string{}
	add := func(dir string) {
		if !slices.Contains(out, dir) {
			out = append(out, dir)
		}
	}
	was, _, err := e.Store.Appointment(d)
	if err != nil {
		return nil, err
	}
	for _, r := range was.Repos {
		add(r.Dir)
	}
	all, err := e.Store.EpicLifecycles()
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, lc := range all {
		if lc.Project != d.Name || lc.Hub.Dir() != d.Hub || lc.Dir == "" || seen[lc.Dir] {
			continue
		}
		seen[lc.Dir] = true
		if st, err := os.Stat(lc.Dir); err != nil || !st.IsDir() {
			continue
		}
		r, err := repositoryOf(ctx, lc.Dir)
		if err != nil {
			fmt.Fprintf(Diagnostics, "the repository of %s: %v\n", lc.Dir, err)
			continue
		}
		add(r.Dir)
	}
	slices.Sort(out)
	return out, nil
}

// followProject makes the tabs of the agents of d say what they are there now.
func (e Env) followProject(ctx context.Context, d core.Project) {
	recs, err := e.agents()
	if err != nil {
		fmt.Fprintf(Diagnostics, "the agents of the project %s: %v\n", d.Name, err)
		return
	}
	for _, r := range recs {
		if r.Live() && r.Project == d {
			e.followTab(ctx, r.Server, r.SessionID, r.WindowID)
		}
	}
}

// DismissRequest ends the appointment of a project.
type DismissRequest struct {
	Hub, Project, Asked string
	DryRun              bool
}

// DismissResult is what an end leaves.
type DismissResult struct {
	Hub     string      `json:"hub"`
	Project ProjectSeat `json:"project"`
	// Changed: the project had a Coordinator until now.
	Changed bool `json:"changed"`
	// Epics are the open Epics that stay the project's.
	Epics []ProjectEpic `json:"epics"`
	// Tasks are those it had not answered, and what became of each.
	Tasks  []EndedTask `json:"tasks"`
	DryRun bool        `json:"dry_run,omitempty"`
}

// DismissProject ends the appointment of a project: nobody coordinates it from
// the moment the record says so. It closes no tab and no Epic. A task with no
// Epic goes back to its asker undone, and the asker of any other is told who is
// gone; its result still comes (keepWords). Ending what has
// ended changes nothing. An agent that starts as it ends is waited for, and is a
// personal agent from its first turn.
func (e Env) DismissProject(ctx context.Context, op Operator, r DismissRequest) (DismissResult, error) {
	var res DismissResult
	if err := appointer(op, "dismiss", r.Project, r.Asked); err != nil {
		return res, err
	}
	d, err := e.projectOf(op, r.Hub, r.Project)
	if err != nil {
		return res, err
	}
	if err := e.ensureNoticeStore(ctx, noticeHub(d.Hub)); err != nil && !r.DryRun {
		return res, err
	}
	res, words, err := e.recordEnd(ctx, op, d, r)
	e.ringWords(ctx, words)
	if err != nil || !res.Changed || r.DryRun {
		return res, err
	}
	// With the end on record none is begun any more.
	if _, err := e.awaitOpening(ctx, d, func(o store.ProjectOpening) bool { return o.State == store.OpeningStarting }); err != nil {
		return res, err
	}
	e.followProject(ctx, d)
	res.Project, err = e.seatOf(ctx, d)
	return res, err
}

// recordEnd is DismissProject's change of the records, under the lock every rule
// about the project reads them under. words are what it kept for the askers of
// its tasks, still to be rung; ending again keeps what an end that died left.
func (e Env) recordEnd(ctx context.Context, op Operator, d core.Project, r DismissRequest) (res DismissResult, words []store.HubInboxEntry, err error) {
	unlock, err := e.Store.LockEpicLifecycle(ctx)
	if err != nil {
		return res, nil, err
	}
	defer unlock()
	a, stands, err := e.appointed(d)
	if err != nil {
		return res, nil, err
	}
	res = DismissResult{Hub: d.Hub, Changed: stands, Tasks: []EndedTask{}, DryRun: r.DryRun}
	if res.Epics, err = e.projectEpics(d); err != nil {
		return res, nil, err
	}
	if stands {
		if res.Tasks, err = e.endedTasks(a); err != nil {
			return res, nil, err
		}
	}
	if res.Project, err = e.seatOf(ctx, d); err != nil || r.DryRun {
		return res, nil, err
	}
	if !stands {
		words, err = e.keepWords(ctx, d.Hub)
		return res, words, err
	}
	a.Ended = &store.AppointmentWord{At: e.Now().UTC(), By: op.By(), Asked: r.Asked}
	if err := e.Store.PutAppointment(a); err != nil {
		return res, nil, fmt.Errorf("record the end of the appointment of the project %s: %w", d.Name, err)
	}
	if words, err = e.keepWords(ctx, d.Hub); err != nil {
		return res, words, err
	}
	// What was asked and not begun ends with it.
	if o, ok, err := e.Store.ProjectOpening(d); err != nil || !ok || o.Want == nil {
		return res, words, err
	}
	_, err = e.Store.UpdateProjectOpening(ctx, d, func(o *store.ProjectOpening) bool { o.Want = nil; return true })
	return res, words, err
}
