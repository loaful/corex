package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
		{"no rex", fakeProbes(fmt.Errorf("%w: gone", rex.ErrNoBinary), nil, nil, "0.272.0", nil), "fail", "ok", "COREX_REX"},
		{"rex down", fakeProbes(nil, fmt.Errorf("%w: refused", rex.ErrUnreachable), nil, "0.272.0", nil), "warn", "ok", "Rex terminal"},
		{"no amq", fakeProbes(nil, nil, fmt.Errorf("%w on PATH", amq.ErrNoBinary), "", nil), "ok", "fail", "COREX_AMQ"},
		{"old amq", fakeProbes(nil, nil, nil, "0.171.0", fmt.Errorf("%w (found amq 0.171.0)", amq.ErrAmqTooOld)), "ok", "fail", "brew upgrade amq"},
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
	if c := stamp("state"); c.Status != "fail" || !strings.Contains(c.Summary, "version 99") || !strings.Contains(c.Fix, "remove "+paths.Home) {
		t.Errorf("another version's state: %+v", c)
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
	notes := setupState(ctx, paths, gate, true)
	if len(notes) != 1 || !strings.Contains(notes[0], "Would move") {
		t.Fatalf("dry-run notes %q", notes)
	}
	if _, err := os.Stat(legacy); err != nil {
		t.Fatalf("the dry run moved the book: %v", err)
	}
	if st, _ := paths.ReadStateStamp(); st.Status != store.StampUnstamped {
		t.Fatalf("the dry run stamped the state directory: %+v", st)
	}
	notes = setupState(ctx, paths, gate, false)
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
	if notes := setupState(ctx, paths, gate, false); len(notes) != 0 {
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
