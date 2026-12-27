package store

import (
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/loaful/corex/internal/core"
)

func (p Paths) policyPath(id string) string { return filepath.Join(p.SessionDir(id), "policy.json") }

// Kinds of SessionPolicy.
const (
	// PolicyHub: the session is a Hub's, which holds personal agents only.
	PolicyHub = "hub"
	// PolicyEpic: the session is an Epic's, which holds no personal agent.
	PolicyEpic = "epic"
)

// SessionPolicy is what a Rex session is for (Claim C25): a Hub's, which
// holds only personal agents, or an Epic's, which holds the crew that works
// its goal and never a personal agent. A record written before policies had
// a kind (Kind "") is an Epic's: only epic wrote one then.
//
// With Delegated, every agent an Epic's session launches or resumes, other
// than a personal agent, runs with ME_LANE=delegated: a request for
// engineering work authorizes no later outward message, so those stage for
// the human instead. CreatedBy is the personal agent whose epic opened the
// session, or the first personal agent a Hub session adopted. HubKey names
// the Hub of a Hub session; LeadRole, LeadHandle, and Crew describe an Epic.
// A Hub session's policy stays when its last personal agent leaves.
type SessionPolicy struct {
	Kind       string      `json:"kind,omitempty"`
	SessionID  string      `json:"session_id"`
	Server     string      `json:"server,omitempty"`
	HubKey     core.HubKey `json:"hub_key,omitempty"`
	LeadRole   string      `json:"lead_role,omitempty"`
	LeadHandle core.Handle `json:"lead_handle,omitempty"`
	Crew       string      `json:"crew,omitempty"`
	OpenOpID   string      `json:"open_op_id,omitempty"`
	Delegated  bool        `json:"delegated"`
	CreatedBy  core.Handle `json:"created_by,omitempty"`
	CreatedAt  time.Time   `json:"created_at"`
	// Unknown is what a later corex wrote here (unknown.go).
	Unknown jsontext.Value `json:",embed"`
}

// UnmarshalJSON decodes a policy, reading the delegated bit of one written
// before its rename (DecodeDelegated).
func (p *SessionPolicy) UnmarshalJSON(b []byte) error {
	type plain SessionPolicy
	if err := json.Unmarshal(b, (*plain)(p)); err != nil {
		return err
	}
	if err := DecodeDelegated(b, &p.Delegated); err != nil {
		return err
	}
	return dropUnknown(&p.Unknown, legacyDelegatedKey)
}

// Hub reports whether p is a Hub session's policy.
func (p SessionPolicy) Hub() bool { return p.Kind == PolicyHub }

// Epic reports whether p is an Epic session's policy, a record without a
// kind included.
func (p SessionPolicy) Epic() bool { return p.Kind == PolicyEpic || p.Kind == "" && p.SessionID != "" }

// Host is the host mode p gives its session (core.HostMode): the one place
// a recorded policy is read as a Hub's or an Epic's. The zero policy (none
// recorded) gives none.
func (p SessionPolicy) Host() core.HostMode {
	switch {
	case p.Hub():
		return core.HostHub
	case p.Epic():
		return core.HostEpic
	}
	return core.HostNone
}

// SessionPolicy reads the policy of Rex session sessionID; ok is false when
// the session has none (no epic opened it, and no Hub adopted a personal
// agent in it).
func (s Store) SessionPolicy(sessionID string) (SessionPolicy, bool, error) {
	if sessionID == "" {
		return SessionPolicy{}, false, nil
	}
	return readSessionPolicy(s.P.policyPath(sessionID), sessionID)
}

func readSessionPolicy(path, session string) (SessionPolicy, bool, error) {
	var p SessionPolicy
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return p, false, nil
	}
	if err != nil {
		return p, false, err
	}
	if err := json.Unmarshal(b, &p); err != nil {
		return p, false, fmt.Errorf("decode the session policy (an Epic policy or a Hub policy) of %s: %w", session, err)
	}
	if p.Kind != "" && p.Kind != PolicyHub && p.Kind != PolicyEpic {
		return p, false, fmt.Errorf("the policy of session %s has kind %q, neither %s nor %s", session, p.Kind, PolicyHub, PolicyEpic)
	}
	return p, true, nil
}

// PutSessionPolicy records p as its session's policy, whole: a reader sees
// the old policy or the new one, never a mix.
func (s Store) PutSessionPolicy(p SessionPolicy) error {
	if p.SessionID == "" {
		return errors.New("a session policy needs its session")
	}
	if p.Kind != PolicyHub && p.Kind != PolicyEpic {
		return fmt.Errorf("a session policy is a %s's or an %s's, not %q", PolicyHub, PolicyEpic, p.Kind)
	}
	return writeJSON(s.P.policyPath(p.SessionID), p)
}

// SessionPolicies scans every recorded policy.json under SessionsDir, sorted by
// SessionID. Sessions without a policy.json are skipped; an unreadable or
// malformed policy.json returns an error.
func (s Store) SessionPolicies() ([]SessionPolicy, error) {
	entries, err := os.ReadDir(s.P.SessionsDir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list session policies: %w", err)
	}
	var out []SessionPolicy
	for _, ent := range entries {
		if !ent.IsDir() || strings.HasPrefix(ent.Name(), ".") {
			continue
		}
		p, ok, err := readSessionPolicy(filepath.Join(s.P.SessionsDir(), ent.Name(), "policy.json"), ent.Name())
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b SessionPolicy) int { return strings.Compare(a.SessionID, b.SessionID) })
	return out, nil
}
