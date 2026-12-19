package trust

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
)

const otherClaude = `{
  "numStartups": 7,
  "projects": {
    "/elsewhere": {
      "allowedTools": [],
      "hasTrustDialogAccepted": true
    }
  },
  "zLast": "kept"
}
`

const otherCodex = `# the user's config
model = "gpt-6" # inline comment

[projects."/elsewhere"]
trust_level = "trusted" # theirs
`

// seed writes the user's own stores, holding another project each.
func seed(t *testing.T, g Gate) {
	t.Helper()
	writeFile(t, g.Stores.Claude, otherClaude)
	writeFile(t, g.Stores.Codex, otherCodex)
}

func snapshot(t *testing.T, paths ...string) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		out[p] = b
	}
	return out
}

func unchanged(t *testing.T, label string, before map[string][]byte) {
	t.Helper()
	for p, b := range before {
		now, err := os.ReadFile(p)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		if !bytes.Equal(now, b) {
			t.Errorf("%s changed %s:\n%s", label, p, now)
		}
	}
}

func absent(t *testing.T, label string, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s created %s (%v)", label, p, err)
		}
	}
}

// Revoking a linked worktree takes back its main checkout's grant: the book
// drops it, Claude's key reads false and Codex's trusted line is gone with
// its table, the other project, the other keys, and the comments stay as
// they were, Antigravity and Pi get nothing from Args any more, and one log
// line records it. A second revoke is NotGranted.
func TestTrustRevokeUndoesAGrant(t *testing.T) {
	g, home := world(t)
	ctx := context.Background()
	seed(t, g)
	main, wt := repo(t)
	writeFile(t, filepath.Join(wt, ".pi", "settings.json"), "{}")
	codexBefore, _ := os.ReadFile(g.Stores.Codex)
	if _, err := g.Grant(ctx, main, "explicit"); err != nil {
		t.Fatal(err)
	}
	r, err := g.Revoke(ctx, wt)
	if err != nil {
		t.Fatal(err)
	}
	if r != (Revocation{Dir: wt, Root: main, Source: "explicit", Claude: "revoked", Codex: "revoked"}) {
		t.Fatalf("%+v", r)
	}
	for _, k := range []core.Kind{core.Claude, core.Codex, core.Agy, core.Pi} {
		if v := check(t, g, k, wt); v.Trusted {
			t.Errorf("after the revoke %s: %+v", k, v)
		}
	}
	if pi := g.Args(wt, []string{"pi", "--", "b"}); !slices.Equal(pi, []string{"pi", "--", "b"}) {
		t.Errorf("pi argv %q", pi)
	}
	var doc struct {
		NumStartups int                       `json:"numStartups"`
		Projects    map[string]map[string]any `json:"projects"`
		ZLast       string                    `json:"zLast"`
	}
	raw, _ := os.ReadFile(g.Stores.Claude)
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.NumStartups != 7 || doc.ZLast != "kept" || doc.Projects["/elsewhere"]["hasTrustDialogAccepted"] != true || doc.Projects[main]["hasTrustDialogAccepted"] != false {
		t.Errorf("claude store:\n%s", raw)
	}
	if !strings.HasPrefix(string(raw), "{\n  \"numStartups\": 7,\n  \"projects\": {\n    \"/elsewhere\"") {
		t.Errorf("claude key order:\n%s", raw)
	}
	if after, _ := os.ReadFile(g.Stores.Codex); !bytes.Equal(after, codexBefore) {
		t.Errorf("codex store not restored:\n%s", after)
	}
	if b, _ := g.readBook(); len(b.Grants) != 0 {
		t.Errorf("book %+v", b)
	}
	rows := logRows(t, g)
	if len(rows) != 2 || rows[1]["action"] != "revoke" || rows[1]["root"] != main || rows[1]["dir"] != wt || rows[1]["claude"] != "revoked" || rows[1]["codex"] != "revoked" || rows[1]["source"] != "explicit" {
		t.Errorf("log %v", rows)
	}
	var ng NotGranted
	if _, err := g.Revoke(ctx, main); !errors.As(err, &ng) || ng.Root != main {
		t.Errorf("a second revoke: %v", err)
	}
	if _, err := g.PreviewRevoke(filepath.Join(home, "never")); !errors.As(err, &ng) {
		t.Errorf("a preview of an ungranted dir: %v", err)
	}
	if rows := logRows(t, g); len(rows) != 2 {
		t.Errorf("a failed revoke logged: %v", rows)
	}
}

// A grant whose store entries the user already removed, of a directory
// deleted since, is revoked by its path as written: both stores report
// absent and are left byte for byte, and the book drops it.
func TestTrustRevokeOfADeletedRootWithAbsentEntries(t *testing.T) {
	g, home := world(t)
	ctx := context.Background()
	plain := mkdir(t, home, "notes")
	if _, err := g.Grant(ctx, plain, "explicit"); err != nil {
		t.Fatal(err)
	}
	seed(t, g) // the user's stores, without the grant's keys
	if err := os.RemoveAll(plain); err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, g.Stores.Claude, g.Stores.Codex)
	r, err := g.Revoke(ctx, plain)
	if err != nil || r != (Revocation{Dir: plain, Root: plain, Source: "explicit", Claude: "absent", Codex: "absent"}) {
		t.Fatalf("%+v %v", r, err)
	}
	unchanged(t, "a revoke of absent entries", before)
	absent(t, "a revoke of absent entries", g.Stores.Claude+".lock")
	if b, _ := g.readBook(); len(b.Grants) != 0 {
		t.Errorf("book %+v", b)
	}
}

// A user's own "untrusted" in Codex is theirs: a revoke leaves it and
// reports Codex absent.
func TestTrustRevokeKeepsTheUsersNo(t *testing.T) {
	g, home := world(t)
	ctx := context.Background()
	dir := mkdir(t, home, "r")
	gitInit(t, dir)
	if _, err := g.Grant(ctx, dir, "explicit"); err != nil {
		t.Fatal(err)
	}
	writeFile(t, g.Stores.Codex, "[projects.\""+dir+"\"]\ntrust_level = \"untrusted\" # mine\n")
	before := snapshot(t, g.Stores.Codex)
	r, err := g.Revoke(ctx, dir)
	if err != nil || r.Codex != "absent" || r.Claude != "revoked" {
		t.Fatalf("%+v %v", r, err)
	}
	unchanged(t, "a revoke over the user's no", before)
}

// A store the revoke cannot edit fails it before the book changes: the
// grant stays, so a revoke after the fix finishes the job.
func TestTrustRevokeThatFailsKeepsTheGrant(t *testing.T) {
	g, home := world(t)
	ctx := context.Background()
	dir := mkdir(t, home, "r")
	gitInit(t, dir)
	if _, err := g.Grant(ctx, dir, "explicit"); err != nil {
		t.Fatal(err)
	}
	inline := "[projects]\n\"" + dir + "\" = { trust_level = \"trusted\" }\n"
	writeFile(t, g.Stores.Codex, inline)
	if _, err := g.PreviewRevoke(dir); err == nil || !strings.Contains(err.Error(), "by hand") {
		t.Fatalf("preview: %v", err)
	}
	if _, err := g.Revoke(ctx, dir); err == nil || !strings.Contains(err.Error(), "codex") {
		t.Fatalf("revoke: %v", err)
	}
	if b, _ := g.readBook(); len(b.Grants) != 1 {
		t.Fatalf("the failed revoke dropped the grant: %+v", b)
	}
	writeFile(t, g.Stores.Codex, "[projects.\""+dir+"\"]\ntrust_level = \"trusted\"\n")
	r, err := g.Revoke(ctx, dir)
	if err != nil || r.Claude != "absent" || r.Codex != "revoked" {
		t.Fatalf("the retry: %+v %v", r, err)
	}
}

// A preview reports what each store would get and writes nothing: the book
// and both stores keep their bytes, and no log line is added.
func TestTrustPreviewRevokeWritesNothing(t *testing.T) {
	g, home := world(t)
	ctx := context.Background()
	seed(t, g)
	dir := mkdir(t, home, "r")
	gitInit(t, dir)
	if _, err := g.Grant(ctx, dir, "explicit"); err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, g.bookPath(), g.Stores.Claude, g.Stores.Codex, g.logPath())
	r, err := g.PreviewRevoke(dir)
	if err != nil || r != (Revocation{Dir: dir, Root: dir, Source: "explicit", Claude: "revoked", Codex: "revoked"}) {
		t.Fatalf("%+v %v", r, err)
	}
	unchanged(t, "a preview", before)
	absent(t, "a preview", g.Stores.Claude+".lock")
}

// A revoke under a root still declared says the next Epic or summon there
// grants it again; once the root is gone, no note.
func TestTrustRevokeNotesARootThatStillCovers(t *testing.T) {
	g, home := world(t)
	ctx := context.Background()
	side := mkdir(t, home, "side")
	dir := mkdir(t, side, "app")
	if _, err := g.AddRoots(ctx, side); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Grant(ctx, dir, "root:"+side); err != nil {
		t.Fatal(err)
	}
	r, err := g.Revoke(ctx, dir)
	if err != nil || !strings.Contains(r.Note, side+" is still a declared trust root") || !strings.Contains(r.Note, "corex trust root remove "+side) {
		t.Fatalf("%+v %v", r, err)
	}
	if _, err := g.RemoveRoots(ctx, false, side); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Grant(ctx, dir, "explicit"); err != nil {
		t.Fatal(err)
	}
	if r, err := g.Revoke(ctx, dir); err != nil || r.Note != "" {
		t.Fatalf("%+v %v", r, err)
	}
}

// List reports each grant with its live state, reading only: Claude's and
// Codex's key for the root itself, whether the directory still exists,
// not_git outside git, and for a root's grant whether that root is still
// declared. It takes no lock and writes nothing, not even a lock file.
func TestTrustListReadsEachStoreAndWritesNothing(t *testing.T) {
	g, home := world(t)
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	side := mkdir(t, home, "side")
	gone := filepath.Join(home, "gone")
	repoDir := mkdir(t, side, "app")
	gitInit(t, repoDir)
	other := mkdir(t, home, "other")
	gitInit(t, other)
	plain := mkdir(t, home, "notes")
	b := book{
		Grants: []Grant{
			{Root: repoDir, Source: "root:" + side, At: at},
			{Root: other, Source: "explicit", At: at},
			{Root: plain, Source: "root:" + gone, At: at},
			{Root: gone, Source: "explicit", At: at},
		},
		Roots: []Root{{Path: side, At: at}},
	}
	raw, _ := json.Marshal(b)
	writeFile(t, g.bookPath(), string(raw))
	writeFile(t, g.Stores.Claude, `{"projects": {"`+repoDir+`": {"hasTrustDialogAccepted": true}, "`+other+`": {"hasTrustDialogAccepted": false}}}`)
	writeFile(t, g.Stores.Codex, "[projects.\""+repoDir+"\"]\ntrust_level = \"trusted\"\n[projects.\""+other+"\"]\ntrust_level = \"untrusted\"\n")
	before := snapshot(t, g.bookPath(), g.Stores.Claude, g.Stores.Codex)
	got, err := g.List()
	if err != nil {
		t.Fatal(err)
	}
	yes, no := true, false
	want := []GrantState{
		{Root: repoDir, Source: "root:" + side, At: at, Exists: true, Claude: "trusted", Codex: "trusted", RootDeclared: &yes},
		{Root: other, Source: "explicit", At: at, Exists: true, Claude: "absent", Codex: "untrusted"},
		{Root: plain, Source: "root:" + gone, At: at, Exists: true, Claude: "absent", Codex: "not_git", RootDeclared: &no},
		{Root: gone, Source: "explicit", At: at, Claude: "absent", Codex: "absent"},
	}
	if len(got) != len(want) {
		t.Fatalf("%+v", got)
	}
	for i := range want {
		w, g := want[i], got[i]
		if g.Root != w.Root || g.Source != w.Source || !g.At.Equal(w.At) || g.Exists != w.Exists || g.Claude != w.Claude || g.Codex != w.Codex ||
			(g.RootDeclared == nil) != (w.RootDeclared == nil) || (g.RootDeclared != nil && *g.RootDeclared != *w.RootDeclared) {
			t.Errorf("item %d: %+v, want %+v", i, g, w)
		}
	}
	unchanged(t, "list", before)
	absent(t, "list", g.lockPath(), g.Stores.Claude+".lock", g.logPath(), filepath.Dir(g.logPath()))
	writeFile(t, g.Stores.Codex, "trust_level = \n")
	if _, err := g.List(); err == nil || !strings.Contains(err.Error(), "codex") {
		t.Errorf("an unreadable codex store: %v", err)
	}
}

// Removing a root lists the grants it made and keeps them; with revoke it
// revokes exactly those (source root:<that root>), not an explicit grant
// under it or another root's, noting a parent root that still covers one;
// the preview writes nothing.
func TestTrustRootRemoveRevokesOnlyItsGrants(t *testing.T) {
	g, home := world(t)
	ctx := context.Background()
	src := mkdir(t, home, "src")
	team := mkdir(t, src, "team")
	far := mkdir(t, home, "far")
	a, b := mkdir(t, team, "a"), mkdir(t, team, "b")
	mine := mkdir(t, team, "mine")
	z := mkdir(t, far, "z")
	if _, err := g.AddRoots(ctx, team, far); err != nil {
		t.Fatal(err)
	}
	for dir, source := range map[string]string{a: "root:" + team, b: "root:" + team, mine: "explicit", z: "root:" + far} {
		if _, err := g.Grant(ctx, dir, source); err != nil {
			t.Fatal(err)
		}
	}
	kept, err := g.PreviewRemoveRoots(false, team)
	if err != nil || len(kept.Roots) != 1 || len(kept.Grants) != 2 || kept.Grants[0].Claude != "" {
		t.Fatalf("%+v %v", kept, err)
	}
	if _, err := g.AddRoots(ctx, src); err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, g.bookPath(), g.Stores.Claude, g.Stores.Codex, g.logPath())
	preview, err := g.PreviewRemoveRoots(true, team)
	if err != nil || len(preview.Grants) != 2 {
		t.Fatalf("%+v %v", preview, err)
	}
	unchanged(t, "a preview", before)
	rm, err := g.RemoveRoots(ctx, true, team)
	if err != nil {
		t.Fatal(err)
	}
	roots := []string{}
	for _, r := range rm.Roots {
		roots = append(roots, r.Path)
	}
	if !slices.Equal(roots, []string{far, src}) || len(rm.Grants) != 2 {
		t.Fatalf("%+v", rm)
	}
	for _, r := range rm.Grants {
		if (r.Root != a && r.Root != b) || r.Source != "root:"+team || r.Claude != "revoked" || r.Codex != "absent" || !strings.Contains(r.Note, src+" is still a declared trust root") {
			t.Errorf("%+v", r)
		}
	}
	bk, _ := g.readBook()
	var left []string
	for _, gr := range bk.Grants {
		left = append(left, gr.Root)
	}
	if slices.Sort(left); !slices.Equal(left, []string{z, mine}) {
		t.Errorf("grants left %v", left)
	}
	if trusted := check(t, g, core.Claude, mine); !trusted.Trusted {
		t.Errorf("the explicit grant lost its trust: %+v", trusted)
	}
	rows := logRows(t, g)
	if n := len(rows); n != 6 || rows[4]["action"] != "revoke" || rows[5]["action"] != "revoke" || rows[4]["dir"] != nil {
		t.Errorf("log %v", rows)
	}
}

// A directory granted on its own before a parent became a repository is
// still revoked by naming it, though its project root is now the parent's.
func TestTrustRevokeFindsAGrantMadeBeforeItsRepository(t *testing.T) {
	g, home := world(t)
	ctx := context.Background()
	parent := mkdir(t, home, "p")
	dir := mkdir(t, parent, "notes")
	if _, err := g.Grant(ctx, dir, "explicit"); err != nil {
		t.Fatal(err)
	}
	gitInit(t, parent)
	r, err := g.Revoke(ctx, dir)
	if err != nil || r.Root != dir || r.Claude != "revoked" {
		t.Fatalf("%+v %v", r, err)
	}
	var ng NotGranted
	if _, err := g.Revoke(ctx, dir); !errors.As(err, &ng) || ng.Root != parent {
		t.Fatalf("a second revoke: %v", err)
	}
}
