package app

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// attentionWorld is watcherWorld (lead codex-01, reviewer codex-02,
// implementer codex-03 of session:s) as an Epic of the Hub hub, whose live
// personal agent claude-09 works in it.
func attentionWorld(t *testing.T) (Env, core.SessionKey, string) {
	t.Helper()
	e, _, key := watcherWorld(t)
	hub := physical(t, t.TempDir())
	if err := e.Store.PutEpicLifecycle(store.EpicLifecycle{SessionID: key.SessionID, Server: key.Server, Hub: core.NewHubKey(fakeServer, hub), PersonalHandle: "claude-09", State: store.EpicOpened}); err != nil {
		t.Fatal(err)
	}
	add(t, e, seed{Handle: "claude-09", Kind: core.Claude, Role: core.PersonalRole, Server: fakeServer, BlockID: "block:p",
		SessionID: "session:p", Cwd: hub, AgentPID: os.Getpid(), AdoptedAt: e.Now()})
	// The Hub's ring reaches only a personal agent whose session policy is
	// the Hub's.
	putHub(t, e, "session:p", core.NewHubKey(fakeServer, hub))
	if err := e.AMQ.EnsureMailbox(context.Background(), e.Paths.Root(), "claude-09"); err != nil {
		t.Fatal(err)
	}
	return e, key, hub
}

// attentionRows is the Hub inbox's attention entries, and rings the
// personal agent's notices of hub inbox entries.
func attentionRows(t *testing.T, e Env, hub string) (rows []store.HubInboxEntry, rings int) {
	t.Helper()
	x, err := e.Store.HubInbox(hub)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range x {
		if r.Kind == store.InboxAttention {
			rows = append(rows, r)
		}
	}
	for _, m := range unreadMail(t, e, "claude-09") {
		if strings.Contains(m, `"subject": "notify hub:`) {
			rings++
		}
	}
	return rows, rings
}

// A member blocked on the human past StuckFor is kept in the Hub's inbox as
// waiting_on_the_human once per wait, however often the watcher looks, and
// the personal agent is rung once for it; a later wait is kept again.
func TestAWaitOnTheHumanIsKeptInTheHubOnceAndRung(t *testing.T) {
	e, key, hub := attentionWorld(t)
	ctx := context.Background()
	w := recordOf(t, e, "codex-03")
	since := e.Now().Add(-time.Hour).UTC()
	wait := func(at time.Time) {
		t.Helper()
		if err := e.Store.PutHealthMark(w.BlockID, store.HealthMark{BlockedSince: at, BlockedTold: true, BlockedBy: turnKey(w)}); err != nil {
			t.Fatal(err)
		}
	}
	wait(since)
	for range 3 {
		if err := e.watchAttention(ctx, key); err != nil {
			t.Fatal(err)
		}
	}
	rows, rings := attentionRows(t, e, hub)
	if len(rows) != 1 || rows[0].Subject != attentionWaiting || rows[0].By != "codex-03" || rows[0].Epic != key.SessionID || rings != 1 {
		t.Fatalf("one wait: rows %+v, rings %d; want one waiting_on_the_human row by codex-03 and one ring", rows, rings)
	}
	wait(since.Add(30 * time.Minute))
	if err := e.watchAttention(ctx, key); err != nil {
		t.Fatal(err)
	}
	if rows, rings := attentionRows(t, e, hub); len(rows) != 2 || rings != 2 {
		t.Fatalf("a later wait: rows %+v, rings %d; want two of each", rows, rings)
	}
}

// A wait on the human past StuckFor is kept in the Hub even when the
// watchdog's notice of it to the lead was never sent (BlockedTold unset);
// one younger than StuckFor is not.
func TestAWaitIsKeptInTheHubWhenItsNoticeWasNotSent(t *testing.T) {
	e, key, hub := attentionWorld(t)
	ctx := context.Background()
	w := recordOf(t, e, "codex-03")
	put := func(since time.Time) {
		t.Helper()
		if err := e.Store.PutHealthMark(w.BlockID, store.HealthMark{BlockedSince: since, BlockedBy: turnKey(w)}); err != nil {
			t.Fatal(err)
		}
		if err := e.watchAttention(ctx, key); err != nil {
			t.Fatal(err)
		}
	}
	put(e.Now().Add(-core.StuckFor / 2))
	if rows, _ := attentionRows(t, e, hub); len(rows) != 0 {
		t.Fatalf("a wait younger than StuckFor was kept: %+v", rows)
	}
	put(e.Now().Add(-time.Hour))
	if rows, rings := attentionRows(t, e, hub); len(rows) != 1 || rows[0].Subject != attentionWaiting || rings != 1 {
		t.Fatalf("an untold wait: rows %+v, rings %d", rows, rings)
	}
}

// The lead departing other than by retirement or close is kept in the Hub's
// inbox as lead_departed and rung once, a second finisher of the same
// departure adding nothing; a member's departure is the lead's to hear, not
// the Hub's.
func TestALeadsDepartureIsKeptInTheHubOnceAndRung(t *testing.T) {
	e, _, hub := attentionWorld(t)
	ctx := context.Background()
	reviewer := recordOf(t, e, "codex-02")
	if err := e.park(ctx, reviewer, store.DepartSessionEnd); err != nil {
		t.Fatal(err)
	}
	if rows, rings := attentionRows(t, e, hub); len(rows) != 0 || rings != 0 {
		t.Fatalf("a reviewer's departure reached the Hub: rows %+v, rings %d", rows, rings)
	}
	lead := recordOf(t, e, "codex-01")
	if err := e.park(ctx, lead, store.DepartSessionEnd); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := e.finishDeparture(ctx, lead); err != nil {
			t.Fatal(err)
		}
	}
	rows, rings := attentionRows(t, e, hub)
	if len(rows) != 1 || rows[0].Subject != attentionLeadLeft || rows[0].By != "codex-01" || rings != 1 {
		t.Fatalf("the lead's departure: rows %+v, rings %d; want one lead_departed row by codex-01 and one ring", rows, rings)
	}
	if !strings.Contains(rows[0].Body, "epic revive "+lead.SessionID) {
		t.Errorf("the row does not say how to bring the lead back: %q", rows[0].Body)
	}
}

// A hand-back is kept in the Hub's inbox once and rings the personal agent
// once; the same report again adds neither, and a new one adds one of each.
func TestAHandBackIsKeptInTheHubOnceAndRung(t *testing.T) {
	e, key, hub := attentionWorld(t)
	ctx := context.Background()
	handBacks := func() (n, rings int) {
		t.Helper()
		x, err := e.Store.HubInbox(hub)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range x {
			if r.Kind == store.InboxHandBack && r.Epic == key.SessionID {
				n++
			}
		}
		_, rings = attentionRows(t, e, hub)
		return n, rings
	}
	for range 2 {
		if _, _, err := e.RecordHandBackWith(ctx, Location{Block: "block:o"}, HandBackRequest{Body: "## Review queue\nPR #9\n"}); err != nil {
			t.Fatal(err)
		}
	}
	if n, rings := handBacks(); n != 1 || rings != 1 {
		t.Fatalf("one report twice: %d rows, %d rings; want 1 and 1", n, rings)
	}
	if _, _, err := e.RecordHandBackWith(ctx, Location{Block: "block:o"}, HandBackRequest{Body: "## Review queue\nPR #9 merged\n"}); err != nil {
		t.Fatal(err)
	}
	if n, rings := handBacks(); n != 2 || rings != 2 {
		t.Fatalf("a new report: %d rows, %d rings; want 2 and 2", n, rings)
	}
}

// The session's watcher rebuilds view.json when the session's pulse moved,
// keeping the narrative the lead recorded, and leaves it alone while the
// session is quiet.
func TestTheWatcherRebuildsTheViewWhenThePulseMoves(t *testing.T) {
	e, _, key := watcherWorld(t)
	noOpenObligations(e)
	ctx := context.Background()
	clock := e.Now()
	e.Now = func() time.Time { return clock }
	keepers := []agent{recordOf(t, e, "codex-01")}
	view := func() SessionView {
		t.Helper()
		b, ok, err := e.Store.ReadView(key.SessionID)
		if err != nil || !ok {
			t.Fatalf("no view: %v", err)
		}
		var v SessionView
		if err := json.Unmarshal(b, &v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	if _, err := e.RefreshSessionViewWith(ctx, Location{Block: "block:o"}, RefreshRequest{Summary: "S1 in review"}); err != nil {
		t.Fatal(err)
	}
	first := view()
	clock = clock.Add(time.Minute)
	if err := e.watchOnce(ctx, key, keepers); err != nil {
		t.Fatal(err)
	}
	if v := view(); !v.AsOf.At.Equal(first.AsOf.At) {
		t.Fatalf("a quiet session's view was rebuilt at %v", v.AsOf.At)
	}
	leave(t, e, "codex-03")
	clock = clock.Add(time.Minute)
	if err := e.watchOnce(ctx, key, keepers); err != nil {
		t.Fatal(err)
	}
	v := view()
	if !v.AsOf.At.Equal(clock.UTC()) || v.AsOf.Pulse == first.AsOf.Pulse || v.Narrative == nil || v.Narrative.Text != "S1 in review" {
		t.Fatalf("after codex-03 left: as of %+v (first %+v), narrative %+v", v.AsOf, first.AsOf, v.Narrative)
	}
	for _, m := range v.Members {
		if m.Handle == "codex-03" && m.Live {
			t.Errorf("the rebuilt view still shows codex-03 live: %+v", m)
		}
	}
}

// Two Hubs on different Rex servers may share a directory: an entry of one
// rings that Hub's personal agent, never the other's, even when the other
// is the one the user spoke to last.
func TestAHubEntryRingsOnlyItsOwnServersHub(t *testing.T) {
	e, key, hub := attentionWorld(t)
	ctx := context.Background()
	const otherServer = "unix:///other.sock"
	for _, p := range []store.SessionPolicy{
		{Kind: store.PolicyHub, SessionID: "session:p", Server: fakeServer, HubKey: core.NewHubKey(fakeServer, hub), CreatedAt: e.Now()},
		{Kind: store.PolicyHub, SessionID: "session:q", Server: otherServer, HubKey: core.NewHubKey(otherServer, hub), CreatedAt: e.Now()},
	} {
		if err := e.Store.PutSessionPolicy(p); err != nil {
			t.Fatal(err)
		}
	}
	add(t, e, seed{Handle: "claude-10", Kind: core.Claude, Role: core.PersonalRole, Server: otherServer, BlockID: "block:q",
		SessionID: "session:q", Cwd: hub, AgentPID: os.Getpid(), AdoptedAt: e.Now().Add(time.Hour)})
	if err := e.AMQ.EnsureMailbox(ctx, e.Paths.Root(), "claude-10"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.RecordHandBackWith(ctx, Location{Block: "block:o"}, HandBackRequest{Body: "## Review queue\nPR #9\n"}); err != nil {
		t.Fatal(err)
	}
	rings := func(h core.Handle) (n int) {
		for _, m := range unreadMail(t, e, h) {
			if strings.Contains(m, `"subject": "notify hub:`) {
				n++
			}
		}
		return n
	}
	if own, other := rings("claude-09"), rings("claude-10"); own != 1 || other != 0 {
		t.Fatalf("the hand-back of %s rang its own Hub %d time(s) and the other server's %d", key.SessionID, own, other)
	}
}

// Each hand-back's Hub entry keeps that report whole: one replaced by a
// later report before anyone read the inbox still reads as written.
func TestAReplacedHandBackStaysReadableInTheHub(t *testing.T) {
	e, key, hub := attentionWorld(t)
	ctx := context.Background()
	reports := []string{"first report\nPR #9\n", "second report\nPR #9 merged\n"}
	for _, r := range reports {
		if _, _, err := e.RecordHandBackWith(ctx, Location{Block: "block:o"}, HandBackRequest{Body: r}); err != nil {
			t.Fatal(err)
		}
	}
	x, err := e.Store.HubInbox(hub)
	if err != nil {
		t.Fatal(err)
	}
	var bodies []string
	for _, r := range x {
		if r.Kind == store.InboxHandBack && r.Epic == key.SessionID {
			bodies = append(bodies, r.Body)
		}
	}
	if len(bodies) != 2 || bodies[0] != reports[0] || bodies[1] != reports[1] {
		t.Fatalf("hand-back entries %q, want %q", bodies, reports)
	}
}

// A lead that leaves by a path the watcher does not see (its SessionEnd
// hook) is not shown live by the Epic's view before the next rebuild.
func TestTheViewShowsALeadThatLeftUnseenAsGone(t *testing.T) {
	e, _, key := watcherWorld(t)
	noOpenObligations(e)
	ctx := context.Background()
	if _, err := e.RefreshSessionViewWith(ctx, Location{Block: "block:o"}, RefreshRequest{Summary: "S1 in review"}); err != nil {
		t.Fatal(err)
	}
	if err := e.park(ctx, recordOf(t, e, "codex-01"), store.DepartSessionEnd); err != nil {
		t.Fatal(err)
	}
	b, err := e.cockpitSession(key)
	if err != nil {
		t.Fatal(err)
	}
	var v SessionView
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	for _, m := range v.Members {
		if m.Handle == "codex-01" && (m.Live || m.DepartedAt == nil) {
			t.Fatalf("the departed lead reads %+v", m)
		}
	}
}
