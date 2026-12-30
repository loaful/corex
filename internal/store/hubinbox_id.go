package store

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/loaful/corex/internal/fsutil"
)

// A Hub inbox's store id names one run of its numbering, so that a reader
// holding a seq can tell a log that goes on from one that started over. It
// is random, kept in hub.json beside the log, and tied there to the log it
// names (hubInboxTie): the file itself and its first line, neither of which
// changes while the log is only appended to in place. An id beside another
// log is not that log's, and a new one takes its place.
//
// It takes both. A hand-back kept again in a recreated log can write the very
// line the old one began with (its time is the hand-back's), and a log
// emptied in place is the same file. A log restored from a copy is another
// file, so another store, though its entries are the same ones: seqs the old
// one gave out after the copy was made are given out again.
//
// An id is given to an inbox with no entry too, whose log is created empty
// for it to be tied to, and stays when the first entry comes. So a writer
// that starts a log settles the id before it appends, while the log is still
// seen to be empty.
//
// Only a holder of inbox.lock writes hub.json. A reader takes that lock only
// when the id is not settled; otherwise it reads the two files alone.

// hubInboxHeadMax is how much of a log's first line its id is tied to: the
// seq, time, Epic, and kind come first in it, before a body of up to 2 MiB.
const hubInboxHeadMax = 4 << 10

// hubInboxTie is what of a log its store id is tied to.
type hubInboxTie struct {
	// Log is the log's file, the zero FileInstance for none.
	Log fsutil.FileInstance `json:"log"`
	// Head is the digest of the log's first line (of its first
	// hubInboxHeadMax bytes, when longer), "" while it has no whole line.
	Head string `json:"head,omitempty"`
}

// hubInboxMeta is hub.json: the directory an inbox is the Hub's, for a
// person reading the state directory, and the inbox's store id. One an
// older corex wrote names the directory alone.
type hubInboxMeta struct {
	Dir     string `json:"dir"`
	StoreID string `json:"store_id,omitempty"`
	hubInboxTie
}

// names reports whether m's id is that of the log with tie t.
func (m hubInboxMeta) names(t hubInboxTie) bool {
	return m.StoreID != "" && t.Log != (fsutil.FileInstance{}) && m.hubInboxTie == t
}

func hubInboxMetaPath(base string) string { return filepath.Join(base, "hub.json") }

// HubInboxPage is a read of a Hub's inbox: the entries a query selects, and
// the id of the store that numbers them.
type HubInboxPage struct {
	StoreID   string
	Items     []HubInboxEntry
	Truncated bool
}

// PageHubInbox reads the entries of the inbox of the Hub directory dir that q
// selects (QueryHubInbox) with the id of their store: never "", an inbox with
// no entry included, the same as long as its log is, and another one once
// numbering starts over. It writes only when the id is not settled yet. A
// store replaced during the read is read again, until ctx ends.
func (s Store) PageHubInbox(ctx context.Context, dir string, q HubInboxQuery) (HubInboxPage, error) {
	store, err := s.hubInboxStore(ctx, dir)
	if err != nil {
		return HubInboxPage{}, err
	}
	for {
		items, truncated, log, err := s.queryHubInbox(dir, q)
		if err != nil {
			return HubInboxPage{}, err
		}
		after, err := s.hubInboxStore(ctx, dir)
		if err != nil {
			return HubInboxPage{}, err
		}
		// The entries are the store's when they came from its very log, which
		// another in its place for the length of the read is not, and its id
		// is the same after them, which one emptied meanwhile and started
		// again has lost for good. Else the store was replaced: read again.
		if log == store.Log && after.StoreID == store.StoreID {
			for i := range items {
				items[i].StoreID = store.StoreID
			}
			return HubInboxPage{StoreID: store.StoreID, Items: items, Truncated: truncated}, nil
		}
		if err := ctx.Err(); err != nil {
			return HubInboxPage{}, fmt.Errorf("the Hub inbox of %s was replaced while it was read: %w", dir, err)
		}
		store = after
	}
}

// HubInboxStoreID is the store id of the inbox of the Hub directory dir: the
// run of numbering the seqs of the entries it holds belong to (hubInboxStore).
func (s Store) HubInboxStoreID(ctx context.Context, dir string) (string, error) {
	m, err := s.hubInboxStore(ctx, dir)
	if err != nil {
		return "", err
	}
	return m.StoreID, nil
}

// HubInboxStoreIDRead returns the already-settled store id of the inbox of the
// Hub directory dir without locking or writing anything on disk; "" when the
// inbox has no settled id for its current log generation.
func (s Store) HubInboxStoreIDRead(dir string) (string, error) {
	m, err := s.hubInboxStoreRead(dir)
	if err != nil {
		return "", err
	}
	return m.StoreID, nil
}

// HubInboxIn is QueryHubInbox with the id of the store that numbers the
// entries: both from one generation of the log (a read whose log or store
// changed under it is read again), and the store set on every entry it
// returns.
func (s Store) HubInboxIn(ctx context.Context, dir string, q HubInboxQuery) ([]HubInboxEntry, string, bool, error) {
	if _, err := os.Stat(filepath.Join(s.P.hubInboxDir(dir), "inbox.jsonl")); errors.Is(err, fs.ErrNotExist) {
		// No log yet: no entries, and no store to name.
		return nil, "", false, nil
	} else if err != nil {
		return nil, "", false, err
	}
	before, err := s.hubInboxStore(ctx, dir)
	if err != nil {
		return nil, "", false, err
	}
	for {
		items, truncated, log, err := s.queryHubInbox(dir, q)
		if err != nil {
			return nil, "", false, err
		}
		after, err := s.hubInboxStore(ctx, dir)
		if err != nil {
			return nil, "", false, err
		}
		if log == before.Log && after.StoreID == before.StoreID {
			for i := range items {
				items[i].StoreID = before.StoreID
			}
			return items, before.StoreID, truncated, nil
		}
		if err := ctx.Err(); err != nil {
			return nil, "", false, fmt.Errorf("the Hub inbox of %s was replaced while it was read: %w", dir, err)
		}
		before = after
	}
}

// HubInboxAt is the entry of the inbox of the Hub directory dir at seq, with
// the id of the store that numbers it: both from one generation of the log,
// read again when it changed under the read.
func (s Store) HubInboxAt(ctx context.Context, dir string, seq int64) (HubInboxEntry, bool, error) {
	if s.ro {
		return s.HubInboxAtPreview(ctx, dir, seq)
	}
	before, err := s.hubInboxStore(ctx, dir)
	if err != nil {
		return HubInboxEntry{}, false, err
	}
	for {
		x, ok, err := s.HubInboxBySeq(dir, seq)
		if err != nil {
			return HubInboxEntry{}, false, err
		}
		after, err := s.hubInboxStore(ctx, dir)
		if err != nil {
			return HubInboxEntry{}, false, err
		}
		if after.StoreID == before.StoreID {
			x.StoreID = before.StoreID
			return x, ok, nil
		}
		if err := ctx.Err(); err != nil {
			return HubInboxEntry{}, false, fmt.Errorf("the Hub inbox of %s was replaced while it was read: %w", dir, err)
		}
		before = after
	}
}

// HubInboxAtPreview is HubInboxAt for a preview: it reads the entry and the
// store that numbers it from the log alone, writing nothing on disk. The
// entry's StoreID is the id hub.json already names for the log's generation;
// "" when none is settled yet, and neither the store record nor the derived
// index of the inbox is created, settled, or repaired by the read.
func (s Store) HubInboxAtPreview(ctx context.Context, dir string, seq int64) (HubInboxEntry, bool, error) {
	before, err := s.hubInboxStoreRead(dir)
	if err != nil {
		return HubInboxEntry{}, false, err
	}
	for {
		x, ok, err := s.hubInboxBySeqRead(dir, seq)
		if err != nil {
			return HubInboxEntry{}, false, err
		}
		after, err := s.hubInboxStoreRead(dir)
		if err != nil {
			return HubInboxEntry{}, false, err
		}
		if after.StoreID == before.StoreID {
			x.StoreID = before.StoreID
			return x, ok, nil
		}
		if err := ctx.Err(); err != nil {
			return HubInboxEntry{}, false, fmt.Errorf("the Hub inbox of %s was replaced while it was read: %w", dir, err)
		}
		before = after
	}
}

// hubInboxStoreRead is the store id the inbox of the Hub directory dir has
// already settled, without settling one: the zero record when hub.json does
// not name the log's current generation (or there is none).
func (s Store) hubInboxStoreRead(dir string) (hubInboxMeta, error) {
	meta, tie, err := readHubInboxIdentity(s.P.hubInboxDir(dir))
	if err != nil {
		return hubInboxMeta{}, err
	}
	if !meta.names(tie) {
		return hubInboxMeta{}, nil
	}
	return meta, nil
}

// hubInboxStore is the settled hub.json of the inbox of the Hub directory
// dir: its store id and the log that is tied to.
func (s Store) hubInboxStore(ctx context.Context, dir string) (hubInboxMeta, error) {
	base := s.P.hubInboxDir(dir)
	meta, tie, err := readHubInboxIdentity(base)
	if err != nil || meta.names(tie) {
		return meta, err
	}
	unlock, err := fsutil.Flock(ctx, filepath.Join(base, "inbox.lock"))
	if err != nil {
		return hubInboxMeta{}, err
	}
	defer unlock()
	return settleHubInboxID(base, dir)
}

// settleHubInboxID returns hub.json in base once its id names the log there:
// creating the log when there is none, and first giving it an id or tying its
// id to its first line where hub.json does not. The caller holds inbox.lock.
func settleHubInboxID(base, dir string) (hubInboxMeta, error) {
	f, err := os.OpenFile(hubInboxLogPath(base), os.O_RDONLY|os.O_CREATE, 0o600)
	if err != nil {
		return hubInboxMeta{}, err
	}
	f.Close()
	meta, tie, err := readHubInboxIdentity(base)
	if err != nil || meta.names(tie) {
		return meta, err
	}
	if firstLine := meta.Log == tie.Log && meta.Head == ""; meta.StoreID == "" || !firstLine {
		b := make([]byte, 16)
		if _, err := rand.Read(b); err != nil {
			return hubInboxMeta{}, err
		}
		meta.StoreID = hex.EncodeToString(b)
	}
	meta.Dir, meta.hubInboxTie = dir, tie
	return meta, writeJSON(hubInboxMetaPath(base), meta)
}

// readHubInboxIdentity reads hub.json in base and the tie of the log beside
// it. A hub.json that is absent or not JSON names no store.
func readHubInboxIdentity(base string) (hubInboxMeta, hubInboxTie, error) {
	var meta hubInboxMeta
	b, err := os.ReadFile(hubInboxMetaPath(base))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return hubInboxMeta{}, hubInboxTie{}, err
	}
	if err == nil && json.Unmarshal(b, &meta) != nil {
		// Damaged: a new id only has a reader start over, where an error
		// would keep every entry from it.
		meta = hubInboxMeta{}
	}
	tie, err := readHubInboxTie(hubInboxLogPath(base))
	return meta, tie, err
}

// readHubInboxTie reads the tie of the log at path, the zero one for none.
func readHubInboxTie(path string) (hubInboxTie, error) {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return hubInboxTie{}, nil
	}
	if err != nil {
		return hubInboxTie{}, err
	}
	defer f.Close()
	var tie hubInboxTie
	if tie.Log, err = fsutil.InstanceOf(f); err != nil {
		return hubInboxTie{}, err
	}
	whole, err := wholeHubInboxLength(f)
	if err != nil || whole == 0 {
		return tie, err
	}
	b := make([]byte, min(whole, hubInboxHeadMax))
	if _, err := io.ReadFull(f, b); err != nil {
		return hubInboxTie{}, fmt.Errorf("%s: %w", path, err)
	}
	line, _, _ := bytes.Cut(b, []byte("\n"))
	sum := sha256.Sum256(line)
	tie.Head = hex.EncodeToString(sum[:])
	return tie, nil
}
