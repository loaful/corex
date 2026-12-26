package app

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// ownerWorld is attentionWorld (lead codex-01 of the Epic session:s, its Hub
// hub, and the Hub's personal agent claude-09) with a second live personal
// agent of the Hub, claude-05, that the user spoke to after claude-09 and
// that also wins the handle tie-break: the Hub's most recent personal agent
// is claude-05 whatever the Epic's owner is. The Epic's lifecycle names
// owner as the personal agent that opened it ("" for an Epic opened outside
// Rex), and Diagnostics is captured.
// The desktop shows nothing unless a test watches it (onDesktop).
func ownerWorld(t *testing.T, owner core.Handle) (e Env, key core.SessionKey, hub string, diag *bytes.Buffer) {
	t.Helper()
	e, key, hub = attentionWorld(t)
	hubKey := core.NewHubKey(fakeServer, hub)
	if err := e.Store.PutEpicLifecycle(store.EpicLifecycle{SessionID: key.SessionID, Server: key.Server, Hub: hubKey, PersonalHandle: owner, State: store.EpicOpened}); err != nil {
		t.Fatal(err)
	}
	putHub(t, e, "session:p", hubKey)
	putHub(t, e, "session:p5", hubKey)
	add(t, e, seed{Handle: "claude-05", Kind: core.Claude, Role: core.PersonalRole, Server: fakeServer, BlockID: "block:p5",
		SessionID: "session:p5", Cwd: hub, AgentPID: os.Getpid(), AdoptedAt: e.Now()})
	e.touchActivity(context.Background(), recordNamed(t, e, "claude-05"))
	if got, ok := e.mostRecent([]agent{recordNamed(t, e, "claude-05"), recordNamed(t, e, "claude-09")}); !ok || got.Handle != "claude-05" {
		t.Fatalf("the world's most recent personal agent is %s, want claude-05", got.Handle)
	}
	diag = &bytes.Buffer{}
	old := Diagnostics
	Diagnostics = diag
	t.Cleanup(func() { Diagnostics = old })
	return e, key, hub, diag
}

// hubRings is how many doorbells for the Hub's inbox h holds.
func hubRings(t *testing.T, e Env, h core.Handle) (n int) {
	t.Helper()
	for _, m := range unreadMail(t, e, h) {
		if strings.Contains(m, `"subject": "notify hub:`) {
			n++
		}
	}
	return n
}

// wantRings fails unless claude-09 and claude-05 hold owner and other
// doorbells, and nothing in Diagnostics says a ring failed.
func wantRings(t *testing.T, e Env, diag *bytes.Buffer, owner, other int) {
	t.Helper()
	if got09, got05 := hubRings(t, e, "claude-09"), hubRings(t, e, "claude-05"); got09 != owner || got05 != other {
		t.Errorf("rings: claude-09 %d, claude-05 %d; want %d and %d", got09, got05, owner, other)
	}
	if strings.Contains(diag.String(), "ring the Hub") {
		t.Errorf("a ring failed:\n%s", diag)
	}
}

// waitOnTheHuman marks codex-03 of the Epic blocked on the user past
// StuckFor and lets the watcher look, which keeps an attention entry.
func waitOnTheHuman(t *testing.T, e Env, key core.SessionKey) {
	t.Helper()
	w := recordOf(t, e, "codex-03")
	if err := e.Store.PutHealthMark(w.BlockID, store.HealthMark{BlockedSince: e.Now().Add(-time.Hour).UTC(), BlockedTold: true, BlockedBy: turnKey(w)}); err != nil {
		t.Fatal(err)
	}
	if err := e.watchAttention(context.Background(), key); err != nil {
		t.Fatal(err)
	}
}

// The Epic's own personal agent (the one that opened it) hears each of its
// Hub doorbells (a hand-back, an attention, and a remote Operator's
// amendment) even when the user spoke to another personal agent of the Hub
// since. A personal agent's own proposal rings neither of the Hub's two live
// personal agents: it finishes the proposal in its own pane.
func TestHubDoorbellsRingTheEpicsOwnPersonalAgent(t *testing.T) {
	e, key, hub, diag := ownerWorld(t, "claude-09")
	ctx := context.Background()
	if _, _, err := e.RecordHandBackWith(ctx, Location{Block: "block:o"}, HandBackRequest{Body: "## Review queue\nPR #9\n"}); err != nil {
		t.Fatal(err)
	}
	wantRings(t, e, diag, 1, 0)
	waitOnTheHuman(t, e, key)
	wantRings(t, e, diag, 2, 0)
	if _, err := e.Store.PutGrant(store.Grant{Asked: "fix it", RelayedBy: "claude-09", RelayedRole: core.GrantRolePersonal, RelayedAt: e.Now().UTC(), SessionID: key.SessionID}); err != nil {
		t.Fatal(err)
	}
	// The Hub's Operator proposes to an Epic linked to it, from claude-09's
	// pane.
	if err := e.Store.PutLink(core.Link{Hub: core.NewHubKey(fakeServer, hub), Personal: core.SessionKey{Server: fakeServer, SessionID: "session:p"},
		PreferredPersonal: "claude-09", Epic: key}); err != nil {
		t.Fatal(err)
	}
	// The test process stands for the Epic's lead too, so the pane's agent is
	// a process of its own.
	pane := seedOf(recordOf(t, e, "claude-09"))
	pane.AgentPID = agentProcess(t)
	put(t, e, pane)
	e.Ancestors = func() ([]proc, error) { return []proc{{PID: fakePID + 9001}}, nil }
	own, err := asPane(e, "block:p").ProposeAmendment(ctx, paneEnv("block:p"), AmendRequest{Session: key.SessionID, Asked: "merge it", OpID: "op-1"})
	if err != nil {
		t.Fatal(err)
	}
	if a, ok, err := e.Store.Amendment(key.SessionID, hub, own.AmID); err != nil || !ok || a.ProposedRole != core.GrantRolePersonal {
		t.Fatalf("the pane's proposal %+v %v %v: want a personal agent's", a, ok, err)
	}
	wantRings(t, e, diag, 2, 0)
	// Its replay, from anywhere, rings nobody either: the sealed proposal
	// decides, never the caller.
	if _, err := e.ProposeAmendment(ctx, userEnv, AmendRequest{Hub: hub, Session: key.SessionID, Asked: "merge it", OpID: "op-1"}); err != nil {
		t.Fatal(err)
	}
	wantRings(t, e, diag, 2, 0)
	// An Operator outside Rex (the user's terminal, Her) proposes: its
	// proposal rings the Epic's own personal agent, from operator.
	if _, err := e.ProposeAmendment(ctx, userEnv, AmendRequest{Hub: hub, Session: key.SessionID, Asked: "also cover logout", OpID: "op-2"}); err != nil {
		t.Fatal(err)
	}
	wantRings(t, e, diag, 3, 0)
	kept, err := e.admitMail(ctx, recordNamed(t, e, "claude-09"))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := e.mailSentence(kept); err != nil || !strings.HasPrefix(got, "AMQ: 3 unread from operator, epic.") {
		t.Fatalf("claude-09's notice %q %v, want from operator and epic", got, err)
	}
}

// onDesktop records what e shows on the user's desktop.
func onDesktop(e *Env) *[]string {
	var shown []string
	e.Notify = func(title, text string) error {
		shown = append(shown, title+"\n"+text)
		return nil
	}
	return &shown
}

// With its owner gone (departed, or its block unreachable), or with no owner
// at all (an Epic opened outside Rex), a report rings nobody, however lately
// the user spoke to another personal agent of the Hub: it is shown on the
// desktop once and the inbox keeps it. An owner recorded only on the Hub's
// link to the Epic is the owner too.
func TestAReportWithNoLiveOwnerIsShownOnTheDesktop(t *testing.T) {
	ctx := context.Background()
	handBack := func(t *testing.T, e Env) {
		t.Helper()
		if _, _, err := e.RecordHandBackWith(ctx, Location{Block: "block:o"}, HandBackRequest{Body: "## Review queue\nPR #9\n"}); err != nil {
			t.Fatal(err)
		}
	}
	wantShown := func(t *testing.T, shown *[]string, n int) {
		t.Helper()
		if len(*shown) != n {
			t.Errorf("shown on the desktop: %q, want %d notices", *shown, n)
		}
	}
	t.Run("owner departed", func(t *testing.T) {
		e, key, hub, diag := ownerWorld(t, "claude-09")
		shown := onDesktop(&e)
		lc, _, _ := e.Store.EpicLifecycle(key.SessionID)
		lc.Name = "auth refresh"
		if err := e.Store.PutEpicLifecycle(lc); err != nil {
			t.Fatal(err)
		}
		leave(t, e, "claude-09")
		handBack(t, e)
		wantRings(t, e, diag, 0, 0)
		wantShown(t, shown, 1)
		if n := (*shown)[0]; !strings.Contains(n, "auth refresh") || !strings.Contains(n, "Hand-back 1") || !strings.Contains(n, hub) || strings.Contains(n, "PR #9") {
			t.Errorf("the notice: %q; want the Epic, the hand-back, and the Hub, not the report", n)
		}
		// Nothing shows it again: not a retry, not a sweep.
		x, err := e.Store.HubInbox(hub)
		if err != nil || len(x) != 1 || x[0].Kind != store.InboxHandBack {
			t.Fatalf("the inbox: %+v %v; want the hand-back kept", x, err)
		}
		e.ringHub(ctx, x[0])
		for range 2 {
			if err := e.HubSweep(ctx, x[0].HubKey); err != nil {
				t.Fatal(err)
			}
		}
		wantShown(t, shown, 1)
		wantRings(t, e, diag, 0, 0)
	})
	t.Run("owner unreachable", func(t *testing.T) {
		e, _, _, diag := ownerWorld(t, "claude-09")
		term := e.Rex.(*fakeTerm)
		term.mu.Lock()
		term.closed = append(term.closed, "block:p")
		term.mu.Unlock()
		shown := onDesktop(&e)
		handBack(t, e)
		wantRings(t, e, diag, 0, 0)
		wantShown(t, shown, 1)
	})
	t.Run("no owner", func(t *testing.T) {
		e, _, _, diag := ownerWorld(t, "")
		shown := onDesktop(&e)
		handBack(t, e)
		wantRings(t, e, diag, 0, 0)
		wantShown(t, shown, 1)
	})
	t.Run("owner on the link", func(t *testing.T) {
		e, key, hub, diag := ownerWorld(t, "")
		if err := e.Store.PutLink(core.Link{Hub: core.NewHubKey(fakeServer, hub), Personal: core.SessionKey{Server: fakeServer, SessionID: "session:p"},
			PreferredPersonal: "claude-09", Epic: key}); err != nil {
			t.Fatal(err)
		}
		shown := onDesktop(&e)
		handBack(t, e)
		wantRings(t, e, diag, 1, 0)
		wantShown(t, shown, 0)
	})
	// claude-09 is first adopted at adopted; the Epic was opened (or linked)
	// an hour ago by the claude-09 of that time.
	recorded := func(t *testing.T, e Env, adopted time.Duration, onLink bool) {
		t.Helper()
		key, opened := core.SessionKey{Server: fakeServer, SessionID: "session:s"}, e.Now().Add(-time.Hour).UTC()
		lc, _, err := e.Store.EpicLifecycle(key.SessionID)
		if err != nil {
			t.Fatal(err)
		}
		if onLink {
			lc.PersonalHandle = ""
			if err := e.Store.PutLink(core.Link{Hub: lc.Hub, Personal: core.SessionKey{Server: fakeServer, SessionID: "session:p"},
				PreferredPersonal: "claude-09", Epic: key, CreatedAt: opened}); err != nil {
				t.Fatal(err)
			}
		} else {
			lc.OpenedAt = opened
		}
		if err := e.Store.PutEpicLifecycle(lc); err != nil {
			t.Fatal(err)
		}
		s := seedOf(recordOf(t, e, "claude-09"))
		s.FirstAdoptedAt = e.Now().Add(adopted).UTC()
		if err := putSeed(e.Store, s); err != nil {
			t.Fatal(err)
		}
	}
	for _, onLink := range []bool{false, true} {
		where := map[bool]string{false: "lifecycle", true: "link"}[onLink]
		t.Run("owner's handle taken afresh, on the "+where, func(t *testing.T) {
			e, _, _, diag := ownerWorld(t, "claude-09")
			shown := onDesktop(&e)
			recorded(t, e, 0, onLink)
			handBack(t, e)
			wantRings(t, e, diag, 0, 0)
			wantShown(t, shown, 1)
		})
		t.Run("owner since before the record, on the "+where, func(t *testing.T) {
			e, _, _, diag := ownerWorld(t, "claude-09")
			recorded(t, e, -2*time.Hour, onLink)
			handBack(t, e)
			wantRings(t, e, diag, 1, 0)
		})
	}
}

// A retry of a ring its owner heard, or still holds, rings nobody again,
// whoever owns the Epic by then.
func TestAHeardRingIsNotRungForTheNextOwner(t *testing.T) {
	e, key, hub, diag := ownerWorld(t, "claude-09")
	ctx := context.Background()
	shown := onDesktop(&e)
	if _, _, err := e.RecordHandBackWith(ctx, Location{Block: "block:o"}, HandBackRequest{Body: "## Review queue\nPR #9\n"}); err != nil {
		t.Fatal(err)
	}
	wantRings(t, e, diag, 1, 0)
	x, err := e.Store.HubInbox(hub)
	if err != nil || len(x) != 1 || x[0].Epic != key.SessionID {
		t.Fatalf("the inbox: %+v %v", x, err)
	}
	e.ringHub(ctx, x[0])
	wantRings(t, e, diag, 1, 0)
	// It read the ring, then left; another owns the Epic since.
	drainRings(t, e, "claude-09")
	leave(t, e, "claude-09")
	setOwner(t, e, key, "claude-05")
	e.ringHub(ctx, x[0])
	if err := e.HubSweep(ctx, x[0].HubKey); err != nil {
		t.Fatal(err)
	}
	wantRings(t, e, diag, 0, 0)
	if len(*shown) != 0 {
		t.Errorf("a heard ring is shown: %q", *shown)
	}
}

// setOwner makes h the owner the Epic key's lifecycle names.
func setOwner(t *testing.T, e Env, key core.SessionKey, h core.Handle) {
	t.Helper()
	lc, ok, err := e.Store.EpicLifecycle(key.SessionID)
	if err != nil || !ok {
		t.Fatalf("lifecycle of %s: %v %v", key.SessionID, ok, err)
	}
	lc.PersonalHandle = h
	if err := e.Store.PutEpicLifecycle(lc); err != nil {
		t.Fatal(err)
	}
}

// drainRings moves h's unread mail to read, as `mail drain` does.
func drainRings(t *testing.T, e Env, h core.Handle) {
	t.Helper()
	dir := filepath.Join(e.Paths.Root(), "agents", string(h))
	ids, err := amq.IDs(e.Paths.Root(), string(h), amq.BoxUnread)
	if err != nil || len(ids) == 0 {
		t.Fatalf("%s's unread mail: %v %v", h, ids, err)
	}
	for _, id := range ids {
		from, to := filepath.Join(dir, filepath.FromSlash(string(amq.BoxUnread)), id+".md"), filepath.Join(dir, filepath.FromSlash(string(amq.BoxDrained)), id+".md")
		if err := os.Rename(from, to); err != nil {
			t.Fatal(err)
		}
	}
}

// `hub notify` from an outside producer keeps its rule: the Hub's most
// recent personal agent, or the one --personal names, whoever owns the
// Hub's Epics.
func TestHubNotifyIgnoresTheEpicsOwner(t *testing.T) {
	e, _, hub, _ := ownerWorld(t, "claude-09")
	for _, c := range []struct {
		r    NotifyRequest
		want core.Handle
	}{
		{NotifyRequest{Ref: "inbox:1", EventID: "ev-hub", Hub: hub}, "claude-05"},
		{NotifyRequest{Ref: "timer:1", EventID: "ev-any"}, "claude-05"},
		{NotifyRequest{Ref: "inbox:2", EventID: "ev-named", Hub: hub, Personal: "claude-09"}, "claude-09"},
	} {
		if res, err := notify(t, e, c.r); err != nil || res.Status != NotifyNotified || res.To != c.want {
			t.Errorf("%+v: %+v %v, want %s", c.r, res, err, c.want)
		}
	}
}
