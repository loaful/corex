package delivery

import (
	"context"
	"crypto/sha1"
	"encoding/binary"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// forgeParent writes gitDir's commit-graph and makes it say that child's
// only parent is parent, which the commit itself does not.
func forgeParent(t *testing.T, gitDir, child, parent string) {
	t.Helper()
	if out, err := exec.Command("git", "--git-dir", gitDir, "commit-graph", "write", "--reachable").CombinedOutput(); err != nil {
		t.Fatalf("write the commit-graph: %v\n%s", err, out)
	}
	path := filepath.Join(gitDir, "objects", "info", "commit-graph")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	chunks := map[string]int{}
	for i := range int(b[6]) + 1 {
		e := b[8+12*i:]
		chunks[string(e[:4])] = int(binary.BigEndian.Uint64(e[4:12]))
	}
	const oidLen = 20
	count := int(binary.BigEndian.Uint32(b[chunks["OIDF"]+255*4:]))
	at := func(oid string) int {
		for i := range count {
			if hex.EncodeToString(b[chunks["OIDL"]+oidLen*i:][:oidLen]) == oid {
				return i
			}
		}
		t.Fatalf("setup: %s is not in the commit-graph", oid)
		return -1
	}
	binary.BigEndian.PutUint32(b[chunks["CDAT"]+(oidLen+16)*at(child)+oidLen:], uint32(at(parent)))
	sum := sha1.Sum(b[:len(b)-oidLen])
	copy(b[len(b)-oidLen:], sum[:])
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// A commit-graph file is the repository's to write, and says who a commit's
// parents are: no ancestry the publisher rests on is read from one.
func TestAForgedCommitGraphProvesNoAncestry(t *testing.T) {
	ctx := context.Background()
	f := newBareFixture(t)
	f.checkoutNew("side", f.baseB)
	side := f.commit("side")
	f.checkoutNew("top", f.baseB)
	one := f.commit("one")
	top := f.commit("two")
	mustGit(t, f.repo, "push", "-q", f.remote, "side", "top")
	fooled := func(gitDir string) bool {
		return exec.Command("git", "--git-dir", gitDir, "merge-base", "--is-ancestor", side, top).Run() == nil
	}
	repoDir := filepath.Join(f.repo, ".git")
	for _, dir := range []string{repoDir, f.remote} {
		if fooled(dir) {
			t.Fatal("setup: side is already an ancestor of top")
		}
		forgeParent(t, dir, top, side)
		if !fooled(dir) {
			t.Fatal("setup: the forged commit-graph does not fool plain git")
		}
	}

	if ok, err := (GitCLI{}).IsAncestor(ctx, f.repo, side, top); err != nil || ok {
		t.Errorf("IsAncestor believes the forged graph: %v %v", ok, err)
	}
	endpoint, err := (GitCLI{}).ResolveRemote(ctx, f.repo, f.remote)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := (GitCLI{}).RemoteIsAncestor(ctx, endpoint, side, top); err != nil || ok {
		t.Errorf("RemoteIsAncestor believes the forged graph: %v %v", ok, err)
	}
	// The forged graph puts side where "one" is in what top brings.
	out, err := (GitCLI{}).OutgoingCommits(ctx, f.repo, top, []string{f.baseB})
	if want := []string{top, one}; err != nil || !slices.Equal(out, want) {
		t.Errorf("OutgoingCommits: %v %v, want %v", out, err, want)
	}
	// The push's own fast-forward check does not take side for top's past.
	if err := (GitCLI{}).Push(ctx, PushRequest{Repo: f.repo, Endpoint: endpoint, Commit: top, Ref: "refs/heads/side", ExpectedOld: side}); err == nil || !strings.Contains(err.Error(), "non-fast-forward") {
		t.Errorf("Push of a commit that only the forged graph puts after side: %v", err)
	}
	if got := remoteRefOrEmpty(t, f.remote, "refs/heads/side"); got != side {
		t.Errorf("the remote's side is at %s, want %s", got, side)
	}
}

// Publishing runs no hook of either repository, in its hook directory or
// named by its configuration.
func TestPushRunsNoRepositoryHook(t *testing.T) {
	for _, configured := range []bool{false, true} {
		t.Run(map[bool]string{false: "hook directory", true: "configuration"}[configured], func(t *testing.T) {
			testPushRunsNoHook(t, configured)
		})
	}
}

func testPushRunsNoHook(t *testing.T, configured bool) {
	ctx := context.Background()
	f := newBareFixture(t)
	f.checkoutNew("top", f.baseB)
	top := f.commit("one")
	ran := filepath.Join(t.TempDir(), "ran")
	for _, gitDir := range []string{f.remote, filepath.Join(f.repo, ".git")} {
		if configured {
			mustGit(t, f.repo, "--git-dir", gitDir, "config", "hook.x.event", "reference-transaction")
			mustGit(t, f.repo, "--git-dir", gitDir, "config", "hook.x.command", "sh -c \"touch '"+ran+"'\"")
			continue
		}
		hook := filepath.Join(gitDir, "hooks", "reference-transaction")
		if err := os.MkdirAll(filepath.Dir(hook), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(hook, []byte("#!/bin/sh\ntouch '"+ran+"'\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	endpoint, err := (GitCLI{}).ResolveRemote(ctx, f.repo, f.remote)
	if err != nil {
		t.Fatal(err)
	}
	if err := (GitCLI{}).Push(ctx, PushRequest{Repo: f.repo, Endpoint: endpoint, Commit: top, Ref: "refs/heads/top"}); err != nil {
		t.Fatal(err)
	}
	if got := remoteRefOrEmpty(t, f.remote, "refs/heads/top"); got != top {
		t.Fatalf("the remote's top is at %q, want %s", got, top)
	}
	if _, err := os.Stat(ran); err == nil {
		t.Error("the remote's hook ran")
	}
	if err := exec.Command("git", "--git-dir", f.remote, "update-ref", "refs/heads/other", top).Run(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(ran); err != nil {
		t.Fatal("setup: plain git does not run the hook either")
	}
}

// A graft or shallow file that appears once the repository was checked for
// one, as each git that walks the graph starts, changes no ancestry.
func TestAGraphOverrideThatAppearsLaterIsNotRead(t *testing.T) {
	ctx := context.Background()
	f := newBareFixture(t)
	f.checkoutNew("side", f.baseB)
	side := f.commit("side")
	f.checkoutNew("top", f.baseB)
	one := f.commit("one")
	top := f.commit("two")
	mustGit(t, f.repo, "push", "-q", f.remote, "side", "top")
	endpoint, err := (GitCLI{}).ResolveRemote(ctx, f.repo, f.remote)
	if err != nil {
		t.Fatal(err)
	}
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	repoDir := filepath.Join(f.repo, ".git")
	for _, c := range []struct{ file, body string }{
		{"info/grafts", top + " " + side + "\n"},
		{"shallow", top + "\n"},
	} {
		t.Run(c.file, func(t *testing.T) {
			var arm, disarm string
			for _, dir := range []string{repoDir, f.remote} {
				path := filepath.Join(dir, c.file)
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				arm += "printf '" + strings.TrimSpace(c.body) + "\\n' >'" + path + "'\n"
				disarm += "rm -f '" + path + "'\n"
			}
			bin := t.TempDir()
			wrapper := "#!/bin/sh\ncase \" $* \" in *' merge-base '*|*' rev-list '*) " + arm + " '" + git + "' \"$@\"; code=$?; " + disarm + " exit $code ;; esac\nexec '" + git + "' \"$@\"\n"
			if err := os.WriteFile(filepath.Join(bin, "git"), []byte(wrapper), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			if plain, err := exec.Command("git", "-C", f.repo, "rev-list", top).Output(); err != nil || strings.Contains(string(plain), one) {
				t.Fatalf("setup: the file does not change plain git's history: %s %v", plain, err)
			}
			for _, a := range []struct {
				ancestor string
				want     bool
			}{{side, false}, {one, true}} {
				if ok, err := (GitCLI{}).IsAncestor(ctx, f.repo, a.ancestor, top); err != nil || ok != a.want {
					t.Errorf("IsAncestor(%s) = %v %v, want %v", a.ancestor, ok, err, a.want)
				}
				if ok, err := (GitCLI{}).RemoteIsAncestor(ctx, endpoint, a.ancestor, top); err != nil || ok != a.want {
					t.Errorf("RemoteIsAncestor(%s) = %v %v, want %v", a.ancestor, ok, err, a.want)
				}
			}
			out, err := (GitCLI{}).OutgoingCommits(ctx, f.repo, top, []string{f.baseB})
			if want := []string{top, one}; err != nil || !slices.Equal(out, want) {
				t.Errorf("OutgoingCommits: %v %v, want %v", out, err, want)
			}
		})
	}
}
