package app

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/rex"
)

const usedSID = "01a1f23a-0000-7000-8000-0000000000c1"

// claudeTurn is an entry of Claude Code's transcript, written at at, that
// asked for model at effort; extra adds fields.
func claudeTurn(at time.Time, model, effort, extra string) string {
	return fmt.Sprintf(`{"type":"assistant","uuid":"u1","timestamp":%q,"requestedModel":%q,"effort":%q,"permissionMode":"bypassPermissions","message":{"role":"assistant","model":%q,"content":[{"type":"text","text":"ok"}]}%s}`, at.UTC().Format(time.RFC3339Nano), model, effort, model, extra)
}

// transcriptOf is where the world's harness of kind keeps usedSID's transcript.
func (w *reviveWorld) transcriptOf(kind core.Kind) string {
	if kind == core.Codex {
		return filepath.Join(w.e.TranscriptHome, ".codex/sessions/2026/11/10/rollout-2026-11-10T02-00-00-"+usedSID+".jsonl")
	}
	return filepath.Join(w.e.TranscriptHome, ".claude/projects/-work/"+usedSID+".jsonl")
}

// withAgent adds to the Epic an implementer of kind, launched on model at
// effort, in a pane of its own (block:c): the process pid, or, for
// deadPID, one the restart killed.
func (w *reviveWorld) withAgent(kind core.Kind, model, effort string, pid int) core.Handle {
	w.t.Helper()
	w.term.mu.Lock()
	w.term.windows["block:c"], w.term.sessions["window:c"], w.term.tabs["window:c"] = "window:c", reviveSess, placeholder
	w.term.screens["block:c"] = w.term.screens["block:w"]
	w.term.fgs["block:c"] = w.term.fgs["block:w"]
	if pid != deadPID {
		w.term.fgs["block:c"] = rex.Process{PID: pid, Name: string(kind), Cwd: w.dir}
	}
	w.term.mu.Unlock()
	h := core.Handle(string(kind) + "-07")
	put(w.t, w.e, seed{Handle: h, Kind: kind, Role: implementerRole, Parent: "pi-01", Depth: 1, BlockID: "block:c", SessionID: reviveSess, WindowID: "window:c", AgentPID: pid, AgentSessionID: usedSID, Cwd: w.dir, Delegated: true, Launched: true, Model: model, Effort: effort, AdoptedAt: time.Now().Add(-time.Hour)})
	return h
}

// An agent comes back on the model and effort its conversation last used:
// not a skill's, and its launch's when they cannot be read or its role is
// routed to another family. Its permission mode is never read back, and a
// turn the user cancelled is not resumed.
func TestReviveResumesOnTheSettingsLastUsed(t *testing.T) {
	at := time.Now().Add(-40 * time.Minute)
	opus := claudeTurn(at, "claude-opus-5-6", "high", "")
	cancelled := `{"type":"user","message":{"role":"user","content":[{"type":"text","text":"[Request interrupted by user]"}]}}`
	codex := func(model, effort string) string {
		return fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"thread_settings_applied","thread_id":%q,"thread_settings":{"model":%q,"reasoning_effort":%q,"approval_policy":"never","sandbox_policy":{"type":"danger-full-access"}}}}`, at.UTC().Format(time.RFC3339Nano), usedSID, model, effort)
	}
	for _, tc := range []struct {
		name     string
		kind     core.Kind
		launched core.Launch
		rows     []string // nil: a transcript that cannot be read
		want     core.Launch
		note     string
	}{
		{"a changed model", core.Claude, core.Launch{Model: "opus", Effort: "high"}, []string{opus, claudeTurn(at, "claude-sonnet-5-6", "medium", "")}, core.Launch{Model: "claude-sonnet-5-6", Effort: "medium"}, ""},
		{"a skill-only model", core.Claude, core.Launch{Model: "opus", Effort: "high"}, []string{claudeTurn(at, "claude-haiku-5-5", "low", `,"attributionSkill":"review"`)}, core.Launch{Model: "opus", Effort: "high"}, ""},
		{"a cancelled turn", core.Claude, core.Launch{Model: "opus", Effort: "high"}, []string{claudeTurn(at, "claude-sonnet-5-6", "medium", ""), cancelled}, core.Launch{Model: "claude-sonnet-5-6", Effort: "medium"}, ""},
		{"an unreadable transcript", core.Claude, core.Launch{Model: "opus", Effort: "high"}, nil, core.Launch{Model: "opus", Effort: "high"}, "cannot be read"},
		{"a changed Codex model", core.Codex, core.Launch{Model: "gpt-6.1-sol", Effort: "high"}, []string{codex("gpt-6-astra", "none")}, core.Launch{Model: "gpt-6-astra", Effort: "off"}, ""},
		{"a model of another family than the role's", core.Codex, core.Launch{Model: "gpt-6.1-sol", Effort: "high"}, []string{codex("claude-opus-5-6", "high")}, core.Launch{Model: "gpt-6.1-sol", Effort: "high"}, "not known to allow"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newReviveWorld(t)
			trustTemp(t, w.e)
			writeFile(t, filepath.Join(w.dir, ".agents", "crews", "routing.toml"), "[role.implementer]\nharness = [\"claude\", \"codex\"]\nclaude = { model = \"opus\", effort = \"high\" }\ncodex = { model = \"gpt-6.1-sol\", effort = \"high\" }\n")
			writeFile(t, filepath.Join(w.e.TranscriptHome, ".codex", "config.toml"), fmt.Sprintf("[projects.%q]\ntrust_level = \"trusted\"\n", physical(t, w.dir)))
			h := w.withAgent(tc.kind, tc.launched.Model, tc.launched.Effort, deadPID)
			if tc.rows == nil {
				if err := os.MkdirAll(w.transcriptOf(tc.kind), 0o700); err != nil { // a directory, no file
					t.Fatal(err)
				}
			} else {
				writeFile(t, w.transcriptOf(tc.kind), strings.Join(tc.rows, "\n")+"\n")
			}
			w.unadopted()
			res, err := w.revive(ReviveRequest{Timeout: 30 * time.Millisecond})
			if err != nil {
				t.Fatal(err)
			}
			a := byHandle(res)[h]
			if a.Action != ReviveResumedInPlace || a.Model != tc.want.Model || a.Effort != tc.want.Effort {
				t.Fatalf("%+v, want it on %+v", a, tc.want)
			}
			if tc.note != "" && !strings.Contains(a.Note, tc.note) || tc.note == "" && strings.Contains(a.Note, "last used") {
				t.Errorf("note %q", a.Note)
			}
			p := w.revivedPrompt("block:c")
			argv := tc.want.Args(tc.kind, []string{string(tc.kind)})
			if want := "'COREX_MODEL=" + tc.want.Model + "' 'COREX_EFFORT=" + tc.want.Effort + "' '" + strings.Join(argv, "' '") + "' "; !strings.Contains(p, want) {
				t.Errorf("launcher:\n%s\nwant %s", p, want)
			}
			for _, looser := range []string{"bypassPermissions", "--permission-mode", "--dangerously", "danger-full-access", "approval"} {
				if strings.Contains(p, looser) {
					t.Errorf("the launcher carries the transcript's permission mode (%s):\n%s", looser, p)
				}
			}
			if !strings.Contains(p, "Do not resume work from before the restart") {
				t.Errorf("it is told to go on:\n%s", p)
			}
		})
	}
}

// Rex may have resumed Claude Code by itself, on the flags of its launch. A
// revive leaves it running, and says so when those are not the settings it
// last used; not when they are, nor when the user has changed them since.
func TestReviveReportsAnAgentRexResumedOnOtherSettings(t *testing.T) {
	before, after := time.Now().Add(-40*time.Minute), time.Now().Add(time.Minute)
	sonnet := claudeTurn(before, "claude-sonnet-5-6", "medium", "")
	for _, tc := range []struct {
		name string
		rows []string
		told bool
	}{
		{"on other settings", []string{sonnet}, true},
		{"and at work on them", []string{sonnet, claudeTurn(after, "claude-opus-5-6", "high", "")}, true},
		{"on the ones it last used", []string{claudeTurn(before, "claude-opus-5-6", "high", "")}, false},
		{"switched back since", []string{sonnet, claudeTurn(after, "claude-sonnet-5-6", "medium", "")}, false},
		{"switched by the user since", []string{sonnet, claudeTurn(after, "claude-fable-5-2", "high", "")}, false},
		{"for a model its role's routing would not give it back", []string{claudeTurn(before, "gpt-6-astra", "medium", "")}, false},
		{"with nothing to compare", []string{`{"type":"user"}`}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newReviveWorld(t)
			// A process whose command line is what Rex starts.
			p := exec.Command("/bin/sh", "-c", "read _", "claude", "--resume", usedSID, "--model", "opus", "--effort", "high")
			in, err := p.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := p.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { in.Close(); _ = p.Wait() })
			h := w.withAgent(core.Claude, "opus", "high", p.Process.Pid)
			writeFile(t, w.transcriptOf(core.Claude), strings.Join(tc.rows, "\n")+"\n")
			res, err := w.revive(ReviveRequest{})
			if err != nil {
				t.Fatal(err)
			}
			a := byHandle(res)[h]
			if a.Action != ReviveAlreadyLive || a.Status != ReviveReady || !res.Ready() || len(w.writes("block:c")) != 0 {
				t.Fatalf("it was not left running: %+v", a)
			}
			if told := strings.Contains(a.Note, "it last used claude-sonnet-5-6 medium"); told != tc.told || !tc.told && a.Note != "" {
				t.Errorf("note %q", a.Note)
			}
			if tc.told && !strings.Contains(a.Note, "opus") {
				t.Errorf("the note does not say what it runs on: %q", a.Note)
			}
		})
	}
}
