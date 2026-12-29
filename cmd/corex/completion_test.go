package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// `corex completion <shell>` prints a script, never an envelope, in every
// mode; sourced into its shell, the script completes every noun, verb,
// flag, and enum value of the registry, offers directories and files where
// a value is one, and never the internal callbacks.
func TestCompletionScripts(t *testing.T) {
	isolate(t)
	stubTools(t)
	type probe struct {
		cur   string
		words string // the words typed after corex, before the cursor
		want  []string
		not   []string
	}
	probes := []probe{
		{"", "", []string{"agent", "mail", "epic", "consult", "hub", "help", "completion", "version"}, []string{"hook", "inject", "__internal"}},
		{"", "epic", []string{"open", "close", "amend", "diff"}, []string{"list show approve"}},
		{"", "epic amend", []string{"list", "show", "approve", "drop"}, []string{"@none"}},
		{"--s", "agent list", []string{"--session", "--fields", "--limit", "--json"}, nil},
		{"", "agent summon --kind", []string{"review_request", "todo", "brainstorm"}, []string{"open"}},
		{"", "mail send --priority", []string{"urgent", "normal", "low"}, nil},
		{"", "epic open --cwd", []string{"@dir"}, nil},
		{"", "epic handback", []string{"@atfile"}, nil},
		{"", "epic open --goal", []string{"@file"}, nil},
		{"", "completion", []string{"bash", "zsh", "fish"}, nil},
		// A bool flag takes no value: what follows it is a verb's words again.
		{"--", "agent list --all", []string{"--session"}, nil},
		{"-", "", []string{"--version", "-V", "--help"}, nil},
		// A global flag before or between the words leaves the command named.
		{"", "--json", []string{"agent", "epic", "version"}, nil},
		{"", "--json epic", []string{"open", "close", "amend"}, []string{"agent"}},
		{"", "epic --text amend", []string{"list", "show", "approve"}, []string{"open"}},
		{"--s", "-h agent --json list", []string{"--session", "--limit"}, nil},
		{"", "--json agent summon --kind", []string{"review_request", "todo"}, []string{"open"}},
		{"", "epic --text open --cwd", []string{"@dir"}, nil},
		// A flag of the command's own ends its words, as routing has it: a
		// verb offered after it would run as an argument.
		{"", "epic amend --dry-run", []string{"@none"}, []string{"list", "approve"}},
		{"", "epic --json amend --dry-run --text", []string{"@none"}, []string{"list", "approve"}},
		{"", "epic bogus", nil, []string{"open", "list"}},
		{"", "epic amend --dry-run --goal", []string{"@file"}, []string{"list"}},
	}
	shells := map[string]string{
		"bash": `source "$1"; shift; cur="$1"; shift; __corex_candidates "$cur" $1`,
		"zsh":  `source "$1" 2>/dev/null; shift; cur="$1"; shift; __corex_candidates "$cur" ${=1}`,
		"fish": `source $argv[1]; __corex_candidates $argv[2] (string split -n ' ' -- $argv[3])`,
	}
	ran := 0
	for shell, driver := range shells {
		r := invoke(t, "", "completion", shell, "--json")
		if r.code != 0 || r.stderr != "" || strings.HasPrefix(r.stdout, "{") {
			t.Fatalf("completion %s: exit %d, stdout starts %q, stderr %q", shell, r.code, r.stdout[:min(40, len(r.stdout))], r.stderr)
		}
		if json.Valid([]byte(r.stdout)) {
			t.Fatalf("completion %s printed JSON", shell)
		}
		bin, err := exec.LookPath(shell)
		if err != nil {
			t.Logf("no %s on PATH: its script is generated, not run", shell)
			continue
		}
		script := filepath.Join(t.TempDir(), "corex."+shell)
		if err := os.WriteFile(script, []byte(r.stdout), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, p := range probes {
			var cmd *exec.Cmd
			if shell == "fish" {
				cmd = exec.Command(bin, "--no-config", "-c", driver, script, p.cur, p.words)
			} else {
				cmd = exec.Command(bin, "-c", driver, shell, script, p.cur, p.words)
			}
			outb, err := cmd.CombinedOutput()
			if err != nil {
				t.Errorf("%s %q %q: %v\n%s", shell, p.words, p.cur, err, outb)
				continue
			}
			got := strings.Fields(string(outb))
			for _, w := range p.want {
				if !contains(got, w) {
					t.Errorf("%s: after %q (cur %q) no %q in %q", shell, p.words, p.cur, w, got)
				}
			}
			for _, w := range p.not {
				if contains(got, w) || strings.Contains(string(outb), w) && strings.Contains(w, " ") {
					t.Errorf("%s: after %q (cur %q) %q is offered: %q", shell, p.words, p.cur, w, got)
				}
			}
			ran++
		}
	}
	if ran == 0 {
		t.Log("no shell ran a probe")
	}
	check(t, []want{{[]string{"completion", "tcsh"}, 2, "invalid_input"}, {[]string{"completion"}, 2, "usage"}})
}

func contains(list []string, w string) bool {
	for _, x := range list {
		if x == w {
			return true
		}
	}
	return false
}

// `corex help`, --version, and -V answer as their long forms do.
func TestHelpAndVersionForms(t *testing.T) {
	isolate(t)
	stubTools(t)
	code, env := machine(t, "help", "epic", "close")
	var h struct {
		Command string `json:"command"`
		Help    string `json:"help"`
	}
	if code != 0 || json.Unmarshal(env.Data, &h) != nil || h.Command != "epic close" || !strings.HasPrefix(h.Help, "corex epic close <session>") {
		t.Errorf("help epic close: exit %d %s", code, env.Data)
	}
	if r := invoke(t, "", "help", "--text"); r.code != 0 || !strings.Contains(r.stdout, "\n  completion ") || !strings.Contains(r.stdout, "\n  help ") {
		t.Errorf("help --text: exit %d\n%s", r.code, r.stdout)
	}
	code, env = machine(t, "help", "epik")
	if code != 2 || env.code() != "usage" || !strings.Contains(env.Error.Hint, "corex epic") {
		t.Errorf("help epik: exit %d %+v", code, env.Error)
	}
	_, v := machine(t, "version")
	for _, flag := range []string{"--version", "-V"} {
		if code, env := machine(t, flag); code != 0 || string(env.Data) != string(v.Data) {
			t.Errorf("%s: exit %d %s, want %s", flag, code, env.Data, v.Data)
		}
	}
	if r := invoke(t, "", "epic", "--text"); r.code != 0 || !strings.Contains(r.stdout, "Verbs:") {
		t.Errorf("bare epic in text: exit %d %q", r.code, r.stdout)
	}
	// A bare noun, or nothing at all, is the same page in JSON.
	for _, c := range []struct {
		args []string
		has  string
	}{{[]string{"epic"}, "  close <session> "}, {nil, "  mail ..."}} {
		if code, env := machine(t, c.args...); code != 0 || !strings.Contains(string(env.Data), c.has) {
			t.Errorf("corex %v: exit %d %+v %s", c.args, code, env.Error, env.Data)
		}
	}
	check(t, []want{{[]string{"agnet"}, 2, "usage"}})
}

// Through each shell's own completion entry (bash's registered function,
// fish's complete -C), a value after --flag= completes with the flag kept,
// a file name with spaces is one candidate, and an @FILE operand completes
// a file after its @ while a bare body offers none.
func TestCompletionInTheShell(t *testing.T) {
	driver, err := filepath.Abs(filepath.Join("testdata", "complete_pty.py"))
	if err != nil {
		t.Fatal(err)
	}
	isolate(t)
	stubTools(t)
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "this folder"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "example goal.md"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	script := func(shell string) string {
		r := invoke(t, "", "completion", shell)
		p := filepath.Join(t.TempDir(), "corex."+shell)
		if r.code != 0 || os.WriteFile(p, []byte(r.stdout), 0o600) != nil {
			t.Fatalf("completion %s: exit %d", shell, r.code)
		}
		return p
	}
	run := func(cmd *exec.Cmd) []string {
		t.Helper()
		cmd.Dir = dir
		b, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v\n%s", cmd.Args, err, b)
		}
		var lines []string
		for _, l := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
			if l != "" {
				lines = append(lines, strings.SplitN(l, "\t", 2)[0])
			}
		}
		return lines
	}
	// bash: typed on a pty with Tab and Enter, so readline's own word
	// boundaries (=, and @ kept in the word) decide what is replaced; both
	// macOS's bash 3.2 and a current bash, when present.
	py, pyErr := exec.LookPath("python3")
	var bashes []string
	if b, err := exec.LookPath("bash"); err == nil {
		bashes = append(bashes, b)
	}
	if _, err := os.Stat("/bin/bash"); err == nil && !slices.Contains(bashes, "/bin/bash") {
		bashes = append(bashes, "/bin/bash")
	}
	if pyErr != nil {
		bashes = nil
		t.Log("no python3 for the pty: bash's glue is not run")
	}
	for _, bin := range bashes {
		p := script("bash")
		for _, c := range []struct{ line, want string }{
			{"corex epic open --harness=co", "<epic><open><--harness=codex>"},
			{"corex epic open --harness co", "<epic><open><--harness><codex>"},
			{"corex --json epic open --harness=co", "<--json><epic><open><--harness=codex>"},
			{"corex epic --text cl", "<epic><--text><close>"},
			{"corex epic --json amend --dry-run l", "<epic><--json><amend><--dry-run><l>"},
			{"corex epic open --cwd=th", "<epic><open><--cwd=this folder"},
			{"corex epic open --cwd th", "<epic><open><--cwd><this folder"},
			{"corex mail send --body @ex", "<mail><send><--body><@example goal.md>"},
			{"corex mail send --body=@ex", "<mail><send><--body=@example goal.md>"},
			{"corex mail send --body ex", "<mail><send><--body><ex>"},
		} {
			got := strings.Join(run(exec.Command(py, "-I", driver, bin, p, c.line)), "")
			if !strings.HasPrefix(got, c.want) {
				t.Errorf("%s %q ran corex with %q, want %q", bin, c.line, got, c.want)
			}
		}
	}
	if bin, err := exec.LookPath("fish"); err == nil {
		p := script("fish")
		for _, c := range []struct {
			line string
			want []string
		}{
			{"corex epic open --harness=co", []string{"--harness=codex"}},
			{"corex epic open --harness co", []string{"codex"}},
			{"corex epic open --cwd th", []string{"this folder/"}},
			{"corex --json epic --text cl", []string{"close"}},
			{"corex epic --json amend --dry-run l", nil},
			{"corex mail send --body @ex", []string{"@example goal.md"}},
			{"corex mail send --body ex", nil},
		} {
			if got := run(exec.Command(bin, "--no-config", "-c", "source $argv[1]; complete -C $argv[2]", p, c.line)); strings.Join(got, "|") != strings.Join(c.want, "|") {
				t.Errorf("fish %q: %q, want %q", c.line, got, c.want)
			}
		}
	}
	if bin, err := exec.LookPath("zsh"); err == nil {
		// zsh's glue runs only under compinit in a terminal; its syntax is
		// checked, and its candidates by TestCompletionScripts.
		if b, err := exec.Command(bin, "-n", script("zsh")).CombinedOutput(); err != nil {
			t.Errorf("zsh -n: %v\n%s", err, b)
		}
	}
}
