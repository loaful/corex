package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
)

// Launcher-hosted Codex (`node` launcher -> native `codex` binary -> shell ->
// `corex`) is accepted consistently across Caller, RecordAttention, and
// recordGuardDenied (both session-var and env -i ancestry modes), while nested
// harnesses and shared daemons are refused consistently across all three.
func TestCallerVerifyLauncherHostedAndNestedConsistency(t *testing.T) {
	ctx := context.Background()
	leadPID := os.Getpid()
	baseErr := fault.New(fault.GuardDenied, "%s: denied", ErrRefused).
		WithCause(ErrRefused).With("reason", GuardOperatorOnly).WithHint("base hint")

	setupCodexLead := func(t *testing.T, ancestors []proc) (Env, string) {
		t.Helper()
		e, key, hub := leadAttentionWorld(t)
		if err := unplant(e.Store, "claude-01"); err != nil {
			t.Fatal(err)
		}
		p, ok, err := e.Store.SessionPolicy(key.SessionID)
		if err != nil || !ok {
			t.Fatalf("SessionPolicy: ok=%v err=%v", ok, err)
		}
		p.LeadHandle = "codex-05"
		if err := e.Store.PutSessionPolicy(p); err != nil {
			t.Fatal(err)
		}
		add(t, e, seed{
			Handle: "codex-05", Kind: core.Codex, Role: implementerRole,
			Server: fakeServer, BlockID: "block:codex-lead", SessionID: key.SessionID,
			AgentPID: leadPID, AgentSessionID: "s-codex-lead", AdoptedAt: e.Now(),
		})
		anc := ancestors
		e.Ancestors = func() ([]proc, error) { return anc, nil }
		return e, hub
	}

	for _, lc := range []struct {
		name      string
		ancestors []proc
	}{
		{
			name: "launcher-hosted codex accepted across Caller, RecordAttention, and recordGuardDenied",
			ancestors: []proc{
				{PID: fakePID + 9001, Name: "corex"},
				{PID: fakePID + 9000, Name: "zsh"},
				{PID: fakePID + 8500, Name: "codex"},
				{PID: leadPID, Name: "node", Args: []string{"node", "/opt/homebrew/lib/node_modules/@openai/codex/bin/codex.js"}},
			},
		},
		{
			name: "linux launcher-hosted native codex with verified exe accepted",
			ancestors: []proc{
				{PID: fakePID + 9001, Name: "corex"},
				{PID: fakePID + 9000, Name: "zsh"},
				{PID: fakePID + 8500, Name: "codex", Exe: "/usr/local/lib/node_modules/@openai/codex/vendor/aarch64-unknown-linux-musl/codex/codex", Args: []string{"/usr/local/lib/node_modules/@openai/codex/vendor/aarch64-unknown-linux-musl/codex/codex"}},
				{PID: leadPID, Name: "MainThread", Exe: "/usr/bin/node", Args: []string{"/usr/bin/node", "/usr/local/lib/node_modules/@openai/codex/bin/codex.js"}},
			},
		},
		{
			name: "linux launcher-hosted native codex with deleted exe suffix accepted",
			ancestors: []proc{
				{PID: fakePID + 9001, Name: "corex"},
				{PID: fakePID + 9000, Name: "zsh"},
				{PID: fakePID + 8500, Name: "codex", Exe: "/usr/local/lib/node_modules/@openai/codex/vendor/aarch64-unknown-linux-musl/codex/codex (deleted)", Args: []string{"/usr/local/lib/node_modules/@openai/codex/vendor/aarch64-unknown-linux-musl/codex/codex"}},
				{PID: leadPID, Name: "MainThread", Exe: "/usr/bin/node (deleted)", Args: []string{"/usr/bin/node", "/usr/local/lib/node_modules/@openai/codex/bin/codex.js"}},
			},
		},
	} {
		t.Run(lc.name, func(t *testing.T) {
			e, hub := setupCodexLead(t, lc.ancestors)

			for _, tc := range []struct {
				name string
				env  func(string) string
			}{
				{"REX_BLOCK", envOf("REX_BLOCK", "block:codex-lead")},
				{"session-var", envOf("CODEX_THREAD_ID", "s-codex-lead")},
			} {
				loc, err := e.Caller(ctx, tc.env)
				if err != nil || loc.Block != "block:codex-lead" {
					t.Fatalf("Caller(%s, launcher-hosted codex) = %+v, %v; want block:codex-lead", tc.name, loc, err)
				}
			}
			res, err := e.RecordAttention(ctx, envOf("CODEX_THREAD_ID", "s-codex-lead"), AttentionRequest{Reason: AttentionReasonBlocked})
			if err != nil || !res.Added || res.By != "codex-05" {
				t.Fatalf("RecordAttention(launcher-hosted codex) = %+v, %v; want added by codex-05", res, err)
			}
			for _, tc := range []struct {
				name string
				env  func(string) string
				cmd  string
			}{
				{"session-var", envOf("CODEX_THREAD_ID", "s-codex-lead"), "epic amend"},
				{"env -i ancestry", envOf(), "trust grant"},
			} {
				got := e.recordGuardDenied(ctx, tc.cmd, false, tc.env, baseErr)
				if !strings.Contains(got.Hint, "corex epic attention") {
					t.Fatalf("recordGuardDenied(%s, launcher-hosted codex) hint = %q; want lead attention hint", tc.name, got.Hint)
				}
			}
			if rows, _ := attentionRows(t, e, hub); len(rows) != 3 {
				t.Fatalf("expected 1 manual flare + 2 guard_denied rows, got %d: %+v", len(rows), rows)
			}
		})
	}

	nestedCases := []struct {
		name      string
		ancestors []proc
	}{
		{
			name: "nested same-kind codex in tool shell under launcher-hosted codex",
			ancestors: []proc{
				{PID: fakePID + 9001, Name: "corex"},
				{PID: fakePID + 9000, Name: "zsh"},
				{PID: fakePID + 8600, Name: "codex"},
				{PID: fakePID + 8550, Name: "zsh"},
				{PID: fakePID + 8500, Name: "codex"},
				{PID: leadPID, Name: "node"},
			},
		},
		{
			name: "shared codex daemon under launcher-hosted codex (two codex procs, no shell)",
			ancestors: []proc{
				{PID: fakePID + 9001, Name: "corex"},
				{PID: fakePID + 9000, Name: "sh"},
				{PID: fakePID + 8600, Name: "codex"},
				{PID: fakePID + 8500, Name: "codex"},
				{PID: leadPID, Name: "node"},
			},
		},
		{
			name: "direct nested codex below native codex (no runtime launcher)",
			ancestors: []proc{
				{PID: fakePID + 9001, Name: "corex"},
				{PID: fakePID + 8600, Name: "codex"},
				{PID: leadPID, Name: "codex"},
			},
		},
		{
			name: "nested node-hosted codex below node-hosted codex without shell",
			ancestors: []proc{
				{PID: fakePID + 9001, Name: "corex"},
				{PID: fakePID + 8600, Name: "node", Args: []string{"node", "/opt/homebrew/lib/node_modules/@openai/codex/bin/codex.js"}},
				{PID: leadPID, Name: "node", Args: []string{"node", "/opt/homebrew/lib/node_modules/@openai/codex/bin/codex.js"}},
			},
		},
		{
			name: "macos titled node child below node-hosted codex without shell",
			ancestors: []proc{
				{PID: fakePID + 9001, Name: "corex"},
				{PID: fakePID + 8600, Name: "node", Args: []string{"codex", "", ""}},
				{PID: leadPID, Name: "node", Args: []string{"node", "/opt/homebrew/lib/node_modules/@openai/codex/bin/codex.js"}},
			},
		},
		{
			name: "linux titled node child (comm=codex, exe=node) below node-hosted codex without shell",
			ancestors: []proc{
				{PID: fakePID + 9001, Name: "corex"},
				{PID: fakePID + 8600, Name: "codex", Exe: "/usr/bin/node", Args: []string{"codex"}},
				{PID: leadPID, Name: "MainThread", Exe: "/usr/bin/node", Args: []string{"/usr/bin/node", "/usr/local/lib/node_modules/@openai/codex/bin/codex.js"}},
			},
		},
		{
			name: "linux MainThread titled child below node-hosted codex without shell",
			ancestors: []proc{
				{PID: fakePID + 9001, Name: "corex"},
				{PID: fakePID + 8600, Name: "MainThread", Args: []string{"codex"}},
				{PID: leadPID, Name: "MainThread", Exe: "/usr/bin/node", Args: []string{"/usr/bin/node", "/usr/local/lib/node_modules/@openai/codex/bin/codex.js"}},
			},
		},
		{
			name: "linux titled child with unverified exe (Args present, Exe empty) below node-hosted codex",
			ancestors: []proc{
				{PID: fakePID + 9001, Name: "corex"},
				{PID: fakePID + 8600, Name: "codex", Args: []string{"codex"}},
				{PID: leadPID, Name: "node", Args: []string{"node", "/opt/homebrew/lib/node_modules/@openai/codex/bin/codex.js"}},
			},
		},
		{
			name: "linux child with unreadable exe fails closed below node-hosted codex",
			ancestors: []proc{
				{PID: fakePID + 9001, Name: "corex"},
				{PID: fakePID + 8600, Name: "codex", ExeUnreadable: true, Args: []string{"codex"}},
				{PID: leadPID, Name: "MainThread", Exe: "/usr/bin/node", Args: []string{"/usr/bin/node", "/usr/local/lib/node_modules/@openai/codex/bin/codex.js"}},
			},
		},
		{
			name: "linux non-codex binary spoofing comm and argv[0] fails closed below node-hosted codex",
			ancestors: []proc{
				{PID: fakePID + 9001, Name: "corex"},
				{PID: fakePID + 8600, Name: "codex", Exe: "/usr/bin/python3", Args: []string{"codex"}},
				{PID: leadPID, Name: "MainThread", Exe: "/usr/bin/node", Args: []string{"/usr/bin/node", "/usr/local/lib/node_modules/@openai/codex/bin/codex.js"}},
			},
		},
	}

	for _, tc := range nestedCases {
		t.Run(tc.name, func(t *testing.T) {
			e, hub := setupCodexLead(t, tc.ancestors)

			for _, route := range []struct {
				name string
				env  func(string) string
			}{
				{"REX_BLOCK", envOf("REX_BLOCK", "block:codex-lead")},
				{"session-var", envOf("CODEX_THREAD_ID", "s-codex-lead")},
			} {
				if loc, err := e.Caller(ctx, route.env); err == nil || Classify(err).Details["reason"] != "nested_caller" {
					t.Fatalf("Caller(%s) = %+v, %v; want nested_caller", route.name, loc, err)
				}
			}
			if _, err := e.RecordAttention(ctx, envOf("CODEX_THREAD_ID", "s-codex-lead"), AttentionRequest{Reason: AttentionReasonBlocked}); err == nil {
				t.Fatal("RecordAttention succeeded under nested harness; want nested_caller")
			} else if code, reason := faultReason(err); code != fault.PermissionDenied || reason != "nested_caller" {
				t.Fatalf("RecordAttention = code %q reason %q (%v); want permission_denied nested_caller", code, reason, err)
			}
			for _, env := range []func(string) string{envOf("CODEX_THREAD_ID", "s-codex-lead"), envOf()} {
				got := e.recordGuardDenied(ctx, "epic amend", false, env, baseErr)
				if got.Hint != baseErr.Hint {
					t.Fatalf("recordGuardDenied changed hint under nested harness: %q", got.Hint)
				}
			}
			if rows, rings := attentionRows(t, e, hub); len(rows) != 0 || rings != 0 {
				t.Fatalf("nested harness wrote/rang: rows=%+v rings=%d", rows, rings)
			}
		})
	}

	t.Run("agy never allows a launcher chain", func(t *testing.T) {
		e, key, hub := leadAttentionWorld(t)
		if err := unplant(e.Store, "claude-01"); err != nil {
			t.Fatal(err)
		}
		p, _, _ := e.Store.SessionPolicy(key.SessionID)
		p.LeadHandle = "agy-05"
		if err := e.Store.PutSessionPolicy(p); err != nil {
			t.Fatal(err)
		}
		add(t, e, seed{
			Handle: "agy-05", Kind: core.Agy, Role: implementerRole,
			Server: fakeServer, BlockID: "block:agy-lead", SessionID: key.SessionID,
			AgentPID: leadPID, AgentSessionID: "s-agy-lead", AdoptedAt: e.Now(),
		})
		e.Ancestors = func() ([]proc, error) {
			return []proc{{PID: fakePID + 9001, Name: "corex"}, {PID: fakePID + 8500, Name: "agy"}, {PID: leadPID, Name: "node"}}, nil
		}
		for _, route := range []struct {
			name string
			env  func(string) string
		}{
			{"REX_BLOCK", envOf("REX_BLOCK", "block:agy-lead")},
			{"session-var", envOf("ANTIGRAVITY_CONVERSATION_ID", "s-agy-lead")},
		} {
			if loc, err := e.Caller(ctx, route.env); err == nil || Classify(err).Details["reason"] != "nested_caller" {
				t.Fatalf("Caller(%s, agy under node) = %+v, %v; want nested_caller", route.name, loc, err)
			}
		}
		if _, err := e.RecordAttention(ctx, envOf("ANTIGRAVITY_CONVERSATION_ID", "s-agy-lead"), AttentionRequest{Reason: AttentionReasonBlocked}); err == nil {
			t.Fatal("RecordAttention(agy under node) succeeded; want nested_caller")
		} else if _, reason := faultReason(err); reason != "nested_caller" {
			t.Fatalf("RecordAttention(agy under node) reason = %q (%v); want nested_caller", reason, err)
		}
		if rows, rings := attentionRows(t, e, hub); len(rows) != 0 || rings != 0 {
			t.Fatalf("agy nested wrote/rang: rows=%+v rings=%d", rows, rings)
		}
	})
}

// When corrupt/duplicated state records >1 live agent for the same (kind,
// session), Caller, ResolveOperator, RecordAttention, and recordGuardDenied
// all fail closed consistently.
func TestCallerVerifyAmbiguousSessionFailsClosedEverywhere(t *testing.T) {
	ctx := context.Background()
	e, key, hub := leadAttentionWorld(t)
	leadPID := os.Getpid()
	// Seed a second live agent, then corrupt its on-disk identity so both live
	// agents claim the same Claude session ("s-lead"), bypassing PutIdentity's I1 check.
	add(t, e, seed{
		Handle: "claude-dup", Kind: core.Claude, Role: implementerRole,
		Server: fakeServer, BlockID: "block:dup", SessionID: key.SessionID,
		AgentPID: leadPID, AgentSessionID: "s-dup-tmp", AdoptedAt: e.Now(),
	})
	dupIDPath := filepath.Join(e.Paths.Home, "identities", "claude-dup.json")
	raw, err := os.ReadFile(dupIDPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dupIDPath, []byte(strings.ReplaceAll(string(raw), "s-dup-tmp", "s-lead")), 0o600); err != nil {
		t.Fatal(err)
	}
	leadEnv := envOf("CLAUDE_CODE_SESSION_ID", "s-lead")

	if loc, err := e.Caller(ctx, leadEnv); err == nil || !strings.Contains(err.Error(), "more than one live agent matches") {
		t.Fatalf("Caller(ambiguous) = %+v, %v; want ambiguity error", loc, err)
	}
	if op, err := e.ResolveOperator(leadEnv); err == nil {
		t.Fatalf("ResolveOperator(ambiguous) = %+v, nil; want guard_denied", op)
	} else if f := Classify(err); f.Code != fault.GuardDenied || !strings.Contains(err.Error(), "more than one live agent matches") {
		t.Fatalf("ResolveOperator(ambiguous) = %v (code %s); want guard_denied ambiguity", err, f.Code)
	}
	if _, err := e.RecordAttention(ctx, leadEnv, AttentionRequest{Reason: AttentionReasonBlocked}); err == nil {
		t.Fatal("RecordAttention(ambiguous) succeeded; want ambiguous_caller")
	} else if code, reason := faultReason(err); code != fault.PermissionDenied || reason != "ambiguous_caller" {
		t.Fatalf("RecordAttention(ambiguous) = code %q reason %q (%v); want permission_denied ambiguous_caller", code, reason, err)
	}
	baseErr := fault.New(fault.GuardDenied, "%s: denied", ErrRefused).
		WithCause(ErrRefused).With("reason", GuardOperatorOnly).WithHint("base hint")
	if got := e.recordGuardDenied(ctx, "epic amend", false, leadEnv, baseErr); got.Hint != baseErr.Hint {
		t.Fatalf("recordGuardDenied(ambiguous) changed hint: %q", got.Hint)
	}
	if rows, rings := attentionRows(t, e, hub); len(rows) != 0 || rings != 0 {
		t.Fatalf("ambiguous caller wrote/rang: rows=%+v rings=%d", rows, rings)
	}
}

// Claude Code background jobs fail closed in store-only guard_denied (even
// under env -i ancestry fallback) and in RecordAttention when no Rex client
// reaches the record's server.
func TestCallerVerifyClaudeBackgroundJobFailClosed(t *testing.T) {
	ctx := context.Background()
	e, _, hub := leadAttentionWorld(t)

	claudeDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(claudeDir, "daemon"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(claudeDir, "jobs", "job1"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(claudeDir, "daemon", "roster.json"),
		[]byte(`{"workers":{"job1":{"sessionId":"s-lead"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(claudeDir, "jobs", "job1", "state.json"),
		[]byte(`{"name":"lead-job","state":"working"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	e.ClaudeDir = claudeDir

	baseErr := fault.New(fault.GuardDenied, "%s: denied", ErrRefused).
		WithCause(ErrRefused).With("reason", GuardOperatorOnly).WithHint("base hint")
	// Both session-var and env -i ancestry callers fail closed in recordGuardDenied.
	for _, tc := range []struct {
		name string
		env  func(string) string
	}{
		{"session-var", envOf("CLAUDE_CODE_SESSION_ID", "s-lead")},
		{"env -i ancestry", envOf()},
	} {
		got := e.recordGuardDenied(ctx, "epic amend", false, tc.env, baseErr)
		if got.Hint != baseErr.Hint {
			t.Fatalf("recordGuardDenied(%s, claude background job) changed hint: %q", tc.name, got.Hint)
		}
	}

	// RecordAttention with a store-only Env (no Rex configured) fails closed as
	// foreign_caller; a configured Env missing a client for rec.Server preserves
	// rex_unavailable.
	storeOnly := e
	storeOnly.Rex = nil
	storeOnly.RexOn = nil
	if _, err := storeOnly.RecordAttention(ctx, envOf("CLAUDE_CODE_SESSION_ID", "s-lead"), AttentionRequest{Reason: AttentionReasonBlocked}); err == nil {
		t.Fatal("RecordAttention(claude background job, store-only Env) succeeded; want foreign_caller")
	} else if code, reason := faultReason(err); code != fault.PermissionDenied || reason != "foreign_caller" {
		t.Fatalf("RecordAttention(claude background job, store-only Env) = code %q reason %q (%v); want permission_denied foreign_caller", code, reason, err)
	}
	missingServer := e
	missingServer.RexOn = func(string) Terminal { return nil }
	if _, err := missingServer.RecordAttention(ctx, envOf("CLAUDE_CODE_SESSION_ID", "s-lead"), AttentionRequest{Reason: AttentionReasonBlocked}); err == nil {
		t.Fatal("RecordAttention(claude background job, missing server client) succeeded; want rex_unavailable")
	} else if f := Classify(err); f.Code != fault.RexUnavailable {
		t.Fatalf("RecordAttention(claude background job, missing server client) = code %q (%v); want rex_unavailable", f.Code, err)
	}
	if rows, rings := attentionRows(t, e, hub); len(rows) != 0 || rings != 0 {
		t.Fatalf("claude background job wrote/rang: rows=%+v rings=%d", rows, rings)
	}
}
