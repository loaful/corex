package app

import (
	"bytes"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

func TestHarnessProcessRuntimeArgv(t *testing.T) {
	p := store.Paths{Home: t.TempDir()}
	baseEnv := Env{
		Paths:    p,
		Store:    store.Store{P: p},
		Now:      time.Now,
		FenceDir: filepath.Join(t.TempDir(), "consult"),
	}

	harnesses := []struct {
		name string
		proc proc
		want core.Kind
	}{
		{"node pi bin", proc{PID: fakePID + 7004, Name: "node", Args: []string{"node", "/usr/local/bin/pi", "--approve"}}, core.Pi},
		{"node with flags pi", proc{PID: fakePID + 7004, Name: "node", Args: []string{"node", "--enable-source-maps", "-r", "dotenv/config", "/opt/homebrew/bin/pi"}}, core.Pi},
		{"node npm claude-code", proc{PID: fakePID + 7004, Name: "node", Args: []string{"node", "/usr/local/lib/node_modules/@anthropic-ai/claude-code/cli.js"}}, core.Claude},
		{"node npm codex", proc{PID: fakePID + 7004, Name: "node", Args: []string{"node", "/usr/local/lib/node_modules/@openai/codex/bin/codex.js"}}, core.Codex},
		{"node pi-coding-agent", proc{PID: fakePID + 7004, Name: "node", Args: []string{"node", "/home/u/.npm/node_modules/@mariozechner/pi-coding-agent/dist/cli.js"}}, core.Pi},
		{"env node pi", proc{PID: fakePID + 7004, Name: "env", Args: []string{"env", "NODE_OPTIONS=--max-old-space-size=4096", "node", "/usr/local/bin/pi"}}, core.Pi},
		{"env claude", proc{PID: fakePID + 7004, Name: "env", Args: []string{"env", "-u", "FOO", "claude", "-p", "hi"}}, core.Claude},
		{"npx claude-code", proc{PID: fakePID + 7004, Name: "npx", Args: []string{"npx", "-y", "@anthropic-ai/claude-code"}}, core.Claude},
		{"npx claude-code pinned", proc{PID: fakePID + 7004, Name: "npx", Args: []string{"npx", "-y", "@anthropic-ai/claude-code@2.1.346"}}, core.Claude},
		{"linux node named MainThread", proc{PID: fakePID + 7004, Name: "MainThread", Args: []string{"/usr/bin/node", "/opt/node_modules/@earendil-works/pi-coding-agent/dist/bundle/cli.js"}}, core.Pi},
		{"node pi bundle", proc{PID: fakePID + 7004, Name: "node", Args: []string{"node", "/opt/homebrew/lib/node_modules/@earendil-works/pi-coding-agent/dist/bundle/cli.js"}}, core.Pi},
		{"npx codex pinned", proc{PID: fakePID + 7004, Name: "npx", Args: []string{"npx", "@openai/codex@0.200.0", "exec"}}, core.Codex},
		{"node process.title pi padded", proc{PID: fakePID + 7004, Name: "node", Args: []string{"pi", "", ""}}, core.Pi},
		{"node process.title pi single", proc{PID: fakePID + 7004, Name: "node", Args: []string{"pi"}}, core.Pi},
		{"node process.title path pi", proc{PID: fakePID + 7004, Name: "node", Args: []string{"/usr/local/bin/pi", ""}}, core.Pi},
		{"node process.title rel path pi", proc{PID: fakePID + 7004, Name: "node", Args: []string{"./pi", ""}}, core.Pi},
		{"node process.title claude", proc{PID: fakePID + 7004, Name: "node", Args: []string{"claude", "", ""}}, core.Claude},
		{"bun process.title codex", proc{PID: fakePID + 7004, Name: "bun", Args: []string{"codex", ""}}, core.Codex},
		{"linux MainThread process.title pi", proc{PID: fakePID + 7004, Name: "MainThread", Args: []string{"pi"}}, core.Pi},
		{"linux truncated comm path title with node exe", proc{PID: fakePID + 7004, Name: "/usr/local/bin/", Exe: "/usr/bin/node", Args: []string{"/usr/local/bin/pi"}}, core.Pi},
		{"linux deleted node exe with path title", proc{PID: fakePID + 7004, Name: "/usr/local/bin/", Exe: "/usr/bin/node (deleted)", Args: []string{"/usr/local/bin/pi"}}, core.Pi},
		{"linux symlinked bunx with bun exe and -p flag", proc{PID: fakePID + 7004, Name: "bunx", Exe: "/usr/local/bin/bun", Args: []string{"/usr/local/bin/bunx", "-p", "review-ancestry", "codex"}}, core.Codex},
		{"linux MainThread bunx argv0 with bun exe and -p flag", proc{PID: fakePID + 7004, Name: "MainThread", Exe: "/usr/local/bin/bun", Args: []string{"/usr/local/bin/bunx", "-p", "review-ancestry", "codex"}}, core.Codex},
	}
	for _, tc := range harnesses {
		t.Run("harness/"+tc.name, func(t *testing.T) {
			if got, ok := harnessKind(tc.proc); !ok || got != tc.want {
				t.Fatalf("harnessKind(%+v) = %q, %v; want %q, true", tc.proc, got, ok, tc.want)
			}
			e := baseEnv
			e.Ancestors = func() ([]proc, error) {
				return []proc{{PID: fakePID + 7001, Name: "corex"}, {PID: fakePID + 7002, Name: "sh"}, tc.proc}, nil
			}
			if op, err := e.ResolveOperator(func(string) string { return "" }); err != nil || op.User() || op.Harness != tc.want {
				t.Errorf("under %s: %+v %v, want the harness %s, not the user", tc.name, op, err, tc.want)
			}
		})
	}

	programs := []struct {
		name string
		proc proc
	}{
		{"plain node no args", proc{PID: fakePID + 7010, Name: "node"}},
		{"node bridge", proc{PID: fakePID + 7010, Name: "node", Args: []string{"node", "/Users/me/her/bridge.js"}}},
		{"node bridge with claude flag", proc{PID: fakePID + 7010, Name: "node", Args: []string{"node", "/Users/me/her/bridge.js", "--harness", "claude"}}},
		{"node eval", proc{PID: fakePID + 7010, Name: "node", Args: []string{"node", "-e", "console.log('pi')"}}},
		{"node helper in a harness-named checkout", proc{PID: fakePID + 7010, Name: "node", Args: []string{"node", "/Users/me/pi-coding-agent-tools/bridge.js"}}},
		{"node helper beside claude-code-router", proc{PID: fakePID + 7010, Name: "node", Args: []string{"node", "/Users/me/claude-code-router/cli.js"}}},
		{"node helper in an exactly named checkout", proc{PID: fakePID + 7010, Name: "node", Args: []string{"node", "/Users/me/pi-coding-agent/bridge.js"}}},
		{"node script inside the harness package", proc{PID: fakePID + 7010, Name: "node", Args: []string{"node", "/usr/local/lib/node_modules/@anthropic-ai/claude-code/scripts/postinstall.js"}}},
		{"npx another package", proc{PID: fakePID + 7010, Name: "npx", Args: []string{"npx", "-y", "claude-code-router"}}},
		{"node process.title bridge", proc{PID: fakePID + 7010, Name: "node", Args: []string{"bridge", "", ""}}},
		{"node process.title pi-bridge", proc{PID: fakePID + 7010, Name: "node", Args: []string{"pi-bridge", "", ""}}},
		{"node process.title pi-coding-agent", proc{PID: fakePID + 7010, Name: "node", Args: []string{"pi-coding-agent", ""}}},
		{"node process.title prose with slash pi", proc{PID: fakePID + 7010, Name: "node", Args: []string{"queue worker for /tmp/pi", "", ""}}},
		{"node process.title prefix slash pi", proc{PID: fakePID + 7010, Name: "node", Args: []string{"worker:/tmp/pi", "", ""}}},
		{"node process.title bare subdir pi", proc{PID: fakePID + 7010, Name: "node", Args: []string{"worker/pi", "", ""}}},
		{"node process.title dir trailing slash pi", proc{PID: fakePID + 7010, Name: "node", Args: []string{"/tmp/pi/", "", ""}}},
		{"node process.title pi with space", proc{PID: fakePID + 7010, Name: "node", Args: []string{"pi worker", "", ""}}},
		{"node process.title path with space", proc{PID: fakePID + 7010, Name: "node", Args: []string{"/tmp/a b/pi", "", ""}}},
		{"node empty argv0", proc{PID: fakePID + 7010, Name: "node", Args: []string{"", ""}}},
		{"linux MainThread process.title worker", proc{PID: fakePID + 7010, Name: "MainThread", Args: []string{"worker"}}},
		{"linux truncated comm prose with node exe", proc{PID: fakePID + 7010, Name: "queue worker fo", Exe: "/usr/bin/node", Args: []string{"queue worker for /tmp/pi"}}},
	}
	for _, tc := range programs {
		t.Run("user/"+tc.name, func(t *testing.T) {
			if harnessProcess(tc.proc) {
				t.Fatalf("harnessProcess(%+v) = true, want false", tc.proc)
			}
			e := baseEnv
			e.Ancestors = func() ([]proc, error) {
				return []proc{{PID: fakePID + 7001, Name: "corex"}, tc.proc}, nil
			}
			if op, err := e.ResolveOperator(func(string) string { return "" }); err != nil || !op.User() {
				t.Errorf("under %s: %+v %v, want the user", tc.name, op, err)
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

// The process table names a Node.js-hosted harness `node`: the ancestry walk
// reads its argv (kern.procargs2 on macOS, /proc/<pid>/cmdline on Linux), so
// a real `node …/pi-coding-agent/…/cli.js` reads as pi, and a plain node
// script beside it as no harness.
func TestAncestryReadsARuntimeHarnessArgv(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("no node on PATH")
	}
	dir := t.TempDir()
	pi := filepath.Join(dir, "node_modules", "@earendil-works", "pi-coding-agent", "dist", "bundle", "cli.js")
	bridge := filepath.Join(dir, "bridge.js")
	for _, f := range []string{pi, bridge} {
		if err := os.MkdirAll(filepath.Dir(f), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte("setTimeout(() => {}, 60000)\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for script, want := range map[string]bool{pi: true, bridge: false} {
		cmd := exec.Command(node, script)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		var p proc
		deadline := time.Now().Add(5 * time.Second)
		for {
			procs, err := processAncestorsOf(cmd.Process.Pid)
			if err == nil && len(procs) > 0 && len(procs[0].Args) > 1 {
				p = procs[0]
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("the argv of node %s: %+v %v", script, procs, err)
			}
			time.Sleep(20 * time.Millisecond)
		}
		kind, ok := harnessKind(p)
		if ok != want || (want && kind != core.Pi) || !slices.Contains(p.Args, script) {
			t.Errorf("node %s: %+v reads as %q %v, want harness %v", script, p, kind, ok, want)
		}
	}
}

// A Node.js-hosted harness that overwrites argv[0] in place via process.title
// (as live pi does on macOS, keeping P_comm == "node" while kern.procargs2
// argv becomes ["pi", "", ...]) resolves to its harness kind, while an
// unrelated script overwriting process.title to a non-harness name does not.
func TestAncestryReadsProcessTitleOverwrite(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("no node on PATH")
	}
	dir := t.TempDir()
	runner := filepath.Join(dir, "runner.js")
	if err := os.WriteFile(runner, []byte("process.title = process.argv[2]; setTimeout(() => {}, 60000);\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		title string
		want  core.Kind
		ok    bool
	}{
		{"bare pi", "pi", core.Pi, true},
		{"path pi", "/usr/local/bin/pi", core.Pi, true},
		{"worker", "worker", "", false},
		{"prose with slash pi", "queue worker for /tmp/pi", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(node, runner, tc.title)
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
			var p proc
			deadline := time.Now().Add(5 * time.Second)
			for {
				procs, err := processAncestorsOf(cmd.Process.Pid)
				if err == nil && len(procs) > 0 && ((len(procs[0].Args) > 0 && procs[0].Args[0] == tc.title) || procs[0].Name == tc.title) {
					p = procs[0]
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("node process.title=%q never appeared in ancestry: %+v %v", tc.title, procs, err)
				}
				time.Sleep(20 * time.Millisecond)
			}
			got, ok := harnessKind(p)
			if ok != tc.ok || got != tc.want {
				t.Errorf("node process.title=%q (%+v) = %q, %v; want %q, %v", tc.title, p, got, ok, tc.want, tc.ok)
			}
		})
	}
}
