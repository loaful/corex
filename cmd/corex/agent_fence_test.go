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

	"github.com/loaful/corex/internal/app"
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
	build := exec.Command("go", "build", "-ldflags", "-X github.com/loaful/corex/internal/app.FenceRoot="+fence, "-o", bin, ".")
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
	for _, l := range lines {
		if !strings.Contains(l, "exit=6") || !strings.Contains(l, `"reason":"`+app.GuardOperatorOnly+`"`) {
			t.Errorf("gate did not refuse with exit 6 guard_denied: %s", l)
		}
	}
	if _, err := os.Stat(filepath.Join(fakeXDG, "corex", "config.toml")); !os.IsNotExist(err) {
		t.Errorf("config.toml was written despite the refusal: %v", err)
	}
}

// A harness a script runtime hosts (`node …/pi`), which corex has no record
// of, is found by its argv in the real process table: it is an agent, and
// neither the user's own settings nor an amendment is its to make.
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
	if out, err := exec.Command("go", "build", "-ldflags", "-X github.com/loaful/corex/internal/app.FenceRoot="+filepath.Join(scratch, "fence"), "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	tool := filepath.Join(scratch, "tool")
	if err := os.WriteFile(tool, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	pi := filepath.Join(scratch, "pi")
	js := `const { spawnSync } = require("child_process");
const r = spawnSync(` + strconv.Quote(bin) + `, process.argv.slice(2), {
  env: ` + mustJSON(map[string]string{"PATH": "/usr/bin:/bin", "HOME": scratch, "XDG_CONFIG_HOME": filepath.Join(scratch, "xdg"), "COREX_HOME": filepath.Join(scratch, "state"), "COREX_REX": tool, "COREX_AMQ": tool}) + `,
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
	cmd = exec.Command(node, pi, "epic", "amend", "session:01a1eac4-f222-7d79-9291-9a8a86d39ec3", "--asked", "x", "--base-revision", "1", "--hub", scratch, "--json")
	out, err = cmd.CombinedOutput()
	if err == nil || cmd.ProcessState.ExitCode() != 6 || !strings.Contains(string(out), `"reason":"`+app.GuardOperatorOnly+`"`) {
		t.Errorf("node pi amending: %v %s", err, out)
	}
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}
