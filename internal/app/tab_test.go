package app

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/crew"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
)

const placeholder = "Window 4c6fe88d"

// tabWorld has the given blocks in window:1, a tab labelled tab, and
// another tab, window:2, holding block:z; nobody is adopted yet.
func tabWorld(t *testing.T, tab string, blocks ...string) (Env, *fakeTerm) {
	t.Helper()
	windows := map[string]string{"block:z": "window:2"}
	for _, b := range blocks {
		windows[b] = "window:1"
	}
	term := &fakeTerm{state: "idle", windows: windows, tabs: map[string]string{"window:1": tab, "window:2": "elsewhere"}}
	e := realAmqEnv(t, term)
	e.Crews = func(string) crew.Library { return crew.Load("") }
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	return e, term
}

func ledgerOf(t *testing.T, e Env, window string) store.Tab {
	t.Helper()
	tab, ok, err := e.Store.Tab(window)
	if err != nil || !ok {
		t.Fatalf("no ledger entry for %s: ok=%v err=%v", window, ok, err)
	}
	return tab
}

func tabOf(term *fakeTerm, window string) string {
	term.mu.Lock()
	defer term.mu.Unlock()
	return term.tabs[window]
}

// A tab Rex left as "Window <8-hex>" with one agent in it follows that
// agent's pane label through adoption, a task, and a role, and the ledger
// records each label it gave.
func TestFollowerTabFollowsAdoptSetTaskAndTakeRole(t *testing.T) {
	e, term := tabWorld(t, placeholder, "block:a")
	ctx := context.Background()
	h, _ := startPi(t, e, "block:a", "s1")
	steps := []struct {
		name string
		do   func() error
		want string
	}{
		{"adoption", func() error { return nil }, string(h)},
		{"a task", func() error { _, err := e.SetTask(ctx, Location{Block: "block:a"}, "fix login"); return err }, string(h) + " | fix login"},
		{"a role", func() error {
			_, err := e.Join(ctx, Location{Block: "block:a"}, "", "reviewer")
			return err
		}, "reviewer(" + string(h) + ") | fix login"},
	}
	for _, s := range steps {
		if err := s.do(); err != nil {
			t.Fatalf("%s: %v", s.name, err)
		}
		if got := tabOf(term, "window:1"); got != s.want {
			t.Errorf("after %s the tab shows %q, want %q", s.name, got, s.want)
		}
		if l := ledgerOf(t, e, "window:1"); l.Mode != core.WindowAuto || l.LastLabel != s.want || l.SessionID != "session:s" {
			t.Errorf("after %s the ledger holds %+v", s.name, l)
		}
	}
	if got := tabOf(term, "window:2"); got != "elsewhere" {
		t.Errorf("another tab was renamed to %q", got)
	}
}

// A peer summoned into a new tab (summon.go: the caller's pane is too small)
// gets a follower tab labelled for its launch, which its adoption brings to
// its pane label.
func TestFollowerTabOfASummonedPeerTakesItsPaneLabel(t *testing.T) {
	e, term, loc := summonWorld(t)
	term.rows[block] = 9
	res := summon(t, e, loc, "reviewer", func(r *SummonRequest) { r.Asked = "go" })
	if res.Action != "start" || len(term.newTabs) != 1 {
		t.Fatalf("%+v tabs %v", res, term.newTabs)
	}
	window := term.newTabs[0]
	if l := ledgerOf(t, e, window); l.Mode != core.WindowAuto || l.LastLabel != res.Label || l.SessionID != "session:s" {
		t.Fatalf("seeded %+v, want auto with the launch label %q", l, res.Label)
	}
	h, _ := startAs(t, e, term, res.Block, "s2", res.Label)
	rec := recordOf(t, e, h)
	want := core.PaneLabel(rec.Handle, rec.Role, rec.Task)
	if want == res.Label || !strings.HasPrefix(want, "reviewer(") {
		t.Fatalf("pane label %q (launch label %q)", want, res.Label)
	}
	if got := tabOf(term, window); got != want {
		t.Errorf("the tab shows %q, want the pane label %q", got, want)
	}
	if l := ledgerOf(t, e, window); l.Mode != core.WindowAuto || l.LastLabel != want {
		t.Errorf("ledger %+v", l)
	}
	if got := tabOf(term, "window:1"); got != "Work" {
		t.Errorf("the caller's named tab became %q", got)
	}
}

// A follower tab someone renamed keeps that name: the ledger turns it
// manual, and neither a task nor a new adoption renames it again.
func TestFollowerTabRenamedByTheUserBecomesManual(t *testing.T) {
	e, term := tabWorld(t, placeholder, "block:a")
	ctx := context.Background()
	startPi(t, e, "block:a", "s1")
	term.mu.Lock()
	term.tabs["window:1"] = "login bug"
	renames := len(term.renamedTabs)
	term.mu.Unlock()
	if _, err := e.SetTask(ctx, Location{Block: "block:a"}, "fix login"); err != nil {
		t.Fatal(err)
	}
	notice(t, e, EventSessionStart, core.Pi, "block:a", "s1")
	if got := tabOf(term, "window:1"); got != "login bug" || len(term.renamedTabs) != renames {
		t.Errorf("the renamed tab shows %q after %v", got, term.renamedTabs)
	}
	if l := ledgerOf(t, e, "window:1"); l.Mode != core.WindowManual {
		t.Errorf("ledger %+v, want manual", l)
	}
}

// A tab follows its one agent while the pane beside it holds none yet; once
// a second agent is in it, the tab keeps its label whatever each of them
// does, and when one leaves and closes its pane, park brings the tab to the
// agent left.
func TestFollowerTabOfSeveralBlocksIsNotOverwrittenUntilParkLeavesOne(t *testing.T) {
	e, term := tabWorld(t, placeholder, "block:a", "block:b")
	ctx := context.Background()
	a, _ := startPi(t, e, "block:a", "s1")
	if got := tabOf(term, "window:1"); got != string(a) {
		t.Fatalf("the tab of one agent and an empty pane shows %q, want %q", got, a)
	}
	startPi(t, e, "block:b", "s2")
	renamed := len(term.renamedTabs)
	if _, err := e.SetTask(ctx, Location{Block: "block:a"}, "fix login"); err != nil {
		t.Fatal(err)
	}
	if got := tabOf(term, "window:1"); got != string(a) || len(term.renamedTabs) != renamed {
		t.Fatalf("a shared tab was renamed: %q %v", got, term.renamedTabs)
	}
	if err := term.CloseBlock(ctx, "block:b"); err != nil {
		t.Fatal(err)
	}
	if err := e.Depart(ctx, Location{Block: "block:b"}, HookInput{}); err != nil {
		t.Fatal(err)
	}
	if got, want := tabOf(term, "window:1"), string(a)+" | fix login"; got != want {
		t.Errorf("after park the tab shows %q, want %q", got, want)
	}
}

// A follower tab that showed its first agent's pane label drops to that
// agent's task when a second agent joins it, so the tab names the team's
// work rather than one member (est9, 2026-11-12: who's TAB column read
// "orchestrator(claude-03) | crew audit goal" for all four agents).
func TestFollowerTabDropsToTheTaskWhenASecondAgentJoins(t *testing.T) {
	e, term := tabWorld(t, placeholder, "block:a")
	ctx := context.Background()
	a, _ := startPi(t, e, "block:a", "s1")
	if _, err := e.SetTask(ctx, Location{Block: "block:a"}, "crew audit goal"); err != nil {
		t.Fatal(err)
	}
	if got, want := tabOf(term, "window:1"), string(a)+" | crew audit goal"; got != want {
		t.Fatalf("alone, the tab shows %q, want %q", got, want)
	}
	// A pane with no agent (a preview, a shell) is not a second agent.
	term.mu.Lock()
	term.windows["block:preview"] = "window:1"
	term.mu.Unlock()
	s, err := e.FindSession(ctx, "block:a")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.CollectSession(ctx, s); err != nil {
		t.Fatal(err)
	}
	if got, want := tabOf(term, "window:1"), string(a)+" | crew audit goal"; got != want {
		t.Fatalf("beside a preview pane, the tab shows %q, want %q", got, want)
	}
	term.mu.Lock()
	term.windows["block:b"] = "window:1"
	term.mu.Unlock()
	startPi(t, e, "block:b", "s2")
	if got := tabOf(term, "window:1"); got != "crew audit goal" {
		t.Errorf("with two agents the tab shows %q, want the task alone", got)
	}
	if l := ledgerOf(t, e, "window:1"); l.Mode != core.WindowAuto || l.LastLabel != "crew audit goal" {
		t.Errorf("ledger %+v, want auto with the task", l)
	}
}

// A departed agent's own tab keeps the label it had: its pane label is
// unchanged, and nobody else is in the tab to follow.
func TestFollowerTabParkOfItsOnlyAgentKeepsTheLabel(t *testing.T) {
	e, term := tabWorld(t, placeholder, "block:a")
	h, _ := startPi(t, e, "block:a", "s1")
	if err := e.Depart(context.Background(), Location{Block: "block:a"}, HookInput{}); err != nil {
		t.Fatal(err)
	}
	if got := tabOf(term, "window:1"); got != string(h) {
		t.Errorf("tab %q", got)
	}
}

// Reconciling a session brings a follower tab adoption did not reach (an
// agent adopted before the ledger, or a tab Rex reset) to its agent, and
// leaves named tabs alone, one that reads as a crew's included.
func TestFollowerTabCollectSessionSyncsAPlaceholderTab(t *testing.T) {
	e, term := tabWorld(t, "Pair", "block:a")
	ctx := context.Background()
	term.windows["block:c"] = "window:3"
	term.tabs["window:3"] = "Work"
	startPi(t, e, "block:a", "s1")
	z, _ := startPi(t, e, "block:z", "z1")
	startPi(t, e, "block:c", "c1")
	if err := os.RemoveAll(filepath.Join(e.Paths.Home, "tabs")); err != nil {
		t.Fatal(err)
	}
	term.mu.Lock()
	term.tabs["window:2"] = "Window 0123abcd"
	term.renamedTabs = nil
	term.mu.Unlock()
	s, err := e.FindSession(ctx, "block:a")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.CollectSession(ctx, s); err != nil {
		t.Fatal(err)
	}
	if got := tabOf(term, "window:2"); got != string(z) {
		t.Errorf("the placeholder tab shows %q, want %q", got, z)
	}
	if !slices.Equal(term.renamedTabs, []string{"window:2=" + string(z)}) {
		t.Errorf("tabs renamed: %v", term.renamedTabs)
	}
}

// Park follows the tab on the departed record's own server: collection may
// run from another.
func TestFollowerTabParkUsesTheRecordsServer(t *testing.T) {
	e, term := tabWorld(t, placeholder, "block:a", "block:b")
	ctx := context.Background()
	a, _ := startPi(t, e, "block:a", "s1")
	b, _ := startPi(t, e, "block:b", "s2")
	var asked []string
	e.Rex = &fakeTerm{}
	e.RexOn = func(server string) Terminal { asked = append(asked, server); return term }
	if err := term.CloseBlock(ctx, "block:b"); err != nil {
		t.Fatal(err)
	}
	if err := e.park(ctx, recordOf(t, e, b), "block_gone"); err != nil {
		t.Fatal(err)
	}
	if got := tabOf(term, "window:1"); got != string(a) || !slices.Contains(asked, "unix:///fake.sock") {
		t.Errorf("tab %q, servers asked %v", got, asked)
	}
}

type closedBlockTerm struct {
	Terminal
	closed string
}

func (c closedBlockTerm) InspectBlock(ctx context.Context, id string) (rex.Block, error) {
	if id == c.closed {
		return rex.Block{}, rex.ErrNotFound
	}
	return c.Terminal.InspectBlock(ctx, id)
}

func (c closedBlockTerm) Foreground(ctx context.Context, id string) (rex.Process, bool, error) {
	if id == c.closed {
		return rex.Process{}, false, rex.ErrNotFound
	}
	return c.Terminal.Foreground(ctx, id)
}

// When one of two agents in a follower tab closes its pane without SessionEnd,
// CollectSession's park renames the tab to the remaining agent; followTabs in
// the same pass must not read the pre-park snapshot and misclassify the tab as
// manual.
func TestFollowerTabStaysAutoWhenCollectParksASharedMate(t *testing.T) {
	e, term := tabWorld(t, placeholder, "block:b")
	ctx := context.Background()
	b, _ := startPi(t, e, "block:b", "s1")
	if got := tabOf(term, "window:1"); got != string(b) {
		t.Fatalf("initial tab %q, want %q", got, b)
	}
	term.mu.Lock()
	term.windows["block:a"] = "window:1"
	term.mu.Unlock()
	a, _ := startPi(t, e, "block:a", "s2")
	if err := term.CloseBlock(ctx, "block:b"); err != nil {
		t.Fatal(err)
	}
	wrapped := closedBlockTerm{Terminal: term, closed: "block:b"}
	e.Rex = wrapped
	e.RexOn = func(string) Terminal { return wrapped }
	s, err := e.FindSession(ctx, "block:a")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.CollectSession(ctx, s); err != nil {
		t.Fatal(err)
	}
	if l := ledgerOf(t, e, "window:1"); l.Mode != core.WindowAuto || l.LastLabel != string(a) {
		t.Fatalf("after CollectSession the ledger holds %+v, want auto/%s", l, a)
	}
	if _, err := e.SetTask(ctx, Location{Block: "block:a"}, "after collect"); err != nil {
		t.Fatal(err)
	}
	if got, want := tabOf(term, "window:1"), string(a)+" | after collect"; got != want {
		t.Errorf("after SetTask the tab shows %q, want %q", got, want)
	}
}

// A manual tab rename made between loading a session and CollectSession's
// followTabs must be preserved rather than overwritten by stale tab labels,
// both for an existing follower tab whose agent label changed and for a
// placeholder tab not yet in the ledger.
func TestFollowerTabPreservesManualRenameBetweenLoadAndCollect(t *testing.T) {
	t.Run("auto tab", func(t *testing.T) {
		e, term := tabWorld(t, placeholder, "block:a")
		ctx := context.Background()
		a, _ := startPi(t, e, "block:a", "s1")
		if got := tabOf(term, "window:1"); got != string(a) {
			t.Fatalf("initial tab %q, want %q", got, a)
		}
		s, err := e.FindSession(ctx, "block:a")
		if err != nil {
			t.Fatal(err)
		}

		// Between load and collect, the agent's task updates (so FollowTab
		// against stale s would want to rename window:1) while the user
		// manually renames the tab in Rex.
		if _, err := e.recordTask(ctx, Location{Block: "block:a"}, "fix login"); err != nil {
			t.Fatal(err)
		}
		term.mu.Lock()
		term.tabs["window:1"] = "my custom tab"
		renamesBefore := len(term.renamedTabs)
		term.mu.Unlock()

		if err := e.CollectSession(ctx, s); err != nil {
			t.Fatal(err)
		}
		if got := tabOf(term, "window:1"); got != "my custom tab" {
			t.Fatalf("tab label was overwritten to %q, want %q", got, "my custom tab")
		}
		if len(term.renamedTabs) != renamesBefore {
			t.Fatalf("unexpected RenameWindow calls: %v", term.renamedTabs[renamesBefore:])
		}
		if l := ledgerOf(t, e, "window:1"); l.Mode != core.WindowManual {
			t.Fatalf("ledger holds %+v, want manual", l)
		}
	})

	t.Run("placeholder tab", func(t *testing.T) {
		e, term := tabWorld(t, "Pair", "block:a")
		ctx := context.Background()
		startPi(t, e, "block:a", "s1")
		startPi(t, e, "block:z", "z1")
		if err := os.RemoveAll(filepath.Join(e.Paths.Home, "tabs")); err != nil {
			t.Fatal(err)
		}
		term.mu.Lock()
		term.tabs["window:2"] = "Window 0123abcd"
		term.renamedTabs = nil
		term.mu.Unlock()

		s, err := e.FindSession(ctx, "block:a")
		if err != nil {
			t.Fatal(err)
		}
		// User renames the placeholder tab before CollectSession runs.
		term.mu.Lock()
		term.tabs["window:2"] = "scratch notes"
		term.mu.Unlock()

		if err := e.CollectSession(ctx, s); err != nil {
			t.Fatal(err)
		}
		if got := tabOf(term, "window:2"); got != "scratch notes" {
			t.Fatalf("tab label was overwritten to %q, want %q", got, "scratch notes")
		}
		if len(term.renamedTabs) != 0 {
			t.Fatalf("unexpected RenameWindow calls: %v", term.renamedTabs)
		}
		if tab, ok, err := e.Store.Tab("window:2"); err != nil || ok {
			t.Fatalf("expected no ledger entry for manually renamed tab, got %+v ok=%v err=%v", tab, ok, err)
		}
	})
}

type listBlocksHookTerm struct {
	Terminal
	onListBlocks func()
}

func (t listBlocksHookTerm) ListBlocks(ctx context.Context, session string) ([]rex.Block, error) {
	if t.onListBlocks != nil {
		t.onListBlocks()
	}
	return t.Terminal.ListBlocks(ctx, session)
}

func TestFollowerTabRefreshReadErrorsSkipWrites(t *testing.T) {
	t.Run("agents read error", func(t *testing.T) {
		e, term := tabWorld(t, placeholder, "block:a")
		ctx := context.Background()
		a, _ := startPi(t, e, "block:a", "s1")
		s, err := e.FindSession(ctx, "block:a")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.recordTask(ctx, Location{Block: "block:a"}, "new task"); err != nil {
			t.Fatal(err)
		}
		term.mu.Lock()
		renamesBefore := len(term.renamedTabs)
		term.mu.Unlock()

		var triggered bool
		wrapped := listBlocksHookTerm{
			Terminal: term,
			onListBlocks: func() {
				if triggered {
					return
				}
				triggered = true
				_ = os.WriteFile(filepath.Join(e.Paths.Home, "leases", "corrupt.json"), []byte("{bad"), 0o600)
			},
		}
		e.Rex = wrapped
		e.RexOn = func(string) Terminal { return wrapped }

		if err := e.CollectSession(ctx, s); err == nil {
			t.Fatal("CollectSession returned nil error when secondary agents() read failed, want error")
		}
		if got := tabOf(term, "window:1"); got != string(a) {
			t.Fatalf("tab label changed to %q on agents refresh error, want %q", got, a)
		}
		if len(term.renamedTabs) != renamesBefore {
			t.Fatalf("unexpected RenameWindow calls: %v", term.renamedTabs[renamesBefore:])
		}
		if l := ledgerOf(t, e, "window:1"); l.Mode != core.WindowAuto || l.LastLabel != string(a) {
			t.Fatalf("ledger changed to %+v on agents refresh error, want auto/%s", l, a)
		}
	})

	t.Run("tab ledger read error", func(t *testing.T) {
		e, term := tabWorld(t, placeholder, "block:a")
		ctx := context.Background()
		a, _ := startPi(t, e, "block:a", "s1")
		s, err := e.FindSession(ctx, "block:a")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.recordTask(ctx, Location{Block: "block:a"}, "new task"); err != nil {
			t.Fatal(err)
		}
		entries, err := os.ReadDir(filepath.Join(e.Paths.Home, "tabs"))
		if err != nil || len(entries) != 1 {
			t.Fatalf("expected 1 tab ledger file, got %d (err=%v)", len(entries), err)
		}
		tabFile := filepath.Join(e.Paths.Home, "tabs", entries[0].Name())
		term.mu.Lock()
		renamesBefore := len(term.renamedTabs)
		term.mu.Unlock()

		var triggered bool
		wrapped := listBlocksHookTerm{
			Terminal: term,
			onListBlocks: func() {
				if triggered {
					return
				}
				triggered = true
				_ = os.WriteFile(tabFile, []byte("{bad"), 0o600)
			},
		}
		e.Rex = wrapped
		e.RexOn = func(string) Terminal { return wrapped }

		if err := e.CollectSession(ctx, s); err == nil {
			t.Fatal("CollectSession returned nil error when secondary Store.Tab() read failed, want error")
		}
		if got := tabOf(term, "window:1"); got != string(a) {
			t.Fatalf("tab label changed to %q on tab ledger refresh error, want %q", got, a)
		}
		if len(term.renamedTabs) != renamesBefore {
			t.Fatalf("unexpected RenameWindow calls: %v", term.renamedTabs[renamesBefore:])
		}
		raw, err := os.ReadFile(tabFile)
		if err != nil {
			t.Fatal(err)
		}
		if string(raw) != "{bad" {
			t.Fatalf("tab ledger file was overwritten on refresh error: got %q", string(raw))
		}
	})
}
