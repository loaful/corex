package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/safegit"
	"github.com/loaful/corex/internal/store"
)

// `corex epic diff <session>` shows the Operator what an Epic left in its
// worktree: the files not committed, the commits no remote has, and what
// changed since the branch started, without opening the slot by hand. It
// reads only: git runs with no optional locks, no external diff or textconv
// driver, no fsmonitor, no pager, and none of the repository's own
// configuration (safegit.View), and nothing is fetched, so what it calls
// unpushed is as of the worktree's last fetch.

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

	unpushedTotal int // every unpushed commit, however many Unpushed lists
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
		out.Worktrees = append(out.Worktrees, e.readHeldWorktree(ctx, a, r.Patch, r.PatchMax))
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

// readHeldWorktree reads a's worktree only while git-slot still holds a's
// slot under a's lease, checked before the read and again after it: a slot
// parked by hand and assigned again holds another Epic's work, which this
// Epic's operator may not read. A slot no longer held, or whose lease
// cannot be checked, is reported without any of its files.
func (e Env) readHeldWorktree(ctx context.Context, a store.SlotAcquisition, patch bool, patchMax int) WorktreeDiff {
	if why := e.slotNotHeld(ctx, a); why != "" {
		return unreadWorktree(a, why)
	}
	d := readWorktreeDiff(ctx, a, patch, patchMax)
	if why := e.slotNotHeld(ctx, a); why != "" {
		return unreadWorktree(a, why)
	}
	return d
}

// slotNotHeld says why a's slot cannot be confirmed as a's now, or "".
func (e Env) slotNotHeld(ctx context.Context, a store.SlotAcquisition) string {
	switch {
	case e.Slots.Bin == "":
		return "worktree_lease_unchecked: git-slot is not on PATH, so " + a.Slot + " cannot be confirmed as still this Epic's"
	case a.Lease == "":
		return "worktree_lease_unchecked: the acquisition records no lease for " + a.Slot
	}
	reason, err := e.Slots.holds(ctx, a.Repo, a.Slot, a.Lease)
	switch {
	case err != nil:
		return "worktree_lease_unchecked: " + err.Error()
	case reason != "":
		return reason + ": " + a.Slot + " no longer holds this Epic's lease (parked or assigned again); its files are not this Epic's to read"
	}
	return ""
}

func unreadWorktree(a store.SlotAcquisition, why string) WorktreeDiff {
	return WorktreeDiff{Acquisition: a.ID, State: a.State, Repo: a.Repo, Path: a.Path, Branch: a.Branch, Base: a.Base,
		Dirty: []DirtyPath{}, Unpushed: []CommitLine{}, Status: WorktreeStatus{Error: why}, Error: why}
}

// readWorktreeDiff reads a's worktree. What a failure leaves unread stays
// empty, and Error says why.
func readWorktreeDiff(ctx context.Context, a store.SlotAcquisition, patch bool, patchMax int) WorktreeDiff {
	d := WorktreeDiff{Acquisition: a.ID, State: a.State, Repo: a.Repo, Path: a.Path, Branch: a.Branch, Base: a.Base,
		Dirty: []DirtyPath{}, Unpushed: []CommitLine{}}
	err := d.read(ctx, a, patch, patchMax)
	// The counts are the whole lists' (unpushed reads at most one past
	// the cap: more than diffListMax); the lists are cut to the cap.
	d.Status = WorktreeStatus{Dirty: len(d.Dirty), Unpushed: d.unpushedTotal, Clean: err == nil && len(d.Dirty) == 0 && d.unpushedTotal == 0}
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
		d.Patch, d.Cut = cutText(d.Patch, patchMax), append(d.Cut, "patch")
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
	repo, err := openWorktree(ctx, a.Path)
	if err != nil {
		return err
	}
	defer repo.Close()
	head, err := readGit(ctx, repo, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return err
	}
	d.Head = strings.TrimSpace(head)
	dirty, subs, err := dirtyPaths(ctx, repo)
	if err != nil {
		return err
	}
	d.Dirty = dirty
	unpushed, total, err := unpushedCommits(ctx, repo, a.Base)
	if err != nil {
		return err
	}
	d.Unpushed, d.unpushedTotal = unpushed, total
	var diff string
	if patch || len(subs) > 0 {
		if diff, err = readGit(ctx, repo, diffArgs(a.Base, "--no-color")...); err != nil {
			return err
		}
	}
	for i := range subs {
		if subs[i].inBase, err = inBase(ctx, repo, a.Base, subs[i]); err != nil {
			return err
		}
	}
	diff, more := withDirtySubmodules(diff, subs)
	if d.Stat, err = worktreeStat(ctx, repo, a.Base, more); err != nil {
		return err
	}
	if patch {
		d.Patch = diff
	}
	return nil
}

// openWorktree is a View of the worktree whose top level is path: one whose
// .git is gone would otherwise be read as part of the repository around it.
func openWorktree(ctx context.Context, path string) (*safegit.View, error) {
	repo, err := safegit.Open(ctx, path)
	if err != nil {
		return nil, err
	}
	if real, err := filepath.EvalSymlinks(path); err != nil || real != repo.Top {
		repo.Close()
		return nil, fmt.Errorf("%s is not the top of a git worktree (%s is)", path, repo.Top)
	}
	return repo, nil
}

// WorktreeStatusOf is the short status of the worktree at path, whose
// branch started at base: what epic close reports with a slot git-slot
// kept.
func WorktreeStatusOf(ctx context.Context, path, base string) WorktreeStatus {
	repo, err := openWorktree(ctx, path)
	if err != nil {
		return WorktreeStatus{Error: err.Error()}
	}
	defer repo.Close()
	dirty, _, err := dirtyPaths(ctx, repo)
	if err != nil {
		return WorktreeStatus{Error: err.Error()}
	}
	_, total, err := unpushedCommits(ctx, repo, base)
	if err != nil {
		return WorktreeStatus{Dirty: len(dirty), Error: err.Error()}
	}
	return WorktreeStatus{Dirty: len(dirty), Unpushed: total, Clean: len(dirty) == 0 && total == 0}
}

// readGit runs a read-only git command in repo, whose own configuration
// git does not read: an agent wrote it, and the Operator runs this.
func readGit(ctx context.Context, repo *safegit.View, args ...string) (string, error) {
	out, stderr, err := gitRun(ctx, repo.Command(ctx, args...))
	if err != nil {
		return out, fmt.Errorf("git %s in %s: %w: %s", args[0], repo.Top, err, strings.TrimSpace(stderr))
	}
	return out, nil
}

// diffArgs is git diff of the work tree's tracked files against base, with
// opts. It runs no program a file's attributes name, and no git inside a
// submodule, which would read that repository's configuration.
func diffArgs(base string, opts ...string) []string {
	return slices.Concat([]string{"diff", "--no-ext-diff", "--no-textconv", "--default-prefix", "--submodule=short", "--ignore-submodules=dirty"}, opts, []string{base, "--"})
}

// dirtyPaths is git status of repo, untracked files listed one by one. A
// submodule whose own files changed is one modified path. Git would find
// that by running itself inside the submodule, under the submodule's
// configuration, so each is asked here in a View of its own; subs are those
// that changed. The index is read for them once, so nothing that replaces a
// submodule there meanwhile is taken for it.
func dirtyPaths(ctx context.Context, repo *safegit.View) (paths []DirtyPath, subs []dirtySubmodule, err error) {
	out, err := readGit(ctx, repo, "status", "--porcelain=v1", "-z", "--untracked-files=all", "--ignore-submodules=dirty")
	if err != nil {
		return nil, nil, err
	}
	paths = parsePorcelainZ(out)
	index, err := readGit(ctx, repo, "ls-files", "--full-name", "--stage", "--", ":/")
	if err != nil {
		return nil, nil, err
	}
	var last string
	for entry := range strings.SplitSeq(index, "\n") {
		meta, name, _ := strings.Cut(entry, "\t")
		// One in a merge conflict has an entry for each side, in a row.
		if !strings.HasPrefix(meta, "160000 ") || name == last {
			continue
		}
		last = name
		path, err := unquotePath(name)
		if err != nil {
			return nil, nil, fmt.Errorf("git ls-files in %s: %q: %w", repo.Top, entry, err)
		}
		dirty, commit, err := submoduleDirty(ctx, filepath.Join(repo.Top, path))
		if err != nil {
			return nil, nil, err
		}
		if !dirty {
			continue
		}
		subs = append(subs, dirtySubmodule{path: path, name: name, commit: commit})
		if i := slices.IndexFunc(paths, func(p DirtyPath) bool { return p.Path == path }); i < 0 {
			paths = append(paths, DirtyPath{Code: " M", Path: path})
		} else if paths[i].Code[1] == ' ' {
			paths[i].Code = paths[i].Code[:1] + "M"
		}
	}
	return paths, subs, nil
}

// unquotePath is the path git prints as name, in C quotes when it holds a
// character git quotes. Go's quotes read the same, but for a byte that is
// not UTF-8, which core.quotePath=false leaves as it is.
func unquotePath(name string) (string, error) {
	if !strings.HasPrefix(name, `"`) {
		return name, nil
	}
	var ascii strings.Builder
	for _, b := range []byte(name) {
		if b < 0x80 {
			ascii.WriteByte(b)
		} else {
			fmt.Fprintf(&ascii, `\%03o`, b)
		}
	}
	return strconv.Unquote(ascii.String())
}

// dirtySubmodule is a submodule whose own files changed: its path, the same
// as git prints it, quoted when it must be, the commit checked out in it,
// and whether the base has that commit at that path.
type dirtySubmodule struct {
	path, name, commit string
	inBase             bool
}

// inBase reports whether base has s where it is, at the same commit.
func inBase(ctx context.Context, repo *safegit.View, base string, s dirtySubmodule) (bool, error) {
	out, err := readGit(ctx, repo, "ls-tree", "-z", "--full-tree", base, "--", ":(literal)"+s.path)
	return strings.HasPrefix(out, "160000 commit "+s.commit+"\t"), err
}

// withDirtySubmodules is diff, made without a look inside the submodules,
// with subs marked as git marks them: the commit checked out is "-dirty".
// more are those diff has no entry for because they are as in the base. Any
// other that diff does not have was replaced after subs were read, and diff
// stands.
func withDirtySubmodules(diff string, subs []dirtySubmodule) (marked string, more []string) {
	entries := patchEntries(diff)
	for _, s := range subs {
		i := slices.IndexFunc(entries, func(e string) bool { _, ok := s.entryFrom(e); return ok })
		if i < 0 {
			if !s.inBase || slices.ContainsFunc(entries, s.leftIn) {
				continue
			}
			entries = append(entries, "diff --git "+side("a/", s.name)+" "+side("b/", s.name)+"\n"+s.hunk(s.name))
			more = append(more, s.name)
			continue
		}
		if from, _ := s.entryFrom(entries[i]); from != "" {
			entries[i] += s.hunk(from) // moved as it was: git's entry has no hunk
			continue
		}
		const commit = "\n+Subproject commit "
		if at := strings.Index(entries[i], commit); at >= 0 {
			eol := at + 1 + strings.IndexByte(entries[i][at+1:], '\n')
			entries[i] = entries[i][:eol] + "-dirty" + entries[i][eol:]
		}
	}
	return strings.Join(entries, ""), more
}

// patchEntries is patch cut before each file's "diff --git" line. No line of
// a file's text starts so: each has a mark before it.
func patchEntries(patch string) []string {
	var entries []string
	for patch != "" {
		next := strings.Index(patch, "\ndiff --git ") + 1
		if next == 0 {
			next = len(patch)
		}
		entries, patch = append(entries, patch[:next]), patch[next:]
	}
	return entries
}

// entryFrom reports whether entry, of a patch, is for what is at s's path
// now. from is the path it was moved or copied from, when that is all the
// entry says.
func (s dirtySubmodule) entryFrom(entry string) (from string, ok bool) {
	for line := range strings.Lines(entry) {
		line = strings.TrimSuffix(line, "\n")
		if strings.HasPrefix(line, "@@ ") {
			break // the file's text from here on
		}
		if after, is := strings.CutPrefix(line, "+++ "); is {
			return "", strings.TrimSuffix(after, "\t") == side("b/", s.name)
		}
		for _, how := range []string{"rename ", "copy "} {
			if name, is := strings.CutPrefix(line, how+"from "); is {
				from = name
			}
			if name, is := strings.CutPrefix(line, how+"to "); is {
				ok = name == s.name
			}
		}
	}
	return from, ok
}

// leftIn reports whether entry, of a patch, takes what was at s's path away
// from it.
func (s dirtySubmodule) leftIn(entry string) bool {
	head, _, _ := strings.Cut(entry, "\n@@ ")
	return strings.HasPrefix(entry, "diff --git "+side("a/", s.name)+" "+side("b/", s.name)+"\n") ||
		strings.Contains(head+"\n", "\nrename from "+s.name+"\n")
}

// hunk is the part of a patch that marks s, at the commit it had at from.
func (s dirtySubmodule) hunk(from string) string {
	line := func(mark, name string) string {
		if strings.Contains(name, " ") {
			name += "\t"
		}
		return mark + name + "\n"
	}
	return line("--- ", side("a/", from)) + line("+++ ", side("b/", s.name)) +
		"@@ -1 +1 @@\n-Subproject commit " + s.commit + "\n+Subproject commit " + s.commit + "-dirty\n"
}

// side is name, a path as git prints it, under a patch's a/ or b/.
func side(prefix, name string) string {
	if quoted, ok := strings.CutPrefix(name, `"`); ok {
		return `"` + prefix + quoted
	}
	return prefix + name
}

// submoduleDirty reports whether the submodule checked out at dir has
// changed or untracked files, and at which commit it is. One that is not
// checked out, or has no commit, is not dirty, as git sees it.
func submoduleDirty(ctx context.Context, dir string) (dirty bool, commit string, err error) {
	if _, err := os.Lstat(filepath.Join(dir, ".git")); err != nil {
		return false, "", nil
	}
	sub, err := safegit.Open(ctx, dir)
	if errors.Is(err, safegit.ErrNoWorkTree) && ctx.Err() == nil {
		return false, "", nil
	}
	if err != nil {
		return false, "", err
	}
	defer sub.Close()
	if sub.Top != dir {
		return false, "", nil
	}
	head, err := readGit(ctx, sub, "rev-parse", "--verify", "--quiet", "HEAD^{commit}")
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 1 {
		return false, "", nil
	}
	if err != nil {
		return false, "", err
	}
	paths, _, err := dirtyPaths(ctx, sub)
	return len(paths) > 0, strings.TrimSpace(head), err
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

// unpushedCommits is the newest diffListMax+1 commits on repo's HEAD that
// no remote-tracking ref reaches (when the repository has none, those not
// in base), and how many such commits there are in all.
func unpushedCommits(ctx context.Context, repo *safegit.View, base string) ([]CommitLine, int, error) {
	refs, err := readGit(ctx, repo, "for-each-ref", "--count=1", "--format=%(refname)", "refs/remotes/")
	if err != nil {
		return nil, 0, err
	}
	since := []string{"HEAD", "--not", "--remotes"}
	if strings.TrimSpace(refs) == "" {
		since = []string{"HEAD", "--not", base}
	}
	count, err := readGit(ctx, repo, append([]string{"rev-list", "--count"}, since...)...)
	if err != nil {
		return nil, 0, err
	}
	total, err := strconv.Atoi(strings.TrimSpace(count))
	if err != nil {
		return nil, 0, fmt.Errorf("git rev-list --count in %s: %q", repo.Top, count)
	}
	out, err := readGit(ctx, repo, append([]string{"log", "--no-color", "--format=%H%x1f%s", "--max-count=" + strconv.Itoa(diffListMax+1)}, since...)...)
	if err != nil {
		return nil, 0, err
	}
	commits := []CommitLine{}
	for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		sha, subject, ok := strings.Cut(line, "\x1f")
		if ok {
			commits = append(commits, CommitLine{SHA: sha, Subject: subject})
		}
	}
	return commits, total, nil
}

// totals is s's last line, as git diff --stat writes it.
func (s WorktreeStat) totals() string {
	count := func(n int, one, many string) string {
		if n == 1 {
			return "1 " + one
		}
		return strconv.Itoa(n) + " " + many
	}
	line := " " + count(s.Files, "file changed", "files changed")
	if s.Insertions > 0 || s.Deletions == 0 {
		line += ", " + count(s.Insertions, "insertion(+)", "insertions(+)")
	}
	if s.Deletions > 0 || s.Insertions == 0 {
		line += ", " + count(s.Deletions, "deletion(-)", "deletions(-)")
	}
	return line
}

// worktreeStat is git diff --stat of repo's worktree (tracked files) against
// base, with its totals from --numstat (a binary file counts no lines).
// more are changed paths git did not list, with no line of their own.
func worktreeStat(ctx context.Context, repo *safegit.View, base string, more []string) (WorktreeStat, error) {
	var s WorktreeStat
	text, err := readGit(ctx, repo, diffArgs(base, "--no-color", "--stat=120")...)
	if err != nil {
		return s, err
	}
	num, err := readGit(ctx, repo, diffArgs(base, "--numstat", "-z")...)
	if err != nil {
		return s, err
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
	if len(more) > 0 {
		s.Files += len(more)
		rows := strings.SplitAfter(text, "\n")
		text = strings.Join(rows[:max(0, len(rows)-2)], "") // without git's totals
		for _, name := range more {
			text += " " + name + " | 0\n"
		}
		text += s.totals() + "\n"
	}
	s.Text = cutText(text, 16<<10)
	return s, nil
}

// cutText is the first max bytes of s, less the start of a UTF-8 character
// the cut would split. A patch may hold bytes that are no UTF-8 at all; they
// split nothing, and are cut at max.
func cutText(s string, max int) string {
	if len(s) <= max {
		return s
	}
	for n := max - 1; n >= 0 && n > max-utf8.UTFMax; n-- {
		if utf8.RuneStart(s[n]) {
			if _, size := utf8.DecodeRuneInString(s[n:]); n+size > max {
				return s[:n]
			}
			break
		}
	}
	return s[:max]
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
