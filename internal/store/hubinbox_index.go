package store

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"github.com/loaful/corex/internal/fsutil"
)

// A Hub inbox's index, inbox.idx beside inbox.jsonl, lets a read find the
// lines it needs and an append check its dedupe key and take the next seq
// without parsing the log. It is derived from the log, never the record:
// a 16-byte header, then one fixed-width ref per entry in log order, naming
// the entry's seq, where its line is, its kind, and hashes of its Epic and
// dedupe key (a hash only narrows: the line read decides).
//
// Only a holder of inbox.lock writes it: a ref is appended after its line
// is synced, and synced in turn, so every prefix of the index is an index
// of a prefix of the log. Every use checks it against the log: its last
// ref must name a whole line there holding that seq and keys, and the
// lines past it (an older corex appended them, or a writer died between
// the two writes) are parsed from the log itself until they are indexed.
// An index absent, torn, or not matching the log is rebuilt whole, and
// until then a read parses the whole log, as before. The log is
// append-only: only a torn last line, which no ref names, is ever cut.

const (
	hubInboxIndexMagic  = "corexhi\x01"
	hubInboxIndexHeader = 16
	hubInboxRefSize     = 40
	// hubInboxRefChunk is how many refs a read takes from the index at once
	// as it reads back from the end.
	hubInboxRefChunk = 512
	// hubInboxIndexLag is how many entries past its index's last ref a read
	// parses before it indexes them itself (indexHubInbox): a Hub an older
	// corex wrote, or one never indexed, reads through its index again
	// without waiting for its next append.
	hubInboxIndexLag = 32
)

// hubInboxRef is one entry's ref in the index.
type hubInboxRef struct {
	Seq    int64
	Off    int64
	Len    uint32 // the line's length, its newline included
	Kind   uint8  // hubInboxKinds' index; 0 for a kind this build does not know
	Epic   uint64
	Dedupe uint64
}

func (r hubInboxRef) end() int64 { return r.Off + int64(r.Len) }

// hubInboxKinds are the kinds a ref names by number.
var hubInboxKinds = [...]string{1: InboxHandBack, 2: InboxOperator, 3: InboxAttention, 4: InboxAmendment}

func hubInboxKindCode(kind string) uint8 {
	if i := slices.Index(hubInboxKinds[:], kind); kind != "" && i > 0 {
		return uint8(i)
	}
	return 0
}

// hubInboxHash is FNV-1a of s, stable across processes and builds.
func hubInboxHash(s string) uint64 {
	h := uint64(14695981039346656037)
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= 1099511628211
	}
	return h
}

func hubInboxRefOf(x HubInboxEntry, off int64, n int) hubInboxRef {
	return hubInboxRef{Seq: x.Seq, Off: off, Len: uint32(n), Kind: hubInboxKindCode(x.Kind), Epic: hubInboxHash(x.Epic), Dedupe: hubInboxHash(x.DedupeKey)}
}

func (r hubInboxRef) put(b []byte) {
	binary.LittleEndian.PutUint64(b[0:], uint64(r.Seq))
	binary.LittleEndian.PutUint64(b[8:], uint64(r.Off))
	binary.LittleEndian.PutUint32(b[16:], r.Len)
	b[20], b[21], b[22], b[23] = r.Kind, 0, 0, 0
	binary.LittleEndian.PutUint64(b[24:], r.Epic)
	binary.LittleEndian.PutUint64(b[32:], r.Dedupe)
}

func hubInboxRefAt(b []byte) hubInboxRef {
	return hubInboxRef{
		Seq:    int64(binary.LittleEndian.Uint64(b[0:])),
		Off:    int64(binary.LittleEndian.Uint64(b[8:])),
		Len:    binary.LittleEndian.Uint32(b[16:]),
		Kind:   b[20],
		Epic:   binary.LittleEndian.Uint64(b[24:]),
		Dedupe: binary.LittleEndian.Uint64(b[32:]),
	}
}

func hubInboxIndexPath(base string) string { return filepath.Join(base, "inbox.idx") }
func hubInboxLogPath(base string) string   { return filepath.Join(base, "inbox.jsonl") }

// errHubInboxIndexStale is an index found not to match its log: the read
// is made again from the log alone.
var errHubInboxIndexStale = errors.New("the Hub inbox index does not match its log")

// hubInboxRefs is what one read took from an index: the refs it kept, in
// log order, and the index's last ref (count 0 for none).
type hubInboxRefs struct {
	kept  []hubInboxRef
	last  hubInboxRef
	count int64
}

// readHubInboxRefs reads the index f of size size back from its end down to
// its first ref whose seq is at most since (seqs rise through an index),
// keeping the refs keep takes. ok is false for an index this build cannot
// read; a ref a writer died writing is not read.
func readHubInboxRefs(f *os.File, size, since int64, keep func(hubInboxRef) bool) (hubInboxRefs, bool, error) {
	var head [hubInboxIndexHeader]byte
	if size < hubInboxIndexHeader {
		return hubInboxRefs{}, false, nil
	}
	if _, err := f.ReadAt(head[:], 0); err != nil {
		return hubInboxRefs{}, false, err
	}
	if string(head[:len(hubInboxIndexMagic)]) != hubInboxIndexMagic {
		return hubInboxRefs{}, false, nil
	}
	out := hubInboxRefs{count: (size - hubInboxIndexHeader) / hubInboxRefSize}
	buf := make([]byte, min(out.count, hubInboxRefChunk)*hubInboxRefSize)
	for hi := out.count; hi > 0; {
		lo := max(hi-hubInboxRefChunk, 0)
		b := buf[:(hi-lo)*hubInboxRefSize]
		if _, err := f.ReadAt(b, hubInboxIndexHeader+lo*hubInboxRefSize); err != nil {
			return hubInboxRefs{}, false, err
		}
		for i := hi - lo - 1; i >= 0; i-- {
			r := hubInboxRefAt(b[i*hubInboxRefSize:])
			if lo+int64(i) == out.count-1 {
				out.last = r
			}
			if r.Seq <= since {
				slices.Reverse(out.kept)
				return out, true, nil
			}
			if keep(r) {
				out.kept = append(out.kept, r)
			}
		}
		hi = lo
	}
	slices.Reverse(out.kept)
	return out, true, nil
}

// readHubInboxLine reads and decodes the line ref r names in the log f of
// size size, checking it is a whole line holding r's seq and keys.
func readHubInboxLine(f *os.File, size int64, r hubInboxRef) (HubInboxEntry, error) {
	if r.Off < 0 || r.Len == 0 || r.Len > HubInboxMaxLine || r.end() > size {
		return HubInboxEntry{}, errHubInboxIndexStale
	}
	// With the byte before it, which ends the line before.
	start, b := r.Off-1, make([]byte, r.Len+1)
	if r.Off == 0 {
		start, b = 0, b[1:]
	}
	if _, err := f.ReadAt(b, start); err != nil {
		return HubInboxEntry{}, err
	}
	if r.Off > 0 {
		if b[0] != '\n' {
			return HubInboxEntry{}, errHubInboxIndexStale
		}
		b = b[1:]
	}
	if b[len(b)-1] != '\n' {
		return HubInboxEntry{}, errHubInboxIndexStale
	}
	var x HubInboxEntry
	if err := json.Unmarshal(b, &x); err != nil || x.Seq != r.Seq || hubInboxHash(x.DedupeKey) != r.Dedupe || hubInboxHash(x.Epic) != r.Epic {
		return HubInboxEntry{}, errHubInboxIndexStale
	}
	return x, nil
}

// scanHubInboxLines calls fn with each entry of b, whole lines of a log
// from offset base, and where its line is. Blank lines hold none; a last
// line with no newline is not read.
func scanHubInboxLines(b []byte, base int64, fn func(x HubInboxEntry, off int64, n int) error) error {
	for off := 0; off < len(b); {
		i := bytes.IndexByte(b[off:], '\n')
		if i < 0 {
			return nil
		}
		line := b[off : off+i+1]
		if len(line) > HubInboxMaxLine {
			return fmt.Errorf("the line at byte %d is longer than %d bytes", base+int64(off), HubInboxMaxLine)
		}
		if len(bytes.TrimSpace(line)) > 0 {
			var x HubInboxEntry
			if err := json.Unmarshal(line, &x); err != nil {
				return fmt.Errorf("the line at byte %d: %w", base+int64(off), err)
			}
			if err := fn(x, base+int64(off), len(line)); err != nil {
				return err
			}
		}
		off += i + 1
	}
	return nil
}

// readHubInboxTail calls fn with each entry of the whole lines of the log f
// from offset from to size.
func readHubInboxTail(f *os.File, from, size int64, fn func(x HubInboxEntry, off int64, n int) error) error {
	if from >= size {
		return nil
	}
	b := make([]byte, size-from)
	if _, err := f.ReadAt(b, from); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return scanHubInboxLines(b, from, fn)
}

// wholeHubInboxLength is the length of the whole lines of the log f, up to
// and including its last newline, read back from the end only that far.
func wholeHubInboxLength(f *os.File) (int64, error) {
	st, err := f.Stat()
	if err != nil {
		return 0, err
	}
	var buf [4096]byte
	for end := st.Size(); end > 0; {
		start := max(end-int64(len(buf)), 0)
		b := buf[:end-start]
		if _, err := f.ReadAt(b, start); err != nil && !errors.Is(err, io.EOF) {
			return 0, err
		}
		if i := bytes.LastIndexByte(b, '\n'); i >= 0 {
			return start + int64(i) + 1, nil
		}
		end = start
	}
	return 0, nil
}

// readHubInbox calls a fn that pass returns, in log order, with each entry
// of the inbox in base whose seq is after since and that keep, given its
// ref, may select, until fn returns false. A read made again from the log
// alone takes a new fn from pass. It takes no lock. Through the index it reads only the
// lines of refs keep takes, and parses the lines past the last ref; when the
// index is unusable or proves stale it parses the whole log. A read that
// parsed many lines past the index, or found it stale, then indexes the log
// (indexHubInbox).
func readHubInbox(base string, since int64, keep func(hubInboxRef) bool, pass func() func(HubInboxEntry) bool) error {
	for _, useIndex := range []bool{true, false} {
		tail, err := readHubInboxOnce(base, since, keep, pass(), useIndex)
		stale := errors.Is(err, errHubInboxIndexStale)
		if stale || tail >= hubInboxIndexLag {
			indexHubInbox(base, stale)
		}
		if !stale {
			return err
		}
	}
	return errHubInboxIndexStale
}

// readHubInboxOnce is one pass of readHubInbox, returning how many entries
// it parsed past the index.
func readHubInboxOnce(base string, since int64, keep func(hubInboxRef) bool, fn func(HubInboxEntry) bool, useIndex bool) (int, error) {
	var got hubInboxRefs
	indexed := false
	if useIndex {
		// The index is read before the log is sized: every line a ref
		// names was synced to the log before the ref was written.
		if ix, err := os.Open(hubInboxIndexPath(base)); err == nil {
			st, err := ix.Stat()
			if err == nil {
				got, indexed, err = readHubInboxRefs(ix, st.Size(), since, keep)
			}
			ix.Close()
			indexed = indexed && err == nil
		}
	}
	f, err := os.Open(hubInboxLogPath(base))
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return 0, err
	}
	size := st.Size()
	var covered int64
	var refs []hubInboxRef
	if indexed && got.count > 0 {
		if _, err := readHubInboxLine(f, size, got.last); err == nil {
			covered, refs = got.last.end(), got.kept
		}
	}
	// The lines past the index are parsed before any ref's line is read, so
	// a log too damaged to parse fails the read as it always has.
	var tail []HubInboxEntry
	if err := readHubInboxTail(f, covered, size, func(x HubInboxEntry, _ int64, _ int) error {
		tail = append(tail, x)
		return nil
	}); err != nil {
		return 0, fmt.Errorf("%s: %w", f.Name(), err)
	}
	for _, r := range refs {
		x, err := readHubInboxLine(f, size, r)
		if err != nil {
			return len(tail), err
		}
		if !fn(x) {
			return len(tail), nil
		}
	}
	for _, x := range tail {
		if x.Seq > since && !fn(x) {
			break
		}
	}
	return len(tail), nil
}

// indexHubInbox brings the index in base up to its log (rebuilding it
// whole when rebuild) if no writer holds inbox.lock: it never waits for
// one, so a lock-free read stays one.
func indexHubInbox(base string, rebuild bool) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // the lock is taken at once or not at all
	unlock, err := fsutil.Flock(ctx, filepath.Join(base, "inbox.lock"))
	if err != nil {
		return
	}
	defer unlock()
	f, err := os.Open(hubInboxLogPath(base))
	if err != nil {
		return
	}
	defer f.Close()
	whole, err := wholeHubInboxLength(f)
	if err != nil {
		return
	}
	if rebuild {
		if err := os.Remove(hubInboxIndexPath(base)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return
		}
	}
	if ix, _, _, err := openHubInboxIndexer(base, f, whole, ""); err == nil {
		ix.close()
	}
}

// hubInboxIndexer is the index of a writer holding inbox.lock, brought up
// to the whole log before the writer decides anything.
type hubInboxIndexer struct {
	f     *os.File // nil when the log is not indexed (its seqs do not rise)
	count int64    // refs in the index
	last  int64    // the seq of the log's last entry, 0 for none
}

func (ix *hubInboxIndexer) close() {
	if ix.f != nil {
		ix.f.Close()
	}
}

// openHubInboxIndexer brings the index in base up to the log (open in log,
// its whole lines size long) and finds the entry kept under dedupe key key
// ("" for no search). It indexes the lines past the last ref, and rebuilds
// an index it cannot read or that does not match the log. A log whose seqs
// do not rise (one edited by hand) is not indexed, its index removed, and
// read whole, as before.
func openHubInboxIndexer(base string, log *os.File, size int64, key string) (*hubInboxIndexer, HubInboxEntry, bool, error) {
	path := hubInboxIndexPath(base)
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, HubInboxEntry{}, false, err
	}
	fail := func(err error) (*hubInboxIndexer, HubInboxEntry, bool, error) {
		f.Close()
		return nil, HubInboxEntry{}, false, err
	}
	st, err := f.Stat()
	if err != nil {
		return fail(err)
	}
	h := hubInboxHash(key)
	got, ok, err := readHubInboxRefs(f, st.Size(), 0, func(r hubInboxRef) bool { return key != "" && r.Dedupe == h })
	if err != nil {
		return fail(err)
	}
	if ok && got.count > 0 {
		if _, err := readHubInboxLine(log, size, got.last); errors.Is(err, errHubInboxIndexStale) {
			ok = false
		} else if err != nil {
			return fail(err)
		}
	}
	ix := &hubInboxIndexer{f: f}
	var covered int64
	if ok {
		ix.count = got.count
		if got.count > 0 {
			covered, ix.last = got.last.end(), got.last.Seq
		}
		// A ref a writer died writing is cut off.
		if whole := hubInboxIndexHeader + got.count*hubInboxRefSize; whole != st.Size() {
			if err := f.Truncate(whole); err != nil {
				return fail(err)
			}
		}
	} else {
		got.kept = nil
	}
	var old HubInboxEntry
	found := false
	for _, r := range got.kept {
		x, err := readHubInboxLine(log, size, r)
		if err != nil {
			return fail(err)
		}
		if x.DedupeKey == key {
			old, found = x, true
			break
		}
	}
	var add []hubInboxRef
	rising := true
	last := ix.last
	err = readHubInboxTail(log, covered, size, func(x HubInboxEntry, off int64, n int) error {
		rising = rising && x.Seq > last
		last = x.Seq
		if !found && key != "" && x.DedupeKey == key {
			old, found = x, true
		}
		add = append(add, hubInboxRefOf(x, off, n))
		return nil
	})
	if err != nil {
		return fail(err)
	}
	if !rising {
		f.Close()
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, HubInboxEntry{}, false, err
		}
		b := make([]byte, size)
		if _, err := log.ReadAt(b, 0); err != nil && !errors.Is(err, io.EOF) {
			return nil, HubInboxEntry{}, false, err
		}
		entries, err := parseHubInbox(b)
		if err != nil {
			return nil, HubInboxEntry{}, false, err
		}
		ix := &hubInboxIndexer{}
		if n := len(entries); n > 0 {
			ix.last = entries[n-1].Seq
		}
		if i := slices.IndexFunc(entries, func(x HubInboxEntry) bool { return x.DedupeKey == key }); key != "" && i >= 0 {
			return ix, entries[i], true, nil
		}
		return ix, HubInboxEntry{}, false, nil
	}
	ix.last = last
	if !ok {
		// Rebuilt whole and put in place at once, so a reader sees the old
		// index or the new one.
		f.Close()
		b := make([]byte, hubInboxIndexHeader+len(add)*hubInboxRefSize)
		copy(b, hubInboxIndexMagic)
		for i, r := range add {
			r.put(b[hubInboxIndexHeader+i*hubInboxRefSize:])
		}
		if err := fsutil.WriteAtomic(path, b); err != nil {
			return nil, HubInboxEntry{}, false, err
		}
		if ix.f, err = os.OpenFile(path, os.O_RDWR, 0); err != nil {
			return nil, HubInboxEntry{}, false, err
		}
		ix.count = int64(len(add))
		return ix, old, found, nil
	}
	if err := ix.append(add...); err != nil {
		ix.close()
		return nil, HubInboxEntry{}, false, err
	}
	return ix, old, found, nil
}

// append adds refs to the end of the index and syncs it.
func (ix *hubInboxIndexer) append(refs ...hubInboxRef) error {
	if len(refs) > 0 {
		ix.last = refs[len(refs)-1].Seq
	}
	if ix.f == nil || len(refs) == 0 {
		return nil
	}
	b := make([]byte, len(refs)*hubInboxRefSize)
	for i, r := range refs {
		r.put(b[i*hubInboxRefSize:])
	}
	if _, err := ix.f.WriteAt(b, hubInboxIndexHeader+ix.count*hubInboxRefSize); err != nil {
		return err
	}
	if err := ix.f.Sync(); err != nil {
		return err
	}
	ix.count += int64(len(refs))
	return nil
}
