package app

import (
	"context"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// The request identities before v0.27 named the caller, not the Hub. They
// are spelled out here, as their JSON was, so a record written under one can
// be made without any code of the adapter's that knew them.
type (
	preV027Open struct {
		Personal   core.SessionKey `json:"personal"`
		Name       string          `json:"name"`
		Dir        string          `json:"dir"`
		Goal       string          `json:"goal"`
		Asked      string          `json:"asked"`
		Crew       string          `json:"crew"`
		Harness    string          `json:"harness"`
		GoalSHA256 string          `json:"goal_sha256,omitempty"`
	}
	preV027Close struct {
		Hub      string          `json:"hub,omitempty"`
		Personal core.SessionKey `json:"personal"`
		Session  string          `json:"session"`
		Force    bool            `json:"force,omitempty"`
	}
	preV027Revive struct {
		Session  string          `json:"session"`
		Personal core.SessionKey `json:"personal,omitzero"`
		Human    bool            `json:"human,omitempty"`
	}
)

// The pre-v0.27 hashes are pinned: they are the ones 25e3349 computed.
func TestPreV027HashesArePinned(t *testing.T) {
	p := core.SessionKey{Server: fakeServer, SessionID: "session:me"}
	for name, c := range map[string]struct{ got, want string }{
		"open":         {requestHash(preV027Open{Personal: p, Name: "login", Dir: "/tmp/app", Goal: "/tmp/goal.md", Asked: "run it", Crew: "pair"}), "sha256:565b519955c333edb3127589c21678812ee84c7d2eb0cdfce3a55dfbb93e73e4"},
		"close":        {requestHash(preV027Close{Hub: string(core.NewHubKey(fakeServer, "/tmp/hub")), Session: "session:epic", Force: true}), "sha256:9828cab0726f339375fd3726190623bdd2a3e27dffa78e6b00929a6cc6c6d933"},
		"revive":       {requestHash(preV027Revive{Session: "session:epic", Personal: p}), "sha256:0a56341e8e51b20268d917bf4c594b0fbad862a857cdd5955a9814dd567cf969"},
		"human revive": {requestHash(preV027Revive{Session: "session:epic", Human: true}), "sha256:16895ca8e8e030077055f8822e5d36088c44ae86c76c3a43e6968f7648dd6ef1"},
	} {
		if c.got != c.want {
			t.Errorf("%s: %s, want %s", name, c.got, c.want)
		}
	}
}

// An `epic open --op-id` recorded before v0.27, under the identity that
// named its personal agent, is another request now: its retry is refused
// op_id_reused, starts nothing, and leaves the record as it was.
func TestAPreV027OpenHashRefusesWithNoEffect(t *testing.T) {
	e, term, loc, goal := openEpicWorld(t)
	if err := e.Store.PutSessionPolicy(store.SessionPolicy{Kind: store.PolicyHub, SessionID: "session:me", Server: fakeServer, HubKey: core.NewHubKey(fakeServer, physical(t, t.TempDir()))}); err != nil {
		t.Fatal(err)
	}
	adoptPane(t, e, "block:epic-1-1", "claude-03", implementerRole)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	op, err := asPane(e, loc.Block).ResolveOperator(locEnv(loc))
	if err != nil {
		t.Fatal(err)
	}
	req := EpicRequest{Name: "login", Dir: goal[:len(goal)-len("/20261112-epic.md")], Goal: goal, Asked: "run it", OpID: "old-open"}
	if _, err := e.OpenEpicFor(ctx, op, req); err != nil {
		t.Fatal(err)
	}
	rec, _, _ := e.Store.EpicOp(store.EpicOpOpen, req.OpID)
	caller := recordOf(t, e, "claude-01")
	old := requestHash(preV027Open{Personal: caller.Endpoint().Session(), Name: "login", Dir: physical(t, req.Dir), Goal: goal, Asked: "run it"})
	if old == rec.RequestHash {
		t.Fatal("setup: the old and the current open hashes are the same")
	}
	rec.RequestHash = old
	if err := e.Store.PutEpicOp(rec); err != nil {
		t.Fatal(err)
	}
	sessions := len(term.sessions_)
	again, err := e.OpenEpicFor(ctx, op, req)
	if !hasReason(err, "op_id_reused") || again.Replayed || again.SessionID != "" || len(term.sessions_) != sessions {
		t.Fatalf("the old-hash retry: %+v %v; sessions %d, want %d", again, err, len(term.sessions_), sessions)
	}
	if after, _, _ := e.Store.EpicOp(store.EpicOpOpen, req.OpID); after.RequestHash != old {
		t.Fatalf("the old record's hash became %s", after.RequestHash)
	}
}

// An `epic close --op-id` recorded before v0.27 by a personal agent of a Hub
// is refused op_id_reused: nothing is killed, and its record is untouched.
func TestAPreV027CloseHashRefusesWithNoEffect(t *testing.T) {
	e, term, loc := closeWorld(t)
	hub := core.NewHubKey(fakeServer, physical(t, t.TempDir()))
	if err := e.Store.PutSessionPolicy(store.SessionPolicy{Kind: store.PolicyHub, SessionID: "session:me", Server: fakeServer, HubKey: hub}); err != nil {
		t.Fatal(err)
	}
	old := requestHash(preV027Close{Hub: string(hub), Session: "session:epic"})
	now := time.Now().UTC()
	if err := e.Store.PutEpicOp(store.EpicOpRecord{Kind: store.EpicOpClose, OpID: "old-close", RequestHash: old, SessionID: "session:epic", Server: fakeServer, State: store.EpicClosing, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	res, err := closeEpic(e, loc, CloseRequest{Session: "session:epic", Asked: "close it", OpID: "old-close"})
	if !hasReason(err, "op_id_reused") || res.Replayed || len(term.killed) != 0 {
		t.Fatalf("the old-hash close retry: %+v %v; killed %v", res, err, term.killed)
	}
	if after, _, _ := e.Store.EpicOp(store.EpicOpClose, "old-close"); after.RequestHash != old || after.State != store.EpicClosing {
		t.Fatalf("the old close record became %+v", after)
	}
	if lc, _, _ := e.Store.EpicLifecycle("session:epic"); lc.State == store.EpicClosed {
		t.Fatal("the Epic was closed")
	}
}

// An `epic revive --op-id` a personal agent recorded before v0.27, for an
// Epic of a Hub, is refused op_id_reused: no agent is resumed, and its
// record is untouched.
func TestAPreV027ReviveHashRefusesWithNoEffect(t *testing.T) {
	w := newReviveWorld(t)
	lc, _, _ := w.e.Store.EpicLifecycle(reviveSess)
	lc.Hub = core.NewHubKey(fakeServer, physical(t, t.TempDir()))
	if err := w.e.Store.PutEpicLifecycle(lc); err != nil {
		t.Fatal(err)
	}
	old := requestHash(preV027Revive{Session: reviveSess, Personal: core.SessionKey{Server: fakeServer, SessionID: "session:me"}})
	now := time.Now().UTC()
	if err := w.e.Store.PutEpicOp(store.EpicOpRecord{Kind: store.EpicOpRevive, OpID: "old-revive", RequestHash: old, SessionID: reviveSess, Server: fakeServer, State: store.EpicRevived, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	res, err := w.revive(ReviveRequest{OpID: "old-revive"})
	w.term.mu.Lock()
	writes, launches := len(w.term.writesTo), len(w.term.launches)
	w.term.mu.Unlock()
	if !isCode(err, fault.Conflict) || !hasReason(err, "op_id_reused") || res.Replayed || writes != 0 || launches != 0 {
		t.Fatalf("the old-hash revive retry: %+v %v; writes %d, launches %d", res, err, writes, launches)
	}
	if after, _, _ := w.e.Store.EpicOp(store.EpicOpRevive, "old-revive"); after.RequestHash != old {
		t.Fatalf("the old revive record's hash became %s", after.RequestHash)
	}
}
