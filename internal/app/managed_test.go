package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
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
		out, code, err := run(t, e, ctx, "claude-02", "send", append(args, "--subject", "ledger", "--body", "round 1", "--kind", "status", "--json")...)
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

// Managed send and reply pass --notify, --follow-up, --news-within, and
// --reminder-notify through the gateway and reject invalid combinations before
// sending.
func TestManagedMailNotifyFollowUpNewsWithin(t *testing.T) {
	e, ctx := managedWorld(t)

	for _, bad := range [][]string{
		{"send", "--to", "codex-01", "--subject", "s", "--body", "b", "--priority", "urgent", "--notify", "passive"},
		{"send", "--to", "codex-01", "--subject", "s", "--body", "b", "--notify", "loud"},
		{"send", "--to", "codex-01", "--subject", "s", "--body", "b", "--reminder-notify", "passive"},
		{"send", "--to", "codex-01", "--subject", "s", "--body", "b", "--follow-up", "-1m"},
		{"send", "--to", "codex-01", "--subject", "s", "--body", "b", "--news-within", "-1m"},
		{"send", "--to", "codex-01", "--subject", "s", "--body", "b", "--follow-up", "10m", "--reminder-notify", "loud"},
	} {
		if _, code, err := run(t, e, ctx, "claude-02", bad[0], bad[1:]...); !errors.Is(err, ErrUsage) || code != 2 {
			t.Fatalf("%v: code=%d err=%v, want exit 2 ErrUsage", bad, code, err)
		}
	}
	if ids, _ := amq.Unread(e.Paths.Root(), "codex-01"); len(ids) != 0 {
		t.Fatalf("refused sends delivered: %v", ids)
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
	exact160 := strings.Repeat("a", 160)
	if got, trunc := passivePreview(exact160, 160); got != exact160 || trunc {
		t.Fatalf("exact 160: got len=%d trunc=%v", utf8.RuneCountInString(got), trunc)
	}
	over160 := strings.Repeat("中", 165)
	got, trunc := passivePreview(over160, 160)
	if !trunc || utf8.RuneCountInString(got) != 160 || !strings.HasSuffix(got, "…") {
		t.Fatalf("over 160 multibyte: trunc=%v runes=%d got=%q", trunc, utf8.RuneCountInString(got), got)
	}
	dirty := "  \x1b[32mhello\x1b[0m\u202e\n\tworld\u200b  "
	if got, trunc := passivePreview(dirty, 160); got != "hello world" || trunc {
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

// concurrentReadingQueue wraps amq.Fake with a thread-safe `read --id`
// emulator (patterned on sbReadingQueue), optional per-read delay, concurrency
// tracking, and per-id fault injection.
type concurrentReadingQueue struct {
	Queue
	delay time.Duration

	// hook, if non-nil, runs before reading id and can override the return
	// values when handled is true.
	hook func(ctx context.Context, root, me, id string, stdout, stderr io.Writer) (code int, err error, handled bool)

	active   atomic.Int64
	peak     atomic.Int64
	readHits atomic.Int64
	mu       sync.Mutex
	readIDs  []string
}

func (q *concurrentReadingQueue) Run(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer, args ...string) (int, error) {
	if len(args) == 0 || args[0] != "read" {
		return q.Queue.Run(ctx, stdin, stdout, stderr, args...)
	}
	cur := q.active.Add(1)
	for {
		prev := q.peak.Load()
		if cur <= prev || q.peak.CompareAndSwap(prev, cur) {
			break
		}
	}
	defer q.active.Add(-1)
	q.readHits.Add(1)

	flag := func(name string) string {
		if i := slices.Index(args, name); i >= 0 && i+1 < len(args) {
			return args[i+1]
		}
		return ""
	}
	root, me, id := flag("--root"), flag("--me"), flag("--id")
	q.mu.Lock()
	q.readIDs = append(q.readIDs, id)
	q.mu.Unlock()

	if q.delay > 0 {
		select {
		case <-time.After(q.delay):
		case <-ctx.Done():
			return 1, ctx.Err()
		}
	}
	if q.hook != nil {
		if code, err, handled := q.hook(ctx, root, me, id, stdout, stderr); handled {
			return code, err
		}
	}

	newPath := filepath.Join(root, "agents", me, "inbox", "new", id+".md")
	raw, err := os.ReadFile(newPath)
	if errors.Is(err, os.ErrNotExist) {
		return 3, nil
	}
	if err != nil {
		return 1, err
	}
	h, err := amq.ReadHeader(root, me, amq.BoxUnread, id)
	if err != nil {
		return 1, err
	}
	body := ""
	if _, after, ok := strings.Cut(string(raw), "\n---\n"); ok {
		body = after
	}
	curDir := filepath.Join(root, "agents", me, "inbox", "cur")
	if err := os.MkdirAll(curDir, 0o700); err != nil {
		return 1, err
	}
	if err := os.Rename(newPath, filepath.Join(curDir, id+".md")); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 3, nil
		}
		return 1, err
	}
	b, err := json.Marshal(map[string]any{"header": h, "body": body})
	if err != nil {
		return 1, err
	}
	_, err = stdout.Write(b)
	return 0, err
}

func newConcurrentDrainEnv(tb testing.TB, delay time.Duration) (Env, *concurrentReadingQueue, context.Context) {
	tb.Helper()
	term := &fakeTerm{fgPID: os.Getpid()}
	paths := store.Paths{Home: tb.TempDir()}
	rq := &concurrentReadingQueue{Queue: &amq.Fake{}, delay: delay}
	e := Env{
		Paths:   paths,
		Store:   store.Store{P: paths},
		Rex:     term,
		RexOn:   func(string) Terminal { return term },
		AMQ:     rq,
		SelfBin: "/x/corex",
		Now:     time.Now,
	}
	ctx := context.Background()
	for _, r := range []seed{
		{Handle: "codex-01", Role: "reviewer", SessionID: "session:a", Server: fakeServer, BlockID: "block:codex-01"},
		{Handle: "claude-02", Role: "implementer", SessionID: "session:a", Server: fakeServer, BlockID: "block:claude-02"},
	} {
		if err := putSeed(e.Store, r); err != nil {
			tb.Fatal(err)
		}
		if err := e.AMQ.EnsureMailbox(ctx, e.Paths.Root(), string(r.Handle)); err != nil {
			tb.Fatal(err)
		}
	}
	return e, rq, ctx
}

func BenchmarkManagedMailDrain20(b *testing.B) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "drain", args: []string{"--limit", "20", "--json", "--include-body"}},
		{name: "for_turn", args: []string{"--for-turn", "--limit", "20", "--json"}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				e, _, ctx := newConcurrentDrainEnv(b, 5*time.Millisecond)
				for n := range 20 {
					var sout, serr bytes.Buffer
					if code, err := e.ManagedMail(ctx, Location{Block: "block:codex-01"}, "send",
						[]string{"--to", "claude-02", "--subject", fmt.Sprintf("msg-%02d", n), "--body", fmt.Sprintf("body-%02d", n)},
						nil, &sout, &serr); err != nil || code != 0 {
						b.Fatalf("send %d: %d %v %s", n, code, err, serr.String())
					}
				}
				var out, errb bytes.Buffer
				b.StartTimer()
				code, err := e.ManagedMail(ctx, Location{Block: "block:claude-02"}, "drain", tc.args, strings.NewReader(""), &out, &errb)
				b.StopTimer()
				if err != nil || code != 0 {
					b.Fatalf("drain: code=%d err=%v stderr=%s", code, err, errb.String())
				}
			}
		})
	}
}

func sendTestMail(t *testing.T, e Env, ctx context.Context, extra ...string) string {
	t.Helper()
	var sout, serr bytes.Buffer
	args := append([]string{"--to", "claude-02", "--json"}, extra...)
	code, err := e.ManagedMail(ctx, Location{Block: "block:codex-01"}, "send", args, nil, &sout, &serr)
	if err != nil || code != 0 {
		t.Fatalf("send %v: code=%d err=%v stderr=%s", args, code, err, serr.String())
	}
	var sent amq.Sent
	if err := json.Unmarshal(sout.Bytes(), &sent); err != nil || sent.ID == "" {
		t.Fatalf("decode send output %q: %v", sout.String(), err)
	}
	return sent.ID
}

func TestManagedMailDrainConcurrentWaveOrderAndCap(t *testing.T) {
	t.Run("drain_unbounded_and_ordered", func(t *testing.T) {
		e, rq, ctx := newConcurrentDrainEnv(t, 10*time.Millisecond)
		wantIDs := make([]string, 20)
		for i := range wantIDs {
			wantIDs[i] = sendTestMail(t, e, ctx,
				"--subject", fmt.Sprintf("sub-%02d", i),
				"--body", fmt.Sprintf("body-%02d", i),
			)
		}
		var out, errb bytes.Buffer
		code, err := e.ManagedMail(ctx, Location{Block: "block:claude-02"}, "drain",
			[]string{"--limit", "0", "--json", "--include-body"}, strings.NewReader(""), &out, &errb)
		if err != nil || code != 0 {
			t.Fatalf("drain: code=%d err=%v stderr=%s", code, err, errb.String())
		}
		peak := rq.peak.Load()
		if peak <= 1 || peak > drainReadConcurrency {
			t.Fatalf("peak concurrency = %d, want in (1, %d]", peak, drainReadConcurrency)
		}
		var resp struct {
			Drained []map[string]any `json:"drained"`
			Count   int              `json:"count"`
		}
		if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
			t.Fatalf("decode drain json: %v (%s)", err, out.String())
		}
		if resp.Count != len(wantIDs) || len(resp.Drained) != len(wantIDs) {
			t.Fatalf("count=%d len=%d, want %d", resp.Count, len(resp.Drained), len(wantIDs))
		}
		for i, wantID := range wantIDs {
			if gotID := resp.Drained[i]["id"]; gotID != wantID {
				t.Fatalf("drained[%d].id = %v, want %s", i, gotID, wantID)
			}
			if gotBody := strings.TrimSpace(fmt.Sprint(resp.Drained[i]["body"])); gotBody != fmt.Sprintf("body-%02d", i) {
				t.Fatalf("drained[%d].body = %q, want body-%02d", i, gotBody, i)
			}
		}
	})

	t.Run("for_turn_tier_order_and_cap", func(t *testing.T) {
		e, rq, ctx := newConcurrentDrainEnv(t, 10*time.Millisecond)
		var urgentIDs, wakeIDs, passiveIDs []string
		// Interleave tiers so tier ordering is verified under concurrent reads.
		for i := range 18 {
			switch i % 3 {
			case 0:
				passiveIDs = append(passiveIDs, sendTestMail(t, e, ctx,
					"--subject", fmt.Sprintf("p-%02d", i),
					"--body", fmt.Sprintf("passive-body-%02d", i),
					"--kind", "status", "--notify", "passive",
				))
			case 1:
				wakeIDs = append(wakeIDs, sendTestMail(t, e, ctx,
					"--subject", fmt.Sprintf("w-%02d", i),
					"--body", fmt.Sprintf("wake-body-%02d", i),
					"--kind", "question", "--notify", "wake",
				))
			case 2:
				urgentIDs = append(urgentIDs, sendTestMail(t, e, ctx,
					"--subject", fmt.Sprintf("u-%02d", i),
					"--body", fmt.Sprintf("urgent-body-%02d", i),
					"--kind", "todo", "--priority", "urgent",
				))
			}
		}
		var out, errb bytes.Buffer
		code, err := e.ManagedMail(ctx, Location{Block: "block:claude-02"}, "drain",
			[]string{"--for-turn", "--limit", "18", "--json"}, strings.NewReader(""), &out, &errb)
		if err != nil || code != 0 {
			t.Fatalf("drain --for-turn: code=%d err=%v stderr=%s", code, err, errb.String())
		}
		peak := rq.peak.Load()
		if peak <= 1 || peak > drainReadConcurrency {
			t.Fatalf("peak concurrency = %d, want in (1, %d]", peak, drainReadConcurrency)
		}
		var resp struct {
			Drained   []map[string]any `json:"drained"`
			Passive   []map[string]any `json:"passive"`
			Count     int              `json:"count"`
			Remaining DrainRemaining   `json:"remaining"`
		}
		if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
			t.Fatalf("decode for-turn json: %v (%s)", err, out.String())
		}
		wantDrained := append(slices.Clone(urgentIDs), wakeIDs...)
		if resp.Count != 18 || len(resp.Drained) != len(wantDrained) || len(resp.Passive) != len(passiveIDs) {
			t.Fatalf("counts: count=%d drained=%d passive=%d", resp.Count, len(resp.Drained), len(resp.Passive))
		}
		for i, wantID := range wantDrained {
			if resp.Drained[i]["id"] != wantID {
				t.Fatalf("drained[%d].id = %v, want %s", i, resp.Drained[i]["id"], wantID)
			}
		}
		for i, wantID := range passiveIDs {
			if resp.Passive[i]["id"] != wantID {
				t.Fatalf("passive[%d].id = %v, want %s", i, resp.Passive[i]["id"], wantID)
			}
		}
		if resp.Remaining != (DrainRemaining{}) {
			t.Fatalf("remaining = %+v, want zero", resp.Remaining)
		}
	})
}

func TestManagedMailDrainLimitWithCode3Skips(t *testing.T) {
	for _, forTurn := range []bool{false, true} {
		name := "drain"
		if forTurn {
			name = "for_turn"
		}
		t.Run(name+"_strict_limit_no_overdrain", func(t *testing.T) {
			e, rq, ctx := newConcurrentDrainEnv(t, 5*time.Millisecond)
			ids := make([]string, 12)
			for i := range ids {
				ids[i] = sendTestMail(t, e, ctx, "--subject", fmt.Sprintf("m-%02d", i), "--body", fmt.Sprintf("b-%02d", i))
			}
			args := []string{"--limit", "5", "--json"}
			if forTurn {
				args = append([]string{"--for-turn"}, args...)
			}
			var out, errb bytes.Buffer
			code, err := e.ManagedMail(ctx, Location{Block: "block:claude-02"}, "drain", args, strings.NewReader(""), &out, &errb)
			if err != nil || code != 0 {
				t.Fatalf("drain: code=%d err=%v stderr=%s", code, err, errb.String())
			}
			if hits := rq.readHits.Load(); hits != 5 {
				t.Fatalf("readHits = %d, want 5 (must not over-drain)", hits)
			}
			var resp struct {
				Drained   []map[string]any `json:"drained"`
				Count     int              `json:"count"`
				Remaining DrainRemaining   `json:"remaining"`
			}
			if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if resp.Count != 5 || len(resp.Drained) != 5 {
				t.Fatalf("count=%d drained=%d, want 5", resp.Count, len(resp.Drained))
			}
			for i := range 5 {
				if resp.Drained[i]["id"] != ids[i] {
					t.Fatalf("drained[%d] = %v, want %s", i, resp.Drained[i]["id"], ids[i])
				}
			}
			if forTurn && resp.Remaining.Eligible != 7 {
				t.Fatalf("remaining = %+v, want Eligible=7", resp.Remaining)
			}
			unread, _ := amq.Unread(e.Paths.Root(), "claude-02")
			if len(unread) != 7 {
				t.Fatalf("unread = %d, want 7", len(unread))
			}
		})

		t.Run(name+"_code3_skips_trigger_followup_wave", func(t *testing.T) {
			e, rq, ctx := newConcurrentDrainEnv(t, 5*time.Millisecond)
			ids := make([]string, 12)
			for i := range ids {
				ids[i] = sendTestMail(t, e, ctx, "--subject", fmt.Sprintf("m-%02d", i), "--body", fmt.Sprintf("b-%02d", i))
			}
			// Simulate ids[1] and ids[3] disappearing right before amq read (exit 3).
			goneIDs := map[string]bool{ids[1]: true, ids[3]: true}
			rq.hook = func(_ context.Context, root, me, id string, _, _ io.Writer) (int, error, bool) {
				if goneIDs[id] {
					_ = os.Remove(filepath.Join(root, "agents", me, "inbox", "new", id+".md"))
					return 3, nil, true
				}
				return 0, nil, false
			}
			args := []string{"--limit", "5", "--json"}
			if forTurn {
				args = append([]string{"--for-turn"}, args...)
			}
			var out, errb bytes.Buffer
			code, err := e.ManagedMail(ctx, Location{Block: "block:claude-02"}, "drain", args, strings.NewReader(""), &out, &errb)
			if err != nil || code != 0 {
				t.Fatalf("drain: code=%d err=%v stderr=%s", code, err, errb.String())
			}
			// Wave 1 reads 5 (2 return code 3 -> 3 claimed), wave 2 reads 2 -> 5 claimed total.
			if hits := rq.readHits.Load(); hits != 7 {
				t.Fatalf("readHits = %d, want 7 (5 + 2 follow-up)", hits)
			}
			var resp struct {
				Drained   []map[string]any `json:"drained"`
				Count     int              `json:"count"`
				Remaining DrainRemaining   `json:"remaining"`
			}
			if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
				t.Fatalf("decode: %v", err)
			}
			wantIDs := []string{ids[0], ids[2], ids[4], ids[5], ids[6]}
			if resp.Count != len(wantIDs) || len(resp.Drained) != len(wantIDs) {
				t.Fatalf("count=%d drained=%d, want %d", resp.Count, len(resp.Drained), len(wantIDs))
			}
			for i, wantID := range wantIDs {
				if resp.Drained[i]["id"] != wantID {
					t.Fatalf("drained[%d] = %v, want %s", i, resp.Drained[i]["id"], wantID)
				}
			}
			if forTurn && resp.Remaining.Eligible != 5 {
				t.Fatalf("remaining = %+v, want Eligible=5", resp.Remaining)
			}
			unread, _ := amq.Unread(e.Paths.Root(), "claude-02")
			if len(unread) != 5 {
				t.Fatalf("unread = %d, want 5", len(unread))
			}
		})
	}
}

func TestManagedMailDrainPartialFailureReportsInFlightAndLowestError(t *testing.T) {
	for _, forTurn := range []bool{false, true} {
		name := "drain"
		if forTurn {
			name = "for_turn"
		}
		t.Run(name, func(t *testing.T) {
			e, rq, ctx := newConcurrentDrainEnv(t, 0)
			ids := make([]string, 16)
			for i := range ids {
				ids[i] = sendTestMail(t, e, ctx, "--subject", fmt.Sprintf("m-%02d", i), "--body", fmt.Sprintf("b-%02d", i))
			}
			// Coordinate the first 4 workers so ids[0], ids[1], ids[2], ids[3] are
			// all in-flight together: ids[2] fails with exit 7, ids[4] (if started)
			// fails with exit 9, while ids[3] finishes slightly later and succeeds.
			// Workers beyond the initial batch should stop once stop flag is set.
			inFlight := make(chan struct{}, 4)
			release := make(chan struct{})
			var releaseOnce sync.Once
			rq.hook = func(_ context.Context, _, _, id string, _, stderr io.Writer) (int, error, bool) {
				switch id {
				case ids[0], ids[1], ids[3]:
					inFlight <- struct{}{}
					<-release
					if id == ids[3] {
						time.Sleep(15 * time.Millisecond)
					}
					return 0, nil, false
				case ids[2]:
					inFlight <- struct{}{}
					// Wait until all 4 slots are active so ids[3] is guaranteed in-flight.
					for range 4 {
						<-inFlight
					}
					releaseOnce.Do(func() { close(release) })
					_, _ = stderr.Write([]byte("boom-2\n"))
					return 7, nil, true
				case ids[4]:
					<-release
					_, _ = stderr.Write([]byte("boom-4\n"))
					return 9, nil, true
				default:
					<-release
					time.Sleep(25 * time.Millisecond)
					return 0, nil, false
				}
			}

			args := []string{"--limit", "16", "--json"}
			if forTurn {
				args = append([]string{"--for-turn"}, args...)
			} else {
				args = append(args, "--include-body")
			}
			var out, errb bytes.Buffer
			code, err := e.ManagedMail(ctx, Location{Block: "block:claude-02"}, "drain", args, strings.NewReader(""), &out, &errb)
			if err == nil || code != 7 {
				t.Fatalf("partial failure: code=%d err=%v, want code=7 non-nil err", code, err)
			}
			if !strings.Contains(err.Error(), ids[2]) {
				t.Fatalf("err = %q, want mention of lowest-index failing id %s", err.Error(), ids[2])
			}
			if errb.String() != "boom-2\n" {
				t.Fatalf("stderr = %q, want %q", errb.String(), "boom-2\n")
			}
			if hits := rq.readHits.Load(); hits >= int64(len(ids)) {
				t.Fatalf("readHits = %d, expected stop flag to prevent reading all %d messages", hits, len(ids))
			}

			var resp struct {
				Drained   []map[string]any `json:"drained"`
				Count     int              `json:"count"`
				Remaining DrainRemaining   `json:"remaining"`
			}
			if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
				t.Fatalf("decode partial drain output: %v (%s)", err, out.String())
			}
			gotIDs := make([]string, len(resp.Drained))
			for i, item := range resp.Drained {
				gotIDs[i], _ = item["id"].(string)
			}
			// Must include ids[0], ids[1], and in-flight sibling ids[3] in ascending order,
			// and never include failed ids[2] or ids[4].
			for _, mustHave := range []string{ids[0], ids[1], ids[3]} {
				if !slices.Contains(gotIDs, mustHave) {
					t.Fatalf("drained IDs %v missing succeeded message %s", gotIDs, mustHave)
				}
			}
			for _, mustNotHave := range []string{ids[2], ids[4]} {
				if slices.Contains(gotIDs, mustNotHave) {
					t.Fatalf("drained IDs %v unexpectedly contains failed message %s", gotIDs, mustNotHave)
				}
			}
			// Verify strictly ascending order matching original ids slice.
			prevPos := -1
			for _, gid := range gotIDs {
				pos := slices.Index(ids, gid)
				if pos <= prevPos {
					t.Fatalf("drained IDs out of order: %v", gotIDs)
				}
				prevPos = pos
			}
			// Every message not in gotIDs must still be unread in inbox/new, and
			// in --for-turn mode remaining.Eligible must match that exact count.
			unread, _ := amq.Unread(e.Paths.Root(), "claude-02")
			if len(unread)+len(gotIDs) != len(ids) {
				t.Fatalf("conservation failed: unread=%d drained=%d total=%d", len(unread), len(gotIDs), len(ids))
			}
			if forTurn && resp.Remaining.Eligible != len(unread) {
				t.Fatalf("remaining.Eligible = %d, want %d (actual unread)", resp.Remaining.Eligible, len(unread))
			}
		})
	}
}

