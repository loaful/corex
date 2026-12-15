package store

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
)

func TestLinkAndUnlink(t *testing.T) {
	s := Store{P: Paths{Home: t.TempDir()}}
	p := core.SessionKey{Server: "unix:///rex.sock", SessionID: "session:p"}
	a := core.Link{Personal: p, Epic: core.SessionKey{Server: "unix:///rex.sock", SessionID: "session:a"}}
	b := core.Link{Personal: p, Epic: core.SessionKey{Server: "unix:///rex.sock", SessionID: "session:b"}}
	if links, err := s.Links(); err != nil || len(links) != 0 {
		t.Fatalf("fresh links %v %v", links, err)
	}
	for _, l := range []core.Link{a, b, a} {
		if err := s.PutLink(l); err != nil {
			t.Fatal(err)
		}
	}
	links, err := s.Links()
	if err != nil || len(links) != 2 || links[0] != a || links[1] != b {
		t.Fatalf("links %v %v", links, err)
	}
	if existed, err := s.DeleteLink(a); err != nil || !existed {
		t.Fatalf("unlink: %v %v", existed, err)
	}
	if existed, err := s.DeleteLink(a); err != nil || existed {
		t.Fatalf("second unlink: %v %v", existed, err)
	}
	if links, _ := s.Links(); len(links) != 1 || links[0] != b {
		t.Fatalf("after unlink %v", links)
	}
	// Under the AMQ root's extension area, where amq cleanup leaves it.
	if _, err := os.Stat(filepath.Join(s.P.Root(), "extensions", "corex", "links")); err != nil {
		t.Fatal(err)
	}
	if err := s.PutLink(core.Link{Personal: p}); err == nil {
		t.Fatal("a link without an Epic was recorded")
	}
}

// A message checked before its send returned is found by the token its
// header carries, for its own sender and recipients only; after the commit,
// by its id.
func TestProvenancePendingThenCommitted(t *testing.T) {
	s := Store{P: Paths{Home: t.TempDir()}}
	from := core.Endpoint{Handle: "claude-01", Server: "unix:///rex.sock", SessionID: "session:a"}
	to := core.Endpoint{Handle: "codex-02", Server: "unix:///rex.sock", SessionID: "session:a", Generation: 2}
	p := Provenance{Token: "tok", Op: core.OpSend, From: from, To: []core.Endpoint{to}, At: time.Now()}
	if err := s.PendProvenance(p); err != nil {
		t.Fatal(err)
	}
	got, ok, err := s.ProvenanceOf("m1", "tok", "claude-01", []string{"codex-02"})
	if err != nil || !ok || got.From != from {
		t.Fatalf("pending: %+v %v %v", got, ok, err)
	}
	if op := got.Operation("codex-02"); op.Addressed == nil || *op.Addressed != to || op.System {
		t.Fatalf("operation %+v", op)
	}
	for _, c := range []struct {
		from core.Handle
		to   []string
	}{{"pi-03", []string{"codex-02"}}, {"claude-01", []string{"pi-03"}}, {"claude-01", []string{"codex-02", "pi-03"}}} {
		if _, ok, _ := s.ProvenanceOf("m1", "tok", c.from, c.to); ok {
			t.Errorf("token matched a message from %s to %v", c.from, c.to)
		}
	}
	p.ID = "m1"
	if err := s.CommitProvenance(p); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(s.P.Extensions(), "provenance", "m1.json")); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.ProvenanceOf("m1", "", "", nil); !ok {
		t.Fatal("committed provenance not found by id")
	}
	if _, ok, _ := s.ProvenanceOf("m2", "tok", "claude-01", []string{"codex-02"}); ok {
		t.Fatal("a committed token still vouches for another message")
	}
}

func TestLookupProvenanceDistinguishesCommittedFromPendingAndChecksID(t *testing.T) {
	s := Store{P: Paths{Home: t.TempDir()}}
	from := core.Endpoint{Handle: "claude-01", Server: "unix:///rex.sock", SessionID: "session:a"}
	to := core.Endpoint{Handle: "codex-02", Server: "unix:///rex.sock", SessionID: "session:a"}
	p := Provenance{Token: "tok", Op: core.OpSend, From: from, To: []core.Endpoint{to}, At: time.Now()}
	if err := s.PendProvenance(p); err != nil {
		t.Fatal(err)
	}
	// Pending-only record vouches for admission (ok=true) but is NOT committed (committed=false).
	got, ok, committed, err := s.LookupProvenance("m1", "tok", "claude-01", []string{"codex-02"})
	if err != nil || !ok || committed || got.From != from {
		t.Fatalf("pending lookup: got=%+v ok=%v committed=%v err=%v", got, ok, committed, err)
	}
	// Committed under m1: committed=true for m1, and never matches a different id.
	p.ID = "m1"
	if err := s.CommitProvenance(p); err != nil {
		t.Fatal(err)
	}
	got, ok, committed, err = s.LookupProvenance("m1", "", "", nil)
	if err != nil || !ok || !committed || got.ID != "m1" {
		t.Fatalf("committed lookup: got=%+v ok=%v committed=%v err=%v", got, ok, committed, err)
	}
	// A fileKey collision ("a:b" and "a_b" share filename a_b.json) must not cross-authenticate.
	p2 := p
	p2.ID = "a:b"
	if err := s.CommitProvenance(p2); err != nil {
		t.Fatal(err)
	}
	if _, ok, committed, err := s.LookupProvenance("a_b", "", "", nil); err != nil || ok || committed {
		t.Fatalf("fileKey collision matched wrong id: ok=%v committed=%v err=%v", ok, committed, err)
	}
	if _, ok, committed, err := s.LookupProvenance("", "", "", nil); err != nil || ok || committed {
		t.Fatalf("empty id matched: ok=%v committed=%v err=%v", ok, committed, err)
	}
}

func quarantine(s Store, src string, q Quarantined) (bool, error) {
	if err := s.PrepareQuarantine(q); err != nil {
		return false, err
	}
	return s.MoveToQuarantine(src, q)
}

func quarantineReason(s Store, h core.Handle, id string) (Quarantined, error) {
	var q Quarantined
	b, err := os.ReadFile(filepath.Join(s.quarantineDir(h), fileKey(id)+".json"))
	if err != nil {
		return q, err
	}
	return q, json.Unmarshal(b, &q)
}

func TestQuarantineMovesTheMessage(t *testing.T) {
	s := Store{P: Paths{Home: t.TempDir()}}
	inbox := filepath.Join(s.P.Root(), "agents", "codex", "inbox", "new")
	if err := os.MkdirAll(inbox, 0o700); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(inbox, "m1.md")
	if err := os.WriteFile(src, []byte("---json\n{}\n---\nbody\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	q := Quarantined{ID: "m1", Handle: "codex", From: core.Endpoint{Handle: "claude-01"}, Decision: core.Decision{Reason: core.ReasonCrossEpic}}
	if moved, err := quarantine(s, src, q); err != nil || !moved {
		t.Fatalf("quarantine: %v %v", moved, err)
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Fatalf("still in the inbox: %v", err)
	}
	if ids, _ := s.QuarantinedIDs("codex"); len(ids) != 1 || ids[0] != "m1" {
		t.Fatalf("quarantined %v", ids)
	}
	if r, err := quarantineReason(s, "codex", "m1"); err != nil || r.Decision.Reason != core.ReasonCrossEpic {
		t.Fatalf("reason %+v %v", r, err)
	}
	// Gone already (drained or quarantined by another reader): no move, no
	// reason left behind.
	if moved, err := quarantine(s, filepath.Join(inbox, "m2.md"), Quarantined{ID: "m2", Handle: "codex"}); err != nil || moved {
		t.Fatalf("missing source: %v %v", moved, err)
	}
	if ids, _ := s.QuarantinedIDs("codex"); len(ids) != 1 {
		t.Fatalf("quarantined %v", ids)
	}
	// A second check of a message another one already quarantined leaves
	// that one's reason in place.
	if moved, err := quarantine(s, src, q); err != nil || moved {
		t.Fatalf("second quarantine: %v %v", moved, err)
	}
	if r, err := quarantineReason(s, "codex", "m1"); err != nil || r.Decision.Reason != core.ReasonCrossEpic {
		t.Fatalf("reason after a second check: %+v %v", r, err)
	}
	if _, err := os.Stat(filepath.Join(s.P.Extensions(), "quarantine", "codex", "m2.json")); !os.IsNotExist(err) {
		t.Fatalf("reason left for a missing message: %v", err)
	}
}

func TestPendingProvenanceBindsToSingleMessageID(t *testing.T) {
	from := core.Endpoint{Handle: "claude-01", Server: "unix:///rex.sock", SessionID: "session:a"}
	toA := core.Endpoint{Handle: "codex-02", Server: "unix:///rex.sock", SessionID: "session:a"}
	toB := core.Endpoint{Handle: "pi-03", Server: "unix:///rex.sock", SessionID: "session:a"}

	t.Run("first claim binds pending record write-once and blocks forged copies", func(t *testing.T) {
		s := Store{P: Paths{Home: t.TempDir()}}
		p := Provenance{Token: "tok-1", Op: core.OpSend, From: from, To: []core.Endpoint{toA, toB}, At: time.Now().UTC()}
		if err := s.PendProvenance(p); err != nil {
			t.Fatal(err)
		}
		// Empty id or mismatched sender/recipients (including duplicate recipient
		// forgery) must fail without binding the pending token.
		if _, ok, _, err := s.LookupProvenance("", "tok-1", "claude-01", []string{"codex-02", "pi-03"}); err != nil || ok {
			t.Fatalf("empty id matched pending provenance: ok=%v err=%v", ok, err)
		}
		if _, ok, err := s.PendingProvenanceOf("", "tok-1", "claude-01", []string{"codex-02", "pi-03"}, ""); err != nil || ok {
			t.Fatalf("PendingProvenanceOf empty id matched: ok=%v err=%v", ok, err)
		}
		if _, ok, _, err := s.LookupProvenance("bad-dup", "tok-1", "claude-01", []string{"codex-02", "codex-02"}); err != nil || ok {
			t.Fatalf("duplicate recipients matched: ok=%v err=%v", ok, err)
		}
		if _, ok, _, err := s.LookupProvenance("bad-from", "tok-1", "pi-03", []string{"codex-02", "pi-03"}); err != nil || ok {
			t.Fatalf("wrong sender matched: ok=%v err=%v", ok, err)
		}

		// Legitimate first id binds the pending record.
		got, ok, committed, err := s.LookupProvenance("real-1", "tok-1", "claude-01", []string{"pi-03", "codex-02"})
		if err != nil || !ok || committed || got.ID != "real-1" {
			t.Fatalf("legitimate pending lookup: got=%+v ok=%v committed=%v err=%v", got, ok, committed, err)
		}
		pgot, pok, err := s.PendingProvenanceOf("real-1", "tok-1", "claude-01", []string{"codex-02", "pi-03"}, "")
		if err != nil || !pok || pgot.ID != "real-1" {
			t.Fatalf("PendingProvenanceOf(real-1): got=%+v ok=%v err=%v", pgot, pok, err)
		}
		// Write-once CAS: BindPendingProvenance is idempotent for real-1 and
		// refuses to overwrite an existing binding with a different id.
		if err := s.BindPendingProvenance("tok-1", "real-1"); err != nil {
			t.Fatalf("idempotent BindPendingProvenance(real-1): %v", err)
		}
		if err := s.BindPendingProvenance("tok-1", "forged-2"); err == nil {
			t.Fatal("BindPendingProvenance overwrote existing binding with forged-2")
		}

		// Forged copy with copied token and distinct id is refused by both APIs.
		if _, ok, committed, err := s.LookupProvenance("forged-2", "tok-1", "claude-01", []string{"codex-02", "pi-03"}); err != nil || ok || committed {
			t.Fatalf("forged copy passed LookupProvenance: ok=%v committed=%v err=%v", ok, committed, err)
		}
		if _, ok, err := s.PendingProvenanceOf("forged-2", "tok-1", "claude-01", []string{"codex-02", "pi-03"}, ""); err != nil || ok {
			t.Fatalf("forged copy passed PendingProvenanceOf: ok=%v err=%v", ok, err)
		}

		// Commit removes both pending/<tok>.json and pending/<tok>.id.
		p.ID = "real-1"
		if err := s.CommitProvenance(p); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{s.pendingPath("tok-1"), s.pendingBindPath("tok-1")} {
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("expected %s removed after commit, stat err=%v", path, err)
			}
		}
		got, ok, committed, err = s.LookupProvenance("real-1", "", "", nil)
		if err != nil || !ok || !committed || got.ID != "real-1" {
			t.Fatalf("committed lookup: got=%+v ok=%v committed=%v err=%v", got, ok, committed, err)
		}
		if _, ok, committed, err := s.LookupProvenance("forged-2", "tok-1", "claude-01", []string{"codex-02", "pi-03"}); err != nil || ok || committed {
			t.Fatalf("forged copy matched after commit: ok=%v committed=%v err=%v", ok, committed, err)
		}
	})

	t.Run("content digest rejects forged copies and read-only lookups never claim", func(t *testing.T) {
		s := Store{P: Paths{Home: t.TempDir()}}
		legitDigest := PendingContentDigest("legit", "p2p/claude-01__codex-02", []byte("real body"))
		forgedDigest := PendingContentDigest("forged", "p2p/claude-01__codex-02", []byte("spoof"))
		if legitDigest == forgedDigest {
			t.Fatal("distinct messages produced identical digest")
		}
		// Trailing newline normalization matches amq's body write.
		if got := PendingContentDigest("  legit  ", " p2p/claude-01__codex-02 ", []byte("real body\n")); got != legitDigest {
			t.Fatalf("normalized digest mismatch: got %s want %s", got, legitDigest)
		}

		p := Provenance{Token: "tok-digest", ContentSHA256: legitDigest, Op: core.OpSend, From: from, To: []core.Endpoint{toA}, At: time.Now().UTC()}
		if err := s.PendProvenance(p); err != nil {
			t.Fatal(err)
		}
		if has, err := s.HasPendingProvenance("tok-digest"); err != nil || !has {
			t.Fatalf("HasPendingProvenance = %v, %v; want true, nil", has, err)
		}
		// Distinct-content forged copy is rejected even with claim=true, and
		// never creates pending/<tok>.id.
		if _, ok, _, err := s.LookupProvenanceForMessage("0000-forged", "tok-digest", "claude-01", []string{"codex-02"}, forgedDigest, true); err != nil || ok {
			t.Fatalf("forged digest matched LookupProvenanceForMessage: ok=%v err=%v", ok, err)
		}
		if _, ok, err := s.PendingProvenanceOf("0000-forged", "tok-digest", "claude-01", []string{"codex-02"}, forgedDigest); err != nil || ok {
			t.Fatalf("forged digest matched PendingProvenanceOf: ok=%v err=%v", ok, err)
		}
		if _, err := os.Stat(s.pendingBindPath("tok-digest")); !os.IsNotExist(err) {
			t.Fatalf("failed forged lookup created binding file: %v", err)
		}

		// Read-only lookups (claim=false and PendingProvenanceOf) never write
		// pending/<tok>.id even when the digest matches.
		if _, ok, _, err := s.LookupProvenanceForMessage("0000-replay", "tok-digest", "claude-01", []string{"codex-02"}, legitDigest, false); err != nil || !ok {
			t.Fatalf("read-only matching lookup failed: ok=%v err=%v", ok, err)
		}
		if _, ok, err := s.PendingProvenanceOf("0000-replay", "tok-digest", "claude-01", []string{"codex-02"}, legitDigest); err != nil || !ok {
			t.Fatalf("PendingProvenanceOf matching lookup failed: ok=%v err=%v", ok, err)
		}
		if _, err := os.Stat(s.pendingBindPath("tok-digest")); !os.IsNotExist(err) {
			t.Fatalf("read-only lookup mutated binding file: %v", err)
		}

		// Claiming for real-1 binds pending/<tok>.id write-once; even a
		// byte-identical copy under another id is now refused everywhere.
		got, ok, committed, err := s.LookupProvenanceForMessage("real-1", "tok-digest", "claude-01", []string{"codex-02"}, legitDigest, true)
		if err != nil || !ok || committed || got.ID != "real-1" {
			t.Fatalf("legit claim failed: got=%+v ok=%v committed=%v err=%v", got, ok, committed, err)
		}
		if _, ok, _, err := s.LookupProvenanceForMessage("0000-replay", "tok-digest", "claude-01", []string{"codex-02"}, legitDigest, true); err != nil || ok {
			t.Fatalf("byte-identical replay passed claiming lookup after bind: ok=%v err=%v", ok, err)
		}
		if _, ok, _, err := s.LookupProvenanceForMessage("0000-replay", "tok-digest", "claude-01", []string{"codex-02"}, legitDigest, false); err != nil || ok {
			t.Fatalf("byte-identical replay passed read-only lookup after bind: ok=%v err=%v", ok, err)
		}
		if _, ok, err := s.PendingProvenanceOf("0000-replay", "tok-digest", "claude-01", []string{"codex-02"}, legitDigest); err != nil || ok {
			t.Fatalf("byte-identical replay passed PendingProvenanceOf after bind: ok=%v err=%v", ok, err)
		}
	})

	t.Run("write-once bind survives CommitProvenance write failure", func(t *testing.T) {
		s := Store{P: Paths{Home: t.TempDir()}}
		p := Provenance{Token: "tok-fail", Op: core.OpSend, From: from, To: []core.Endpoint{toA}, At: time.Now().UTC()}
		if err := s.PendProvenance(p); err != nil {
			t.Fatal(err)
		}
		// Force CommitProvenance's writeJSON(provenance/real-1.json) to fail by
		// occupying provenance/real-1.json with a directory.
		if err := os.MkdirAll(s.provenancePath("real-1"), 0o700); err != nil {
			t.Fatal(err)
		}
		p.ID = "real-1"
		if err := s.CommitProvenance(p); err == nil {
			t.Fatal("expected CommitProvenance to fail when committed path is a directory")
		}
		// CommitProvenance bound pending/tok-fail to real-1 before failing, so
		// forged-2 is refused and cannot rebind while real-1 still matches.
		if _, ok, committed, err := s.LookupProvenance("forged-2", "tok-fail", "claude-01", []string{"codex-02"}); err != nil || ok || committed {
			t.Fatalf("forged copy matched after failed commit: ok=%v committed=%v err=%v", ok, committed, err)
		}
		if err := s.BindPendingProvenance("tok-fail", "forged-2"); err == nil {
			t.Fatal("expected rebind to forged-2 after failed commit to fail")
		}
		// Remove directory blocker on provenance/real-1.json so LookupProvenance
		// can read without EISDIR and verify pending fallback still serves real-1.
		if err := os.Remove(s.provenancePath("real-1")); err != nil {
			t.Fatal(err)
		}
		got, ok, committed, err := s.LookupProvenance("real-1", "tok-fail", "claude-01", []string{"codex-02"})
		if err != nil || !ok || committed || got.ID != "real-1" {
			t.Fatalf("real-1 after failed commit: got=%+v ok=%v committed=%v err=%v", got, ok, committed, err)
		}
	})

	t.Run("fileKey collisions and corrupt binding fail closed", func(t *testing.T) {
		s := Store{P: Paths{Home: t.TempDir()}}
		p := Provenance{Token: "tok:a", Op: core.OpSend, From: from, To: []core.Endpoint{toA}, At: time.Now().UTC()}
		if err := s.PendProvenance(p); err != nil {
			t.Fatal(err)
		}
		if err := s.BindPendingProvenance("tok:a", "bound-1"); err != nil {
			t.Fatal(err)
		}
		if _, ok, _, err := s.LookupProvenance("forged-2", "tok:a", "claude-01", []string{"codex-02"}); err != nil || ok {
			t.Fatalf("forged id matched bound pending record: ok=%v err=%v", ok, err)
		}
		if err := s.BindPendingProvenance("tok:a", "other"); err == nil {
			t.Fatal("expected rebinding bound pending provenance to fail")
		}
		if _, ok, _, err := s.LookupProvenance("bound-1", "tok_a", "claude-01", []string{"codex-02"}); err != nil || ok {
			t.Fatalf("fileKey collision matched wrong token: ok=%v err=%v", ok, err)
		}
		got, ok, committed, err := s.LookupProvenance("bound-1", "tok:a", "claude-01", []string{"codex-02"})
		if err != nil || !ok || committed || got.ID != "bound-1" {
			t.Fatalf("bound pending lookup: got=%+v ok=%v committed=%v err=%v", got, ok, committed, err)
		}

		// Corrupt .id sidecar must fail closed with an error rather than re-binding.
		p2 := Provenance{Token: "tok-corrupt", Op: core.OpSend, From: from, To: []core.Endpoint{toA}, At: time.Now().UTC()}
		if err := s.PendProvenance(p2); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(s.pendingBindPath("tok-corrupt"), []byte("{not-json"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, ok, _, err := s.LookupProvenance("m1", "tok-corrupt", "claude-01", []string{"codex-02"}); err == nil || ok {
			t.Fatalf("corrupt binding did not fail closed: ok=%v err=%v", ok, err)
		}
		if err := os.WriteFile(s.pendingBindPath("tok-corrupt"), []byte(`{"token":"tok-corrupt","id":""}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, ok, err := s.PendingProvenanceOf("m1", "tok-corrupt", "claude-01", []string{"codex-02"}, ""); err == nil || ok {
			t.Fatalf("empty-id binding did not fail closed: ok=%v err=%v", ok, err)
		}
	})

	t.Run("concurrent lookup and commit never admit forged id or leave orphan bind file", func(t *testing.T) {
		s := Store{P: Paths{Home: t.TempDir()}}
		legitDigest := PendingContentDigest("legit", "p2p/claude-01__codex-02", []byte("real"))
		forgedDigest := PendingContentDigest("forged", "p2p/claude-01__codex-02", []byte("spoof"))
		for round := 0; round < 30; round++ {
			tok := "tok-race-" + time.Duration(round).String()
			p := Provenance{Token: tok, ContentSHA256: legitDigest, Op: core.OpSend, From: from, To: []core.Endpoint{toA}, At: time.Now().UTC()}
			if err := s.PendProvenance(p); err != nil {
				t.Fatal(err)
			}
			var wg sync.WaitGroup
			errCh := make(chan string, 64)
			for i := 0; i < 6; i++ {
				wg.Add(3)
				go func() {
					defer wg.Done()
					got, ok, _, err := s.LookupProvenanceForMessage("real-1", tok, "claude-01", []string{"codex-02"}, legitDigest, true)
					if err != nil || !ok || got.ID != "real-1" {
						errCh <- "legitimate lookup failed"
					}
				}()
				go func() {
					defer wg.Done()
					if _, ok, _, err := s.LookupProvenanceForMessage("forged-2", tok, "claude-01", []string{"codex-02"}, forgedDigest, true); err != nil || ok {
						errCh <- "forged LookupProvenanceForMessage succeeded"
					}
				}()
				go func() {
					defer wg.Done()
					if _, ok, err := s.PendingProvenanceOf("forged-2", tok, "claude-01", []string{"codex-02"}, forgedDigest); err != nil || ok {
						errCh <- "forged PendingProvenanceOf succeeded"
					}
				}()
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				cp := p
				cp.ID = "real-1"
				if err := s.CommitProvenance(cp); err != nil {
					errCh <- "commit failed: " + err.Error()
				}
			}()
			wg.Wait()
			close(errCh)
			for msg := range errCh {
				t.Fatalf("round %d: %s", round, msg)
			}
			for _, path := range []string{s.pendingPath(tok), s.pendingBindPath(tok)} {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatalf("round %d: orphan pending file left behind: %s (err=%v)", round, path, err)
				}
			}
		}
	})
}
