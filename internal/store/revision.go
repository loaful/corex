package store

import (
	"context"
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

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fsutil"
)

// A running Epic's grant changes only through an amendment: an Operator
// proposes am-N, an approver approves it, and the adapter notarizes the next
// revision of the grant, chained to the one before. Every file is written
// once, read-only (0444):
//
//   - sessions/<id>/grant.json is revision 1, byte for byte as the Epic
//     opened (Grant); no file under grants/ stands for it.
//   - sessions/<id>/grants/r<K>.json (K >= 2) is the Revision record: its
//     commit point, written last. r<K>.md is the same record for agents to
//     read, and r<K>.goal.md the snapshot of its contract, when it has one.
//   - sessions/<id>/amendments/<sha256(hub dir)>/am-N.json is the proposal
//     (Amendment), under the Hub that numbered it,
//     am-N.goal.md the bytes of its --goal as read when it was proposed, and
//     am-N.outcome.json what became of it (AmendOutcome): approved, dropped,
//     or void, the first written for good.
//   - hub-inbox/<hub>/amendments/am-N.json names the session of am-N: the
//     numbers count up per Hub, so the Hub's Operator names an amendment by
//     am-N alone.
//   - sessions/<id>/closing.json (Closing) is the close fence: written
//     before a close kills the session, it refuses every proposal and
//     approval after it.
//
// A file of a revision or a proposal found without its record (a run died
// between them) is no part of it: the next writer removes it first.

// Ways an amendment was approved (Approval.ApprovedVia).
const (
	// ApprovedAttendedPersonal: an attended personal agent, on the user's
	// words (--asked).
	ApprovedAttendedPersonal = "attended_personal"
	// ApprovedInteractiveAgent: a top-level agent of no role that the user
	// started, on the user's words (--asked).
	ApprovedInteractiveAgent = "interactive_agent"
	// ApprovedHumanGate: any other caller with no agent and no harness above
	// it, a plain shell.
	ApprovedHumanGate = "human_gate"
	// ApprovedControlPlane: no approval at all: the control plane amended the
	// grant in one phase on the user's words (Revision.Approval is nil). It is
	// what a RevisionLink.ApprovedVia reads for such a revision.
	ApprovedControlPlane = "control_plane"
)

// States of an amendment.
const (
	AmendProposed = "proposed"
	AmendApproved = "approved"
	AmendDropped  = "dropped"
	AmendVoid     = "void"
)

// Release is a reserved action a revision releases: Item, the exact text
// of a Reserved: line or a Blocked on me entry, and Target, the exact
// content it is released for (a merge's repo, PR, base, and head sha; a
// push's commit; a command line).
type Release struct {
	Item   string `json:"item"`
	Target string `json:"target"`
}

// Amendment is a proposal am-N, immutable once written. ProposalSHA256 is
// the SHA-256 of the JSON of every other field (Digest).
type Amendment struct {
	AmID            string      `json:"am_id"`
	SessionID       string      `json:"session_id"`
	HubDir          string      `json:"hub_dir"`
	BaseRevision    int         `json:"base_revision"`
	BaseGrantSHA256 string      `json:"base_grant_sha256"`
	ProposedBy      core.Handle `json:"proposed_by"`
	ProposedRole    string      `json:"proposed_role"`
	ProposedAt      time.Time   `json:"proposed_at"`
	OpID            string      `json:"op_id"`
	Words           string      `json:"words"`
	Releases        []Release   `json:"releases"`
	// ContractSHA256 and SourceGoalPath are the new contract's digest and
	// the path it was read from (nil when it was piped in): both nil when
	// the proposal carries no contract.
	ContractSHA256 *string `json:"contract_sha256"`
	SourceGoalPath *string `json:"source_goal_path"`
	ProposalSHA256 string  `json:"proposal_sha256,omitempty"`
	// DeltaKey names what the amendment asks for, normalised: a request on
	// the same base with the same DeltaKey coalesces into this one. Empty for
	// a proposal kept before it existed (and left out of the digest, so such
	// records still verify).
	DeltaKey string `json:"delta_key,omitempty"`
}

// Digest is the SHA-256 of a's fields but ProposalSHA256, as JSON.
func (a Amendment) Digest() string {
	a.ProposalSHA256 = ""
	if a.Releases == nil {
		a.Releases = []Release{}
	}
	b, err := json.Marshal(a)
	if err != nil {
		panic("store: marshal an amendment: " + err.Error())
	}
	return ContractDigest(b)
}

// Sealed is a with its times in UTC, no nil list, and ProposalSHA256 set.
func (a Amendment) Sealed() Amendment {
	a.ProposedAt = a.ProposedAt.UTC()
	if a.Releases == nil {
		a.Releases = []Release{}
	}
	a.ProposalSHA256 = a.Digest()
	return a
}

// Approval is who approved a revision, by which route, and with what words,
// kept apart from the proposal's own proposer and words.
type Approval struct {
	ApprovedAt  time.Time `json:"approved_at"`
	ApprovedVia string    `json:"approved_via"`
	// ApprovedBy is the approving agent's handle; nil for the user.
	ApprovedBy *core.Handle `json:"approved_by"`
	// ApprovedWords are the approve call's --asked; nil without it.
	ApprovedWords *string `json:"approved_words"`
	OpID          string  `json:"op_id,omitempty"`
}

// Supersedes names the revision a revision follows: its number, its
// record's path, and the SHA-256 of that record's bytes.
type Supersedes struct {
	Revision int    `json:"revision"`
	Path     string `json:"path"`
	SHA256   string `json:"sha256"`
}

// Revision is grants/r<K>.json, revision K >= 2 of an Epic's grant.
// Contract is the path of its own snapshot (grants/r<K>.goal.md) and
// ContractSHA256 its digest: the proposal's new contract, or the one before
// it inherited, checked as it was copied; both nil when the grant has no
// contract (the words are the whole grant).
// Proposal is the record of the change itself: who relayed the user's words
// (ProposedBy, ProposedRole), the words verbatim (Words), the releases, the
// base it was made on, and its op id. Approval is the separate approval of a
// proposal am-N, and nil for a revision the control plane amended in one
// phase (then Proposal.AmID is ""): no approval is synthesised for it.
type Revision struct {
	Revision       int        `json:"revision"`
	SessionID      string     `json:"session_id"`
	Supersedes     Supersedes `json:"supersedes"`
	Contract       *string    `json:"contract"`
	ContractSHA256 *string    `json:"contract_sha256"`
	Proposal       Amendment  `json:"proposal"`
	Approval       *Approval  `json:"approval"`
}

// Direct reports whether rec was amended in one phase by the control plane,
// with no approval of a proposal (Approval nil).
func (rec Revision) Direct() bool { return rec.Approval == nil }

// At is when rec was made: its approval's time, or its proposal's for a
// direct revision.
func (rec Revision) At() time.Time {
	if rec.Approval != nil {
		return rec.Approval.ApprovedAt
	}
	return rec.Proposal.ProposedAt
}

// By is the handle recorded with rec's amendment: the approving agent for an
// approval (nil for the user), the relayer for a direct revision (nil for the
// user's own shell).
func (rec Revision) By() *core.Handle {
	if rec.Approval != nil {
		return rec.Approval.ApprovedBy
	}
	if rec.Proposal.ProposedBy == core.UserHandle {
		return nil
	}
	by := rec.Proposal.ProposedBy
	return &by
}

// AmendOutcome is what became of an amendment: approved (as Revision),
// dropped, or void (Reason says why). The first one written stands.
type AmendOutcome struct {
	State    string      `json:"state"`
	At       time.Time   `json:"at"`
	Revision int         `json:"revision,omitempty"`
	Reason   string      `json:"reason,omitempty"`
	By       core.Handle `json:"by,omitempty"`
}

var amIDRe = regexp.MustCompile(`^am-([1-9][0-9]{0,8})$`)

// AmendNumber is N of the amendment id am-N; ok is false for any other
// string.
func AmendNumber(id string) (int, bool) {
	m := amIDRe.FindStringSubmatch(id)
	if m == nil {
		return 0, false
	}
	n, err := strconv.Atoi(m[1])
	return n, err == nil
}

// GrantJSONPath is revision 1 of session id's grant: grant.json.
func (p Paths) GrantJSONPath(id string) string { return p.grantJSONPath(id) }

func (p Paths) grantsDir(id string) string { return filepath.Join(p.SessionDir(id), "grants") }

// RevisionPath is the record of revision k (>= 2) of session id's grant.
func (p Paths) RevisionPath(id string, k int) string {
	return filepath.Join(p.grantsDir(id), fmt.Sprintf("r%d.json", k))
}

// RevisionMarkdownPath is the readable form of revision k: grant.md for 1.
func (p Paths) RevisionMarkdownPath(id string, k int) string {
	if k <= 1 {
		return p.GrantPath(id)
	}
	return filepath.Join(p.grantsDir(id), fmt.Sprintf("r%d.md", k))
}

// RevisionGoalPath is the contract snapshot of revision k (>= 2).
func (p Paths) RevisionGoalPath(id string, k int) string {
	return filepath.Join(p.grantsDir(id), fmt.Sprintf("r%d.goal.md", k))
}

// grantNoticesDir holds the record of the pointer to each revision a lead
// was sent.
func (p Paths) grantNoticesDir(id string) string {
	return filepath.Join(p.SessionDir(id), "grant-notices")
}

// GrantNoticePath is the record of the notice of revision k (>= 2).
func (p Paths) GrantNoticePath(id string, k int) string {
	return filepath.Join(p.grantNoticesDir(id), fmt.Sprintf("r%d.json", k))
}

// amendmentsDir holds session id's proposals made through the Hub
// directory hubDir: am-N is numbered per Hub, so two Hubs linked to one
// Epic keep theirs apart.
func (p Paths) amendmentsDir(id, hubDir string) string {
	return filepath.Join(p.SessionDir(id), "amendments", hubDirHash(hubDir))
}

// AmendmentPath is the proposal am, made through hubDir, of session id.
func (p Paths) AmendmentPath(id, hubDir, am string) string {
	return filepath.Join(p.amendmentsDir(id, hubDir), am+".json")
}

// AmendmentGoalPath is the snapshot of the proposal am's --goal.
func (p Paths) AmendmentGoalPath(id, hubDir, am string) string {
	return filepath.Join(p.amendmentsDir(id, hubDir), am+".goal.md")
}

func (p Paths) amendmentOutcomePath(id, hubDir, am string) string {
	return filepath.Join(p.amendmentsDir(id, hubDir), am+".outcome.json")
}

func (p Paths) amendIndexDir(hubDir string) string {
	return filepath.Join(p.hubInboxDir(hubDir), "amendments")
}

// RevisionLink is one revision of a grant chain as read now: its record's
// path and the SHA-256 of its bytes; OK is false, with Note saying why,
// when it does not hold (a record that cannot be read, or that does not
// match the one before it, its own proposal, its readable form, or its
// contract snapshot). Rec is nil for revision 1 and for a record that
// cannot be decoded.
type RevisionLink struct {
	Revision    int       `json:"revision"`
	Path        string    `json:"path"`
	SHA256      string    `json:"sha256"`
	AmID        string    `json:"am_id,omitempty"`
	ApprovedVia string    `json:"approved_via,omitempty"`
	OK          bool      `json:"ok"`
	Note        string    `json:"note,omitempty"`
	Rec         *Revision `json:"-"`
}

// GrantChain is an Epic's grant: revision 1 (Opening, grant.json) and every
// revision after it, in order. OK says every link holds.
type GrantChain struct {
	SessionID string
	Opening   Grant
	Links     []RevisionLink
	OK        bool
}

// Head is the chain's latest revision.
func (c GrantChain) Head() RevisionLink { return c.Links[len(c.Links)-1] }

// RevisionOf is the record of revision k, nil for 1 or one not read.
func (c GrantChain) RevisionOf(k int) *Revision {
	if k < 1 || k > len(c.Links) {
		return nil
	}
	return c.Links[k-1].Rec
}

// Verified reports whether the chain holds up to revision k: every link
// from the opening to k verified, and k kept.
func (c GrantChain) Verified(k int) bool {
	if k < 1 || k > len(c.Links) {
		return false
	}
	for i := 0; i < k; i++ {
		if !c.Links[i].OK {
			return false
		}
	}
	return c.Links[k-1].Rec != nil || k == 1
}

// RequestDecision is what the verified grant chain says became of request a,
// derived from the revision immediately after the base a was pinned on: a
// later revision never substitutes its own delta for that one's. That
// revision approves the request it answers (for an approval-form revision,
// the one whose am id it carries; for a direct revision, the one whose delta
// it carries on the same base), and every other request of that base is void
// (stale_base). ok is false while no revision follows a's base, and while
// the chain does not verify through that revision: a revision that does not
// hold decides nothing.
func (c GrantChain) RequestDecision(a Amendment) (state string, k int, at time.Time, ok bool) {
	if a.BaseRevision <= 0 || a.BaseGrantSHA256 == "" {
		return "", 0, time.Time{}, false
	}
	k = a.BaseRevision + 1
	if !c.Verified(k) {
		return "", 0, time.Time{}, false
	}
	rec := c.Links[k-1].Rec
	k, at = rec.Revision, rec.At()
	p := rec.Proposal
	if rec.Supersedes.SHA256 != a.BaseGrantSHA256 {
		return AmendVoid, k, at, true
	}
	if rec.Approval != nil {
		if p.AmID != "" && p.AmID == a.AmID && p.HubDir == a.HubDir {
			return AmendApproved, k, at, true
		}
		return AmendVoid, k, at, true
	}
	if a.DeltaKey != "" && p.DeltaKey == a.DeltaKey {
		return AmendApproved, k, at, true
	}
	return AmendVoid, k, at, true
}

// GrantNotice is the delivery of the pointer to revision k a lead is sent,
// kept so the revision is mailed once: Token is the delivery's own identity,
// carried in the message's context, and MsgID is the message once amq has
// given it an id. A record without MsgID is a delivery attempted and not
// confirmed: a message carrying its Token is that delivery.
type GrantNotice struct {
	Revision int         `json:"revision"`
	Lead     core.Handle `json:"lead"`
	Token    string      `json:"token"`
	MsgID    string      `json:"msg_id,omitempty"`
	At       time.Time   `json:"at"`
}

// LockGrantNotice holds the notice of revision k of session id, so one
// process delivers it at a time.
func (s Store) LockGrantNotice(ctx context.Context, id string, k int) (func(), error) {
	if k < 2 {
		return nil, errors.New("a notice names a revision from 2 up")
	}
	if err := os.MkdirAll(s.P.grantNoticesDir(id), 0o700); err != nil {
		return nil, err
	}
	return fsutil.Flock(ctx, s.P.GrantNoticePath(id, k)+".lock")
}

// PutGrantNotice keeps n as the notice of revision n.Revision of session id;
// the caller holds LockGrantNotice for it.
func (s Store) PutGrantNotice(id string, n GrantNotice) error {
	if n.Revision < 2 || n.Token == "" {
		return errors.New("a notice names a revision from 2 up and its delivery token")
	}
	n.At = n.At.UTC()
	return writeJSON(s.P.GrantNoticePath(id, n.Revision), n)
}

// GrantNotice reads the notice of revision k of session id; ok is false when
// none is kept.
func (s Store) GrantNotice(id string, k int) (GrantNotice, bool, error) {
	var n GrantNotice
	ok, err := readJSON(s.P.GrantNoticePath(id, k), &n)
	if err != nil {
		return n, false, fmt.Errorf("the notice of r%d of %s: %w", k, id, err)
	}
	return n, ok, nil
}

// GrantChain reads session id's grant chain and checks each link; ok is
// false when the Epic has no grant. Every r<K>.json from 2 up is read until
// one is missing; a record found past that gap breaks the chain.
func (s Store) GrantChain(id string) (GrantChain, bool, error) {
	c := GrantChain{SessionID: id, OK: true}
	path := s.P.grantJSONPath(id)
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return c, false, nil
	}
	if err != nil {
		return c, false, err
	}
	if err := json.Unmarshal(b, &c.Opening); err != nil {
		return c, false, fmt.Errorf("decode the grant of %s: %w", id, err)
	}
	prev := RevisionLink{Revision: 1, Path: path, SHA256: ContractDigest(b), OK: true}
	if md, err := os.ReadFile(s.P.GrantPath(id)); err != nil {
		prev.OK, prev.Note = false, fmt.Sprintf("its readable form cannot be read: %v", err)
	} else if string(md) != c.Opening.Markdown() {
		prev.OK, prev.Note = false, "its readable form does not match its record"
	}
	c.OK = prev.OK
	c.Links = append(c.Links, prev)
	for k := 2; ; k++ {
		rpath := s.P.RevisionPath(id, k)
		rb, err := os.ReadFile(rpath)
		if errors.Is(err, fs.ErrNotExist) {
			break
		}
		link := RevisionLink{Revision: k, Path: rpath, OK: true}
		if err != nil {
			link.OK, link.Note = false, fmt.Sprintf("the record cannot be read: %v", err)
		} else {
			link.SHA256 = ContractDigest(rb)
			var rec Revision
			if err := json.Unmarshal(rb, &rec); err != nil {
				link.OK, link.Note = false, fmt.Sprintf("the record cannot be decoded: %v", err)
			} else {
				link.Rec, link.AmID, link.ApprovedVia = &rec, rec.Proposal.AmID, ApprovedControlPlane
				if rec.Approval != nil {
					link.ApprovedVia = rec.Approval.ApprovedVia
				}
				link.Note = s.checkRevision(id, k, rec, prev)
				link.OK = link.Note == ""
			}
		}
		c.OK = c.OK && link.OK
		c.Links = append(c.Links, link)
		prev = link
	}
	if after, err := s.revisionsPast(id, len(c.Links)); err != nil {
		return c, false, err
	} else if after != 0 {
		c.OK = false
		last := &c.Links[len(c.Links)-1]
		last.OK, last.Note = false, fmt.Sprintf("revision %d is kept, but revision %d is missing", after, len(c.Links)+1)
	}
	return c, true, nil
}

// checkRevision is "" when rec, read as revision k of session id, holds
// against prev, the revision before it; otherwise why it does not.
func (s Store) checkRevision(id string, k int, rec Revision, prev RevisionLink) string {
	switch {
	case rec.Revision != k || rec.SessionID != id:
		return fmt.Sprintf("the record names revision %d of %s", rec.Revision, rec.SessionID)
	case prev.SHA256 == "" || rec.Supersedes != Supersedes{Revision: k - 1, Path: prev.Path, SHA256: prev.SHA256}:
		return fmt.Sprintf("it does not supersede revision %d as kept now", k-1)
	case rec.Proposal.SessionID != id || rec.Proposal.BaseRevision != k-1 || rec.Proposal.BaseGrantSHA256 != prev.SHA256:
		return "its proposal was made on another base"
	case rec.Proposal.ProposalSHA256 != rec.Proposal.Digest():
		return "its proposal does not match its proposal_sha256"
	case rec.Approval == nil && rec.Proposal.AmID != "":
		return "it names a proposal and no approval"
	case rec.Approval != nil && rec.Proposal.AmID == "":
		return "it approves no proposal"
	}
	if (rec.Contract == nil) != (rec.ContractSHA256 == nil) {
		return "it names a contract without a digest, or a digest without a contract"
	}
	md, err := os.ReadFile(s.P.RevisionMarkdownPath(id, k))
	if err != nil {
		return fmt.Sprintf("its readable form cannot be read: %v", err)
	}
	if string(md) != rec.Markdown() {
		return "its readable form does not match its record"
	}
	switch {
	case rec.Contract != nil && *rec.Contract != s.P.RevisionGoalPath(id, k):
		return "its contract is not its own snapshot"
	case rec.Contract != nil:
		b, err := os.ReadFile(*rec.Contract)
		if err != nil {
			return fmt.Sprintf("its contract snapshot cannot be read: %v", err)
		}
		if ContractDigest(b) != *rec.ContractSHA256 {
			return "its contract snapshot does not match its digest"
		}
	}
	return ""
}

// revisionsPast is the lowest revision above k kept under grants/, 0 for
// none.
func (s Store) revisionsPast(id string, k int) (int, error) {
	ents, err := os.ReadDir(s.P.grantsDir(id))
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	low := 0
	for _, e := range ents {
		name, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || !strings.HasPrefix(name, "r") {
			continue
		}
		if n, err := strconv.Atoi(name[1:]); err == nil && n > k && (low == 0 || n < low) {
			low = n
		}
	}
	return low, nil
}

// PutRevision notarizes rec as the next revision of its session's grant,
// with snapshot the bytes of its contract (nil for none; linked from
// linkFrom when that file holds them): the snapshot and the readable form
// first, then the record, which commits it. Files a run that died before
// its record left are removed first. It refuses a revision that is not the
// one after the chain's head.
func (s Store) PutRevision(rec Revision, snapshot []byte, linkFrom string) error {
	id, k := rec.SessionID, rec.Revision
	if id == "" || k < 2 {
		return errors.New("a revision needs its session and a number above 1")
	}
	if _, err := os.Stat(s.P.RevisionPath(id, k)); err == nil {
		return fmt.Errorf("revision %d of %s is already kept", k, id)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if _, err := os.Stat(s.P.RevisionPath(id, k-1)); k > 2 && err != nil {
		return fmt.Errorf("revision %d of %s follows no kept revision %d: %v", k, id, k-1, err)
	}
	for _, p := range []string{s.P.RevisionGoalPath(id, k), s.P.RevisionMarkdownPath(id, k)} {
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("remove %s, left by a run that died before its record: %w", p, err)
		}
	}
	if (snapshot == nil) != (rec.Contract == nil) {
		return errors.New("a revision's contract and its snapshot go together")
	}
	if snapshot != nil {
		if err := linkOrWriteOnce(linkFrom, s.P.RevisionGoalPath(id, k), snapshot); err != nil {
			return err
		}
	}
	if err := writeOnce(s.P.RevisionMarkdownPath(id, k), []byte(rec.Markdown())); err != nil {
		return err
	}
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return writeOnce(s.P.RevisionPath(id, k), append(b, '\n'))
}

// linkOrWriteOnce makes path a hard link to from when from holds data,
// else writes data there once.
func linkOrWriteOnce(from, path string, data []byte) error {
	if from != "" {
		if b, err := os.ReadFile(from); err == nil && string(b) == string(data) {
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				return err
			}
			if err := os.Link(from, path); err == nil {
				return nil
			}
		}
	}
	return writeOnce(path, data)
}

// Markdown is rec as grants/r<K>.md: its metadata, the proposal's words as
// a verbatim quote, its releases, its contract, and its approval.
//
// It is total: a record whose contract and digest do not go together
// (which the chain reports broken) still renders, with "(none)" for the
// missing one.
func (rec Revision) Markdown() string {
	p := rec.Proposal
	var b strings.Builder
	fmt.Fprintf(&b, "# Grant revision r%d for Epic session %s\n\n", rec.Revision, rec.SessionID)
	fmt.Fprintf(&b, "- revision: %d\n", rec.Revision)
	fmt.Fprintf(&b, "- supersedes: r%d %s (sha256 %s)\n", rec.Supersedes.Revision, rec.Supersedes.Path, rec.Supersedes.SHA256)
	if rec.Approval == nil {
		// A direct revision: the control plane amended the grant in one phase.
		// Every kept revision is compared with this text byte for byte
		// (checkRevision): reworded, it breaks each chain the user approved.
		b.WriteString("- amendment: direct (the control plane amended the grant; no am-N)\n")
		fmt.Fprintf(&b, "- relayed_by: %s (%s) at %s\n", p.ProposedBy, core.GrantRelayer(p.ProposedRole), p.ProposedAt.UTC().Format(time.RFC3339))
		rec.markdownContract(&b)
		b.WriteString("- recorded_by: corex (read-only; written once when the control plane amended the grant)\n\n")
		b.WriteString("## The words with the amendment, relayed verbatim\n\n")
		quote(&b, p.Words, "(none relayed with the amendment)")
		rec.markdownRest(&b, p)
		return b.String()
	}
	a := rec.Approval
	fmt.Fprintf(&b, "- amendment: %s (proposal_sha256 %s)\n", p.AmID, p.ProposalSHA256)
	fmt.Fprintf(&b, "- proposed_by: %s (%s) at %s\n", p.ProposedBy, core.GrantRelayer(p.ProposedRole), p.ProposedAt.UTC().Format(time.RFC3339))
	fmt.Fprintf(&b, "- approved_via: %s\n", a.ApprovedVia)
	if a.ApprovedBy != nil {
		fmt.Fprintf(&b, "- approved_by: %s\n", *a.ApprovedBy)
	} else {
		// Every kept revision is compared with this text byte for byte
		// (checkRevision): reworded, it breaks each chain the user approved.
		b.WriteString("- approved_by: (none: a caller past the human gate)\n")
	}
	fmt.Fprintf(&b, "- approved_at: %s\n", a.ApprovedAt.UTC().Format(time.RFC3339))
	rec.markdownContract(&b)
	b.WriteString("- recorded_by: corex (read-only; written once when the amendment was approved)\n\n")
	b.WriteString("## The words with the proposal, relayed verbatim\n\n")
	quote(&b, p.Words, "(none relayed with the proposal)")
	b.WriteString("\n## The words with the approval, relayed verbatim\n\n")
	if a.ApprovedWords == nil {
		quote(&b, "", "(none relayed with the approval)")
	} else {
		quote(&b, *a.ApprovedWords, "(none relayed with the approval)")
	}
	rec.markdownRest(&b, p)
	return b.String()
}

// markdownContract is rec's contract and its digest as the two metadata
// lines of its Markdown, "(none)" for a missing one.
func (rec Revision) markdownContract(b *strings.Builder) {
	if rec.Contract != nil || rec.ContractSHA256 != nil {
		fmt.Fprintf(b, "- contract: %s\n- contract_sha256: %s\n", orNone(deref(rec.Contract)), orNone(deref(rec.ContractSHA256)))
		return
	}
	b.WriteString("- contract: (none)\n- contract_sha256: (none)\n")
}

// markdownRest is the rest of a revision's Markdown after its words: its
// releases and its contract.
func (rec Revision) markdownRest(b *strings.Builder, p Amendment) {
	b.WriteString("\n## Releases\n\n")
	if len(p.Releases) == 0 {
		b.WriteString("(none: no reserved action is released)\n")
	}
	for _, r := range p.Releases {
		fmt.Fprintf(b, "- %s = %s\n", r.Item, r.Target)
	}
	b.WriteString("\n## Contract\n\n")
	switch {
	case rec.Contract == nil:
		b.WriteString("(none: the words of the grant are the brief)\n")
	case p.ContractSHA256 != nil:
		fmt.Fprintf(b, "Run the goal contract at %s, this revision's own snapshot of the new contract the amendment carried; its SHA-256 is %s.\n", *rec.Contract, orNone(deref(rec.ContractSHA256)))
	default:
		fmt.Fprintf(b, "Run the goal contract at %s, this revision's own snapshot of revision %d's contract, checked as it was copied; its SHA-256 is %s.\n", *rec.Contract, rec.Supersedes.Revision, orNone(deref(rec.ContractSHA256)))
	}
}

func quote(b *strings.Builder, text, none string) {
	if text == "" {
		b.WriteString(none + "\n")
		return
	}
	for _, line := range strings.Split(text, "\n") {
		if line == "" {
			b.WriteString(">\n")
			continue
		}
		b.WriteString("> " + line + "\n")
	}
}

// AmendIndexEntry names the session of the amendment AmID of a Hub, and the
// op id it was proposed under.
type AmendIndexEntry struct {
	AmID      string `json:"am_id"`
	SessionID string `json:"session_id"`
	OpID      string `json:"op_id"`
}

// AmendIndex is the Hub directory hubDir's amendments, by number.
func (s Store) AmendIndex(hubDir string) ([]AmendIndexEntry, error) {
	dir := s.P.amendIndexDir(hubDir)
	ents, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []AmendIndexEntry
	for _, e := range ents {
		name, ok := strings.CutSuffix(e.Name(), ".json")
		if _, isAm := AmendNumber(name); !ok || !isAm {
			continue
		}
		var x AmendIndexEntry
		if ok, err := readJSON(filepath.Join(dir, e.Name()), &x); err != nil {
			return nil, err
		} else if ok && x.AmID == name {
			out = append(out, x)
		}
	}
	slices.SortFunc(out, func(a, b AmendIndexEntry) int {
		na, _ := AmendNumber(a.AmID)
		nb, _ := AmendNumber(b.AmID)
		return na - nb
	})
	return out, nil
}

// ReserveAmendment takes the next amendment number of the Hub directory
// hubDir for session's proposal under opID, and returns its id. The number
// is taken by writing its index entry once, so two writers never share one.
func (s Store) ReserveAmendment(hubDir, session, opID string) (string, error) {
	if hubDir == "" || session == "" || opID == "" {
		return "", errors.New("an amendment needs its Hub, its session, and its op id")
	}
	all, err := s.AmendIndex(hubDir)
	if err != nil {
		return "", err
	}
	next := 1
	if len(all) > 0 {
		n, _ := AmendNumber(all[len(all)-1].AmID)
		next = n + 1
	}
	for ; ; next++ {
		id := "am-" + strconv.Itoa(next)
		b, err := json.Marshal(AmendIndexEntry{AmID: id, SessionID: session, OpID: opID})
		if err != nil {
			return "", err
		}
		path := filepath.Join(s.P.amendIndexDir(hubDir), id+".json")
		if _, err := os.Stat(path); err == nil {
			continue
		}
		if err := writeOnce(path, append(b, '\n')); err != nil {
			if _, statErr := os.Stat(path); statErr == nil {
				continue // another writer took it
			}
			return "", err
		}
		return id, nil
	}
}

// AmendmentOp binds a request's --op-id to the request kept for it: the
// canonical am-N (another request's, when this one coalesced into it) and the
// caller's own input. A replay of the same call answers that request; other
// input under the op id is a conflict, whether or not the request is still
// pending.
type AmendmentOp struct {
	OpID           string    `json:"op_id"`
	AmID           string    `json:"am_id"`
	SessionID      string    `json:"session_id"`
	Words          string    `json:"words"`
	Releases       []Release `json:"releases"`
	ContractSHA256 *string   `json:"contract_sha256"`
	SourceGoalPath *string   `json:"source_goal_path"`
}

// amendOpDir holds the Hub's op id bindings, apart from the am-N index.
func (p Paths) amendOpDir(hubDir string) string {
	return filepath.Join(p.amendIndexDir(hubDir), "op")
}

func (p Paths) amendOpPath(hubDir, opID string) string {
	return filepath.Join(p.amendOpDir(hubDir), ContractDigest([]byte(opID))+".json")
}

// PutAmendmentOp binds op.OpID to op.AmID under its Hub, once: an op id
// already bound keeps its first request.
func (s Store) PutAmendmentOp(hubDir string, op AmendmentOp) error {
	if hubDir == "" || op.OpID == "" || op.AmID == "" || op.SessionID == "" {
		return errors.New("an op binding needs its Hub, its op id, its request, and its session")
	}
	if op.Releases == nil {
		op.Releases = []Release{}
	}
	b, err := json.Marshal(op)
	if err != nil {
		return err
	}
	return writeOnce(s.P.amendOpPath(hubDir, op.OpID), append(b, '\n'))
}

// AmendmentOpFor reads the binding of opID under hubDir; ok is false when
// none is kept.
func (s Store) AmendmentOpFor(hubDir, opID string) (AmendmentOp, bool, error) {
	var op AmendmentOp
	if opID == "" {
		return op, false, nil
	}
	ok, err := readJSON(s.P.amendOpPath(hubDir, opID), &op)
	if err != nil {
		return op, false, fmt.Errorf("the op binding %s: %w", opID, err)
	}
	return op, ok && op.OpID == opID, nil
}

// PutAmendment keeps a as its session's proposal, with goal its --goal
// bytes (nil for none): the snapshot first, then the record, which commits
// it. A snapshot a run that died before its record left is removed first.
func (s Store) PutAmendment(a Amendment, goal []byte) error {
	if a.SessionID == "" || a.HubDir == "" || a.AmID == "" || a.ProposalSHA256 == "" {
		return errors.New("a proposal needs its session, its Hub, its id, and its digest")
	}
	if (goal == nil) != (a.ContractSHA256 == nil) {
		return errors.New("a proposal's contract and its digest go together")
	}
	if _, ok, err := s.Amendment(a.SessionID, a.HubDir, a.AmID); err != nil {
		return err
	} else if ok {
		return fmt.Errorf("%s of %s is already kept", a.AmID, a.SessionID)
	}
	gpath := s.P.AmendmentGoalPath(a.SessionID, a.HubDir, a.AmID)
	if err := os.Remove(gpath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove %s, left by a run that died before its record: %w", gpath, err)
	}
	if goal != nil {
		if err := writeOnce(gpath, goal); err != nil {
			return err
		}
	}
	b, err := json.Marshal(a)
	if err != nil {
		return err
	}
	return writeOnce(s.P.AmendmentPath(a.SessionID, a.HubDir, a.AmID), append(b, '\n'))
}

// Amendment reads the proposal am, made through hubDir, of session id; ok
// is false when none is kept.
func (s Store) Amendment(id, hubDir, am string) (Amendment, bool, error) {
	var a Amendment
	ok, err := readJSON(s.P.AmendmentPath(id, hubDir, am), &a)
	if err != nil {
		return a, false, fmt.Errorf("the proposal %s of %s: %w", am, id, err)
	}
	return a, ok, nil
}

// Amendments reads every proposal of session id, through any Hub, ordered
// by Hub and number.
func (s Store) Amendments(id string) ([]Amendment, error) {
	root := filepath.Join(s.P.SessionDir(id), "amendments")
	hubs, err := os.ReadDir(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Amendment
	for _, h := range hubs {
		if !h.IsDir() {
			continue
		}
		ents, err := os.ReadDir(filepath.Join(root, h.Name()))
		if err != nil {
			return nil, err
		}
		var mine []Amendment
		for _, e := range ents {
			name, ok := strings.CutSuffix(e.Name(), ".json")
			if _, isAm := AmendNumber(name); !ok || !isAm {
				continue
			}
			var a Amendment
			if ok, err := readJSON(filepath.Join(root, h.Name(), e.Name()), &a); err != nil {
				return nil, fmt.Errorf("the proposal %s of %s: %w", name, id, err)
			} else if ok && a.AmID == name && hubDirHash(a.HubDir) == h.Name() {
				mine = append(mine, a)
			}
		}
		slices.SortFunc(mine, func(a, b Amendment) int {
			na, _ := AmendNumber(a.AmID)
			nb, _ := AmendNumber(b.AmID)
			return na - nb
		})
		out = append(out, mine...)
	}
	return out, nil
}

// AmendOutcome reads what became of the amendment am, made through hubDir,
// of session id; ok is false while it is proposed.
func (s Store) AmendOutcome(id, hubDir, am string) (AmendOutcome, bool, error) {
	var o AmendOutcome
	ok, err := readJSON(s.P.amendmentOutcomePath(id, hubDir, am), &o)
	if err != nil {
		return o, false, fmt.Errorf("the outcome of %s of %s: %w", am, id, err)
	}
	return o, ok, nil
}

// PutAmendOutcome records o as what became of the amendment am, made
// through hubDir, of session id, once: when an outcome is kept already,
// that one is returned and o is dropped.
func (s Store) PutAmendOutcome(id, hubDir, am string, o AmendOutcome) (AmendOutcome, error) {
	if o.State != AmendApproved && o.State != AmendDropped && o.State != AmendVoid {
		return o, fmt.Errorf("an amendment ends approved, dropped, or void, not %q", o.State)
	}
	if kept, ok, err := s.AmendOutcome(id, hubDir, am); err != nil || ok {
		return kept, err
	}
	o.At = o.At.UTC()
	b, err := json.Marshal(o)
	if err != nil {
		return o, err
	}
	if err := writeOnce(s.P.amendmentOutcomePath(id, hubDir, am), append(b, '\n')); err != nil {
		if kept, ok, rerr := s.AmendOutcome(id, hubDir, am); rerr == nil && ok {
			return kept, nil
		}
		return o, err
	}
	return o, nil
}

// closingPath is the fence a close of session id writes before it kills
// the Epic's session.
func (p Paths) closingPath(id string) string { return filepath.Join(p.SessionDir(id), "closing.json") }

// Closing is the fence a close of an Epic leaves before its first
// destructive step: once it is kept, the Epic's grant no longer changes,
// whether or not that close finished.
type Closing struct {
	At   time.Time `json:"at"`
	OpID string    `json:"op_id,omitempty"`
}

// MarkClosing keeps the fence of a close of session id, once.
func (s Store) MarkClosing(id string, c Closing) error {
	if _, ok, err := s.ClosingOf(id); err != nil || ok {
		return err
	}
	c.At = c.At.UTC()
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	if err := writeOnce(s.P.closingPath(id), append(b, '\n')); err != nil {
		if _, ok, rerr := s.ClosingOf(id); rerr == nil && ok {
			return nil
		}
		return err
	}
	return nil
}

// ClosingOf reads the close fence of session id; ok is false when no close
// of it began.
func (s Store) ClosingOf(id string) (Closing, bool, error) {
	var c Closing
	ok, err := readJSON(s.P.closingPath(id), &c)
	return c, ok, err
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
