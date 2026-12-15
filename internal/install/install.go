// Package install puts the adapter's skill stub and hooks into Claude Code
// and Codex, reports their state, and removes them. It follows `rex skill`:
// idempotent setup, entries identified by their own content, foreign items
// left alone, and other settings preserved in place.
package install

import (
	_ "embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fsutil"
	"github.com/loaful/corex/internal/guide"
)

// Agent is one harness and where its skill and hooks live.
type Agent struct {
	Kind     core.Kind
	Name     string
	SkillDir string // directory holding SKILL.md
	HookFile string
	// TitleFile, when set, is the settings file where the harness takes a
	// command for its window title (Antigravity's "title" block).
	TitleFile string
	// SupervisorFile, when set, is the settings file where the harness's
	// shared supervisor is turned off (supervisor.go).
	SupervisorFile string
	// TasksFile, when set, is the settings file where the harness's native
	// task-list tools are enabled (tasks.go).
	TasksFile string
	// HookKey is the path Codex keys its /hooks approvals of HookFile by
	// (CodexHooksKey); "" for the other harnesses.
	HookKey string
	Found   bool
}

// CodexHookReview lists the hooks in a Codex agent's hooks.json that the
// user has not approved in /hooks (or changed since), read from its
// config.toml beside it; nil for another harness.
func (a Agent) CodexHookReview() ([]CodexHookReview, error) {
	if a.Kind != core.Codex || a.HookKey == "" {
		return nil, nil
	}
	return CodexHooksNeedingReview(a.HookFile, a.HookKey, filepath.Join(filepath.Dir(a.HookFile), "config.toml"))
}

const (
	skillName       = "corex"
	legacySkillName = "rex-amq-adapter"
)

// Agents resolves each harness's paths, honouring CLAUDE_CONFIG_DIR,
// CODEX_HOME and PI_CODING_AGENT_DIR (core.HarnessDirs). only limits the
// result when non-empty.
func Agents(only []core.Kind) ([]Agent, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	dirs := core.HarnessDirs(home, os.Getenv)
	claudeDir, codexDir, piDir := dirs.Claude, dirs.Codex, dirs.Pi
	agyDir := filepath.Join(home, ".gemini", "config") // Antigravity's global configuration
	all := []Agent{
		{Kind: core.Claude, Name: "Claude Code", SkillDir: filepath.Join(claudeDir, "skills", skillName), HookFile: filepath.Join(claudeDir, "settings.json"),
			SupervisorFile: filepath.Join(claudeDir, "settings.json"), TasksFile: filepath.Join(claudeDir, "settings.json"), Found: exists(claudeDir) || onPath("claude")},
		{Kind: core.Codex, Name: "Codex", SkillDir: filepath.Join(home, ".agents", "skills", skillName), HookFile: filepath.Join(codexDir, "hooks.json"),
			SupervisorFile: filepath.Join(codexDir, "config.toml"), TasksFile: filepath.Join(codexDir, "config.toml"),
			HookKey: CodexHooksKey(filepath.Join(codexDir, "hooks.json"), os.Getenv("CODEX_HOME") != ""), Found: exists(codexDir) || onPath("codex")},
		{Kind: core.Agy, Name: "Antigravity", SkillDir: filepath.Join(agyDir, "skills", skillName), HookFile: filepath.Join(agyDir, "hooks.json"),
			TitleFile: filepath.Join(dirs.AgyCLI, "settings.json"), Found: exists(agyDir) || onPath("agy")},
		// Pi reads the Agent Skills directory it shares with Codex; its "hook"
		// is an extension file.
		{Kind: core.Pi, Name: "Pi", SkillDir: filepath.Join(home, ".agents", "skills", skillName), HookFile: filepath.Join(piDir, "extensions", skillName+".js"), Found: exists(piDir) || onPath("pi")},
	}
	if len(only) == 0 {
		return all, nil
	}
	var out []Agent
	for _, a := range all {
		for _, k := range only {
			if a.Kind == k {
				out = append(out, a)
			}
		}
	}
	return out, nil
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

func onPath(bin string) bool { _, err := exec.LookPath(bin); return err == nil }

// Item is one installed thing and what happened to it.
type Item struct {
	Agent  string `json:"agent"`
	Kind   string `json:"kind"` // skill | hook | title | supervisor | tasks
	Path   string `json:"path"`
	State  string `json:"state"`            // current | outdated | missing | foreign | legacy
	Change string `json:"change,omitempty"` // created | updated | unchanged | removed | kept | conflict
	Note   string `json:"note,omitempty"`   // why a conflict was left alone, when setup knows
}

// Options control setup and removal.
type Options struct {
	SelfBin string // absolute path the hooks and skill run
	DryRun  bool
	Force   bool // replace a foreign skill of the same name
}

// hookTimeouts is each hook's installed timeout in seconds, the one source
// for both what the harness enforces and the adapter's own budget (Budget).
// SessionStart adopts, so it gets the most; Codex clamps SessionEnd to 3 s.
// mail and settle come from Pi's extension, which allows 5 s per call.
var hookTimeouts = map[string]int{
	"session-start":      5,
	"user-prompt-submit": 3,
	"post-tool-use":      3,
	"pre-invocation":     3,
	"stop":               3,
	"stop-failure":       3,
	"session-end":        3,
	"mail":               3,
	"settle":             3,
}

// Budget is how long the adapter may spend in a hook: its installed timeout
// less a margin for process start and output.
func Budget(event string) (time.Duration, bool) {
	t, ok := hookTimeouts[event]
	return time.Duration(t)*time.Second - 500*time.Millisecond, ok
}

type hookEvent struct {
	Name, Event string
	Timeout     int
}

func events(pairs ...[2]string) []hookEvent {
	out := make([]hookEvent, len(pairs))
	for i, p := range pairs {
		out[i] = hookEvent{Name: p[0], Event: p[1], Timeout: hookTimeouts[p[1]]}
	}
	return out
}

// hookEvents are the base events installed for Codex. Claude Code installs
// these plus StopFailure (claudeHookEvents).
var hookEvents = events(
	[2]string{"SessionStart", "session-start"},
	[2]string{"UserPromptSubmit", "user-prompt-submit"},
	[2]string{"PostToolUse", "post-tool-use"},
	[2]string{"Stop", "stop"},
	[2]string{"SessionEnd", "session-end"},
)

var claudeHookEvents = events(
	[2]string{"SessionStart", "session-start"},
	[2]string{"UserPromptSubmit", "user-prompt-submit"},
	[2]string{"PostToolUse", "post-tool-use"},
	[2]string{"Stop", "stop"},
	[2]string{"StopFailure", "stop-failure"},
	[2]string{"SessionEnd", "session-end"},
)

func hookEventsFor(kind core.Kind) []hookEvent {
	if kind == core.Claude {
		return claudeHookEvents
	}
	return hookEvents
}

func hookCommand(self string, event string, kind core.Kind) string {
	return "'" + self + "' hook " + event + " --agent " + string(kind) + " 2>/dev/null || true"
}

var (
	ourCommand    = regexp.MustCompile(`^'([^']*/corex)' hook ([a-z-]+) --agent ([a-z]+)\b`)
	legacyCommand = regexp.MustCompile(`^'([^']*/rex-amq-adapter)' hook ([a-z-]+) --agent ([a-z]+)\b`)
)

// isOurs reports whether command is this adapter's hook for event and kind,
// from any install location.
func isOurs(command, event string, kind core.Kind) bool {
	m := ourCommand.FindStringSubmatch(command)
	return m != nil && m[2] == event && m[3] == string(kind)
}

func isLegacyFor(command string, kind core.Kind) bool {
	m := legacyCommand.FindStringSubmatch(command)
	return m != nil && m[3] == string(kind)
}

func isLegacyEvent(command, event string, kind core.Kind) bool {
	m := legacyCommand.FindStringSubmatch(command)
	return m != nil && m[2] == event && m[3] == string(kind)
}

func checkSelf(self string) error {
	if !filepath.IsAbs(self) || strings.ContainsRune(self, '\'') || filepath.Base(self) != skillName {
		return fmt.Errorf("cannot install hooks for binary %q: need an absolute path to a file named %s without single quotes", self, skillName)
	}
	return nil
}

// Status reports each agent's skill and hooks without changing anything.
// It also reports any remaining legacy rex-amq-adapter artifacts.
func Status(agents []Agent, self string) ([]Item, error) {
	var items []Item
	seen := map[string]bool{}
	seenLegacySkill := map[string]bool{}
	for _, a := range agents {
		if !seen[a.SkillDir] {
			seen[a.SkillDir] = true
			st, err := skillState(a, self)
			if err != nil {
				return nil, err
			}
			items = append(items, Item{Agent: a.Name, Kind: "skill", Path: a.SkillDir, State: st})
		}
		if legDir := legacySkillDir(a); !seenLegacySkill[legDir] {
			seenLegacySkill[legDir] = true
			present, err := legacySkillPresent(legDir)
			if err != nil {
				return nil, err
			}
			if present {
				items = append(items, Item{
					Agent: a.Name,
					Kind:  "skill",
					Path:  legDir,
					State: "legacy",
					Note:  "legacy rex-amq-adapter skill stub; run `corex install setup` to remove",
				})
			}
		}
		hs, hnote, err := hookState(a, self)
		if err != nil {
			return nil, err
		}
		items = append(items, Item{Agent: a.Name, Kind: "hook", Path: a.HookFile, State: hs, Note: hnote})
		if a.Kind == core.Pi {
			legExt := legacyPiExtensionPath(a)
			present, err := legacyPiExtensionPresent(legExt)
			if err != nil {
				return nil, err
			}
			if present {
				items = append(items, Item{
					Agent: a.Name,
					Kind:  "hook",
					Path:  legExt,
					State: "legacy",
					Note:  "legacy rex-amq-adapter Pi extension; run `corex install setup` to remove",
				})
			}
		}
		if a.TitleFile != "" {
			ts, tnote, err := titleState(a, self)
			if err != nil {
				return nil, err
			}
			items = append(items, Item{Agent: a.Name, Kind: "title", Path: a.TitleFile, State: ts, Note: tnote})
		}
		if a.SupervisorFile != "" {
			ss, err := supervisorState(a)
			if err != nil {
				return nil, err
			}
			items = append(items, Item{Agent: a.Name, Kind: "supervisor", Path: a.SupervisorFile, State: ss})
		}
		if a.TasksFile != "" {
			ts, err := tasksState(a)
			if err != nil {
				return nil, err
			}
			items = append(items, Item{Agent: a.Name, Kind: "tasks", Path: a.TasksFile, State: ts})
		}
	}
	return items, nil
}

// Setup installs or updates the skill stub and hooks of each agent, and
// removes legacy rex-amq-adapter artifacts so upgrading leaves zero dual hooks.
func Setup(agents []Agent, o Options) ([]Item, error) {
	if err := checkSelf(o.SelfBin); err != nil {
		return nil, err
	}
	var items []Item
	seen := map[string]bool{}            // agents sharing a skill directory get it once
	seenLegacySkill := map[string]bool{} // agents sharing a legacy skill directory clean it once
	for _, a := range agents {
		if !seen[a.SkillDir] {
			seen[a.SkillDir] = true
			it, err := setupSkill(a, o)
			if err != nil {
				return nil, err
			}
			items = append(items, it)
		}
		if legDir := legacySkillDir(a); !seenLegacySkill[legDir] {
			seenLegacySkill[legDir] = true
			if it, ok, err := cleanupLegacySkill(a, legDir, o); err != nil {
				return nil, err
			} else if ok {
				items = append(items, it)
			}
		}
		it, err := setupHooks(a, o)
		if err != nil {
			return nil, err
		}
		items = append(items, it)
		if a.Kind == core.Pi {
			if it, ok, err := cleanupLegacyPiExtension(a, o); err != nil {
				return nil, err
			} else if ok {
				items = append(items, it)
			}
		}
		if a.TitleFile != "" {
			it, err := setupTitle(a, o)
			if err != nil {
				return nil, err
			}
			items = append(items, it)
		}
		if a.SupervisorFile != "" {
			it, err := setupSupervisor(a, o)
			if err != nil {
				return nil, err
			}
			items = append(items, it)
		}
		if a.TasksFile != "" {
			it, err := setupTasks(a, o)
			if err != nil {
				return nil, err
			}
			items = append(items, it)
		}
	}
	return items, nil
}

// Remove deletes only what setup installed.
func Remove(agents []Agent, o Options) ([]Item, error) {
	var items []Item
	seen := map[string]bool{}
	for _, a := range agents {
		if !seen[a.SkillDir] {
			seen[a.SkillDir] = true
			it, err := removeSkill(a, o)
			if err != nil {
				return nil, err
			}
			items = append(items, it)
		}
		it, err := removeHooks(a, o)
		if err != nil {
			return nil, err
		}
		items = append(items, it)
		if a.TitleFile != "" {
			it, err := removeTitle(a, o)
			if err != nil {
				return nil, err
			}
			items = append(items, it)
		}
		if a.SupervisorFile != "" {
			it, err := removeSupervisor(a)
			if err != nil {
				return nil, err
			}
			items = append(items, it)
		}
		if a.TasksFile != "" {
			it, err := removeTasks(a)
			if err != nil {
				return nil, err
			}
			items = append(items, it)
		}
	}
	return items, nil
}

// --- skill stub ---

const (
	stubMarker       = "corex-stub"
	legacyStubMarker = "rex-amq-adapter-stub"
)

// Description stays under 400 characters and keeps the trigger phrases.
const skillDescription = `Talk to other coding agents in Rex terminals over AMQ. Use when an AMQ notice or doorbell arrives ("AMQ: … unread from …", "AMQ: you are <handle>."); when the user asks to send, ask, or reply to another agent in Rex, or to start a peer agent and hand it work ("开个 codex 审一下", "spin up a reviewer"); or for your AMQ identity. Outside Rex it does not apply.`

// stub is the SKILL.md setup installs: frontmatter, the guide's index as
// this binary generates it, and how to read a topic. The topics themselves
// always come from the running binary; Status compares an installed stub
// with this one, so a binary upgraded without a new setup reads outdated.
func stub(self string) string {
	return "---\nname: " + skillName + "\ndescription: " + yamlQuote(skillDescription) + "\nmetadata:\n  " + stubMarker + ": \"1\"\n---\n" +
		"<!-- Installed by \"corex install setup\". Remove it with \"corex install remove\". -->\n\n" +
		"# corex\n\n" +
		"The guide ships inside the installed adapter, so it matches the version that delivers your mail. " +
		guide.Index(self) +
		"\nIf the command fails, the adapter is not installed at that path: tell the user to\n" +
		"run `corex install setup` again, and stop.\n"
}

func yamlQuote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

func skillState(a Agent, self string) (string, error) {
	b, err := os.ReadFile(filepath.Join(a.SkillDir, "SKILL.md"))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "missing", nil
	case err != nil:
		return "", err
	case string(b) == stub(self):
		return "current", nil
	case strings.Contains(string(b), stubMarker):
		return "outdated", nil
	}
	return "foreign", nil
}

func setupSkill(a Agent, o Options) (Item, error) {
	it := Item{Agent: a.Name, Kind: "skill", Path: a.SkillDir}
	st, err := skillState(a, o.SelfBin)
	if err != nil {
		return it, err
	}
	it.State = st
	switch {
	case st == "current":
		it.Change = "unchanged"
		return it, nil
	case st == "foreign" && !o.Force:
		it.Change = "conflict"
		return it, nil
	case st == "missing":
		it.Change = "created"
	default:
		it.Change = "updated"
	}
	if o.DryRun {
		return it, nil
	}
	return it, fsutil.WriteAtomic(filepath.Join(a.SkillDir, "SKILL.md"), []byte(stub(o.SelfBin)))
}

func removeSkill(a Agent, o Options) (Item, error) {
	it := Item{Agent: a.Name, Kind: "skill", Path: a.SkillDir}
	st, err := skillState(a, o.SelfBin)
	if err != nil {
		return it, err
	}
	it.State = st
	switch st {
	case "missing":
		it.Change = "unchanged"
		return it, nil
	case "foreign":
		it.Change = "kept"
		return it, nil
	}
	it.Change = "removed"
	if o.DryRun {
		return it, nil
	}
	if err := os.Remove(filepath.Join(a.SkillDir, "SKILL.md")); err != nil {
		return it, err
	}
	// Remove the directory only if setup's file was all it held.
	if err := os.Remove(a.SkillDir); err != nil && !errors.Is(err, fs.ErrNotExist) && !isNotEmpty(err) {
		return it, err
	}
	return it, nil
}

func isNotEmpty(err error) bool {
	if errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EEXIST) {
		return true
	}
	pe, ok := errors.AsType[*fs.PathError](err)
	return ok && strings.Contains(pe.Err.Error(), "not empty")
}

func legacySkillDir(a Agent) string {
	return filepath.Join(filepath.Dir(a.SkillDir), legacySkillName)
}

// legacySkillPresent reports whether dir is a real directory holding a regular
// SKILL.md written by legacy rex-amq-adapter install setup (marked with
// rex-amq-adapter-stub). Foreign user files and symlinks return false.
func legacySkillPresent(dir string) (bool, error) {
	di, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if di.Mode()&os.ModeSymlink != 0 || !di.IsDir() {
		return false, nil
	}
	path := filepath.Join(dir, "SKILL.md")
	fi, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return false, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	return hasLegacyStubFrontmatter(string(b)), nil
}

// hasLegacyStubFrontmatter reports whether content begins with YAML
// frontmatter declaring the legacy rex-amq-adapter-stub metadata key. A user
// file that merely mentions the marker in prose returns false.
func hasLegacyStubFrontmatter(content string) bool {
	s := strings.ReplaceAll(content, "\r\n", "\n")
	rest, ok := strings.CutPrefix(s, "---\n")
	if !ok {
		return false
	}
	head, _, ok := strings.Cut(rest, "\n---")
	if !ok {
		return false
	}
	for line := range strings.SplitSeq(head, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), legacyStubMarker+":") {
			return true
		}
	}
	return false
}

func cleanupLegacySkill(a Agent, dir string, o Options) (Item, bool, error) {
	present, err := legacySkillPresent(dir)
	if err != nil || !present {
		return Item{}, false, err
	}
	it := Item{
		Agent:  a.Name,
		Kind:   "skill",
		Path:   dir,
		State:  "legacy",
		Change: "removed",
		Note:   "removed legacy rex-amq-adapter skill stub",
	}
	if o.DryRun {
		return it, true, nil
	}
	if err := os.Remove(filepath.Join(dir, "SKILL.md")); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return it, true, err
	}
	if err := os.Remove(dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
		if isNotEmpty(err) {
			it.Note = "removed legacy rex-amq-adapter SKILL.md; kept non-empty directory"
			return it, true, nil
		}
		return it, true, err
	}
	return it, true, nil
}

// --- hooks ---

// hookFile is a parsed hook settings file and where to write it back.
type hookFile struct {
	path string // symlinks resolved, so a linked dotfile stays linked
	root *object
	mode fs.FileMode
}

func loadHooks(path string) (hookFile, error) {
	real := path
	if r, err := filepath.EvalSymlinks(path); err == nil {
		real = r
	}
	mode := fs.FileMode(0o600)
	b, err := os.ReadFile(real)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return hookFile{}, err
	default:
		if st, err := os.Stat(real); err == nil {
			mode = st.Mode().Perm()
		}
	}
	root, err := parseObject(b)
	if err != nil {
		return hookFile{}, fmt.Errorf("%s: %w", path, err)
	}
	return hookFile{path: real, root: root, mode: mode}, nil
}

func (h hookFile) save() error {
	b, err := marshal(h.root)
	if err != nil {
		return err
	}
	if err := fsutil.WriteAtomic(h.path, b); err != nil {
		return err
	}
	return os.Chmod(h.path, h.mode)
}

// events returns the "hooks" object, or nil when absent or not an object.
func (h hookFile) events() *object {
	v, _ := h.root.get("hooks")
	o, _ := v.(*object)
	return o
}

// ourHook is one of the adapter's entries inside an event's array.
type ourHook struct {
	group, hook int
	entry       *object
}

func findMatching(groups []any, match func(string) bool) []ourHook {
	var out []ourHook
	for gi, g := range groups {
		gobj, ok := g.(*object)
		if !ok {
			continue
		}
		hv, _ := gobj.get("hooks")
		hooks, _ := hv.([]any)
		for hi, hk := range hooks {
			hobj, ok := hk.(*object)
			if !ok {
				continue
			}
			cmd, _ := hobj.get("command")
			if s, ok := cmd.(string); ok && match(s) {
				out = append(out, ourHook{group: gi, hook: hi, entry: hobj})
			}
		}
	}
	return out
}

func findOurs(groups []any, event string, kind core.Kind) []ourHook {
	return findMatching(groups, func(s string) bool { return isOurs(s, event, kind) })
}

func findLegacyEvent(groups []any, event string, kind core.Kind) []ourHook {
	return findMatching(groups, func(s string) bool { return isLegacyEvent(s, event, kind) })
}

func findAnyLegacy(groups []any, kind core.Kind) []ourHook {
	return findMatching(groups, func(s string) bool { return isLegacyFor(s, kind) })
}

func hasLegacyHooks(events *object, kind core.Kind) bool {
	if events == nil {
		return false
	}
	for _, evName := range events.keys {
		v, _ := events.get(evName)
		groups, _ := v.([]any)
		if len(findAnyLegacy(groups, kind)) > 0 {
			return true
		}
	}
	return false
}

func hookState(a Agent, self string) (string, string, error) {
	switch a.Kind {
	case core.Agy:
		return agyHookState(a, self)
	case core.Pi:
		st, err := piExtensionState(a, self)
		return st, "", err
	}
	hf, err := loadHooks(a.HookFile)
	if err != nil {
		return "", "", err
	}
	events := hf.events()
	wantEvents := hookEventsFor(a.Kind)
	present, exact := 0, 0
	for _, ev := range wantEvents {
		var groups []any
		if events != nil {
			v, _ := events.get(ev.Name)
			groups, _ = v.([]any)
		}
		ours := findOurs(groups, ev.Event, a.Kind)
		if len(ours) == 0 {
			continue
		}
		present++
		if len(ours) == 1 && entryMatches(ours[0].entry, self, ev.Event, a.Kind, ev.Timeout) {
			exact++
		}
	}
	legacy := hasLegacyHooks(events, a.Kind)
	switch {
	case present == 0 && !legacy:
		return "missing", "", nil
	case present == 0 && legacy:
		return "legacy", "legacy rex-amq-adapter hook(s); run `corex install setup` to upgrade", nil
	case legacy:
		return "outdated", "legacy rex-amq-adapter hook(s) still present alongside corex; run `corex install setup` to remove", nil
	case exact == len(wantEvents):
		return "current", "", nil
	}
	return "outdated", "", nil
}

func entryMatches(e *object, self, event string, kind core.Kind, timeout int) bool {
	cmd, _ := e.get("command")
	t, _ := e.get("timeout")
	typ, _ := e.get("type")
	return cmd == hookCommand(self, event, kind) && fmt.Sprint(t) == fmt.Sprint(timeout) && typ == "command"
}

func newEntry(self, event string, kind core.Kind, timeout int) *object {
	e := newObject()
	e.set("type", "command")
	e.set("command", hookCommand(self, event, kind))
	e.set("timeout", timeout)
	return e
}

// setupHooks updates the adapter's entries where they are and appends missing
// ones at the end of each event's array. Codex trusts hooks by their position
// in that array plus a content hash, so inserting before existing entries
// would invalidate the trust of every hook after the insertion point.
func setupHooks(a Agent, o Options) (Item, error) {
	it := Item{Agent: a.Name, Kind: "hook", Path: a.HookFile}
	st, _, err := hookState(a, o.SelfBin)
	if err != nil {
		return it, err
	}
	it.State = st
	if st == "current" {
		it.Change = "unchanged"
		return it, nil
	}
	switch a.Kind {
	case core.Agy:
		return setupAgyHooks(a, o, it)
	case core.Pi:
		return setupPiExtension(a, o, it)
	}
	hf, err := loadHooks(a.HookFile)
	if err != nil {
		return it, err
	}
	events := hf.events()
	if events == nil {
		if v, ok := hf.root.get("hooks"); ok && v != nil {
			return it, fmt.Errorf("%s: \"hooks\" is not an object", a.HookFile)
		}
		events = newObject()
		hf.root.set("hooks", events)
	}
	removedLegacy := false
	for _, ev := range hookEventsFor(a.Kind) {
		v, _ := events.get(ev.Name)
		groups, ok := v.([]any)
		if v != nil && !ok {
			return it, fmt.Errorf("%s: hooks.%s is not an array", a.HookFile, ev.Name)
		}
		ours := findOurs(groups, ev.Event, a.Kind)
		legacy := findLegacyEvent(groups, ev.Event, a.Kind)
		switch {
		case len(ours) > 0:
			first := ours[0].entry
			first.set("type", "command")
			first.set("command", hookCommand(o.SelfBin, ev.Event, a.Kind))
			first.set("timeout", ev.Timeout)
			drop := append(append([]ourHook{}, ours[1:]...), legacy...)
			if len(legacy) > 0 {
				removedLegacy = true
			}
			events.set(ev.Name, dropHooks(groups, drop))
		case len(legacy) > 0:
			// Upgrade the first legacy entry in place so surrounding Codex
			// hooks keep their array positions.
			removedLegacy = true
			first := legacy[0].entry
			first.set("type", "command")
			first.set("command", hookCommand(o.SelfBin, ev.Event, a.Kind))
			first.set("timeout", ev.Timeout)
			events.set(ev.Name, dropHooks(groups, legacy[1:]))
		default:
			group := newObject()
			group.set("hooks", []any{newEntry(o.SelfBin, ev.Event, a.Kind, ev.Timeout)})
			events.set(ev.Name, append(groups, group))
		}
	}
	// Sweep every event key so legacy hooks on retired or extra events (such
	// as a legacy StopFailure in Codex's hooks.json) never survive setup.
	for _, evName := range slices.Clone(events.keys) {
		v, _ := events.get(evName)
		groups, ok := v.([]any)
		if !ok {
			continue
		}
		rem := findAnyLegacy(groups, a.Kind)
		if len(rem) == 0 {
			continue
		}
		removedLegacy = true
		left := dropHooks(groups, rem)
		if len(left) == 0 {
			events.del(evName)
		} else {
			events.set(evName, left)
		}
	}
	it.Change = "created"
	if st == "outdated" || st == "legacy" {
		it.Change = "updated"
	}
	if removedLegacy {
		it.Note = "removed legacy rex-amq-adapter hook(s)"
	}
	if o.DryRun {
		return it, nil
	}
	return it, hf.save()
}

func removeHooks(a Agent, o Options) (Item, error) {
	it := Item{Agent: a.Name, Kind: "hook", Path: a.HookFile}
	st, _, err := hookState(a, o.SelfBin)
	if err != nil {
		return it, err
	}
	it.State = st
	if st == "missing" {
		it.Change = "unchanged"
		return it, nil
	}
	if st == "legacy" {
		it.Change = "kept"
		return it, nil
	}
	switch a.Kind {
	case core.Agy:
		return removeAgyHooks(a, o, it)
	case core.Pi:
		return removePiExtension(a, o, it)
	}
	hf, err := loadHooks(a.HookFile)
	if err != nil {
		return it, err
	}
	events := hf.events()
	// Every event any harness gets, so an entry left by another version goes too.
	for _, ev := range claudeHookEvents {
		v, _ := events.get(ev.Name)
		groups, _ := v.([]any)
		left := dropHooks(groups, findOurs(groups, ev.Event, a.Kind))
		if len(left) == 0 {
			events.del(ev.Name)
		} else {
			events.set(ev.Name, left)
		}
	}
	it.Change = "removed"
	if o.DryRun {
		return it, nil
	}
	return it, hf.save()
}

// dropHooks removes the given entries, and any group they leave empty.
func dropHooks(groups []any, drop []ourHook) []any {
	if len(drop) == 0 {
		return groups
	}
	gone := map[[2]int]bool{}
	for _, d := range drop {
		gone[[2]int{d.group, d.hook}] = true
	}
	var out []any
	for gi, g := range groups {
		gobj, ok := g.(*object)
		if !ok {
			out = append(out, g)
			continue
		}
		hv, _ := gobj.get("hooks")
		hooks, _ := hv.([]any)
		var kept []any
		for hi, hk := range hooks {
			if !gone[[2]int{gi, hi}] {
				kept = append(kept, hk)
			}
		}
		if len(kept) == 0 && len(hooks) > 0 {
			continue
		}
		if len(kept) != len(hooks) {
			gobj.set("hooks", kept)
		}
		out = append(out, gobj)
	}
	return out
}

// --- Antigravity hooks ---
//
// Antigravity's hooks.json maps a hook name to its event handlers; event
// lists are flat handler arrays for these events. The adapter owns exactly
// the group named after it, so setup and removal never touch another group.

var agyHookEvents = events(
	[2]string{"SessionStart", "session-start"},
	[2]string{"PreInvocation", "pre-invocation"},
	[2]string{"Stop", "stop"},
)

func agyGroup(self string) *object {
	g := newObject()
	for _, ev := range agyHookEvents {
		g.set(ev.Name, []any{newEntry(self, ev.Event, core.Agy, ev.Timeout)})
	}
	return g
}

func agyGroupHasLegacy(v any) bool {
	gobj, ok := v.(*object)
	if !ok {
		return false
	}
	for _, evName := range gobj.keys {
		raw, _ := gobj.get(evName)
		handlers, _ := raw.([]any)
		for _, hk := range handlers {
			hobj, ok := hk.(*object)
			if !ok {
				continue
			}
			cmd, _ := hobj.get("command")
			if s, ok := cmd.(string); ok && isLegacyFor(s, core.Agy) {
				return true
			}
		}
	}
	return false
}

func agyHookState(a Agent, self string) (string, string, error) {
	hf, err := loadHooks(a.HookFile)
	if err != nil {
		return "", "", err
	}
	v, hasCorex := hf.root.get(skillName)
	legVal, hasLegacyKey := hf.root.get(legacySkillName)
	hasLegacy := hasLegacyKey && agyGroupHasLegacy(legVal)
	switch {
	case !hasCorex && !hasLegacy:
		return "missing", "", nil
	case !hasCorex && hasLegacy:
		return "legacy", "legacy rex-amq-adapter hook group; run `corex install setup` to upgrade", nil
	case hasCorex && hasLegacy:
		return "outdated", "legacy rex-amq-adapter hook group still present alongside corex; run `corex install setup` to remove", nil
	}
	got, err := marshal(v)
	if err != nil {
		return "", "", err
	}
	want, err := marshal(agyGroup(self))
	if err != nil {
		return "", "", err
	}
	if string(got) == string(want) {
		return "current", "", nil
	}
	return "outdated", "", nil
}

func setupAgyHooks(a Agent, o Options, it Item) (Item, error) {
	hf, err := loadHooks(a.HookFile)
	if err != nil {
		return it, err
	}
	if legVal, ok := hf.root.get(legacySkillName); ok && agyGroupHasLegacy(legVal) {
		hf.root.del(legacySkillName)
		it.Note = "removed legacy rex-amq-adapter hook group"
	}
	hf.root.set(skillName, agyGroup(o.SelfBin)) // in place when present, else appended
	it.Change = "created"
	if it.State == "outdated" || it.State == "legacy" {
		it.Change = "updated"
	}
	if o.DryRun {
		return it, nil
	}
	return it, hf.save()
}

func removeAgyHooks(a Agent, o Options, it Item) (Item, error) {
	hf, err := loadHooks(a.HookFile)
	if err != nil {
		return it, err
	}
	hf.root.del(skillName)
	it.Change = "removed"
	if o.DryRun {
		return it, nil
	}
	return it, hf.save()
}

// --- Antigravity window title ---
//
// agy runs the "title" block's command in its settings.json on every change
// of its agent's state and shows the output as the terminal window title.
// Ours prints the agent's pane label. The block is ours when its command is;
// agy itself writes "enabled" into it (/title on|off), and setup keeps that.
// Someone else's title command is foreign and kept.

func titleCommand(self string) string {
	return "'" + self + "' __internal pane-title --agent agy"
}

var (
	ourTitle    = regexp.MustCompile(`^'[^']*/corex' __internal pane-title --agent agy$`)
	legacyTitle = regexp.MustCompile(`^'[^']*/rex-amq-adapter' __internal pane-title --agent agy$`)
)

// titleBlock is the settings file's "title" object and its command; ok is
// false when there is no "title" key.
func titleBlock(hf hookFile) (block *object, command string, ok bool) {
	v, ok := hf.root.get("title")
	if !ok {
		return nil, "", false
	}
	block, _ = v.(*object)
	if block != nil {
		c, _ := block.get("command")
		command, _ = c.(string)
	}
	return block, command, true
}

func titleState(a Agent, self string) (string, string, error) {
	hf, err := loadHooks(a.TitleFile)
	if err != nil {
		return "", "", err
	}
	block, command, ok := titleBlock(hf)
	switch {
	case !ok:
		return "missing", "", nil
	case block != nil && legacyTitle.MatchString(command):
		return "legacy", "legacy rex-amq-adapter pane-title command; run `corex install setup` to upgrade", nil
	case block == nil || !ourTitle.MatchString(command):
		return "foreign", "", nil
	case command == titleCommand(self):
		return "current", "", nil
	}
	return "outdated", "", nil
}

func setupTitle(a Agent, o Options) (Item, error) {
	it := Item{Agent: a.Name, Kind: "title", Path: a.TitleFile}
	st, _, err := titleState(a, o.SelfBin)
	if err != nil {
		return it, err
	}
	it.State = st
	switch st {
	case "current":
		it.Change = "unchanged"
		return it, nil
	case "foreign":
		if !o.Force {
			it.Change = "conflict"
			return it, nil
		}
		it.Change = "updated"
	case "missing":
		it.Change = "created"
	case "legacy":
		it.Change = "updated"
		it.Note = "replaced legacy rex-amq-adapter pane-title command"
	default:
		it.Change = "updated"
	}
	hf, err := loadHooks(a.TitleFile)
	if err != nil {
		return it, err
	}
	block, _, _ := titleBlock(hf)
	if block == nil || st == "foreign" {
		block = newObject()
	}
	block.set("type", "command")
	block.set("command", titleCommand(o.SelfBin))
	hf.root.set("title", block)
	if o.DryRun {
		return it, nil
	}
	if err := os.MkdirAll(filepath.Dir(hf.path), 0o700); err != nil {
		return it, err
	}
	return it, hf.save()
}

func removeTitle(a Agent, o Options) (Item, error) {
	it := Item{Agent: a.Name, Kind: "title", Path: a.TitleFile}
	st, _, err := titleState(a, o.SelfBin)
	if err != nil {
		return it, err
	}
	it.State = st
	switch st {
	case "missing":
		it.Change = "unchanged"
		return it, nil
	case "foreign", "legacy":
		it.Change = "kept"
		return it, nil
	}
	hf, err := loadHooks(a.TitleFile)
	if err != nil {
		return it, err
	}
	hf.root.del("title")
	it.Change = "removed"
	if o.DryRun {
		return it, nil
	}
	return it, hf.save()
}

// --- Pi extension ---
//
// Pi has no command hooks; the adapter installs a small JavaScript extension
// that runs this binary and delivers through Pi's own API. The file carries a
// marker like the skill stub, so a same-named extension the user wrote is
// reported as foreign and never overwritten or removed.

//go:embed pi_extension.js
var piExtensionTemplate string

const (
	extensionMarker       = "corex-extension"
	legacyExtensionMarker = "rex-amq-adapter-extension"
)

func piExtension(self string) string {
	return strings.Replace(piExtensionTemplate, "__COREX__", strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(self), 1)
}

func legacyPiExtensionPath(a Agent) string {
	return filepath.Join(filepath.Dir(a.HookFile), legacySkillName+".js")
}

// legacyPiExtensionPresent reports whether path is a regular file written by
// legacy rex-amq-adapter install setup (marked with rex-amq-adapter-extension).
// Foreign user files and symlinks return false.
func legacyPiExtensionPresent(path string) (bool, error) {
	fi, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return false, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	firstLine, _, _ := strings.Cut(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n")
	return strings.HasPrefix(strings.TrimSpace(firstLine), "// "+legacyExtensionMarker+":"), nil
}

func cleanupLegacyPiExtension(a Agent, o Options) (Item, bool, error) {
	path := legacyPiExtensionPath(a)
	present, err := legacyPiExtensionPresent(path)
	if err != nil || !present {
		return Item{}, false, err
	}
	it := Item{
		Agent:  a.Name,
		Kind:   "hook",
		Path:   path,
		State:  "legacy",
		Change: "removed",
		Note:   "removed legacy rex-amq-adapter Pi extension",
	}
	if o.DryRun {
		return it, true, nil
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return it, true, err
	}
	return it, true, nil
}

func piExtensionState(a Agent, self string) (string, error) {
	b, err := os.ReadFile(a.HookFile)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "missing", nil
	case err != nil:
		return "", err
	case string(b) == piExtension(self):
		return "current", nil
	case strings.Contains(string(b), extensionMarker):
		return "outdated", nil
	}
	return "foreign", nil
}

func setupPiExtension(a Agent, o Options, it Item) (Item, error) {
	switch it.State {
	case "foreign":
		if !o.Force {
			it.Change = "conflict"
			return it, nil
		}
		it.Change = "updated"
	case "missing":
		it.Change = "created"
	default:
		it.Change = "updated"
	}
	if o.DryRun {
		return it, nil
	}
	return it, fsutil.WriteAtomic(a.HookFile, []byte(piExtension(o.SelfBin)))
}

func removePiExtension(a Agent, o Options, it Item) (Item, error) {
	if it.State == "foreign" {
		it.Change = "kept"
		return it, nil
	}
	it.Change = "removed"
	if o.DryRun {
		return it, nil
	}
	return it, os.Remove(a.HookFile)
}
