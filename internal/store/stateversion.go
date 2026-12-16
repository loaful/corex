package store

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/loaful/corex/internal/fsutil"
)

// StateVersion is the layout of the state directory this binary writes.
// Raise it when a change makes an earlier version's state unreadable; the
// adapter keeps no compatibility with such state and migrates none
// (README, Upgrading), so install status tells whoever finds an older stamp
// to follow the upgrade steps.
const StateVersion = 1

// State stamp verdicts (StateStamp.Status).
const (
	StampCurrent   = "current"   // stamped with StateVersion
	StampAbsent    = "absent"    // no state directory, or an empty one: nothing to judge
	StampUnstamped = "unstamped" // state, and no stamp: install setup has not run since it was written
	StampOther     = "other"     // stamped with another version, or a stamp that does not decode
)

// StateStamp is what the state directory's stamp says.
type StateStamp struct {
	Path    string `json:"path"`
	Status  string `json:"status"`
	Version int    `json:"version,omitempty"` // the stamped version, when one decodes
	Want    int    `json:"want"`
}

type stateStampFile struct {
	Version int `json:"version"`
}

func (p Paths) stateStamp() string { return filepath.Join(p.Home, "state-version.json") }

// ReadStateStamp reports the stamp without writing anything.
func (p Paths) ReadStateStamp() (StateStamp, error) {
	st := StateStamp{Path: p.stateStamp(), Want: StateVersion}
	raw, err := os.ReadFile(st.Path)
	if err == nil {
		var f stateStampFile
		if json.Unmarshal(raw, &f) != nil {
			st.Status = StampOther
			return st, nil
		}
		st.Version = f.Version
		st.Status = StampOther
		if f.Version == StateVersion {
			st.Status = StampCurrent
		}
		return st, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return st, err
	}
	entries, err := os.ReadDir(p.Home)
	switch {
	case errors.Is(err, fs.ErrNotExist) || err == nil && len(entries) == 0:
		st.Status = StampAbsent
	case err != nil:
		return st, err
	default:
		st.Status = StampUnstamped
	}
	return st, nil
}

// StampState writes StateVersion into the state directory when it has no
// stamp yet, and reports the stamp as it then stands. A stamp of another
// version is kept: the state under it is not this binary's to claim.
func (p Paths) StampState() (StateStamp, error) {
	st, err := p.ReadStateStamp()
	if err != nil || st.Status == StampCurrent || st.Status == StampOther {
		return st, err
	}
	raw, err := json.Marshal(stateStampFile{Version: StateVersion})
	if err != nil {
		return st, err
	}
	if err := fsutil.WriteAtomic(st.Path, append(raw, '\n')); err != nil {
		return st, err
	}
	st.Status, st.Version = StampCurrent, StateVersion
	return st, nil
}
