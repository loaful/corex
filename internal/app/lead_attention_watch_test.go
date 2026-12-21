package app

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
)

// hubHealthWorld attaches a Hub and a live personal agent (claude-09) to
// healthWorld (lead orch-01 on Claude "sid-g", peer codex on Codex "thread-1").
func hubHealthWorld(t *testing.T) (Env, *fakeTerm, agent, Session, *time.Time, string) {
	t.Helper()
	e, term, orch, s, now, _ := healthWorld(t)
	hub := physical(t, t.TempDir())
	hubKey := core.NewHubKey(s.server, hub)
	if err := e.Store.PutEpicLifecycle(store.EpicLifecycle{
		SessionID: s.id, Server: s.server, Hub: hubKey, State: store.EpicOpened,
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.PutSessionPolicy(epicPolicy(s.id, s.server, "", "claude-09", *now)); err != nil {
		t.Fatal(err)
	}
	// Keep orch-01 and claude-09 on live host PIDs so ringHub's Collect does not reap them.
	orchSeed := seedOf(recordOf(t, e, orch.Handle))
	orchSeed.AgentPID = os.Getpid()
	orch = plant(t, e, orchSeed)
	codexSeed := seedOf(recordOf(t, e, "codex"))
	codexSeed.AgentPID = os.Getpid()
	_ = plant(t, e, codexSeed)
	add(t, e, seed{
		Handle: "claude-09", Kind: core.Claude, Role: core.PersonalRole, Server: s.server,
		BlockID: "block:p", SessionID: "session:p", Cwd: hub, AgentPID: os.Getppid(), AdoptedAt: *now,
	})
	if err := e.AMQ.EnsureMailbox(context.Background(), e.Paths.Root(), "claude-09"); err != nil {
		t.Fatal(err)
	}
	return e, term, orch, s, now, hub
}

func claudeRowAt(ts time.Time, text string) string {
	b, _ := json.Marshal(map[string]any{
		"type":      "assistant",
		"uuid":      "u-" + ts.UTC().Format(time.RFC3339Nano),
		"timestamp": ts.UTC().Format(time.RFC3339Nano),
		"message":   map[string]any{"role": "assistant", "content": []map[string]any{{"type": "text", "text": text}}},
	})
	return string(b)
}

func codexRowAt(ts time.Time, text string) string {
	b, _ := json.Marshal(map[string]any{
		"timestamp": ts.UTC().Format(time.RFC3339Nano),
		"ordinal":   1,
		"type":      "response_item",
		"payload":   map[string]any{"type": "message", "role": "assistant", "content": []map[string]any{{"type": "output_text", "text": text}}},
	})
	return string(b)
}

// A fresh stall of the session's lead keeps 1 lead_stalled row and rings once
// (even when a peer notice fails or no other family exists), a member's stall
// keeps none, a stall from before the lead recovered (historical HealthMark.LastStallAt)
// keeps none, a later fresh stall or a new lease epoch keeps a new row, and a
// fenced Epic keeps none.
func TestLeadFreshStallKeptOnceAndRecoveredStallIgnored(t *testing.T) {
	e, term, orch, s, now, hub := hubHealthWorld(t)
	ctx := context.Background()

	// Make both lead and peer appear in-turn (working) via active OSC state.
	term.state = "working"
	claudeFile := filepath.Join(e.TranscriptHome, ".claude/projects/-Users-x--app/sid-g.jsonl")
	setClaudeAt := func(ts time.Time, text string) {
		t.Helper()
		writeClaude(t, e.TranscriptHome, claudeRowAt(ts, text))
		if err := os.Chtimes(claudeFile, ts, ts); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Member (codex) stalls: must keep 0 lead_stalled rows.
	stall1 := (*now).Add(-core.StalledFor - 2*time.Minute).UTC()
	codexFile := writeRollout(t, e.TranscriptHome, codexRowAt(stall1, "member working"))
	if err := os.Chtimes(codexFile, stall1, stall1); err != nil {
		t.Fatal(err)
	}
	codexRec := recordOf(t, e, "codex")
	if err := e.health(ctx, orch, s, codexRec); err != nil {
		t.Fatal(err)
	}
	if rows, rings := attentionRows(t, e, hub); len(rows) != 0 || rings != 0 {
		t.Fatalf("member stall kept/rang: rows=%+v rings=%d", rows, rings)
	}

	// 2. Lead fresh stall: even if peer notice fails (remove codex mailbox),
	// lead_stalled MUST still be kept once and rung once!
	if err := os.RemoveAll(filepath.Join(e.Paths.Root(), "agents", "codex")); err != nil {
		t.Fatal(err)
	}
	setClaudeAt(stall1, "lead stalled")
	_ = e.health(ctx, orch, s, orch)
	// Repeat on same stall: still 1 row, 1 ring.
	_ = e.health(ctx, orch, s, orch)
	rows, rings := attentionRows(t, e, hub)
	if len(rows) != 1 || rows[0].Subject != attentionLeadStalled || rows[0].By != orch.Handle || rings != 1 {
		t.Fatalf("lead stall 1: rows=%+v rings=%d; want 1 lead_stalled and 1 ring", rows, rings)
	}

	// 3. Lead recovers: transcript advances to a fresh row while historical
	// HealthMark.LastStallAt stays set on disk! Must keep NO new row.
	if err := e.Store.PutHealthMark(orch.BlockID, store.HealthMark{
		HealthBy: turnKey(orch), LastStallAt: stall1.Add(-5 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	setClaudeAt((*now).Add(-10*time.Second), "lead recovered")
	if err := e.health(ctx, orch, s, orch); err != nil {
		t.Fatal(err)
	}
	if rows, rings := attentionRows(t, e, hub); len(rows) != 1 || rings != 1 {
		t.Fatalf("recovered lead with historical LastStallAt added row/ring: %d rows, %d rings", len(rows), rings)
	}

	// 4. A later fresh stall at a newer tail.LastAt keeps a 2nd row and rings once.
	*now = (*now).Add(core.StalledFor + 5*time.Minute)
	stall2 := (*now).Add(-core.StalledFor - time.Minute).UTC()
	setClaudeAt(stall2, "lead stalled again")
	_ = e.health(ctx, orch, s, orch)
	if rows, rings := attentionRows(t, e, hub); len(rows) != 2 || rings != 2 {
		t.Fatalf("second fresh stall: %d rows, %d rings; want 2 and 2", len(rows), rings)
	}

	// 5. Same tail.LastAt under a new lease epoch (departed and revived lead) keeps a new row.
	prevLease := leaseOf(t, e, orch.Handle)
	if _, err := e.Store.ReleaseLease(orch.Handle, prevLease.Epoch, store.Departure{Reason: store.DepartSessionEnd, At: *now}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Store.AcquireLease(prevLease, (*now).Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	orch = recordOf(t, e, orch.Handle)
	if orch.lease.Epoch <= prevLease.Epoch {
		t.Fatalf("revived lease epoch did not advance: before=%d after=%d", prevLease.Epoch, orch.lease.Epoch)
	}
	_ = e.health(ctx, orch, s, orch)
	if rows, rings := attentionRows(t, e, hub); len(rows) != 3 || rings != 3 {
		t.Fatalf("new lease epoch stall: %d rows, %d rings; want 3 and 3", len(rows), rings)
	}

	// 6. Fenced Epic (closing.json) keeps no further lead_stalled rows.
	if err := e.Store.MarkClosing(s.id, store.Closing{At: *now}); err != nil {
		t.Fatal(err)
	}
	stall3 := stall2.Add(time.Minute)
	setClaudeAt(stall3, "fenced stall")
	_ = e.health(ctx, orch, s, orch)
	if rows, rings := attentionRows(t, e, hub); len(rows) != 3 || rings != 3 {
		t.Fatalf("fenced Epic kept/rang lead_stalled: %d rows, %d rings", len(rows), rings)
	}
}

// A lead running a long test suite (e.g. 30m, above the old 15m threshold
// and below the 45m core.StalledFor threshold) must not fire lead_stalled.
func TestLeadQuietBelowStalledForDoesNotFireLeadStalled(t *testing.T) {
	e, term, orch, s, now, hub := hubHealthWorld(t)
	ctx := context.Background()
	term.state = "working"
	claudeFile := filepath.Join(e.TranscriptHome, ".claude/projects/-Users-x--app/sid-g.jsonl")
	setClaudeAt := func(ts time.Time, text string) {
		t.Helper()
		writeClaude(t, e.TranscriptHome, claudeRowAt(ts, text))
		if err := os.Chtimes(claudeFile, ts, ts); err != nil {
			t.Fatal(err)
		}
	}

	setClaudeAt((*now).Add(-30*time.Minute).UTC(), "long test suite running")
	if err := e.health(ctx, orch, s, orch); err != nil {
		t.Fatal(err)
	}
	if rows, rings := attentionRows(t, e, hub); len(rows) != 0 || rings != 0 {
		t.Fatalf("lead quiet for 30m fired lead_stalled: rows=%+v rings=%d", rows, rings)
	}

	setClaudeAt((*now).Add(-core.StalledFor).UTC(), "stalled at 45m threshold")
	_ = e.health(ctx, orch, s, orch)
	if rows, rings := attentionRows(t, e, hub); len(rows) != 1 || rows[0].Subject != attentionLeadStalled || rings != 1 {
		t.Fatalf("lead quiet at %s: rows=%+v rings=%d; want 1 lead_stalled and 1 ring", core.StalledFor, rows, rings)
	}
}

// Lead turn_error and turn_limit each keep 1 row per occurrence and ring once;
// turn_limit stays separate from TurnError (F5); normal stop clears both marks;
// members' turn_error and turn_limit keep 0 rows; ForgetIdentity cleans up turn-limit.
func TestLeadTurnErrorAndTurnLimitForwardingAndMemberIgnored(t *testing.T) {
	e, _, orch, s, now, hub := hubHealthWorld(t)
	ctx := context.Background()
	key := core.SessionKey{Server: s.server, SessionID: s.id}

	// Make orch an Antigravity lead so we exercise real Stop hook classification
	// for ERROR, MAX_INVOCATIONS, and NO_TOOL_CALL cleanly.
	orchSeed := seedOf(orch)
	orchSeed.Kind = core.Agy
	orchSeed.AgentSessionID = "conv-lead"
	orch = plant(t, e, orchSeed)
	e.Rex.(*fakeTerm).windows[orch.BlockID] = "window:1"
	leadLoc := Location{Server: s.server, Block: orch.BlockID}

	memberSeed := seedOf(recordOf(t, e, "codex"))
	memberSeed.Kind = core.Agy
	memberSeed.AgentSessionID = "conv-member"
	member := plant(t, e, memberSeed)
	e.Rex.(*fakeTerm).windows[member.BlockID] = "window:1"
	memberLoc := Location{Server: s.server, Block: member.BlockID}

	// 1. Member turn_error & turn_limit -> 0 Hub inbox rows!
	if _, err := e.Hook(ctx, EventStop, core.Agy, memberLoc, HookInput{ConversationID: "conv-member", TerminationReason: "ERROR"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Hook(ctx, EventStop, core.Agy, memberLoc, HookInput{ConversationID: "conv-member", TerminationReason: "MAX_INVOCATIONS"}); err != nil {
		t.Fatal(err)
	}
	e.watchLeadTurnAttention(ctx, key, nil)
	if rows, rings := attentionRows(t, e, hub); len(rows) != 0 || rings != 0 {
		t.Fatalf("member turn error/limit kept/rang: rows=%+v rings=%d", rows, rings)
	}

	// 2. Lead turn_error -> TurnError set, 1 lead_turn_error row & 1 ring (idempotent across repeats).
	*now = (*now).Add(time.Minute)
	if _, err := e.Hook(ctx, EventStop, core.Agy, leadLoc, HookInput{ConversationID: "conv-lead", TerminationReason: "ERROR"}); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		e.watchLeadTurnAttention(ctx, key, nil)
	}
	rows, rings := attentionRows(t, e, hub)
	if len(rows) != 1 || rows[0].Subject != attentionLeadError || rows[0].By != orch.Handle || rings != 1 {
		t.Fatalf("lead turn_error: rows=%+v rings=%d", rows, rings)
	}

	// 3. Normal stop clears BOTH TurnError and TurnLimit.
	if _, err := e.Hook(ctx, EventStop, core.Agy, leadLoc, HookInput{ConversationID: "conv-lead", TerminationReason: "NO_TOOL_CALL"}); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := e.Store.TurnError(orch.Handle); err != nil || ok {
		t.Fatalf("normal stop left TurnError set: ok=%v err=%v", ok, err)
	}

	// 4. Lead turn_limit -> TurnError stays UNSET (F5!), TurnLimit IS set,
	// 1 lead_turn_limit row & 1 ring (idempotent across repeats).
	*now = (*now).Add(time.Minute)
	if _, err := e.Hook(ctx, EventStop, core.Agy, leadLoc, HookInput{ConversationID: "conv-lead", TerminationReason: "MAX_INVOCATIONS"}); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := e.Store.TurnError(orch.Handle); err != nil || ok {
		t.Fatalf("turn_limit must not set TurnError (F5): ok=%v err=%v", ok, err)
	}
	if _, ok, err := e.Store.TurnLimit(orch.Handle); err != nil || !ok {
		t.Fatalf("turn_limit did not set TurnLimit: ok=%v err=%v", ok, err)
	}
	for range 3 {
		e.watchLeadTurnAttention(ctx, key, nil)
	}
	rows, rings = attentionRows(t, e, hub)
	if len(rows) != 2 || rows[1].Subject != attentionLeadLimit || !strings.Contains(rows[1].Body, "MAX_INVOCATIONS") || rings != 2 {
		t.Fatalf("lead turn_limit 1: rows=%+v rings=%d", rows, rings)
	}

	// 5. Normal stop clears TurnLimit; a second turn_limit later keeps a new row.
	if _, err := e.Hook(ctx, EventStop, core.Agy, leadLoc, HookInput{ConversationID: "conv-lead", TerminationReason: "NO_TOOL_CALL"}); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := e.Store.TurnLimit(orch.Handle); err != nil || ok {
		t.Fatalf("normal stop left TurnLimit set: ok=%v err=%v", ok, err)
	}
	*now = (*now).Add(time.Minute)
	if _, err := e.Hook(ctx, EventStop, core.Agy, leadLoc, HookInput{ConversationID: "conv-lead", TerminationReason: "MAX_INVOCATIONS"}); err != nil {
		t.Fatal(err)
	}
	e.watchLeadTurnAttention(ctx, key, nil)
	if rows, rings := attentionRows(t, e, hub); len(rows) != 3 || rings != 3 {
		t.Fatalf("second lead turn_limit: %d rows, %d rings; want 3 and 3", len(rows), rings)
	}

	// 6. ForgetIdentity cleans up turn-limit files cleanly.
	if _, err := e.Store.ReleaseLease(member.Handle, member.lease.Epoch, store.Departure{Reason: store.DepartSessionEnd, At: *now}); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.ForgetIdentity(member.Handle); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := e.Store.TurnLimit(member.Handle); err != nil || ok {
		t.Fatalf("ForgetIdentity left TurnLimit behind: ok=%v err=%v", ok, err)
	}
}

// Watcher catch-up ringing:
// - rings this active Epic's un-rung new subjects (stop_thrash, lead_turn_error, etc.) once;
// - never rings guard_denied, which the Hub's bell keeps silent (hubBell);
// - skips entries whose notification is already recorded BEFORE calling NotifyPersonal/Collect;
// - never sweeps legacy subjects (waiting_on_the_human, lead_departed) or other Epics;
// - enforces exponential backoff and max retry bound when no personal agent is live;
// - skips closed/fenced Epics;
// - isolates detector errors from watchOnce's returned error (watchGiveUp) and watchAttention.
func TestWatcherCatchUpRingingScopeSkipRecordedBackoffBoundAndIsolation(t *testing.T) {
	t.Run("scope, skip recorded notifications, and ignore legacy/other Epics", func(t *testing.T) {
		e, key, hub := attentionWorld(t)
		ctx := context.Background()
		hubKey := core.NewHubKey(fakeServer, hub)

		// Keep all agents on live host PIDs so Collect does not reap them.
		for _, h := range []core.Handle{"codex-01", "codex-02", "codex-03", "claude-09"} {
			s := seedOf(recordOf(t, e, h))
			s.AgentPID = os.Getpid()
			if h == "claude-09" {
				s.AgentPID = os.Getppid()
			}
			_ = putSeed(e.Store, s)
		}

		seedRow := func(epic, subject, keySuffix string) store.HubInboxEntry {
			t.Helper()
			x, _, err := e.Store.AppendHubInbox(ctx, hub, store.HubInboxEntry{
				Epic: epic, HubKey: hubKey, Kind: store.InboxAttention, Subject: subject,
				By: "codex-01", Body: "body " + subject, DedupeKey: "attention:" + subject + ":" + keySuffix,
			}, e.Now())
			if err != nil {
				t.Fatal(err)
			}
			return x
		}

		_ = seedRow(key.SessionID, attentionGuardDenied, "g1")
		_ = seedRow(key.SessionID, attentionLeadError, "e1")
		_ = seedRow(key.SessionID, attentionStopThrash, "t1")
		already := seedRow(key.SessionID, attentionLeadFlagPfx+"blocked", "f1")
		// Pre-record notification for `already` with a deliberately different Ref:
		// if catchUpAttentionRings called ringHubStatus/NotifyPersonal without checking
		// Store.Notification first, NotifyPersonal would fail with event_id_reused!
		if err := e.Store.PutNotification(store.Notification{
			EventID: hubInboxEventID(already), Ref: "hub:999", Handle: "claude-09", SessionID: "session:p", MessageID: "msg-already", At: e.Now(),
		}); err != nil {
			t.Fatal(err)
		}
		// Legacy subjects (un-rung) and another Epic's guard_denied -> MUST NOT be swept!
		_ = seedRow(key.SessionID, attentionWaiting, "legacy-w")
		_ = seedRow(key.SessionID, attentionLeadLeft, "legacy-d")
		_ = seedRow("session:other-epic", attentionGuardDenied, "other-g")

		var diag bytes.Buffer
		prevDiag := Diagnostics
		Diagnostics = &diag
		defer func() { Diagnostics = prevDiag }()

		tracker := newAttentionRingTracker()
		e.catchUpAttentionRings(ctx, key, tracker)
		// Second run: all eligible rows are now recorded and skipped BEFORE ringHubStatus.
		e.catchUpAttentionRings(ctx, key, tracker)
		if diag.Len() != 0 {
			t.Fatalf("unexpected diagnostics (recorded notification was not skipped before ringHubStatus?): %q", diag.String())
		}

		_, rings := attentionRows(t, e, hub)
		if rings != 2 {
			t.Fatalf("got %d rings, want exactly 2 (lead_turn_error + stop_thrash; guard_denied stays silent)", rings)
		}
		// Verify legacy and other-Epic rows stayed un-notified.
		entries, err := e.Store.HubInbox(hub)
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range entries {
			_, rec, err := e.Store.Notification(hubInboxEventID(x))
			if err != nil {
				t.Fatal(err)
			}
			wantRec := x.Epic == key.SessionID && isCatchUpAttentionSubject(x.Subject)
			if rec != wantRec {
				t.Errorf("entry seq=%d epic=%s subject=%s recorded=%v, want %v", x.Seq, x.Epic, x.Subject, rec, wantRec)
			}
		}
	})

	t.Run("backoff, recovery, and max retry bound when no personal agent is live", func(t *testing.T) {
		e, key, hub := attentionWorld(t)
		ctx := context.Background()
		hubKey := core.NewHubKey(fakeServer, hub)
		now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
		e.Now = func() time.Time { return now }

		// Remove the personal agent so rings get NotifyNoLivePersonal.
		if err := unplant(e.Store, "claude-09"); err != nil {
			t.Fatal(err)
		}
		x, _, err := e.Store.AppendHubInbox(ctx, hub, store.HubInboxEntry{
			Epic: key.SessionID, HubKey: hubKey, Kind: store.InboxAttention, Subject: attentionLeadError,
			By: "codex-01", Body: "turn error", DedupeKey: "attention:lead_turn_error:backoff",
		}, now)
		if err != nil {
			t.Fatal(err)
		}

		tracker := newAttentionRingTracker()
		// Attempt 1 at t=0 -> nextTry = t+10s.
		e.catchUpAttentionRings(ctx, key, tracker)
		if st := tracker.rows[x.DedupeKey]; st.attempts != 1 || !st.nextTry.Equal(now.Add(10*time.Second)) {
			t.Fatalf("after attempt 1: %+v", st)
		}
		// At t+5s (still in backoff): attempts must stay 1.
		now = now.Add(5 * time.Second)
		e.catchUpAttentionRings(ctx, key, tracker)
		if st := tracker.rows[x.DedupeKey]; st.attempts != 1 {
			t.Fatalf("during backoff at t+5s: attempts=%d, want 1", st.attempts)
		}
		// Drive attempts 2..5 at each backoff boundary (10s, 20s, 40s, 80s).
		for want := 2; want <= attentionRingMaxAttempts; want++ {
			now = tracker.rows[x.DedupeKey].nextTry
			e.catchUpAttentionRings(ctx, key, tracker)
			if st := tracker.rows[x.DedupeKey]; st.attempts != want {
				t.Fatalf("attempt %d: got %+v", want, st)
			}
		}
		// Bring a personal agent online AFTER max attempts exhausted: must NOT ring anymore!
		add(t, e, seed{
			Handle: "claude-09", Kind: core.Claude, Role: core.PersonalRole, Server: fakeServer,
			BlockID: "block:p", SessionID: "session:p", Cwd: hub, AgentPID: os.Getppid(), AdoptedAt: now,
		})
		now = now.Add(time.Hour)
		e.catchUpAttentionRings(ctx, key, tracker)
		if _, rings := attentionRows(t, e, hub); rings != 0 {
			t.Fatalf("exhausted row still rang %d times after max attempts", rings)
		}
	})

	t.Run("fenced Epic skips catch-up and detector errors isolate from watchGiveUp", func(t *testing.T) {
		e, key, hub := attentionWorld(t)
		ctx := context.Background()
		hubKey := core.NewHubKey(fakeServer, hub)
		for _, h := range []core.Handle{"codex-01", "codex-02", "codex-03", "claude-09"} {
			s := seedOf(recordOf(t, e, h))
			s.AgentPID = os.Getpid()
			if h == "claude-09" {
				s.AgentPID = os.Getppid()
			}
			_ = putSeed(e.Store, s)
		}
		if _, _, err := e.Store.AppendHubInbox(ctx, hub, store.HubInboxEntry{
			Epic: key.SessionID, HubKey: hubKey, Kind: store.InboxAttention, Subject: attentionLeadError,
			By: "codex-01", Body: "turn error", DedupeKey: "attention:lead_turn_error:fence",
		}, e.Now()); err != nil {
			t.Fatal(err)
		}
		if err := e.Store.MarkClosing(key.SessionID, store.Closing{At: e.Now()}); err != nil {
			t.Fatal(err)
		}
		e.catchUpAttentionRings(ctx, key, newAttentionRingTracker())
		if _, rings := attentionRows(t, e, hub); rings != 0 {
			t.Fatalf("fenced Epic rang %d times", rings)
		}

		// Corrupt lead's turn-limit file (read only by the new watchLeadTurnAttention)
		// and a catch-up row's notification file, and verify watchOnceWithTracker still
		// returns nil (isolated from watchGiveUp) and watchAttention still records waiting_on_the_human.
		e2, key2, hub2 := attentionWorld(t)
		hubKey2 := core.NewHubKey(fakeServer, hub2)
		for _, h := range []core.Handle{"codex-01", "codex-02", "codex-03", "claude-09"} {
			s := seedOf(recordOf(t, e2, h))
			s.AgentPID = os.Getpid()
			if h == "claude-09" {
				s.AgentPID = os.Getppid()
			}
			_ = putSeed(e2.Store, s)
		}
		w := recordOf(t, e2, "codex-03")
		e2.Rex.(*fakeTerm).states = map[string]rex.Status{w.BlockID: {State: "blocked", Kind: "permission"}}
		if err := e2.Store.PutHealthMark(w.BlockID, store.HealthMark{
			BlockedSince: e2.Now().Add(-time.Hour).UTC(), BlockedTold: true, BlockedBy: turnKey(w),
		}); err != nil {
			t.Fatal(err)
		}
		tlPath := filepath.Join(e2.Paths.Home, "turn-limit", "codex-01.json")
		if err := os.MkdirAll(filepath.Dir(tlPath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(tlPath, []byte("{corrupt\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		// Also seed a lead_turn_error row and corrupt its notification file so catchUpAttentionRings hits an error.
		gx, _, err := e2.Store.AppendHubInbox(ctx, hub2, store.HubInboxEntry{
			Epic: key2.SessionID, HubKey: hubKey2, Kind: store.InboxAttention, Subject: attentionLeadError,
			By: "codex-01", Body: "turn error", DedupeKey: "attention:lead_turn_error:iso",
		}, e2.Now())
		if err != nil {
			t.Fatal(err)
		}
		// Seed a valid notification then overwrite its directory entry with corrupt JSON.
		if err := e2.Store.PutNotification(store.Notification{
			EventID: hubInboxEventID(gx), Ref: "hub:1", Handle: "claude-09", SessionID: "session:p", MessageID: "m1", At: e2.Now(),
		}); err != nil {
			t.Fatal(err)
		}
		notifDir := filepath.Join(e2.Paths.Extensions(), "notifications")
		nEntries, err := os.ReadDir(notifDir)
		if err != nil || len(nEntries) == 0 {
			t.Fatalf("read notifications dir: %v %v", nEntries, err)
		}
		for _, ne := range nEntries {
			if err := os.WriteFile(filepath.Join(notifDir, ne.Name()), []byte("{corrupt\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		lead := recordOf(t, e2, "codex-01")
		if err := e2.watchOnceWithTracker(ctx, key2, []agent{lead}, newAttentionRingTracker()); err != nil {
			t.Fatalf("corrupt detector state poisoned watchOnce: %v", err)
		}
		rows2, _ := attentionRows(t, e2, hub2)
		hasWait := false
		for _, r := range rows2 {
			if r.Subject == attentionWaiting {
				hasWait = true
			}
		}
		if !hasWait {
			t.Fatalf("watchAttention did not survive detector failures: rows=%+v", rows2)
		}
	})
}

// A watcher's tick reads only the attention rows after the ones whose rings
// it has seen recorded: a recorded ring stays recorded, so a long-lived
// Epic's history is not read again every 5 s.
func TestWatcherCatchUpReadsOnlyRowsAfterRecordedRings(t *testing.T) {
	e, key, hub := attentionWorld(t)
	ctx := context.Background()
	hubKey := core.NewHubKey(fakeServer, hub)
	for _, h := range []core.Handle{"codex-01", "codex-02", "codex-03", "claude-09"} {
		s := seedOf(recordOf(t, e, h))
		s.AgentPID = os.Getpid()
		if h == "claude-09" {
			s.AgentPID = os.Getppid()
		}
		_ = putSeed(e.Store, s)
	}
	seedRow := func(subject, suffix string) store.HubInboxEntry {
		t.Helper()
		x, _, err := e.Store.AppendHubInbox(ctx, hub, store.HubInboxEntry{
			Epic: key.SessionID, HubKey: hubKey, Kind: store.InboxAttention, Subject: subject,
			By: "codex-01", Body: "body", DedupeKey: "attention:" + subject + ":" + suffix,
		}, e.Now())
		if err != nil {
			t.Fatal(err)
		}
		return x
	}
	seedRow(attentionLeadError, "a")
	seedRow(attentionWaiting, "legacy") // never swept: settles at once
	last := seedRow(attentionStopThrash, "b")

	var diag bytes.Buffer
	prevDiag := Diagnostics
	Diagnostics = &diag
	defer func() { Diagnostics = prevDiag }()
	tracker := newAttentionRingTracker()
	e.catchUpAttentionRings(ctx, key, tracker) // rings both
	e.catchUpAttentionRings(ctx, key, tracker) // sees both recorded
	if got := tracker.settledThrough(attentionInbox{hub: core.NewHubKey(fakeServer, hub).Dir(), session: key.SessionID}); got != last.Seq {
		t.Fatalf("settled through %d, want %d", got, last.Seq)
	}
	if _, rings := attentionRows(t, e, hub); rings != 2 {
		t.Fatalf("%d rings, want 2", rings)
	}
	// Were the settled rows read again, their damaged records would say so.
	files, err := filepath.Glob(filepath.Join(e.Paths.Extensions(), "notifications", "*.json"))
	if err != nil || len(files) != 2 {
		t.Fatalf("notification records %v %v", files, err)
	}
	for _, f := range files {
		if err := os.WriteFile(f, []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	e.catchUpAttentionRings(ctx, key, tracker)
	if diag.Len() != 0 {
		t.Fatalf("a settled row was read again: %q", diag.String())
	}
	// A row after them is still rung.
	next := seedRow(attentionLeadError, "c")
	e.catchUpAttentionRings(ctx, key, tracker)
	if _, recorded, err := e.Store.Notification(hubInboxEventID(next)); err != nil || !recorded {
		t.Fatalf("the new row's ring: %v %v", recorded, err)
	}
	if diag.Len() != 0 {
		t.Fatalf("diagnostics: %q", diag.String())
	}
}

// Seqs number one Hub's inbox: an Epic whose Hub changes under a running
// watcher has its rows in the new Hub's inbox rung from that inbox's first
// row, not from the old inbox's settled seq.
func TestWatcherCatchUpStartsAnotherHubsInboxFromItsFirstRow(t *testing.T) {
	e, key, hubA := attentionWorld(t)
	ctx := context.Background()
	for _, h := range []core.Handle{"codex-01", "codex-02", "codex-03", "claude-09"} {
		s := seedOf(recordOf(t, e, h))
		s.AgentPID = os.Getpid()
		if h == "claude-09" {
			s.AgentPID = os.Getppid()
		}
		_ = putSeed(e.Store, s)
	}
	seedRow := func(hub, subject, suffix string) store.HubInboxEntry {
		t.Helper()
		x, _, err := e.Store.AppendHubInbox(ctx, hub, store.HubInboxEntry{
			Epic: key.SessionID, HubKey: core.NewHubKey(fakeServer, hub), Kind: store.InboxAttention, Subject: subject,
			By: "codex-01", Body: "body", DedupeKey: "attention:" + subject + ":" + suffix,
		}, e.Now())
		if err != nil {
			t.Fatal(err)
		}
		return x
	}
	seedRow(hubA, attentionLeadError, "a")
	seedRow(hubA, attentionStopThrash, "b")
	tracker := newAttentionRingTracker()
	e.catchUpAttentionRings(ctx, key, tracker)
	e.catchUpAttentionRings(ctx, key, tracker)
	if got := tracker.settledThrough(attentionInbox{hub: core.NewHubKey(fakeServer, hubA).Dir(), session: key.SessionID}); got != 2 {
		t.Fatalf("settled through %d in the first Hub, want 2", got)
	}
	hubB := physical(t, t.TempDir())
	if err := e.Store.PutEpicLifecycle(store.EpicLifecycle{SessionID: key.SessionID, Server: key.Server, Hub: core.NewHubKey(fakeServer, hubB), State: store.EpicOpened}); err != nil {
		t.Fatal(err)
	}
	add(t, e, seed{Handle: "claude-10", Kind: core.Claude, Role: core.PersonalRole, Server: fakeServer, BlockID: "block:p2",
		SessionID: "session:p2", Cwd: hubB, AgentPID: os.Getppid(), AdoptedAt: e.Now()})
	if err := e.AMQ.EnsureMailbox(ctx, e.Paths.Root(), "claude-10"); err != nil {
		t.Fatal(err)
	}
	first := seedRow(hubB, attentionLeadError, "c")
	if first.Seq != 1 {
		t.Fatalf("the new Hub's first row is %d", first.Seq)
	}
	var diag bytes.Buffer
	prevDiag := Diagnostics
	Diagnostics = &diag
	defer func() { Diagnostics = prevDiag }()
	e.catchUpAttentionRings(ctx, key, tracker)
	if _, recorded, err := e.Store.Notification(hubInboxEventID(first)); err != nil || !recorded {
		t.Fatalf("the new Hub's first row was not rung: %v %v %q", recorded, err, diag.String())
	}
}
