package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/loaful/corex/internal/core"
)

func TestSubagentHooksIgnoredAcrossAllFourHarnesses(t *testing.T) {
	t.Run("Claude agent_id ignored and agent_type main session allowed", func(t *testing.T) {
		e := fixture(t, &fakeTerm{state: "working"}, "m1")
		rec, _, _ := e.agentAt(block)
		recSeed := seedOf(rec)
		recSeed.Kind = core.Claude
		recSeed.AgentSessionID = "claude-main"
		if err := putSeed(e.Store, recSeed); err != nil {
			t.Fatal(err)
		}
		rec = recordNamed(t, e, rec.Handle)
		ctx := context.Background()
		loc := Location{Block: block}

		// Subagent payload carries agent_id (and typically agent_type): must be
		// ignored before reading or marking parent AMQ mail announced.
		subIn, err := ReadHookInput(strings.NewReader(`{"session_id":"claude-main","agent_id":"agent-abc123","agent_type":"Explore"}`))
		if err != nil {
			t.Fatal(err)
		}
		if !Ignored(EventPostTool, core.Claude, subIn) {
			t.Fatal("Ignored(Claude, agent_id) = false, want true")
		}
		for _, ev := range []string{EventSessionStart, EventPostTool, EventStop, EventSessionEnd} {
			r, err := e.Hook(ctx, ev, core.Claude, loc, subIn)
			if err != nil || r.Notice != "" {
				t.Fatalf("Claude subagent %s = (%+v, %v), want empty reply", ev, r, err)
			}
		}
		if ledger, err := e.Store.Announced(rec.Handle); err != nil || ledger.IDs["m1"] {
			t.Fatalf("Claude subagent marked parent mail announced: %+v err=%v", ledger, err)
		}
		if after, ok, _ := e.agentAt(block); !ok || !after.Live() || after.Session() != "claude-main" {
			t.Fatalf("Claude subagent altered parent lease: %+v ok=%v", after, ok)
		}

		// Main `claude --agent` session sets agent_type WITHOUT agent_id: must
		// NOT be ignored and must receive its unread mail.
		mainIn, err := ReadHookInput(strings.NewReader(`{"session_id":"claude-main","agent_type":"Explore"}`))
		if err != nil {
			t.Fatal(err)
		}
		if Ignored(EventPostTool, core.Claude, mainIn) {
			t.Fatal("Ignored(Claude, agent_type without agent_id) = true, want false")
		}
		r, err := e.Hook(ctx, EventPostTool, core.Claude, loc, mainIn)
		if err != nil || !strings.Contains(r.Notice, "1 unread") {
			t.Fatalf("main claude --agent hook = (%+v, %v), want unread mail notice", r, err)
		}
	})

	t.Run("Codex agent_id ignored and transcript_path null preserved", func(t *testing.T) {
		e := fixture(t, &fakeTerm{state: "working"}, "m1")
		rec, _, _ := e.agentAt(block)
		recSeed := seedOf(rec)
		recSeed.Kind = core.Codex
		recSeed.AgentSessionID = "codex-main"
		if err := putSeed(e.Store, recSeed); err != nil {
			t.Fatal(err)
		}
		rec = recordNamed(t, e, rec.Handle)
		ctx := context.Background()
		loc := Location{Block: block}

		subIn, err := ReadHookInput(strings.NewReader(`{"session_id":"codex-sub","agent_id":"sub-01","transcript_path":"/tmp/sub.jsonl"}`))
		if err != nil {
			t.Fatal(err)
		}
		if !Ignored(EventPostTool, core.Codex, subIn) {
			t.Fatal("Ignored(Codex, agent_id) = false, want true")
		}
		for _, ev := range []string{EventSessionStart, EventPostTool, EventStop, EventSessionEnd} {
			r, err := e.Hook(ctx, ev, core.Codex, loc, subIn)
			if err != nil || r.Notice != "" {
				t.Fatalf("Codex subagent %s = (%+v, %v), want empty reply", ev, r, err)
			}
		}
		if ledger, err := e.Store.Announced(rec.Handle); err != nil || ledger.IDs["m1"] {
			t.Fatalf("Codex subagent marked parent mail announced: %+v err=%v", ledger, err)
		}
		memWorker, _ := ReadHookInput(strings.NewReader(`{"session_id":"codex-mem","transcript_path":null}`))
		if !Ignored(EventSessionStart, core.Codex, memWorker) {
			t.Fatal("Codex transcript_path=null must still be ignored")
		}
		// Parent still receives mail.
		r, err := e.Hook(ctx, EventPostTool, core.Codex, loc, HookInput{SessionID: "codex-main"})
		if err != nil || !strings.Contains(r.Notice, "1 unread") {
			t.Fatalf("Codex parent hook = (%+v, %v), want unread mail notice", r, err)
		}
	})

	t.Run("Agy parentConversationId ignored and brain-dir fallback preserved", func(t *testing.T) {
		e := fixture(t, &fakeTerm{state: "working"}, "m1")
		brain := t.TempDir()
		e.AgyBrainDir = brain
		rec, _, _ := e.agentAt(block)
		recSeed := seedOf(rec)
		recSeed.Kind = core.Agy
		recSeed.AgentSessionID = "agy-parent"
		if err := putSeed(e.Store, recSeed); err != nil {
			t.Fatal(err)
		}
		rec = recordNamed(t, e, rec.Handle)
		ctx := context.Background()
		loc := Location{Block: block}

		// Forward-compatible parentConversationId works even before normalize.
		payloadIn, err := ReadHookInput(strings.NewReader(`{"conversationId":"agy-child-1","parentConversationId":"agy-parent"}`))
		if err != nil {
			t.Fatal(err)
		}
		if !Ignored(EventSessionStart, core.Agy, payloadIn) {
			t.Fatal("Ignored(Agy, parentConversationId) = false, want true")
		}
		for _, ev := range []string{EventSessionStart, EventPreInvocation, EventStop, EventSessionEnd} {
			r, err := e.Hook(ctx, ev, core.Agy, loc, payloadIn)
			if err != nil || r.Notice != "" {
				t.Fatalf("Agy subagent (payload) %s = (%+v, %v), want empty reply", ev, r, err)
			}
		}

		// Brain-directory fallback still ignores subagents without parentConversationId.
		subFile := filepath.Join(brain, "agy-parent", ".system_generated", "subagents", "agy-child-2.json")
		if err := os.MkdirAll(filepath.Dir(subFile), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(subFile, []byte(`{}`), 0o600); err != nil {
			t.Fatal(err)
		}
		fallbackIn, _ := ReadHookInput(strings.NewReader(`{"conversationId":"agy-child-2"}`))
		if r, err := e.Hook(ctx, EventPreInvocation, core.Agy, loc, fallbackIn); err != nil || r.Notice != "" {
			t.Fatalf("Agy subagent (brain fallback) = (%+v, %v), want empty reply", r, err)
		}
		if ledger, err := e.Store.Announced(rec.Handle); err != nil || ledger.IDs["m1"] {
			t.Fatalf("Agy subagent marked parent mail announced: %+v err=%v", ledger, err)
		}
	})

	t.Run("Pi has_ui false ignored and omitted allowed", func(t *testing.T) {
		headless, err := ReadHookInput(strings.NewReader(`{"session_id":"pi-sub","has_ui":false}`))
		if err != nil {
			t.Fatal(err)
		}
		if !Ignored(EventSessionStart, core.Pi, headless) {
			t.Fatal("Ignored(Pi, has_ui=false) = false, want true")
		}
		uiTrue, _ := ReadHookInput(strings.NewReader(`{"session_id":"pi-main","has_ui":true}`))
		if Ignored(EventSessionStart, core.Pi, uiTrue) {
			t.Fatal("Ignored(Pi, has_ui=true) = true, want false")
		}
		omitted, _ := ReadHookInput(strings.NewReader(`{"session_id":"pi-legacy"}`))
		if Ignored(EventSessionStart, core.Pi, omitted) {
			t.Fatal("Ignored(Pi, has_ui omitted) = true, want false")
		}
	})
}

func TestPiSamePIDLiveIncumbentGuardAndInteractiveSwitches(t *testing.T) {
	ctx := context.Background()
	loc := Location{Block: block}

	t.Run("parent_session match and source=startup do not hijack live Pi incumbent or steal mail", func(t *testing.T) {
		e := fixture(t, &fakeTerm{state: "working"}, "m1")
		mainTranscript := filepath.Join(t.TempDir(), "main.jsonl")
		if err := os.WriteFile(mainTranscript, []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		rec, _, _ := e.agentAt(block)
		recSeed := seedOf(rec)
		recSeed.Kind = core.Pi
		recSeed.AgentSessionID = "pi-main"
		recSeed.TranscriptPath = mainTranscript
		if err := putSeed(e.Store, recSeed); err != nil {
			t.Fatal(err)
		}
		rec = recordNamed(t, e, rec.Handle)
		pid := rec.pid()

		// 1. Subagent with parent_session matching incumbent transcript (even with has_ui=true).
		parentMatch := HookInput{
			SessionID:     "pi-sub-1",
			AgentPID:      pid,
			HasUI:         boolPtr(true),
			ParentSession: mainTranscript,
		}
		for _, ev := range []string{EventSessionStart, EventPrompt, EventPostTool, EventSettle, EventSessionEnd} {
			r, err := e.Hook(ctx, ev, core.Pi, loc, parentMatch)
			if err != nil || r.Notice != "" || r.Inbox != "" {
				t.Fatalf("Pi parent_session subagent %s = (%+v, %v), want empty reply", ev, r, err)
			}
		}
		if _, err := e.Adopt(ctx, loc, core.Pi, parentMatch); !errors.Is(err, ErrStartedInPane) {
			t.Fatalf("direct Adopt(parent_session match) = %v, want ErrStartedInPane", err)
		}

		// 2. Subagent with source="startup" and different session_id in the same PID.
		startupSub := HookInput{
			SessionID: "pi-sub-2",
			AgentPID:  pid,
			HasUI:     boolPtr(true),
			Source:    "startup",
		}
		if r, err := e.Hook(ctx, EventSessionStart, core.Pi, loc, startupSub); err != nil || r.Notice != "" || r.Inbox != "" {
			t.Fatalf("Pi startup subagent SessionStart = (%+v, %v), want empty reply", r, err)
		}
		if _, err := e.Adopt(ctx, loc, core.Pi, startupSub); !errors.Is(err, ErrStartedInPane) {
			t.Fatalf("direct Adopt(same-PID startup) = %v, want ErrStartedInPane", err)
		}

		// Incumbent stayed live on pi-main with unread mail untouched.
		after, ok, err := e.agentAt(block)
		if err != nil || !ok || !after.Live() || after.Handle != rec.Handle || after.Session() != "pi-main" {
			t.Fatalf("incumbent after subagent hooks = %+v ok=%v err=%v, want live %s/pi-main", after, ok, err, rec.Handle)
		}
		if ledger, err := e.Store.Announced(rec.Handle); err != nil || ledger.IDs["m1"] {
			t.Fatalf("subagent marked incumbent mail announced: %+v err=%v", ledger, err)
		}
	})

	t.Run("interactive /fork, /new, /resume, and /reload still switch same-PID Pi session", func(t *testing.T) {
		e := realAmqEnv(t, &fakeTerm{state: "working"})
		dir := t.TempDir()
		mainFile := filepath.Join(dir, "main.jsonl")
		forkFile := filepath.Join(dir, "fork.jsonl")
		newFile := filepath.Join(dir, "new.jsonl")
		for _, f := range []string{mainFile, forkFile, newFile} {
			if err := os.WriteFile(f, []byte("{}\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		rawPath := func(p string) json.RawMessage {
			b, _ := json.Marshal(p)
			return b
		}
		pid := os.Getpid()
		// Initial startup adopts pi-01.
		r, err := e.Hook(ctx, EventSessionStart, core.Pi, loc, HookInput{
			SessionID:      "pi-main",
			AgentPID:       pid,
			HasUI:          boolPtr(true),
			Source:         "startup",
			TranscriptPath: rawPath(mainFile),
		})
		if err != nil || r.Inbox == "" {
			t.Fatalf("initial Pi startup = (%+v, %v), want adopted inbox", r, err)
		}
		t.Cleanup(func() { _ = e.Depart(ctx, loc, HookInput{AgentPID: pid}) })

		// Interactive /reload keeps same session.
		r, err = e.Hook(ctx, EventSessionStart, core.Pi, loc, HookInput{
			SessionID:      "pi-main",
			AgentPID:       pid,
			HasUI:          boolPtr(true),
			Source:         "reload",
			TranscriptPath: rawPath(mainFile),
		})
		if err != nil || r.Inbox == "" {
			t.Fatalf("Pi /reload = (%+v, %v), want inbox", r, err)
		}

		// Interactive /fork carries source="fork" and previous_session_file matching incumbent.
		r, err = e.Hook(ctx, EventSessionStart, core.Pi, loc, HookInput{
			SessionID:           "pi-fork",
			AgentPID:            pid,
			HasUI:               boolPtr(true),
			Source:              "fork",
			ParentSession:       mainFile,
			PreviousSessionFile: mainFile,
			TranscriptPath:      rawPath(forkFile),
		})
		if err != nil || r.Inbox == "" {
			t.Fatalf("Pi /fork = (%+v, %v), want adopted inbox", r, err)
		}
		if rec, _, _ := e.agentAt(block); rec.Session() != "pi-fork" {
			t.Fatalf("session after /fork = %q, want pi-fork", rec.Session())
		}

		// Interactive /new switches cleanly.
		r, err = e.Hook(ctx, EventSessionStart, core.Pi, loc, HookInput{
			SessionID:           "pi-new",
			AgentPID:            pid,
			HasUI:               boolPtr(true),
			Source:              "new",
			PreviousSessionFile: forkFile,
			TranscriptPath:      rawPath(newFile),
		})
		if err != nil || r.Inbox == "" {
			t.Fatalf("Pi /new = (%+v, %v), want adopted inbox", r, err)
		}
		if rec, _, _ := e.agentAt(block); rec.Session() != "pi-new" {
			t.Fatalf("session after /new = %q, want pi-new", rec.Session())
		}

		// Interactive /resume switches back cleanly.
		r, err = e.Hook(ctx, EventSessionStart, core.Pi, loc, HookInput{
			SessionID:           "pi-main",
			AgentPID:            pid,
			HasUI:               boolPtr(true),
			Source:              "resume",
			PreviousSessionFile: newFile,
			TranscriptPath:      rawPath(mainFile),
		})
		if err != nil || r.Inbox == "" {
			t.Fatalf("Pi /resume parent = (%+v, %v), want adopted inbox", r, err)
		}
		if rec, _, _ := e.agentAt(block); rec.Session() != "pi-main" {
			t.Fatalf("session after /resume parent = %q, want pi-main", rec.Session())
		}

		// Interactive /resume back to an existing forked child (whose header
		// still names parent_session=mainFile) succeeds because source="resume"
		// and previous_session_file names the incumbent transcript.
		r, err = e.Hook(ctx, EventSessionStart, core.Pi, loc, HookInput{
			SessionID:           "pi-fork",
			AgentPID:            pid,
			HasUI:               boolPtr(true),
			Source:              "resume",
			ParentSession:       mainFile,
			PreviousSessionFile: mainFile,
			TranscriptPath:      rawPath(forkFile),
		})
		if err != nil || r.Inbox == "" {
			t.Fatalf("Pi /resume existing fork = (%+v, %v), want adopted inbox", r, err)
		}
		if rec, _, _ := e.agentAt(block); rec.Session() != "pi-fork" {
			t.Fatalf("session after /resume existing fork = %q, want pi-fork", rec.Session())
		}
	})
}
