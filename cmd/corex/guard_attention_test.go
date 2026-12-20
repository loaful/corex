package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/loaful/corex/internal/store"
)

// End-to-end CLI tests for registry guard_denied capture:
//   - an Epic lead's `epic amend approve` still exits 6 (guard_denied / operator_only),
//     touches neither COREX_REX nor COREX_AMQ, includes `corex epic attention` in its
//     hint, keeps exactly 1 guard_denied row on retry, and never logs command arguments;
//   - --dry-run and inline --input {"dry_run":true} keep nothing;
//   - the lead's own `epic show` and `epic grant` keep no guard_denied row;
//   - an Epic member reads its own Epic's grant; its `epic show` exits 6 and hints
//     to tell its lead, but keeps no row (a refused read wakes no Hub), while its
//     refused `trust grant` keeps 1;
//   - an unwritable/corrupt inbox produces the exact same refusal envelope and empty warnings.
func TestCLIGuardDeniedLeadAmendApproveAndEpicShow(t *testing.T) {
	sentinel := func(t *testing.T) string {
		t.Helper()
		marker := filepath.Join(t.TempDir(), "touched")
		stub := filepath.Join(t.TempDir(), "stub")
		if err := os.WriteFile(stub, []byte("#!/bin/sh\ntouch "+marker+"\nexit 1\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("COREX_REX", stub)
		t.Setenv("COREX_AMQ", stub)
		return marker
	}

	t.Run("lead epic amend approve exits 6, keeps 1 row on retry without args, no rex/amq", func(t *testing.T) {
		s, session, hub := epicAttentionWorld(t, "claude-01")
		marker := sentinel(t)
		t.Setenv("CLAUDE_CODE_SESSION_ID", "cli-lead")

		sha := strings.Repeat("a1", 32)
		secretArg := "SECRET_APPROVAL_WORDS_DO_NOT_RECORD"

		// Preview (--dry-run) keeps 0 rows.
		code, dryEnv := machine(t, "epic", "amend", "approve", "am-7", "--expected-sha256", sha, "--asked", secretArg, "--dry-run")
		if code != 6 || dryEnv.code() != "guard_denied" || dryEnv.Error.Details["reason"] != "operator_only" {
			t.Fatalf("dry-run approve = exit %d %+v", code, dryEnv.Error)
		}
		if !strings.Contains(dryEnv.Error.Hint, "corex epic attention") {
			t.Fatalf("lead hint lacks corex epic attention: %q", dryEnv.Error.Hint)
		}
		if entries, err := s.HubInbox(hub); err != nil || len(entries) != 0 {
			t.Fatalf("dry-run kept rows: %+v err=%v", entries, err)
		}

		// Inline --input dry_run keeps 0 rows.
		code, inlineEnv := machine(t, "epic", "open", "--input", `{"name":"x","cwd":"/tmp","asked":"hi","dry_run":true}`)
		if code != 6 || inlineEnv.code() != "guard_denied" {
			t.Fatalf("inline dry_run epic open = exit %d %+v", code, inlineEnv.Error)
		}
		if entries, err := s.HubInbox(hub); err != nil || len(entries) != 0 {
			t.Fatalf("inline dry_run kept rows: %+v err=%v", entries, err)
		}

		// Live refusal + retry: both exit 6, keep exactly 1 row, zero arguments in body.
		code1, env1 := machine(t, "epic", "amend", "approve", "am-7", "--expected-sha256", sha, "--asked", secretArg)
		code2, env2 := machine(t, "epic", "amend", "approve", "am-7", "--expected-sha256", sha, "--asked", secretArg)
		for i, res := range []struct {
			code int
			env  envelope
		}{{code1, env1}, {code2, env2}} {
			if res.code != 6 || res.env.code() != "guard_denied" || res.env.Error.Details["reason"] != "operator_only" {
				t.Fatalf("call %d = exit %d %+v", i+1, res.code, res.env.Error)
			}
			if !strings.Contains(res.env.Error.Hint, "corex epic attention") {
				t.Fatalf("call %d hint = %q", i+1, res.env.Error.Hint)
			}
		}

		entries, err := s.HubInbox(hub)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 {
			t.Fatalf("want 1 guard_denied row after retry, got %d: %+v", len(entries), entries)
		}
		row := entries[0]
		if row.Kind != store.InboxAttention || row.Subject != "guard_denied" || row.By != "claude-01" || row.Epic != session {
			t.Fatalf("row = %+v", row)
		}
		if !strings.Contains(row.Body, "`corex epic amend approve`") || !strings.Contains(row.Body, "operator_only") {
			t.Fatalf("row body lacks command/reason: %s", row.Body)
		}
		for _, forbidden := range []string{"am-7", sha, secretArg} {
			if strings.Contains(row.Body, forbidden) || strings.Contains(row.DedupeKey, forbidden) {
				t.Fatalf("guard_denied leaked argument %q into row: %+v", forbidden, row)
			}
		}
		if _, err := os.Stat(marker); err == nil {
			t.Fatal("guard_denied refusal touched COREX_REX or COREX_AMQ")
		}
	})

	t.Run("lead GuardHuman captures human_only and delegated (env -i) reasons", func(t *testing.T) {
		s, _, hub := epicAttentionWorld(t, "claude-01")
		marker := sentinel(t)
		dir := t.TempDir()

		// human_only via session var on GuardHuman command `trust grant`.
		t.Setenv("CLAUDE_CODE_SESSION_ID", "cli-lead")
		code, env := machine(t, "trust", "grant", dir)
		if code != 6 || env.code() != "guard_denied" || env.Error.Details["reason"] != "human_only" || !strings.Contains(env.Error.Hint, "corex epic attention") {
			t.Fatalf("human_only trust grant = exit %d %+v", code, env.Error)
		}

		// delegated via pure ancestry (no session var) + ME_LANE=delegated.
		t.Setenv("CLAUDE_CODE_SESSION_ID", "")
		t.Setenv("ME_LANE", "delegated")
		code, env = machine(t, "trust", "grant", dir)
		if code != 6 || env.code() != "guard_denied" || env.Error.Details["reason"] != "delegated" || !strings.Contains(env.Error.Hint, "corex epic attention") {
			t.Fatalf("delegated trust grant = exit %d %+v", code, env.Error)
		}

		entries, err := s.HubInbox(hub)
		if err != nil || len(entries) != 2 {
			t.Fatalf("want 2 guard_denied rows (human_only + delegated), got %+v err=%v", entries, err)
		}
		if !strings.Contains(entries[0].Body, "human_only") || !strings.Contains(entries[1].Body, "delegated") {
			t.Fatalf("unexpected bodies: [0]=%q [1]=%q", entries[0].Body, entries[1].Body)
		}
		for _, row := range entries {
			if strings.Contains(row.Body, dir) {
				t.Fatalf("guard_denied leaked directory arg %q: %s", dir, row.Body)
			}
		}
		if _, err := os.Stat(marker); err == nil {
			t.Fatal("GuardHuman refusal touched COREX_REX or COREX_AMQ")
		}
	})

	t.Run("lead GuardProducer hub notify keeps one guard_denied row, ME_LANE=delegated notwithstanding", func(t *testing.T) {
		s, _, hub := epicAttentionWorld(t, "claude-01")
		marker := sentinel(t)
		t.Setenv("CLAUDE_CODE_SESSION_ID", "cli-lead")
		code, env := machine(t, "hub", "notify", "--ref", "inbox:1", "--event-id", "e-lead", "--summary", "SECRET_SUMMARY")
		if code != 6 || env.code() != "guard_denied" || env.Error.Details["reason"] != "human_only" || !strings.Contains(env.Error.Hint, "corex epic attention") {
			t.Fatalf("lead hub notify = exit %d %+v", code, env.Error)
		}
		// Its session variable unset, the lead's process tree still refuses it.
		t.Setenv("CLAUDE_CODE_SESSION_ID", "")
		t.Setenv("ME_LANE", "delegated")
		code, env = machine(t, "hub", "notify", "--ref", "inbox:1", "--event-id", "e-lead", "--summary", "SECRET_SUMMARY")
		if code != 6 || env.code() != "guard_denied" || env.Error.Details["reason"] != "human_only" {
			t.Fatalf("lead hub notify with ME_LANE=delegated = exit %d %+v", code, env.Error)
		}
		entries, err := s.HubInbox(hub)
		if err != nil || len(entries) != 1 {
			t.Fatalf("want 1 guard_denied row, got %+v err=%v", entries, err)
		}
		if row := entries[0]; row.Subject != "guard_denied" || !strings.Contains(row.Body, "`corex hub notify`") || strings.Contains(row.Body, "SECRET_SUMMARY") {
			t.Fatalf("row = %+v", row)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Fatal("GuardProducer refusal touched COREX_REX or COREX_AMQ")
		}
	})

	t.Run("lead epic show and epic grant keep no guard_denied row", func(t *testing.T) {
		s, session, hub := epicAttentionWorld(t, "claude-01")
		if _, err := s.PutGrant(store.Grant{SessionID: session, RelayedBy: "claude-09", RelayedRole: "personal", Asked: "run goal"}); err != nil {
			t.Fatal(err)
		}
		t.Setenv("CLAUDE_CODE_SESSION_ID", "cli-lead")

		code, env := machine(t, "epic", "show", session)
		if code == 6 || env.code() == "guard_denied" {
			t.Fatalf("lead epic show hit guard: exit %d %+v", code, env.Error)
		}
		code, env = machine(t, "epic", "grant")
		if code != 0 || !env.OK {
			t.Fatalf("lead epic grant failed: exit %d %+v", code, env.Error)
		}
		if entries, err := s.HubInbox(hub); err != nil || len(entries) != 0 {
			t.Fatalf("lead epic show/grant kept rows: %+v err=%v", entries, err)
		}
	})

	t.Run("member epic show exits 6 without duplicated hint and trust grant adds tell-lead hint", func(t *testing.T) {
		s, session, hub := epicAttentionWorld(t, "codex-02")
		if _, err := s.PutGrant(store.Grant{SessionID: session, RelayedBy: "claude-09", RelayedRole: "personal", Asked: "run goal"}); err != nil {
			t.Fatal(err)
		}
		marker := sentinel(t)
		t.Setenv("CODEX_THREAD_ID", "cli-member")

		// A council member or reviewer runs under its Epic's grant, and
		// reads it (live: codex-02, an architect, was refused).
		if code, env := machine(t, "epic", "grant"); code != 0 || !env.OK {
			t.Fatalf("member epic grant = exit %d %+v", code, env.Error)
		}
		if code, env := machine(t, "epic", "grant", "session:01a1eac4-0000-7000-8000-000000000002"); code == 0 || env.code() == "guard_denied" || !strings.Contains(env.Error.Message, "only a personal agent reads the grant of another session") {
			t.Fatalf("member epic grant of another Epic = exit %d %+v", code, env.Error)
		}

		code, env := machine(t, "epic", "show", session)
		if code != 6 || env.code() != "guard_denied" || env.Error.Details["reason"] != "operator_only" {
			t.Fatalf("member epic show = exit %d %+v", code, env.Error)
		}
		if !strings.Contains(env.Error.Hint, "asks its lead instead") || strings.Contains(env.Error.Hint, "tell your Epic's lead") {
			t.Fatalf("member epic show hint duplicated or missing lead pointer: %q", env.Error.Hint)
		}

		code, hEnv := machine(t, "trust", "grant", t.TempDir())
		if code != 6 || hEnv.code() != "guard_denied" || hEnv.Error.Details["reason"] != "human_only" {
			t.Fatalf("member trust grant = exit %d %+v", code, hEnv.Error)
		}
		if !strings.Contains(hEnv.Error.Hint, "tell your Epic's lead") {
			t.Fatalf("member human_only hint lacks tell your Epic's lead: %q", hEnv.Error.Hint)
		}

		// Only the refused change (trust grant) wakes the Hub; the refused
		// read (epic show) is answered to the member alone.
		entries, err := s.HubInbox(hub)
		if err != nil || len(entries) != 1 || entries[0].Subject != "guard_denied" || entries[0].By != "codex-02" || !strings.Contains(entries[0].Body, "`corex trust grant`") {
			t.Fatalf("member inbox rows = %+v err=%v", entries, err)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Fatal("member refusal touched COREX_REX or COREX_AMQ")
		}
	})

	t.Run("hub-less Epic lead refusal keeps original hint unchanged", func(t *testing.T) {
		s, session, _ := epicAttentionWorld(t, "claude-01")
		marker := sentinel(t)
		t.Setenv("CLAUDE_CODE_SESSION_ID", "cli-lead")
		if err := s.PutEpicLifecycle(store.EpicLifecycle{
			SessionID: session, Server: "unix:///t.sock", State: store.EpicOpened,
		}); err != nil {
			t.Fatal(err)
		}
		links, err := s.Links()
		if err != nil {
			t.Fatal(err)
		}
		for _, l := range links {
			if _, err := s.DeleteLink(l); err != nil {
				t.Fatal(err)
			}
		}
		sha := strings.Repeat("c3", 32)
		code, env := machine(t, "epic", "amend", "approve", "am-7", "--expected-sha256", sha, "--asked", "ok")
		if code != 6 || env.code() != "guard_denied" || env.Error.Details["reason"] != "operator_only" {
			t.Fatalf("hub-less approve = exit %d %+v", code, env.Error)
		}
		if strings.Contains(env.Error.Hint, "corex epic attention") {
			t.Fatalf("hub-less lead hint unexpectedly pointed to epic attention: %q", env.Error.Hint)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Fatal("hub-less refusal touched COREX_REX or COREX_AMQ")
		}
	})

	t.Run("corrupt inbox keeps refusal response identical with no warnings", func(t *testing.T) {
		_, _, _ = epicAttentionWorld(t, "claude-01")
		sentinel(t)
		t.Setenv("CLAUDE_CODE_SESSION_ID", "cli-lead")
		sha := strings.Repeat("b2", 32)
		codeOK, envOK := machine(t, "epic", "amend", "approve", "am-1", "--expected-sha256", sha, "--asked", "ok")

		sBad, _, badHub := epicAttentionWorld(t, "claude-01")
		sentinel(t)
		t.Setenv("CLAUDE_CODE_SESSION_ID", "cli-lead")
		inboxPath := sBad.P.HubInboxPath(badHub)
		if err := os.MkdirAll(filepath.Dir(inboxPath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(inboxPath, []byte("{corrupt\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		codeBad, envBad := machine(t, "epic", "amend", "approve", "am-1", "--expected-sha256", sha, "--asked", "ok")
		if codeBad != codeOK || envBad.code() != envOK.code() || envBad.Error.Message != envOK.Error.Message || envBad.Error.Hint != envOK.Error.Hint || len(envBad.Warnings) != 0 {
			t.Fatalf("corrupt inbox changed refusal:\nOK =exit %d %+v warnings=%v\nBAD=exit %d %+v warnings=%v",
				codeOK, envOK.Error, envOK.Warnings, codeBad, envBad.Error, envBad.Warnings)
		}
	})
}

// A refusal whose --input is still unread (stdin or @FILE) may be a dry
// run: the guard refuses before reading it, so the owner's inbox keeps no
// guard_denied row for it, a live call so expressed included (the trade-off:
// it is refused as ever, only not recorded). Inline JSON is read as before.
func TestCLIGuardDeniedUnreadInputKeepsNoRow(t *testing.T) {
	s, _, hub := epicAttentionWorld(t, "claude-01")
	stub := filepath.Join(t.TempDir(), "stub")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COREX_REX", stub)
	t.Setenv("COREX_AMQ", stub)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "cli-lead")
	sha := strings.Repeat("a1", 32)
	obj := `{"am":"am-7","expected-sha256":"` + sha + `","asked":"yes","dry-run":true}`
	file := filepath.Join(t.TempDir(), "in.json")
	if err := os.WriteFile(file, []byte(obj), 0o600); err != nil {
		t.Fatal(err)
	}
	rows := func(what string, want int) {
		t.Helper()
		if entries, err := s.HubInbox(hub); err != nil || len(entries) != want {
			t.Fatalf("%s: %d rows %v, want %d", what, len(entries), err, want)
		}
	}
	for _, c := range []struct {
		name, stdin string
		args        []string
	}{
		{"stdin", obj, []string{"epic", "amend", "approve", "--input", "-"}},
		{"@FILE", "", []string{"epic", "amend", "approve", "--input", "@" + file}},
		{"live stdin", strings.Replace(obj, `,"dry-run":true`, "", 1), []string{"epic", "amend", "approve", "--input", "-"}},
	} {
		r := invoke(t, c.stdin, c.args...)
		if env := decode(t, c.args, r); r.code != 6 || env.code() != "guard_denied" {
			t.Fatalf("%s: exit %d %+v", c.name, r.code, env.Error)
		}
		rows(c.name, 0)
	}
	// A live refusal named on the command line is still recorded.
	if code, env := machine(t, "epic", "amend", "approve", "am-7", "--expected-sha256", sha, "--asked", "yes"); code != 6 || env.code() != "guard_denied" {
		t.Fatalf("live: exit %d %+v", code, env.Error)
	}
	rows("live", 1)
}
