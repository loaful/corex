package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/rex"
)

// glancedSix is watchedSix on a Rex that answers glances with every pane.
func glancedSix(t *testing.T) (Env, *batchedTerm, *silentTerm, core.SessionKey, []agent) {
	t.Helper()
	e, under, key, keepers := watchedSix(t)
	term := &batchedTerm{Terminal: under}
	e.Rex, e.RexOn = term, func(string) Terminal { return term }
	return e, term, under, key, keepers
}

func stillLive(t *testing.T, e Env, hs ...core.Handle) {
	t.Helper()
	for _, h := range hs {
		if !recordOf(t, e, h).Live() {
			t.Fatalf("%s was parked", h)
		}
	}
}

// A quiet look at six agents reads Rex in two glances and no pane alone.
func TestAQuietLookReadsRexInTwoGlances(t *testing.T) {
	e, term, _, key, keepers := glancedSix(t)
	if err := e.watchOnce(context.Background(), key, keepers); err != nil {
		t.Fatal(err)
	}
	if g, a := term.glances.Load(), term.alone.Load(); g != 2 || a != 0 {
		t.Fatalf("%d glances and %d pane reads alone, want 2 and 0", g, a)
	}
	if l := watchdogLines(t, e); len(l) != 0 {
		t.Fatalf("a quiet look logged %+v", l)
	}
}

// A pane that gives no answer fails alone: its own lines say so, it is not
// asked again in the look, it is not parked, and the others are looked at.
func TestASilentPaneFailsAlone(t *testing.T) {
	e, term, under, key, keepers := glancedSix(t)
	term.silent = "block:n" // codex-02
	under.states = map[string]rex.Status{"block:6": {State: "blocked", Kind: "permission"}}
	if err := e.watchOnce(context.Background(), key, keepers); err != nil {
		t.Fatal(err)
	}
	if a, w := term.alone.Load(), term.waits.Load(); a != 0 || w != 1 {
		t.Fatalf("%d pane reads alone after a silent one, which was waited for %d times", a, w)
	}
	lines := watchdogLines(t, e)
	if len(lines) == 0 {
		t.Fatal("the silent pane was not logged")
	}
	for _, l := range lines {
		if l.Handle != "codex-02" || l.Step != "error" || !strings.Contains(l.Detail, "did not answer") {
			t.Fatalf("line %+v", l)
		}
	}
	stillLive(t, e, "codex-01", "codex-02", "codex-03", "codex-04", "codex-05", "codex-06")
	// The last agent, after the silent one, was looked at.
	if m, err := e.Store.HealthMark("block:6"); err != nil || m.BlockedSince.IsZero() {
		t.Fatalf("codex-06's prompt was not seen: %+v %v", m, err)
	}
}

// staleTerm is a batchedTerm whose glance shows some panes otherwise than
// Rex does when asked for one alone.
type staleTerm struct {
	*batchedTerm
	programs map[string]rex.PaneGlance
}

func (s *staleTerm) Glance(ctx context.Context, session string, blocks []string, reads rex.GlanceReads) (rex.Glance, error) {
	g, err := s.batchedTerm.Glance(ctx, session, blocks, reads)
	if err == nil && reads == rex.GlancePrograms {
		for id, p := range s.programs {
			g.Panes[id] = p
		}
	}
	return g, err
}

// A glance never parks an agent: one it shows gone, or cannot say anything
// about (a block refused because it moved to another session), is read alone
// first, and only what that read shows counts.
func TestAnAgentIsParkedOnlyOnAReadOfItsOwn(t *testing.T) {
	e, term, under, key, keepers := glancedSix(t)
	other := rex.Seen[*rex.Process]{Value: &rex.Process{PID: fakePID + 7, Name: "vim"}, Read: true}
	stale := &staleTerm{batchedTerm: term, programs: map[string]rex.PaneGlance{
		"block:n": {}, // refused
		"block:w": {Foreground: rex.Seen[*rex.Process]{Read: true}, Title: rex.Seen[string]{Read: true}},
		"block:4": {Foreground: other, Title: rex.Seen[string]{Read: true}},
	}}
	e.Rex, e.RexOn = stale, func(string) Terminal { return stale }
	if err := e.watchOnce(context.Background(), key, keepers); err != nil {
		t.Fatal(err)
	}
	stillLive(t, e, "codex-01", "codex-02", "codex-03", "codex-04", "codex-05", "codex-06")
	if term.alone.Load() == 0 {
		t.Fatal("a refused pane was not read alone")
	}

	// Closed for real: both the glance and the read alone say so.
	under.mu.Lock()
	under.closed = append(under.closed, "block:n")
	delete(under.windows, "block:n")
	under.mu.Unlock()
	if err := e.watchOnce(context.Background(), key, keepers); err != nil {
		t.Fatal(err)
	}
	if recordOf(t, e, "codex-02").Live() {
		t.Fatal("the agent of a closed pane was not parked")
	}
	stillLive(t, e, "codex-01", "codex-03", "codex-04", "codex-05", "codex-06")
}

// failingGlance fails the glances of one kind.
type failingGlance struct {
	*batchedTerm
	reads rex.GlanceReads
	fail  func(ctx context.Context) error
}

func (f *failingGlance) Glance(ctx context.Context, session string, blocks []string, reads rex.GlanceReads) (rex.Glance, error) {
	if reads == f.reads {
		return rex.Glance{}, f.fail(ctx)
	}
	return f.batchedTerm.Glance(ctx, session, blocks, reads)
}

// A server that goes away: before the look, the look failed and counts
// against the watcher; between its glances, the watchdog's part is left to
// the next look and logged once. Neither reads a pane alone after it, and
// neither parks anyone.
func TestALookAtAServerThatGoesAway(t *testing.T) {
	gone := fmt.Errorf("%w: the server stopped answering: EOF", rex.ErrUnreachable)
	for name, tc := range map[string]struct {
		reads  rex.GlanceReads
		counts bool
	}{"before the look": {rex.GlancePrograms, true}, "between its glances": {rex.GlanceScreens, false}} {
		t.Run(name, func(t *testing.T) {
			e, term, _, key, keepers := glancedSix(t)
			f := &failingGlance{batchedTerm: term, reads: tc.reads, fail: func(context.Context) error { return gone }}
			e.Rex, e.RexOn = f, func(string) Terminal { return f }
			err := e.watchOnce(context.Background(), key, keepers)
			if tc.counts != errors.Is(err, rex.ErrUnreachable) || !tc.counts && err != nil {
				t.Fatalf("the look returned %v", err)
			}
			if a := term.alone.Load(); a != 0 {
				t.Fatalf("%d pane reads alone of a server that is gone", a)
			}
			lines := watchdogLines(t, e)
			if len(lines) != 1 || lines[0].Step != "look" || !strings.Contains(lines[0].Detail, "stopped answering") {
				t.Fatalf("want one look line, got %+v", lines)
			}
			stillLive(t, e, "codex-01", "codex-02", "codex-03", "codex-04", "codex-05", "codex-06")
		})
	}
}

// A budget that runs out while the panes are read ends the look there, told
// once, with the phase that took the time.
func TestABudgetSpentInTheGlanceIsLoggedOnce(t *testing.T) {
	e, term, _, key, keepers := glancedSix(t)
	f := &failingGlance{batchedTerm: term, reads: rex.GlanceScreens, fail: func(ctx context.Context) error {
		<-ctx.Done()
		return fmt.Errorf("rex glance at session:s: %w", ctx.Err())
	}}
	e.Rex, e.RexOn = f, func(string) Terminal { return f }
	diag := captureDiagnostics(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := e.watchOnce(ctx, key, keepers); err != nil {
		t.Fatalf("the look counted against the watcher: %v", err)
	}
	lines := watchdogLines(t, e)
	if len(lines) != 1 || lines[0].Step != "look" || !strings.Contains(lines[0].Detail, "deadline exceeded") {
		t.Fatalf("want one look line, got %+v", lines)
	}
	if p := lines[0].Phases; p["screens"] < 100 || p["programs"] >= p["screens"] || p["watchdog"] >= p["screens"] {
		t.Fatalf("the phases do not show the stall: %v", p)
	}
	if term.alone.Load() != 0 || strings.Contains(diag.String(), "deadline exceeded") {
		t.Fatalf("read on, or told again: %s", diag)
	}
}

// What acts on a pane does not trust the glance: a draft typed after it is
// found by the recovery's own read, and the pane is not touched.
func TestTheWatchdogReadsAPaneAnewBeforeItActs(t *testing.T) {
	e, term, orch, s, _ := stuckWorld(t, "", "idle", true)
	look := e
	look.Rex = &batchedTerm{Terminal: term}
	s, screens, err := look.glanceScreens(context.Background(), s, glanceTerm{})
	if err != nil {
		t.Fatal(err)
	}
	screens.Terminal = term
	term.mu.Lock()
	term.box = "a draft typed after the glance"
	term.mu.Unlock()
	if err := e.watchdogWithTracker(context.Background(), orch, s, screens, nil); err != nil {
		t.Fatal(err)
	}
	if len(term.detaches) != 0 || len(term.writes) != 0 || len(term.keys) != 0 {
		t.Fatalf("acted on what the glance saw: %s keys %q", acted(term), term.keys)
	}
}
