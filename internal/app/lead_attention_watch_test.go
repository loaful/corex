package app

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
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
		SessionID: s.id, Server: s.server, Hub: hubKey, PersonalHandle: "claude-09", State: store.EpicOpened,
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
	if err := e.Store.PutSessionPolicy(store.SessionPolicy{Kind: store.PolicyHub, SessionID: "session:p", Server: s.server, HubKey: hubKey, CreatedAt: *now}); err != nil {
		t.Fatal(err)
	}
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
	// The fault segment is one intervention of the Epic, open while the
	// lead's mark stands.
	row, _, herr := e.Store.HubInboxAt(ctx, hub, rows[0].Seq)
	if herr != nil {
		t.Fatal(herr)
	}
	errID := rowInterventionID(store.InterventionLeadTurnError, sourceOfRow(t, row))
	if x := faultIntervention(t, e, s.id, errID); x == nil || x.Status != store.InterventionOpen {
		t.Fatalf("the turn_error intervention: %+v", x)
	}

	// 3. Normal stop clears BOTH TurnError and TurnLimit, and ends the fault
	// segment: its intervention is resolved as recovered.
	if _, err := e.Hook(ctx, EventStop, core.Agy, leadLoc, HookInput{ConversationID: "conv-lead", TerminationReason: "NO_TOOL_CALL"}); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := e.Store.TurnError(orch.Handle); err != nil || ok {
		t.Fatalf("normal stop left TurnError set: ok=%v err=%v", ok, err)
	}
	if x := faultIntervention(t, e, s.id, errID); x == nil || x.Status != store.InterventionResolved || x.ResolvedReason != resolveRecovered {
		t.Fatalf("the turn_error intervention after the lead turned: %+v", x)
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

// openRingStore creates hub's ring store with no cutoff, as a producer's
// first ring after the upgrade would: every row after it is swept.
func openRingStore(t *testing.T, e Env, hub string) {
	t.Helper()
	if _, err := e.Store.EnsureHubRingMeta(core.NewHubKey(fakeServer, hub), 0, e.Now()); err != nil {
		t.Fatal(err)
	}
}

// ringStateOf is x's ring's state in its Hub's ring store ("" for none).
func ringStateOf(t *testing.T, e Env, x store.HubInboxEntry) string {
	t.Helper()
	r, _, err := e.Store.HubRing(x.HubKey, x.Seq, x.DedupeKey)
	if err != nil {
		t.Fatal(err)
	}
	return r.State()
}

// liveAttentionAgents keeps attentionWorld's agents on live host PIDs, so
// collection does not reap them.
func liveAttentionAgents(t *testing.T, e Env) {
	t.Helper()
	for _, h := range []core.Handle{"codex-01", "codex-02", "codex-03", "claude-09"} {
		s := seedOf(recordOf(t, e, h))
		s.AgentPID = os.Getpid()
		if h == "claude-09" {
			s.AgentPID = os.Getppid()
		}
		_ = putSeed(e.Store, s)
	}
}

// The watcher's catch-up sweeps its Epic's Hub (sweepHub): every row the
// bell rings for and no ring settled, of every open Epic of the Hub,
// once; guard_denied and other silent rows never; a ring an older version
// recorded under its exact identity counts as delivered, an outside
// producer's event of that id does not; bounded retries and backoff when
// no personal agent is live; a closing Epic skipped, a closed one's rows
// suppressed; and a damaged record isolated from the watcher's own look.
func TestWatcherCatchUpSweepsTheHub(t *testing.T) {
	t.Run("every Bell row of every open Epic, legacy records by exact identity", func(t *testing.T) {
		e, key, hub := attentionWorld(t)
		ctx := context.Background()
		hubKey := core.NewHubKey(fakeServer, hub)
		liveAttentionAgents(t, e)
		openRingStore(t, e, hub)
		if err := e.Store.PutEpicLifecycle(store.EpicLifecycle{SessionID: "session:other-epic", Server: fakeServer, Hub: hubKey, PersonalHandle: "claude-09", State: store.EpicOpened}); err != nil {
			t.Fatal(err)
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
		legacy := seedRow(key.SessionID, attentionLeadFlagPfx+"blocked", "f1")
		// An older version rang it: its record names the entry's ref and Hub.
		storedNotification(t, e, store.Notification{
			EventID: hubInboxEventID(legacy), Ref: "hub:" + strconv.FormatInt(legacy.Seq, 10), Hub: hub, Handle: "claude-09", SessionID: "session:p", MessageID: "msg-legacy", At: e.Now(),
		})
		// An outside producer's event that reused the id names its own ref:
		// it neither settles nor blocks the ring.
		forged := seedRow(key.SessionID, attentionLeadLimit, "l1")
		storedNotification(t, e, store.Notification{
			EventID: hubInboxEventID(forged), Ref: "inbox:42", Hub: hub, Handle: "claude-09", SessionID: "session:p", MessageID: "msg-forged", At: e.Now(),
		})
		_ = seedRow(key.SessionID, attentionWaiting, "w1")
		_ = seedRow("session:other-epic", attentionLeadError, "other-e")
		_ = seedRow("session:other-epic", attentionGuardDenied, "other-g")

		var diag bytes.Buffer
		prevDiag := Diagnostics
		Diagnostics = &diag
		defer func() { Diagnostics = prevDiag }()
		tracker := newAttentionRingTracker()
		e.reconcileHubLocal(ctx, hub, tracker)
		e.reconcileHubLocal(ctx, hub, tracker)
		if diag.Len() != 0 {
			t.Fatalf("unexpected diagnostics: %q", diag.String())
		}
		// lead_turn_error, stop_thrash, lead_turn_limit, waiting_on_the_human,
		// and the other Epic's lead_turn_error ring; the legacy row does not
		// again, and guard_denied never.
		if _, rings := attentionRows(t, e, hub); rings != 5 {
			t.Fatalf("got %d rings, want 5", rings)
		}
		entries, err := e.Store.HubInbox(hub)
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range entries {
			want := store.RingDelivered
			switch {
			case x.Subject == attentionGuardDenied:
				want = store.RingNone
			case x.Seq == legacy.Seq:
				want = store.RingNone // the older version's record stands
			}
			if got := ringStateOf(t, e, x); got != want {
				t.Errorf("entry %d %s of %s: ring %q, want %q", x.Seq, x.Subject, x.Epic, got, want)
			}
		}
		if m, _, err := e.Store.HubRingMeta(hubKey); err != nil || m.SettledThrough != entries[len(entries)-1].Seq {
			t.Fatalf("settled through %d (%v), want %d", m.SettledThrough, err, entries[len(entries)-1].Seq)
		}
	})

	t.Run("the rows an older version kept before the ring store are never swept", func(t *testing.T) {
		e, key, hub := attentionWorld(t)
		ctx := context.Background()
		liveAttentionAgents(t, e)
		for _, sfx := range []string{"a", "b"} {
			if _, _, err := e.Store.AppendHubInbox(ctx, hub, store.HubInboxEntry{
				Epic: key.SessionID, HubKey: core.NewHubKey(fakeServer, hub), Kind: store.InboxAttention, Subject: attentionWaiting,
				By: "codex-01", Body: "old", DedupeKey: "attention:old:" + sfx,
			}, e.Now()); err != nil {
				t.Fatal(err)
			}
		}
		e.reconcileHubLocal(ctx, hub, newAttentionRingTracker())
		if _, rings := attentionRows(t, e, hub); rings != 0 {
			t.Fatalf("history rang %d times", rings)
		}
		if m, ok, err := e.Store.HubRingMeta(core.NewHubKey(fakeServer, hub)); err != nil || !ok || m.Cutoff != 2 {
			t.Fatalf("the ring store's cutoff: %+v %v %v, want 2", m, ok, err)
		}
	})

	t.Run("backoff and recovery when no personal agent is live", func(t *testing.T) {
		e, key, hub := attentionWorld(t)
		ctx := context.Background()
		hubKey := core.NewHubKey(fakeServer, hub)
		now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
		e.Now = func() time.Time { return now }
		openRingStore(t, e, hub)
		// Remove the personal agent so rings find no live personal agent.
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
		e.reconcileHubLocal(ctx, hub, tracker)
		if st := tracker.rows[x.DedupeKey]; st.attempts != 1 || !st.nextTry.Equal(now.Add(10*time.Second)) {
			t.Fatalf("after attempt 1: %+v", st)
		}
		// At t+5s (still in backoff): attempts must stay 1.
		now = now.Add(5 * time.Second)
		e.reconcileHubLocal(ctx, hub, tracker)
		if st := tracker.rows[x.DedupeKey]; st.attempts != 1 {
			t.Fatalf("during backoff at t+5s: attempts=%d, want 1", st.attempts)
		}
		// Attempts 2 and on wait twice as long each, up to the cap, and never
		// run out: the entry stays owed.
		for want := 2; want <= 12; want++ {
			now = tracker.rows[x.DedupeKey].nextTry
			e.reconcileHubLocal(ctx, hub, tracker)
			st := tracker.rows[x.DedupeKey]
			if delay := min(attentionRingBaseBackoff<<(want-1), attentionRingMaxBackoff); st.attempts != want || !st.nextTry.Equal(now.Add(delay)) {
				t.Fatalf("attempt %d: got %+v at %v, want the next after %v", want, st, now, delay)
			}
		}
		// Its owner is live again: the next attempt rings it.
		add(t, e, seed{
			Handle: "claude-09", Kind: core.Claude, Role: core.PersonalRole, Server: fakeServer,
			BlockID: "block:p", SessionID: "session:p", Cwd: hub, AgentPID: os.Getppid(), AdoptedAt: now,
		})
		now = now.Add(attentionRingMaxBackoff)
		e.reconcileHubLocal(ctx, hub, tracker)
		if _, rings := attentionRows(t, e, hub); rings != 1 {
			t.Fatalf("the owner's return rang %d times, want 1", rings)
		}
	})

	t.Run("a closing Epic is skipped, a closed one suppressed, a damaged record isolated", func(t *testing.T) {
		e, key, hub := attentionWorld(t)
		ctx := context.Background()
		hubKey := core.NewHubKey(fakeServer, hub)
		liveAttentionAgents(t, e)
		openRingStore(t, e, hub)
		x, _, err := e.Store.AppendHubInbox(ctx, hub, store.HubInboxEntry{
			Epic: key.SessionID, HubKey: hubKey, Kind: store.InboxAttention, Subject: attentionLeadError,
			By: "codex-01", Body: "turn error", DedupeKey: "attention:lead_turn_error:fence",
		}, e.Now())
		if err != nil {
			t.Fatal(err)
		}
		if err := e.Store.MarkClosing(key.SessionID, store.Closing{At: e.Now()}); err != nil {
			t.Fatal(err)
		}
		if err := e.sweepHub(ctx, hubKey, newAttentionRingTracker()); err != nil {
			t.Fatal(err)
		}
		if _, rings := attentionRows(t, e, hub); rings != 0 || ringStateOf(t, e, x) != store.RingNone {
			t.Fatalf("closing Epic rang %d times", rings)
		}
		// It holds back no later row: passed, and listed as waiting.
		if waits, err := e.Store.HubWaits(hubKey); err != nil || !slices.Equal(waits, []int64{x.Seq}) {
			t.Fatalf("waiting %v %v, want the closing Epic's row", waits, err)
		}
		shown := onDesktop(&e)
		lc, _, _ := e.Store.EpicLifecycle(key.SessionID)
		lc.State = store.EpicClosed
		if err := e.Store.PutEpicLifecycle(lc); err != nil {
			t.Fatal(err)
		}
		if err := e.sweepHub(ctx, hubKey, newAttentionRingTracker()); err != nil {
			t.Fatal(err)
		}
		if _, rings := attentionRows(t, e, hub); rings != 0 || ringStateOf(t, e, x) != store.RingSuppressed {
			t.Fatalf("closed Epic: %d rings, ring %q", rings, ringStateOf(t, e, x))
		}
		if waits, err := e.Store.HubWaits(hubKey); err != nil || len(waits) != 0 || len(*shown) != 0 {
			t.Fatalf("closed Epic: waiting %v %v, shown %q; want its unheard row suppressed, shown nothing", waits, err, *shown)
		}

		// A damaged ring record and turn-limit file: the watcher's look
		// still returns nil, and watchAttention still keeps the wait.
		e2, key2, hub2 := attentionWorld(t)
		hubKey2 := core.NewHubKey(fakeServer, hub2)
		liveAttentionAgents(t, e2)
		openRingStore(t, e2, hub2)
		w := recordOf(t, e2, "codex-03")
		e2.Rex.(*fakeTerm).states = map[string]rex.Status{w.BlockID: {State: "blocked", Kind: "question"}}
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
		gx, _, err := e2.Store.AppendHubInbox(ctx, hub2, store.HubInboxEntry{
			Epic: key2.SessionID, HubKey: hubKey2, Kind: store.InboxAttention, Subject: attentionLeadError,
			By: "codex-01", Body: "turn error", DedupeKey: "attention:lead_turn_error:iso",
		}, e2.Now())
		if err != nil {
			t.Fatal(err)
		}
		if err := e2.Store.PutHubRing(store.HubRing{Hub: hubKey2, Seq: gx.Seq, DedupeKey: gx.DedupeKey, Suppressed: "x"}); err != nil {
			t.Fatal(err)
		}
		damageRings(t, e2, hubKey2)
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

// damageRings overwrites every ring record of hub with a torn one.
func damageRings(t *testing.T, e Env, hub core.HubKey) {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(e.Paths.Extensions(), "hub-ring", "*", "rings", "*.json"))
	if err != nil || len(files) == 0 {
		t.Fatalf("ring records %v %v", files, err)
	}
	for _, f := range files {
		if err := os.WriteFile(f, []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// A sweep reads only the rows after the ring store's settled seq: a
// settled ring stays settled, so a long-lived Hub's history is not read
// again every tick, and a row after them is still rung.
func TestWatcherCatchUpReadsOnlyRowsAfterSettledRings(t *testing.T) {
	e, key, hub := attentionWorld(t)
	ctx := context.Background()
	hubKey := core.NewHubKey(fakeServer, hub)
	liveAttentionAgents(t, e)
	openRingStore(t, e, hub)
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
	seedRow(attentionGuardDenied, "silent") // never rung: settles at once
	last := seedRow(attentionStopThrash, "b")

	var diag bytes.Buffer
	prevDiag := Diagnostics
	Diagnostics = &diag
	defer func() { Diagnostics = prevDiag }()
	e.reconcileHubLocal(ctx, hub, newAttentionRingTracker())
	if m, _, err := e.Store.HubRingMeta(hubKey); err != nil || m.SettledThrough != last.Seq {
		t.Fatalf("settled through %d (%v), want %d", m.SettledThrough, err, last.Seq)
	}
	if _, rings := attentionRows(t, e, hub); rings != 2 {
		t.Fatalf("%d rings, want 2", rings)
	}
	// Were the settled rows read again, their damaged records would say so,
	// even by a new watcher.
	damageRings(t, e, hubKey)
	e.reconcileHubLocal(ctx, hub, newAttentionRingTracker())
	if diag.Len() != 0 {
		t.Fatalf("a settled row was read again: %q", diag.String())
	}
	next := seedRow(attentionLeadError, "c")
	e.reconcileHubLocal(ctx, hub, newAttentionRingTracker())
	if got := ringStateOf(t, e, next); got != store.RingDelivered {
		t.Fatalf("the new row's ring: %q", got)
	}
	if diag.Len() != 0 {
		t.Fatalf("diagnostics: %q", diag.String())
	}
}

// A row of no kind the bell knows is silent: the sweep settles past it and
// reports it once, not at every tick (review S3-2).
func TestSweepSettlesPastAnUnknownRowOnce(t *testing.T) {
	e, key, hub := attentionWorld(t)
	ctx := context.Background()
	hubKey := core.NewHubKey(fakeServer, hub)
	liveAttentionAgents(t, e)
	openRingStore(t, e, hub)
	x, _, err := e.Store.AppendHubInbox(ctx, hub, store.HubInboxEntry{
		Epic: key.SessionID, HubKey: hubKey, Kind: store.InboxAttention, Subject: attentionLeadFlagPfx + "future",
		By: "codex-01", Body: "body", DedupeKey: "attention:lead_flag_future:a",
	}, e.Now())
	if err != nil {
		t.Fatal(err)
	}
	tracker := newAttentionRingTracker()
	e.reconcileHubLocal(ctx, hub, tracker)
	e.reconcileHubLocal(ctx, hub, tracker)
	if m, _, _ := e.Store.HubRingMeta(hubKey); m.SettledThrough != x.Seq {
		t.Fatalf("settled through %d, want %d", m.SettledThrough, x.Seq)
	}
	if _, rings := attentionRows(t, e, hub); rings != 0 {
		t.Fatalf("an unknown row rang %d times", rings)
	}
}

// Each Hub has its own ring store, numbered by its own inbox: an Epic whose
// Hub changes has the new Hub's first row rung.
func TestWatcherCatchUpRingsAnotherHubsFirstRow(t *testing.T) {
	e, key, hubA := attentionWorld(t)
	ctx := context.Background()
	liveAttentionAgents(t, e)
	openRingStore(t, e, hubA)
	for _, sfx := range []string{"a", "b"} {
		if _, _, err := e.Store.AppendHubInbox(ctx, hubA, store.HubInboxEntry{
			Epic: key.SessionID, HubKey: core.NewHubKey(fakeServer, hubA), Kind: store.InboxAttention, Subject: attentionLeadError,
			By: "codex-01", Body: "body", DedupeKey: "attention:lead_turn_error:" + sfx,
		}, e.Now()); err != nil {
			t.Fatal(err)
		}
	}
	e.reconcileHubLocal(ctx, hubA, newAttentionRingTracker())
	hubB := physical(t, t.TempDir())
	hubKeyB := core.NewHubKey(fakeServer, hubB)
	if err := e.Store.PutEpicLifecycle(store.EpicLifecycle{SessionID: key.SessionID, Server: key.Server, Hub: hubKeyB, PersonalHandle: "claude-10", State: store.EpicOpened}); err != nil {
		t.Fatal(err)
	}
	add(t, e, seed{Handle: "claude-10", Kind: core.Claude, Role: core.PersonalRole, Server: fakeServer, BlockID: "block:p2",
		SessionID: "session:p2", Cwd: hubB, AgentPID: os.Getppid(), AdoptedAt: e.Now()})
	putHub(t, e, "session:p2", hubKeyB)
	if err := e.AMQ.EnsureMailbox(ctx, e.Paths.Root(), "claude-10"); err != nil {
		t.Fatal(err)
	}
	first, _, err := e.Store.AppendHubInbox(ctx, hubB, store.HubInboxEntry{
		Epic: key.SessionID, HubKey: hubKeyB, Kind: store.InboxAttention, Subject: attentionLeadError,
		By: "codex-01", Body: "body", DedupeKey: "attention:lead_turn_error:c",
	}, e.Now())
	if err != nil || first.Seq != 1 {
		t.Fatalf("the new Hub's first row: %+v %v", first, err)
	}
	// Its producer's ring creates the new Hub's store just before it.
	e.ringHub(ctx, first)
	if got := ringStateOf(t, e, first); got != store.RingDelivered {
		t.Fatalf("the new Hub's first row: ring %q", got)
	}
}

// faultIntervention is the intervention of id in the state of session, nil
// when the Epic has none.
func faultIntervention(t *testing.T, e Env, session, id string) *store.Intervention {
	t.Helper()
	st, ok, err := e.Store.EpicStateOf(session)
	if err != nil || !ok {
		t.Fatalf("the state of %s: %v %v", session, ok, err)
	}
	return st.Intervention(id)
}
