package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// A running Epic's grant changes only through an amendment, in two phases:
// any Operator proposes an immutable am-N (`epic amend <session>`), and an
// approver (approvalRoute) approves it (`epic amend approve am-N`), which
// notarizes the grant's next revision (store.PutRevision) chained to the
// head the proposal was made on, keeps an amendment entry in the Hub's
// inbox, and mails the Epic's live lead a notice pointing at it. Removing
// authority needs no approver: any Operator drops a proposal. Everything is
// decided under LockEpicLifecycle, the lock that also serializes close, so
// an approval either commits before the Epic closes or finds it closed.
//
// The notice is a pointer and grants nothing: the lead takes its scope from
// the head revision `epic grant` returns, which every reader verifies.

// AmendRequest is `epic amend <session>`: the Hub it goes through ("" for
// the Operator's own), the Epic, and at least one of a new contract (Goal,
// its bytes, read from GoalPath, "" when piped), the user's words (Asked),
// and releases ("<item>=<target>"). OpID names it: a retry with the same
// input replays it. With none, the proposal is named by a fresh op id
// (auto:<hex>) the result returns, which a retry passes to replay it.
type AmendRequest struct {
	Hub      string
	Session  string
	Goal     []byte
	GoalPath string
	Asked    string
	Releases []string
	OpID     string
	DryRun   bool
}

// AmendResult is a proposal kept (or, with DryRun, the one that would be).
type AmendResult struct {
	AmID         string `json:"am_id"`
	SessionID    string `json:"session_id"`
	Hub          string `json:"hub"`
	BaseRevision int    `json:"base_revision"`
	// BaseGrantSHA256 is the grant revision the proposal is made on, which
	// the user's approval checks is still the head.
	BaseGrantSHA256 string `json:"base_grant_sha256,omitempty"`
	ProposalSHA256  string `json:"proposal_sha256"`
	// Seq is the proposal's entry in the Hub's inbox.
	Seq      int64  `json:"seq,omitempty"`
	OpID     string `json:"op_id"`
	Replayed bool   `json:"replayed,omitempty"`
	DryRun   bool   `json:"dry_run,omitempty"`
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

// ProposeAmendment keeps the Operator's (ResolveOperator) proposal for an
// Epic linked to its Hub, made on the grant's head now, and its entry in
// the Hub's inbox (amendment/proposed), then rings the Hub's personal
// agent. It refuses a closed Epic. The same op id with the same input
// replays the proposal it kept; with other input it is op_id_reused.
func (e Env) ProposeAmendment(ctx context.Context, getenv func(string) string, r AmendRequest) (AmendResult, error) {
	op, err := e.ResolveOperator(getenv)
	if err != nil {
		return AmendResult{}, err
	}
	if err := ValidOpID(r.OpID); err != nil {
		return AmendResult{}, err
	}
	// A dry run with nothing to propose still shows the grant head a
	// proposal would be made on.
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
	link, err := e.relayLink(scope, r.Session)
	if err != nil {
		return AmendResult{}, err
	}
	if r.OpID == "" && !r.DryRun {
		// Like the other mutating commands, --op-id is optional: a proposal
		// without one is new, named by an op id no other proposal has.
		if r.OpID, err = autoOpID(); err != nil {
			return AmendResult{}, err
		}
	}
	want := store.Amendment{SessionID: r.Session, HubDir: link.Hub.Dir(), ProposedBy: op.By(), ProposedRole: op.GrantRole(),
		OpID: r.OpID, Words: r.Asked, Releases: releases}
	if r.Goal != nil {
		sum := store.ContractDigest(r.Goal)
		want.ContractSHA256 = &sum
		if r.GoalPath != "" {
			p := r.GoalPath
			want.SourceGoalPath = &p
		}
	}
	unlock, err := e.Store.LockEpicLifecycle(ctx)
	if err != nil {
		return AmendResult{}, err
	}
	res, kept, err := e.propose(ctx, want, r.Goal, r.DryRun)
	unlock()
	if kept != nil {
		e.ringHub(ctx, *kept)
	}
	return res, err
}

// propose is ProposeAmendment's record of want under LockEpicLifecycle;
// kept is its inbox entry, for the caller to ring once unlocked.
func (e Env) propose(ctx context.Context, want store.Amendment, goal []byte, dryRun bool) (AmendResult, *store.HubInboxEntry, error) {
	res := AmendResult{SessionID: want.SessionID, Hub: want.HubDir, OpID: want.OpID, DryRun: dryRun}
	if err := e.refuseClosed(want.SessionID); err != nil {
		return res, nil, err
	}
	index, err := e.Store.AmendIndex(want.HubDir)
	if err != nil {
		return res, nil, err
	}
	amID := ""
	if i := slices.IndexFunc(index, func(x store.AmendIndexEntry) bool { return want.OpID != "" && x.OpID == want.OpID }); i >= 0 {
		x := index[i]
		a, ok, err := e.Store.Amendment(x.SessionID, want.HubDir, x.AmID)
		switch {
		case err != nil:
			return res, nil, err
		case ok && !sameProposal(a, want):
			return res, nil, refusal(fault.Conflict, "op_id_reused", "--op-id %q already proposed %s, with other input", want.OpID, a.AmID)
		case ok:
			res.AmID, res.BaseRevision, res.BaseGrantSHA256, res.ProposalSHA256, res.Replayed = a.AmID, a.BaseRevision, a.BaseGrantSHA256, a.ProposalSHA256, true
			if dryRun {
				return res, nil, nil
			}
			kept, err := e.noteAmendment(ctx, a, store.AmendProposed, 0, a.ProposedBy, "")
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
	res.BaseRevision, res.BaseGrantSHA256 = head.Revision, head.SHA256
	if goal != nil {
		if err := checkReplacement(string(goal), chain, head.Revision); err != nil {
			return res, nil, err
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
	res.AmID, res.ProposalSHA256 = a.AmID, a.ProposalSHA256
	kept, err := e.noteAmendment(ctx, a, store.AmendProposed, 0, a.ProposedBy, "")
	if kept != nil {
		res.Seq = kept.Seq
	}
	if err != nil {
		// Only its op id finishes it: without one, a retry proposes another.
		err = fmt.Errorf("%s is kept; %w (run the same command again with --op-id %s)", a.AmID, err, a.OpID)
	}
	return res, kept, err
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
	o, ok, err := e.Store.AmendOutcome(a.SessionID, a.HubDir, a.AmID)
	if err != nil {
		return v, err
	}
	if ok {
		at := o.At
		v.State, v.StateAt, v.Revision, v.Reason = o.State, &at, o.Revision, o.Reason
		return v, nil
	}
	if c, ok, err := e.Store.GrantChain(a.SessionID); err != nil {
		return v, err
	} else if k := c.Approved(a.HubDir, a.AmID); ok && k > 0 {
		// Approved by a run that died before it recorded the outcome.
		v.State, v.Revision = store.AmendApproved, k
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

// AmendShow is `epic amend show`: the proposal, what became of it, and the
// structured diff from its base revision: each contract section (GOAL,
// CONTEXT, SCOPE, BOUNDARIES with Reserved, DONE WHEN with its commands in
// full), the releases, and the words. Goal is the whole new contract, nil when the
// proposal carries none.
type AmendShow struct {
	AmendView
	Base     AmendSide     `json:"base"`
	Sections []SectionDiff `json:"sections"`
	Goal     *string       `json:"goal"`
	Markdown string        `json:"markdown"`
}

// sectionNames are the sections of a goal contract in its order: those a
// goal file is parsed into, and those a diff shows.
var sectionNames = []string{"GOAL", "CONTEXT", "SCOPE", "BOUNDARIES", "DONE WHEN"}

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
		fmt.Fprintf(&b, "Approve exactly this proposal with: corex epic amend approve %s --expected-sha256 %s --asked \"<the user's words>\"\n", s.AmID, s.ProposalSHA256)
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

// ApproveRequest is `epic amend approve am-N`: the proposal, its
// proposal_sha256 as the approver saw it, the user's words (Asked), the
// bridge's label (Via, "her-weixin" or ""), and an op id.
type ApproveRequest struct {
	Hub            string
	AmID           string
	ExpectedSHA256 string
	Asked          string
	Via            string
	OpID           string
	DryRun         bool
}

// ViaHerWeixin is the --via label of the WeChat bridge.
const ViaHerWeixin = "her-weixin"

// ApproveResult is the approval's receipt: the revision it made, the
// proposal as proposed (its proposer and words), and the approval apart
// from it (approved_via, approved_by, approved_words). Voided are the
// pending proposals of the Epic this call voided (stale_base) as it moved
// the head past them: a replay voids none again and lists none, so read
// every proposal's state with `epic amend list --all`. Notice is what
// became of the lead's notice. Replayed says the proposal was approved already and
// this is that receipt.
type ApproveResult struct {
	AmID           string       `json:"am_id"`
	SessionID      string       `json:"session_id"`
	Hub            string       `json:"hub"`
	Revision       int          `json:"revision"`
	GrantPath      string       `json:"grant_path"`
	GrantSHA256    string       `json:"grant_sha256"`
	Contract       *string      `json:"contract"`
	ContractSHA256 *string      `json:"contract_sha256"`
	ProposalSHA256 string       `json:"proposal_sha256"`
	ProposedBy     core.Handle  `json:"proposed_by"`
	ProposedRole   string       `json:"proposed_role"`
	Words          string       `json:"words"`
	ApprovedAt     time.Time    `json:"approved_at"`
	ApprovedVia    string       `json:"approved_via"`
	ApprovedBy     *core.Handle `json:"approved_by"`
	ApprovedWords  *string      `json:"approved_words"`
	Voided         []string     `json:"voided"`
	Notice         *LeadNotice  `json:"notice,omitempty"`
	Replayed       bool         `json:"replayed,omitempty"`
	DryRun         bool         `json:"dry_run,omitempty"`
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

// approvalRoute is how op's approval r is recorded (Approval.ApprovedVia), or
// why it may not approve: an approval is the record of the user's yes, so it
// comes from the user, or from an agent on record that passes their words.
//
//   - The user (Operator.User): human_gate, or with --via her-weixin, the
//     WeChat bridge's label, owner_challenge.
//   - An agent on record, with --asked: attended_personal for a personal
//     agent, interactive_agent for a standalone one. It approves as itself, so
//     --via is refused.
//   - A harness no hook adopted (a headless session, a Desktop app's agent) is
//     refused: no record says whose words it passes, and no handle would name
//     it.
//
// The caller chooses no route: the records and the process tree do.
func approvalRoute(op Operator, r ApproveRequest) (string, error) {
	switch {
	case r.Via != "" && r.Via != ViaHerWeixin:
		return "", fmt.Errorf("%w: --via is %q or nothing", ErrUsage, ViaHerWeixin)
	case op.User() && r.Via == ViaHerWeixin:
		return store.ApprovedOwnerChallenge, nil
	case op.User():
		return store.ApprovedHumanGate, nil
	case op.Agent == nil:
		return "", guardRefused(GuardOperatorOnly, approverHint, "this command runs in or under a %s session corex has no record of, and an amendment is approved by the user or by an agent on record", op.Harness)
	case r.Via != "":
		return "", fmt.Errorf("%w: --via labels the WeChat bridge's approval; %s approves as itself", ErrUsage, op.Agent.Handle)
	case strings.TrimSpace(r.Asked) == "":
		return "", fault.New(fault.ConfirmationRequired, "an agent approves an amendment only on the user's explicit words in this conversation (--asked \"<their words>\"), after showing them `epic amend show %s`", r.AmID).
			WithCause(ErrRefused).With("reason", "asked_required")
	case op.Personal():
		return store.ApprovedAttendedPersonal, nil
	}
	return store.ApprovedInteractiveAgent, nil
}

const approverHint = "an amendment is approved by the user in a terminal of their own, by the WeChat bridge on their challenge reply, or on their words (--asked) by their personal agent or a top-level agent they started"

// ApproveAmendment approves the amendment r.AmID for the Operator that may
// (approvalRoute): under LockEpicLifecycle it checks the proposal is
// intact and the one the approver saw (r.ExpectedSHA256), the Epic open
// and linked to the Hub, the grant's head still the proposal's base, and
// the contract the revision runs unchanged (the proposal's snapshot, or
// the base revision's contract, checked against its digest), then
// notarizes the next revision, records the outcome, keeps the inbox entry,
// and voids the Epic's other pending proposals it moved the head past.
// Once unlocked it mails the live lead the notice.
//
// An approval already made replays its receipt (Replayed), even after the
// Epic closed, and sends the notice again; it finishes what a run that died
// after the revision left undone. A dropped or void proposal is a conflict,
// and so is a stale base (stale_base), which voids the proposal.
func (e Env) ApproveAmendment(ctx context.Context, getenv func(string) string, r ApproveRequest) (ApproveResult, error) {
	op, err := e.ResolveOperator(getenv)
	if err != nil {
		return ApproveResult{}, err
	}
	via, err := approvalRoute(op, r)
	if err != nil {
		return ApproveResult{}, err
	}
	if err := ValidOpID(r.OpID); err != nil {
		return ApproveResult{}, err
	}
	scope, err := e.amendScope(op, r.Hub)
	if err != nil {
		return ApproveResult{}, err
	}
	a, err := e.amendment(scope.hubDir, r.AmID)
	if err != nil {
		return ApproveResult{}, err
	}
	if a.ProposalSHA256 != a.Digest() {
		return ApproveResult{}, refusal(fault.Conflict, "proposal_changed", "%s no longer matches its proposal_sha256: it was changed after it was proposed", a.AmID)
	}
	if r.ExpectedSHA256 != a.ProposalSHA256 {
		return ApproveResult{}, refusal(fault.Conflict, "sha_mismatch", "%s is %s, not the %s you approve: run `epic amend show %s` again", a.AmID, a.ProposalSHA256, r.ExpectedSHA256, a.AmID)
	}
	approval := store.Approval{ApprovedVia: via, OpID: r.OpID}
	if op.Agent != nil {
		approval.ApprovedBy = &op.Agent.Handle
	}
	if words := r.Asked; strings.TrimSpace(words) != "" {
		approval.ApprovedWords = &words
	}
	unlock, err := e.Store.LockEpicLifecycle(ctx)
	if err != nil {
		return ApproveResult{}, err
	}
	res, err := e.approve(ctx, scope, a, approval, r.DryRun)
	unlock()
	if err != nil || r.DryRun {
		return res, err
	}
	n := e.noticeRevision(ctx, res)
	res.Notice = &n
	return res, nil
}

// approve is ApproveAmendment's commit under LockEpicLifecycle.
func (e Env) approve(ctx context.Context, scope cockpitScope, a store.Amendment, approval store.Approval, dryRun bool) (ApproveResult, error) {
	res := ApproveResult{AmID: a.AmID, SessionID: a.SessionID, Hub: a.HubDir, DryRun: dryRun}
	chain, err := e.grantChain(a.SessionID)
	if err != nil {
		return res, err
	}
	if k := chain.Approved(a.HubDir, a.AmID); k > 0 {
		if dryRun {
			return e.receipt(chain, k, true, res)
		}
		return e.finishApproval(ctx, chain, k, true, res)
	}
	if o, ok, err := e.Store.AmendOutcome(a.SessionID, a.HubDir, a.AmID); err != nil {
		return res, err
	} else if ok {
		reason := "amend_" + o.State
		if o.State == store.AmendVoid && (o.Reason == "stale_base" || o.Reason == "epic_closed") {
			reason = o.Reason
		}
		return res, refusal(fault.Conflict, reason, "%s is %s (%s), and is never approved", a.AmID, o.State, cmpOr(o.Reason, "no reason recorded"))
	}
	if err := e.refuseClosed(a.SessionID); err != nil {
		if !dryRun {
			_, _ = e.voidAmendment(ctx, chain, a, "epic_closed")
		}
		return res, err
	}
	if _, err := e.relayLink(scope, a.SessionID); err != nil {
		return res, err
	}
	head := chain.Head()
	if head.Revision != a.BaseRevision || head.SHA256 != a.BaseGrantSHA256 {
		if !dryRun {
			if _, err := e.voidAmendment(ctx, chain, a, "stale_base"); err != nil {
				return res, err
			}
		}
		return res, refusal(fault.Conflict, "stale_base", "%s was proposed on r%d, and the grant's head is r%d now: %s is void; propose again on r%d", a.AmID, a.BaseRevision, head.Revision, a.AmID, head.Revision).
			With("head_revision", head.Revision)
	}
	// The contract first: a words-only revision over a contract that moved
	// is contract_drift, whichever revision's snapshot it is.
	snapshot, linkFrom, err := e.revisionContract(chain, a)
	if err != nil {
		return res, err
	}
	if !chain.OK {
		return res, refusal(fault.Conflict, "chain_broken", "the grant chain of %s does not verify (%s); it is not extended", a.SessionID, brokenLinks(chain))
	}
	k := head.Revision + 1
	rec := store.Revision{Revision: k, SessionID: a.SessionID, Supersedes: store.Supersedes{Revision: head.Revision, Path: head.Path, SHA256: head.SHA256},
		Proposal: a, Approval: approval}
	rec.Approval.ApprovedAt = e.Now().UTC()
	if snapshot != nil {
		path, sum := e.Paths.RevisionGoalPath(a.SessionID, k), store.ContractDigest(snapshot)
		rec.Contract, rec.ContractSHA256 = &path, &sum
	}
	if dryRun {
		res = fillReceipt(res, rec, e.Paths.RevisionMarkdownPath(a.SessionID, k), "")
		res.Voided = []string{}
		return res, nil
	}
	if err := e.Store.PutRevision(rec, snapshot, linkFrom); err != nil {
		return res, fmt.Errorf("notarize r%d of %s: %w", k, a.SessionID, err)
	}
	if chain, err = e.grantChain(a.SessionID); err != nil {
		return res, err
	}
	return e.finishApproval(ctx, chain, k, false, res)
}

// revisionContract is the contract revision-to-be of a runs, checked now:
// a's own snapshot (linked from its file), or the base revision's contract
// read and checked against its digest (contract_drift when it moved); nil
// when there is none.
func (e Env) revisionContract(chain store.GrantChain, a store.Amendment) (snapshot []byte, linkFrom string, err error) {
	if a.ContractSHA256 != nil {
		path := e.Paths.AmendmentGoalPath(a.SessionID, a.HubDir, a.AmID)
		b, err := os.ReadFile(path)
		if err != nil || store.ContractDigest(b) != *a.ContractSHA256 {
			return nil, "", refusal(fault.Conflict, "contract_drift", "the snapshot of %s's new contract (%s) no longer matches its digest", a.AmID, path)
		}
		return b, path, nil
	}
	path, sum := contractOf(chain, a.BaseRevision)
	if path == "" {
		return nil, "", nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, "", refusal(fault.Conflict, "contract_drift", "r%d's contract %s cannot be read (%v), so the revision cannot keep it", a.BaseRevision, path, err)
	}
	if store.ContractDigest(b) != sum {
		return nil, "", refusal(fault.Conflict, "contract_drift", "r%d's contract %s changed since it was notarized (sha256 %s, recorded %s); a revision with no --goal keeps only that contract", a.BaseRevision, path, store.ContractDigest(b), sum)
	}
	return b, "", nil
}

// finishApproval records what follows revision k of chain, the approval of
// its proposal: the outcome, the inbox entry, and the void of every other
// pending proposal of the Epic made below it; then returns the receipt.
// Each step keeps what is kept already, so a replay finishes a run that
// died part way.
func (e Env) finishApproval(ctx context.Context, chain store.GrantChain, k int, replayed bool, res ApproveResult) (ApproveResult, error) {
	rec := chain.RevisionOf(k)
	a := rec.Proposal
	if err := e.recordApproved(ctx, chain, k); err != nil {
		return res, fmt.Errorf("r%d is notarized; %w (approve again to finish)", k, err)
	}
	voided, err := e.voidSiblings(ctx, chain, a, k)
	if err != nil {
		return res, fmt.Errorf("r%d is notarized; %w (approve again to finish)", k, err)
	}
	out, err := e.receipt(chain, k, replayed, res)
	out.Voided = voided
	return out, err
}

// receipt is the receipt of revision k of chain.
func (e Env) receipt(chain store.GrantChain, k int, replayed bool, res ApproveResult) (ApproveResult, error) {
	link := chain.Links[k-1]
	res = fillReceipt(res, *link.Rec, e.Paths.RevisionMarkdownPath(chain.SessionID, k), link.SHA256)
	res.Replayed = replayed
	if res.Voided == nil {
		res.Voided = []string{}
	}
	return res, nil
}

func fillReceipt(res ApproveResult, rec store.Revision, grantPath, sum string) ApproveResult {
	p, ap := rec.Proposal, rec.Approval
	res.Revision, res.GrantPath, res.GrantSHA256, res.Contract, res.ContractSHA256 = rec.Revision, grantPath, sum, rec.Contract, rec.ContractSHA256
	res.ProposalSHA256, res.ProposedBy, res.ProposedRole, res.Words = p.ProposalSHA256, p.ProposedBy, p.ProposedRole, p.Words
	res.ApprovedAt, res.ApprovedVia, res.ApprovedBy, res.ApprovedWords = ap.ApprovedAt, ap.ApprovedVia, ap.ApprovedBy, ap.ApprovedWords
	return res
}

// recordApproved records what revision k of chain approved: its
// proposal's outcome, and its entry in the Hub's inbox. A run that died
// after the revision and before these leaves them for whoever comes next:
// the approval replayed, or a void that finds the proposal approved.
func (e Env) recordApproved(ctx context.Context, chain store.GrantChain, k int) error {
	rec := chain.RevisionOf(k)
	a := rec.Proposal
	if o, err := e.Store.PutAmendOutcome(a.SessionID, a.HubDir, a.AmID, store.AmendOutcome{State: store.AmendApproved, At: rec.Approval.ApprovedAt, Revision: k}); err != nil {
		return err
	} else if o.State != store.AmendApproved || o.Revision != k {
		return fmt.Errorf("%s is recorded %s, yet r%d approved it", a.AmID, o.State, k)
	}
	by := core.UserHandle
	if rec.Approval.ApprovedBy != nil {
		by = *rec.Approval.ApprovedBy
	}
	_, err := e.noteAmendment(ctx, a, store.AmendApproved, k, by, "")
	return err
}

// voidSiblings voids every pending proposal of a's Epic, through any Hub,
// but a, made on a revision below k, the head a's approval made: its base
// is gone (stale_base). It returns those this run voided.
func (e Env) voidSiblings(ctx context.Context, chain store.GrantChain, a store.Amendment, k int) ([]string, error) {
	all, err := e.Store.Amendments(a.SessionID)
	if err != nil {
		return nil, err
	}
	voided := []string{}
	for _, s := range all {
		if s.HubDir == a.HubDir && s.AmID == a.AmID || s.BaseRevision >= k {
			continue
		}
		changed, err := e.voidAmendment(ctx, chain, s, "stale_base")
		if err != nil {
			return voided, err
		}
		if changed {
			voided = append(voided, s.AmID)
		}
	}
	return voided, nil
}

// voidAmendment records a void for reason, unless an outcome is recorded
// already, and keeps the void in the Hub's inbox; changed says this run
// voided it. A proposal chain holds a revision of is approved, never void:
// its approval is recorded instead, finishing the run that made it.
func (e Env) voidAmendment(ctx context.Context, chain store.GrantChain, a store.Amendment, reason string) (bool, error) {
	if k := chain.Approved(a.HubDir, a.AmID); k > 0 {
		return false, e.recordApproved(ctx, chain, k)
	}
	o, kept, err := e.Store.AmendOutcome(a.SessionID, a.HubDir, a.AmID)
	if err != nil {
		return false, err
	}
	if !kept {
		if o, err = e.Store.PutAmendOutcome(a.SessionID, a.HubDir, a.AmID, store.AmendOutcome{State: store.AmendVoid, At: e.Now(), Reason: reason}); err != nil {
			return false, err
		}
	}
	if o.State != store.AmendVoid {
		return false, nil
	}
	_, err = e.noteAmendment(ctx, a, store.AmendVoid, 0, adapterHandle, o.Reason)
	return !kept, err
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
	chain, _, err := e.Store.GrantChain(session)
	if err != nil {
		return nil, err
	}
	voided := []string{}
	for _, a := range all {
		changed, err := e.voidAmendment(ctx, chain, a, reason)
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
			_, err = e.noteAmendment(ctx, a, store.AmendDropped, 0, op.By(), "")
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
	if _, err := e.Store.PutAmendOutcome(a.SessionID, a.HubDir, a.AmID, store.AmendOutcome{State: store.AmendDropped, At: e.Now()}); err != nil {
		return res, err
	}
	_, err = e.noteAmendment(ctx, a, store.AmendDropped, 0, op.By(), "")
	return res, err
}

// noteAmendment keeps the amendment a's state in its Hub's inbox, once
// (amendment:<session>:<am-N>:<state>), and returns the entry.
func (e Env) noteAmendment(ctx context.Context, a store.Amendment, state string, revision int, by core.Handle, reason string) (*store.HubInboxEntry, error) {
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
	x, _, err := e.Store.AppendHubInbox(ctx, a.HubDir, store.HubInboxEntry{Epic: a.SessionID, HubKey: key, Kind: store.InboxAmendment,
		Subject: a.AmID + " " + state, Body: body, By: by, HandBackSeq: seq, AmendID: a.AmID, AmendState: state, GrantRevision: revision,
		DedupeKey: "amendment:" + a.SessionID + ":" + a.AmID + ":" + state}, e.Now())
	if err != nil {
		return nil, fmt.Errorf("keep %s %s in the Hub's inbox: %w", a.AmID, state, err)
	}
	if err := e.reconcileAmendmentsLocked(ctx, a.SessionID, e.Now(), false); err != nil {
		return &x, fmt.Errorf("project %s %s to Epic state: %w", a.AmID, state, err)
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
// the revision res names, under the Hub link it travels (the Operator's
// relay, hub:<seq> of the approval's inbox entry). A notice is sent on
// every approval and every replay of one; a lead that is gone reads the
// revision on revive.
func (e Env) noticeRevision(ctx context.Context, res ApproveResult) LeadNotice {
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
	n := LeadNotice{Lead: lead.Handle}
	x, ok, err := e.Store.HubInboxByKey(res.Hub, "amendment:"+res.SessionID+":"+res.AmID+":"+store.AmendApproved)
	if err != nil || !ok {
		n.Reason = "the approval's inbox entry cannot be read"
		return n
	}
	control := "hub:" + strconv.FormatInt(x.Seq, 10)
	rc, err := json.Marshal(map[string]any{relayContextKey: relayContext{Hub: res.Hub, Seq: x.Seq}})
	if err != nil {
		n.Reason = err.Error()
		return n
	}
	by := ""
	if res.ApprovedBy != nil {
		by = " by " + string(*res.ApprovedBy)
	}
	body := fmt.Sprintf("The grant of this Epic is now revision r%d (%s, approved via %s%s). This notice is a pointer and grants nothing: "+
		"read the revision with `corex epic grant` (chain_ok and, for a contract, contract_sha256_ok must be true), "+
		"run its contract (%s), apply it from your next Checkpoint, and declare it on your hand-back with --grant-revision %d.",
		res.Revision, res.AmID, res.ApprovedVia, by, cmpOr(ptrOr(res.Contract), "none: the words are the grant"), res.Revision)
	subject := fmt.Sprintf("grant r%d: %s", res.Revision, cmpOr(summaryLine(res.Words), res.AmID))
	args := []string{"--allow-self", "--labels", amq.SystemLabel, "--thread", "hub/" + strings.TrimPrefix(res.SessionID, "session:") + "/grant",
		"--subject", subject, "--body", body}
	sent, _, err := e.post(ctx, Outgoing{From: lead.Handle, To: []core.Handle{lead.Handle}, Check: true, Context: rc,
		Op: core.Operation{Kind: core.OpOperatorRelay, ControlRequestID: control, System: true, Hub: link.Hub}, Args: args})
	if sent.ID == "" {
		if err == nil {
			err = errors.New("amq returned no message id")
		}
		n.Reason = err.Error()
		return n
	}
	n.Sent, n.MsgID = true, sent.ID
	if err := e.ensureWaker(ctx, lead); err != nil {
		fmt.Fprintf(Diagnostics, "notice r%d to %s: the waker: %v\n", res.Revision, lead.Handle, err)
	}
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
