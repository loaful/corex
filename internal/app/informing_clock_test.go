package app

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/fault"
)

// An informing-only message asks for no answer: it is not listed as unanswered, and
// opens no Coordinator; its sender is told nothing when the Coordinator stops, the
// user's desktop is not shown it, and the ring its holder gets asks for no answer
// either.
func TestAnInformingMessageAsksNothing(t *testing.T) {
	w, coord, asker := taskWorld(t)
	told := w.send(t, asker, ProjectSendRequest{Project: "alpha", Body: "ready to start", Informs: true}).Seq
	if got := w.unanswered(t, "alpha"); slices.Contains(got, told) {
		t.Errorf("an informing message is listed as unanswered: %v", got)
	}
	if ring := ringOf(t, w.e, coord.Agent.Handle, told); strings.Contains(ring, "Answer it with") || !strings.Contains(ring, `informs: true`) {
		t.Errorf("the holder's ring asks for an answer to an informing message:\n%s", ring)
	}
	if _, notice := startHook(t, w.e, w.term, "block:a", "s1"); strings.Contains(notice, "ready to start") {
		t.Errorf("an informing message is in the Coordinator's start notice:\n%s", notice)
	}
	w.procs.Wait()
	w.reads(t, coord.Agent.Handle)
	shown := len(w.shownNow())
	w.stops(t, "block:a", "error")
	shown++ // the error itself, which no agent can act on
	if _, words := w.words(t, told); len(words) != 0 {
		t.Errorf("an informing message was told of %d times", len(words))
	}
	if got := w.shownNow(); len(got) != shown {
		t.Errorf("an informing message showed on the desktop: %q", got)
	}
	if got := hubRings(t, w.e, asker.Agent.Handle); got != 0 {
		t.Errorf("the sender was rung %d times for an informing message", got)
	}
	// No Epic is opened for it, and its result is nobody's to take over.
	if _, err := w.e.OpenEpicFor(t.Context(), coord, EpicRequest{Name: "for fyi", Dir: w.dir, Asked: "do it", For: TaskRef{Seq: told}}); func() bool { c, r := faultReason(err); return c != fault.FailedPrecondition || r != reasonNoTask }() {
		t.Errorf("an Epic opened for an informing message: %v", err)
	}
	if _, err := w.take(t, "block:b", TaskTakeRequest{Seq: told}); func() bool { c, r := faultReason(err); return c != fault.FailedPrecondition || r != reasonNoTask }() {
		t.Errorf("the result of an informing message was taken over: %v", err)
	}
}

// clockWorld stops the keepers from running and freezes the clock, so that a
// test moves it itself.
func clockWorld(t *testing.T, w *keptProjects) *time.Time {
	t.Helper()
	w.procs.Wait()
	now := w.e.Now().UTC()
	w.e.Now = func() time.Time { return now }
	w.e.StartProjectKeeper = nil
	w.e.StartHubSweep = nil
	return &now
}

// tick asks the Hub for what it owes the askers after another while.
func tick(t *testing.T, w *keptProjects, now *time.Time, after time.Duration) {
	t.Helper()
	*now = (*now).Add(after)
	if _, err := w.e.returnTasks(t.Context(), w.hub); err != nil {
		t.Fatal(err)
	}
}

// An Epic that the task names and that was taken up since carries it, as one that was
// opened for it does: when the Coordinator stops, nobody is told of that task, and the
// sender of every other is. One taken before the task came carries nothing of it.
func TestAnEpicThatCarriesATaskNeedsNoCoordinator(t *testing.T) {
	for _, takenBefore := range []bool{false, true} {
		t.Run(fmt.Sprintf("taken before the task=%v", takenBefore), func(t *testing.T) {
			w, coord, asker := taskWorld(t)
			now := clockWorld(t, w)
			epic := w.open(t, coord, EpicRequest{Name: "login", For: TaskRef{None: true}})
			take := func() {
				if _, err := takeAs(t, w.e, coord.Agent.Handle, TakeRequest{Session: epic.SessionID}); err != nil {
					t.Fatalf("hub take: %v", err)
				}
			}
			if takenBefore {
				take()
				*now = (*now).Add(time.Second)
			}
			named := w.task(t, asker, "take over "+epic.SessionID+" please")
			other := w.task(t, asker, "something else entirely")
			opened := w.task(t, asker, "fix the login")
			w.open(t, coord, EpicRequest{Name: "for it", For: TaskRef{Seq: opened}})
			if !takenBefore {
				*now = (*now).Add(time.Second)
				take()
			}
			w.reads(t, coord.Agent.Handle)
			*now = (*now).Add(time.Second)
			w.stops(t, "block:a", "error")
			tick(t, w, now, time.Second)
			want := map[int64]int{named: 0, other: 1, opened: 0}
			if takenBefore {
				want[named] = 1
			}
			for seq, n := range want {
				if _, words := w.words(t, seq); len(words) != n {
					t.Errorf("hub:%d was told of %d times, want %d", seq, len(words), n)
				}
			}
		})
	}
}
