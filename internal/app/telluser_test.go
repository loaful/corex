package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// unheardWorld is humanQueueWorld with the Epic's owner gone, a clock the test
// moves, and a question of the lead kept: no agent can hear it.
func unheardWorld(t *testing.T) (e *Env, now *time.Time, shown *[]string, ask func() store.HubInboxEntry, session, hub string) {
	t.Helper()
	w, session, hub := humanQueueWorld(t)
	e = &w
	at := e.Now().UTC()
	now = &at
	e.Now = func() time.Time { return *now }
	leave(t, *e, "claude-09")
	openRingStore(t, *e, hub)
	shown = onDesktop(e)
	ask = func() store.HubInboxEntry {
		t.Helper()
		x := keepAttentionRow(t, *e, hub, session, attentionQuestion, "Which branch?", *now, "question-1")
		if _, err := e.ringFresh(context.Background(), x); err != nil {
			t.Fatal(err)
		}
		return x
	}
	return e, now, shown, ask, session, hub
}

// What no agent can hear is the user's to hear of, from one place: the
// endpoint the human queue chose tells them, and the desktop stays silent; an
// endpoint that does not begin, begins and never says what came of it, or
// cannot say, leaves it to the desktop, which shows the entry once.
func TestTheDesktopTellsWhatNoEndpointTold(t *testing.T) {
	report := func(t *testing.T, e *Env, session, hub string, x store.HubInboxEntry, states ...string) {
		t.Helper()
		for _, s := range states {
			it := rowIntervention(t, *e, session, store.InterventionLeadQuestion, x)
			if it.Delivery == nil {
				t.Fatal("no delivery slot was chosen")
			}
			r := DeliveryRequest{Hub: hub, Occurrence: it.ID, State: s}
			if s == store.SlotBegun {
				r.Selection = it.Delivery.Selection
			}
			if s == store.SlotAccepted {
				r.Ref = "msg-1"
			}
			if _, err := e.ReportDelivery(context.Background(), noEnv, r); err != nil {
				t.Fatalf("report %s: %v", s, err)
			}
		}
	}
	for _, c := range []struct {
		name   string
		states []string
		// before and after are how many notices the desktop has shown just
		// before the endpoint's grace is over, and well after it.
		before, after int
	}{
		{"it told the user", []string{store.SlotBegun, store.SlotAccepted}, 0, 0},
		{"it never begins", nil, 0, 1},
		{"it begins and never says what came of it", []string{store.SlotBegun}, 0, 1},
		{"it cannot say whether it told the user", []string{store.SlotBegun, store.SlotUncertain}, 1, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			e, now, shown, ask, session, hub := unheardWorld(t)
			x := ask()
			if len(*shown) != 0 {
				t.Fatalf("shown %q while its endpoint may still tell", *shown)
			}
			report(t, e, session, hub, x, c.states...)
			*now = now.Add(endpointGrace - time.Second)
			sweep(t, *e, x.HubKey, 2)
			if len(*shown) != c.before {
				t.Errorf("before the grace is over: shown %q, want %d", *shown, c.before)
			}
			*now = now.Add(2 * time.Second)
			sweep(t, *e, x.HubKey, 2)
			*now = now.Add(time.Hour)
			sweep(t, *e, x.HubKey, 2)
			if len(*shown) != c.after {
				t.Errorf("after the grace: shown %q, want %d", *shown, c.after)
			}
			if waits, err := e.Store.HubWaits(x.HubKey); err != nil || !slices.Equal(waits, []int64{x.Seq}) {
				t.Errorf("waiting for an owner: %v %v, want entry %d", waits, err, x.Seq)
			}
		})
	}
}

// looks runs the supervisor's looks at the Hub, one every watchEvery, for d.
func looks(e Env, hub string, now *time.Time, tracker *attentionRingTracker, d time.Duration) {
	for end := now.Add(d); now.Before(end); {
		*now = now.Add(watchEvery)
		e.reconcileHubLocal(context.Background(), hub, tracker)
	}
}

// The supervisor decides again at every look while an entry is left to its
// endpoint: the desktop takes over within a look of the grace's end, of a report
// that ends it sooner, and of the occurrence being resolved, which no endpoint
// may report any more.
func TestTheSupervisorDecidesAgainWhileAnEndpointMayTell(t *testing.T) {
	for _, c := range []struct {
		name string
		does func(t *testing.T, e Env, hub, session string, it store.Intervention)
		by   time.Duration
	}{
		{"nothing", nil, endpointGrace},
		{"uncertain", func(t *testing.T, e Env, hub, session string, it store.Intervention) {
			for _, r := range []DeliveryRequest{{State: store.SlotBegun, Selection: it.Delivery.Selection}, {State: store.SlotUncertain}} {
				r.Hub, r.Occurrence = hub, it.ID
				if _, err := e.ReportDelivery(context.Background(), noEnv, r); err != nil {
					t.Fatal(err)
				}
			}
		}, watchEvery},
		{"resolved", func(t *testing.T, e Env, hub, session string, it store.Intervention) {
			if _, err := e.resolveInterventions(context.Background(), session, e.Now(), func(store.Intervention) string { return resolveWithdrawn }); err != nil {
				t.Fatal(err)
			}
		}, watchEvery},
		{"the Epic closed", func(t *testing.T, e Env, hub, session string, it store.Intervention) {
			closeLifecycle(t, e, core.SessionKey{Server: fakeServer, SessionID: session})
		}, watchEvery},
	} {
		t.Run(c.name, func(t *testing.T) {
			e, now, shown, ask, session, hub := unheardWorld(t)
			tracker := newAttentionRingTracker()
			x := ask()
			looks(*e, hub, now, tracker, 2*watchEvery)
			if len(*shown) != 0 {
				t.Fatalf("shown %q while its endpoint may still tell", *shown)
			}
			left := c.by
			if c.does == nil {
				left -= 2 * watchEvery
			} else {
				c.does(t, *e, hub, session, rowIntervention(t, *e, session, store.InterventionLeadQuestion, x))
			}
			looks(*e, hub, now, tracker, left)
			if len(*shown) != 1 {
				t.Fatalf("%s later: shown %q, want the one notice", left, *shown)
			}
		})
	}
}

// Rex failing while an entry is left to its endpoint puts off the ring of the
// owner, not the user's notice: the desktop still has its turn on time.
func TestARexOutageDoesNotPutOffTheDesktopsTurn(t *testing.T) {
	e, session, hub := humanQueueWorld(t)
	at := e.Now().UTC()
	now := &at
	e.Now = func() time.Time { return *now }
	openRingStore(t, e, hub)
	shown := onDesktop(&e)
	term := e.Rex.(*fakeTerm)
	term.inspectErr = errors.New("rex timed out")
	tracker := newAttentionRingTracker()
	x := keepAttentionRow(t, e, hub, session, attentionQuestion, "Which branch?", *now, "question-1")
	e.reconcileHubLocal(context.Background(), hub, tracker)
	// The endpoint begins late enough that the backoff of a failed ring (10 s,
	// 20 s, 40 s) would skip the looks at the grace's end.
	looks(e, hub, now, tracker, 2*watchEvery)
	*now = now.Add(2 * time.Second)
	it := rowIntervention(t, e, session, store.InterventionLeadQuestion, x)
	if _, err := e.ReportDelivery(context.Background(), noEnv, DeliveryRequest{Hub: hub, Occurrence: it.ID, State: store.SlotBegun, Selection: it.Delivery.Selection}); err != nil {
		t.Fatal(err)
	}
	looks(e, hub, now, tracker, endpointGrace-watchEvery)
	if len(*shown) != 0 {
		t.Fatalf("shown %q while its endpoint may still tell", *shown)
	}
	looks(e, hub, now, tracker, 2*watchEvery)
	if len(*shown) != 1 || !strings.Contains((*shown)[0], "Its owner may not have been told.") {
		t.Fatalf("once the grace is over: shown %q, want the one notice", *shown)
	}
}

// A hand-back left to an endpoint needs a look to come back for it: handing back
// starts the Hub's supervisor when none runs, as the lead may end with no hook
// that would.
func TestAHandBackLeftToAnEndpointStartsTheSupervisor(t *testing.T) {
	e, _, shown, _, _, hub := unheardWorld(t)
	started := filepath.Join(t.TempDir(), "started")
	e.SelfBin = filepath.Join(t.TempDir(), "self.sh")
	if err := os.WriteFile(e.SelfBin, []byte("#!/bin/sh\necho \"$*\" >>'"+started+"'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	handBackNow(t, *e, "## Review queue\nPR #9\n")
	if len(*shown) != 0 {
		t.Fatalf("shown %q while its endpoint may still tell", *shown)
	}
	want := "__internal supervise " + hub
	for end := time.Now().Add(3 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		b, _ := os.ReadFile(started)
		if strings.Contains(string(b), want) {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("started %q, want %q", b, want)
		}
	}
}

// A slot that moves from endpoint to endpoint, none of which begins, starts no
// new wait: the desktop has the entry once the one grace is over.
func TestASlotThatKeepsMovingDoesNotHoldTheNoticeBack(t *testing.T) {
	e, now, shown, ask, session, hub := unheardWorld(t)
	ctx := context.Background()
	if _, err := e.RegisterEndpoint(ctx, EndpointRequest{ID: "other", Hub: hub, HumanSurface: true, Notify: NotifyAll}); err != nil {
		t.Fatal(err)
	}
	tracker := newAttentionRingTracker()
	x := ask()
	chosen := map[string]bool{}
	ids := []string{"notes", "other"}
	for i := range 4 {
		chosen[rowIntervention(t, *e, session, store.InterventionLeadQuestion, x).Delivery.Endpoint] = true
		if _, err := e.OpenEndpoint(ctx, EndpointRequest{ID: ids[(i+1)%2], Hub: hub, PID: channelPID + i + 1}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.CloseEndpoint(ctx, EndpointRequest{ID: ids[i%2], Hub: hub}); err != nil {
			t.Fatal(err)
		}
		if err := e.escalateDueInterventions(ctx, x.HubKey, e.Now()); err != nil {
			t.Fatal(err)
		}
		looks(*e, hub, now, tracker, 2*watchEvery)
	}
	if len(chosen) != 2 || len(*shown) != 1 {
		t.Fatalf("the slot was at %v, shown %q; want it moved and the one notice", chosen, *shown)
	}
}

// An endpoint that is registered and cannot be told holds nothing back: the
// desktop shows the entry at once, as with no endpoint at all.
func TestAnEndpointThatIsDownHoldsNothingBack(t *testing.T) {
	held := "screen_locked"
	for name, down := range map[string]func(t *testing.T, e *Env, hub string){
		"none registered": func(t *testing.T, e *Env, hub string) {
			if _, err := e.CloseEndpoint(context.Background(), EndpointRequest{ID: "notes", Hub: hub}); err != nil {
				t.Fatal(err)
			}
		},
		"its process ended": func(t *testing.T, e *Env, hub string) {
			startTimeOf = func(int) (int64, error) { return 0, errors.New("no such process") }
		},
		"it reports itself unreachable": func(t *testing.T, e *Env, hub string) {
			reportSelf(t, *e, EndpointReport{ID: "notes", Hub: hub, Reachable: "false"})
		},
		"it is held": func(t *testing.T, e *Env, hub string) {
			reportSelf(t, *e, EndpointReport{ID: "notes", Hub: hub, HoldReason: &held})
		},
	} {
		t.Run(name, func(t *testing.T) {
			e, _, shown, ask, _, hub := unheardWorld(t)
			down(t, e, hub)
			x := ask()
			if len(*shown) != 1 {
				t.Fatalf("shown %q, want it at once", *shown)
			}
			sweep(t, *e, x.HubKey, 3)
			if len(*shown) != 1 {
				t.Errorf("shown again: %q", *shown)
			}
		})
	}
}

// reportSelf is the endpoint's process reporting its own state.
func reportSelf(t *testing.T, e Env, r EndpointReport) {
	t.Helper()
	op, err := e.ResolveOperator(noEnv)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.ReportEndpoint(context.Background(), op, r); err != nil {
		t.Fatal(err)
	}
}

// A message to a project raises no occurrence, so no endpoint is chosen for
// it: with nobody there the desktop shows it at once, an endpoint that runs
// beside it or not.
func TestAMessageToAProjectHasNoEndpointToWaitFor(t *testing.T) {
	e, _, shown, _, _, hub := unheardWorld(t)
	if err := os.MkdirAll(projectFolder(hub, "desk"), 0o755); err != nil {
		t.Fatal(err)
	}
	res, err := e.SendToProject(context.Background(), Operator{Loc: Location{Server: fakeServer}}, ProjectSendRequest{Hub: hub, Project: "desk", Body: "look at the export"})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Shown || len(*shown) != 1 || !strings.Contains((*shown)[0], "Nobody holds the project desk") {
		t.Fatalf("sent %+v, shown %q", res, *shown)
	}
}

// An entry nobody heard when its Epic closes is settled at once: shown, unless
// an endpoint told the user of it before.
func TestAClosedEpicsEntryIsNotShownAfterAnEndpointToldIt(t *testing.T) {
	for _, told := range []bool{false, true} {
		e, _, shown, ask, session, hub := unheardWorld(t)
		x := ask()
		if told {
			it := rowIntervention(t, *e, session, store.InterventionLeadQuestion, x)
			for _, r := range []DeliveryRequest{{State: store.SlotBegun, Selection: it.Delivery.Selection}, {State: store.SlotAccepted, Ref: "msg-1"}} {
				r.Hub, r.Occurrence = hub, it.ID
				if _, err := e.ReportDelivery(context.Background(), noEnv, r); err != nil {
					t.Fatal(err)
				}
			}
		}
		closeLifecycle(t, *e, core.SessionKey{Server: fakeServer, SessionID: session})
		sweep(t, *e, x.HubKey, 2)
		want := map[bool]int{false: 1, true: 0}[told]
		if len(*shown) != want || ringRecord(t, *e, x).Suppressed != store.RingEpicClosed {
			t.Errorf("told %v: shown %q, ring %+v; want %d notices and the entry settled", told, *shown, ringRecord(t, *e, x), want)
		}
		if waits, err := e.Store.HubWaits(x.HubKey); err != nil || len(waits) != 0 {
			t.Errorf("told %v: waiting %v %v, want nothing", told, waits, err)
		}
	}
}

// A channel seat that owns an Epic and cannot hear is no one that heard: its
// journal keeps the event for it, and the user is told. Once it can hear again
// the entry is heard, with no second event and no second notice.
func TestAChannelOwnerThatCannotHearLeavesItToTheUser(t *testing.T) {
	e, key, hub, _ := channelSeatWorld(t)
	ctx := context.Background()
	shown := onDesktop(&e)
	openRingStore(t, e, hub)
	if _, err := e.TakeEpic(ctx, noEnv, TakeRequest{Hub: hub, Session: key.SessionID, Force: true, Asked: "let notes own it"}); err != nil {
		t.Fatal(err)
	}
	real := startTimeOf
	startTimeOf = func(pid int) (int64, error) {
		if pid == channelPID {
			return 0, errors.New("no such process")
		}
		return real(pid)
	}
	x := ringRow(t, e, key, hub, "down")
	if _, err := e.ringFresh(ctx, x); err != nil {
		t.Fatal(err)
	}
	sweep(t, e, x.HubKey, 2)
	if len(*shown) != 1 || !strings.Contains((*shown)[0], "channel:notes cannot be reached") {
		t.Fatalf("its process gone: shown %q", *shown)
	}
	if r := ringRecord(t, e, x); r.Seat != core.ChannelSeat("notes") || !r.SeatedAt.IsZero() {
		t.Fatalf("its process gone: %+v, want the event kept and nobody heard", r)
	}
	startTimeOf = real
	sweep(t, e, x.HubKey, 2)
	if r := ringRecord(t, e, x); r.SeatedAt.IsZero() || len(*shown) != 1 {
		t.Fatalf("back again: %+v, shown %q", r, *shown)
	}
	all, _, _, err := e.Store.JournalSince(hub, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	events := 0
	for _, c := range all {
		if c.Event == eventSeatMessage && c.HubSeq == x.Seq {
			events++
		}
	}
	if events != 1 {
		t.Errorf("the journal told it %d times, want once", events)
	}
}

// A channel owner that came back and was told between the look that found it
// gone and the word to the user heard the entry: the user is told nothing.
func TestAChannelOwnerToldMeanwhileLeavesTheDesktopSilent(t *testing.T) {
	e, key, hub, _ := channelSeatWorld(t)
	ctx := context.Background()
	shown := onDesktop(&e)
	openRingStore(t, e, hub)
	if _, err := e.TakeEpic(ctx, noEnv, TakeRequest{Hub: hub, Session: key.SessionID, Force: true, Asked: "let notes own it"}); err != nil {
		t.Fatal(err)
	}
	x := ringRow(t, e, key, hub, "back")
	if o, err := e.ringOnce(ctx, x, true); err != nil || o.Status != ringDelivered {
		t.Fatalf("the ring that reached it: %+v %v", o, err)
	}
	o, err := e.tellUser(ctx, x, ringOutcome{Status: ringWaiting, Route: routeNoLiveOwner, Unheard: true})
	if err != nil || o.Status != ringDelivered || o.ToSeat != core.ChannelSeat("notes") || len(*shown) != 0 {
		t.Fatalf("the look that found it gone: %+v %v, shown %q", o, err, *shown)
	}
}

// Rex not answering is no proof that the owner is gone, and none that it was
// told: the user is told that it may not know, once, and the owner is rung
// when Rex answers.
func TestAnOwnerRexCannotBeAskedAboutIsShownAndRungLater(t *testing.T) {
	e, key, hub, _ := ownerWorld(t, "claude-09")
	shown := onDesktop(&e)
	openRingStore(t, e, hub)
	term := e.Rex.(*fakeTerm)
	term.inspectErr = errors.New("rex timed out")
	x := ringRow(t, e, key, hub, "rex-down")
	for range 2 {
		if _, err := e.ringEntry(context.Background(), x, false); err == nil {
			t.Fatal("the ring reported no failure though Rex could not be read")
		}
	}
	if len(*shown) != 1 || !strings.Contains((*shown)[0], "Its owner may not have been told.") {
		t.Fatalf("shown %q", *shown)
	}
	term.inspectErr = nil
	sweep(t, e, x.HubKey, 1)
	if hubRings(t, e, "claude-09") != 1 || len(*shown) != 1 {
		t.Errorf("rung %d times, shown %q", hubRings(t, e, "claude-09"), *shown)
	}
}
