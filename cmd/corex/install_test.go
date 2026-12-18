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

// OWL-29: `install status` reports what the installed Codex would ask
// about, not what corex can read itself. The host's hooks.json held only
// hooks Codex had approved (the rtk hook under the hash Codex 0.169.0
// recorded for it), while a plugin's hooks file had changed and Codex
// 0.178.0 listed all nine of its hooks as modified: its sessions stopped on
// "Hooks need review / 9 hooks are new or changed" while status said every
// hook was approved. Here a fake Codex on PATH gives that recorded answer.
func TestInstallStatusReportsTheHooksCodexWouldAskAbout(t *testing.T) {
	// Resolved, so the approval below sits under the key Codex (and the
	// base's port of it) used for an overridden CODEX_HOME.
	work, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(work, "corex")
	if out, err := exec.Command("go", "build", "-ldflags", fenceFlag(), "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build corex: %v\n%s", err, out)
	}
	home := filepath.Join(work, "home")
	codexDir := filepath.Join(home, ".codex")
	if err := os.MkdirAll(codexDir, 0o700); err != nil {
		t.Fatal(err)
	}
	hooks := filepath.Join(codexDir, "hooks.json")
	if err := os.WriteFile(hooks, []byte(`{"hooks":{"PreToolUse":[{"hooks":[{"command":"rtk hook codex","type":"command"}],"matcher":"Bash"}]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	config := "[hooks.state.\"" + hooks + ":pre_tool_use:0:0\"]\ntrusted_hash = \"sha256:be6c6fcb2978ea348dd05101efed0afcf00efcbfb5d7e78949108142c875a77d\"\n"
	if err := os.WriteFile(filepath.Join(codexDir, "config.toml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	answer, err := os.ReadFile(filepath.Join("..", "..", "internal", "install", "testdata", "codex-0.178.0-hooks-list-plugin-modified.json"))
	if err != nil {
		t.Fatal(err)
	}
	fakeDir := filepath.Join(work, "bin")
	if err := os.MkdirAll(fakeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := install.NewFakeCodex(fakeDir, strings.TrimSpace(string(answer))); err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(work, "repo")
	if err := os.MkdirAll(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "install", "status", "--json", "--agent", "codex")
	cmd.Env = []string{
		"HOME=" + home,
		"PATH=" + fakeDir + ":/usr/bin:/bin",
		"COREX_HOME=" + filepath.Join(work, "state"),
		"XDG_CONFIG_HOME=" + filepath.Join(home, ".config"),
		"XDG_STATE_HOME=" + filepath.Join(home, ".local", "state"),
		"CODEX_HOME=" + codexDir,
		"REX_SERVER=unix:///nonexistent/rex.sock",
	}
	cmd.Dir = repo
	var outb, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &outb, &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("install status: %v\n%s\n%s", err, outb.String(), errb.String())
	}
	var status struct {
		Data struct {
			CodexHooks []struct {
				File       string                    `json:"file"`
				Unapproved []struct {
					Key    string `json:"key"`
					Status string `json:"status"`
					Plugin string `json:"plugin"`
				} `json:"unapproved"`
			} `json:"codex_hooks"`
			Notes []string `json:"notes"`
		} `json:"data"`
	}
	if err := json.Unmarshal(outb.Bytes(), &status); err != nil || len(status.Data.CodexHooks) != 1 {
		t.Fatalf("%v %s", err, outb.String())
	}
	got := status.Data.CodexHooks[0]
	if got.File != hooks || len(got.Unapproved) != 9 {
		t.Fatalf("status reports %d unapproved hooks in %s, want the plugin's 9:\n%s", len(got.Unapproved), got.File, outb.String())
	}
	for _, h := range got.Unapproved {
		if h.Status != "modified" || h.Plugin != "nowledge-mem@nowledge-community" {
			t.Errorf("%+v", h)
		}
	}
	notes := strings.Join(status.Data.Notes, "\n")
	if !strings.Contains(notes, "9 hook(s)") || strings.Contains(notes, "is approved") || strings.Contains(notes, "as approved") {
		t.Errorf("notes:\n%s", notes)
	}
}
