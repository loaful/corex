package delivery

import (
	"bytes"
	"context"
	"errors"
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
// expected-old invariants before atomically updating req.TargetRef to
// req.Reviewed without force.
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

	// 2. Unlocked pre-flight read of completed receipts and unresolved attempts
	// (creates zero files on refusal, conflict, already_done, or unreachable remote).
	rawReceipts, receipts, err := readReceiptsFile(req.ReceiptsPath)
	if err != nil {
		return failResultWithMeta(req, allowance, reviewed, err.Error())
	}
	attempts, err := readAttemptsFile(req.ReceiptsPath)
	if err != nil {
		return heldResult(req, allowance, "", reviewed, err.Error())
	}
	if existing, ok := findReceiptByOpID(receipts, req.OpID); ok {
		return p.resolveExistingReceipt(ctx, g, req, allowance, reviewed, existing, nil)
	}
	if _, pending := attempts[req.OpID]; pending {
		res, settled := p.resolvePendingOpLocked(ctx, g, req, allowance, reviewed)
		if settled {
			return res
		}
		// Previous in-flight op failed cleanly with no change and cleared its attempt.
		rawReceipts, receipts, err = readReceiptsFile(req.ReceiptsPath)
		if err != nil {
			return failResultWithMeta(req, allowance, reviewed, err.Error())
		}
	}

	// 3. Enforce allowance ref coverage before touching the remote.
	isBase, refusal := checkAllowanceCovers(allowance, req.TargetRef)
	if refusal != "" {
		return refuseResult(req, allowance, "", reviewed, refusal)
	}

	// 4. Verify reviewed commit exists locally (unmodified object graph) and,
	// for land, is a merge whose first parent is opened_base.
	parents, exists, err := g.CommitParents(ctx, req.Repo, reviewed)
	if err != nil {
		if errors.Is(err, ErrGraphOverride) {
			return refuseResult(req, allowance, "", reviewed, err.Error())
		}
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

	// 5. Resolve one canonical destination endpoint used for both observation
	// and publication, then check remote preconditions before acquiring the lock.
	endpoint, err := g.ResolveRemote(ctx, req.Repo, req.Remote)
	if err != nil {
		return classifyResolveError(req, allowance, reviewed, err)
	}
	pre, res, stop := p.checkRemotePreconditions(ctx, g, req, endpoint, allowance, reviewed, isBase, receipts)
	if stop {
		// If a concurrent same-op publication is in-flight (attempt file exists)
		// or just committed its receipt while our unlocked preflight ran, let it
		// settle under lock before returning a remote-state refusal (e.g. concurrent land).
		if res.Status == StatusRefused {
			if settledRes, ok := p.checkConcurrentSameOp(ctx, g, req, endpoint, allowance, reviewed); ok {
				return settledRes
			}
		}
		return res
	}

	// 6. Serialize the write phase on receiptsPath.lock; re-verify receipts,
	// unresolved attempts, and (when receipts changed) remote preconditions.
	unlock, err := lockReceipts(ctx, req.ReceiptsPath)
	if err != nil {
		return failResultWithMeta(req, allowance, reviewed, fmt.Sprintf("lock receipts: %v", err))
	}
	defer unlock()

	lockedRaw, lockedReceipts, err := readReceiptsFile(req.ReceiptsPath)
	if err != nil {
		return failResultWithMeta(req, allowance, reviewed, err.Error())
	}
	lockedAttempts, err := readAttemptsFile(req.ReceiptsPath)
	if err != nil {
		return heldResult(req, allowance, pre.remoteOld, reviewed, err.Error())
	}
	if existing, ok := findReceiptByOpID(lockedReceipts, req.OpID); ok {
		return p.resolveExistingReceipt(ctx, g, req, allowance, reviewed, existing, &endpoint)
	}
	if att, ok := lockedAttempts[req.OpID]; ok {
		return p.resolveUnresolvedAttemptLocked(ctx, g, req, allowance, reviewed, att, &endpoint, lockedRaw, lockedAttempts)
	}
	if !bytes.Equal(lockedRaw, rawReceipts) {
		pre, res, stop = p.checkRemotePreconditions(ctx, g, req, endpoint, allowance, reviewed, isBase, lockedReceipts)
		if stop {
			return res
		}
		rawReceipts = lockedRaw
	}

	// 7. Record an unresolved attempt durably BEFORE dispatching Push so any
	// post-dispatch ambiguity (held) or concurrent same-op replay fences
	// duplicate dispatches and reconciles cleanly.
	lockedAttempts[req.OpID] = Attempt{
		OpID:        req.OpID,
		Remote:      endpoint.CanonicalID,
		GrantSHA256: allowance.GrantSHA256,
		Revision:    allowance.Revision,
		Ref:         req.TargetRef,
		Old:         pre.remoteOld,
		New:         reviewed,
		StartedAt:   p.now(),
	}
	if err := writeAttemptsFile(req.ReceiptsPath, lockedAttempts); err != nil {
		return failResultWithMeta(req, allowance, reviewed, err.Error())
	}

	// 8. Dispatch one atomic non-force ref transaction pinned to pre.remoteOld
	// and any base-exclusion verify predicates.
	pushErr := g.Push(ctx, PushRequest{
		Repo:        req.Repo,
		Endpoint:    endpoint,
		Commit:      reviewed,
		Ref:         req.TargetRef,
		ExpectedOld: pre.remoteOld,
		VerifyRefs:  pre.verifyRefs,
	})

	clearAttempt := func() error {
		delete(lockedAttempts, req.OpID)
		return writeAttemptsFile(req.ReceiptsPath, lockedAttempts)
	}

	// Known pre-commit rejections prove our transaction did not write, regardless
	// of what another writer may have installed concurrently or whether post-push
	// observation succeeds.
	if errors.Is(pushErr, ErrCASMismatch) || errors.Is(pushErr, ErrSymbolicRef) || errors.Is(pushErr, ErrGraphOverride) {
		if err := clearAttempt(); err != nil {
			return heldResult(req, allowance, pre.remoteOld, reviewed, fmt.Sprintf("update rejected before commit (%v) and attempt state could not be cleared: %v", pushErr, err))
		}
		return refuseResult(req, allowance, pre.remoteOld, reviewed, pushErr.Error())
	}

	// 9. Independently observe the remote ref and reconcile outcome.
	afterRefs, obsErr := g.RemoteRefs(ctx, req.Repo, endpoint, req.TargetRef)
	if obsErr != nil {
		reason := fmt.Sprintf("cannot observe remote ref after push attempt: %v", obsErr)
		if pushErr != nil {
			reason = fmt.Sprintf("push failed (%v) and remote ref could not be observed: %v", pushErr, obsErr)
		}
		return heldResult(req, allowance, pre.remoteOld, reviewed, reason)
	}
	after := afterRefs[req.TargetRef]

	switch {
	case pushErr != nil && after == pre.remoteOld:
		if err := clearAttempt(); err != nil {
			return heldResult(req, allowance, pre.remoteOld, reviewed, fmt.Sprintf("push failed with no remote change (%v) and attempt state could not be cleared: %v", pushErr, err))
		}
		return Result{
			Status:      StatusFailed,
			OpID:        req.OpID,
			GrantSHA256: allowance.GrantSHA256,
			Revision:    allowance.Revision,
			Ref:         req.TargetRef,
			Old:         pre.remoteOld,
			New:         reviewed,
			Reason:      fmt.Sprintf("push failed with no remote change: %v", pushErr),
		}

	case after == reviewed:
		rec := p.newReceipt(req, endpoint, allowance, pre.remoteOld, reviewed)
		if err := appendReceipt(req.ReceiptsPath, rawReceipts, rec); err != nil {
			// Remote updated but receipt failed to persist: keep unresolved attempt
			// on disk so the next call reconciles without pushing again.
			return heldResult(req, allowance, pre.remoteOld, reviewed, fmt.Sprintf("remote updated to %s but receipt could not be persisted: %v", reviewed, err))
		}
		_ = clearAttempt() // Receipt is already durable and takes precedence over attempts on future reads.
		reason := ""
		if pushErr != nil {
			reason = "reconciled from remote after lost push reply"
		}
		return publishedResult(rec, reason)

	case after == pre.remoteOld:
		if err := clearAttempt(); err != nil {
			return heldResult(req, allowance, pre.remoteOld, reviewed, fmt.Sprintf("remote ref did not change and attempt state could not be cleared: %v", err))
		}
		return Result{
			Status:      StatusFailed,
			OpID:        req.OpID,
			GrantSHA256: allowance.GrantSHA256,
			Revision:    allowance.Revision,
			Ref:         req.TargetRef,
			Old:         pre.remoteOld,
			New:         reviewed,
			Reason:      "push reported success but remote ref did not change",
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
	remoteOld  string
	verifyRefs map[string]string
}

func classifyResolveError(req Request, allowance Allowance, reviewed string, err error) Result {
	switch {
	case errors.Is(err, ErrSplitRemote), errors.Is(err, ErrGraphOverride):
		return refuseResult(req, allowance, "", reviewed, err.Error())
	case errors.Is(err, ErrUnsupportedTransport):
		return heldResult(req, allowance, "", reviewed, err.Error())
	default:
		return failResultWithMeta(req, allowance, reviewed, err.Error())
	}
}

func (p Publisher) checkConcurrentSameOp(
	ctx context.Context,
	g Git,
	req Request,
	endpoint RemoteEndpoint,
	allowance Allowance,
	reviewed string,
) (Result, bool) {
	if fileExists(attemptsFilePath(req.ReceiptsPath)) {
		unlock, err := lockReceipts(ctx, req.ReceiptsPath)
		if err != nil {
			return Result{}, false
		}
		defer unlock()

		lockedRaw, lockedReceipts, err := readReceiptsFile(req.ReceiptsPath)
		if err != nil {
			return failResultWithMeta(req, allowance, reviewed, err.Error()), true
		}
		lockedAttempts, err := readAttemptsFile(req.ReceiptsPath)
		if err != nil {
			return heldResult(req, allowance, "", reviewed, err.Error()), true
		}
		if existing, ok := findReceiptByOpID(lockedReceipts, req.OpID); ok {
			return p.resolveExistingReceipt(ctx, g, req, allowance, reviewed, existing, &endpoint), true
		}
		if att, ok := lockedAttempts[req.OpID]; ok {
			return p.resolveUnresolvedAttemptLocked(ctx, g, req, allowance, reviewed, att, &endpoint, lockedRaw, lockedAttempts), true
		}
		return Result{}, false
	}

	_, latestReceipts, err := readReceiptsFile(req.ReceiptsPath)
	if err == nil {
		if existing, ok := findReceiptByOpID(latestReceipts, req.OpID); ok {
			return p.resolveExistingReceipt(ctx, g, req, allowance, reviewed, existing, &endpoint), true
		}
	}
	return Result{}, false
}

func (p Publisher) resolvePendingOpLocked(
	ctx context.Context,
	g Git,
	req Request,
	allowance Allowance,
	reviewed string,
) (Result, bool) {
	unlock, err := lockReceipts(ctx, req.ReceiptsPath)
	if err != nil {
		return failResultWithMeta(req, allowance, reviewed, fmt.Sprintf("lock receipts: %v", err)), true
	}
	defer unlock()

	lockedRaw, lockedReceipts, err := readReceiptsFile(req.ReceiptsPath)
	if err != nil {
		return failResultWithMeta(req, allowance, reviewed, err.Error()), true
	}
	lockedAttempts, err := readAttemptsFile(req.ReceiptsPath)
	if err != nil {
		return heldResult(req, allowance, "", reviewed, err.Error()), true
	}
	if existing, ok := findReceiptByOpID(lockedReceipts, req.OpID); ok {
		return p.resolveExistingReceipt(ctx, g, req, allowance, reviewed, existing, nil), true
	}
	if att, ok := lockedAttempts[req.OpID]; ok {
		return p.resolveUnresolvedAttemptLocked(ctx, g, req, allowance, reviewed, att, nil, lockedRaw, lockedAttempts), true
	}
	return Result{}, false
}

func (p Publisher) resolveUnresolvedAttemptLocked(
	ctx context.Context,
	g Git,
	req Request,
	allowance Allowance,
	reviewed string,
	att Attempt,
	resolvedEndpoint *RemoteEndpoint,
	lockedRaw []byte,
	lockedAttempts map[string]Attempt,
) Result {
	if !sameCoreInput(att.GrantSHA256, att.Revision, att.Ref, att.New, allowance.GrantSHA256, allowance.Revision, req.TargetRef, reviewed) {
		return Result{
			Status:      StatusConflict,
			OpID:        req.OpID,
			GrantSHA256: allowance.GrantSHA256,
			Revision:    allowance.Revision,
			Ref:         req.TargetRef,
			Old:         att.Old,
			New:         reviewed,
			Reason:      fmt.Sprintf("unresolved attempt for op_id %q exists with different input (%s rev %d, %s -> %s)", req.OpID, att.GrantSHA256, att.Revision, att.Ref, att.New),
		}
	}

	var endpoint RemoteEndpoint
	if resolvedEndpoint != nil {
		endpoint = *resolvedEndpoint
	} else {
		var err error
		endpoint, err = g.ResolveRemote(ctx, req.Repo, req.Remote)
		if err != nil {
			if errors.Is(err, ErrSplitRemote) {
				return refuseResult(req, allowance, att.Old, reviewed, err.Error())
			}
			return heldResult(req, allowance, att.Old, reviewed, fmt.Sprintf("unresolved attempt for op_id %q cannot resolve remote to reconcile: %v", req.OpID, err))
		}
	}
	if !sameRemoteInput(att.Remote, endpoint.CanonicalID) {
		return Result{
			Status:      StatusConflict,
			OpID:        req.OpID,
			GrantSHA256: allowance.GrantSHA256,
			Revision:    allowance.Revision,
			Ref:         req.TargetRef,
			Old:         att.Old,
			New:         reviewed,
			Reason:      fmt.Sprintf("unresolved attempt for op_id %q targeted different remote %q", req.OpID, att.Remote),
		}
	}

	remoteRefs, err := g.RemoteRefs(ctx, req.Repo, endpoint, req.TargetRef)
	if err != nil {
		return heldResult(req, allowance, att.Old, reviewed, fmt.Sprintf("unresolved attempt for op_id %q cannot observe remote: %v", req.OpID, err))
	}
	remoteNow := remoteRefs[req.TargetRef]
	// Only an attempt that was expected to change the ref (att.Old != att.New)
	// can be proven completed by observing remoteNow at or past att.New. When
	// att.Old == att.New, remote equality cannot prove our push ever succeeded.
	confirmed := remoteNow != "" && att.Old != att.New && p.isConfirmedAtOrPast(ctx, g, req.Repo, endpoint, att.New, remoteNow)
	if confirmed {
		rec := p.newReceipt(req, endpoint, allowance, att.Old, att.New)
		if err := appendReceipt(req.ReceiptsPath, lockedRaw, rec); err != nil {
			return heldResult(req, allowance, att.Old, reviewed, fmt.Sprintf("unresolved attempt confirmed on remote but receipt could not be persisted: %v", err))
		}
		delete(lockedAttempts, req.OpID)
		_ = writeAttemptsFile(req.ReceiptsPath, lockedAttempts)
		return publishedResult(rec, "reconciled unresolved attempt from remote")
	}

	return heldResult(
		req, allowance, att.Old, reviewed,
		fmt.Sprintf("unresolved attempt for op_id %q awaits reconciliation: remote ref %s is at %q (expected %s); never retried blindly", req.OpID, req.TargetRef, remoteNow, att.New),
	)
}

func (p Publisher) checkRemotePreconditions(
	ctx context.Context,
	g Git,
	req Request,
	endpoint RemoteEndpoint,
	allowance Allowance,
	reviewed string,
	isBase bool,
	receipts []Receipt,
) (remotePrecondition, Result, bool) {
	queryRefs := []string{req.TargetRef}
	if allowance.Base != "" && allowance.Base != req.TargetRef {
		queryRefs = append(queryRefs, allowance.Base)
	}
	remoteRefs, err := g.RemoteRefs(ctx, req.Repo, endpoint, queryRefs...)
	if err != nil {
		if errors.Is(err, ErrSymbolicRef) {
			return remotePrecondition{}, refuseResult(req, allowance, "", reviewed, err.Error()), true
		}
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
			if errors.Is(err, ErrGraphOverride) {
				return remotePrecondition{}, refuseResult(req, allowance, remoteOld, reviewed, err.Error()), true
			}
			return remotePrecondition{}, failResultWithMeta(req, allowance, reviewed, err.Error()), true
		}
		if !ok {
			return remotePrecondition{}, refuseResult(
				req, allowance, remoteOld, reviewed,
				fmt.Sprintf("ref %s at %s is not an ancestor of %s (non-fast-forward refused)", req.TargetRef, remoteOld, reviewed),
			), true
		}
	}

	var verifyRefs map[string]string
	if len(allowance.Preexisting) > 0 {
		excludes := make([]string, 0, 2+len(receipts))
		if remoteOld != "" {
			excludes = append(excludes, remoteOld)
		}
		if remoteBase != "" {
			excludes = append(excludes, remoteBase)
		}
		excludes = append(excludes, sameGrantCoveredCommits(receipts, allowance, endpoint.CanonicalID)...)

		outgoing, err := g.OutgoingCommits(ctx, req.Repo, reviewed, excludes)
		if err != nil {
			if errors.Is(err, ErrGraphOverride) {
				return remotePrecondition{}, refuseResult(req, allowance, remoteOld, reviewed, err.Error()), true
			}
			return remotePrecondition{}, failResultWithMeta(req, allowance, reviewed, err.Error()), true
		}
		preSet := make(map[string]struct{}, len(allowance.Preexisting))
		for _, oid := range allowance.Preexisting {
			preSet[oid] = struct{}{}
		}
		for _, oid := range outgoing {
			if _, hit := preSet[oid]; !hit {
				continue
			}
			// If remoteBase or remoteOld is unfetched locally, check reachability
			// directly against the remote repository's object graph so commits
			// already on the remote's current base/target are not misreported.
			alreadyOnRemote, err := commitReachableFromRemoteTips(ctx, g, endpoint, oid, remoteOld, remoteBase)
			if err != nil {
				if errors.Is(err, ErrGraphOverride) {
					return remotePrecondition{}, refuseResult(req, allowance, remoteOld, reviewed, err.Error()), true
				}
				return remotePrecondition{}, failResultWithMeta(req, allowance, reviewed, err.Error()), true
			}
			if alreadyOnRemote {
				continue
			}
			return remotePrecondition{}, refuseResult(
				req, allowance, remoteOld, reviewed,
				fmt.Sprintf("candidate carries preexisting unpublished commit %s", oid),
			), true
		}
		// Bind the observed remote base into the atomic ref transaction when
		// preexisting exclusion consulted current base reachability, so a
		// concurrent base rewind cannot expose an exempted preexisting commit.
		if !isBase && allowance.Base != "" && remoteBase != "" {
			verifyRefs = map[string]string{allowance.Base: remoteBase}
		}
	}

	return remotePrecondition{remoteOld: remoteOld, verifyRefs: verifyRefs}, Result{}, false
}

func commitReachableFromRemoteTips(ctx context.Context, g Git, endpoint RemoteEndpoint, oid string, tips ...string) (bool, error) {
	seen := make(map[string]struct{}, len(tips))
	for _, tip := range tips {
		if tip == "" {
			continue
		}
		if _, dup := seen[tip]; dup {
			continue
		}
		seen[tip] = struct{}{}
		if tip == oid {
			return true, nil
		}
		ok, err := g.RemoteIsAncestor(ctx, endpoint, oid, tip)
		if err != nil {
			return false, err
		}
		if ok {
			return true, nil
		}
	}
	return false, nil
}

func (p Publisher) isConfirmedAtOrPast(ctx context.Context, g Git, repo string, endpoint RemoteEndpoint, expected, remoteNow string) bool {
	if remoteNow == expected {
		return true
	}
	if remoteNow == "" {
		return false
	}
	if anc, err := g.IsAncestor(ctx, repo, expected, remoteNow); err == nil && anc {
		return true
	}
	if anc, err := g.RemoteIsAncestor(ctx, endpoint, expected, remoteNow); err == nil && anc {
		return true
	}
	return false
}

func (p Publisher) resolveExistingReceipt(
	ctx context.Context,
	g Git,
	req Request,
	allowance Allowance,
	reviewed string,
	existing Receipt,
	resolvedEndpoint *RemoteEndpoint,
) Result {
	if !sameCoreInput(existing.GrantSHA256, existing.Revision, existing.Ref, existing.New, allowance.GrantSHA256, allowance.Revision, req.TargetRef, reviewed) {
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

	var endpoint RemoteEndpoint
	if resolvedEndpoint != nil {
		endpoint = *resolvedEndpoint
	} else {
		var err error
		endpoint, err = g.ResolveRemote(ctx, req.Repo, req.Remote)
		if err != nil {
			if errors.Is(err, ErrSplitRemote) {
				return refuseResult(req, allowance, existing.Old, reviewed, err.Error())
			}
			return heldResult(req, allowance, existing.Old, reviewed, fmt.Sprintf("receipt exists for op_id %q but remote could not be resolved to confirm: %v", req.OpID, err))
		}
	}
	if !sameRemoteInput(existing.Remote, endpoint.CanonicalID) {
		return Result{
			Status:      StatusConflict,
			OpID:        req.OpID,
			GrantSHA256: allowance.GrantSHA256,
			Revision:    allowance.Revision,
			Ref:         req.TargetRef,
			Old:         existing.Old,
			New:         reviewed,
			Reason:      fmt.Sprintf("op_id %q already recorded for different remote %q", req.OpID, existing.Remote),
		}
	}

	remoteRefs, err := g.RemoteRefs(ctx, req.Repo, endpoint, req.TargetRef)
	if err != nil {
		return heldResult(req, allowance, existing.Old, reviewed, fmt.Sprintf("receipt exists for op_id %q but remote could not be confirmed: %v", req.OpID, err))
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
	if remoteNow != "" && p.isConfirmedAtOrPast(ctx, g, req.Repo, endpoint, existing.New, remoteNow) {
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
	return heldResult(
		req, allowance, existing.Old, reviewed,
		fmt.Sprintf("receipt exists for op_id %q expecting %s on %s, but remote has %q", req.OpID, existing.New, req.TargetRef, remoteNow),
	)
}

func (p Publisher) newReceipt(req Request, endpoint RemoteEndpoint, a Allowance, oldOID, newOID string) Receipt {
	return Receipt{
		OpID:        req.OpID,
		Remote:      endpoint.CanonicalID,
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
