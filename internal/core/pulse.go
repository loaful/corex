package core

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
)

// A session's pulse is who is in it, what each is on, its newest mail, and
// what needs attention: its digest dates a view (ViewCursor.Pulse). The
// pulse holds envelopes and record state only, never a message body.

// PulseMember is one agent of a session as its pulse records it.
type PulseMember struct {
	Handle Handle `json:"handle"`
	Role   string `json:"role,omitempty"`
	Live   bool   `json:"live"`
	Task   string `json:"task,omitempty"`
	// LastMail is the newest message id the agent sent or received.
	LastMail string `json:"last_mail,omitempty"`
	// Attention lists what waits on someone, each "<what>@<since>": a turn
	// that ended in an error, a prompt waiting on the human, a stall.
	Attention []string `json:"attention,omitempty"`
	// HandBack marks the session's hand-back the agent last recorded
	// (store.HandBack: its time and a digest of its body), set only once it
	// is on disk.
	HandBack string `json:"hand_back,omitempty"`
	// Retired marks a departed agent that a session-mate retired as finished
	// (corex agent retire): its leaving is routine, not attention.
	Retired bool `json:"retired,omitempty"`
}

// SessionPulse is a session's pulse.
type SessionPulse struct {
	Members []PulseMember `json:"members"`
}

// Normalize sorts p's members by handle and their attention, so equal
// sessions have equal pulses.
func (p SessionPulse) Normalize() SessionPulse {
	out := SessionPulse{Members: slices.Clone(p.Members)}
	for i := range out.Members {
		out.Members[i].Attention = slices.Clone(out.Members[i].Attention)
		slices.Sort(out.Members[i].Attention)
	}
	slices.SortFunc(out.Members, func(a, b PulseMember) int { return cmp.Compare(a.Handle, b.Handle) })
	return out
}

// Digest is a deterministic fingerprint of p.
func (p SessionPulse) Digest() string {
	b, _ := json.Marshal(p.Normalize())
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Priorities of a message, as amq takes them.
const (
	PriorityUrgent = "urgent"
	PriorityNormal = "normal"
	PriorityLow    = "low"
)
