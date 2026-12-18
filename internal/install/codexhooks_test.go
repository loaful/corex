package install

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// codex0178PluginModified is what Codex 0.178.0's app-server answered to
// hooks/list on the host of OWL-29 once the nowledge-mem plugin's hooks file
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

// OWL-29: the hooks that stop a session are the ones Codex lists as
// untrusted or modified, from every source it loads, plugins included. The
// probe asks Codex about the session's own directory.
func TestCodexHookProbeReportsWhatCodexWouldAskAbout(t *testing.T) {
	f := fakeCodex(t, codex0178PluginModified(t))
	dir := t.TempDir()
	got, err := f.Probe().NeedingReview(context.Background(), dir)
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
	if real, _ := filepath.EvalSymlinks(dir); f.Cwd() != real {
		t.Errorf("codex ran in %q, want %q", f.Cwd(), real)
	}
	var list struct {
		Method string `json:"method"`
		Params struct {
			Cwds []string `json:"cwds"`
		} `json:"params"`
	}
	reqs := strings.Split(strings.TrimSpace(f.Requests()), "\n")
	if len(reqs) != 3 || json.Unmarshal([]byte(reqs[2]), &list) != nil || list.Method != "hooks/list" || len(list.Params.Cwds) != 1 || list.Params.Cwds[0] != dir {
		t.Fatalf("requests:\n%s", f.Requests())
	}
}

// Codex counts an untrusted or modified hook whether or not it is enabled
// (its review screen counted a disabled untrusted hook on 0.178.0); trusted
// and managed hooks ask nothing.
func TestCodexHookProbeCountsOnlyUntrustedAndModified(t *testing.T) {
	f := fakeCodex(t, FakeCodexAnswer("/w",
		FakeHook{Key: "/h/.codex/hooks.json:stop:0:0", Status: "trusted", Source: "user"},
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
	f = fakeCodex(t, FakeCodexAnswer("/w", FakeHook{Key: "/h/.codex/hooks.json:stop:0:0", Status: "trusted", Source: "user"}))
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
		"bad source": {`{"id":2,"result":{"data":[{"cwd":"/w","hooks":[],"warnings":[],"errors":[{"path":"/h/.codex/hooks.json","message":"expected value at line 1"}]}]}}`, "/h/.codex/hooks.json: expected value"},
		"no answer":  {``, "ended before answering"},
		"no data":    {`{"id":2,"result":{}}`, "unexpected answer"},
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
