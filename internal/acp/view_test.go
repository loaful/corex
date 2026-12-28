package acp

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/loaful/corex/internal/app"
	"github.com/loaful/corex/internal/store"
)

// What a session is doing follows from its conversation alone, whatever
// order its Epic's entries and its own messages arrive in.
func TestSettle(t *testing.T) {
	prompt := func(state string, relay, replyTo int64) item {
		return item{prompt: &store.ACPPrompt{State: state, ReplyTo: replyTo, Error: "why"}, relay: relay}
	}
	row := func(seq int64, says app.Says, replyTo int64) item {
		return item{row: &store.HubInboxEntry{Seq: seq, InReplyTo: replyTo, Body: "body"}, says: says}
	}
	sent := func(relay, replyTo int64) item { return prompt(store.ACPPromptSent, relay, replyTo) }
	opening := sent(0, 0)
	question := func(seq int64) item { return row(seq, app.SaysQuestion, 0) }
	handBack := func(seq int64) item { return row(seq, app.SaysHandBack, 0) }
	for _, tc := range []struct {
		name  string
		items []item
		judge judge // forms and closed
		pass  int64 // a question the client declined
		late  int64 // an entry the lead had not read at any hand-back
		want  string
	}{
		{name: "a new session", want: "idle"},
		{name: "a message", items: []item{prompt("", 0, 0)}, want: "running"},
		{name: "a hand-back", items: []item{opening, handBack(1)}, want: "idle end_turn"},
		{name: "rework", items: []item{opening, handBack(1), sent(2, 0)}, want: "running"},
		{name: "rework handed back", items: []item{opening, handBack(1), sent(2, 0), handBack(3)}, want: "idle end_turn"},
		{name: "more work the hand-back answers", items: []item{opening, sent(1, 0), handBack(2)}, want: "idle end_turn"},
		{name: "more work the lead had not read", items: []item{opening, sent(1, 0), handBack(2)}, late: 1, want: "running"},
		{name: "more work not sent yet", items: []item{opening, prompt("", 0, 0), handBack(1)}, want: "running"},
		{name: "a question", items: []item{opening, question(1)}, judge: judge{forms: true}, want: "asking 1"},
		{name: "a question to a client with no forms", items: []item{opening, question(1)}, want: "idle end_turn 1"},
		{name: "a declined question", items: []item{opening, question(1)}, judge: judge{forms: true}, pass: 1, want: "idle end_turn 1"},
		{name: "one of two questions declined", items: []item{opening, question(1), question(2)}, judge: judge{forms: true}, pass: 1, want: "asking 2"},
		{name: "one of two questions answered", items: []item{opening, question(1), question(2), row(3, app.SaysOperator, 1)}, judge: judge{forms: true}, want: "asking 2"},
		{name: "an answered question", items: []item{opening, question(1), row(2, app.SaysOperator, 1)}, judge: judge{forms: true}, want: "running"},
		{name: "a message that does not answer", items: []item{opening, question(1), sent(2, 0)}, judge: judge{forms: true}, want: "asking 1"},
		{name: "a hand-back over an open question", items: []item{opening, question(1), handBack(2)}, judge: judge{forms: true}, want: "idle end_turn"},
		{name: "a stop", items: []item{opening, question(1), row(2, app.SaysStopped, 0)}, judge: judge{forms: true}, want: "idle cancelled"},
		{name: "a stop, then an older message's hand-back", items: []item{opening, sent(1, 0), row(2, app.SaysStopped, 0), sent(3, 0), handBack(4)}, late: 1, want: "idle end_turn"},
		{name: "a dropped message", items: []item{prompt(store.ACPPromptDropped, 0, 0)}, want: "idle cancelled"},
		{name: "a failed message", items: []item{prompt(store.ACPPromptFailed, 0, 0)}, want: "idle error"},
		{name: "a failed message beside running work", items: []item{opening, prompt(store.ACPPromptFailed, 0, 0)}, want: "running"},
		{name: "trouble", items: []item{opening, row(1, app.SaysTrouble, 0)}, want: "idle error"},
		{name: "trouble after the work", items: []item{opening, handBack(1), row(2, app.SaysTrouble, 0)}, want: "idle end_turn"},
		{name: "closed while it ran", items: []item{opening}, judge: judge{closed: true}, want: "idle cancelled"},
		{name: "closed after its hand-back", items: []item{opening, handBack(1)}, judge: judge{closed: true}, want: "idle end_turn"},
	} {
		tc.judge.passed = func(seq int64) bool { return seq == tc.pass }
		tc.judge.unread = func(seq int64, _ *store.HubInboxEntry) bool { return seq == tc.late }
		st := settle(tc.items, tc.judge)
		got := strings.TrimSpace(fmt.Sprint([]string{"idle", "running", "asking"}[st.phase], " ", st.reason))
		if st.question != nil {
			got += fmt.Sprint(" ", st.question.Seq)
		}
		if got != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
	}
}

// A turn that failed says why as data, and the next one starts with none.
func TestSettleSaysTheCause(t *testing.T) {
	opening := item{prompt: &store.ACPPrompt{State: store.ACPPromptSent}}
	left := item{row: &store.HubInboxEntry{Seq: 1, Subject: "lead_departed", Body: "body"}, says: app.SaysTrouble}
	failed := item{prompt: &store.ACPPrompt{State: store.ACPPromptFailed, ErrorCode: "conflict", ErrorReason: "no_live_lead"}}
	more := item{prompt: &store.ACPPrompt{State: store.ACPPromptSent}, relay: 2}
	for _, tc := range []struct {
		name  string
		items []item
		want  cause
	}{
		{"the lead left", []item{opening, left}, cause{Reason: "lead_departed"}},
		{"a message not delivered", []item{failed}, cause{Code: "conflict", Reason: "no_live_lead"}},
		{"more work after it", []item{opening, left, more}, cause{}},
	} {
		if st := settle(tc.items, judge{}); st.cause != tc.want {
			t.Errorf("%s: %+v, want %+v", tc.name, st.cause, tc.want)
		}
	}
}

// A message stands after what its sender had been shown, and the entry it was
// sent as is not told a second time.
func TestTimeline(t *testing.T) {
	rec := &store.ACPSession{ID: "s", Prompts: []store.ACPPrompt{
		{ID: "a", State: store.ACPPromptSent},
		{ID: "b", After: 1, State: store.ACPPromptSent},
		{ID: "c", After: 1, State: store.ACPPromptFailed},
	}}
	rows := []store.HubInboxEntry{
		{Seq: 1, Kind: store.InboxHandBack},
		{Seq: 2, Kind: store.InboxHandBack},
		{Seq: 3, Kind: store.InboxOperator, DedupeKey: "operator:" + messageOp("s", "b")},
	}
	var got []string
	for _, it := range timeline(rec, rows) {
		got = append(got, fmt.Sprintf("%s:%d", it.id, it.relay))
	}
	if want := "a:0 row-1:0 b:3 c:0 failed-c:0 row-2:0"; strings.Join(got, " ") != want {
		t.Errorf("the conversation is %v, want %s", got, want)
	}
}

func TestContractIn(t *testing.T) {
	dir := t.TempDir()
	goal, second, notes := filepath.Join(dir, "goal.md"), filepath.Join(dir, "second.md"), filepath.Join(dir, "notes.md")
	for path, body := range map[string]string{goal: "GOAL: x\nDONE WHEN:\n- true\n", second: "DONE WHEN: true\n", notes: "what DONE WHEN: means\n"} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for text, want := range map[string]string{
		"fix the bug":                           "",
		"run " + goal:                           goal,
		"run `" + goal + "`.":                   goal,
		"执行" + goal + "，不要问我":                   goal,
		"file://" + goal:                        goal,
		"goal: file://" + goal + "\n" + goal:    goal,
		"read " + notes:                         "",
		"read " + dir:                           "",
		"read " + filepath.Join(dir, "none.md"): "",
		"see https://example.com" + goal:        "",
		"run relative" + goal:                   "",
	} {
		if got, err := contractIn(text); err != nil || got != want {
			t.Errorf("%q names %q %v, want %q", text, got, err, want)
		}
	}
	if got, err := contractIn(goal + " " + second); err == nil {
		t.Errorf("two contracts: %q", got)
	}
}
