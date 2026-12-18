package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/loaful/corex/internal/fsutil"
)

// StateVersion is the layout of the state directory this binary writes.
// Raise it when a change makes an earlier version's state unreadable, and
// register the step that brings that state forward in place
// (stateMigrations): `corex install setup` migrates the state directory
// from the version its stamp names to this one, a step at a time, and
// never removes the shared AMQ root, so unread mail survives an upgrade. A
// stamp of a later version than this binary's is never touched.
const StateVersion = 1

// State stamp verdicts (StateStamp.Status).
const (
	StampCurrent   = "current"   // stamped with StateVersion
	StampAbsent    = "absent"    // no state directory, or an empty one: nothing to judge
	StampUnstamped = "unstamped" // state, and no stamp: install setup has not run since it was written
	StampOlder     = "older"     // stamped with an earlier version: install setup migrates it
	StampNewer     = "newer"     // stamped with a later version than this binary writes: left alone
	StampOther     = "other"     // a stamp that does not decode
)

// StateStamp is what the state directory's stamp says.
type StateStamp struct {
	Path    string `json:"path"`
	Status  string `json:"status"`
	Version int    `json:"version,omitempty"` // the stamped version, when one decodes
	Want    int    `json:"want"`
	// Hooks is, by harness kind, the digest of the hook set install setup
	// last installed for it (install.HookDigest); a stamp written before
	// they were recorded has none.
	Hooks map[string]string `json:"hooks,omitempty"`
}

type stateStampFile struct {
	Version int               `json:"version"`
	Hooks   map[string]string `json:"hooks,omitempty"`
}

func (p Paths) stateStamp() string { return filepath.Join(p.Home, "state-version.json") }

// stampLockName is the lock every write of the stamp takes, so that two
// setups' read, merge, and write of it never lose each other's record.
const stampLockName = "state-version.lock"

// lockStateStamp serialises the writes of the state stamp (MigrateState,
// StampHooks); a read needs no lock, since every write is atomic.
func (p Paths) lockStateStamp(ctx context.Context) (func(), error) {
	if err := os.MkdirAll(p.Home, 0o700); err != nil {
		return nil, err
	}
	return fsutil.Flock(ctx, filepath.Join(p.Home, stampLockName))
}

// ReadStateStamp reports the stamp without writing anything.
func (p Paths) ReadStateStamp() (StateStamp, error) {
	st := StateStamp{Path: p.stateStamp(), Want: StateVersion}
	return p.readStateStamp(st)
}

func (p Paths) readStateStamp(st StateStamp) (StateStamp, error) {
	raw, err := os.ReadFile(st.Path)
	if err == nil {
		var f stateStampFile
		if json.Unmarshal(raw, &f) != nil || f.Version < 1 {
			st.Status = StampOther
			return st, nil
		}
		st.Version, st.Hooks = f.Version, f.Hooks
		switch {
		case f.Version == st.Want:
			st.Status = StampCurrent
		case f.Version < st.Want:
			st.Status = StampOlder
		default:
			st.Status = StampNewer
		}
		return st, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return st, err
	}
	entries, err := os.ReadDir(p.Home)
	// The stamp's own lock is not state.
	entries = slices.DeleteFunc(entries, func(d fs.DirEntry) bool { return d.Name() == stampLockName })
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

// stateMigration brings state of version From to From+1, in place. Apply
// may run again after a crash part way (the stamp moves only once it
// returns), so it is idempotent; it never touches the shared AMQ root
// (Root), whose unread mail an upgrade keeps.
type stateMigration struct {
	From  int
	What  string
	Apply func(Paths) error
}

// stateMigrations are the registered steps, one per version below
// StateVersion; version 1 is the first stamped layout, so there are none
// yet.
var stateMigrations []stateMigration

// MigrateState brings the state directory to StateVersion in place and
// reports the stamp as it then stands with each step it applied. Absent
// state is stamped as this version's; unstamped state is the layout before stamps,
// version 1, and is stamped as it is. A stamp of a later version is left
// as it is and refused, as is one that does not decode or an earlier
// version no registered step leads on from: nothing is removed.
func (p Paths) MigrateState(ctx context.Context) (StateStamp, []string, error) {
	return p.migrateState(ctx, StateVersion, stateMigrations)
}

func (p Paths) migrateState(ctx context.Context, want int, steps []stateMigration) (StateStamp, []string, error) {
	unlock, err := p.lockStateStamp(ctx)
	if err != nil {
		return StateStamp{Path: p.stateStamp(), Want: want}, nil, err
	}
	defer unlock()
	st, err := p.readStateStamp(StateStamp{Path: p.stateStamp(), Want: want})
	if err != nil {
		return st, nil, err
	}
	switch st.Status {
	case StampCurrent:
		return st, nil, nil
	case StampAbsent:
		// A fresh state directory is this version's from the start.
		if err := p.writeStamp(want, nil); err != nil {
			return st, nil, err
		}
		st.Version, st.Status = want, StampCurrent
		return st, nil, nil
	case StampNewer:
		return st, nil, fmt.Errorf("%s holds state version %d, which a later corex wrote; this one writes %d and leaves it as it is: run that corex or a later one", p.Home, st.Version, want)
	case StampOther:
		return st, nil, fmt.Errorf("%s does not decode as a state stamp; nothing was migrated: restore it, or remove it if the state under it is this version's", st.Path)
	case StampUnstamped:
		if err := p.writeStamp(1, nil); err != nil {
			return st, nil, err
		}
		st.Version, st.Status = 1, StampOlder
		if want == 1 {
			st.Status = StampCurrent
		}
	}
	var applied []string
	for st.Version < want {
		i := -1
		for j, s := range steps {
			if s.From == st.Version {
				i = j
			}
		}
		if i < 0 {
			return st, applied, fmt.Errorf("no step migrates state version %d to %d; nothing past version %d was changed", st.Version, st.Version+1, st.Version)
		}
		if err := steps[i].Apply(p); err != nil {
			return st, applied, fmt.Errorf("migrate state version %d to %d (%s): %w; run setup again to finish", st.Version, st.Version+1, steps[i].What, err)
		}
		if err := p.writeStamp(st.Version+1, st.Hooks); err != nil {
			return st, applied, err
		}
		applied = append(applied, steps[i].What)
		st.Version++
	}
	st.Status = StampCurrent
	return st, applied, nil
}

// StampHooks records, by harness kind, the digest of the hook set install
// setup installed (install.HookDigest), keeping the other kinds'. The
// state is stamped current first (MigrateState); it is not written
// otherwise.
func (p Paths) StampHooks(ctx context.Context, digests map[string]string) error {
	unlock, err := p.lockStateStamp(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	st, err := p.ReadStateStamp()
	if err != nil {
		return err
	}
	if st.Status != StampCurrent {
		return fmt.Errorf("the state stamp is %s, not current: migrate it first", st.Status)
	}
	hooks := maps.Clone(st.Hooks)
	if hooks == nil {
		hooks = map[string]string{}
	}
	maps.Copy(hooks, digests)
	return p.writeStamp(st.Version, hooks)
}

func (p Paths) writeStamp(version int, hooks map[string]string) error {
	raw, err := json.Marshal(stateStampFile{Version: version, Hooks: hooks})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(p.Home, 0o700); err != nil {
		return err
	}
	return fsutil.WriteAtomic(p.stateStamp(), append(raw, '\n'))
}
