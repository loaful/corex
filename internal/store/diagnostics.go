package store

import (
	"bufio"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/loaful/corex/internal/core"
)

// Diagnostic severity levels.
const (
	SeverityInfo     = "info"
	SeverityWarn     = "warn"
	SeverityError    = "error"
	SeverityCritical = "critical"
)

// Diagnostic sources.
const (
	SourceHook     = "hook"
	SourceAdopt    = "adopt"
	SourceHub      = "hub"
	SourceWatcher  = "watcher"
	SourceWatchdog = "watchdog"
	SourceBlocked  = "blocked"
	SourceSummon   = "summon"
	SourceAlert    = "alert"
)

// DiagnosticsMaxBytes bounds logs/diagnostics.jsonl before size-based rotation.
// Package vars allow unit tests to exercise rotation without writing megabytes.
var (
	DiagnosticsMaxBytes   int64 = 2 << 20 // 2 MiB
	DiagnosticsMaxBackups       = 2
)

// diagnosticsMu serialises in-process appends and rotations without taking
// any cross-process flock (no contention with LockLifecycle or LockHealth).
var diagnosticsMu sync.Mutex

// DiagnosticRecord is one structured JSONL line in logs/diagnostics.jsonl.
type DiagnosticRecord struct {
	Timestamp   time.Time   `json:"timestamp"`
	Severity    string      `json:"severity"`
	Source      string      `json:"source"`
	SessionID   string      `json:"session_id,omitempty"`
	Handle      core.Handle `json:"handle,omitempty"`
	BlockID     string      `json:"block_id,omitempty"`
	Code        string      `json:"code"`
	Message     string      `json:"message"`
	Remediation string      `json:"remediation,omitempty"`
}

// DiagnosticFilter narrows ReadDiagnostics results.
type DiagnosticFilter struct {
	SessionID string
	Handle    core.Handle
	BlockID   string
	Source    string
	Severity  string
	Since     time.Time
	Limit     int
}

// DiagnosticsLog returns the path to logs/diagnostics.jsonl.
func (p Paths) DiagnosticsLog() string {
	return filepath.Join(p.Logs(), "diagnostics.jsonl")
}

// AppendDiagnostic writes rec as a single JSONL line to logs/diagnostics.jsonl,
// rotating the file when it exceeds DiagnosticsMaxBytes.
func (s Store) AppendDiagnostic(rec DiagnosticRecord) error {
	if rec.Timestamp.IsZero() {
		rec.Timestamp = time.Now().UTC()
	} else {
		rec.Timestamp = rec.Timestamp.UTC()
	}
	if rec.Severity == "" {
		rec.Severity = SeverityInfo
	}
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	line := append(b, '\n')

	diagnosticsMu.Lock()
	defer diagnosticsMu.Unlock()

	if err := os.MkdirAll(s.P.Logs(), 0o700); err != nil {
		return err
	}
	path := s.P.DiagnosticsLog()
	maxBytes := DiagnosticsMaxBytes
	if maxBytes > 0 {
		if st, err := os.Stat(path); err == nil && st.Size()+int64(len(line)) > maxBytes {
			rotateDiagnostics(path, DiagnosticsMaxBackups)
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(line)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	return werr
}

func rotateDiagnostics(path string, maxBackups int) {
	if maxBackups <= 0 {
		_ = os.Remove(path)
		return
	}
	oldest := path + "." + strconv.Itoa(maxBackups)
	_ = os.Remove(oldest)
	for i := maxBackups - 1; i >= 1; i-- {
		src := path + "." + strconv.Itoa(i)
		dst := path + "." + strconv.Itoa(i+1)
		_ = os.Rename(src, dst)
	}
	_ = os.Rename(path, path+".1")
}

// ReadDiagnostics reads records matching f from logs/diagnostics.jsonl (and
// rotated backups, oldest first) without acquiring any lock. Malformed or
// partially written lines are skipped. When f.Limit > 0 and more records match,
// the newest f.Limit records are returned with truncated=true.
func (s Store) ReadDiagnostics(f DiagnosticFilter) ([]DiagnosticRecord, int, bool, error) {
	base := s.P.DiagnosticsLog()
	var files []string
	for i := DiagnosticsMaxBackups; i >= 1; i-- {
		p := base + "." + strconv.Itoa(i)
		if _, err := os.Stat(p); err == nil {
			files = append(files, p)
		}
	}
	files = append(files, base)

	var matched []DiagnosticRecord
	for _, path := range files {
		recs, err := readDiagnosticFile(path, f)
		if err != nil {
			return nil, 0, false, err
		}
		matched = append(matched, recs...)
	}
	total := len(matched)
	truncated := false
	if f.Limit > 0 && len(matched) > f.Limit {
		matched = matched[len(matched)-f.Limit:]
		truncated = true
	}
	if matched == nil {
		matched = []DiagnosticRecord{}
	}
	return matched, total, truncated, nil
}

func readDiagnosticFile(path string, f DiagnosticFilter) ([]DiagnosticRecord, error) {
	file, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()

	var out []DiagnosticRecord
	sc := bufio.NewScanner(file)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var rec DiagnosticRecord
		if json.Unmarshal([]byte(line), &rec) != nil {
			continue
		}
		if matchesDiagnostic(rec, f) {
			out = append(out, rec)
		}
	}
	return out, sc.Err()
}

func matchesDiagnostic(rec DiagnosticRecord, f DiagnosticFilter) bool {
	if f.SessionID != "" && rec.SessionID != f.SessionID {
		return false
	}
	if f.Handle != "" && rec.Handle != f.Handle {
		return false
	}
	if f.BlockID != "" && rec.BlockID != f.BlockID {
		return false
	}
	if f.Source != "" && rec.Source != f.Source {
		return false
	}
	if f.Severity != "" && rec.Severity != f.Severity {
		return false
	}
	if !f.Since.IsZero() && rec.Timestamp.Before(f.Since) {
		return false
	}
	return true
}
