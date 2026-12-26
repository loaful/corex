package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/loaful/corex/internal/amq"
)

// AC 7 (S7) end-to-end on the real binary, real Rex server, and real amq wake
// waker:
//   - A hook reply resolves bare "corex" iff the hook process's PATH
//     resolves that name to this exact binary (including a symlink), and the
//     absolute path otherwise (stale copy, older build, missing, empty PATH).
//   - A real doorbell inject resolves against the waker's PATH (inherited from
//     the spawner that started the waker, NOT the recipient agent's shell PATH).
//   - An absolute path too long for any form on one row (core.MailSentence)
//     types no doorbell and records doorbell_too_wide; the hook says it whole.
func TestS7PathCommandResolutionInRealHookAndWakerInject(t *testing.T) {
	w := newWorld(t)

	// Put a copy of the built binary at <selfDir>/corex under
	// t.TempDir() (outside /tmp) so it has the real bare basename
	// "corex" and its own unique inode.
	binBase := t.TempDir()
	rawBin, err := os.ReadFile(w.adapter)
	if err != nil {
		t.Fatal(err)
	}
	selfDir := filepath.Join(binBase, "self-bin")
	if err := os.MkdirAll(selfDir, 0o755); err != nil {
		t.Fatal(err)
	}
	selfBin := filepath.Join(selfDir, "corex")
	if err := os.WriteFile(selfBin, rawBin, 0o755); err != nil {
		t.Fatal(err)
	}
	// Resolve symlinks on selfBin because SelfPath() calls filepath.EvalSymlinks.
	selfReal, err := filepath.EvalSymlinks(selfBin)
	if err != nil {
		t.Fatal(err)
	}

	symDir := filepath.Join(binBase, "sym-bin")
	if err := os.MkdirAll(symDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(selfBin, filepath.Join(symDir, "corex")); err != nil {
		t.Fatal(err)
	}

	copyDir := filepath.Join(binBase, "copy-bin")
	if err := os.MkdirAll(copyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(copyDir, "corex"), rawBin, 0o755); err != nil {
		t.Fatal(err)
	}

	oldDir := filepath.Join(binBase, "old-bin")
	if err := os.MkdirAll(oldDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oldDir, "corex"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	emptyDir := filepath.Join(binBase, "empty-bin")
	if err := os.MkdirAll(emptyDir, 0o755); err != nil {
		t.Fatal(err)
	}

	tb := w.newTab("alice", "implementer")
	w.ready("alice")
	alice := w.handleOf("alice")
	// Helper to run the real selfBin as alice's hook, in alice's own process,
	// with explicit PATH, REX_SERVER, COREX_REX, and COREX_AMQ.
	runSelf := func(t *testing.T, pathEnv string, stdin string, args ...string) (string, int) {
		t.Helper()
		run := append([]string{
			"PATH=" + pathEnv,
			"ADAPTER=" + selfBin,
			"REX_SERVER=" + w.server,
			"COREX_REX=" + w.rexBin,
			"COREX_AMQ=" + w.amqBin,
			selfBin,
		}, args...)
		return w.execIn(tb.first, "printf %s"+shellQuoted(stdin)+" | /usr/bin/env"+shellQuoted(run...))
	}

	// A start hook whose time ran out before its waker came up leaves the rest
	// of the adoption to the agent's next hook, which then says who the agent
	// is rather than what mail it has. Those hooks run here, not in a case.
	w.until("the adoption of "+alice+" to finish", 60*time.Second, func() bool {
		out, code := w.adapterIn(tb.first, "agent", "list", "--fields", "handle,lifecycle")
		if code != 0 {
			t.Fatalf("agent list: %d %s", code, out)
		}
		if strings.Contains(out, `"state":"live"`) {
			return true
		}
		runSelf(t, selfDir, `{"session_id":"alice"}`, "hook", "post-tool-use", "--agent", "claude")
		return false
	})
	// Stop the initial waker before running the hook subtests so it does not
	// race on alice's ledger or inject while hooks are being tested.
	w.killWaker(alice)

	// Send one message to alice so hooks have unread mail to announce.
	w.send("outside", alice, "hello")
	unreadCount := 1

	pollUntil := func(t *testing.T, what string, d time.Duration, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(d)
		for !cond() {
			if time.Now().After(deadline) {
				ck, _ := w.amq("wake", "check", "--root", w.root(), "--me", alice, "--json", "--json-schema", "2").CombinedOutput()
				injScript, _ := os.ReadFile(filepath.Join(w.home, "bin", "inject"))
				t.Fatalf("timed out waiting for %s\ngot=%q\nwake_check=%s\ninjector=%q\n%s", what, w.got("alice"), ck, injScript, w.dump())
			}
			time.Sleep(100 * time.Millisecond)
		}
	}

	cases := []struct {
		name     string
		pathEnv  string
		wantBare bool
	}{
		{"this_binary", selfDir, true},
		{"symlink_to_this_binary", symDir, true},
		{"stale_copy_shadowing", copyDir + string(os.PathListSeparator) + selfDir, false},
		{"older_build_shadowing", oldDir + string(os.PathListSeparator) + selfDir, false},
		{"no_binary_on_path", emptyDir, false},
		{"empty_path", "", false},
	}

	// 1. Check every case in a real hook reply (`hook post-tool-use --agent claude`).
	for _, tc := range cases {
		t.Run("hook/"+tc.name, func(t *testing.T) {
			// Clear alice's ledger so each hook invocation announces the unread mail fresh.
			_ = os.Remove(filepath.Join(w.home, "ledger", alice+".json"))
			out, code := runSelf(
				t,
				tc.pathEnv,
				`{"session_id":"alice"}`,
				"hook", "post-tool-use", "--agent", "claude",
			)
			if code != 0 {
				t.Fatalf("hook exit %d: %s", code, out)
			}
			var doc struct {
				HookSpecificOutput struct {
					AdditionalContext string `json:"additionalContext"`
				} `json:"hookSpecificOutput"`
			}
			if err := json.Unmarshal([]byte(out), &doc); err != nil {
				t.Fatalf("decode hook JSON %q: %v", out, err)
			}
			// An absolute path too long for any form on one row is never
			// typed; the hook, the fallback, still says it all.
			wantCmd := selfReal
			if tc.wantBare {
				wantCmd = "corex"
			}
			want := fmt.Sprintf("AMQ: 1 unread from unverified. Run %s mail drain --include-body", wantCmd)
			if doc.HookSpecificOutput.AdditionalContext != want {
				t.Errorf("hook PATH=%q:\ngot  %q\nwant %q", tc.pathEnv, doc.HookSpecificOutput.AdditionalContext, want)
			}
		})
	}

	// Clear the working turn state written by the hook/post-tool-use subtests
	// so the scripted agent is back at rest before waker injects run.
	_ = os.Remove(filepath.Join(w.home, "turn", alice+".json"))

	// 2. Check every case in a real doorbell inject driven by a real amq wake
	// waker whose spawner (`hook stop` -> SuperviseWaker -> amq.Ensure) carries
	// the PATH under test, completely independent of alice's shell PATH.
	for i, tc := range cases {
		t.Run("waker_inject/"+tc.name, func(t *testing.T) {
			// Read before the respawn: a fresh waker rings at once for the
			// mail already unread.
			hist := filepath.Join(w.home, "inject", alice+".jsonl")
			had := countIn(hist, `"code":"doorbell_too_wide"`)
			oldPID := w.wakerPID(alice)
			// Retire any existing waker cleanly so Ensure takes DecisionStart
			// (a new process), inheriting this spawner's exact PATH and REX_* env.
			if _, err := amq.RetireHandle(w.shortly(), w.amqBin, w.root(), alice); err != nil {
				t.Fatalf("retire waker for %s: %v", tc.name, err)
			}
			// Spawn a fresh waker via `hook stop` (SuperviseWaker) with the
			// spawner's PATH under test. This also marks the turn idle.
			if out, code := runSelf(
				t,
				tc.pathEnv,
				`{"session_id":"alice"}`,
				"hook", "stop", "--agent", "claude",
			); code != 0 {
				t.Fatalf("hook stop (PATH=%q) exit %d: %s", tc.pathEnv, code, out)
			}
			pollUntil(t, "waker respawned for "+tc.name, 10*time.Second, func() bool {
				pid := w.wakerPID(alice)
				return pid > 0 && pid != oldPID && syscall.Kill(pid, 0) == nil
			})
			before := strings.Count(w.got("alice"), "\n")
			unreadCount++
			if !tc.wantBare {
				// No form fits one row with the absolute path: the waker's
				// inject types nothing and records doorbell_too_wide.
				w.send("outside", alice, fmt.Sprintf("wake-%d-%s", i, tc.name))
				pollUntil(t, "doorbell_too_wide for "+tc.name, 20*time.Second, func() bool { return countIn(hist, `"code":"doorbell_too_wide"`) > had })
				lines := strings.Split(strings.TrimRight(w.got("alice"), "\n"), "\n")
				for _, l := range lines[min(before, len(lines)):] {
					if strings.Contains(l, "AMQ: ") {
						t.Fatalf("a too-wide doorbell was typed for %s: %q", tc.name, l)
					}
				}
				return
			}
			w.send("outside", alice, fmt.Sprintf("wake-%d-%s", i, tc.name))
			// The fresh waker may ring for the mail that waited before it hears of
			// this one: every doorbell names the bare command, and the one for
			// this message comes.
			bell := func(n int) string {
				return fmt.Sprintf("AMQ: %d unread from unverified. Run corex mail drain --include-body", n)
			}
			pollUntil(t, "doorbell for "+tc.name, 20*time.Second, func() bool {
				lines := strings.Split(strings.TrimRight(w.got("alice"), "\n"), "\n")
				for _, l := range lines[min(before, len(lines)):] {
					clean := strings.TrimSuffix(strings.TrimPrefix(l, "\x1b[200~"), "\x1b[201~")
					switch {
					case clean == bell(unreadCount):
						return true
					case strings.HasPrefix(clean, "AMQ: ") && clean != bell(unreadCount-1):
						t.Fatalf("waker inject PATH=%q:\ngot  %q\nwant %q", tc.pathEnv, clean, bell(unreadCount))
					}
				}
				return false
			})
		})
	}
}

// countIn is how many times sub occurs in the file at path; 0 when it
// cannot be read.
func countIn(path, sub string) int {
	b, _ := os.ReadFile(path)
	return strings.Count(string(b), sub)
}

// AC 6 (S5) end-to-end on the real binary: running `inject` from a binary path
// containing a control byte emits AMQ_INJECT_PROGRESS=failed invalid_doorbell,
// exits non-zero, records the failure in inject/<handle>.jsonl, and writes
// nothing to the Rex block.
func TestS5ControlByteInInstallPathFailsRealInjectBinary(t *testing.T) {
	w := newWorld(t)
	tb := w.newTab("alice", "implementer")
	w.ready("alice")
	alice := w.handleOf("alice")
	// Kill the waker so only our explicit control-byte binary invokes inject.
	w.killWaker(alice)
	w.send("outside", alice, "hello")

	rawBin, err := os.ReadFile(w.adapter)
	if err != nil {
		t.Fatal(err)
	}
	badDir := filepath.Join(t.TempDir(), "bad\x07dir")
	if err := os.MkdirAll(badDir, 0o755); err != nil {
		t.Fatalf("mkdir control-byte dir: %v", err)
	}
	badBin := filepath.Join(badDir, "corex")
	if err := os.WriteFile(badBin, rawBin, 0o755); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(badBin, "inject", alice, w.root(), "ignored payload")
	env := make([]string, 0, len(w.env)+4)
	for _, kv := range w.env {
		if strings.HasPrefix(kv, "PATH=") || strings.HasPrefix(kv, "REX_SERVER=") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "PATH=", "REX_SERVER="+w.server, "COREX_REX="+w.rexBin, "COREX_AMQ="+w.amqBin)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected non-zero exit for control-byte install path; output:\n%s", out)
	}
	if !strings.Contains(string(out), "AMQ_INJECT_PROGRESS=failed\n") || !strings.Contains(string(out), "corex: invalid_doorbell:") {
		t.Fatalf("stderr marker mismatch:\n%s", out)
	}
	if strings.Contains(w.got("alice"), "AMQ: ") {
		t.Fatalf("control-byte doorbell was typed into block %s:\n%s", tb.first, w.got("alice"))
	}
	hist, err := os.ReadFile(filepath.Join(w.home, "inject", alice+".jsonl"))
	if err != nil || !strings.Contains(string(hist), `"code":"invalid_doorbell"`) {
		t.Fatalf("inject history missing invalid_doorbell: %v\n%s", err, hist)
	}
}
