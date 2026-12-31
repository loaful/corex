package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

type trustItem struct {
	Dir, Root, Status, Source, Claude, Codex, Note, Error string
	Exists                                                bool
	RootDeclared                                          *bool `json:"root_declared"`
}

type trustItems struct {
	Items  []trustItem
	Grants []trustItem
	DryRun bool `json:"dry_run"`
}

func trustData(t *testing.T, args ...string) (int, envelope, trustItems) {
	t.Helper()
	code, env := machine(t, args...)
	var d trustItems
	if env.Data != nil && string(env.Data) != "null" {
		if err := json.Unmarshal(env.Data, &d); err != nil {
			t.Fatalf("%v: %v %s", args, err, env.Data)
		}
	}
	return code, env, d
}

func readAll(t *testing.T, paths ...string) [][]byte {
	t.Helper()
	var out [][]byte
	for _, p := range paths {
		b, _ := os.ReadFile(p)
		out = append(out, b)
	}
	return out
}

func sameBytes(t *testing.T, label string, paths []string, before [][]byte) {
	t.Helper()
	for i, b := range readAll(t, paths...) {
		if !bytes.Equal(b, before[i]) {
			t.Errorf("%s changed %s:\n%s", label, paths[i], b)
		}
	}
}

// trust list reports each grant with its live store state, as JSON and as
// a table, and writes nothing; trust revoke --dry-run reports what each
// store would get and writes nothing; trust revoke takes the grant back
// per directory, a directory with no grant failing alone (and the command,
// not_found, when it is the only one).
func TestTrustListAndRevokeCommands(t *testing.T) {
	home := isolate(t)
	repo := filepath.Join(home, "projects", "app")
	if out, err := exec.Command("git", "init", "-q", repo).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	notes := filepath.Join(home, "notes")
	if err := os.MkdirAll(notes, 0o700); err != nil {
		t.Fatal(err)
	}
	if code, env := machine(t, "trust", "grant", repo, notes); code != 0 {
		t.Fatalf("grant: %d %s", code, env.Data)
	}
	book := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "corex", "trust.json")
	stores := []string{book, filepath.Join(home, ".claude.json"), filepath.Join(home, ".codex", "config.toml"), filepath.Join(os.Getenv("COREX_HOME"), "logs", "trust.log")}
	before := readAll(t, stores...)

	code, _, list := trustData(t, "trust", "list")
	if code != 0 || len(list.Items) != 2 {
		t.Fatalf("list: %d %+v", code, list)
	}
	if it := list.Items[0]; it.Root != repo || it.Source != "explicit" || !it.Exists || it.Claude != "trusted" || it.Codex != "trusted" || it.RootDeclared != nil {
		t.Errorf("list[0] %+v", it)
	}
	if it := list.Items[1]; it.Root != notes || it.Claude != "trusted" || it.Codex != "not_git" {
		t.Errorf("list[1] %+v", it)
	}
	r := invoke(t, "", "trust", "list", "--text")
	if r.code != 0 || !strings.Contains(r.stdout, "ROOT") || !strings.Contains(r.stdout, "CLAUDE") || !strings.Contains(r.stdout, repo) || strings.HasPrefix(r.stdout, "{") {
		t.Errorf("list --text: %d %q", r.code, r.stdout)
	}
	sameBytes(t, "trust list", stores, before)

	code, _, dry := trustData(t, "trust", "revoke", repo, "--dry-run")
	if code != 0 || !dry.DryRun || len(dry.Items) != 1 {
		t.Fatalf("revoke --dry-run: %d %+v", code, dry)
	}
	if it := dry.Items[0]; it.Status != "would_revoke" || it.Root != repo || it.Claude != "revoked" || it.Codex != "revoked" || it.Source != "explicit" {
		t.Errorf("revoke --dry-run %+v", it)
	}
	sameBytes(t, "trust revoke --dry-run", stores, before)

	missing := filepath.Join(home, "never")
	code, env, got := trustData(t, "trust", "revoke", filepath.Join(repo, "."), missing)
	if code != 7 || env.code() != "partial_failure" || !strings.Contains(env.Error.Message, "1 of 2 directories failed: "+missing) || len(got.Items) != 2 {
		t.Fatalf("revoke: %d %+v %+v", code, env.Error, got)
	}
	if it := got.Items[0]; it.Status != "revoked" || it.Root != repo || it.Claude != "revoked" || it.Codex != "revoked" {
		t.Errorf("revoke[0] %+v", it)
	}
	if it := got.Items[1]; it.Status != "failed" || !strings.Contains(it.Error, "not granted") {
		t.Errorf("revoke[1] %+v", it)
	}
	r = invoke(t, "", "trust", "revoke", missing, "--json")
	if !strings.Contains(r.stdout, `"complete":false`) {
		t.Errorf("a failed item is not meta.complete=false: %s", r.stdout)
	}
	if code, env := machine(t, "trust", "revoke", missing); code != 4 || env.code() != "not_found" || env.Error.Details["kind"] != "grant" {
		t.Errorf("revoke of no grant: %d %+v", code, env.Error)
	}
	if _, _, list = trustData(t, "trust", "list"); len(list.Items) != 1 || list.Items[0].Root != notes {
		t.Errorf("list after the revoke %+v", list)
	}
	claude, _ := os.ReadFile(stores[1])
	codex, _ := os.ReadFile(stores[2])
	if !strings.Contains(string(claude), repo) || strings.Contains(string(codex), repo) {
		t.Errorf("stores after the revoke:\n%s\n%s", claude, codex)
	}
	if log, _ := os.ReadFile(stores[3]); !strings.Contains(string(log), `"action":"revoke"`) {
		t.Errorf("trust.log %s", log)
	}
	check(t, []want{
		{[]string{"trust", "revoke"}, 2, "usage"},
		{[]string{"trust", "list", "x"}, 2, "usage"},
		{[]string{"trust", "root", "remove", "--revoke"}, 2, "usage"},
	})
}

// A command of tier user (trust grant|revoke, trust root add|remove, hub
// add|remove, install setup|remove) is the user's own shell's alone: a
// personal agent, an agent the user started, and a harness no hook adopted
// are refused with guard_denied (exit 6) reason user_only, dry run or not,
// and nothing is written.
func TestTierUserCommandsAreTheUsersShellsAlone(t *testing.T) {
	home := isolate(t)
	dir := t.TempDir()
	s := store.Store{P: store.Paths{Home: os.Getenv("COREX_HOME")}}
	if err := putAgent(s, testAgent{Handle: "claude-01", Kind: core.Claude, Role: core.PersonalRole, Server: "unix:///t.sock", BlockID: "block:personal",
		SessionID: "session:hub", WindowID: "window:1", AgentPID: os.Getpid()}); err != nil {
		t.Fatal(err)
	}
	if err := putAgent(s, testAgent{Handle: "codex-02", Kind: core.Codex, Server: "unix:///t.sock", BlockID: "block:alone",
		SessionID: "session:solo", WindowID: "window:1", AgentPID: exitedPID}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		label string
		block string
		env   map[string]string
	}{
		{"a personal agent's pane", "block:personal", nil},
		{"an agent the user started", "block:alone", nil},
		{"a harness no hook adopted", "", map[string]string{"CLAUDE_CODE_SESSION_ID": "desktop"}},
	} {
		runInPane(t, s, c.block)
		for k, v := range c.env {
			t.Setenv(k, v)
		}
		for _, args := range [][]string{{"trust", "revoke", dir}, {"trust", "revoke", dir, "--dry-run"}, {"trust", "root", "remove", dir, "--revoke"}, {"hub", "add", dir}} {
			code, e := machine(t, args...)
			if code != 6 || e.code() != "guard_denied" || e.Error.Details["reason"] != "user_only" {
				t.Errorf("%s %v: %d %+v", c.label, args, code, e.Error)
			}
		}
		for k := range c.env {
			t.Setenv(k, "")
		}
	}
	runInPane(t, s, "")
	if _, err := os.Stat(filepath.Join(home, ".config", "corex")); !os.IsNotExist(err) {
		t.Errorf("a refused revoke wrote: %v", err)
	}
	// A harness no hook adopted reads the list.
	t.Setenv("CLAUDE_CODE_SESSION_ID", "1")
	if code, env := machine(t, "trust", "list"); code != 0 {
		t.Errorf("a harness's trust list: %d %+v", code, env.Error)
	}
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
}

// trust root remove lists the grants each removed root made and keeps
// them; with --revoke it revokes exactly those, --dry-run previewing both.
func TestTrustRootRemoveRevoke(t *testing.T) {
	home := isolate(t)
	root := filepath.Join(home, "src")
	a, mine := filepath.Join(root, "a"), filepath.Join(root, "mine")
	for _, d := range []string{a, mine} {
		if out, err := exec.Command("git", "init", "-q", d).CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
	}
	check(t, []want{{[]string{"trust", "root", "add", root}, 0, ""}, {[]string{"trust", "grant", a, mine}, 0, ""}})
	// a was granted by the root, as a preflight under it would have.
	book := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "corex", "trust.json")
	raw, _ := os.ReadFile(book)
	var b map[string]any
	if err := json.Unmarshal(raw, &b); err != nil {
		t.Fatal(err)
	}
	b["grants"].([]any)[0].(map[string]any)["source"] = "root:" + root
	raw, _ = json.Marshal(b)
	if err := os.WriteFile(book, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	stores := []string{book, filepath.Join(home, ".claude.json"), filepath.Join(home, ".codex", "config.toml")}
	before := readAll(t, stores...)

	code, _, kept := trustData(t, "trust", "root", "remove", root, "--dry-run")
	if code != 0 || len(kept.Items) != 0 || len(kept.Grants) != 1 || kept.Grants[0].Root != a || kept.Grants[0].Source != "root:"+root || kept.Grants[0].Status != "" {
		t.Fatalf("remove --dry-run: %d %+v", code, kept)
	}
	code, _, dry := trustData(t, "trust", "root", "remove", root, "--revoke", "--dry-run")
	if code != 0 || len(dry.Grants) != 1 || dry.Grants[0].Status != "would_revoke" || dry.Grants[0].Claude != "revoked" || dry.Grants[0].Codex != "revoked" {
		t.Fatalf("remove --revoke --dry-run: %d %+v", code, dry)
	}
	sameBytes(t, "trust root remove --revoke --dry-run", stores, before)
	code, _, rm := trustData(t, "trust", "root", "remove", root, "--revoke")
	if code != 0 || len(rm.Items) != 0 || len(rm.Grants) != 1 || rm.Grants[0].Status != "revoked" || rm.Grants[0].Root != a || rm.Grants[0].Note != "" {
		t.Fatalf("remove --revoke: %d %+v", code, rm)
	}
	if _, _, list := trustData(t, "trust", "list"); len(list.Items) != 1 || list.Items[0].Root != mine || list.Items[0].Claude != "trusted" {
		t.Errorf("list after the cascade %+v", list)
	}
}

// A revoke that was done succeeds even when logs/trust.log cannot take
// its line (review S3-2): exit 0, the item revoked, and a warning naming
// the log failure, for trust revoke and trust root remove --revoke.
func TestTrustRevokeUnloggedIsAWarning(t *testing.T) {
	home := isolate(t)
	root := filepath.Join(home, "src")
	a, b := filepath.Join(root, "a"), filepath.Join(root, "b")
	for _, d := range []string{a, b} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	check(t, []want{{[]string{"trust", "root", "add", root}, 0, ""}, {[]string{"trust", "grant", a, b}, 0, ""}})
	book := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "corex", "trust.json")
	raw, _ := os.ReadFile(book)
	if err := os.WriteFile(book, bytes.ReplaceAll(raw, []byte(`"source": "explicit"`), []byte(`"source": "root:`+root+`"`)), 0o600); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(os.Getenv("COREX_HOME"), "logs", "trust.log")
	if err := os.Remove(log); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(log, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"trust", "revoke", a}, {"trust", "root", "remove", root, "--revoke"}} {
		code, env, d := trustData(t, args...)
		items := d.Items
		if args[1] == "root" {
			items = d.Grants
		}
		if code != 0 || len(items) != 1 || items[0].Status != "revoked" || len(env.Warnings) != 1 || !strings.Contains(env.Warnings[0], "trust.log did not record it") {
			t.Errorf("%v: %d %+v %v", args, code, d, env.Warnings)
		}
	}
}

// A grant that was done succeeds even when logs/trust.log cannot take its
// line: exit 0, the item granted, and a warning naming the log failure.
func TestTrustGrantUnloggedIsAWarning(t *testing.T) {
	home := isolate(t)
	a := filepath.Join(home, "src", "a")
	if err := os.MkdirAll(a, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(os.Getenv("COREX_HOME"), "logs", "trust.log"), 0o700); err != nil {
		t.Fatal(err)
	}
	code, env, d := trustData(t, "trust", "grant", a)
	if code != 0 || len(d.Items) != 1 || d.Items[0].Status != "granted" || len(env.Warnings) != 1 || !strings.Contains(env.Warnings[0], "granted "+d.Items[0].Root+", but logs/trust.log did not record it") {
		t.Errorf("%d %+v %v", code, d, env.Warnings)
	}
	if _, _, list := trustData(t, "trust", "list"); len(list.Items) != 1 || list.Items[0].Claude != "trusted" {
		t.Errorf("list after the grant %+v", list)
	}
}
