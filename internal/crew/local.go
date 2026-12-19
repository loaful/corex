package crew

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/loaful/corex/internal/fsutil"
)

// MaxPrompt bounds a local prompt file: a larger one is not read.
const MaxPrompt = 64 << 10

// Ignored is a local prompt file corex does not read, and why.
type Ignored struct {
	Path   string `json:"path"`
	Crew   string `json:"crew,omitempty"` // "" for the shared roles
	Role   string `json:"role,omitempty"` // "" for team conventions or a name that is not a role
	Reason string `json:"reason"`
}

// readLocal reads the file name (slash-separated, under layer.Dir) as a
// local prompt. ok is false when there is none, or when it may not be read:
// then reason says why. A file is read only when it resolves, through its
// symbolic links, to a regular file inside the layer's own directory, owned
// by this user and writable by no one else, of at most MaxPrompt bytes.
func (layer Layer) readLocal(name string) (p Prompt, ok bool, reason string, err error) {
	file := filepath.Join(layer.Dir, filepath.FromSlash(name))
	if _, err := os.Lstat(file); errors.Is(err, fs.ErrNotExist) {
		return Prompt{}, false, "", nil
	} else if err != nil {
		return Prompt{}, false, "", err
	}
	root, err := filepath.EvalSymlinks(layer.Dir)
	if err != nil {
		return Prompt{}, false, "", err
	}
	real, err := filepath.EvalSymlinks(file)
	if err != nil {
		return Prompt{}, false, fmt.Sprintf("it does not resolve (%v)", err), nil
	}
	if !fsutil.StrictlyWithin(root, real) {
		return Prompt{}, false, fmt.Sprintf("it resolves to %s, outside %s", real, root), nil
	}
	f, err := os.Open(real)
	if err != nil {
		return Prompt{}, false, fmt.Sprintf("it cannot be opened (%v)", err), nil
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return Prompt{}, false, "", err
	}
	if why := unsafeFile(st); why != "" {
		return Prompt{}, false, why, nil
	}
	b, err := io.ReadAll(io.LimitReader(f, MaxPrompt+1))
	if err != nil {
		return Prompt{}, false, "", err
	}
	if len(b) > MaxPrompt {
		return Prompt{}, false, fmt.Sprintf("it is over %d bytes", MaxPrompt), nil
	}
	return Prompt{Text: strings.TrimSpace(string(b)), Path: file}, true, "", nil
}

// unsafeFile says why the opened file st may not be a prompt: not a regular
// file, owned by another user, writable by group or others, or too large.
func unsafeFile(st fs.FileInfo) string {
	if !st.Mode().IsRegular() {
		return "it is not a regular file"
	}
	if sys, ok := st.Sys().(*syscall.Stat_t); ok && int(sys.Uid) != os.Getuid() {
		return fmt.Sprintf("it is owned by uid %d, not you", sys.Uid)
	}
	if st.Mode().Perm()&0o022 != 0 {
		return fmt.Sprintf("it is writable by others (mode %04o)", st.Mode().Perm())
	}
	if st.Size() > MaxPrompt {
		return fmt.Sprintf("it is over %d bytes", MaxPrompt)
	}
	return ""
}

// Ignored lists the local prompt files corex does not read: a protected
// role's (Protected), a file whose name is not a crew or role name, or one
// readLocal refuses.
func (l Library) Ignored() ([]Ignored, error) {
	var out []Ignored
	for _, layer := range l.local() {
		dirs, err := fs.ReadDir(layer.FS, ".")
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, d := range dirs {
			if !d.IsDir() {
				continue
			}
			crew := d.Name()
			if crew == "roles" {
				crew = ""
			}
			files, err := fs.ReadDir(layer.FS, d.Name())
			if err != nil {
				return nil, err
			}
			for _, f := range files {
				name := f.Name()
				if f.IsDir() || !strings.HasSuffix(name, ".md") {
					continue
				}
				file := filepath.Join(layer.Dir, d.Name(), name)
				role := strings.TrimSuffix(name, ".md")
				conv := name == Conventions
				if conv || crew != "" && notRoles[strings.ToLower(name)] {
					role = ""
				}
				ig := Ignored{Path: file, Crew: crew, Role: role}
				switch {
				case Name(d.Name()) != d.Name() || role != "" && Name(role) != role:
					ig.Reason = "its name is not a crew or role name (lowercase letters, digits, and dashes)"
				case role != "" && Protected(role):
					ig.Reason = fmt.Sprintf("role %s is protected: its prompt is built in only", role)
				case role == "" && !conv:
					continue // goal.md, readme.md: not prompts
				default:
					_, ok, reason, err := layer.readLocal(path.Join(d.Name(), name))
					if err != nil {
						return nil, err
					}
					if ok {
						continue
					}
					ig.Reason = reason
				}
				out = append(out, ig)
			}
		}
	}
	return out, nil
}

// IgnoredFor is Ignored narrowed to what a briefing as role in crew would
// read: the role's files, and the crew's conventions.
func (l Library) IgnoredFor(crew, role string) ([]Ignored, error) {
	all, err := l.Ignored()
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(all, func(ig Ignored) bool {
		if ig.Role != "" {
			return ig.Role != role || ig.Crew != "" && ig.Crew != crew
		}
		return ig.Crew == "" || ig.Crew != crew
	}), nil
}
