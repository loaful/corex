package delivery

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"time"
)

// Publisher decides and performs one grant-bound publication against a git
// remote and appends one receipt per completed publication.
type Publisher struct {
	Git Git
	Now func() time.Time
}

// NewPublisher returns a Publisher backed by the local git CLI and UTC clock.
func NewPublisher() Publisher {
	return Publisher{
		Git: GitCLI{},
		Now: time.Now,
	}
}

func (p Publisher) git() Git {
	if p.Git != nil {
		return p.Git
	}
	return GitCLI{}
}

func (p Publisher) now() time.Time {
	if p.Now != nil {
		return p.Now().UTC()
	}
	return time.Now().UTC()
}

// Publish evaluates allowance, idempotency, ancestry, preexisting-commit, and
// expected-old invariants before pushing req.Reviewed to req.TargetRef.
func (p Publisher) Publish(ctx context.Context, req Request) Result {
	g := p.git()

	// 1. Validate boundary inputs before touching the remote or disk.
	if strings.TrimSpace(req.Repo) == "" {
		return failResult(req, "missing repository path")
	}
	if strings.TrimSpace(req.Remote) == "" {
		return failResult(req, "missing remote")
	}
	if strings.TrimSpace(req.OpID) == "" {
		return failResult(req, "missing op_id")
	}
	if strings.TrimSpace(req.ReceiptsPath) == "" {
		return failResult(req, "missing receipts path")
	}

	reviewed, err := validateOID(req.Reviewed)
	if err != nil {
		return refuseResult(req, req.Allowance, "", req.Reviewed, err.Error())
	}
	if err := validateFullRef(req.TargetRef); err != nil {
		return refuseResult(req, req.Allowance, "", reviewed, err.Error())
	}

	allowance, err := normalizeAllowance(req.Allowance)
	if err != nil {
		return refuseResult(req, req.Allowance, "", reviewed, err.Error())
	}

	// 2. Read existing receipts (unlocked pre-flight: zero files created on
	// refusal, conflict, already_done, or unreachable remote).
	rawReceipts, receipts, err := readReceiptsFile(req.ReceiptsPath)
	if err != nil {
		return failResultWithMeta(req, allowance, reviewed, err.Error())
	}
	if existing, ok := findReceiptByOpID(receipts, req.OpID); ok {
		return p.resolveExistingReceipt(ctx, g, req, allowance, reviewed, existing)
	}

	// 3. Enforce allowance ref coverage before touching the remote.
	isBase, refusal := checkAllowanceCovers(allowance, req.TargetRef)
	if refusal != "" {
		return refuseResult(req, allowance, "", reviewed, refusal)
	}

	// 4. Verify reviewed commit exists locally and, for land, is a merge whose
	// first parent is opened_base.
	parents, exists, err := g.CommitParents(ctx, req.Repo, reviewed)
	if err != nil {
		return failResultWithMeta(req, allowance, reviewed, err.Error())
	}
	if !exists {
		return refuseResult(req, allowance, "", reviewed, fmt.Sprintf("reviewed commit %s does not exist locally", reviewed))
	}
	if isBase {
		if len(parents) < 2 {
			return refuseResult(req, allowance, "", reviewed, fmt.Sprintf("land target %s requires a merge commit (found %d parent(s))", req.TargetRef, len(parents)))
		}
		if parents[0] != allowance.OpenedBase {
			return refuseResult(req, allowance, "", reviewed, fmt.Sprintf("land commit first parent %s does not match opened_base %s", parents[0], allowance.OpenedBase))
		}
	}

	// 5. Inspect remote refs and enforce expected-old, fast-forward, and
	// preexisting invariants before taking the receipts lock or writing.
	pre, res, stop := p.checkRemotePreconditions(ctx, g, req, allowance, reviewed, isBase, receipts)
	if stop {
		return res
	}

	// 6. Serialize the write phase on receiptsPath.lock; re-verify only if the
	// receipts ledger changed while we acquired the lock.
	unlock, err := lockReceipts(ctx, req.ReceiptsPath)
	if err != nil {
		return failResultWithMeta(req, allowance, reviewed, fmt.Sprintf("lock receipts: %v", err))
	}
	defer unlock()

	lockedRaw, lockedReceipts, err := readReceiptsFile(req.ReceiptsPath)
	if err != nil {
		return failResultWithMeta(req, allowance, reviewed, err.Error())
	}
	if !bytes.Equal(lockedRaw, rawReceipts) {
		if existing, ok := findReceiptByOpID(lockedReceipts, req.OpID); ok {
			return p.resolveExistingReceipt(ctx, g, req, allowance, reviewed, existing)
		}
		pre, res, stop = p.checkRemotePreconditions(ctx, g, req, allowance, reviewed, isBase, lockedReceipts)
		if stop {
			return res
		}
		rawReceipts = lockedRaw
	}

	// 7. If remote already holds reviewed (possible only for non-base propose
	// where every check above already passed), no push is required.
	if pre.remoteOld == reviewed {
		rec := p.newReceipt(req, allowance, pre.remoteOld, reviewed)
		if err := appendReceipt(req.ReceiptsPath, rawReceipts, rec); err != nil {
			return failResultWithMeta(req, allowance, reviewed, err.Error())
		}
		return publishedResult(rec, "remote ref already at reviewed commit")
	}

	// 8. Perform one non-force push and independently observe the remote ref to
	// reconcile lost replies and catch silent hook failures or unexpected moves.
	pushErr := g.Push(ctx, PushRequest{
		Repo:        req.Repo,
		Remote:      req.Remote,
		Commit:      reviewed,
		Ref:         req.TargetRef,
		ExpectedOld: pre.remoteOld,
	})

	afterRefs, obsErr := g.RemoteRefs(ctx, req.Repo, req.Remote, req.TargetRef)
	if obsErr != nil {
		reason := fmt.Sprintf("cannot observe remote ref after push attempt: %v", obsErr)
		if pushErr != nil {
			reason = fmt.Sprintf("push failed (%v) and remote ref could not be observed: %v", pushErr, obsErr)
		}
		return heldResult(req, allowance, pre.remoteOld, reviewed, reason)
	}
	after := afterRefs[req.TargetRef]

	switch {
	case after == reviewed:
		rec := p.newReceipt(req, allowance, pre.remoteOld, reviewed)
		if err := appendReceipt(req.ReceiptsPath, rawReceipts, rec); err != nil {
			return heldResult(req, allowance, pre.remoteOld, reviewed, fmt.Sprintf("remote updated to %s but receipt could not be persisted: %v", reviewed, err))
		}
		reason := ""
		if pushErr != nil {
			reason = "reconciled from remote after lost push reply"
		}
		return publishedResult(rec, reason)

	case after == pre.remoteOld:
		reason := "push reported success but remote ref did not change"
		if pushErr != nil {
			reason = fmt.Sprintf("push failed with no remote change: %v", pushErr)
		}
		return Result{
			Status:      StatusFailed,
			OpID:        req.OpID,
			GrantSHA256: allowance.GrantSHA256,
			Revision:    allowance.Revision,
			Ref:         req.TargetRef,
			Old:         pre.remoteOld,
			New:         reviewed,
			Reason:      reason,
		}

	default:
		reason := fmt.Sprintf("remote ref moved to unexpected commit %q (neither old %q nor new %q)", after, pre.remoteOld, reviewed)
		if pushErr != nil {
			reason = fmt.Sprintf("push failed (%v) and %s", pushErr, reason)
		}
		return heldResult(req, allowance, pre.remoteOld, reviewed, reason)
	}
}

type remotePrecondition struct {
	remoteOld string
}

func (p Publisher) checkRemotePreconditions(
	ctx context.Context,
	g Git,
	req Request,
	allowance Allowance,
	reviewed string,
	isBase bool,
	receipts []Receipt,
) (remotePrecondition, Result, bool) {
	queryRefs := []string{req.TargetRef}
	if allowance.Base != "" && allowance.Base != req.TargetRef {
		queryRefs = append(queryRefs, allowance.Base)
	}
	remoteRefs, err := g.RemoteRefs(ctx, req.Repo, req.Remote, queryRefs...)
	if err != nil {
		return remotePrecondition{}, failResultWithMeta(req, allowance, reviewed, err.Error()), true
	}

	remoteOld := remoteRefs[req.TargetRef]
	remoteBase := ""
	if allowance.Base != "" {
		remoteBase = remoteRefs[allowance.Base]
	}

	if isBase {
		if remoteOld != allowance.OpenedBase {
			return remotePrecondition{}, refuseResult(
				req, allowance, remoteOld, reviewed,
				fmt.Sprintf("remote base %s is at %q, expected opened_base %s", req.TargetRef, remoteOld, allowance.OpenedBase),
			), true
		}
	} else if remoteOld != "" && remoteOld != reviewed {
		ok, err := g.IsAncestor(ctx, req.Repo, remoteOld, reviewed)
		if err != nil {
			return remotePrecondition{}, failResultWithMeta(req, allowance, reviewed, err.Error()), true
		}
		if !ok {
			return remotePrecondition{}, refuseResult(
				req, allowance, remoteOld, reviewed,
				fmt.Sprintf("ref %s at %s is not an ancestor of %s (non-fast-forward refused)", req.TargetRef, remoteOld, reviewed),
			), true
		}
	}

	if len(allowance.Preexisting) > 0 {
		excludes := make([]string, 0, 2+len(receipts))
		if remoteOld != "" {
			excludes = append(excludes, remoteOld)
		}
		if remoteBase != "" {
			excludes = append(excludes, remoteBase)
		}
		excludes = append(excludes, sameGrantCoveredCommits(receipts, allowance)...)

		outgoing, err := g.OutgoingCommits(ctx, req.Repo, reviewed, excludes)
		if err != nil {
			return remotePrecondition{}, failResultWithMeta(req, allowance, reviewed, err.Error()), true
		}
		preSet := make(map[string]struct{}, len(allowance.Preexisting))
		for _, oid := range allowance.Preexisting {
			preSet[oid] = struct{}{}
		}
		for _, oid := range outgoing {
			if _, hit := preSet[oid]; hit {
				return remotePrecondition{}, refuseResult(
					req, allowance, remoteOld, reviewed,
					fmt.Sprintf("candidate carries preexisting unpublished commit %s", oid),
				), true
			}
		}
	}

	return remotePrecondition{remoteOld: remoteOld}, Result{}, false
}

func (p Publisher) resolveExistingReceipt(
	ctx context.Context,
	g Git,
	req Request,
	allowance Allowance,
	reviewed string,
	existing Receipt,
) Result {
	if !sameReceiptInput(existing, allowance.GrantSHA256, allowance.Revision, req.TargetRef, reviewed) {
		return Result{
			Status:      StatusConflict,
			OpID:        req.OpID,
			GrantSHA256: allowance.GrantSHA256,
			Revision:    allowance.Revision,
			Ref:         req.TargetRef,
			Old:         existing.Old,
			New:         reviewed,
			Reason:      fmt.Sprintf("op_id %q already recorded for (%s rev %d, %s -> %s)", req.OpID, existing.GrantSHA256, existing.Revision, existing.Ref, existing.New),
		}
	}

	remoteRefs, err := g.RemoteRefs(ctx, req.Repo, req.Remote, req.TargetRef)
	if err != nil {
		return heldResult(req, allowance, existing.Old, reviewed, fmt.Sprintf("receipt exists for op_id %q but remote could not be reached to confirm: %v", req.OpID, err))
	}
	remoteNow := remoteRefs[req.TargetRef]
	if remoteNow == existing.New {
		rCopy := existing
		return Result{
			Status:      StatusAlreadyDone,
			OpID:        existing.OpID,
			GrantSHA256: existing.GrantSHA256,
			Revision:    existing.Revision,
			Ref:         existing.Ref,
			Old:         existing.Old,
			New:         existing.New,
			Receipt:     &rCopy,
		}
	}
	if remoteNow != "" {
		anc, ancErr := g.IsAncestor(ctx, req.Repo, existing.New, remoteNow)
		if ancErr == nil && anc {
			rCopy := existing
			return Result{
				Status:      StatusAlreadyDone,
				OpID:        existing.OpID,
				GrantSHA256: existing.GrantSHA256,
				Revision:    existing.Revision,
				Ref:         existing.Ref,
				Old:         existing.Old,
				New:         existing.New,
				Reason:      fmt.Sprintf("confirmed on remote (ref has since advanced to %s)", remoteNow),
				Receipt:     &rCopy,
			}
		}
	}
	return heldResult(
		req, allowance, existing.Old, reviewed,
		fmt.Sprintf("receipt exists for op_id %q expecting %s on %s, but remote has %q", req.OpID, existing.New, req.TargetRef, remoteNow),
	)
}

func (p Publisher) newReceipt(req Request, a Allowance, oldOID, newOID string) Receipt {
	return Receipt{
		OpID:        req.OpID,
		GrantSHA256: a.GrantSHA256,
		Revision:    a.Revision,
		Ref:         req.TargetRef,
		Old:         oldOID,
		New:         newOID,
		Time:        p.now(),
	}
}

func publishedResult(r Receipt, reason string) Result {
	rCopy := r
	return Result{
		Status:      StatusPublished,
		OpID:        r.OpID,
		GrantSHA256: r.GrantSHA256,
		Revision:    r.Revision,
		Ref:         r.Ref,
		Old:         r.Old,
		New:         r.New,
		Reason:      reason,
		Receipt:     &rCopy,
	}
}

func refuseResult(req Request, a Allowance, oldOID, newOID, reason string) Result {
	return Result{
		Status:      StatusRefused,
		OpID:        req.OpID,
		GrantSHA256: a.GrantSHA256,
		Revision:    a.Revision,
		Ref:         req.TargetRef,
		Old:         oldOID,
		New:         newOID,
		Reason:      reason,
	}
}

func heldResult(req Request, a Allowance, oldOID, newOID, reason string) Result {
	return Result{
		Status:      StatusHeld,
		OpID:        req.OpID,
		GrantSHA256: a.GrantSHA256,
		Revision:    a.Revision,
		Ref:         req.TargetRef,
		Old:         oldOID,
		New:         newOID,
		Reason:      reason,
	}
}

func failResult(req Request, reason string) Result {
	return Result{
		Status: StatusFailed,
		OpID:   req.OpID,
		Ref:    req.TargetRef,
		New:    req.Reviewed,
		Reason: reason,
	}
}

func failResultWithMeta(req Request, a Allowance, reviewed, reason string) Result {
	return Result{
		Status:      StatusFailed,
		OpID:        req.OpID,
		GrantSHA256: a.GrantSHA256,
		Revision:    a.Revision,
		Ref:         req.TargetRef,
		New:         reviewed,
		Reason:      reason,
	}
}
