package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/crew"
	"github.com/loaful/corex/internal/install"
	"github.com/loaful/corex/internal/store"
)

// briefed builds an Env whose single agent starts in block:a, in a tab
// labelled tab, with pane label label, and whose crews are built in plus a
// project layer.
func briefed(t *testing.T, tab, label string) (Env, *string) {
	t.Helper()
	term := &fakeTerm{state: "idle", label: label, cwd: "/work/app",
		windows: map[string]string{"block:a": "window:1"}, tabs: map[string]string{"window:1": tab}}
	e := realAmqEnv(t, term)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	var dir string
	project := fstest.MapFS{"pair/reviewer.md": {Data: []byte("Project pair reviewer prompt.")}, "roles/implementer.md": {Data: []byte("Project implementer prompt.")}}
	e.Crews = func(d string) crew.Library {
		dir = d
		return append(crew.Library{{Name: "project", FS: project, Dir: "/work/.agents/crews"}}, testCrews()...)
	}
	return e, &dir
}

// A start notice carries, after the identity, the conventions of the crew
// its Rex session works as and the built-in prompt of the role the pane
// label names; a project's prompt files beside the agent are not read.
func TestStartNoticeCarriesCrewAndRole(t *testing.T) {
	e, dir := briefed(t, "Window 82b616eb", "reviewer")
	if err := e.Store.PutSessionCrew("session:s", store.SessionCrew{Crew: "pair"}); err != nil {
		t.Fatal(err)
	}
	_, n := startPi(t, e, "block:a", "s1")
	id, conv, role := strings.Index(n, "you are pi-01"), strings.Index(n, `crew "pair"`), strings.Index(n, "Your role here is reviewer:\nYou are the reviewer.")
	if id < 0 || conv < id || role < conv || !strings.Contains(n, "implementer builds, the reviewer critiques") || strings.Contains(n, "Project pair reviewer prompt.") {
		t.Fatalf("start notice:\n%s", n)
	}
	if *dir != "/work/app" {
		t.Fatalf("crews were looked up from %q, want the agent's directory", *dir)
	}
}

// A session without a crew still gives a labelled agent its role prompt,
// whatever its tab is called.
func TestUnnamedTabGivesTheRoleOnly(t *testing.T) {
	e, _ := briefed(t, "Pair", "implementer")
	_, n := startPi(t, e, "block:a", "s1")
	if !strings.Contains(n, "Your role here is implementer:\nYou are the implementer.") || strings.Contains(n, "Team conventions") || strings.Contains(n, "Project implementer prompt.") {
		t.Fatalf("start notice:\n%s", n)
	}
}

// An agent without a role in a tab without a crew hears nothing extra
// (setup has recorded its hooks, so no hook warning either).
func TestNoCrewNoRoleNoBriefing(t *testing.T) {
	e, _ := briefed(t, "Window 82b616eb", "")
	if _, _, err := e.Paths.MigrateState(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := e.Paths.StampHooks(context.Background(), map[string]string{string(core.Pi): install.HookDigest(core.Pi)}); err != nil {
		t.Fatal(err)
	}
	_, n := startPi(t, e, "block:a", "s1")
	if strings.Contains(n, "\n\n") || strings.Contains(n, "role here") {
		t.Fatalf("start notice:\n%s", n)
	}
}

// A harness's quirks reach only that harness's agents, from the adapter:
// an agy agent's start notice carries agy's note after its role prompt,
// another harness's does not, and no role prompt names a harness.
func TestAHarnessNoteReachesOnlyItsHarness(t *testing.T) {
	e, _ := briefed(t, "Window 82b616eb", "implementer")
	n := notice(t, e, EventSessionStart, core.Agy, "block:a", "s1")
	note := core.HarnessNote(core.Agy)
	if note == "" || !strings.Contains(note, "brain/<id>/scratch/") || !strings.Contains(n, "You are the implementer.") || !strings.Contains(n, note) || strings.Index(n, note) < strings.Index(n, "You are the implementer.") {
		t.Fatalf("agy start notice:\n%s", n)
	}
	t.Cleanup(func() { _ = e.Depart(context.Background(), Location{Block: "block:a"}, HookInput{}) })
	e2, _ := briefed(t, "Window 82b616eb", "implementer")
	_, other := startPi(t, e2, "block:a", "s2")
	if strings.Contains(other, "brain/<id>") || !strings.Contains(other, "You are the implementer.") {
		t.Fatalf("pi start notice:\n%s", other)
	}
	for _, k := range []core.Kind{core.Claude, core.Codex, core.Pi} {
		if core.HarnessNote(k) != "" {
			t.Errorf("%s has a note", k)
		}
	}
}

// A session an older adapter left working as a retired crew, with an agent
// labelled a retired role, still adopts its agents: with no prompt for
// either, the start notice carries no briefing and nothing fails.
func TestARetiredCrewAndRoleBriefNothing(t *testing.T) {
	e, _ := briefed(t, "Window 82b616eb", "orchestrator")
	e.Crews = func(string) crew.Library { return crew.Load("") }
	if err := e.Store.PutSessionCrew("session:s", store.SessionCrew{Crew: "pair", ClaimedBy: "claude-07"}); err != nil {
		t.Fatal(err)
	}
	h, n := startPi(t, e, "block:a", "s1")
	if h == "" || strings.Contains(n, "Team conventions") || strings.Contains(n, "Your role here") {
		t.Fatalf("start notice of %s:\n%s", h, n)
	}
}

// On disk, a project's addition to a built-in role reaches the briefing
// apart from the built-in prompt, after it, with its file named; the
// built-in prompt stays whole.
func TestBriefingCarriesALocalAdditionApart(t *testing.T) {
	term := &fakeTerm{state: "idle", label: "reviewer", cwd: "/work/app",
		windows: map[string]string{"block:a": "window:1"}, tabs: map[string]string{"window:1": "Window 1"}}
	e := realAmqEnv(t, term)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	project := filepath.Join(t.TempDir(), "crews")
	file := filepath.Join(project, "roles", "reviewer.md")
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("PROJECT-REVIEWER-ADDITION"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.Crews = func(string) crew.Library {
		return append(crew.Library{{Name: "project", FS: os.DirFS(project), Dir: project}}, testCrews()...)
	}
	b := e.briefingIn(context.Background(), agent{Handle: "pi-01", Kind: core.Pi, BlockID: "block:a"}, "reviewer", "")
	if b.RolePrompt == "" || strings.Contains(b.RolePrompt, "PROJECT-REVIEWER-ADDITION") || b.RoleLocal != "PROJECT-REVIEWER-ADDITION" || b.RoleLocalPath != file {
		t.Fatalf("briefing %+v", b)
	}
	n := core.BriefNotice(b)
	if strings.Index(n, "PROJECT-REVIEWER-ADDITION") < strings.Index(n, b.RolePrompt) || !strings.Contains(n, "Local additions to your role prompt, from "+file) {
		t.Fatalf("notice:\n%s", n)
	}
}
