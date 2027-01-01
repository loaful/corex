package app

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
	"github.com/loaful/corex/internal/trust"
)

// keptProjects is projectEpics whose keepers and sweeps run as corex's own processes
// do, beside the command that starts them, and whose opened tabs start an
// agent as start says.
type keptProjects struct {
	*projectEpics
	procs sync.WaitGroup
	// start is what the agent of a new tab does; the default is adopted at once.
	start func(l launch)

	mu      sync.Mutex
	notices []string
	keepers int
}

func newKeptProjects(t *testing.T) *keptProjects {
	t.Helper()
	w := &keptProjects{projectEpics: newProjectEpics(t)}
	w.e.timings.openingFor, w.e.timings.keeperEnds = 10*time.Second, true
	w.e.Notify = func(_ Location, title, text string) error {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.notices = append(w.notices, title+"\n"+text)
		return nil
	}
	// The goroutines read the Env as it is when they are started: a test that
	// freezes the clock (clockWorld) writes w.e.Now, and a keeper or sweep
	// still running would read it as the write happens.
	w.e.StartProjectKeeper = func(hub string) error {
		w.mu.Lock()
		w.keepers++
		w.mu.Unlock()
		e := w.e
		w.procs.Go(func() {
			if err := e.KeepProjects(t.Context(), hub); err != nil && t.Context().Err() == nil {
				t.Errorf("the keeper: %v", err)
			}
		})
		return nil
	}
	w.e.StartHubSweep = func(hub core.HubKey) error {
		e := w.e
		w.procs.Go(func() {
			if err := e.HubSweep(t.Context(), hub); err != nil && t.Context().Err() == nil {
				t.Errorf("the sweep: %v", err)
			}
		})
		return nil
	}
	w.start = func(l launch) { w.adopt(t, l) }
	w.term.started = func(l launch) { w.start(l) }
	t.Cleanup(w.procs.Wait)
	return w
}

// adopt starts the agent of the tab l, under the handle reserved for it.
func (w *keptProjects) adopt(t *testing.T, l launch) {
	token := cmdEnv(l.Command, ReservationEnv)
	r, ok, err := w.e.Store.ReservationOf(token)
	if err != nil || !ok {
		t.Errorf("the reservation of %s: %v, %v", l.Block, ok, err)
		return
	}
	pid := agentProcess(t)
	w.term.mu.Lock()
	w.term.fgs[l.Block] = rex.Process{PID: pid, Name: string(r.Kind), Cwd: l.Dir}
	w.term.mu.Unlock()
	if _, err := asAgent(w.e, pid).Hook(t.Context(), EventSessionStart, r.Kind, Location{Block: l.Block}, HookInput{SessionID: "of-" + l.Block, AgentPID: pid, Reservation: token}); err != nil {
		t.Errorf("the start of %s: %v", l.Block, err)
	}
}

func (w *keptProjects) launches() []launch {
	w.term.mu.Lock()
	defer w.term.mu.Unlock()
	return slices.Clone(w.term.launches)
}

func (w *keptProjects) shownNow() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.notices)
}

// settled waits until no keeper or sweep runs, and fails unless tabs were
// opened and notices shown in all.
func (w *keptProjects) settled(t *testing.T, when string, tabs, notices int) {
	t.Helper()
	w.procs.Wait()
	if n := len(w.launches()); n != tabs {
		t.Errorf("%s: %d tabs were opened, want %d", when, n, tabs)
	}
	if got := w.shownNow(); len(got) != notices {
		t.Errorf("%s: the desktop showed %d notices, want %d:\n%s", when, len(got), notices, strings.Join(got, "\n--\n"))
	}
}

func (w *keptProjects) opening(t *testing.T) store.ProjectOpening {
	t.Helper()
	o, _, err := w.e.Store.ProjectOpening(w.project("alpha"))
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func (w *keptProjects) holder(t *testing.T, name string) agent {
	t.Helper()
	recs, err := w.e.agents()
	if err != nil {
		t.Fatal(err)
	}
	a, _ := projectHolder(recs, w.project(name))
	return a
}

func (w *keptProjects) leave(t *testing.T) {
	t.Helper()
	leaveProject(t, w.e, w.holder(t, "alpha").BlockID)
	w.procs.Wait()
}

// An appointment with nobody there opens the Coordinator, on what the user
// asked for, in the user's own lane, and with a first prompt that quotes
// nobody.
func TestAnAppointmentOpensTheCoordinator(t *testing.T) {
	w := newKeptProjects(t)
	openAt(t, w.e, w.term, "block:b", "s2", w.hub)
	dry := w.appoint(t, AppointRequest{Repos: []string{NoRepository}, Harness: "claude", Model: "haiku", DryRun: true})
	if dry.Coordinator.Status != CoordinatorStarting || dry.Coordinator.Model != "haiku" || len(w.launches()) != 0 {
		t.Errorf("a dry run: %+v, %d tabs", dry.Coordinator, len(w.launches()))
	}
	res := w.appoint(t, AppointRequest{Repos: []string{NoRepository}, Harness: "claude", Model: "haiku", Asked: "QUOTE ME"})
	if res.Coordinator.Status != CoordinatorOpened || res.Project.Holder == nil || *res.Project.Holder != res.Coordinator.Handle {
		t.Fatalf("appointed: %+v at %+v", res.Coordinator, res.Project)
	}
	w.settled(t, "appointed", 1, 0)
	l := w.launches()[0]
	cmd := strings.Join(l.Command, "\x00")
	if l.Dir != projectFolder(w.hub, "alpha") || l.Label != core.CoordinatorRole || !strings.Contains(cmd, "\x00claude\x00") || !strings.Contains(cmd, "haiku") || l.Command[len(l.Command)-1] != core.CoordinatorPrompt {
		t.Errorf("opened %+v", l)
	}
	if strings.Contains(cmd, "QUOTE ME") {
		t.Errorf("the command quotes the user: %q", l.Command)
	}
	w.is(t, "opened", l.Block, core.CoordinatorRole, true)
	if again := w.appoint(t, AppointRequest{}); again.Coordinator.Status != CoordinatorHere || again.Changed {
		t.Errorf("appointed again while it is there: %+v", again)
	}
	w.settled(t, "appointed again", 1, 0)
}

// Work that waits with nobody there opens one Coordinator however many write at
// once, an entry opens at most one, and what asks nothing opens none.
func TestWorkThatWaitsOpensOneCoordinator(t *testing.T) {
	w := newKeptProjects(t)
	openAt(t, w.e, w.term, "block:b", "s2", w.hub)
	p1 := w.at(t, "block:b")
	openAt(t, w.e, w.term, "block:a", "s1", projectFolder(w.hub, "alpha"))
	before := w.send(t, p1, ProjectSendRequest{Project: "alpha", Body: "kept before", OpID: "before"})
	if before.Coordinator.Status != CoordinatorNone {
		t.Errorf("a project with none: %+v", before.Coordinator)
	}
	w.appoint(t, AppointRequest{Repos: []string{w.dir}})
	w.leave(t)
	_ = w.e.HubSweep(t.Context(), w.key())
	w.settled(t, "an entry kept before the appointment", 0, 0)
	if r := w.send(t, p1, ProjectSendRequest{Project: "alpha", Body: "kept before", OpID: "before"}); r.Coordinator.Status != CoordinatorVacant || r.Coordinator.Reason != reasonKeptBefore {
		t.Errorf("its retry: %+v", r.Coordinator)
	}

	if r := w.send(t, p1, ProjectSendRequest{Project: "alpha", Body: "only to know", Informs: true, OpID: "fyi"}); r.Coordinator.Status != CoordinatorVacant || r.Coordinator.Reason != reasonInforms {
		t.Errorf("--informs: %+v", r.Coordinator)
	}
	if _, err := w.e.SendToProject(t.Context(), p1, ProjectSendRequest{Project: "alpha", Body: "only to know", OpID: "fyi"}); reasonOf(err) != "op_id_reused" {
		t.Errorf("the same op id that opens: %v", err)
	}
	w.settled(t, "--informs", 0, 0)

	var both [2]ProjectSendResult
	var wg sync.WaitGroup
	for i := range both {
		wg.Go(func() {
			r, err := w.e.SendToProject(t.Context(), p1, ProjectSendRequest{Project: "alpha", Body: fmt.Sprintf("task %d", i)})
			if err != nil {
				t.Error(err)
			}
			both[i] = r
		})
	}
	wg.Wait()
	w.settled(t, "two at once", 1, 0)
	opened := 0
	for _, r := range both {
		if r.Coordinator.Status == CoordinatorOpened {
			opened++
		} else if r.Coordinator.Status != CoordinatorHere {
			t.Errorf("two at once: %+v", r.Coordinator)
		}
		if r.Shown || r.Project.Holder == nil {
			t.Errorf("two at once: %+v", r)
		}
	}
	if opened == 0 {
		t.Errorf("neither says that it opened one: %+v", both)
	}

	// Whoever came leaves with them unread. The later one may open another agent
	// of its own; then neither opens any more, and each shows once.
	w.leave(t)
	if w.holder(t, "alpha").Live() {
		w.leave(t)
	}
	tabs := len(w.launches())
	for range 2 {
		_ = w.e.HubSweep(t.Context(), w.key())
	}
	w.settled(t, "each opened one left", tabs, 0)
	if tabs > 2 {
		t.Errorf("two tasks opened %d tabs", tabs)
	}
}

// A report of an open Epic opens the Coordinator too, one of a closed Epic and
// a lead's answer do not, and whoever only stands by is given no project for it.
func TestAReportOpensTheCoordinator(t *testing.T) {
	w := newKeptProjects(t)
	openAt(t, w.e, w.term, "block:a", "s1", projectFolder(w.hub, "alpha"))
	w.appoint(t, AppointRequest{Repos: []string{w.dir}})
	epic := w.open(t, w.at(t, "block:a"), EpicRequest{Name: "login"})
	shown := len(w.shownNow())
	openAt(t, w.e, w.term, "block:b", "s2", projectFolder(w.hub, "alpha"))
	w.leave(t)
	w.settled(t, "the Coordinator left with nothing waiting", 0, shown)

	answer, _, err := w.e.Store.AppendHubInbox(t.Context(), w.hub, store.HubInboxEntry{Epic: epic.SessionID, HubKey: w.key(), Kind: store.InboxAttention,
		Subject: attentionAnswer, By: "codex-11", Body: "on main", InReplyTo: 1, DedupeKey: "answer"}, w.e.Now())
	if err != nil {
		t.Fatal(err)
	}
	w.e.ringHub(t.Context(), answer)
	// Nobody is there, so the answer waits in the inbox, shown nothing: the
	// desktop is told by the human queue's delivery slot, not by the ring.
	if waits, err := w.e.Store.HubWaits(w.key()); err != nil || len(waits) == 0 {
		t.Errorf("an answer nobody heard waits: %v %v", waits, err)
	}
	w.settled(t, "an answer", 0, shown)

	w.report(t, epic, "done")
	w.settled(t, "a hand-back", 1, shown)
	w.is(t, "beside the one opened", "block:b", core.PersonalRole, false)
	if a := w.holder(t, "alpha"); a.BlockID != w.launches()[0].Block || a.Role != core.CoordinatorRole {
		t.Errorf("the project is held by %s as %q", a.Handle, a.Role)
	}
}

// A start that fails after its tab opened pauses the project: nothing opens there,
// each entry shows once, until somebody sits down or the user appoints again.
func TestAFailedStartPausesTheProject(t *testing.T) {
	w := newKeptProjects(t)
	openAt(t, w.e, w.term, "block:b", "s2", w.hub)
	p1 := w.at(t, "block:b")
	openAt(t, w.e, w.term, "block:a", "s1", projectFolder(w.hub, "alpha"))
	w.appoint(t, AppointRequest{Repos: []string{NoRepository}})
	w.leave(t)
	w.start = func(l launch) {
		w.term.mu.Lock()
		w.term.closed = append(w.term.closed, l.Block)
		w.term.mu.Unlock()
	}
	r := w.send(t, p1, ProjectSendRequest{Project: "alpha", Body: "one"})
	if c := r.Coordinator; c.Status != CoordinatorNotOpened || c.Reason != string(core.StartupExited) || !strings.Contains(c.Detail, "corex project appoint 'alpha' --asked") || r.Shown {
		t.Errorf("a start that failed: %+v", r)
	}
	w.settled(t, "a start that failed", 1, 0)
	if waits, err := w.e.Store.HubWaits(noticeHub(w.hub)); err != nil || len(waits) == 0 {
		t.Errorf("the entry nobody heard waits: %v %v", waits, err)
	}
	w.send(t, p1, ProjectSendRequest{Project: "alpha", Body: "two"})
	w.settled(t, "a second task at a paused project", 1, 0)

	// Appointed again it is tried again, and that may fail too.
	if c := w.appoint(t, AppointRequest{}).Coordinator; c.Status != CoordinatorNotOpened || c.Reason != string(core.StartupExited) {
		t.Errorf("appointed again: %+v", c)
	}
	w.settled(t, "appointed again", 2, 0)
	openAt(t, w.e, w.term, "block:c", "s3", projectFolder(w.hub, "alpha"))
	w.procs.Wait()
	if o := w.opening(t); o.State != store.OpeningOpened || o.Detail != "" {
		t.Errorf("somebody sat down: %+v", o)
	}
	w.leave(t)
	w.start = func(l launch) { w.adopt(t, l) }
	if c := w.send(t, p1, ProjectSendRequest{Project: "alpha", Body: "three"}).Coordinator; c.Status != CoordinatorOpened {
		t.Errorf("after the pause: %+v", c)
	}
	w.settled(t, "after the pause", 3, 0)
}

// What Rex answers to the tab is lost, or the keeper died as the agent started:
// nobody knows what came of it, so the project is paused.
func TestAnUnknownStartPausesTheProject(t *testing.T) {
	w := newKeptProjects(t)
	openAt(t, w.e, w.term, "block:b", "s2", w.hub)
	w.start = func(launch) {}
	w.term.launchThenFail = errors.New("the reply was lost")
	if c := w.appoint(t, AppointRequest{Repos: []string{NoRepository}}).Coordinator; c.Status != CoordinatorNotOpened || c.Reason != reasonOutcomeUnknown {
		t.Errorf("a lost reply: %+v", c)
	}
	if o := w.opening(t); o.State != store.OpeningPaused {
		t.Errorf("a lost reply: %+v", o)
	}
	if _, err := w.e.Store.UpdateProjectOpening(t.Context(), w.project("alpha"), func(o *store.ProjectOpening) bool {
		o.State, o.At = store.OpeningStarting, w.e.Now()
		return true
	}); err != nil {
		t.Fatal(err)
	}
	if err := w.e.KeepProjects(t.Context(), w.hub); err != nil {
		t.Fatal(err)
	}
	if o := w.opening(t); o.State != store.OpeningPaused || o.Reason != reasonOutcomeUnknown || o.Detail != "corex stopped while the agent started" {
		t.Errorf("a keeper that died: %+v", o)
	}
	w.settled(t, "unknown", 1, 0)
}

// What keeps an agent from starting is found before a tab: the project is not
// paused, the answer names the way out, and the next entry has it tried again.
func TestARefusedOpeningIsTriedAgain(t *testing.T) {
	w := newKeptProjects(t)
	openAt(t, w.e, w.term, "block:b", "s2", w.hub)
	p1 := w.at(t, "block:b")
	openAt(t, w.e, w.term, "block:a", "s1", projectFolder(w.hub, "alpha"))
	w.appoint(t, AppointRequest{Repos: []string{NoRepository}})
	w.leave(t)
	claude := filepath.Join(w.e.TranscriptHome, ".claude.json")
	trusted, err := os.ReadFile(claude)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(claude); err != nil {
		t.Fatal(err)
	}
	folder := projectFolder(w.hub, "alpha")
	r := w.send(t, p1, ProjectSendRequest{Project: "alpha", Body: "one"})
	if c := r.Coordinator; c.Status != CoordinatorNotOpened || c.Reason != trust.ReasonUntrusted || c.Next != "corex trust grant "+shellQuote(folder) || r.Shown {
		t.Errorf("an untrusted folder: %+v", r)
	}
	w.settled(t, "an untrusted folder", 0, 0)
	if err := os.WriteFile(claude, trusted, 0o600); err != nil {
		t.Fatal(err)
	}
	if c := w.send(t, p1, ProjectSendRequest{Project: "alpha", Body: "two"}).Coordinator; c.Status != CoordinatorOpened {
		t.Errorf("trusted now: %+v", c)
	}
	w.settled(t, "trusted now", 1, 0)

	// With no session of the Hub open there is no place for a tab; the next
	// personal agent makes one, and what waited opens the Coordinator there.
	w.leave(t)
	leaveProject(t, w.e, "block:b")
	w.term.mu.Lock()
	w.term.killed = []string{"session:s"}
	w.term.mu.Unlock()
	if c := w.send(t, w.user(), ProjectSendRequest{Project: "alpha", Body: "three"}).Coordinator; c.Reason != reasonNoHubSession {
		t.Errorf("no session: %+v", c)
	}
	w.settled(t, "no session", 1, 0) // the second task was left unread
	openAt(t, w.e, w.term, "block:c", "s3", w.hub)
	w.settled(t, "a session again", 2, 0)
	if a := w.holder(t, "alpha"); a.SessionID != "session:t" {
		t.Errorf("opened in %q", a.SessionID)
	}
}

// At most two Coordinators of a Hub start at the same time; the third waits.
func TestTwoCoordinatorsStartAtOnce(t *testing.T) {
	w := newKeptProjects(t)
	openAt(t, w.e, w.term, "block:b", "s2", w.hub)
	names := []string{"alpha", "beta", "gamma", "delta"}
	var mu sync.Mutex
	starting, most := 0, 0
	w.start = func(l launch) {
		mu.Lock()
		starting++
		most = max(most, starting)
		mu.Unlock()
		w.procs.Go(func() {
			time.Sleep(100 * time.Millisecond)
			mu.Lock()
			starting--
			mu.Unlock()
			w.adopt(t, l)
		})
	}
	var wg sync.WaitGroup
	for _, name := range names {
		if err := os.MkdirAll(projectFolder(w.hub, name), 0o700); err != nil {
			t.Fatal(err)
		}
		wg.Go(func() {
			r, err := w.e.AppointProject(t.Context(), w.user(), AppointRequest{Hub: w.hub, Project: name, Repos: []string{NoRepository}, Asked: "one for each"})
			if err != nil || r.Coordinator.Status != CoordinatorOpened {
				t.Errorf("%s: %+v %v", name, r.Coordinator, err)
			}
		})
	}
	wg.Wait()
	w.settled(t, "four projects", 4, 0)
	if most != openingsAtOnce {
		t.Errorf("%d started at once, want %d", most, openingsAtOnce)
	}
}

// --replace opens another agent though one holds the project: the one there keeps
// its tab and holds nothing, not even at the user's prompt to it while the
// other starts, and gets the project back only when nothing came of that.
func TestReplaceTakesTheProjectFromItsHolder(t *testing.T) {
	w := newKeptProjects(t)
	openAt(t, w.e, w.term, "block:a", "s1", projectFolder(w.hub, "alpha"))
	w.appoint(t, AppointRequest{Repos: []string{NoRepository}})
	w.prompt(t, "block:a", "s1", core.Pi, "hello")
	if c := w.appoint(t, AppointRequest{Model: "haiku"}).Coordinator; c.Status != CoordinatorHere {
		t.Errorf("a new model for later: %+v", c)
	}
	w.settled(t, "a new model for later", 0, 0)
	openAt(t, w.e, w.term, "block:c", "s3", projectFolder(w.hub, "alpha"))
	w.start = func(l launch) {
		for block, session := range map[string]string{"block:a": "s1", "block:c": "s3"} {
			w.prompt(t, block, session, core.Pi, "hello")
			w.is(t, "while the other starts", block, core.PersonalRole, false)
		}
		openAt(t, w.e, w.term, "block:d", "s4", projectFolder(w.hub, "alpha"))
		w.is(t, "opened while the other starts", "block:d", core.PersonalRole, false)
		w.adopt(t, l)
	}
	res := w.appoint(t, AppointRequest{Replace: true})
	if res.Coordinator.Status != CoordinatorOpened || res.Coordinator.Model != "haiku" {
		t.Fatalf("replaced: %+v", res)
	}
	w.settled(t, "replaced", 1, 0)
	old := w.is(t, "replaced", "block:a", core.PersonalRole, false)
	if got, want := w.term.tabs["window:1"], "alpha · standby("+string(old.Handle)+")"; got != want {
		t.Errorf("its tab %q, want %q", got, want)
	}

	w.leave(t)
	w.prompt(t, "block:a", "s1", core.Pi, "hello")
	w.is(t, "the other left", "block:a", core.CoordinatorRole, true)
	w.start = func(l launch) {
		w.term.mu.Lock()
		w.term.closed = append(w.term.closed, l.Block)
		w.term.mu.Unlock()
	}
	if c := w.appoint(t, AppointRequest{Replace: true}).Coordinator; c.Status != CoordinatorNotOpened {
		t.Errorf("a replacement that failed: %+v", c)
	}
	w.prompt(t, "block:a", "s1", core.Pi, "hello")
	w.is(t, "nothing came of it", "block:a", core.CoordinatorRole, true)

	// One given up before any tab leaves the holder where it is, and says so.
	if err := os.Remove(filepath.Join(w.e.TranscriptHome, ".claude.json")); err != nil {
		t.Fatal(err)
	}
	res = w.appoint(t, AppointRequest{Replace: true})
	if c := res.Coordinator; c.Status != CoordinatorNotOpened || c.Reason != trust.ReasonUntrusted || c.Next == "" || res.Project.Holder == nil {
		t.Errorf("a replacement given up: %+v at %+v", c, res.Project)
	}
	w.is(t, "given up", "block:a", core.CoordinatorRole, true)
}

// What an opening was planned on is read again as it begins: an Epic closed
// meanwhile opens nobody.
func TestAnOpeningAsksAgainWhatWaits(t *testing.T) {
	w := newKeptProjects(t)
	openAt(t, w.e, w.term, "block:b", "s2", w.hub)
	openAt(t, w.e, w.term, "block:a", "s1", projectFolder(w.hub, "alpha"))
	w.appoint(t, AppointRequest{Repos: []string{w.dir}})
	epic := w.open(t, w.at(t, "block:a"), EpicRequest{Name: "login"})
	w.leave(t)
	start := w.e.StartProjectKeeper
	w.e.StartProjectKeeper = func(string) error { return nil }
	w.report(t, epic, "done")
	owed, err := w.e.owedOpenings(t.Context(), w.hub)
	if err != nil || len(owed) != 1 {
		t.Fatalf("a hand-back owes %+v, %v", owed, err)
	}
	if _, err := w.e.CloseEpicFor(t.Context(), w.user(), CloseRequest{Session: epic.SessionID, Asked: "close it", Force: true}); err != nil {
		t.Fatal(err)
	}
	w.procs.Wait() // the close had the Hub swept
	w.e.StartProjectKeeper = start
	if err := w.e.openCoordinator(t.Context(), owed[0]); err != nil {
		t.Fatal(err)
	}
	w.procs.Wait()
	if n := len(w.launches()); n != 0 {
		t.Errorf("a closed Epic opened %d tabs", n)
	}
}

// A keeper that dies between the pause and what the pause owes leaves it to the
// next one: the entry nobody heard stays in the Hub's inbox, waiting.
func TestTheNextKeeperTellsWhatAPauseOwes(t *testing.T) {
	w := newKeptProjects(t)
	openAt(t, w.e, w.term, "block:b", "s2", w.hub)
	openAt(t, w.e, w.term, "block:a", "s1", projectFolder(w.hub, "alpha"))
	w.appoint(t, AppointRequest{Repos: []string{NoRepository}})
	w.leave(t)
	start := w.e.StartProjectKeeper
	w.e.StartProjectKeeper = func(string) error { return nil }
	x, o, _, err := w.e.keepMessage(t.Context(), w.hub, store.HubInboxEntry{Project: "alpha", Body: "task", By: core.UserHandle}, "", "")
	if err != nil || !o.Opening || o.Shown {
		t.Fatalf("kept %+v, %v", o, err)
	}
	if _, err := w.e.Store.UpdateProjectOpening(t.Context(), w.project("alpha"), func(o *store.ProjectOpening) bool {
		o.State, o.Covers, o.Reason, o.Detail = store.OpeningPaused, x.Seq, reasonOutcomeUnknown, "it died"
		return true
	}); err != nil {
		t.Fatal(err)
	}
	w.e.StartProjectKeeper = start
	for range 2 {
		if err := w.e.KeepProjects(t.Context(), w.hub); err != nil {
			t.Fatal(err)
		}
	}
	w.settled(t, "after the next keeper", 0, 0)
	if waits, err := w.e.Store.HubWaits(noticeHub(w.hub)); err != nil || !slices.Contains(waits, x.Seq) {
		t.Errorf("what the pause owes waits: %v %v, want entry %d", waits, err, x.Seq)
	}
}

// An end waits for the agent that starts as it is given, who is a personal
// agent from its first turn; nothing opens after it.
func TestAnEndWaitsForTheOpeningUnderWay(t *testing.T) {
	w := newKeptProjects(t)
	openAt(t, w.e, w.term, "block:b", "s2", w.hub)
	p1 := w.at(t, "block:b")
	asked, ended := make(chan struct{}), make(chan struct{})
	w.start = func(l launch) {
		close(asked)
		w.procs.Go(func() {
			// Until the end is on record; the end itself is still waiting.
			for {
				if _, stands, err := w.e.appointed(w.project("alpha")); err != nil || !stands {
					break
				}
				time.Sleep(time.Millisecond)
			}
			select {
			case <-ended:
				t.Error("the end did not wait")
			case <-time.After(50 * time.Millisecond):
			}
			w.adopt(t, l)
		})
	}
	w.procs.Go(func() { w.appoint(t, AppointRequest{Repos: []string{NoRepository}}) })
	<-asked
	res := w.dismiss(t)
	close(ended)
	if !res.Changed || res.Project.Holder == nil {
		t.Errorf("the end: %+v", res)
	}
	w.settled(t, "ended", 1, 0)
	w.is(t, "ended as it started", w.launches()[0].Block, core.PersonalRole, true)
	w.leave(t)
	if r := w.send(t, p1, ProjectSendRequest{Project: "alpha", Body: "later"}); r.Coordinator.Status != CoordinatorNone {
		t.Errorf("after the end: %+v", r.Coordinator)
	}
	w.settled(t, "after the end", 1, 0)
}

// With nobody appointed nothing is opened, started, or written for a project.
func TestWithNobodyAppointedNothingOpens(t *testing.T) {
	w := newKeptProjects(t)
	openAt(t, w.e, w.term, "block:b", "s2", w.hub)
	openAt(t, w.e, w.term, "block:a", "s1", projectFolder(w.hub, "alpha"))
	epic := w.open(t, w.at(t, "block:a"), EpicRequest{Name: "login"})
	shown := len(w.shownNow())
	w.leave(t)
	w.report(t, epic, "done")
	r := w.send(t, w.at(t, "block:b"), ProjectSendRequest{Project: "alpha", Body: "one"})
	if r.Coordinator != (CoordinatorView{Status: CoordinatorNone}) || r.Shown {
		t.Errorf("sent: %+v", r)
	}
	w.settled(t, "nobody appointed", 0, shown)
	if _, err := os.Stat(filepath.Join(w.e.Paths.Extensions(), "desks")); !errors.Is(err, os.ErrNotExist) || w.keepers != 0 {
		t.Errorf("%d keepers ran, and the projects' records: %v", w.keepers, err)
	}
}
