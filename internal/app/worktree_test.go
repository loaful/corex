package app

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/crew"
	"github.com/loaful/corex/internal/install"
	"github.com/loaful/corex/internal/store"
)

// gitCommitted makes dir a git repository with one commit.
func gitCommitted(t *testing.T, dir string) {
	t.Helper()
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"-c", "user.email=t@example.invalid", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "init"},
	} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
}

// worktreeWorld is openEpicWorld whose goal directory is a git repository,
// with a git-slot stub whose slots (slot-01..03 under its root) the lead's
// harnesses trust.
func worktreeWorld(t *testing.T) (Env, *fakeTerm, Location, string, *gitSlotStub) {
	t.Helper()
	e, term, loc, goal := openEpicWorld(t)
	repo := physical(t, filepath.Dir(goal))
	gitCommitted(t, repo)
	root := physical(t, t.TempDir())
	stub := newGitSlotStub(t, root)
	e.Slots = GitSlot{Bin: stub.bin}
	e.timings.awaitEpicMax = 50 * time.Millisecond
	trustAgy(t, e, repo, filepath.Join(root, "slot-01"), filepath.Join(root, "slot-02"), filepath.Join(root, "slot-03"))
	// Claude looks no higher than a repository's top for its trust.
	if _, err := install.TrustClaudeProject(context.Background(), filepath.Join(e.TranscriptHome, ".claude.json"), repo); err != nil {
		t.Fatal(err)
	}
	return e, term, loc, goal, stub
}

// A delivery Epic in a git repository starts its lead in a worktree
// git-slot allocated for it, on a new branch of the Epic's cut from HEAD
// (the repository has no origin),
// and says so in its result, its op record, and the lead's brief; the
// Epic's recorded dir stays the main checkout. A retry under its op id
// reports the same worktree and allocates nothing more.
func TestADeliveryEpicsLeadStartsInItsWorktree(t *testing.T) {
	e, term, loc, goal, stub := worktreeWorld(t)
	repo := physical(t, filepath.Dir(goal))
	req := EpicRequest{Name: "Login revamp!", Dir: repo, Goal: goal, OpID: "me:board:epic-wt#open"}
	res, err := openWithin(e, loc, req, slotOpenBudget)
	if res.SessionID == "" {
		t.Fatalf("open: %+v %v", res, err)
	}
	root := stub.state().Root
	if res.Worktree == nil || res.NoWorktree != "" || !strings.HasPrefix(res.Worktree.Branch, "epic/login-revamp-") || res.Worktree.Dir != filepath.Join(root, "slot-01") {
		t.Fatalf("the result's worktree %+v (no_worktree %q)", res.Worktree, res.NoWorktree)
	}
	head, err := exec.Command("git", "-C", repo, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	wantPrefix := "assign " + res.Worktree.Branch + " --new-branch --from " + strings.TrimSpace(string(head)) + " --no-cd --timeout "
	got := stub.verbs("assign")
	if len(got) != 1 || !strings.HasPrefix(got[0], wantPrefix) {
		t.Fatalf("git-slot was asked %q, want prefix %q", got, wantPrefix)
	}
	timeout, err := time.ParseDuration(strings.TrimPrefix(got[0], wantPrefix))
	if err != nil || timeout <= 0 || timeout >= slotOpenBudget {
		t.Fatalf("git-slot assign --timeout %q (err %v), want in (0, %s)", strings.TrimPrefix(got[0], wantPrefix), err, slotOpenBudget)
	}
	panes := term.sessions_[0].panes
	if len(panes) != 1 || panes[0].Dir != res.Worktree.Dir {
		t.Fatalf("the lead's pane starts in %+v, want %s", panes, res.Worktree.Dir)
	}
	cmd := strings.Join(panes[0].Command, " ")
	if !strings.Contains(cmd, "You start in "+res.Worktree.Dir) || !strings.Contains(cmd, res.Worktree.Branch) {
		t.Errorf("the lead's brief does not name its worktree: %s", cmd)
	}
	// run-goal decides what each Slice is cut from and what runs in
	// parallel; the worktree note names the lane and serializes nothing.
	if strings.Contains(cmd, "one after another") || strings.Contains(cmd, "git switch -c") || !strings.Contains(cmd, "skill run-goal says what each Slice branch is cut from") {
		t.Errorf("the lead's brief restates how run-goal cuts Slices: %s", cmd)
	}
	if lc, ok, _ := e.Store.EpicLifecycle(res.SessionID); !ok || lc.Dir != repo {
		t.Errorf("the lifecycle's dir %q, want the main checkout %s", lc.Dir, repo)
	}
	op, _, _ := e.Store.EpicOp(store.EpicOpOpen, req.OpID)
	if op.WorktreeDir != res.Worktree.Dir || op.WorktreeBranch != res.Worktree.Branch {
		t.Fatalf("the op record %+v", op)
	}
	adoptPane(t, e, res.Lead.Block, "claude-02", implementerRole)
	again, err := openWithin(e, loc, req, slotOpenBudget)
	if err != nil || !again.Replayed || again.Worktree == nil || *again.Worktree != *res.Worktree || len(term.sessions_) != 1 || len(stub.verbs("assign")) != 1 {
		t.Fatalf("the retry %+v %v; sessions %d, git-slot assigns %q", again, err, len(term.sessions_), stub.verbs("assign"))
	}
}

// No worktree is taken for a design Epic, a directory outside git, or with
// no git-slot: the lead starts in the Epic's dir, and the result says why,
// never a worktree; a delivery lead is told it starts in the checkout
// itself, and why, so it takes a worktree of its own.
func TestAnEpicWithoutAWorktreeSaysWhy(t *testing.T) {
	for _, c := range []struct {
		name, crew, why string
		git, slots      bool
	}{
		{"design", designCrew, noWorktreeDesign, true, true},
		{"not git", "", noWorktreeNoGit, false, true},
		{"no git-slot", "", noWorktreeNoSlot, true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			e, term, loc, goal := openEpicWorld(t)
			dir := physical(t, filepath.Dir(goal))
			e.Crews = crew.Load
			if c.git {
				gitCommitted(t, dir)
				// Claude looks for its trust no higher than a repository's top.
				if _, err := install.TrustClaudeProject(context.Background(), filepath.Join(e.TranscriptHome, ".claude.json"), dir); err != nil {
					t.Fatal(err)
				}
			}
			stub := newGitSlotStub(t, t.TempDir())
			if c.slots {
				e.Slots = GitSlot{Bin: stub.bin}
			}
			e.timings.awaitEpicMax = 50 * time.Millisecond
			res, err := openWithin(e, loc, EpicRequest{Name: "x", Dir: dir, Goal: goal, Crew: c.crew, Asked: "go"}, slotOpenBudget)
			if res.SessionID == "" || res.Worktree != nil || res.NoWorktree != c.why || len(stub.verbs("assign")) != 0 {
				t.Fatalf("%+v (%v); git-slot calls %q", res, err, stub.calls())
			}
			p := term.sessions_[0].panes[0]
			brief := strings.Join(p.Command, " ")
			// Only a git checkout left without a slot is told to keep its
			// branch clear; outside git there is no branch to cut.
			checkout := "You start in " + dir + ", the repository's checkout itself: no worktree was allocated for this Epic (" + c.why + "). Leave its branch and changes alone"
			bare := "You start in " + dir + ": no worktree was allocated for this Epic (" + c.why + ")."
			told := map[string]bool{noWorktreeDesign: false, noWorktreeNoGit: strings.HasSuffix(brief, bare), noWorktreeNoSlot: strings.Contains(brief, checkout)}[c.why]
			wrong := c.why != noWorktreeNoSlot && strings.Contains(brief, "Slice branches") || c.why == noWorktreeDesign && strings.Contains(brief, "You start in ")
			if p.Dir != dir || told != (c.crew != designCrew) || wrong || strings.Contains(brief, "a worktree on branch") || strings.Contains(brief, "in your worktree") {
				t.Fatalf("the lead's pane %+v", p)
			}
		})
	}
}

// A git-slot refusal (a hook awaiting approval, a full pool) stops the open
// before any session exists, naming git-slot's reason; it attached nothing,
// so nothing is left to release or list.
func TestAGitSlotRefusalStopsTheOpen(t *testing.T) {
	e, term, loc, goal, stub := worktreeWorld(t)
	stub.set(func(s *stubState) { s.Assign = "fail:hook_unapproved" })
	_, err := openWithin(e, loc, EpicRequest{Name: "x", Dir: filepath.Dir(goal), Goal: goal, Asked: "go"}, slotOpenBudget)
	if !hasReason(err, "worktree_hook_unapproved") || !strings.Contains(err.Error(), "git-slot hook approve") || len(term.sessions_) != 0 || len(stub.verbs("park")) != 0 {
		t.Fatalf("open on a refusal: %v; sessions %d; git-slot calls %q", err, len(term.sessions_), stub.calls())
	}
	if slots := listedSlots(t, e); len(slots) != 0 {
		t.Fatalf("a refused assign is listed: %+v", slots)
	}
}

// A slot is a linked worktree beside the repository: a lead whose user
// trusts only the main checkout starts in it with no folder dialog, while a
// directory that is no worktree of the repository is refused, and released.
func TestASlotIsTrustedThroughItsMainCheckout(t *testing.T) {
	for _, linked := range []bool{true, false} {
		t.Run(map[bool]string{true: "linked worktree", false: "plain directory"}[linked], func(t *testing.T) {
			e, term, loc, goal := openEpicWorld(t)
			repo := physical(t, filepath.Dir(goal))
			gitCommitted(t, repo)
			claudeJSON := filepath.Join(e.TranscriptHome, ".claude.json")
			if err := os.Remove(claudeJSON); err != nil {
				t.Fatal(err)
			}
			if _, err := install.TrustClaudeProject(context.Background(), claudeJSON, repo); err != nil {
				t.Fatal(err)
			}
			slot := filepath.Join(physical(t, t.TempDir()), "slot-01")
			if linked {
				if out, err := exec.Command("git", "-C", repo, "worktree", "add", "-q", "--detach", slot).CombinedOutput(); err != nil {
					t.Fatalf("git worktree add: %v\n%s", err, out)
				}
			}
			stub := newGitSlotStub(t, filepath.Dir(slot))
			e.Slots = GitSlot{Bin: stub.bin}
			e.timings.awaitEpicMax = 50 * time.Millisecond
			res, err := openWithin(e, loc, EpicRequest{Name: "x", Dir: repo, Goal: goal, OpID: "op-trust"}, slotOpenBudget)
			if !linked {
				if err == nil || !strings.Contains(err.Error(), "untrusted") || len(term.sessions_) != 0 || len(stub.attached()) != 0 {
					t.Fatalf("a plain directory as the slot: %+v %v; attached %+v", res, err, stub.attached())
				}
				return
			}
			if res.SessionID == "" || res.Worktree == nil || res.Worktree.Dir != slot || term.sessions_[0].panes[0].Dir != slot {
				t.Fatalf("the lead in its linked worktree: %+v %v", res, err)
			}
		})
	}
}

// An open the trust gate refuses in the Epic's own directory asks git-slot
// for nothing, so it leaves no slot or branch behind.
func TestARefusedOpenTakesNoSlot(t *testing.T) {
	e, term, loc, goal, stub := worktreeWorld(t)
	repo := physical(t, filepath.Dir(goal))
	if err := os.Remove(filepath.Join(e.TranscriptHome, ".claude.json")); err != nil {
		t.Fatal(err)
	}
	_, err := openWithin(e, loc, EpicRequest{Name: "x", Dir: repo, Goal: goal, Asked: "go"}, slotOpenBudget)
	if err == nil || len(stub.verbs("assign")) != 0 || len(term.sessions_) != 0 {
		t.Fatalf("an untrusted open: %v; git-slot calls %q; sessions %d", err, stub.calls(), len(term.sessions_))
	}
}

// The lead's directory is the Epic's dir's counterpart in the slot, and is
// refused when the slot's commit makes it a symlink out of the slot or
// lacks it.
func TestTheLeadsDirStaysInsideItsSlot(t *testing.T) {
	top, slot, outside := physical(t, t.TempDir()), physical(t, t.TempDir()), physical(t, t.TempDir())
	for _, d := range []string{filepath.Join(top, "web"), filepath.Join(top, "api"), filepath.Join(top, "gone"), filepath.Join(slot, "web")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(slot, "api")); err != nil {
		t.Fatal(err)
	}
	if d, err := withinSlot(slot, top, filepath.Join(top, "web")); err != nil || d != filepath.Join(slot, "web") {
		t.Fatalf("web: %q %v", d, err)
	}
	if d, err := withinSlot(slot, top, top); err != nil || d != slot {
		t.Fatalf("the top: %q %v", d, err)
	}
	if d, err := withinSlot(slot, top, filepath.Join(top, "api")); !hasReason(err, "worktree_dir_outside") {
		t.Fatalf("a symlink out of the slot: %q %v", d, err)
	}
	if d, err := withinSlot(slot, top, filepath.Join(top, "gone")); !hasReason(err, "worktree_dir_missing") {
		t.Fatalf("a dir the slot lacks: %q %v", d, err)
	}
}

func hasReason(err error, reason string) bool {
	_, r := guardReason(err)
	return r == reason
}

// assignTimeoutArg extracts the --timeout duration from a single git-slot
// assign invocation recorded by stub.
func assignTimeoutArg(t *testing.T, calls []string) time.Duration {
	t.Helper()
	if len(calls) != 1 {
		t.Fatalf("git-slot assign calls %q, want 1", calls)
	}
	fields := strings.Fields(calls[0])
	for i := 0; i+1 < len(fields); i++ {
		if fields[i] == "--timeout" {
			d, err := time.ParseDuration(fields[i+1])
			if err != nil {
				t.Fatalf("parse --timeout %q in %q: %v", fields[i+1], calls[0], err)
			}
			return d
		}
	}
	t.Fatalf("no --timeout flag in %q", calls[0])
	return 0
}

// git-slot assign's --timeout aligns with git-slot's 2m default when ctx has
// no deadline, scales with larger ctx deadlines (e.g. epic open --timeout 3m
// or the 90s default) while keeping a grace margin so git-slot emits a clean
// JSON cancelled envelope before exec.CommandContext kills it, and respects
// short deadlines without hanging.
func TestGitSlotAssignTimeoutScalesWithContext(t *testing.T) {
	t.Run("no deadline uses 2m default", func(t *testing.T) {
		e, _, _, goal, stub := worktreeWorld(t)
		repo := physical(t, filepath.Dir(goal))
		head, err := exec.Command("git", "-C", repo, "rev-parse", "HEAD").Output()
		if err != nil {
			t.Fatal(err)
		}
		ans, err := e.Slots.assign(context.Background(), repo, "epic/default-timeout", strings.TrimSpace(string(head)))
		if err != nil || !ans.Attached {
			t.Fatalf("assign: %+v %v", ans, err)
		}
		got := assignTimeoutArg(t, stub.verbs("assign"))
		if got < 2*time.Minute {
			t.Fatalf("no-deadline assign --timeout = %s, want >= 2m", got)
		}
	})

	t.Run("large deadline (3m) passes larger budget with grace margin", func(t *testing.T) {
		e, _, loc, goal, stub := worktreeWorld(t)
		repo := physical(t, filepath.Dir(goal))
		stub.set(func(s *stubState) { s.Assign = "fail:pool_full" })
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		op, err := asPane(e, loc.Block).ResolveOperator(locEnv(loc))
		if err != nil {
			t.Fatal(err)
		}
		_, err = e.OpenEpicFor(ctx, op, EpicRequest{Name: "big-repo", Dir: repo, Goal: goal, Asked: "go"})
		if !hasReason(err, "worktree_pool_full") {
			t.Fatalf("open: %v", err)
		}
		got := assignTimeoutArg(t, stub.verbs("assign"))
		// Must exceed git-slot's 2m default (and the old 30s cap) while leaving
		// at least 5s headroom before the 3m ctx deadline kills the process.
		if got <= 2*time.Minute || got > 3*time.Minute-5*time.Second {
			t.Fatalf("3m-deadline assign --timeout = %s, want in (2m, 2m55s]", got)
		}
	})

	t.Run("90s deadline passes budget above 30s with grace margin", func(t *testing.T) {
		e, _, loc, goal, stub := worktreeWorld(t)
		repo := physical(t, filepath.Dir(goal))
		stub.set(func(s *stubState) { s.Assign = "fail:pool_full" })
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		op, err := asPane(e, loc.Block).ResolveOperator(locEnv(loc))
		if err != nil {
			t.Fatal(err)
		}
		_, err = e.OpenEpicFor(ctx, op, EpicRequest{Name: "default-open", Dir: repo, Goal: goal, Asked: "go"})
		if !hasReason(err, "worktree_pool_full") {
			t.Fatalf("open: %v", err)
		}
		got := assignTimeoutArg(t, stub.verbs("assign"))
		if got <= 30*time.Second || got > 90*time.Second-5*time.Second {
			t.Fatalf("90s-deadline assign --timeout = %s, want in (30s, 1m25s]", got)
		}
	})

	t.Run("short deadline lets git-slot return clean cancelled envelope before kill", func(t *testing.T) {
		e, _, _, goal, stub := worktreeWorld(t)
		repo := physical(t, filepath.Dir(goal))
		plan, err := e.planWorktree(context.Background(), "", repo)
		if err != nil {
			t.Fatalf("planWorktree: %v", err)
		}
		stub.set(func(s *stubState) { s.Assign = "timeout" })
		const budget = 2 * time.Second
		ctx, cancel := context.WithTimeout(context.Background(), budget)
		defer cancel()
		start := time.Now()
		_, _, _, err = e.acquireWorktree(ctx, acquirer{session: "session:me"}, plan, "short-timeout", repo, "", false)
		elapsed := time.Since(start)
		if !hasReason(err, "worktree_cancelled") {
			t.Fatalf("short-deadline timeout gave %v (elapsed %s), want worktree_cancelled (clean envelope before SIGKILL)", err, elapsed)
		}
		if len(listedSlots(t, e)) != 0 {
			t.Fatalf("clean cancelled assign left listed slots %+v", listedSlots(t, e))
		}
		got := assignTimeoutArg(t, stub.verbs("assign"))
		if got <= 0 || got >= budget {
			t.Fatalf("short-deadline assign --timeout = %s, want in (0, %s)", got, budget)
		}
	})

	t.Run("short deadline kills hung git-slot without hanging", func(t *testing.T) {
		e, _, _, goal, stub := worktreeWorld(t)
		repo := physical(t, filepath.Dir(goal))
		// Run preflight before arming the short deadline so git-slot version
		// under -race cannot exhaust the budget before assign is reached.
		plan, err := e.planWorktree(context.Background(), "", repo)
		if err != nil {
			t.Fatalf("planWorktree: %v", err)
		}
		stub.set(func(s *stubState) { s.Assign = "hang" })
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		start := time.Now()
		_, _, _, err = e.acquireWorktree(ctx, acquirer{session: "session:me"}, plan, "hung-slot", repo, "", false)
		elapsed := time.Since(start)
		if got := stub.verbs("assign"); len(got) != 1 {
			t.Fatalf("expected assign to be reached once, got %q (err %v, elapsed %s)", got, err, elapsed)
		}
		if !hasReason(err, "worktree_uncertain") {
			t.Fatalf("hung git-slot gave %v (elapsed %s), want worktree_uncertain", err, elapsed)
		}
		if elapsed > 5*time.Second {
			t.Fatalf("hung git-slot took %s, expected bounded shutdown near 1s", elapsed)
		}
		if slots := listedSlots(t, e); len(slots) != 1 || slots[0]["state"] != "uncertain" {
			t.Fatalf("hung git-slot listed %+v, want 1 uncertain slot", slots)
		}
	})
}

// Against the real git-slot binary, a pre-assign hook that outlives the
// caller's short deadline hits git-slot's own --timeout (which kills its hook
// process group) and returns a clean JSON hook_rejected envelope before
// exec.CommandContext SIGKILLs git-slot, leaving no uncertain slot.
func TestTheRealGitSlotAssignTimeoutEmitsCleanEnvelopeBeforeKill(t *testing.T) {
	e, term, loc, goal, bin := realWorld(t, false)
	repo := physical(t, filepath.Dir(goal))
	if err := os.WriteFile(filepath.Join(os.Getenv("GIT_SLOT_STATE_DIR"), "config.toml"), []byte("pre-assign = \"sleep 30\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err := openWithin(e, loc, EpicRequest{Name: "hook-timeout", Dir: repo, Goal: goal, Asked: "go"}, 4*time.Second)
	elapsed := time.Since(start)
	if !hasReason(err, "worktree_hook_rejected") {
		t.Fatalf("real git-slot pre-assign timeout gave %v (elapsed %s), want worktree_hook_rejected (clean JSON envelope before SIGKILL)", err, elapsed)
	}
	if len(term.sessions_) != 0 || len(listedSlots(t, e)) != 0 {
		t.Fatalf("clean timed-out assign left sessions %d or listed slots %+v", len(term.sessions_), listedSlots(t, e))
	}
	for _, row := range realSlots(t, bin, repo) {
		if row.State == "attached" {
			t.Fatalf("timed-out pre-assign left slot attached: %+v", row)
		}
	}
}

func TestGitSlotRunContextAndBounds(t *testing.T) {
	t.Run("run context keeps large deadline unclamped", func(t *testing.T) {
		want := time.Now().Add(3 * time.Minute)
		ctx, cancel := context.WithDeadline(context.Background(), want)
		defer cancel()
		gotCtx, gotCancel := gitSlotRunContext(ctx)
		defer gotCancel()
		dl, ok := gotCtx.Deadline()
		if !ok || !dl.Equal(want) {
			t.Fatalf("run context deadline = (%v, %v), want exact %v", dl, ok, want)
		}
	})

	t.Run("run context keeps short deadline", func(t *testing.T) {
		want := time.Now().Add(slotOpenBudget)
		ctx, cancel := context.WithDeadline(context.Background(), want)
		defer cancel()
		gotCtx, gotCancel := gitSlotRunContext(ctx)
		defer gotCancel()
		dl, ok := gotCtx.Deadline()
		if !ok || !dl.Equal(want) {
			t.Fatalf("run context deadline = (%v, %v), want exact %v", dl, ok, want)
		}
	})

	t.Run("run context adds default plus grace when ctx has no deadline", func(t *testing.T) {
		before := time.Now()
		gotCtx, gotCancel := gitSlotRunContext(context.Background())
		defer gotCancel()
		dl, ok := gotCtx.Deadline()
		wantMin := before.Add(gitSlotDefaultTimeout + gitSlotGrace - time.Second)
		wantMax := time.Now().Add(gitSlotDefaultTimeout + gitSlotGrace + time.Second)
		if !ok || dl.Before(wantMin) || dl.After(wantMax) {
			t.Fatalf("no-deadline run context deadline = (%v, %v), want near +%s", dl, ok, gitSlotDefaultTimeout+gitSlotGrace)
		}
	})

	t.Run("boundedSlotTimeout preserves grace and stays positive", func(t *testing.T) {
		for _, c := range []struct {
			remaining time.Duration
			want      time.Duration
		}{
			{-5 * time.Second, time.Millisecond},
			{0, time.Millisecond},
			{time.Millisecond, time.Millisecond},
			{2 * time.Millisecond, time.Millisecond},
			{500 * time.Millisecond, 375 * time.Millisecond},
			{3 * time.Second, 2250 * time.Millisecond},
			{20 * time.Second, 15 * time.Second},
			{90 * time.Second, 85 * time.Second},
			{2 * time.Minute, 115 * time.Second},
			{3 * time.Minute, 175 * time.Second},
		} {
			got := boundedSlotTimeout(c.remaining)
			if got != c.want {
				t.Errorf("boundedSlotTimeout(%s) = %s, want %s", c.remaining, got, c.want)
			}
			if got <= 0 {
				t.Errorf("boundedSlotTimeout(%s) = %s, must be > 0", c.remaining, got)
			}
			if c.remaining >= 2*time.Millisecond && got >= c.remaining {
				t.Errorf("boundedSlotTimeout(%s) = %s, must stay below remaining", c.remaining, got)
			}
			if c.remaining >= 4*gitSlotGrace && c.remaining-got < gitSlotGrace {
				t.Errorf("boundedSlotTimeout(%s) = %s, grace %s < %s", c.remaining, got, c.remaining-got, gitSlotGrace)
			}
		}
	})
}
