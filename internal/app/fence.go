package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fsutil"
	"github.com/loaful/corex/internal/store"
)

// The fence registry. Who runs a command is decided from the records and this
// process's ancestry, and the ancestry must hold whatever environment the
// command runs with: COREX_HOME and HOME pick the state directory, and a
// child that rewrites them (or runs under env -i) would otherwise read
// another directory's records and pass as the user. So every process corex
// starts in the execution plane records itself here, under a directory no
// variable names: /tmp/corex-fence-<uid>, owned by this user and private to
// it. An entry stays until that process is gone.
//
// The entries are one of:
//
//   - consult: a consult's bootstrap (consult_registry.go's fence). The
//     bootstrap is the harness itself, so nothing stays resident.
//   - epic, summon, revive: a launch of an Epic's agent (its lead, a member,
//     a revived one). The bootstrap records its own pid and start time before
//     it execs the harness, so the launch is fenced from its first
//     instruction, before any hook adopts it.
//   - agent: an adopted local agent's process, recorded when it takes its
//     lease and removed when it lets it go.
//
// Rule 0 of the gate: a command whose ancestry holds an execution-plane
// launch (consult, epic, summon, revive) is the execution plane's, whatever
// its environment says and whatever seat it claims; nothing it carries makes
// it the user's.

// FenceRoot is where each user's fence registry lives. It is set at build
// time only (a test binary links its own with -ldflags -X); no environment
// variable moves it.
var FenceRoot = "/tmp"

// The kinds of fence entry.
const (
	FenceConsult = "consult"
	FenceAgent   = "agent"
	FenceEpic    = "epic"
	FenceSummon  = "summon"
	FenceRevive  = "revive"
)

// fenceDir is the fence registry's directory for this user.
func fenceDir() string {
	return filepath.Join(FenceRoot, "corex-fence-"+strconv.Itoa(os.Getuid()))
}

// fenceEntry is one process in the fence registry.
type fenceEntry struct {
	Kind string `json:"kind"`
	// ID is the consult's receipt, or the launch's token or handle.
	ID string `json:"id,omitempty"`
	// Handle and Role are an agent entry's.
	Handle  core.Handle       `json:"handle,omitempty"`
	Role    string            `json:"role,omitempty"`
	Process store.Incarnation `json:"process"`
}

// Execution reports whether the entry is a launch of the execution plane:
// the process it names and everything under it never act as the user or a
// control-plane seat.
func (f fenceEntry) Execution() bool {
	switch f.Kind {
	case FenceConsult, FenceEpic, FenceSummon, FenceRevive:
		return true
	}
	return false
}

func (f fenceEntry) asAgent() agent {
	return agent{
		Identity: store.Identity{
			Handle: f.Handle,
			Role:   f.Role,
		},
		lease: &store.Lease{
			Handle:      f.Handle,
			Incarnation: f.Process,
		},
	}
}

// fenceName is the registry file of one entry: its kind, its pid, and the
// start time of the process it names. A process on a reused pid is another
// entry, so removing a dead one can never remove a live one's.
func fenceName(kind string, inc store.Incarnation) string {
	return kind + "-" + strconv.Itoa(inc.PID) + "-" + strconv.FormatInt(inc.StartTime, 10) + ".json"
}

// registryDir is the fence registry of a consult's bootstrap: its own when a
// test sets one, else the per-user fence.
func (e Env) registryDir() string {
	if e.FenceDir != "" {
		return e.FenceDir
	}
	return fenceDir()
}

// agentRegistryDir is the registry of the adopted agents' processes.
func (e Env) agentRegistryDir() string {
	if e.AgentFenceDir != "" {
		return e.AgentFenceDir
	}
	return e.registryDir()
}

// checkedRegistryFor is the registry directory when it is this user's own
// and private; an error when it is anything else (another user's, open to
// others, a symlink), since then it proves nothing.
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

// writeFenceEntry records f in dir, creating the directory when it is not
// there yet.
func writeFenceEntry(dir string, f fenceEntry) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if _, _, err := checkedRegistryFor(dir, "fence"); err != nil {
		return err
	}
	b, err := json.Marshal(f)
	if err != nil {
		return err
	}
	return fsutil.WriteAtomic(filepath.Join(dir, fenceName(f.Kind, f.Process)), b)
}

// fenceEntries returns the entries of dir whose process is among ancestors
// and still runs as the one recorded (its start time now), nearest first. An
// entry of a process that is gone, or of another incarnation on the same
// pid, is ignored. A corrupt entry or a registry that cannot be read is an
// error: nothing then tells what runs above the command.
func fenceEntries(dir string, ancestors []proc) ([]fenceEntry, error) {
	_, ok, err := checkedRegistryFor(dir, "fence")
	if err != nil || !ok {
		return nil, err
	}
	names, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	byPID := map[int][]string{}
	for _, d := range names {
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".json") {
			continue
		}
		parts := strings.Split(strings.TrimSuffix(d.Name(), ".json"), "-")
		if len(parts) != 3 {
			continue
		}
		pid, err := strconv.Atoi(parts[1])
		if err != nil {
			continue
		}
		byPID[pid] = append(byPID[pid], d.Name())
	}
	var found []fenceEntry
	for _, p := range ancestors {
		if p.PID <= 1 {
			continue
		}
		for _, name := range byPID[p.PID] {
			path := filepath.Join(dir, name)
			b, err := os.ReadFile(path)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, err
			}
			var f fenceEntry
			if err := json.Unmarshal(b, &f); err != nil {
				return nil, fmt.Errorf("the fence entry %s: %w", path, err)
			}
			if f.Process.PID != p.PID {
				return nil, fmt.Errorf("the fence entry %s names another process", path)
			}
			st, err := startTimeOf(p.PID)
			if err != nil || st != f.Process.StartTime {
				continue // the process is gone, or the pid is another's now
			}
			found = append(found, f)
		}
	}
	return found, nil
}

// legacyConsultDir is where a corex that kept consult fences apart from the
// rest of the execution plane recorded them, <FenceRoot>/corex-consult-<uid>,
// one file per process, <pid>.json. It is read and never written: a consult
// bootstrap that ran under an earlier version is fenced still, until that
// process exits.
func legacyConsultDir() string {
	return filepath.Join(FenceRoot, "corex-consult-"+strconv.Itoa(os.Getuid()))
}

// legacyConsultFence is the registered consult process among ancestors in the
// legacy registry, when one is: the same pid and the start time it recorded.
func (e Env) legacyConsultFence(ancestors []proc) (fenceEntry, bool, error) {
	if e.FenceDir != "" {
		return fenceEntry{}, false, nil
	}
	dir, ok, err := checkedRegistryFor(legacyConsultDir(), "consult fence")
	if err != nil || !ok {
		return fenceEntry{}, false, err
	}
	for _, p := range ancestors {
		if p.PID <= 1 {
			continue
		}
		path := filepath.Join(dir, strconv.Itoa(p.PID)+".json")
		b, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return fenceEntry{}, false, err
		}
		var old struct {
			Receipt string            `json:"receipt"`
			Process store.Incarnation `json:"process"`
		}
		if err := json.Unmarshal(b, &old); err != nil {
			return fenceEntry{}, false, fmt.Errorf("the consult fence entry %s: %w", path, err)
		}
		st, err := startTimeOf(p.PID)
		if err != nil || st != old.Process.StartTime {
			continue
		}
		return fenceEntry{Kind: FenceConsult, ID: old.Receipt, Process: old.Process}, true, nil
	}
	return fenceEntry{}, false, nil
}

// fencedLaunch is the nearest execution-plane launch among ancestors, when
// one is: Rule 0 of the gate.
func (e Env) fencedLaunch(ancestors []proc) (fenceEntry, bool, error) {
	entries, err := fenceEntries(e.registryDir(), ancestors)
	if err != nil {
		return fenceEntry{}, false, err
	}
	for _, f := range entries {
		if f.Execution() {
			return f, true, nil
		}
	}
	return e.legacyConsultFence(ancestors)
}

// registerFence records inc as the consult receipt id's bootstrap process.
func (e Env) registerFence(id string, inc store.Incarnation) error {
	return writeFenceEntry(e.registryDir(), fenceEntry{Kind: FenceConsult, ID: id, Process: inc})
}

// fencedAncestor is the registered consult process among ancestors, when one
// is: the same pid with the start time it registered.
func (e Env) fencedAncestor(ancestors []proc) (fenceEntry, bool, error) {
	entries, err := fenceEntries(e.registryDir(), ancestors)
	if err != nil {
		return fenceEntry{}, false, err
	}
	for _, f := range entries {
		if f.Kind == FenceConsult {
			return f, true, nil
		}
	}
	return e.legacyConsultFence(ancestors)
}

// registerLaunch records inc as the process a launch of kind started, so
// everything that descends from it is the execution plane's from its first
// instruction.
func (e Env) registerLaunch(kind, id string, inc store.Incarnation) error {
	return writeFenceEntry(e.registryDir(), fenceEntry{Kind: kind, ID: id, Process: inc})
}

// registerAgentFence records a live local agent's process incarnation, handle,
// and role in the fence registry. It returns registered=true with the resolved
// incarnation when an entry was written, registered=false with nil error when
// the lease is not a live local process (remote server, PID <= 1, or already
// exited), and an error if a live local process's start time cannot be read or
// the registry cannot be written.
func (e Env) registerAgentFence(id store.Identity, lease store.Lease) (bool, store.Incarnation, error) {
	if !localServer(lease.Server) || lease.Incarnation.PID <= 1 {
		return false, store.Incarnation{}, nil
	}
	inc := lease.Incarnation
	if inc.StartTime == 0 {
		st, err := startTimeOf(inc.PID)
		if err != nil {
			if processGone(inc.PID) {
				return false, store.Incarnation{}, nil
			}
			return false, store.Incarnation{}, fmt.Errorf("read process start time for pid %d: %w", inc.PID, err)
		}
		inc.StartTime = st
	}
	if err := writeFenceEntry(e.agentRegistryDir(), fenceEntry{Kind: FenceAgent, Handle: id.Handle, Role: id.Role, Process: inc}); err != nil {
		return false, store.Incarnation{}, err
	}
	// Another incarnation's entry for this pid is a dead process's (this one
	// holds the pid now), so it cannot be a live agent's to lose.
	if names, err := filepath.Glob(filepath.Join(e.agentRegistryDir(), FenceAgent+"-"+strconv.Itoa(inc.PID)+"-*.json")); err == nil {
		for _, n := range names {
			if filepath.Base(n) != fenceName(FenceAgent, inc) {
				_ = os.Remove(n)
			}
		}
	}
	return true, inc, nil
}

// unregisterAgentFence removes lease's entry from the fence registry only
// when lease is on this machine and matches the exact registered process
// incarnation. Non-local leases and leases with an unknown start time are
// ignored so they can never remove another local agent's registration.
func (e Env) unregisterAgentFence(lease store.Lease) error {
	inc := lease.Incarnation
	if !localServer(lease.Server) || inc.PID <= 1 || inc.StartTime == 0 {
		return nil
	}
	dir, ok, err := checkedRegistryFor(e.agentRegistryDir(), "fence")
	if err != nil || !ok {
		return err
	}
	if err := os.Remove(filepath.Join(dir, fenceName(FenceAgent, inc))); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// fencedAgents returns every registered live agent process among ancestors,
// nearest first.
func (e Env) fencedAgents(ancestors []proc) ([]fenceEntry, error) {
	entries, err := fenceEntries(e.agentRegistryDir(), ancestors)
	if err != nil {
		return nil, err
	}
	var found []fenceEntry
	for _, f := range entries {
		if f.Kind == FenceAgent {
			found = append(found, f)
		}
	}
	return found, nil
}
