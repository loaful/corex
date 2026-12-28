package app

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// crowd is a Hub with an agent of each kind: the holder of alpha in block:a,
// one beside it in b, the holder of beta in c, and one of no project in d.
func crowd(t *testing.T) *projectEpics {
	t.Helper()
	w := newProjectEpics(t)
	w.term.windows["block:d"] = "window:4"
	w.term.tabs["window:4"] = "Window 0000000d"
	for _, x := range [][3]string{{"block:a", "s1", projectFolder(w.hub, "alpha")}, {"block:b", "s2", projectFolder(w.hub, "alpha")}, {"block:c", "s3", projectFolder(w.hub, "beta")}, {"block:d", "s4", w.hub}} {
		openAt(t, w.e, w.term, x[0], x[1], x[2])
	}
	return w
}

// repository makes w.dir a Git repository with a linked worktree, and returns
// that one.
func (w *projectEpics) repository(t *testing.T) (lane string) {
	t.Helper()
	gitIn(t, w.dir, "init", "-q")
	gitIn(t, w.dir, "-c", "user.name=t", "-c", "user.email=t@localhost", "commit", "-q", "--allow-empty", "-m", "x")
	lane = filepath.Join(physical(t, t.TempDir()), "lane")
	gitIn(t, w.dir, "worktree", "add", "-q", lane)
	if _, err := w.e.trustGate().Grant(t.Context(), w.dir, "explicit"); err != nil {
		t.Fatal(err)
	}
	return lane
}

// why is the reason err refuses with, "usage" for a wrong call, "" for none.
func why(err error) string {
	if errors.Is(err, ErrUsage) {
		return "usage"
	}
	if f, ok := fault.As(err); ok && f.Details["reason"] == nil {
		return string(f.Code)
	}
	if err != nil && reasonOf(err) == "" {
		return err.Error()
	}
	return reasonOf(err)
}

// Who may do what to a project's Epics: with a Coordinator only it and the
// user open, take, close, revive, and unlink them, and once the appointment
// ends every caller may do what it could before there was one.
func TestOnlyTheCoordinatorAndTheUserActOnAProjectsEpics(t *testing.T) {
	w := crowd(t)
	lane := w.repository(t)
	epic := w.open(t, w.at(t, "block:a"), EpicRequest{Name: "work"}).SessionID
	codex := Operator{Harness: core.Codex}
	callers := []string{"user", "holder", "standby", "other project", "no project", "codex"}
	blocks := map[string]string{"holder": "block:a", "standby": "block:b", "other project": "block:c", "no project": "block:d"}
	as := func(who string) Operator {
		switch who {
		case "user":
			return w.user()
		case "codex":
			return codex
		}
		return w.at(t, blocks[who])
	}
	open := func(r EpicRequest) func(string) error {
		return func(who string) error {
			r.Name, r.DryRun = "more", true
			_, err := w.try(t, as(who), r)
			return err
		}
	}
	inLane := func(who string) error {
		dir := w.dir
		defer func() { w.dir = dir }()
		w.dir = lane
		return open(EpicRequest{})(who)
	}
	take := func(r TakeRequest) func(string) error {
		return func(who string) error {
			r.Session, r.DryRun = epic, true
			block, ok := blocks[who]
			if !ok {
				return errNoSuchCall
			}
			_, err := asPane(w.e, block).TakeEpic(t.Context(), paneEnv(block), r)
			return err
		}
	}
	closing := func(who string) error {
		_, err := w.e.CloseEpicFor(t.Context(), as(who), CloseRequest{Session: epic, DryRun: true, Force: true})
		return err
	}
	revive := func(who string) error {
		if who == "codex" {
			return errNoSuchCall
		}
		e := asPane(w.e, blocks[who])
		if who == "user" {
			e = asAgent(w.e, fakePID) // a terminal: no agent and no harness above it
		}
		_, err := e.ReviveEpic(t.Context(), paneEnv(blocks[who]), ReviveRequest{Session: epic, DryRun: true})
		return err
	}
	unlink := func(who string) error {
		if blocks[who] == "" {
			return errNoSuchCall
		}
		_, _, err := w.e.PreviewLink(t.Context(), Location{Block: blocks[who]}, epic, false)
		return err
	}
	const none = "-" // no such call
	for _, row := range []struct {
		what               string
		do                 func(string) error
		appointed, without [6]string // by callers
	}{
		{"open", open(EpicRequest{}), [6]string{reasonProjectRepository, "", reasonOffProject, "", reasonProjectRepository, reasonProjectRepository}, [6]string{"", "", reasonOffProject, "", "", ""}},
		{"open in a linked worktree", inLane, [6]string{reasonProjectRepository, "", reasonOffProject, "", reasonProjectRepository, reasonProjectRepository}, [6]string{"", "", reasonOffProject, "", "", ""}},
		{"open --project alpha", open(EpicRequest{Project: "alpha"}), [6]string{"", "", reasonOffProject, reasonOtherProject, reasonCoordinated, reasonCoordinated}, [6]string{"", "", reasonOffProject, reasonOtherProject, "", ""}},
		{"open --no-project", open(EpicRequest{NoProject: true}), [6]string{"", "usage", reasonOffProject, "usage", "", ""}, [6]string{"", "usage", reasonOffProject, "usage", "", ""}},
		{"open --project --no-project", open(EpicRequest{Project: "alpha", NoProject: true}), [6]string{"usage", "usage", "usage", "usage", "usage", "usage"}, [6]string{"usage", "usage", "usage", "usage", "usage", "usage"}},
		{"take", take(TakeRequest{}), [6]string{none, "", reasonOffProject, reasonCoordinated, reasonCoordinated, none}, [6]string{none, "", reasonOffProject, reasonOwnerLive, reasonOwnerLive, none}},
		{"take --force", take(TakeRequest{Force: true}), [6]string{none, "", reasonOffProject, reasonCoordinated, reasonCoordinated, none}, [6]string{none, "", reasonOffProject, "", "", none}},
		{"take --asked", take(TakeRequest{Asked: "take it"}), [6]string{none, "", reasonOffProject, reasonCoordinated, reasonCoordinated, none}, [6]string{none, "", reasonOffProject, reasonOwnerLive, reasonOwnerLive, none}},
		{"take --force --asked", take(TakeRequest{Force: true, Asked: "take it"}), [6]string{none, "", reasonOffProject, reasonCoordinated, "", none}, [6]string{none, "", reasonOffProject, "", "", none}},
		{"close", closing, [6]string{"", "", reasonCoordinated, reasonCoordinated, reasonCoordinated, reasonCoordinated}, [6]string{}},
		{"revive", revive, [6]string{"", "", reasonCoordinated, reasonCoordinated, reasonCoordinated, none}, [6]string{"", "", "", "", "", none}},
		{"unlink", unlink, [6]string{none, "", reasonCoordinated, reasonCoordinated, reasonCoordinated, none}, [6]string{none, "", "", "", "", none}},
	} {
		check := func(when string, want [6]string) {
			for i, who := range callers {
				err := row.do(who)
				if errors.Is(err, errNoSuchCall) != (want[i] == none) || want[i] != none && why(err) != want[i] {
					t.Errorf("%s, %s by %s: %q (%v), want %q", when, row.what, who, why(err), err, want[i])
				}
			}
		}
		check("with nobody appointed", row.without)
		w.appoint(t, AppointRequest{Repos: []string{w.dir}})
		check("with a Coordinator", row.appointed)
		w.dismiss(t)
		check("after the end", row.without)
	}
}

var errNoSuchCall = errors.New("this caller has no such command")

// A project with no repository keeps its Epics to its Coordinator all the
// same, and claims no directory.
func TestAProjectWithNoRepositoryClaimsNone(t *testing.T) {
	w := crowd(t)
	w.appoint(t, AppointRequest{Repos: []string{NoRepository}})
	for _, op := range []Operator{w.user(), w.at(t, "block:d")} {
		if _, err := w.try(t, op, EpicRequest{Name: "free", DryRun: true}); err != nil {
			t.Errorf("an Epic of no project: %v", err)
		}
	}
	if _, err := w.try(t, w.at(t, "block:d"), EpicRequest{Name: "in", Project: "alpha", DryRun: true}); why(err) != reasonCoordinated {
		t.Errorf("an Epic for the project by another agent: %v", err)
	}
}

// The words that move an Epic out of the project move it for good, and the
// Coordinator hears of it with those words.
func TestTheUsersWordsTakeAnEpicOutOfTheProject(t *testing.T) {
	w := crowd(t)
	w.appoint(t, AppointRequest{Repos: []string{NoRepository}})
	epic := w.open(t, w.at(t, "block:a"), EpicRequest{Name: "work"}).SessionID
	me, _, err := w.e.agentAt("block:d")
	if err != nil {
		t.Fatal(err)
	}
	res, err := asPane(w.e, "block:d").TakeEpic(t.Context(), paneEnv("block:d"), TakeRequest{Session: epic, Force: true, Asked: "you do it"})
	if err != nil || !res.Changed || res.LastProject != "alpha" || res.Told == nil || !*res.Told {
		t.Fatalf("take: %+v %v", res, err)
	}
	if o := w.owner(t, epic); o.Handle != me.Handle || !o.Project.IsZero() {
		t.Errorf("its owner is %+v, want %s", o, me.Handle)
	}
	if _, err := w.e.CloseEpicFor(t.Context(), w.at(t, "block:d"), CloseRequest{Session: epic, DryRun: true, Force: true}); err != nil {
		t.Errorf("its new owner may not close it: %v", err)
	}
}

// appointsMeanwhile is a terminal under which the user appoints a Coordinator
// once the open's first checks are through.
type appointsMeanwhile struct {
	Terminal
	appoint func()
}

func (a *appointsMeanwhile) ListSessions(ctx context.Context) ([]string, error) {
	if a.appoint != nil {
		a.appoint()
		a.appoint = nil
	}
	return a.Terminal.ListSessions(ctx)
}

// An appointment that lands while an Epic is being opened stops it: the rule is
// read again under the lock, before Rex is asked for a session.
func TestAnAppointmentStopsAnOpenUnderWay(t *testing.T) {
	w := crowd(t)
	before := w.sessions()
	e := w.e
	e.Rex = &appointsMeanwhile{Terminal: w.e.Rex, appoint: func() { w.appoint(t, AppointRequest{Repos: []string{w.dir}}) }}
	res, err := e.OpenEpicFor(t.Context(), w.at(t, "block:d"), EpicRequest{Name: "late", Dir: w.dir, Asked: "do it"})
	if why(err) != reasonProjectRepository || res.SessionID != "" || w.sessions() != before {
		t.Errorf("%+v %v; want no session and %s", res, err, reasonProjectRepository)
	}
	// The lock is free again.
	w.dismiss(t)
}

// An appointment that lands while an Epic is being closed stops it: the close
// is planned before any lock, and the rule is read under the lock it commits
// under.
func TestAnAppointmentStopsACloseUnderWay(t *testing.T) {
	w := crowd(t)
	op := w.at(t, "block:d")
	epic := w.open(t, op, EpicRequest{Name: "for alpha", Project: "alpha"}).SessionID
	unlock, err := w.e.Store.LockEpicLifecycle(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	closed := make(chan error, 1)
	go func() {
		_, err := w.e.CloseEpicFor(t.Context(), op, CloseRequest{Session: epic, Asked: "close it", Force: true})
		closed <- err
	}()
	select { // it waits for the lock by now, or reads the appointment later still
	case err := <-closed:
		t.Fatalf("closed with the lock held: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	err = w.e.Store.PutAppointment(store.Appointment{Project: w.project("alpha"), Began: store.AppointmentWord{At: w.e.Now().UTC(), By: core.UserHandle, Asked: "give alpha a coordinator"}})
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	if err := <-closed; why(err) != reasonCoordinated {
		t.Errorf("the close: %v; want %s", err, reasonCoordinated)
	}
	if err := w.e.refuseClosed(epic); err != nil {
		t.Errorf("the Epic did not stay open: %v", err)
	}
}

// An op id that did its work before the appointment still answers its retry.
func TestARetryPassesTheAppointment(t *testing.T) {
	w := crowd(t)
	op := w.at(t, "block:d")
	first := w.open(t, op, EpicRequest{Name: "early", OpID: "op-early"})
	done := w.open(t, op, EpicRequest{Name: "for alpha", Project: "alpha", OpID: "op-alpha"})
	shut := CloseRequest{Session: done.SessionID, Asked: "close it", Force: true, OpID: "op-shut"}
	if _, err := w.e.CloseEpicFor(t.Context(), op, shut); err != nil {
		t.Fatal(err)
	}
	w.appoint(t, AppointRequest{Repos: []string{w.dir}})
	if again := w.open(t, op, EpicRequest{Name: "early", OpID: "op-early"}); !again.Replayed || again.SessionID != first.SessionID {
		t.Errorf("the open's retry: %+v", again)
	}
	if again, err := w.e.CloseEpicFor(t.Context(), op, shut); err != nil || !again.Replayed {
		t.Errorf("the close's retry: %+v %v", again, err)
	}
	if _, err := w.try(t, op, EpicRequest{Name: "new", OpID: "op-new"}); why(err) != reasonProjectRepository {
		t.Errorf("a new op id: %v", err)
	}
}

// Whoever opens an Epic hears which others of the Hub have open in the same
// repository, from whichever worktree each was opened.
func TestAnOpenNamesTheEpicsBesideIt(t *testing.T) {
	w := crowd(t)
	lane := w.repository(t)
	repo, elsewhere := w.dir, physical(t, t.TempDir())
	trustAgy(t, w.e, repo, elsewhere)
	theirs := w.open(t, w.at(t, "block:d"), EpicRequest{Name: "theirs"})
	w.dir = elsewhere
	w.open(t, w.at(t, "block:d"), EpicRequest{Name: "elsewhere"})
	w.dir = lane
	of, _, _ := w.e.agentAt("block:d")
	for _, dry := range []bool{true, false} {
		res, err := w.try(t, w.at(t, "block:c"), EpicRequest{Name: "mine", DryRun: dry})
		if len(res.AlsoOpen) != 1 || res.AlsoOpen[0].SessionID != theirs.SessionID || res.AlsoOpen[0].Owner != of.Handle || res.AlsoOpen[0].OpenedAt.IsZero() {
			t.Errorf("dry run %v: %+v (%v); want %s of %s", dry, res.AlsoOpen, err, theirs.SessionID, of.Handle)
		}
	}
	w.dir = repo
	res, _ := w.try(t, w.at(t, "block:c"), EpicRequest{Name: "mine too", DryRun: true})
	if len(res.AlsoOpen) != 1 {
		t.Errorf("an agent's own Epic is named to it: %+v", res.AlsoOpen)
	}
}
