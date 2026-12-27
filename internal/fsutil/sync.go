//go:build !nosync

package fsutil

import "os"

// Sync returns once what was written to f outlasts a power cut. Every file
// corex must not lose goes through it. The build tag nosync, which only the
// quick tests (make check) carry, leaves the flush out: macOS makes one flush
// at a time, and suites that run side by side would spend their time waiting
// for each other's.
func Sync(f *os.File) error { return f.Sync() }
