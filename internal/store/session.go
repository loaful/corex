package store

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fsutil"
)

// A session's Epic state lives beside the gateway's, in the AMQ root's
// extension area, which amq cleanup leaves alone:
//
//   - sessions/<session_id>/view.json: the narrative and Slice progress the
//     session's lead records (epic refresh) within its last view (written
//     whole, atomically), progress derived (EpicProgress, progress.go).
//   - sessions/<session_id>/crew.json: the crew the session works as
//     (SessionCrew), claimed by join CREW or epic --crew.
//   - sessions/<session_id>/hand-back.json: the lead's latest hand-back
//     (HandBack), which the view carries whole.
//   - sessions/<session_id>/artifacts/<seq>/: the artifacts a hand-back
//     carried (artifact.go), and materialized.json beside them.
//   - sessions/<session_id>/policy.json: the Epic's external-write policy
//     (EpicPolicy), written when epic creates the session.
//   - sessions/<session_id>/lifecycle.json: the Epic's lifecycle
//     (EpicLifecycle, epic_lifecycle.go).

// SessionsDir is the directory holding every per-session extension folder.
func (p Paths) SessionsDir() string {
	return filepath.Join(p.Extensions(), "sessions")
}

// SessionDir is the extension directory of Rex session id.
func (p Paths) SessionDir(id string) string {
	return filepath.Join(p.SessionsDir(), fileKey(id))
}

// ViewPath is where the view of Rex session id is kept.
func (p Paths) ViewPath(id string) string { return filepath.Join(p.SessionDir(id), "view.json") }

func (p Paths) crewPath(id string) string { return filepath.Join(p.SessionDir(id), "crew.json") }

// SessionCrew is the crew a Rex session (an Epic) works as. A session has at
// most one: its conventions brief every crew member of the session
// (core.RoleCaps), in whichever tab it runs. ClaimedBy is the agent whose join or epic
// claimed it.
type SessionCrew struct {
	Crew      string      `json:"crew"`
	ClaimedBy core.Handle `json:"claimed_by,omitempty"`
	ClaimedAt time.Time   `json:"claimed_at"`
}

// SessionCrew reads session id's crew; ok is false when none was claimed.
func (s Store) SessionCrew(id string) (SessionCrew, bool, error) {
	var c SessionCrew
	b, err := os.ReadFile(s.P.crewPath(id))
	if errors.Is(err, fs.ErrNotExist) {
		return c, false, nil
	}
	if err != nil {
		return c, false, err
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return c, false, fmt.Errorf("decode the crew of %s: %w", id, err)
	}
	return c, c.Crew != "", nil
}

// PutSessionCrew records session id's crew. Callers hold the lifecycle lock,
// which makes a check of the current crew and the write one step.
func (s Store) PutSessionCrew(id string, c SessionCrew) error {
	if id == "" || c.Crew == "" {
		return errors.New("a session crew needs its session and its crew")
	}
	return writeJSON(s.P.crewPath(id), c)
}

// LockView serialises the read-merge-write of session id's view.json across
// concurrent refreshes and revives by locking the existing session directory
// itself (zero new files on disk). Callers keep Rex and AMQ reads outside it.
func (s Store) LockView(ctx context.Context, id string) (func(), error) {
	return fsutil.FlockDir(ctx, s.P.SessionDir(id))
}

// PutView writes session id's view whole: a reader sees the old view or the
// new one, never a mix.
func (s Store) PutView(id string, v any) error {
	return writeJSON(s.P.ViewPath(id), v)
}

// ReadView returns session id's view as written; ok is false when none was.
func (s Store) ReadView(id string) (json.RawMessage, bool, error) {
	b, err := os.ReadFile(s.P.ViewPath(id))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	return b, err == nil, err
}

func (p Paths) handBackPath(id string) string {
	return filepath.Join(p.SessionDir(id), "hand-back.json")
}

// HandBack is the final report an Epic's lead recorded when its run ended:
// the whole text, as written, for the session's view. Seq numbers the
// session's distinct hand-backs from 1, and Digest is what tells a new one
// from the same one recorded again: the report's (HandBackDigest), folded
// with its Artifacts' (HandBackWithArtifacts) when it carries any, so a
// revision of the artifacts alone is a new hand-back. A file written before
// Seq and Digest were kept has neither. OpHash is the SHA-256 of the
// --op-id the hand-back was recorded under, "" for none.
type HandBack struct {
	By        core.Handle     `json:"by"`
	At        time.Time       `json:"at"`
	Body      string          `json:"body"`
	Seq       int             `json:"seq,omitempty"`
	Digest    string          `json:"digest,omitempty"`
	Artifacts []ArtifactEntry `json:"artifacts,omitempty"`
	OpHash    string          `json:"op_hash,omitempty"`
	// GrantRevision and GrantSHA256 are the grant revision the lead
	// declared it verified the report against (--grant-revision,
	// --grant-sha256); 0 and "" for an undeclared hand-back, which counts
	// as revision 1. The declaration is part of Digest (HandBackWithGrant).
	GrantRevision int    `json:"grant_revision,omitempty"`
	GrantSHA256   string `json:"grant_sha256,omitempty"`
}

// DeclaredRevision is the grant revision h was handed back against: the
// declared one, or 1 for an undeclared hand-back.
func (h HandBack) DeclaredRevision() int { return max(h.GrantRevision, 1) }

// HandBack reads session id's latest hand-back; ok is false when none was
// recorded.
func (s Store) HandBack(id string) (HandBack, bool, error) {
	var h HandBack
	b, err := os.ReadFile(s.P.handBackPath(id))
	if errors.Is(err, fs.ErrNotExist) {
		return h, false, nil
	}
	if err != nil {
		return h, false, err
	}
	if err := json.Unmarshal(b, &h); err != nil {
		return h, false, fmt.Errorf("decode the hand-back of %s: %w", id, err)
	}
	return h, true, nil
}

// PutHandBack records h as session id's latest hand-back, replacing the one
// before, whole: a reader sees the old one or the new one, never a mix.
func (s Store) PutHandBack(id string, h HandBack) error {
	if id == "" || h.By == "" || h.Body == "" {
		return errors.New("a hand-back needs its session, its author, and its body")
	}
	return writeJSON(s.P.handBackPath(id), h)
}

// PanelStamp is a read-only fingerprint of the directories that back a
// session's panel: the session's own directory and grants, watchdog,
// turn-error, links, and any linked Epics' directories and grants.
type PanelStamp [32]byte

// PanelStamp stats the directories backing sessionID's panel (and any
// linkedEpics) without writing to disk. Missing directories contribute a
// zero timestamp so newly created directories invalidate the stamp.
func (s Store) PanelStamp(sessionID string, linkedEpics []string) (PanelStamp, error) {
	var stack [256]byte
	buf := stack[:0]
	statDir := func(dir string) error {
		st, err := os.Stat(dir)
		if errors.Is(err, fs.ErrNotExist) {
			buf = append(buf, 0, 0, 0, 0, 0, 0, 0, 0, 0)
			return nil
		}
		if err != nil {
			return err
		}
		buf = append(buf, 1)
		buf = binary.LittleEndian.AppendUint64(buf, uint64(st.ModTime().UnixNano()))
		return nil
	}
	for _, dir := range []string{
		s.P.SessionDir(sessionID),
		s.P.grantsDir(sessionID),
		s.P.watchdog(),
		s.P.turnErrors(),
		s.P.links(),
	} {
		if err := statDir(dir); err != nil {
			return PanelStamp{}, err
		}
	}
	for _, id := range linkedEpics {
		if err := statDir(s.P.SessionDir(id)); err != nil {
			return PanelStamp{}, err
		}
		if err := statDir(s.P.grantsDir(id)); err != nil {
			return PanelStamp{}, err
		}
	}
	return sha256.Sum256(buf), nil
}
