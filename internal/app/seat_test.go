package app

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// channelSeatWorld is takeWorld (an Epic owned by claude-09, linked to the
// Hub, each personal agent a process of its own) with a registered endpoint
// notes of the Hub, bound to a process of its own (channelPID), and Ancestors
// naming that process: the Operator is channel:notes, of the Hub.
func channelSeatWorld(t *testing.T) (e Env, key core.SessionKey, hub string, diag *bytes.Buffer) {
	t.Helper()
	e, key, hub, _ = takeWorld(t)
	diag = &bytes.Buffer{}
	old := Diagnostics
	Diagnostics = diag
	t.Cleanup(func() { Diagnostics = old })
	ctx := context.Background()
	real := startTimeOf
	startTimeOf = func(pid int) (int64, error) { return int64(pid) * 10, nil }
	t.Cleanup(func() { startTimeOf = real })
	if _, err := e.RegisterEndpoint(ctx, EndpointRequest{ID: "notes", Hub: hub}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.OpenEndpoint(ctx, EndpointRequest{ID: "notes", Hub: hub, PID: channelPID}); err != nil {
		t.Fatal(err)
	}
	e.Ancestors = func() ([]proc, error) { return []proc{{PID: channelPID, Name: "notes"}}, nil }
	return e, key, hub, diag
}

// channelPID is the process the channel seat's binding names: no agent record
// of the test world runs under it.
const channelPID = 0x3ffffff1

// noEnv is a getenv naming nothing: the Operator is the process tree's.
func noEnv(string) string { return "" }

// A channel seat -- a registered endpoint of a Hub, which has no Rex pane and
// no AMQ mailbox -- takes an Epic over: the Epic's owner is its seat, and
// what the Epic reports is told it through the Hub's journal, read with
// `corex hub watch`, not by a doorbell to a pane.
func TestAChannelSeatTakesAnEpicOver(t *testing.T) {
	e, key, hub, diag := channelSeatWorld(t)
	ctx := context.Background()
	shown := onDesktop(&e)
	op, err := e.ResolveOperator(noEnv)
	if err != nil {
		t.Fatalf("the endpoint's process: %v", err)
	}
	if !op.Channel() || op.Seat() != core.ChannelSeat("notes") || op.HubDir != hub {
		t.Fatalf("the Operator: %+v, want channel:notes of %s", op, hub)
	}
	// claude-09 owns it and is live: the channel seat takes it on the user's
	// word.
	if _, err := e.TakeEpic(ctx, noEnv, TakeRequest{Hub: hub, Session: key.SessionID}); func() bool {
		code, reason := faultOf(err)
		return code != fault.Conflict || reason != reasonOwnerLive
	}() {
		t.Fatalf("take without --force from a live owner: %v, want %s", err, reasonOwnerLive)
	}
	res, err := e.TakeEpic(ctx, noEnv, TakeRequest{Hub: hub, Session: key.SessionID, Force: true, Asked: "let notes own it"})
	if err != nil {
		t.Fatalf("take: %v", err)
	}
	if res.OwnerSeat != core.ChannelSeat("notes") || res.Owner != "" || res.TakenSeat != core.PaneSeat("claude-09") || res.TakenFrom != "claude-09" {
		t.Errorf("take: %+v, want channel:notes from pane:claude-09", res)
	}
	lc, ok, err := e.Store.EpicLifecycle(key.SessionID)
	if err != nil || !ok {
		t.Fatalf("the lifecycle: %v %v", ok, err)
	}
	if lc.Seat != core.ChannelSeat("notes") || lc.PersonalHandle != "" {
		t.Errorf("the lifecycle's owner: seat %q handle %q, want channel:notes and no handle", lc.Seat, lc.PersonalHandle)
	}
	// The owner is the channel seat, and it is live while its binding's
	// process runs.
	if owner, err := e.ownerOf(lc.Hub, key.SessionID); err != nil || owner.seat() != core.ChannelSeat("notes") {
		t.Errorf("the owner: %+v %v, want channel:notes", owner, err)
	}
	if a, live, err := e.liveOwner(ctx, lc.Hub, key.SessionID); err != nil || !live || a.Handle != "" {
		t.Errorf("the live owner: %+v live %v %v, want the live channel seat", a, live, err)
	}
	// A report of the Epic is kept in the inbox and told the channel seat in
	// the Hub's journal: no doorbell rings a pane, and nothing is shown on
	// the desktop.
	if _, _, err := e.RecordHandBackWith(ctx, Location{Block: "block:o"}, HandBackRequest{Body: "## Review queue\nPR #9\n"}); err != nil {
		t.Fatal(err)
	}
	wantRings(t, e, diag, 0, 0)
	if len(*shown) != 0 {
		t.Errorf("shown on the desktop: %q", *shown)
	}
	w, err := e.WatchHub(ctx, noEnv, HubWatchRequest{Hub: hub, Since: 0})
	if err != nil {
		t.Fatal(err)
	}
	var told *store.JournalEntry
	for i, c := range w.Changes {
		if c.Event == eventSeatMessage && c.ToSeat == core.ChannelSeat("notes") {
			told = &w.Changes[i]
		}
	}
	if told == nil {
		t.Fatalf("the journal: %+v, want the hand-back told to channel:notes", w.Changes)
	}
	x, err := e.Store.HubInbox(hub)
	if err != nil || len(x) != 1 {
		t.Fatalf("the inbox: %+v %v", x, err)
	}
	if told.Session != key.SessionID || told.HubSeq != x[0].Seq || told.Kind != store.JournalSeat {
		t.Errorf("the seat event: %+v, want the Epic's hand-back hub:%d", told, x[0].Seq)
	}
	// A retry tells it once: the ring is settled.
	if err := e.HubSweep(ctx, lc.Hub); err != nil {
		t.Fatal(err)
	}
	w, err = e.WatchHub(ctx, noEnv, HubWatchRequest{Hub: hub, Since: told.Seq})
	if err != nil {
		t.Fatal(err)
	}
	if len(w.Changes) != 0 {
		t.Errorf("a sweep told it again: %+v", w.Changes)
	}
	// A pane's personal agent takes it back on the user's word: the channel
	// seat, which cannot be mailed, is told in the journal that it is no
	// longer the owner.
	back, err := takeAs(t, e, "claude-09", TakeRequest{Hub: hub, Session: key.SessionID, Force: true, Asked: "claude-09 takes it back"})
	if err != nil {
		t.Fatalf("take back: %v", err)
	}
	if back.OwnerSeat != core.PaneSeat("claude-09") || back.TakenSeat != core.ChannelSeat("notes") {
		t.Errorf("take back: %+v, want pane:claude-09 from channel:notes", back)
	}
	w, err = e.WatchHub(ctx, noEnv, HubWatchRequest{Hub: hub, Since: told.Seq})
	if err != nil {
		t.Fatal(err)
	}
	var moved *store.JournalEntry
	for i, c := range w.Changes {
		if c.Event == eventSeatTaken && c.ToSeat == core.ChannelSeat("notes") {
			moved = &w.Changes[i]
		}
	}
	if moved == nil || moved.FromSeat != core.PaneSeat("claude-09") {
		t.Fatalf("the journal: %+v, want channel:notes told it moved to pane:claude-09", w.Changes)
	}
	// The pane agent hears the reports of the Epic now: the ring it already
	// heard is not rung again, and the next report rings it.
	before := hubRings(t, e, "claude-09")
	if _, _, err := e.RecordHandBackWith(ctx, Location{Block: "block:o"}, HandBackRequest{Body: "## Review queue\nPR #10\n"}); err != nil {
		t.Fatal(err)
	}
	if after := hubRings(t, e, "claude-09"); after <= before {
		t.Errorf("claude-09 owns the Epic now and its report rang it %d times, was %d", after, before)
	}
}

// A channel seat is no owner once its binding's process is gone: the Epic is
// taken over without --force, and an Epic it owned waits as one nobody owns.
func TestAChannelSeatIsNoOwnerWhenItsProcessIsGone(t *testing.T) {
	e, key, hub, _ := channelSeatWorld(t)
	ctx := context.Background()
	op, err := e.ResolveOperator(noEnv)
	if err != nil {
		t.Fatal(err)
	}
	if !op.Channel() {
		t.Fatalf("the Operator: %+v", op)
	}
	if _, err := e.TakeEpic(ctx, noEnv, TakeRequest{Hub: hub, Session: key.SessionID, Force: true, Asked: "let notes own it"}); err != nil {
		t.Fatalf("take from claude-09: %v", err)
	}
	lc, _, err := e.Store.EpicLifecycle(key.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if lc.Seat != core.ChannelSeat("notes") {
		t.Fatalf("the owner: %q, want channel:notes", lc.Seat)
	}
	// The bound process is gone (another incarnation holds its pid now).
	ep, _, err := e.Store.EndpointOf(hub, "notes")
	if err != nil {
		t.Fatal(err)
	}
	ep.Bindings[len(ep.Bindings)-1].Process.StartTime++
	if err := e.Store.PutEndpoint(hub, ep); err != nil {
		t.Fatal(err)
	}
	if _, live, err := e.liveOwner(ctx, lc.Hub, key.SessionID); err != nil || live {
		t.Errorf("the gone channel seat: live %v %v, want gone", live, err)
	}
	// A pane agent takes it without --force: there is nobody to displace.
	before := hubRings(t, e, "claude-09")
	res, err := takeAs(t, e, "claude-09", TakeRequest{Hub: hub, Session: key.SessionID})
	if err != nil {
		t.Fatalf("take from a gone channel seat: %v", err)
	}
	if res.TakenFrom != "" || res.TakenSeat != "" || res.OwnerSeat != core.PaneSeat("claude-09") {
		t.Errorf("take: %+v, want pane:claude-09 from nobody", res)
	}
	if after := hubRings(t, e, "claude-09"); after != before {
		t.Errorf("a gone owner was told it was displaced: rings %d, was %d", after, before)
	}
}

// A message from a channel seat to a project is answered to the seat:
// asker() names the channel seat, the answer carries it as to_seat, and the
// journal tells it the answer is kept.
func TestAProjectAnswerGoesToTheChannelSeatThatAsked(t *testing.T) {
	e, _, hub, _ := channelSeatWorld(t)
	ctx := context.Background()
	shown := onDesktop(&e)
	if err := os.MkdirAll(projectFolder(hub, "desk"), 0o755); err != nil {
		t.Fatal(err)
	}
	op, err := e.ResolveOperator(noEnv)
	if err != nil {
		t.Fatal(err)
	}
	res, err := e.SendToProject(ctx, op, ProjectSendRequest{Hub: hub, Project: "desk", Body: "what is the state of the export?"})
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	x, err := e.Store.HubInbox(hub)
	if err != nil || len(x) != 1 {
		t.Fatalf("the inbox: %+v %v", x, err)
	}
	if x[0].FromSeat != core.ChannelSeat("notes") || res.Seq != x[0].Seq {
		t.Errorf("the message: from_seat %q seq %d, want channel:notes at %d", x[0].FromSeat, res.Seq, x[0].Seq)
	}
	// Nobody holds the project, so the message itself is the user's to hear of.
	if len(*shown) != 1 || !strings.Contains((*shown)[0], "Nobody holds the project desk") {
		t.Errorf("the message: shown on the desktop %q", *shown)
	}
	// The user answers it: the answer is for the seat that asked.
	user := Operator{Loc: Location{Server: fakeServer}}
	if _, err := e.SendToLeadFor(ctx, user, HubSendRequest{Hub: hub, ReplyTo: x[0].Seq, Body: "the export is done"}); err != nil {
		t.Fatalf("answer: %v", err)
	}
	x, err = e.Store.HubInbox(hub)
	if err != nil || len(x) != 2 {
		t.Fatalf("the inbox after the answer: %+v %v", x, err)
	}
	if x[1].ToSeat != core.ChannelSeat("notes") || x[1].To != "" {
		t.Errorf("the answer: to_seat %q to %q, want channel:notes and no handle", x[1].ToSeat, x[1].To)
	}
	if len(*shown) != 1 {
		t.Errorf("the answer: shown on the desktop %q", *shown)
	}
}

// A channel ring interrupted between the journal write and its own receipt is
// told once: the note carries the ring's own identity into the journal, which
// keeps one line per identity, so the retry appends nothing new however long
// it takes.
func TestAChannelRingToldTwiceIsOneEvent(t *testing.T) {
	e, key, hub, _ := channelSeatWorld(t)
	ctx := context.Background()
	if _, err := e.TakeEpic(ctx, noEnv, TakeRequest{Hub: hub, Session: key.SessionID, Force: true, Asked: "let notes own it"}); err != nil {
		t.Fatalf("take: %v", err)
	}
	if _, _, err := e.RecordHandBackWith(ctx, Location{Block: "block:o"}, HandBackRequest{Body: "## Review queue\nPR #9\n"}); err != nil {
		t.Fatal(err)
	}
	x, err := e.Store.HubInbox(hub)
	if err != nil || len(x) != 1 {
		t.Fatalf("the inbox: %+v %v", x, err)
	}
	// The receipt was lost after the journal write: the ring is unsettled
	// again, and the entry is rung once more.
	r := ringRecord(t, e, x[0])
	if r.Seat != core.ChannelSeat("notes") || r.SeatedAt.IsZero() {
		t.Fatalf("the settled receipt: %+v", r)
	}
	r.Seat, r.SeatedAt = "", time.Time{}
	if err := e.Store.PutHubRing(r); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ringOnce(ctx, x[0], false); err != nil {
		t.Fatalf("ring again: %v", err)
	}
	if r = ringRecord(t, e, x[0]); r.Seat != core.ChannelSeat("notes") || r.SeatedAt.IsZero() {
		t.Errorf("after the retry: %+v, want the seat settled", r)
	}
	// However many other notes the journal takes meanwhile, the retry of this
	// one is still the same note: nothing bounds how long the receipt may
	// stay unsettled.
	for i := range 100 {
		if err := e.noteSeatEvent(ctx, x[0].HubKey, key.SessionID, store.Change{Event: eventSeatMessage,
			ToSeat: core.ChannelSeat("notes"), HubSeq: int64(1000 + i), NoteKey: seatMessageKey(core.ChannelSeat("notes"), int64(1000+i), "other")}); err != nil {
			t.Fatal(err)
		}
	}
	r.Seat, r.SeatedAt = "", time.Time{}
	if err := e.Store.PutHubRing(r); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ringOnce(ctx, x[0], false); err != nil {
		t.Fatalf("ring a third time: %v", err)
	}
	w, err := e.WatchHub(ctx, noEnv, HubWatchRequest{Hub: hub})
	if err != nil {
		t.Fatal(err)
	}
	told := 0
	for _, c := range w.Changes {
		if c.Event == eventSeatMessage && c.HubSeq == x[0].Seq && c.ToSeat == core.ChannelSeat("notes") {
			told++
		}
	}
	if told != 1 {
		t.Errorf("the journal told the channel seat %d times, want once", told)
	}
}

// Every transfer of an Epic is a note of its own: two transfers between the
// same two seats are two notes, and the recovery of one transfer's note is the
// same note.
func TestAChannelTransferIsToldEachTime(t *testing.T) {
	e, key, hub, _ := channelSeatWorld(t)
	ctx := context.Background()
	take := func() {
		t.Helper()
		if _, err := e.TakeEpic(ctx, noEnv, TakeRequest{Hub: hub, Session: key.SessionID, Force: true, Asked: "let notes own it"}); err != nil {
			t.Fatalf("take by the channel seat: %v", err)
		}
	}
	back := func() {
		t.Helper()
		if _, err := takeAs(t, e, "claude-09", TakeRequest{Hub: hub, Session: key.SessionID, Force: true, Asked: "claude-09 takes it back"}); err != nil {
			t.Fatalf("take back by the pane: %v", err)
		}
	}
	take()
	back()
	take()
	back()
	w, err := e.WatchHub(ctx, noEnv, HubWatchRequest{Hub: hub})
	if err != nil {
		t.Fatal(err)
	}
	told := 0
	for _, c := range w.Changes {
		if c.Event == eventSeatTaken && c.ToSeat == core.ChannelSeat("notes") {
			told++
		}
	}
	if told != 2 {
		t.Errorf("the channel seat was told of %d transfers, want 2: %+v", told, w.Changes)
	}
}

// Two Epics of one Hub count their ownership transfers apart: a transfer of
// one is never taken for a transfer of the other, though the seats and the
// transfer count are the same.
func TestATransferOfAnotherEpicIsTold(t *testing.T) {
	e, key, hub, _ := channelSeatWorld(t)
	ctx := context.Background()
	hubKey := core.NewHubKey(fakeServer, hub)
	other := core.SessionKey{Server: key.Server, SessionID: "session:other"}
	if err := e.Store.PutEpicLifecycle(store.EpicLifecycle{SessionID: other.SessionID, Server: key.Server, Hub: hubKey, PersonalHandle: "claude-09", State: store.EpicOpened}); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.PutLink(core.Link{Hub: hubKey, Personal: core.SessionKey{Server: fakeServer, SessionID: "session:p"},
		PreferredPersonal: "claude-09", Epic: other, CreatedBy: "claude-09", CreatedAt: e.Now()}); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{key.SessionID, other.SessionID} {
		if _, err := e.TakeEpic(ctx, noEnv, TakeRequest{Hub: hub, Session: s, Force: true, Asked: "let notes own it"}); err != nil {
			t.Fatalf("take %s by the channel seat: %v", s, err)
		}
		if _, err := takeAs(t, e, "claude-09", TakeRequest{Hub: hub, Session: s, Force: true, Asked: "claude-09 takes it back"}); err != nil {
			t.Fatalf("take %s back by the pane: %v", s, err)
		}
	}
	w, err := e.WatchHub(ctx, noEnv, HubWatchRequest{Hub: hub})
	if err != nil {
		t.Fatal(err)
	}
	told := map[string]int{}
	for _, c := range w.Changes {
		if c.Event == eventSeatTaken && c.ToSeat == core.ChannelSeat("notes") {
			told[c.Session]++
		}
	}
	for _, s := range []string{key.SessionID, other.SessionID} {
		if told[s] != 1 {
			t.Errorf("the channel seat was told of %d transfers of %s, want 1: %+v", told[s], s, w.Changes)
		}
	}
}
