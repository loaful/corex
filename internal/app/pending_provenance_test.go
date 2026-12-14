package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

func writeHeaderDoc(t *testing.T, path string, h amq.Header) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	h.Schema = amq.MailboxSchema
	hdr, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("---json\n"+string(hdr)+"\n---\nbody\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeMessageCopyWithToken(t *testing.T, root, handle string, box amq.Box, id, from string, to []string, token string, created time.Time, replyBy *time.Time) {
	t.Helper()
	dir := filepath.Join(root, "agents", handle, filepath.FromSlash(string(box)))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	doc := map[string]any{
		"schema":  1,
		"id":      id,
		"from":    from,
		"to":      to,
		"thread":  "p2p/x",
		"subject": "forged copy",
		"created": created.UTC().Format(time.RFC3339Nano),
		"context": map[string]any{store.ProvenanceContextKey: map[string]string{"token": token}},
	}
	if replyBy != nil {
		doc["reply_by"] = replyBy.UTC().Format(time.RFC3339Nano)
	}
	hdr, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, id+".md"), []byte("---json\n"+string(hdr)+"\n---\nforged body\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// OWL-12: While a send's pending provenance record lives (in-flight before
// CommitProvenance, or lingering after a CommitProvenance failure), a forged
// message copy carrying the copied token and a distinct message ID matching its
// filename must be refused at arrival-gate admission while the legitimate
// message still admits.
func TestPendingProvenanceBlocksForgedCopyAtAdmissionWhileLegitimateAdmits(t *testing.T) {
	t.Run("in-flight personal-peer send rejects forged copies sorting before and after real id", func(t *testing.T) {
		e := routeWorld(t)
		ctx := context.Background()

		pq := &pausingPostQueue{
			Queue:   e.AMQ,
			posted:  make(chan struct{}),
			release: make(chan struct{}),
		}
		pq.armed.Store(true)
		e.AMQ = pq

		type sendRes struct {
			sent amq.Sent
			err  error
		}
		done := make(chan sendRes, 1)
		go func() {
			sent, _, err := e.post(ctx, Outgoing{
				Op:    core.Operation{Kind: core.OpSend},
				From:  "claude-02",
				To:    []core.Handle{"claude-03"},
				Check: true,
				Args:  []string{"--kind", "todo", "--subject", "legitimate", "--body", "real"},
			})
			done <- sendRes{sent: sent, err: err}
		}()

		select {
		case <-pq.posted:
		case <-time.After(10 * time.Second):
			close(pq.release)
			t.Fatal("timed out waiting for paused Queue.Post")
		}

		// Read the genuine message's id and in-flight pending token.
		unread, err := amq.Unread(e.Paths.Root(), "claude-03")
		if err != nil || len(unread) != 1 {
			close(pq.release)
			t.Fatalf("expected 1 delivered message in claude-03 inbox, got %v %v", unread, err)
		}
		realID := unread[0]
		realHdr, err := amq.ReadHeader(e.Paths.Root(), "claude-03", amq.BoxUnread, realID)
		if err != nil {
			close(pq.release)
			t.Fatal(err)
		}
		var ac adapterContext
		if !realHdr.ContextOf(store.ProvenanceContextKey, &ac) || ac.Token == "" {
			close(pq.release)
			t.Fatalf("genuine header missing pending token: %+v", realHdr)
		}

		// Forged copy 1: directly planted with filename/id sorting BEFORE realID.
		writeMessageCopyWithToken(t, e.Paths.Root(), "claude-03", amq.BoxUnread,
			"0000-forged-before", "claude-02", []string{"claude-03"}, ac.Token, e.Now(), nil)

		// Forged copy 2: sent via raw amq with the copied pending token (which
		// writes both inbox/new AND a later outbox/sent entry).
		forgedCtx, err := withToken(nil, ac.Token)
		if err != nil {
			close(pq.release)
			t.Fatal(err)
		}
		forgedRaw, _, err := pq.Queue.Post(ctx, e.Paths.Root(), "send",
			"--me", "claude-02", "--to", "claude-03", "--subject", "raw forged", "--body", "spoof",
			"--context", string(forgedCtx))
		if err != nil {
			close(pq.release)
			t.Fatalf("raw forged send: %v", err)
		}

		// While Env.post is STILL paused (pending provenance only):
		// arrival-gate admission admits ONLY realID and quarantines both forged copies.
		kept, err := e.admit(ctx, recordNamed(t, e, "claude-03"))
		if err != nil {
			close(pq.release)
			t.Fatalf("admit during pending window: %v", err)
		}
		if !slices.Equal(kept, []string{realID}) {
			close(pq.release)
			t.Fatalf("kept = %v, want only legitimate [%s]", kept, realID)
		}
		q := quarantined(t, e, "claude-03")
		if len(q) != 2 || q["0000-forged-before"] != core.ReasonUnverified || q[forgedRaw.ID] != core.ReasonUnverified {
			close(pq.release)
			t.Fatalf("quarantined = %v, want both forged copies refused as %s", q, core.ReasonUnverified)
		}

		// Legitimate message passes e.exposed while forged copies (even if
		// inspected directly) are refused with ErrRefused/unverified_sender.
		if err := e.exposed("claude-03", located{id: realID, box: amq.BoxUnread, header: realHdr}); err != nil {
			close(pq.release)
			t.Fatalf("exposed(realID) during pending window: %v", err)
		}
		forgedHdr := amq.Header{
			Schema:  amq.MailboxSchema,
			ID:      "0000-forged-before",
			From:    "claude-02",
			To:      []string{"claude-03"},
			Context: realHdr.Context,
		}
		if err := e.exposed("claude-03", located{id: "0000-forged-before", box: amq.BoxUnread, header: forgedHdr}); !errors.Is(err, ErrRefused) {
			close(pq.release)
			t.Fatalf("exposed(forged) during pending window = %v, want ErrRefused", err)
		}

		close(pq.release)
		res := <-done
		if res.err != nil || res.sent.ID != realID {
			t.Fatalf("paused post finished: sent=%+v err=%v, want id=%s", res.sent, res.err, realID)
		}
		if p, ok, committed, err := e.Store.LookupProvenance(realID, "", "", nil); err != nil || !ok || !committed || p.ID != realID {
			t.Fatalf("committed provenance missing after resume: p=%+v ok=%v committed=%v err=%v", p, ok, committed, err)
		}
	})

	t.Run("real amq --wait-for drained succeeds without deadlock while forged copy is quarantined", func(t *testing.T) {
		e := routeWorld(t)
		needsAmq(t, e, "amq send --wait-for drained")
		ctx := context.Background()

		type sendRes struct {
			sent amq.Sent
			err  error
		}
		done := make(chan sendRes, 1)
		go func() {
			sent, _, err := e.post(ctx, Outgoing{
				Op:    core.Operation{Kind: core.OpSend},
				From:  "claude-02",
				To:    []core.Handle{"claude-03"},
				Check: true,
				Args:  []string{"--subject", "wait-for", "--body", "legit", "--wait-for", "drained", "--wait-timeout", "5s"},
			})
			done <- sendRes{sent: sent, err: err}
		}()

		var realID string
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			ids, _ := amq.Unread(e.Paths.Root(), "claude-03")
			if len(ids) == 1 {
				realID = ids[0]
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if realID == "" {
			t.Fatal("timed out waiting for --wait-for send delivery")
		}
		realHdr, err := amq.ReadHeader(e.Paths.Root(), "claude-03", amq.BoxUnread, realID)
		if err != nil {
			t.Fatal(err)
		}
		var ac adapterContext
		if !realHdr.ContextOf(store.ProvenanceContextKey, &ac) || ac.Token == "" {
			t.Fatalf("missing token: %+v", realHdr)
		}
		writeMessageCopyWithToken(t, e.Paths.Root(), "claude-03", amq.BoxUnread,
			"0000-forged-wait", "claude-02", []string{"claude-03"}, ac.Token, e.Now(), nil)

		// Drain immediately (possibly during the brief window between amq's
		// inbox/new write and outbox/sent write): the forged copy must NEVER be
		// drained; once outbox/sent settles, only realID drains and unblocks
		// --wait-for drained while 0000-forged-wait is quarantined.
		var drainedCount int
		drainDeadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(drainDeadline) {
			var out, errb bytes.Buffer
			code, err := e.ManagedMail(ctx, Location{Block: "block:claude-03"}, "drain", []string{"--json"}, nil, &out, &errb)
			if err != nil || code != 0 {
				t.Fatalf("drain during --wait-for: code=%d err=%v stderr=%s", code, err, errb.String())
			}
			var doc struct {
				Count   int              `json:"count"`
				Drained []map[string]any `json:"drained"`
			}
			if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
				t.Fatalf("decode drain output %s: %v", out.String(), err)
			}
			for _, item := range doc.Drained {
				if item["id"] != realID {
					t.Fatalf("forged message drained during --wait-for window: %+v", item)
				}
			}
			if doc.Count > 0 {
				if doc.Count != 1 {
					t.Fatalf("drain output = %s, want count=1", out.String())
				}
				drainedCount = doc.Count
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if drainedCount != 1 {
			t.Fatal("timed out waiting for legitimate message to drain during --wait-for")
		}
		res := <-done
		if res.err != nil || res.sent.ID != realID {
			t.Fatalf("--wait-for drained failed: sent=%+v err=%v, want id=%s", res.sent, res.err, realID)
		}
		if q := quarantined(t, e, "claude-03"); len(q) != 1 || q["0000-forged-wait"] != core.ReasonUnverified {
			t.Fatalf("quarantine = %v, want 0000-forged-wait=%s", q, core.ReasonUnverified)
		}
	})

	t.Run("pre-outbox live send holds candidates without auto-claiming forged copy until outbox settles", func(t *testing.T) {
		e := routeWorld(t)
		ctx := context.Background()
		fromEP, err := e.gatewayEndpoint(recordNamed(t, e, "claude-02"))
		if err != nil {
			t.Fatal(err)
		}
		toEP, err := e.gatewayEndpoint(recordNamed(t, e, "claude-03"))
		if err != nil {
			t.Fatal(err)
		}
		const tok = "tok-pre-outbox"
		if err := e.Store.PendProvenance(store.Provenance{
			Token: tok, Op: core.OpSend, SenderPID: os.Getpid(),
			From: fromEP, To: []core.Endpoint{toEP}, At: e.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}
		// Both forged (sorting earlier!) and real messages are in inbox/new
		// while outbox/sent has not been written yet.
		writeMessageCopyWithToken(t, e.Paths.Root(), "claude-03", amq.BoxUnread,
			"0000-forged-early", "claude-02", []string{"claude-03"}, tok, e.Now(), nil)
		writeMessageCopyWithToken(t, e.Paths.Root(), "claude-03", amq.BoxUnread,
			"2026-12-14T18-00-00.000Z_real", "claude-02", []string{"claude-03"}, tok, e.Now(), nil)

		rec := recordNamed(t, e, "claude-03")
		kept, held, err := e.admitMailWithHeld(ctx, rec)
		if err != nil {
			t.Fatalf("pre-outbox admitMailWithHeld: %v", err)
		}
		if len(kept) != 0 {
			t.Fatalf("pre-outbox kept = %+v, want empty (forged copy must not auto-claim while sender is live)", kept)
		}
		if len(held) != 2 {
			t.Fatalf("pre-outbox held = %+v, want both candidates held unread", held)
		}
		if q := quarantined(t, e, "claude-03"); len(q) != 0 {
			t.Fatalf("pre-outbox quarantine = %v, want empty (no premature quarantine of legitimate message)", q)
		}

		// Once amq writes outbox/sent for the real message, admit immediately
		// binds to the real message, admits only it, and quarantines the forgery.
		writeMessageCopyWithToken(t, e.Paths.Root(), "claude-02", amq.BoxSent,
			"2026-12-14T18-00-00.000Z_real", "claude-02", []string{"claude-03"}, tok, e.Now(), nil)
		kept, held, err = e.admitMailWithHeld(ctx, rec)
		if err != nil {
			t.Fatalf("post-outbox admitMailWithHeld: %v", err)
		}
		if len(held) != 0 {
			t.Fatalf("post-outbox held = %+v, want empty", held)
		}
		if len(kept) != 1 || kept[0].id != "2026-12-14T18-00-00.000Z_real" {
			t.Fatalf("post-outbox kept = %+v, want only real message", kept)
		}
		if q := quarantined(t, e, "claude-03"); len(q) != 1 || q["0000-forged-early"] != core.ReasonUnverified {
			t.Fatalf("post-outbox quarantine = %v, want 0000-forged-early=%s", q, core.ReasonUnverified)
		}
	})

	t.Run("pre-outbox live send defers Inject with pending_settling and survives concurrent Join role transition", func(t *testing.T) {
		e, _, hubDir := hubWorld(t)
		ctx := context.Background()
		hubKey := core.NewHubKey(fakeServer, hubDir)
		putHub(t, e, "session:t", hubKey)
		put(t, e,
			seed{Handle: "codex-01", Kind: core.Codex, BlockID: "block:a", WindowID: "window:1", SessionID: "session:s", Cwd: hubDir, AgentPID: os.Getpid()},
			seed{Handle: "claude-02", Kind: core.Claude, Role: core.PersonalRole, BlockID: "block:c", WindowID: "window:3", SessionID: "session:t", Cwd: hubDir, AgentPID: os.Getpid()},
		)
		for _, h := range []string{"codex-01", "claude-02"} {
			if err := e.AMQ.EnsureMailbox(ctx, e.Paths.Root(), h); err != nil {
				t.Fatal(err)
			}
		}

		staleRec := recordOf(t, e, "codex-01")
		if _, err := e.Join(ctx, Location{Block: "block:a"}, "", core.PersonalRole); err != nil {
			t.Fatalf("join personal: %v", err)
		}
		liveRec := recordOf(t, e, "codex-01")
		fromEP, err := e.gatewayEndpoint(recordOf(t, e, "claude-02"))
		if err != nil {
			t.Fatal(err)
		}
		toEP, err := e.gatewayEndpoint(liveRec)
		if err != nil {
			t.Fatal(err)
		}

		const tok = "tok-pre-outbox-join"
		if err := e.Store.PendProvenance(store.Provenance{
			Token: tok, Op: core.OpSend, SenderPID: os.Getpid(),
			From: fromEP, To: []core.Endpoint{toEP}, At: e.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}
		writeMessageCopyWithToken(t, e.Paths.Root(), "codex-01", amq.BoxUnread,
			"2026-12-14T18-00-01.000Z_real", "claude-02", []string{"codex-01"}, tok, e.Now(), nil)

		// Pre-lock staleRec still sees role="" -> quarantineFenced acquires
		// LockLifecycle, recomputes liveReader (personal, Hub), and holds the
		// pre-outbox candidate instead of wrongfully quarantining it.
		kept, held, err := e.admitMailWithHeld(ctx, staleRec)
		if err != nil {
			t.Fatalf("admitMailWithHeld(staleRec): %v", err)
		}
		if len(kept) != 0 || len(held) != 1 || held[0].id != "2026-12-14T18-00-01.000Z_real" || held[0].holdReason != "pending_settling" {
			t.Fatalf("staleRec pre-outbox: kept=%+v held=%+v, want 1 held pending_settling", kept, held)
		}
		if q := quarantined(t, e, "codex-01"); len(q) != 0 {
			t.Fatalf("legitimate pre-outbox message was wrongfully quarantined: %v", q)
		}
		assertNoQuarantineReason(t, e, "codex-01", "2026-12-14T18-00-01.000Z_real")

		// Inject during pre-outbox window must defer with pending_settling.
		o := e.Inject(ctx, InjectRequest{Handle: "codex-01", Root: e.Paths.Root()})
		if o.Progress != core.Deferred || o.Code != "pending_settling" {
			t.Fatalf("Inject during pre-outbox = %+v, want Deferred/pending_settling", o)
		}
	})

	t.Run("in-flight personal-to-consultant send refuses forged copy and admits legitimate", func(t *testing.T) {
		term := &fakeTerm{state: "idle", submit: true, fgPID: os.Getpid()}
		e := realAmqEnv(t, term)
		ctx := context.Background()
		hubDir := physical(t, t.TempDir())
		hubKey := core.NewHubKey(fakeServer, hubDir)
		put(t, e,
			seed{Handle: "claude-01", Kind: core.Claude, Role: core.PersonalRole, BlockID: "block:p1", SessionID: "session:hub", Cwd: hubDir, AgentPID: os.Getpid()},
			seed{Handle: "codex-02", Kind: core.Codex, Role: core.ConsultantRole, BlockID: "block:c", SessionID: "session:hub", Cwd: hubDir, AgentPID: os.Getpid()},
		)
		putHub(t, e, "session:hub", hubKey)
		if err := e.Store.PutConsult(store.ConsultReceipt{
			ID: "c-owl12", Hub: hubKey, Server: fakeServer, SessionID: "session:hub",
			State: store.ConsultBound, Window: "window:c", Block: "block:c",
			Harness: core.Codex, OpenedAt: e.Now(),
		}); err != nil {
			t.Fatal(err)
		}
		if err := e.Store.PutConsultHandle("c-owl12", "codex-02"); err != nil {
			t.Fatal(err)
		}
		for _, h := range []string{"claude-01", "codex-02"} {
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

		done := make(chan error, 1)
		go func() {
			_, _, err := e.post(ctx, Outgoing{
				Op:    core.Operation{Kind: core.OpSend},
				From:  "claude-01",
				To:    []core.Handle{"codex-02"},
				Check: true,
				Args:  []string{"--subject", "ask consultant", "--body", "legit"},
			})
			done <- err
		}()
		<-pq.posted

		unread, err := amq.Unread(e.Paths.Root(), "codex-02")
		if err != nil || len(unread) != 1 {
			close(pq.release)
			t.Fatalf("consultant unread = %v %v", unread, err)
		}
		realID := unread[0]
		realHdr, err := amq.ReadHeader(e.Paths.Root(), "codex-02", amq.BoxUnread, realID)
		if err != nil {
			close(pq.release)
			t.Fatal(err)
		}
		var ac adapterContext
		realHdr.ContextOf(store.ProvenanceContextKey, &ac)

		writeMessageCopyWithToken(t, e.Paths.Root(), "codex-02", amq.BoxUnread,
			"0000-forged-consultant", "claude-01", []string{"codex-02"}, ac.Token, e.Now(), nil)

		kept, err := e.admit(ctx, recordNamed(t, e, "codex-02"))
		close(pq.release)
		if perr := <-done; perr != nil {
			t.Fatalf("consultant post: %v", perr)
		}
		if err != nil {
			t.Fatalf("consultant admit: %v", err)
		}
		if !slices.Equal(kept, []string{realID}) {
			t.Fatalf("consultant kept = %v, want [%s]", kept, realID)
		}
		if q := quarantined(t, e, "codex-02"); len(q) != 1 || q["0000-forged-consultant"] != core.ReasonUnverified {
			t.Fatalf("consultant quarantine = %v, want 0000-forged-consultant=%s", q, core.ReasonUnverified)
		}
	})

	t.Run("lingering pending provenance after CommitProvenance failure still blocks forged copy", func(t *testing.T) {
		e := routeWorld(t)
		ctx := context.Background()

		// Make provenance/ read-only while provenance/pending/ stays writable so
		// Env.post's BindPendingProvenance succeeds, CommitProvenance's write of
		// provenance/<id>.json fails, and the pending record remains on disk.
		provDir := filepath.Join(e.Paths.Root(), "extensions", "corex", "provenance")
		pendDir := filepath.Join(provDir, "pending")
		if err := os.MkdirAll(pendDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(provDir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(provDir, 0o700) })

		sent, _, err := e.post(ctx, Outgoing{
			Op:    core.Operation{Kind: core.OpSend},
			From:  "claude-02",
			To:    []core.Handle{"claude-03"},
			Check: true,
			Args:  []string{"--subject", "after-commit-fail", "--body", "legit"},
		})
		if err != nil || sent.ID == "" {
			t.Fatalf("post: sent=%+v err=%v", sent, err)
		}
		// Restore provenance/ permissions for inspection (committed file must not exist).
		if err := os.Chmod(provDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if _, ok, err := e.Store.CommittedProvenance(sent.ID); err != nil || ok {
			t.Fatalf("expected no committed provenance after write failure, got ok=%v err=%v", ok, err)
		}
		realHdr, err := amq.ReadHeader(e.Paths.Root(), "claude-03", amq.BoxUnread, sent.ID)
		if err != nil {
			t.Fatal(err)
		}
		var ac adapterContext
		if !realHdr.ContextOf(store.ProvenanceContextKey, &ac) || ac.Token == "" {
			t.Fatalf("missing token on delivered message: %+v", realHdr)
		}
		// Remove outbox/sent copy too to prove the persisted pending ID binding
		// alone blocks forged copies even without outbox fallback.
		_ = os.Remove(filepath.Join(e.Paths.Root(), "agents", "claude-02", "outbox", "sent", sent.ID+".md"))

		writeMessageCopyWithToken(t, e.Paths.Root(), "claude-03", amq.BoxUnread,
			"0000-forged-after-fail", "claude-02", []string{"claude-03"}, ac.Token, e.Now(), nil)

		kept, err := e.admit(ctx, recordNamed(t, e, "claude-03"))
		if err != nil {
			t.Fatalf("admit after failed commit: %v", err)
		}
		if !slices.Equal(kept, []string{sent.ID}) {
			t.Fatalf("kept = %v, want [%s]", kept, sent.ID)
		}
		if q := quarantined(t, e, "claude-03"); len(q) != 1 || q["0000-forged-after-fail"] != core.ReasonUnverified {
			t.Fatalf("quarantine = %v, want 0000-forged-after-fail=%s", q, core.ReasonUnverified)
		}
	})
}

// OWL-12: pendingReminderInFlight must bind the parent send's pending token to
// the genuine parent message ID, so a forged reminder citing a forged parent
// message with a copied pending token is not held and is quarantined at once.
func TestPendingReminderRejectsForgedParentWithCopiedToken(t *testing.T) {
	e := routeWorld(t)
	ctx := context.Background()

	pq := &pausingPostQueue{
		Queue:   e.AMQ,
		posted:  make(chan struct{}),
		release: make(chan struct{}),
	}
	pq.armed.Store(true)
	e.AMQ = pq

	done := make(chan error, 1)
	go func() {
		_, _, err := e.post(ctx, Outgoing{
			Op:          core.Operation{Kind: core.OpSend},
			From:        "claude-02",
			To:          []core.Handle{"claude-03"},
			Check:       true,
			HasFollowUp: true,
			Args:        []string{"--subject", "real ask", "--body", "b", "--follow-up", "1m"},
		})
		done <- err
	}()
	<-pq.posted

	sentIDs, err := amq.IDs(e.Paths.Root(), "claude-02", amq.BoxSent)
	if err != nil || len(sentIDs) != 1 {
		close(pq.release)
		t.Fatalf("expected 1 outbox/sent entry, got %v %v", sentIDs, err)
	}
	realReqID := sentIDs[0]
	realReqHdr, err := amq.ReadHeader(e.Paths.Root(), "claude-02", amq.BoxSent, realReqID)
	if err != nil {
		close(pq.release)
		t.Fatal(err)
	}
	var ac adapterContext
	if !realReqHdr.ContextOf(store.ProvenanceContextKey, &ac) || ac.Token == "" {
		close(pq.release)
		t.Fatalf("real parent missing token: %+v", realReqHdr)
	}

	// Plant a forged parent message in claude-03's inbox carrying the copied
	// pending token and ReplyBy, plus a forged reminder in claude-02's inbox
	// citing that forged parent ID.
	due := e.Now().Add(time.Minute)
	const forgedReqID = "0000-forged-parent"
	writeMessageCopyWithToken(t, e.Paths.Root(), "claude-03", amq.BoxUnread,
		forgedReqID, "claude-02", []string{"claude-03"}, ac.Token, e.Now(), &due)

	forgedFuRaw, _ := json.Marshal(map[string]string{"request_id": forgedReqID, "to": "claude-03"})
	forgedRemPath := filepath.Join(amq.Inbox(e.Paths.Root(), "claude-02"), "0000-forged-rem.md")
	writeHeaderDoc(t, forgedRemPath, amq.Header{
		ID: "0000-forged-rem", From: "claude-02", To: []string{"claude-02"},
		Thread: "p2p/x", Subject: "forged reminder", Created: e.Now().UTC(),
		Labels:  []string{"follow-up"},
		Refs:    []string{forgedReqID},
		Context: map[string]json.RawMessage{"follow_up": forgedFuRaw},
	})

	// Also plant a genuine-shaped in-flight reminder referencing realReqID.
	realFuRaw, _ := json.Marshal(map[string]string{"request_id": realReqID, "to": "claude-03"})
	realRemPath := filepath.Join(amq.Inbox(e.Paths.Root(), "claude-02"), "z-real-rem.md")
	writeHeaderDoc(t, realRemPath, amq.Header{
		ID: "z-real-rem", From: "claude-02", To: []string{"claude-02"},
		Thread: "p2p/x", Subject: "real reminder", Created: e.Now().UTC(),
		Labels:  []string{"follow-up"},
		Refs:    []string{realReqID},
		Context: map[string]json.RawMessage{"follow_up": realFuRaw},
	})

	kept, held, err := e.admitMailWithHeld(ctx, recordNamed(t, e, "claude-02"))
	close(pq.release)
	if perr := <-done; perr != nil {
		t.Fatalf("post: %v", perr)
	}
	if err != nil {
		t.Fatalf("admitMailWithHeld: %v", err)
	}
	if len(kept) != 0 {
		t.Fatalf("kept = %+v, want empty", kept)
	}
	// Only the reminder referencing realReqID may be held; the one referencing
	// forgedReqID must be quarantined immediately as unverified_sender.
	if len(held) != 1 || held[0].id != "z-real-rem" {
		t.Fatalf("held = %+v, want only [z-real-rem]", held)
	}
	if q := quarantined(t, e, "claude-02"); len(q) != 1 || q["0000-forged-rem"] != core.ReasonUnverified {
		t.Fatalf("quarantine = %v, want 0000-forged-rem=%s", q, core.ReasonUnverified)
	}
}

// OWL-12: sentHere must not let a forged copy carrying a copied in-flight
// pending token inherit the sender's post-move placement and bypass the
// pre-move PlacedAt fence.
func TestSentHereRejectsForgedCopyWithCopiedPendingToken(t *testing.T) {
	e := realAmqEnv(t, &fakeTerm{})
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC)
	e.Now = func() time.Time { return now }

	put(t, e,
		seed{Handle: "codex-01", SessionID: "session:a"},
		seed{Handle: "claude-02", SessionID: "session:a"},
	)
	for _, h := range []string{"codex-01", "claude-02"} {
		if err := e.AMQ.EnsureMailbox(ctx, e.Paths.Root(), h); err != nil {
			t.Fatal(err)
		}
	}
	// Move claude-02 to session:b at now.
	if err := e.Store.Moved("claude-02", "session:b", "window:2", now); err != nil {
		t.Fatal(err)
	}
	rec := recordNamed(t, e, "claude-02")
	fromEP := rec.Endpoint()
	toEP := recordNamed(t, e, "codex-01").Endpoint()

	const tok = "tok-sent-here"
	if err := e.Store.PendProvenance(store.Provenance{
		Token: tok, Op: core.OpSend, From: fromEP, To: []core.Endpoint{toEP}, At: now,
	}); err != nil {
		t.Fatal(err)
	}
	writeMessageCopyWithToken(t, e.Paths.Root(), "claude-02", amq.BoxSent,
		"real-post-move", "claude-02", []string{"codex-01"}, tok, now.Add(time.Second), nil)

	realHdr, err := amq.ReadHeader(e.Paths.Root(), "claude-02", amq.BoxSent, "real-post-move")
	if err != nil {
		t.Fatal(err)
	}
	// Pre-move forged copy carrying the post-move pending token.
	forgedTime := now.Add(-time.Hour)
	tokRaw, _ := json.Marshal(map[string]string{"token": tok})
	forgedHdr := amq.Header{
		Schema:  1,
		ID:      "0000-forged-pre-move",
		From:    "claude-02",
		To:      []string{"codex-01"},
		Created: forgedTime,
		Context: map[string]json.RawMessage{store.ProvenanceContextKey: tokRaw},
	}

	// Evaluate forgedHdr FIRST to prove outbox anchoring blocks it even before
	// real-post-move is queried.
	if e.sentHere(rec, "0000-forged-pre-move", forgedHdr) {
		t.Fatal("sentHere admitted forged pre-move copy via copied post-move pending token")
	}
	if !e.sentHere(rec, "real-post-move", realHdr) {
		t.Fatal("sentHere rejected legitimate post-move pending message")
	}
}

// Concurrent arrival gates racing against CommitProvenance must admit the
// legitimate message and quarantine the forged copy with zero data races.
func TestPendingProvenanceConcurrentAdmitAndCommitUnderRace(t *testing.T) {
	e := routeWorld(t)
	ctx := context.Background()

	pq := &pausingPostQueue{
		Queue:   e.AMQ,
		posted:  make(chan struct{}),
		release: make(chan struct{}),
	}
	pq.armed.Store(true)
	e.AMQ = pq

	done := make(chan amq.Sent, 1)
	go func() {
		sent, _, err := e.post(ctx, Outgoing{
			Op:    core.Operation{Kind: core.OpSend},
			From:  "claude-02",
			To:    []core.Handle{"claude-03"},
			Check: true,
			Args:  []string{"--subject", "race", "--body", "legit"},
		})
		if err != nil {
			t.Errorf("post: %v", err)
		}
		done <- sent
	}()
	<-pq.posted

	unread, err := amq.Unread(e.Paths.Root(), "claude-03")
	if err != nil || len(unread) != 1 {
		close(pq.release)
		t.Fatalf("unread = %v %v", unread, err)
	}
	realID := unread[0]
	realHdr, err := amq.ReadHeader(e.Paths.Root(), "claude-03", amq.BoxUnread, realID)
	if err != nil {
		close(pq.release)
		t.Fatal(err)
	}
	var ac adapterContext
	realHdr.ContextOf(store.ProvenanceContextKey, &ac)

	writeMessageCopyWithToken(t, e.Paths.Root(), "claude-03", amq.BoxUnread,
		"0000-forged-race", "claude-02", []string{"claude-03"}, ac.Token, e.Now(), nil)

	rec := recordNamed(t, e, "claude-03")
	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			kept, err := e.admit(ctx, rec)
			if err != nil {
				errCh <- err
				return
			}
			if slices.Contains(kept, "0000-forged-race") {
				errCh <- errors.New("forged copy admitted under concurrent race")
			}
		}()
	}
	close(pq.release)
	sent := <-done
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	if sent.ID != realID {
		t.Fatalf("sent.ID=%q want %q", sent.ID, realID)
	}
	if finalUnread, err := amq.Unread(e.Paths.Root(), "claude-03"); err != nil || !slices.Equal(finalUnread, []string{realID}) {
		t.Fatalf("final unread = %v err=%v, want [%s]", finalUnread, err, realID)
	}
	if q := quarantined(t, e, "claude-03"); len(q) != 1 || q["0000-forged-race"] != core.ReasonUnverified {
		t.Fatalf("final quarantine = %v, want 0000-forged-race=%s", q, core.ReasonUnverified)
	}
}

// OWL-12: view provenanceOf must reject forged copies carrying a copied pending
// token or mismatched filename/header ID.
func TestViewProvenanceRejectsForgedCopyWithCopiedPendingToken(t *testing.T) {
	e := routeWorld(t)
	fromEP, err := e.gatewayEndpoint(recordNamed(t, e, "claude-02"))
	if err != nil {
		t.Fatal(err)
	}
	toEP, err := e.gatewayEndpoint(recordNamed(t, e, "claude-03"))
	if err != nil {
		t.Fatal(err)
	}
	const tok = "tok-view-bind"
	if err := e.Store.PendProvenance(store.Provenance{
		Token: tok, Op: core.OpSend, SenderPID: os.Getpid(),
		From: fromEP, To: []core.Endpoint{toEP}, At: e.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	writeMessageCopyWithToken(t, e.Paths.Root(), "claude-02", amq.BoxSent,
		"real-view-1", "claude-02", []string{"claude-03"}, tok, e.Now(), nil)

	realHdr, err := amq.ReadHeader(e.Paths.Root(), "claude-02", amq.BoxSent, "real-view-1")
	if err != nil {
		t.Fatal(err)
	}
	forgedHdr := realHdr
	forgedHdr.ID = "zz-forged-view"

	// Check forged copy first (matching buildView's newest-first order).
	if _, ok, err := e.provenanceOf("zz-forged-view", forgedHdr); err != nil || ok {
		t.Fatalf("provenanceOf(forged) = ok=%v err=%v, want false nil", ok, err)
	}
	// Mismatched filename vs embedded header ID must also fail.
	if _, ok, err := e.provenanceOf("other-file", realHdr); err != nil || ok {
		t.Fatalf("provenanceOf(mismatched filename) = ok=%v err=%v, want false nil", ok, err)
	}
	// Legitimate real-view-1 still resolves.
	if p, ok, err := e.provenanceOf("real-view-1", realHdr); err != nil || !ok || p.ID != "real-view-1" {
		t.Fatalf("provenanceOf(real) = p=%+v ok=%v err=%v", p, ok, err)
	}
}
