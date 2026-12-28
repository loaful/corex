package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// A reader takes no lock, so an agent may leave and be forgotten between its
// read of the leases and its read of the identities, as when two close one Epic
// at once. The lease it read has ended: the handle is no agent any more, and
// the read is no failure.
func TestAnAgentForgottenWhileItIsReadIsNoAgent(t *testing.T) {
	e := fixture(t, &fakeTerm{})
	for _, h := range []core.Handle{"codex-01", "codex-02"} {
		if err := putSeed(e.Store, seed{Handle: h, Kind: core.Codex, Server: fakeServer, BlockID: "block:" + string(h), SessionID: "session:s", AgentPID: 7, AdoptedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	leases, err := e.Store.Leases()
	if err != nil {
		t.Fatal(err)
	}
	var gone store.Lease
	for _, l := range leases {
		if l.Handle == "codex-01" {
			gone = l
		}
	}
	if ok, err := e.Store.ReleaseLease(gone.Handle, gone.Epoch, store.Departure{Reason: store.DepartEpicClosed, At: time.Now()}); err != nil || !ok {
		t.Fatalf("release: %v %v", ok, err)
	}
	if err := e.Store.ForgetIdentity(gone.Handle); err != nil {
		t.Fatal(err)
	}

	recs, err := e.agentsWith(leases)
	if err != nil {
		t.Fatalf("the list fails: %v", err)
	}
	for _, r := range recs {
		if r.Handle == gone.Handle {
			t.Errorf("a forgotten handle is listed: %+v", r)
		}
	}
	if len(recs) == 0 {
		t.Error("the other agent is not listed")
	}
	if a, ok, err := e.agentOn(gone); ok || err != nil {
		t.Errorf("the agent of the lease that ended: %+v %v %v", a, ok, err)
	}
	if _, err := e.agentForLease(gone); err == nil {
		t.Error("a caller whose lease ended passes for its agent")
	}
}

// A lease that still runs with no identity stays an error, wherever it is read.
func TestARunningLeaseWithNoIdentityIsAnError(t *testing.T) {
	e := fixture(t, &fakeTerm{})
	if err := putSeed(e.Store, seed{Handle: "codex-01", Kind: core.Codex, Server: fakeServer, BlockID: "block:1", SessionID: "session:s", AgentPID: 7, AdoptedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join(e.Paths.Home, "identities", "codex-01*.json"))
	if err != nil || len(files) != 1 {
		t.Fatalf("the identity's file: %v %v", files, err)
	}
	if err := os.Remove(files[0]); err != nil {
		t.Fatal(err)
	}
	_, listed := e.agents()
	_, _, inBlock := e.agentIn(Location{Server: fakeServer, Block: "block:1"})
	for how, err := range map[string]error{"the list": listed, "the block": inBlock} {
		if err == nil || !strings.Contains(err.Error(), "the lease of codex-01 has no identity") {
			t.Errorf("%s: %v", how, err)
		}
	}
}
