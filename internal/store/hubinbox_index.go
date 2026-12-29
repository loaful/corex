package store

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"github.com/loaful/corex/internal/fsutil"
)

// A Hub inbox's index lets a read find the lines it needs, and an append
// check its dedupe key and take the next seq, without parsing the log. Two
// files beside inbox.jsonl hold it, both derived from the log and never the
// record:
//
//   - inbox.idx: a 16-byte header, then one fixed-width ref per entry in log
//     order, naming the entry's seq, where its line is, its kind, and hashes
//     of its Epic and dedupe key (a hash only narrows: the line read
//     decides), with a checksum.
//   - inbox.keys: an open-addressed table from dedupe-key hash to the
//     position of its ref, every slot (an empty one too) with a checksum, so
//     an append finds its key in a probe or two.
//
// Only a holder of inbox.lock writes them, a ref after its line is in the
// log (an append syncs its line first; a catch-up indexes whole lines an
// older writer left, synced or not) and a slot after its ref. Neither file
// is synced (one rebuilt whole is put in place through a synced temporary
// file, fsutil.WriteAtomic), and none need be: the writes of a process
// that dies stay in the page cache, which every process sees in the order
// they were made, so a whole last ref (or a slot for it) proves every one
// before it was written. A restart may lose any of them, so each header
// names the boot it was written in, and an index of another boot than the
// running one is not used: it is rebuilt from the log. Every use checks
// them against the log: the last ref must name a whole line holding its
// seq, kind, and keys; each ref and slot a read takes must have its
// checksum, and refs must rise in seq and offset; the key table must hold
// the last ref. A ref is written only by corex, so one with its checksum
// is taken to say what its line holds. Lines past the
// last ref (an older corex appended them, or a writer died between its
// writes) are parsed from the log itself until they are indexed. An index
// absent, torn, or not matching the log is rebuilt whole, and until then a
// read parses the whole log, as before; a log whose seqs do not rise is
// read whole and left unindexed. The log is append-only: only a torn last
// line, which no ref names, is ever cut.

const (
	hubInboxIndexMagic  = "corexhi\x02"
	hubInboxIndexHeader = 16
	hubInboxRefSize     = 48
	hubInboxKeysMagic   = "corexhk\x01"
	hubInboxKeysHeader  = 32
	hubInboxSlotSize    = 24
	hubInboxKeysMinCap  = 64
	// hubInboxRefChunk is the most refs a read takes from the index at once.
	hubInboxRefChunk = 512
	// hubInboxIndexLag is how many entries past its index's last ref a read
	// parses before it indexes them itself (indexHubInbox): a Hub an older
	// corex wrote, or one never indexed, reads through its index again
	// without waiting for its next append.
	hubInboxIndexLag = 32
)

var hubInboxCRC = crc32.MakeTable(crc32.Castagnoli)

// hubInboxBoot names the running boot in an index's headers; with no boot
// to name, no index is written or used.
var hubInboxBoot = sync.OnceValues(func() (uint64, error) {
	id, err := fsutil.BootID()
	if err != nil || id == "" {
		return 0, cmpErr(err, errors.New("no boot id"))
	}
	return hubInboxHash(id), nil
})

// thisBoot reports whether a header's boot b is the running one.
func thisBoot(b []byte) bool {
	boot, err := hubInboxBoot()
	return err == nil && binary.LittleEndian.Uint64(b) == boot
}

// putHubInboxIndexHeader writes an index header naming the running boot.
func putHubInboxIndexHeader(b []byte) error {
	boot, err := hubInboxBoot()
	if err != nil {
		return err
	}
	copy(b, hubInboxIndexMagic)
	binary.LittleEndian.PutUint64(b[8:], boot)
	return nil
}

// errHubInboxIndexStale is an index found not to match its log, or damaged:
// the read is made again from the log alone, and the index is rebuilt.
var errHubInboxIndexStale = errors.New("the Hub inbox index does not match its log")

// hubInboxLogError is a failure to read or parse the log itself, which no
// index can stand in for.
type hubInboxLogError struct{ err error }

func (e hubInboxLogError) Error() string { return e.err.Error() }
func (e hubInboxLogError) Unwrap() error { return e.err }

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

// hubInboxKinds are the kinds a ref names by number. InboxNotice and
// InboxMessage are not among them: a watcher an older corex started, which
// knows no such kind, would find a number for it stale and index the log anew
// at every read.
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

// holds reports whether r is the ref of entry x.
func (r hubInboxRef) holds(x HubInboxEntry) bool {
	return x.Seq == r.Seq && hubInboxKindCode(x.Kind) == r.Kind && hubInboxHash(x.Epic) == r.Epic && hubInboxHash(x.DedupeKey) == r.Dedupe
}

func (r hubInboxRef) put(b []byte) {
	binary.LittleEndian.PutUint64(b[0:], uint64(r.Seq))
	binary.LittleEndian.PutUint64(b[8:], uint64(r.Off))
	binary.LittleEndian.PutUint32(b[16:], r.Len)
	b[20], b[21], b[22], b[23] = r.Kind, 0, 0, 0
	binary.LittleEndian.PutUint64(b[24:], r.Epic)
	binary.LittleEndian.PutUint64(b[32:], r.Dedupe)
	binary.LittleEndian.PutUint32(b[40:], crc32.Checksum(b[:40], hubInboxCRC))
	b[44], b[45], b[46], b[47] = 0, 0, 0, 0
}

// hubInboxRefAt decodes the ref in b; ok is false when its checksum fails.
func hubInboxRefAt(b []byte) (hubInboxRef, bool) {
	if binary.LittleEndian.Uint32(b[40:]) != crc32.Checksum(b[:40], hubInboxCRC) {
		return hubInboxRef{}, false
	}
	return hubInboxRef{
		Seq:    int64(binary.LittleEndian.Uint64(b[0:])),
		Off:    int64(binary.LittleEndian.Uint64(b[8:])),
		Len:    binary.LittleEndian.Uint32(b[16:]),
		Kind:   b[20],
		Epic:   binary.LittleEndian.Uint64(b[24:]),
		Dedupe: binary.LittleEndian.Uint64(b[32:]),
	}, true
}

func hubInboxIndexPath(base string) string { return filepath.Join(base, "inbox.idx") }
func hubInboxKeysPath(base string) string  { return filepath.Join(base, "inbox.keys") }
func hubInboxLogPath(base string) string   { return filepath.Join(base, "inbox.jsonl") }

// removeHubInboxIndex removes base's index, the key table first: a table is
// never left beside an index other than the one it was built from.
func removeHubInboxIndex(base string) error {
	for _, path := range []string{hubInboxKeysPath(base), hubInboxIndexPath(base)} {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// hubInboxIndex is an open inbox.idx holding count whole refs. Each handle is
// goroutine-local so refBuf can be reused across ref reads without allocating.
type hubInboxIndex struct {
	f      *os.File
	size   int64
	count  int64
	refBuf [hubInboxRefSize]byte
}

func (ix *hubInboxIndex) close() {
	if ix != nil {
		ix.f.Close()
	}
}

// openHubInboxIndex opens the index at path with flag; ok is false (and ix
// nil) when there is none or it is not of this format. A ref a writer died
// writing is not counted.
func openHubInboxIndex(path string, flag int) (ix *hubInboxIndex, ok bool, err error) {
	f, err := os.OpenFile(path, flag, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, false, err
	}
	var head [hubInboxIndexHeader]byte
	if st.Size() < hubInboxIndexHeader {
		f.Close()
		return nil, false, nil
	}
	if _, err := f.ReadAt(head[:], 0); err != nil {
		f.Close()
		return nil, false, err
	}
	if string(head[:len(hubInboxIndexMagic)]) != hubInboxIndexMagic || !thisBoot(head[8:]) {
		f.Close()
		return nil, false, nil
	}
	return &hubInboxIndex{f: f, size: st.Size(), count: (st.Size() - hubInboxIndexHeader) / hubInboxRefSize}, true, nil
}

// ref reads the ref at position i.
func (ix *hubInboxIndex) ref(i int64) (hubInboxRef, error) {
	if _, err := ix.f.ReadAt(ix.refBuf[:], hubInboxIndexHeader+i*hubInboxRefSize); err != nil {
		return hubInboxRef{}, err
	}
	r, ok := hubInboxRefAt(ix.refBuf[:])
	if !ok {
		return hubInboxRef{}, errHubInboxIndexStale
	}
	return r, nil
}

// scan calls fn with each ref at positions lo to hi, in order, until fn
// returns false, checking each ref's checksum and that seqs and lines rise.
func (ix *hubInboxIndex) scan(lo, hi int64, fn func(i int64, r hubInboxRef) (bool, error)) error {
	// The first chunk is small, for a read that wants a ref or two.
	var buf []byte
	var prev hubInboxRef
	for at, chunk := lo, int64(16); at < hi; chunk = hubInboxRefChunk {
		n := min(hi-at, chunk)
		if int64(len(buf)) < n*hubInboxRefSize {
			buf = make([]byte, n*hubInboxRefSize)
		}
		b := buf[:n*hubInboxRefSize]
		if _, err := ix.f.ReadAt(b, hubInboxIndexHeader+at*hubInboxRefSize); err != nil {
			return err
		}
		for j := int64(0); j < n; j++ {
			r, ok := hubInboxRefAt(b[j*hubInboxRefSize:])
			if !ok || at+j > lo && (r.Seq <= prev.Seq || r.Off < prev.end()) {
				return errHubInboxIndexStale
			}
			prev = r
			if more, err := fn(at+j, r); err != nil || !more {
				return err
			}
		}
		at += n
	}
	return nil
}

// search is the position of the first ref whose seq is after since (count
// when there is none): seqs rise through an index.
func (ix *hubInboxIndex) search(since int64) (int64, error) {
	lo, hi := int64(0), ix.count
	for lo < hi {
		mid := lo + (hi-lo)/2
		r, err := ix.ref(mid)
		if err != nil {
			return 0, err
		}
		if r.Seq > since {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	return lo, nil
}

// appendRefs adds refs at the end of the index.
func (ix *hubInboxIndex) appendRefs(refs []hubInboxRef) error {
	if len(refs) == 0 {
		return nil
	}
	b := make([]byte, len(refs)*hubInboxRefSize)
	for i, r := range refs {
		r.put(b[i*hubInboxRefSize:])
	}
	at := hubInboxIndexHeader + ix.count*hubInboxRefSize
	if _, err := ix.f.WriteAt(b, at); err != nil {
		return err
	}
	ix.count += int64(len(refs))
	ix.size = at + int64(len(b))
	return nil
}

// last reads the index's last ref and checks it against the log (f, its
// whole lines size long), returning it and the end of the log it covers.
func (ix *hubInboxIndex) last(log *os.File, size int64) (hubInboxRef, int64, error) {
	if ix.count == 0 {
		return hubInboxRef{}, 0, nil
	}
	r, err := ix.ref(ix.count - 1)
	if err != nil {
		return hubInboxRef{}, 0, err
	}
	if _, err := readHubInboxLine(log, size, r); err != nil {
		return hubInboxRef{}, 0, err
	}
	return r, r.end(), nil
}

// readHubInboxLine reads and decodes the line ref r names in the log f of
// size size, checking it is a whole line holding r's entry.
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
	if err := json.Unmarshal(b, &x); err != nil || !r.holds(x) {
		return HubInboxEntry{}, errHubInboxIndexStale
	}
	return x, nil
}

// hubInboxKeys is an open inbox.keys of cap slots. Each handle is
// goroutine-local so slotBuf can be reused across probes without allocating.
type hubInboxKeys struct {
	f       *os.File
	cap     int64
	slotBuf [hubInboxSlotSize]byte
}

func (k *hubInboxKeys) close() {
	if k != nil {
		k.f.Close()
	}
}

func putHubInboxKeysHeader(b []byte, capacity int64) error {
	boot, err := hubInboxBoot()
	if err != nil {
		return err
	}
	copy(b, hubInboxKeysMagic)
	binary.LittleEndian.PutUint64(b[8:], uint64(capacity))
	binary.LittleEndian.PutUint64(b[16:], boot)
	binary.LittleEndian.PutUint32(b[24:], crc32.Checksum(b[:24], hubInboxCRC))
	b[28], b[29], b[30], b[31] = 0, 0, 0, 0
	return nil
}

// putHubInboxSlot writes a slot: the hash and position+1 of a ref, or 0, 0
// for an empty slot, with its checksum (an empty slot has one too, so a
// slot damaged to zeros is not taken for empty).
func putHubInboxSlot(b []byte, h uint64, pos1 int64) {
	binary.LittleEndian.PutUint64(b[0:], h)
	binary.LittleEndian.PutUint64(b[8:], uint64(pos1))
	binary.LittleEndian.PutUint32(b[16:], crc32.Checksum(b[:16], hubInboxCRC)^0x5a5a5a5a)
	b[20], b[21], b[22], b[23] = 0, 0, 0, 0
}

// openHubInboxKeys opens the key table at path with flag; ok is false (and
// k nil) when there is none or it is not of this format.
func openHubInboxKeys(path string, flag int) (*hubInboxKeys, bool, error) {
	f, err := os.OpenFile(path, flag, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	var head [hubInboxKeysHeader]byte
	st, err := f.Stat()
	if err == nil && st.Size() >= hubInboxKeysHeader {
		_, err = f.ReadAt(head[:], 0)
	}
	if err != nil {
		f.Close()
		return nil, false, err
	}
	capacity := int64(binary.LittleEndian.Uint64(head[8:]))
	if st.Size() < hubInboxKeysHeader || string(head[:8]) != hubInboxKeysMagic ||
		binary.LittleEndian.Uint32(head[24:]) != crc32.Checksum(head[:24], hubInboxCRC) || !thisBoot(head[16:]) ||
		capacity < hubInboxKeysMinCap || capacity&(capacity-1) != 0 || st.Size() != hubInboxKeysHeader+capacity*hubInboxSlotSize {
		f.Close()
		return nil, false, nil
	}
	return &hubInboxKeys{f: f, cap: capacity}, true, nil
}

// probe calls fn with the position of each ref the table files under hash
// h, in probe order, until fn returns false or the probe reaches an empty
// slot, whose index it returns (-1 when fn stopped it).
func (k *hubInboxKeys) probe(h uint64, fn func(pos int64) (bool, error)) (int64, error) {
	b := k.slotBuf[:]
	for n, i := int64(0), int64(h&uint64(k.cap-1)); n < k.cap; n, i = n+1, (i+1)&(k.cap-1) {
		if _, err := k.f.ReadAt(b, hubInboxKeysHeader+i*hubInboxSlotSize); err != nil {
			return -1, err
		}
		if binary.LittleEndian.Uint32(b[16:]) != crc32.Checksum(b[:16], hubInboxCRC)^0x5a5a5a5a {
			return -1, errHubInboxIndexStale
		}
		sh, pos1 := binary.LittleEndian.Uint64(b[0:]), int64(binary.LittleEndian.Uint64(b[8:]))
		if pos1 == 0 {
			return i, nil
		}
		if sh != h {
			continue
		}
		if more, err := fn(pos1 - 1); err != nil || !more {
			return -1, err
		}
	}
	return -1, errHubInboxIndexStale // a table with no empty slot
}

// holdsRef reports whether the table files position pos under hash h.
func (k *hubInboxKeys) holdsRef(h uint64, pos int64) (bool, error) {
	found := false
	_, err := k.probe(h, func(p int64) (bool, error) {
		found = p == pos
		return !found, nil
	})
	return found, err
}

// insert files refs, from position first, in the table.
func (k *hubInboxKeys) insert(refs []hubInboxRef, first int64) error {
	var b [hubInboxSlotSize]byte
	for i, r := range refs {
		at, err := k.probe(r.Dedupe, func(int64) (bool, error) { return true, nil })
		if err != nil {
			return err
		}
		putHubInboxSlot(b[:], r.Dedupe, first+int64(i)+1)
		if _, err := k.f.WriteAt(b[:], hubInboxKeysHeader+at*hubInboxSlotSize); err != nil {
			return err
		}
	}
	return nil
}

// hubInboxKeysCap is the capacity a table of n refs is built with: at most
// half full.
func hubInboxKeysCap(n int64) int64 {
	c := int64(hubInboxKeysMinCap)
	for c < 2*(n+1) {
		c *= 2
	}
	return c
}

// buildHubInboxKeys writes, in place of base's key table, one filing the
// refs of ix (read and checked whole) and opens it.
func buildHubInboxKeys(base string, ix *hubInboxIndex) (*hubInboxKeys, error) {
	capacity := hubInboxKeysCap(ix.count)
	b := make([]byte, hubInboxKeysHeader+capacity*hubInboxSlotSize)
	if err := putHubInboxKeysHeader(b, capacity); err != nil {
		return nil, err
	}
	for i := int64(0); i < capacity; i++ {
		putHubInboxSlot(b[hubInboxKeysHeader+i*hubInboxSlotSize:], 0, 0)
	}
	err := ix.scan(0, ix.count, func(pos int64, r hubInboxRef) (bool, error) {
		for i := int64(r.Dedupe & uint64(capacity-1)); ; i = (i + 1) & (capacity - 1) {
			s := b[hubInboxKeysHeader+i*hubInboxSlotSize:]
			if binary.LittleEndian.Uint64(s[8:]) == 0 {
				putHubInboxSlot(s, r.Dedupe, pos+1)
				return true, nil
			}
		}
	})
	if err != nil {
		return nil, err
	}
	path := hubInboxKeysPath(base)
	if err := fsutil.WriteAtomic(path, b); err != nil {
		return nil, err
	}
	k, ok, err := openHubInboxKeys(path, os.O_RDWR)
	if err == nil && !ok {
		err = errHubInboxIndexStale
	}
	return k, err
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
// from offset from to size. Its failures are hubInboxLogErrors.
func readHubInboxTail(f *os.File, from, size int64, fn func(x HubInboxEntry, off int64, n int) error) error {
	if from >= size {
		return nil
	}
	b := make([]byte, size-from)
	if _, err := f.ReadAt(b, from); err != nil && !errors.Is(err, io.EOF) {
		return hubInboxLogError{fmt.Errorf("%s: %w", f.Name(), err)}
	}
	if err := scanHubInboxLines(b, from, fn); err != nil {
		return hubInboxLogError{fmt.Errorf("%s: %w", f.Name(), err)}
	}
	return nil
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
// alone takes a new fn from pass. It takes no lock. Through the index it
// reads the refs from the first after since onward, as far as fn wants,
// and the lines of those keep takes, and parses the lines past the last
// ref; when the index is unusable or proves stale it parses the whole log.
// A read that parsed many lines past the index, or found it stale, then
// indexes the log (indexHubInbox). It returns the log it read, the zero
// FileInstance for none.
func readHubInbox(base string, since int64, keep func(hubInboxRef) bool, pass func() func(HubInboxEntry) bool) (fsutil.FileInstance, error) {
	for _, useIndex := range []bool{true, false} {
		log, tail, err := readHubInboxOnce(base, since, keep, pass(), useIndex)
		stale := errors.Is(err, errHubInboxIndexStale)
		if stale || tail >= hubInboxIndexLag {
			indexHubInbox(base, stale)
		}
		if !stale {
			var logErr hubInboxLogError
			if errors.As(err, &logErr) {
				return log, logErr.err
			}
			return log, err
		}
	}
	return fsutil.FileInstance{}, errHubInboxIndexStale
}

// readHubInboxReadOnly reads the inbox in base from its log alone, as
// readHubInbox does, and writes nothing: no index is opened, built, repaired,
// or brought up to the log. It is the read of a preview, which promises to
// change nothing on disk.
func readHubInboxReadOnly(base string, since int64, keep func(hubInboxRef) bool, pass func() func(HubInboxEntry) bool) (fsutil.FileInstance, error) {
	log, _, err := readHubInboxOnce(base, since, keep, pass(), false)
	var logErr hubInboxLogError
	if errors.As(err, &logErr) {
		return log, logErr.err
	}
	return log, err
}

// readHubInboxOnce is one pass of readHubInbox, returning the log it opened
// and how many entries it parsed past the index.
func readHubInboxOnce(base string, since int64, keep func(hubInboxRef) bool, fn func(HubInboxEntry) bool, useIndex bool) (log fsutil.FileInstance, parsed int, err error) {
	var ix *hubInboxIndex
	if useIndex {
		// The index is sized before the log: every line a ref names was
		// synced to the log before the ref was written.
		if got, ok, err := openHubInboxIndex(hubInboxIndexPath(base), os.O_RDONLY); err == nil && ok {
			ix = got
			defer ix.close()
		}
	}
	f, err := os.Open(hubInboxLogPath(base))
	if errors.Is(err, fs.ErrNotExist) {
		return log, 0, nil
	}
	if err != nil {
		return log, 0, err
	}
	defer f.Close()
	if log, err = fsutil.InstanceOf(f); err != nil {
		return log, 0, err
	}
	st, err := f.Stat()
	if err != nil {
		return log, 0, err
	}
	size := st.Size()
	var covered int64
	if ix != nil {
		if _, end, err := ix.last(f, size); err == nil {
			covered = end
		} else {
			ix = nil
		}
	}
	// The lines past the index are parsed before any ref's line is read, so
	// a log too damaged to parse fails the read as it always has.
	var tail []HubInboxEntry
	if err := readHubInboxTail(f, covered, size, func(x HubInboxEntry, _ int64, _ int) error {
		tail = append(tail, x)
		return nil
	}); err != nil {
		return log, 0, err
	}
	if ix != nil {
		start, err := ix.search(since)
		if err != nil {
			return log, len(tail), err
		}
		stopped := false
		err = ix.scan(start, ix.count, func(_ int64, r hubInboxRef) (bool, error) {
			if !keep(r) {
				return true, nil
			}
			x, err := readHubInboxLine(f, size, r)
			if err != nil {
				return false, err
			}
			stopped = !fn(x)
			return !stopped, nil
		})
		if err != nil || stopped {
			return log, len(tail), err
		}
	}
	for _, x := range tail {
		if x.Seq > since && !fn(x) {
			break
		}
	}
	return log, len(tail), nil
}

// readHubInboxKey finds the entry of the inbox in base kept under dedupe
// key key through the key table, taking no lock. usable is false when the
// table or index cannot answer (absent, damaged, behind); the caller then
// reads the refs instead.
func readHubInboxKey(base, key string) (x HubInboxEntry, found, usable bool, err error) {
	ix, ok, err := openHubInboxIndex(hubInboxIndexPath(base), os.O_RDONLY)
	if err != nil || !ok {
		return HubInboxEntry{}, false, false, nil
	}
	defer ix.close()
	k, ok, err := openHubInboxKeys(hubInboxKeysPath(base), os.O_RDONLY)
	if err != nil || !ok {
		return HubInboxEntry{}, false, false, nil
	}
	defer k.close()
	f, err := os.Open(hubInboxLogPath(base))
	if errors.Is(err, fs.ErrNotExist) {
		return HubInboxEntry{}, false, true, nil
	}
	if err != nil {
		return HubInboxEntry{}, false, false, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return HubInboxEntry{}, false, false, err
	}
	size := st.Size()
	last, covered, err := ix.last(f, size)
	if err != nil {
		return HubInboxEntry{}, false, false, nil
	}
	if ix.count > 0 {
		if held, err := k.holdsRef(last.Dedupe, ix.count-1); err != nil || !held {
			return HubInboxEntry{}, false, false, nil
		}
	}
	// The lines past the index are parsed first, hit or miss, so a log too
	// damaged to parse fails the lookup as it fails every read (the caller
	// reads again from the log), and a long tail is indexed.
	var tail HubInboxEntry
	inTail, tailLen := false, 0
	if err := readHubInboxTail(f, covered, size, func(y HubInboxEntry, _ int64, _ int) error {
		tailLen++
		if !inTail && y.DedupeKey == key {
			tail, inTail = y, true
		}
		return nil
	}); err != nil {
		return HubInboxEntry{}, false, false, nil
	}
	if tailLen >= hubInboxIndexLag {
		defer indexHubInbox(base, false)
	}
	h := hubInboxHash(key)
	_, err = k.probe(h, func(pos int64) (bool, error) {
		if pos >= ix.count {
			return true, nil // filed after this read sized the index: in the tail
		}
		r, err := ix.ref(pos)
		if err != nil {
			return false, err
		}
		if r.Dedupe != h {
			return false, errHubInboxIndexStale
		}
		y, err := readHubInboxLine(f, size, r)
		if err != nil {
			return false, err
		}
		x, found = y, y.DedupeKey == key
		return !found, nil
	})
	if err != nil {
		return HubInboxEntry{}, false, false, nil
	}
	if found {
		return x, true, true, nil // the indexed lines come before the tail
	}
	return tail, inTail, true, nil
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
		if err := removeHubInboxIndex(base); err != nil {
			return
		}
	}
	if ix, _, _, err := openHubInboxIndexer(base, f, whole, ""); err == nil {
		ix.close()
	}
}

// hubInboxIndexer is the index of a holder of inbox.lock, brought up to the
// whole log before the holder decides anything.
type hubInboxIndexer struct {
	ix   *hubInboxIndex // nil when the log is not indexed
	keys *hubInboxKeys
	base string
	last int64 // the seq of the log's last entry, 0 for none
}

func (w *hubInboxIndexer) close() {
	w.ix.close()
	w.keys.close()
}

// openHubInboxIndexer brings the index in base up to the log (open in log,
// its whole lines size long) and finds the entry kept under dedupe key key
// ("" for no search). It indexes the lines past the last ref, and rebuilds
// an index it cannot read or that does not match the log. A log whose seqs
// do not rise (one edited by hand) is read whole and left unindexed
// (unindexedHubInbox). A failure of the log itself is a hubInboxLogError;
// errHubInboxIndexStale is an index found damaged past its last ref.
func openHubInboxIndexer(base string, log *os.File, size int64, key string) (*hubInboxIndexer, HubInboxEntry, bool, error) {
	if _, err := hubInboxBoot(); err != nil {
		return unindexedHubInbox(base, log, size, key)
	}
	w := &hubInboxIndexer{base: base}
	fail := func(err error) (*hubInboxIndexer, HubInboxEntry, bool, error) {
		w.close()
		return nil, HubInboxEntry{}, false, err
	}
	ix, ok, err := openHubInboxIndex(hubInboxIndexPath(base), os.O_RDWR)
	if err != nil {
		return fail(err)
	}
	var covered int64
	if ok {
		w.ix = ix
		last, end, err := ix.last(log, size)
		switch {
		case errors.Is(err, errHubInboxIndexStale):
			ok = false
		case err != nil:
			return fail(err)
		default:
			covered, w.last = end, last.Seq
		}
		// A ref a writer died writing is cut off.
		if whole := hubInboxIndexHeader + ix.count*hubInboxRefSize; ok && whole != ix.size {
			if err := ix.f.Truncate(whole); err != nil {
				return fail(err)
			}
			ix.size = whole
		}
	}
	if !ok {
		w.ix.close()
		w.ix, w.last = nil, 0
	}
	var add []hubInboxRef
	rising := true
	if err := readHubInboxTail(log, covered, size, func(x HubInboxEntry, off int64, n int) error {
		rising = rising && x.Seq > w.last
		w.last = x.Seq
		add = append(add, hubInboxRefOf(x, off, n))
		return nil
	}); err != nil {
		return fail(err)
	}
	if !rising {
		w.close()
		if err := removeHubInboxIndex(base); err != nil {
			return nil, HubInboxEntry{}, false, err
		}
		return unindexedHubInbox(base, log, size, key)
	}
	if w.ix == nil {
		// Rebuilt whole, the table removed first, and put in place at once,
		// so a reader sees the old index or the new one.
		if err := removeHubInboxIndex(base); err != nil {
			return fail(err)
		}
		b := make([]byte, hubInboxIndexHeader+len(add)*hubInboxRefSize)
		if err := putHubInboxIndexHeader(b); err != nil {
			return fail(err)
		}
		for i, r := range add {
			r.put(b[hubInboxIndexHeader+i*hubInboxRefSize:])
		}
		if err := fsutil.WriteAtomic(hubInboxIndexPath(base), b); err != nil {
			return fail(err)
		}
		if w.ix, ok, err = openHubInboxIndex(hubInboxIndexPath(base), os.O_RDWR); err != nil || !ok {
			return fail(cmpErr(err, errHubInboxIndexStale))
		}
		if w.keys, err = buildHubInboxKeys(base, w.ix); err != nil {
			return fail(err)
		}
	} else {
		before := w.ix.count
		if err := w.ix.appendRefs(add); err != nil {
			return fail(err)
		}
		if err := w.openKeys(before, add); err != nil {
			return fail(err)
		}
	}
	old, found, err := w.byKey(log, size, key)
	if err != nil {
		return fail(err)
	}
	return w, old, found, nil
}

func cmpErr(err, otherwise error) error {
	if err != nil {
		return err
	}
	return otherwise
}

// openKeys opens the key table and files the refs just added (from
// position before), rebuilding the table when it does not hold the refs
// before them or would be more than half full.
func (w *hubInboxIndexer) openKeys(before int64, add []hubInboxRef) error {
	k, ok, err := openHubInboxKeys(hubInboxKeysPath(w.base), os.O_RDWR)
	if err != nil {
		return err
	}
	if ok && before > 0 {
		r, err := w.ix.ref(before - 1)
		if err != nil {
			k.close()
			return err
		}
		held, err := k.holdsRef(r.Dedupe, before-1)
		if err != nil && !errors.Is(err, errHubInboxIndexStale) {
			k.close()
			return err
		}
		ok = held
	}
	if ok && 2*(w.ix.count+1) > k.cap {
		ok = false // grown
	}
	if ok {
		err := k.insert(add, before)
		if err == nil {
			w.keys = k
			return nil
		}
		if !errors.Is(err, errHubInboxIndexStale) {
			k.close()
			return err
		}
	}
	k.close()
	w.keys, err = buildHubInboxKeys(w.base, w.ix)
	return err
}

// byKey is the first entry of the log kept under dedupe key key.
func (w *hubInboxIndexer) byKey(log *os.File, size int64, key string) (HubInboxEntry, bool, error) {
	if key == "" {
		return HubInboxEntry{}, false, nil
	}
	h := hubInboxHash(key)
	var x HubInboxEntry
	found := false
	_, err := w.keys.probe(h, func(pos int64) (bool, error) {
		if pos >= w.ix.count {
			return false, errHubInboxIndexStale
		}
		r, err := w.ix.ref(pos)
		if err != nil {
			return false, err
		}
		if r.Dedupe != h {
			return false, errHubInboxIndexStale
		}
		y, err := readHubInboxLine(log, size, r)
		if err != nil {
			return false, err
		}
		x, found = y, y.DedupeKey == key
		return !found, nil
	})
	return x, found, err
}

// add indexes the entry just appended to the log at off, n bytes long. It
// is best effort: the line is the record, and an index that misses it (or
// holds part of its ref) is brought up to the log by the next writer.
func (w *hubInboxIndexer) add(x HubInboxEntry, off int64, n int) {
	if w.ix == nil {
		return
	}
	r := hubInboxRefOf(x, off, n)
	before := w.ix.count
	if err := w.ix.appendRefs([]hubInboxRef{r}); err != nil {
		return
	}
	if 2*(w.ix.count+1) > w.keys.cap {
		w.keys.close()
		w.keys, _ = buildHubInboxKeys(w.base, w.ix)
		return
	}
	_ = w.keys.insert([]hubInboxRef{r}, before)
}

// unindexedHubInbox is the writer's view of a log read whole, with no
// index: a log whose seqs do not rise, or one whose index cannot be
// written.
func unindexedHubInbox(base string, log *os.File, size int64, key string) (*hubInboxIndexer, HubInboxEntry, bool, error) {
	b := make([]byte, size)
	if _, err := log.ReadAt(b, 0); err != nil && !errors.Is(err, io.EOF) {
		return nil, HubInboxEntry{}, false, hubInboxLogError{err}
	}
	entries, err := parseHubInbox(b)
	if err != nil {
		return nil, HubInboxEntry{}, false, hubInboxLogError{fmt.Errorf("%s: %w", log.Name(), err)}
	}
	w := &hubInboxIndexer{base: base}
	if n := len(entries); n > 0 {
		w.last = entries[n-1].Seq
	}
	if i := slices.IndexFunc(entries, func(x HubInboxEntry) bool { return x.DedupeKey == key }); key != "" && i >= 0 {
		return w, entries[i], true, nil
	}
	return w, HubInboxEntry{}, false, nil
}
