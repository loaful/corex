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
	cmd := exec.Command("git", "--no-replace-objects", "--git-dir", bareRepo, "rev-parse", "-q", "--verify", ref)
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

// hookGit wraps a real GitCLI so integration tests can deterministically inject
// actions between preflight observation, Push, and post-push observation.
type hookGit struct {
	GitCLI
	beforePush func(req PushRequest)
	afterPush  func(req PushRequest)
}

func (h hookGit) Push(ctx context.Context, req PushRequest) error {
	if h.beforePush != nil {
		h.beforePush(req)
	}
	err := h.GitCLI.Push(ctx, req)
	if h.afterPush != nil {
		h.afterPush(req)
	}
	return err
}

func TestBuildUpdateRefArgsNeverUsesForce(t *testing.T) {
	args, err := buildUpdateRefArgs("/tmp/up.git")
	if err != nil {
		t.Fatalf("buildUpdateRefArgs: %v", err)
	}
	for _, arg := range args {
		if arg == "-f" || arg == "--force" || strings.HasPrefix(arg, "--force-with-lease") || strings.HasPrefix(arg, "+") {
			t.Fatalf("update-ref args must never use force flags, got %v", args)
		}
	}
	if !slices.Contains(args, "--no-replace-objects") {
		t.Fatalf("expected --no-replace-objects in %v", args)
	}
	if !slices.Contains(args, "update-ref") || !slices.Contains(args, "--stdin") {
		t.Fatalf("expected update-ref --stdin in %v", args)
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
	if r.OpID != "op1" || r.GrantSHA256 != "g0" || r.Revision != 1 || r.Ref != "refs/heads/feat/s1" || r.Old != "" || r.New != commitA || r.Time.IsZero() || r.Remote == "" {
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
	// Clean completion removes the transient attempts sidecar.
	if fileExists(attemptsFilePath(receiptsPath)) {
		t.Fatalf("attempts file should be removed after clean completion")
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

	r1 := pub.Publish(context.Background(), Request{
		Repo: f.repo, Remote: f.remote, Allowance: allow,
		Reviewed: commitA, TargetRef: "refs/heads/feat/s1", OpID: "op1", ReceiptsPath: receiptsPath,
	})
	if r1.Status != StatusPublished {
		t.Fatalf("first publish: got %s (%s)", r1.Status, r1.Reason)
	}

	r2 := pub.Publish(context.Background(), Request{
		Repo: f.repo, Remote: f.remote, Allowance: allow,
		Reviewed: commitA, TargetRef: "refs/heads/feat/s1", OpID: "op1", ReceiptsPath: receiptsPath,
	})
	if r2.Status != StatusAlreadyDone || r2.ExitCode() != 0 {
		t.Fatalf("replay: got status=%s exit=%d reason=%q, want already_done", r2.Status, r2.ExitCode(), r2.Reason)
	}
	assertNoPublishedToken(t, r2)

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

	r4 := pub.Publish(context.Background(), Request{
		Repo: f.repo, Remote: f.remote, Allowance: allow,
		Reviewed: commitA, TargetRef: "refs/heads/feat/s2", OpID: "op1", ReceiptsPath: receiptsPath,
	})
	if r4.Status != StatusConflict || r4.ExitCode() != 1 {
		t.Fatalf("conflict ref: got status=%s, want conflict", r4.Status)
	}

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
	if _, err := os.Stat(attemptsFilePath(receiptsPath)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected no attempts file created on refusals, stat err=%v", err)
	}
}

func TestLandMergeChecksOpenedBaseAndRejectsDivergedOrMovedAncestorBase(t *testing.T) {
	f := newBareFixture(t)
	f.checkoutNew("feat/s1", f.baseB)
	commitI := f.commit("I")
	commitA := f.commit("A")

	f.detach(f.baseB)
	mergeLM := f.mergeNoFF(commitA, "L")
	swappedMerge := f.commitTree(commitA, []string{commitA, f.baseB}, "swapped")

	upDiverged := filepath.Join(f.dir, "up-diverged.git")
	mustGit(t, f.dir, "init", "-q", "--bare", upDiverged)
	f.detach(f.baseB)
	commitB2 := f.commit("B2")
	mustGit(t, f.repo, "push", "-q", upDiverged, commitB2+":refs/heads/main")

	upAncestor := filepath.Join(f.dir, "up-ancestor.git")
	mustGit(t, f.dir, "init", "-q", "--bare", upAncestor)
	mustGit(t, f.repo, "push", "-q", upAncestor, commitI+":refs/heads/main")

	receiptsPath := filepath.Join(f.dir, "receipts.jsonl")
	allow := Allowance{
		GrantSHA256: "g0", Revision: 1, Mode: ModeLand,
		RefPrefix: "refs/heads/feat/", Base: "refs/heads/main", OpenedBase: f.baseB,
	}
	pub := Publisher{Git: GitCLI{}, Now: fixedClock()}

	rSwap := pub.Publish(context.Background(), Request{
		Repo: f.repo, Remote: f.remote, Allowance: allow,
		Reviewed: swappedMerge, TargetRef: "refs/heads/main", OpID: "op-swap", ReceiptsPath: receiptsPath,
	})
	if rSwap.Status != StatusRefused || remoteRefOrEmpty(t, f.remote, "refs/heads/main") != f.baseB {
		t.Fatalf("swapped parent merge should be refused: %+v", rSwap)
	}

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

	rFeat := pub.Publish(context.Background(), Request{
		Repo: f.repo, Remote: f.remote, Allowance: allow,
		Reviewed: commitA, TargetRef: "refs/heads/feat/s1", OpID: "op-feat", ReceiptsPath: receiptsPath,
	})
	if rFeat.Status != StatusPublished {
		t.Fatalf("land allowance should cover ref_prefix too: %+v", rFeat)
	}
}

// Regression for S1: moving remote main from B to ancestor I AFTER preflight
// must still be rejected atomically at receive-pack CAS without installing L.
func TestLandCASRejectsMoveToAncestorAfterPreflight(t *testing.T) {
	f := newBareFixture(t)
	f.checkoutNew("feat/s1", f.baseB)
	commitI := f.commit("I")
	commitA := f.commit("A")

	f.detach(f.baseB)
	mergeLM := f.mergeNoFF(commitA, "L")

	receiptsPath := filepath.Join(f.dir, "receipts.jsonl")
	pub := Publisher{
		Git: hookGit{
			beforePush: func(PushRequest) {
				// Race remote main from B -> I (an ancestor of mergeLM!) immediately
				// before receive-pack runs.
				mustGit(t, f.repo, "push", "-q", f.remote, commitI+":refs/heads/main")
			},
		},
		Now: fixedClock(),
	}

	res := pub.Publish(context.Background(), Request{
		Repo: f.repo, Remote: f.remote,
		Allowance: Allowance{
			GrantSHA256: "g0", Revision: 1, Mode: ModeLand,
			RefPrefix: "refs/heads/feat/", Base: "refs/heads/main", OpenedBase: f.baseB,
		},
		Reviewed: mergeLM, TargetRef: "refs/heads/main", OpID: "op-cas-race", ReceiptsPath: receiptsPath,
	})
	if res.Status != StatusRefused || res.ExitCode() != 1 {
		t.Fatalf("expected refused when receive-pack CAS rejects concurrent B->I move, got %+v", res)
	}
	assertNoPublishedToken(t, res)
	if got := remoteRefOrEmpty(t, f.remote, "refs/heads/main"); got != commitI {
		t.Fatalf("remote main = %q, want untouched %q (must not install L)", got, commitI)
	}
	receipts, err := ReadReceipts(receiptsPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(receipts) != 0 {
		t.Fatalf("no receipt may be written after CAS rejection, got %+v", receipts)
	}
	// Replay must also refuse cleanly without pushing.
	resReplay := Publisher{Git: GitCLI{}, Now: fixedClock()}.Publish(context.Background(), Request{
		Repo: f.repo, Remote: f.remote,
		Allowance: Allowance{
			GrantSHA256: "g0", Revision: 1, Mode: ModeLand,
			RefPrefix: "refs/heads/feat/", Base: "refs/heads/main", OpenedBase: f.baseB,
		},
		Reviewed: mergeLM, TargetRef: "refs/heads/main", OpID: "op-cas-race", ReceiptsPath: receiptsPath,
	})
	if resReplay.Status != StatusRefused || remoteRefOrEmpty(t, f.remote, "refs/heads/main") != commitI {
		t.Fatalf("replay after CAS rejection must remain refused: %+v", resReplay)
	}
}

// Regression for S2: symbolic refs under an allowed prefix (pointing to main or
// dangling) must be refused before any write, and flipping after preflight must
// also be blocked without moving main.
func TestProposeRefusesSymbolicDestinationRef(t *testing.T) {
	f := newBareFixture(t)
	f.checkoutNew("feat/s1", f.baseB)
	commitA := f.commit("A")

	// Live symbolic ref alias -> main.
	mustGit(t, f.remote, "symbolic-ref", "refs/heads/feat/alias", "refs/heads/main")
	// Dangling symbolic ref -> unborn branch.
	mustGit(t, f.remote, "symbolic-ref", "refs/heads/feat/dangling", "refs/heads/unborn")

	receiptsPath := filepath.Join(f.dir, "receipts.jsonl")
	allow := Allowance{
		GrantSHA256: "g0", Revision: 1, Mode: ModePropose,
		RefPrefix: "refs/heads/feat/", Base: "refs/heads/main", OpenedBase: f.baseB,
	}
	pub := Publisher{Git: GitCLI{}, Now: fixedClock()}

	for _, ref := range []string{"refs/heads/feat/alias", "refs/heads/feat/dangling"} {
		res := pub.Publish(context.Background(), Request{
			Repo: f.repo, Remote: f.remote, Allowance: allow,
			Reviewed: commitA, TargetRef: ref, OpID: "op-" + ref, ReceiptsPath: receiptsPath,
		})
		if res.Status != StatusRefused || res.ExitCode() != 1 {
			t.Fatalf("symbolic ref %s: got %+v, want refused", ref, res)
		}
		assertNoPublishedToken(t, res)
	}
	if got := remoteRefOrEmpty(t, f.remote, "refs/heads/main"); got != f.baseB {
		t.Fatalf("main was moved through symbolic alias: got %q, want %q", got, f.baseB)
	}

	// Race case: target becomes a symbolic ref to main immediately before Push.
	pubRace := Publisher{
		Git: hookGit{
			beforePush: func(PushRequest) {
				mustGit(t, f.remote, "symbolic-ref", "refs/heads/feat/raced", "refs/heads/main")
			},
		},
		Now: fixedClock(),
	}
	resRace := pubRace.Publish(context.Background(), Request{
		Repo: f.repo, Remote: f.remote, Allowance: allow,
		Reviewed: commitA, TargetRef: "refs/heads/feat/raced", OpID: "op-sym-race", ReceiptsPath: receiptsPath,
	})
	if resRace.Status == StatusPublished || resRace.ExitCode() == 0 {
		t.Fatalf("raced symbolic ref must never publish: %+v", resRace)
	}
	if got := remoteRefOrEmpty(t, f.remote, "refs/heads/main"); got != f.baseB {
		t.Fatalf("main moved through raced symbolic ref: got %q, want %q", got, f.baseB)
	}

	// Round 2 S2 regression: even when a direct ref at B is replaced by a
	// symbolic alias to main (also at B) or to another ref at the exact
	// transaction boundary, commitAtomicRefUpdate's prepare-locked symref check
	// aborts with ErrSymbolicRef and leaves both refs untouched.
	mustGit(t, f.repo, "push", "-q", f.remote, commitA+":refs/heads/seed-obj")
	mustGit(t, f.remote, "symbolic-ref", "refs/heads/feat/tx-alias", "refs/heads/main")
	if err := commitAtomicRefUpdate(context.Background(), f.remote, "refs/heads/feat/tx-alias", commitA, f.baseB, 40, nil, nil); !errors.Is(err, ErrSymbolicRef) {
		t.Fatalf("commitAtomicRefUpdate on symref -> main: got %v, want ErrSymbolicRef", err)
	}
	if got := remoteRefOrEmpty(t, f.remote, "refs/heads/main"); got != f.baseB {
		t.Fatalf("main mutated by commitAtomicRefUpdate on symref: got %q, want %q", got, f.baseB)
	}
	symTarget := strings.TrimSpace(mustGit(t, f.remote, "symbolic-ref", "-q", "refs/heads/feat/tx-alias"))
	if symTarget != "refs/heads/main" {
		t.Fatalf("aborted symref was modified: got %q, want refs/heads/main", symTarget)
	}
}

// Regression for Round 2 S3: .git/info/grafts must not spoof land merge parents
// or hide preexisting commits from reachability.
func TestGraftFileCannotSpoofLandParentsOrHidePreexisting(t *testing.T) {
	f := newBareFixture(t)
	f.checkoutNew("feat/s1", f.baseB)
	commitI := f.commit("I")
	commitC := f.commit("C-single-raw-parent-I")

	// Install .git/info/grafts making single-parent C appear to have parents (B, I).
	graftPath := filepath.Join(f.repo, ".git", "info", "grafts")
	if err := os.WriteFile(graftPath, []byte(commitC+" "+f.baseB+" "+commitI+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	receiptsPath := filepath.Join(f.dir, "receipts.jsonl")
	pub := Publisher{Git: GitCLI{}, Now: fixedClock()}
	resLand := pub.Publish(context.Background(), Request{
		Repo: f.repo, Remote: f.remote,
		Allowance: Allowance{
			GrantSHA256: "g0", Revision: 1, Mode: ModeLand,
			RefPrefix: "refs/heads/feat/", Base: "refs/heads/main", OpenedBase: f.baseB,
		},
		Reviewed: commitC, TargetRef: "refs/heads/main", OpID: "op-graft-land", ReceiptsPath: receiptsPath,
	})
	if resLand.Status != StatusRefused || resLand.ExitCode() != 1 {
		t.Fatalf("grafted single-parent commit must be refused for land: got %+v", resLand)
	}
	if got := remoteRefOrEmpty(t, f.remote, "refs/heads/main"); got != f.baseB {
		t.Fatalf("main mutated via graft-spoofed commit: got %q, want %q", got, f.baseB)
	}
}

// Regression for Round 2 S4: ResolveRemote must not walk up from an ordinary
// subdirectory inside a worktree and publish into its enclosing .git directory.
func TestResolveRemoteRefusesNonBareSubdirectory(t *testing.T) {
	f := newBareFixture(t)
	f.checkoutNew("feat/s1", f.baseB)
	commitA := f.commit("A")

	subdir := filepath.Join(f.repo, "nested", "dir")
	if err := os.MkdirAll(subdir, 0o755); err != nil {
		t.Fatal(err)
	}
	receiptsPath := filepath.Join(f.dir, "receipts.jsonl")
	pub := Publisher{Git: GitCLI{}, Now: fixedClock()}

	for _, target := range []string{subdir, f.repo, filepath.Join(f.repo, ".git")} {
		res := pub.Publish(context.Background(), Request{
			Repo: f.repo, Remote: target,
			Allowance: Allowance{
				GrantSHA256: "g0", Revision: 1, Mode: ModePropose,
				RefPrefix: "refs/heads/feat/", Base: "refs/heads/main", OpenedBase: f.baseB,
			},
			Reviewed: commitA, TargetRef: "refs/heads/feat/walkup", OpID: "op-" + filepath.Base(target), ReceiptsPath: receiptsPath,
		})
		if res.Status == StatusPublished || res.ExitCode() == 0 {
			t.Fatalf("non-bare remote %q must not publish: got %+v", target, res)
		}
	}
	if got := remoteRefOrEmpty(t, filepath.Join(f.repo, ".git"), "refs/heads/feat/walkup"); got != "" {
		t.Fatalf("source worktree .git received ref via walkup: %q", got)
	}
}

// Regression for Round 2 S6: a legacy 7-field receipt lacking remote identity
// must NOT authorize a stacked parent on another destination.
func TestLegacyReceiptWithoutRemoteCannotCoverAnotherRemote(t *testing.T) {
	f := newBareFixture(t)
	f.checkoutNew("feat/f", f.baseB)
	commitF := f.commit("F-preexisting")
	commitChild := f.commit("Child-of-F")

	receiptsPath := filepath.Join(f.dir, "legacy-receipts.jsonl")
	legacyLine := `{"op_id":"op-legacy","grant_sha256":"g0","revision":1,"ref":"refs/heads/feat/f","old":"","new":"` + commitF + `","time":"2026-12-17T08:30:00Z"}` + "\n"
	if err := os.WriteFile(receiptsPath, []byte(legacyLine), 0o600); err != nil {
		t.Fatal(err)
	}

	pub := Publisher{Git: GitCLI{}, Now: fixedClock()}
	res := pub.Publish(context.Background(), Request{
		Repo: f.repo, Remote: f.remote,
		Allowance: Allowance{
			GrantSHA256: "g0", Revision: 1, Mode: ModePropose,
			RefPrefix: "refs/heads/feat/", Base: "refs/heads/main", OpenedBase: f.baseB,
			Preexisting: []string{commitF},
		},
		Reviewed: commitChild, TargetRef: "refs/heads/feat/child", OpID: "op-child", ReceiptsPath: receiptsPath,
	})
	if res.Status != StatusRefused || res.ExitCode() != 1 {
		t.Fatalf("legacy receipt without remote must not authorize preexisting F: got %+v", res)
	}
	if got := remoteRefOrEmpty(t, f.remote, "refs/heads/feat/child"); got != "" {
		t.Fatalf("remote mutated despite legacy cross-remote receipt: %q", got)
	}
}

// Regression for Round 2 S8: a known ErrCASMismatch rejection must NEVER be
// credited as published even when another writer concurrently installed the
// exact candidate commit A on the target ref.
func TestKnownCASRejectNeverCreditedWhenOtherWriterInstallsCandidate(t *testing.T) {
	f := newBareFixture(t)
	f.checkoutNew("feat/s1", f.baseB)
	commitA := f.commit("A")

	receiptsPath := filepath.Join(f.dir, "receipts.jsonl")
	pub := Publisher{
		Git: hookGit{
			beforePush: func(PushRequest) {
				// Independent writer installs the exact candidate commit A before our CAS runs.
				mustGit(t, f.repo, "push", "-q", f.remote, commitA+":refs/heads/feat/s1")
			},
		},
		Now: fixedClock(),
	}
	res := pub.Publish(context.Background(), Request{
		Repo: f.repo, Remote: f.remote,
		Allowance: Allowance{
			GrantSHA256: "g0", Revision: 1, Mode: ModePropose,
			RefPrefix: "refs/heads/feat/", Base: "refs/heads/main", OpenedBase: f.baseB,
		},
		Reviewed: commitA, TargetRef: "refs/heads/feat/s1", OpID: "op-raced-same", ReceiptsPath: receiptsPath,
	})
	if res.Status != StatusRefused || res.ExitCode() != 1 {
		t.Fatalf("known CAS rejection must return refused even when remote has exact candidate A: got %+v", res)
	}
	assertNoPublishedToken(t, res)
	receipts, err := ReadReceipts(receiptsPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(receipts) != 0 {
		t.Fatalf("known CAS rejection must not write a receipt, got %+v", receipts)
	}
}

// Regression for Round 2 S10: SHA-256 source and bare repositories must
// propose and land cleanly, and SHA-1/SHA-256 mismatches must fail closed.
func TestSHA256BareRepoProposeAndLand(t *testing.T) {
	dir := t.TempDir()
	remote256 := filepath.Join(dir, "up256.git")
	repo256 := filepath.Join(dir, "w256")
	mustGit(t, dir, "init", "-q", "--bare", "--object-format=sha256", remote256)
	mustGit(t, dir, "init", "-q", "-b", "main", "--object-format=sha256", repo256)
	mustGit(t, repo256, "commit", "-q", "--allow-empty", "-m", "B256")
	baseB := strings.TrimSpace(mustGit(t, repo256, "rev-parse", "HEAD"))
	if len(baseB) != 64 {
		t.Fatalf("expected 64-char SHA-256 OID, got %d (%q)", len(baseB), baseB)
	}
	mustGit(t, repo256, "push", "-q", remote256, "main")

	mustGit(t, repo256, "checkout", "-q", "-b", "feat/s1")
	mustGit(t, repo256, "commit", "-q", "--allow-empty", "-m", "A256")
	commitA := strings.TrimSpace(mustGit(t, repo256, "rev-parse", "HEAD"))
	mustGit(t, repo256, "checkout", "-q", "--detach", baseB)
	mustGit(t, repo256, "merge", "-q", "--no-ff", commitA, "-m", "L256")
	mergeL := strings.TrimSpace(mustGit(t, repo256, "rev-parse", "HEAD"))

	receiptsPath := filepath.Join(dir, "receipts256.jsonl")
	pub := Publisher{Git: GitCLI{}, Now: fixedClock()}

	rProp := pub.Publish(context.Background(), Request{
		Repo: repo256, Remote: remote256,
		Allowance: Allowance{
			GrantSHA256: "g256", Revision: 1, Mode: ModePropose,
			RefPrefix: "refs/heads/feat/", Base: "refs/heads/main", OpenedBase: baseB,
		},
		Reviewed: commitA, TargetRef: "refs/heads/feat/s1", OpID: "op-256-propose", ReceiptsPath: receiptsPath,
	})
	if rProp.Status != StatusPublished || remoteRefOrEmpty(t, remote256, "refs/heads/feat/s1") != commitA {
		t.Fatalf("SHA-256 propose failed: %+v", rProp)
	}

	rLand := pub.Publish(context.Background(), Request{
		Repo: repo256, Remote: remote256,
		Allowance: Allowance{
			GrantSHA256: "g256", Revision: 1, Mode: ModeLand,
			RefPrefix: "refs/heads/feat/", Base: "refs/heads/main", OpenedBase: baseB,
		},
		Reviewed: mergeL, TargetRef: "refs/heads/main", OpID: "op-256-land", ReceiptsPath: receiptsPath,
	})
	if rLand.Status != StatusPublished || remoteRefOrEmpty(t, remote256, "refs/heads/main") != mergeL {
		t.Fatalf("SHA-256 land failed: %+v", rLand)
	}

	// Mismatched SHA-1 remote with SHA-256 source must fail closed.
	remote1 := filepath.Join(dir, "up1.git")
	mustGit(t, dir, "init", "-q", "--bare", "--object-format=sha1", remote1)
	rMismatch := pub.Publish(context.Background(), Request{
		Repo: repo256, Remote: remote1,
		Allowance: Allowance{
			GrantSHA256: "g256", Revision: 1, Mode: ModePropose,
			RefPrefix: "refs/heads/feat/", Base: "refs/heads/main", OpenedBase: baseB,
		},
		Reviewed: commitA, TargetRef: "refs/heads/feat/s1", OpID: "op-256-mismatch", ReceiptsPath: receiptsPath,
	})
	if rMismatch.Status != StatusFailed || rMismatch.ExitCode() != 1 {
		t.Fatalf("SHA-256/SHA-1 mismatch must fail closed: got %+v", rMismatch)
	}
}

// Regression for Round 2 S11: if remote main drops a preexisting commit F after
// preflight exempted F via remote main reachability, the atomic base verify
// predicate in update-ref must abort so F is not exposed on the new feature ref.
func TestBaseRewindDuringProposeAbortsAtomically(t *testing.T) {
	f := newBareFixture(t)
	f.checkoutNew("feat/from-f", f.baseB)
	commitF := f.commit("F-preexisting")
	commitFeature := f.commit("Feature-on-F")

	// Start with F on remote main so preflight lawfully exempts F via remote main.
	mustGit(t, f.repo, "push", "-q", f.remote, commitF+":refs/heads/main")

	receiptsPath := filepath.Join(f.dir, "receipts.jsonl")
	pub := Publisher{
		Git: hookGit{
			beforePush: func(PushRequest) {
				// Independent writer restores remote main back to baseB (off F)
				// right before our atomic ref transaction executes.
				mustGit(t, f.remote, "update-ref", "refs/heads/main", f.baseB)
			},
		},
		Now: fixedClock(),
	}

	res := pub.Publish(context.Background(), Request{
		Repo: f.repo, Remote: f.remote,
		Allowance: Allowance{
			GrantSHA256: "g0", Revision: 1, Mode: ModePropose,
			RefPrefix: "refs/heads/feat/", Base: "refs/heads/main", OpenedBase: f.baseB,
			Preexisting: []string{commitF},
		},
		Reviewed: commitFeature, TargetRef: "refs/heads/feat/s1", OpID: "op-base-rewind", ReceiptsPath: receiptsPath,
	})
	if res.Status != StatusRefused || res.ExitCode() != 1 {
		t.Fatalf("base rewind dropping preexisting F during propose must abort atomically: got %+v", res)
	}
	assertNoPublishedToken(t, res)
	if got := remoteRefOrEmpty(t, f.remote, "refs/heads/feat/s1"); got != "" {
		t.Fatalf("feature ref exposing F was created despite base rewind: %q", got)
	}
}

// Regression for S3: local git replace refs must not hide preexisting side
// parents or spoof land first-parent checks.
func TestReplaceRefsCannotHidePreexistingOrSpoofLandParents(t *testing.T) {
	f := newBareFixture(t)
	f.checkoutNew("feat/s1", f.baseB)
	commitA := f.commit("A")

	f.detach(f.baseB)
	commitF := f.commit("F-preexisting")
	smuggledT := f.commitTree(commitA, []string{commitA, commitF}, "T")

	// Install local git replace T -> A (without --no-replace-objects, T looks like A).
	mustGit(t, f.repo, "replace", smuggledT, commitA)

	receiptsPath := filepath.Join(f.dir, "receipts.jsonl")
	pub := Publisher{Git: GitCLI{}, Now: fixedClock()}

	resPropose := pub.Publish(context.Background(), Request{
		Repo: f.repo, Remote: f.remote,
		Allowance: Allowance{
			GrantSHA256: "g0", Revision: 1, Mode: ModePropose,
			RefPrefix: "refs/heads/feat/", Base: "refs/heads/main", OpenedBase: f.baseB,
			Preexisting: []string{commitF},
		},
		Reviewed: smuggledT, TargetRef: "refs/heads/feat/s2", OpID: "op-replace-propose", ReceiptsPath: receiptsPath,
	})
	if resPropose.Status != StatusRefused || resPropose.ExitCode() != 1 {
		t.Fatalf("replace ref hid preexisting side parent: got %+v, want refused", resPropose)
	}
	if got := remoteRefOrEmpty(t, f.remote, "refs/heads/feat/s2"); got != "" {
		t.Fatalf("smuggled commit pushed despite replace ref: %q", got)
	}

	// Also verify replace cannot spoof a non-merge commit as a valid land merge.
	f.detach(f.baseB)
	validMerge := f.mergeNoFF(commitA, "L")
	mustGit(t, f.repo, "replace", commitA, validMerge)

	resLand := pub.Publish(context.Background(), Request{
		Repo: f.repo, Remote: f.remote,
		Allowance: Allowance{
			GrantSHA256: "g0", Revision: 1, Mode: ModeLand,
			RefPrefix: "refs/heads/feat/", Base: "refs/heads/main", OpenedBase: f.baseB,
		},
		Reviewed: commitA, TargetRef: "refs/heads/main", OpID: "op-replace-land", ReceiptsPath: receiptsPath,
	})
	if resLand.Status != StatusRefused || resLand.ExitCode() != 1 {
		t.Fatalf("replace ref spoofed land merge parent: got %+v, want refused", resLand)
	}
	if got := remoteRefOrEmpty(t, f.remote, "refs/heads/main"); got != f.baseB {
		t.Fatalf("main mutated via replace-spoofed land: %q", got)
	}
}

// Regression for S4: a named remote with distinct fetch and pushurl (or multiple
// pushurls) must be refused before touching either repo, and non-local
// transports must hold instead of falling back to bare push.
func TestSplitFetchAndPushURLRefusedAndUnsupportedTransportHeld(t *testing.T) {
	f := newBareFixture(t)
	f.checkoutNew("feat/s1", f.baseB)
	commitA := f.commit("A")

	otherBare := filepath.Join(f.dir, "other.git")
	mustGit(t, f.dir, "init", "-q", "--bare", otherBare)
	mustGit(t, f.repo, "push", "-q", otherBare, f.baseB+":refs/heads/main")

	// Named remote with fetch=f.remote and pushurl=otherBare.
	mustGit(t, f.repo, "remote", "add", "split", f.remote)
	mustGit(t, f.repo, "remote", "set-url", "--push", "split", otherBare)

	// Named remote with multiple push URLs.
	mustGit(t, f.repo, "remote", "add", "multi", f.remote)
	mustGit(t, f.repo, "remote", "set-url", "--add", "--push", "multi", f.remote)
	mustGit(t, f.repo, "remote", "set-url", "--add", "--push", "multi", otherBare)

	// Named remote with non-local HTTPS URL.
	mustGit(t, f.repo, "remote", "add", "httpsremote", "https://example.invalid/org/repo.git")

	// Named remote with matching single local URL (positive control).
	mustGit(t, f.repo, "remote", "add", "clean", f.remote)

	receiptsPath := filepath.Join(f.dir, "receipts.jsonl")
	allow := Allowance{
		GrantSHA256: "g0", Revision: 1, Mode: ModePropose,
		RefPrefix: "refs/heads/feat/", Base: "refs/heads/main", OpenedBase: f.baseB,
	}
	pub := Publisher{Git: GitCLI{}, Now: fixedClock()}

	for _, rem := range []string{"split", "multi"} {
		res := pub.Publish(context.Background(), Request{
			Repo: f.repo, Remote: rem, Allowance: allow,
			Reviewed: commitA, TargetRef: "refs/heads/feat/s1", OpID: "op-" + rem, ReceiptsPath: receiptsPath,
		})
		if res.Status != StatusRefused || res.ExitCode() != 1 {
			t.Fatalf("remote %q: got %+v, want refused", rem, res)
		}
		assertNoPublishedToken(t, res)
	}
	if got := remoteRefOrEmpty(t, f.remote, "refs/heads/feat/s1"); got != "" {
		t.Fatalf("fetch repo mutated on split remote: %q", got)
	}
	if got := remoteRefOrEmpty(t, otherBare, "refs/heads/feat/s1"); got != "" {
		t.Fatalf("pushurl repo mutated on split remote: %q", got)
	}

	resHTTPS := pub.Publish(context.Background(), Request{
		Repo: f.repo, Remote: "httpsremote", Allowance: allow,
		Reviewed: commitA, TargetRef: "refs/heads/feat/s1", OpID: "op-https", ReceiptsPath: receiptsPath,
	})
	if resHTTPS.Status != StatusHeld || resHTTPS.ExitCode() != 1 {
		t.Fatalf("non-local transport must hold: got %+v", resHTTPS)
	}

	// Clean single-URL named remote publishes normally.
	resClean := pub.Publish(context.Background(), Request{
		Repo: f.repo, Remote: "clean", Allowance: allow,
		Reviewed: commitA, TargetRef: "refs/heads/feat/s1", OpID: "op-clean", ReceiptsPath: receiptsPath,
	})
	if resClean.Status != StatusPublished {
		t.Fatalf("clean single-URL named remote failed: %+v", resClean)
	}
	if got := remoteRefOrEmpty(t, f.remote, "refs/heads/feat/s1"); got != commitA {
		t.Fatalf("clean remote ref = %q, want %q", got, commitA)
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

	smuggledDirect := f.commitTree(commitA, []string{commitA, commitF}, "T-direct")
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

// Regression for S6: a receipt for remote A must NOT authorize a preexisting
// parent on remote B (even with identical grant, revision, and receipts file),
// and replaying an op_id against a different remote must conflict.
func TestSameGrantReceiptScopedToCanonicalRemote(t *testing.T) {
	f := newBareFixture(t)
	f.checkoutNew("feat/f", f.baseB)
	commitF := f.commit("F-preexisting")
	commitChild := f.commit("Child-of-F")

	// Remote A already has F on main, so publishing F there is lawful.
	remoteA := filepath.Join(f.dir, "repoA.git")
	mustGit(t, f.dir, "init", "-q", "--bare", remoteA)
	mustGit(t, f.repo, "push", "-q", remoteA, commitF+":refs/heads/main")

	// Remote B still has baseB on main and does NOT have F.
	remoteB := f.remote

	receiptsPath := filepath.Join(f.dir, "shared-receipts.jsonl")
	allow := Allowance{
		GrantSHA256: "g0", Revision: 1, Mode: ModePropose,
		RefPrefix: "refs/heads/feat/", Base: "refs/heads/main", OpenedBase: f.baseB,
		Preexisting: []string{commitF},
	}
	pub := Publisher{Git: GitCLI{}, Now: fixedClock()}

	rA := pub.Publish(context.Background(), Request{
		Repo: f.repo, Remote: remoteA, Allowance: allow,
		Reviewed: commitF, TargetRef: "refs/heads/feat/f", OpID: "op-on-A", ReceiptsPath: receiptsPath,
	})
	if rA.Status != StatusPublished {
		t.Fatalf("publish F on repoA (which already has F on main): got %+v", rA)
	}

	// Publishing child of F to repoB with the same receipts file must REFUSE F.
	rB := pub.Publish(context.Background(), Request{
		Repo: f.repo, Remote: remoteB, Allowance: allow,
		Reviewed: commitChild, TargetRef: "refs/heads/feat/child", OpID: "op-on-B", ReceiptsPath: receiptsPath,
	})
	if rB.Status != StatusRefused || rB.ExitCode() != 1 {
		t.Fatalf("receipt from repoA must not authorize preexisting F on repoB: got %+v", rB)
	}
	if got := remoteRefOrEmpty(t, remoteB, "refs/heads/feat/child"); got != "" {
		t.Fatalf("repoB mutated despite missing F: %q", got)
	}

	// Replaying op-on-A against repoB must be a conflict (different destination).
	rReplayOther := pub.Publish(context.Background(), Request{
		Repo: f.repo, Remote: remoteB, Allowance: allow,
		Reviewed: commitF, TargetRef: "refs/heads/feat/f", OpID: "op-on-A", ReceiptsPath: receiptsPath,
	})
	if rReplayOther.Status != StatusConflict || rReplayOther.ExitCode() != 1 {
		t.Fatalf("replaying op_id against different remote: got %+v, want conflict", rReplayOther)
	}
}

// Regression for S7: if remote main moved to an unfetched tip B2 that already
// contains preexisting commit F, a feature descending from F must be allowed;
// if unfetched B2 does NOT contain F, smuggling F must still be refused.
func TestUnfetchedRemoteBasePreexistingReachability(t *testing.T) {
	t.Run("unfetched base contains preexisting F", func(t *testing.T) {
		f := newBareFixture(t)
		f.checkoutNew("feat/from-f", f.baseB)
		commitF := f.commit("F-later-merged-to-main")
		commitFeature := f.commit("Feature-on-F")

		// Push F to remote main, then advance remote main from a second clone
		// so f.repo does NOT have remote main's tip B2 locally.
		mustGit(t, f.repo, "push", "-q", f.remote, commitF+":refs/heads/main")
		otherClone := filepath.Join(f.dir, "clone-with-f")
		mustGit(t, f.dir, "clone", "-q", "-b", "main", f.remote, otherClone)
		mustGit(t, otherClone, "commit", "-q", "--allow-empty", "-m", "B2-above-F")
		mustGit(t, otherClone, "push", "-q", "origin", "main")

		receiptsPath := filepath.Join(f.dir, "receipts.jsonl")
		pub := Publisher{Git: GitCLI{}, Now: fixedClock()}
		res := pub.Publish(context.Background(), Request{
			Repo: f.repo, Remote: f.remote,
			Allowance: Allowance{
				GrantSHA256: "g0", Revision: 1, Mode: ModePropose,
				RefPrefix: "refs/heads/feat/", Base: "refs/heads/main", OpenedBase: f.baseB,
				Preexisting: []string{commitF},
			},
			Reviewed: commitFeature, TargetRef: "refs/heads/feat/s1", OpID: "op-unfetched-ok", ReceiptsPath: receiptsPath,
		})
		if res.Status != StatusPublished {
			t.Fatalf("feature descending from F already on unfetched remote main should publish, got %+v", res)
		}
	})

	t.Run("unfetched base does not contain preexisting F", func(t *testing.T) {
		f := newBareFixture(t)
		f.checkoutNew("feat/s1", f.baseB)
		commitA := f.commit("A")

		f.detach(f.baseB)
		commitF := f.commit("F-preexisting")
		smuggled := f.commitTree(commitA, []string{commitA, commitF}, "T")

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

		rBad := pub.Publish(context.Background(), Request{
			Repo: f.repo, Remote: f.remote, Allowance: allow,
			Reviewed: smuggled, TargetRef: "refs/heads/feat/s2", OpID: "op-bad", ReceiptsPath: receiptsPath,
		})
		if rBad.Status != StatusRefused {
			t.Fatalf("smuggled commit with unfetched remote base: got %+v, want refused", rBad)
		}

		rOK := pub.Publish(context.Background(), Request{
			Repo: f.repo, Remote: f.remote, Allowance: allow,
			Reviewed: commitA, TargetRef: "refs/heads/feat/s1", OpID: "op-ok", ReceiptsPath: receiptsPath,
		})
		if rOK.Status != StatusPublished {
			t.Fatalf("clean propose with unfetched remote base: got %+v, want published", rOK)
		}
	})
}

// Regression for S8: a fresh op_id targeting a ref already at A must still run
// atomic CAS; if remote advances A -> A2 after preflight, it must NOT credit
// published or write a stale A -> A receipt.
func TestFreshOpIDAtTargetRejectsStaleSnapshotWhenRemoteAdvances(t *testing.T) {
	f := newBareFixture(t)
	f.checkoutNew("feat/s1", f.baseB)
	commitA := f.commit("A")
	commitA2 := f.commit("A2")
	mustGit(t, f.repo, "push", "-q", f.remote, commitA+":refs/heads/feat/s1")

	receiptsPath := filepath.Join(f.dir, "receipts.jsonl")
	pub := Publisher{
		Git: hookGit{
			beforePush: func(PushRequest) {
				mustGit(t, f.repo, "push", "-q", f.remote, commitA2+":refs/heads/feat/s1")
			},
		},
		Now: fixedClock(),
	}
	res := pub.Publish(context.Background(), Request{
		Repo: f.repo, Remote: f.remote,
		Allowance: Allowance{
			GrantSHA256: "g0", Revision: 1, Mode: ModePropose,
			RefPrefix: "refs/heads/feat/", Base: "refs/heads/main", OpenedBase: f.baseB,
		},
		Reviewed: commitA, TargetRef: "refs/heads/feat/s1", OpID: "op-stale-eq", ReceiptsPath: receiptsPath,
	})
	if res.Status != StatusRefused || res.ExitCode() != 1 {
		t.Fatalf("stale A==A snapshot must be refused when remote moved to A2: %+v", res)
	}
	if got := remoteRefOrEmpty(t, f.remote, "refs/heads/feat/s1"); got != commitA2 {
		t.Fatalf("remote feat/s1 = %q, want %q", got, commitA2)
	}
	receipts, err := ReadReceipts(receiptsPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(receipts) != 0 {
		t.Fatalf("no receipt may be written for stale A==A snapshot, got %+v", receipts)
	}
	// Replay must also refuse (not reconcile A->A from descendant A2).
	resReplay := Publisher{Git: GitCLI{}, Now: fixedClock()}.Publish(context.Background(), Request{
		Repo: f.repo, Remote: f.remote,
		Allowance: Allowance{
			GrantSHA256: "g0", Revision: 1, Mode: ModePropose,
			RefPrefix: "refs/heads/feat/", Base: "refs/heads/main", OpenedBase: f.baseB,
		},
		Reviewed: commitA, TargetRef: "refs/heads/feat/s1", OpID: "op-stale-eq", ReceiptsPath: receiptsPath,
	})
	if resReplay.Status != StatusRefused {
		t.Fatalf("replay of stale A==A op when remote is A2 must refuse, got %+v", resReplay)
	}
}

// Regression for S9: a concurrent replay of the same land op_id arriving after
// the first worker's git push updated main and before its receipt append must
// settle to already_done, not refused.
func TestConcurrentLandReplayWaitsForInFlightAttempt(t *testing.T) {
	f := newBareFixture(t)
	f.checkoutNew("feat/s1", f.baseB)
	commitA := f.commit("A")
	f.detach(f.baseB)
	mergeLM := f.mergeNoFF(commitA, "L")

	receiptsPath := filepath.Join(f.dir, "receipts.jsonl")
	req := Request{
		Repo: f.repo, Remote: f.remote,
		Allowance: Allowance{
			GrantSHA256: "g0", Revision: 1, Mode: ModeLand,
			RefPrefix: "refs/heads/feat/", Base: "refs/heads/main", OpenedBase: f.baseB,
		},
		Reviewed: mergeLM, TargetRef: "refs/heads/main", OpID: "op-land-concurrent", ReceiptsPath: receiptsPath,
	}

	pushed := make(chan struct{})
	release := make(chan struct{})
	pub1 := Publisher{
		Git: hookGit{
			afterPush: func(PushRequest) {
				close(pushed)
				<-release
			},
		},
		Now: fixedClock(),
	}
	pub2 := Publisher{Git: GitCLI{}, Now: fixedClock()}

	var r1, r2 Result
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		r1 = pub1.Publish(context.Background(), req)
	}()

	<-pushed
	// Remote main is now mergeLM, while worker 1 has NOT written its receipt yet.
	done2 := make(chan struct{})
	go func() {
		defer close(done2)
		r2 = pub2.Publish(context.Background(), req)
	}()

	// Give worker 2 time to hit preflight (seeing main==mergeLM) and block on lockReceipts.
	time.Sleep(80 * time.Millisecond)
	close(release)
	wg.Wait()
	<-done2

	if r1.Status != StatusPublished {
		t.Fatalf("worker 1: got %+v, want published", r1)
	}
	if r2.Status != StatusAlreadyDone {
		t.Fatalf("worker 2 concurrent land replay: got %+v, want already_done", r2)
	}
	receipts, err := ReadReceipts(receiptsPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(receipts) != 1 {
		t.Fatalf("receipts count = %d, want 1", len(receipts))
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

func TestPostPushNoChangeObservedAsFailed(t *testing.T) {
	f := newBareFixture(t)
	f.checkoutNew("feat/s1", f.baseB)
	commitA := f.commit("A")

	receiptsPath := filepath.Join(f.dir, "receipts.jsonl")
	pub := Publisher{
		Git: hookGit{
			afterPush: func(PushRequest) {
				// Simulate a remote rollback leaving the target ref unchanged
				// after Push reported nil.
				mustGit(t, f.remote, "update-ref", "-d", "refs/heads/feat/s1")
			},
		},
		Now: fixedClock(),
	}
	res := pub.Publish(context.Background(), Request{
		Repo:   f.repo,
		Remote: f.remote,
		Allowance: Allowance{
			GrantSHA256: "g0", Revision: 1, Mode: ModePropose,
			RefPrefix: "refs/heads/feat/", Base: "refs/heads/main", OpenedBase: f.baseB,
		},
		Reviewed:     commitA,
		TargetRef:    "refs/heads/feat/s1",
		OpID:         "op-rollback",
		ReceiptsPath: receiptsPath,
	})
	if res.Status != StatusFailed || res.ExitCode() != 1 {
		t.Fatalf("post-push rollback must fail closed, got %+v", res)
	}
	assertNoPublishedToken(t, res)
	receipts, err := ReadReceipts(receiptsPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(receipts) != 0 {
		t.Fatalf("no receipt may be recorded when target remained unchanged, got %+v", receipts)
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

// fakeGit lets unit tests deterministically stage lost replies, unobservable
// post-push states, held replays, and remote values that are neither old nor new.
type fakeGit struct {
	mu          sync.Mutex
	parents     map[string][]string
	ancestors   map[[2]string]bool
	remoteAnc   map[[2]string]bool
	outgoing    []string
	remoteCalls int
	remoteSeq   []fakeRemoteResp
	pushFn      func(req PushRequest) error
	pushCalls   int
	lastPush    PushRequest
}

type fakeRemoteResp struct {
	refs map[string]string
	err  error
}

func (fg *fakeGit) ResolveRemote(_ context.Context, _, remote string) (RemoteEndpoint, error) {
	return RemoteEndpoint{CanonicalID: remote, GitDir: remote}, nil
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

func (fg *fakeGit) RemoteIsAncestor(_ context.Context, _ RemoteEndpoint, ancestor, descendant string) (bool, error) {
	fg.mu.Lock()
	defer fg.mu.Unlock()
	return fg.remoteAnc[[2]string{ancestor, descendant}], nil
}

func (fg *fakeGit) OutgoingCommits(_ context.Context, _, _ string, _ []string) ([]string, error) {
	fg.mu.Lock()
	defer fg.mu.Unlock()
	return fg.outgoing, nil
}

func (fg *fakeGit) RemoteRefs(_ context.Context, _ string, _ RemoteEndpoint, _ ...string) (map[string]string, error) {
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

// Regression for S5: once an operation returns held, subsequent invocations
// with the same op_id must reconcile from the persisted unresolved attempt
// without dispatching a second Push, and must conflict if inputs change.
func TestUnitHeldReplayReconcilesWithoutSecondPushAndConflictsOnChangedInput(t *testing.T) {
	baseB := strings.Repeat("1", 40)
	commitA := strings.Repeat("2", 40)
	commitA2 := strings.Repeat("3", 40)
	otherX := strings.Repeat("4", 40)

	allow := Allowance{
		GrantSHA256: "g0", Revision: 1, Mode: ModePropose,
		RefPrefix: "refs/heads/feat/", Base: "refs/heads/main", OpenedBase: baseB,
	}

	t.Run("identical replay reconciles to published with 1 push total", func(t *testing.T) {
		fg := &fakeGit{
			parents: map[string][]string{commitA: {baseB}},
			remoteSeq: []fakeRemoteResp{
				{refs: map[string]string{"refs/heads/main": baseB}},           // Call 1 preflight
				{err: errors.New("network dropped after push")},               // Call 1 post-push obs -> held
				{refs: map[string]string{"refs/heads/feat/s1": commitA}},      // Call 2 reconcile obs -> published
				{refs: map[string]string{"refs/heads/feat/s1": commitA}},      // Call 3 receipt confirm -> already_done
			},
			pushFn: func(PushRequest) error { return nil },
		}
		receiptsPath := filepath.Join(t.TempDir(), "receipts.jsonl")
		pub := Publisher{Git: fg, Now: fixedClock()}
		req := Request{
			Repo: "/fake/repo", Remote: "/fake/up.git", Allowance: allow,
			Reviewed: commitA, TargetRef: "refs/heads/feat/s1", OpID: "op-held-reconcile", ReceiptsPath: receiptsPath,
		}

		r1 := pub.Publish(context.Background(), req)
		if r1.Status != StatusHeld || fg.pushCalls != 1 {
			t.Fatalf("call 1: got %+v pushCalls=%d, want held + 1 push", r1, fg.pushCalls)
		}

		r2 := pub.Publish(context.Background(), req)
		if r2.Status != StatusPublished || fg.pushCalls != 1 {
			t.Fatalf("call 2 reconcile: got %+v pushCalls=%d, want published with NO second push", r2, fg.pushCalls)
		}
		if fileExists(attemptsFilePath(receiptsPath)) {
			t.Fatalf("attempts file should be cleared once reconciled")
		}

		r3 := pub.Publish(context.Background(), req)
		if r3.Status != StatusAlreadyDone || fg.pushCalls != 1 {
			t.Fatalf("call 3 replay: got %+v pushCalls=%d, want already_done with 1 push total", r3, fg.pushCalls)
		}
	})

	t.Run("changed input on held op_id conflicts without second push", func(t *testing.T) {
		fg := &fakeGit{
			parents: map[string][]string{commitA: {baseB}, commitA2: {commitA}},
			remoteSeq: []fakeRemoteResp{
				{refs: map[string]string{"refs/heads/main": baseB}},
				{err: errors.New("network dropped after push")},
			},
			pushFn: func(PushRequest) error { return nil },
		}
		receiptsPath := filepath.Join(t.TempDir(), "receipts.jsonl")
		pub := Publisher{Git: fg, Now: fixedClock()}

		r1 := pub.Publish(context.Background(), Request{
			Repo: "/fake/repo", Remote: "/fake/up.git", Allowance: allow,
			Reviewed: commitA, TargetRef: "refs/heads/feat/s1", OpID: "op-held-chg", ReceiptsPath: receiptsPath,
		})
		if r1.Status != StatusHeld || fg.pushCalls != 1 {
			t.Fatalf("call 1: got %+v pushCalls=%d", r1, fg.pushCalls)
		}

		r2 := pub.Publish(context.Background(), Request{
			Repo: "/fake/repo", Remote: "/fake/up.git", Allowance: allow,
			Reviewed: commitA2, TargetRef: "refs/heads/feat/s1", OpID: "op-held-chg", ReceiptsPath: receiptsPath,
		})
		if r2.Status != StatusConflict || fg.pushCalls != 1 {
			t.Fatalf("call 2 changed input: got %+v pushCalls=%d, want conflict with NO second push", r2, fg.pushCalls)
		}
	})

	t.Run("held unexpected OID stays held without blind retry", func(t *testing.T) {
		fg := &fakeGit{
			parents: map[string][]string{commitA: {baseB}},
			remoteSeq: []fakeRemoteResp{
				{refs: map[string]string{"refs/heads/main": baseB}},
				{refs: map[string]string{"refs/heads/feat/s1": otherX}},
				{refs: map[string]string{"refs/heads/feat/s1": otherX}},
			},
			pushFn: func(PushRequest) error { return nil },
		}
		receiptsPath := filepath.Join(t.TempDir(), "receipts.jsonl")
		pub := Publisher{Git: fg, Now: fixedClock()}
		req := Request{
			Repo: "/fake/repo", Remote: "/fake/up.git", Allowance: allow,
			Reviewed: commitA, TargetRef: "refs/heads/feat/s1", OpID: "op-held-x", ReceiptsPath: receiptsPath,
		}

		r1 := pub.Publish(context.Background(), req)
		r2 := pub.Publish(context.Background(), req)
		if r1.Status != StatusHeld || r2.Status != StatusHeld || fg.pushCalls != 1 {
			t.Fatalf("got r1=%s r2=%s pushCalls=%d, want held/held with 1 push", r1.Status, r2.Status, fg.pushCalls)
		}
	})

	t.Run("held observation returning old never retries blindly", func(t *testing.T) {
		fg := &fakeGit{
			parents: map[string][]string{commitA: {baseB}},
			remoteSeq: []fakeRemoteResp{
				{refs: map[string]string{"refs/heads/main": baseB}},
				{err: errors.New("lost observation")},
				{refs: map[string]string{"refs/heads/main": baseB}}, // target still absent (old)
			},
			pushFn: func(PushRequest) error { return errors.New("EOF") },
		}
		receiptsPath := filepath.Join(t.TempDir(), "receipts.jsonl")
		pub := Publisher{Git: fg, Now: fixedClock()}
		req := Request{
			Repo: "/fake/repo", Remote: "/fake/up.git", Allowance: allow,
			Reviewed: commitA, TargetRef: "refs/heads/feat/s1", OpID: "op-held-old", ReceiptsPath: receiptsPath,
		}

		r1 := pub.Publish(context.Background(), req)
		r2 := pub.Publish(context.Background(), req)
		if r1.Status != StatusHeld || r2.Status != StatusHeld || fg.pushCalls != 1 {
			t.Fatalf("got r1=%s r2=%s pushCalls=%d, want held/held with 1 push", r1.Status, r2.Status, fg.pushCalls)
		}
	})

	t.Run("held no-op equality attempt never reconciles from remote equality alone", func(t *testing.T) {
		fg := &fakeGit{
			parents: map[string][]string{commitA: {baseB}},
			remoteSeq: []fakeRemoteResp{
				{refs: map[string]string{"refs/heads/main": baseB, "refs/heads/feat/s1": commitA}}, // Call 1 preflight: old == new == A
				{err: errors.New("lost observation")},                                              // Call 1 post-push obs -> held
				{refs: map[string]string{"refs/heads/feat/s1": commitA}},                           // Call 2 reconcile sees A (same as pre-existing old!)
			},
			pushFn: func(PushRequest) error { return errors.New("EOF") },
		}
		receiptsPath := filepath.Join(t.TempDir(), "receipts.jsonl")
		pub := Publisher{Git: fg, Now: fixedClock()}
		req := Request{
			Repo: "/fake/repo", Remote: "/fake/up.git", Allowance: allow,
			Reviewed: commitA, TargetRef: "refs/heads/feat/s1", OpID: "op-held-noop", ReceiptsPath: receiptsPath,
		}

		r1 := pub.Publish(context.Background(), req)
		r2 := pub.Publish(context.Background(), req)
		if r1.Status != StatusHeld || r2.Status != StatusHeld || fg.pushCalls != 1 {
			t.Fatalf("no-op old==new held attempt must not reconcile from equality alone: r1=%s r2=%s pushCalls=%d", r1.Status, r2.Status, fg.pushCalls)
		}
	})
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
	if fileExists(attemptsFilePath(receiptsPath)) {
		t.Fatalf("confirmed no-change failure should clear attempt sidecar")
	}
}

func TestUnitExistingReceiptContradictedByRemoteIsHeld(t *testing.T) {
	baseB := strings.Repeat("1", 40)
	commitA := strings.Repeat("2", 40)
	rewoundZ := strings.Repeat("9", 40)

	receiptsPath := filepath.Join(t.TempDir(), "receipts.jsonl")
	rec := Receipt{
		OpID: "op1", Remote: "/fake/up.git", GrantSHA256: "g0", Revision: 1,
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

func TestRefPrefixSlashBoundary(t *testing.T) {
	f := newBareFixture(t)
	f.checkoutNew("epic/foo", f.baseB)
	commitA := f.commit("A")

	pub := Publisher{Git: GitCLI{}, Now: fixedClock()}

	// RefPrefix without a trailing slash must still enforce a slash boundary:
	// sibling refs and exact-prefix refs are refused without touching remote or receipts.
	refusedReceipts := filepath.Join(f.dir, "refused-receipts.jsonl")
	for _, tc := range []struct {
		name       string
		refPrefix  string
		targetRef  string
		wantReason string
	}{
		{name: "sibling branch rejected without trailing slash", refPrefix: "refs/heads/epic", targetRef: "refs/heads/epic-sibling", wantReason: "outside allowance ref_prefix"},
		{name: "exact prefix ref rejected without child component", refPrefix: "refs/heads/epic", targetRef: "refs/heads/epic", wantReason: "outside allowance ref_prefix"},
		{name: "sibling branch rejected with trailing slash", refPrefix: "refs/heads/epic/", targetRef: "refs/heads/epic-sibling", wantReason: "outside allowance ref_prefix"},
		{name: "leading dot component rejected", refPrefix: "refs/heads/.hidden", targetRef: "refs/heads/epic/foo", wantReason: "invalid ref_prefix"},
		{name: "lock component rejected", refPrefix: "refs/heads/epic.lock/", targetRef: "refs/heads/epic/foo", wantReason: "invalid ref_prefix"},
		{name: "at-sign component rejected", refPrefix: "refs/heads/@/", targetRef: "refs/heads/epic/foo", wantReason: "invalid ref_prefix"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := pub.Publish(context.Background(), Request{
				Repo: f.repo, Remote: f.remote,
				Allowance: Allowance{
					GrantSHA256: "g0", Revision: 1, Mode: ModePropose,
					RefPrefix: tc.refPrefix, Base: "refs/heads/main", OpenedBase: f.baseB,
				},
				Reviewed: commitA, TargetRef: tc.targetRef,
				OpID: "op-refuse-" + tc.name, ReceiptsPath: refusedReceipts,
			})
			if res.Status != StatusRefused || res.ExitCode() != 1 {
				t.Fatalf("got status=%s exit=%d reason=%q, want refused", res.Status, res.ExitCode(), res.Reason)
			}
			if !strings.Contains(res.Reason, tc.wantReason) {
				t.Fatalf("reason=%q, want substring %q", res.Reason, tc.wantReason)
			}
			assertNoPublishedToken(t, res)
		})
	}
	if got := remoteRefOrEmpty(t, f.remote, "refs/heads/epic-sibling"); got != "" {
		t.Fatalf("remote refs/heads/epic-sibling unexpectedly created: %q", got)
	}
	if got := remoteRefOrEmpty(t, f.remote, "refs/heads/epic"); got != "" {
		t.Fatalf("remote refs/heads/epic unexpectedly created: %q", got)
	}
	if _, err := os.Stat(refusedReceipts); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected no receipts file created on refusals, stat err=%v", err)
	}

	// Valid child refs under refs/heads/epic (with or without trailing slash) succeed.
	okReceipts := filepath.Join(f.dir, "ok-receipts.jsonl")
	for _, tc := range []struct {
		name      string
		refPrefix string
		targetRef string
	}{
		{name: "child ref allowed without trailing slash", refPrefix: "refs/heads/epic", targetRef: "refs/heads/epic/foo"},
		{name: "nested child ref allowed without trailing slash", refPrefix: "refs/heads/epic", targetRef: "refs/heads/epic/nested/bar"},
		{name: "child ref allowed with trailing slash", refPrefix: "refs/heads/epic/", targetRef: "refs/heads/epic/baz"},
		{name: "broad refs/ slash prefix still allowed", refPrefix: "refs/", targetRef: "refs/heads/epic/broad"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := pub.Publish(context.Background(), Request{
				Repo: f.repo, Remote: f.remote,
				Allowance: Allowance{
					GrantSHA256: "g0", Revision: 1, Mode: ModePropose,
					RefPrefix: tc.refPrefix, Base: "refs/heads/main", OpenedBase: f.baseB,
				},
				Reviewed: commitA, TargetRef: tc.targetRef,
				OpID: "op-ok-" + tc.name, ReceiptsPath: okReceipts,
			})
			if res.Status != StatusPublished || res.ExitCode() != 0 {
				t.Fatalf("got status=%s exit=%d reason=%q, want published", res.Status, res.ExitCode(), res.Reason)
			}
			if got := remoteRefOrEmpty(t, f.remote, tc.targetRef); got != commitA {
				t.Fatalf("remote %s = %q, want %q", tc.targetRef, got, commitA)
			}
		})
	}
}

func TestRefPrefixPolicyNormalizationAndCoverage(t *testing.T) {
	for _, tc := range []struct {
		in, want string
	}{
		{"refs/heads/epic", "refs/heads/epic/"},
		{"refs/heads/epic/", "refs/heads/epic/"},
		{"refs/", "refs/"},
	} {
		a, err := normalizeAllowance(Allowance{
			GrantSHA256: "g0", Revision: 1, Mode: ModePropose,
			RefPrefix: tc.in,
		})
		if err != nil {
			t.Fatalf("normalizeAllowance(%q): %v", tc.in, err)
		}
		if a.RefPrefix != tc.want {
			t.Fatalf("normalizeAllowance(%q) RefPrefix = %q, want %q", tc.in, a.RefPrefix, tc.want)
		}
	}

	// Direct checkAllowanceCovers call with unnormalized Allowance must still enforce slash boundary.
	raw := Allowance{GrantSHA256: "g0", Revision: 1, Mode: ModePropose, RefPrefix: "refs/heads/epic"}
	for _, tc := range []struct {
		target string
		allow  bool
	}{
		{"refs/heads/epic/foo", true},
		{"refs/heads/epic/a/b", true},
		{"refs/heads/epic-sibling", false},
		{"refs/heads/epic", false},
		{"refs/heads/other/foo", false},
	} {
		_, refusal := checkAllowanceCovers(raw, tc.target)
		if (refusal == "") != tc.allow {
			t.Errorf("checkAllowanceCovers(%q, %q) refusal=%q, want allow=%v", raw.RefPrefix, tc.target, refusal, tc.allow)
		}
	}

	for _, bad := range []string{
		"heads/epic/",
		"refs",
		"refs/heads//epic/",
		"refs/heads/../epic/",
		"refs/heads/@{0}/",
		"refs/heads/.hidden",
		"refs/heads/a/.hidden/",
		"refs/heads/epic.lock",
		"refs/heads/epic.lock/",
		"refs/heads/@",
		"refs/heads/bad space/",
	} {
		if _, err := normalizeAllowance(Allowance{
			GrantSHA256: "g0", Revision: 1, Mode: ModePropose, RefPrefix: bad,
		}); err == nil {
			t.Errorf("normalizeAllowance accepted invalid ref_prefix %q", bad)
		}
	}
}
