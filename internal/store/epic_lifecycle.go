package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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
	"github.com/loaful/corex/internal/fsutil"
)

// An Epic's lifecycle is recorded at its explicit edges, so a retry, a
// cockpit, or a later reader can tell how far it got without asking Rex:
//
//   - sessions/<session_id>/lifecycle.json: the Epic's lifecycle
//     (EpicLifecycle), one per Rex session.
//   - epic-ops/<kind>-<sha256(op_id)>.json: one `epic --op-id` or
//     `epic close --op-id` request (EpicOpRecord), so a retry of the same
//     operation finds what the first run did instead of doing it again.
//
// Writers hold LockEpicLifecycle across read, decide, and write. It is taken
// before LockLifecycle wherever both are held.

// Lifecycle states, in the order an Epic moves through them. A state never
// moves back (EpicLifecycle.Advance).
const (
	// EpicPartialStart: the Epic's Rex session exists; not both of its
	// agents have been seen adopted.
	EpicPartialStart = "partial_start"
	// EpicOpened: both agents were adopted.
	EpicOpened = "opened"
	// EpicHandBack: its lead recorded a hand-back.
	EpicHandBack = "hand_back"
	// EpicClosed: the personal agent closed it, on the user's words.
	EpicClosed = "closed"
)

var epicRank = map[string]int{EpicPartialStart: 1, EpicOpened: 2, EpicHandBack: 3, EpicClosed: 4}

// HandBackRef names one recorded hand-back without its body: its sequence
// number in the session, its digest (HandBack.Digest), who recorded it, and
// when.
type HandBackRef struct {
	Seq    int         `json:"seq"`
	Digest string      `json:"digest"`
	By     core.Handle `json:"by"`
	At     time.Time   `json:"at"`
	// OpHash is the hand-back's HandBack.OpHash: a retry under the same
	// --op-id finds the hand-back it recorded. OpHashes are the other op
	// ids accepted for this Seq since (the same report again under a new
	// --op-id), so each stays bound to this hand-back (Accepts).
	OpHash   string   `json:"op_hash,omitempty"`
	OpHashes []string `json:"op_hashes,omitempty"`
	// GrantRevision and GrantSHA256 are the hand-back's declaration
	// (HandBack.GrantRevision); 0 and "" for an undeclared one.
	GrantRevision int    `json:"grant_revision,omitempty"`
	GrantSHA256   string `json:"grant_sha256,omitempty"`
	// Unknown is what a later corex wrote here (unknown.go).
	Unknown jsontext.Value `json:",embed"`
}

// DeclaredRevision is the grant revision the hand-back was made against:
// the declared one, or 1 for an undeclared hand-back.
func (r HandBackRef) DeclaredRevision() int { return max(r.GrantRevision, 1) }

// Accepts reports whether the op id whose hash is opHash recorded, or was
// accepted for, this hand-back.
func (r HandBackRef) Accepts(opHash string) bool {
	return opHash != "" && (r.OpHash == opHash || slices.Contains(r.OpHashes, opHash))
}

// withOp is r with opHash among the op ids it accepts.
func (r HandBackRef) withOp(opHash string) HandBackRef {
	switch {
	case opHash == "" || r.Accepts(opHash):
	case r.OpHash == "":
		r.OpHash = opHash
	default:
		r.OpHashes = append(slices.Clip(r.OpHashes), opHash)
	}
	return r
}

// EpicLifecycle is lifecycle.json. Hub is the Hub that opened (and may
// close) the Epic. Its owner is who its reports ring, never who may act on
// it: Project, a project of Hub by its name, whose holder hears them, or else
// PersonalHandle, a personal agent (the one that opened it, until another
// takes it over). At most one of the two is set.
type EpicLifecycle struct {
	SessionID         string      `json:"session_id"`
	Server            string      `json:"server,omitempty"`
	Hub               core.HubKey `json:"hub,omitempty"`
	Name              string      `json:"name,omitempty"`
	Dir               string      `json:"dir,omitempty"`
	Project           string      `json:"desk,omitempty"`
	PersonalHandle    core.Handle `json:"personal_handle,omitempty"`
	PersonalSessionID string      `json:"personal_session_id,omitempty"`
	// Seat is the seat that owns the Epic: pane:<handle> for the personal
	// agent PersonalHandle names, channel:<id> for a registered endpoint,
	// which has no pane agent and no handle (PersonalHandle stays empty).
	// Empty for a record an earlier version wrote, whose owner is the pane
	// agent of PersonalHandle.
	Seat core.Seat `json:"seat,omitempty"`
	// For is the task the Epic was opened for, its number in the Hub's inbox
	// (epic open --for), which is answered once its last Epic is closed; 0 for
	// none.
	For int64 `json:"for,omitempty"`
	// OwnedAt is when the owner took the Epic over; zero for the one it was
	// opened for.
	OwnedAt time.Time `json:"owned_at,omitzero"`
	// OwnerRev counts the changes of owner the Epic's record saw: each
	// transfer of the Epic is a note of its own, and the recovery of one
	// transfer's note is the same note.
	OwnerRev int64 `json:"owner_rev,omitempty"`
	// Taken is when the Epic was last taken up with `hub take` while it was of
	// each project, by the project's name: changed hands or already the holder's.
	// It stays the project of a task that names the Epic by its session id, so
	// that the task's clock stays stopped. None for an Epic never taken up.
	Taken map[string]time.Time `json:"taken,omitempty"`
	Crew  string               `json:"crew,omitempty"`
	// Ref is an optional opaque external reference supplied on `epic open --ref`.
	// corex stores and echoes it without ever parsing or interpreting its value.
	Ref       string `json:"ref,omitempty"`
	OpenOpID  string `json:"open_op_id,omitempty"`
	CloseOpID string `json:"close_op_id,omitempty"`
	// ClosedHandBackSeq and ClosedHandBackDigest record the verified hand-back
	// pin (`corex epic close --hand-back <seq>`) that closed the Epic. Both are
	// zero/omitted for unpinned closes, forced closes without --hand-back, and
	// older lifecycle.json files written before close pins were persisted.
	ClosedHandBackSeq    int           `json:"closed_hand_back_seq,omitempty"`
	ClosedHandBackDigest string        `json:"closed_hand_back_digest,omitempty"`
	State                string        `json:"state"`
	OpenedAt             time.Time     `json:"opened_at,omitzero"`
	ClosedAt             *time.Time    `json:"closed_at,omitempty"`
	UpdatedAt            time.Time     `json:"updated_at"`
	HandBacks            []HandBackRef `json:"hand_backs,omitempty"`
	// ReworkSeq is the highest HandBackRef.Seq superseded by settled
	// (delivered or uncertain-delivery) post-hand-back operator rework.
	// ReworkPending is non-zero only while an operator relay is in flight (or
	// crashed mid-send with unknown outcome) and rolls back on definite send
	// failure. While latest.Seq <= ActiveReworkSeq(), closing on that
	// hand-back fails with Conflict and a subsequent hand-back (even with
	// identical report bytes) advances Seq so fresh confirmation is required.
	ReworkSeq          int    `json:"rework_seq,omitempty"`
	ReworkPending      int    `json:"rework_pending,omitempty"`
	ReworkPendingToken string `json:"rework_pending_token,omitempty"`
	// ClosedLinks records the grants that were effective and automatically
	// unlinked when the Epic closed, so `epic list --include-closed` authorizes
	// archived views strictly from grants effective at close rather than
	// historical opener metadata. Pre-upgrade tombstones lack this field and
	// remain visible only through surviving links.
	ClosedLinks []core.Link `json:"closed_links,omitempty"`
	// Unknown is what a later corex wrote here (unknown.go).
	Unknown jsontext.Value `json:",embed"`
}

// NoteOwner records seat and handle as the Epic's owner at now, and whether
// the owner changed: an owner revision counts the transfers of the Epic.
func (l *EpicLifecycle) NoteOwner(seat core.Seat, handle core.Handle, session string, now time.Time) bool {
	changed := l.Seat != seat || l.PersonalHandle != handle
	if changed {
		l.OwnerRev++
	}
	l.Seat, l.PersonalHandle, l.PersonalSessionID, l.OwnedAt = seat, handle, session, now
	return changed
}

// NoteTaken records that the Epic was taken up with `hub take` at now while it was
// of the project it was of and, when it moved there, the project it went to: a
// task of either project that names the Epic stays under way. A take between no
// projects records nothing.
func (l *EpicLifecycle) NoteTaken(now time.Time, projects ...string) {
	for _, p := range projects {
		if p == "" {
			continue
		}
		if l.Taken == nil {
			l.Taken = map[string]time.Time{}
		}
		l.Taken[p] = now
	}
}

// Advance moves the lifecycle to state at, unless it is already as far or
// further: a reconciliation that sees both agents adopted after a hand-back,
// or a hand-back after the close, changes nothing. It reports whether the
// state moved.
func (l *EpicLifecycle) Advance(state string, at time.Time) bool {
	if epicRank[state] == 0 {
		panic("store: unknown Epic state " + state)
	}
	if epicRank[l.State] >= epicRank[state] {
		return false
	}
	l.State, l.UpdatedAt = state, at
	if state == EpicClosed {
		l.ClosedAt = &at
	}
	return true
}

// NoteHandBack records h among the lifecycle's hand-backs: the entry of the
// same sequence number is replaced, wherever it is, keeping every op id it
// accepted (h's added); a new one is appended. A Seq once given a digest
// keeps it: noting another digest under it panics, so the caller numbers a
// different report after the latest (LatestHandBack).
func (l *EpicLifecycle) NoteHandBack(h HandBack) {
	ref := HandBackRef{Seq: h.Seq, Digest: h.Digest, By: h.By, At: h.At, OpHash: h.OpHash, GrantRevision: h.GrantRevision, GrantSHA256: h.GrantSHA256}
	if i := slices.IndexFunc(l.HandBacks, func(r HandBackRef) bool { return r.Seq == h.Seq }); i >= 0 {
		prev := l.HandBacks[i]
		if prev.Digest != h.Digest {
			panic(fmt.Sprintf("store: hand-back seq %d already has digest %s, not %s", h.Seq, prev.Digest, h.Digest))
		}
		ref.OpHash, ref.OpHashes, ref.Unknown = prev.OpHash, prev.OpHashes, prev.Unknown
		l.HandBacks[i] = ref.withOp(h.OpHash)
	} else {
		l.HandBacks = append(l.HandBacks, ref)
	}
	l.Advance(EpicHandBack, h.At)
	if h.At.After(l.UpdatedAt) {
		l.UpdatedAt = h.At
	}
}

// NoteHandBackOp binds the op id whose hash is opHash to the hand-back of
// seq the lifecycle lists, which the request it named matched (the same
// report again): a later request under that op id with another report is
// then a conflict. It reports whether seq is listed.
func (l *EpicLifecycle) NoteHandBackOp(seq int, opHash string) bool {
	i := slices.IndexFunc(l.HandBacks, func(r HandBackRef) bool { return r.Seq == seq })
	if i < 0 {
		return false
	}
	l.HandBacks[i] = l.HandBacks[i].withOp(opHash)
	return true
}

// LatestHandBack is the lifecycle's hand-back of the highest Seq; ok is
// false when it lists none.
func (l EpicLifecycle) LatestHandBack() (latest HandBackRef, ok bool) {
	for _, r := range l.HandBacks {
		if !ok || r.Seq > latest.Seq {
			latest, ok = r, true
		}
	}
	return latest, ok
}

// ActiveReworkSeq is the highest HandBackRef.Seq currently fenced by settled
// or in-flight/unknown-outcome operator rework.
func (l EpicLifecycle) ActiveReworkSeq() int {
	return max(l.ReworkSeq, l.ReworkPending)
}

// BeginRework fences the lifecycle's latest recorded hand-back while the
// operator rework relay identified by token is in flight. Any earlier
// unsettled ReworkPending (for a lower Seq) is preserved in ReworkSeq so a
// later abort cannot drop an older uncertain fence. It reports whether
// ReworkPending moved.
func (l *EpicLifecycle) BeginRework(at time.Time, token string) bool {
	latest, ok := l.LatestHandBack()
	if !ok || latest.Seq <= l.ActiveReworkSeq() {
		return false
	}
	if l.ReworkPending > l.ReworkSeq {
		l.ReworkSeq = l.ReworkPending
	}
	l.ReworkPending = latest.Seq
	l.ReworkPendingToken = token
	if at.After(l.UpdatedAt) {
		l.UpdatedAt = at
	}
	return true
}

// CommitRework promotes an in-flight rework fence (ReworkPending) owned by
// token to settled ReworkSeq. It is a no-op when ReworkPending is 0 or owned
// by a different relay token so a plain relay or older recovery cannot
// retroactively invalidate or settle another relay's fence.
func (l *EpicLifecycle) CommitRework(at time.Time, token string) bool {
	if l.ReworkPending == 0 {
		return false
	}
	if l.ReworkPendingToken != "" && token != l.ReworkPendingToken {
		return false
	}
	if l.ReworkPending > l.ReworkSeq {
		l.ReworkSeq = l.ReworkPending
	}
	l.ReworkPending = 0
	l.ReworkPendingToken = ""
	if at.After(l.UpdatedAt) {
		l.UpdatedAt = at
	}
	return true
}

// AbortRework clears an in-flight rework fence owned by token after a definite
// clean-negative relay failure (nothing reached the lead), leaving settled
// ReworkSeq intact.
func (l *EpicLifecycle) AbortRework(at time.Time, token string) bool {
	if l.ReworkPending == 0 {
		return false
	}
	if l.ReworkPendingToken != "" && token != l.ReworkPendingToken {
		return false
	}
	l.ReworkPending = 0
	l.ReworkPendingToken = ""
	if at.After(l.UpdatedAt) {
		l.UpdatedAt = at
	}
	return true
}

func (p Paths) lifecyclePath(id string) string {
	return filepath.Join(p.SessionDir(id), "lifecycle.json")
}

func (p Paths) epicLifecycleLock() string { return filepath.Join(p.Home, "epic-lifecycle.lock") }

func (p Paths) epicOps() string { return filepath.Join(p.Extensions(), "epic-ops") }

// LockEpicLifecycle serialises the Epic lifecycle's writers: opening,
// closing, and recording hand-backs.
func (s Store) LockEpicLifecycle(ctx context.Context) (func(), error) {
	return fsutil.Flock(ctx, s.P.epicLifecycleLock())
}

// EpicLifecycle reads session id's lifecycle; ok is false when none was
// recorded (an Epic opened before lifecycles were, or a session no Epic
// opened).
func (s Store) EpicLifecycle(id string) (EpicLifecycle, bool, error) {
	var l EpicLifecycle
	ok, err := readJSON(s.P.lifecyclePath(id), &l)
	if err != nil {
		return l, false, fmt.Errorf("the lifecycle of %s: %w", id, err)
	}
	return l, ok, nil
}

// PutEpicLifecycle records l whole. The caller holds LockEpicLifecycle.
func (s Store) PutEpicLifecycle(l EpicLifecycle) error {
	if l.SessionID == "" || epicRank[l.State] == 0 {
		return fmt.Errorf("an Epic lifecycle needs its session and a known state (%q)", l.State)
	}
	if (l.ClosedHandBackSeq != 0) != (l.ClosedHandBackDigest != "") || l.ClosedHandBackSeq < 0 {
		return fmt.Errorf("an Epic close hand-back pin needs both a positive seq and a digest (got seq %d, digest %q)", l.ClosedHandBackSeq, l.ClosedHandBackDigest)
	}
	if l.ClosedHandBackSeq > 0 && l.State != EpicClosed {
		return fmt.Errorf("a non-closed Epic lifecycle (%q) cannot carry a closed hand-back pin", l.State)
	}
	return writeJSON(s.P.lifecyclePath(l.SessionID), l)
}

// EpicLifecycles scans every recorded lifecycle.json under SessionsDir,
// sorted by SessionID. Sessions without a lifecycle.json are skipped; an
// unreadable or malformed lifecycle.json returns an error.
func (s Store) EpicLifecycles() ([]EpicLifecycle, error) {
	entries, err := os.ReadDir(s.P.SessionsDir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list Epic lifecycles: %w", err)
	}
	var out []EpicLifecycle
	for _, ent := range entries {
		if !ent.IsDir() || strings.HasPrefix(ent.Name(), ".") {
			continue
		}
		var lc EpicLifecycle
		ok, err := readJSON(filepath.Join(s.P.SessionsDir(), ent.Name(), "lifecycle.json"), &lc)
		if err != nil {
			return nil, fmt.Errorf("the lifecycle in %s: %w", ent.Name(), err)
		}
		if !ok {
			continue
		}
		out = append(out, lc)
	}
	slices.SortFunc(out, func(a, b EpicLifecycle) int { return strings.Compare(a.SessionID, b.SessionID) })
	return out, nil
}

// EpicLifecyclesLenient scans every recorded lifecycle.json under SessionsDir,
// returning all valid lifecycles sorted by SessionID together with any per-file
// read/decode warnings so one damaged lifecycle does not block supervision of
// healthy Epics. A failure to read SessionsDir itself is returned as err so
// callers distinguish complete enumeration failure from an empty directory.
func (s Store) EpicLifecyclesLenient() ([]EpicLifecycle, []error, error) {
	entries, err := os.ReadDir(s.P.SessionsDir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("list Epic lifecycles: %w", err)
	}
	var out []EpicLifecycle
	var errs []error
	for _, ent := range entries {
		if !ent.IsDir() || strings.HasPrefix(ent.Name(), ".") {
			continue
		}
		var lc EpicLifecycle
		ok, err := readJSON(filepath.Join(s.P.SessionsDir(), ent.Name(), "lifecycle.json"), &lc)
		if err != nil {
			errs = append(errs, fmt.Errorf("the lifecycle in %s: %w", ent.Name(), err))
			continue
		}
		if !ok {
			continue
		}
		out = append(out, lc)
	}
	slices.SortFunc(out, func(a, b EpicLifecycle) int { return strings.Compare(a.SessionID, b.SessionID) })
	return out, errs, nil
}

// Epic operation kinds.
const (
	EpicOpOpen   = "open"
	EpicOpClose  = "close"
	EpicOpRevive = "revive"
)

// Epic operation states, besides the lifecycle's own (EpicPartialStart,
// EpicOpened, EpicClosed): EpicCreating is an open about to ask Rex for its
// session, which may or may not exist (its SessionID is not known yet);
// EpicClosing is a close that passed its guards and may have killed the
// session, not yet seen through.
const (
	EpicCreating = "creating"
	EpicClosing  = "closing"
	// EpicRevived is an `epic revive --op-id` that resumed what it found:
	// a retry replays its record and resumes again only what is not live.
	EpicRevived = "revived"
)

// EpicOpRecord is one `epic open`, `epic close`, or `epic revive --op-id` request and how
// far it got. RequestHash identifies the request (who asked for what), so
// the same op id reused for another request is told apart from a retry.
type EpicOpRecord struct {
	Kind        string `json:"kind"`
	OpID        string `json:"op_id"`
	RequestHash string `json:"request_hash"`
	SessionID   string `json:"session_id"`
	// Name is the Epic an open asked for, its session's label.
	Name   string `json:"name,omitempty"`
	Ref    string `json:"ref,omitempty"`
	Server string `json:"server,omitempty"`
	// HubDirs are the Hubs a close's Epic was of when it was recorded, by
	// its lifecycle and its links: what a retry's --hub is held to after
	// the close's unlink removed the links.
	HubDirs []string `json:"hub_dirs,omitempty"`
	// ClosedLinks are the links that granted the close's caller once close
	// enters its unlink phase (after KillSession and parkClosed), persisted
	// before the first DeleteLink so a retry after a crash still records them
	// on the closed lifecycle tombstone without snapshotting pre-kill grants
	// that may later be explicitly unlinked.
	ClosedLinks []core.Link `json:"closed_links,omitempty"`
	// ExpectedSeq and ExpectedDigest are the published hand-back a close
	// was asked to close on (--hand-back, with the digest it had): a retry
	// checks the Epic's hand-back against them again before its fence. 0
	// and "" for a close that named none.
	ExpectedSeq    int    `json:"expected_seq,omitempty"`
	ExpectedDigest string `json:"expected_digest,omitempty"`
	// Project is the project an open was for, by its name: a retry keeps it, and
	// one that names another is another request.
	Project string `json:"desk,omitempty"`
	// For is the task an open was for, part of the request like Project.
	For               int64       `json:"for,omitempty"`
	PersonalHandle    core.Handle `json:"personal_handle"`
	PersonalSessionID string      `json:"personal_session_id"`
	// Seat is the seat the open was for, when it was a channel seat: an
	// endpoint has no handle, and its Epic is the endpoint's.
	Seat core.Seat `json:"seat,omitempty"`
	// LeadBlock is the lead's pane; its key keeps the name records were
	// written under.
	LeadBlock string `json:"orchestrator_block,omitempty"`
	// LeadHandle is the handle an open reserved for its lead before it asked
	// Rex for the session (EpicCreating): the lead adopted under it, with
	// this launch's identity, ties the session to the op when no record of
	// the open names it.
	LeadHandle core.Handle `json:"lead_handle,omitempty"`
	// LeadLaunch is the launch identity of that reservation (LaunchID): the
	// handle alone may be reused by a later launch once the reservation
	// expires unclaimed.
	LeadLaunch string `json:"lead_launch,omitempty"`
	// WorktreeDir and WorktreeBranch are the worktree the lead started in
	// (none for a design Epic, a directory outside git, or no git-slot).
	WorktreeDir    string `json:"worktree_dir,omitempty"`
	WorktreeBranch string `json:"worktree_branch,omitempty"`
	State          string `json:"state"`
	// PriorSessions is every Rex session there was just before an open
	// asked for its own (EpicCreating): a retry that finds the op without
	// its session tells the one this op created from those.
	PriorSessions []string  `json:"prior_sessions,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// opRank orders the states of each kind of operation.
var opRank = map[string]map[string]int{
	EpicOpOpen:   {EpicCreating: 1, EpicPartialStart: 2, EpicOpened: 3},
	EpicOpClose:  {EpicClosing: 1, EpicClosed: 2},
	EpicOpRevive: {EpicRevived: 1},
}

// Advance moves the operation to state at, unless it is already as far or
// further. It reports whether the state moved.
func (r *EpicOpRecord) Advance(state string, at time.Time) bool {
	rank := opRank[r.Kind]
	if rank[state] == 0 {
		panic("store: no state " + state + " for an Epic " + r.Kind + " operation")
	}
	if rank[r.State] >= rank[state] {
		return false
	}
	r.State, r.UpdatedAt = state, at
	return true
}

func (s Store) epicOpPath(kind, opID string) string {
	sum := sha256.Sum256([]byte(opID))
	return filepath.Join(s.P.epicOps(), kind+"-"+hex.EncodeToString(sum[:])+".json")
}

// EpicOp reads the record of operation opID of kind; ok is false when there
// is none.
func (s Store) EpicOp(kind, opID string) (EpicOpRecord, bool, error) {
	var r EpicOpRecord
	ok, err := readJSON(s.epicOpPath(kind, opID), &r)
	if err != nil {
		return r, false, fmt.Errorf("the %s operation %q: %w", kind, opID, err)
	}
	if ok && (r.Kind != kind || r.OpID != opID) {
		return r, false, fmt.Errorf("the %s operation %q: its record names %s %q", kind, opID, r.Kind, r.OpID)
	}
	return r, ok, nil
}

// PutEpicOp records r whole. The caller holds LockEpicLifecycle.
func (s Store) PutEpicOp(r EpicOpRecord) error {
	if opRank[r.Kind][r.State] == 0 || r.OpID == "" || r.RequestHash == "" || (r.SessionID == "") != (r.State == EpicCreating) {
		return errors.New("an Epic operation needs its kind and a state of it, its op id, its request hash, and its session once it is past creating")
	}
	return writeJSON(s.epicOpPath(r.Kind, r.OpID), r)
}

// HandBackDigest is the digest a hand-back's body is known by:
// "sha256:<hex>" of the body with CRLF line ends made LF and the surrounding
// whitespace trimmed, so the same report saved twice by another editor is
// the same report.
// HandBackWithGrant folds the grant revision a hand-back declares into its
// digest d, so the same report under another revision is another
// hand-back: a new Seq under a new op id, and a conflict under the old
// one. An undeclared hand-back (revision 0) keeps d.
func HandBackWithGrant(d string, revision int, sha string) string {
	if revision == 0 {
		return d
	}
	sum := sha256.Sum256(fmt.Appendf(nil, "%s\ngrant r%d %s\n", d, revision, sha))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func HandBackDigest(body string) string {
	norm := strings.TrimSpace(strings.ReplaceAll(body, "\r\n", "\n"))
	sum := sha256.Sum256([]byte(norm))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// EpicOps reads every recorded operation of kind. A record that cannot be
// read is an error, never skipped: a caller deciding whose a session is must
// see every op that could claim it.
func (s Store) EpicOps(kind string) ([]EpicOpRecord, error) {
	entries, err := os.ReadDir(s.P.epicOps())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("the %s operations: %w", kind, err)
	}
	var out []EpicOpRecord
	for _, ent := range entries {
		if !strings.HasPrefix(ent.Name(), kind+"-") || !strings.HasSuffix(ent.Name(), ".json") {
			continue
		}
		var r EpicOpRecord
		if _, err := readJSON(filepath.Join(s.P.epicOps(), ent.Name()), &r); err != nil {
			return nil, fmt.Errorf("the %s operations: %w", kind, err)
		}
		if r.Kind != kind {
			return nil, fmt.Errorf("the %s operations: %s names a %s operation", kind, ent.Name(), r.Kind)
		}
		out = append(out, r)
	}
	return out, nil
}

// DeleteEpicOp removes the record of operation opID of kind; none is not an
// error.
func (s Store) DeleteEpicOp(kind, opID string) error {
	if err := os.Remove(s.epicOpPath(kind, opID)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
