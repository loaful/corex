package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// sendJSON is a managed send that returns the new message's id.
func sendJSON(t *testing.T, e Env, ctx context.Context, as core.Handle, args ...string) string {
	t.Helper()
	out, _, err := run(t, e, ctx, as, "send", append(args, "--json")...)
	if err != nil {
		t.Fatalf("send: %v %s", err, out)
	}
	var s amq.Sent
	if err := json.Unmarshal([]byte(out), &s); err != nil || s.ID == "" {
		t.Fatalf("send output %q", out)
	}
	return s.ID
}

// [F1] A managed drain consumes the ids the gate admitted and no other: a
// message that arrives after the gate stays unread, with no receipt.
func TestManagedMailDrainTakesOnlyAdmittedMail(t *testing.T) {
	e, ctx := managedWorld(t)
	needsAmq(t, e, "amq's read verb")
	first := sendJSON(t, e, ctx, "codex-01", "--to", "claude-02", "--subject", "s", "--body", "admitted")
	rec, _, _ := e.agentOf("claude-02")
	kept, err := e.admit(context.Background(), rec)
	if err != nil || len(kept) != 1 {
		t.Fatalf("admit %v %v", kept, err)
	}
	// Arrives between the gate and the consumption.
	if err := amq.Send(ctx, e.AMQ, e.Paths.Root(), "claude-09", "claude-02", "late", "cross-Epic, after the gate"); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	m := managed{e: e, rec: rec, root: e.Paths.Root(), stdout: &out, stderr: &out}
	drained, _, err := m.consume(ctx, kept, 20, true)
	if err != nil || len(drained) != 1 || drained[0]["id"] != first || drained[0]["body"] != "admitted\n" {
		t.Fatalf("drained %v %v", drained, err)
	}
	unread, _ := amq.Unread(e.Paths.Root(), "claude-02")
	if len(unread) != 1 {
		t.Fatalf("the late message was consumed: %v", unread)
	}
	receipts, _ := amq.Receipts(e.Paths.Root(), "claude-02")
	if len(receipts) != 1 || !strings.HasPrefix(receipts[0], first) {
		t.Fatalf("receipts %v", receipts)
	}
	// Through the command: mail arriving between its gate and its reads
	// stays unread.
	afterAdmit = func() {
		if err := amq.Send(ctx, e.AMQ, e.Paths.Root(), "claude-09", "claude-02", "later", "cross-Epic, inside the drain"); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(func() { afterAdmit = func() {} })
	sendJSON(t, e, ctx, "codex-01", "--to", "claude-02", "--subject", "s", "--body", "second")
	if out, _, err := run(t, e, ctx, "claude-02", "drain", "--json"); err != nil || strings.Contains(out, "later") || !strings.Contains(out, `"count": 1`) {
		t.Fatalf("drain with a late arrival: %v %s", err, out)
	}
	afterAdmit = func() {}
	// The earlier late one met this drain's gate; the one inside it waits.
	unread, _ = amq.Unread(e.Paths.Root(), "claude-02")
	if len(unread) != 1 {
		t.Fatalf("unread %v", unread)
	}
	if h, _ := amq.ReadHeader(e.Paths.Root(), "claude-02", amq.BoxUnread, unread[0]); h.Subject != "later" {
		t.Fatalf("left %q", h.Subject)
	}
	// The next managed drain judges them: quarantined, not drained.
	if out, _, err := run(t, e, ctx, "claude-02", "drain", "--json"); err != nil || strings.Contains(out, "late") || !strings.Contains(out, `"count": 0`) {
		t.Fatalf("second drain: %v %s", err, out)
	}
	if got := quarantined(t, e, "claude-02"); len(got) != 2 {
		t.Fatalf("quarantine %v", got)
	}
}

// [F1] Two managed drains of one agent never both report a message, and
// --limit bounds each.
func TestManagedMailConcurrentDrainsReportEachMessageOnce(t *testing.T) {
	e, ctx := managedWorld(t)
	needsAmq(t, e, "amq's read verb")
	const n = 6
	for i := 0; i < n; i++ {
		sendJSON(t, e, ctx, "codex-01", "--to", "claude-02", "--subject", "s", "--body", "b", "--kind", "todo", "--priority", "urgent")
	}
	var mu sync.Mutex
	seen := map[string]int{}
	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var out bytes.Buffer
			if _, err := e.ManagedMail(ctx, Location{Block: "block:claude-02"}, "drain", []string{"--json", "--limit", "0"}, nil, &out, &out); err != nil {
				t.Error(err)
				return
			}
			var doc struct {
				Drained []map[string]any `json:"drained"`
				Count   int              `json:"count"`
			}
			if err := json.Unmarshal(out.Bytes(), &doc); err != nil || doc.Count != len(doc.Drained) {
				t.Errorf("output %q", out.String())
				return
			}
			mu.Lock()
			defer mu.Unlock()
			for _, it := range doc.Drained {
				seen[it["id"].(string)]++
				if it["kind"] != "todo" || it["priority"] != "urgent" || it["moved_to_cur"] != true {
					t.Errorf("item fields %v", it)
				}
			}
		}()
	}
	wg.Wait()
	if len(seen) != n {
		t.Fatalf("drained %d distinct, want %d: %v", len(seen), n, seen)
	}
	for id, c := range seen {
		if c != 1 {
			t.Fatalf("%s reported %d times", id, c)
		}
	}
	for i := 0; i < 3; i++ {
		sendJSON(t, e, ctx, "codex-01", "--to", "claude-02", "--subject", "s", "--body", "b")
	}
	if out, _, err := run(t, e, ctx, "claude-02", "drain", "--json", "--limit", "2"); err != nil || !strings.Contains(out, `"count": 2`) {
		t.Fatalf("limit: %v %s", err, out)
	}
	if out, _, err := run(t, e, ctx, "claude-02", "drain", "--include-body"); err != nil || !strings.HasPrefix(out, "[AMQ] 1 new message(s) for claude-02") || !strings.Contains(out, "  Body:\nb\n") {
		t.Fatalf("text drain: %v %q", err, out)
	}
	if out, _, err := run(t, e, ctx, "claude-02", "drain"); err != nil || out != "" {
		t.Fatalf("empty drain: %v %q", err, out)
	}
}

// [F2] A cross-Epic message whose context is past 64 KiB is judged by its
// sender like any other, not passed through as unreadable; a corrupt one is
// quarantined, never drained.
func TestQuarantineReadsLongHeadersAndFailsClosed(t *testing.T) {
	e, ctx := managedWorld(t)
	pad, _ := json.Marshal(map[string]string{"pad": strings.Repeat("x", 70<<10)})
	if _, _, err := e.AMQ.Post(ctx, e.Paths.Root(), "send", "--me", "claude-09", "--to", "claude-02", "--subject", "big", "--body", "b", "--context", string(pad)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(amq.Inbox(e.Paths.Root(), "claude-02"), "corrupt.md"), []byte("---json\n{\"schema\":1,\"id\"\n---\nbody\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, _, err := run(t, e, ctx, "claude-02", "drain", "--json", "--include-body")
	if err != nil || !strings.Contains(out, `"count": 0`) {
		t.Fatalf("drain: %v %s", err, out)
	}
	got := quarantined(t, e, "claude-02")
	if got["corrupt"] != core.ReasonUnreadableHeader || len(got) != 2 {
		t.Fatalf("quarantine %v", got)
	}
	for id, reason := range got {
		if id != "corrupt" && reason != core.ReasonCrossEpic {
			t.Fatalf("%s: %s", id, reason)
		}
	}
	noReceipts(t, e, "claude-02")
}

// [F3] A send that delivered and then failed (its --wait-for timed out)
// keeps its provenance, so the generation fence still holds for it.
func TestQuarantineKeepsProvenanceOfASendThatTimedOut(t *testing.T) {
	e, ctx := managedWorld(t)
	_, _, err := run(t, e, ctx, "codex-01", "send", "--to", "claude-02", "--subject", "s", "--body", "b", "--wait-for", "drained", "--wait-timeout", "20ms")
	if err == nil {
		t.Fatal("the wait did not time out")
	}
	unread, _ := amq.Unread(e.Paths.Root(), "claude-02")
	if len(unread) != 1 {
		t.Fatalf("not delivered: %v", unread)
	}
	if _, ok, _ := e.Store.ProvenanceOf(unread[0], "", "", nil); !ok {
		t.Fatal("provenance dropped for a delivered message")
	}
	rec := moveThrough(t, e, "claude-02", "w", "session:b", "session:a")
	if kept, _ := e.admit(context.Background(), rec); len(kept) != 0 {
		t.Fatalf("fence lost: kept %v", kept)
	}
	if got := quarantined(t, e, "claude-02"); got[unread[0]] != core.ReasonFenced {
		t.Fatalf("quarantine %v", got)
	}
}

// [F3] amq delivers before it writes the outbox copy and reports the id: a
// send killed in between leaves neither, and its pending provenance must
// still vouch for the delivered copy.
func TestQuarantineKeepsPendingProvenanceWhenDeliveryIsUnknown(t *testing.T) {
	e, ctx := managedWorld(t)
	orig := e.AMQ
	e.AMQ = deliveredThenKilled{orig}
	if err := e.mailAs(ctx, "codex-01", "claude-02", "todo", "s", "b"); err == nil {
		t.Fatal("the send did not fail")
	}
	e.AMQ = orig
	hdr, err := amq.ReadHeader(e.Paths.Root(), "claude-02", amq.BoxUnread, "fault-1")
	if err != nil {
		t.Fatal(err)
	}
	var ac adapterContext
	hdr.ContextOf(store.ProvenanceContextKey, &ac)
	if p, ok, err := e.Store.ProvenanceOf("fault-1", ac.Token, "codex-01", hdr.To); err != nil || !ok || p.To[0].Generation != 0 {
		t.Fatalf("pending provenance %+v %v %v", p, ok, err)
	}
	rec := moveThrough(t, e, "claude-02", "w", "session:b", "session:a")
	if kept, _ := e.admit(context.Background(), rec); len(kept) != 0 {
		t.Fatalf("fence lost: kept %v", kept)
	}
}

// [F4] What an agent sent from a placement it has left is fenced from it,
// with provenance or without; what it sends after the move is its own.
func TestManagedMailFencesSentMailAfterAMove(t *testing.T) {
	e, ctx := managedWorld(t)
	needsAmq(t, e, "amq's thread verb")
	before := sendJSON(t, e, ctx, "claude-02", "--to", "codex-01", "--subject", "s", "--body", "sent in Epic a", "--thread", "t/a")
	raw, _, err := e.AMQ.Post(ctx, e.Paths.Root(), "send", "--me", "claude-02", "--to", "codex-01", "--subject", "raw", "--body", "raw in Epic a", "--thread", "t/a")
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	moveThrough(t, e, "claude-02", "w", "session:b")
	for _, id := range []string{before, raw.ID} {
		_, _, err := run(t, e, ctx, "claude-02", "read", "--id", id)
		f, ok := fault.As(err)
		if !errors.Is(err, ErrRefused) || !ok || f.Details["reason"] != core.ReasonFenced {
			t.Fatalf("read %s after the move: %v", id, err)
		}
	}
	if _, code, err := run(t, e, ctx, "claude-02", "thread", "--id", "t/a", "--include-body"); code != 3 || err == nil {
		t.Fatalf("thread after the move: %d %v", code, err)
	}
	put(t, e, seed{Handle: "pi-04", SessionID: "session:b"})
	if err := e.AMQ.EnsureMailbox(ctx, e.Paths.Root(), "pi-04"); err != nil {
		t.Fatal(err)
	}
	after := sendJSON(t, e, ctx, "claude-02", "--to", "pi-04", "--subject", "s", "--body", "sent in Epic b", "--thread", "t/b")
	if out, _, err := run(t, e, ctx, "claude-02", "thread", "--id", "t/b", "--include-body", "--json"); err != nil || !strings.Contains(out, after) || !strings.Contains(out, "sent in Epic b") {
		t.Fatalf("thread after: %v %s", err, out)
	}
}

// [F5][F6] A managed trace takes the id before amq's flags, and shows only
// evidence scoped to the caller: its own mailbox, the traced message's
// copies, and messages it may read; not a reference from another Epic, nor
// one in a peer's mailbox that the caller cannot read.
func TestManagedMailTraceShowsOnlyScopedEvidence(t *testing.T) {
	e, ctx := managedWorld(t)
	needsAmq(t, e, "amq's trace verb")
	put(t, e, seed{Handle: "pi-03", SessionID: "session:a"})
	// The fixture's codex mailbox is partial; amq trace scans every one.
	for _, h := range []string{"pi-03", "codex"} {
		if err := e.AMQ.EnsureMailbox(ctx, e.Paths.Root(), h); err != nil {
			t.Fatal(err)
		}
	}
	q := sendJSON(t, e, ctx, "codex-01", "--to", "claude-02", "--subject", "q", "--body", "?", "--kind", "question")
	mine := sendJSON(t, e, ctx, "claude-02", "--to", "codex-01", "--subject", "r1", "--body", "to you", "--refs", q)
	peer := sendJSON(t, e, ctx, "claude-02", "--to", "pi-03", "--subject", "r2", "--body", "to a peer", "--refs", q)
	other, _, err := e.AMQ.Post(ctx, e.Paths.Root(), "send", "--me", "claude-09", "--to", "claude-02", "--subject", "r3", "--body", "from Epic b", "--refs", q)
	if err != nil {
		t.Fatal(err)
	}
	out, code, err := run(t, e, ctx, "codex-01", "trace", q, "--json")
	if err != nil || code != 0 {
		t.Fatalf("trace --json: %d %v %s", code, err, out)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("not JSON: %v %s", err, out)
	}
	if !strings.Contains(out, mine) || !strings.Contains(out, "agents/claude-02/inbox/new/"+q) || !strings.Contains(out, "agents/codex-01/outbox/sent/"+q) {
		t.Fatalf("scoped evidence missing: %s", out)
	}
	for _, hidden := range []string{peer, other.ID, "claude-09", "pi-03"} {
		if strings.Contains(out, hidden) {
			t.Fatalf("trace shows %s: %s", hidden, out)
		}
	}
	text, code, err := run(t, e, ctx, "codex-01", "trace", q)
	if err != nil || code != 0 || !strings.HasPrefix(text, "Trace "+q) || strings.Contains(text, other.ID) {
		t.Fatalf("trace text: %d %v %s", code, err, text)
	}
}

// [F7] --context must be an object: null, a list, or a scalar is refused
// before anything is sent.
func TestManagedMailRefusesANonObjectContext(t *testing.T) {
	e, ctx := managedWorld(t)
	for _, c := range []string{"null", "[1]", "3", `"s"`} {
		if _, _, err := run(t, e, ctx, "claude-02", "send", "--to", "codex-01", "--body", "b", "--context", c); err == nil || !strings.Contains(err.Error(), "must be a JSON object") {
			t.Fatalf("--context %s: %v", c, err)
		}
	}
	if ids, _ := amq.Unread(e.Paths.Root(), "codex-01"); len(ids) != 0 {
		t.Fatalf("sent: %v", ids)
	}
}

// [F1] A kept message that a raw amq drain took between the gate and the
// read (it now lies in inbox/cur, where amq read still finds it) is not
// reported twice.
func TestManagedMailDrainSkipsWhatARawDrainTook(t *testing.T) {
	e, ctx := managedWorld(t)
	needsAmq(t, e, "amq's drain verb")
	id := sendJSON(t, e, ctx, "codex-01", "--to", "claude-02", "--subject", "s", "--body", "b")
	afterAdmit = func() {
		if _, err := e.AMQ.Run(ctx, nil, &bytes.Buffer{}, &bytes.Buffer{}, "drain", "--root", e.Paths.Root(), "--me", "claude-02"); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(func() { afterAdmit = func() {} })
	if out, _, err := run(t, e, ctx, "claude-02", "drain", "--json"); err != nil || strings.Contains(out, id) || !strings.Contains(out, `"count": 0`) {
		t.Fatalf("drain: %v %s", err, out)
	}
}

// [F1 re-review] A read that fails part way through a drain leaves the
// messages before it drained; the drain reports them before its error, so
// none is lost to the agent.
func TestManagedMailDrainReportsThePrefixBeforeAFailure(t *testing.T) {
	e, ctx := managedWorld(t)
	needsAmq(t, e, "amq's read verb")
	first := sendJSON(t, e, ctx, "codex-01", "--to", "claude-02", "--subject", "s", "--body", "first")
	// A header the gate can judge (a same-Epic sender) that amq read refuses:
	// it has no thread.
	bad := `---json
{"schema":1,"id":"zz-no-thread","from":"codex-01","to":["claude-02"],"subject":"s","created":"2026-11-12T00:00:00Z"}
---
body
`
	if err := os.WriteFile(filepath.Join(amq.Inbox(e.Paths.Root(), "claude-02"), "zz-no-thread.md"), []byte(bad), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, asJSON := range []bool{true, false} {
		args := []string{"--include-body"}
		if asJSON {
			args = append(args, "--json")
		}
		out, code, err := run(t, e, ctx, "claude-02", "drain", args...)
		if asJSON {
			if err == nil || code == 0 || !strings.Contains(out, first) || !strings.Contains(out, `"count": 1`) {
				t.Fatalf("partial drain: %d %v %s", code, err, out)
			}
			continue
		}
		// The first was reported already, and amq read dead-lettered the
		// failing one: nothing is left to report.
		if err != nil || code != 0 || out != "" {
			t.Fatalf("second drain: %d %v %q", code, err, out)
		}
	}
	receipts, _ := amq.Receipts(e.Paths.Root(), "claude-02")
	if !slices.ContainsFunc(receipts, func(r string) bool { return strings.HasPrefix(r, first+"__") }) {
		t.Fatalf("receipts %v", receipts)
	}
	if dlq, _ := amq.IDs(e.Paths.Root(), "claude-02", amq.BoxDLQNew); len(dlq) != 1 {
		t.Fatalf("the failing message is neither unread nor dead-lettered: %v", dlq)
	}
}

// mail drain --for-turn runs LockConsume + admit first (never bypassing the
// gateway), orders urgent -> other wake-eligible -> passive before --limit,
// returns full bodies for wake-eligible mail and <=160-char digests with
// `corex mail read --id <id>` pointers for passive mail, writes
// drained receipts for both, and reports exact admitted remaining counts.
func TestManagedMailDrainForTurnOrdersAndDigestsThroughGateway(t *testing.T) {
	e, ctx := managedWorld(t)
	needsAmq(t, e, "amq's read verb")

	longPassiveBody := "\x1b[31mPassive\x1b[0m line one\nline two " + strings.Repeat("abcdefghij", 20)
	p1 := sendJSON(t, e, ctx, "codex-01", "--to", "claude-02", "--subject", "p1", "--body", longPassiveBody, "--kind", "status", "--notify", "passive")
	time.Sleep(5 * time.Millisecond)
	w1 := sendJSON(t, e, ctx, "codex-01", "--to", "claude-02", "--subject", "w1", "--body", "wake body", "--kind", "question", "--notify", "wake")
	time.Sleep(5 * time.Millisecond)
	u1 := sendJSON(t, e, ctx, "codex-01", "--to", "claude-02", "--subject", "u1", "--body", "urgent body", "--kind", "todo", "--priority", "urgent")
	time.Sleep(5 * time.Millisecond)
	p2 := sendJSON(t, e, ctx, "codex-01", "--to", "claude-02", "--subject", "p2", "--body", "short passive", "--kind", "status", "--notify", "passive")

	// Cross-Epic raw mail must be quarantined before ordering and never counted
	// in drained, passive, or remaining.
	if err := amq.Send(ctx, e.AMQ, e.Paths.Root(), "claude-09", "claude-02", "other-epic", "secret"); err != nil {
		t.Fatal(err)
	}
	// Late cross-Epic mail arriving after admit must stay untouched until the next admit.
	afterAdmit = func() {
		if err := amq.Send(ctx, e.AMQ, e.Paths.Root(), "claude-09", "claude-02", "late-other-epic", "late"); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(func() { afterAdmit = func() {} })

	out, code, err := run(t, e, ctx, "claude-02", "drain", "--for-turn", "--limit", "2", "--json")
	afterAdmit = func() {}
	if err != nil || code != 0 {
		t.Fatalf("first for-turn drain: %d %v %s", code, err, out)
	}
	var batch1 struct {
		Drained   []map[string]any `json:"drained"`
		Passive   []map[string]any `json:"passive"`
		Count     int              `json:"count"`
		Remaining DrainRemaining   `json:"remaining"`
	}
	if err := json.Unmarshal([]byte(out), &batch1); err != nil {
		t.Fatalf("decode batch1: %v (%s)", err, out)
	}
	if batch1.Count != 2 || len(batch1.Drained) != 2 || len(batch1.Passive) != 0 {
		t.Fatalf("batch1 counts: %+v", batch1)
	}
	if batch1.Drained[0]["id"] != u1 || batch1.Drained[0]["body"] != "urgent body\n" {
		t.Fatalf("batch1[0] want urgent %s with full body, got %+v", u1, batch1.Drained[0])
	}
	if batch1.Drained[1]["id"] != w1 || batch1.Drained[1]["body"] != "wake body\n" {
		t.Fatalf("batch1[1] want wake %s with full body, got %+v", w1, batch1.Drained[1])
	}
	if batch1.Remaining != (DrainRemaining{Urgent: 0, Eligible: 0, Passive: 2}) {
		t.Fatalf("batch1 remaining: %+v, want {0 0 2}", batch1.Remaining)
	}
	if got := quarantined(t, e, "claude-02"); len(got) != 1 {
		t.Fatalf("first cross-Epic message not quarantined: %v", got)
	}

	// Second call: late cross-Epic mail is quarantined by admit, and p1 is
	// drained as a <=160-char passive digest with a gateway-safe read pointer.
	out, code, err = run(t, e, ctx, "claude-02", "drain", "--for-turn", "--limit", "1", "--json")
	if err != nil || code != 0 {
		t.Fatalf("second for-turn drain: %d %v %s", code, err, out)
	}
	var batch2 struct {
		Drained   []map[string]any `json:"drained"`
		Passive   []map[string]any `json:"passive"`
		Count     int              `json:"count"`
		Remaining DrainRemaining   `json:"remaining"`
	}
	if err := json.Unmarshal([]byte(out), &batch2); err != nil {
		t.Fatalf("decode batch2: %v (%s)", err, out)
	}
	if batch2.Count != 1 || len(batch2.Drained) != 0 || len(batch2.Passive) != 1 {
		t.Fatalf("batch2 counts: %+v", batch2)
	}
	d := batch2.Passive[0]
	preview, _ := d["preview"].(string)
	if d["id"] != p1 || d["truncated"] != true || d["read"] != "corex mail read --id "+p1 {
		t.Fatalf("passive digest fields: %+v", d)
	}
	if utf8.RuneCountInString(preview) > 160 || !strings.HasSuffix(preview, "…") || strings.Contains(preview, "\x1b") || strings.Contains(preview, "\n") {
		t.Fatalf("passive preview invalid (%d runes): %q", utf8.RuneCountInString(preview), preview)
	}
	if batch2.Remaining != (DrainRemaining{Urgent: 0, Eligible: 0, Passive: 1}) {
		t.Fatalf("batch2 remaining: %+v, want {0 0 1}", batch2.Remaining)
	}
	if got := quarantined(t, e, "claude-02"); len(got) != 2 {
		t.Fatalf("late cross-Epic message not quarantined: %v", got)
	}

	// Receipt emitted for passive message as well as wake/urgent ones.
	receipts, _ := amq.Receipts(e.Paths.Root(), "claude-02")
	for _, wantID := range []string{u1, w1, p1} {
		if !slices.ContainsFunc(receipts, func(r string) bool { return strings.HasPrefix(r, wantID+"__") }) {
			t.Errorf("missing drained receipt for %s in %v", wantID, receipts)
		}
	}

	// Third call in text mode drains p2 and prints digest + zero remaining counts.
	text, code, err := run(t, e, ctx, "claude-02", "drain", "--for-turn")
	if err != nil || code != 0 {
		t.Fatalf("third for-turn drain text: %d %v %q", code, err, text)
	}
	for _, want := range []string{"1 passive message(s)", "Preview: short passive", "Read: corex mail read --id " + p2, "[AMQ] Unread: 0 urgent, 0 other wake-eligible, 0 passive."} {
		if !strings.Contains(text, want) {
			t.Errorf("text output missing %q:\n%s", want, text)
		}
	}

	// Empty --for-turn text drain stays quiet.
	if empty, code, err := run(t, e, ctx, "claude-02", "drain", "--for-turn"); err != nil || code != 0 || empty != "" {
		t.Fatalf("empty for-turn text drain: code=%d err=%v out=%q", code, err, empty)
	}
}

// mail trace --follow exposes authorized recipients' delivery, receipt, and
// replies the caller may read, while hiding unauthorized peer/cross-Epic
// replies (resetting reply.status to "none" when none remain) and refusing an
// unauthorized --from override.
func TestManagedMailTraceFollowShowsScopedRecipientsAndHidesUnauthorizedReplies(t *testing.T) {
	e, ctx := managedWorld(t)
	needsAmq(t, e, "amq's trace --follow verb")
	put(t, e, seed{Handle: "pi-03", Role: "reviewer", SessionID: "session:a"})
	for _, h := range []string{"pi-03", "codex"} {
		if err := e.AMQ.EnsureMailbox(ctx, e.Paths.Root(), h); err != nil {
			t.Fatal(err)
		}
	}

	q := sendJSON(t, e, ctx, "codex-01", "--to", "claude-02,pi-03", "--thread", "t/follow", "--subject", "q", "--body", "check", "--kind", "question")
	// claude-02 drains q and replies to codex-01 (readable by codex-01).
	if _, code, err := run(t, e, ctx, "claude-02", "drain", "--json"); err != nil || code != 0 {
		t.Fatalf("claude-02 drain: %d %v", code, err)
	}
	mine := sendJSON(t, e, ctx, "claude-02", "--to", "codex-01", "--thread", "t/follow", "--subject", "Re: q", "--body", "ok", "--kind", "answer", "--refs", q)
	// pi-03 sends an answer referencing q to claude-02 (NOT readable by codex-01).
	hiddenPeerReply := sendJSON(t, e, ctx, "pi-03", "--to", "claude-02", "--thread", "t/follow", "--subject", "Re: q", "--body", "side-channel", "--kind", "answer", "--refs", q)
	// Cross-Epic raw reference from claude-09.
	crossEpicRef, _, err := e.AMQ.Post(ctx, e.Paths.Root(), "send", "--me", "claude-09", "--to", "claude-02", "--subject", "x", "--body", "other", "--refs", q)
	if err != nil {
		t.Fatal(err)
	}

	out, code, err := run(t, e, ctx, "codex-01", "trace", q, "--follow", "--json")
	if err != nil || code != 0 {
		t.Fatalf("trace --follow --json: %d %v %s", code, err, out)
	}
	for _, hidden := range []string{hiddenPeerReply, crossEpicRef.ID, "claude-09"} {
		if strings.Contains(out, hidden) {
			t.Fatalf("trace --follow leaked %s:\n%s", hidden, out)
		}
	}
	var doc struct {
		Follow struct {
			Status     string `json:"status"`
			Recipients []struct {
				Handle   string `json:"handle"`
				Delivery string `json:"delivery"`
				Receipt  string `json:"receipt"`
				Reply    struct {
					Status  string `json:"status"`
					Replies []struct {
						ID string `json:"id"`
					} `json:"replies"`
				} `json:"reply"`
			} `json:"recipients"`
		} `json:"follow"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("decode trace --follow: %v\n%s", err, out)
	}
	if len(doc.Follow.Recipients) != 2 {
		t.Fatalf("follow recipients count=%d, want 2: %s", len(doc.Follow.Recipients), out)
	}
	byHandle := map[string]int{}
	for i, r := range doc.Follow.Recipients {
		byHandle[r.Handle] = i
	}
	c2 := doc.Follow.Recipients[byHandle["claude-02"]]
	if c2.Delivery != "cur" || c2.Receipt != "drained" || c2.Reply.Status != "replied" || len(c2.Reply.Replies) != 1 || c2.Reply.Replies[0].ID != mine {
		t.Fatalf("claude-02 follow entry: %+v", c2)
	}
	p3 := doc.Follow.Recipients[byHandle["pi-03"]]
	if p3.Delivery != "new" || p3.Receipt != "none" || p3.Reply.Status != "none" || len(p3.Reply.Replies) != 0 {
		t.Fatalf("pi-03 follow entry leaked hidden reply or status: %+v", p3)
	}

	text, code, err := run(t, e, ctx, "codex-01", "trace", q, "--follow")
	if err != nil || code != 0 || !strings.Contains(text, "follow       claude-02: delivery cur, receipt drained, replies 1") {
		t.Fatalf("trace --follow text: %d %v\n%s", code, err, text)
	}
	if strings.Contains(text, hiddenPeerReply) || strings.Contains(text, "claude-09") {
		t.Fatalf("trace --follow text leaked hidden info:\n%s", text)
	}

	// Unauthorized --from override is refused before running amq trace.
	if _, _, err := run(t, e, ctx, "claude-02", "trace", q, "--follow", "--from", "claude-09"); !errors.Is(err, ErrRefused) {
		t.Fatalf("trace --follow --from claude-09: err=%v, want ErrRefused", err)
	}
}

// On a raw multicast naming both a same-Epic recipient and a cross-Epic handle,
// mail trace --follow never leaks the cross-Epic recipient's delivery, receipt,
// or aggregate follow.status when the cross-Epic copy changes or disappears.
func TestManagedMailTraceFollowHidesCrossEpicRecipientOnRawMulticast(t *testing.T) {
	e, ctx := managedWorld(t)
	needsAmq(t, e, "amq's trace --follow verb")

	raw, _, err := e.AMQ.Post(ctx, e.Paths.Root(), "send", "--me", "codex-01", "--to", "claude-02,claude-09", "--thread", "t/raw", "--subject", "s", "--body", "b")
	if err != nil {
		t.Fatal(err)
	}
	traceFollow := func() (map[string]any, string) {
		t.Helper()
		out, code, err := run(t, e, ctx, "claude-02", "trace", raw.ID, "--follow", "--json")
		if err != nil || code != 0 {
			t.Fatalf("claude-02 trace --follow: %d %v %s", code, err, out)
		}
		var doc struct {
			Legs   map[string]map[string]any `json:"legs"`
			Follow map[string]any            `json:"follow"`
		}
		if err := json.Unmarshal([]byte(out), &doc); err != nil {
			t.Fatalf("decode: %v\n%s", err, out)
		}
		for _, legName := range []string{"delivery", "message", "receipts", "dlq"} {
			b, _ := json.Marshal(doc.Legs[legName])
			if strings.Contains(string(b), "agents/claude-09/") {
				t.Errorf("leg %s leaked cross-Epic mailbox path: %s", legName, b)
			}
		}
		fb, _ := json.Marshal(doc.Follow)
		return doc.Follow, string(fb)
	}

	beforeFollow, beforeJSON := traceFollow()
	if beforeFollow["status"] != "found" {
		t.Fatalf("before deleting cross-Epic copy: follow.status = %v, want found (%s)", beforeFollow["status"], beforeJSON)
	}
	rs, _ := beforeFollow["recipients"].([]any)
	if len(rs) != 1 || rs[0].(map[string]any)["handle"] != "claude-02" {
		t.Fatalf("follow recipients leaked cross-Epic handle: %+v", rs)
	}

	// Mutating only the unauthorized cross-Epic recipient's mailbox changes raw
	// amq's aggregate follow.status from "found" to "partial"; the managed
	// filtered follow block must remain identical ("found").
	if err := os.Remove(filepath.Join(amq.Inbox(e.Paths.Root(), "claude-09"), raw.ID+".md")); err != nil {
		t.Fatalf("remove cross-Epic copy: %v", err)
	}
	afterFollow, afterJSON := traceFollow()
	if afterFollow["status"] != "found" {
		t.Fatalf("after deleting cross-Epic copy: follow.status = %v, want found (%s)", afterFollow["status"], afterJSON)
	}
	if beforeJSON != afterJSON {
		t.Fatalf("deleting cross-Epic copy changed claude-02's follow output:\nbefore: %s\nafter:  %s", beforeJSON, afterJSON)
	}
}

// traceScope.filterFollow drops external-root searched entries, cross-root
// recipients, foreign destinations, and extra diagnostic keys fail-closed,
// and derives follow.status and follow.scope solely from kept local evidence.
func TestTraceScopeFollowDropsCrossRootEntries(t *testing.T) {
	e, _ := managedWorld(t)
	rec, _, _ := e.agentOf("codex-01")
	m := managed{e: e, rec: rec, root: e.Paths.Root()}
	scope := traceScope{
		m: m,
		traced: located{
			id: "m-1",
			header: amq.Header{
				ID:   "m-1",
				From: "codex-01",
				To:   []string{"claude-02"},
			},
		},
	}
	raw := map[string]any{
		"message_id": "m-1",
		"status":     "found",
		"follow": map[string]any{
			"message_id": "m-1",
			"scope":      "peers",
			"status":     "partial",
			"detail":     "secret peer root diagnostic",
			"searched": []any{
				map[string]any{"root": e.Paths.Root(), "session": "", "status": "read", "error": "ignore-me"},
				map[string]any{"root": "/tmp/foreign-project/.agent-mail", "session": "other", "status": "unreadable"},
			},
			"recipients": []any{
				map[string]any{
					"handle": "claude-02", "root": e.Paths.Root(), "delivery": "cur", "receipt": "drained",
					"reply": map[string]any{
						"status":      "replied",
						"destination": map[string]any{"root": "/tmp/foreign-project/.agent-mail", "handle": "claude-09"},
						"replies":     []any{map[string]any{"id": "unreadable-reply", "from": "claude-02"}},
					},
				},
				map[string]any{"handle": "claude-02", "root": "/tmp/foreign-project/.agent-mail", "delivery": "not_found", "receipt": "none"},
				map[string]any{"handle": "claude-09", "root": e.Paths.Root(), "delivery": "not_found", "receipt": "none"},
			},
		},
	}
	filtered := scope.filter(raw).(map[string]any)
	got, _ := json.Marshal(filtered)
	s := string(got)
	for _, hidden := range []string{"foreign-project", "secret peer root", "ignore-me", "claude-09", "unreadable-reply", `"peers"`} {
		if strings.Contains(s, hidden) {
			t.Fatalf("filterFollow leaked %q: %s", hidden, s)
		}
	}
	follow := filtered["follow"].(map[string]any)
	if follow["scope"] != "project" || follow["status"] != "found" {
		t.Fatalf("follow scope/status not derived from kept local recipients: %+v", follow)
	}
	if !strings.Contains(s, `"status":"none"`) || !strings.Contains(s, `"handle":"claude-02"`) {
		t.Fatalf("filterFollow dropped valid recipient or kept replied status: %s", s)
	}

	// Zero visible recipients => follow.status = "not_found" even when raw says "found".
	emptyRaw := map[string]any{
		"message_id": "m-1",
		"follow": map[string]any{
			"message_id": "m-1",
			"scope":      "project",
			"status":     "found",
			"recipients": []any{
				map[string]any{"handle": "claude-09", "root": e.Paths.Root(), "delivery": "new", "receipt": "none"},
			},
		},
	}
	emptyFollow := scope.filter(emptyRaw).(map[string]any)["follow"].(map[string]any)
	if emptyFollow["status"] != "not_found" {
		t.Fatalf("zero visible recipients follow.status = %v, want not_found", emptyFollow["status"])
	}

	// Reply sourced from a foreign destination root drops replies, delivery, and receipt
	// even if the reply message ID would otherwise be readable locally.
	replyID := sendJSON(t, e, context.Background(), "claude-02", "--to", "codex-01", "--subject", "r", "--body", "ok")
	foreignDestRaw := map[string]any{
		"message_id": "m-1",
		"follow": map[string]any{
			"message_id": "m-1",
			"scope":      "project",
			"status":     "found",
			"searched":   []any{map[string]any{"root": e.Paths.Root(), "session": "", "status": "read"}},
			"recipients": []any{
				map[string]any{
					"handle": "claude-02", "root": e.Paths.Root(), "delivery": "cur", "receipt": "drained",
					"reply": map[string]any{
						"status":      "replied",
						"destination": map[string]any{"root": "/tmp/foreign-project/.agent-mail", "handle": "codex-01"},
						"replies": []any{
							map[string]any{"id": replyID, "from": "claude-02", "delivery": "new", "receipt": "none"},
						},
					},
				},
			},
		},
	}
	fdOut, _ := json.Marshal(scope.filter(foreignDestRaw))
	if strings.Contains(string(fdOut), replyID) || strings.Contains(string(fdOut), "foreign-project") || !strings.Contains(string(fdOut), `"status":"none"`) {
		t.Fatalf("foreign destination reply leaked: %s", fdOut)
	}
}

// Creating or mutating a copy of a traced message in a registered sibling AMQ
// session root never changes managed `mail trace --follow` output: local-miss
// rows normalize identically whether a sibling root holds a copy or not, and
// local hits stay "found" without exposing the sibling root.
func TestManagedMailTraceFollowInvariantToSiblingSessionRoot(t *testing.T) {
	e, ctx := managedWorld(t)
	needsAmq(t, e, "amq session create and trace --follow")

	// Register a sibling AMQ session root under the adapter's root.
	var sOut, sErr bytes.Buffer
	if code, err := e.AMQ.Run(ctx, nil, &sOut, &sErr, "session", "create", "s2", "--root", e.Paths.Root()); err != nil || code != 0 {
		t.Fatalf("amq session create s2: code=%d err=%v stderr=%s", code, err, sErr.String())
	}
	siblingRoot := filepath.Join(e.Paths.Root(), "s2")
	if err := e.AMQ.EnsureMailbox(ctx, siblingRoot, "claude-02"); err != nil {
		t.Fatalf("sibling mailbox: %v", err)
	}

	id := sendJSON(t, e, ctx, "codex-01", "--to", "claude-02", "--subject", "s", "--body", "b")
	localCopy := filepath.Join(amq.Inbox(e.Paths.Root(), "claude-02"), id+".md")
	saved, err := os.ReadFile(localCopy)
	if err != nil {
		t.Fatalf("read local copy: %v", err)
	}
	if err := os.Remove(localCopy); err != nil {
		t.Fatalf("remove local copy: %v", err)
	}

	traceFollowJSON := func() (map[string]any, string) {
		t.Helper()
		out, code, err := run(t, e, ctx, "codex-01", "trace", id, "--follow", "--json")
		if err != nil || code != 0 {
			t.Fatalf("trace --follow: %d %v %s", code, err, out)
		}
		var doc struct {
			Follow map[string]any `json:"follow"`
		}
		if err := json.Unmarshal([]byte(out), &doc); err != nil {
			t.Fatalf("decode: %v\n%s", err, out)
		}
		b, _ := json.Marshal(doc.Follow)
		return doc.Follow, string(b)
	}

	// Case 1: neither root holds claude-02's copy.
	missBefore, missBeforeJSON := traceFollowJSON()
	if missBefore["status"] != "not_found" {
		t.Fatalf("before sibling copy: status=%v, want not_found (%s)", missBefore["status"], missBeforeJSON)
	}
	if rs, _ := missBefore["recipients"].([]any); len(rs) != 1 || rs[0].(map[string]any)["handle"] != "claude-02" || rs[0].(map[string]any)["delivery"] != "not_found" {
		t.Fatalf("before sibling copy: recipients=%+v", rs)
	}

	// Case 2: only the registered sibling session root holds claude-02's copy.
	siblingCopy := filepath.Join(amq.Inbox(siblingRoot, "claude-02"), id+".md")
	if err := os.WriteFile(siblingCopy, saved, 0o600); err != nil {
		t.Fatalf("write sibling copy: %v", err)
	}
	_, missAfterJSON := traceFollowJSON()
	if missBeforeJSON != missAfterJSON {
		t.Fatalf("sibling session copy changed managed trace --follow output:\nbefore: %s\nafter:  %s", missBeforeJSON, missAfterJSON)
	}
	if strings.Contains(missAfterJSON, "s2") {
		t.Fatalf("managed trace --follow leaked sibling session: %s", missAfterJSON)
	}

	// Case 3: both local and sibling roots hold claude-02's copy -> local "found" only.
	if err := os.WriteFile(localCopy, saved, 0o600); err != nil {
		t.Fatalf("restore local copy: %v", err)
	}
	hitFollow, hitJSON := traceFollowJSON()
	if hitFollow["status"] != "found" || strings.Contains(hitJSON, "/s2") {
		t.Fatalf("local+sibling copy follow = %s, want status=found with no sibling root", hitJSON)
	}
	if rs, _ := hitFollow["recipients"].([]any); len(rs) != 1 || rs[0].(map[string]any)["delivery"] != "new" {
		t.Fatalf("local+sibling recipients = %+v", rs)
	}
}

// [F2 re-review] amq trace scans the whole root, and its diagnostic text can
// name another Epic's mail (a parse error for a file in its inbox): a managed
// trace withholds that text along with the evidence.
func TestManagedMailTraceWithholdsDiagnosticsAboutOtherMail(t *testing.T) {
	e, ctx := managedWorld(t)
	needsAmq(t, e, "amq's trace verb")
	if err := e.AMQ.EnsureMailbox(ctx, e.Paths.Root(), "codex"); err != nil {
		t.Fatal(err)
	}
	q := sendJSON(t, e, ctx, "codex-01", "--to", "claude-02", "--subject", "q", "--body", "?")
	if err := os.WriteFile(filepath.Join(amq.Inbox(e.Paths.Root(), "claude-09"), "other-epic-secret-id.md"), []byte("not a message"), 0o600); err != nil {
		t.Fatal(err)
	}
	var raw bytes.Buffer
	if _, err := e.AMQ.Run(ctx, nil, &raw, &raw, "trace", q, "--root", e.Paths.Root(), "--json"); err != nil || !strings.Contains(raw.String(), "other-epic-secret-id") {
		t.Fatalf("the fault did not take: amq trace does not name the file: %v %s", err, raw.String())
	}
	for _, args := range [][]string{{q, "--json"}, {q}, {q, "--follow", "--json"}} {
		out, code, err := run(t, e, ctx, "codex-01", "trace", args...)
		if err != nil || code != 0 {
			t.Fatalf("trace %v: %d %v %s", args, code, err, out)
		}
		for _, hidden := range []string{"other-epic-secret-id", "claude-09"} {
			if strings.Contains(out, hidden) {
				t.Fatalf("trace %v shows %s: %s", args, hidden, out)
			}
		}
		if args[len(args)-1] == "--json" && !strings.Contains(out, "agents/codex-01/outbox/sent/"+q) {
			t.Fatalf("trace %v lost scoped evidence: %s", args, out)
		}
	}
}

// deliveredThenKilled is a Queue whose send is killed after it delivered the
// message (fault-1) and before it wrote the outbox copy or reported the id.
type deliveredThenKilled struct{ Queue }

func (q deliveredThenKilled) Post(_ context.Context, root, verb string, args ...string) (amq.Sent, []byte, error) {
	flag := map[string]string{}
	for i := 0; i < len(args); i++ {
		if !strings.HasPrefix(args[i], "--") {
			continue
		}
		if k, v, ok := strings.Cut(args[i], "="); ok {
			flag[k] = v
		} else if i+1 < len(args) {
			flag[args[i]] = args[i+1]
			i++
		}
	}
	to, me, ctxJSON := flag["--to"], flag["--me"], flag["--context"]
	if ctxJSON == "" {
		ctxJSON = "{}"
	}
	subject := strings.TrimSpace(flag["--subject"])
	if subject == "" {
		subject = "s"
	}
	thread := strings.TrimSpace(flag["--thread"])
	if thread == "" {
		thread = amq.P2PThread(me, []string{to})
	}
	body, hasBody := flag["--body"]
	if !hasBody {
		body = "body"
	}
	if body != "" && !strings.HasSuffix(body, "\n") {
		body += "\n"
	}
	hdrJSON, err := json.Marshal(map[string]any{
		"schema":  1,
		"id":      "fault-1",
		"from":    me,
		"to":      []string{to},
		"thread":  thread,
		"subject": subject,
		"created": "2026-11-12T00:00:00Z",
		"context": json.RawMessage(ctxJSON),
	})
	if err != nil {
		return amq.Sent{}, nil, err
	}
	file := "---json\n" + string(hdrJSON) + "\n---\n" + body
	dir := filepath.Join(root, "agents", to, "inbox", "new")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return amq.Sent{}, nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, "fault-1.md"), []byte(file), 0o600); err != nil {
		return amq.Sent{}, nil, err
	}
	return amq.Sent{}, []byte("killed after delivery"), fmt.Errorf("amq %s: killed after delivery", verb)
}
