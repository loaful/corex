package app

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
)

func piHeartbeatWorld(t *testing.T) (Env, *fakeTerm, agent, *time.Time) {
	t.Helper()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	ft := &fakeTerm{
		state:   "working",
		windows: map[string]string{"block:pi": "window:1", "block:mate": "window:1"},
		fgs: map[string]rex.Process{
			"block:pi":   {PID: os.Getpid(), Name: "pi"},
			"block:mate": {PID: os.Getpid(), Name: "pi"},
		},
	}
	e := realAmqEnv(t, ft)
	e.Now = func() time.Time { return now }
	rec := seed{
		Handle: "pi-07", Kind: core.Pi, Server: "unix:///fake.sock",
		BlockID: "block:pi", SessionID: "session:s", WindowID: "window:1",
		AgentPID: os.Getpid(), AgentSessionID: "sid-pi7",
		AdoptedAt: now, FirstAdoptedAt: now,
	}
	planted := plant(t, e, rec)
	if err := e.AMQ.EnsureMailbox(context.Background(), e.Paths.Root(), "pi-07"); err != nil {
		t.Fatal(err)
	}
	return e, ft, planted, &now
}

// A live Pi agent making mid-turn tool or sub-turn progress past max_quiet (15m)
// stays InTurn/working without incrementing Seq, whereas a genuinely hung Pi
// turn with no progress (even while EventMail rescans keep running) degrades to
// stale_quiet / absent at 15m.
func TestPiPostToolHeartbeatKeepsLongTurnWorkingWithoutMaskingHungTurn(t *testing.T) {
	ctx := context.Background()
	loc := Location{Server: "unix:///fake.sock", Block: "block:pi"}
	in := HookInput{SessionID: "sid-pi7", AgentPID: os.Getpid()}

	t.Run("mid-turn heartbeats keep a >15m turn working without bumping Seq", func(t *testing.T) {
		e, _, rec, now := piHeartbeatWorld(t)
		if _, err := e.Hook(ctx, EventPrompt, core.Pi, loc, in); err != nil {
			t.Fatal(err)
		}
		for _, step := range []time.Duration{5 * time.Minute, 5 * time.Minute, 5 * time.Minute, 5 * time.Minute} {
			*now = now.Add(step)
			r, err := e.Hook(ctx, EventPostTool, core.Pi, loc, in)
			if err != nil {
				t.Fatalf("post-tool-use at %v: %v", *now, err)
			}
			if r != (Reply{}) {
				t.Fatalf("pi post-tool-use returned non-empty reply: %+v", r)
			}
		}
		// 20 minutes after prompt, last heartbeat was at 20m; advance 2m more (22m total, 2m quiet).
		*now = now.Add(2 * time.Minute)
		tr, ok, err := e.Store.Turn(rec.Handle)
		if err != nil || !ok {
			t.Fatalf("Turn: ok=%v err=%v", ok, err)
		}
		if tr.Phase != core.TurnWorking || tr.Seq != 1 {
			t.Fatalf("want TurnWorking Seq=1, got %+v", tr)
		}
		wantAt := now.Add(-2 * time.Minute)
		if !tr.At.Equal(wantAt) {
			t.Fatalf("Turn.At = %v, want %v", tr.At, wantAt)
		}
		snap, err := e.assessActivity(ctx, activityRequest{Agent: &rec, Policy: NoScreen})
		if err != nil {
			t.Fatal(err)
		}
		inTurn, ok := snap.Activity.(core.InTurn)
		if !ok || !inTurn.Backed || inTurn.Source != core.SignalTurnLedger {
			t.Fatalf("after 22m with heartbeats: want backed InTurn, got %#v", snap.Activity)
		}
		if obs := core.ActivityObservationFrom(snap.Activity, *now); obs.State != core.StateWorking {
			t.Fatalf("wire activity state = %q, want %q", obs.State, core.StateWorking)
		}

		// Once progress stops, the turn still expires at max_quiet (15m after last heartbeat).
		*now = wantAt.Add(15 * time.Minute)
		snap, err = e.assessActivity(ctx, activityRequest{Agent: &rec, Policy: NoScreen})
		if err != nil {
			t.Fatal(err)
		}
		unk, ok := snap.Activity.(core.Unknown)
		if !ok || unk.Why != string(core.WhyStaleQuiet) {
			t.Fatalf("after 15m quiet: want Unknown(stale_quiet), got %#v", snap.Activity)
		}
		if obs := core.ActivityObservationFrom(snap.Activity, *now); obs.State != core.StateAbsent {
			t.Fatalf("wire activity state after max_quiet = %q, want %q", obs.State, core.StateAbsent)
		}
	})

	t.Run("hung turn degrades at 15m even while mail rescans continue", func(t *testing.T) {
		e, _, rec, now := piHeartbeatWorld(t)
		start := *now
		if _, err := e.Hook(ctx, EventPrompt, core.Pi, loc, in); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 30; i++ {
			*now = now.Add(30 * time.Second)
			if _, err := e.Hook(ctx, EventMail, core.Pi, loc, HookInput{SessionID: "sid-pi7", AgentPID: os.Getpid(), Idle: false}); err != nil {
				t.Fatal(err)
			}
		}
		tr, ok, err := e.Store.Turn(rec.Handle)
		if err != nil || !ok || !tr.At.Equal(start) || tr.Seq != 1 {
			t.Fatalf("EventMail must not refresh Turn.At: got %+v (want At=%v)", tr, start)
		}
		snap, err := e.assessActivity(ctx, activityRequest{Agent: &rec, Policy: NoScreen})
		if err != nil {
			t.Fatal(err)
		}
		unk, ok := snap.Activity.(core.Unknown)
		if !ok || unk.Why != string(core.WhyStaleQuiet) {
			t.Fatalf("hung Pi turn after 15m: want Unknown(stale_quiet), got %#v", snap.Activity)
		}
		if obs := core.ActivityObservationFrom(snap.Activity, *now); obs.State != core.StateAbsent {
			t.Fatalf("hung Pi wire state = %q, want %q", obs.State, core.StateAbsent)
		}
	})
}

// Pi's EventPostTool never opens an absent turn, never reopens a settled
// TurnIdle turn, ignores another session's or foreign process's callback, and
// never moves Turn.At backwards.
func TestPiPostToolDoesNotReopenSettledOrAbsentTurn(t *testing.T) {
	ctx := context.Background()
	loc := Location{Server: "unix:///fake.sock", Block: "block:pi"}
	in := HookInput{SessionID: "sid-pi7", AgentPID: os.Getpid()}

	e, _, rec, now := piHeartbeatWorld(t)

	// 1. Absent turn ledger: stays absent.
	if r, err := e.Hook(ctx, EventPostTool, core.Pi, loc, in); err != nil || r != (Reply{}) {
		t.Fatalf("absent turn: r=%+v err=%v", r, err)
	}
	if tr, ok, err := e.Store.Turn(rec.Handle); err != nil || ok {
		t.Fatalf("post-tool-use opened absent turn: %+v ok=%v err=%v", tr, ok, err)
	}

	// 2. Open turn, then check session mismatch and backwards clock are ignored.
	t0 := *now
	if _, err := e.Hook(ctx, EventPrompt, core.Pi, loc, in); err != nil {
		t.Fatal(err)
	}
	*now = t0.Add(2 * time.Minute)
	if _, err := e.Hook(ctx, EventPostTool, core.Pi, loc, HookInput{SessionID: "sid-other", AgentPID: os.Getpid()}); err != nil {
		t.Fatal(err)
	}
	if tr, ok, _ := e.Store.Turn(rec.Handle); !ok || !tr.At.Equal(t0) || tr.Seq != 1 {
		t.Fatalf("mismatched session updated turn: %+v (want At=%v)", tr, t0)
	}
	// Backwards clock does not roll Turn.At back.
	*now = t0.Add(-time.Minute)
	if _, err := e.Hook(ctx, EventPostTool, core.Pi, loc, in); err != nil {
		t.Fatal(err)
	}
	if tr, ok, _ := e.Store.Turn(rec.Handle); !ok || !tr.At.Equal(t0) || tr.Seq != 1 {
		t.Fatalf("backwards clock moved Turn.At: %+v (want At=%v)", tr, t0)
	}
	// Foreign process does not update turn.
	*now = t0.Add(3 * time.Minute)
	if _, err := e.Hook(ctx, EventPostTool, core.Pi, loc, HookInput{SessionID: "sid-pi7", AgentPID: exitedPID}); err != nil {
		t.Fatal(err)
	}
	if tr, ok, _ := e.Store.Turn(rec.Handle); !ok || !tr.At.Equal(t0) || tr.Seq != 1 {
		t.Fatalf("foreign process updated turn: %+v (want At=%v)", tr, t0)
	}

	// 3. Settle to TurnIdle; late post-tool-use must NOT reopen TurnWorking or bump Seq.
	settledAt := t0.Add(4 * time.Minute)
	*now = settledAt
	if _, err := e.Hook(ctx, EventSettle, core.Pi, loc, HookInput{SessionID: "sid-pi7", AgentPID: os.Getpid(), Outcome: "completed"}); err != nil {
		t.Fatal(err)
	}
	*now = settledAt.Add(time.Minute)
	if r, err := e.Hook(ctx, EventPostTool, core.Pi, loc, in); err != nil || r != (Reply{}) {
		t.Fatalf("late post-tool-use after settle: r=%+v err=%v", r, err)
	}
	tr, ok, err := e.Store.Turn(rec.Handle)
	if err != nil || !ok {
		t.Fatalf("Turn after late post-tool-use: ok=%v err=%v", ok, err)
	}
	if tr.Phase != core.TurnIdle || tr.Seq != 1 || !tr.At.Equal(settledAt) {
		t.Fatalf("late post-tool-use reopened or mutated settled turn: %+v (want TurnIdle Seq=1 At=%v)", tr, settledAt)
	}

	// 4. Stale incarnation turn ledger is never refreshed.
	stale := store.TurnRecord{
		Seq:         5,
		Phase:       core.TurnWorking,
		At:          settledAt,
		Incarnation: store.Incarnation{PID: exitedPID, StartTime: settledAt.Unix()},
		SessionID:   "sid-pi7",
	}
	if err := e.Store.PutTurn(rec.Handle, stale); err != nil {
		t.Fatal(err)
	}
	*now = settledAt.Add(2 * time.Minute)
	if _, err := e.Hook(ctx, EventPostTool, core.Pi, loc, in); err != nil {
		t.Fatal(err)
	}
	if got, ok, _ := e.Store.Turn(rec.Handle); !ok || !got.At.Equal(settledAt) || got.Seq != 5 {
		t.Fatalf("stale incarnation turn mutated: %+v", got)
	}
}

// Pi's EventPostTool returns an empty reply without announcing unread mail,
// consuming undelivered bounces, or taking queued window notes: Pi's own mail,
// settle, and prompt hooks still deliver every one of them intact.
func TestPiPostToolDoesNotLeakOrConsumeNotices(t *testing.T) {
	ctx := context.Background()
	e, _, rec, now := piHeartbeatWorld(t)
	loc := Location{Server: "unix:///fake.sock", Block: "block:pi"}
	in := HookInput{SessionID: "sid-pi7", AgentPID: os.Getpid()}

	// Start a mate in the same session, then depart it so we can send an undelivered message to it.
	mateHandle, _ := startPi(t, e, "block:mate", "sid-mate")
	// Clear the join note? Keep it queued so we also verify window notes survive post-tool-use!
	if err := e.Depart(ctx, Location{Block: "block:mate"}, HookInput{SessionID: "sid-mate"}); err != nil {
		t.Fatal(err)
	}
	// Open Pi's turn (consumes join/leave notes), then queue a fresh window note + unread mail + undelivered send.
	if _, err := e.Hook(ctx, EventPrompt, core.Pi, loc, in); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.AddWindowNote(rec.Handle, "claude-09 (claude) joined your Rex session"); err != nil {
		t.Fatal(err)
	}
	if err := amq.Send(ctx, e.AMQ, e.Paths.Root(), "claude-09", string(rec.Handle), "review", "please check"); err != nil {
		t.Fatal(err)
	}
	if err := amq.Send(ctx, e.AMQ, e.Paths.Root(), string(rec.Handle), string(mateHandle), "ping", "to departed"); err != nil {
		t.Fatal(err)
	}

	*now = now.Add(time.Minute)
	r, err := e.Hook(ctx, EventPostTool, core.Pi, loc, in)
	if err != nil {
		t.Fatal(err)
	}
	if r != (Reply{}) {
		t.Fatalf("post-tool-use leaked reply: %+v", r)
	}
	if rendered, err := Render(core.Pi, EventPostTool, r); err != nil || rendered != "{}\n" {
		t.Fatalf("rendered Pi post-tool-use = %q err=%v, want {}\n", rendered, err)
	}
	if ledger, err := e.Store.Announced(rec.Handle); err != nil || len(ledger.IDs) != 0 {
		t.Fatalf("post-tool-use marked mail announced: %+v err=%v", ledger, err)
	}

	// Unread mail is still delivered by EventMail.
	mailReply, err := e.Hook(ctx, EventMail, core.Pi, loc, in)
	if err != nil || !strings.Contains(mailReply.Notice, "1 unread") {
		t.Fatalf("EventMail did not see unread mail after post-tool-use: %+v err=%v", mailReply, err)
	}
	// Undelivered bounce is still delivered by EventSettle.
	settleReply, err := e.Hook(ctx, EventSettle, core.Pi, loc, HookInput{SessionID: "sid-pi7", AgentPID: os.Getpid(), Outcome: "completed"})
	if err != nil || !strings.Contains(settleReply.Notice, "mail to "+string(mateHandle)) {
		t.Fatalf("EventSettle did not see undelivered bounce after post-tool-use: %+v err=%v", settleReply, err)
	}
	// Queued window note is still delivered by next EventPrompt.
	promptReply, err := e.Hook(ctx, EventPrompt, core.Pi, loc, in)
	if err != nil || !strings.Contains(promptReply.Notice, "claude-09 (claude) joined") {
		t.Fatalf("EventPrompt did not see queued window note after post-tool-use: %+v err=%v", promptReply, err)
	}
}
