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

	toml "github.com/pelletier/go-toml/v2"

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
	return setClaudeTrust(ctx, file, root, true)
}

// UntrustClaudeProject sets projects[root].hasTrustDialogAccepted = false
// in Claude Code's global config file, under the same protocol as
// TrustClaudeProject, keeping every other key (the project's own included)
// and their order. changed is false when the key was not set: a missing
// file, project, or key, or one already false; nothing is written then,
// not even the lock.
func UntrustClaudeProject(ctx context.Context, file, root string) (changed bool, err error) {
	trusted, err := ClaudeTrustedProjects(file)
	if err != nil || !trusted[root] {
		return false, err
	}
	return setClaudeTrust(ctx, file, root, false)
}

func setClaudeTrust(ctx context.Context, file, root string, accepted bool) (changed bool, err error) {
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
	project, err := claudeProject(doc, root, accepted)
	if err != nil {
		return false, fmt.Errorf("%s: %w", file, err)
	}
	if project == nil {
		return false, nil // revoking a project the re-read file no longer holds
	}
	if v, _ := project.get("hasTrustDialogAccepted"); (v == true) == accepted {
		return false, nil
	}
	project.set("hasTrustDialogAccepted", accepted)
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
	if trusted[root] != accepted {
		return true, fmt.Errorf("%s: projects[%q] was written but does not read back as %s", file, root, map[bool]string{true: "trusted", false: "untrusted"}[accepted])
	}
	return true, nil
}

// claudeProject is doc's projects[root]: created along the way when create
// is set, else nil when either is absent.
func claudeProject(doc *object, root string, create bool) (*object, error) {
	if !create {
		projects, ok := doc.get("projects")
		if p, isObj := projects.(*object); ok && isObj {
			if v, ok := p.get(root); ok {
				if project, isObj := v.(*object); isObj {
					return project, nil
				}
				return nil, fmt.Errorf("projects[%q]: %q is not an object", root, root)
			}
		}
		return nil, nil
	}
	projects, err := childObject(doc, "projects")
	if err != nil {
		return nil, err
	}
	project, err := childObject(projects, root)
	if err != nil {
		return nil, fmt.Errorf("projects[%q]: %w", root, err)
	}
	return project, nil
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

// CodexTrustLevels is each project key's trust_level in config, as
// written ("trusted", "untrusted"); a project without one is not listed. A
// missing file lists nothing.
func CodexTrustLevels(config string) (map[string]string, error) {
	c, err := readCodexConfig(config)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for k, v := range codexProjects(c.doc) {
		if p, ok := v.(map[string]any); ok {
			if level, ok := p["trust_level"].(string); ok {
				out[k] = level
			}
		}
	}
	return out, nil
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

// UntrustCodexProject removes projects."<root>".trust_level = "trusted"
// from config by lines, keeping the rest of the file and its comments, and
// the table's header too while it holds anything else; the edit is checked
// with go-toml before it replaces the file. Any other trust_level, such as
// the user's own "untrusted", is left as it is. Callers serialize their
// own writes, as for TrustCodexProject. changed is false when the project
// was not trusted; nothing is written then.
//
// undo puts the removed lines back where they were, after the line that
// preceded them, in whatever the file holds by then: an unrelated edit made
// meanwhile survives, and go-toml checks that only root's trust_level
// comes back. A removal whose undo cannot be proved on its own result is
// refused before anything is written.
func UntrustCodexProject(config, root string) (changed bool, undo func() error, err error) {
	return untrustCodex(config, root, true)
}

// PreviewUntrustCodexProject is UntrustCodexProject's every check, the
// edit and its undo included, with nothing written: changed is whether it
// would write.
func PreviewUntrustCodexProject(config, root string) (changed bool, err error) {
	changed, _, err = untrustCodex(config, root, false)
	return changed, err
}

func untrustCodex(config, root string, write bool) (bool, func() error, error) {
	c, err := readCodexConfig(config)
	if err != nil {
		return false, nil, err
	}
	if codexTrustLevel(c.doc, root) != "trusted" {
		return false, nil, nil
	}
	path := []string{"projects", root, "trust_level"}
	remove := codexKeyRemoveCheck(path, "the edit did not remove the project's trust")
	restore := codexKeyEditCheck(path, "trusted", "the undo did not trust the project again")
	lines, eol := c.lines()
	var chosen codexRestore
	text, err := "", errors.New("no edit to try")
	for _, sp := range codexUntrustSpans(lines, root) {
		edit := slices.Delete(slices.Clone(lines), sp[0], sp[1])
		text = strings.Join(edit, eol) + eol
		if err = remove(c.doc, text); err != nil {
			continue
		}
		chosen = newCodexRestore(lines, sp)
		after := codexConfig{text: text, doc: map[string]any{}}
		_ = toml.Unmarshal([]byte(text), &after.doc) // remove parsed it
		if _, err = planCodexEdit(after, chosen.edits, restore, ""); err == nil {
			break
		}
		err = fmt.Errorf("no undo puts it back: %w", err)
	}
	if err != nil {
		return false, nil, fmt.Errorf("%w (%v): remove trust_level = \"trusted\" from [projects.%s] by hand", errNoSafeEdit, err, strconv.Quote(root))
	}
	if !write {
		return true, nil, nil
	}
	if err := c.write(text); err != nil {
		return false, nil, err
	}
	undo := func() error {
		return writeCodexEdit(config, chosen.edits, restore, fmt.Sprintf("add trust_level = \"trusted\" back to [projects.%s] by hand", strconv.Quote(root)))
	}
	return true, undo, nil
}

// codexRestore is the inverse of one removal by lines: the removed lines,
// and the line before them (anchor) where they go back.
type codexRestore struct {
	removed []string
	anchor  string
	first   bool // the removal began the file: they go back at its top
	at      int  // the anchor's index then, to try the nearest first
}

func newCodexRestore(lines []string, sp [2]int) codexRestore {
	r := codexRestore{removed: slices.Clone(lines[sp[0]:sp[1]]), first: sp[0] == 0, at: sp[0] - 1}
	if !r.first {
		r.anchor = lines[sp[0]-1]
	}
	return r
}

// edits are the ways to put the removed lines back in lines: after each
// line equal to the anchor, the nearest to where it was first. The check
// that follows refuses any that lands them in another table.
func (r codexRestore) edits(lines []string) [][]string {
	if r.first {
		return [][]string{slices.Insert(slices.Clone(lines), 0, r.removed...)}
	}
	var at []int
	for i, l := range lines {
		if l == r.anchor {
			at = append(at, i)
		}
	}
	slices.SortStableFunc(at, func(a, b int) int { return abs(a-r.at) - abs(b-r.at) })
	var out [][]string
	for _, i := range at {
		out = append(out, slices.Insert(slices.Clone(lines), i+1, r.removed...))
	}
	return out
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

var (
	trustLevelLine = regexp.MustCompile(`^(\s*trust_level\s*=\s*)([^#]*?)(\s*(#.*)?)$`)
	projectsHeader = regexp.MustCompile(`^\s*\[\s*projects\s*\.`)
	// anyTrustLevel is a trust_level line, bare or under a dotted key
	// (projects."<root>".trust_level = …).
	anyTrustLevel = regexp.MustCompile(`^\s*([^#=\[]*\.\s*)?trust_level\s*=`)
	tableHeader   = regexp.MustCompile(`^\s*\[`)
)

// codexUntrustSpans are the line ranges [from, to) whose removal could drop
// root's trust_level, cheapest to check first: a table holding nothing
// else leaves with its header (and the blank line TrustCodexProject put
// before it); then the trust_level line under a header naming root; then
// every other one. A range that changes another project fails
// codexKeyRemoveCheck, and the next is tried.
func codexUntrustSpans(lines []string, root string) [][2]int {
	var whole, named, other [][2]int
	header := -1
	for i, line := range lines {
		if tableHeader.MatchString(line) {
			header = i
			continue
		}
		if !anyTrustLevel.MatchString(line) {
			continue
		}
		mine := header >= 0 && strings.Contains(lines[header], root)
		if mine && header == i-1 && tableEndsAt(lines, i+1) {
			from := header
			if from > 0 && strings.TrimSpace(lines[from-1]) == "" {
				from--
			}
			whole = append(whole, [2]int{from, i + 1})
		}
		if mine {
			named = append(named, [2]int{i, i + 1})
		} else {
			other = append(other, [2]int{i, i + 1})
		}
	}
	return slices.Concat(whole, named, other)
}

// tableEndsAt reports whether lines from i on hold no key before the next
// table header or the end: only blank lines.
func tableEndsAt(lines []string, i int) bool {
	for ; i < len(lines); i++ {
		if tableHeader.MatchString(lines[i]) {
			return true
		}
		if strings.TrimSpace(lines[i]) != "" {
			return false
		}
	}
	return true
}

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
