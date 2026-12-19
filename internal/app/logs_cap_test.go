package app

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/logs"
	"github.com/loaful/corex/internal/store"
)

// The watchdog and blocked logs are capped: a log at the cap becomes its
// .1 generation before the next line, which starts the current file.
func TestWatchdogAndBlockedLogsRotateAtTheCap(t *testing.T) {
	paths := store.Paths{Home: t.TempDir()}
	e := Env{Paths: paths, Now: func() time.Time { return time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC) }}
	if err := os.MkdirAll(paths.Logs(), 0o700); err != nil {
		t.Fatal(err)
	}
	full := bytes.Repeat([]byte("x"), logs.Cap)
	for _, name := range []string{"watchdog.log", "blocked.log"} {
		if err := os.WriteFile(filepath.Join(paths.Logs(), name), full, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var orch, rec agent
	orch.Handle, rec.Handle = "claude-01", "codex-02"
	e.wdLog(orch, rec, "blocked", "", "permission")
	e.blockedLog(orch, rec, "permission", e.Now(), []string{"Allow?"})
	for _, name := range []string{"watchdog.log", "blocked.log"} {
		cur, err := os.ReadFile(filepath.Join(paths.Logs(), name))
		if err != nil || !strings.Contains(string(cur), "codex-02") || len(cur) > 1024 {
			t.Errorf("%s: %v, %d bytes: %q", name, err, len(cur), cur)
		}
		if st, err := os.Stat(filepath.Join(paths.Logs(), name+".1")); err != nil || st.Size() != logs.Cap {
			t.Errorf("%s.1: %v", name, err)
		}
	}
}
