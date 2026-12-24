package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// afterReserve moves e's clock past the reservation of a departure made now.
func afterReserve(e *Env) {
	later := time.Now().Add(ReserveFor + time.Hour)
	e.Now = func() time.Time { return later }
}

// unfinishedPeerDeparture leaves a reviewer departed from the lead's session
// with its notice to the lead unsent (amq's send fails while the returned
// file exists).
func unfinishedPeerDeparture(t *testing.T, e *Env) (peer agent, fail string) {
	t.Helper()
	fail = filepath.Join(t.TempDir(), "fail")
	if err := os.WriteFile(fail, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	windowAgent(t, *e, "claude-orch-01", core.Claude, implementerRole)
	putLead(t, *e, "session:s", "claude-orch-01")
	peer = windowAgent(t, *e, "codex-reviewer-01", core.Codex, "reviewer")
	amqThat(t, e, fail, `*" send "*`)
	if err := e.park(context.Background(), peer, store.DepartSessionEnd); err != nil {
		t.Fatal(err)
	}
	if r := recordNamed(t, *e, peer.Handle); r.Live() || r.unfinished() != departing {
		t.Fatalf("setup: live=%v unfinished=%q", r.Live(), r.unfinished())
	}
	return peer, fail
}

// A departure still owing its notice when its reservation runs out is
// finished first: the lead hears of it once, and only then is the handle
// forgotten.
func TestAnExpiredUnfinishedDepartureDeliversItsNoticeOnceThenIsForgotten(t *testing.T) {
	e := realAmqEnv(t, &fakeTerm{})
	ctx := context.Background()
	peer, fail := unfinishedPeerDeparture(t, &e)
	if err := os.Remove(fail); err != nil {
		t.Fatal(err)
	}
	afterReserve(&e)
	if err := e.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	if n := unreadOf(t, e, "claude-orch-01"); n != 1 {
		t.Fatalf("the lead got %d notices of the expired departure, want 1", n)
	}
	if hasIdentity(e, peer.Handle) {
		t.Fatal("a finished departure past its reservation was kept")
	}
	if err := e.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	if n := unreadOf(t, e, "claude-orch-01"); n != 1 {
		t.Fatalf("the forgotten departure was told again: %d notices", n)
	}
}

// A departure that cannot be finished keeps its record past its
// reservation, so its notice is still owed; it is finished and forgotten
// once the finish succeeds.
func TestAFailingFinishKeepsTheRecord(t *testing.T) {
	e := realAmqEnv(t, &fakeTerm{})
	ctx := context.Background()
	peer, fail := unfinishedPeerDeparture(t, &e)
	afterReserve(&e)
	for range 2 {
		if err := e.Collect(ctx); err == nil {
			t.Fatal("collection hid that the departure is still unfinished")
		}
		if r, ok, _ := e.agentOf(peer.Handle); !ok || r.unfinished() != departing {
			t.Fatalf("a departure whose finish failed was not kept unfinished: ok=%v", ok)
		}
	}
	if n := unreadOf(t, e, "claude-orch-01"); n != 0 {
		t.Fatalf("setup: %d notices arrived while send failed", n)
	}
	if err := os.Remove(fail); err != nil {
		t.Fatal(err)
	}
	if err := e.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	if n := unreadOf(t, e, "claude-orch-01"); n != 1 || hasIdentity(e, peer.Handle) {
		t.Fatalf("after the finish succeeded: %d notices, identity kept=%v; want 1 and forgotten", n, hasIdentity(e, peer.Handle))
	}
}

// The waker of a departure left unfinished (a close killed after it
// released the lease and before it finished the departure) is retired
// before its handle is forgotten, however long the departure waited: once
// the identity is gone nothing would retire it.
func TestAnExpiredUnfinishedDepartureRetiresItsWakerBeforeItIsForgotten(t *testing.T) {
	e := realAmqEnv(t, &fakeTerm{})
	ctx := context.Background()
	if _, err := e.Adopt(ctx, Location{Block: block}, core.Codex, HookInput{SessionID: "s1"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = e.AMQ.RetireHandle(context.Background(), e.Paths.Root(), "codex-01") })
	unlock, err := e.Store.LockLifecycle(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.departQuietly(recordOf(t, e, "codex-01"), store.DepartEpicClosed)
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	if p := recordOf(t, e, "codex-01").departure(); p == nil || !p.Unfinished || !wakerLive(t, e, "codex-01") {
		t.Fatalf("setup: the departure %+v, waker live=%v; want unfinished with its waker", p, wakerLive(t, e, "codex-01"))
	}
	afterReserve(&e)
	if err := e.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	if wakerLive(t, e, "codex-01") {
		t.Fatal("the expired departure's waker survived collection")
	}
	if hasIdentity(e, "codex-01") {
		t.Fatal("a finished departure past its reservation was kept")
	}
}

// A handle resumed after collection read its expired departure owes
// nothing for it: no notice goes out, and the resumed agent is neither
// finished nor forgotten.
func TestAConcurrentResumeOwesNothing(t *testing.T) {
	e := realAmqEnv(t, &fakeTerm{})
	ctx := context.Background()
	peer, fail := unfinishedPeerDeparture(t, &e)
	if err := os.Remove(fail); err != nil {
		t.Fatal(err)
	}
	afterReserve(&e)
	stale := recordNamed(t, e, peer.Handle)
	// The handle is taken back between collection's read and its finish.
	resumed := windowAgent(t, e, peer.Handle, core.Codex, "reviewer")
	if !resumed.Live() {
		t.Fatal("setup: the handle was not resumed")
	}
	if _, err := e.collectOne(ctx, stale); err != nil {
		t.Fatal(err)
	}
	if n := unreadOf(t, e, "claude-orch-01"); n != 0 {
		t.Fatalf("a resumed handle's old departure was told: %d notices", n)
	}
	if r, ok, _ := e.agentOf(peer.Handle); !ok || !r.Live() {
		t.Fatalf("the resumed agent was forgotten or parked: ok=%v", ok)
	}
}
