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

	"github.com/loaful/corex/internal/store"
)

// marker is a file that a program named by a repository creates when it
// runs, and the command that creates it.
func marker(t *testing.T) (path, command string) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "ran")
	return path, "touch '" + path + "'"
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// armFilter makes dir's repository name command as f's clean filter.
func armFilter(t *testing.T, dir, f, command string) {
	t.Helper()
	diffGit(t, dir, "config", "filter.x.clean", command+"; cat")
	if err := os.WriteFile(filepath.Join(dir, ".gitattributes"), []byte(f+" filter=x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// An Epic's agents write its worktree and the configuration of its
// repository. The Operator's `epic diff`, and the status `epic close`
// reports, run nothing they name.
func TestReadingAnEpicsWorktreeRunsNoneOfItsPrograms(t *testing.T) {
	ctx := context.Background()
	_, _, _, a := keptSlotWorld(t)
	ran, command := marker(t)
	armFilter(t, a.Path, "*", command)
	// Git has to read a file as long as the one it knows, through its
	// filter, to tell whether it changed.
	same := filepath.Join(a.Path, "same.txt")
	if err := os.WriteFile(same, []byte("one\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	diffGit(t, a.Path, "-c", "filter.x.clean=cat", "add", "same.txt")
	if err := os.WriteFile(same, []byte("two\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	d := readWorktreeDiff(ctx, a, true, DiffPatchByDefault)
	if d.Error != "" || !strings.Contains(d.Patch, "+second line") || !strings.Contains(d.Patch, "+two") || d.Stat.Files != 2 {
		t.Errorf("the diff: %+v", d)
	}
	if st := WorktreeStatusOf(ctx, a.Path, a.Base); st.Error != "" || st.Dirty != 4 || st.Unpushed != 1 {
		t.Errorf("the status: %+v", st)
	}
	if exists(ran) {
		t.Fatal("the worktree's filter ran")
	}
	for _, args := range [][]string{{"status"}, {"diff", a.Base}} {
		_ = os.Remove(ran)
		diffGit(t, a.Path, args...)
		if !exists(ran) {
			t.Fatalf("setup: plain git %v does not run the filter either", args)
		}
	}
}

// The worktree read is the one at the acquisition's path: the repository's
// configuration does not send the Operator to another directory, and a
// worktree whose .git is gone is not read as part of a repository around it.
func TestAnEpicsWorktreeIsReadWhereItIs(t *testing.T) {
	ctx := context.Background()
	_, _, _, a := keptSlotWorld(t)
	other := t.TempDir()
	if err := os.WriteFile(filepath.Join(other, "feature.txt"), []byte("not this Epic's\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	want := readWorktreeDiff(ctx, a, true, DiffPatchByDefault)
	diffGit(t, a.Repo, "config", "extensions.worktreeConfig", "true")
	diffGit(t, a.Path, "config", "--worktree", "core.worktree", other)
	if plain := diffGit(t, a.Path, "diff", a.Base); !strings.Contains(plain, "not this Epic's") {
		t.Fatalf("setup: plain git reads the worktree still:\n%s", plain)
	}
	if d := readWorktreeDiff(ctx, a, true, DiffPatchByDefault); d.Error != "" || d.Patch != want.Patch || d.Status != want.Status {
		t.Errorf("the diff with core.worktree set: %+v\nwant %+v", d, want)
	}
	if st := WorktreeStatusOf(ctx, a.Path, a.Base); st != want.Status {
		t.Errorf("the status with core.worktree set: %+v, want %+v", st, want.Status)
	}

	if err := os.Remove(filepath.Join(a.Path, ".git")); err != nil {
		t.Fatal(err)
	}
	diffGit(t, filepath.Dir(a.Path), "init", "-q")
	diffGit(t, filepath.Dir(a.Path), "commit", "-q", "--allow-empty", "-m", "around it")
	if d := readWorktreeDiff(ctx, a, true, DiffPatchByDefault); d.Error == "" || d.Patch != "" || len(d.Dirty) != 0 {
		t.Errorf("a directory of the repository around it was read: %+v", d)
	}
}

// A submodule is a repository of its own, with configuration of its own:
// its changes are still seen, and its programs not run.
func TestADirtySubmoduleIsSeenWithoutItsPrograms(t *testing.T) {
	for _, name := range []string{"sub", "a sub", "s\u00fcb \"q\""} {
		t.Run(name, func(t *testing.T) { testDirtySubmodule(t, name) })
	}
}

func testDirtySubmodule(t *testing.T, name string) {
	ctx := context.Background()
	src, dir := t.TempDir(), physical(t, t.TempDir())
	for _, r := range []string{src, dir} {
		diffGit(t, r, "init", "-q")
	}
	if err := os.WriteFile(filepath.Join(src, "s.txt"), []byte("one\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	diffGit(t, src, "add", ".")
	diffGit(t, src, "commit", "-q", "-m", "one")
	diffGit(t, dir, "-c", "protocol.file.allow=always", "submodule", "--quiet", "add", src, name)
	diffGit(t, dir, "commit", "-q", "-m", "sub")
	base := diffGit(t, dir, "rev-parse", "HEAD")
	if st := WorktreeStatusOf(ctx, dir, base); !st.Clean {
		t.Fatalf("a clean submodule: %+v", st)
	}

	sub := filepath.Join(dir, name)
	ran, command := marker(t)
	diffGit(t, sub, "config", "filter.x.clean", command+"; cat")
	gitDir := diffGit(t, sub, "rev-parse", "--absolute-git-dir")
	if err := os.MkdirAll(filepath.Join(gitDir, "info"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "info", "attributes"), []byte("s.txt filter=x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "s.txt"), []byte("two\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := store.SlotAcquisition{Path: dir, Base: base}
	d := readWorktreeDiff(ctx, a, true, DiffPatchByDefault)
	if d.Error != "" || !slices.Equal(d.Dirty, []DirtyPath{{Code: " M", Path: name}}) {
		t.Errorf("dirty %+v %s, want the submodule modified", d.Dirty, d.Error)
	}
	if exists(ran) {
		t.Fatal("the submodule's filter ran")
	}
	// The patch and the totals are plain git's, the submodule's mark
	// included, whether or not its commit changed too.
	asGit := func(d WorktreeDiff) {
		t.Helper()
		if want := rawGit(t, dir, "diff", "--default-prefix", base); d.Patch != want {
			t.Errorf("patch:\n%s\nplain git:\n%s", d.Patch, want)
		}
		if want := rawGit(t, dir, "diff", "--stat=120", base); d.Stat.Text != want || d.Stat.Files != 1 {
			t.Errorf("stat %+v, plain git:\n%s", d.Stat, want)
		}
	}
	asGit(d)
	if !exists(ran) {
		t.Fatal("setup: plain git does not run the filter either")
	}
	// Another commit staged, the first checked out again.
	one := diffGit(t, sub, "rev-parse", "HEAD")
	two := diffGit(t, sub, "commit-tree", "-p", one, "-m", "staged", "HEAD^{tree}")
	diffGit(t, dir, "update-index", "--cacheinfo", "160000,"+two+","+name)
	d = readWorktreeDiff(ctx, a, true, DiffPatchByDefault)
	if d.Error != "" || !strings.Contains(d.Patch, "+Subproject commit "+one+"-dirty") {
		t.Errorf("a submodule staged at another commit: %+v", d)
	}
	if want := rawGit(t, dir, "diff", "--default-prefix", base); d.Patch != want || d.Stat.Files != 1 {
		t.Errorf("patch, %d files:\n%s\nplain git:\n%s", d.Stat.Files, d.Patch, want)
	}
	diffGit(t, dir, "reset", "-q")

	diffGit(t, sub, "commit", "-q", "--allow-empty", "-m", "two")
	d = readWorktreeDiff(ctx, a, true, DiffPatchByDefault)
	if d.Error != "" || !strings.Contains(d.Patch, "-dirty\n") {
		t.Errorf("a submodule at another commit, its files changed: %+v", d)
	}
	asGit(d)
}

// submoduleIn is a repository, committed, with a submodule of one commit at
// name, one of whose files has changed.
func submoduleIn(t *testing.T, name string) (dir string) {
	t.Helper()
	src, dir := t.TempDir(), physical(t, t.TempDir())
	for _, r := range []string{src, dir} {
		diffGit(t, r, "init", "-q", "-b", "main")
	}
	if err := os.WriteFile(filepath.Join(src, "s.txt"), []byte("one\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	diffGit(t, src, "add", ".")
	diffGit(t, src, "commit", "-q", "-m", "one")
	diffGit(t, dir, "-c", "protocol.file.allow=always", "submodule", "--quiet", "add", src, name)
	diffGit(t, dir, "commit", "-q", "-m", "sub")
	if err := os.WriteFile(filepath.Join(dir, name, "s.txt"), []byte("two\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// A submodule in a merge conflict has an entry in the index for each side;
// it is one changed path still, marked as git marks it.
func TestAConflictedSubmoduleIsOnePath(t *testing.T) {
	for _, name := range []string{"sub", "a sub", "s\u00fcb \"q\"\tt"} {
		t.Run(name, func(t *testing.T) {
			dir := submoduleIn(t, name)
			sub := filepath.Join(dir, name)
			one := diffGit(t, sub, "rev-parse", "HEAD")
			side := func(msg string) string {
				return diffGit(t, sub, "commit-tree", "-p", one, "-m", msg, "HEAD^{tree}")
			}
			base := diffGit(t, dir, "rev-parse", "HEAD")
			var stages string
			for i, oid := range []string{one, side("ours"), side("theirs")} {
				stages += "160000 " + oid + " " + strconv.Itoa(i+1) + "\t" + name + "\x00"
			}
			diffGit(t, dir, "rm", "-q", "--cached", name)
			cmd := exec.Command("git", "-C", dir, "update-index", "-z", "--index-info")
			cmd.Stdin = strings.NewReader(stages)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}

			d := readWorktreeDiff(context.Background(), store.SlotAcquisition{Path: dir, Base: base}, true, DiffPatchByDefault)
			if d.Error != "" || !slices.Equal(d.Dirty, []DirtyPath{{Code: "UU", Path: name}}) || d.Status.Dirty != 1 || d.Stat.Files != 1 {
				t.Errorf("dirty %q, %d files, %s; want the submodule once", d.Dirty, d.Stat.Files, d.Error)
			}
			if want := rawGit(t, dir, "diff", "--default-prefix", base); d.Patch != want || strings.Count(want, "-dirty\n") != 1 {
				t.Errorf("patch:\n%s\nplain git:\n%s", d.Patch, want)
			}
		})
	}
}

// A changed submodule is marked in the entry git has for it, whatever that
// is: a rename, a new submodule, one in place of a file, or none.
func TestADirtySubmoduleIsMarkedWhereGitHasIt(t *testing.T) {
	commit := func(t *testing.T, dir, name string) {
		diffGit(t, filepath.Join(dir, name), "commit", "-q", "--allow-empty", "-m", "another")
	}
	for name, c := range map[string]struct {
		change func(t *testing.T, dir string)
		asNew  bool // since a base without the submodule
	}{
		"renamed":               {change: func(t *testing.T, dir string) { diffGit(t, dir, "mv", "sub", "re named") }},
		"renamed, to be quoted": {change: func(t *testing.T, dir string) { diffGit(t, dir, "mv", "sub", "s\u00fcb \"q\"") }},
		"renamed, at another commit": {change: func(t *testing.T, dir string) {
			diffGit(t, dir, "mv", "sub", "renamed")
			commit(t, dir, "renamed")
		}},
		"renamed, another commit staged": {change: func(t *testing.T, dir string) {
			diffGit(t, dir, "mv", "sub", "renamed")
			commit(t, dir, "renamed")
			diffGit(t, dir, "add", "renamed")
		}},
		"copied": {change: func(t *testing.T, dir string) {
			diffGit(t, dir, "config", "--file", os.Getenv("GIT_CONFIG_GLOBAL"), "diff.renames", "copies")
			diffGit(t, dir, "-c", "protocol.file.allow=always", "clone", "-q", filepath.Join(dir, "sub"), filepath.Join(dir, "copy"))
			if err := os.WriteFile(filepath.Join(dir, "copy", "s.txt"), []byte("two\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			diffGit(t, dir, "add", "copy")
			commit(t, dir, "sub")
		}},
		"added":              {change: func(*testing.T, string) {}, asNew: true},
		"in place of a file": {change: func(t *testing.T, dir string) { diffGit(t, dir, "mv", "sub", "file") }, asNew: true},
		"beside a line that reads like its entry": {change: func(t *testing.T, dir string) {
			if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("++ b/sub\n+Subproject commit x\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			diffGit(t, dir, "add", "a.txt")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			userGitConfig(t, "")
			dir := submoduleIn(t, "sub")
			base := diffGit(t, dir, "rev-parse", "HEAD")
			if c.asNew {
				blob := diffGit(t, dir, "rev-parse", "HEAD:.gitmodules")
				tree := exec.Command("git", "-C", dir, "mktree")
				tree.Stdin = strings.NewReader("100644 blob " + blob + "\tfile\n")
				out, err := tree.Output()
				if err != nil {
					t.Fatal(err)
				}
				base = diffGit(t, dir, "commit-tree", "-m", "before", strings.TrimSpace(string(out)))
			}
			c.change(t, dir)
			d := readWorktreeDiff(context.Background(), store.SlotAcquisition{Path: dir, Base: base}, true, DiffPatchByDefault)
			want := rawGit(t, dir, "diff", "--default-prefix", base)
			if d.Error != "" || d.Patch != want || !strings.Contains(want, "-dirty\n") {
				t.Errorf("%s patch:\n%s\nplain git:\n%s", d.Error, d.Patch, want)
			}
			if rows := strings.Count(rawGit(t, dir, "diff", "--stat=120", base), " | "); d.Stat.Files != rows {
				t.Errorf("%d files, plain git has %d", d.Stat.Files, rows)
			}
		})
	}
}

// What takes a submodule's place after the submodules were read is not taken
// for it. The patch is git's own before the change or after it, at most
// without the mark on a submodule that is elsewhere now.
func TestASubmoduleReplacedWhileReadIsNotMistaken(t *testing.T) {
	const drop = "GIT rm -q --cached sub"
	for name, c := range map[string]struct {
		change string // GIT is git in the worktree, BLOB a file's content
		asNew  bool   // since a base without the submodule
	}{
		"gone":                  {change: drop},
		"by a file":             {change: drop + "; GIT update-index --add --cacheinfo 100644,BLOB,sub"},
		"by a file's directory": {change: drop + "; GIT update-index --add --cacheinfo 100644,BLOB,sub/file"},
		"moved":                 {change: "GIT mv sub moved"},
		"new, then gone":        {change: drop, asNew: true},
		"new, then moved":       {change: "GIT mv sub moved", asNew: true},
		"new, then deleted":     {change: "rm -rf DIR/sub", asNew: true},
	} {
		t.Run(name, func(t *testing.T) {
			dir := submoduleIn(t, "sub")
			base := diffGit(t, dir, "rev-parse", "HEAD")
			if c.asNew {
				base = diffGit(t, dir, "commit-tree", "-m", "before", diffGit(t, dir, "hash-object", "-t", "tree", "-w", "/dev/null"))
			}
			before := rawGit(t, dir, "diff", "--default-prefix", base)
			git, err := exec.LookPath("git")
			if err != nil {
				t.Fatal(err)
			}
			real := "'" + git + "'"
			change := strings.NewReplacer("GIT", real+" -C '"+dir+"'", "DIR", "'"+dir+"'", "BLOB", diffGit(t, dir, "rev-parse", "HEAD:.gitmodules")).Replace(c.change)
			bin := t.TempDir()
			done := filepath.Join(bin, "done")
			// Before the first diff, when the submodules have been read.
			wrapper := "#!/bin/sh\ncase \" $* \" in *' diff '*) if [ ! -e '" + done + "' ]; then (unset GIT_DIR GIT_COMMON_DIR GIT_WORK_TREE; " + change + ") >/dev/null 2>&1 && : >'" + done + "'; fi ;; esac\nexec " + real + " \"$@\"\n"
			if err := os.WriteFile(filepath.Join(bin, "git"), []byte(wrapper), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

			d := readWorktreeDiff(context.Background(), store.SlotAcquisition{Path: dir, Base: base}, true, DiffPatchByDefault)
			if !exists(done) {
				t.Fatal("setup: the submodule was not changed")
			}
			if d.Error != "" || !slices.ContainsFunc(d.Dirty, func(p DirtyPath) bool { return p.Path == "sub" }) {
				t.Errorf("dirty %q %s, want the submodule", d.Dirty, d.Error)
			}
			after := rawGit(t, dir, "diff", "--default-prefix", base)
			unmarked := rawGit(t, dir, "diff", "--default-prefix", "--ignore-submodules=dirty", base)
			if d.Patch != before && d.Patch != after && d.Patch != unmarked {
				t.Errorf("patch:\n%s\nplain git before:\n%s\nafter:\n%s", d.Patch, before, after)
			}
			if n := strings.Count(d.Patch, "diff --git "); d.Stat.Files != n {
				t.Errorf("%d files in the totals, %d in the patch", d.Stat.Files, n)
			}
		})
	}
}

// A path git quotes is read back byte for byte.
func TestUnquotePath(t *testing.T) {
	for name, want := range map[string]string{
		`plain name`:                  "plain name",
		`"q\"b\\"`:                    `q"b\`,
		`"\a\b\t\n\v\f\r\001\177"`:    "\a\b\t\n\v\f\r\x01\x7f",
		`"s\303\274b"`:                "s\u00fcb",
		"\"s\u00fcb \\\"\"":           "s\u00fcb \"",
		"\"not utf-8 \xff\xfe \\\"\"": "not utf-8 \xff\xfe \"",
	} {
		if got, err := unquotePath(name); err != nil || got != want {
			t.Errorf("unquotePath(%s) = %q %v, want %q", name, got, err, want)
		}
	}
}

// rawGit is plain git's output, byte for byte.
func rawGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).Output()
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// userGitConfig replaces the user's git configuration with body.
func userGitConfig(t *testing.T, body string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", path)
}

// epic open and its dry run ask origin for the base with the user's
// configuration, whose rules for that remote's URL still apply, and with no
// program the repository names.
func TestTheBaseIsAskedForWithoutTheRepositorysPrograms(t *testing.T) {
	ctx := context.Background()
	repo := physical(t, t.TempDir())
	gitCommitted(t, repo)
	tip := behindOrigin(t, repo)
	bare := gitOut(t, repo, "remote", "get-url", "origin")
	gitIn(t, repo, "remote", "set-url", "origin", "ssh://host.invalid/me/r")
	ran, command := marker(t)
	prog := filepath.Join(t.TempDir(), "prog")
	if err := os.WriteFile(prog, []byte("#!/bin/sh\n"+command+"\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "config", "core.sshCommand", prog)
	gitIn(t, repo, "config", "remote.origin.uploadpack", prog)
	account := filepath.Join(t.TempDir(), "account")
	if err := os.WriteFile(account, []byte("[url \""+bare+"\"]\n\tinsteadOf = ssh://host.invalid/me/r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	userGitConfig(t, "[includeIf \"hasconfig:remote.*.url:ssh://host.invalid/me/**\"]\n\tpath = "+account+"\n")

	for _, dry := range []bool{true, false} {
		b, err := freshBase(ctx, repo, repo, dry)
		if err != nil || b.Commit != tip || b.From != "origin/main" || b.Fallback != "" {
			t.Errorf("dry=%v: base %+v %v, want origin/main at %s", dry, b, err, tip)
		}
	}
	if exists(ran) {
		t.Fatal("the repository's program ran")
	}
	_ = exec.Command("git", "-C", repo, "ls-remote", "origin").Run()
	if !exists(ran) {
		t.Fatal("setup: plain git does not run it either")
	}
}

// A partial clone's base is still fetched: only a missing object asked for
// in passing is not.
func TestAPartialClonesBaseIsFetched(t *testing.T) {
	repo := physical(t, t.TempDir())
	gitCommitted(t, repo)
	behindOrigin(t, repo)
	bare := gitOut(t, repo, "remote", "get-url", "origin")
	gitIn(t, bare, "config", "uploadpack.allowFilter", "true")
	clone := filepath.Join(physical(t, t.TempDir()), "clone")
	gitIn(t, filepath.Dir(clone), "clone", "-q", "--filter=blob:none", "file://"+bare, clone)
	tip := pushAhead(t, bare, "main")
	b, err := freshBase(context.Background(), clone, clone, false)
	if err != nil || b.Commit != tip || b.Fallback != "" {
		t.Fatalf("base %+v %v, want origin/main at %s", b, err, tip)
	}
}
