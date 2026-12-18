package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/install"
	"github.com/loaful/corex/internal/store"
)

// A SessionStart warns, and still adopts, unless the hooks install setup
// recorded for its harness are the ones this binary installs: a recorded
// mismatch says so, and no record at all (no stamp, or a stamp an earlier
// setup wrote without hook versions, review S3-1) says they are unverified.
// Another harness's mismatch, and a later corex's stamp, say nothing here
// (OWL-30, C-31).
func TestSessionStartWarnsOfHooksSetupHasNotUpgraded(t *testing.T) {
	start := func(t *testing.T, stamp func(store.Paths)) string {
		t.Helper()
		e := fixture(t, &fakeTerm{state: "idle"})
		e.AMQ = &amq.Fake{}
		stamp(e.Paths)
		r, err := e.Hook(context.Background(), EventSessionStart, core.Codex, Location{Block: block}, HookInput{SessionID: "s1"})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(r.Notice, "AMQ: you are codex") {
			t.Fatalf("no identity: %q", r.Notice)
		}
		return r.Notice
	}
	current := func(t *testing.T) func(store.Paths) {
		return func(p store.Paths) {
			if _, _, err := p.MigrateState(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
	}
	hooks := func(t *testing.T, digests map[string]string) func(store.Paths) {
		return func(p store.Paths) {
			current(t)(p)
			if err := p.StampHooks(context.Background(), digests); err != nil {
				t.Fatal(err)
			}
		}
	}
	const warn = "ask the user to run `corex install setup`"
	const unverified = "the codex hooks installed are unverified"
	legacy := func(p store.Paths) {
		if err := os.MkdirAll(p.Home, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(p.Home, "state-version.json"), []byte(`{"version":1}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	later := func(p store.Paths) {
		if err := os.WriteFile(filepath.Join(p.Home, "state-version.json"), []byte(`{"version":99}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		name  string
		stamp func(store.Paths)
		want  string
	}{
		{"no stamp", func(store.Paths) {}, unverified},
		{"an earlier setup's stamp", legacy, unverified},
		{"no record", current(t), unverified},
		{"a later corex's stamp", later, ""},
		{"this binary's hooks", hooks(t, map[string]string{"codex": install.HookDigest(core.Codex)}), ""},
		{"another harness's mismatch", hooks(t, map[string]string{"codex": install.HookDigest(core.Codex), "claude": "sha256:old"}), ""},
		{"an earlier binary's hooks", hooks(t, map[string]string{"codex": "sha256:old"}), "the codex hooks installed are not the ones this corex installs"},
	} {
		t.Run(c.name, func(t *testing.T) {
			n := start(t, c.stamp)
			if c.want == "" && strings.Contains(n, warn) {
				t.Fatalf("warned: %q", n)
			}
			if c.want != "" && (!strings.Contains(n, c.want) || !strings.Contains(n, warn)) {
				t.Fatalf("no warning %q in %q", c.want, n)
			}
		})
	}
}

// Each harness's hook digest names its own hook set and leaves the
// binary's path out.
func TestHookDigestsDiffer(t *testing.T) {
	seen := map[string]core.Kind{}
	for _, k := range []core.Kind{core.Claude, core.Codex, core.Agy, core.Pi} {
		d := install.HookDigest(k)
		if !strings.HasPrefix(d, "sha256:") || d != install.HookDigest(k) {
			t.Fatalf("%s: %q", k, d)
		}
		if other, dup := seen[d]; dup {
			t.Fatalf("%s and %s share a digest", k, other)
		}
		seen[d] = k
	}
}
