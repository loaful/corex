package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
)

// A Pi session kept outside Pi's default directory (--session-dir,
// PI_CODING_AGENT_SESSION_DIR) is still read by the watchdog: adoption keeps
// the session file Pi's extension reported on the lease, a later hook of the
// same session that reports none keeps it, and the watchdog's tail reads it
// (Stitch PR #33, docs/backlog.md's Pi session directory item).
func TestWatchdogReadsThePiSessionFileTheHarnessReported(t *testing.T) {
	e := realAmqEnv(t, &fakeTerm{state: "idle"})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	file := filepath.Join(t.TempDir(), "custom-sessions", "2026-11-10T02-00-00-000Z_sid-9.jsonl")
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(`{"type":"session","id":"sid-9"}
{"type":"message","id":"m1","timestamp":"2026-11-10T02:00:00.000Z","message":{"role":"assistant","stopReason":"toolUse","content":[{"type":"toolCall","id":"tc_1","name":"bash"}]}}
`), 0o600); err != nil {
		t.Fatal(err)
	}
	in := HookInput{SessionID: "sid-9", TranscriptPath: json.RawMessage(strconv.Quote(file))}
	if _, err := e.Adopt(ctx, Location{Block: block}, core.Pi, in); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Adopt(ctx, Location{Block: block}, core.Pi, HookInput{SessionID: "sid-9"}); err != nil {
		t.Fatal(err)
	}
	rec, ok, err := e.agentAt(block)
	if err != nil || !ok || rec.lease == nil || rec.lease.TranscriptPath != file {
		t.Fatalf("lease %+v (%v, %v), want transcript_path %s", rec.lease, ok, err, file)
	}
	tail, ok, err := e.agentTail(ctx, rec)
	if err != nil || !ok || len(tail.Rows) != 2 || tail.Rows[1].ToolID != "tc_1" {
		t.Fatalf("tail %+v (%v, %v), want the reported file's tool call", tail.Rows, ok, err)
	}
}

// The watchdog's transcript look reports what the Pi session file its
// extension reported shows: a tool call there without a result is told to
// the orchestrator as tool_hung, though no file of Pi's default directory
// names the session.
func TestHealthReportsAHungToolInThePiSessionFileTheHarnessReported(t *testing.T) {
	e, term, orch, s, _, _ := healthWorld(t)
	file := filepath.Join(t.TempDir(), "custom-sessions", "2026-11-10T01-00-00-000Z_sid-9.jsonl")
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(`{"type":"session","id":"sid-9"}
{"type":"message","id":"m1","timestamp":"2026-11-10T01:00:00.000Z","message":{"role":"assistant","stopReason":"toolUse","content":[{"type":"toolCall","id":"tc_1","name":"bash"}]}}
`), 0o600); err != nil {
		t.Fatal(err)
	}
	term.windows["block:p"] = "window:1"
	pi := plant(t, e, seed{Handle: "pi-07", Kind: core.Pi, Server: "unix:///fake.sock", BlockID: "block:p", SessionID: "session:s", WindowID: "window:1",
		AgentPID: 7, AgentSessionID: "sid-9", AdoptedAt: e.Now(), TranscriptPath: file})
	if err := e.health(context.Background(), orch, s, pi); err != nil {
		t.Fatal(err)
	}
	var bodies []string
	for _, id := range inboxOf(t, e, "orch-01") {
		bodies = append(bodies, mailBody(t, e, "orch-01", id))
	}
	if all := strings.Join(bodies, "\n"); !strings.Contains(all, "tool_hung") || !strings.Contains(all, "pi-07") {
		t.Fatalf("the orchestrator was told:\n%s", all)
	}
}
