//go:build nosync

package fsutil

import "os"

// Sync leaves f to the operating system (see sync.go).
func Sync(*os.File) error { return nil }
