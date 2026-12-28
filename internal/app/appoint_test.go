package app

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// appoint gives the desk alpha a Coordinator on the user's word.
func (w *deskEpics) appoint(t *testing.T, r AppointRequest) AppointResult {
	t.Helper()
	r.Hub, r.Desk = w.hub, "alpha"
	if r.Asked == "" {
		r.Asked = "give alpha a coordinator"
	}
	res, err := w.e.AppointDesk(t.Context(), w.user(), r)
	if err != nil {
		t.Fatalf("appoint alpha: %v", err)
	}
	return res
}

func (w *deskEpics) dismiss(t *testing.T) DismissResult {
	t.Helper()
	res, err := w.e.DismissDesk(t.Context(), w.user(), DismissRequest{Hub: w.hub, Desk: "alpha", Asked: "no coordinator any more"})
	if err != nil {
		t.Fatalf("dismiss alpha: %v", err)
	}
	return res
}

// prompt is the hook of a turn that text starts in block's process, and what
// the agent is told.
func (w *deskEpics) prompt(t *testing.T, block, session string, kind core.Kind, text string) string {
	t.Helper()
	a, ok, err := w.e.agentAt(block)
	if err != nil || !ok {
		t.Fatalf("the agent of %s: %v %v", block, ok, err)
	}
	r, err := asAgent(w.e, a.pid()).Hook(t.Context(), EventPrompt, kind, Location{Block: block}, HookInput{SessionID: session, AgentPID: a.pid(), Prompt: text})
	if err != nil {
		t.Fatalf("a prompt in %s: %v", block, err)
	}
	return r.Notice
}

// is fails unless block's agent goes by role and holds alpha or not.
func (w *deskEpics) is(t *testing.T, when, block, role string, holds bool) agent {
	t.Helper()
	a, _, err := w.e.agentAt(block)
	if err != nil {
		t.Fatal(err)
	}
	if a.Role != role || a.holds(w.desk("alpha")) != holds {
		t.Errorf("%s: %s is %q and holds the project %v; want %q, %v", when, a.Handle, a.Role, a.holds(w.desk("alpha")), role, holds)
	}
	return a
}

const doorbell = "AMQ: 1 unread from notify. Run corex mail drain --include-body"

// The agent at the desk becomes the Coordinator with no restart, and is a
// personal agent again after the end: by name at its own next prompt, which
// also tells it its new role, and at no doorbell.
func TestTheHolderIsTheCoordinatorFromItsNextTurn(t *testing.T) {
	w := newDeskEpics(t)
	openAt(t, w.e, w.term, "block:a", "s1", deskFolder(w.hub, "alpha"))
	w.appoint(t, AppointRequest{Repos: []string{w.dir}})
	w.is(t, "appointed, before its turn", "block:a", core.PersonalRole, true)
	w.prompt(t, "block:a", "s1", core.Pi, doorbell)
	w.is(t, "after a doorbell", "block:a", core.PersonalRole, true)
	if said := w.prompt(t, "block:a", "s1", core.Pi, "hello"); !strings.Contains(said, "you hold the project `alpha`") || !strings.Contains(said, "coordinator") {
		t.Errorf("its next turn tells it:\n%s", said)
	}
	a := w.is(t, "after its next turn", "block:a", core.CoordinatorRole, true)
	if got, want := w.term.tabs["window:1"], "alpha · coord("+string(a.Handle)+")"; got != want {
		t.Errorf("its tab %q, want %q", got, want)
	}
	if w.prompt(t, "block:a", "s1", core.Pi, "again") != "" {
		t.Error("a turn that changes nothing tells it its role again")
	}

	w.dismiss(t)
	w.is(t, "dismissed, before its turn", "block:a", core.CoordinatorRole, true)
	w.prompt(t, "block:a", "s1", core.Pi, "hello")
	w.is(t, "dismissed, after its turn", "block:a", core.PersonalRole, true)
	if got, want := w.term.tabs["window:1"], "alpha · personal("+string(a.Handle)+")"; got != want {
		t.Errorf("its tab after the end %q, want %q", got, want)
	}
}

// An agent opened at an appointed desk that is empty is its Coordinator from
// the start; one opened beside it stands by, and takes the desk at the user's
// next prompt to it once nobody holds it, whatever rings meanwhile.
func TestAStandbyTakesTheDeskAtItsOwnTurn(t *testing.T) {
	w := newDeskEpics(t)
	w.appoint(t, AppointRequest{Repos: []string{NoRepository}})
	openAt(t, w.e, w.term, "block:a", "s1", deskFolder(w.hub, "alpha"))
	w.is(t, "opened at the empty project", "block:a", core.CoordinatorRole, true)
	two, said := openAt(t, w.e, w.term, "block:b", "s2", deskFolder(w.hub, "alpha"))
	w.is(t, "opened beside it", "block:b", core.PersonalRole, false)
	if !strings.Contains(said, "at the user's next prompt to you") {
		t.Errorf("a standby is told:\n%s", said)
	}
	if got, want := w.term.tabs["window:2"], "alpha · standby("+string(two.Handle)+")"; got != want {
		t.Errorf("a standby's tab %q, want %q", got, want)
	}
	w.prompt(t, "block:b", "s2", core.Pi, "hello")
	w.is(t, "at a turn while the project is held", "block:b", core.PersonalRole, false)
	leaveDesk(t, w.e, "block:a")
	w.prompt(t, "block:b", "s2", core.Pi, doorbell)
	w.is(t, "at a doorbell after the holder left", "block:b", core.PersonalRole, false)
	w.prompt(t, "block:b", "s2", core.Pi, "hello")
	w.is(t, "at its turn after the holder left", "block:b", core.CoordinatorRole, true)
	if got, want := w.term.tabs["window:2"], "alpha · coord("+string(two.Handle)+")"; got != want {
		t.Errorf("its tab then %q, want %q", got, want)
	}
}

// The prompt a revive types to the process it started is no word of the user's:
// it takes no desk, and the user's own next one does.
func TestARevivesOwnPromptTakesNoDesk(t *testing.T) {
	w := newDeskEpics(t)
	w.appoint(t, AppointRequest{Repos: []string{NoRepository}})
	openAt(t, w.e, w.term, "block:a", "s1", deskFolder(w.hub, "alpha"))
	two, _ := openAt(t, w.e, w.term, "block:b", "s2", deskFolder(w.hub, "alpha"))
	leaveDesk(t, w.e, "block:a")
	in := HookInput{SessionID: "s2", AgentPID: two.pid(), Prompt: "carry on", Revived: true}
	for _, step := range []struct {
		what  string
		role  string
		holds bool
	}{{"at the revive's prompt", core.PersonalRole, false}, {"at the user's next", core.CoordinatorRole, true}} {
		if _, err := asAgent(w.e, two.pid()).Hook(t.Context(), EventPrompt, core.Pi, Location{Block: "block:b"}, in); err != nil {
			t.Fatal(err)
		}
		w.is(t, step.what, "block:b", step.role, step.holds)
	}
}

// With nobody appointed an agent beside the holder gets the desk at its next
// start and no sooner, and its tab names no desk.
func TestWithNobodyAppointedATurnTakesNoDesk(t *testing.T) {
	w := newDeskEpics(t)
	w.appoint(t, AppointRequest{Repos: []string{NoRepository}})
	w.dismiss(t)
	openAt(t, w.e, w.term, "block:a", "s1", deskFolder(w.hub, "alpha"))
	two, said := openAt(t, w.e, w.term, "block:b", "s2", deskFolder(w.hub, "alpha"))
	if !strings.Contains(said, "You get the project at your next start after") {
		t.Errorf("an agent beside the holder is told:\n%s", said)
	}
	if got, want := w.term.tabs["window:2"], "personal("+string(two.Handle)+")"; got != want {
		t.Errorf("its tab %q, want %q", got, want)
	}
	leaveDesk(t, w.e, "block:a")
	w.prompt(t, "block:b", "s2", core.Pi, "hello")
	w.is(t, "at a turn", "block:b", core.PersonalRole, false)
	startHook(t, w.e, w.term, "block:b", "s2")
	w.is(t, "at a start", "block:b", core.PersonalRole, true)
}

// Whose prompt it is: a harness corex types into says what it was given, and
// one it does not type into need not.
func TestWhichPromptIsTheUsers(t *testing.T) {
	for _, c := range []struct {
		kind core.Kind
		in   HookInput
		want bool
	}{
		{core.Claude, HookInput{Prompt: "hello"}, true},
		{core.Claude, HookInput{Prompt: doorbell}, false},
		{core.Claude, HookInput{}, false},
		{core.Codex, HookInput{Prompt: "AMQ is slow, why?"}, true},
		{core.Agy, HookInput{LastUserInput: "hello"}, true},
		{core.Agy, HookInput{LastUserInput: doorbell}, false},
		{core.Pi, HookInput{}, true},
	} {
		if got := userPrompt(c.kind, normalize(c.kind, c.in)); got != c.want {
			t.Errorf("%s %+v: the user's %v, want %v", c.kind, c.in, got, c.want)
		}
	}
}

// The record keeps the user's words and what the project works in, whichever
// worktree named it; the first appointment needs a repository, and a later one
// adds to it, changes the launch, or changes nothing.
func TestAnAppointmentKeepsWhatTheUserSaid(t *testing.T) {
	w := newDeskEpics(t)
	repo := physical(t, t.TempDir())
	gitIn(t, repo, "init", "-q")
	gitIn(t, repo, "-c", "user.name=t", "-c", "user.email=t@localhost", "commit", "-q", "--allow-empty", "-m", "x")
	lane := filepath.Join(physical(t, t.TempDir()), "lane")
	gitIn(t, repo, "worktree", "add", "-q", lane)

	other := w.dir
	w.dir = lane
	if _, err := w.e.trustGate().Grant(t.Context(), repo, "explicit"); err != nil {
		t.Fatal(err)
	}
	openAt(t, w.e, w.term, "block:a", "s1", deskFolder(w.hub, "alpha"))
	past := w.open(t, w.at(t, "block:a"), EpicRequest{Name: "past"})
	_, err := w.e.AppointDesk(t.Context(), w.user(), AppointRequest{Hub: w.hub, Desk: "alpha", Asked: "it's time"})
	f, ok := fault.As(err)
	if !ok || f.Code != fault.Usage || !slices.Equal(f.Details["repos"].([]string), []string{repo}) || !strings.Contains(f.NextAction, "--repo "+shellQuote(repo)+" --asked "+shellQuote("it's time")) {
		t.Fatalf("a first appointment with no repository: %v; details %v, next %s (the Epic %s worked in %s)", err, f.Details, f.NextAction, past.SessionID, lane)
	}
	if _, ok, _ := w.e.appointed(w.desk("alpha")); ok {
		t.Fatal("a refused appointment stands")
	}
	res := w.appoint(t, AppointRequest{Repos: []string{lane}, Asked: "give alpha a coordinator"})
	if !res.Changed || res.Appointed.Asked != "give alpha a coordinator" || res.Appointed.By != core.UserHandle || !slices.Equal(res.Appointed.Repos, []string{repo}) || res.Desk.Holder == nil {
		t.Errorf("appointed: %+v %+v", res, res.Appointed)
	}
	since := res.Appointed.Since
	if res = w.appoint(t, AppointRequest{Repos: []string{repo}}); res.Changed {
		t.Errorf("the same repository, by its main worktree, changed %+v", res.Appointed)
	}
	if res = w.appoint(t, AppointRequest{Repos: []string{other}, Model: "haiku"}); !res.Changed || !slices.Equal(res.Appointed.Repos, []string{repo, other}) ||
		res.Appointed.Harness != core.Claude || res.Appointed.Model != "haiku" || !res.Appointed.Since.Equal(since) {
		t.Errorf("a second repository and a model: %+v", res.Appointed)
	}
	if res = w.appoint(t, AppointRequest{Harness: "agy"}); res.Appointed.Harness != core.Agy || res.Appointed.Model != "" {
		t.Errorf("another harness keeps the model of the one before: %+v", res.Appointed)
	}
	if res = w.appoint(t, AppointRequest{Repos: []string{NoRepository}}); !res.Changed || len(res.Appointed.Repos) != 0 {
		t.Errorf("--repo none: %+v", res.Appointed)
	}
	desks, err := w.e.ListDesks(t.Context(), paneEnv(""), w.hub, "alpha")
	if err != nil || len(desks) != 1 || desks[0].Appointed == nil || !desks[0].Appointed.Since.Equal(since) {
		t.Errorf("project list: %+v %v", desks, err)
	}
	if end := w.dismiss(t); !end.Changed || len(end.Epics) != 1 || end.Epics[0].SessionID != past.SessionID {
		t.Errorf("dismissed: %+v", end)
	}
	if end := w.dismiss(t); end.Changed {
		t.Errorf("dismissed twice: %+v", end)
	}
	if desks, err = w.e.ListDesks(t.Context(), paneEnv(""), w.hub, "beta"); err != nil || desks[0].Appointed != nil {
		t.Errorf("a project nobody was appointed for: %+v %v", desks, err)
	}
}

// Who may say it: the user, and a personal agent with their words. A bad
// repository or launch records nothing.
func TestWhoMayAppoint(t *testing.T) {
	w := newDeskEpics(t)
	openAt(t, w.e, w.term, "block:a", "s1", deskFolder(w.hub, "beta"))
	try := func(op Operator, r AppointRequest) error {
		r.Hub, r.Desk = w.hub, "alpha"
		_, err := w.e.AppointDesk(t.Context(), op, r)
		if err == nil {
			t.Fatalf("%+v was taken", r)
		}
		return err
	}
	code := func(err error) fault.Code {
		if f, ok := fault.As(err); ok {
			return f.Code
		}
		return ""
	}
	none := []string{NoRepository}
	if err := try(w.user(), AppointRequest{Repos: none}); code(err) != fault.ConfirmationRequired {
		t.Errorf("without the user's words: %v", err)
	}
	if err := try(Operator{Harness: core.Codex}, AppointRequest{Repos: none, Asked: "x"}); code(err) != fault.PermissionDenied {
		t.Errorf("by a harness no hook adopted: %v", err)
	}
	for _, r := range []AppointRequest{{Repos: []string{"none", w.dir}}, {Repos: []string{filepath.Join(w.dir, "nosuch")}}, {Repos: none, Model: "no such model"}, {Repos: none, Harness: "agy", Effort: "minimal"}} {
		r.Asked = "x"
		if err := try(w.user(), r); !errors.Is(err, ErrUsage) {
			t.Errorf("%+v: %v", r, err)
		}
	}
	if _, kept, err := w.e.Store.Appointment(w.desk("alpha")); kept || err != nil {
		t.Fatalf("a refused appointment was recorded: %v", err)
	}
	if _, err := w.e.AppointDesk(t.Context(), w.at(t, "block:a"), AppointRequest{Desk: "alpha", Repos: none, Asked: "give alpha one"}); err != nil {
		t.Errorf("by the agent of another project, with the user's words: %v", err)
	}
}

// A record that cannot be read is no word that the project has no Coordinator:
// it is an error, and the Coordinator keeps its name.
func TestAnUnreadableAppointmentIsNotNone(t *testing.T) {
	w := newDeskEpics(t)
	w.appoint(t, AppointRequest{Repos: []string{NoRepository}})
	openAt(t, w.e, w.term, "block:a", "s1", deskFolder(w.hub, "alpha"))
	files, err := filepath.Glob(filepath.Join(w.e.Paths.Extensions(), "desks", "*", "*", "appointment.json"))
	if err != nil || len(files) != 1 {
		t.Fatalf("the record: %v %v", files, err)
	}
	if err := os.WriteFile(files[0], []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := w.e.appointed(w.desk("alpha")); ok || err == nil {
		t.Errorf("a broken record reads as %v, %v", ok, err)
	}
	w.prompt(t, "block:a", "s1", core.Pi, "hello")
	w.is(t, "at a turn while the record is broken", "block:a", core.CoordinatorRole, true)
	if err := w.e.Store.PutAppointment(store.Appointment{Desk: w.desk("alpha")}); err == nil {
		t.Error("an appointment with no word of the user was recorded")
	}
}
