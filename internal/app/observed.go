package app

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/safegit"
	"github.com/loaful/corex/internal/store"
)

// An Epic's progress is its lead's to record (epic refresh), and a lead at work
// forgets to. What corex can see by itself since the last record, it shows
// beside it (store.Observe): the commits on the Slices' branches, and the
// requests to a reviewer and its answers in the session's mail. It is read when
// somebody asks and kept nowhere, and it costs the lead nothing.

const (
	// observeFor bounds the reading of one Epic's work: a repository that does
	// not answer costs a reader of the list no more.
	observeFor = 3 * time.Second
	// observeAtOnce is how many Epics of a list are read side by side.
	observeAtOnce = 4
	// observeCommits bounds the commits read of one branch.
	observeCommits = 200
)

// observed is what corex saw of the Epic key since its lead recorded p (nil:
// never); nil for nothing, or a closed Epic. What cannot be read is reported
// and left out, so it only ever says less than there is.
func (e Env) observed(ctx context.Context, key core.SessionKey, p *store.EpicProgress) *store.ObservedProgress {
	lc, ok, err := e.Store.EpicLifecycle(key.SessionID)
	if err != nil || !ok || lc.State == store.EpicClosed {
		return nil // whoever shows lc reports what is wrong with it
	}
	since := lc.OpenedAt
	var plan []store.SliceProgress
	if p != nil {
		since, plan = p.UpdatedAt, p.Slices
	}
	if since.IsZero() {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, observeFor)
	defer cancel()
	mail, err := e.reviewMail(key, since, plan)
	if err != nil {
		fmt.Fprintf(Diagnostics, "the reviews of %s: %v\n", key.SessionID, err)
	}
	commits, err := e.sliceCommits(ctx, lc, since, plan)
	if err != nil {
		fmt.Fprintf(Diagnostics, "the commits of %s: %v\n", key.SessionID, err)
	}
	// A commit's time is a whole second: one of the same instant as an answer is
	// not known to come after it, so the commits go first.
	return store.Observe(p, since, append(commits, mail...))
}

// ObserveEpics sets what corex saw of each of epics since its lead last
// recorded its progress.
func (e Env) ObserveEpics(ctx context.Context, epics []CockpitEpic) {
	var wg sync.WaitGroup
	turn := make(chan struct{}, observeAtOnce)
	for i := range epics {
		wg.Go(func() {
			turn <- struct{}{}
			defer func() { <-turn }()
			c := &epics[i]
			c.Observed = e.observed(ctx, core.SessionKey{Server: c.Server, SessionID: c.SessionID}, c.Progress)
		})
	}
	wg.Wait()
}

// ObserveSession is ObserveEpics for the one session that v shows.
func (e Env) ObserveSession(ctx context.Context, v *SessionView) {
	v.Observed = e.observed(ctx, core.SessionKey{Server: v.Session.Server, SessionID: v.Session.SessionID}, v.Progress)
}

// reviewMail are the requests to a reviewer of the session key after since, and
// what the reviewers answered, each with the Slices of plan its subject names.
// Only mail that corex sent within the session counts: its record says who was
// a reviewer then.
func (e Env) reviewMail(key core.SessionKey, since time.Time, plan []store.SliceProgress) ([]store.SliceEvidence, error) {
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
				out = append(out, store.SliceEvidence{Evidence: store.Evidence{Kind: kind, Ref: id, At: p.At.UTC()}, Slices: slicesNamed(h.Subject, plan)})
			}
		}
	}
	return out, nil
}

// reviewerRole is the role whose mail tells of a review.
const reviewerRole = "reviewer"

// reviewKind is what the message h, sent as p records, shows of a review: work
// handed to a reviewer, or its answer, which is a status too when it replies to
// something. A question and a lead's reply to the findings show neither.
func reviewKind(p store.Provenance, h amq.Header) (store.EvidenceKind, bool) {
	toReviewer := slices.ContainsFunc(p.To, func(t core.Endpoint) bool { return t.Role == reviewerRole })
	switch {
	case p.From.Role != reviewerRole && toReviewer && (h.Kind == "review_request" || h.Kind == "todo"):
		return store.EvidenceReviewRequest, true
	case p.From.Role == reviewerRole && !toReviewer && (h.Kind == "review_response" || h.Kind == "answer" || h.Kind == "status" && len(h.Refs) > 0):
		return store.EvidenceReviewAnswer, true
	}
	return "", false
}

// slicesNamed are the ids of plan's Slices that subject names: by id as a word
// of its own (S2), as one of a run of them (S2-S4), or by branch. An id that is
// a bare number names nothing in a subject, where numbers count other things. A
// plan of one Slice is what every subject is about.
func slicesNamed(subject string, plan []store.SliceProgress) []string {
	if len(plan) == 1 {
		return []string{plan[0].ID}
	}
	named := make([]bool, len(plan))
	// The longest id first, so that S2-b is not read as S2.
	byLength := make([]int, len(plan))
	for i := range plan {
		byLength[i] = i
	}
	slices.SortStableFunc(byLength, func(a, b int) int { return cmp.Compare(len(plan[b].ID), len(plan[a].ID)) })
	rest := subject
	type span struct{ slice, from, to int }
	var spans []span
	for _, i := range byLength {
		if b := plan[i].Branch; b != "" && strings.Contains(subject, b) {
			named[i] = true
		}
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

// sliceCommits are the commits made after since on the branches of the Epic lc:
// those the lead named in plan, those named for a Slice in the Epic's own way,
// and the one its own worktree is on. A merge brings in the work of others and
// is not counted.
func (e Env) sliceCommits(ctx context.Context, lc store.EpicLifecycle, since time.Time, plan []store.SliceProgress) ([]store.SliceEvidence, error) {
	dir, base, own, err := e.epicRepository(ctx, lc)
	if err != nil || dir == "" {
		return nil, err
	}
	repo, err := safegit.Open(ctx, dir)
	if err != nil {
		return nil, err
	}
	defer repo.Close()
	refs, err := readGit(ctx, repo, "for-each-ref", "--format=%(refname)", "refs/heads/", "refs/remotes/")
	if err != nil {
		return nil, err
	}
	var local []string
	var remote []string
	for ref := range strings.FieldsSeq(refs) {
		if b, ok := strings.CutPrefix(ref, "refs/heads/"); ok {
			local = append(local, b)
		} else if _, name, _ := strings.Cut(strings.TrimPrefix(ref, "refs/remotes/"), "/"); name == "HEAD" || name == "main" || name == "master" {
			remote = append(remote, ref)
		}
	}
	head := ""
	if own {
		if head, err = readGit(ctx, repo, "rev-parse", "--abbrev-ref", "HEAD"); err != nil {
			return nil, err
		}
		head = strings.TrimSpace(head)
	}
	// What the Epic started from is not its work.
	not := remote
	if base != "" {
		not = []string{base}
	}
	if len(not) == 0 {
		return nil, nil // nothing tells its commits from the others'
	}
	var out []store.SliceEvidence
	counted := map[string]bool{}
	// A branch stacked on another has the other's commits too. A plan names
	// parents first, so a commit is of the first Slice whose branch has it.
	for _, b := range workBranches(lc.Name, head, local, plan) {
		log, err := readGit(ctx, repo, slices.Concat([]string{"log", "--no-color", "--first-parent", "--no-merges", "--format=%H %ct",
			"--max-count=" + strconv.Itoa(observeCommits), "--since=" + since.UTC().Format(time.RFC3339), "refs/heads/" + b.name, "--not"}, not, []string{"--"})...)
		if err != nil {
			return out, err
		}
		for line := range strings.Lines(log) {
			sha, at, _ := strings.Cut(strings.TrimSpace(line), " ")
			sec, err := strconv.ParseInt(at, 10, 64)
			if err != nil || counted[sha] || sec <= since.Unix() {
				continue
			}
			counted[sha] = true
			ev := store.SliceEvidence{Evidence: store.Evidence{Kind: store.EvidenceCommit, Ref: sha, At: time.Unix(sec, 0).UTC()}}
			if b.slice != "" {
				ev.Slices = []string{b.slice}
			}
			out = append(out, ev)
		}
	}
	return out, nil
}

// epicRepository is where the Epic lc works: its own worktree while git-slot
// still holds it for the Epic (own), with the commit it started at; its
// repository once git-slot does not; or the directory it was opened in, which
// others may work in too. dir is "" for none.
func (e Env) epicRepository(ctx context.Context, lc store.EpicLifecycle) (dir, base string, own bool, err error) {
	all, err := e.Store.SlotAcquisitions()
	if err != nil {
		return "", "", false, err
	}
	for _, a := range all {
		if a.SessionID == lc.SessionID && a.Open() && a.Path != "" {
			if e.slotNotHeld(ctx, a) != "" {
				return a.Repo, a.Base, false, nil
			}
			return a.Path, a.Base, true, nil
		}
	}
	if fi, err := os.Stat(lc.Dir); err != nil || !fi.IsDir() {
		return "", "", false, nil
	}
	if _, ok, err := gitTopLevel(ctx, lc.Dir); err != nil || !ok {
		return "", "", false, err
	}
	return lc.Dir, "", false, nil
}

// workBranches are those of the branches local that hold the work of the Epic
// named epic, in plan's order: the branch a Slice names; for one that names
// none, `<scope>/s<id>` and `<scope>/s<id>-<slug>`, where scope is the Epic's
// name or that of a branch known to be its own; and head, the branch the Epic's
// own worktree is on ("" for none).
func workBranches(epic, head string, local []string, plan []store.SliceProgress) []workBranch {
	scopes := map[string]bool{epic: epic != ""}
	for _, b := range append([]string{head}, branchesOf(plan)...) {
		if scope, _, ok := cutLast(b, "/"); ok {
			scopes[scope] = true
		}
	}
	var out []workBranch
	seen := map[string]bool{}
	add := func(b, slice string) {
		if !seen[b] && slices.Contains(local, b) {
			seen[b] = true
			out = append(out, workBranch{b, slice})
		}
	}
	declared := branchesOf(plan)
	for _, s := range plan {
		if s.Branch != "" {
			add(s.Branch, s.ID)
			continue
		}
		id := strings.ToLower(s.ID)
		if id[0] >= '0' && id[0] <= '9' {
			id = "s" + id
		}
		for _, b := range local {
			scope, name, ok := cutLast(b, "/")
			if ok && scopes[scope] && !slices.Contains(declared, b) && (name == id || strings.HasPrefix(name, id+"-")) {
				add(b, s.ID)
			}
		}
	}
	if head != "" {
		slice := ""
		if len(plan) == 1 {
			slice = plan[0].ID
		}
		add(head, slice)
	}
	return out
}

func branchesOf(plan []store.SliceProgress) []string {
	var out []string
	for _, s := range plan {
		if s.Branch != "" {
			out = append(out, s.Branch)
		}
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
