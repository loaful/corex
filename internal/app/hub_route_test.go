package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// managedSend runs `mail send`/`mail reply` as the agent in block, with
// --json, and decodes what it printed.
func managedSend(t *testing.T, e Env, block, verb string, args ...string) (map[string]any, error) {
	t.Helper()
	var out, errOut strings.Builder
	_, err := e.ManagedMail(context.Background(), Location{Block: block}, verb, append(args, "--json"), nil, &out, &errOut)
	if err != nil {
		return nil, err
	}
	var v map[string]any
	if jerr := json.Unmarshal([]byte(out.String()), &v); jerr != nil {
		t.Fatalf("%s output %q: %v", verb, out.String(), jerr)
	}
	return v, nil
}

// routeWorld is a Hub with personal agents claude-01, claude-02, and
// claude-03 in sessions of their own, which mail each other as peers.
func routeWorld(t *testing.T) Env {
	t.Helper()
	e := realAmqEnv(t, &fakeTerm{})
	key := core.NewHubKey(fakeServer, "/hub")
	old := time.Now().Add(-time.Hour)
	for _, h := range []core.Handle{"claude-01", "claude-02", "claude-03"} {
		session := "session:" + string(h)
		put(t, e, seed{Handle: h, Kind: core.Claude, Role: core.PersonalRole, SessionID: session, AdoptedAt: old})
		putHub(t, e, session, key)
	}
	for _, h := range []string{"claude-01", "claude-02", "claude-03"} {
		if err := e.AMQ.EnsureMailbox(context.Background(), e.Paths.Root(), h); err != nil {
			t.Fatal(err)
		}
	}
	return e
}

// hub notify rings one live personal agent of the Hub: the one the user
// spoke to last (ties to the first handle), the one --personal names, and
// on a replay the one it rang first; with none live it says so, starting
// nothing.
func TestHubNotifyMostRecent(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e, term := notifyWorld(t, root, root, root)
	now := time.Now()
	e.Now = func() time.Time { return now }
	key := core.NewHubKey(fakeServer, root)
	for _, h := range []string{"claude-01", "codex-02", "codex-03"} {
		putHub(t, e, "session:"+h, key)
		s := seedOf(recordNamed(t, e, core.Handle(h)))
		s.AdoptedAt = now.Add(-time.Hour)
		put(t, e, s)
	}
	if res, err := notify(t, e, NotifyRequest{Ref: "inbox:1", EventID: "ev-tie", Hub: root}); err != nil || res.To != "claude-01" {
		t.Fatalf("a tie: %+v %v", res, err)
	}
	e.touchActivity(context.Background(), recordNamed(t, e, "codex-03"))
	for _, c := range []struct {
		r    NotifyRequest
		want core.Handle
	}{
		{NotifyRequest{Ref: "inbox:2", EventID: "ev-2"}, "codex-03"},
		{NotifyRequest{Ref: "inbox:3", EventID: "ev-3", Hub: root}, "codex-03"},
		{NotifyRequest{Ref: "inbox:4", EventID: "ev-4", Personal: "codex-02"}, "codex-02"},
	} {
		if res, err := notify(t, e, c.r); err != nil || res.Status != NotifyNotified || res.To != c.want {
			t.Errorf("%+v: %+v %v", c.r, res, err)
		}
	}
	leave(t, e, "codex-03")
	if res, err := notify(t, e, NotifyRequest{Ref: "inbox:2", EventID: "ev-2"}); err != nil || !res.Deduped || res.To != "codex-03" {
		t.Errorf("a replay: %+v %v", res, err)
	}
	leave(t, e, "claude-01")
	leave(t, e, "codex-02")
	if res, err := notify(t, e, NotifyRequest{Ref: "inbox:5", EventID: "ev-5", Hub: root}); err != nil || res.Status != NotifyNoLivePersonal {
		t.Errorf("none live: %+v %v", res, err)
	}
	noLaunches(t, term)
}

// promoteDueFollowUps retires any background waker repairWakers started for
// handle, then runs real amq wake briefly in --inject-mode none (via e.AMQ.Run
// so inherited AMQ session pins are stripped) until handle's inbox/new holds
// at least want messages.
func promoteDueFollowUps(t *testing.T, e Env, handle string, want int) {
	t.Helper()
	_, _ = e.AMQ.RetireHandle(context.Background(), e.Paths.Root(), handle)
	wctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	done := make(chan struct{})
	var wOut, wErr bytes.Buffer
	go func() {
		defer close(done)
		_, _ = e.AMQ.Run(wctx, nil, &wOut, &wErr, "wake", "--root", e.Paths.Root(), "--me", handle, "--inject-mode", "none", "--debounce", "20ms")
	}()
	stop := func() {
		cancel()
		<-done
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		ids, _ := amq.Unread(e.Paths.Root(), handle)
		if len(ids) >= want {
			stop()
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	stop()
	ids, _ := amq.Unread(e.Paths.Root(), handle)
	t.Fatalf("amq wake did not promote %d due follow-ups for %s (got %v; stderr=%q)", want, handle, ids, wErr.String())
}

// Real AMQ follow-up and news-within notices promoted for two personal peers
// of one Hub are admitted by the arrival gate (via send-time reminder provenance)
// while raw unverified self-mail stays quarantined as unverified_sender and
// reminders from an earlier placement stay fenced after a session move.
func TestPersonalPeersFollowUpAndNewsNoticesAdmittedWhileRawQuarantined(t *testing.T) {
	e := routeWorld(t)
	needsAmq(t, e, "amq follow-up/news-within promotion")
	ctx := context.Background()

	// Personal -> its peer with both timers (passive notices). Promote before
	// the peer sends anything back so amq does not treat the peer's message
	// as an answer that cancels claude-02's timers.
	if _, err := managedSend(t, e, "block:claude-02", "send", "--to", "claude-03", "--kind", "question",
		"--subject", "status?", "--body", "checking in", "--follow-up", "1ms", "--news-within", "1ms", "--reminder-notify", "passive"); err != nil {
		t.Fatalf("personal send with reminders: %v", err)
	}
	time.Sleep(25 * time.Millisecond)
	promoteDueFollowUps(t, e, "claude-02", 2)

	// Inject raw unverified self-mail for personal: must still be quarantined.
	rawPersonal, _, err := e.AMQ.Post(ctx, e.Paths.Root(), "send", "--me", "claude-02", "--to", "claude-02", "--allow-self", "--subject", "forged", "--body", "spoof")
	if err != nil {
		t.Fatalf("raw self personal: %v", err)
	}

	// Personal drains with --for-turn: both passive reminders admitted as passive digests; raw self quarantined.
	var pOut, pErr bytes.Buffer
	if code, err := e.ManagedMail(ctx, Location{Block: "block:claude-02"}, "drain", []string{"--for-turn", "--json"}, nil, &pOut, &pErr); err != nil || code != 0 {
		t.Fatalf("personal drain --for-turn: %d %v %s", code, err, pErr.String())
	}
	var pDoc struct {
		Drained []map[string]any `json:"drained"`
		Passive []map[string]any `json:"passive"`
		Count   int              `json:"count"`
	}
	if err := json.Unmarshal(pOut.Bytes(), &pDoc); err != nil {
		t.Fatalf("decode personal drain: %v (%s)", err, pOut.String())
	}
	if pDoc.Count != 2 || len(pDoc.Passive) != 2 || len(pDoc.Drained) != 0 {
		t.Fatalf("personal reminders not admitted as 2 passive digests: %+v", pDoc)
	}
	if q := quarantined(t, e, "claude-02"); len(q) != 1 || q[rawPersonal.ID] != core.ReasonUnverified {
		t.Fatalf("personal quarantine = %v, want only %s:%s", q, rawPersonal.ID, core.ReasonUnverified)
	}

	// Drain the peer's inbox first, then send peer -> claude-02 with both
	// timers (wake notices) and promote without claude-02 replying.
	{
		var out, errb bytes.Buffer
		if code, err := e.ManagedMail(ctx, Location{Block: "block:claude-03"}, "drain", []string{"--json"}, nil, &out, &errb); err != nil || code != 0 {
			t.Fatalf("initial peer drain: %d %v %s", code, err, errb.String())
		}
	}
	if _, err := managedSend(t, e, "block:claude-03", "send", "--to", "claude-02", "--kind", "status",
		"--thread", "t/peer-reminder", "--subject", "update", "--body", "need reply", "--follow-up", "1ms", "--news-within", "1ms", "--reminder-notify", "wake"); err != nil {
		t.Fatalf("peer send with reminders: %v", err)
	}
	time.Sleep(25 * time.Millisecond)
	promoteDueFollowUps(t, e, "claude-03", 2)

	rawPeer, _, err := e.AMQ.Post(ctx, e.Paths.Root(), "send", "--me", "claude-03", "--to", "claude-03", "--allow-self", "--subject", "forged", "--body", "spoof")
	if err != nil {
		t.Fatalf("raw self peer: %v", err)
	}

	// The peer drains with --for-turn: both wake reminders admitted; raw self quarantined.
	var peerOut, peerErr bytes.Buffer
	if code, err := e.ManagedMail(ctx, Location{Block: "block:claude-03"}, "drain", []string{"--for-turn", "--json"}, nil, &peerOut, &peerErr); err != nil || code != 0 {
		t.Fatalf("peer drain --for-turn: %d %v %s", code, err, peerErr.String())
	}
	var peerDoc struct {
		Drained []map[string]any `json:"drained"`
		Passive []map[string]any `json:"passive"`
		Count   int              `json:"count"`
	}
	if err := json.Unmarshal(peerOut.Bytes(), &peerDoc); err != nil {
		t.Fatalf("decode peer drain: %v (%s)", err, peerOut.String())
	}
	if peerDoc.Count != 2 || len(peerDoc.Drained) != 2 || len(peerDoc.Passive) != 0 {
		t.Fatalf("peer reminders not admitted as 2 wake messages: %+v", peerDoc)
	}
	if q := quarantined(t, e, "claude-03"); len(q) != 1 || q[rawPeer.ID] != core.ReasonUnverified {
		t.Fatalf("peer quarantine = %v, want only %s:%s", q, rawPeer.ID, core.ReasonUnverified)
	}

	// Generation fence: a reminder armed before a session move is fenced after the move.
	{
		var out, errb bytes.Buffer
		if code, err := e.ManagedMail(ctx, Location{Block: "block:claude-02"}, "drain", []string{"--json"}, nil, &out, &errb); err != nil || code != 0 {
			t.Fatalf("drain claude-02 before move: %d %v %s", code, err, errb.String())
		}
	}
	if _, err := managedSend(t, e, "block:claude-02", "send", "--to", "claude-03", "--kind", "question",
		"--thread", "t/before-move", "--subject", "before-move", "--body", "b", "--follow-up", "1ms"); err != nil {
		t.Fatalf("send before move: %v", err)
	}
	moved := moveThrough(t, e, "claude-02", "w", "session:other")
	time.Sleep(25 * time.Millisecond)
	promoteDueFollowUps(t, e, "claude-02", 1)
	kept, err := e.admit(ctx, moved)
	if err != nil || len(kept) != 0 {
		t.Fatalf("reminder from prior placement was not fenced: kept=%v err=%v", kept, err)
	}
	qAfter := quarantined(t, e, "claude-02")
	foundFenced := false
	for _, reason := range qAfter {
		if reason == core.ReasonFenced {
			foundFenced = true
		}
	}
	if !foundFenced {
		t.Fatalf("expected fenced reminder in quarantine, got %v", qAfter)
	}
}

// Consultants cannot receive self-mail under core.CanExchange, so arming
// --follow-up or --news-within is refused up front on both send and preview.
func TestConsultantRefusedFollowUpAndNewsWithin(t *testing.T) {
	e := routeWorld(t)
	ctx := context.Background()
	key := core.NewHubKey(fakeServer, "/hub")
	put(t, e, seed{Handle: "codex-09", Kind: core.Codex, Role: core.ConsultantRole, SessionID: "session:claude-02"})
	if err := e.AMQ.EnsureMailbox(ctx, e.Paths.Root(), "codex-09"); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.PutConsult(store.ConsultReceipt{
		ID: "consult-1", State: store.ConsultBound, Name: "arch", Server: fakeServer, Hub: key,
		SessionID: "session:claude-02", Harness: core.Codex, Opener: "claude-02", OpenedAt: e.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.PutConsultHandle("consult-1", "codex-09"); err != nil {
		t.Fatal(err)
	}

	for _, flag := range []string{"--follow-up", "--news-within"} {
		var out, errb bytes.Buffer
		code, err := e.ManagedMail(ctx, Location{Block: "block:codex-09"}, "send",
			[]string{"--to", "claude-02", "--subject", "s", "--body", "b", flag, "30m"}, nil, &out, &errb)
		f, ok := fault.As(err)
		if code == 0 || !errors.Is(err, ErrRefused) || !ok || f.Details["reason"] != core.ReasonConsultIsolated {
			t.Fatalf("consultant send %s: code=%d err=%v, want ErrRefused (%s)", flag, code, err, core.ReasonConsultIsolated)
		}
	}
	if _, err := e.PreviewPostWithOptions(Location{Block: "block:codex-09"}, PostPreviewOptions{
		To: []core.Handle{"claude-02"}, HasReminder: true,
	}); !errors.Is(err, ErrRefused) {
		t.Fatalf("consultant preview with reminder: err=%v, want ErrRefused (%s)", err, core.ReasonConsultIsolated)
	} else if f, ok := fault.As(err); !ok || f.Details["reason"] != core.ReasonConsultIsolated {
		t.Fatalf("consultant preview with reminder: err=%v details=%v, want %s", err, f, core.ReasonConsultIsolated)
	}
	if unread, _ := amq.Unread(e.Paths.Root(), "claude-02"); len(unread) != 0 {
		t.Fatalf("refused consultant send delivered mail: %v", unread)
	}
}

// A reminder rides a message to one recipient: an agent's reply, with
// --follow-up, to a multicast it sent is a usage error (exit 2), as is its
// preview.
func TestAReplyToOwnMulticastWithAReminderIsRejected(t *testing.T) {
	e := routeWorld(t)
	ctx := context.Background()
	multiSent, err := managedSend(t, e, "block:claude-01", "send", "--to", "claude-02,claude-03", "--thread", "t/peers", "--subject", "s", "--body", "b")
	if err != nil {
		t.Fatalf("peer multicast send: %v", err)
	}
	multiID := multiSent["id"].(string)
	var out, errb bytes.Buffer
	if code, err := e.ManagedMail(ctx, Location{Block: "block:claude-01"}, "reply",
		[]string{"--id", multiID, "--body", "follow up", "--follow-up", "15m"}, nil, &out, &errb); code != 2 || !errors.Is(err, ErrUsage) {
		t.Fatalf("reply to own multicast with --follow-up: code=%d err=%v, want 2 ErrUsage", code, err)
	}
	if _, err := e.PreviewPostWithOptions(Location{Block: "block:claude-01"}, PostPreviewOptions{
		ReplyTo: multiID, HasReminder: true,
	}); !errors.Is(err, ErrUsage) {
		t.Fatalf("preview reply to own multicast with reminder: err=%v, want ErrUsage", err)
	}
	if _, err := e.PreviewPostWithOptions(Location{Block: "block:claude-01"}, PostPreviewOptions{
		To: []core.Handle{"claude-02", "claude-03"}, HasReminder: true,
	}); !errors.Is(err, ErrUsage) {
		t.Fatalf("preview multicast with reminder: err=%v, want ErrUsage", err)
	}
}

// pausingPostQueue runs the real Queue.Post, signals posted, and blocks before
// returning until release is closed — exercising a native AMQ reminder notice
// promoted and drained while Env.post is still in flight.
type pausingPostQueue struct {
	Queue
	posted  chan struct{}
	release chan struct{}
	armed   atomic.Bool
}

func (p *pausingPostQueue) Post(ctx context.Context, root, verb string, args ...string) (amq.Sent, []byte, error) {
	sent, out, err := p.Queue.Post(ctx, root, verb, args...)
	if p.armed.CompareAndSwap(true, false) {
		close(p.posted)
		<-p.release
	}
	return sent, out, err
}

// Proof A + anti-spoof regression: when real AMQ promotes a personal agent's
// follow-up and no-news notices BEFORE Env.post returns from Queue.Post, admit
// holds unverified reminder-shaped candidates unread and unexposed (neither
// admitting an arbitrary ID nor prematurely quarantining genuine notices) —
// even if a forged raw self-mail carrying the genuine request_id arrives in
// the same in-flight window. Once Env.post returns and commits authoritative
// provenance/<notice_id>.json before deleting pending/<token>.json, the two
// genuine notices authenticate by their exact AMQ-issued notice_ids while the
// in-flight spoof is permanently quarantined as unverified_sender.
func TestPendingReminderAdmittedWhileSendIsInFlightAndCannotBeReplayedAfterSettle(t *testing.T) {
	e := routeWorld(t)
	needsAmq(t, e, "amq follow-up/news-within in-flight promotion")
	ctx := context.Background()

	pq := &pausingPostQueue{
		Queue:   e.AMQ,
		posted:  make(chan struct{}),
		release: make(chan struct{}),
	}
	pq.armed.Store(true)
	e.AMQ = pq

	type sendRes struct {
		out  string
		code int
		err  error
	}
	done := make(chan sendRes, 1)
	go func() {
		var out, errb bytes.Buffer
		code, err := e.ManagedMail(ctx, Location{Block: "block:claude-02"}, "send",
			[]string{"--to", "claude-03", "--kind", "question", "--subject", "in-flight", "--body", "checking",
				"--follow-up", "1ms", "--news-within", "1ms", "--reminder-notify", "passive", "--json"},
			nil, &out, &errb)
		done <- sendRes{out: out.String(), code: code, err: err}
	}()

	// Wait until real AMQ has delivered the message and written follow-ups/,
	// while Env.post is still paused before commitReminderProvenance/CommitProvenance.
	select {
	case <-pq.posted:
	case <-time.After(10 * time.Second):
		close(pq.release)
		t.Fatal("timed out waiting for paused Queue.Post")
	}

	// Read the real in-flight request_id from outbox/sent so an attacker probe
	// can forge a reminder-shaped raw message during the exact in-flight window.
	sentIDs, err := amq.IDs(e.Paths.Root(), "claude-02", amq.BoxSent)
	if err != nil || len(sentIDs) != 1 {
		close(pq.release)
		t.Fatalf("expected 1 outbox/sent message while paused, got %v %v", sentIDs, err)
	}
	inFlightReqID := sentIDs[0]

	time.Sleep(25 * time.Millisecond)
	promoteDueFollowUps(t, e, "claude-02", 2)

	// Drop a forged raw self-mail carrying the genuine in-flight request_id and
	// reminder metadata DURING the in-flight window (before pq.release).
	spoofCtx := `{"follow_up":{"request_id":"` + inFlightReqID + `","to":"claude-03"}}`
	inFlightSpoof, _, err := e.AMQ.Post(ctx, e.Paths.Root(), "send", "--me", "claude-02", "--to", "claude-02",
		"--allow-self", "--labels", "follow-up", "--refs", inFlightReqID, "--context", spoofCtx, "--subject", "in-flight spoof", "--body", "forged")
	if err != nil {
		close(pq.release)
		t.Fatalf("in-flight raw spoof send: %v", err)
	}

	// While Env.post is STILL paused: drain must admit 0 messages (neither the
	// unauthenticated notices nor the in-flight spoof are admitted or exposed),
	// mail read on the spoof must refuse with unverified_sender, and quarantine
	// must stay empty so genuine notices are not lost before Env.post settles.
	var dOut, dErr bytes.Buffer
	code, err := e.ManagedMail(ctx, Location{Block: "block:claude-02"}, "drain", []string{"--for-turn", "--json"}, nil, &dOut, &dErr)
	if err != nil || code != 0 {
		close(pq.release)
		t.Fatalf("in-flight drain --for-turn: code=%d err=%v stderr=%s", code, err, dErr.String())
	}
	var heldDoc struct {
		Drained []map[string]any `json:"drained"`
		Passive []map[string]any `json:"passive"`
		Count   int              `json:"count"`
	}
	if err := json.Unmarshal(dOut.Bytes(), &heldDoc); err != nil {
		close(pq.release)
		t.Fatalf("decode in-flight drain: %v (%s)", err, dOut.String())
	}
	if heldDoc.Count != 0 || len(heldDoc.Drained) != 0 || len(heldDoc.Passive) != 0 {
		close(pq.release)
		t.Fatalf("unauthenticated in-flight messages were exposed before commit: %+v", heldDoc)
	}
	var rOut, rErr bytes.Buffer
	if _, readErr := e.ManagedMail(ctx, Location{Block: "block:claude-02"}, "read", []string{"--id", inFlightSpoof.ID, "--json"}, nil, &rOut, &rErr); !errors.Is(readErr, ErrRefused) {
		close(pq.release)
		t.Fatalf("in-flight spoof was readable before settle: err=%v out=%s", readErr, rOut.String())
	}
	if q := quarantined(t, e, "claude-02"); len(q) != 0 {
		close(pq.release)
		t.Fatalf("in-flight notices were prematurely quarantined: %v", q)
	}

	// Resume Env.post: commits authoritative provenance/<notice_id>.json for
	// the two AMQ-issued notice IDs, then deletes pending/<token>.json.
	close(pq.release)
	res := <-done
	if res.err != nil || res.code != 0 {
		t.Fatalf("paused send failed on resume: code=%d err=%v out=%s", res.code, res.err, res.out)
	}
	var sentDoc struct {
		ID       string            `json:"id"`
		FollowUp *amq.SentReminder `json:"follow_up"`
		News     *amq.SentReminder `json:"news"`
	}
	if err := json.Unmarshal([]byte(res.out), &sentDoc); err != nil || sentDoc.ID != inFlightReqID || sentDoc.FollowUp == nil || sentDoc.News == nil {
		t.Fatalf("decode send result: %v (%s)", err, res.out)
	}

	// Next managed drain after settle: the two genuine AMQ-issued notice IDs
	// are admitted as passive digests, while the in-flight spoof is permanently
	// quarantined as unverified_sender.
	dOut.Reset()
	dErr.Reset()
	if code, err := e.ManagedMail(ctx, Location{Block: "block:claude-02"}, "drain", []string{"--for-turn", "--json"}, nil, &dOut, &dErr); err != nil || code != 0 {
		t.Fatalf("post-settle drain --for-turn: code=%d err=%v stderr=%s", code, err, dErr.String())
	}
	var doc struct {
		Drained []map[string]any `json:"drained"`
		Passive []map[string]any `json:"passive"`
		Count   int              `json:"count"`
	}
	if err := json.Unmarshal(dOut.Bytes(), &doc); err != nil {
		t.Fatalf("decode post-settle drain: %v (%s)", err, dOut.String())
	}
	if doc.Count != 2 || len(doc.Passive) != 2 || len(doc.Drained) != 0 {
		t.Fatalf("post-settle reminders not admitted: %+v (quarantined=%v)", doc, quarantined(t, e, "claude-02"))
	}
	gotIDs := map[string]bool{}
	for _, it := range doc.Passive {
		gotIDs[it["id"].(string)] = true
	}
	if !gotIDs[sentDoc.FollowUp.NoticeID] || !gotIDs[sentDoc.News.NoticeID] {
		t.Fatalf("admitted IDs %v do not match AMQ-issued notice IDs (%s, %s)", gotIDs, sentDoc.FollowUp.NoticeID, sentDoc.News.NoticeID)
	}
	if q := quarantined(t, e, "claude-02"); len(q) != 1 || q[inFlightSpoof.ID] != core.ReasonUnverified {
		t.Fatalf("expected in-flight spoof %s quarantined as %s, got %v", inFlightSpoof.ID, core.ReasonUnverified, q)
	}
}

// Fail-closed regression: an orphaned pending provenance record left behind by
// a crashed sender (dead SenderPID) or an expired grace window never holds an
// unverified reminder candidate indefinitely; admit fails closed and quarantines it.
func TestPendingReminderFailsClosedWhenSenderExitsOrGraceExpires(t *testing.T) {
	for _, tc := range []struct {
		name      string
		senderPID int
		age       time.Duration
	}{
		{name: "dead_pid", senderPID: 999999, age: time.Second},
		{name: "expired_grace", senderPID: os.Getpid(), age: pendingReminderGrace + time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := routeWorld(t)
			ctx := context.Background()
			now := time.Now().UTC()
			e.Now = func() time.Time { return now }

			p2 := recordNamed(t, e, "claude-02")
			fromEP, err := e.gatewayEndpoint(p2)
			if err != nil {
				t.Fatal(err)
			}
			nEP, err := e.endpointOf("claude-03")
			if err != nil {
				t.Fatal(err)
			}
			tok := "orphaned-token-" + tc.name
			if err := e.Store.PendProvenance(store.Provenance{
				Token:       tok,
				Op:          core.OpSend,
				HasFollowUp: true,
				SenderPID:   tc.senderPID,
				From:        fromEP,
				To:          []core.Endpoint{nEP},
				At:          now.Add(-tc.age),
			}); err != nil {
				t.Fatal(err)
			}
			// Plant matching parent in outbox/sent and candidate in inbox/new.
			ctxJSON, _ := withToken(nil, tok)
			sent, _, err := e.AMQ.Post(ctx, e.Paths.Root(), "send", "--me", "claude-02", "--to", "claude-03",
				"--subject", "orphaned", "--body", "b", "--follow-up", "1ms", "--context", string(ctxJSON))
			if err != nil {
				t.Fatal(err)
			}
			candCtx := `{"follow_up":{"request_id":"` + sent.ID + `","to":"claude-03"}}`
			cand, _, err := e.AMQ.Post(ctx, e.Paths.Root(), "send", "--me", "claude-02", "--to", "claude-02",
				"--allow-self", "--labels", "follow-up", "--refs", sent.ID, "--context", candCtx, "--subject", "cand", "--body", "b")
			if err != nil {
				t.Fatal(err)
			}

			kept, err := e.admit(ctx, p2)
			if err != nil || len(kept) != 0 {
				t.Fatalf("%s: expected fail-closed empty kept, got kept=%v err=%v", tc.name, kept, err)
			}
			if q := quarantined(t, e, "claude-02"); len(q) != 1 || q[cand.ID] != core.ReasonUnverified {
				t.Fatalf("%s: expected candidate %s quarantined as %s, got %v", tc.name, cand.ID, core.ReasonUnverified, q)
			}
		})
	}
}

// A legitimate waking reminder promoted while its parent Env.post is still
// settling must make Env.Inject return a retryable Deferred outcome (never
// Accepted/nothing_unread, which would make amq wake --retry-until injected
// consume the cohort without ringing the doorbell). Once Env.post settles and
// commits exact notice_id provenance, Inject rings the doorbell and accepts.
// A held passive reminder still returns Accepted/nothing_unread both before
// and after settlement without ringing a doorbell, while staying unexposed
// until settled.
func TestInFlightWakingReminderDefersInjectUntilSettledThenRingsDoorbell(t *testing.T) {
	for _, tc := range []struct {
		name           string
		reminderNotify string
		addOrdinary    bool
		wantInFlight   core.Progress
		wantCode       string
		wantWritesPost int
		wantDrained    int
		wantPassive    int
	}{
		{
			name:           "waking",
			reminderNotify: "wake",
			wantInFlight:   core.Deferred,
			wantCode:       "reminder_settling",
			wantWritesPost: 1,
			wantDrained:    1,
			wantPassive:    0,
		},
		{
			name:           "mixed_waking_cohort",
			reminderNotify: "wake",
			addOrdinary:    true,
			wantInFlight:   core.Deferred,
			wantCode:       "reminder_settling",
			wantWritesPost: 1,
			wantDrained:    2,
			wantPassive:    0,
		},
		{
			name:           "passive",
			reminderNotify: "passive",
			wantInFlight:   core.Accepted,
			wantCode:       "nothing_unread",
			wantWritesPost: 0,
			wantDrained:    0,
			wantPassive:    1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			term := &fakeTerm{
				fgPID:   os.Getpid(),
				windows: map[string]string{"block:claude-02": "window:1"},
				screens: map[string]string{"block:claude-02": claudeScreen(t, "")},
			}
			e := realAmqEnv(t, term)
			needsAmq(t, e, "amq follow-up promotion and Inject retry")
			ctx := context.Background()

			key := core.NewHubKey(fakeServer, "/hub")
			old := time.Now().Add(-time.Hour)
			put(t, e, seed{Handle: "claude-02", Kind: core.Claude, Role: core.PersonalRole, SessionID: "session:claude-02", AgentPID: term.fgPID, AdoptedAt: old})
			putHub(t, e, "session:claude-02", key)
			put(t, e, seed{Handle: "agy-05", Kind: core.Agy, Role: core.PersonalRole, SessionID: "session:agy-05", AdoptedAt: old})
			putHub(t, e, "session:agy-05", key)
			for _, h := range []string{"claude-02", "agy-05"} {
				if err := e.AMQ.EnsureMailbox(ctx, e.Paths.Root(), h); err != nil {
					t.Fatal(err)
				}
			}

			pq := &pausingPostQueue{
				Queue:   e.AMQ,
				posted:  make(chan struct{}),
				release: make(chan struct{}),
			}
			pq.armed.Store(true)
			e.AMQ = pq

			type sendRes struct {
				out  string
				code int
				err  error
			}
			done := make(chan sendRes, 1)
			go func() {
				var out, errb bytes.Buffer
				code, err := e.ManagedMail(ctx, Location{Block: "block:claude-02"}, "send",
					[]string{"--to", "agy-05", "--kind", "question", "--subject", "in-flight-" + tc.name, "--body", "checking",
						"--follow-up", "1ms", "--reminder-notify", tc.reminderNotify, "--json"},
					nil, &out, &errb)
				done <- sendRes{out: out.String(), code: code, err: err}
			}()

			select {
			case <-pq.posted:
			case <-time.After(10 * time.Second):
				close(pq.release)
				t.Fatal("timed out waiting for paused Queue.Post")
			}

			time.Sleep(25 * time.Millisecond)
			promoteDueFollowUps(t, e, "claude-02", 1)

			remIDs, _ := amq.Unread(e.Paths.Root(), "claude-02")
			if len(remIDs) != 1 {
				close(pq.release)
				t.Fatalf("%s expected 1 promoted reminder before settlement, got %v", tc.name, remIDs)
			}
			remID := remIDs[0]

			if tc.addOrdinary {
				var oOut, oErr bytes.Buffer
				code, err := e.ManagedMail(ctx, Location{Block: "block:agy-05"}, "send",
					[]string{"--to", "claude-02", "--kind", "status", "--subject", "ordinary-waking", "--body", "hi", "--json"},
					nil, &oOut, &oErr)
				if err != nil || code != 0 {
					close(pq.release)
					t.Fatalf("%s ordinary send failed: code=%d err=%v stderr=%s", tc.name, code, err, oErr.String())
				}
			}

			// Before settlement: waking reminders (alone or in a mixed cohort
			// with other admitted waking mail) return Deferred/reminder_settling
			// so amq wake --retry-until injected never acknowledges the cohort
			// and strands the reminder; passive reminders return
			// Accepted/nothing_unread; all write zero doorbells before settlement
			// and keep the held reminder unread and unexposed.
			o1 := e.Inject(ctx, InjectRequest{Handle: "claude-02", Root: e.Paths.Root()})
			if o1.Progress != tc.wantInFlight || o1.Code != tc.wantCode {
				close(pq.release)
				t.Fatalf("%s in-flight reminder Inject = %+v, want %s/%s", tc.name, o1, tc.wantInFlight, tc.wantCode)
			}
			term.mu.Lock()
			writesBefore := len(term.writes)
			term.mu.Unlock()
			if writesBefore != 0 {
				close(pq.release)
				t.Fatalf("%s in-flight reminder wrote %d doorbells before settlement", tc.name, writesBefore)
			}
			wantUnreadBefore := 1
			if tc.addOrdinary {
				wantUnreadBefore = 2
			}
			unreadBefore, _ := amq.Unread(e.Paths.Root(), "claude-02")
			if len(unreadBefore) != wantUnreadBefore {
				close(pq.release)
				t.Fatalf("%s expected %d unread before settlement, got %v", tc.name, wantUnreadBefore, unreadBefore)
			}
			var rOut, rErr bytes.Buffer
			if _, rerr := e.ManagedMail(ctx, Location{Block: "block:claude-02"}, "read", []string{"--id", remID, "--json"}, nil, &rOut, &rErr); !errors.Is(rerr, ErrRefused) {
				close(pq.release)
				t.Fatalf("%s held reminder %s was exposed before settlement: err=%v out=%s", tc.name, remID, rerr, rOut.String())
			}

			// Resume Env.post so exact notice_id provenance commits and pending deletes.
			close(pq.release)
			res := <-done
			if res.err != nil || res.code != 0 {
				t.Fatalf("%s paused send failed on resume: code=%d err=%v out=%s", tc.name, res.code, res.err, res.out)
			}

			// After settlement: waking reminders ring the doorbell; passive reminders stay quiet.
			o2 := e.Inject(ctx, InjectRequest{Handle: "claude-02", Root: e.Paths.Root()})
			if tc.wantWritesPost > 0 {
				if o2.Progress != core.Accepted || o2.Code == "nothing_unread" {
					t.Fatalf("%s post-settlement Inject = %+v, want Accepted doorbell", tc.name, o2)
				}
			} else {
				if o2.Progress != core.Accepted || o2.Code != "nothing_unread" {
					t.Fatalf("%s post-settlement Inject = %+v, want Accepted/nothing_unread", tc.name, o2)
				}
			}
			term.mu.Lock()
			writesAfter := len(term.writes)
			term.mu.Unlock()
			if writesAfter != tc.wantWritesPost {
				t.Fatalf("%s expected %d doorbell writes after settlement, got %d", tc.name, tc.wantWritesPost, writesAfter)
			}
			// Draining confirms every expected message is delivered after settlement.
			var dOut, dErr bytes.Buffer
			if code, err := e.ManagedMail(ctx, Location{Block: "block:claude-02"}, "drain", []string{"--for-turn", "--json"}, nil, &dOut, &dErr); err != nil || code != 0 {
				t.Fatalf("%s post-settlement drain: code=%d err=%v stderr=%s", tc.name, code, err, dErr.String())
			}
			var doc struct {
				Drained []map[string]any `json:"drained"`
				Passive []map[string]any `json:"passive"`
				Count   int              `json:"count"`
			}
			wantCount := tc.wantDrained + tc.wantPassive
			if err := json.Unmarshal(dOut.Bytes(), &doc); err != nil || doc.Count != wantCount || len(doc.Drained) != tc.wantDrained || len(doc.Passive) != tc.wantPassive {
				t.Fatalf("%s post-settlement drain = %+v (err=%v, raw=%s), want count=%d drained=%d passive=%d", tc.name, doc, err, dOut.String(), wantCount, tc.wantDrained, tc.wantPassive)
			}
		})
	}
}

// Proof B regression: in-process harnesses (Pi) run without an amq wake daemon
// to promote due timers, so --follow-up and --news-within are refused up front
// on send, reply, and preview instead of stranding unpromoted timers on disk.
func TestPiWakerlessHarnessRefusedFollowUpAndNewsWithin(t *testing.T) {
	e := routeWorld(t)
	ctx := context.Background()
	put(t, e, seed{Handle: "pi-04", Kind: core.Pi, Role: "implementer", SessionID: "session:e"})
	put(t, e, seed{Handle: "codex-04", Kind: core.Codex, Role: "reviewer", SessionID: "session:e"})
	for _, h := range []string{"pi-04", "codex-04"} {
		if err := e.AMQ.EnsureMailbox(ctx, e.Paths.Root(), h); err != nil {
			t.Fatal(err)
		}
	}

	for _, flag := range []string{"--follow-up", "--news-within"} {
		var out, errb bytes.Buffer
		code, err := e.ManagedMail(ctx, Location{Block: "block:pi-04"}, "send",
			[]string{"--to", "codex-04", "--subject", "s", "--body", "b", flag, "10m"}, nil, &out, &errb)
		fe, ok := fault.As(err)
		if code == 0 || !ok || fe.Code != fault.FailedPrecondition || fe.Details["reason"] != "wakerless_harness" {
			t.Fatalf("pi send %s: code=%d err=%v, want FailedPrecondition/wakerless_harness", flag, code, err)
		}
	}
	if _, err := e.PreviewPostWithOptions(Location{Block: "block:pi-04"}, PostPreviewOptions{
		To: []core.Handle{"codex-04"}, HasReminder: true,
	}); err == nil {
		t.Fatal("pi preview with reminder succeeded, want FailedPrecondition")
	} else if fe, ok := fault.As(err); !ok || fe.Code != fault.FailedPrecondition || fe.Details["reason"] != "wakerless_harness" {
		t.Fatalf("pi preview err=%v, want FailedPrecondition/wakerless_harness", err)
	}
	if unread, _ := amq.Unread(e.Paths.Root(), "codex-04"); len(unread) != 0 {
		t.Fatalf("refused pi send delivered mail: %v", unread)
	}

	// Reply with --follow-up from Pi is also refused up front.
	orig, err := managedSend(t, e, "block:codex-04", "send", "--to", "pi-04", "--subject", "q", "--body", "hi")
	if err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	code, err := e.ManagedMail(ctx, Location{Block: "block:pi-04"}, "reply",
		[]string{"--id", orig["id"].(string), "--body", "ans", "--follow-up", "10m"}, nil, &out, &errb)
	if fe, ok := fault.As(err); code == 0 || !ok || fe.Code != fault.FailedPrecondition || fe.Details["reason"] != "wakerless_harness" {
		t.Fatalf("pi reply --follow-up: code=%d err=%v, want FailedPrecondition/wakerless_harness", code, err)
	}
}
