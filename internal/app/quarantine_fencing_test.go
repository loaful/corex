package app

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/crew"
)

func assertNoQuarantineReason(t *testing.T, e Env, h core.Handle, id string) {
	t.Helper()
	if q, err := e.Store.QuarantineReason(h, id); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("quarantine reason for %s/%s: got (%+v, %v), want fs.ErrNotExist", h, id, q, err)
	}
}

// relayFenceHub is the Hub session:epic is linked to in these worlds.
var relayFenceHub = core.NewHubKey(fakeServer, "/hub")

// relayFenceWorld is session:epic, an Epic of no crew whose policy names
// lead_role implementer and no lead_handle yet, linked to relayFenceHub, in
// windows 1 and 2; window 3 is session:other.
func relayFenceWorld(t *testing.T, policy bool) (Env, *fakeTerm) {
	t.Helper()
	term := &fakeTerm{
		state:    "idle",
		windows:  map[string]string{"block:a": "window:1", "block:n": "window:3"},
		sessions: map[string]string{"window:1": "session:epic", "window:2": "session:epic", "window:3": "session:other"},
	}
	e := realAmqEnv(t, term)
	e.Crews = func(string) crew.Library { return crew.Load("") }
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if policy {
		if err := e.Store.PutSessionPolicy(epicPolicy("session:epic", fakeServer, "", "claude-90", e.Now())); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.Store.PutLink(core.Link{Hub: relayFenceHub, Epic: core.SessionKey{Server: fakeServer, SessionID: "session:epic"}}); err != nil {
		t.Fatal(err)
	}
	return e, term
}

// postRelay mails h the Operator's relay in its own name, as hub send does;
// check runs the gateway before sending.
func postRelay(t *testing.T, e Env, h core.Handle, check bool) string {
	t.Helper()
	sent, _, err := e.post(context.Background(), Outgoing{
		Op:    core.Operation{Kind: core.OpOperatorRelay, ControlRequestID: "hub:1", System: true, Hub: relayFenceHub},
		From:  h,
		To:    []core.Handle{h},
		Check: check,
		Args:  []string{"--allow-self", "--labels", amq.SystemLabel, "--kind", "todo", "--subject", "operator hub:1: go", "--body", "go"},
	})
	if err != nil {
		t.Fatalf("relay to %s: %v", h, err)
	}
	return sent.ID
}

// An in-place role transition committed by repeated Adopt (launcher label)
// keeps the same lease epoch, block, session, and fence (placedAsRead ==
// true). quarantineFenced must recompute the reader's live endpoint under
// LockLifecycle so the Operator's relay, allowed for the agent that now
// leads, is kept and its prepared reason file is dropped.
func TestQuarantineFencedRejudgesLiveReaderAfterAdoptRoleTransition(t *testing.T) {
	e, term := relayFenceWorld(t, true)
	ctx := context.Background()

	claudePane(term, "block:a", os.Getpid())
	a1, err := e.Adopt(ctx, Location{Block: "block:a"}, core.Claude, HookInput{SessionID: "conv-1", AgentPID: os.Getpid()})
	if err != nil {
		t.Fatalf("initial adopt: %v", err)
	}
	h := a1.Agent.Handle
	staleRec := recordOf(t, e, h)
	if staleRec.Role != "" {
		t.Fatalf("setup: expected empty initial role, got %q", staleRec.Role)
	}

	term.mu.Lock()
	term.label = "implementer | goal"
	term.mu.Unlock()
	if _, err := e.Adopt(ctx, Location{Block: "block:a"}, core.Claude, HookInput{SessionID: "conv-1", AgentPID: os.Getpid()}); err != nil {
		t.Fatalf("role-taking adopt: %v", err)
	}
	fresh := recordOf(t, e, h)
	if fresh.Role != implementerRole || !placedAsRead(fresh, staleRec) {
		t.Fatalf("setup: fresh role=%q placedAsRead=%v, want the lead with the same placement", fresh.Role, placedAsRead(fresh, staleRec))
	}
	id := postRelay(t, e, h, true)

	kept, err := e.admit(ctx, staleRec)
	if err != nil {
		t.Fatalf("admit(staleRec): %v", err)
	}
	if !slices.Equal(kept, []string{id}) {
		t.Fatalf("kept=%v, want [%s]", kept, id)
	}
	if q := quarantined(t, e, h); len(q) != 0 {
		t.Fatalf("the allowed relay %s was quarantined: %v", id, q)
	}
	unread, err := amq.Unread(e.Paths.Root(), string(h))
	if err != nil || !slices.Contains(unread, id) {
		t.Fatalf("unread=%v err=%v, want %s", unread, err, id)
	}
	assertNoQuarantineReason(t, e, h, id)
}

// An in-place role transition committed by Join (takeRole under
// LockLifecycle) preserves lease placement and fence. quarantineFenced must
// re-judge against the live lead endpoint rather than the caller's pre-lock
// snapshot.
func TestQuarantineFencedRejudgesLiveReaderAfterJoinRoleTransition(t *testing.T) {
	e, _ := relayFenceWorld(t, true)
	ctx := context.Background()
	put(t, e, seed{Handle: "codex-01", Kind: core.Codex, BlockID: "block:a", WindowID: "window:1", SessionID: "session:epic", AgentPID: os.Getpid()})
	if err := e.AMQ.EnsureMailbox(ctx, e.Paths.Root(), "codex-01"); err != nil {
		t.Fatal(err)
	}

	staleRec := recordOf(t, e, "codex-01")
	if _, err := e.Join(ctx, Location{Block: "block:a"}, "", implementerRole); err != nil {
		t.Fatalf("join implementer: %v", err)
	}
	fresh := recordOf(t, e, "codex-01")
	if fresh.Role != implementerRole || !placedAsRead(fresh, staleRec) {
		t.Fatalf("setup: fresh role=%q placedAsRead=%v, want the lead with the same placement", fresh.Role, placedAsRead(fresh, staleRec))
	}
	id := postRelay(t, e, "codex-01", true)

	kept, err := e.admit(ctx, staleRec)
	if err != nil {
		t.Fatalf("admit(staleRec): %v", err)
	}
	if !slices.Equal(kept, []string{id}) {
		t.Fatalf("kept=%v, want [%s]", kept, id)
	}
	if q := quarantined(t, e, "codex-01"); len(q) != 0 {
		t.Fatalf("the allowed relay %s was quarantined: %v", id, q)
	}
	assertNoQuarantineReason(t, e, "codex-01", id)
}

// Taking the personal role via Join records Hub policy in-place (changing both
// Role and Endpoint.Hub while placedAsRead remains true). Verified mail from a
// same-Hub personal peer in another Rex session must not be quarantined.
func TestQuarantineFencedRejudgesLiveReaderAfterJoinPersonalHubTransition(t *testing.T) {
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
	fresh := recordOf(t, e, "codex-01")
	liveEP, err := e.gatewayEndpoint(fresh)
	if err != nil {
		t.Fatal(err)
	}
	if fresh.Role != core.PersonalRole || liveEP.Hub != hubKey || !placedAsRead(fresh, staleRec) {
		t.Fatalf("setup: fresh role=%q hub=%q placedAsRead=%v", fresh.Role, liveEP.Hub, placedAsRead(fresh, staleRec))
	}

	sent, _, err := e.post(ctx, Outgoing{
		Op:    core.Operation{Kind: core.OpSend},
		From:  "claude-02",
		To:    []core.Handle{"codex-01"},
		Check: true,
		Args:  []string{"--kind", "todo", "--subject", "hub handoff", "--body", "same hub"},
	})
	if err != nil {
		t.Fatalf("personal peer send: %v", err)
	}

	kept, err := e.admit(ctx, staleRec)
	if err != nil {
		t.Fatalf("admit(staleRec): %v", err)
	}
	if !slices.Equal(kept, []string{sent.ID}) {
		t.Fatalf("kept=%v, want [%s]", kept, sent.ID)
	}
	if q := quarantined(t, e, "codex-01"); len(q) != 0 {
		t.Fatalf("allowed same-Hub peer mail %s was quarantined: %v", sent.ID, q)
	}
	assertNoQuarantineReason(t, e, "codex-01", sent.ID)
}

// Joining the design crew makes an existing architect the Epic's lead (a
// design Epic is led by its architect) without changing its Identity.Role
// or placement. quarantineFenced must recompute Endpoint.Lead under
// LockLifecycle rather than checking Role alone.
func TestQuarantineFencedRejudgesLiveReaderAfterJoinCrewLeadTransition(t *testing.T) {
	e, _ := relayFenceWorld(t, false)
	ctx := context.Background()
	put(t, e, seed{Handle: "codex-01", Kind: core.Codex, Role: architectRole, BlockID: "block:a", WindowID: "window:1", SessionID: "session:epic", AgentPID: os.Getpid()})
	if err := e.AMQ.EnsureMailbox(ctx, e.Paths.Root(), "codex-01"); err != nil {
		t.Fatal(err)
	}

	staleRec := recordOf(t, e, "codex-01")
	staleEP, err := e.gatewayEndpoint(staleRec)
	if err != nil || staleEP.Lead {
		t.Fatalf("setup: expected non-lead before join, got (%+v, %v)", staleEP, err)
	}
	// The relay arrives while codex-01 does not lead yet; it joins the
	// design crew while its mail is judged.
	id := postRelay(t, e, "codex-01", false)
	var joined atomic.Bool
	origNow := e.Now
	e.Now = func() time.Time {
		if joined.CompareAndSwap(false, true) {
			done := make(chan error, 1)
			go func() {
				_, jerr := e.Join(ctx, Location{Block: "block:a"}, "design", "")
				done <- jerr
			}()
			if jerr := <-done; jerr != nil {
				t.Errorf("concurrent join: %v", jerr)
			}
		}
		return origNow()
	}

	kept, err := e.admit(ctx, staleRec)
	if err != nil {
		t.Fatalf("admit(staleRec): %v", err)
	}
	if !joined.Load() {
		t.Fatal("setup: expected quarantineFenced hook to trigger Join")
	}
	fresh := recordOf(t, e, "codex-01")
	liveEP, err := e.gatewayEndpoint(fresh)
	if err != nil || !liveEP.Lead || fresh.Role != staleRec.Role || !placedAsRead(fresh, staleRec) {
		t.Fatalf("post-join: role=%q liveEP=%+v placedAsRead=%v err=%v", fresh.Role, liveEP, placedAsRead(fresh, staleRec), err)
	}
	if !slices.Equal(kept, []string{id}) {
		t.Fatalf("kept=%v, want [%s]", kept, id)
	}
	if q := quarantined(t, e, "codex-01"); len(q) != 0 {
		t.Fatalf("the allowed relay %s was quarantined: %v", id, q)
	}
	assertNoQuarantineReason(t, e, "codex-01", id)
}

// When a message remains denied after an in-place role transition (readable or
// unreadable header), quarantineFenced must rewrite the quarantine reason with
// the live reader endpoint and live denial decision rather than leaving stale
// pre-lock q.To or reason metadata on disk.
func TestQuarantineFencedUpdatesReasonForStillDeniedMessageAfterRoleChange(t *testing.T) {
	t.Run("readable_updates_decision_and_to", func(t *testing.T) {
		e, _ := relayFenceWorld(t, true)
		ctx := context.Background()
		put(t, e,
			seed{Handle: "codex-01", Kind: core.Codex, BlockID: "block:a", WindowID: "window:1", SessionID: "session:epic", AgentPID: os.Getpid()},
			seed{Handle: "agy-01", Kind: core.Agy, Role: implementerRole, BlockID: "block:n", WindowID: "window:3", SessionID: "session:other", AgentPID: os.Getpid()},
		)
		for _, h := range []string{"codex-01", "agy-01"} {
			if err := e.AMQ.EnsureMailbox(ctx, e.Paths.Root(), h); err != nil {
				t.Fatal(err)
			}
		}

		staleRec := recordOf(t, e, "codex-01")
		if _, err := e.Join(ctx, Location{Block: "block:a"}, "", implementerRole); err != nil {
			t.Fatalf("join implementer: %v", err)
		}

		// Mail from another Epic is denied as cross_epic for role="" and
		// still denied once codex-01 leads.
		sent, _, err := e.post(ctx, Outgoing{
			Op:    core.Operation{Kind: core.OpSend},
			From:  "agy-01",
			To:    []core.Handle{"codex-01"},
			Check: false,
			Args:  []string{"--kind", "status", "--notify", "wake", "--subject", "routine", "--body", "still denied"},
		})
		if err != nil {
			t.Fatalf("seed cross-Epic send: %v", err)
		}

		kept, err := e.admit(ctx, staleRec)
		if err != nil {
			t.Fatalf("admit(staleRec): %v", err)
		}
		if len(kept) != 0 {
			t.Fatalf("kept=%v, want empty", kept)
		}
		q, err := e.Store.QuarantineReason("codex-01", sent.ID)
		if err != nil {
			t.Fatalf("QuarantineReason: %v", err)
		}
		if q.Decision.Allow || q.Decision.Reason != core.ReasonCrossEpic {
			t.Fatalf("reason=%+v, want denied %s", q.Decision, core.ReasonCrossEpic)
		}
		if q.To.Role != implementerRole || !q.To.Lead {
			t.Fatalf("q.To=%+v, want Role=%q Lead=true", q.To, implementerRole)
		}
	})

	t.Run("unreadable_header_updates_to", func(t *testing.T) {
		e, _ := relayFenceWorld(t, true)
		ctx := context.Background()
		put(t, e, seed{Handle: "codex-01", Kind: core.Codex, BlockID: "block:a", WindowID: "window:1", SessionID: "session:epic", AgentPID: os.Getpid()})
		if err := e.AMQ.EnsureMailbox(ctx, e.Paths.Root(), "codex-01"); err != nil {
			t.Fatal(err)
		}
		staleRec := recordOf(t, e, "codex-01")
		if _, err := e.Join(ctx, Location{Block: "block:a"}, "", implementerRole); err != nil {
			t.Fatalf("join implementer: %v", err)
		}
		if err := os.WriteFile(filepath.Join(amq.Inbox(e.Paths.Root(), "codex-01"), "0000-bad.md"), []byte("corrupt header"), 0o600); err != nil {
			t.Fatal(err)
		}

		kept, err := e.admit(ctx, staleRec)
		if err != nil {
			t.Fatalf("admit(staleRec): %v", err)
		}
		if len(kept) != 0 {
			t.Fatalf("kept=%v, want empty", kept)
		}
		q, err := e.Store.QuarantineReason("codex-01", "0000-bad")
		if err != nil {
			t.Fatalf("QuarantineReason: %v", err)
		}
		if q.Decision.Reason != core.ReasonUnreadableHeader {
			t.Fatalf("reason=%+v, want %s", q.Decision, core.ReasonUnreadableHeader)
		}
		if q.To.Role != implementerRole || !q.To.Lead {
			t.Fatalf("q.To=%+v, want Role=%q Lead=true", q.To, implementerRole)
		}
	})
}

// A concurrent Adopt role transition firing between quarantineFenced's
// pre-lock gatewayEndpoint snapshot and LockLifecycle acquisition must not
// wrongfully quarantine the Operator's relay, allowed once the agent leads,
// under the race detector.
func TestQuarantineFencedConcurrentAdoptRoleTransitionUnderRace(t *testing.T) {
	e, term := relayFenceWorld(t, true)
	ctx := context.Background()

	claudePane(term, "block:a", os.Getpid())
	a1, err := e.Adopt(ctx, Location{Block: "block:a"}, core.Claude, HookInput{SessionID: "conv-race", AgentPID: os.Getpid()})
	if err != nil {
		t.Fatalf("initial adopt: %v", err)
	}
	h := a1.Agent.Handle
	rec := recordOf(t, e, h)
	id := postRelay(t, e, h, false)

	var adopted atomic.Bool
	origNow := e.Now
	e.Now = func() time.Time {
		if adopted.CompareAndSwap(false, true) {
			done := make(chan error, 1)
			go func() {
				term.mu.Lock()
				term.label = "implementer | goal"
				term.mu.Unlock()
				_, aerr := e.Adopt(ctx, Location{Block: "block:a"}, core.Claude, HookInput{SessionID: "conv-race", AgentPID: os.Getpid()})
				done <- aerr
			}()
			if aerr := <-done; aerr != nil {
				t.Errorf("concurrent adopt: %v", aerr)
			}
		}
		return origNow()
	}

	kept, err := e.admit(ctx, rec)
	if err != nil {
		t.Fatalf("admit: %v", err)
	}
	if !adopted.Load() {
		t.Fatal("setup: expected quarantineFenced hook to trigger Adopt")
	}
	if !slices.Equal(kept, []string{id}) {
		t.Fatalf("kept=%v, want [%s]", kept, id)
	}
	if q := quarantined(t, e, h); len(q) != 0 {
		t.Fatalf("the allowed relay %s was quarantined: %v", id, q)
	}
	assertNoQuarantineReason(t, e, h, id)
}
