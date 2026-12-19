package logs

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(b)
}

// A log grows to the cap, then becomes <name>.1 (replacing an older one)
// and starts again; no file in the directory but the log and its .1.
func TestAppendRotatesAtTheCap(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "logs")
	path := filepath.Join(dir, "watchdog.log")
	line := strings.Repeat("a", 9) // 10 bytes with its newline
	for i := 0; i < 10; i++ {
		if err := appendCapped(path, []byte(line), 30); err != nil {
			t.Fatal(err)
		}
		if st, err := os.Stat(path); err != nil || st.Size() > 30 {
			t.Fatalf("after line %d: %v, size %d over the cap", i, err, st.Size())
		}
	}
	// 10 lines of 10 bytes at a cap of 30: the current file holds the last
	// line, .1 the three before it; older generations are gone.
	if got := read(t, path); got != line+"\n" {
		t.Errorf("current %q", got)
	}
	if got := read(t, path+".1"); got != strings.Repeat(line+"\n", 3) {
		t.Errorf(".1 %q", got)
	}
	entries, _ := os.ReadDir(dir)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if strings.Join(names, ",") != "watchdog.log,watchdog.log.1" {
		t.Errorf("files %v", names)
	}
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", st.Mode().Perm())
	}
}

// Append adds the newline a line lacks, keeps one it has, and lands a line
// longer than the cap in a fresh file.
func TestAppendLines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "logs", "hooks.log")
	for _, l := range []string{"one", "two\n"} {
		if err := Append(path, []byte(l)); err != nil {
			t.Fatal(err)
		}
	}
	if got := read(t, path); got != "one\ntwo\n" {
		t.Fatalf("%q", got)
	}
	big := strings.Repeat("b", 50)
	if err := appendCapped(path, []byte(big), 20); err != nil {
		t.Fatal(err)
	}
	if read(t, path) != big+"\n" || read(t, path+".1") != "one\ntwo\n" {
		t.Errorf("current %q, .1 %q", read(t, path), read(t, path+".1"))
	}
}

// Concurrent appenders rotate once: every line survives whole, in the
// current file or in .1, and the current file stays under the cap.
func TestAppendConcurrentRotatesOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "logs", "summon.log")
	const writers, each, limit = 8, 50, 6000
	// 400 lines of 19 bytes (7600) at a cap of 6000: exactly one rotation.
	var wg sync.WaitGroup
	errs := make(chan error, writers*each)
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < each; i++ {
				if err := appendCapped(path, []byte(fmt.Sprintf("w%02d-line%04d-xxxxx", w, i)), limit); err != nil {
					errs <- err
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	cur, old := read(t, path), read(t, path+".1")
	if int64(len(cur)) > limit || int64(len(old)) > limit {
		t.Fatalf("sizes %d and %d past the cap", len(cur), len(old))
	}
	seen := map[string]int{}
	for _, b := range bytes.Split([]byte(old+cur), []byte("\n")) {
		if len(b) == 0 {
			continue
		}
		if len(b) != 18 || !bytes.HasPrefix(b, []byte("w")) || !bytes.HasSuffix(b, []byte("-xxxxx")) {
			t.Errorf("torn line %q", b)
		}
		seen[string(b)]++
	}
	if len(seen) != writers*each {
		t.Errorf("%d distinct lines, want %d", len(seen), writers*each)
	}
	for l, n := range seen {
		if n != 1 {
			t.Errorf("%s appears %d times", l, n)
		}
	}
}

// Open rotates a file already past the cap before handing it to a child,
// and leaves a smaller one to grow.
func TestOpenRotatesAnOversizedLog(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "logs")
	path := filepath.Join(dir, "claude-02.log")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Repeat("x", 40)), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := openCapped(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprint(f, "y")
	f.Close()
	if _, err := os.Stat(path + ".1"); !os.IsNotExist(err) {
		t.Fatalf("a log under the cap was rotated: %v", err)
	}
	if got := read(t, path); got != strings.Repeat("x", 40)+"y" {
		t.Fatalf("%q", got)
	}
	f, err = openCapped(path, 30)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprint(f, "z")
	f.Close()
	if read(t, path) != "z" || read(t, path+".1") != strings.Repeat("x", 40)+"y" {
		t.Errorf("current %q, .1 %q", read(t, path), read(t, path+".1"))
	}
}
