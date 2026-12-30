package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// A drain gives each body and puts the work it took on the caller's pane; a
// read gives the same items again, several at a time, and names what is not
// there beside the rest.
func TestDrainThenReadSeveral(t *testing.T) {
	mailPair(t)
	send := func(kind, subject string) string {
		t.Helper()
		code, env := machine(t, "mail", "send", "--to", "claude-02", "--kind", kind, "--subject", subject, "--body", "the body of "+subject)
		var sent struct {
			ID string `json:"id"`
		}
		if code != 0 || json.Unmarshal(env.Data, &sent) != nil {
			t.Fatalf("send: exit %d %+v", code, env.Error)
		}
		return sent.ID
	}
	ask, fyi := send("review_request", "Review the cache"), send("status", "All green")
	t.Setenv("REX_BLOCK", "block:claude-02")
	type items struct {
		Items []struct {
			ID, From, Subject, Kind, Body string
		} `json:"items"`
		Missing []struct{ ID, Reason string } `json:"missing"`
	}
	var drained, read items
	if code, env := machine(t, "mail", "drain"); code != 0 || json.Unmarshal(env.Data, &drained) != nil || len(drained.Items) != 2 {
		t.Fatalf("drain: exit %d %+v %s", code, env.Error, env.Data)
	}
	b, err := os.ReadFile(filepath.Join(store.Paths{Home: os.Getenv("COREX_HOME")}.Home, "identities", "claude-02.json"))
	var rec struct{ Task string }
	if err != nil || json.Unmarshal(b, &rec) != nil || rec.Task != "Review the cache" {
		t.Errorf("the pane shows %q (%v), want the review it took", rec.Task, err)
	}
	if code, env := machine(t, "mail", "read", fyi, ask); code != 0 || json.Unmarshal(env.Data, &read) != nil || len(read.Items) != 2 {
		t.Fatalf("read: exit %d %+v %s", code, env.Error, env.Data)
	}
	if got := read.Items[1]; got.ID != ask || got.From != "codex-01" || got.Kind != "review_request" || got.Subject != "Review the cache" || strings.TrimSpace(got.Body) != "the body of Review the cache" {
		t.Errorf("read gives %+v", got)
	}
	const none = "2026-01-01T00-00-00.000Z_pid1_00000000"
	read = items{}
	code, env := machine(t, "mail", "read", none, ask)
	if code != 4 || env.Error == nil || json.Unmarshal(env.Data, &read) != nil || len(read.Items) != 1 || len(read.Missing) != 1 || read.Missing[0].ID != none || read.Missing[0].Reason == "" {
		t.Errorf("one missing: exit %d %+v %s, want exit 4 with the other", code, env.Error, env.Data)
	}
}

// A turn's drain puts the work it took on the pane too: what wakes before what
// does not.
func TestADrainForTheTurnShowsItsWork(t *testing.T) {
	mailPair(t)
	for _, c := range []struct {
		send [][]string
		want string
	}{
		{[][]string{{"--kind", "todo", "--subject", "Sweep the logs", "--notify", "passive"}}, "Sweep the logs"},
		{[][]string{{"--kind", "review_request", "--subject", "Review the disk"}, {"--kind", "todo", "--subject", "Later", "--notify", "passive"}}, "Review the disk"},
		{[][]string{{"--kind", "todo", "--subject", "Coordinator: Coordinator: Coordinator: Coordinator: Coordinator: fix login", "--notify", "passive"}}, "fix login"},
	} {
		t.Setenv("REX_BLOCK", "block:codex-01")
		for _, s := range c.send {
			if code, env := machine(t, append([]string{"mail", "send", "--to", "claude-02", "--body", "b"}, s...)...); code != 0 {
				t.Fatalf("send: exit %d %+v", code, env.Error)
			}
		}
		t.Setenv("REX_BLOCK", "block:claude-02")
		if code, env := machine(t, "mail", "drain", "--for-turn"); code != 0 {
			t.Fatalf("drain: exit %d %+v", code, env.Error)
		}
		b, err := os.ReadFile(filepath.Join(os.Getenv("COREX_HOME"), "identities", "claude-02.json"))
		var rec struct{ Task string }
		if err != nil || json.Unmarshal(b, &rec) != nil || rec.Task != c.want {
			t.Errorf("the pane shows %q (%v), want %q", rec.Task, err, c.want)
		}
	}
}

// The lead of an Epic reads its session's mail by the same command, and no
// other member does.
func TestALeadReadsItsSessionsMail(t *testing.T) {
	mailPair(t)
	home := os.Getenv("COREX_HOME")
	s := store.Store{P: store.Paths{Home: home}}
	if err := putAgent(s, testAgent{Handle: "claude-03", Kind: core.Claude, Role: "implementer", Server: "unix:///test.sock", BlockID: "block:claude-03", SessionID: "session:1", WindowID: "window:1", AgentPID: os.Getpid()}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutSessionPolicy(store.SessionPolicy{Kind: store.PolicyEpic, SessionID: "session:1", Server: "unix:///test.sock", LeadRole: "implementer", LeadHandle: "claude-03"}); err != nil {
		t.Fatal(err)
	}
	code, env := machine(t, "mail", "send", "--to", "claude-02", "--subject", "peers", "--body", "between two members")
	var sent struct {
		ID string `json:"id"`
	}
	if code != 0 || json.Unmarshal(env.Data, &sent) != nil {
		t.Fatalf("send: exit %d %+v", code, env.Error)
	}
	t.Setenv("REX_BLOCK", "block:claude-03")
	var read struct {
		Items []struct{ ID, Body string } `json:"items"`
	}
	if code, env := machine(t, "mail", "read", sent.ID); code != 0 || json.Unmarshal(env.Data, &read) != nil || len(read.Items) != 1 || strings.TrimSpace(read.Items[0].Body) != "between two members" {
		t.Errorf("the lead: exit %d %+v %s", code, env.Error, env.Data)
	}
	t.Setenv("REX_BLOCK", "block:codex-01")
	if code, env := machine(t, "mail", "send", "--to", "claude-03", "--subject", "up", "--body", "to the lead"); code != 0 || json.Unmarshal(env.Data, &sent) != nil {
		t.Fatalf("send: exit %d %+v", code, env.Error)
	}
	// Its own unread mail is read the same way, and is still there to take.
	t.Setenv("REX_BLOCK", "block:claude-03")
	unread := func() int {
		t.Helper()
		ids, err := amq.IDs(s.P.Root(), "claude-03", amq.BoxUnread)
		if err != nil {
			t.Fatal(err)
		}
		return len(ids)
	}
	if code, env := machine(t, "mail", "read", sent.ID); code != 0 || json.Unmarshal(env.Data, &read) != nil || len(read.Items) != 1 || strings.TrimSpace(read.Items[0].Body) != "to the lead" || unread() != 1 {
		t.Errorf("the lead's own: exit %d %+v %s, %d left unread", code, env.Error, env.Data, unread())
	}
	if code, env := machine(t, "mail", "drain"); code != 0 || unread() != 0 {
		t.Errorf("the drain after it: exit %d %+v, %d left unread", code, env.Error, unread())
	}
	// With nothing new, the drain says how an answer comes, since here an agent would poll.
	if code, env := machine(t, "mail", "drain"); code != 0 || !strings.Contains(string(env.Data), `"items":[],"note":"`+answerComes) {
		t.Errorf("an empty drain: exit %d %s", code, env.Data)
	}
	t.Setenv("REX_BLOCK", "block:claude-02")
	if code, env := machine(t, "mail", "read", sent.ID); code != 4 {
		t.Errorf("a member that is no lead reads a peer's mail: exit %d %s", code, env.Data)
	}
}

// corex mail list without --new or --cur lists both unread ("new") and read
// ("cur") boxes in chronological order with box and snippets preserved, and
// applies --from, --kind, and pagination across both boxes.
func TestMailListDefaultShowsBothBoxes(t *testing.T) {
	mailPair(t)
	home := os.Getenv("COREX_HOME")
	s := store.Store{P: store.Paths{Home: home}}
	if err := putAgent(s, testAgent{Handle: "claude-03", Kind: core.Claude, Server: "unix:///test.sock", BlockID: "block:claude-03", SessionID: "session:1", WindowID: "window:1", AgentPID: os.Getpid()}); err != nil {
		t.Fatal(err)
	}
	sendFrom := func(block, kind, subject, body string) string {
		t.Helper()
		t.Setenv("REX_BLOCK", block)
		code, env := machine(t, "mail", "send", "--to", "claude-02", "--kind", kind, "--subject", subject, "--body", body)
		var sent struct {
			ID string `json:"id"`
		}
		if code != 0 || json.Unmarshal(env.Data, &sent) != nil {
			t.Fatalf("send %s: exit %d %+v", subject, code, env.Error)
		}
		return sent.ID
	}

	readOne := sendFrom("block:codex-01", "review_request", "Old review", "body of old review")
	readOther := sendFrom("block:claude-03", "status", "Other status", "body of other status")

	// Drain both into inbox/cur.
	t.Setenv("REX_BLOCK", "block:claude-02")
	if code, env := machine(t, "mail", "drain"); code != 0 {
		t.Fatalf("drain: exit %d %+v", code, env.Error)
	}

	// Send one fresh unread message into inbox/new.
	unreadOne := sendFrom("block:codex-01", "review_request", "New review", "body of new review")

	t.Setenv("REX_BLOCK", "block:claude-02")
	type listItem struct {
		ID      string `json:"id"`
		From    string `json:"from"`
		Subject string `json:"subject"`
		Box     string `json:"box"`
		Kind    string `json:"kind"`
		Snippet string `json:"snippet"`
	}
	type listPage struct {
		Items      []listItem `json:"items"`
		Total      int        `json:"total"`
		Truncated  bool       `json:"truncated"`
		NextCursor string     `json:"next_cursor"`
	}
	runList := func(args ...string) listPage {
		t.Helper()
		code, env := machine(t, append([]string{"mail", "list"}, args...)...)
		var p listPage
		if code != 0 || json.Unmarshal(env.Data, &p) != nil {
			t.Fatalf("mail list %v: exit %d %+v %s", args, code, env.Error, env.Data)
		}
		return p
	}

	// Default (neither --new nor --cur): returns both cur and new in order.
	both := runList()
	if both.Total != 3 || len(both.Items) != 3 {
		t.Fatalf("default mail list = %+v, want 3 items across cur and new", both)
	}
	if both.Items[0].ID != readOne || both.Items[0].Box != "cur" || !strings.Contains(both.Items[0].Snippet, "body of old review") {
		t.Errorf("both[0] = %+v, want cur %s with snippet", both.Items[0], readOne)
	}
	if both.Items[1].ID != readOther || both.Items[1].Box != "cur" || !strings.Contains(both.Items[1].Snippet, "body of other status") {
		t.Errorf("both[1] = %+v, want cur %s with snippet", both.Items[1], readOther)
	}
	if both.Items[2].ID != unreadOne || both.Items[2].Box != "new" || !strings.Contains(both.Items[2].Snippet, "body of new review") {
		t.Errorf("both[2] = %+v, want new %s with snippet", both.Items[2], unreadOne)
	}

	// --from, --kind, and --limit apply across both boxes.
	filtered := runList("--from", "codex-01", "--kind", "review_request", "--limit", "1")
	if filtered.Total != 2 || !filtered.Truncated || len(filtered.Items) != 1 || filtered.Items[0].ID != readOne || filtered.Items[0].Box != "cur" {
		t.Fatalf("filtered page 1 = %+v, want total=2 cur %s", filtered, readOne)
	}
	page2 := runList("--from", "codex-01", "--kind", "review_request", "--limit", "1", "--cursor", filtered.NextCursor)
	if len(page2.Items) != 1 || page2.Items[0].ID != unreadOne || page2.Items[0].Box != "new" {
		t.Fatalf("filtered page 2 = %+v, want new %s", page2, unreadOne)
	}

	// --new returns unread only.
	onlyNew := runList("--new")
	if len(onlyNew.Items) != 1 || onlyNew.Items[0].ID != unreadOne || onlyNew.Items[0].Box != "new" {
		t.Fatalf("mail list --new = %+v, want only %s", onlyNew, unreadOne)
	}

	// --cur returns read only.
	onlyCur := runList("--cur")
	if len(onlyCur.Items) != 2 || onlyCur.Items[0].ID != readOne || onlyCur.Items[1].ID != readOther {
		t.Fatalf("mail list --cur = %+v, want [%s %s]", onlyCur, readOne, readOther)
	}

	// --new and --cur together remain invalid usage.
	if code, _ := machine(t, "mail", "list", "--new", "--cur"); code != 2 {
		t.Fatalf("mail list --new --cur exit = %d, want 2", code)
	}
}

func TestMergeMailListEntriesDeduplicatesMovingMessage(t *testing.T) {
	unread := []map[string]any{
		{"id": "m2", "created": "2026-12-30T10:02:00Z", "box": "new"},
		{"id": "m1", "created": "2026-12-30T10:01:00Z", "box": "new"},
	}
	read := []map[string]any{
		{"id": "m1", "created": "2026-12-30T10:01:00Z", "box": "cur"},
		{"id": "m0", "created": "2026-12-30T10:00:00Z"},
	}
	got := mergeMailListEntries(unread, read)
	if len(got) != 3 {
		t.Fatalf("merged len = %d, want 3: %+v", len(got), got)
	}
	wantIDs := []string{"m0", "m1", "m2"}
	wantBoxes := []string{"cur", "cur", "new"}
	for i := range wantIDs {
		if got[i]["id"] != wantIDs[i] || got[i]["box"] != wantBoxes[i] {
			t.Errorf("got[%d] = (%v, %v), want (%s, %s)", i, got[i]["id"], got[i]["box"], wantIDs[i], wantBoxes[i])
		}
	}
}
