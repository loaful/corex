package app

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/delivery"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// A running Epic's grant changes in one phase, by the control plane. The
// control plane is the user, a seat of the Hub (a pane's personal agent
// linked to it, the Coordinator that holds its project, a registered
// endpoint), and no one else: it amends on the user's words (`epic amend
// <session> --asked … --base-revision N`), which notarizes the grant's next
// revision (store.PutRevision) under LockEpicLifecycle, chained to the base
// the caller read, keeps the revision in the Hub's inbox as an external
// input to the Epic, and mails the Epic's live lead a notice pointing at it.
// Nothing is stopped and no proposal card is made.
//
// Any other Operator the gate admits (a harness no hook adopted, a standalone
// agent) only asks: `epic amend` keeps a request am-N that grants nothing
// until the control plane amends. Requests on one base asking for the same
// change coalesce into one card (requestDelta), and the control plane's
// revision decides them: the one that asked for exactly that change is
// approved by it, the rest are void (stale_base). Removing authority needs
// no approver: any Operator drops a request. Everything is decided under
// LockEpicLifecycle, the lock that also serializes close, so an amendment
// either commits before the Epic closes or finds it closed.
//
// The notice is a pointer and grants nothing: the lead takes its scope from
// the head revision `epic grant` returns, which every reader verifies.

// Ways `epic amend` answers (AmendResult.Mode).
const (
	// AmendCommitted: the control plane amended the grant; the result names
	// the revision it made.
	AmendCommitted = "committed"
	// AmendRequested: the caller is no seat of the Hub, and its call only
	// asked for the change: the result names the request am-N it kept, which
	// grants nothing until the control plane amends.
	AmendRequested = "request"
)

// AmendRequest is `epic amend <session>`: the Hub it goes through ("" for
// the Operator's own), the Epic, and at least one of a new contract (Goal,
// its bytes, read from GoalPath, "" when piped), the user's words (Asked),
// and releases ("<item>=<target>"). BaseRevision is the grant head the
// control plane read, which its amendment is made on (a stale one is
// stale_base); a request pins the head it was made on itself. OpID names it:
// a retry with the same input replays it. With none, it is named by a fresh
// op id (auto:<hex>) the result returns, which a retry passes to replay it.
type AmendRequest struct {
	Hub          string
	Session      string
	Goal         []byte
	GoalPath     string
	Asked        string
	Releases     []string
	BaseRevision int
	OpID         string
	DryRun       bool
}

// AmendResult is an amendment committed (Mode committed: the revision it
// made), a request kept (Mode request: the am-N it kept, which grants
// nothing), or, with DryRun, the one that would be.
type AmendResult struct {
	Mode            string          `json:"mode"`
	AmID            string          `json:"am_id,omitempty"`
	SessionID       string          `json:"session_id"`
	Hub             string          `json:"hub"`
	BaseRevision    int             `json:"base_revision"`
	BaseGrantSHA256 string          `json:"base_grant_sha256,omitempty"`
	Revision        int             `json:"revision,omitempty"`
	GrantPath       string          `json:"grant_path,omitempty"`
	GrantSHA256     string          `json:"grant_sha256,omitempty"`
	Contract        *string         `json:"contract"`
	ContractSHA256  *string         `json:"contract_sha256"`
	ProposalSHA256  string          `json:"proposal_sha256,omitempty"`
	Words           string          `json:"words,omitempty"`
	Releases        []store.Release `json:"releases,omitempty"`
	RelayedBy       core.Handle     `json:"relayed_by,omitempty"`
	RelayedRole     string          `json:"relayed_role,omitempty"`
	RelayedAt       time.Time       `json:"relayed_at,omitempty"`
	AmendedAt       time.Time       `json:"amended_at,omitempty"`
	ApprovedVia     string          `json:"approved_via,omitempty"`
	ApprovedBy      *core.Handle    `json:"approved_by,omitempty"`
	ApprovedWords   *string         `json:"approved_words,omitempty"`
	Voided          []string        `json:"voided,omitempty"`
	Seq             int64           `json:"seq,omitempty"`
	Notice          *LeadNotice     `json:"notice,omitempty"`
	OpID            string          `json:"op_id"`
	Replayed        bool            `json:"replayed,omitempty"`
	DryRun          bool            `json:"dry_run,omitempty"`
}

// ParseRelease reads a --release value: "<item>=<target>", both non-blank,
// cut at the first "=".
func ParseRelease(v string) (store.Release, error) {
	item, target, ok := strings.Cut(v, "=")
	item, target = strings.TrimSpace(item), strings.TrimSpace(target)
	if !ok || item == "" || target == "" {
		return store.Release{}, fmt.Errorf("%w: --release %q: want \"<item>=<target>\": the exact Reserved: line or Blocked on me entry, and the exact content it is released for", ErrUsage, v)
	}
	return store.Release{Item: item, Target: target}, nil
}

// Amend is `epic amend <session>`: the control plane's one-phase amendment,
// or, for any other Operator the gate admits, a request that grants nothing.
// The control plane (Authorize CapEpicAmend on the Epic's Hub: the user, a
// pane's personal agent linked to the Hub, the Coordinator that holds the
// project, a registered endpoint) commits the grant's next revision under
// LockEpicLifecycle on the base it read (--base-revision); nothing else
// changes. Any other caller keeps an immutable request am-N on the grant's
// head, coalesced with any pending request asking for the same change, and
// its entry in the Hub's inbox (amendment/proposed), then rings the Hub's
// personal agent. A closed Epic is a conflict. The same op id with the same
// input replays what it kept; with other input it is op_id_reused.
func (e Env) Amend(ctx context.Context, getenv func(string) string, r AmendRequest) (AmendResult, error) {
	op, err := e.ResolveOperator(getenv)
	if err != nil {
		return AmendResult{}, err
	}
	if err := ValidOpID(r.OpID); err != nil {
		return AmendResult{}, err
	}
	// A dry run with nothing to amend still shows the grant head.
	if r.Goal == nil && strings.TrimSpace(r.Asked) == "" && len(r.Releases) == 0 && !r.DryRun {
		return AmendResult{}, fmt.Errorf("%w: an amendment needs --goal (a complete new contract), --asked (the user's words), --release, or more than one", ErrUsage)
	}
	if r.Goal != nil && (len(r.Goal) == 0 || len(r.Goal) > EpicGoalMax) {
		return AmendResult{}, fmt.Errorf("%w: the new contract is %d bytes; it needs 1 to %d", ErrUsage, len(r.Goal), EpicGoalMax)
	}
	releases := []store.Release{}
	for _, v := range r.Releases {
		rel, err := ParseRelease(v)
		if err != nil {
			return AmendResult{}, err
		}
		releases = append(releases, rel)
	}
	scope, err := e.amendScope(op, r.Hub)
	if err != nil {
		return AmendResult{}, err
	}
	// A closed Epic's grant no longer changes, whichever Operator asks.
	if err := e.refuseClosed(r.Session); err != nil {
		return AmendResult{}, err
	}
	// Who amends is derived: the user's shell and a seat of this Hub amend;
	// any other Operator only asks.
	direct := e.Authorize(op, CapEpicAmend, Target{HubDir: scope.hubDir, Session: r.Session}) == nil
	if r.OpID == "" && !r.DryRun {
		// Like the other mutating commands, --op-id is optional: a call
		// without one is new, named by an op id no other call has.
		if r.OpID, err = autoOpID(); err != nil {
			return AmendResult{}, err
		}
	}
	if direct {
		return e.amendDirect(ctx, scope, op, r, releases)
	}
	return e.requestAmend(ctx, scope, op, r, releases)
}

// wantAmendment is the amendment record of op's call r, before its base is
// known: the Hub link, who relayed, the words, the releases, the contract's
// digest and source, and the normalised delta it asks for.
func (e Env) wantAmendment(scope cockpitScope, op Operator, r AmendRequest, releases []store.Release) store.Amendment {
	want := store.Amendment{SessionID: r.Session, HubDir: scope.hubDir, ProposedBy: op.By(), ProposedRole: op.GrantRole(),
		OpID: r.OpID, Words: r.Asked, Releases: releases, DeltaKey: requestDelta(r.Goal, releases, r.Asked)}
	if r.Goal != nil {
		sum := store.ContractDigest(r.Goal)
		want.ContractSHA256 = &sum
		if r.GoalPath != "" {
			p := r.GoalPath
			want.SourceGoalPath = &p
		}
	}
	return want
}

// amendDirect is Amend for the control plane: the next revision, committed.
func (e Env) amendDirect(ctx context.Context, scope cockpitScope, op Operator, r AmendRequest, releases []store.Release) (AmendResult, error) {
	res := AmendResult{Mode: AmendCommitted, SessionID: r.Session, Hub: scope.hubDir, OpID: r.OpID, DryRun: r.DryRun}
	if _, err := e.relayLink(scope, r.Session); err != nil {
		return res, err
	}
	if !r.DryRun && r.BaseRevision == 0 {
		return res, fmt.Errorf("%w: the control plane amends on the revision it read: --base-revision <n>, the grant's head (corex epic grant %s)", ErrUsage, r.Session)
	}
	want := e.wantAmendment(scope, op, r, releases)
	unlock, err := e.Store.LockEpicLifecycle(ctx)
	if err != nil {
		return res, err
	}
	res, err = e.commitAmend(ctx, want, r)
	if err == nil && !r.DryRun {
		res, err = e.finishDirect(ctx, res.SessionID, res.Revision, res.Replayed, res)
	}
	unlock()
	if err != nil || r.DryRun {
		return res, err
	}
	n := e.noticeRevision(ctx, res)
	res.Notice = &n
	// The Coordinator that holds the Epic's project looks after a revision
	// edge: the keeper is woken to see it.
	e.startProjectKeeper(ctx, scope.hubDir)
	return res, nil
}

// commitAmend is amendDirect's commit under LockEpicLifecycle: the base the
// caller read is still the head (stale_base), the contract holds and the
// chain verifies, and the next revision is notarized with no approval.
func (e Env) commitAmend(ctx context.Context, want store.Amendment, r AmendRequest) (AmendResult, error) {
	res := AmendResult{Mode: AmendCommitted, SessionID: want.SessionID, Hub: want.HubDir, OpID: want.OpID, DryRun: r.DryRun}
	chain, err := e.grantChain(want.SessionID)
	if err != nil {
		return res, err
	}
	if err := e.refuseClosed(want.SessionID); err != nil {
		return res, err
	}
	head := chain.Head()
	res.BaseRevision, res.BaseGrantSHA256 = head.Revision, head.SHA256
	// A replay of the same op id returns the revision it made; other input
	// under that op id is a conflict.
	for _, l := range chain.Links {
		if l.Rec == nil || l.Rec.Proposal.OpID != want.OpID {
			continue
		}
		if !sameProposal(l.Rec.Proposal, want) {
			return res, refusal(fault.Conflict, "op_id_reused", "--op-id %q already amended %s to r%d, with other input", want.OpID, want.SessionID, l.Revision)
		}
		return e.receiptOf(chain, l.Revision, true, res)
	}
	if !r.DryRun && r.BaseRevision != head.Revision {
		return res, refusal(fault.Conflict, "stale_base", "the amendment was made on r%d, and the grant's head is r%d now: nothing is recorded; read the head again and amend on it", r.BaseRevision, head.Revision).
			With("head_revision", head.Revision).With("head_grant_sha256", head.SHA256).WithNext("corex epic grant " + want.SessionID)
	}
	if r.Goal != nil {
		if err := checkReplacement(string(r.Goal), chain, head.Revision); err != nil {
			return res, err
		}
	}
	// The contract first: a words-only revision over a contract that moved
	// is contract_drift, whichever revision's snapshot it is.
	snapshot, err := directContract(chain, head.Revision, r.Goal)
	if err != nil {
		return res, err
	}
	if !chain.OK {
		return res, refusal(fault.Conflict, "chain_broken", "the grant chain of %s does not verify (%s); it is not extended", want.SessionID, brokenLinks(chain))
	}
	k := head.Revision + 1
	a := want
	a.BaseRevision, a.BaseGrantSHA256, a.ProposedAt = head.Revision, head.SHA256, e.Now().UTC()
	a = a.Sealed()
	rec := store.Revision{Revision: k, SessionID: a.SessionID, Supersedes: store.Supersedes{Revision: head.Revision, Path: head.Path, SHA256: head.SHA256}, Proposal: a}
	if snapshot != nil {
		path, sum := e.Paths.RevisionGoalPath(a.SessionID, k), store.ContractDigest(snapshot)
		rec.Contract, rec.ContractSHA256 = &path, &sum
	}
	if r.DryRun {
		return fillReceipt(res, rec, e.Paths.RevisionMarkdownPath(a.SessionID, k), ""), nil
	}
	if err := e.Store.PutRevision(rec, snapshot, ""); err != nil {
		return res, fmt.Errorf("notarize r%d of %s: %w", k, a.SessionID, err)
	}
	if chain, err = e.grantChain(a.SessionID); err != nil {
		return res, err
	}
	return e.receiptOf(chain, k, false, res)
}

// directContract is the contract revision-to-be of a direct amendment, checked
// now: its own new contract (r.Goal), or the base revision's contract read and
// checked against its digest (contract_drift when it moved); nil when there is
// none.
func directContract(chain store.GrantChain, base int, goal []byte) ([]byte, error) {
	if goal != nil {
		return goal, nil
	}
	path, sum := contractOf(chain, base)
	if path == "" {
		return nil, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, refusal(fault.Conflict, "contract_drift", "r%d's contract %s cannot be read (%v), so the revision cannot keep it", base, path, err)
	}
	if store.ContractDigest(b) != sum {
		return nil, refusal(fault.Conflict, "contract_drift", "r%d's contract %s changed since it was notarized (sha256 %s, recorded %s); a revision with no --goal keeps only that contract", base, path, store.ContractDigest(b), sum)
	}
	return b, nil
}

// finishDirect records what follows revision k of chain, the control plane's
// amendment: the requests pending on an older base are decided by it, the
// revision is kept in the Hub's inbox, and the Epic's state follows its grant
// head; then returns the receipt. Each step keeps what is kept already, so a
// replay finishes a run that died part way.
func (e Env) finishDirect(ctx context.Context, session string, k int, replayed bool, res AmendResult) (AmendResult, error) {
	chain, err := e.grantChain(session)
	if err != nil {
		return res, err
	}
	rec := chain.RevisionOf(k)
	if rec == nil {
		return res, fmt.Errorf("r%d of %s cannot be read back", k, session)
	}
	a := rec.Proposal
	decided, err := e.resolveRequests(ctx, chain, true, a.SessionID)
	if err != nil {
		return res, notarizedErr(a.SessionID, res, err)
	}
	if _, err := e.noteRevision(ctx, a, k); err != nil {
		return res, notarizedErr(a.SessionID, res, err)
	}
	if err := e.reconcileAmendmentsLocked(ctx, a.SessionID, e.Now(), false); err != nil {
		return res, notarizedErr(a.SessionID, res, err)
	}
	out, err := e.receiptOf(chain, k, replayed, res)
	out.Voided = decided
	return out, err
}

// notarizedErr is the refusal of a revision that stands while what follows it
// did not finish: it names the revision, the base, and the op id that
// finishes it, so a caller that got no result still knows how to replay it.
func notarizedErr(session string, res AmendResult, err error) error {
	e := fault.New(fault.FailedPrecondition, "r%d of %s is notarized; what follows it did not finish: %v", res.Revision, session, err).
		With("revision", res.Revision).With("base_revision", res.BaseRevision).With("op_id", res.OpID)
	if res.OpID != "" {
		e.WithHint(fmt.Sprintf("nothing is lost: run the same command again with --op-id %s to finish r%d", res.OpID, res.Revision))
	}
	return e
}

// requestOutcome is what became of a request am-N: the one answer every
// path reads. A recorded outcome (store.AmendOutcome) stands for good: it is
// written once and never changes. Until one is recorded, the verified grant
// chain decides through the revision immediately after the base the request
// was pinned on (store.GrantChain.RequestDecision); while that revision does
// not verify, or is not there yet, the request is still proposed.
type requestOutcome struct {
	state    string
	revision int
	reason   string
	at       time.Time
	by       core.Handle
	recorded bool
}

// requestDecision is what became of request a.
func (e Env) requestDecision(chain store.GrantChain, hasChain bool, a store.Amendment) (requestOutcome, error) {
	o, kept, err := e.Store.AmendOutcome(a.SessionID, a.HubDir, a.AmID)
	if err != nil {
		return requestOutcome{}, err
	}
	if kept {
		return requestOutcome{state: o.State, revision: o.Revision, reason: o.Reason, at: o.At, by: o.By, recorded: true}, nil
	}
	if hasChain {
		if state, k, at, ok := chain.RequestDecision(a); ok {
			d := requestOutcome{state: state, at: at}
			if state == store.AmendApproved {
				d.revision = k
			} else {
				d.reason = "stale_base"
			}
			return d, nil
		}
	}
	return requestOutcome{state: store.AmendProposed}, nil
}

// outcomeOf is d as the outcome record it is kept as.
func outcomeOf(d requestOutcome, at time.Time) store.AmendOutcome {
	o := store.AmendOutcome{State: d.state, At: d.at, Reason: d.reason, Revision: d.revision, By: d.by}
	if o.At.IsZero() {
		o.At = at
	}
	return o
}

// recordRequest records decision d of request a, once each: its outcome,
// and its row in the Hub's inbox. changed reports whether this call recorded
// what the records did not hold yet. A request still proposed is left alone.
func (e Env) recordRequest(ctx context.Context, chain store.GrantChain, hasChain bool, a store.Amendment, d requestOutcome) (bool, error) {
	if d.state == store.AmendProposed {
		return false, nil
	}
	changed := false
	if !d.recorded {
		if _, err := e.Store.PutAmendOutcome(a.SessionID, a.HubDir, a.AmID, outcomeOf(d, e.Now())); err != nil {
			return false, err
		}
		changed = true
	}
	by := adapterHandle
	switch d.state {
	case store.AmendApproved:
		by = core.UserHandle
		if hasChain {
			if rec := chain.RevisionOf(d.revision); rec != nil && rec.By() != nil {
				by = *rec.By()
			}
		}
	case store.AmendDropped:
		by = d.by
		if by == "" {
			by = a.ProposedBy
		}
	}
	_, added, err := e.appendAmendmentInbox(ctx, a, d.state, d.revision, by, d.reason)
	if err != nil {
		return changed, err
	}
	return changed || added, nil
}

// settleRequest decides request a and records the decision: what every path
// that settles a request calls, so they all record the same thing.
func (e Env) settleRequest(ctx context.Context, chain store.GrantChain, hasChain bool, a store.Amendment) (bool, error) {
	d, err := e.requestDecision(chain, hasChain, a)
	if err != nil {
		return false, err
	}
	return e.recordRequest(ctx, chain, hasChain, a, d)
}

// resolveRequests settles every request am-N of session's Epic that has
// become something, by settleRequest. It returns the requests this call
// recorded. The caller projects them (reconcileAmendmentsLocked).
func (e Env) resolveRequests(ctx context.Context, chain store.GrantChain, hasChain bool, session string) ([]string, error) {
	all, err := e.Store.Amendments(session)
	if err != nil {
		return nil, err
	}
	decided := []string{}
	for _, s := range all {
		changed, err := e.settleRequest(ctx, chain, hasChain, s)
		if err != nil {
			return decided, err
		}
		if changed {
			decided = append(decided, s.AmID)
		}
	}
	return decided, nil
}

// requestAmend is Amend for any Operator that is no seat of the Hub: its call
// asks for the change and grants nothing.
func (e Env) requestAmend(ctx context.Context, scope cockpitScope, op Operator, r AmendRequest, releases []store.Release) (AmendResult, error) {
	res := AmendResult{Mode: AmendRequested, SessionID: r.Session, Hub: scope.hubDir, OpID: r.OpID, DryRun: r.DryRun}
	link, err := e.relayLink(scope, r.Session)
	if err != nil {
		return res, err
	}
	want := e.wantAmendment(scope, op, r, releases)
	want.HubDir = link.Hub.Dir()
	unlock, err := e.Store.LockEpicLifecycle(ctx)
	if err != nil {
		return res, err
	}
	res, kept, err := e.request(ctx, want, r.Goal, r.DryRun)
	unlock()
	if kept != nil {
		e.ringHub(ctx, *kept)
	}
	return res, err
}

// request is requestAmend's record of want under LockEpicLifecycle; kept is
// its inbox entry, for the caller to ring once unlocked.
func (e Env) request(ctx context.Context, want store.Amendment, goal []byte, dryRun bool) (AmendResult, *store.HubInboxEntry, error) {
	res := AmendResult{Mode: AmendRequested, SessionID: want.SessionID, Hub: want.HubDir, OpID: want.OpID, DryRun: dryRun}
	if err := e.refuseClosed(want.SessionID); err != nil {
		return res, nil, err
	}
	amID := ""
	// The op id's own binding first: a request that coalesced into another's
	// am-N answers its own op id, with its own input.
	if want.OpID != "" {
		op, ok, err := e.Store.AmendmentOpFor(want.HubDir, want.OpID)
		if err != nil {
			return res, nil, err
		}
		if ok {
			if !sameOpInput(op, want) {
				return res, nil, refusal(fault.Conflict, "op_id_reused", "--op-id %q already asked for %s, with other input", want.OpID, op.AmID)
			}
			a, found, err := e.Store.Amendment(op.SessionID, want.HubDir, op.AmID)
			if err != nil {
				return res, nil, err
			}
			if found {
				fillRequest(&res, a)
				res.Replayed = true
				if dryRun {
					return res, nil, nil
				}
				kept, _, err := e.noteAmendment(ctx, a, store.AmendProposed, 0, a.ProposedBy, "")
				if kept != nil {
					res.Seq = kept.Seq
				}
				return res, kept, err
			}
			amID = op.AmID // bound to a request a run reserved and never kept
		}
	}
	index, err := e.Store.AmendIndex(want.HubDir)
	if err != nil {
		return res, nil, err
	}
	if i := slices.IndexFunc(index, func(x store.AmendIndexEntry) bool { return amID == "" && want.OpID != "" && x.OpID == want.OpID }); i >= 0 {
		x := index[i]
		a, ok, err := e.Store.Amendment(x.SessionID, want.HubDir, x.AmID)
		switch {
		case err != nil:
			return res, nil, err
		case ok && !sameProposal(a, want):
			return res, nil, refusal(fault.Conflict, "op_id_reused", "--op-id %q already proposed %s, with other input", want.OpID, a.AmID)
		case ok:
			fillRequest(&res, a)
			res.Replayed = true
			if dryRun {
				return res, nil, nil
			}
			kept, _, err := e.noteAmendment(ctx, a, store.AmendProposed, 0, a.ProposedBy, "")
			if kept != nil {
				res.Seq = kept.Seq
			}
			return res, kept, err
		case x.SessionID != want.SessionID:
			return res, nil, refusal(fault.Conflict, "op_id_reused", "--op-id %q already proposed %s, for another Epic", want.OpID, x.AmID)
		}
		amID = x.AmID // reserved by a run that died before its record
	}
	chain, err := e.grantChain(want.SessionID)
	if err != nil {
		return res, nil, err
	}
	head := chain.Head()
	want.BaseRevision, want.BaseGrantSHA256 = head.Revision, head.SHA256
	res.BaseRevision, res.BaseGrantSHA256 = head.Revision, head.SHA256
	if goal != nil {
		if err := checkReplacement(string(goal), chain, head.Revision); err != nil {
			return res, nil, err
		}
	}
	// A request on the same base asking for the same change coalesces into
	// the one already pending: one card, presented once. A request a run
	// reserved for this op id is its own and joins nothing.
	if amID == "" {
		if pending, err := e.pendingRequest(want); err != nil {
			return res, nil, err
		} else if pending != nil {
			a := *pending
			fillRequest(&res, a)
			res.Replayed = true
			if dryRun {
				return res, nil, nil
			}
			// Its own op id is bound to the request it coalesced into, so the
			// same call replays that request, and other input under it conflicts.
			if want.OpID != "" {
				if err := e.Store.PutAmendmentOp(want.HubDir, opBinding(want.OpID, want, a.AmID)); err != nil {
					return res, nil, err
				}
			}
			kept, _, err := e.noteAmendment(ctx, a, store.AmendProposed, 0, a.ProposedBy, "")
			if kept != nil {
				res.Seq = kept.Seq
			}
			return res, kept, err
		}
	}
	if dryRun {
		return res, nil, nil
	}
	if amID == "" {
		if amID, err = e.Store.ReserveAmendment(want.HubDir, want.SessionID, want.OpID); err != nil {
			return res, nil, err
		}
	}
	a := want
	a.AmID, a.BaseRevision, a.BaseGrantSHA256, a.ProposedAt = amID, head.Revision, head.SHA256, e.Now()
	a = a.Sealed()
	if err := e.Store.PutAmendment(a, goal); err != nil {
		return res, nil, fmt.Errorf("keep the proposal %s: %w", amID, err)
	}
	if want.OpID != "" {
		if err := e.Store.PutAmendmentOp(want.HubDir, opBinding(want.OpID, want, a.AmID)); err != nil {
			return res, nil, fmt.Errorf("%s is kept; %w (run the same command again with --op-id %s)", a.AmID, err, a.OpID)
		}
	}
	fillRequest(&res, a)
	kept, _, err := e.noteAmendment(ctx, a, store.AmendProposed, 0, a.ProposedBy, "")
	if kept != nil {
		res.Seq = kept.Seq
	}
	if err != nil {
		// Only its op id finishes it: without one, a retry proposes another.
		err = fmt.Errorf("%s is kept; %w (run the same command again with --op-id %s)", a.AmID, err, a.OpID)
	}
	return res, kept, err
}

// fillRequest sets res from a, the request it kept or found pending.
func fillRequest(res *AmendResult, a store.Amendment) {
	res.AmID, res.BaseRevision, res.BaseGrantSHA256, res.ProposalSHA256 = a.AmID, a.BaseRevision, a.BaseGrantSHA256, a.ProposalSHA256
	res.Words, res.Releases, res.ContractSHA256 = a.Words, a.Releases, a.ContractSHA256
	res.RelayedBy, res.RelayedRole, res.RelayedAt = a.ProposedBy, a.ProposedRole, a.ProposedAt
}

// pendingRequest is the request of want's Epic and Hub already pending on
// want's base that asks for the same change (requestDelta), nil for none.
func (e Env) pendingRequest(want store.Amendment) (*store.Amendment, error) {
	all, err := e.Store.Amendments(want.SessionID)
	if err != nil {
		return nil, err
	}
	for i := range all {
		a := all[i]
		if a.HubDir != want.HubDir || a.DeltaKey == "" || a.DeltaKey != want.DeltaKey || a.BaseGrantSHA256 != want.BaseGrantSHA256 {
			continue
		}
		o, kept, err := e.Store.AmendOutcome(a.SessionID, a.HubDir, a.AmID)
		if err != nil {
			return nil, err
		}
		if kept && o.State != store.AmendProposed {
			continue
		}
		return &all[i], nil
	}
	return nil, nil
}

// requestDelta names what an amendment asks for, normalised: its contract
// text (line endings, trailing space and trailing blank lines normalised),
// its releases sorted, and its words with runs of whitespace collapsed. Two
// requests of one Epic on one base with the same delta ask for the same
// change, and coalesce into one card.
func requestDelta(goal []byte, releases []store.Release, words string) string {
	rel := slices.Clone(releases)
	if rel == nil {
		rel = []store.Release{}
	}
	slices.SortFunc(rel, func(a, b store.Release) int {
		return strings.Compare(a.Item+"\x00"+a.Target, b.Item+"\x00"+b.Target)
	})
	sum := ""
	if goal != nil {
		sum = store.ContractDigest([]byte(normalizeContract(string(goal))))
	}
	b, err := json.Marshal(struct {
		Contract string          `json:"contract"`
		Releases []store.Release `json:"releases"`
		Words    string          `json:"words"`
	}{sum, rel, strings.Join(strings.Fields(words), " ")})
	if err != nil {
		panic("app: marshal a request delta: " + err.Error())
	}
	return store.ContractDigest(b)
}

// normalizeContract is text with CRLF read as LF, trailing space on every
// line dropped, and trailing blank lines dropped.
func normalizeContract(text string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimRight(l, " \t")
	}
	return strings.TrimRight(strings.Join(lines, "\n"), "\n") + "\n"
}

// autoOpID is the op id of a proposal made without --op-id: "auto:" and 16
// random hex digits, so it names that proposal alone.
func autoOpID() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "auto:" + hex.EncodeToString(b), nil
}

// checkReplacement refuses goal, a proposal's new contract on revision
// base of chain, unless it is complete (GOAL and DONE WHEN) and names the
// contract it replaces in its front matter's supersedes: (spec 2.4). The
// contract base runs is known by the path it was proposed from: the
// opening's, or the source of the revision that brought it in; an entry
// names it when it is that path or a trailing part of it.
func checkReplacement(goal string, chain store.GrantChain, base int) error {
	if err := contractSyntax(goal); err != nil {
		return err
	}
	sections := contractSections(goal)
	for _, name := range []string{"GOAL", "DONE WHEN"} {
		if strings.TrimSpace(sections[name]) == "" {
			return fmt.Errorf("%w: --goal is a complete new contract, and it has no %s", ErrUsage, name)
		}
	}
	names := contractNames(chain, base)
	if len(names) == 0 {
		return nil // r<base> runs on words alone: nothing to supersede
	}
	listed := supersedesOf(goal)
	for _, entry := range listed {
		for _, n := range names {
			if namesPath(entry, n) {
				return nil
			}
		}
	}
	return fmt.Errorf("%w: --goal replaces the contract r%d runs (%s), so its front matter names it in supersedes: (it lists %q)", ErrUsage, base, strings.Join(names, " or "), listed)
}

// contractNames is every path the contract revision base of chain runs is
// known by: its snapshot or file, and the --goal source it was proposed
// from, back to the revision that brought it in.
func contractNames(chain store.GrantChain, base int) []string {
	var out []string
	add := func(p string) {
		if p != "" && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	for k := base; k >= 1; k-- {
		if k == 1 {
			add(chain.Opening.Contract)
			break
		}
		rec := chain.RevisionOf(k)
		if rec == nil || rec.Contract == nil {
			break
		}
		add(*rec.Contract)
		if rec.Proposal.ContractSHA256 != nil {
			if rec.Proposal.SourceGoalPath != nil {
				add(*rec.Proposal.SourceGoalPath)
			}
			break
		}
	}
	return out
}

// supersedesOf is the supersedes: entries of goal's front matter: a flow
// list ([a, b]), one value, or a block list of "- " lines.
func supersedesOf(goal string) []string {
	lines := strings.Split(goal, "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != "---" {
		return nil
	}
	var out []string
	clean := func(v string) {
		v = strings.Trim(strings.TrimSpace(v), `"'`)
		if v != "" {
			out = append(out, v)
		}
	}
	for i := 1; i < len(lines); i++ {
		line := lines[i]
		if strings.TrimSpace(line) == "---" {
			break
		}
		rest, ok := strings.CutPrefix(line, "supersedes:")
		if !ok {
			continue
		}
		rest = strings.TrimSpace(rest)
		switch {
		case strings.HasPrefix(rest, "["):
			for _, v := range strings.Split(strings.Trim(rest, "[]"), ",") {
				clean(v)
			}
		case rest != "":
			clean(rest)
		default:
			for i+1 < len(lines) {
				item, ok := strings.CutPrefix(strings.TrimSpace(lines[i+1]), "- ")
				if !ok {
					break
				}
				clean(item)
				i++
			}
		}
	}
	return out
}

// namesPath reports whether the supersedes: entry names path: path itself,
// or a trailing part of it ("epics/x/01-goal.md").
func namesPath(entry, path string) bool {
	entry = strings.TrimPrefix(entry, "./")
	if rest, ok := strings.CutPrefix(entry, "~/"); ok {
		entry = filepath.Join(userHome(), rest)
	}
	return entry == path || !filepath.IsAbs(entry) && strings.HasSuffix(path, "/"+entry)
}

// sameProposal reports whether a was proposed with want's input: its Epic,
// words, releases, contract, and source.
// opBinding is want's op id bound to the request am that answers it, with
// the caller's own input: a coalesced request answers its own op id.
func opBinding(opID string, want store.Amendment, am string) store.AmendmentOp {
	return store.AmendmentOp{OpID: opID, AmID: am, SessionID: want.SessionID, Words: want.Words, Releases: want.Releases,
		ContractSHA256: want.ContractSHA256, SourceGoalPath: want.SourceGoalPath}
}

// sameOpInput reports whether op was bound with want's input.
func sameOpInput(op store.AmendmentOp, want store.Amendment) bool {
	return op.SessionID == want.SessionID && op.Words == want.Words && slices.Equal(op.Releases, want.Releases) &&
		eqPtr(op.ContractSHA256, want.ContractSHA256) && eqPtr(op.SourceGoalPath, want.SourceGoalPath)
}

func sameProposal(a, want store.Amendment) bool {
	return a.SessionID == want.SessionID && a.Words == want.Words && slices.Equal(a.Releases, want.Releases) &&
		eqPtr(a.ContractSHA256, want.ContractSHA256) && eqPtr(a.SourceGoalPath, want.SourceGoalPath)
}

func eqPtr(a, b *string) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }

// refuseClosed is the epic_closed conflict for a closed Epic session.
func (e Env) refuseClosed(session string) error {
	lc, ok, err := e.Store.EpicLifecycle(session)
	if err != nil {
		return err
	}
	if ok && lc.State == store.EpicClosed {
		return refusal(fault.Conflict, "epic_closed", "the Epic %s is closed, and its grant no longer changes", session)
	}
	if c, ok, err := e.Store.ClosingOf(session); err != nil {
		return err
	} else if ok {
		return refusal(fault.Conflict, "epic_closed", "a close of the Epic %s began at %s, and its grant no longer changes (run the close again to finish it)", session, c.At.Format(time.RFC3339))
	}
	return nil
}

// amendScope is the Hub an Operator's amendments go through.
func (e Env) amendScope(op Operator, hub string) (cockpitScope, error) {
	scope, err := e.cockpitScope(op, CockpitViewRequest{Hub: hub})
	if err != nil {
		return scope, err
	}
	if scope.hubDir == "" {
		return scope, fmt.Errorf("%w: amendments go through a Hub, and %s is of no Hub", ErrUsage, cockpitWhose(scope))
	}
	return scope, nil
}

// amendment is the proposal am of the Hub directory hubDir, as kept.
func (e Env) amendment(hubDir, am string) (store.Amendment, error) {
	index, err := e.Store.AmendIndex(hubDir)
	if err != nil {
		return store.Amendment{}, err
	}
	i := slices.IndexFunc(index, func(x store.AmendIndexEntry) bool { return x.AmID == am })
	if i < 0 {
		return store.Amendment{}, fault.New(fault.NotFound, "the Hub %s has no amendment %s", hubDir, am).With("kind", "amendment")
	}
	a, ok, err := e.Store.Amendment(index[i].SessionID, hubDir, am)
	if err != nil {
		return a, err
	}
	if !ok || a.HubDir != hubDir {
		return a, fault.New(fault.NotFound, "the Hub %s has no amendment %s", hubDir, am).With("kind", "amendment")
	}
	return a, nil
}

// grantChain is session's grant chain; not_found when it has no grant.
func (e Env) grantChain(session string) (store.GrantChain, error) {
	c, ok, err := e.Store.GrantChain(session)
	if err != nil {
		return c, err
	}
	if !ok {
		return c, fault.New(fault.NotFound, "Epic session %s has no notarized grant", session).With("kind", "session")
	}
	return c, nil
}

// contractOf is the contract path and digest revision k of chain runs; both
// "" for none (or a revision that cannot be read).
func contractOf(chain store.GrantChain, k int) (path, sum string) {
	if k == 1 {
		return chain.Opening.Contract, chain.Opening.ContractSHA256
	}
	if rec := chain.RevisionOf(k); rec != nil && rec.Contract != nil && rec.ContractSHA256 != nil {
		return *rec.Contract, *rec.ContractSHA256
	}
	return "", ""
}

// wordsOf is the user's words revision k of chain carries: the opening's,
// or its proposal's.
func wordsOf(chain store.GrantChain, k int) string {
	if k == 1 {
		return chain.Opening.Asked
	}
	if rec := chain.RevisionOf(k); rec != nil {
		return rec.Proposal.Words
	}
	return ""
}

// AmendView is a proposal with what became of it: State (store.AmendProposed,
// store.AmendApproved, store.AmendDropped, or store.AmendVoid), the Revision
// an approval made, and the Reason a void one gives. Intact
// says its proposal_sha256 still matches its fields.
type AmendView struct {
	store.Amendment
	State    string     `json:"state"`
	StateAt  *time.Time `json:"state_at,omitempty"`
	Revision int        `json:"revision,omitempty"`
	Reason   string     `json:"reason,omitempty"`
	Intact   bool       `json:"intact"`
}

// amendView is a as it stands now.
func (e Env) amendView(a store.Amendment) (AmendView, error) {
	v := AmendView{Amendment: a, State: store.AmendProposed, Intact: a.ProposalSHA256 == a.Digest()}
	c, hasChain, err := e.Store.GrantChain(a.SessionID)
	if err != nil {
		return v, err
	}
	d, err := e.requestDecision(c, hasChain, a)
	if err != nil {
		return v, err
	}
	if d.state == store.AmendProposed {
		return v, nil
	}
	v.State, v.Revision, v.Reason = d.state, d.revision, d.reason
	if !d.at.IsZero() {
		at := d.at
		v.StateAt = &at
	}
	return v, nil
}

// AmendListRequest is `epic amend list`: the Hub, one Epic of it ("" for
// every one), and All to list every proposal, not only the pending ones.
type AmendListRequest struct {
	Hub  string
	Epic string
	All  bool
}

// ListAmendments lists the amendments of the Operator's Hub, by number:
// the pending ones, or with All every one.
func (e Env) ListAmendments(getenv func(string) string, r AmendListRequest) ([]AmendView, error) {
	op, err := e.ResolveOperator(getenv)
	if err != nil {
		return nil, err
	}
	scope, err := e.amendScope(op, r.Hub)
	if err != nil {
		return nil, err
	}
	return e.amendmentsOf(scope.hubDir, r.Epic, r.All)
}

// amendmentsOf is ListAmendments for the Hub at hubDir.
func (e Env) amendmentsOf(hubDir, epic string, all bool) ([]AmendView, error) {
	index, err := e.Store.AmendIndex(hubDir)
	if err != nil {
		return nil, err
	}
	out := []AmendView{}
	for _, x := range index {
		if epic != "" && x.SessionID != epic {
			continue
		}
		a, ok, err := e.Store.Amendment(x.SessionID, hubDir, x.AmID)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue // reserved by a run that died before its record
		}
		v, err := e.amendView(a)
		if err != nil {
			return nil, err
		}
		if all || v.State == store.AmendProposed {
			out = append(out, v)
		}
	}
	return out, nil
}

// AmendSide is one side of an amendment's diff: a revision's contract, as
// checked now, and its words. ContractSHA256OK is false when the contract
// file no longer matches its digest (or there is none).
type AmendSide struct {
	Revision         int     `json:"revision"`
	Contract         *string `json:"contract"`
	ContractSHA256   *string `json:"contract_sha256"`
	ContractSHA256OK bool    `json:"contract_sha256_ok"`
	Words            string  `json:"words"`
}

// SectionDiff is one section of the goal contract, old and new in full.
type SectionDiff struct {
	Section string `json:"section"`
	Old     string `json:"old"`
	New     string `json:"new"`
	Changed bool   `json:"changed"`
}

// AmendShow is `epic amend show`: the request, what became of it, and the
// structured diff from its base revision: each contract section (GOAL,
// CONTEXT, OUTPUT, BOUNDARIES with Reserved, DONE WHEN with its commands in
// full), the releases, and the words. Goal is the whole new contract, nil
// when the request carries none.
type AmendShow struct {
	AmendView
	Base     AmendSide     `json:"base"`
	Sections []SectionDiff `json:"sections"`
	Goal     *string       `json:"goal"`
	Markdown string        `json:"markdown"`
}

// sectionNames are the sections of a goal contract in its order: those a
// goal file is parsed into, and those a diff shows. OUTPUT is the closed
// four-value deliverable form (artifact, commit, branch, review); the SCOPE
// and MODE lines of older contracts are refused (contractSyntax).
var sectionNames = []string{"GOAL", "CONTEXT", "OUTPUT", "BOUNDARIES", "DONE WHEN"}

var sectionRe = regexp.MustCompile(`^(` + strings.Join(sectionNames, "|") + `):[ \t]?(.*)$`)

// contractText is the part of a goal file that is its contract, as
// make-goal's runner reads it (done_when.py contract_text): the first
// fenced text block when the file holds one, else the whole file. A later
// block (an example, a quoted old contract) is never the contract.
func contractText(raw string) string {
	if _, rest, ok := strings.Cut(raw, "```text\n"); ok {
		if block, _, ok := strings.Cut(rest, "```"); ok {
			return strings.Trim(block, "\n")
		}
	}
	return strings.Trim(raw, "\n")
}

// contractSections are the sections of a goal file's contract
// (contractText) by name: each header's line and those after it, up to
// the next header.
func contractSections(raw string) map[string]string {
	text := contractText(raw)
	out := map[string]string{}
	cur := ""
	var lines []string
	flush := func() {
		if cur != "" {
			out[cur] = strings.TrimRight(strings.Join(lines, "\n"), " \t\n")
		}
		cur, lines = "", nil
	}
	for _, line := range strings.Split(text, "\n") {
		if m := sectionRe.FindStringSubmatch(line); m != nil {
			flush()
			cur = m[1]
			if m[2] != "" {
				lines = append(lines, m[2])
			}
			continue
		}
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			flush()
			continue
		}
		if cur != "" {
			lines = append(lines, line)
		}
	}
	flush()
	return out
}

// OutputForms are the closed values of a contract's OUTPUT line.
var OutputForms = []string{"artifact", "commit", "branch", "review"}

// contractSyntax refuses a goal contract whose deliverable form is not
// OUTPUT: <artifact|commit|branch|review> [base <full-ref>]: the SCOPE: and
// MODE: lines of older contracts are gone (SCOPE: propose|land is OUTPUT:
// review|branch|commit), an unknown form is refused, and OUTPUT: artifact
// carries no base.
func contractSyntax(goal string) error {
	text := contractText(goal)
	for _, line := range strings.Split(text, "\n") {
		t := strings.TrimSpace(line)
		for _, old := range []string{"SCOPE:", "MODE:"} {
			if strings.HasPrefix(t, old) {
				return fmt.Errorf("%w: the contract has a %s line; a contract declares its deliverable as OUTPUT: <artifact|commit|branch|review> [base <full-ref>] now", ErrUsage, strings.TrimSuffix(old, ":"))
			}
		}
	}
	out := strings.TrimSpace(contractSections(goal)["OUTPUT"])
	if out == "" {
		return nil
	}
	fields := strings.Fields(out)
	if !slices.Contains(OutputForms, fields[0]) {
		return fmt.Errorf("%w: OUTPUT: %q: a contract's deliverable is one of %s", ErrUsage, fields[0], strings.Join(OutputForms, ", "))
	}
	rest := fields[1:]
	if len(rest) == 0 {
		return nil
	}
	if rest[0] != "base" || len(rest) != 2 {
		return fmt.Errorf("%w: OUTPUT: %s: the only option after the form is `base <full-ref>`", ErrUsage, out)
	}
	if fields[0] == "artifact" {
		return fmt.Errorf("%w: OUTPUT: artifact writes no git ref, so it names no base", ErrUsage)
	}
	if err := delivery.ValidateFullRef(rest[1]); err != nil {
		return fmt.Errorf("%w: OUTPUT: %s: base names a full ref (refs/heads/main), not %q: %v", ErrUsage, out, rest[1], err)
	}
	return nil
}

// ShowAmendment shows the amendment am of the Operator's Hub with its diff.
func (e Env) ShowAmendment(getenv func(string) string, hub, am string) (AmendShow, error) {
	op, err := e.ResolveOperator(getenv)
	if err != nil {
		return AmendShow{}, err
	}
	scope, err := e.amendScope(op, hub)
	if err != nil {
		return AmendShow{}, err
	}
	a, err := e.amendment(scope.hubDir, am)
	if err != nil {
		return AmendShow{}, err
	}
	v, err := e.amendView(a)
	if err != nil {
		return AmendShow{}, err
	}
	chain, err := e.grantChain(a.SessionID)
	if err != nil {
		return AmendShow{}, err
	}
	out := AmendShow{AmendView: v, Base: AmendSide{Revision: a.BaseRevision, Words: wordsOf(chain, a.BaseRevision)}}
	oldText := ""
	if path, sum := contractOf(chain, a.BaseRevision); path != "" {
		out.Base.Contract, out.Base.ContractSHA256 = &path, &sum
		if b, err := os.ReadFile(path); err == nil {
			oldText, out.Base.ContractSHA256OK = string(b), store.ContractDigest(b) == sum
		}
	}
	newText := oldText
	if a.ContractSHA256 != nil {
		b, err := os.ReadFile(e.Paths.AmendmentGoalPath(a.SessionID, a.HubDir, a.AmID))
		if err != nil {
			return out, fmt.Errorf("read the new contract of %s: %w", am, err)
		}
		if store.ContractDigest(b) != *a.ContractSHA256 {
			out.Intact = false
		}
		newText = string(b)
		out.Goal = &newText
	}
	olds, news := contractSections(oldText), contractSections(newText)
	for _, s := range sectionNames {
		out.Sections = append(out.Sections, SectionDiff{Section: s, Old: olds[s], New: news[s], Changed: olds[s] != news[s]})
	}
	out.Markdown = amendMarkdown(out)
	return out, nil
}

// amendMarkdown is s for a person to read before approving: what changes,
// every DONE WHEN command in full, the releases, the words, and how to
// approve exactly this proposal.
func amendMarkdown(s AmendShow) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# %s for Epic %s: %s\n\n", s.AmID, s.SessionID, s.State)
	fmt.Fprintf(&b, "- base: r%d\n- proposed_by: %s (%s) at %s\n- proposal_sha256: %s\n", s.BaseRevision, s.ProposedBy,
		core.GrantRelayer(s.ProposedRole), s.ProposedAt.UTC().Format(time.RFC3339), s.ProposalSHA256)
	if !s.Intact {
		b.WriteString("- WARNING: the proposal no longer matches its proposal_sha256; do not approve it\n")
	}
	if s.Revision > 0 {
		fmt.Fprintf(&b, "- revision: r%d\n", s.Revision)
	}
	if s.Reason != "" {
		fmt.Fprintf(&b, "- reason: %s\n", s.Reason)
	}
	b.WriteString("\n## Words\n\n")
	quote(&b, s.Words, "(none)")
	b.WriteString("\n## Releases\n\n")
	if len(s.Releases) == 0 {
		b.WriteString("(none)\n")
	}
	for _, r := range s.Releases {
		fmt.Fprintf(&b, "- %s = %s\n", r.Item, r.Target)
	}
	b.WriteString("\n## Contract\n\n")
	if s.Goal == nil {
		b.WriteString("(unchanged: the revision keeps r" + strconv.Itoa(s.BaseRevision) + "'s contract)\n")
	}
	for _, d := range s.Sections {
		switch {
		case d.Changed:
			fmt.Fprintf(&b, "### %s (changed)\n\nOld:\n\n%s\n\nNew:\n\n%s\n\n", d.Section, fenced(d.Old), fenced(d.New))
		case d.Section == "DONE WHEN":
			fmt.Fprintf(&b, "### DONE WHEN (unchanged)\n\n%s\n\n", fenced(d.New))
		}
	}
	if s.State == store.AmendProposed {
		fmt.Fprintf(&b, "The control plane amends on the user's words with: corex epic amend %s --base-revision %d --asked \"<the user's words>\" (the request is decided by that revision; it grants nothing)\n", s.SessionID, s.BaseRevision)
	}
	return b.String()
}

func quote(b *strings.Builder, text, none string) {
	if strings.TrimSpace(text) == "" {
		b.WriteString(none + "\n")
		return
	}
	for _, line := range strings.Split(text, "\n") {
		b.WriteString(strings.TrimRight("> "+line, " ") + "\n")
	}
}

func fenced(s string) string {
	if s == "" {
		return "(none)"
	}
	return "```text\n" + s + "\n```"
}

// LeadNotice is what became of the notice to the Epic's lead: sent, or
// why not (no_live_lead, not_linked, or the send's error). A notice not
// sent leaves the revision standing: the lead reads it on revive.
type LeadNotice struct {
	Sent   bool        `json:"sent"`
	Lead   core.Handle `json:"lead,omitempty"`
	MsgID  string      `json:"msg_id,omitempty"`
	Reason string      `json:"reason,omitempty"`
}

// receiptOf is the receipt of revision k of chain.
func (e Env) receiptOf(chain store.GrantChain, k int, replayed bool, res AmendResult) (AmendResult, error) {
	link := chain.Links[k-1]
	res = fillReceipt(res, *link.Rec, e.Paths.RevisionMarkdownPath(chain.SessionID, k), link.SHA256)
	res.Replayed = replayed
	if res.Voided == nil {
		res.Voided = []string{}
	}
	return res, nil
}

func fillReceipt(res AmendResult, rec store.Revision, grantPath, sum string) AmendResult {
	p := rec.Proposal
	res.BaseRevision, res.BaseGrantSHA256 = rec.Supersedes.Revision, rec.Supersedes.SHA256
	res.Revision, res.GrantPath, res.GrantSHA256, res.Contract, res.ContractSHA256 = rec.Revision, grantPath, sum, rec.Contract, rec.ContractSHA256
	res.ProposalSHA256, res.RelayedBy, res.RelayedRole, res.RelayedAt, res.Words, res.Releases = p.ProposalSHA256, p.ProposedBy, p.ProposedRole, p.ProposedAt, p.Words, p.Releases
	res.AmendedAt = rec.At()
	if ap := rec.Approval; ap != nil {
		res.AmID, res.ApprovedVia, res.ApprovedBy, res.ApprovedWords = p.AmID, ap.ApprovedVia, ap.ApprovedBy, ap.ApprovedWords
	}
	return res
}

// voidAmendment records a void for reason, unless the request has become
// something already: a recorded outcome stands, and a verified revision after
// the request's base decides it (approved or void stale_base) rather than
// reason. changed says this call recorded what was not recorded yet.
func (e Env) voidAmendment(ctx context.Context, chain store.GrantChain, hasChain bool, a store.Amendment, reason string) (bool, error) {
	d, err := e.requestDecision(chain, hasChain, a)
	if err != nil {
		return false, err
	}
	if d.state != store.AmendProposed {
		return e.settleRequest(ctx, chain, hasChain, a)
	}
	if _, err := e.Store.PutAmendOutcome(a.SessionID, a.HubDir, a.AmID, store.AmendOutcome{State: store.AmendVoid, At: e.Now(), Reason: reason}); err != nil {
		return false, err
	}
	_, _, err = e.noteAmendment(ctx, a, store.AmendVoid, 0, adapterHandle, reason)
	return true, err
}

// brokenLinks says which links of chain do not hold, and why.
func brokenLinks(chain store.GrantChain) string {
	var out []string
	for _, l := range chain.Links {
		if !l.OK {
			out = append(out, fmt.Sprintf("r%d: %s", l.Revision, l.Note))
		}
	}
	return strings.Join(out, "; ")
}

// adapterHandle is who an entry the adapter keeps on its own is by.
const adapterHandle core.Handle = "corex"

// VoidPending voids every pending proposal of the Epic session, through
// any Hub, for reason (epic_closed when it closes), and returns those this
// run voided. The caller holds LockEpicLifecycle.
func (e Env) VoidPending(ctx context.Context, session, reason string) ([]string, error) {
	all, err := e.Store.Amendments(session)
	if err != nil {
		return nil, err
	}
	chain, hasChain, err := e.Store.GrantChain(session)
	if err != nil {
		return nil, err
	}
	voided := []string{}
	for _, a := range all {
		changed, err := e.voidAmendment(ctx, chain, hasChain, a, reason)
		if err != nil {
			return voided, err
		}
		if changed {
			voided = append(voided, a.AmID)
		}
	}
	return voided, nil
}

// AmendDropResult is a proposal dropped (Changed false when it was dropped
// already).
type AmendDropResult struct {
	AmID      string `json:"am_id"`
	SessionID string `json:"session_id"`
	Hub       string `json:"hub"`
	State     string `json:"state"`
	Changed   bool   `json:"changed"`
	DryRun    bool   `json:"dry_run,omitempty"`
}

// DropAmendment drops the pending amendment am of the Operator's Hub:
// removing authority needs no approver. One approved or void is a
// conflict; one dropped already is changed false.
func (e Env) DropAmendment(ctx context.Context, getenv func(string) string, hub, am string, dryRun bool) (AmendDropResult, error) {
	op, err := e.ResolveOperator(getenv)
	if err != nil {
		return AmendDropResult{}, err
	}
	scope, err := e.amendScope(op, hub)
	if err != nil {
		return AmendDropResult{}, err
	}
	a, err := e.amendment(scope.hubDir, am)
	if err != nil {
		return AmendDropResult{}, err
	}
	res := AmendDropResult{AmID: a.AmID, SessionID: a.SessionID, Hub: a.HubDir, State: store.AmendDropped, DryRun: dryRun}
	unlock, err := e.Store.LockEpicLifecycle(ctx)
	if err != nil {
		return res, err
	}
	defer unlock()
	v, err := e.amendView(a)
	if err != nil {
		return res, err
	}
	switch v.State {
	case store.AmendDropped:
		if !dryRun {
			_, _, err = e.noteAmendment(ctx, a, store.AmendDropped, 0, op.By(), "")
		}
		return res, err
	case store.AmendApproved:
		return res, refusal(fault.Conflict, "amend_approved", "%s is approved already (r%d): a revision stands; propose another amendment to change it", am, v.Revision)
	case store.AmendVoid:
		return res, refusal(fault.Conflict, "amend_void", "%s is void (%s)", am, v.Reason)
	}
	res.Changed = true
	if dryRun {
		return res, nil
	}
	if _, err := e.Store.PutAmendOutcome(a.SessionID, a.HubDir, a.AmID, store.AmendOutcome{State: store.AmendDropped, At: e.Now(), By: op.By()}); err != nil {
		return res, err
	}
	_, _, err = e.noteAmendment(ctx, a, store.AmendDropped, 0, op.By(), "")
	return res, err
}

// noteAmendment keeps the amendment a's state in its Hub's inbox, once
// (amendment:<session>:<am-N>:<state>), and returns the entry.
// appendAmendmentInbox keeps the state of request a in its Hub's inbox, once
// (the dedupe key names the request and the state): the row alone, with no
// projection of Epic state, so recovery can write the row for every request
// it settled and project once after.
func (e Env) appendAmendmentInbox(ctx context.Context, a store.Amendment, state string, revision int, by core.Handle, reason string) (*store.HubInboxEntry, bool, error) {
	key, err := e.epicHub(a.SessionID)
	if err != nil {
		return nil, false, err
	}
	if key == "" || key.Dir() != a.HubDir {
		key = core.NewHubKey("", a.HubDir)
	}
	seq, err := e.latestHandBackSeq(a.SessionID)
	if err != nil {
		return nil, false, err
	}
	var body string
	switch state {
	case store.AmendProposed:
		body = amendSummary(a)
	case store.AmendApproved:
		body = fmt.Sprintf("%s approved: the grant of %s is r%d now", a.AmID, a.SessionID, revision)
	case store.AmendVoid:
		body = fmt.Sprintf("%s is void (%s)", a.AmID, reason)
	case store.AmendDropped:
		body = fmt.Sprintf("%s dropped by %s", a.AmID, by)
	}
	x, added, err := e.Store.AppendHubInbox(ctx, a.HubDir, store.HubInboxEntry{Epic: a.SessionID, HubKey: key, Kind: store.InboxAmendment,
		Subject: a.AmID + " " + state, Body: body, By: by, HandBackSeq: seq, AmendID: a.AmID, AmendState: state, GrantRevision: revision,
		DedupeKey: "amendment:" + a.SessionID + ":" + a.AmID + ":" + state}, e.Now())
	if err != nil {
		return nil, false, fmt.Errorf("keep %s %s in the Hub's inbox: %w", a.AmID, state, err)
	}
	return &x, added, nil
}

// noteAmendment keeps the state of request a in the Hub's inbox, once, and
// projects the Epic's state: the command paths' way of recording a state it
// knows itself.
func (e Env) noteAmendment(ctx context.Context, a store.Amendment, state string, revision int, by core.Handle, reason string) (*store.HubInboxEntry, bool, error) {
	x, added, err := e.appendAmendmentInbox(ctx, a, state, revision, by, reason)
	if err != nil {
		return nil, false, err
	}
	if err := e.reconcileAmendmentsLocked(ctx, a.SessionID, e.Now(), false); err != nil {
		return x, added, fmt.Errorf("project %s %s to Epic state: %w", a.AmID, state, err)
	}
	return x, added, nil
}

// noteRevision keeps the control plane's revision k of a's Epic in the Hub's
// inbox as an external input to the Epic (kind amendment, state approved, no
// am-N), once: amendment:<session>:r<k>:approved. A hand-back or a stop gate
// waiting on the user is answered by it, and the lead's notice travels under
// it.
func (e Env) noteRevision(ctx context.Context, a store.Amendment, k int) (*store.HubInboxEntry, error) {
	key, err := e.epicHub(a.SessionID)
	if err != nil {
		return nil, err
	}
	if key == "" || key.Dir() != a.HubDir {
		key = core.NewHubKey("", a.HubDir)
	}
	seq, err := e.latestHandBackSeq(a.SessionID)
	if err != nil {
		return nil, err
	}
	rev := strconv.Itoa(k)
	body := fmt.Sprintf("r%s of %s approved: the control plane amended the grant on the user's words (%s)", rev, a.SessionID, amendSummary(a))
	x, _, err := e.Store.AppendHubInbox(ctx, a.HubDir, store.HubInboxEntry{Epic: a.SessionID, HubKey: key, Kind: store.InboxAmendment,
		Subject: "r" + rev + " " + store.AmendApproved, Body: body, By: a.ProposedBy, HandBackSeq: seq, AmendState: store.AmendApproved, GrantRevision: k,
		DedupeKey: "amendment:" + a.SessionID + ":r" + rev + ":approved"}, e.Now())
	if err != nil {
		return nil, fmt.Errorf("keep r%s of %s in the Hub's inbox: %w", rev, a.SessionID, err)
	}
	return &x, nil
}

// amendSummary is one line saying what a proposes.
func amendSummary(a store.Amendment) string {
	var parts []string
	if a.ContractSHA256 != nil {
		src := "a piped contract"
		if a.SourceGoalPath != nil {
			src = filepath.Base(*a.SourceGoalPath)
		}
		parts = append(parts, "a new contract ("+src+")")
	}
	if n := len(a.Releases); n > 0 {
		parts = append(parts, fmt.Sprintf("%d release(s): %s", n, a.Releases[0].Item))
	}
	if w := summaryLine(a.Words); w != "" {
		parts = append(parts, "words: "+w)
	}
	return fmt.Sprintf("%s on r%d of %s: %s", a.AmID, a.BaseRevision, a.SessionID, strings.Join(parts, "; "))
}

// noticeRevision mails the Epic's live lead, in its own name, a pointer to
// the grant head under the Hub link it travels (the Operator's relay,
// hub:<seq> of the revision's inbox entry). The message is a pointer to the
// head as it stands when the lead reads it, never an instruction to use the
// revision that triggered it: a notice that lands after a later revision is
// still true. A revision's notice is delivered once: the record of its
// delivery carries the token the message carries, the sent box is searched
// for it when the sender does not know whether amq took the message, and a
// lock on the record keeps two senders from both mailing it. A lead that is
// gone reads the head on revive.
func (e Env) noticeRevision(ctx context.Context, res AmendResult) LeadNotice {
	// The head is read first, without the notice lock: a replay of a revision
	// the grant has moved past tells the lead nothing.
	chain, err := e.grantChain(res.SessionID)
	if err != nil {
		return LeadNotice{Reason: err.Error()}
	}
	if chain.Head().Revision != res.Revision {
		return LeadNotice{Reason: "superseded"}
	}
	links, err := e.linksToEpic(res.SessionID)
	if err != nil {
		return LeadNotice{Reason: err.Error()}
	}
	i := slices.IndexFunc(links, func(l core.Link) bool { return l.Hub != "" && l.Hub.Dir() == res.Hub })
	if i < 0 {
		return LeadNotice{Reason: "not_linked"}
	}
	link := links[i]
	lead, err := e.liveLead(link.Epic)
	if err != nil {
		return LeadNotice{Reason: "no_live_lead"}
	}
	n := e.deliverGrantNotice(ctx, res, lead, link)
	if !n.Sent {
		return n
	}
	if err := e.ensureWaker(ctx, lead); err != nil {
		fmt.Fprintf(Diagnostics, "notice r%d to %s: the waker: %v\n", res.Revision, lead.Handle, err)
	}
	return n
}

// noticeDelivered looks for the message that carries the delivery token in
// every box of the lead h's own: the notice is addressed to the lead by the
// lead, so the recipient's inbox and the sender's outbox are the same
// mailbox, and amq may deliver into the inbox before it writes the outbox
// copy or reports an id. It answers the id amq gave the message, found; and
// whether the mailbox could not be read: an absence that cannot be
// established is no proof that nothing was delivered, so a caller does not
// send again on it.
func (e Env) noticeDelivered(h core.Handle, token string) (id string, found, uncertain bool) {
	if h == "" || token == "" {
		return "", false, false
	}
	root := e.Paths.Root()
	for _, box := range []amq.Box{amq.BoxUnread, amq.BoxDrained, amq.BoxSent, amq.BoxDLQNew, amq.BoxDLQCur} {
		ids, err := amq.IDs(root, string(h), box)
		if err != nil {
			uncertain = true
			continue
		}
		for _, mid := range ids {
			var hdr amq.Header
			if box == amq.BoxDLQNew || box == amq.BoxDLQCur {
				hdr, err = amq.ReadDLQHeader(root, string(h), box, mid)
			} else {
				hdr, err = amq.ReadHeader(root, string(h), box, mid)
			}
			if err != nil {
				if !errors.Is(err, fs.ErrNotExist) {
					uncertain = true
				}
				continue
			}
			if core.Handle(hdr.From) != h {
				continue
			}
			var dc deliveryContext
			if hdr.ContextOf(deliveryContextKey, &dc) && dc.Token == token {
				return cmp.Or(hdr.ID, mid), true, false
			}
		}
	}
	return "", false, uncertain
}

// deliverGrantNotice is noticeRevision's delivery under LockGrantNotice,
// after the head and the lead were read: the record of the revision's
// notice, the message under the revision's delivery token, and the id amq
// gave it. The lock is let go before anything else is taken.
func (e Env) deliverGrantNotice(ctx context.Context, res AmendResult, lead agent, link core.Link) LeadNotice {
	n := LeadNotice{Lead: lead.Handle}
	unlock, err := e.Store.LockGrantNotice(ctx, res.SessionID, res.Revision)
	if err != nil {
		n.Reason = err.Error()
		return n
	}
	defer unlock()
	rec, kept, err := e.Store.GrantNotice(res.SessionID, res.Revision)
	if err != nil {
		n.Reason = err.Error()
		return n
	}
	if kept && rec.MsgID != "" {
		return LeadNotice{Sent: true, Lead: rec.Lead, MsgID: rec.MsgID}
	}
	if !kept {
		token, terr := newToken()
		if terr != nil {
			n.Reason = terr.Error()
			return n
		}
		rec = store.GrantNotice{Revision: res.Revision, Lead: lead.Handle, Token: token, At: e.Now()}
		if perr := e.Store.PutGrantNotice(res.SessionID, rec); perr != nil {
			n.Reason = perr.Error()
			return n
		}
	} else if id, found, uncertain := e.noticeDelivered(rec.Lead, rec.Token); found {
		rec.MsgID = id
		if perr := e.Store.PutGrantNotice(res.SessionID, rec); perr != nil {
			fmt.Fprintf(Diagnostics, "notice r%d to %s: its record: %v\n", res.Revision, rec.Lead, perr)
		}
		return LeadNotice{Sent: true, Lead: rec.Lead, MsgID: id}
	} else if uncertain {
		// The mailbox cannot say whether the message went: it is not sent
		// again on that answer, and the record keeps its token for the next
		// look.
		n.Reason = "the delivery of r" + strconv.Itoa(res.Revision) + " cannot be established: its message is not found, and the mailbox cannot be read"
		return n
	}
	key := "amendment:" + res.SessionID + ":r" + strconv.Itoa(res.Revision) + ":approved"
	if res.AmID != "" {
		key = "amendment:" + res.SessionID + ":" + res.AmID + ":" + store.AmendApproved
	}
	x, ok, err := e.Store.HubInboxByKey(res.Hub, key)
	if err != nil || !ok {
		n.Reason = "the amendment's inbox entry cannot be read"
		return n
	}
	control := "hub:" + strconv.FormatInt(x.Seq, 10)
	rc, err := json.Marshal(map[string]any{relayContextKey: relayContext{Hub: res.Hub, Seq: x.Seq},
		deliveryContextKey: deliveryContext{Token: rec.Token}})
	if err != nil {
		n.Reason = err.Error()
		return n
	}
	what := "amended by the control plane"
	if res.RelayedBy != "" && res.RelayedBy != core.UserHandle {
		what += " on the words " + string(res.RelayedBy) + " relayed"
	}
	if res.AmID != "" {
		what = "approved via " + res.ApprovedVia
		if res.ApprovedBy != nil {
			what += " by " + string(*res.ApprovedBy)
		}
	}
	body := fmt.Sprintf("The grant of this Epic was amended (r%d or later; %s). This notice is a pointer and grants nothing: "+
		"read the current head with `corex epic grant` (chain_ok and, for a contract, contract_sha256_ok must be true), "+
		"run the head's contract, apply it from your next Checkpoint, and declare the head's revision on your hand-back "+
		"with --grant-revision.", res.Revision, what)
	subject := fmt.Sprintf("grant r%d or later: %s", res.Revision, cmpOr(summaryLine(res.Words), cmpOr(res.AmID, "control plane")))
	args := []string{"--allow-self", "--labels", amq.SystemLabel, "--thread", "hub/" + strings.TrimPrefix(res.SessionID, "session:") + "/grant",
		"--subject", subject, "--body", body}
	sent, _, err := e.post(ctx, Outgoing{From: lead.Handle, To: []core.Handle{lead.Handle}, Check: true, Context: rc,
		Op: core.Operation{Kind: core.OpOperatorRelay, ControlRequestID: control, System: true, Hub: link.Hub}, Args: args})
	if sent.ID == "" {
		// amq may have delivered before it failed, or before it wrote its
		// outbox copy: the message the token names in the lead's mailbox is
		// this delivery, wherever it is now.
		id, found, uncertain := e.noticeDelivered(rec.Lead, rec.Token)
		if found {
			sent.ID = id
		} else {
			if err == nil {
				err = errors.New("amq returned no message id")
			}
			if uncertain {
				err = fmt.Errorf("%w; the message is not found, and the mailbox cannot be read, so whether it was delivered is not known", err)
			}
			n.Reason = err.Error()
			return n
		}
	}
	rec.MsgID = sent.ID
	if perr := e.Store.PutGrantNotice(res.SessionID, rec); perr != nil {
		fmt.Fprintf(Diagnostics, "notice r%d to %s: its record: %v\n", res.Revision, rec.Lead, perr)
	}
	n.Sent, n.MsgID = true, sent.ID
	return n
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func ptrOr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
