package e2e

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// verdict is what came of an operation: 0 and "allowed", or the exit code and
// reason of its refusal, with the command it names.
type verdict struct {
	exit          int
	reason        string
	message, next string
}

func (v verdict) String() string {
	if v.exit == 0 {
		return "yes"
	}
	return fmt.Sprintf("%d %s", v.exit, v.reason)
}

// operation is one the table tries: the words of its command, with E the Epic
// of alpha, T the task that p1 sent to alpha, N its number alone, H the Epic's hand-back,
// and A the repository. dry is false for one that only reads, which takes no --dry-run.
type operation struct {
	name string
	args []string
	dry  bool
}

var operations = []operation{
	{"appoint", []string{"project", "appoint", "alpha", "--repo", "A", "--asked", "x"}, true},
	{"appoint, no --repo", []string{"project", "appoint", "alpha", "--asked", "x"}, true},
	{"appoint, no --asked", []string{"project", "appoint", "alpha", "--repo", "A"}, true},
	{"dismiss", []string{"project", "dismiss", "alpha", "--asked", "x"}, true},
	{"project list", []string{"project", "list"}, false},
	{"project send", []string{"project", "send", "alpha", "--body", "x"}, true},
	{"open for the project", []string{"epic", "open", "n", "--project", "alpha", "--cwd", "A", "--asked", "x", "--for", "none"}, true},
	{"open, no project named", []string{"epic", "open", "n", "--cwd", "A", "--asked", "x", "--for", "none"}, true},
	{"open --no-project", []string{"epic", "open", "n", "--no-project", "--cwd", "A", "--asked", "x"}, true},
	{"open, no task named", []string{"epic", "open", "n", "--project", "alpha", "--cwd", "A", "--asked", "x"}, true},
	{"open for a task", []string{"epic", "open", "n", "--project", "alpha", "--cwd", "A", "--asked", "x", "--for", "T"}, true},
	{"open for no task", []string{"epic", "open", "n", "--project", "alpha", "--cwd", "A", "--asked", "x", "--for", "hub:1"}, true},
	{"take an Epic", []string{"hub", "take", "E"}, true},
	{"take --force", []string{"hub", "take", "E", "--force", "--asked", "x"}, true},
	{"take a task", []string{"hub", "take", "--request", "N"}, true},
	{"take a task --force", []string{"hub", "take", "--request", "N", "--force", "--asked", "x"}, true},
	{"close", []string{"epic", "close", "E", "--asked", "x", "--force"}, true},
	{"revive", []string{"epic", "revive", "E", "--asked", "x"}, true},
	{"unlink", []string{"epic", "unlink", "E"}, true},
	{"stop", []string{"epic", "stop", "E"}, true},
	{"amend", []string{"epic", "amend", "E", "--asked", "x"}, true},
	{"hub send", []string{"hub", "send", "E", "--body", "x"}, true},
	{"hub reply", []string{"hub", "reply", "H", "--body", "x"}, true},
	{"epic show", []string{"epic", "show", "E", "--fields", "lifecycle"}, false},
}

// The callers, as the table names them, and their agents.
var callers = []struct{ name, who string }{
	{"Coordinator", "one"}, {"standby", "side"}, {"no project", "p1"}, {"other project", "bea"}, {"lead", "work"}, {"user", user},
}

// refusalWorld is a world where every caller is there, alpha's project is
// appointed with --repo repo ("" for one that is not), and has an Epic.
type refusalWorld struct {
	*hubWorld
	state string
	names map[string]string // E, T, N, H, and A
	mu    sync.Mutex
	got   map[string]map[string]verdict // by operation and caller
	doc   strings.Builder
}

func newRefusalWorld(t *testing.T, o world, state, repo string) *refusalWorld {
	t.Helper()
	a := &refusalWorld{hubWorld: newHubWorld(t, o), state: state, got: map[string]map[string]verdict{}}
	a.sit("one", a.folder("alpha"))
	a.sit("side", a.folder("alpha"))
	a.sit("bea", a.folder("beta"))
	a.names = map[string]string{"A": a.app, "E": a.open("one", "work")}
	if repo != "" {
		a.run("p1", 0, "project", "appoint", "alpha", "--repo", cmp.Or(map[string]string{"A": a.app}[repo], repo), "--asked", "x")
	}
	a.names["H"] = "1"
	a.run("work", 0, "epic", "handback", "## Review queue\nNone.")
	a.names["N"] = a.run("p1", 0, "project", "send", "alpha", "--body", "a task", "--asked", "x").seq()
	a.names["T"] = "hub:" + a.names["N"]
	return a
}

func (a *refusalWorld) shell(who, line string) (string, int) {
	a.t.Helper()
	if who == user {
		return a.fromTerminal(line)
	}
	return a.execIn(a.blocks[who], line)
}

// ask tries op for who with --dry-run, and one that is refused in earnest too:
// it is refused the same, and so changes nothing.
func (a *refusalWorld) ask(op operation, who string) verdict {
	a.t.Helper()
	args := slices.Clone(op.args)
	for i, x := range args {
		args[i] = cmp.Or(a.names[x], x)
	}
	run := func(args []string) verdict {
		out, code := a.shell(who, "corex"+shellQuoted(a.words(args)...))
		d := decoded(out)
		reason := cmp.Or(d.str("reason"), d.str("code"))
		if a.older {
			reason = strings.Replace(reason, "desk", "project", 1)
		}
		v := verdict{exit: code, reason: reason, message: d.str("message"), next: d.str("next_action")}
		if code == 0 {
			v = verdict{}
		}
		return v
	}
	if !op.dry {
		return run(args)
	}
	v := run(append(slices.Clone(args), "--dry-run"))
	if v.exit != 0 {
		if real := run(args); real != v {
			a.t.Errorf("%s by %q: --dry-run is refused as %+v, and the command as %+v", op.name, who, v, real)
		}
	}
	return v
}

// fill asks each of operations of every caller, each caller at once.
func (a *refusalWorld) fill(operations []operation) {
	a.t.Helper()
	var done []chan struct{}
	for _, c := range callers {
		done = append(done, a.meanwhile(func() {
			for _, op := range operations {
				v := a.ask(op, c.who)
				a.mu.Lock()
				if a.got[op.name] == nil {
					a.got[op.name] = map[string]verdict{}
				}
				a.got[op.name][c.name] = v
				a.mu.Unlock()
			}
		}))
	}
	for _, d := range done {
		<-d
	}
	fmt.Fprintf(&a.doc, "## %s\n\n| operation |", a.state)
	for _, c := range callers {
		fmt.Fprintf(&a.doc, " %s |", c.name)
	}
	a.doc.WriteString("\n|---" + strings.Repeat("|---", len(callers)) + "|\n")
	for _, op := range operations {
		fmt.Fprintf(&a.doc, "| %s |", op.name)
		for _, c := range callers {
			fmt.Fprintf(&a.doc, " %s |", a.got[op.name][c.name])
		}
		a.doc.WriteString("\n")
	}
	a.doc.WriteString("\n")
}

// follow runs, as it is printed, the command that each refusal names, once for
// each caller, and reports it. One that is printed for the caller to run works.
func (a *refusalWorld) follow() {
	a.t.Helper()
	fmt.Fprintf(&a.doc, "### The next action of each refusal (%s)\n\n", a.state)
	ran := map[string]bool{}
	for _, c := range callers {
		for _, op := range operations {
			v := a.got[op.name][c.name]
			if v.exit == 0 || ran[c.name+v.message+v.next] {
				continue
			}
			ran[c.name+v.message+v.next] = true
			fmt.Fprintf(&a.doc, "- **%s, %s**: exit %d `%s`: %s\n", c.name, op.name, v.exit, v.reason, v.message)
			if v.next == "" {
				a.doc.WriteString("  - no next action\n")
				continue
			}
			out, code := a.shell(c.who, v.next)
			d := decoded(out)
			fmt.Fprintf(&a.doc, "  - `%s` → exit %d %s\n", v.next, code, cmp.Or(d.str("reason"), d.str("code")))
			if code != 0 {
				a.t.Errorf("%s: %s is refused %s; its next action %s exits %d %s", c.name, op.name, v, v.next, code, out)
			}
		}
	}
	a.doc.WriteString("\n")
}

// What a Coordinator changes, by operation and caller. Every other verdict
// is as in a project that has none.
var locked = map[string]map[string]string{
	"appoint, no --repo":   {"Coordinator": "yes", "standby": "yes", "no project": "yes", "other project": "yes", "user": "yes"},
	"open for the project": {"no project": "5 coordinated"},
	"open, no task named":  {"Coordinator": "5 task_unnamed", "no project": "5 coordinated", "user": "5 task_unnamed"},
	"open for a task":      {"Coordinator": "yes", "no project": "5 coordinated", "user": "yes"},
	"open for no task":     {"Coordinator": "4 no_task", "no project": "5 coordinated", "user": "4 no_task"},
	"take an Epic":         {"no project": "5 coordinated", "other project": "5 coordinated"},
	"take --force":         {"other project": "5 coordinated"},
	"close":                {"standby": "5 coordinated", "no project": "5 coordinated", "other project": "5 coordinated"},
	"revive":               {"standby": "5 coordinated", "no project": "5 coordinated", "other project": "5 coordinated"},
	"unlink":               {"standby": "5 coordinated", "no project": "5 coordinated", "other project": "5 coordinated"},
}

// Who may do what, in a project with no Coordinator, one with a Coordinator, and
// one with a Coordinator and no repository. Each refusal's next action runs as
// printed. With COREX_E2E_REFUSALS=<file>, the tables go to that file.
func TestWhoMayActOnAProject(t *testing.T) {
	states := []struct{ name, repo string }{
		{"No Coordinator", ""}, {"Appointed with a repository", "A"}, {"Appointed with --repo none", "none"},
	}
	worlds := make([]*refusalWorld, len(states))
	t.Run("ask", func(t *testing.T) {
		for i, s := range states {
			t.Run(strings.ReplaceAll(s.name, " ", "-"), func(t *testing.T) {
				a := newRefusalWorld(t, world{}, s.name, s.repo)
				worlds[i] = a
				a.fill(operations)
				a.follow()
				t.Log("\n" + a.doc.String())
			})
		}
	})
	var doc strings.Builder
	for _, a := range worlds {
		if a == nil {
			t.Skip("needs real Rex and amq servers")
		}
		doc.WriteString(a.doc.String())
	}
	if f := os.Getenv("COREX_E2E_REFUSALS"); f != "" {
		if err := os.WriteFile(filepath.Clean(f), []byte(doc.String()), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for i, a := range worlds[1:] {
		for _, op := range operations {
			for _, c := range callers {
				want := worlds[0].got[op.name][c.name].String()
				if is := locked[op.name][c.name]; is != "" {
					want = is
				} else if op.name == "open, no project named" && states[i+1].repo == "A" && (c.name == "no project" || c.name == "user") {
					want = "5 project_repository" // it is for no project, in the project's repository
				}
				if got := a.got[op.name][c.name].String(); got != want {
					t.Errorf("%s: %s by %s: %s, want %s", a.state, op.name, c.name, got, want)
				}
			}
		}
	}
}
