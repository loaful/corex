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
// Hub doorbells (a hand-back, an attention, and another Operator's request
// to amend the grant) even when the user spoke to another personal agent of
// the Hub since. A personal agent's own amendment rings neither of the Hub's
// two live personal agents: as a seat of the Hub it commits the revision
// itself, in its own pane.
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
	own, err := asPane(e, "block:p").Amend(ctx, paneEnv("block:p"), AmendRequest{Session: key.SessionID, Asked: "merge it", BaseRevision: 1, OpID: "op-1"})
	if err != nil || own.Mode != AmendCommitted || own.Revision != 2 {
		t.Fatalf("the pane's amendment %+v %v", own, err)
	}
	if c, _, err := e.Store.GrantChain(key.SessionID); err != nil || c.Head().Revision != 2 || c.RevisionOf(2).Proposal.ProposedRole != core.GrantRolePersonal {
		t.Fatalf("the pane's revision %+v %v: want a personal agent's", c, err)
	}
	wantRings(t, e, diag, 2, 0)
	// Its replay, from anywhere, rings nobody either: the revision decides,
	// never the caller.
	if _, err := e.Amend(ctx, userEnv, AmendRequest{Hub: hub, Session: key.SessionID, Asked: "merge it", BaseRevision: 1, OpID: "op-1"}); err != nil {
		t.Fatal(err)
	}
	wantRings(t, e, diag, 2, 0)
	// Another Operator (here the Epic's member codex-03) can only ask: its
	// request rings the Epic's own personal agent, from operator.
	req := requester(t, e)
	if _, err := asPane(e, "block:codex-12").Amend(ctx, req, AmendRequest{Hub: hub, Session: key.SessionID, Asked: "also cover logout", OpID: "op-2"}); err != nil {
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
	e.Notify = func(_ Location, title, text string) error {
		shown = append(shown, title+"\n"+text)
		return nil
	}
	return &shown
}

// With its owner gone (departed, or its block unreachable), or with no owner
// at all (an Epic opened outside Rex), a report rings nobody, however lately
// the user spoke to another personal agent of the Hub: the inbox keeps it and
// lists it as waiting. It is not shown on the desktop: the desktop is one
// human endpoint among the seats, and the delivery slot (S3) is what tells
// the human of what waits. An owner recorded only on the Hub's link to the
// Epic is the owner too.
func TestAReportWithNoLiveOwnerWaitsInTheInbox(t *testing.T) {
	ctx := context.Background()
	handBack := func(t *testing.T, e Env) {
		t.Helper()
		if _, _, err := e.RecordHandBackWith(ctx, Location{Block: "block:o"}, HandBackRequest{Body: "## Review queue\nPR #9\n"}); err != nil {
			t.Fatal(err)
		}
	}
	wantShown := func(t *testing.T, shown *[]string) {
		t.Helper()
		if len(*shown) != 0 {
			t.Errorf("shown on the desktop: %q, want nothing: an unowned ring is the inbox's to keep", *shown)
		}
	}
	// waits fails unless the Hub lists its entry as waiting.
	waits := func(t *testing.T, e Env, hub string) {
		t.Helper()
		x, err := e.Store.HubInbox(hub)
		if err != nil || len(x) == 0 {
			t.Fatalf("the inbox: %+v %v", x, err)
		}
		seqs, err := e.Store.HubWaits(x[0].HubKey)
		if err != nil || len(seqs) != 1 || seqs[0] != x[0].Seq {
			t.Errorf("waiting: %v %v; want the entry %d waiting", seqs, err, x[0].Seq)
		}
	}
	t.Run("owner departed", func(t *testing.T) {
		e, key, hub, diag := ownerWorld(t, "claude-09")
		shown := onDesktop(&e)
		panes := noticePanes(&e)
		lc, _, _ := e.Store.EpicLifecycle(key.SessionID)
		lc.Name = "auth refresh"
		if err := e.Store.PutEpicLifecycle(lc); err != nil {
			t.Fatal(err)
		}
		leave(t, e, "claude-09")
		handBack(t, e)
		wantRings(t, e, diag, 0, 0)
		wantShown(t, shown)
		x, err := e.Store.HubInbox(hub)
		if err != nil || len(x) != 1 || x[0].Kind != store.InboxHandBack {
			t.Fatalf("the inbox: %+v %v; want the hand-back kept", x, err)
		}
		waits(t, e, hub)
		// Nothing shows it, and a retry or a sweep leaves it waiting.
		e.ringHub(ctx, x[0])
		for range 2 {
			if err := e.HubSweep(ctx, x[0].HubKey); err != nil {
				t.Fatal(err)
			}
		}
		wantShown(t, shown)
		wantPanes(t, panes)
		wantRings(t, e, diag, 0, 0)
		waits(t, e, hub)
	})
	// Its lead left too: no notice leads anywhere, since there is none.
	t.Run("owner and lead departed", func(t *testing.T) {
		e, key, hub, _ := ownerWorld(t, "")
		onDesktop(&e)
		panes := noticePanes(&e)
		lead := e.leadPane(key)
		if a, ok, err := e.agentAt(lead.Block); err != nil || !ok {
			t.Fatalf("the lead: %v %v", ok, err)
		} else {
			leave(t, e, a.Handle)
		}
		e.ringHub(ctx, ringRow(t, e, key, hub, "left"))
		wantPanes(t, panes)
		waits(t, e, hub)
	})
	t.Run("owner unreachable", func(t *testing.T) {
		e, _, hub, diag := ownerWorld(t, "claude-09")
		term := e.Rex.(*fakeTerm)
		term.mu.Lock()
		term.closed = append(term.closed, "block:p")
		term.mu.Unlock()
		shown := onDesktop(&e)
		handBack(t, e)
		wantRings(t, e, diag, 0, 0)
		wantShown(t, shown)
		waits(t, e, hub)
	})
	t.Run("no owner", func(t *testing.T) {
		e, _, hub, diag := ownerWorld(t, "")
		shown := onDesktop(&e)
		handBack(t, e)
		wantRings(t, e, diag, 0, 0)
		wantShown(t, shown)
		waits(t, e, hub)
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
		wantShown(t, shown)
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
			e, _, hub, diag := ownerWorld(t, "claude-09")
			shown := onDesktop(&e)
			recorded(t, e, 0, onLink)
			handBack(t, e)
			wantRings(t, e, diag, 0, 0)
			wantShown(t, shown)
			waits(t, e, hub)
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
