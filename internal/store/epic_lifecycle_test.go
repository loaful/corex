package store

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A lifecycle lists each hand-back Seq once, whichever entry it is: the same
// report noted again replaces its entry, wherever it is; another digest
// under a Seq already given one panics, as a Seq keeps its digest.
// LatestHandBack is the entry of the highest Seq.
func TestNoteHandBackKeepsOneDigestPerSeq(t *testing.T) {
	at := time.Date(2026, 11, 15, 9, 0, 0, 0, time.UTC)
	var l EpicLifecycle
	if _, ok := l.LatestHandBack(); ok {
		t.Fatal("an empty lifecycle has a latest hand-back")
	}
	l.NoteHandBack(HandBack{Seq: 1, Digest: "sha256:a", At: at})
	l.NoteHandBack(HandBack{Seq: 2, Digest: "sha256:b", At: at})
	l.NoteHandBack(HandBack{Seq: 1, Digest: "sha256:a", At: at, By: "codex-01"})
	if len(l.HandBacks) != 2 || l.HandBacks[0].By != "codex-01" || l.State != EpicHandBack {
		t.Fatalf("hand-backs %+v, state %q", l.HandBacks, l.State)
	}
	if latest, ok := l.LatestHandBack(); !ok || latest.Seq != 2 {
		t.Fatalf("latest %+v %v", latest, ok)
	}
	defer func() {
		if r := recover(); r == nil || !strings.Contains(r.(string), "seq 2 already has digest sha256:b") {
			t.Fatalf("another digest under seq 2: %v; hand-backs %+v", r, l.HandBacks)
		}
	}()
	l.NoteHandBack(HandBack{Seq: 2, Digest: "sha256:c", At: at})
}

// EpicOps lists every op record of a kind, none before any is written, and
// fails on one it cannot read rather than skip it; DeleteEpicOp removes one,
// and one already gone is not an error.
func TestEpicOpsListsEveryRecordOrFails(t *testing.T) {
	s := Store{P: Paths{Home: t.TempDir()}}
	if ops, err := s.EpicOps(EpicOpOpen); err != nil || ops != nil {
		t.Fatalf("no records: %+v %v", ops, err)
	}
	for _, r := range []EpicOpRecord{
		{Kind: EpicOpOpen, OpID: "a", RequestHash: "sha256:1", State: EpicCreating},
		{Kind: EpicOpOpen, OpID: "b", RequestHash: "sha256:2", State: EpicPartialStart, SessionID: "session:b"},
		{Kind: EpicOpClose, OpID: "c", RequestHash: "sha256:3", State: EpicClosing, SessionID: "session:b"},
	} {
		if err := s.PutEpicOp(r); err != nil {
			t.Fatal(err)
		}
	}
	ops, err := s.EpicOps(EpicOpOpen)
	if err != nil || len(ops) != 2 {
		t.Fatalf("open records: %+v %v", ops, err)
	}
	if err := s.DeleteEpicOp(EpicOpOpen, "a"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteEpicOp(EpicOpOpen, "a"); err != nil {
		t.Fatalf("deleting a record already gone: %v", err)
	}
	if ops, _ := s.EpicOps(EpicOpOpen); len(ops) != 1 || ops[0].OpID != "b" {
		t.Fatalf("after the delete: %+v", ops)
	}
	if err := os.WriteFile(filepath.Join(s.P.epicOps(), "open-bad.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.EpicOps(EpicOpOpen); err == nil {
		t.Fatal("an unreadable record was skipped")
	}
}

// PutEpicStopIfNone puts back the stop a message ended only while no stop
// stands: a stop set since stands as it is, and the stop put back is kept as
// written.
func TestPutEpicStopIfNoneKeepsAStandingStop(t *testing.T) {
	s := Store{P: Paths{Home: t.TempDir()}}
	at := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	own := EpicStop{SessionID: "session:1", By: "claude-01", At: at}
	if err := s.PutEpicStopIfNone(own); err != nil {
		t.Fatal(err)
	}
	if st, ok, err := s.EpicStop("session:1"); err != nil || !ok || !st.Same(own) {
		t.Fatalf("the stop put back on none: %+v %v %v", st, ok, err)
	}
	later := EpicStop{SessionID: "session:1", By: "claude-01", At: at.Add(time.Hour)}
	if err := s.PutEpicStop(later); err != nil {
		t.Fatal(err)
	}
	if err := s.PutEpicStopIfNone(own); err != nil {
		t.Fatal(err)
	}
	if st, ok, err := s.EpicStop("session:1"); err != nil || !ok || !st.Same(later) {
		t.Fatalf("the stop set since: %+v %v %v", st, ok, err)
	}
}

// A stop set again after its clear is another stop, though it is set by one
// hand at one time: the epoch the store gives each stop keeps a stale clear
// from lifting the stop that replaced the one it expected.
func TestAStopSetAgainIsAnotherStop(t *testing.T) {
	s := Store{P: Paths{Home: t.TempDir()}}
	ctx := context.Background()
	at := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
	st := EpicStop{SessionID: "session:1", By: "claude-01", At: at}
	if err := s.PutEpicStop(st); err != nil {
		t.Fatal(err)
	}
	first, ok, err := s.EpicStop("session:1")
	if err != nil || !ok || first.Epoch != 1 {
		t.Fatalf("the first stop: %+v %v %v", first, ok, err)
	}
	if err := s.EndEpicStop(ctx, "session:1", StopClearer{Agent: "claude-01"}, at.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := s.PutEpicStop(st); err != nil {
		t.Fatal(err)
	}
	second, ok, err := s.EpicStop("session:1")
	if err != nil || !ok || second.Epoch != first.Epoch+2 {
		t.Fatalf("the stop set again: %+v %v %v (the clear took the epoch between)", second, ok, err)
	}
	if end, ok, err := s.EpicStopEnd("session:1"); err != nil || !ok || end.Epoch != first.Epoch+1 {
		t.Fatalf("the clear's epoch: %+v %v %v", end, ok, err)
	}
	if second.Same(first) {
		t.Fatalf("the stop set again is the stop it replaced: %+v", second)
	}
	cleared, _, err := s.EndEpicStopIf(ctx, "session:1", first, StopClearer{Agent: "claude-01"}, at.Add(2*time.Minute))
	if err != nil || cleared {
		t.Fatalf("a clear expecting the stop that ended: cleared %v, err %v", cleared, err)
	}
	if cur, ok, err := s.EpicStop("session:1"); err != nil || !ok || cur.Epoch != second.Epoch {
		t.Fatalf("the stop after the stale clear: %+v %v %v", cur, ok, err)
	}
	// The stop put back as the very stop it was keeps its epoch: a message
	// that was not mailed puts back what it ended, and the fence of the reply
	// that ended it still accepts it.
	if err := s.EndEpicStop(ctx, "session:1", StopClearer{Agent: "claude-01"}, at.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := s.PutEpicStopIfNone(second); err != nil {
		t.Fatal(err)
	}
	if cur, ok, err := s.EpicStop("session:1"); err != nil || !ok || !cur.Same(second) || cur.Epoch != second.Epoch {
		t.Fatalf("the stop put back: %+v %v %v", cur, ok, err)
	}
}

// PutEpicLifecycle persists closed_hand_back_seq and closed_hand_back_digest
// only on a closed Epic with a complete positive pin, omits both on unpinned
// closes, reads pre-upgrade lifecycle.json files without them cleanly as zero,
// and rejects half-pins, negative seqs, or pins on non-closed states.
func TestEpicLifecycleClosePinPersistenceAndValidation(t *testing.T) {
	s := Store{P: Paths{Home: t.TempDir()}}
	at := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	digest := HandBackDigest("## Review queue\n- S1 merged\n")

	pinned := EpicLifecycle{
		SessionID:            "session:pinned",
		State:                EpicClosed,
		CloseOpID:            "op-pinned",
		ClosedHandBackSeq:    2,
		ClosedHandBackDigest: digest,
		ClosedAt:             &at,
		UpdatedAt:            at,
	}
	if err := s.PutEpicLifecycle(pinned); err != nil {
		t.Fatalf("put pinned closed lifecycle: %v", err)
	}
	got, ok, err := s.EpicLifecycle("session:pinned")
	if err != nil || !ok || got.ClosedHandBackSeq != 2 || got.ClosedHandBackDigest != digest {
		t.Fatalf("read pinned closed lifecycle: %+v %v %v", got, ok, err)
	}
	pinnedDoc := docAt(t, s.P.lifecyclePath("session:pinned"))
	if pinnedDoc["closed_hand_back_seq"] != float64(2) || pinnedDoc["closed_hand_back_digest"] != digest {
		t.Fatalf("pinned lifecycle JSON: %+v", pinnedDoc)
	}

	unpinned := EpicLifecycle{
		SessionID: "session:unpinned",
		State:     EpicClosed,
		CloseOpID: "op-unpinned",
		ClosedAt:  &at,
		UpdatedAt: at,
	}
	if err := s.PutEpicLifecycle(unpinned); err != nil {
		t.Fatalf("put unpinned closed lifecycle: %v", err)
	}
	unpinnedDoc := docAt(t, s.P.lifecyclePath("session:unpinned"))
	if _, has := unpinnedDoc["closed_hand_back_seq"]; has {
		t.Errorf("unpinned lifecycle JSON leaked closed_hand_back_seq: %+v", unpinnedDoc)
	}
	if _, has := unpinnedDoc["closed_hand_back_digest"]; has {
		t.Errorf("unpinned lifecycle JSON leaked closed_hand_back_digest: %+v", unpinnedDoc)
	}

	// Backward compatibility: older lifecycle.json lacking the new fields reads cleanly as zero.
	legacyPath := s.P.lifecyclePath("session:legacy")
	if err := os.MkdirAll(filepath.Dir(legacyPath), 0o700); err != nil {
		t.Fatal(err)
	}
	legacyBytes, err := json.Marshal(map[string]any{
		"session_id":  "session:legacy",
		"state":       EpicClosed,
		"close_op_id": "op-legacy",
		"closed_at":   at,
		"updated_at":  at,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyPath, legacyBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	legacy, ok, err := s.EpicLifecycle("session:legacy")
	if err != nil || !ok || legacy.State != EpicClosed || legacy.CloseOpID != "op-legacy" || legacy.ClosedHandBackSeq != 0 || legacy.ClosedHandBackDigest != "" {
		t.Fatalf("read legacy closed lifecycle: %+v %v %v", legacy, ok, err)
	}

	// Store invariant: reject half-pins, negative seq, and pins on non-closed states.
	for name, bad := range map[string]EpicLifecycle{
		"seq without digest": {SessionID: "session:bad", State: EpicClosed, ClosedHandBackSeq: 1, UpdatedAt: at},
		"digest without seq": {SessionID: "session:bad", State: EpicClosed, ClosedHandBackDigest: digest, UpdatedAt: at},
		"negative seq":       {SessionID: "session:bad", State: EpicClosed, ClosedHandBackSeq: -1, ClosedHandBackDigest: digest, UpdatedAt: at},
		"non-closed opened":  {SessionID: "session:bad", State: EpicOpened, ClosedHandBackSeq: 1, ClosedHandBackDigest: digest, UpdatedAt: at},
		"non-closed hb":      {SessionID: "session:bad", State: EpicHandBack, ClosedHandBackSeq: 1, ClosedHandBackDigest: digest, UpdatedAt: at},
	} {
		if err := s.PutEpicLifecycle(bad); err == nil {
			t.Errorf("%s: PutEpicLifecycle succeeded, want validation error", name)
		}
	}
}
