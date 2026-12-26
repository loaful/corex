package app

import (
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
)

// seed is an agent a test starts from, described the way the scenario reads:
// who it is, where it runs or ran, and how it left. putSeed writes it through
// the store's own operations (PutIdentity, AcquireLease, ReleaseLease), so a
// fixture gets what the invariants make of it: a second handle of one agent
// session fails the test that planted it (I1), and a second live agent in a
// block departs the first as replaced (I3).
type seed struct {
	Handle         core.Handle
	Kind           core.Kind
	Server         string
	BlockID        string
	SessionID      string
	WindowID       string
	Generation     int
	PlacedAt       time.Time
	AgentPID       int
	AgentSessionID string
	Role           string
	Task           string
	AdoptedAt      time.Time
	FirstAdoptedAt time.Time
	Cwd            string
	Launched       bool
	Model          string
	Effort         string
	Parent         core.Handle
	Depth          int
	SummonedFor    string
	Delegated      bool
	Launch         string
	LaunchedIn     store.Place // defaults to the seed's place when Launch is set
	DepartedAt     *time.Time
	DepartReason   string
	// Adopting: the adoption that leased it has not finished. Departing: its
	// departure still owes notices.
	Adopting  bool
	Departing bool
	// TranscriptPath: the session file the harness reported (Pi), on the lease.
	TranscriptPath string
}

func (s seed) Live() bool { return s.DepartedAt == nil }

func (s seed) identity() store.Identity {
	id := store.Identity{
		Handle: s.Handle, Kind: s.Kind, Role: s.Role, Task: s.Task,
		Parent: s.Parent, Depth: s.Depth, SummonedFor: s.SummonedFor,
		Launched: s.Launched, Model: s.Model, Effort: s.Effort,
		Delegated: s.Delegated, Launch: s.Launch, Cwd: s.Cwd, FirstAdoptedAt: s.FirstAdoptedAt,
		Fence: store.Fence{Server: s.Server, SessionID: s.SessionID, Generation: s.Generation, PlacedAt: s.PlacedAt},
	}
	if s.Launch != "" {
		id.LaunchedIn = s.LaunchedIn
		if id.LaunchedIn.SessionID == "" {
			id.LaunchedIn = store.Place{Server: s.Server, SessionID: s.SessionID, WindowID: s.WindowID, BlockID: s.BlockID}
		}
	}
	return id.WithSession(s.AgentSessionID)
}

// putSeed writes s as its handle's identity and, unless it departed, lease;
// a departed seed is leased and released, as an agent that ran and left.
func putSeed(st store.Store, s seed) error {
	if err := st.PutIdentity(s.identity()); err != nil {
		return err
	}
	at := s.AdoptedAt
	if at.IsZero() {
		at = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	l, err := st.AcquireLease(store.Lease{
		Handle:         s.Handle,
		Place:          store.Place{Server: s.Server, SessionID: s.SessionID, WindowID: s.WindowID, BlockID: s.BlockID},
		Incarnation:    store.Incarnation{PID: s.AgentPID},
		AcquiredAt:     s.AdoptedAt,
		Adopting:       s.Adopting,
		TranscriptPath: s.TranscriptPath,
	}, at)
	if err != nil || s.DepartedAt == nil {
		return err
	}
	_, err = st.ReleaseLease(s.Handle, l.Epoch, store.Departure{Reason: s.DepartReason, At: *s.DepartedAt, Unfinished: s.Departing})
	return err
}

// plant writes s and returns the agent the app reads back for it.
func plant(t testing.TB, e Env, s seed) agent {
	t.Helper()
	if err := putSeed(e.Store, s); err != nil {
		t.Fatal(err)
	}
	a, ok, err := e.agentOf(s.Handle)
	if err != nil || !ok {
		t.Fatalf("read back %s: ok=%v err=%v", s.Handle, ok, err)
	}
	return a
}

// seedOf is a as a seed, for a test that changes a read-back agent and plants
// it again.
func seedOf(a agent) seed {
	s := seed{
		Handle: a.Handle, Kind: a.Kind, Server: a.Server, BlockID: a.BlockID, SessionID: a.SessionID, WindowID: a.WindowID,
		Generation: a.Fence.Generation, PlacedAt: a.Fence.PlacedAt, AgentPID: a.pid(), AgentSessionID: a.Session(),
		Role: a.Role, Task: a.Task, AdoptedAt: a.adoptedAt(), FirstAdoptedAt: a.FirstAdoptedAt, Cwd: a.Cwd,
		Launched: a.Launched, Model: a.Model, Effort: a.Effort, Parent: a.Parent, Depth: a.Depth, SummonedFor: a.SummonedFor,
		Delegated: a.Delegated, DepartedAt: a.departedAt(), DepartReason: a.departReason(),
		Adopting: a.Live() && !a.Adopted(), Departing: a.departure() != nil && a.departure().Unfinished,
	}
	if a.lease != nil {
		s.TranscriptPath = a.lease.TranscriptPath
	}
	return s
}

// The transitions an agent can be in the middle of (agent.unfinished).
const (
	adopting  = "adoption"
	departing = "departure"
)

// unfinished names the transition a was committed in the middle of: an
// adoption whose lease is still marked, or a departure that owes notices.
func (a agent) unfinished() string {
	switch {
	case a.Live() && !a.Adopted():
		return adopting
	case a.departure() != nil && a.departure().Unfinished:
		return departing
	}
	return ""
}

// unplant removes h from the state a test started from, running or not: its
// lease, then its identity and delivery history.
func unplant(st store.Store, h core.Handle) error {
	if l, live, err := st.LeaseOf(h); err != nil {
		return err
	} else if live {
		if _, err := st.ReleaseLease(h, l.Epoch, store.Departure{Reason: store.DepartSessionEnd, At: time.Now()}); err != nil {
			return err
		}
	}
	return st.ForgetIdentity(h)
}

// asAgent is s as the app would read it back, without a store: for a test
// of a decision that reads an agent and writes nothing.
func (s seed) asAgent() agent {
	id := s.identity()
	if s.DepartedAt != nil {
		id.LastPlacement = &store.Placement{Place: store.Place{Server: s.Server, SessionID: s.SessionID, WindowID: s.WindowID, BlockID: s.BlockID}, AcquiredAt: s.AdoptedAt, DepartReason: s.DepartReason, DepartedAt: *s.DepartedAt, Unfinished: s.Departing}
		return newAgent(id, nil)
	}
	return newAgent(id, &store.Lease{Handle: s.Handle, Place: store.Place{Server: s.Server, SessionID: s.SessionID, WindowID: s.WindowID, BlockID: s.BlockID}, Incarnation: store.Incarnation{PID: s.AgentPID}, AcquiredAt: s.AdoptedAt, Adopting: s.Adopting})
}

// moveThrough moves h's block through sessions in turn (on its server),
// window window in each, as a layout change Rex reports would.
func moveThrough(t testing.TB, e Env, h core.Handle, window string, sessions ...string) agent {
	t.Helper()
	for _, s := range sessions {
		if err := e.Store.Moved(h, s, window, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	a, _, err := e.agentOf(h)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// agentProcess is a process that runs for the test, standing for an agent:
// a pid that is alive and is not the test's own.
func agentProcess(t *testing.T) int {
	t.Helper()
	return sbAgent(t).Process.Pid
}

// fakePID + n is the pid of a process a test makes up, such as the shell
// above a command. It lies above every pid a kernel gives out, so it is never
// also the pid of a process that runs: the test's own, or an agentProcess.
const fakePID = 0x3fff0000

// under is the ancestry of a command, or a hook, that runs in the agent
// process pid.
func under(pid int) func() ([]proc, error) {
	return func() ([]proc, error) { return []proc{{PID: fakePID + 9001}, {PID: pid}}, nil }
}

// asAgent is e for a hook that runs in the agent process pid; e itself for
// none.
func asAgent(e Env, pid int) Env {
	if pid > 0 {
		e.Ancestors = under(pid)
	}
	return e
}

// showing makes block's foreground the process pid until the test calls the
// function it returns: the pane as it is while that agent's hook runs.
func showing(term *fakeTerm, block string, pid int) (restore func()) {
	term.mu.Lock()
	defer term.mu.Unlock()
	if term.fgs == nil {
		term.fgs = map[string]rex.Process{}
	}
	before, had := term.fgs[block]
	term.fgs[block] = rex.Process{PID: pid, Name: "agent", Cwd: term.cwd}
	return func() {
		term.mu.Lock()
		defer term.mu.Unlock()
		if delete(term.fgs, block); had {
			term.fgs[block] = before
		}
	}
}

// asPane is e for a command run in block's pane: under the process of the
// live agent recorded there, as Rex starts it; e itself in a pane with none.
func asPane(e Env, block string) Env {
	if a, ok, err := e.agentAt(block); err == nil && ok && a.Live() && a.pid() > 0 {
		return asAgent(e, a.pid())
	}
	return e
}

// asCommand is e for a command with the environment getenv, in the pane its
// REX_BLOCK names (asPane).
func asCommand(e Env, getenv func(string) string) Env { return asPane(e, getenv("REX_BLOCK")) }
