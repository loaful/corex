package app

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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

// A submodule that leaves the index between the two reads of it is told as
// the change it is.
func TestASubmoduleGoneWhileReadIsAnError(t *testing.T) {
	src, dir := t.TempDir(), physical(t, t.TempDir())
	for _, r := range []string{src, dir} {
		diffGit(t, r, "init", "-q")
	}
	diffGit(t, src, "commit", "-q", "--allow-empty", "-m", "one")
	diffGit(t, dir, "-c", "protocol.file.allow=always", "submodule", "--quiet", "add", src, "sub")
	diffGit(t, dir, "commit", "-q", "-m", "sub")
	base := diffGit(t, dir, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(dir, "sub", "new.txt"), []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	wrapper := "#!/bin/sh\ncase \"$*\" in *'ls-files --full-name --stage -- '*) exit 0 ;; esac\nexec '" + git + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(wrapper), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if st := WorktreeStatusOf(context.Background(), dir, base); !strings.Contains(st.Error, "changed while it was read") {
		t.Errorf("status %+v, want the change told", st)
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
