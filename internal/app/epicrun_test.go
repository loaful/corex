package app

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
)

// A fresh open is in the projection from its first commit: the snapshot of its
// Hub holds it, with its lifecycle and a revision, and a change of it is in
// the Hub's journal for a subscriber to take.
func TestAFreshOpenIsInTheProjection(t *testing.T) {
	e, _, loc, goal := openEpicWorld(t)
	dir := filepath.Dir(goal)
	hubDir := physical(t, t.TempDir())
	putHub(t, e, "session:me", core.NewHubKey(fakeServer, hubDir))
	me := seedOf(recordOf(t, e, "claude-01"))
	me.Cwd = hubDir
	put(t, e, me)
	adoptPane(t, e, "block:epic-1-1", "claude-03", implementerRole)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	op := mustResolveOperator(t, e, locEnv(loc))
	res, err := e.OpenEpicFor(ctx, op, EpicRequest{Name: "login revamp", Dir: dir, Goal: goal})
	if err != nil {
		t.Fatal(err)
	}
	hub, err := e.epicHub(res.SessionID)
	if err != nil || hub.Dir() != hubDir {
		t.Fatalf("the Epic's hub: %v %v", hub, err)
	}
	user := fromUser(e)
	list, err := user.EpicStates(ctx, userEnv, EpicStateRequest{All: true, Hub: hub.Dir()})
	if err != nil {
		t.Fatal(err)
	}
	if list.Total != 1 || list.Items[0].SessionID != res.SessionID || list.Items[0].Lifecycle == nil || list.Items[0].StateSeq == 0 {
		t.Fatalf("the snapshot of a freshly opened Epic: %+v", list)
	}
	w, err := user.WatchHub(ctx, userEnv, HubWatchRequest{Hub: hub.Dir(), Since: 0})
	if err != nil {
		t.Fatal(err)
	}
	last := w.Changes[len(w.Changes)-1]
	if len(w.Changes) < 1 || w.Changes[0].Event != epicEventStarted || last.Session != res.SessionID || last.Event != epicEventOpened || last.Rev != list.Items[0].StateSeq {
		t.Fatalf("the journal of a fresh open: %+v", w)
	}
}

// A stop and the message that resumes the Epic are changes of the projection:
// the snapshot says the Epic stopped at a new revision, and the journal holds
// a change for each, so a subscriber following the change stream is never
// behind the snapshot.
func TestAStopAndItsResumeAreChangesOfTheProjection(t *testing.T) {
	e, _, key, hub := askWorld(t)
	ctx := context.Background()
	user := fromUser(e)
	op := mustResolveOperator(t, user, userEnv)
	if _, err := e.AskUser(ctx, leadShell, AskRequest{Question: "Which database?"}); err != nil {
		t.Fatal(err)
	}
	before, err := user.EpicStates(ctx, userEnv, EpicStateRequest{Hub: hub, Session: key.SessionID})
	if err != nil || before.Total != 1 || before.Items[0].Stopped {
		t.Fatalf("the projection before the stop: %+v %v", before, err)
	}
	if _, err := e.StopEpicFor(ctx, op, StopRequest{Session: key.SessionID, Hub: hub}); err != nil {
		t.Fatal(err)
	}
	stopped, err := e.EpicStateOf(key.SessionID)
	if err != nil || !stopped.Stopped || stopped.StateSeq <= before.Items[0].StateSeq {
		t.Fatalf("the projection after the stop: %+v %v", stopped, err)
	}
	w, err := user.WatchHub(ctx, userEnv, HubWatchRequest{Hub: hub, Since: before.Cursor})
	if err != nil {
		t.Fatal(err)
	}
	if len(w.Changes) != 1 || w.Changes[0].Event != epicEventStopped || w.Changes[0].Rev != stopped.StateSeq {
		t.Fatalf("the journal after the stop: %+v", w)
	}
	if _, err := user.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, Session: key.SessionID, Body: "go on"}); err != nil {
		t.Fatal(err)
	}
	resumed, err := e.EpicStateOf(key.SessionID)
	if err != nil || resumed.Stopped || resumed.StateSeq <= stopped.StateSeq {
		t.Fatalf("the projection after the message: %+v %v", resumed, err)
	}
	w, err = user.WatchHub(ctx, userEnv, HubWatchRequest{Hub: hub, Since: w.NextCursor})
	if err != nil {
		t.Fatal(err)
	}
	if len(w.Changes) != 1 || w.Changes[0].Event != epicEventResumed || w.Changes[0].Rev != resumed.StateSeq {
		t.Fatalf("the journal after the message: %+v", w)
	}
}

// The close of an Epic is a change of its Hub's journal: a subscriber reading
// the stream learns the Epic left the Hub, and the snapshot no longer holds it.
func TestACloseIsAChangeOfTheProjection(t *testing.T) {
	e, _, key, hub := askWorld(t)
	ctx := context.Background()
	user := fromUser(e)
	op := mustResolveOperator(t, user, userEnv)
	if _, err := e.AskUser(ctx, leadShell, AskRequest{Question: "Which database?"}); err != nil {
		t.Fatal(err)
	}
	before, err := user.EpicStates(ctx, userEnv, EpicStateRequest{Hub: hub, Session: key.SessionID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.CloseEpicFor(ctx, op, CloseRequest{Session: key.SessionID, Hub: hub, Force: true, Asked: "close the test Epic"}); err != nil {
		t.Fatal(err)
	}
	w, err := user.WatchHub(ctx, userEnv, HubWatchRequest{Hub: hub, Since: before.Cursor})
	if err != nil {
		t.Fatal(err)
	}
	i := -1
	for j, c := range w.Changes {
		if c.Session == key.SessionID && c.Event == epicEventClosed {
			i = j
		}
	}
	if i < 0 || w.Changes[i].Kind != "remove" {
		t.Fatalf("the journal after the close: %+v", w)
	}
	list, err := user.EpicStates(ctx, userEnv, EpicStateRequest{All: true, Hub: hub})
	if err != nil {
		t.Fatal(err)
	}
	if list.Total != 0 {
		t.Fatalf("the snapshot after the close holds the closed Epic: %+v", list)
	}
}
