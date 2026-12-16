package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/loaful/corex/internal/out"
)

// hub inbox --wait emits progress lines on stderr in human mode (--text or TTY
// stdout), and writes zero bytes to stderr with a valid v:2 JSON envelope on
// stdout in machine mode (--json or non-TTY stdout).
func TestCLIHubInboxWaitProgressHumanVsMachine(t *testing.T) {
	home := isolate(t)
	stubTools(t)
	asTheUser(t)
	hubDir := filepath.Join(home, "hub")
	if err := os.MkdirAll(hubDir, 0o755); err != nil {
		t.Fatal(err)
	}
	getenv := os.Getenv

	t.Run("human_text_flag", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := run([]string{"hub", "inbox", "--hub", hubDir, "--wait", "250ms", "--text"},
			out.Streams{Stdout: &stdout, Stderr: &stderr, StdoutTTY: false}, getenv, strings.NewReader(""))
		if code != 0 {
			t.Fatalf("exit %d, stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}
		if !strings.Contains(stderr.String(), "corex: waiting up to 250ms for the Hub inbox") {
			t.Fatalf("expected progress on stderr in --text mode, got %q", stderr.String())
		}
	})

	t.Run("human_tty_stdout", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := run([]string{"hub", "inbox", "--hub", hubDir, "--wait", "250ms"},
			out.Streams{Stdout: &stdout, Stderr: &stderr, StdoutTTY: true}, getenv, strings.NewReader(""))
		if code != 0 {
			t.Fatalf("exit %d, stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}
		if !strings.Contains(stderr.String(), "corex: waiting up to 250ms for the Hub inbox") {
			t.Fatalf("expected progress on stderr in TTY mode, got %q", stderr.String())
		}
	})

	t.Run("machine_json_flag", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := run([]string{"hub", "inbox", "--hub", hubDir, "--wait", "250ms", "--json"},
			out.Streams{Stdout: &stdout, Stderr: &stderr, StdoutTTY: true}, getenv, strings.NewReader(""))
		if code != 0 {
			t.Fatalf("exit %d, stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}
		if stderr.Len() != 0 {
			t.Fatalf("machine --json mode wrote %d bytes to stderr: %q", stderr.Len(), stderr.String())
		}
		var env struct {
			OK bool `json:"ok"`
			V  int  `json:"v"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &env); err != nil || !env.OK || env.V != out.Version {
			t.Fatalf("invalid v:2 envelope: %q (err=%v)", stdout.String(), err)
		}
	})

	t.Run("machine_non_tty_stdout", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := run([]string{"hub", "inbox", "--hub", hubDir, "--wait", "250ms"},
			out.Streams{Stdout: &stdout, Stderr: &stderr, StdoutTTY: false}, getenv, strings.NewReader(""))
		if code != 0 {
			t.Fatalf("exit %d, stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}
		if stderr.Len() != 0 {
			t.Fatalf("non-TTY machine mode wrote %d bytes to stderr: %q", stderr.Len(), stderr.String())
		}
		var env struct {
			OK bool `json:"ok"`
			V  int  `json:"v"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &env); err != nil || !env.OK || env.V != out.Version {
			t.Fatalf("invalid v:2 envelope: %q (err=%v)", stdout.String(), err)
		}
	})
}
