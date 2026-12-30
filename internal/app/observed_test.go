package app

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

func TestSlicesNamedInASubject(t *testing.T) {
	plan := []store.SliceProgress{{ID: "S1", Branch: "cache/s1-core"}, {ID: "S2"}, {ID: "S2-b"}, {ID: "S3"}, {ID: "4"}}
	for subject, want := range map[string][]string{
		"Review S1: 1a2b3c..4d5e6f":            {"S1"},
		"Re: s1 follow-up":                     {"S1"},
		"S1-2 fixed another way":               {"S1"},
		"S1 follow-up, and S3":                 {"S1", "S3"},
		"review S2-b":                          {"S2-b"},
		"Re-audit S1-S3":                       {"S1", "S2", "S2-b", "S3"},
		"Review S1..S2":                        {"S1", "S2"},
		"review cache/s1-core at 1a2b3c":       {"S1"},
		"review the cache":                     nil,
		"US1 and S10":                          nil,
		"round 4 of the review":                nil,
		"Review S10 on cache/s1-core-new":      nil,
		"S3: cache/s1-core.":                   {"S1", "S3"},
		"Review S1/S2":                         {"S1", "S2"},
		"the S-curve in S3's diagram, 第 S2 部分": {"S2", "S3"},
	} {
		if got := slicesNamed(subject, plan, true); !slices.Equal(got, want) {
			t.Errorf("%q names %q, want %q", subject, got, want)
		}
	}
	if got := slicesNamed("have a look", plan[:1], true); !slices.Equal(got, []string{"S1"}) {
		t.Errorf("a declared plan of one Slice: %q", got)
	}
	// Pre-declaration discovery never attributes unnamed subjects even with a
	// single discovered branch.
	if got := slicesNamed("have a look", plan[:1], false); len(got) != 0 {
		t.Errorf("undeclared single Slice matched unnamed subject: %q", got)
	}
	if got := slicesNamed("Review S1", plan[:1], false); !slices.Equal(got, []string{"S1"}) {
		t.Errorf("undeclared explicit mention: %q", got)
	}
}

func TestWorkBranchesAreTheEpicsOwn(t *testing.T) {
	local := []string{"main", "cache/s1-core", "cache/s2-disk", "cache/s2-disk-again", "cache/s20-late", "other/s1-core", "login/s1", "epic/login-1a2b", "epic/s1-billing-2222", "s1-loose"}
	plan := func(branches ...string) (out []store.SliceProgress) {
		for i, b := range branches {
			out = append(out, store.SliceProgress{ID: "S" + strconv.Itoa(i+1), Branch: b})
		}
		return out
	}
	for name, c := range map[string]struct {
		epic, head string
		plan       []store.SliceProgress
		want       []workBranch
	}{
		"named by the lead, one of them gone": {"login", "", plan("cache/s1-core", "cache/gone"), []workBranch{{"cache/s1-core", "S1"}}},
		"one named tells of no other":         {"login", "", plan("cache/s1-core", ""), []workBranch{{"cache/s1-core", "S1"}}},
		"the worktree is on a Slice's":        {"billing", "cache/s2-disk", plan("", ""), []workBranch{{"cache/s2-disk", "S2"}}},
		"on a declared one":                   {"billing", "cache/s2-disk", plan("", "cache/s2-disk"), []workBranch{{"cache/s2-disk", "S2"}}},
		"an Epic named like a Slice":          {"s1-billing", "epic/s1-billing-2222", plan("", ""), []workBranch{{"epic/s1-billing-2222", ""}}},
		"an Epic named epic":                  {"epic", "epic/login-1a2b", plan("", ""), []workBranch{{"epic/login-1a2b", ""}}},
		"the Epic's name is it":               {"login", "", plan("", ""), []workBranch{{"login/s1", "S1"}}},
		"another Epic's branch is not":        {"billing", "", plan("", ""), nil},
		"the worktree's own, of no Slice":     {"billing", "epic/login-1a2b", plan("", ""), []workBranch{{"epic/login-1a2b", ""}}},
		"the worktree's own, of the one":      {"billing", "epic/login-1a2b", plan(""), []workBranch{{"epic/login-1a2b", "S1"}}},
		// Pre-declaration (plan == nil) branch discovery:
		"pre-declaration discovers <epic>/s* sorted numerically": {
			"cache", "", nil,
			[]workBranch{
				{"cache/s1-core", "S1"},
				{"cache/s2-disk", ""},
				{"cache/s2-disk-again", ""},
				{"cache/s20-late", "S20"},
			},
		},
		"pre-declaration discovers single <epic>/s1": {
			"login", "", nil,
			[]workBranch{{"login/s1", "S1"}},
		},
		"pre-declaration discovers exclusive worktree branch": {
			"billing", "cache/s1-core", nil,
			[]workBranch{{"cache/s1-core", "S1"}},
		},
		"pre-declaration excludes epic/ scope from Slice attribution": {
			"epic", "epic/s1-billing-2222", nil,
			[]workBranch{{"epic/s1-billing-2222", ""}},
		},
	} {
		if got := workBranches(c.epic, c.head, local, c.plan); !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
	if got := workBranches("login", "", []string{"login/s1-a"}, []store.SliceProgress{{ID: "1"}}); !slices.Equal(got, []workBranch{{"login/s1-a", "1"}}) {
		t.Errorf("a Slice of the bare id 1: %v", got)
	}
}

// commitAt makes a commit in dir at at, and returns its SHA.
func commitAt(t *testing.T, dir, subject string, at time.Time) string {
	t.Helper()
	cmd := exec.Command("git", "-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", subject)
	cmd.Env = append(os.Environ(), "GIT_COMMITTER_DATE="+at.Format(time.RFC3339), "GIT_AUTHOR_DATE="+at.Format(time.RFC3339))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("commit %s: %v %s", subject, err, out)
	}
	return diffGit(t, dir, "rev-parse", "HEAD")
}

// A lead that reports once and then only works: HubSupervisor refreshes cached
// Observed progress onto EpicState, and cold readers (cockpitEpic,
// ReadCockpitView, EpicStateOf) read that cache without touching git.
func TestTheListFollowsALeadThatForgetsToReport(t *testing.T) {
	e, hub := cockpitWorld(t)
	ctx := context.Background()
	repo := gitRepo(t, t.TempDir(), "app")
	at := time.Now().Add(-time.Hour).Truncate(time.Second)
	step := func() time.Time { at = at.Add(time.Minute); return at }
	e.Now = func() time.Time { return at }
	diffGit(t, repo, "checkout", "-q", "-b", "main")
	commitAt(t, repo, "start", at.Add(-time.Hour))
	diffGit(t, repo, "update-ref", "refs/remotes/origin/main", "main")
	lc, _, err := e.Store.EpicLifecycle("session:a")
	if err != nil {
		t.Fatal(err)
	}
	lc.Dir, lc.State, lc.OpenedAt = repo, store.EpicOpened, at.Add(-time.Minute)
	if err := e.Store.PutEpicLifecycle(lc); err != nil {
		t.Fatal(err)
	}
	if err := e.projectLifecycle(ctx, "session:a", at); err != nil {
		t.Fatal(err)
	}
	if _, err := e.RecordProgress(ctx, Location{Block: "block:claude-01"}, ProgressReport{Change: whole(store.ProgressInput{PlanComplete: true, Slices: []store.SliceProgress{
		{ID: "S1", Title: "Core model", Stage: store.StageImplementing, Branch: "cache/s1-core"},
		{ID: "S2", Title: "Disk", Stage: store.StageQueued, Branch: "cache/s2-disk"},
	}})}); err != nil {
		t.Fatal(err)
	}
	key := core.SessionKey{Server: fakeServer, SessionID: "session:a"}
	look := func(want string) *store.ObservedProgress {
		t.Helper()
		if err := e.refreshObserved(ctx, key, e.Now()); err != nil {
			t.Fatal(err)
		}
		c, err := e.cockpitEpic(key)
		if err != nil {
			t.Fatal(err)
		}
		if p := c.Progress; p == nil || *p.Percent != 15 || p.Slices[1].Stage != store.StageQueued {
			t.Errorf("the lead's record is %+v", p)
		}
		o := c.Observed
		got := "nothing"
		if o != nil {
			got = strings.Join([]string{string(o.Slices[0].Stage), string(o.Slices[1].Stage), strconv.Itoa(*o.Percent)}, " ")
		}
		if got != want {
			t.Errorf("corex sees %s, want %s (%+v)", got, want, o)
		}
		return o
	}
	look("nothing")

	diffGit(t, repo, "checkout", "-q", "-b", "cache/s1-core")
	diffGit(t, repo, "branch", "cache/s2-disk") // cut early, and nothing on it
	commitAt(t, repo, "the model", step())
	if o := look("implementing queued 15"); o == nil || o.Raised() || o.Activity.Commits != 1 {
		t.Errorf("a commit where the lead said implementing: %+v", o)
	}

	step()
	asked := sendID(t, e, "claude-01", "--to", "codex-03", "--kind", "review_request", "--subject", "Review S1", "--body", "b")
	sendID(t, e, "claude-01", "--to", "claude-02", "--kind", "todo", "--subject", "S2: the disk", "--body", "b") // to no reviewer
	if o := look("review queued 38"); o != nil && (o.Slices[0].Reported != store.StageImplementing || o.Slices[0].Evidence.Ref != asked) {
		t.Errorf("a request for review: %+v", o.Slices[0])
	}

	step()
	sendID(t, e, "codex-03", "--to", "claude-01", "--kind", "status", "--notify", "passive", "--subject", "S1: still reading", "--body", "b")
	commitAt(t, repo, "a word", step())
	look("review queued 38")
	if out, _, err := run(t, e, ctx, "codex-03", "reply", "--id", asked, "--kind", "status", "--notify", "wake", "--body", "Still reading."); err != nil {
		t.Fatalf("the status: %v %s", err, out)
	}
	commitAt(t, repo, "another word", step())
	look("review queued 38") // it has not answered
	step()
	if out, _, err := run(t, e, ctx, "codex-03", "reply", "--id", asked, "--kind", "review_response", "--body", "one flag"); err != nil {
		t.Fatalf("the answer: %v %s", err, out)
	}
	look("review queued 38")
	fix := commitAt(t, repo, "the flag", step())
	if o := look("rework queued 43"); o != nil && o.Slices[0].Evidence.Ref != fix {
		t.Errorf("a commit after the answer: %+v", o.Slices[0])
	}

	// S2 is stacked on S1: S1's commits on its branch are no work on S2. Until
	// it has one of its own nothing tells which of the two they are of.
	diffGit(t, repo, "branch", "-f", "cache/s2-disk", "cache/s1-core")
	if o := look("review queued 38"); o != nil && o.Activity.Commits != 4 {
		t.Errorf("the commits of either: %+v", o.Activity)
	}
	diffGit(t, repo, "checkout", "-q", "cache/s2-disk")
	commitAt(t, repo, "the disk", step())
	look("rework implementing 58")

	// S2-4 (R2): Losing only .git metadata inside a still-present Epic
	// directory must fail refreshObserved and preserve the cached Observed
	// instead of writing an empty successful scan.
	gitMeta := filepath.Join(repo, ".git")
	gitGone := filepath.Join(repo, ".git.gone")
	if err := os.Rename(gitMeta, gitGone); err != nil {
		t.Fatal(err)
	}
	if err := e.refreshObserved(ctx, key, e.Now()); err == nil {
		t.Fatal("refreshObserved succeeded after .git metadata vanished")
	}
	svMeta, err := e.EpicStateOf("session:a")
	if err != nil || svMeta.Observed == nil || *svMeta.Observed.Percent != 58 {
		t.Fatalf("EpicStateOf lost cached Observed when .git vanished: %+v err=%v", svMeta.Observed, err)
	}
	if err := os.Rename(gitGone, gitMeta); err != nil {
		t.Fatal(err)
	}

	// Cold readers (ReadCockpitView, EpicStateOf) read the cached Observed
	// without calling git — even after the git directory is removed — and a
	// subsequent refreshObserved while the git directory is unavailable returns
	// an error while preserving the last valid cached Observed (S2-4).
	if err := os.RemoveAll(repo); err != nil {
		t.Fatal(err)
	}
	if err := e.refreshObserved(ctx, key, e.Now()); err == nil {
		t.Fatal("refreshObserved succeeded after git directory became unavailable")
	}
	raw, err := asPane(e, "block:pi-05").ReadCockpitView(ctx, cockpitEnv(map[string]string{"REX_BLOCK": "block:pi-05", "REX_SERVER": fakeServer}), CockpitViewRequest{Hub: hub})
	if err != nil {
		t.Fatal(err)
	}
	var cv CockpitView
	if err := json.Unmarshal(raw, &cv); err != nil {
		t.Fatal(err)
	}
	if len(cv.Epics) == 0 || cv.Epics[0].Observed == nil || *cv.Epics[0].Observed.Percent != 58 {
		t.Fatalf("ReadCockpitView did not preserve cached Observed after failed refresh: %+v", cv.Epics)
	}
	sv, err := e.EpicStateOf("session:a")
	if err != nil || sv.Observed == nil || *sv.Observed.Percent != 58 {
		t.Fatalf("EpicStateOf did not preserve cached Observed after failed refresh: %+v err=%v", sv.Observed, err)
	}

	// Recording newer progress clears the stale cached Observed immediately.
	step()
	if _, err := e.RecordProgress(ctx, Location{Block: "block:claude-01"}, ProgressReport{Change: whole(store.ProgressInput{PlanComplete: true, Slices: []store.SliceProgress{
		{ID: "S1", Title: "Core model", Stage: store.StageDone}, {ID: "S2", Title: "Disk", Stage: store.StageImplementing}}})}); err != nil {
		t.Fatal(err)
	}
	c, err := e.cockpitEpic(key)
	if err != nil {
		t.Fatal(err)
	}
	if c.Observed != nil {
		t.Errorf("after the lead's next record, stale Observed remained: %+v", c.Observed)
	}
	if b, _, _ := e.Store.ReadView("session:a"); strings.Contains(string(b), "observed") {
		t.Error("what corex saw is stored in view.json")
	}
}

// When a lead never declares progress, HubSupervisor discovers `<epic>/s*`
// branches and explicit review mail into cached EpicState.Observed with
// PlanComplete=false and Percent=nil; ambiguous branches and unnamed review
// mail count only as activity.
func TestPreDeclarationObservedProgressViaSupervisor(t *testing.T) {
	e, _ := cockpitWorld(t)
	ctx := context.Background()
	repo := gitRepo(t, t.TempDir(), "app")
	at := time.Now().Add(-time.Hour).Truncate(time.Second)
	step := func() time.Time { at = at.Add(time.Minute); return at }
	e.Now = func() time.Time { return at }
	diffGit(t, repo, "checkout", "-q", "-b", "main")
	commitAt(t, repo, "start", at.Add(-time.Hour))
	diffGit(t, repo, "update-ref", "refs/remotes/origin/main", "main")

	lc, _, err := e.Store.EpicLifecycle("session:a")
	if err != nil {
		t.Fatal(err)
	}
	lc.Name, lc.Dir, lc.State, lc.OpenedAt = "login", repo, store.EpicOpened, at.Add(-time.Minute)
	if err := e.Store.PutEpicLifecycle(lc); err != nil {
		t.Fatal(err)
	}
	if err := e.projectLifecycle(ctx, "session:a", at); err != nil {
		t.Fatal(err)
	}

	diffGit(t, repo, "checkout", "-q", "-b", "login/s1-auth")
	commitAt(t, repo, "s1 work", step())
	diffGit(t, repo, "checkout", "-q", "-b", "login/s2-tokens", "main")
	commitAt(t, repo, "s2 work", step())
	// Ambiguous S3 branches: commits count as activity only, no S3 slice.
	diffGit(t, repo, "checkout", "-q", "-b", "login/s3-a", "main")
	commitAt(t, repo, "s3a work", step())
	diffGit(t, repo, "checkout", "-q", "-b", "login/s3-b", "main")
	commitAt(t, repo, "s3b work", step())

	step()
	sendID(t, e, "claude-01", "--to", "codex-03", "--kind", "review_request", "--subject", "Review S1", "--body", "b")
	step()
	sendID(t, e, "claude-01", "--to", "codex-03", "--kind", "review_request", "--subject", "general review", "--body", "b")

	key := core.SessionKey{Server: fakeServer, SessionID: "session:a"}
	if err := e.refreshObserved(ctx, key, e.Now()); err != nil {
		t.Fatal(err)
	}
	sv, err := e.EpicStateOf("session:a")
	if err != nil {
		t.Fatal(err)
	}
	if sv.Progress != nil {
		t.Fatalf("declared Progress = %+v, want nil", sv.Progress)
	}
	o := sv.Observed
	if o == nil {
		t.Fatal("Observed is nil, want pre-declaration discovered progress")
	}
	if o.PlanComplete || o.Percent != nil {
		t.Fatalf("pre-declaration Observed must not fabricate completeness or percent: %+v", o)
	}
	if len(o.Slices) != 2 || o.Slices[0].ID != "S1" || o.Slices[0].Stage != store.StageReview ||
		o.Slices[1].ID != "S2" || o.Slices[1].Stage != store.StageImplementing {
		t.Fatalf("discovered slices = %+v, want S1=review and S2=implementing (no S3)", o.Slices)
	}
	if o.Activity.Commits != 4 || o.Activity.ReviewRequests != 2 {
		t.Fatalf("activity = %+v, want 4 commits + 2 review requests", o.Activity)
	}
}

// S2-8: Two open Epics sharing both the same Git repository and the same
// display name do not steal `<epic>/s*` Slice attribution from each other;
// commits remain counted as activity only when ownership is ambiguous.
func TestSharedNameEpicsInSameRepoDoNotStealDiscoveredSlices(t *testing.T) {
	e, hub := cockpitWorld(t)
	ctx := context.Background()
	repo := gitRepo(t, t.TempDir(), "app")
	at := time.Now().Add(-time.Hour).Truncate(time.Second)
	e.Now = func() time.Time { return at }
	diffGit(t, repo, "checkout", "-q", "-b", "main")
	commitAt(t, repo, "start", at.Add(-time.Hour))
	diffGit(t, repo, "update-ref", "refs/remotes/origin/main", "main")

	// Use two distinct worktrees sharing the same common Git dir so making the
	// second worktree temporarily unavailable tests S2-8 fail-closed behavior.
	wtB := filepath.Join(t.TempDir(), "wt-b")
	diffGit(t, repo, "worktree", "add", "-q", wtB, "HEAD")
	for _, pair := range []struct{ id, dir string }{{"session:a", repo}, {"session:b", wtB}} {
		lc := store.EpicLifecycle{
			SessionID: pair.id, Server: fakeServer, Name: "login", Dir: pair.dir,
			Hub: core.NewHubKey(fakeServer, hub), PersonalHandle: "pi-05",
			State: store.EpicOpened, OpenedAt: at.Add(-time.Minute),
		}
		must(t, e.Store.PutEpicLifecycle(lc))
		must(t, e.projectLifecycle(ctx, pair.id, at))
	}
	diffGit(t, repo, "checkout", "-q", "-b", "login/s1-auth")
	commitAt(t, repo, "shared commit", at.Add(time.Minute))

	for _, id := range []string{"session:a", "session:b"} {
		must(t, e.refreshObserved(ctx, core.SessionKey{Server: fakeServer, SessionID: id}, at.Add(2*time.Minute)))
		sv, err := e.EpicStateOf(id)
		must(t, err)
		if sv.Observed == nil {
			t.Fatalf("%s: Observed is nil, want activity-only record", id)
		}
		if len(sv.Observed.Slices) != 0 {
			t.Fatalf("%s: competing same-name Epic claimed Slices=%+v, want activity-only", id, sv.Observed.Slices)
		}
		if sv.Observed.Activity.Commits != 1 {
			t.Fatalf("%s: Activity.Commits=%d, want 1", id, sv.Observed.Activity.Commits)
		}
	}

	// S2-8 (R2): When the sibling Epic's worktree becomes temporarily
	// unavailable, session:a must fail closed (stay activity-only) instead of
	// stealing S1 attribution.
	wtBGone := wtB + ".gone"
	must(t, os.Rename(wtB, wtBGone))
	t.Cleanup(func() { _ = os.Rename(wtBGone, wtB) })
	must(t, e.refreshObserved(ctx, core.SessionKey{Server: fakeServer, SessionID: "session:a"}, at.Add(3*time.Minute)))
	svA, err := e.EpicStateOf("session:a")
	must(t, err)
	if svA.Observed == nil || len(svA.Observed.Slices) != 0 || svA.Observed.Activity.Commits != 1 {
		t.Fatalf("unavailable sibling let session:a steal S1: %+v", svA.Observed)
	}
}

// In the worktree corex leased for the Epic, the branch checked out tells its
// scope. Once git-slot no longer holds the slot for it, what is checked out
// there is another's work.
func TestTheWorktreeOfAnEpicTellsItsBranches(t *testing.T) {
	e, stub, session, a := keptSlotWorld(t)
	ctx := context.Background()
	lc, _, err := e.Store.EpicLifecycle(session)
	if err != nil {
		t.Fatal(err)
	}
	plan := []store.SliceProgress{{ID: "S1", Title: "one", Stage: store.StageQueued}, {ID: "S2", Title: "two", Stage: store.StageQueued}}
	since := time.Now().Add(-time.Hour)
	seen := func(want ...string) {
		t.Helper()
		got, _, err := e.sliceCommits(ctx, lc, since, plan)
		if err != nil {
			t.Fatal(err)
		}
		var of []string
		for _, c := range got {
			of = append(of, strings.Join(c.Slices, "+"))
		}
		if !slices.Equal(of, want) {
			t.Errorf("the commits seen are of %q, want %q", of, want)
		}
	}
	seen("") // on the Epic's first branch, of no Slice
	// The trunk moved since, and S1 is cut from it anew: the trunk's are no work.
	diffGit(t, a.Path, "checkout", "-q", "-f", "-b", "cache/s1-core", a.Base)
	commitAt(t, a.Path, "another's", time.Now())
	diffGit(t, a.Path, "update-ref", "refs/remotes/origin/main", "HEAD")
	seen()
	diffGit(t, a.Path, "checkout", "-q", "-f", "-b", "cache/s2-disk", a.Base)
	commitAt(t, a.Path, "the disk", time.Now())
	seen("S2")
	stub.set(func(s *stubState) {
		for i := range s.Slots {
			s.Slots[i].Lease = "another"
		}
	})
	seen()
}

// The panel shows cached EpicState.Observed without touching git, and drops it
// once the lead's declared record advances past Observed.Since.
func TestThePanelShowsWhatCorexSawOfAnEpic(t *testing.T) {
	e, _ := panelWorld(t)
	now := time.Now().Truncate(time.Second)
	e.Now = func() time.Time { return now }
	repo := observedRepo(t, e, now.Add(-time.Hour))
	diffGit(t, repo, "checkout", "-q", "-b", "cache/s1-core")
	commitAt(t, repo, "the model", now.Add(-time.Minute))
	recorded := now.Add(-30 * time.Minute)
	d, _, err := store.DeriveProgress(store.ProgressInput{Slices: []store.SliceProgress{{ID: "S1", Title: "Core", Stage: store.StageQueued, Branch: "cache/s1-core"}}}, nil, recorded)
	must(t, err)
	v := panelStoredView(panelT0, "quiet", 3605)
	v.Progress = &d
	must(t, e.Store.PutView("session:s", v))
	must(t, e.projectProgress(context.Background(), "session:s", recorded))

	key := core.SessionKey{Server: fakeServer, SessionID: "session:s"}
	must(t, e.refreshObserved(context.Background(), key, now))
	// Remove repo to prove panelProjection performs zero git reads.
	must(t, os.RemoveAll(repo))

	all, err := e.agents()
	must(t, err)
	held := slices.DeleteFunc(slices.Clone(all), func(r agent) bool { return r.SessionID != "session:s" })
	proj, err := e.panelProjection(Scope{Server: fakeServer, SessionID: "session:s"}, "auth-refresh", held, all, nil)
	must(t, err)
	if proj.View == nil || proj.View.Observed == nil || !proj.View.Observed.Raised() || proj.View.Observed.Activity.Commits != 1 {
		t.Fatalf("panel View.Observed = %+v, want cached raised Observed", proj.View)
	}
	// Advancing declared progress clears stale Observed.
	d2, _, err := store.DeriveProgress(store.ProgressInput{Slices: []store.SliceProgress{{ID: "S1", Title: "Core", Stage: store.StageImplementing, Branch: "cache/s1-core"}}}, nil, recorded.Add(time.Minute))
	must(t, err)
	v.Progress = &d2
	must(t, e.Store.PutView("session:s", v))
	must(t, e.projectProgress(context.Background(), "session:s", recorded.Add(time.Minute)))
	proj2, err := e.panelProjection(Scope{Server: fakeServer, SessionID: "session:s"}, "auth-refresh", held, all, nil)
	must(t, err)
	if proj2.View == nil || proj2.View.Observed != nil {
		t.Fatalf("after newer progress record, panel View.Observed = %+v, want nil", proj2.View.Observed)
	}
}

// observedRepo is the repository of the Epic session:s, whose main the remote has.
func observedRepo(t *testing.T, e Env, start time.Time) string {
	t.Helper()
	repo := gitRepo(t, t.TempDir(), "app")
	diffGit(t, repo, "checkout", "-q", "-b", "main")
	commitAt(t, repo, "start", start)
	diffGit(t, repo, "update-ref", "refs/remotes/origin/main", "main")
	must(t, e.Store.PutEpicLifecycle(store.EpicLifecycle{SessionID: "session:s", Server: fakeServer, Name: "auth-refresh", Dir: repo, State: store.EpicOpened, OpenedAt: start, PersonalHandle: "pi-05"}))
	return repo
}

// Which Slice a commit is of is read from how the branches lie, in whatever
// order the lead lists them.
func TestACommitIsOfTheBranchTheOthersAreStackedOn(t *testing.T) {
	e, _ := panelWorld(t)
	at := time.Now().Add(-time.Hour).Truncate(time.Second)
	repo := observedRepo(t, e, at.Add(-time.Hour))
	lc, _, err := e.Store.EpicLifecycle("session:s")
	must(t, err)
	seen := func(state string, want ...string) {
		t.Helper()
		got, _, err := e.sliceCommits(context.Background(), lc, at, []store.SliceProgress{{ID: "S2", Branch: "feat/disk"}, {ID: "S1", Branch: "feat/core"}})
		must(t, err)
		of := map[string]string{}
		for _, c := range got {
			of[c.Ref] = strings.Join(c.Slices, "+")
		}
		var subjects []string
		for sha, slice := range of {
			subjects = append(subjects, diffGit(t, repo, "log", "-1", "--format=%s", sha)+":"+slice)
		}
		slices.Sort(subjects)
		if !slices.Equal(subjects, want) {
			t.Errorf("%s: %q, want %q", state, subjects, want)
		}
	}
	diffGit(t, repo, "checkout", "-q", "-b", "feat/core")
	commitAt(t, repo, "core", at.Add(time.Minute))
	seen("one branch", "core:S1")
	diffGit(t, repo, "checkout", "-q", "-b", "feat/disk")
	seen("two at one commit", "core:")
	commitAt(t, repo, "disk", at.Add(2*time.Minute))
	seen("stacked", "core:S1", "disk:S2")
	diffGit(t, repo, "checkout", "-q", "feat/core")
	commitAt(t, repo, "fix", at.Add(3*time.Minute))
	seen("parted", "core:", "disk:S2", "fix:S1")
	diffGit(t, repo, "update-ref", "refs/heads/main", "feat/core") // landed
	seen("landed", "disk:S2")
	diffGit(t, repo, "update-ref", "-d", "refs/remotes/origin/main")
	diffGit(t, repo, "branch", "-m", "main", "next")
	seen("a trunk nobody can tell")
	diffGit(t, repo, "worktree", "add", "-q", "-f", t.TempDir()+"/lane", "feat/disk")
	diffGit(t, repo, "checkout", "-q", "next")
	seen("the trunk is where the main checkout is", "disk:S2")
}

// A panel snapshot reads cached EpicState.Observed immediately, and emits a
// panel upsert when HubSupervisor refreshes EpicState.Observed.
func TestAPanelTellsWhatCorexSawAsAChange(t *testing.T) {
	e, _ := panelWorld(t)
	now := time.Now().Truncate(time.Second)
	e.Now = func() time.Time { return now }
	repo := observedRepo(t, e, now.Add(-time.Hour))
	diffGit(t, repo, "checkout", "-q", "-b", "cache/s1-core")
	sha := commitAt(t, repo, "the model", now.Add(-time.Minute))
	d, _, err := store.DeriveProgress(store.ProgressInput{Slices: []store.SliceProgress{{ID: "S1", Title: "Core", Stage: store.StageQueued, Branch: "cache/s1-core"}}}, nil, now.Add(-30*time.Minute))
	must(t, err)
	v := panelStoredView(panelT0, "quiet", 3605)
	v.Progress = &d
	must(t, e.Store.PutView("session:s", v))
	must(t, e.projectProgress(context.Background(), "session:s", now.Add(-30*time.Minute)))
	out, stop := startPanel(t, e, human, "")
	first := await(t, out, "the snapshot", func(f map[string]any) bool { return f["type"] == "snapshot" })
	if o := field(panelOf(t, first), "view", "observed"); o != nil {
		t.Errorf("before supervisor refresh, observed was set: %v", o)
	}
	must(t, e.refreshObserved(context.Background(), core.SessionKey{Server: fakeServer, SessionID: "session:s"}, now))
	up := await(t, out, "what corex saw", func(f map[string]any) bool {
		return f["entity"] == "panel" && field(f, "value", "view", "observed") != nil
	})
	if got, _ := field(up, "value", "view", "observed", "slices").([]any); len(got) != 1 || field(got[0].(map[string]any), "evidence", "ref") != sha {
		t.Errorf("corex saw %v", got)
	}
	stop()
}
