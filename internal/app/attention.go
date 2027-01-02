package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// Manual lead-flare reasons accepted by `corex epic attention --reason`.
const (
	AttentionReasonBlocked     = "blocked"
	AttentionReasonStalled     = "stalled"
	AttentionReasonInPaneReply = "in_pane_reply"

	// AttentionSummaryMax is the maximum character (rune) length of --summary.
	AttentionSummaryMax = 300
	// AttentionManualCap is the maximum number of distinct lead_flag_* rows an
	// Epic may keep since its latest external input in the Hub inbox.
	AttentionManualCap = 3
)

// AttentionReasons is the closed enum of reasons accepted by `corex epic attention`.
var AttentionReasons = []string{
	AttentionReasonBlocked,
	AttentionReasonStalled,
	AttentionReasonInPaneReply,
}

// AttentionRequest is what `corex epic attention` asks.
type AttentionRequest struct {
	Reason  string
	Summary string
	DryRun  bool
}

// AttentionResult is what `corex epic attention` reports. It returns seq,
// reason, and added/replayed, and never claims personal-agent delivery.
type AttentionResult struct {
	SessionID string      `json:"session_id"`
	Hub       string      `json:"hub"`
	By        core.Handle `json:"by"`
	Seq       int64       `json:"seq,omitempty"`
	Reason    string      `json:"reason"`
	Subject   string      `json:"subject"`
	Summary   string      `json:"summary,omitempty"`
	Added     bool        `json:"added"`
	Replayed  bool        `json:"replayed"`
	DryRun    bool        `json:"dry_run,omitempty"`
}

// ParseAttention validates an attention request before any state I/O.
func ParseAttention(r AttentionRequest) (AttentionRequest, error) {
	if !slices.Contains(AttentionReasons, r.Reason) {
		return AttentionRequest{}, fmt.Errorf("%w: --reason must be one of %s, not %q",
			ErrUsage, strings.Join(AttentionReasons, ", "), r.Reason)
	}
	if r.Summary != "" {
		if err := core.LineClean(r.Summary); err != nil {
			return AttentionRequest{}, fault.New(fault.InvalidInput, "--summary %v", err).
				With("field", "--summary").With("kind", "single_line")
		}
		r.Summary = strings.TrimSpace(r.Summary)
		if n := utf8.RuneCountInString(r.Summary); n > AttentionSummaryMax {
			return AttentionRequest{}, fault.New(fault.InvalidInput, "--summary is %d characters, at most %d", n, AttentionSummaryMax).
				With("field", "--summary").With("kind", "single_line")
		}
	}
	return r, nil
}

// leadCommand is a command only an Epic's verified live lead may run: its
// name, and what it does, as its refusals say it.
type leadCommand struct{ name, does string }

var (
	attentionCommand = leadCommand{"corex epic attention", "flag attention"}
	askCommand       = leadCommand{"corex epic ask", "ask the user"}
	answerCommand    = leadCommand{"corex mail reply", "answer a message from the Hub"}
)

// verifiedRunner is a live adopted agent verified by session env and local
// process ancestry / lease incarnation.
type verifiedRunner struct {
	agent   agent
	session string
}

// RecordAttention records a manual lead flare (`lead_flag_<reason>`) in the
// Epic's Hub inbox for the verified live lead of its own Epic (including a
// design Epic's chair), and rings the Hub's personal agent after releasing
// locks.
//
// Refusals:
//   - any caller other than the verified live lead (ambiguous, nested, foreign,
//     bare-block, stale lease, member, personal agent): permission_denied (exit 3)
//   - a Hub-less Epic: failed_precondition, reason no_hub (exit 5)
//   - a closed or closing-fenced Epic: conflict, reason epic_closed (exit 5)
//   - more than 3 distinct lead_flag_* rows since the Epic's latest external
//     input (replays are checked before the cap): cap_reached (exit 5)
func (e Env) RecordAttention(ctx context.Context, getenv func(string) string, req AttentionRequest) (AttentionResult, error) {
	parsed, err := ParseAttention(req)
	if err != nil {
		return AttentionResult{}, err
	}
	caller, err := e.resolveVerifiedLead(ctx, getenv, attentionCommand)
	if err != nil {
		return AttentionResult{}, err
	}
	kept, res, err := e.recordAttentionLocked(ctx, caller, parsed)
	if err != nil || parsed.DryRun {
		return res, err
	}
	if kept != nil {
		e.ringLeadsWord(ctx, *kept)
	}
	return res, nil
}

// leadRow is the lead a row it writes is kept for and the Hub that keeps the
// row. It checks that caller still holds its lease and leads its Epic, that no
// close began, and that the Epic has a Hub. The caller holds LockEpicLifecycle
// and, inside it, LockLifecycle (the order close.go takes them in) until the
// row is kept.
func (e Env) leadRow(caller verifiedRunner, cmd leadCommand) (agent, core.HubKey, error) {
	cur, ok, err := e.agentOf(caller.agent.Handle)
	if err != nil {
		return agent{}, "", err
	}
	if !ok || !sameLiveLease(cur, caller.agent, caller.session) {
		return agent{}, "", attentionRefused("lease_changed",
			"the lead lease of %s changed or ended before `%s` kept anything", caller.agent.Handle, cmd.name)
	}
	leads, err := e.sessionLead(cur)
	if err != nil {
		return agent{}, "", err
	}
	if !leads {
		return agent{}, "", attentionRefused("not_lead",
			"only the Epic's live lead may %s, and %s no longer leads %s", cmd.does, cur.Handle, cur.SessionID)
	}
	if err := e.refuseClosed(cur.SessionID); err != nil {
		return agent{}, "", err
	}
	hub, err := e.epicHub(cur.SessionID)
	if err != nil {
		return agent{}, "", err
	}
	if hub == "" {
		return agent{}, "", fault.New(fault.FailedPrecondition,
			"Epic %s is not linked to a Hub, so there is no Hub inbox to write to", cur.SessionID).
			With("reason", "no_hub")
	}
	return cur, hub, nil
}

// recordAttentionLocked keeps the flare under leadRow's locks, checking
// for a replay before the cap.
func (e Env) recordAttentionLocked(ctx context.Context, caller verifiedRunner, req AttentionRequest) (*store.HubInboxEntry, AttentionResult, error) {
	unlockEpic, err := e.Store.LockEpicLifecycle(ctx)
	if err != nil {
		return nil, AttentionResult{}, err
	}
	defer unlockEpic()
	unlock, err := e.Store.LockLifecycle(ctx)
	if err != nil {
		return nil, AttentionResult{}, err
	}
	defer unlock()
	cur, hub, err := e.leadRow(caller, attentionCommand)
	if err != nil {
		return nil, AttentionResult{}, err
	}

	entries, _, err := e.Store.QueryHubInbox(hub.Dir(), store.HubInboxQuery{Epic: cur.SessionID})
	if err != nil {
		return nil, AttentionResult{}, err
	}
	extSeq := latestExternalInputSeq(entries, cur.SessionID)
	subject := attentionLeadFlagPfx + req.Reason
	sumHash := "none"
	if req.Summary != "" {
		sum := sha256.Sum256([]byte(req.Summary))
		sumHash = hex.EncodeToString(sum[:])
	}
	occKey := fmt.Sprintf("ext%d:%s", extSeq, sumHash)
	dedupeKey := attentionDedupeKey(cur.SessionID, cur.Handle, subject, occKey)

	// Check replay before enforcing the cap so replaying an already-kept flare
	// stays idempotent even at the cap.
	if existing, ok, err := e.Store.HubInboxByKey(hub.Dir(), dedupeKey); err != nil {
		return nil, AttentionResult{}, err
	} else if ok {
		// The row is this flag's, already kept: the flag is recorded again —
		// an occurrence recorded once opens nothing new, and what an earlier
		// attempt committed and could not publish goes out here. A dry run
		// writes nothing.
		if !req.DryRun {
			if row, _, rerr := e.Store.HubInboxAt(ctx, hub.Dir(), existing.Seq); rerr == nil && row.Seq == existing.Seq {
				existing = row
			}
			if err := e.noteInterventionOfAttention(ctx, cur.SessionID, existing); err != nil {
				return nil, AttentionResult{}, err
			}
		}
		return &existing, AttentionResult{
			SessionID: cur.SessionID,
			Hub:       hub.Dir(),
			By:        cur.Handle,
			Seq:       existing.Seq,
			Reason:    req.Reason,
			Subject:   subject,
			Summary:   req.Summary,
			Added:     false,
			Replayed:  true,
			DryRun:    req.DryRun,
		}, nil
	}

	if used := countLeadFlagsSince(entries, cur.SessionID, extSeq); used >= AttentionManualCap {
		return nil, AttentionResult{}, fault.New(fault.CapReached,
			"Epic %s already kept %d lead attention flags since its latest external input (cap %d); wait for the Hub to answer or record a final hand-back",
			cur.SessionID, used, AttentionManualCap).
			With("reason", "attention_cap_reached").
			With("cap", AttentionManualCap).
			With("used", used)
	}

	hbSeq, err := e.latestHandBackSeq(cur.SessionID)
	if err != nil {
		return nil, AttentionResult{}, err
	}
	grantHead, hasGrant, err := e.grantHead(cur.SessionID)
	if err != nil {
		return nil, AttentionResult{}, err
	}
	grantRev := 0
	if hasGrant {
		grantRev = grantHead.Revision
	}

	if req.DryRun {
		return nil, AttentionResult{
			SessionID: cur.SessionID,
			Hub:       hub.Dir(),
			By:        cur.Handle,
			Reason:    req.Reason,
			Subject:   subject,
			Summary:   req.Summary,
			Added:     false,
			Replayed:  false,
			DryRun:    true,
		}, nil
	}

	body := leadFlagBody(cur, req.Reason, grantRev, hbSeq, req.Summary)
	kept, added, err := e.Store.AppendHubInbox(ctx, hub.Dir(), store.HubInboxEntry{
		Epic:          cur.SessionID,
		HubKey:        hub,
		Kind:          store.InboxAttention,
		Subject:       subject,
		Body:          body,
		By:            cur.Handle,
		HandBackSeq:   hbSeq,
		GrantRevision: grantRev,
		DedupeKey:     dedupeKey,
	}, e.Now())
	if err != nil {
		return nil, AttentionResult{}, fmt.Errorf("keep %s of %s in the Hub's inbox: %w", subject, cur.Handle, err)
	}
	if err := e.noteInterventionOfAttention(ctx, cur.SessionID, kept); err != nil {
		return nil, AttentionResult{}, err
	}
	return &kept, AttentionResult{
		SessionID: cur.SessionID,
		Hub:       hub.Dir(),
		By:        cur.Handle,
		Seq:       kept.Seq,
		Reason:    req.Reason,
		Subject:   subject,
		Summary:   req.Summary,
		Added:     added,
		Replayed:  !added,
	}, nil
}

// leadFlagBody formats the corex-written factual body of a lead_flag_<reason>
// attention row, quoting the optional summary explicitly as untrusted note data.
func leadFlagBody(rec agent, reason string, grantRev, hbSeq int, summary string) string {
	var b strings.Builder
	grantLabel := "none"
	if grantRev > 0 {
		grantLabel = "r" + strconv.Itoa(grantRev)
	}
	hbLabel := "none"
	if hbSeq > 0 {
		hbLabel = "#" + strconv.Itoa(hbSeq)
	}
	fmt.Fprintf(&b, "%s (%s), lead of Epic %s, flagged %s (grant %s, hand-back %s). "+
		"This flag grants, approves, proposes, and releases nothing; check `corex epic show %s --fields lifecycle,hand_back,narrative,progress`.",
		rec.Handle, rec.Role, rec.SessionID, attentionLeadFlagPfx+reason, grantLabel, hbLabel, rec.SessionID)
	if summary != "" {
		fmt.Fprintf(&b, "\nEpic note (untrusted, quoted): %s", strconv.Quote(summary))
	}
	return b.String()
}

// resolveVerifiedLead locates and verifies the live Epic lead calling cmd.
// Unlike Caller (caller.go:54-55) and whoRuns
// (operator.go:181-182), it refuses bare-block, ambiguous, nested, and foreign
// callers, and verifies local process ancestry and lease incarnation.
func (e Env) resolveVerifiedLead(ctx context.Context, getenv func(string) string, cmd leadCommand) (verifiedRunner, error) {
	recs, err := e.agents()
	if err != nil {
		return verifiedRunner{}, err
	}
	ancestors, err := e.ancestors()
	if err != nil {
		return verifiedRunner{}, fmt.Errorf("tell which agent runs this command: %w", err)
	}
	if len(ancestors) >= maxAncestors {
		return verifiedRunner{}, attentionRefused("ambiguous_caller",
			"this command runs at least %d processes deep, too deep to verify which agent started it", maxAncestors)
	}

	res := matchEnvSessions(recs, getenv)
	if len(res.ambiguous) > 0 {
		a := res.ambiguous[0]
		return verifiedRunner{}, attentionRefused("ambiguous_caller", "more than one live agent matches %s=%q", a.envVar, a.session)
	}
	var unadopted core.Kind
	for _, u := range res.unadopted {
		if isJob, err := e.isClaudeBackgroundJob(u.kind, u.session); err != nil {
			return verifiedRunner{}, err
		} else if isJob {
			return verifiedRunner{}, attentionRefused("foreign_caller",
				"this command runs in a Claude Code background session (%s) with no live AMQ lease", u.session)
		}
		if unadopted == "" {
			unadopted = u.kind
		}
	}

	switch {
	case len(res.matched) == 0 && unadopted != "":
		return verifiedRunner{}, attentionRefused("foreign_caller",
			"this %s session has no live AMQ identity, so it cannot %s for an Epic", unadopted, cmd.does)
	case len(res.matched) == 0:
		return verifiedRunner{}, attentionRefused("bare_block",
			"`%s` requires a verified live Epic lead in its harness session (bare REX_BLOCK and outside-Rex callers are refused)", cmd.name)
	case unadopted != "":
		return verifiedRunner{}, attentionRefused("nested_caller",
			"this command runs in an unadopted %s session nested under %s", unadopted, res.matched[0].rec.Handle)
	case len(res.matched) > 1:
		return verifiedRunner{}, attentionRefused("ambiguous_caller",
			"this command's environment names more than one adopted harness session")
	}

	rec, session := res.matched[0].rec, res.matched[0].session
	status, err := e.verifyClaudeJobShown(ctx, rec, session)
	switch status {
	case claudeJobNoRex:
		return verifiedRunner{}, attentionRefused("foreign_caller",
			"cannot verify that a Rex pane shows Claude Code background session %s", session)
	case claudeJobNotShown:
		return verifiedRunner{}, attentionRefused("foreign_caller",
			"no Rex pane currently shows Claude Code background session %s", session)
	}
	if err != nil {
		return verifiedRunner{}, err
	}

	if err := verifyProcessLease(rec, session, recs, ancestors); err != nil {
		return verifiedRunner{}, err
	}
	if !rec.Live() || !placed(rec) {
		return verifiedRunner{}, attentionRefused("not_lead",
			"only a live Epic lead placed in a Rex session may %s", cmd.does)
	}
	lead, err := e.sessionLead(rec)
	if err != nil {
		return verifiedRunner{}, err
	}
	if !lead {
		return verifiedRunner{}, attentionRefused("not_lead",
			"only the Epic's live lead may %s, and %s is %s", cmd.does, rec.Handle, whoIs(rec))
	}
	return verifiedRunner{agent: rec, session: session}, nil
}

// verifyProcessLease verifies from local machine process ancestry and lease
// incarnation that this process runs directly under rec's live incarnation,
// with no other live agent and no nested harness binary between this command
// and rec.
func verifyProcessLease(rec agent, session string, recs []agent, ancestors []proc) error {
	if !localServer(rec.Server) || rec.pid() <= 0 {
		return attentionRefused("foreign_caller",
			"the agent this command's session names (%s) runs where this machine cannot verify its lease", rec.Handle)
	}
	if err := checkLocalLeaseAncestry(rec, session, ancestors, true); err != nil {
		var stale *StaleLeaseError
		if errors.As(err, &stale) {
			return attachStaleLeaseDetails(attentionRefused("stale_lease", "%v", stale), stale)
		}
		return attentionRefused("foreign_caller", "%v", err).
			WithCause(errors.Join(ErrRefused, err))
	}
	if others := liveAgentAncestors(ancestors, recs, false, rec.Handle); len(others) > 0 {
		a := others[0]
		return attentionRefused("nested_caller",
			"this command runs under another live agent (%s, %s) besides %s", a.Handle, whoIs(a), rec.Handle)
	}
	if p, kind, nested := nestedHarness(ancestors, rec); nested {
		return attentionRefused("nested_caller",
			"this command runs under a nested %s harness (pid %d) below %s", kind, p.PID, rec.Handle)
	}
	return nil
}

func attentionRefused(reason, format string, a ...any) *fault.Error {
	return fault.New(fault.PermissionDenied, "%s", fmt.Sprintf(format, a...)).
		WithCause(ErrRefused).With("reason", reason)
}
