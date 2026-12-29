package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/amq"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/crew"
	"github.com/loaful/corex/internal/rex"
)

// epicWorld is a personal agent (claude-01, in session:me) and a goal
// contract on disk. The fake terminal creates sessions; a test adopts their
// panes by writing the records their first hook would.
func openEpicWorld(t *testing.T) (Env, *fakeTerm, Location, string) {
	t.Helper()
	term := &fakeTerm{state: "idle", windows: map[string]string{"block:me": "window:me"}, tabs: map[string]string{"window:me": "me"}}
	e := fixture(t, term)
	// Opening an Epic makes its agents' mailboxes before Rex starts them.
	e.AMQ = &amq.Fake{}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	e.TranscriptHome = t.TempDir()
	trustTemp(t, e)
	// Routing comes from the user's config too: never the host's.
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := unplant(e.Store, "codex"); err != nil {
		t.Fatal(err)
	}
	put(t, e, seed{Handle: "claude-01", Kind: core.Claude, Role: core.PersonalRole, BlockID: "block:me", SessionID: "session:me", WindowID: "window:me", AgentPID: agentProcess(t), AdoptedAt: time.Now()})
	goal := filepath.Join(t.TempDir(), "20261112-epic.md")
	if err := os.WriteFile(goal, []byte("GOAL: x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// An Epic's lead may start on agy in the goal's directory, and
	// Antigravity keys its trust by the physical path (/private/var, not
	// /var, on macOS).
	trustAgy(t, e, physical(t, filepath.Dir(goal)))
	return e, term, Location{Block: "block:me"}, goal
}

// adoptPane writes the live record a pane's first hook would.
func adoptPane(t *testing.T, e Env, block string, h core.Handle, role string) {
	t.Helper()
	put(t, e, seed{Handle: h, Kind: core.Claude, Role: role, BlockID: block, SessionID: "session:epic-1", AdoptedAt: time.Now()})
}

// leadWatched is a Terminal that says when the startup wait first looks at
// block.
type leadWatched struct {
	Terminal
	block string
	look  func()
}

func (l leadWatched) ProgramStatus(ctx context.Context, block string) (rex.Status, bool, error) {
	if block == l.block {
		l.look()
	}
	return l.Terminal.ProgramStatus(ctx, block)
}

// openUnadopted opens r, whose lead in block is never adopted. The caller's
// time runs out as the open first looks at the lead: while it waits for the
// adoption, however long the steps before took on this machine.
func openUnadopted(t *testing.T, e Env, op Operator, block string, r EpicRequest) (EpicResult, error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	looked := false
	e.Rex = leadWatched{Terminal: e.Rex, block: block, look: func() { looked = true; cancel() }}
	res, err := e.OpenEpicFor(ctx, op, r)
	if !looked {
		t.Fatalf("the open never waited for its lead in %s: %+v %v", block, res, err)
	}
	return res, err
}

// mustResolveOperator resolves an operator in tests where resolution is expected to succeed.
func mustResolveOperator(t *testing.T, e Env, getenv func(string) string) Operator {
	t.Helper()
	op, err := asPane(e, getenv("REX_BLOCK")).ResolveOperator(getenv)
	if err != nil {
		t.Fatal(err)
	}
	return op
}

// One command opens the Epic: a session named for it holding its lead (with
// the goal contract as its brief) and nothing else, links it to the caller,
// and reports the lead adopted.
func TestOpenEpicStartsItsLeadAndLinks(t *testing.T) {
	e, term, loc, goal := openEpicWorld(t)
	dir := filepath.Dir(goal)
	adoptPane(t, e, "block:epic-1-1", "claude-03", implementerRole)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	op := mustResolveOperator(t, e, locEnv(loc))
	res, err := e.OpenEpicFor(ctx, op, EpicRequest{Name: "login revamp", Dir: dir, Goal: goal})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Ready() || res.SessionID != "session:epic-1" || res.Lead.Handle != "claude-03" {
		t.Fatalf("result %+v", res)
	}
	if len(term.sessions_) != 1 {
		t.Fatalf("sessions created: %+v", term.sessions_)
	}
	s := term.sessions_[0]
	if s.label != "login revamp" || len(s.panes) != 1 {
		t.Fatalf("session %+v", s)
	}
	orch := s.panes[0]
	if orch.Tab != "" || orch.Label != "implementer | login revamp" || orch.Dir != dir || program(orch.Command)[0] != "claude" || !strings.Contains(orch.Command[len(orch.Command)-1], goal) {
		t.Errorf("lead pane %+v", orch)
	}
	// The brief is make-goal's file-delivery prompt whole: run-goal stops at
	// either exit, so a run whose Slices are all blocked hands back instead
	// of asking for more work (codex-01's s5 review). Past it the brief says
	// only what the adapter knows; run-goal owns the Slice count, their
	// order, and the review rulings, so the brief restates none of them.
	brief := orch.Command[len(orch.Command)-1]
	if want := "Load skill run-goal. Execute the goal contract at " + goal + "; it is the grant. " +
		"Done when every DONE WHEN line holds on fresh evidence, or when every Slice left is blocked " +
		"(a thrash fuse, a Boundaries item, or a Slice it builds on) and the hand-back lists each under Blocked on me. "; !strings.HasPrefix(brief, want) {
		t.Errorf("lead brief does not open with %q:\n%s", want, brief)
	}
	for _, want := range []string{
		"`corex agent summon reviewer --subject \"<Slice>\" --body @<file> --progress S1=review`",
		"`corex agent retire <handle>`",
		"`corex epic handback @<file>`",
		"`corex epic progress \"S1=implementing:<title>\"", "run no `epic progress` beside it",
	} {
		if !strings.Contains(brief, want) {
			t.Errorf("lead brief lacks %q:\n%s", want, brief)
		}
	}
	for _, restated := range []string{"at most 3", "one after another", "lead this epic alone", "rule on each finding", "follow-up", "another model family"} {
		if strings.Contains(strings.ToLower(brief), restated) {
			t.Errorf("lead brief restates run-goal's run rules (%q):\n%s", restated, brief)
		}
	}
	generated := strings.NewReplacer(goal, "<goal>", physical(t, dir), "<dir>", dir, "<dir>").Replace(brief)
	if strings.Contains(strings.ToLower(generated), "must-fix") {
		t.Errorf("lead brief still contains must-fix phrasing:\n%s", brief)
	}
	// The lead's tab keeps Rex's placeholder name and so follows its agent.
	if tab, ok, err := e.Store.Tab("window:epic-1-1"); err != nil || ok && tab.Mode != core.WindowAuto {
		t.Errorf("lead tab recorded as %+v %v %v, want a follower or unrecorded", tab, ok, err)
	}
	links, err := e.Store.Links()
	if err != nil || len(links) != 1 || links[0].Personal.SessionID != "session:me" || links[0].Epic.SessionID != "session:epic-1" {
		t.Errorf("links %+v %v", links, err)
	}
}

// Starting agents needs a grant, as summon does: a goal contract that is a
// regular file, or the user's own words. Nothing is created without one, nor
// for a caller that is not a personal agent.
func TestOpenEpicRefusesWithoutAGrantOrAPersonalCaller(t *testing.T) {
	e, term, loc, goal := openEpicWorld(t)
	dir := filepath.Dir(goal)
	ctx := context.Background()
	op := mustResolveOperator(t, e, locEnv(loc))
	for name, r := range map[string]EpicRequest{
		"no grant":         {Name: "x", Dir: dir},
		"missing contract": {Name: "x", Dir: dir, Goal: filepath.Join(filepath.Dir(goal), "nope.md")},
		"a directory":      {Name: "x", Dir: dir, Goal: filepath.Dir(goal)},
		"no name":          {Dir: dir, Asked: "start it"},
	} {
		if _, err := e.OpenEpicFor(ctx, op, r); err == nil {
			t.Errorf("%s: no refusal", name)
		}
	}
	put(t, e, seed{Handle: "claude-07", Kind: core.Claude, Role: "implementer", BlockID: "block:worker", SessionID: "session:me", AdoptedAt: time.Now()})
	if workerOp, err := asPane(e, "block:worker").ResolveOperator(paneEnv("block:worker")); err == nil {
		if _, err := e.OpenEpicFor(ctx, workerOp, EpicRequest{Name: "x", Dir: dir, Asked: "start it"}); !errors.Is(err, ErrRefused) {
			t.Errorf("a worker opened an Epic: %v", err)
		}
	} else if !errors.Is(err, ErrRefused) {
		t.Errorf("a worker opened an Epic: %v", err)
	}
	if len(term.sessions_) != 0 {
		t.Errorf("a refused Epic created sessions: %+v", term.sessions_)
	}
}

// A failure part way returns what was started, and nothing is torn down:
// here the lead never adopts, so the result says so and is not ready, while
// its pane and the link stand.
func TestOpenEpicReportsAMidwayFailureWithoutTearingDown(t *testing.T) {
	e, term, loc, goal := openEpicWorld(t)
	dir := filepath.Dir(goal)
	op := mustResolveOperator(t, e, locEnv(loc))
	res, err := openUnadopted(t, e, op, "block:epic-1-1", EpicRequest{Name: "x", Dir: dir, Asked: "build the login page", Harness: "codex"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Ready() || res.Lead.Status != core.StartupTimeout || !res.Linked || res.Lead.Block != "block:epic-1-1" {
		t.Fatalf("result %+v", res)
	}
	// The user's words whole, then where the lead starts: no worktree
	// outside git.
	if lead := term.sessions_[0].panes[0]; program(lead.Command)[0] != "codex" || lead.Command[len(lead.Command)-1] != "build the login page You start in "+dir+": no worktree was allocated for this Epic (not a git repository)." {
		t.Errorf("the lead's brief is the user's words, then where it starts: %+v", lead.Command)
	}
	if len(term.closed) != 0 {
		t.Errorf("closed %v", term.closed)
	}
	// Creating the session failing leaves nothing behind and is an error.
	term.newSessionErr = errors.New("conflict: too many sessions")
	if _, err := e.OpenEpicFor(context.Background(), op, EpicRequest{Name: "y", Dir: dir, Asked: "go"}); err == nil || slices.ContainsFunc(term.sessions_, func(s fakeSession) bool { return s.label == "y" }) {
		t.Errorf("session failure: %v, sessions %+v", err, term.sessions_)
	}
}

// fakeSession is one NewSession call.
type fakeSession struct {
	label string
	panes []rex.Pane
}

// The Epic's Rex session carries its whole name; only pane labels shorten
// it, to their task width.
func TestOpenEpicKeepsTheWholeNameForTheSession(t *testing.T) {
	e, term, loc, goal := openEpicWorld(t)
	name := "login revamp with SSO, passkeys and account recovery"
	op := mustResolveOperator(t, e, locEnv(loc))
	if _, err := openUnadopted(t, e, op, "block:epic-1-1", EpicRequest{Name: name, Dir: filepath.Dir(goal), Goal: goal}); err != nil {
		t.Fatal(err)
	}
	s := term.sessions_[0]
	if s.label != name {
		t.Errorf("session label %q, want %q", s.label, name)
	}
	if l := s.panes[0].Label; l != "implementer | "+core.Task(name) || l == "implementer | "+name {
		t.Errorf("orchestrator pane label %q", l)
	}
}

// epic --crew records the crew for the Epic's session before its agents are
// adopted, so each is briefed with it; a crew that does not exist creates
// nothing.
func TestOpenEpicRecordsItsCrew(t *testing.T) {
	e, term, loc, goal := openEpicWorld(t)
	e.Crews = func(string) crew.Library { return crew.Load("") }
	dir := filepath.Dir(goal)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	op := mustResolveOperator(t, e, locEnv(loc))
	if _, err := e.OpenEpicFor(ctx, op, EpicRequest{Name: "x", Dir: dir, Goal: goal, Crew: "nosuch"}); !errors.Is(err, ErrUsage) {
		t.Fatalf("an unknown crew: %v, want ErrUsage", err)
	}
	if len(term.sessions_) != 0 {
		t.Fatalf("an unknown crew created sessions: %+v", term.sessions_)
	}
	adoptPane(t, e, "block:epic-1-1", "claude-03", architectRole)
	if _, err := e.OpenEpicFor(ctx, op, EpicRequest{Name: "x", Dir: dir, Goal: goal, Crew: "Design"}); err != nil {
		t.Fatal(err)
	}
	c, ok, err := e.Store.SessionCrew("session:epic-1")
	if err != nil || !ok || c.Crew != designCrew || c.ClaimedBy != "claude-01" {
		t.Fatalf("session crew %+v %v %v, want design claimed by claude-01", c, ok, err)
	}
}

// An Epic's agent whose first hook runs while the Epic is being opened is
// briefed with the Epic's crew: the crew is recorded before any of its
// agents can be adopted.
func TestOpenEpicBriefsAnAgentAdoptedAtOnceWithItsCrew(t *testing.T) {
	term := &fakeTerm{state: "idle", windows: map[string]string{"block:me": "window:me"}, tabs: map[string]string{"window:me": "me"}}
	e := realAmqEnv(t, term)
	e.TranscriptHome = t.TempDir()
	trustTemp(t, e)
	e.Crews = func(string) crew.Library { return crew.Load("") }
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	put(t, e, seed{Handle: "claude-01", Kind: core.Claude, Role: core.PersonalRole, BlockID: "block:me", SessionID: "session:me", WindowID: "window:me", AgentPID: agentProcess(t), AdoptedAt: time.Now()})
	type adopted struct {
		notice string
		err    error
	}
	done := make(chan adopted, 1)
	term.sessionStarted = func(_ string, blocks []string) {
		go func() {
			r, err := e.Hook(context.Background(), EventSessionStart, core.Pi, Location{Block: blocks[0]}, HookInput{SessionID: "lead-1", AgentPID: os.Getpid()})
			done <- adopted{r.Notice, err}
		}()
		// Give the hook every chance to win the race it would win unguarded.
		select {
		case a := <-done:
			done <- a
		case <-time.After(500 * time.Millisecond):
		}
	}
	dir := t.TempDir()
	trustAgy(t, e, physical(t, dir))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	op := mustResolveOperator(t, e, paneEnv("block:me"))
	if _, err := e.OpenEpicFor(ctx, op, EpicRequest{Name: "x", Dir: dir, Asked: "open it", Crew: designCrew}); err != nil {
		t.Fatal(err)
	}
	a := <-done
	if a.err != nil || !strings.Contains(a.notice, `crew "design"`) {
		t.Fatalf("the lead adopted while the Epic opened was briefed without its crew (%v):\n%s", a.err, a.notice)
	}
}
