package store

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
)

func TestDiagnosticsWriteFilterAndRotate(t *testing.T) {
	paths := Paths{Home: t.TempDir()}
	s := Store{P: paths}

	t0 := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	records := []DiagnosticRecord{
		{
			Timestamp:   t0,
			Severity:    SeverityInfo,
			Source:      SourceSummon,
			SessionID:   "session:01a1eac4-f222-7d79-9291-9a8a86d39ec3",
			Handle:      "claude-01",
			BlockID:     "block:01a1eac4-f234-7985-8bef-2ea92c753265",
			Code:        "summon_delivered",
			Message:     "delivered to reviewer",
			Remediation: "",
		},
		{
			Timestamp:   t0.Add(10 * time.Minute),
			Severity:    SeverityError,
			Source:      SourceHook,
			SessionID:   "session:01a1eac4-f222-7d79-9291-9a8a86d39ec3",
			Handle:      "claude-02",
			BlockID:     "block:01a1eac4-f234-7985-8bef-2ea92c753266",
			Code:        "claude_pid_mismatch",
			Message:     "pid mismatch",
			Remediation: "run directly in pane",
		},
		{
			Timestamp:   t0.Add(20 * time.Minute),
			Severity:    SeverityCritical,
			Source:      SourceWatcher,
			SessionID:   "session:01a1eac4-f222-7d79-9291-9a8a86d39ec4",
			Handle:      "codex-01",
			BlockID:     "block:01a1eac4-f234-7985-8bef-2ea92c753267",
			Code:        "watcher_stopped",
			Message:     "watcher gave up after 12 failures",
			Remediation: "run corex agent collect",
		},
	}
	for _, r := range records {
		if err := s.AppendDiagnostic(r); err != nil {
			t.Fatalf("AppendDiagnostic: %v", err)
		}
	}

	// Verify exact JSON field names on disk.
	raw, err := os.ReadFile(paths.DiagnosticsLog())
	if err != nil {
		t.Fatalf("read diagnostics.jsonl: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 3 {
		t.Fatalf("got %d lines, want 3", len(lines))
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(lines[1]), &m); err != nil {
		t.Fatalf("unmarshal line: %v", err)
	}
	for _, key := range []string{"timestamp", "severity", "source", "session_id", "handle", "block_id", "code", "message", "remediation"} {
		if _, ok := m[key]; !ok {
			t.Errorf("missing JSON key %q in %s", key, lines[1])
		}
	}

	// Append a malformed trailing line and confirm ReadDiagnostics skips it.
	f, err := os.OpenFile(paths.DiagnosticsLog(), os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("{corrupt partial line\n")
	f.Close()

	// Filter by source, severity, block, handle, session, since, limit.
	got, total, trunc, err := s.ReadDiagnostics(DiagnosticFilter{Source: SourceHook})
	if err != nil || total != 1 || trunc || len(got) != 1 || got[0].Code != "claude_pid_mismatch" {
		t.Fatalf("filter source=hook: got=%+v total=%d trunc=%v err=%v", got, total, trunc, err)
	}
	got, total, trunc, err = s.ReadDiagnostics(DiagnosticFilter{BlockID: "block:01a1eac4-f234-7985-8bef-2ea92c753266"})
	if err != nil || total != 1 || trunc || len(got) != 1 || got[0].Handle != "claude-02" {
		t.Fatalf("filter block: got=%+v total=%d trunc=%v err=%v", got, total, trunc, err)
	}
	got, total, trunc, err = s.ReadDiagnostics(DiagnosticFilter{Severity: SeverityCritical})
	if err != nil || total != 1 || trunc || len(got) != 1 || got[0].Code != "watcher_stopped" {
		t.Fatalf("filter severity: got=%+v total=%d trunc=%v err=%v", got, total, trunc, err)
	}
	got, total, trunc, err = s.ReadDiagnostics(DiagnosticFilter{Since: t0.Add(5 * time.Minute), Limit: 1})
	if err != nil || total != 2 || !trunc || len(got) != 1 || got[0].Code != "watcher_stopped" {
		t.Fatalf("filter since+limit: got=%+v total=%d trunc=%v err=%v", got, total, trunc, err)
	}
}

func TestDiagnosticsSizeBasedRotation(t *testing.T) {
	oldMax, oldBackups := DiagnosticsMaxBytes, DiagnosticsMaxBackups
	DiagnosticsMaxBytes = 350
	DiagnosticsMaxBackups = 2
	t.Cleanup(func() {
		DiagnosticsMaxBytes = oldMax
		DiagnosticsMaxBackups = oldBackups
	})

	paths := Paths{Home: t.TempDir()}
	s := Store{P: paths}
	base := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 10; i++ {
		if err := s.AppendDiagnostic(DiagnosticRecord{
			Timestamp: base.Add(time.Duration(i) * time.Second),
			Severity:  SeverityWarn,
			Source:    SourceHook,
			Code:      "test_rotate",
			Message:   strings.Repeat("x", 100),
		}); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}

	if _, err := os.Stat(paths.DiagnosticsLog() + ".1"); err != nil {
		t.Fatalf("expected rotated backup .1: %v", err)
	}
	if _, err := os.Stat(paths.DiagnosticsLog() + ".3"); err == nil {
		t.Fatalf("backup .3 should not exist when DiagnosticsMaxBackups=2")
	}

	// Disk usage stays bounded across active file + backups.
	var totalBytes int64
	for _, p := range []string{paths.DiagnosticsLog(), paths.DiagnosticsLog() + ".1", paths.DiagnosticsLog() + ".2"} {
		if st, err := os.Stat(p); err == nil {
			totalBytes += st.Size()
		}
	}
	if totalBytes > DiagnosticsMaxBytes*int64(DiagnosticsMaxBackups+1) {
		t.Fatalf("total diagnostic log size %d exceeded bound", totalBytes)
	}

	got, _, _, err := s.ReadDiagnostics(DiagnosticFilter{})
	if err != nil || len(got) == 0 {
		t.Fatalf("ReadDiagnostics after rotation: len=%d err=%v", len(got), err)
	}
	// Newest record must be preserved.
	if !got[len(got)-1].Timestamp.Equal(base.Add(9 * time.Second)) {
		t.Fatalf("newest record timestamp = %v, want %v", got[len(got)-1].Timestamp, base.Add(9*time.Second))
	}
}

func TestWatchLockedReadOnly(t *testing.T) {
	paths := Paths{Home: t.TempDir()}
	s := Store{P: paths}
	key := core.SessionKey{Server: "unix:///test.sock", SessionID: "session:01a1eac4-f222-7d79-9291-9a8a86d39ec3"}

	locked, err := s.WatchLocked(key)
	if err != nil || locked {
		t.Fatalf("WatchLocked missing file: locked=%v err=%v", locked, err)
	}
	// Confirm WatchLocked did not create the watch directory or lock file.
	if _, err := os.Stat(filepath.Join(paths.Home, "watch")); err == nil {
		t.Fatalf("WatchLocked created watch directory on read-only check")
	}

	unlock, err := s.LockWatch(context.Background(), key)
	if err != nil {
		t.Fatalf("LockWatch: %v", err)
	}
	locked, err = s.WatchLocked(key)
	if err != nil || !locked {
		unlock()
		t.Fatalf("WatchLocked while held: locked=%v err=%v", locked, err)
	}
	unlock()

	locked, err = s.WatchLocked(key)
	if err != nil || locked {
		t.Fatalf("WatchLocked after release: locked=%v err=%v", locked, err)
	}
}
