package install

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/loaful/corex/internal/fsutil"
)

// Folder trust lives in two stores the harnesses own and write themselves:
// Claude Code's global config (~/.claude.json, or .claude.json under
// CLAUDE_CONFIG_DIR) and Codex's config.toml. These functions read them and
// set one project's trust, changing nothing else; package trust decides
// when.

// ClaudeTrustedProjects lists the project keys file marks
// hasTrustDialogAccepted. A missing file trusts nothing.
func ClaudeTrustedProjects(file string) (map[string]bool, error) {
	b, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]bool{}, nil
	}
	if err != nil {
		return nil, err
	}
	var doc struct {
		Projects map[string]struct {
			Accepted bool `json:"hasTrustDialogAccepted"`
		} `json:"projects"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	out := map[string]bool{}
	for k, p := range doc.Projects {
		if p.Accepted {
			out[k] = true
		}
	}
	return out, nil
}

// claudeLockStale is proper-lockfile's default: Claude Code refreshes a lock
// it holds well inside it, so an older one belongs to a process that died.
const claudeLockStale = 10 * time.Second

// TrustClaudeProject sets projects[root].hasTrustDialogAccepted = true in
// Claude Code's global config file, keeping every other key and their order.
// It follows Claude's own protocol: hold the <file>.lock directory, re-read
// the file under it, replace it atomically, and read it back. changed is
// false when the key was already set; nothing is written then.
func TrustClaudeProject(ctx context.Context, file, root string) (changed bool, err error) {
	if r, err := filepath.EvalSymlinks(file); err == nil {
		file = r // replace the target, never a symlink the user keeps
	} else if st, lerr := os.Lstat(file); lerr == nil && st.Mode()&fs.ModeSymlink != 0 {
		return false, fmt.Errorf("%s is a symlink whose target cannot be resolved (%v); fix the link or trust the folder in Claude once", file, err)
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return false, err
	}
	unlock, err := claudeLock(ctx, file+".lock")
	if err != nil {
		return false, err
	}
	defer unlock()
	mode := fs.FileMode(0o600)
	b, err := os.ReadFile(file)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return false, err
	default:
		if st, err := os.Stat(file); err == nil {
			mode = st.Mode().Perm()
		}
	}
	doc, err := parseObject(b)
	if err != nil {
		return false, fmt.Errorf("%s: %w", file, err)
	}
	projects, err := childObject(doc, "projects")
	if err != nil {
		return false, fmt.Errorf("%s: %w", file, err)
	}
	project, err := childObject(projects, root)
	if err != nil {
		return false, fmt.Errorf("%s: projects[%q]: %w", file, root, err)
	}
	if v, _ := project.get("hasTrustDialogAccepted"); v == true {
		return false, nil
	}
	project.set("hasTrustDialogAccepted", true)
	out, err := marshal(doc)
	if err != nil {
		return false, err
	}
	if err := fsutil.WriteAtomic(file, out); err != nil {
		return false, err
	}
	if err := os.Chmod(file, mode); err != nil {
		return true, err
	}
	trusted, err := ClaudeTrustedProjects(file)
	if err != nil {
		return true, err
	}
	if !trusted[root] {
		return true, fmt.Errorf("%s: projects[%q] was written but does not read back as trusted", file, root)
	}
	return true, nil
}

// childObject is o[k] as an object, set to an empty one when absent.
func childObject(o *object, k string) (*object, error) {
	v, ok := o.get(k)
	if !ok || v == nil {
		c := newObject()
		o.set(k, c)
		return c, nil
	}
	c, ok := v.(*object)
	if !ok {
		return nil, fmt.Errorf("%q is not an object", k)
	}
	return c, nil
}

// claudeLock takes proper-lockfile's directory lock at path, waiting while
// a live holder keeps it and taking over a stale one.
func claudeLock(ctx context.Context, path string) (func(), error) {
	for {
		err := os.Mkdir(path, 0o700)
		if err == nil {
			return func() { _ = os.Remove(path) }, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
		if st, serr := os.Stat(path); serr == nil && time.Since(st.ModTime()) > claudeLockStale {
			_ = os.Remove(path)
			continue
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("lock %s: %w", path, ctx.Err())
		case <-time.After(25 * time.Millisecond):
		}
	}
}

// CodexProjectTrusted reports whether config marks any of keys
// trust_level = "trusted". A missing file trusts nothing.
func CodexProjectTrusted(config string, keys ...string) (bool, error) {
	return codexProjectHasTrustLevel(config, "trusted", keys...)
}

// CodexProjectDistrusted reports whether config marks any of keys
// trust_level = "untrusted": the user's own "no" to that project.
func CodexProjectDistrusted(config string, keys ...string) (bool, error) {
	return codexProjectHasTrustLevel(config, "untrusted", keys...)
}

func codexProjectHasTrustLevel(config, level string, keys ...string) (bool, error) {
	c, err := readCodexConfig(config)
	if err != nil {
		return false, err
	}
	for _, k := range keys {
		if codexTrustLevel(c.doc, k) == level {
			return true, nil
		}
	}
	return false, nil
}

func codexProjects(doc map[string]any) map[string]any {
	projects, _ := doc["projects"].(map[string]any)
	return projects
}

func codexTrustLevel(doc map[string]any, root string) any {
	v, _ := codexValue(doc, "projects", root, "trust_level")
	return v
}

// TrustCodexProject sets projects."<root>".trust_level = "trusted" in
// config by lines (writeCodexEdit), keeping the rest of the file and its
// comments; the edit is checked with go-toml before it replaces the file.
// Codex states no lock protocol for config.toml, so callers serialize their
// own writes. changed is false when it was already set.
func TrustCodexProject(config, root string) (changed bool, err error) {
	c, err := readCodexConfig(config)
	if err != nil {
		return false, err
	}
	if codexTrustLevel(c.doc, root) == "trusted" {
		return false, nil
	}
	_, exists := codexProjects(c.doc)[root]
	edits := func(lines []string) [][]string { return codexTrustEdits(lines, root, exists) }
	check := codexKeyEditCheck([]string{"projects", root, "trust_level"}, "trusted", "the edit did not trust the project")
	if err := writeCodexEdit(config, edits, check, fmt.Sprintf("add [projects.%s] trust_level = \"trusted\" by hand", strconv.Quote(root))); err != nil {
		return false, err
	}
	return true, nil
}

var (
	trustLevelLine = regexp.MustCompile(`^(\s*trust_level\s*=\s*)([^#]*?)(\s*(#.*)?)$`)
	projectsHeader = regexp.MustCompile(`^\s*\[\s*projects\s*\.`)
)

// codexTrustEdits are the ways to trust root by lines: rewrite a
// trust_level line, insert one after a [projects.…] header, or append the
// table. A candidate in the wrong table changes another project, so
// codexKeyEditCheck refuses it and the next is tried. A project the file
// does not hold yet takes the appended table first: each other candidate
// costs a parse, and a config holds hundreds of projects.
func codexTrustEdits(lines []string, root string, exists bool) [][]string {
	table := slices.Clone(lines)
	if len(table) > 0 && strings.TrimSpace(table[len(table)-1]) != "" {
		table = append(table, "")
	}
	appended := append(table, "[projects."+strconv.Quote(root)+"]", `trust_level = "trusted"`)
	if !exists {
		return [][]string{appended}
	}
	var edits [][]string
	for i, line := range lines {
		if trustLevelLine.MatchString(line) {
			edit := slices.Clone(lines)
			edit[i] = trustLevelLine.ReplaceAllString(line, `${1}"trusted"${3}`)
			edits = append(edits, edit)
		}
	}
	for i, line := range lines {
		if projectsHeader.MatchString(line) {
			edits = append(edits, slices.Insert(slices.Clone(lines), i+1, `trust_level = "trusted"`))
		}
	}
	return append(edits, appended)
}
