package trust

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/install"
)

func fakeCodex(t *testing.T, answers ...string) install.FakeCodex {
	t.Helper()
	f, err := install.NewFakeCodex(t.TempDir(), answers...)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// F8, OWL-29: a hook the user has not approved, from any source Codex loads
// (here a plugin's, which Codex re-asks about whenever the plugin's hooks
// file changes), stops every new Codex session on "Hooks need review". The
// preflight asks Codex about the session's directory and refuses Codex with
// unapproved_hooks before any pane, and before it grants folder trust
// under a root, so probing an unready Codex writes nothing; another harness
// is not affected, and hooks Codex reports approved let Codex through.
func TestTrustPreflightRefusesCodexWithUnapprovedHooks(t *testing.T) {
	g, home := world(t)
	ctx := context.Background()
	side := mkdir(t, home, "projects", "side")
	repoDir := mkdir(t, side, "app")
	gitInit(t, repoDir)
	if _, err := g.AddRoots(ctx, side); err != nil {
		t.Fatal(err)
	}
	plugin := "nowledge-mem@nowledge-community:hooks/hooks.json:stop:0:0"
	codex := fakeCodex(t, install.FakeCodexAnswer(repoDir,
		install.FakeHook{Key: home + "/.codex/hooks.json:pre_tool_use:0:0", Status: "trusted", Source: "user"},
		install.FakeHook{Key: plugin, Status: "modified", Source: "plugin", Plugin: "nowledge-mem@nowledge-community"},
	))
	g.Codex = codex.Probe()
	writeFile(t, g.Stores.Codex, "model = \"x\"\n")
	before, _ := os.ReadFile(g.Stores.Codex)

	err := g.Preflight(ctx, repoDir, core.Claude, core.Codex)
	var h HooksUnapproved
	if !errors.As(err, &h) || len(h.Hooks) != 1 || h.Hooks[0].Key != plugin || h.Hooks[0].Status != "modified" || h.Dir != repoDir {
		t.Fatalf("refusal %v %+v", err, h)
	}
	if codex.Cwd() != repoDir {
		t.Errorf("Codex was asked about %q, not the session's %q", codex.Cwd(), repoDir)
	}
	for _, want := range []string{"unapproved_hooks", "Hooks need review", "/hooks", plugin + " (modified)"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal lacks %q: %v", want, err)
		}
	}
	if !Refusal(err) {
		t.Error("unapproved_hooks is not reported as a refusal")
	}
	if after, _ := os.ReadFile(g.Stores.Codex); string(after) != string(before) {
		t.Errorf("the preflight changed Codex's config:\n%s", after)
	}
	if _, err := os.Stat(g.logPath()); !errors.Is(err, os.ErrNotExist) {
		t.Error("a refused Codex preflight granted folder trust first")
	}
	runs := codex.Runs()
	if err := g.Preflight(ctx, repoDir, core.Claude, core.Agy); err != nil || codex.Runs() != runs {
		t.Fatalf("a preflight without Codex asked Codex about hooks: %v", err)
	}

	// The user approves it in /hooks; Codex now reports it trusted.
	g.Codex = fakeCodex(t, install.FakeCodexAnswer(repoDir,
		install.FakeHook{Key: plugin, Status: "trusted", Source: "plugin", Plugin: "nowledge-mem@nowledge-community"},
	)).Probe()
	if err := g.Preflight(ctx, repoDir, core.Claude, core.Codex); err != nil {
		t.Fatalf("approved hooks: %v", err)
	}
}

// Codex loads a project's own .codex hooks only once it trusts the project,
// so a preflight that grants folder trust under a root asks Codex again,
// and refuses Codex when the newly trusted project brings a hook the user
// has not approved. The grant stands: the user declared the root.
func TestTrustPreflightAsksAboutProjectHooksAfterAGrant(t *testing.T) {
	g, home := world(t)
	ctx := context.Background()
	side := mkdir(t, home, "projects", "side")
	repoDir := mkdir(t, side, "app")
	gitInit(t, repoDir)
	if _, err := g.AddRoots(ctx, side); err != nil {
		t.Fatal(err)
	}
	project := repoDir + "/.codex/hooks.json:session_start:0:0"
	codex := fakeCodex(t,
		install.FakeCodexAnswer(repoDir),
		install.FakeCodexAnswer(repoDir, install.FakeHook{Key: project, Status: "untrusted", Source: "project", File: repoDir + "/.codex/hooks.json"}),
	)
	g.Codex = codex.Probe()

	err := g.Preflight(ctx, repoDir, core.Codex)
	var h HooksUnapproved
	if !errors.As(err, &h) || len(h.Hooks) != 1 || h.Hooks[0].Key != project || codex.Runs() != 2 {
		t.Fatalf("after the grant: %v %+v (%d runs)", err, h, codex.Runs())
	}
	if v := check(t, g, core.Codex, repoDir); !v.Trusted {
		t.Fatalf("the root's grant was undone: %+v", v)
	}
}

// A Codex that cannot say which hooks it would ask about fails the
// preflight to decide: it is neither "approved" nor a refusal the user
// clears with /hooks, and nothing starts.
func TestTrustPreflightFailsWhenCodexCannotBeAsked(t *testing.T) {
	g, home := world(t)
	repoDir := mkdir(t, home, "app")
	for name, probe := range map[string]install.CodexHookProbe{
		"not installed": {},
		"too old":       fakeCodex(t, `{"id":2,"error":{"code":-32601,"message":"method not found"}}`).Probe(),
	} {
		g.Codex = probe
		err := g.Preflight(context.Background(), repoDir, core.Codex)
		if err == nil || Refusal(err) || !strings.Contains(err.Error(), "codex hook approvals") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
