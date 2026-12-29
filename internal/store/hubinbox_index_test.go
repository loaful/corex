package store

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fsutil"
)

// oracleHubInbox reads the inbox of hub the way corex read it before the
// index: every whole line of inbox.jsonl, parsed, each deferred delivery
// resolved from its sidecar.
func oracleHubInbox(t testing.TB, s Store, hub string) []HubInboxEntry {
	t.Helper()
	b, err := os.ReadFile(s.P.HubInboxPath(hub))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	if i := bytes.LastIndexByte(b, '\n'); i+1 != len(b) {
		b = b[:i+1]
	}
	var out []HubInboxEntry
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 0, 64<<10), HubInboxMaxLine)
	for sc.Scan() {
		if len(bytes.TrimSpace(sc.Bytes())) == 0 {
			continue
		}
		var x HubInboxEntry
		if err := json.Unmarshal(sc.Bytes(), &x); err != nil {
			t.Fatal(err)
		}
		s.resolveHubInboxDelivery(hub, &x)
		out = append(out, x)
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func oracleQuery(all []HubInboxEntry, q HubInboxQuery) ([]HubInboxEntry, bool) {
	var out []HubInboxEntry
	for _, x := range all {
		if x.Seq <= q.Since || q.Epic != "" && x.Epic != q.Epic || q.Kind != "" && x.Kind != q.Kind {
			continue
		}
		if q.Limit > 0 && len(out) == q.Limit {
			return out, true
		}
		out = append(out, x)
	}
	return out, false
}

// checkHubInboxReads compares every kind of read of hub with the oracle's.
func checkHubInboxReads(t *testing.T, s Store, hub, when string) {
	t.Helper()
	all := oracleHubInbox(t, s, hub)
	var last int64
	if len(all) > 0 {
		last = all[len(all)-1].Seq
	}
	for _, q := range hubInboxQueries(last) {
		want, wantTrunc := oracleQuery(all, q)
		got, trunc, err := s.QueryHubInbox(hub, q)
		if err != nil || trunc != wantTrunc || !equalEntries(got, want) {
			t.Fatalf("%s: query %+v: got %d entries (truncated %v, %v), want %d (truncated %v)", when, q, len(got), trunc, err, len(want), wantTrunc)
		}
	}
	for _, x := range all {
		got, ok, err := s.HubInboxByKey(hub, x.DedupeKey)
		if want, _ := oracleByKey(all, x.DedupeKey); err != nil || !ok || !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: by key %q: %+v %v %v, want %+v", when, x.DedupeKey, got, ok, err, want)
		}
	}
	for _, x := range all {
		got, ok, err := s.HubInboxBySeq(hub, x.Seq)
		if want, _ := oracleBySeq(all, x.Seq); err != nil || !ok || !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: by seq %d: %+v %v %v, want %+v", when, x.Seq, got, ok, err, want)
		}
	}
	absent := int64(1)
	for _, x := range all {
		absent = max(absent, x.Seq+1)
	}
	if _, ok, err := s.HubInboxBySeq(hub, absent); err != nil || ok {
		t.Fatalf("%s: an absent seq: %v %v", when, ok, err)
	}
	if _, ok, err := s.HubInboxByKey(hub, "no such key"); err != nil || ok {
		t.Fatalf("%s: an absent key: %v %v", when, ok, err)
	}
}

// hubInboxQueries are the queries checkHubInboxReads makes of a log whose
// last seq is last, scoped ones first: a scoped read must not lean on an
// unscoped one having found damage first.
func hubInboxQueries(last int64) []HubInboxQuery {
	return []HubInboxQuery{
		{Kind: InboxAttention, Epic: "session:e0", Limit: 3}, {Epic: "session:e1"}, {Epic: "session:e2", Since: last / 2}, {Kind: InboxOperator},
		{Kind: InboxAttention}, {Limit: 1}, {Since: last / 2, Limit: 2}, {Since: last}, {Since: last - 3},
		{Epic: "session:none"}, {Kind: "unknown"}, {},
	}
}

func oracleBySeq(all []HubInboxEntry, seq int64) (HubInboxEntry, bool) {
	i := slices.IndexFunc(all, func(x HubInboxEntry) bool { return x.Seq == seq })
	if i < 0 {
		return HubInboxEntry{}, false
	}
	return all[i], true
}

func oracleByKey(all []HubInboxEntry, key string) (HubInboxEntry, bool) {
	i := slices.IndexFunc(all, func(x HubInboxEntry) bool { return x.DedupeKey == key })
	if i < 0 {
		return HubInboxEntry{}, false
	}
	return all[i], true
}

// equalEntries compares the entries as the log holds them: the store a read
// saw beside them (HubInboxEntry.StoreID) is provenance of that read, not
// of the entry.
func equalEntries(a, b []HubInboxEntry) bool {
	return slices.EqualFunc(a, b, func(x, y HubInboxEntry) bool {
		x.StoreID, y.StoreID = "", ""
		return reflect.DeepEqual(x, y)
	})
}

// appendLegacyHubInbox appends entries the way an older corex does, to the
// log alone, leaving any index behind it.
func appendLegacyHubInbox(t testing.TB, s Store, hub string, xs ...HubInboxEntry) {
	t.Helper()
	if err := os.MkdirAll(s.P.hubInboxDir(hub), 0o700); err != nil {
		t.Fatal(err)
	}
	// It too cuts a torn last line off first.
	if b, err := os.ReadFile(s.P.HubInboxPath(hub)); err == nil {
		if i := bytes.LastIndexByte(b, '\n'); i+1 != len(b) {
			if err := os.Truncate(s.P.HubInboxPath(hub), int64(i+1)); err != nil {
				t.Fatal(err)
			}
		}
	}
	f, err := os.OpenFile(s.P.HubInboxPath(hub), os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, x := range xs {
		x.Schema = HubInboxSchema
		line, err := json.Marshal(x)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write(append(line, '\n')); err != nil {
			t.Fatal(err)
		}
	}
}

func indexRefs(t testing.TB, s Store, hub string) int64 {
	t.Helper()
	st, err := os.Stat(hubInboxIndexPath(s.P.hubInboxDir(hub)))
	if err != nil {
		t.Fatal(err)
	}
	if (st.Size()-hubInboxIndexHeader)%hubInboxRefSize != 0 {
		t.Fatalf("an index of %d bytes holds part of a ref", st.Size())
	}
	return (st.Size() - hubInboxIndexHeader) / hubInboxRefSize
}

// A Hub an older corex wrote (a log and delivery sidecars, no index) reads
// as it did, dedupes against its old keys, and goes on numbering from its
// last seq; its first append indexes the whole history.
func TestHubInboxUpgradesALogWithNoIndex(t *testing.T) {
	s := Store{P: Paths{Home: t.TempDir()}}
	ctx, now, hub := context.Background(), time.Now(), "/hub/a"
	writeLegacyHubInbox(t, s, hub, 20, 3)
	// A sidecar kept pending, one attempted, and one unreadable.
	appendLegacyHubInbox(t, s, hub,
		HubInboxEntry{Seq: 21, Epic: "session:e1", Kind: InboxOperator, By: "agy-01", DedupeKey: "pending", Delivery: "d-pending"},
		HubInboxEntry{Seq: 22, Epic: "session:e1", Kind: InboxOperator, By: "agy-01", DedupeKey: "attempted", Delivery: "d-attempted"},
		HubInboxEntry{Seq: 23, Epic: "session:e2", Kind: InboxOperator, By: "agy-01", DedupeKey: "unreadable", Delivery: "d-unreadable"},
	)
	if err := s.PutHubInboxDelivery(hub, "d-attempted", HubInboxDelivery{State: DeliveryAttempted, AttemptedTo: []core.Handle{"claude-01"}}); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(s.hubInboxDeliveryPath(hub, "d-unreadable"), 0o700); err != nil {
		t.Fatal(err)
	}
	checkHubInboxReads(t, s, hub, "before any append")
	if old, added, err := s.AppendHubInbox(ctx, hub, HubInboxEntry{Epic: "session:e9", Kind: InboxAttention, By: "x", DedupeKey: "bench:7"}, now); err != nil || added || old.Seq != 7 || old.Epic != "session:e1" {
		t.Fatalf("an old key: %+v %v %v", old, added, err)
	}
	x, added, err := s.AppendHubInbox(ctx, hub, HubInboxEntry{Epic: "session:e1", Kind: InboxAttention, By: "x", DedupeKey: "new"}, now)
	if err != nil || !added || x.Seq != 24 {
		t.Fatalf("a new key: %+v %v %v", x, added, err)
	}
	if n := indexRefs(t, s, hub); n != 24 {
		t.Fatalf("the index holds %d refs, want 24", n)
	}
	checkHubInboxReads(t, s, hub, "after the upgrade")
	// The delivery states come from the sidecars at each read.
	got, _, err := s.QueryHubInbox(hub, HubInboxQuery{Since: 20, Limit: 3})
	if err != nil || len(got) != 3 || got[0].DeliveryState != DeliveryPending || got[1].DeliveryState != DeliveryAttempted || got[2].DeliveryState != DeliveryUncertain {
		t.Fatalf("delivery states: %+v %v", got, err)
	}
	if err := s.PutHubInboxDelivery(hub, "d-pending", HubInboxDelivery{State: DeliveryDelivered, MsgID: "m"}); err != nil {
		t.Fatal(err)
	}
	if x, ok, err := s.HubInboxByKey(hub, "pending"); err != nil || !ok || x.DeliveryState != DeliveryDelivered || x.MsgID != "m" {
		t.Fatalf("a delivery settled since: %+v %v %v", x, ok, err)
	}
}

// Lines past the index (an older corex appended them, or a writer died
// between its log and index writes) are read from the log, deduped
// against, and numbered after; the next writer indexes them.
func TestHubInboxReadsAndIndexesLinesPastTheIndex(t *testing.T) {
	s := Store{P: Paths{Home: t.TempDir()}}
	ctx, now, hub := context.Background(), time.Now(), "/hub/a"
	for i := 1; i <= 5; i++ {
		if _, _, err := s.AppendHubInbox(ctx, hub, HubInboxEntry{Epic: "session:e1", Kind: InboxAttention, By: "x", DedupeKey: fmt.Sprint("k", i)}, now); err != nil {
			t.Fatal(err)
		}
	}
	appendLegacyHubInbox(t, s, hub,
		HubInboxEntry{Seq: 6, Epic: "session:e2", Kind: InboxOperator, By: "y", DedupeKey: "old-6"},
		HubInboxEntry{Seq: 7, Epic: "session:e1", Kind: InboxHandBack, By: "y", DedupeKey: "old-7"},
	)
	if n := indexRefs(t, s, hub); n != 5 {
		t.Fatalf("the index holds %d refs", n)
	}
	checkHubInboxReads(t, s, hub, "with lines past the index")
	if old, added, err := s.AppendHubInbox(ctx, hub, HubInboxEntry{Epic: "session:e1", Kind: InboxAttention, By: "x", DedupeKey: "old-7"}, now); err != nil || added || old.Seq != 7 {
		t.Fatalf("a key past the index: %+v %v %v", old, added, err)
	}
	if n := indexRefs(t, s, hub); n != 7 {
		t.Fatalf("the writer left the index at %d refs", n)
	}
	if x, added, err := s.AppendHubInbox(ctx, hub, HubInboxEntry{Epic: "session:e1", Kind: InboxAttention, By: "x", DedupeKey: "k8"}, now); err != nil || !added || x.Seq != 8 {
		t.Fatalf("next: %+v %v %v", x, added, err)
	}
	checkHubInboxReads(t, s, hub, "after the catch-up")
}

// A read that parses many lines past the index indexes them, so a Hub no
// one appends to reads through its index again.
func TestHubInboxReadIndexesALaggingLog(t *testing.T) {
	s := Store{P: Paths{Home: t.TempDir()}}
	hub := "/hub/a"
	writeLegacyHubInbox(t, s, hub, hubInboxIndexLag+5, 4)
	if _, err := os.Stat(hubInboxIndexPath(s.P.hubInboxDir(hub))); !os.IsNotExist(err) {
		t.Fatalf("an index before any read: %v", err)
	}
	checkHubInboxReads(t, s, hub, "the first read")
	if n := indexRefs(t, s, hub); n != hubInboxIndexLag+5 {
		t.Fatalf("the read indexed %d refs", n)
	}
	// While a writer holds the lock, a read does not wait for it.
	unlock, err := fsutil.Flock(context.Background(), filepath.Join(s.P.hubInboxDir(hub), "inbox.lock"))
	if err != nil {
		t.Fatal(err)
	}
	var more []HubInboxEntry
	for i := int64(hubInboxIndexLag + 6); i < 2*hubInboxIndexLag+6; i++ {
		more = append(more, HubInboxEntry{Seq: i, Epic: "session:e1", Kind: InboxAttention, By: "y", DedupeKey: fmt.Sprint("more-", i)})
	}
	appendLegacyHubInbox(t, s, hub, more...)
	done := make(chan struct{})
	go func() { checkHubInboxReads(t, s, hub, "beside a writer"); close(done) }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("a read waited for the inbox lock")
	}
	unlock()
	if n := indexRefs(t, s, hub); n != hubInboxIndexLag+5 {
		t.Fatalf("a read beside a writer indexed: %d refs", n)
	}
}

// An index cut part way through a ref, one that does not match its log,
// and one with a ref in its middle that does not, are each read past and
// rebuilt; reads, dedupe, and numbering hold throughout.
func TestHubInboxRebuildsAnIndexThatDoesNotMatchItsLog(t *testing.T) {
	ctx, now, hub := context.Background(), time.Now(), "/hub/a"
	fill := func(t *testing.T) Store {
		s := Store{P: Paths{Home: t.TempDir()}}
		for i := 1; i <= 6; i++ {
			if _, _, err := s.AppendHubInbox(ctx, hub, HubInboxEntry{Epic: fmt.Sprint("session:e", i%3), Kind: InboxAttention, By: "x", DedupeKey: fmt.Sprint("k", i)}, now); err != nil {
				t.Fatal(err)
			}
		}
		return s
	}
	idx := func(s Store) string { return hubInboxIndexPath(s.P.hubInboxDir(hub)) }
	keys := func(s Store) string { return hubInboxKeysPath(s.P.hubInboxDir(hub)) }
	cases := map[string]func(t *testing.T, s Store){
		"a torn ref": func(t *testing.T, s Store) {
			f, err := os.OpenFile(idx(s), os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			f.Write(bytes.Repeat([]byte{0xff}, 17))
			f.Close()
		},
		"a log rewritten": func(t *testing.T, s Store) {
			os.Remove(s.P.HubInboxPath(hub))
			appendLegacyHubInbox(t, s, hub,
				HubInboxEntry{Seq: 1, Epic: "session:e1", Kind: InboxOperator, By: "z", DedupeKey: "other-1", Body: "longer than before"},
				HubInboxEntry{Seq: 2, Epic: "session:e1", Kind: InboxOperator, By: "z", DedupeKey: "other-2"},
			)
		},
		"a log cut short": func(t *testing.T, s Store) {
			b, _ := os.ReadFile(s.P.HubInboxPath(hub))
			lines := bytes.SplitAfter(b, []byte("\n"))
			os.WriteFile(s.P.HubInboxPath(hub), bytes.Join(lines[:3], nil), 0o600)
		},
		"a ref in the middle": func(t *testing.T, s Store) {
			f, err := os.OpenFile(idx(s), os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			var b [hubInboxRefSize]byte
			f.ReadAt(b[:], hubInboxIndexHeader+2*hubInboxRefSize)
			r, _ := hubInboxRefAt(b[:])
			r.Off++
			r.put(b[:])
			f.WriteAt(b[:], hubInboxIndexHeader+2*hubInboxRefSize)
			f.Close()
		},
		"a ref in the middle zeroed": func(t *testing.T, s Store) {
			f, _ := os.OpenFile(idx(s), os.O_RDWR, 0)
			f.WriteAt(make([]byte, hubInboxRefSize), hubInboxIndexHeader+1*hubInboxRefSize)
			f.Close()
		},
		"a bit flipped in a ref in the middle": func(t *testing.T, s Store) {
			f, _ := os.OpenFile(idx(s), os.O_RDWR, 0)
			var b [1]byte
			at := int64(hubInboxIndexHeader + 3*hubInboxRefSize + 24) // its Epic hash
			f.ReadAt(b[:], at)
			f.WriteAt([]byte{b[0] ^ 1}, at)
			f.Close()
		},
		"the last ref's kind": func(t *testing.T, s Store) {
			f, _ := os.OpenFile(idx(s), os.O_RDWR, 0)
			var b [hubInboxRefSize]byte
			f.ReadAt(b[:], hubInboxIndexHeader+5*hubInboxRefSize)
			r, _ := hubInboxRefAt(b[:])
			r.Kind = hubInboxKindCode(InboxOperator)
			r.put(b[:])
			f.WriteAt(b[:], hubInboxIndexHeader+5*hubInboxRefSize)
			f.Close()
		},
		"the key table zeroed": func(t *testing.T, s Store) {
			st, _ := os.Stat(keys(s))
			f, _ := os.OpenFile(keys(s), os.O_RDWR, 0)
			f.WriteAt(make([]byte, st.Size()-hubInboxKeysHeader), hubInboxKeysHeader)
			f.Close()
		},
		"the key table missing": func(t *testing.T, s Store) { os.Remove(keys(s)) },
		"the key table behind its index": func(t *testing.T, s Store) {
			b, _ := os.ReadFile(keys(s))
			appendLegacyHubInbox(t, s, hub, HubInboxEntry{Seq: 7, Epic: "session:e1", Kind: InboxAttention, By: "x", DedupeKey: "k7"})
			if _, _, err := s.QueryHubInbox(hub, HubInboxQuery{}); err != nil {
				t.Fatal(err)
			}
			indexHubInbox(s.P.hubInboxDir(hub), false)
			os.WriteFile(keys(s), b, 0o600)
		},
		"the key table's header": func(t *testing.T, s Store) {
			f, _ := os.OpenFile(keys(s), os.O_RDWR, 0)
			f.WriteAt([]byte{0, 0, 1}, 8)
			f.Close()
		},
		"a header of another format": func(t *testing.T, s Store) {
			f, _ := os.OpenFile(idx(s), os.O_RDWR, 0)
			f.WriteAt([]byte("corexhi\x09"), 0)
			f.Close()
		},
	}
	for name, damage := range cases {
		// Appended to first, then read; and read first, then appended to.
		for _, appendFirst := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/append first %v", name, appendFirst), func(t *testing.T) {
				s := fill(t)
				damage(t, s)
				all := oracleHubInbox(t, s, hub)
				if !appendFirst {
					checkHubInboxReads(t, s, hub, "damaged")
				}
				for _, x := range all {
					if old, added, err := s.AppendHubInbox(ctx, hub, HubInboxEntry{Epic: "session:e1", Kind: InboxAttention, By: "x", DedupeKey: x.DedupeKey}, now); err != nil || added || old.Seq != x.Seq {
						t.Fatalf("old key %q: %+v %v %v", x.DedupeKey, old, added, err)
					}
				}
				checkAppendAfter(t, s, all)
			})
		}
	}
}

// checkAppendAfter appends a new entry to a hub whose entries were all and
// checks it is numbered next, indexed, and every read agrees with the log.
func checkAppendAfter(t *testing.T, s Store, all []HubInboxEntry) {
	t.Helper()
	ctx, now, hub := context.Background(), time.Now(), "/hub/a"
	x, added, err := s.AppendHubInbox(ctx, hub, HubInboxEntry{Epic: "session:e1", Kind: InboxAttention, By: "x", DedupeKey: "after"}, now)
	if err != nil || !added || x.Seq != all[len(all)-1].Seq+1 {
		t.Fatalf("next: %+v %v %v", x, added, err)
	}
	if n := indexRefs(t, s, hub); n != int64(len(all)+1) {
		t.Fatalf("the index holds %d refs, want %d", n, len(all)+1)
	}
	checkHubInboxReads(t, s, hub, "rebuilt")
}

// A log whose seqs do not rise (edited by hand) is read and numbered as
// before, from its last line, and left unindexed.
func TestHubInboxLeavesALogWhoseSeqsDoNotRiseUnindexed(t *testing.T) {
	s := Store{P: Paths{Home: t.TempDir()}}
	ctx, now, hub := context.Background(), time.Now(), "/hub/a"
	appendLegacyHubInbox(t, s, hub,
		HubInboxEntry{Seq: 5, Epic: "session:e1", Kind: InboxOperator, By: "z", DedupeKey: "a"},
		HubInboxEntry{Seq: 3, Epic: "session:e1", Kind: InboxOperator, By: "z", DedupeKey: "b"},
	)
	checkHubInboxReads(t, s, hub, "unordered")
	if old, added, err := s.AppendHubInbox(ctx, hub, HubInboxEntry{Epic: "session:e1", Kind: InboxOperator, By: "z", DedupeKey: "a"}, now); err != nil || added || old.Seq != 5 {
		t.Fatalf("an old key: %+v %v %v", old, added, err)
	}
	if x, added, err := s.AppendHubInbox(ctx, hub, HubInboxEntry{Epic: "session:e1", Kind: InboxOperator, By: "z", DedupeKey: "c"}, now); err != nil || !added || x.Seq != 4 {
		t.Fatalf("next: %+v %v %v", x, added, err)
	}
	if _, err := os.Stat(hubInboxIndexPath(s.P.hubInboxDir(hub))); !os.IsNotExist(err) {
		t.Fatalf("an index of an unordered log: %v", err)
	}
	checkHubInboxReads(t, s, hub, "unordered, appended to")
}

// Any mix of indexed appends, appends of an older corex, torn lines, torn
// or removed indexes reads as the log does, and keeps seqs and dedupe.
func TestHubInboxIndexMatchesItsLogUnderAnyHistory(t *testing.T) {
	for seed := uint64(1); seed <= 12; seed++ {
		t.Run(fmt.Sprint("seed=", seed), func(t *testing.T) {
			rng := rand.New(rand.NewPCG(seed, 33))
			s := Store{P: Paths{Home: t.TempDir()}}
			ctx, now, hub := context.Background(), time.Now(), "/hub/a"
			base := s.P.hubInboxDir(hub)
			keys := 0
			for step := 0; step < 120; step++ {
				all := oracleHubInbox(t, s, hub)
				var last int64
				if len(all) > 0 {
					last = all[len(all)-1].Seq
				}
				x := HubInboxEntry{Epic: fmt.Sprint("session:e", rng.IntN(3)), Kind: hubInboxKinds[1+rng.IntN(4)], By: "x"}
				if rng.IntN(4) == 0 && len(all) > 0 {
					x.DedupeKey = all[rng.IntN(len(all))].DedupeKey
				} else {
					keys++
					x.DedupeKey = fmt.Sprint("k", keys)
				}
				switch op := rng.IntN(10); {
				case op < 5:
					got, added, err := s.AppendHubInbox(ctx, hub, x, now)
					want, dup := oracleByKey(all, x.DedupeKey)
					if err != nil || added == dup || dup && got.Seq != want.Seq || !dup && got.Seq != last+1 {
						t.Fatalf("step %d: append %q: %+v %v %v (last %d, dup %v)", step, x.DedupeKey, got, added, err, last, dup)
					}
				case op < 7:
					if _, dup := oracleByKey(all, x.DedupeKey); !dup {
						x.Seq = last + 1
						appendLegacyHubInbox(t, s, hub, x)
					}
				case op == 7:
					if f, err := os.OpenFile(s.P.HubInboxPath(hub), os.O_APPEND|os.O_WRONLY, 0); err == nil {
						f.WriteString(`{"schema":1,"seq":`)
						f.Close()
					}
				case op == 8:
					if f, err := os.OpenFile(hubInboxIndexPath(base), os.O_APPEND|os.O_WRONLY, 0); err == nil {
						f.Write(make([]byte, 1+rng.IntN(hubInboxRefSize-1)))
						f.Close()
					}
				default:
					os.Remove(hubInboxIndexPath(base))
				}
				checkHubInboxReads(t, s, hub, fmt.Sprint("step ", step))
			}
		})
	}
}

// Readers beside concurrent writers see whole prefixes of the inbox: seqs
// from 1 with no gap, every entry as the log holds it.
func TestHubInboxReadersBesideWritersSeeWholePrefixes(t *testing.T) {
	s := Store{P: Paths{Home: t.TempDir()}}
	ctx, now, hub := context.Background(), time.Now(), "/hub/a"
	writeLegacyHubInbox(t, s, hub, 10, 2)
	const writers, each = 4, 15
	var wg sync.WaitGroup
	stop := make(chan struct{})
	errs := make(chan error, 3)
	for r := 0; r < 3; r++ {
		go func() {
			for {
				select {
				case <-stop:
					errs <- nil
					return
				default:
				}
				got, _, err := s.QueryHubInbox(hub, HubInboxQuery{})
				if err != nil {
					errs <- err
					return
				}
				for i, x := range got {
					if x.Seq != int64(i+1) {
						errs <- fmt.Errorf("entry %d has seq %d", i, x.Seq)
						return
					}
				}
				// Whatever a read saw, a lookup by its key or seq finds.
				for _, x := range []HubInboxEntry{got[len(got)/2], got[len(got)-1]} {
					if y, ok, err := s.HubInboxByKey(hub, x.DedupeKey); err != nil || !ok || y.Seq != x.Seq {
						errs <- fmt.Errorf("by key %q: seq %d %v %v, want %d", x.DedupeKey, y.Seq, ok, err, x.Seq)
						return
					}
					if y, ok, err := s.HubInboxBySeq(hub, x.Seq); err != nil || !ok || y.DedupeKey != x.DedupeKey {
						errs <- fmt.Errorf("by seq %d: %q %v %v, want %q", x.Seq, y.DedupeKey, ok, err, x.DedupeKey)
						return
					}
				}
				if tail, _, err := s.QueryHubInbox(hub, HubInboxQuery{Since: int64(len(got))}); err != nil {
					errs <- err
					return
				} else if len(tail) > 0 && tail[0].Seq != int64(len(got)+1) {
					errs <- fmt.Errorf("after %d the next seq read is %d", len(got), tail[0].Seq)
					return
				}
			}
		}()
	}
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < each; i++ {
				if _, _, err := s.AppendHubInbox(ctx, hub, HubInboxEntry{Epic: "session:e1", Kind: InboxAttention, By: "x", DedupeKey: fmt.Sprint("w", w, "-", i)}, now); err != nil {
					t.Error(err)
				}
				// Every writer appends one key the others append too.
				if i == each/2 {
					if _, _, err := s.AppendHubInbox(ctx, hub, HubInboxEntry{Epic: "session:e1", Kind: InboxAttention, By: "x", DedupeKey: "shared"}, now); err != nil {
						t.Error(err)
					}
				}
			}
		}(w)
	}
	wg.Wait()
	close(stop)
	for r := 0; r < 3; r++ {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	checkHubInboxReads(t, s, hub, "after the writers")
	if got := oracleHubInbox(t, s, hub); len(got) != 10+writers*each+1 {
		t.Fatalf("%d entries", len(got))
	}
}

// What a read and an append allocate stays flat as the history grows
// twentyfold: neither parses the history nor reads its delivery records.
func TestHubInboxCostDoesNotGrowWithHistory(t *testing.T) {
	ctx, now := context.Background(), time.Now()
	// The race detector drops what a sync.Pool holds at random, so runs
	// differ and an average over 20 moved by more than the growth allowed below.
	const reads, appends = 400, 100
	measure := func(n int) (poll, epic, byKey, appendAllocs, pageBytes float64) {
		s := Store{P: Paths{Home: t.TempDir()}}
		hub := "/hub/scale"
		writeLegacyHubInbox(t, s, hub, n, n/10)
		if _, _, err := s.AppendHubInbox(ctx, hub, HubInboxEntry{Epic: "session:e1", Kind: InboxAttention, By: "x", DedupeKey: "warm"}, now); err != nil {
			t.Fatal(err)
		}
		poll = testing.AllocsPerRun(reads, func() {
			if got, _, err := s.QueryHubInbox(hub, HubInboxQuery{Since: int64(n + 1)}); err != nil || len(got) != 0 {
				t.Fatalf("poll: %d %v", len(got), err)
			}
		})
		epic = testing.AllocsPerRun(reads, func() {
			if got, _, err := s.QueryHubInbox(hub, HubInboxQuery{Epic: "session:e3"}); err != nil || len(got) != 10 {
				t.Fatalf("epic: %d %v", len(got), err)
			}
		})
		byKey = testing.AllocsPerRun(reads, func() {
			if _, ok, err := s.HubInboxByKey(hub, "bench:4"); err != nil || !ok {
				t.Fatalf("by key: %v %v", ok, err)
			}
		})
		pageBytes = allocatedBytes(20, func() {
			if got, trunc, err := s.QueryHubInbox(hub, HubInboxQuery{Limit: 1}); err != nil || len(got) != 1 || got[0].Seq != 1 || !trunc {
				t.Fatalf("first page: %d %v %v", len(got), trunc, err)
			}
			if x, ok, err := s.HubInboxBySeq(hub, 2); err != nil || !ok || x.Seq != 2 {
				t.Fatalf("by seq: %v %v", ok, err)
			}
		})
		i := 0
		appendAllocs = testing.AllocsPerRun(appends, func() {
			i++
			if _, added, err := s.AppendHubInbox(ctx, hub, HubInboxEntry{Epic: "session:e1", Kind: InboxAttention, By: "x", DedupeKey: fmt.Sprint("new-", i)}, now); err != nil || !added {
				t.Fatalf("append: %v %v", added, err)
			}
		})
		return
	}
	p1, e1, k1, a1, b1 := measure(200)
	p2, e2, k2, a2, b2 := measure(4000)
	// A page reads refs a chunk at a time from where it starts, so what it
	// allocates stops growing at a chunk.
	if b2 > b1+hubInboxRefChunk*hubInboxRefSize {
		t.Errorf("a first page and a read by seq allocate %.0f bytes at 200 entries and %.0f at 4000", b1, b2)
	}
	for _, c := range []struct {
		what       string
		small, big float64
	}{{"a since poll", p1, p2}, {"an Epic's read", e1, e2}, {"a read by key", k1, k2}, {"an append", a1, a2}} {
		if c.big > c.small+8 {
			t.Errorf("%s allocates %.0f times at 200 entries and %.0f at 4000", c.what, c.small, c.big)
		}
	}
}

// Damage an index's checks must find however a read or an append meets it
// first, made through the files alone: a row a scoped read would skip, a
// key an append would number again, or an index that cannot be opened at
// all. A Hub with such an index reads and appends as its log says.
func TestHubInboxIndexDamageNeverHidesARowOrRepeatsAKey(t *testing.T) {
	ctx, now, hub := context.Background(), time.Now(), "/hub/a"
	fill := func(t *testing.T) (Store, string) {
		s := Store{P: Paths{Home: t.TempDir()}}
		for i := 1; i <= 3; i++ {
			if _, _, err := s.AppendHubInbox(ctx, hub, HubInboxEntry{Epic: "session:e1", Kind: InboxAttention, By: "x", DedupeKey: fmt.Sprint("k", i)}, now); err != nil {
				t.Fatal(err)
			}
		}
		return s, filepath.Join(filepath.Dir(s.P.HubInboxPath(hub)), "inbox.idx")
	}
	// refAt is where ref i of the index at path starts, its size read from
	// the file: the header is 16 bytes, and 3 refs follow.
	refAt := func(t *testing.T, path string, i int64) int64 {
		st, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		return 16 + i*(st.Size()-16)/3
	}
	cases := map[string]func(t *testing.T, s Store, idx string){
		"the middle ref zeroed": func(t *testing.T, s Store, idx string) {
			f, _ := os.OpenFile(idx, os.O_RDWR, 0)
			f.WriteAt(make([]byte, refAt(t, idx, 2)-refAt(t, idx, 1)), refAt(t, idx, 1))
			f.Close()
		},
		"the last ref's kind byte": func(t *testing.T, s Store, idx string) {
			f, _ := os.OpenFile(idx, os.O_RDWR, 0)
			f.WriteAt([]byte{2}, refAt(t, idx, 2)+20)
			f.Close()
		},
		"a directory in the index's place": func(t *testing.T, s Store, idx string) {
			os.Remove(idx)
			os.Mkdir(idx, 0o700)
		},
		"a directory in the key table's place": func(t *testing.T, s Store, idx string) {
			keys := filepath.Join(filepath.Dir(idx), "inbox.keys")
			os.Remove(keys)
			os.Mkdir(keys, 0o700)
		},
	}
	for name, damage := range cases {
		for _, scopedFirst := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/read first %v", name, scopedFirst), func(t *testing.T) {
				s, idx := fill(t)
				damage(t, s, idx)
				if scopedFirst {
					got, _, err := s.QueryHubInbox(hub, HubInboxQuery{Kind: InboxAttention})
					if err != nil || len(got) != 3 {
						t.Fatalf("a scoped read: %d rows, %v; want 3", len(got), err)
					}
				}
				old, added, err := s.AppendHubInbox(ctx, hub, HubInboxEntry{Epic: "session:e1", Kind: InboxAttention, By: "x", DedupeKey: "k2"}, now)
				if err != nil || added || old.Seq != 2 {
					t.Fatalf("an old key: %+v %v %v", old, added, err)
				}
				x, added, err := s.AppendHubInbox(ctx, hub, HubInboxEntry{Epic: "session:e1", Kind: InboxAttention, By: "x", DedupeKey: "k4"}, now)
				if err != nil || !added || x.Seq != 4 {
					t.Fatalf("a new key: %+v %v %v", x, added, err)
				}
				got, _, err := s.QueryHubInbox(hub, HubInboxQuery{Kind: InboxAttention})
				if err != nil || len(got) != 4 {
					t.Fatalf("after: %d rows, %v; want 4", len(got), err)
				}
				if b, _ := os.ReadFile(s.P.HubInboxPath(hub)); bytes.Count(b, []byte("\n")) != 4 {
					t.Fatalf("the log holds %d lines, want 4", bytes.Count(b, []byte("\n")))
				}
			})
		}
	}
}

// An index written in another boot is not used: a restart may have lost
// any of its writes, such as the key-table slot an append's dedupe check
// needs, so it is rebuilt from the log.
func TestHubInboxIndexOfAnotherBootIsRebuilt(t *testing.T) {
	ctx, now, hub := context.Background(), time.Now(), "/hub/a"
	s := Store{P: Paths{Home: t.TempDir()}}
	boot := hubInboxBoot
	t.Cleanup(func() { hubInboxBoot = boot })
	hubInboxBoot = func() (uint64, error) { return 1, nil }
	for i := 1; i <= 3; i++ {
		if _, _, err := s.AppendHubInbox(ctx, hub, HubInboxEntry{Epic: "session:e1", Kind: InboxAttention, By: "x", DedupeKey: fmt.Sprint("k", i)}, now); err != nil {
			t.Fatal(err)
		}
	}
	// The restart lost the write of k2's slot: it reads empty.
	keys := hubInboxKeysPath(s.P.hubInboxDir(hub))
	b, err := os.ReadFile(keys)
	if err != nil {
		t.Fatal(err)
	}
	lost := false
	for at := hubInboxKeysHeader; at < len(b); at += hubInboxSlotSize {
		if binary.LittleEndian.Uint64(b[at+8:]) == 2 {
			putHubInboxSlot(b[at:], 0, 0)
			lost = true
		}
	}
	if !lost {
		t.Fatal("no slot for k2")
	}
	os.WriteFile(keys, b, 0o600)
	hubInboxBoot = func() (uint64, error) { return 2, nil }
	if _, ok, err := s.HubInboxByKey(hub, "k2"); err != nil || !ok {
		t.Fatalf("k2 after the restart: %v %v", ok, err)
	}
	if old, added, err := s.AppendHubInbox(ctx, hub, HubInboxEntry{Epic: "session:e1", Kind: InboxAttention, By: "x", DedupeKey: "k2"}, now); err != nil || added || old.Seq != 2 {
		t.Fatalf("k2 appended again after the restart: %+v %v %v", old, added, err)
	}
	checkAppendAfter(t, s, oracleHubInbox(t, s, hub))
	// With no boot to name, the log alone decides.
	hubInboxBoot = func() (uint64, error) { return 0, errors.New("no boot") }
	if old, added, err := s.AppendHubInbox(ctx, hub, HubInboxEntry{Epic: "session:e1", Kind: InboxAttention, By: "x", DedupeKey: "k3"}, now); err != nil || added || old.Seq != 3 {
		t.Fatalf("k3 with no boot: %+v %v %v", old, added, err)
	}
	if x, added, err := s.AppendHubInbox(ctx, hub, HubInboxEntry{Epic: "session:e1", Kind: InboxAttention, By: "x", DedupeKey: "k9"}, now); err != nil || !added || x.Seq != 5 {
		t.Fatalf("k9 with no boot: %+v %v %v", x, added, err)
	}
	all := oracleHubInbox(t, s, hub)
	for _, q := range hubInboxQueries(5) {
		want, wantTrunc := oracleQuery(all, q)
		if got, trunc, err := s.QueryHubInbox(hub, q); err != nil || trunc != wantTrunc || !equalEntries(got, want) {
			t.Fatalf("with no boot: query %+v: %d entries, %v", q, len(got), err)
		}
	}
}

// allocatedBytes is the mean of the bytes fn allocates over runs runs.
func allocatedBytes(runs int, fn func()) float64 {
	fn()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range runs {
		fn()
	}
	runtime.ReadMemStats(&after)
	return float64(after.TotalAlloc-before.TotalAlloc) / float64(runs)
}

// A lookup by key reads the lines past the index as a read does: a long
// tail an older corex wrote is indexed, and a whole line in it that does
// not parse fails the lookup as it fails a read, hit or miss.
func TestHubInboxByKeyReadsTheTailAsAReadDoes(t *testing.T) {
	ctx, now, hub := context.Background(), time.Now(), "/hub/a"
	s := Store{P: Paths{Home: t.TempDir()}}
	if _, _, err := s.AppendHubInbox(ctx, hub, HubInboxEntry{Epic: "session:e1", Kind: InboxAttention, By: "x", DedupeKey: "k1"}, now); err != nil {
		t.Fatal(err)
	}
	for i := 2; i <= 50; i++ {
		appendLegacyHubInbox(t, s, hub, HubInboxEntry{Seq: int64(i), Epic: "session:e1", Kind: InboxAttention, By: "x", DedupeKey: fmt.Sprint("k", i)})
	}
	if x, ok, err := s.HubInboxByKey(hub, "k50"); err != nil || !ok || x.Seq != 50 {
		t.Fatalf("k50: %+v %v %v", x, ok, err)
	}
	if n := indexRefs(t, s, hub); n != 50 {
		t.Fatalf("the index holds %d refs after a lookup, want 50", n)
	}
	// Another Hub, its key k1 indexed, and a damaged whole line past it.
	hub = "/hub/b"
	if _, _, err := s.AppendHubInbox(ctx, hub, HubInboxEntry{Epic: "session:e1", Kind: InboxAttention, By: "x", DedupeKey: "k1"}, now); err != nil {
		t.Fatal(err)
	}
	appendLegacyHubInbox(t, s, hub, HubInboxEntry{Seq: 2, Epic: "session:e1", Kind: InboxAttention, By: "x", DedupeKey: "k2"})
	f, err := os.OpenFile(s.P.HubInboxPath(hub), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("{\"seq\":\n")
	f.Close()
	if _, _, err := s.QueryHubInbox(hub, HubInboxQuery{}); err == nil {
		t.Fatal("a read of a log that does not parse succeeded")
	}
	for _, key := range []string{"k1", "k2", "absent"} {
		if _, _, err := s.HubInboxByKey(hub, key); err == nil {
			t.Errorf("a lookup of %s in a log that does not parse succeeded", key)
		}
	}
}
