package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/app"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/install"
	"github.com/loaful/corex/internal/out"
	"github.com/loaful/corex/internal/rex"
)

func TestRunPreflightAllFailuresAndRemediation(t *testing.T) {
	agents := []install.Agent{
		{Kind: core.Claude, Name: "Claude Code"},
		{Kind: core.Codex, Name: "Codex", HookFile: "/h/.codex/hooks.json"},
	}
	hooks := []codexHooks{{
		File: "/h/.codex/hooks.json",
		Unapproved: []install.CodexHookReview{
			{Key: "/h/.codex/hooks.json:session_start:0:0", Status: install.HookUntrusted},
			{Key: "/h/.codex/hooks.json:stop:0:0", Status: install.HookModified},
		},
	}}
	probes := preflightProbes{
		resolveRex: func() (string, error) { return "", rex.ErrNoBinary },
		resolveAMQ: func() (string, error) { return "/usr/local/bin/amq", nil },
		checkAMQVersion: func(context.Context, string) (string, error) {
			return "0.160.0", amq.ErrAmqTooOld
		},
		codexDaemonState: func(context.Context) (bool, string, error) {
			return true, "pid 4242", nil
		},
	}
	checks := runPreflight(context.Background(), agents, hooks, probes)
	if len(checks) != 4 {
		t.Fatalf("got %d checks, want 4: %+v", len(checks), checks)
	}
	byName := map[string]preflightCheck{}
	for _, ch := range checks {
		byName[ch.Name] = ch
	}
	if ch := byName["rex"]; ch.Status != "fail" || !strings.Contains(ch.Fix, "COREX_REX") {
		t.Errorf("rex check = %+v", ch)
	}
	if ch := byName["amq"]; ch.Status != "fail" || !strings.Contains(ch.Summary, "0.160.0") || !strings.Contains(ch.Fix, "brew update && brew upgrade amq") {
		t.Errorf("amq check = %+v", ch)
	}
	if ch := byName["codex-hooks"]; ch.Status != "fail" || !strings.Contains(ch.Summary, "SessionStart (untrusted)") || !strings.Contains(ch.Summary, "Stop (modified)") || !strings.Contains(ch.Fix, "/hooks") {
		t.Errorf("codex-hooks check = %+v", ch)
	}
	if ch := byName["codex-daemon"]; ch.Status != "fail" || !strings.Contains(ch.Fix, "codex app-server daemon stop") || !strings.Contains(ch.Fix, "codex --no-daemon") {
		t.Errorf("codex-daemon check = %+v", ch)
	}
}

func TestRunPreflightOmitsCodexChecksWithoutCodex(t *testing.T) {
	agents := []install.Agent{{Kind: core.Claude, Name: "Claude Code"}}
	probes := preflightProbes{
		resolveRex:      func() (string, error) { return "/usr/local/bin/rex", nil },
		checkRexServer:  func(context.Context, string) error { return nil },
		resolveAMQ:      func() (string, error) { return "/usr/local/bin/amq", nil },
		checkAMQVersion: func(context.Context, string) (string, error) { return "0.202.0", nil },
	}
	checks := runPreflight(context.Background(), agents, nil, probes)
	if len(checks) != 2 {
		t.Fatalf("got %d checks, want 2: %+v", len(checks), checks)
	}
	for _, ch := range checks {
		if ch.Status != "ok" {
			t.Errorf("check %s status = %q, want ok (%+v)", ch.Name, ch.Status, ch)
		}
	}
}

func TestMatchCodexDaemonPS(t *testing.T) {
	psOut := strings.Join([]string{
		"  100 /usr/bin/zsh",
		"  200 /usr/local/bin/codex app-server daemon status",
		"  300 /usr/local/bin/codex app-server daemon stop",
		"  400 /usr/local/bin/codex --no-daemon",
		"  500 /opt/homebrew/bin/codex app-server daemon run",
	}, "\n")
	running, detail, err := matchCodexDaemonPS(psOut, 999)
	if err != nil || !running || detail != "pid 500" {
		t.Fatalf("got running=%v detail=%q err=%v, want true pid 500 nil", running, detail, err)
	}

	psClean := "100 /usr/bin/zsh\n200 /usr/local/bin/codex --no-daemon\n300 /usr/local/bin/codex app-server daemon status\n"
	running, _, err = matchCodexDaemonPS(psClean, 999)
	if err != nil || running {
		t.Fatalf("got running=%v err=%v, want false nil", running, err)
	}
}

func TestInstallResultTextDryRunZeroHarnessesAndNotes(t *testing.T) {
	t.Run("dry-run banner and no ready-to-start footer", func(t *testing.T) {
		agents := []install.Agent{{Kind: core.Claude, Name: "Claude Code"}}
		items := []install.Item{{
			Agent:  "Claude Code",
			Kind:   "supervisor",
			Path:   "/h/.claude/settings.json",
			State:  "foreign",
			Change: "conflict",
			Note:   "it is set on; --force turns it off",
		}}
		res := installResult{
			Binary: "/usr/local/bin/corex",
			DryRun: true,
			Items:  items,
			Checks: []preflightCheck{{Name: "amq", Status: "fail", Summary: "amq binary not found", Fix: "brew install est7/tap/corex"}},
			Notes:  setupNotesFor(agents, items, true),
			verb:   "setup",
		}
		var buf bytes.Buffer
		if err := res.text(&buf); err != nil {
			t.Fatal(err)
		}
		out := buf.String()
		if !strings.HasPrefix(out, "Dry run: no files were modified.") {
			t.Errorf("missing dry-run banner at top:\n%s", out)
		}
		if !strings.Contains(out, "(it is set on; --force turns it off)") {
			t.Errorf("non-legacy item note was hidden:\n%s", out)
		}
		if !strings.Contains(out, "Preflight checks") || !strings.Contains(out, "fix: brew install est7/tap/corex") {
			t.Errorf("missing preflight checklist:\n%s", out)
		}
		if strings.Contains(out, "Start a new agent session in a Rex terminal to use it.") {
			t.Errorf("dry-run should omit ready-to-start footer:\n%s", out)
		}
	})

	t.Run("zero harnesses prints actionable message and omits footer", func(t *testing.T) {
		res := installResult{
			Binary: "/usr/local/bin/corex",
			Items:  []install.Item{},
			Notes:  setupNotesFor(nil, nil, false),
			verb:   "setup",
		}
		var buf bytes.Buffer
		if err := res.text(&buf); err != nil {
			t.Fatal(err)
		}
		out := buf.String()
		if !strings.Contains(out, "--agent") {
			t.Errorf("zero-harness output should explain --agent:\n%s", out)
		}
		if strings.Contains(out, "Start a new agent session in a Rex terminal to use it.") {
			t.Errorf("zero-harness output should omit ready-to-start footer:\n%s", out)
		}
	})

	t.Run("JSON preserves legacy fields and adds checks", func(t *testing.T) {
		res := installResult{
			Binary: "/usr/local/bin/corex",
			DryRun: true,
			Items:  []install.Item{},
			Checks: []preflightCheck{{Name: "rex", Status: "ok", Summary: "/usr/local/bin/rex"}},
			Notes:  []string{},
		}
		b, err := json.Marshal(res)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"binary", "dry_run", "items", "checks", "notes"} {
			if _, ok := m[key]; !ok {
				t.Errorf("JSON missing %q: %s", key, b)
			}
		}
	})
}

func TestSessionStartErrorNoticeMapping(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want []string
	}{
		{"amq missing", amq.ErrNoBinary, []string{"amq", "0.172.0", "COREX_AMQ"}},
		{"amq too old", amq.ErrAmqTooOld, []string{"amq", "0.172.0", "brew update && brew upgrade amq"}},
		{"rex missing", rex.ErrNoBinary, []string{"rex", "COREX_REX"}},
		{"rex unreachable", rex.ErrUnreachable, []string{"Rex server", "unreachable"}},
		{"shared codex daemon", app.ErrSharedHarness, []string{"codex app-server daemon stop", "codex --no-daemon"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			notice := app.SessionStartErrorNotice(tc.err)
			if notice == "" {
				t.Fatalf("got empty notice for %v", tc.err)
			}
			for _, w := range tc.want {
				if !strings.Contains(notice, w) {
					t.Errorf("notice %q missing %q", notice, w)
				}
			}
		})
	}
	if got := app.SessionStartErrorNotice(errors.New("unrelated")); got != "" {
		t.Errorf("unexpected notice for unrelated error: %q", got)
	}
}

func TestRunHookSurfacesSessionStartNoticeOnly(t *testing.T) {
	dir := t.TempDir()
	clearHarnessSessions(t)
	rexBin := filepath.Join(dir, "rex")
	if err := os.WriteFile(rexBin, []byte("#!/bin/sh\nexit 4\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COREX_HOME", dir)
	t.Setenv("COREX_REX", rexBin)
	t.Setenv("COREX_AMQ", filepath.Join(dir, "nonexistent-amq"))
	t.Setenv("REX_SERVER", "unix:///test.sock")
	t.Setenv("REX_SESSION", "session:1")
	t.Setenv("REX_BLOCK", "block:pane")
	t.Cleanup(func() { app.Diagnostics = os.Stderr })

	// 1. SessionStart with missing amq delivers a notice, exits 0, and writes hooks.log.
	var stdout, stderr bytes.Buffer
	code := runHook([]string{"session-start", "--agent", "codex"}, out.Streams{Stdout: &stdout, Stderr: &stderr}, os.Getenv, strings.NewReader(`{"session_id":"s1"}`))
	if code != 0 {
		t.Fatalf("session-start exited %d, want 0; stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "amq binary not found") {
		t.Errorf("session-start stdout missing diagnostic notice: %q", stdout.String())
	}
	logBytes, err := os.ReadFile(filepath.Join(dir, "logs", "hooks.log"))
	if err != nil || !strings.Contains(string(logBytes), "amq not found") {
		t.Errorf("hooks.log missing error details (err=%v): %q", err, string(logBytes))
	}

	// 2. PostToolUse and Stop must never emit diagnostic notices.
	for _, ev := range []string{"post-tool-use", "stop"} {
		stdout.Reset()
		stderr.Reset()
		code = runHook([]string{ev, "--agent", "codex"}, out.Streams{Stdout: &stdout, Stderr: &stderr}, os.Getenv, strings.NewReader(`{"session_id":"s1"}`))
		if code == 0 {
			t.Errorf("%s exited 0 on missing amq, want non-zero", ev)
		}
		if strings.TrimSpace(stdout.String()) != "" {
			t.Errorf("%s emitted unexpected stdout notice: %q", ev, stdout.String())
		}
	}

	// 3. SessionStart with unreachable Rex delivers a notice and exits 0.
	fakeAMQ := filepath.Join(dir, "amq")
	if err := os.WriteFile(fakeAMQ, []byte("#!/bin/sh\necho 'amq 0.202.0'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COREX_AMQ", fakeAMQ)
	stdout.Reset()
	stderr.Reset()
	code = runHook([]string{"session-start", "--agent", "claude"}, out.Streams{Stdout: &stdout, Stderr: &stderr}, os.Getenv, strings.NewReader(`{"session_id":"s2"}`))
	if code != 0 {
		t.Fatalf("session-start unreachable rex exited %d, want 0; stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "Rex server is unreachable") {
		t.Errorf("session-start stdout missing Rex unreachable notice: %q", stdout.String())
	}
}

func TestPreflightTimeoutBound(t *testing.T) {
	probes := preflightProbes{
		resolveRex: func() (string, error) { return "/usr/local/bin/rex", nil },
		checkRexServer: func(ctx context.Context, _ string) error {
			<-ctx.Done()
			return ctx.Err()
		},
		resolveAMQ: func() (string, error) { return "/usr/local/bin/amq", nil },
		checkAMQVersion: func(ctx context.Context, _ string) (string, error) {
			<-ctx.Done()
			return "", ctx.Err()
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	checks := runPreflight(ctx, nil, nil, probes)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("runPreflight took %v, expected bounded timeout", elapsed)
	}
	for _, ch := range checks {
		if ch.Status != "warn" {
			t.Errorf("timed-out check %s = %+v, want warn", ch.Name, ch)
		}
	}
}

func TestProbeAMQDoesNotReportOKOnFailedProbeStderr(t *testing.T) {
	cases := []struct {
		name   string
		script string
	}{
		{
			name:   "non-zero exit with version on stderr",
			script: "#!/bin/sh\necho 'error: requires amq >= 0.172.0' >&2\nexit 1\n",
		},
		{
			name:   "non-zero exit with --add on stderr",
			script: "#!/bin/sh\necho 'error: unknown flag --add' >&2\nexit 2\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bin := filepath.Join(t.TempDir(), "amq")
			if err := os.WriteFile(bin, []byte(tc.script), 0o700); err != nil {
				t.Fatal(err)
			}
			ch := probeAMQ(context.Background(), preflightProbes{
				resolveAMQ:      func() (string, error) { return bin, nil },
				checkAMQVersion: amq.CheckVersion,
			})
			if ch.Status != "warn" {
				t.Fatalf("probeAMQ = %+v, want status warn", ch)
			}
		})
	}
}
