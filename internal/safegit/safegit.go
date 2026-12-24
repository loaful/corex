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
// reads the work tree or talks to a remote runs in a View, where the
// repository's configuration is not read at all: names that select a
// program there are the repository's to invent, so no list of them is
// complete. The user's own (global and system) configuration applies in
// both.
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
// the terminal, no optional write to the index, no replace refs, and no
// fetch of a partial clone's missing object, which would run the
// repository's remote.
var fixedVars = []string{
	"LC_ALL=C",
	"GIT_NO_LAZY_FETCH=1",
	"GIT_NO_REPLACE_OBJECTS=1",
	"GIT_OPTIONAL_LOCKS=0",
	"GIT_TERMINAL_PROMPT=0",
}

// protocols are the transports git itself implements. Any other, ext::
// above all, runs a program the remote's URL names. The variable overrides
// every protocol.* setting; a user who set it keeps their own.
const protocols = "GIT_ALLOW_PROTOCOL=file:git:http:https:ssh"

// fixedArgs turn off what a repository can make plumbing run (hooks,
// fsmonitor) or believe (a commit-graph, an untracked cache).
var fixedArgs = []string{
	"--no-pager",
	"--no-replace-objects",
	"-c", "core.commitGraph=false",
	"-c", "core.fsmonitor=false",
	"-c", "core.hooksPath=" + os.DevNull,
	"-c", "core.untrackedCache=false",
}

// Command is git with args, for plumbing that reads objects, refs, and
// paths, or writes objects and refs. Commands that read the work tree, show
// commits, or talk to a remote need a View.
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
	// Top is the physical top level of the work tree.
	Top    string
	dir    string
	gitDir string
	common string // the private common directory
}

// Open makes a View of the repository whose work tree dir is in.
func Open(ctx context.Context, dir string) (*View, error) {
	out, err := output(Command(ctx, "-C", dir, "rev-parse", "--path-format=absolute", "--show-toplevel", "--git-dir", "--git-common-dir"))
	if err != nil {
		return nil, fmt.Errorf("find the repository of %s: %w", dir, err)
	}
	paths := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(paths) != 3 {
		return nil, fmt.Errorf("find the repository of %s: git answered %q", dir, out)
	}
	v := &View{dir: dir, gitDir: paths[1]}
	if v.Top, err = filepath.EvalSymlinks(paths[0]); err != nil {
		return nil, fmt.Errorf("find the repository of %s: %w", dir, err)
	}
	if v.common, err = os.MkdirTemp("", "corex-git-"); err != nil {
		return nil, err
	}
	if err := v.fill(ctx, paths[2]); err != nil {
		v.Close()
		return nil, fmt.Errorf("read the repository of %s: %w", dir, err)
	}
	return v, nil
}

// shared are the parts of a repository's common directory a View shows as
// they are. info/grafts and hooks are not among them.
var shared = []string{"objects", "refs", "packed-refs", "reftable", "shallow", "info/attributes", "info/exclude"}

func (v *View) fill(ctx context.Context, common string) error {
	if err := os.Mkdir(filepath.Join(v.common, "info"), 0o700); err != nil {
		return err
	}
	for _, name := range shared {
		real := filepath.Join(common, name)
		if _, err := os.Lstat(real); errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		if err := os.Symlink(real, filepath.Join(v.common, name)); err != nil {
			return err
		}
	}
	settings, err := v.settings(ctx, filepath.Join(common, "config"))
	if err != nil {
		return err
	}
	// A linked worktree, or a sparse one, keeps settings of its own.
	if slices.ContainsFunc(settings, func(s setting) bool { return s.key == "extensions.worktreeconfig" && s.isTrue() }) {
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

// Command is git with args in the View's directory.
func (v *View) Command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := Command(ctx, slices.Concat([]string{"-C", v.dir}, args)...)
	cmd.Env = append(cmd.Env, "GIT_DIR="+v.gitDir, "GIT_COMMON_DIR="+v.common, "GIT_WORK_TREE="+v.Top)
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

func (s setting) isTrue() bool {
	switch strings.ToLower(s.value) {
	case "true", "yes", "on", "1":
		return true
	}
	return !s.valued
}

func (s setting) split() (section, sub, name string) {
	first, last := strings.IndexByte(s.key, '.'), strings.LastIndexByte(s.key, '.')
	if first < 0 {
		return s.key, "", ""
	}
	if first < last {
		sub = s.key[first+1 : last]
	}
	return s.key[:first], sub, s.key[last+1:]
}

// describesData are the settings a View keeps: how the repository's objects,
// index, and files are laid out and compared, and where its remotes are.
// None names a program. A setting not listed here is not the repository's
// to make in a View; the user can still make it in their own configuration.
var describesData = map[string][]string{
	"core": {
		"abbrev", "attributesfile", "autocrlf", "checkstat", "eol", "excludesfile", "filemode", "ignorecase",
		"precomposeunicode", "protecthfs", "protectntfs", "quotepath", "repositoryformatversion", "safecrlf",
		"sparsecheckout", "sparsecheckoutcone", "symlinks", "trustctime",
	},
	"extensions": {"compatobjectformat", "objectformat", "partialclone", "refstorage"},
	"index":      {"sparse"},
	"remote":     {"fetch", "partialclonefilter", "promisor", "url"},
	"url":        {"insteadof"},
}

func (s setting) kept() bool {
	section, _, name := s.split()
	return slices.Contains(describesData[section], name)
}

var quoted = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, "\t", `\t`, "\b", `\b`)

// write appends s in configuration file syntax, in a section of its own.
func (s setting) write(b *strings.Builder) {
	section, sub, name := s.split()
	b.WriteString("[" + section)
	if sub != "" {
		b.WriteString(` "` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(sub) + `"`)
	}
	b.WriteString("]\n\t" + name)
	if s.valued {
		b.WriteString(` = "` + quoted.Replace(s.value) + `"`)
	}
	b.WriteString("\n")
}
