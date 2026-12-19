package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/loaful/corex/internal/app"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/install"
)

// status names each Codex hook still waiting for approval with where Codex
// loads it from, the fix (/hooks), and what waits on it; with none waiting
// it says so, and when Codex could not be asked it says that instead of
// "approved".
func TestStatusHookApprovalNote(t *testing.T) {
	c := codexHooks{File: "/h/.codex/hooks.json", Cwd: "/w/app", Unapproved: []install.CodexHookReview{
		{Key: "/h/.codex/hooks.json:pre_tool_use:1:0", Status: install.HookUntrusted, Source: "user"},
		{Key: "nowledge-mem@nowledge-community:hooks/hooks.json:stop:0:0", Status: install.HookModified, Source: "plugin", Plugin: "nowledge-mem@nowledge-community"},
	}}
	note := c.note()
	for _, want := range []string{"2 hook(s)", "/w/app", "unapproved_hooks", "/h/.codex/hooks.json:pre_tool_use:1:0 (untrusted, user)", "hooks.json:stop:0:0 (modified, plugin nowledge-mem@nowledge-community)", "/hooks", "Hooks need review", "another family"} {
		if !strings.Contains(note, want) {
			t.Errorf("note lacks %q:\n%s", want, note)
		}
	}
	if ok := (codexHooks{File: "/h/.codex/hooks.json", Cwd: "/w/app", Unapproved: []install.CodexHookReview{}}).note(); !strings.Contains(ok, "every hook") || strings.Contains(ok, "/hooks in") {
		t.Errorf("approved note: %s", ok)
	}
	unknown := (codexHooks{File: "/h/.codex/hooks.json", Cwd: "/w/app", Error: install.ErrNoCodex.Error()}).note()
	if !strings.Contains(unknown, "unknown") || !strings.Contains(unknown, "not on PATH") || strings.Contains(unknown, "approved") {
		t.Errorf("unknown note: %s", unknown)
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

// status asks Codex about the hooks of a session in its own directory, for
// the Codex agent only; a Codex it cannot ask leaves the hooks unknown
// (unapproved null, error set), never approved.
func TestStatusCodexHookApprovalsAskCodex(t *testing.T) {
	agents := []install.Agent{{Kind: core.Claude, HookFile: "/h/.claude/settings.json"}, {Kind: core.Codex, HookFile: "/h/.codex/hooks.json"}}
	cwd := t.TempDir()
	f, err := install.NewFakeCodex(t.TempDir(), install.FakeCodexAnswer(install.FakeHook{Key: "/h/.codex/hooks.json:stop:0:0", Status: "untrusted", Source: "user"}))
	if err != nil {
		t.Fatal(err)
	}
	got := codexHookApprovals(context.Background(), agents, f.Probe(), cwd)
	if len(got) != 1 || got[0].File != "/h/.codex/hooks.json" || got[0].Cwd != cwd || got[0].Error != "" || len(got[0].Unapproved) != 1 || got[0].Unapproved[0].Key != "/h/.codex/hooks.json:stop:0:0" {
		t.Fatalf("%+v", got)
	}
	got = codexHookApprovals(context.Background(), agents, install.CodexHookProbe{}, cwd)
	b, _ := json.Marshal(got)
	if len(got) != 1 || !strings.Contains(string(b), `"unapproved":null`) || !strings.Contains(got[0].Error, "not on PATH") {
		t.Fatalf("no codex: %s", b)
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

// A launch, or its --dry-run preview, names the model and effort it runs
// on in the envelope, "" for the CLI's default; a delivery names none.
func TestSummonOutputNamesTheLaunchModelAndEffort(t *testing.T) {
	for _, action := range []string{"start", "resume"} {
		out := summonData(app.SummonResult{Action: action, Harness: core.Codex, Model: "gpt-6-astra", Effort: "xhigh", DryRun: true})
		b, err := json.Marshal(out)
		if err != nil || !strings.Contains(string(b), `"model":"gpt-6-astra"`) || !strings.Contains(string(b), `"effort":"xhigh"`) {
			t.Errorf("%s: %s %v", action, b, err)
		}
	}
	if out := summonData(app.SummonResult{Action: "start", Harness: core.Pi}); out["model"] != "" || out["effort"] != "" {
		t.Errorf("a start on the CLI's defaults: %+v", out)
	}
	if out := summonData(app.SummonResult{Action: "deliver"}); out["model"] != nil || out["effort"] != nil {
		t.Errorf("a delivery names a launch: %+v", out)
	}
}
