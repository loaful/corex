package app

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// envOf is a command environment holding the given name, value pairs.
func envOf(kv ...string) func(string) string {
	m := map[string]string{}
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i]] = kv[i+1]
	}
	return func(k string) string { return m[k] }
}

func TestCallerIsTheSessionsRecord(t *testing.T) {
	const server, stale = "unix:///rec.sock", "block:inherited"
	departed := time.Now().Add(-time.Hour)
	recs := []seed{
		{Handle: "claude-01", Kind: core.Claude, Server: server, BlockID: "block:claude", AgentPID: 101, AgentSessionID: "cl"},
		{Handle: "codex-01", Kind: core.Codex, Server: server, BlockID: "block:codex", AgentPID: 102, AgentSessionID: "cx"},
		{Handle: "pi-01", Kind: core.Pi, Server: server, BlockID: "block:pi", AgentPID: 103, AgentSessionID: "pi"},
		{Handle: "agy-01", Kind: core.Agy, Server: server, BlockID: "block:agy", AgentPID: 104, AgentSessionID: "ag"},
		{Handle: "codex-02", Kind: core.Codex, Server: server, BlockID: "block:gone", AgentPID: 105, AgentSessionID: "cx-gone", DepartedAt: &departed},
	}
	// The command runs in a shell of the Claude session that the Codex agent
	// started (claude-01's process is the nearer ancestor), unless noted.
	nested := []proc{{PID: 1, Name: "corex"}, {PID: 2, Name: "zsh"}, {PID: 101, Name: "claude"}, {PID: 3, Name: "zsh"}, {PID: 102, Name: "codex"}}
	// A command in a harness's tool shell runs under the harness's process.
	under := func(pid int, name string) []proc {
		return []proc{{PID: 1, Name: "corex"}, {PID: 2, Name: "zsh"}, {PID: pid, Name: name}}
	}
	for _, c := range []struct {
		name      string
		env       func(string) string
		ancestors []proc
		want      string // block; "" wants an error
		wantErr   string // in the error
	}{
		{"claude without REX_BLOCK", envOf("CLAUDE_CODE_SESSION_ID", "cl"), under(101, "claude"), "block:claude", ""},
		{"codex without REX_BLOCK", envOf("CODEX_THREAD_ID", "cx"), under(102, "codex"), "block:codex", ""},
		{"pi without REX_BLOCK", envOf("PI_SESSION_ID", "pi"), under(103, "pi"), "block:pi", ""},
		{"agy without REX_BLOCK", envOf("ANTIGRAVITY_CONVERSATION_ID", "ag"), under(104, "agy"), "block:agy", ""},
		{"a session over an inherited REX_BLOCK", envOf("CODEX_THREAD_ID", "cx", "REX_BLOCK", stale), under(102, "codex"), "block:codex", ""},
		{"no session: REX_BLOCK", envOf("REX_BLOCK", stale, "REX_SERVER", server), nil, stale, ""},
		{"no session, no REX_BLOCK", envOf(), nil, "", "inside a Rex terminal pane"},
		{"an unadopted claude -p in an adopted codex's shell", envOf("CODEX_THREAD_ID", "cx", "CLAUDE_CODE_SESSION_ID", "nested", "REX_BLOCK", "block:codex"), nested, "", "claude session (nested) has no AMQ identity"},
		{"an agy subagent", envOf("ANTIGRAVITY_CONVERSATION_ID", "subagent", "REX_BLOCK", "block:agy"), nil, "", "agy session (subagent) has no AMQ identity"},
		{"a departed session", envOf("CODEX_THREAD_ID", "cx-gone", "REX_BLOCK", "block:gone"), nil, "", "has no AMQ identity"},
		{"an adopted agent another adopted agent started", envOf("CODEX_THREAD_ID", "cx", "CLAUDE_CODE_SESSION_ID", "cl"), nested, "block:claude", ""},
		{"the nearer agent is the outer harness's kind", envOf("CODEX_THREAD_ID", "cx", "CLAUDE_CODE_SESSION_ID", "cl"),
			[]proc{{PID: 1, Name: "corex"}, {PID: 2, Name: "zsh"}, {PID: 102, Name: "codex"}, {PID: 101, Name: "claude"}}, "block:codex", ""},
		{"several sessions, none an ancestor", envOf("CODEX_THREAD_ID", "cx", "PI_SESSION_ID", "pi"), nested[:2], "", "descends from none"},
	} {
		t.Run(c.name, func(t *testing.T) {
			paths := store.Paths{Home: t.TempDir()}
			e := Env{Paths: paths, Store: store.Store{P: paths}, Rex: &fakeTerm{}}
			for _, r := range recs {
				if err := putSeed(e.Store, r); err != nil {
					t.Fatal(err)
				}
			}
			e.Ancestors = func() ([]proc, error) { return c.ancestors, nil }
			loc, err := e.Caller(context.Background(), c.env)
			if c.want == "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("Caller = %+v, %v; want an error containing %q", loc, err, c.wantErr)
				}
				return
			}
			if err != nil || loc.Block != c.want {
				t.Fatalf("Caller = %+v, %v; want block %s", loc, err, c.want)
			}
			if c.want != stale && loc.Server != server {
				t.Errorf("server %q: want the record's %q", loc.Server, server)
			}
		})
	}
}

func TestCallerWithNoRexLocationIsNotInRex(t *testing.T) {
	paths := store.Paths{Home: t.TempDir()}
	e := Env{Paths: paths, Store: store.Store{P: paths}, Rex: &fakeTerm{}}
	if _, err := e.Caller(context.Background(), envOf()); !errors.Is(err, ErrNotInRex) {
		t.Errorf("err = %v, want ErrNotInRex", err)
	}
}

func startSleepProc(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	return cmd.Process.Pid
}

func TestCallerRexBlockFallbackEnforcesAncestry(t *testing.T) {
	const (
		localSrv      = "unix:///local.sock"
		remoteSrv     = "tcp://remote.example:7070"
		personalBlock = "block:00000000-0000-0000-0000-000000000001"
		workerBlock   = "block:00000000-0000-0000-0000-000000000002"
		remoteBlock   = "block:00000000-0000-0000-0000-000000000003"
		plainBlock    = "block:00000000-0000-0000-0000-000000000099"
	)

	personalPID := startSleepProc(t)
	workerPID := startSleepProc(t)
	unrelatedPID := startSleepProc(t)

	setupEnv := func(t *testing.T, ancestors func() ([]proc, error)) Env {
		t.Helper()
		paths := store.Paths{Home: t.TempDir()}
		e := Env{
			Paths:     paths,
			Store:     store.Store{P: paths},
			Rex:       &fakeTerm{},
			FenceDir:  filepath.Join(t.TempDir(), "fence"),
			Ancestors: ancestors,
		}
		for _, r := range []seed{
			{
				Handle:         "claude-personal",
				Kind:           core.Claude,
				Role:           core.PersonalRole,
				Server:         localSrv,
				SessionID:      "session:hub",
				BlockID:        personalBlock,
				AgentPID:       personalPID,
				AgentSessionID: "personal-sess-1",
			},
			{
				Handle:         "codex-worker",
				Kind:           core.Codex,
				Role:           "implementer",
				Unattended:     true,
				Server:         localSrv,
				SessionID:      "session:epic",
				BlockID:        workerBlock,
				AgentPID:       workerPID,
				AgentSessionID: "worker-thread-1",
			},
			{
				Handle:         "claude-remote",
				Kind:           core.Claude,
				Role:           core.PersonalRole,
				Server:         remoteSrv,
				SessionID:      "session:remote",
				BlockID:        remoteBlock,
				AgentPID:       999999,
				AgentSessionID: "remote-sess-1",
			},
		} {
			if err := putSeed(e.Store, r); err != nil {
				t.Fatal(err)
			}
		}
		return e
	}

	under := func(pid int, name string) func() ([]proc, error) {
		return func() ([]proc, error) {
			return []proc{{PID: os.Getpid(), Name: "corex"}, {PID: 999990, Name: "zsh"}, {PID: pid, Name: name}}, nil
		}
	}

	t.Run("worker spoofing personal REX_BLOCK is refused", func(t *testing.T) {
		e := setupEnv(t, under(workerPID, "codex"))
		loc, err := e.Caller(context.Background(), envOf("REX_BLOCK", personalBlock))
		if err == nil {
			t.Fatalf("Caller = %+v, nil; want refusal", loc)
		}
		f := Classify(err)
		if f.Code != fault.PermissionDenied || !errors.Is(err, ErrRefused) {
			t.Fatalf("err = %v (code %s), want permission_denied / ErrRefused", err, f.Code)
		}
		if !strings.Contains(err.Error(), "codex-worker") || !strings.Contains(err.Error(), "claude-personal") {
			t.Errorf("err = %q, want both ancestor and target handles named", err.Error())
		}
	})

	t.Run("worker spoofing empty REX_BLOCK is refused", func(t *testing.T) {
		e := setupEnv(t, under(workerPID, "codex"))
		loc, err := e.Caller(context.Background(), envOf("REX_BLOCK", plainBlock))
		if err == nil {
			t.Fatalf("Caller = %+v, nil; want refusal", loc)
		}
		if f := Classify(err); f.Code != fault.PermissionDenied || !errors.Is(err, ErrRefused) {
			t.Fatalf("err = %v (code %s), want permission_denied / ErrRefused", err, f.Code)
		}
	})

	t.Run("worker control with session var still resolves worker", func(t *testing.T) {
		e := setupEnv(t, under(workerPID, "codex"))
		loc, err := e.Caller(context.Background(), envOf("CODEX_THREAD_ID", "worker-thread-1", "REX_BLOCK", personalBlock))
		if err != nil || loc.Block != workerBlock || loc.Server != localSrv {
			t.Fatalf("Caller = %+v, %v; want %s on %s", loc, err, workerBlock, localSrv)
		}
	})

	t.Run("worker using its own REX_BLOCK without session var is allowed", func(t *testing.T) {
		e := setupEnv(t, under(workerPID, "codex"))
		loc, err := e.Caller(context.Background(), envOf("REX_BLOCK", workerBlock))
		if err != nil || loc.Block != workerBlock || loc.Server != localSrv {
			t.Fatalf("Caller = %+v, %v; want %s on %s", loc, err, workerBlock, localSrv)
		}
	})

	t.Run("unrelated process spoofing live local agent REX_BLOCK is refused", func(t *testing.T) {
		e := setupEnv(t, under(unrelatedPID, "zsh"))
		loc, err := e.Caller(context.Background(), envOf("REX_BLOCK", personalBlock))
		if err == nil {
			t.Fatalf("Caller = %+v, nil; want refusal", loc)
		}
		var dup *DuplicateSessionError
		if !errors.As(err, &dup) || dup.Handle != "claude-personal" || dup.Block != personalBlock {
			t.Fatalf("err = %v, want *DuplicateSessionError for claude-personal in %s", err, personalBlock)
		}
		if f := Classify(err); f.Code != fault.NoIdentity {
			t.Errorf("classified code = %s, want %s", f.Code, fault.NoIdentity)
		}
	})

	t.Run("unrelated process targeting stale local agent lease is refused with StaleLeaseError", func(t *testing.T) {
		dead := exec.Command("true")
		if err := dead.Run(); err != nil {
			t.Fatal(err)
		}
		e := setupEnv(t, under(unrelatedPID, "zsh"))
		const staleBlock = "block:00000000-0000-0000-0000-000000000004"
		if err := putSeed(e.Store, seed{
			Handle:         "claude-stale",
			Kind:           core.Claude,
			Server:         localSrv,
			SessionID:      "session:stale",
			BlockID:        staleBlock,
			AgentPID:       dead.Process.Pid,
			AgentSessionID: "stale-sess-1",
		}); err != nil {
			t.Fatal(err)
		}
		loc, err := e.Caller(context.Background(), envOf("REX_BLOCK", staleBlock))
		if err == nil {
			t.Fatalf("Caller = %+v, nil; want refusal", loc)
		}
		var stale *StaleLeaseError
		if !errors.As(err, &stale) || stale.Handle != "claude-stale" {
			t.Fatalf("err = %v, want *StaleLeaseError for claude-stale", err)
		}
		if f := Classify(err); f.Code != fault.NoIdentity {
			t.Errorf("classified code = %s, want %s", f.Code, fault.NoIdentity)
		}
	})

	t.Run("legitimate non-agent Rex shell fallback is allowed", func(t *testing.T) {
		e := setupEnv(t, under(unrelatedPID, "zsh"))
		loc, err := e.Caller(context.Background(), envOf("REX_BLOCK", plainBlock, "REX_SERVER", localSrv))
		if err != nil || loc.Block != plainBlock || loc.Server != localSrv {
			t.Fatalf("Caller = %+v, %v; want %s on %s", loc, err, plainBlock, localSrv)
		}
	})

	t.Run("empty REX_BLOCK reuses active leases without scanning historical identities", func(t *testing.T) {
		e := setupEnv(t, under(unrelatedPID, "zsh"))
		if err := os.WriteFile(filepath.Join(e.Paths.Home, "identities", "departed-corrupt.json"), []byte("{not-json"), 0o600); err != nil {
			t.Fatal(err)
		}
		loc, err := e.Caller(context.Background(), envOf("REX_BLOCK", plainBlock, "REX_SERVER", localSrv))
		if err != nil || loc.Block != plainBlock || loc.Server != localSrv {
			t.Fatalf("Caller = %+v, %v; want %s on %s without scanning identities/", loc, err, plainBlock, localSrv)
		}
	})

	t.Run("unreadable ancestry fails closed", func(t *testing.T) {
		e := setupEnv(t, func() ([]proc, error) { return nil, errors.New("procfs unavailable") })
		loc, err := e.Caller(context.Background(), envOf("REX_BLOCK", personalBlock))
		if err == nil {
			t.Fatalf("Caller = %+v, nil; want fail-closed error", loc)
		}
		if f := Classify(err); f.Code != fault.NoIdentity {
			t.Fatalf("classified code = %s (%v), want %s", f.Code, err, fault.NoIdentity)
		}
	})

	t.Run("ancestry reaching maxAncestors fails closed", func(t *testing.T) {
		deep := make([]proc, maxAncestors)
		for i := range deep {
			deep[i] = proc{PID: 50000 + i, Name: "sh"}
		}
		e := setupEnv(t, func() ([]proc, error) { return deep, nil })
		loc, err := e.Caller(context.Background(), envOf("REX_BLOCK", personalBlock))
		if err == nil {
			t.Fatalf("Caller = %+v, nil; want fail-closed error", loc)
		}
		if f := Classify(err); f.Code != fault.NoIdentity {
			t.Fatalf("classified code = %s (%v), want %s", f.Code, err, fault.NoIdentity)
		}
	})

	t.Run("remote server lease: local worker cannot spoof remote REX_BLOCK", func(t *testing.T) {
		e := setupEnv(t, under(workerPID, "codex"))
		loc, err := e.Caller(context.Background(), envOf("REX_BLOCK", remoteBlock, "REX_SERVER", remoteSrv))
		if err == nil {
			t.Fatalf("Caller = %+v, nil; want refusal", loc)
		}
		if f := Classify(err); f.Code != fault.PermissionDenied || !errors.Is(err, ErrRefused) {
			t.Fatalf("err = %v (code %s), want permission_denied / ErrRefused", err, f.Code)
		}
	})

	t.Run("remote server lease: REX_BLOCK alone never takes it, REX_SERVER or not", func(t *testing.T) {
		e := setupEnv(t, under(unrelatedPID, "zsh"))
		for _, env := range []func(string) string{envOf("REX_BLOCK", remoteBlock), envOf("REX_BLOCK", remoteBlock, "REX_SERVER", remoteSrv)} {
			loc, err := e.Caller(context.Background(), env)
			if f := Classify(err); err == nil || f.Code != fault.NoIdentity || f.Details["reason"] != "unverified_lease" {
				t.Fatalf("Caller = %+v, %v; want no_identity unverified_lease", loc, err)
			}
		}
		// Its harness session variable still names it (the session path).
		loc, err := e.Caller(context.Background(), envOf("CLAUDE_CODE_SESSION_ID", "remote-sess-1", "REX_BLOCK", remoteBlock))
		if err != nil || loc.Block != remoteBlock || loc.Server != remoteSrv {
			t.Fatalf("Caller by session = %+v, %v; want %s on %s", loc, err, remoteBlock, remoteSrv)
		}
	})

	t.Run("a nested harness under the worker, env -i, is not the worker", func(t *testing.T) {
		e := setupEnv(t, func() ([]proc, error) {
			return []proc{{PID: os.Getpid(), Name: "corex"}, {PID: 999990, Name: "zsh"}, {PID: 999991, Name: "claude"}, {PID: 999992, Name: "zsh"}, {PID: workerPID, Name: "codex"}}, nil
		})
		loc, err := e.Caller(context.Background(), envOf("REX_BLOCK", workerBlock))
		if f := Classify(err); err == nil || f.Code != fault.PermissionDenied || f.Details["reason"] != "nested_caller" {
			t.Fatalf("Caller = %+v, %v; want permission_denied nested_caller", loc, err)
		}
		// A same-kind agent the worker started in its tool shell is nested too.
		e.Ancestors = func() ([]proc, error) {
			return []proc{{PID: os.Getpid(), Name: "corex"}, {PID: 999990, Name: "zsh"}, {PID: 999991, Name: "codex"}, {PID: 999992, Name: "zsh"}, {PID: 999993, Name: "codex"}, {PID: workerPID, Name: "node"}}, nil
		}
		if loc, err := e.Caller(context.Background(), envOf("REX_BLOCK", workerBlock)); err == nil || Classify(err).Details["reason"] != "nested_caller" {
			t.Fatalf("Caller under a same-kind nested harness = %+v, %v; want nested_caller", loc, err)
		}
		// The worker's own launcher-hosted binary is the worker's.
		e.Ancestors = func() ([]proc, error) {
			return []proc{{PID: os.Getpid(), Name: "corex"}, {PID: 999990, Name: "zsh"}, {PID: 999993, Name: "codex"}, {PID: workerPID, Name: "node"}}, nil
		}
		if loc, err := e.Caller(context.Background(), envOf("REX_BLOCK", workerBlock)); err != nil || loc.Block != workerBlock {
			t.Fatalf("Caller under the worker's launcher = %+v, %v; want %s", loc, err, workerBlock)
		}
	})
}

func TestCallerRexBlockFallbackEnforcesConsultFence(t *testing.T) {
	const (
		localSrv      = "unix:///local.sock"
		personalBlock = "block:00000000-0000-0000-0000-000000000001"
		consultBlock  = "block:00000000-0000-0000-0000-000000000010"
		plainBlock    = "block:00000000-0000-0000-0000-000000000099"
		receiptID     = "consult-receipt-1"
	)

	personalPID := startSleepProc(t)
	consultPID := startSleepProc(t)
	consultStart, err := processStartTime(consultPID)
	if err != nil {
		t.Fatal(err)
	}
	consultInc := store.Incarnation{PID: consultPID, StartTime: consultStart}

	setupConsultEnv := func(t *testing.T, receipt store.ConsultReceipt, withConsultAgent bool, adopting bool) Env {
		t.Helper()
		paths := store.Paths{Home: t.TempDir()}
		e := Env{
			Paths:    paths,
			Store:    store.Store{P: paths},
			Rex:      &fakeTerm{},
			FenceDir: filepath.Join(t.TempDir(), "fence"),
			Ancestors: func() ([]proc, error) {
				return []proc{{PID: os.Getpid(), Name: "corex"}, {PID: 999990, Name: "zsh"}, {PID: consultPID, Name: "codex"}}, nil
			},
		}
		if err := e.registerFence(receipt.ID, consultInc); err != nil {
			t.Fatal(err)
		}
		if err := e.Store.PutConsult(receipt); err != nil {
			t.Fatal(err)
		}
		if receipt.Handle != "" {
			if err := e.Store.PutConsultHandle(receipt.ID, receipt.Handle); err != nil {
				t.Fatal(err)
			}
		}
		if err := putSeed(e.Store, seed{
			Handle:         "claude-personal",
			Kind:           core.Claude,
			Role:           core.PersonalRole,
			Server:         localSrv,
			SessionID:      "session:hub",
			BlockID:        personalBlock,
			AgentPID:       personalPID,
			AgentSessionID: "personal-sess-1",
		}); err != nil {
			t.Fatal(err)
		}
		if withConsultAgent {
			if err := putSeed(e.Store, seed{
				Handle:         "codex-consult",
				Kind:           core.Codex,
				Role:           core.ConsultantRole,
				Server:         localSrv,
				SessionID:      "session:hub",
				BlockID:        consultBlock,
				AgentPID:       consultPID,
				AgentSessionID: "consult-sess-1",
				Adopting:       adopting,
			}); err != nil {
				t.Fatal(err)
			}
		}
		return e
	}

	adoptedReceipt := store.ConsultReceipt{
		ID:        receiptID,
		Server:    localSrv,
		SessionID: "session:hub",
		Harness:   core.Codex,
		State:     store.ConsultBound,
		Window:    "window:consult",
		Block:     consultBlock,
		Handle:    "codex-consult",
		Process:   consultInc,
		OpenedAt:  time.Now().UTC(),
	}

	t.Run("fenced consultant spoofing personal REX_BLOCK is refused", func(t *testing.T) {
		e := setupConsultEnv(t, adoptedReceipt, true, false)
		loc, err := e.Caller(context.Background(), envOf("REX_BLOCK", personalBlock))
		if err == nil {
			t.Fatalf("Caller = %+v, nil; want consult fence refusal", loc)
		}
		f := Classify(err)
		if f.Code != fault.GuardDenied || f.Details["reason"] != GuardConsult || !errors.Is(err, ErrRefused) {
			t.Fatalf("err = %v (code %s, details %v), want guard_denied/%s", err, f.Code, f.Details, GuardConsult)
		}
	})

	t.Run("fenced consultant spoofing empty REX_BLOCK is refused", func(t *testing.T) {
		e := setupConsultEnv(t, adoptedReceipt, true, false)
		loc, err := e.Caller(context.Background(), envOf("REX_BLOCK", plainBlock))
		if err == nil {
			t.Fatalf("Caller = %+v, nil; want consult fence refusal", loc)
		}
		if f := Classify(err); f.Code != fault.GuardDenied || f.Details["reason"] != GuardConsult {
			t.Fatalf("err = %v (code %s, details %v), want guard_denied/%s", err, f.Code, f.Details, GuardConsult)
		}
	})

	t.Run("fenced consultant after adoption completes is allowed on its own bound block", func(t *testing.T) {
		e := setupConsultEnv(t, adoptedReceipt, true, false)
		loc, err := e.Caller(context.Background(), envOf("REX_BLOCK", consultBlock))
		if err != nil || loc.Block != consultBlock || loc.Server != localSrv {
			t.Fatalf("Caller = %+v, %v; want %s on %s", loc, err, consultBlock, localSrv)
		}
	})

	t.Run("fenced consultant while adopting before receipt handle is recorded is refused", func(t *testing.T) {
		unrecordedReceipt := adoptedReceipt
		unrecordedReceipt.Handle = ""
		e := setupConsultEnv(t, unrecordedReceipt, true, true)
		loc, err := e.Caller(context.Background(), envOf("REX_BLOCK", consultBlock))
		if err == nil {
			t.Fatalf("Caller = %+v, nil; want consult fence refusal", loc)
		}
		if f := Classify(err); f.Code != fault.GuardDenied || f.Details["reason"] != GuardConsult {
			t.Fatalf("err = %v (code %s, details %v), want guard_denied/%s", err, f.Code, f.Details, GuardConsult)
		}
	})

	t.Run("fenced consultant while adopting after receipt handle is recorded is refused", func(t *testing.T) {
		e := setupConsultEnv(t, adoptedReceipt, true, true)
		loc, err := e.Caller(context.Background(), envOf("REX_BLOCK", consultBlock))
		if err == nil {
			t.Fatalf("Caller = %+v, nil; want consult fence refusal", loc)
		}
		if f := Classify(err); f.Code != fault.GuardDenied || f.Details["reason"] != GuardConsult {
			t.Fatalf("err = %v (code %s, details %v), want guard_denied/%s", err, f.Code, f.Details, GuardConsult)
		}
	})

	t.Run("fenced consultant with mismatched receipt handle is refused", func(t *testing.T) {
		mismatchReceipt := adoptedReceipt
		mismatchReceipt.Handle = "codex-other"
		e := setupConsultEnv(t, mismatchReceipt, true, false)
		loc, err := e.Caller(context.Background(), envOf("REX_BLOCK", consultBlock))
		if err == nil {
			t.Fatalf("Caller = %+v, nil; want consult fence refusal", loc)
		}
		if f := Classify(err); f.Code != fault.GuardDenied || f.Details["reason"] != GuardConsult {
			t.Fatalf("err = %v (code %s, details %v), want guard_denied/%s", err, f.Code, f.Details, GuardConsult)
		}
	})

	t.Run("fenced consultant with closed receipt is refused even on its former block", func(t *testing.T) {
		closedReceipt := adoptedReceipt
		closedReceipt.ClosedAt = time.Now().UTC()
		closedReceipt.Closed = store.ConsultClosed
		e := setupConsultEnv(t, closedReceipt, true, false)
		loc, err := e.Caller(context.Background(), envOf("REX_BLOCK", consultBlock))
		if err == nil {
			t.Fatalf("Caller = %+v, nil; want consult fence refusal", loc)
		}
		if f := Classify(err); f.Code != fault.GuardDenied || f.Details["reason"] != GuardConsult {
			t.Fatalf("err = %v (code %s, details %v), want guard_denied/%s", err, f.Code, f.Details, GuardConsult)
		}
	})

	t.Run("fenced consultant before adoption (no live agent in bound block) is refused", func(t *testing.T) {
		preAdoptReceipt := adoptedReceipt
		preAdoptReceipt.Handle = ""
		e := setupConsultEnv(t, preAdoptReceipt, false, false)
		loc, err := e.Caller(context.Background(), envOf("REX_BLOCK", consultBlock))
		if err == nil {
			t.Fatalf("Caller = %+v, nil; want consult fence refusal", loc)
		}
		if f := Classify(err); f.Code != fault.GuardDenied || f.Details["reason"] != GuardConsult {
			t.Fatalf("err = %v (code %s, details %v), want guard_denied/%s", err, f.Code, f.Details, GuardConsult)
		}
	})
}
