package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/app"
)

// selfStartsEnv names the file in which this test binary records that it was
// started as corex. Only the tests read or write it.
const selfStartsEnv = "COREX_TEST_SELF_STARTS"

// startedAsCorex reports whether args (os.Args) call corex rather than run
// tests: `go test` passes flags alone, and corex starts itself with a command
// (`__internal watch …`, `inject …`). The testing package would ignore the
// command and run every test again.
func startedAsCorex(args []string) bool {
	return len(args) > 1 && !strings.HasPrefix(args[1], "-")
}

// recordSelfStart notes one start for the test run it came from
// (selfStarts) and returns the exit status.
func recordSelfStart(args []string) int {
	// The state directory lies in the temporary directory of the test that
	// started it, which carries the test's name.
	line := fmt.Sprintf("%q COREX_HOME=%s\n", args[1:], os.Getenv("COREX_HOME"))
	fmt.Fprint(os.Stderr, "the test binary was started as corex: ", line)
	if path := os.Getenv(selfStartsEnv); path != "" {
		f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		defer f.Close()
		if _, err := f.WriteString(line); err != nil {
			fmt.Fprintln(os.Stderr, err)
		}
	}
	return 1
}

// selfStarts returns what recordSelfStart wrote to path. A detached start may
// not have written yet, so it first waits until none is running.
func selfStarts(path string) (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	real, err := filepath.EvalSymlinks(exe)
	if err != nil {
		return "", err
	}
	running := "^(" + regexp.QuoteMeta(exe) + "|" + regexp.QuoteMeta(real) + ") [^-]"
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		out, err := exec.Command("pgrep", "-f", running).Output()
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			break // no process matches
		}
		if err != nil {
			return "", fmt.Errorf("look for test binaries started as corex: %w", err)
		}
		if time.Now().After(end) {
			return "", fmt.Errorf("test binaries started as corex are still running: %s", strings.Fields(string(out)))
		}
	}
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	return string(b), nil
}

// failOnSelfStarts is TestMain's check once the tests ran: code, or 1 when
// one of them started this binary as corex, which it reports to w.
func failOnSelfStarts(w io.Writer, code int, path string) int {
	starts, err := selfStarts(path)
	if err != nil {
		fmt.Fprintf(w, "FAIL: %v\n", err)
		return 1
	}
	if starts != "" {
		fmt.Fprintf(w, "FAIL: tests started the test binary as corex:\n%s", starts)
		return 1
	}
	return code
}

// stubSelf makes corex start a script in dir where it would start itself,
// until the process ends. The script answers amq wake's injector call as an
// injector that must try again later, and ends at once.
func stubSelf(dir string) error {
	stub := filepath.Join(dir, "corex")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\necho AMQ_INJECT_PROGRESS=deferred >&2\nexit 1\n"), 0o700); err != nil {
		return err
	}
	app.Executable = func() (string, error) { return stub, nil }
	return nil
}

// The guard sees a start that nobody waited for, whichever command it
// carried, and the started binary runs no test.
func TestAStartOfTheTestBinaryAsCorexIsRecorded(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"__internal", "watch", "unix:///test.sock", "session:e"}, {"inject", "codex-01", "/root", "payload"}} {
		path := filepath.Join(t.TempDir(), "starts")
		var report bytes.Buffer
		if code := failOnSelfStarts(&report, 0, path); code != 0 || report.Len() != 0 {
			t.Fatalf("with no start: %d %q, want 0 and no report", code, report.String())
		}
		cmd := exec.Command(exe, args...)
		cmd.Env = append(os.Environ(), selfStartsEnv+"="+path)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		go cmd.Wait() // reaps it; selfStarts does the waiting
		starts, err := selfStarts(path)
		if err != nil || strings.Count(starts, "\n") != 1 || !strings.Contains(starts, fmt.Sprintf("%q", args)) {
			t.Fatalf("recorded %q (%v), want one start with %q", starts, err, args)
		}
		if code := failOnSelfStarts(&report, 0, path); code != 1 || !strings.Contains(report.String(), starts) {
			t.Fatalf("after a start: %d %q, want 1 and the start reported", code, report.String())
		}
	}
}
