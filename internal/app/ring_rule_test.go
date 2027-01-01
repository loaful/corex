package app

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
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
// once one comes. When that agent is gone too, the report waits in the Hub's
// inbox, shown nothing on the desktop: the human queue's delivery slot picks
// who is told.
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
	// in the inbox, shown nothing.
	leaveProject(t, w.e, "block:c")
	shown := len(*w.shown)
	w.report(t, epic, "PR #4\n")
	sweep(t, w.e, w.key(), 2)
	if got := *w.shown; len(got) != shown {
		t.Errorf("with nobody there the desktop showed %q; want nothing", got)
	}
	if waits, err := w.e.Store.HubWaits(w.key()); err != nil || !slices.Contains(waits, lastHandBack(t, w.e, w.hub, epic.SessionID)) {
		t.Errorf("waiting %v %v, want the last report", waits, err)
	}
}

// A report of a project whose Coordinator holds it rings that Coordinator, and
// not the agent that opened the Epic: the opener is no fallback while somebody
// looks after the project.
func TestAReportOfACoordinatedProjectRingsItsCoordinator(t *testing.T) {
	w := newKeptProjects(t)
	opener, _ := openAt(t, w.e, w.term, "block:c", "s0", w.hub)
	epic := w.open(t, w.at(t, "block:c"), EpicRequest{Name: "login", Project: "alpha"})
	openAt(t, w.e, w.term, "block:a", "s1", projectFolder(w.hub, "alpha"))
	w.appoint(t, AppointRequest{Repos: []string{NoRepository}})
	coord := w.holder(t, "alpha")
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

// An open retried under its own op id changes nothing it took, and an Epic of a
// project opened before its opener was written beside the project still rings
// that opener, whom the link that put it in the Hub names.
func TestAnOpensRetryKeepsATakeAndAnOldRecordFindsItsOpener(t *testing.T) {
	w := newProjectEpics(t)
	opener, _ := openAt(t, w.e, w.term, "block:c", "s0", w.hub)
	epic := w.open(t, w.at(t, "block:c"), EpicRequest{Name: "for alpha", Project: "alpha", OpID: "open-1"})
	if _, err := takeAs(t, w.e, opener.Handle, TakeRequest{Session: epic.SessionID}); err != nil {
		t.Fatalf("hub take: %v", err)
	}
	if o := w.owner(t, epic.SessionID); !o.is(epicOwner{Handle: opener.Handle}) || !o.Project.IsZero() {
		t.Fatalf("after the take: %+v", o)
	}
	if _, err := w.try(t, w.at(t, "block:c"), EpicRequest{Name: "for alpha", Project: "alpha", OpID: "open-1"}); err != nil {
		t.Fatalf("the retry of the open: %v", err)
	}
	if o := w.owner(t, epic.SessionID); !o.is(epicOwner{Handle: opener.Handle}) || !o.Project.IsZero() {
		t.Errorf("the retry of the open gave the Epic back to %+v", o)
	}

	// A record written before the opener was written beside the project names the
	// project alone; the link names the opener.
	lc, ok, err := w.e.Store.EpicLifecycle(epic.SessionID)
	if err != nil || !ok {
		t.Fatalf("the lifecycle: %v %v", ok, err)
	}
	lc.Project, lc.PersonalHandle, lc.PersonalSessionID, lc.OwnedAt, lc.Taken = "alpha", "", "", time.Time{}, nil
	if err := w.e.Store.PutEpicLifecycle(lc); err != nil {
		t.Fatal(err)
	}
	w.report(t, epic, "PR #10\n")
	ringOf(t, w.e, opener.Handle, lastHandBack(t, w.e, w.hub, epic.SessionID))
}

// A retry of a reply sent before the task's Epic closed replays it, with the
// form it took then, and a kind belongs to a reply to a task alone.
func TestARetriedReplyKeepsItsFormAndAKindIsForATask(t *testing.T) {
	w, coord, asker := taskWorld(t)
	seq := w.task(t, asker, "fix the login")
	epic := w.open(t, coord, EpicRequest{Name: "login", For: TaskRef{Seq: seq}})
	said, err := w.answer(coord, seq, "on it", "op-r")
	if err != nil || !said.OnTheWay || said.Reply != store.ReplyProgress {
		t.Fatalf("the reply: %+v %v", said, err)
	}
	w.report(t, epic, "PR #7")
	w.close(t, coord, epic.SessionID)
	again, err := w.answer(coord, seq, "on it", "op-r")
	if err != nil || !again.Replayed || again.Seq != said.Seq || !again.OnTheWay || again.Reply != store.ReplyProgress {
		t.Errorf("the retry after the Epic closed: %+v %v", again, err)
	}

	// An Epic's entry takes no kind: a kind names a reply to a task.
	handBack := lastHandBack(t, w.e, w.hub, epic.SessionID)
	if _, err := w.e.SendToLeadFor(t.Context(), coord, HubSendRequest{ReplyTo: handBack, Body: "x", Kind: store.ReplyProgress}); func() bool { c, r := faultReason(err); return c != fault.FailedPrecondition || r != reasonNoTask }() {
		t.Errorf("a kind on a reply to a hand-back: %v", err)
	}
}

// A project whose opening was refused for one report tries again for the next,
// while the agent that opened the Epic is live: the report does not settle on
// the opener while a Coordinator may still come.
func TestARefusedOpeningIsTriedAgainForTheNextReport(t *testing.T) {
	w := newKeptProjects(t)
	opener, _ := openAt(t, w.e, w.term, "block:c", "s0", w.hub)
	epic := w.open(t, w.at(t, "block:c"), EpicRequest{Name: "for alpha", Project: "alpha"})
	openAt(t, w.e, w.term, "block:a", "s1", projectFolder(w.hub, "alpha"))
	w.appoint(t, AppointRequest{Repos: []string{NoRepository}})
	leaveProject(t, w.e, w.holder(t, "alpha").BlockID)
	w.procs.Wait()
	all, err := w.e.Store.HubInbox(w.hub)
	if err != nil {
		t.Fatal(err)
	}
	next := int64(1)
	if len(all) > 0 {
		next = all[len(all)-1].Seq + 1
	}
	if _, err := w.e.Store.UpdateProjectOpening(t.Context(), w.project("alpha"), func(o *store.ProjectOpening) bool {
		o.State, o.Reason, o.Detail, o.Refused = store.OpeningRefused, "untrusted_folder", "the folder is not trusted", next
		return true
	}); err != nil {
		t.Fatal(err)
	}
	w.report(t, epic, "PR #1\n")
	w.procs.Wait()
	ringOf(t, w.e, opener.Handle, lastHandBack(t, w.e, w.hub, epic.SessionID))
	before := len(w.launches())
	w.report(t, epic, "PR #2\n")
	w.procs.Wait()
	if got := len(w.launches()); got != before+1 {
		t.Errorf("the next report opened %d Coordinators, want one", got-before)
	}
	coord := w.holder(t, "alpha")
	if coord.Handle == "" {
		t.Fatalf("no Coordinator holds the project after the retry")
	}
	ringOf(t, w.e, coord.Handle, lastHandBack(t, w.e, w.hub, epic.SessionID))
}

// An Epic of a project opened before its opener was written beside the project
// rings the opener the session policy names when it was opened with no op id,
// and an older record of a take for the project names the taker, not the opener.
func TestAnOldProjectsEpicFindsTheAgentItsRecordNames(t *testing.T) {
	w := newProjectEpics(t)
	opener, _ := openAt(t, w.e, w.term, "block:c", "s0", w.hub)
	epic := w.open(t, w.at(t, "block:c"), EpicRequest{Name: "loose", Project: "alpha"})
	lc, ok, err := w.e.Store.EpicLifecycle(epic.SessionID)
	if err != nil || !ok {
		t.Fatalf("the lifecycle: %v %v", ok, err)
	}
	lc.Project, lc.PersonalHandle = "alpha", ""
	if err := w.e.Store.PutEpicLifecycle(lc); err != nil {
		t.Fatal(err)
	}
	w.report(t, epic, "PR #1\n")
	ringOf(t, w.e, opener.Handle, lastHandBack(t, w.e, w.hub, epic.SessionID))

	// A take for the project, as an older corex wrote it: no handle beside the
	// project, the session it was taken in, and when.
	epic2 := w.open(t, w.at(t, "block:c"), EpicRequest{Name: "taken", Project: "alpha", OpID: "open-2"})
	holder, _ := openAt(t, w.e, w.term, "block:a", "s1", projectFolder(w.hub, "alpha"))
	if _, err := takeAs(t, w.e, holder.Handle, TakeRequest{Session: epic2.SessionID}); err != nil {
		t.Fatalf("hub take: %v", err)
	}
	lc, _, err = w.e.Store.EpicLifecycle(epic2.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	lc.PersonalHandle, lc.PersonalSessionID, lc.OwnedAt = "", holder.SessionID, w.e.Now().UTC()
	if err := w.e.Store.PutEpicLifecycle(lc); err != nil {
		t.Fatal(err)
	}
	if o := w.owner(t, epic2.SessionID); o.Handle != holder.Handle {
		t.Errorf("the old record of a take names %q, want the taker %q, not the opener %q", o.Handle, holder.Handle, opener.Handle)
	}
}

// A reply sent under an op id replays for the same words and the same kind, and
// a kind it was not sent with is another request.
func TestAnAskedReplyKindIsPartOfTheRequest(t *testing.T) {
	w, coord, asker := taskWorld(t)
	seq := w.task(t, asker, "fix the login")
	w.open(t, coord, EpicRequest{Name: "login", For: TaskRef{Seq: seq}})
	said := func(kind string) (HubSendResult, error) {
		return w.e.SendToLeadFor(t.Context(), coord, HubSendRequest{ReplyTo: seq, Body: "on it", Kind: kind, OpID: "op-k"})
	}
	if _, err := said(store.ReplyProgress); err != nil {
		t.Fatal(err)
	}
	again, err := said(store.ReplyProgress)
	if err != nil || !again.Replayed {
		t.Errorf("the same kind again: %+v %v", again, err)
	}
	other, err := said(store.ReplyCannot)
	if code, reason := faultReason(err); code != fault.Conflict || reason != "op_id_reused" {
		t.Errorf("another kind under the same op id: %+v %v", other, err)
	}
}

// A report kept before the appointment is the opener's to hear once the holder
// that heard it leaves it unread: no Coordinator is opened for it, and it is not
// lost.
func TestAReportKeptBeforeTheAppointmentIsTheOpenersWhenTheHolderLeaves(t *testing.T) {
	w := newKeptProjects(t)
	opener, _ := openAt(t, w.e, w.term, "block:c", "s0", w.hub)
	epic := w.open(t, w.at(t, "block:c"), EpicRequest{Name: "for alpha", Project: "alpha"})
	openAt(t, w.e, w.term, "block:a", "s1", projectFolder(w.hub, "alpha"))
	w.report(t, epic, "PR #1\n")
	seq := lastHandBack(t, w.e, w.hub, epic.SessionID)
	ringOf(t, w.e, w.holder(t, "alpha").Handle, seq)
	w.appoint(t, AppointRequest{Repos: []string{NoRepository}})
	leaveProject(t, w.e, w.holder(t, "alpha").BlockID)
	w.procs.Wait()
	if err := w.e.HubSweep(t.Context(), w.key()); err != nil {
		t.Fatal(err)
	}
	w.procs.Wait()
	if got := len(w.launches()); got != 0 {
		t.Errorf("a report kept before the appointment opened %d Coordinators", got)
	}
	ringOf(t, w.e, opener.Handle, seq)
}

// Closing an Epic that a task names keeps the clock stopped: the take it counted
// is not undone when the Epic closes.
func TestAClosedEpicTheTaskNamedKeepsTheClockStopped(t *testing.T) {
	w, coord, asker := taskWorld(t)
	now := clockWorld(t, w)
	epic := w.open(t, coord, EpicRequest{Name: "login", For: TaskRef{None: true}})
	seq := w.task(t, asker, "take over "+epic.SessionID+" please")
	*now = (*now).Add(time.Second)
	if _, err := takeAs(t, w.e, coord.Agent.Handle, TakeRequest{Session: epic.SessionID}); err != nil {
		t.Fatalf("hub take: %v", err)
	}
	tick(t, w, now, 11*time.Minute)
	if _, words := w.words(t, seq); len(words) != 0 {
		t.Fatalf("the task was told late while the Epic it names was open: %d", len(words))
	}
	w.report(t, epic, "PR #1\n")
	if _, err := w.e.CloseEpicFor(t.Context(), coord, CloseRequest{Session: epic.SessionID, Asked: "close it", Force: true}); err != nil {
		t.Fatal(err)
	}
	tick(t, w, now, time.Minute)
	if _, words := w.words(t, seq); len(words) != 0 {
		t.Errorf("closing the Epic the task named revived the clock: %d words", len(words))
	}
}

// A Rex session holds several personal agents: an old record of a take names the
// taker of the Epic's project, not the first agent of that session.
func TestAnOldTakeNamesTheTakerOfTheProjectsAgents(t *testing.T) {
	w := newProjectEpics(t)
	beta, _ := openAt(t, w.e, w.term, "block:b", "s2", projectFolder(w.hub, "beta"))
	alpha, _ := openAt(t, w.e, w.term, "block:a", "s1", projectFolder(w.hub, "alpha"))
	opener, _ := openAt(t, w.e, w.term, "block:c", "s0", w.hub)
	if beta.Handle > alpha.Handle {
		t.Fatalf("%s sorts before %s, so the wrong agent would be found first", beta.Handle, alpha.Handle)
	}
	for h, project := range map[core.Handle]core.Project{beta.Handle: w.project("beta"), alpha.Handle: w.project("alpha")} {
		s := seedOf(recordOf(t, w.e, h))
		s.SessionID = "session:shared"
		if err := putSeed(w.e.Store, s); err != nil {
			t.Fatal(err)
		}
		// putSeed writes what a seed holds, and a seed carries no project back.
		id, ok, err := w.e.Store.IdentityOf(h)
		if err != nil || !ok {
			t.Fatalf("the identity of %s: %v %v", h, ok, err)
		}
		id.Project = project
		if err := w.e.Store.PutIdentity(id); err != nil {
			t.Fatal(err)
		}
	}
	epic := w.open(t, w.at(t, "block:c"), EpicRequest{Name: "taken", Project: "alpha", OpID: "open-3"})
	lc, _, err := w.e.Store.EpicLifecycle(epic.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	lc.PersonalHandle, lc.PersonalSessionID, lc.OwnedAt = "", "session:shared", w.e.Now().UTC()
	if err := w.e.Store.PutEpicLifecycle(lc); err != nil {
		t.Fatal(err)
	}
	if o := w.owner(t, epic.SessionID); o.Handle != alpha.Handle {
		t.Errorf("the old take names %q, want %q (of the project), not %q (of the session)", o.Handle, alpha.Handle, beta.Handle)
	}
	_ = opener
}

// An explicit reply kind under an op id is refused when the kept reply of that op
// id is of another kind, under the lifecycle lock that appends it too.
func TestAReplyKindIsCheckedUnderTheAppendLock(t *testing.T) {
	w, coord, asker := taskWorld(t)
	seq := w.task(t, asker, "fix the login")
	w.open(t, coord, EpicRequest{Name: "login", For: TaskRef{Seq: seq}})
	if _, err := w.e.SendToLeadFor(t.Context(), coord, HubSendRequest{ReplyTo: seq, Body: "on it", Kind: store.ReplyProgress, OpID: "op-lock"}); err != nil {
		t.Fatal(err)
	}
	all, err := w.e.Store.HubInbox(w.hub)
	if err != nil {
		t.Fatal(err)
	}
	var kept store.HubInboxEntry
	for _, x := range all {
		if x.InReplyTo == seq && x.Reply == store.ReplyProgress {
			kept = x
		}
	}
	if kept.Seq == 0 {
		t.Fatal("the reply was not kept")
	}
	x := kept
	x.Reply, x.OnTheWay = store.ReplyCannot, false
	if _, _, err := w.e.lockedAppendAnswer(t.Context(), w.hub, x, "op-lock", store.ReplyCannot); func() bool {
		c, r := faultReason(err)
		return c != fault.Conflict || r != "op_id_reused"
	}() {
		t.Errorf("another kind under the append lock: %v", err)
	}
}

// A task keeps its clock stopped when the Epic it names is taken out of the
// project by the user's word ("--force --asked"); another task's clock runs.
func TestATaskKeepsItsClockWhenItsNamedEpicIsTakenOutOfTheProject(t *testing.T) {
	w, coord, asker := taskWorld(t)
	now := clockWorld(t, w)
	epic := w.open(t, coord, EpicRequest{Name: "login", For: TaskRef{None: true}})
	named := w.task(t, asker, "take over "+epic.SessionID+" please")
	other := w.task(t, asker, "something else entirely")
	*now = (*now).Add(time.Second)
	if _, err := takeAs(t, w.e, asker.Agent.Handle, TakeRequest{Session: epic.SessionID, Force: true, Asked: "you take it"}); err != nil {
		t.Fatalf("hub take --force: %v", err)
	}
	if o := w.owner(t, epic.SessionID); !o.Project.IsZero() {
		t.Fatalf("the Epic is still the project's: %+v", o)
	}
	tick(t, w, now, 11*time.Minute)
	if _, words := w.words(t, named); len(words) != 0 {
		t.Errorf("the task naming the Epic was told late: %d", len(words))
	}
	if _, words := w.words(t, other); len(words) != 1 {
		t.Errorf("the task not naming it was told %d times, want once late", len(words))
	}
}

// A task of the project a personal Epic is taken into stops its clock too: the
// take names the project it came to with its time.
func TestATaskOfTheProjectAPersonalEpicIsTakenIntoStopsItsClock(t *testing.T) {
	w, coord, asker := taskWorld(t)
	now := clockWorld(t, w)
	epic := w.open(t, asker, EpicRequest{Name: "mine"})
	named := w.task(t, asker, "take over "+epic.SessionID+" please")
	other := w.task(t, asker, "something else entirely")
	*now = (*now).Add(time.Second)
	if _, err := takeAs(t, w.e, coord.Agent.Handle, TakeRequest{Session: epic.SessionID, Force: true, Asked: "make it alpha's"}); err != nil {
		t.Fatalf("hub take --force: %v", err)
	}
	if o := w.owner(t, epic.SessionID); o.Project.Name != "alpha" {
		t.Fatalf("the Epic is not alpha's: %+v", o)
	}
	tick(t, w, now, 11*time.Minute)
	if _, words := w.words(t, named); len(words) != 0 {
		t.Errorf("the task naming the Epic taken into the project was told late: %d", len(words))
	}
	if _, words := w.words(t, other); len(words) != 1 {
		t.Errorf("the task not naming it was told %d times, want once late", len(words))
	}
}
