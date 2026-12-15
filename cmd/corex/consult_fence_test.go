package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/app"
	"github.com/loaful/corex/internal/store"
)

// The fence through the real bootstrap: a binary built with its own fence
// root runs `__internal consult-exec` for a bound receipt, which executes a
// shell in place; from that shell, a human-only command is refused (exit 6,
// consult_process) with the environment it inherited, under env -i, and
// under another state directory, while the same command outside it passes.
func TestConsultBootstrapFence(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the adapter")
	}
	scratch, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	fence := filepath.Join(scratch, "fence")
	bin := filepath.Join(scratch, "adapter")
	build := exec.Command("go", "build", "-ldflags", "-X github.com/loaful/corex/internal/app.FenceRoot="+fence, "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	home := isolate(t)
	state := os.Getenv("COREX_HOME")
	s := store.Store{P: store.Paths{Home: state}}
	if err := s.PutConsult(store.ConsultReceipt{ID: "rcpt", State: store.ConsultBound, Server: "unix:///x", SessionID: "session:s", Window: "window:w", Block: "block:b", Harness: "claude", OpenedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	probe := filepath.Join(home, "probe.sh")
	results := filepath.Join(home, "results")
	script := "#!/bin/sh\n" +
		"run() { label=$1; shift; out=$(\"$@\" trust grant /tmp --dry-run --json 2>&1); echo \"$label exit=$? $out\" >>'" + results + "'; }\n" +
		"run inherited '" + bin + "'\n" +
		"run env-i env -i '" + bin + "'\n" +
		"run other-state env COREX_HOME='" + filepath.Join(home, "other") + "' HOME='" + filepath.Join(home, "other") + "' '" + bin + "'\n" +
		"( sh -c 'sleep 0' ; run grandchild '" + bin + "' )\n" +
		"notify() { label=$1; shift; out=$(\"$@\" hub notify --ref inbox:1 --event-id e-1 --json 2>&1); echo \"$label exit=$? $out\" >>'" + results + "'; }\n" +
		"notify notify-inherited '" + bin + "'\n" +
		"notify notify-env-i env -i '" + bin + "'\n"
	if err := os.WriteFile(probe, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	// The control: what the guards say of the command before any consult's
	// process is fenced. It passes in a user's shell; under an agent harness
	// the human guard refuses it (human_only), which is TestHumanGate's.
	control := outsideRefusal(t, bin)
	if control.Reason == app.GuardConsult {
		t.Fatalf("fenced before any consult ran: %+v", control)
	}
	cmd := exec.Command(bin, "__internal", "consult-exec", "rcpt", "--", "/bin/sh", probe)
	cmd.Env = os.Environ()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("bootstrap: %v\n%s", err, out)
	}
	b, err := os.ReadFile(results)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) != 6 {
		t.Fatalf("results:\n%s", b)
	}
	for _, l := range lines {
		if !strings.Contains(l, "exit=6") || !strings.Contains(l, `"reason":"consult_process"`) {
			t.Errorf("not fenced: %s", l)
		}
		// hub notify's refusal points at an outside producer, not at a
		// personal agent, which its guard refuses too.
		if strings.HasPrefix(l, "notify-") && (!strings.Contains(l, "an outside producer runs this command") || strings.Contains(l, "personal agent runs")) {
			t.Errorf("hub notify's fence hint: %s", l)
		}
	}
	r, ok, err := s.Consult("rcpt")
	if err != nil || !ok || r.Process.PID == 0 || r.Process.StartTime == 0 {
		t.Fatalf("the receipt's process: %+v %v %v", r, ok, err)
	}
	entries, _ := os.ReadDir(filepath.Join(fence, "corex-consult-"+strconv.Itoa(os.Getuid())))
	if len(entries) != 1 {
		t.Fatalf("fence entries %v", entries)
	}
	// Outside the consult the same command meets the guards as before it.
	if got := outsideRefusal(t, bin); got != control {
		t.Errorf("the user was fenced: %+v, before the consult %+v", got, control)
	}
	// A second bootstrap of the same launch is refused: one process only.
	if out, err := exec.Command(bin, "__internal", "consult-exec", "rcpt", "--", "/bin/true").CombinedOutput(); err == nil {
		t.Errorf("a second bootstrap ran: %s", out)
	}
}

// refusal is how the guards answered a command: its error code and reason,
// both "" when it ran.
type refusal struct{ Code, Reason string }

// outsideRefusal runs bin's `trust grant --dry-run`, a human-only command,
// from the test's own process, outside any consult.
func outsideRefusal(t *testing.T, bin string) refusal {
	t.Helper()
	out, _ := exec.Command(bin, "trust", "grant", "/tmp", "--dry-run", "--json").CombinedOutput()
	var env struct {
		Error *struct {
			Code    string `json:"code"`
			Details struct {
				Reason string `json:"reason"`
			} `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(out, &env); err != nil {
		t.Fatalf("trust grant: %v %s", err, out)
	}
	if env.Error == nil {
		return refusal{}
	}
	return refusal{Code: env.Error.Code, Reason: env.Error.Details.Reason}
}
