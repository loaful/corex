package e2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/app"
)

// A Rex server restart, in a private server: the agents' processes die with
// it and their tabs come back as login shells (session and block ids kept, a
// new server instance). Starting a conversation again in its pane, as a user
// or rex-durable's reopen would, takes its handle back.

// leaseOf is the lease file of handle h, or nil while it runs nowhere.
func (w *world) leaseOf(h string) map[string]any {
	w.t.Helper()
	b, err := os.ReadFile(filepath.Join(w.home, "leases", h+".json"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		w.t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		w.t.Fatal(err)
	}
	return m
}

// fenceOf is the gateway fence of handle h: its session and generation.
func (w *world) fenceOf(h string) (session string, generation int) {
	w.t.Helper()
	b, err := os.ReadFile(filepath.Join(w.home, "identities", h+".json"))
	if err != nil {
		w.t.Fatal(err)
	}
	var id struct {
		Fence struct {
			SessionID  string `json:"session_id"`
			Generation int    `json:"generation"`
		} `json:"fence"`
	}
	if err := json.Unmarshal(b, &id); err != nil {
		w.t.Fatal(err)
	}
	return id.Fence.SessionID, id.Fence.Generation
}

func (w *world) instanceID() string {
	w.t.Helper()
	var who struct {
		InstanceID string `json:"instance_id"`
	}
	if err := json.Unmarshal([]byte(w.rex("whoami", "--json")), &who); err != nil {
		w.t.Fatal(err)
	}
	return who.InstanceID
}

func (w *world) blocksOf(session string) []string {
	w.t.Helper()
	var doc struct {
		Blocks []struct {
			ID string `json:"block_id"`
		} `json:"blocks"`
	}
	if err := json.Unmarshal([]byte(w.rex("block", "ls", "-s", session, "--json")), &doc); err != nil {
		w.t.Fatal(err)
	}
	var out []string
	for _, b := range doc.Blocks {
		out = append(out, b.ID)
	}
	return out
}

// hookOutput is what the scripted agent called name got from its hooks.
func (w *world) hookOutput(name string) string {
	b, _ := os.ReadFile(filepath.Join(w.dir, name+".hook"))
	return string(b)
}

// relaunch starts the scripted agent called name again in block, whose
// agent died with the server: the block runs a login shell now, and the
// agent's command is typed into it, as rex-durable's reopen does.
func (w *world) relaunch(block, name string) {
	w.t.Helper()
	_ = os.Remove(filepath.Join(w.dir, name+".ready"))
	w.until("a shell in the restored "+block, 15*time.Second, func() bool {
		out, err := w.rexErr("block", "call", "-b", block, "process")
		return err == nil && strings.Contains(out, `"foreground":{"pid"`)
	})
	w.typeInto(block, "exec /bin/sh '"+filepath.Join(w.dir, "agent.sh")+"' "+name+" claude")
	w.lastBlock = block
	w.ready(name)
}

func (w *world) doorbells(name string) int { return strings.Count(w.got(name), "AMQ: ") }

// departureSettled reports whether handle h runs nowhere and its last
// departure owes no more notices: whoever it told, it has told.
func (w *world) departureSettled(h string) bool {
	w.t.Helper()
	if w.leaseOf(h) != nil {
		return false
	}
	b, err := os.ReadFile(filepath.Join(w.home, "identities", h+".json"))
	if err != nil {
		w.t.Fatal(err)
	}
	var id struct {
		Last *struct {
			Unfinished bool `json:"unfinished"`
		} `json:"last_placement"`
	}
	if err := json.Unmarshal(b, &id); err != nil {
		w.t.Fatal(err)
	}
	return id.Last != nil && !id.Last.Unfinished
}

// unreadMail is handle h's unread mail: each message's subject and body.
func (w *world) unreadMail(h string) []struct{ subject, body string } {
	w.t.Helper()
	dir := filepath.Join(w.root(), "agents", h, "inbox", "new")
	entries, err := os.ReadDir(dir)
	if err != nil {
		w.t.Fatal(err)
	}
	var out []struct{ subject, body string }
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			w.t.Fatal(err)
		}
		head, body, ok := bytes.Cut(bytes.TrimPrefix(b, []byte("---json\n")), []byte("\n---\n"))
		var hdr struct {
			Subject string `json:"subject"`
		}
		if !ok || json.Unmarshal(head, &hdr) != nil {
			w.t.Fatalf("message %s: %q", e.Name(), b)
		}
		out = append(out, struct{ subject, body string }{hdr.Subject, strings.TrimSpace(string(body))})
	}
	return out
}

// toldUnread matches the count a hook notice or doorbell announces.
var toldUnread = regexp.MustCompile(`AMQ: (\d+) unread from `)

func asInt(v any) int {
	f, _ := v.(float64)
	return int(f)
}

// A normal restart keeps the Rex session and its blocks: the lead of an
// Epic, started again in its pane, is the same handle in the same session
// and block under the next lease epoch, with its unread mail kept and told,
// the Epic's lifecycle untouched, and doorbells reaching it again through the
// handle's waker. The mail comes from a peer in the Epic's session: the
// gateway fences the personal agent off from the lead.
//
// The restart kills the peer too, and the session watcher parks it on its
// next look, every few seconds. Parked while the lead is live again, the
// peer's departure is mailed to the lead (core.LeadPeerLeft); parked before,
// together with the lead's own dead holder, it is mailed to nobody. Which
// look comes first is the watcher's timing, so the test waits for the peer's
// departure to settle and counts the lead's mail with what it told.
func TestRexRestartKeepsTheHandleMailAndEpic(t *testing.T) {
	w := newRestartableWorld(t)
	tb := w.newTab("me", "personal")
	w.ready("me")
	w.typeInto(tb.first, "epic open e2e-restart --cwd "+w.project("app")+" --asked open-it --timeout 40")
	w.until("the epic command to finish", 50*time.Second, func() bool { return strings.Contains(w.joined("me"), "exit=") })
	if out := w.joined("me"); !strings.Contains(out, "exit=0") {
		t.Fatalf("epic:\n%s\n%s", out, w.dump())
	}
	w.ready("lead")
	orch := w.handleOf("lead")
	before := w.leaseOf(orch)
	session, block := before["session_id"].(string), before["block_id"].(string)
	epic := &tab{w: w, session: session, first: block}
	epic.split("peer", "implementer")
	w.ready("peer")
	peer := w.handleOf("peer")
	lifecycles, _ := filepath.Glob(filepath.Join(w.root(), "extensions", "corex", "sessions", "*", "lifecycle.json"))
	if len(lifecycles) != 1 {
		t.Fatalf("lifecycles %v\n%s", lifecycles, w.dump())
	}
	lifecycle, err := os.ReadFile(lifecycles[0])
	if err != nil || !strings.Contains(string(lifecycle), session) || !strings.Contains(string(lifecycle), `"opened"`) {
		t.Fatalf("the Epic's lifecycle: %s %v", lifecycle, err)
	}
	// Mail that waits through the restart: its doorbell rang, and nobody drains.
	w.send(peer, orch, "before the restart")
	w.until("the first doorbell", 20*time.Second, func() bool { return w.doorbells("lead") >= 1 })
	wakerBefore := w.wakerPID(orch)
	instance := w.instanceID()

	w.restartServer(true)
	if got := w.instanceID(); got == instance || got == "" {
		t.Fatalf("the server instance after a restart: %q (was %q)", got, instance)
	}
	if blocks := w.blocksOf(session); !strings.Contains(strings.Join(blocks, " "), block) {
		t.Fatalf("the restart lost %s of %s: %v", block, session, blocks)
	}
	hooked := len(w.hookOutput("lead"))
	w.relaunch(block, "lead")
	w.until("the peer, which died with the server, to be parked and its departure told", 30*time.Second, func() bool {
		return w.departureSettled(peer)
	})

	if h := w.handleOf("lead"); h != orch {
		t.Fatalf("the orchestrator came back as %s, not %s", h, orch)
	}
	after := w.leaseOf(orch)
	if after == nil || after["session_id"] != session || after["block_id"] != block || asInt(after["epoch"]) != asInt(before["epoch"])+1 {
		t.Fatalf("lease before the restart %v, after %v", before, after)
	}
	if fs, gen := w.fenceOf(orch); fs != session || gen != 0 {
		t.Errorf("fence after a restart in the same session: %s gen %d", fs, gen)
	}
	// The kept message, and beside it any notices of the peer's departure:
	// none, one, or more (finishDeparture may tell a departure twice).
	kept, departures := 0, 0
	for _, m := range w.unreadMail(orch) {
		switch {
		case m.body == "before the restart":
			kept++
		case m.subject == peer+" left your Rex session":
			departures++
		default:
			t.Errorf("unexpected unread mail after the restart: %q %q", m.subject, m.body)
		}
	}
	if kept != 1 {
		t.Errorf("unread after the restart: %d kept, %d departures of %s", kept, departures, peer)
	}
	// Its hook told what was unread then: the kept message, and the peer's
	// departure notices that came first.
	told := w.hookOutput("lead")[hooked:]
	if m := toldUnread.FindStringSubmatch(told); m == nil {
		t.Errorf("the relaunched orchestrator was not told of its mail:\n%s", told)
	} else if n, _ := strconv.Atoi(m[1]); n < kept || n > kept+departures {
		t.Errorf("the relaunched orchestrator was told of %d unread, with %d kept and %d departures:\n%s", n, kept, departures, told)
	}
	if now, err := os.ReadFile(lifecycles[0]); err != nil || string(now) != string(lifecycle) {
		t.Errorf("the Epic's lifecycle changed:\n%s\nthen\n%s (%v)", lifecycle, now, err)
	}
	// A waker rings for the handle again. Its pid says which way the lease
	// came back: the relaunch took it over from the dead holder, and the
	// handle's waker, which follows the handle, was kept; or the watcher
	// parked the dead holder first and retired its waker (retire on release),
	// and the relaunch started a new one.
	wakerAfter := w.wakerPID(orch)
	t.Logf("waker of %s: pid %d before the restart, %d after", orch, wakerBefore, wakerAfter)
	if wakerAfter <= 0 {
		t.Fatalf("no waker after the relaunch\n%s", w.dump())
	}
	// The new mail rings with everything unread on top of it: the peer's
	// departure is settled, so nothing else arrives meanwhile.
	w.send(peer, orch, "after the restart")
	want := fmt.Sprintf("AMQ: %d unread from ", kept+departures+1)
	w.until("a doorbell for every unread message after the restart ("+want+")", 20*time.Second, func() bool {
		return strings.Contains(w.got("lead"), want)
	})
}

// A server that starts empty (--restore=false) loses every session: the
// conversation started again in a rebuilt session takes its handle over in a
// new session and block, under the next lease epoch, and its fence moves to
// the new session with the next generation.
func TestRexRebuildTakesTheHandleOverBehindANewFence(t *testing.T) {
	w := newWorld(t)
	w.newTab("solo", "implementer")
	w.ready("solo")
	h := w.handleOf("solo")
	before := w.leaseOf(h)
	fenceBefore, genBefore := w.fenceOf(h)
	if fenceBefore != before["session_id"] {
		t.Fatalf("fence %s, lease %v", fenceBefore, before)
	}

	w.restartServer(false)
	if out := w.rex("ls", "--json"); strings.Contains(out, "session:") {
		t.Fatalf("a server started without restore kept sessions:\n%s", out)
	}
	_ = os.Remove(filepath.Join(w.dir, "solo.ready"))
	rebuilt := w.newTab("solo", "implementer")
	w.ready("solo")

	if got := w.handleOf("solo"); got != h {
		t.Fatalf("the rebuilt conversation is %s, not %s", got, h)
	}
	after := w.leaseOf(h)
	if after == nil || after["session_id"] != rebuilt.session || after["block_id"] != rebuilt.first ||
		after["session_id"] == before["session_id"] || after["block_id"] == before["block_id"] ||
		asInt(after["epoch"]) != asInt(before["epoch"])+1 {
		t.Fatalf("lease before the rebuild %v, after %v (rebuilt in %s %s)", before, after, rebuilt.session, rebuilt.first)
	}
	if fs, gen := w.fenceOf(h); fs != rebuilt.session || gen != genBefore+1 {
		t.Fatalf("fence after the rebuild: %s gen %d, want %s gen %d", fs, gen, rebuilt.session, genBefore+1)
	}
	t.Logf("waker of %s after the rebuild: pid %d", h, w.wakerPID(h))
	w.send("solo", h, "after the rebuild") // a name, not a handle: amq refuses a self-send
	w.until("a doorbell in the rebuilt block", 20*time.Second, func() bool {
		return strings.Contains(w.got("solo"), "AMQ: 1 unread from ")
	})
}

// shellIn waits until block, restored after a restart, shows its login
// shell at a prompt: a foreground process and a screen with text on it.
func (w *world) shellIn(block string) {
	w.t.Helper()
	w.until("a shell prompt in the restored "+block, 20*time.Second, func() bool {
		out, err := w.rexErr("block", "call", "-b", block, "process")
		if err != nil || !strings.Contains(out, `"foreground":{"pid"`) {
			return false
		}
		screen, err := w.rexErr("capture", "-b", block, "--trim")
		return err == nil && strings.TrimSpace(screen) != ""
	})
}

// After a Rex restart, `epic revive` run by the Epic's personal agent
// resumes the Epic's lead and the worker beside the lead, each
// in the block it ran in (the same block id), as the same handle on its
// conversation, under a new lease on the new server instance, delegated. A
// second revive finds them live and touches nothing.
func TestEpicReviveResumesInPlaceAfterRexRestart(t *testing.T) {
	w := newRestartableWorld(t)
	tb := w.newTab("me", "personal")
	w.ready("me")
	w.typeInto(tb.first, "epic open e2e-revive --cwd "+w.project("app")+" --asked open-it --timeout 40")
	w.until("the epic command to finish", 50*time.Second, func() bool { return strings.Contains(w.joined("me"), "exit=") })
	if out := w.joined("me"); !strings.Contains(out, "exit=0") {
		t.Fatalf("epic:\n%s\n%s", out, w.dump())
	}
	w.ready("lead")
	orch := w.handleOf("lead")
	orchBefore := w.leaseOf(orch)
	session := orchBefore["session_id"].(string)
	orchBlock := orchBefore["block_id"].(string)
	// The worker runs in the Epic's repository, which the user trusts, so
	// its resume meets no folder dialog (the revive preflights it).
	peerBlock := firstBlock(w, []byte(w.rex("split", "-b", orchBlock, "--split=right", "--shell=none", "--focus=false", "--label", "implementer",
		"-c", w.project("app"), "--json", "--", "/bin/sh", filepath.Join(w.dir, "agent.sh"), "peer")))
	w.ready("peer")
	peer := w.handleOf("peer")
	peerBefore := w.leaseOf(peer)
	instance := w.instanceID()
	joined := len(w.joined("me"))

	w.restartServer(true)
	newInstance := w.instanceID()
	if newInstance == instance || newInstance == "" {
		t.Fatalf("the server instance after a restart: %q (was %q)", newInstance, instance)
	}
	for _, b := range []string{orchBlock, peerBlock} {
		if !strings.Contains(strings.Join(w.blocksOf(session), " "), b) {
			t.Fatalf("the restart lost %s of %s", b, session)
		}
	}
	// The personal agent comes back first, as the user would start it.
	w.relaunch(tb.first, "me")
	for _, b := range []string{orchBlock, peerBlock} {
		w.shellIn(b)
	}
	for _, name := range []string{"lead", "peer"} {
		_ = os.Remove(filepath.Join(w.dir, name+".ready"))
	}
	w.typeInto(tb.first, "epic revive "+session+" --asked revive-it --timeout 40 --op-id e2e-revive-1")
	w.until("the revive to finish", 60*time.Second, func() bool { return strings.Contains(w.joined("me")[joined:], "exit=") })
	out := w.joined("me")[joined:]
	if !strings.Contains(out, "exit=0") {
		t.Fatalf("revive:\n%s\n%s", out, w.dump())
	}
	var res struct {
		Session  string `json:"session_id"`
		Instance string `json:"server_instance"`
		Agents   []struct {
			Handle, Block, Action, Status, Role string
			AgentSessionID                      string `json:"agent_session_id"`
		} `json:"agents"`
	}
	line, _, _ := strings.Cut(out, "\n")
	if err := envelopeData(line, &res); err != nil {
		t.Fatalf("output %q: %v", out, err)
	}
	if res.Session != session || res.Instance != newInstance || len(res.Agents) != 2 {
		t.Fatalf("result %+v", res)
	}
	want := map[string]struct{ block, name string }{orch: {orchBlock, "lead"}, peer: {peerBlock, "peer"}}
	for _, a := range res.Agents {
		wa, ok := want[a.Handle]
		if !ok || a.Block != wa.block || a.Action != "resumed_in_place" || a.Status != "ready" || a.AgentSessionID != wa.name {
			t.Errorf("revived %+v, want %s in %s", a, wa.name, wa.block)
		}
	}
	for h, before := range map[string]map[string]any{orch: orchBefore, peer: peerBefore} {
		w.ready(want[h].name)
		after := w.leaseOf(h)
		if after == nil || after["block_id"] != before["block_id"] || after["session_id"] != session ||
			after["server_instance"] != newInstance || asInt(after["epoch"]) <= asInt(before["epoch"]) {
			t.Errorf("%s: lease before %v, after %v", h, before, after)
		}
		if got := w.handleOf(want[h].name); got != h {
			t.Errorf("%s came back as %s", want[h].name, got)
		}
		b, err := os.ReadFile(filepath.Join(w.dir, want[h].name+".probe"))
		if err != nil || strings.TrimSpace(string(b)) != app.GuardExecutionFence {
			t.Errorf("%s is not fenced after the revive: %q %v", h, b, err)
		}
	}

	// Run again: every agent is live, so nothing is typed and the op id replays.
	before := len(w.joined("me"))
	w.typeInto(tb.first, "epic revive "+session+" --op-id e2e-revive-1")
	w.until("the second revive", 30*time.Second, func() bool { return strings.Contains(w.joined("me")[before:], "exit=") })
	again := w.joined("me")[before:]
	if !strings.Contains(again, "exit=0") || !strings.Contains(again, `"replayed":true`) || strings.Count(again, `"already_live"`) != 2 {
		t.Fatalf("second revive:\n%s", again)
	}
}
