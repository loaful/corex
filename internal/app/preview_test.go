package app

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// An epic close dry run needs no words, changes nothing, and names what the
// close then changes: the agents it parks and the links it removes.
func TestClosePreviewNamesWhatTheCloseChanges(t *testing.T) {
	e, term, loc := closeWorld(t)
	before := settledState(t, e)
	prev, err := closeEpic(e, loc, CloseRequest{Session: "session:epic", DryRun: true})
	if err != nil || !prev.DryRun || prev.Would == nil {
		t.Fatalf("a preview without --asked: %+v %v", prev, err)
	}
	sameState(t, "epic close --dry-run", before, stateFiles(t, e))
	if len(term.killed) != 0 || len(term.closed) != 0 {
		t.Errorf("the preview killed %v closed %v", term.killed, term.closed)
	}
	if len(prev.Would.Park) != 3 || len(prev.Would.Unlink) != 1 || prev.Would.Unlink[0].Epic.SessionID != "session:epic" {
		t.Errorf("preview %+v", prev.Would)
	}
	if _, err := closeEpic(e, loc, CloseRequest{Session: "session:epic"}); err == nil {
		t.Fatal("a close without --asked passed")
	}
	res, err := closeEpic(e, loc, CloseRequest{Session: "session:epic", Asked: "close it"})
	if err != nil || !res.Unlinked {
		t.Fatalf("close: %+v %v", res, err)
	}
	want, got := slices.Clone(res.Parked), slices.Clone(prev.Would.Park)
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(want, got) {
		t.Errorf("the preview named %v; the close parked %v", got, want)
	}
}

// The open worktree slot of an Epic is the one its close preview names, with
// how its release would go: here, with no git-slot to ask, unknown, so the
// preview is a forced close's (an unforced one is refused, as the close is).
func TestClosePreviewNamesTheSlot(t *testing.T) {
	e, _, loc := closeWorld(t)
	if err := e.Store.PutSlotAcquisition(store.SlotAcquisition{ID: "acq-1", State: store.AcqHeld, Repo: "/r", Slot: "slot-02", Path: "/r.slots/slot-02",
		Branch: "epic/x", Base: "main", Lease: "l1", SessionID: "session:epic"}); err != nil {
		t.Fatal(err)
	}
	if _, err := closeEpic(e, loc, CloseRequest{Session: "session:epic", DryRun: true}); !hasReason(err, "worktree_unchecked") {
		t.Fatalf("the unforced preview: %v", err)
	}
	prev, err := closeEpic(e, loc, CloseRequest{Session: "session:epic", DryRun: true, Force: true})
	if err != nil || prev.Would == nil || prev.Would.Slot == nil || prev.Would.Slot.Slot != "slot-02" || prev.Would.Slot.Next == "" ||
		prev.Would.SlotRelease == nil || prev.Would.SlotRelease.Outcome != store.AcqUncertain {
		t.Fatalf("preview %+v %v", prev.Would, err)
	}
	if a, _, _ := e.Store.SlotAcquisition("acq-1"); a.State != store.AcqHeld {
		t.Errorf("the preview released the slot: %+v", a)
	}
}

// A collect plan is what the collect then does: an agent whose block is
// gone is planned for parking, then parked; past its reservation it is
// planned to be forgotten, then forgotten.
func TestCollectPlanIsWhatCollectDoes(t *testing.T) {
	term := &fakeTerm{}
	e := realAmqEnv(t, term)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := e.Adopt(ctx, Location{Block: block}, core.Codex, HookInput{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = e.AMQ.RetireHandle(context.Background(), e.Paths.Root(), "codex-01") })
	if plan, err := e.PlanCollect(ctx); err != nil || len(plan.Park)+len(plan.Finish)+len(plan.Forget) != 0 {
		t.Fatalf("a live agent: %+v %v", plan, err)
	}

	term.gone = true
	before := settledState(t, e)
	plan, err := e.PlanCollect(ctx)
	if err != nil || len(plan.Park) != 1 || plan.Park[0].Handle != "codex-01" || plan.Park[0].Reason == "" {
		t.Fatalf("a gone agent: %+v %v", plan, err)
	}
	sameState(t, "PlanCollect", before, stateFiles(t, e))
	if rec, _, _ := e.agentAt(block); !rec.Live() {
		t.Fatal("the plan parked the agent")
	}
	if err := e.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	rec, _, _ := e.agentAt(block)
	if rec.Live() || rec.departure() == nil || rec.departure().DepartReason != plan.Park[0].Reason {
		t.Fatalf("collect did not park as planned: %+v", rec)
	}

	e.Now = func() time.Time { return time.Now().Add(ReserveFor + time.Hour) }
	if plan, err = e.PlanCollect(ctx); err != nil || !slices.Equal(plan.Forget, []core.Handle{"codex-01"}) || len(plan.Park) != 0 {
		t.Fatalf("past its reservation: %+v %v", plan, err)
	}
	if err := e.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := e.agentAt(block); ok {
		t.Error("collect did not forget as planned")
	}
}

// An amend dry run needs neither an op id nor anything to propose, keeps
// nothing, and names the grant head a proposal would be made on, which
// the proposal then records.
func TestAmendPreviewNamesTheGrantHead(t *testing.T) {
	e, hub, _ := amendWorld(t)
	prev, err := e.ProposeAmendment(context.Background(), userEnv, AmendRequest{Session: "session:e", DryRun: true})
	if err != nil || !prev.DryRun || prev.BaseRevision != 1 || prev.BaseGrantSHA256 == "" || prev.AmID != "" {
		t.Fatalf("an empty dry run: %+v %v", prev, err)
	}
	if x, _ := e.Store.HubInbox(hub); len(x) != 0 {
		t.Fatalf("the dry run kept %+v", x)
	}
	if _, err := e.ProposeAmendment(context.Background(), userEnv, AmendRequest{Session: "session:e"}); err == nil {
		t.Fatal("an empty proposal passed")
	}
	res := proposeOK(t, e, userEnv, AmendRequest{Session: "session:e", Asked: "also cover logout"})
	if res.BaseGrantSHA256 != prev.BaseGrantSHA256 {
		t.Errorf("proposed on %s, previewed %s", res.BaseGrantSHA256, prev.BaseGrantSHA256)
	}
}

// A close of an Epic closed already still releases its worktree slot, so
// its dry run names the slot, with an op id (a replay) or without.
func TestClosePreviewOfAClosedEpicNamesItsSlot(t *testing.T) {
	e, _, loc := closeWorld(t)
	if _, err := closeEpic(e, loc, CloseRequest{Session: "session:epic", Asked: "close it", OpID: "op-close"}); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.PutSlotAcquisition(store.SlotAcquisition{ID: "acq-1", State: store.AcqKept, Repo: "/r", Slot: "slot-02", Path: "/r.slots/slot-02",
		Branch: "epic/x", Base: "main", Lease: "l1", Reason: "dirty", SessionID: "session:epic"}); err != nil {
		t.Fatal(err)
	}
	before := settledState(t, e)
	for _, opID := range []string{"", "op-close"} {
		prev, err := closeEpic(e, loc, CloseRequest{Session: "session:epic", OpID: opID, DryRun: true})
		if err != nil || prev.Would == nil || prev.Would.Slot == nil || prev.Would.Slot.Slot != "slot-02" || len(prev.Would.Park) != 0 {
			t.Errorf("op id %q: %+v %v", opID, prev, err)
		}
	}
	sameState(t, "a closed Epic's close --dry-run", before, stateFiles(t, e))
}
