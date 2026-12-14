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
// and unattended flag here when acquiring a lease, and removes it on lease
// release. HumanGate, OperatorGate, and ApproverGate query this registry in
// addition to e.agents() so redirecting COREX_HOME or HOME to an empty
// directory cannot bypass principal separation.

// agentRegistryDir is the per-UID agent process registry directory.
func agentRegistryDir() string {
	return filepath.Join(FenceRoot, "corex-agents-"+strconv.Itoa(os.Getuid()))
}

// agentFenceEntry is one live agent process in the per-UID agent registry.
type agentFenceEntry struct {
	Handle     core.Handle       `json:"handle"`
	Role       string            `json:"role,omitempty"`
	Unattended bool              `json:"unattended,omitempty"`
	Process    store.Incarnation `json:"process"`
}

func (f agentFenceEntry) asAgent() agent {
	return agent{
		Identity: store.Identity{
			Handle:     f.Handle,
			Role:       f.Role,
			Unattended: f.Unattended,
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
// role, and unattended flag in the per-UID agent registry.
func (e Env) registerAgentFence(id store.Identity, lease store.Lease) error {
	if !localServer(lease.Server) || lease.Incarnation.PID <= 1 {
		return nil
	}
	inc := lease.Incarnation
	if inc.StartTime == 0 {
		st, err := startTimeOf(inc.PID)
		if err != nil {
			return nil
		}
		inc.StartTime = st
	}
	dir := e.agentRegistryDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if _, _, err := checkedRegistryFor(dir, "agent fence"); err != nil {
		return err
	}
	b, err := json.Marshal(agentFenceEntry{
		Handle:     id.Handle,
		Role:       id.Role,
		Unattended: id.Unattended,
		Process:    inc,
	})
	if err != nil {
		return err
	}
	return fsutil.WriteAtomic(filepath.Join(dir, strconv.Itoa(inc.PID)+".json"), b)
}

// unregisterAgentFence removes inc's entry from the per-UID agent registry
// when it still belongs to inc (or its process is gone / start time changed).
func (e Env) unregisterAgentFence(inc store.Incarnation) error {
	if inc.PID <= 1 {
		return nil
	}
	dir, ok, err := checkedRegistryFor(e.agentRegistryDir(), "agent fence")
	if err != nil || !ok {
		return err
	}
	path := filepath.Join(dir, strconv.Itoa(inc.PID)+".json")
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var f agentFenceEntry
	if err := json.Unmarshal(b, &f); err == nil {
		same := inc.StartTime == 0 || f.Process.StartTime == inc.StartTime
		if !same {
			// Another incarnation now owns this PID's entry; only remove if dead/stale.
			if st, err := startTimeOf(inc.PID); err == nil && st == f.Process.StartTime {
				return nil
			}
		}
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// fencedAgents returns every registered live agent process among ancestors,
// nearest first: the same pid with the start time it registered. Entries whose
// PID now belongs to another process (start time mismatch) are pruned. Any
// registry tamper or corrupt entry returns an error so callers fail closed.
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
		path := filepath.Join(dir, strconv.Itoa(p.PID)+".json")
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
		if f.Process.PID != p.PID || f.Process.StartTime == 0 {
			return nil, fmt.Errorf("the agent fence entry %s is invalid", path)
		}
		st, err := startTimeOf(p.PID)
		switch {
		case err == nil && st == f.Process.StartTime:
			found = append(found, f)
		case err == nil:
			_ = os.Remove(path) // another process took the pid
		}
	}
	return found, nil
}
