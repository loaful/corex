package transcript

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/loaful/corex/internal/core"
)

const defaultMaxCacheEntries = 256

type pathKey struct {
	base    string
	kind    core.Kind
	session string
}

type tailKey struct {
	path string
	kind core.Kind
	k    int
}

type fileStamp struct {
	exists  bool
	size    int64
	modTime time.Time
}

type tailStamp struct {
	main fileStamp
	wal  fileStamp
}

type cachedTail struct {
	stamp tailStamp
	tail  core.Tail
}

// Cache caches resolved transcript file paths and stat-validated parsed tails.
// It is safe for concurrent use; package-level Read and ReadPath remain stateless.
type Cache struct {
	mu         sync.Mutex
	maxEntries int
	paths      map[pathKey]string
	tails      map[tailKey]cachedTail
}

// NewCache returns an empty Cache with the default size bound.
func NewCache() *Cache {
	return &Cache{maxEntries: defaultMaxCacheEntries}
}

func (c *Cache) limit() int {
	if c.maxEntries > 0 {
		return c.maxEntries
	}
	return defaultMaxCacheEntries
}

// Read returns the last k rows of session's transcript for kind under dirs,
// reusing cached resolved paths and stat-validated tails when unchanged.
func (c *Cache) Read(ctx context.Context, dirs core.Dirs, kind core.Kind, session string, k int) (core.Tail, bool, error) {
	glob := pattern(dirs, kind, session)
	if session == "" || glob == "" {
		return core.Tail{}, false, nil
	}
	if kind == core.Agy {
		// Antigravity's pattern is already an exact path; no glob needed.
		return c.ReadPath(ctx, glob, kind, k)
	}
	switch kind {
	case core.Claude, core.Codex, core.Pi:
	default:
		return core.Tail{}, false, nil
	}

	pk := pathKey{base: baseDir(dirs, kind), kind: kind, session: session}
	path, info, ok, err := c.resolvePath(pk, glob)
	if err != nil || !ok {
		return core.Tail{}, false, err
	}
	return c.readPathWithInfo(ctx, path, kind, k, info)
}

// ReadPath returns the last k rows of a specific transcript file path for kind,
// reusing a cached tail when the file's Size and ModTime (and -wal for Agy)
// have not changed.
func (c *Cache) ReadPath(ctx context.Context, path string, kind core.Kind, k int) (core.Tail, bool, error) {
	if path == "" {
		return core.Tail{}, false, nil
	}
	switch kind {
	case core.Claude, core.Codex, core.Pi, core.Agy:
	default:
		return core.Tail{}, false, nil
	}
	return c.readPathWithInfo(ctx, path, kind, k, nil)
}

func (c *Cache) resolvePath(pk pathKey, glob string) (string, os.FileInfo, bool, error) {
	c.mu.Lock()
	cached, found := c.paths[pk]
	c.mu.Unlock()

	if found {
		if info, err := os.Stat(cached); err == nil {
			return cached, info, true, nil
		}
		// Evict stale path entry and fall back to globbing.
		c.mu.Lock()
		if cur, ok := c.paths[pk]; ok && cur == cached {
			delete(c.paths, pk)
		}
		c.mu.Unlock()
	}

	matches, err := filepath.Glob(glob)
	if err != nil || len(matches) == 0 {
		return "", nil, false, err
	}
	path := newest(matches)
	c.mu.Lock()
	if c.paths == nil {
		c.paths = make(map[pathKey]string)
	}
	if _, exists := c.paths[pk]; !exists && len(c.paths) >= c.limit() {
		for k := range c.paths {
			delete(c.paths, k)
			break
		}
	}
	c.paths[pk] = path
	c.mu.Unlock()
	return path, nil, true, nil
}

func (c *Cache) readPathWithInfo(ctx context.Context, path string, kind core.Kind, k int, info os.FileInfo) (core.Tail, bool, error) {
	if info == nil {
		var err error
		info, err = os.Stat(path)
		if errors.Is(err, os.ErrNotExist) {
			c.evictTail(tailKey{path: path, kind: kind, k: k})
			return core.Tail{}, false, nil
		}
		if err != nil {
			return core.Tail{}, false, err
		}
	}

	stamp := tailStamp{
		main: fileStamp{exists: true, size: info.Size(), modTime: info.ModTime()},
	}
	if kind == core.Agy {
		if walInfo, err := os.Stat(path + "-wal"); err == nil {
			stamp.wal = fileStamp{exists: true, size: walInfo.Size(), modTime: walInfo.ModTime()}
		}
	}

	tk := tailKey{path: path, kind: kind, k: k}
	c.mu.Lock()
	if entry, ok := c.tails[tk]; ok && sameTailStamp(entry.stamp, stamp) {
		cloned := cloneTail(entry.tail)
		c.mu.Unlock()
		return cloned, true, nil
	}
	c.mu.Unlock()

	tail, ok, err := ReadPath(ctx, path, kind, k)
	if err != nil || !ok {
		return tail, ok, err
	}

	c.mu.Lock()
	if c.tails == nil {
		c.tails = make(map[tailKey]cachedTail)
	}
	if _, exists := c.tails[tk]; !exists && len(c.tails) >= c.limit() {
		for k := range c.tails {
			delete(c.tails, k)
			break
		}
	}
	c.tails[tk] = cachedTail{stamp: stamp, tail: cloneTail(tail)}
	c.mu.Unlock()
	return tail, true, nil
}

func (c *Cache) evictTail(tk tailKey) {
	c.mu.Lock()
	delete(c.tails, tk)
	c.mu.Unlock()
}

func sameFileStamp(a, b fileStamp) bool {
	return a.exists == b.exists && a.size == b.size && a.modTime.Equal(b.modTime)
}

func sameTailStamp(a, b tailStamp) bool {
	return sameFileStamp(a.main, b.main) && sameFileStamp(a.wal, b.wal)
}

func cloneTail(t core.Tail) core.Tail {
	if t.Rows != nil {
		t.Rows = append([]core.Row(nil), t.Rows...)
	}
	if t.Pending != nil {
		t.Pending = append([]core.Row(nil), t.Pending...)
	}
	return t
}
