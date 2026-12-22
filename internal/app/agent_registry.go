package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fsutil"
	"github.com/loaful/corex/internal/store"
)

// The per-UID agent process registry. Like the consult fence registry
// (consult_registry.go), it lives under build-time FenceRoot with no
// environment-variable override (/tmp/corex-agents-<uid>, mode 0700).
// Every adopted local agent records its process incarnation, handle, role,
// and delegated flag here when acquiring a lease, and removes it on lease
// release. HumanGate, OperatorGate, ReaderGate, and ApproverGate query this registry in
// addition to e.agents() so redirecting COREX_HOME or HOME to an empty
// directory cannot bypass principal separation.

// agentRegistryDir is the per-UID agent process registry directory.
func agentRegistryDir() string {
	return filepath.Join(FenceRoot, "corex-agents-"+strconv.Itoa(os.Getuid()))
}

// agentFenceEntry is one live agent process in the per-UID agent registry.
type agentFenceEntry struct {
	Handle    core.Handle       `json:"handle"`
	Role      string            `json:"role,omitempty"`
	Delegated bool              `json:"delegated,omitempty"`
	Process   store.Incarnation `json:"process"`
}

// UnmarshalJSON decodes an entry, reading the delegated bit of one written
// before its rename (store.DecodeDelegated).
func (f *agentFenceEntry) UnmarshalJSON(b []byte) error {
	type plain agentFenceEntry
	if err := json.Unmarshal(b, (*plain)(f)); err != nil {
		return err
	}
	return store.DecodeDelegated(b, &f.Delegated)
}

func (f agentFenceEntry) asAgent() agent {
	return agent{
		Identity: store.Identity{
			Handle:    f.Handle,
			Role:      f.Role,
			Delegated: f.Delegated,
		},
		lease: &store.Lease{
			Handle:      f.Handle,
			Incarnation: f.Process,
		},
	}
}

func (e Env) agentRegistryDir() string {
	if e.AgentFenceDir != "" {
		return e.AgentFenceDir
	}
	return agentRegistryDir()
}

// registerAgentFence records a live local agent's process incarnation, handle,
// role, and delegated flag in the per-UID agent registry. It returns
// registered=true with the resolved incarnation when an entry was written,
// registered=false with nil error when the lease is not a live local process
// (remote server, PID <= 1, or already exited), and an error if a live local
// process's start time cannot be read or the registry cannot be written.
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
	dir := e.agentRegistryDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false, store.Incarnation{}, err
	}
	if _, _, err := checkedRegistryFor(dir, "agent fence"); err != nil {
		return false, store.Incarnation{}, err
	}
	b, err := json.Marshal(agentFenceEntry{
		Handle:    id.Handle,
		Role:      id.Role,
		Delegated: id.Delegated,
		Process:   inc,
	})
	if err != nil {
		return false, store.Incarnation{}, err
	}
	if err := fsutil.WriteAtomic(filepath.Join(dir, agentFenceName(inc)), b); err != nil {
		return false, store.Incarnation{}, err
	}
	// Another incarnation's entry for this pid is a dead process's (this one
	// holds the pid now), so it cannot be a live agent's to lose.
	if names, err := filepath.Glob(filepath.Join(dir, strconv.Itoa(inc.PID)+"-*.json")); err == nil {
		for _, n := range names {
			if filepath.Base(n) != agentFenceName(inc) {
				_ = os.Remove(n)
			}
		}
	}
	return true, inc, nil
}

// agentFenceName is the registry file of one process incarnation. Each
// incarnation has its own file, so removing a dead incarnation's entry can
// never remove the one a new process on the reused pid wrote.
func agentFenceName(inc store.Incarnation) string {
	return strconv.Itoa(inc.PID) + "-" + strconv.FormatInt(inc.StartTime, 10) + ".json"
}

// unregisterAgentFence removes lease's entry from the per-UID agent registry
// only when lease is on this machine and matches the exact registered process
// incarnation. Non-local leases and leases with an unknown start time are
// ignored so they can never remove another local agent's registration.
func (e Env) unregisterAgentFence(lease store.Lease) error {
	inc := lease.Incarnation
	if !localServer(lease.Server) || inc.PID <= 1 || inc.StartTime == 0 {
		return nil
	}
	dir, ok, err := checkedRegistryFor(e.agentRegistryDir(), "agent fence")
	if err != nil || !ok {
		return err
	}
	if err := os.Remove(filepath.Join(dir, agentFenceName(inc))); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// fencedAgents returns every registered live agent process among ancestors,
// nearest first: the entry of the pid's current incarnation (its start time
// now). A dead incarnation's entry is ignored, never removed here: the pid's
// next registration prunes it. Any registry tamper or corrupt entry returns
// an error so callers fail closed.
func (e Env) fencedAgents(ancestors []proc) ([]agentFenceEntry, error) {
	dir, ok, err := checkedRegistryFor(e.agentRegistryDir(), "agent fence")
	if err != nil || !ok {
		return nil, err
	}
	var found []agentFenceEntry
	for _, p := range ancestors {
		if p.PID <= 1 {
			continue
		}
		names, err := filepath.Glob(filepath.Join(dir, strconv.Itoa(p.PID)+"-*.json"))
		if err != nil {
			return nil, err
		}
		if len(names) == 0 {
			continue
		}
		st, err := startTimeOf(p.PID)
		if err != nil {
			continue
		}
		path := filepath.Join(dir, agentFenceName(store.Incarnation{PID: p.PID, StartTime: st}))
		b, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		var f agentFenceEntry
		if err := json.Unmarshal(b, &f); err != nil {
			return nil, fmt.Errorf("the agent fence entry %s: %w", path, err)
		}
		if f.Process.PID != p.PID || f.Process.StartTime != st {
			return nil, fmt.Errorf("the agent fence entry %s is invalid", path)
		}
		found = append(found, f)
	}
	return found, nil
}
