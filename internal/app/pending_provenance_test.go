package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
	writeMessageCopyWithContent(t, root, handle, box, id, from, to, "p2p/x", "forged copy", "forged body\n", token, created, replyBy)
}

func writeMessageCopyWithContent(t *testing.T, root, handle string, box amq.Box, id, from string, to []string, thread, subject, body, token string, created time.Time, replyBy *time.Time) {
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
		"thread":  thread,
		"subject": subject,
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
	if body != "" && !strings.HasSuffix(body, "\n") {
		body += "\n"
	}
	if err := os.WriteFile(filepath.Join(dir, id+".md"), []byte("---json\n"+string(hdr)+"\n---\n"+body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// deliveredWithForgedOutbox delivers fault-1 (no genuine outbox copy), then
// simulates a rogue raw-amq send writing a forged copy F into the sender's
// outbox before returning an error from Queue.Post.
type deliveredWithForgedOutbox struct {
	Queue
	forgedID *string
}

func (q deliveredWithForgedOutbox) Post(ctx context.Context, root, verb string, args ...string) (amq.Sent, []byte, error) {
	sent, out, err := deliveredThenKilled{q.Queue}.Post(ctx, root, verb, args...)
	hdr, rerr := amq.ReadHeader(root, "claude-03", amq.BoxUnread, "fault-1")
	if rerr == nil {
		var ac adapterContext
		if hdr.ContextOf(store.ProvenanceContextKey, &ac) && ac.Token != "" {
			fctx, _ := withToken(nil, ac.Token)
			forged, _, ferr := q.Queue.Post(ctx, root, "send", "--me", "claude-02", "--to", "claude-03",
				"--subject", "forged outbox", "--body", "spoof", "--context", string(fctx))
			if ferr == nil && q.forgedID != nil {
				*q.forgedID = forged.ID
			}
		}
	}
	return sent, out, err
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

		// A byte-identical replay under a distinct id after realID was bound
		// must also be quarantined.
		writeMessageCopyWithContent(t, e.Paths.Root(), "claude-03", amq.BoxUnread,
			"0000-forged-identical", "claude-02", []string{"claude-03"},
			realHdr.Thread, realHdr.Subject, "real\n", ac.Token, e.Now(), nil)
		kept, err = e.admit(ctx, recordNamed(t, e, "claude-03"))
		if err != nil {
			close(pq.release)
			t.Fatalf("admit byte-identical replay: %v", err)
		}
		if !slices.Equal(kept, []string{realID}) {
			close(pq.release)
			t.Fatalf("kept after byte-identical replay = %v, want [%s]", kept, realID)
		}
		if q := quarantined(t, e, "claude-03"); q["0000-forged-identical"] != core.ReasonUnverified {
			close(pq.release)
			t.Fatalf("byte-identical replay quarantine = %v, want 0000-forged-identical=%s", q, core.ReasonUnverified)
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

		// Drain immediately (even before outbox/sent settles): only realID
		// drains and unblocks --wait-for drained, while 0000-forged-wait is
		// quarantined immediately.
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
		if doc.Count != 1 || len(doc.Drained) != 1 || doc.Drained[0]["id"] != realID {
			t.Fatalf("drain output = %s, want only realID=%s", out.String(), realID)
		}
		res := <-done
		if res.err != nil || res.sent.ID != realID {
			t.Fatalf("--wait-for drained failed: sent=%+v err=%v, want id=%s", res.sent, res.err, realID)
		}
		if q := quarantined(t, e, "claude-03"); len(q) != 1 || q["0000-forged-wait"] != core.ReasonUnverified {
			t.Fatalf("quarantine = %v, want 0000-forged-wait=%s", q, core.ReasonUnverified)
		}
	})

	t.Run("pre-outbox window admits legitimate immediately and quarantines forged copy sorting first without outbox copy", func(t *testing.T) {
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
		thread := amq.P2PThread("claude-02", []string{"claude-03"})
		if err := e.Store.PendProvenance(store.Provenance{
			Token: tok, ContentSHA256: store.PendingContentDigest("real subject", thread, []byte("real body")),
			Op: core.OpSend, SenderPID: os.Getpid(),
			From: fromEP, To: []core.Endpoint{toEP}, At: e.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}
		// Both forged (sorting earlier!) and real messages are in inbox/new
		// while outbox/sent has not been written yet.
		writeMessageCopyWithToken(t, e.Paths.Root(), "claude-03", amq.BoxUnread,
			"0000-forged-early", "claude-02", []string{"claude-03"}, tok, e.Now(), nil)
		writeMessageCopyWithContent(t, e.Paths.Root(), "claude-03", amq.BoxUnread,
			"2026-12-14T18-00-00.000Z_real", "claude-02", []string{"claude-03"},
			thread, "real subject", "real body\n", tok, e.Now(), nil)

		rec := recordNamed(t, e, "claude-03")
		kept, held, err := e.admitMailWithHeld(ctx, rec)
		if err != nil {
			t.Fatalf("pre-outbox admitMailWithHeld: %v", err)
		}
		if len(held) != 0 {
			t.Fatalf("pre-outbox held = %+v, want empty", held)
		}
		if len(kept) != 1 || kept[0].id != "2026-12-14T18-00-00.000Z_real" {
			t.Fatalf("pre-outbox kept = %+v, want only real message", kept)
		}
		if q := quarantined(t, e, "claude-03"); len(q) != 1 || q["0000-forged-early"] != core.ReasonUnverified {
			t.Fatalf("pre-outbox quarantine = %v, want 0000-forged-early=%s", q, core.ReasonUnverified)
		}

		// Even a byte-identical forged copy arriving afterwards is rejected
		// because the first admission bound pending/<tok>.id to real.
		writeMessageCopyWithContent(t, e.Paths.Root(), "claude-03", amq.BoxUnread,
			"0000-forged-replay", "claude-02", []string{"claude-03"},
			thread, "real subject", "real body\n", tok, e.Now(), nil)
		kept, held, err = e.admitMailWithHeld(ctx, rec)
		if err != nil {
			t.Fatalf("replay admitMailWithHeld: %v", err)
		}
		if len(held) != 0 || len(kept) != 1 || kept[0].id != "2026-12-14T18-00-00.000Z_real" {
			t.Fatalf("replay kept=%+v held=%+v, want only real", kept, held)
		}
		if q := quarantined(t, e, "claude-03"); q["0000-forged-replay"] != core.ReasonUnverified {
			t.Fatalf("replay quarantine = %v, want 0000-forged-replay=%s", q, core.ReasonUnverified)
		}
	})

	t.Run("concurrent Join role transition during pending window keeps legitimate message and drops prepared reason", func(t *testing.T) {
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

		const tok = "tok-pending-join"
		thread := amq.P2PThread("claude-02", []string{"codex-01"})
		if err := e.Store.PendProvenance(store.Provenance{
			Token: tok, ContentSHA256: store.PendingContentDigest("hello", thread, []byte("world")),
			Op: core.OpSend, SenderPID: os.Getpid(),
			From: fromEP, To: []core.Endpoint{toEP}, At: e.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}
		writeMessageCopyWithContent(t, e.Paths.Root(), "codex-01", amq.BoxUnread,
			"2026-12-14T18-00-01.000Z_real", "claude-02", []string{"codex-01"},
			thread, "hello", "world\n", tok, e.Now(), nil)

		// Pre-lock staleRec sees role="" -> quarantineFenced acquires
		// LockLifecycle, recomputes liveReader (personal, Hub), re-judges via
		// pending provenance, admits the message, and drops the prepared reason.
		kept, held, err := e.admitMailWithHeld(ctx, staleRec)
		if err != nil {
			t.Fatalf("admitMailWithHeld(staleRec): %v", err)
		}
		if len(held) != 0 || len(kept) != 1 || kept[0].id != "2026-12-14T18-00-01.000Z_real" {
			t.Fatalf("staleRec pending: kept=%+v held=%+v, want 1 kept real", kept, held)
		}
		if q := quarantined(t, e, "codex-01"); len(q) != 0 {
			t.Fatalf("legitimate pending message was wrongfully quarantined: %v", q)
		}
		assertNoQuarantineReason(t, e, "codex-01", "2026-12-14T18-00-01.000Z_real")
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

	t.Run("lingering pending provenance after CommitProvenance failure blocks distinct and byte-identical forged copies", func(t *testing.T) {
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
		// and content digest block forged copies even without outbox.
		_ = os.Remove(filepath.Join(e.Paths.Root(), "agents", "claude-02", "outbox", "sent", sent.ID+".md"))

		writeMessageCopyWithToken(t, e.Paths.Root(), "claude-03", amq.BoxUnread,
			"0000-forged-after-fail", "claude-02", []string{"claude-03"}, ac.Token, e.Now(), nil)
		writeMessageCopyWithContent(t, e.Paths.Root(), "claude-03", amq.BoxUnread,
			"0000-forged-identical", "claude-02", []string{"claude-03"},
			realHdr.Thread, realHdr.Subject, "legit\n", ac.Token, e.Now(), nil)

		kept, err := e.admit(ctx, recordNamed(t, e, "claude-03"))
		if err != nil {
			t.Fatalf("admit after failed commit: %v", err)
		}
		if !slices.Equal(kept, []string{sent.ID}) {
			t.Fatalf("kept = %v, want [%s]", kept, sent.ID)
		}
		if q := quarantined(t, e, "claude-03"); len(q) != 2 || q["0000-forged-after-fail"] != core.ReasonUnverified || q["0000-forged-identical"] != core.ReasonUnverified {
			t.Fatalf("quarantine = %v, want both forged copies=%s", q, core.ReasonUnverified)
		}
	})

	t.Run("in-flight reply send matches default ReplySubject and orig thread while rejecting forged copy", func(t *testing.T) {
		e := routeWorld(t)
		ctx := context.Background()

		origSent, _, err := e.post(ctx, Outgoing{
			Op:    core.Operation{Kind: core.OpSend},
			From:  "claude-03",
			To:    []core.Handle{"claude-02"},
			Check: true,
			Args:  []string{"--thread", "topic/owl12", "--subject", "question", "--body", "ask"},
		})
		if err != nil {
			t.Fatalf("orig post: %v", err)
		}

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
				Op:      core.Operation{Kind: core.OpReply},
				From:    "claude-02",
				ReplyTo: origSent.ID,
				Check:   true,
				Args:    []string{"--body", "answer"},
			})
			if err != nil {
				t.Errorf("reply post: %v", err)
			}
			done <- sent
		}()
		<-pq.posted

		unread, err := amq.Unread(e.Paths.Root(), "claude-03")
		if err != nil || len(unread) != 1 {
			close(pq.release)
			t.Fatalf("reply unread = %v %v", unread, err)
		}
		replyID := unread[0]
		replyHdr, err := amq.ReadHeader(e.Paths.Root(), "claude-03", amq.BoxUnread, replyID)
		if err != nil {
			close(pq.release)
			t.Fatal(err)
		}
		var ac adapterContext
		replyHdr.ContextOf(store.ProvenanceContextKey, &ac)

		writeMessageCopyWithContent(t, e.Paths.Root(), "claude-03", amq.BoxUnread,
			"0000-forged-reply", "claude-02", []string{"claude-03"},
			"topic/owl12", "Re: question", "forged answer\n", ac.Token, e.Now(), nil)

		kept, err := e.admit(ctx, recordNamed(t, e, "claude-03"))
		close(pq.release)
		sent := <-done
		if err != nil {
			t.Fatalf("reply admit: %v", err)
		}
		if sent.ID != replyID || !slices.Equal(kept, []string{replyID}) {
			t.Fatalf("reply kept=%v sent=%s, want [%s]", kept, sent.ID, replyID)
		}
		if q := quarantined(t, e, "claude-03"); len(q) != 1 || q["0000-forged-reply"] != core.ReasonUnverified {
			t.Fatalf("reply quarantine = %v, want 0000-forged-reply=%s", q, core.ReasonUnverified)
		}
	})
}

// OWL-12 (S1-1 / S1-4): Delivery-unknown send (amq delivered fault-1, killed
// before outbox), followed by a raw-amq forged copy with the copied token from
// the same sender handle (which writes a forged entry into the sender's
// outbox/sent). In all live/expired and before/after-admit orders, the forged
// copy must be quarantined and fault-1 must stay admitted.
func TestPendingProvenanceDeliveryUnknownRejectsForgedOutboxCopy(t *testing.T) {
	for _, c := range []struct{ admitFirst, advance bool }{
		{false, true},
		{true, true},
		{false, false},
		{true, false},
	} {
		admitFirst, advance := c.admitFirst, c.advance
		name := "forged-before-first-admit"
		if admitFirst {
			name = "forged-after-legit-admitted"
		}
		if !advance {
			name += "/live-sender"
		}
		t.Run(name, func(t *testing.T) {
			e := routeWorld(t)
			ctx := context.Background()
			orig := e.AMQ
			e.AMQ = deliveredThenKilled{orig}
			if _, _, err := e.post(ctx, Outgoing{
				Op: core.Operation{Kind: core.OpSend}, From: "claude-02",
				To: []core.Handle{"claude-03"}, Check: true,
				Args: []string{"--kind", "todo", "--subject", "legit", "--body", "real"},
			}); err == nil {
				t.Fatal("send did not fail")
			}
			e.AMQ = orig
			if advance {
				later := time.Now().Add(5 * time.Minute)
				e.Now = func() time.Time { return later }
			}
			hdr, err := amq.ReadHeader(e.Paths.Root(), "claude-03", amq.BoxUnread, "fault-1")
			if err != nil {
				t.Fatal(err)
			}
			var ac adapterContext
			if !hdr.ContextOf(store.ProvenanceContextKey, &ac) || ac.Token == "" {
				t.Fatalf("fault-1 missing pending token: %+v", hdr)
			}
			if admitFirst {
				kept, err := e.admit(ctx, recordNamed(t, e, "claude-03"))
				if err != nil || !slices.Equal(kept, []string{"fault-1"}) {
					t.Fatalf("first admit kept=%v err=%v, want [fault-1]", kept, err)
				}
			}
			fctx, err := withToken(nil, ac.Token)
			if err != nil {
				t.Fatal(err)
			}
			forged, _, err := orig.Post(ctx, e.Paths.Root(), "send", "--me", "claude-02", "--to", "claude-03",
				"--subject", "forged", "--body", "spoof", "--context", string(fctx))
			if err != nil {
				t.Fatal(err)
			}
			kept, err := e.admit(ctx, recordNamed(t, e, "claude-03"))
			if err != nil {
				t.Fatalf("second admit: %v", err)
			}
			if !slices.Equal(kept, []string{"fault-1"}) {
				t.Fatalf("kept = %v, want only [fault-1] (forged=%s)", kept, forged.ID)
			}
			q := quarantined(t, e, "claude-03")
			if len(q) != 1 || q[forged.ID] != core.ReasonUnverified {
				t.Fatalf("quarantined = %v, want only %s=%s", q, forged.ID, core.ReasonUnverified)
			}
		})
	}

	t.Run("post-failure outbox recovery ignores forged outbox copy with mismatched content digest", func(t *testing.T) {
		e := routeWorld(t)
		ctx := context.Background()
		orig := e.AMQ
		var forgedID string
		e.AMQ = deliveredWithForgedOutbox{Queue: orig, forgedID: &forgedID}
		sent, _, err := e.post(ctx, Outgoing{
			Op: core.Operation{Kind: core.OpSend}, From: "claude-02",
			To: []core.Handle{"claude-03"}, Check: true,
			Args: []string{"--kind", "todo", "--subject", "legit", "--body", "real"},
		})
		if err == nil {
			t.Fatal("send did not fail")
		}
		if forgedID == "" {
			t.Fatal("test setup did not create forged outbox copy")
		}
		if sent.ID != "" {
			t.Fatalf("Env.post recovered forged outbox id %q instead of rejecting mismatched content digest", sent.ID)
		}
		if _, ok, cerr := e.Store.CommittedProvenance(forgedID); cerr != nil || ok {
			t.Fatalf("committed provenance written for forged outbox id %s: ok=%v err=%v", forgedID, ok, cerr)
		}
		e.AMQ = orig
		kept, err := e.admit(ctx, recordNamed(t, e, "claude-03"))
		if err != nil {
			t.Fatalf("admit: %v", err)
		}
		if !slices.Equal(kept, []string{"fault-1"}) {
			t.Fatalf("kept = %v, want [fault-1]", kept)
		}
		if q := quarantined(t, e, "claude-03"); len(q) != 1 || q[forgedID] != core.ReasonUnverified {
			t.Fatalf("quarantined = %v, want %s=%s", q, forgedID, core.ReasonUnverified)
		}
	})
}

// OWL-12 (S1-2 / S1-4): Delivery-unknown send after sender exit / grace expiry
// must still reject a planted forged copy sorting before fault-1 and admit
// fault-1 without false quarantine.
func TestPendingProvenanceDeliveryUnknownRejectsPlantedForgedSortingFirst(t *testing.T) {
	e := routeWorld(t)
	ctx := context.Background()
	orig := e.AMQ
	e.AMQ = deliveredThenKilled{orig}
	if _, _, err := e.post(ctx, Outgoing{
		Op: core.Operation{Kind: core.OpSend}, From: "claude-02",
		To: []core.Handle{"claude-03"}, Check: true,
		Args: []string{"--kind", "todo", "--subject", "legit", "--body", "real"},
	}); err == nil {
		t.Fatal("send did not fail")
	}
	e.AMQ = orig
	later := time.Now().Add(5 * time.Minute)
	e.Now = func() time.Time { return later }
	hdr, err := amq.ReadHeader(e.Paths.Root(), "claude-03", amq.BoxUnread, "fault-1")
	if err != nil {
		t.Fatal(err)
	}
	var ac adapterContext
	if !hdr.ContextOf(store.ProvenanceContextKey, &ac) || ac.Token == "" {
		t.Fatalf("fault-1 missing pending token: %+v", hdr)
	}
	writeMessageCopyWithToken(t, e.Paths.Root(), "claude-03", amq.BoxUnread,
		"0000-forged-before", "claude-02", []string{"claude-03"}, ac.Token, e.Now(), nil)

	kept, err := e.admit(ctx, recordNamed(t, e, "claude-03"))
	if err != nil {
		t.Fatalf("admit: %v", err)
	}
	if !slices.Equal(kept, []string{"fault-1"}) {
		t.Fatalf("kept = %v, want [fault-1]", kept)
	}
	if q := quarantined(t, e, "claude-03"); len(q) != 1 || q["0000-forged-before"] != core.ReasonUnverified {
		t.Fatalf("quarantined = %v, want 0000-forged-before=%s", q, core.ReasonUnverified)
	}
}

// OWL-12 (S1-2): Read-only lookup paths (exposed, sentHere, view provenanceOf,
// trace maySeeParty) must never write pending/<token>.id as a side effect.
func TestPendingProvenanceReadOnlyPathsNeverClaimBinding(t *testing.T) {
	e := routeWorld(t)
	ctx := context.Background()
	orig := e.AMQ
	e.AMQ = deliveredThenKilled{orig}
	if _, _, err := e.post(ctx, Outgoing{
		Op: core.Operation{Kind: core.OpSend}, From: "claude-02",
		To: []core.Handle{"claude-03"}, Check: true,
		Args: []string{"--kind", "todo", "--subject", "legit", "--body", "real"},
	}); err == nil {
		t.Fatal("send did not fail")
	}
	e.AMQ = orig

	hdr, err := amq.ReadHeader(e.Paths.Root(), "claude-03", amq.BoxUnread, "fault-1")
	if err != nil {
		t.Fatal(err)
	}
	var ac adapterContext
	if !hdr.ContextOf(store.ProvenanceContextKey, &ac) || ac.Token == "" {
		t.Fatalf("missing pending token: %+v", hdr)
	}

	// Plant a byte-identical forged copy in inbox/new and outbox/sent so even
	// its ContentSHA256 matches: read-only paths must still never create .id.
	const cloneID = "0000-forged-identical"
	writeMessageCopyWithContent(t, e.Paths.Root(), "claude-03", amq.BoxUnread,
		cloneID, "claude-02", []string{"claude-03"}, hdr.Thread, hdr.Subject, "real\n", ac.Token, e.Now(), nil)
	writeMessageCopyWithContent(t, e.Paths.Root(), "claude-02", amq.BoxSent,
		cloneID, "claude-02", []string{"claude-03"}, hdr.Thread, hdr.Subject, "real\n", ac.Token, e.Now(), nil)

	cloneUnreadHdr, err := amq.ReadHeader(e.Paths.Root(), "claude-03", amq.BoxUnread, cloneID)
	if err != nil {
		t.Fatal(err)
	}
	cloneSentHdr, err := amq.ReadHeader(e.Paths.Root(), "claude-02", amq.BoxSent, cloneID)
	if err != nil {
		t.Fatal(err)
	}

	_ = e.exposed("claude-03", located{id: cloneID, box: amq.BoxUnread, header: cloneUnreadHdr})
	_ = e.sentHere(recordNamed(t, e, "claude-02"), cloneID, cloneSentHdr)
	if _, _, err := e.provenanceOf("claude-03", amq.BoxUnread, cloneID, cloneUnreadHdr); err != nil {
		t.Fatalf("provenanceOf: %v", err)
	}
	ts := traceScope{
		m:      managed{e: e, rec: recordNamed(t, e, "claude-02"), root: e.Paths.Root()},
		traced: located{id: cloneID, box: amq.BoxSent, header: cloneSentHdr},
	}
	_ = ts.maySeeParty("claude-03", ts.traced)

	// No .id binding file may have been created by any of the read-only paths.
	pendDir := filepath.Join(e.Paths.Root(), "extensions", "corex", "provenance", "pending")
	entries, err := os.ReadDir(pendDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, ent := range entries {
		if strings.HasSuffix(ent.Name(), ".id") {
			t.Fatalf("read-only path created pending binding sidecar %s", ent.Name())
		}
	}

	// Once fault-1 is bound, every read-only path and admit reject cloneID.
	if err := e.Store.BindPendingProvenance(ac.Token, "fault-1"); err != nil {
		t.Fatal(err)
	}
	if err := e.exposed("claude-03", located{id: cloneID, box: amq.BoxUnread, header: cloneUnreadHdr}); !errors.Is(err, ErrRefused) {
		t.Fatalf("exposed(cloneID) after bind = %v, want ErrRefused", err)
	}
	if _, ok, err := e.provenanceOf("claude-03", amq.BoxUnread, cloneID, cloneUnreadHdr); err != nil || ok {
		t.Fatalf("provenanceOf(cloneID) after bind = ok=%v err=%v, want false nil", ok, err)
	}
	kept, err := e.admit(ctx, recordNamed(t, e, "claude-03"))
	if err != nil || !slices.Equal(kept, []string{"fault-1"}) {
		t.Fatalf("admit after bind: kept=%v err=%v, want [fault-1]", kept, err)
	}
	if q := quarantined(t, e, "claude-03"); len(q) != 1 || q[cloneID] != core.ReasonUnverified {
		t.Fatalf("quarantine after bind = %v, want %s=%s", q, cloneID, core.ReasonUnverified)
	}
}

// OWL-12: pendingReminderInFlight must bind the parent send's pending token to
// the genuine parent message content and ID, so a forged reminder citing a
// forged parent message with a copied pending token is not held and is
// quarantined at once.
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
	thread := amq.P2PThread("claude-02", []string{"codex-01"})
	if err := e.Store.PendProvenance(store.Provenance{
		Token: tok, ContentSHA256: store.PendingContentDigest("post-move", thread, []byte("real")),
		Op: core.OpSend, From: fromEP, To: []core.Endpoint{toEP}, At: now,
	}); err != nil {
		t.Fatal(err)
	}
	writeMessageCopyWithContent(t, e.Paths.Root(), "claude-02", amq.BoxSent,
		"real-post-move", "claude-02", []string{"codex-01"},
		thread, "post-move", "real\n", tok, now.Add(time.Second), nil)

	realHdr, err := amq.ReadHeader(e.Paths.Root(), "claude-02", amq.BoxSent, "real-post-move")
	if err != nil {
		t.Fatal(err)
	}
	// Pre-move forged copy carrying the post-move pending token.
	forgedTime := now.Add(-time.Hour)
	writeMessageCopyWithToken(t, e.Paths.Root(), "claude-02", amq.BoxSent,
		"0000-forged-pre-move", "claude-02", []string{"codex-01"}, tok, forgedTime, nil)
	forgedHdr, err := amq.ReadHeader(e.Paths.Root(), "claude-02", amq.BoxSent, "0000-forged-pre-move")
	if err != nil {
		t.Fatal(err)
	}

	// Evaluate forgedHdr FIRST to prove content digest blocks it even before
	// real-post-move is queried, and without claiming.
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
// token or mismatched filename/header ID without claiming.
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
	thread := amq.P2PThread("claude-02", []string{"claude-03"})
	if err := e.Store.PendProvenance(store.Provenance{
		Token: tok, ContentSHA256: store.PendingContentDigest("view subject", thread, []byte("view body")),
		Op: core.OpSend, SenderPID: os.Getpid(),
		From: fromEP, To: []core.Endpoint{toEP}, At: e.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	writeMessageCopyWithContent(t, e.Paths.Root(), "claude-02", amq.BoxSent,
		"real-view-1", "claude-02", []string{"claude-03"}, thread, "view subject", "view body\n", tok, e.Now(), nil)
	writeMessageCopyWithToken(t, e.Paths.Root(), "claude-02", amq.BoxSent,
		"zz-forged-view", "claude-02", []string{"claude-03"}, tok, e.Now(), nil)

	realHdr, err := amq.ReadHeader(e.Paths.Root(), "claude-02", amq.BoxSent, "real-view-1")
	if err != nil {
		t.Fatal(err)
	}
	forgedHdr, err := amq.ReadHeader(e.Paths.Root(), "claude-02", amq.BoxSent, "zz-forged-view")
	if err != nil {
		t.Fatal(err)
	}

	// Check forged copy first (matching buildView's newest-first order).
	if _, ok, err := e.provenanceOf("claude-02", amq.BoxSent, "zz-forged-view", forgedHdr); err != nil || ok {
		t.Fatalf("provenanceOf(forged) = ok=%v err=%v, want false nil", ok, err)
	}
	// Mismatched filename vs embedded header ID must also fail.
	if _, ok, err := e.provenanceOf("claude-02", amq.BoxSent, "other-file", realHdr); err != nil || ok {
		t.Fatalf("provenanceOf(mismatched filename) = ok=%v err=%v, want false nil", ok, err)
	}
	// Legitimate real-view-1 still resolves.
	if p, ok, err := e.provenanceOf("claude-02", amq.BoxSent, "real-view-1", realHdr); err != nil || !ok || p.Token != tok {
		t.Fatalf("provenanceOf(real) = p=%+v ok=%v err=%v", p, ok, err)
	}
}
