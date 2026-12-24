package main

import (
	"os"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// testAgent is an agent a test starts from: who it is, where it runs or ran.
// putAgent writes it through the store's own operations, so a fixture that
// breaks an invariant fails the test that planted it.
type testAgent struct {
	Handle         core.Handle
	Kind           core.Kind
	Role           string
	Server         string
	BlockID        string
	SessionID      string
	WindowID       string
	AgentPID       int
	AgentSessionID string
	AdoptedAt      time.Time
	FirstAdoptedAt time.Time
	DepartedAt     *time.Time
	Delegated      bool
}

func putAgent(s store.Store, a testAgent) error {
	id := store.Identity{Handle: a.Handle, Kind: a.Kind, Role: a.Role, FirstAdoptedAt: a.FirstAdoptedAt, Delegated: a.Delegated}
	if err := s.PutIdentity(id.WithSession(a.AgentSessionID)); err != nil {
		return err
	}
	l, err := s.AcquireLease(store.Lease{
		Handle:      a.Handle,
		Place:       store.Place{Server: a.Server, SessionID: a.SessionID, WindowID: a.WindowID, BlockID: a.BlockID},
		Incarnation: store.Incarnation{PID: a.AgentPID},
		AcquiredAt:  a.AdoptedAt,
	}, a.AdoptedAt)
	if err != nil || a.DepartedAt == nil {
		return err
	}
	_, err = s.ReleaseLease(a.Handle, l.Epoch, store.Departure{Reason: store.DepartSessionEnd, At: *a.DepartedAt})
	return err
}

// runInPane makes the commands the test runs those of block's pane: REX_BLOCK
// names it, and the test process is its agent's, and no other recorded
// agent's. With no block they are run outside every pane.
func runInPane(t *testing.T, s store.Store, block string) {
	t.Helper()
	leases, err := s.Leases()
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range leases {
		pid := 999999 // no process
		if block != "" && l.BlockID == block {
			pid = os.Getpid()
		}
		if l.Incarnation.PID == pid {
			continue
		}
		l.Incarnation = store.Incarnation{PID: pid}
		if _, err := s.AcquireLease(l, l.AcquiredAt); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("REX_BLOCK", block)
}

// placed is where h runs, or last ran, and whether it runs now.
func placed(s store.Store, h core.Handle) (store.Place, bool, error) {
	if l, live, err := s.LeaseOf(h); err != nil || live {
		return l.Place, live, err
	}
	id, ok, err := s.IdentityOf(h)
	if err != nil || !ok || id.LastPlacement == nil {
		return store.Place{}, false, err
	}
	return id.LastPlacement.Place, false, nil
}
