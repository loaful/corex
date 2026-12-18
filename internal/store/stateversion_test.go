package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// A read never writes a stamp, and tells absent, unstamped, current,
// earlier, later, and undecodable stamps apart; MigrateState stamps a
// fresh or unstamped directory current whatever it holds (a fresh
// install's first trust grant writes logs/trust.log before anything else)
// and leaves a later version's stamp exactly as it was.
func TestStateStamp(t *testing.T) {
	p := Paths{Home: filepath.Join(t.TempDir(), "state")}
	read := func() StateStamp {
		t.Helper()
		st, err := p.ReadStateStamp()
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	if st := read(); st.Status != StampAbsent {
		t.Fatalf("no directory: %+v", st)
	}
	if err := os.MkdirAll(p.Logs(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(p.Logs(), "trust.log"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if st := read(); st.Status != StampUnstamped {
		t.Fatalf("state without a stamp: %+v", st)
	}
	if st := read(); st.Status != StampUnstamped {
		t.Fatalf("a read stamped the directory: %+v", st)
	}
	st, applied, err := p.MigrateState(context.Background())
	if err != nil || st.Status != StampCurrent || st.Version != StateVersion || len(applied) != 0 {
		t.Fatalf("MigrateState = %+v %q, %v", st, applied, err)
	}
	if st := read(); st.Status != StampCurrent {
		t.Fatalf("after the stamp: %+v", st)
	}
	if err := os.WriteFile(p.stateStamp(), []byte(`{"version":99}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if st, _, err := p.MigrateState(context.Background()); err == nil || st.Status != StampNewer || st.Version != 99 {
		t.Fatalf("MigrateState over a later version = %+v, %v", st, err)
	}
	if b, _ := os.ReadFile(p.stateStamp()); string(b) != `{"version":99}` {
		t.Fatalf("a later version's stamp was overwritten: %s", b)
	}
	for _, raw := range []string{"{", `{"version":0}`} {
		if err := os.WriteFile(p.stateStamp(), []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		if st := read(); st.Status != StampOther {
			t.Fatalf("undecodable stamp %s: %+v", raw, st)
		}
		if _, _, err := p.MigrateState(context.Background()); err == nil {
			t.Fatalf("MigrateState over %s", raw)
		}
		if b, _ := os.ReadFile(p.stateStamp()); string(b) != raw {
			t.Fatalf("an undecodable stamp was overwritten: %s", b)
		}
	}
	fresh := Paths{Home: filepath.Join(t.TempDir(), "fresh")}
	if st, _, err := fresh.MigrateState(context.Background()); err != nil || st.Status != StampCurrent {
		t.Fatalf("a fresh directory: %+v %v", st, err)
	}
}

// unreadMail plants one unread and one read message in the shared AMQ
// root, as amq keeps them, and returns a check that both are still there
// byte for byte.
func unreadMail(t *testing.T, p Paths) func() {
	t.Helper()
	files := map[string]string{
		filepath.Join(p.Root(), "agents", "claude-01", "inbox", "new", "2026-12-18T00-00-00.000Z_pid1_aaaaaaaa.md"): "---json\n{\"schema\":1,\"id\":\"a\"}\n---\nunread body\n",
		filepath.Join(p.Root(), "agents", "claude-01", "inbox", "cur", "2026-12-17T00-00-00.000Z_pid1_bbbbbbbb.md"): "---json\n{\"schema\":1,\"id\":\"b\"}\n---\nread body\n",
		filepath.Join(p.Root(), "meta", "config.json"):                                                              `{"agents":["claude-01"]}`,
	}
	for path, body := range files {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return func() {
		t.Helper()
		for path, body := range files {
			if b, err := os.ReadFile(path); err != nil || string(b) != body {
				t.Errorf("%s after the migration: %q %v", path, b, err)
			}
		}
	}
}

// An upgrade migrates the state in place, a step at a time from the
// version its stamp names, and keeps the AMQ root's mail byte for byte. A
// step that fails leaves the stamp at the last version it reached, and the
// next run finishes from there; a version no step leads on from is
// refused, changing nothing. Recorded hook digests ride along.
func TestMigrateStateInPlaceKeepsUnreadMail(t *testing.T) {
	p := Paths{Home: filepath.Join(t.TempDir(), "state")}
	mailKept := unreadMail(t, p)
	if err := p.writeStamp(1, map[string]string{"claude": "sha256:old"}); err != nil {
		t.Fatal(err)
	}
	var ran []int
	fail := true
	steps := []stateMigration{
		{From: 1, What: "rename x to y", Apply: func(p Paths) error {
			ran = append(ran, 1)
			return os.WriteFile(filepath.Join(p.Home, "y"), []byte("2"), 0o600)
		}},
		{From: 2, What: "add z", Apply: func(p Paths) error {
			ran = append(ran, 2)
			if fail {
				return errors.New("disk full")
			}
			return os.WriteFile(filepath.Join(p.Home, "z"), []byte("3"), 0o600)
		}},
	}
	st, applied, err := p.migrateState(context.Background(), 3, steps)
	if err == nil || st.Version != 2 || !slices.Equal(applied, []string{"rename x to y"}) {
		t.Fatalf("a step that fails: %+v %q %v", st, applied, err)
	}
	if got, _ := p.readStateStamp(StateStamp{Path: p.stateStamp(), Want: 3}); got.Version != 2 || got.Status != StampOlder || got.Hooks["claude"] != "sha256:old" {
		t.Fatalf("the stamp after a failed step: %+v", got)
	}
	mailKept()
	fail = false
	st, applied, err = p.migrateState(context.Background(), 3, steps)
	if err != nil || st.Version != 3 || st.Status != StampCurrent || !slices.Equal(applied, []string{"add z"}) || !slices.Equal(ran, []int{1, 2, 2}) {
		t.Fatalf("the rerun: %+v %q %v (ran %v)", st, applied, err, ran)
	}
	for _, f := range []string{"y", "z"} {
		if _, err := os.Stat(filepath.Join(p.Home, f)); err != nil {
			t.Errorf("step output %s: %v", f, err)
		}
	}
	mailKept()

	// No step from version 3 to 4: refused, stamp and state as they were.
	if st, applied, err := p.migrateState(context.Background(), 4, steps); err == nil || st.Version != 3 || len(applied) != 0 {
		t.Fatalf("a gap in the steps: %+v %q %v", st, applied, err)
	}
	mailKept()
}

// An unstamped directory is the layout before stamps, version 1: stamped
// as it is, then brought forward like any version-1 state, its mail kept.
func TestMigrateStateFromUnstamped(t *testing.T) {
	p := Paths{Home: filepath.Join(t.TempDir(), "state")}
	mailKept := unreadMail(t, p)
	st, applied, err := p.migrateState(context.Background(), 2, []stateMigration{{From: 1, What: "step", Apply: func(Paths) error { return nil }}})
	if err != nil || st.Version != 2 || st.Status != StampCurrent || !slices.Equal(applied, []string{"step"}) {
		t.Fatalf("from unstamped: %+v %q %v", st, applied, err)
	}
	mailKept()
}

// StampHooks records one kind's digest and keeps the others'; it refuses a
// stamp that is not current.
func TestStampHooks(t *testing.T) {
	p := Paths{Home: filepath.Join(t.TempDir(), "state")}
	if err := p.StampHooks(context.Background(), map[string]string{"claude": "sha256:a"}); err == nil {
		t.Fatal("hooks stamped on absent state")
	}
	if _, _, err := p.MigrateState(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := p.StampHooks(context.Background(), map[string]string{"claude": "sha256:a", "codex": "sha256:b"}); err != nil {
		t.Fatal(err)
	}
	if err := p.StampHooks(context.Background(), map[string]string{"claude": "sha256:c"}); err != nil {
		t.Fatal(err)
	}
	st, err := p.ReadStateStamp()
	if err != nil || st.Status != StampCurrent || st.Hooks["claude"] != "sha256:c" || st.Hooks["codex"] != "sha256:b" {
		t.Fatalf("the stamp %+v %v", st, err)
	}
}

// Setups for different harnesses that record their hook digests at once
// keep every one (review S3-3).
func TestStampHooksConcurrentlyKeepsEveryRecord(t *testing.T) {
	p := Paths{Home: filepath.Join(t.TempDir(), "state")}
	if _, _, err := p.MigrateState(context.Background()); err != nil {
		t.Fatal(err)
	}
	const n = 16
	errs := make(chan error, n)
	for i := range n {
		go func() {
			errs <- p.StampHooks(context.Background(), map[string]string{fmt.Sprintf("kind-%02d", i): "sha256:x"})
		}()
	}
	for range n {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	st, err := p.ReadStateStamp()
	if err != nil || st.Status != StampCurrent || len(st.Hooks) != n {
		t.Fatalf("%d of %d records kept: %+v %v", len(st.Hooks), n, st, err)
	}
}
