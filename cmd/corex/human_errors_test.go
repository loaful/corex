package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/app"
	"github.com/loaful/corex/internal/cli"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/out"
	"github.com/loaful/corex/internal/store"
)

const (
	testBlockID   = "block:01a1eac4-f234-7985-8bef-2ea92c753265"
	testSessionID = "session:01a1eac4-f222-7d79-9291-9a8a86d39ec3"
)

func writeFakeScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	return p
}

func assertHumanDiag(t *testing.T, stderr string, wantSubstrings ...string) {
	t.Helper()
	for _, want := range wantSubstrings {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr missing %q\nfull stderr:\n%s", want, stderr)
		}
	}
}

func TestHumanModePanicRedactsMessageAndShowsCrashDumpHint(t *testing.T) {
	isolate(t)
	var o, e bytes.Buffer
	c := &cli.Ctx{
		Getenv: os.Getenv,
		Out:    out.Printer{Streams: out.Streams{Stdout: &o, Stderr: &e}, Mode: out.Human, Verb: "agent list"},
	}
	code := protect(c, func() int { panic(errors.New("boom token=s3cret")) })
	if code != 1 {
		t.Fatalf("exit = %d, want 1", code)
	}
	if o.Len() != 0 {
		t.Fatalf("stdout = %q, want empty", o.String())
	}
	stderr := e.String()
	if strings.Contains(stderr, "s3cret") {
		t.Fatalf("stderr leaked unredacted secret:\n%s", stderr)
	}
	assertHumanDiag(t, stderr,
		"corex: corex crashed: boom token=<redacted>",
		"corex: crash_dump: ",
		"corex: hint: ",
	)
}

func TestHumanModeEpicAmendApproveWithoutAskedEmitsHintAndNext(t *testing.T) {
	home := isolate(t)
	stubTools(t)
	s := store.Store{P: store.Paths{Home: filepath.Join(home, "state")}}
	if err := putAgent(s, testAgent{
		Handle:         "claude-01",
		Kind:           core.Claude,
		Role:           core.PersonalRole,
		Server:         "unix:///test.sock",
		BlockID:        "block:p1",
		SessionID:      "session:hub-1",
		WindowID:       "window:1",
		AgentPID:       os.Getpid(),
		AgentSessionID: "sess-personal-1",
		AdoptedAt:      time.Now().UTC(),
		FirstAdoptedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REX_SERVER", "unix:///test.sock")
	t.Setenv("REX_SESSION", "session:hub-1")
	t.Setenv("REX_BLOCK", "block:p1")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "sess-personal-1")

	sha := strings.Repeat("a", 64)
	r := invoke(t, "", "epic", "amend", "approve", "am-7", "--expected-sha256", sha, "--text")
	if r.code != 2 {
		t.Fatalf("exit = %d, want 2; stderr=%s", r.code, r.stderr)
	}
	assertHumanDiag(t, r.stderr,
		"corex: reason: asked_required",
		"corex: hint: ",
		"corex: next: corex epic amend approve am-7 --expected-sha256 "+sha+" --asked \"<the user's words>\"",
	)
}

func TestHumanModeConsultOpenMultiHubConflictListsCandidatesAndHint(t *testing.T) {
	home := isolate(t)
	asTheUser(t)
	stubTools(t)
	hubDir := filepath.Join(home, "hub")
	if err := os.MkdirAll(hubDir, 0o700); err != nil {
		t.Fatal(err)
	}
	server := "unix:///test.sock"
	s := store.Store{P: store.Paths{Home: filepath.Join(home, "state")}}
	key := core.NewHubKey(server, hubDir)
	for _, sid := range []string{"session:hub-b", "session:hub-a"} {
		if err := s.PutSessionPolicy(store.SessionPolicy{
			SessionID: sid,
			Kind:      "hub",
			HubKey:    key,
		}); err != nil {
			t.Fatal(err)
		}
	}
	rexBin := writeFakeScript(t, t.TempDir(), "rex", `#!/bin/sh
case "$*" in
  *whoami*) echo '{"instance_id":"test","endpoint":"unix:///test.sock"}' ;;
  *ls\ --json*) echo '{"sessions":[{"session_id":"session:hub-b"},{"session_id":"session:hub-a"}]}' ;;
  *) echo '{}' ;;
esac
`)
	t.Setenv("COREX_REX", rexBin)
	t.Setenv("REX_SERVER", server)

	r := invoke(t, "", "consult", "open", "login-design", "--cwd", hubDir, "--hub", hubDir, "--asked", "check login", "--text")
	if r.code != 5 {
		t.Fatalf("exit = %d, want 5; stderr=%s", r.code, r.stderr)
	}
	assertHumanDiag(t, r.stderr,
		"corex: candidates: session:hub-a, session:hub-b",
		"corex: reason: several_hub_sessions",
		"corex: hint: ",
		"--session <chosen_id>",
		"--op-id",
	)
	if strings.Contains(r.stderr, "corex: next:") {
		t.Fatalf("stderr unexpectedly suggested a pre-selected next command:\n%s", r.stderr)
	}
	if strings.Contains(r.stderr, "check login") {
		t.Fatalf("stderr unexpectedly echoed --asked text:\n%s", r.stderr)
	}
}

func TestHumanModeAgentAwaitNotAdoptedEmitsHintAndNext(t *testing.T) {
	isolate(t)
	stubTools(t)
	rexBin := writeFakeScript(t, t.TempDir(), "rex", `#!/bin/sh
case "$*" in
  *whoami*) echo '{"instance_id":"test","endpoint":"unix:///test.sock"}' ;;
  *block\ list*) echo '[{"id":"`+testBlockID+`","session_id":"`+testSessionID+`","window_id":"window:w1","status":"done"}]' ;;
  *block\ read*) echo '{"id":"`+testBlockID+`","text":"exited"}' ;;
  *) echo '{}' ;;
esac
`)
	t.Setenv("COREX_REX", rexBin)
	t.Setenv("REX_SERVER", "unix:///test.sock")

	r := invoke(t, "", "agent", "await", testBlockID, "--timeout", "100ms", "--text")
	if r.code != 7 {
		t.Fatalf("exit = %d, want 7; stderr=%s", r.code, r.stderr)
	}
	assertHumanDiag(t, r.stderr,
		"corex: status: ",
		"corex: hint: ",
		"corex: next: corex agent await "+testBlockID+" --timeout 2m",
	)
}

func TestHumanModeMailAMQFailuresEmitHintAndNext(t *testing.T) {
	home := isolate(t)
	server := "unix:///test.sock"
	s := store.Store{P: store.Paths{Home: filepath.Join(home, "state")}}
	if err := putAgent(s, testAgent{
		Handle:         "claude-01",
		Kind:           core.Claude,
		Role:           "implementer",
		Server:         server,
		BlockID:        testBlockID,
		SessionID:      testSessionID,
		WindowID:       "window:w1",
		AgentPID:       os.Getpid(),
		AgentSessionID: "sess-1",
		AdoptedAt:      time.Now().UTC(),
		FirstAdoptedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	rexBin := writeFakeScript(t, t.TempDir(), "rex", `#!/bin/sh
echo '{"instance_id":"test","endpoint":"unix:///test.sock"}'
`)
	t.Setenv("COREX_REX", rexBin)
	t.Setenv("REX_SERVER", server)
	t.Setenv("REX_SESSION", testSessionID)
	t.Setenv("REX_BLOCK", testBlockID)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "sess-1")

	t.Run("amq exit 3 not found", func(t *testing.T) {
		amqBin := writeFakeScript(t, t.TempDir(), "amq", "#!/bin/sh\necho 'missing msg' >&2\nexit 3\n")
		t.Setenv("COREX_AMQ", amqBin)
		r := invoke(t, "", "mail", "list", "--text")
		if r.code != 4 {
			t.Fatalf("exit = %d, want 4; stderr=%s", r.code, r.stderr)
		}
		assertHumanDiag(t, r.stderr,
			"corex: kind: message",
			"corex: hint: ",
			"corex: next: corex mail list",
		)
	})

	t.Run("amq non-zero exit internal", func(t *testing.T) {
		amqBin := writeFakeScript(t, t.TempDir(), "amq", "#!/bin/sh\necho 'db corrupt' >&2\nexit 1\n")
		t.Setenv("COREX_AMQ", amqBin)
		r := invoke(t, "", "mail", "list", "--text")
		if r.code != 1 {
			t.Fatalf("exit = %d, want 1; stderr=%s", r.code, r.stderr)
		}
		assertHumanDiag(t, r.stderr,
			"corex: amq list exited 1: db corrupt",
			"corex: hint: ",
			"corex install status",
			"corex: next: corex agent collect --dry-run",
		)
	})

	t.Run("amq invalid JSON decode internal", func(t *testing.T) {
		amqBin := writeFakeScript(t, t.TempDir(), "amq", "#!/bin/sh\necho 'not-json'\n")
		t.Setenv("COREX_AMQ", amqBin)
		r := invoke(t, "", "mail", "dlq", "list", "--text")
		if r.code != 1 {
			t.Fatalf("exit = %d, want 1; stderr=%s", r.code, r.stderr)
		}
		assertHumanDiag(t, r.stderr,
			"corex: decode amq dlq:",
			"corex: hint: ",
			"corex: next: corex install status",
		)
	})
}

func TestHumanModePartialStartAndNotAdoptedHandlers(t *testing.T) {
	t.Run("summonCouncil seat_failed emits hint and next", func(t *testing.T) {
		var o, e bytes.Buffer
		p := out.Printer{Streams: out.Streams{Stdout: &o, Stderr: &e}, Mode: out.Human, Verb: "agent summon"}
		c := &cli.Ctx{Context: context.Background(), Out: p}
		res := app.SummonResult{
			Action: "summoned",
			DryRun: true,
			Seats: []app.SeatResult{
				{Block: testBlockID, Startup: core.StartupTimeout},
			},
		}
		outRes, err := summonCouncil(c, app.Env{}, app.Location{}, app.SummonRequest{Council: true}, res, time.Second)
		if err == nil {
			t.Fatal("expected seat_failed error")
		}
		f := app.Classify(err)
		if f.Code != fault.SeatFailed {
			t.Fatalf("code = %s, want seat_failed", f.Code)
		}
		code := p.Emit(out.Response{Data: outRes.Data, Err: f})
		if code != 7 {
			t.Fatalf("exit = %d, want 7", code)
		}
		assertHumanDiag(t, e.String(),
			"corex: block: "+testBlockID,
			"corex: startup: timeout",
			"corex: hint: ",
			"corex: next: corex agent await "+testBlockID,
		)
	})

	t.Run("agentSummon not_adopted emits startup hint and next", func(t *testing.T) {
		home := isolate(t)
		server := "unix:///test.sock"
		workDir := filepath.Join(home, "proj")
		if err := os.MkdirAll(workDir, 0o700); err != nil {
			t.Fatal(err)
		}
		_ = invoke(t, "", "trust", "grant", workDir)
		s := store.Store{P: store.Paths{Home: filepath.Join(home, "state")}}
		now := time.Now().UTC()
		if err := putAgent(s, testAgent{
			Handle:         "claude-01",
			Kind:           core.Claude,
			Role:           "lead",
			Server:         server,
			BlockID:        "block:01a1eac4-f234-7985-8bef-2ea92c753200",
			SessionID:      testSessionID,
			WindowID:       "window:w0",
			AgentPID:       os.Getpid(),
			AgentSessionID: "sess-lead-1",
			AdoptedAt:      now,
			FirstAdoptedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
		rexBin := writeFakeScript(t, t.TempDir(), "rex", `#!/bin/sh
case "$*" in
  *whoami*) echo '{"instance_id":"test","endpoint":"unix:///test.sock"}' ;;
  *block\ inspect*) echo '{"session_id":"`+testSessionID+`","block":{"id":"block:01a1eac4-f234-7985-8bef-2ea92c753200","window_id":"window:w0"}}' ;;
  *ls\ --json*) echo '{"sessions":[{"session_id":"`+testSessionID+`"}]}' ;;
  *session.new_window*) echo '{"window_id":"window:tab-2","block_ids":["`+testBlockID+`"]}' ;;
  *block\ list*) echo '[{"id":"`+testBlockID+`","session_id":"`+testSessionID+`","window_id":"window:tab-2","status":"done"}]' ;;
  *block\ read*) echo '{"id":"`+testBlockID+`","text":"exited"}' ;;
  *) echo '{}' ;;
esac
`)
		amqBin := writeFakeScript(t, t.TempDir(), "amq", `#!/bin/sh
case "$*" in
  *wake\ check*) echo '{"schema":2}' ;;
  *) echo '{}' ;;
esac
`)
		t.Setenv("COREX_REX", rexBin)
		t.Setenv("COREX_AMQ", amqBin)
		t.Setenv("REX_SERVER", server)
		t.Setenv("REX_SESSION", testSessionID)
		t.Setenv("REX_BLOCK", "block:01a1eac4-f234-7985-8bef-2ea92c753200")
		t.Setenv("CLAUDE_CODE_SESSION_ID", "sess-lead-1")

		r := invoke(t, "", "agent", "summon", "reviewer", "--cwd", workDir, "--harness", "claude", "--asked", "please summon a reviewer", "--subject", "review", "--body", "please review", "--timeout", "100ms", "--text")
		if r.code != 7 {
			t.Fatalf("exit = %d, want 7; stderr=%s", r.code, r.stderr)
		}
		assertHumanDiag(t, r.stderr,
			"corex: startup: ",
			"corex: hint: ",
			"corex: next: corex agent await "+testBlockID,
		)
	})

	t.Run("consultOpen not_adopted emits window session_id hint and next", func(t *testing.T) {
		home := isolate(t)
		asTheUser(t)
		hubDir := filepath.Join(home, "hub")
		if err := os.MkdirAll(hubDir, 0o700); err != nil {
			t.Fatal(err)
		}
		_ = invoke(t, "", "trust", "grant", hubDir)
		server := "unix:///test.sock"
		s := store.Store{P: store.Paths{Home: filepath.Join(home, "state")}}
		if err := s.PutSessionPolicy(store.SessionPolicy{
			SessionID: testSessionID,
			Kind:      "hub",
			HubKey:    core.NewHubKey(server, hubDir),
		}); err != nil {
			t.Fatal(err)
		}
		rexBin := writeFakeScript(t, t.TempDir(), "rex", `#!/bin/sh
case "$*" in
  *whoami*) echo '{"instance_id":"test","endpoint":"unix:///test.sock"}' ;;
  *ls\ --json*) echo '{"sessions":[{"session_id":"`+testSessionID+`"}]}' ;;
  *session.new_window*) echo '{"window_id":"window:tab-9","block_ids":["`+testBlockID+`"]}' ;;
  *block\ list*) echo '[{"id":"`+testBlockID+`","session_id":"`+testSessionID+`","window_id":"window:tab-9","status":"done"}]' ;;
  *block\ read*) echo '{"id":"`+testBlockID+`","text":"exited"}' ;;
  *) echo '{}' ;;
esac
`)
		amqBin := writeFakeScript(t, t.TempDir(), "amq", "#!/bin/sh\necho '{}'\n")
		t.Setenv("COREX_REX", rexBin)
		t.Setenv("COREX_AMQ", amqBin)
		t.Setenv("REX_SERVER", server)

		r := invoke(t, "", "consult", "open", "design-q", "--cwd", hubDir, "--hub", hubDir, "--asked", "check design", "--harness", "claude", "--timeout", "100ms", "--text")
		if r.code != 7 {
			t.Fatalf("exit = %d, want 7; stderr=%s", r.code, r.stderr)
		}
		assertHumanDiag(t, r.stderr,
			"corex: block: "+testBlockID,
			"corex: session_id: "+testSessionID,
			"corex: window: window:tab-9",
			"corex: hint: ",
			"corex: next: corex agent await "+testBlockID,
		)
	})

	t.Run("epicOpen partial_start emits session_id hint and next", func(t *testing.T) {
		home := isolate(t)
		asTheUser(t)
		workDir := filepath.Join(home, "proj")
		if err := os.MkdirAll(workDir, 0o700); err != nil {
			t.Fatal(err)
		}
		_ = invoke(t, "", "trust", "grant", workDir)
		rexBin := writeFakeScript(t, t.TempDir(), "rex", `#!/bin/sh
case "$*" in
  *whoami*) echo '{"instance_id":"test","endpoint":"unix:///test.sock"}' ;;
  *session.create*) echo '{"session_id":"`+testSessionID+`","initial_windows":[{"window_id":"window:e-1","block_ids":["`+testBlockID+`"]}]}' ;;
  *block\ list*) echo '[{"id":"`+testBlockID+`","session_id":"`+testSessionID+`","window_id":"window:e-1","status":"done"}]' ;;
  *block\ read*) echo '{"id":"`+testBlockID+`","text":"exited"}' ;;
  *) echo '{}' ;;
esac
`)
		amqBin := writeFakeScript(t, t.TempDir(), "amq", "#!/bin/sh\necho '{}'\n")
		t.Setenv("COREX_REX", rexBin)
		t.Setenv("COREX_AMQ", amqBin)
		t.Setenv("REX_SERVER", "unix:///test.sock")

		r := invoke(t, "", "epic", "open", "ep1", "--cwd", workDir, "--asked", "fix bug", "--harness", "claude", "--timeout", "100ms", "--text")
		if r.code != 7 {
			t.Fatalf("exit = %d, want 7; stderr=%s", r.code, r.stderr)
		}
		assertHumanDiag(t, r.stderr,
			"corex: session_id: "+testSessionID,
			"corex: hint: ",
			"corex: next: corex epic show "+testSessionID,
		)
	})

	t.Run("epicRevive partial_start emits session_id hint and next", func(t *testing.T) {
		home := isolate(t)
		asTheUser(t)
		workDir := filepath.Join(home, "proj")
		if err := os.MkdirAll(workDir, 0o700); err != nil {
			t.Fatal(err)
		}
		_ = invoke(t, "", "trust", "grant", workDir)
		server := "unix:///test.sock"
		s := store.Store{P: store.Paths{Home: filepath.Join(home, "state")}}
		now := time.Now().UTC()
		if err := s.PutSessionPolicy(store.SessionPolicy{
			SessionID:  testSessionID,
			Server:     server,
			Kind:       "epic",
			LeadHandle: "claude-01",
		}); err != nil {
			t.Fatal(err)
		}
		if err := s.PutEpicLifecycle(store.EpicLifecycle{
			SessionID: testSessionID,
			Server:    server,
			Name:      "revive-test",
			Dir:       workDir,
			State:     store.EpicOpened,
			OpenedAt:  now,
			UpdatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
		id := store.Identity{
			Handle:         "claude-01",
			Kind:           core.Claude,
			Role:           "lead",
			Cwd:            workDir,
			FirstAdoptedAt: now,
		}
		if err := s.PutIdentity(id.WithSession("01a1eac4-f222-7d79-9291-9a8a86d39ec4")); err != nil {
			t.Fatal(err)
		}
		l, err := s.AcquireLease(store.Lease{
			Handle:      "claude-01",
			Place:       store.Place{Server: server, SessionID: testSessionID, WindowID: "window:old", BlockID: "block:old-lead"},
			Incarnation: store.Incarnation{PID: 999999},
			AcquiredAt:  now,
		}, now)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.ReleaseLease("claude-01", l.Epoch, store.Departure{Reason: "agent_gone", At: now, Unfinished: true}); err != nil {
			t.Fatal(err)
		}
		rexBin := writeFakeScript(t, t.TempDir(), "rex", `#!/bin/sh
case "$*" in
  *whoami*) echo '{"instance_id":"test","endpoint":"unix:///test.sock"}' ;;
  *ls\ --json*) echo '{"sessions":[{"session_id":"`+testSessionID+`"}]}' ;;
  *session.new_window*) echo '{"window_id":"window:new-1","block_ids":["`+testBlockID+`"]}' ;;
  *block\ list*) echo '[{"id":"`+testBlockID+`","session_id":"`+testSessionID+`","window_id":"window:new-1","status":"done"}]' ;;
  *block\ read*) echo '{"id":"`+testBlockID+`","text":"exited"}' ;;
  *) echo '{}' ;;
esac
`)
		amqBin := writeFakeScript(t, t.TempDir(), "amq", `#!/bin/sh
case "$*" in
  *wake\ check*) echo '{"schema":2,"wake":{"status":"missing"}}' ;;
  *) echo '{}' ;;
esac
`)
		t.Setenv("COREX_REX", rexBin)
		t.Setenv("COREX_AMQ", amqBin)
		t.Setenv("REX_SERVER", server)

		r := invoke(t, "", "epic", "revive", testSessionID, "--asked", "revive it", "--timeout", "100ms", "--text")
		if r.code != 7 {
			t.Fatalf("exit = %d, want 7; stderr=%s", r.code, r.stderr)
		}
		assertHumanDiag(t, r.stderr,
			"corex: session_id: "+testSessionID,
			"corex: hint: ",
			"corex: next: corex epic show "+testSessionID,
		)
	})
}
