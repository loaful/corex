package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// `corex epic diff <session>` shows the Operator what an Epic left in its
// worktree: the files not committed, the commits no remote has, and what
// changed since the branch started, without opening the slot by hand. It
// reads only: git runs with no optional locks, no external diff or textconv
// driver, no fsmonitor, and no pager, and nothing is fetched, so what it
// calls unpushed is as of the worktree's last fetch.

// Diff limits: a list longer than diffListMax is cut and marked truncated,
// and so is a patch over the request's byte cap.
const (
	diffListMax        = 200
	worktreeStatusFor  = 10 * time.Second
	DiffPatchMaxBytes  = 1 << 20
	DiffPatchByDefault = 64 << 10
)

// EpicDiffRequest is `epic diff <session>`: the Epic, the Hub it is read
// through ("" for the Operator's own), a personal agent to scope by, and
// whether to include the patch, at most PatchMax bytes of it.
type EpicDiffRequest struct {
	Session  string
	Hub      string
	Personal string
	Patch    bool
	PatchMax int
}

// EpicDiff is the Epic's worktrees not yet released, each as it stands.
type EpicDiff struct {
	SessionID string         `json:"session_id"`
	Worktrees []WorktreeDiff `json:"worktrees"`
	Markdown  string         `json:"-"`
}

// WorktreeDiff is one Epic worktree: the acquisition that holds it, where
// it is, and what is in it. Error says why the rest could not be read (the
// directory is gone, git failed); the fields read before it stay.
type WorktreeDiff struct {
	Acquisition string `json:"acquisition"`
	State       string `json:"state"`
	Repo        string `json:"repo"`
	Path        string `json:"path"`
	Branch      string `json:"branch"`
	// Head is the commit checked out; Base the commit the Epic's branch
	// started at, which Stat and Patch compare the worktree with.
	Head string `json:"head,omitempty"`
	Base string `json:"base"`
	// Dirty is every path git status reports (porcelain XY codes, "??" for
	// untracked); Unpushed every commit on HEAD that no remote-tracking ref
	// reaches (the Epic's base, when the repository has none).
	Dirty    []DirtyPath    `json:"dirty"`
	Unpushed []CommitLine   `json:"unpushed"`
	Stat     WorktreeStat   `json:"stat"`
	Patch    string         `json:"patch,omitempty"`
	Cut      []string       `json:"truncated,omitempty"`
	Status   WorktreeStatus `json:"status"`
	Error    string         `json:"error,omitempty"`
}

// DirtyPath is one line of git status: its two-letter code and path (and,
// for a rename or copy, the path it came from).
type DirtyPath struct {
	Code string `json:"code"`
	Path string `json:"path"`
	From string `json:"from,omitempty"`
}

// CommitLine is a commit and its subject.
type CommitLine struct {
	SHA     string `json:"sha"`
	Subject string `json:"subject"`
}

// WorktreeStat is git diff --stat of the worktree against its base, with
// its totals.
type WorktreeStat struct {
	Files      int    `json:"files"`
	Insertions int    `json:"insertions"`
	Deletions  int    `json:"deletions"`
	Text       string `json:"text"`
}

// WorktreeStatus is the short form of a worktree's state that epic close
// reports with a kept slot: how many paths are dirty and how many commits
// no remote has. Clean is true only when both are known to be zero.
type WorktreeStatus struct {
	Dirty    int    `json:"dirty"`
	Unpushed int    `json:"unpushed"`
	Clean    bool   `json:"clean"`
	Error    string `json:"error,omitempty"`
}

// EpicDiffOf reads the worktrees not yet released of the Epic r.Session
// for the Operator (ResolveOperator), in its scope the way epic list shows
// them (scopeSlots): an Epic worktree of the Operator's Hub, or one opened
// with no Hub from the agent's own session (the user's: any). No such
// worktree is not_found.
func (e Env) EpicDiffOf(ctx context.Context, getenv func(string) string, r EpicDiffRequest) (EpicDiff, error) {
	if r.PatchMax == 0 {
		r.PatchMax = DiffPatchByDefault
	}
	if r.PatchMax < 1 || r.PatchMax > DiffPatchMaxBytes {
		return EpicDiff{}, fmt.Errorf("%w: --max-patch-bytes is 1 to %d", ErrUsage, DiffPatchMaxBytes)
	}
	op, err := e.ResolveOperator(getenv)
	if err != nil {
		return EpicDiff{}, err
	}
	scope, err := e.cockpitScope(op, CockpitViewRequest{Hub: r.Hub, Personal: r.Personal})
	if err != nil {
		return EpicDiff{}, err
	}
	if op.Agent != nil {
		scope.agentSession = op.Agent.SessionID
	}
	all, err := e.Store.SlotAcquisitions()
	if err != nil {
		return EpicDiff{}, err
	}
	out := EpicDiff{SessionID: r.Session, Worktrees: []WorktreeDiff{}}
	for _, a := range all {
		if a.SessionID != r.Session || !a.Open() || a.Path == "" || !scope.seesSlot(a) {
			continue
		}
		out.Worktrees = append(out.Worktrees, readWorktreeDiff(ctx, a, r.Patch, r.PatchMax))
	}
	if len(out.Worktrees) == 0 {
		return EpicDiff{}, fault.New(fault.NotFound, "Epic %s has no worktree slot left to read in this scope (released, never acquired, or another Hub's: epic list shows the slots)", r.Session).With("kind", "worktree")
	}
	out.Markdown = out.markdown()
	return out, nil
}

// seesSlot reports whether the scope reads acquisition a (scopeSlots).
func (c cockpitScope) seesSlot(a store.SlotAcquisition) bool {
	switch {
	case a.Hub != "":
		return a.Hub == c.hubDir
	case c.agentSession != "":
		return a.OpenerSessionID == c.agentSession
	}
	return true
}

// readWorktreeDiff reads a's worktree. What a failure leaves unread stays
// empty, and Error says why.
func readWorktreeDiff(ctx context.Context, a store.SlotAcquisition, patch bool, patchMax int) WorktreeDiff {
	d := WorktreeDiff{Acquisition: a.ID, State: a.State, Repo: a.Repo, Path: a.Path, Branch: a.Branch, Base: a.Base,
		Dirty: []DirtyPath{}, Unpushed: []CommitLine{}}
	err := d.read(ctx, a, patch, patchMax)
	// The counts are the whole lists' (unpushed reads at most one past
	// the cap: more than diffListMax); the lists are cut to the cap.
	d.Status = WorktreeStatus{Dirty: len(d.Dirty), Unpushed: len(d.Unpushed), Clean: err == nil && len(d.Dirty) == 0 && len(d.Unpushed) == 0}
	if err != nil {
		d.Error, d.Status.Error = err.Error(), err.Error()
	}
	if len(d.Dirty) > diffListMax {
		d.Dirty, d.Cut = d.Dirty[:diffListMax], append(d.Cut, "dirty")
	}
	if len(d.Unpushed) > diffListMax {
		d.Unpushed, d.Cut = d.Unpushed[:diffListMax], append(d.Cut, "unpushed")
	}
	if len(d.Patch) > patchMax {
		d.Patch, d.Cut = d.Patch[:patchMax], append(d.Cut, "patch")
	}
	return d
}

// read fills d from a's worktree, in order, up to the first failure.
func (d *WorktreeDiff) read(ctx context.Context, a store.SlotAcquisition, patch bool, patchMax int) error {
	if fi, err := os.Stat(a.Path); err != nil || !fi.IsDir() {
		if err == nil {
			err = errors.New("not a directory")
		}
		return fmt.Errorf("the worktree %s: %w", a.Path, err)
	}
	head, err := readGit(ctx, a.Path, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return err
	}
	d.Head = strings.TrimSpace(head)
	dirty, err := dirtyPaths(ctx, a.Path)
	if err != nil {
		return err
	}
	d.Dirty = dirty
	unpushed, err := unpushedCommits(ctx, a.Path, a.Base)
	if err != nil {
		return err
	}
	d.Unpushed = unpushed
	if d.Stat, err = worktreeStat(ctx, a.Path, a.Base); err != nil {
		return err
	}
	if patch {
		if d.Patch, err = readGit(ctx, a.Path, "diff", "--no-ext-diff", "--no-textconv", "--no-color", a.Base, "--"); err != nil {
			d.Patch = ""
			return err
		}
	}
	return nil
}

// WorktreeStatusOf is the short status of the worktree at path, whose
// branch started at base: what epic close reports with a slot git-slot
// kept.
func WorktreeStatusOf(ctx context.Context, path, base string) WorktreeStatus {
	dirty, err := dirtyPaths(ctx, path)
	if err != nil {
		return WorktreeStatus{Error: err.Error()}
	}
	unpushed, err := unpushedCommits(ctx, path, base)
	if err != nil {
		return WorktreeStatus{Dirty: len(dirty), Error: err.Error()}
	}
	return WorktreeStatus{Dirty: len(dirty), Unpushed: len(unpushed), Clean: len(dirty) == 0 && len(unpushed) == 0}
}

// readGit runs a read-only git command in dir: no optional locks (so a
// status never writes the index), no fsmonitor or untracked cache, and no
// pager.
func readGit(ctx context.Context, dir string, args ...string) (string, error) {
	argv := append([]string{"-c", "core.fsmonitor=false", "-c", "core.untrackedCache=false", "--no-pager"}, args...)
	out, stderr, err := gitRun(ctx, dir, []string{"GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0", "GIT_PAGER=cat"}, argv...)
	if err != nil {
		return out, fmt.Errorf("git %s in %s: %w: %s", args[0], dir, err, strings.TrimSpace(stderr))
	}
	return out, nil
}

// dirtyPaths is git status of dir, untracked files listed one by one.
func dirtyPaths(ctx context.Context, dir string) ([]DirtyPath, error) {
	out, err := readGit(ctx, dir, "status", "--porcelain=v1", "-z", "--untracked-files=all", "--ignore-submodules=none")
	if err != nil {
		return nil, err
	}
	return parsePorcelainZ(out), nil
}

// parsePorcelainZ reads git status --porcelain=v1 -z: "XY path\0", and for
// a rename or copy "XY path\0from\0".
func parsePorcelainZ(out string) []DirtyPath {
	paths := []DirtyPath{}
	fields := strings.Split(out, "\x00")
	for i := 0; i < len(fields); i++ {
		f := fields[i]
		if len(f) < 4 {
			continue
		}
		p := DirtyPath{Code: f[:2], Path: f[3:]}
		if (p.Code[0] == 'R' || p.Code[0] == 'C') && i+1 < len(fields) {
			i++
			p.From = fields[i]
		}
		paths = append(paths, p)
	}
	return paths
}

// unpushedCommits is every commit on dir's HEAD that no remote-tracking
// ref reaches, newest first; when the repository has no remote-tracking
// ref, those not in base. At most diffListMax+1 are read.
func unpushedCommits(ctx context.Context, dir, base string) ([]CommitLine, error) {
	refs, err := readGit(ctx, dir, "for-each-ref", "--count=1", "--format=%(refname)", "refs/remotes/")
	if err != nil {
		return nil, err
	}
	limit := "--max-count=" + strconv.Itoa(diffListMax+1)
	args := []string{"log", "--no-color", "--format=%H%x1f%s", limit, "HEAD", "--not", "--remotes"}
	if strings.TrimSpace(refs) == "" {
		args = []string{"log", "--no-color", "--format=%H%x1f%s", limit, "HEAD", "--not", base}
	}
	out, err := readGit(ctx, dir, args...)
	if err != nil {
		return nil, err
	}
	commits := []CommitLine{}
	for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		sha, subject, ok := strings.Cut(line, "\x1f")
		if ok {
			commits = append(commits, CommitLine{SHA: sha, Subject: subject})
		}
	}
	return commits, nil
}

// worktreeStat is git diff --stat of dir's worktree (tracked files) against
// base, with its totals from --numstat (a binary file counts no lines).
func worktreeStat(ctx context.Context, dir, base string) (WorktreeStat, error) {
	var s WorktreeStat
	text, err := readGit(ctx, dir, "diff", "--no-ext-diff", "--no-textconv", "--no-color", "--stat=120", base, "--")
	if err != nil {
		return s, err
	}
	num, err := readGit(ctx, dir, "diff", "--no-ext-diff", "--no-textconv", "--numstat", "-z", base, "--")
	if err != nil {
		return s, err
	}
	s.Text = text
	if len(s.Text) > 16<<10 {
		s.Text = s.Text[:16<<10]
	}
	fields := strings.Split(num, "\x00")
	for i := 0; i < len(fields); i++ {
		parts := strings.SplitN(fields[i], "\t", 3)
		if len(parts) < 3 {
			continue
		}
		s.Files++
		if n, err := strconv.Atoi(parts[0]); err == nil {
			s.Insertions += n
		}
		if n, err := strconv.Atoi(parts[1]); err == nil {
			s.Deletions += n
		}
		if parts[2] == "" {
			i += 2 // a rename: "added\tdeleted\t\0from\0to"
		}
	}
	return s, nil
}

// markdown is the diff as text for a terminal.
func (d EpicDiff) markdown() string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Epic %s\n", d.SessionID)
	for _, w := range d.Worktrees {
		fmt.Fprintf(&b, "\n## %s (%s)\n\n", w.Path, w.State)
		fmt.Fprintf(&b, "- branch %s, head %s, base %s\n", w.Branch, short(w.Head), short(w.Base))
		if w.Error != "" {
			fmt.Fprintf(&b, "- could not read it all: %s\n", w.Error)
		}
		fmt.Fprintf(&b, "- %d dirty, %d unpushed; %d files changed since base (+%d -%d)\n", w.Status.Dirty, w.Status.Unpushed, w.Stat.Files, w.Stat.Insertions, w.Stat.Deletions)
		if len(w.Cut) > 0 {
			fmt.Fprintf(&b, "- truncated: %s\n", strings.Join(w.Cut, ", "))
		}
		if len(w.Dirty) > 0 {
			b.WriteString("\nDirty:\n\n")
			for _, p := range w.Dirty {
				if p.From != "" {
					fmt.Fprintf(&b, "    %s %s <- %s\n", p.Code, p.Path, p.From)
				} else {
					fmt.Fprintf(&b, "    %s %s\n", p.Code, p.Path)
				}
			}
		}
		if len(w.Unpushed) > 0 {
			b.WriteString("\nUnpushed:\n\n")
			for _, c := range w.Unpushed {
				fmt.Fprintf(&b, "    %s %s\n", short(c.SHA), c.Subject)
			}
		}
		if strings.TrimSpace(w.Stat.Text) != "" {
			b.WriteString("\nSince base:\n\n")
			for _, line := range strings.Split(strings.TrimRight(w.Stat.Text, "\n"), "\n") {
				b.WriteString("    " + line + "\n")
			}
		}
		if w.Patch != "" {
			b.WriteString("\n```diff\n" + w.Patch)
			if !strings.HasSuffix(w.Patch, "\n") {
				b.WriteString("\n")
			}
			b.WriteString("```\n")
		}
	}
	return b.String()
}

func short(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}
