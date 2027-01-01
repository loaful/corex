package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/loaful/corex/internal/delivery"
)

func cleanTestGitEnv() []string {
	var out []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch k {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_COMMON_DIR", "GIT_GRAFT_FILE":
			continue
		}
		out = append(out, kv)
	}
	return append(out, "GIT_TERMINAL_PROMPT=0")
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	full := append([]string{"-C", dir, "-c", "user.name=tester", "-c", "user.email=tester@example.com"}, args...)
	cmd := exec.Command("git", full...)
	cmd.Env = cleanTestGitEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s failed: %v\n%s", strings.Join(args, " "), err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func remoteRef(t *testing.T, bare, ref string) string {
	t.Helper()
	cmd := exec.Command("git", "--git-dir", bare, "rev-parse", "-q", "--verify", ref)
	cmd.Env = cleanTestGitEnv()
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func invokeCLI(t *testing.T, args ...string) (int, delivery.Result, string) {
	t.Helper()
	var buf bytes.Buffer
	code := run(context.Background(), args, &buf)
	raw := strings.TrimSpace(buf.String())
	if strings.Contains(raw, "\n") {
		t.Fatalf("stdout must be exactly one JSON line, got:\n%s", raw)
	}
	var res delivery.Result
	if err := json.Unmarshal([]byte(raw), &res); err != nil {
		t.Fatalf("stdout is not valid JSON (%v): %q", err, raw)
	}
	return code, res, raw
}

func writeAllowanceFile(t *testing.T, dir, name string, a delivery.Allowance) string {
	t.Helper()
	b, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestFixtureCLIProposeReplayConflictRefuseLandPreexistingAndUnreachable(t *testing.T) {
	d := t.TempDir()
	up := filepath.Join(d, "up.git")
	w := filepath.Join(d, "w")

	runGit(t, d, "init", "-q", "--bare", up)
	runGit(t, d, "init", "-q", "-b", "main", w)
	runGit(t, w, "commit", "-q", "--allow-empty", "-m", "B")
	baseB := runGit(t, w, "rev-parse", "HEAD")
	runGit(t, w, "push", "-q", up, "main")

	runGit(t, w, "checkout", "-q", "-b", "feat/s1")
	runGit(t, w, "commit", "-q", "--allow-empty", "-m", "A")
	commitA := runGit(t, w, "rev-parse", "HEAD")
	runGit(t, w, "commit", "-q", "--allow-empty", "-m", "A2")
	commitA2 := runGit(t, w, "rev-parse", "HEAD")

	receipts := filepath.Join(d, "r.jsonl")
	proposeAllow := writeAllowanceFile(t, d, "propose.json", delivery.Allowance{
		GrantSHA256: "g0", Revision: 1, Mode: delivery.ModePropose,
		RefPrefix: "refs/heads/feat/", Base: "refs/heads/main", OpenedBase: baseB,
		Preexisting: []string{},
	})

	// 1. Propose pushes exact reviewed commit A (not A2) and appends 1 receipt
	// to the caller-selected --receipts file.
	code, res, _ := invokeCLI(t,
		"--repo", w, "--remote", up, "--allowance", proposeAllow,
		"--reviewed", commitA, "--ref", "refs/heads/feat/s1", "--op-id", "op1", "--receipts", receipts,
	)
	if code != 0 || res.Status != delivery.StatusPublished {
		t.Fatalf("propose: code=%d res=%+v", code, res)
	}
	if got := remoteRef(t, up, "refs/heads/feat/s1"); got != commitA {
		t.Fatalf("remote feat/s1 = %q, want %q", got, commitA)
	}
	recs, err := delivery.ReadReceipts(receipts)
	if err != nil {
		t.Fatalf("ReadReceipts after publish: %v", err)
	}
	if len(recs) != 1 || recs[0].OpID != "op1" || recs[0].GrantSHA256 != "g0" || recs[0].Revision != 1 || recs[0].Ref != "refs/heads/feat/s1" || recs[0].New != commitA {
		t.Fatalf("unexpected receipts in --receipts file after publish: %+v", recs)
	}

	// 2. Replay same input -> already_done, exit 0; different commit -> conflict, exit 1;
	// caller-selected --receipts file stays unchanged at 1 entry.
	code, res, _ = invokeCLI(t,
		"--repo", w, "--remote", up, "--allowance", proposeAllow,
		"--reviewed", commitA, "--ref", "refs/heads/feat/s1", "--op-id", "op1", "--receipts", receipts,
	)
	if code != 0 || res.Status != delivery.StatusAlreadyDone {
		t.Fatalf("replay: code=%d res=%+v", code, res)
	}
	if recs, err = delivery.ReadReceipts(receipts); err != nil || len(recs) != 1 {
		t.Fatalf("replay modified --receipts file: err=%v recs=%+v", err, recs)
	}
	code, res, _ = invokeCLI(t,
		"--repo", w, "--remote", up, "--allowance", proposeAllow,
		"--reviewed", commitA2, "--ref", "refs/heads/feat/s1", "--op-id", "op1", "--receipts", receipts,
	)
	if code != 1 || res.Status != delivery.StatusConflict {
		t.Fatalf("conflict: code=%d res=%+v", code, res)
	}
	if got := remoteRef(t, up, "refs/heads/feat/s1"); got != commitA {
		t.Fatalf("conflict mutated remote: %q", got)
	}
	if recs, err = delivery.ReadReceipts(receipts); err != nil || len(recs) != 1 || recs[0].New != commitA {
		t.Fatalf("conflict modified --receipts file: err=%v recs=%+v", err, recs)
	}

	// 3. Propose refuses base; mode none refuses feature ref.
	code, res, _ = invokeCLI(t,
		"--repo", w, "--remote", up, "--allowance", proposeAllow,
		"--reviewed", commitA, "--ref", "refs/heads/main", "--op-id", "op-base", "--receipts", receipts,
	)
	if code != 1 || res.Status != delivery.StatusRefused {
		t.Fatalf("propose base: code=%d res=%+v", code, res)
	}
	noneAllow := writeAllowanceFile(t, d, "none.json", delivery.Allowance{
		GrantSHA256: "g0", Revision: 1, Mode: delivery.ModeNone,
		RefPrefix: "refs/heads/feat/", Base: "refs/heads/main", OpenedBase: baseB,
	})
	code, res, _ = invokeCLI(t,
		"--repo", w, "--remote", up, "--allowance", noneAllow,
		"--reviewed", commitA, "--ref", "refs/heads/feat/s2", "--op-id", "op-none", "--receipts", receipts,
	)
	if code != 1 || res.Status != delivery.StatusRefused || remoteRef(t, up, "refs/heads/feat/s2") != "" {
		t.Fatalf("mode none: code=%d res=%+v", code, res)
	}

	// 4. Land on unmoved base succeeds; diverged and moved-ancestor remotes refused.
	runGit(t, w, "checkout", "-q", "--detach", baseB)
	runGit(t, w, "merge", "-q", "--no-ff", commitA, "-m", "L")
	mergeLM := runGit(t, w, "rev-parse", "HEAD")

	up2 := filepath.Join(d, "up2.git")
	runGit(t, d, "init", "-q", "--bare", up2)
	runGit(t, w, "checkout", "-q", "--detach", baseB)
	runGit(t, w, "commit", "-q", "--allow-empty", "-m", "B2")
	commitB2 := runGit(t, w, "rev-parse", "HEAD")
	runGit(t, w, "push", "-q", up2, commitB2+":refs/heads/main")

	up3 := filepath.Join(d, "up3.git")
	runGit(t, d, "init", "-q", "--bare", up3)
	runGit(t, w, "push", "-q", up3, commitA+":refs/heads/main")

	landAllow := writeAllowanceFile(t, d, "land.json", delivery.Allowance{
		GrantSHA256: "g0", Revision: 1, Mode: delivery.ModeLand,
		RefPrefix: "refs/heads/feat/", Base: "refs/heads/main", OpenedBase: baseB,
	})
	code, res, _ = invokeCLI(t,
		"--repo", w, "--remote", up, "--allowance", landAllow,
		"--reviewed", mergeLM, "--ref", "refs/heads/main", "--op-id", "op-land", "--receipts", receipts,
	)
	if code != 0 || res.Status != delivery.StatusPublished || remoteRef(t, up, "refs/heads/main") != mergeLM {
		t.Fatalf("land unmoved: code=%d res=%+v", code, res)
	}
	code, res, raw2 := invokeCLI(t,
		"--repo", w, "--remote", up2, "--allowance", landAllow,
		"--reviewed", mergeLM, "--ref", "refs/heads/main", "--op-id", "op-land-div", "--receipts", receipts,
	)
	if code != 1 || res.Status != delivery.StatusRefused || strings.Contains(raw2, `"published"`) || remoteRef(t, up2, "refs/heads/main") != commitB2 {
		t.Fatalf("land diverged: code=%d res=%+v", code, res)
	}
	code, res, raw3 := invokeCLI(t,
		"--repo", w, "--remote", up3, "--allowance", landAllow,
		"--reviewed", mergeLM, "--ref", "refs/heads/main", "--op-id", "op-land-anc", "--receipts", receipts,
	)
	if code != 1 || res.Status != delivery.StatusRefused || strings.Contains(raw3, `"published"`) || remoteRef(t, up3, "refs/heads/main") != commitA {
		t.Fatalf("land moved ancestor: code=%d res=%+v", code, res)
	}

	// 5. Preexisting side parent with authorized tree refused before write.
	runGit(t, w, "checkout", "-q", "--detach", baseB)
	runGit(t, w, "commit", "-q", "--allow-empty", "-m", "F")
	commitF := runGit(t, w, "rev-parse", "HEAD")
	smuggledT := runGit(t, w, "commit-tree", commitA+"^{tree}", "-p", commitA, "-p", commitF, "-m", "T")
	preAllow := writeAllowanceFile(t, d, "pre.json", delivery.Allowance{
		GrantSHA256: "g0", Revision: 1, Mode: delivery.ModePropose,
		RefPrefix: "refs/heads/feat/", Base: "refs/heads/main", OpenedBase: baseB,
		Preexisting: []string{commitF},
	})
	code, res, _ = invokeCLI(t,
		"--repo", w, "--remote", up, "--allowance", preAllow,
		"--reviewed", smuggledT, "--ref", "refs/heads/feat/s2", "--op-id", "op-pre", "--receipts", receipts,
	)
	if code != 1 || res.Status != delivery.StatusRefused || remoteRef(t, up, "refs/heads/feat/s2") != "" {
		t.Fatalf("preexisting side parent: code=%d res=%+v", code, res)
	}

	// 6. Unreachable remote returns failed, exit 1, never prints "published".
	missingReceipts := filepath.Join(d, "missing-r.jsonl")
	code, res, rawMissing := invokeCLI(t,
		"--repo", w, "--remote", filepath.Join(d, "missing.git"), "--allowance", proposeAllow,
		"--reviewed", commitA, "--ref", "refs/heads/feat/s1", "--op-id", "op-missing", "--receipts", missingReceipts,
	)
	if code != 1 || res.Status != delivery.StatusFailed || strings.Contains(rawMissing, `"published"`) {
		t.Fatalf("unreachable remote: code=%d res=%+v raw=%s", code, res, rawMissing)
	}
	if _, err := os.Stat(missingReceipts); !os.IsNotExist(err) {
		t.Fatalf("unreachable remote must not create receipts file, err=%v", err)
	}
}

func TestFixtureCLIBadUsageAndMalformedAllowanceEmitFailedJSON(t *testing.T) {
	d := t.TempDir()
	badJSON := filepath.Join(d, "bad.json")
	if err := os.WriteFile(badJSON, []byte(`{"grant_sha256":"g0","unknown":1}`), 0o600); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		args []string
	}{
		{"unknown flag", []string{"--bogus-flag"}},
		{"positional args", []string{"--allowance", badJSON, "extra"}},
		{"missing allowance", []string{"--repo", d, "--remote", d, "--op-id", "op1"}},
		{"missing allowance file", []string{"--allowance", filepath.Join(d, "nope.json")}},
		{"unknown field in allowance", []string{"--allowance", badJSON}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, res, raw := invokeCLI(t, tc.args...)
			if code != 1 || res.Status != delivery.StatusFailed || strings.Contains(raw, `"published"`) {
				t.Fatalf("got code=%d res=%+v raw=%s, want exit 1 + failed JSON", code, res, raw)
			}
		})
	}
}

func TestCmdCorexDoesNotRegisterFixtureOrPublishCommand(t *testing.T) {
	cmd := exec.Command("go", "list", "-f", "{{join .Imports \"\\n\"}}\n{{join .Deps \"\\n\"}}", "github.com/loaful/corex/cmd/corex")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go list cmd/corex: %v\n%s", err, string(out))
	}
	if strings.Contains(string(out), "internal/delivery/fixturecli") {
		t.Fatalf("cmd/corex must not depend on fixturecli:\n%s", string(out))
	}

	bin := filepath.Join(t.TempDir(), "corex-test")
	build := exec.Command("go", "build", "-o", bin, "github.com/loaful/corex/cmd/corex")
	if bOut, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build cmd/corex: %v\n%s", err, string(bOut))
	}
	schemaOut, err := exec.Command(bin, "schema", "--all", "--json").CombinedOutput()
	if err != nil {
		t.Fatalf("corex schema --all --json: %v\n%s", err, string(schemaOut))
	}
	var env struct {
		OK   bool `json:"ok"`
		Data struct {
			Commands []struct {
				Name string `json:"name"`
			} `json:"commands"`
		} `json:"data"`
	}
	if err := json.Unmarshal(schemaOut, &env); err != nil || !env.OK || len(env.Data.Commands) == 0 {
		t.Fatalf("parse corex schema: err=%v ok=%v count=%d raw=%s", err, env.OK, len(env.Data.Commands), string(schemaOut))
	}
	// The delivery lane's fixture is not corex's: no fixturecli or publish
	// verb is registered. The control plane's own delivery names — the human
	// queue's delivery slot (hub delivery), the publication claim (epic
	// delivery-claim), and the claim's own publication transitions (epic
	// delivery) — are corex's, and no other delivery verb is.
	controlPlane := map[string]bool{"hub delivery": true, "epic delivery-claim": true, "epic delivery": true}
	for _, c := range env.Data.Commands {
		lower := strings.ToLower(c.Name)
		if strings.Contains(lower, "fixturecli") || strings.Contains(lower, "publish") ||
			strings.Contains(lower, "delivery") && !controlPlane[lower] {
			t.Fatalf("cmd/corex must not register fixture/publish/delivery verb, found %q", c.Name)
		}
	}
}

func TestFixtureCLIBinaryMainSmoke(t *testing.T) {
	d := t.TempDir()
	bin := filepath.Join(d, "pub")
	build := exec.Command("go", "build", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build fixturecli: %v\n%s", err, string(out))
	}
	cmd := exec.Command(bin, "--bogus")
	out, err := cmd.Output()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 || !strings.Contains(string(out), `"failed"`) {
		t.Fatalf("expected exit 1 + failed JSON, err=%v out=%q", err, string(out))
	}
	cmd2 := exec.Command(bin, "--allowance", filepath.Join(d, "missing.json"))
	out2, err2 := cmd2.Output()
	if !errors.As(err2, &exitErr) || exitErr.ExitCode() != 1 || !strings.Contains(string(out2), `"failed"`) {
		t.Fatalf("expected exit 1 + failed JSON for missing allowance, err=%v out=%q", err2, string(out2))
	}
}
