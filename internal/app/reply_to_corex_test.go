package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// Mail corex delivers in its reader's own name names nobody who could read an
// answer: a reply to it would land with the one who wrote it. It is refused,
// by a dry run too, with the command that does reach whom it is about, and
// nothing is sent.
func TestAReplyToMailInTheReadersOwnNameIsRefused(t *testing.T) {
	e, _ := relayWorld(t)
	ctx := context.Background()
	if _, _, err := e.RecordHandBackWith(ctx, Location{Block: "block:agy-05"}, HandBackRequest{Body: "PR #3 is green"}); err != nil {
		t.Fatal(err)
	}
	rings, err := amq.IDs(e.Paths.Root(), "claude-02", amq.BoxUnread)
	if err != nil || len(rings) != 1 {
		t.Fatalf("the hand-back's ring: %v %v", rings, err)
	}
	for _, c := range []struct {
		name   string
		reader core.Handle
		id     string
		next   string
	}{
		{"the Hub's ring to a personal agent", "claude-02", rings[0], "corex hub reply 1 "},
	} {
		t.Run(c.name, func(t *testing.T) {
			before, _ := amq.IDs(e.Paths.Root(), string(c.reader), amq.BoxUnread)
			check := func(how string, err error) {
				t.Helper()
				var f *fault.Error
				if !errors.As(err, &f) || !errors.Is(err, ErrRefused) || f.Details["reason"] != reasonMailFromCorex || !strings.HasPrefix(f.NextAction, c.next) {
					t.Errorf("%s: %v, next %+v", how, err, f)
				}
			}
			_, code, err := run(t, e, ctx, c.reader, "reply", "--id", c.id, "--body", "on main")
			if check("reply", err); code == 0 {
				t.Error("the reply exits 0")
			}
			_, err = e.PreviewPostWithOptions(Location{Block: "block:" + string(c.reader)}, PostPreviewOptions{ReplyTo: c.id})
			check("reply --dry-run", err)
			// So is one whose provenance is gone, which the gateway keeps
			// from a personal agent altogether.
			if err := os.Remove(filepath.Join(e.Paths.Extensions(), "provenance", c.id+".json")); err != nil {
				t.Fatal(err)
			}
			_, _, err = run(t, e, ctx, c.reader, "reply", "--id", c.id, "--body", "on main", "--notify", "wake")
			if !errors.Is(err, ErrRefused) {
				t.Errorf("reply without provenance: %v", err)
			}
			if after, _ := amq.IDs(e.Paths.Root(), string(c.reader), amq.BoxUnread); len(after) != len(before) {
				t.Errorf("a refused reply reached the replier: %v, before %v", after, before)
			}
		})
	}
}

// The lead's reply to a message from the Hub is kept in the Hub's inbox as the
// answer to that message, and rings the Hub's personal agent; nothing comes
// back to the lead. A dry run says so and keeps nothing, and the same reply
// again is the same answer.
func TestALeadsReplyToTheHubIsKeptInItsInbox(t *testing.T) {
	e, hub := relayWorld(t)
	ctx := context.Background()
	relay, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, Session: "session:e", Body: "which branch is it on?"})
	if err != nil {
		t.Fatal(err)
	}
	mail := func(h string) int {
		t.Helper()
		ids, err := amq.IDs(e.Paths.Root(), h, amq.BoxUnread)
		if err != nil {
			t.Fatal(err)
		}
		return len(ids)
	}
	rows := func() []store.HubInboxEntry {
		t.Helper()
		all, err := e.Store.HubInbox(hub)
		if err != nil {
			t.Fatal(err)
		}
		return all
	}
	before := mail("agy-05")
	lead := Location{Block: "block:agy-05"}
	p, err := e.PreviewPostWithOptions(lead, PostPreviewOptions{ReplyTo: relay.MsgID, Body: "on main"})
	if err != nil || p.HubAnswer == nil || p.HubAnswer.InReplyTo != relay.Seq || p.HubAnswer.InboxSeq != 0 || len(p.Recipients) != 0 || len(rows()) != 1 {
		t.Fatalf("dry run: %+v %v, %d rows", p, err, len(rows()))
	}

	reply := func() HubAnswer {
		t.Helper()
		out, code, err := run(t, e, ctx, "agy-05", "reply", "--id", relay.MsgID, "--body", "on main", "--notify", "wake", "--json")
		var a HubAnswer
		if err != nil || code != 0 || json.Unmarshal([]byte(out), &a) != nil {
			t.Fatalf("reply: %d %v %s", code, err, out)
		}
		return a
	}
	a := reply()
	if a.InboxSeq != relay.Seq+1 || a.InReplyTo != relay.Seq || !a.Added || a.Replayed || a.SessionID != "session:e" {
		t.Fatalf("the answer: %+v", a)
	}
	// One whose provenance is gone is known by its shape.
	if err := os.Remove(filepath.Join(e.Paths.Extensions(), "provenance", relay.MsgID+".json")); err != nil {
		t.Fatal(err)
	}
	if again := reply(); again.InboxSeq != a.InboxSeq || again.Added || !again.Replayed {
		t.Errorf("the same answer again: %+v", again)
	}
	all := rows()
	if len(all) != 2 {
		t.Fatalf("%d rows, want the message and its answer: %+v", len(all), all)
	}
	if x := all[1]; x.Kind != store.InboxAttention || x.Subject != "lead_answer" || x.Body != "on main" || x.InReplyTo != relay.Seq || x.By != "agy-05" || x.Epic != "session:e" {
		t.Errorf("the row: %+v", x)
	}
	if n := mail("agy-05"); n != before {
		t.Errorf("the lead has %d unread, before %d", n, before)
	}
	rings, err := amq.IDs(e.Paths.Root(), "claude-02", amq.BoxUnread)
	if err != nil || len(rings) != 1 {
		t.Fatalf("the personal agent was rung %d times (%v), want once", len(rings), err)
	}
	if body := mailBody(t, e, "claude-02", rings[0]); !strings.Contains(body, "in_reply_to: 1\n") || !strings.Contains(body, "> on main") {
		t.Errorf("the ring does not quote the answer:\n%s", body)
	}
}

// Only what the Hub's inbox can keep, from the Epic's lead, is an answer.
func TestALeadsReplyToTheHubIsRefused(t *testing.T) {
	ctx := context.Background()
	for name, c := range map[string]struct {
		args   []string
		change func(*testing.T, Env)
		says   string
	}{
		"with a reminder": {args: []string{"--body", "b", "--news-within", "5m"}, says: "the Hub's inbox keeps this answer"},
		"with no text":    {args: []string{"--body", " "}, says: "an answer needs its text"},
		"by one that leads no more": {args: []string{"--body", "b"}, says: core.ReasonRelayNotLinked, change: func(t *testing.T, e Env) {
			p, _, err := e.Store.SessionPolicy("session:e")
			if err != nil {
				t.Fatal(err)
			}
			p.LeadHandle = "agy-06"
			must(t, e.Store.PutSessionPolicy(p))
		}},
		"of a closed Epic": {args: []string{"--body", "b"}, says: "closed", change: func(t *testing.T, e Env) {
			l, _, err := e.Store.EpicLifecycle("session:e")
			if err != nil {
				t.Fatal(err)
			}
			l.State = store.EpicClosed
			must(t, e.Store.PutEpicLifecycle(l))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			e, hub := relayWorld(t)
			relay, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, Session: "session:e", Body: "which branch is it on?"})
			if err != nil {
				t.Fatal(err)
			}
			if c.change != nil {
				c.change(t, e)
			}
			opt := PostPreviewOptions{ReplyTo: relay.MsgID, Body: c.args[1], HasReminder: len(c.args) > 2}
			_, dry := e.PreviewPostWithOptions(Location{Block: "block:agy-05"}, opt)
			_, code, err := run(t, e, ctx, "agy-05", "reply", append([]string{"--id", relay.MsgID}, c.args...)...)
			for how, err := range map[string]error{"reply": err, "reply --dry-run": dry} {
				if err == nil || !strings.Contains(err.Error(), c.says) {
					t.Errorf("%s: %v, want %q", how, err, c.says)
				}
			}
			if all, _ := e.Store.HubInbox(hub); code == 0 || len(all) != 1 {
				t.Errorf("exit %d with %d rows", code, len(all))
			}
		})
	}
}

// The notice that an amendment was approved is corex's own and asks nothing: a
// reply to it is refused as before, and leaves no row.
func TestALeadsReplyToAGrantNoticeIsRefused(t *testing.T) {
	e, hub, _ := amendWorld(t)
	p := proposeOK(t, e, userEnv, AmendRequest{Asked: "merge it", Releases: []string{"merging to main=PR 3"}, OpID: "op-1"})
	res, err := approve(e, userEnv, p, "yes")
	if err != nil || res.Notice == nil || !res.Notice.Sent {
		t.Fatalf("approve: %+v %v", res, err)
	}
	before, err := e.Store.HubInbox(hub)
	if err != nil {
		t.Fatal(err)
	}
	_, dry := e.PreviewPostWithOptions(Location{Block: "block:agy-05"}, PostPreviewOptions{ReplyTo: res.Notice.MsgID, Body: "seen"})
	_, code, err := run(t, e, context.Background(), "agy-05", "reply", "--id", res.Notice.MsgID, "--body", "seen")
	for how, err := range map[string]error{"reply": err, "reply --dry-run": dry} {
		if reasonOf(err) != reasonMailFromCorex {
			t.Errorf("%s: %v", how, err)
		}
	}
	if after, _ := e.Store.HubInbox(hub); code == 0 || len(after) != len(before) {
		t.Errorf("exit %d, %d rows, before %d", code, len(after), len(before))
	}
}

// The command the refusal gives a personal agent is one it may run: it is an
// Operator, and its answer reaches the entry's lead.
func TestAPersonalAgentAnswersARingWithHubReply(t *testing.T) {
	e, _ := relayWorld(t)
	ctx := context.Background()
	if _, _, err := e.RecordHandBackWith(ctx, Location{Block: "block:agy-05"}, HandBackRequest{Body: "PR #3 is green"}); err != nil {
		t.Fatal(err)
	}
	res, err := asPane(e, "block:claude-02").SendToLead(ctx, paneEnv("block:claude-02"), HubSendRequest{ReplyTo: 1, Body: "merge it"})
	if err != nil || res.Lead != "agy-05" || res.MsgID == "" {
		t.Fatalf("hub reply by the personal agent: %+v %v", res, err)
	}
}

// A reply to mail the reader sent itself, and to a peer's, goes as before.
func TestAReplyToOnesOwnOrAPeersMailStillGoes(t *testing.T) {
	e, ctx := managedWorld(t)
	for _, to := range []core.Handle{"claude-02", "codex-01"} {
		out, code, err := run(t, e, ctx, "claude-02", "send", "--to", string(to), "--allow-self", "--subject", "s", "--body", "b")
		if err != nil || code != 0 {
			t.Fatalf("send to %s: %d %v %s", to, code, err, out)
		}
		ids, _ := amq.IDs(e.Paths.Root(), string(to), amq.BoxUnread)
		if out, code, err := run(t, e, ctx, to, "reply", "--id", ids[len(ids)-1], "--body", "ok"); err != nil || code != 0 {
			t.Errorf("reply by %s: %d %v %s", to, code, err, out)
		}
	}
}

// Nor is it refused for a label the sender set itself, its provenance gone.
func TestAReplyToOnesOwnLabelledMailGoesWithoutItsProvenance(t *testing.T) {
	e, ctx := managedWorld(t)
	out, code, err := run(t, e, ctx, "codex-01", "send", "--to", "codex-01", "--allow-self", "--labels", amq.SystemLabel, "--subject", "s", "--body", "b")
	if err != nil || code != 0 {
		t.Fatalf("send: %d %v %s", code, err, out)
	}
	ids, _ := amq.IDs(e.Paths.Root(), "codex-01", amq.BoxUnread)
	id := ids[len(ids)-1]
	if err := os.Remove(filepath.Join(e.Paths.Extensions(), "provenance", id+".json")); err != nil {
		t.Fatal(err)
	}
	if out, code, err := run(t, e, ctx, "codex-01", "reply", "--id", id, "--body", "ok"); err != nil || code != 0 {
		t.Errorf("reply: %d %v %s", code, err, out)
	}
}

// A reminder corex armed comes in its reader's own name too. A reply to it is
// refused, by a dry run too, with the command that reaches the agent whose
// answer is overdue; that command goes, and mail to oneself that only looks
// like a reminder is answered as before.
func TestAReplyToAReminderIsRefusedNamingWhoIsAwaited(t *testing.T) {
	e, ctx := managedWorld(t)
	useRealAmq(t, &e)
	for _, h := range []string{"codex-01", "claude-02"} {
		if err := e.AMQ.EnsureMailbox(ctx, e.Paths.Root(), h); err != nil {
			t.Fatal(err)
		}
	}
	unread := func(h core.Handle) []string {
		t.Helper()
		ids, err := amq.IDs(e.Paths.Root(), string(h), amq.BoxUnread)
		if err != nil {
			t.Fatal(err)
		}
		return ids
	}
	for _, c := range []struct{ name, flag, kind string }{{"follow-up", "--follow-up", "question"}, {"no-news", "--news-within", "question"}, {"follow-up-status", "--follow-up", "status"}, {"no-news-status", "--news-within", "status"}} {
		t.Run(c.name, func(t *testing.T) {
			before := unread("claude-02")
			out, code, err := run(t, e, ctx, "claude-02", "send", "--to", "codex-01", "--kind", c.kind, "--thread", "t/"+c.name,
				"--subject", "which branch?", "--body", "b", c.flag, "1ms", "--reminder-notify", "wake", "--json")
			var sent amq.Sent
			if err != nil || code != 0 || json.Unmarshal([]byte(out), &sent) != nil {
				t.Fatalf("send: %d %v %s", code, err, out)
			}
			promoteDueFollowUps(t, e, "claude-02", len(before)+1)
			reminder := slices.DeleteFunc(unread("claude-02"), func(id string) bool { return slices.Contains(before, id) })[0]
			next := "corex mail reply " + sent.ID + " "
			check := func(how string, err error) {
				t.Helper()
				var f *fault.Error
				if !errors.As(err, &f) || !errors.Is(err, ErrRefused) || f.Details["reason"] != reasonMailFromCorex || !strings.HasPrefix(f.NextAction, next) || !strings.HasSuffix(f.NextAction, " --notify wake") || !strings.Contains(err.Error(), "codex-01") {
					t.Errorf("%s: %v, next %+v", how, err, f)
				}
			}
			_, _, err = run(t, e, ctx, "claude-02", "reply", "--id", reminder, "--body", "any news?", "--notify", "wake")
			check("reply", err)
			_, err = e.PreviewPostWithOptions(Location{Block: "block:claude-02"}, PostPreviewOptions{ReplyTo: reminder, Notify: "wake"})
			check("reply --dry-run", err)
			if n := len(unread("claude-02")); n != len(before)+1 {
				t.Errorf("a refused reply reached the replier: %d unread, want %d", n, len(before)+1)
			}
			asked := len(unread("codex-01"))
			if out, code, err := run(t, e, ctx, "claude-02", "reply", "--id", sent.ID, "--body", "any news?"); err != nil || code != 0 || len(unread("codex-01")) != asked+1 {
				t.Errorf("the command it names: %d %v %s", code, err, out)
			}
		})
	}

	before := unread("claude-02")
	if out, code, err := run(t, e, ctx, "claude-02", "send", "--to", "claude-02", "--allow-self", "--labels", "follow-up", "--refs", "r1",
		"--context", `{"follow_up":{"request_id":"r1","to":"codex-01"}}`, "--subject", "s", "--body", "b"); err != nil || code != 0 {
		t.Fatalf("send to oneself: %d %v %s", code, err, out)
	}
	own := slices.DeleteFunc(unread("claude-02"), func(id string) bool { return slices.Contains(before, id) })[0]
	if out, code, err := run(t, e, ctx, "claude-02", "reply", "--id", own, "--body", "ok"); err != nil || code != 0 {
		t.Errorf("reply to one's own mail shaped as a reminder: %d %v %s", code, err, out)
	}
}
