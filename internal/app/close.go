package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"time"

	"github.com/loaful/corex/internal/fault"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/detect"
	"github.com/loaful/corex/internal/fsutil"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
)

// Closing an Epic is the second half of a two-phase end: the lead hands
// back and the Hub's inbox rings the personal agent, who asks the user;
// on the user's words the personal agent closes the Epic's Rex session.
// Nothing closes an Epic on its own: a hand-back can leave items only the
// user can act on, and a killed session's screens are gone for good.

// CloseRequest is what the Operator asks.
type CloseRequest struct {
	Session string // the Epic's Rex session id
	// Hub, when set, closes only an Epic of that Hub directory.
	Hub string
	// Asked is the user's own words asking to close it, its grant.
	Asked string
	// Force closes while an agent of the Epic is working, waiting on a
	// dialog, holds unread mail, or reports no state, and while its
	// worktree holds work git-slot would not release it over; the slot and
	// its work stay as they are then.
	Force bool
	// OpID names this request, so a retry with the same OpID finishes the
	// close the first run started, even once its link is gone; "" for none.
	OpID string
	// DryRun runs every guard, the busy and worktree checks included, and
	// stops before anything is recorded, killed, parked, or unlinked.
	DryRun bool
	// HandBack, when set, is the seq of the hand-back the caller verified:
	// the close is refused (hand_back_mismatch) unless it is the Epic's
	// published hand-back when the close is checked, on a retry too. Part of
	// the request's identity.
	HandBack int
	// pin is that hand-back with the digest its seq has (planClose).
	pin HandBackPin
	// Within bounds the close from when git-slot has said what the Epic's
	// worktree holds, a check with a limit of its own (GitSlot.forecast); 0
	// for as long as the context lasts. It is no part of the request's
	// identity.
	Within time.Duration
}

// HandBackPin names a published hand-back by its Seq and the Digest that seq
// has: a Seq never changes its digest (RecordHandBackWith). The zero pin names
// none.
type HandBackPin struct {
	Seq    int
	Digest string
}

func (p HandBackPin) set() bool { return p != HandBackPin{} }

// handBackPin is the pin of session's hand-back seq, with no digest when the
// Epic has no such hand-back: that one is never the published one.
func (e Env) handBackPin(session string, seq int) (HandBackPin, error) {
	switch {
	case seq == 0:
		return HandBackPin{}, nil
	case seq < 0:
		return HandBackPin{}, fault.New(fault.InvalidInput, "--hand-back %d is not 1 or more", seq).With("field", "--hand-back")
	}
	pin := HandBackPin{Seq: seq}
	hb, ok, err := e.Store.HandBack(session)
	if err != nil {
		return pin, err
	}
	if n := numbered(hb); ok && n.Seq == seq {
		pin.Digest = n.Digest
		return pin, nil
	}
	lc, _, err := e.Store.EpicLifecycle(session)
	if err != nil {
		return pin, err
	}
	if i := slices.IndexFunc(lc.HandBacks, func(r store.HandBackRef) bool { return r.Seq == seq }); i >= 0 {
		pin.Digest = lc.HandBacks[i].Digest
	}
	return pin, nil
}

// CheckHandBackRead refuses read, a seq and the digest its caller read under
// it, when session's hand-back of that seq has another digest.
func (e Env) CheckHandBackRead(session string, read HandBackPin) error {
	pin, err := e.handBackPin(session, read.Seq)
	if err != nil || pin.Digest == "" || pin.Digest == read.Digest {
		return err
	}
	return refusal(fault.Conflict, "hand_back_mismatch", "the hand-back %d of the Epic is not the report you read (its digest is %s): read it again (epic show), verify it, and close on it", read.Seq, pin.Digest).
		With("hand_back", read.Seq).WithNext("corex epic show " + session)
}

// pinOf is the hand-back the close recorded as op was pinned to.
func pinOf(op store.EpicOpRecord) HandBackPin {
	return HandBackPin{Seq: op.ExpectedSeq, Digest: op.ExpectedDigest}
}

// refuseHandBackMismatch refuses a close of session pinned to pin unless
// (seq, digest), the hand-back the check reads, is that one; seq 0 for
// none, which no pin names. --force does not pass it.
func refuseHandBackMismatch(session string, pin HandBackPin, seq int, digest string) error {
	if !pin.set() || seq == pin.Seq && digest == pin.Digest {
		return nil
	}
	got := "has no published hand-back"
	if seq > 0 {
		got = fmt.Sprintf("has hand-back %d", seq)
	}
	return refusal(fault.Conflict, "hand_back_mismatch", "the Epic %s, not the hand-back %d this close was asked to close on: read it again (epic show), verify it, and close on it", got, pin.Seq).
		With("hand_back", pin.Seq).With("hand_back_seq", seq).
		WithNext("corex epic show " + session)
}

// refusePublishedMismatch is refuseHandBackMismatch against session's
// published hand-back (hand-back.json, numbered). An unpinned close reads
// nothing here.
func (e Env) refusePublishedMismatch(session string, pin HandBackPin) error {
	if !pin.set() {
		return nil
	}
	hb, ok, err := e.Store.HandBack(session)
	if err != nil {
		return err
	}
	var n store.HandBack
	if ok {
		n = numbered(hb)
	}
	return refuseHandBackMismatch(session, pin, n.Seq, n.Digest)
}

// CloseResult is what was closed. Replayed says a retry of OpID found the
// close its first run started and finished it. Changed is false when the
// Epic was closed already (by another personal agent of the Hub, or another
// op id): nothing was killed, parked, or unlinked again.
type CloseResult struct {
	SessionID      string        `json:"session_id"`
	Changed        bool          `json:"changed"`
	Parked         []core.Handle `json:"parked"`
	Unlinked       bool          `json:"unlinked"`
	OpID           string        `json:"op_id,omitempty"`
	LifecycleState string        `json:"lifecycle_state,omitempty"`
	Replayed       bool          `json:"replayed,omitempty"`
	// DryRun marks a preview of a close every guard allowed.
	DryRun bool `json:"dry_run,omitempty"`
	// Slot is the Epic's worktree and how its release went (released,
	// ended, kept, uncertain), when the Epic has one. A release never fails
	// or undoes the close: one that did not end the occupancy stays listed
	// on `epic list`, with its next action.
	Slot *EpicSlot `json:"slot,omitempty"`
	// Would is a dry run's preview: what the close would change now.
	Would *ClosePreview `json:"would,omitempty"`
}

// ClosePreview is what a close would change, found by the checks the close
// itself makes: the live agents it would park, the links to the Epic it
// would remove (a Hub's, or a personal session's), and the Epic's worktree slot it would
// try to release (nil when it has none open), with how that would go.
type ClosePreview struct {
	Park        []core.Handle `json:"park"`
	Unlink      []ShownLink   `json:"unlink"`
	Slot        *EpicSlot     `json:"slot"`
	SlotRelease *SlotForecast `json:"slot_release,omitempty"`
}

// SlotForecast is how the release of a slot would go now, by git-slot's own
// dry run of it: Outcome as the closed Epic's slot.state would say it
// (released, ended, kept, uncertain), and for the last two git-slot's code
// and message.
type SlotForecast struct {
	Outcome string `json:"outcome"`
	Reason  string `json:"reason,omitempty"`
	Detail  string `json:"detail,omitempty"`
}

// CloseEpicFor closes the Epic session r.Session for the Operator op: it kills the Rex session, parks every live agent recorded in it as
// departed for epic_closed (handles stay reserved for a resume, ReserveFor),
// removes every link to it the caller's Hub holds, and records the Epic's
// lifecycle closed. A personal agent closes an Epic linked to its Hub (or
// its session): any of the Hub's may (core.LinkMatchesPersonal), and the
// lifecycle's personal agent is a delivery preference, never the one
// allowed. Any other Operator, the user's, closes any Epic the records
// know (its lifecycle, link, or policy), never a Hub's session, and with
// r.Hub only one of that Hub; it removes every link to it.
//
// It refuses a request without the user's words, and an Epic the Operator
// may not close; unless
// forced, also while an agent a close waits for (RoleCaps) is not at rest or
// holds unread mail, and while the Epic's worktree is not known to be
// releasable (slotCheck): its session, which can still commit and push what
// is there, would be gone. Membership, the link, and the busy check are decided
// under LockEpicLifecycle and then LockLifecycle, so two closes of one Epic
// (two tabs of the Hub, two op ids) converge on one termination: the second
// finds the closed lifecycle (its tombstone) and returns changed false,
// killing nothing. With r.OpID (whose identity is the Hub, the Epic, and
// --force), the close is recorded once those guards pass and before the
// kill, so a retry of the same request finishes it whatever the first run
// got to, the unlink included; the op id reused for another request is
// refused. Without one, a retry before the lifecycle is closed finishes
// what is left: a session already gone is not an error.
func (e Env) CloseEpicFor(ctx context.Context, op Operator, r CloseRequest) (CloseResult, error) {
	p, err := e.planClose(ctx, op, r)
	if err != nil {
		return CloseResult{SessionID: r.Session, OpID: r.OpID}, err
	}
	if r = p.r; r.Within > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, r.Within)
		defer cancel()
	}
	var settle closeSettle
	res, err := e.closeEpic(ctx, p, &settle)
	if r.DryRun || settle.key == (core.SessionKey{}) {
		return res, err
	}
	// Only once the guards passed (closed now, replayed, or closed already
	// for this caller): any departure of the Epic's close left unfinished is
	// finished here.
	err = errors.Join(err, e.finishQuietly(ctx, e.closedPending(settle.key)))
	// A closed Epic is never revived: its handles leave the amq root, and
	// their identities go. A handle whose mailbox holds mail stays; the
	// roster sweep tries again.
	if res.LifecycleState == store.EpicClosed {
		// Its tombstone is durable and every lock is released: the Epic's
		// worktree slot goes back to git-slot under its lease, found before
		// the roster's identities (its lead's launch) go.
		res.Slot = e.closeSlot(ctx, settle.key.SessionID)
		if rep, rerr := e.retireEpicRoster(ctx, settle.key); rerr != nil || len(rep.Kept) > 0 {
			fmt.Fprintf(Diagnostics, "retire the roster of %s: pruned %v, kept %v: %v\n", settle.key.SessionID, rep.Pruned, rep.Kept, rerr)
		}
		e.answerClosed(ctx, settle.key.SessionID)
		// What nobody heard of it is shown on the desktop now.
		if hub, herr := e.epicHub(settle.key.SessionID); herr != nil {
			fmt.Fprintf(Diagnostics, "sweep the rings of %s: %v\n", settle.key.SessionID, herr)
		} else {
			e.startHubSweep(hub)
		}
	}
	return res, err
}

// closeSlot releases the worktree slot of the closed Epic session with
// `git-slot park <slot> --lease <lease>`, and reports it (nil when the Epic
// has none). The slots are found under LockEpicLifecycle (closedEpicSlots),
// each park runs with no lock held, and its answer is recorded under the
// lock again (settleRelease), so a late answer never undoes a newer one.
// Only a held slot, a kept one, or one whose release is uncertain has a
// lease to try; a release already done is reported as it is, so a repeated
// close is answered the same way. Nothing here changes the close's result.
func (e Env) closeSlot(ctx context.Context, session string) *EpicSlot {
	ctx = context.WithoutCancel(ctx)
	mine, err := e.closedEpicSlots(ctx, session)
	if err != nil {
		fmt.Fprintf(Diagnostics, "the Epic's worktree slots: %v\n", err)
		return nil
	}
	var out *EpicSlot
	for _, a := range mine {
		if a.Lease != "" && (a.State == store.AcqHeld || a.State == store.AcqKept || a.State == store.AcqUncertain) {
			a = e.settleRelease(ctx, a)
		}
		s := e.epicSlot(a)
		if a.State == store.AcqKept && a.Path != "" {
			s.Worktree = heldWork(ctx, a)
		}
		// The one not released is the one to report, when there is one.
		if out == nil || a.Open() {
			out = &s
		}
	}
	return out
}

// heldWork counts what is in the worktree of a, a slot git-slot will not
// park (epic diff lists it).
func heldWork(ctx context.Context, a store.SlotAcquisition) *WorktreeStatus {
	ctx, cancel := context.WithTimeout(ctx, worktreeStatusFor)
	defer cancel()
	st := WorktreeStatusOf(ctx, a.Path, a.Base)
	return &st
}

// slotCheck is the worktree slot a close of its Epic would release, as it
// stands before the close (slot, nil for none), and how git-slot says the
// release would go (release, nil when no lease proves the slot is the
// Epic's, so none would be asked for). asked is false when nothing was
// looked at: the zero slotCheck says nothing of the worktree.
type slotCheck struct {
	asked   bool
	acq     store.SlotAcquisition
	slot    *EpicSlot
	release *SlotForecast
	// gone says Rex showed the Epic's session gone, looked at only when the
	// slot blocks an unforced close that has begun.
	gone bool
}

// checkWorktree is the slotCheck a close r for c decides by, made before
// the lifecycle locks: git-slot's answer, and Rex's, are waited for, and
// every hook on the host needs those. It asks only of an Epic the records
// say c may close (closeTarget, or its own op or tombstone), and only for
// what uses the answer: git-slot for an unforced close not yet finished and
// any preview, Rex only once such a close has begun (heldWorkRefusal).
// closeEpic decides who may close again, under the locks.
func (e Env) checkWorktree(ctx context.Context, c closer, r CloseRequest, hash string) slotCheck {
	if r.Force && !r.DryRun {
		return slotCheck{}
	}
	epic, asks, begun := e.closingNow(c, r, hash)
	if !asks {
		return slotCheck{}
	}
	w := e.checkSlots(ctx, epic.SessionID)
	if w.blocks() && begun && !r.Force {
		w.gone = e.sessionGone(ctx, epic)
	}
	return w
}

// sessionGone reports whether Rex shows epic's session gone; one it cannot
// say of, or not in time, is not.
func (e Env) sessionGone(ctx context.Context, epic core.SessionKey) bool {
	on, err := e.rexOf(epic.Server)
	if err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, sessionGoneFor)
	defer cancel()
	_, err = on.InspectSession(ctx, epic.SessionID)
	return errors.Is(err, rex.ErrNotFound)
}

// sessionGoneFor bounds sessionGone's one look.
const sessionGoneFor = 5 * time.Second

// closingNow is the Epic the records let c make the close r of, when its
// worktree is to be asked about (asks): not when the close is done already,
// by this op or another, unless a preview shows what is left. begun says a
// close of it got as far as its record or its fence and is not done; one that
// begins after this look is not seen, and its worktree still refuses. A
// record that cannot be read asks nothing, and a fence that cannot be read is
// no begun close: the close meets the same error under its locks.
func (e Env) closingNow(c closer, r CloseRequest, hash string) (epic core.SessionKey, asks, begun bool) {
	var op store.EpicOpRecord
	replay := false
	if r.OpID != "" {
		var err error
		if op, replay, err = e.Store.EpicOp(store.EpicOpClose, r.OpID); err != nil {
			return epic, false, false
		}
	}
	lc, ok, err := e.Store.EpicLifecycle(r.Session)
	if err != nil {
		return epic, false, false
	}
	closed := ok && lc.State == store.EpicClosed
	switch {
	case replay:
		closed = closed || op.State == store.EpicClosed
		_, err := e.replayHub(c, op)
		return core.SessionKey{Server: op.Server, SessionID: op.SessionID},
			err == nil && opHashMatches(op, hash) && (r.DryRun || !closed), !closed
	case closed:
		return core.SessionKey{Server: lc.Server, SessionID: r.Session}, r.DryRun && c.owns(lc), false
	}
	if epic, err = e.closeTarget(c, r.Session); err != nil {
		return epic, false, false
	}
	_, begun, err = e.Store.ClosingOf(epic.SessionID)
	return epic, true, begun && err == nil
}

// checkSlots is the slotCheck of the Epic session: of its open slot, or,
// when it has several, of one that would not be released. git-slot answers,
// by the rules of the park the close asks for, so the check and the release
// disagree only over what changed between them. Slot records that cannot be
// read are no answer.
func (e Env) checkSlots(ctx context.Context, session string) slotCheck {
	out := slotCheck{asked: true}
	all, err := e.Store.SlotAcquisitions()
	if err != nil {
		out.release = &SlotForecast{Outcome: store.AcqUncertain, Reason: slotNoAnswer, Detail: err.Error()}
		return out
	}
	for _, a := range all {
		if !e.slotOf(a, session) || !a.Open() || out.blocks() {
			continue
		}
		s := e.epicSlot(a)
		out.acq, out.slot, out.release = a, &s, nil
		if a.Lease == "" {
			continue
		}
		rel := e.Slots.forecast(ctx, a.Repo, a.Slot, a.Lease)
		out.release = &SlotForecast{Outcome: rel.Outcome, Reason: rel.Reason, Detail: rel.Detail}
		if rel.Outcome == store.AcqKept && a.Path != "" {
			s.Worktree = heldWork(ctx, a)
		}
	}
	return out
}

// blocks reports whether the slot is not known to be releasable: git-slot
// would keep it, or did not say.
func (c slotCheck) blocks() bool {
	return c.release != nil && (c.release.Outcome == store.AcqKept || c.release.Outcome == store.AcqUncertain)
}

// heldWorkRefusal refuses an unforced close of session over what the slot
// would leave behind, while the Epic's agents can still settle it. begun
// says an earlier run of a close got as far as its record or its fence: once
// Rex shows the session gone, what is left of that close is finished
// whatever the worktree holds. A close begun is no proof of that: its kill
// may have failed, or never been reached.
func (c slotCheck) heldWorkRefusal(session string, begun bool) error {
	if begun && c.gone {
		return nil
	}
	return c.refusal(session)
}

// refusal is the refusal of a close of session over what blocks it, nil when
// nothing does: reason is worktree_<git-slot's code>, or worktree_unchecked
// when there was no answer, which cannot be told from work that would be
// left behind.
func (c slotCheck) refusal(session string) error {
	if c.asked && !c.blocks() {
		return nil
	}
	const force = "--force (with an --op-id of its own, if the close has one already) closes it anyway and leaves the worktree intact on epic list; once closing is authorized, check epic diff first to ensure no uncommitted user work is abandoned"
	if !c.asked || c.release.Reason == slotNoAnswer {
		why := "the Epic's records changed while it was checked"
		if c.asked {
			why = c.release.Detail
		}
		return refusal(fault.Conflict, "worktree_unchecked", "whether the Epic's worktree holds work not delivered is unknown (%s)", why).
			With("path", c.acq.Path).With("branch", c.acq.Branch).WithRetryable(true).WithHint(force)
	}
	settle := "commit and push what is there (its lead can, while the Epic runs); for work merged since, run `git -C " + shellQuote(c.acq.Repo) + " fetch origin`; then close it again. "
	if c.release.Reason == slotBroken {
		settle = "nothing need be committed for this: settle what git-slot names (its lead can, while the Epic runs), then close it again. "
	}
	f := refusal(fault.Conflict, "worktree_"+c.release.Reason, "git-slot would not release the Epic's worktree %s: %s", c.acq.Path, c.release.Detail).
		With("path", c.acq.Path).With("branch", c.acq.Branch).
		WithHint(settle + force).
		WithNext("corex epic diff " + session)
	if st := c.slot.Worktree; st != nil && st.Error == "" {
		f.With("dirty", st.Dirty).With("unpushed", st.Unpushed)
	}
	return f
}

// closedEpicSlots are the acquisitions of the closed Epic session, under
// LockEpicLifecycle. One is the Epic's when it recorded the session (the
// open writes it as soon as Rex answers, before the session's policy), or,
// when its open died before that, when the handle it reserved for the lead
// was first adopted in the session with that launch (launchReceipt); such
// a one is stamped with the session. Nothing else ties a slot to a
// session: a policy's or op record's open op id may be written by a replay
// or a close that bound the op by its label.
func (e Env) closedEpicSlots(ctx context.Context, session string) ([]store.SlotAcquisition, error) {
	lctx, cancel := context.WithTimeout(ctx, releaseLockFor)
	defer cancel()
	unlock, err := e.Store.LockEpicLifecycle(lctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	all, err := e.Store.SlotAcquisitions()
	if err != nil {
		return nil, err
	}
	var mine []store.SlotAcquisition
	for _, a := range all {
		if !e.slotOf(a, session) {
			continue
		}
		if a.SessionID == "" {
			a.SessionID = session
			if err := e.Store.PutSlotAcquisition(a); err != nil {
				fmt.Fprintf(Diagnostics, "record %s's session %s: %v\n", a.ID, session, err)
			}
		}
		mine = append(mine, a)
	}
	return mine, nil
}

// slotOf reports whether acquisition a is the Epic session's: recorded
// with it, or, unstamped, opened by the launch first adopted in it.
func (e Env) slotOf(a store.SlotAcquisition, session string) bool {
	return a.SessionID == session || a.SessionID == "" && e.launchedIn(a, session)
}

// launchedIn reports whether the lead of acquisition a's open was first
// adopted in session with that open's launch.
func (e Env) launchedIn(a store.SlotAcquisition, session string) bool {
	in, ok, err := e.launchReceipt(store.EpicOpRecord{LeadHandle: a.LeadHandle, LeadLaunch: a.LeadLaunch})
	return err == nil && ok && in.SessionID == session
}

// settleRelease parks a's slot under its lease with no lock held, then
// records the answer under LockEpicLifecycle on the record as it is now:
// only while the record still holds that lease, and never over a release
// already recorded (released or ended), except that a proven release
// replaces ended. It returns the record as it stands.
func (e Env) settleRelease(ctx context.Context, a store.SlotAcquisition) store.SlotAcquisition {
	pctx, cancel := context.WithTimeout(ctx, releaseFor)
	rel := e.Slots.park(pctx, a.Repo, a.Slot, a.Lease)
	cancel()
	lctx, cancel := context.WithTimeout(ctx, releaseLockFor)
	defer cancel()
	unlock, err := e.Store.LockEpicLifecycle(lctx)
	if err != nil {
		fmt.Fprintf(Diagnostics, "record the release of %s (%s): %v\n", a.Slot, rel.Outcome, err)
		return a
	}
	defer unlock()
	cur, ok, err := e.Store.SlotAcquisition(a.ID)
	if err != nil || !ok {
		fmt.Fprintf(Diagnostics, "record the release of %s (%s): its record is gone (%v)\n", a.Slot, rel.Outcome, err)
		return a
	}
	if cur.Lease != a.Lease || !cur.Open() && !(cur.State == store.AcqEnded && rel.Outcome == store.AcqReleased) {
		return cur
	}
	e.recordRelease(&cur, rel)
	return cur
}

// closer is who closes an Epic: the Operator, with its gateway endpoint
// when it is a personal agent, and the Hub directory --hub names.
type closer struct {
	op     Operator
	me     core.Endpoint
	hubDir string
}

func (c closer) personal() bool { return c.op.Personal() }

// newCloser is op closing (or stopping) session, an Epic of the Hub
// directory hub when one is named; it never is the caller's own session. A
// seat of a Hub closes its own Hub's Epics: --hub naming another is refused
// (Authorize), and no flag takes its Hub.
func (e Env) newCloser(op Operator, session, hub string) (closer, error) {
	c := closer{op: op}
	if session == "" || op.Personal() && session == op.Agent.SessionID {
		return c, fmt.Errorf("%w: name an Epic session other than your own", ErrUsage)
	}
	var err error
	if op.Channel() {
		if c.hubDir, err = e.authorizeHub(op, CapEpicClose, hub); err != nil {
			return c, err
		}
		return c, nil
	}
	if c.hubDir, err = hubFlagDir(hub); err != nil || !op.Personal() {
		return c, err
	}
	if c.me, err = e.gatewayEndpoint(*op.Agent); err != nil {
		return c, err
	}
	if c.hubDir != "" && c.me.Hub.Dir() != c.hubDir && !fsutil.DirWithin(op.Agent.Cwd, c.hubDir) {
		return c, refusal(fault.PermissionDenied, "refused", "%s does not work in %s", op.Agent.Handle, hub)
	}
	return c, nil
}

// closeHash is the closeIdentity hash of r for c, read before any lock: a
// personal agent's Hub (its session without one), or for any other Operator
// the Hub the Epic's lifecycle records, which only its open writes.
func (e Env) closeHash(c closer, r CloseRequest) (string, error) {
	id := closeIdentity{Session: r.Session, Force: r.Force, ExpectedSeq: r.pin.Seq, ExpectedDigest: r.pin.Digest}
	if c.personal() {
		id.HubDir = c.me.Hub.Dir()
		if c.me.Hub == "" {
			id.Personal = c.me.Session()
		}
		return requestHash(id), nil
	}
	var err error
	if id.HubDir, err = e.epicHubDir(r.Session); err != nil {
		return "", err
	}
	return requestHash(id), nil
}

// closeSettle is what a close may settle once its locks are released: the
// Epic it was authorized for; zero when its guards refused it.
type closeSettle struct{ key core.SessionKey }

// closedPending is a snapshot of the departures epic's close left
// unfinished: same server and session, departed for epic_closed.
func (e Env) closedPending(epic core.SessionKey) []agent {
	recs, err := e.agents()
	if err != nil {
		fmt.Fprintf(Diagnostics, "list the departures of %s: %v\n", epic.SessionID, err)
		return nil
	}
	var out []agent
	for _, r := range recs {
		if p := r.departure(); p != nil && p.Unfinished && p.DepartReason == store.DepartEpicClosed && r.Server == epic.Server && r.SessionID == epic.SessionID {
			out = append(out, r)
		}
	}
	return out
}

// closePlan is a well-formed close r by c, whose identity is hash, and what
// its Epic's worktree holds.
type closePlan struct {
	r        CloseRequest
	c        closer
	hash     string
	worktree slotCheck
}

// planClose checks the form of the close r by op and looks at the worktree it
// would release, before any lock.
func (e Env) planClose(ctx context.Context, op Operator, r CloseRequest) (p closePlan, err error) {
	// A dry run changes nothing, so it needs no words: it shows what the
	// close they would ask for does.
	if strings.TrimSpace(r.Asked) == "" && !r.DryRun {
		return p, fault.New(fault.ConfirmationRequired, "closing an Epic kills its Rex session and what its panes show; it needs the user's own words asking for it (--asked \"<their words>\")").
			WithCause(ErrRefused).WithNext("corex epic close " + r.Session + " --asked \"<the user's words>\"")
	}
	if err := ValidOpID(r.OpID); err != nil {
		return p, err
	}
	if r.pin, err = e.handBackPin(r.Session, r.HandBack); err != nil {
		return p, err
	}
	p.r = r
	if p.c, err = e.newCloser(op, r.Session, r.Hub); err != nil {
		return p, err
	}
	if p.hash, err = e.closeHash(p.c, r); err != nil {
		return p, err
	}
	p.worktree = e.checkWorktree(ctx, p.c, r, p.hash)
	return p, nil
}

// closeEpic is CloseEpicFor up to the agents' quiet departures, which it
// leaves to finish with no lock held.
func (e Env) closeEpic(ctx context.Context, p closePlan, settle *closeSettle) (CloseResult, error) {
	r, c, hash, worktree := p.r, p.c, p.hash, p.worktree
	res := CloseResult{SessionID: r.Session, OpID: r.OpID}
	// A recorded close is looked up before the link: the run that recorded
	// it may have removed the link before it died.
	if r.OpID != "" {
		if out, done, err := e.replayClose(ctx, c, r, hash, worktree, settle); done || err != nil {
			return out, err
		}
	}
	unlockEpic, err := e.Store.LockEpicLifecycle(ctx)
	if err != nil {
		return res, err
	}
	defer unlockEpic()
	unlock, err := e.Store.LockLifecycle(ctx)
	if err != nil {
		return res, err
	}
	defer unlock()
	if done, err := e.closedAlready(c, r, hash, &res, worktree, settle); done || err != nil {
		return res, err
	}
	epic, err := e.closeTarget(c, r.Session)
	if err != nil {
		return res, err
	}
	if err := e.refuseCoordinatedEpic(c.op, epic.SessionID); err != nil {
		return res, err
	}
	if err := e.refuseStaleHandBack(epic.SessionID, r.pin); err != nil {
		return res, err
	}
	on, err := e.rexOf(epic.Server)
	if err != nil {
		return res, err
	}
	if !r.Force {
		if busy, err := e.unsettled(ctx, on, epic); err != nil {
			return res, err
		} else if len(busy) > 0 {
			return res, fault.New(fault.Busy, "not every agent of the Epic is at rest (%s)", strings.Join(busy, "; ")).
				WithCause(ErrRefused).With("reason", "not_at_rest").With("busy", busy).
				WithHint("wait for active agents to finish, or (once closing is authorized) add --force for stopped, wedged, or superseded Epics after checking epic diff (the worktree stays intact on epic list)").
				WithNext("corex epic close " + r.Session + " --asked \"<the user's words>\" --force")
		}
		_, fenced, err := e.Store.ClosingOf(epic.SessionID)
		if err != nil {
			return res, err
		}
		if err := worktree.heldWorkRefusal(epic.SessionID, fenced); err != nil {
			return res, err
		}
	}
	matchOp, err := e.creatingOpenForClose(ctx, on, epic)
	if err != nil {
		return res, err
	}
	if r.DryRun {
		res.DryRun, res.Parked, res.Changed = true, []core.Handle{}, true
		res.Would, err = e.previewClose(c, epic, worktree)
		return res, err
	}
	if matchOp != nil {
		if err := e.bindCreatingOpen(ctx, on, matchOp, epic.SessionID); err != nil {
			return res, err
		}
	}
	var rec *store.EpicOpRecord
	if r.OpID != "" {
		prev, found, err := e.Store.EpicOp(store.EpicOpClose, r.OpID)
		if err != nil {
			return res, err
		}
		if found {
			if !opHashMatches(prev, hash) {
				return res, errOpConflict(store.EpicOpClose, r.OpID)
			}
			rec = &prev // a run of the same close got here meanwhile
		} else {
			hubs, err := e.epicHubDirs(epic.SessionID)
			if err != nil {
				return res, err
			}
			now := e.Now().UTC()
			rec = &store.EpicOpRecord{Kind: store.EpicOpClose, OpID: r.OpID, RequestHash: hash, SessionID: epic.SessionID, Server: epic.Server, HubDirs: hubs,
				ExpectedSeq: r.pin.Seq, ExpectedDigest: r.pin.Digest,
				PersonalHandle: c.personalHandle(), PersonalSessionID: c.personalSession(), State: store.EpicClosing, CreatedAt: now, UpdatedAt: now}
			if err := e.Store.PutEpicOp(*rec); err != nil {
				return res, fmt.Errorf("record the close under --op-id %q: %w", r.OpID, err)
			}
		}
	}
	settle.key = epic
	pin := r.pin
	if rec != nil {
		pin = pinOf(*rec) // the same request's: the pin is part of its hash
	}
	return e.finishClose(ctx, on, epic, c, rec, pin)
}

// refuseStaleHandBack refuses to close an Epic on a hand-back other than
// the one pin names, when it names one, on a hand-back superseded by accepted
// post-hand-back operator rework (ReworkSeq >= published.Seq), and on a
// hand-back verified against a grant revision below the head: an amendment
// approved since changed what DONE WHEN means. An undeclared hand-back counts
// as r1, so it stands while the head is r1. An Epic with no grant still
// enforces pin and rework fences. --force passes none of it: the Hub verifies
// again, or the lead does.
//
// The hand-back judged is the one published (hand-back.json, what the Hub
// and the Operator read), and it must be the lifecycle's latest: one the
// lifecycle lists but that was never published (a run that died between
// the two) is refused until the lead records it again; for a pinned close
// whatever the grant, for an unpinned one when the Epic has a grant or rework.
// The pin is checked first, whatever else holds: a pin with no hand-back
// published is a mismatch. Once a close has fenced the grant (closing.json)
// the head no longer moves and no hand-back replaces the one that close
// checked, so a retry under the same pin finishes it.
func (e Env) refuseStaleHandBack(session string, pin HandBackPin) error {
	if err := e.refusePublishedMismatch(session, pin); err != nil {
		return err
	}
	if _, fenced, err := e.Store.ClosingOf(session); err != nil || fenced {
		return err
	}
	chain, hasChain, err := e.Store.GrantChain(session)
	if err != nil {
		return err
	}
	stored, hasStored, err := e.Store.HandBack(session)
	if err != nil {
		return err
	}
	published := numbered(stored)
	lc, hasLC, err := e.Store.EpicLifecycle(session)
	if err != nil {
		return err
	}
	latest, hasLatest := lc.LatestHandBack()
	hasLatest = hasLC && hasLatest
	reworkSeq := lc.ActiveReworkSeq()
	if hasLatest && (hasChain || pin.set() || reworkSeq > 0) && (!hasStored || latest.Seq != published.Seq || latest.Digest != published.Digest) {
		f := refusal(fault.Conflict, "hand_back_unpublished", "the Epic's lifecycle lists hand-back %d, which was never published: the lead records it again (epic handback, the same report and op id) before the Epic closes", latest.Seq).
			With("hand_back_seq", latest.Seq)
		if hasChain {
			f = f.With("head_revision", chain.Head().Revision)
		}
		return f
	}
	if hasLC && hasStored && reworkSeq >= published.Seq {
		return refusal(fault.Conflict, "hand_back_reworked", "the Epic's hand-back %d was superseded by accepted rework: the lead must hand back again (epic handback @<file>) before the Epic closes", published.Seq).
			With("hand_back_seq", published.Seq).With("rework_seq", reworkSeq).
			WithNext("corex epic show " + session)
	}
	if !hasChain || !hasStored {
		return nil
	}
	head := chain.Head().Revision
	seq, rev := published.Seq, stored.DeclaredRevision()
	if rev >= head {
		return nil // every hand-back counts as r1 at least
	}
	return refusal(fault.Conflict, "stale_hand_back", "the Epic's hand-back %d was verified against grant r%d, and the grant's head is r%d: the lead verifies DONE WHEN under r%d and hands back again (epic handback @<file> --grant-revision %d)", seq, rev, head, head, head).
		With("head_revision", head).With("hand_back_revision", rev).With("hand_back_seq", seq)
}

func (c closer) personalHandle() core.Handle {
	if c.personal() {
		return c.op.Agent.Handle
	}
	return ""
}

func (c closer) personalSession() string {
	if c.personal() {
		return c.op.Agent.SessionID
	}
	return ""
}

// owns reports whether lc, a closed Epic's tombstone, is one c may answer:
// for a personal agent one of its Hub or its session; for any other
// Operator any, of the --hub Hub when one is named.
func (c closer) owns(lc store.EpicLifecycle) bool {
	if !c.personal() {
		return c.hubDir == "" || lc.Hub.Dir() == c.hubDir
	}
	return lc.Hub != "" && lc.Hub == c.me.Hub || lc.PersonalSessionID != "" && lc.PersonalSessionID == c.op.Agent.SessionID && lc.Server == c.op.Agent.Server
}

// closeTarget is the Epic session c closes: for a personal agent one linked
// to it (linkTo); for any other Operator one the records know, never a
// Hub's session, and of the --hub Hub when one is named.
func (e Env) closeTarget(c closer, session string) (core.SessionKey, error) {
	if c.personal() {
		l, err := e.linkTo(*c.op.Agent, c.me, session)
		if err != nil {
			return core.SessionKey{}, err
		}
		if err := e.authorizeEpic(c.op, CapEpicClose, session); err != nil {
			return core.SessionKey{}, err
		}
		return l.Epic, nil
	}
	p, hasPolicy, err := e.Store.SessionPolicy(session)
	if err != nil {
		return core.SessionKey{}, err
	}
	if hasPolicy && p.Hub() {
		return core.SessionKey{}, refusal(fault.PermissionDenied, "refused", "%s is a Hub's Rex session, not an Epic's", session)
	}
	links, err := e.linksToEpic(session)
	if err != nil {
		return core.SessionKey{}, err
	}
	lc, hasLC, err := e.Store.EpicLifecycle(session)
	if err != nil {
		return core.SessionKey{}, err
	}
	if c.hubDir != "" && !hubAuthorizes(lc, hasLC, links, c.hubDir) {
		return core.SessionKey{}, notOfHub(session, c.hubDir)
	}
	switch {
	case len(links) > 0:
		return links[0].Epic, nil
	case hasLC:
		return core.SessionKey{Server: lc.Server, SessionID: session}, nil
	case hasPolicy && p.Epic():
		return core.SessionKey{Server: p.Server, SessionID: session}, nil
	}
	return core.SessionKey{}, fault.New(fault.NotFound, "%s is no Epic corex knows: it has no lifecycle, link, or policy", session).With("kind", "session")
}

// hubAuthorizes reports whether an Epic, by its lifecycle (when hasLC) and
// its links, is of the Hub directory dir: what --hub admits a close by.
func hubAuthorizes(lc store.EpicLifecycle, hasLC bool, links []core.Link, dir string) bool {
	return hasLC && lc.Hub.Dir() == dir || slices.ContainsFunc(links, func(l core.Link) bool { return l.Hub.Dir() == dir })
}

// epicHubDirs are the Hub directories the Epic session is of now, by its
// lifecycle and its links (hubAuthorizes), each once.
func (e Env) epicHubDirs(session string) ([]string, error) {
	lc, hasLC, err := e.Store.EpicLifecycle(session)
	if err != nil {
		return nil, err
	}
	links, err := e.linksToEpic(session)
	if err != nil {
		return nil, err
	}
	var dirs []string
	if hasLC && lc.Hub != "" {
		dirs = append(dirs, lc.Hub.Dir())
	}
	for _, l := range links {
		if l.Hub != "" && !slices.Contains(dirs, l.Hub.Dir()) {
			dirs = append(dirs, l.Hub.Dir())
		}
	}
	return dirs, nil
}

func notOfHub(session, dir string) error {
	return refusal(fault.PermissionDenied, "refused", "%s is not an Epic of the Hub %s (`corex epic list --hub %s` lists them)", session, dir, dir)
}

// linksToEpic is every recorded link to the Epic session.
func (e Env) linksToEpic(session string) ([]core.Link, error) {
	all, err := e.Store.Links()
	if err != nil {
		return nil, err
	}
	var out []core.Link
	for _, l := range all {
		if l.Epic.SessionID == session {
			out = append(out, l)
		}
	}
	return out, nil
}

// closedAlready answers a close of an Epic whose lifecycle is closed (its
// tombstone) for a caller of the Hub (or the session) that it was linked to:
// changed false, nothing killed again; with an op id not seen yet it is
// recorded closed, so its replay answers the same. done is false when the
// Epic is not closed, or the tombstone names another Hub. The caller holds
// LockEpicLifecycle and then LockLifecycle.
func (e Env) closedAlready(c closer, r CloseRequest, hash string, res *CloseResult, worktree slotCheck, settle *closeSettle) (bool, error) {
	lc, ok, err := e.Store.EpicLifecycle(r.Session)
	if err != nil || !ok || lc.State != store.EpicClosed {
		return false, err
	}
	if !c.owns(lc) {
		return false, nil
	}
	// A pinned request is answered only on the hand-back it names: the
	// closed Epic's published one, which its close checked and its replay
	// checks again.
	if err := e.refusePublishedMismatch(r.Session, r.pin); err != nil {
		return true, err
	}
	res.LifecycleState, res.Parked = lc.State, []core.Handle{}
	// The close is this caller's to settle only once its op id, if any,
	// is its own.
	authorized := func() { settle.key = core.SessionKey{Server: lc.Server, SessionID: r.Session} }
	if r.DryRun || r.OpID == "" {
		res.DryRun = r.DryRun
		if !r.DryRun {
			authorized()
			return true, nil
		}
		res.Would = previewSettle(worktree)
		return true, nil
	}
	prev, found, err := e.Store.EpicOp(store.EpicOpClose, r.OpID)
	if err != nil {
		return true, err
	}
	if found {
		if !opHashMatches(prev, hash) {
			return true, errOpConflict(store.EpicOpClose, r.OpID)
		}
		authorized()
		return true, nil
	}
	now := e.Now().UTC()
	if err := e.Store.PutEpicOp(store.EpicOpRecord{Kind: store.EpicOpClose, OpID: r.OpID, RequestHash: hash, SessionID: r.Session, Server: lc.Server,
		ExpectedSeq: r.pin.Seq, ExpectedDigest: r.pin.Digest, PersonalHandle: c.personalHandle(), PersonalSessionID: c.personalSession(), State: store.EpicClosed, CreatedAt: now, UpdatedAt: now}); err != nil {
		return true, err
	}
	authorized()
	return true, nil
}

// replayClose finishes the close recorded under opID, when there is one: done
// is false when there is none, and the close goes on as a new one. The op id
// of another request (another Hub, another session, another --force) is
// refused.
func (e Env) replayClose(ctx context.Context, c closer, r CloseRequest, hash string, worktree slotCheck, settle *closeSettle) (res CloseResult, done bool, err error) {
	opID := r.OpID
	unlockEpic, err := e.Store.LockEpicLifecycle(ctx)
	if err != nil {
		return res, true, err
	}
	defer unlockEpic()
	op, found, err := e.Store.EpicOp(store.EpicOpClose, opID)
	if err != nil || !found {
		return res, err != nil, err
	}
	if !opHashMatches(op, hash) {
		return CloseResult{OpID: opID}, true, errOpConflict(store.EpicOpClose, opID)
	}
	addHub, err := e.replayHub(c, op)
	if err != nil {
		return CloseResult{OpID: opID}, true, err
	}
	// The hand-back the close was pinned to (its record's) is checked again
	// before anything of the op is written: a run that died before its
	// fence left the lock free, and the lead may have handed back since.
	if err := e.refusePublishedMismatch(op.SessionID, pinOf(op)); err != nil {
		return CloseResult{OpID: opID}, true, err
	}
	epic := core.SessionKey{Server: op.Server, SessionID: op.SessionID}
	// admitted is called once nothing refuses the replay, before it changes
	// anything else: the op is this caller's own close request, so what it
	// closed is settled, and the Hub that admitted it is kept.
	admitted := func() error {
		settle.key = epic
		if !addHub {
			return nil
		}
		op.HubDirs = append(op.HubDirs, c.hubDir)
		if err := e.Store.PutEpicOp(op); err != nil {
			return fmt.Errorf("record the close under --op-id %q: %w", opID, err)
		}
		return nil
	}
	if r.DryRun {
		// What the retry would do, and nothing of it: the record is not
		// advanced, the session not killed. Another close may have closed the
		// Epic since: its tombstone answers, as it does the retry. A close not
		// yet seen through checks the hand-back as finishClose will.
		lc, ok, err := e.Store.EpicLifecycle(op.SessionID)
		if err != nil {
			return CloseResult{OpID: opID}, true, err
		}
		closed := op.State == store.EpicClosed || ok && lc.State == store.EpicClosed
		if !closed {
			if err := e.refuseStaleHandBack(op.SessionID, pinOf(op)); err != nil {
				return CloseResult{OpID: opID}, true, err
			}
		}
		res = CloseResult{SessionID: op.SessionID, OpID: opID, Parked: []core.Handle{}, Replayed: true, DryRun: true, Changed: !closed}
		if closed {
			res.LifecycleState, res.Unlinked = store.EpicClosed, op.State == store.EpicClosed
			res.Would = previewSettle(worktree)
			return res, true, nil
		}
		// A close not seen through: the retry finishes it (finishClose),
		// unless its worktree refuses it.
		if !r.Force {
			if err := worktree.heldWorkRefusal(op.SessionID, true); err != nil {
				return CloseResult{OpID: opID}, true, err
			}
		}
		res.Would, err = e.previewClose(c, epic, worktree)
		return res, true, err
	}
	if op.State == store.EpicClosed {
		if err := admitted(); err != nil {
			return CloseResult{OpID: opID}, true, err
		}
		// Seen through already: the tombstone answers, and nothing is
		// killed, parked, or unlinked again. Its projection is committed
		// from the tombstone when the record does not hold it (a close that
		// died after its op was marked complete leaves it to here or to the
		// Hub's sweep).
		if err := e.projectLifecycle(ctx, op.SessionID, e.Now().UTC()); err != nil {
			return CloseResult{OpID: opID}, true, fmt.Errorf("record the close of %s in its state: %w", op.SessionID, err)
		}
		return CloseResult{SessionID: op.SessionID, OpID: opID, Parked: []core.Handle{}, Unlinked: true, LifecycleState: store.EpicClosed, Replayed: true}, true, nil
	}
	unlock, err := e.Store.LockLifecycle(ctx)
	if err != nil {
		return res, true, err
	}
	defer unlock()
	// Another close (another op id, or a tab of the Hub with none) may have
	// closed the Epic since this one failed: its tombstone answers, so this
	// op is reconciled to closed and nothing is killed, parked, or unlinked
	// again.
	if lc, ok, err := e.Store.EpicLifecycle(op.SessionID); err != nil {
		return res, true, err
	} else if ok && lc.State == store.EpicClosed {
		if err := admitted(); err != nil {
			return CloseResult{OpID: opID}, true, err
		}
		if len(op.ClosedLinks) > 0 {
			merged := mergeLinks(lc.ClosedLinks, op.ClosedLinks...)
			if !slices.EqualFunc(merged, lc.ClosedLinks, core.Link.Equal) {
				lc.ClosedLinks = merged
				if err := e.Store.PutEpicLifecycle(lc); err != nil {
					return res, true, fmt.Errorf("record the Epic's closed grants: %w", err)
				}
			}
		}
		// The tombstone answers the retry, and the projection's removal is
		// committed from it: a close whose projection failed after the
		// lifecycle was written is made good here, before the op replays as
		// complete.
		if err := e.projectLifecycle(ctx, op.SessionID, e.Now().UTC()); err != nil {
			return res, true, fmt.Errorf("record the close of %s in its state: %w", op.SessionID, err)
		}
		if op.Advance(store.EpicClosed, e.Now().UTC()) {
			if err := e.Store.PutEpicOp(op); err != nil {
				return res, true, fmt.Errorf("record the close under --op-id %q: %w", opID, err)
			}
		}
		return CloseResult{SessionID: op.SessionID, OpID: opID, Parked: []core.Handle{}, LifecycleState: store.EpicClosed, Replayed: true}, true, nil
	}
	if !r.Force {
		if err := worktree.heldWorkRefusal(op.SessionID, true); err != nil {
			return CloseResult{OpID: opID}, true, err
		}
	}
	if err := admitted(); err != nil {
		return CloseResult{OpID: opID}, true, err
	}
	on, err := e.rexOf(op.Server)
	if err != nil {
		return res, true, err
	}
	res, err = e.finishClose(ctx, on, epic, c, &op, pinOf(op))
	res.Replayed = true
	return res, true, err
}

// replayHub holds a replay of op to --hub too: a Hub the Epic was of when
// its close was recorded (HubDirs, which outlive the unlink), else one it is
// of now by its lifecycle or links (hubAuthorizes), which is to be added to
// them (add) before anything can unlink it.
func (e Env) replayHub(c closer, op store.EpicOpRecord) (add bool, err error) {
	if c.hubDir == "" || c.personal() || slices.Contains(op.HubDirs, c.hubDir) {
		return false, nil
	}
	hubs, err := e.epicHubDirs(op.SessionID)
	if err != nil {
		return false, err
	}
	if !slices.Contains(hubs, c.hubDir) {
		return false, notOfHub(op.SessionID, c.hubDir)
	}
	return true, nil
}

// linkTo is a link that grants caller (me, its gateway endpoint) the Epic
// session, refused when there is none.
func (e Env) linkTo(caller agent, me core.Endpoint, session string) (core.Link, error) {
	links, err := e.linkedEpics(me)
	if err != nil {
		return core.Link{}, err
	}
	for _, l := range links {
		if l.Epic.SessionID == session {
			return l, nil
		}
	}
	return core.Link{}, refusal(fault.PermissionDenied, "refused", "%s is not an Epic linked to %s or its Hub (`corex epic list` lists them); a session you did not open is the user's to close", session, caller.Handle)
}

// unsettled names each live agent of epic whose role a close waits for
// (RoleCaps Unrest) that is not at rest (unrest).
func (e Env) unsettled(ctx context.Context, on Terminal, epic core.SessionKey) ([]string, error) {
	recs, err := e.agents()
	if err != nil {
		return nil, err
	}
	var busy []string
	for _, rec := range recs {
		if !rec.Live() || rec.Server != epic.Server || rec.SessionID != epic.SessionID || !core.RoleCaps(rec.Role).Unrest {
			continue
		}
		why, err := e.closeUnrest(ctx, on, rec)
		if err != nil {
			return nil, err
		}
		if why != "" {
			busy = append(busy, why)
		}
	}
	return busy, nil
}

// closeUnrest is unrest for `epic close`: it runs the same activity check as
// unrest, then applies the Epic-close unread-mail policy (closeUnreadUnrest)
// without relaxing `agent retire` or `consult close`.
func (e Env) closeUnrest(ctx context.Context, on Terminal, rec agent) (string, error) {
	return e.unrestInWith(ctx, on, &rec, rec.BlockID, string(rec.Handle), e.closeUnreadUnrest)
}

// unrest says, "<handle>: <why>", how rec's agent is not at rest: working,
// waiting on a dialog, with unread mail, or reporting no state, which cannot
// be told from working. It is "" at rest, and when its block is gone, which
// leaves nothing in the way.
func (e Env) unrest(ctx context.Context, on Terminal, rec agent) (string, error) {
	return e.unrestIn(ctx, on, &rec, rec.BlockID, string(rec.Handle))
}

// unrestIn is unrest for the program in block, named name, and, when rec
// is the agent adopted there, its unread mail; rec nil for a program that
// has no AMQ identity yet.
func (e Env) unrestIn(ctx context.Context, on Terminal, rec *agent, block, name string) (string, error) {
	return e.unrestInWith(ctx, on, rec, block, name, e.unreadUnrest)
}

func (e Env) unrestInWith(ctx context.Context, on Terminal, rec *agent, block, name string, unreadCheck func(*agent, string) (string, error)) (string, error) {
	snap, err := e.assessActivity(ctx, activityRequest{Terminal: on, Agent: rec, Block: block, Policy: LazyScreen})
	if err != nil {
		if errors.Is(err, rex.ErrNotFound) {
			return "", nil
		}
		return fmt.Sprintf("%s: state unknown (%v)", name, err), nil
	}
	switch a := snap.Activity.(type) {
	case core.AtPrompt:
		if a.Box == detect.BoxDraft {
			return fmt.Sprintf("%s: draft in input box", name), nil
		}
		// At its prompt, yet a close would kill what its last turn left
		// running.
		if why := snap.runsOn(); why != "" {
			return fmt.Sprintf("%s: %s", name, why), nil
		}
		// When TurnIdle overrides a non-at-rest external status (such as
		// frozen OSC working), require a successful empty-box check before
		// allowing shutdown so a draft or hidden dialog cannot be discarded.
		if a.Source == core.SignalTurnLedger && !snap.External.State.AtRest() && (!snap.Verdict.Screen || a.Box != detect.BoxEmpty) {
			return fmt.Sprintf("%s: cannot verify empty input box", name), nil
		}
		// At rest; check unread mail below.
	case core.InTurn:
		return fmt.Sprintf("%s: working", name), nil
	case core.AwaitingUser:
		return fmt.Sprintf("%s: blocked", name), nil
	case core.Unknown:
		if a.Why == "no_signal" {
			return fmt.Sprintf("%s: reports no state", name), nil
		}
		if a.Unrecognized != "" {
			return fmt.Sprintf("%s: %s", name, a.Unrecognized), nil
		}
		return fmt.Sprintf("%s: %s", name, a.Why), nil
	default:
		return fmt.Sprintf("%s: reports no state", name), nil
	}
	return unreadCheck(rec, name)
}

// closeUnreadUnrest is unreadUnrest scoped exclusively to `epic close`.
// In a stopped Epic (`stopped.json`), doorbells are durably deferred
// (CodeEpicStopped) and hooks suppress mail (admitMail), so unread mail is
// frozen and cannot wake an idle agent. For an idle agent whose current turn
// ended in TurnError (`te.By == turnKey(rec)`, cleared as soon as a healthy
// turn starts or completes), `epic close` applies a scoped close-policy
// override so a wedged/turn-errored Epic is not trapped in not_at_rest;
// TurnError is a last-turn-failed mark rather than an inject delivery gate, so
// unread mail in that inbox is ignored by the Epic-close check and left
// undrained (AMQ mailbox cleanup retains mail-bearing handles as mail_present).
// Corrupt stop or turn-error state fails closed.
func (e Env) closeUnreadUnrest(rec *agent, name string) (string, error) {
	why, err := e.unreadUnrest(rec, name)
	if err != nil || why == "" || rec == nil {
		return why, err
	}
	if stopped, err := e.stopped(*rec); err != nil {
		return "", err
	} else if stopped {
		return "", nil
	}
	if te, ok, err := e.Store.TurnError(rec.Handle); err != nil {
		return "", err
	} else if ok && te.By == turnKey(*rec) {
		return "", nil
	}
	return why, nil
}

// unreadUnrest says, "<handle>: <n> unread message(s)", that rec has unread
// mail that would wake it, and is "" for none (or no rec). Non-urgent
// passive mail (a closing status, a done reply) never wakes an idle agent
// (wakes), so it leaves the agent at rest: it stays unread for a resume.
// A message whose header cannot be read counts as waking.
func (e Env) unreadUnrest(rec *agent, name string) (string, error) {
	if rec == nil {
		return "", nil
	}
	root, h := e.Paths.Root(), string(rec.Handle)
	ids, err := amq.Unread(root, h)
	if err != nil {
		return "", err
	}
	waking := 0
	for _, id := range ids {
		hdr, err := amq.ReadHeader(root, h, amq.BoxUnread, id)
		if errors.Is(err, fs.ErrNotExist) {
			continue // drained meanwhile
		}
		if err != nil || wakes(hdr.Passive(), hdr.Priority) {
			waking++
		}
	}
	if waking > 0 {
		return fmt.Sprintf("%s: %d unread message(s)", name, waking), nil
	}
	return "", nil
}

// parkClosed parks each live agent recorded in epic, the caller holding the
// lifecycle lock, as departed for epic_closed. Unlike a departure (park) it
// tells nobody: everyone it would tell was in the session that was just
// killed.
func (e Env) parkClosed(epic core.SessionKey) ([]core.Handle, error) {
	recs, err := e.agents()
	if err != nil {
		return nil, err
	}
	var parked []core.Handle
	var errs []error
	for _, rec := range recs {
		if !closesWith(rec, epic) {
			continue
		}
		if _, err := e.departQuietly(rec, store.DepartEpicClosed); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", rec.Handle, err))
			continue
		}
		parked = append(parked, rec.Handle)
	}
	return parked, errors.Join(errs...)
}

// closesWith reports whether rec is a live agent of epic: one its close
// parks.
func closesWith(rec agent, epic core.SessionKey) bool {
	return rec.Live() && rec.Server == epic.Server && rec.SessionID == epic.SessionID
}

// previewClose is what closing epic for c would change now (ClosePreview),
// the caller holding the lifecycle locks: the agents parkClosed would park,
// the links closeLinksFor would remove, and the open slot closeSlot would
// release, as worktree found it.
func (e Env) previewClose(c closer, epic core.SessionKey, worktree slotCheck) (*ClosePreview, error) {
	p := previewSettle(worktree)
	recs, err := e.agents()
	if err != nil {
		return nil, err
	}
	for _, rec := range recs {
		if closesWith(rec, epic) {
			p.Park = append(p.Park, rec.Handle)
		}
	}
	links, err := e.closeLinksFor(c, epic)
	if err != nil {
		return nil, err
	}
	p.Unlink = append(p.Unlink, showLinks(mergeLinks(nil, links...))...)
	return p, nil
}

// previewSettle is what a close that finds the Epic closed already would
// still do: release its worktree slot, when one is open (closeSlot).
func previewSettle(worktree slotCheck) *ClosePreview {
	return &ClosePreview{Park: []core.Handle{}, Unlink: []ShownLink{}, Slot: worktree.slot, SlotRelease: worktree.release}
}

// departQuietly releases rec's lease as departed for reason, the caller
// holding the lifecycle lock, as unfinished: the caller, once it has released
// the lock, finishes it quietly (finishQuietly), retiring the waker and
// clearing the window notes, and telling nobody (quietDeparture). Waiting
// here for the handle's lock or for amq would make every hook on the host
// wait behind a waker. A departure left unfinished is finished by collection.
func (e Env) departQuietly(rec agent, reason string) (agent, error) {
	return e.releaseLease(rec, store.Departure{Reason: reason, At: e.Now().UTC(), Unfinished: true})
}

// finishQuietly finishes, with no lock held, each departure of recs (as
// they were read) that is a quiet one still unfinished (departQuietly). The
// departures stand whatever happens here: one it cannot finish (its waker
// would not retire) stays unfinished, collection finishes it, and the error
// says so. finishDeparture acts only on the departure each record read.
func (e Env) finishQuietly(ctx context.Context, recs []agent) error {
	var errs []error
	for _, rec := range recs {
		p := rec.departure()
		if p == nil || !p.Unfinished || !quietDeparture(p.DepartReason) {
			continue
		}
		if err := e.finishDeparture(ctx, rec); err != nil {
			errs = append(errs, fmt.Errorf("%s departed, but finishing its departure failed (collection finishes it): %w", rec.Handle, err))
		}
	}
	return errors.Join(errs...)
}
