package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/install"
)

// hubWorld is a Hub, ~/me, with the projects alpha and beta, a repository app with
// a linked worktree lane, and p1, a personal agent at the Hub's root. A CLI that
// corex launches is a scripted agent named for the folder it starts in and how
// many started there: alpha1, slot-012.
type hubWorld struct {
	*world
	hub, app, lane string
	p1             *tab
	blocks         map[string]string // the agents' panes, by name; a lead's by its Epic's
	leads          map[string]string // the leads' handles, by the names of their Epics
	older          bool              // corex is one up to v1.12.0 now, which called a project a desk
}

// words is args as the world's corex takes them.
func (a *hubWorld) words(args []string) []string {
	args = slices.Clone(args)
	if a.older {
		for i, x := range args {
			if i == 0 && x == "project" || x == "--project" || x == "--no-project" {
				args[i] = strings.Replace(x, "project", "desk", 1)
			}
		}
	}
	return args
}

func newHubWorld(t *testing.T, o world) *hubWorld {
	t.Helper()
	return newHubWorldAt(t, o, "")
}

// newHubWorldAt is newHubWorld with its Hub at the physical path hub, which
// ~/me links to; "" for ~/me itself.
func newHubWorldAt(t *testing.T, o world, hub string) *hubWorld {
	t.Helper()
	o.desktop = true
	w := newWorldWith(t, o)
	dir, err := filepath.EvalSymlinks(w.dir)
	if err != nil {
		t.Fatal(err)
	}
	if hub == "" {
		hub = filepath.Join(dir, "me")
	} else if err := os.Symlink(hub, filepath.Join(w.dir, "me")); err != nil {
		t.Fatal(err)
	}
	a := &hubWorld{world: w, hub: hub, app: w.project("app"), lane: filepath.Join(dir, "lane"), blocks: map[string]string{}, leads: map[string]string{}, older: o.source != ""}
	for _, d := range []string{"alpha", "beta"} {
		if err := os.MkdirAll(a.folder(d), 0o700); err != nil {
			t.Fatal(err)
		}
		a.trust(a.folder(d))
	}
	for _, c := range [][]string{{"init", "-q"}, {"-c", "user.name=t", "-c", "user.email=t@localhost", "commit", "-q", "--allow-empty", "-m", "x"}, {"worktree", "add", "-q", a.lane}} {
		if out, err := exec.Command("git", append([]string{"-C", a.app}, c...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", c, err, out)
		}
	}
	a.trust(a.lane)
	fake := filepath.Join(w.dir, "fakecodex") // what corex asks Codex about its hooks
	if err := os.Mkdir(fake, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := install.NewFakeCodex(fake, install.FakeCodexAnswer()); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"claude", "agy", "codex"} {
		w.write(filepath.Join(w.dir, "bin", k), "#!/bin/sh\n[ \"$1\" = app-server ] && exec '"+fake+"/codex' \"$@\"\nn=$(basename \"$PWD\")\necho \"$n "+k+" $*\" >>'"+w.dir+"/launches'\nk=$(grep -c \"^$n \" '"+w.dir+"/launches')\n"+
			"[ -f '"+w.dir+"/dies' ] && exit 1\n[ -f '"+w.dir+"/slow' ] && sleep 4\nexec /bin/sh '"+filepath.Join(w.dir, "agent.sh")+"' \"$n$k\" "+k+"\n")
	}
	a.cwd = a.hub
	a.p1 = a.sit("p1", a.hub)
	return a
}

func (a *hubWorld) folder(name string) string { return filepath.Join(a.hub, "projects", name) }

// trust is the user's own approval of dir, in this world's home.
func (a *hubWorld) trust(dir string) {
	a.t.Helper()
	if _, err := install.TrustClaudeProject(a.shortly(), filepath.Join(a.dir, ".claude.json"), dir); err != nil {
		a.t.Fatal(err)
	}
	a.trustAgy(dir)
}

// sit opens the personal agent name in dir, as the user does.
func (a *hubWorld) sit(name, dir string) *tab {
	a.t.Helper()
	a.cwd = dir
	tb := a.newTab(name, "personal")
	a.ready(name)
	a.blocks[name] = tb.first
	return tb
}

// pane starts the personal agents names one after another in one pane in dir.
func (a *hubWorld) pane(dir string, names ...string) *tab {
	a.t.Helper()
	var made struct {
		Session string `json:"session_id"`
	}
	if err := json.Unmarshal([]byte(a.rex("new", "e2e-pane", "-c", dir, "--json")), &made); err != nil {
		a.t.Fatal(err)
	}
	line := ""
	for _, n := range names {
		line += "/bin/sh " + filepath.Join(a.dir, "agent.sh") + " " + n + "; "
	}
	b := firstBlock(a.world, []byte(a.rex("run", "-s", made.Session, "-c", dir, "--json", "--shell=none", "--focus=false", "--label", "personal", "--", "/bin/sh", "-c", line)))
	for _, n := range names {
		a.blocks[n] = b
	}
	a.ready(names[0])
	return &tab{w: a.world, session: made.Session, first: b}
}

// launched knows the pane of the agent name, which corex opened.
func (a *hubWorld) launched(name string) string {
	a.t.Helper()
	a.ready(name)
	a.blocks[name] = a.record(name)["block_id"].(string)
	return a.handleOf(name)
}

// starts are the command lines that started a CLI in the folder called name.
func (a *hubWorld) starts(name string) (lines []string) {
	b, _ := os.ReadFile(filepath.Join(a.dir, "launches"))
	for l := range strings.Lines(string(b)) {
		if strings.HasPrefix(l, name+" ") {
			lines = append(lines, strings.TrimSpace(l))
		}
	}
	return lines
}

// doc is a JSON object of a command's answer.
type doc map[string]any

// at is the value under the dotted path, nil for none.
func (d doc) at(path string) any {
	var v any = map[string]any(d)
	for _, k := range strings.Split(path, ".") {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[k]
	}
	return v
}

func (d doc) str(path string) string { s, _ := d.at(path).(string); return s }

func (d doc) seq() string { n, _ := d.at("seq").(float64); return fmt.Sprint(int(n)) }

// user is the caller of a command from the user's own terminal.
const user = ""

// run has who run a corex command that exits with want, and returns its data,
// or its error's details with the code and message.
func (a *hubWorld) run(who string, want int, args ...string) doc {
	a.t.Helper()
	d, code := a.try(who, args...)
	if code != want {
		a.t.Fatalf("exit %d, want %d\n%s", code, want, a.dump())
	}
	return d
}

func (a *hubWorld) try(who string, args ...string) (doc, int) {
	a.t.Helper()
	args = a.words(args)
	var out string
	var code int
	if who == user {
		out, code = a.fromTerminal(`"$ADAPTER"` + shellQuoted(args...))
	} else {
		out, code = a.adapterIn(a.blocks[who], args...)
	}
	a.log(who, args, code, out)
	return decoded(out), code
}

// fromTerminal runs a shell line as the user does, in a terminal with no agent:
// nothing above its process is one, whoever runs the tests.
func (a *hubWorld) fromTerminal(line string) (string, int) {
	a.t.Helper()
	out := filepath.Join(a.dir, fmt.Sprintf("terminal-%d", runs.Add(1)))
	cmd := exec.Command("/bin/sh", "-c", "( { "+line+"\n} >'"+out+"' 2>/dev/null </dev/null; echo $? >'"+out+".tmp'; mv '"+out+".tmp' '"+out+".exit' ) &")
	cmd.Env = append(a.env[:len(a.env):len(a.env)], "REX_SERVER="+a.server)
	if err := cmd.Run(); err != nil {
		a.t.Fatal(err)
	}
	code := -1
	a.until("the terminal to run "+line, 60*time.Second, func() bool {
		b, err := os.ReadFile(out + ".exit")
		if err == nil {
			_, err = fmt.Sscan(string(b), &code)
		}
		return err == nil
	})
	b, _ := os.ReadFile(out)
	return string(b), code
}

// meanwhile runs f beside the test, which waits for it before it ends.
func (a *hubWorld) meanwhile(f func()) (done chan struct{}) {
	done = make(chan struct{})
	go func() { defer close(done); f() }()
	a.t.Cleanup(func() { <-done })
	return done
}

func (a *hubWorld) log(who string, args []string, code int, out string) {
	a.t.Helper()
	a.t.Logf("%s $ corex%s\nexit %d\n%.1500s", a.called(who), shown(args), code, strings.TrimSpace(out))
}

// called is who as a report names it.
func (a *hubWorld) called(who string) string {
	a.t.Helper()
	if who == user {
		return "the user's terminal"
	}
	if h := a.leads[who]; h != "" {
		return "the lead of " + who + " (" + h + ")"
	}
	return who + " (" + a.handleOf(who) + ")"
}

// shown is args as a person types them.
func shown(args []string) string {
	var line strings.Builder
	for _, x := range args {
		if strings.ContainsAny(x, " '\"\n:…") && !strings.HasPrefix(x, "session:") && !strings.HasPrefix(x, "hub:") {
			x = fmt.Sprintf("%q", x)
		}
		line.WriteString(" " + x)
	}
	return line.String()
}

func decoded(out string) doc {
	var r struct {
		Data  doc `json:"data"`
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
			Hint    string `json:"hint"`
			Next    string `json:"next_action"`
			Details doc    `json:"details"`
		} `json:"error"`
	}
	if i := strings.Index(out, "{"); i >= 0 {
		_ = json.NewDecoder(strings.NewReader(out[i:])).Decode(&r)
	}
	if r.Data != nil {
		return r.Data
	}
	d := doc{"code": r.Error.Code, "message": r.Error.Message, "hint": r.Error.Hint, "next_action": r.Error.Next}
	for k, v := range r.Error.Details {
		d[k] = v
	}
	return d
}

// refused has who run a command that is refused as a conflict, for reason.
func (a *hubWorld) refused(who, reason string, args ...string) doc {
	a.t.Helper()
	d := a.run(who, 5, args...)
	if d.str("reason") != reason {
		a.t.Fatalf("refused for %q, want %q", d.str("reason"), reason)
	}
	return d
}

// open has who open an Epic, with more flags, and returns its session.
func (a *hubWorld) open(who, name string, more ...string) string {
	a.t.Helper()
	d := a.run(who, 0, append([]string{"epic", "open", name, "--cwd", a.app, "--asked", "do " + name, "--timeout", "40"}, more...)...)
	a.blocks[name], a.leads[name] = d.str("lead.block"), d.str("lead.handle")
	return d.str("session_id")
}

// turn is the user's next prompt to the agent name, and what its hook tells it.
func (a *hubWorld) turn(name string) string {
	a.t.Helper()
	out, code := a.execIn(a.blocks[name], `printf '{"session_id":"`+name+`","prompt":"hello"}' | "$ADAPTER" hook user-prompt-submit --agent claude`)
	if code != 0 {
		a.t.Fatalf("the turn of %s: exit %d %s", name, code, out)
	}
	a.t.Logf("the user prompts %s (%s), whose hook tells it:\n%.900s", name, a.handleOf(name), out)
	return out
}

func (a *hubWorld) leave(name string) {
	a.t.Helper()
	a.typeInto(a.blocks[name], "quit")
	a.until(name+" to leave", 20*time.Second, func() bool { _, gone := a.record(name)["departed_at"]; return gone })
	a.t.Logf("%s (%s) leaves", name, a.handleOf(name))
}

// is checks the role of the agent name, and whether it holds its project.
func (a *hubWorld) is(name, role string, holds bool) {
	a.t.Helper()
	r := a.record(name)
	held, _ := r["holds_desk"].(bool)
	if r["role"] != role || held != holds {
		a.t.Fatalf("%s: role %v holds %v, want %s %v\n%s", name, r["role"], held, role, holds, a.dump())
	}
	a.t.Logf("%s (%s): role %s, holds the project: %v", name, a.handleOf(name), role, holds)
}

// labelled prompts the agent name until its tab reads label: on a busy machine a
// hook may run out of its time before it comes to the tab, and the next one does.
func (a *hubWorld) labelled(tb *tab, name, label string) {
	a.t.Helper()
	label = strings.ReplaceAll(label, "@", a.handleOf(name))
	var got string
	for range 4 {
		a.turn(name)
		for range 10 {
			if got = a.tabLabel(tb, a.blocks[name]); got == label {
				a.t.Logf("the tab of %s reads %q", name, got)
				return
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
	a.t.Fatalf("the tab of %s reads %q, want %q", name, got, label)
}

// hears drains the mail of the agent name until it holds every one of texts.
func (a *hubWorld) hears(name string, texts ...string) string {
	a.t.Helper()
	got := ""
	a.until(fmt.Sprintf("%s to hear %q", name, texts), 30*time.Second, func() bool {
		out, _ := a.adapterIn(a.blocks[name], "mail", "drain")
		items, _ := decoded(out)["items"].([]any)
		for _, x := range items {
			m := doc(x.(map[string]any))
			a.t.Logf("%s (%s) hears %q:\n%.1200s", name, a.handleOf(name), m.str("subject"), m.str("body"))
			got += m.str("body") + "\n"
		}
		return !slices.ContainsFunc(texts, func(s string) bool { return !strings.Contains(got, s) })
	})
	return got
}

// decodedInbox is the body of the Hub's last inbox entry that answers seq.
func decodedInbox(a *hubWorld, seq string) (body string) {
	a.t.Helper()
	out, _ := a.adapterIn(a.blocks["p1"], "hub", "inbox", "--kind", "message")
	items, _ := decoded(out)["items"].([]any)
	for _, x := range items {
		m := doc(x.(map[string]any))
		if n, _ := m["in_reply_to"].(float64); "hub:"+fmt.Sprint(int(n)) == seq {
			body = m.str("body")
		}
	}
	return body
}

// screen waits until the desktop showed text.
func (a *hubWorld) screen(text string) {
	a.t.Helper()
	a.until("the desktop to show "+text, 20*time.Second, func() bool {
		return slices.ContainsFunc(a.desktopShown(), func(s string) bool { return strings.Contains(s, text) })
	})
	for _, s := range a.desktopShown() {
		if strings.Contains(s, text) {
			a.t.Logf("the desktop shows: %s", s)
		}
	}
}

// Nobody appointed: a message opens nobody, any personal agent opens, takes over,
// and closes an Epic, and one that opens in a repository where another agent has
// an Epic, in a linked worktree of it too, is told so.
func TestAProjectWithNoCoordinatorIsAsBefore(t *testing.T) {
	a := newHubWorld(t, world{})
	a.sit("p2", a.hub)
	d := a.run("p1", 0, "project", "send", "alpha", "--body", "the API moved", "--asked", "tell alpha")
	if d.str("coordinator.status") != "none" {
		t.Fatal(d)
	}
	a.screen("corex: alpha")
	a.open("p1", "e1")
	r := a.run("p2", 0, "epic", "open", "e2", "--cwd", a.lane, "--project", "alpha", "--asked", "x", "--dry-run")
	beside, _ := json.Marshal(r.at("also_open"))
	r = a.run("p2", 0, "epic", "open", "e2", "--cwd", a.lane, "--project", "alpha", "--asked", "x", "--timeout", "40")
	for _, b := range []string{string(beside), fmt.Sprint(r["also_open"])} {
		if !strings.Contains(b, "e1") || !strings.Contains(b, a.handleOf("p1")) {
			t.Fatalf("p2 is not told of p1's Epic: %s", b)
		}
	}
	e2 := r.str("session_id")
	a.run("p1", 0, "hub", "take", e2, "--force", "--asked", "take it")
	a.run("p1", 0, "epic", "close", e2, "--asked", "close it", "--force")
	if n := a.starts("alpha"); len(n) > 0 {
		t.Fatalf("started by itself: %q", n)
	}
}

// Appointed while an agent sits there: the agent is the Coordinator at once,
// with no restart, and is told so at its next prompt. Its tab says so, and that
// of the agent beside it says standby. Only it and the user act on the project's
// Epics. Ended while it sits there: it is a personal agent again; a task with no
// Epic goes back to whoever sent it or took it over; one with an Epic is answered
// when that closes, by somebody else.
func TestAppointedAndEndedWhileAnAgentSitsThere(t *testing.T) {
	a := newHubWorld(t, world{})
	seat := a.pane(a.folder("alpha"), "one", "two", "three")
	side := a.sit("side", a.folder("alpha"))
	a.sit("p2", a.hub)
	old := a.open("one", "old")
	a.run("p1", 2, "project", "appoint", "alpha", "--repo", a.app)
	if d := a.run("p1", 2, "project", "appoint", "alpha", "--asked", "x"); !strings.Contains(fmt.Sprint(d["repos"]), "app") {
		t.Fatalf("the refusal lists no repository: %v", d)
	}
	d := a.run("p1", 0, "project", "appoint", "alpha", "--repo", a.app, "--asked", "give alpha a coordinator")
	if d.str("coordinator.status") != "here" || d.str("coordinator.handle") != a.handleOf("one") {
		t.Fatal(d)
	}
	for _, c := range [][]string{
		{"epic", "open", "m", "--project", "alpha", "--cwd", a.app, "--asked", "x"},
		{"epic", "close", old, "--asked", "x"},
		{"epic", "revive", old, "--asked", "x"},
		{"hub", "take", old},
	} {
		a.refused("p1", "coordinated", c...)
		a.run("side", 5, c...)
	}
	a.refused("p1", "project_repository", "epic", "open", "m", "--cwd", a.lane, "--asked", "x")
	a.open("p1", "aside", "--no-project")

	if said := a.turn("one"); !strings.Contains(said, "coordinator") {
		t.Fatal("one is not told that it is the Coordinator")
	}
	a.is("one", "coordinator", true)
	a.is("side", "personal", false)
	a.labelled(seat, "one", "alpha · coord(@)")
	a.labelled(side, "side", "alpha · standby(@)")

	carried := a.run("p1", 0, "project", "send", "alpha", "--body", "a health check", "--asked", "do the check").seq()
	if said := a.hears("one", "a health check"); !strings.Contains(said, "do the check") {
		t.Fatal("the user's words are not with the task")
	}
	a.refused("one", "task_unnamed", "epic", "open", "check", "--cwd", a.app, "--asked", "x")
	e := a.open("one", "check", "--for", "hub:"+carried)
	a.run("one", 0, "epic", "close", old, "--asked", "x", "--force")
	a.leave("one")
	a.launchedNext("two")
	a.is("two", "coordinator", true) // the next agent in that pane is adopted, too

	waits := a.run("p1", 0, "project", "send", "alpha", "--body", "never started", "--asked", "x").seq()
	handed := a.run("p2", 0, "project", "send", "alpha", "--body", "from p2", "--asked", "x").seq()
	a.refused("p1", "asker_live", "hub", "take", "--request", handed)
	a.leave("p2")
	a.run("p1", 0, "hub", "take", "--request", handed)
	d = a.run("p1", 0, "project", "dismiss", "alpha", "--asked", "no coordinator any more")
	tasks := fmt.Sprint(d["tasks"])
	for _, want := range []string{"outcome:carried", "outcome:returned"} {
		if !strings.Contains(tasks, want) {
			t.Fatalf("the end lists %s", tasks)
		}
	}
	a.hears("p1", "hub:"+waits, "hub:"+handed, "hub take "+e)
	a.open("two", "after") // at once, before its next turn
	a.turn("two")
	a.is("two", "personal", true)
	a.run("check", 0, "epic", "handback", "## Review queue\nPR 7 is merged.\n"+strings.Repeat("A long report. ", 700)+"\nThe last line.")
	a.run("p1", 0, "hub", "take", e, "--force", "--asked", "take it")
	a.run("p1", 0, "epic", "close", e, "--asked", "x", "--force")
	said := a.hears("p1", "is over")
	n := decodedInbox(a, "hub:"+carried)
	if !strings.Contains(n, "PR 7 is merged") || strings.Contains(n, "The last line.") {
		t.Fatalf("the result: %.600s", n)
	}
	_, whole, _ := strings.Cut(n, "Read it whole: ")
	whole, _, _ = strings.Cut(whole, "\n")
	out, code := a.execIn(a.blocks["p1"], whole)
	t.Logf("p1 $ %s\nexit %d, %d bytes", whole, code, len(out))
	if code != 0 || !strings.Contains(out, "The last line.") {
		t.Fatalf("%s: exit %d %.600s\n%s", whole, code, out, said)
	}
	a.leave("two")
	a.launchedNext("three")
	a.is("three", "personal", true)
}

// launchedNext waits for the next agent of a pane.
func (a *hubWorld) launchedNext(name string) { a.t.Helper(); a.ready(name) }

// A project that never opened an Epic, appointed with nobody there: corex opens
// a Coordinator, on what the appointment asks for and not on routing.toml, for
// each harness. --replace opens another; an agent that left is replaced when work
// arrives, once for two senders at the same time, and a busy one is not.
func TestWorkOpensTheCoordinatorOfAnEmptyProject(t *testing.T) {
	a := newHubWorld(t, world{})
	a.sit("p2", a.hub)
	routes := filepath.Join(a.dir, ".config", "corex", "crews")
	if err := os.MkdirAll(routes, 0o700); err != nil {
		t.Fatal(err)
	}
	a.write(filepath.Join(routes, "routing.toml"), "[role.coordinator]\nharness = [\"claude\"]\nclaude = { model = \"opus\", effort = \"high\" }\n")
	d := a.run("p1", 0, "project", "appoint", "alpha", "--repo", a.app, "--asked", "give alpha a coordinator")
	if d.str("coordinator.status") != "opened" {
		t.Fatal(d)
	}
	h := a.launched("alpha1")
	a.is("alpha1", "coordinator", true)
	if l := a.starts("alpha"); len(l) != 1 || !strings.Contains(l[0], "--model opus") || !strings.Contains(l[0], core.CoordinatorPrompt[:40]) {
		t.Fatalf("started %q", l)
	}
	for _, dir := range []string{a.app, a.lane} {
		a.refused("p1", "project_repository", "epic", "open", "first", "--cwd", dir, "--asked", "x")
	}
	a.run("alpha1", 0, "epic", "open", "first", "--cwd", a.lane, "--asked", "x", "--timeout", "40")

	// Busy: the task rings it when its turn is over, and opens nobody.
	busy := a.meanwhile(func() { a.execIn(a.blocks["alpha1"], "sleep 6") })
	time.Sleep(time.Second)
	if d := a.run("p1", 0, "project", "send", "alpha", "--body", "while busy", "--asked", "x"); d.str("coordinator.status") != "here" || d.str("coordinator.handle") != h {
		t.Fatal(d)
	}
	<-busy
	a.hears("alpha1", "while busy")
	a.run("alpha1", 0, "hub", "reply", "1", "--body", "done")
	a.hears("p1", "done")

	// --replace: a new one now, on another harness.
	d = a.run("p1", 0, "project", "appoint", "alpha", "--harness", "agy", "--model", "gemini-4-carbon-high", "--replace", "--asked", "use agy")
	if d.str("coordinator.status") != "opened" || d.str("coordinator.harness") != "agy" {
		t.Fatal(d)
	}
	a.launched("alpha2")
	a.is("alpha2", "coordinator", true)
	a.is("alpha1", "coordinator", false) // until its next turn
	a.turn("alpha1")
	a.is("alpha1", "personal", false)
	if l := a.starts("alpha"); len(l) != 2 || !strings.HasPrefix(l[1], "alpha agy ") || !strings.Contains(l[1], "gemini-4-carbon-high") {
		t.Fatalf("started %q", l)
	}

	// Both leave; two senders at once open one, on codex. The one that stands by
	// would hold the project at its next prompt only, so it leaves first.
	a.leave("alpha1")
	a.run("p1", 0, "project", "appoint", "alpha", "--harness", "codex", "--model", "gpt-6.2-sol", "--asked", "codex from now on")
	a.leave("alpha2")
	done := make(chan doc, 2)
	for _, p := range []string{"p1", "p2"} {
		a.meanwhile(func() {
			d, _ := a.try(p, "project", "send", "alpha", "--body", "from "+p, "--asked", "x")
			done <- d
		})
	}
	for range 2 {
		if d := <-done; d.str("coordinator.harness") != "codex" && d.str("coordinator.status") != "here" {
			t.Fatal(d)
		}
	}
	a.launched("alpha3")
	a.is("alpha3", "coordinator", true)
	if l := a.starts("alpha"); len(l) != 3 || !strings.HasPrefix(l[2], "alpha codex ") || !strings.Contains(l[2], "gpt-6.2-sol") {
		t.Fatalf("started %q", l)
	}
}

// Ended while one is being opened: the end waits for it, and it is a personal
// agent from its first turn; the task goes back. A hand-back after the end opens
// nobody and shows on the desktop. Appointed again, what came before opens
// nobody; a new task does.
func TestEndedWhileACoordinatorIsOpened(t *testing.T) {
	a := newHubWorld(t, world{})
	a.pane(a.folder("alpha"), "one")
	a.open("one", "long")
	a.run("p1", 0, "project", "appoint", "alpha", "--repo", a.app, "--asked", "give alpha a coordinator")
	a.leave("one")
	a.write(filepath.Join(a.dir, "slow"), "")
	sent := a.meanwhile(func() { a.try("p1", "project", "send", "alpha", "--body", "a task", "--asked", "x") })
	a.until("the start", 20*time.Second, func() bool { return len(a.starts("alpha")) == 1 })
	began := time.Now()
	d := a.run(user, 0, "project", "dismiss", "alpha", "--hub", a.hub, "--asked", "end it")
	t.Logf("the end waited %s", time.Since(began).Round(100*time.Millisecond))
	if !strings.Contains(fmt.Sprint(d["tasks"]), "outcome:returned") || !strings.Contains(fmt.Sprint(d["epics"]), "long") {
		t.Fatal(d)
	}
	<-sent
	a.hears("p1", "hub:1 was not done")
	a.launched("alpha1")
	a.is("alpha1", "personal", true) // from its first turn
	a.leave("alpha1")
	if err := os.Remove(filepath.Join(a.dir, "slow")); err != nil {
		t.Fatal(err)
	}

	a.run("long", 0, "epic", "handback", "## Review queue\nPR 5 waits for the user.")
	a.screen("Hand-back 1")
	d = a.run("p1", 0, "project", "appoint", "alpha", "--repo", a.app, "--asked", "one again", "--dry-run")
	if len(a.starts("alpha")) != 1 {
		t.Fatalf("a hand-back after the end, or a dry run, started %q", a.starts("alpha"))
	}
	a.sit("next", a.folder("alpha"))
	a.run("p1", 0, "project", "appoint", "alpha", "--repo", a.app, "--asked", "one again")
	a.leave("next")
	time.Sleep(2 * time.Second)
	a.adapterRun("__internal", "hub-sweep", a.server, a.hub)
	time.Sleep(2 * time.Second)
	if len(a.starts("alpha")) != 1 {
		t.Fatalf("what came before the appointment started %q", a.starts("alpha"))
	}
	if d := a.run("p1", 0, "project", "send", "alpha", "--body", "a new task", "--asked", "x"); d.str("coordinator.status") != "opened" {
		t.Fatal(d)
	}
	a.launched("alpha2")
	a.is("alpha2", "coordinator", true)
}

// The sender of a task hears each word of the Coordinator, and hears when nobody is
// at work on it: the Coordinator's turn ended in an error, or its process was killed,
// which no hook tells, with no Epic open and no other corex process there to see it.
// A start that dies pauses the project, and an untrusted folder opens no tab.
func TestTheSenderOfATaskHearsWhatHappens(t *testing.T) {
	a := newHubWorld(t, world{})
	a.sit("one", a.folder("alpha"))
	a.run("p1", 0, "project", "appoint", "alpha", "--repo", "none", "--asked", "give alpha a coordinator")
	n := a.run("p1", 0, "project", "send", "alpha", "--body", "look at this", "--asked", "x").seq()
	if a.watcherRuns() {
		t.Fatal("a watcher runs with no Epic open")
	}
	a.hears("one", "look at this")
	a.run("one", 0, "hub", "reply", n, "--kind", "progress", "--body", "on it")
	a.hears("p1", "on it")

	a.turn("one")
	if out, code := a.execIn(a.blocks["one"], `printf '{"session_id":"one","error":"server_error"}' | "$ADAPTER" hook stop-failure --agent claude`); code != 0 {
		t.Fatalf("the failed turn: exit %d %s", code, out)
	}
	began := time.Now()
	a.hears("p1", "hub:"+n+" has neither an answer nor an Epic", "ended in an error")
	t.Logf("p1 heard it %s after the turn ended", time.Since(began).Round(time.Second))
	a.screen("hub:" + n)
	told := len(a.desktopShown())
	a.adapterRun("__internal", "hub-sweep", a.server, a.hub)
	if got := len(a.desktopShown()); got != told {
		t.Fatalf("told again: %q", a.desktopShown())
	}
	a.run("one", 0, "hub", "reply", n, "--body", "seen")
	a.hears("p1", "seen")

	m := a.run("p1", 0, "project", "send", "alpha", "--body", "and at this", "--asked", "x").seq()
	a.hears("one", "and at this")
	a.typeInto(a.blocks["one"], "crash")
	a.hears("p1", "hub:"+m+" has neither an answer nor an Epic", "the Coordinator of alpha is gone")
	a.screen("hub:" + m)

	a.write(filepath.Join(a.dir, "dies"), "")
	if d := a.run("p1", 0, "project", "send", "alpha", "--body", "second", "--asked", "x"); d.str("coordinator.status") != "not_opened" {
		t.Fatal(d)
	}
	if d := a.run("p1", 0, "project", "send", "alpha", "--body", "third", "--asked", "x"); d.str("coordinator.status") != "not_opened" || len(a.starts("alpha")) != 1 {
		t.Fatal(d, a.starts("alpha"))
	}

	fresh := a.folder("gamma")
	if err := os.MkdirAll(fresh, 0o700); err != nil {
		t.Fatal(err)
	}
	d := a.run("p1", 0, "project", "appoint", "gamma", "--repo", "none", "--harness", "claude", "--asked", "one for gamma")
	if d.str("coordinator.status") != "not_opened" || !strings.Contains(d.str("coordinator.next_action"), "corex trust grant") || len(a.starts("gamma")) > 0 {
		t.Fatal(d, a.starts("gamma"))
	}
}
