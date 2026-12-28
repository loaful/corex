package store

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fsutil"
)

// An agent's state has two owners, so that what it is and where it runs
// never share a file:
//
//   - identities/<handle>.json: its Identity, who the agent is, from its first
//     adoption until collection forgets the handle.
//   - leases/<handle>.json: its Lease, the process and block it runs in now.
//     The file exists only while the agent runs; a departure archives it into
//     the Identity's LastPlacement and removes it.
//
// The writers below enforce four invariants and return an error, never a
// repaired state, when a write would break one:
//
//   - I1: an agent session (kind, session id) is in at most one Identity's
//     Sessions (PutIdentity scans every identity; there is no index to drift).
//   - I2: a handle holds at most one lease (the file is named for it).
//   - I3: a block (of one server) holds at most one live lease: acquiring
//     one on a block releases any other handle's lease there as
//     DepartReplaced.
//   - I4: a lease is released only by the epoch that holds it (ReleaseLease is
//     a compare-and-swap; a stale epoch is a no-op).
//   - I5: at most one lease holds a project (AcquireLease).
//
// The checks read and then write, so callers hold LockLifecycle, as every
// adoption, departure, and collection already does.

func (p Paths) identities() string { return filepath.Join(p.Home, "identities") }
func (p Paths) leases() string     { return filepath.Join(p.Home, "leases") }

// Identity is who an agent is: its handle, what started it and for what, and
// the agent sessions its conversation ran as. It says nothing about where the
// agent runs now; that is its Lease.
type Identity struct {
	Handle core.Handle `json:"handle"`
	Kind   core.Kind   `json:"kind"`
	// Role is what the agent is for ("reviewer", "orchestrator"; "" for none): the
	// launcher's pane label at adoption, or a crew role taken with join. It
	// chooses the agent's briefing and makes an orchestrator; the pane label
	// shows it before the handle.
	Role string `json:"role,omitempty"`
	// Task is what the agent said it is doing (core.Task), shown after the
	// handle in its pane label. It follows the handle, so a resume in another
	// pane shows it again and a newly named agent starts without one.
	Task string `json:"task,omitempty"`
	// Parent is the agent whose summon started this one ("" for an agent the
	// user started), Depth how many summons lie between the user and it (the
	// user's agents are 0), SummonedFor why the parent summoned it.
	Parent      core.Handle `json:"parent,omitempty"`
	Depth       int         `json:"depth,omitempty"`
	SummonedFor string      `json:"summoned_for,omitempty"`
	// Launched is set when the adapter launched the agent, and then Model and
	// Effort are what it launched it on (its routing, carried to adoption as
	// LaunchModelEnv and LaunchEffortEnv; empty for the CLI's default); a
	// resume takes them when its transcript does not say what it last used.
	// An agent the user started has none.
	Launched bool   `json:"launched,omitempty"`
	Model    string `json:"model,omitempty"`
	Effort   string `json:"effort,omitempty"`
	// Delegated is set when the agent works in the delegated lane for an
	// Epic (never on a personal agent): it was launched with
	// ME_LANE=delegated, or adopted in a session whose EpicPolicy says so. A
	// resume keeps it, and `env` exports it to the agent's shells. A record
	// written before the rename carries it as "unattended" (delegated.go).
	Delegated bool `json:"delegated,omitempty"`
	// Launch identifies the launch whose reservation named this handle at
	// its first adoption (a digest of the reservation token, LaunchID); an
	// agent named afresh has none. A handle a later launch reuses gets that
	// launch's, so an open that reserved it can tell its own agent.
	// LaunchedIn is where that first adoption ran: the Rex session the
	// launch started it in, which a later resume elsewhere does not move.
	Launch     string `json:"launch,omitempty"`
	LaunchedIn Place  `json:"launched_in,omitzero"`
	// Cwd is the directory the agent runs in, from its foreground process at
	// adoption; a resume starts there.
	Cwd string `json:"cwd,omitempty"`
	// FirstAdoptedAt is when the handle was first adopted, kept across resumes
	// so tab-ownership order stays monotonic.
	FirstAdoptedAt time.Time `json:"first_adopted_at"`
	// Project is the project the agent was first adopted at: recorded once, when the
	// handle is made, and never changed. None for an agent first adopted
	// anywhere else, and for one an earlier version adopted. Whether the agent
	// holds it is its lease's to say (Lease.HoldsProject).
	Project core.Project `json:"desk,omitzero"`
	// Sessions are the agent sessions (the harness's conversation ids) this
	// handle ran as, in lineage order: the current one is last.
	Sessions []string `json:"sessions,omitempty"`
	Fence    Fence    `json:"fence"`
	// LastPlacement is where the agent last ran and why it left; nil until
	// its first lease ends.
	LastPlacement *Placement `json:"last_placement,omitempty"`
	// Unknown is what a later corex wrote here (unknown.go).
	Unknown jsontext.Value `json:",embed"`
}

// Session is the agent session the handle runs as now, "" when none was
// reported.
func (id Identity) Session() string {
	if len(id.Sessions) == 0 {
		return ""
	}
	return id.Sessions[len(id.Sessions)-1]
}

// WithSession returns id running as agent session sid, which becomes the
// current one; an empty sid (a harness that reports none) changes nothing.
func (id Identity) WithSession(sid string) Identity {
	if sid == "" || id.Session() == sid {
		return id
	}
	id.Sessions = append(slices.DeleteFunc(slices.Clone(id.Sessions), func(s string) bool { return s == sid }), sid)
	return id
}

// Endpoint is the handle as the gateway sees it now: the session its fence
// places it in.
func (id Identity) Endpoint() core.Endpoint {
	return core.Endpoint{Handle: id.Handle, Role: id.Role, Server: id.Fence.Server, SessionID: id.Fence.SessionID, Generation: id.Fence.Generation}
}

// Fence is the Rex session a handle belongs to for the gateway
// (core.CanExchange), and how many times it moved between sessions: mail
// addressed to it in a session it left is fenced from it.
type Fence struct {
	Server    string `json:"server,omitempty"`
	SessionID string `json:"session_id,omitempty"`
	// Generation counts the handle's moves between sessions.
	Generation int `json:"generation,omitempty"`
	// PlacedAt is when Generation last changed: the handle's copies of mail
	// sent before it are fenced from it.
	PlacedAt time.Time `json:"placed_at,omitempty"`
	// Unknown is what a later corex wrote here (unknown.go).
	Unknown jsontext.Value `json:",embed"`
}

// Equal reports whether f and o place a handle in the same session, by the
// same move.
func (f Fence) Equal(o Fence) bool {
	return f.Server == o.Server && f.SessionID == o.SessionID && f.Generation == o.Generation && f.PlacedAt == o.PlacedAt
}

// moved returns f placed in session on server at at: a new generation when
// the session is another.
func (f Fence) moved(server, session string, at time.Time) Fence {
	if f.SessionID != "" && (f.SessionID != session || f.Server != server) {
		f.Generation++
		f.PlacedAt = at.UTC()
	}
	f.Server, f.SessionID = server, session
	return f
}

// Place is where in Rex a lease runs or ran: a block, and the window (tab)
// and session it was last seen in, on a server.
type Place struct {
	Server    string `json:"server"`
	SessionID string `json:"session_id,omitempty"`
	WindowID  string `json:"window_id,omitempty"`
	BlockID   string `json:"block_id"`
}

// Incarnation is one process: its pid, and when it started, so a pid the
// kernel reused for another process is not taken for it. StartTime is an
// opaque per-platform stamp compared only for equality; 0 when it could not
// be read (a remote server's process, or a platform without a reader).
type Incarnation struct {
	PID       int   `json:"pid"`
	StartTime int64 `json:"start_time,omitempty"`
}

// Same reports whether i and o are one process. An unknown start time
// cannot tell two processes with one pid apart, so it matches.
func (i Incarnation) Same(o Incarnation) bool {
	return i.PID == o.PID && (i.StartTime == 0 || o.StartTime == 0 || i.StartTime == o.StartTime)
}

// Lease is the agent of a handle running now: in which process and block.
type Lease struct {
	Handle core.Handle `json:"handle"`
	Place
	// ServerInstance is the Rex server's instance id when the lease was
	// acquired, so a server restart that reuses block ids is told apart.
	ServerInstance string      `json:"server_instance,omitempty"`
	Incarnation    Incarnation `json:"incarnation"`
	AcquiredAt     time.Time   `json:"acquired_at"`
	// Epoch counts the handle's acquisitions by a new process: it orders
	// releases (I4) and continues across departures.
	Epoch int64 `json:"epoch"`
	// Adopting is set while the adoption that acquired the lease has not
	// finished: the agent has a mailbox, but no waker or notice yet, and a
	// later hook finishes it.
	Adopting bool `json:"adopting,omitempty"`
	// HoldsProject is set when the agent holds its identity's Project: decided when
	// the lease is committed, and over when the lease ends or moves to a
	// session of another Hub or of none (Moved, I5).
	HoldsProject bool `json:"holds_desk,omitempty"`
	// TranscriptPath is the transcript file the harness reported when the
	// lease was taken, for a harness whose session directory the adapter
	// cannot know (Pi honors --session-dir and PI_CODING_AGENT_SESSION_DIR).
	TranscriptPath string `json:"transcript_path,omitempty"`
	// Unknown is what a later corex wrote here (unknown.go).
	Unknown jsontext.Value `json:",embed"`
}

// Placement is a lease that ended, kept in its Identity: where the agent
// ran, and why and when it left.
type Placement struct {
	Place
	Epoch      int64     `json:"epoch"`
	AcquiredAt time.Time `json:"acquired_at"`
	// DepartReason is DepartSessionEnd, DepartReplaced, DepartEpicClosed,
	// DepartRetired, or the binding check's code when collection found the
	// agent gone (block_gone, agent_gone, agent_left_pane).
	DepartReason string    `json:"depart_reason"`
	DepartedAt   time.Time `json:"departed_at"`
	// Unfinished is set while the departure's notices (core.LeftNotice's
	// wake of a lead) are owed; collection finishes them.
	Unfinished bool `json:"unfinished,omitempty"`
	// Unknown is what a later corex wrote here (unknown.go).
	Unknown jsontext.Value `json:",embed"`
}

// Reasons a departure records that are not a binding check's code.
const (
	DepartSessionEnd = "session_end" // the harness ended the session
	DepartReplaced   = "replaced"    // another agent or session took the block
	DepartEpicClosed = "epic_closed" // the personal agent closed its Epic's session
	DepartRetired    = "retired"     // a session-mate retired it as finished (corex agent retire)
)

// Departure is how a lease ends.
type Departure struct {
	Reason string
	At     time.Time
	// Unfinished: the departure still owes notices (Placement.Unfinished).
	Unfinished bool
}

// ErrSessionTaken is returned when a write would put one agent session in
// two identities (I1).
var ErrSessionTaken = errors.New("agent session already belongs to another handle")

// ErrProjectHeld is returned when a write would give a project a second holder
// (I5).
var ErrProjectHeld = errors.New("another live agent holds the project")

func (s Store) identityPath(h core.Handle) string {
	return filepath.Join(s.P.identities(), fileKey(string(h))+".json")
}

func (s Store) leasePath(h core.Handle) string {
	return filepath.Join(s.P.leases(), fileKey(string(h))+".json")
}

// UnmarshalJSON decodes an identity, reading the delegated bit of a record
// written before its rename (DecodeDelegated). agent (internal/app) embeds
// Identity and so takes this method; nothing decodes an agent from JSON.
func (id *Identity) UnmarshalJSON(b []byte) error {
	type plain Identity
	if err := json.Unmarshal(b, (*plain)(id)); err != nil {
		return err
	}
	if err := DecodeDelegated(b, &id.Delegated); err != nil {
		return err
	}
	return dropUnknown(&id.Unknown, legacyDelegatedKey)
}

// IdentityOf returns h's identity; ok is false when the handle has none.
func (s Store) IdentityOf(h core.Handle) (Identity, bool, error) {
	var id Identity
	ok, err := readJSON(s.identityPath(h), &id)
	return id, ok, err
}

// Identities lists every identity, sorted by handle. An unreadable one is an
// error rather than skipped: it may hold the session another write must not
// take (I1).
func (s Store) Identities() ([]Identity, error) {
	var out []Identity
	err := readDir(s.P.identities(), func(name string, b []byte) error {
		var id Identity
		if err := json.Unmarshal(b, &id); err != nil {
			return fmt.Errorf("decode identity %s: %w", name, err)
		}
		out = append(out, id)
		return nil
	})
	slices.SortFunc(out, func(a, b Identity) int { return cmp.Compare(a.Handle, b.Handle) })
	return out, err
}

// PutIdentity writes id as its handle's identity. It refuses an agent
// session another handle of the same kind holds (I1).
func (s Store) PutIdentity(id Identity) error {
	if id.Handle == "" {
		return errors.New("an identity needs a handle")
	}
	all, err := s.Identities()
	if err != nil {
		return err
	}
	for _, o := range all {
		if o.Handle == id.Handle || o.Kind != id.Kind {
			continue
		}
		for _, sid := range id.Sessions {
			if slices.Contains(o.Sessions, sid) {
				return fmt.Errorf("%w: %s session %s is %s's, so %s cannot take it", ErrSessionTaken, id.Kind, sid, o.Handle, id.Handle)
			}
		}
	}
	return writeJSONIndent(s.identityPath(id.Handle), id)
}

// LeaseOf returns h's lease; ok is false when h's agent is not running.
func (s Store) LeaseOf(h core.Handle) (Lease, bool, error) {
	var l Lease
	ok, err := readJSON(s.leasePath(h), &l)
	return l, ok, err
}

// Leases lists every lease, sorted by handle.
func (s Store) Leases() ([]Lease, error) {
	var out []Lease
	err := readDir(s.P.leases(), func(name string, b []byte) error {
		var l Lease
		if err := json.Unmarshal(b, &l); err != nil {
			return fmt.Errorf("decode lease %s: %w", name, err)
		}
		out = append(out, l)
		return nil
	})
	slices.SortFunc(out, func(a, b Lease) int { return cmp.Compare(a.Handle, b.Handle) })
	return out, err
}

// LeaseAt returns the live lease on block of server; ok is false when none
// is (I3 leaves at most one). An empty server matches any: a caller that
// knows only the block.
func (s Store) LeaseAt(server, block string) (Lease, bool, error) {
	leases, err := s.Leases()
	if err != nil {
		return Lease{}, false, err
	}
	for _, l := range leases {
		if l.BlockID == block && (server == "" || l.Server == server) {
			return l, true, nil
		}
	}
	return Lease{}, false, nil
}

// DepartedFrom returns the identity that last left block of server and is
// not running anywhere now; ok is false when none did. An empty server
// matches any.
func (s Store) DepartedFrom(server, block string) (Identity, bool, error) {
	ids, err := s.Identities()
	if err != nil {
		return Identity{}, false, err
	}
	leases, err := s.Leases()
	if err != nil {
		return Identity{}, false, err
	}
	live := make(map[core.Handle]bool, len(leases))
	for _, l := range leases {
		live[l.Handle] = true
	}
	var last Identity
	ok := false
	for _, id := range ids {
		p := id.LastPlacement
		if p == nil || p.BlockID != block || (server != "" && p.Server != server) || live[id.Handle] {
			continue
		}
		if !ok || p.DepartedAt.After(last.LastPlacement.DepartedAt) {
			last, ok = id, true
		}
	}
	return last, ok, nil
}

// BeforeWriteLease, if non-nil, runs immediately before AcquireLease writes the
// lease file. Intended for deterministic final-write fault injection in tests.
var BeforeWriteLease func(path string) error

// AcquireLease records that l.Handle's agent runs as l.Incarnation in
// l.BlockID from at, and returns the lease written. The handle needs an
// identity. A lease the same process already holds keeps its epoch; any
// other, including a process of the same pid on another server, starts the
// next one, continuing past the handle's last placement.
// AcquiredAt is the caller's. The identity's fence
// moves to the lease's session (a new generation when it is another). Any
// other handle's lease on the block is released as DepartReplaced (I3). One
// that holds a project another live lease holds is refused (I5).
func (s Store) AcquireLease(l Lease, at time.Time) (Lease, error) {
	if l.Handle == "" || l.BlockID == "" {
		return Lease{}, errors.New("a lease needs a handle and a block")
	}
	id, ok, err := s.IdentityOf(l.Handle)
	if err != nil {
		return Lease{}, err
	}
	if !ok {
		return Lease{}, fmt.Errorf("%s has no identity to lease", l.Handle)
	}
	leases, err := s.Leases()
	if err != nil {
		return Lease{}, err
	}
	if l.HoldsProject {
		for _, o := range leases {
			if o.Handle == l.Handle || !o.HoldsProject || o.BlockID == l.BlockID && o.Server == l.Server {
				continue
			}
			if other, ok, err := s.IdentityOf(o.Handle); err != nil {
				return Lease{}, err
			} else if ok && other.Project == id.Project {
				return Lease{}, fmt.Errorf("%w: %s holds %s, so %s cannot", ErrProjectHeld, o.Handle, id.Project.Name, l.Handle)
			}
		}
	}
	l.Epoch = 1
	if id.LastPlacement != nil {
		l.Epoch = id.LastPlacement.Epoch + 1
	}
	for _, o := range leases {
		switch {
		case o.Handle == l.Handle && o.Server == l.Server && o.Incarnation.Same(l.Incarnation):
			// The caller built l afresh; it is the same lease still.
			l.Epoch, l.Unknown = o.Epoch, o.Unknown
		case o.Handle == l.Handle:
			l.Epoch = max(l.Epoch, o.Epoch+1)
		case o.BlockID == l.BlockID && o.Server == l.Server:
			if _, err := s.ReleaseLease(o.Handle, o.Epoch, Departure{Reason: DepartReplaced, At: at, Unfinished: true}); err != nil {
				return Lease{}, fmt.Errorf("release %s, replaced in %s: %w", o.Handle, l.BlockID, err)
			}
		}
	}
	id.Fence = id.Fence.moved(l.Server, l.SessionID, at)
	if err := s.PutIdentity(id); err != nil {
		return Lease{}, err
	}
	path := s.leasePath(l.Handle)
	if BeforeWriteLease != nil {
		if err := BeforeWriteLease(path); err != nil {
			return l, err
		}
	}
	return l, writeJSONIndent(path, l)
}

// LeaveProject ends h's hold of its project while its lease is still that of epoch:
// the agent runs on, and holds nothing. The caller holds LockLifecycle.
func (s Store) LeaveProject(h core.Handle, epoch int64) error {
	l, live, err := s.LeaseOf(h)
	if err != nil || !live || l.Epoch != epoch || !l.HoldsProject {
		return err
	}
	l.HoldsProject = false
	return writeJSONIndent(s.leasePath(h), l)
}

// FinishAdoption clears the Adopting mark of h's lease at epoch; a lease
// another epoch holds is left alone.
func (s Store) FinishAdoption(h core.Handle, epoch int64) error {
	l, ok, err := s.LeaseOf(h)
	if err != nil || !ok || l.Epoch != epoch || !l.Adopting {
		return err
	}
	l.Adopting = false
	return writeJSONIndent(s.leasePath(h), l)
}

// ReleaseLease ends h's lease if epoch still holds it (I4), archiving it
// into h's identity as its LastPlacement. released is false when there was no
// such lease. The archive is written before the lease is removed: a crash
// between leaves the agent live, and the next release finishes it.
func (s Store) ReleaseLease(h core.Handle, epoch int64, d Departure) (released bool, err error) {
	l, ok, err := s.LeaseOf(h)
	if err != nil || !ok || l.Epoch != epoch {
		return false, err
	}
	id, ok, err := s.IdentityOf(h)
	if err != nil {
		return false, err
	}
	if ok {
		id.LastPlacement = &Placement{Place: l.Place, Epoch: l.Epoch, AcquiredAt: l.AcquiredAt, DepartReason: d.Reason, DepartedAt: d.At.UTC(), Unfinished: d.Unfinished}
		if err := s.PutIdentity(id); err != nil {
			return false, err
		}
	}
	if err := os.Remove(s.leasePath(h)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	return true, nil
}

// FinishDeparture records that h's last departure owes no more notices.
func (s Store) FinishDeparture(h core.Handle) error {
	id, ok, err := s.IdentityOf(h)
	if err != nil || !ok || id.LastPlacement == nil || !id.LastPlacement.Unfinished {
		return err
	}
	id.LastPlacement.Unfinished = false
	return s.PutIdentity(id)
}

// Moved records that the block h runs in, or last ran in when it is not
// running, is now in window of session (on the same server): its fence
// follows, a new generation when the session is another. A project is held in a
// session of its own Hub only: a move out of those ends the hold, and the
// next adoption there decides it again.
func (s Store) Moved(h core.Handle, session, window string, at time.Time) error {
	id, ok, err := s.IdentityOf(h)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%s has no identity", h)
	}
	l, live, err := s.LeaseOf(h)
	if err != nil {
		return err
	}
	if live && l.HoldsProject {
		p, _, err := s.SessionPolicy(session)
		if err != nil {
			return err
		}
		l.HoldsProject = p.Hub() && p.HubKey.Dir() == id.Project.Hub
	}
	place := func(p *Place) {
		id.Fence = id.Fence.moved(p.Server, session, at)
		p.SessionID, p.WindowID = session, window
	}
	switch {
	case live:
		place(&l.Place)
	case id.LastPlacement != nil:
		place(&id.LastPlacement.Place)
	default:
		return nil
	}
	if err := s.PutIdentity(id); err != nil || !live {
		return err
	}
	return writeJSONIndent(s.leasePath(h), l)
}

// ForgetIdentity forgets handle h: everything its occupant left (the
// announcement ledger, the inject log, the title and task notes, its turn,
// its queued window notes), then its identity, so a
// later agent given h starts clean. The identity goes last and only when
// everything else went: it is what tells a later pass that h is still to be
// forgotten, so a forget that fails part-way is resumed, never orphaned. A
// running handle is refused. Its mailbox and quarantine are amq's and stay.
func (s Store) ForgetIdentity(h core.Handle) error {
	if _, live, err := s.LeaseOf(h); err != nil || live {
		if err == nil {
			err = fmt.Errorf("%s is running; only a departed handle is forgotten", h)
		}
		return err
	}
	var errs []error
	for _, p := range []string{s.ledgerPath(h), s.sentCursorPath(h), s.injectLog(h), s.titlePath(h), s.titleStatePath(h), s.taskAskedPath(h), s.turnErrorPath(h), s.turnLimitPath(h), s.codexErrorPath(h), s.turnPath(h), s.turnLockPath(h), s.windowPath(h)} {
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("forget %s (its identity stays, for the next pass): %w", h, err)
	}
	if err := os.Remove(s.identityPath(h)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// AgentsChanged is when an identity or a lease was last written or removed:
// the newer modification time of their directories, which every write moves
// because it renames a file into place. The filesystem stamps it coarsely,
// so two writes in one of its ticks leave the same stamp: an unchanged
// stamp proves nothing was written only once it is older than that tick.
// Zero when neither exists yet.
func (s Store) AgentsChanged() (time.Time, error) {
	var newest time.Time
	for _, dir := range []string{s.P.identities(), s.P.leases()} {
		st, err := os.Stat(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return time.Time{}, err
		}
		if st.ModTime().After(newest) {
			newest = st.ModTime()
		}
	}
	return newest, nil
}

// readDir calls f with each JSON file of dir; a missing dir has none. A file
// removed between the listing and its read (a lockless reader racing
// ReleaseLease or ForgetIdentity) is skipped: it was gone by the time it was
// read. Any other unreadable or undecodable file is an error.
func readDir(dir string, f func(name string, b []byte) error) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if err := f(e.Name(), b); err != nil {
			return err
		}
	}
	return nil
}

func writeJSONIndent(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return fsutil.WriteAtomic(path, append(b, '\n'))
}

// LaunchID is the launch identity of a reservation token: a digest, so the
// token itself is kept nowhere after its reservation is spent.
func LaunchID(token string) string {
	if token == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:12])
}
