package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/loaful/corex/internal/store"
)

// `corex epic ask` refuses a question that is no clean text before any state
// I/O, keeps the live lead's question with its choices once, and refuses
// every other caller.
func TestEpicAskCLI(t *testing.T) {
	t.Run("input validation", func(t *testing.T) {
		isolate(t)
		stubTools(t)
		absent := filepath.Join(t.TempDir(), "never-created")
		t.Setenv("COREX_HOME", absent)
		check(t, []want{
			{[]string{"epic", "ask"}, 2, "usage"},
			{[]string{"epic", "ask", "ok?", "--choice", ""}, 2, "invalid_input"},
			{[]string{"epic", "ask", "ok?", "--choice", "a", "--choice", "a"}, 2, "invalid_input"},
			{[]string{"epic", "ask", "ok?", "--choice", "a\nb"}, 2, "invalid_input"},
			{[]string{"epic", "ask", strings.Repeat("a", 8<<10+1)}, 2, "invalid_input"},
		})
		if _, err := os.Stat(absent); err == nil {
			t.Fatalf("validation created %s", absent)
		}
	})
	t.Run("the lead asks", func(t *testing.T) {
		s, session, hub := epicAttentionWorld(t, "claude-01")
		t.Setenv("CLAUDE_CODE_SESSION_ID", "cli-lead")
		args := []string{"epic", "ask", "Which database?", "--choice", "PostgreSQL", "--choice", "SQLite, in a file"}
		if code, env := machine(t, append(args, "--dry-run")...); code != 0 {
			t.Fatalf("dry run: exit %d %+v", code, env.Error)
		}
		code, env := machine(t, args...)
		var got struct {
			Seq       int64    `json:"seq"`
			SessionID string   `json:"session_id"`
			Choices   []string `json:"choices"`
			Added     bool     `json:"added"`
		}
		if code != 0 || json.Unmarshal(env.Data, &got) != nil || !got.Added || got.Seq != 1 || got.SessionID != session || len(got.Choices) != 2 {
			t.Fatalf("ask: exit %d %s %+v", code, env.Data, env.Error)
		}
		rows, err := s.HubInbox(hub)
		if err != nil || len(rows) != 1 || rows[0].Kind != store.InboxAttention || rows[0].Subject != "lead_question" || len(rows[0].Choices) != 2 {
			t.Fatalf("kept %+v %v", rows, err)
		}
	})
	t.Run("a member asks", func(t *testing.T) {
		epicAttentionWorld(t, "codex-02")
		t.Setenv("CODEX_THREAD_ID", "cli-member")
		if code, env := machine(t, "epic", "ask", "ok?"); code != 3 || env.code() != "permission_denied" {
			t.Fatalf("exit %d %+v", code, env.Error)
		}
	})
}

// `corex epic stop` names one Epic session, and one nothing knows is
// not_found with nothing recorded.
func TestEpicStopCLI(t *testing.T) {
	isolate(t)
	stubTools(t)
	check(t, []want{
		{[]string{"epic", "stop"}, 2, "usage"},
		{[]string{"epic", "stop", "nonsense"}, 4, "not_found"},
		{[]string{"epic", "stop", "session:01a1eac4-f222-7d79-9291-9a8a86d39ec3"}, 4, "not_found"},
	})
	s := store.Store{P: store.Paths{Home: os.Getenv("COREX_HOME")}}
	if _, ok, _ := s.EpicStop("session:01a1eac4-f222-7d79-9291-9a8a86d39ec3"); ok {
		t.Error("a refused stop was recorded")
	}
}
