package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fsutil"
)

// A consult (app: consult open) is one launch of a consultant in a tab of a
// live Hub session. Its receipt is the one record of that launch, kept
// outside the session's policy and every Epic record: it is written before
// Rex is asked for the tab, the launch's pre-exec bootstrap binds its
// process to it, adoption is authenticated against it, and close stamps it.
// A receipt is never deleted: an op id replays its outcome after close too.

// ConsultReceipt is one consult launch.
type ConsultReceipt struct {
	// ID is the launch nonce: what the launch carries in ConsultEnv and the
	// bootstrap's argument, and the receipt's file name.
	ID string `json:"id"`
	// OpID names the request; RequestHash is what was asked under it.
	OpID        string `json:"op_id,omitempty"`
	RequestHash string `json:"request_hash"`
	// Server, SessionID, and Hub are the host: the live Hub session the tab
	// opens in, and its Hub key.
	Server    string      `json:"server"`
	SessionID string      `json:"session_id"`
	Hub       core.HubKey `json:"hub,omitempty"`
	Harness   core.Kind   `json:"harness"`
	Cwd       string      `json:"cwd"`
	Name      string      `json:"name"`
	// Opener is the personal agent that opened it; "" for an outside
	// Operator (the user's shell, a Desktop agent).
	Opener core.Handle `json:"opener,omitempty"`
	// State is how far the launch got: ConsultPending from the first write
	// (before Rex is asked for the tab), ConsultBound once Rex's reply named
	// Window and Block. A receipt that is pending when no open is running
	// lost its reply: the tab may exist, and nothing can tell which, so it
	// fails closed.
	State  string `json:"state"`
	Window string `json:"window,omitempty"`
	Block  string `json:"block,omitempty"`
	// Process is the launch's bootstrap process, recorded by the bootstrap
	// itself before it executes the harness (the same process after exec).
	Process Incarnation `json:"process,omitzero"`
	// Handle is the consultant's AMQ handle once adopted: written once by
	// its adoption (PutConsultHandle), in a file of its own, so no receipt
	// write races it.
	Handle   core.Handle `json:"-"`
	OpenedAt time.Time   `json:"opened_at"`
	ClosedAt time.Time   `json:"closed_at,omitzero"`
	// Closed says how it ended: ConsultClosed (consult close) or
	// ConsultExited (its tab or harness went away on its own).
	Closed string `json:"closed,omitempty"`
}

// How far a launch got (ConsultReceipt.State).
const (
	ConsultPending = "pending"
	ConsultBound   = "bound"
)

// Bound reports whether Rex confirmed the consult's tab.
func (r ConsultReceipt) Bound() bool {
	return r.State == ConsultBound && r.Block != "" && r.Window != ""
}

// How a consult ended (ConsultReceipt.Closed).
const (
	ConsultClosed = "closed"
	ConsultExited = "exited"
)

// Open reports whether the consult has not ended.
func (r ConsultReceipt) Open() bool { return r.ClosedAt.IsZero() }

func (p Paths) consults() string { return filepath.Join(p.Home, "consults") }

func (s Store) consultPath(id string) string {
	return filepath.Join(s.P.consults(), fileKey(id)+".json")
}

// opIndexPath is where the receipt id an op id named is kept: one file per
// op id, under a hash so an op id of any spelling names one file.
func (s Store) opIndexPath(opID string) string {
	sum := sha256.Sum256([]byte(opID))
	return filepath.Join(s.P.consults(), "ops", hex.EncodeToString(sum[:16]))
}

// LockConsult serialises the transitions of one consult launch (open,
// bind, close): the global lifecycle lock is never held across Rex calls.
func (s Store) LockConsult(ctx context.Context, id string) (func(), error) {
	return fsutil.Flock(ctx, filepath.Join(s.P.consults(), "locks", fileKey(id)+".lock"))
}

// LockConsultOp serialises opens that name one op id.
func (s Store) LockConsultOp(ctx context.Context, opID string) (func(), error) {
	sum := sha256.Sum256([]byte(opID))
	return fsutil.Flock(ctx, filepath.Join(s.P.consults(), "locks", "op-"+hex.EncodeToString(sum[:16])+".lock"))
}

// PutConsult writes r whole: a reader sees the old receipt or the new one.
// The caller holds the receipt's LockConsult. An op id is indexed once, to the first
// receipt that named it.
func (s Store) PutConsult(r ConsultReceipt) error {
	if r.ID == "" || r.SessionID == "" || r.State == "" {
		return errors.New("a consult receipt needs its id and its session")
	}
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if err := fsutil.WriteAtomic(s.consultPath(r.ID), b); err != nil {
		return err
	}
	if r.OpID == "" {
		return nil
	}
	if _, err := os.Stat(s.opIndexPath(r.OpID)); err == nil {
		return nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return fsutil.WriteAtomic(s.opIndexPath(r.OpID), []byte(r.ID))
}

func (s Store) consultHandlePath(id string) string {
	return filepath.Join(s.P.consults(), fileKey(id)+".handle")
}

// PutConsultHandle records h as receipt id's consultant, once: a second
// handle is refused.
func (s Store) PutConsultHandle(id string, h core.Handle) error {
	b, err := os.ReadFile(s.consultHandlePath(id))
	switch {
	case err == nil && core.Handle(b) == h:
		return nil
	case err == nil:
		return fmt.Errorf("consult %s is already %s's", id, b)
	case !errors.Is(err, fs.ErrNotExist):
		return err
	}
	return fsutil.WriteAtomic(s.consultHandlePath(id), []byte(h))
}

func (s Store) withHandle(r ConsultReceipt) (ConsultReceipt, error) {
	b, err := os.ReadFile(s.consultHandlePath(r.ID))
	if err == nil {
		r.Handle = core.Handle(b)
		return r, nil
	}
	if errors.Is(err, fs.ErrNotExist) {
		return r, nil
	}
	return r, err
}

// Consult reads the receipt id; ok is false when there is none.
func (s Store) Consult(id string) (ConsultReceipt, bool, error) {
	var r ConsultReceipt
	if id == "" {
		return r, false, nil
	}
	b, err := os.ReadFile(s.consultPath(id))
	if errors.Is(err, fs.ErrNotExist) {
		return r, false, nil
	}
	if err != nil {
		return r, false, err
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return r, false, fmt.Errorf("decode the consult receipt %s: %w", id, err)
	}
	r, err = s.withHandle(r)
	return r, err == nil, err
}

// ConsultByOp reads the receipt op id names; ok is false when none does.
func (s Store) ConsultByOp(opID string) (ConsultReceipt, bool, error) {
	if opID == "" {
		return ConsultReceipt{}, false, nil
	}
	b, err := os.ReadFile(s.opIndexPath(opID))
	if errors.Is(err, fs.ErrNotExist) {
		return ConsultReceipt{}, false, nil
	}
	if err != nil {
		return ConsultReceipt{}, false, err
	}
	return s.Consult(string(b))
}

// Consults reads every receipt, oldest first.
func (s Store) Consults() ([]ConsultReceipt, error) {
	entries, err := os.ReadDir(s.P.consults())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []ConsultReceipt
	for _, en := range entries {
		if en.IsDir() || filepath.Ext(en.Name()) != ".json" {
			continue
		}
		b, err := os.ReadFile(filepath.Join(s.P.consults(), en.Name()))
		if err != nil {
			return nil, err
		}
		var r ConsultReceipt
		if err := json.Unmarshal(b, &r); err != nil {
			return nil, fmt.Errorf("decode the consult receipt %s: %w", en.Name(), err)
		}
		if r, err = s.withHandle(r); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b ConsultReceipt) int { return a.OpenedAt.Compare(b.OpenedAt) })
	return out, nil
}
