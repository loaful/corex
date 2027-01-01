package app

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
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

// A hand-back recorded in the lifecycle is a change of the projection: the
// snapshot shows the lifecycle with the hand-back, at a new revision, and the
// journal holds the change.
func TestAHandBackIsAChangeOfTheProjection(t *testing.T) {
	e, _, key, hub := askWorld(t)
	ctx := context.Background()
	user := fromUser(e)
	if _, _, err := e.RecordHandBackWith(ctx, Location{Block: "block:lead"}, HandBackRequest{Body: "Done."}); err != nil {
		t.Fatal(err)
	}
	st, _, err := e.Store.EpicStateOf(key.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if st.Lifecycle == nil || len(st.Lifecycle.HandBacks) != 1 || st.StateSeq == 0 {
		t.Fatalf("the projection after the hand-back: %+v", st)
	}
	list, err := user.EpicStates(ctx, userEnv, EpicStateRequest{All: true, Hub: hub})
	if err != nil || list.Total != 1 || list.Items[0].Lifecycle == nil || len(list.Items[0].Lifecycle.HandBacks) != 1 {
		t.Fatalf("the snapshot after the hand-back: %+v %v", list, err)
	}
	w, err := user.WatchHub(ctx, userEnv, HubWatchRequest{Hub: hub, Since: 0})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range w.Changes {
		if c.Session == key.SessionID && c.Event == epicEventHanded && c.Rev > 0 {
			found = true
		}
	}
	if !found {
		t.Fatalf("the journal after the hand-back: %+v", w)
	}
}

// A close whose projection failed after the lifecycle tombstone was written
// is made good when the same close is retried: the retry commits the removal
// and the journal holds it, so a subscriber is never left with the Epic.
func TestACloseWhoseProjectionFailedIsMadeGoodOnItsRetry(t *testing.T) {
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
	dir := e.Paths.SessionDir(key.SessionID)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	req := CloseRequest{Session: key.SessionID, Hub: hub, Force: true, Asked: "close the test Epic", OpID: "close-1"}
	if _, err := e.CloseEpicFor(ctx, op, req); err == nil {
		t.Fatal("the close reported success while the projection could not commit")
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := e.CloseEpicFor(ctx, op, req); err != nil {
		t.Fatalf("the retry of the close: %v", err)
	}
	w, err := user.WatchHub(ctx, userEnv, HubWatchRequest{Hub: hub, Since: before.Cursor})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range w.Changes {
		if c.Session == key.SessionID && c.Event == epicEventClosed && c.Kind == "remove" {
			found = true
		}
	}
	if !found {
		t.Fatalf("the journal after the retried close: %+v", w)
	}
	list, err := user.EpicStates(ctx, userEnv, EpicStateRequest{All: true, Hub: hub})
	if err != nil {
		t.Fatal(err)
	}
	if list.Total != 0 {
		t.Fatalf("the snapshot after the retried close holds the closed Epic: %+v", list)
	}
}

// A stop whose end the latch recorded but the projection did not (a state
// commit that failed after the latch was cleared) is reconciled by the Hub's
// sweep: the projection ends the stop and the journal holds the resume, so a
// subscriber reading the stop never sees a stop that is gone.
func TestAStopEndedWithoutItsProjectionIsReconciledByTheSweep(t *testing.T) {
	e, _, key, hub := askWorld(t)
	ctx := context.Background()
	user := fromUser(e)
	op := mustResolveOperator(t, user, userEnv)
	if _, err := e.AskUser(ctx, leadShell, AskRequest{Question: "Which database?"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.StopEpicFor(ctx, op, StopRequest{Session: key.SessionID, Hub: hub}); err != nil {
		t.Fatal(err)
	}
	stopped, err := e.EpicStateOf(key.SessionID)
	if err != nil || !stopped.Stopped {
		t.Fatalf("the projection after the stop: %+v %v", stopped, err)
	}
	// The latch is cleared; the projection still says stopped.
	if err := e.Store.EndEpicStop(ctx, key.SessionID, store.StopClearer{Agent: "claude-01"}, e.Now()); err != nil {
		t.Fatal(err)
	}
	if err := e.sweepHub(ctx, core.NewHubKey(fakeServer, hub), nil); err != nil {
		t.Fatalf("the sweep: %v", err)
	}
	after, err := e.EpicStateOf(key.SessionID)
	if err != nil || after.Stopped || after.StateSeq <= stopped.StateSeq {
		t.Fatalf("the projection after the sweep: %+v %v", after, err)
	}
	w, err := user.WatchHub(ctx, userEnv, HubWatchRequest{Hub: hub, Since: stopped.StateSeq})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range w.Changes {
		if c.Session == key.SessionID && c.Event == epicEventResumed && c.Rev == after.StateSeq {
			found = true
		}
	}
	if !found {
		t.Fatalf("the journal after the sweep: %+v", w)
	}
}

// A sweep that read the lifecycle before a close committed never writes the
// older lifecycle over the newer record: the projection is committed from the
// lifecycle the store holds at the commit, so the close stands and no change
// of the Epic is noted after its removal.
func TestTheSweepCannotRegressACompletedClose(t *testing.T) {
	e, _, key, hub := askWorld(t)
	ctx := context.Background()
	user := fromUser(e)
	op := mustResolveOperator(t, user, userEnv)
	if _, err := e.AskUser(ctx, leadShell, AskRequest{Question: "Which database?"}); err != nil {
		t.Fatal(err)
	}
	clock := e.Now
	fired := false
	e.Now = func() time.Time {
		if !fired {
			fired = true
			e.Now = clock
			// The close commits between the sweep's read of the lifecycles
			// and its projection of the Epic.
			if _, err := e.CloseEpicFor(ctx, op, CloseRequest{Session: key.SessionID, Hub: hub, Force: true, Asked: "close the test Epic"}); err != nil {
				t.Errorf("the close: %v", err)
			}
		}
		return clock()
	}
	e.reconcileProjection(ctx, core.NewHubKey(fakeServer, hub))
	if !fired {
		t.Fatal("the close did not run at the sweep's clock")
	}
	st, _, err := e.Store.EpicStateOf(key.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if st.Lifecycle == nil || st.Lifecycle.State != store.EpicClosed {
		t.Fatalf("the projection after the sweep: %+v", st.Lifecycle)
	}
	entries, _, _, err := e.Store.JournalSince(hub, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	closed := -1
	for i, c := range entries {
		if c.Session == key.SessionID && c.Event == epicEventClosed && c.Kind == "remove" {
			closed = i
		}
	}
	if closed < 0 {
		t.Fatalf("the journal holds no removal: %+v", entries)
	}
	for _, c := range entries[closed+1:] {
		if c.Session == key.SessionID {
			t.Fatalf("the journal notes the Epic after its removal: %+v", entries)
		}
	}
}

// A close that wrote its tombstone and died before its projection commits the
// interventions it ends and its removal together when the same close is
// retried: the question it ended is resolved, at the removal's revision.
func TestACloseRetryResolvesItsInterventions(t *testing.T) {
	e, _, key, hub := askWorld(t)
	ctx := context.Background()
	user := fromUser(e)
	op := mustResolveOperator(t, user, userEnv)
	if _, err := e.AskUser(ctx, leadShell, AskRequest{Question: "Which database?"}); err != nil {
		t.Fatal(err)
	}
	path := e.Paths.StatePath(key.SessionID)
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
	req := CloseRequest{Session: key.SessionID, Hub: hub, Force: true, Asked: "close the test Epic", OpID: "close-1"}
	if _, err := e.CloseEpicFor(ctx, op, req); err == nil {
		t.Fatal("the close reported success while its projection could not commit")
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if lc, ok, err := e.Store.EpicLifecycle(key.SessionID); err != nil || !ok || lc.State != store.EpicClosed {
		t.Fatalf("the lifecycle the failed close left: %+v %v %v", lc, ok, err)
	}
	if _, err := e.CloseEpicFor(ctx, op, req); err != nil {
		t.Fatalf("the retry of the close: %v", err)
	}
	st, _, err := e.Store.EpicStateOf(key.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	entries, _, _, err := e.Store.HubInboxIn(ctx, hub, store.HubInboxQuery{Epic: key.SessionID})
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(entries, func(x store.HubInboxEntry) bool { return x.Subject == attentionQuestion })
	if i < 0 {
		t.Fatalf("the question row is gone: %+v", entries)
	}
	src := sourceOfRow(t, entries[i])
	it := st.Intervention(InterventionID(store.InterventionLeadQuestion, src.Key()))
	if it == nil || it.Status != store.InterventionResolved || it.ResolvedReason != resolveClosed {
		t.Fatalf("the question after the retried close: %+v", it)
	}
	if st.Lifecycle == nil || st.Lifecycle.State != store.EpicClosed {
		t.Fatalf("the lifecycle after the retried close: %+v", st.Lifecycle)
	}
}

// A stop whose projection failed while the Epic lived is no change after the
// Epic's removal: the sweep that reconciles a closed Epic leaves its record
// and its Hub journal as the close left them, and the stop latch stays where
// the stop wrote it.
func TestNoStopUpsertAfterTheEpicIsRemoved(t *testing.T) {
	e, _, key, hub := askWorld(t)
	ctx := context.Background()
	user := fromUser(e)
	op := mustResolveOperator(t, user, userEnv)
	if _, err := e.AskUser(ctx, leadShell, AskRequest{Question: "Which database?"}); err != nil {
		t.Fatal(err)
	}
	path := e.Paths.StatePath(key.SessionID)
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
	if _, err := e.StopEpicFor(ctx, op, StopRequest{Session: key.SessionID, Hub: hub}); err == nil {
		t.Fatal("the stop reported success while its projection could not commit")
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, stands, err := e.Store.EpicStop(key.SessionID); err != nil || !stands {
		t.Fatalf("the stop latch the failed projection left: %v %v", stands, err)
	}
	if _, err := e.CloseEpicFor(ctx, op, CloseRequest{Session: key.SessionID, Hub: hub, Force: true, Asked: "close the test Epic"}); err != nil {
		t.Fatalf("the close: %v", err)
	}
	entries, cursor, _, err := e.Store.JournalSince(hub, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	e.sweepHub(ctx, core.NewHubKey(fakeServer, hub), nil)
	after, _, _, err := e.Store.JournalSince(hub, cursor, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != 0 {
		t.Fatalf("the sweep noted the removed Epic: %+v (before: %+v)", after, entries)
	}
	st, _, err := e.Store.EpicStateOf(key.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if st.Stopped != nil || st.Lifecycle == nil || st.Lifecycle.State != store.EpicClosed {
		t.Fatalf("the record after the sweep: %+v", st)
	}
}

// A stop set and cleared again before either was projected leaves the record
// behind the latch: the projection commits the durable epoch of the clear
// even though the shape the record holds — not stopped — is the one the latch
// has, so no recovery leaves stop_epoch behind a stop-and-clear it never saw.
func TestAStopClearedBeforeItWasProjectedLeavesItsEpochProjected(t *testing.T) {
	e, _, key, _ := askWorld(t)
	ctx := context.Background()
	if _, err := e.AskUser(ctx, leadShell, AskRequest{Question: "Which database?"}); err != nil {
		t.Fatal(err)
	}
	before, ok, err := e.Store.EpicStateOf(key.SessionID)
	if err != nil || !ok {
		t.Fatalf("the state before the stop: %v %v", ok, err)
	}
	now := e.Now().UTC()
	if err := e.Store.PutEpicStop(store.EpicStop{SessionID: key.SessionID, By: "claude-01", At: now}); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.EndEpicStop(ctx, key.SessionID, store.StopClearer{Agent: "claude-01"}, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	end, has, err := e.Store.EpicStopEnd(key.SessionID)
	if err != nil || !has || end.Epoch == 0 {
		t.Fatalf("the durable clear: %+v %v", end, err)
	}
	if err := e.projectStop(ctx, key.SessionID, now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	after, ok, err := e.Store.EpicStateOf(key.SessionID)
	if err != nil || !ok || after.Stopped != nil || after.StopEpoch != end.Epoch || after.StateSeq <= before.StateSeq {
		t.Fatalf("the projection after the stop and its clear: %+v (durable epoch %d) %v %v", after, end.Epoch, ok, err)
	}
}
