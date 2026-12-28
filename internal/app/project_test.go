package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/install"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
)

// projectWorld is hubWorld whose Hub has the projects alpha and beta, and whose
// three blocks are tabs of Rex's own naming, all but block:c in session:s.
func projectWorld(t *testing.T) (Env, *fakeTerm, string) {
	t.Helper()
	e, term, hub := hubWorld(t)
	for _, name := range []string{"alpha", "beta"} {
		if err := os.MkdirAll(filepath.Join(hub, "projects", name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	term.tabs = map[string]string{"window:1": "Window 0000000a", "window:2": "Window 0000000b", "window:3": "Window 0000000c"}
	e.Notify = func(_ Location, title, text string) error {
		t.Errorf("a desktop notice nobody expected: %q %q", title, text)
		return nil
	}
	return e, term, hub
}

// openAt starts an agent process in block, working in the folder at of the
// Hub, whose harness session is session, and returns it adopted with what its
// start notice said. The process is the block's until another is started
// there.
func openAt(t *testing.T, e Env, term *fakeTerm, block, session, at string) (agent, string) {
	t.Helper()
	term.mu.Lock()
	term.fgs[block] = rex.Process{PID: agentProcess(t), Name: "pi", Cwd: at}
	term.mu.Unlock()
	return startHook(t, e, term, block, session)
}

// startHook runs the SessionStart of session in block's process, as a start,
// a compaction, and a repeated hook do.
func startHook(t *testing.T, e Env, term *fakeTerm, block, session string) (agent, string) {
	t.Helper()
	notice, err := tryStart(e, term, block, session)
	if err != nil {
		t.Fatalf("session-start in %s: %v", block, err)
	}
	a, ok, err := e.agentAt(block)
	if err != nil || !ok || !a.Live() {
		t.Fatalf("the agent of %s: %+v %v %v", block, a, ok, err)
	}
	return a, notice
}

func tryStart(e Env, term *fakeTerm, block, session string) (string, error) {
	term.mu.Lock()
	pid := term.fgs[block].PID
	term.mu.Unlock()
	r, err := asAgent(e, pid).Hook(context.Background(), EventSessionStart, core.Pi, Location{Block: block}, HookInput{SessionID: session, AgentPID: pid})
	return r.Notice, err
}

// killAgent ends the agentProcess pid, as a crash does, and waits until the
// kernel forgot it.
func killAgent(t *testing.T, pid int) {
	t.Helper()
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if _, err := syscall.Wait4(pid, nil, 0, nil); err != nil {
		t.Fatal(err)
	}
}

// leaveProject ends the agent of block as its harness's session end does.
func leaveProject(t *testing.T, e Env, block string) {
	t.Helper()
	a, ok, err := e.agentAt(block)
	if err != nil || !ok || !a.Live() {
		t.Fatalf("nobody in %s to leave: %v %v", block, ok, err)
	}
	if err := asPane(e, block).Depart(context.Background(), Location{Block: block}, HookInput{SessionID: a.Session(), AgentPID: a.pid()}); err != nil {
		t.Fatal(err)
	}
	if recordOf(t, e, a.Handle).Live() {
		t.Fatalf("%s did not leave %s", a.Handle, block)
	}
}

func projectFolder(hub, name string) string { return filepath.Join(hub, "projects", name) }

// The project is the folder of the first adoption, for good: no moved directory,
// repeated hook, or resume elsewhere in the Hub changes it, and each start
// tells it, with the page of the folder.
func TestAProjectIsRecordedOnceAtTheFirstAdoption(t *testing.T) {
	e, term, hub := projectWorld(t)
	alpha := core.Project{Hub: hub, Name: "alpha"}
	a, notice := openAt(t, e, term, "block:a", "s1", projectFolder(hub, "alpha"))
	wantHolder := func(when string, a agent, notice string) {
		t.Helper()
		if a.Project != alpha || !a.holds(alpha) {
			t.Errorf("%s: project %+v, holds %v; want alpha held", when, a.Project, a.lease.HoldsProject)
		}
		if !strings.Contains(notice, "you hold the project `alpha`") || !strings.Contains(notice, filepath.Join(hub, "projects", "alpha", "CLAUDE.md")) {
			t.Errorf("%s: the start notice does not tell the project and its page:\n%s", when, notice)
		}
	}
	wantHolder("at the first adoption", a, notice)
	term.fgs["block:a"] = rex.Process{PID: a.pid(), Name: "pi", Cwd: projectFolder(hub, "beta")}
	again, notice := startHook(t, e, term, "block:a", "s1")
	wantHolder("after it moved to another project's folder", again, notice)
	leaveProject(t, e, "block:a")
	resumed, notice := openAt(t, e, term, "block:c", "s1", hub)
	if resumed.Handle != a.Handle {
		t.Fatalf("the resume is %s, want %s", resumed.Handle, a.Handle)
	}
	wantHolder("after a resume in another session", resumed, notice)
}

// Only a folder directly under projects is a project: not the Hub, not a folder
// in a project's, not a hidden one, and not a link. A second spelling of one
// folder is the same project.
func TestWhichFoldersAreProjects(t *testing.T) {
	e, term, hub := projectWorld(t)
	inner := filepath.Join(projectFolder(hub, "alpha"), "notes")
	hidden := projectFolder(hub, ".cache")
	for _, dir := range []string{inner, hidden} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for i, at := range []string{hub, filepath.Join(hub, "projects"), inner, hidden} {
		a, notice := openAt(t, e, term, "block:a", "none-"+string(rune('a'+i)), at)
		if !a.Project.IsZero() || a.lease.HoldsProject || strings.Contains(notice, "Project:") || a.Role != core.PersonalRole {
			t.Errorf("opened in %s: project %+v, role %q", at, a.Project, a.Role)
		}
		leaveProject(t, e, "block:a")
	}
	if err := os.Symlink(projectFolder(hub, "alpha"), projectFolder(hub, "linked")); err != nil {
		t.Fatal(err)
	}
	if d, ok, err := projectNamed(hub, "linked"); err != nil || ok {
		t.Errorf("a link is the project %+v %v", d, err)
	}
	if all, err := projectsOf(hub); err != nil || !slices.Equal(all, []core.Project{{Hub: hub, Name: "alpha"}, {Hub: hub, Name: "beta"}}) {
		t.Errorf("projects %+v %v", all, err)
	}
	for _, bad := range []string{"", ".", "..", "alpha/notes", "../alpha", "a\nb", "gamma"} {
		if d, ok, err := projectNamed(hub, bad); err != nil || ok {
			t.Errorf("%q is the project %+v %v", bad, d, err)
		}
	}
	if _, err := os.Stat(projectFolder(hub, "ALPHA")); err != nil {
		t.Skip("the filesystem tells ALPHA from alpha")
	}
	if a, _ := openAt(t, e, term, "block:a", "s1", projectFolder(hub, "ALPHA")); a.Project.Name != "alpha" {
		t.Errorf("opened in ALPHA: project %q, want alpha", a.Project.Name)
	}
}

// While the holder lives, another agent opened in the project has it but does
// not hold it, is told who does at each start, and gets it from no repeated
// hook. Once the holder left it gets the project at its next start, and the old
// holder, resumed, is the one told.
func TestOneLiveAgentHoldsAProject(t *testing.T) {
	e, term, hub := projectWorld(t)
	alpha := core.Project{Hub: hub, Name: "alpha"}
	first, _ := openAt(t, e, term, "block:a", "s1", projectFolder(hub, "alpha"))
	second, notice := openAt(t, e, term, "block:b", "s2", projectFolder(hub, "alpha"))
	wantBystander := func(when string, a agent, notice string, holder core.Handle) {
		t.Helper()
		if a.Project != alpha || a.lease.HoldsProject {
			t.Errorf("%s: project %+v, holds %v; want alpha, not held", when, a.Project, a.lease.HoldsProject)
		}
		if !strings.Contains(notice, string(holder)+" holds the project `alpha`") || strings.Contains(notice, "you hold the project") {
			t.Errorf("%s: the start notice does not name %s:\n%s", when, holder, notice)
		}
	}
	wantBystander("opened beside the holder", second, notice, first.Handle)
	for range 3 {
		second, notice = startHook(t, e, term, "block:b", "s2")
		wantBystander("after a repeated hook", second, notice, first.Handle)
	}
	if again, notice := startHook(t, e, term, "block:a", "s1"); !again.holds(alpha) || !strings.Contains(notice, "you hold the project") {
		t.Errorf("the holder's repeated hook: holds %v\n%s", again.lease.HoldsProject, notice)
	}
	leaveProject(t, e, "block:a")
	if r := recordOf(t, e, second.Handle); r.holds(alpha) {
		t.Error("the second got the project with no adoption of its own")
	}
	second, notice = startHook(t, e, term, "block:b", "s2")
	if !second.holds(alpha) || !strings.Contains(notice, "you hold the project `alpha`") {
		t.Errorf("the project is free: the second holds %v\n%s", second.lease.HoldsProject, notice)
	}
	back, notice := openAt(t, e, term, "block:a", "s1", projectFolder(hub, "alpha"))
	if back.Handle != first.Handle {
		t.Fatalf("resumed as %s, want %s", back.Handle, first.Handle)
	}
	wantBystander("the old holder resumed", back, notice, second.Handle)
	if beta, _ := openAt(t, e, term, "block:c", "s3", projectFolder(hub, "beta")); !beta.holds(core.Project{Hub: hub, Name: "beta"}) {
		t.Error("another project is not held by its own agent")
	}
}

// An agent that takes the holder's pane takes the project with it, and one whose
// process died with no hook run does not keep it from the next.
func TestAHolderThatIsGoneLeavesTheProjectFree(t *testing.T) {
	e, term, hub := projectWorld(t)
	alpha := core.Project{Hub: hub, Name: "alpha"}
	first, _ := openAt(t, e, term, "block:a", "s1", projectFolder(hub, "alpha"))
	second, _ := openAt(t, e, term, "block:a", "s2", projectFolder(hub, "alpha"))
	if !second.holds(alpha) || second.Handle == first.Handle {
		t.Fatalf("the agent that took the pane: %s holds %v", second.Handle, second.lease.HoldsProject)
	}
	killAgent(t, second.pid())
	third, notice := openAt(t, e, term, "block:b", "s3", projectFolder(hub, "alpha"))
	if !third.holds(alpha) || !strings.Contains(notice, "you hold the project `alpha`") {
		t.Errorf("opened after the holder died: holds %v\n%s", third.lease.HoldsProject, notice)
	}
	if r := recordOf(t, e, second.Handle); r.Live() || r.Project != alpha {
		t.Errorf("the dead holder: live %v, project %+v", r.Live(), r.Project)
	}
}

// Of agents that sit down in one project at the same time one holds it.
func TestAgentsAtOnceHaveOneHolder(t *testing.T) {
	e, term, hub := projectWorld(t)
	alpha := core.Project{Hub: hub, Name: "alpha"}
	blocks := []string{"block:a", "block:b", "block:c"}
	for round := range 5 {
		for _, b := range blocks {
			term.fgs[b] = rex.Process{PID: agentProcess(t), Name: "pi", Cwd: projectFolder(hub, "alpha")}
		}
		var wg sync.WaitGroup
		for _, b := range blocks {
			wg.Go(func() {
				if _, err := tryStart(e, term, b, b+string(rune('0'+round))); err != nil {
					t.Errorf("session-start in %s: %v", b, err)
				}
			})
		}
		wg.Wait()
		recs, err := e.agents()
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, r := range recs {
			if r.holds(alpha) {
				n++
			}
		}
		if n != 1 {
			t.Fatalf("round %d: %d holders", round, n)
		}
		for _, b := range blocks {
			leaveProject(t, e, b)
		}
	}
}

// An agent adopted before projects were gets none, wherever it is opened, and
// its record gains nothing.
func TestAnAgentOfAnEarlierVersionGetsNoProject(t *testing.T) {
	e, term, hub := projectWorld(t)
	old := time.Now().Add(-time.Hour)
	if err := putSeed(e.Store, seed{Handle: "pi-07", Kind: core.Pi, Role: core.PersonalRole, Server: fakeServer, BlockID: "block:old", SessionID: "session:s",
		AgentSessionID: "s-old", Cwd: projectFolder(hub, "alpha"), AdoptedAt: old, DepartedAt: &old}); err != nil {
		t.Fatal(err)
	}
	a, notice := openAt(t, e, term, "block:a", "s-old", projectFolder(hub, "alpha"))
	if a.Handle != "pi-07" || !a.Project.IsZero() || a.lease.HoldsProject || strings.Contains(notice, "Project:") {
		t.Errorf("resumed: %s, project %+v, holds %v\n%s", a.Handle, a.Project, a.lease.HoldsProject, notice)
	}
	for _, dir := range []string{"identities", "leases"} {
		b, err := os.ReadFile(filepath.Join(e.Paths.Home, dir, "pi-07.json"))
		if err != nil || strings.Contains(string(b), "desk") {
			t.Errorf("%s: %v\n%s", dir, err, b)
		}
	}
	if next, _ := openAt(t, e, term, "block:b", "s-new", projectFolder(hub, "alpha")); !next.holds(core.Project{Hub: hub, Name: "alpha"}) {
		t.Error("an old agent in the folder keeps the project from a new one")
	}
}

// The tab of a holder shows the project before the handle, one the user renamed
// keeps its name, and an agent that does not hold the project shows none.
func TestAHoldersTabShowsItsProject(t *testing.T) {
	e, term, hub := projectWorld(t)
	first, _ := openAt(t, e, term, "block:a", "s1", projectFolder(hub, "alpha"))
	second, _ := openAt(t, e, term, "block:b", "s2", projectFolder(hub, "alpha"))
	if got, want := term.tabs["window:1"], "alpha · personal("+string(first.Handle)+")"; got != want {
		t.Errorf("the holder's tab %q, want %q", got, want)
	}
	if got, want := term.tabs["window:2"], "personal("+string(second.Handle)+")"; got != want {
		t.Errorf("the other's tab %q, want %q", got, want)
	}
	if _, err := e.SetTask(context.Background(), Location{Block: "block:a"}, "review"); err != nil {
		t.Fatal(err)
	}
	if got, want := term.tabs["window:1"], "alpha · personal("+string(first.Handle)+") | review"; got != want {
		t.Errorf("with a task %q, want %q", got, want)
	}
	term.tabs["window:1"] = "my corner"
	startHook(t, e, term, "block:a", "s1")
	if got := term.tabs["window:1"]; got != "my corner" {
		t.Errorf("a tab renamed by hand became %q", got)
	}
}

// project list names every project of the Hub with its folder and who holds it.
func TestProjectListNamesTheHolders(t *testing.T) {
	e, term, hub := projectWorld(t)
	first, _ := openAt(t, e, term, "block:a", "s1", projectFolder(hub, "alpha"))
	list := func() []ProjectView {
		t.Helper()
		got, err := e.ListProjects(context.Background(), e.Getenv, "", "")
		if err != nil || len(got) != 2 || got[0].Name != "alpha" || got[1].Name != "beta" {
			t.Fatalf("projects %+v %v", got, err)
		}
		return got
	}
	got := list()
	if got[0].Holder == nil || *got[0].Holder != first.Handle || got[0].Folder != projectFolder(hub, "alpha") || got[0].Page != filepath.Join(projectFolder(hub, "alpha"), "CLAUDE.md") || got[1].Holder != nil {
		t.Errorf("projects %+v", got)
	}
	killAgent(t, first.pid())
	if got := list(); got[0].Holder != nil {
		t.Errorf("a dead agent holds alpha: %s", *got[0].Holder)
	}
	if !recordOf(t, e, first.Handle).Live() {
		t.Error("reading the projects parked an agent")
	}
}

// A tab moved to another session keeps its agent running, and the agent keeps
// its project only in a session of the project's Hub: moved out of it, it leaves the
// project to whoever starts there next, and has it again at a start of its own in
// a session of the Hub once it is free.
func TestAHolderMovedOutOfItsHubLeavesTheProject(t *testing.T) {
	e, term, hub := projectWorld(t)
	ctx := context.Background()
	alpha := core.Project{Hub: hub, Name: "alpha"}
	move := func(session string) {
		t.Helper()
		term.mu.Lock()
		if term.sessions == nil {
			term.sessions = map[string]string{}
		}
		from := term.sessionOf("window:1")
		term.sessions["window:1"] = session
		term.mu.Unlock()
		s, err := e.loadSession(ctx, fakeServer, from)
		if err != nil {
			t.Fatal(err)
		}
		if err := e.ReconcileSession(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	// session:u becomes the Hub's as an agent of no project starts there.
	term.windows["block:u"], term.sessions["window:4"] = "window:4", "session:u"
	openAt(t, e, term, "block:u", "s0", hub)
	first, _ := openAt(t, e, term, "block:a", "s1", projectFolder(hub, "alpha"))
	second, _ := openAt(t, e, term, "block:b", "s2", projectFolder(hub, "alpha"))

	move("session:u")
	if r := recordOf(t, e, first.Handle); r.SessionID != "session:u" || !r.holds(alpha) {
		t.Fatalf("moved within the Hub: in %s, holds %v", r.SessionID, r.lease.HoldsProject)
	}
	move("session:elsewhere")
	if r := recordOf(t, e, first.Handle); r.SessionID != "session:elsewhere" || !r.Live() || r.lease.HoldsProject || r.Project != alpha {
		t.Errorf("moved out of the Hub: in %s, live %v, holds %v, project %+v", r.SessionID, r.Live(), r.lease.HoldsProject, r.Project)
	}
	if err := e.refuseOffProject(recordOf(t, e, first.Handle), "opens no Epic"); err == nil || strings.Contains(err.Error(), "next start") || !strings.Contains(err.Error(), hub) {
		t.Errorf("outside the Hub it is refused with %v", err)
	}
	second, notice := startHook(t, e, term, "block:b", "s2")
	if !second.holds(alpha) || !strings.Contains(notice, "you hold the project `alpha`") {
		t.Errorf("the project of a holder that moved away: the next holds %v\n%s", second.lease.HoldsProject, notice)
	}
	move("session:s")
	if back, _ := startHook(t, e, term, "block:a", "s1"); back.holds(alpha) {
		t.Error("the one that moved back took a held project")
	}
}

// hungFor is a Terminal that never answers for block, as a stalled Rex.
type hungFor struct {
	Terminal
	block string
}

func (h hungFor) Foreground(ctx context.Context, block string) (rex.Process, bool, error) {
	if block == h.block {
		<-ctx.Done()
		return rex.Process{}, false, ctx.Err()
	}
	return h.Terminal.Foreground(ctx, block)
}

// A holder that Rex does not answer for counts as there, and asking costs a
// newcomer a part of its hook's time, not its adoption.
func TestAHolderRexDoesNotAnswerForDelaysNobody(t *testing.T) {
	e, term, hub := projectWorld(t)
	first, _ := openAt(t, e, term, "block:a", "s1", projectFolder(hub, "alpha"))
	term.mu.Lock()
	pid := agentProcess(t)
	term.fgs["block:b"] = rex.Process{PID: pid, Name: "pi", Cwd: projectFolder(hub, "alpha")}
	term.mu.Unlock()
	e.Rex = hungFor{Terminal: e.Rex, block: "block:a"}
	e.RexOn = func(string) Terminal { return e.Rex }
	budget, ok := install.Budget("session-start")
	if !ok {
		t.Fatal("session-start has no budget")
	}
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	r, err := asAgent(e, pid).Hook(ctx, EventSessionStart, core.Pi, Location{Block: "block:b"}, HookInput{SessionID: "s2", AgentPID: pid})
	if err != nil || !strings.Contains(r.Notice, string(first.Handle)+" holds the project `alpha`") {
		t.Fatalf("beside a holder Rex does not answer for: %v\n%s", err, r.Notice)
	}
	if left, _ := ctx.Deadline(); time.Until(left) < budget/2 {
		t.Errorf("the start used all but %v of its %v", time.Until(left), budget)
	}
}

// A holder that leaves between an agent's adoption and its start notice left
// the project free: the notice says that, and not that the session is of another
// Hub.
func TestAProjectFreedSinceTheAdoptionIsToldFree(t *testing.T) {
	e, term, hub := projectWorld(t)
	openAt(t, e, term, "block:a", "s1", projectFolder(hub, "alpha"))
	second, _ := openAt(t, e, term, "block:b", "s2", projectFolder(hub, "alpha"))
	leaveProject(t, e, "block:a")
	if err := e.refuseOffProject(second, "opens no Epic"); err == nil || !strings.Contains(err.Error(), "next start") {
		t.Errorf("at a free project it is refused with %v", err)
	}
	notice, _ := e.projectNotice(second)
	if !strings.Contains(notice, "nobody holds the project `alpha`") || !strings.Contains(notice, "at your next start") || strings.Contains(notice, "not of that Hub") {
		t.Errorf("the notice of a project freed meanwhile:\n%s", notice)
	}
}

// The store itself keeps a project to one holder (I5).
func TestALeaseNeverTakesAHeldProject(t *testing.T) {
	e, term, hub := projectWorld(t)
	first, _ := openAt(t, e, term, "block:a", "s1", projectFolder(hub, "alpha"))
	second, _ := openAt(t, e, term, "block:b", "s2", projectFolder(hub, "alpha"))
	l := *second.lease
	l.HoldsProject = true
	if _, err := e.Store.AcquireLease(l, e.Now()); !errors.Is(err, store.ErrProjectHeld) || !strings.Contains(err.Error(), string(first.Handle)) {
		t.Errorf("a second holder was written: %v", err)
	}
	if _, ok, err := e.Store.LeaseOf(second.Handle); err != nil || !ok || recordOf(t, e, second.Handle).lease.HoldsProject {
		t.Errorf("the second's lease after the refusal: %v %v", ok, err)
	}
}
