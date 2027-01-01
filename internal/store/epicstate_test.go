package store

import (
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"hash/crc32"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/fsutil"
)

// stateTestStore is a store on a fresh state directory.
func stateTestStore(t *testing.T) (Store, string) {
	t.Helper()
	home := t.TempDir()
	return Store{P: Paths{Home: home}}, home
}

func mustCommit(t *testing.T, s Store, id string, at time.Time, fn func(*EpicState)) EpicState {
	t.Helper()
	st, err := s.CommitEpicState(context.Background(), id, at, func(st *EpicState) error {
		fn(st)
		return nil
	})
	if err != nil {
		t.Fatalf("commit %s: %v", id, err)
	}
	return st
}

// A state record is what its last commit left: a revision per commit that
// changed it, none for one that changed nothing, and what the commit wrote.
func TestEpicStateCommitsOncePerChange(t *testing.T) {
	s, _ := stateTestStore(t)
	ctx := context.Background()
	at := time.Date(2026, 12, 29, 9, 0, 0, 0, time.UTC)
	if st, ok, err := s.EpicStateOf("session:a"); err != nil || ok || st.StateSeq != 0 {
		t.Fatalf("a fresh Epic has a state: %+v %v %v", st, ok, err)
	}
	st := mustCommit(t, s, "session:a", at, func(st *EpicState) {
		st.Progress = &EpicProgress{Slices: []SliceProgress{{ID: "S1", Stage: StageReview}}, TotalSlices: 1, Revision: 1}
	})
	if st.StateSeq != 1 || st.Schema != EpicStateSchema || st.SessionID != "session:a" || !st.UpdatedAt.Equal(at) {
		t.Fatalf("first commit: %+v", st)
	}
	// The same state again is no commit: the revision stands.
	again := mustCommit(t, s, "session:a", at.Add(time.Minute), func(st *EpicState) {
		st.Progress.TotalSlices = 1
	})
	if again.StateSeq != 1 || !again.UpdatedAt.Equal(at) {
		t.Fatalf("an unchanged commit moved the revision: %+v", again)
	}
	// A change is a new revision, read back as written.
	st = mustCommit(t, s, "session:a", at.Add(2*time.Minute), func(st *EpicState) {
		st.Progress.Slices[0].Stage = StageDone
	})
	if st.StateSeq != 2 || st.Progress.Slices[0].Stage != StageDone {
		t.Fatalf("second commit: %+v", st)
	}
	read, ok, err := s.EpicStateOf("session:a")
	if err != nil || !ok || read.StateSeq != 2 || read.Progress.Slices[0].Stage != StageDone {
		t.Fatalf("read back: %+v %v %v", read, ok, err)
	}
	// A fn that fails writes nothing and keeps the revision before it.
	if _, err := s.CommitEpicState(ctx, "session:a", at, func(st *EpicState) error {
		st.Progress = nil
		return fmt.Errorf("no")
	}); err == nil {
		t.Fatal("a failing commit returned no error")
	}
	if read, _, _ := s.EpicStateOf("session:a"); read.StateSeq != 2 || read.Progress == nil {
		t.Fatalf("a failing commit wrote: %+v", read)
	}
	if all, err := s.EpicStates(); err != nil || len(all) != 1 || all[0].SessionID != "session:a" {
		t.Fatalf("every state: %+v %v", all, err)
	}
}

// A change committed with its facts reaches the journal of each Hub it names,
// once: a publish of what is already there appends nothing, the state's applied
// watermark says where each Hub is, and a change of an Epic of no Hub is only
// dropped from the outbox.
func TestEpicStatePublishesEachChangeToEveryHubOnce(t *testing.T) {
	s, _ := stateTestStore(t)
	ctx := context.Background()
	at := time.Date(2026, 12, 29, 9, 0, 0, 0, time.UTC)
	const hubA, hubB = "/hubs/alpha", "/hubs/billing"
	st := mustCommit(t, s, "session:a", at, func(st *EpicState) {
		st.Note(at, []string{hubB, hubA, hubB}, Change{Kind: JournalUpsert, Event: "opened"})
	})
	if len(st.PendingOutbox) != 1 || !slices.Equal(st.PendingOutbox[0].Targets, []string{hubA, hubB}) || st.OutboxSeq != 1 {
		t.Fatalf("outbox: %+v", st)
	}
	if n, err := s.PublishEpicState(ctx, "session:a"); err != nil || n != 2 {
		t.Fatalf("publish: %d %v", n, err)
	}
	for _, hub := range []string{hubA, hubB} {
		got, err := s.Journal(hub)
		if err != nil || len(got) != 1 || got[0].Seq != 1 || got[0].Session != "session:a" || got[0].OutSeq != 1 || got[0].Kind != JournalUpsert {
			t.Fatalf("journal of %s: %+v %v", hub, got, err)
		}
	}
	if n, err := s.PublishEpicState(ctx, "session:a"); err != nil || n != 0 {
		t.Fatalf("second publish appended: %d %v", n, err)
	}
	if read, _, _ := s.EpicStateOf("session:a"); len(read.PendingOutbox) != 0 || read.Applied[hubA] != 1 || read.Applied[hubB] != 1 {
		t.Fatalf("after publish: %+v", read)
	}
	// A second change, of an Epic of no Hub, never reaches a journal.
	st = mustCommit(t, s, "session:a", at.Add(time.Minute), func(st *EpicState) {
		st.Note(at.Add(time.Minute), nil, Change{Kind: JournalUpsert, Event: "proposed"})
	})
	if n, err := s.PublishEpicState(ctx, "session:a"); err != nil || n != 0 {
		t.Fatalf("publish of a change of no Hub: %d %v", n, err)
	}
	if read, _, _ := s.EpicStateOf("session:a"); len(read.PendingOutbox) != 0 || read.OutboxSeq != 2 || st.StateSeq != 2 {
		t.Fatalf("no-Hub change: %+v", read)
	}
	if got, _ := s.Journal(hubA); len(got) != 1 {
		t.Fatalf("a change of no Hub reached a journal: %+v", got)
	}
}

// A journal reads by cursor: the entries after it, the last cursor, at most
// the limit asked, and a gap for a cursor the journal cannot honour.
func TestJournalSincePagesByCursorAndNamesGaps(t *testing.T) {
	s, _ := stateTestStore(t)
	ctx := context.Background()
	at := time.Date(2026, 12, 29, 9, 0, 0, 0, time.UTC)
	const hub = "/hubs/alpha"
	for i := range 3 {
		mustCommit(t, s, "session:a", at.Add(time.Duration(i)*time.Minute), func(st *EpicState) {
			st.Note(at, []string{hub}, Change{Kind: JournalUpsert, Event: fmt.Sprintf("event-%d", i)})
		})
		if _, err := s.PublishEpicState(ctx, "session:a"); err != nil {
			t.Fatal(err)
		}
	}
	got, last, gap, err := s.JournalSince(hub, 0, 2)
	if err != nil || gap || len(got) != 2 || last != 3 || got[0].Seq != 1 || got[1].Seq != 2 {
		t.Fatalf("first page: %+v last %d gap %v %v", got, last, gap, err)
	}
	got, last, gap, err = s.JournalSince(hub, 2, 0)
	if err != nil || gap || len(got) != 1 || last != 3 || got[0].Seq != 3 || got[0].Event != "event-2" {
		t.Fatalf("second page: %+v last %d gap %v %v", got, last, gap, err)
	}
	if got, _, gap, _ := s.JournalSince(hub, 3, 0); len(got) != 0 || gap {
		t.Fatalf("a cursor at the end: %+v gap %v", got, gap)
	}
	if got, last, gap, _ := s.JournalSince(hub, 9, 0); !gap || len(got) != 0 || last != 3 {
		t.Fatalf("a cursor past the end: %+v last %d gap %v", got, last, gap)
	}
	if _, _, gap, _ := s.JournalSince("/hubs/never", 0, 0); gap {
		t.Fatal("an empty journal is a gap at cursor 0")
	}
	if _, _, gap, _ := s.JournalSince("/hubs/never", 1, 0); !gap {
		t.Fatal("a cursor in an empty journal is no gap")
	}
	// A journal that starts after the cursor cannot honour it.
	path := s.P.HubJournalPath("/hubs/billing")
	line, err := journalLine(JournalEntry{Schema: EpicStateSchema, Seq: 5, At: at, Session: "session:a", Rev: 1, OutSeq: 1, Kind: JournalUpsert})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, line, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, last, gap, _ := s.JournalSince("/hubs/billing", 2, 0); !gap || len(got) != 0 || last != 5 {
		t.Fatalf("a journal that starts after the cursor: %+v last %d gap %v", got, last, gap)
	}
}

// A journal line a dead writer left half written is not read, and the next
// append cuts it off: what is appended follows the last whole line, numbered
// after it.
func TestJournalCutsATornTail(t *testing.T) {
	s, _ := stateTestStore(t)
	ctx := context.Background()
	at := time.Date(2026, 12, 29, 9, 0, 0, 0, time.UTC)
	const hub = "/hubs/alpha"
	mustCommit(t, s, "session:a", at, func(st *EpicState) { st.Note(at, []string{hub}, Change{Kind: JournalUpsert, Event: "one"}) })
	if _, err := s.PublishEpicState(ctx, "session:a"); err != nil {
		t.Fatal(err)
	}
	path := s.P.HubJournalPath(hub)
	whole, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// A second line, cut part way: its length, checksum, and but half its JSON.
	statePath := s.P.StatePath("session:b")
	mustCommit(t, s, "session:b", at, func(st *EpicState) { st.Note(at, []string{hub}, Change{Kind: JournalUpsert, Event: "two"}) })
	before, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.PublishEpicState(ctx, "session:b"); err != nil {
		t.Fatal(err)
	}
	both, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	torn := both[:len(whole)+(len(both)-len(whole))/2]
	if err := os.WriteFile(path, torn, 0o600); err != nil {
		t.Fatal(err)
	}
	// The crash landed after the journal line and before the watermark: the
	// state still has the change pending.
	if err := os.WriteFile(statePath, before, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Journal(hub); err != nil || len(got) != 1 || got[0].Session != "session:a" {
		t.Fatalf("a torn line was read: %+v %v", got, err)
	}
	// The next publish cuts the torn tail off and appends the change once,
	// after the whole line.
	if n, err := s.PublishEpicState(ctx, "session:b"); err != nil || n != 1 {
		t.Fatalf("publish after a torn tail: %d %v", n, err)
	}
	got, err := s.Journal(hub)
	if err != nil || len(got) != 2 || got[1].Seq != 2 || got[1].Session != "session:b" {
		t.Fatalf("journal after the cut: %+v %v", got, err)
	}
}

// copyTree copies every file under src into dst, keeping the paths.
func copyTree(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		out := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(out, 0o700)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(out), 0o700); err != nil {
			return err
		}
		return os.WriteFile(out, b, 0o600)
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Changes committed to an Epic's state outbox reach each of its Hubs' journals
// once and only once, through a crash at every durable write there is: a
// commit of the state, the append of a journal line, and the commit that
// advances the applied watermark. Recovered from any of them, each journal
// holds every change committed up to the crash, in order, nothing twice and
// nothing missing; the state's outbox is empty; and its applied watermark and
// its outbox sequence say the same as the journal read from zero.
func TestEpicStateCrashAtEveryBoundary(t *testing.T) {
	ctx := context.Background()
	at := time.Date(2026, 12, 29, 9, 0, 0, 0, time.UTC)
	const session = "session:crash"
	hubs := []string{"/hubs/alpha", "/hubs/billing"}
	// What the run commits: one change per step, each naming both Hubs, and
	// one that names none (it reaches no journal).
	changes := []Change{
		{Kind: JournalUpsert, Event: "opened", Opened: []string{"i1"}},
		{Kind: JournalUpsert, Event: "resolved", Resolved: []Resolution{{ID: "i1", Reason: "answered"}}, Opened: []string{"i2"}},
		{Kind: JournalUpsert, Event: "no_hub"},
		{Kind: JournalRemove, Event: "closed"},
	}
	targets := [][]string{hubs, hubs, nil, hubs}
	// The whole run, with a snapshot of the state directory taken after every
	// durable write it makes: each one is a place a crash could land.
	type crashed struct {
		home  string
		point string
	}
	var shots []crashed
	home := t.TempDir()
	stateSync = func(point string) {
		dst := filepath.Join(t.TempDir(), "state")
		copyTree(t, home, dst)
		shots = append(shots, crashed{home: dst, point: fmt.Sprintf("%02d:%s", len(shots), point)})
	}
	s := Store{P: Paths{Home: home}}
	for i, c := range changes {
		mustCommit(t, s, session, at.Add(time.Duration(i)*time.Minute), func(st *EpicState) {
			st.Note(at, targets[i], c)
		})
		if _, err := s.PublishEpicState(ctx, session); err != nil {
			stateSync = nil
			t.Fatal(err)
		}
	}
	stateSync = nil
	// Every durable boundary the run crossed was crashed at once, by name:
	// each change's commit, its journal write before and after the flush, and
	// the commit that acknowledges it. A boundary that leaves no snapshot
	// would leave a place a crash could land untested.
	count := map[string]int{}
	for _, shot := range shots {
		_, point, _ := strings.Cut(shot.point, ":")
		count[point]++
	}
	if got := count["commit:"+session]; got != len(changes) {
		t.Fatalf("%d commit snapshots, want one per change (%d)", got, len(changes))
	}
	if got := count["applied:"+session]; got != len(changes) {
		t.Fatalf("%d acknowledgement snapshots, want one per publish (%d)", got, len(changes))
	}
	for i := range changes {
		for _, hub := range hubs {
			if !slices.Contains(targets[i], hub) {
				continue
			}
			// The journal's cursor counts only the changes of the Hub.
			var cursor int
			for j := range i + 1 {
				if slices.Contains(targets[j], hub) {
					cursor++
				}
			}
			for _, kind := range []string{"journal-written", "journal"} {
				p := fmt.Sprintf("%s:%s:%d", kind, hub, cursor)
				if count[p] == 0 {
					t.Fatalf("the boundary %q of change %d left no snapshot (seen: %v)", p, i+1, slices.Sorted(maps.Keys(count)))
				}
			}
		}
	}
	for _, shot := range shots {
		t.Run(shot.point, func(t *testing.T) {
			s := Store{P: Paths{Home: shot.home}}
			// Recovery: publish what the crash left pending, and nothing else.
			if _, err := s.PublishEpicState(ctx, session); err != nil {
				t.Fatalf("recover: %v", err)
			}
			if n, err := s.PublishEpicState(ctx, session); err != nil || n != 0 {
				t.Errorf("a second recovery appended %d (%v)", n, err)
			}
			st, ok, err := s.EpicStateOf(session)
			if err != nil || !ok {
				t.Fatalf("the state after recovery: %v", err)
			}
			if len(st.PendingOutbox) != 0 {
				t.Errorf("the outbox is not empty after recovery: %+v", st.PendingOutbox)
			}
			for _, hub := range hubs {
				// The changes committed up to the crash that name this Hub.
				var want []OutboxEntry
				for i, c := range changes {
					if !slices.Contains(targets[i], hub) || int64(i+1) > st.OutboxSeq {
						continue
					}
					want = append(want, OutboxEntry{Seq: int64(i + 1), Kind: c.Kind, Event: c.Event, Opened: c.Opened, Resolved: c.Resolved})
				}
				got, last, gap, err := s.JournalSince(hub, 0, 0)
				if err != nil || gap {
					t.Fatalf("journal of %s: %v gap %v", hub, err, gap)
				}
				if int64(len(got)) != last {
					t.Errorf("%s: %d entries, last cursor %d", hub, len(got), last)
				}
				if len(got) != len(want) {
					t.Fatalf("%s: changes %d (%+v), want %d (%+v)", hub, len(got), got, len(want), want)
				}
				for i, x := range got {
					if x.Seq != int64(i+1) || x.Session != session || x.OutSeq != want[i].Seq || x.Kind != want[i].Kind || x.Event != want[i].Event ||
						!slices.Equal(x.Opened, want[i].Opened) || !sameResolutions(x.Resolved, want[i].Resolved) {
						t.Errorf("%s: change %d is %+v, want %+v", hub, i, x, want[i])
					}
				}
				var wantApplied int64
				if len(want) > 0 {
					wantApplied = want[len(want)-1].Seq
				}
				if st.Applied[hub] != wantApplied {
					t.Errorf("%s: applied watermark %d, want %d", hub, st.Applied[hub], wantApplied)
				}
			}
			// Publishing again is a no-op: every change reached every target once.
			if n, err := s.PublishEpicState(ctx, session); err != nil || n != 0 {
				t.Errorf("publish after a clean recovery appended %d (%v)", n, err)
			}
		})
	}
}

// sameResolutions reports whether a and b name the same interventions with
// the same reasons.
func sameResolutions(a, b []Resolution) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ID != b[i].ID || a[i].Reason != b[i].Reason {
			return false
		}
	}
	return true
}

// writeJournal puts raw bytes where the journal of hub is.
func writeJournal(t *testing.T, s Store, hub string, b []byte) string {
	t.Helper()
	path := s.P.HubJournalPath(hub)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// frame is a journal line as a writer of schema would write it.
func frame(t *testing.T, schema int, seq int64, session string) []byte {
	t.Helper()
	line, err := journalLine(JournalEntry{Schema: schema, Seq: seq, At: time.Date(2026, 12, 29, 9, 0, 0, 0, time.UTC), Session: session, Rev: 1, OutSeq: seq, Kind: JournalUpsert, Event: "e"})
	if err != nil {
		t.Fatal(err)
	}
	return line
}

// A journal that a writer of another schema or with a damaged line left is
// read no further and is an error: neither a reader nor a publisher treats a
// complete line it cannot trust as a torn tail, and nothing is truncated or
// written over it.
func TestJournalRefusesAWholeLineItCannotTrust(t *testing.T) {
	ctx := context.Background()
	at := time.Date(2026, 12, 29, 9, 0, 0, 0, time.UTC)
	s, _ := stateTestStore(t)
	const hub = "/hubs/alpha"
	good := frame(t, EpicStateSchema, 1, "session:a")
	cases := map[string][]byte{
		"a later schema":   append(append([]byte{}, good...), append(frame(t, 2, 2, "session:b"), frame(t, EpicStateSchema, 3, "session:c")...)...),
		"a bad checksum":   append(append([]byte{}, good...), []byte("57 deadbeef {\"schema\":1}\n")...),
		"a wrong length":   append(append([]byte{}, good...), []byte("999 00000000 {\"schema\":1}\n")...),
		"a missing header": append(append([]byte{}, good...), []byte("not a journal line\n")...),
		"a huge length":    []byte("9223372036854775807 deadbeef {\"schema\":1}\n"),
	}
	for name, b := range cases {
		t.Run(name, func(t *testing.T) {
			path := writeJournal(t, s, hub, b)
			if _, err := s.Journal(hub); err == nil {
				t.Fatal("the journal was read past a line it cannot trust")
			}
			// A publisher fails on it too: it appends nothing, and it leaves
			// the journal's bytes as they were.
			session := "session:new-" + strings.ReplaceAll(name, " ", "-")
			mustCommit(t, s, session, at, func(st *EpicState) {
				st.Note(at, []string{hub}, Change{Kind: JournalUpsert, Event: "new"})
			})
			if n, err := s.PublishEpicState(ctx, session); err == nil || n != 0 {
				t.Fatalf("publish over an untrusted journal: %d %v", n, err)
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if string(after) != string(b) {
				t.Fatalf("the journal was rewritten:\n%q\nwant\n%q", after, b)
			}
			if st, _, _ := s.EpicStateOf(session); len(st.PendingOutbox) != 1 || st.Applied[hub] != 0 {
				t.Fatalf("an unpublishable change was acknowledged: %+v", st)
			}
		})
	}
}

// A change whose journal line would not fit JournalMaxLine is refused when it
// is committed, so it can never sit in the outbox blocking every later change
// of the Epic: the state it would have changed stays as it was, and the next
// small change publishes.
func TestEpicStateRefusesAChangeThatCannotBePublished(t *testing.T) {
	s, _ := stateTestStore(t)
	ctx := context.Background()
	at := time.Date(2026, 12, 29, 9, 0, 0, 0, time.UTC)
	const session, hubA, hubB = "session:big", "/hubs/alpha", "/hubs/billing"
	mustCommit(t, s, session, at, func(st *EpicState) {
		st.Note(at, []string{hubA}, Change{Kind: JournalUpsert, Event: "small"})
	})
	if _, err := s.CommitEpicState(ctx, session, at, func(st *EpicState) error {
		st.Note(at, []string{hubB}, Change{Kind: JournalUpsert, Event: strings.Repeat("x", JournalMaxLine)})
		return nil
	}); err == nil {
		t.Fatal("an over-long change was committed")
	}
	st, ok, err := s.EpicStateOf(session)
	if err != nil || !ok || st.StateSeq != 1 || st.OutboxSeq != 1 || len(st.PendingOutbox) != 1 {
		t.Fatalf("the refused commit changed the state: %+v %v %v", st, ok, err)
	}
	if _, err := s.CommitEpicState(ctx, session, at.Add(time.Minute), func(st *EpicState) error {
		st.Note(at.Add(time.Minute), []string{hubB}, Change{Kind: JournalUpsert, Event: "small"})
		return nil
	}); err != nil {
		t.Fatalf("a small change after the refused one: %v", err)
	}
	if n, err := s.PublishEpicState(ctx, session); err != nil || n != 2 {
		t.Fatalf("publish after a refused change: %d %v", n, err)
	}
	for _, hub := range []string{hubA, hubB} {
		if got, err := s.Journal(hub); err != nil || len(got) != 1 {
			t.Fatalf("journal of %s: %+v %v", hub, got, err)
		}
	}
}

// A journal with a hole between its lines, or one that starts after the
// cursor asked for, is a gap: the changes a reader asks for must be the very
// next ones, never a later entry with the ones before it quietly missing.
func TestJournalSinceNamesAHoleAsAGap(t *testing.T) {
	s, _ := stateTestStore(t)
	const hub = "/hubs/alpha"
	writeJournal(t, s, hub, append(frame(t, EpicStateSchema, 1, "session:a"), frame(t, EpicStateSchema, 3, "session:b")...))
	if got, last, gap, err := s.JournalSince(hub, 0, 0); err != nil || !gap || len(got) != 0 || last != 3 {
		t.Fatalf("from 0 over a hole: %+v last %d gap %v %v", got, last, gap, err)
	}
	if got, _, gap, err := s.JournalSince(hub, 1, 0); err != nil || !gap || len(got) != 0 {
		t.Fatalf("from 1 to the hole: %+v gap %v %v", got, gap, err)
	}
	// The page before the hole is servable: the hole is named when it is met.
	if got, _, gap, err := s.JournalSince(hub, 0, 1); err != nil || gap || len(got) != 1 || got[0].Seq != 1 {
		t.Fatalf("the page before the hole: %+v gap %v %v", got, gap, err)
	}
	writeJournal(t, s, hub, frame(t, EpicStateSchema, 5, "session:a"))
	if _, _, gap, _ := s.JournalSince(hub, 0, 0); !gap {
		t.Fatal("a journal that starts at 5 served a reader at 0")
	}
	if _, _, gap, _ := s.JournalSince(hub, 4, 0); gap {
		t.Fatal("a cursor just before a journal that starts at 5 is a gap")
	}
	// A cursor at the largest number there is is served, not overflowed.
	big, err := journalLine(JournalEntry{Schema: EpicStateSchema, Seq: 1<<63 - 1, At: time.Date(2026, 12, 29, 9, 0, 0, 0, time.UTC), Session: "session:a", Rev: 1, OutSeq: 1, Kind: JournalUpsert})
	if err != nil {
		t.Fatal(err)
	}
	writeJournal(t, s, hub, big)
	_, last, _, err := s.JournalSince(hub, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got, at, gap, err := s.JournalSince(hub, last, 0); err != nil || gap || len(got) != 0 || at != last {
		t.Fatalf("at the last cursor: %+v last %d want %d gap %v %v", got, at, last, gap, err)
	}
}

// What a later corex adds inside an intervention's audience, a pending change,
// or a resolution is kept when this corex rewrites the state record: a commit
// that changes something else, and the publish that drops the change once its
// Hub has it.
func TestEpicStateKeepsWhatALaterCorexWrote(t *testing.T) {
	s, _ := stateTestStore(t)
	ctx := context.Background()
	at := time.Date(2026, 12, 29, 9, 0, 0, 0, time.UTC)
	const session, hub = "session:a", "/hubs/alpha"
	mustCommit(t, s, session, at, func(st *EpicState) {
		st.Interventions = []Intervention{{ID: "i1", Kind: InterventionLeadQuestion, Severity: SeverityActionRequired, Status: InterventionOpen,
			Audience: InterventionAudience{Tier: TierHumanOnly}, OpenedAt: at}}
		st.Note(at, []string{hub}, Change{Kind: JournalUpsert, Event: "opened",
			Opened: []string{"i1"}, Resolved: []Resolution{{ID: "i0", Reason: "answered"}}})
	})
	// A later corex writes a member into each of the three nested records.
	path := s.P.StatePath(session)
	doc := docAt(t, path)
	doc["interventions"].([]any)[0].(map[string]any)["audience"].(map[string]any)["later"] = "audience"
	entry := doc["pending_outbox"].([]any)[0].(map[string]any)
	entry["later"] = "change"
	entry["resolved"].([]any)[0].(map[string]any)["later"] = "resolved"
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	mustCommit(t, s, session, at.Add(time.Minute), func(st *EpicState) {
		st.Progress = &EpicProgress{TotalSlices: 1, Revision: 1}
	})
	doc = docAt(t, path)
	if doc["interventions"].([]any)[0].(map[string]any)["audience"].(map[string]any)["later"] != "audience" ||
		doc["pending_outbox"].([]any)[0].(map[string]any)["later"] != "change" ||
		doc["pending_outbox"].([]any)[0].(map[string]any)["resolved"].([]any)[0].(map[string]any)["later"] != "resolved" {
		t.Fatalf("a commit lost what a later corex wrote: %v", doc)
	}
	if _, err := s.PublishEpicState(ctx, session); err != nil {
		t.Fatal(err)
	}
	doc = docAt(t, path)
	if doc["interventions"].([]any)[0].(map[string]any)["audience"].(map[string]any)["later"] != "audience" {
		t.Fatalf("a publish lost what a later corex wrote: %v", doc)
	}
	if got, err := s.Journal(hub); err != nil || len(got) != 1 || len(got[0].Resolved) != 1 {
		t.Fatalf("journal: %+v %v", got, err)
	}
}

// rawFrame is a journal line as a writer builds it, without the writer's size
// limit: the length, the checksum, the JSON, and the newline.
func rawFrame(t *testing.T, e JournalEntry) []byte {
	t.Helper()
	payload, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	line := fmt.Appendf(nil, "%d %08x ", len(payload), crc32.ChecksumIEEE(payload))
	line = append(line, payload...)
	return append(line, '\n')
}

// A journal bounds a line by the whole frame, newline included, as its writer
// does; and a cursor that does not strictly increase is a line no reader can
// trust, never a change skipped or a second change under the same cursor.
func TestJournalBoundsAndCursorOrder(t *testing.T) {
	s, _ := stateTestStore(t)
	const hub = "/hubs/alpha"
	at := time.Date(2026, 12, 29, 9, 0, 0, 0, time.UTC)
	// A duplicate cursor inside the range read, and a cursor that goes back.
	writeJournal(t, s, hub, append(append(frame(t, EpicStateSchema, 1, "session:a"), frame(t, EpicStateSchema, 1, "session:b")...), frame(t, EpicStateSchema, 2, "session:c")...))
	if got, err := s.Journal(hub); err == nil || len(got) != 0 {
		t.Fatalf("a journal with a duplicate cursor was read: %+v %v", got, err)
	}
	writeJournal(t, s, hub, append(frame(t, EpicStateSchema, 2, "session:a"), frame(t, EpicStateSchema, 1, "session:b")...))
	if _, err := s.Journal(hub); err == nil {
		t.Fatal("a journal whose cursor went back was read")
	}
	// A journal read whole still shows a hole to a reader that resumes from a
	// cursor: it is an error only when a line cannot be trusted, not when
	// cursors skip a number.
	writeJournal(t, s, hub, append(frame(t, EpicStateSchema, 1, "session:a"), frame(t, EpicStateSchema, 3, "session:b")...))
	if got, err := s.Journal(hub); err != nil || len(got) != 2 || got[0].Seq != 1 || got[1].Seq != 3 {
		t.Fatalf("Journal over a hole: %+v %v", got, err)
	}
	if _, _, gap, err := s.JournalSince(hub, 0, 0); err != nil || !gap {
		t.Fatalf("a cursor before a hole: gap %v %v", gap, err)
	}
	// A frame of exactly JournalMaxLine bytes is read; one byte more is a line
	// this corex does not read.
	line := func(total int) []byte {
		e := JournalEntry{Schema: EpicStateSchema, Seq: 1, At: at, Session: "session:a", Rev: 1, OutSeq: 1, Kind: JournalUpsert}
		n := total - len(rawFrame(t, e))
		for range 8 {
			e.Event = strings.Repeat("x", n)
			f := rawFrame(t, e)
			if len(f) == total {
				return f
			}
			n += total - len(f)
		}
		t.Fatalf("no frame of exactly %d bytes", total)
		return nil
	}
	writeJournal(t, s, hub, line(JournalMaxLine))
	if got, err := s.Journal(hub); err != nil || len(got) != 1 || len(got[0].Event) == 0 {
		t.Fatalf("a frame of exactly the limit: %d entries %v", len(got), err)
	}
	writeJournal(t, s, hub, line(JournalMaxLine+1))
	if _, err := s.Journal(hub); err == nil {
		t.Fatal("a frame past the limit was read")
	}
	// Journal reads what a journal holds however its cursors begin.
	writeJournal(t, s, hub, frame(t, EpicStateSchema, 5, "session:a"))
	if got, err := s.Journal(hub); err != nil || len(got) != 1 || got[0].Seq != 5 {
		t.Fatalf("Journal over a journal that starts at 5: %+v %v", got, err)
	}
}

// A publish whose journal flush fails leaves its change pending and does not
// acknowledge it: the outbox still holds the change and the applied watermark
// stands. Once the flush works again the retry flushes the frame it finds
// already written and acknowledges it once.
func TestAPublishWhoseFlushFailsKeepsItsChangePending(t *testing.T) {
	s, _ := stateTestStore(t)
	ctx := context.Background()
	at := time.Date(2026, 12, 29, 9, 0, 0, 0, time.UTC)
	const session, hub = "session:a", "/hubs/alpha"
	mustCommit(t, s, session, at, func(st *EpicState) {
		st.Note(at, []string{hub}, Change{Kind: JournalUpsert, Event: "opened"})
	})
	flushJournal = func(*os.File) error { return fmt.Errorf("the disk says no") }
	defer func() { flushJournal = fsutil.Sync }()
	if n, err := s.PublishEpicState(ctx, session); err == nil || n != 0 {
		t.Fatalf("a publish whose flush failed: %d %v", n, err)
	}
	if st, _, _ := s.EpicStateOf(session); len(st.PendingOutbox) != 1 || st.Applied[hub] != 0 {
		t.Fatalf("a failed flush acknowledged the change: %+v", st)
	}
	// The frame is on disk but unacknowledged; the retry finds it, flushes it,
	// and acknowledges only then, appending nothing.
	if got, err := s.Journal(hub); err != nil || len(got) != 1 {
		t.Fatalf("the journal of a failed flush: %+v %v", got, err)
	}
	// A retry while the flush still fails leaves the change pending too: it
	// finds the frame written and flushes it before it may acknowledge it.
	if n, err := s.PublishEpicState(ctx, session); err == nil || n != 0 {
		t.Fatalf("a retry whose flush still failed: %d %v", n, err)
	}
	if st, _, _ := s.EpicStateOf(session); len(st.PendingOutbox) != 1 || st.Applied[hub] != 0 {
		t.Fatalf("a retry whose flush failed acknowledged the change: %+v", st)
	}
	flushJournal = func(f *os.File) error {
		if _, err := f.Stat(); err != nil {
			return err
		}
		return fsutil.Sync(f)
	}
	if n, err := s.PublishEpicState(ctx, session); err != nil || n != 0 {
		t.Fatalf("the retry over an unflushed frame: %d %v", n, err)
	}
	if st, _, _ := s.EpicStateOf(session); len(st.PendingOutbox) != 0 || st.Applied[hub] != 1 {
		t.Fatalf("the retry did not acknowledge: %+v", st)
	}
	if got, err := s.Journal(hub); err != nil || len(got) != 1 {
		t.Fatalf("the journal after the retry: %+v %v", got, err)
	}
}

// A change a later corex wrote members into publishes them in the journal's
// own namespace for them (Extras), so a member named like a journal field
// cannot stand where the journal's identity is, and a change too large once
// its extensions are carried is refused at commit as any other is.
func TestPublishKeepsChangeExtensionsInTheirOwnNamespace(t *testing.T) {
	s, _ := stateTestStore(t)
	ctx := context.Background()
	at := time.Date(2026, 12, 29, 9, 0, 0, 0, time.UTC)
	const session, hub = "session:a", "/hubs/alpha"
	mustCommit(t, s, session, at, func(st *EpicState) {
		st.Note(at, []string{hub}, Change{Kind: JournalUpsert, Event: "opened"})
	})
	path := s.P.StatePath(session)
	doc := docAt(t, path)
	entry := doc["pending_outbox"].([]any)[0].(map[string]any)
	entry["later"] = map[string]any{"why": "a member a later corex wrote"}
	entry["session"] = "future-session-metadata"
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PublishEpicState(ctx, session); err != nil {
		t.Fatal(err)
	}
	got, err := s.Journal(hub)
	if err != nil || len(got) != 1 {
		t.Fatalf("journal: %+v %v", got, err)
	}
	if got[0].Session != session || got[0].OutSeq != 1 || got[0].Event != "opened" {
		t.Fatalf("a member named like a journal field took the journal's identity: %+v", got[0])
	}
	for _, want := range []string{"a member a later corex wrote", "future-session-metadata"} {
		if !strings.Contains(string(got[0].Extras), want) {
			t.Errorf("the journal's extras lost %q: %s", want, got[0].Extras)
		}
	}
	// A change whose extensions push its journal line past the limit is
	// refused at commit, as one whose fields do.
	const big = "session:big"
	if _, err := s.CommitEpicState(ctx, big, at, func(st *EpicState) error {
		st.Note(at, []string{hub}, Change{Kind: JournalUpsert, Event: "small"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	bigPath := s.P.StatePath(big)
	doc = docAt(t, bigPath)
	doc["pending_outbox"].([]any)[0].(map[string]any)["later"] = strings.Repeat("x", JournalMaxLine)
	b, err = json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bigPath, b, 0o600); err != nil {
		t.Fatal(err)
	}
	// Read back with the extensions, then any commit that changes something
	// else is refused while they stay in the outbox.
	if _, err := s.CommitEpicState(ctx, big, at.Add(time.Minute), func(st *EpicState) error {
		st.Progress = &EpicProgress{TotalSlices: 1, Revision: 1}
		return nil
	}); err == nil {
		t.Fatal("a change whose extensions make its journal line too long was committed")
	}
	if st, _, _ := s.EpicStateOf(big); st.StateSeq != 1 || st.Progress != nil {
		t.Fatalf("the refused commit changed the state: %+v", st)
	}
}

// A journal whose last cursor is taken refuses a change and keeps it pending
// instead of writing a frame no reader can trust.
func TestPublishRefusesACursorPastTheLast(t *testing.T) {
	s, _ := stateTestStore(t)
	ctx := context.Background()
	at := time.Date(2026, 12, 29, 9, 0, 0, 0, time.UTC)
	const hub = "/hubs/alpha"
	big, err := journalLine(JournalEntry{Schema: EpicStateSchema, Seq: 1<<63 - 1, At: at, Session: "session:other", Rev: 1, OutSeq: 1, Kind: JournalUpsert})
	if err != nil {
		t.Fatal(err)
	}
	writeJournal(t, s, hub, big)
	mustCommit(t, s, "session:b", at, func(st *EpicState) {
		st.Note(at, []string{hub}, Change{Kind: JournalUpsert, Event: "closed"})
	})
	if n, err := s.PublishEpicState(ctx, "session:b"); err == nil || n != 0 {
		t.Fatalf("a publish past the last cursor: %d %v", n, err)
	}
	if st, _, _ := s.EpicStateOf("session:b"); len(st.PendingOutbox) != 1 || st.Applied[hub] != 0 {
		t.Fatalf("a change past the last cursor was acknowledged: %+v", st)
	}
}

// An intervention is of one or more sources: Hub, inbox store, and seq.
// Every part counts; a source's Key names it in an occurrence id, the same for
// the same entry and another one for any other; and an intervention with no
// source (an amendment's, a hand-back's) has none to match.
func TestAnInterventionIsOfOneInboxEntry(t *testing.T) {
	s, _ := stateTestStore(t)
	at := time.Date(2026, 12, 29, 9, 0, 0, 0, time.UTC)
	const hubA, hubB = "/hubs/alpha", "/hubs/billing"
	src := InterventionSource{Hub: hubA, StoreID: "store-one", Seq: 1}
	if _, err := s.CommitEpicState(context.Background(), "session:a", at, func(st *EpicState) error {
		st.Interventions = append(st.Interventions,
			Intervention{ID: "lead_question:" + src.Key(), Kind: InterventionLeadQuestion, Status: InterventionOpen, OpenedAt: at, Sources: []InterventionSource{src}},
			Intervention{ID: "hand_back:1", Kind: InterventionHandBack, Status: InterventionOpen, OpenedAt: at, HandBackSeq: 1})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	read, ok, err := s.EpicStateOf("session:a")
	if err != nil || !ok || len(read.Interventions) != 2 {
		t.Fatalf("read back: %+v %v %v", read, ok, err)
	}
	q, hb := read.Interventions[0], read.Interventions[1]
	if !q.HasSource(hubA, "store-one", 1) || len(q.Sources) != 1 || !q.Sources[0].Is(hubA, "store-one", 1) {
		t.Errorf("its own source did not match: %+v", q.Sources)
	}
	for _, tc := range []struct {
		what, hub, store string
		seq              int64
	}{
		{"another Hub", hubB, "store-one", 1},
		{"another store", hubA, "store-two", 1},
		{"another seq", hubA, "store-one", 2},
	} {
		if q.HasSource(tc.hub, tc.store, tc.seq) {
			t.Errorf("matched %s: %s %s %d", tc.what, tc.hub, tc.store, tc.seq)
		}
	}
	if hb.HasSource(hubA, "store-one", 0) || hb.HasSource("", "", 1) {
		t.Errorf("an intervention with no source matched one: %+v", hb.Sources)
	}
	// A source's key names it: the same parts, the same key; any part
	// changed, another.
	if src.Key() != (InterventionSource{Hub: hubA, StoreID: "store-one", Seq: 1}).Key() {
		t.Errorf("one source, two keys")
	}
	for _, other := range []InterventionSource{
		{Hub: hubB, StoreID: "store-one", Seq: 1}, {Hub: hubA, StoreID: "store-two", Seq: 1}, {Hub: hubA, StoreID: "store-one", Seq: 2},
	} {
		if other.Key() == src.Key() {
			t.Errorf("%+v shares a key with %+v", other, src)
		}
	}
}

// A change's updated and escalated ids reach the journal with it: what an
// Epic's journal says of an intervention is what its state shows.
func TestAChangeCarriesWhatItChanged(t *testing.T) {
	s, _ := stateTestStore(t)
	ctx := context.Background()
	at := time.Date(2026, 12, 29, 9, 0, 0, 0, time.UTC)
	const hub = "/hubs/alpha"
	if _, err := s.CommitEpicState(ctx, "session:a", at, func(st *EpicState) error {
		st.Interventions = append(st.Interventions, Intervention{ID: "standstill:1", Kind: InterventionStandstill, Status: InterventionOpen, OpenedAt: at})
		st.Note(at, []string{hub}, Change{Kind: JournalUpsert, Event: "intervention_routed", Updated: []string{"standstill:1"}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	after, err := s.CommitEpicState(ctx, "session:a", at.Add(time.Minute), func(st *EpicState) error {
		st.Interventions[0].Audience.EscalatedToHuman = true
		st.Note(at.Add(time.Minute), []string{hub}, Change{Kind: JournalUpsert, Event: "intervention_escalated",
			Escalated: []string{"standstill:1"}, Updated: []string{"standstill:1"}})
		return nil
	})
	if err != nil || after.OutboxSeq != 2 {
		t.Fatalf("the commits: %+v %v", after, err)
	}
	if _, err := s.PublishEpicState(ctx, "session:a"); err != nil {
		t.Fatal(err)
	}
	entries, last, gap, err := s.JournalSince(hub, 0, 0)
	if err != nil || gap || last != 2 || len(entries) != 2 {
		t.Fatalf("the journal: %+v %d %v %v", entries, last, gap, err)
	}
	if entries[0].Event != "intervention_routed" || !slices.Equal(entries[0].Updated, []string{"standstill:1"}) || entries[0].Escalated != nil {
		t.Errorf("the routed change: %+v", entries[0])
	}
	if entries[1].Event != "intervention_escalated" || !slices.Equal(entries[1].Escalated, []string{"standstill:1"}) ||
		!slices.Equal(entries[1].Updated, []string{"standstill:1"}) || entries[1].Rev != after.StateSeq {
		t.Errorf("the escalated change: %+v", entries[1])
	}
}

// The answer a reply took for an intervention, with the fence it was taken
// under, is kept with the intervention and read back whole, and the members
// of it and of its fence this corex does not know return to the next writer.
func TestAnInterventionKeepsTheAnswerThatAnsweredIt(t *testing.T) {
	s, _ := stateTestStore(t)
	at := time.Date(2026, 12, 29, 9, 0, 0, 0, time.UTC)
	stop := EpicStop{SessionID: "session:a", By: "claude-02", At: at.Add(-time.Minute)}
	if _, err := s.CommitEpicState(context.Background(), "session:a", at, func(st *EpicState) error {
		st.Interventions = append(st.Interventions, Intervention{ID: "lead_question:x", Kind: InterventionLeadQuestion, Status: InterventionOpen, OpenedAt: at,
			Answer: &InterventionAnswer{Op: "card-1", Hub: "/hub", Request: "digest-1", At: at,
				Fence:   &AnswerFence{Stopped: true, Against: &stop, Unknown: jsontext.Value(`{"fence_later":1}`)},
				Unknown: jsontext.Value(`{"later":true}`)}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	read, ok, err := s.EpicStateOf("session:a")
	if err != nil || !ok || len(read.Interventions) != 1 || read.Interventions[0].Answer == nil {
		t.Fatalf("read back: %+v %v %v", read, ok, err)
	}
	a := read.Interventions[0].Answer
	if a.Op != "card-1" || a.Hub != "/hub" || a.Request != "digest-1" || !a.At.Equal(at) || !strings.Contains(string(a.Unknown), `"later":true`) {
		t.Fatalf("the answer: %+v %q", a, a.Unknown)
	}
	if a.Fence == nil || !a.Fence.Stopped || a.Fence.Against == nil || !a.Fence.Against.Same(stop) || !strings.Contains(string(a.Fence.Unknown), `"fence_later":1`) {
		t.Fatalf("the fence: %+v", a.Fence)
	}
	if _, err := s.CommitEpicState(context.Background(), "session:a", at.Add(time.Minute), func(st *EpicState) error {
		st.Interventions[0].Answer.Op = "card-2"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(s.P.StatePath("session:a"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"later":true`) || !strings.Contains(string(b), `"fence_later":1`) {
		t.Errorf("an unknown member was lost on the next write: %s", b)
	}
}

// A refusal kept for an operation refused as stale is part of the
// intervention, read back whole, with the members this corex does not know.
func TestAnInterventionKeepsTheRefusalOfAStaleOperation(t *testing.T) {
	s, _ := stateTestStore(t)
	at := time.Date(2026, 12, 29, 9, 0, 0, 0, time.UTC)
	if _, err := s.CommitEpicState(context.Background(), "session:a", at, func(st *EpicState) error {
		st.Interventions = append(st.Interventions, Intervention{ID: "lead_question:x", Kind: InterventionLeadQuestion, Status: InterventionOpen, OpenedAt: at,
			Refused: []InterventionRefusal{{Op: "card-1", Hub: "/hub", Request: "digest-1", At: at, Unknown: jsontext.Value(`{"refused_later":true}`)}}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	read, ok, err := s.EpicStateOf("session:a")
	if err != nil || !ok || len(read.Interventions) != 1 || len(read.Interventions[0].Refused) != 1 {
		t.Fatalf("read back: %+v %v %v", read, ok, err)
	}
	r := read.Interventions[0].Refused[0]
	if r.Op != "card-1" || r.Hub != "/hub" || r.Request != "digest-1" || !r.At.Equal(at) || !strings.Contains(string(r.Unknown), `"refused_later":true`) {
		t.Fatalf("the refusal: %+v %q", r, r.Unknown)
	}
	if _, err := s.CommitEpicState(context.Background(), "session:a", at.Add(time.Minute), func(st *EpicState) error {
		st.Interventions[0].Refused[0].Op = "card-2"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(s.P.StatePath("session:a"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"refused_later":true`) {
		t.Errorf("the refusal's unknown member was lost on the next write: %s", b)
	}
}

// A sessionless seat note is acknowledged only once its frame is flushed: a
// retry that finds the note already in the journal flushes it and reports a
// flush that fails, as the append does.
func TestASeatNoteIsAcknowledgedOnlyOnceFlushed(t *testing.T) {
	s, _ := stateTestStore(t)
	ctx := context.Background()
	const hub = "/hubs/alpha"
	note := JournalEntry{At: time.Date(2026, 12, 31, 9, 0, 0, 0, time.UTC), Kind: JournalSeat, Event: "seat_message",
		ToSeat: "channel:notes", HubSeq: 1, NoteKey: "seat_message|channel:notes|1|k"}
	flushJournal = func(*os.File) error { return fmt.Errorf("the disk says no") }
	defer func() { flushJournal = fsutil.Sync }()
	if seq, err := s.AppendSeatEvent(ctx, hub, note); err == nil {
		t.Fatalf("a note whose flush failed: seq %d, want an error", seq)
	}
	// The frame is on disk but unacknowledged: the retry finds it, and a
	// flush that still fails acknowledges nothing.
	if seq, err := s.AppendSeatEvent(ctx, hub, note); err == nil {
		t.Fatalf("a retry whose flush still failed: seq %d, want an error", seq)
	}
	flushJournal = fsutil.Sync
	seq, err := s.AppendSeatEvent(ctx, hub, note)
	if err != nil || seq != 1 {
		t.Fatalf("the retry over an unflushed frame: seq %d %v, want 1", seq, err)
	}
	got, err := s.Journal(hub)
	if err != nil || len(got) != 1 || got[0].NoteKey != note.NoteKey {
		t.Fatalf("the journal after the retry: %+v %v", got, err)
	}
}
