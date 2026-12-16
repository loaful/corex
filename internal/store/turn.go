package store

import (
	"context"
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

// PromptState tracks one prompt generation for a live lease and harness
// session on TurnRecord. It survives tool calls (which advance TurnRecord.Seq
// after a Stop) and resets on a new prompt, lease, or harness session.
type PromptState struct {
	LeaseEpoch             int64     `json:"lease_epoch,omitempty"`
	LeaseAcquiredAt        time.Time `json:"lease_acquired_at,omitzero"`
	Gen                    uint64    `json:"gen,omitempty"`
	PromptID               string    `json:"prompt_id,omitempty"`
	HandBackSeq            int       `json:"hand_back_seq,omitempty"`
	HandBackDigest         string    `json:"hand_back_digest,omitempty"`
	HandBackGen            uint64    `json:"hand_back_gen,omitempty"`
	UnblockedStopSeen      bool      `json:"unblocked_stop_seen,omitempty"`
	LastStopBlockedByCorex bool      `json:"last_stop_blocked_by_corex,omitempty"`
	GateHalted             bool      `json:"gate_halted,omitempty"`
	ForcedStops            int       `json:"forced_stops,omitempty"`
	ThrashQueued           bool      `json:"thrash_queued,omitempty"`
}

// PendingThrash is a stop_thrash occurrence waiting to be kept in its Epic's
// Hub inbox after the turn-ledger locks are released. Kept outside PromptState
// so it survives prompt, lease, and session resets until persisted or settled.
type PendingThrash struct {
	Key           string `json:"key"`
	EpicSessionID string `json:"epic_session_id"`
	Role          string `json:"role,omitempty"`
	PromptLabel   string `json:"prompt_label,omitempty"`
	Count         int    `json:"count"`
}

// TurnRecord is the per-handle hook-driven turn ledger stored under
// <home>/turn/<handle>.json. It is written atomically without a read-path
// flock so hooks and activity readers never block each other. Callers compare
// Incarnation against the live lease's Incarnation and discard stale records.
type TurnRecord struct {
	Seq           uint64          `json:"seq"`
	Phase         core.TurnPhase  `json:"phase"`
	At            time.Time       `json:"at"`
	Incarnation   Incarnation     `json:"incarnation"`
	SessionID     string          `json:"session_id,omitempty"`
	Prompt        *PromptState    `json:"prompt,omitempty"`
	PendingThrash []PendingThrash `json:"pending_thrash,omitempty"`
}

func (p Paths) turns() string { return filepath.Join(p.Home, "turn") }

func (s Store) turnPath(h core.Handle) string {
	return filepath.Join(s.P.turns(), fileKey(string(h))+".json")
}

func (s Store) turnLockPath(h core.Handle) string {
	return filepath.Join(s.P.turns(), "."+fileKey(string(h))+".lock")
}

// UpdateTurn serializes turn-ledger writers for h under a writer-only flock
// (readers call Turn lock-free against WriteAtomic snapshots), passes the
// current record to fn, and atomically writes the returned record when write
// is true.
func (s Store) UpdateTurn(ctx context.Context, h core.Handle, fn func(prev TurnRecord, ok bool) (TurnRecord, bool)) error {
	unlock, err := fsutil.Flock(ctx, s.turnLockPath(h))
	if err != nil {
		return err
	}
	defer unlock()
	prev, ok, err := s.Turn(h)
	if err != nil {
		ok = false
		prev = TurnRecord{}
	}
	next, write := fn(prev, ok)
	if !write {
		return nil
	}
	return s.PutTurn(h, next)
}

// Turn reads h's turn ledger record; ok is false when none has been written.
func (s Store) Turn(h core.Handle) (rec TurnRecord, ok bool, err error) {
	b, err := os.ReadFile(s.turnPath(h))
	if errors.Is(err, fs.ErrNotExist) {
		return TurnRecord{}, false, nil
	}
	if err != nil {
		return TurnRecord{}, false, err
	}
	if err := json.Unmarshal(b, &rec); err != nil {
		return TurnRecord{}, false, fmt.Errorf("%s: %w", s.turnPath(h), err)
	}
	if rec.Phase != core.TurnWorking && rec.Phase != core.TurnIdle {
		return TurnRecord{}, false, fmt.Errorf("%s: invalid turn phase %q", s.turnPath(h), rec.Phase)
	}
	return rec, true, nil
}

// PutTurn atomically writes h's turn ledger record.
func (s Store) PutTurn(h core.Handle, rec TurnRecord) error {
	if rec.Phase != core.TurnWorking && rec.Phase != core.TurnIdle {
		return fmt.Errorf("invalid turn phase %q", rec.Phase)
	}
	rec.At = rec.At.UTC()
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return fsutil.WriteAtomic(s.turnPath(h), append(b, '\n'))
}

// ClearTurn removes h's turn ledger record if present.
func (s Store) ClearTurn(h core.Handle) error {
	err := os.Remove(s.turnPath(h))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}
