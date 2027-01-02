package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
)

// projectEpics is projectWorld whose agents open Epics: dir is a trusted directory
// to open them in, and leads counts the leads adopted so far.
type projectEpics struct {
	e    Env
	term *fakeTerm
	hub  string
	dir  string
	// shown is every desktop notice so far.
	shown *[]string
	leads int
}

func newProjectEpics(t *testing.T) *projectEpics {
	t.Helper()
	w := &projectEpics{}
	w.e, w.term, w.hub = projectWorld(t)
	w.e.TranscriptHome = t.TempDir()
	trustTemp(t, w.e)
	w.dir = physical(t, t.TempDir())
	trustAgy(t, w.e, w.dir)
	w.shown = onDesktop(&w.e)
	return w
}

func (w *projectEpics) key() core.HubKey { return core.NewHubKey(fakeServer, w.hub) }

// try runs `epic open` for op until it waits for its lead, whose adoption no
// fake pane makes.
func (w *projectEpics) try(t *testing.T, op Operator, r EpicRequest) (EpicResult, error) {
	t.Helper()
	r.Dir = w.dir
	if r.Asked == "" {
		r.Asked = "do it"
	}
	e, b := w.e, newBudget(t)
	e.Rex = waitedOn{Terminal: e.Rex, waits: b.spend}
	return e.OpenEpicFor(b, op, r)
}

// at is the Operator that runs a command in block's pane.
func (w *projectEpics) at(t *testing.T, block string) Operator {
	t.Helper()
	op, err := asPane(w.e, block).ResolveOperator(paneEnv(block))
	if err != nil {
		t.Fatal(err)
	}
	return op
}

// open is try that must start a session; its lead is adopted then, and hands
// back through report.
func (w *projectEpics) open(t *testing.T, op Operator, r EpicRequest) EpicResult {
	t.Helper()
	res, err := w.try(t, op, r)
	if res.SessionID == "" {
		t.Fatalf("epic open %+v started nothing: %v", r, err)
	}
	if !res.Replayed {
		w.leads++
		put(t, w.e, seed{Handle: core.Handle("codex-1" + string(rune('0'+w.leads))), Kind: core.Codex, Role: implementerRole, Server: fakeServer,
			BlockID: res.Lead.Block, SessionID: res.SessionID, AgentPID: agentProcess(t), AdoptedAt: w.e.Now()})
	}
	return res
}

// report has the lead of res hand back body.
func (w *projectEpics) report(t *testing.T, res EpicResult, body string) {
	t.Helper()
	if _, _, err := w.e.RecordHandBackWith(context.Background(), Location{Block: res.Lead.Block}, HandBackRequest{Body: body}); err != nil {
		t.Fatal(err)
	}
}

func (w *projectEpics) owner(t *testing.T, session string) epicOwner {
	t.Helper()
	o, err := w.e.ownerOf(w.key(), session)
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func (w *projectEpics) project(name string) core.Project { return core.Project{Hub: w.hub, Name: name} }

func (w *projectEpics) sessions() int {
	w.term.mu.Lock()
	defer w.term.mu.Unlock()
	return len(w.term.sessions_)
}

// refusedOpen fails unless r is refused with code and reason, as an open and
// as a preview, and starts and records nothing.
func (w *projectEpics) refusedOpen(t *testing.T, op Operator, r EpicRequest, code fault.Code, reason string) *fault.Error {
	t.Helper()
	before, shown := w.sessions(), len(*w.shown)
	var f *fault.Error
	for _, dry := range []bool{true, false} {
		r.DryRun = dry
		res, err := w.try(t, op, r)
		var ok bool
		if f, ok = fault.As(err); !ok || f.Code != code || reason != "" && f.Details["reason"] != reason || res.SessionID != "" {
			t.Fatalf("epic open --project %q, dry run %v: %+v %v; want %s %s", r.Project, dry, res, err, code, reason)
		}
	}
	if w.sessions() != before || len(*w.shown) != shown {
		t.Errorf("a refused open started a session or showed a notice")
	}
	if r.OpID != "" {
		if _, found, err := w.e.Store.EpicOp(store.EpicOpOpen, r.OpID); err != nil || found {
			t.Errorf("a refused open recorded its op id: %v %v", found, err)
		}
	}
	return f
}

// The Epic of a holder is its project's: naming the project changes nothing, and
// naming another starts nothing and says how to reach that one. An agent of a
// project another holds opens none.
func TestAHoldersEpicBelongsToItsProject(t *testing.T) {
	w := newProjectEpics(t)
	first, _ := openAt(t, w.e, w.term, "block:a", "s1", projectFolder(w.hub, "alpha"))
	second, _ := openAt(t, w.e, w.term, "block:b", "s2", projectFolder(w.hub, "alpha"))
	for _, name := range []string{"", "alpha"} {
		res := w.open(t, w.at(t, "block:a"), EpicRequest{Name: "login" + name, Project: name})
		if res.Project == nil || res.Project.Name != "alpha" || res.Project.Holder == nil || *res.Project.Holder != first.Handle || res.Project.Folder != projectFolder(w.hub, "alpha") {
			t.Errorf("--project %q: the result's project %+v", name, res.Project)
		}
		if o := w.owner(t, res.SessionID); !o.is(epicOwner{Project: w.project("alpha")}) {
			t.Errorf("--project %q: the Epic's owner %+v", name, o)
		}
		links, err := w.e.linksToEpic(res.SessionID)
		if err != nil || len(links) != 1 || links[0].Project != "" || links[0].PreferredPersonal != "" {
			t.Errorf("--project %q: a link names the owner again: %+v %v", name, links, err)
		}
	}
	f := w.refusedOpen(t, w.at(t, "block:a"), EpicRequest{Name: "other", Project: "beta", OpID: "op-other"}, fault.Conflict, "other_project")
	if !strings.Contains(f.Hint, projectFolder(w.hub, "beta")) {
		t.Errorf("nobody at beta, and the hint names no folder: %q", f.Hint)
	}
	third, _ := openAt(t, w.e, w.term, "block:c", "s3", projectFolder(w.hub, "beta"))
	f = w.refusedOpen(t, w.at(t, "block:a"), EpicRequest{Name: "other", Project: "beta"}, fault.Conflict, "other_project")
	if f.Details["holder"] != string(third.Handle) || f.NextAction != `corex project send 'beta' --body "…"` {
		t.Errorf("the way to beta's holder %s: %+v", third.Handle, f)
	}
	for _, name := range []string{"", "alpha", "beta"} {
		f := w.refusedOpen(t, w.at(t, "block:b"), EpicRequest{Name: "mine", Project: name}, fault.Conflict, "project_not_held")
		if f.Details["holder"] != string(first.Handle) {
			t.Errorf("%s is refused and not told who holds the project: %+v", second.Handle, f)
		}
	}
}

// Whoever has no project may name any that has a folder: the user in a terminal
// and an agent of the Hub. With none named the Epic is the opener's. Each
// Epic opened shows one desktop notice, and the result says at once whether
// anybody is there.
func TestAnOpenerOfNoProjectNamesOne(t *testing.T) {
	w := newProjectEpics(t)
	root, _ := openAt(t, w.e, w.term, "block:c", "s0", w.hub)
	user := Operator{Loc: Location{Server: fakeServer}}
	for i, op := range []Operator{user, w.at(t, "block:c")} {
		res := w.open(t, op, EpicRequest{Name: "for beta", Project: "beta", Hub: map[bool]string{true: w.hub}[i == 0]})
		if !w.owner(t, res.SessionID).is(epicOwner{Project: w.project("beta")}) || res.Project == nil || res.Project.Holder != nil || res.Project.Folder != projectFolder(w.hub, "beta") {
			t.Errorf("opener %d: owner %+v, project %+v", i, w.owner(t, res.SessionID), res.Project)
		}
	}
	if got := *w.shown; len(got) != 2 || !strings.Contains(got[0], "for the project beta") || !strings.Contains(got[1], "by "+string(root.Handle)+" for the project beta") {
		t.Errorf("notices %q", got)
	}
	for i, op := range []Operator{user, w.at(t, "block:c")} {
		res := w.open(t, op, EpicRequest{Name: "of no project", Hub: map[bool]string{true: w.hub}[i == 0]})
		want := epicOwner{}
		if i == 1 {
			want.Handle = root.Handle
		}
		if o := w.owner(t, res.SessionID); !o.is(want) || res.Project != nil {
			t.Errorf("opener %d, no project named: owner %+v, project %+v", i, o, res.Project)
		}
	}
	for _, name := range []string{"gamma", "../beta", ".beta", "beta/x"} {
		w.refusedOpen(t, w.at(t, "block:c"), EpicRequest{Name: "nowhere", Project: name, OpID: "op-nowhere"}, fault.NotFound, "")
	}
	if len(*w.shown) != 4 {
		t.Errorf("%d notices for 4 Epics", len(*w.shown))
	}
}

// The project is part of an op id's request: a retry keeps the first run's project
// whether it names it or not, and whoever holds it by then; one that names or
// brings another is refused, and none opens or tells anything twice.
func TestAnOpIDKeepsItsProject(t *testing.T) {
	w := newProjectEpics(t)
	openAt(t, w.e, w.term, "block:a", "s1", projectFolder(w.hub, "alpha"))
	openAt(t, w.e, w.term, "block:b", "s2", projectFolder(w.hub, "beta"))
	openAt(t, w.e, w.term, "block:c", "s0", w.hub)
	alpha, beta, root := w.at(t, "block:a"), w.at(t, "block:b"), w.at(t, "block:c")
	ofAlpha := w.open(t, alpha, EpicRequest{Name: "login", OpID: "op-1"})
	ofNone := w.open(t, root, EpicRequest{Name: "loose", OpID: "op-2"})
	sessions, shown := w.sessions(), len(*w.shown)
	for _, c := range []struct {
		what, name, op, project string
		by                      Operator
		want                    string // the session a replay finds, "" for a conflict
	}{
		{"the holder again", "login", "op-1", "", alpha, ofAlpha.SessionID},
		{"the holder names its project", "login", "op-1", "alpha", alpha, ofAlpha.SessionID},
		{"an agent of no project names none", "login", "op-1", "", root, ofAlpha.SessionID},
		{"an agent of no project names another", "login", "op-1", "beta", root, ""},
		{"another project's holder", "login", "op-1", "", beta, ""},
		{"a project for an Epic of none", "loose", "op-2", "alpha", root, ""},
		{"a holder retries an Epic of none", "loose", "op-2", "", alpha, ofNone.SessionID},
	} {
		for _, dry := range []bool{true, false} {
			res, err := w.try(t, c.by, EpicRequest{Name: c.name, OpID: c.op, Project: c.project, DryRun: dry})
			if c.want == "" {
				if code, reason := faultReason(err); code != fault.Conflict || reason != "op_id_reused" {
					t.Errorf("%s, dry run %v: %+v %v, want a conflict", c.what, dry, res, err)
				}
				continue
			}
			if !res.Replayed || !dry && res.SessionID != c.want {
				t.Errorf("%s, dry run %v: %+v %v, want a replay of %s", c.what, dry, res, err, c.want)
			}
			seat := res.Project
			if dry && res.Plan != nil {
				seat = res.Plan.Project
			}
			if (seat != nil) != (c.want == ofAlpha.SessionID) {
				t.Errorf("%s, dry run %v: the project %+v", c.what, dry, seat)
			}
		}
	}
	if o := w.owner(t, ofAlpha.SessionID); !o.is(epicOwner{Project: w.project("alpha")}) {
		t.Errorf("after the retries login is %+v's", o)
	}
	if o := w.owner(t, ofNone.SessionID); !o.is(epicOwner{Handle: root.Agent.Handle}) {
		t.Errorf("after the retries loose is %+v's", o)
	}
	if len(*w.shown) != shown {
		t.Errorf("retries showed %d notices", len(*w.shown)-shown)
	}
	// The first run died before it recorded whose the Epic is: the op's own
	// record says so, whoever retries. That run told no desktop, so the retry
	// does.
	for _, c := range []struct {
		epic EpicResult
		name string
		by   Operator
		want epicOwner
	}{{ofAlpha, "login", root, epicOwner{Project: w.project("alpha")}}, {ofNone, "loose", alpha, epicOwner{Handle: root.Agent.Handle}}} {
		links, err := w.e.linksToEpic(c.epic.SessionID)
		if err != nil {
			t.Fatal(err)
		}
		for _, l := range links {
			if _, err := w.e.Store.DeleteLink(l); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Remove(filepath.Join(w.e.Paths.SessionDir(c.epic.SessionID), "lifecycle.json")); err != nil {
			t.Fatal(err)
		}
		res, err := w.try(t, c.by, EpicRequest{Name: c.name, OpID: c.epic.OpID})
		if res.SessionID != c.epic.SessionID || (res.Project != nil) != !c.want.Project.IsZero() {
			t.Errorf("%s retried after a crash: %+v %v", c.name, res, err)
		}
		if o := w.owner(t, c.epic.SessionID); !o.is(c.want) {
			t.Errorf("%s retried after a crash is %+v's, want %+v", c.name, o, c.want)
		}
	}
	// The holder left and another sits there: the op id still finds its Epic.
	leaveProject(t, w.e, "block:a")
	term := w.term
	term.mu.Lock()
	term.fgs["block:a"] = rex.Process{PID: agentProcess(t), Name: "pi", Cwd: projectFolder(w.hub, "alpha")}
	term.mu.Unlock()
	next, _ := startHook(t, w.e, term, "block:a", "s9")
	res, err := w.try(t, w.at(t, "block:a"), EpicRequest{Name: "login", OpID: "op-1"})
	if res.SessionID != ofAlpha.SessionID || res.Project == nil || res.Project.Holder == nil || *res.Project.Holder != next.Handle {
		t.Errorf("the next holder's retry: %+v %v", res, err)
	}
	if w.sessions() != sessions || len(*w.shown) != shown+2 {
		t.Errorf("retries started %d sessions and showed %d notices, want one for each of the two first runs that died", w.sessions()-sessions, len(*w.shown)-shown)
	}
}

// A holder is replaced while several of its project's Epics are open. Each report
// rings the holder of the moment, once; with nobody there it shows on the
// desktop once, naming the project and its folder, and waits. The next holder is
// shown every open Epic and what waits on it, and is rung for each; the old
// one, resumed beside it, hears nothing, what it left unread included; and
// when it holds the project again it is rung for what still waits.
func TestTheHolderHearsItsProjectsEpics(t *testing.T) {
	w := newProjectEpics(t)
	first, notice := openAt(t, w.e, w.term, "block:a", "s1", projectFolder(w.hub, "alpha"))
	if !strings.Contains(notice, "The project has no open Epic.") {
		t.Errorf("a new project's notice:\n%s", notice)
	}
	one := w.open(t, w.at(t, "block:a"), EpicRequest{Name: "login"})
	two := w.open(t, w.at(t, "block:a"), EpicRequest{Name: "logout"})
	quiet := w.open(t, w.at(t, "block:a"), EpicRequest{Name: "quiet"})
	other := w.open(t, Operator{Loc: Location{Server: fakeServer}}, EpicRequest{Name: "elsewhere", Project: "beta", Hub: w.hub})
	*w.shown = nil

	w.report(t, one, "PR #1\n")
	if got := hubRings(t, w.e, first.Handle); got != 1 || len(*w.shown) != 0 {
		t.Fatalf("a report with the holder there: %d rings, %q shown", got, *w.shown)
	}
	leaveProject(t, w.e, "block:a")
	w.report(t, two, "PR #2\n")
	w.report(t, other, "PR #3\n")
	sweep(t, w.e, w.key(), 3)
	for _, c := range []struct{ epic, project string }{{"login", "alpha"}, {"logout", "alpha"}, {"elsewhere", "beta"}} {
		var n int
		for _, s := range *w.shown {
			if strings.Contains(s, c.epic) {
				n++
				if !strings.Contains(s, "Nobody holds the project "+c.project) || !strings.Contains(s, projectFolder(w.hub, c.project)) {
					t.Errorf("the notice of %s: %q", c.epic, s)
				}
			}
		}
		if n != 1 {
			t.Errorf("%s was shown %d times: %q", c.epic, n, *w.shown)
		}
	}

	second, notice := openAt(t, w.e, w.term, "block:b", "s2", projectFolder(w.hub, "alpha"))
	for _, want := range []string{"The project's open Epics (3)", "login (" + one.SessionID + "): hub:1 Hand-back 1", "logout (" + two.SessionID + "): hub:2 Hand-back 1", "quiet (" + quiet.SessionID + "): nothing waits"} {
		if !strings.Contains(notice, want) {
			t.Errorf("the next holder's notice lacks %q:\n%s", want, notice)
		}
	}
	if strings.Contains(notice, "elsewhere") || strings.Contains(notice, other.SessionID) || strings.Contains(notice, "pending hand-back") || strings.Contains(notice, "with no owner") {
		t.Errorf("the next holder's notice tells of another project's Epic:\n%s", notice)
	}
	sweep(t, w.e, w.key(), 2)
	if ringsOf(t, w.e, second.Handle, "1") != 1 || ringsOf(t, w.e, second.Handle, "2") != 1 || hubRings(t, w.e, second.Handle) != 2 {
		t.Errorf("the next holder's rings: %q", unreadMail(t, w.e, second.Handle))
	}

	// The old holder comes back beside it.
	back, notice := openAt(t, w.e, w.term, "block:a", "s1", projectFolder(w.hub, "alpha"))
	if back.Handle != first.Handle || strings.Contains(notice, one.SessionID) || strings.Contains(notice, "with no owner") || !strings.Contains(notice, string(second.Handle)+" holds the project") {
		t.Errorf("the old holder's notice:\n%s", notice)
	}
	if got := hubRings(t, w.e, back.Handle); got != 0 {
		t.Errorf("the old holder still has %d of its project's rings unread", got)
	}
	w.report(t, quiet, "PR #4\n")
	sweep(t, w.e, w.key(), 2)
	if ringsOf(t, w.e, second.Handle, "4") != 1 || hubRings(t, w.e, back.Handle) != 0 {
		t.Errorf("a report beside the old holder: holder %q, old %q", unreadMail(t, w.e, second.Handle), unreadMail(t, w.e, back.Handle))
	}

	// The second leaves with everything unread, and the first holds the project
	// again: also what was taken from its mailbox rings it once more.
	leaveProject(t, w.e, "block:b")
	back, _ = startHook(t, w.e, w.term, "block:a", "s1")
	if !back.holds(w.project("alpha")) {
		t.Fatal("the project is free, and its old holder did not get it")
	}
	sweep(t, w.e, w.key(), 2)
	for _, seq := range []string{"1", "2", "4"} {
		if got := ringsOf(t, w.e, back.Handle, seq); got != 1 {
			t.Errorf("hub:%s rang the holder that came back %d times", seq, got)
		}
	}
	if len(*w.shown) != 4 {
		t.Errorf("%d notices, want one for each entry nobody heard as it came or was left with: %q", len(*w.shown), *w.shown)
	}
}

// A project's Epic is taken over as any other: refused while its holder lives,
// given to the taker otherwise, and the result says what changed. A holder
// takes for its project and needs no take for the project's own; an agent off its
// project takes nothing.
func TestTakingAProjectsEpic(t *testing.T) {
	w := newProjectEpics(t)
	first, _ := openAt(t, w.e, w.term, "block:a", "s1", projectFolder(w.hub, "alpha"))
	root, _ := openAt(t, w.e, w.term, "block:c", "s0", w.hub)
	epic := w.open(t, w.at(t, "block:a"), EpicRequest{Name: "login"})
	w.report(t, epic, "PR #1\n")

	res, err := takeAs(t, w.e, first.Handle, TakeRequest{Session: epic.SessionID})
	if err != nil || res.Changed || res.Project != "alpha" || res.HandBack == nil {
		t.Errorf("the holder takes its project's Epic: %+v %v", res, err)
	}
	for _, dry := range []bool{true, false} {
		_, err = takeAs(t, w.e, root.Handle, TakeRequest{Session: epic.SessionID, DryRun: dry})
		if f, ok := fault.As(err); !ok || f.Details["reason"] != reasonOwnerLive || f.Details["owner"] != string(first.Handle) {
			t.Errorf("a take from a live holder, dry run %v: %v", dry, err)
		}
	}
	if got := unownedOf(t, w.e, w.hub); len(got) != 0 {
		t.Errorf("an Epic whose holder lives is listed: %+v", got)
	}
	leaveProject(t, w.e, "block:a")
	if got := unownedOf(t, w.e, w.hub); len(got) != 1 || got[0].Project != "alpha" || got[0].LastOwner != first.Handle || len(got[0].Waits) != 1 {
		t.Errorf("an Epic of a project nobody holds: %+v", got)
	}
	// Its notice does not send a personal agent of no project to it.
	if _, notice := startHook(t, w.e, w.term, "block:c", "s0"); strings.Contains(notice, "with no owner") {
		t.Errorf("the notice of an agent of no project counts a project's Epic:\n%s", notice)
	}
	res, err = takeAs(t, w.e, root.Handle, TakeRequest{Session: epic.SessionID})
	if err != nil || !res.Changed || res.Owner != root.Handle || res.Project != "" || res.LastProject != "alpha" || res.TakenFrom != "" {
		t.Errorf("a take from an empty project: %+v %v", res, err)
	}
	if o := w.owner(t, epic.SessionID); !o.is(epicOwner{Handle: root.Handle}) {
		t.Errorf("after the take: %+v", o)
	}

	// Another agent sits at alpha: the Epic is no longer the project's.
	second, notice := openAt(t, w.e, w.term, "block:b", "s2", projectFolder(w.hub, "alpha"))
	if strings.Contains(notice, epic.SessionID) {
		t.Errorf("an Epic taken from the project is in its holder's notice:\n%s", notice)
	}
	if _, err := takeAs(t, w.e, second.Handle, TakeRequest{Session: epic.SessionID}); err == nil {
		t.Error("the holder took a live agent's Epic without --force")
	}
	res, err = takeAs(t, w.e, second.Handle, TakeRequest{Session: epic.SessionID, Force: true})
	if err != nil || !res.Changed || res.Project != "alpha" || res.LastOwner != root.Handle || res.TakenFrom != root.Handle || res.Told == nil || !*res.Told {
		t.Errorf("a forced take for the project: %+v %v", res, err)
	}
	if o := w.owner(t, epic.SessionID); !o.is(epicOwner{Project: w.project("alpha")}) {
		t.Errorf("a holder's take gave the Epic to %+v", o)
	}
	bystander, _ := openAt(t, w.e, w.term, "block:a", "s1", projectFolder(w.hub, "alpha"))
	for _, force := range []bool{false, true} {
		_, err := takeAs(t, w.e, bystander.Handle, TakeRequest{Session: epic.SessionID, Force: force})
		if code, reason := faultReason(err); code != fault.Conflict || reason != "project_not_held" {
			t.Errorf("an agent that does not hold its project takes, force %v: %v", force, err)
		}
	}
}

// What an Epic's owner is shows where Epics are read: the project, and its
// holder as the one its reports ring. project list keeps a project whose folder is
// gone while an open Epic is still its.
func TestAProjectsEpicsAreListed(t *testing.T) {
	w := newProjectEpics(t)
	ctx := context.Background()
	first, _ := openAt(t, w.e, w.term, "block:a", "s1", projectFolder(w.hub, "alpha"))
	epic := w.open(t, w.at(t, "block:a"), EpicRequest{Name: "login"})
	w.report(t, epic, "PR #1\n")
	links, err := w.e.linksToEpic(epic.SessionID)
	if err != nil || len(links) != 1 {
		t.Fatalf("links %+v %v", links, err)
	}
	if project, who := w.e.linkHearer(links[0]); project != "alpha" || who != first.Handle {
		t.Errorf("the Epic's project %q and holder %q", project, who)
	}
	list := func(name string) []ProjectView {
		t.Helper()
		got, err := w.e.ListProjects(ctx, w.e.Getenv, "", name)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	got := list("alpha")
	if len(got) != 1 || len(got[0].Epics) != 1 || got[0].Epics[0].SessionID != epic.SessionID || len(got[0].Epics[0].Waits) != 1 || got[0].Epics[0].Waits[0].Seq != 1 {
		t.Errorf("project alpha %+v", got)
	}
	if err := os.Rename(projectFolder(w.hub, "alpha"), projectFolder(w.hub, "renamed")); err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(list(""), func(d ProjectView) bool { return d.Name == "alpha" })
	if all := list(""); i < 0 || !all[i].Missing || all[i].Holder == nil || len(all) != 3 {
		t.Errorf("with alpha's folder renamed: %+v", all)
	}
	if _, err := w.e.ListProjects(ctx, w.e.Getenv, "", "gamma"); !isCode(err, fault.NotFound) {
		t.Errorf("a project that is none: %v", err)
	}
}

// An Epic nobody owns becomes the project's of the holder that links it, and an
// agent that does not hold its project links it and owns nothing.
func TestALinkByAHolderGivesTheEpicToItsProject(t *testing.T) {
	w := newProjectEpics(t)
	ctx := context.Background()
	openAt(t, w.e, w.term, "block:a", "s1", projectFolder(w.hub, "alpha"))
	openAt(t, w.e, w.term, "block:b", "s2", projectFolder(w.hub, "alpha"))
	for block, want := range map[string]epicOwner{"block:a": {Project: w.project("alpha")}, "block:b": {}} {
		session, _, _, err := w.term.NewSession(ctx, "loose", []rex.Pane{{Label: "x"}})
		if err != nil {
			t.Fatal(err)
		}
		if err := w.e.Store.PutEpicLifecycle(store.EpicLifecycle{SessionID: session, Server: fakeServer, State: store.EpicOpened, OpenedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if _, changed, err := w.e.Link(ctx, Location{Block: block}, session, true); err != nil || !changed {
			t.Fatalf("link from %s: %v %v", block, changed, err)
		}
		if o := w.owner(t, session); !o.is(want) {
			t.Errorf("linked from %s: owner %+v, want %+v", block, o, want)
		}
	}
}

// diesWhen runs `epic open` in a process that ends at the point where hook is
// called: nothing after it runs.
func (w *projectEpics) diesWhen(t *testing.T, hook *func(), op Operator, r EpicRequest) {
	t.Helper()
	died := true
	*hook = runtime.Goexit
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = w.try(t, op, r)
		died = false
	}()
	<-done
	*hook = nil
	if !died {
		t.Fatal("the first run did not end where it was to")
	}
}

// The first run died as it asked Rex for the session, which was never
// created: the retry creates it, for the project of the first run, whoever
// retries, and every record and later retry says the same.
func TestAnOpInterruptedBeforeItsSessionKeepsItsProject(t *testing.T) {
	w := newProjectEpics(t)
	openAt(t, w.e, w.term, "block:c", "s0", w.hub)
	openAt(t, w.e, w.term, "block:b", "s9", w.hub)
	user, root, other := Operator{Loc: Location{Server: fakeServer}}, w.at(t, "block:c"), w.at(t, "block:b")
	for _, c := range []struct {
		name, first, by string
		opener, retrier Operator
		hub             string
		want            epicOwner
	}{
		{"for alpha", "alpha", "", user, user, w.hub, epicOwner{Project: w.project("alpha")}},
		{"for an agent", "", "", root, other, "", epicOwner{Handle: root.Agent.Handle}},
	} {
		opID, shown := "op "+c.name, len(*w.shown)
		w.diesWhen(t, &w.term.creating, c.opener, EpicRequest{Name: c.name, OpID: opID, Project: c.first, Hub: c.hub})
		if op, ok, err := w.e.Store.EpicOp(store.EpicOpOpen, opID); err != nil || !ok || op.State != store.EpicCreating || op.SessionID != "" {
			t.Fatalf("%s: the interrupted op %+v %v %v", c.name, op, ok, err)
		}
		if res, err := w.try(t, c.retrier, EpicRequest{Name: c.name, OpID: opID, Hub: c.hub, DryRun: true}); err != nil || (res.Plan.Project != nil) != (c.first != "") {
			t.Errorf("%s: the retry's preview %+v %v", c.name, res.Plan, err)
		}
		res := w.open(t, c.retrier, EpicRequest{Name: c.name, OpID: opID, Hub: c.hub})
		if res.Replayed || (res.Project != nil) != (c.first != "") {
			t.Errorf("%s: the retry %+v", c.name, res)
		}
		if o := w.owner(t, res.SessionID); !o.is(c.want) {
			t.Errorf("%s: the owner %+v, want %+v", c.name, o, c.want)
		}
		if op, _, err := w.e.Store.EpicOp(store.EpicOpOpen, opID); err != nil || op.Project != c.first || op.PersonalHandle != c.want.Handle {
			t.Errorf("%s: the op's record %+v %v", c.name, op, err)
		}
		if got := (*w.shown)[shown:]; len(got) != 1 || strings.Contains(got[0], "for the project alpha") != (c.first != "") {
			t.Errorf("%s: shown %q", c.name, got)
		}
		if again, _ := w.try(t, c.opener, EpicRequest{Name: c.name, OpID: opID, Project: c.first, Hub: c.hub}); again.SessionID != res.SessionID || !again.Replayed {
			t.Errorf("%s: the first request again: %+v", c.name, again)
		}
	}
}

// The first run died once Rex had the session and before the desktop heard of
// the Epic: the retry that records it tells the desktop, once, and who opened
// it. Two retries at once show one notice between them.
func TestAnOpenedEpicInterruptedBeforeItsNoticeShowsOne(t *testing.T) {
	w := newProjectEpics(t)
	holder, _ := openAt(t, w.e, w.term, "block:a", "s1", projectFolder(w.hub, "alpha"))
	openAt(t, w.e, w.term, "block:c", "s0", w.hub)
	r := EpicRequest{Name: "login", OpID: "op-1"}
	var session string
	var created func()
	w.term.sessionStarted = func(id string, _ []string) { session = id; created() }
	w.diesWhen(t, &created, w.at(t, "block:a"), r)
	w.term.sessionStarted = nil
	p := epicPolicy(session, fakeServer, "", holder.Handle, w.e.Now())
	p.OpenOpID = r.OpID
	if err := w.e.Store.PutSessionPolicy(p); err != nil {
		t.Fatal(err)
	}
	if len(*w.shown) != 0 {
		t.Fatalf("shown before the retry: %q", *w.shown)
	}
	// Nothing records the Epic until the desktop was told: a run that ends in
	// between leaves the notice to its retry.
	show := w.e.Notify
	recorded := false
	w.e.Notify = func(pane Location, title, text string) error {
		_, ok, err := w.e.Store.EpicLifecycle(session)
		recorded = recorded || ok || err != nil
		return show(pane, title, text)
	}
	root := w.at(t, "block:c")
	var wg sync.WaitGroup
	var got [2]EpicResult
	for i := range got {
		wg.Go(func() { got[i], _ = w.try(t, root, r) })
	}
	wg.Wait()
	for _, res := range got {
		if res.SessionID != session || !res.Replayed || res.Project == nil {
			t.Errorf("a retry: %+v", res)
		}
	}
	if res, _ := w.try(t, w.at(t, "block:a"), r); res.SessionID != session {
		t.Errorf("a later retry: %+v", res)
	}
	if got := *w.shown; len(got) != 1 || !strings.Contains(got[0], "by "+string(holder.Handle)+" for the project alpha") {
		t.Errorf("shown %q, want one notice", got)
	}
	if recorded {
		t.Error("the Epic was recorded before its notice")
	}
	// The same of a first run that nothing interrupts.
	var opened Location
	w.e.Notify = func(pane Location, title, text string) error {
		opened = pane
		w.term.mu.Lock()
		session = fmt.Sprintf("session:epic-%d", len(w.term.sessions_))
		w.term.mu.Unlock()
		_, ok, err := w.e.Store.EpicLifecycle(session)
		recorded = recorded || ok || err != nil
		return show(pane, title, text)
	}
	if res := w.open(t, w.at(t, "block:a"), EpicRequest{Name: "logout", OpID: "op-2"}); res.SessionID != session || recorded || len(*w.shown) != 2 {
		t.Errorf("a run of its own: %s, recorded before its notice %v, shown %q", res.SessionID, recorded, *w.shown)
	} else if opened.Block == "" || opened.Block != res.Lead.Block {
		t.Errorf("the notice of an opened Epic leads to %q, want its lead %q", opened.Block, res.Lead.Block)
	}
}

// A holder's start notice names every open Epic of the project and every entry
// nothing has answered, however many there are, within its hook's budget.
func TestAHoldersStartNamesEverythingThatWaits(t *testing.T) {
	w := newProjectEpics(t)
	openAt(t, w.e, w.term, "block:a", "s1", projectFolder(w.hub, "alpha"))
	const epics, entries = 80, 8
	var sessions []string
	for i := range epics {
		session := fmt.Sprintf("session:00000000-0000-7000-8000-0000000000%02d", i)
		sessions = append(sessions, session)
		if err := w.e.Store.PutEpicLifecycle(store.EpicLifecycle{SessionID: session, Name: fmt.Sprintf("an Epic with a long enough name %02d", i), Hub: w.key(), Project: "alpha", Server: fakeServer, State: store.EpicOpened, OpenedAt: w.e.Now()}); err != nil {
			t.Fatal(err)
		}
		if err := w.e.Store.PutLink(core.Link{Hub: w.key(), Epic: core.SessionKey{Server: fakeServer, SessionID: session}}); err != nil {
			t.Fatal(err)
		}
	}
	for i := range entries {
		x, _, err := w.e.Store.AppendHubInbox(context.Background(), w.hub, store.HubInboxEntry{Epic: sessions[0], HubKey: w.key(), Kind: store.InboxAttention,
			Subject: attentionQuestion, By: "codex-11", Body: "which one?", DedupeKey: fmt.Sprint("q-", i)}, w.e.Now())
		if err != nil {
			t.Fatal(err)
		}
		if err := w.e.noteInterventionOfAttention(context.Background(), sessions[0], x); err != nil {
			t.Fatal(err)
		}
	}
	_, notice := startHook(t, w.e, w.term, "block:a", "s1")
	for _, s := range sessions {
		if !strings.Contains(notice, s) {
			t.Errorf("the notice does not name %s", s)
		}
	}
	for i := range entries {
		if !strings.Contains(notice, fmt.Sprintf("hub:%d", i+1)) {
			t.Errorf("the notice does not name hub:%d", i+1)
		}
	}
	if l := core.ContextLen(notice); l > core.ContextCap || strings.Contains(notice, "is not in this notice") {
		t.Errorf("the notice is %d long:\n%s", l, notice)
	}
}
