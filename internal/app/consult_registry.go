package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"syscall"

	"github.com/loaful/corex/internal/fsutil"
	"github.com/loaful/corex/internal/store"
)

// The fence registry. The fence must hold whatever environment a consult's
// process runs with: COREX_HOME and HOME pick the state
// directory, and a child that rewrites them (or runs under env -i) would
// otherwise read another directory's receipts and pass as the user. So
// every consult bootstrap also records its process under a directory no
// variable names: /tmp/corex-consult-<uid>, owned by this user and
// private to it. Each entry is the bootstrap's incarnation. An entry stays
// until that process is gone, whatever its receipt says: a process that
// outlives its closed consult is still the consult's.

// FenceRoot is where each user's fence registry lives. It is set at build
// time only (a test binary links its own with -ldflags -X); no environment
// variable moves it.
var FenceRoot = "/tmp"

// consultRegistryDir is the fence registry's directory for this user.
func consultRegistryDir() string {
	return filepath.Join(FenceRoot, "corex-consult-"+strconv.Itoa(os.Getuid()))
}

// fenceEntry is one consult process in the registry.
type fenceEntry struct {
	Receipt string            `json:"receipt"`
	Process store.Incarnation `json:"process"`
}

func (e Env) registryDir() string {
	if e.FenceDir != "" {
		return e.FenceDir
	}
	return consultRegistryDir()
}

// checkedRegistry is the registry directory when it is this user's own
// and private; an error when it is anything else (another user's, open to
// others, a symlink), since then it proves nothing.
func checkedRegistry(dir string) (string, bool, error) {
	return checkedRegistryFor(dir, "consult fence")
}

func checkedRegistryFor(dir, label string) (string, bool, error) {
	st, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return dir, false, nil
	}
	if err != nil {
		return dir, false, err
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !st.IsDir() || !ok || int(sys.Uid) != os.Getuid() || st.Mode().Perm()&0o077 != 0 {
		return dir, false, fmt.Errorf("the %s registry %s is not a private directory of this user", label, dir)
	}
	return dir, true, nil
}

// registerFence records inc as receipt id's bootstrap process.
func (e Env) registerFence(id string, inc store.Incarnation) error {
	dir := e.registryDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if _, _, err := checkedRegistry(dir); err != nil {
		return err
	}
	b, err := json.Marshal(fenceEntry{Receipt: id, Process: inc})
	if err != nil {
		return err
	}
	return fsutil.WriteAtomic(filepath.Join(dir, strconv.Itoa(inc.PID)+".json"), b)
}

// fencedAncestor is the registered consult process among ancestors, when
// one is: the same pid with the start time it registered. An entry whose
// process is gone is pruned.
func (e Env) fencedAncestor(ancestors []proc) (fenceEntry, bool, error) {
	dir, ok, err := checkedRegistry(e.registryDir())
	if err != nil || !ok {
		return fenceEntry{}, false, err
	}
	for _, p := range ancestors {
		path := filepath.Join(dir, strconv.Itoa(p.PID)+".json")
		b, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return fenceEntry{}, false, err
		}
		var f fenceEntry
		if err := json.Unmarshal(b, &f); err != nil {
			return fenceEntry{}, false, fmt.Errorf("the consult fence entry %s: %w", path, err)
		}
		st, err := processStartTime(p.PID)
		switch {
		case err == nil && st == f.Process.StartTime:
			return f, true, nil
		case err == nil:
			_ = os.Remove(path) // another process took the pid
		}
	}
	return fenceEntry{}, false, nil
}
