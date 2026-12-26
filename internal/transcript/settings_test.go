package transcript

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
)

// claudeUsed is an entry as Claude Code writes one, at minute m, with extra
// fields.
func claudeUsed(m int, model, effort, extra string) string {
	return fmt.Sprintf(`{"type":"assistant","uuid":"u%d","isSidechain":false,"timestamp":"2026-11-10T02:%02d:00.000Z","requestedModel":%q,"effort":%q,"message":{"role":"assistant","model":%q,"content":[{"type":"text","text":"ok"}]}%s}`, m, m, model, effort, model, extra)
}

func codexUsed(m int, thread, model, effort string) string {
	return fmt.Sprintf(`{"timestamp":"2026-11-10T02:%02d:00.000Z","type":"event_msg","payload":{"type":"thread_settings_applied","thread_id":%q,"thread_settings":{"model":%q,"reasoning_effort":%q}}}`, m, thread, model, effort)
}

const usedSID = "01a2b2b2-0000-7000-8000-000000000001"

func usedFile(home string, kind core.Kind) string {
	if kind == core.Codex {
		return filepath.Join(home, ".codex/sessions/2026/11/10/rollout-2026-11-10T02-00-00-"+usedSID+".jsonl")
	}
	return filepath.Join(home, ".claude/projects/-work/"+usedSID+".jsonl")
}

func TestLastUsed(t *testing.T) {
	skill := `,"attributionSkill":"review"`
	user := `{"type":"user","timestamp":"2026-11-10T02:30:00.000Z","message":{"role":"user","content":"set \"requestedModel\" to opus"}}`
	long := `{"type":"user","message":{"content":"` + strings.Repeat("x", 3*tailBytes) + `"}}`
	for _, tc := range []struct {
		name   string
		kind   core.Kind
		rows   []string
		before int // minute; 0: ever
		want   core.Launch
		none   bool
		fails  bool
	}{
		{name: "the last of several", kind: core.Claude, rows: []string{claudeUsed(1, "claude-opus-5-6", "high", ""), claudeUsed(2, "claude-sonnet-5-6", "medium", ""), user}, want: core.Launch{Model: "claude-sonnet-5-6", Effort: "medium"}},
		{name: "a skill's model does not count", kind: core.Claude, rows: []string{claudeUsed(1, "claude-opus-5-6", "high", ""), claudeUsed(2, "claude-haiku-5-5", "low", skill)}, want: core.Launch{Model: "claude-opus-5-6", Effort: "high"}},
		{name: "a skill's model alone", kind: core.Claude, rows: []string{claudeUsed(2, "claude-haiku-5-5", "low", skill)}, none: true},
		{name: "nor an entry no model made", kind: core.Claude, rows: []string{claudeUsed(1, "claude-opus-5-6", "high", ""), claudeUsed(2, "<synthetic>", "", "")}, want: core.Launch{Model: "claude-opus-5-6", Effort: "high"}},
		{name: "nor a subagent's", kind: core.Claude, rows: []string{claudeUsed(1, "claude-opus-5-6", "high", ""), strings.Replace(claudeUsed(2, "claude-haiku-5-5", "low", ""), `"isSidechain":false`, `"isSidechain":true`, 1)}, want: core.Launch{Model: "claude-opus-5-6", Effort: "high"}},
		{name: "a line cut short", kind: core.Claude, rows: []string{claudeUsed(1, "claude-opus-5-6", "high", ""), claudeUsed(2, "claude-haiku-5-5", "low", "")[:150]}, want: core.Launch{Model: "claude-opus-5-6", Effort: "high"}},
		{name: "far behind long lines", kind: core.Claude, rows: []string{claudeUsed(1, "claude-opus-5-6", "high", ""), long, long}, want: core.Launch{Model: "claude-opus-5-6", Effort: "high"}},
		{name: "before a time", kind: core.Claude, rows: []string{claudeUsed(1, "claude-sonnet-5-6", "medium", ""), claudeUsed(5, "claude-opus-5-6", "high", "")}, before: 5, want: core.Launch{Model: "claude-sonnet-5-6", Effort: "medium"}},
		{name: "a value no command line may carry", kind: core.Claude, rows: []string{claudeUsed(1, "claude-opus-5-6", "high", ""), claudeUsed(2, "--dangerously-skip-permissions", "high", "")}, fails: true},
		{name: "codex", kind: core.Codex, rows: []string{codexUsed(1, usedSID, "gpt-6-astra", "low"), codexUsed(2, usedSID, "auto/gpt-6.2-sol", "high")}, want: core.Launch{Model: "auto/gpt-6.2-sol", Effort: "high"}},
		{name: "codex without reasoning", kind: core.Codex, rows: []string{codexUsed(1, usedSID, "gpt-6-astra", "none")}, want: core.Launch{Model: "gpt-6-astra", Effort: "off"}},
		{name: "another codex thread's", kind: core.Codex, rows: []string{codexUsed(1, usedSID, "gpt-6-astra", "low"), codexUsed(2, "other", "gpt-6.2-sol", "high")}, want: core.Launch{Model: "gpt-6-astra", Effort: "low"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			write(t, usedFile(home, tc.kind), strings.Join(tc.rows, "\n")+"\n")
			var before time.Time
			if tc.before > 0 {
				before = time.Date(2026, 11, 10, 2, tc.before, 0, 0, time.UTC)
			}
			got, ok, err := LastUsed(context.Background(), core.HarnessDirs(home, nil), tc.kind, usedSID, before)
			if (err != nil) != tc.fails || ok == (tc.none || tc.fails) || got.Launch != tc.want {
				t.Errorf("%+v %v %v, want %+v", got, ok, err, tc.want)
			}
		})
	}
}

// A conversation with no transcript has no last settings; one whose
// transcript cannot be read is an error, and never a wait: a FIFO would have
// one for its writer.
func TestLastUsedOfAnUnreadableTranscript(t *testing.T) {
	home := t.TempDir()
	dirs, path := core.HarnessDirs(home, nil), usedFile(home, core.Claude)
	if _, ok, err := LastUsed(context.Background(), dirs, core.Claude, usedSID, time.Time{}); ok || err != nil {
		t.Errorf("no transcript: %v %v", ok, err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := LastUsed(context.Background(), dirs, core.Claude, usedSID, time.Time{}); ok || err == nil {
		t.Errorf("a FIFO: %v %v", ok, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	write(t, usedFile(home, core.Codex), codexUsed(1, usedSID, "gpt-6-astra", "low")+"\n")
	if _, ok, err := LastUsed(ctx, dirs, core.Codex, usedSID, time.Time{}); ok || err == nil {
		t.Errorf("a cancelled read: %v %v", ok, err)
	}
}
