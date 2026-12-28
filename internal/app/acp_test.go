package app_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/corex/internal/acp"
	"github.com/loaful/corex/internal/app"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// client is an ACP client on a server of its own, as one `corex acp` process
// has: it writes and reads the protocol's lines, and keeps them.
type client struct {
	t    *testing.T
	in   *io.PipeWriter
	done chan error
	stop context.CancelCauseFunc
	id   int

	mu    sync.Mutex
	log   []string
	got   []map[string]any
	read  int // of got, what a wait has passed
	fresh chan struct{}
}

type msg = map[string]any

// connect starts a server in w for a client that takes forms, or not, and
// answers its initialize. change adjusts the server's configuration.
func connect(t *testing.T, w *app.ACPWorld, forms bool, change func(*acp.Config)) *client {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	op, err := app.Env.ResolveOperator(w.Env(), func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	cfg := acp.Config{In: inR, Out: outW, Version: "test", Store: w.Env().Store, Operator: op,
		Env: func() (app.Env, error) { return w.Env(), nil }, Poll: 5 * time.Millisecond, Finish: 5 * time.Second}
	if change != nil {
		change(&cfg)
	}
	ctx, stop := context.WithCancelCause(context.Background())
	c := &client{t: t, in: inW, done: make(chan error, 1), stop: stop, fresh: make(chan struct{}, 1)}
	go func() { c.done <- acp.Serve(ctx, cfg); _ = outW.Close() }()
	go func() {
		for sc := bufio.NewReader(outR); ; {
			line, err := sc.ReadString('\n')
			if err != nil {
				return
			}
			var m msg
			if err := json.Unmarshal([]byte(line), &m); err != nil {
				t.Errorf("stdout carries %q: %v", line, err)
			}
			c.mu.Lock()
			c.log, c.got = append(c.log, "< "+strings.TrimSpace(line)), append(c.got, m)
			c.mu.Unlock()
			select {
			case c.fresh <- struct{}{}:
			default:
			}
		}
	}()
	t.Cleanup(func() {
		c.hangUp()
		if dir := os.Getenv("COREX_ACP_TRANSCRIPTS"); dir != "" {
			c.mu.Lock()
			defer c.mu.Unlock()
			f, err := os.OpenFile(filepath.Join(dir, strings.ReplaceAll(t.Name(), "/", "_")+".txt"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
			if err == nil {
				fmt.Fprintf(f, "# connection\n%s\n", strings.Join(c.log, "\n"))
				_ = f.Close()
			}
		}
	})
	caps := msg{}
	if forms {
		caps["elicitation"] = msg{"form": msg{}}
	}
	r := c.call("initialize", msg{"protocolVersion": 2, "capabilities": caps, "info": msg{"name": "test", "version": "0"}})
	if r["protocolVersion"] != 2.0 {
		t.Fatalf("initialize: %v", r)
	}
	return c
}

func (c *client) write(m msg) {
	c.t.Helper()
	m["jsonrpc"] = "2.0"
	b, err := json.Marshal(m)
	if err != nil {
		c.t.Fatal(err)
	}
	c.mu.Lock()
	c.log = append(c.log, "> "+string(b))
	c.mu.Unlock()
	if _, err := c.in.Write(append(b, '\n')); err != nil {
		c.t.Fatal(err)
	}
}

func (c *client) request(method string, params msg) int {
	c.t.Helper()
	c.id++
	c.write(msg{"id": c.id, "method": method, "params": params})
	return c.id
}

func (c *client) notify(method string, params msg) {
	c.t.Helper()
	c.write(msg{"method": method, "params": params})
}

// next returns the first message past the last one waited for that match
// takes.
func (c *client) next(what string, match func(msg) bool) msg {
	c.t.Helper()
	deadline := time.After(15 * time.Second)
	for {
		c.mu.Lock()
		for i := c.read; i < len(c.got); i++ {
			if match(c.got[i]) {
				c.read = i + 1
				m := c.got[i]
				c.mu.Unlock()
				return m
			}
		}
		c.mu.Unlock()
		select {
		case <-c.fresh:
		case <-deadline:
			c.mu.Lock()
			defer c.mu.Unlock()
			c.t.Fatalf("no %s in:\n%s", what, strings.Join(c.log, "\n"))
		}
	}
}

// answered is the answer to request id, wherever it stands in the log.
func (c *client) answered(id int) msg {
	c.t.Helper()
	c.mu.Lock()
	at := c.read
	c.read = 0
	c.mu.Unlock()
	m := c.next(fmt.Sprintf("answer to %d", id), func(m msg) bool { return m["method"] == nil && m["id"] == float64(id) })
	c.mu.Lock()
	c.read = at
	c.mu.Unlock()
	return m
}

func (c *client) call(method string, params msg) msg {
	c.t.Helper()
	m := c.answered(c.request(method, params))
	r, ok := m["result"].(msg)
	if !ok {
		c.t.Fatalf("%s: %v", method, m)
	}
	return r
}

// refused is the error of a request that must fail.
func (c *client) refused(method string, params msg) (code int, text string, data msg) {
	c.t.Helper()
	m := c.answered(c.request(method, params))
	e, ok := m["error"].(msg)
	if !ok {
		c.t.Fatalf("%s was taken: %v", method, m)
	}
	data, _ = e["data"].(msg)
	return int(e["code"].(float64)), e["message"].(string), data
}

func (c *client) newSession(dir string) string {
	c.t.Helper()
	return c.call("session/new", msg{"cwd": dir})["sessionId"].(string)
}

func text(s string) []msg { return []msg{{"type": "text", "text": s}} }

func (c *client) prompt(session, s string) string {
	c.t.Helper()
	return c.call("session/prompt", msg{"sessionId": session, "prompt": text(s)})["messageId"].(string)
}

func update(m msg) msg {
	if m["method"] != "session/update" {
		return nil
	}
	return m["params"].(msg)["update"].(msg)
}

// state waits for the next state_update and wants it to be s, such as
// "idle/end_turn".
func (c *client) state(s string) msg {
	c.t.Helper()
	var got msg
	c.next("state "+s, func(m msg) bool {
		if u := update(m); u != nil && u["sessionUpdate"] == "state_update" {
			got = u
			return true
		}
		return false
	})
	have := got["state"].(string)
	if r, ok := got["stopReason"].(string); ok {
		have += "/" + r
	}
	if have != s {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.t.Fatalf("state %s, want %s:\n%s", have, s, strings.Join(c.log, "\n"))
	}
	return got
}

// said waits for the next message of kind and returns its id and text.
func (c *client) said(kind string) (id, s string) {
	c.t.Helper()
	u := update(c.next(kind, func(m msg) bool { u := update(m); return u != nil && u["sessionUpdate"] == kind }))
	return u["messageId"].(string), u["content"].([]any)[0].(msg)["text"].(string)
}

// asked waits for a question to the client.
func (c *client) asked() (id any, message string) {
	c.t.Helper()
	m := c.next("elicitation/create", func(m msg) bool { return m["method"] == "elicitation/create" })
	return m["id"], m["params"].(msg)["message"].(string)
}

func (c *client) answer(id any, result msg) {
	c.t.Helper()
	c.write(msg{"id": id, "result": result})
}

// quiet fails when anything match takes arrives within a while.
func (c *client) quiet(what string, match func(msg) bool) {
	c.t.Helper()
	time.Sleep(60 * time.Millisecond)
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, m := range c.got[c.read:] {
		if match(m) {
			c.t.Fatalf("%s: %v in:\n%s", what, m, strings.Join(c.log, "\n"))
		}
	}
}

// hangUp closes the server's stdin and waits for it to end.
func (c *client) hangUp() error {
	c.t.Helper()
	_ = c.in.Close()
	select {
	case err := <-c.done:
		c.done <- err
		return err
	case <-time.After(15 * time.Second):
		c.t.Fatal("the server goes on after its client left")
		return nil
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); !ok(); time.Sleep(3 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("never: %s", what)
		}
	}
}

// read waits for mail to the lead and has it read all of it.
func read(t *testing.T, lead app.Epic) []string {
	t.Helper()
	eventually(t, "mail to the lead", func() bool { return lead.Unread() > 0 })
	return lead.Read()
}

// begin opens a session whose first prompt opened an Epic.
func begin(t *testing.T, w *app.ACPWorld, c *client, s string) (session string, lead app.Epic) {
	t.Helper()
	n := w.Opened()
	session = c.newSession(w.Dir)
	c.prompt(session, s)
	c.state("running")
	eventually(t, "the Epic opened", func() bool {
		rec, err := w.Env().Store.ACPSession(session)
		return err == nil && rec.Epic != ""
	})
	return session, w.Epic(n + 1)
}

// A prompt opens an Epic in the client's directory with the prompt as its
// lead's brief, is told back under the id it is answered with, and the turn
// ends with the hand-back as the agent's last message.
func TestACPPromptEndsInAHandBack(t *testing.T) {
	w := app.NewACPWorld(t)
	c := connect(t, w, true, nil)
	session := c.newSession(w.Dir)
	id := c.prompt(session, "Fix the login bug.\nIt fails on Safari.")
	if told, s := c.said("user_message"); told != id || s != "Fix the login bug.\nIt fails on Safari." {
		t.Errorf("told back %s %q, want %s", told, s, id)
	}
	c.state("running")
	eventually(t, "the Epic opened", func() bool { return w.Opened() == 1 })
	lead := w.Epic(1)
	brief, dir := lead.Brief()
	if !strings.Contains(brief, "Fix the login bug.\nIt fails on Safari.") || dir != w.Dir {
		t.Errorf("the lead starts in %s with:\n%s", dir, brief)
	}
	eventually(t, "the session knows its Epic", func() bool { rec, _ := w.Env().Store.ACPSession(session); return rec.Epic == lead.Session })
	report := "# Done\n\nSafari sends no `Origin`; it is allowed now.\n"
	lead.HandBack(report)
	if _, s := c.said("agent_message"); strings.TrimSpace(s) != strings.TrimSpace(report) {
		t.Errorf("the final text is %q", s)
	}
	c.state("idle/end_turn")
	list := c.call("session/list", msg{"cwd": w.Dir})["sessions"].([]any)
	if len(list) != 1 || list[0].(msg)["sessionId"] != session || list[0].(msg)["title"] != "Fix the login bug." {
		t.Errorf("session/list: %v", list)
	}
}

// The session, its Epic, and the Epic's Rex session are named by the prompt's
// first line without its Markdown marks; the lead still reads them.
func TestACPNamesTheEpicWithoutMarks(t *testing.T) {
	w := app.NewACPWorld(t)
	c := connect(t, w, true, nil)
	const prompt = "# Fix the `login` **bug**\n\nIt fails on Safari."
	session, lead := begin(t, w, c, prompt)
	const want = "Fix the login bug"
	if list := c.call("session/list", msg{"cwd": w.Dir})["sessions"].([]any); len(list) != 1 || list[0].(msg)["title"] != want {
		t.Errorf("session/list: %v, want the title %q", list, want)
	}
	if epic, label := lead.Name(); epic != want || label != want {
		t.Errorf("%s: the Epic is named %q and its session %q, want %q", session, epic, label, want)
	}
	if brief, _ := lead.Brief(); !strings.Contains(brief, prompt) {
		t.Errorf("the lead starts with:\n%s", brief)
	}
}

// An open that a corex which named Epics otherwise began, and did not live to
// record, is finished under the name it began with: no second Epic, and no
// refusal of its op id.
func TestACPResumeFinishesAnOpenUnderItsOldName(t *testing.T) {
	w := app.NewACPWorld(t)
	c := connect(t, w, true, nil)
	session := c.newSession(w.Dir)
	if err := c.hangUp(); err != nil {
		t.Fatal(err)
	}
	const prompt, name = "# Fix the login", "# Fix the login"
	op, err := w.Env().ResolveOperator(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Env().OpenClientEpic(context.Background(), op, app.EpicRequest{Name: name, Dir: w.Dir, Asked: prompt, OpenedBy: store.OriginACP, OpID: "acp:" + session + ":m1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Env().Store.UpdateACPSession(context.Background(), session, func(rec *store.ACPSession) error {
		rec.Title = name
		rec.Prompts = append(rec.Prompts, store.ACPPrompt{ID: "m1", Content: json.RawMessage(`[{"type":"text","text":"# Fix the login"}]`), Text: prompt})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	c = connect(t, w, true, nil)
	c.request("session/resume", msg{"sessionId": session, "cwd": w.Dir})
	c.state("running")
	eventually(t, "the message was delivered", func() bool { return promptState(t, w, session, "m1") != store.ACPPromptWaiting })
	rec, err := w.Env().Store.ACPSession(session)
	if err != nil || rec.Prompt("m1").State != store.ACPPromptSent || rec.Epic != w.Epic(1).Session || w.Opened() != 1 {
		t.Errorf("%d Epics opened, the session has %+v %v", w.Opened(), rec, err)
	}
}

// A prompt that names a goal contract by its absolute path runs that file;
// one that names two is refused.
func TestACPPromptNamesAContract(t *testing.T) {
	w := app.NewACPWorld(t)
	c := connect(t, w, true, nil)
	dir := t.TempDir()
	goal, other, notes := filepath.Join(dir, "goal.md"), filepath.Join(dir, "other.md"), filepath.Join(dir, "notes.md")
	for path, s := range map[string]string{goal: "GOAL: x\n\nDONE WHEN:\n- true\n", other: "GOAL: y\nDONE WHEN: true\n", notes: "no contract\n"} {
		if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	session := c.newSession(w.Dir)
	if code, s, _ := c.refused("session/prompt", msg{"sessionId": session, "prompt": text("run " + goal + " and " + other)}); code != -32602 || !strings.Contains(s, "two goal contracts") {
		t.Errorf("two contracts: %d %s", code, s)
	}
	c.prompt(session, "执行 "+goal+"，参考 "+notes+"。")
	eventually(t, "the Epic opened", func() bool { rec, _ := w.Env().Store.ACPSession(session); return rec.Epic != "" })
	g, ok, err := w.Env().Store.Grant(w.Epic(1).Session)
	if err != nil || !ok || g.Contract != goal || !strings.Contains(g.Asked, "执行") {
		t.Errorf("the grant: %+v %v %v", g, ok, err)
	}
	const asks = "a call it reserves and does not tell you to ask is no question"
	if brief, _ := w.Epic(1).Brief(); !strings.Contains(brief, asks) || !strings.Contains(brief, "Load skill run-goal") {
		t.Errorf("the lead of a contract starts with:\n%s", brief)
	}
	_, own := begin(t, w, c, "Write the page.")
	if brief, _ := own.Brief(); strings.Contains(brief, "contract") {
		t.Errorf("the lead of a message starts with:\n%s", brief)
	}
}

// A lead's question makes the session wait for the client. A number is sent
// to the lead as the choice it picks, and words as they are.
func TestACPQuestionAnswered(t *testing.T) {
	for _, tc := range []struct{ name, answer, sent string }{
		{"by number", "2", "2. SQLite"},
		{"in words", "Neither: keep files.", "Neither: keep files."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := app.NewACPWorld(t)
			c := connect(t, w, true, nil)
			_, lead := begin(t, w, c, "Pick a store.")
			lead.Ask("Which database?", "PostgreSQL", "SQLite")
			if _, s := c.said("agent_message"); !strings.Contains(s, "Which database?\n\n1. PostgreSQL\n2. SQLite") {
				t.Errorf("the question told is %q", s)
			}
			c.state("requires_action")
			id, s := c.asked()
			if !strings.Contains(s, "1. PostgreSQL\n2. SQLite") {
				t.Errorf("asked %q", s)
			}
			c.answer(id, msg{"action": "accept", "content": msg{"answer": tc.answer}})
			if _, s := c.said("user_message"); s != tc.sent {
				t.Errorf("the answer told is %q, want %q", s, tc.sent)
			}
			c.state("running")
			if got := read(t, lead); len(got) != 1 || got[0] != tc.sent {
				t.Errorf("the lead read %q, want %q", got, tc.sent)
			}
			lead.HandBack("done")
			c.state("idle/end_turn")
		})
	}
}

// The form of a question carries its choices as data beside the one text
// field, which stays as it was: a client that knows no choices still reads
// them in the message, and one that shows them as buttons sends a const.
func TestACPQuestionCarriesItsChoices(t *testing.T) {
	w := app.NewACPWorld(t)
	c := connect(t, w, true, nil)
	_, lead := begin(t, w, c, "Pick a store.")
	form := func() msg {
		t.Helper()
		m := c.next("elicitation/create", func(m msg) bool { return m["method"] == "elicitation/create" })
		c.answer(m["id"], msg{"action": "accept", "content": msg{"answer": "1"}})
		return m["params"].(msg)
	}
	schema := func(help string) msg {
		return msg{"type": "object", "required": []any{"answer"}, "properties": msg{"answer": msg{"type": "string", "title": "Answer", "description": help}}}
	}
	lead.Ask("Which database?", "PostgreSQL", "SQLite")
	got := form()
	if want := (msg{"corex": msg{"question": "Which database?", "choices": []any{msg{"const": "1", "title": "PostgreSQL"}, msg{"const": "2", "title": "SQLite"}}}}); !reflect.DeepEqual(got["_meta"], want) {
		t.Errorf("_meta %v, want %v", got["_meta"], want)
	}
	if want := schema("A number from 1 to 2, or your own words."); !reflect.DeepEqual(got["requestedSchema"], want) || got["message"] != "Which database?\n\n1. PostgreSQL\n2. SQLite" {
		t.Errorf("the form is %v", got)
	}
	lead.Ask("Which name?")
	if got = form(); got["_meta"] != nil || !reflect.DeepEqual(got["requestedSchema"], schema("Your answer, in your own words.")) {
		t.Errorf("the form of an open question is %v", got)
	}
}

// Declining a question tells the lead nothing and ends the turn. The question
// stays open, and the client's next message answers it.
func TestACPQuestionDeclined(t *testing.T) {
	for _, action := range []string{"decline", "cancel"} {
		t.Run(action, func(t *testing.T) {
			w := app.NewACPWorld(t)
			c := connect(t, w, true, nil)
			session, lead := begin(t, w, c, "Pick a store.")
			seq := lead.Ask("Which database?", "PostgreSQL", "SQLite")
			id, _ := c.asked()
			c.answer(id, msg{"action": action})
			c.state("idle/end_turn")
			c.quiet("asked again", func(m msg) bool { return m["method"] == "elicitation/create" })
			if n := lead.Unread(); n != 0 {
				t.Fatalf("a declined question sent the lead %d messages", n)
			}
			c.prompt(session, "1")
			c.state("running")
			if got := read(t, lead); len(got) != 1 || got[0] != "1. PostgreSQL" {
				t.Errorf("the lead read %q", got)
			}
			rows, err := w.Env().ClientRows(epicOf(t, w, lead), seq)
			if err != nil || len(rows) != 1 || rows[0].InReplyTo != seq {
				t.Errorf("the answer kept: %+v %v", rows, err)
			}
		})
	}
}

func epicOf(t *testing.T, w *app.ACPWorld, lead app.Epic) app.ClientEpic {
	t.Helper()
	e, err := w.Env().ClientEpic(lead.Session, store.OriginACP)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// A client that takes no forms reads the question as a message that ends the
// turn, and its next prompt answers it.
func TestACPQuestionWithoutForms(t *testing.T) {
	w := app.NewACPWorld(t)
	c := connect(t, w, false, nil)
	session, lead := begin(t, w, c, "Pick a store.")
	lead.Ask("Which database?", "PostgreSQL", "SQLite")
	if _, s := c.said("agent_message"); !strings.Contains(s, "Answer with a number from 1 to 2") {
		t.Errorf("the question told is %q", s)
	}
	c.state("idle/end_turn")
	c.prompt(session, "2")
	c.state("running")
	if got := read(t, lead); len(got) != 1 || got[0] != "2. SQLite" {
		t.Errorf("the lead read %q", got)
	}
}

// After a hand-back the next prompt goes to the same lead, and its hand-back
// ends that turn.
func TestACPReworkInTheSameSession(t *testing.T) {
	w := app.NewACPWorld(t)
	c := connect(t, w, true, nil)
	session, lead := begin(t, w, c, "Write the page.")
	lead.HandBack("first version")
	c.state("idle/end_turn")
	c.prompt(session, "Make the title larger.")
	c.state("running")
	if got := read(t, lead); len(got) != 1 || got[0] != "Make the title larger." {
		t.Errorf("the lead read %q", got)
	}
	lead.HandBack("second version")
	if _, s := c.said("agent_message"); s != "second version" {
		t.Errorf("the final text is %q", s)
	}
	c.state("idle/end_turn")
	// The same words for other work are another hand-back; said twice for the
	// same work, they are one.
	c.prompt(session, "And the footer.")
	c.state("running")
	read(t, lead)
	lead.HandBack("second version")
	c.state("idle/end_turn")
	lead.HandBack("second version")
	c.quiet("told again", func(m msg) bool { return update(m) != nil })
	if n := w.Opened(); n != 1 {
		t.Errorf("%d Epics opened", n)
	}
}

// A prompt while the lead works goes to it at once. A hand-back made before
// it was read does not answer it: the turn goes on to the next one.
func TestACPMoreWorkWhileItRuns(t *testing.T) {
	w := app.NewACPWorld(t)
	c := connect(t, w, true, nil)
	session, lead := begin(t, w, c, "Write the page.")
	c.prompt(session, "Also write its test.")
	eventually(t, "mail to the lead", func() bool { return lead.Unread() == 1 })
	lead.HandBack("the page")
	if _, s := c.said("agent_message"); s != "the page" {
		t.Errorf("told %q", s)
	}
	c.quiet("the turn ended", func(m msg) bool { u := update(m); return u != nil && u["state"] == "idle" })
	time.Sleep(5 * time.Millisecond)
	if got := lead.Read(); len(got) != 1 || got[0] != "Also write its test." {
		t.Errorf("the lead read %q", got)
	}
	lead.HandBack("the test")
	if _, s := c.said("agent_message"); s != "the test" {
		t.Errorf("told %q", s)
	}
	c.state("idle/end_turn")
	// One that was read before the hand-back is answered by it.
	c.prompt(session, "And its docs.")
	c.state("running")
	c.prompt(session, "In English.")
	eventually(t, "both messages", func() bool { return lead.Unread() == 2 })
	lead.Read()
	time.Sleep(5 * time.Millisecond)
	lead.HandBack("the docs")
	c.state("idle/end_turn")
}

// session/cancel interrupts the agents, withdraws an open question, and
// keeps the Epic, which `epic list` then tells as stopped; the next prompt
// goes to the same lead and starts it again.
func TestACPCancelKeepsTheEpic(t *testing.T) {
	w := app.NewACPWorld(t)
	c := connect(t, w, true, nil)
	session, lead := begin(t, w, c, "Write the page.")
	c.notify("session/cancel", msg{"sessionId": session})
	c.state("idle/cancelled")
	if lead.Working() || lead.Killed() {
		t.Errorf("after the cancel: working %v, killed %v", lead.Working(), lead.Killed())
	}
	if !lead.ToldStopped() {
		t.Error("epic list does not say the Epic is stopped after the cancel")
	}
	c.prompt(session, "Start over, smaller.")
	c.state("running")
	if got := read(t, lead); len(got) != 1 || !strings.HasSuffix(got[0], "Start over, smaller.") {
		t.Errorf("the lead read %q", got)
	}
	if lead.ToldStopped() {
		t.Error("epic list says the Epic is stopped after the next prompt")
	}
	lead.Ask("How small?")
	id, _ := c.asked()
	c.notify("session/cancel", msg{"sessionId": session})
	// The protocol asks for both and sets no order between them.
	stopped := false
	c.next("the question withdrawn", func(m msg) bool {
		if u := update(m); u != nil && u["state"] == "idle" && u["stopReason"] == "cancelled" {
			stopped = true
		}
		p, _ := m["params"].(msg)
		return m["method"] == "$/cancel_request" && p["requestId"] == id
	})
	if !stopped {
		c.state("idle/cancelled")
	}
	if n := w.Opened(); n != 1 {
		t.Errorf("%d Epics opened", n)
	}
}

// slowPipe is a client that has read a question while the write of it has not
// returned yet: that waits for written.
type slowPipe struct {
	io.Writer
	written chan struct{}
}

func (p slowPipe) Write(b []byte) (int, error) {
	n, err := p.Writer.Write(b)
	if bytes.Contains(b, []byte(`"elicitation/create"`)) {
		<-p.written
	}
	return n, err
}

// A question the client has read is taken back even when the cancel comes
// before the write of it returned.
func TestACPCancelAsTheQuestionIsWritten(t *testing.T) {
	w := app.NewACPWorld(t)
	written := make(chan struct{})
	c := connect(t, w, true, func(cfg *acp.Config) { cfg.Out = slowPipe{cfg.Out, written} })
	release := sync.OnceFunc(func() { close(written) })
	t.Cleanup(release) // before connect's own, which waits for the server
	session, lead := begin(t, w, c, "Write the page.")
	lead.Ask("How small?")
	id, _ := c.asked()
	c.notify("session/cancel", msg{"sessionId": session})
	// The stop is written after the question is withdrawn. Its record is one read;
	// ToldStopped compares two, which differ while it is being written.
	eventually(t, "the Epic stopped", func() bool { _, stands, err := w.Env().Store.EpicStop(lead.Session); return err == nil && stands })
	release()
	c.next("the question withdrawn", func(m msg) bool {
		p, _ := m["params"].(msg)
		return m["method"] == "$/cancel_request" && p["requestId"] == id
	})
}

// A cancel while the Epic is being opened waits for its lead, stops it, and
// drops the prompts sent meanwhile.
func TestACPCancelWhileOpening(t *testing.T) {
	w := app.NewACPWorld(t)
	hold := make(chan struct{})
	w.Starting = func() { <-hold }
	c := connect(t, w, true, nil)
	session := c.newSession(w.Dir)
	c.prompt(session, "Write the page.")
	c.state("running")
	c.prompt(session, "And its test.")
	c.notify("session/cancel", msg{"sessionId": session})
	id := c.request("session/prompt", msg{"sessionId": session, "prompt": text("Only the title.")})
	time.Sleep(20 * time.Millisecond)
	close(hold)
	c.state("idle/cancelled")
	c.state("running")
	if m := c.answered(id); m["error"] != nil {
		t.Errorf("the prompt after the cancel: %v", m)
	}
	lead := w.Epic(1)
	if got := read(t, lead); len(got) != 1 || !strings.HasSuffix(got[0], "Only the title.") {
		t.Errorf("the lead read %q", got)
	}
}

// A request the client withdraws is still answered, once, however soon the
// withdrawal follows it.
func TestACPWithdrawnRequest(t *testing.T) {
	w := app.NewACPWorld(t)
	c := connect(t, w, true, nil)
	for range 200 {
		id := c.request("session/prompt", msg{"sessionId": "none", "prompt": text("x")})
		c.notify("$/cancel_request", msg{"requestId": id})
		if code := int(c.answered(id)["error"].(msg)["code"].(float64)); code != -32800 && code != -32002 {
			t.Fatalf("answered %d", code)
		}
	}
}

// A cancel covers a message whose Epic could not be opened, too: the session
// says cancelled, not that it failed.
func TestACPCancelWhileOpeningFails(t *testing.T) {
	w := app.NewACPWorld(t)
	hold := make(chan struct{})
	w.FailNextSession(func() { <-hold })
	c := connect(t, w, true, nil)
	session := c.newSession(w.Dir)
	c.prompt(session, "Write the page.")
	c.state("running")
	c.notify("session/cancel", msg{"sessionId": session})
	time.Sleep(20 * time.Millisecond)
	close(hold)
	c.state("idle/cancelled")
	c.quiet("told of the failure", func(m msg) bool { u := update(m); return u != nil && u["sessionUpdate"] == "agent_message" })
	c.prompt(session, "Write it again.")
	c.state("running")
	eventually(t, "the Epic opened", func() bool { rec, _ := w.Env().Store.ACPSession(session); return rec.Epic != "" })
}

// An Epic that could not be opened ends the turn with the reason, short
// enough to read; the next prompt opens one.
func TestACPOpenFails(t *testing.T) {
	w := app.NewACPWorld(t)
	w.FailNextSession(func() {})
	c := connect(t, w, true, nil)
	session := c.newSession(w.Dir)
	c.prompt(session, "Write the page.")
	c.state("running")
	if _, s := c.said("agent_message"); !strings.Contains(s, "too many sessions") || !strings.Contains(s, "create the Epic's session") || len(s) > 1000 {
		t.Errorf("told %q", s)
	}
	c.state("idle/error")
	c.prompt(session, "Write it again.")
	c.state("running")
	eventually(t, "the Epic opened", func() bool { rec, _ := w.Env().Store.ACPSession(session); return rec.Epic != "" })
}

// gate is a server's stdout that can be held shut: the server's next write
// says so and waits.
type gate struct {
	io.Writer
	mu   sync.Mutex
	held chan struct{} // closed by the write that waits
	open chan struct{}
}

func (g *gate) shut() (held <-chan struct{}, open func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.held, g.open = make(chan struct{}), make(chan struct{})
	return g.held, sync.OnceFunc(func() { close(g.open) })
}

func (g *gate) Write(b []byte) (int, error) {
	g.mu.Lock()
	held, open := g.held, g.open
	g.held = nil
	g.mu.Unlock()
	if held != nil {
		close(held)
		<-open
	}
	return g.Writer.Write(b)
}

func promptState(t *testing.T, w *app.ACPWorld, session, id string) string {
	t.Helper()
	rec, err := w.Env().Store.ACPSession(session)
	if err != nil || rec.Prompt(id) == nil {
		t.Fatalf("the message %s: %+v %v", id, rec, err)
	}
	return rec.Prompt(id).State
}

// The message after one that failed opens the Epic by itself, whether it came
// while the first was being delivered or once that had failed and the session
// had yet to take note of it.
func TestACPNextMessageAfterAFailedOne(t *testing.T) {
	for _, tc := range []struct {
		name string
		// send fails the first message, by calling fail, and sends the second.
		send func(t *testing.T, w *app.ACPWorld, c *client, out *gate, session, first string, fail func())
	}{
		{"sent while the Epic opens", func(_ *testing.T, _ *app.ACPWorld, c *client, _ *gate, session, _ string, fail func()) {
			c.prompt(session, "Write it again.")
			fail()
		}},
		{"sent before the failure is taken note of", func(t *testing.T, w *app.ACPWorld, c *client, out *gate, session, first string, fail func()) {
			// The session is kept at the answer to a resume meanwhile, and
			// takes the client's next request before anything else.
			held, open := out.shut()
			defer open()
			c.request("session/resume", msg{"sessionId": session, "cwd": w.Dir})
			<-held
			fail()
			eventually(t, "the first message failed", func() bool { return promptState(t, w, session, first) == store.ACPPromptFailed })
			c.request("session/prompt", msg{"sessionId": session, "prompt": text("Write it again.")})
			// The server reads on, so it has queued the prompt.
			if _, err := io.WriteString(c.in, "\n"); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := app.NewACPWorld(t)
			hold := make(chan struct{})
			fail := sync.OnceFunc(func() { close(hold) })
			defer fail()
			w.FailNextSession(func() { <-hold })
			var out *gate
			c := connect(t, w, true, func(cfg *acp.Config) { out = &gate{Writer: cfg.Out}; cfg.Out = out })
			session := c.newSession(w.Dir)
			first := c.prompt(session, "Write the page.")
			c.state("running")
			tc.send(t, w, c, out, session, first, fail)
			eventually(t, "the Epic opened", func() bool { rec, _ := w.Env().Store.ACPSession(session); return rec.Epic != "" })
			if brief, _ := w.Epic(1).Brief(); !strings.Contains(brief, "Write it again.") || strings.Contains(brief, "Write the page.") {
				t.Errorf("the lead starts with:\n%s", brief)
			}
			w.Epic(1).HandBack("the page")
			c.next("the hand-back", func(m msg) bool {
				u := update(m)
				if u != nil && u["sessionUpdate"] == "notice" {
					t.Errorf("told %v", u)
				}
				return u != nil && u["sessionUpdate"] == "agent_message" && u["content"].([]any)[0].(msg)["text"] == "the page"
			})
			c.state("idle/end_turn")
			if n := w.Opened(); n != 1 || w.Epic(1).Unread() != 0 {
				t.Errorf("%d Epics opened, %d messages to the lead", n, w.Epic(1).Unread())
			}
		})
	}
}

// A message that failed for want of its Epic's records leaves the one after
// it to be tried as well: neither waits for the client to say something else.
func TestACPNextMessageWhenTheEpicCannotBeRead(t *testing.T) {
	w := app.NewACPWorld(t)
	c := connect(t, w, true, nil)
	session, lead := begin(t, w, c, "Write the page.")
	st := w.Env().Store
	unlock, err := st.LockACPDelivery(context.Background(), session)
	if err != nil {
		t.Fatal(err)
	}
	release := sync.OnceFunc(unlock)
	defer release()
	first, second := c.prompt(session, "Also its test."), c.prompt(session, "And its docs.")
	origin, _, err := st.EpicOrigin(lead.Session)
	if err != nil {
		t.Fatal(err)
	}
	lost := origin
	lost.OpenedBy = "nobody"
	if err := st.PutEpicOrigin(lost); err != nil {
		t.Fatal(err)
	}
	release()
	for _, id := range []string{first, second} {
		eventually(t, "the message failed", func() bool { return promptState(t, w, session, id) == store.ACPPromptFailed })
	}
	if err := st.PutEpicOrigin(origin); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, s := c.said("agent_message"); !strings.Contains(s, "could not deliver this message") {
			t.Errorf("told %q", s)
		}
	}
	if n := lead.Unread(); n != 0 {
		t.Errorf("the lead has %d messages", n)
	}
}

// A message whose failure could not be recorded is not tried again at once,
// and holds up the one after it: the client's next request takes both to the
// Epic, in their order.
func TestACPFailureThatCannotBeRecorded(t *testing.T) {
	w := app.NewACPWorld(t)
	hold := make(chan struct{})
	fail := sync.OnceFunc(func() { close(hold) })
	defer fail()
	w.FailNextSession(func() { <-hold })
	c := connect(t, w, true, nil)
	session := c.newSession(w.Dir)
	first := c.prompt(session, "Write the page.")
	c.state("running")
	c.prompt(session, "And its test.")
	dir := filepath.Join(w.Env().Store.P.Extensions(), "acp", "sessions")
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	fail()
	u := update(c.next("notice", func(m msg) bool { u := update(m); return u != nil && u["sessionUpdate"] == "notice" }))
	if u["title"] != "corex could not deliver your message yet" {
		t.Errorf("the notice: %v", u)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	c.quiet("told more", func(m msg) bool { return update(m) != nil })
	if n := w.Opened(); n != 0 || promptState(t, w, session, first) != store.ACPPromptWaiting {
		t.Fatalf("tried again at once: %d Epics opened", n)
	}
	c.prompt(session, "And its docs.")
	eventually(t, "the Epic opened", func() bool { rec, _ := w.Env().Store.ACPSession(session); return rec.Epic != "" })
	lead := w.Epic(1)
	if brief, _ := lead.Brief(); !strings.Contains(brief, "Write the page.") {
		t.Errorf("the lead starts with:\n%s", brief)
	}
	eventually(t, "both messages", func() bool { return lead.Unread() == 2 })
	if got := lead.Read(); got[0] != "And its test." || got[1] != "And its docs." {
		t.Errorf("the lead read %q", got)
	}
}

// Work that cannot be stopped is not called cancelled.
func TestACPCancelThatFails(t *testing.T) {
	w := app.NewACPWorld(t)
	c := connect(t, w, true, nil)
	session, lead := begin(t, w, c, "Write the page.")
	lead.Stubborn()
	c.notify("session/cancel", msg{"sessionId": session})
	u := update(c.next("notice", func(m msg) bool { u := update(m); return u != nil && u["sessionUpdate"] == "notice" }))
	if !strings.Contains(u["description"].(string), "did not end their turn") {
		t.Errorf("the notice: %v", u)
	}
	if meta, _ := u["_meta"].(msg); meta == nil || meta["corex"].(msg)["code"] == "" {
		t.Errorf("the notice has no cause: %v", u)
	}
}

// session/close ends the work and the Epic. The session can still be read,
// and takes no more prompts.
func TestACPClose(t *testing.T) {
	w := app.NewACPWorld(t)
	c := connect(t, w, true, nil)
	session, lead := begin(t, w, c, "Write the page.")
	id := c.request("session/close", msg{"sessionId": session})
	c.state("idle/cancelled")
	if m := c.answered(id); m["error"] != nil {
		t.Fatalf("session/close: %v", m)
	}
	if !lead.Killed() || !epicOf(t, w, lead).Closed {
		t.Error("the Epic is still open")
	}
	if code, _, _ := c.refused("session/prompt", msg{"sessionId": session, "prompt": text("more")}); code != -32002 {
		t.Errorf("a prompt after the close: %d", code)
	}
	c.call("session/close", msg{"sessionId": session})
	c.call("session/resume", msg{"sessionId": session, "cwd": w.Dir})
	c.state("idle/cancelled")
	if _, s, data := c.refused("session/prompt", msg{"sessionId": session, "prompt": text("more")}); data["reason"] != "epic_closed" {
		t.Errorf("a prompt to the closed Epic: %s %v", s, data)
	}
}

// A prompt sent again under its idempotency key opens no second Epic and
// sends no second message, on this connection or a later one. A key belongs
// to its session, and a refused prompt leaves it unused.
func TestACPRepeatedIdempotencyKey(t *testing.T) {
	w := app.NewACPWorld(t)
	c := connect(t, w, true, nil)
	session := c.newSession(w.Dir)
	keyed := func(session, key, s string) msg {
		return msg{"sessionId": session, "prompt": text(s), "idempotencyKey": key}
	}
	if code, _, _ := c.refused("session/prompt", keyed(session, "k1", " ")); code != -32602 {
		t.Errorf("an empty prompt: %d", code)
	}
	first := c.call("session/prompt", keyed(session, "k1", "Write the page."))["messageId"]
	if again := c.call("session/prompt", keyed(session, "k1", "Write the page."))["messageId"]; again != first {
		t.Errorf("the retry is message %v, want %v", again, first)
	}
	eventually(t, "the Epic opened", func() bool { rec, _ := w.Env().Store.ACPSession(session); return rec.Epic != "" })
	lead := w.Epic(1)
	second := c.call("session/prompt", keyed(session, "k2", "Also its test."))["messageId"]
	eventually(t, "mail to the lead", func() bool { return lead.Unread() == 1 })
	if err := c.hangUp(); err != nil {
		t.Fatal(err)
	}
	c = connect(t, w, true, nil)
	c.call("session/resume", msg{"sessionId": session, "cwd": w.Dir})
	for key, want := range map[string]any{"k1": first, "k2": second} {
		if again := c.call("session/prompt", keyed(session, key, "Write the page."))["messageId"]; again != want {
			t.Errorf("%s on a new connection is message %v, want %v", key, again, want)
		}
	}
	time.Sleep(50 * time.Millisecond)
	if w.Opened() != 1 || lead.Unread() != 1 {
		t.Errorf("%d Epics and %d messages, want one of each", w.Opened(), lead.Unread())
	}
	other := c.newSession(w.Dir)
	if id := c.call("session/prompt", keyed(other, "k1", "Something else."))["messageId"]; id == first {
		t.Error("the key reached into another session")
	}
	eventually(t, "a second Epic", func() bool { return w.Opened() == 2 })
}

// A second process resumes a running Epic: it replays the conversation under
// the ids the first one told, says what the session is doing now, and asks
// the open question again. Its answer reaches the lead.
func TestACPResumeWithAnOpenQuestion(t *testing.T) {
	w := app.NewACPWorld(t)
	c := connect(t, w, true, nil)
	session, lead := begin(t, w, c, "Pick a store.")
	first := c.prompt(session, "It must be small.")
	read(t, lead)
	lead.Ask("Which database?", "PostgreSQL", "SQLite")
	asked, _ := c.said("agent_message")
	c.asked()
	if err := c.hangUp(); err != nil {
		t.Fatalf("the client left: %v", err)
	}
	if lead.Killed() || w.Opened() != 1 {
		t.Fatal("the Epic did not outlive its client")
	}

	c = connect(t, w, true, nil)
	id := c.request("session/resume", msg{"sessionId": session, "cwd": w.Dir, "replayFrom": msg{"type": "start"}})
	c.answered(id)
	var kinds []string
	var ids []any
	c.mu.Lock()
	for _, m := range c.got[1:] {
		if m["id"] == float64(id) && m["method"] == nil {
			break
		}
		u := update(m)
		kind := u["sessionUpdate"].(string)
		if kind == "state_update" {
			kind = u["state"].(string)
		}
		kinds = append(kinds, kind)
		if u["messageId"] != nil {
			ids = append(ids, u["messageId"])
		}
	}
	c.mu.Unlock()
	if want := []string{"user_message", "user_message", "agent_message", "replay_complete", "session_info_update", "requires_action"}; !slices.Equal(kinds, want) {
		t.Fatalf("the resume told %v, want %v", kinds, want)
	}
	if ids[1] != first || ids[2] != asked {
		t.Errorf("replayed ids %v, want %s and %s", ids, first, asked)
	}
	q, _ := c.asked()
	c.answer(q, msg{"action": "accept", "content": msg{"answer": "2"}})
	c.state("running")
	if got := read(t, lead); len(got) != 1 || got[0] != "2. SQLite" {
		t.Errorf("the lead read %q", got)
	}
}

// A server that ended while its Epic was being opened took the prompt with
// it to no one: the next client's resume finishes the open, once.
func TestACPResumeDeliversWhatWasLeft(t *testing.T) {
	w := app.NewACPWorld(t)
	c := connect(t, w, true, nil)
	session := c.newSession(w.Dir)
	if err := c.hangUp(); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Env().Store.UpdateACPSession(context.Background(), session, func(rec *store.ACPSession) error {
		rec.Prompts = append(rec.Prompts, store.ACPPrompt{ID: "m1", Content: json.RawMessage(`[{"type":"text","text":"Write the page."}]`), Text: "Write the page."})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	a, b := connect(t, w, true, nil), connect(t, w, true, nil)
	a.request("session/resume", msg{"sessionId": session, "cwd": w.Dir})
	b.request("session/resume", msg{"sessionId": session, "cwd": w.Dir})
	a.state("running")
	b.state("running")
	eventually(t, "the Epic opened", func() bool { rec, _ := w.Env().Store.ACPSession(session); return rec.Epic != "" })
	w.Epic(1).HandBack("done")
	a.state("idle/end_turn")
	b.state("idle/end_turn")
	if w.Opened() != 1 {
		t.Errorf("two clients opened %d Epics", w.Opened())
	}
}

// A message left over that cannot be delivered now is tried once and told as
// failed; the session takes the next one.
func TestACPResumeWithNoRex(t *testing.T) {
	w := app.NewACPWorld(t)
	c := connect(t, w, true, nil)
	session := c.newSession(w.Dir)
	if err := c.hangUp(); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Env().Store.UpdateACPSession(context.Background(), session, func(rec *store.ACPSession) error {
		rec.Prompts = append(rec.Prompts, store.ACPPrompt{ID: "m1", Content: json.RawMessage(`[{"type":"text","text":"Write the page."}]`), Text: "Write the page."})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var tries atomic.Int64
	c = connect(t, w, true, func(cfg *acp.Config) {
		cfg.Env = func() (app.Env, error) {
			tries.Add(1)
			return app.Env{}, fault.New(fault.RexUnavailable, "rex is not on PATH").With("reason", "no_binary")
		}
	})
	c.request("session/resume", msg{"sessionId": session, "cwd": w.Dir})
	c.state("running")
	// Its cause is told as data too, to a client that replays the session as
	// to the one that was there.
	cause := msg{"code": "rex_unavailable", "reason": "no_binary"}
	failed := func(c *client) {
		t.Helper()
		u := update(c.next("the failure", func(m msg) bool { u := update(m); return u != nil && u["sessionUpdate"] == "agent_message" }))
		if s := u["content"].([]any)[0].(msg)["text"].(string); !strings.Contains(s, "rex is not on PATH") || !reflect.DeepEqual(u["_meta"], msg{"corex": cause}) {
			t.Errorf("told %v", u)
		}
		if e := c.state("idle/error")["error"].(msg); !strings.Contains(e["message"].(string), "rex is not on PATH") || !reflect.DeepEqual(e["data"], cause) {
			t.Errorf("the turn ended with %v", e)
		}
	}
	failed(c)
	later := connect(t, w, true, nil)
	later.request("session/resume", msg{"sessionId": session, "cwd": w.Dir, "replayFrom": msg{"type": "start"}})
	failed(later)
	time.Sleep(50 * time.Millisecond)
	if n := tries.Load(); n != 1 {
		t.Errorf("the message was tried %d times", n)
	}
}

// Closed stdin and a signal end the server and stop nothing. What it had
// accepted still reaches the lead.
func TestACPClientLeaves(t *testing.T) {
	for _, how := range []string{"stdin closes", "a signal"} {
		t.Run(how, func(t *testing.T) {
			w := app.NewACPWorld(t)
			hold := make(chan struct{})
			w.Starting = func() { <-hold }
			c := connect(t, w, true, nil)
			session := c.newSession(w.Dir)
			c.prompt(session, "Write the page.")
			c.prompt(session, "And its test.")
			terminated := errors.New("terminated")
			if how == "a signal" {
				c.stop(terminated)
			} else {
				_ = c.in.Close()
			}
			time.Sleep(20 * time.Millisecond)
			close(hold)
			if err := c.hangUp(); how == "a signal" && err != terminated || how != "a signal" && err != nil {
				t.Errorf("the server ended with %v", err)
			}
			lead := w.Epic(1)
			if lead.Killed() || !lead.Working() || lead.Unread() != 1 {
				t.Errorf("killed %v, working %v, %d messages", lead.Killed(), lead.Working(), lead.Unread())
			}
		})
	}
}

// The Epic works in the client's directory: a session does not move to
// another one, and session/new takes no path that is none.
func TestACPWorksInTheClientsDirectory(t *testing.T) {
	w := app.NewACPWorld(t)
	c := connect(t, w, true, nil)
	session, lead := begin(t, w, c, "Write the page.")
	if brief, dir := lead.Brief(); dir != w.Dir || !strings.Contains(brief, "Work in "+w.Dir+" itself") {
		t.Errorf("the lead starts in %s with:\n%s", dir, brief)
	}
	for method, params := range map[string]msg{
		"session/new":    {"cwd": filepath.Join(w.Dir, "missing")},
		"session/resume": {"sessionId": session, "cwd": t.TempDir()},
		"session/list":   {"cwd": "relative"},
	} {
		if code, s, _ := c.refused(method, params); code != -32602 {
			t.Errorf("%s: %d %s", method, code, s)
		}
	}
}

// A prompt no Epic can take is an error, not a message: nothing is told back,
// and the same key may be sent again.
func TestACPPromptThatCannotStart(t *testing.T) {
	w := app.NewACPWorld(t)
	broken := true
	c := connect(t, w, true, func(cfg *acp.Config) {
		cfg.Env = func() (app.Env, error) {
			e := w.Env()
			if broken {
				return e, fault.New(fault.RexUnavailable, "rex is not on PATH").WithHint("install Rex")
			}
			return e, nil
		}
	})
	session := c.newSession(w.Dir)
	params := msg{"sessionId": session, "prompt": text("Write the page."), "idempotencyKey": "k"}
	if _, s, data := c.refused("session/prompt", params); data["code"] != "rex_unavailable" || !strings.Contains(s, "(install Rex)") {
		t.Errorf("with no Rex: %s %v", s, data)
	}
	c.quiet("told back", func(m msg) bool { return update(m) != nil })
	broken = false
	c.call("session/prompt", params)
	c.state("running")
	eventually(t, "the Epic opened", func() bool { rec, _ := w.Env().Store.ACPSession(session); return rec.Epic != "" })
	w.Epic(1).Leave()
	if _, s, data := c.refused("session/prompt", msg{"sessionId": session, "prompt": text("more")}); data["reason"] != "no_live_lead" || !strings.Contains(s, "corex epic revive") {
		t.Errorf("with no lead: %s %v", s, data)
	}
}

// Every session method of a caller the gate refuses is answered with the
// refusal; initialize is not, and the refusal is recorded once.
func TestACPRefusedCaller(t *testing.T) {
	w := app.NewACPWorld(t)
	recorded := 0
	c := connect(t, w, true, func(cfg *acp.Config) {
		cfg.Refused = fault.New(fault.GuardDenied, "an Epic's agent").With("reason", "operator_only")
		cfg.OnRefused = func() { recorded++ }
	})
	id := "0b5e2a52-3c1a-4c5e-9d6e-0a1b2c3d4e5f"
	for method, params := range map[string]msg{
		"session/new": {"cwd": w.Dir}, "session/list": {}, "session/prompt": {"sessionId": id, "prompt": text("x")},
		"session/resume": {"sessionId": id, "cwd": w.Dir}, "session/close": {"sessionId": id},
	} {
		if _, _, data := c.refused(method, params); data["code"] != "guard_denied" || data["reason"] != "operator_only" {
			t.Errorf("%s: %v", method, data)
		}
	}
	if recorded != 1 {
		t.Errorf("the refusal was recorded %d times", recorded)
	}
}

// An Epic this command did not open is no session of it, by its own id or
// through a record that names it, whatever the caller may do elsewhere.
func TestACPForeignEpic(t *testing.T) {
	for _, skip := range []bool{false, true} {
		t.Run(fmt.Sprintf("skip permissions %v", skip), func(t *testing.T) {
			w := app.NewACPWorld(t)
			foreign := w.ForeignEpic()
			c := connect(t, w, true, func(cfg *acp.Config) { cfg.SkipPermissions = skip })
			if code, _, _ := c.refused("session/resume", msg{"sessionId": foreign.Session, "cwd": w.Dir}); code != -32002 {
				t.Errorf("resume by its Rex session: %d", code)
			}
			if code, _, _ := c.refused("session/prompt", msg{"sessionId": foreign.Session, "prompt": text("x")}); code != -32002 {
				t.Errorf("prompt by its Rex session: %d", code)
			}
			if n := len(c.call("session/list", msg{})["sessions"].([]any)); n != 0 {
				t.Errorf("session/list shows %d sessions", n)
			}
			session := c.newSession(w.Dir)
			if _, err := w.Env().Store.UpdateACPSession(context.Background(), session, func(rec *store.ACPSession) error { rec.Epic = foreign.Session; return nil }); err != nil {
				t.Fatal(err)
			}
			for method, params := range map[string]msg{
				"session/prompt": {"sessionId": session, "prompt": text("x")}, "session/resume": {"sessionId": session, "cwd": w.Dir}, "session/close": {"sessionId": session},
			} {
				if _, _, data := c.refused(method, params); data["reason"] != "not_opened_by_client" {
					t.Errorf("%s on a record that names it: %v", method, data)
				}
			}
			c.notify("session/cancel", msg{"sessionId": session})
			c.quiet("told", func(m msg) bool { return update(m) != nil })
			if foreign.Killed() || !foreign.Working() || foreign.Unread() != 0 {
				t.Error("the foreign Epic was touched")
			}
		})
	}
}
