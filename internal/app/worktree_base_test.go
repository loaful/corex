package app

import (
	"bytes"
	"context"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/store"
)

// gitOut is git's trimmed output in dir.
func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).Output()
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return strings.TrimSpace(string(out))
}

// pushAhead commits once on top of the remote at url's main and pushes it
// to the remote's branch, from a clone of its own, and returns the commit.
func pushAhead(t *testing.T, url, branch string) string {
	t.Helper()
	other := filepath.Join(t.TempDir(), "other")
	gitIn(t, filepath.Dir(other), "clone", "-q", "-b", "main", url, other)
	gitIn(t, other, "-c", "user.email=t@example.invalid", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "ahead of "+branch)
	gitIn(t, other, "push", "-q", "origin", "HEAD:refs/heads/"+branch)
	return gitOut(t, other, "rev-parse", "HEAD")
}

// silentOrigin gives repo an origin that never answers: the user's ssh
// connects to it and hangs.
func silentOrigin(t *testing.T, repo string) {
	t.Helper()
	ssh := filepath.Join(t.TempDir(), "ssh")
	if err := os.WriteFile(ssh, []byte("#!/bin/sh\nsleep 30\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_SSH_COMMAND", ssh)
	gitIn(t, repo, "remote", "add", "origin", "ssh://host.invalid/r")
}

// behindOrigin leaves repo's main checkout behind its origin: origin (a
// bare repository, made when repo has none), whose default branch is main,
// gets a commit repo has never fetched, so repo's main and its origin/main
// stay where they were. It returns origin's new tip.
func behindOrigin(t *testing.T, repo string) string {
	t.Helper()
	if exec.Command("git", "-C", repo, "remote", "get-url", "origin").Run() != nil {
		bare := filepath.Join(physical(t, t.TempDir()), "origin.git")
		gitIn(t, filepath.Dir(bare), "init", "-q", "--bare", "-b", "main", bare)
		gitIn(t, repo, "remote", "add", "origin", bare)
		gitIn(t, repo, "push", "-q", "-u", "origin", "main")
	}
	url := gitOut(t, repo, "remote", "get-url", "origin")
	// origin's default branch is main, whatever init.defaultBranch says.
	gitIn(t, url, "symbolic-ref", "HEAD", "refs/heads/main")
	return pushAhead(t, url, "main")
}

// A delivery Epic's branch starts at origin's default branch as it is now,
// not at a main checkout left behind it: epic open asks origin, fetches
// that branch's objects, and asks git-slot for the branch from its tip. No
// ref moves, even one a configured refspec maps origin's branch to or one
// a symbolic origin/main points at (here the checked-out main), and the
// main checkout's branch, HEAD, and files stay as they were.
func TestTheLeadsBranchStartsAtOriginsFreshDefaultBranch(t *testing.T) {
	e, _, loc, goal, stub := worktreeWorld(t)
	repo := physical(t, filepath.Dir(goal))
	stale := gitOut(t, repo, "rev-parse", "HEAD")
	tip := behindOrigin(t, repo)
	if tip == stale || gitOut(t, repo, "rev-parse", "origin/main") != stale {
		t.Fatalf("the world: origin's tip %s, the checkout %s", tip, stale)
	}
	gitIn(t, repo, "branch", "local-cache")
	gitIn(t, repo, "config", "--add", "remote.origin.fetch", "+refs/heads/main:refs/heads/local-cache")
	gitIn(t, repo, "symbolic-ref", "refs/remotes/origin/main", "refs/heads/main")
	refs := gitOut(t, repo, "for-each-ref", "--format=%(refname) %(objectname) %(symref)")
	status := gitOut(t, repo, "status", "--porcelain")
	res, err := openWithin(e, loc, EpicRequest{Name: "fresh", Dir: repo, Goal: goal, Asked: "go"}, slotOpenBudget)
	if res.SessionID == "" || res.Worktree == nil {
		t.Fatalf("open: %+v %v", res, err)
	}
	got := stub.verbs("assign")
	if want := "assign " + res.Worktree.Branch + " --new-branch --from " + tip + " "; len(got) != 1 || !strings.HasPrefix(got[0], want) {
		t.Fatalf("git-slot was asked %q, want prefix %q (the checkout's stale HEAD is %s)", got, want, stale)
	}
	if head, branch, now := gitOut(t, repo, "rev-parse", "HEAD"), gitOut(t, repo, "symbolic-ref", "HEAD"), gitOut(t, repo, "status", "--porcelain"); head != stale || branch != "refs/heads/main" || now != status {
		t.Fatalf("the main checkout moved: %s at %s (was main at %s), status %q (was %q)", branch, head, stale, now, status)
	}
	if now := gitOut(t, repo, "for-each-ref", "--format=%(refname) %(objectname) %(symref)"); now != refs {
		t.Errorf("the open moved refs:\n%s\nwere\n%s", now, refs)
	}
}

// What the lead's branch started at is in the result: the remote's
// default branch as fetched (origin's, else the only remote's, whatever
// that branch is named and wherever the local origin/HEAD points), or the
// main checkout's HEAD with why: no remote (as before), a remote that
// refuses, one that never answers, and a fetch that fails after the remote
// named its branch, the last three said on Diagnostics too. A remote named
// like an option is a remote, and only the remote's own HEAD names its
// default branch. A dry run reports the tip the remote advertises and
// fetches nothing.
func TestTheResultSaysWhichBaseTheLeadsBranchStartedAt(t *testing.T) {
	for _, c := range []struct {
		name  string
		setup func(t *testing.T, repo string) string // the base the open should use; "" for HEAD
		from  string
		why   string // Fallback's prefix
		dry   bool
	}{
		{"fetched", behindOrigin, "origin/main", "", true},
		{"another default branch", func(t *testing.T, repo string) string {
			behindOrigin(t, repo)
			url := gitOut(t, repo, "remote", "get-url", "origin")
			gitIn(t, repo, "remote", "set-head", "origin", "main")
			tip := pushAhead(t, url, "trunk")
			gitIn(t, url, "symbolic-ref", "HEAD", "refs/heads/trunk")
			return tip
		}, "origin/trunk", "", false},
		{"the only remote", func(t *testing.T, repo string) string {
			tip := behindOrigin(t, repo)
			gitIn(t, repo, "remote", "rename", "origin", "upstream")
			return tip
		}, "upstream/main", "", false},
		{"a remote named like an option", func(t *testing.T, repo string) string {
			tip := behindOrigin(t, repo)
			gitIn(t, repo, "remote", "rename", "--", "origin", "-upstream")
			return tip
		}, "-upstream/main", "", false},
		{"another symref named HEAD", func(t *testing.T, repo string) string {
			tip := behindOrigin(t, repo)
			url := gitOut(t, repo, "remote", "get-url", "origin")
			pushAhead(t, url, "other")
			gitIn(t, url, "symbolic-ref", "refs/heads/topic/HEAD", "refs/heads/other")
			return tip
		}, "origin/main", "", false},
		{"no remote", nil, "HEAD", baseNoRemote, false},
		{"refused", func(t *testing.T, repo string) string {
			gitIn(t, repo, "remote", "add", "origin", filepath.Join(t.TempDir(), "missing.git"))
			return ""
		}, "HEAD", "asking origin for its default branch failed: ", false},
		{"silent", func(t *testing.T, repo string) string {
			silentOrigin(t, repo)
			return ""
		}, "HEAD", "origin did not answer within ", false},
		{"fetch fails", func(t *testing.T, repo string) string {
			behindOrigin(t, repo)
			// origin answers, and its objects have nowhere to go.
			readOnlyTree(t, filepath.Join(repo, ".git", "objects"))
			return ""
		}, "HEAD", "fetching origin's main failed: ", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			e, _, loc, goal, stub := worktreeWorld(t)
			if c.name == "silent" {
				e.timings.baseFetchTimeout = 500 * time.Millisecond
			}
			var diag bytes.Buffer
			old := Diagnostics
			Diagnostics = &diag
			t.Cleanup(func() { Diagnostics = old })
			repo := physical(t, filepath.Dir(goal))
			want := gitOut(t, repo, "rev-parse", "HEAD")
			if c.setup != nil {
				if tip := c.setup(t, repo); tip != "" {
					want = tip
				}
			}
			req := EpicRequest{Name: "base", Dir: repo, Goal: goal, Asked: "go"}
			if c.dry {
				refs := gitOut(t, repo, "for-each-ref")
				dry := req
				dry.DryRun = true
				plan, err := openWithin(e, loc, dry, slotOpenBudget)
				if err != nil || plan.Plan == nil || plan.Plan.WorktreeBase == nil || *plan.Plan.WorktreeBase != (WorktreeBase{Commit: want, From: c.from}) {
					t.Fatalf("the dry run's plan %+v %v", plan.Plan, err)
				}
				if now := gitOut(t, repo, "for-each-ref"); now != refs || exec.Command("git", "-C", repo, "cat-file", "-e", want+"^{commit}").Run() == nil {
					t.Fatalf("the dry run fetched: refs\n%s\nwere\n%s\n(or %s is in the object store)", now, refs, want)
				}
			}
			res, err := openWithin(e, loc, req, slotOpenBudget)
			if res.SessionID == "" || res.Worktree == nil || res.WorktreeBase == nil {
				t.Fatalf("open: %+v %v", res, err)
			}
			b := *res.WorktreeBase
			if b.Commit != want || b.From != c.from || !strings.HasPrefix(b.Fallback, c.why) || (c.why == "") != (b.Fallback == "") {
				t.Fatalf("worktree_base %+v, want commit %s from %s, fallback %q…", b, want, c.from, c.why)
			}
			if got := stub.verbs("assign"); len(got) != 1 || !strings.Contains(got[0], " --from "+want+" ") {
				t.Fatalf("git-slot was asked %q, want --from %s", got, want)
			}
			if said := b.Fallback != "" && strings.Contains(diag.String(), b.Fallback); said != (c.why != "" && c.why != baseNoRemote) {
				t.Errorf("Diagnostics %q (fallback %q)", diag.String(), b.Fallback)
			}
		})
	}
}

// readOnlyTree makes every directory under root read-only until the test
// ends.
func readOnlyTree(t *testing.T, root string) {
	t.Helper()
	var dirs []string
	if err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			dirs = append(dirs, p)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for _, d := range dirs {
		if err := os.Chmod(d, 0o555); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		for _, d := range dirs {
			_ = os.Chmod(d, 0o755)
		}
	})
}

// A remote that never answers costs the open its bounded share, its git
// and every child of it killed: with little time left, the base still
// falls back to HEAD before the open's own deadline.
func TestASilentRemoteLeavesTimeToFallBack(t *testing.T) {
	repo := physical(t, t.TempDir())
	gitCommitted(t, repo)
	silentOrigin(t, repo)
	for _, budget := range []time.Duration{900 * time.Millisecond, 1500 * time.Millisecond, 3 * time.Second} {
		ctx, cancel := context.WithTimeout(context.Background(), budget)
		began := time.Now()
		b, err := freshBase(ctx, repo, repo, false)
		took := time.Since(began)
		cancel()
		if err != nil || b.From != "HEAD" || !strings.Contains(b.Fallback, "did not answer within") && !strings.Contains(b.Fallback, "was not asked") || took >= budget {
			t.Fatalf("budget %s: %+v %v after %s", budget, b, err, took)
		}
	}
}

// The real git-slot puts the lead's slot at origin's fresh tip while the
// main checkout sits behind it.
func TestTheRealGitSlotStartsTheLeadAtOriginsFreshTip(t *testing.T) {
	e, _, loc, goal, _ := realWorld(t, true)
	repo := physical(t, filepath.Dir(goal))
	stale := gitOut(t, repo, "rev-parse", "HEAD")
	tip := behindOrigin(t, repo)
	res, err := openWithin(e, loc, EpicRequest{Name: "real fresh", Dir: repo, Goal: goal, Asked: "go"}, slotOpenBudget)
	if res.SessionID == "" || res.Worktree == nil {
		t.Fatalf("open: %+v %v", res, err)
	}
	if head := gitOut(t, res.Worktree.Dir, "rev-parse", "HEAD"); head != tip {
		t.Fatalf("the lead's slot starts at %s, want origin's tip %s (the checkout's HEAD is %s)", head, tip, stale)
	}
	if head := gitOut(t, repo, "rev-parse", "HEAD"); head != stale {
		t.Fatalf("the main checkout moved to %s from %s", head, stale)
	}
}

// A keyed retry that finds its first run's slot still held reports no
// base, in a dry run as in the open: that slot's branch started where its
// first run resolved, which this run did not see. Here the first run fell
// back to HEAD (origin refused) and the retry's origin now names that very
// commit, so a base resolved now would claim a fetched origin/main.
func TestAResumedSlotReportsNoBaseItDidNotResolve(t *testing.T) {
	e, _, loc, goal, stub := worktreeWorld(t)
	repo := physical(t, filepath.Dir(goal))
	gitIn(t, repo, "remote", "add", "origin", filepath.Join(t.TempDir(), "missing.git"))
	req := EpicRequest{Name: "resumed", Dir: repo, Goal: goal, Asked: "go", OpID: "op-resumed"}
	first, err := openWithin(e, loc, req, slotOpenBudget)
	if first.Worktree == nil || first.WorktreeBase == nil || first.WorktreeBase.From != "HEAD" {
		t.Fatalf("the first open: %+v %v", first, err)
	}
	// The first run ended before recording its op: the retry finds only
	// its held slot.
	if err := e.Store.DeleteEpicOp(store.EpicOpOpen, req.OpID); err != nil {
		t.Fatal(err)
	}
	bare := filepath.Join(physical(t, t.TempDir()), "origin.git")
	gitIn(t, filepath.Dir(bare), "init", "-q", "--bare", "-b", "main", bare)
	gitIn(t, repo, "remote", "set-url", "origin", bare)
	gitIn(t, repo, "push", "-q", "origin", "main")
	dry := req
	dry.DryRun = true
	plan, err := openWithin(e, loc, dry, slotOpenBudget)
	if err != nil || plan.Plan == nil || plan.Plan.WorktreeBase != nil {
		t.Fatalf("the dry retry's plan %+v %v", plan.Plan, err)
	}
	again, err := openWithin(e, loc, req, slotOpenBudget)
	if again.Worktree == nil || *again.Worktree != *first.Worktree || again.WorktreeBase != nil || len(stub.verbs("assign")) != 1 {
		t.Fatalf("the retry %+v (base %+v) %v; git-slot assigns %q", again.Worktree, again.WorktreeBase, err, stub.verbs("assign"))
	}
}
