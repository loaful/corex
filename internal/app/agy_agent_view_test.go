package app

import (
	"context"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
)

// est9 toggled Agent View in agy-03's pane: a second conversation's
// SessionStart in the same agy process was adopted after the first, and back
// in the first every corex command failed with no_identity (2026-12-20).
// Both conversations run in the pane's process, so each one's tool shell is
// agy-03's; a conversation no hook adopted, and an adopted one asked from
// another process, are not.
func TestAnAgyAgentViewConversationKeepsThePanesIdentity(t *testing.T) {
	term := &fakeTerm{state: "working"}
	e := realAmqEnv(t, term)
	term.fgs = map[string]rex.Process{block: {PID: os.Getpid(), Name: "agy"}}
	ctx := context.Background()
	loc := Location{Block: block}
	for _, conversation := range []string{"first", "agent-view"} {
		if _, err := e.Hook(ctx, EventSessionStart, core.Agy, loc, HookInput{ConversationID: conversation}); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { _ = e.Depart(ctx, loc, HookInput{}) })
	rec, _, _ := e.agentAt(block)
	if rec.Session() != "agent-view" || !slices.Equal(rec.Sessions, []string{"first", "agent-view"}) {
		t.Fatalf("setup: %+v", rec.Identity)
	}
	e.Ancestors = agyAt(os.Getpid())
	caller := func(conversation string) (Location, error) {
		return e.Caller(ctx, envOf("ANTIGRAVITY_CONVERSATION_ID", conversation, "REX_BLOCK", block))
	}
	for _, conversation := range []string{"first", "agent-view"} {
		if got, err := caller(conversation); err != nil || got.Block != block {
			t.Errorf("a tool shell of %s: %+v, %v; want %s", conversation, got, err, block)
		}
	}
	// Going back to the first fires its hooks: they leave the record as it is.
	if _, err := e.Hook(ctx, EventPreInvocation, core.Agy, loc, HookInput{ConversationID: "first"}); err != nil {
		t.Fatal(err)
	}
	if now, _, _ := e.agentAt(block); !reflect.DeepEqual(now, rec) {
		t.Errorf("the first conversation's hook rewrote the record: %+v, was %+v", now, rec)
	}
	if _, err := caller("first"); err != nil {
		t.Errorf("the first conversation after its own hook: %v", err)
	}
	// Its turn ends with no Stop (Esc with a background task running): agy's
	// idle title for it settles the turn its hook opened.
	if tr, ok, err := e.Store.Turn(rec.Handle); err != nil || !ok || tr.Phase != core.TurnWorking || tr.SessionID != "first" {
		t.Fatalf("the first conversation's turn: %+v ok=%v err=%v", tr, ok, err)
	}
	e.PaneTitle(loc, core.Agy, PaneTitleInput{Cwd: "/w/proj", AgentState: "idle", ConversationID: "first"})
	if tr, _, err := e.Store.Turn(rec.Handle); err != nil || tr.Phase != core.TurnIdle {
		t.Errorf("agy's idle title for the first conversation left its turn %+v, %v", tr, err)
	}
	// A conversation no hook adopted (a subagent) has no identity.
	if _, err := caller("never-adopted"); err == nil || !strings.Contains(err.Error(), "has no AMQ identity") {
		t.Errorf("an unadopted conversation: %v", err)
	}
	// Nor has an adopted conversation asked from another agy process.
	e.Ancestors = func() ([]proc, error) {
		return []proc{{PID: 0x3ffffff2, Name: "corex"}, {PID: 0x3ffffff1, Name: "agy"}}, nil
	}
	for _, conversation := range []string{"first", "agent-view"} {
		if _, err := caller(conversation); err == nil {
			t.Errorf("%s from another process borrowed the pane's identity", conversation)
		}
	}
}

// A session that is a live agent's current one is that agent's, whichever
// other agy record also adopted it once; only a session no record holds as
// current falls back to the records that adopted it, and two of those are
// ambiguous rather than either's. Other kinds never fall back.
func TestMatchEnvSessionsPrefersTheCurrentHolder(t *testing.T) {
	live := func(h core.Handle, kind core.Kind, sessions ...string) agent {
		return agent{Identity: store.Identity{Handle: h, Kind: kind, Sessions: sessions}, lease: &store.Lease{Handle: h}}
	}
	recs := []agent{
		live("agy-01", core.Agy, "a", "b"),
		live("agy-02", core.Agy, "b", "a"),
		live("agy-03", core.Agy, "c", "d"),
		live("agy-04", core.Agy, "c", "e"),
		live("claude-01", core.Claude, "x", "y"),
	}
	for _, c := range []struct {
		session, envVar string
		want            core.Handle // "" wants no match
		ambiguous       bool
	}{
		{"b", "ANTIGRAVITY_CONVERSATION_ID", "agy-01", false},
		{"a", "ANTIGRAVITY_CONVERSATION_ID", "agy-02", false},
		{"d", "ANTIGRAVITY_CONVERSATION_ID", "agy-03", false},
		{"c", "ANTIGRAVITY_CONVERSATION_ID", "", true},
		{"z", "ANTIGRAVITY_CONVERSATION_ID", "", false},
		{"x", "CLAUDE_CODE_SESSION_ID", "", false},
	} {
		res := matchEnvSessions(recs, envOf(c.envVar, c.session))
		switch {
		case c.want != "":
			if len(res.matched) != 1 || res.matched[0].rec.Handle != c.want {
				t.Errorf("%s: %+v, want %s", c.session, res, c.want)
			}
		case c.ambiguous:
			if len(res.ambiguous) != 1 || len(res.matched) != 0 {
				t.Errorf("%s: %+v, want ambiguous", c.session, res)
			}
		default:
			if len(res.unadopted) != 1 || len(res.matched) != 0 {
				t.Errorf("%s: %+v, want unadopted", c.session, res)
			}
		}
	}
}
