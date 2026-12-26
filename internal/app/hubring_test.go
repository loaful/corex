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

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// ringRow keeps a Bell attention row of key's Epic in hub's inbox, with no
// ring.
func ringRow(t *testing.T, e Env, key core.SessionKey, hub, suffix string) store.HubInboxEntry {
	t.Helper()
	x, _, err := e.Store.AppendHubInbox(context.Background(), hub, store.HubInboxEntry{
		Epic: key.SessionID, HubKey: core.NewHubKey(fakeServer, hub), Kind: store.InboxAttention, Subject: attentionLeadError,
		By: "codex-01", Body: "turn error " + suffix, DedupeKey: "attention:lead_turn_error:" + suffix,
	}, e.Now())
	if err != nil {
		t.Fatal(err)
	}
	return x
}

// ringsOf is how many ring mails h holds for entry seq.
func ringsOf(t *testing.T, e Env, h core.Handle, seq string) (n int) {
	t.Helper()
	for _, m := range unreadMail(t, e, h) {
		if strings.Contains(m, `"subject": "notify hub:`+seq+`"`) {
			n++
		}
	}
	return n
}

// release ends h's lease, its identity and mailbox kept: the agent left.
func release(t *testing.T, e Env, h core.Handle) {
	t.Helper()
	l, live, err := e.Store.LeaseOf(h)
	if err != nil || !live {
		t.Fatalf("lease of %s: %v %v", h, live, err)
	}
	if _, err := e.Store.ReleaseLease(h, l.Epoch, store.Departure{Reason: store.DepartSessionEnd, At: e.Now()}); err != nil {
		t.Fatal(err)
	}
}

// The Hub's ring reaches only a personal agent whose session policy is the
// entry's exact HubKey: never one that only works in the Hub's directory,
// nor one of the same directory on another Rex server; hub notify still
// finds a policy-less one by its directory.
func TestHubRingNeedsTheExactHubKey(t *testing.T) {
	e, key, hub := attentionWorld(t)
	ctx := context.Background()
	liveAttentionAgents(t, e)
	// claude-08 of no Hub, working in the Hub's directory; claude-07 of the
	// same directory's Hub on another server.
	if err := unplant(e.Store, "claude-09"); err != nil {
		t.Fatal(err)
	}
	add(t, e, seed{Handle: "claude-08", Kind: core.Claude, Role: core.PersonalRole, Server: fakeServer, BlockID: "block:p8",
		SessionID: "session:p8", Cwd: hub, AgentPID: os.Getpid(), AdoptedAt: e.Now()})
	add(t, e, seed{Handle: "claude-07", Kind: core.Claude, Role: core.PersonalRole, Server: fakeServer, BlockID: "block:p7",
		SessionID: "session:p7", Cwd: hub, AgentPID: os.Getpid(), AdoptedAt: e.Now()})
	if err := e.Store.PutSessionPolicy(store.SessionPolicy{Kind: store.PolicyHub, SessionID: "session:p7", Server: fakeServer,
		HubKey: core.NewHubKey("unix:///other.sock", hub), CreatedAt: e.Now()}); err != nil {
		t.Fatal(err)
	}
	for _, h := range []core.Handle{"claude-07", "claude-08"} {
		if err := e.AMQ.EnsureMailbox(ctx, e.Paths.Root(), string(h)); err != nil {
			t.Fatal(err)
		}
	}
	x := ringRow(t, e, key, hub, "exact")
	o, err := e.ringFresh(ctx, x)
	if err != nil || o.Status != ringWaiting {
		t.Fatalf("ring: %+v %v, want no live personal agent", o, err)
	}
	if ringsOf(t, e, "claude-08", "1")+ringsOf(t, e, "claude-07", "1") != 0 {
		t.Fatal("a personal agent of another Hub was rung")
	}
	n, err := ParseNotify(NotifyRequest{Ref: "inbox:1", EventID: "ev-1", Hub: hub})
	if err != nil {
		t.Fatal(err)
	}
	// hub notify's --hub is a directory: both match it, as before.
	if res, err := e.NotifyPersonal(ctx, n); err != nil || res.Status != NotifyNotified {
		t.Fatalf("hub notify by directory: %+v %v", res, err)
	}
}

// An outside producer's event id of the Hub's own form neither settles nor
// conflicts with the Hub's ring, before it or after.
func TestExternalHubInboxEventIDsAreDisjoint(t *testing.T) {
	e, key, hub, diag := ownerWorld(t, "claude-09")
	ctx := context.Background()
	x := ringRow(t, e, key, hub, "disjoint")
	n, err := ParseNotify(NotifyRequest{Ref: "inbox:7", EventID: hubInboxEventID(x), Hub: hub})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.NotifyPersonal(ctx, n); err != nil {
		t.Fatal(err)
	}
	e.ringHub(ctx, x)
	if got := ringsOf(t, e, "claude-09", "1"); got != 1 {
		t.Fatalf("the Hub's ring after an outside event of its id: %d, want 1\n%s", got, diag)
	}
	if res, err := e.NotifyPersonal(ctx, n); err != nil || !res.Deduped {
		t.Fatalf("the outside event's replay: %+v %v", res, err)
	}
}

// crashAfterPost journals and posts x's ring to to, then stops before it
// records the delivery: the state a crash after AMQ.Post leaves.
func crashAfterPost(t *testing.T, e Env, x store.HubInboxEntry, to core.Handle) {
	t.Helper()
	ctx := context.Background()
	unlock, err := e.Store.LockNotify(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if _, err := e.ensureRingStore(x, true); err != nil {
		t.Fatal(err)
	}
	target := recordNamed(t, e, to)
	pp, err := e.preparePost(Outgoing{Op: core.Operation{Kind: core.OpNotify, System: true}, From: to, To: []core.Handle{to}, Source: core.SourceEpic,
		Args: []string{"--allow-self", "--kind", "status", "--notify", "wake", "--subject", "notify hub:1", "--body", ringBody(x)}})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Store.PutHubRing(store.HubRing{Hub: x.HubKey, Seq: x.Seq, DedupeKey: x.DedupeKey,
		Sends: []store.RingSend{{Target: ringPin(target), Token: pp.Token, At: e.Now()}}}); err != nil {
		t.Fatal(err)
	}
	if sent, _, err := e.sendPending(ctx, pp); err != nil || sent.ID == "" {
		t.Fatalf("post: %+v %v", sent, err)
	}
}

// A crash after amq delivered the ring and before it was recorded, then a
// change of owner: the retry finds the copy at the pinned target and
// records it, and no second target is rung.
func TestHubRingCrashAfterPostReconcilesThePinnedTarget(t *testing.T) {
	e, key, hub, diag := ownerWorld(t, "claude-09")
	ctx := context.Background()
	x := ringRow(t, e, key, hub, "crash")
	crashAfterPost(t, e, x, "claude-09")
	// claude-05 owns the Epic since.
	setOwner(t, e, key, "claude-05")
	o, err := e.ringFresh(ctx, x)
	if err != nil || o.Status != ringDelivered || o.To != "claude-09" {
		t.Fatalf("retry: %+v %v\n%s", o, err, diag)
	}
	if a, b := ringsOf(t, e, "claude-09", "1"), ringsOf(t, e, "claude-05", "1"); a != 1 || b != 0 {
		t.Fatalf("rings: claude-09 %d, claude-05 %d; want 1 and 0", a, b)
	}
}

// A crash after the attempt was journalled and before amq ran leaves the
// ring unresolved: amq may still deliver, so it is never posted to its
// target again, and every retry says so. The desktop shows it once, and it
// holds back no entry after it.
func TestHubRingUnresolvedAttemptIsNeverResent(t *testing.T) {
	e, key, hub, _ := ownerWorld(t, "claude-09")
	ctx := context.Background()
	shown := onDesktop(&e)
	x := ringRow(t, e, key, hub, "ambiguous")
	unlock, err := e.Store.LockNotify(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.ensureRingStore(x, true); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.PutHubRing(store.HubRing{Hub: x.HubKey, Seq: x.Seq, DedupeKey: x.DedupeKey,
		Sends: []store.RingSend{{Target: ringPin(recordNamed(t, e, "claude-09")), Token: "never-posted", At: e.Now()}}}); err != nil {
		t.Fatal(err)
	}
	unlock()
	for range 2 {
		o, err := e.ringFresh(ctx, x)
		if o.Status != ringUnresolved || err == nil || !strings.Contains(err.Error(), "unresolved") {
			t.Fatalf("retry: %+v %v, want unresolved", o, err)
		}
	}
	if err := e.sweepHub(ctx, x.HubKey, nil); err != nil {
		t.Fatal(err)
	}
	if a, b := ringsOf(t, e, "claude-09", "1"), ringsOf(t, e, "claude-05", "1"); a+b != 0 {
		t.Fatalf("an unresolved ring was posted again: %d, %d", a, b)
	}
	if len(*shown) != 1 {
		t.Fatalf("shown on the desktop: %q, want one notice", *shown)
	}
	m, _, _ := e.Store.HubRingMeta(x.HubKey)
	if waits, err := e.Store.HubWaits(x.HubKey); err != nil || m.SettledThrough != x.Seq || !slices.Equal(waits, []int64{x.Seq}) {
		t.Fatalf("bounds %+v, waiting %v %v; want the entry passed and listed", m, waits, err)
	}
}

// failingPost runs no amq at all: nothing is delivered.
type failingPost struct{ Queue }

func (failingPost) Post(context.Context, string, string, ...string) (amq.Sent, []byte, error) {
	return amq.Sent{}, nil, errors.New("amq: rc=1")
}

// A post its writer saw fail with no copy at the target is a clean
// negative: a retry posts again, to whoever owns the Epic by then.
func TestHubRingCleanNegativeAsksForTheOwnerAgain(t *testing.T) {
	e, key, hub, _ := ownerWorld(t, "claude-09")
	ctx := context.Background()
	shown := onDesktop(&e)
	real := e.AMQ
	fail := func(suffix string) store.HubInboxEntry {
		t.Helper()
		x := ringRow(t, e, key, hub, suffix)
		e.AMQ = failingPost{real}
		if o, err := e.ringFresh(ctx, x); o.Status != ringFailed || err == nil {
			t.Fatalf("first ring: %+v %v, want a clean failure", o, err)
		}
		e.AMQ = real
		if got := ringStateOf(t, e, x); got != store.RingClean {
			t.Fatalf("ring after a clean failure: %q", got)
		}
		return x
	}
	x := fail("clean")
	if o, err := e.ringFresh(ctx, x); err != nil || o.Status != ringDelivered || o.To != "claude-09" {
		t.Fatalf("retry: %+v %v, want the owner claude-09", o, err)
	}
	y := fail("clean-taken")
	setOwner(t, e, key, "claude-05")
	if o, err := e.ringFresh(ctx, y); err != nil || o.Status != ringDelivered || o.To != "claude-05" {
		t.Fatalf("retry under a new owner: %+v %v, want claude-05", o, err)
	}
	if a, b := ringsOf(t, e, "claude-09", "2"), ringsOf(t, e, "claude-05", "2"); a != 0 || b != 1 {
		t.Fatalf("rings: %d, %d; want 0 and 1", a, b)
	}
	z := fail("clean-gone")
	release(t, e, "claude-05")
	if o, err := e.ringFresh(ctx, z); err != nil || o.Status != ringWaiting || !o.Shown || len(*shown) != 1 {
		t.Fatalf("retry after the owner left: %+v %v, shown %q", o, err, *shown)
	}
}

// blindingPost runs no amq and leaves dir unreadable: a failed post
// whose target's mailbox then cannot be scanned.
type blindingPost struct {
	Queue
	dir string
}

func (b blindingPost) Post(context.Context, string, string, ...string) (amq.Sent, []byte, error) {
	if err := os.Chmod(b.dir, 0); err != nil {
		return amq.Sent{}, nil, err
	}
	return amq.Sent{}, nil, errors.New("amq: rc=1")
}

// A failed post whose target's mailbox could not be read whole is no clean
// negative: the copy may be there, so the send stays attempted and no
// retry posts it again (review S4-1).
func TestHubRingUnreadableMailboxIsNotACleanNegative(t *testing.T) {
	e, key, hub, _ := ownerWorld(t, "claude-09")
	ctx := context.Background()
	x := ringRow(t, e, key, hub, "blind")
	dir := filepath.Join(e.Paths.Root(), "agents", "claude-09", filepath.FromSlash(string(amq.BoxUnread)))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	real := e.AMQ
	e.AMQ = blindingPost{real, dir}
	o, err := e.ringFresh(ctx, x)
	if o.Status != ringUnresolved || err == nil || !strings.Contains(err.Error(), "could not be read whole") {
		t.Fatalf("ring: %+v %v, want unresolved", o, err)
	}
	if got := ringStateOf(t, e, x); got != store.RingAttempted {
		t.Fatalf("ring after an unreadable mailbox: %q, want attempted", got)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	e.AMQ = real
	if o, err := e.ringFresh(ctx, x); o.Status != ringUnresolved || err == nil {
		t.Fatalf("retry: %+v %v, want unresolved", o, err)
	}
	if a, b := ringsOf(t, e, "claude-09", "1"), ringsOf(t, e, "claude-05", "1"); a+b != 0 {
		t.Fatalf("an unresolved ring was posted again: %d, %d", a, b)
	}
}

// A ring its owner left unread is shown on the desktop once when the owner's
// departure is finished, and rings no other agent of the Hub until one owns
// the Epic; the copy left behind stays.
func TestARingLeftUnreadIsShownOnceThenRingsTheNextOwner(t *testing.T) {
	e, key, hub, diag := ownerWorld(t, "claude-09")
	ctx := context.Background()
	shown := onDesktop(&e)
	x := ringRow(t, e, key, hub, "stranded")
	e.ringHub(ctx, x)
	if err := e.sweepHub(ctx, x.HubKey, nil); err != nil {
		t.Fatal(err)
	}
	if got := ringsOf(t, e, "claude-09", "1"); got != 1 || len(*shown) != 0 {
		t.Fatalf("first ring: %d, shown %q\n%s", got, *shown, diag)
	}
	left := recordNamed(t, e, "claude-09")
	release(t, e, "claude-09")
	e.personalMoved(ctx, left, false)
	e.personalMoved(ctx, left, false)
	if err := e.HubSweep(ctx, x.HubKey); err != nil {
		t.Fatal(err)
	}
	if a, b := ringsOf(t, e, "claude-09", "1"), ringsOf(t, e, "claude-05", "1"); a != 1 || b != 0 || len(*shown) != 1 {
		t.Fatalf("after the owner left: claude-09 %d, claude-05 %d, shown %q; want 1, 0, and one notice\n%s", a, b, *shown, diag)
	}
	setOwner(t, e, key, "claude-05")
	for range 2 {
		if err := e.HubSweep(ctx, x.HubKey); err != nil {
			t.Fatal(err)
		}
	}
	if b := ringsOf(t, e, "claude-05", "1"); b != 1 || len(*shown) != 1 {
		t.Fatalf("under the next owner: claude-05 %d, shown %q; want 1 and one notice", b, *shown)
	}
	r, _, _ := e.Store.HubRing(x.HubKey, x.Seq, x.DedupeKey)
	if len(r.Sends) != 2 || r.Sends[0].Target.Handle != "claude-09" || r.Sends[1].Target.Handle != "claude-05" {
		t.Fatalf("sends %+v", r.Sends)
	}
	if waits, err := e.Store.HubWaits(x.HubKey); err != nil || len(waits) != 0 {
		t.Fatalf("still waiting: %v %v", waits, err)
	}
}

// A ring left unread waits while its Epic is closing, then is shown once when
// it closed; one read before its target left is over.
func TestARingLeftUnreadAsItsEpicCloses(t *testing.T) {
	e, key, hub, _ := ownerWorld(t, "claude-09")
	ctx := context.Background()
	shown := onDesktop(&e)
	read := ringRow(t, e, key, hub, "read")
	e.ringHub(ctx, read)
	drainRings(t, e, "claude-09")
	x := ringRow(t, e, key, hub, "closing")
	e.ringHub(ctx, x)
	if err := e.Store.MarkClosing(key.SessionID, store.Closing{At: e.Now()}); err != nil {
		t.Fatal(err)
	}
	left := recordNamed(t, e, "claude-09")
	release(t, e, "claude-09")
	e.personalMoved(ctx, left, false)
	if b := ringsOf(t, e, "claude-05", "2"); b != 0 || len(*shown) != 0 {
		t.Fatalf("while closing: rang %d, shown %q", b, *shown)
	}
	closeLifecycle(t, e, key)
	for range 2 {
		if err := e.HubSweep(ctx, x.HubKey); err != nil {
			t.Fatal(err)
		}
	}
	if b := hubRings(t, e, "claude-05"); b != 0 || len(*shown) != 1 || !strings.Contains((*shown)[0], "hub:2") {
		t.Fatalf("once closed: rang %d, shown %q; want entry 2 once", b, *shown)
	}
}

// closeLifecycle marks the Epic key closed.
func closeLifecycle(t *testing.T, e Env, key core.SessionKey) {
	t.Helper()
	lc, _, err := e.Store.EpicLifecycle(key.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	lc.Advance(store.EpicClosed, e.Now())
	if err := e.Store.PutEpicLifecycle(lc); err != nil {
		t.Fatal(err)
	}
}

// A producer's retry of an entry an older version kept creates the Hub's
// ring store with the inbox's last seq as its cutoff, so the history
// before it is never swept.
func TestRingStoreCreatedByARetryOfHistoryCutsOffAtTheLastSeq(t *testing.T) {
	e, key, hub, _ := ownerWorld(t, "claude-09")
	ctx := context.Background()
	old := ringRow(t, e, key, hub, "old-1")
	ringRow(t, e, key, hub, "old-2")
	ringRow(t, e, key, hub, "old-3")
	e.ringHub(ctx, old) // a retry rings its own entry
	m, ok, err := e.Store.HubRingMeta(old.HubKey)
	if err != nil || !ok || m.Cutoff != 3 {
		t.Fatalf("cutoff %+v %v %v, want 3", m, ok, err)
	}
	if err := e.HubSweep(ctx, old.HubKey); err != nil {
		t.Fatal(err)
	}
	for _, seq := range []string{"2", "3"} {
		if n := ringsOf(t, e, "claude-09", seq) + ringsOf(t, e, "claude-05", seq); n != 0 {
			t.Fatalf("history entry %s rang %d times", seq, n)
		}
	}
	// A producer's new entry is the last one: its ring creates no gap.
	e2, key2, hub2, _ := ownerWorld(t, "claude-09")
	fresh := ringRow(t, e2, key2, hub2, "fresh")
	e2.ringHub(ctx, fresh)
	if m, _, _ := e2.Store.HubRingMeta(fresh.HubKey); m.Cutoff != fresh.Seq-1 {
		t.Fatalf("cutoff for a fresh entry: %+v", m)
	}
}

// An entry kept while its owner was away is rung by the sweep the owner's
// arrival in the Hub starts; another agent's arrival rings nobody.
func TestAPersonalAgentsArrivalSweepsTheHub(t *testing.T) {
	e, key, hub, diag := ownerWorld(t, "claude-09")
	ctx := context.Background()
	returned := seedOf(recordOf(t, e, "claude-09"))
	release(t, e, "claude-09")
	release(t, e, "claude-05")
	x := ringRow(t, e, key, hub, "arrival")
	if o, err := e.ringFresh(ctx, x); err != nil || o.Status != ringWaiting {
		t.Fatalf("ring with nobody live: %+v %v", o, err)
	}
	var swept []core.HubKey
	e.StartHubSweep = func(h core.HubKey) error {
		swept = append(swept, h)
		return e.HubSweep(ctx, h)
	}
	add(t, e, seed{Handle: "claude-06", Kind: core.Claude, Role: core.PersonalRole, Server: fakeServer, BlockID: "block:p6",
		SessionID: "session:p6", Cwd: hub, AgentPID: os.Getpid(), AdoptedAt: e.Now().Add(time.Minute)})
	putHub(t, e, "session:p6", x.HubKey)
	if err := e.AMQ.EnsureMailbox(ctx, e.Paths.Root(), "claude-06"); err != nil {
		t.Fatal(err)
	}
	e.personalMoved(ctx, recordNamed(t, e, "claude-06"), true)
	if got := ringsOf(t, e, "claude-06", "1"); got != 0 {
		t.Fatalf("an agent that owns nothing was rung %d times\n%s", got, diag)
	}
	put(t, e, returned)
	e.personalMoved(ctx, recordNamed(t, e, "claude-09"), true)
	if len(swept) != 2 || swept[0] != x.HubKey || swept[1] != x.HubKey {
		t.Fatalf("swept %v", swept)
	}
	if got := ringsOf(t, e, "claude-09", "1"); got != 1 {
		t.Fatalf("the owner's arrival rang %d times\n%s", got, diag)
	}
}

// Recency is the last turn start of every harness: Antigravity's is its
// first model call after a prompt (invocationNum 0), which has no prompt
// hook; a later model call of the same turn is not one.
func TestAgyTurnStartIsRecency(t *testing.T) {
	term := &fakeTerm{state: "idle", fgPID: os.Getpid(), windows: map[string]string{}}
	e := realAmqEnv(t, term)
	ctx := context.Background()
	loc := Location{Block: block}
	add(t, e, seed{Handle: "agy-01", Kind: core.Agy, Role: core.PersonalRole, Server: fakeServer, BlockID: block,
		SessionID: "session:p", AgentPID: os.Getpid(), AgentSessionID: "c1", AdoptedAt: e.Now()})
	e.Ancestors = agyAt(os.Getpid())
	at := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	e.Now = func() time.Time { return at }
	one, zero := 1, 0
	if _, err := e.Hook(ctx, EventPreInvocation, core.Agy, loc, HookInput{ConversationID: "c1", InvocationNum: &one}); err != nil {
		t.Fatal(err)
	}
	if got, ok, err := e.Store.ActivityAt("agy-01"); err != nil || ok && got.Equal(at) {
		t.Fatalf("a later model call touched recency: %v %v %v", got, ok, err)
	}
	if _, err := e.Hook(ctx, EventPreInvocation, core.Agy, loc, HookInput{ConversationID: "c1", InvocationNum: &zero}); err != nil {
		t.Fatal(err)
	}
	if got, ok, err := e.Store.ActivityAt("agy-01"); err != nil || !ok || !got.Equal(at) {
		t.Fatalf("agy's turn start: recency %v %v %v, want %v", got, ok, err, at)
	}
}
