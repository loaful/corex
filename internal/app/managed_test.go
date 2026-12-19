package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
)

// managedWorld is three agents on a real amq: two members of Epic a, one of
// Epic b.
func managedWorld(t *testing.T) (Env, context.Context) {
	t.Helper()
	e := realAmqEnv(t, &fakeTerm{})
	ctx := context.Background()
	put(t, e,
		seed{Handle: "codex-01", Role: "reviewer", SessionID: "session:a"},
		seed{Handle: "claude-02", Role: "implementer", SessionID: "session:a"},
		seed{Handle: "claude-09", SessionID: "session:b"},
	)
	for _, h := range []string{"codex-01", "claude-02", "claude-09"} {
		if err := e.AMQ.EnsureMailbox(ctx, e.Paths.Root(), h); err != nil {
			t.Fatal(err)
		}
	}
	return e, ctx
}

func run(t *testing.T, e Env, ctx context.Context, as core.Handle, verb string, args ...string) (string, int, error) {
	t.Helper()
	var out bytes.Buffer
	code, err := e.ManagedMail(ctx, Location{Block: "block:" + string(as)}, verb, args, strings.NewReader(""), &out, &out)
	return out.String(), code, err
}

// A managed send goes only where the gateway allows, records where both
// sides were, and names its sender itself.
func TestManagedMailSend(t *testing.T) {
	e, ctx := managedWorld(t)
	if _, _, err := run(t, e, ctx, "claude-02", "send", "--to", "claude-09", "--subject", "s", "--body", "b"); !errors.Is(err, ErrRefused) {
		t.Fatalf("cross-Epic send: %v", err)
	}
	if ids, _ := amq.Unread(e.Paths.Root(), "claude-09"); len(ids) != 0 {
		t.Fatalf("delivered across Epics: %v", ids)
	}
	for _, f := range []string{"--me", "--root", "--session", "--project"} {
		if _, code, err := run(t, e, ctx, "claude-02", "send", f, "x", "--to", "codex-01", "--body", "b"); !errors.Is(err, ErrUsage) || code != 2 {
			t.Fatalf("%s: %d %v", f, code, err)
		}
	}
	out, code, err := run(t, e, ctx, "claude-02", "send", "--to", "codex-01", "--subject", "review", "--body", "please", "--kind", "review_request", "--json", "--context", `{"orchestrator":"claude-03"}`)
	if err != nil || code != 0 {
		t.Fatalf("send: %d %v %s", code, err, out)
	}
	var sent amq.Sent
	if err := json.Unmarshal([]byte(out), &sent); err != nil || sent.ID == "" {
		t.Fatalf("output %q", out)
	}
	p, ok, err := e.Store.ProvenanceOf(sent.ID, "", "", nil)
	if err != nil || !ok || p.Op != core.OpSend || p.System || p.From.Handle != "claude-02" || p.From.SessionID != "session:a" || len(p.To) != 1 || p.To[0].Handle != "codex-01" {
		t.Fatalf("provenance %+v %v %v", p, ok, err)
	}
	h, err := amq.ReadHeader(e.Paths.Root(), "codex-01", amq.BoxUnread, sent.ID)
	if err != nil || h.From != "claude-02" {
		t.Fatalf("header %+v %v", h, err)
	}
	var orch string
	if !h.ContextOf("orchestrator", &orch) || orch != "claude-03" {
		t.Fatalf("the sender's context was lost: %v", h.Context)
	}
	// --context @file reads the object from the file, as amq does.
	ctxFile := filepath.Join(t.TempDir(), "ctx.json")
	if err := os.WriteFile(ctxFile, []byte(`{"orchestrator":"claude-04"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	out, _, err = run(t, e, ctx, "claude-02", "send", "--to", "codex-01", "--body", "b", "--json", "--context", "@"+ctxFile)
	if err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal([]byte(out), &sent)
	h, _ = amq.ReadHeader(e.Paths.Root(), "codex-01", amq.BoxUnread, sent.ID)
	if !h.ContextOf("orchestrator", &orch) || orch != "claude-04" {
		t.Fatalf("context from a file: %v", h.Context)
	}
	// The body comes from stdin when --body names none.
	var o bytes.Buffer
	if _, err := e.ManagedMail(ctx, Location{Block: "block:claude-02"}, "send", []string{"--to", "codex-01", "--subject", "piped"}, strings.NewReader("from stdin"), &o, &o); err != nil || !strings.HasPrefix(o.String(), "Sent ") {
		t.Fatalf("stdin body: %v %q", err, o.String())
	}
}

// Reading, draining, and threads show only what the gateway allows: mail
// from another Epic is quarantined before amq drains, and mail addressed to
// an agent before it left its session is not readable after it returns.
func TestManagedMailReadDrainAndThread(t *testing.T) {
	e, ctx := managedWorld(t)
	needsAmq(t, e, "amq's read, drain, thread and list verbs")
	out, _, err := run(t, e, ctx, "codex-01", "send", "--to", "claude-02", "--subject", "first", "--body", "one", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var first amq.Sent
	_ = json.Unmarshal([]byte(out), &first)
	if err := amq.Send(ctx, e.AMQ, e.Paths.Root(), "claude-09", "claude-02", "other epic", "raw"); err != nil {
		t.Fatal(err)
	}
	out, code, err := run(t, e, ctx, "claude-02", "drain", "--include-body", "--json")
	if err != nil || code != 0 || !strings.Contains(out, first.ID) || strings.Contains(out, "other epic") {
		t.Fatalf("drain: %d %v %s", code, err, out)
	}
	if got := quarantined(t, e, "claude-02"); len(got) != 1 {
		t.Fatalf("quarantine %v", got)
	}
	receipts, _ := amq.Receipts(e.Paths.Root(), "claude-02")
	if len(receipts) != 1 || !strings.HasPrefix(receipts[0], first.ID) {
		t.Fatalf("receipts %v", receipts)
	}
	if out, code, err := run(t, e, ctx, "claude-02", "read", "--id", first.ID); err != nil || code != 0 || !strings.Contains(out, "one") {
		t.Fatalf("read: %d %v %s", code, err, out)
	}
	if out, code, err := run(t, e, ctx, "claude-02", "thread", "--id", "p2p/claude-02__codex-01", "--json"); err != nil || code != 0 || !strings.Contains(out, first.ID) {
		t.Fatalf("thread: %d %v %s", code, err, out)
	}
	if out, _, err := run(t, e, ctx, "claude-02", "list", "--cur"); err != nil || !strings.Contains(out, first.ID) {
		t.Fatalf("list: %v %s", err, out)
	}
	// claude-02 leaves Epic a and comes back: its old mail is fenced.
	moveThrough(t, e, "claude-02", "window:X", "session:b", "session:a")
	for _, c := range [][]string{{"read", "--id", first.ID}, {"trace", first.ID}} {
		if _, _, err := run(t, e, ctx, "claude-02", c[0], c[1:]...); !errors.Is(err, ErrRefused) {
			t.Fatalf("%s after the move: %v", c[0], err)
		}
	}
	if _, code, err := run(t, e, ctx, "claude-02", "thread", "--id", "p2p/claude-02__codex-01"); code != 3 || err == nil {
		t.Fatalf("thread after the move: %d %v", code, err)
	}
	if out, _, err := run(t, e, ctx, "claude-02", "list", "--cur"); err != nil || strings.Contains(out, first.ID) {
		t.Fatalf("list after the move: %v %s", err, out)
	}
	// The sender's own copy stays readable to it.
	if _, code, err := run(t, e, ctx, "codex-01", "trace", first.ID); err != nil || code != 0 {
		t.Fatalf("sender trace: %d %v", code, err)
	}
}

// A send to one member keeps amq's p2p thread; a send to several members of
// the caller's Epic under a named thread reaches each of them on that thread.
// The adapter names no thread itself, so the bare multicast stays refused.
func TestManagedMailMultiRecipientThread(t *testing.T) {
	e, ctx := managedWorld(t)
	put(t, e, seed{Handle: "agy-03", Role: "architect", SessionID: "session:a"})
	if err := e.AMQ.EnsureMailbox(ctx, e.Paths.Root(), "agy-03"); err != nil {
		t.Fatal(err)
	}
	send := func(args ...string) amq.Sent {
		t.Helper()
		out, code, err := run(t, e, ctx, "claude-02", "send", append(args, "--subject", "ledger", "--body", "round 1", "--kind", "status", "--notify", "wake", "--json")...)
		if err != nil || code != 0 {
			t.Fatalf("send %q: %d %v %s", args, code, err, out)
		}
		var sent amq.Sent
		if err := json.Unmarshal([]byte(out), &sent); err != nil || sent.ID == "" {
			t.Fatalf("send %q output %q", args, out)
		}
		return sent
	}

	one := send("--to", "codex-01")
	if one.Thread != "p2p/claude-02__codex-01" || strings.Join(one.To, ",") != "codex-01" {
		t.Fatalf("a single recipient left the p2p default: %+v", one)
	}

	if _, _, err := run(t, e, ctx, "claude-02", "send", "--to", "codex-01,agy-03", "--subject", "s", "--body", "b"); err == nil {
		t.Fatal("a multicast with no thread was sent")
	}

	many := send("--to", "codex-01,agy-03", "--thread", "design/board")
	if many.Thread != "design/board" || strings.Join(many.To, ",") != "codex-01,agy-03" {
		t.Fatalf("named-thread multicast: %+v", many)
	}
	for _, h := range []string{"codex-01", "agy-03"} {
		ids, _ := amq.Unread(e.Paths.Root(), h)
		if len(ids) == 0 || ids[len(ids)-1] != many.ID {
			t.Fatalf("%s did not get the multicast: %v", h, ids)
		}
		hd, err := amq.ReadHeader(e.Paths.Root(), h, amq.BoxUnread, many.ID)
		if err != nil || hd.Thread != "design/board" || hd.From != "claude-02" {
			t.Fatalf("%s's copy: %+v %v", h, hd, err)
		}
	}
	if ids, _ := amq.Unread(e.Paths.Root(), "agy-03"); len(ids) != 1 {
		t.Fatalf("agy-03 holds only the named-thread multicast: %v", ids)
	}
}

// A managed reply goes to the original's sender, as a reply, under the same
// gateway.
func TestManagedMailReply(t *testing.T) {
	e, ctx := managedWorld(t)
	out, _, err := run(t, e, ctx, "codex-01", "send", "--to", "claude-02", "--subject", "q", "--body", "?", "--kind", "question", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var q amq.Sent
	_ = json.Unmarshal([]byte(out), &q)
	out, code, err := run(t, e, ctx, "claude-02", "reply", "--id", q.ID, "--body", "!")
	if err != nil || code != 0 || !strings.HasPrefix(out, "Replied ") {
		t.Fatalf("reply: %d %v %s", code, err, out)
	}
	ids, _ := amq.Unread(e.Paths.Root(), "codex-01")
	if len(ids) != 1 {
		t.Fatalf("codex-01 inbox %v", ids)
	}
	if p, ok, _ := e.Store.ProvenanceOf(ids[0], "", "", nil); !ok || p.Op != core.OpReply || p.To[0].Handle != "codex-01" {
		t.Fatalf("provenance %+v %v", p, ok)
	}
	// A message from another Epic cannot be replied to.
	if err := amq.Send(ctx, e.AMQ, e.Paths.Root(), "claude-09", "claude-02", "x", "raw"); err != nil {
		t.Fatal(err)
	}
	unread, _ := amq.Unread(e.Paths.Root(), "claude-02")
	var stray string
	for _, id := range unread {
		if h, _ := amq.ReadHeader(e.Paths.Root(), "claude-02", amq.BoxUnread, id); h.From == "claude-09" {
			stray = id
		}
	}
	if _, _, err := run(t, e, ctx, "claude-02", "reply", "--id", stray, "--body", "no"); !errors.Is(err, ErrRefused) {
		t.Fatalf("reply across Epics: %v", err)
	}
}

// A non-urgent `--labels done` reply naming no --notify wakes whoever sent a
// request (question, review_request, todo), where amq alone files it
// passive and the requester stays idle (the 53-minute stall); a done reply
// to status mail, an explicit --notify passive, and a reply to one's own
// sent request keep amq's passive. Dry-run reports the same intent.
func TestManagedDoneReplyToARequestWakesItsSender(t *testing.T) {
	e, ctx := managedWorld(t)
	send := func(kind string) string {
		t.Helper()
		args := []string{"--to", "codex-01", "--kind", kind, "--subject", kind, "--body", "b", "--json"}
		if kind == "status" {
			args = append(args, "--notify", "wake")
		}
		out, code, err := run(t, e, ctx, "claude-02", "send", args...)
		var s amq.Sent
		if err != nil || code != 0 || json.Unmarshal([]byte(out), &s) != nil || s.ID == "" {
			t.Fatalf("send %s: %d %v %s", kind, code, err, out)
		}
		return s.ID
	}
	reply := func(from core.Handle, id string, extra ...string) amq.Sent {
		t.Helper()
		out, code, err := run(t, e, ctx, from, "reply", append([]string{"--id", id, "--labels", "done", "--body", "finished", "--json"}, extra...)...)
		var s amq.Sent
		if err != nil || code != 0 || json.Unmarshal([]byte(out), &s) != nil || s.ID == "" {
			t.Fatalf("reply to %s %v: %d %v %s", id, extra, code, err, out)
		}
		return s
	}
	preview := func(block, id, notify string) string {
		t.Helper()
		p, err := e.PreviewPostWithOptions(Location{Block: block}, PostPreviewOptions{ReplyTo: id, Notify: notify, Labels: []string{"done"}})
		if err != nil {
			t.Fatalf("preview reply to %s: %v", id, err)
		}
		return p.Notify
	}
	for _, c := range []struct {
		kind, notify, want string
	}{
		{"question", "", "wake"},
		{"review_request", "", "wake"},
		{"todo", "", "wake"},
		{"status", "", "passive"},
		{"todo", "passive", "passive"},
		{"question", "passive", "passive"},
	} {
		id := send(c.kind)
		var extra []string
		if c.notify != "" {
			extra = []string{"--notify", c.notify}
		}
		if got := preview("block:codex-01", id, c.notify); got != c.want {
			t.Errorf("dry-run of a done reply to %s (--notify %q) says notify %q, want %q", c.kind, c.notify, got, c.want)
		}
		r := reply("codex-01", id, extra...)
		h, err := amq.ReadHeader(e.Paths.Root(), "claude-02", amq.BoxUnread, r.ID)
		if err != nil {
			t.Fatal(err)
		}
		if h.Notify != c.want || h.Passive() != (c.want == "passive") {
			t.Errorf("done reply to %s (--notify %q) arrived notify %q passive=%v, want %q", c.kind, c.notify, h.Notify, h.Passive(), c.want)
		}
	}
	// The requester itself following up on its own question is no answer:
	// amq's passive stands.
	own := send("question")
	if got := preview("block:claude-02", own, ""); got != "passive" {
		t.Errorf("dry-run of a done reply to one's own question says notify %q, want passive", got)
	}
	r := reply("claude-02", own)
	if h, err := amq.ReadHeader(e.Paths.Root(), "codex-01", amq.BoxUnread, r.ID); err != nil || h.Notify != "passive" {
		t.Errorf("done reply to one's own question: %+v %v, want passive", h, err)
	}
}

// Managed send and reply pass --notify, --follow-up, --news-within, and
// --reminder-notify through the gateway and reject invalid combinations before
// sending.
func TestManagedMailNotifyFollowUpNewsWithin(t *testing.T) {
	e, ctx := managedWorld(t)

	for _, bad := range [][]string{
		{"send", "--to", "codex-01", "--subject", "s", "--body", "b", "--priority", "urgent", "--notify", "passive"},
		{"send", "--to", "codex-01", "--subject", "s", "--body", "b", "--notify", "loud"},
		{"send", "--to", "codex-01", "--subject", "s", "--body", "b", "--kind", "status"},
		{"send", "--to", "codex-01", "--subject", "s", "--body", "b", "--kind", "status", "--labels", "done"},
		{"send", "--to", "codex-01", "--subject", "s", "--body", "b", "--reminder-notify", "passive"},
		{"send", "--to", "codex-01", "--subject", "s", "--body", "b", "--follow-up", "-1m"},
		{"send", "--to", "codex-01", "--subject", "s", "--body", "b", "--news-within", "-1m"},
		{"send", "--to", "codex-01", "--subject", "s", "--body", "b", "--follow-up", "10m", "--reminder-notify", "loud"},
	} {
		if _, code, err := run(t, e, ctx, "claude-02", bad[0], bad[1:]...); !errors.Is(err, ErrUsage) || code != 2 {
			t.Fatalf("%v: code=%d err=%v, want exit 2 ErrUsage", bad, code, err)
		}
	}
	if _, err := e.PreviewPostWithOptions(Location{Block: "block:claude-02"}, PostPreviewOptions{
		To: []core.Handle{"codex-01"}, Kind: "status",
	}); !errors.Is(err, ErrUsage) {
		t.Fatalf("preview status send without --notify: err=%v, want ErrUsage", err)
	}
	if ids, _ := amq.Unread(e.Paths.Root(), "codex-01"); len(ids) != 0 {
		t.Fatalf("refused sends delivered: %v", ids)
	}

	// Reply to a todo infers kind status and requires --notify unless non-urgent
	// --labels done (which, answering a request, resolves to wake).
	todoOut, code, err := run(t, e, ctx, "claude-02", "send", "--to", "codex-01", "--kind", "todo", "--subject", "do", "--body", "work", "--json")
	if err != nil || code != 0 {
		t.Fatalf("todo send: %d %v %s", code, err, todoOut)
	}
	var todo amq.Sent
	if err := json.Unmarshal([]byte(todoOut), &todo); err != nil || todo.ID == "" {
		t.Fatalf("todo output: %q", todoOut)
	}
	for _, badReply := range [][]string{
		{"--id", todo.ID, "--body", "progress"},
		{"--id", todo.ID, "--priority", "urgent", "--labels", "done", "--body", "urgent done"},
	} {
		if _, code, err := run(t, e, ctx, "codex-01", "reply", badReply...); !errors.Is(err, ErrUsage) || code != 2 {
			t.Fatalf("reply %v: code=%d err=%v, want exit 2 ErrUsage", badReply, code, err)
		}
	}
	if _, err := e.PreviewPostWithOptions(Location{Block: "block:codex-01"}, PostPreviewOptions{
		ReplyTo: todo.ID,
	}); !errors.Is(err, ErrUsage) {
		t.Fatalf("preview inferred-status reply without --notify: err=%v, want ErrUsage", err)
	}
	if ids, _ := amq.Unread(e.Paths.Root(), "claude-02"); len(ids) != 0 {
		t.Fatalf("refused inferred-status replies delivered: %v", ids)
	}
	doneOut, code, err := run(t, e, ctx, "codex-01", "reply", "--id", todo.ID, "--labels", "done", "--body", "finished", "--json")
	if err != nil || code != 0 {
		t.Fatalf("done reply to todo: %d %v %s", code, err, doneOut)
	}
	var doneRep amq.Sent
	if err := json.Unmarshal([]byte(doneOut), &doneRep); err != nil || doneRep.ID == "" {
		t.Fatalf("done reply output: %q", doneOut)
	}
	if drh, err := amq.ReadHeader(e.Paths.Root(), "claude-02", amq.BoxUnread, doneRep.ID); err != nil || drh.Notify != "wake" || drh.Passive() {
		t.Fatalf("done reply header: %+v %v", drh, err)
	}
	if _, err := e.PreviewPostWithOptions(Location{Block: "block:codex-01"}, PostPreviewOptions{
		ReplyTo: todo.ID, Notify: "wake",
	}); err != nil {
		t.Fatalf("preview todo reply with --notify wake: %v", err)
	}

	out, code, err := run(t, e, ctx, "claude-02", "send", "--to", "codex-01", "--kind", "question", "--subject", "q", "--body", "check?",
		"--notify", "wake", "--follow-up", "30m", "--news-within", "20m", "--reminder-notify", "passive", "--json")
	if err != nil || code != 0 {
		t.Fatalf("send with follow-up: %d %v %s", code, err, out)
	}
	var sent amq.Sent
	if err := json.Unmarshal([]byte(out), &sent); err != nil || sent.ID == "" {
		t.Fatalf("send output: %q", out)
	}
	h, err := amq.ReadHeader(e.Paths.Root(), "codex-01", amq.BoxUnread, sent.ID)
	if err != nil || h.Notify != "wake" || h.ReplyBy == nil || h.NewsBy == nil {
		t.Fatalf("sent header: %+v %v", h, err)
	}

	repOut, code, err := run(t, e, ctx, "codex-01", "reply", "--id", sent.ID, "--body", "ack",
		"--notify", "passive", "--follow-up", "15m", "--news-within", "10m", "--reminder-notify", "wake", "--json")
	if err != nil || code != 0 {
		t.Fatalf("reply with notify/follow-up: %d %v %s", code, err, repOut)
	}
	var rep amq.Sent
	if err := json.Unmarshal([]byte(repOut), &rep); err != nil || rep.ID == "" {
		t.Fatalf("reply output: %q", repOut)
	}
	rh, err := amq.ReadHeader(e.Paths.Root(), "claude-02", amq.BoxUnread, rep.ID)
	if err != nil || rh.Notify != "passive" || !rh.Passive() || rh.ReplyBy == nil || rh.NewsBy == nil {
		t.Fatalf("reply header: %+v %v", rh, err)
	}
}

func TestPassivePreviewForTurnBoundsAndSanitizes(t *testing.T) {
	previewOf := func(body string) (string, bool) {
		d := passiveDigest(map[string]any{"id": "m1"}, body)
		return d["preview"].(string), d["truncated"].(bool)
	}
	exact160 := strings.Repeat("a", 160)
	if got, trunc := previewOf(exact160); got != exact160 || trunc {
		t.Fatalf("exact 160: got len=%d trunc=%v", utf8.RuneCountInString(got), trunc)
	}
	over160 := strings.Repeat("中", 165)
	got, trunc := previewOf(over160)
	if !trunc || utf8.RuneCountInString(got) != 160 || !strings.HasSuffix(got, "…") {
		t.Fatalf("over 160 multibyte: trunc=%v runes=%d got=%q", trunc, utf8.RuneCountInString(got), got)
	}
	dirty := "  \x1b[32mhello\x1b[0m\u202e\u200e\n\tworld\u200b\u061c  "
	if got, trunc := previewOf(dirty); got != "hello world" || trunc {
		t.Fatalf("sanitized: got=%q trunc=%v", got, trunc)
	}
}

// Passive-only mail never blocks Stop/Settle, never wakes an idle Pi turn, and
// never types a doorbell in Inject, while still announcing in-band on an active
// prompt; adding a wake-eligible message restores Stop blocking, idle wakeup,
// and doorbell injection.
func TestPassiveMailDoesNotBlockStopOrWakeIdleOrInject(t *testing.T) {
	term := &fakeTerm{
		fgPID:   os.Getpid(),
		windows: map[string]string{"block:claude-02": "window:1"},
		screens: map[string]string{"block:claude-02": claudeScreen(t, "")},
	}
	e := realAmqEnv(t, term)
	ctx := context.Background()
	put(t, e, seed{Handle: "codex-01", Kind: core.Codex, Role: "reviewer", SessionID: "session:a"})
	put(t, e, seed{Handle: "claude-02", Kind: core.Claude, Role: "implementer", SessionID: "session:a", AgentPID: term.fgPID})
	put(t, e, seed{Handle: "pi-03", Kind: core.Pi, Role: "implementer", SessionID: "session:a"})
	for _, h := range []string{"codex-01", "claude-02", "pi-03"} {
		if err := e.AMQ.EnsureMailbox(ctx, e.Paths.Root(), h); err != nil {
			t.Fatal(err)
		}
	}

	for _, to := range []string{"claude-02", "pi-03"} {
		var out, errb bytes.Buffer
		if code, err := e.ManagedMail(ctx, Location{Block: "block:codex-01"}, "send",
			[]string{"--to", to, "--kind", "status", "--notify", "passive", "--subject", "fyi", "--body", "quiet"},
			nil, &out, &errb); err != nil || code != 0 {
			t.Fatalf("send passive to %s: %d %v %s", to, code, err, errb.String())
		}
	}

	// Stop / Settle must NOT block on passive-only mail.
	if rep, err := e.Hook(ctx, EventStop, core.Claude, Location{Block: "block:claude-02"}, HookInput{}); err != nil || rep.Notice != "" {
		t.Fatalf("Claude Stop blocked on passive-only mail: %+v %v", rep, err)
	}
	if rep, err := e.Hook(ctx, EventSettle, core.Pi, Location{Block: "block:pi-03"}, HookInput{}); err != nil || rep.Notice != "" {
		t.Fatalf("Pi Settle blocked on passive-only mail: %+v %v", rep, err)
	}
	// Idle Pi watcher must NOT start a turn for passive-only mail.
	if rep, err := e.Hook(ctx, EventMail, core.Pi, Location{Block: "block:pi-03"}, HookInput{Idle: true}); err != nil || rep.Notice != "" {
		t.Fatalf("idle Pi woken on passive-only mail: %+v %v", rep, err)
	}
	// Doorbell Inject must NOT type into an idle agent for passive-only mail.
	inj := e.Inject(ctx, InjectRequest{Handle: "claude-02", Root: e.Paths.Root()})
	if inj.Progress != core.Accepted || inj.Code != "nothing_unread" {
		t.Fatalf("Inject on passive-only mail = %+v, want Accepted/nothing_unread", inj)
	}
	if len(term.writes) != 0 {
		t.Fatalf("Inject wrote doorbell for passive-only mail: %+v", term.writes)
	}
	// Active turn prompt still sees passive mail in-band, and a subsequent Stop still does not block.
	if rep, err := e.Hook(ctx, EventPrompt, core.Claude, Location{Block: "block:claude-02"}, HookInput{}); err != nil || !strings.Contains(rep.Notice, "1 unread") {
		t.Fatalf("active prompt did not announce passive mail in-band: %+v %v", rep, err)
	}
	if rep, err := e.Hook(ctx, EventStop, core.Claude, Location{Block: "block:claude-02"}, HookInput{}); err != nil || rep.Notice != "" {
		t.Fatalf("Stop after prompt blocked on passive-only mail: %+v %v", rep, err)
	}

	// Adding one wake-eligible message restores Stop blocking and idle Pi wakeup.
	for _, to := range []string{"claude-02", "pi-03"} {
		var out, errb bytes.Buffer
		if code, err := e.ManagedMail(ctx, Location{Block: "block:codex-01"}, "send",
			[]string{"--to", to, "--kind", "question", "--notify", "wake", "--subject", "wake", "--body", "action needed"},
			nil, &out, &errb); err != nil || code != 0 {
			t.Fatalf("send wake to %s: %d %v %s", to, code, err, errb.String())
		}
	}
	if rep, err := e.Hook(ctx, EventStop, core.Claude, Location{Block: "block:claude-02"}, HookInput{}); err != nil || !strings.Contains(rep.Notice, "1 unread") {
		t.Fatalf("Stop did not block when wake mail arrived: %+v %v", rep, err)
	}
	if rep, err := e.Hook(ctx, EventMail, core.Pi, Location{Block: "block:pi-03"}, HookInput{Idle: true}); err != nil || !strings.Contains(rep.Notice, "1 unread") {
		t.Fatalf("idle Pi did not wake when wake mail arrived: %+v %v", rep, err)
	}
}
