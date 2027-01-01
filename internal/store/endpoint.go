package store

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/loaful/corex/internal/fsutil"
)

// An Endpoint is a control-plane seat of a Hub that is not a Rex pane: a
// program the user runs on this machine (a personal bridge), or a remote
// personal channel reached through one. It is registered for a Hub by the
// user alone (register, revoke), and a session of it is opened by binding a
// running process to it: (HubKey, endpoint_id, PID, StartTime, generation).
// The binding is this machine's fact and is revocable: closing it, or the
// process ending, ends the seat's say.
//
// The record lives under the Hub's own directory hash, hubs/<hash>/seats/<id>.json,
// so two Hubs may each register an endpoint of the same name without one
// standing for the other.

// Endpoint states.
const (
	// EndpointRegistered: declared for its Hub, with no process bound.
	EndpointRegistered = "registered"
	// EndpointOpen: a process is bound to it, and the seat speaks for the
	// Hub while that process lives.
	EndpointOpen = "open"
	// EndpointClosed: its last binding was closed; it stays registered.
	EndpointClosed = "closed"
	// EndpointRevoked: the user took the registration back.
	EndpointRevoked = "revoked"
)

// How a binding ended. A binding with no End is the endpoint's binding.
const (
	// BindingClosed: a seat closed it.
	BindingClosed = "closed"
	// BindingRevoked: the user revoked the endpoint, which ends its binding.
	BindingRevoked = "revoked"
	// BindingExited: its process was gone when the endpoint was opened again.
	BindingExited = "exited"
)

// EndpointBinding is one binding of a process to an endpoint: the generation
// that opened it, the process it bound (pid and start time), when, and how it
// ended (End; nil EndedAt while it is the endpoint's binding). Bindings are
// kept for good: a process that was bound once is known to have been bound,
// so a binding that ended never turns that process into the user's own shell
// while it lives.
type EndpointBinding struct {
	Generation int         `json:"generation"`
	Process    Incarnation `json:"process"`
	OpenedAt   time.Time   `json:"opened_at"`
	EndedAt    *time.Time  `json:"ended_at,omitempty"`
	End        string      `json:"end,omitempty"`
}

// Endpoint is one registered seat of a Hub.
type Endpoint struct {
	ID  string `json:"endpoint_id"`
	Hub string `json:"hub_key"`
	// HubDir is the Hub directory the seat is linked to, as the user named
	// it when they registered it: the scope of its Authorize, and what tells
	// two Hubs' seats of one id apart.
	HubDir string `json:"hub_dir"`
	Label  string `json:"label,omitempty"`
	State  string `json:"state"`
	// Generation counts the endpoint's opens: every binding has its own, and
	// the one in force is the last binding when nothing ended it.
	Generation int `json:"generation"`
	// Bindings is every binding of a process to the endpoint, oldest first.
	// At most one is in force: the last one, while nothing ended it.
	Bindings     []EndpointBinding `json:"bindings,omitempty"`
	RevokedAt    *time.Time        `json:"revoked_at,omitempty"`
	RegisteredAt time.Time         `json:"registered_at,omitempty"`
	// HumanSurface marks an endpoint the user answers at (a personal
	// assistant they talk to), which the delivery slot may offer a notice.
	HumanSurface bool `json:"human_surface,omitempty"`
	// Notify is what the endpoint wants told: all, owned, or none.
	Notify string `json:"notify,omitempty"`
	// Priority is the user's preference among the endpoints a delivery slot
	// may pick: the higher, the sooner chosen. The notify scope ranks first.
	Priority int `json:"priority,omitempty"`
	// Reachable, HoldReason, and LastHumanAt are what the endpoint reports
	// of itself (`corex endpoint report`): Reachable nil is unknown, which
	// does not block a slot; false is not reachable now, and HoldReason says
	// why (a locked screen, a wait on the owner). LastHumanAt is when the
	// human last spoke at it. corex runs no platform probe of its own: the
	// endpoint's adapter reports what it knows.
	Reachable   *bool          `json:"reachable,omitempty"`
	HoldReason  string         `json:"hold_reason,omitempty"`
	LastHumanAt *time.Time     `json:"last_human_at,omitempty"`
	Unknown     jsontext.Value `json:",embed"`
}

// Current is the binding in force: the last one, while nothing ended it.
func (e Endpoint) Current() (EndpointBinding, bool) {
	if n := len(e.Bindings); n > 0 && e.Bindings[n-1].EndedAt == nil {
		return e.Bindings[n-1], true
	}
	return EndpointBinding{}, false
}

// Bound reports whether a process is bound to e: the endpoint is open and
// its binding is in force. Whether that process still runs is this machine's
// fact, read where the seat is resolved.
func (e Endpoint) Bound() bool {
	b, ok := e.Current()
	return ok && e.State == EndpointOpen && b.Process.PID > 1
}

// EndBinding ends the binding in force as how (BindingClosed, BindingRevoked,
// or BindingExited), when there is one; it reports whether there was one to
// end.
func (e *Endpoint) EndBinding(how string, now time.Time) bool {
	if _, ok := e.Current(); !ok {
		return false
	}
	at := now
	e.Bindings[len(e.Bindings)-1].EndedAt, e.Bindings[len(e.Bindings)-1].End = &at, how
	return true
}

// AddBinding opens a new binding of inc: the next generation, in force.
func (e *Endpoint) AddBinding(inc Incarnation, now time.Time) EndpointBinding {
	e.Generation++
	b := EndpointBinding{Generation: e.Generation, Process: inc, OpenedAt: now}
	e.Bindings = append(e.Bindings, b)
	return b
}

// seatsDir is where the seats of the Hub directory dir are kept.
func (p Paths) seatsDir(dir string) string {
	return filepath.Join(p.Extensions(), "hubs", hubDirHash(dir), "seats")
}

// EndpointPath is the record of endpoint id of the Hub directory dir.
func (p Paths) EndpointPath(dir, id string) string {
	return filepath.Join(p.seatsDir(dir), fileKey(id)+".json")
}

// LockSeats serialises the changes to a Hub's seats: one register, revoke,
// open, or close at a time. It is a leaf: the caller holds it for the one
// read, change, and write.
func (s Store) LockSeats(ctx context.Context, dir string) (func(), error) {
	return fsutil.Flock(ctx, filepath.Join(s.P.seatsDir(dir), "seats.lock"))
}

// EndpointOf returns the endpoint id of the Hub directory dir; ok is false
// when the Hub has none.
func (s Store) EndpointOf(dir, id string) (Endpoint, bool, error) {
	var e Endpoint
	ok, err := readJSON(s.P.EndpointPath(dir, id), &e)
	if err != nil || !ok {
		return Endpoint{}, ok, err
	}
	if e.ID != id {
		return Endpoint{}, false, errors.New("the endpoint record " + s.P.EndpointPath(dir, id) + " names another endpoint")
	}
	return e, true, nil
}

// Endpoints lists every endpoint registered for the Hub directory dir,
// sorted by id. A record that cannot be read fails the list: a seat that
// cannot be told is no seat.
func (s Store) Endpoints(dir string) ([]Endpoint, error) {
	entries, err := os.ReadDir(s.P.seatsDir(dir))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Endpoint
	for _, d := range entries {
		name := d.Name()
		if d.IsDir() || !strings.HasSuffix(name, ".json") {
			continue
		}
		var e Endpoint
		ok, err := readJSON(filepath.Join(s.P.seatsDir(dir), name), &e)
		if err != nil {
			return nil, err
		}
		if !ok || e.ID == "" {
			continue
		}
		out = append(out, e)
	}
	slices.SortFunc(out, func(a, b Endpoint) int { return strings.Compare(a.ID, b.ID) })
	return out, nil
}

// BoundEndpoints returns every endpoint of every Hub of this store that has
// a process bound to it, sorted by Hub directory and id. It is how a command
// finds the seat whose bound process is among its ancestors (Rule 2 of the
// gate); a record that cannot be read fails the walk, since a seat that
// cannot be told is no seat.
func (s Store) BoundEndpoints() ([]Endpoint, error) {
	all, err := s.SeatEndpoints()
	if err != nil {
		return nil, err
	}
	var out []Endpoint
	for _, e := range all {
		if e.Bound() {
			out = append(out, e)
		}
	}
	return out, nil
}

// SeatEndpoints returns every endpoint record of every Hub of this store,
// whatever its state and with every binding it ever had, sorted by Hub
// directory and id: the binding in force (whose process speaks for the Hub),
// and every binding that ended, so that a process bound once is still known
// to have been bound, and is never taken for the user's own shell. A record
// that cannot be read fails the walk.
func (s Store) SeatEndpoints() ([]Endpoint, error) {
	hubs, err := os.ReadDir(filepath.Join(s.P.Extensions(), "hubs"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Endpoint
	for _, h := range hubs {
		if !h.IsDir() {
			continue
		}
		dir := filepath.Join(s.P.Extensions(), "hubs", h.Name(), "seats")
		entries, err := os.ReadDir(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, d := range entries {
			name := d.Name()
			if d.IsDir() || !strings.HasSuffix(name, ".json") {
				continue
			}
			var e Endpoint
			ok, err := readJSON(filepath.Join(dir, name), &e)
			if err != nil {
				return nil, err
			}
			if ok && e.ID != "" {
				out = append(out, e)
			}
		}
	}
	slices.SortFunc(out, func(a, b Endpoint) int {
		if c := strings.Compare(a.HubDir, b.HubDir); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out, nil
}

// PutEndpoint writes e whole: a reader sees the endpoint before or after,
// never a part of it. The caller holds LockSeats.
func (s Store) PutEndpoint(dir string, e Endpoint) error {
	if e.ID == "" || e.State == "" {
		return errors.New("an endpoint needs its id and state")
	}
	if err := os.MkdirAll(s.P.seatsDir(dir), 0o700); err != nil {
		return err
	}
	return writeJSON(s.P.EndpointPath(dir, e.ID), e)
}
