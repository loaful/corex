package fsutil

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// An instance lasts through writes, truncation, and renames, and a file
// created again or copied is another.
func TestInstanceOf(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a")
	of := func(path string) FileInstance {
		t.Helper()
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		x, err := InstanceOf(f)
		if err != nil || x.Ino == 0 {
			t.Fatalf("%s: %+v %v", path, x, err)
		}
		return x
	}
	write := func(path string) {
		t.Helper()
		if err := os.WriteFile(path, []byte("x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(path)
	first := of(path)
	write(path) // truncates it in place
	if got := of(path); got != first {
		t.Errorf("rewritten in place: %+v, want %+v", got, first)
	}
	moved := filepath.Join(dir, "b")
	if err := os.Rename(path, moved); err != nil {
		t.Fatal(err)
	}
	if got := of(moved); got != first {
		t.Errorf("renamed: %+v, want %+v", got, first)
	}
	if err := os.Remove(moved); err != nil {
		t.Fatal(err)
	}
	// Past the clock tick a filesystem may keep birth times in.
	time.Sleep(20 * time.Millisecond)
	write(moved)
	if got := of(moved); got == first {
		t.Errorf("a file created again is the same instance %+v", got)
	}
}
