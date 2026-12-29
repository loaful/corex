package app

import (
	"slices"
	"strings"
	"testing"

	"github.com/loaful/corex/internal/store"
)

// lastHandBack is the seq of session's latest hand-back in the Hub's inbox.
func lastHandBack(t *testing.T, e Env, hub, session string) int64 {
	t.Helper()
	all, err := e.Store.HubInbox(hub)
	if err != nil {
		t.Fatal(err)
	}
	var seq int64
	for _, x := range all {
		if x.Epic == session && x.Kind == store.InboxHandBack {
			seq = x.Seq
		}
	}
	if seq == 0 {
		t.Fatalf("%s has no hand-back in the inbox of %s", session, hub)
	}
	return seq
}

// A report of an Epic opened for a project nobody holds and that has no
// Coordinator rings the live personal agent that opened it, and its next holder
// once one comes. When that agent is gone, the report waits for the desktop.
func TestAReportOfAnUnheldProjectRingsItsOpener(t *testing.T) {
	w := newProjectEpics(t)
	opener, _ := openAt(t, w.e, w.term, "block:c", "s0", w.hub)
	epic := w.open(t, w.at(t, "block:c"), EpicRequest{Name: "for alpha", Project: "alpha"})
	w.report(t, epic, "PR #1\n")
	seq := lastHandBack(t, w.e, w.hub, epic.SessionID)
	ringOf(t, w.e, opener.Handle, seq)

	// A holder comes: the reports go there from then on.
	holder, _ := openAt(t, w.e, w.term, "block:a", "s1", projectFolder(w.hub, "alpha"))
	w.report(t, epic, "PR #2\n")
	ringOf(t, w.e, holder.Handle, lastHandBack(t, w.e, w.hub, epic.SessionID))
	if got := hubRings(t, w.e, opener.Handle); got != 1 {
		t.Errorf("the opener was rung %d times, want once, for the report before the holder came", got)
	}

	// The holder leaves: the opener hears the next report again.
	leaveProject(t, w.e, "block:a")
	w.report(t, epic, "PR #3\n")
	ringOf(t, w.e, opener.Handle, lastHandBack(t, w.e, w.hub, epic.SessionID))

	// The opener is gone too, and nobody holds the project: the report waits
	// on the user's desktop.
	leaveProject(t, w.e, "block:c")
	shown := len(*w.shown)
	w.report(t, epic, "PR #4\n")
	if got := *w.shown; len(got) != shown+1 || !strings.Contains(got[len(got)-1], "Nobody holds the project alpha") {
		t.Errorf("with nobody there the desktop showed %q", got)
	}
}

// A report of a project whose Coordinator holds it rings that Coordinator, and
// nobody else: the agent that opened the Epic is no fallback while somebody
// looks after the project.
func TestAReportOfACoordinatedProjectRingsItsCoordinator(t *testing.T) {
	w := newKeptProjects(t)
	opener, _ := openAt(t, w.e, w.term, "block:c", "s0", w.hub)
	openAt(t, w.e, w.term, "block:a", "s1", projectFolder(w.hub, "alpha"))
	w.appoint(t, AppointRequest{Repos: []string{NoRepository}})
	coord := w.holder(t, "alpha")
	epic := w.open(t, w.at(t, "block:a"), EpicRequest{Name: "login", Project: "alpha"})
	w.report(t, epic, "PR #9\n")
	ringOf(t, w.e, coord.Handle, lastHandBack(t, w.e, w.hub, epic.SessionID))
	if got := hubRings(t, w.e, opener.Handle); got != 0 {
		t.Errorf("the agent that opened the Epic was rung %d times while the Coordinator holds the project", got)
	}
	if _, notice := startHook(t, w.e, w.term, "block:a", "s1"); !strings.Contains(notice, "A task's sender hears the result, a question, or that it cannot be done, and not your word on the way.") {
		t.Errorf("the Coordinator's start notice does not state who is rung:\n%s", notice)
	}
}

// A project whose appointed Coordinator could not be opened while nobody holds
// it counts as having none: its Epic's report rings the agent that opened the
// Epic, so that nothing is lost.
func TestAReportOfAPausedProjectsCoordinatorRingsItsOpener(t *testing.T) {
	w := newProjectEpics(t)
	opener, _ := openAt(t, w.e, w.term, "block:c", "s0", w.hub)
	epic := w.open(t, w.at(t, "block:c"), EpicRequest{Name: "for alpha", Project: "alpha"})
	openAt(t, w.e, w.term, "block:a", "s1", projectFolder(w.hub, "alpha"))
	if res := w.appoint(t, AppointRequest{Repos: []string{NoRepository}}); res.Coordinator.Status != CoordinatorHere {
		t.Fatalf("the holder is the Coordinator: %+v", res.Coordinator)
	}
	leaveProject(t, w.e, "block:a")
	if _, err := w.e.Store.UpdateProjectOpening(t.Context(), w.project("alpha"), func(o *store.ProjectOpening) bool {
		o.State, o.Reason, o.Detail = store.OpeningPaused, reasonStartFailed, "the agent did not start"
		return true
	}); err != nil {
		t.Fatal(err)
	}
	w.report(t, epic, "PR #9\n")
	ringOf(t, w.e, opener.Handle, lastHandBack(t, w.e, w.hub, epic.SessionID))
}

// A Coordinator's word on the way is kept and can be read, and rings nobody
// while the project it was sent to has a Coordinator. The sender is rung by the
// result the Epic's close leaves.
func TestAWordOnTheWayRingsNobodyWhileACoordinatorLooksAfter(t *testing.T) {
	w, coord, asker := taskWorld(t)
	seq := w.task(t, asker, "fix the login")
	epic := w.open(t, coord, EpicRequest{Name: "login", For: TaskRef{Seq: seq}})
	said, err := w.answer(coord, seq, "on it", "")
	if err != nil || !said.OnTheWay {
		t.Fatalf("the word on the way: %+v %v", said, err)
	}
	if got := hubRings(t, w.e, asker.Agent.Handle); got != 0 {
		t.Errorf("a word on the way rang the sender %d times while the Coordinator holds the project", got)
	}
	x, ok, err := w.e.Store.HubInboxBySeq(w.hub, said.Seq)
	if err != nil || !ok || x.Body != "on it" || !x.OnTheWay {
		t.Errorf("the word is kept and readable: %+v %v %v", x, ok, err)
	}

	w.report(t, epic, "PR #7 is ready")
	w.close(t, coord, epic.SessionID)
	answer, _ := w.words(t, seq)
	if len(answer) == 0 {
		t.Fatal("the close left no result")
	}
	ringOf(t, w.e, asker.Agent.Handle, answer[0].Seq)
}

// Without a Coordinator, and while its Epic goes on, the sender is rung for the
// word on the way: nothing is lost when nobody looks after the project.
func TestAWordOnTheWayRingsTheSenderWithoutACoordinator(t *testing.T) {
	w, coord, asker := taskWorld(t)
	seq := w.task(t, asker, "fix the login")
	w.open(t, coord, EpicRequest{Name: "login", For: TaskRef{Seq: seq}})
	w.dismiss(t)
	said, err := w.answer(coord, seq, "still on it", "")
	if err != nil || !said.OnTheWay {
		t.Fatalf("the word on the way: %+v %v", said, err)
	}
	ringOf(t, w.e, asker.Agent.Handle, said.Seq)
}

// replyKind is hub reply to the task seq with a kind.
func (w *keptProjects) replyKind(t *testing.T, op Operator, seq int64, body, kind string) (HubSendResult, error) {
	t.Helper()
	return w.e.SendToLeadFor(t.Context(), op, HubSendRequest{ReplyTo: seq, Body: body, Kind: kind})
}

// What a reply asks of a task's sender decides whether it rings: a question
// rings it and leaves the task open, a word that it cannot be done rings it and
// settles the task, and an answer settles it and rings it. A word on the way
// asks nothing, and the sender is not rung while a Coordinator holds the
// project.
func TestWhatAReplyAsksOfItsSenderDecidesWhoIsRung(t *testing.T) {
	w, coord, asker := taskWorld(t)
	seq := w.task(t, asker, "fix the login")
	w.open(t, coord, EpicRequest{Name: "login", For: TaskRef{Seq: seq}})

	q, err := w.replyKind(t, coord, seq, "which host?", store.ReplyQuestion)
	if err != nil || !q.OnTheWay || q.Reply != store.ReplyQuestion {
		t.Fatalf("a question: %+v %v", q, err)
	}
	ringOf(t, w.e, asker.Agent.Handle, q.Seq)
	if got := w.unanswered(t, "alpha"); !slices.Equal(got, []int64{seq}) {
		t.Errorf("a question left the task open? unanswered: %v", got)
	}
	// A settled answer while the Epic runs settles the task and rings the sender.
	a, err := w.replyKind(t, coord, seq, "done by hand", "answer")
	if err != nil || a.OnTheWay || a.Reply != "" {
		t.Fatalf("an answer: %+v %v", a, err)
	}
	if got := w.unanswered(t, "alpha"); len(got) != 0 {
		t.Errorf("an answer settled the task? unanswered: %v", got)
	}

	w2, coord2, asker2 := taskWorld(t)
	seq2 := w2.task(t, asker2, "fix the logout")
	w2.open(t, coord2, EpicRequest{Name: "logout", For: TaskRef{Seq: seq2}})
	c, err := w2.replyKind(t, coord2, seq2, "there is no logout", store.ReplyCannot)
	if err != nil || c.OnTheWay || c.Reply != store.ReplyCannot {
		t.Fatalf("cannot be done: %+v %v", c, err)
	}
	ringOf(t, w2.e, asker2.Agent.Handle, c.Seq)
	if got := w2.unanswered(t, "alpha"); len(got) != 0 {
		t.Errorf("a task that cannot be done stays unanswered: %v", got)
	}

	// A progress word to a task with no Epic stays open, and is quiet while the
	// Coordinator holds the project.
	noted := w2.task(t, asker2, "note the release")
	p, err := w2.replyKind(t, coord2, noted, "noted", store.ReplyProgress)
	if err != nil || !p.OnTheWay || p.Reply != store.ReplyProgress {
		t.Fatalf("a word on the way: %+v %v", p, err)
	}
	if got := w2.unanswered(t, "alpha"); !slices.Equal(got, []int64{noted}) {
		t.Errorf("a word on the way settled the task? unanswered: %v", got)
	}
	if got := hubRings(t, w2.e, asker2.Agent.Handle); got != 1 {
		t.Errorf("the sender was rung %d times, want once, for the cannot alone", got)
	}
}

// A kind only names what a reply to a task asks: a reply to an answer takes
// none, and is refused before anything is kept.
func TestAReplyKindBelongsToATask(t *testing.T) {
	w, coord, asker := taskWorld(t)
	seq := w.task(t, asker, "which port?")
	first, err := w.answer(coord, seq, "8080", "one")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.replyKind(t, coord, first.Seq, "thanks", store.ReplyQuestion); reasonOf(err) != reasonNoTask {
		t.Errorf("a kind on a reply to an answer: %v", err)
	}
	if _, err := w.replyKind(t, coord, seq, "8080", "maybe"); err == nil {
		t.Error("a word that is no kind was taken")
	}
}
