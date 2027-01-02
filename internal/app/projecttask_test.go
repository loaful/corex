package app

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// taskWorld is keptProjects with alpha appointed and held in block:a, and a
// personal agent of no project in block:b that sends the tasks.
func taskWorld(t *testing.T) (w *keptProjects, coord, asker Operator) {
	t.Helper()
	w = newKeptProjects(t)
	openAt(t, w.e, w.term, "block:b", "s2", w.hub)
	openAt(t, w.e, w.term, "block:a", "s1", projectFolder(w.hub, "alpha"))
	w.appoint(t, AppointRequest{Repos: []string{NoRepository}})
	return w, w.at(t, "block:a"), w.at(t, "block:b")
}

func (w *keptProjects) task(t *testing.T, from Operator, body string) int64 {
	t.Helper()
	return w.send(t, from, ProjectSendRequest{Project: "alpha", Body: body}).Seq
}

func (w *keptProjects) close(t *testing.T, op Operator, session string) {
	t.Helper()
	if _, err := w.e.CloseEpicFor(t.Context(), op, CloseRequest{Session: session, Asked: "close it", Force: true}); err != nil {
		t.Fatal(err)
	}
	w.procs.Wait()
}

// words are the entries on the task seq: what settled it, and what did not.
func (w *keptProjects) words(t *testing.T, seq int64) (answers, onTheWay []store.HubInboxEntry) {
	t.Helper()
	all, err := w.e.Store.HubInbox(w.hub)
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range all {
		switch {
		case x.InReplyTo != seq:
		case x.OnTheWay:
			onTheWay = append(onTheWay, x)
		default:
			answers = append(answers, x)
		}
	}
	return answers, onTheWay
}

func (w *keptProjects) take(t *testing.T, block string, r TaskTakeRequest) (TaskTake, error) {
	t.Helper()
	return asPane(w.e, block).TakeTask(t.Context(), paneEnv(block), r)
}

// A task is answered once, by the last of its Epics to close, whoever closes it,
// with what its lead handed back; a word meanwhile settles nothing.
func TestTheLastEpicOfATaskAnswersIt(t *testing.T) {
	w, coord, asker := taskWorld(t)
	seq := w.task(t, asker, "fix the login")
	if f := w.refusedOpen(t, coord, EpicRequest{Name: "login"}, fault.Conflict, reasonTaskUnnamed); !strings.Contains(f.Error(), "hub:"+strconv.FormatInt(seq, 10)) {
		t.Errorf("the refusal does not name the task: %v", f)
	}
	w.refusedOpen(t, coord, EpicRequest{Name: "login", For: TaskRef{Seq: seq + 1}}, fault.NotFound, reasonNoTask)
	w.refusedOpen(t, asker, EpicRequest{Name: "login", Project: "alpha"}, fault.Conflict, reasonCoordinated)

	first := w.open(t, coord, EpicRequest{Name: "login", For: TaskRef{Seq: seq}, OpID: "one"})
	second := w.open(t, coord, EpicRequest{Name: "logout", For: TaskRef{Seq: seq}})
	other := w.open(t, coord, EpicRequest{Name: "unrelated", For: TaskRef{None: true}})
	if first.For != seq || other.For != 0 {
		t.Errorf("for: %d and %d", first.For, other.For)
	}
	if r, err := w.answer(coord, seq, "on it", ""); err != nil || !r.OnTheWay {
		t.Errorf("a reply while its Epics are open: %+v %v", r, err)
	}
	w.report(t, first, "the first part")
	w.report(t, second, "PR 7 is ready")
	w.close(t, coord, first.SessionID)
	w.close(t, coord, other.SessionID)
	if got := w.unanswered(t, "alpha"); !slices.Equal(got, []int64{seq}) {
		t.Errorf("with one Epic open the project still owes %v", got)
	}
	w.close(t, w.user(), second.SessionID)
	answers, words := w.words(t, seq)
	if len(answers) != 1 || len(words) != 1 {
		t.Fatalf("%d answers and %d words, want one of each", len(answers), len(words))
	}
	a := answers[0]
	for _, want := range []string{"PR 7 is ready", "the first part", second.SessionID, `"logout"`} {
		if !strings.Contains(a.Body, want) {
			t.Errorf("the result does not say %q:\n%s", want, a.Body)
		}
	}
	if a.To != asker.Agent.Handle || a.FromProject != "alpha" || a.By != adapterHandle {
		t.Errorf("the result %+v", a)
	}
	ringOf(t, w.e, asker.Agent.Handle, a.Seq)
	if got := w.unanswered(t, "alpha"); len(got) != 0 {
		t.Errorf("answered, the project still owes %v", got)
	}

	w.close(t, w.user(), second.SessionID)
	_ = w.e.HubSweep(t.Context(), w.key())
	if answers, _ := w.words(t, seq); len(answers) != 1 {
		t.Errorf("closed again: %d answers", len(answers))
	}
	w.refusedOpen(t, coord, EpicRequest{Name: "more", For: TaskRef{Seq: seq}}, fault.Conflict, reasonTaskAnswered)
	w.open(t, coord, EpicRequest{Name: "more"})
	if _, err := w.answer(coord, seq, "and one more thing", "late"); reasonOf(err) != reasonTaskAnswered {
		t.Errorf("a reply after the result: %v", err)
	}
	if answers, _ := w.words(t, seq); len(answers) != 1 {
		t.Errorf("a reply after the result: %d answers", len(answers))
	}
}

// A close that died before the answer leaves it to whatever looks next.
func TestAResultOutlivesTheCrashOfItsClose(t *testing.T) {
	w, coord, asker := taskWorld(t)
	seq := w.task(t, asker, "fix the login")
	epic := w.open(t, coord, EpicRequest{Name: "login", For: TaskRef{Seq: seq}})
	if _, err := w.e.lockedAdvanceEpic(t.Context(), store.EpicLifecycle{SessionID: epic.SessionID}, store.EpicClosed, nil); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := w.e.HubSweep(t.Context(), w.key()); err != nil {
			t.Fatal(err)
		}
	}
	answers, _ := w.words(t, seq)
	if len(answers) != 1 || !strings.Contains(answers[0].Body, "without a hand-back") {
		t.Fatalf("after the crash: %+v", answers)
	}
	ringOf(t, w.e, asker.Agent.Handle, answers[0].Seq)
}

// An appointment said again, or anew, keeps what a crash left owed, and rings it.
func TestAnAppointmentRingsAResultThatACrashLeft(t *testing.T) {
	w, coord, asker := taskWorld(t)
	seq := w.task(t, asker, "fix the login")
	epic := w.open(t, coord, EpicRequest{Name: "login", For: TaskRef{Seq: seq}})
	if _, err := w.e.lockedAdvanceEpic(t.Context(), store.EpicLifecycle{SessionID: epic.SessionID}, store.EpicClosed, nil); err != nil {
		t.Fatal(err)
	}
	w.appoint(t, AppointRequest{Repos: []string{NoRepository}})
	answers, _ := w.words(t, seq)
	if len(answers) != 1 {
		t.Fatalf("%d answers, want 1", len(answers))
	}
	ringOf(t, w.e, asker.Agent.Handle, answers[0].Seq)
}

// The task is part of an op id's request, and a retry of one that opened its
// Epic passes whatever became of the task.
func TestTheTaskIsPartOfTheRequest(t *testing.T) {
	w, coord, asker := taskWorld(t)
	seq, other := w.task(t, asker, "fix the login"), w.task(t, asker, "and the logout")
	r := EpicRequest{Name: "login", For: TaskRef{Seq: seq}, OpID: "one"}
	epic := w.open(t, coord, r)
	for _, ref := range []TaskRef{{Seq: other}, {None: true}} {
		r.For = ref
		if _, err := w.try(t, coord, r); reasonOf(err) != "op_id_reused" {
			t.Errorf("--for %+v: %v", ref, err)
		}
	}
	for _, ref := range []TaskRef{{Seq: seq}, {}} {
		r.For = ref
		if again := w.open(t, coord, r); again.SessionID != epic.SessionID || again.For != seq {
			t.Errorf("a retry with %+v: %+v", ref, again)
		}
	}
	if lc, _, err := w.e.Store.EpicLifecycle(epic.SessionID); err != nil || lc.For != seq {
		t.Errorf("the record is for %d, %v", lc.For, err)
	}
}

// A task no Epic is for is settled by a reply, as in any project.
func TestAReplySettlesATaskWithNoEpic(t *testing.T) {
	w, coord, asker := taskWorld(t)
	seq := w.task(t, asker, "which port?")
	for _, replayed := range []bool{false, true} { // a retry finds the one it sent
		if r, err := w.answer(coord, seq, "8080", "port"); err != nil || r.OnTheWay || r.To != asker.Agent.Handle || r.Replayed != replayed {
			t.Errorf("the reply: %+v %v", r, err)
		}
	}
	if got := w.unanswered(t, "alpha"); len(got) != 0 {
		t.Errorf("the project still owes %v", got)
	}
	if again, err := w.answer(coord, seq, "8081", ""); reasonOf(err) != reasonTaskAnswered {
		t.Errorf("a second answer: %+v %v", again, err)
	}
	w.open(t, coord, EpicRequest{Name: "login"})
}

// stops ends the turn of the agent in block as a harness reports it, outcome
// "error" or "" for one that ended well, and waits for what that starts.
func (w *keptProjects) stops(t *testing.T, block, outcome string) {
	t.Helper()
	a, ok, err := w.e.agentAt(block)
	if err != nil || !ok || !a.Live() {
		t.Fatalf("nobody in %s: %v %v", block, ok, err)
	}
	if _, err := asAgent(w.e, a.pid()).Hook(t.Context(), EventSettle, core.Pi, Location{Block: block}, HookInput{SessionID: a.Session(), AgentPID: a.pid(), Outcome: outcome}); err != nil {
		t.Fatal(err)
	}
	w.procs.Wait()
}

// goesOn starts a turn of the agent in block.
func (w *keptProjects) goesOn(t *testing.T, block string) {
	t.Helper()
	a, ok, err := w.e.agentAt(block)
	if err != nil || !ok {
		t.Fatalf("nobody in %s: %v %v", block, ok, err)
	}
	if _, err := asAgent(w.e, a.pid()).Hook(t.Context(), EventPrompt, core.Pi, Location{Block: block}, HookInput{SessionID: a.Session(), AgentPID: a.pid(), Prompt: "go on"}); err != nil {
		t.Fatal(err)
	}
}

// reads has h read its mail.
func (w *keptProjects) reads(t *testing.T, h core.Handle) {
	t.Helper()
	ids, err := amq.IDs(w.e.Paths.Root(), string(h), amq.BoxUnread)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		from := filepath.Join(amq.Inbox(w.e.Paths.Root(), string(h)), id+".md")
		to := filepath.Join(w.e.Paths.Root(), "agents", string(h), filepath.FromSlash(string(amq.BoxDrained)))
		must(t, os.MkdirAll(to, 0o700))
		must(t, os.Rename(from, filepath.Join(to, id+".md")))
	}
}

// Time alone tells a sender nothing, whether the Coordinator said that it is on the
// task or works on it in silence; its word on the way rings the sender as it comes.
func TestNoClockTellsOfATask(t *testing.T) {
	w, coord, asker := taskWorld(t)
	now := clockWorld(t, w)
	said, silent := w.task(t, asker, "fix the login"), w.task(t, asker, "fix the logout")
	*now = now.Add(2*time.Minute + 33*time.Second)
	word, err := w.replyKind(t, coord, said, "on it", store.ReplyProgress)
	if err != nil {
		t.Fatal(err)
	}
	ringOf(t, w.e, asker.Agent.Handle, word.Seq)
	for range 3 {
		tick(t, w, now, 11*time.Minute)
	}
	if _, words := w.words(t, said); len(words) != 1 || words[0].Seq != word.Seq {
		t.Errorf("beside the Coordinator's own word the sender was told %+v", words)
	}
	if _, words := w.words(t, silent); len(words) != 0 {
		t.Errorf("a task under work was told of: %+v", words)
	}
}

// When the turn of the Coordinator ends in an error, the senders of the tasks that
// wait for it hear so then, and the desktop: once, however often it goes on and stops
// so again, and anew after it said that it is on the task. Nobody else hears.
func TestATaskWhoseCoordinatorStoppedIsTold(t *testing.T) {
	w, coord, asker := taskWorld(t)
	carried := w.task(t, asker, "carried")
	w.open(t, coord, EpicRequest{Name: "login", For: TaskRef{Seq: carried}})
	answered := w.task(t, asker, "answered")
	if _, err := w.answer(coord, answered, "yes", ""); err != nil {
		t.Fatal(err)
	}
	told := w.send(t, asker, ProjectSendRequest{Project: "alpha", Body: "only to know", Informs: true}).Seq
	mine, users := w.task(t, asker, "forgotten"), w.send(t, w.user(), ProjectSendRequest{Project: "alpha", Body: "the user's"}).Seq
	w.procs.Wait()
	w.reads(t, coord.Agent.Handle)
	w.goesOn(t, "block:a")
	w.stops(t, "block:a", "")
	if _, words := w.words(t, mine); len(words) != 0 {
		t.Fatalf("a turn that ended well told of the task: %+v", words)
	}
	shown := len(w.shownNow())
	for range 2 {
		w.goesOn(t, "block:a")
		w.stops(t, "block:a", "error")
		_ = w.e.HubSweep(t.Context(), w.key())
	}
	for seq, want := range map[int64]int{carried: 0, answered: 0, told: 0, mine: 1, users: 1} {
		if _, words := w.words(t, seq); len(words) != want {
			t.Errorf("hub:%d was told of %d times, want %d", seq, len(words), want)
		}
	}
	var tasks int
	for _, n := range w.shownNow()[shown:] {
		if strings.Contains(n, "nobody is at work on it") {
			tasks++
		}
	}
	if tasks != 2 {
		t.Errorf("the desktop showed %d of the two tasks: %q", tasks, w.shownNow()[shown:])
	}
	_, words := w.words(t, mine)
	if m := ringOf(t, w.e, asker.Agent.Handle, words[0].Seq); !strings.Contains(m, "forgotten") || !strings.Contains(m, "the last turn of "+string(coord.Agent.Handle)) || !strings.Contains(m, "ended in an error at ") {
		t.Errorf("the sender is told:\n%s", m)
	}
	if got := w.unanswered(t, "alpha"); !slices.Contains(got, mine) || !slices.Contains(got, users) {
		t.Errorf("a task told of is off the list: %v", got)
	}

	w.goesOn(t, "block:a")
	if _, err := w.replyKind(t, coord, mine, "on it", store.ReplyProgress); err != nil {
		t.Fatal(err)
	}
	w.stops(t, "block:a", "error")
	if _, words := w.words(t, mine); len(words) != 3 {
		t.Errorf("after its word the Coordinator stopped, and the sender has %d words, want that one and two of corex's", len(words))
	}
	if _, err := w.replyKind(t, w.user(), mine, "it waits for the key", store.ReplyProgress); err != nil {
		t.Fatal(err)
	}
	_ = w.e.HubSweep(t.Context(), w.key())
	w.procs.Wait()
	if _, words := w.words(t, mine); len(words) != 4 {
		t.Errorf("the user said something about a task told of, and the sender has %d words, want that one more", len(words))
	}
}

// A Coordinator that stopped with a doorbell on its way goes on by itself: nobody is
// told. One that was told of its mail and stopped again is not rung for it any more.
func TestADoorbellOnItsWayIsNoEndOfATask(t *testing.T) {
	w, coord, asker := taskWorld(t)
	seq := w.task(t, asker, "fix the login")
	w.procs.Wait()
	w.reads(t, coord.Agent.Handle)
	w.goesOn(t, "block:a")
	if err := amq.Send(t.Context(), w.e.AMQ, w.e.Paths.Root(), string(asker.Agent.Handle), string(coord.Agent.Handle), "more", "and this"); err != nil {
		t.Fatal(err)
	}
	w.stops(t, "block:a", "error")
	if _, words := w.words(t, seq); len(words) != 0 {
		t.Fatalf("with a doorbell on its way the sender was told: %+v", words)
	}
	ids, err := amq.Unread(w.e.Paths.Root(), string(coord.Agent.Handle))
	if err != nil || len(ids) == 0 {
		t.Fatalf("the Coordinator's mail: %v %v", ids, err)
	}
	must(t, w.e.Store.SetAnnounced(coord.Agent.Handle, ids, w.e.Now()))
	_ = w.e.HubSweep(t.Context(), w.key())
	w.procs.Wait()
	if _, words := w.words(t, seq); len(words) != 0 {
		t.Fatalf("the doorbell was typed and its turn not recorded yet, and the sender was told: %+v", words)
	}
	w.goesOn(t, "block:a")
	w.stops(t, "block:a", "error")
	if _, words := w.words(t, seq); len(words) != 1 {
		t.Errorf("the doorbell rang, the turn ended in an error, and the sender has %d words, want 1", len(words))
	}
}

// A Coordinator that read a task and is gone took it up no more: its sender hears so
// once. A task that it left unread opens the next one, and is told of only when that
// one cannot be opened, with the reason.
func TestATaskWhoseCoordinatorIsGoneIsTold(t *testing.T) {
	w, coord, asker := taskWorld(t)
	read := w.task(t, asker, "read")
	w.procs.Wait()
	w.reads(t, coord.Agent.Handle)
	w.leave(t)
	for range 2 {
		_ = w.e.HubSweep(t.Context(), w.key())
		w.procs.Wait()
	}
	_, words := w.words(t, read)
	if len(words) != 1 || !strings.Contains(words[0].Body, "the Coordinator of alpha is gone") {
		t.Fatalf("the sender was told %+v", words)
	}
	ringOf(t, w.e, asker.Agent.Handle, words[0].Seq)

	unread := w.task(t, asker, "opens the next one")
	w.procs.Wait()
	if a := w.holder(t, "alpha"); !a.Live() {
		t.Fatal("no Coordinator was opened for the next task")
	}
	if _, words := w.words(t, unread); len(words) != 0 {
		t.Errorf("a task that opened a Coordinator was told of: %+v", words)
	}

	w.leave(t)
	w.start = func(launch) {} // its agent never comes
	w.e.timings.openingFor = 50 * time.Millisecond
	failed := w.task(t, asker, "nobody comes")
	w.procs.Wait()
	if _, words := w.words(t, failed); len(words) != 1 || !strings.Contains(words[0].Body, "Its Coordinator could not be opened: ") {
		t.Errorf("the sender of a task nobody was opened for was told %+v", words)
	}
}

// A Coordinator that is killed runs no hook, and with no Epic open no other process
// of corex runs: the keeper that rests sees its process end.
func TestAKeeperThatRestsSeesItsCoordinatorKilled(t *testing.T) {
	w, coord, asker := taskWorld(t)
	w.e.timings.keeperEnds = false
	seq := w.task(t, asker, "read")
	w.reads(t, coord.Agent.Handle)
	if _, words := w.words(t, seq); len(words) != 0 {
		t.Fatalf("while the Coordinator runs the sender was told: %+v", words)
	}
	killAgent(t, recordOf(t, w.e, coord.Agent.Handle).pid())
	w.procs.Wait() // the keeper ends once there is nobody to watch
	if _, words := w.words(t, seq); len(words) != 1 || !strings.HasPrefix(words[0].DedupeKey, leftKey) {
		t.Errorf("the Coordinator was killed, and the sender was told %+v", words)
	}
	if recordOf(t, w.e, coord.Agent.Handle).Live() {
		t.Error("the killed Coordinator was not collected")
	}
}

// A harness gives its lease up and takes it again in one process, as Claude Code does
// when its conversation is cleared. The keeper that watches it says nothing.
func TestAKeeperThatRestsWatchesTheProcessAndNotTheLease(t *testing.T) {
	w, coord, _ := taskWorld(t)
	rec := recordOf(t, w.e, coord.Agent.Handle)
	watched := waitFor(rec)
	leaveProject(t, w.e, "block:a")
	if w.e.over(watched) {
		t.Error("the lease ended, and the process that runs on counts as gone")
	}
	startHook(t, w.e, w.term, "block:a", "s1-cleared")
	if w.e.over(watched) {
		t.Error("the process that took its lease again counts as gone")
	}
	killAgent(t, rec.pid())
	if !w.e.over(watched) {
		t.Error("the process is gone, and is watched on")
	}
}

// A click on the notice that a Coordinator stopped leads to it, whether the sender of
// the task hears of it, is the user, or has left.
func TestTheNoticeOfAStoppedCoordinatorLeadsToIt(t *testing.T) {
	for _, sender := range []string{"an agent that hears", "an agent that left", "the user"} {
		t.Run(sender, func(t *testing.T) {
			w, coord, asker := taskWorld(t)
			var mu sync.Mutex
			var panes []string
			w.e.Notify = func(pane Location, _, text string) error {
				mu.Lock()
				defer mu.Unlock()
				if strings.Contains(text, "nobody is at work on it") {
					panes = append(panes, pane.Block)
				}
				return nil
			}
			from := asker
			if sender == "the user" {
				from = w.user()
			}
			w.task(t, from, "forgotten")
			w.procs.Wait()
			w.reads(t, coord.Agent.Handle)
			if sender == "an agent that left" {
				leaveProject(t, w.e, "block:b")
			}
			w.stops(t, "block:a", "error")
			_ = w.e.HubSweep(t.Context(), w.key())
			w.procs.Wait()
			mu.Lock()
			defer mu.Unlock()
			if want := []string{recordOf(t, w.e, coord.Agent.Handle).BlockID}; !slices.Equal(panes, want) {
				t.Errorf("the notices lead to %q, want %q", panes, want)
			}
		})
	}
}

// The notice comes also when its pane cannot be found out, here for a lease
// with no identity that has nothing to do with it; the click leads nowhere.
func TestTheNoticeOfAStoppedCoordinatorComesWithoutItsPane(t *testing.T) {
	w, _, _ := taskWorld(t)
	x, _, err := w.e.Store.AppendHubInbox(t.Context(), w.hub, store.HubInboxEntry{HubKey: w.key(), Kind: store.InboxMessage, FromProject: "alpha",
		By: adapterHandle, InReplyTo: 1, Body: "stopped", DedupeKey: stoppedKey + "1:0"}, w.e.Now())
	if err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join(w.e.Paths.Home, "identities", "*.json"))
	if err != nil || len(files) == 0 {
		t.Fatalf("identities %v: %v", files, err)
	}
	must(t, os.Remove(files[len(files)-1]))
	if _, err := w.e.agents(); err == nil {
		t.Fatal("the agents can still be read")
	}
	var panes []Location
	w.e.Notify = func(pane Location, _, _ string) error { panes = append(panes, pane); return nil }
	r := store.HubRing{Hub: x.HubKey, Seq: x.Seq, DedupeKey: x.DedupeKey}
	if shown, err := w.e.showEntry(t.Context(), x, &r, noticeEvent, agent{}); err != nil || !shown || len(panes) != 1 || panes[0] != (Location{}) {
		t.Errorf("shown %v at %v: %v", shown, panes, err)
	}
}

// A keeper that rests gives its place to one that is started meanwhile, which opens
// the Coordinator for what came, and ends when its records are gone.
func TestAKeeperThatRestsGivesItsPlace(t *testing.T) {
	w, coord, asker := taskWorld(t)
	w.e.timings.keeperEnds = false
	w.task(t, asker, "one")
	w.e.timings.keeperEnds = true // the ones from here on
	leaveProject(t, w.e, "block:a")
	w.send(t, asker, ProjectSendRequest{Project: "alpha", Body: "two"})
	if a := w.holder(t, "alpha"); !a.Live() || a.Role != core.CoordinatorRole {
		t.Errorf("while a keeper rests nobody came: %+v", a)
	}
	w.procs.Wait()
	waits := []taskWait{{handle: coord.Agent.Handle, server: fakeServer, incarnation: store.Incarnation{PID: os.Getpid()}}}
	if _, err := w.e.Store.WakeProjectKeeper("/gone"); err != nil {
		t.Fatal(err)
	}
	if w.e.rest(t.Context(), "/gone", "", waits) {
		t.Error("another keeper waits, and it goes on")
	}
	if w.e.rest(t.Context(), "/never", "", waits) {
		t.Error("it rests on with no records")
	}
}

// A keeper that is started while another opens a Coordinator, as the sweep of that one's
// own start does, takes the place of the first once that rests: neither stays for the
// other.
func TestAKeeperStartedDuringAnOpeningTakesItsPlace(t *testing.T) {
	w := newKeptProjects(t)
	openAt(t, w.e, w.term, "block:b", "s2", w.hub)
	openAt(t, w.e, w.term, "block:a", "s1", projectFolder(w.hub, "alpha"))
	asker := w.at(t, "block:b")
	w.appoint(t, AppointRequest{Repos: []string{NoRepository}})
	w.leave(t)
	w.e.timings.keeperEnds = false
	second := w.e
	second.timings.keeperEnds = true
	w.start = func(l launch) {
		w.procs.Go(func() {
			if err := second.KeepProjects(t.Context(), w.hub); err != nil {
				t.Errorf("the second keeper: %v", err)
			}
		})
		for waits := false; !waits; time.Sleep(time.Millisecond) {
			free, err := w.e.Store.LockNextProjectKeeper(w.hub)
			if waits = err != nil; !waits {
				free()
			}
		}
		w.adopt(t, l)
	}
	w.task(t, asker, "one")
	ended := make(chan struct{})
	go func() { w.procs.Wait(); close(ended) }()
	select {
	case <-ended:
	case <-time.After(20 * time.Second):
		_ = os.RemoveAll(w.e.Paths.Extensions()) // no records, so no keeper
		t.Fatal("both keepers go on")
	}
	if a := w.holder(t, "alpha"); !a.Live() || a.Role != core.CoordinatorRole {
		t.Errorf("nobody was opened: %+v", a)
	}
}

// A keeper of an earlier corex leaves its word even when another waits already, and
// ends. The one that waited keeps its place all the same.
func TestAKeeperDoesNotGiveWayToOneThatEnded(t *testing.T) {
	w := newKeptProjects(t)
	release, err := w.e.Store.LockProjectKeeper(t.Context(), w.hub)
	if err != nil {
		t.Fatal(err)
	}
	type place struct {
		unlock func()
		mine   string
		err    error
	}
	got := make(chan place)
	go func() {
		unlock, mine, err := w.e.becomeKeeper(t.Context(), w.hub)
		got <- place{unlock, mine, err}
	}()
	before := ""
	for ; before == ""; time.Sleep(time.Millisecond) {
		before, _ = w.e.Store.ProjectKeeperWoken(w.hub)
	}
	if _, err := w.e.Store.WakeProjectKeeper(w.hub); err != nil { // as the earlier corex does
		t.Fatal(err)
	}
	release()
	p := <-got
	if p.err != nil {
		t.Fatal(p.err)
	}
	defer p.unlock()
	if now, err := w.e.Store.ProjectKeeperWoken(w.hub); err != nil || now != p.mine {
		t.Errorf("the keeper's word is %q (%v), not its own %q: it gives its place up", now, err, p.mine)
	}
}

// An end sends back what no Epic was opened for, to its sender or whoever took
// it over, tells the sender of the rest who is gone, and that one still gets its
// result. What comes later, or came before, is as in a project with none.
func TestAnEndSendsTheTasksBack(t *testing.T) {
	for _, crash := range []bool{false, true} {
		t.Run("crash="+strconv.FormatBool(crash), func(t *testing.T) {
			w := newKeptProjects(t)
			openAt(t, w.e, w.term, "block:b", "s2", w.hub)
			openAt(t, w.e, w.term, "block:c", "s3", w.hub)
			openAt(t, w.e, w.term, "block:a", "s1", projectFolder(w.hub, "alpha"))
			asker, taker := w.at(t, "block:b"), w.at(t, "block:c")
			before := w.task(t, asker, "kept before")
			w.appoint(t, AppointRequest{Repos: []string{NoRepository}})
			coord := w.at(t, "block:a")
			mine, carried, moved, users := w.task(t, asker, "mine"), w.task(t, asker, "carried"), w.task(t, asker, "moved"), w.task(t, w.user(), "the user's")
			told := w.send(t, asker, ProjectSendRequest{Project: "alpha", Body: "only to know", Informs: true}).Seq
			epic := w.open(t, coord, EpicRequest{Name: "login", For: TaskRef{Seq: carried}})
			if _, err := w.take(t, "block:c", TaskTakeRequest{Seq: moved, Force: true, Asked: "you take it"}); err != nil {
				t.Fatal(err)
			}
			if crash {
				a, _, err := w.e.appointed(w.project("alpha"))
				if err != nil {
					t.Fatal(err)
				}
				a.Ended = &store.AppointmentWord{At: w.e.Now(), By: core.UserHandle, Asked: "enough"}
				if err := w.e.Store.PutAppointment(a); err != nil {
					t.Fatal(err)
				}
				if err := w.e.HubSweep(t.Context(), w.key()); err != nil {
					t.Fatal(err)
				}
			} else {
				res := w.dismiss(t)
				got := map[int64]string{}
				for _, x := range res.Tasks {
					got[x.Seq] = x.Outcome + " " + x.To
				}
				want := map[int64]string{mine: "returned " + string(asker.Agent.Handle), carried: "carried " + string(asker.Agent.Handle), moved: "returned " + string(taker.Agent.Handle), users: "returned "}
				if len(got) != len(want) {
					t.Errorf("the end lists %v, want %v", got, want)
				}
				for seq, s := range want {
					if got[seq] != s {
						t.Errorf("hub:%d: %q, want %q", seq, got[seq], s)
					}
				}
			}
			w.procs.Wait()
			for seq, to := range map[int64]core.Handle{mine: asker.Agent.Handle, moved: taker.Agent.Handle, users: ""} {
				if answers, words := w.words(t, seq); len(answers) != 1 || len(words) != 0 || answers[0].To != to || !strings.Contains(answers[0].Body, "not done") {
					t.Errorf("hub:%d went back as %+v, with words %+v", seq, answers, words)
				}
			}
			answers, words := w.words(t, carried)
			if len(answers) != 0 || len(words) != 1 || !strings.Contains(words[0].Body, "corex hub take "+epic.SessionID) {
				t.Fatalf("the carried one: %+v, %+v", answers, words)
			}
			sent := w.send(t, asker, ProjectSendRequest{Project: "alpha", Body: "later"})
			if sent.Coordinator.Status != CoordinatorNone {
				t.Errorf("sent after the end: %+v", sent.Coordinator)
			}
			later := sent.Seq
			if got := w.unanswered(t, "alpha"); !slices.Equal(got, []int64{before, carried, later}) {
				t.Errorf("the project still lists %v, want %v (an informing message is not listed)", got, []int64{before, carried, later})
			}

			w.close(t, asker, epic.SessionID)
			if answers, words := w.words(t, carried); len(answers) != 1 || len(words) != 1 || answers[0].To != asker.Agent.Handle {
				t.Errorf("its Epic closed: %+v, %+v", answers, words)
			}
			w.dismiss(t)
			w.appoint(t, AppointRequest{Repos: []string{NoRepository}})
			w.procs.Wait()
			for _, seq := range []int64{before, told, later} {
				if answers, words := w.words(t, seq); len(answers)+len(words) != 0 {
					t.Errorf("hub:%d: %+v, %+v", seq, answers, words)
				}
			}
			w.open(t, w.at(t, "block:a"), EpicRequest{Name: "needs no --for"})
		})
	}
}

// The result of a task goes to whoever took it over: from a sender that is gone,
// or, on the user's words, from one that is there.
func TestAResultGoesToWhoeverTookItOver(t *testing.T) {
	w, coord, asker := taskWorld(t)
	openAt(t, w.e, w.term, "block:c", "s3", w.hub)
	taker := w.at(t, "block:c").Agent.Handle
	seq, users := w.task(t, asker, "fix the login"), w.task(t, w.user(), "the user's")
	for _, s := range []int64{seq, users} {
		if _, err := w.take(t, "block:c", TaskTakeRequest{Seq: s}); reasonOf(err) != reasonAskerLive {
			t.Errorf("hub:%d, whose sender is there: %v", s, err)
		}
	}
	if _, err := w.take(t, "block:c", TaskTakeRequest{Seq: seq, Force: true}); err == nil {
		t.Error("--force with no words of the user's")
	}
	if _, err := w.take(t, "block:a", TaskTakeRequest{Seq: seq}); reasonOf(err) != "own_project" {
		t.Errorf("the Coordinator itself: %v", err)
	}
	if _, err := w.take(t, "block:c", TaskTakeRequest{Seq: 999}); reasonOf(err) != reasonNoTask {
		t.Errorf("no such task: %v", err)
	}
	if r, err := w.take(t, "block:c", TaskTakeRequest{Seq: users, Force: true, Asked: "you take it"}); err != nil || !r.Changed || r.Told != nil {
		t.Errorf("the user's own, on their words: %+v %v", r, err)
	}
	if r, err := w.take(t, "block:b", TaskTakeRequest{Seq: seq}); err != nil || r.Changed {
		t.Errorf("one's own: %+v %v", r, err)
	}

	leaveProject(t, w.e, "block:b")
	if r, err := w.take(t, "block:c", TaskTakeRequest{Seq: seq, DryRun: true}); err != nil || !r.Changed || !r.DryRun {
		t.Errorf("a dry run: %+v %v", r, err)
	}
	r, err := w.take(t, "block:c", TaskTakeRequest{Seq: seq})
	if err != nil || !r.Changed || r.LastOwner != asker.Agent.Handle || r.TakenFrom != "" {
		t.Errorf("a sender that is gone: %+v %v", r, err)
	}
	if r, err := w.take(t, "block:c", TaskTakeRequest{Seq: seq}); err != nil || r.Changed {
		t.Errorf("again: %+v %v", r, err)
	}
	epic := w.open(t, coord, EpicRequest{Name: "login", For: TaskRef{Seq: seq}})
	if x, err := w.answer(coord, seq, "on it", ""); err != nil || x.To != taker {
		t.Errorf("a word on the way: %+v %v", x, err)
	}
	w.report(t, epic, "done")
	w.close(t, coord, epic.SessionID)
	answers, _ := w.words(t, seq)
	if len(answers) != 1 || answers[0].To != taker {
		t.Fatalf("the result: %+v", answers)
	}
	ringOf(t, w.e, taker, answers[0].Seq)
	if _, err := w.take(t, "block:c", TaskTakeRequest{Seq: seq}); reasonOf(err) != reasonTaskAnswered {
		t.Errorf("answered: %v", err)
	}
}

// The Coordinator that sits down is told the user's words behind a task, and
// which Epic carries it; in a project with none the notice is as it was.
func TestTheHolderSeesTheUsersWords(t *testing.T) {
	w, coord, asker := taskWorld(t)
	seq := w.send(t, asker, ProjectSendRequest{Project: "alpha", Body: "fix the login", Asked: "PLEASE FIX IT"}).Seq
	epic := w.open(t, coord, EpicRequest{Name: "login", For: TaskRef{Seq: seq}})
	w.procs.Wait()
	w.e.StartProjectKeeper = nil // what it leaves unread would open another first
	leaveProject(t, w.e, "block:a")
	if _, notice := openAt(t, w.e, w.term, "block:c", "s3", projectFolder(w.hub, "alpha")); !strings.Contains(notice, `the user's words: "PLEASE FIX IT"`) || !strings.Contains(notice, "its Epic is open: "+epic.SessionID) {
		t.Errorf("the start notice:\n%s", notice)
	}
	w.dismiss(t)
	leaveProject(t, w.e, "block:c")
	if _, notice := openAt(t, w.e, w.term, "block:d", "s4", projectFolder(w.hub, "alpha")); strings.Contains(notice, "PLEASE FIX IT") {
		t.Errorf("with no Coordinator:\n%s", notice)
	}
}

// With nobody appointed no Epic is for a task, and no process waits for one.
func TestWithNobodyAppointedNoTaskIsKept(t *testing.T) {
	w := newKeptProjects(t)
	w.e.timings.keeperEnds = false
	openAt(t, w.e, w.term, "block:b", "s2", w.hub)
	openAt(t, w.e, w.term, "block:a", "s1", projectFolder(w.hub, "alpha"))
	asker, holder := w.at(t, "block:b"), w.at(t, "block:a")
	seq := w.task(t, asker, "fix the login")
	w.refusedOpen(t, holder, EpicRequest{Name: "login", For: TaskRef{Seq: seq}}, fault.FailedPrecondition, reasonNoCoordinator)
	epic := w.open(t, holder, EpicRequest{Name: "login"})
	w.close(t, holder, epic.SessionID)
	_ = w.e.HubSweep(context.Background(), w.key())
	w.procs.Wait()
	if answers, words := w.words(t, seq); len(answers)+len(words) != 0 || w.keepers != 0 {
		t.Errorf("%d answers, %d words, %d keepers", len(answers), len(words), w.keepers)
	}
	if r, err := w.answer(holder, seq, "done", ""); err != nil || r.OnTheWay {
		t.Errorf("a reply: %+v %v", r, err)
	}
}

func TestParseTaskRef(t *testing.T) {
	for in, want := range map[string]TaskRef{"": {}, "none": {None: true}, "hub:12": {Seq: 12}} {
		if got, err := ParseTaskRef(in); err != nil || got != want {
			t.Errorf("%q: %+v %v", in, got, err)
		}
	}
	for _, in := range []string{"12", "hub:", "hub:0", "hub:-1", "hub:x", "None"} {
		if _, err := ParseTaskRef(in); err == nil {
			t.Errorf("%q passes", in)
		}
	}
}

// A reply preview to a project's task writes nothing either: the task and
// existing-operation lookups it makes read the inbox's log alone, so an inbox
// an older corex left — a long log with neither a store record nor a derived
// index — keeps neither after the preview.
func TestATaskReplyPreviewSettlesNothing(t *testing.T) {
	w, coord, asker := taskWorld(t)
	ctx := context.Background()
	seq := w.task(t, asker, "which port?")
	for i := range 40 {
		if _, _, err := w.e.Store.AppendHubInbox(ctx, w.hub, store.HubInboxEntry{Epic: "session:noise", HubKey: w.key(),
			Kind: store.InboxAttention, Subject: attentionGuardDenied, Body: "noise", By: "agy-05", DedupeKey: "noise-" + strconv.Itoa(i)}, w.e.Now()); err != nil {
			t.Fatal(err)
		}
	}
	base := filepath.Dir(w.e.Paths.HubInboxPath(w.hub))
	for _, name := range []string{"hub.json", "inbox.idx", "inbox.keys"} {
		if err := os.Remove(filepath.Join(base, name)); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	before := tree(t, base)
	res, err := w.e.SendToLeadFor(ctx, coord, HubSendRequest{ReplyTo: seq, Body: "8080", OpID: "op-task-reply-preview", DryRun: true})
	if err != nil || !res.DryRun || res.Seq != 0 || res.Shown {
		t.Fatalf("the preview of a reply to the task: %+v %v", res, err)
	}
	if after := tree(t, base); !maps.Equal(before, after) {
		t.Fatalf("a task reply preview wrote %v", after)
	}
	// The reply itself settles the inbox it answered.
	if _, err := w.e.SendToLeadFor(ctx, coord, HubSendRequest{ReplyTo: seq, Body: "8080", OpID: "op-task-reply"}); err != nil {
		t.Fatalf("the reply to the task: %v", err)
	}
	if _, err := os.Stat(filepath.Join(base, "hub.json")); err != nil {
		t.Fatalf("the reply settled no store: %v", err)
	}
}
