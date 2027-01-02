package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// stillEpic is an Epic that the tab me opened from the default Hub.
type stillEpic struct {
	Session string                         `json:"session_id"`
	Lead    struct{ Block, Handle string } `json:"lead"`
}

// owedAReview opens an Epic from the personal agent in the pane me, whose lead
// summons a reviewer with a todo that nobody answers. box is the messages of an
// agent, read or not, that hold what.
func owedAReview(t *testing.T, w *world) (me string, opened stillEpic, box func(name, what string) []string) {
	t.Helper()
	hub, err := filepath.EvalSymlinks(w.dir)
	if err != nil {
		t.Fatal(err)
	}
	hub = filepath.Join(hub, "me") // the default Hub, ~/me
	if err := os.Mkdir(hub, 0o700); err != nil {
		t.Fatal(err)
	}
	app := w.project("app")
	w.cwd = hub
	me = w.newTab("me", "personal").first
	w.ready("me")

	box = func(name, what string) (found []string) {
		for _, b := range []string{"new", "cur"} {
			files, _ := filepath.Glob(filepath.Join(w.root(), "agents", w.handleOf(name), "inbox", b, "*"))
			for _, f := range files {
				if text, _ := os.ReadFile(f); strings.Contains(string(text), what) {
					found = append(found, string(text))
				}
			}
		}
		return found
	}

	out, code := w.adapterIn(me, "epic", "open", "e2e-still", "--cwd", app, "--asked", "fix the login", "--timeout", "40")
	if code != 0 || envelopeData(out[strings.Index(out, "{"):], &opened) != nil {
		t.Fatalf("epic open: exit %d\n%s\n%s", code, out, w.dump())
	}
	w.typeInto(opened.Lead.Block, "agent summon reviewer --harness claude --asked review-it --kind todo --subject Review-S1 --body e2e-worker")
	w.until("the summon to finish", 60*time.Second, func() bool { return strings.Contains(w.joined("lead"), "exit=") })
	if got := w.joined("lead"); !strings.Contains(got, "exit=0") {
		t.Fatalf("summon:\n%s\n%s", got, w.dump())
	}
	return me, opened, box
}

// In a private Rex server with real amq: the lead of an Epic summons a
// reviewer with a todo, and the reviewer's turn ends in an error with nothing
// answered. The session watcher tells the personal agent that opened the Epic
// once, with who owes whom and that error, and neither agent of the Epic is
// written to. A word to the lead is a move, after which it is told once more.
func TestTheOwnerHearsOnceOfAnEpicWhoseReviewerStopped(t *testing.T) {
	const after = 8 * time.Second
	w := newWorldWith(t, world{standsStillAfter: after.String()})
	me, opened, box := owedAReview(t, w)
	told := func() []string { return box("me", "stands still") }

	// The reviewer's own record: its last turn ended in an API error.
	stopped := time.Now().UTC()
	record := filepath.Join(w.dir, ".claude", "projects", "app", "worker.jsonl")
	if err := os.MkdirAll(filepath.Dir(record), 0o700); err != nil {
		t.Fatal(err)
	}
	w.write(record, fmt.Sprintf(`{"type":"assistant","uuid":"u1","timestamp":%q,"isApiErrorMessage":true,"message":{"role":"assistant","content":[{"type":"text","text":"API Error: the response was cut off"}]}}`+"\n", stopped.Format(time.RFC3339Nano)))
	inside := func() int { return len(box("lead", "")) + len(box("worker", "")) }
	before := inside()

	w.until("the owner to hear that the Epic stands still", after+30*time.Second, func() bool { return len(told()) > 0 })
	if d := time.Since(stopped); d < after {
		t.Errorf("told %s after the reviewer stopped, before %s", d, after)
	}
	got := told()[0]
	t.Logf("the owner hears:\n%s", got)
	for _, want := range []string{
		w.handleOf("worker") + " (reviewer) has owed " + opened.Lead.Handle + " (implementer) an answer since ",
		"Review-S1",
		"Its last turn ended in an error at " + stopped.Format(time.RFC3339),
		"API Error: the response was cut off",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("it does not say %q", want)
		}
	}
	time.Sleep(after + 6*time.Second) // more than a look past the next time it could be told
	if n := len(told()); n != 1 {
		t.Fatalf("told %d times with nothing moved, want once", n)
	}
	if n := inside(); n != before {
		t.Errorf("the Epic's agents hold %d messages, held %d: one was written to", n, before)
	}

	if out, code := w.adapterIn(me, "hub", "send", opened.Session, "--body", "look at the reviewer"); code != 0 {
		t.Fatalf("hub send: exit %d\n%s", code, out)
	}
	w.until("the owner to hear of the next standstill", after+30*time.Second, func() bool { return len(told()) > 1 })
	if n := len(told()); n != 2 {
		t.Errorf("told %d times after a move and a second standstill, want 2", n)
	}
}

// A reviewer whose stop hook reports an error is told to the owner once the mail
// about it has started a turn of the lead and that turn has ended, with the thirty
// minutes that corex ships with.
func TestTheOwnerHearsAtOnceOfAReviewerWhoseTurnFailed(t *testing.T) {
	w := newWorldWith(t, world{})
	_, opened, box := owedAReview(t, w)
	told := func() []string { return box("me", "stands still") }
	hook := func(name, event, fields string) {
		t.Helper()
		line := fmt.Sprintf(`printf '{"session_id":"%s"%s}' | "$ADAPTER" hook %s --agent claude`, name, fields, event)
		if out, code := w.execIn(w.record(name)["block_id"].(string), line); code != 0 {
			t.Fatalf("%s: exit %d %s", line, code, out)
		}
	}
	reads := func(name, what string) {
		t.Helper()
		if out, code := w.adapterIn(w.record(name)["block_id"].(string), "mail", "drain"); code != 0 || !strings.Contains(out, what) {
			t.Fatalf("%s reads its mail: exit %d %s", name, code, out)
		}
	}
	fails := func() {
		t.Helper()
		hook("worker", "user-prompt-submit", `,"prompt":"hello"`)
		hook("worker", "stop-failure", `,"error":"server_error"`)
	}
	hook("lead", "user-prompt-submit", `,"prompt":"hello"`)
	hook("lead", "stop", "")
	reads("worker", "Review-S1")
	fails()
	w.until("the lead's mail about the error", 20*time.Second, func() bool { return len(box("lead", "turn_error")) > 0 })
	time.Sleep(12 * time.Second) // two looks of the watcher
	if got := told(); len(got) != 0 {
		t.Fatalf("told before the lead's doorbell started a turn: %q", got)
	}
	hook("lead", "user-prompt-submit", `,"prompt":"the doorbell"`)
	reads("lead", "turn_error")
	hook("lead", "stop", "")
	stopped := time.Now()
	w.until("the owner to hear that the Epic stands still", 60*time.Second, func() bool { return len(told()) > 0 })
	t.Logf("the owner heard it %s after the lead's turn ended:\n%s", time.Since(stopped).Round(time.Second), told()[0])
	for _, want := range []string{w.handleOf("worker") + " (reviewer) has owed " + opened.Lead.Handle + " (implementer) an answer since ", "Its last turn ended in an error at "} {
		if !strings.Contains(told()[0], want) {
			t.Errorf("it does not say %q", want)
		}
	}
	fails()
	time.Sleep(15 * time.Second) // three looks of the watcher
	if n := len(told()); n != 1 {
		t.Errorf("told %d times after it stopped for the same, want once", n)
	}
}
