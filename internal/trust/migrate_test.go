package trust

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// legacyBook writes the book an earlier version kept in the state directory,
// declaring roots.
func legacyBook(t *testing.T, g Gate, roots ...string) {
	t.Helper()
	b := book{Grants: []Grant{}}
	for _, r := range roots {
		b.Roots = append(b.Roots, Root{Path: r, At: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)})
	}
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(g.State, "trust.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func rootPaths(t *testing.T, g Gate) []string {
	t.Helper()
	roots, err := g.Roots()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, r := range roots {
		out = append(out, r.Path)
	}
	return out
}

func gone(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("%s still exists (stat err %v)", path, err)
	}
}

// The book moves out of the state directory once: install setup's
// MigrateLegacy copies it to the config directory and deletes the original.
func TestMigrateLegacyMovesTheBookOnce(t *testing.T) {
	g, home := world(t)
	root := mkdir(t, home, "src")
	legacyBook(t, g, root)
	if got := g.LegacyPending(); got != filepath.Join(g.State, "trust.json") {
		t.Fatalf("LegacyPending = %q", got)
	}
	did, err := g.MigrateLegacy(context.Background())
	if err != nil || did != LegacyMoved {
		t.Fatalf("MigrateLegacy = %q, %v", did, err)
	}
	gone(t, filepath.Join(g.State, "trust.json"))
	if got := rootPaths(t, g); len(got) != 1 || got[0] != root {
		t.Fatalf("roots after the move %v, want [%s]", got, root)
	}
	if did, err := g.MigrateLegacy(context.Background()); err != nil || did != LegacyNone {
		t.Fatalf("second MigrateLegacy = %q, %v", did, err)
	}
}

// A root the user removed after the move stays removed, even when they
// delete the whole config directory: nothing falls back to the state
// directory's book (the defect the Stitch PR #30 version had).
func TestRemovedRootNeverComesBackFromTheLegacyBook(t *testing.T) {
	g, home := world(t)
	root := mkdir(t, home, "src")
	legacyBook(t, g, root)
	ctx := context.Background()
	if _, err := g.MigrateLegacy(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := g.RemoveRoots(ctx, root); err != nil {
		t.Fatal(err)
	}
	if got := rootPaths(t, g); len(got) != 0 {
		t.Fatalf("roots after removal %v", got)
	}
	if err := os.RemoveAll(g.Config); err != nil {
		t.Fatal(err)
	}
	if got := rootPaths(t, g); len(got) != 0 {
		t.Fatalf("the removed root came back after the config directory was deleted: %v", got)
	}
	if _, err := g.AddRoots(ctx, mkdir(t, home, "other")); err != nil {
		t.Fatal(err)
	}
	if got := rootPaths(t, g); len(got) != 1 || got[0] == root {
		t.Fatalf("roots after a new write %v: the removed root came back", got)
	}
}

// With a book already in the config directory (a move interrupted between
// its two steps, or one made by hand) the legacy book is removed unread and
// the config book is kept byte for byte.
func TestMigrateLegacyKeepsAnExistingConfigBook(t *testing.T) {
	g, home := world(t)
	kept := mkdir(t, home, "kept")
	if _, err := g.AddRoots(context.Background(), kept); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(g.bookPath())
	if err != nil {
		t.Fatal(err)
	}
	legacyBook(t, g, mkdir(t, home, "stale"))
	did, err := g.MigrateLegacy(context.Background())
	if err != nil || did != LegacySuperseded {
		t.Fatalf("MigrateLegacy = %q, %v", did, err)
	}
	gone(t, filepath.Join(g.State, "trust.json"))
	after, err := os.ReadFile(g.bookPath())
	if err != nil || string(after) != string(before) {
		t.Fatalf("config book changed:\n%s\nwant\n%s (err %v)", after, before, err)
	}
}

// Reads never consult the legacy book; the first write moves it in before
// it changes anything, so the write keeps what the legacy book held.
func TestReadsIgnoreTheLegacyBookAndTheFirstWriteMovesIt(t *testing.T) {
	g, home := world(t)
	old := mkdir(t, home, "old")
	legacyBook(t, g, old)
	if got := rootPaths(t, g); len(got) != 0 {
		t.Fatalf("a read consulted the legacy book: %v", got)
	}
	if _, err := os.Stat(filepath.Join(g.State, "trust.json")); err != nil {
		t.Fatalf("a read moved the legacy book: %v", err)
	}
	added := mkdir(t, home, "new")
	if _, err := g.AddRoots(context.Background(), added); err != nil {
		t.Fatal(err)
	}
	gone(t, filepath.Join(g.State, "trust.json"))
	if got := rootPaths(t, g); len(got) != 2 || got[0] != old || got[1] != added {
		t.Fatalf("roots after the first write %v, want [%s %s]", got, old, added)
	}
}

// A legacy book that does not decode is neither copied nor deleted, and the
// write that found it fails saying where it is.
func TestUndecodableLegacyBookStaysAndRefusesTheWrite(t *testing.T) {
	g, home := world(t)
	legacy := filepath.Join(g.State, "trust.json")
	if err := os.WriteFile(legacy, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := g.AddRoots(context.Background(), mkdir(t, home, "src")); err == nil {
		t.Fatal("a write replaced a legacy book it could not read")
	}
	if _, err := os.Stat(legacy); err != nil {
		t.Fatalf("the undecodable legacy book was removed: %v", err)
	}
	gone(t, g.bookPath())
}

// No config directory: nothing can be recorded, and nothing is read from a
// relative path.
func TestNoConfigDirectoryRecordsNoTrust(t *testing.T) {
	g, home := world(t)
	g.Config = ""
	if _, err := g.AddRoots(context.Background(), mkdir(t, home, "src")); err == nil {
		t.Fatal("recorded a root with no config directory")
	}
	if got := rootPaths(t, g); len(got) != 0 {
		t.Fatalf("roots %v with no config directory", got)
	}
}
