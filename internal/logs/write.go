// Package logs owns corex's runtime logs under <state>/logs: appending to
// them with a size cap and one rotated generation, and reading, filtering,
// and exporting them redacted without writing anything under the state
// directory.
package logs

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/loaful/corex/internal/fsutil"
)

// Cap is the most bytes a log grows to before Append rotates it: its
// previous generation is kept as <name>.1, replacing an older one.
const Cap = 4 << 20

// RotatedSuffix ends a log's previous generation.
const RotatedSuffix = ".1"

// lockWait bounds how long a writer waits for another to finish its line.
// The lock is held only to stat, rename, and write one line.
const lockWait = 2 * time.Second

// openWait is lockWait for Open, whose caller starts a process and holds other
// locks meanwhile. The lock is wanted only to rotate, and a rotation missed now
// is left to the next writer.
const openWait = 100 * time.Millisecond

// Append adds line (a newline is added when it lacks one) to the log at
// path, creating its directory and the file (0600) when absent. When the
// line would take the file past Cap, the file first becomes <path>.1. One
// lock on the log's directory serialises every appender and rotation, so
// concurrent appenders rotate once and no line is torn or lost from the
// current file; a lock not had in time appends without rotating.
func Append(path string, line []byte) error { return appendCapped(path, line, Cap, lockWait) }

// Open is the log at path opened for appending (created 0600), for a child
// process to write to: when it is already past Cap it is first rotated to
// <path>.1, so a long-lived writer starts on a bounded file.
func Open(path string) (*os.File, error) { return openCapped(path, Cap, openWait) }

func appendCapped(path string, line []byte, limit int64, wait time.Duration) error {
	if n := len(line); n == 0 || line[n-1] != '\n' {
		line = append(line[:n:n], '\n')
	}
	write := func() error {
		f, err := openAppend(path)
		if err != nil {
			return err
		}
		if _, err := f.Write(line); err != nil {
			f.Close()
			return err
		}
		return f.Close()
	}
	return withLock(path, wait, func() error {
		if err := rotateIfOver(path, limit, int64(len(line))); err != nil {
			return err
		}
		return write()
	}, write)
}

func openCapped(path string, limit int64, wait time.Duration) (*os.File, error) {
	var f *os.File
	open := func() (err error) {
		f, err = openAppend(path)
		return err
	}
	err := withLock(path, wait, func() error {
		if err := rotateIfOver(path, limit, 1); err != nil {
			return err
		}
		return open()
	}, open)
	return f, err
}

func openAppend(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
}

// rotateIfOver renames path to path.1 when adding next bytes to it would
// take it past limit. An empty file is never rotated, so a line longer than
// limit still lands.
func rotateIfOver(path string, limit, next int64) error {
	st, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() || st.Size() == 0 || st.Size()+next <= limit {
		return nil
	}
	if err := os.Rename(path, path+RotatedSuffix); err != nil {
		return fmt.Errorf("rotate %s: %w", path, err)
	}
	return nil
}

// withLock runs fn under an exclusive lock on the log's directory itself,
// so no lock file appears among the logs. When the lock cannot be had in
// wait (a writer stuck holding it), it runs unlocked instead, which writes
// with O_APPEND and never rotates: a line is never dropped and a child's
// launch never fails for the lock.
func withLock(path string, wait time.Duration, fn, unlocked func() error) error {
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	unlock, err := fsutil.FlockDir(ctx, filepath.Dir(path))
	if err != nil {
		return unlocked()
	}
	defer unlock()
	return fn()
}
