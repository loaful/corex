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
)

// MaxPrompt bounds a local prompt file: a larger one is not read.
const MaxPrompt = 64 << 10

// CustomLead is the role that leads a crew no built-in prompt defines: corex
// opens every crew but design with an implementer as its lead, so a custom
// crew's header may name no other.
const CustomLead = "implementer"

// Ignored is a local prompt file corex does not read, and why.
type Ignored struct {
	Path   string `json:"path"`
	Crew   string `json:"crew,omitempty"` // "" for the shared roles
	Role   string `json:"role,omitempty"` // "" for team conventions or a name that is not a role
	Reason string `json:"reason"`
}

// readLocal reads the file name (slash-separated, under layer.Dir, each part
// spelt as on disk) as a local prompt. ok is false when there is none, or
// when it may not be read: then reason says why. The file is opened through
// an os.Root on the layer's directory, so it is the file inside that
// directory whatever its links point to or change to meanwhile; it is read
// only when the opened file is regular, owned by this user, writable by no
// one else, and of at most MaxPrompt bytes. A special file is refused before
// it is opened, and opened without blocking should it become one.
func (layer Layer) readLocal(name string) (p Prompt, ok bool, reason string, err error) {
	root, err := os.OpenRoot(layer.Dir)
	if errors.Is(err, fs.ErrNotExist) {
		return Prompt{}, false, "", nil
	}
	if err != nil {
		return Prompt{}, false, "", err
	}
	defer root.Close()
	if found, err := spelt(root, name); err != nil || !found {
		return Prompt{}, false, "", err
	}
	file := filepath.Join(layer.Dir, filepath.FromSlash(name))
	st, err := root.Stat(name) // follows a link only while it stays inside
	if err != nil {
		return Prompt{}, false, fmt.Sprintf("it does not resolve to a file inside %s (%v)", layer.Dir, err), nil
	}
	if why := unsafeFile(st); why != "" {
		return Prompt{}, false, why, nil
	}
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return Prompt{}, false, fmt.Sprintf("it cannot be opened inside %s (%v)", layer.Dir, err), nil
	}
	defer f.Close()
	if st, err = f.Stat(); err != nil {
		return Prompt{}, false, "", err
	}
	if why := unsafeFile(st); why != "" { // the file opened, should it have changed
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

// spelt reports whether every part of name is an entry of its directory in
// root spelt exactly so, as a case-insensitive volume would otherwise find
// roles/QA.md for roles/qa.md. A part that is not a directory where one is
// needed is not found; nothing is opened that is not a directory.
func spelt(root *os.Root, name string) (bool, error) {
	parts := strings.Split(name, "/")
	dir := "."
	for i, part := range parts {
		if i > 0 {
			if st, err := root.Stat(dir); err != nil || !st.IsDir() {
				return false, nil
			}
		}
		d, err := root.OpenFile(dir, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_DIRECTORY, 0)
		if err != nil {
			return false, nil
		}
		names, err := d.Readdirnames(-1)
		d.Close()
		if err != nil {
			return false, err
		}
		if !slices.Contains(names, part) {
			return false, nil
		}
		dir = path.Join(dir, part)
	}
	return true, nil
}

// unsafeFile says why the file st may not be a prompt: not a regular file,
// owned by another user, writable by group or others, or too large.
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

// localFile is one prompt file of a local layer, named as on disk: a role
// (Role set) or a crew's team conventions (Role empty), of a crew or of the
// shared roles (Crew empty).
type localFile struct {
	layer      Layer
	name       string // slash-separated under layer.Dir
	crew, role string
}

// scan visits every prompt file of the local layers that keep accepts, with
// what it holds or why it is not read (reason). keep sees only names, so a
// file it rejects is never opened. A name that is not spelt as a crew or
// role name, and a protected role's file, are refused unread; a team
// conventions file is read and its header checked (localHeader).
func (l Library) scan(keep func(crew, role string) bool, visit func(f localFile, p Prompt, reason string) error) error {
	for _, layer := range l.local() {
		dirs, err := fs.ReadDir(layer.FS, ".")
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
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
				return err
			}
			for _, fe := range files {
				name := fe.Name()
				if fe.IsDir() || !strings.HasSuffix(name, ".md") {
					continue
				}
				f := localFile{layer: layer, name: path.Join(d.Name(), name), crew: crew, role: strings.TrimSuffix(name, ".md")}
				conv := crew != "" && name == Conventions
				if conv || crew != "" && notRoles[strings.ToLower(name)] {
					f.role = ""
				}
				if f.role == "" && !conv {
					continue // goal.md, readme.md: not prompts
				}
				if !keep(f.crew, f.role) {
					continue
				}
				var p Prompt
				var reason string
				switch {
				case Name(d.Name()) != d.Name() || f.role != "" && Name(f.role) != f.role:
					reason = "its name is not a crew or role name (lowercase letters, digits, and dashes)"
				case f.role != "" && Protected(f.role):
					reason = fmt.Sprintf("role %s is protected: its prompt is built in only", f.role)
				default:
					var ok bool
					if p, ok, reason, err = layer.readLocal(f.name); err != nil {
						return err
					} else if !ok && reason == "" {
						continue // gone since it was listed
					}
					if ok && conv {
						if _, _, _, err := localHeader(f.crew, p.Text, l.builtinCrew(f.crew)); err != nil {
							reason = err.Error()
						}
					}
				}
				if err := visit(f, p, reason); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// Ignored lists the local prompt files corex does not read: one whose name
// is not a crew or role name, a protected role's (Protected), one readLocal
// refuses, or team conventions whose header localHeader refuses.
func (l Library) Ignored() ([]Ignored, error) {
	return l.ignored(func(string, string) bool { return true })
}

// IgnoredFor is Ignored narrowed to what a briefing as role in crew would
// read: the role's files, and the crew's conventions. Only those files are
// looked at.
func (l Library) IgnoredFor(crew, role string) ([]Ignored, error) {
	return l.ignored(func(c, r string) bool {
		if r != "" {
			return strings.EqualFold(r, role) && (c == "" || strings.EqualFold(c, crew))
		}
		return c != "" && strings.EqualFold(c, crew)
	})
}

func (l Library) ignored(keep func(crew, role string) bool) ([]Ignored, error) {
	var out []Ignored
	err := l.scan(keep, func(f localFile, _ Prompt, reason string) error {
		if reason != "" {
			out = append(out, Ignored{Path: filepath.Join(f.layer.Dir, filepath.FromSlash(f.name)), Crew: f.crew, Role: f.role, Reason: reason})
		}
		return nil
	})
	return out, err
}

// localHeader reads the header of a local team conventions file of crew:
// builtin says crew is built in, so its lead and members are its own and the
// file may declare neither; a custom crew is led by CustomLead (its lead
// when the header names none) and names no protected role.
func localHeader(crew, text string, builtin bool) (lead string, members []string, body string, err error) {
	lead, members, body, err = parseHeader(text)
	if err != nil {
		return "", nil, "", err
	}
	if builtin && (lead != "" || len(members) > 0) {
		return "", nil, "", fmt.Errorf("crew %s is built in, so its lead and members are its own: a local %s adds text and declares nothing", crew, Conventions)
	}
	for _, r := range append([]string{lead}, members...) {
		if r != "" && Protected(r) {
			return "", nil, "", fmt.Errorf("a crew may not name role %s, which never joins a crew", r)
		}
	}
	if !builtin {
		if lead != "" && lead != CustomLead {
			return "", nil, "", fmt.Errorf("a custom crew is led by %s, as corex opens every crew but design: lead: %s is not supported", CustomLead, lead)
		}
		lead = CustomLead
	}
	return lead, members, body, nil
}

// builtinCrew reports whether crew has built-in team conventions.
func (l Library) builtinCrew(crew string) bool {
	_, ok, _ := l.prose().find(path.Join(crew, Conventions))
	return ok
}
