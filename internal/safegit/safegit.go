// Package safegit runs git on repositories an agent can write.
//
// A repository's own configuration names programs git runs: filters, diff
// and textconv drivers, hooks, an ssh command, a credential or remote
// helper, a signature checker. Its object store holds side files git takes
// on trust, such as a commit-graph that says which commits are whose
// parents. The Operator's commands read repositories an Epic's agents
// write, so git must neither run nor believe those.
//
// Command is enough for plumbing that reads objects, refs, and paths: what
// it can still run is a fixed list, turned off by name. Everything that
// reads the work tree, writes a ref, or talks to a remote runs in a View,
// where the repository's configuration is not read at all: names that
// select a program there are the repository's to invent (a filter's, a
// configured hook's), so no list of them is complete. The user's own
// (global and system) configuration applies in both.
package safegit

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// repoVars are the environment variables that point git at another
// repository or change its object graph (`git rev-parse --local-env-vars`,
// without the ones that carry configuration, which are the user's).
var repoVars = []string{
	"GIT_ALTERNATE_OBJECT_DIRECTORIES",
	"GIT_ATTR_SOURCE",
	"GIT_COMMON_DIR",
	"GIT_CONFIG",
	"GIT_DIR",
	"GIT_GRAFT_FILE",
	"GIT_IMPLICIT_WORK_TREE",
	"GIT_INDEX_FILE",
	"GIT_NAMESPACE",
	"GIT_OBJECT_DIRECTORY",
	"GIT_PREFIX",
	"GIT_PROTOCOL",
	"GIT_REPLACE_REF_BASE",
	"GIT_SHALLOW_FILE",
	"GIT_WORK_TREE",
}

// fixedVars are set for every git: its messages in English, no question on
// the terminal, no optional write to the index, no grafts or replace refs,
// and no fetch of a partial clone's missing object, which would run the
// repository's remote.
var fixedVars = []string{
	"LC_ALL=C",
	"GIT_GRAFT_FILE=",
	"GIT_NO_LAZY_FETCH=1",
	"GIT_NO_REPLACE_OBJECTS=1",
	"GIT_OPTIONAL_LOCKS=0",
	"GIT_TERMINAL_PROMPT=0",
}

// protocols are the transports git itself implements. Any other, ext::
// above all, runs a program the remote's URL names. The variable overrides
// every protocol.* setting; a user who set it keeps their own.
const protocols = "GIT_ALLOW_PROTOCOL=file:git:http:https:ssh"

// fixedArgs turn off what a repository can make plumbing run (the hooks in
// its hook directory, fsmonitor) or believe (a commit-graph, an untracked cache).
var fixedArgs = []string{
	"--no-pager",
	"--no-replace-objects",
	"-c", "core.commitGraph=false",
	"-c", "core.fsmonitor=false",
	"-c", "core.hooksPath=" + os.DevNull,
	"-c", "core.untrackedCache=false",
}

// Command is git with args, for plumbing that reads objects, refs, and
// paths, or writes objects. Commands that read the work tree, write a ref,
// show commits, or talk to a remote need a View.
func Command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", slices.Concat(fixedArgs, args)...)
	cmd.Env = environ(os.Environ())
	return cmd
}

func environ(base []string) []string {
	env := make([]string, 0, len(base)+len(fixedVars)+1)
	allowed := false
	for _, kv := range base {
		name, _, _ := strings.Cut(kv, "=")
		if slices.Contains(repoVars, name) {
			continue
		}
		allowed = allowed || name == "GIT_ALLOW_PROTOCOL"
		env = append(env, kv)
	}
	if !allowed {
		env = append(env, protocols)
	}
	return append(env, fixedVars...)
}

// View is a repository seen without its own configuration: git reads its
// HEAD, index, refs, objects, and work tree where they are, and takes as the
// repository's configuration a private copy of the settings that only
// describe data (kept). It is what git's contrib git-new-workdir does, with
// the configuration left out. Nothing in it is racy: the repository's
// configuration can change, and git does not read it.
type View struct {
	// Top is the physical top level of the work tree; "" for a bare
	// repository.
	Top    string
	dir    string
	gitDir string
	common string // the private common directory
}

// ErrNoWorkTree is Git's own answer that a directory is in no work tree.
var ErrNoWorkTree = errors.New("not in a git work tree")

// TopLevel is the physical top level of the work tree dir is in: the
// directory whose .git leads to the repository git finds from dir. The
// repository's core.worktree, which names any directory it likes, does not
// move it.
func TopLevel(ctx context.Context, dir string) (string, error) {
	r, err := discover(ctx, dir)
	return r.top, err
}

// CommonDir is the physical directory every worktree of the repository dir is
// in shares: the same one for a linked worktree and its main one, and no other
// repository's. ErrNoWorkTree for a directory in none.
func CommonDir(ctx context.Context, dir string) (string, error) {
	r, err := discover(ctx, dir)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(r.common)
}

type repository struct{ top, gitDir, common string }

func discover(ctx context.Context, dir string) (repository, error) {
	// One path to an answer, whose last line break alone is git's: a path can
	// hold others.
	ask := func(args ...string) (string, error) {
		out, err := output(Command(ctx, append([]string{"-C", dir, "rev-parse", "--path-format=absolute"}, args...)...))
		return strings.TrimSuffix(out, "\n"), err
	}
	out, err := ask("--is-inside-git-dir", "--git-dir")
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() == 128 && strings.Contains(err.Error(), "not a git repository") {
			err = fmt.Errorf("%w: %w", ErrNoWorkTree, err)
		}
		return repository{}, fmt.Errorf("find the repository of %s: %w", dir, err)
	}
	inside, gitDir, _ := strings.Cut(out, "\n")
	if inside == "true" {
		return repository{}, fmt.Errorf("find the work tree of %s: %w: it is inside %s", dir, ErrNoWorkTree, gitDir)
	}
	r := repository{gitDir: gitDir}
	if r.common, err = ask("--git-common-dir"); err != nil {
		return repository{}, fmt.Errorf("find the repository of %s: %w", dir, err)
	}
	git, err := os.Stat(r.gitDir)
	if err != nil {
		return repository{}, fmt.Errorf("find the repository of %s: %w", dir, err)
	}
	top, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return repository{}, fmt.Errorf("find the work tree of %s: %w", dir, err)
	}
	if top, err = filepath.Abs(top); err != nil {
		return repository{}, err
	}
	for ; ; top = filepath.Dir(top) {
		if fi, err := os.Stat(linked(top)); err == nil && os.SameFile(fi, git) {
			r.top = top
			return r, nil
		}
		if top == filepath.Dir(top) {
			return repository{}, fmt.Errorf("find the work tree of %s: %w: no .git above it leads to %s", dir, ErrNoWorkTree, r.gitDir)
		}
	}
}

// linked is the git directory top's .git is, or names when it is a file (a
// linked worktree's, a submodule's).
func linked(top string) string {
	path := filepath.Join(top, ".git")
	b, err := os.ReadFile(path)
	if err != nil {
		return path
	}
	name, ok := strings.CutPrefix(strings.TrimRight(string(b), "\r\n"), "gitdir: ")
	if ok && !filepath.IsAbs(name) {
		return filepath.Join(top, name)
	}
	return name
}

// Open makes a View of the repository whose work tree dir is in.
func Open(ctx context.Context, dir string) (*View, error) {
	r, err := discover(ctx, dir)
	if err != nil {
		return nil, err
	}
	return view(ctx, &View{Top: r.top, dir: dir, gitDir: r.gitDir}, r.common)
}

// OpenBare makes a View of the bare repository gitDir, whose refs it can
// write: a ref is locked and changed where it is.
func OpenBare(ctx context.Context, gitDir string) (*View, error) {
	v, err := view(ctx, &View{gitDir: gitDir}, gitDir)
	if err != nil {
		return nil, err
	}
	if err := v.logAsBare(ctx); err != nil {
		v.Close()
		return nil, fmt.Errorf("read the repository %s: %w", gitDir, err)
	}
	return v, nil
}

// logAsBare has git log the refs v writes as in a bare repository, none
// unless told to: given a common directory, git does not tell that the
// repository is bare.
func (v *View) logAsBare(ctx context.Context) error {
	const name = "core.logAllRefUpdates"
	_, err := output(v.Command(ctx, "config", "--get", name))
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 1 {
		_, err = output(v.Command(ctx, "config", "--file", filepath.Join(v.common, "config"), name, "false"))
	}
	return err
}

// view fills v, whose repository's common directory is common.
func view(ctx context.Context, v *View, common string) (*View, error) {
	var err error
	if v.common, err = os.MkdirTemp("", "corex-git-"); err != nil {
		return nil, err
	}
	if err := v.fill(ctx, common); err != nil {
		v.Close()
		return nil, fmt.Errorf("read the repository %s: %w", v.gitDir, err)
	}
	return v, nil
}

// shared are the parts of a repository's common directory a View shows as
// they are, each whether it exists yet or not: a lock or a file git makes
// through the link is the repository's. info/grafts and hooks are not among
// them.
var shared = []string{"objects", "refs", "packed-refs", "reftable", "shallow", "info/attributes", "info/exclude"}

func (v *View) fill(ctx context.Context, common string) error {
	if err := os.Mkdir(filepath.Join(v.common, "info"), 0o700); err != nil {
		return err
	}
	for _, name := range shared {
		if err := os.Symlink(filepath.Join(common, name), filepath.Join(v.common, name)); err != nil {
			return err
		}
	}
	config := filepath.Join(common, "config")
	settings, err := v.settings(ctx, config)
	if err != nil {
		return err
	}
	// A linked worktree, or a sparse one, keeps settings of its own.
	if perWorktree, err := v.worktreeConfig(ctx, config); err != nil {
		return err
	} else if perWorktree {
		own, err := v.settings(ctx, filepath.Join(v.gitDir, "config.worktree"))
		if err != nil {
			return err
		}
		settings = append(settings, own...)
	}
	var b strings.Builder
	for _, s := range settings {
		if s.kept() {
			s.write(&b)
		}
	}
	return os.WriteFile(filepath.Join(v.common, "config"), []byte(b.String()), 0o600)
}

// settings are those of the configuration file at path, without the files
// it includes; none when there is no such file.
func (v *View) settings(ctx context.Context, path string) ([]setting, error) {
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	out, err := output(Command(ctx, "-C", v.common, "config", "--file", path, "--no-includes", "--null", "--list"))
	if err != nil {
		return nil, err
	}
	var all []setting
	for rec := range strings.SplitSeq(strings.TrimSuffix(out, "\x00"), "\x00") {
		if rec == "" {
			continue
		}
		key, value, valued := strings.Cut(rec, "\n")
		all = append(all, setting{key: key, value: value, valued: valued})
	}
	return all, nil
}

// worktreeConfig is whether git reads a config.worktree too, by git's own
// reading of the configuration file at path.
func (v *View) worktreeConfig(ctx context.Context, path string) (bool, error) {
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	out, err := output(Command(ctx, "-C", v.common, "config", "--file", path, "--no-includes", "--type=bool", "--get", "extensions.worktreeConfig"))
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 1 {
		return false, nil // not set
	}
	return strings.TrimSpace(out) == "true", err
}

// Command is git with args in the View's directory.
func (v *View) Command(ctx context.Context, args ...string) *exec.Cmd {
	if v.Top != "" {
		args = slices.Concat([]string{"-C", v.dir}, args)
	}
	cmd := Command(ctx, args...)
	cmd.Env = append(cmd.Env, "GIT_DIR="+v.gitDir, "GIT_COMMON_DIR="+v.common)
	if v.Top != "" {
		cmd.Env = append(cmd.Env, "GIT_WORK_TREE="+v.Top)
	}
	return cmd
}

// Close removes the View's private directory, never what it shows.
func (v *View) Close() { _ = os.RemoveAll(v.common) }

func output(cmd *exec.Cmd) (string, error) {
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

// setting is one entry of a configuration file, as git lists it: key is
// section.name or section.subsection.name, the subsection as written and
// the rest in lowercase. An entry with no value at all means true.
type setting struct {
	key, value string
	valued     bool
}

// split is s's section, its subsection when it has one (one can be named
// ""), and its name.
func (s setting) split() (section string, sub *string, name string) {
	first, last := strings.IndexByte(s.key, '.'), strings.LastIndexByte(s.key, '.')
	if first < 0 {
		return s.key, nil, ""
	}
	if first < last {
		named := s.key[first+1 : last]
		sub = &named
	}
	return s.key[:first], sub, s.key[last+1:]
}

// describesData are the settings a View keeps, "section" or, with a
// subsection, "section.*": how the repository's objects, index, refs, and
// files are laid out and compared, and where its remotes are.
// None names a program. A setting not listed here is not the repository's
// to make in a View; the user can still make it in their own configuration.
var describesData = map[string][]string{
	"core": {
		"abbrev", "attributesfile", "autocrlf", "checkstat", "eol", "excludesfile", "filemode", "ignorecase",
		"logallrefupdates", "precomposeunicode", "protecthfs", "protectntfs", "quotepath", "repositoryformatversion",
		"safecrlf", "sharedrepository", "sparsecheckout", "sparsecheckoutcone", "symlinks", "trustctime",
	},
	"extensions": {"compatobjectformat", "objectformat", "partialclone", "refstorage"},
	"index":      {"sparse"},
	"remote.*":   {"fetch", "partialclonefilter", "promisor", "url"},
	"url.*":      {"insteadof"},
}

func (s setting) kept() bool {
	section, sub, name := s.split()
	if sub != nil {
		section += ".*"
	}
	return slices.Contains(describesData[section], name)
}

var quoted = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, "\t", `\t`, "\b", `\b`)

// write appends s in configuration file syntax, in a section of its own.
func (s setting) write(b *strings.Builder) {
	section, sub, name := s.split()
	b.WriteString("[" + section)
	if sub != nil {
		b.WriteString(` "` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(*sub) + `"`)
	}
	b.WriteString("]\n\t" + name)
	if s.valued {
		b.WriteString(` = "` + quoted.Replace(s.value) + `"`)
	}
	b.WriteString("\n")
}
