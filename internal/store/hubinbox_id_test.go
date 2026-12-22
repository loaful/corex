package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func storeID(t testing.TB, s Store, hub string) string {
	t.Helper()
	id, err := s.hubInboxStoreID(context.Background(), hub)
	if err != nil || id == "" {
		t.Fatalf("the store id of %s: %q %v", hub, id, err)
	}
	return id
}

func appendNote(t testing.TB, s Store, hub, key string) HubInboxEntry {
	t.Helper()
	x, added, err := s.AppendHubInbox(context.Background(), hub, HubInboxEntry{Epic: "session:e", Kind: InboxAttention, By: "agy-01", DedupeKey: key}, time.Now())
	if err != nil || !added {
		t.Fatalf("append %s: %+v %v %v", key, x, added, err)
	}
	return x
}

// An inbox an older corex wrote, its hub.json naming the directory alone,
// gets an id at its first read; its log keeps every byte, and it goes on
// numbering under that id.
func TestHubInboxStoreIDOfAnExistingStore(t *testing.T) {
	s, hub := Store{P: Paths{Home: t.TempDir()}}, "/hub/a"
	writeLegacyHubInbox(t, s, hub, 20, 3)
	meta := hubInboxMetaPath(s.P.hubInboxDir(hub))
	if err := os.WriteFile(meta, []byte(`{"dir":"/hub/a"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(s.P.HubInboxPath(hub))
	if err != nil {
		t.Fatal(err)
	}
	id := storeID(t, s, hub)
	if after, err := os.ReadFile(s.P.HubInboxPath(hub)); err != nil || !bytes.Equal(before, after) {
		t.Errorf("the log changed when its store got an id (%v)", err)
	}
	if x := appendNote(t, s, hub, "new"); x.Seq != 21 {
		t.Errorf("the next entry is %d, want 21", x.Seq)
	}
	if got := storeID(t, s, hub); got != id {
		t.Errorf("after an append: %s, want %s", got, id)
	}
	var m hubInboxMeta
	if ok, err := readJSON(meta, &m); err != nil || !ok || m.Dir != hub {
		t.Errorf("hub.json no longer names its directory: %+v %v", m, err)
	}
}

// The id lasts as long as the entries: across Stores, later entries, a torn
// last line, the loss of the derived index, and a rename of the state directory.
func TestHubInboxStoreIDLastsWithItsEntries(t *testing.T) {
	home, hub := filepath.Join(t.TempDir(), "state"), "/hub/a"
	s := Store{P: Paths{Home: home}}
	id := storeID(t, s, hub) // before there is any entry
	same := func(when string) {
		t.Helper()
		if got := storeID(t, Store{P: s.P}, hub); got != id {
			t.Errorf("%s: %s, want %s", when, got, id)
		}
	}
	same("reopened empty")
	appendNote(t, s, hub, "k1")
	same("after its first entry")
	appendNote(t, s, hub, "k2")
	same("after its second entry")
	f, err := os.OpenFile(s.P.HubInboxPath(hub), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"schema":1,"seq":3`); err != nil {
		t.Fatal(err)
	}
	f.Close()
	same("with a torn last line")
	if err := removeHubInboxIndex(s.P.hubInboxDir(hub)); err != nil {
		t.Fatal(err)
	}
	same("with no index")
	moved := filepath.Join(t.TempDir(), "state")
	if err := os.Rename(home, moved); err != nil {
		t.Fatal(err)
	}
	s = Store{P: Paths{Home: moved}}
	same("in a moved state directory")
	if x := appendNote(t, s, hub, "k3"); x.Seq != 3 {
		t.Fatalf("the moved store numbers its next entry %d, want 3", x.Seq)
	}
	same("after the moved store's next entry")
}

// A first line longer than the part its id is tied to, still being written,
// is no entry yet: the id of the empty inbox stays until it is whole and
// after.
func TestHubInboxStoreIDBesideALongTornFirstLine(t *testing.T) {
	s, hub := Store{P: Paths{Home: t.TempDir()}}, "/hub/a"
	id := storeID(t, s, hub)
	line, err := json.Marshal(HubInboxEntry{Schema: HubInboxSchema, Seq: 1, Epic: "session:e", Kind: InboxHandBack, Body: strings.Repeat("x", 3*hubInboxHeadMax), DedupeKey: "k1"})
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range [][]byte{line[:2*hubInboxHeadMax], append(line, '\n')} {
		if err := os.WriteFile(s.P.HubInboxPath(hub), b, 0o600); err != nil {
			t.Fatal(err)
		}
		if got := storeID(t, s, hub); got != id {
			t.Errorf("with %d bytes of the first line: %s, want %s", len(b), got, id)
		}
	}
}

// Numbering that starts over is another store, whoever comes to it first (a
// reader or a writer), whatever was left beside the log, and even when the
// new log begins with the very line the old one did, as a hand-back kept
// again does.
func TestHubInboxStoreIDOfARecreatedStore(t *testing.T) {
	first := HubInboxEntry{Epic: "session:e", Kind: InboxHandBack, HandBackSeq: 1, Digest: "d", Body: "report", By: "claude-01",
		At: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), DedupeKey: "handback:session:e#1"}
	add := func(t *testing.T, s Store, hub string) {
		t.Helper()
		if x, added, err := s.AppendHubInbox(context.Background(), hub, first, time.Now()); err != nil || !added || x.Seq != 1 {
			t.Fatalf("append: %+v %v %v", x, added, err)
		}
	}
	for name, recreate := range map[string]func(s Store, hub string) error{
		"log removed":       func(s Store, hub string) error { return os.Remove(s.P.HubInboxPath(hub)) },
		"log emptied":       func(s Store, hub string) error { return os.Truncate(s.P.HubInboxPath(hub), 0) },
		"inbox removed":     func(s Store, hub string) error { return os.RemoveAll(s.P.hubInboxDir(hub)) },
		"state dir removed": func(s Store, _ string) error { return os.RemoveAll(s.P.Home) },
	} {
		for _, readFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, read first %v", name, readFirst), func(t *testing.T) {
				s, hub := Store{P: Paths{Home: filepath.Join(t.TempDir(), "state")}}, "/hub/a"
				add(t, s, hub)
				old := storeID(t, s, hub)
				line, err := os.ReadFile(s.P.HubInboxPath(hub))
				if err != nil {
					t.Fatal(err)
				}
				if err := recreate(s, hub); err != nil {
					t.Fatal(err)
				}
				var empty string
				if readFirst {
					if empty = storeID(t, s, hub); empty == old {
						t.Error("an inbox that lost its entries kept its id")
					}
				}
				add(t, s, hub)
				if again, err := os.ReadFile(s.P.HubInboxPath(hub)); err != nil || !bytes.Equal(line, again) {
					t.Fatalf("the new log does not begin as the old one did (%v)", err)
				}
				got := storeID(t, s, hub)
				if got == old {
					t.Error("a recreated inbox kept its id")
				}
				if readFirst && got != empty {
					t.Error("the id given to the emptied inbox changed at its first entry")
				}
			})
		}
	}
}

// A log an older corex recreated, which knows no id, is another store too,
// the first line it writes the old log's (a hand-back kept again) or not.
func TestHubInboxStoreIDOfALogRecreatedByAnOlderCorex(t *testing.T) {
	for _, sameLine := range []bool{false, true} {
		t.Run(fmt.Sprintf("same first line %v", sameLine), func(t *testing.T) {
			s, hub := Store{P: Paths{Home: t.TempDir()}}, "/hub/a"
			first := appendNote(t, s, hub, "k1")
			appendNote(t, s, hub, "k2")
			old := storeID(t, s, hub)
			if err := os.Remove(s.P.HubInboxPath(hub)); err != nil {
				t.Fatal(err)
			}
			pastBirthTick()
			if !sameLine {
				first.DedupeKey = "other"
			}
			appendLegacyHubInbox(t, s, hub, first)
			if got := storeID(t, s, hub); got == old {
				t.Error("the recreated log kept the old id")
			}
		})
	}
}

// pastBirthTick waits past the clock tick a filesystem may keep birth times
// in, for one that gives a removed file's inode number out again at once.
func pastBirthTick() { time.Sleep(20 * time.Millisecond) }

// A state directory put back from a copy gives out again the seqs given out
// after the copy was made, so it is another store, whether the copy was made
// before the first entry or after some.
func TestHubInboxStoreIDOfARestoredCopy(t *testing.T) {
	for _, before := range []int{0, 2} {
		t.Run(fmt.Sprintf("copied at %d entries", before), func(t *testing.T) {
			dir, hub := t.TempDir(), "/hub/a"
			home, backup := filepath.Join(dir, "state"), filepath.Join(dir, "backup")
			s := Store{P: Paths{Home: home}}
			for i := range before {
				appendNote(t, s, hub, fmt.Sprint("k", i))
			}
			old := storeID(t, s, hub)
			if err := os.CopyFS(backup, os.DirFS(home)); err != nil {
				t.Fatal(err)
			}
			lost := appendNote(t, s, hub, "lost")
			if got := storeID(t, s, hub); got != old {
				t.Fatalf("the store's own id moved: %s, want %s", got, old)
			}
			if err := os.RemoveAll(home); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(backup, home); err != nil {
				t.Fatal(err)
			}
			if x := appendNote(t, s, hub, "again"); x.Seq != lost.Seq {
				t.Fatalf("the restored store gives out %d, want %d again", x.Seq, lost.Seq)
			}
			if got := storeID(t, s, hub); got == old {
				t.Error("the restored store kept the id its later seqs were given out under")
			}
		})
	}
}

// A store replaced inside one page read, after its id was read and before its
// log is, is not named by the page that holds the new one's entries. The read
// is held at its open of the index, a FIFO here, while the store is replaced.
func TestPageHubInboxNamesAStoreReplacedDuringTheRead(t *testing.T) {
	for try := range 5 {
		s, hub := Store{P: Paths{Home: filepath.Join(t.TempDir(), "state")}}, "/hub/a"
		appendNote(t, s, hub, "k1")
		old := storeID(t, s, hub)
		base, aside := s.P.hubInboxDir(hub), filepath.Join(t.TempDir(), "aside")
		if err := removeHubInboxIndex(base); err != nil {
			t.Fatal(err)
		}
		if err := unix.Mkfifo(hubInboxIndexPath(base), 0o600); err != nil {
			t.Fatal(err)
		}
		type read struct {
			page HubInboxPage
			err  error
		}
		done := make(chan read, 1)
		go func() {
			p, err := s.PageHubInbox(context.Background(), hub, HubInboxQuery{Since: 3})
			done <- read{p, err}
		}()
		time.Sleep(time.Duration(try+1) * 100 * time.Millisecond)
		if err := os.Rename(base, aside); err != nil {
			t.Fatal(err)
		}
		for i := range 4 {
			appendNote(t, s, hub, fmt.Sprint("new", i))
		}
		// Opening the write end lets the held read go on; with no reader held
		// there (ENXIO) the read came too late to show anything.
		fd, err := unix.Open(hubInboxIndexPath(aside), unix.O_WRONLY|unix.O_NONBLOCK, 0)
		if err == nil {
			unix.Close(fd)
		}
		r := <-done
		if errors.Is(err, unix.ENXIO) {
			continue
		}
		if err != nil || r.err != nil {
			t.Fatal(err, r.err)
		}
		if len(r.page.Items) != 1 || r.page.Items[0].Seq != 4 {
			t.Fatalf("the held read did not go on to the new store: %+v", r.page)
		}
		if want := storeID(t, s, hub); r.page.StoreID != want || want == old {
			t.Errorf("the page names %s, want the new store %s (old %s)", r.page.StoreID, want, old)
		}
		return
	}
	t.Fatal("no read was held at the index")
}

// A damaged hub.json costs the store its id, never its entries.
func TestHubInboxStoreIDReplacesADamagedRecord(t *testing.T) {
	s, hub := Store{P: Paths{Home: t.TempDir()}}, "/hub/a"
	appendNote(t, s, hub, "k1")
	if err := os.WriteFile(hubInboxMetaPath(s.P.hubInboxDir(hub)), []byte(`{"dir":`), 0o600); err != nil {
		t.Fatal(err)
	}
	if x := appendNote(t, s, hub, "k2"); x.Seq != 2 {
		t.Fatalf("append beside it: %+v", x)
	}
	if id := storeID(t, s, hub); id != storeID(t, s, hub) {
		t.Error("the id given in its place does not last")
	}
}

const storeIDHelperEnv = "COREX_TEST_STORE_ID_HOME"

// Processes that read a store with no id at once agree on the one it gets,
// with entries in it or none, and beside writers starting its log.
func TestHubInboxStoreIDConcurrentFirstReads(t *testing.T) {
	if home := os.Getenv(storeIDHelperEnv); home != "" {
		s := Store{P: Paths{Home: home}}
		// Hold every process here until all have started.
		for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(time.Millisecond) {
			if _, err := os.Stat(filepath.Join(home, "go")); err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("never released")
			}
		}
		if key := os.Getenv("COREX_TEST_STORE_ID_APPEND"); key != "" {
			appendNote(t, s, "/hub/a", key)
		}
		fmt.Printf("\nid=%s\n", storeID(t, s, "/hub/a"))
		return
	}
	for name, c := range map[string]struct {
		entries int
		writers bool
	}{"existing": {20, false}, "empty": {0, false}, "empty with writers": {0, true}} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			s := Store{P: Paths{Home: home}}
			if c.entries > 0 {
				writeLegacyHubInbox(t, s, "/hub/a", c.entries, 3)
			}
			const n = 8
			var outs [n]bytes.Buffer
			var cmds [n]*exec.Cmd
			for i := range cmds {
				cmds[i] = exec.Command(os.Args[0], "-test.run=^TestHubInboxStoreIDConcurrentFirstReads$", "-test.v")
				cmds[i].Env = append(os.Environ(), storeIDHelperEnv+"="+home)
				if c.writers && i%2 == 0 {
					cmds[i].Env = append(cmds[i].Env, fmt.Sprintf("COREX_TEST_STORE_ID_APPEND=k%d", i))
				}
				cmds[i].Stdout, cmds[i].Stderr = &outs[i], &outs[i]
				if err := cmds[i].Start(); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(home, "go"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			for i := range cmds {
				if err := cmds[i].Wait(); err != nil {
					t.Fatalf("process %d: %v\n%s", i, err, outs[i].String())
				}
			}
			want := storeID(t, s, "/hub/a")
			for i := range outs {
				if !strings.Contains(outs[i].String(), "\nid="+want+"\n") {
					t.Errorf("process %d read another id than %s:\n%s", i, want, outs[i].String())
				}
			}
		})
	}
}
