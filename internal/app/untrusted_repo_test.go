package app

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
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
	armFilter(t, a.Path, "feature.txt", command)

	d := readWorktreeDiff(ctx, a, true, DiffPatchByDefault)
	if d.Error != "" || !strings.Contains(d.Patch, "+second line") || d.Stat.Files != 1 {
		t.Errorf("the diff: %+v", d)
	}
	if st := WorktreeStatusOf(ctx, a.Path, a.Base); st.Error != "" || st.Dirty != 3 || st.Unpushed != 1 {
		t.Errorf("the status: %+v", st)
	}
	if exists(ran) {
		t.Fatal("the worktree's filter ran")
	}
	diffGit(t, a.Path, "status")
	if !exists(ran) {
		t.Fatal("setup: plain git does not run the filter either")
	}
}

// A submodule is a repository of its own, with configuration of its own:
// its changes are still seen, and its programs not run.
func TestADirtySubmoduleIsSeenWithoutItsPrograms(t *testing.T) {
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
	diffGit(t, dir, "-c", "protocol.file.allow=always", "submodule", "--quiet", "add", src, "sub")
	diffGit(t, dir, "commit", "-q", "-m", "sub")
	base := diffGit(t, dir, "rev-parse", "HEAD")
	if st := WorktreeStatusOf(ctx, dir, base); !st.Clean {
		t.Fatalf("a clean submodule: %+v", st)
	}

	sub := filepath.Join(dir, "sub")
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
	dirty, err := dirtyPaths(ctx, viewOf(t, dir))
	if err != nil || len(dirty) != 1 || dirty[0] != (DirtyPath{Code: " M", Path: "sub"}) {
		t.Errorf("dirty %+v %v, want sub modified", dirty, err)
	}
	if _, err := worktreeStat(ctx, viewOf(t, dir), base); err != nil {
		t.Error(err)
	}
	if exists(ran) {
		t.Fatal("the submodule's filter ran")
	}
	if got := diffGit(t, dir, "status", "--porcelain=v1"); got != "M sub" {
		t.Errorf("setup: plain git says %q", got)
	}
	if !exists(ran) {
		t.Fatal("setup: plain git does not run the filter either")
	}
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
