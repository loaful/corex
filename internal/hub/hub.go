// Package hub resolves the user's Hub directories, the places a personal
// agent works from, and keeps the configured list. Resolution takes the
// first source that names any: ME_HUB (as me-cli reads it), the hub_dirs of
// $XDG_CONFIG_HOME/corex/config.toml (which Add and Remove keep),
// then $HOME/me when that directory exists. Every path is made absolute and
// has its symlinks resolved, so a repository linked under the hub is not in
// it. config.toml is read strictly (ReadConfig): an unknown key or a value
// of the wrong type fails every command that reads it, and Check names the
// listed directories that resolve to nothing.
package hub

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/fsutil"
)

// Sources of a Hub directory.
const (
	SourceEnv    = "ME_HUB"
	SourceConfig = "config"
	SourceHome   = "home"
)

// Dir is one resolved Hub directory.
type Dir struct {
	Path   string `json:"path"`
	Source string `json:"source"`
}

// ConfigPath is the adapter's config file.
func ConfigPath(getenv func(string) string) (string, error) {
	dir, err := core.ConfigDir(getenv)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "config.toml"), nil
}

// Canonical is dir made absolute with its symlinks resolved.
func Canonical(dir string) (string, error) {
	return fsutil.ResolvePath(dir)
}

// Dirs resolves the Hub directories: ME_HUB when set, else ConfiguredDirs.
func Dirs(getenv func(string) string) ([]Dir, error) {
	if v := getenv("ME_HUB"); v != "" {
		p, err := Canonical(v)
		if err != nil {
			return nil, fmt.Errorf("ME_HUB=%q: %w", v, err)
		}
		return []Dir{{Path: p, Source: SourceEnv}}, nil
	}
	return ConfiguredDirs(getenv)
}

// ConfiguredDirs resolves the user's configured Hub directories without
// consulting the caller-controlled ME_HUB environment variable: the hub_dirs
// of config.toml, else $HOME/me when that directory exists.
func ConfiguredDirs(getenv func(string) string) ([]Dir, error) {
	path, err := ConfigPath(getenv)
	if err != nil {
		return nil, err
	}
	return ConfiguredDirsFrom(path, getenv("HOME"))
}

// ConfiguredDirsFrom resolves configured Hub directories from explicit paths
// without reading any environment variable: hub_dirs in configPath (when
// present and non-empty), else defaultHome/me when that directory exists.
func ConfiguredDirsFrom(configPath, defaultHome string) ([]Dir, error) {
	if configPath != "" {
		c, err := ReadConfig(configPath)
		if err != nil {
			return nil, err
		}
		configured := c.HubDirs
		if len(configured) > 0 {
			out := make([]Dir, 0, len(configured))
			for _, dir := range configured {
				p, err := Canonical(dir)
				if err != nil {
					continue // a configured hub that is gone resolves to nothing
				}
				out = append(out, Dir{Path: p, Source: SourceConfig})
			}
			return out, nil
		}
	}
	if defaultHome != "" {
		if p, err := Canonical(filepath.Join(defaultHome, "me")); err == nil {
			if st, err := os.Stat(p); err == nil && st.IsDir() {
				return []Dir{{Path: p, Source: SourceHome}}, nil
			}
		}
	}
	return []Dir{}, nil
}

// Config is config.toml as corex reads it: hub_dirs, the Hub directories
// (`hub add`, `hub remove`), and no other key.
type Config struct {
	HubDirs []string `toml:"hub_dirs"`
}

// ReadConfig reads the config file strictly: a key corex does not know, a
// value of the wrong type, or an empty hub_dirs entry is an error naming the
// file, so a typo fails loudly instead of being dropped. A missing file is
// an empty config.
func ReadConfig(path string) (Config, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Config{}, nil
	}
	if err != nil {
		return Config{}, invalidConfig(path, "%s: %v", path, err)
	}
	return decodeConfig(path, b)
}

func decodeConfig(path string, b []byte) (Config, error) {
	var c Config
	// go-toml matches a struct field's key case-insensitively, so the
	// exact spelling is checked first: HUB_DIRS is an unknown key, not a
	// second hub_dirs.
	var raw map[string]any
	if err := toml.Unmarshal(b, &raw); err == nil {
		var unknown []string
		for k := range raw {
			if k != "hub_dirs" {
				unknown = append(unknown, k)
			}
		}
		if len(unknown) > 0 {
			slices.Sort(unknown)
			return Config{}, invalidConfig(path, "%s: unknown key %s (config.toml holds only hub_dirs)", path, strings.Join(unknown, ", "))
		}
	}
	dec := toml.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		var missing *toml.StrictMissingError
		if errors.As(err, &missing) {
			var keys []string
			for _, e := range missing.Errors {
				keys = append(keys, strings.Join(e.Key(), "."))
			}
			return Config{}, invalidConfig(path, "%s: unknown key %s (config.toml holds only hub_dirs)", path, strings.Join(keys, ", "))
		}
		var de *toml.DecodeError
		if errors.As(err, &de) {
			row, col := de.Position()
			if strings.Contains(de.Error(), "cannot decode") {
				return Config{}, invalidConfig(path, "%s:%d:%d: hub_dirs must be a list of directory paths (%s)", path, row, col, de.Error())
			}
			return Config{}, invalidConfig(path, "%s:%d:%d: %s", path, row, col, de.Error())
		}
		return Config{}, invalidConfig(path, "%s: %v", path, err)
	}
	for i, d := range c.HubDirs {
		if d == "" {
			return Config{}, invalidConfig(path, "%s: hub_dirs[%d] is empty", path, i)
		}
	}
	return c, nil
}

// ReasonInvalidConfig is the failed_precondition reason of a config file
// that does not read.
const ReasonInvalidConfig = "invalid_config"

func invalidConfig(path, format string, a ...any) error {
	return fault.New(fault.FailedPrecondition, format, a...).With("reason", ReasonInvalidConfig).With("file", path).WithNext("corex config validate")
}

// Problem is one thing Check found in a hub_dirs entry that does not stop
// the file loading. Skipped says the runtime resolves the entry to nothing
// and leaves it out; otherwise it is used, and Message says what to know.
type Problem struct {
	Entry   string `json:"entry"`
	Skipped bool   `json:"skipped"`
	Message string `json:"message"`
}

// Check reads the config file at path as every command does (ReadConfig)
// and judges each hub_dirs entry by the rule the runtime applies to it
// (ConfiguredDirsFrom: Canonical, and the entry is skipped when that
// fails): an entry that resolves to nothing is skipped; a relative one
// resolves against each command's working directory (`~` is not expanded);
// one that resolves to something other than a directory is still used.
func Check(path string) (Config, []Problem, error) {
	c, err := ReadConfig(path)
	if err != nil {
		return c, nil, err
	}
	var out []Problem
	for i, d := range c.HubDirs {
		entry := EntryName(i, d)
		p, err := Canonical(d)
		switch {
		case err != nil:
			msg := fmt.Sprintf("resolves to nothing (%v), so it is skipped; `corex hub remove %s` drops it", err, d)
			if !filepath.IsAbs(d) {
				msg = fmt.Sprintf("is relative and resolves to nothing from %s (%v), so it is skipped (no ~ or $VAR is expanded); `corex hub add <dir>` writes an absolute path", cwdOr(), err)
			}
			out = append(out, Problem{Entry: entry, Skipped: true, Message: msg})
		default:
			var says []string
			if !filepath.IsAbs(d) {
				says = append(says, fmt.Sprintf("is relative: each command resolves it against its own working directory (here %s); `corex hub add <dir>` writes an absolute path", p))
			}
			if st, err := os.Stat(p); err == nil && !st.IsDir() {
				says = append(says, fmt.Sprintf("%s is not a directory, yet it is listed as a Hub", p))
			}
			if len(says) > 0 {
				out = append(out, Problem{Entry: entry, Message: strings.Join(says, "; ")})
			}
		}
	}
	return c, out, nil
}

// EntryName is how Check names hub_dirs entry i.
func EntryName(i int, d string) string { return fmt.Sprintf("hub_dirs[%d] = %q", i, d) }

func cwdOr() string {
	if wd, err := os.Getwd(); err == nil {
		return wd
	}
	return "the working directory"
}

// Configured is the hub_dirs the config file lists, as written there.
func Configured(getenv func(string) string) ([]string, error) {
	path, err := ConfigPath(getenv)
	if err != nil {
		return nil, err
	}
	c, err := ReadConfig(path)
	if err != nil {
		return nil, err
	}
	return c.HubDirs, nil
}

// Change is what Add or Remove did, or would do under dry run.
type Change struct {
	Path    string   `json:"path"`
	Config  string   `json:"config"`
	Changed bool     `json:"changed"`
	HubDirs []string `json:"hub_dirs"`
	DryRun  bool     `json:"dry_run,omitempty"`
}

// Add lists dir (canonical) in hub_dirs; listing it again changes nothing.
// dir must exist.
func Add(getenv func(string) string, dir string, dryRun bool) (Change, error) {
	p, err := Canonical(dir)
	if err != nil {
		return Change{}, err
	}
	return update(getenv, p, dryRun, func(dirs []string) []string {
		if slices.Contains(dirs, p) {
			return dirs
		}
		return append(dirs, p)
	})
}

// Remove drops dir from hub_dirs; dropping one not listed changes nothing.
// A directory deleted since it was added is still removed: it is matched by
// its absolute path as listed, so a configured Hub that is gone can be taken
// out of the list.
func Remove(getenv func(string) string, dir string, dryRun bool) (Change, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return Change{}, err
	}
	p := abs
	if c, err := Canonical(dir); err == nil {
		p = c
	}
	return update(getenv, p, dryRun, func(dirs []string) []string {
		return slices.DeleteFunc(slices.Clone(dirs), func(d string) bool { return d == p || d == abs })
	})
}

func update(getenv func(string) string, p string, dryRun bool, f func([]string) []string) (Change, error) {
	path, err := ConfigPath(getenv)
	if err != nil {
		return Change{}, err
	}
	c, err := ReadConfig(path)
	if err != nil {
		return Change{}, err
	}
	before := c.HubDirs
	after := f(before)
	ch := Change{Path: p, Config: path, Changed: !slices.Equal(before, after), HubDirs: after, DryRun: dryRun}
	if ch.HubDirs == nil {
		ch.HubDirs = []string{}
	}
	if !ch.Changed || dryRun {
		return ch, nil
	}
	c.HubDirs = after
	b, err := toml.Marshal(c)
	if err != nil {
		return ch, err
	}
	return ch, fsutil.WriteAtomic(path, b)
}
