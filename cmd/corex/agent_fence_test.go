package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/app"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// End-to-end verification of the environment-independent per-UID agent process
// registry: a binary built with its own build-time FenceRoot refuses
// every guarded command descending from a live registered agent process, even under `env -i` with COREX_HOME, HOME, and XDG_CONFIG_HOME
// redirected to empty directories, and does not write config.toml.
func TestAgentProcessFence(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the adapter")
	}
	if runtime.GOOS != "linux" {
		t.Skip("uses /proc/<pid>/stat to read shell start time")
	}
	scratch, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	fence := filepath.Join(scratch, "fence")
	bin := filepath.Join(scratch, "adapter")
	build := exec.Command("go", "build", "-ldflags", fenceFlagAt(fence), "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}

	fakeHome := filepath.Join(scratch, "fake-home")
	fakeXDG := filepath.Join(scratch, "fake-xdg")
	emptyCorexHome := filepath.Join(scratch, "empty-corex-home")
	markerHub := filepath.Join(scratch, "marker-hub")
	for _, d := range []string{fakeHome, fakeXDG, emptyCorexHome, markerHub} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	agentDir := filepath.Join(fence, "corex-fence-"+strconv.Itoa(os.Getuid()))
	if err := os.MkdirAll(agentDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// The control: outside any registered agent process, hub add --dry-run passes.
	control := exec.Command(bin, "hub", "add", markerHub, "--dry-run", "--json")
	control.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + fakeHome,
		"XDG_CONFIG_HOME=" + fakeXDG,
		"COREX_HOME=" + emptyCorexHome,
	}
	if out, err := control.CombinedOutput(); err != nil {
		t.Fatalf("refused before any registration: %v %s", err, out)
	}

	// Run a child shell whose PID we register in the per-UID agent registry with
	// its real start time, then run a change, a read, and an amendment with env -i and empty COREX_HOME.
	results := filepath.Join(scratch, "results")
	probe := filepath.Join(scratch, "probe.sh")
	script := `#!/bin/sh
set -u
PID=$$
START=$(awk -F')' '{split($2, f, " "); print f[20]}' /proc/$PID/stat)
cat > "` + agentDir + `"/agent-$PID-$START.json <<EOF
{"kind":"agent","handle":"claude-99","role":"implementer","process":{"pid":$PID,"start_time":$START}}
EOF

run() {
  label=$1; shift
  out=$(env -i PATH="$PATH" HOME="` + fakeHome + `" XDG_CONFIG_HOME="` + fakeXDG + `" COREX_HOME="` + emptyCorexHome + `" "$@" 2>&1)
  rc=$?
  echo "$label exit=$rc $out" >> "` + results + `"
}

run change "` + bin + `" hub add "` + markerHub + `" --json
run read "` + bin + `" epic amend list --hub "` + fakeHome + `" --json
run amend "` + bin + `" epic amend session:01a1eac4-f222-7d79-9291-9a8a86d39ec3 --asked x --base-revision 1 --json
`
	if err := os.WriteFile(probe, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", probe)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("probe failed: %v\n%s", err, out)
	}
	b, err := os.ReadFile(results)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 results, got:\n%s", b)
	}
	wantReasons := map[string]string{
		"change": app.GuardUserOnly,
		"read":   app.GuardOperatorOnly,
		"amend":  app.GuardOperatorOnly,
	}
	for _, l := range lines {
		label, _, _ := strings.Cut(l, " ")
		wantReason, ok := wantReasons[label]
		if !ok {
			t.Errorf("unexpected result line: %s", l)
			continue
		}
		if !strings.Contains(l, "exit=6") || !strings.Contains(l, `"code":"guard_denied"`) || !strings.Contains(l, `"reason":"`+wantReason+`"`) {
			t.Errorf("gate did not refuse %s with exit 6 guard_denied (%s): %s", label, wantReason, l)
		}
	}
	if _, err := os.Stat(filepath.Join(fakeXDG, "corex", "config.toml")); !os.IsNotExist(err) {
		t.Errorf("config.toml was written despite the refusal: %v", err)
	}
}

// A harness a script runtime hosts (`node …/pi`, or a script overwriting
// argv[0] via process.title = "pi"), which corex has no record of, is found
// by its argv in the real process table: it is an agent, so the user's own
// settings are refused (user_only) and `epic amend` only records a request
// rather than committing a one-phase revision.
func TestNodeHostedHarnessApprovesNothing(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the adapter")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("no node")
	}
	scratch, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(scratch, "adapter")
	if out, err := exec.Command("go", "build", "-ldflags", fenceFlagAt(filepath.Join(scratch, "fence")), "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	tool := filepath.Join(scratch, "tool")
	if err := os.WriteFile(tool, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	stateDir := filepath.Join(scratch, "state")
	const session = "session:01a1eac4-f222-7d79-9291-9a8a86d39ec3"
	const srv = "unix:///t.sock"
	st := store.Store{P: store.Paths{Home: stateDir}}
	now := time.Now().UTC()
	hubKey := core.NewHubKey(srv, scratch)
	if err := st.PutSessionPolicy(store.SessionPolicy{Kind: store.PolicyEpic, SessionID: session, Server: srv, LeadRole: "implementer", LeadHandle: "claude-01", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutEpicLifecycle(store.EpicLifecycle{SessionID: session, Server: srv, Hub: hubKey, State: store.EpicOpened, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutLink(core.Link{Hub: hubKey, Personal: core.SessionKey{Server: srv, SessionID: "session:hub"}, Epic: core.SessionKey{Server: srv, SessionID: session}, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.PutGrant(store.Grant{SessionID: session, Asked: "run it", RelayedBy: "user", RelayedAt: now}); err != nil {
		t.Fatal(err)
	}

	childEnv := map[string]string{
		"PATH":             "/usr/bin:/bin",
		"HOME":             scratch,
		"XDG_CONFIG_HOME":  filepath.Join(scratch, "xdg"),
		"COREX_HOME":       stateDir,
		"COREX_REX":        tool,
		"COREX_AMQ":        tool,
		"COREX_NO_DESKTOP": "1",
	}
	// Bare-user control: with ancestry bounded at this test binary, a direct
	// child runs as the user even when `go test` runs inside an agent harness.
	control := exec.Command(bin, "hub", "add", scratch, "--dry-run", "--json")
	control.Env = []string{
		"PATH=/usr/bin:/bin",
		"HOME=" + scratch,
		"XDG_CONFIG_HOME=" + filepath.Join(scratch, "xdg"),
		"COREX_HOME=" + stateDir,
		"COREX_REX=" + tool,
		"COREX_AMQ=" + tool,
		"COREX_NO_DESKTOP=1",
	}
	if out, err := control.CombinedOutput(); err != nil {
		t.Fatalf("bare-user control failed: %v %s", err, out)
	}

	parseAmend := func(label string, out []byte, err error) (mode string, rev int) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v %s", label, err, out)
		}
		var env struct {
			OK   bool `json:"ok"`
			Data struct {
				Mode     string `json:"mode"`
				Revision int    `json:"revision"`
			} `json:"data"`
		}
		if uerr := json.Unmarshal(out, &env); uerr != nil || !env.OK {
			t.Fatalf("%s: bad envelope %v: %s", label, uerr, out)
		}
		return env.Data.Mode, env.Data.Revision
	}

	pi := filepath.Join(scratch, "pi")
	js := `const { spawnSync } = require("child_process");
const r = spawnSync(` + strconv.Quote(bin) + `, process.argv.slice(2), {
  env: ` + mustJSON(childEnv) + `,
  encoding: "utf8",
});
process.stdout.write((r.stdout || "") + (r.stderr || ""));
process.exit(r.status === null ? 1 : r.status);
`
	if err := os.WriteFile(pi, []byte(js), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(node, pi, "hub", "add", scratch, "--dry-run", "--json")
	out, err := cmd.CombinedOutput()
	if err == nil || cmd.ProcessState.ExitCode() != 6 || !strings.Contains(string(out), `"reason":"`+app.GuardUserOnly+`"`) {
		t.Errorf("node pi changing a setting: %v %s", err, out)
	}
	cmd = exec.Command(node, pi, "epic", "amend", session, "--asked", "x", "--base-revision", "1", "--hub", scratch, "--op-id", "op-node-pi", "--json")
	out, err = cmd.CombinedOutput()
	if mode, rev := parseAmend("node pi amending", out, err); mode != app.AmendRequested || rev != 0 {
		t.Errorf("node pi amending: mode=%q rev=%d, want request/0 (%s)", mode, rev, out)
	}
	if c, _, err := st.GrantChain(session); err != nil || c.Head().Revision != 1 {
		t.Fatalf("grant chain after node pi request: %+v %v", c, err)
	}

	// A Node.js script with an unrelated basename that overwrites argv[0] via
	// process.title = "pi" is detected as pi (refused user_only, amend only
	// asks), whereas setting process.title = "worker" remains the bare user.
	runner := filepath.Join(scratch, "runner.js")
	titleJS := `const { spawnSync } = require("child_process");
process.title = process.argv[2];
const r = spawnSync(` + strconv.Quote(bin) + `, process.argv.slice(3), {
  env: ` + mustJSON(childEnv) + `,
  encoding: "utf8",
});
process.stdout.write((r.stdout || "") + (r.stderr || ""));
process.exit(r.status === null ? 1 : r.status);
`
	if err := os.WriteFile(runner, []byte(titleJS), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd = exec.Command(node, runner, "pi", "hub", "add", scratch, "--dry-run", "--json")
	out, err = cmd.CombinedOutput()
	if err == nil || cmd.ProcessState.ExitCode() != 6 || !strings.Contains(string(out), `"reason":"`+app.GuardUserOnly+`"`) {
		t.Errorf("node process.title=pi changing a setting: %v %s", err, out)
	}
	cmd = exec.Command(node, runner, "pi", "epic", "amend", session, "--asked", "y", "--base-revision", "1", "--hub", scratch, "--op-id", "op-title-pi", "--json")
	out, err = cmd.CombinedOutput()
	if mode, rev := parseAmend("node process.title=pi amending", out, err); mode != app.AmendRequested || rev != 0 {
		t.Errorf("node process.title=pi amending: mode=%q rev=%d, want request/0 (%s)", mode, rev, out)
	}
	if c, _, err := st.GrantChain(session); err != nil || c.Head().Revision != 1 {
		t.Fatalf("grant chain after process.title=pi request: %+v %v", c, err)
	}
	cmd = exec.Command(node, runner, "worker", "hub", "add", scratch, "--dry-run", "--json")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("node process.title=worker changing a setting: %v %s", err, out)
	}
	cmd = exec.Command(node, runner, "queue worker for /tmp/pi", "hub", "add", scratch, "--dry-run", "--json")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("node process.title='queue worker for /tmp/pi' changing a setting: %v %s", err, out)
	}
	cmd = exec.Command(node, runner, "worker", "epic", "amend", session, "--asked", "z", "--base-revision", "1", "--hub", scratch, "--op-id", "op-title-worker", "--dry-run", "--json")
	out, err = cmd.CombinedOutput()
	if mode, rev := parseAmend("node process.title=worker amending dry-run", out, err); mode != app.AmendCommitted || rev != 2 {
		t.Errorf("node process.title=worker amending: mode=%q rev=%d, want committed/2 (%s)", mode, rev, out)
	}
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}
