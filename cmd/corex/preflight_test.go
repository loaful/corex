package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
	"github.com/loaful/corex/internal/trust"
)

func fakeProbes(rexErr, serverErr, amqErr error, version string, versionErr error) runtimeProbes {
	return runtimeProbes{
		rexBin:     func() (string, error) { return "/bin/rex", rexErr },
		rexServer:  func(context.Context, string) error { return serverErr },
		amqBin:     func() (string, error) { return "/bin/amq", amqErr },
		amqVersion: func(context.Context, string) (string, error) { return version, versionErr },
	}
}

func checkNamed(t *testing.T, checks []runtimeCheck, name string) runtimeCheck {
	t.Helper()
	for _, c := range checks {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("no %s check in %+v", name, checks)
	return runtimeCheck{}
}

// install status's checks say what keeps the hooks from working, and how to
// fix it, without failing the command.
func TestRuntimeChecks(t *testing.T) {
	dir := t.TempDir()
	paths := store.Paths{Home: filepath.Join(dir, "state")}
	gate := trust.Gate{Config: filepath.Join(dir, "config"), State: paths.Home}
	ctx := context.Background()
	for _, c := range []struct {
		name          string
		p             runtimeProbes
		rex, amq, fix string
	}{
		{"healthy", fakeProbes(nil, nil, nil, "0.272.0", nil), "ok", "ok", ""},
		{"at min amq", fakeProbes(nil, nil, nil, amq.MinVersion, nil), "ok", "ok", ""},
		{"at tested amq", fakeProbes(nil, nil, nil, amq.TestedVersion, nil), "ok", "ok", ""},
		{"newer than tested amq", fakeProbes(nil, nil, nil, "0.281.0", nil), "ok", "warn", "COREX_REAL=1 go test ./..."},
		{"no rex", fakeProbes(fmt.Errorf("%w: gone", rex.ErrNoBinary), nil, nil, "0.272.0", nil), "fail", "ok", "COREX_REX"},
		{"rex down", fakeProbes(nil, fmt.Errorf("%w: refused", rex.ErrUnreachable), nil, "0.272.0", nil), "warn", "ok", "Rex terminal"},
		{"no amq", fakeProbes(nil, nil, fmt.Errorf("%w on PATH", amq.ErrNoBinary), "", nil), "ok", "fail", "COREX_AMQ"},
		{"old amq", fakeProbes(nil, nil, nil, "0.201.9", fmt.Errorf("%w (found amq 0.201.9)", amq.ErrAmqTooOld)), "ok", "fail", "brew upgrade amq"},
		{"unknown amq", fakeProbes(nil, nil, nil, "", errors.New("amq --version printed no version")), "ok", "warn", "amq --version"},
	} {
		checks := runtimeChecks(ctx, c.p, paths, gate)
		r, a := checkNamed(t, checks, "rex"), checkNamed(t, checks, "amq")
		if r.Status != c.rex || a.Status != c.amq {
			t.Errorf("%s: rex %s amq %s, want %s %s", c.name, r.Status, a.Status, c.rex, c.amq)
		}
		if c.fix != "" && !strings.Contains(r.Fix+a.Fix, c.fix) {
			t.Errorf("%s: fixes %q %q lack %q", c.name, r.Fix, a.Fix, c.fix)
		}
	}
	stamp := func(st string) runtimeCheck {
		t.Helper()
		return checkNamed(t, runtimeChecks(ctx, fakeProbes(nil, nil, nil, "0.272.0", nil), paths, gate), st)
	}
	if c := stamp("state"); c.Status != "ok" || !strings.Contains(c.Summary, "no state yet") {
		t.Errorf("absent state: %+v", c)
	}
	if err := os.MkdirAll(paths.Logs(), 0o700); err != nil {
		t.Fatal(err)
	}
	if c := stamp("state"); c.Status != "warn" || !strings.Contains(c.Fix, "corex install setup") {
		t.Errorf("unstamped state: %+v", c)
	}
	if err := os.WriteFile(filepath.Join(paths.Home, "state-version.json"), []byte(`{"version":99}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// A later version's state is left as it is: never "remove it" (OWL-30).
	if c := stamp("state"); c.Status != "fail" || !strings.Contains(c.Summary, "version 99") || !strings.Contains(c.Fix, "a later one") || strings.Contains(c.Fix, "remove") {
		t.Errorf("a later version's state: %+v", c)
	}
	if err := os.WriteFile(filepath.Join(paths.Home, "state-version.json"), []byte(`{`), 0o600); err != nil {
		t.Fatal(err)
	}
	if c := stamp("state"); c.Status != "fail" || !strings.Contains(c.Summary, "does not decode") {
		t.Errorf("an undecodable stamp: %+v", c)
	}
	if err := os.WriteFile(filepath.Join(paths.Home, "state-version.json"), []byte(`{"version":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if c := stamp("trust"); c.Status != "ok" {
		t.Errorf("no legacy book: %+v", c)
	}
	if err := os.WriteFile(filepath.Join(paths.Home, "trust.json"), []byte(`{"grants":[],"roots":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if c := stamp("trust"); c.Status != "warn" || !strings.Contains(c.Fix, "install setup") {
		t.Errorf("legacy book pending: %+v", c)
	}
}

// install setup moves a legacy folder-trust book and stamps the state
// directory; its dry run only says it would move the book.
func TestSetupStateMovesTheBookAndStamps(t *testing.T) {
	dir := t.TempDir()
	paths := store.Paths{Home: filepath.Join(dir, "state")}
	gate := trust.Gate{Config: filepath.Join(dir, "config"), State: paths.Home}
	if err := os.MkdirAll(paths.Home, 0o700); err != nil {
		t.Fatal(err)
	}
	legacy := filepath.Join(paths.Home, "trust.json")
	if err := os.WriteFile(legacy, []byte(`{"grants":[],"roots":[{"path":"/src","at":"2026-12-01T00:00:00Z"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	notes := setupState(ctx, paths, gate, true, nil, nil)
	if len(notes) != 2 || !strings.Contains(notes[0], "Would move") || !strings.Contains(notes[1], "Would migrate the state directory") {
		t.Fatalf("dry-run notes %q", notes)
	}
	if _, err := os.Stat(legacy); err != nil {
		t.Fatalf("the dry run moved the book: %v", err)
	}
	if st, _ := paths.ReadStateStamp(); st.Status != store.StampUnstamped {
		t.Fatalf("the dry run stamped the state directory: %+v", st)
	}
	notes = setupState(ctx, paths, gate, false, nil, nil)
	if len(notes) != 1 || !strings.Contains(notes[0], "Moved the folder-trust book") {
		t.Fatalf("notes %q", notes)
	}
	if _, err := os.Stat(legacy); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the legacy book is still there: %v", err)
	}
	if roots, err := gate.Roots(); err != nil || len(roots) != 1 || roots[0].Path != "/src" {
		t.Fatalf("roots after the move %v, %v", roots, err)
	}
	if st, _ := paths.ReadStateStamp(); st.Status != store.StampCurrent {
		t.Fatalf("setup did not stamp the state directory: %+v", st)
	}
	if notes := setupState(ctx, paths, gate, false, nil, nil); len(notes) != 0 {
		t.Fatalf("a second setup said %q", notes)
	}
}

// The pre-rename directories are named, never read or removed.
func TestLegacyDirNotes(t *testing.T) {
	home := t.TempDir()
	getenv := func(k string) string {
		if k == "HOME" {
			return home
		}
		return ""
	}
	if n := legacyDirNotes(getenv, "/c"); len(n) != 0 {
		t.Fatalf("notes with no legacy directories: %q", n)
	}
	for _, d := range []string{filepath.Join(home, ".config", "rex-amq-adapter"), filepath.Join(home, ".local", "state", "rex-amq-adapter")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	n := legacyDirNotes(getenv, "/c")
	if len(n) != 2 || !strings.Contains(n[0], "config.toml") || !strings.Contains(n[1], "amq wake") {
		t.Fatalf("notes %q", n)
	}
}

// The commands run the checks: install status reports a row for rex, amq,
// the state stamp, and the trust book, and install setup moves the legacy
// book and stamps the state directory, which its dry run does not
// (review S1-8).
func TestInstallStatusAndSetupRunTheStateChecks(t *testing.T) {
	home := isolate(t)
	asTheUser(t)
	stubTools(t)
	self := filepath.Join(home, "bin", "corex")
	prev := selfPath
	selfPath = func() (string, error) { return self, nil }
	t.Cleanup(func() { selfPath = prev })
	state := os.Getenv("COREX_HOME")
	legacy := filepath.Join(state, "trust.json")
	book := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "corex", "trust.json")
	stamp := filepath.Join(state, "state-version.json")
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacy, []byte(`{"roots":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	checks := func() map[string]string {
		t.Helper()
		code, env := machine(t, "install", "status", "--agent", "pi")
		var d struct {
			Checks []runtimeCheck `json:"checks"`
		}
		if err := json.Unmarshal(env.Data, &d); code != 0 || err != nil {
			t.Fatalf("install status: exit %d %v %s %+v", code, err, env.Data, env.Error)
		}
		got := map[string]string{}
		var names []string
		for _, c := range d.Checks {
			got[c.Name] = c.Status
			names = append(names, c.Name)
		}
		if strings.Join(names, ",") != "rex,amq,state,trust" {
			t.Fatalf("checks %v", names)
		}
		return got
	}
	if got := checks(); got["trust"] != "warn" {
		t.Fatalf("before setup: %v", got)
	}
	if code, env := machine(t, "install", "setup", "--agent", "pi", "--dry-run"); code != 0 || !strings.Contains(string(env.Data), "Would move the folder-trust book") {
		t.Fatalf("setup --dry-run: exit %d %s", code, env.Data)
	}
	for _, p := range []string{book, stamp} {
		if _, err := os.Stat(p); err == nil {
			t.Fatalf("the dry run wrote %s", p)
		}
	}
	if code, env := machine(t, "install", "setup", "--agent", "pi"); code != 0 {
		t.Fatalf("setup: exit %d %s", code, env.Data)
	}
	for _, p := range []string{book, stamp} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("setup did not write %s: %v", p, err)
		}
	}
	if _, err := os.Stat(legacy); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("setup left the legacy book: %v", err)
	}
	if got := checks(); got["trust"] != "ok" || got["state"] != "ok" {
		t.Fatalf("after setup: %v", got)
	}
}

// A probe that does not let go when its budget ends (a binary wrapper whose
// child holds its output open) does not hold install status past it: each
// row reports the probe that did not answer (review S1-5).
func TestRuntimeChecksStopWaitingAtTheBudget(t *testing.T) {
	prev := preflightTimeout
	preflightTimeout = 50 * time.Millisecond
	t.Cleanup(func() { preflightTimeout = prev })
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	p := fakeProbes(nil, nil, nil, "0.272.0", nil)
	p.rexServer = func(context.Context, string) error { <-release; return nil }
	p.amqVersion = func(context.Context, string) (string, error) { <-release; return "0.272.0", nil }
	dir := t.TempDir()
	paths := store.Paths{Home: filepath.Join(dir, "state")}
	start := time.Now()
	checks := runtimeChecks(context.Background(), p, paths, trust.Gate{Config: filepath.Join(dir, "config"), State: paths.Home})
	if took := time.Since(start); took > time.Second {
		t.Fatalf("status waited %s on probes past a 50ms budget", took)
	}
	for _, name := range []string{"rex", "amq"} {
		if c := checkNamed(t, checks, name); c.Status != "warn" || !strings.Contains(c.Summary, "no answer within") {
			t.Errorf("%s: %+v", name, c)
		}
	}
}

// Install status never calls a book ok that removing the state directory
// would remove, and names a damaged book ahead of the move that waits on
// it; setup's dry run judges the move as setup does (review S1-1, S1-3,
// S1-4, second round).
func TestTrustCheckJudgesTheBooksAsTheMoveDoes(t *testing.T) {
	t.Run("config inside state", func(t *testing.T) {
		dir := t.TempDir()
		state := filepath.Join(dir, "state")
		if err := os.MkdirAll(state, 0o700); err != nil {
			t.Fatal(err)
		}
		config := filepath.Join(dir, "config")
		if err := os.Symlink(state, config); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(state, "trust.json"), []byte(`{"roots":[]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if c := trustBookCheck(trust.Gate{Config: config, State: state}); c.Status != "warn" || !strings.Contains(c.Summary, "state directory") {
			t.Fatalf("%+v, want a warning that a state wipe removes the book", c)
		}
	})
	damaged := func(t *testing.T) trust.Gate {
		dir := t.TempDir()
		g := trust.Gate{Config: filepath.Join(dir, "config"), State: filepath.Join(dir, "state")}
		for _, d := range []string{g.Config, g.State} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(g.State, "trust.json"), []byte(`{"roots":[]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(g.Config, "trust.json"), []byte("{broken"), 0o600); err != nil {
			t.Fatal(err)
		}
		return g
	}
	t.Run("damaged config with a legacy book", func(t *testing.T) {
		if c := trustBookCheck(damaged(t)); c.Status != "fail" {
			t.Fatalf("%+v, want the damaged book failed ahead of the waiting move", c)
		}
	})
	t.Run("setup dry run", func(t *testing.T) {
		g := damaged(t)
		notes := setupState(context.Background(), store.Paths{Home: g.State}, g, true, nil, nil)
		if got := strings.Join(notes, "\n"); !strings.Contains(got, "Would not move") || strings.Contains(got, "Would move") {
			t.Fatalf("dry-run notes %q, want the refusal setup would meet", got)
		}
	})
}

// A probe that answered is never reported as one that did not, however its
// answer and the budget's end race (review S1-5, second round).
func TestBoundedReturnsAnAnswerThatCame(t *testing.T) {
	for i := range 20000 {
		v, err := bounded(context.Background(), func(context.Context) (string, error) { return "0.272.0", nil })
		if err != nil || v != "0.272.0" {
			t.Fatalf("iteration %d: %q, %v", i, v, err)
		}
	}
}

// Preflight warns (never fails) when installed amq is strictly newer than
// amq.TestedVersion, naming both versions and hinting to review the amq
// changelog and run COREX_REAL=1 go test ./...; installed == TestedVersion
// stays ok through both amqCheck and `corex install status`.
func TestAmqPreflightWarnsWhenNewerThanTestedVersion(t *testing.T) {
	ctx := context.Background()
	for _, newer := range []string{"0.280.1", "0.281.0", "1.0.0"} {
		c := amqCheck(ctx, fakeProbes(nil, nil, nil, newer, nil))
		if c.Status != "warn" {
			t.Fatalf("amq %s: status=%q, want warn (%+v)", newer, c.Status, c)
		}
		for _, want := range []string{newer, amq.TestedVersion} {
			if !strings.Contains(c.Summary, want) {
				t.Errorf("amq %s summary %q lacks %q", newer, c.Summary, want)
			}
		}
		for _, want := range []string{"changelog", "COREX_REAL=1 go test ./..."} {
			if !strings.Contains(c.Fix, want) {
				t.Errorf("amq %s fix %q lacks %q", newer, c.Fix, want)
			}
		}
	}

	// End-to-end via `corex install status --agent pi --json` with fake amq binaries.
	for _, tc := range []struct {
		name       string
		ver        string
		wantStatus string
	}{
		{"tested", amq.TestedVersion, "ok"},
		{"newer", "0.281.0", "warn"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := isolate(t)
			asTheUser(t)
			stubTools(t)
			self := filepath.Join(home, "bin", "corex")
			prev := selfPath
			selfPath = func() (string, error) { return self, nil }
			t.Cleanup(func() { selfPath = prev })
			fakeAmq := filepath.Join(t.TempDir(), "amq")
			if err := os.WriteFile(fakeAmq, []byte("#!/bin/sh\necho "+tc.ver+"\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("COREX_AMQ", fakeAmq)
			code, env := machine(t, "install", "status", "--agent", "pi")
			var d struct {
				Checks []runtimeCheck `json:"checks"`
			}
			if err := json.Unmarshal(env.Data, &d); code != 0 || err != nil {
				t.Fatalf("install status (%s): exit %d %v %s %+v", tc.ver, code, err, env.Data, env.Error)
			}
			c := checkNamed(t, d.Checks, "amq")
			if c.Status != tc.wantStatus {
				t.Fatalf("install status amq=%s: %+v, want status %q", tc.ver, c, tc.wantStatus)
			}
			if tc.wantStatus == "warn" {
				if !strings.Contains(c.Summary, tc.ver) || !strings.Contains(c.Summary, amq.TestedVersion) {
					t.Errorf("summary %q must name both %s and %s", c.Summary, tc.ver, amq.TestedVersion)
				}
				if !strings.Contains(c.Fix, "changelog") || !strings.Contains(c.Fix, "COREX_REAL=1 go test ./...") {
					t.Errorf("fix %q lacks changelog / COREX_REAL=1 hint", c.Fix)
				}
			}
		})
	}
}

// Preflight enforces amq.MinVersion end-to-end through `corex install status`:
// versions older than MinVersion (including the previous 0.172.0 floor and
// 0.201.9) fail naming MinVersion and the upgrade command, while MinVersion
// itself passes.
func TestAmqPreflightEnforcesMinVersion(t *testing.T) {
	for _, tc := range []struct {
		name       string
		ver        string
		wantStatus string
	}{
		{"old floor 0.172.0", "0.172.0", "fail"},
		{"just below min", "0.201.9", "fail"},
		{"at min", amq.MinVersion, "ok"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := isolate(t)
			asTheUser(t)
			stubTools(t)
			self := filepath.Join(home, "bin", "corex")
			prev := selfPath
			selfPath = func() (string, error) { return self, nil }
			t.Cleanup(func() { selfPath = prev })
			fakeAmq := filepath.Join(t.TempDir(), "amq")
			if err := os.WriteFile(fakeAmq, []byte("#!/bin/sh\necho "+tc.ver+"\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("COREX_AMQ", fakeAmq)
			code, env := machine(t, "install", "status", "--agent", "pi")
			var d struct {
				Checks []runtimeCheck `json:"checks"`
			}
			if err := json.Unmarshal(env.Data, &d); code != 0 || err != nil {
				t.Fatalf("install status (%s): exit %d %v %s %+v", tc.ver, code, err, env.Data, env.Error)
			}
			c := checkNamed(t, d.Checks, "amq")
			if c.Status != tc.wantStatus {
				t.Fatalf("install status amq=%s: %+v, want status %q", tc.ver, c, tc.wantStatus)
			}
			if !strings.Contains(c.Summary, tc.ver) || !strings.Contains(c.Summary, amq.MinVersion) {
				t.Errorf("summary %q must name both %s and %s", c.Summary, tc.ver, amq.MinVersion)
			}
			if tc.wantStatus == "ok" && !strings.Contains(c.Summary, "needs >= "+amq.MinVersion) {
				t.Errorf("summary %q lacks floor requirement %q", c.Summary, "needs >= "+amq.MinVersion)
			}
			if tc.wantStatus == "fail" && !strings.Contains(c.Fix, "brew upgrade amq") {
				t.Errorf("fix %q lacks brew upgrade amq", c.Fix)
			}
		})
	}
}

// State a later corex wrote, or a stamp that does not decode, is refused
// before setup changes anything in it: the legacy trust book stays where
// it is (review S3-2).
func TestSetupStateRefusesStateItCannotMigrateFirst(t *testing.T) {
	for _, raw := range []string{`{"version":99}`, `{`} {
		dir := t.TempDir()
		paths := store.Paths{Home: filepath.Join(dir, "state")}
		gate := trust.Gate{Config: filepath.Join(dir, "config"), State: paths.Home}
		if err := os.MkdirAll(paths.Home, 0o700); err != nil {
			t.Fatal(err)
		}
		legacy := filepath.Join(paths.Home, "trust.json")
		if err := os.WriteFile(legacy, []byte(`{"grants":[],"roots":[]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(paths.Home, "state-version.json"), []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, dry := range []bool{true, false} {
			notes := setupState(context.Background(), paths, gate, dry, map[string]string{"claude": "sha256:x"}, nil)
			if len(notes) != 1 || !strings.Contains(notes[0], "nothing in") || strings.Contains(notes[0], "Moved") {
				t.Fatalf("%s dry=%v: notes %q", raw, dry, notes)
			}
		}
		if _, err := os.Stat(legacy); err != nil {
			t.Fatalf("%s: the legacy book moved: %v", raw, err)
		}
		if _, err := os.Stat(filepath.Join(gate.Config, "trust.json")); err == nil {
			t.Fatalf("%s: a book was written to the config directory", raw)
		}
		if b, _ := os.ReadFile(filepath.Join(paths.Home, "state-version.json")); string(b) != raw {
			t.Fatalf("the stamp changed: %s", b)
		}
	}
}
