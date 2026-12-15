package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/loaful/corex/internal/app"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/install"
)

// status names each Codex hook still waiting for approval, the fix (/hooks),
// and what waits on it; with none waiting it says so.
func TestStatusHookApprovalNote(t *testing.T) {
	c := codexHooks{File: "/h/.codex/hooks.json", Unapproved: []install.CodexHookReview{{Key: "/h/.codex/hooks.json:pre_tool_use:1:0", Status: install.HookUntrusted}}}
	note := c.note()
	for _, want := range []string{"1 hook(s)", "unapproved_hooks", "PreToolUse (untrusted)", "/hooks", "Hooks need review", "another family"} {
		if !strings.Contains(note, want) {
			t.Errorf("note lacks %q:\n%s", want, note)
		}
	}
	if strings.Contains(note, ":pre_tool_use:1:0") {
		t.Errorf("note leaked raw hooks.state key:\n%s", note)
	}
	if ok := (codexHooks{File: "/h/.codex/hooks.json"}).note(); !strings.Contains(ok, "every hook") || strings.Contains(ok, "/hooks in") {
		t.Errorf("approved note: %s", ok)
	}
}

// summon's JSON line names the harness a start launched and each default it
// passed over (agy-29's s1 review: the CLI dropped both).
func TestSummonOutputNamesTheFallbackHarness(t *testing.T) {
	out := summonData(app.SummonResult{Action: "start", Harness: core.Agy, Passed: []string{"codex: unapproved_hooks: …"}})
	if out["harness"] != core.Agy || len(out["passed_over"].([]string)) != 1 {
		t.Fatalf("start: %v", out)
	}
	out = summonData(app.SummonResult{Action: "refused", Passed: []string{"codex: not installed", "agy: not installed"}})
	if _, ok := out["harness"]; ok || len(out["passed_over"].([]string)) != 2 {
		t.Fatalf("refusal: %v", out)
	}
	if out := summonData(app.SummonResult{Action: "deliver"}); out["harness"] != nil || out["passed_over"] != nil {
		t.Fatalf("a delivery: %v", out)
	}
}

// status reads each Codex agent's hooks (and no other harness's) into its
// codex_hooks section; runInstall itself refuses a test binary as the hook
// target, so this covers its read.
func TestStatusCodexHookApprovalsReadTheAgentsHooks(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	codex := filepath.Join(home, "codex")
	if err := os.MkdirAll(codex, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_HOME", codex)
	hooks := `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"x"}]}]}}`
	if err := os.WriteFile(filepath.Join(codex, "hooks.json"), []byte(hooks), 0o600); err != nil {
		t.Fatal(err)
	}
	agents, err := install.Agents([]core.Kind{core.Claude, core.Codex})
	if err != nil {
		t.Fatal(err)
	}
	got, err := codexHookApprovals(agents)
	if err != nil || len(got) != 1 || len(got[0].Unapproved) != 1 || !strings.HasSuffix(got[0].Unapproved[0].Key, "hooks.json:stop:0:0") {
		t.Fatalf("%+v %v", got, err)
	}
}

// summon's JSON line names the agent session and directory of the agent it
// reached, once known, and leaves both out before.
func TestSummonOutputNamesTheAgentSessionAndCwd(t *testing.T) {
	out := summonData(app.SummonResult{Action: "deliver", Handles: []core.Handle{"codex-02"}, AgentSessionID: "thread-2", Cwd: "/work/review"})
	if out["agent_session_id"] != "thread-2" || out["cwd"] != "/work/review" {
		t.Fatalf("deliver: %v", out)
	}
	out = summonData(app.SummonResult{Action: "refused"})
	if _, ok := out["agent_session_id"]; ok {
		t.Fatalf("refusal: %v", out)
	}
	if _, ok := out["cwd"]; ok {
		t.Fatalf("refusal: %v", out)
	}
}
