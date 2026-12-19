package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fsutil"
)

// An agent's admission cache keeps, for each unread message the arrival
// gate admitted with committed provenance, what the gate read from disk to
// judge it: the header fields it keeps and the committed provenance, each
// with the version of the file it came from. Both files are immutable once
// written (amq renames whole messages into place; committed provenance is
// written once), so while both versions hold the gate decides again from
// them, with the links and reader endpoint as they are now, without reading
// either file. It is disposable: absent, unreadable, or of another schema,
// it is empty, and the gate reads the files.

// AdmitCacheSchema is the version of an admission cache.
const AdmitCacheSchema = 1

// AdmitCacheEntry is one cached message.
type AdmitCacheEntry struct {
	ID             string         `json:"id"`
	File           fsutil.FileKey `json:"file"`
	ProvenanceFile fsutil.FileKey `json:"provenance_file"`
	Priority       string         `json:"priority,omitempty"`
	Passive        bool           `json:"passive,omitempty"`
	Provenance     Provenance     `json:"provenance"`
}

type admitCacheDoc struct {
	Schema  int               `json:"schema"`
	Entries []AdmitCacheEntry `json:"entries"`
}

func (s Store) admitCachePath(h core.Handle) string {
	return filepath.Join(s.P.Home, "cache", "admit", fileKey(string(h))+".json")
}

// AdmitCache reads h's admission cache by message id; it is empty when
// there is none or it cannot be read.
func (s Store) AdmitCache(h core.Handle) map[string]AdmitCacheEntry {
	var doc admitCacheDoc
	if ok, err := readJSON(s.admitCachePath(h), &doc); err != nil || !ok || doc.Schema != AdmitCacheSchema {
		return nil
	}
	out := make(map[string]AdmitCacheEntry, len(doc.Entries))
	for _, c := range doc.Entries {
		out[c.ID] = c
	}
	return out
}

// PutAdmitCache replaces h's admission cache with entries.
func (s Store) PutAdmitCache(h core.Handle, entries []AdmitCacheEntry) error {
	if len(entries) == 0 {
		err := os.Remove(s.admitCachePath(h))
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	return writeJSON(s.admitCachePath(h), admitCacheDoc{Schema: AdmitCacheSchema, Entries: entries})
}

// CommittedProvenanceKeyed is CommittedProvenance, also naming the version
// of the provenance file it read.
func (s Store) CommittedProvenanceKeyed(id string) (Provenance, fsutil.FileKey, bool, error) {
	if id == "" {
		return Provenance{}, fsutil.FileKey{}, false, nil
	}
	path := s.provenancePath(id)
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Provenance{}, fsutil.FileKey{}, false, nil
	}
	if err != nil {
		return Provenance{}, fsutil.FileKey{}, false, err
	}
	defer f.Close()
	key, err := fsutil.FileKeyOf(f)
	if err != nil {
		return Provenance{}, fsutil.FileKey{}, false, err
	}
	b, err := io.ReadAll(f)
	if err != nil {
		return Provenance{}, fsutil.FileKey{}, false, err
	}
	var p Provenance
	if err := json.Unmarshal(b, &p); err != nil {
		return Provenance{}, fsutil.FileKey{}, false, fmt.Errorf("decode %s: %w", path, err)
	}
	if p.ID != id {
		return Provenance{}, fsutil.FileKey{}, false, nil
	}
	return p, key, true, nil
}

// ProvenanceFileKey is the version of message id's committed provenance
// file.
func (s Store) ProvenanceFileKey(id string) (fsutil.FileKey, error) {
	return fsutil.StatKey(s.provenancePath(id))
}
