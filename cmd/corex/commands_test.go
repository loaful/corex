package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/app"
	"github.com/loaful/corex/internal/cli"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// want is one invocation and the exit status and error code it must give.
type want struct {
	args []string
	code int
	err  string
}

func check(t *testing.T, cases []want) {
	t.Helper()
	for _, c := range cases {
		code, env := machine(t, c.args...)
		if code != c.code || env.code() != c.err {
			msg := ""
			if env.Error != nil {
				msg = env.Error.Message
			}
			t.Errorf("%q: exit %d %q (%s), want %d %q", c.args, code, env.code(), msg, c.code, c.err)
		}
	}
}

// agent summon --council is a review role's: a writer role, a handle, or an
// explicit --harness is usage, settled before the caller is looked up, so
// it holds outside Rex too; a review role passes usage and fails on the
// missing Rex pane instead.
func TestSummonCouncilUsage(t *testing.T) {
	isolate(t)
	stubTools(t)
	for _, args := range [][]string{
		{"agent", "summon", "implementer", "--council", "--subject", "s", "--body", "b"},
		{"agent", "summon", "codex-02", "--council", "--subject", "s", "--body", "b"},
		{"agent", "summon", "reviewer", "--council", "--harness", "codex", "--subject", "s", "--body", "b"},
	} {
		code, env := machine(t, args...)
		if code != 2 || env.code() != "usage" || !strings.Contains(env.Error.Message, "council") {
			t.Errorf("%v: exit %d %+v", args, code, env.Error)
		}
	}
	check(t, []want{{[]string{"agent", "summon", "reviewer", "--council", "--subject", "s", "--body", "b"}, 5, "failed_precondition"}})
	r := invoke(t, "", "agent", "summon", "--help", "--text")
	if r.code != 0 || !strings.Contains(r.stdout, "--council") || !strings.Contains(r.stdout, "SCORE") {
		t.Errorf("agent summon --help: exit %d\n%s", r.code, r.stdout)
	}
}

// stream events watches one scope at a time and takes nothing else.
func TestStreamEventsRejectsBadUsage(t *testing.T) {
	isolate(t)
	check(t, []want{
		{[]string{"stream", "events", "--tab", "--all"}, 2, "usage"},
		{[]string{"stream", "events", "--session", "session:01a1eac4-f222-7d79-9291-9a8a86d39ec3", "--all"}, 2, "usage"},
		{[]string{"stream", "events", "extra"}, 2, "usage"},
		{[]string{"stream", "events", "--json", "--follow"}, 2, "usage"},
		{[]string{"stream", "events", "--session", "session:1"}, 2, "invalid_input"},
	})
}

// epic handback takes the report as its one argument: text, @FILE, or -;
// help exits 0, usage 2, and a report reaches the caller lookup (no Rex
// pane here: failed_precondition) instead of being usage.
func TestEpicHandbackArgs(t *testing.T) {
	isolate(t)
	stubTools(t)
	file := filepath.Join(t.TempDir(), "hand-back.md")
	if err := os.WriteFile(file, []byte("## Review queue\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if r := invoke(t, "", "epic", "handback", "--help"); r.code != 0 {
		t.Errorf("--help: exit %d", r.code)
	}
	check(t, []want{
		{[]string{"epic", "handback", "--bogus"}, 2, "usage"},
		{[]string{"epic", "handback"}, 2, "usage"},
		{[]string{"epic", "handback", "a", "b"}, 2, "usage"},
		{[]string{"epic", "handback", "@" + file + ".missing"}, 2, "invalid_input"},
		{[]string{"epic", "handback", "report"}, 5, "failed_precondition"},
		{[]string{"epic", "handback", "@" + file}, 5, "failed_precondition"},
		{[]string{"epic", "handback", "--", "- PR #18"}, 5, "failed_precondition"},
		{[]string{"epic", "handback", "report", "--artifact", "a.md=@" + file}, 5, "failed_precondition"},
		{[]string{"epic", "handback", "report", "--artifact", "../a.md=@" + file}, 2, "invalid_input"},
	})
	if r := invoke(t, "x", "epic", "handback", "-"); r.code != 5 {
		t.Errorf("- from stdin: exit %d %s", r.code, r.stdout)
	}
}

// Outside Rex with no personal agent recorded, hub notify reports
// no_live_personal and exits 0: a launchd job's tick is not a failure, and
// nothing is started or recorded.
func TestHubNotifyWithNoLivePersonalExitsZero(t *testing.T) {
	isolate(t)
	asAProducer(t)
	stubTools(t)
	for _, dry := range []bool{true, false} {
		args := []string{"hub", "notify", "--ref", "timer:7", "--event-id", "tick-7", "--summary", "stand-up"}
		if dry {
			args = append(args, "--dry-run")
		}
		code, env := machine(t, args...)
		if code != 0 {
			t.Fatalf("%v: exit %d %+v", args, code, env.Error)
		}
		var res map[string]any
		if err := json.Unmarshal(env.Data, &res); err != nil {
			t.Fatal(err)
		}
		_, marked := res["dry_run"]
		if res["status"] != "no_live_personal" || res["ref"] != "timer:7" || res["event_id"] != "tick-7" || marked != dry {
			t.Fatalf("result %v", res)
		}
	}
	home := os.Getenv("COREX_HOME")
	if n, _ := filepath.Glob(filepath.Join(home, "amq-root", "extensions", "corex", "notifications", "*.json")); len(n) != 0 {
		t.Errorf("an unsent event was recorded: %v", n)
	}
}

// hub notify needs a typed --ref and an --event-id and takes nothing else;
// a malformed call exits 2 before anything is resolved.
func TestHubNotifyUsage(t *testing.T) {
	isolate(t)
	stubTools(t)
	var cases []want
	for _, args := range [][]string{nil, {"--ref", "inbox:1"}, {"--event-id", "e"}, {"--ref", "inbox:1", "--event-id", "e", "extra"},
		{"--ref", "inbox:1", "--event-id", "e", "--nope"}} {
		cases = append(cases, want{append([]string{"hub", "notify"}, args...), 2, "usage"})
	}
	for _, args := range [][]string{{"--ref", "todo:1", "--event-id", "e"}, {"--ref", "inbox:", "--event-id", "e"},
		{"--ref", "inbox:1", "--event-id", "a\nb"}, {"--ref", "inbox:1", "--event-id", "e", "--personal", "Bad Handle"},
		{"--ref", "inbox:1", "--event-id", "e", "--hub", "/nonexistent/hub"}} {
		cases = append(cases, want{append([]string{"hub", "notify"}, args...), 2, "invalid_input"})
	}
	check(t, cases)
}

// hub notify is an outside producer's (GuardProducer): a caller an agent
// runs is refused (exit 6, guard_denied) with and without --dry-run before
// Rex or amq is asked anything, ME_LANE=delegated notwithstanding, while me's
// timer job (ME_LANE=delegated, no agent above it) still rings.
func TestHubNotifyGuard(t *testing.T) {
	isolate(t)
	marker := filepath.Join(t.TempDir(), "touched")
	stub := filepath.Join(t.TempDir(), "stub")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\ntouch "+marker+"\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COREX_REX", stub)
	t.Setenv("COREX_AMQ", stub)
	var guarded []string
	for _, cmd := range registry().Commands {
		if cmd.Guard == cli.GuardProducer {
			guarded = append(guarded, cmd.Name())
		}
	}
	if !slices.Equal(guarded, []string{"hub notify"}) {
		t.Fatalf("producer-guarded commands %v, want [hub notify]", guarded)
	}
	notify := func(dry bool) (int, envelope) {
		t.Helper()
		args := []string{"hub", "notify", "--ref", "inbox:1", "--event-id", "e-guard", "--summary", "hint"}
		if dry {
			args = append(args, "--dry-run")
		}
		return machine(t, args...)
	}
	denied := func(label, want string) {
		t.Helper()
		for _, dry := range []bool{false, true} {
			code, env := notify(dry)
			var reason any
			if env.Error != nil {
				reason = env.Error.Details["reason"]
			}
			if code != 6 || env.code() != "guard_denied" || reason != want {
				t.Errorf("%s (dry=%v): exit %d %q reason=%v, want 6 guard_denied %s", label, dry, code, env.code(), reason, want)
			}
		}
		if _, err := os.Stat(marker); err == nil {
			t.Fatalf("%s: a refused hub notify asked Rex or amq", label)
		}
	}

	// me's timer job: ME_LANE=delegated with no agent above it. Under an agent
	// harness (a test an agent runs) the gate refuses it for that harness,
	// which TestProducerGateAdmitsTheTimerAndRefusesAgents covers.
	t.Setenv("ME_LANE", "delegated")
	if app.ProducerGate(os.Getenv) == nil {
		for _, dry := range []bool{false, true} {
			code, env := notify(dry)
			var res map[string]any
			if code != 0 || json.Unmarshal(env.Data, &res) != nil || res["status"] != "no_live_personal" {
				t.Fatalf("the timer job (dry=%v): exit %d %s %+v", dry, code, env.Data, env.Error)
			}
		}
	}

	t.Setenv("CODEX_THREAD_ID", "thread-1")
	denied("a Codex session with ME_LANE=delegated", app.GuardHumanOnly)
	t.Setenv("CODEX_THREAD_ID", "")

	// An Epic's worker below its harness, its session variable unset.
	s := store.Store{P: store.Paths{Home: os.Getenv("COREX_HOME")}}
	if err := putAgent(s, testAgent{
		Handle: "codex-02", Kind: core.Codex, Role: "implementer",
		Server: "unix:///t.sock", BlockID: "block:epic-worker",
		SessionID: "session:epic", WindowID: "window:1", AgentPID: os.Getppid(),
	}); err != nil {
		t.Fatal(err)
	}
	denied("under a live Epic worker, ME_LANE=delegated", app.GuardHumanOnly)
	t.Setenv("REX_BLOCK", "block:epic-worker")
	denied("in the worker's pane", app.GuardHumanOnly)
}

// agent title takes its task as words: a flag-shaped first word is help or
// a mistake, never a task; `--` lets a task start with a dash.
func TestTitleTreatsFlagsAsUsage(t *testing.T) {
	isolate(t)
	stubTools(t)
	for _, h := range []string{"--help", "-h"} {
		if r := invoke(t, "", "agent", "title", h, "fix"); r.code != 0 {
			t.Errorf("title %s fix: exit %d", h, r.code)
		}
	}
	check(t, []want{
		{[]string{"agent", "title", "-x", "fix"}, 2, "usage"},
		{[]string{"agent", "title", "--nope"}, 2, "usage"},
		{[]string{"agent", "title", "a\x1b[31mb"}, 2, "invalid_input"},
		{[]string{"agent", "title", "--", "-x", "fix"}, 5, "failed_precondition"},
	})
}

// crew list and crew show read the crews of --cwd (or the working
// directory); an unknown crew or role is not_found, a flag they do not
// take usage.
func TestCrewCommands(t *testing.T) {
	isolate(t)
	check(t, []want{
		{[]string{"crew", "list", "--yaml"}, 2, "usage"},
		{[]string{"crew", "list", "a"}, 2, "usage"},
		{[]string{"crew", "list", "-c", "."}, 2, "usage"},
		{[]string{"crew", "show"}, 2, "usage"},
		{[]string{"crew", "show", "design", "extra"}, 2, "usage"},
		{[]string{"crew", "show", "Design"}, 2, "invalid_input"},
		{[]string{"crew", "show", "no-such-crew"}, 4, "not_found"},
		{[]string{"crew", "show", "--role", "no-such-role"}, 4, "not_found"},
		{[]string{"crew", "show", "pair"}, 4, "not_found"},
		{[]string{"crew", "show", "--role", "orchestrator"}, 4, "not_found"},
		{[]string{"crew", "list"}, 0, ""},
		{[]string{"crew", "list", "--cwd", t.TempDir()}, 0, ""},
		{[]string{"crew", "show", "design"}, 0, ""},
		{[]string{"crew", "show", "design", "--role", "reviewer"}, 0, ""},
		{[]string{"crew", "show", "--role", "implementer"}, 0, ""},
	})
	_, env := machine(t, "crew", "show", "design")
	var show struct {
		Role, Markdown string
	}
	if err := json.Unmarshal(env.Data, &show); err != nil || show.Role != "architect" || !strings.Contains(show.Markdown, "## Team conventions of crew design") {
		t.Errorf("crew show design: %v %+v", err, show)
	}
	r := invoke(t, "", "crew", "show", "design", "--text")
	if r.code != 0 || !strings.HasPrefix(r.stdout, "crew design (built-in)") || r.stdout != show.Markdown {
		t.Errorf("crew show --text is not the raw markdown:\n%s", r.stdout)
	}
}

// crew list is the listing as data: each crew's lead, members, layer, and a
// purpose line, and the roles a session of no crew can take.
func TestCrewListListsCrewsAndRolesWithTheirPurpose(t *testing.T) {
	isolate(t)
	code, env := machine(t, "crew", "list")
	if code != 0 {
		t.Fatalf("crew list: exit %d", code)
	}
	var got struct {
		Items []struct {
			Name, Lead, Layer, Purpose string
			Members                    []string
		}
		Total int
		Roles []struct{ Name, Layer, Purpose string }
	}
	if err := json.Unmarshal(env.Data, &got); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, env.Data)
	}
	crews := map[string]int{}
	for i, c := range got.Items {
		crews[c.Name] = i
	}
	design, ok := crews["design"]
	if !ok || len(got.Items) != 1 || got.Total != 1 {
		t.Fatalf("crews: %+v", got.Items)
	}
	if c := got.Items[design]; c.Lead != "architect" || strings.Join(c.Members, ",") != "architect,architect" || c.Layer != "built-in" || !strings.HasPrefix(c.Purpose, "This crew argues a design") || strings.Contains(c.Purpose, "\n") {
		t.Errorf("design: %+v", c)
	}
	roles := map[string]string{}
	for _, r := range got.Roles {
		roles[r.Name] = r.Purpose
	}
	var names []string
	for _, r := range got.Roles {
		names = append(names, r.Name)
	}
	if strings.Join(names, ",") != "architect,consultant,implementer,personal,reviewer" || roles["personal"] == "" || !strings.HasPrefix(roles["consultant"], "You are a consultant") {
		t.Errorf("roles: %+v", got.Roles)
	}
	r := invoke(t, "", "crew", "list", "--text")
	if r.code != 0 || !strings.Contains(r.stdout, "(any session)") {
		t.Errorf("crew list --text:\n%s", r.stdout)
	}
}

// A local prompt adds to a built-in one: crew show prints the built-in
// reviewer prompt first and whole, then the project's roles/reviewer.md
// (which beats the user's) under a heading naming it, while the user's
// routing.toml still routes the role. A local personal.md is not read, and
// crew show says so in a warning and in data.ignored.
func TestCrewShowLayersLocalPromptsOverTheBuiltInOnes(t *testing.T) {
	isolate(t)
	cfg := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "corex", "crews")
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	project := filepath.Join(repo, ".agents", "crews")
	for _, d := range []string{cfg, project} {
		if err := os.MkdirAll(filepath.Join(d, "roles"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(cfg, "roles", "reviewer.md"), "USER-REVIEWER-SENTINEL")
	writeFile(t, filepath.Join(project, "roles", "reviewer.md"), "PROJECT-REVIEWER-SENTINEL")
	writeFile(t, filepath.Join(project, "roles", "personal.md"), "SHADOW-PERSONAL")
	writeFile(t, filepath.Join(cfg, "routing.toml"), "[role.reviewer]\nharness = [\"pi\"]\n")

	r := invoke(t, "", "crew", "show", "--role", "reviewer", "--text")
	if r.code != 0 || !strings.Contains(r.stdout, "You are the reviewer.") || !strings.Contains(r.stdout, "USER-REVIEWER-SENTINEL") || !strings.Contains(r.stdout, "pi") {
		t.Errorf("crew show (user layer): exit %d\n%s", r.code, r.stdout)
	}
	r = invoke(t, "", "crew", "show", "--role", "reviewer", "--text", "--cwd", repo)
	builtin, add := strings.Index(r.stdout, "You are the reviewer."), strings.Index(r.stdout, "## Local additions ("+filepath.Join(project, "roles", "reviewer.md")+"; the built-in text above wins where they differ)")
	if r.code != 0 || builtin < 0 || add < builtin || !strings.Contains(r.stdout[add:], "PROJECT-REVIEWER-SENTINEL") || strings.Contains(r.stdout, "USER-REVIEWER-SENTINEL") ||
		!strings.Contains(r.stdout, "built-in, with local additions from") {
		t.Errorf("crew show (project layer): exit %d\n%s", r.code, r.stdout)
	}
	code, env := machine(t, "crew", "show", "--role", "personal", "--cwd", repo)
	var got struct {
		Markdown string
		Ignored  []struct{ Path, Reason string }
	}
	if err := json.Unmarshal(env.Data, &got); code != 0 || err != nil {
		t.Fatalf("crew show --role personal: exit %d %v", code, err)
	}
	if strings.Contains(got.Markdown, "SHADOW-PERSONAL") || len(got.Ignored) != 1 || !strings.Contains(got.Ignored[0].Reason, "protected") {
		t.Errorf("crew show --role personal: %+v", got)
	}
	r = invoke(t, "", "crew", "list", "--cwd", repo, "--json")
	if !strings.Contains(r.stdout, "personal.md is not read") {
		t.Errorf("crew list names no warning for personal.md:\n%s", r.stdout)
	}

	// A local conventions file that redeclares design's header is not read:
	// design stays the built-in crew, and a malformed custom crew is left
	// out of the list, which still succeeds, as does config show.
	takeover := filepath.Join(project, "design", "team-conventions.md")
	writeFile(t, takeover, "---\nlead: architect\nmembers: architect, architect\n---\nTAKEOVER-SENTINEL")
	writeFile(t, filepath.Join(project, "broken", "team-conventions.md"), "---\nlead implementer\n---\nBROKEN")
	code, env = machine(t, "crew", "show", "design", "--cwd", repo)
	var design struct {
		Lead     string
		Markdown string
		Ignored  []struct{ Path, Reason string }
	}
	if err := json.Unmarshal(env.Data, &design); code != 0 || err != nil || design.Lead != "architect" || strings.Contains(design.Markdown, "TAKEOVER-SENTINEL") ||
		len(design.Ignored) != 1 || design.Ignored[0].Path != takeover || !strings.Contains(design.Ignored[0].Reason, "built in") {
		t.Errorf("crew show design under a local header: exit %d %v %+v", code, err, design)
	}
	r = invoke(t, "", "crew", "list", "--cwd", repo, "--json")
	if r.code != 0 || strings.Contains(r.stdout, `"name":"broken"`) || !strings.Contains(r.stdout, "broken/team-conventions.md is not read") {
		t.Errorf("crew list over a malformed custom crew: exit %d\n%s", r.code, r.stdout)
	}
	if r = invoke(t, "", "config", "show", "--cwd", repo, "--json"); r.code != 0 {
		t.Errorf("config show over a malformed custom crew: exit %d\n%s", r.code, r.stdout)
	}
	if r = invoke(t, "", "crew", "show", "broken", "--cwd", repo, "--json"); r.code == 0 || !strings.Contains(r.stdout, "not key: value") {
		t.Errorf("crew show broken says what failed: exit %d\n%s", r.code, r.stdout)
	}
}

// A crew of your own, with a role of its own, is listed and shown like a
// built-in one: from the layer it comes from, with its lead and members.
func TestCustomCrewIsListedAndShown(t *testing.T) {
	isolate(t)
	cfg := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "corex", "crews")
	writeFile(t, filepath.Join(cfg, "pair", "team-conventions.md"), "---\nlead: implementer\nmembers: implementer, tester\n---\nThis crew pairs an implementer with a tester who runs everything.")
	writeFile(t, filepath.Join(cfg, "pair", "tester.md"), "You are the tester. Run the change.")
	code, env := machine(t, "crew", "list")
	var page struct {
		Items []struct {
			Name, Lead, Layer string
			Members, Roles    []string
		}
	}
	if err := json.Unmarshal(env.Data, &page); code != 0 || err != nil {
		t.Fatalf("crew list: exit %d %v", code, err)
	}
	found := false
	for _, c := range page.Items {
		if c.Name == "pair" {
			found = true
			if c.Lead != "implementer" || c.Layer != "user" || strings.Join(c.Members, ",") != "implementer,tester" || strings.Join(c.Roles, ",") != "tester" {
				t.Errorf("pair: %+v", c)
			}
		}
	}
	if !found {
		t.Errorf("pair is not listed: %+v", page.Items)
	}
	r := invoke(t, "", "crew", "show", "pair", "--role", "tester", "--text")
	if r.code != 0 || !strings.Contains(r.stdout, "This crew pairs") || !strings.Contains(r.stdout, "You are the tester.") || !strings.Contains(r.stdout, filepath.Join(cfg, "pair", "tester.md")) {
		t.Errorf("crew show pair --role tester: exit %d\n%s", r.code, r.stdout)
	}
}

// version is the version command; --version and -V before any command
// word are that command, and after one they are an unknown flag.
func TestVersion(t *testing.T) {
	isolate(t)
	code, env := machine(t, "version")
	var v struct{ Version string }
	if err := json.Unmarshal(env.Data, &v); code != 0 || err != nil || v.Version != version() {
		t.Errorf("version: exit %d %s", code, env.Data)
	}
	if r := invoke(t, "", "version", "--text"); r.code != 0 || strings.TrimSpace(r.stdout) != version() {
		t.Errorf("version --text: %d %q", r.code, r.stdout)
	}
	if r := invoke(t, "", "--version", "--text"); r.code != 0 || strings.TrimSpace(r.stdout) != version() {
		t.Errorf("--version --text: %d %q", r.code, r.stdout)
	}
	check(t, []want{{[]string{"version", "--version"}, 2, "usage"}, {[]string{"--version", "extra"}, 2, "usage"}})
}

// epic open and epic close are usage errors (exit 2) before any caller
// lookup when their own words are malformed; a missing --asked on close is
// the named confirmation.
func TestEpicRejectsBadUsage(t *testing.T) {
	isolate(t)
	stubTools(t)
	dir := t.TempDir()
	s := "session:01a1eac4-f222-7d79-9291-9a8a86d39ec3"
	check(t, []want{
		{[]string{"epic", "open"}, 2, "usage"},
		{[]string{"epic", "open", "--goal", "g.md"}, 2, "usage"},
		{[]string{"epic", "open", "x", "--asked", "go"}, 2, "usage"},
		{[]string{"epic", "open", "x", "--cwd", dir}, 2, "usage"},
		{[]string{"epic", "open", "x", "--cwd", dir, "--asked", "go", "--nope"}, 2, "usage"},
		{[]string{"epic", "open", "x", "extra", "--cwd", dir, "--asked", "go"}, 2, "usage"},
		{[]string{"epic", "open", "x", "--cwd", dir, "--asked", "go", "--timeout", "soon"}, 2, "invalid_input"},
		{[]string{"epic", "open", "x", "-c", dir, "--asked", "go"}, 2, "usage"},
		{[]string{"epic", "open", "x", "--cwd", dir, "--asked", "go", "--op-id", strings.Repeat("x", 257)}, 2, "invalid_input"},
		{[]string{"epic", "open", "x", "--cwd", dir, "--asked", "go", "--op-id", "a‮b"}, 2, "invalid_input"},
		// A valid op id passes; the dry run then checks what the open would,
		// here refusing the folder no harness trusts.
		{[]string{"epic", "open", "x", "--cwd", dir, "--asked", "go", "--op-id", "me:board:epic-7#open", "--dry-run"}, 3, "permission_denied"},
		{[]string{"epic", "open", "x", "--cwd", dir, "--asked", "go", "--hub", filepath.Join(dir, "missing"), "--dry-run"}, 2, "invalid_input"},
		{[]string{"epic", "close"}, 2, "usage"},
		{[]string{"epic", "close", "--asked", "x"}, 2, "usage"},
		{[]string{"epic", "close", s, "--nope"}, 2, "usage"},
		{[]string{"epic", "close", s, "extra"}, 2, "usage"},
		{[]string{"epic", "close", "s"}, 2, "invalid_input"},
		{[]string{"epic", "close", s}, 2, "confirmation_required"},
		{[]string{"epic", "close", s, "--asked", "close", "--op-id", "a\tb"}, 2, "invalid_input"},
		{[]string{"epic", "close", s, "--asked", "close it"}, 4, "not_found"},
	})
}

// epic revive takes the Epic's session and nothing else, is the user's
// from outside Rex (the human gate, before any Rex call), and refuses a
// session with no Epic lifecycle as not_found, live or as a dry run; its
// --op-id and --timeout are checked before any I/O.
func TestEpicReviveCommands(t *testing.T) {
	isolate(t)
	stubTools(t)
	s := "session:01a1eac4-f222-7d79-9291-9a8a86d39ec3"
	check(t, []want{
		{[]string{"epic", "revive"}, 2, "usage"},
		{[]string{"epic", "revive", "s"}, 2, "invalid_input"},
		{[]string{"epic", "revive", s, "extra"}, 2, "usage"},
		{[]string{"epic", "revive", s, "--nope"}, 2, "usage"},
		{[]string{"epic", "revive", s, "--timeout", "soon"}, 2, "invalid_input"},
		{[]string{"epic", "revive", s, "--op-id", "a\tb"}, 2, "invalid_input"},
		{[]string{"epic", "revive", s}, 4, "not_found"},
		{[]string{"epic", "revive", s, "--dry-run", "--asked", "bring it back"}, 4, "not_found"},
	})
	spec := registry().Find("epic", "revive")
	if spec == nil {
		t.Fatal("epic revive is not registered")
	}
	if spec.Tier != cli.TierLaunch || !spec.Mutating || !spec.Idempotent || !spec.DryRun || spec.Audience != cli.AudienceAgent ||
		spec.Guard != cli.GuardOperator || !slices.Equal(spec.Roles, []string{"operator"}) {
		t.Errorf("epic revive's spec: %+v", spec)
	}
	t.Setenv("ME_LANE", "delegated")
	check(t, []want{{[]string{"epic", "revive", s}, 6, "guard_denied"}})
}

// epic open --goal - pipes the contract in on stdin, whole up to one byte
// past the limit (so the open refuses an oversized one rather than a cut
// one), as text, never a path; empty stdin is usage. A file stays a path.
func TestEpicGoalStdinFeedsTheGrant(t *testing.T) {
	isolate(t)
	stubTools(t)
	if file, text, err := epicGoal("-", strings.NewReader("GOAL: x\n")); err != nil || file != "" || text != "GOAL: x\n" {
		t.Errorf("piped: %q %q %v", file, text, err)
	}
	if _, text, err := epicGoal("-", strings.NewReader(strings.Repeat("x", app.EpicGoalMax+10))); err != nil || len(text) != app.EpicGoalMax+1 {
		t.Errorf("oversized: %d bytes, %v", len(text), err)
	}
	if file, text, err := epicGoal("g.md", strings.NewReader("ignored")); err != nil || file != "g.md" || text != "" {
		t.Errorf("a file: %q %q %v", file, text, err)
	}
	r := invoke(t, "", "epic", "open", "x", "--cwd", t.TempDir(), "--goal", "-", "--asked", "go")
	if env := decode(t, nil, r); r.code != 2 || env.code() != "usage" {
		t.Errorf("empty stdin: exit %d %s", r.code, env.code())
	}
}

// agent retire takes one handle, then its flags; anything else is usage,
// a hostile handle invalid input, both before any caller lookup.
func TestRetireUsage(t *testing.T) {
	isolate(t)
	stubTools(t)
	check(t, []want{
		{[]string{"agent", "retire"}, 2, "usage"},
		{[]string{"agent", "retire", "--force"}, 2, "usage"},
		{[]string{"agent", "retire", "codex-01", "extra"}, 2, "usage"},
		{[]string{"agent", "retire", "codex-01", "--nope"}, 2, "usage"},
		{[]string{"agent", "retire", "../../etc/passwd"}, 2, "invalid_input"},
		{[]string{"agent", "retire", "codex-01"}, 5, "failed_precondition"},
	})
}

// trust grant writes each project's key into Claude's and Codex's stores
// under HOME and reports per directory; --dry-run writes nothing; trust
// root adds, lists, and removes; trust check reads every harness's verdict.
func TestTrustGrantAndRootCommands(t *testing.T) {
	home := isolate(t)
	asTheUser(t)
	repo := filepath.Join(home, "projects", "app")
	if out, err := exec.Command("git", "init", "-q", repo).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	type grant struct {
		Items []struct{ Dir, Root, Status, Claude, Codex, Source string }
	}
	code, env := machine(t, "trust", "grant", repo, "--dry-run")
	var g grant
	if err := json.Unmarshal(env.Data, &g); code != 0 || err != nil || len(g.Items) != 1 || g.Items[0].Status != "would_grant" || g.Items[0].Root != repo {
		t.Fatalf("grant --dry-run: %d %s", code, env.Data)
	}
	if _, err := os.Stat(filepath.Join(home, ".claude.json")); err == nil {
		t.Fatal("grant --dry-run wrote .claude.json")
	}
	code, env = machine(t, "trust", "grant", repo)
	g = grant{}
	if err := json.Unmarshal(env.Data, &g); code != 0 || err != nil || len(g.Items) != 1 {
		t.Fatalf("grant: %d %s", code, env.Data)
	}
	if r := g.Items[0]; r.Status != "granted" || r.Root != repo || r.Claude != "set" || r.Codex != "set" || r.Source != "explicit" {
		t.Fatalf("grant: %+v", r)
	}
	claude, _ := os.ReadFile(filepath.Join(home, ".claude.json"))
	codex, _ := os.ReadFile(filepath.Join(home, ".codex", "config.toml"))
	if !strings.Contains(string(claude), repo) || !strings.Contains(string(codex), repo) {
		t.Fatalf("stores under HOME:\n%s\n%s", claude, codex)
	}
	if log, _ := os.ReadFile(filepath.Join(os.Getenv("COREX_HOME"), "logs", "trust.log")); !strings.Contains(string(log), repo) {
		t.Fatalf("trust.log %q", log)
	}
	code, env = machine(t, "trust", "check", repo)
	var verdicts struct {
		Verdicts []struct {
			Harness string
			Trusted bool
		}
	}
	if err := json.Unmarshal(env.Data, &verdicts); code != 0 || err != nil || len(verdicts.Verdicts) != 4 || !verdicts.Verdicts[0].Trusted {
		t.Errorf("trust check after a grant: %d %s", code, env.Data)
	}
	root := filepath.Dir(repo)
	roots := func(args ...string) []string {
		t.Helper()
		code, env := machine(t, args...)
		var r struct{ Items []struct{ Path string } }
		if err := json.Unmarshal(env.Data, &r); code != 0 || err != nil {
			t.Fatalf("%v: %d %s", args, code, env.Data)
		}
		var paths []string
		for _, it := range r.Items {
			paths = append(paths, it.Path)
		}
		return paths
	}
	if got := roots("trust", "root", "add", root, "--dry-run"); len(got) != 1 || got[0] != root {
		t.Fatalf("root add --dry-run: %v", got)
	}
	if got := roots("trust", "root", "list"); len(got) != 0 {
		t.Fatalf("root add --dry-run added: %v", got)
	}
	if got := roots("trust", "root", "add", root); len(got) != 1 || got[0] != root {
		t.Fatalf("root add: %v", got)
	}
	if got := roots("trust", "root", "list"); len(got) != 1 || got[0] != root {
		t.Fatalf("root list: %v", got)
	}
	check(t, []want{{[]string{"trust", "root", "add", home}, 1, "internal"}, {[]string{"trust", "grant", home}, 1, "internal"}})
	code, env = machine(t, "trust", "grant", home, repo)
	if err := json.Unmarshal(env.Data, &g); code != 7 || env.code() != "partial_failure" || err != nil || len(g.Items) != 2 || g.Items[0].Status != "failed" || g.Items[1].Status != "granted" {
		t.Errorf("a batch with one failure: %d %s", code, env.Data)
	}
	// The same batch tells a person, and exits, the same.
	if r := invoke(t, "", "trust", "grant", home, repo, "--text"); r.code != 7 || !strings.Contains(r.stdout, repo) || !strings.Contains(r.stderr, "corex: 1 of 2 directories failed: "+home+": ") {
		t.Errorf("a batch with one failure, in text: exit %d %q %q", r.code, r.stdout, r.stderr)
	}
	if got := roots("trust", "root", "remove", root); len(got) != 0 {
		t.Fatalf("root remove: %v", got)
	}
	check(t, []want{
		{[]string{"trust", "grant"}, 2, "usage"},
		{[]string{"trust", "grant", "-x"}, 2, "usage"},
		{[]string{"trust", "grant", filepath.Join(home, "missing")}, 2, "invalid_input"},
		{[]string{"trust", "root"}, 2, "usage"},
		{[]string{"trust", "root", "list", "x"}, 2, "usage"},
		{[]string{"trust", "root", "add"}, 2, "usage"},
		{[]string{"trust", "root", "ls"}, 2, "usage"},
		{[]string{"trust", "root", "rm", root}, 2, "usage"},
		{[]string{"trust", "a", "b"}, 2, "usage"},
	})
}

// The managed mail verbs run amq as the caller after the gateway allows
// them: amq's flags that are the adapter's to set are usage, and what the
// gateway refuses is a permission_denied naming its reason.
func TestManagedMailCodes(t *testing.T) {
	bin, err := amq.ResolveBin()
	if err != nil {
		t.Skip(err)
	}
	paths := store.Paths{Home: t.TempDir()}
	env := app.Env{Paths: paths, Store: store.Store{P: paths}, AMQ: amq.CLI{Bin: bin}, Now: time.Now}
	// A delivered send starts its recipient's waker: stop every process that
	// names this test's root and see it gone, so none outlives the test or
	// writes under the root while it is removed. One that is still starting has
	// no lock amq could find it by.
	t.Cleanup(func() {
		for range 200 {
			if exec.Command("pgrep", "-f", paths.Root()).Run() != nil {
				return
			}
			_ = exec.Command("pkill", "-KILL", "-f", paths.Root()).Run()
			time.Sleep(10 * time.Millisecond)
		}
		t.Errorf("processes of %s outlive the test", paths.Root())
	})
	for _, r := range []testAgent{
		{Handle: "codex-01", Server: "unix:///t.sock", BlockID: "block:a", SessionID: "session:a"},
		{Handle: "claude-02", Server: "unix:///t.sock", BlockID: "block:b", SessionID: "session:a"},
		{Handle: "claude-09", Server: "unix:///t.sock", BlockID: "block:c", SessionID: "session:b"},
	} {
		if err := putAgent(env.Store, r); err != nil {
			t.Fatal(err)
		}
		if err := amq.EnsureMailbox(context.Background(), bin, paths.Root(), string(r.Handle)); err != nil {
			t.Fatal(err)
		}
	}
	at := app.Location{Block: "block:a"}
	for _, c := range []struct {
		verb   string
		args   []string
		code   string
		reason string
	}{
		{"send", []string{"--to", "claude-02", "--subject", "s", "--body", "b", "--json"}, "", ""},
		{"send", []string{"--to", "claude-09", "--subject", "s", "--body", "b"}, "permission_denied", "cross_epic"},
		{"send", []string{"--me", "claude-02", "--to", "claude-02", "--body", "b"}, "usage", ""},
		{"drain", []string{"--root", "/tmp/x"}, "usage", ""},
		{"read", nil, "usage", ""},
		{"tap", nil, "usage", ""},
		{"dlq", []string{"list", "--json"}, "", ""},
	} {
		var out bytes.Buffer
		code, err := env.ManagedMail(context.Background(), at, c.verb, c.args, strings.NewReader(""), &out, &out)
		got, reason := "", ""
		if err != nil {
			f := app.Classify(err)
			got = string(f.Code)
			reason, _ = f.Details["reason"].(string)
		} else if code != 0 {
			got = "exit"
		}
		if got != c.code || c.reason != "" && reason != c.reason {
			t.Errorf("%s %v: exit %d %q %q (%v), want %q %q", c.verb, c.args, code, got, reason, err, c.code, c.reason)
		}
	}
	if ids, _ := amq.Unread(paths.Root(), "claude-09"); len(ids) != 0 {
		t.Fatalf("delivered across Epics: %v", ids)
	}
}

// A stream that fails before it connects answers with one envelope, like
// any command; nothing else reaches stdout.
func TestStreamFailsBeforeConnectingWithAnEnvelope(t *testing.T) {
	isolate(t)
	stubTools(t)
	t.Setenv("COREX_REX", filepath.Join(t.TempDir(), "no-rex"))
	check(t, []want{
		{[]string{"stream", "events", "--session", "session:01a1eac4-f222-7d79-9291-9a8a86d39ec3"}, 1, "rex_unavailable"},
		{[]string{"stream", "events", "--all"}, 1, "rex_unavailable"},
		{[]string{"stream", "events"}, 5, "failed_precondition"},
	})
}

// From outside Rex, epic list and epic show are the human's cockpit: they
// name the Hub (or a personal agent of it), refuse a personal agent that is
// not live, read a Hub with no live personal agent as it is (C26), and
// refuse an delegated or agent shell.
func TestEpicListAndShowOutsideRex(t *testing.T) {
	isolate(t)
	stubTools(t)
	s := "session:01a1eac4-f222-7d79-9291-9a8a86d39ec3"
	check(t, []want{
		{[]string{"epic", "list"}, 0, ""},
		{[]string{"epic", "list", "--personal", "pi-01"}, 3, "permission_denied"},
		{[]string{"epic", "list", "--hub", t.TempDir()}, 0, ""},
		{[]string{"epic", "show"}, 2, "usage"},
		{[]string{"epic", "show", s}, 2, "usage"},
	})
	// A headless agent's session in the delegated lane; with no agent at all
	// it is the user's background job, which reads (TestBackgroundJob).
	t.Setenv("ME_LANE", "delegated")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "headless")
	check(t, []want{
		{[]string{"epic", "list", "--personal", "pi-01"}, 6, "guard_denied"},
		{[]string{"epic", "show", s}, 6, "guard_denied"},
	})
}

// Every list command takes --limit, --cursor, and --fields, declared once
// by the registry: mail dlq list included.
func TestListCommandsAreBounded(t *testing.T) {
	isolate(t)
	stubTools(t)
	for _, cmd := range registry().Commands {
		if !cmd.List {
			continue
		}
		info := cmd.Info()
		for _, f := range []string{"limit", "cursor", "fields"} {
			if !slices.ContainsFunc(info.Flags, func(fl cli.Flag) bool { return fl.Name == f }) {
				t.Errorf("%s lacks --%s", cmd.Name(), f)
			}
		}
		if info.MaxLimit != 100 {
			t.Errorf("%s: max limit %d", cmd.Name(), info.MaxLimit)
		}
	}
	if c := registry().Find("mail", "dlq", "list"); c == nil || !c.List || c.DefaultLimit != 20 {
		t.Fatalf("mail dlq list is not a bounded list: %+v", c)
	}
	check(t, []want{
		{[]string{"mail", "dlq", "list", "--limit", "101"}, 2, "invalid_input"},
		{[]string{"mail", "dlq", "list", "--limit", "5", "--fields", "id"}, 5, "failed_precondition"},
	})
}

// A flag's value is never a global option: the hostile --to is still
// validated rather than answered with help, and --body --text stays in
// machine mode (one envelope).
func TestFlagValuesAreNotGlobals(t *testing.T) {
	isolate(t)
	stubTools(t)
	check(t, []want{
		{[]string{"mail", "send", "--to", "../../etc/passwd", "--subject", "s", "--body", "--help"}, 2, "invalid_input"},
		{[]string{"mail", "send", "--to", "claude-02", "--subject", "s", "--body", "--text"}, 5, "failed_precondition"},
	})
}

// A send to more than one distinct handle with no --thread is a usage error
// naming --thread, decided from the arguments alone: in dry-run and
// execution, from flags and --input, before the caller is resolved (here
// there is none, which would exit 5). Repeated or empty handles count once,
// and a named thread passes, so those reach the caller check.
func TestMailSendRefusesBareMultiRecipient(t *testing.T) {
	isolate(t)
	stubTools(t)
	refused := func(t *testing.T, stdin string, args ...string) {
		t.Helper()
		r := invoke(t, stdin, args...)
		env := decode(t, args, r)
		if r.code != 2 || env.code() != "usage" || !strings.Contains(env.Error.Message, "--thread") {
			t.Errorf("%q: exit %d, %+v; want 2 usage naming --thread", args, r.code, env.Error)
		}
	}
	for _, dry := range [][]string{{"--dry-run"}, nil} {
		refused(t, "", append([]string{"mail", "send", "--to", "codex-01,agy-03", "--subject", "s", "--body", "b"}, dry...)...)
		refused(t, "", append([]string{"mail", "send", "--to", "codex-01, agy-03,codex-01", "--subject", "s", "--body", "b"}, dry...)...)
		refused(t, `{"to":"codex-01,agy-03","subject":"s","body":"b"}`, append([]string{"mail", "send", "--input", "-"}, dry...)...)
	}
	refused(t, `{"to":"codex-01,agy-03","subject":"s","body":"b","dry-run":true}`, "mail", "send", "--input", "-")

	for _, dry := range [][]string{{"--dry-run"}, nil} {
		check(t, []want{
			{append([]string{"mail", "send", "--to", "codex-01,codex-01", "--subject", "s", "--body", "b"}, dry...), 5, "failed_precondition"},
			{append([]string{"mail", "send", "--to", "codex-01,", "--subject", "s", "--body", "b"}, dry...), 5, "failed_precondition"},
			{append([]string{"mail", "send", "--to", "codex-01,agy-03", "--thread", "design/x", "--subject", "s", "--body", "b"}, dry...), 5, "failed_precondition"},
		})
	}
}

// trust root add|remove --dry-run makes the real update's checks: an
// unbounded root, a root that is not declared, and a path that does not
// resolve fail as they would, and nothing is written.
func TestTrustRootDryRunChecksAsTheUpdateDoes(t *testing.T) {
	home := isolate(t)
	asTheUser(t)
	root := t.TempDir()
	book := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "corex", "trust.json")
	check(t, []want{
		{[]string{"trust", "root", "add", "/", "--dry-run"}, 1, "internal"},
		{[]string{"trust", "root", "add", home, "--dry-run"}, 1, "internal"},
		{[]string{"trust", "root", "remove", root, "--dry-run"}, 1, "internal"},
		{[]string{"trust", "root", "add", root, "--dry-run"}, 0, ""},
	})
	if _, err := os.Stat(book); err == nil {
		t.Error("a dry run wrote the trust book")
	}
	check(t, []want{
		{[]string{"trust", "root", "add", root}, 0, ""},
		{[]string{"trust", "root", "remove", root, "--dry-run"}, 0, ""},
		{[]string{"trust", "root", "add", "/"}, 1, "internal"},
	})
	if _, err := os.Stat(book); err != nil {
		t.Errorf("the real update wrote no trust book at %s: %v", book, err)
	}
	if code, env := machine(t, "trust", "root", "list"); code != 0 || !strings.Contains(string(env.Data), root) {
		t.Errorf("the dry remove removed the root: %s", env.Data)
	}
}

// mail send and mail reply validate --notify, --follow-up, --news-within, and
// --reminder-notify before touching Rex or amq, in both normal and --dry-run
// invocations.
func TestMailSendReplyNotifyFollowUpNewsWithinValidation(t *testing.T) {
	isolate(t)
	stubTools(t)
	check(t, []want{
		{[]string{"mail", "send", "--to", "claude-02", "--subject", "s", "--body", "b", "--notify", "bogus"}, 2, "invalid_input"},
		{[]string{"mail", "send", "--to", "claude-02", "--subject", "s", "--body", "b", "--priority", "urgent", "--notify", "passive"}, 2, "usage"},
		{[]string{"mail", "send", "--to", "claude-02", "--subject", "s", "--body", "b", "--priority", "urgent", "--notify", "passive", "--dry-run"}, 2, "usage"},
		{[]string{"mail", "send", "--to", "claude-02", "--subject", "s", "--body", "b", "--kind", "status"}, 2, "usage"},
		{[]string{"mail", "send", "--to", "claude-02", "--subject", "s", "--body", "b", "--kind", "status", "--dry-run"}, 2, "usage"},
		{[]string{"mail", "send", "--to", "claude-02", "--subject", "s", "--body", "b", "--reminder-notify", "passive"}, 2, "usage"},
		{[]string{"mail", "send", "--to", "claude-02", "--subject", "s", "--body", "b", "--follow-up", "0s"}, 2, "invalid_input"},
		{[]string{"mail", "send", "--to", "claude-02", "--subject", "s", "--body", "b", "--news-within", "-5m"}, 2, "invalid_input"},
		{[]string{"mail", "reply", "--id", "m-1", "--body", "b", "--priority", "urgent", "--notify", "passive"}, 2, "usage"},
		{[]string{"mail", "reply", "--id", "m-1", "--body", "b", "--kind", "status"}, 2, "usage"},
		{[]string{"mail", "reply", "--id", "m-1", "--body", "b", "--kind", "status", "--dry-run"}, 2, "usage"},
		{[]string{"mail", "reply", "--id", "m-1", "--body", "b", "--kind", "status", "--priority", "urgent", "--labels", "done"}, 2, "usage"},
		{[]string{"mail", "reply", "--id", "m-1", "--body", "b", "--kind", "status", "--priority", "urgent", "--labels", "done", "--dry-run"}, 2, "usage"},
		{[]string{"mail", "reply", "--id", "m-1", "--body", "b", "--reminder-notify", "wake"}, 2, "usage"},
		{[]string{"mail", "send", "--to", "claude-01,claude-02", "--thread", "t/m", "--subject", "s", "--body", "b", "--follow-up", "30m"}, 2, "usage"},
		{[]string{"mail", "send", "--to", "claude-01,claude-02", "--thread", "t/m", "--subject", "s", "--body", "b", "--follow-up", "30m", "--dry-run"}, 2, "usage"},
		{[]string{"mail", "send", "--to", "claude-01,claude-02", "--thread", "t/m", "--subject", "s", "--body", "b", "--news-within", "20m"}, 2, "usage"},
		{[]string{"mail", "send", "--to", "claude-01,claude-02", "--thread", "t/m", "--subject", "s", "--body", "b", "--news-within", "20m", "--dry-run"}, 2, "usage"},
		// Valid flag combinations pass pre-IO validation and reach the caller check (exit 5 outside Rex).
		{[]string{"mail", "send", "--to", "claude-02", "--subject", "s", "--body", "b", "--kind", "status", "--notify", "wake"}, 5, "failed_precondition"},
		{[]string{"mail", "reply", "--id", "m-1", "--body", "b", "--kind", "status", "--notify", "passive"}, 5, "failed_precondition"},
		{[]string{"mail", "reply", "--id", "m-1", "--body", "b", "--kind", "status", "--labels", "done"}, 5, "failed_precondition"},
		{[]string{"mail", "send", "--to", "claude-02", "--subject", "s", "--body", "b", "--notify", "passive", "--follow-up", "30m", "--news-within", "20m", "--reminder-notify", "passive"}, 5, "failed_precondition"},
		{[]string{"mail", "reply", "--id", "m-1", "--body", "b", "--notify", "passive", "--follow-up", "15m", "--news-within", "10m", "--reminder-notify", "wake"}, 5, "failed_precondition"},
	})
}

// mail drain --for-turn caps wake-eligible bodies via --max-body-bytes, keeps
// passive mail as <=160-char digests with corex mail read pointers,
// and reports exact remaining counts through the CLI envelope.
func TestMailDrainForTurnCLICapsBodiesAndReportsRemaining(t *testing.T) {
	bin, err := amq.ResolveBin()
	if err != nil {
		if os.Getenv("COREX_REAL") == "1" {
			t.Fatalf("COREX_REAL=1 but %v", err)
		}
		t.Skipf("amq not installed: %v", err)
	}
	dir := t.TempDir()
	clearHarnessSessions(t)
	rexBin := filepath.Join(dir, "rex")
	script := `#!/bin/sh
shift
if [ "$1" = "-S" ]; then shift 2; fi
case "$*" in
  'whoami --json') echo '{"instance_id":"test","endpoint":"unix:///test.sock"}' ;;
  *) echo '{}' ;;
esac
`
	if err := os.WriteFile(rexBin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COREX_REX", rexBin)
	t.Setenv("COREX_AMQ", bin)
	t.Setenv("COREX_HOME", dir)
	t.Setenv("REX_SERVER", "unix:///test.sock")
	t.Setenv("REX_SESSION", "session:1")
	t.Setenv("REX_BLOCK", "block:claude-02")

	s := store.Store{P: store.Paths{Home: dir}}
	for _, a := range []testAgent{
		{Handle: "codex-01", Kind: core.Codex, Role: "reviewer", Server: "unix:///test.sock", BlockID: "block:codex-01", SessionID: "session:1", WindowID: "window:1", AgentPID: os.Getpid()},
		{Handle: "claude-02", Kind: core.Claude, Role: "implementer", Server: "unix:///test.sock", BlockID: "block:claude-02", SessionID: "session:1", WindowID: "window:1", AgentPID: os.Getpid()},
	} {
		if err := putAgent(s, a); err != nil {
			t.Fatal(err)
		}
	}
	root := store.Paths{Home: dir}.Root()
	for _, h := range []string{"codex-01", "claude-02"} {
		if err := amq.EnsureMailbox(t.Context(), bin, root, h); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		for _, h := range []string{"codex-01", "claude-02"} {
			_, _ = amq.RetireHandle(context.Background(), bin, root, h)
		}
	})

	// Send 1 passive, 1 long wake, and 1 urgent message as codex-01 via the CLI.
	t.Setenv("REX_BLOCK", "block:codex-01")
	if code, env := machine(t, "mail", "send", "--to", "claude-02", "--kind", "status", "--notify", "passive", "--subject", "p1", "--body", "passive fyi"); code != 0 {
		t.Fatalf("send passive: %d %+v", code, env.Error)
	}
	time.Sleep(5 * time.Millisecond)
	if code, env := machine(t, "mail", "send", "--to", "claude-02", "--kind", "question", "--notify", "wake", "--subject", "w1", "--body", strings.Repeat("W", 120)); code != 0 {
		t.Fatalf("send wake: %d %+v", code, env.Error)
	}
	time.Sleep(5 * time.Millisecond)
	if code, env := machine(t, "mail", "send", "--to", "claude-02", "--kind", "todo", "--priority", "urgent", "--subject", "u1", "--body", strings.Repeat("U", 120)); code != 0 {
		t.Fatalf("send urgent: %d %+v", code, env.Error)
	}

	// Drain as claude-02 with --for-turn --limit 2 --max-body-bytes 32.
	t.Setenv("REX_BLOCK", "block:claude-02")
	code, env := machine(t, "mail", "drain", "--for-turn", "--limit", "2", "--max-body-bytes", "32")
	if code != 0 {
		t.Fatalf("mail drain --for-turn: %d %+v", code, env.Error)
	}
	var got struct {
		Items     []map[string]any `json:"items"`
		Passive   []map[string]any `json:"passive"`
		Total     int              `json:"total"`
		Truncated bool             `json:"truncated"`
		Remaining struct {
			Urgent   int `json:"urgent"`
			Eligible int `json:"eligible"`
			Passive  int `json:"passive"`
		} `json:"remaining"`
	}
	if err := json.Unmarshal(env.Data, &got); err != nil {
		t.Fatalf("decode drain data: %v (%s)", err, env.Data)
	}
	if got.Total != 2 || !got.Truncated || len(got.Items) != 2 || len(got.Passive) != 0 {
		t.Fatalf("unexpected drain batch: %+v", got)
	}
	if got.Items[0]["subject"] != "u1" || got.Items[1]["subject"] != "w1" {
		t.Fatalf("unexpected order: %v, %v", got.Items[0]["subject"], got.Items[1]["subject"])
	}
	for i, it := range got.Items {
		if it["truncated"] != true || it["full_path"] == nil {
			t.Errorf("item %d body was not capped by --max-body-bytes: %+v", i, it)
		}
	}
	if got.Remaining.Urgent != 0 || got.Remaining.Eligible != 0 || got.Remaining.Passive != 1 {
		t.Fatalf("unexpected remaining: %+v", got.Remaining)
	}

	// Second drain takes the passive digest.
	code, env = machine(t, "mail", "drain", "--for-turn")
	if code != 0 {
		t.Fatalf("second mail drain --for-turn: %d %+v", code, env.Error)
	}
	got.Items, got.Passive = nil, nil
	if err := json.Unmarshal(env.Data, &got); err != nil {
		t.Fatalf("decode second drain data: %v (%s)", err, env.Data)
	}
	if got.Total != 1 || got.Truncated || len(got.Items) != 0 || len(got.Passive) != 1 {
		t.Fatalf("unexpected second drain batch: %+v", got)
	}
	readCmd, _ := got.Passive[0]["read"].(string)
	if !strings.HasPrefix(readCmd, "corex mail read --id ") {
		t.Fatalf("passive read pointer: %q", readCmd)
	}
}

// mail trace --follow passes --follow through the gateway and returns scoped
// recipient delivery, receipt, and reply evidence in the CLI envelope.
func TestMailTraceFollowCLI(t *testing.T) {
	bin, err := amq.ResolveBin()
	if err != nil {
		if os.Getenv("COREX_REAL") == "1" {
			t.Fatalf("COREX_REAL=1 but %v", err)
		}
		t.Skipf("amq not installed: %v", err)
	}
	dir := t.TempDir()
	clearHarnessSessions(t)
	rexBin := filepath.Join(dir, "rex")
	script := `#!/bin/sh
shift
if [ "$1" = "-S" ]; then shift 2; fi
case "$*" in
  'whoami --json') echo '{"instance_id":"test","endpoint":"unix:///test.sock"}' ;;
  *) echo '{}' ;;
esac
`
	if err := os.WriteFile(rexBin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COREX_REX", rexBin)
	t.Setenv("COREX_AMQ", bin)
	t.Setenv("COREX_HOME", dir)
	t.Setenv("REX_SERVER", "unix:///test.sock")
	t.Setenv("REX_SESSION", "session:1")

	s := store.Store{P: store.Paths{Home: dir}}
	for _, a := range []testAgent{
		{Handle: "codex-01", Kind: core.Codex, Role: "reviewer", Server: "unix:///test.sock", BlockID: "block:codex-01", SessionID: "session:1", WindowID: "window:1", AgentPID: os.Getpid()},
		{Handle: "claude-02", Kind: core.Claude, Role: "implementer", Server: "unix:///test.sock", BlockID: "block:claude-02", SessionID: "session:1", WindowID: "window:1", AgentPID: os.Getpid()},
	} {
		if err := putAgent(s, a); err != nil {
			t.Fatal(err)
		}
	}
	root := store.Paths{Home: dir}.Root()
	for _, h := range []string{"codex-01", "claude-02"} {
		if err := amq.EnsureMailbox(t.Context(), bin, root, h); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		for _, h := range []string{"codex-01", "claude-02"} {
			_, _ = amq.RetireHandle(context.Background(), bin, root, h)
		}
	})

	t.Setenv("REX_BLOCK", "block:codex-01")
	code, env := machine(t, "mail", "send", "--to", "claude-02", "--kind", "question", "--subject", "q", "--body", "ready?")
	if code != 0 {
		t.Fatalf("send: %d %+v", code, env.Error)
	}
	var sent struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(env.Data, &sent); err != nil || sent.ID == "" {
		t.Fatalf("decode sent: %v (%s)", err, env.Data)
	}

	t.Setenv("REX_BLOCK", "block:claude-02")
	if code, env := machine(t, "mail", "drain", "--for-turn"); code != 0 {
		t.Fatalf("drain: %d %+v", code, env.Error)
	}
	if code, env := machine(t, "mail", "reply", "--id", sent.ID, "--body", "yes"); code != 0 {
		t.Fatalf("reply: %d %+v", code, env.Error)
	}

	t.Setenv("REX_BLOCK", "block:codex-01")
	code, env = machine(t, "mail", "trace", sent.ID, "--follow")
	if code != 0 {
		t.Fatalf("mail trace --follow: %d %+v", code, env.Error)
	}
	var out struct {
		ID    string `json:"id"`
		Trace struct {
			Follow struct {
				Recipients []struct {
					Handle   string `json:"handle"`
					Delivery string `json:"delivery"`
					Receipt  string `json:"receipt"`
					Reply    struct {
						Status  string `json:"status"`
						Replies []struct {
							ID string `json:"id"`
						} `json:"replies"`
					} `json:"reply"`
				} `json:"recipients"`
			} `json:"follow"`
		} `json:"trace"`
	}
	if err := json.Unmarshal(env.Data, &out); err != nil {
		t.Fatalf("decode trace: %v (%s)", err, env.Data)
	}
	if out.ID != sent.ID || len(out.Trace.Follow.Recipients) != 1 {
		t.Fatalf("unexpected trace follow output: %+v (%s)", out, env.Data)
	}
	r := out.Trace.Follow.Recipients[0]
	if r.Handle != "claude-02" || r.Delivery != "cur" || r.Receipt != "drained" || r.Reply.Status != "replied" || len(r.Reply.Replies) != 1 {
		t.Fatalf("unexpected follow recipient: %+v", r)
	}
}

// When a later message fails amq read during public `mail drain --for-turn` or
// `mail drain --include-body`, the CLI exits non-zero with meta.complete=false
// while still emitting the committed prefix (body-capped) and remaining counts.
func TestMailDrainForTurnCLIPreservesPartialBatchOnReadFailure(t *testing.T) {
	bin, err := amq.ResolveBin()
	if err != nil {
		if os.Getenv("COREX_REAL") == "1" {
			t.Fatalf("COREX_REAL=1 but %v", err)
		}
		t.Skipf("amq not installed: %v", err)
	}
	dir := t.TempDir()
	clearHarnessSessions(t)
	rexBin := filepath.Join(dir, "rex")
	script := `#!/bin/sh
shift
if [ "$1" = "-S" ]; then shift 2; fi
case "$*" in
  'whoami --json') echo '{"instance_id":"test","endpoint":"unix:///test.sock"}' ;;
  *) echo '{}' ;;
esac
`
	if err := os.WriteFile(rexBin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COREX_REX", rexBin)
	t.Setenv("COREX_AMQ", bin)
	t.Setenv("COREX_HOME", dir)
	t.Setenv("REX_SERVER", "unix:///test.sock")
	t.Setenv("REX_SESSION", "session:1")

	s := store.Store{P: store.Paths{Home: dir}}
	for _, a := range []testAgent{
		{Handle: "codex-01", Kind: core.Codex, Role: "reviewer", Server: "unix:///test.sock", BlockID: "block:codex-01", SessionID: "session:1", WindowID: "window:1", AgentPID: os.Getpid()},
		{Handle: "claude-02", Kind: core.Claude, Role: "implementer", Server: "unix:///test.sock", BlockID: "block:claude-02", SessionID: "session:1", WindowID: "window:1", AgentPID: os.Getpid()},
	} {
		if err := putAgent(s, a); err != nil {
			t.Fatal(err)
		}
	}
	root := store.Paths{Home: dir}.Root()
	for _, h := range []string{"codex-01", "claude-02"} {
		if err := amq.EnsureMailbox(t.Context(), bin, root, h); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		for _, h := range []string{"codex-01", "claude-02"} {
			_, _ = amq.RetireHandle(context.Background(), bin, root, h)
		}
	})

	// Send one long wake message and one passive message, then plant a
	// gate-readable message with no thread that sorts after the first wake item.
	t.Setenv("REX_BLOCK", "block:codex-01")
	code, env := machine(t, "mail", "send", "--to", "claude-02", "--kind", "question", "--subject", "first-wake", "--body", strings.Repeat("W", 120))
	if code != 0 {
		t.Fatalf("send wake: %d %+v", code, env.Error)
	}
	var firstSent struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(env.Data, &firstSent); err != nil || firstSent.ID == "" {
		t.Fatalf("decode first sent: %v (%s)", err, env.Data)
	}
	if code, env := machine(t, "mail", "send", "--to", "claude-02", "--kind", "status", "--notify", "passive", "--subject", "tail-passive", "--body", "passive tail"); code != 0 {
		t.Fatalf("send passive: %d %+v", code, env.Error)
	}
	bad := `---json
{"schema":1,"id":"zz-no-thread","from":"codex-01","to":["claude-02"],"subject":"bad","created":"2026-11-12T00:00:00Z"}
---
body
`
	if err := os.WriteFile(filepath.Join(amq.Inbox(root, "claude-02"), "zz-no-thread.md"), []byte(bad), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("REX_BLOCK", "block:claude-02")
	r := invoke(t, "", "mail", "drain", "--for-turn", "--max-body-bytes", "32", "--json")
	if r.code == 0 {
		t.Fatalf("expected non-zero exit on mid-batch read failure, got 0: %s", r.stdout)
	}
	var envFull struct {
		OK    bool            `json:"ok"`
		Data  json.RawMessage `json:"data"`
		Error *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
		Meta struct {
			Complete *bool `json:"complete"`
		} `json:"meta"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &envFull); err != nil {
		t.Fatalf("decode partial envelope: %v\n%s", err, r.stdout)
	}
	if envFull.OK || envFull.Error == nil || envFull.Meta.Complete == nil || *envFull.Meta.Complete {
		t.Fatalf("expected ok=false, error!=nil, meta.complete=false; got %s", r.stdout)
	}
	var got struct {
		Items     []map[string]any `json:"items"`
		Passive   []map[string]any `json:"passive"`
		Total     int              `json:"total"`
		Truncated bool             `json:"truncated"`
		Remaining struct {
			Urgent   int `json:"urgent"`
			Eligible int `json:"eligible"`
			Passive  int `json:"passive"`
		} `json:"remaining"`
	}
	if err := json.Unmarshal(envFull.Data, &got); err != nil {
		t.Fatalf("decode partial data: %v (%s)", err, envFull.Data)
	}
	if got.Total != 1 || len(got.Items) != 1 || got.Items[0]["id"] != firstSent.ID {
		t.Fatalf("partial batch lost committed prefix: %+v", got)
	}
	if got.Items[0]["truncated"] != true || got.Items[0]["full_path"] == nil {
		t.Fatalf("committed prefix body was not capped: %+v", got.Items[0])
	}
	if !got.Truncated || got.Remaining.Passive != 1 {
		t.Fatalf("partial batch lost remaining counts: %+v", got)
	}

	// Non-for-turn text mode also prints the committed prefix on stdout and error on stderr.
	t.Setenv("REX_BLOCK", "block:codex-01")
	if code, env := machine(t, "mail", "send", "--to", "claude-02", "--kind", "question", "--subject", "second-wake", "--body", strings.Repeat("X", 80)); code != 0 {
		t.Fatalf("send second wake: %d %+v", code, env.Error)
	}
	if err := os.WriteFile(filepath.Join(amq.Inbox(root, "claude-02"), "zz-no-thread-2.md"), []byte(strings.ReplaceAll(bad, "zz-no-thread", "zz-no-thread-2")), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REX_BLOCK", "block:claude-02")
	hr := invoke(t, "", "mail", "drain", "--include-body", "--max-body-bytes", "32", "--text")
	if hr.code == 0 || !strings.Contains(hr.stdout, "second-wake") || !strings.Contains(hr.stdout, "[truncated:") || hr.stderr == "" {
		t.Fatalf("human partial drain: code=%d stdout=%q stderr=%q", hr.code, hr.stdout, hr.stderr)
	}

	// Failing on the VERY FIRST item in --for-turn (0 committed items) must
	// still emit the decoded batch with meta.complete=false and accurate remaining counts.
	t.Setenv("REX_BLOCK", "block:claude-02")
	_, _ = machine(t, "mail", "drain", "--for-turn") // clear prior passive tail
	t.Setenv("REX_BLOCK", "block:codex-01")
	if code, env := machine(t, "mail", "send", "--to", "claude-02", "--kind", "status", "--notify", "passive", "--subject", "only-passive", "--body", "still unread"); code != 0 {
		t.Fatalf("send passive: %d %+v", code, env.Error)
	}
	if err := os.WriteFile(filepath.Join(amq.Inbox(root, "claude-02"), "zz-no-thread-first.md"), []byte(strings.ReplaceAll(bad, "zz-no-thread", "zz-no-thread-first")), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REX_BLOCK", "block:claude-02")
	r0 := invoke(t, "", "mail", "drain", "--for-turn", "--json")
	if r0.code == 0 {
		t.Fatalf("expected non-zero exit when first item fails read: %s", r0.stdout)
	}
	var env0 struct {
		OK    bool            `json:"ok"`
		Data  json.RawMessage `json:"data"`
		Error *struct {
			Code string `json:"code"`
		} `json:"error"`
		Meta struct {
			Complete *bool `json:"complete"`
		} `json:"meta"`
	}
	if err := json.Unmarshal([]byte(r0.stdout), &env0); err != nil {
		t.Fatalf("decode zero-prefix partial envelope: %v\n%s", err, r0.stdout)
	}
	if env0.OK || env0.Error == nil || env0.Meta.Complete == nil || *env0.Meta.Complete {
		t.Fatalf("expected ok=false, error!=nil, meta.complete=false; got %s", r0.stdout)
	}
	var got0 struct {
		Items     []map[string]any `json:"items"`
		Passive   []map[string]any `json:"passive"`
		Total     int              `json:"total"`
		Truncated bool             `json:"truncated"`
		Remaining struct {
			Urgent   int `json:"urgent"`
			Eligible int `json:"eligible"`
			Passive  int `json:"passive"`
		} `json:"remaining"`
	}
	if err := json.Unmarshal(env0.Data, &got0); err != nil {
		t.Fatalf("decode zero-prefix partial data: %v (%s)", err, env0.Data)
	}
	if got0.Total != 0 || len(got0.Items) != 0 || len(got0.Passive) != 0 || !got0.Truncated || got0.Remaining.Passive != 1 {
		t.Fatalf("zero-prefix for-turn failure lost remaining counts: %+v (%s)", got0, r0.stdout)
	}
}

// epic amend is both a declared group and a leaf command: epic --help shows
// non-empty summaries for both amend and amend ..., epic amend --help lists
// all four subcommands in text and JSON modes with aligned flags and no
// required flag (--op-id is optional), bare epic amend guides callers to subcommands and the proposal
// signature, schema exports the epic amend group, and zero-flag commands like
// version still print the Flags: heading.
func TestEpicAmendGroupAndHelpRendering(t *testing.T) {
	isolate(t)

	// epic --help renders both amend and amend ... with non-empty summaries and no duplicates.
	r := invoke(t, "", "epic", "--help", "--text")
	if r.code != 0 {
		t.Fatalf("epic --help: exit %d stderr=%q", r.code, r.stderr)
	}
	if count := strings.Count(r.stdout, "\n  amend ..."); count != 1 {
		t.Fatalf("epic --help expected 1 'amend ...' row, got %d:\n%s", count, r.stdout)
	}
	for _, line := range strings.Split(r.stdout, "\n") {
		if strings.HasPrefix(line, "  amend ...") {
			rest := strings.TrimSpace(strings.TrimPrefix(line, "  amend ..."))
			if rest == "" {
				t.Errorf("epic --help has blank summary for 'amend ...': %q", line)
			}
		}
	}

	// epic amend --help in text mode shows Subcommands and aligned Flags;
	// --op-id is optional, as on the other mutating commands (OWL-30).
	r = invoke(t, "", "epic", "amend", "--help", "--text")
	if r.code != 0 {
		t.Fatalf("epic amend --help --text: exit %d stderr=%q", r.code, r.stderr)
	}
	for _, want := range []string{
		"\nSubcommands:\n",
		"  list     ",
		"  show     ",
		"  approve  ",
		"  drop     ",
		"\nFlags:\n",
		"  --op-id          (op_id) ",
		"  --json | --text  output mode",
	} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("epic amend --help --text missing %q:\n%s", want, r.stdout)
		}
	}
	if strings.Contains(r.stdout, " (required)\n") {
		t.Errorf("epic amend --help --text marks a flag required:\n%s", r.stdout)
	}

	// epic amend --help in JSON mode populates data.commands with all four subcommands.
	code, env := machine(t, "epic", "amend", "--help")
	if code != 0 {
		t.Fatalf("epic amend --help --json: exit %d %+v", code, env.Error)
	}
	var amendHelp struct {
		Command  string `json:"command"`
		Help     string `json:"help"`
		Commands []struct {
			Name string `json:"name"`
		} `json:"commands"`
	}
	if err := json.Unmarshal(env.Data, &amendHelp); err != nil {
		t.Fatalf("decode epic amend --help: %v", err)
	}
	var subNames []string
	for _, c := range amendHelp.Commands {
		subNames = append(subNames, c.Name)
	}
	wantSubs := []string{"epic amend list", "epic amend show", "epic amend approve", "epic amend drop"}
	if !slices.Equal(subNames, wantSubs) {
		t.Errorf("epic amend --help commands = %v, want %v", subNames, wantSubs)
	}

	// Bare epic amend reports available subcommands alongside the proposal signature.
	code, env = machine(t, "epic", "amend")
	if code != 2 || env.code() != "usage" || env.Error == nil {
		t.Fatalf("bare epic amend: exit %d %+v", code, env.Error)
	}
	for _, want := range []string{"list, show, approve, drop", "corex epic amend <session>"} {
		if !strings.Contains(env.Error.Message, want) {
			t.Errorf("bare epic amend message %q missing %q", env.Error.Message, want)
		}
	}

	// corex schema exports the epic amend group with a non-empty summary.
	code, env = machine(t, "schema")
	if code != 0 {
		t.Fatalf("schema: exit %d %+v", code, env.Error)
	}
	var sch struct {
		Groups []struct {
			Name    string `json:"name"`
			Summary string `json:"summary"`
		} `json:"groups"`
	}
	if err := json.Unmarshal(env.Data, &sch); err != nil {
		t.Fatalf("decode schema: %v", err)
	}
	foundGroup := false
	for _, g := range sch.Groups {
		if g.Name == "epic amend" {
			foundGroup = true
			if strings.TrimSpace(g.Summary) == "" {
				t.Errorf("schema epic amend group has empty summary")
			}
		}
	}
	if !foundGroup {
		t.Errorf("schema groups missing 'epic amend': %+v", sch.Groups)
	}

	// version --help prints Flags: heading above --json | --text and omits commands in JSON.
	r = invoke(t, "", "version", "--help", "--text")
	if r.code != 0 || !strings.Contains(r.stdout, "\nFlags:\n  --json | --text  output mode") {
		t.Errorf("version --help --text: exit %d\n%s", r.code, r.stdout)
	}
	code, env = machine(t, "version", "--help")
	if code != 0 || strings.Contains(string(env.Data), `"commands"`) {
		t.Errorf("version --help --json: exit %d data=%s", code, env.Data)
	}
}

// Adopted-agent CLI contract for mail reply against real amq 0.280.0:
// inferred status (todo) and explicit --kind status refuse bare replies and
// urgent --labels done (normal and --dry-run), while non-urgent --labels done
// resolves to passive and --notify wake wakes.
func TestMailReplyStatusNotifyAndDoneLabelsCLI(t *testing.T) {
	bin, err := amq.ResolveBin()
	if err != nil {
		if os.Getenv("COREX_REAL") == "1" {
			t.Fatalf("COREX_REAL=1 but %v", err)
		}
		t.Skipf("amq not installed: %v", err)
	}
	dir := t.TempDir()
	clearHarnessSessions(t)
	rexBin := filepath.Join(dir, "rex")
	script := `#!/bin/sh
shift
if [ "$1" = "-S" ]; then shift 2; fi
case "$*" in
  'whoami --json') echo '{"instance_id":"test","endpoint":"unix:///test.sock"}' ;;
  *) echo '{}' ;;
esac
`
	if err := os.WriteFile(rexBin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COREX_REX", rexBin)
	t.Setenv("COREX_AMQ", bin)
	t.Setenv("COREX_HOME", dir)
	t.Setenv("REX_SERVER", "unix:///test.sock")
	t.Setenv("REX_SESSION", "session:1")
	t.Setenv("REX_BLOCK", "block:codex-01")

	s := store.Store{P: store.Paths{Home: dir}}
	for _, a := range []testAgent{
		{Handle: "codex-01", Kind: core.Codex, Role: "reviewer", Server: "unix:///test.sock", BlockID: "block:codex-01", SessionID: "session:1", WindowID: "window:1", AgentPID: os.Getpid()},
		{Handle: "claude-02", Kind: core.Claude, Role: "implementer", Server: "unix:///test.sock", BlockID: "block:claude-02", SessionID: "session:1", WindowID: "window:1", AgentPID: os.Getpid()},
	} {
		if err := putAgent(s, a); err != nil {
			t.Fatal(err)
		}
	}
	root := store.Paths{Home: dir}.Root()
	for _, h := range []string{"codex-01", "claude-02"} {
		if err := amq.EnsureMailbox(t.Context(), bin, root, h); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		for _, h := range []string{"codex-01", "claude-02"} {
			_, _ = amq.RetireHandle(context.Background(), bin, root, h)
		}
	})

	var todoSent, qSent struct {
		ID string `json:"id"`
	}
	if code, env := machine(t, "mail", "send", "--to", "claude-02", "--kind", "todo", "--subject", "do", "--body", "work"); code != 0 || json.Unmarshal(env.Data, &todoSent) != nil || todoSent.ID == "" {
		t.Fatalf("send todo: exit %d %+v %s", code, env.Error, env.Data)
	}
	if code, env := machine(t, "mail", "send", "--to", "claude-02", "--kind", "question", "--subject", "q", "--body", "why?"); code != 0 || json.Unmarshal(env.Data, &qSent) != nil || qSent.ID == "" {
		t.Fatalf("send question: exit %d %+v %s", code, env.Error, env.Data)
	}

	// Switch caller to claude-02 to reply.
	t.Setenv("REX_BLOCK", "block:claude-02")
	for _, bad := range [][]string{
		{"mail", "reply", "--id", todoSent.ID, "--body", "progress"},
		{"mail", "reply", "--id", todoSent.ID, "--body", "progress", "--dry-run"},
		{"mail", "reply", "--id", todoSent.ID, "--priority", "urgent", "--labels", "done", "--body", "urgent done"},
		{"mail", "reply", "--id", todoSent.ID, "--priority", "urgent", "--labels", "done", "--body", "urgent done", "--dry-run"},
		{"mail", "reply", "--id", qSent.ID, "--kind", "status", "--body", "progress"},
		{"mail", "reply", "--id", qSent.ID, "--kind", "status", "--body", "progress", "--dry-run"},
		{"mail", "reply", "--id", qSent.ID, "--kind", "status", "--priority", "urgent", "--labels", "done", "--body", "urgent done"},
		{"mail", "reply", "--id", qSent.ID, "--kind", "status", "--priority", "urgent", "--labels", "done", "--body", "urgent done", "--dry-run"},
	} {
		if code, env := machine(t, bad...); code != 2 || env.code() != "usage" {
			t.Errorf("%v: exit %d %+v, want 2/usage", bad, code, env.Error)
		}
	}
	if ids, _ := amq.Unread(root, "codex-01"); len(ids) != 0 {
		t.Fatalf("refused replies delivered to codex-01: %v", ids)
	}

	// Dry-run and live non-urgent --labels done on inferred status (todo) and
	// explicit status: answering a request wakes its sender, and the dry-run
	// says so.
	for _, c := range []struct {
		args   []string
		notify string
	}{
		{[]string{"mail", "reply", "--id", todoSent.ID, "--labels", "done", "--body", "finished", "--dry-run"}, "wake"},
		{[]string{"mail", "reply", "--id", todoSent.ID, "--notify", "wake", "--body", "update", "--dry-run"}, "wake"},
		{[]string{"mail", "reply", "--id", todoSent.ID, "--notify", "passive", "--labels", "done", "--body", "fyi", "--dry-run"}, "passive"},
		{[]string{"mail", "reply", "--id", qSent.ID, "--kind", "status", "--labels", "done", "--body", "closed", "--dry-run"}, "wake"},
	} {
		code, env := machine(t, c.args...)
		var p struct {
			Would struct {
				Notify string `json:"notify"`
			} `json:"would"`
		}
		if code != 0 || json.Unmarshal(env.Data, &p) != nil || p.Would.Notify != c.notify {
			t.Errorf("%v: exit %d %+v %s, want would.notify %q", c.args, code, env.Error, env.Data, c.notify)
		}
	}

	var doneRep, wakeRep, qStatusDone struct {
		ID string `json:"id"`
	}
	if code, env := machine(t, "mail", "reply", "--id", todoSent.ID, "--labels", "done", "--body", "finished"); code != 0 || json.Unmarshal(env.Data, &doneRep) != nil || doneRep.ID == "" {
		t.Fatalf("reply todo --labels done: exit %d %+v %s", code, env.Error, env.Data)
	}
	if h, err := amq.ReadHeader(root, "codex-01", amq.BoxUnread, doneRep.ID); err != nil || h.Kind != "status" || h.Notify != "wake" || h.Passive() || !slices.Contains(h.Labels, "done") {
		t.Fatalf("todo done reply header: %+v %v", h, err)
	}
	if code, env := machine(t, "mail", "reply", "--id", todoSent.ID, "--notify", "wake", "--body", "update"); code != 0 || json.Unmarshal(env.Data, &wakeRep) != nil || wakeRep.ID == "" {
		t.Fatalf("reply todo --notify wake: exit %d %+v %s", code, env.Error, env.Data)
	}
	if h, err := amq.ReadHeader(root, "codex-01", amq.BoxUnread, wakeRep.ID); err != nil || h.Kind != "status" || h.Notify != "wake" || h.Passive() {
		t.Fatalf("todo wake reply header: %+v %v", h, err)
	}
	if code, env := machine(t, "mail", "reply", "--id", qSent.ID, "--kind", "status", "--labels", "done", "--body", "closed"); code != 0 || json.Unmarshal(env.Data, &qStatusDone) != nil || qStatusDone.ID == "" {
		t.Fatalf("reply question --kind status --labels done: exit %d %+v %s", code, env.Error, env.Data)
	}
	if h, err := amq.ReadHeader(root, "codex-01", amq.BoxUnread, qStatusDone.ID); err != nil || h.Kind != "status" || h.Notify != "wake" || h.Passive() {
		t.Fatalf("question status done reply header: %+v %v", h, err)
	}
}
