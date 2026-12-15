package app

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

func TestGuardRefusedFields(t *testing.T) {
	err := guardRefused(GuardOperatorOnly, "custom hint", "blocked %s (%d)", "worker", 42)

	if err.Code != fault.GuardDenied {
		t.Fatalf("Code = %q, want %q", err.Code, fault.GuardDenied)
	}
	if !errors.Is(err, ErrRefused) {
		t.Fatalf("errors.Is(err, ErrRefused) = false, want true")
	}
	wantMsg := "blocked worker (42)"
	if err.Message != wantMsg {
		t.Fatalf("Message = %q, want %q", err.Message, wantMsg)
	}
	if strings.Contains(err.Message, ErrRefused.Error()) {
		t.Fatalf("Message = %q should not contain %q", err.Message, ErrRefused.Error())
	}
	if err.Details["reason"] != GuardOperatorOnly {
		t.Fatalf("Details[reason] = %v, want %q", err.Details["reason"], GuardOperatorOnly)
	}
	if err.Hint != "custom hint" {
		t.Fatalf("Hint = %q, want %q", err.Hint, "custom hint")
	}
}

func TestGuardEnvMissingStateRefusals(t *testing.T) {
	origFenceRoot := FenceRoot
	FenceRoot = t.TempDir()
	t.Cleanup(func() { FenceRoot = origFenceRoot })

	t.Setenv("COREX_HOME", "")
	t.Setenv("HOME", "")

	noEnv := func(string) string { return "" }
	cases := []struct {
		name       string
		run        func() error
		wantReason string
		wantHint   string
	}{
		{
			name: "guardEnv",
			run: func() error {
				_, err := guardEnv(GuardHumanOnly, humanGuardHint)
				return err
			},
			wantReason: GuardHumanOnly,
			wantHint:   humanGuardHint,
		},
		{
			name:       "HumanGate",
			run:        func() error { return HumanGate(noEnv) },
			wantReason: GuardHumanOnly,
			wantHint:   humanGuardHint,
		},
		{
			name:       "ProducerGate",
			run:        func() error { return ProducerGate(noEnv) },
			wantReason: GuardHumanOnly,
			wantHint:   producerOwner.hint,
		},
		{
			name:       "OperatorGate",
			run:        func() error { return OperatorGate(noEnv, false) },
			wantReason: GuardOperatorOnly,
			wantHint:   operatorGuardHint,
		},
		{
			name:       "ApproverGate",
			run:        func() error { return ApproverGate(noEnv) },
			wantReason: GuardHumanOnly,
			wantHint:   humanGuardHint,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.run()
			if err == nil {
				t.Fatalf("got nil error, want guard_denied")
			}
			if !errors.Is(err, ErrRefused) {
				t.Fatalf("errors.Is(%v, ErrRefused) = false, want true", err)
			}
			f, ok := fault.As(err)
			if !ok {
				t.Fatalf("error %T is not *fault.Error", err)
			}
			if f.Code != fault.GuardDenied {
				t.Fatalf("Code = %q, want %q", f.Code, fault.GuardDenied)
			}
			if f.Details["reason"] != tc.wantReason {
				t.Fatalf("Details[reason] = %v, want %q", f.Details["reason"], tc.wantReason)
			}
			if f.Hint != tc.wantHint {
				t.Fatalf("Hint = %q, want %q", f.Hint, tc.wantHint)
			}
			if !strings.Contains(f.Message, "the adapter's state cannot be found") {
				t.Fatalf("Message = %q, want missing state message", f.Message)
			}
		})
	}
}

func TestGuardEnvConsultFencePrecedence(t *testing.T) {
	origFenceRoot := FenceRoot
	FenceRoot = t.TempDir()
	t.Cleanup(func() { FenceRoot = origFenceRoot })

	pid := os.Getpid()
	st, err := processStartTime(pid)
	if err != nil {
		t.Fatalf("processStartTime(%d): %v", pid, err)
	}
	if err := (Env{}).registerFence("consult-guard-test", store.Incarnation{PID: pid, StartTime: st}); err != nil {
		t.Fatalf("registerFence: %v", err)
	}

	// Even with missing state (COREX_HOME and HOME unset), consult fencing
	// runs first and refuses with GuardConsult.
	t.Setenv("COREX_HOME", "")
	t.Setenv("HOME", "")

	noEnv := func(string) string { return "" }
	cases := []struct {
		name     string
		run      func() error
		wantHint string
	}{
		{"guardEnv", func() error { _, err := guardEnv(GuardHumanOnly, humanGuardHint); return err }, ""},
		{"HumanGate", func() error { return HumanGate(noEnv) }, ""},
		{"ProducerGate", func() error { return ProducerGate(noEnv) }, producerOwner.hint},
		{"OperatorGate", func() error { return OperatorGate(noEnv, false) }, ""},
		{"ApproverGate", func() error { return ApproverGate(noEnv) }, ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.run()
			if err == nil {
				t.Fatalf("got nil error, want guard_denied %s", GuardConsult)
			}
			if !errors.Is(err, ErrRefused) {
				t.Fatalf("errors.Is(%v, ErrRefused) = false, want true", err)
			}
			f, ok := fault.As(err)
			if !ok {
				t.Fatalf("error %T is not *fault.Error", err)
			}
			if f.Code != fault.GuardDenied {
				t.Fatalf("Code = %q, want %q", f.Code, fault.GuardDenied)
			}
			if f.Details["reason"] != GuardConsult {
				t.Fatalf("Details[reason] = %v, want %q", f.Details["reason"], GuardConsult)
			}
			if tc.wantHint != "" && f.Hint != tc.wantHint {
				t.Fatalf("Hint = %q, want %q", f.Hint, tc.wantHint)
			}
		})
	}
}

func TestGuardEnvPopulatesMinimalEnv(t *testing.T) {
	origFenceRoot := FenceRoot
	FenceRoot = t.TempDir()
	t.Cleanup(func() { FenceRoot = origFenceRoot })

	stateDir := t.TempDir()
	claudeDir := filepath.Join(t.TempDir(), "claude-cfg")
	t.Setenv("COREX_HOME", stateDir)
	t.Setenv("CLAUDE_CONFIG_DIR", claudeDir)

	e, err := guardEnv(GuardHumanOnly, humanGuardHint)
	if err != nil {
		t.Fatalf("guardEnv: %v", err)
	}
	if e.Paths.Home != stateDir {
		t.Fatalf("Paths.Home = %q, want %q", e.Paths.Home, stateDir)
	}
	if e.Store.P.Home != stateDir {
		t.Fatalf("Store.P.Home = %q, want %q", e.Store.P.Home, stateDir)
	}
	if e.Now == nil || e.Getenv == nil || e.LookPath == nil {
		t.Fatalf("expected Now, Getenv, and LookPath to be populated")
	}
	if e.ClaudeDir != claudeDir {
		t.Fatalf("ClaudeDir = %q, want %q", e.ClaudeDir, claudeDir)
	}
}
