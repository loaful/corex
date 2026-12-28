// Package crew finds the prompts that tell an agent how its team works: a
// crew's team conventions, shared by every agent in a Rex tab named after
// the crew, and a role prompt for the role its pane label names.
//
// A crew is a directory: team-conventions.md, plus <role>.md for roles that
// work differently in this crew. The conventions may open with a header that
// declares the crew's shape, which is not part of the prompt:
//
//	---
//	lead: implementer
//	members: implementer, reviewer
//	--- roles/<role>.md holds the role prompts used
//
// in any session. The built-in crews and roles ship in the binary, so
// upgrading it updates what agents read. The project's .agents/crews (from
// the agent's directory upwards) and the user's ~/.config/corex/crews add to
// them, highest first (local.go):
//
//   - a crew or role no built-in one names is read from the first local
//     layer that has it, whole;
//   - a local file for a built-in crew or role adds to it: the built-in text
//     comes first and stays whole, the local text follows under a heading
//     naming its file, and a built-in crew's lead and members stay its own;
//   - a protected role (personal, coordinator, consultant: Protected) is built in only,
//     and a local file for it is never read;
//   - a local file is read only when it is a regular file inside its layer
//     (symbolic links resolved), owned by the user and writable by no one
//     else, and at most MaxPrompt bytes; any other is skipped and listed by
//     Ignored.
//
// routing.toml is read from every layer (routing.go).
package crew

import (
	"cmp"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/loaful/corex/internal/core"
)

//go:embed builtin
var builtin embed.FS

// Conventions is the file holding a crew's shared conventions.
const Conventions = "team-conventions.md"

// notRoles are files in a crew directory that are not role prompts. A crew's
// goal.md describes a mission (Runner's format).
var notRoles = map[string]bool{Conventions: true, "goal.md": true, "readme.md": true}

// Prompt is a prompt's text and where it came from.
type Prompt struct {
	// Text is the built-in prompt, or a local file's that is the prompt whole.
	Text string
	// Path is the file read for a prompt that is local whole; empty for a
	// built-in prompt, with or without additions.
	Path string
	// Local is the text a local file adds to a built-in prompt, and
	// Additions that file; both empty for none. Where they differ, the
	// built-in Text wins.
	Local, Additions string
}

// Full is the prompt as one text: Text, then any local additions under a
// heading that names their file.
func (p Prompt) Full() string {
	if p.Additions == "" {
		return p.Text
	}
	return p.Text + "\n\n## Local additions (" + p.Additions + "; the built-in text above wins where they differ)\n\n" + p.Local
}

// Layer is one directory of crews.
type Layer struct {
	Name string // "project", "user", or "built-in"
	FS   fs.FS
	Dir  string // the directory FS reads; empty when built in
}

// Library is the layers searched, highest precedence first.
type Library []Layer

// Load builds the library for an agent working in dir. A layer whose
// directory does not exist is left out.
func Load(dir string) Library {
	var lib Library
	if p := projectDir(dir); p != "" {
		lib = append(lib, Layer{Name: "project", FS: os.DirFS(p), Dir: p})
	}
	if u := userDir(); u != "" && isDir(u) {
		lib = append(lib, Layer{Name: "user", FS: os.DirFS(u), Dir: u})
	}
	return append(lib, Builtin()...)
}

// Builtin is the library of the built-in layer alone.
func Builtin() Library {
	sub, _ := fs.Sub(builtin, "builtin") // a constant, existing directory
	return Library{{Name: "built-in", FS: sub}}
}

// Crew is a crew's declared shape and its conventions.
type Crew struct {
	Name string
	// Lead is the role that leads it, Members the roles it is made of (a role
	// may repeat); empty when its conventions declare none.
	Lead        string
	Members     []string
	Conventions Prompt
}

// Crew returns crew name: its header and its conventions without it. A
// built-in crew keeps its own header; a local conventions file for it adds
// text and may declare nothing, and one that does is not read (Ignored). A
// custom crew's header is checked by localHeader, and a header it refuses
// is the error.
func (l Library) Crew(name string) (Crew, bool, error) {
	if name == "" || Name(name) != name {
		return Crew{}, false, nil
	}
	file := path.Join(name, Conventions)
	base, ok, err := l.prose().find(file)
	if err != nil {
		return Crew{}, false, err
	}
	local, lok, err := l.local().find(file)
	if err != nil {
		return Crew{}, false, err
	}
	if !ok && !lok {
		return Crew{}, false, nil
	}
	c := Crew{Name: name}
	if ok {
		if c.Lead, c.Members, base.Text, err = parseHeader(base.Text); err != nil {
			return Crew{}, false, fmt.Errorf("%s: %w", file, err)
		}
	}
	if lok {
		lead, members, text, err := localHeader(name, local.Text, ok)
		switch {
		case err != nil && ok:
			// The built-in crew stands as it is; Ignored names the file.
			lok = false
		case err != nil:
			return Crew{}, false, fmt.Errorf("%s: %w", local.Path, err)
		default:
			local.Text = text
			if !ok {
				c.Lead, c.Members = lead, members
			}
		}
	}
	c.Conventions = layered(base, ok, local, lok)
	return c, true, nil
}

// Conventions returns the team conventions of crew, without their header.
func (l Library) Conventions(crew string) (Prompt, bool, error) {
	c, ok, err := l.Crew(crew)
	return c.Conventions, ok, err
}

// parseHeader splits a conventions file into its header's lead and members
// and the text after it. A file without a header declares nothing.
func parseHeader(text string) (lead string, members []string, body string, err error) {
	rest, ok := strings.CutPrefix(text, "---\n")
	if !ok {
		return "", nil, text, nil
	}
	head, body, ok := strings.Cut(rest, "\n---")
	if !ok {
		return "", nil, "", errors.New("the header is not closed with ---")
	}
	for _, line := range strings.Split(head, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			return "", nil, "", fmt.Errorf("header line %q is not key: value", line)
		}
		switch strings.TrimSpace(key) {
		case "lead":
			lead = Name(value)
		case "members":
			for _, m := range strings.Split(value, ",") {
				if m := Name(m); m != "" {
					members = append(members, m)
				}
			}
		default:
			return "", nil, "", fmt.Errorf("unknown header key %q (want lead or members)", strings.TrimSpace(key))
		}
	}
	return lead, members, strings.TrimSpace(body), nil
}

// Role returns the prompt for role in crew: the crew's own, else the shared
// one, built in first, with a local file adding to it or, for a role no
// built-in prompt names, standing alone. crew may be empty (a tab that names
// no crew). A protected role's prompt is built in only.
func (l Library) Role(crew, role string) (Prompt, bool, error) {
	if role == "" || Name(role) != role || crew != "" && Name(crew) != crew {
		return Prompt{}, false, nil
	}
	base, ok, err := l.prose().role(crew, role)
	if err != nil || Protected(role) {
		return base, ok, err
	}
	local, lok, err := l.local().role(crew, role)
	if err != nil {
		return Prompt{}, false, err
	}
	return layered(base, ok, local, lok), ok || lok, nil
}

// Protected reports whether role's prompt is built in only: a role that
// never joins a crew (core.RoleCaps), the personal agent, the Coordinator,
// and the consultant, which hold the user's own authority.
func Protected(role string) bool { return !core.RoleCaps(role).Crew() }

// role is the first of crew/<role>.md and roles/<role>.md in l's layers:
// a crew's own file in any layer before a shared one.
func (l Library) role(crew, role string) (Prompt, bool, error) {
	if crew != "" && !notRoles[role+".md"] {
		if p, ok, err := l.find(path.Join(crew, role+".md")); ok || err != nil {
			return p, ok, err
		}
	}
	return l.find(path.Join("roles", role+".md"))
}

// layered is a built-in prompt with a local one added after it, either
// alone, or nothing.
func layered(base Prompt, ok bool, local Prompt, lok bool) Prompt {
	switch {
	case ok && lok:
		return Prompt{Text: base.Text, Local: local.Text, Additions: local.Path}
	case lok:
		return local
	}
	return base
}

// prose is the built-in layers, read through their FS.
func (l Library) prose() Library {
	var out Library
	for _, layer := range l {
		if layer.Dir == "" {
			out = append(out, layer)
		}
	}
	return out
}

// local is the layers on disk, read through readLocal.
func (l Library) local() Library {
	var out Library
	for _, layer := range l {
		if layer.Dir != "" {
			out = append(out, layer)
		}
	}
	return out
}

// find is the first layer's file name: a built-in one read through its
// FS, a local one through readLocal, which skips a file it may not read.
func (l Library) find(name string) (Prompt, bool, error) {
	for _, layer := range l {
		if layer.Dir != "" {
			p, ok, _, err := layer.readLocal(name)
			if ok || err != nil {
				return p, ok, err
			}
			continue
		}
		b, err := fs.ReadFile(layer.FS, name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return Prompt{}, false, err
		}
		return Prompt{Text: strings.TrimSpace(string(b))}, true, nil
	}
	return Prompt{}, false, nil
}

// Entry is one crew or the shared roles, as listed.
type Entry struct {
	Crew  string // "" for the shared roles
	Roles []string
	// Lead and Members are what the crew's conventions declare.
	Lead    string
	Members []string
	Layer   string
	// Conventions is set when the crew has team conventions.
	Conventions bool
}

// List names every crew and shared role: the built-in ones, then those the
// local layers add, each once. A crew's Layer is where its conventions come
// from (built-in, or the first local layer that has them); a role a local
// layer adds to a crew is listed with it. Files Ignored names are left out,
// so a malformed custom crew is left out of the list rather than failing it.
func (l Library) List() ([]Entry, error) {
	byCrew := map[string]*Entry{}
	var order []string
	add := func(crew, role, layer string) {
		e := byCrew[crew]
		if e == nil {
			e = &Entry{Crew: crew, Layer: layer}
			byCrew[crew] = e
			order = append(order, crew)
		}
		if role == "" {
			e.Conventions = true
		} else if !slices.Contains(e.Roles, role) {
			e.Roles = append(e.Roles, role)
		}
	}
	for _, layer := range l.prose() {
		dirs, err := fs.ReadDir(layer.FS, ".")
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
				switch {
				case crew != "" && name == Conventions:
					add(crew, "", layer.Name)
				case crew == "" || !notRoles[name]:
					add(crew, strings.TrimSuffix(name, ".md"), layer.Name)
				}
			}
		}
	}
	err := l.scan(func(string, string) bool { return true }, func(f localFile, _ Prompt, reason string) error {
		if reason == "" {
			add(f.crew, f.role, f.layer.Name)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := make([]Entry, 0, len(order))
	for _, crew := range order {
		e := byCrew[crew]
		if crew != "" {
			c, _, err := l.Crew(crew)
			if err != nil {
				// A custom crew whose conventions are refused cannot be
				// shown, joined, or opened: none of it is listed, and
				// Ignored names the file.
				continue
			}
			e.Lead, e.Members = c.Lead, c.Members
		}
		slices.Sort(e.Roles)
		out = append(out, *e)
	}
	slices.SortStableFunc(out, func(a, b Entry) int { return cmp.Compare(a.Crew, b.Crew) })
	return out, nil
}

// Name reads a crew name from a tab label: lowercased, runs of other
// characters folded to "-". Only names of this form are looked up, so a
// label can never reach outside the crews directory.
func Name(label string) string {
	return strings.Join(strings.FieldsFunc(strings.ToLower(label), func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9')
	}), "-")
}

// projectDir is the nearest .agents/crews at or above dir.
func projectDir(dir string) string {
	if dir == "" {
		return ""
	}
	for d := filepath.Clean(dir); ; d = filepath.Dir(d) {
		if c := filepath.Join(d, ".agents", "crews"); isDir(c) {
			return c
		}
		if filepath.Dir(d) == d {
			return ""
		}
	}
}

func userDir() string {
	dir, err := core.ConfigDir(os.Getenv)
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "crews")
}

func isDir(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

// Purpose is what a crew or role is for, as a listing shows it: the opening
// sentences of its prompt's first paragraph, on one line, until they say more
// than who it is ("You are QA." alone says nothing of the job).
func Purpose(text string) string {
	para, _, _ := strings.Cut(strings.TrimSpace(text), "\n\n")
	para = strings.Join(strings.Fields(para), " ")
	end := 0
	for end < len(para) && end < minPurpose {
		i := strings.Index(para[end:], ". ")
		if i < 0 {
			return para
		}
		end += i + 1
	}
	return para[:end]
}

// minPurpose is how long a purpose runs before it may end at a sentence.
const minPurpose = 40
