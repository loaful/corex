package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/loaful/corex/internal/install"
)

// End-to-end test of `corex install status` (real built `corex` binary in an
// isolated temp home) plus `install.Setup` legacy cleanup and `installResult`
// rendering. `install setup` itself is GuardHuman (refused under any agent
// harness process tree), so cleanup is driven through install.Setup directly
// and then re-observed through the built `corex install status` binary.
func TestInstallCLILegacyStatusAndSetupCleanup(t *testing.T) {
	work := t.TempDir()
	bin := filepath.Join(work, "corex")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build corex: %v\n%s", err, out)
	}
	home := filepath.Join(work, "home")
	claudeDir := filepath.Join(home, ".claude")
	codexDir := filepath.Join(home, ".codex")
	agyDir := filepath.Join(home, ".gemini", "config")
	agyCLIDir := filepath.Join(home, ".gemini", "antigravity-cli")
	piDir := filepath.Join(home, ".pi", "agent")
	for _, d := range []string{claudeDir, codexDir, agyDir, agyCLIDir, filepath.Join(piDir, "extensions")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	oldBin := "/opt/homebrew/opt/rex-amq-adapter/bin/rex-amq-adapter"
	write := func(p, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(claudeDir, "skills", "rex-amq-adapter", "SKILL.md"), "---\nname: rex-amq-adapter\nmetadata:\n  rex-amq-adapter-stub: \"1\"\n---\n")
	write(filepath.Join(claudeDir, "settings.json"), `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"'`+oldBin+`' hook stop --agent claude 2>/dev/null || true","timeout":3}]}]}}`+"\n")
	write(filepath.Join(agyCLIDir, "settings.json"), `{"title":{"type":"command","command":"'`+oldBin+`' __internal pane-title --agent agy"}}`+"\n")
	write(filepath.Join(piDir, "extensions", "rex-amq-adapter.js"), "// rex-amq-adapter-extension: 1\nconst BIN = \"/old\";\n")

	env := []string{
		"HOME=" + home,
		"PATH=/usr/bin:/bin",
		"COREX_HOME=" + filepath.Join(work, "state"),
		"XDG_CONFIG_HOME=" + filepath.Join(home, ".config"),
		"XDG_STATE_HOME=" + filepath.Join(home, ".local", "state"),
		"CLAUDE_CONFIG_DIR=" + claudeDir,
		"CODEX_HOME=" + codexDir,
		"PI_CODING_AGENT_DIR=" + piDir,
		"REX_SERVER=unix:///nonexistent/rex.sock",
	}
	runCLI := func(args ...string) (int, string, string) {
		t.Helper()
		cmd := exec.Command(bin, args...)
		cmd.Env = env
		cmd.Dir = work
		var outb, errb bytes.Buffer
		cmd.Stdout, cmd.Stderr = &outb, &errb
		_ = cmd.Run()
		return cmd.ProcessState.ExitCode(), outb.String(), errb.String()
	}

	// 1. Real `corex install status --json` reports legacy items and includes the legacy note.
	code, stdout, stderr := runCLI("install", "status", "--json")
	if code != 0 || stderr != "" {
		t.Fatalf("install status --json: exit %d stdout=%s stderr=%s", code, stdout, stderr)
	}
	var statusEnv struct {
		OK   bool `json:"ok"`
		Data struct {
			Items []struct {
				Kind  string `json:"kind"`
				Path  string `json:"path"`
				State string `json:"state"`
			} `json:"items"`
			Notes []string `json:"notes"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &statusEnv); err != nil || !statusEnv.OK {
		t.Fatalf("unmarshal status: %v %s", err, stdout)
	}
	legacyCount := 0
	for _, it := range statusEnv.Data.Items {
		if it.State == "legacy" {
			legacyCount++
		}
	}
	if legacyCount != 4 {
		t.Fatalf("status --json legacy count = %d, want 4: %s", legacyCount, stdout)
	}
	if !strings.Contains(strings.Join(statusEnv.Data.Notes, "\n"), "Legacy rex-amq-adapter artifacts remain") {
		t.Fatalf("status --json missing legacy summary note: %v", statusEnv.Data.Notes)
	}

	// 2. Real `corex install status --text` prints legacy entries and setup guidance.
	code, textOut, _ := runCLI("install", "status", "--text")
	if code != 0 || !strings.Contains(textOut, "legacy") || !strings.Contains(textOut, "corex install setup") {
		t.Fatalf("install status --text: exit %d\n%s", code, textOut)
	}

	// 3. Run install.Setup against the same isolated home and check CLI text rendering.
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", claudeDir)
	t.Setenv("CODEX_HOME", codexDir)
	t.Setenv("PI_CODING_AGENT_DIR", piDir)
	agents, err := install.Agents(nil)
	if err != nil {
		t.Fatal(err)
	}
	realBin, err := filepath.EvalSymlinks(bin)
	if err != nil {
		t.Fatal(err)
	}
	items, err := install.Setup(agents, install.Options{SelfBin: realBin})
	if err != nil {
		t.Fatalf("install.Setup: %v", err)
	}
	var setupBuf bytes.Buffer
	res := installResult{Binary: realBin, Items: items, Notes: setupNotes(agents, items), verb: "setup"}
	if err := res.text(&setupBuf); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(setupBuf.String(), "removed legacy rex-amq-adapter") {
		t.Fatalf("setup text output missing legacy removal notes:\n%s", setupBuf.String())
	}

	// 4. Real `corex install status --json` afterwards reports zero legacy items and no legacy note.
	code, afterOut, afterErr := runCLI("install", "status", "--json")
	if code != 0 || afterErr != "" {
		t.Fatalf("post-setup status --json: exit %d stdout=%s stderr=%s", code, afterOut, afterErr)
	}
	if strings.Contains(afterOut, `"state":"legacy"`) || strings.Contains(afterOut, "Legacy rex-amq-adapter artifacts remain") {
		t.Fatalf("legacy artifacts survived setup:\n%s", afterOut)
	}
}

func buildCorexBin(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "corex")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build corex: %v\n%s", err, out)
	}
	return bin
}

func TestInstallStatusStateVersionAndLegacyDirs(t *testing.T) {
	bin := buildCorexBin(t)
	home := isolate(t)
	stateDir := os.Getenv("COREX_HOME")
	xdgConfig := os.Getenv("XDG_CONFIG_HOME")

	// 1. Populated state directory without state-version.json reports "missing".
	if err := os.MkdirAll(filepath.Join(stateDir, "identities"), 0o700); err != nil {
		t.Fatal(err)
	}
	// Create leftover rex-amq-adapter config and state directories.
	legacyCfg := filepath.Join(xdgConfig, "rex-amq-adapter")
	legacyState := filepath.Join(home, ".local", "state", "rex-amq-adapter")
	for _, d := range []string{legacyCfg, legacyState} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	runStatus := func(args ...string) (int, string, string) {
		t.Helper()
		cmd := exec.Command(bin, args...)
		cmd.Env = []string{
			"HOME=" + home,
			"PATH=/usr/bin:/bin",
			"COREX_HOME=" + stateDir,
			"XDG_CONFIG_HOME=" + xdgConfig,
			"CLAUDE_CONFIG_DIR=" + filepath.Join(home, ".claude"),
			"CODEX_HOME=" + filepath.Join(home, ".codex"),
			"PI_CODING_AGENT_DIR=" + filepath.Join(home, ".pi", "agent"),
		}
		var outb, errb bytes.Buffer
		cmd.Stdout, cmd.Stderr = &outb, &errb
		_ = cmd.Run()
		return cmd.ProcessState.ExitCode(), outb.String(), errb.String()
	}

	code, stdout, stderr := runStatus("install", "status", "--json")
	if code != 0 || stderr != "" {
		t.Fatalf("install status --json: exit %d stdout=%s stderr=%s", code, stdout, stderr)
	}
	var env struct {
		OK   bool `json:"ok"`
		Data struct {
			StateVersion struct {
				Status   string `json:"status"`
				Found    int    `json:"found"`
				Expected int    `json:"expected"`
			} `json:"state_version"`
			LegacyDirs []struct {
				Kind string `json:"kind"`
				Path string `json:"path"`
			} `json:"legacy_dirs"`
			Notes []string `json:"notes"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &env); err != nil || !env.OK {
		t.Fatalf("unmarshal: %v %s", err, stdout)
	}
	res := env.Data
	if res.StateVersion.Status != "missing" {
		t.Fatalf("state_version = %+v, want status=missing", res.StateVersion)
	}
	if len(res.LegacyDirs) != 2 {
		t.Fatalf("legacy_dirs = %+v, want 2 entries", res.LegacyDirs)
	}
	joinedNotes := strings.Join(res.Notes, "\n")
	if !strings.Contains(joinedNotes, "corex install reset") {
		t.Fatalf("missing install reset note:\n%s", joinedNotes)
	}
	if !strings.Contains(joinedNotes, legacyCfg) || !strings.Contains(joinedNotes, legacyState) {
		t.Fatalf("missing legacy dir notes:\n%s", joinedNotes)
	}

	// 2. Outdated state-version.json reports "mismatch".
	if err := os.WriteFile(filepath.Join(stateDir, "state-version.json"), []byte(`{"version":999}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr = runStatus("install", "status", "--json")
	if code != 0 || stderr != "" {
		t.Fatalf("install status mismatch: exit %d stdout=%s stderr=%s", code, stdout, stderr)
	}
	if err := json.Unmarshal([]byte(stdout), &env); err != nil || !env.OK {
		t.Fatalf("unmarshal mismatch: %v %s", err, stdout)
	}
	if env.Data.StateVersion.Status != "mismatch" || env.Data.StateVersion.Found != 999 {
		t.Fatalf("state_version = %+v, want mismatch found=999", env.Data.StateVersion)
	}
}

func TestInstallResetDryRunRetiresWakersAndPreservesTrust(t *testing.T) {
	bin := buildCorexBin(t)
	home := isolate(t)
	asTheUser(t)
	stateDir := os.Getenv("COREX_HOME")
	xdgConfig := os.Getenv("XDG_CONFIG_HOME")
	corexCfg := filepath.Join(xdgConfig, "corex")

	// Seed persistent config in XDG_CONFIG_HOME/corex.
	if err := os.MkdirAll(corexCfg, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgFile := filepath.Join(corexCfg, "config.toml")
	if err := os.WriteFile(cfgFile, []byte("hub_dirs = [\"/tmp/hub\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Seed a project with a legacy trust.json in COREX_HOME (pre-migration).
	proj, _ := filepath.EvalSymlinks(t.TempDir())
	if err := os.MkdirAll(filepath.Join(proj, ".pi"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proj, ".pi", "settings.json"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	legacyTrust := `{"grants":[{"root":"` + proj + `","source":"explicit","at":"2026-12-01T00:00:00Z"}],"roots":[{"path":"` + filepath.Dir(proj) + `","at":"2026-12-01T00:00:00Z"}]}` + "\n"
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "trust.json"), []byte(legacyTrust), 0o600); err != nil {
		t.Fatal(err)
	}

	// Seed disposable runtime state and a handle under amq-root/agents/claude-01.
	root := filepath.Join(stateDir, "amq-root")
	agentDir := filepath.Join(root, "agents", "claude-01")
	if err := os.MkdirAll(agentDir, 0o700); err != nil {
		t.Fatal(err)
	}
	targetJSON := `{"inject_via":"/usr/local/bin/inject","inject_args":["inject","claude-01","` + root + `"],"retry_until":"injected"}`
	if err := os.WriteFile(filepath.Join(agentDir, ".wake.target"), []byte(targetJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(stateDir, "identities"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "identities", "claude-01.json"), []byte(`{"handle":"claude-01","kind":"claude"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Fake amq binary that reports a live waker on `wake check` and logs `wake retire`.
	retiredLog := filepath.Join(t.TempDir(), "retired.log")
	fakeAmq := filepath.Join(t.TempDir(), "amq")
	script := `#!/bin/sh
if [ "$1" = "--no-update-check" ]; then shift; fi
if [ "$1" = "wake" ] && [ "$2" = "check" ]; then
  echo '{"schema":2,"wake":{"status":"valid","live":true,"pid":4242,"generation":"gen-1","target_digest":"dig-1"},"image":{"status":"current"}}'
  exit 0
fi
if [ "$1" = "wake" ] && [ "$2" = "retire" ]; then
  echo "$@" >> "` + retiredLog + `"
  echo '{"status":"retired"}'
  exit 0
fi
exit 1
`
	if err := os.WriteFile(fakeAmq, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COREX_AMQ", fakeAmq)

	// 1. --dry-run lists active waker and state entries, warns about unread mail, and modifies nothing.
	code, env := machine(t, "install", "reset", "--dry-run")
	if code != 0 {
		t.Fatalf("install reset --dry-run: exit %d %s", code, env.Data)
	}
	var dryRes struct {
		DryRun bool `json:"dry_run"`
		Wakers []struct {
			Handle string `json:"handle"`
			Action string `json:"action"`
			Live   bool   `json:"live"`
			PID    int    `json:"pid"`
		} `json:"wakers"`
		Removed  []string `json:"removed"`
		Warnings []string `json:"warnings"`
	}
	if err := json.Unmarshal(env.Data, &dryRes); err != nil {
		t.Fatalf("unmarshal dry-run: %v %s", err, env.Data)
	}
	if !dryRes.DryRun || len(dryRes.Wakers) != 1 || dryRes.Wakers[0].Handle != "claude-01" || dryRes.Wakers[0].Action != "would_retire" {
		t.Fatalf("unexpected dry-run wakers: %+v", dryRes)
	}
	if len(dryRes.Removed) < 3 {
		t.Fatalf("expected disposable entries listed in dry-run, got %v", dryRes.Removed)
	}
	if !strings.Contains(strings.ToLower(strings.Join(dryRes.Warnings, "\n")), "unread mail") {
		t.Fatalf("dry-run missing unread mail warning: %v", dryRes.Warnings)
	}
	if _, err := os.Stat(retiredLog); err == nil {
		t.Fatal("dry-run must not call amq wake retire")
	}
	if _, err := os.Stat(filepath.Join(stateDir, "identities", "claude-01.json")); err != nil {
		t.Fatal("dry-run must not delete runtime state")
	}
	if _, err := os.Stat(filepath.Join(corexCfg, "trust.json")); err == nil {
		t.Fatal("dry-run must not migrate trust.json")
	}

	// 2. Real `corex install reset` retires waker, clears stateDir, stamps schema version,
	//    migrates trust.json, and preserves XDG config.
	code, env = machine(t, "install", "reset")
	if code != 0 {
		t.Fatalf("install reset: exit %d %s", code, env.Data)
	}
	var resetRes struct {
		DryRun        bool `json:"dry_run"`
		MigratedTrust bool `json:"migrated_trust"`
		Wakers        []struct {
			Handle string `json:"handle"`
			Action string `json:"action"`
		} `json:"wakers"`
		StateVersion int `json:"state_version"`
	}
	if err := json.Unmarshal(env.Data, &resetRes); err != nil {
		t.Fatalf("unmarshal reset: %v %s", err, env.Data)
	}
	if resetRes.DryRun || !resetRes.MigratedTrust || len(resetRes.Wakers) != 1 || resetRes.Wakers[0].Action != "retired" {
		t.Fatalf("unexpected reset result: %+v", resetRes)
	}
	if b, err := os.ReadFile(retiredLog); err != nil || !strings.Contains(string(b), "claude-01") {
		t.Fatalf("expected claude-01 retired, log=%q err=%v", string(b), err)
	}
	// Only state-version.json should remain in stateDir.
	entries, err := os.ReadDir(stateDir)
	if err != nil || len(entries) != 1 || entries[0].Name() != "state-version.json" {
		t.Fatalf("stateDir entries after reset = %v err=%v, want only state-version.json", entries, err)
	}
	// XDG config and migrated trust.json are preserved.
	if _, err := os.Stat(cfgFile); err != nil {
		t.Fatalf("config.toml was removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(corexCfg, "trust.json")); err != nil {
		t.Fatalf("trust.json was not migrated to XDG config: %v", err)
	}
	// Antigravity and Pi grants remain active via `corex trust check`.
	code, env = machine(t, "trust", "check", proj)
	if code != 0 {
		t.Fatalf("trust check after reset: exit %d %s", code, env.Data)
	}
	var checkRes struct {
		Verdicts []struct {
			Harness string `json:"harness"`
			Trusted bool   `json:"trusted"`
		} `json:"verdicts"`
	}
	if err := json.Unmarshal(env.Data, &checkRes); err != nil {
		t.Fatal(err)
	}
	for _, v := range checkRes.Verdicts {
		if (v.Harness == "agy" || v.Harness == "pi") && !v.Trusted {
			t.Fatalf("harness %s lost trust after reset: %+v", v.Harness, checkRes.Verdicts)
		}
	}

	// 3. `corex install status` now reports state_version status "current".
	stCmd := exec.Command(bin, "install", "status", "--json")
	stCmd.Env = []string{
		"HOME=" + home,
		"PATH=/usr/bin:/bin",
		"COREX_HOME=" + stateDir,
		"XDG_CONFIG_HOME=" + xdgConfig,
		"CLAUDE_CONFIG_DIR=" + filepath.Join(home, ".claude"),
		"CODEX_HOME=" + filepath.Join(home, ".codex"),
		"PI_CODING_AGENT_DIR=" + filepath.Join(home, ".pi", "agent"),
	}
	stOut, stErr := stCmd.CombinedOutput()
	if stErr != nil {
		t.Fatalf("post-reset install status: %v\n%s", stErr, stOut)
	}
	var stEnv struct {
		OK   bool `json:"ok"`
		Data struct {
			StateVersion struct {
				Status string `json:"status"`
			} `json:"state_version"`
		} `json:"data"`
	}
	if err := json.Unmarshal(stOut, &stEnv); err != nil || !stEnv.OK || stEnv.Data.StateVersion.Status != "current" {
		t.Fatalf("post-reset state_version = %+v err=%v raw=%s, want current", stEnv.Data.StateVersion, err, stOut)
	}

	// 4. GuardHuman refuses unattended/agent invocations with exit 6 (guard_denied).
	unattendedCmd := exec.Command(bin, "install", "reset", "--json")
	unattendedCmd.Env = []string{
		"HOME=" + home,
		"PATH=/usr/bin:/bin",
		"COREX_HOME=" + stateDir,
		"XDG_CONFIG_HOME=" + xdgConfig,
		"ME_UNATTENDED=1",
	}
	var uOut bytes.Buffer
	unattendedCmd.Stdout = &uOut
	_ = unattendedCmd.Run()
	uCode := unattendedCmd.ProcessState.ExitCode()
	var uEnv struct {
		OK    bool `json:"ok"`
		Error *struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(uOut.Bytes(), &uEnv); err != nil || uCode != 6 || uEnv.OK || uEnv.Error == nil || uEnv.Error.Code != "guard_denied" {
		t.Fatalf("unattended install reset = exit %d body=%s, want 6 guard_denied", uCode, uOut.String())
	}
}

func TestInstallResetRefusesNestedOrIndeterminableDirs(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, work string) (stateDir, xdgConfig, configDir string)
	}{
		{
			name: "config nested directly inside state",
			setup: func(t *testing.T, work string) (string, string, string) {
				stateDir := filepath.Join(work, "state")
				xdgConfig := filepath.Join(stateDir, "xdg")
				return stateDir, xdgConfig, filepath.Join(xdgConfig, "corex")
			},
		},
		{
			name: "config nested inside state via symlink",
			setup: func(t *testing.T, work string) (string, string, string) {
				stateDir := filepath.Join(work, "state")
				target := filepath.Join(stateDir, "nested-cfg")
				if err := os.MkdirAll(target, 0o700); err != nil {
					t.Fatal(err)
				}
				link := filepath.Join(work, "xdg-link")
				if err := os.Symlink(target, link); err != nil {
					t.Fatal(err)
				}
				return stateDir, link, filepath.Join(link, "corex")
			},
		},
		{
			name: "state nested inside config",
			setup: func(t *testing.T, work string) (string, string, string) {
				xdgConfig := filepath.Join(work, "xdg")
				configDir := filepath.Join(xdgConfig, "corex")
				stateDir := filepath.Join(configDir, "state")
				return stateDir, xdgConfig, configDir
			},
		},
		{
			name: "indeterminable config via dangling symlink",
			setup: func(t *testing.T, work string) (string, string, string) {
				stateDir := filepath.Join(work, "state")
				broken := filepath.Join(work, "broken-xdg")
				if err := os.Symlink(filepath.Join(work, "does-not-exist"), broken); err != nil {
					t.Fatal(err)
				}
				return stateDir, broken, ""
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isolate(t)
			asTheUser(t)
			work := t.TempDir()
			stateDir, xdgConfig, configDir := tc.setup(t, work)

			// Seed a live handle, runtime state, and legacy trust.json in stateDir.
			agentDir := filepath.Join(stateDir, "amq-root", "agents", "claude-01")
			if err := os.MkdirAll(agentDir, 0o700); err != nil {
				t.Fatal(err)
			}
			idFile := filepath.Join(stateDir, "identities", "claude-01.json")
			if err := os.MkdirAll(filepath.Dir(idFile), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(idFile, []byte("{}\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			legacyTrust := filepath.Join(stateDir, "trust.json")
			if err := os.WriteFile(legacyTrust, []byte(`{"grants":[],"roots":[]}`+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			var cfgFile string
			if configDir != "" {
				if err := os.MkdirAll(configDir, 0o700); err != nil {
					t.Fatal(err)
				}
				cfgFile = filepath.Join(configDir, "config.toml")
				if err := os.WriteFile(cfgFile, []byte("hub_dirs = [\"/tmp/hub\"]\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			// Fake amq binary that logs any invocation — must never be called when validation aborts.
			amqLog := filepath.Join(work, "amq.log")
			fakeAmq := filepath.Join(work, "amq")
			script := `#!/bin/sh
echo "$@" >> "` + amqLog + `"
exit 0
`
			if err := os.WriteFile(fakeAmq, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("COREX_HOME", stateDir)
			t.Setenv("XDG_CONFIG_HOME", xdgConfig)
			t.Setenv("COREX_AMQ", fakeAmq)

			for _, args := range [][]string{{"install", "reset", "--dry-run"}, {"install", "reset"}} {
				code, env := machine(t, args...)
				if code == 0 || env.OK {
					t.Fatalf("%v unexpectedly succeeded: code=%d data=%s", args, code, env.Data)
				}
			}
			if _, err := os.Stat(amqLog); err == nil {
				t.Fatal("amq was invoked despite invalid directory containment")
			}
			if _, err := os.Stat(idFile); err != nil {
				t.Fatalf("runtime state was modified despite abort: %v", err)
			}
			if _, err := os.Stat(legacyTrust); err != nil {
				t.Fatalf("legacy trust.json was removed despite abort: %v", err)
			}
			if cfgFile != "" {
				if _, err := os.Stat(cfgFile); err != nil {
					t.Fatalf("config.toml was removed despite abort: %v", err)
				}
			}
		})
	}
}

func TestInstallResetPreservesUnrecognizedFiles(t *testing.T) {
	isolate(t)
	asTheUser(t)
	stateDir := os.Getenv("COREX_HOME")
	xdgConfig := os.Getenv("XDG_CONFIG_HOME")
	corexCfg := filepath.Join(xdgConfig, "corex")

	// Seed known corex runtime entries.
	knownRuntime := map[string]string{
		filepath.Join("identities", "claude-01.json"): `{"handle":"claude-01","kind":"claude"}` + "\n",
		filepath.Join("logs", "trust.log"):            "runtime\n",
		"lifecycle.lock":                              "",
	}
	for rel, body := range knownRuntime {
		p := filepath.Join(stateDir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(stateDir, "trust.json"), []byte(`{"grants":[],"roots":[]}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Seed unrelated user files and directories inside stateDir.
	unrelatedFile := filepath.Join(stateDir, "user-notes.txt")
	if err := os.WriteFile(unrelatedFile, []byte("do not delete\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	unrelatedDirFile := filepath.Join(stateDir, "custom-dir", "keep.txt")
	if err := os.MkdirAll(filepath.Dir(unrelatedDirFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unrelatedDirFile, []byte("keep me\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Dry-run preview excludes unrelated entries from removed and lists them in skipped.
	code, env := machine(t, "install", "reset", "--dry-run")
	if code != 0 {
		t.Fatalf("install reset --dry-run: exit %d %s", code, env.Data)
	}
	var dryRes struct {
		Removed []string `json:"removed"`
		Skipped []string `json:"skipped"`
		Notes   []string `json:"notes"`
	}
	if err := json.Unmarshal(env.Data, &dryRes); err != nil {
		t.Fatalf("unmarshal dry-run: %v %s", err, env.Data)
	}
	for _, name := range dryRes.Removed {
		if name == "user-notes.txt" || name == "custom-dir" {
			t.Fatalf("dry-run listed unrecognized entry %q in removed: %v", name, dryRes.Removed)
		}
	}
	if strings.Join(dryRes.Skipped, ",") != "custom-dir,user-notes.txt" {
		t.Fatalf("dry-run skipped = %v, want [custom-dir user-notes.txt]", dryRes.Skipped)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "identities", "claude-01.json")); err != nil {
		t.Fatal("dry-run must not delete runtime entries")
	}

	// 2. Real reset removes only known runtime entries and preserves unrecognized files.
	code, env = machine(t, "install", "reset")
	if code != 0 {
		t.Fatalf("install reset: exit %d %s", code, env.Data)
	}
	var resetRes struct {
		MigratedTrust bool     `json:"migrated_trust"`
		Removed       []string `json:"removed"`
		Skipped       []string `json:"skipped"`
	}
	if err := json.Unmarshal(env.Data, &resetRes); err != nil {
		t.Fatalf("unmarshal reset: %v %s", err, env.Data)
	}
	if !resetRes.MigratedTrust {
		t.Fatalf("expected legacy trust.json to be migrated: %+v", resetRes)
	}
	if strings.Join(resetRes.Skipped, ",") != "custom-dir,user-notes.txt" {
		t.Fatalf("reset skipped = %v, want [custom-dir user-notes.txt]", resetRes.Skipped)
	}
	// Owned runtime entries were removed.
	for _, rel := range []string{"identities", "logs", "lifecycle.lock", "trust.json"} {
		if _, err := os.Stat(filepath.Join(stateDir, rel)); !os.IsNotExist(err) {
			t.Fatalf("expected owned runtime entry %q to be removed, stat err=%v", rel, err)
		}
	}
	// Migrated trust.json and state-version.json exist.
	if _, err := os.Stat(filepath.Join(corexCfg, "trust.json")); err != nil {
		t.Fatalf("migrated trust.json missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "state-version.json")); err != nil {
		t.Fatalf("state-version.json missing: %v", err)
	}
	// Unrelated files survive completely intact.
	if b, err := os.ReadFile(unrelatedFile); err != nil || string(b) != "do not delete\n" {
		t.Fatalf("unrelated file altered or removed: %q err=%v", string(b), err)
	}
	if b, err := os.ReadFile(unrelatedDirFile); err != nil || string(b) != "keep me\n" {
		t.Fatalf("unrelated dir file altered or removed: %q err=%v", string(b), err)
	}
}

func TestInstallResetPreservesUnrelatedFilesInsideKnownDirs(t *testing.T) {
	t.Run("mixed corex and unrelated files under bin cache logs identities", func(t *testing.T) {
		isolate(t)
		asTheUser(t)
		stateDir := os.Getenv("COREX_HOME")

		// Seed Corex-owned files inside generic and runtime directory names.
		blobName := strings.Repeat("a", 64) + ".txt"
		corexFiles := map[string]string{
			filepath.Join("bin", "inject"):                             "#!/bin/sh\n# Written by corex: amq wake runs this to deliver a doorbell.\nexec /usr/local/bin/corex \"$@\"\n",
			filepath.Join("cache", "blobs", blobName):                  "cached message body\n",
			filepath.Join("logs", "hooks.log"):                         "hook line\n",
			filepath.Join("logs", "trust.log"):                         "trust line\n",
			filepath.Join("logs", "claude-01.log"):                     "waker line\n",
			filepath.Join("logs", "watch-session_1.log"):               "watch line\n",
			filepath.Join("logs", "crash-20261215T000000.000000Z.txt"): "time: 2026-12-15T00:00:00Z\nversion: v0.1.0\nverb: status\ntrace_id: tr1\npanic: boom\n\nstack\n",
			filepath.Join("identities", "claude-01.json"):              `{"handle":"claude-01","kind":"claude"}` + "\n",
			filepath.Join("tabs", "window_1.json"):                     `{"window_id":"window:1","session_id":"session:1","mode":"auto","last_label":"claude-01"}` + "\n",
		}
		for rel, body := range corexFiles {
			p := filepath.Join(stateDir, rel)
			if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		// Seed unrelated files and subdirectories inside those same known directory names.
		unrelated := map[string]string{
			filepath.Join("bin", "other-tool"):          "#!/bin/sh\necho other\n",
			filepath.Join("cache", "blobs", "keep.txt"): "not a sha256 blob\n",
			filepath.Join("cache", "other-app", "d.db"): "other cache\n",
			filepath.Join("logs", "other-app.log"):      "other tool log\n",
			filepath.Join("logs", "archive", "old.log"): "archived log\n",
			filepath.Join("identities", "keep.txt"):     "unrelated note\n",
		}
		for rel, body := range unrelated {
			p := filepath.Join(stateDir, rel)
			if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		wantSkipped := []string{
			"bin/other-tool",
			"cache/blobs/keep.txt",
			"cache/other-app",
			"identities/keep.txt",
			"logs/archive",
			"logs/other-app.log",
		}

		// 1. Dry-run preview must list only Corex-owned files in removed, report
		//    unrelated nested entries in skipped, and leave all files untouched.
		code, env := machine(t, "install", "reset", "--dry-run")
		if code != 0 {
			t.Fatalf("install reset --dry-run: exit %d %s", code, env.Data)
		}
		var dryRes struct {
			Removed []string `json:"removed"`
			Skipped []string `json:"skipped"`
		}
		if err := json.Unmarshal(env.Data, &dryRes); err != nil {
			t.Fatalf("unmarshal dry-run: %v %s", err, env.Data)
		}
		if strings.Join(dryRes.Skipped, ",") != strings.Join(wantSkipped, ",") {
			t.Fatalf("dry-run skipped = %v, want %v", dryRes.Skipped, wantSkipped)
		}
		for _, rem := range dryRes.Removed {
			if rem == "bin" || rem == "cache" || rem == "logs" || rem == "identities" {
				t.Fatalf("dry-run scheduled whole directory %q for removal despite unrelated contents: %v", rem, dryRes.Removed)
			}
		}
		for rel := range corexFiles {
			if _, err := os.Stat(filepath.Join(stateDir, rel)); err != nil {
				t.Fatalf("dry-run deleted %q: %v", rel, err)
			}
		}

		// 2. Real reset removes only Corex-owned files and preserves every unrelated
		//    file and subdirectory inside bin/, cache/, logs/, and identities/.
		code, env = machine(t, "install", "reset")
		if code != 0 {
			t.Fatalf("install reset: exit %d %s", code, env.Data)
		}
		var resetRes struct {
			Removed []string `json:"removed"`
			Skipped []string `json:"skipped"`
		}
		if err := json.Unmarshal(env.Data, &resetRes); err != nil {
			t.Fatalf("unmarshal reset: %v %s", err, env.Data)
		}
		if strings.Join(resetRes.Skipped, ",") != strings.Join(wantSkipped, ",") {
			t.Fatalf("reset skipped = %v, want %v", resetRes.Skipped, wantSkipped)
		}
		for rel := range corexFiles {
			if _, err := os.Stat(filepath.Join(stateDir, rel)); !os.IsNotExist(err) {
				t.Fatalf("expected Corex file %q to be removed, stat err=%v", rel, err)
			}
		}
		for rel, wantBody := range unrelated {
			b, err := os.ReadFile(filepath.Join(stateDir, rel))
			if err != nil || string(b) != wantBody {
				t.Fatalf("unrelated file %q altered or removed: got %q err=%v", rel, string(b), err)
			}
		}
		if _, err := os.Stat(filepath.Join(stateDir, "state-version.json")); err != nil {
			t.Fatalf("state-version.json missing after reset: %v", err)
		}
	})

	t.Run("non-corex bin/inject is preserved in dry-run and real reset", func(t *testing.T) {
		isolate(t)
		asTheUser(t)
		stateDir := os.Getenv("COREX_HOME")

		customInject := filepath.Join(stateDir, "bin", "inject")
		if err := os.MkdirAll(filepath.Dir(customInject), 0o700); err != nil {
			t.Fatal(err)
		}
		const customBody = "#!/bin/sh\necho unrelated tool\n"
		if err := os.WriteFile(customInject, []byte(customBody), 0o700); err != nil {
			t.Fatal(err)
		}

		for _, args := range [][]string{{"install", "reset", "--dry-run"}, {"install", "reset"}} {
			code, env := machine(t, args...)
			if code != 0 {
				t.Fatalf("%v: exit %d %s", args, code, env.Data)
			}
			var res struct {
				Removed []string `json:"removed"`
				Skipped []string `json:"skipped"`
			}
			if err := json.Unmarshal(env.Data, &res); err != nil {
				t.Fatalf("unmarshal %v: %v %s", args, err, env.Data)
			}
			if len(res.Removed) != 0 {
				t.Fatalf("%v unexpectedly scheduled removal: %v", args, res.Removed)
			}
			if strings.Join(res.Skipped, ",") != "bin/inject" {
				t.Fatalf("%v skipped = %v, want [bin/inject]", args, res.Skipped)
			}
		}
		if b, err := os.ReadFile(customInject); err != nil || string(b) != customBody {
			t.Fatalf("non-corex bin/inject altered or removed: %q err=%v", string(b), err)
		}
	})

	t.Run("mixed-source JSON in identities and tabs preserves foreign JSON", func(t *testing.T) {
		isolate(t)
		asTheUser(t)
		stateDir := os.Getenv("COREX_HOME")

		// Make stateDir a shared (non-exclusive) root with an unrelated top-level file.
		if err := os.MkdirAll(stateDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stateDir, "shared-app.conf"), []byte("shared\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		corexFiles := map[string]string{
			filepath.Join("identities", "claude-01.json"): `{"handle":"claude-01","kind":"claude"}` + "\n",
			filepath.Join("tabs", "window_1.json"):        `{"window_id":"window:1","session_id":"session:1","mode":"auto","last_label":"claude-01"}` + "\n",
			filepath.Join("logs", "claude-01.log"):        "corex waker log\n",
			filepath.Join("logs", "watch-session_1.log"):  "corex watcher log for verified session:1\n",
		}
		foreignFiles := map[string]string{
			filepath.Join("identities", "other-tool.json"): `{"user":"alice","role":"admin"}` + "\n",
			filepath.Join("identities", "wrong-name.json"): `{"handle":"claude-99","kind":"claude"}` + "\n",
			filepath.Join("tabs", "browser-tab.json"):      `{"title":"Docs","url":"https://example.com"}` + "\n",
			// Foreign JSON in identities/ must NOT register "other-tool" as a Corex handle.
			filepath.Join("logs", "other-tool.log"): "other tool log\n",
			// Unrelated watch-*.log in a shared (Exclusive=false) directory without a verified session must be skipped.
			filepath.Join("logs", "watch-build.log"): "build watcher output\n",
		}
		for _, group := range []map[string]string{corexFiles, foreignFiles} {
			for rel, body := range group {
				p := filepath.Join(stateDir, rel)
				if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
		}

		wantSkipped := []string{
			"identities/other-tool.json",
			"identities/wrong-name.json",
			"logs/other-tool.log",
			"logs/watch-build.log",
			"shared-app.conf",
			"tabs/browser-tab.json",
		}
		wantRemoved := []string{
			"identities/claude-01.json",
			"logs/claude-01.log",
			"logs/watch-session_1.log",
			"tabs/window_1.json",
		}

		// 1. Dry-run preview.
		code, env := machine(t, "install", "reset", "--dry-run")
		if code != 0 {
			t.Fatalf("install reset --dry-run: exit %d %s", code, env.Data)
		}
		var dryRes struct {
			Removed []string `json:"removed"`
			Skipped []string `json:"skipped"`
		}
		if err := json.Unmarshal(env.Data, &dryRes); err != nil {
			t.Fatalf("unmarshal dry-run: %v %s", err, env.Data)
		}
		if strings.Join(dryRes.Removed, ",") != strings.Join(wantRemoved, ",") {
			t.Fatalf("dry-run removed = %v, want %v", dryRes.Removed, wantRemoved)
		}
		if strings.Join(dryRes.Skipped, ",") != strings.Join(wantSkipped, ",") {
			t.Fatalf("dry-run skipped = %v, want %v", dryRes.Skipped, wantSkipped)
		}
		for rel := range corexFiles {
			if _, err := os.Stat(filepath.Join(stateDir, rel)); err != nil {
				t.Fatalf("dry-run deleted %q: %v", rel, err)
			}
		}

		// 2. Real reset removes Corex records and preserves every foreign JSON file.
		code, env = machine(t, "install", "reset")
		if code != 0 {
			t.Fatalf("install reset: exit %d %s", code, env.Data)
		}
		var resetRes struct {
			Removed []string `json:"removed"`
			Skipped []string `json:"skipped"`
		}
		if err := json.Unmarshal(env.Data, &resetRes); err != nil {
			t.Fatalf("unmarshal reset: %v %s", err, env.Data)
		}
		if strings.Join(resetRes.Removed, ",") != strings.Join(wantRemoved, ",") {
			t.Fatalf("reset removed = %v, want %v", resetRes.Removed, wantRemoved)
		}
		if strings.Join(resetRes.Skipped, ",") != strings.Join(wantSkipped, ",") {
			t.Fatalf("reset skipped = %v, want %v", resetRes.Skipped, wantSkipped)
		}
		for rel := range corexFiles {
			if _, err := os.Stat(filepath.Join(stateDir, rel)); !os.IsNotExist(err) {
				t.Fatalf("expected Corex file %q to be removed, stat err=%v", rel, err)
			}
		}
		for rel, wantBody := range foreignFiles {
			b, err := os.ReadFile(filepath.Join(stateDir, rel))
			if err != nil || string(b) != wantBody {
				t.Fatalf("foreign file %q altered or removed: got %q err=%v", rel, string(b), err)
			}
		}
	})

	t.Run("amq-root with mixed unrelated files avoids whole-tree deletion", func(t *testing.T) {
		isolate(t)
		asTheUser(t)
		stateDir := os.Getenv("COREX_HOME")

		// Provide a fake amq binary so wake check / retire succeed for claude-01.
		fakeAmq := filepath.Join(t.TempDir(), "amq")
		script := `#!/bin/sh
if [ "$1" = "--no-update-check" ]; then shift; fi
if [ "$1" = "wake" ] && [ "$2" = "check" ]; then
  echo '{"schema":2,"wake":{"status":"missing","live":false},"image":{"status":"current"}}'
  exit 0
fi
if [ "$1" = "wake" ] && [ "$2" = "retire" ]; then
  echo '{"status":"missing"}'
  exit 0
fi
exit 1
`
		if err := os.WriteFile(fakeAmq, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("COREX_AMQ", fakeAmq)

		corexAMQFiles := map[string]string{
			filepath.Join("amq-root", "meta", "config.json"):                                            `{"version":1,"agents":["claude-01"]}` + "\n",
			filepath.Join("amq-root", "agents", "claude-01", ".wake.target"):                            `{"inject_via":"/bin/true"}` + "\n",
			filepath.Join("amq-root", "agents", "claude-01", "inbox", "new", "msg-1.md"):                "---\nid: msg-1\n---\nhi\n",
			filepath.Join("amq-root", "agents", "claude-01", "receipts", "m1__claude-01__drained.json"): `{"schema":1,"msg_id":"m1","consumer":"claude-01","stage":"drained"}` + "\n",
			filepath.Join("amq-root", "extensions", "corex", "links", "s1__e1.json"):                    `{"epic":{"session_id":"e1"}}` + "\n",
		}
		unrelatedAMQFiles := map[string]string{
			filepath.Join("amq-root", "keep.txt"):                                        "keep at root\n",
			filepath.Join("amq-root", "custom-dir", "data.bin"):                          "custom payload\n",
			filepath.Join("amq-root", "meta", "other.json"):                              `{"tool":"other"}` + "\n",
			filepath.Join("amq-root", "agents", "claude-01", "keep.txt"):                 "keep in agent dir\n",
			filepath.Join("amq-root", "agents", "claude-01", "receipts", "invoice.json"): `{"invoice_id":"inv-1","amount":99}` + "\n",
			filepath.Join("amq-root", "agents", "claude-01", "remote-files", "keep.bin"): "unrelated attachment\n",
			filepath.Join("amq-root", "agents", "other-dir", "notes.txt"):                "not an amq agent\n",
			filepath.Join("amq-root", "agents", "other-dir", "receipts", "invoice.json"): `{"invoice_id":"inv-2","total":42}` + "\n",
			filepath.Join("amq-root", "extensions", "other-ext", "settings.json"):        `{"enabled":true}` + "\n",
		}
		for _, group := range []map[string]string{corexAMQFiles, unrelatedAMQFiles} {
			for rel, body := range group {
				p := filepath.Join(stateDir, rel)
				if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
		}

		wantSkipped := []string{
			"amq-root/agents/claude-01/keep.txt",
			"amq-root/agents/claude-01/receipts/invoice.json",
			"amq-root/agents/claude-01/remote-files/keep.bin",
			"amq-root/agents/other-dir",
			"amq-root/custom-dir",
			"amq-root/extensions/other-ext",
			"amq-root/keep.txt",
			"amq-root/meta/other.json",
		}

		// 1. Dry-run preview must NOT schedule "amq-root" as a whole tree or any unrelated file.
		code, env := machine(t, "install", "reset", "--dry-run")
		if code != 0 {
			t.Fatalf("install reset --dry-run: exit %d %s", code, env.Data)
		}
		var dryRes struct {
			Removed []string `json:"removed"`
			Skipped []string `json:"skipped"`
		}
		if err := json.Unmarshal(env.Data, &dryRes); err != nil {
			t.Fatalf("unmarshal dry-run: %v %s", err, env.Data)
		}
		for _, rem := range dryRes.Removed {
			if rem == "amq-root" || strings.Contains(rem, "invoice.json") || strings.Contains(rem, "other-dir") || strings.Contains(rem, "keep.bin") {
				t.Fatalf("dry-run scheduled unrelated entry %q for removal: %v", rem, dryRes.Removed)
			}
		}
		if strings.Join(dryRes.Skipped, ",") != strings.Join(wantSkipped, ",") {
			t.Fatalf("dry-run skipped = %v, want %v", dryRes.Skipped, wantSkipped)
		}
		for rel := range corexAMQFiles {
			if _, err := os.Stat(filepath.Join(stateDir, rel)); err != nil {
				t.Fatalf("dry-run deleted %q: %v", rel, err)
			}
		}

		// 2. Real reset removes only verified AMQ/Corex files and preserves all unrelated files.
		code, env = machine(t, "install", "reset")
		if code != 0 {
			t.Fatalf("install reset: exit %d %s", code, env.Data)
		}
		var resetRes struct {
			Removed []string `json:"removed"`
			Skipped []string `json:"skipped"`
		}
		if err := json.Unmarshal(env.Data, &resetRes); err != nil {
			t.Fatalf("unmarshal reset: %v %s", err, env.Data)
		}
		if strings.Join(resetRes.Skipped, ",") != strings.Join(wantSkipped, ",") {
			t.Fatalf("reset skipped = %v, want %v", resetRes.Skipped, wantSkipped)
		}
		for rel := range corexAMQFiles {
			if _, err := os.Stat(filepath.Join(stateDir, rel)); !os.IsNotExist(err) {
				t.Fatalf("expected Corex AMQ file %q to be removed, stat err=%v", rel, err)
			}
		}
		for rel, wantBody := range unrelatedAMQFiles {
			b, err := os.ReadFile(filepath.Join(stateDir, rel))
			if err != nil || string(b) != wantBody {
				t.Fatalf("unrelated AMQ file %q altered or removed: got %q err=%v", rel, string(b), err)
			}
		}
	})
}
