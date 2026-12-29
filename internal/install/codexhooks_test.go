package install

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
)

// codex0178PluginModified is what Codex 0.178.0's app-server answered to
// hooks/list on a host once the nowledge-mem plugin's hooks file
// changed: its 8 user hooks.json hooks and bark-notify's 3 still trusted,
// and all 9 of nowledge-mem's hooks modified, the "9 hooks are new or
// changed" its review screen showed while `install status` read only
// hooks.json and reported every hook approved (paths and plugin commands
// scrubbed).
func codex0178PluginModified(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "codex-0.178.0-hooks-list-plugin-modified.json"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}

func fakeCodex(t *testing.T, answer string) FakeCodex {
	t.Helper()
	f, err := NewFakeCodex(t.TempDir(), answer)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// The hooks that stop a session are the ones Codex lists as
// untrusted or modified, from every source it loads, plugins included. The
// probe asks Codex about the session's own directory.
func TestCodexHookProbeReportsWhatCodexWouldAskAbout(t *testing.T) {
	f := fakeCodex(t, codex0178PluginModified(t))
	// S1-1: asked about a relative directory, Codex is asked about its
	// absolute path (it reads a relative cwd against its own directory).
	dir := t.TempDir()
	t.Chdir(filepath.Dir(dir))
	got, err := f.Probe().NeedingReview(context.Background(), filepath.Base(dir))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 9 {
		t.Fatalf("%d hooks need review, want nowledge-mem's 9: %+v", len(got), got)
	}
	for _, h := range got {
		if h.Status != HookModified || h.Source != "plugin" || h.Plugin != "nowledge-mem@nowledge-community" || !strings.HasPrefix(h.Key, "nowledge-mem@nowledge-community:hooks/hooks.json:") {
			t.Errorf("%+v", h)
		}
	}
	real, _ := filepath.EvalSymlinks(dir)
	if f.Cwd() != real {
		t.Errorf("codex ran in %q, want %q", f.Cwd(), real)
	}
	var list struct {
		Method string `json:"method"`
		Params struct {
			Cwds []string `json:"cwds"`
		} `json:"params"`
	}
	reqs := strings.Split(strings.TrimSpace(f.Requests()), "\n")
	if len(reqs) != 3 || json.Unmarshal([]byte(reqs[2]), &list) != nil || list.Method != "hooks/list" || len(list.Params.Cwds) != 1 || list.Params.Cwds[0] != real {
		t.Fatalf("requests:\n%s", f.Requests())
	}
}

// S1-1 follow-up: Codex is asked about the directory the OS resolves, where
// a symlink is followed before the ".." after it, not the path cleaned as
// text (here <tmp>/repo, a different directory).
func TestCodexHookProbeAsksAboutThePhysicalDirectory(t *testing.T) {
	root, _ := filepath.EvalSymlinks(t.TempDir())
	for _, d := range []string{"repo", "nested/leaf", "nested/repo"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(root, "nested", "leaf"), filepath.Join(root, "linked")); err != nil {
		t.Fatal(err)
	}
	f := fakeCodex(t, FakeCodexAnswer())
	if _, err := f.Probe().NeedingReview(context.Background(), root+"/linked/../repo"); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(root, "nested", "repo")
	if f.Cwd() != want || !strings.Contains(f.Requests(), `"cwds":["`+want+`"]`) {
		t.Fatalf("codex ran in %q and was asked:\n%s\nwant %s", f.Cwd(), f.Requests(), want)
	}
}

// Codex counts an untrusted or modified hook whether or not it is enabled
// (its review screen counted a disabled untrusted hook on 0.178.0); trusted
// and managed hooks ask nothing.
func TestCodexHookProbeCountsOnlyUntrustedAndModified(t *testing.T) {
	f := fakeCodex(t, FakeCodexAnswer(FakeHook{Key: "/h/.codex/hooks.json:stop:0:0", Status: "trusted", Source: "user"},
		FakeHook{Key: "/w/.codex/hooks.json:session_start:0:0", Status: "untrusted", Source: "project", File: "/w/.codex/hooks.json"},
		FakeHook{Key: "managed:pre_tool_use:0:0", Status: "managed", Source: "mdm"},
		FakeHook{Key: "/h/.codex/config.toml:stop:0:0", Status: "modified", Source: "user"},
	))
	got, err := f.Probe().NeedingReview(context.Background(), t.TempDir())
	want := []CodexHookReview{
		{Key: "/w/.codex/hooks.json:session_start:0:0", Status: HookUntrusted, Source: "project", File: "/w/.codex/hooks.json"},
		{Key: "/h/.codex/config.toml:stop:0:0", Status: HookModified, Source: "user"},
	}
	if err != nil || len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("%+v %v", got, err)
	}
	f = fakeCodex(t, FakeCodexAnswer(FakeHook{Key: "/h/.codex/hooks.json:stop:0:0", Status: "trusted", Source: "user"}))
	if got, err := f.Probe().NeedingReview(context.Background(), t.TempDir()); err != nil || len(got) != 0 {
		t.Fatalf("all trusted: %+v %v", got, err)
	}
}

// Which hooks Codex would ask about is unknown, never "none", when Codex is
// missing, too old to list hooks, failed to read a hook source, exits, or
// hangs.
func TestCodexHookProbeFailsWhenCodexCannotTell(t *testing.T) {
	ctx := context.Background()
	if _, err := (CodexHookProbe{}).NeedingReview(ctx, t.TempDir()); !errors.Is(err, ErrNoCodex) {
		t.Fatalf("no codex: %v", err)
	}
	for name, c := range map[string]struct{ answer, want string }{
		"old codex":  {`{"id":2,"error":{"code":-32601,"message":"method not found: hooks/list"}}`, "method not found"},
		"bad source": {`{"id":2,"result":{"data":[{"cwd":"@CWD@","hooks":[],"warnings":[],"errors":[{"path":"/h/.codex/hooks.json","message":"expected value at line 1"}]}]}}`, "/h/.codex/hooks.json: expected value"},
		"no answer":  {``, "ended before answering"},
		"no data":    {`{"id":2,"result":{}}`, "unexpected answer"},
		// S1-4: an answer that does not say, hook by hook, whether the
		// asked directory's hooks are approved.
		"no entry":       {`{"id":2,"result":{"data":[]}}`, "0 entries"},
		"other dir":      {`{"id":2,"result":{"data":[{"cwd":"/elsewhere","hooks":[],"warnings":[],"errors":[]}]}}`, `the answer is for "/elsewhere"`},
		"no hooks":       {`{"id":2,"result":{"data":[{"cwd":"@CWD@","warnings":[],"errors":[]}]}}`, "no hooks field"},
		"unknown status": {`{"id":2,"result":{"data":[{"cwd":"@CWD@","hooks":[{"key":"k","trustStatus":"pending"}],"warnings":[],"errors":[]}]}}`, `trust status "pending"`},
		"no status":      {`{"id":2,"result":{"data":[{"cwd":"@CWD@","hooks":[{"key":"k"}],"warnings":[],"errors":[]}]}}`, `trust status ""`},
	} {
		f := fakeCodex(t, c.answer)
		got, err := f.Probe().NeedingReview(ctx, t.TempDir())
		if err == nil || !strings.Contains(err.Error(), c.want) || got != nil {
			t.Errorf("%s: %+v %v", name, got, err)
		}
	}

	hang := filepath.Join(t.TempDir(), "codex")
	if err := os.WriteFile(hang, []byte("#!/bin/sh\nexec sleep 30\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err := (CodexHookProbe{Bin: hang, Timeout: 200 * time.Millisecond}).NeedingReview(ctx, t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "no answer within") || time.Since(start) > 5*time.Second {
		t.Fatalf("a hung codex: %v after %s", err, time.Since(start))
	}

	exit := filepath.Join(t.TempDir(), "codex")
	if err := os.WriteFile(exit, []byte("#!/bin/sh\necho 'Error: unknown subcommand app-server' >&2\nexit 2\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := (CodexHookProbe{Bin: exit}).NeedingReview(ctx, t.TempDir()); err == nil || !strings.Contains(err.Error(), "unknown subcommand app-server") {
		t.Fatalf("an exiting codex: %v", err)
	}
}

// With COREX_REAL=1, the installed Codex itself judges what setup wrote,
// in a temp HOME and CODEX_HOME: every corex hook is new to it, so each is
// listed untrusted under the user's hooks.json, and a hook in a trusted
// project's .codex is listed too. (Codex starts its app-server there, which
// keeps its own state; plugins and remote plugins are off, so it fetches no catalog.)
func TestRealCodexListsTheHooksSetupInstalls(t *testing.T) {
	if os.Getenv("COREX_REAL") != "1" {
		t.Skip("set COREX_REAL=1 to ask the installed codex")
	}
	probe := InstalledCodex()
	if probe.Bin == "" {
		t.Skip("no codex on PATH")
	}
	// A home of its own: setup's shared fixture hooks.json carries fields
	// Codex refuses, and Codex then loads none of that file's hooks.
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("CODEX_HOME", filepath.Join(dir, ".codex"))
	if err := os.MkdirAll(filepath.Join(dir, ".codex"), 0o700); err != nil {
		t.Fatal(err)
	}
	// The app-server reads this temp CODEX_HOME's config: plugins and the
	// remote plugin catalog stay off, so it never fetches a marketplace.
	if err := os.WriteFile(filepath.Join(dir, ".codex", "config.toml"), []byte("[features]\nplugins = false\nremote_plugin = false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	agents, err := Agents([]core.Kind{core.Codex})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Setup(agents, Options{SelfBin: "/new/corex"}); err != nil {
		t.Fatal(err)
	}
	cfg, err := readCodexConfig(filepath.Join(dir, ".codex", "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"plugins", "remote_plugin"} {
		if v, ok := codexValue(cfg.doc, "features", k); !ok || v != false {
			t.Fatalf("features.%s = %v, want false:\n%s", k, v, cfg.text)
		}
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	project := filepath.Join(real, "work", "app")
	if err := os.MkdirAll(filepath.Join(project, ".codex"), 0o700); err != nil {
		t.Fatal(err)
	}
	// Its own git root, so a checkout around TMPDIR is not the project.
	if out, err := exec.Command("git", "init", "-q", project).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	if err := os.WriteFile(filepath.Join(project, ".codex", "hooks.json"), []byte(`{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"true"}]}]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := TrustCodexProject(filepath.Join(dir, ".codex", "config.toml"), project); err != nil {
		t.Fatal(err)
	}
	got, err := probe.NeedingReview(context.Background(), project)
	if err != nil {
		t.Fatal(err)
	}
	var user, proj int
	for _, h := range got {
		switch {
		case h.Status == HookUntrusted && h.Source == "user" && strings.HasPrefix(h.Key, filepath.Join(real, ".codex", "hooks.json")+":"):
			user++
		case h.Status == HookUntrusted && h.Source == "project" && h.Key == filepath.Join(project, ".codex", "hooks.json")+":stop:0:0":
			proj++
		default:
			t.Errorf("unexpected %+v", h)
		}
	}
	if user == 0 || proj != 1 {
		t.Fatalf("%d user and %d project hooks untrusted: %+v", user, proj, got)
	}
}
