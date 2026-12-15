package main

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/app"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/out"
	"github.com/loaful/corex/internal/store"
)

func TestLogsCommandFiltersJSONAndText(t *testing.T) {
	isolate(t)
	paths, err := store.DefaultPaths()
	if err != nil {
		t.Fatal(err)
	}
	s := store.Store{P: paths}
	now := time.Now().UTC()

	records := []store.DiagnosticRecord{
		{
			Timestamp:   now.Add(-2 * time.Hour),
			Severity:    store.SeverityInfo,
			Source:      store.SourceSummon,
			SessionID:   "session:01a1eac4-f222-7d79-9291-9a8a86d39ec1",
			Handle:      "claude-01",
			BlockID:     "block:01a1eac4-f234-7985-8bef-2ea92c753261",
			Code:        "summon_delivered",
			Message:     "older summon",
		},
		{
			Timestamp:   now.Add(-10 * time.Minute),
			Severity:    store.SeverityError,
			Source:      store.SourceHook,
			SessionID:   "session:01a1eac4-f222-7d79-9291-9a8a86d39ec2",
			Handle:      "claude-02",
			BlockID:     "block:01a1eac4-f234-7985-8bef-2ea92c753262",
			Code:        "claude_pid_mismatch",
			Message:     "pid mismatch in pane",
			Remediation: "Run Claude directly in the Rex pane.",
		},
		{
			Timestamp:   now.Add(-5 * time.Minute),
			Severity:    store.SeverityCritical,
			Source:      store.SourceWatcher,
			SessionID:   "session:01a1eac4-f222-7d79-9291-9a8a86d39ec2",
			Handle:      "codex-01",
			BlockID:     "block:01a1eac4-f234-7985-8bef-2ea92c753263",
			Code:        "watcher_stopped",
			Message:     "watcher exited after 12 failures",
			Remediation: "Run corex agent collect.",
		},
	}
	for _, r := range records {
		if err := s.AppendDiagnostic(r); err != nil {
			t.Fatal(err)
		}
	}

	// Filter by --source hook in JSON mode.
	var stdout, stderr bytes.Buffer
	code := run([]string{"logs", "--source", "hook", "--json"}, out.Streams{Stdout: &stdout, Stderr: &stderr}, os.Getenv, strings.NewReader(""))
	if code != 0 {
		t.Fatalf("logs --source hook failed (code %d): stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	var env struct {
		OK   bool `json:"ok"`
		Data struct {
			Items []store.DiagnosticRecord `json:"items"`
			Total int                      `json:"total"`
		} `json:"data"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal logs JSON: %v\n%s", err, stdout.String())
	}
	if !env.OK || env.Data.Total != 1 || len(env.Data.Items) != 1 || env.Data.Items[0].Code != "claude_pid_mismatch" {
		t.Fatalf("unexpected logs JSON response: %+v", env)
	}

	// Filter by --session, --since, --limit in --text mode.
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"logs", "--session", "session:01a1eac4-f222-7d79-9291-9a8a86d39ec2", "--since", "30m", "--limit", "1", "--text"}, out.Streams{Stdout: &stdout, Stderr: &stderr}, os.Getenv, strings.NewReader(""))
	if code != 0 {
		t.Fatalf("logs --text failed (code %d): stderr=%s", code, stderr.String())
	}
	textOut := stdout.String()
	if !strings.Contains(textOut, "watcher_stopped") || !strings.Contains(textOut, "showing 1 of 2 matching records") {
		t.Fatalf("unexpected logs --text output:\n%s", textOut)
	}
}

func TestDoctorCommandJSONAndText(t *testing.T) {
	isolate(t)
	paths, err := store.DefaultPaths()
	if err != nil {
		t.Fatal(err)
	}
	s := store.Store{P: paths}
	now := time.Now().UTC()
	sid := "session:01a1eac4-f222-7d79-9291-9a8a86d39ec9"

	// Plant a led session without a live watcher lock.
	if err := s.PutSessionPolicy(store.SessionPolicy{
		Server:     "unix:///nonexistent/rex.sock",
		SessionID:  sid,
		Kind:       store.PolicyEpic,
		LeadRole:   "implementer",
		LeadHandle: "codex-01",
		CreatedAt:  now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutIdentity(store.Identity{
		Handle:         "codex-01",
		Kind:           core.Codex,
		Role:           "implementer",
		FirstAdoptedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AcquireLease(store.Lease{
		Handle: "codex-01",
		Place: store.Place{
			Server:    "unix:///nonexistent/rex.sock",
			SessionID: sid,
			WindowID:  "window:01a1eac4-f234-7985-8bef-2ea92c753260",
			BlockID:   "block:01a1eac4-f234-7985-8bef-2ea92c753269",
		},
		Incarnation: store.Incarnation{
			PID: os.Getpid(),
		},
		AcquiredAt: now,
	}, now); err != nil {
		t.Fatal(err)
	}

	// Plant a recent adoption failure.
	if err := s.AppendDiagnostic(store.DiagnosticRecord{
		Timestamp:   now.Add(-2 * time.Minute),
		Severity:    store.SeverityError,
		Source:      store.SourceHook,
		SessionID:   sid,
		BlockID:     "block:01a1eac4-f234-7985-8bef-2ea92c753268",
		Code:        "ancestry_mismatch",
		Message:     "codex hook does not descend from foreground",
		Remediation: "Restart Codex with --no-daemon.",
	}); err != nil {
		t.Fatal(err)
	}

	// JSON mode.
	var stdout, stderr bytes.Buffer
	code := run([]string{"doctor", "--session", sid, "--json"}, out.Streams{Stdout: &stdout, Stderr: &stderr}, os.Getenv, strings.NewReader(""))
	if code != 0 {
		t.Fatalf("doctor --json failed (code %d): stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	var env struct {
		OK   bool             `json:"ok"`
		Data app.DoctorResult `json:"data"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal doctor JSON: %v\n%s", err, stdout.String())
	}
	if !env.OK || env.Data.Healthy {
		t.Fatalf("expected ok=true healthy=false, got %+v", env)
	}
	hasDeadWatcher := false
	hasAncestry := false
	for _, f := range env.Data.Findings {
		if f.Code == "watcher_dead" && f.Command != "" {
			hasDeadWatcher = true
		}
		if f.Code == "ancestry_mismatch" && f.Command != "" {
			hasAncestry = true
		}
	}
	if !hasDeadWatcher || !hasAncestry {
		t.Fatalf("expected watcher_dead and ancestry_mismatch findings, got %+v", env.Data.Findings)
	}

	// Text mode.
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"doctor", "--session", sid, "--text"}, out.Streams{Stdout: &stdout, Stderr: &stderr}, os.Getenv, strings.NewReader(""))
	if code != 0 {
		t.Fatalf("doctor --text failed (code %d): stderr=%s", code, stderr.String())
	}
	textOut := stdout.String()
	if !strings.Contains(textOut, "watcher_dead") || !strings.Contains(textOut, "ancestry_mismatch") || !strings.Contains(textOut, "next:") {
		t.Fatalf("unexpected doctor --text output:\n%s", textOut)
	}
}

func TestRunHookErrorPreservesHarnessContractAndWritesDiagnostic(t *testing.T) {
	isolate(t)
	var stdout, stderr bytes.Buffer
	env := func(k string) string {
		switch k {
		case "REX_SESSION":
			return "session:01a1eac4-f222-7d79-9291-9a8a86d39ec5"
		case "REX_BLOCK":
			return "block:01a1eac4-f234-7985-8bef-2ea92c753265"
		default:
			return os.Getenv(k)
		}
	}
	// Malformed JSON triggers ReadHookInput failure -> must preserve harness reply
	// contract (agy expects "{}") and emit hook_error diagnostic.
	code := runHook([]string{"session-start", "--agent", "agy"}, out.Streams{Stdout: &stdout, Stderr: &stderr}, env, strings.NewReader("{not-json"))
	if code != 1 {
		t.Fatalf("expected exit code 1, got %d", code)
	}
	if strings.TrimSpace(stdout.String()) != "{}" {
		t.Fatalf("expected empty JSON harness reply {} for agy, got %q", stdout.String())
	}

	paths, err := store.DefaultPaths()
	if err != nil {
		t.Fatal(err)
	}
	recs, total, _, err := (store.Store{P: paths}).ReadDiagnostics(store.DiagnosticFilter{
		Source:  store.SourceHook,
		BlockID: "block:01a1eac4-f234-7985-8bef-2ea92c753265",
	})
	if err != nil || total != 1 || len(recs) != 1 || recs[0].Code != "hook_error" {
		t.Fatalf("expected 1 hook_error diagnostic, got total=%d err=%v recs=%+v", total, err, recs)
	}
}
