package store

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/loaful/corex/internal/fsutil"
)

// ACPSession is a session of `corex acp`: what no other record says of the
// one Epic it opens. What the lead said since is in the Epic's Hub inbox.
type ACPSession struct {
	ID        string    `json:"id"`
	Cwd       string    `json:"cwd"`
	Title     string    `json:"title,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	// Epic is the Rex session of the Epic the first prompt opened, "" before.
	Epic string `json:"epic,omitempty"`
	// Prompts are the client's messages in the order they were inserted.
	Prompts []ACPPrompt `json:"prompts,omitempty"`
	// Declined are the inbox entries of the questions the client declined.
	Declined []int64    `json:"declined,omitempty"`
	ClosedAt *time.Time `json:"closed_at,omitempty"`
}

// ACPPrompt is one message of the client, kept before anything acts on it.
type ACPPrompt struct {
	// ID is its ACP message id, and Key the client's idempotency key.
	ID  string `json:"id"`
	Key string `json:"key,omitempty"`
	// Content is the message as the client sent it, and Text what the lead is
	// told.
	Content json.RawMessage `json:"content"`
	Text    string          `json:"text"`
	At      time.Time       `json:"at"`
	// After is the last inbox entry of the Epic the client had been shown when
	// it sent the message, which orders the message among them.
	After int64 `json:"after,omitempty"`
	// ReplyTo is the inbox entry of the question it answers, 0 for none.
	ReplyTo int64 `json:"reply_to,omitempty"`
	// State is one of the ACPPrompt states; Error says why it failed, and
	// ErrorCode and ErrorReason are corex's own code and reason for it, ""
	// for a record of an earlier version.
	State       string `json:"state,omitempty"`
	Error       string `json:"error,omitempty"`
	ErrorCode   string `json:"error_code,omitempty"`
	ErrorReason string `json:"error_reason,omitempty"`
}

// What became of an ACPPrompt.
const (
	ACPPromptWaiting = ""        // kept, and not known to have reached the lead
	ACPPromptSent    = "sent"    // opened the Epic or reached its lead
	ACPPromptFailed  = "failed"  // could not be delivered, and never will be
	ACPPromptDropped = "dropped" // cancelled before it was delivered
)

// Prompt is the prompt id of s, nil for none.
func (s *ACPSession) Prompt(id string) *ACPPrompt {
	if i := slices.IndexFunc(s.Prompts, func(p ACPPrompt) bool { return p.ID == id }); i >= 0 {
		return &s.Prompts[i]
	}
	return nil
}

// ErrNoACPSession says no session of that id was ever made.
var ErrNoACPSession = errors.New("no such ACP session")

var acpSessionID = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

func (p Paths) acpDir() string { return filepath.Join(p.Extensions(), "acp") }

// ACPHub is the Hub directory of the Epics `corex acp` opens where the user
// has no Hub: an inbox belongs to a Hub.
func (p Paths) ACPHub() string { return filepath.Join(p.acpDir(), "hub") }

func (p Paths) acpSessionPath(id string) string {
	return filepath.Join(p.acpDir(), "sessions", id+".json")
}

// ACPSession reads the session id.
func (s Store) ACPSession(id string) (ACPSession, error) {
	var a ACPSession
	if !acpSessionID.MatchString(id) {
		return a, ErrNoACPSession
	}
	ok, err := readJSON(s.P.acpSessionPath(id), &a)
	if err == nil && !ok {
		err = ErrNoACPSession
	}
	return a, err
}

// ACPSessions reads every session, the most recently active first.
func (s Store) ACPSessions() ([]ACPSession, error) {
	entries, err := os.ReadDir(filepath.Join(s.P.acpDir(), "sessions"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []ACPSession
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || !acpSessionID.MatchString(id) {
			continue
		}
		a, err := s.ACPSession(id)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	slices.SortStableFunc(out, func(a, b ACPSession) int { return b.UpdatedAt.Compare(a.UpdatedAt) })
	return out, nil
}

// PutNewACPSession records a, a session just made.
func (s Store) PutNewACPSession(a ACPSession) error {
	if !acpSessionID.MatchString(a.ID) {
		return errors.New("an ACP session needs an id")
	}
	return writeJSON(s.P.acpSessionPath(a.ID), a)
}

// UpdateACPSession changes the session id by fn under its lock and returns it
// as written; an error of fn writes nothing.
func (s Store) UpdateACPSession(ctx context.Context, id string, fn func(*ACPSession) error) (ACPSession, error) {
	if !acpSessionID.MatchString(id) {
		return ACPSession{}, ErrNoACPSession
	}
	unlock, err := fsutil.Flock(ctx, s.P.acpSessionPath(id)+".lock")
	if err != nil {
		return ACPSession{}, err
	}
	defer unlock()
	a, err := s.ACPSession(id)
	if err != nil {
		return a, err
	}
	if err := fn(&a); err != nil {
		return a, err
	}
	return a, writeJSON(s.P.acpSessionPath(id), a)
}

// LockACPDelivery is held by whoever takes the session id's messages to its
// Epic, so two clients of one session deliver each once.
func (s Store) LockACPDelivery(ctx context.Context, id string) (func(), error) {
	if !acpSessionID.MatchString(id) {
		return nil, ErrNoACPSession
	}
	return fsutil.Flock(ctx, s.P.acpSessionPath(id)+".delivery.lock")
}
