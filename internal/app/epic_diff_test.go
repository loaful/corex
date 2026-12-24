package app

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/safegit"
	"github.com/loaful/corex/internal/store"
)

func diffGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	argv := append([]string{"-C", dir, "-c", "user.email=t@example.invalid", "-c", "user.name=t"}, args...)
	out, err := exec.Command("git", argv...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// keptSlotWorld is an Epic opened with a slot that is a real worktree of
// its repository on the Epic's branch, holding one commit no remote has,
// one tracked file changed since, and one untracked file.
func keptSlotWorld(t *testing.T) (Env, *gitSlotStub, string, store.SlotAcquisition) {
	t.Helper()
	e, stub, session, _ := openedWithSlot(t)
	all, err := e.Store.SlotAcquisitions()
	if err != nil || len(all) != 1 {
		t.Fatalf("acquisitions %+v %v", all, err)
	}
	a := all[0]
	diffGit(t, a.Repo, "worktree", "add", "-q", "-b", a.Branch, a.Path, a.Base)
	if err := os.WriteFile(filepath.Join(a.Path, "feature.txt"), []byte("first line\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	diffGit(t, a.Path, "add", "feature.txt")
	diffGit(t, a.Path, "commit", "-q", "-m", "add the feature")
	if err := os.WriteFile(filepath.Join(a.Path, "feature.txt"), []byte("first line\nsecond line\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(a.Path, "notes.txt"), []byte("scratch\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return e, stub, session, a
}

func personalEnv() func(string) string {
	return cockpitEnv(map[string]string{"REX_BLOCK": "block:me", "REX_SERVER": fakeServer})
}

// A close git-slot refuses to park over dirty work keeps the slot and says
// what is in it (worktree: dirty and unpushed counts), pointing at epic
// diff; epic diff then lists the dirty paths, the unpushed commit, the
// stat since the branch started and, asked, the patch, cut at its cap,
// all without writing to the worktree's index. Once the slot is released
// there is nothing left to read (not_found).
func TestEpicDiffShowsWhatAKeptSlotHolds(t *testing.T) {
	e, stub, session, a := keptSlotWorld(t)
	stub.set(func(s *stubState) { s.Park = "refuse:dirty" })
	_, slot, err := closeOf(t, e, session, "op-close")
	if err != nil || slot == nil || slot["state"] != "kept" {
		t.Fatalf("the close: %v %v", slot, err)
	}
	wt, _ := slot["worktree"].(map[string]any)
	if wt == nil || wt["dirty"] != float64(2) || wt["unpushed"] != float64(1) || wt["clean"] != false {
		t.Fatalf("the kept slot's worktree status %v", slot)
	}
	if next, _ := slot["next_action"].(string); !strings.Contains(next, "corex epic diff "+session) {
		t.Errorf("next_action %q", next)
	}

	index := diffGit(t, a.Path, "rev-parse", "--git-path", "index")
	if !filepath.IsAbs(index) {
		index = filepath.Join(a.Path, index)
	}
	before, err := os.Stat(index)
	if err != nil {
		t.Fatal(err)
	}
	d, err := asPane(e, "block:me").EpicDiffOf(context.Background(), personalEnv(), EpicDiffRequest{Session: session, Patch: true})
	if err != nil || len(d.Worktrees) != 1 {
		t.Fatalf("epic diff: %+v %v", d, err)
	}
	w := d.Worktrees[0]
	if w.Path != a.Path || w.State != store.AcqKept || w.Base != a.Base || w.Head == "" || w.Error != "" || len(w.Cut) != 0 {
		t.Fatalf("the worktree %+v", w)
	}
	if !slices.Contains(w.Dirty, DirtyPath{Code: " M", Path: "feature.txt"}) || !slices.Contains(w.Dirty, DirtyPath{Code: "??", Path: "notes.txt"}) || len(w.Dirty) != 2 {
		t.Errorf("dirty %+v", w.Dirty)
	}
	if len(w.Unpushed) != 1 || w.Unpushed[0].Subject != "add the feature" || w.Unpushed[0].SHA != w.Head {
		t.Errorf("unpushed %+v", w.Unpushed)
	}
	if w.Stat.Files != 1 || w.Stat.Insertions != 2 || !strings.Contains(w.Stat.Text, "feature.txt") {
		t.Errorf("stat %+v", w.Stat)
	}
	if !strings.Contains(w.Patch, "+second line") || w.Status != (WorktreeStatus{Dirty: 2, Unpushed: 1}) {
		t.Errorf("patch %q status %+v", w.Patch, w.Status)
	}
	if !strings.Contains(d.Markdown, "notes.txt") || !strings.Contains(d.Markdown, "add the feature") {
		t.Errorf("markdown %s", d.Markdown)
	}
	after, err := os.Stat(index)
	if err != nil || !after.ModTime().Equal(before.ModTime()) || after.Size() != before.Size() {
		t.Errorf("epic diff wrote the index: %v -> %v (%v)", before.ModTime(), after.ModTime(), err)
	}

	cut, err := asPane(e, "block:me").EpicDiffOf(context.Background(), personalEnv(), EpicDiffRequest{Session: session, Patch: true, PatchMax: 10})
	if err != nil || len(cut.Worktrees[0].Patch) != 10 || !slices.Contains(cut.Worktrees[0].Cut, "patch") {
		t.Errorf("a patch over its cap: %+v %v", cut.Worktrees, err)
	}
	if _, err := asPane(e, "block:me").EpicDiffOf(context.Background(), personalEnv(), EpicDiffRequest{Session: session, PatchMax: DiffPatchMaxBytes + 1}); err == nil {
		t.Error("a cap over the most was taken")
	}

	diffGit(t, a.Path, "add", "-A")
	diffGit(t, a.Path, "commit", "-q", "-m", "finish")
	stub.set(func(s *stubState) { s.Park = "" })
	if _, slot, err := closeOf(t, e, session, "op-close"); err != nil || slot == nil || slot["state"] != "released" || slot["worktree"] != nil {
		t.Fatalf("the close once settled: %v %v", slot, err)
	}
	if _, err := asPane(e, "block:me").EpicDiffOf(context.Background(), personalEnv(), EpicDiffRequest{Session: session}); !isCode(err, fault.NotFound) {
		t.Errorf("epic diff of a released slot: %v", err)
	}
}

// A worktree whose directory is gone is reported with its error, not
// dropped, and counts as not clean.
func TestEpicDiffReportsAWorktreeItCannotRead(t *testing.T) {
	e, _, session, a := keptSlotWorld(t)
	if err := os.RemoveAll(a.Path); err != nil {
		t.Fatal(err)
	}
	d, err := asPane(e, "block:me").EpicDiffOf(context.Background(), personalEnv(), EpicDiffRequest{Session: session})
	if err != nil || len(d.Worktrees) != 1 || d.Worktrees[0].Error == "" || d.Worktrees[0].Status.Clean || d.Worktrees[0].Status.Error == "" {
		t.Fatalf("epic diff of a missing worktree: %+v %v", d, err)
	}
}

// An Epic worktree opened with no Hub is read by the agent that opened it
// and by the user, never by another agent's session (scopeSlots).
func TestEpicDiffKeepsToTheOperatorsScope(t *testing.T) {
	e, _, session, a := keptSlotWorld(t)
	if a.Hub != "" || a.OpenerSessionID != "session:me" {
		t.Fatalf("the fixture's acquisition %+v", a)
	}
	if d, err := asPane(e, "block:me").EpicDiffOf(context.Background(), personalEnv(), EpicDiffRequest{Session: session}); err != nil || len(d.Worktrees) != 1 {
		t.Fatalf("the agent that opened it: %+v %v", d, err)
	}
	a.OpenerSessionID = "session:someone-else"
	if err := e.Store.PutSlotAcquisition(a); err != nil {
		t.Fatal(err)
	}
	if _, err := asPane(e, "block:me").EpicDiffOf(context.Background(), personalEnv(), EpicDiffRequest{Session: session}); !isCode(err, fault.NotFound) {
		t.Errorf("an agent that did not open it: %v", err)
	}
	if d, err := e.EpicDiffOf(context.Background(), userEnv, EpicDiffRequest{Session: session}); err != nil || len(d.Worktrees) != 1 {
		t.Errorf("the user: %+v %v", d, err)
	}
}

func TestParsePorcelainZ(t *testing.T) {
	got := parsePorcelainZ(" M a.txt\x00R  new.txt\x00old.txt\x00?? b c.txt\x00")
	want := []DirtyPath{{Code: " M", Path: "a.txt"}, {Code: "R ", Path: "new.txt", From: "old.txt"}, {Code: "??", Path: "b c.txt"}}
	if !slices.Equal(got, want) {
		t.Errorf("parsePorcelainZ = %+v, want %+v", got, want)
	}
}

// A slot parked by hand and assigned again holds another Epic's work: epic
// diff reports it without reading any of its files, and does the same when
// the lease cannot be checked (review S2-1).
func TestEpicDiffReadsOnlyASlotItsEpicStillHolds(t *testing.T) {
	e, stub, session, a := keptSlotWorld(t)
	stub.set(func(s *stubState) { s.Park = "refuse:dirty" })
	if _, slot, err := closeOf(t, e, session, "op-close"); err != nil || slot == nil || slot["state"] != "kept" {
		t.Fatalf("the close: %v %v", slot, err)
	}
	stub.set(func(s *stubState) {
		for i := range s.Slots {
			s.Slots[i].Lease, s.Slots[i].Branch = "lease-of-the-successor", "successor"
		}
	})
	unread := func(what string, want string) {
		t.Helper()
		d, err := asPane(e, "block:me").EpicDiffOf(context.Background(), personalEnv(), EpicDiffRequest{Session: session, Patch: true})
		if err != nil || len(d.Worktrees) != 1 {
			t.Fatalf("%s: %+v %v", what, d, err)
		}
		w := d.Worktrees[0]
		if !strings.HasPrefix(w.Error, want) || w.Head != "" || len(w.Dirty) != 0 || len(w.Unpushed) != 0 || w.Patch != "" || w.Stat.Text != "" || w.Status.Clean || strings.Contains(d.Markdown, "notes.txt") {
			t.Fatalf("%s: the successor's worktree was read: %+v", what, w)
		}
	}
	unread("another lease", "worktree_lease_lost")
	e.Slots.Bin = ""
	unread("no git-slot", "worktree_lease_unchecked")
	if _, err := os.Stat(filepath.Join(a.Path, "notes.txt")); err != nil {
		t.Fatalf("setup: the worktree's files are gone: %v", err)
	}
}

func viewOf(t *testing.T, dir string) *safegit.View {
	t.Helper()
	v, err := safegit.Open(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(v.Close)
	return v
}

// The unpushed count is every commit, not the listed ones (review S2-3).
func TestUnpushedCountsEveryCommit(t *testing.T) {
	dir := t.TempDir()
	diffGit(t, dir, "init", "-q")
	diffGit(t, dir, "commit", "-q", "--allow-empty", "-m", "base")
	base := diffGit(t, dir, "rev-parse", "HEAD")
	for i := range diffListMax + 5 {
		diffGit(t, dir, "commit", "-q", "--allow-empty", "-m", "c"+strconv.Itoa(i))
	}
	list, total, err := unpushedCommits(context.Background(), viewOf(t, dir), base)
	if err != nil || total != diffListMax+5 || len(list) != diffListMax+1 {
		t.Fatalf("unpushed: %d listed, %d in all, %v", len(list), total, err)
	}
	if st := WorktreeStatusOf(context.Background(), dir, base); st.Unpushed != diffListMax+5 || st.Clean {
		t.Fatalf("status %+v", st)
	}
}

// A read in a partial clone never fetches a missing object: it fails, and
// the clone's object store is as it was (review S2-2).
func TestEpicDiffNeverFetchesIntoAPartialClone(t *testing.T) {
	src := t.TempDir()
	diffGit(t, src, "init", "-q")
	diffGit(t, src, "config", "uploadpack.allowFilter", "true")
	if err := os.WriteFile(filepath.Join(src, "f.txt"), []byte("one\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	diffGit(t, src, "add", "f.txt")
	diffGit(t, src, "commit", "-q", "-m", "one")
	base := diffGit(t, src, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(src, "f.txt"), []byte("two\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	diffGit(t, src, "commit", "-q", "-am", "two")
	clone := filepath.Join(t.TempDir(), "clone")
	diffGit(t, t.TempDir(), "clone", "-q", "--filter=blob:none", "file://"+src, clone)
	packs := func() []string {
		m, _ := filepath.Glob(filepath.Join(clone, ".git", "objects", "pack", "*.pack"))
		return m
	}
	before := packs()
	if _, err := worktreeStat(context.Background(), viewOf(t, clone), base, nil); err == nil {
		t.Error("the stat against a base whose blob is missing answered")
	}
	if after := packs(); !slices.Equal(before, after) {
		t.Fatalf("the read fetched into the clone: %v -> %v", before, after)
	}
}

// A cut patch or stat never ends inside a character, whatever byte the cap
// falls on, loses less than one character to that, and never passes the
// cap; bytes that are no UTF-8 are cut at the cap.
func TestCutTextEndsOnACharacter(t *testing.T) {
	const s = "+é直播🎉ok\n"
	for max := range len(s) + 2 {
		got := cutText(s, max)
		if !utf8.ValidString(got) || !strings.HasPrefix(s, got) || len(got) > max || len(got) < min(max, len(s))-3 {
			t.Errorf("cut at %d: %q", max, got)
		}
	}
	// é in Latin-1, a stray continuation byte, a run of them, and the start
	// of a character that never comes.
	for _, raw := range []string{"abc\x80z", "ab\xe9 cd\xe9", "a" + strings.Repeat("\x80", 20), "ab\xf0\x9fcd", "é\x80\x80é"} {
		for max := range len(raw) {
			got := cutText(raw, max)
			if want := raw[:max]; got != want && !(strings.HasPrefix(raw[len(got):], "é") && len(got) == max-1) {
				t.Errorf("%q cut at %d: %q, want %q", raw, max, got, want)
			}
		}
	}
}

// epic diff --patch cuts a patch of multi-byte text to whole characters at
// every cap, and still says it was cut.
func TestEpicDiffCutsAPatchOnACharacter(t *testing.T) {
	e, _, session, a := keptSlotWorld(t)
	if err := os.WriteFile(filepath.Join(a.Path, "feature.txt"), []byte("直播间🎉\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	read := func(max int) WorktreeDiff {
		t.Helper()
		d, err := asPane(e, "block:me").EpicDiffOf(context.Background(), personalEnv(), EpicDiffRequest{Session: session, Patch: true, PatchMax: max})
		if err != nil || len(d.Worktrees) != 1 || d.Worktrees[0].Error != "" {
			t.Fatalf("epic diff: %+v %v", d, err)
		}
		return d.Worktrees[0]
	}
	all := read(DiffPatchMaxBytes).Patch
	at := strings.Index(all, "直播间🎉")
	if at < 0 {
		t.Fatalf("the patch lacks the text: %q", all)
	}
	for max, want := range map[int]int{at + 1: at, at + 2: at, at + 3: at + 3, at + 12: at + 9, at + 13: at + 13} {
		if w := read(max); w.Patch != all[:want] || !slices.Contains(w.Cut, "patch") {
			t.Errorf("cut at %d: %q truncated %v, want %d bytes", max-at, w.Patch[min(at, len(w.Patch)):], w.Cut, want-at)
		}
	}
}
