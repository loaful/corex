package install

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/loaful/corex/internal/core"
)

func supervisorAgent(t *testing.T, kind core.Kind, content string) (Agent, string) {
	t.Helper()
	old := managedClaudeSettings
	managedClaudeSettings = filepath.Join(t.TempDir(), "none.json")
	t.Cleanup(func() { managedClaudeSettings = old })
	name := "settings.json"
	if kind == core.Codex {
		name = "config.toml"
	}
	path := filepath.Join(t.TempDir(), name)
	if content != "" {
		if err := os.WriteFile(path, []byte(content), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	return Agent{Kind: kind, Name: string(kind), SupervisorFile: path, Found: true}, path
}

// Setup turns off Claude Code's agent view and Codex's shared daemon, which
// run sessions with another terminal's REX_BLOCK; a value the user set the
// other way is kept unless --force, and remove never turns them back on.
func TestSupervisorStates(t *testing.T) {
	for _, c := range []struct {
		name, content string
		kind          core.Kind
		want          string
	}{
		{"claude no file", ``, core.Claude, "missing"},
		{"claude default", `{"hooks": {}}`, core.Claude, "missing"},
		{"claude off", `{"disableAgentView": true}`, core.Claude, "current"},
		{"claude on", `{"disableAgentView": false}`, core.Claude, "foreign"},
		{"claude env", `{"env": {"CLAUDE_CODE_DISABLE_AGENT_VIEW": "1"}}`, core.Claude, "current"},
		{"codex no file", ``, core.Codex, "missing"},
		{"codex default", "model = \"x\"\n[features]\nhooks = true\n", core.Codex, "missing"},
		{"codex off", "[features]\napps = false\ndaemon_auto_start = false # why\n[other]\n", core.Codex, "current"},
		{"codex flat", "features.daemon_auto_start = false\n[x]\n", core.Codex, "current"},
		{"codex other table", "[agents.x]\ndaemon_auto_start = false\n", core.Codex, "missing"},
		{"codex on", "[features]\ndaemon_auto_start = true\n", core.Codex, "foreign"},
		{"codex inline", "features = { hooks = true }\n", core.Codex, "missing"},
		{"codex inline off", "features = { daemon_auto_start = false }\n", core.Codex, "current"},
		{"codex quoted header", "[\"features\"]\ndaemon_auto_start = false\n", core.Codex, "current"},
		{"codex not a bool", "[features]\ndaemon_auto_start = \"false\"\n", core.Codex, "foreign"},
		{"codex in a string", "instructions = \"\"\"\n[features]\ndaemon_auto_start = false\n\"\"\"\n", core.Codex, "missing"},
	} {
		a, _ := supervisorAgent(t, c.kind, c.content)
		if got, err := supervisorState(a); err != nil || got != c.want {
			t.Errorf("%s: %q %v, want %q", c.name, got, err, c.want)
		}
	}
	a, _ := supervisorAgent(t, core.Claude, `{}`)
	if err := os.WriteFile(managedClaudeSettings, []byte(`{"disableAgentView": true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, _ := supervisorState(a); got != "current" {
		t.Errorf("managed settings turn agent view off: %q", got)
	}
}

func TestSetupTurnsAgentViewOff(t *testing.T) {
	a, path := supervisorAgent(t, core.Claude, `{"model": "x", "hooks": {}}`)
	it, err := setupSupervisor(a, Options{})
	if err != nil || it.Change != "created" {
		t.Fatalf("setup: %+v %v", it, err)
	}
	got := read(t, path)
	if !strings.Contains(got, `"disableAgentView": true`) || !strings.Contains(got, `"model": "x"`) {
		t.Errorf("settings after setup:\n%s", got)
	}
	if it, _ := setupSupervisor(a, Options{}); it.Change != "unchanged" {
		t.Errorf("second setup: %+v", it)
	}
	if it, _ := removeSupervisor(a); it.Change != "kept" || read(t, path) != got {
		t.Errorf("remove turned agent view back on: %+v", it)
	}

	a, path = supervisorAgent(t, core.Claude, `{"disableAgentView": false}`)
	if it, _ := setupSupervisor(a, Options{}); it.Change != "conflict" || read(t, path) != `{"disableAgentView": false}` {
		t.Errorf("setup overrode the user's choice: %+v\n%s", it, read(t, path))
	}
	if it, _ := setupSupervisor(a, Options{Force: true}); it.Change != "updated" || !strings.Contains(read(t, path), `"disableAgentView": true`) {
		t.Errorf("--force: %+v\n%s", it, read(t, path))
	}
}

func TestSetupTurnsTheCodexDaemonOff(t *testing.T) {
	for _, c := range []struct {
		name, content, want string
		force               bool
		change              string
	}{
		{"into features", "model = \"x\"\n\n[features]\nhooks = true\n\n[mcp]\na = 1\n",
			"model = \"x\"\n\n[features]\n" + codexDaemonComment + "\ndaemon_auto_start = false\nhooks = true\n\n[mcp]\na = 1\n", false, "created"},
		{"new table", "model = \"x\"\n[mcp]\na = 1",
			"model = \"x\"\n[mcp]\na = 1\n\n[features]\n" + codexDaemonComment + "\ndaemon_auto_start = false\n", false, "created"},
		{"no file", "", "[features]\n" + codexDaemonComment + "\ndaemon_auto_start = false\n", false, "created"},
		{"on, kept", "[features]\ndaemon_auto_start = true # mine\n", "[features]\ndaemon_auto_start = true # mine\n", false, "conflict"},
		{"on, forced", "[features]\ndaemon_auto_start = true # mine\n", "[features]\ndaemon_auto_start = false # mine\n", true, "updated"},
		{"flat, forced", "features.daemon_auto_start = true\n[other]\nhooks = true\n", "features.daemon_auto_start = false\n[other]\nhooks = true\n", true, "updated"},
		{"not a bool, forced", "[features]\ndaemon_auto_start = \"false\"\n", "[features]\ndaemon_auto_start = false\n", true, "updated"},
		// A table defined by dotted keys cannot take a [features] header.
		{"dotted features", "features.hooks = true\n[mcp]\na = 1\n", codexDaemonComment + "\nfeatures.daemon_auto_start = false\nfeatures.hooks = true\n[mcp]\na = 1\n", false, "created"},
		// A header inside a multi-line string is not the table.
		{"header in a string", "instructions = \"\"\"\n[features]\n\"\"\"\n\n[features]\nhooks = true\n",
			"instructions = \"\"\"\n[features]\n\"\"\"\n\n[features]\n" + codexDaemonComment + "\ndaemon_auto_start = false\nhooks = true\n", false, "created"},
		{"crlf", "[features]\r\nhooks = true\r\n", "[features]\r\n" + codexDaemonComment + "\r\ndaemon_auto_start = false\r\nhooks = true\r\n", false, "created"},
		// An inline table cannot be edited by lines: left for the user.
		{"inline", "features = { hooks = true }\n", "features = { hooks = true }\n", false, "conflict"},
		{"inline on, forced", "features = { daemon_auto_start = true }\n", "features = { daemon_auto_start = true }\n", true, "conflict"},
	} {
		a, path := supervisorAgent(t, core.Codex, c.content)
		it, err := setupSupervisor(a, Options{Force: c.force})
		if err != nil || it.Change != c.change {
			t.Errorf("%s: %+v %v", c.name, it, err)
			continue
		}
		got := ""
		if _, err := os.Stat(path); err == nil {
			got = read(t, path)
		}
		if got != c.want {
			t.Errorf("%s: config.toml\n%q\nwant\n%q", c.name, got, c.want)
		}
		if st, _ := supervisorState(a); c.change != "conflict" && st != "current" {
			t.Errorf("%s: state after setup %q", c.name, st)
		}
	}
	a, path := supervisorAgent(t, core.Codex, "[features]\nhooks = true\n")
	if _, err := setupSupervisor(a, Options{}); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0o640 {
		t.Errorf("the file mode was not kept: %v %v", st.Mode(), err)
	}
	a, _ = supervisorAgent(t, core.Codex, "[features]\nhooks = \n")
	if _, err := setupSupervisor(a, Options{}); err == nil {
		t.Error("a config.toml that does not parse was edited")
	}
}

func TestParseTOMLHeaderAndScanLines(t *testing.T) {
	for _, tc := range []struct {
		line    string
		want    []string
		isArray bool
		ok      bool
	}{
		{`[features]`, []string{"features"}, false, true},
		{`  [ features ] # comment`, []string{"features"}, false, true},
		{`["features"]`, []string{"features"}, false, true},
		{`['features']`, []string{"features"}, false, true},
		{`[projects."/work/a"]`, []string{"projects", "/work/a"}, false, true},
		{`[ projects . '/work/a' ]`, []string{"projects", "/work/a"}, false, true},
		{`[projects."a\"b\\c\u0020d\U00000021"]`, []string{"projects", `a"b\c d!`}, false, true},
		{`[[items]]`, []string{"items"}, true, true},
		{`[[projects."/work/a"]] # arr`, []string{"projects", "/work/a"}, true, true},
		{`[features] trailing`, nil, false, false},
		{`[features`, nil, false, false},
		{`key = "[features]"`, nil, false, false},
	} {
		got, isArr, ok := parseTOMLHeader(tc.line)
		if ok != tc.ok || isArr != tc.isArray || !slices.Equal(got, tc.want) {
			t.Errorf("parseTOMLHeader(%q) = (%q, %v, %v), want (%q, %v, %v)",
				tc.line, got, isArr, ok, tc.want, tc.isArray, tc.ok)
		}
	}

	// Verify single-line strings/comments with triple quotes do not toggle
	// multi-line state, and fake headers inside """ / ''' do not change section.
	lines := []string{
		`a = '"""' # '''`,
		`[features]`,
		`doc1 = """`,
		`[other]`,
		`\"\"\" still in string """"`,
		`daemon_auto_start = true`,
		`doc2 = '''`,
		`[another]`,
		`'''`,
		`[[arr]]`,
		`features.daemon_auto_start = true`,
	}
	info := scanTOMLLines(lines)
	if !info[0].section.isRoot() || info[0].inString {
		t.Fatalf("line 0: %+v", info[0])
	}
	if !info[1].header || !info[1].section.equal("features") {
		t.Fatalf("line 1: %+v", info[1])
	}
	if !info[3].inString || !info[3].section.equal("features") {
		t.Fatalf("line 3 (fake header in basic multiline): %+v", info[3])
	}
	if info[5].inString || !info[5].section.equal("features") {
		t.Fatalf("line 5 (after 4-quote close): %+v", info[5])
	}
	if !info[7].inString || !info[7].section.equal("features") {
		t.Fatalf("line 7 (fake header in literal multiline): %+v", info[7])
	}
	if info[10].section.isRoot() || info[10].section.equal("features") || !info[10].section.array {
		t.Fatalf("line 10 (inside [[arr]]): %+v", info[10])
	}
}

func TestDaemonEditsEdgeCases(t *testing.T) {
	for _, tc := range []struct {
		name, content, want string
		force               bool
	}{
		{
			name:    "quoted features header",
			content: "[\"features\"]\nhooks = true\n",
			want:    "[\"features\"]\n" + codexDaemonComment + "\ndaemon_auto_start = false\nhooks = true\n",
		},
		{
			name:    "fake header in literal multiline string",
			content: "[features]\nnote = '''\n[other]\n'''\ndaemon_auto_start = true\n",
			want:    "[features]\nnote = '''\n[other]\n'''\ndaemon_auto_start = false\n",
			force:   true,
		},
		{
			name:    "array table resets root before features.daemon_auto_start",
			content: "[[items]]\nfeatures.daemon_auto_start = true\n",
			want:    "[[items]]\nfeatures.daemon_auto_start = true\n\n[features]\n" + codexDaemonComment + "\ndaemon_auto_start = false\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, path := supervisorAgent(t, core.Codex, tc.content)
			it, err := setupSupervisor(a, Options{Force: tc.force})
			if err != nil || (it.Change != "created" && it.Change != "updated") {
				t.Fatalf("setupSupervisor: %+v %v", it, err)
			}
			if got := read(t, path); got != tc.want {
				t.Fatalf("got:\n%q\nwant:\n%q", got, tc.want)
			}
		})
	}
}
