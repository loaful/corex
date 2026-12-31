package app

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// sweep runs n whole passes over x's Hub.
func sweep(t *testing.T, e Env, hub core.HubKey, n int) {
	t.Helper()
	for range n {
		if err := e.HubSweep(context.Background(), hub); err != nil {
			t.Fatal(err)
		}
	}
}

// An entry nobody heard is not shown on the user's desktop, an Epic open or
// closed: the desktop is one human endpoint among the seats, and what waits
// for the human is the human queue's (the delivery slot). The entry waits in
// the Hub's inbox (HubWaits) while its Epic is open, and its ring is
// suppressed, ringing nobody, when its Epic closes.
func TestAnEntryNobodyHeardIsShownNothingOnTheDesktop(t *testing.T) {
	for _, closed := range []bool{false, true} {
		t.Run(map[bool]string{false: "open", true: "closed"}[closed], func(t *testing.T) {
			e, key, hub, _ := ownerWorld(t, "")
			ctx := context.Background()
			openRingStore(t, e, hub)
			x := ringRow(t, e, key, hub, "nobody")
			if closed {
				closeLifecycle(t, e, key)
			}
			tries := 0
			e.Notify = func(Location, string, string) error {
				tries++
				return errors.New("notification center is not running")
			}
			o, err := e.ringFresh(ctx, x)
			if err != nil {
				t.Fatalf("ring: %v", err)
			}
			sweep(t, e, x.HubKey, 2)
			if tries != 0 {
				t.Errorf("the desktop was told %d times of an entry nobody heard", tries)
			}
			r, _, err := e.Store.HubRing(x.HubKey, x.Seq, x.DedupeKey)
			if err != nil || !r.ShownAt.IsZero() {
				t.Fatalf("ring %+v %v: want no notice recorded", r, err)
			}
			waits, err := e.Store.HubWaits(x.HubKey)
			if want := map[bool][]int64{false: {x.Seq}, true: nil}[closed]; err != nil || !slices.Equal(waits, want) {
				t.Fatalf("waiting %v %v, want %v", waits, err, want)
			}
			if closed {
				if o.Status != ringSuppressed || o.Route != routeEpicClosed || r.Suppressed != store.RingEpicClosed {
					t.Errorf("a closed Epic's unheard entry: %+v, ring %+v; want suppressed", o, r)
				}
				return
			}
			if o.Status != ringWaiting || o.Route != routeNoLiveOwner {
				t.Errorf("ring %+v, want waiting on no_live_owner", o)
			}
		})
	}
}

// A desktop notice that is the desktop's own (an entry for nobody) counts as
// shown only once the desktop took it: one that failed, or that
// COREX_NO_DESKTOP turned off, stays owed and the next sweep tries again, and
// the record says shown only afterwards, so a crash between the two shows
// twice and never leaves an entry recorded and unshown.
func TestADesktopNoticeNotShownStaysOwed(t *testing.T) {
	for name, refusal := range map[string]error{"failed": errors.New("notification center is not running"), "turned off": errDesktopOff} {
		t.Run(name, func(t *testing.T) {
			e, _, hub, _ := ownerWorld(t, "")
			ctx := context.Background()
			openRingStore(t, e, hub)
			x, _, err := e.Store.AppendHubInbox(ctx, hub, store.HubInboxEntry{
				HubKey: core.NewHubKey(fakeServer, hub), Kind: store.InboxNotice, Subject: "a note",
				Body: "It waits.", DedupeKey: "note:" + name,
			}, e.Now())
			if err != nil {
				t.Fatal(err)
			}
			tries := 0
			e.Notify = func(Location, string, string) error { tries++; return refusal }
			_, err = e.ringFresh(ctx, x)
			if (err != nil) != (refusal != errDesktopOff) {
				t.Errorf("ring while the desktop is %s: %v", name, err)
			}
			sweep(t, e, x.HubKey, 2)
			r, _, err := e.Store.HubRing(x.HubKey, x.Seq, x.DedupeKey)
			if err != nil || !r.ShownAt.IsZero() || r.Suppressed != "" || tries != 3 {
				t.Fatalf("after %d refused notices: %+v %v; want it owed", tries, r, err)
			}
			if waits, err := e.Store.HubWaits(x.HubKey); err != nil || !slices.Equal(waits, []int64{x.Seq}) {
				t.Fatalf("waiting %v %v", waits, err)
			}
			shown := 0
			e.Notify = func(Location, string, string) error {
				shown++
				if r, _, err := e.Store.HubRing(x.HubKey, x.Seq, x.DedupeKey); err != nil || !r.ShownAt.IsZero() {
					t.Errorf("recorded as shown before it is: %+v %v", r, err)
				}
				return nil
			}
			sweep(t, e, x.HubKey, 2)
			if shown != 1 {
				t.Fatalf("shown %d times once the desktop works, want 1", shown)
			}
			if waits, err := e.Store.HubWaits(x.HubKey); err != nil || len(waits) != 0 {
				t.Fatalf("still waiting: %v %v", waits, err)
			}
		})
	}
}

// An entry that waits holds back none after it: a later one of an owned Epic
// rings, the sweep reads neither again but the waiting one, and that one
// rings its owner once it has one. An entry nobody heard is shown nothing.
func TestAWaitingEntryHoldsBackNoneAfterIt(t *testing.T) {
	e, key, hub, _ := ownerWorld(t, "claude-09")
	shown := onDesktop(&e)
	openRingStore(t, e, hub)
	other := core.SessionKey{Server: key.Server, SessionID: "session:other"}
	hubKey := core.NewHubKey(fakeServer, hub)
	if err := e.Store.PutEpicLifecycle(store.EpicLifecycle{SessionID: other.SessionID, Server: other.Server, Hub: hubKey, State: store.EpicOpened}); err != nil {
		t.Fatal(err)
	}
	waiting := ringRow(t, e, other, hub, "nobody's")
	rung := ringRow(t, e, key, hub, "owned")
	sweep(t, e, hubKey, 2)
	if a, b := hubRings(t, e, "claude-09"), hubRings(t, e, "claude-05"); a != 1 || b != 0 || len(*shown) != 0 {
		t.Fatalf("rings %d and %d, shown %q; want the owned entry rung and the other waiting, shown nothing", a, b, *shown)
	}
	m, _, err := e.Store.HubRingMeta(hubKey)
	if waits, werr := e.Store.HubWaits(hubKey); err != nil || werr != nil || m.SettledThrough != rung.Seq || !slices.Equal(waits, []int64{waiting.Seq}) {
		t.Fatalf("bounds %+v, waiting %v; %v %v", m, waits, err, werr)
	}
	setOwner(t, e, other, "claude-05")
	sweep(t, e, hubKey, 2)
	if a, b := hubRings(t, e, "claude-09"), hubRings(t, e, "claude-05"); a != 1 || b != 1 || len(*shown) != 0 {
		t.Fatalf("under its owner: rings %d and %d, shown %q", a, b, *shown)
	}
	if waits, err := e.Store.HubWaits(hubKey); err != nil || len(waits) != 0 {
		t.Fatalf("still waiting: %v %v", waits, err)
	}
}

// An entry nobody heard when its Epic closes is suppressed: it rings nobody,
// an owner that arrives later included, is shown nothing on the desktop, and
// no longer waits.
func TestAClosedEpicsUnheardEntryIsSuppressedAndRingsNobody(t *testing.T) {
	e, key, hub, _ := ownerWorld(t, "claude-09")
	shown := onDesktop(&e)
	openRingStore(t, e, hub)
	back := seedOf(recordOf(t, e, "claude-09"))
	release(t, e, "claude-09")
	waited := ringRow(t, e, key, hub, "waited")
	sweep(t, e, waited.HubKey, 1)
	if waits, err := e.Store.HubWaits(waited.HubKey); err != nil || !slices.Equal(waits, []int64{waited.Seq}) {
		t.Fatalf("an unheard entry of an open Epic waits: %v %v", waits, err)
	}
	unheard := ringRow(t, e, key, hub, "unheard")
	closeLifecycle(t, e, key)
	sweep(t, e, waited.HubKey, 2)
	put(t, e, back)
	sweep(t, e, waited.HubKey, 1)
	if n := hubRings(t, e, "claude-09") + hubRings(t, e, "claude-05"); n != 0 {
		t.Errorf("a closed Epic's entries rang %d times", n)
	}
	if len(*shown) != 0 {
		t.Errorf("shown %q; want nothing", *shown)
	}
	for _, x := range []store.HubInboxEntry{waited, unheard} {
		if r := ringRecord(t, e, x); r.Suppressed != store.RingEpicClosed || !r.ShownAt.IsZero() {
			t.Errorf("entry %d's ring %+v; want suppressed, shown nothing", x.Seq, r)
		}
	}
	if waits, err := e.Store.HubWaits(waited.HubKey); err != nil || len(waits) != 0 {
		t.Errorf("a closed Epic's entries still wait: %v %v", waits, err)
	}
}

// A hand-back stored without its inbox row, by a run that died before it
// wrote it (its lifecycle entry too, or not), gets the row from the next
// sweep, once, and rings.
func TestASweepKeepsAStoredHandBackWithoutItsRow(t *testing.T) {
	for _, listed := range []bool{true, false} {
		t.Run(map[bool]string{true: "listed", false: "not listed"}[listed], func(t *testing.T) {
			e, key, hub, diag := ownerWorld(t, "claude-09")
			hubKey := core.NewHubKey(fakeServer, hub)
			openRingStore(t, e, hub)
			if err := e.Store.PutLink(core.Link{Hub: hubKey, Personal: core.SessionKey{Server: fakeServer, SessionID: "session:p"}, Epic: key}); err != nil {
				t.Fatal(err)
			}
			h := store.HandBack{By: "codex-01", At: e.Now().UTC(), Body: "PR #9", Seq: 1, Digest: store.HandBackDigest("PR #9")}
			if err := e.Store.PutHandBack(key.SessionID, h); err != nil {
				t.Fatal(err)
			}
			if listed {
				lc, _, _ := e.Store.EpicLifecycle(key.SessionID)
				lc.NoteHandBack(h)
				if err := e.Store.PutEpicLifecycle(lc); err != nil {
					t.Fatal(err)
				}
			}
			tracker := newAttentionRingTracker()
			for range 2 {
				if err := e.sweepHub(context.Background(), hubKey, tracker); err != nil {
					t.Fatal(err)
				}
			}
			sweep(t, e, hubKey, 1)
			x, err := e.Store.HubInbox(hub)
			if err != nil || len(x) != 1 || x[0].Kind != store.InboxHandBack || x[0].Body != "PR #9" || x[0].HandBackSeq != 1 {
				t.Fatalf("the inbox %+v %v; want the hand-back's row\n%s", x, err, diag)
			}
			wantRings(t, e, diag, 1, 0)
			if lc, _, _ := e.Store.EpicLifecycle(key.SessionID); len(lc.HandBacks) != 1 || lc.State != store.EpicHandBack {
				t.Fatalf("the lifecycle %+v", lc)
			}
		})
	}
}

// One lookup says who owns an Epic, read by the ring, by `epic list`, and by
// a personal agent's start notice: the lifecycle's owner, whatever a link
// says; a link's while the lifecycle names none; or none.
func TestOneRecordSaysWhoOwnsAnEpic(t *testing.T) {
	for _, c := range []struct {
		name                   string
		lifecycle, link, owner core.Handle
	}{
		{"the lifecycle", "claude-05", "", "claude-05"},
		{"the lifecycle over a link", "claude-05", "claude-09", "claude-05"},
		{"an old link", "", "claude-09", "claude-09"},
		{"none", "", "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			e, key, hub, _ := ownerWorld(t, c.lifecycle)
			ctx := context.Background()
			hubKey := core.NewHubKey(fakeServer, hub)
			e.Ancestors = func() ([]proc, error) { return []proc{{PID: fakePID + 9001}}, nil }
			if err := e.Store.PutLink(core.Link{Hub: hubKey, Personal: core.SessionKey{Server: fakeServer, SessionID: "session:p"}, PreferredPersonal: c.link, Epic: key}); err != nil {
				t.Fatal(err)
			}
			if _, _, err := e.RecordHandBackWith(ctx, Location{Block: "block:o"}, HandBackRequest{Body: "PR #9"}); err != nil {
				t.Fatal(err)
			}
			list := func(personal string) CockpitView {
				t.Helper()
				b, err := e.ReadCockpitView(ctx, userEnv, CockpitViewRequest{Hub: hub, Personal: personal})
				var v CockpitView
				if err != nil || json.Unmarshal(b, &v) != nil {
					t.Fatalf("epic list: %s %v", b, err)
				}
				return v
			}
			if v := list(""); len(v.Epics) != 1 || v.Epics[0].PreferredPersonal != c.owner {
				t.Errorf("epic list %+v, want the owner %q", v.Epics, c.owner)
			}
			for _, h := range []core.Handle{"claude-05", "claude-09"} {
				if got := hubRings(t, e, h); got != map[bool]int{true: 1}[h == c.owner] {
					t.Errorf("%s rang %d times, owner %q", h, got, c.owner)
				}
				told := e.obligationNotice(ctx, recordNamed(t, e, h)) != ""
				if want := c.owner == "" || h == c.owner; told != want {
					t.Errorf("%s's start notice tells of the hand-back: %v, want %v", h, told, want)
				}
				if c.owner != "" {
					if n := len(list(string(h)).Epics); n != map[bool]int{true: 1}[h == c.owner] {
						t.Errorf("epic list --personal %s lists %d Epics, owner %q", h, n, c.owner)
					}
				}
			}
		})
	}
}

// The ring store v1.7.0 left is read as it is: what it settled, suppressed,
// or rang to an agent that reads it stays quiet, and only an entry nobody
// heard is shown, once.
func TestARingStoreOfV170IsReadAsItIs(t *testing.T) {
	e, key, hub, _ := ownerWorld(t, "claude-09")
	shown := onDesktop(&e)
	hubKey := core.NewHubKey(fakeServer, hub)
	history := ringRow(t, e, key, hub, "before the store")
	if _, err := e.Store.EnsureHubRingMeta(hubKey, history.Seq, e.Now()); err != nil {
		t.Fatal(err)
	}
	// Rung to claude-05, the last one spoken to, which still runs.
	other := ringRow(t, e, key, hub, "rung by recency")
	crashAfterPost(t, e, other, "claude-05")
	if id, ok, err := e.ringCopy("claude-05", ringRecord(t, e, other).Sends[0].Token); err != nil || !ok {
		t.Fatalf("the old ring: %v %v", ok, err)
	} else {
		r := ringRecord(t, e, other)
		r.Sends[0].MessageID = id
		if err := e.Store.PutHubRing(r); err != nil {
			t.Fatal(err)
		}
	}
	closedRow := ringRow(t, e, key, hub, "closed")
	if err := e.Store.PutHubRing(store.HubRing{Hub: hubKey, Seq: closedRow.Seq, DedupeKey: closedRow.DedupeKey, Suppressed: store.RingEpicClosed}); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.SettleHubRings(hubKey, closedRow.Seq); err != nil {
		t.Fatal(err)
	}
	release(t, e, "claude-09")
	unheard := ringRow(t, e, key, hub, "nobody live")
	sweep(t, e, hubKey, 3)
	if n := hubRings(t, e, "claude-09") + hubRings(t, e, "claude-05"); n != 1 {
		t.Errorf("%d rings after the upgrade, want the old one alone", n)
	}
	// The entry nobody heard waits in the inbox, and is shown nothing on the
	// desktop: what waits for the human is the human queue's.
	if len(*shown) != 0 {
		t.Errorf("shown %q, want nothing", *shown)
	}
	if waits, err := e.Store.HubWaits(hubKey); err != nil || !slices.Equal(waits, []int64{unheard.Seq}) {
		t.Errorf("waiting %v %v, want entry %d alone", waits, err, unheard.Seq)
	}
}

func ringRecord(t *testing.T, e Env, x store.HubInboxEntry) store.HubRing {
	t.Helper()
	r, ok, err := e.Store.HubRing(x.HubKey, x.Seq, x.DedupeKey)
	if err != nil || !ok {
		t.Fatalf("the ring of %d: %v %v", x.Seq, ok, err)
	}
	return r
}

// A ring its owner was moved away from is unheard: the gateway fences the
// copy sent to its earlier placement, so the owner is rung again where it is.
func TestAnOwnerThatMovedIsRungWhereItIsNow(t *testing.T) {
	e, key, hub, diag := ownerWorld(t, "claude-09")
	shown := onDesktop(&e)
	x := ringRow(t, e, key, hub, "moved")
	e.ringHub(context.Background(), x)
	s := seedOf(recordOf(t, e, "claude-09"))
	s.SessionID, s.BlockID, s.Generation = "session:p6", "block:p6", s.Generation+1
	s.AdoptedAt = e.Now().Add(time.Minute)
	put(t, e, s)
	putHub(t, e, "session:p6", x.HubKey)
	sweep(t, e, x.HubKey, 2)
	if r := ringRecord(t, e, x); len(r.Sends) != 2 || r.Sends[1].Target.SessionID != "session:p6" || len(*shown) != 0 {
		t.Fatalf("sends %+v, shown %q\n%s", r.Sends, *shown, diag)
	}
}

// An owner that comes back beside an attempt of its own whose outcome is
// unknown is not taken to hold the ring: with a later send to another agent
// that came to nothing, the entry is shown, not lost (formal/hub-bell found
// this).
func TestAnEarlierUnresolvedSendToTheOwnerIsShown(t *testing.T) {
	e, key, hub, _ := ownerWorld(t, "claude-09")
	shown := onDesktop(&e)
	panes := noticePanes(&e)
	openRingStore(t, e, hub)
	x := ringRow(t, e, key, hub, "twice")
	earlier := ringPin(recordNamed(t, e, "claude-09"))
	earlier.Epoch--
	if err := e.Store.PutHubRing(store.HubRing{Hub: x.HubKey, Seq: x.Seq, DedupeKey: x.DedupeKey, Sends: []store.RingSend{
		{Target: earlier, Token: "never-posted", At: e.Now()},
		{Target: ringPin(recordNamed(t, e, "claude-05")), Token: "came-to-nothing", Clean: true, At: e.Now()},
	}}); err != nil {
		t.Fatal(err)
	}
	if o, err := e.ringEntry(context.Background(), x, false); err == nil || o.Status != ringUnresolved || !o.Shown || len(*shown) != 1 {
		t.Fatalf("ring: %+v %v, shown %q; want unresolved and shown", o, err, *shown)
	}
	wantPanes(t, panes, recordNamed(t, e, "claude-09").BlockID)
	if n := hubRings(t, e, "claude-09") + hubRings(t, e, "claude-05"); n != 0 {
		t.Fatalf("rang %d times", n)
	}
}
