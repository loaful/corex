package app

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

const (
	// stopThrashThreshold is how many forced Stops in one prompt generation
	// (excluding any forced Stop following corex's own block) trigger one
	// advisory stop_thrash attention row in the Epic's Hub inbox.
	stopThrashThreshold = 3
	// maxPendingThrash bounds unflushed stop_thrash records retained on
	// TurnRecord across transient Hub-inbox write failures.
	maxPendingThrash = 8
)

type stopGateCandidate struct {
	Seq      int
	Digest   string
	GrantRev int
}

func (e Env) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

func hookSessionID(rec agent, in HookInput) string {
	if in.SessionID != "" {
		return in.SessionID
	}
	return rec.Session()
}

// sameTurnLease reports whether prev's PromptState belongs to rec's current live
// lease (incarnation, epoch, and acquisition timestamp).
func sameTurnLease(prev store.TurnRecord, rec agent) bool {
	return rec.lease != nil &&
		prev.Prompt != nil &&
		prev.Incarnation.Same(rec.lease.Incarnation) &&
		prev.Prompt.LeaseEpoch == rec.lease.Epoch &&
		prev.Prompt.LeaseAcquiredAt.Equal(rec.lease.AcquiredAt)
}

// nextPromptState advances or preserves rec's per-prompt generation state on
// TurnRecord. It resets on a new prompt (isNewPrompt or a distinct non-empty
// prompt_id), a lease replacement, or a harness session change, while staying
// intact across tool calls (which advance TurnRecord.Seq after Stop).
func nextPromptState(prev store.TurnRecord, ok bool, rec agent, sid, promptID string, isNewPrompt bool) store.PromptState {
	fresh := func(gen uint64) store.PromptState {
		return store.PromptState{
			LeaseEpoch:      rec.lease.Epoch,
			LeaseAcquiredAt: rec.lease.AcquiredAt.UTC(),
			Gen:             gen,
			PromptID:        promptID,
		}
	}
	if !ok || !sameTurnLease(prev, rec) || prev.SessionID != sid {
		return fresh(1)
	}
	p := *prev.Prompt
	gen := max(p.Gen, 1)
	if isNewPrompt {
		return fresh(gen + 1)
	}
	if promptID != "" && p.PromptID != "" && promptID != p.PromptID {
		return fresh(gen + 1)
	}
	p.Gen = gen
	if promptID != "" && p.PromptID == "" {
		p.PromptID = promptID
	}
	return p
}

// handBackMatchesGrantHead verifies that h declares the session's current head
// grant revision and SHA (an undeclared hand-back counts as r1) on an intact
// grant chain.
func (e Env) handBackMatchesGrantHead(session string, h store.HandBack) (int, bool) {
	chain, hasGrant, err := e.Store.GrantChain(session)
	if err != nil || !hasGrant || !chain.OK || len(chain.Links) == 0 {
		return 0, false
	}
	head := chain.Head()
	if !head.OK {
		return 0, false
	}
	if h.DeclaredRevision() != head.Revision {
		return 0, false
	}
	if h.GrantRevision > 0 && h.GrantSHA256 != head.SHA256 {
		return 0, false
	}
	return head.Revision, true
}

// handBackPublished reports whether h is the verified, latest published
// hand-back of session: stored report matches latest listed seq and digest,
// declares the head grant revision and SHA, and on a linked Epic has its
// handback Hub inbox row in kept. Called under LockEpicLifecycle before
// stamping the prompt ledger.
func (e Env) handBackPublished(session string, h store.HandBack, kept *store.HubInboxEntry) bool {
	stored, hasStored, err := e.Store.HandBack(session)
	if err != nil || !hasStored {
		return false
	}
	nh := numbered(stored)
	if nh.Seq != h.Seq || nh.Digest != h.Digest {
		return false
	}
	lc, hasLC, err := e.Store.EpicLifecycle(session)
	if err != nil || !hasLC {
		return false
	}
	latest, hasLatest := lc.LatestHandBack()
	if !hasLatest || latest.Seq != nh.Seq || latest.Digest != nh.Digest {
		return false
	}
	if _, ok := e.handBackMatchesGrantHead(session, nh); !ok {
		return false
	}
	hub, err := e.epicHub(session)
	if err != nil {
		return false
	}
	if hub != "" {
		if kept == nil || kept.Epic != session || kept.Kind != store.InboxHandBack || kept.HandBackSeq != nh.Seq || kept.Digest != nh.Digest {
			return false
		}
	}
	return true
}

// stampHandBack stamps a verified published hand-back onto rec's active prompt
// generation on TurnRecord. Called off LockEpicLifecycle so lock ordering
// stays acyclic. A same-byte replay preserves HandBack.At, so this stamp
// proves the hand-back was published in the current prompt generation.
func (e Env) stampHandBack(ctx context.Context, rec agent, h store.HandBack) {
	if rec.Kind != core.Claude || rec.lease == nil {
		return
	}
	nh := numbered(h)
	inc := rec.lease.Incarnation
	now := e.now()
	err := e.writeOccupied(ctx, rec, func() error {
		return e.Store.UpdateTurn(ctx, rec.Handle, func(prev store.TurnRecord, ok bool) (store.TurnRecord, bool) {
			if ok && sameTurnLease(prev, rec) && prev.Prompt.Gen > 0 {
				p := *prev.Prompt
				p.HandBackSeq = nh.Seq
				p.HandBackDigest = nh.Digest
				p.HandBackGen = p.Gen
				prev.Prompt = &p
				return prev, true
			}
			// If UserPromptSubmit raced SessionStart during first adoption and
			// never created TurnRecord before the lead's first tool ran
			// `epic handback`, initialize the live lease's prompt generation
			// here so PostToolUse/Stop bind prompt_id onto it without losing
			// the stamp.
			seq := uint64(0)
			if ok {
				seq = prev.Seq
			}
			phase := core.TurnWorking
			at := now.UTC()
			sid := rec.Session()
			if ok && prev.Incarnation.Same(inc) {
				phase = prev.Phase
				at = prev.At
				if prev.SessionID != "" {
					sid = prev.SessionID
				}
			} else {
				seq++
			}
			var pending []store.PendingThrash
			if ok && len(prev.PendingThrash) > 0 {
				pending = slices.Clone(prev.PendingThrash)
			}
			return store.TurnRecord{
				Seq:         seq,
				Phase:       phase,
				At:          at,
				Incarnation: inc,
				SessionID:   sid,
				Prompt: &store.PromptState{
					LeaseEpoch:      rec.lease.Epoch,
					LeaseAcquiredAt: rec.lease.AcquiredAt.UTC(),
					Gen:             1,
					HandBackSeq:     nh.Seq,
					HandBackDigest:  nh.Digest,
					HandBackGen:     1,
				},
				PendingThrash: pending,
			}, true
		})
	})
	if err != nil {
		fmt.Fprintf(Diagnostics, "stamp hand-back on turn ledger of %s: %v\n", rec.Handle, err)
	}
}

// handBackGateCandidate checks the store-only predicates of the Claude Stop
// gate (rules 3 and 4): stored hand-back matches latest listed seq and digest,
// declares the head grant revision and SHA, has its handback Hub inbox row on
// a linked Epic, and no operator row or approved amendment for this Epic
// follows it in inbox.jsonl's seq order.
func (e Env) handBackGateCandidate(session string) (stopGateCandidate, bool) {
	stored, hasStored, err := e.Store.HandBack(session)
	if err != nil || !hasStored {
		return stopGateCandidate{}, false
	}
	nh := numbered(stored)
	lc, hasLC, err := e.Store.EpicLifecycle(session)
	if err != nil || !hasLC {
		return stopGateCandidate{}, false
	}
	latest, hasLatest := lc.LatestHandBack()
	if !hasLatest || latest.Seq != nh.Seq || latest.Digest != nh.Digest {
		return stopGateCandidate{}, false
	}
	headRev, ok := e.handBackMatchesGrantHead(session, nh)
	if !ok {
		return stopGateCandidate{}, false
	}
	hub, err := e.epicHub(session)
	if err != nil {
		return stopGateCandidate{}, false
	}
	if hub != "" {
		entries, _, err := e.Store.QueryHubInbox(hub.Dir(), store.HubInboxQuery{Epic: session})
		if err != nil {
			return stopGateCandidate{}, false
		}
		var hbSeq int64
		for _, x := range entries {
			if x.Epic == session && x.Kind == store.InboxHandBack && x.HandBackSeq == nh.Seq && x.Digest == nh.Digest {
				hbSeq = x.Seq
				break
			}
		}
		if hbSeq == 0 {
			return stopGateCandidate{}, false
		}
		for _, y := range entries {
			if y.Seq <= hbSeq || y.Epic != session {
				continue
			}
			if y.Kind == store.InboxOperator || (y.Kind == store.InboxAmendment && y.AmendState == store.AmendApproved) {
				return stopGateCandidate{}, false
			}
		}
	}
	return stopGateCandidate{Seq: nh.Seq, Digest: nh.Digest, GrantRev: headRev}, true
}

// finishClaudeStop updates rec's turn ledger on a Claude Code Stop hook and,
// for a verified live Epic lead, evaluates the deterministic Stop gate (rules
// 1-5) and advisory Stop-thrash detector (rule 6). Any pending stop_thrash
// Hub-inbox writes run only after the turn-ledger locks (ledger -> turn) are
// released so LockEpicLifecycle never nests inside them.
func (e Env) finishClaudeStop(ctx context.Context, rec agent, in HookInput, r Reply, announceErr error, meta mailAnnounceMeta) Reply {
	if announceErr != nil {
		e.recordTurn(ctx, rec, core.TurnIdle, in, false)
		return r
	}
	isLead := meta.leased && rec.Live() && placed(rec)
	if isLead {
		lead, err := e.sessionLead(rec)
		if err != nil {
			fmt.Fprintf(Diagnostics, "stop gate lead check for %s: %v\n", rec.Handle, err)
			isLead = false
		} else {
			isLead = lead
		}
	}
	if !isLead {
		if r.Notice == "" {
			if pending := e.recordTurn(ctx, rec, core.TurnIdle, in, false); len(pending) > 0 {
				e.flushPendingThrash(ctx, rec, pending)
			}
		}
		return r
	}

	corexBlocked := r.Notice != ""
	var cand stopGateCandidate
	var hasCand bool
	if !corexBlocked && !meta.hasEligibleUnread && in.StopHookActive {
		cand, hasCand = e.handBackGateCandidate(rec.SessionID)
	}

	inc := rec.lease.Incarnation
	sid := hookSessionID(rec, in)
	now := e.now()
	var stopReason string
	var pending []store.PendingThrash

	next := func(prev store.TurnRecord, ok bool) (store.TurnRecord, bool) {
		p := nextPromptState(prev, ok, rec, sid, in.PromptID, false)
		var outPending []store.PendingThrash
		if ok && len(prev.PendingThrash) > 0 {
			outPending = slices.Clone(prev.PendingThrash)
		}

		wasCorexBlock := p.LastStopBlockedByCorex
		isForced := in.StopHookActive && !wasCorexBlock

		seq := uint64(0)
		if ok {
			seq = prev.Seq
		}
		phase := core.TurnIdle
		at := now.UTC()

		if corexBlocked {
			// Record corex's own block without marking the turn idle, so the
			// next forced Stop knows it followed corex's reply (rule 5 & 6).
			if ok && prev.Incarnation.Same(inc) {
				phase = prev.Phase
				at = prev.At
			} else {
				seq++
				phase = core.TurnWorking
			}
			p.LastStopBlockedByCorex = true
			if isForced {
				p.ForcedStops++
				if p.ForcedStops >= stopThrashThreshold && !p.ThrashQueued {
					p.ThrashQueued = true
					outPending = appendPendingThrash(outPending, newPendingThrash(rec, sid, p))
				}
			}
		} else {
			p.LastStopBlockedByCorex = false
			gateMatched := !meta.hasEligibleUnread && hasCand &&
				isForced && p.UnblockedStopSeen &&
				p.HandBackGen == p.Gen && p.HandBackSeq == cand.Seq && p.HandBackDigest == cand.Digest
			p.UnblockedStopSeen = true
			if gateMatched {
				stopReason = fmt.Sprintf("corex: hand-back %d recorded at grant r%d; the run waits on the Hub", cand.Seq, cand.GrantRev)
				p.ForcedStops++
				if !p.GateHalted {
					// First intentional halt in this prompt never emits a
					// stop_thrash row (spec §5), even if earlier forced Stops
					// preceded the hand-back; a subsequent forced Stop after
					// GateHalted still reports (spec R1).
					p.GateHalted = true
				} else if p.ForcedStops >= stopThrashThreshold && !p.ThrashQueued {
					p.ThrashQueued = true
					outPending = appendPendingThrash(outPending, newPendingThrash(rec, sid, p))
				}
			} else if isForced {
				p.ForcedStops++
				if p.ForcedStops >= stopThrashThreshold && !p.ThrashQueued {
					p.ThrashQueued = true
					outPending = appendPendingThrash(outPending, newPendingThrash(rec, sid, p))
				}
			}
		}

		pending = slices.Clone(outPending)
		return store.TurnRecord{
			Seq:           seq,
			Phase:         phase,
			At:            at,
			Incarnation:   inc,
			SessionID:     sid,
			Prompt:        &p,
			PendingThrash: outPending,
		}, true
	}

	if err := e.writeOccupied(ctx, rec, func() error { return e.Store.UpdateTurn(ctx, rec.Handle, next) }); err != nil {
		fmt.Fprintf(Diagnostics, "write turn ledger of %s: %v\n", rec.Handle, err)
		return r
	}
	if len(pending) > 0 {
		e.flushPendingThrash(ctx, rec, pending)
	}
	if stopReason != "" {
		r.StopReason = stopReason
	}
	return r
}

func newPendingThrash(rec agent, sid string, p store.PromptState) store.PendingThrash {
	promptPart := "gen:" + strconv.FormatUint(p.Gen, 10)
	promptLabel := ""
	if p.PromptID != "" {
		promptPart = "pid:" + p.PromptID
		promptLabel = p.PromptID
	}
	key := fmt.Sprintf("lease:%d:%d:s:%d:%s:p:%d:%s",
		p.LeaseEpoch, p.LeaseAcquiredAt.UTC().UnixNano(), len(sid), sid, len(promptPart), promptPart)
	return store.PendingThrash{
		Key:           key,
		EpicSessionID: rec.SessionID,
		Role:          rec.Role,
		PromptLabel:   promptLabel,
		Count:         p.ForcedStops,
	}
}

func appendPendingThrash(list []store.PendingThrash, item store.PendingThrash) []store.PendingThrash {
	if slices.ContainsFunc(list, func(p store.PendingThrash) bool { return p.Key == item.Key }) {
		return list
	}
	if len(list) >= maxPendingThrash {
		list = list[len(list)-maxPendingThrash+1:]
	}
	return append(list, item)
}

func stopThrashBody(handle core.Handle, item store.PendingThrash) string {
	role := item.Role
	if role == "" {
		role = "lead"
	}
	prompt := ""
	if item.PromptLabel != "" {
		prompt = " (prompt " + strconv.Quote(oneLine(item.PromptLabel, 64)) + ")"
	}
	return fmt.Sprintf("%s (%s), the lead of Epic %s, reached %d forced Stops in one prompt%s: suspected repeated Stop loop (advisory; the thrash detector does not end the turn). `corex epic show %s --fields lifecycle,hand_back` shows its current state.",
		handle, role, item.EpicSessionID, item.Count, prompt, item.EpicSessionID)
}

// flushPendingThrash persists each pending stop_thrash occurrence in its
// Epic's Hub inbox under LockEpicLifecycle (with EpicClosed and ClosingOf
// checks), rings the Hub off-lock, and clears settled occurrences from rec's
// TurnRecord. Callers hold no locks.
func (e Env) flushPendingThrash(ctx context.Context, rec agent, pending []store.PendingThrash) {
	var settled []string
	for _, item := range pending {
		kept, ok, err := e.keepStopThrash(ctx, rec.Handle, item)
		if err != nil {
			fmt.Fprintf(Diagnostics, "keep stop_thrash for %s (%s): %v\n", rec.Handle, item.EpicSessionID, err)
			continue
		}
		if ok {
			settled = append(settled, item.Key)
		}
		if kept != nil && e.AMQ != nil && e.Rex != nil {
			e.ringHub(ctx, *kept)
		}
	}
	if len(settled) == 0 {
		return
	}
	if err := e.writeOccupied(ctx, rec, func() error {
		return e.Store.UpdateTurn(ctx, rec.Handle, func(prev store.TurnRecord, ok bool) (store.TurnRecord, bool) {
			if !ok || len(prev.PendingThrash) == 0 {
				return store.TurnRecord{}, false
			}
			filtered := make([]store.PendingThrash, 0, len(prev.PendingThrash))
			changed := false
			for _, p := range prev.PendingThrash {
				if slices.Contains(settled, p.Key) {
					changed = true
					continue
				}
				filtered = append(filtered, p)
			}
			if !changed {
				return store.TurnRecord{}, false
			}
			prev.PendingThrash = filtered
			return prev, true
		})
	}); err != nil {
		fmt.Fprintf(Diagnostics, "clear flushed stop_thrash on turn ledger of %s: %v\n", rec.Handle, err)
	}
}

// keepStopThrash keeps one stop_thrash attention row under LockEpicLifecycle
// unless the Epic is closed, closing-fenced, or Hub-less. settled is true when
// the occurrence is kept or permanently skipped (so the caller removes it from
// PendingThrash); false on transient errors so it survives for retry.
func (e Env) keepStopThrash(ctx context.Context, handle core.Handle, item store.PendingThrash) (kept *store.HubInboxEntry, settled bool, err error) {
	if item.EpicSessionID == "" || item.Key == "" {
		return nil, true, nil
	}
	unlock, err := e.Store.LockEpicLifecycle(ctx)
	if err != nil {
		return nil, false, err
	}
	defer unlock()
	if err := e.refuseClosed(item.EpicSessionID); err != nil {
		if isEpicClosed(err) {
			return nil, true, nil
		}
		return nil, false, err
	}
	hub, err := e.epicHub(item.EpicSessionID)
	if err != nil {
		return nil, false, err
	}
	if hub == "" {
		return nil, true, nil
	}
	kept, err = e.keepAttentionInHubFor(ctx, item.EpicSessionID, hub, handle, attentionStopThrash, item.Key, stopThrashBody(handle, item))
	if err != nil {
		return nil, false, err
	}
	return kept, true, nil
}

func isEpicClosed(err error) bool {
	f, ok := fault.As(err)
	return ok && f.Code == fault.Conflict && f.Details["reason"] == "epic_closed"
}
