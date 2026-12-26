package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// An Epic's lead ends its run by recording its final report with
// `corex epic handback`: the whole text (review queue, PR links,
// Blocked on me, Decided for you, Changed, Found) goes into
// sessions/<id>/hand-back.json, the view carries it whole (hand_back), and
// the Epic's Hub inbox keeps it once (noteHandBackInHub), ringing the
// Hub's personal agent once the report is on disk, never before. A design Epic's lead hands back its drafts with it, byte for byte
// (--artifact): they are published read-only under the hand-back's Seq
// (store.PutArtifacts) before the hand-back is stored.

// handBackMax bounds a hand-back: the view holds it whole, so one too large
// is refused rather than cut.
const handBackMax = 256 << 10

// HandBackRequest is a hand-back: the report, the artifacts snapshot with
// it (SnapshotArtifacts), and the --op-id that names the request ("" for
// none).
type HandBackRequest struct {
	Body      string
	Artifacts []store.ArtifactBlob
	OpID      string
	// GrantRevision and GrantSHA256 declare the grant revision the lead
	// verified the report against (--grant-revision, --grant-sha256): both
	// or neither, matching r<N> as kept (checkGrantDeclaration).
	GrantRevision int
	GrantSHA256   string
}

// RecordHandBackWith records r as the hand-back of the live lead of loc's
// session (sessionLead), replacing the one before, and marks the session's
// Epic lifecycle hand_back. The lifecycle numbers the hand-backs, and a Seq
// never changes its digest. The same report with the same artifacts
// recorded again (the same digest: store.HandBackDigest folded with the
// artifacts', store.HandBackWithArtifacts) leaves the stored one as it was,
// time included, so the Hub is not told twice and its Seq stays, and
// reports changed false; a different one takes the Seq after the
// lifecycle's latest, its artifacts published under that Seq, and is
// stored only once the lifecycle lists it beside the one it replaces. With
// an op id, a retry of the request it named is answered from the hand-back
// it recorded, and the op id with another request is a conflict. A retry
// after a failure part way finishes what is left: the same request again
// stores the one the lifecycle lists.
//
// Whenever the stored hand-back is the latest the lifecycle lists, it is
// kept in the Hub's inbox too (noteHandBackInHub), under the same lock and
// whether or not this run changed it.
func (e Env) RecordHandBackWith(ctx context.Context, loc Location, r HandBackRequest) (h store.HandBack, changed bool, err error) {
	rec, err := e.handBackCaller(loc, r.Body)
	if err != nil {
		return h, false, err
	}
	if err := ValidOpID(r.OpID); err != nil {
		return h, false, err
	}
	if err := checkDeclarationShape(r); err != nil {
		return h, false, err
	}
	unlock, err := e.Store.LockEpicLifecycle(ctx)
	if err != nil {
		return h, false, err
	}
	if err := e.refuseHandBackAfterFence(rec.SessionID); err != nil {
		unlock()
		return h, false, err
	}
	if err := e.checkGrantDeclaration(rec.SessionID, r); err != nil {
		unlock()
		return h, false, err
	}
	var backfilled *store.HubInboxEntry
	h, changed, err = e.recordHandBack(ctx, rec, r, &backfilled)
	kept, ierr := e.noteHandBackInHub(ctx, rec.SessionID)
	if ierr != nil {
		err = errors.Join(err, fmt.Errorf("the hand-back is stored; %w (run hand-back again)", ierr))
	}
	published := err == nil && e.handBackPublished(rec.SessionID, h, kept)
	unlock()
	if published {
		e.stampHandBack(ctx, rec, h)
	}
	// Off the lifecycle lock: ringing mails a personal agent. A retry that
	// finds the entry kept rings again only if the first ring was not
	// recorded (ringHub). An earlier hand-back backfilled into the inbox
	// rings first: it is news the Operator has not heard either. A retry of
	// that same report keeps the entry it backfilled, which rings once.
	if backfilled != nil {
		e.ringHub(ctx, *backfilled)
	}
	if kept != nil && (backfilled == nil || kept.HubKey != backfilled.HubKey || kept.Seq != backfilled.Seq) {
		e.ringHub(ctx, *kept)
	}
	return h, changed, err
}

// recordHandBack is RecordHandBackWith's record of r for the lead rec; the
// caller holds LockEpicLifecycle. backfilled is set to the inbox entry of an
// earlier hand-back it kept first, for the caller to ring off the lock.
func (e Env) recordHandBack(ctx context.Context, rec agent, r HandBackRequest, backfilled **store.HubInboxEntry) (h store.HandBack, changed bool, err error) {
	entries := store.Entries(r.Artifacts)
	digest := store.HandBackWithGrant(store.HandBackWithArtifacts(store.HandBackDigest(r.Body), entries), r.GrantRevision, r.GrantSHA256)
	opHash := ""
	if r.OpID != "" {
		opHash = store.ContractDigest([]byte(r.OpID))
	}
	stored, hasPrev, err := e.Store.HandBack(rec.SessionID)
	if err != nil {
		return h, false, err
	}
	lc, _, lcErr := e.Store.EpicLifecycle(rec.SessionID)
	now := e.Now().UTC()
	fresh := func(seq int) store.HandBack {
		return store.HandBack{By: rec.Handle, At: now, Body: r.Body, Seq: seq, Digest: digest, Artifacts: entries, OpHash: opHash,
			GrantRevision: r.GrantRevision, GrantSHA256: r.GrantSHA256}
	}
	if lcErr != nil {
		// With the history unreadable, only a first report is stored, as
		// Seq 1 is all it can be; any other waits for the lifecycle.
		switch {
		case hasPrev && opHash != "" && stored.OpHash == opHash && numbered(stored).Digest != digest:
			return h, false, errHandBackOpConflict(r.OpID)
		case !hasPrev:
			h, changed = fresh(1), true
			if err := e.storeHandBack(rec.SessionID, h, r.Artifacts); err != nil {
				return h, false, err
			}
		case numbered(stored).Digest == digest:
			h = numbered(stored)
		default:
			return h, false, fmt.Errorf("the hand-back is not stored, and %d stays: reading the Epic's lifecycle failed: %w", numbered(stored).Seq, lcErr)
		}
		return h, changed, fmt.Errorf("the hand-back is stored; recording it in the Epic's lifecycle failed (run hand-back again): %w", lcErr)
	}
	if lc.SessionID == "" {
		lc = store.EpicLifecycle{SessionID: rec.SessionID, Server: rec.Server}
	}
	// The lifecycle numbers hand-backs, and a Seq keeps its digest once
	// given: the stored one is backfilled into the lifecycle when an earlier
	// failure left it out (after the latest, should its Seq have gone to
	// another report), then idempotently kept in the Hub's inbox before any
	// new hand-back can replace it.
	var prev store.HandBack
	if hasPrev {
		prev = numbered(stored)
		var prevRef store.HandBackRef
		if i := slices.IndexFunc(lc.HandBacks, func(r store.HandBackRef) bool { return r.Seq == prev.Seq && r.Digest == prev.Digest }); i >= 0 {
			prevRef = lc.HandBacks[i]
		} else {
			if latest, ok := lc.LatestHandBack(); ok && slices.ContainsFunc(lc.HandBacks, func(r store.HandBackRef) bool { return r.Seq == prev.Seq }) {
				prev.Seq = latest.Seq + 1
			}
			lc.NoteHandBack(prev)
			if err := e.Store.PutEpicLifecycle(lc); err != nil {
				return h, false, fmt.Errorf("the hand-back is not stored, and %d stays: recording it in the Epic's lifecycle failed: %w", prev.Seq, err)
			}
			prevRef = lc.HandBacks[len(lc.HandBacks)-1]
		}
		x, err := e.noteHandBackRefInHub(ctx, rec.SessionID, lc.Hub, prevRef, prev.Body)
		if err != nil {
			return h, false, fmt.Errorf("the hand-back is not recorded, and the stored one stays: %w (run hand-back again)", err)
		}
		*backfilled = x
	}
	// A retry of an op id: the hand-back it recorded, or a conflict.
	retry := false
	if opHash != "" {
		if i := slices.IndexFunc(lc.HandBacks, func(r store.HandBackRef) bool { return r.Accepts(opHash) }); i >= 0 {
			ref := lc.HandBacks[i]
			if ref.Digest != digest {
				return h, false, errHandBackOpConflict(r.OpID)
			}
			retry = true
			if latest, _ := lc.LatestHandBack(); latest.Seq != ref.Seq || !hasPrev || prev.Seq != ref.Seq {
				// An earlier hand-back, since replaced: the op is done.
				return store.HandBack{By: ref.By, At: ref.At, Body: r.Body, Seq: ref.Seq, Digest: ref.Digest, Artifacts: entries, OpHash: ref.OpHash,
					GrantRevision: ref.GrantRevision, GrantSHA256: ref.GrantSHA256}, false, nil
			}
		}
	}
	latest, hasLatest := lc.LatestHandBack()
	stays := "the hand-back is not stored"
	if hasPrev {
		stays = fmt.Sprintf("the hand-back is not stored, and %d stays", prev.Seq)
	}
	more := false
	if hasLatest && latest.Digest == digest && !retry {
		if more, err = e.clientSaidSince(rec.SessionID, lc.Hub, latest.Seq); err != nil {
			return h, false, fmt.Errorf("%s: %w", stays, err)
		}
	}
	switch {
	case more:
		// A client program's user waits for the end of the work they asked
		// for since: the same words end it too.
		h = fresh(latest.Seq + 1)
	case !hasLatest:
		// The first: stored at once, as the report matters more than its
		// place in the history, which the next hand-back fills in.
		h = fresh(1)
		if err := e.storeHandBack(rec.SessionID, h, r.Artifacts); err != nil {
			return h, false, err
		}
		lc.NoteHandBack(h)
		if err := e.Store.PutEpicLifecycle(lc); err != nil {
			return h, true, fmt.Errorf("the hand-back is stored; recording it in the Epic's lifecycle failed (run hand-back again): %w", err)
		}
		return h, true, nil
	case latest.Digest == digest && hasPrev && prev.Seq == latest.Seq && prev.Digest == digest:
		// The same request again: left as it was, time included, so the
		// Hub is not told twice; a new op id is bound to it all the
		// same, so that op id with another report is a conflict.
		h = prev
		lc.NoteHandBackOp(h.Seq, opHash)
		if err := e.Store.PutEpicLifecycle(lc); err != nil {
			return h, false, fmt.Errorf("the hand-back is stored; recording it in the Epic's lifecycle failed (run hand-back again): %w", err)
		}
		if !sameHandBack(h, stored) {
			return h, false, e.storeHandBack(rec.SessionID, h, r.Artifacts)
		}
		return h, false, nil
	case latest.Digest == digest:
		// The latest the lifecycle lists, which an earlier run failed to
		// store: stored now, under its Seq and time.
		h = store.HandBack{By: latest.By, At: latest.At, Body: r.Body, Seq: latest.Seq, Digest: digest, Artifacts: entries, OpHash: latest.OpHash,
			GrantRevision: latest.GrantRevision, GrantSHA256: latest.GrantSHA256}
	default:
		h = fresh(latest.Seq + 1)
	}
	// Listed before it is stored, so the one it replaces is never lost from
	// the history; the request's op id is bound to it either way.
	lc.NoteHandBack(h)
	lc.NoteHandBackOp(h.Seq, opHash)
	if err := e.Store.PutEpicLifecycle(lc); err != nil {
		return h, false, fmt.Errorf("%s: recording it in the Epic's lifecycle failed: %w", stays, err)
	}
	if err := e.storeHandBack(rec.SessionID, h, r.Artifacts); err != nil {
		return h, false, fmt.Errorf("the Epic's lifecycle lists hand-back %d, but storing it failed (run hand-back again with the same report): %w", h.Seq, err)
	}
	return h, true, nil
}

// clientSaidSince reports whether the user of a client program (EpicOrigin)
// wrote to the lead of session after its hand-back seq. In an Epic of the
// Operator's own the same report is the same hand-back whatever was said.
func (e Env) clientSaidSince(session string, hub core.HubKey, seq int) (bool, error) {
	if _, ok, err := e.Store.EpicOrigin(session); err != nil || !ok || hub == "" {
		return false, err
	}
	entries, _, err := e.Store.QueryHubInbox(hub.Dir(), store.HubInboxQuery{Epic: session})
	if err != nil {
		return false, err
	}
	i := slices.IndexFunc(entries, func(x store.HubInboxEntry) bool { return x.Kind == store.InboxHandBack && x.HandBackSeq == seq })
	return i >= 0 && latestExternalInputSeq(entries, session) > entries[i].Seq, nil
}

// storeHandBack publishes h's artifacts under its Seq, then stores h: a
// reader that finds the hand-back finds its artifacts.
func (e Env) storeHandBack(session string, h store.HandBack, blobs []store.ArtifactBlob) error {
	if len(blobs) > 0 {
		m := store.Manifest{SessionID: session, Seq: h.Seq, By: h.By, At: h.At, ReportDigest: store.HandBackDigest(h.Body), Artifacts: h.Artifacts}
		if err := e.Store.PutArtifacts(m, blobs); err != nil {
			return fmt.Errorf("publish the artifacts of hand-back %d: %w", h.Seq, err)
		}
	}
	return e.Store.PutHandBack(session, h)
}

// sameHandBack reports whether a and b are the same record.
func sameHandBack(a, b store.HandBack) bool {
	return a.By == b.By && a.At.Equal(b.At) && a.Body == b.Body && a.Seq == b.Seq && a.Digest == b.Digest && a.OpHash == b.OpHash &&
		a.GrantRevision == b.GrantRevision && a.GrantSHA256 == b.GrantSHA256
}

// checkDeclarationShape refuses a declaration of half a grant revision.
func checkDeclarationShape(r HandBackRequest) error {
	switch {
	case r.GrantRevision < 0:
		return fmt.Errorf("%w: --grant-revision is 1 or more", ErrUsage)
	case (r.GrantRevision == 0) != (r.GrantSHA256 == ""):
		return fmt.Errorf("%w: --grant-revision and --grant-sha256 go together: the revision epic grant returned and its grant_sha256", ErrUsage)
	}
	return nil
}

// checkGrantDeclaration refuses r unless the grant revision it declares is
// the head of session's grant chain, with that digest, and holds. An
// undeclared hand-back counts as revision 1, so it passes only while the
// head is r1 (or the session keeps no grant). A hand-back below the head is
// refused here, before anything is recorded or the Hub is rung, rather than
// at close (refuseStaleHandBack): the lead learns now, while it can verify
// DONE WHEN under the head, and the refusal names the head's revision and
// digest. A retry of an op id recorded under an older head is refused
// alike, so no lead takes a replay for a current hand-back.
func (e Env) checkGrantDeclaration(session string, r HandBackRequest) error {
	var chain store.GrantChain
	if r.GrantRevision == 0 {
		c, ok, err := e.Store.GrantChain(session)
		if err != nil || !ok {
			return err
		}
		chain = c
	} else {
		c, err := e.grantChain(session)
		if err != nil {
			return err
		}
		chain = c
	}
	head := chain.Head()
	declared := max(r.GrantRevision, 1)
	if declared > head.Revision {
		return refusal(fault.Conflict, "grant_mismatch", "the grant has no revision r%d: its head is r%d (corex epic grant)", declared, head.Revision).
			With("head_revision", head.Revision).With("head_grant_sha256", head.SHA256).WithNext(staleGrantNext(head))
	}
	if declared < head.Revision {
		was := fmt.Sprintf("declared under grant r%d", declared)
		if r.GrantRevision == 0 {
			was = "undeclared, so it counts as grant r1"
		}
		return refusal(fault.Conflict, "stale_grant", "the hand-back is %s, and the grant's head is r%d: nothing is recorded; read the grant again (corex epic grant) and verify DONE WHEN under r%d before you hand back", was, head.Revision, head.Revision).
			With("head_revision", head.Revision).With("head_grant_sha256", head.SHA256).With("declared_revision", declared).
			WithNext(staleGrantNext(head))
	}
	if r.GrantRevision == 0 {
		return nil
	}
	link := chain.Links[r.GrantRevision-1]
	if link.SHA256 != r.GrantSHA256 {
		return refusal(fault.Conflict, "grant_mismatch", "r%d's grant_sha256 is %s, not %s: read it again with corex epic grant", r.GrantRevision, link.SHA256, r.GrantSHA256).
			With("head_revision", head.Revision).With("head_grant_sha256", head.SHA256).WithNext(staleGrantNext(head))
	}
	if !link.OK {
		return refusal(fault.Conflict, "chain_broken", "r%d does not verify (%s): stop until the user settles it", r.GrantRevision, link.Note)
	}
	return nil
}

// staleGrantNext is the lead's next action when its hand-back does not
// declare head, the grant's head revision: once DONE WHEN holds under it,
// hand back declaring it, under a new op id if the report had one (the same
// report under another revision is another hand-back).
func staleGrantNext(head store.RevisionLink) string {
	return fmt.Sprintf("corex epic handback @<report> --grant-revision %d --grant-sha256 %s --op-id <a new op id>", head.Revision, head.SHA256)
}

func errHandBackOpConflict(opID string) error {
	return refusal(fault.Conflict, "op_id_reused", "--op-id %q already recorded another hand-back (another report or other artifacts); a new hand-back needs a new op id", opID)
}

// numbered is a stored hand-back with its Seq and digest; one stored before
// they were kept counts as the first.
func numbered(h store.HandBack) store.HandBack {
	h.Seq = max(h.Seq, 1)
	if h.Digest == "" {
		h.Digest = store.HandBackDigest(h.Body)
	}
	return h
}

// PreviewHandBack runs RecordHandBackWith's checks on the caller and the report
// and records nothing: what --dry-run shows is who would record it, its
// size, and its digest.
func (e Env) PreviewHandBack(loc Location, body string) (store.HandBack, error) {
	return e.PreviewHandBackWith(loc, HandBackRequest{Body: body})
}

// PreviewHandBackWith runs RecordHandBackWith's checks on the caller, the
// report, the artifacts, and the op id, and records nothing.
func (e Env) PreviewHandBackWith(loc Location, r HandBackRequest) (store.HandBack, error) {
	rec, err := e.handBackCaller(loc, r.Body)
	if err != nil {
		return store.HandBack{}, err
	}
	if err := ValidOpID(r.OpID); err != nil {
		return store.HandBack{}, err
	}
	if err := checkDeclarationShape(r); err != nil {
		return store.HandBack{}, err
	}
	if err := e.checkGrantDeclaration(rec.SessionID, r); err != nil {
		return store.HandBack{}, err
	}
	entries := store.Entries(r.Artifacts)
	return store.HandBack{By: rec.Handle, At: e.Now().UTC(), Body: r.Body, Artifacts: entries, GrantRevision: r.GrantRevision, GrantSHA256: r.GrantSHA256,
		Digest: store.HandBackWithGrant(store.HandBackWithArtifacts(store.HandBackDigest(r.Body), entries), r.GrantRevision, r.GrantSHA256)}, nil
}

// handBackCaller is the live lead in loc that may record body as its
// session's hand-back.
func (e Env) handBackCaller(loc Location, body string) (agent, error) {
	rec, ok, err := e.agentIn(loc)
	if err != nil {
		return agent{}, err
	}
	if !ok || !rec.Live() || !placed(rec) {
		return agent{}, fmt.Errorf("no AMQ identity in a Rex session for this block (%s), so there is no run to hand back", loc.Block)
	}
	lead, err := e.sessionLead(rec)
	if err != nil {
		return agent{}, err
	}
	if !lead {
		return agent{}, refusal(fault.PermissionDenied, "refused", "only the Epic's lead (the %s nobody summoned that the session recorded) records its hand-back, and %s is %s", "agent of its lead role", rec.Handle, whoIs(rec))
	}
	if strings.TrimSpace(body) == "" {
		return agent{}, fmt.Errorf("%w: a hand-back needs its report: TEXT, @FILE, or - for stdin", ErrUsage)
	}
	if len(body) > handBackMax {
		return agent{}, fmt.Errorf("%w: the hand-back is %d bytes, over the %d the view holds whole; shorten it", ErrUsage, len(body), handBackMax)
	}
	return rec, nil
}

// refuseHandBackAfterFence refuses a hand-back once a close of the Epic has
// begun (closing.json): that close checked the hand-back it closes on
// (refuseStaleHandBack) and, past its fence, finishes without checking
// again, so nothing may replace it. Called under epic-lifecycle.lock, which
// the fence is written under too.
func (e Env) refuseHandBackAfterFence(session string) error {
	c, fenced, err := e.Store.ClosingOf(session)
	if err != nil || !fenced {
		return err
	}
	return refusal(fault.Conflict, "epic_closed", "the Epic's close began at %s: its hand-back is the one that close checked, and no other replaces it (a retry of that close finishes it)", c.At.UTC().Format(time.RFC3339))
}
