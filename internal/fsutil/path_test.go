package fsutil

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResolvePathAndContainment(t *testing.T) {
	root, err := ResolvePath(t.TempDir())
	if err != nil {
		t.Fatalf("ResolvePath(TempDir): %v", err)
	}
	sub := filepath.Join(root, "sub", "deep")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	sibling, err := ResolvePath(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// Sibling with shared string prefix (e.g. /tmp/foo vs /tmp/foo-bar).
	parent := filepath.Dir(root)
	prefixedSibling := filepath.Join(parent, filepath.Base(root)+"-sibling")
	if err := os.MkdirAll(prefixedSibling, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(prefixedSibling) })

	linkIn := filepath.Join(root, "link-in")
	if err := os.Symlink(sub, linkIn); err != nil {
		t.Fatal(err)
	}
	linkOut := filepath.Join(root, "link-out")
	if err := os.Symlink(sibling, linkOut); err != nil {
		t.Fatal(err)
	}
	linkRoot := filepath.Join(sibling, "link-root")
	if err := os.Symlink(root, linkRoot); err != nil {
		t.Fatal(err)
	}

	if _, err := ResolvePath(""); err == nil {
		t.Error("ResolvePath(\"\") = nil, want error")
	}

	// Empty and relative path guards.
	for _, tc := range []struct {
		name string
		got  bool
	}{
		{"RelWithin empty root", ContainsPath("", root)},
		{"RelWithin empty path", ContainsPath(root, "")},
		{"RelWithin relative root", ContainsPath("relative", root)},
		{"RelWithin relative path", ContainsPath(root, "relative")},
		{"StrictlyWithin same", StrictlyWithin(root, root)},
		{"StrictlyWithin sibling prefix", StrictlyWithin(root, prefixedSibling)},
		{"SameOrWithin empty path", SameOrWithin("", root)},
		{"SameOrWithin empty root", SameOrWithin(root, "")},
		{"SameOrWithin relative root", SameOrWithin(root, "relative")},
		{"SameOrWithin symlink escape", SameOrWithin(linkOut, root)},
		{"SameOrWithin sibling prefix", SameOrWithin(prefixedSibling, root)},
		{"SameOrWithin nonexistent", SameOrWithin(filepath.Join(root, "missing"), root)},
		{"DirWithin empty dir", DirWithin("", root)},
		{"DirWithin empty base", DirWithin(root, "")},
		{"DirWithin symlink escape", DirWithin(linkOut, root)},
		{"DirWithin sibling prefix", DirWithin(prefixedSibling, root)},
	} {
		if tc.got {
			t.Errorf("%s: got true, want false", tc.name)
		}
	}

	// Positive containment cases.
	if rel, ok := RelWithin(root, sub); !ok || rel != filepath.Join("sub", "deep") {
		t.Errorf("RelWithin(root, sub) = %q, %v; want sub/deep, true", rel, ok)
	}
	if !ContainsPath(root, root) || !ContainsPath(root, sub) {
		t.Error("ContainsPath failed on equal or child path")
	}
	if !ContainsPath(string(filepath.Separator), root) {
		t.Error("ContainsPath failed for filesystem root")
	}
	if !StrictlyWithin(root, sub) {
		t.Error("StrictlyWithin(root, sub) = false, want true")
	}
	if !SameOrWithin(root, root) || !SameOrWithin(sub, root) || !SameOrWithin(linkIn, root) {
		t.Error("SameOrWithin failed on valid paths")
	}
	if !DirWithin(root, linkRoot) || !DirWithin(sub, linkRoot) || !DirWithin(linkIn, linkRoot) {
		t.Error("DirWithin failed when base is a symlink to root")
	}

	// Relative path passed to DirWithin resolves via Abs + EvalSymlinks.
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(wd) })
	if err := os.Chdir(root); err != nil {
		t.Fatal(err)
	}
	if !DirWithin("sub", ".") {
		t.Error("DirWithin(\"sub\", \".\") = false, want true")
	}
	if DirWithin("link-out", ".") {
		t.Error("DirWithin(\"link-out\", \".\") = true, want false")
	}
}
