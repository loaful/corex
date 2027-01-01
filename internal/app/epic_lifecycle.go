package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
)

// An Epic's lifecycle (store.EpicLifecycle) is written at its edges: the
// session created (partial_start), both agents adopted (opened), a hand-back
// recorded (hand_back), and the close (closed). An `epic --op-id` or
// `epic close --op-id` also keeps its own record (store.EpicOpRecord), so a
// retry of the same operation, after a timeout or a crash, finishes what the
// first run started instead of starting it again: a second open reconciles
// the session the first created and never creates another; a second close
// finishes the kill, the parking, and the unlink, even once the link is
// gone.

// maxOpID bounds an operation id, in bytes.
const maxOpID = 256

// ValidOpID checks an --op-id: "" is none; otherwise at most 256 bytes of
// UTF-8 with no control characters and not only blanks. An invalid one is
// ErrUsage.
func ValidOpID(id string) error {
	if id == "" {
		return nil
	}
	if len(id) > maxOpID || !utf8.ValidString(id) || strings.TrimSpace(id) == "" || strings.ContainsFunc(id, unicode.IsControl) {
		return fmt.Errorf("%w: --op-id is at most %d bytes of text with no control characters", ErrUsage, maxOpID)
	}
	return nil
}

// ValidEpicRef checks an opaque --ref: "" is none; otherwise at most 256 bytes
// of single-line UTF-8 with no control characters and not only blanks. corex
// never parses or interprets its value.
func ValidEpicRef(ref string) error {
	if ref == "" {
		return nil
	}
	if len(ref) > maxOpID || !utf8.ValidString(ref) || strings.TrimSpace(ref) == "" || strings.ContainsFunc(ref, unicode.IsControl) {
		return fmt.Errorf("%w: --ref is at most %d bytes of text with no control characters", ErrUsage, maxOpID)
	}
	return nil
}

func validSHA256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// requestHash is "sha256:<hex>" of v's JSON: the identity of a request, so
// an op id reused for another request is told from a retry.
func requestHash(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err) // v is a struct of strings
	}
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// openIdentity is what makes two `epic open --op-id` requests the same
// one: the Hub the Epic is linked to (HubDir, whoever of its Operators
// asks), or with no Hub the personal agent's session, and the Epic, where,
// under what grant, as which crew, on which harness. The project it is for is
// part of the request too, compared by name and not hashed (sameOpenOp): a
// retry that names none keeps the one the first run was for.
type openIdentity struct {
	HubDir   string          `json:"hub_dir,omitempty"`
	Personal core.SessionKey `json:"personal,omitzero"`
	Name     string          `json:"name"`
	Dir      string          `json:"dir"`
	Goal     string          `json:"goal"`
	Asked    string          `json:"asked"`
	Crew     string          `json:"crew"`
	Harness  string          `json:"harness"`
	// GoalSHA256 is the digest of a contract piped in (--goal -), which has
	// no path; omitted otherwise.
	GoalSHA256         string `json:"goal_sha256,omitempty"`
	ExpectedGoalSHA256 string `json:"expected_goal_sha256,omitempty"`
	Ref                string `json:"ref,omitempty"`
	OpenedBy           string `json:"opened_by,omitempty"`
}

// closeIdentity is what makes two `epic close --op-id` requests the same
// one: the Hub (a personal agent's own, or its session without one; for any
// other Operator the Hub the Epic's lifecycle records), the Epic, and
// --force (closeHashes), and the hand-back it was pinned to, if any. None
// changes under the close's own unlink, so a retry after a close that died
// part way is the same request; an unpinned one hashes as it did before
// pins were kept.
type closeIdentity struct {
	HubDir         string          `json:"hub_dir,omitempty"`
	Personal       core.SessionKey `json:"personal,omitzero"`
	Session        string          `json:"session"`
	Force          bool            `json:"force,omitempty"`
	ExpectedSeq    int             `json:"expected_seq,omitempty"`
	ExpectedDigest string          `json:"expected_digest,omitempty"`
}

// opHashMatches reports whether prev, a recorded op, is the request whose
// identity hashes to hash. An op recorded under any other hash, one written
// before v0.27 under the identity that named its caller included, is
// another request: its op id is refused, and its record is left as it is.
func opHashMatches(prev store.EpicOpRecord, hash string) bool {
	return prev.RequestHash == hash
}

// epicHubDir is the Hub directory session's Epic lifecycle records, "" for
// none.
func (e Env) epicHubDir(session string) (string, error) {
	lc, ok, err := e.Store.EpicLifecycle(session)
	if err != nil || !ok {
		return "", err
	}
	return lc.Hub.Dir(), nil
}

// errOpConflict refuses an op id already used for another request.
func errOpConflict(kind, opID string) error {
	return refusal(fault.Conflict, "op_id_reused", "--op-id %q already names another epic %s request; a new request needs a new op id", opID, kind)
}

// advanceEpic moves session seed.SessionID's lifecycle to state, starting it
// from seed when none was recorded and filling in what it lacks from seed,
// and op with it when there is one, committing the transition to the Epic's
// state record too (projectLifecycle): the projection shows the lifecycle the
// record holds, and its revision and Hub change are the transition's. The
// caller holds LockEpicLifecycle.
func (e Env) advanceEpic(ctx context.Context, seed store.EpicLifecycle, state string, op *store.EpicOpRecord) (store.EpicLifecycle, error) {
	now := e.Now().UTC()
	lc, ok, err := e.Store.EpicLifecycle(seed.SessionID)
	if err != nil {
		return lc, err
	}
	if !ok {
		lc = store.EpicLifecycle{SessionID: seed.SessionID, UpdatedAt: now}
	}
	fill(&lc.Server, seed.Server)
	fill(&lc.Hub, seed.Hub)
	fill(&lc.Name, seed.Name)
	fill(&lc.Dir, seed.Dir)
	if lc.Project == "" && lc.PersonalHandle == "" {
		lc.Project, lc.PersonalHandle = seed.Project, seed.PersonalHandle
	} else if lc.Project != "" {
		// A project keeps beside it the agent that opened the Epic, or last took it
		// over; one that names a personal agent alone is nobody's project, whoever
		// opens it again by the same op id.
		fill(&lc.PersonalHandle, seed.PersonalHandle)
	}
	fill(&lc.PersonalSessionID, seed.PersonalSessionID)
	fill(&lc.Seat, seed.Seat)
	fill(&lc.Crew, seed.Crew)
	fill(&lc.Ref, seed.Ref)
	fill(&lc.For, seed.For)
	fill(&lc.OpenOpID, seed.OpenOpID)
	fill(&lc.CloseOpID, seed.CloseOpID)
	lc.ClosedLinks = mergeLinks(lc.ClosedLinks, seed.ClosedLinks...)
	if lc.OpenedAt.IsZero() && (state == store.EpicPartialStart || state == store.EpicOpened) {
		lc.OpenedAt = now
	}
	transitioned := lc.Advance(state, now)
	if transitioned && state == store.EpicClosed && (seed.ClosedHandBackSeq != 0 || seed.ClosedHandBackDigest != "") {
		lc.ClosedHandBackSeq = seed.ClosedHandBackSeq
		lc.ClosedHandBackDigest = seed.ClosedHandBackDigest
	}
	if state == store.EpicClosed {
		// Persist the closed lifecycle tombstone before marking the close op
		// complete so replayClose never returns early before lifecycle.json is
		// durable.
		if err := e.Store.PutEpicLifecycle(lc); err != nil {
			return lc, err
		}
		// The removal is committed to the Epic's state record before the
		// close op can replay as complete: a retry that finds the tombstone
		// projects it too (replayClose, reconcileProjection), and one that
		// cannot commit leaves the op open for the next attempt.
		if err := e.projectLifecycle(ctx, lc.SessionID, now); err != nil {
			return lc, err
		}
		if op != nil && op.Advance(state, now) {
			if err := e.Store.PutEpicOp(*op); err != nil {
				return lc, err
			}
		}
		return lc, nil
	}
	if op != nil && op.Advance(state, now) {
		if err := e.Store.PutEpicOp(*op); err != nil {
			return lc, err
		}
	}
	if err := e.Store.PutEpicLifecycle(lc); err != nil {
		return lc, err
	}
	return lc, e.projectLifecycle(ctx, lc.SessionID, now)
}

// lockedAdvanceEpic is advanceEpic under LockEpicLifecycle.
func (e Env) lockedAdvanceEpic(ctx context.Context, seed store.EpicLifecycle, state string, op *store.EpicOpRecord) (store.EpicLifecycle, error) {
	unlock, err := e.Store.LockEpicLifecycle(ctx)
	if err != nil {
		return store.EpicLifecycle{}, err
	}
	defer unlock()
	return e.advanceEpic(ctx, seed, state, op)
}

// startEpic records the lifecycle of the Epic seed names, which by opened as o
// and whose lead has the block lead, when none is, and tells the desktop of it
// first: a run that ended before the notice leaves no record, so its retry
// shows it, and one that ends between the two shows it again (as showEntry
// does). A client program's user opened the Epic there, and needs no telling.
// The caller holds LockEpicLifecycle, so of two at once one shows it.
func (e Env) startEpic(ctx context.Context, o opener, seed store.EpicLifecycle, lead string, by core.Handle, op *store.EpicOpRecord) (store.EpicLifecycle, error) {
	if lc, ok, err := e.Store.EpicLifecycle(seed.SessionID); err != nil || ok {
		return lc, err
	}
	if o.openedBy == "" {
		e.noticeOpened(ctx, Location{Server: seed.Server, Block: lead}, seed.Name, by, o.project)
	}
	return e.advanceEpic(ctx, seed, store.EpicPartialStart, op)
}

// lockedStartEpic is startEpic under LockEpicLifecycle.
func (e Env) lockedStartEpic(ctx context.Context, o opener, seed store.EpicLifecycle, lead string, by core.Handle, op *store.EpicOpRecord) (store.EpicLifecycle, error) {
	unlock, err := e.Store.LockEpicLifecycle(ctx)
	if err != nil {
		return store.EpicLifecycle{}, err
	}
	defer unlock()
	return e.startEpic(ctx, o, seed, lead, by, op)
}

func fill[T comparable](dst *T, v T) {
	var zero T
	if *dst == zero {
		*dst = v
	}
}

// openedBy is who ran the first run of the open op, as its session's policy
// says, else the personal agent it was for; "" when neither is recorded.
func (e Env) openedBy(op store.EpicOpRecord) core.Handle {
	if p, ok, err := e.Store.SessionPolicy(op.SessionID); err == nil && ok {
		return p.CreatedBy
	}
	return op.PersonalHandle
}

// reconcileOpen is a retry of the `epic --op-id` op recorded: it starts
// nothing. It finds the Epic session the first run created, links it again,
// records the session's delegated policy and crew if the first run could
// not, waits as the first run did for its lead, and moves the lifecycle on.
func (e Env) reconcileOpen(ctx context.Context, o opener, op store.EpicOpRecord, seed store.EpicLifecycle, grant epicGrant) (EpicResult, error) {
	res := EpicResult{SessionID: op.SessionID, Ref: op.Ref, For: op.For, OpID: op.OpID, Replayed: true, Hub: o.hub.Dir(), NoHub: o.noHub(),
		Lead: EpicLead{Role: epicLead(seed.Crew), EpicAgent: EpicAgent{Block: op.LeadBlock, harness: core.KindOf(op.LeadHandle)}}}
	if op.WorktreeDir != "" {
		res.Worktree = &EpicWorktree{Dir: op.WorktreeDir, Branch: op.WorktreeBranch}
	}
	lc, ok, err := e.Store.EpicLifecycle(op.SessionID)
	if err != nil {
		return res, err
	}
	if !ok {
		// The first run died before it recorded the Epic: whose it is comes
		// first, as in that run, so a link by whoever retries owns nothing;
		// and the desktop, which has not heard of the Epic either.
		if lc, err = e.lockedStartEpic(ctx, o, seed, op.LeadBlock, e.openedBy(op), &op); err != nil {
			return res, fmt.Errorf("record the lifecycle: %w", err)
		}
	}
	res.LifecycleState = lc.State
	if res.Ref == "" {
		res.Ref = lc.Ref
	}
	if lc.State == store.EpicClosed {
		return res, refusal(fault.Conflict, "op_id_reused", "--op-id %q opened the Epic %s, which was closed; a new Epic needs a new op id", op.OpID, op.SessionID)
	}
	if _, err := e.Rex.InspectSession(ctx, op.SessionID); errors.Is(err, rex.ErrNotFound) {
		return res, fmt.Errorf("--op-id %q opened the Epic session %s, which Rex no longer has; nothing was started again (a new Epic needs a new op id)", op.OpID, op.SessionID)
	} else if err != nil {
		return res, fmt.Errorf("inspect the Epic session %s that --op-id %q opened: %w", op.SessionID, op.OpID, err)
	}
	var errs []error
	if err := e.ensureEpicPolicy(op, seed.Crew, o.op.By()); err != nil {
		errs = append(errs, fmt.Errorf("record the Epic policy: %w", err))
	}
	if err := e.putOrigin(o, op.SessionID); err != nil {
		errs = append(errs, fmt.Errorf("record what opened the Epic: %w", err))
	}
	if seed.Crew != "" {
		if err := e.ensureSessionCrew(ctx, op.SessionID, seed.Crew, o.op.By()); err != nil {
			errs = append(errs, fmt.Errorf("record the crew: %w", err))
		}
	}
	// The first run's grant stands; one it never wrote is written now.
	if err := e.notarize(op.SessionID, o.op, grant); err != nil {
		errs = append(errs, fmt.Errorf("notarize the grant: %w", err))
	} else {
		res.GoalPath, res.GrantPath = e.grantPaths(op.SessionID)
	}
	if res.Linked, err = e.linkEpic(ctx, o, op.SessionID); err != nil {
		errs = append(errs, fmt.Errorf("link: %w", err))
	}
	if err := e.ensureSupervisorForEpic(op.SessionID, o.hub.Dir()); err != nil {
		fmt.Fprintf(Diagnostics, "start supervisor for %s: %v\n", op.SessionID, err)
	}
	if owner, err := e.ownerOf(o.hub, op.SessionID); err != nil {
		errs = append(errs, err)
	} else {
		res.Project = e.seatNamed(ctx, owner.Project)
	}
	errs = append(errs, e.awaitEpicAgents(ctx, &res)...)
	state := store.EpicPartialStart
	if res.Lead.Status == core.StartupAdopted {
		state = store.EpicOpened
	}
	if lc, err := e.lockedAdvanceEpic(ctx, seed, state, &op); err != nil {
		errs = append(errs, fmt.Errorf("record the lifecycle: %w", err))
	} else {
		res.LifecycleState = lc.State
	}
	return res, errors.Join(errs...)
}

// noNewSession reports whether Rex lists no session it did not list
// before (prior): proof that a failed session.create started nothing. Any
// doubt, a failed listing included, is false.
func (e Env) noNewSession(ctx context.Context, prior []string) bool {
	after, err := e.Rex.ListSessions(context.WithoutCancel(ctx))
	if err != nil {
		return false
	}
	for _, id := range after {
		if !slices.Contains(prior, id) {
			return false
		}
	}
	return true
}

// dropUnstartedOp removes the intent of op, an open whose session.create
// started nothing (noNewSession): no retry needs the intent, and no other
// open's session is taken for its (adoptCreated). The caller holds
// LockEpicLifecycle.
func (e Env) dropUnstartedOp(op store.EpicOpRecord) {
	// Best effort: an intent left behind only makes a retry more careful.
	_ = e.Store.DeleteEpicOp(store.EpicOpOpen, op.OpID)
}

// liveOpenCandidates returns every live Rex session not in op.PriorSessions
// matching name (when non-empty) and not already owned by another open op or an
// open-written lifecycle.
func (e Env) liveOpenCandidates(ctx context.Context, on Terminal, op store.EpicOpRecord, others []store.EpicOpRecord, name string) ([]string, error) {
	ids, err := on.ListSessions(ctx)
	if err != nil {
		return nil, fmt.Errorf("list Rex's sessions for the one --op-id %q created: %w", op.OpID, err)
	}
	var fresh []string
	for _, id := range ids {
		if slices.Contains(op.PriorSessions, id) {
			continue
		}
		s, err := on.InspectSession(ctx, id)
		if errors.Is(err, rex.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("inspect %s for the session --op-id %q created: %w", id, op.OpID, err)
		}
		if name != "" && s.Label != name {
			continue
		}
		if slices.ContainsFunc(others, func(o store.EpicOpRecord) bool { return o.SessionID == id }) {
			continue
		}
		// A lifecycle an open wrote; a hand-back alone writes one too, and
		// says nothing of who opened the session.
		if lc, ok, err := e.Store.EpicLifecycle(id); err != nil {
			return nil, err
		} else if ok && lc.OpenOpID != op.OpID && (lc.OpenOpID != "" || !lc.OpenedAt.IsZero()) {
			continue
		}
		fresh = append(fresh, id)
	}
	return fresh, nil
}

// recordedSessionForOpenOp checks persisted lifecycles and session policies for
// a session already stamped with opID, so an open op whose session was closed
// or killed before EpicOp.SessionID was recorded still resolves to that session
// instead of creating a second one.
func (e Env) recordedSessionForOpenOp(opID string) (string, bool, error) {
	if opID == "" {
		return "", false, nil
	}
	lcs, err := e.Store.EpicLifecycles()
	if err != nil {
		return "", false, err
	}
	for _, lc := range lcs {
		if lc.OpenOpID == opID {
			return lc.SessionID, true, nil
		}
	}
	policies, err := e.Store.SessionPolicies()
	if err != nil {
		return "", false, err
	}
	for _, p := range policies {
		if p.OpenOpID == opID {
			return p.SessionID, true, nil
		}
	}
	return "", false, nil
}

// creatingOpenForClose checks whether any unfinished EpicCreating open op could
// own epic before close kills it. A policy stamped with OpenOpID identifies the
// exact owner; without one, ownership falls back to PriorSessions/server/label
// and refuses with fault.Conflict if more than one unfinished open op (or more
// than one live session for that open op) could match. The caller holds
// LockEpicLifecycle and LockLifecycle.
func (e Env) creatingOpenForClose(ctx context.Context, on Terminal, epic core.SessionKey) (*store.EpicOpRecord, error) {
	openOps, err := e.Store.EpicOps(store.EpicOpOpen)
	if err != nil {
		return nil, err
	}
	if len(openOps) == 0 {
		return nil, nil
	}
	if slices.ContainsFunc(openOps, func(o store.EpicOpRecord) bool { return o.SessionID == epic.SessionID }) {
		return nil, nil
	}
	lc, hasLC, err := e.Store.EpicLifecycle(epic.SessionID)
	if err != nil {
		return nil, err
	}
	if hasLC && lc.OpenOpID != "" {
		for i := range openOps {
			if openOps[i].OpID == lc.OpenOpID && openOps[i].State == store.EpicCreating && openOps[i].SessionID == "" {
				match := openOps[i]
				return &match, nil
			}
		}
		return nil, nil
	}
	if hasLC && !lc.OpenedAt.IsZero() {
		return nil, nil
	}
	var creating []store.EpicOpRecord
	for _, o := range openOps {
		if o.State == store.EpicCreating && o.SessionID == "" {
			creating = append(creating, o)
		}
	}
	if len(creating) == 0 {
		return nil, nil
	}
	p, hasPolicy, err := e.Store.SessionPolicy(epic.SessionID)
	if err != nil {
		return nil, err
	}
	if hasPolicy && p.OpenOpID != "" {
		for i := range creating {
			if creating[i].OpID == p.OpenOpID {
				match := creating[i]
				return &match, nil
			}
		}
		return nil, nil
	}
	var candidates []store.EpicOpRecord
	for _, o := range creating {
		if o.Server != "" && epic.Server != "" && o.Server != epic.Server {
			continue
		}
		if slices.Contains(o.PriorSessions, epic.SessionID) {
			continue
		}
		candidates = append(candidates, o)
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	s, inspectErr := on.InspectSession(ctx, epic.SessionID)
	switch {
	case inspectErr == nil:
		candidates = slices.DeleteFunc(candidates, func(o store.EpicOpRecord) bool {
			return o.Name != "" && s.Label != o.Name
		})
	case errors.Is(inspectErr, rex.ErrNotFound):
		candidates = slices.DeleteFunc(candidates, func(o store.EpicOpRecord) bool {
			if o.CreatedAt.IsZero() {
				return false
			}
			if hasPolicy && !p.CreatedAt.IsZero() && p.CreatedAt.Before(o.CreatedAt) {
				return true
			}
			if hasLC && !lc.UpdatedAt.IsZero() && lc.UpdatedAt.Before(o.CreatedAt) {
				return true
			}
			return false
		})
	default:
		return nil, fmt.Errorf("inspect %s against unfinished open ops: %w", epic.SessionID, inspectErr)
	}
	switch len(candidates) {
	case 0:
		return nil, nil
	case 1:
		cand := candidates[0]
		if inspectErr == nil {
			others := slices.DeleteFunc(slices.Clone(openOps), func(o store.EpicOpRecord) bool { return o.OpID == cand.OpID })
			live, err := e.liveOpenCandidates(ctx, on, cand, others, cand.Name)
			if err != nil {
				return nil, err
			}
			for _, id := range live {
				if id != epic.SessionID {
					return nil, refusal(fault.Conflict, "op_id_ambiguous", "unfinished --op-id %q could own %s or %s; reconcile that open op before closing %s", cand.OpID, epic.SessionID, id, epic.SessionID)
				}
			}
		}
		return &cand, nil
	default:
		names := make([]string, len(candidates))
		for i, o := range candidates {
			names[i] = fmt.Sprintf("%q", o.OpID)
		}
		slices.Sort(names)
		return nil, refusal(fault.Conflict, "op_id_ambiguous", "session %s could belong to more than one unfinished `epic open --op-id` (%s); reconcile those open ops before closing it", epic.SessionID, strings.Join(names, ", "))
	}
}

// bindCreatingOpen durably binds an unfinished EpicCreating open op to session
// before close kills it, so a later retry reconciles that closed/vanished
// session instead of creating a second one. The caller holds LockEpicLifecycle.
func (e Env) bindCreatingOpen(ctx context.Context, on Terminal, op *store.EpicOpRecord, session string) error {
	if op.LeadBlock == "" {
		crewName := ""
		if p, ok, err := e.Store.SessionPolicy(session); err == nil && ok {
			crewName = p.Crew
		}
		if blocks, err := on.ListBlocks(ctx, session); err == nil {
			if leads := leadBlocks(blocks, epicLead(crewName)); len(leads) == 1 {
				op.LeadBlock = leads[0]
			}
		}
	}
	op.SessionID, op.PriorSessions = session, nil
	op.Advance(store.EpicPartialStart, e.Now().UTC())
	if err := e.Store.PutEpicOp(*op); err != nil {
		return fmt.Errorf("bind %s to open --op-id %q before closing: %w", session, op.OpID, err)
	}
	return nil
}

// openOpIDForSession returns the open --op-id recorded for session in its
// policy or open op records, or "" when none was recorded.
func (e Env) openOpIDForSession(session string) (string, error) {
	if p, ok, err := e.Store.SessionPolicy(session); err != nil {
		return "", err
	} else if ok && p.OpenOpID != "" {
		return p.OpenOpID, nil
	}
	ops, err := e.Store.EpicOps(store.EpicOpOpen)
	if err != nil {
		return "", err
	}
	for _, o := range ops {
		if o.SessionID == session {
			return o.OpID, nil
		}
	}
	return "", nil
}

// adoptCreated settles an open op whose first run asked Rex for its session
// and ended before recording which (store.EpicCreating). Only evidence of
// this open binds a session to it, never a label: first the policy (or
// lifecycle) newEpicSession stamped with op.OpID, which binds its session
// whether or not Rex still has it; failing that, a session Rex has now and
// did not have then (op.PriorSessions), labelled name, in which the lead's
// reserved handle (op.LeadHandle) holds its lease. A live one is recorded in
// op, whose lifecycle reconcileOpen then starts, and found is true. With no new
// session labelled name, found is false and the op may create it; with new
// ones and no evidence for any, it is refused and nothing is created (the
// lead may not have started yet). The caller holds LockEpicLifecycle.
func (e Env) adoptCreated(ctx context.Context, op *store.EpicOpRecord, crewName, name string) (found bool, err error) {
	session, bind, err := e.createdSession(ctx, *op, name)
	if err != nil || session == "" {
		return false, err
	}
	if bind {
		if err := e.bindCreatingOpen(ctx, e.Rex, op, session); err != nil {
			return false, fmt.Errorf("record %s, the session --op-id %q created: %w", session, op.OpID, err)
		}
		return true, nil
	}
	blocks, err := e.Rex.ListBlocks(ctx, session)
	if err != nil {
		return false, fmt.Errorf("list the blocks of %s, the session --op-id %q created: %w", session, op.OpID, err)
	}
	lead := epicLead(crewName)
	leads := leadBlocks(blocks, lead)
	if len(leads) != 1 {
		return false, fmt.Errorf("--op-id %q: its session %s does not hold one %s; nothing was started", op.OpID, session, lead)
	}
	op.SessionID, op.LeadBlock, op.PriorSessions = session, leads[0], nil
	op.Advance(store.EpicPartialStart, e.Now().UTC())
	if err := e.Store.PutEpicOp(*op); err != nil {
		return false, fmt.Errorf("record %s, the session --op-id %q created: %w", session, op.OpID, err)
	}
	return true, nil
}

// createdSession is adoptCreated's decision, writing nothing: the session
// the creating op's first run created ("" when Rex shows none it could
// have), or op_id_unproven when that cannot be told. bind says its own
// policy or lifecycle names a session Rex no longer lists as a new one of
// its label, which is bound as it is; otherwise the session is adopted.
func (e Env) createdSession(ctx context.Context, op store.EpicOpRecord, name string) (session string, bind bool, err error) {
	ops, err := e.Store.EpicOps(store.EpicOpOpen)
	if err != nil {
		return "", false, err
	}
	others := slices.DeleteFunc(ops, func(o store.EpicOpRecord) bool { return o.OpID == op.OpID })
	fresh, err := e.liveOpenCandidates(ctx, e.Rex, op, others, name)
	if err != nil {
		return "", false, err
	}
	session, recorded, err := e.recordedSessionForOpenOp(op.OpID)
	if err != nil {
		return "", false, err
	}
	switch {
	case recorded && !slices.Contains(fresh, session):
		return session, true, nil
	case recorded:
		return session, false, nil
	case len(fresh) == 0:
		// Its lead's launch receipt says this op started a session: never
		// start another, whatever became of that one's label.
		if in, ok, err := e.launchReceipt(op); err != nil || ok {
			if err != nil {
				return "", false, err
			}
			return "", false, refusal(fault.Conflict, "op_id_unproven", "--op-id %q: its lead %s was launched in %s, which Rex no longer lists as a new session labelled %q; nothing was started: close that session or open under a new op id", op.OpID, op.LeadHandle, in.SessionID, name)
		}
		return "", false, nil
	}
	owned, err := e.launchedBy(op, fresh)
	if err != nil {
		return "", false, err
	}
	if len(owned) != 1 {
		return "", false, refusal(fault.Conflict, "op_id_unproven", "--op-id %q: Rex has %d new session(s) labelled %q (%s), and nothing recorded ties one to this op (no policy stamped with it, and its lead %s was not launched in one); nothing was started: retry once its lead has started, or close the ones that are not its Epic", op.OpID, len(fresh), name, strings.Join(fresh, ", "), op.LeadHandle)
	}
	return owned[0], false, nil
}

// launchedBy is the sessions of candidates op's own lead was launched in:
// the agent of the handle op reserved, adopted by this launch's reservation
// (its identity's Launch is op's, not a later launch that reused the
// handle), in the session that first adoption recorded (LaunchedIn), not
// wherever the conversation has resumed since. That is the launch identity
// of an open no record names.
func (e Env) launchedBy(op store.EpicOpRecord, candidates []string) ([]string, error) {
	in, ok, err := e.launchReceipt(op)
	if err != nil || !ok || !slices.Contains(candidates, in.SessionID) || op.Server != "" && in.Server != "" && in.Server != op.Server {
		return nil, err
	}
	return []string{in.SessionID}, nil
}

// launchReceipt is where op's own lead was first adopted, when the agent of
// the handle op reserved carries this launch's digest: proof that op
// started a session, whatever its label is now.
func (e Env) launchReceipt(op store.EpicOpRecord) (store.Place, bool, error) {
	if op.LeadHandle == "" || op.LeadLaunch == "" {
		return store.Place{}, false, nil
	}
	r, ok, err := e.agentOf(op.LeadHandle)
	if err != nil || !ok || r.Launch != op.LeadLaunch || r.LaunchedIn.SessionID == "" {
		return store.Place{}, false, err
	}
	return r.LaunchedIn, true, nil
}

// ensureEpicPolicy records the delegated policy of op's Epic unless one is:
// a first run that died between creating the session and writing it
// (newEpicSession) leaves its agents' later summons without it.
func (e Env) ensureEpicPolicy(op store.EpicOpRecord, crewName string, by core.Handle) error {
	if _, ok, err := e.Store.SessionPolicy(op.SessionID); err != nil || ok {
		return err
	}
	p := epicPolicy(op.SessionID, op.Server, crewName, by, e.Now().UTC())
	p.OpenOpID = op.OpID
	return e.Store.PutSessionPolicy(p)
}

// ensureSessionCrew records crew as session's crew unless one is.
func (e Env) ensureSessionCrew(ctx context.Context, session, crewName string, by core.Handle) error {
	unlock, err := e.Store.LockLifecycle(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if _, ok, err := e.Store.SessionCrew(session); err != nil || ok {
		return err
	}
	return e.Store.PutSessionCrew(session, store.SessionCrew{Crew: crewName, ClaimedBy: by, ClaimedAt: e.Now().UTC()})
}

// awaitEpicAgents waits, until ctx ends, for the Epic's lead to be adopted,
// and fills in how its startup ended.
func (e Env) awaitEpicAgents(ctx context.Context, res *EpicResult) []error {
	if e.timings.awaitEpicMax > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, e.timings.awaitEpicMax)
		defer cancel()
	}
	var errs []error
	a := &res.Lead.EpicAgent
	s, err := e.AwaitStartup(ctx, a.Block, a.harness)
	if err != nil {
		return append(errs, fmt.Errorf("await %s: %w", a.Block, err))
	}
	a.Startup = s
	return errs
}

// leadBlocks are the blocks whose label names role.
func leadBlocks(blocks []rex.Block, role string) []string {
	var out []string
	for _, b := range blocks {
		if core.Role(b.Label) == role {
			out = append(out, b.ID)
		}
	}
	return out
}

// finishClose kills the Epic's session (one already gone is not an error),
// parks its agents, removes every link to it that grants caller (me), and
// records the Epic closed, with op when there is one; the closed lifecycle
// stays as the close's tombstone. pin is the hand-back the close was asked
// to close on: a keyed close's is its record's. The caller holds
// LockEpicLifecycle and then LockLifecycle.
func (e Env) finishClose(ctx context.Context, on Terminal, epic core.SessionKey, c closer, op *store.EpicOpRecord, pin HandBackPin) (CloseResult, error) {
	res := CloseResult{SessionID: epic.SessionID, Changed: true}
	if op != nil {
		res.OpID = op.OpID
	}
	// Defense-in-depth for replayClose of a pre-existing EpicClosing op: bind
	// any matching unfinished open op before KillSession so a retry of that
	// open op never creates a second Rex session.
	matchOp, err := e.creatingOpenForClose(ctx, on, epic)
	if err != nil {
		return res, err
	}
	if matchOp != nil {
		if err := e.bindCreatingOpen(ctx, on, matchOp, epic.SessionID); err != nil {
			return res, err
		}
	}
	// Every close reaches its kill through here, a keyed retry included:
	// the hand-back it closes on is checked against its pin and the grant's
	// head, under the lock, before the fence.
	if err := e.refuseStaleHandBack(epic.SessionID, pin); err != nil {
		return res, err
	}
	// The fence before the first destructive step: from here on the
	// Epic's grant no longer changes (refuseClosed), even if this run dies
	// before the closed tombstone. A kill that fails keeps it too, failing
	// closed: the close is run again to finish.
	closing := store.Closing{At: e.Now()}
	if op != nil {
		closing.OpID = op.OpID
	}
	if err := e.Store.MarkClosing(epic.SessionID, closing); err != nil {
		return res, fmt.Errorf("fence the Epic's grant before closing it: %w", err)
	}
	// Its pending amendments die with it, each kept void in its Hub's inbox.
	if _, err := e.VoidPending(ctx, epic.SessionID, "epic_closed"); err != nil {
		return res, fmt.Errorf("void the Epic's pending amendments: %w", err)
	}
	// Killed first: parking first would retire the wakers of agents that
	// stay alive if the kill fails. The lock keeps the session's watcher
	// and the dying agents' SessionEnd hooks from parking them meanwhile.
	if err := on.KillSession(ctx, epic.SessionID); err != nil && !errors.Is(err, rex.ErrNotFound) {
		return res, fmt.Errorf("kill the Epic's session: %w", err)
	}
	if res.Parked, err = e.parkClosed(epic); err != nil {
		return res, err
	}
	// A report on disk its last run never told the Hub is kept while the
	// links still say which Hub that is: it is shown once, as the rest is.
	if _, err := e.keepStoredHandBack(ctx, epic.SessionID); err != nil {
		fmt.Fprintf(Diagnostics, "keep the last hand-back of %s: %v\n", epic.SessionID, err)
	}
	links, err := e.closeLinksFor(c, epic)
	if err != nil {
		return res, err
	}
	lcExisting, hasLC, err := e.Store.EpicLifecycle(epic.SessionID)
	if err != nil {
		return res, err
	}
	openOpID, err := e.openOpIDForSession(epic.SessionID)
	if err != nil {
		return res, err
	}
	var closedLinks []core.Link
	if op != nil {
		closedLinks = mergeLinks(closedLinks, op.ClosedLinks...)
	}
	if hasLC {
		closedLinks = mergeLinks(closedLinks, lcExisting.ClosedLinks...)
	}
	closedLinks = mergeLinks(closedLinks, links...)
	// Persist the unlink-phase grant snapshot durably onto both op (when
	// keyed) and lifecycle.json BEFORE the first DeleteLink — even when
	// lifecycle.json was initially absent — so a crash between unlink and the
	// final closed tombstone never loses the closer's archive across retries
	// or racing unkeyed closes.
	if op != nil && !slices.EqualFunc(closedLinks, op.ClosedLinks, core.Link.Equal) {
		op.ClosedLinks = slices.Clone(closedLinks)
		if err := e.Store.PutEpicOp(*op); err != nil {
			return res, fmt.Errorf("record the close under --op-id %q: %w", op.OpID, err)
		}
	}
	if hasLC {
		if !slices.EqualFunc(closedLinks, lcExisting.ClosedLinks, core.Link.Equal) {
			lcExisting.ClosedLinks = slices.Clone(closedLinks)
			if err := e.Store.PutEpicLifecycle(lcExisting); err != nil {
				return res, fmt.Errorf("record the Epic's closed grants: %w", err)
			}
		}
	} else if len(closedLinks) > 0 {
		lcExisting = store.EpicLifecycle{
			SessionID:   epic.SessionID,
			Server:      epic.Server,
			OpenOpID:    openOpID,
			State:       store.EpicPartialStart,
			UpdatedAt:   e.Now().UTC(),
			ClosedLinks: slices.Clone(closedLinks),
		}
		if err := e.Store.PutEpicLifecycle(lcExisting); err != nil {
			return res, fmt.Errorf("record the Epic's closed grants: %w", err)
		}
	}
	// The closer owns only an Epic nobody else does; read before the links go.
	owner, err := e.ownerOf(c.me.Hub, epic.SessionID)
	if err != nil {
		return res, err
	}
	if owner.none() && c.personal() {
		owner = c.op.Agent.owning()
	}
	for _, l := range links {
		if _, err := e.Store.DeleteLink(l); err != nil {
			return res, fmt.Errorf("unlink the Epic: %w", err)
		}
	}
	res.Unlinked = true
	seed := store.EpicLifecycle{SessionID: epic.SessionID, Server: epic.Server, Hub: c.me.Hub, Project: owner.Project.Name, PersonalHandle: owner.Handle, PersonalSessionID: c.personalSession(), Seat: owner.seat(), OpenOpID: openOpID, ClosedLinks: closedLinks}
	if op != nil {
		seed.CloseOpID = op.OpID
	}
	if pin.set() {
		seed.ClosedHandBackSeq = pin.Seq
		seed.ClosedHandBackDigest = pin.Digest
	}
	lc, err := e.advanceEpic(ctx, seed, store.EpicClosed, op)
	if err != nil {
		return res, fmt.Errorf("the Epic is closed; recording it in its lifecycle failed: %w", err)
	}
	res.LifecycleState = lc.State
	return res, nil
}

func (e Env) closeLinksFor(c closer, epic core.SessionKey) ([]core.Link, error) {
	if c.personal() {
		return e.linksFor(c.me, epic)
	}
	return e.linksToEpic(epic.SessionID)
}

func mergeLinks(dst []core.Link, src ...core.Link) []core.Link {
	out := slices.Clone(dst)
	for _, l := range src {
		if !slices.ContainsFunc(out, func(e core.Link) bool { return e.SameGrant(l) }) {
			out = append(out, l)
		}
	}
	return out
}
