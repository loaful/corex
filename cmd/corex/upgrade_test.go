package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/install"
)

// An upgrade's `install setup` migrates the state directory in place: the
// unread and read mail an earlier version left under the AMQ root stays
// byte for byte, the directory is stamped current with the digest of the
// hook set setup installed, and a waker it cannot settle is a note, not a
// failure (OWL-30, C-31).
func TestInstallSetupUpgradesStateInPlaceKeepingUnreadMail(t *testing.T) {
	home := isolate(t)
	asTheUser(t)
	stubTools(t) // amq fails every call: the sweep cannot settle a waker
	self := filepath.Join(home, "bin", "corex")
	prev := selfPath
	selfPath = func() (string, error) { return self, nil }
	t.Cleanup(func() { selfPath = prev })
	state := os.Getenv("COREX_HOME")
	root := filepath.Join(state, "amq-root")
	mail := map[string]string{
		filepath.Join(root, "agents", "claude-01", "inbox", "new", "2026-12-18T00-00-00.000Z_pid1_aaaaaaaa.md"): "---json\n{\"schema\":1,\"id\":\"a\"}\n---\nunread\n",
		filepath.Join(root, "agents", "claude-01", "inbox", "cur", "2026-12-17T00-00-00.000Z_pid1_bbbbbbbb.md"): "---json\n{\"schema\":1,\"id\":\"b\"}\n---\nread\n",
		filepath.Join(root, "meta", "config.json"):                                                              `{"agents":["claude-01"]}`,
	}
	for p, body := range mail {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		code, env := machine(t, "install", "setup", "--agent", "claude")
		if code != 0 {
			t.Fatalf("setup: exit %d %s %+v", code, env.Data, env.Error)
		}
		if !strings.Contains(string(env.Data), "The waker of claude-01 was not settled") {
			t.Errorf("setup did not report the waker it could not settle: %s", env.Data)
		}
		for p, body := range mail {
			if b, err := os.ReadFile(p); err != nil || string(b) != body {
				t.Fatalf("%s after setup: %q %v", p, b, err)
			}
		}
		raw, err := os.ReadFile(filepath.Join(state, "state-version.json"))
		if err != nil {
			t.Fatal(err)
		}
		var st struct {
			Version int               `json:"version"`
			Hooks   map[string]string `json:"hooks"`
		}
		if err := json.Unmarshal(raw, &st); err != nil || st.Version != 1 || st.Hooks["claude"] != install.HookDigest(core.Claude) || len(st.Hooks) != 1 {
			t.Fatalf("the stamp %s %v", raw, err)
		}
	}
}

// install setup over state a later corex wrote, or a stamp that does not
// decode, refuses (exit 5) before it writes anything: no hook, skill, or
// trust book moves, in a dry run or not (review S3-2, S3-4).
func TestInstallSetupRefusesStateItCannotMigrateBeforeAnyWrite(t *testing.T) {
	for _, c := range []struct{ raw, reason string }{{`{"version":99}`, "state_newer"}, {`{`, "state_stamp_undecodable"}} {
		t.Run(c.reason, func(t *testing.T) {
			home := isolate(t)
			asTheUser(t)
			stubTools(t)
			self := filepath.Join(home, "bin", "corex")
			prev := selfPath
			selfPath = func() (string, error) { return self, nil }
			t.Cleanup(func() { selfPath = prev })
			state := os.Getenv("COREX_HOME")
			if err := os.MkdirAll(state, 0o700); err != nil {
				t.Fatal(err)
			}
			legacy := filepath.Join(state, "trust.json")
			if err := os.WriteFile(legacy, []byte(`{"grants":[],"roots":[]}`), 0o600); err != nil {
				t.Fatal(err)
			}
			stamp := filepath.Join(state, "state-version.json")
			if err := os.WriteFile(stamp, []byte(c.raw), 0o600); err != nil {
				t.Fatal(err)
			}
			for _, args := range [][]string{{"install", "setup", "--agent", "claude", "--dry-run"}, {"install", "setup", "--agent", "claude"}} {
				code, env := machine(t, args...)
				if code != 5 || env.Error == nil || env.Error.Code != "failed_precondition" || env.Error.Details["reason"] != c.reason || env.Error.NextAction == nil {
					t.Fatalf("%v: exit %d %+v", args, code, env.Error)
				}
			}
			for _, p := range []string{filepath.Join(home, ".claude", "settings.json"), filepath.Join(home, ".claude", "skills"), filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "corex", "trust.json")} {
				if _, err := os.Stat(p); err == nil {
					t.Errorf("setup wrote %s", p)
				}
			}
			if _, err := os.Stat(legacy); err != nil {
				t.Errorf("the legacy book moved: %v", err)
			}
			if b, _ := os.ReadFile(stamp); string(b) != c.raw {
				t.Errorf("the stamp changed: %s", b)
			}
		})
	}
}
