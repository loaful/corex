package install

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	toml "github.com/pelletier/go-toml/v2"
)

const claudeJSON = `{
  "numStartups": 2318,
  "userID": "abc",
  "bigNumber": 12345678901234567890,
  "projects": {
    "/work/old": {
      "allowedTools": [],
      "hasTrustDialogAccepted": false,
      "lastCost": 0.25
    },
    "/work/other": {
      "hasTrustDialogAccepted": true
    }
  },
  "zLast": "kept last"
}
`

func readJSON(t *testing.T, path string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var v map[string]any
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

// Trusting a project in Claude's config sets that one key: every other key
// keeps its value and its place, numbers keep their digits, and a second
// grant writes nothing.
func TestTrustClaudeProjectSetsOnlyThatKey(t *testing.T) {
	file := filepath.Join(t.TempDir(), ".claude.json")
	if err := os.WriteFile(file, []byte(claudeJSON), 0o640); err != nil {
		t.Fatal(err)
	}
	before := readJSON(t, file)
	for _, root := range []string{"/work/old", "/work/new"} {
		changed, err := TrustClaudeProject(context.Background(), file, root)
		if err != nil || !changed {
			t.Fatalf("%s: changed %v err %v", root, changed, err)
		}
	}
	after := readJSON(t, file)
	want := before
	projects := want["projects"].(map[string]any)
	projects["/work/old"].(map[string]any)["hasTrustDialogAccepted"] = true
	projects["/work/new"] = map[string]any{"hasTrustDialogAccepted": true}
	if !reflect.DeepEqual(after, want) {
		t.Fatalf("after\n%v\nwant\n%v", after, want)
	}
	b, _ := os.ReadFile(file)
	if !strings.Contains(string(b), "12345678901234567890") || strings.Index(string(b), `"numStartups"`) > strings.Index(string(b), `"zLast"`) {
		t.Fatalf("digits or order lost:\n%s", b)
	}
	if st, _ := os.Stat(file); st.Mode().Perm() != 0o640 {
		t.Fatalf("mode %v", st.Mode().Perm())
	}
	if _, err := os.Stat(file + ".lock"); !os.IsNotExist(err) {
		t.Fatalf("the lock was left behind: %v", err)
	}
	stamp, _ := os.Stat(file)
	time.Sleep(10 * time.Millisecond)
	if changed, err := TrustClaudeProject(context.Background(), file, "/work/new"); err != nil || changed {
		t.Fatalf("a second grant: changed %v err %v", changed, err)
	}
	if again, _ := os.Stat(file); !again.ModTime().Equal(stamp.ModTime()) {
		t.Fatal("a second grant rewrote the file")
	}
	trusted, err := ClaudeTrustedProjects(file)
	if err != nil || !trusted["/work/old"] || !trusted["/work/new"] || !trusted["/work/other"] || len(trusted) != 3 {
		t.Fatalf("trusted %v %v", trusted, err)
	}
}

// A missing config gets one with just that project; a config that is not a
// JSON object is left alone.
func TestTrustClaudeProjectCreatesOrRefuses(t *testing.T) {
	file := filepath.Join(t.TempDir(), "cfg", ".claude.json")
	if changed, err := TrustClaudeProject(context.Background(), file, "/p"); err != nil || !changed {
		t.Fatalf("changed %v err %v", changed, err)
	}
	if got := readJSON(t, file); !reflect.DeepEqual(got, map[string]any{"projects": map[string]any{"/p": map[string]any{"hasTrustDialogAccepted": true}}}) {
		t.Fatalf("%v", got)
	}
	bad := filepath.Join(t.TempDir(), ".claude.json")
	os.WriteFile(bad, []byte(`{"projects": [1]}`), 0o600)
	if _, err := TrustClaudeProject(context.Background(), bad, "/p"); err == nil {
		t.Fatal("a projects array was overwritten")
	}
	if b, _ := os.ReadFile(bad); string(b) != `{"projects": [1]}` {
		t.Fatalf("rewritten: %s", b)
	}
}

// The <file>.lock directory is Claude's: a live one is waited for, a stale
// one is taken over, and a grant whose context ends first writes nothing.
func TestTrustClaudeProjectHonoursClaudesLock(t *testing.T) {
	file := filepath.Join(t.TempDir(), ".claude.json")
	os.WriteFile(file, []byte("{}"), 0o600)
	if err := os.Mkdir(file+".lock", 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := TrustClaudeProject(ctx, file, "/p"); err == nil {
		t.Fatal("wrote while Claude held its lock")
	}
	if b, _ := os.ReadFile(file); string(b) != "{}" {
		t.Fatalf("written under a live lock: %s", b)
	}
	old := time.Now().Add(-time.Minute)
	os.Chtimes(file+".lock", old, old)
	if changed, err := TrustClaudeProject(context.Background(), file, "/p"); err != nil || !changed {
		t.Fatalf("a stale lock: changed %v err %v", changed, err)
	}
}

// Concurrent grants of different projects each keep their key.
func TestTrustClaudeProjectConcurrentGrantsKeepEveryKey(t *testing.T) {
	file := filepath.Join(t.TempDir(), ".claude.json")
	os.WriteFile(file, []byte(claudeJSON), 0o600)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := TrustClaudeProject(context.Background(), file, fmt.Sprintf("/c/%d", i)); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	trusted, _ := ClaudeTrustedProjects(file)
	for i := range 8 {
		if !trusted[fmt.Sprintf("/c/%d", i)] {
			t.Errorf("/c/%d lost: %v", i, trusted)
		}
	}
}

const codexTOML = `# my codex config
model = "gpt-6" # inline comment
approval_policy = "never"

[projects."/work/a"]
trust_level = "untrusted" # keep this comment

[projects."/work/b"]
hide = true

[tui]
theme = "dark"
`

func codexDoc(t *testing.T, path string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	doc := map[string]any{}
	if err := toml.Unmarshal(b, &doc); err != nil {
		t.Fatalf("%v\n%s", err, b)
	}
	return doc
}

// Trusting a project in config.toml changes only its trust_level: an
// existing line is rewritten in place, a table without one gets it, a new
// project gets its table at the end, comments stay, and a second grant
// writes nothing.
func TestTrustCodexProjectSetsOnlyThatKey(t *testing.T) {
	config := filepath.Join(t.TempDir(), "config.toml")
	os.WriteFile(config, []byte(codexTOML), 0o600)
	for _, root := range []string{"/work/a", "/work/b", "/work/new dir/x.y"} {
		if changed, err := TrustCodexProject(config, root); err != nil || !changed {
			t.Fatalf("%s: changed %v err %v", root, changed, err)
		}
	}
	got := codexDoc(t, config)
	want := map[string]any{
		"model": "gpt-6", "approval_policy": "never",
		"projects": map[string]any{
			"/work/a":           map[string]any{"trust_level": "trusted"},
			"/work/b":           map[string]any{"hide": true, "trust_level": "trusted"},
			"/work/new dir/x.y": map[string]any{"trust_level": "trusted"},
		},
		"tui": map[string]any{"theme": "dark"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v\nwant %v", got, want)
	}
	text, _ := os.ReadFile(config)
	for _, keep := range []string{"# my codex config", `model = "gpt-6" # inline comment`, `trust_level = "trusted" # keep this comment`} {
		if !strings.Contains(string(text), keep) {
			t.Errorf("lost %q:\n%s", keep, text)
		}
	}
	if !strings.HasSuffix(string(text), "[projects.\"/work/new dir/x.y\"]\ntrust_level = \"trusted\"\n") {
		t.Errorf("new table not appended:\n%s", text)
	}
	stamp, _ := os.ReadFile(config)
	if changed, err := TrustCodexProject(config, "/work/a"); err != nil || changed {
		t.Fatalf("a second grant: changed %v err %v", changed, err)
	}
	if again, _ := os.ReadFile(config); !bytes.Equal(again, stamp) {
		t.Fatal("a second grant rewrote the file")
	}
	for root, want := range map[string]bool{"/work/a": true, "/work/b": true, "/work/c": false} {
		if ok, err := CodexProjectTrusted(config, root); err != nil || ok != want {
			t.Errorf("%s: %v %v", root, ok, err)
		}
	}
}

// A missing config.toml gets just the table; one that does not parse is
// left alone.
func TestTrustCodexProjectCreatesOrRefuses(t *testing.T) {
	config := filepath.Join(t.TempDir(), "codex", "config.toml")
	if changed, err := TrustCodexProject(config, "/p"); err != nil || !changed {
		t.Fatalf("changed %v err %v", changed, err)
	}
	if b, _ := os.ReadFile(config); string(b) != "[projects.\"/p\"]\ntrust_level = \"trusted\"\n" {
		t.Fatalf("%q", b)
	}
	bad := filepath.Join(t.TempDir(), "config.toml")
	os.WriteFile(bad, []byte("model = \n"), 0o600)
	if _, err := TrustCodexProject(bad, "/p"); err == nil {
		t.Fatal("a broken config was edited")
	}
}

// A ~/.claude.json symlink whose target is missing (a dotfiles link not
// yet stowed) is refused, never replaced by a regular file.
func TestTrustClaudeProjectKeepsADanglingSymlink(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, ".claude.json")
	if err := os.Symlink(filepath.Join(dir, "dotfiles", "claude.json"), file); err != nil {
		t.Fatal(err)
	}
	if _, err := TrustClaudeProject(context.Background(), file, "/p"); err == nil {
		t.Fatal("a dangling symlink was written through")
	}
	if st, err := os.Lstat(file); err != nil || st.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the symlink was replaced: %v %v", st, err)
	}
}

// A new project in a config of hundreds is one parse, not one per table.
func TestTrustCodexProjectAppendsANewProjectAtOnce(t *testing.T) {
	config := filepath.Join(t.TempDir(), "config.toml")
	var b strings.Builder
	for i := range 400 {
		fmt.Fprintf(&b, "[projects.\"/p/%d\"]\ntrust_level = \"trusted\"\n\n", i)
	}
	os.WriteFile(config, []byte(b.String()), 0o600)
	start := time.Now()
	if changed, err := TrustCodexProject(config, "/p/new"); err != nil || !changed {
		t.Fatalf("changed %v err %v", changed, err)
	}
	if d := time.Since(start); d > 300*time.Millisecond {
		t.Errorf("took %v", d)
	}
	if ok, _ := CodexProjectTrusted(config, "/p/new"); !ok {
		t.Fatal("not trusted")
	}
}

// Revoking a project in Claude's config sets its hasTrustDialogAccepted to
// false and keeps every other key, the project's own included, in place;
// a project not trusted (absent, or already false) writes nothing, not even
// the lock, and neither does a missing file.
func TestUntrustClaudeProjectClearsOnlyThatKey(t *testing.T) {
	file := filepath.Join(t.TempDir(), ".claude.json")
	if err := os.WriteFile(file, []byte(claudeJSON), 0o640); err != nil {
		t.Fatal(err)
	}
	if changed, err := TrustClaudeProject(context.Background(), file, "/work/old"); err != nil || !changed {
		t.Fatalf("grant: %v %v", changed, err)
	}
	if changed, err := UntrustClaudeProject(context.Background(), file, "/work/old"); err != nil || !changed {
		t.Fatalf("revoke: %v %v", changed, err)
	}
	b, _ := os.ReadFile(file)
	if !bytes.Equal(b, []byte(claudeJSON)) {
		t.Fatalf("grant then revoke did not restore the file:\n%s", b)
	}
	if st, _ := os.Stat(file); st.Mode().Perm() != 0o640 {
		t.Errorf("mode %v", st.Mode().Perm())
	}
	for _, root := range []string{"/work/old", "/work/none"} {
		if changed, err := UntrustClaudeProject(context.Background(), file, root); err != nil || changed {
			t.Errorf("%s: changed %v err %v", root, changed, err)
		}
	}
	if again, _ := os.ReadFile(file); !bytes.Equal(again, b) {
		t.Fatal("a revoke of an untrusted project rewrote the file")
	}
	if _, err := os.Stat(file + ".lock"); !os.IsNotExist(err) {
		t.Errorf("lock left behind: %v", err)
	}
	if changed, err := UntrustClaudeProject(context.Background(), file, "/work/other"); err != nil || !changed {
		t.Fatalf("revoke /work/other: %v %v", changed, err)
	}
	if trusted, _ := ClaudeTrustedProjects(file); len(trusted) != 0 {
		t.Errorf("still trusted: %v", trusted)
	}
	got := readJSON(t, file)
	if p := got["projects"].(map[string]any)["/work/other"]; !reflect.DeepEqual(p, map[string]any{"hasTrustDialogAccepted": false}) {
		t.Errorf("/work/other = %v", p)
	}
	missing := filepath.Join(t.TempDir(), "none", ".claude.json")
	if changed, err := UntrustClaudeProject(context.Background(), missing, "/p"); err != nil || changed {
		t.Fatalf("missing file: %v %v", changed, err)
	}
	if _, err := os.Stat(filepath.Dir(missing)); !os.IsNotExist(err) {
		t.Errorf("a revoke created %s", filepath.Dir(missing))
	}
}

// Revoking a project in config.toml drops its trust_level = "trusted" and
// nothing else: a table holding nothing else leaves with its header, so a
// grant then a revoke restores the file byte for byte; another project's
// trust, comments, and the user's own "untrusted" stay; an untrusted or
// absent project writes nothing; the preview checks the edit and writes
// nothing.
func TestUntrustCodexProjectDropsOnlyItsTrust(t *testing.T) {
	config := filepath.Join(t.TempDir(), "config.toml")
	text := codexTOML + `
[projects."/work/c"]
# kept with the table
trust_level = "trusted" # gone with the line
other = 1

[projects."/work/d"]
trust_level = "trusted"
`
	os.WriteFile(config, []byte(text), 0o640)
	for _, root := range []string{"/work/new", "/work/b"} {
		if _, err := TrustCodexProject(config, root); err != nil {
			t.Fatal(err)
		}
	}
	granted, _ := os.ReadFile(config)
	for _, root := range []string{"/work/a", "/work/none"} {
		if changed, _, err := UntrustCodexProject(config, root); err != nil || changed {
			t.Errorf("%s: changed %v err %v", root, changed, err)
		}
	}
	if again, _ := os.ReadFile(config); !bytes.Equal(again, granted) {
		t.Fatal("revoking an untrusted or absent project rewrote the file")
	}
	if would, err := PreviewUntrustCodexProject(config, "/work/c"); err != nil || !would {
		t.Fatalf("preview: %v %v", would, err)
	}
	if again, _ := os.ReadFile(config); !bytes.Equal(again, granted) {
		t.Fatal("the preview wrote")
	}
	for _, root := range []string{"/work/new", "/work/b", "/work/c"} {
		if changed, _, err := UntrustCodexProject(config, root); err != nil || !changed {
			t.Fatalf("%s: changed %v err %v", root, changed, err)
		}
	}
	got, _ := os.ReadFile(config)
	want := codexTOML + `
[projects."/work/c"]
# kept with the table
other = 1

[projects."/work/d"]
trust_level = "trusted"
`
	if string(got) != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
	if st, _ := os.Stat(config); st.Mode().Perm() != 0o640 {
		t.Errorf("mode %v", st.Mode().Perm())
	}
	levels, err := CodexTrustLevels(config)
	if err != nil || !reflect.DeepEqual(levels, map[string]string{"/work/a": "untrusted", "/work/d": "trusted"}) {
		t.Errorf("levels %v %v", levels, err)
	}
}

// A trust Codex holds in a form no line edit removes alone (an inline
// table) is refused with the edit to make by hand, and the file is kept.
func TestUntrustCodexProjectRefusesAnInlineTable(t *testing.T) {
	config := filepath.Join(t.TempDir(), "config.toml")
	text := "[projects]\n\"/p\" = { trust_level = \"trusted\", hide = true }\n"
	os.WriteFile(config, []byte(text), 0o600)
	if _, _, err := UntrustCodexProject(config, "/p"); err == nil || !strings.Contains(err.Error(), "by hand") {
		t.Errorf("err %v", err)
	}
	if _, err := PreviewUntrustCodexProject(config, "/p"); err == nil || !strings.Contains(err.Error(), "by hand") {
		t.Errorf("preview err %v", err)
	}
	if b, _ := os.ReadFile(config); string(b) != text {
		t.Fatalf("rewritten: %s", b)
	}
}

// A dotted key under [projects] is removed by its line.
func TestUntrustCodexProjectRemovesADottedKey(t *testing.T) {
	config := filepath.Join(t.TempDir(), "config.toml")
	os.WriteFile(config, []byte("[projects]\n\"/q\".trust_level = \"trusted\"\n\"/p\".trust_level = \"trusted\"\n"), 0o600)
	if changed, _, err := UntrustCodexProject(config, "/p"); err != nil || !changed {
		t.Fatalf("%v %v", changed, err)
	}
	if b, _ := os.ReadFile(config); string(b) != "[projects]\n\"/q\".trust_level = \"trusted\"\n" {
		t.Fatalf("%q", b)
	}
}

// A removal's undo puts the removed lines back in their own table, however
// its header is spelled, after a concurrent edit elsewhere in the file:
// the trust comes back, the other key and the new edit stay (review S3-1,
// round 2). The appended table's undo restores the file byte for byte.
func TestUntrustCodexProjectUndoPutsItBackInItsOwnTable(t *testing.T) {
	for name, text := range map[string]string{
		"quoted":   "# mine\n[\"projects\".\"/p\"]\ntrust_level = \"trusted\"\nother = true\n",
		"bare":     "# mine\n[projects.\"/p\"]\ntrust_level = \"trusted\" # keep\nother = true\n",
		"appended": "model = \"m\"\n\n[projects.\"/p\"]\ntrust_level = \"trusted\"\n",
		"dotted":   "[projects]\n\"/q\".trust_level = \"trusted\"\n\"/p\".trust_level = \"trusted\"\n",
	} {
		t.Run(name, func(t *testing.T) {
			config := filepath.Join(t.TempDir(), "config.toml")
			os.WriteFile(config, []byte(text), 0o600)
			changed, undo, err := UntrustCodexProject(config, "/p")
			if err != nil || !changed || undo == nil {
				t.Fatalf("%v %v", changed, err)
			}
			if ok, _ := CodexProjectTrusted(config, "/p"); ok {
				t.Fatal("still trusted")
			}
			if err := undo(); err != nil {
				t.Fatal(err)
			}
			if got, _ := os.ReadFile(config); string(got) != text {
				t.Fatalf("undo:\n%s\nwant:\n%s", got, text)
			}
			if _, undo, err = UntrustCodexProject(config, "/p"); err != nil {
				t.Fatal(err)
			}
			cur, _ := os.ReadFile(config)
			os.WriteFile(config, append(cur, "\n[tui]\ntheme = \"dark\"\n"...), 0o600)
			if err := undo(); err != nil {
				t.Fatal(err)
			}
			doc := codexDoc(t, config)
			if v, _ := codexValue(doc, "projects", "/p", "trust_level"); v != "trusted" {
				t.Errorf("trust not back: %v", doc)
			}
			if v, _ := codexValue(doc, "tui", "theme"); v != "dark" {
				t.Errorf("the concurrent edit was lost: %v", doc)
			}
			if strings.Contains(text, "other") {
				if v, _ := codexValue(doc, "projects", "/p", "other"); v != true {
					t.Errorf("other lost: %v", doc)
				}
			}
		})
	}
}
