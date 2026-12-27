package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/app"
	"github.com/loaful/corex/internal/out"
	"github.com/loaful/corex/internal/store"
)

// onWaiting is a stderr that calls then once when a wait says it began.
type onWaiting struct {
	bytes.Buffer
	then func()
}

func (w *onWaiting) Write(p []byte) (int, error) {
	n, err := w.Buffer.Write(p)
	if w.then != nil && strings.Contains(w.String(), "waiting up to") {
		then := w.then
		w.then = nil
		then()
	}
	return n, err
}

// hub inbox --wait emits progress lines on stderr in human mode (--text or TTY
// stdout), and writes zero bytes to stderr with a valid v:2 JSON envelope on
// stdout in machine mode (--json or non-TTY stdout). A wait that a person is
// told of ends with an entry that comes once it began: a first look at the
// inbox that takes longer than a short wait leaves nothing to wait for.
func TestCLIHubInboxWaitProgressHumanVsMachine(t *testing.T) {
	home := isolate(t)
	stubTools(t)
	// The machine cases wait on an inbox that stays empty: with an entry in it
	// they would not wait, and have nothing to keep quiet about.
	hubDir, emptyHub := filepath.Join(home, "hub"), filepath.Join(home, "empty-hub")
	for _, dir := range []string{hubDir, emptyHub} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	getenv := os.Getenv
	deliver := func(t *testing.T, key string) func() {
		return func() {
			env, err := app.NewEnv("")
			if err != nil {
				t.Error(err)
				return
			}
			dir, err := filepath.EvalSymlinks(hubDir)
			if err != nil {
				t.Error(err)
				return
			}
			if _, _, err := env.Store.AppendHubInbox(context.Background(), dir, store.HubInboxEntry{Epic: "session:a", Kind: store.InboxAttention, By: "claude-01", DedupeKey: key}, time.Now()); err != nil {
				t.Error(err)
			}
		}
	}

	t.Run("human_text_flag", func(t *testing.T) {
		var stdout bytes.Buffer
		stderr := onWaiting{then: deliver(t, "human_text_flag")}
		code := run([]string{"hub", "inbox", "--hub", hubDir, "--since", "0", "--wait", "30s", "--text"},
			out.Streams{Stdout: &stdout, Stderr: &stderr, StdoutTTY: false}, getenv, strings.NewReader(""))
		if code != 0 {
			t.Fatalf("exit %d, stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}
		if !strings.Contains(stderr.String(), "corex: waiting up to 30s for the Hub inbox") {
			t.Fatalf("expected progress on stderr in --text mode, got %q", stderr.String())
		}
	})

	t.Run("human_tty_stdout", func(t *testing.T) {
		var stdout bytes.Buffer
		stderr := onWaiting{then: deliver(t, "human_tty_stdout")}
		code := run([]string{"hub", "inbox", "--hub", hubDir, "--since", "1", "--wait", "30s"},
			out.Streams{Stdout: &stdout, Stderr: &stderr, StdoutTTY: true}, getenv, strings.NewReader(""))
		if code != 0 {
			t.Fatalf("exit %d, stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}
		if !strings.Contains(stderr.String(), "corex: waiting up to 30s for the Hub inbox") {
			t.Fatalf("expected progress on stderr in TTY mode, got %q", stderr.String())
		}
	})

	t.Run("machine_json_flag", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := run([]string{"hub", "inbox", "--hub", emptyHub, "--wait", "250ms", "--json"},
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
		code := run([]string{"hub", "inbox", "--hub", emptyHub, "--wait", "250ms"},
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
