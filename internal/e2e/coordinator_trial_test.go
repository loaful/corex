package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// These trials need more than Rex and amq, so each runs only when it is given
// that: a checkout of an older corex, or the user's own claude.

// olderCorex is the checkout COREX_E2E_OLD names, such as one of v1.11.0.
func olderCorex(t *testing.T) string {
	t.Helper()
	dir := os.Getenv("COREX_E2E_OLD")
	if dir == "" {
		t.Skip("COREX_E2E_OLD=<checkout of an older corex> runs it")
	}
	return dir
}

// In a project with no Coordinator, each operation an older corex has comes to
// the same, for every caller.
func TestAProjectWithNoCoordinatorIsAsInAnOlderCorex(t *testing.T) {
	source := olderCorex(t)
	var kept []operation
	for _, op := range operations {
		if slices.Contains(op.args, "appoint") || slices.Contains(op.args, "dismiss") || slices.Contains(op.args, "--request") || slices.Contains(op.args, "--no-project") || strings.HasPrefix(op.name, "open for ") && op.name != "open for the project" {
			continue // new
		}
		if i := slices.Index(op.args, "--for"); i >= 0 {
			op.args = slices.Delete(slices.Clone(op.args), i, i+2)
		}
		if op.name == "take --force" { // it had no --asked
			op.args = op.args[:len(op.args)-2]
		}
		kept = append(kept, op)
	}
	worlds := make([]*refusalWorld, 2)
	t.Run("ask", func(t *testing.T) {
		for i, src := range []string{source, ""} {
			t.Run([]string{"older", "this"}[i], func(t *testing.T) {
				worlds[i] = newRefusalWorld(t, world{source: src}, []string{"The older corex", "This one"}[i], "")
				worlds[i].fill(kept)
				t.Log("\n" + worlds[i].doc.String())
			})
		}
	})
	for _, op := range kept {
		for _, c := range callers {
			if was, is := worlds[0].got[op.name][c.name], worlds[1].got[op.name][c.name]; was.String() != is.String() {
				t.Errorf("%s by %s: %s, and %s in the older corex", op.name, c.name, is, was)
			}
		}
	}
}

// Back to an older corex in an appointed project: the Coordinator that sits
// there opens no Epic there, and an agent opened anew is as before.
func TestGoingBackToAnOlderCorex(t *testing.T) {
	source := olderCorex(t)
	a := newHubWorld(t, world{taskWaitsFor: "10m"}) // an adapter of its own
	a.pane(a.folder("alpha"), "one", "two")
	a.run("p1", 0, "project", "appoint", "alpha", "--repo", a.app, "--asked", "give alpha a coordinator")
	a.turn("one")
	a.is("one", "coordinator", true)
	a.run("p1", 0, "project", "send", "alpha", "--body", "a task", "--asked", "x")

	older := a.adapter + ".older"
	if err := buildAdapterFrom(source, older, ""); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(older, a.adapter); err != nil {
		t.Fatal(err)
	}
	a.older = true
	t.Log("corex is the older one from here on")
	d, code := a.try("one", "epic", "open", "e", "--cwd", a.app, "--asked", "x", "--timeout", "40")
	t.Logf("the older corex, the Coordinator that sits there opens an Epic: exit %d %s", code, d.str("message"))
	a.run("p1", 0, "project", "list")
	a.open("p1", "mine", "--project", "alpha") // the older one knows no lock
	a.leave("one")
	a.sit("three", a.folder("alpha"))
	a.is("three", "personal", true)
	a.open("three", "again")
	a.run("three", 0, "hub", "inbox", "--limit", "5")
}

// The ten minutes as they are, with nobody but a resting keeper to count them.
// COREX_E2E_TEN_MINUTES=1 runs it.
func TestTheTenMinutes(t *testing.T) {
	if os.Getenv("COREX_E2E_TEN_MINUTES") == "" {
		t.Skip("COREX_E2E_TEN_MINUTES=1 runs it, for ten minutes")
	}
	a := newHubWorld(t, world{})
	a.sit("one", a.folder("alpha"))
	a.run("p1", 0, "project", "appoint", "alpha", "--repo", "none", "--asked", "give alpha a coordinator")
	n := a.run("p1", 0, "project", "send", "alpha", "--body", "look at this", "--asked", "x").seq()
	from := time.Now()
	h := a.handleOf("p1")
	for a.unread(h) == 0 {
		if time.Since(from) > 12*time.Minute {
			t.Fatalf("p1 hears nothing\n%s", a.dump())
		}
		time.Sleep(time.Second)
	}
	t.Logf("p1 hears it %s after it was sent", time.Since(from).Round(time.Second))
	a.hears("p1", "hub:"+n)
	a.screen("hub:" + n)
}

// The Coordinator is the real claude, on the user's login: the scratch Hub is
// under a folder that claude trusts already, and it reads no setting, plugin, or
// MCP server of the user's; its hooks are this world's. The Epics' leads stay
// scripted. COREX_E2E_CLAUDE=<claude> runs it.
func TestARealClaudeIsTheCoordinator(t *testing.T) {
	claude := os.Getenv("COREX_E2E_CLAUDE")
	if claude == "" {
		t.Skip("COREX_E2E_CLAUDE=<the real claude> runs it")
	}
	const root = "/private/tmp/hb"
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err) // never into a folder that somebody else made
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	a := newHubWorldAt(t, world{}, filepath.Join(root, "me"))
	for _, d := range []string{"alpha", "beta"} {
		a.write(filepath.Join(a.folder(d), "CLAUDE.md"), "# "+d+"\nThe repository of this project is "+a.app+".\nA small task is opened as an Epic on the user's words alone, with no contract file.\n")
	}
	a.realClaude(claude)

	leads := func() int {
		return len(a.starts("slot-01")) + len(a.starts("slot-02")) + len(a.starts("slot-03")) + len(a.starts("slot-04"))
	}
	within := func(what string, from time.Time, cond func() bool) {
		t.Helper()
		for time.Since(from) < 2*time.Minute {
			if cond() {
				t.Logf("RESULT %s: %s", what, time.Since(from).Round(100*time.Millisecond))
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		for name, b := range a.blocks {
			text, _ := a.rexErr("capture", "-b", b)
			t.Logf("the screen of %s:\n%.3000s", name, text)
		}
		t.Fatalf("%s: not within 2m\n%s", what, a.dump())
	}
	holder := func(project string) (h, block string) {
		d := a.run("p1", 0, "project", "list", "--project", project)
		b, _ := json.Marshal(d)
		var l struct {
			Items []struct {
				Holder *string `json:"holder"`
			} `json:"items"`
		}
		_ = json.Unmarshal(b, &l)
		if len(l.Items) != 1 || l.Items[0].Holder == nil {
			t.Fatalf("nobody holds %s: %s", project, b)
		}
		h = *l.Items[0].Holder
		lease := a.leaseOf(h)
		block, _ = lease["block_id"].(string)
		return h, block
	}
	task := func(name, words string) []string {
		return []string{"--body", "Open one Epic named " + name + " in " + a.app + " with --timeout 40: " + words + ".", "--asked", words}
	}

	prompt := func(block, text string) {
		a.typeInto(block, text)
		time.Sleep(500 * time.Millisecond)
		a.typeInto(block, "")
	}
	// turns counts the turns that claude has ended in a project, as its Stop hook
	// tells them.
	turns := func(project string) int {
		b, _ := os.ReadFile(filepath.Join(a.dir, "stops"))
		return strings.Count(string(b), "/"+project+"\n")
	}
	ends := func(project string, before int) {
		t.Helper()
		a.until("claude to end its turn at "+project, time.Minute, func() bool { return turns(project) > before })
	}
	role := func(h string) string {
		b, _ := os.ReadFile(filepath.Join(a.home, "identities", h+".json"))
		var id struct{ Role string }
		_ = json.Unmarshal(b, &id)
		return id.Role
	}

	// Appointed while a personal agent sits there: the same agent is the
	// Coordinator, and knows it at its next prompt.
	var made struct {
		Session string `json:"session_id"`
	}
	if err := json.Unmarshal([]byte(a.rex("new", "e2e-seated", "-c", a.folder("alpha"), "--json")), &made); err != nil {
		t.Fatal(err)
	}
	seated := firstBlock(a.world, []byte(a.rex("run", "-s", made.Session, "-c", a.folder("alpha"), "--json", "--shell=none", "--focus=false", "--label", "personal", "--",
		filepath.Join(a.dir, "bin", "claude"), "--model", "opus", "--effort", "high", "Say in one line whether you hold a project, then stop.")))
	a.blocks["alpha's claude"] = seated
	within("a personal agent, until it holds alpha", time.Now(), func() bool {
		out, _ := a.adapterIn(a.blocks["p1"], "project", "list", "--project", "alpha")
		items, _ := decoded(out)["items"].([]any)
		return len(items) == 1 && doc(items[0].(map[string]any)).str("holder") != ""
	})
	ends("alpha", 0) // the prompt it started with is no turn after the appointment
	from := time.Now()
	d := a.run("p1", 0, "project", "appoint", "alpha", "--repo", a.app, "--harness", "claude", "--model", "opus", "--effort", "high", "--asked", "give alpha a coordinator")
	if d.str("coordinator.status") != "here" {
		t.Fatal(d)
	}
	t.Logf("RESULT appointed while it sits there: %s", time.Since(from).Round(100*time.Millisecond))
	h, block := holder("alpha")
	if block != seated || role(h) != "personal" {
		t.Fatalf("%s in %s is %s before its next prompt", h, block, role(h))
	}
	n := turns("alpha")
	prompt(block, "Which role do you have in this project now? Answer in one line.")
	within("until its next prompt makes it the Coordinator", time.Now(), func() bool { return role(h) == "coordinator" })
	ends("alpha", n)
	text, _ := a.rexErr("capture", "-b", block)
	t.Logf("its screen:\n%s", text)

	from = time.Now()
	first := a.run("p1", 0, append([]string{"project", "send", "alpha"}, task("health", "add a health check")...)...).seq()
	within("a Coordinator is there, a task until its Epic's lead starts", from, func() bool { return leads() == 1 })

	// Beside it: a second task, sent while it works on the first.
	from = time.Now()
	second := a.run("p1", 0, append([]string{"project", "send", "alpha"}, task("readme", "translate the README to Chinese")...)...)
	if second.str("coordinator.status") != "here" {
		t.Fatal(second)
	}
	within("a busy Coordinator, a second task until its Epic's lead starts", from, func() bool { return leads() == 2 })

	// The lead hands back, the user closes, and the result comes to p1.
	type epic struct{ ID, Name, For string }
	epics := func() (out []epic) {
		d := a.run("p1", 0, "epic", "list", "--fields", "session_id,name")
		items, _ := d["items"].([]any)
		for _, x := range items {
			m := doc(x.(map[string]any))
			out = append(out, epic{ID: m.str("session_id"), Name: m.str("name")})
		}
		return out
	}
	var health string
	for _, e := range epics() {
		if e.Name == "health" {
			health = e.ID
		}
	}
	if health == "" {
		t.Fatalf("no Epic is named health: %v", epics())
	}
	within("until its lead is adopted", time.Now(), func() bool {
		files, _ := filepath.Glob(filepath.Join(a.home, "leases", "*.json"))
		for _, f := range files {
			var l struct {
				Session string `json:"session_id"`
				Block   string `json:"block_id"`
			}
			b, _ := os.ReadFile(f)
			if json.Unmarshal(b, &l) == nil && l.Session == health {
				a.blocks["health"], a.leads["health"] = l.Block, strings.TrimSuffix(filepath.Base(f), ".json")
			}
		}
		return a.blocks["health"] != ""
	})
	a.run("health", 0, "epic", "handback", "## Review queue\nPR 7 adds the health check.")
	a.run(user, 0, "epic", "close", health, "--hub", a.hub, "--asked", "close it", "--force")
	a.hears("p1", "The work for hub:"+first+" is over", "PR 7 adds the health check")

	// Nobody there: the task opens it.
	from = time.Now()
	if d = a.run("p1", 0, "project", "appoint", "beta", "--repo", "none", "--harness", "claude", "--model", "opus", "--effort", "high", "--asked", "one for beta"); d.str("coordinator.status") != "opened" {
		t.Fatal(d)
	}
	t.Logf("RESULT appointed with nobody there, until it is opened: %s", time.Since(from).Round(100*time.Millisecond))
	bh, bb := holder("beta")
	ends("beta", 0)
	a.typeInto(bb, "/exit")
	within("beta's Coordinator leaves", time.Now(), func() bool {
		if a.departureSettled(bh) {
			return true
		}
		time.Sleep(time.Second)
		_, _ = a.rexErr("block", "call", "-b", bb, "write", `{"data":"\r"}`) // its menu of commands may take the first
		return false
	})
	before := leads()
	from = time.Now()
	if d := a.run("p1", 0, append([]string{"project", "send", "beta"}, task("license", "add a license file")...)...); d.str("coordinator.status") != "opened" {
		t.Fatal(d)
	}
	within("nobody there, a task until its Epic's lead starts", from, func() bool { return leads() == before+1 })

	// Ended while it sits there: it is a personal agent from its next prompt.
	a.run("p1", 0, "project", "dismiss", "alpha", "--asked", "no coordinator any more")
	n = turns("alpha")
	prompt(block, "Which role do you have in this project now? Answer in one line.")
	within("ended, until its next prompt makes it a personal agent", time.Now(), func() bool { return role(h) == "personal" })
	ends("alpha", n)
	text, _ = a.rexErr("capture", "-b", block)
	t.Logf("its screen:\n%s", text)
}

// realClaude has corex start the real claude in the Hub, with this world's
// hooks alone, and a scripted agent anywhere else.
func (a *hubWorld) realClaude(claude string) {
	a.t.Helper()
	envs := ""
	for _, kv := range []string{"COREX_NO_DESKTOP=", "COREX_HOME=" + a.home, "COREX_AMQ=" + a.amqBin, "COREX_REX=" + a.rexBin, "REX_SERVER=" + a.server,
		"REX_CONFIG=" + filepath.Join(a.dir, "init.lua"), "XDG_CONFIG_HOME=" + filepath.Join(a.dir, ".config"), "ME_HUB=" + a.hub} {
		envs += " '" + kv + "'"
	}
	hooks := map[string]any{}
	for ev, h := range map[string]string{"SessionStart": "session-start", "UserPromptSubmit": "user-prompt-submit", "PostToolUse": "post-tool-use", "Stop": "stop", "SessionEnd": "session-end"} {
		cmd := fmt.Sprintf("env HOME='%s'%s '%s' hook %s --agent claude", a.dir, envs, a.adapter, h)
		if ev == "SessionStart" { // its tool shell is this world's too
			cmd = fmt.Sprintf("echo \"export HOME='%s' PATH='%s/bin':\\$PATH%s\" >>\"$CLAUDE_ENV_FILE\"; ", a.dir, a.dir, envs) + cmd
		}
		if ev == "Stop" {
			cmd = fmt.Sprintf("echo \"$PWD\" >>'%s'; ", filepath.Join(a.dir, "stops")) + cmd
		}
		hooks[ev] = []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": cmd, "timeout": 10}}}}
	}
	physical, err := filepath.EvalSymlinks(a.adapter)
	if err != nil {
		a.t.Fatal(err)
	}
	settings, _ := json.Marshal(map[string]any{"hooks": hooks, "permissions": map[string]any{"defaultMode": "dontAsk",
		"allow": []string{"Read", "Bash(corex:*)", "Bash(" + a.adapter + ":*)", "Bash(" + physical + ":*)", "Bash(ls:*)"}}})
	file := filepath.Join(a.dir, "claude-settings.json")
	a.write(file, string(settings))
	scripted, err := os.ReadFile(filepath.Join(a.dir, "bin", "claude"))
	if err != nil {
		a.t.Fatal(err)
	}
	a.write(filepath.Join(a.dir, "bin", "claude"), strings.Replace(string(scripted), "exec /bin/sh", "case \"$PWD\" in "+a.hub+"*) HOME='"+os.Getenv("HOME")+"' exec '"+claude+"' --setting-sources '' --strict-mcp-config --settings '"+file+"' \"$@\" ;; esac\nexec /bin/sh", 1))
}
