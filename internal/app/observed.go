package app

import (
	"cmp"
	"context"
	"encoding/json"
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
	"github.com/loaful/corex/internal/safegit"
	"github.com/loaful/corex/internal/store"
)

// An Epic's progress is its lead's to record (epic progress), and a lead at work
// forgets to. What corex can see by itself since the last record — or since the
// Epic opened, from `<epic>/s*` branches and review mail when the lead never
// declared a plan — HubSupervisor caches onto EpicState.Observed (refreshObserved),
// so cold readers (`epic list`, `epic show`, `epic state`, `stream panel`) never
// run live git scans.

const (
	// observeFor bounds the reading of one Epic's work during a supervisor pass.
	observeFor = 3 * time.Second
	// observeCommits bounds the commits read of one branch.
	observeCommits = 200
)

// observed is what corex saw of the Epic key since its lead recorded p (nil:
// never, using automatic `<epic>/s*` branch discovery); nil, nil for nothing
// or a closed Epic. When hadGit is true (previous commits/branches or a
// recorded Git branch/slot), missing Git metadata in lc.Dir is treated as a
// source-unavailable error rather than an empty scan so callers preserve the
// last valid cached observation.
func (e Env) observed(ctx context.Context, key core.SessionKey, p *store.EpicProgress, hadGit bool) (*store.ObservedProgress, error) {
	lc, ok, err := e.epicLifecycleOf(key.SessionID)
	if err != nil {
		return nil, err
	}
	if !ok || lc.State == store.EpicClosed {
		return nil, nil
	}
	since := lc.OpenedAt
	var plan []store.SliceProgress
	declared := p != nil
	if p != nil {
		since, plan = p.UpdatedAt, p.Slices
	}
	if since.IsZero() {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, observeFor)
	defer cancel()
	commits, discovered, err := e.sliceCommitsWithGit(ctx, lc, since, plan, hadGit)
	if err != nil {
		fmt.Fprintf(Diagnostics, "the commits of %s: %v\n", key.SessionID, err)
		return nil, err
	}
	mailPlan := plan
	if !declared {
		mailPlan = discovered
	}
	mail, err := e.reviewMail(ctx, key, since, mailPlan, declared)
	if err != nil {
		fmt.Fprintf(Diagnostics, "the reviews of %s: %v\n", key.SessionID, err)
		return nil, err
	}
	// A commit's time is a whole second: one of the same instant as an answer is
	// not known to come after it, so the commits go first.
	return store.Observe(p, since, append(commits, mail...)), nil
}

// hadGitSource reports whether the Epic already has cached Git progress or an
// explicitly declared Git branch, distinguishing an Epic whose Git metadata
// temporarily vanished from one opened in a non-Git directory.
func hadGitSource(st store.EpicState, hasState bool, declared *store.EpicProgress) bool {
	if hasState && st.Observed != nil && st.Observed.Activity.Commits > 0 {
		return true
	}
	if declared != nil {
		for _, s := range declared.Slices {
			if s.Branch != "" {
				return true
			}
		}
	}
	return false
}

// refreshObserved scans commits and review mail for key outside any lock and
// caches the result on EpicState.Observed. On any Git/AMQ source error it
// preserves the last valid cached Observed and returns the error. It skips the
// write if the Epic closed, the lead's declared Progress moved while scanning,
// or nothing changed.
func (e Env) refreshObserved(ctx context.Context, key core.SessionKey, at time.Time) error {
	return e.refreshObservedOwned(ctx, key, "", false, at)
}

func (e Env) refreshObservedOwned(ctx context.Context, key core.SessionKey, ownerHub string, checkOwner bool, at time.Time) error {
	st, hasState, err := e.Store.EpicStateOf(key.SessionID)
	if err != nil {
		return err
	}
	if hasState && st.Lifecycle != nil && st.Lifecycle.State == store.EpicClosed {
		return nil
	}
	declared := st.Progress
	if !hasState {
		if b, ok, err := e.Store.ReadView(key.SessionID); err == nil && ok {
			var v SessionView
			if json.Unmarshal(b, &v) == nil && v.Schema == ViewSchema {
				declared = v.Progress
			}
		}
	}
	obs, err := e.observed(ctx, key, declared, hadGitSource(st, hasState, declared))
	if err != nil {
		return err
	}
	if hasState && sameObserved(st.Observed, obs) {
		return nil
	}
	if !hasState && obs == nil {
		return nil
	}
	return e.commitProjection(ctx, key.SessionID, at, func(x *store.EpicState, targets []string) error {
		if x.Lifecycle != nil && x.Lifecycle.State == store.EpicClosed {
			return nil
		}
		if lc, ok, err := e.Store.EpicLifecycle(key.SessionID); err != nil {
			return err
		} else if ok {
			if lc.State == store.EpicClosed {
				return nil
			}
			if checkOwner {
				if owner, oerr := e.canonicalSupervisorHub(lc); oerr != nil || owner != ownerHub {
					return nil
				}
			}
		}
		if !sameProgress(x.Progress, declared) {
			// Lead declared or cleared progress while scanning: leave Observed
			// for the next pass against the newer record.
			return nil
		}
		if sameObserved(x.Observed, obs) {
			return nil
		}
		x.Observed = obs
		x.Note(at, targets, store.Change{Kind: store.JournalUpsert, Event: epicEventObserved})
		return nil
	})
}

// reviewMail are the requests to a reviewer of the session key after since, and
// what the reviewers answered, each with the Slices of plan its subject names.
// When declared is false (pre-declaration discovered branches), only subjects
// that explicitly name a Slice ID or branch are attributed.
func (e Env) reviewMail(ctx context.Context, key core.SessionKey, since time.Time, plan []store.SliceProgress, declared bool) ([]store.SliceEvidence, error) {
	members, err := e.sessionMembers(key)
	if err != nil {
		return nil, err
	}
	var out []store.SliceEvidence
	from := since.UTC().Format("2006-01-02T15-04-05") // how a message id begins
	for _, m := range members {
		ids, err := amq.IDs(e.Paths.Root(), string(m.Handle), amq.BoxSent)
		if err != nil {
			return out, err
		}
		for _, id := range ids {
			if id < from {
				continue
			}
			if err := ctx.Err(); err != nil {
				return out, err
			}
			p, ok, err := e.Store.CommittedProvenance(id)
			if err != nil {
				return out, err
			}
			if !ok || p.System || !inSession(p, key) || !p.At.After(since) {
				continue
			}
			h, err := amq.ReadHeader(e.Paths.Root(), string(m.Handle), amq.BoxSent, id)
			if err != nil {
				return out, err
			}
			if kind, ok := reviewKind(p, h); ok {
				out = append(out, store.SliceEvidence{Evidence: store.Evidence{Kind: kind, Ref: id, At: p.At.UTC()}, Slices: slicesNamed(h.Subject, plan, declared)})
			}
		}
	}
	return out, nil
}

// reviewerRole is the role whose mail tells of a review.
const reviewerRole = "reviewer"

// reviewKind is what the message h, sent as p records, shows of a review: work
// handed to a reviewer, or its answer to a request for review. A status of the
// reviewer is none, whatever it says: it may still be reading. A question and a
// lead's reply to the findings show neither.
func reviewKind(p store.Provenance, h amq.Header) (store.EvidenceKind, bool) {
	toReviewer := slices.ContainsFunc(p.To, func(t core.Endpoint) bool { return t.Role == reviewerRole })
	switch {
	case p.From.Role != reviewerRole && toReviewer && (h.Kind == "review_request" || h.Kind == "todo"):
		return store.EvidenceReviewRequest, true
	case p.From.Role == reviewerRole && !toReviewer && h.Kind == "review_response":
		return store.EvidenceReviewAnswer, true
	}
	return "", false
}

// slashed is a branch or a path in a subject.
var slashed = regexp.MustCompile(`[\pL\pN_.-]+(?:/[\pL\pN_.-]+)+`)

// slicesNamed are the ids of plan's Slices that subject names: by id as a word
// of its own (S2), as one of a run of them (S2-S4), or by its whole branch; an
// id within the name of another branch or a path names nothing. Nor does an id
// that is a bare number, since numbers count other things in a subject. A
// declared plan of one Slice is what every subject is about; an undeclared
// pre-discovery set requires an explicit mention so unnamed mail only counts as
// activity.
func slicesNamed(subject string, plan []store.SliceProgress, declared bool) []string {
	if len(plan) == 0 {
		return nil
	}
	if declared && len(plan) == 1 {
		return []string{plan[0].ID}
	}
	named := make([]bool, len(plan))
	// The longest id first, so that S2-b is not read as S2.
	byLength := make([]int, len(plan))
	for i := range plan {
		byLength[i] = i
	}
	slices.SortStableFunc(byLength, func(a, b int) int { return cmp.Compare(len(plan[b].ID), len(plan[a].ID)) })
	rest := slashed.ReplaceAllStringFunc(subject, func(path string) string {
		branch := strings.TrimRight(path, ".")
		if i := slices.IndexFunc(plan, func(s store.SliceProgress) bool { return s.Branch == branch }); i >= 0 {
			named[i] = true
		} else if !slices.ContainsFunc(strings.Split(branch, "/"), func(part string) bool {
			return !slices.ContainsFunc(plan, func(s store.SliceProgress) bool { return strings.EqualFold(s.ID, part) })
		}) {
			return path // S1/S2
		}
		return strings.Repeat(" ", len(path))
	})
	type span struct{ slice, from, to int }
	var spans []span
	for _, i := range byLength {
		id := plan[i].ID
		if strings.Trim(id, "0123456789.-_") == "" {
			continue
		}
		word := regexp.MustCompile(`(?i)(^|[^\pL\pN])(` + regexp.QuoteMeta(id) + `)($|[^\pL\pN])`)
		for at := 0; at < len(rest); {
			m := word.FindStringSubmatchIndex(rest[at:])
			if m == nil {
				break
			}
			from, to := at+m[4], at+m[5]
			named[i] = true
			spans = append(spans, span{i, from, to})
			rest = rest[:from] + strings.Repeat(" ", to-from) + rest[to:]
			at = to
		}
	}
	slices.SortFunc(spans, func(a, b span) int { return cmp.Compare(a.from, b.from) })
	for k := 1; k < len(spans); k++ {
		a, b := spans[k-1], spans[k]
		if between := subject[a.to:b.from]; between == "-" || between == "–" || between == ".." {
			for i := a.slice; i <= b.slice; i++ {
				named[i] = true
			}
		}
	}
	var ids []string
	for i, yes := range named {
		if yes {
			ids = append(ids, plan[i].ID)
		}
	}
	return ids
}

// workBranch is a branch of an Epic with the Slice its commits are of; "" when
// nothing says which.
type workBranch struct{ name, slice string }

// trunkNames are what repositories commonly call the branch all work goes to.
// Beside them it is the remote's HEAD, and the branch the repository's main
// checkout is on.
var trunkNames = []string{"main", "master", "trunk", "dev", "develop"}

// sliceCommits are the commits made after since on the branches of the Epic lc
// (workBranches), together with the discovered Slice stubs when plan is empty.
// A merge brings in the work of others and is not counted, and neither is what
// the trunk has. Where nothing tells the trunk, nothing is: a branch cut anew
// from it would pass others' commits for the Epic's.
func (e Env) sliceCommits(ctx context.Context, lc store.EpicLifecycle, since time.Time, plan []store.SliceProgress) ([]store.SliceEvidence, []store.SliceProgress, error) {
	return e.sliceCommitsWithGit(ctx, lc, since, plan, false)
}

func (e Env) sliceCommitsWithGit(ctx context.Context, lc store.EpicLifecycle, since time.Time, plan []store.SliceProgress, hadGit bool) ([]store.SliceEvidence, []store.SliceProgress, error) {
	dir, base, own, err := e.epicRepository(ctx, lc, hadGit)
	if err != nil || dir == "" {
		return nil, nil, err
	}
	repo, err := safegit.Open(ctx, dir)
	if err != nil {
		return nil, nil, err
	}
	defer repo.Close()
	refs, err := readGit(ctx, repo, "for-each-ref", "--format=%(refname)", localRefs, "refs/remotes/")
	if err != nil {
		return nil, nil, err
	}
	head := ""
	if own {
		if head, err = readGit(ctx, repo, "rev-parse", "--abbrev-ref", "HEAD"); err != nil {
			return nil, nil, err
		}
		head = strings.TrimSpace(head)
	}
	var local []string
	for ref := range strings.FieldsSeq(refs) {
		if b, ok := strings.CutPrefix(ref, localRefs); ok {
			local = append(local, b)
		}
	}
	common, err := safegit.CommonDir(ctx, dir)
	if err != nil {
		return nil, nil, err
	}
	exclusiveName := true
	if len(plan) == 0 && lc.Name != "" {
		exclusiveName = !e.sharedEpicNameInRepo(ctx, lc.SessionID, lc.Name, common)
	}
	branches := workBranchesScoped(lc.Name, head, local, plan, exclusiveName)
	if len(branches) == 0 {
		return nil, nil, nil
	}
	var discovered []store.SliceProgress
	if len(plan) == 0 {
		for _, b := range branches {
			if b.slice != "" {
				discovered = append(discovered, store.SliceProgress{ID: b.slice, Title: b.slice, Stage: store.StageQueued, Branch: b.name})
			}
		}
	}
	atMain, err := os.ReadFile(filepath.Join(common, "HEAD")) // the main checkout's
	if err != nil {
		return nil, discovered, err
	}
	mainBranch, _ := strings.CutPrefix(strings.TrimSpace(string(atMain)), "ref: "+localRefs)
	var trunk []string
	for ref := range strings.FieldsSeq(refs) {
		name, isLocal := strings.CutPrefix(ref, localRefs)
		if !isLocal {
			_, name, _ = strings.Cut(strings.TrimPrefix(ref, "refs/remotes/"), "/")
		} else if slices.ContainsFunc(branches, func(b workBranch) bool { return b.name == name }) {
			continue
		}
		if slices.Contains(trunkNames, name) || name == mainBranch || !isLocal && name == "HEAD" {
			trunk = append(trunk, ref)
		}
	}
	if len(trunk) == 0 {
		return nil, discovered, nil
	}
	if base != "" {
		trunk = append(trunk, base)
	}

	// with[b] are the branches that have all of the branch b.
	with := map[string][]string{}
	if len(branches) > 1 {
		for _, b := range branches {
			out, err := readGit(ctx, repo, "for-each-ref", "--format=%(refname)", "--contains="+localRefs+b.name, localRefs)
			if err != nil {
				return nil, discovered, err
			}
			with[b.name] = strings.Fields(out)
		}
	}
	has := func(a, b workBranch) bool { return slices.Contains(with[b.name], localRefs+a.name) }
	var out []store.SliceEvidence
	counted := map[string]bool{}
	// count adds the commits on the branches on and not on those of not, as work
	// of the Slice slice, "" for one nobody can tell.
	count := func(slice string, on, not []string) error {
		log, err := readGit(ctx, repo, slices.Concat([]string{"log", "--no-color", "--first-parent", "--no-merges", "--format=%H %ct",
			"--max-count=" + strconv.Itoa(observeCommits), "--since=" + since.UTC().Format(time.RFC3339)}, on, []string{"--not"}, trunk, not, []string{"--"})...)
		if err != nil {
			return err
		}
		for line := range strings.Lines(log) {
			sha, at, _ := strings.Cut(strings.TrimSpace(line), " ")
			sec, err := strconv.ParseInt(at, 10, 64)
			if err != nil || counted[sha] || sec <= since.Unix() {
				continue
			}
			counted[sha] = true
			ev := store.SliceEvidence{Evidence: store.Evidence{Kind: store.EvidenceCommit, Ref: sha, At: time.Unix(sec, 0).UTC()}}
			if slice != "" {
				ev.Slices = []string{slice}
			}
			out = append(out, ev)
		}
		return nil
	}
	// A commit that several branches have is of the one the others were cut
	// from: of a Slice's branch are its commits but those of every branch that is
	// not stacked on it. Two at the same commit, or two that parted, leave it
	// open whose the shared ones are.
	all := make([]string, 0, len(branches))
	for _, b := range branches {
		all = append(all, localRefs+b.name)
		if b.slice == "" {
			continue
		}
		var not []string
		for _, c := range branches {
			if stacked := has(c, b) && !has(b, c); c.slice != b.slice && !stacked {
				not = append(not, localRefs+c.name)
			}
		}
		if err := count(b.slice, []string{localRefs + b.name}, not); err != nil {
			return out, discovered, err
		}
	}
	return out, discovered, count("", all, nil)
}

// epicRepository is where the Epic lc works: its own worktree while git-slot
// still holds it for the Epic (own), with the commit it started at; its
// repository once git-slot does not; or the directory it was opened in, which
// others may work in too. dir is "" for none.
func (e Env) epicRepository(ctx context.Context, lc store.EpicLifecycle, hadGit bool) (dir, base string, own bool, err error) {
	all, err := e.Store.SlotAcquisitions()
	if err != nil {
		return "", "", false, err
	}
	for _, a := range all {
		if a.SessionID != lc.SessionID {
			continue
		}
		if a.Path != "" || a.Repo != "" {
			hadGit = true
		}
		if a.Open() && a.Path != "" {
			if e.slotNotHeld(ctx, a) != "" {
				if a.Repo == "" {
					return "", a.Base, false, nil
				}
				if fi, err := os.Stat(a.Repo); err != nil || !fi.IsDir() {
					return "", a.Base, false, fmt.Errorf("epic repository %s unavailable: %w", a.Repo, err)
				}
				return a.Repo, a.Base, false, nil
			}
			if fi, err := os.Stat(a.Path); err != nil || !fi.IsDir() {
				return "", a.Base, false, fmt.Errorf("epic worktree %s unavailable: %w", a.Path, err)
			}
			return a.Path, a.Base, true, nil
		}
	}
	if lc.Dir == "" {
		return "", "", false, nil
	}
	fi, err := os.Stat(lc.Dir)
	if err != nil {
		return "", "", false, fmt.Errorf("epic directory %s unavailable: %w", lc.Dir, err)
	}
	if !fi.IsDir() {
		return "", "", false, fmt.Errorf("epic directory %s is not a directory", lc.Dir)
	}
	_, ok, err := gitTopLevel(ctx, lc.Dir)
	if err != nil {
		return "", "", false, err
	}
	if !ok {
		if hadGit {
			return "", "", false, fmt.Errorf("epic repository %s has no git metadata", lc.Dir)
		}
		return "", "", false, nil
	}
	return lc.Dir, "", false, nil
}

// sharedEpicNameInRepo reports whether another open Epic shares both the Git
// repository common dir common and display name name, making `<name>/s*`
// branch prefixes ambiguous across Epics. If enumeration fails or another open
// same-name Epic's repository cannot be inspected, it fails closed (returns
// true) so shared `<name>/s*` prefixes remain activity-only until exclusivity
// is confirmed; an independently held worktree HEAD can still attribute its own
// branch.
func (e Env) sharedEpicNameInRepo(ctx context.Context, session, name, common string) bool {
	if name == "" || common == "" {
		return false
	}
	lcs, warnings, err := e.Store.EpicLifecyclesLenient()
	if err != nil || len(warnings) > 0 {
		return true
	}
	slots, err := e.Store.SlotAcquisitions()
	if err != nil {
		return true
	}
	slotDir := map[string]string{}
	for _, a := range slots {
		if a.Open() && a.SessionID != "" {
			if a.Repo != "" {
				slotDir[a.SessionID] = a.Repo
			} else if a.Path != "" {
				slotDir[a.SessionID] = a.Path
			}
		}
	}
	for _, other := range lcs {
		if other.SessionID == session || other.State == store.EpicClosed || other.Name != name {
			continue
		}
		otherDir := slotDir[other.SessionID]
		if otherDir == "" {
			otherDir = other.Dir
		}
		if otherDir == "" {
			return true
		}
		otherCommon, err := safegit.CommonDir(ctx, otherDir)
		if err != nil || otherCommon == common {
			return true
		}
	}
	return false
}

// localRefs is where git keeps the local branches.
const localRefs = "refs/heads/"

// sliceBranchTail matches `<scope>/s<digits>` or `<scope>/s<digits>-<slug>`
// for automatic pre-declaration Slice discovery.
var sliceBranchTail = regexp.MustCompile(`^s([0-9]+)(?:-|$)`)

func discoveredSliceID(tail string) (string, bool) {
	m := sliceBranchTail.FindStringSubmatch(strings.ToLower(tail))
	if m == nil {
		return "", false
	}
	return "S" + m[1], true
}

// workBranches are those of the branches local that hold the work of the Epic
// named epic, in plan's order: the branch a Slice names; for one that names
// none, `<epic>/s<id>` and `<epic>/s<id>-<slug>`; when plan is empty, automatic
// pre-declaration discovery of `<epic>/s<id>` / `<epic>/s<id>-<slug>` (and the
// exclusive worktree's own `<scope>/s<id>*` branch), dropping Slice attribution
// when two discovered branches claim the same Slice ID; and head, the branch
// the Epic's own worktree is on ("" for none). No other scope is the Epic's
// alone: a `feat/`, or the epicScope that corex itself uses for all, has
// others' branches.
func workBranches(epic, head string, local []string, plan []store.SliceProgress) []workBranch {
	return workBranchesScoped(epic, head, local, plan, true)
}

func workBranchesScoped(epic, head string, local []string, plan []store.SliceProgress, exclusiveName bool) []workBranch {
	var out []workBranch
	add := func(b, slice string) {
		if slices.Contains(local, b) && !slices.ContainsFunc(out, func(w workBranch) bool { return w.name == b }) {
			out = append(out, workBranch{b, slice})
		}
	}
	if len(plan) == 0 {
		type cand struct {
			branch, slice string
			num           int
		}
		var cands []cand
		counts := map[string]int{}
		for _, b := range local {
			scope, name, ok := cutLast(b, "/")
			if !ok || scope == epicScope {
				continue
			}
			matchesHead := head != "" && b == head
			matchesEpic := epic != "" && scope == epic
			if !matchesHead && !matchesEpic {
				continue
			}
			id, ok := discoveredSliceID(name)
			if !ok {
				continue
			}
			if !exclusiveName && !matchesHead {
				// Another open Epic shares both this repository and display
				// name. With an exclusive worktree only head belongs here;
				// without one, shared `<epic>/s*` commits count as activity
				// only rather than claiming Slice ownership.
				if head == "" {
					add(b, "")
				}
				continue
			}
			num, _ := strconv.Atoi(strings.TrimPrefix(id, "S"))
			cands = append(cands, cand{b, id, num})
			counts[id]++
		}
		slices.SortFunc(cands, func(a, b cand) int {
			return cmp.Or(cmp.Compare(a.num, b.num), cmp.Compare(a.slice, b.slice), cmp.Compare(a.branch, b.branch))
		})
		for _, c := range cands {
			id := c.slice
			if counts[id] > 1 {
				// Ambiguous Slice ownership: count commits as activity only.
				id = ""
			}
			add(c.branch, id)
		}
		if head != "" {
			add(head, "")
		}
		return out
	}
	for _, s := range plan {
		if s.Branch != "" {
			add(s.Branch, s.ID)
		}
	}
	headSlice := ""
	if len(plan) == 1 {
		headSlice = plan[0].ID
	}
	for _, s := range plan {
		if s.Branch != "" {
			continue
		}
		id := strings.ToLower(s.ID)
		if id[0] >= '0' && id[0] <= '9' {
			id = "s" + id
		}
		for _, b := range local {
			scope, name, ok := cutLast(b, "/")
			if !ok || scope == epicScope || name != id && !strings.HasPrefix(name, id+"-") {
				continue
			}
			if b == head {
				headSlice = s.ID
			} else if scope == epic {
				add(b, s.ID)
			}
		}
	}
	if head != "" {
		add(head, headSlice)
	}
	return out
}

// cutLast is strings.Cut around the last sep in s.
func cutLast(s, sep string) (before, after string, found bool) {
	if i := strings.LastIndex(s, sep); i >= 0 {
		return s[:i], s[i+len(sep):], true
	}
	return s, "", false
}
