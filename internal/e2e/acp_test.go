package e2e

import (
	"bufio"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// An ACP client drives an Epic through the real binary, Rex, and amq: its
// prompt opens one whose lead works in the client's directory, the lead's
// question reaches it, its answer reaches the lead by doorbell, the hand-back
// ends the turn, and closing the session ends the Rex session. Between them
// the client leaves and another process resumes the session.
func TestACPClientRunsAnEpic(t *testing.T) {
	w := newWorld(t)
	dir := w.project("app")
	c := w.acpClient()
	session := c.call("session/new", map[string]any{"cwd": dir})["sessionId"].(string)
	prompt := func(text string) {
		t.Helper()
		c.call("session/prompt", map[string]any{"sessionId": session, "prompt": []any{map[string]any{"type": "text", "text": text}}})
	}
	prompt("Write the page.")
	w.ready("lead")
	lead := w.leadBlock()
	run := func(args ...string) string {
		t.Helper()
		// As from Claude Code's tool shell, which names its session.
		out, code := w.execIn(lead, `CLAUDE_CODE_SESSION_ID=lead exec "$ADAPTER"`+shellQuoted(args...))
		if code != 0 {
			t.Fatalf("the lead's %v, exit %d:\n%s", args, code, out)
		}
		return out
	}
	run("epic", "ask", "Which?", "--choice", "red", "--choice", "blue")
	c.until("the question", func(m map[string]any) bool { return m["method"] == "elicitation/create" })
	c.leave()

	c = w.acpClient()
	c.call("session/resume", map[string]any{"sessionId": session, "cwd": dir})
	q := c.until("the question again", func(m map[string]any) bool { return m["method"] == "elicitation/create" })
	c.send(map[string]any{"id": q["id"], "result": map[string]any{"action": "accept", "content": map[string]any{"answer": "2"}}})
	w.until("the doorbell for the answer", 30*time.Second, func() bool { return strings.Contains(w.got("lead"), "AMQ: ") })
	if out := run("mail", "drain", "--include-body"); !strings.Contains(out, "2. blue") {
		t.Fatalf("the lead drained:\n%s", out)
	}
	run("epic", "handback", "finished")
	c.until("the final text", func(m map[string]any) bool {
		b, _ := json.Marshal(m)
		return strings.Contains(string(b), `"agent_message"`) && strings.Contains(string(b), "finished")
	})
	c.until("the end of the turn", func(m map[string]any) bool { b, _ := json.Marshal(m); return strings.Contains(string(b), `"end_turn"`) })
	c.call("session/close", map[string]any{"sessionId": session})
	c.leave()
	if left := w.rex("ls", "--json"); strings.Contains(left, lead) || strings.Contains(left, "Write the page") {
		t.Errorf("the Epic's session outlived the close:\n%s", left)
	}
}

// leadBlock is the pane the lease of the world's one agent names.
func (w *world) leadBlock() string {
	w.t.Helper()
	leases, _ := filepath.Glob(filepath.Join(w.home, "leases", "*.json"))
	var l struct {
		Block string `json:"block_id"`
	}
	if len(leases) == 1 {
		if b, err := os.ReadFile(leases[0]); err == nil && json.Unmarshal(b, &l) == nil && l.Block != "" {
			return l.Block
		}
	}
	w.t.Fatalf("leases %v name no one pane\n%s", leases, w.dump())
	return ""
}

// acpClient is a client of a corex acp process of its own.
type acpClient struct {
	w    *world
	cmd  *exec.Cmd
	in   io.WriteCloser
	got  chan map[string]any
	last int
}

func (w *world) acpClient() *acpClient {
	w.t.Helper()
	cmd := exec.Command(w.adapter, "acp", "--dangerously-skip-permissions")
	cmd.Env = append(w.env[:len(w.env):len(w.env)], "REX_SERVER="+w.server)
	in, err := cmd.StdinPipe()
	if err != nil {
		w.t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		w.t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		w.t.Fatal(err)
	}
	c := &acpClient{w: w, cmd: cmd, in: in, got: make(chan map[string]any, 1000)}
	go func() {
		defer close(c.got)
		for sc := bufio.NewScanner(out); sc.Scan(); {
			m := map[string]any{}
			if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
				w.t.Errorf("stdout carries %q", sc.Text())
			}
			c.got <- m
		}
	}()
	w.t.Cleanup(func() { _ = cmd.Process.Kill() })
	c.call("initialize", map[string]any{"protocolVersion": 2, "info": map[string]any{"name": "e2e", "version": "0"},
		"capabilities": map[string]any{"elicitation": map[string]any{"form": map[string]any{}}}})
	return c
}

func (c *acpClient) send(m map[string]any) {
	c.w.t.Helper()
	m["jsonrpc"] = "2.0"
	b, err := json.Marshal(m)
	if err == nil {
		_, err = c.in.Write(append(b, '\n'))
	}
	if err != nil {
		c.w.t.Fatal(err)
	}
}

func (c *acpClient) until(what string, match func(map[string]any) bool) map[string]any {
	c.w.t.Helper()
	for deadline := time.After(40 * time.Second); ; {
		select {
		case m, ok := <-c.got:
			if !ok {
				c.w.t.Fatalf("corex acp ended before %s\n%s", what, c.w.dump())
			}
			if match(m) {
				return m
			}
		case <-deadline:
			c.w.t.Fatalf("timed out waiting for %s\n%s", what, c.w.dump())
		}
	}
}

func (c *acpClient) call(method string, params map[string]any) map[string]any {
	c.w.t.Helper()
	c.last++
	id := float64(c.last)
	c.send(map[string]any{"id": c.last, "method": method, "params": params})
	m := c.until("the answer to "+method, func(m map[string]any) bool { return m["method"] == nil && m["id"] == id })
	r, ok := m["result"].(map[string]any)
	if !ok {
		c.w.t.Fatalf("%s: %v\n%s", method, m, c.w.dump())
	}
	return r
}

// leave closes the client's end and waits for corex acp to end cleanly.
func (c *acpClient) leave() {
	c.w.t.Helper()
	_ = c.in.Close()
	for range c.got {
	}
	if err := c.cmd.Wait(); err != nil {
		c.w.t.Errorf("corex acp: %v", err)
	}
}
