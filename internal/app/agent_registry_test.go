package app

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
)

func TestAgentRegistryLifecycleAndSpoofedCorexHome(t *testing.T) {
	p := store.Paths{Home: t.TempDir()}
	agentFence := filepath.Join(t.TempDir(), "agents")
	consultFence := filepath.Join(t.TempDir(), "consult")
	pid := os.Getpid()
	term := &fakeTerm{
		fgPID:   pid,
		windows: map[string]string{"block:w": "win:1"},
		sessions: map[string]string{"win:1": "session:epic"},
		fgs:     map[string]rex.Process{"block:w": {PID: pid, Name: "claude"}},
	}
	e := Env{
		Paths:         p,
		Store:         store.Store{P: p},
		Rex:           term,
		AMQ:           &amq.Fake{},
		Now:           time.Now,
		FenceDir:      consultFence,
		AgentFenceDir: agentFence,
		Ancestors:     func() ([]proc, error) { return []proc{{PID: 99999, Name: "corex"}, {PID: pid, Name: "bash"}}, nil },
	}
	if err := e.Store.PutSessionPolicy(store.SessionPolicy{
		Kind:       store.PolicyEpic,
		SessionID:  "session:epic",
		Server:     fakeServer,
		LeadRole:   implementerRole,
		LeadHandle: "claude-01",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Hook(context.Background(), EventSessionStart, core.Claude, Location{Block: "block:w"}, HookInput{
		SessionID:  "worker-sess",
		AgentPID:   pid,
		Unattended: true,
	}); err != nil {
		t.Fatalf("adopt worker: %v", err)
	}
	entryPath := filepath.Join(agentFence, strconv.Itoa(pid)+".json")
	b, err := os.ReadFile(entryPath)
	if err != nil {
		t.Fatalf("agent fence entry not written: %v", err)
	}
	var entry agentFenceEntry
	if err := json.Unmarshal(b, &entry); err != nil {
		t.Fatalf("decode agent fence entry: %v", err)
	}
	if entry.Handle == "" || !entry.Unattended || entry.Process.PID != pid || entry.Process.StartTime == 0 {
		t.Fatalf("unexpected agent fence entry: %+v", entry)
	}

	// Empty COREX_HOME with stripped environment variables must still be refused by all three gates.
	emptyPaths := store.Paths{Home: t.TempDir()}
	spoofed := Env{
		Paths:         emptyPaths,
		Store:         store.Store{P: emptyPaths},
		Now:           time.Now,
		FenceDir:      consultFence,
		AgentFenceDir: agentFence,
		Ancestors:     func() ([]proc, error) { return []proc{{PID: 99999, Name: "corex"}, {PID: pid, Name: "bash"}}, nil },
	}
	emptyEnv := func(string) string { return "" }
	if code, reason := faultOf(spoofed.HumanGate(emptyEnv)); code != fault.GuardDenied || reason != GuardHumanOnly {
		t.Errorf("HumanGate with empty COREX_HOME: got %s/%s, want guard_denied/%s", code, reason, GuardHumanOnly)
	}
	if code, reason := faultOf(spoofed.OperatorGate(emptyEnv, false)); code != fault.GuardDenied || reason != GuardOperatorOnly {
		t.Errorf("OperatorGate with empty COREX_HOME: got %s/%s, want guard_denied/%s", code, reason, GuardOperatorOnly)
	}
	if code, reason := faultOf(spoofed.OperatorGate(emptyEnv, true)); code != fault.GuardDenied || reason != GuardOperatorOnly {
		t.Errorf("OperatorGate(self) with empty COREX_HOME: got %s/%s, want guard_denied/%s", code, reason, GuardOperatorOnly)
	}
	if _, err := spoofed.ResolveApprover(emptyEnv); operatorReason(err) != GuardHumanOnly {
		t.Errorf("ResolveApprover with empty COREX_HOME: got %v, want guard_denied/%s", err, GuardHumanOnly)
	}

	// Forged COREX_HOME claiming the same handle+PID is an attended personal agent must also be refused.
	forgedPaths := store.Paths{Home: t.TempDir()}
	forged := Env{
		Paths:         forgedPaths,
		Store:         store.Store{P: forgedPaths},
		Now:           time.Now,
		FenceDir:      consultFence,
		AgentFenceDir: agentFence,
		Ancestors:     func() ([]proc, error) { return []proc{{PID: 99999, Name: "corex"}, {PID: pid, Name: "bash"}}, nil },
	}
	put(t, forged, seed{
		Handle:         entry.Handle,
		Kind:           core.Claude,
		Role:           core.PersonalRole,
		BlockID:        "block:fake",
		SessionID:      "session:fakehub",
		AgentPID:       pid,
		AgentSessionID: "fake-personal",
		Unattended:     false,
	})
	forgedEnv := func(k string) string {
		if k == "REX_BLOCK" {
			return "block:fake"
		}
		return ""
	}
	if code, reason := faultOf(forged.OperatorGate(forgedEnv, false)); code != fault.GuardDenied || reason != GuardOperatorOnly {
		t.Errorf("OperatorGate with forged personal COREX_HOME: got %s/%s, want guard_denied/%s", code, reason, GuardOperatorOnly)
	}
	if _, err := forged.ResolveApprover(forgedEnv); operatorReason(err) != GuardOperatorOnly {
		t.Errorf("ResolveApprover with forged personal COREX_HOME: got %v, want guard_denied/%s", err, GuardOperatorOnly)
	}

	// Releasing the lease removes the agent fence entry and allows the user again.
	rec, ok, err := e.agentOf(entry.Handle)
	if err != nil || !ok {
		t.Fatalf("agentOf: %v %v", ok, err)
	}
	if _, err := e.releaseLease(rec, store.Departure{Reason: store.DepartSessionEnd, At: time.Now()}); err != nil {
		t.Fatalf("releaseLease: %v", err)
	}
	if _, err := os.Stat(entryPath); !os.IsNotExist(err) {
		t.Errorf("agent fence entry still exists after lease release: %v", err)
	}
	if err := spoofed.HumanGate(emptyEnv); err != nil {
		t.Errorf("HumanGate after release: %v", err)
	}
	if err := spoofed.OperatorGate(emptyEnv, false); err != nil {
		t.Errorf("OperatorGate after release: %v", err)
	}
	if _, err := spoofed.ResolveApprover(emptyEnv); err != nil {
		t.Errorf("ResolveApprover after release: %v", err)
	}
}

func TestAgentRegistryPrunesStaleStartTime(t *testing.T) {
	pid := os.Getpid()
	st, err := processStartTime(pid)
	if err != nil {
		t.Fatal(err)
	}
	agentFence := filepath.Join(t.TempDir(), "agents")
	if err := os.MkdirAll(agentFence, 0o700); err != nil {
		t.Fatal(err)
	}
	entryPath := filepath.Join(agentFence, strconv.Itoa(pid)+".json")
	b, _ := json.Marshal(agentFenceEntry{
		Handle:     "claude-01",
		Role:       "implementer",
		Unattended: true,
		Process:    store.Incarnation{PID: pid, StartTime: st + 999},
	})
	if err := os.WriteFile(entryPath, b, 0o600); err != nil {
		t.Fatal(err)
	}
	p := store.Paths{Home: t.TempDir()}
	e := Env{
		Paths:         p,
		Store:         store.Store{P: p},
		Now:           time.Now,
		FenceDir:      filepath.Join(t.TempDir(), "consult"),
		AgentFenceDir: agentFence,
		Ancestors:     func() ([]proc, error) { return []proc{{PID: 99999, Name: "corex"}, {PID: pid, Name: "bash"}}, nil },
	}
	if err := e.HumanGate(func(string) string { return "" }); err != nil {
		t.Fatalf("HumanGate should ignore stale start time: %v", err)
	}
	if _, err := os.Stat(entryPath); !os.IsNotExist(err) {
		t.Errorf("stale agent fence entry was not pruned: %v", err)
	}
}

func TestAgentRegistryFailsClosedOnTamper(t *testing.T) {
	pid := os.Getpid()
	makeEnv := func(agentFence string) Env {
		p := store.Paths{Home: t.TempDir()}
		return Env{
			Paths:         p,
			Store:         store.Store{P: p},
			Now:           time.Now,
			FenceDir:      filepath.Join(t.TempDir(), "consult"),
			AgentFenceDir: agentFence,
			Ancestors:     func() ([]proc, error) { return []proc{{PID: 99999, Name: "corex"}, {PID: pid, Name: "bash"}}, nil },
		}
	}
	checkClosed := func(t *testing.T, e Env) {
		t.Helper()
		emptyEnv := func(string) string { return "" }
		if code, _ := faultOf(e.HumanGate(emptyEnv)); code != fault.GuardDenied {
			t.Errorf("HumanGate did not fail closed: %s", code)
		}
		if code, _ := faultOf(e.OperatorGate(emptyEnv, false)); code != fault.GuardDenied {
			t.Errorf("OperatorGate did not fail closed: %s", code)
		}
		if _, err := e.ResolveApprover(emptyEnv); operatorReason(err) == "" {
			t.Errorf("ResolveApprover did not fail closed: %v", err)
		}
	}

	t.Run("symlink", func(t *testing.T) {
		target := t.TempDir()
		link := filepath.Join(t.TempDir(), "agents-link")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		checkClosed(t, makeEnv(link))
	})

	t.Run("non-private permissions", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "agents-open")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		checkClosed(t, makeEnv(dir))
	})

	t.Run("corrupt json", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "agents-corrupt")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, strconv.Itoa(pid)+".json"), []byte("{bad"), 0o600); err != nil {
			t.Fatal(err)
		}
		checkClosed(t, makeEnv(dir))
	})
}

func TestHarnessProcessRuntimeArgv(t *testing.T) {
	p := store.Paths{Home: t.TempDir()}
	baseEnv := Env{
		Paths:         p,
		Store:         store.Store{P: p},
		Now:           time.Now,
		FenceDir:      filepath.Join(t.TempDir(), "consult"),
		AgentFenceDir: filepath.Join(t.TempDir(), "agents"),
	}

	refused := []struct {
		name string
		proc proc
		want core.Kind
	}{
		{"node pi bin", proc{PID: 7004, Name: "node", Args: []string{"node", "/usr/local/bin/pi", "--approve"}}, core.Pi},
		{"node with flags pi", proc{PID: 7004, Name: "node", Args: []string{"node", "--enable-source-maps", "-r", "dotenv/config", "/opt/homebrew/bin/pi"}}, core.Pi},
		{"node npm claude-code", proc{PID: 7004, Name: "node", Args: []string{"node", "/usr/local/lib/node_modules/@anthropic-ai/claude-code/cli.js"}}, core.Claude},
		{"node npm codex", proc{PID: 7004, Name: "node", Args: []string{"node", "/usr/local/lib/node_modules/@openai/codex/bin/codex.js"}}, core.Codex},
		{"node pi-coding-agent", proc{PID: 7004, Name: "node", Args: []string{"node", "/home/u/.npm/node_modules/@mariozechner/pi-coding-agent/dist/cli.js"}}, core.Pi},
		{"env node pi", proc{PID: 7004, Name: "env", Args: []string{"env", "NODE_OPTIONS=--max-old-space-size=4096", "node", "/usr/local/bin/pi"}}, core.Pi},
		{"env claude", proc{PID: 7004, Name: "env", Args: []string{"env", "-u", "FOO", "claude", "-p", "hi"}}, core.Claude},
		{"npx claude-code", proc{PID: 7004, Name: "npx", Args: []string{"npx", "-y", "@anthropic-ai/claude-code"}}, core.Claude},
	}
	for _, tc := range refused {
		t.Run("refuse/"+tc.name, func(t *testing.T) {
			if got, ok := harnessKind(tc.proc); !ok || got != tc.want {
				t.Fatalf("harnessKind(%+v) = %q, %v; want %q, true", tc.proc, got, ok, tc.want)
			}
			e := baseEnv
			e.Ancestors = func() ([]proc, error) {
				return []proc{{PID: 7001, Name: "corex"}, {PID: 7002, Name: "sh"}, tc.proc}, nil
			}
			if code, reason := faultOf(e.HumanGate(func(string) string { return "" })); code != fault.GuardDenied || reason != GuardHumanOnly {
				t.Errorf("HumanGate under %s: got %s/%s, want guard_denied/%s", tc.name, code, reason, GuardHumanOnly)
			}
		})
	}

	allowed := []struct {
		name string
		proc proc
	}{
		{"plain node no args", proc{PID: 7010, Name: "node"}},
		{"node bridge", proc{PID: 7010, Name: "node", Args: []string{"node", "/Users/me/her/bridge.js"}}},
		{"node bridge with claude flag", proc{PID: 7010, Name: "node", Args: []string{"node", "/Users/me/her/bridge.js", "--harness", "claude"}}},
		{"node eval", proc{PID: 7010, Name: "node", Args: []string{"node", "-e", "console.log('pi')"}}},
	}
	for _, tc := range allowed {
		t.Run("allow/"+tc.name, func(t *testing.T) {
			if harnessProcess(tc.proc) {
				t.Fatalf("harnessProcess(%+v) = true, want false", tc.proc)
			}
			e := baseEnv
			e.Ancestors = func() ([]proc, error) {
				return []proc{{PID: 7001, Name: "corex"}, tc.proc}, nil
			}
			if err := e.HumanGate(func(string) string { return "" }); err != nil {
				t.Errorf("HumanGate under %s: %v", tc.name, err)
			}
		})
	}
}

func TestParseProcCmdlineAndDarwinProcArgs2(t *testing.T) {
	got := parseProcCmdline([]byte("node\x00/usr/local/bin/pi\x00--approve\x00"))
	want := []string{"node", "/usr/local/bin/pi", "--approve"}
	if !slices.Equal(got, want) {
		t.Errorf("parseProcCmdline = %q, want %q", got, want)
	}
	if got := parseProcCmdline(nil); got != nil {
		t.Errorf("parseProcCmdline(nil) = %q, want nil", got)
	}

	var buf bytes.Buffer
	_ = binary.Write(&buf, binary.LittleEndian, int32(3))
	buf.WriteString("/usr/local/bin/node\x00\x00\x00")
	buf.WriteString("node\x00/usr/local/bin/pi\x00--approve\x00")
	buf.WriteString("HOME=/Users/me\x00PATH=/usr/bin\x00")
	gotDarwin := parseDarwinProcArgs2(buf.Bytes())
	if !slices.Equal(gotDarwin, want) {
		t.Errorf("parseDarwinProcArgs2 = %q, want %q", gotDarwin, want)
	}
}
