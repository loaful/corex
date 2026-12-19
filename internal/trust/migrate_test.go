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
	if got, err := g.LegacyPending(); err != nil || got != filepath.Join(g.State, "trust.json") {
		t.Fatalf("LegacyPending = %q, %v", got, err)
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
	if _, err := g.RemoveRoots(ctx, false, root); err != nil {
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

// A config directory that is the state directory under another name holds
// one book, not two: nothing is retired, and the book stays (review S1-1).
func TestMigrateLegacyKeepsTheOnlyBookWhenBothPathsNameIt(t *testing.T) {
	g, home := world(t)
	g.Config = filepath.Join(t.TempDir(), "corex")
	if err := os.Symlink(g.State, g.Config); err != nil {
		t.Fatal(err)
	}
	root := mkdir(t, home, "src")
	legacyBook(t, g, root)
	if got, err := g.LegacyPending(); err != nil || got != "" {
		t.Fatalf("LegacyPending = %q, %v; want none", got, err)
	}
	if did, err := g.MigrateLegacy(context.Background()); err != nil || did != LegacyNone {
		t.Fatalf("MigrateLegacy = %q, %v", did, err)
	}
	if _, err := g.AddRoots(context.Background(), mkdir(t, home, "other")); err != nil {
		t.Fatal(err)
	}
	if got := rootPaths(t, g); len(got) != 2 || got[0] != root {
		t.Fatalf("roots %v: the one book lost %s", got, root)
	}
}

// A legacy book that cannot be looked up is not taken for none: the write
// fails rather than commit past a book that could later come back
// (review S1-2).
func TestLegacyLookupFailureRefusesTheWrite(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads past directory permissions")
	}
	g, home := world(t)
	root := mkdir(t, home, "src")
	legacyBook(t, g, root)
	if _, err := g.MigrateLegacy(context.Background()); err != nil {
		t.Fatal(err)
	}
	legacyBook(t, g, root) // a move interrupted after the copy
	if err := os.Chmod(g.State, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(g.State, 0o700) })
	if _, err := g.LegacyPending(); err == nil {
		t.Fatal("an unreadable state directory read as no legacy book")
	}
	if _, err := g.RemoveRoots(context.Background(), false, root); err == nil {
		t.Fatal("RemoveRoots committed past a legacy book it could not look up")
	}
	if _, err := g.PreviewRemoveRoots(false, root); err == nil {
		t.Fatal("the preview did not fail as the write does")
	}
}

// A config book that does not decode supersedes nothing: the legacy book is
// kept and the move reported as failed (review S1-3).
func TestUndecodableConfigBookKeepsTheLegacyBook(t *testing.T) {
	g, home := world(t)
	legacyBook(t, g, mkdir(t, home, "src"))
	if err := os.WriteFile(g.bookPath(), []byte("broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if did, err := g.MigrateLegacy(context.Background()); err == nil {
		t.Fatalf("MigrateLegacy = %q, nil over an undecodable config book", did)
	}
	if _, err := os.Stat(filepath.Join(g.State, "trust.json")); err != nil {
		t.Fatalf("the legacy book was removed: %v", err)
	}
}

// A dry run sees the book the write would start from, a legacy one waiting
// to move included, and writes nothing (review S1-4).
func TestPreviewSeesTheBookTheWriteWould(t *testing.T) {
	g, home := world(t)
	root := mkdir(t, home, "src")
	legacyBook(t, g, root)
	left, err := g.PreviewRemoveRoots(false, root)
	if err != nil || len(left.Roots) != 0 {
		t.Fatalf("PreviewRemoveRoots = %v, %v; want the legacy root found and none left", left, err)
	}
	if _, err := os.Stat(filepath.Join(g.State, "trust.json")); err != nil {
		t.Fatalf("the preview moved the legacy book: %v", err)
	}
	gone(t, g.bookPath())
	if got := rootPaths(t, g); len(got) != 0 {
		t.Fatalf("an authorization read consulted the legacy book: %v", got)
	}
	if _, err := g.RemoveRoots(context.Background(), false, root); err != nil {
		t.Fatalf("the write the preview accepted failed: %v", err)
	}
}

// A config book that is a link to the legacy one (a hard link, or a
// symbolic link) is made a file of its own before the legacy name goes, so
// the book outlives the state directory and nothing stale is left there
// (review S1-1, second round).
func TestMigrateLegacySeparatesAConfigBookLinkedToIt(t *testing.T) {
	for name, link := range map[string]func(oldname, newname string) error{
		"hard link":     os.Link,
		"symbolic link": os.Symlink,
	} {
		t.Run(name, func(t *testing.T) {
			g, home := world(t)
			root := mkdir(t, home, "src")
			legacyBook(t, g, root)
			if err := link(filepath.Join(g.State, "trust.json"), g.bookPath()); err != nil {
				t.Fatal(err)
			}
			if did, err := g.MigrateLegacy(context.Background()); err != nil || did != LegacySuperseded {
				t.Fatalf("MigrateLegacy = %q, %v", did, err)
			}
			if _, err := os.Lstat(filepath.Join(g.State, "trust.json")); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("the legacy name stayed: %v", err)
			}
			if fi, err := os.Lstat(g.bookPath()); err != nil || !fi.Mode().IsRegular() {
				t.Fatalf("the config book is not a file of its own: %v %v", fi, err)
			}
			if got := rootPaths(t, g); len(got) != 1 || got[0] != root {
				t.Fatalf("roots %v, want %s kept", got, root)
			}
		})
	}
}

// A config book of JSON null is no book: it supersedes nothing (review
// S1-3, second round).
func TestNullConfigBookKeepsTheLegacyBook(t *testing.T) {
	g, home := world(t)
	legacyBook(t, g, mkdir(t, home, "src"))
	if err := os.WriteFile(g.bookPath(), []byte("null\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if did, err := g.MigrateLegacy(context.Background()); err == nil {
		t.Fatalf("MigrateLegacy = %q, nil over a null config book", did)
	}
	if _, err := os.Stat(filepath.Join(g.State, "trust.json")); err != nil {
		t.Fatalf("the legacy book was removed: %v", err)
	}
	if _, err := g.Roots(); err == nil {
		t.Fatal("a null config book read as an empty one")
	}
}

// With both books there, a preview judges the legacy one as the write does:
// one that does not decode fails both (review S1-4, second round).
func TestPreviewFailsWhereTheWriteFails(t *testing.T) {
	g, home := world(t)
	root := mkdir(t, home, "src")
	if _, err := g.AddRoots(context.Background(), root); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(g.State, "trust.json"), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, perr := g.PreviewRemoveRoots(false, root)
	_, werr := g.RemoveRoots(context.Background(), false, root)
	if perr == nil || werr == nil {
		t.Fatalf("preview %v, write %v: want both to fail on the undecodable legacy book", perr, werr)
	}
	if did, err := g.PreviewLegacy(); err == nil {
		t.Fatalf("PreviewLegacy = %q, nil", did)
	}
}
