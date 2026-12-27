package githooks

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// hooksDir is the repository's .githooks, found by walking up from the
// test's working directory to go.mod.
func hooksDir(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return filepath.Join(dir, ".githooks")
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("no go.mod above the test's working directory")
		}
		dir = parent
	}
}

// repo is a scratch work repository whose origin is a scratch bare remote
// and whose core.hooksPath is the repository's .githooks.
type repo struct {
	t      *testing.T
	work   string
	remote string
	tmp    string // the hooks' TMPDIR
	env    []string
}

func newRepo(t *testing.T) *repo {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not on PATH")
	}
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	// Drop every inherited GIT_* variable (a GIT_DIR from an outer hook
	// would point these commands at the real repository) and the user's
	// own git configuration, which may sign commits or set hooks.
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "GIT_") || strings.HasPrefix(kv, "HOME=") || strings.HasPrefix(kv, "XDG_CONFIG_HOME=") {
			continue
		}
		env = append(env, kv)
	}
	tmp := filepath.Join(dir, "tmp")
	if err := os.Mkdir(tmp, 0o700); err != nil {
		t.Fatal(err)
	}
	env = append(env, "HOME="+home, "XDG_CONFIG_HOME="+home, "TMPDIR="+tmp, "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
	r := &repo{t: t, work: filepath.Join(dir, "work"), remote: filepath.Join(dir, "remote.git"), tmp: tmp, env: env}
	r.must(dir, "init", "-q", "--bare", r.remote)
	r.must(dir, "init", "-q", "-b", "main", r.work)
	for _, kv := range [][2]string{
		{"user.name", "Test"}, {"user.email", "test@example.com"},
		{"commit.gpgSign", "false"}, {"tag.gpgSign", "false"},
		{"core.hooksPath", hooksDir(t)},
	} {
		r.must(r.work, "config", kv[0], kv[1])
	}
	r.must(r.work, "remote", "add", "origin", r.remote)
	return r
}

func (r *repo) run(dir string, args ...string) (string, error) {
	r.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = r.env
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (r *repo) must(dir string, args ...string) string {
	r.t.Helper()
	out, err := r.run(dir, args...)
	if err != nil {
		r.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

// git runs git in the work repository and fails the test when it fails.
func (r *repo) git(args ...string) string {
	r.t.Helper()
	return r.must(r.work, args...)
}

// commit makes an empty commit whose message is the given paragraphs.
func (r *repo) commit(paragraphs ...string) {
	r.t.Helper()
	args := []string{"commit", "-q", "--allow-empty"}
	for _, p := range paragraphs {
		args = append(args, "-m", p)
	}
	r.git(args...)
}

func (r *repo) remoteHas(ref string) bool {
	r.t.Helper()
	_, err := r.run(r.remote, "rev-parse", "--verify", "-q", ref)
	return err == nil
}

// refs lists the work repository's refs and what each points at.
func (r *repo) refs() map[string]string {
	r.t.Helper()
	m := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(r.git("for-each-ref", "--format=%(refname) %(objectname)")), "\n") {
		if name, sha, ok := strings.Cut(line, " "); ok {
			m[name] = sha
		}
	}
	return m
}

// push runs git push origin args and fails the test when the caller's refs
// changed beyond the remote-tracking refs the push itself updates, or the
// hook left scratch files in its TMPDIR.
func (r *repo) push(args ...string) (string, error) {
	r.t.Helper()
	before := r.refs()
	out, err := r.run(r.work, append([]string{"push", "origin"}, args...)...)
	if left, _ := os.ReadDir(r.tmp); len(left) > 0 {
		r.t.Fatalf("push %v left %s in TMPDIR\n%s", args, left[0].Name(), out)
	}
	after := r.refs()
	for name, sha := range after {
		if before[name] != sha && !strings.HasPrefix(name, "refs/remotes/") {
			r.t.Fatalf("push %v changed the caller's %s\n%s", args, name, out)
		}
	}
	for name := range before {
		if _, ok := after[name]; !ok {
			r.t.Fatalf("push %v deleted the caller's %s\n%s", args, name, out)
		}
	}
	return out, err
}

// readOnly makes the work repository's git directory unwritable until the
// test ends, so any write the hook attempts fails.
func (r *repo) readOnly() {
	r.t.Helper()
	if os.Geteuid() == 0 {
		r.t.Skip("root writes through file modes")
	}
	gitDir := filepath.Join(r.work, ".git")
	var dirs []string
	err := filepath.WalkDir(gitDir, func(path string, d os.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			dirs = append(dirs, path)
		}
		return err
	})
	if err != nil {
		r.t.Fatal(err)
	}
	for _, d := range dirs {
		if err := os.Chmod(d, 0o555); err != nil {
			r.t.Fatal(err)
		}
	}
	r.t.Cleanup(func() {
		for _, d := range dirs {
			_ = os.Chmod(d, 0o755)
		}
	})
}

// ciBody is what release.yml reads as the release notes of a tag on sha.
func (r *repo) ciBody(sha string) string {
	r.t.Helper()
	r.git("tag", "ci-parity", sha)
	defer r.git("tag", "-d", "ci-parity")
	return r.git("tag", "-l", "ci-parity", "--format=%(contents:body)")
}

func (r *repo) pushAccepted(ref string, args ...string) {
	r.t.Helper()
	out, err := r.push(args...)
	if err != nil {
		r.t.Fatalf("push %v was refused: %v\n%s", args, err, out)
	}
	if !r.remoteHas(ref) {
		r.t.Fatalf("push %v succeeded but the remote has no %s\n%s", args, ref, out)
	}
}

// pushRefused asserts the hook refused to push tag and returns git's output.
func (r *repo) pushRefused(tag string, args ...string) string {
	r.t.Helper()
	out, err := r.push(args...)
	if err == nil {
		r.t.Fatalf("push %v was accepted\n%s", args, out)
	}
	if want := "refusing to push tag " + tag; !strings.Contains(out, want) {
		r.t.Fatalf("push %v failed without the hook's %q:\n%s", args, want, out)
	}
	if r.remoteHas("refs/tags/" + tag) {
		r.t.Fatalf("push %v was refused but the remote has %s", args, tag)
	}
	return out
}

func TestPrePushRefusesAVersionTagWithoutReleaseNotes(t *testing.T) {
	t.Run("an annotated tag with only a subject is refused", func(t *testing.T) {
		r := newRepo(t)
		r.commit("Start")
		r.git("tag", "-a", "v1.0.0", "-m", "v1.0.0")
		r.pushRefused("v1.0.0", "v1.0.0")
	})
	t.Run("a lightweight tag on a commit without a body is refused", func(t *testing.T) {
		r := newRepo(t)
		r.commit("Start")
		r.git("tag", "v1.0.0")
		r.pushRefused("v1.0.0", "v1.0.0")
	})
	t.Run("a commit without a body pushed as a tag is refused", func(t *testing.T) {
		r := newRepo(t)
		r.commit("Start")
		r.pushRefused("v1.0.0", "HEAD:refs/tags/v1.0.0")
	})
	// ref-filter drops a trailing signature-like paragraph from the body,
	// as release.yml's git tag -l does, where git log's %b keeps it.
	t.Run("a commit whose only body is a signature block pushed as a tag is refused", func(t *testing.T) {
		r := newRepo(t)
		r.commit("Start", "-----BEGIN PGP SIGNATURE-----\n\niQEzBAABCAAdFiEE\n-----END PGP SIGNATURE-----")
		if body := r.ciBody("HEAD"); strings.TrimSpace(body) != "" {
			t.Fatalf("CI reads a body %q; the case no longer tests parity", body)
		}
		r.pushRefused("v1.0.0", "HEAD:refs/tags/v1.0.0")
	})
	t.Run("an annotated tag with release notes pushed by its object id is accepted", func(t *testing.T) {
		r := newRepo(t)
		r.commit("Start")
		r.git("tag", "-a", "notes", "-m", "v1.0.0", "-m", "The notes.")
		sha := strings.TrimSpace(r.git("rev-parse", "notes"))
		r.git("tag", "-d", "notes")
		r.pushAccepted("refs/tags/v1.0.0", sha+":refs/tags/v1.0.0")
	})
	t.Run("a tree pushed as a tag is refused", func(t *testing.T) {
		r := newRepo(t)
		r.commit("Start", "The notes.")
		if out := r.pushRefused("v1.0.0", "HEAD^{tree}:refs/tags/v1.0.0"); !strings.Contains(out, "is a tree") {
			t.Fatalf("the refusal does not name the object's type:\n%s", out)
		}
	})
	t.Run("the suggested retag command quotes the tag name", func(t *testing.T) {
		r := newRepo(t)
		r.commit("Start")
		r.git("tag", "-a", "v1'2", "-m", "v1'2")
		if out := r.pushRefused("v1'2", "v1'2"); !strings.Contains(out, `git tag -a -f 'v1'\''2' -F notes.txt`) {
			t.Fatalf("the retag command does not quote the tag name:\n%s", out)
		}
	})
	// The hook reads a body without writing to the caller's repository.
	t.Run("a tag push from a repository that cannot be written is judged", func(t *testing.T) {
		r := newRepo(t)
		r.commit("Start")
		r.git("tag", "-a", "v1.0.0", "-m", "v1.0.0", "-m", "The notes.")
		r.git("tag", "-a", "v1.0.1", "-m", "v1.0.1")
		r.readOnly()
		r.pushAccepted("refs/tags/v1.0.0", "v1.0.0")
		r.pushRefused("v1.0.1", "v1.0.1")
	})
	t.Run("a tag push from a linked worktree is judged", func(t *testing.T) {
		r := newRepo(t)
		r.commit("Start")
		wt := *r
		wt.work = filepath.Join(filepath.Dir(r.work), "linked")
		r.git("worktree", "add", "-q", wt.work)
		wt.commit("Linked", "The notes.")
		wt.pushAccepted("refs/tags/v1.0.0", "HEAD:refs/tags/v1.0.0")
		wt.git("tag", "-a", "v1.0.1", "-m", "v1.0.1")
		wt.pushRefused("v1.0.1", "v1.0.1")
	})
	t.Run("an annotated tag with release notes is accepted", func(t *testing.T) {
		r := newRepo(t)
		r.commit("Start")
		r.git("tag", "-a", "v1.0.0", "-m", "v1.0.0", "-m", "- First note.\n- Second note.")
		r.pushAccepted("refs/tags/v1.0.0", "v1.0.0")
	})
	t.Run("a commit with a body pushed as a tag is accepted", func(t *testing.T) {
		r := newRepo(t)
		r.commit("Start", "The notes.")
		r.pushAccepted("refs/tags/v1.0.0", "HEAD:refs/tags/v1.0.0")
	})
	t.Run("deleting a remote version tag is accepted", func(t *testing.T) {
		r := newRepo(t)
		r.commit("Start")
		r.pushAccepted("refs/heads/main", "main")
		// A tag the hook would refuse, put on the remote behind its back.
		r.must(r.remote, "update-ref", "refs/tags/v1.0.0", strings.TrimSpace(r.git("rev-parse", "HEAD")))
		out, err := r.push(":refs/tags/v1.0.0")
		if err != nil {
			t.Fatalf("the deletion was refused: %v\n%s", err, out)
		}
		if r.remoteHas("refs/tags/v1.0.0") {
			t.Fatalf("the deletion succeeded but the remote still has v1.0.0\n%s", out)
		}
	})
	t.Run("a branch push is accepted", func(t *testing.T) {
		r := newRepo(t)
		r.commit("Start")
		r.pushAccepted("refs/heads/main", "main")
	})
	t.Run("a candidate tag without a body is accepted", func(t *testing.T) {
		r := newRepo(t)
		r.commit("Start")
		r.git("tag", "v1.0.0-rc.1")
		r.pushAccepted("refs/tags/v1.0.0-rc.1", "v1.0.0-rc.1")
	})
	t.Run("a tag outside v* without a body is accepted", func(t *testing.T) {
		r := newRepo(t)
		r.commit("Start")
		r.git("tag", "-a", "nightly", "-m", "nightly")
		r.pushAccepted("refs/tags/nightly", "nightly")
	})
}

// A branch push writes nothing, so it cannot clobber a caller's ref whose
// name a temporary ref of the hook's process might take.
func TestPrePushLeavesTheCallersRefsAloneOnABranchPush(t *testing.T) {
	r := newRepo(t)
	r.commit("Start")
	sha := strings.TrimSpace(r.git("rev-parse", "HEAD"))
	hook := filepath.Join(hooksDir(t), "pre-push")
	// exec keeps the shell's PID, the name the old hook's temporary ref took.
	cmd := exec.Command("sh", "-c", `git update-ref "refs/pre-push-check/$$" HEAD && exec "$0" origin "$1"`, hook, r.remote)
	cmd.Dir = r.work
	cmd.Env = r.env
	cmd.Stdin = strings.NewReader("refs/heads/main " + sha + " refs/heads/main " + strings.Repeat("0", len(sha)) + "\n")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the hook refused a branch push: %v\n%s", err, out)
	}
	if got := r.git("for-each-ref", "--format=%(objectname)", "refs/pre-push-check/"); strings.TrimSpace(got) != sha {
		t.Fatalf("the caller's refs/pre-push-check/<pid> is gone after a branch push: %q", got)
	}
}
