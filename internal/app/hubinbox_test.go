package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// inboxWorld is operatorWorld (no Rex at all: Env.Rex is nil) with the Hub
// hub holding session:a, linked, and session:closed, whose links went with
// its close; session:other is another Hub's.
func inboxWorld(t *testing.T) (Env, string) {
	t.Helper()
	e := operatorWorld(t)
	hub, other := physical(t, t.TempDir()), physical(t, t.TempDir())
	key := core.NewHubKey(fakeServer, hub)
	if err := e.Store.PutLink(core.Link{Hub: key, Epic: core.SessionKey{Server: fakeServer, SessionID: "session:a"}}); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.PutLink(core.Link{Hub: core.NewHubKey(fakeServer, other), Epic: core.SessionKey{Server: fakeServer, SessionID: "session:other"}}); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.PutEpicLifecycle(store.EpicLifecycle{SessionID: "session:closed", Server: fakeServer, Hub: key, State: store.EpicClosed}); err != nil {
		t.Fatal(err)
	}
	ctx, now := context.Background(), time.Now()
	for _, x := range []store.HubInboxEntry{
		{Epic: "session:a", HubKey: key, Kind: store.InboxHandBack, HandBackSeq: 1, By: "claude-02", DedupeKey: "handback:session:a#1"},
		{Epic: "session:closed", HubKey: key, Kind: store.InboxAttention, Subject: attentionLeadLeft, Body: "done", By: "claude-03", DedupeKey: "n1"},
		{Epic: "session:a", HubKey: key, Kind: store.InboxAttention, Subject: attentionWaiting, Body: "waiting", By: "claude-01", DedupeKey: "n2"},
	} {
		if _, _, err := e.Store.AppendHubInbox(ctx, hub, x, now); err != nil {
			t.Fatal(err)
		}
	}
	return e, hub
}

// The Operator reads its Hub's inbox from its records alone: after --since,
// narrowed to one Epic of the Hub (a closed one too) and one kind, at most
// --limit. A run in the delegated lane is refused. An --epic of another Hub
// is refused, and so is a caller that is no Operator.
func TestReadHubInbox(t *testing.T) {
	e, hub := inboxWorld(t)
	ctx := context.Background()
	user := func(string) string { return "" }
	seqs := func(p HubInboxPage) []int64 {
		var out []int64
		for _, x := range p.Items {
			out = append(out, x.Seq)
		}
		return out
	}
	for _, c := range []struct {
		r         HubInboxRequest
		want      []int64
		next      int64
		truncated bool
	}{
		{HubInboxRequest{Hub: hub}, []int64{1, 2, 3}, 3, false},
		{HubInboxRequest{Hub: hub, Since: 1}, []int64{2, 3}, 3, false},
		{HubInboxRequest{Hub: hub, Epic: "session:a"}, []int64{1, 3}, 3, false},
		{HubInboxRequest{Hub: hub, Epic: "session:closed"}, []int64{2}, 2, false},
		{HubInboxRequest{Hub: hub, Kind: store.InboxAttention}, []int64{2, 3}, 3, false},
		{HubInboxRequest{Hub: hub, Limit: 2}, []int64{1, 2}, 2, true},
		{HubInboxRequest{Hub: hub, Since: 3}, nil, 3, false},
	} {
		p, err := e.ReadHubInbox(ctx, user, c.r)
		if err != nil || !equalSeqs(seqs(p), c.want) || p.NextSince != c.next || p.Truncated != c.truncated || p.Hub != hub {
			t.Errorf("%+v: %v next %d truncated %v hub %s (%v), want %v next %d", c.r, seqs(p), p.NextSince, p.Truncated, p.Hub, err, c.want, c.next)
		}
	}
	if _, err := e.ReadHubInbox(ctx, user, HubInboxRequest{Hub: hub, Epic: "session:other"}); !errors.Is(err, ErrRefused) {
		t.Errorf("another Hub's Epic: %v", err)
	}
	delegated := func(k string) string { return map[string]string{"ME_LANE": "delegated"}[k] }
	if p, err := e.ReadHubInbox(ctx, delegated, HubInboxRequest{Hub: hub}); operatorReason(err) != GuardDelegated {
		t.Errorf("a run in the delegated lane: %v (%v)", seqs(p), err)
	}
	session := func(k string) string {
		return map[string]string{"ME_LANE": "delegated", "CLAUDE_CODE_SESSION_ID": "headless"}[k]
	}
	if _, err := e.ReadHubInbox(ctx, session, HubInboxRequest{Hub: hub}); operatorReason(err) != GuardDelegated {
		t.Errorf("a delegated harness session: %v", err)
	}
}

// --wait holds no lock and returns as soon as an entry after --since comes,
// or empty once it has waited.
func TestReadHubInboxWaits(t *testing.T) {
	e, hub := inboxWorld(t)
	ctx := context.Background()
	user := func(string) string { return "" }
	start := time.Now()
	if p, err := e.ReadHubInbox(ctx, user, HubInboxRequest{Hub: hub, Since: 3, Wait: 300 * time.Millisecond}); err != nil || len(p.Items) != 0 || time.Since(start) < 300*time.Millisecond {
		t.Errorf("a wait with nothing new: %+v %v after %v", p, err, time.Since(start))
	}
	go func() {
		time.Sleep(150 * time.Millisecond)
		if _, _, err := e.Store.AppendHubInbox(ctx, hub, store.HubInboxEntry{Epic: "session:a", Kind: store.InboxAttention, By: "claude-01", DedupeKey: "n3"}, time.Now()); err != nil {
			t.Error(err)
		}
	}()
	p, err := e.ReadHubInbox(ctx, user, HubInboxRequest{Hub: hub, Since: 3, Wait: 10 * time.Second})
	if err != nil || len(p.Items) != 1 || p.Items[0].Seq != 4 || p.NextSince != 4 {
		t.Fatalf("a wait that something came to: %+v %v", p, err)
	}
}

// Every page names the store it was read from: one with entries, one with
// none after --since, a wait that ended with nothing, and one of a Hub with no
// inbox at all. A cursor from a store since replaced still reads no entry, and
// the page's other id is what tells.
func TestReadHubInboxNamesItsStore(t *testing.T) {
	e, hub := inboxWorld(t)
	ctx := context.Background()
	user := func(string) string { return "" }
	page := func(r HubInboxRequest) HubInboxPage {
		t.Helper()
		p, err := e.ReadHubInbox(ctx, user, r)
		if err != nil || p.StoreID == "" {
			t.Fatalf("%+v: store id %q (%v)", r, p.StoreID, err)
		}
		return p
	}
	old := page(HubInboxRequest{Hub: hub})
	for _, r := range []HubInboxRequest{
		{Hub: hub, Since: 1, Limit: 1},
		{Hub: hub, Since: old.NextSince},
		{Hub: hub, Since: old.NextSince, Wait: 50 * time.Millisecond},
		{Hub: hub, Epic: "session:closed", Kind: store.InboxOperator},
	} {
		if p := page(r); p.StoreID != old.StoreID {
			t.Errorf("%+v: store %s, want %s", r, p.StoreID, old.StoreID)
		}
	}
	if p := page(HubInboxRequest{Hub: physical(t, t.TempDir())}); len(p.Items) != 0 || p.StoreID == old.StoreID {
		t.Errorf("a Hub with no inbox: %+v", p)
	}
	if err := os.Remove(e.Store.P.HubInboxPath(hub)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.Store.AppendHubInbox(ctx, hub, store.HubInboxEntry{Epic: "session:a", Kind: store.InboxAttention, By: "claude-01", DedupeKey: "after"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	stale := page(HubInboxRequest{Hub: hub, Since: old.NextSince})
	if len(stale.Items) != 0 || stale.StoreID == old.StoreID {
		t.Fatalf("the old cursor on the new store: %+v", stale)
	}
	if p := page(HubInboxRequest{Hub: hub}); len(p.Items) != 1 || p.Items[0].Seq != 1 || p.StoreID != stale.StoreID {
		t.Errorf("the new store from its start: %+v", p)
	}
}

// A store replaced during a wait is the one the page that ends it names.
func TestReadHubInboxNamesTheStoreItsWaitEndedOn(t *testing.T) {
	e, hub := inboxWorld(t)
	ctx := context.Background()
	user := func(string) string { return "" }
	old, err := e.ReadHubInbox(ctx, user, HubInboxRequest{Hub: hub})
	if err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	e.Progress = func(string) {
		once.Do(func() { // the wait has read the old store
			if err := os.Remove(e.Store.P.HubInboxPath(hub)); err != nil {
				t.Error(err)
			}
		})
	}
	p, err := e.ReadHubInbox(ctx, user, HubInboxRequest{Hub: hub, Since: old.NextSince, Wait: 2 * hubInboxPoll})
	if err != nil || len(p.Items) != 0 || p.StoreID == "" || p.StoreID == old.StoreID {
		t.Fatalf("%+v %v, want another store than %s", p, err, old.StoreID)
	}
}

func equalSeqs(a, b []int64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// Every hand-back the lifecycle lists as the latest is in the Hub's inbox
// once, its seq and digest without its body: recorded again unchanged, it
// is not kept twice; a new report is the next entry. A run that stored the
// report and failed to keep it (the inbox unwritable) is made good by the
// same report again, though that one changes nothing.
func TestHandBackIsKeptInTheHubInbox(t *testing.T) {
	e, _, key := watcherWorld(t)
	ctx := context.Background()
	hub := core.NewHubKey(fakeServer, "/hub")
	if err := e.Store.PutEpicLifecycle(store.EpicLifecycle{SessionID: key.SessionID, Server: key.Server, Hub: hub, State: store.EpicOpened}); err != nil {
		t.Fatal(err)
	}
	inbox := func() []store.HubInboxEntry {
		t.Helper()
		x, err := e.Store.HubInbox("/hub")
		if err != nil {
			t.Fatal(err)
		}
		return x
	}
	// The inbox cannot be written: a file stands where its directory goes.
	blocker := filepath.Join(e.Paths.Extensions(), "hub-inbox")
	if err := os.MkdirAll(filepath.Dir(blocker), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	first, _, err := e.RecordHandBackWith(ctx, Location{Block: "block:o"}, HandBackRequest{Body: "## Review queue\nPR #9\n"})
	if err == nil || first.Seq != 1 {
		t.Fatalf("a hand-back the inbox could not keep: %+v %v", first, err)
	}
	if stored, ok, _ := e.Store.HandBack(key.SessionID); !ok || stored.Seq != 1 {
		t.Fatalf("the report was not stored: %+v", stored)
	}
	os.Remove(blocker)
	if h, changed, err := e.RecordHandBackWith(ctx, Location{Block: "block:o"}, HandBackRequest{Body: "## Review queue\nPR #9\n"}); err != nil || changed || h.Seq != 1 {
		t.Fatalf("the same report again: %+v %v %v", h, changed, err)
	}
	got := inbox()
	if len(got) != 1 || got[0].Kind != store.InboxHandBack || got[0].Epic != key.SessionID || got[0].HandBackSeq != 1 || got[0].Digest != first.Digest ||
		got[0].By != "codex-01" || got[0].Body != "## Review queue\nPR #9\n" || got[0].HubKey != hub || got[0].DedupeKey != "handback:"+key.SessionID+"#1" {
		t.Fatalf("inbox after the retry: %+v", got)
	}
	if _, _, err := e.RecordHandBackWith(ctx, Location{Block: "block:o"}, HandBackRequest{Body: "## Review queue\nPR #9\n"}); err != nil || len(inbox()) != 1 {
		t.Errorf("an unchanged hand-back kept twice: %v %+v", err, inbox())
	}
	second, _, err := e.RecordHandBackWith(ctx, Location{Block: "block:o"}, HandBackRequest{Body: "## Review queue\nPR #9 merged\n"})
	if got := inbox(); err != nil || len(got) != 2 || got[1].HandBackSeq != 2 || got[1].Digest != second.Digest || got[1].Seq != 2 {
		t.Errorf("a new hand-back: %+v %v", got, err)
	}
}

// A hand-back the inbox failed to keep is kept by the next hand-back run
// even when that one replaces it: every revision stored stays in the
// inbox, in order.
func TestAReplacedHandBackIsStillKept(t *testing.T) {
	e, _, key := watcherWorld(t)
	ctx := context.Background()
	hub := core.NewHubKey(fakeServer, "/hub")
	if err := e.Store.PutEpicLifecycle(store.EpicLifecycle{SessionID: key.SessionID, Server: key.Server, Hub: hub, State: store.EpicOpened}); err != nil {
		t.Fatal(err)
	}
	blocker := filepath.Join(e.Paths.Extensions(), "hub-inbox")
	if err := os.MkdirAll(filepath.Dir(blocker), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	first, _, err := e.RecordHandBackWith(ctx, Location{Block: "block:o"}, HandBackRequest{Body: "rev 1", OpID: "hb-1"})
	if err == nil {
		t.Fatal("the inbox could not be written, and the hand-back said nothing")
	}
	os.Remove(blocker)
	second, _, err := e.RecordHandBackWith(ctx, Location{Block: "block:o"}, HandBackRequest{Body: "rev 2"})
	if err != nil {
		t.Fatal(err)
	}
	if _, changed, err := e.RecordHandBackWith(ctx, Location{Block: "block:o"}, HandBackRequest{Body: "rev 1", OpID: "hb-1"}); err != nil || changed {
		t.Fatalf("the replay of revision 1: %v %v", changed, err)
	}
	x, err := e.Store.HubInbox("/hub")
	if err != nil || len(x) != 2 || x[0].HandBackSeq != 1 || x[0].Digest != first.Digest || x[1].HandBackSeq != 2 || x[1].Digest != second.Digest {
		t.Fatalf("inbox %+v %v", x, err)
	}
}

// Only a hand-back that was stored is kept: one the lifecycle lists but
// whose storing failed is not, and the stored one before it is kept before
// the next replaces it.
func TestOnlyStoredHandBacksAreKept(t *testing.T) {
	e, _, key := watcherWorld(t)
	ctx := context.Background()
	hub := core.NewHubKey(fakeServer, "/hub")
	if err := e.Store.PutEpicLifecycle(store.EpicLifecycle{SessionID: key.SessionID, Server: key.Server, Hub: hub, State: store.EpicOpened}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.RecordHandBackWith(ctx, Location{Block: "block:o"}, HandBackRequest{Body: "rev 1"}); err != nil {
		t.Fatal(err)
	}
	// Revision 2 listed, as a run does before it stores, then never stored.
	lc, _, _ := e.Store.EpicLifecycle(key.SessionID)
	lc.NoteHandBack(store.HandBack{By: "codex-01", At: time.Now(), Seq: 2, Digest: store.HandBackDigest("rev 2")})
	if err := e.Store.PutEpicLifecycle(lc); err != nil {
		t.Fatal(err)
	}
	third, _, err := e.RecordHandBackWith(ctx, Location{Block: "block:o"}, HandBackRequest{Body: "rev 3"})
	if err != nil || third.Seq != 3 {
		t.Fatalf("rev 3: %+v %v", third, err)
	}
	x, _ := e.Store.HubInbox("/hub")
	var seqs []int
	for _, y := range x {
		seqs = append(seqs, y.HandBackSeq)
	}
	if !slices.Equal(seqs, []int{1, 3}) {
		t.Errorf("kept hand-backs %v, want [1 3]", seqs)
	}
}

// blockingPost pauses its first Post call while counting every Post call,
// so a test can verify concurrent op-id serialization and that inbox.lock is
// not held across AMQ I/O.
type blockingPost struct {
	Queue
	calls   atomic.Int32
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (q *blockingPost) Post(ctx context.Context, root, verb string, args ...string) (amq.Sent, []byte, error) {
	if q.calls.Add(1) == 1 {
		q.once.Do(func() { close(q.entered) })
		<-q.release
	}
	return q.Queue.Post(ctx, root, verb, args...)
}

// A first hand-back stored while lifecycle.json was unwritable is backfilled
// into the lifecycle and idempotently kept in the Hub inbox before a new
// hand-back replaces it once lifecycle.json recovers.
func TestHandBackRecoveredLifecycleKeepsBothInHubInbox(t *testing.T) {
	e, _, key := watcherWorld(t)
	ctx := context.Background()
	hub := core.NewHubKey(fakeServer, "/hub")
	if err := e.Store.PutLink(core.Link{Hub: hub, Epic: key}); err != nil {
		t.Fatal(err)
	}
	orch := Location{Block: "block:o"}
	lifecycle := filepath.Join(e.Paths.SessionDir(key.SessionID), "lifecycle.json")
	if err := os.MkdirAll(lifecycle, 0o700); err != nil {
		t.Fatal(err)
	}
	first, _, err := e.RecordHandBackWith(ctx, orch, HandBackRequest{Body: "first report"})
	if err == nil || first.Seq != 1 || !strings.Contains(err.Error(), "the hand-back is stored") {
		t.Fatalf("first, lifecycle unwritable: %+v %v", first, err)
	}
	if err := os.Remove(lifecycle); err != nil {
		t.Fatal(err)
	}
	second, _, err := e.RecordHandBackWith(ctx, orch, HandBackRequest{Body: "updated report"})
	if err != nil || second.Seq != 2 {
		t.Fatalf("second after lifecycle recovery: %+v %v", second, err)
	}
	x, err := e.Store.HubInbox("/hub")
	if err != nil || len(x) != 2 || x[0].HandBackSeq != 1 || x[0].Digest != first.Digest || x[1].HandBackSeq != 2 || x[1].Digest != second.Digest {
		t.Fatalf("Hub inbox after lifecycle recovery: %+v %v", x, err)
	}
}

// gatedOrphanPost spawns the real AMQ write asynchronously behind a gate
// channel, returning immediately with an error to simulate parent SIGKILL
// while the orphan AMQ child is still running.
type gatedOrphanPost struct {
	Queue
	gate chan struct{}
	done chan error
}

func (q *gatedOrphanPost) Post(_ context.Context, root, verb string, args ...string) (amq.Sent, []byte, error) {
	argsCopy := append([]string(nil), args...)
	go func() {
		<-q.gate
		_, _, err := q.Queue.Post(context.Background(), root, verb, argsCopy...)
		q.done <- err
	}()
	return amq.Sent{}, nil, errors.New("simulated parent SIGKILL while orphan amq child is running")
}

// Reading a Hub inbox may write the inbox's own bookkeeping and nothing else: a first read settles the
// store id, one that finds no index over a long log makes it, and the log
// itself keeps its bytes.
func TestHubInboxReadWritesOnlyItsBookkeeping(t *testing.T) {
	e, _, _ := amendWorld(t)
	e.Ancestors = jobAncestors
	ctx := context.Background()
	hub, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// changed reads the inbox and names the files that differ after it.
	changed := func(entries int) []string {
		t.Helper()
		awaitWakersStarted(t, e)
		before := tree(t, e.Paths.Home)
		p, err := e.ReadHubInbox(ctx, userEnv, HubInboxRequest{Hub: hub, Limit: 100})
		if err != nil || p.StoreID == "" || len(p.Items) != entries {
			t.Fatalf("the read: %d entries of store %q (%v), want %d", len(p.Items), p.StoreID, err, entries)
		}
		var out []string
		after := tree(t, e.Paths.Home)
		for path, sum := range after {
			if before[path] != sum {
				out = append(out, filepath.Base(filepath.Dir(filepath.Dir(path)))+"/"+filepath.Base(path))
			}
		}
		for path := range before {
			if _, ok := after[path]; !ok {
				t.Errorf("the read removed %s", path)
			}
		}
		slices.Sort(out)
		return out
	}
	if got, want := changed(0), []string{"hub-inbox/hub.json", "hub-inbox/inbox.jsonl", "hub-inbox/inbox.lock"}; !slices.Equal(got, want) {
		t.Errorf("a first read wrote %q, want %q", got, want)
	}
	if got := changed(0); len(got) != 0 {
		t.Errorf("a second read wrote %q", got)
	}
	const entries = 40 // past the lag a read indexes
	for i := range entries {
		if _, _, err := e.Store.AppendHubInbox(ctx, hub, store.HubInboxEntry{Epic: "session:e", Kind: store.InboxAttention, By: "claude-01", DedupeKey: fmt.Sprint("n", i)}, e.Now()); err != nil {
			t.Fatal(err)
		}
	}
	indexes, err := filepath.Glob(filepath.Join(e.Paths.Extensions(), "hub-inbox", "*", "inbox.[ik]*"))
	if err != nil || len(indexes) == 0 {
		t.Fatalf("no index to drop: %v", err)
	}
	for _, p := range indexes {
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := changed(entries), []string{"hub-inbox/inbox.idx", "hub-inbox/inbox.keys"}; !slices.Equal(got, want) {
		t.Errorf("a read with no index wrote %q, want %q", got, want)
	}
}
