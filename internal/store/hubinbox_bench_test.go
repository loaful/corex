package store

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// hubInboxHistories are the history sizes the Hub inbox benchmarks compare:
// a cost that grows with them is a rescan of history.
var hubInboxHistories = []int{100, 1000, 10000}

// writeLegacyHubInbox writes n entries to the inbox of hub the way an older
// corex left them: inbox.jsonl lines alone, every fourth entry kept before
// its delivery with a settled delivery sidecar. Entries rotate over epics
// Epics, each with a realistic body.
func writeLegacyHubInbox(tb testing.TB, s Store, hub string, n, epics int) {
	tb.Helper()
	base := s.P.hubInboxDir(hub)
	if err := os.MkdirAll(base, 0o700); err != nil {
		tb.Fatal(err)
	}
	body := strings.Repeat("a hand-back line of a realistic length. ", 12)
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	var b strings.Builder
	for i := 1; i <= n; i++ {
		x := HubInboxEntry{
			Schema: HubInboxSchema, Seq: int64(i), At: at.Add(time.Duration(i) * time.Second),
			Epic: fmt.Sprintf("session:e%d", i%epics), Kind: InboxAttention, Subject: "lead flag",
			Body: body, By: "claude-04", DedupeKey: fmt.Sprintf("bench:%d", i),
		}
		if i%4 == 0 {
			x.Kind, x.Delivery = InboxOperator, fmt.Sprintf("delivery-%d", i)
			if err := s.PutHubInboxDelivery(hub, x.Delivery, HubInboxDelivery{State: DeliveryDelivered, MsgID: fmt.Sprintf("msg-%d", i), Thread: "t"}); err != nil {
				tb.Fatal(err)
			}
		}
		line, err := json.Marshal(x)
		if err != nil {
			tb.Fatal(err)
		}
		b.Write(line)
		b.WriteByte('\n')
	}
	if err := os.WriteFile(filepath.Join(base, "inbox.jsonl"), []byte(b.String()), 0o600); err != nil {
		tb.Fatal(err)
	}
}

// readHubInboxSince is what `hub inbox --since` polls for: the entries
// after since.
func readHubInboxSince(s Store, hub string, since int64) ([]HubInboxEntry, error) {
	out, _, err := s.QueryHubInbox(hub, HubInboxQuery{Since: since})
	return out, err
}

// readHubInboxEpic is what a Stop hook or a watcher reads: one Epic's
// entries.
func readHubInboxEpic(s Store, hub, epic string) ([]HubInboxEntry, error) {
	out, _, err := s.QueryHubInbox(hub, HubInboxQuery{Epic: epic})
	return out, err
}

// BenchmarkHubInboxPollSince is `hub inbox --wait --since <latest>`'s
// 200 ms poll: nothing new.
func BenchmarkHubInboxPollSince(b *testing.B) {
	for _, n := range hubInboxHistories {
		b.Run(fmt.Sprintf("history=%d", n), func(b *testing.B) {
			s := Store{P: Paths{Home: b.TempDir()}}
			writeLegacyHubInbox(b, s, "/hub/bench", n, 50)
			// The first read after an upgrade may index the history once.
			if _, err := readHubInboxSince(s, "/hub/bench", int64(n)); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				got, err := readHubInboxSince(s, "/hub/bench", int64(n))
				if err != nil || len(got) != 0 {
					b.Fatalf("%d entries, %v", len(got), err)
				}
			}
		})
	}
}

// BenchmarkHubInboxEpic reads one Epic's entries among many Epics'.
func BenchmarkHubInboxEpic(b *testing.B) {
	for _, n := range hubInboxHistories {
		b.Run(fmt.Sprintf("history=%d", n), func(b *testing.B) {
			s := Store{P: Paths{Home: b.TempDir()}}
			epics := n / 10
			writeLegacyHubInbox(b, s, "/hub/bench", n, epics)
			if _, err := readHubInboxEpic(s, "/hub/bench", "session:e1"); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				got, err := readHubInboxEpic(s, "/hub/bench", "session:e1")
				if err != nil || len(got) != 10 {
					b.Fatalf("%d entries, %v", len(got), err)
				}
			}
		})
	}
}

// BenchmarkHubInboxAppend appends new entries after a long history.
func BenchmarkHubInboxAppend(b *testing.B) {
	for _, n := range hubInboxHistories {
		b.Run(fmt.Sprintf("history=%d", n), func(b *testing.B) {
			s := Store{P: Paths{Home: b.TempDir()}}
			writeLegacyHubInbox(b, s, "/hub/bench", n, 50)
			ctx, now := context.Background(), time.Now()
			// The first append after an upgrade may index the history once.
			if _, _, err := s.AppendHubInbox(ctx, "/hub/bench", HubInboxEntry{Epic: "session:e1", Kind: InboxAttention, By: "claude-04", DedupeKey: "bench:warm"}, now); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			i := 0
			for b.Loop() {
				i++
				if _, added, err := s.AppendHubInbox(ctx, "/hub/bench", HubInboxEntry{Epic: "session:e1", Kind: InboxAttention, By: "claude-04", DedupeKey: fmt.Sprint("bench:new:", i)}, now); err != nil || !added {
					b.Fatalf("append: %v %v", added, err)
				}
			}
		})
	}
}

// BenchmarkHubInboxFirstPage reads the first page of one entry (hub inbox
// --limit 1) and an entry by seq (a reply's target) and by dedupe key (an
// append's check) from the oldest history.
func BenchmarkHubInboxFirstPage(b *testing.B) {
	for _, n := range hubInboxHistories {
		b.Run(fmt.Sprintf("history=%d", n), func(b *testing.B) {
			s := Store{P: Paths{Home: b.TempDir()}}
			writeLegacyHubInbox(b, s, "/hub/bench", n, 50)
			if _, _, err := s.QueryHubInbox("/hub/bench", HubInboxQuery{}); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				got, trunc, err := s.QueryHubInbox("/hub/bench", HubInboxQuery{Limit: 1})
				if err != nil || len(got) != 1 || got[0].Seq != 1 || !trunc {
					b.Fatalf("%d entries, %v %v", len(got), trunc, err)
				}
				if x, ok, err := s.HubInboxBySeq("/hub/bench", 2); err != nil || !ok || x.Seq != 2 {
					b.Fatalf("by seq: %+v %v %v", x, ok, err)
				}
				if x, ok, err := s.HubInboxByKey("/hub/bench", "bench:2"); err != nil || !ok || x.Seq != 2 {
					b.Fatalf("by key: %+v %v %v", x, ok, err)
				}
			}
		})
	}
}
