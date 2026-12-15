package store

import (
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
)

func TestTurnRecordRoundTripAndForgetIdentityCleanup(t *testing.T) {
	s := testStore(t)
	if _, ok, err := s.Turn("agy-42"); err != nil || ok {
		t.Fatalf("missing turn record: ok=%v err=%v", ok, err)
	}
	want := TurnRecord{
		Seq:         3,
		Phase:       core.TurnWorking,
		At:          t0,
		Incarnation: Incarnation{PID: 4242, StartTime: 987654321},
		SessionID:   "conv-42",
	}
	if err := s.PutTurn("agy-42", want); err != nil {
		t.Fatal(err)
	}
	got, ok, err := s.Turn("agy-42")
	if err != nil || !ok || got.Seq != want.Seq || got.Phase != want.Phase || !got.At.Equal(want.At) || got.Incarnation != want.Incarnation || got.SessionID != want.SessionID {
		t.Fatalf("round trip: got %+v ok=%v err=%v, want %+v", got, ok, err, want)
	}

	// Reject invalid phase on write.
	if err := s.PutTurn("agy-42", TurnRecord{Phase: "bogus", At: t0}); err == nil {
		t.Fatal("invalid turn phase accepted")
	}

	// ForgetIdentity cleans up turn/<handle>.json along with identity state.
	mustIdentity(t, s, Identity{Handle: "agy-42", Kind: core.Agy})
	if err := s.ForgetIdentity("agy-42"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.Turn("agy-42"); err != nil || ok {
		t.Fatalf("ForgetIdentity left turn record behind: ok=%v err=%v", ok, err)
	}
}

func TestTurnRecordClearMissingIsNoOp(t *testing.T) {
	s := testStore(t)
	if err := s.ClearTurn("codex-99"); err != nil {
		t.Fatalf("ClearTurn missing: %v", err)
	}
	if err := s.PutTurn("codex-99", TurnRecord{Seq: 1, Phase: core.TurnIdle, At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := s.ClearTurn("codex-99"); err != nil {
		t.Fatalf("ClearTurn existing: %v", err)
	}
	if _, ok, err := s.Turn("codex-99"); err != nil || ok {
		t.Fatalf("after ClearTurn: ok=%v err=%v", ok, err)
	}
}

func TestTurnRecordPromptStateAndPendingThrashRoundTrip(t *testing.T) {
	s := testStore(t)
	acquired := time.Date(2026, 12, 14, 1, 2, 3, 456, time.UTC)
	want := TurnRecord{
		Seq:         4,
		Phase:       core.TurnIdle,
		At:          t0,
		Incarnation: Incarnation{PID: 5151, StartTime: 123456},
		SessionID:   "claude-sess-1",
		Prompt: &PromptState{
			LeaseEpoch:             2,
			LeaseAcquiredAt:        acquired,
			Gen:                    3,
			PromptID:               "prompt-abc",
			HandBackSeq:            2,
			HandBackDigest:         "sha256:deadbeef",
			HandBackGen:            3,
			UnblockedStopSeen:      true,
			LastStopBlockedByCorex: false,
			GateHalted:             true,
			ForcedStops:            3,
			ThrashQueued:           true,
		},
		PendingThrash: []PendingThrash{
			{
				Key:           "lease:2:123:s:13:claude-sess-1:p:14:pid:prompt-abc",
				EpicSessionID: "session:e",
				Role:          "implementer",
				PromptLabel:   "prompt-abc",
				Count:         3,
			},
		},
	}
	if err := s.PutTurn("claude-01", want); err != nil {
		t.Fatal(err)
	}
	got, ok, err := s.Turn("claude-01")
	if err != nil || !ok {
		t.Fatalf("Turn: ok=%v err=%v", ok, err)
	}
	if got.Prompt == nil || *got.Prompt != *want.Prompt {
		t.Fatalf("Prompt round trip: got %+v, want %+v", got.Prompt, want.Prompt)
	}
	if len(got.PendingThrash) != 1 || got.PendingThrash[0] != want.PendingThrash[0] {
		t.Fatalf("PendingThrash round trip: got %+v, want %+v", got.PendingThrash, want.PendingThrash)
	}
}
