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
	// Epoch numbers the Epic's stop transitions: the store gives each stop
	// it records the next one, and a clear keeps the epoch of the stop it
	// cleared. A stop set again after a clear is another epoch, so a stop
	// and its clear can never be taken for a later pair with the same words
	// and time (the ABA a blind clear would take).
	Epoch int64 `json:"epoch,omitempty"`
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

// Same reports whether two stops are the same stop of an Epic: a stop's
// identity is the time it was set, by whom, and the epoch the store gave it —
// the epoch tells two stops set at one moment by one hand apart, so a stop
// that ended cannot be taken for the one that replaced it. A stop named
// without an epoch (a record an older corex wrote, and no stop the store
// recorded since) is the stop its words name.
func (st EpicStop) Same(o EpicStop) bool {
	if !st.At.Equal(o.At) || st.By != o.By {
		return false
	}
	return st.Epoch == o.Epoch || st.Epoch == 0 || o.Epoch == 0
}

// nextStopEpoch is the epoch of the Epic's next stop transition: one past
// every stop transition the record holds — the stop that stands, the stop
// last cleared, and the clear of it. The caller holds the stop's change lock.
func (s Store) nextStopEpoch(id string) (int64, error) {
	var last int64
	if st, ok, err := s.EpicStop(id); err != nil {
		return 0, err
	} else if ok && st.Epoch > last {
		last = st.Epoch
	}
	if end, ok, err := s.EpicStopEnd(id); err != nil {
		return 0, err
	} else if ok {
		if end.Stop.Epoch > last {
			last = end.Stop.Epoch
		}
		if end.Epoch > last {
			last = end.Epoch
		}
	}
	return last + 1, nil
}

// PutEpicStop records st as its session's standing stop, under the stop's
// change lock: a stop is set, cleared, and recorded as cleared one at a time.
func (s Store) PutEpicStop(st EpicStop) error {
	if st.SessionID == "" {
		return errors.New("a stop needs its Epic's session")
	}
	unlock, err := s.lockStopChange(context.Background(), st.SessionID)
	if err != nil {
		return err
	}
	defer unlock()
	epoch, err := s.nextStopEpoch(st.SessionID)
	if err != nil {
		return err
	}
	st.Epoch = epoch
	return writeJSON(s.P.stopPath(st.SessionID), st)
}

// PutEpicStopIfNone records st as its session's standing stop only when no
// stop stands: a message that was not mailed puts back the stop it ended, and
// a stop set since it ended that one stays. The read and the write are one
// transition under the stop's change lock.
func (s Store) PutEpicStopIfNone(st EpicStop) error {
	if st.SessionID == "" {
		return errors.New("a stop needs its Epic's session")
	}
	unlock, err := s.lockStopChange(context.Background(), st.SessionID)
	if err != nil {
		return err
	}
	defer unlock()
	if _, ok, err := s.EpicStop(st.SessionID); err != nil || ok {
		return err
	}
	// The stop put back is the very stop that was cleared, epoch and all
	// (what a message that was not mailed restores, and what the fence of a
	// reply that ended it accepts); a stop named without an epoch is a stop
	// set now.
	if st.Epoch == 0 {
		epoch, err := s.nextStopEpoch(st.SessionID)
		if err != nil {
			return err
		}
		st.Epoch = epoch
	}
	return writeJSON(s.P.stopPath(st.SessionID), st)
}

// lockStopChange serialises the transitions of an Epic's stop (setting it,
// clearing it, and recording what cleared it) for the file I/O alone. It is
// not LockEpicStop: a message to the lead holds that one across its whole
// send, and a prompt that resumes an Epic mid-send must not wait for it.
func (s Store) lockStopChange(ctx context.Context, id string) (func(), error) {
	return fsutil.Flock(ctx, s.P.stopPath(id)+".change")
}

// LockEpicStop makes a stop of the Epic session id and a message to its lead
// take turns: what was said last decides whether the stop stands.
func (s Store) LockEpicStop(ctx context.Context, id string) (func(), error) {
	return fsutil.Flock(ctx, s.P.stopPath(id)+".lock")
}

// StopClearer names what cleared a stop of an Epic: the operation of an
// Operator's message (Op, in its Hub's inbox namespace: Hub), or the agent
// whose prompt started a turn past the stop (Agent).
type StopClearer struct {
	Op    string      `json:"op,omitempty"`
	Hub   string      `json:"hub,omitempty"`
	Agent core.Handle `json:"agent,omitempty"`
	// Unknown is what a later corex wrote here (unknown.go).
	Unknown jsontext.Value `json:",embed"`
}

// EpicStopEnd is the record of a stop of an Epic that was cleared: the stop
// it was and what cleared it. It is kept once the stop is ended, so that a
// retry of the message a stop was ended for can tell the stop its own send
// ended from one something else ended (a prompt past the stop resumed it).
type EpicStopEnd struct {
	SessionID string      `json:"session_id"`
	Stop      EpicStop    `json:"stop"`
	Cleared   StopClearer `json:"cleared"`
	At        time.Time   `json:"at"`
	// Epoch is the epoch of the clear transition: the stop transition the
	// Epic's state record was at when the stop was gone (EpicState.StopEpoch).
	// A stop set and cleared again since is another epoch, so a fence
	// expecting the Epic not stopped tells the two apart.
	Epoch int64 `json:"epoch,omitempty"`
	// Unknown is what a later corex wrote here (unknown.go).
	Unknown jsontext.Value `json:",embed"`
}

func (p Paths) stopEndPath(id string) string {
	return filepath.Join(p.SessionDir(id), "stop-ended.json")
}

// EpicStopEnd reads the record of the last stop of the Epic session id that
// was cleared; ok is false when none was.
func (s Store) EpicStopEnd(id string) (EpicStopEnd, bool, error) {
	var end EpicStopEnd
	ok, err := readJSON(s.P.stopEndPath(id), &end)
	return end, ok, err
}

// EndEpicStop ends the standing stop of the Epic session id, if there is one,
// recording what cleared it (by) and when (at): the record is kept whole in
// one file before the stop is gone, so a stop that no longer stands was
// cleared by the name the record carries, and its clear is atomic with it.
// A stop already gone is left as it is, record and all.
func (s Store) EndEpicStop(ctx context.Context, id string, by StopClearer, at time.Time) error {
	unlock, err := s.lockStopChange(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()
	st, ok, err := s.EpicStop(id)
	if err != nil || !ok {
		return err
	}
	return s.endEpicStop(id, st, by, at)
}

// EndEpicStopIf ends the standing stop of the Epic session id only when it is
// still expect: under the stop's change lock the stop is read, compared, and
// cleared with the record of what cleared it, in one transition. cleared
// reports whether this call cleared it; clearedBy names what cleared it when
// this call did not — the recorded clearer when another cleared that very
// stop first, and the zero clearer when the stop then standing is another
// one or none stands.
func (s Store) EndEpicStopIf(ctx context.Context, id string, expect EpicStop, by StopClearer, at time.Time) (cleared bool, clearedBy StopClearer, err error) {
	unlock, err := s.lockStopChange(ctx, id)
	if err != nil {
		return false, clearedBy, err
	}
	defer unlock()
	st, ok, err := s.EpicStop(id)
	if err != nil {
		return false, clearedBy, err
	}
	if !ok {
		end, has, err := s.EpicStopEnd(id)
		if err != nil {
			return false, clearedBy, err
		}
		if has && end.Stop.Same(expect) {
			return false, end.Cleared, nil
		}
		return false, clearedBy, nil
	}
	if !st.Same(expect) {
		return false, clearedBy, nil
	}
	if err := s.endEpicStop(id, st, by, at); err != nil {
		return false, clearedBy, err
	}
	return true, by, nil
}

// endEpicStop writes the record of the stop st of the Epic session id being
// cleared by by at at, and takes the stop away. The caller holds the stop's
// change lock.
func (s Store) endEpicStop(id string, st EpicStop, by StopClearer, at time.Time) error {
	if by.Op == "" && by.Agent == "" {
		return errors.New("a cleared stop needs what cleared it: an Operator's operation or an agent")
	}
	if by.Op != "" && by.Hub == "" {
		return errors.New("an Operator's operation clearing a stop names its Hub")
	}
	epoch, err := s.nextStopEpoch(id)
	if err != nil {
		return err
	}
	end := EpicStopEnd{SessionID: id, Stop: st, Cleared: by, At: at.UTC(), Epoch: epoch}
	if old, has, err := s.EpicStopEnd(id); err == nil && has {
		// A later corex's members of the record stay when a stop is cleared
		// again.
		end.Unknown = old.Unknown
	}
	if err := writeJSON(s.P.stopEndPath(id), end); err != nil {
		return err
	}
	if err := os.Remove(s.P.stopPath(id)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
