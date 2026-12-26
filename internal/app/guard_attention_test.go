package app

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// A verified live Epic lead refused by a guard gets the lead attention hint
// without changing exit code, error code, or reason, and keeps one guard_denied
// row per (session, handle, command, reason, latest external input) with no
// arguments and no ring. A verified Epic member gets the tell-your-lead hint.
// Pure process-ancestry callers (env -i) are verified too; preview calls keep
// nothing; external inputs (not hand-backs) advance the dedupe epoch.
func TestRecordGuardDeniedLeadAndMemberDedupeAndHint(t *testing.T) {
	e, key, hub := leadAttentionWorld(t)
	ctx := context.Background()
	hubKey := core.NewHubKey(fakeServer, hub)
	leadEnv := envOf("CLAUDE_CODE_SESSION_ID", "s-lead")

	baseErr := fault.New(fault.GuardDenied, "%s: claude-01 is implementer", ErrRefused).
		WithCause(ErrRefused).With("reason", GuardOperatorOnly).
		WithHint("an amendment is approved by the user's attended personal agent")

	// Preview call updates hint for verified lead but keeps 0 rows.
	prev := e.recordGuardDenied(ctx, "epic amend approve", true, leadEnv, baseErr)
	if prev.Code != fault.GuardDenied || prev.Details["reason"] != GuardOperatorOnly || prev.Message != baseErr.Message {
		t.Fatalf("preview modified refusal contract: %+v", prev)
	}
	if !strings.Contains(prev.Hint, "corex epic attention") {
		t.Fatalf("lead preview hint lacks corex epic attention: %q", prev.Hint)
	}
	if rows, rings := attentionRows(t, e, hub); len(rows) != 0 || rings != 0 {
		t.Fatalf("preview kept/rang: rows=%+v rings=%d", rows, rings)
	}

	// Non-preview call keeps 1 guard_denied row and 0 rings (store-only).
	got := e.recordGuardDenied(ctx, "epic amend approve", false, leadEnv, baseErr)
	if got.Code != fault.GuardDenied || got.Details["reason"] != GuardOperatorOnly || !strings.Contains(got.Hint, "corex epic attention") {
		t.Fatalf("lead refusal = %+v", got)
	}
	// Original fault must not have been mutated in place.
	if strings.Contains(baseErr.Hint, "corex epic attention") {
		t.Fatalf("baseErr mutated in place: %q", baseErr.Hint)
	}

	// Retry of the exact same command/reason dedupes to the same single row.
	_ = e.recordGuardDenied(ctx, "epic amend approve", false, leadEnv, baseErr)
	rows, rings := attentionRows(t, e, hub)
	if len(rows) != 1 || rings != 0 {
		t.Fatalf("after retry: %d rows, %d rings; want 1 and 0", len(rows), rings)
	}
	row := rows[0]
	if row.Kind != store.InboxAttention || row.Subject != attentionGuardDenied || row.By != "claude-01" || row.Epic != key.SessionID || row.GrantRevision != 1 {
		t.Fatalf("row metadata = %+v", row)
	}
	for _, want := range []string{"claude-01", "lead of Epic " + key.SessionID, "operator_only", "`corex epic amend approve`", "grant r1"} {
		if !strings.Contains(row.Body, want) {
			t.Errorf("row body missing %q:\n%s", want, row.Body)
		}
	}

	// A hand-back does NOT advance external input, so retrying still dedupes.
	// RecordHandBackWith itself rings the personal agent once for the hand-back;
	// record that baseline ring count so we verify guard_denied adds 0 rings.
	if _, _, err := e.RecordHandBackWith(ctx, Location{Block: "block:lead"}, HandBackRequest{Body: "handback 1"}); err != nil {
		t.Fatal(err)
	}
	_, ringsAfterHandBack := attentionRows(t, e, hub)
	_ = e.recordGuardDenied(ctx, "epic amend approve", false, leadEnv, baseErr)
	if rows, rings := attentionRows(t, e, hub); len(rows) != 1 || rings != ringsAfterHandBack {
		t.Fatalf("hand-back advanced guard_denied epoch or rang: %d rows, %d rings (baseline %d)", len(rows), rings, ringsAfterHandBack)
	}

	// Pure process-ancestry call (`env -i`) under the live lead is still verified
	// and keeps a row for a different command (`trust grant`, `human_only`).
	humanErr := fault.New(fault.GuardDenied, "%s: human only", ErrRefused).
		WithCause(ErrRefused).With("reason", GuardHumanOnly).WithHint("user only")
	gotEnvI := e.recordGuardDenied(ctx, "trust grant", false, envOf(), humanErr)
	if !strings.Contains(gotEnvI.Hint, "corex epic attention") {
		t.Fatalf("env -i lead hint = %q", gotEnvI.Hint)
	}
	if rows, rings := attentionRows(t, e, hub); len(rows) != 2 || rings != ringsAfterHandBack {
		t.Fatalf("after trust grant env -i: %d rows, %d rings; want 2 and %d", len(rows), rings, ringsAfterHandBack)
	}

	// External input (operator row) advances the epoch -> retrying epic amend approve keeps a new row.
	if _, _, err := e.Store.AppendHubInbox(ctx, hub, store.HubInboxEntry{
		Epic: key.SessionID, HubKey: hubKey, Kind: store.InboxOperator,
		By: "claude-09", Body: "continue", DedupeKey: "operator:ext-1",
	}, e.Now()); err != nil {
		t.Fatal(err)
	}
	_ = e.recordGuardDenied(ctx, "epic amend approve", false, leadEnv, baseErr)
	if rows, _ := attentionRows(t, e, hub); len(rows) != 3 {
		t.Fatalf("after external input: got %d rows, want 3", len(rows))
	}

	// Verified live Epic member (reviewer) gets the tell-your-lead hint and keeps 1 row.
	// Give codex-02 its own distinct live PID (separate from claude-01's os.Getpid())
	// so it survives Collect and does not collide with claude-01 in process ancestry.
	memberProc := sbAgent(t)
	add(t, e, seed{
		Handle: "codex-02", Kind: core.Codex, Role: "reviewer", Server: fakeServer,
		BlockID: "block:member", SessionID: key.SessionID, Parent: "claude-01", Depth: 1,
		AgentPID: memberProc.Process.Pid, AgentSessionID: "s-member", AdoptedAt: e.Now(),
	})
	memberEnv := e
	memberEnv.Ancestors = func() ([]proc, error) {
		return []proc{{PID: fakePID + 9001, Name: "corex"}, {PID: fakePID + 9000, Name: "zsh"}, {PID: memberProc.Process.Pid, Name: "codex"}}, nil
	}
	memGot := memberEnv.recordGuardDenied(ctx, "epic show", false, envOf("CODEX_THREAD_ID", "s-member"), baseErr)
	if !strings.Contains(memGot.Hint, "tell your Epic's lead") || strings.Contains(memGot.Hint, "corex epic attention") {
		t.Fatalf("member hint = %q, want tell your Epic's lead", memGot.Hint)
	}
	// When the base hint already tells an Epic agent to ask its lead (operatorRefused),
	// member hint does not repeat it.
	opRef := operatorRefused(GuardOperatorOnly, "codex-02 is reviewer")
	memOp := memberEnv.recordGuardDenied(ctx, "epic close", false, envOf("CODEX_THREAD_ID", "s-member"), opRef)
	if memOp.Hint != opRef.Hint {
		t.Fatalf("member operatorRefused hint duplicated: got %q, want %q", memOp.Hint, opRef.Hint)
	}
	if rows, rings := attentionRows(t, e, hub); len(rows) != 5 || rows[3].By != "codex-02" || rows[4].By != "codex-02" || rings != ringsAfterHandBack {
		t.Fatalf("after member refusal: rows=%+v rings=%d (want %d)", rows, rings, ringsAfterHandBack)
	}
}

// Unverified callers (bare-block, foreign session, nested env/binary, PID reuse,
// personal agent) leave the refusal unchanged and keep nothing. Hub-less,
// fenced (closing.json), and closed Epics keep nothing while preserving the
// verified Epic agent's refusal hint.
func TestRecordGuardDeniedRefusesUnverifiedPersonalHublessAndClosed(t *testing.T) {
	ctx := context.Background()
	leadPID, personalPID := os.Getpid(), os.Getppid()
	baseErr := fault.New(fault.GuardDenied, "%s: denied", ErrRefused).
		WithCause(ErrRefused).With("reason", GuardOperatorOnly).WithHint("base hint")

	t.Run("unverified and personal callers unchanged and keep nothing", func(t *testing.T) {
		e, _, hub := leadAttentionWorld(t)
		cases := []struct {
			name      string
			env       func(string) string
			ancestors []proc
		}{
			{"bare-block outside agent process", envOf("REX_BLOCK", "block:lead"), []proc{{PID: fakePID + 9001, Name: "corex"}, {PID: fakePID + 9000, Name: "zsh"}}},
			{"foreign copied session var", envOf("CLAUDE_CODE_SESSION_ID", "s-lead"), []proc{{PID: fakePID + 9001, Name: "corex"}, {PID: fakePID + 9000, Name: "zsh"}}},
			{"nested unadopted session var", envOf("CLAUDE_CODE_SESSION_ID", "s-lead", "CODEX_THREAD_ID", "nested"), []proc{{PID: fakePID + 9001, Name: "corex"}, {PID: leadPID, Name: "claude"}}},
			{"nested harness binary in ancestry", envOf("CLAUDE_CODE_SESSION_ID", "s-lead"), []proc{{PID: fakePID + 9001, Name: "corex"}, {PID: fakePID + 8001, Name: "codex"}, {PID: leadPID, Name: "claude"}}},
			{"env -i under nested harness binary", envOf(), []proc{{PID: fakePID + 9001, Name: "corex"}, {PID: fakePID + 8001, Name: "codex"}, {PID: leadPID, Name: "claude"}}},
			{"two live agents in ancestry", envOf(), []proc{{PID: fakePID + 9001, Name: "corex"}, {PID: leadPID, Name: "claude"}, {PID: 702, Name: "codex"}}},
			{"personal agent", envOf("CLAUDE_CODE_SESSION_ID", "s-personal"), []proc{{PID: fakePID + 9001, Name: "corex"}, {PID: personalPID, Name: "claude"}}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				ec := e
				anc := tc.ancestors
				ec.Ancestors = func() ([]proc, error) { return anc, nil }
				got := ec.recordGuardDenied(ctx, "epic amend approve", false, tc.env, baseErr)
				if got.Hint != baseErr.Hint {
					t.Fatalf("hint changed for %s: got %q, want %q", tc.name, got.Hint, baseErr.Hint)
				}
			})
		}
		if rows, rings := attentionRows(t, e, hub); len(rows) != 0 || rings != 0 {
			t.Fatalf("unverified callers kept/rang: rows=%+v rings=%d", rows, rings)
		}
	})

	t.Run("PID reuse leaves refusal unchanged and keeps nothing", func(t *testing.T) {
		e, _, hub := leadAttentionWorld(t)
		reacquire(t, e, "claude-01", func(l *store.Lease) {
			l.Incarnation = store.Incarnation{PID: os.Getpid(), StartTime: selfStart(t) - 1}
		})
		got := e.recordGuardDenied(ctx, "epic amend approve", false, envOf(), baseErr)
		if got.Hint != baseErr.Hint {
			t.Fatalf("PID reuse changed hint: %q", got.Hint)
		}
		if rows, rings := attentionRows(t, e, hub); len(rows) != 0 || rings != 0 {
			t.Fatalf("PID reuse kept/rang: rows=%+v rings=%d", rows, rings)
		}
	})

	t.Run("fenced and closed Epics keep nothing", func(t *testing.T) {
		e, key, hub := leadAttentionWorld(t)
		if err := e.Store.MarkClosing(key.SessionID, store.Closing{At: e.Now()}); err != nil {
			t.Fatal(err)
		}
		got := e.recordGuardDenied(ctx, "epic amend approve", false, envOf("CLAUDE_CODE_SESSION_ID", "s-lead"), baseErr)
		if !strings.Contains(got.Hint, "corex epic attention") {
			t.Fatalf("fenced Epic lead hint = %q", got.Hint)
		}
		if rows, rings := attentionRows(t, e, hub); len(rows) != 0 || rings != 0 {
			t.Fatalf("fenced Epic kept/rang: rows=%+v rings=%d", rows, rings)
		}
	})

	t.Run("hub-less Epic leaves refusal hint unchanged and keeps nothing", func(t *testing.T) {
		e, key, _ := leadAttentionWorld(t)
		if err := e.Store.PutEpicLifecycle(store.EpicLifecycle{
			SessionID: key.SessionID, Server: fakeServer, State: store.EpicOpened,
		}); err != nil {
			t.Fatal(err)
		}
		links, _ := e.Store.Links()
		for _, l := range links {
			_, _ = e.Store.DeleteLink(l)
		}
		got := e.recordGuardDenied(ctx, "epic amend approve", false, envOf("CLAUDE_CODE_SESSION_ID", "s-lead"), baseErr)
		if got.Hint != baseErr.Hint {
			t.Fatalf("hub-less Epic lead hint changed: got %q, want %q", got.Hint, baseErr.Hint)
		}
	})
}

// When keeping the guard_denied row fails (corrupt/unwritable inbox), the
// returned refusal is identical to the healthy keep and emits nothing to Diagnostics.
func TestRecordGuardDeniedFailurePreservesIdenticalResponse(t *testing.T) {
	ctx := context.Background()
	leadEnv := envOf("CLAUDE_CODE_SESSION_ID", "s-lead")
	baseErr := fault.New(fault.GuardDenied, "%s: denied", ErrRefused).
		WithCause(ErrRefused).With("reason", GuardOperatorOnly).WithHint("base hint")

	okEnv, _, _ := leadAttentionWorld(t)
	healthy := okEnv.recordGuardDenied(ctx, "epic amend approve", false, leadEnv, baseErr)

	badEnv, _, badHub := leadAttentionWorld(t)
	inboxPath := badEnv.Paths.HubInboxPath(badHub)
	if err := os.MkdirAll(filepath.Dir(inboxPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(inboxPath, []byte("{corrupt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var diag bytes.Buffer
	prevDiag := Diagnostics
	Diagnostics = &diag
	defer func() { Diagnostics = prevDiag }()

	failed := badEnv.recordGuardDenied(ctx, "epic amend approve", false, leadEnv, baseErr)
	if failed.Code != healthy.Code || failed.Message != healthy.Message || failed.Hint != healthy.Hint || failed.Details["reason"] != healthy.Details["reason"] {
		t.Fatalf("failure response differed:\nhealthy=%+v\nfailed =%+v", healthy, failed)
	}
	if diag.Len() != 0 {
		t.Fatalf("guard_denied failure wrote to Diagnostics: %q", diag.String())
	}
}
