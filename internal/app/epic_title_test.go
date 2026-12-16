package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/guide"
	"github.com/loaful/corex/internal/rex"
)

// epicWorld is a terminal whose block:a sits in a Rex session labelled epic.
func epicWorld(epic string) *fakeTerm {
	return &fakeTerm{label: "reviewer", state: "working", windows: map[string]string{block: "window:1"}, sessionLabel: epic}
}

// noInspectSession wraps a Terminal and fails the test if InspectSession is called.
type noInspectSession struct {
	Terminal
	t *testing.T
}

func (n noInspectSession) InspectSession(ctx context.Context, session string) (rex.Session, error) {
	n.t.Helper()
	n.t.Errorf("unexpected InspectSession(%q) call on harness that does not carry conversation titles", session)
	return n.Terminal.InspectSession(ctx, session)
}

// Claude Code is given "<role>(<handle>) | [<epic>] <task>" when its session
// names an Epic. A task set between turns is offered at the next prompt;
// PostToolUse cannot carry it. Renaming the Epic retitles the conversation at
// the next prompt, while the pane label never shows it.
func TestEpicTitleClaudeConversationTitle(t *testing.T) {
	term := epicWorld("auth-refresh")
	e := realAmqEnv(t, term)
	in := HookInput{SessionID: "s1"}
	if got := hookTitle(t, e, core.Claude, EventSessionStart, in); got != "reviewer(claude-01) | [auth-refresh]" {
		t.Fatalf("start: title %q", got)
	}
	t.Cleanup(func() { _ = e.Depart(context.Background(), Location{Block: block}, HookInput{}) })

	if label := setTask(t, e, block, "fix login"); label != "reviewer(claude-01) | fix login" {
		t.Errorf("the pane label carries the Epic: %q", label)
	}
	if got := hookTitle(t, e, core.Claude, EventPostTool, in); got != "" {
		t.Errorf("PostToolUse carried title %q", got)
	}
	if got := hookTitle(t, e, core.Claude, EventPrompt, in); got != "reviewer(claude-01) | [auth-refresh] fix login" {
		t.Errorf("prompt after the task changed: title %q", got)
	}
	if got := hookTitle(t, e, core.Claude, EventPrompt, in); got != "" {
		t.Errorf("the same title was given twice: %q", got)
	}

	term.mu.Lock()
	term.sessionLabel = "auth v2"
	term.mu.Unlock()
	if got := hookTitle(t, e, core.Claude, EventPrompt, in); got != "reviewer(claude-01) | [auth v2] fix login" {
		t.Errorf("prompt after the Epic was renamed: title %q", got)
	}
	if term.label != "reviewer(claude-01) | fix login" {
		t.Errorf("the pane label changed with the Epic: %q", term.label)
	}
	if _, err := os.Stat(filepath.Join(e.Paths.Home, "title-state")); !os.IsNotExist(err) {
		t.Errorf("title-state directory should not be created: %v", err)
	}
}

// A session Rex named itself ("Session <8 hex>") or nobody named names no
// Epic: the conversation title is the pane label.
func TestEpicTitlePlaceholderSessionGivesThePaneLabel(t *testing.T) {
	for _, epic := range []string{"", "Session 01a1cad4"} {
		e := realAmqEnv(t, epicWorld(epic))
		if got := hookTitle(t, e, core.Claude, EventSessionStart, HookInput{SessionID: "s1"}); got != "reviewer(claude-01)" {
			t.Errorf("session %q: title %q", epic, got)
		}
		setTask(t, e, block, "fix login")
		if got := hookTitle(t, e, core.Claude, EventPrompt, HookInput{SessionID: "s1"}); got != "reviewer(claude-01) | fix login" {
			t.Errorf("session %q: title %q", epic, got)
		}
		_ = e.Depart(context.Background(), Location{Block: block}, HookInput{})
	}
}

// Pi is offered its title on any hook after its role changes with join.
func TestEpicTitlePiOffersOnAnyHook(t *testing.T) {
	e, term := joinWorld(t, "Window 1a2b")
	term.mu.Lock()
	term.sessionLabel = "auth-refresh"
	term.mu.Unlock()
	if _, err := e.Join(context.Background(), Location{Block: block}, "", "reviewer"); err != nil {
		t.Fatal(err)
	}
	rec, _, _ := e.agentAt(block)
	want := "reviewer(" + string(rec.Handle) + ") | [auth-refresh]"
	if got := hookTitle(t, e, core.Pi, EventMail, HookInput{SessionID: "s1"}); got != want {
		t.Errorf("mail after join: title %q, want %q", got, want)
	}
	if got := hookTitle(t, e, core.Pi, EventMail, HookInput{SessionID: "s1"}); got != "" {
		t.Errorf("the same title was given twice: %q", got)
	}
}

// Codex and agy take no conversation title: their hooks carry no title and
// skip Rex InspectSession queries, while agy's terminal window title still
// shows its pane label.
func TestEpicTitleUnsupportedForCodexAndAgy(t *testing.T) {
	for _, c := range []struct {
		kind core.Kind
		in   HookInput
	}{
		{core.Codex, HookInput{SessionID: "x1", TranscriptPath: []byte(`"/tmp/x1.jsonl"`)}},
		{core.Agy, HookInput{ConversationID: "a1"}},
	} {
		e := realAmqEnv(t, epicWorld("auth-refresh"))
		if got := hookTitle(t, e, c.kind, EventSessionStart, c.in); got != "" {
			t.Errorf("%s start carried title %q", c.kind, got)
		}
		rec, _, _ := e.agentAt(block)
		head := core.PaneHead(rec.Handle, rec.Role)
		setTask(t, e, block, "fix login")
		if c.kind == core.Agy {
			e.Ancestors = func() ([]proc, error) { return []proc{{PID: rec.pid(), Name: "agy"}}, nil }
			if got := e.PaneTitle(Location{Block: block}, core.Agy, PaneTitleInput{Cwd: "/w/proj"}); got != head+" | fix login" {
				t.Errorf("agy's window title %q is not its pane label", got)
			}
		}
		noInspect := e
		noInspect.Rex = noInspectSession{Terminal: e.Rex, t: t}
		for _, event := range []string{EventSessionStart, EventPrompt, EventPreInvocation, EventPostTool} {
			if got := noInspect.syncTitle(context.Background(), c.kind, event, rec, "s1"); got != "" {
				t.Errorf("%s syncTitle(%s) = %q", c.kind, event, got)
			}
		}
		for _, event := range []string{EventPrompt, EventPreInvocation, EventPostTool} {
			if got := hookTitle(t, noInspect, c.kind, event, c.in); got != "" {
				t.Errorf("%s %s carried title %q", c.kind, event, got)
			}
		}
		if _, err := os.Stat(filepath.Join(e.Paths.Home, "title-state")); !os.IsNotExist(err) {
			t.Errorf("%s created title-state directory: %v", c.kind, err)
		}
		_ = e.Depart(context.Background(), Location{Block: block}, HookInput{})
	}
}

// The guide agents read keeps the Rex session label for the human's Epic.
func TestEpicTitleGuideForbidsSessionRename(t *testing.T) {
	t1, _ := guide.Find("session")
	text := strings.Join(strings.Fields(t1.Markdown), " ")
	for _, rule := range []string{"one Rex session is one Epic", "Never run `rex session rename` for your own task"} {
		if !strings.Contains(text, rule) {
			t.Errorf("the guide does not say %q", rule)
		}
	}
}
