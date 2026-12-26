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
)

// Mail corex delivers in its reader's own name names nobody who could read an
// answer: a reply to it would land with the one who wrote it. It is refused,
// by a dry run too, with the command that does reach whom it is about, and
// nothing is sent.
func TestAReplyToMailInTheReadersOwnNameIsRefused(t *testing.T) {
	e, hub := relayWorld(t)
	ctx := context.Background()
	relay, err := e.SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, Session: "session:e", Body: "which branch is it on?"})
	if err != nil {
		t.Fatal(err)
	}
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
		{"the Operator's message to the lead", "agy-05", relay.MsgID, "corex epic ask"},
		{"the Hub's ring to a personal agent", "claude-02", rings[0], "corex hub reply 2 "},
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
			if c.reader == "agy-05" {
				check("reply without provenance", err)
			}
			if after, _ := amq.IDs(e.Paths.Root(), string(c.reader), amq.BoxUnread); len(after) != len(before) {
				t.Errorf("a refused reply reached the replier: %v, before %v", after, before)
			}
		})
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
	for _, c := range []struct{ name, flag string }{{"follow-up", "--follow-up"}, {"no-news", "--news-within"}} {
		t.Run(c.name, func(t *testing.T) {
			before := unread("claude-02")
			out, code, err := run(t, e, ctx, "claude-02", "send", "--to", "codex-01", "--kind", "question", "--thread", "t/"+c.name,
				"--subject", "which branch?", "--body", "b", c.flag, "1ms", "--reminder-notify", "wake", "--json")
			var sent amq.Sent
			if err != nil || code != 0 || json.Unmarshal([]byte(out), &sent) != nil {
				t.Fatalf("send: %d %v %s", code, err, out)
			}
			promoteDueFollowUps(t, e, "claude-02", len(before)+1)
			reminder := slices.DeleteFunc(unread("claude-02"), func(id string) bool { return slices.Contains(before, id) })[0]
			next := "corex mail reply --id " + sent.ID + " "
			check := func(how string, err error) {
				t.Helper()
				var f *fault.Error
				if !errors.As(err, &f) || !errors.Is(err, ErrRefused) || f.Details["reason"] != reasonMailFromCorex || !strings.HasPrefix(f.NextAction, next) || !strings.Contains(err.Error(), "codex-01") {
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
