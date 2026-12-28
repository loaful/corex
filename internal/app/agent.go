package app

import (
	"fmt"
	"slices"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// agent is one handle as a decision reads it: its Identity, and its Lease
// while its agent runs. Place is where the agent runs (its lease's) or last
// ran (its last placement's). An agent is read, never written back: every
// change goes through the store's operations (PutIdentity, AcquireLease,
// ReleaseLease, Moved), which hold the invariants.
type agent struct {
	store.Identity
	store.Place
	lease *store.Lease
}

// runsAs reports whether a's agent process runs as session: its current
// session, and for agy also an earlier conversation of its own that a hook
// adopted. One agy process keeps several conversations open (Agent View):
// each one's SessionStart makes it current, and going back to an earlier
// one fires none, so that one still runs in the process while another is
// current. An agy subagent is never adopted (agySubagent), so it is none of
// them. It says nothing about which process asks: callers still check that
// the command runs under a's (callerUnderAncestors).
func (a agent) runsAs(session string) bool {
	if session == "" {
		return false
	}
	return a.Session() == session || a.Kind == core.Agy && slices.Contains(a.Sessions, session)
}

func newAgent(id store.Identity, l *store.Lease) agent {
	a := agent{Identity: id, lease: l}
	switch {
	case l != nil:
		a.Place = l.Place
	case id.LastPlacement != nil:
		a.Place = id.LastPlacement.Place
	}
	return a
}

// sessionKey is the Rex session the agent was last recorded in, with its
// server: session ids are only unique on one server.
func (a agent) sessionKey() core.SessionKey {
	return core.SessionKey{Server: a.Server, SessionID: a.SessionID}
}

// pane is where the agent runs, or was when it left.
func (a agent) pane() Location { return Location{Server: a.Server, Block: a.BlockID} }

// Live reports whether the agent runs: its handle holds a lease.
func (a agent) Live() bool { return a.lease != nil }

// Adopted reports whether the agent finished adoption: its waker was started
// and it was told who it is. A live agent that has not has a mailbox, and no more;
// a handle never placed (its adoption died before its lease) has not either.
func (a agent) Adopted() bool { return a.lease != nil && !a.lease.Adopting }

// pid is the process the agent runs as; 0 when it is not running.
func (a agent) pid() int {
	if a.lease == nil {
		return 0
	}
	return a.lease.Incarnation.PID
}

// adoptedAt is when its current lease, else its last one, was acquired.
func (a agent) adoptedAt() time.Time {
	switch {
	case a.lease != nil:
		return a.lease.AcquiredAt
	case a.LastPlacement != nil:
		return a.LastPlacement.AcquiredAt
	}
	return time.Time{}
}

// departure is how the agent's last lease ended; nil while it runs.
func (a agent) departure() *store.Placement {
	if a.lease != nil {
		return nil
	}
	return a.LastPlacement
}

// departedAt is when the agent left; nil while it runs.
func (a agent) departedAt() *time.Time {
	if p := a.departure(); p != nil {
		at := p.DepartedAt
		return &at
	}
	return nil
}

// departReason is why the agent left; "" while it runs.
func (a agent) departReason() string {
	if p := a.departure(); p != nil {
		return p.DepartReason
	}
	return ""
}

// InitialAdoptedAt is when the handle was first adopted, preserved across
// resumes so tab-ownership order stays monotonic.
func (a agent) InitialAdoptedAt() time.Time {
	if !a.FirstAdoptedAt.IsZero() {
		return a.FirstAdoptedAt
	}
	return a.adoptedAt()
}

// agents lists every handle, sorted by handle, with its lease. A lease that
// runs without an identity is an error: nothing could say whose agent it is.
func (e Env) agents() ([]agent, error) {
	leases, err := e.Store.Leases()
	if err != nil {
		return nil, err
	}
	return e.agentsWith(leases)
}

// agentsWith is agents with the leases already read. They are read first:
// every writer creates an identity before its lease, so an adoption that a
// reader with no lock races never shows it a lease alone. A departure does,
// when its handle is forgotten before the identities are read: that lease has
// ended (orphaned), and its handle is no agent any more.
func (e Env) agentsWith(leases []store.Lease) ([]agent, error) {
	ids, err := e.Store.Identities()
	if err != nil {
		return nil, err
	}
	byHandle := make(map[core.Handle]*store.Lease, len(leases))
	for i := range leases {
		byHandle[leases[i].Handle] = &leases[i]
	}
	out := make([]agent, 0, len(ids))
	for _, id := range ids {
		out = append(out, newAgent(id, byHandle[id.Handle]))
		delete(byHandle, id.Handle)
	}
	for _, l := range byHandle {
		if err := e.orphaned(*l); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// agentOn is the agent of l, a lease just read; ok is false when l has ended
// since and its handle was forgotten.
func (e Env) agentOn(l store.Lease) (a agent, ok bool, err error) {
	id, ok, err := e.Store.IdentityOf(l.Handle)
	if err != nil {
		return agent{}, false, err
	}
	if !ok {
		return agent{}, false, e.orphaned(l)
	}
	return newAgent(id, &l), true, nil
}

// orphaned is the error of l, a lease whose handle was then found to have no
// identity: nil when l has ended since it was read, as an identity is
// forgotten only after its lease.
func (e Env) orphaned(l store.Lease) error {
	now, live, err := e.Store.LeaseOf(l.Handle)
	if err != nil || !live || now.Epoch != l.Epoch || !now.AcquiredAt.Equal(l.AcquiredAt) {
		return err
	}
	return fmt.Errorf("the lease of %s has no identity", l.Handle)
}

// agentOf returns handle h; ok is false when it has no identity.
func (e Env) agentOf(h core.Handle) (agent, bool, error) {
	id, ok, err := e.Store.IdentityOf(h)
	if err != nil || !ok {
		return agent{}, false, err
	}
	l, live, err := e.Store.LeaseOf(h)
	if err != nil {
		return agent{}, false, err
	}
	if !live {
		return newAgent(id, nil), true, nil
	}
	return newAgent(id, &l), true, nil
}

// agentAt returns the agent of block on any server: for a caller that knows
// only the block (agentIn).
func (e Env) agentAt(block string) (agent, bool, error) {
	return e.agentIn(Location{Block: block})
}

// agentIn returns the agent of loc's block on loc's server: the one that runs
// there, else the one that left it last and runs nowhere now. ok is false
// when there is none. A block id is one server's (I3); an empty server
// matches any.
func (e Env) agentIn(loc Location) (agent, bool, error) {
	l, live, err := e.Store.LeaseAt(loc.Server, loc.Block)
	if err != nil {
		return agent{}, false, err
	}
	if live {
		if a, ok, err := e.agentOn(l); err != nil || ok {
			return a, ok, err
		}
	}
	id, ok, err := e.Store.DepartedFrom(loc.Server, loc.Block)
	if err != nil || !ok {
		return agent{}, false, err
	}
	return newAgent(id, nil), true, nil
}

// releaseLease ends a's lease for d (I4: only the lease a was read with), and
// returns a as departed.
func (e Env) releaseLease(a agent, d store.Departure) (agent, error) {
	if a.lease == nil {
		return a, nil
	}
	released, err := e.Store.ReleaseLease(a.Handle, a.lease.Epoch, d)
	if err != nil {
		return a, err
	}
	if !released {
		return a, fmt.Errorf("the lease of %s changed before it was released", a.Handle)
	}
	if err := e.unregisterAgentFence(*a.lease); err != nil {
		fmt.Fprintf(Diagnostics, "unregister agent fence for %s: %v\n", a.Handle, err)
	}
	p := store.Placement{Place: a.Place, Epoch: a.lease.Epoch, AcquiredAt: a.lease.AcquiredAt, DepartReason: d.Reason, DepartedAt: d.At.UTC(), Unfinished: d.Unfinished}
	a.LastPlacement, a.lease = &p, nil
	return a, nil
}

// incarnation is pid as a lease records it: with its start time when it
// runs on this machine, so a reused pid is not taken for it. A start time
// that cannot be read is left unknown.
func incarnation(server string, pid int) store.Incarnation {
	inc := store.Incarnation{PID: pid}
	if pid > 0 && localServer(server) {
		if st, err := startTimeOf(pid); err == nil {
			inc.StartTime = st
		}
	}
	return inc
}
