package e2e

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/store"
)

const (
	goalHears   = 15 * time.Second // the watcher's tick and a doorbell
	watcherTick = 6 * time.Second
)

// goalTab starts an Epic's lead and a reviewer beside it.
func goalTab(w *world) (tb *tab, reviewer string) {
	w.t.Helper()
	tb = w.leadTab("lead")
	w.ready("lead")
	reviewer = tb.split("rev", "reviewer")
	w.ready("rev")
	return tb, reviewer
}

// leadTab opens a tab in a new session recorded as an Epic's, as epic open
// records it (lead_role implementer), with an implementer called name in
// it: that agent leads the session.
func (w *world) leadTab(name string) *tab {
	w.t.Helper()
	var doc struct {
		Session string `json:"session_id"`
	}
	if err := json.Unmarshal([]byte(w.rex("new", "e2e-"+name, "-c", w.dir, "--json")), &doc); err != nil {
		w.t.Fatal(err)
	}
	st := store.Store{P: store.Paths{Home: w.home}}
	if err := st.PutSessionPolicy(store.SessionPolicy{Kind: store.PolicyEpic, SessionID: doc.Session, Server: w.server, LeadRole: "implementer", CreatedAt: time.Now().UTC()}); err != nil {
		w.t.Fatal(err)
	}
	w.lastBlock = firstBlock(w, []byte(w.rex(w.start("run", name, "implementer", "-s", doc.Session)...)))
	return &tab{w: w, session: doc.Session, first: w.lastBlock}
}

// handleOf is the handle the scripted agent called name holds: its session
// id is its name. Handles are numbered by adoption order, so tests ask.
func (w *world) handleOf(name string) string {
	w.t.Helper()
	entries, _ := os.ReadDir(filepath.Join(w.home, "identities"))
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(w.home, "identities", e.Name()))
		if err != nil {
			continue
		}
		var id struct {
			Handle   string   `json:"handle"`
			Sessions []string `json:"sessions"`
		}
		if json.Unmarshal(b, &id) == nil && slices.Contains(id.Sessions, name) {
			return id.Handle
		}
	}
	w.t.Fatalf("no record for agent %s\n%s", name, w.dump())
	return ""
}

func (w *world) unread(handle string) int {
	entries, _ := os.ReadDir(filepath.Join(w.root(), "agents", handle, "inbox", "new"))
	return len(entries)
}

func (w *world) doorbell(name string) bool { return strings.Contains(w.got(name), "AMQ: ") }

func (w *world) drain(handle string) string {
	w.t.Helper()
	cmd := w.amq("drain", "--root", w.root(), "--me", handle, "--include-body")
	cmd.Env = w.env
	out, err := cmd.CombinedOutput()
	if err != nil {
		w.t.Fatalf("drain: %v\n%s", err, out)
	}
	return string(out)
}

func TestAnIdleOrchestratorIsWokenWhenAPeerExits(t *testing.T) {
	w := newWorld(t)
	_, reviewer := goalTab(w)
	w.typeInto(reviewer, "quit")
	w.until("the orchestrator to be woken", goalHears, func() bool { return w.doorbell("lead") })
	mail := w.drain(w.handleOf("lead"))
	for _, want := range []string{w.handleOf("rev") + " (claude, reviewer)", "left your Rex session", "session rev"} {
		if !strings.Contains(mail, want) {
			t.Errorf("mail lacks %q:\n%s", want, mail)
		}
	}
}

func TestAnIdleOrchestratorIsWokenWhenAPeerCrashes(t *testing.T) {
	w := newWorld(t)
	_, reviewer := goalTab(w)
	w.typeInto(reviewer, "crash")
	w.until("the orchestrator to be woken", goalHears, func() bool { return w.doorbell("lead") })
}

func TestAnIdleOrchestratorIsWokenWhenAPeersPaneCloses(t *testing.T) {
	w := newWorld(t)
	_, reviewer := goalTab(w)
	w.rex("block", "close", reviewer)
	w.until("the orchestrator to be woken", goalHears, func() bool { return w.doorbell("lead") })
}

func TestAPeerReportsWhenTheOrchestratorIsGone(t *testing.T) {
	w := newWorld(t)
	tb, _ := goalTab(w)
	w.typeInto(tb.first, "crash")
	w.until("the surviving peer to be told", goalHears, func() bool { return w.doorbell("rev") })
	mail := w.drain(w.handleOf("rev"))
	if !strings.Contains(mail, w.handleOf("lead")) || !strings.Contains(mail, "do not take over") {
		t.Fatalf("mail:\n%s", mail)
	}
}

func TestOnlyTheOrchestratorIsWokenWhenAPeerExits(t *testing.T) {
	w := newWorld(t)
	tb, reviewer := goalTab(w)
	tb.split("qa", "qa")
	w.ready("qa")
	w.typeInto(reviewer, "quit")
	w.until("the orchestrator to be woken", goalHears, func() bool { return w.doorbell("lead") })
	time.Sleep(time.Second)
	if n := w.unread(w.handleOf("qa")); n != 0 || w.doorbell("qa") {
		t.Fatalf("another peer was mailed: %d unread, typed %q", n, w.got("qa"))
	}
}

func TestAnOrchestratorInAnotherSessionHearsNothing(t *testing.T) {
	w := newWorld(t)
	_, reviewer := goalTab(w)
	w.leadTab("other") // another Epic's session
	w.ready("other")
	w.typeInto(reviewer, "quit")
	w.until("the session's own orchestrator to be woken", goalHears, func() bool { return w.doorbell("lead") })
	time.Sleep(time.Second)
	if n := w.unread(w.handleOf("other")); n != 0 {
		t.Fatalf("an orchestrator in another session got %d messages", n)
	}
}

func TestADepartedOrchestratorIsNotMailed(t *testing.T) {
	w := newWorld(t)
	tb, reviewer := goalTab(w)
	w.typeInto(tb.first, "quit")
	w.until("the peer to be told", goalHears, func() bool { return w.doorbell("rev") })
	w.typeInto(reviewer, "quit")
	w.until("the peer to depart", 5*time.Second, func() bool { return strings.Contains(w.got("rev"), "quit") })
	time.Sleep(time.Second)
	if n := w.unread(w.handleOf("lead")); n != 0 {
		t.Fatalf("a departed orchestrator got %d messages", n)
	}
}

func TestWithoutAnOrchestratorNobodyIsWoken(t *testing.T) {
	w := newWorld(t)
	tb := w.newTab("alice", "implementer")
	w.ready("alice")
	reviewer := tb.split("bob", "reviewer")
	w.ready("bob")
	w.typeInto(reviewer, "quit")
	time.Sleep(3 * time.Second)
	if w.doorbell("alice") {
		t.Fatalf("a tab without an orchestrator rang a doorbell: %s", w.got("alice"))
	}
}

func TestTheOrchestratorWatcherEndsWithItsOrchestrator(t *testing.T) {
	w := newWorld(t)
	tb, _ := goalTab(w)
	w.until("a watcher to run", 5*time.Second, w.watcherRuns)
	w.typeInto(tb.first, "quit")
	w.until("the watcher to end", goalHears, func() bool { return !w.watcherRuns() })
}

func TestOnlyAnOrchestratorGetsAWatcher(t *testing.T) {
	w := newWorld(t)
	w.newTab("alice", "implementer")
	w.ready("alice")
	time.Sleep(500 * time.Millisecond)
	if w.watcherRuns() {
		t.Fatal("an agent without the orchestrator role started a watcher")
	}
}

func TestAnOrchestratorDoesNotHearOfItsOwnTabsAfterItLeaves(t *testing.T) {
	w := newWorld(t)
	tb, reviewer := goalTab(w)
	w.typeInto(tb.first, "quit")
	w.until("the peer to be told", goalHears, func() bool { return w.doorbell("rev") })
	w.typeInto(reviewer, "quit")
	time.Sleep(2 * time.Second)
	if w.doorbell("lead") {
		t.Fatal("a departed orchestrator got a doorbell")
	}
}

// recordedWindow is the window handle's lease names.
func (w *world) recordedWindow(handle string) string {
	w.t.Helper()
	b, err := os.ReadFile(filepath.Join(w.home, "leases", handle+".json"))
	if err != nil {
		w.t.Fatal(err)
	}
	var rec struct {
		Window string `json:"window_id"`
	}
	if err := json.Unmarshal(b, &rec); err != nil {
		w.t.Fatal(err)
	}
	return rec.Window
}

func TestAnOrchestratorHearsAPeerMovedIntoItsTab(t *testing.T) {
	w := newWorld(t)
	tb := w.leadTab("lead")
	w.ready("lead")
	peer := tb.otherTab("rev", "reviewer")
	w.ready("rev")
	tb.move(peer, tb.first)
	w.until("the watcher to see the move", goalHears, func() bool {
		return w.recordedWindow(w.handleOf("rev")) == w.recordedWindow(w.handleOf("lead"))
	})
	w.typeInto(peer, "crash")
	w.until("the orchestrator to be woken", goalHears, func() bool { return w.doorbell("lead") })
}

// A peer moved to another tab of the session is still on the orchestrator's
// task: its departure is the orchestrator's news.
func TestAnOrchestratorHearsAPeerMovedToAnotherTabOfItsSession(t *testing.T) {
	w := newWorld(t)
	tb, reviewer := goalTab(w)
	away := tb.otherTab("away", "implementer")
	w.ready("away")
	tb.move(reviewer, away)
	w.until("the watcher to see the move", goalHears, func() bool {
		return w.recordedWindow(w.handleOf("rev")) == w.recordedWindow(w.handleOf("away"))
	})
	w.typeInto(reviewer, "quit")
	w.until("the orchestrator to be woken", goalHears, func() bool { return w.doorbell("lead") })
}

// Without a watcher, an explicit collection brings the records up to date.
func TestCollectFollowsAPeerMovedIntoItsTab(t *testing.T) {
	w := newWorld(t)
	tb := w.newTab("lead", "implementer")
	w.ready("lead")
	peer := tb.otherTab("rev", "reviewer")
	w.ready("rev")
	tb.move(peer, tb.first)
	if out, code := w.adapterIn(tb.first, "agent", "collect"); code != 0 {
		t.Fatalf("agent collect: %d\n%s", code, out)
	}
	if out, code := w.adapterIn(tb.first, "agent", "list"); code != 0 || !strings.Contains(out, w.handleOf("rev")) {
		t.Fatalf("agent list: %d\n%s", code, out)
	}
	if got, want := w.recordedWindow(w.handleOf("rev")), w.recordedWindow(w.handleOf("lead")); got != want {
		t.Fatalf("the record stayed in %s, the agent is in %s", got, want)
	}
}
