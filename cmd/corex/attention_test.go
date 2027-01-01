package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// epicAttentionWorld builds an isolated CLI state with a Hub-linked Epic led by
// claude-01, a reviewer member codex-02, and a personal agent claude-09. Only
// activeHandle gets os.Getpid() so in-process machine() calls descend cleanly
// from that single agent while default ancestry stops at the test binary.
func epicAttentionWorld(t *testing.T, activeHandle core.Handle) (s store.Store, session, hub string) {
	t.Helper()
	isolate(t)
	stubTools(t)
	s = store.Store{P: store.Paths{Home: os.Getenv("COREX_HOME")}}
	var err error
	if hub, err = filepath.EvalSymlinks(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	srv := "unix:///t.sock"
	session = "session:01a1eac4-f222-7d79-9291-9a8a86d39ec3"
	hubKey := core.NewHubKey(srv, hub)
	now := time.Now().UTC()

	if err := s.PutSessionPolicy(store.SessionPolicy{
		Kind: store.PolicyEpic, SessionID: session, Server: srv,
		LeadRole: "implementer", LeadHandle: "claude-01", CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutEpicLifecycle(store.EpicLifecycle{
		SessionID: session, Server: srv, Hub: hubKey, State: store.EpicOpened, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutLink(core.Link{
		Hub: hubKey, Personal: core.SessionKey{Server: srv, SessionID: "session:hub"},
		PreferredPersonal: "claude-09", Epic: core.SessionKey{Server: srv, SessionID: session},
		CreatedBy: "claude-09", CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	pidFor := func(h core.Handle) int {
		if h == activeHandle {
			return os.Getpid()
		}
		return exitedPID
	}
	for _, a := range []testAgent{
		{Handle: "claude-01", Kind: core.Claude, Role: "implementer", Server: srv, BlockID: "block:lead", SessionID: session, WindowID: "window:1", AgentPID: pidFor("claude-01"), AgentSessionID: "cli-lead"},
		{Handle: "codex-02", Kind: core.Codex, Role: "reviewer", Server: srv, BlockID: "block:member", SessionID: session, WindowID: "window:2", AgentPID: pidFor("codex-02"), AgentSessionID: "cli-member"},
		{Handle: "claude-09", Kind: core.Claude, Role: core.PersonalRole, Server: srv, BlockID: "block:personal", SessionID: "session:hub", WindowID: "window:3", AgentPID: pidFor("claude-09"), AgentSessionID: "cli-personal"},
	} {
		if err := putAgent(s, a); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("REX_SERVER", srv)
	return s, session, hub
}

// `corex epic attention` validates --reason and --summary pre-I/O, allows only
// the verified live lead, enforces the 3-flare cap (exit 5 cap_reached) with
// replay checked before cap, and refuses members, personal agents, bare blocks,
// Hub-less Epics (no_hub), and fenced/closed Epics (epic_closed).
func TestEpicAttentionCLI(t *testing.T) {
	// Pre-I/O validation leaves absent COREX_HOME untouched.
	t.Run("pre-IO usage and input validation", func(t *testing.T) {
		isolate(t)
		stubTools(t)
		absent := filepath.Join(t.TempDir(), "never-created")
		t.Setenv("COREX_HOME", absent)
		check(t, []want{
			{[]string{"epic", "attention"}, 2, "usage"},
			{[]string{"epic", "attention", "--reason", "bogus"}, 2, "invalid_input"},
			{[]string{"epic", "attention", "--reason", "blocked", "--summary", strings.Repeat("a", 301)}, 2, "invalid_input"},
			{[]string{"epic", "attention", "--reason", "blocked", "--summary", strings.Repeat("批", 301)}, 2, "invalid_input"},
			{[]string{"epic", "attention", "--reason", "blocked", "--summary", "line1\nline2"}, 2, "invalid_input"},
			{[]string{"epic", "attention", "--reason", "blocked", "--summary", "bad\x1b[31mred"}, 2, "invalid_input"},
			{[]string{"epic", "attention", "--reason", "blocked", "--summary", "bidi\u202etxt"}, 2, "invalid_input"},
		})
		if _, err := os.Stat(absent); err == nil {
			t.Fatalf("pre-IO validation created state dir %s", absent)
		}
	})

	// Schema offline check.
	t.Run("schema epic attention", func(t *testing.T) {
		isolate(t)
		code, env := machine(t, "schema", "epic", "attention")
		if code != 0 || !env.OK {
			t.Fatalf("schema epic attention: exit %d %+v", code, env.Error)
		}
	})

	// Lead flare, 300 multibyte rune summary, replay, and 4th cap_reached (exit 5).
	t.Run("lead flare, replay, and 4th cap_reached", func(t *testing.T) {
		s, _, hub := epicAttentionWorld(t, "claude-01")
		t.Setenv("CLAUDE_CODE_SESSION_ID", "cli-lead")

		summary300 := strings.Repeat("批", 300)
		code, env := machine(t, "epic", "attention", "--reason", "in_pane_reply", "--summary", summary300)
		if code != 0 || !env.OK {
			t.Fatalf("1st flare (300 runes): exit %d %+v", code, env.Error)
		}
		var res struct {
			Seq      int64  `json:"seq"`
			Reason   string `json:"reason"`
			Subject  string `json:"subject"`
			Added    bool   `json:"added"`
			Replayed bool   `json:"replayed"`
		}
		if err := json.Unmarshal(env.Data, &res); err != nil || !res.Added || res.Replayed || res.Seq != 1 || res.Subject != "lead_flag_in_pane_reply" {
			t.Fatalf("1st flare data = %s (%v)", env.Data, err)
		}

		// 2nd and 3rd distinct flares succeed.
		for _, sum := range []string{"two", "three"} {
			if code, env := machine(t, "epic", "attention", "--reason", "blocked", "--summary", sum); code != 0 {
				t.Fatalf("flare %s: exit %d %+v", sum, code, env.Error)
			}
		}

		// Replay of 1st flare at cap succeeds with replayed:true.
		code, env = machine(t, "epic", "attention", "--reason", "in_pane_reply", "--summary", summary300)
		if code != 0 {
			t.Fatalf("replay at cap: exit %d %+v", code, env.Error)
		}
		res = struct {
			Seq      int64  `json:"seq"`
			Reason   string `json:"reason"`
			Subject  string `json:"subject"`
			Added    bool   `json:"added"`
			Replayed bool   `json:"replayed"`
		}{}
		if err := json.Unmarshal(env.Data, &res); err != nil || res.Added || !res.Replayed || res.Seq != 1 {
			t.Fatalf("replay data = %s (%v)", env.Data, err)
		}

		// 4th distinct flare exits 5 cap_reached.
		code, env = machine(t, "epic", "attention", "--reason", "stalled", "--summary", "four")
		if code != 5 || env.code() != "cap_reached" {
			t.Fatalf("4th flare: exit %d %q (%+v), want 5 cap_reached", code, env.code(), env.Error)
		}

		entries, err := s.HubInbox(hub)
		if err != nil || len(entries) != 3 {
			t.Fatalf("Hub inbox entries = %d (%v), want 3", len(entries), err)
		}
	})

	// Member, personal agent, and bare-block are refused (exit 3) and keep nothing.
	t.Run("member refused", func(t *testing.T) {
		s, _, hub := epicAttentionWorld(t, "codex-02")
		t.Setenv("CODEX_THREAD_ID", "cli-member")
		if code, env := machine(t, "epic", "attention", "--reason", "blocked"); code != 3 || env.code() != "permission_denied" {
			t.Fatalf("member: exit %d %q (%+v), want 3 permission_denied", code, env.code(), env.Error)
		}
		if entries, err := s.HubInbox(hub); err != nil || len(entries) != 0 {
			t.Fatalf("member kept %d entries (%v)", len(entries), err)
		}
	})

	t.Run("personal refused", func(t *testing.T) {
		s, _, hub := epicAttentionWorld(t, "claude-09")
		t.Setenv("CLAUDE_CODE_SESSION_ID", "cli-personal")
		if code, env := machine(t, "epic", "attention", "--reason", "blocked"); code != 3 || env.code() != "permission_denied" {
			t.Fatalf("personal: exit %d %q (%+v), want 3 permission_denied", code, env.code(), env.Error)
		}
		if entries, err := s.HubInbox(hub); err != nil || len(entries) != 0 {
			t.Fatalf("personal kept %d entries (%v)", len(entries), err)
		}
	})

	t.Run("bare-block refused", func(t *testing.T) {
		s, _, hub := epicAttentionWorld(t, "claude-01")
		t.Setenv("REX_BLOCK", "block:lead")
		if code, env := machine(t, "epic", "attention", "--reason", "blocked"); code != 3 || env.code() != "permission_denied" {
			t.Fatalf("bare-block: exit %d %q (%+v), want 3 permission_denied", code, env.code(), env.Error)
		}
		if entries, err := s.HubInbox(hub); err != nil || len(entries) != 0 {
			t.Fatalf("bare-block kept %d entries (%v)", len(entries), err)
		}
	})

	// Hub-less, fenced, and closed Epics refused (exit 5) and keep nothing.
	t.Run("hub-less, fenced, and closed Epics refused", func(t *testing.T) {
		s, session, hub := epicAttentionWorld(t, "claude-01")
		t.Setenv("CLAUDE_CODE_SESSION_ID", "cli-lead")

		// Fenced (closing.json)
		if err := s.MarkClosing(session, store.Closing{At: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
		code, env := machine(t, "epic", "attention", "--reason", "blocked")
		if code != 5 || env.code() != "conflict" || env.Error.Details["reason"] != "epic_closed" {
			t.Fatalf("fenced: exit %d %+v, want 5 conflict epic_closed", code, env.Error)
		}

		// Closed
		lc, _, _ := s.EpicLifecycle(session)
		lc.Advance(store.EpicClosed, time.Now().UTC())
		if err := s.PutEpicLifecycle(lc); err != nil {
			t.Fatal(err)
		}
		code, env = machine(t, "epic", "attention", "--reason", "blocked")
		if code != 5 || env.code() != "conflict" || env.Error.Details["reason"] != "epic_closed" {
			t.Fatalf("closed: exit %d %+v, want 5 conflict epic_closed", code, env.Error)
		}

		if entries, err := s.HubInbox(hub); err != nil || len(entries) != 0 {
			t.Fatalf("fenced/closed kept %d entries (%v)", len(entries), err)
		}
	})

	t.Run("hub-less Epic returns no_hub", func(t *testing.T) {
		s, session, _ := epicAttentionWorld(t, "claude-01")
		if err := s.PutEpicLifecycle(store.EpicLifecycle{SessionID: session, Server: "unix:///t.sock", State: store.EpicOpened}); err != nil {
			t.Fatal(err)
		}
		links, _ := s.Links()
		for _, l := range links {
			_, _ = s.DeleteLink(l)
		}
		t.Setenv("CLAUDE_CODE_SESSION_ID", "cli-lead")
		code, env := machine(t, "epic", "attention", "--reason", "blocked")
		if code != 5 || env.code() != "failed_precondition" || env.Error.Details["reason"] != "no_hub" {
			t.Fatalf("hub-less: exit %d %+v, want 5 failed_precondition no_hub", code, env.Error)
		}
	})
}
