package store

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fsutil"
)

// Two marks of an Epic have files of their own beside its lifecycle and
// policy: a corex older than a mark rewrites those two whole when it records
// a hand-back or a new lead, and would drop a field it does not know.

// OriginACP is the OpenedBy of an Epic an ACP client opened (`corex acp`).
const OriginACP = "acp"

// EpicOrigin is what opened an Epic other than the Operator's own `epic
// open`, which leaves none.
type EpicOrigin struct {
	SessionID string `json:"session_id"`
	OpenedBy  string `json:"opened_by"`
	// SkipPermissions says the caller gate was skipped on the word of
	// whoever started the client (--dangerously-skip-permissions).
	SkipPermissions bool      `json:"skip_permissions,omitempty"`
	OpenedAt        time.Time `json:"opened_at"`
}

func (p Paths) originPath(id string) string { return filepath.Join(p.SessionDir(id), "origin.json") }

// EpicOrigin reads what opened the Epic session id; ok is false for one the
// Operator's own command opened.
func (s Store) EpicOrigin(id string) (EpicOrigin, bool, error) {
	var o EpicOrigin
	ok, err := readJSON(s.P.originPath(id), &o)
	return o, ok, err
}

// PutEpicOrigin records o as its session's origin.
func (s Store) PutEpicOrigin(o EpicOrigin) error {
	if o.SessionID == "" || o.OpenedBy == "" {
		return errors.New("an Epic's origin needs its session and what opened it")
	}
	return writeJSON(s.P.originPath(o.SessionID), o)
}

// EpicStop is a stop of an Epic's work that nothing has ended yet: while it
// stands no doorbell is typed into the Epic's agents.
type EpicStop struct {
	SessionID string      `json:"session_id"`
	By        core.Handle `json:"by"`
	At        time.Time   `json:"at"`
	// Unknown is what a later corex wrote here (unknown.go).
	Unknown jsontext.Value `json:",embed"`
}

func (p Paths) stopPath(id string) string { return filepath.Join(p.SessionDir(id), "stopped.json") }

// EpicStop reads the standing stop of the Epic session id.
func (s Store) EpicStop(id string) (EpicStop, bool, error) {
	var st EpicStop
	ok, err := readJSON(s.P.stopPath(id), &st)
	return st, ok, err
}

// PutEpicStop records st as its session's standing stop.
func (s Store) PutEpicStop(st EpicStop) error {
	if st.SessionID == "" {
		return errors.New("a stop needs its Epic's session")
	}
	return writeJSON(s.P.stopPath(st.SessionID), st)
}

// LockEpicStop makes a stop of the Epic session id and a message to its lead
// take turns: what was said last decides whether the stop stands.
func (s Store) LockEpicStop(ctx context.Context, id string) (func(), error) {
	return fsutil.Flock(ctx, s.P.stopPath(id)+".lock")
}

// EndEpicStop ends the standing stop of the Epic session id, if there is one.
func (s Store) EndEpicStop(id string) error {
	if err := os.Remove(s.P.stopPath(id)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
