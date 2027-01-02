package detect

import (
	"strings"
	"testing"
)

// trustOf is the trust dialog judged on vt for kind: its trust subject and
// matched text, or "" when none.
func trustOf(t testing.TB, kind, vt string) (subject, text string) {
	t.Helper()
	v := judge(t, kind, vt)
	if v.Dialog.Kind != DialogTrust {
		return "", ""
	}
	return v.Dialog.Trust, v.Dialog.Text
}

func countdownOf(t testing.TB, vt string) bool {
	t.Helper()
	d := judge(t, "claude", vt).Dialog
	return d.Kind == DialogPermissionCountdown && d.SelfDenying
}

func TestEachHarnessTrustScreenIsRecognized(t *testing.T) {
	for name, tc := range map[string]struct{ kind, screen, subject, want string }{
		"claude": {"claude", "╭────╮\n│ Accessing workspace:\n│ Quick safety check: Is this a project you created or one you trust? (Like your own code)\n│ \x1b[1m❯\x1b[0m 1. Yes, I trust this folder\n│   2. No, exit\n╰────╯\n", TrustFolder, "Quick safety check: Is this a project you created or one you trust"},
		// Rex's VT capture draws a space between words as a cursor move.
		"claude capture":  {"claude", "\x1b[1CQuick\x1b[1Csafety\x1b[1Ccheck:\x1b[1CIs\x1b[1Cthis\x1b[1Ca\x1b[1Cproject\x1b[1Cyou\x1b[1Ccreated\x1b[1Cor\x1b[1Cone\x1b[1Cyou\x1b[1Ctrust?\r\n\x1b[1C\x1b[1m\x1b[38;2;153;153;153m❯\x1b[1CNo,\x1b[1Cexit\x1b[0m\r\n\x1b[3CYes,\x1b[1CI\x1b[1Ctrust\x1b[1Cthis\x1b[1Cfolder\r\n", TrustFolder, "Quick safety check: Is this a project you created or one you trust"},
		"claude settings": {"claude", "│ Settings found in this project\n│ ❯ 1. Yes, I trust these settings\n│   2. No\n", TrustSettings, "Yes, I trust these settings"},
		"codex folder":    {"codex", "  Trust this folder? Codex can read, edit, and run files here.\n\x1b[1m›\x1b[0m 1. Trust and continue\n  2. Open restricted\n", TrustFolder, "Trust this folder?"},
		"codex hooks":     {"codex", "  Hooks need review\n  1 hook is new or changed.\n› 1. Review hooks\n  2. Trust all and continue\n", TrustHooks, "Hooks need review"},
		"old codex":       {"codex", "  Do you trust the contents of this directory?\n\x1b[1m›\x1b[0m 1. Yes, continue\n  2. No, quit\n", TrustFolder, "Do you trust the contents of this directory?"},
		// Styling and padding between words do not hide it.
		"styled": {"codex", "Hooks \x1b[1mneed\x1b[0m   review\n", TrustHooks, "Hooks need review"},
	} {
		if subject, got := trustOf(t, tc.kind, tc.screen); subject != tc.subject || got != tc.want {
			t.Errorf("%s: got %s %q, want %s %q", name, subject, got, tc.subject, tc.want)
		}
	}
}

// Today's folder-trust screens are recognized by their question or their
// answer with the menu under them: a harness that rewords any one of the
// question, the answer, the other choice, and the row of keys is still read.
func TestTodaysFolderTrustScreensSurviveOneRewording(t *testing.T) {
	claude := []string{"Trust this folder?", "Yes, I trust this folder", "No, exit", "enter to confirm"}
	for name, tc := range map[string]struct {
		kind   string
		drawn  []string
		answer string // what matches once the question is reworded
	}{
		"rex-claude-trust-folder":       {"claude", claude, "Yes, I trust this folder"},
		"rex-claude-trust-folder-hooks": {"claude", claude, "Yes, I trust this folder"},
		"rex-agy-trust-folder":          {"agy", []string{"Do you trust the contents of this project?", "Yes, I trust this folder", "No, exit", "navigate"}, "> Yes, I trust this folder"},
	} {
		vt, question := fixture(t, name), tc.drawn[0]
		for _, drop := range append([]string{""}, tc.drawn...) {
			s, want := vt, question
			if drop != "" {
				if strings.Count(vt, drop) != 1 {
					t.Fatalf("%s: %q is not drawn once", name, drop)
				}
				s = strings.Replace(vt, drop, "reworded", 1)
			}
			if drop == question {
				want = tc.answer
			}
			if subject, got := trustOf(t, tc.kind, s); subject != TrustFolder || got != want {
				t.Errorf("%s without %q: got %s %q, want %s %q", name, drop, subject, got, TrustFolder, want)
			}
		}
	}
}

func TestOrdinaryScreensAndQuotedPhrasesAreNotTrustScreens(t *testing.T) {
	rule := strings.Repeat("─", 40)
	for name, tc := range map[string]struct{ kind, screen string }{
		// A transcript quoting the dialog above an empty input box.
		"quoted":     {"claude", "the dialog said \"Do you trust the files in this folder?\"\n" + rule + "\n❯ \n" + rule + "\n"},
		"sign in":    {"codex", "  Welcome to Codex\n› 1. Sign in with ChatGPT\n"},
		"permission": {"claude", "Allow this edit?\n❯ 1. Yes\n  2. No\n"},
		"empty":      {"claude", ""},
		"idle":       {"claude", fixture(t, "claude-empty")},
		// Another harness's phrase is not this harness's dialog.
		"codex phrase on claude":        {"claude", "  Hooks need review\n› 1. Review hooks\n"},
		"codex folder phrase on claude": {"claude", "  Trust this folder? Codex can read, edit, and run files here.\n› 1. Trust and continue\n"},
		// A transcript quoting today's screens above an empty input box.
		"claude screen quoted": {"claude", fixture(t, "rex-claude-trust-folder") + rule + "\n❯ \n" + rule + "\n"},
		"agy screen quoted":    {"agy", fixture(t, "rex-agy-trust-folder") + fixture(t, "rex-agy-empty")},
		// A draft that holds the question, and the question on a list in a
		// transcript with no box on screen.
		"claude draft":   {"claude", rule + "\n❯ Trust this folder?\n" + rule + "\n"},
		"claude draft 2": {"claude", rule + "\n❯ it says\n  Trust this folder?\n" + rule + "\n"},
		"agy draft":      {"agy", rule + "\n> Do you trust the contents of this project?\n" + rule + "\n"},
		"agy draft 2":    {"agy", rule + "\n> it says\n  Do you trust the contents of this project?\n" + rule + "\n"},
		"claude listed":  {"claude", "To check:\n- Trust this folder?\n- the login\n"},
		"agy listed":     {"agy", "To check:\n- Do you trust the contents of this project?\n- then answer Yes, I trust this folder\n- the login\n"},
		// A transcript that quotes the question, or agy's answer, as a row of
		// its own, with no box on screen and no menu under it.
		"claude quoted row":     {"claude", "The startup prompt reads:\n\n Trust this folder?\n\nOnly approve folders you recognize.\n"},
		"agy quoted row":        {"agy", "The startup prompt reads:\n\nDo you trust the contents of this project?\n\nOnly approve folders you recognize.\n"},
		"agy quoted answer row": {"agy", "The first choice is:\n\n> Yes, I trust this folder\n\nOnly approve folders you recognize.\n"},
		"codex phrase on agy":   {"agy", "  Trust this folder?\n  /Users/x/project\n\n  > Yes, trust this folder\n    No, exit\n"},
	} {
		if subject, got := trustOf(t, tc.kind, tc.screen); subject != "" {
			t.Errorf("%s: detected %s %q", name, subject, got)
		}
	}
}

// Claude Code asks before it runs a server a project's .mcp.json names. That
// dialog is a trust screen too: Enter there would approve the command.
func TestClaudeProjectMcpApprovalIsATrustScreen(t *testing.T) {
	for name, s := range map[string]string{
		"plain":   "╭────╮\n│ New MCP server found in this project: ctx7\n│ \x1b[1m❯\x1b[0m 1. Use this and all future MCP servers in this project\n│   2. Use this MCP server\n│   3. Continue without using this MCP server\n╰────╯\n",
		"capture": "\x1b[1CNew\x1b[1CMCP\x1b[1Cserver\x1b[1Cfound\x1b[1Cin\x1b[1C.mcp.json:\x1b[1Cctx7\r\n\x1b[1C❯\x1b[1C1.\x1b[1CUse\x1b[1Cthis\x1b[1CMCP\x1b[1Cserver\r\n",
	} {
		if subject, got := trustOf(t, "claude", s); subject != TrustMCP || got != "New MCP server found" {
			t.Errorf("%s: got %s %q", name, subject, got)
		}
	}
	// Two or more servers: Claude words it in lower case and plural.
	plural := "╭────╮\n│ 3 new MCP servers found in this project\n│ ❯ 1. Use all\n╰────╯\n"
	if subject, got := trustOf(t, "claude", plural); subject != TrustMCP || got != "new MCP servers found in this project" {
		t.Errorf("plural: got %s %q", subject, got)
	}
}

// Claude Code's unattended permission dialog counts down to deny the request
// itself; the countdown counts only when it is the dialog at the bottom of
// the screen, wrapped or styled as a pane draws it.
func TestClaudeSelfDenyingCountdown(t *testing.T) {
	dialog := func(warn string) string {
		return "╌╌╌╌\n│ rm -rf /tmp/x\n╌╌╌╌\n" + warn + "\nDo you want to proceed?\n❯ 1. Yes\n  2. No\nEsc to cancel · Tab to amend\n────\n implementer(claude-07)\n"
	}
	one := "⚠ Claude Code will automatically block this request in 1:24, to avoid holding up an unattended session"
	for name, tc := range map[string]struct {
		screen string
		want   bool
	}{
		"one line":    {dialog(one), true},
		"wrapped":     {dialog("⚠ Claude Code will automatically block this request\nin 1:24, to avoid holding up an unattended session"), true},
		"narrow":      {dialog("⚠ Claude Code will\nautomatically block this\nrequest in 0:05, to avoid\nholding up an unattended\nsession"), true},
		"capture":     {dialog("⚠\x1b[1CClaude\x1b[1CCode\x1b[1Cwill\x1b[1C\x1b[1mautomatically\x1b[0m\x1b[1Cblock\x1b[1Cthis\x1b[1Crequest\x1b[1Cin\x1b[1C1:24,\x1b[1Cto\x1b[1Cavoid\x1b[1Cholding\x1b[1Cup\x1b[1Can\x1b[1Cunattended\x1b[1Csession"), true},
		"tasks below": {dialog(one) + "5 tasks (4 done, 1 open)\n" + strings.Repeat("◼ task\n", 5), true},
		// Attended: the same dialog, no countdown.
		"attended": {dialog(""), false},
		// The phrase without its clock is prose, not the dialog.
		"no clock": {dialog("the hook said Claude Code will automatically block this request in unattended runs"), false},
		// The command or description the dialog asks about quotes it.
		"in the command":     {dialog("│ printf 'Claude Code will automatically block this request in 1:24'\n│ Print regression fixture"), false},
		"in the description": {dialog(one + "\n│ Print regression fixture"), false},
		// Quoted in the transcript, above a genuine dialog of its own.
		"quoted above a prompt": {dialog(one) + "transcript\n" + dialog(""), false},
		// Quoted in the transcript, above an idle input box.
		"quoted above the box": {dialog(one) + fixture(t, "claude-empty"), false},
		"empty":                {"", false},
		// A trust phrase quoted in the transcript above it.
		"under a quoted trust phrase": {"Earlier transcript quoted: Do you trust the files in this folder?\n" + dialog(one), true},
		// Narrow, with three options wrapped as Claude Code draws them.
		"three options wrapped": {"╌╌╌╌\n│ rm -rf /tmp/x\n╌╌╌╌\n⚠ Claude Code will\nautomatically block this\nrequest in 0:45, to avoid\nholding up an unattended\nsession\nDo you want to proceed?\n❯ 1. Yes\n  2. Yes, and don't ask again for\n  corex commands in\n  /Users/dev1/projects/side\n  3. No, and tell Claude what to\n  do differently\nEsc to cancel · Tab to amend\n────\n implementer(claude-07)\n", true},
		// The question wraps too.
		"question wrapped": {"╌╌╌╌\n│ +x\n╌╌╌╌\n" + one + "\nDo you want to make this edit to\ncountdown.go?\n❯ 1. Yes\n  2. No\nEsc to cancel · Tab to amend\n", true},
		// An empty input box earlier in the scrollback does not matter.
		"box in the scrollback": {fixture(t, "claude-empty") + dialog(one), true},
		// A transcript line quotes it right above an attended dialog.
		"transcript above a prompt": {"⏺ Saw log: \"Claude Code will automatically block this request in 1:24\"\n" + dialog(""), false},
		// The dialog's diff preview holds the whole warning.
		"in the preview": {"╌╌╌╌\n│ +one := \"⚠ Claude Code will automatically block this request in 1:24, to avoid holding up an unattended session\"\n╌╌╌╌\nDo you want to make this edit to screen_test.go?\n❯ 1. Yes\n  2. No\nEsc to cancel · Tab to amend\n", false},
		// Below a quoted countdown dialog: another harness's prompt, a Claude
		// question whose footer wraps, a draft in the input box.
		"codex prompt below":      {dialog(one) + "Would you like to run the following command?\n› 1. Yes, proceed\n  2. No (esc)\n", false},
		"wrapped footer below":    {dialog(one) + "☐ Pick one\nWhich branch?\n❯ 1. main\n  2. dev\nEnter to select · ↑/↓ to navigate · Esc\nto cancel\n", false},
		"optionless dialog below": {dialog(one) + "Press Enter to continue\nEsc to cancel\n", false},
		"draft below":             {dialog(one) + "────\n❯ half-typed reply\n────\n", false},
	} {
		if got := countdownOf(t, tc.screen); got != tc.want {
			t.Errorf("%s: got %v want %v", name, got, tc.want)
		}
	}
	// Another harness's profile declares no countdown: the same screen is
	// no dialog of its own.
	for _, kind := range []string{"codex", "agy", "pi"} {
		if d := judge(t, kind, dialog(one)).Dialog; d.Kind != DialogNone {
			t.Errorf("%s: %+v, want no dialog", kind, d)
		}
	}
}

func TestAScrollbackBoxNeverShadowsALiveDialog(t *testing.T) {
	rule := strings.Repeat("─", 40)
	scrollbackClaude := fixture(t, "claude-empty") + "\n"
	scrollbackAgy := fixture(t, "rex-agy-empty") + "\n"
	countdownDlg := "╌╌╌╌\n│ rm -rf /tmp/x\n╌╌╌╌\n" +
		"⚠ Claude Code will automatically block this request in 1:24, to avoid holding up an unattended session\n" +
		"Do you want to proceed?\n❯ 1. Yes\n  2. No\nEsc to cancel · Tab to amend\n"
	if v := judge(t, "claude", countdownDlg); v.Box != BoxMissing || v.Dialog.Kind != DialogPermissionCountdown || v.RuleID != "claude.permission_countdown" {
		t.Errorf("countdown dialog: got %+v", v)
	}
	if v := judge(t, "claude", scrollbackClaude+countdownDlg); v.Box != BoxMissing || v.Dialog.Kind != DialogPermissionCountdown {
		t.Errorf("scrollback + countdown: got %+v", v)
	}
	attendedDlg := "Bash command\n│ rm -rf /tmp/x\nDo you want to proceed?\n❯ 1. Yes\n  2. No\nEsc to cancel · Tab to amend\n"
	if v := judge(t, "claude", scrollbackClaude+attendedDlg); v.Box != BoxMissing {
		t.Errorf("scrollback + attended permission: got %+v", v)
	}
	if v := judge(t, "claude", scrollbackClaude+fixture(t, "rex-claude-question")); v.Box != BoxMissing {
		t.Errorf("scrollback + AskUserQuestion: got %+v", v)
	}
	mcpTrust := "╭────╮\n│ New MCP server found in this project: ctx7\n│ ❯ 1. Use this MCP server\n╰────╯\n"
	if v := judge(t, "claude", scrollbackClaude+mcpTrust); v.Box != BoxMissing || v.Dialog.Trust != TrustMCP || v.RuleID != "claude.trust_mcp" {
		t.Errorf("scrollback + MCP trust: got %+v", v)
	}
	if v := judge(t, "claude", rule+"\n❯ \n"+rule+"\nDo you trust the files in this folder?\n"); v.Box != BoxMissing || v.Dialog.Trust != TrustFolder {
		t.Errorf("box + bare trust phrase below: got %+v", v)
	}
	// A dim countdown wrapped in rules must still never read as an empty box.
	dimWrapped := rule + "\n❯ \n\x1b[2m" + countdownDlg + "\x1b[0m\n" + rule + "\n"
	if v := judge(t, "claude", dimWrapped); v.Dialog.Kind != DialogPermissionCountdown || v.Box == BoxEmpty {
		t.Errorf("dim-wrapped countdown: got %+v", v)
	}
	if v := judge(t, "agy", scrollbackAgy+attendedDlg); v.Box != BoxMissing {
		t.Errorf("agy scrollback + dialog: got %+v", v)
	}
}

// agy's passive Approve plan is the override's to judge, with the box as
// evidence; a status alone, an artifact viewer, or another message is not.
func TestAgysPassiveApprovePlanNeedsItsBox(t *testing.T) {
	plan := Status{State: "blocked", Kind: "permission", Msg: "Approve plan", App: "antigravity"}
	for _, name := range []string{"rex-agy-empty", "rex-agy-auto-mode", "rex-agy-draft"} {
		v, _ := Evaluate("agy", Input{Status: plan, Captured: true, VT: fixture(t, name)})
		if v.Override != OverrideAtRest || v.RuleID != "agy.approve_plan_passive" {
			t.Errorf("%s: %+v, want the passive override", name, v)
		}
	}
	viewer := "  implementation_plan.md\n\n  # Plan\n  1. Fix the banner\n\n  a approve · c comment · esc close\n"
	for name, in := range map[string]Input{
		"artifact viewer": {Status: plan, Captured: true, VT: viewer},
		"no capture":      {Status: plan},
		"another message": {Status: Status{State: "blocked", Kind: "permission", Msg: "Approve bash: ls"}, Captured: true, VT: fixture(t, "rex-agy-empty")},
	} {
		if v, _ := Evaluate("agy", in); v.Override != OverrideNone {
			t.Errorf("%s: %+v, want no override", name, v)
		}
	}
	for _, kind := range []string{"claude", "codex", "pi"} {
		if v, _ := Evaluate(kind, Input{Status: plan, Captured: true, VT: fixture(t, "rex-agy-empty")}); v.Override != OverrideNone {
			t.Errorf("%s: %+v, want no override", kind, v)
		}
		if NeedsScreen(kind, plan) {
			t.Errorf("%s needs no screen for Approve plan", kind)
		}
	}
	if !NeedsScreen("agy", plan) || NeedsScreen("agy", Status{State: "idle"}) || NeedsScreen("agy", Status{State: "blocked", Kind: "permission", Msg: "Approve bash: ls"}) {
		t.Error("agy needs its screen for Approve plan only")
	}
}

func TestOSCAppsIdentifyAnUnlaunchedHarness(t *testing.T) {
	for app, want := range map[string]string{"claude-code": "claude", "codex": "codex", "antigravity": "agy", "pi": "pi", "": "", "opencode": ""} {
		if got := Identify(Status{App: app}); got != want {
			t.Errorf("app %q: %q, want %q", app, got, want)
		}
		if got := Identify(Status{EffectiveApp: app}); got != want {
			t.Errorf("effective app %q: %q, want %q", app, got, want)
		}
	}
	// Two supported harnesses named at once are ambiguous evidence.
	for st, want := range map[Status]string{
		{App: "claude-code", EffectiveApp: "codex"}:       "",
		{App: "claude-code", EffectiveApp: "claude-code"}: "claude",
		{App: "node", EffectiveApp: "codex"}:              "codex",
		{App: "pi", EffectiveApp: "fish"}:                 "pi",
	} {
		if got := Identify(st); got != want {
			t.Errorf("%+v: %q, want %q", st, got, want)
		}
	}
	if !TuningFor("claude").OSCWorkingIsTurn || TuningFor("agy").OSCWorkingIsTurn || TuningFor("agy").MaxQuiet == 0 {
		t.Error("tuning: claude's OSC working is a turn, agy's is not, and both have a max quiet")
	}
	if d := TuningFor(""); !d.OSCWorkingIsTurn || d.MaxQuiet != 0 {
		t.Errorf("unidentified tuning: %+v", d)
	}
}
