package safegit

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// plain is git as a user runs it, with the repository's configuration.
func plain(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "protocol.file.allow=always"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func viewed(t *testing.T, dir string, args ...string) string {
	t.Helper()
	v, err := Open(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	out, err := v.Command(context.Background(), args...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in a view: %v\n%s", args, err, out)
	}
	return string(out)
}

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

// userConfig replaces the user's git configuration with body.
func userConfig(t *testing.T, body string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "gitconfig")
	write(t, path, body)
	t.Setenv("GIT_CONFIG_GLOBAL", path)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
}

// newRepo is a repository of two commits, its f.txt changed since to
// another text as long, which git must read, through its filter, to tell.
func newRepo(t *testing.T, initArgs ...string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "repo")
	plain(t, t.TempDir(), append(append([]string{"init", "-q", "-b", "main"}, initArgs...), dir)...)
	write(t, filepath.Join(dir, "f.txt"), "one\n")
	plain(t, dir, "add", ".")
	plain(t, dir, "commit", "-q", "-m", "one")
	write(t, filepath.Join(dir, "g.txt"), "g\n")
	plain(t, dir, "add", ".")
	plain(t, dir, "commit", "-q", "-m", "two")
	write(t, filepath.Join(dir, "f.txt"), "two\n")
	return dir
}

// Every program a repository's own files can name for a read of it runs
// under plain git (or the case proves nothing) and does not in a View.
func TestAViewRunsNoProgramTheRepositoryNames(t *testing.T) {
	status := []string{"status", "--porcelain"}
	diff := []string{"diff", "HEAD~1", "--"}
	attr := func(t *testing.T, dir, line string) { write(t, filepath.Join(dir, ".gitattributes"), line+"\n") }
	for _, c := range []struct {
		name string
		args []string
		arm  func(t *testing.T, dir, run string)
	}{
		{"clean filter", status, func(t *testing.T, dir, run string) {
			attr(t, dir, "f.txt filter=x")
			plain(t, dir, "config", "filter.x.clean", run+"; cat")
		}},
		{"filter process", status, func(t *testing.T, dir, run string) {
			attr(t, dir, "f.txt filter=x")
			plain(t, dir, "config", "filter.x.process", run)
		}},
		{"filter chosen in info/attributes", diff, func(t *testing.T, dir, run string) {
			write(t, filepath.Join(dir, ".git", "info", "attributes"), "f.txt filter=x\n")
			plain(t, dir, "config", "filter.x.clean", run+"; cat")
		}},
		{"filter in an included file", status, func(t *testing.T, dir, run string) {
			attr(t, dir, "f.txt filter=x")
			inc := filepath.Join(dir, ".git", "more")
			plain(t, dir, "config", "--file", inc, "filter.x.clean", run+"; cat")
			plain(t, dir, "config", "include.path", inc)
		}},
		{"filter in config.worktree", status, func(t *testing.T, dir, run string) {
			attr(t, dir, "f.txt filter=x")
			plain(t, dir, "config", "extensions.worktreeConfig", "true")
			plain(t, dir, "config", "--worktree", "filter.x.clean", run+"; cat")
		}},
		{"external diff", diff, func(t *testing.T, dir, run string) { plain(t, dir, "config", "diff.external", run+"; true") }},
		{"textconv", diff, func(t *testing.T, dir, run string) {
			attr(t, dir, "f.txt diff=x")
			plain(t, dir, "config", "diff.x.textconv", run+"; cat")
		}},
		{"fsmonitor", status, func(t *testing.T, dir, run string) { plain(t, dir, "config", "core.fsmonitor", run+"; true") }},
		{"signature checker", []string{"log", "-1"}, func(t *testing.T, dir, run string) {
			gpg := filepath.Join(t.TempDir(), "gpg")
			write(t, gpg, "#!/bin/sh\n"+run+"\n")
			tree := strings.TrimSpace(plain(t, dir, "rev-parse", "HEAD^{tree}"))
			raw := filepath.Join(t.TempDir(), "commit")
			write(t, raw, "tree "+tree+"\nauthor t <t> 1 +0000\ncommitter t <t> 1 +0000\ngpgsig -----BEGIN PGP SIGNATURE-----\n \n x\n -----END PGP SIGNATURE-----\n\nsigned\n")
			plain(t, dir, "update-ref", "HEAD", strings.TrimSpace(plain(t, dir, "hash-object", "-t", "commit", "-w", raw)))
			plain(t, dir, "config", "log.showSignature", "true")
			plain(t, dir, "config", "gpg.program", gpg)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			userConfig(t, "")
			dir := newRepo(t)
			ran := filepath.Join(t.TempDir(), "ran")
			c.arm(t, dir, "touch '"+ran+"'")
			viewed(t, dir, c.args...)
			if _, err := os.Stat(ran); err == nil {
				t.Fatal("the repository's program ran in a view")
			}
			_ = exec.Command("git", append([]string{"-C", dir}, c.args...)...).Run()
			if _, err := os.Stat(ran); err != nil {
				t.Fatal("setup: plain git does not run it either")
			}
		})
	}
}

// Reaching a remote runs only what the user configured: each program the
// repository names for it runs under plain git and does not in a View.
func TestAViewReachesARemoteWithoutTheRepositorysPrograms(t *testing.T) {
	for _, c := range []struct {
		name string
		arm  func(t *testing.T, dir, prog string)
	}{
		{"ssh command", func(t *testing.T, dir, prog string) {
			plain(t, dir, "remote", "add", "origin", "ssh://host.invalid/r")
			plain(t, dir, "config", "core.sshCommand", prog)
		}},
		{"ext transport", func(t *testing.T, dir, prog string) {
			plain(t, dir, "remote", "add", "origin", "ext::"+prog)
			plain(t, dir, "config", "protocol.ext.allow", "always")
		}},
		{"upload-pack", func(t *testing.T, dir, prog string) {
			plain(t, dir, "remote", "add", "origin", dir)
			plain(t, dir, "config", "remote.origin.uploadpack", prog)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			// A user's ssh that fails at once, so nothing leaves this machine.
			userConfig(t, "[core]\n\tsshCommand = false\n")
			dir := newRepo(t)
			ran := filepath.Join(t.TempDir(), "ran")
			prog := filepath.Join(t.TempDir(), "prog")
			write(t, prog, "#!/bin/sh\ntouch '"+ran+"'\nexit 1\n")
			c.arm(t, dir, prog)
			v, err := Open(context.Background(), dir)
			if err != nil {
				t.Fatal(err)
			}
			defer v.Close()
			_ = v.Command(context.Background(), "ls-remote", "origin").Run()
			if _, err := os.Stat(ran); err == nil {
				t.Fatal("the repository's program ran in a view")
			}
			_ = exec.Command("git", "-C", dir, "ls-remote", "origin").Run()
			if _, err := os.Stat(ran); err != nil {
				t.Fatal("setup: plain git does not run it either")
			}
		})
	}
}

// The work tree is where its .git is, whatever directory the repository's
// core.worktree names, and a submodule, whose core.worktree is git's own,
// is found as git finds it.
func TestTheRepositoryDoesNotMoveItsWorkTree(t *testing.T) {
	ctx := context.Background()
	userConfig(t, "")
	physical := func(dir string) string {
		t.Helper()
		p, err := filepath.EvalSymlinks(dir)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	other := physical(t.TempDir())
	write(t, filepath.Join(other, "f.txt"), "elsewhere\n")
	repo := physical(newRepo(t))
	write(t, filepath.Join(repo, "sub", "s.txt"), "s\n")
	linkedTree := filepath.Join(physical(t.TempDir()), "wt")
	plain(t, repo, "worktree", "add", "-q", "-b", "side", linkedTree)
	write(t, filepath.Join(linkedTree, "f.txt"), "two\n")
	super := physical(newRepo(t))
	plain(t, super, "submodule", "--quiet", "add", repo, "mod")

	plain(t, repo, "config", "core.worktree", other)
	plain(t, repo, "config", "extensions.worktreeConfig", "true")
	plain(t, linkedTree, "config", "--worktree", "core.worktree", other)
	for _, c := range []struct{ dir, top string }{
		{repo, repo},
		{filepath.Join(repo, "sub"), repo},
		{linkedTree, linkedTree},
		{filepath.Join(super, "mod"), filepath.Join(super, "mod")},
	} {
		if top, err := TopLevel(ctx, c.dir); err != nil || top != c.top {
			t.Errorf("TopLevel(%s) = %q %v, want %q", c.dir, top, err, c.top)
		}
		if got := viewed(t, c.dir, "diff", "HEAD", "--"); strings.Contains(got, "elsewhere") {
			t.Errorf("a view of %s shows another directory's file:\n%s", c.dir, got)
		}
	}
	for _, dir := range []string{repo, linkedTree} {
		if got := strings.TrimSpace(plain(t, dir, "rev-parse", "--show-toplevel")); got != other {
			t.Fatalf("setup: plain git reads %s, not the directory core.worktree names", got)
		}
	}

	bare := filepath.Join(t.TempDir(), "r.git")
	plain(t, t.TempDir(), "init", "-q", "--bare", bare)
	for _, dir := range []string{t.TempDir(), bare, filepath.Join(super, ".git", "refs")} {
		if top, err := TopLevel(ctx, dir); !errors.Is(err, ErrNoWorkTree) {
			t.Errorf("TopLevel(%s) = %q %v, want none", dir, top, err)
		}
	}
	ended, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := TopLevel(ended, super); err == nil || errors.Is(err, ErrNoWorkTree) {
		t.Errorf("a lookup that never ran: %v", err)
	}
}

// A ref written in a bare repository's View is the repository's own: its
// locks hold, its packed refs and reflog are kept, and no hook runs, one the
// repository's configuration names included.
func TestABareViewWritesTheRepositorysRefsAndRunsNoHook(t *testing.T) {
	ctx := context.Background()
	for _, format := range []string{"files", "reftable"} {
		t.Run(format, func(t *testing.T) {
			userConfig(t, "")
			src := newRepo(t)
			one, two := strings.TrimSpace(plain(t, src, "rev-parse", "HEAD~1")), strings.TrimSpace(plain(t, src, "rev-parse", "HEAD"))
			bare := filepath.Join(t.TempDir(), "r.git")
			plain(t, t.TempDir(), "init", "-q", "--bare", "--ref-format="+format, bare)
			plain(t, src, "push", "-q", bare, one+":refs/heads/main", two+":refs/heads/two")
			plain(t, bare, "update-ref", "-d", "refs/heads/two")
			plain(t, bare, "pack-refs", "--all")
			plain(t, bare, "config", "core.logAllRefUpdates", "true")
			plain(t, bare, "update-ref", "refs/heads/logged", one)
			ran := filepath.Join(t.TempDir(), "ran")
			plain(t, bare, "config", "hook.x.event", "reference-transaction")
			plain(t, bare, "config", "hook.x.command", "sh -c \"touch '"+ran+"'\"")
			write(t, filepath.Join(bare, "hooks", "reference-transaction"), "#!/bin/sh\ntouch '"+ran+"'\n")

			update := func(args ...string) error {
				t.Helper()
				v, err := OpenBare(ctx, bare)
				if err != nil {
					t.Fatal(err)
				}
				defer v.Close()
				return v.Command(ctx, append([]string{"update-ref"}, args...)...).Run()
			}
			if err := update("refs/heads/main", two, one); err != nil {
				t.Fatal(err)
			}
			if err := update("refs/heads/main", one, one); err == nil {
				t.Error("an update from a value the ref no longer has was made")
			}
			if err := update("refs/heads/new", two, ""); err != nil {
				t.Error(err)
			}
			if err := update("-d", "refs/heads/logged"); err != nil {
				t.Error(err)
			}
			if _, err := os.Stat(ran); err == nil {
				t.Fatal("the repository's hook ran")
			}
			if got, want := plain(t, bare, "for-each-ref", "--format=%(refname) %(objectname)"), "refs/heads/main "+two+"\nrefs/heads/new "+two+"\n"; got != want {
				t.Errorf("refs:\n%swant:\n%s", got, want)
			}
			if got := plain(t, bare, "reflog", "show", "--format=%H", "refs/heads/main"); !strings.HasPrefix(got, two) {
				t.Errorf("the update is not in the reflog: %q", got)
			}
			if format == "files" {
				write(t, filepath.Join(bare, "refs", "heads", "main.lock"), "")
				if err := update("refs/heads/main", one, two); err == nil {
					t.Error("a locked ref was updated")
				}
				if err := os.Remove(filepath.Join(bare, "refs", "heads", "main.lock")); err != nil {
					t.Fatal(err)
				}
			}
			plain(t, bare, "update-ref", "refs/heads/again", two)
			if _, err := os.Stat(ran); err != nil {
				t.Fatal("setup: plain git does not run the hook either")
			}
		})
	}
}

// A bare repository told to log its refs gets its first reflog from a View,
// where the repository keeps them; one not told to gets none.
func TestABareViewLogsRefsAsTheRepositoryDoes(t *testing.T) {
	for _, value := range []string{"true", "always", "false", ""} {
		t.Run("logAllRefUpdates="+value, func(t *testing.T) {
			userConfig(t, "")
			src := newRepo(t)
			one, two := strings.TrimSpace(plain(t, src, "rev-parse", "HEAD~1")), strings.TrimSpace(plain(t, src, "rev-parse", "HEAD"))
			bare := filepath.Join(t.TempDir(), "r.git")
			plain(t, t.TempDir(), "init", "-q", "--bare", "--shared=group", bare)
			plain(t, src, "push", "-q", bare, one+":refs/heads/main", two+":refs/heads/two")
			if value != "" {
				plain(t, bare, "config", "core.logAllRefUpdates", value)
			}
			logs := filepath.Join(bare, "logs")
			if _, err := os.Stat(logs); err == nil {
				t.Fatal("setup: the repository has reflogs already")
			}
			v, err := OpenBare(context.Background(), bare)
			if err != nil {
				t.Fatal(err)
			}
			out, err := v.Command(context.Background(), "update-ref", "refs/heads/main", two, one).CombinedOutput()
			v.Close()
			if err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			_, err = os.Stat(logs)
			if value == "false" || value == "" {
				if err == nil {
					t.Error("a reflog directory was made for a repository that keeps none")
				}
				return
			}
			if got := plain(t, bare, "reflog", "show", "--format=%H", "refs/heads/main"); got != two+"\n" {
				t.Errorf("reflog %q, want %s", got, two)
			}
		})
	}
}

// Whether config.worktree counts is git's own reading of the setting, and a
// setting git reads under another name than it seems is not kept.
func TestAViewReadsSettingsAsGitDoes(t *testing.T) {
	for _, c := range []struct{ name, config string }{
		{"a number", "[extensions]\n\tworktreeConfig = 2\n"},
		{"no value", "[extensions]\n\tworktreeConfig\n"},
		{"set again to false", "[extensions]\n\tworktreeConfig = true\n[extensions]\n\tworktreeConfig = false\n"},
		{"zero", "[extensions]\n\tworktreeConfig = 0\n"},
		{"an empty subsection", "[core \"\"]\n\tautocrlf = true\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			userConfig(t, "")
			dir := newRepo(t)
			config := filepath.Join(dir, ".git", "config")
			b, err := os.ReadFile(config)
			if err != nil {
				t.Fatal(err)
			}
			write(t, config, string(b)+c.config)
			write(t, filepath.Join(dir, ".git", "config.worktree"), "[core]\n\tautocrlf = true\n")
			write(t, filepath.Join(dir, "f.txt"), "one\r\n")
			args := []string{"diff", "HEAD", "--"}
			if got, want := viewed(t, dir, args...), plain(t, dir, args...); got != want {
				t.Errorf("in a view:\n%s\nplain git:\n%s", got, want)
			}
		})
	}
}

// The user's own configuration still applies in a View, a file included for
// a remote's URL too: the ssh key an account pushes with is chosen so.
func TestAViewKeepsTheUsersConfiguration(t *testing.T) {
	ran := filepath.Join(t.TempDir(), "ran")
	ssh := filepath.Join(t.TempDir(), "ssh")
	write(t, ssh, "#!/bin/sh\ntouch '"+ran+"'\nexit 1\n")
	inc := filepath.Join(t.TempDir(), "account")
	write(t, inc, "[core]\n\tsshCommand = "+ssh+"\n")
	userConfig(t, "[includeIf \"hasconfig:remote.*.url:ssh://host.invalid/me/**\"]\n\tpath = "+inc+"\n")
	dir := newRepo(t)
	plain(t, dir, "remote", "add", "origin", "ssh://host.invalid/me/r")
	v, err := Open(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	_ = v.Command(context.Background(), "ls-remote", "origin").Run()
	if _, err := os.Stat(ran); err != nil {
		t.Fatal("the user's ssh command for this remote did not run")
	}
}

// A View reads each layout git gives a repository as plain git does.
func TestAViewReadsWhatGitReads(t *testing.T) {
	for _, c := range []struct {
		name string
		make func(t *testing.T) string
	}{
		{"plain", func(t *testing.T) string { return newRepo(t) }},
		{"subdirectory", func(t *testing.T) string {
			dir := newRepo(t)
			write(t, filepath.Join(dir, "sub", "new.txt"), "n\n")
			return filepath.Join(dir, "sub")
		}},
		{"a line break in its path", func(t *testing.T) string {
			dir := filepath.Join(filepath.Dir(newRepo(t)), "a\nb\n\nc")
			if err := os.Rename(filepath.Join(filepath.Dir(dir), "repo"), dir); err != nil {
				t.Fatal(err)
			}
			wt := filepath.Join(t.TempDir(), "w\nt")
			plain(t, dir, "worktree", "add", "-q", "-b", "side", wt)
			write(t, filepath.Join(wt, "f.txt"), "side\n")
			return wt
		}},
		{"linked worktree", func(t *testing.T) string {
			dir := newRepo(t)
			plain(t, dir, "config", "extensions.worktreeConfig", "true")
			wt := filepath.Join(t.TempDir(), "wt")
			plain(t, dir, "worktree", "add", "-q", "-b", "side", wt)
			write(t, filepath.Join(wt, "f.txt"), "side\n")
			write(t, filepath.Join(wt, "new.txt"), "n\n")
			return wt
		}},
		{"linked worktree of a bare repository", func(t *testing.T) string {
			bare := filepath.Join(t.TempDir(), "r.git")
			plain(t, t.TempDir(), "clone", "-q", "--bare", newRepo(t), bare)
			wt := filepath.Join(t.TempDir(), "wt")
			plain(t, bare, "worktree", "add", "-q", wt, "main")
			write(t, filepath.Join(wt, "f.txt"), "side\n")
			return wt
		}},
		{"sha256", func(t *testing.T) string { return newRepo(t, "--object-format=sha256") }},
		{"reftable", func(t *testing.T) string { return newRepo(t, "--ref-format=reftable") }},
		{"packed refs", func(t *testing.T) string {
			dir := newRepo(t)
			plain(t, dir, "update-ref", "refs/remotes/origin/main", "HEAD~1")
			plain(t, dir, "pack-refs", "--all")
			return dir
		}},
		{"shallow clone", func(t *testing.T) string {
			src := newRepo(t)
			plain(t, src, "commit", "-q", "--allow-empty", "-m", "three")
			dir := filepath.Join(t.TempDir(), "clone")
			plain(t, t.TempDir(), "clone", "-q", "--depth=2", "file://"+src, dir)
			return dir
		}},
		{"excluded files", func(t *testing.T) string {
			dir := newRepo(t)
			write(t, filepath.Join(dir, ".git", "info", "exclude"), "*.log\n")
			write(t, filepath.Join(dir, "a.log"), "x\n")
			write(t, filepath.Join(dir, "a.new"), "x\n")
			return dir
		}},
		{"line endings", func(t *testing.T) string {
			dir := newRepo(t)
			plain(t, dir, "config", "core.autocrlf", "true")
			write(t, filepath.Join(dir, "f.txt"), "one\r\n")
			return dir
		}},
		{"file modes ignored", func(t *testing.T) string {
			dir := newRepo(t)
			plain(t, dir, "config", "core.fileMode", "false")
			if err := os.Chmod(filepath.Join(dir, "g.txt"), 0o600); err != nil {
				t.Fatal(err)
			}
			return dir
		}},
		{"sparse", func(t *testing.T) string {
			dir := newRepo(t)
			write(t, filepath.Join(dir, "a", "a.txt"), "a\n")
			write(t, filepath.Join(dir, "b", "b.txt"), "b\n")
			plain(t, dir, "add", ".")
			plain(t, dir, "commit", "-q", "-m", "three")
			plain(t, dir, "sparse-checkout", "set", "--cone", "--sparse-index", "a")
			write(t, filepath.Join(dir, "a", "a.txt"), "changed\n")
			return dir
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			userConfig(t, "")
			dir := c.make(t)
			for _, args := range [][]string{
				{"status", "--porcelain=v1", "--untracked-files=all"},
				{"diff", "HEAD~1", "--"},
				{"log", "--format=%H %s"},
				{"for-each-ref"},
				{"rev-list", "--count", "HEAD", "--not", "--remotes"},
				{"rev-parse", "HEAD"},
			} {
				if got, want := viewed(t, dir, args...), plain(t, dir, args...); got != want {
					t.Errorf("git %v in a view:\n%s\nplain git:\n%s", args, got, want)
				}
			}
		})
	}
}

// What a View keeps survives the copy byte for byte, whatever it quotes.
func TestAViewCopiesSettingsExactly(t *testing.T) {
	userConfig(t, "")
	dir := newRepo(t)
	url := "/a b/\"q\"\\back;#x\ttab"
	plain(t, dir, "config", `remote.od"d.na\me.url`, url)
	plain(t, dir, "config", "remote.origin.fetch", "+refs/heads/*:refs/remotes/origin/*")
	plain(t, dir, "config", "--add", "remote.origin.fetch", "+refs/pull/*:refs/pull/*")
	config := filepath.Join(dir, ".git", "config")
	b, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	write(t, config, string(b)+"[core]\n\tignoreCase\n")
	if got := viewed(t, dir, "config", "--get", `remote.od"d.na\me.url`); got != url+"\n" {
		t.Errorf("url %q, want %q", got, url)
	}
	if got := viewed(t, dir, "config", "--get-all", "remote.origin.fetch"); strings.Count(got, "\n") != 2 {
		t.Errorf("fetch %q, want both", got)
	}
	if got := viewed(t, dir, "config", "--type=bool", "--get", "core.ignorecase"); got != "true\n" {
		t.Errorf("a setting with no value reads %q", got)
	}
}

// Close removes the private directory and nothing it showed.
func TestClosingAViewLeavesTheRepository(t *testing.T) {
	dir := newRepo(t)
	v, err := Open(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	v.Close()
	if _, err := os.Stat(v.common); !os.IsNotExist(err) {
		t.Errorf("the private directory is still there: %v", err)
	}
	plain(t, dir, "fsck", "--strict")
}

// The environment cannot point git at another repository, and a user's own
// list of protocols stands.
func TestCommandsEnvironment(t *testing.T) {
	env := environ([]string{"GIT_DIR=/x", "GIT_COMMON_DIR=/x", "GIT_SSH_COMMAND=ssh -i k", "PATH=/bin"})
	joined := "\n" + strings.Join(env, "\n") + "\n"
	for _, gone := range []string{"\nGIT_DIR=", "\nGIT_COMMON_DIR="} {
		if strings.Contains(joined, gone) {
			t.Errorf("%q kept in %q", gone, env)
		}
	}
	for _, kept := range []string{"\nGIT_SSH_COMMAND=ssh -i k\n", "\nPATH=/bin\n", "\n" + protocols + "\n"} {
		if !strings.Contains(joined, kept) {
			t.Errorf("%q missing from %q", kept, env)
		}
	}
	own := strings.Join(environ([]string{"GIT_ALLOW_PROTOCOL=https"}), "\n")
	if strings.Contains(own, protocols) || !strings.Contains(own, "GIT_ALLOW_PROTOCOL=https") {
		t.Errorf("the user's protocols were replaced: %q", own)
	}
}
