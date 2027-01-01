package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/loaful/corex/internal/amq/amqtest"
	"github.com/loaful/corex/internal/app"
	"github.com/loaful/corex/internal/out"
)

// hostVars are the variables of the host a test must never inherit: the
// Rex pane and harness session of the agent running the tests, its
// retired markers, its trust stores, and its Hub.
var hostVars = []string{
	"REX_BLOCK", "REX_SESSION", "CLAUDE_CODE_SESSION_ID", "CODEX_THREAD_ID", "PI_SESSION_ID", "ANTIGRAVITY_CONVERSATION_ID",
	"AGY_UNATTENDED", "CLAUDE_CONFIG_DIR", "CODEX_HOME", "PI_CODING_AGENT_DIR", "ME_HUB", "AGENT_TRACE_ID", "COREX_TRACE_ID",
	"COREX_SUMMON", "CLAUDE_PID", "COREX_REX", "COREX_AMQ",
}

// preserveGoCacheEnv pins Go's module/build cache and GOENV paths before
// TestMain replaces HOME with an empty temp directory. Without this, subprocess
// `go build` calls in cmd/corex tests see an empty $HOME/go/pkg/mod and fetch
// dependencies from proxy.golang.org on every run.
func preserveGoCacheEnv() {
	keys := []string{"GOPATH", "GOMODCACHE", "GOCACHE", "GOENV"}
	if !slices.ContainsFunc(keys, func(k string) bool { return os.Getenv(k) == "" }) {
		return
	}
	goBin, err := exec.LookPath("go")
	if err != nil {
		return
	}
	out, err := exec.Command(goBin, append([]string{"env", "-json"}, keys...)...).Output()
	if err != nil {
		fmt.Fprintf(os.Stderr, "TestMain: go env: %v\n", err)
		return
	}
	var vals map[string]string
	if err := json.Unmarshal(out, &vals); err != nil {
		fmt.Fprintf(os.Stderr, "TestMain: parse go env: %v\n", err)
		return
	}
	for _, k := range keys {
		if os.Getenv(k) == "" && vals[k] != "" {
			_ = os.Setenv(k, vals[k])
		}
	}
}

// TestMain runs the package with no access to the host's adapter state,
// home (except Go's own module/build caches and GOENV pinned by
// preserveGoCacheEnv for subprocess `go build` tests), config, or Rex pane,
// whatever the shell running `go test` holds: a test that forgets isolate
// still cannot act on the live system. It fails the run when a test started
// this binary as corex (selfstart_test.go).
// exitedPID is a pid no system gives out: the agent that held it has exited.
const exitedPID = 0x3ffffff0

func TestMain(m *testing.M) {
	if startedAsCorex(os.Args) {
		os.Exit(recordSelfStart(os.Args))
	}
	preserveGoCacheEnv()
	reaped, err := amqtest.ReapWakers()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	root, err := os.MkdirTemp("", "rae-cmd-test")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := stubSelf(root); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	starts := filepath.Join(root, "self-starts")
	for k, v := range map[string]string{
		selfStartsEnv:     starts,
		"COREX_HOME":      filepath.Join(root, "state"),
		"HOME":            filepath.Join(root, "home"),
		"XDG_CONFIG_HOME": filepath.Join(root, "config"),
		"XDG_STATE_HOME":  filepath.Join(root, "xdg-state"),
		"REX_SERVER":      "unix:///nonexistent/rex.sock",
	} {
		os.Setenv(k, v)
	}
	app.FenceRoot = filepath.Join(root, "fence")
	app.AncestryStopPID = strconv.Itoa(os.Getpid())
	for _, v := range hostVars {
		os.Unsetenv(v)
	}
	// Nor do they show a notice on the desktop of whoever runs them.
	os.Setenv("COREX_NO_DESKTOP", "1")
	code := failOnSelfStarts(os.Stderr, m.Run(), starts)
	os.RemoveAll(root)
	reaped()
	os.Exit(code)
}

// isolate points the adapter at a fresh empty state directory, home, and
// config, and no Rex pane, for one test. Its commands then pass the Operator
// gate whoever runs `go test`: no record there names an agent, so the caller
// is the user or a harness corex has no record of.
func isolate(t *testing.T) string {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("COREX_HOME", filepath.Join(home, "state"))
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("REX_SERVER", "unix:///nonexistent/rex.sock")
	for _, v := range hostVars {
		t.Setenv(v, "")
	}
	prevFence := app.FenceRoot
	app.FenceRoot = filepath.Join(home, "fence")
	prevStop := app.AncestryStopPID
	app.AncestryStopPID = strconv.Itoa(os.Getpid())
	t.Cleanup(func() {
		app.FenceRoot = prevFence
		app.AncestryStopPID = prevStop
	})
	// Crews come from the working directory's parents: not the host's.
	t.Chdir(t.TempDir())
	return home
}

// stubTools points rex and amq at a script that fails every call, so a
// test proves a command never reached either.
func stubTools(t *testing.T) {
	t.Helper()
	stub := filepath.Join(t.TempDir(), "stub")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\necho stub called >&2\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COREX_REX", stub)
	t.Setenv("COREX_AMQ", stub)
}

// result is one invocation's exit status and streams.
type result struct {
	code           int
	stdout, stderr string
}

// envelope is the v:2 envelope as a caller decodes it.
type envelope struct {
	OK    bool            `json:"ok"`
	V     int             `json:"v"`
	Data  json.RawMessage `json:"data"`
	Error *struct {
		Code       string         `json:"code"`
		Message    string         `json:"message"`
		Retryable  bool           `json:"retryable"`
		Hint       string         `json:"hint"`
		NextAction *string        `json:"next_action"`
		Details    map[string]any `json:"details"`
	} `json:"error"`
	Meta struct {
		Verb    string `json:"verb"`
		TraceID string `json:"trace_id"`
	} `json:"meta"`
	Warnings []string `json:"warnings"`
}

// invoke runs the CLI in process, off a terminal, with stdin.
func invoke(t *testing.T, stdin string, args ...string) result {
	t.Helper()
	var o, e bytes.Buffer
	var in io.Reader = strings.NewReader(stdin)
	code := run(args, out.Streams{Stdout: &o, Stderr: &e}, os.Getenv, in)
	return result{code: code, stdout: o.String(), stderr: e.String()}
}

// machine runs args and decodes its one envelope line, failing the test
// when machine mode broke its contract: anything on stderr, or anything
// but one JSON line on stdout.
func machine(t *testing.T, args ...string) (int, envelope) {
	t.Helper()
	r := invoke(t, "", args...)
	return r.code, decode(t, args, r)
}

func decode(t *testing.T, args []string, r result) envelope {
	t.Helper()
	if r.stderr != "" {
		t.Errorf("%q: stderr in machine mode: %q", args, r.stderr)
	}
	if strings.Count(r.stdout, "\n") != 1 || !strings.HasSuffix(r.stdout, "\n") {
		t.Errorf("%q: stdout is not one line: %q", args, r.stdout)
	}
	var env envelope
	if err := json.Unmarshal([]byte(r.stdout), &env); err != nil {
		t.Fatalf("%q: stdout is not an envelope: %v\n%s", args, err, r.stdout)
	}
	if env.V != 2 {
		t.Errorf("%q: v=%d", args, env.V)
	}
	if env.OK != (env.Error == nil) {
		t.Errorf("%q: ok=%v with error %+v", args, env.OK, env.Error)
	}
	return env
}

// code is an envelope's error code, "" on success.
func (e envelope) code() string {
	if e.Error == nil {
		return ""
	}
	return e.Error.Code
}

// TestSubprocessBuildWorksOfflineWithIsolatedHome verifies that TestMain keeps
// Go's module and build caches reachable after isolating HOME so black-box
// tests do not hit proxy.golang.org or fail offline.
func TestSubprocessBuildWorksOfflineWithIsolatedHome(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go not on PATH")
	}
	cmd := exec.Command("go", "build", "-ldflags", fenceFlag(), "-o", filepath.Join(t.TempDir(), "corex"), ".")
	cmd.Env = append(os.Environ(), "GOPROXY=off")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("offline go build under isolated HOME failed: %v\n%s", err, out)
	}
}

// fenceFlag builds a test binary on this test's FenceRoot and bounded at this
// test process's ancestry, so the agents and consults it records never reach
// the user's own per-UID registries and outer harnesses above `go test` never
// leak into subprocess checks.
func fenceFlag() string { return fenceFlagAt(app.FenceRoot) }

func fenceFlagAt(fence string) string {
	return "-X github.com/loaful/corex/internal/app.FenceRoot=" + fence +
		" -X github.com/loaful/corex/internal/app.AncestryStopPID=" + strconv.Itoa(os.Getpid())
}
