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
	env = append(env, "HOME="+home, "XDG_CONFIG_HOME="+home, "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
	r := &repo{t: t, work: filepath.Join(dir, "work"), remote: filepath.Join(dir, "remote.git"), env: env}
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

func (r *repo) pushAccepted(ref string, args ...string) {
	r.t.Helper()
	out, err := r.run(r.work, append([]string{"push", "origin"}, args...)...)
	if err != nil {
		r.t.Fatalf("push %v was refused: %v\n%s", args, err, out)
	}
	if !r.remoteHas(ref) {
		r.t.Fatalf("push %v succeeded but the remote has no %s\n%s", args, ref, out)
	}
}

func (r *repo) pushRefused(tag string, args ...string) {
	r.t.Helper()
	out, err := r.run(r.work, append([]string{"push", "origin"}, args...)...)
	if err == nil {
		r.t.Fatalf("push %v was accepted\n%s", args, out)
	}
	if want := "refusing to push tag " + tag; !strings.Contains(out, want) {
		r.t.Fatalf("push %v failed without the hook's %q:\n%s", args, want, out)
	}
	if r.remoteHas("refs/tags/" + tag) {
		r.t.Fatalf("push %v was refused but the remote has %s", args, tag)
	}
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
		out, err := r.run(r.work, "push", "origin", ":refs/tags/v1.0.0")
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
	t.Run("a tag outside v* without a body is accepted", func(t *testing.T) {
		r := newRepo(t)
		r.commit("Start")
		r.git("tag", "-a", "nightly", "-m", "nightly")
		r.pushAccepted("refs/tags/nightly", "nightly")
	})
}
