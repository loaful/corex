package app

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// An informing-only message asks for no answer: it is not listed as unanswered,
// starts no ten-minute clock, and opens no Coordinator; its sender is told
// nothing late and the user's desktop is not shown it.
func TestAnInformingMessageAsksNothing(t *testing.T) {
	w, _, asker := taskWorld(t)
	shown := len(w.shownNow())
	w.e.timings.taskFor, w.e.timings.keeperEnds = 400*time.Millisecond, false
	told := w.send(t, asker, ProjectSendRequest{Project: "alpha", Body: "ready to start", Informs: true}).Seq
	if got := w.unanswered(t, "alpha"); slices.Contains(got, told) {
		t.Errorf("an informing message is listed as unanswered: %v", got)
	}
	if _, notice := startHook(t, w.e, w.term, "block:a", "s1"); strings.Contains(notice, "ready to start") {
		t.Errorf("an informing message is in the Coordinator's start notice:\n%s", notice)
	}
	w.procs.Wait()
	for range 2 {
		_ = w.e.HubSweep(t.Context(), w.key())
	}
	if _, words := w.words(t, told); len(words) != 0 {
		t.Errorf("an informing message was told of %d times late", len(words))
	}
	if got := w.shownNow(); len(got) != shown {
		t.Errorf("an informing message showed on the desktop: %q", got)
	}
	if got := hubRings(t, w.e, asker.Agent.Handle); got != 0 {
		t.Errorf("the sender was rung %d times for an informing message", got)
	}
}

// clockWorld stops the keepers from running and freezes the clock, so that a
// test moves it past a task's window itself.
func clockWorld(t *testing.T, w *keptProjects) *time.Time {
	t.Helper()
	now := w.e.Now().UTC()
	w.e.Now = func() time.Time { return now }
	w.e.StartProjectKeeper = nil
	w.e.StartHubSweep = nil
	return &now
}

// tick asks the Hub for what it owes the askers now, past every task's window.
func tick(t *testing.T, w *keptProjects, now *time.Time, past time.Duration) {
	t.Helper()
	*now = now.Add(past)
	if _, err := w.e.returnTasks(t.Context(), w.hub); err != nil {
		t.Fatal(err)
	}
}

// Taking an Epic of the project over stops the clock of a task that came before
// it; one taken before the task came leaves the clock running.
func TestTakingAnEpicOfTheProjectStopsTheTaskClock(t *testing.T) {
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
			seq := w.task(t, asker, "fix the login")
			if !takenBefore {
				*now = (*now).Add(time.Second)
				take()
			}
			tick(t, w, now, 11*time.Minute)
			_, words := w.words(t, seq)
			if takenBefore && len(words) != 1 {
				t.Errorf("a task no Epic was taken up for was told %d times, want once late", len(words))
			}
			if !takenBefore && len(words) != 0 {
				t.Errorf("taking an Epic of the project over did not stop the clock: %d words", len(words))
			}
		})
	}
}

// Opening an Epic for a task stops its clock too: the task is not told late
// while that Epic goes on.
func TestOpeningAnEpicForATaskStopsTheTaskClock(t *testing.T) {
	w, coord, asker := taskWorld(t)
	now := clockWorld(t, w)
	seq := w.task(t, asker, "fix the login")
	w.open(t, coord, EpicRequest{Name: "login", For: TaskRef{Seq: seq}})
	tick(t, w, now, 11*time.Minute)
	if _, words := w.words(t, seq); len(words) != 0 {
		t.Errorf("an Epic opened for the task left the clock running: %d words", len(words))
	}
}
