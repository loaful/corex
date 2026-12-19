package trust

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/loaful/corex/internal/install"
)

// GrantState is one grant in the book with its live state in each harness
// store that persists folder trust, read for its root key alone (not the
// ancestor rule Check applies).
type GrantState struct {
	Root   string    `json:"root"`
	Source string    `json:"source"`
	At     time.Time `json:"at"`
	// Exists is whether Root is still a directory on disk.
	Exists bool `json:"exists"`
	// Claude is "trusted" or "absent".
	Claude string `json:"claude"`
	// Codex is the root's trust_level, "trusted" or "untrusted" (the
	// user's own "no"), else "not_git" for an existing directory outside
	// git (Codex never asks there), else "absent".
	Codex string `json:"codex"`
	// RootDeclared is, for a "root:<R>" grant, whether R is still a
	// declared root; null for an explicit one.
	RootDeclared *bool `json:"root_declared"`
}

// List is every grant the book holds, in the order granted, with its state
// in Claude's and Codex's stores. It only reads: no lock is taken and
// nothing is written. A store that cannot be read fails it.
func (g Gate) List() ([]GrantState, error) {
	if g.Stores.Home == "" {
		return nil, errors.New("no home directory, so folder trust cannot be listed")
	}
	b, err := g.readBook()
	if err != nil {
		return nil, err
	}
	claude, err := install.ClaudeTrustedProjects(g.Stores.Claude)
	if err != nil {
		return nil, fmt.Errorf("claude: %w", err)
	}
	codex, err := install.CodexTrustLevels(g.Stores.Codex)
	if err != nil {
		return nil, fmt.Errorf("codex: %w", err)
	}
	out := make([]GrantState, 0, len(b.Grants))
	for _, gr := range b.Grants {
		s := GrantState{Root: gr.Root, Source: gr.Source, At: gr.At, Claude: "absent", Codex: "absent"}
		p, err := Resolve(gr.Root)
		s.Exists = err == nil
		if claude[gr.Root] {
			s.Claude = "trusted"
		}
		switch level := codex[gr.Root]; {
		case level == "trusted" || level == "untrusted":
			s.Codex = level
		case s.Exists && !p.Git():
			s.Codex = "not_git"
		}
		if r, ok := strings.CutPrefix(gr.Source, "root:"); ok {
			declared := slices.ContainsFunc(b.Roots, func(x Root) bool { return x.Path == r })
			s.RootDeclared = &declared
		}
		out = append(out, s)
	}
	return out, nil
}

// Revocation is what one revoke did, or with a preview would do.
type Revocation struct {
	Dir    string // the directory as named; "" for a grant a removed root made
	Root   string
	Source string
	// Claude and Codex say what the revoke did to each store: "revoked",
	// or "absent" when the store did not trust the root.
	Claude, Codex string
	// Note names a declared root that still covers Root: the next Epic or
	// summon there grants it again.
	Note string
	// Unlogged is why logs/trust.log lacks the line of a revoke that was
	// done; "" when it was logged (or for a preview).
	Unlogged string
}

// NotGranted is a revoke of a directory the book holds no grant for.
type NotGranted struct{ Dir, Root string }

func (e NotGranted) Error() string {
	if e.Dir == e.Root {
		return fmt.Sprintf("%s is not granted", e.Root)
	}
	return fmt.Sprintf("%s is not granted (its project root is %s)", e.Dir, e.Root)
}

// Revoke takes back the grant of dir's project, as `trust grant` gave it:
// under the book's lock, Claude's key is set false and Codex's
// trust_level = "trusted" is removed, then the grant leaves the book, and a
// line with "action":"revoke" goes to logs/trust.log. dir is matched by its
// project root when it exists (or by itself, granted before it was part of
// a repository), else by its absolute path as written. The
// book does not record who set a store's key, so a trust the user gave in
// Claude or Codex before the grant is cleared too. Both stores' edits are
// checked before either is written; a write that still fails puts back the
// one before it and leaves the grant in the book. Once done, a log line
// that cannot be appended fails nothing: Unlogged says why.
func (g Gate) Revoke(ctx context.Context, dir string) (Revocation, error) {
	return g.revoke(ctx, dir, false)
}

// PreviewRevoke is Revoke's every check, the Codex edit included, and what
// each store would get, with nothing written.
func (g Gate) PreviewRevoke(dir string) (Revocation, error) {
	return g.revoke(context.Background(), dir, true)
}

func (g Gate) revoke(ctx context.Context, dir string, preview bool) (Revocation, error) {
	dir, keys, err := grantKeys(dir)
	if err != nil {
		return Revocation{Dir: dir}, err
	}
	r := Revocation{Dir: dir, Root: keys[0]}
	if g.Stores.Home == "" {
		return r, errors.New("no home directory, so folder trust cannot be revoked")
	}
	err = g.changeOrUndo(ctx, func(b *book) (undo, error) {
		i := slices.IndexFunc(keys, func(k string) bool {
			return slices.ContainsFunc(b.Grants, func(gr Grant) bool { return gr.Root == k })
		})
		if i < 0 {
			return nil, NotGranted{Dir: dir, Root: keys[0]}
		}
		p, err := g.planRevoke(keys[i])
		if err != nil {
			return nil, err
		}
		r = p.result(b)
		r.Dir = dir
		var back undo
		if !preview {
			if back, err = g.applyRevoke(ctx, p, &r); err != nil {
				return nil, err
			}
		}
		dropGrant(b, &r)
		return back, nil
	}, preview)
	if err != nil || preview {
		return r, err
	}
	g.logRevoke(&r)
	return r, nil
}

// grantKeys is dir (physical when it exists) and the roots a grant of it
// may be kept under, in the order tried: its project's root, then the
// directory itself (granted before a parent became a repository); for a
// directory deleted already, its absolute path as written.
func grantKeys(dir string) (string, []string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return dir, nil, err
	}
	if _, err := os.Stat(abs); err != nil {
		return abs, []string{abs}, nil
	}
	p, err := Resolve(abs)
	if err != nil {
		return abs, nil, err
	}
	return p.Dir, slices.Compact([]string{p.Root, p.Dir}), nil
}

// revokePlan is what revoking one grant writes, decided by reading both
// stores and checking the Codex edit before anything is written: a store
// that would refuse is known before a byte changes.
type revokePlan struct {
	root          string
	claude, codex bool // whether each store trusts root, so would change
}

func (g Gate) planRevoke(root string) (revokePlan, error) {
	p := revokePlan{root: root}
	trusted, err := install.ClaudeTrustedProjects(g.Stores.Claude)
	if err != nil {
		return p, fmt.Errorf("claude: %w", err)
	}
	p.claude = trusted[root]
	if p.codex, err = install.PreviewUntrustCodexProject(g.Stores.Codex, root); err != nil {
		return p, fmt.Errorf("codex: %w", err)
	}
	return p, nil
}

// result is the plan as a preview reports it, with root's source in b.
func (p revokePlan) result(b *book) Revocation {
	r := Revocation{Root: p.root, Claude: revoked(p.claude), Codex: revoked(p.codex)}
	if i := slices.IndexFunc(b.Grants, func(gr Grant) bool { return gr.Root == p.root }); i >= 0 {
		r.Source = b.Grants[i].Source
	}
	return r
}

// applyRevoke writes the plan, Claude's store then Codex's, recording in r
// what each did, and returns how to put back what it wrote. A write that
// fails puts back the ones before it and returns the failure. The caller
// holds the book's lock; this takes no lock of the book's own.
func (g Gate) applyRevoke(ctx context.Context, p revokePlan, r *Revocation) (undo, error) {
	var backs undos
	if p.claude {
		changed, err := install.UntrustClaudeProject(ctx, g.Stores.Claude, p.root)
		if changed {
			backs = append(backs, func() error {
				ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
				defer cancel()
				_, err := install.TrustClaudeProject(ctx, g.Stores.Claude, p.root)
				return err
			})
		}
		if err != nil {
			return nil, putBack(fmt.Errorf("claude: %w", err), backs.run)
		}
		r.Claude = revoked(changed)
	}
	if p.codex {
		changed, err := install.UntrustCodexProject(g.Stores.Codex, p.root)
		if err != nil {
			return nil, putBack(fmt.Errorf("codex: %w", err), backs.run)
		}
		if changed {
			backs = append(backs, func() error {
				_, err := install.TrustCodexProject(g.Stores.Codex, p.root)
				return err
			})
		}
		r.Codex = revoked(changed)
	}
	return backs.run, nil
}

// dropGrant takes r's grant out of b and notes a declared root that still
// covers it.
func dropGrant(b *book, r *Revocation) {
	b.Grants = slices.DeleteFunc(b.Grants, func(gr Grant) bool { return gr.Root == r.Root })
	if cover, ok := Under(b.Roots, r.Root); ok {
		r.Note = fmt.Sprintf("%s is still a declared trust root: the next Epic or summon in %s grants it again until `corex trust root remove %s`", cover, r.Root, cover)
	}
}

// undos put back several writes, the last first.
type undos []undo

func (u undos) run() error {
	var errs []error
	for i := len(u) - 1; i >= 0; i-- {
		if err := u[i](); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func revoked(changed bool) string {
	if changed {
		return "revoked"
	}
	return "absent"
}

// logRevoke appends r's line to logs/trust.log. The revoke is done by
// then, so a log that cannot be written fails nothing: r.Unlogged says why.
func (g Gate) logRevoke(r *Revocation) {
	entry := map[string]any{"at": g.now().Format(time.RFC3339), "action": "revoke", "root": r.Root, "source": r.Source, "claude": r.Claude, "codex": r.Codex}
	if r.Dir != "" {
		entry["dir"] = r.Dir
	}
	if err := g.log(entry); err != nil {
		r.Unlogged = err.Error()
	}
}
