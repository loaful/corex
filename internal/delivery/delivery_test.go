package delivery

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type bareFixture struct {
	t      *testing.T
	dir    string
	repo   string
	remote string
	baseB  string
}

func newBareFixture(t *testing.T) *bareFixture {
	t.Helper()
	dir := t.TempDir()
	remote := filepath.Join(dir, "up.git")
	repo := filepath.Join(dir, "work")

	mustGit(t, dir, "init", "-q", "--bare", remote)
	mustGit(t, dir, "init", "-q", "-b", "main", repo)
	mustGit(t, repo, "commit", "-q", "--allow-empty", "-m", "B")
	baseB := strings.TrimSpace(mustGit(t, repo, "rev-parse", "HEAD"))
	mustGit(t, repo, "push", "-q", remote, "main")

	return &bareFixture{
		t:      t,
		dir:    dir,
		repo:   repo,
		remote: remote,
		baseB:  baseB,
	}
}

func mustGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	full := append([]string{"-C", dir, "-c", "user.name=tester", "-c", "user.email=tester@example.com"}, args...)
	cmd := exec.Command("git", full...)
	cmd.Env = gitCleanEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s failed: %v\n%s", strings.Join(args, " "), err, string(out))
	}
	return string(out)
}

func remoteRefOrEmpty(t *testing.T, bareRepo, ref string) string {
	t.Helper()
	cmd := exec.Command("git", "--git-dir", bareRepo, "rev-parse", "-q", "--verify", ref)
	cmd.Env = gitCleanEnv()
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func (f *bareFixture) commit(msg string) string {
	f.t.Helper()
	mustGit(f.t, f.repo, "commit", "-q", "--allow-empty", "-m", msg)
	return strings.TrimSpace(mustGit(f.t, f.repo, "rev-parse", "HEAD"))
}

func (f *bareFixture) checkoutNew(branch, start string) {
	f.t.Helper()
	mustGit(f.t, f.repo, "checkout", "-q", "-b", branch, start)
}

func (f *bareFixture) detach(commit string) {
	f.t.Helper()
	mustGit(f.t, f.repo, "checkout", "-q", "--detach", commit)
}

func (f *bareFixture) mergeNoFF(commit, msg string) string {
	f.t.Helper()
	mustGit(f.t, f.repo, "merge", "-q", "--no-ff", commit, "-m", msg)
	return strings.TrimSpace(mustGit(f.t, f.repo, "rev-parse", "HEAD"))
}

func (f *bareFixture) commitTree(treeSource string, parents []string, msg string) string {
	f.t.Helper()
	args := []string{"commit-tree", treeSource + "^{tree}"}
	for _, p := range parents {
		args = append(args, "-p", p)
	}
	args = append(args, "-m", msg)
	return strings.TrimSpace(mustGit(f.t, f.repo, args...))
}

func fixedClock() func() time.Time {
	t0 := time.Date(2026, 12, 17, 8, 30, 0, 0, time.UTC)
	return func() time.Time { return t0 }
}

func assertNoPublishedToken(t *testing.T, res Result) {
	t.Helper()
	if res.Status == StatusPublished {
		return
	}
	b, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("marshal result: %v", err)
	}
	if strings.Contains(string(b), `"published"`) {
		t.Fatalf("non-published result %s contains quoted \"published\": %s", res.Status, string(b))
	}
}

func TestBuildPushArgsNeverUsesForce(t *testing.T) {
	oid := strings.Repeat("a", 40)
	args, err := buildPushArgs(PushRequest{
		Repo:        "/tmp/repo",
		Remote:      "/tmp/up.git",
		Commit:      oid,
		Ref:         "refs/heads/main",
		ExpectedOld: strings.Repeat("b", 40),
	})
	if err != nil {
		t.Fatalf("buildPushArgs: %v", err)
	}
	for _, arg := range args {
		if arg == "-f" || arg == "--force" || strings.HasPrefix(arg, "--force-with-lease") || strings.HasPrefix(arg, "+") {
			t.Fatalf("push args must never use force flags, got %v", args)
		}
	}
	wantRefspec := oid + ":refs/heads/main"
	if !slices.Contains(args, wantRefspec) {
		t.Fatalf("expected refspec %q in %v", wantRefspec, args)
	}
}

func TestLoadAllowanceRejectsUnknownFieldsAndTrailingData(t *testing.T) {
	dir := t.TempDir()

	unknownPath := filepath.Join(dir, "unknown.json")
	if err := os.WriteFile(unknownPath, []byte(`{"grant_sha256":"g0","revision":1,"mode":"propose","pre_existing":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadAllowance(unknownPath); err == nil {
		t.Fatalf("expected LoadAllowance to reject unknown field pre_existing")
	}

	trailingPath := filepath.Join(dir, "trailing.json")
	if err := os.WriteFile(trailingPath, []byte(`{"grant_sha256":"g0","revision":1,"mode":"none"}{"extra":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadAllowance(trailingPath); err == nil {
		t.Fatalf("expected LoadAllowance to reject trailing JSON data")
	}
}

func TestProposePushesExactReviewedCommitAndWritesReceipt(t *testing.T) {
	f := newBareFixture(t)
	f.checkoutNew("feat/s1", f.baseB)
	commitA := f.commit("A")
	_ = f.commit("A2") // newer tip on branch must NOT be pushed

	receiptsPath := filepath.Join(f.dir, "receipts.jsonl")
	pub := Publisher{Git: GitCLI{}, Now: fixedClock()}
	res := pub.Publish(context.Background(), Request{
		Repo:   f.repo,
		Remote: f.remote,
		Allowance: Allowance{
			GrantSHA256: "g0",
			Revision:    1,
			Mode:        ModePropose,
			RefPrefix:   "refs/heads/feat/",
			Base:        "refs/heads/main",
			OpenedBase:  f.baseB,
		},
		Reviewed:     commitA,
		TargetRef:    "refs/heads/feat/s1",
		OpID:         "op1",
		ReceiptsPath: receiptsPath,
	})
	if res.Status != StatusPublished || res.ExitCode() != 0 {
		t.Fatalf("got status=%s exit=%d reason=%q, want published", res.Status, res.ExitCode(), res.Reason)
	}
	if got := remoteRefOrEmpty(t, f.remote, "refs/heads/feat/s1"); got != commitA {
		t.Fatalf("remote ref = %q, want reviewed commit %q", got, commitA)
	}

	receipts, err := ReadReceipts(receiptsPath)
	if err != nil {
		t.Fatalf("ReadReceipts: %v", err)
	}
	if len(receipts) != 1 {
		t.Fatalf("receipts count = %d, want 1", len(receipts))
	}
	r := receipts[0]
	if r.OpID != "op1" || r.GrantSHA256 != "g0" || r.Revision != 1 || r.Ref != "refs/heads/feat/s1" || r.Old != "" || r.New != commitA || r.Time.IsZero() {
		t.Fatalf("unexpected receipt: %+v", r)
	}

	// Verify raw JSONL contains all 7 required keys including empty "old".
	raw, err := os.ReadFile(receiptsPath)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("unmarshal receipt line: %v", err)
	}
	for _, k := range []string{"op_id", "grant_sha256", "revision", "ref", "old", "new", "time"} {
		if _, ok := fields[k]; !ok {
			t.Fatalf("receipt JSON missing required field %q: %s", k, string(raw))
		}
	}
}

func TestIdempotentReplayAndConflict(t *testing.T) {
	f := newBareFixture(t)
	f.checkoutNew("feat/s1", f.baseB)
	commitA := f.commit("A")
	commitA2 := f.commit("A2")

	receiptsPath := filepath.Join(f.dir, "receipts.jsonl")
	allow := Allowance{
		GrantSHA256: "g0",
		Revision:    1,
		Mode:        ModePropose,
		RefPrefix:   "refs/heads/feat/",
		Base:        "refs/heads/main",
		OpenedBase:  f.baseB,
	}
	pub := Publisher{Git: GitCLI{}, Now: fixedClock()}

	// First publish.
	r1 := pub.Publish(context.Background(), Request{
		Repo: f.repo, Remote: f.remote, Allowance: allow,
		Reviewed: commitA, TargetRef: "refs/heads/feat/s1", OpID: "op1", ReceiptsPath: receiptsPath,
	})
	if r1.Status != StatusPublished {
		t.Fatalf("first publish: got %s (%s)", r1.Status, r1.Reason)
	}

	// Exact replay -> already_done, no extra receipt.
	r2 := pub.Publish(context.Background(), Request{
		Repo: f.repo, Remote: f.remote, Allowance: allow,
		Reviewed: commitA, TargetRef: "refs/heads/feat/s1", OpID: "op1", ReceiptsPath: receiptsPath,
	})
	if r2.Status != StatusAlreadyDone || r2.ExitCode() != 0 {
		t.Fatalf("replay: got status=%s exit=%d reason=%q, want already_done", r2.Status, r2.ExitCode(), r2.Reason)
	}
	assertNoPublishedToken(t, r2)

	// Same op_id, different commit -> conflict, exit 1, remote untouched.
	r3 := pub.Publish(context.Background(), Request{
		Repo: f.repo, Remote: f.remote, Allowance: allow,
		Reviewed: commitA2, TargetRef: "refs/heads/feat/s1", OpID: "op1", ReceiptsPath: receiptsPath,
	})
	if r3.Status != StatusConflict || r3.ExitCode() != 1 {
		t.Fatalf("conflict commit: got status=%s exit=%d reason=%q, want conflict", r3.Status, r3.ExitCode(), r3.Reason)
	}
	assertNoPublishedToken(t, r3)
	if got := remoteRefOrEmpty(t, f.remote, "refs/heads/feat/s1"); got != commitA {
		t.Fatalf("remote moved on conflict: got %q, want %q", got, commitA)
	}

	// Same op_id, different ref -> conflict.
	r4 := pub.Publish(context.Background(), Request{
		Repo: f.repo, Remote: f.remote, Allowance: allow,
		Reviewed: commitA, TargetRef: "refs/heads/feat/s2", OpID: "op1", ReceiptsPath: receiptsPath,
	})
	if r4.Status != StatusConflict || r4.ExitCode() != 1 {
		t.Fatalf("conflict ref: got status=%s, want conflict", r4.Status)
	}

	// Advance remote fast-forward with op2, then replay op1 -> still already_done because A is ancestor of A2.
	r5 := pub.Publish(context.Background(), Request{
		Repo: f.repo, Remote: f.remote, Allowance: allow,
		Reviewed: commitA2, TargetRef: "refs/heads/feat/s1", OpID: "op2", ReceiptsPath: receiptsPath,
	})
	if r5.Status != StatusPublished || r5.Old != commitA || r5.New != commitA2 {
		t.Fatalf("op2 fast-forward: got %+v", r5)
	}
	r6 := pub.Publish(context.Background(), Request{
		Repo: f.repo, Remote: f.remote, Allowance: allow,
		Reviewed: commitA, TargetRef: "refs/heads/feat/s1", OpID: "op1", ReceiptsPath: receiptsPath,
	})
	if r6.Status != StatusAlreadyDone {
		t.Fatalf("replay op1 after later fast-forward: got status=%s reason=%q, want already_done", r6.Status, r6.Reason)
	}

	receipts, err := ReadReceipts(receiptsPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(receipts) != 2 {
		t.Fatalf("receipts count = %d, want 2", len(receipts))
	}
}

func TestRefusalsBeforeAnyWrite(t *testing.T) {
	f := newBareFixture(t)
	f.checkoutNew("feat/s1", f.baseB)
	commitA := f.commit("A")

	receiptsPath := filepath.Join(f.dir, "never-created.jsonl")
	pub := Publisher{Git: GitCLI{}, Now: fixedClock()}

	cases := []struct {
		name      string
		allowance Allowance
		reviewed  string
		targetRef string
	}{
		{
			name: "propose refuses base",
			allowance: Allowance{
				GrantSHA256: "g0", Revision: 1, Mode: ModePropose,
				RefPrefix: "refs/heads/feat/", Base: "refs/heads/main", OpenedBase: f.baseB,
			},
			reviewed:  commitA,
			targetRef: "refs/heads/main",
		},
		{
			name: "propose refuses base even if ref_prefix overlaps base",
			allowance: Allowance{
				GrantSHA256: "g0", Revision: 1, Mode: ModePropose,
				RefPrefix: "refs/heads/", Base: "refs/heads/main", OpenedBase: f.baseB,
			},
			reviewed:  commitA,
			targetRef: "refs/heads/main",
		},
		{
			name: "propose refuses outside prefix",
			allowance: Allowance{
				GrantSHA256: "g0", Revision: 1, Mode: ModePropose,
				RefPrefix: "refs/heads/feat/", Base: "refs/heads/main", OpenedBase: f.baseB,
			},
			reviewed:  commitA,
			targetRef: "refs/heads/other/s1",
		},
		{
			name: "mode none refuses feature ref",
			allowance: Allowance{
				GrantSHA256: "g0", Revision: 1, Mode: ModeNone,
				RefPrefix: "refs/heads/feat/", Base: "refs/heads/main", OpenedBase: f.baseB,
			},
			reviewed:  commitA,
			targetRef: "refs/heads/feat/s1",
		},
		{
			name: "unknown mode refused",
			allowance: Allowance{
				GrantSHA256: "g0", Revision: 1, Mode: Mode("force"),
				RefPrefix: "refs/heads/feat/", Base: "refs/heads/main", OpenedBase: f.baseB,
			},
			reviewed:  commitA,
			targetRef: "refs/heads/feat/s1",
		},
		{
			name: "branch name instead of OID refused",
			allowance: Allowance{
				GrantSHA256: "g0", Revision: 1, Mode: ModePropose,
				RefPrefix: "refs/heads/feat/", Base: "refs/heads/main", OpenedBase: f.baseB,
			},
			reviewed:  "feat/s1",
			targetRef: "refs/heads/feat/s1",
		},
		{
			name: "path traversal ref refused",
			allowance: Allowance{
				GrantSHA256: "g0", Revision: 1, Mode: ModePropose,
				RefPrefix: "refs/heads/feat/", Base: "refs/heads/main", OpenedBase: f.baseB,
			},
			reviewed:  commitA,
			targetRef: "refs/heads/feat/../main",
		},
		{
			name: "land refuses non-merge single-parent commit on base",
			allowance: Allowance{
				GrantSHA256: "g0", Revision: 1, Mode: ModeLand,
				RefPrefix: "refs/heads/feat/", Base: "refs/heads/main", OpenedBase: f.baseB,
			},
			reviewed:  commitA,
			targetRef: "refs/heads/main",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := pub.Publish(context.Background(), Request{
				Repo: f.repo, Remote: f.remote, Allowance: tc.allowance,
				Reviewed: tc.reviewed, TargetRef: tc.targetRef, OpID: "op-" + tc.name, ReceiptsPath: receiptsPath,
			})
			if res.Status != StatusRefused || res.ExitCode() != 1 {
				t.Fatalf("got status=%s exit=%d reason=%q, want refused", res.Status, res.ExitCode(), res.Reason)
			}
			assertNoPublishedToken(t, res)
		})
	}

	if got := remoteRefOrEmpty(t, f.remote, "refs/heads/main"); got != f.baseB {
		t.Fatalf("remote main mutated: %q", got)
	}
	if got := remoteRefOrEmpty(t, f.remote, "refs/heads/feat/s1"); got != "" {
		t.Fatalf("remote feat/s1 unexpectedly created: %q", got)
	}
	if _, err := os.Stat(receiptsPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected no receipts file created on refusals, stat err=%v", err)
	}
	if _, err := os.Stat(receiptsPath + ".lock"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected no lock file created on refusals, stat err=%v", err)
	}
}

func TestLandMergeChecksOpenedBaseAndRejectsDivergedOrMovedAncestorBase(t *testing.T) {
	f := newBareFixture(t)
	f.checkoutNew("feat/s1", f.baseB)
	commitI := f.commit("I") // intermediate commit between B and A
	commitA := f.commit("A")

	// Valid merge LM: first parent = B, second parent = A.
	f.detach(f.baseB)
	mergeLM := f.mergeNoFF(commitA, "L")

	// Swapped merge: first parent = A, second parent = B (must be refused).
	swappedMerge := f.commitTree(commitA, []string{commitA, f.baseB}, "swapped")

	// Remote 2: diverged main at B2.
	upDiverged := filepath.Join(f.dir, "up-diverged.git")
	mustGit(t, f.dir, "init", "-q", "--bare", upDiverged)
	f.detach(f.baseB)
	commitB2 := f.commit("B2")
	mustGit(t, f.repo, "push", "-q", upDiverged, commitB2+":refs/heads/main")

	// Remote 3: main advanced to I (an ancestor of A and thus an ancestor of LM!).
	upAncestor := filepath.Join(f.dir, "up-ancestor.git")
	mustGit(t, f.dir, "init", "-q", "--bare", upAncestor)
	mustGit(t, f.repo, "push", "-q", upAncestor, commitI+":refs/heads/main")

	receiptsPath := filepath.Join(f.dir, "receipts.jsonl")
	allow := Allowance{
		GrantSHA256: "g0", Revision: 1, Mode: ModeLand,
		RefPrefix: "refs/heads/feat/", Base: "refs/heads/main", OpenedBase: f.baseB,
	}
	pub := Publisher{Git: GitCLI{}, Now: fixedClock()}

	// Swapped parents refused before write.
	rSwap := pub.Publish(context.Background(), Request{
		Repo: f.repo, Remote: f.remote, Allowance: allow,
		Reviewed: swappedMerge, TargetRef: "refs/heads/main", OpID: "op-swap", ReceiptsPath: receiptsPath,
	})
	if rSwap.Status != StatusRefused || remoteRefOrEmpty(t, f.remote, "refs/heads/main") != f.baseB {
		t.Fatalf("swapped parent merge should be refused: %+v", rSwap)
	}

	// Unmoved base lands cleanly.
	rOK := pub.Publish(context.Background(), Request{
		Repo: f.repo, Remote: f.remote, Allowance: allow,
		Reviewed: mergeLM, TargetRef: "refs/heads/main", OpID: "op-land", ReceiptsPath: receiptsPath,
	})
	if rOK.Status != StatusPublished || rOK.Old != f.baseB || rOK.New != mergeLM {
		t.Fatalf("land on unmoved base failed: %+v", rOK)
	}
	if got := remoteRefOrEmpty(t, f.remote, "refs/heads/main"); got != mergeLM {
		t.Fatalf("remote main = %q, want %q", got, mergeLM)
	}

	// Diverged base refused.
	rDiv := pub.Publish(context.Background(), Request{
		Repo: f.repo, Remote: upDiverged, Allowance: allow,
		Reviewed: mergeLM, TargetRef: "refs/heads/main", OpID: "op-div", ReceiptsPath: receiptsPath,
	})
	if rDiv.Status != StatusRefused || rDiv.ExitCode() != 1 {
		t.Fatalf("diverged base: got %+v, want refused", rDiv)
	}
	assertNoPublishedToken(t, rDiv)
	if got := remoteRefOrEmpty(t, upDiverged, "refs/heads/main"); got != commitB2 {
		t.Fatalf("diverged remote mutated: %q", got)
	}

	// Base moved to intermediate ancestor I (which plain git push would fast-forward!) must STILL be refused.
	rAnc := pub.Publish(context.Background(), Request{
		Repo: f.repo, Remote: upAncestor, Allowance: allow,
		Reviewed: mergeLM, TargetRef: "refs/heads/main", OpID: "op-anc", ReceiptsPath: receiptsPath,
	})
	if rAnc.Status != StatusRefused || rAnc.ExitCode() != 1 {
		t.Fatalf("moved ancestor base: got %+v, want refused", rAnc)
	}
	assertNoPublishedToken(t, rAnc)
	if got := remoteRefOrEmpty(t, upAncestor, "refs/heads/main"); got != commitI {
		t.Fatalf("ancestor remote mutated: %q, want %q", got, commitI)
	}

	// Land allowance also permits proposing to ref_prefix.
	rFeat := pub.Publish(context.Background(), Request{
		Repo: f.repo, Remote: f.remote, Allowance: allow,
		Reviewed: commitA, TargetRef: "refs/heads/feat/s1", OpID: "op-feat", ReceiptsPath: receiptsPath,
	})
	if rFeat.Status != StatusPublished {
		t.Fatalf("land allowance should cover ref_prefix too: %+v", rFeat)
	}
}

func TestNonFastForwardProposeRefusedBeforeWrite(t *testing.T) {
	f := newBareFixture(t)
	f.checkoutNew("feat/s1", f.baseB)
	commitA := f.commit("A")
	mustGit(t, f.repo, "push", "-q", f.remote, commitA+":refs/heads/feat/s1")

	f.detach(f.baseB)
	commitDiverged := f.commit("D")

	receiptsPath := filepath.Join(f.dir, "receipts.jsonl")
	pub := Publisher{Git: GitCLI{}, Now: fixedClock()}
	res := pub.Publish(context.Background(), Request{
		Repo:   f.repo,
		Remote: f.remote,
		Allowance: Allowance{
			GrantSHA256: "g0", Revision: 1, Mode: ModePropose,
			RefPrefix: "refs/heads/feat/", Base: "refs/heads/main", OpenedBase: f.baseB,
		},
		Reviewed:     commitDiverged,
		TargetRef:    "refs/heads/feat/s1",
		OpID:         "op-nff",
		ReceiptsPath: receiptsPath,
	})
	if res.Status != StatusRefused || res.ExitCode() != 1 {
		t.Fatalf("non-FF propose: got %+v, want refused", res)
	}
	if got := remoteRefOrEmpty(t, f.remote, "refs/heads/feat/s1"); got != commitA {
		t.Fatalf("remote overwritten on non-FF: got %q, want %q", got, commitA)
	}
}

func TestPreexistingSideParentAndGrandparentRefused(t *testing.T) {
	f := newBareFixture(t)
	f.checkoutNew("feat/s1", f.baseB)
	commitA := f.commit("A")

	f.detach(f.baseB)
	commitF := f.commit("F-unpublished")
	commitF2 := f.commit("F2-child")

	// Direct side parent with tree of A (codex-01 R3 DAG).
	smuggledDirect := f.commitTree(commitA, []string{commitA, commitF}, "T-direct")
	// Indirect grandparent F via side parent F2.
	smuggledDeep := f.commitTree(commitA, []string{commitA, commitF2}, "T-deep")

	receiptsPath := filepath.Join(f.dir, "receipts.jsonl")
	allow := Allowance{
		GrantSHA256: "g0", Revision: 1, Mode: ModePropose,
		RefPrefix: "refs/heads/feat/", Base: "refs/heads/main", OpenedBase: f.baseB,
		Preexisting: []string{commitF},
	}
	pub := Publisher{Git: GitCLI{}, Now: fixedClock()}

	for _, tc := range []struct {
		name   string
		commit string
		ref    string
	}{
		{"direct side parent", smuggledDirect, "refs/heads/feat/s2"},
		{"grandparent via side parent", smuggledDeep, "refs/heads/feat/s3"},
		{"direct preexisting commit", commitF, "refs/heads/feat/s4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := pub.Publish(context.Background(), Request{
				Repo: f.repo, Remote: f.remote, Allowance: allow,
				Reviewed: tc.commit, TargetRef: tc.ref, OpID: "op-" + tc.name, ReceiptsPath: receiptsPath,
			})
			if res.Status != StatusRefused || res.ExitCode() != 1 {
				t.Fatalf("got %+v, want refused", res)
			}
			assertNoPublishedToken(t, res)
			if got := remoteRefOrEmpty(t, f.remote, tc.ref); got != "" {
				t.Fatalf("remote ref %s written despite preexisting commit: %q", tc.ref, got)
			}
		})
	}
}

func TestStackedParentCoveredByEarlierReceiptOfSameGrant(t *testing.T) {
	f := newBareFixture(t)
	f.checkoutNew("feat/s1", f.baseB)
	commitS1 := f.commit("S1")
	commitS2 := f.commit("S2-on-S1")

	f.detach(f.baseB)
	commitForeign := f.commit("Foreign")
	smuggledS2 := f.commitTree(commitS2, []string{commitS2, commitForeign}, "S2-plus-foreign")

	receiptsPath := filepath.Join(f.dir, "receipts.jsonl")
	pub := Publisher{Git: GitCLI{}, Now: fixedClock()}

	// Publish S1 under grant g0.
	rS1 := pub.Publish(context.Background(), Request{
		Repo: f.repo, Remote: f.remote,
		Allowance: Allowance{
			GrantSHA256: "g0", Revision: 1, Mode: ModePropose,
			RefPrefix: "refs/heads/feat/", Base: "refs/heads/main", OpenedBase: f.baseB,
		},
		Reviewed: commitS1, TargetRef: "refs/heads/feat/s1", OpID: "op-s1", ReceiptsPath: receiptsPath,
	})
	if rS1.Status != StatusPublished {
		t.Fatalf("publish S1: %+v", rS1)
	}

	// Negative control: under a DIFFERENT grant g1 where S1 is listed in preexisting,
	// S2 stacked on S1 MUST be refused (receipt from g0 does not cover g1).
	rWrongGrant := pub.Publish(context.Background(), Request{
		Repo: f.repo, Remote: f.remote,
		Allowance: Allowance{
			GrantSHA256: "g1", Revision: 1, Mode: ModePropose,
			RefPrefix: "refs/heads/feat/", Base: "refs/heads/main", OpenedBase: f.baseB,
			Preexisting: []string{commitS1},
		},
		Reviewed: commitS2, TargetRef: "refs/heads/feat/s2", OpID: "op-s2-wrong-grant", ReceiptsPath: receiptsPath,
	})
	if rWrongGrant.Status != StatusRefused {
		t.Fatalf("different grant must not inherit S1 receipt coverage: %+v", rWrongGrant)
	}

	// Positive case: under the SAME grant g0, even if S1 is in preexisting,
	// S2's stacked parent S1 is covered by op-s1's earlier receipt of g0.
	rS2 := pub.Publish(context.Background(), Request{
		Repo: f.repo, Remote: f.remote,
		Allowance: Allowance{
			GrantSHA256: "g0", Revision: 1, Mode: ModePropose,
			RefPrefix: "refs/heads/feat/", Base: "refs/heads/main", OpenedBase: f.baseB,
			Preexisting: []string{commitS1, commitForeign},
		},
		Reviewed: commitS2, TargetRef: "refs/heads/feat/s2", OpID: "op-s2", ReceiptsPath: receiptsPath,
	})
	if rS2.Status != StatusPublished {
		t.Fatalf("stacked S2 covered by earlier receipt of same grant failed: %+v", rS2)
	}
	if got := remoteRefOrEmpty(t, f.remote, "refs/heads/feat/s2"); got != commitS2 {
		t.Fatalf("remote feat/s2 = %q, want %q", got, commitS2)
	}

	// Even with S1 covered by g0's receipt, smuggling an uncovered foreign side parent F
	// on top of S2 MUST still be refused.
	rSmuggled := pub.Publish(context.Background(), Request{
		Repo: f.repo, Remote: f.remote,
		Allowance: Allowance{
			GrantSHA256: "g0", Revision: 1, Mode: ModePropose,
			RefPrefix: "refs/heads/feat/", Base: "refs/heads/main", OpenedBase: f.baseB,
			Preexisting: []string{commitS1, commitForeign},
		},
		Reviewed: smuggledS2, TargetRef: "refs/heads/feat/s3", OpID: "op-s3-smuggled", ReceiptsPath: receiptsPath,
	})
	if rSmuggled.Status != StatusRefused {
		t.Fatalf("smuggled foreign commit on top of covered stack must be refused: %+v", rSmuggled)
	}
}

func TestUnreachableRemoteFailsWithoutReceipt(t *testing.T) {
	f := newBareFixture(t)
	f.checkoutNew("feat/s1", f.baseB)
	commitA := f.commit("A")

	receiptsPath := filepath.Join(f.dir, "receipts.jsonl")
	pub := Publisher{Git: GitCLI{}, Now: fixedClock()}
	res := pub.Publish(context.Background(), Request{
		Repo:   f.repo,
		Remote: filepath.Join(f.dir, "missing.git"),
		Allowance: Allowance{
			GrantSHA256: "g0", Revision: 1, Mode: ModePropose,
			RefPrefix: "refs/heads/feat/", Base: "refs/heads/main", OpenedBase: f.baseB,
		},
		Reviewed:     commitA,
		TargetRef:    "refs/heads/feat/s1",
		OpID:         "op1",
		ReceiptsPath: receiptsPath,
	})
	if res.Status != StatusFailed || res.ExitCode() != 1 {
		t.Fatalf("unreachable remote: got %+v, want failed", res)
	}
	assertNoPublishedToken(t, res)
	if _, err := os.Stat(receiptsPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("receipts file should not exist after unreachable remote, err=%v", err)
	}
}

func TestPostReceiveRollbackCaughtAsFailed(t *testing.T) {
	f := newBareFixture(t)
	f.checkoutNew("feat/s1", f.baseB)
	commitA := f.commit("A")

	// Install a post-receive hook that rolls back refs/heads/feat/s1 while
	// git push still exits 0 (codex-01 R1 counterexample).
	hookPath := filepath.Join(f.remote, "hooks", "post-receive")
	hookScript := "#!/bin/sh\ngit update-ref -d refs/heads/feat/s1\nexit 1\n"
	if err := os.WriteFile(hookPath, []byte(hookScript), 0o755); err != nil {
		t.Fatal(err)
	}

	receiptsPath := filepath.Join(f.dir, "receipts.jsonl")
	pub := Publisher{Git: GitCLI{}, Now: fixedClock()}
	res := pub.Publish(context.Background(), Request{
		Repo:   f.repo,
		Remote: f.remote,
		Allowance: Allowance{
			GrantSHA256: "g0", Revision: 1, Mode: ModePropose,
			RefPrefix: "refs/heads/feat/", Base: "refs/heads/main", OpenedBase: f.baseB,
		},
		Reviewed:     commitA,
		TargetRef:    "refs/heads/feat/s1",
		OpID:         "op-hook",
		ReceiptsPath: receiptsPath,
	})
	if res.Status != StatusFailed || res.ExitCode() != 1 {
		t.Fatalf("post-receive rollback must fail closed, got %+v", res)
	}
	assertNoPublishedToken(t, res)
	receipts, err := ReadReceipts(receiptsPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(receipts) != 0 {
		t.Fatalf("no receipt may be recorded when post-receive rolled back, got %+v", receipts)
	}
}

func TestCorruptReceiptsFailClosedBeforePush(t *testing.T) {
	f := newBareFixture(t)
	f.checkoutNew("feat/s1", f.baseB)
	commitA := f.commit("A")

	receiptsPath := filepath.Join(f.dir, "receipts.jsonl")
	if err := os.WriteFile(receiptsPath, []byte("{not valid json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pub := Publisher{Git: GitCLI{}, Now: fixedClock()}
	res := pub.Publish(context.Background(), Request{
		Repo:   f.repo,
		Remote: f.remote,
		Allowance: Allowance{
			GrantSHA256: "g0", Revision: 1, Mode: ModePropose,
			RefPrefix: "refs/heads/feat/", Base: "refs/heads/main", OpenedBase: f.baseB,
		},
		Reviewed:     commitA,
		TargetRef:    "refs/heads/feat/s1",
		OpID:         "op1",
		ReceiptsPath: receiptsPath,
	})
	if res.Status != StatusFailed || res.ExitCode() != 1 {
		t.Fatalf("corrupt receipts should fail closed: %+v", res)
	}
	if got := remoteRefOrEmpty(t, f.remote, "refs/heads/feat/s1"); got != "" {
		t.Fatalf("must not push when receipts file is corrupt, remote=%q", got)
	}
}

func TestProposeWithUnfetchedRemoteBaseStillChecksPreexisting(t *testing.T) {
	f := newBareFixture(t)
	f.checkoutNew("feat/s1", f.baseB)
	commitA := f.commit("A")

	f.detach(f.baseB)
	commitF := f.commit("F-preexisting")
	smuggled := f.commitTree(commitA, []string{commitA, commitF}, "T")

	// Advance remote main from a completely separate clone so local f.repo does
	// NOT have remote main's new commit object in its object store.
	otherClone := filepath.Join(f.dir, "other-clone")
	mustGit(t, f.dir, "clone", "-q", "-b", "main", f.remote, otherClone)
	mustGit(t, otherClone, "commit", "-q", "--allow-empty", "-m", "unfetched-main-tip")
	mustGit(t, otherClone, "push", "-q", "origin", "main")

	receiptsPath := filepath.Join(f.dir, "receipts.jsonl")
	allow := Allowance{
		GrantSHA256: "g0", Revision: 1, Mode: ModePropose,
		RefPrefix: "refs/heads/feat/", Base: "refs/heads/main", OpenedBase: f.baseB,
		Preexisting: []string{commitF},
	}
	pub := Publisher{Git: GitCLI{}, Now: fixedClock()}

	// Smuggled preexisting commit must still be refused (not fail with bad revision).
	rBad := pub.Publish(context.Background(), Request{
		Repo: f.repo, Remote: f.remote, Allowance: allow,
		Reviewed: smuggled, TargetRef: "refs/heads/feat/s2", OpID: "op-bad", ReceiptsPath: receiptsPath,
	})
	if rBad.Status != StatusRefused {
		t.Fatalf("smuggled commit with unfetched remote base: got %+v, want refused", rBad)
	}

	// Clean commit must still publish cleanly even though remote main is unfetched locally.
	rOK := pub.Publish(context.Background(), Request{
		Repo: f.repo, Remote: f.remote, Allowance: allow,
		Reviewed: commitA, TargetRef: "refs/heads/feat/s1", OpID: "op-ok", ReceiptsPath: receiptsPath,
	})
	if rOK.Status != StatusPublished {
		t.Fatalf("clean propose with unfetched remote base: got %+v, want published", rOK)
	}
}

// fakeGit lets unit tests deterministically stage lost replies, unobservable
// post-push states, and remote values that are neither old nor new.
type fakeGit struct {
	mu           sync.Mutex
	parents      map[string][]string
	ancestors    map[[2]string]bool
	outgoing     []string
	remoteCalls  int
	remoteSeq    []fakeRemoteResp
	pushFn       func(req PushRequest) error
	pushCalls    int
	lastPush     PushRequest
}

type fakeRemoteResp struct {
	refs map[string]string
	err  error
}

func (fg *fakeGit) CommitParents(_ context.Context, _, oid string) ([]string, bool, error) {
	fg.mu.Lock()
	defer fg.mu.Unlock()
	p, ok := fg.parents[oid]
	return p, ok, nil
}

func (fg *fakeGit) IsAncestor(_ context.Context, _, ancestor, descendant string) (bool, error) {
	fg.mu.Lock()
	defer fg.mu.Unlock()
	return fg.ancestors[[2]string{ancestor, descendant}], nil
}

func (fg *fakeGit) OutgoingCommits(_ context.Context, _, _ string, _ []string) ([]string, error) {
	fg.mu.Lock()
	defer fg.mu.Unlock()
	return fg.outgoing, nil
}

func (fg *fakeGit) RemoteRefs(_ context.Context, _, _ string, _ ...string) (map[string]string, error) {
	fg.mu.Lock()
	defer fg.mu.Unlock()
	idx := fg.remoteCalls
	fg.remoteCalls++
	if idx >= len(fg.remoteSeq) {
		idx = len(fg.remoteSeq) - 1
	}
	resp := fg.remoteSeq[idx]
	if resp.err != nil {
		return nil, resp.err
	}
	cp := make(map[string]string, len(resp.refs))
	for k, v := range resp.refs {
		cp[k] = v
	}
	return cp, nil
}

func (fg *fakeGit) Push(_ context.Context, req PushRequest) error {
	fg.mu.Lock()
	fg.pushCalls++
	fg.lastPush = req
	fn := fg.pushFn
	fg.mu.Unlock()
	if fn != nil {
		return fn(req)
	}
	return nil
}

func TestUnitHeldWhenOutcomeNeitherOldNorNew(t *testing.T) {
	baseB := strings.Repeat("1", 40)
	oldA := strings.Repeat("2", 40)
	newA2 := strings.Repeat("3", 40)
	otherX := strings.Repeat("4", 40)

	for _, pushErr := range []error{nil, errors.New("connection reset")} {
		name := "push_ok_unexpected_ref"
		if pushErr != nil {
			name = "push_err_unexpected_ref"
		}
		t.Run(name, func(t *testing.T) {
			fg := &fakeGit{
				parents: map[string][]string{newA2: {oldA}},
				ancestors: map[[2]string]bool{
					{oldA, newA2}: true,
				},
				remoteSeq: []fakeRemoteResp{
					{refs: map[string]string{"refs/heads/main": baseB, "refs/heads/feat/s1": oldA}},
					{refs: map[string]string{"refs/heads/feat/s1": otherX}},
				},
				pushFn: func(PushRequest) error { return pushErr },
			}
			receiptsPath := filepath.Join(t.TempDir(), "receipts.jsonl")
			pub := Publisher{Git: fg, Now: fixedClock()}
			res := pub.Publish(context.Background(), Request{
				Repo: "/fake/repo", Remote: "/fake/up.git",
				Allowance: Allowance{
					GrantSHA256: "g0", Revision: 1, Mode: ModePropose,
					RefPrefix: "refs/heads/feat/", Base: "refs/heads/main", OpenedBase: baseB,
				},
				Reviewed: newA2, TargetRef: "refs/heads/feat/s1", OpID: "op-held", ReceiptsPath: receiptsPath,
			})
			if res.Status != StatusHeld || res.ExitCode() != 1 {
				t.Fatalf("got status=%s exit=%d reason=%q, want held", res.Status, res.ExitCode(), res.Reason)
			}
			assertNoPublishedToken(t, res)
			if fg.pushCalls != 1 {
				t.Fatalf("pushCalls = %d, want 1 (must never retry blindly)", fg.pushCalls)
			}
			receipts, err := ReadReceipts(receiptsPath)
			if err != nil {
				t.Fatal(err)
			}
			if len(receipts) != 0 {
				t.Fatalf("held outcome must not append a receipt, got %+v", receipts)
			}
		})
	}
}

func TestUnitHeldWhenPostPushObservationFails(t *testing.T) {
	baseB := strings.Repeat("1", 40)
	commitA := strings.Repeat("2", 40)

	fg := &fakeGit{
		parents: map[string][]string{commitA: {baseB}},
		remoteSeq: []fakeRemoteResp{
			{refs: map[string]string{"refs/heads/main": baseB}},
			{err: errors.New("network dropped after push")},
		},
		pushFn: func(PushRequest) error { return errors.New("EOF reading status") },
	}
	receiptsPath := filepath.Join(t.TempDir(), "receipts.jsonl")
	pub := Publisher{Git: fg, Now: fixedClock()}
	res := pub.Publish(context.Background(), Request{
		Repo: "/fake/repo", Remote: "/fake/up.git",
		Allowance: Allowance{
			GrantSHA256: "g0", Revision: 1, Mode: ModePropose,
			RefPrefix: "refs/heads/feat/", Base: "refs/heads/main", OpenedBase: baseB,
		},
		Reviewed: commitA, TargetRef: "refs/heads/feat/s1", OpID: "op-unobs", ReceiptsPath: receiptsPath,
	})
	if res.Status != StatusHeld || res.ExitCode() != 1 {
		t.Fatalf("unobservable post-push outcome: got %+v, want held", res)
	}
	assertNoPublishedToken(t, res)
	receipts, err := ReadReceipts(receiptsPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(receipts) != 0 {
		t.Fatalf("unobservable outcome must not record receipt, got %+v", receipts)
	}
}

func TestUnitLostReplyReconciledFromRemote(t *testing.T) {
	baseB := strings.Repeat("1", 40)
	commitA := strings.Repeat("2", 40)
	mergeLM := strings.Repeat("3", 40)

	fg := &fakeGit{
		parents: map[string][]string{mergeLM: {baseB, commitA}},
		remoteSeq: []fakeRemoteResp{
			{refs: map[string]string{"refs/heads/main": baseB}},
			{refs: map[string]string{"refs/heads/main": mergeLM}},
		},
		pushFn: func(req PushRequest) error {
			if req.ExpectedOld != baseB {
				t.Errorf("ExpectedOld = %q, want %q", req.ExpectedOld, baseB)
			}
			return errors.New("connection reset after server updated ref")
		},
	}
	receiptsPath := filepath.Join(t.TempDir(), "receipts.jsonl")
	pub := Publisher{Git: fg, Now: fixedClock()}
	res := pub.Publish(context.Background(), Request{
		Repo: "/fake/repo", Remote: "/fake/up.git",
		Allowance: Allowance{
			GrantSHA256: "g0", Revision: 1, Mode: ModeLand,
			RefPrefix: "refs/heads/feat/", Base: "refs/heads/main", OpenedBase: baseB,
		},
		Reviewed: mergeLM, TargetRef: "refs/heads/main", OpID: "op-lost-reply", ReceiptsPath: receiptsPath,
	})
	if res.Status != StatusPublished || res.ExitCode() != 0 {
		t.Fatalf("lost reply should reconcile to published, got %+v", res)
	}
	if res.Old != baseB || res.New != mergeLM {
		t.Fatalf("unexpected old/new: %+v", res)
	}
	receipts, err := ReadReceipts(receiptsPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(receipts) != 1 || receipts[0].OpID != "op-lost-reply" || receipts[0].Old != baseB || receipts[0].New != mergeLM {
		t.Fatalf("expected reconciled receipt, got %+v", receipts)
	}
}

func TestUnitPushErrorWithUnchangedRemoteIsFailed(t *testing.T) {
	baseB := strings.Repeat("1", 40)
	commitA := strings.Repeat("2", 40)

	fg := &fakeGit{
		parents: map[string][]string{commitA: {baseB}},
		remoteSeq: []fakeRemoteResp{
			{refs: map[string]string{"refs/heads/main": baseB}},
			{refs: map[string]string{"refs/heads/main": baseB}},
		},
		pushFn: func(PushRequest) error { return errors.New("transport rejected before update") },
	}
	receiptsPath := filepath.Join(t.TempDir(), "receipts.jsonl")
	pub := Publisher{Git: fg, Now: fixedClock()}
	res := pub.Publish(context.Background(), Request{
		Repo: "/fake/repo", Remote: "/fake/up.git",
		Allowance: Allowance{
			GrantSHA256: "g0", Revision: 1, Mode: ModePropose,
			RefPrefix: "refs/heads/feat/", Base: "refs/heads/main", OpenedBase: baseB,
		},
		Reviewed: commitA, TargetRef: "refs/heads/feat/s1", OpID: "op-fail", ReceiptsPath: receiptsPath,
	})
	if res.Status != StatusFailed || res.ExitCode() != 1 {
		t.Fatalf("push error with unchanged remote: got %+v, want failed", res)
	}
	assertNoPublishedToken(t, res)
}

func TestUnitExistingReceiptContradictedByRemoteIsHeld(t *testing.T) {
	baseB := strings.Repeat("1", 40)
	commitA := strings.Repeat("2", 40)
	rewoundZ := strings.Repeat("9", 40)

	receiptsPath := filepath.Join(t.TempDir(), "receipts.jsonl")
	rec := Receipt{
		OpID: "op1", GrantSHA256: "g0", Revision: 1,
		Ref: "refs/heads/feat/s1", Old: "", New: commitA, Time: fixedClock()(),
	}
	if err := appendReceipt(receiptsPath, nil, rec); err != nil {
		t.Fatal(err)
	}

	allow := Allowance{
		GrantSHA256: "g0", Revision: 1, Mode: ModePropose,
		RefPrefix: "refs/heads/feat/", Base: "refs/heads/main", OpenedBase: baseB,
	}

	for _, tc := range []struct {
		name string
		resp fakeRemoteResp
	}{
		{"remote missing ref", fakeRemoteResp{refs: map[string]string{}}},
		{"remote rewound to unrelated commit", fakeRemoteResp{refs: map[string]string{"refs/heads/feat/s1": rewoundZ}}},
		{"remote unreachable during confirm", fakeRemoteResp{err: errors.New("offline")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fg := &fakeGit{
				parents:   map[string][]string{commitA: {baseB}},
				remoteSeq: []fakeRemoteResp{tc.resp},
			}
			pub := Publisher{Git: fg, Now: fixedClock()}
			res := pub.Publish(context.Background(), Request{
				Repo: "/fake/repo", Remote: "/fake/up.git", Allowance: allow,
				Reviewed: commitA, TargetRef: "refs/heads/feat/s1", OpID: "op1", ReceiptsPath: receiptsPath,
			})
			if res.Status != StatusHeld || res.ExitCode() != 1 {
				t.Fatalf("got %+v, want held", res)
			}
			if fg.pushCalls != 0 {
				t.Fatalf("must never re-push when receipt contradicts remote, pushCalls=%d", fg.pushCalls)
			}
		})
	}
}

func TestConcurrentPublishSameOpIDSerializes(t *testing.T) {
	f := newBareFixture(t)
	f.checkoutNew("feat/s1", f.baseB)
	commitA := f.commit("A")

	receiptsPath := filepath.Join(f.dir, "receipts.jsonl")
	req := Request{
		Repo:   f.repo,
		Remote: f.remote,
		Allowance: Allowance{
			GrantSHA256: "g0", Revision: 1, Mode: ModePropose,
			RefPrefix: "refs/heads/feat/", Base: "refs/heads/main", OpenedBase: f.baseB,
		},
		Reviewed:     commitA,
		TargetRef:    "refs/heads/feat/s1",
		OpID:         "op-race",
		ReceiptsPath: receiptsPath,
	}
	pub := Publisher{Git: GitCLI{}, Now: fixedClock()}

	const workers = 4
	results := make([]Result, workers)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			results[idx] = pub.Publish(context.Background(), req)
		}(i)
	}
	close(start)
	wg.Wait()

	publishedCount := 0
	alreadyCount := 0
	for _, r := range results {
		switch r.Status {
		case StatusPublished:
			publishedCount++
		case StatusAlreadyDone:
			alreadyCount++
		default:
			t.Fatalf("unexpected concurrent status: %+v", r)
		}
	}
	if publishedCount != 1 || alreadyCount != workers-1 {
		t.Fatalf("got published=%d already_done=%d, want 1 and %d", publishedCount, alreadyCount, workers-1)
	}
	receipts, err := ReadReceipts(receiptsPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(receipts) != 1 {
		t.Fatalf("receipts count = %d, want 1", len(receipts))
	}
}
