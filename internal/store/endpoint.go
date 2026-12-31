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
	// Generation counts the endpoint's opens: a binding is of the generation
	// that made it, and a close or a new open ends the one before.
	Generation int `json:"generation"`
	// Process is the process the open bound, by pid and start time.
	Process      Incarnation `json:"process,omitempty"`
	OpenedAt     time.Time   `json:"opened_at,omitempty"`
	ClosedAt     *time.Time  `json:"closed_at,omitempty"`
	RevokedAt    *time.Time  `json:"revoked_at,omitempty"`
	RegisteredAt time.Time   `json:"registered_at,omitempty"`
	// HumanSurface marks an endpoint the user answers at (a personal
	// assistant they talk to), which the delivery slot may offer a notice.
	HumanSurface bool `json:"human_surface,omitempty"`
	// Notify is what the endpoint wants told: all, owned, or none.
	Notify  string         `json:"notify,omitempty"`
	Unknown jsontext.Value `json:",embed"`
}

// Bound reports whether a process is bound to e.
func (e Endpoint) Bound() bool { return e.State == EndpointOpen && e.Process.PID > 1 }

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
// whatever its state, sorted by Hub directory and id: the open ones (whose
// bound process speaks for the Hub), and the closed and revoked ones, whose
// Process is the incarnation their seat ended with, so that a process bound
// once is still known to have been bound, and is never taken for the user's
// own shell. A record that cannot be read fails the walk.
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
