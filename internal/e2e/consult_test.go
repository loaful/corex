package e2e

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// consultResult is consult open's data.
type consultResult struct {
	Session string `json:"session_id"`
	Window  string `json:"window"`
	Block   string `json:"block"`
	Handle  string `json:"handle"`
	Owner   string `json:"owner_handle"`
	Status  string `json:"status"`
}

// consultStub makes the world's claude a scripted agent named by the
// consult its brief names (e2e-consult-1 or -2), for this test only.
func (w *world) consultStub() {
	w.t.Helper()
	script := filepath.Join(w.dir, "agent.sh")
	w.write(filepath.Join(w.dir, "bin", "claude"), "#!/bin/sh\ncase \"$*\" in *e2e-consult-1*) n=consult1 ;; *e2e-consult-2*) n=consult2 ;; *) n=orchestrator ;; esac\n"+
		"exec /bin/sh '"+script+"' \"$n\" claude\n")
}

// draftAgent starts, in a new tab of tb's session, a scripted agent called
// name whose input box shows the text of <name>.draft while that file
// exists (the harness's agent always draws an empty box).
func (w *world) draftAgent(tb *tab, name, role string) string {
	w.t.Helper()
	b, err := os.ReadFile(filepath.Join(w.dir, "agent.sh"))
	if err != nil {
		w.t.Fatal(err)
	}
	empty := `printf '%s \r\n' "$glyph"`
	if !strings.Contains(string(b), empty) {
		w.t.Fatalf("the scripted agent's box line changed:\n%s", b)
	}
	script := filepath.Join(w.dir, "draft-agent.sh")
	w.write(script, strings.Replace(string(b), empty, `printf '%s %s\r\n' "$glyph" "$(cat "$DIR/$name.draft" 2>/dev/null)"`, 1))
	out := w.rex("run", "-s", tb.session, "--shell=none", "--focus=false", "--label", role, "-c", w.dir, "--json", "--", "/bin/sh", script, name)
	return firstBlock(w, []byte(out))
}

// tabsOf is the tab ids of session.
func (w *world) tabsOf(session string) []string {
	w.t.Helper()
	var doc struct {
		Windows []struct {
			ID string `json:"window_id"`
		} `json:"windows"`
	}
	if err := json.Unmarshal([]byte(w.rex("session", "inspect", session, "--json")), &doc); err != nil {
		w.t.Fatal(err)
	}
	var out []string
	for _, win := range doc.Windows {
		out = append(out, win.ID)
	}
	return out
}

// In a private Rex server: a Hub session holds two personal agents in tabs
// of their own; consult open, typed into one of them, opens two consults as
// tabs of that same session. Each takes typed input, mails its summary to
// its opener and answers the other personal agent's question, and a draft in
// a personal agent's input box survives the doorbell. One consult ends by
// consult close, the other by its harness exiting; both tabs are gone, the
// Hub session and its personal tabs stay, and no Rex session was created.
func TestConsultInRex(t *testing.T) {
	w := newWorld(t)
	w.consultStub()
	hub := w.project("hub")
	w.env = append(w.env, "ME_HUB="+hub)
	w.write(filepath.Join(w.dir, ".profile"), "PATH='"+filepath.Join(w.dir, "bin")+"':$PATH; export PATH; export ME_HUB='"+hub+"'\n")
	tb := w.newTab("me", "personal")
	w.ready("me")
	other := w.draftAgent(tb, "me2", "personal")
	w.ready("me2")
	me, me2 := w.handleOf("me"), w.handleOf("me2")
	sessions := w.sessionCount()
	tabs := len(w.tabsOf(tb.session))

	// The personal agent opens them from its own tool shell: a command that
	// only names its pane is no Operator.
	if out, code := w.adapterRunEnv([]string{"ME_LANE=", "REX_BLOCK=" + tb.first}, "consult", "list"); code != 6 || !strings.Contains(out, `"code":"guard_denied"`) {
		t.Fatalf("consult list outside the pane it names: exit %d\n%s", code, out)
	}
	open := func(n string) consultResult {
		t.Helper()
		out, code := w.adapterIn(tb.first, "consult", "open", "c"+n, "--cwd", hub, "--harness", "claude", "--asked", "e2e-consult-"+n, "--op-id", "e2e-consult-"+n, "--timeout", "40s")
		var res consultResult
		if code != 0 || envelopeData(out, &res) != nil || res.Status != "adopted" || res.Session != tb.session {
			t.Fatalf("consult open %s: exit %d\n%s\n%s", n, code, out, w.dump())
		}
		return res
	}
	c1, c2 := open("1"), open("2")
	w.ready("consult1")
	w.ready("consult2")
	if c1.Block == c2.Block || c1.Window == c2.Window {
		t.Fatalf("one tab for two consults: %+v %+v", c1, c2)
	}
	if got := w.sessionCount(); got != sessions {
		t.Fatalf("consult open created a Rex session: %d -> %d\n%s", sessions, got, w.dump())
	}
	if got := len(w.tabsOf(tb.session)); got != tabs+2 {
		t.Fatalf("tabs %d, want %d", got, tabs+2)
	}
	who, code := w.adapterIn(tb.first, "agent", "list")
	if code != 0 || !strings.Contains(who, `"role":"consultant"`) {
		t.Errorf("agent list in the Hub: %d\n%s", code, who)
	}

	// Typed input reaches the consultant.
	w.typeInto(c1.Block, "what does the login flow do")
	w.until("the consultant to get the user's line", 15*time.Second, func() bool { return strings.Contains(w.got("consult1"), "login flow") })

	// Its summary to its opener, and the other personal agent's question.
	w.typeInto(c1.Block, "mail send --to "+me+" --kind status --notify wake --subject summary --body decided")
	w.until("the summary to be sent", 20*time.Second, func() bool { return strings.Contains(w.joined("consult1"), "exit=0") })
	w.until("the opener's doorbell", 20*time.Second, func() bool { return strings.Contains(w.got("me"), "AMQ: 1 unread from ") })
	w.typeInto(other, "mail send --to "+c1.Handle+" --kind question --subject why --body why")
	w.until("the question to be sent", 20*time.Second, func() bool { return strings.Contains(w.joined("me2"), "exit=0") })
	w.until("the consultant's doorbell", 20*time.Second, func() bool { return strings.Contains(w.got("consult1"), "AMQ: 1 unread from ") })
	inbox := filepath.Join(w.root(), "agents", c1.Handle, "inbox", "new")
	var qid string
	w.until("the question in the consultant's inbox", 15*time.Second, func() bool {
		ids, _ := os.ReadDir(inbox)
		if len(ids) == 0 {
			return false
		}
		qid = strings.TrimSuffix(ids[0].Name(), ".md")
		return true
	})
	// me2 holds a draft in its input box when the reply arrives: the
	// doorbell waits, and the draft is never typed over or erased.
	w.write(filepath.Join(w.dir, "me2.draft"), "half typed")
	w.typeInto(other, "redraw")
	w.until("me2's draft on screen", 10*time.Second, func() bool {
		s, _ := w.rexErr("capture", "-b", other, "--trim", "--unwrap")
		return strings.Contains(s, "half typed")
	})
	rang := strings.Count(w.got("me2"), "AMQ: ")
	w.typeInto(c1.Block, "mail reply --id "+qid+" --body because")
	w.until("the reply to be sent", 20*time.Second, func() bool { return strings.Count(w.joined("consult1"), "exit=0") >= 2 })
	w.until("the reply to reach "+me2, 20*time.Second, func() bool {
		ids, _ := os.ReadDir(filepath.Join(w.root(), "agents", me2, "inbox", "new"))
		return len(ids) > 0
	})
	time.Sleep(4 * time.Second)
	if n := strings.Count(w.got("me2"), "AMQ: "); n != rang {
		t.Fatalf("a doorbell was typed over me2's draft:\n%s", w.got("me2"))
	}
	if s, _ := w.rexErr("capture", "-b", other, "--trim", "--unwrap"); !strings.Contains(s, "half typed") {
		t.Fatalf("the draft did not survive the doorbell:\n%s", s)
	}
	// The user clears the draft: the reply's doorbell comes.
	if err := os.Remove(filepath.Join(w.dir, "me2.draft")); err != nil {
		t.Fatal(err)
	}
	w.typeInto(other, "redraw")
	w.until("me2's doorbell once the draft is gone", 30*time.Second, func() bool { return strings.Count(w.got("me2"), "AMQ: ") > rang })

	// One by consult close, the other by its harness exiting.
	// The user splits a pane beside the consult: consult close refuses its
	// changed tab, and once the user closes the split, it closes the consult
	// alone.
	split := firstBlock(w, []byte(w.rex("split", "-b", c1.Block, "--split=right", "--shell=none", "--focus=false", "-c", w.dir, "--json", "--", "/bin/cat")))
	if out, code := w.adapterIn(tb.first, "consult", "close", c1.Block, "--force"); code != 5 || !strings.Contains(out, `"binding_changed"`) {
		t.Fatalf("consult close beside a split: exit %d\n%s", code, out)
	}
	w.rex("block", "close", split)
	if out, code := w.adapterIn(tb.first, "consult", "close", c1.Block, "--force"); code != 0 || !strings.Contains(out, `"action":"closed"`) {
		t.Fatalf("consult close: exit %d\n%s\n%s", code, out, w.dump())
	}
	w.typeInto(c2.Block, "quit")
	w.until("both consult tabs to go", 20*time.Second, func() bool { return len(w.tabsOf(tb.session)) == tabs })
	if got := w.sessionCount(); got != sessions {
		t.Fatalf("sessions %d -> %d", sessions, got)
	}
	for _, b := range []string{tb.first, other} {
		if _, err := w.rexErr("block", "inspect", b, "--json"); err != nil {
			t.Fatalf("a personal tab went: %v", err)
		}
	}
	list, code := w.adapterIn(tb.first, "consult", "list", "--include-closed", "--fields", "block,status")
	if code != 0 || !strings.Contains(list, `"status":"closed"`) || !strings.Contains(list, `"status":"exited"`) {
		t.Errorf("consult list:\n%s", list)
	}
}
