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
	if out, err := exec.Command("go", "build", "-ldflags", fenceFlag(), "-o", bin, ".").CombinedOutput(); err != nil {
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
