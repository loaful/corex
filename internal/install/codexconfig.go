package install

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	toml "github.com/pelletier/go-toml/v2"

	"github.com/loaful/corex/internal/fsutil"
)

// errNoSafeEdit is a config file setup cannot edit without changing what
// else it says; the user edits it by hand.
var errNoSafeEdit = errors.New("no edit by lines keeps the rest of the file as it is")

// codexConfig is config.toml as read: its path (symlinks resolved), mode,
// text, and parsed document.
type codexConfig struct {
	path string
	mode fs.FileMode
	text string
	doc  map[string]any
}

func readCodexConfig(config string) (codexConfig, error) {
	c := codexConfig{path: config, mode: 0o600, doc: map[string]any{}}
	if r, err := filepath.EvalSymlinks(config); err == nil {
		c.path = r
	}
	b, err := os.ReadFile(c.path)
	if errors.Is(err, fs.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	if st, err := os.Stat(c.path); err == nil {
		c.mode = st.Mode().Perm()
	}
	c.text = string(b)
	if err := toml.Unmarshal(b, &c.doc); err != nil {
		return c, fmt.Errorf("%s: %w", config, err)
	}
	return c, nil
}

func writeCodexEdit(config string, edits func([]string) [][]string, check func(map[string]any, string) error, manual string) error {
	c, err := readCodexConfig(config)
	if err != nil {
		return err
	}
	text, err := planCodexEdit(c, edits, check, manual)
	if err != nil {
		return err
	}
	return c.write(text)
}

// write replaces the file with text, keeping its mode.
func (c codexConfig) write(text string) error {
	if err := os.MkdirAll(filepath.Dir(c.path), 0o700); err != nil {
		return err
	}
	if err := fsutil.WriteAtomic(c.path, []byte(text)); err != nil {
		return err
	}
	return os.Chmod(c.path, c.mode)
}

// lines is the file's text as lines without their endings, and the ending
// it uses.
func (c codexConfig) lines() ([]string, string) {
	eol := "\n"
	if strings.Contains(c.text, "\r\n") {
		eol = "\r\n"
	}
	if c.text == "" {
		return nil, eol
	}
	return strings.Split(strings.TrimSuffix(strings.ReplaceAll(c.text, "\r\n", "\n"), "\n"), "\n"), eol
}

// planCodexEdit is the text writeCodexEdit would write: the first of edits
// that check accepts, in the file's own line endings, or errNoSafeEdit.
func planCodexEdit(c codexConfig, edits func([]string) [][]string, check func(map[string]any, string) error, manual string) (string, error) {
	lines, eol := c.lines()
	text, err := "", errors.New("no edit to try")
	for _, edit := range edits(lines) {
		text = strings.Join(edit, eol) + eol
		if err = check(c.doc, text); err == nil {
			break
		}
	}
	if err != nil {
		return "", fmt.Errorf("%w (%v): %s", errNoSafeEdit, err, manual)
	}
	return text, nil
}

// codexValue looks up path through nested map[string]any tables in doc.
func codexValue(doc map[string]any, path ...string) (any, bool) {
	if len(path) == 0 {
		return nil, false
	}
	cur := doc
	for _, k := range path[:len(path)-1] {
		next, ok := cur[k].(map[string]any)
		if !ok {
			return nil, false
		}
		cur = next
	}
	v, ok := cur[path[len(path)-1]]
	return v, ok
}

// stripCodexPath clones maps along path, removes the leaf key, and prunes
// empty parent maps bottom-up. Missing or non-map intermediate keys leave the
// cloned map unchanged.
func stripCodexPath(doc map[string]any, path ...string) map[string]any {
	out := maps.Clone(doc)
	if len(path) == 0 || out == nil {
		return out
	}
	if len(path) == 1 {
		delete(out, path[0])
		return out
	}
	child, ok := out[path[0]].(map[string]any)
	if !ok {
		return out
	}
	stripped := stripCodexPath(child, path[1:]...)
	if len(stripped) == 0 {
		delete(out, path[0])
	} else {
		out[path[0]] = stripped
	}
	return out
}

// codexKeyEditCheck returns a writeCodexEdit verifier that reports whether
// text parses as before with only path set to want.
func codexKeyEditCheck(path []string, want any, notSetMsg string) func(map[string]any, string) error {
	return func(before map[string]any, text string) error {
		after := map[string]any{}
		if err := toml.Unmarshal([]byte(text), &after); err != nil {
			return fmt.Errorf("the edit would not parse (%v)", err)
		}
		if v, ok := codexValue(after, path...); !ok || !reflect.DeepEqual(v, want) {
			return errors.New(notSetMsg)
		}
		if !reflect.DeepEqual(stripCodexPath(before, path...), stripCodexPath(after, path...)) {
			return errors.New("the edit would change other settings")
		}
		return nil
	}
}

// codexKeyRemoveCheck returns a writeCodexEdit verifier that reports whether
// text parses as before with only path removed (an empty table left behind
// reads as no table).
func codexKeyRemoveCheck(path []string, stillMsg string) func(map[string]any, string) error {
	return func(before map[string]any, text string) error {
		after := map[string]any{}
		if err := toml.Unmarshal([]byte(text), &after); err != nil {
			return fmt.Errorf("the edit would not parse (%v)", err)
		}
		if _, ok := codexValue(after, path...); ok {
			return errors.New(stillMsg)
		}
		if !reflect.DeepEqual(stripCodexPath(before, path...), stripCodexPath(after, path...)) {
			return errors.New("the edit would change other settings")
		}
		return nil
	}
}
