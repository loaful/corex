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
// registry: a binary built with its own build-time FenceRoot refuses HumanGate,
// OperatorGate, and ApproverGate when descending from a live registered agent
// process, even under `env -i` with COREX_HOME, HOME, and XDG_CONFIG_HOME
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

	agentDir := filepath.Join(fence, "corex-agents-"+strconv.Itoa(os.Getuid()))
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
		// Under an agent harness in the host environment, control may be refused by harnessProcess;
		// only assert it is not refused by our empty agent registry.
		var env struct {
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(out, &env)
		if env.Error != nil && strings.Contains(env.Error.Message, "claude-99") {
			t.Fatalf("unexpected agent fence refusal before registration: %s", out)
		}
	}

	// Run a child shell whose PID we register in the per-UID agent registry with
	// its real start time, then invoke HumanGate, OperatorGate, and ApproverGate
	// commands with env -i and empty COREX_HOME.
	results := filepath.Join(scratch, "results")
	probe := filepath.Join(scratch, "probe.sh")
	script := `#!/bin/sh
set -u
PID=$$
START=$(awk -F')' '{split($2, f, " "); print f[20]}' /proc/$PID/stat)
cat > "` + agentDir + `/$PID-$START.json" <<EOF
{"handle":"claude-99","role":"implementer","unattended":true,"process":{"pid":$PID,"start_time":$START}}
EOF

run() {
  label=$1; shift
  out=$(env -i PATH="$PATH" HOME="` + fakeHome + `" XDG_CONFIG_HOME="` + fakeXDG + `" COREX_HOME="` + emptyCorexHome + `" "$@" 2>&1)
  rc=$?
  echo "$label exit=$rc $out" >> "` + results + `"
}

run human "` + bin + `" hub add "` + markerHub + `" --json
run operator "` + bin + `" epic amend list --hub "` + fakeHome + `" --json
run approver "` + bin + `" epic amend approve am-1 --expected-sha256 ` + strings.Repeat("a", 64) + ` --json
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
		if !strings.Contains(l, "exit=6") || !strings.Contains(l, `"code":"guard_denied"`) {
			t.Errorf("gate did not refuse with exit 6 guard_denied: %s", l)
		}
	}
	if !strings.Contains(lines[0], `"reason":"`+app.GuardHumanOnly+`"`) {
		t.Errorf("human gate reason: %s", lines[0])
	}
	if _, err := os.Stat(filepath.Join(fakeXDG, "corex", "config.toml")); !os.IsNotExist(err) {
		t.Errorf("config.toml was written despite HumanGate refusal: %v", err)
	}

	// Unrecorded Node.js-hosted harness (`node .../pi`) must be refused by
	// HumanGate via /proc/<pid>/cmdline inspection, while a non-harness node
	// script (`node .../bridge.js`) is still allowed.
	if nodeBin, err := exec.LookPath("node"); err == nil {
		runNode := func(scriptName string, extraArgs ...string) (int, string) {
			t.Helper()
			jsPath := filepath.Join(scratch, scriptName)
			js := `const { spawnSync } = require("child_process");
const r = spawnSync(` + strconv.Quote(bin) + `, ` + mustJSON(extraArgs) + `, {
  env: {
    PATH: process.env.PATH,
    HOME: ` + strconv.Quote(fakeHome) + `,
    XDG_CONFIG_HOME: ` + strconv.Quote(fakeXDG) + `,
    COREX_HOME: ` + strconv.Quote(emptyCorexHome) + `,
  },
  encoding: "utf8",
});
process.stdout.write(r.stdout || "");
process.stderr.write(r.stderr || "");
process.exit(r.status === null ? 1 : r.status);
`
			if err := os.WriteFile(jsPath, []byte(js), 0o700); err != nil {
				t.Fatal(err)
			}
			c := exec.Command(nodeBin, jsPath)
			out, err := c.CombinedOutput()
			code := 0
			if err != nil {
				if ee, ok := err.(*exec.ExitError); ok {
					code = ee.ExitCode()
				} else {
					t.Fatalf("node %s: %v", scriptName, err)
				}
			}
			return code, string(out)
		}
		code, out := runNode("pi", "hub", "add", markerHub, "--json")
		if code != 6 || !strings.Contains(out, `"code":"guard_denied"`) || !strings.Contains(out, `"reason":"`+app.GuardHumanOnly+`"`) {
			t.Errorf("unrecorded node pi was not refused: exit=%d out=%s", code, out)
		}
		if _, err := os.Stat(filepath.Join(fakeXDG, "corex", "config.toml")); !os.IsNotExist(err) {
			t.Errorf("config.toml was written under node pi: %v", err)
		}
		code, out = runNode("bridge.js", "hub", "add", markerHub, "--dry-run", "--json")
		if code != 0 {
			t.Errorf("plain node bridge.js was refused: exit=%d out=%s", code, out)
		}
	}
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}
