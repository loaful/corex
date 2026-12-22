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
// is random, kept in hub.json beside the log, and tied there to the log's
// first line, which an append-only log never changes: an id beside a log
// that starts with another line, or that lost its lines, is not that log's,
// and a new one takes its place. An id given to an inbox with no entry yet
// stays when its first entry comes.
//
// The first line alone would not do for an id: a hand-back kept again in a
// recreated log can write the very line the old one began with (its time is
// the hand-back's). So a writer that starts a log settles the id before it
// appends, while the log is still seen to be empty.
//
// Only a holder of inbox.lock writes hub.json. A reader takes that lock only
// when the id is not settled; otherwise it reads the two files alone.

// hubInboxHeadMax is how much of a log's first line its id is tied to: the
// seq, time, Epic, and kind come first in it, before a body of up to 2 MiB.
const hubInboxHeadMax = 4 << 10

// hubInboxMeta is hub.json: the directory an inbox is the Hub's, for a
// person reading the state directory, and the inbox's store id. One an
// older corex wrote names the directory alone.
type hubInboxMeta struct {
	Dir     string `json:"dir"`
	StoreID string `json:"store_id,omitempty"`
	// Head is the hubInboxHead of the log StoreID names, "" while that log
	// has no entry.
	Head string `json:"head,omitempty"`
}

func hubInboxMetaPath(base string) string { return filepath.Join(base, "hub.json") }

// HubInboxStoreID is the id of the store that numbers the entries of the
// inbox of the Hub directory dir: never "", an inbox with no entry included,
// the same as long as its entries and their numbering last, and another one
// once numbering starts over. It writes only when the id is not settled yet.
//
// A reader that pairs entries with the id takes the id first: were the store
// replaced in between, the old id with the new entries has the next read
// tell, but the new id with the old entries' seq never would.
func (s Store) HubInboxStoreID(ctx context.Context, dir string) (string, error) {
	base := s.P.hubInboxDir(dir)
	meta, head, err := readHubInboxIdentity(base)
	if err != nil {
		return "", err
	}
	if meta.names(head) {
		return meta.StoreID, nil
	}
	unlock, err := fsutil.Flock(ctx, filepath.Join(base, "inbox.lock"))
	if err != nil {
		return "", err
	}
	defer unlock()
	return settleHubInboxID(base, dir)
}

// settleHubInboxID returns the id of the log in base, first giving it one or
// recording its first line where hub.json does not. The caller holds
// inbox.lock.
func settleHubInboxID(base, dir string) (string, error) {
	meta, head, err := readHubInboxIdentity(base)
	if err != nil {
		return "", err
	}
	if meta.names(head) {
		return meta.StoreID, nil
	}
	if meta.StoreID == "" || meta.Head != "" {
		b := make([]byte, 16)
		if _, err := rand.Read(b); err != nil {
			return "", err
		}
		meta.StoreID = hex.EncodeToString(b)
	}
	meta.Dir, meta.Head = dir, head
	if err := writeJSON(hubInboxMetaPath(base), meta); err != nil {
		return "", err
	}
	return meta.StoreID, nil
}

// names reports whether m's id is that of the log whose head is head.
func (m hubInboxMeta) names(head string) bool { return m.StoreID != "" && m.Head == head }

// readHubInboxIdentity reads hub.json in base and the head of the log beside
// it. A hub.json that is absent or not JSON names no store.
func readHubInboxIdentity(base string) (hubInboxMeta, string, error) {
	var meta hubInboxMeta
	b, err := os.ReadFile(hubInboxMetaPath(base))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return hubInboxMeta{}, "", err
	}
	if err == nil && json.Unmarshal(b, &meta) != nil {
		// Damaged: a new id only has a reader start over, where an error
		// would keep every entry from it.
		meta = hubInboxMeta{}
	}
	head, err := hubInboxHead(hubInboxLogPath(base))
	return meta, head, err
}

// hubInboxHead is the digest of the first line of the log at path (of its
// first hubInboxHeadMax bytes, when longer), "" for a log that is absent or
// holds no whole line.
func hubInboxHead(path string) (string, error) {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer f.Close()
	whole, err := wholeHubInboxLength(f)
	if err != nil || whole == 0 {
		return "", err
	}
	b := make([]byte, min(whole, hubInboxHeadMax))
	if _, err := io.ReadFull(f, b); err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	line, _, _ := bytes.Cut(b, []byte("\n"))
	sum := sha256.Sum256(line)
	return hex.EncodeToString(sum[:]), nil
}
