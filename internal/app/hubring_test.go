package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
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
	if err != nil || o.Status != ringNoLive {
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
// recency change: the retry finds the copy at the pinned target and
// records it, and no second target is rung.
func TestHubRingCrashAfterPostReconcilesThePinnedTarget(t *testing.T) {
	e, key, hub, diag := ownerWorld(t, "claude-09")
	ctx := context.Background()
	x := ringRow(t, e, key, hub, "crash")
	crashAfterPost(t, e, x, "claude-09")
	// claude-09 no longer owns it, and claude-05 is the one spoken to last.
	lc, _, _ := e.Store.EpicLifecycle(key.SessionID)
	lc.PersonalHandle = ""
	if err := e.Store.PutEpicLifecycle(lc); err != nil {
		t.Fatal(err)
	}
	e.touchActivity(ctx, recordNamed(t, e, "claude-05"))
	o, err := e.ringFresh(ctx, x)
	if err != nil || o.Status != ringDelivered || o.To != "claude-09" {
		t.Fatalf("retry: %+v %v\n%s", o, err, diag)
	}
	if a, b := ringsOf(t, e, "claude-09", "1"), ringsOf(t, e, "claude-05", "1"); a != 1 || b != 0 {
		t.Fatalf("rings: claude-09 %d, claude-05 %d; want 1 and 0", a, b)
	}
}

// A crash after the attempt was journalled and before amq ran leaves the
// ring unresolved: amq may still deliver, so it is never posted again, to
// the pinned target or another, and every retry says so.
func TestHubRingUnresolvedAttemptIsNeverResent(t *testing.T) {
	e, key, hub, _ := ownerWorld(t, "claude-09")
	ctx := context.Background()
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
	if m, _, _ := e.Store.HubRingMeta(x.HubKey); m.SettledThrough >= x.Seq {
		t.Fatalf("settled past an unresolved ring: %+v", m)
	}
}

// failingPost runs no amq at all: nothing is delivered.
type failingPost struct{ Queue }

func (failingPost) Post(context.Context, string, string, ...string) (amq.Sent, []byte, error) {
	return amq.Sent{}, nil, errors.New("amq: rc=1")
}

// A post its writer saw fail with no copy at the target is a clean
// negative: the retry posts again to the pinned target while its lease
// runs, though another is now the one spoken to last.
func TestHubRingCleanNegativeRepostsToThePinnedTarget(t *testing.T) {
	e, key, hub, _ := ownerWorld(t, "claude-09")
	ctx := context.Background()
	x := ringRow(t, e, key, hub, "clean")
	real := e.AMQ
	e.AMQ = failingPost{real}
	if o, err := e.ringFresh(ctx, x); o.Status != ringFailed || err == nil {
		t.Fatalf("first ring: %+v %v, want a clean failure", o, err)
	}
	if got := ringStateOf(t, e, x); got != store.RingClean {
		t.Fatalf("ring after a clean failure: %q", got)
	}
	e.AMQ = real
	lc, _, _ := e.Store.EpicLifecycle(key.SessionID)
	lc.PersonalHandle = ""
	if err := e.Store.PutEpicLifecycle(lc); err != nil {
		t.Fatal(err)
	}
	e.touchActivity(ctx, recordNamed(t, e, "claude-05"))
	if o, err := e.ringFresh(ctx, x); err != nil || o.Status != ringDelivered || o.To != "claude-09" {
		t.Fatalf("retry: %+v %v, want the pinned claude-09", o, err)
	}
	if a, b := ringsOf(t, e, "claude-09", "1"), ringsOf(t, e, "claude-05", "1"); a != 1 || b != 0 {
		t.Fatalf("rings: %d, %d", a, b)
	}
	// With the pinned lease gone, a clean negative chooses afresh.
	y := ringRow(t, e, key, hub, "clean-gone")
	e.AMQ = failingPost{real}
	_, _ = e.ringFresh(ctx, y)
	e.AMQ = real
	release(t, e, "claude-09")
	if o, err := e.ringFresh(ctx, y); err != nil || o.To != "claude-05" {
		t.Fatalf("retry after the pinned target left: %+v %v", o, err)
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

// A ring whose target left with it unread is rung once to another live
// personal agent of the Hub when the target's departure is finished, and
// never again for that target; the copy left behind stays.
func TestStrandedRingRingsOnceMorePerTarget(t *testing.T) {
	e, key, hub, diag := ownerWorld(t, "claude-09")
	ctx := context.Background()
	x := ringRow(t, e, key, hub, "stranded")
	e.ringHub(ctx, x)
	if got := ringsOf(t, e, "claude-09", "1"); got != 1 {
		t.Fatalf("first ring: %d\n%s", got, diag)
	}
	left := recordNamed(t, e, "claude-09")
	release(t, e, "claude-09")
	e.personalMoved(ctx, left, false)
	if a, b := ringsOf(t, e, "claude-09", "1"), ringsOf(t, e, "claude-05", "1"); a != 1 || b != 1 {
		t.Fatalf("after the target left: claude-09 %d, claude-05 %d; want 1 and 1\n%s", a, b, diag)
	}
	e.personalMoved(ctx, left, false)
	e.strandedRings(ctx, x.HubKey)
	if b := ringsOf(t, e, "claude-05", "1"); b != 1 {
		t.Fatalf("rung again for one target: %d", b)
	}
	r, _, _ := e.Store.HubRing(x.HubKey, x.Seq, x.DedupeKey)
	if len(r.Sends) != 2 || r.Sends[0].Target.Handle != "claude-09" || r.Sends[1].Target.Handle != "claude-05" {
		t.Fatalf("sends %+v", r.Sends)
	}
	// claude-05 leaves too: nobody else is live, and claude-09's handle,
	// taken again, already holds its copy.
	left5 := recordNamed(t, e, "claude-05")
	release(t, e, "claude-05")
	e.personalMoved(ctx, left5, false)
	if a := ringsOf(t, e, "claude-09", "1"); a != 1 {
		t.Fatalf("the first target rung twice: %d", a)
	}
}

// A stranded ring of a closing or closed Epic is not rung again, nor one
// read before its target left.
func TestStrandedRingOnlyForAnOpenEpicAndAnUnreadRing(t *testing.T) {
	e, key, hub, _ := ownerWorld(t, "claude-09")
	ctx := context.Background()
	x := ringRow(t, e, key, hub, "closing")
	e.ringHub(ctx, x)
	if err := e.Store.MarkClosing(key.SessionID, store.Closing{At: e.Now()}); err != nil {
		t.Fatal(err)
	}
	left := recordNamed(t, e, "claude-09")
	release(t, e, "claude-09")
	e.personalMoved(ctx, left, false)
	if b := ringsOf(t, e, "claude-05", "1"); b != 0 {
		t.Fatalf("a closing Epic's stranded ring rang again: %d", b)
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

// With no live personal agent, an entry is rung by the sweep a personal
// agent's arrival in the Hub starts.
func TestAPersonalAgentsArrivalSweepsTheHub(t *testing.T) {
	e, key, hub, diag := ownerWorld(t, "claude-09")
	ctx := context.Background()
	release(t, e, "claude-09")
	release(t, e, "claude-05")
	x := ringRow(t, e, key, hub, "arrival")
	if o, err := e.ringFresh(ctx, x); err != nil || o.Status != ringNoLive {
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
	if len(swept) != 1 || swept[0] != x.HubKey {
		t.Fatalf("swept %v", swept)
	}
	if got := ringsOf(t, e, "claude-06", "1"); got != 1 {
		t.Fatalf("the arrival's sweep rang %d times\n%s", got, diag)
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
