package app

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/fsutil"
	"github.com/loaful/corex/internal/safegit"
	"github.com/loaful/corex/internal/store"
)

// A delivery Epic's lead starts in a worktree of its own: epic open asks
// git-slot for a warm slot on a new branch of the Epic's, and the lead's
// pane, its folder trust, and so every agent it starts there work in that
// slot, while the Epic's recorded dir stays the repository's main checkout.
// A design Epic edits nothing and a directory outside git has no worktree to
// take; with git-slot not on PATH the lead starts in the main checkout. Each
// of those is said in the result (no_worktree), never reported as isolation.
//
// Each slot is owned by one acquisition record (store.SlotAcquisition) from
// before git-slot is asked until git-slot releases it. Its one ownership
// proof is git-slot's lease for that occupancy: an open that fails once it
// holds the slot, and the Epic's close, release it with `park --lease`,
// which git-slot fences under its slot lock, so a successor that reuses the
// slot, its path, or its branch is never touched. What a park refuses stays
// listed on `epic list`.

// GitSlot runs the git-slot CLI at Bin: the one adapter of its assign, ls,
// park, and version commands. The zero GitSlot is none installed.
type GitSlot struct{ Bin string }

// installed reports whether a git-slot was found.
func (g GitSlot) installed() bool { return g.Bin != "" }

// gitSlotDefaultTimeout aligns with git-slot's own 2m default (network and
// submodules included) when the caller's context carries no deadline.
const gitSlotDefaultTimeout = 2 * time.Minute

// gitSlotGrace reserves headroom between git-slot's --timeout and
// exec.CommandContext killing the subprocess, so git-slot can emit a clean
// JSON envelope before SIGKILL.
const gitSlotGrace = 5 * time.Second

// gitSlotRunContext bounds a git-slot subprocess when ctx carries no deadline,
// while honoring any caller deadline directly instead of clamping it.
func gitSlotRunContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, gitSlotDefaultTimeout+gitSlotGrace)
}

// gitSlotTimeout derives a git-slot command's --timeout from ctx: git-slot's 2m
// default when ctx has no deadline, else the remaining deadline minus a grace
// margin so git-slot times out cleanly before exec.CommandContext kills it.
func gitSlotTimeout(ctx context.Context) time.Duration {
	dl, ok := ctx.Deadline()
	if !ok {
		return gitSlotDefaultTimeout
	}
	return boundedSlotTimeout(time.Until(dl))
}

// boundedSlotTimeout leaves up to gitSlotGrace (capped at 1/4 of short
// budgets) between git-slot's --timeout and the caller's deadline, always
// returning a strictly positive duration because git-slot treats 0s as
// unbounded and rejects negative values.
func boundedSlotTimeout(remaining time.Duration) time.Duration {
	if remaining <= 0 {
		return time.Millisecond
	}
	grace := min(gitSlotGrace, remaining/4)
	budget := remaining - grace
	if budget >= 10*time.Second {
		budget = budget.Truncate(time.Second)
	} else {
		budget = budget.Truncate(time.Millisecond)
	}
	if budget < time.Millisecond {
		return time.Millisecond
	}
	return budget
}

// slotCapabilities are the contracts of git-slot goal 07 an Epic's worktree
// rests on (`git-slot version --json`): a build lacking any of them is not
// used.
var slotCapabilities = []string{"lease_fence", "exclusive_assign", "committed_phase", "local_release", "exact_delivery"}

// slotEnvelope is git-slot's JSON envelope.
type slotEnvelope struct {
	OK      bool            `json:"ok"`
	Changed bool            `json:"changed"`
	Exit    int             `json:"exit"`
	Data    json.RawMessage `json:"data"`
	Error   struct {
		Code       string          `json:"code"`
		Message    string          `json:"message"`
		Hint       string          `json:"hint"`
		NextAction string          `json:"next_action"`
		Details    json.RawMessage `json:"details"`
	} `json:"error"`
}

// run runs git-slot with args, in repo when it is not "". err is set only
// when no envelope came back (a kill, a timeout, output that is not one):
// what git-slot did is then unknown.
func (g GitSlot) run(ctx context.Context, repo string, args ...string) (slotEnvelope, error) {
	ctx, cancel := gitSlotRunContext(ctx)
	defer cancel()
	full := []string{"--json", "--no-input"}
	if repo != "" {
		full = append([]string{"-C", repo}, full...)
	}
	cmd := exec.CommandContext(ctx, g.Bin, append(full, args...)...)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	runErr := cmd.Run()
	var env slotEnvelope
	if err := json.Unmarshal(out.Bytes(), &env); err != nil || !env.OK && env.Error.Code == "" {
		if runErr == nil {
			runErr = fmt.Errorf("no envelope: %q", strings.TrimSpace(out.String()))
		}
		return env, fmt.Errorf("git-slot %s: %w: %s", args[0], runErr, strings.TrimSpace(errOut.String()))
	}
	return env, nil
}

// missing is what git-slot lacks of slotCapabilities, and its version.
func (g GitSlot) missing(ctx context.Context) (version string, missing []string, err error) {
	env, err := g.run(ctx, "", "version")
	if err != nil {
		return "", nil, err
	}
	var v struct {
		Version      string   `json:"version"`
		Commit       string   `json:"commit"`
		Capabilities []string `json:"capabilities"`
	}
	if !env.OK || json.Unmarshal(env.Data, &v) != nil {
		return "", nil, fmt.Errorf("git-slot version: %s %s", env.Error.Code, env.Error.Message)
	}
	version = v.Version
	if v.Commit != "" {
		version += " (" + v.Commit + ")"
	}
	for _, c := range slotCapabilities {
		if !slices.Contains(v.Capabilities, c) {
			missing = append(missing, c)
		}
	}
	return version, missing, nil
}

// slotAssign is git-slot's answer to an assign: Attached, with the slot and
// its Lease, when the slot's mark says this occupancy holds it, on a
// failure after that too (Code set: a post-assign hook or a submodule).
type slotAssign struct {
	Attached            bool
	Slot, Path, Lease   string
	Code, Message, Hint string
	// Changed is git-slot's word that the failed assign changed something
	// (a checkout it switched before failing to write its lease mark).
	Changed bool
}

// assign runs `git-slot assign <branch> --new-branch --from <from>`, with
// no hook skipped: a project hook the user has not approved stops it
// (hook_unapproved), which is theirs to approve. --new-branch refuses a
// branch that exists anywhere, so assign never takes one it did not make.
// err is set when no answer came back: the assign may have run.
func (g GitSlot) assign(ctx context.Context, repo, branch, from string) (slotAssign, error) {
	env, err := g.run(ctx, repo, "assign", branch, "--new-branch", "--from", from, "--no-cd", "--timeout", gitSlotTimeout(ctx).String())
	if err != nil {
		return slotAssign{}, err
	}
	var d struct {
		SlotID   string `json:"slot_id"`
		Path     string `json:"path"`
		Attached bool   `json:"attached"`
		Lease    string `json:"lease"`
	}
	if len(env.Data) > 0 {
		if err := json.Unmarshal(env.Data, &d); err != nil {
			return slotAssign{}, fmt.Errorf("git-slot assign %s: its data: %w", branch, err)
		}
	}
	a := slotAssign{Attached: d.Attached && d.Lease != "" && d.SlotID != "" && d.Path != "", Slot: d.SlotID, Path: d.Path, Lease: d.Lease, Changed: env.Changed}
	if !env.OK {
		a.Code, a.Message, a.Hint = env.Error.Code, env.Error.Message, env.Error.Hint
	} else if !a.Attached {
		return a, fmt.Errorf("git-slot assign %s succeeded with no attached slot and lease", branch)
	}
	return a, nil
}

// slotRelease is what a fenced park came to: Outcome is one of
// store.AcqReleased, AcqEnded, AcqKept, AcqUncertain.
type slotRelease struct {
	Outcome        string
	Reason, Detail string
	ObservedBranch string
}

// slotNoAnswer is the Reason when git-slot gave no answer at all.
const slotNoAnswer = "no_answer"

// slotBroken is git-slot's code for a slot that breaks its rules, such as a
// branch that tracks the remote's default branch.
const slotBroken = "slot_broken"

// slotCancelled is git-slot's code for a command its --timeout or a signal
// ended.
const slotCancelled = "cancelled"

// slotUnreadable are git-slot codes that say nothing of the slot's state:
// the park's release is uncertain, not refused.
var slotUnreadable = []string{"internal", slotCancelled, "git_failed", "precondition_failed", "rollback_incomplete"}

// park runs `git-slot park <slot> --lease <lease>`: the ordinary,
// hook-respecting, non-destructive park, applied only when the slot's mark
// still holds that lease. Its answer is released (data.released, an exit 7
// after the release included), ended (the lease names no occupancy the
// slot holds, or the slot is gone), kept (a refusal that changed nothing),
// or uncertain (no answer, or one that cannot be read).
func (g GitSlot) park(ctx context.Context, repo, slot, lease string) slotRelease {
	return releaseOf(g.run(ctx, repo, "park", slot, "--lease", lease))
}

// forecast is what park would answer now, by git-slot's own dry run of it:
// the same rules (work squash-merged since is delivered, a successor's slot
// is not this lease's), but no fetch, no hook, and nothing changed. It reads
// every submodule, so it may take as long as a park; one that its --timeout
// ends gave no answer, and Detail says that it was the time.
func (g GitSlot) forecast(ctx context.Context, repo, slot, lease string) slotRelease {
	limit, asked := gitSlotTimeout(ctx), time.Now()
	env, err := g.run(ctx, repo, "park", slot, "--lease", lease, "--dry-run", "--timeout", limit.String())
	if err == nil && env.OK {
		return slotRelease{Outcome: store.AcqReleased}
	}
	rel := releaseOf(env, err)
	if rel.Reason == slotCancelled {
		rel.Reason = slotNoAnswer
	}
	if rel.Reason == slotNoAnswer && time.Since(asked) >= limit {
		rel.Detail = fmt.Sprintf("git-slot did not finish its check of %s within the time limit of %s: %s", slot, limit, rel.Detail)
	}
	return rel
}

// releaseOf is a park's answer, or that none came (err).
func releaseOf(env slotEnvelope, err error) slotRelease {
	if err != nil {
		return slotRelease{Outcome: store.AcqUncertain, Reason: slotNoAnswer, Detail: err.Error()}
	}
	var d struct {
		Branch   string `json:"branch"`
		Released bool   `json:"released"`
	}
	_ = json.Unmarshal(env.Data, &d)
	var details struct {
		Branch   string `json:"branch"`
		Problems []struct {
			Message    string `json:"message"`
			NextAction string `json:"next_action"`
		} `json:"problems"`
	}
	_ = json.Unmarshal(env.Error.Details, &details)
	r := slotRelease{Reason: env.Error.Code, Detail: env.Error.Message, ObservedBranch: d.Branch}
	// The message of a broken slot says to fix each problem, and only the
	// details name them.
	for _, p := range details.Problems {
		r.Detail += "; " + p.Message
		if p.NextAction != "" {
			r.Detail += " (run `" + p.NextAction + "`)"
		}
	}
	if r.ObservedBranch == "" {
		r.ObservedBranch = details.Branch
	}
	switch {
	case d.Released:
		r.Outcome = store.AcqReleased
	case env.OK:
		r.Outcome, r.Reason, r.Detail = store.AcqUncertain, "not_released", "git-slot park answered ok without releasing the slot"
	case env.Error.Code == "lease_mismatch" || env.Error.Code == "not_found":
		r.Outcome = store.AcqEnded
	case env.Changed || slices.Contains(slotUnreadable, env.Error.Code):
		r.Outcome = store.AcqUncertain
	default:
		r.Outcome = store.AcqKept
	}
	return r
}

// holds reports whether slot of repo is attached under lease now, by
// `git-slot ls`; reason says what it is instead (worktree_slot_broken,
// worktree_lease_lost). It is a point-in-time read: every change stays
// fenced by park.
func (g GitSlot) holds(ctx context.Context, repo, slot, lease string) (reason string, err error) {
	env, err := g.run(ctx, repo, "ls", "--fields", "slot,state,branch,path,lease")
	if err != nil {
		return "", err
	}
	var d struct {
		Items []struct {
			Slot  string `json:"slot"`
			State string `json:"state"`
			Lease string `json:"lease"`
		} `json:"items"`
	}
	if !env.OK || json.Unmarshal(env.Data, &d) != nil {
		return "", fmt.Errorf("git-slot ls: %s %s", env.Error.Code, env.Error.Message)
	}
	for _, it := range d.Items {
		if it.Slot != slot || it.Lease != lease {
			continue
		}
		if it.State == "attached" {
			return "", nil
		}
		return "worktree_slot_broken", nil
	}
	return "worktree_lease_lost", nil
}

// EpicWorktree is the worktree an Epic's lead started in: Dir, the lead's
// directory in the slot (the slot itself, or the same subdirectory of it
// that the Epic's dir is of its repository), on Branch.
type EpicWorktree struct {
	Dir    string `json:"dir"`
	Branch string `json:"branch"`
}

// Why an Epic's lead starts in the main checkout (no_worktree).
const (
	noWorktreeDesign = "design Epic"
	noWorktreeNoGit  = "not a git repository"
	noWorktreeNoSlot = "git-slot is not on PATH"
	// noWorktreeInPlace: a client program opened the Epic for the directory
	// its user has open, and shows them the files there.
	noWorktreeInPlace = "the client's own directory"
)

// worktreePlan is what epic open would ask git-slot for: the repository's
// top level, or why there is no worktree to take (none). The commit the
// Epic's branch starts at is resolved only when a new slot is asked for
// (acquireWorktree, freshBase).
type worktreePlan struct{ top, none string }

// planWorktree runs every check of an Epic's worktree whose evidence
// exists before anything is allocated, for an Epic of crewName in dir
// (physical), so a dry run refuses what the open would: whether dir is in
// a git work tree (Git's own answer; a lookup that could not finish is an
// error) and whether git-slot has goal 07's capabilities.
func (e Env) planWorktree(ctx context.Context, crewName, dir string) (worktreePlan, error) {
	if crewName == designCrew {
		return worktreePlan{none: noWorktreeDesign}, nil
	}
	top, ok, err := gitTopLevel(ctx, dir)
	if err != nil {
		return worktreePlan{}, err
	}
	if !ok {
		return worktreePlan{none: noWorktreeNoGit}, nil
	}
	if !e.Slots.installed() {
		return worktreePlan{none: noWorktreeNoSlot}, nil
	}
	version, missing, err := e.Slots.missing(ctx)
	if err != nil {
		return worktreePlan{}, fmt.Errorf("the Epic's worktree: %w", err)
	}
	if len(missing) > 0 {
		return worktreePlan{}, fault.New(fault.FailedPrecondition, "the Epic's worktree: git-slot at %s (%s) lacks %s, which an Epic's worktree needs; nothing was allocated", e.Slots.Bin, version, strings.Join(missing, ", ")).
			With("reason", "worktree_git_slot_outdated").With("git_slot", e.Slots.Bin).With("version", version).With("missing", missing).
			WithHint("install a git-slot that publishes " + strings.Join(slotCapabilities, ", ") + " on `git-slot version --json`")
	}
	return worktreePlan{top: top}, nil
}

// WorktreeBase is the commit an Epic's branch starts at (Commit) and where
// it came from (From): the remote's default branch as the remote advertised
// it to this open ("<remote>/<branch>"; fetched, except in a dry run), or
// the main checkout's "HEAD"; Fallback says why it is HEAD.
type WorktreeBase struct {
	Commit   string `json:"commit"`
	From     string `json:"from"`
	Fallback string `json:"fallback,omitempty"`
}

// baseNoRemote is why a repository with no remote starts its Epic's branch
// at HEAD, as it always has; any other Fallback is said on Diagnostics too.
const baseNoRemote = "the repository has no remote"

// baseFetchTimeout bounds asking the remote for its default branch and
// fetching it, so an unreachable remote or a credential prompt costs the
// open at most this much (and at most a third of its time left once a
// killed git's cleanup is reserved), never the slot assign's share.
const baseFetchTimeout = 20 * time.Second

// baseRemote is the remote whose default branch an Epic's branch starts
// from: origin, else the repository's only remote; "" with why otherwise.
func baseRemote(ctx context.Context, top string) (remote, why string, err error) {
	out, stderr, err := gitOutput(ctx, top, "remote")
	if err != nil {
		if ctx.Err() != nil {
			return "", "", ctx.Err()
		}
		return "", "listing the repository's remotes failed: " + gitFailure(err, stderr), nil
	}
	remotes := strings.Fields(out)
	switch {
	case slices.Contains(remotes, "origin"):
		return "origin", "", nil
	case len(remotes) == 1:
		return remotes[0], "", nil
	case len(remotes) == 0:
		return "", baseNoRemote, nil
	}
	return "", "the repository has several remotes and none is named origin", nil
}

// freshBase is the commit an Epic's branch in the repository at top starts
// at: the tip of its remote's default branch (baseRemote) as the remote
// advertises it now, its objects fetched unless dry, with no ref written
// (the main checkout's refs, index, and files are not touched), so a main
// checkout behind its remote hands the lead no stale code. A dry run
// fetches nothing. With no
// remote, the base is dir's HEAD, as before; when the remote cannot be
// asked or fetched, the open goes on from dir's HEAD and Fallback says
// why. Only the open's own context ending is an error.
func freshBase(ctx context.Context, top, dir string, dry bool) (WorktreeBase, error) {
	return freshBaseWithTimeout(ctx, top, dir, dry, baseFetchTimeout)
}

func freshBaseWithTimeout(ctx context.Context, top, dir string, dry bool, fetchTimeout time.Duration) (WorktreeBase, error) {
	head := func(why string) (WorktreeBase, error) {
		if err := ctx.Err(); err != nil {
			return WorktreeBase{}, err
		}
		commit, err := gitHead(ctx, dir)
		if err != nil {
			return WorktreeBase{}, err
		}
		return WorktreeBase{Commit: commit, From: "HEAD", Fallback: why}, nil
	}
	remote, why, err := baseRemote(ctx, top)
	if err != nil {
		return WorktreeBase{}, err
	}
	if why != "" {
		return head(why)
	}
	limit := fetchTimeout
	if dl, ok := ctx.Deadline(); ok {
		limit = min(limit, (time.Until(dl)-gitWaitDelay)/3)
	}
	if limit <= 0 {
		return head(remote + " was not asked: the open has too little time left")
	}
	fctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	branch, tip, why := remoteDefaultBranch(fctx, top, remote)
	if why != "" {
		return head(timedOut(fctx, remote, limit, why))
	}
	based := WorktreeBase{Commit: tip, From: remote + "/" + branch}
	if dry {
		return based, nil
	}
	// The branch's objects only: no destination and no configured refmap,
	// so no ref is written (not even through a symbolic one), and no
	// FETCH_HEAD, tag, prune, submodule, or maintenance side effect.
	if _, stderr, err := gitNetOutput(fctx, top, "fetch", "--quiet", "--no-tags", "--no-write-fetch-head", "--refmap=", "--no-prune",
		"--no-recurse-submodules", "--no-auto-maintenance", "--", remote, "refs/heads/"+branch); err != nil {
		return head(timedOut(fctx, remote, limit, "fetching "+remote+"'s "+branch+" failed: "+gitFailure(err, stderr)))
	}
	if _, stderr, err := gitOutput(ctx, top, "cat-file", "-e", tip+"^{commit}"); err != nil {
		return head(remote + "'s " + branch + " at " + tip + " is not in the repository after its fetch (did it move?): " + gitFailure(err, stderr))
	}
	return based, nil
}

// remoteDefaultBranch is the branch remote's HEAD names and the commit it
// advertises for it, asked of the remote now (the local
// refs/remotes/<remote>/HEAD is set only by a clone and goes stale), or
// why there is none.
func remoteDefaultBranch(ctx context.Context, top, remote string) (branch, tip, why string) {
	out, stderr, err := gitNetOutput(ctx, top, "ls-remote", "--symref", "--", remote, "HEAD")
	if err != nil {
		return "", "", "asking " + remote + " for its default branch failed: " + gitFailure(err, stderr)
	}
	// Records are "<value>\t<name>"; only those named exactly HEAD count
	// (the pattern also matches refs/heads/topic/HEAD and the like).
	for line := range strings.SplitSeq(out, "\n") {
		value, name, ok := strings.Cut(line, "\t")
		if !ok || name != "HEAD" {
			continue
		}
		if ref, ok := strings.CutPrefix(value, "ref: refs/heads/"); ok {
			branch = ref
		} else {
			tip = value
		}
	}
	if branch == "" || tip == "" {
		return "", "", remote + " names no default branch (its HEAD is not a branch)"
	}
	return branch, tip, ""
}

// timedOut is why, said as a timeout when ctx ran out of its limit.
func timedOut(ctx context.Context, remote string, limit time.Duration, why string) string {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return remote + " did not answer within " + limit.Round(time.Millisecond).String()
	}
	return why
}

// gitFailure is a failed git command's error and the first line of its
// stderr, at most 200 bytes, for a Fallback.
func gitFailure(err error, stderr string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(stderr), "\n")
	if len(line) > 200 {
		line = line[:200] + "…"
	}
	if line == "" {
		return err.Error()
	}
	return err.Error() + ": " + line
}

// acquirer is who an acquisition is recorded for: the open's Hub (or, with
// none, the session of the agent that opened it) and Rex server, and with
// an op id the op's request hash, which a retry must match to use it.
type acquirer struct{ hub, session, server, hash string }

// acquireWorktree takes the slot the lead of an Epic named name starts in,
// on plan, for dir (physical), and returns it with its acquisition. The
// acquisition is recorded before git-slot is asked (dispatched), and holds
// git-slot's lease once its answer names it (held); only an answer that
// says it changed nothing removes it, and one that changed something with
// no lease is uncertain. With opID its id is the op's, so a retry finds
// it, once its request hash and Rex server match: a held one is taken
// again only while git-slot still holds its lease (`ls`), and one whose
// assign may have run with no receipt is uncertain, never asked again; a
// plan with no worktree still refuses while the op's slot is not
// released. An assign that attached the slot and then failed (exit 7), or
// whose slot has no counterpart of dir, is released at once. dry checks
// all of it and writes, releases, and assigns nothing. base is where a new
// slot's branch starts (freshBase): resolved only once a new assign is to
// be asked, after every op id check, and nil for a slot a retry finds. The
// caller holds opID's op lock.
func (e Env) acquireWorktree(ctx context.Context, by acquirer, plan worktreePlan, name, dir, opID string, dry bool) (wt *EpicWorktree, acq *store.SlotAcquisition, base *WorktreeBase, err error) {
	id, err := store.AcquisitionID(opID)
	if err != nil {
		return nil, nil, nil, err
	}
	if opID != "" {
		prev, found, err := e.Store.SlotAcquisition(id)
		if err != nil {
			return nil, nil, nil, err
		}
		if found {
			if prev.RequestHash != by.hash {
				return nil, nil, nil, errOpConflict(store.EpicOpOpen, opID)
			}
			if prev.Server != "" && by.server != "" && prev.Server != by.server {
				return nil, nil, nil, refusal(fault.Conflict, "op_id_other_server", "--op-id %q took its Epic's worktree for the Rex server %s, and this run reaches %s: retry it with REX_SERVER=%s", opID, prev.Server, by.server, prev.Server)
			}
			if plan.none != "" {
				if prev.Open() {
					return nil, nil, nil, fault.New(fault.Conflict, "--op-id %q: its first run's worktree %s is %s, and this run cannot ask git-slot about it (%s); nothing was started: settle it on `epic list`, or retry where git-slot is installed", opID, prev.Branch, prev.State, plan.none).
						With("reason", "worktree_"+prev.State).With("acquisition", prev.ID)
				}
				return nil, nil, nil, nil
			}
			if wt, err, retry := e.resumeAcquisition(ctx, &prev, plan.top, dir, dry); !retry {
				return wt, &prev, nil, err
			}
		}
	}
	if plan.none != "" {
		return nil, nil, nil, nil
	}
	// Only a request that asks for a new slot resolves its base: a refused
	// or resumed one fetches nothing.
	b, err := freshBaseWithTimeout(ctx, plan.top, dir, dry, e.baseFetchWindow())
	if err != nil {
		return nil, nil, nil, err
	}
	if dry {
		return nil, nil, &b, nil
	}
	branch, err := epicBranch(name, opID)
	if err != nil {
		return nil, nil, nil, err
	}
	now := e.Now().UTC()
	a := store.SlotAcquisition{ID: id, OpID: opID, RequestHash: by.hash, Name: name, State: store.AcqDispatched, Hub: by.hub, Server: by.server,
		Repo: plan.top, Branch: branch, Base: b.Commit, CreatedAt: now, UpdatedAt: now}
	if by.hub == "" {
		a.OpenerSessionID = by.session
	}
	// The dispatch boundary: from here on an assign may have run.
	if err := e.Store.PutSlotAcquisition(a); err != nil {
		return nil, nil, nil, fmt.Errorf("record the Epic's worktree before asking git-slot: %w", err)
	}
	ans, err := e.Slots.assign(ctx, plan.top, branch, b.Commit)
	if err != nil {
		a.State, a.Reason, a.Detail, a.UpdatedAt = store.AcqUncertain, slotNoAnswer, err.Error(), e.Now().UTC()
		if perr := e.Store.PutSlotAcquisition(a); perr != nil {
			err = errors.Join(err, perr)
		}
		return nil, &a, nil, fault.New(fault.Conflict, "the Epic's worktree: git-slot gave no answer to assigning %s, so whether it took a slot is unknown; it is listed on `epic list` and never asked for again: %v", branch, err).
			With("reason", "worktree_uncertain").With("acquisition", a.ID)
	}
	if !ans.Attached && (ans.Changed || ans.Slot != "") {
		// It changed a slot (a checkout switched, its lease mark never
		// written) with no lease to prove the occupancy: uncertain, with
		// the slot it named, never parked or asked again from here.
		a.State, a.Slot, a.Path, a.Reason, a.Detail, a.UpdatedAt = store.AcqUncertain, ans.Slot, ans.Path, ans.Code, ans.Message, e.Now().UTC()
		if perr := e.Store.PutSlotAcquisition(a); perr != nil {
			fmt.Fprintf(Diagnostics, "record the uncertain acquisition %s: %v\n", a.ID, perr)
		}
		return nil, &a, nil, fault.New(fault.Conflict, "the Epic's worktree: %v; git-slot changed %s without a lease, so whether it holds an occupancy of this open is unknown; it is listed on `epic list` and never asked for again", slotRefusal(ans), cmp.Or(ans.Slot, "a slot")).
			With("reason", "worktree_uncertain").With("acquisition", a.ID)
	}
	if !ans.Attached {
		// git-slot changed nothing: nothing to own.
		if err := e.Store.DeleteSlotAcquisition(a.ID); err != nil {
			fmt.Fprintf(Diagnostics, "remove the acquisition %s that git-slot attached nothing for: %v\n", a.ID, err)
		}
		return nil, nil, nil, slotRefusal(ans)
	}
	a.State, a.Slot, a.Path, a.Lease, a.Partial, a.UpdatedAt = store.AcqHeld, ans.Slot, ans.Path, ans.Lease, ans.Code != "", e.Now().UTC()
	a.Reason, a.Detail = ans.Code, ans.Message
	if err := e.Store.PutSlotAcquisition(a); err != nil {
		rel := e.releaseSlot(ctx, &a)
		return nil, &a, nil, fmt.Errorf("record the Epic's worktree %s (released: %s): %w", a.Path, rel.Outcome, err)
	}
	if a.Partial {
		rel := e.releaseSlot(ctx, &a)
		return nil, &a, nil, fmt.Errorf("%w; its slot %s: %s", slotRefusal(ans), a.Slot, rel.Outcome)
	}
	wt, held, err := e.leadOrRelease(ctx, &a, plan.top, dir, false)
	return wt, held, &b, err
}

// leadOrRelease is the lead's directory in a's held slot; when the slot
// has none (leadWorktree), the slot is released, since no lead can start
// in it (dry: only reported).
func (e Env) leadOrRelease(ctx context.Context, a *store.SlotAcquisition, top, dir string, dry bool) (*EpicWorktree, *store.SlotAcquisition, error) {
	wt, err := leadWorktree(*a, top, dir)
	if err != nil && !dry {
		rel := e.releaseSlot(ctx, a)
		err = fmt.Errorf("%w (its slot %s: %s)", err, a.Slot, rel.Outcome)
	}
	return wt, a, err
}

// resumeAcquisition is a keyed retry's look at the acquisition its first
// run recorded. retry is true when that occupancy is over (released or
// ended) and a new assign may be asked; otherwise the held slot is the
// lead's again while git-slot holds its lease, and anything else refuses.
func (e Env) resumeAcquisition(ctx context.Context, a *store.SlotAcquisition, top, dir string, dry bool) (wt *EpicWorktree, err error, retry bool) {
	switch a.State {
	case store.AcqReleased, store.AcqEnded:
		return nil, nil, true
	case store.AcqHeld:
		if a.Partial {
			// An exit-7 assign's lease authorizes releasing the slot, never
			// starting a lead in it.
			outcome := "to be released"
			if !dry {
				outcome = e.releaseSlot(ctx, a).Outcome
			}
			return nil, fault.New(fault.FailedPrecondition, "--op-id %q: its first run's assign of %s failed after attaching %s (%s); the slot is %s, and no lead is started in it: open under a new op id", a.OpID, a.Branch, a.Slot, a.Reason, outcome).
				With("reason", "worktree_partial").With("acquisition", a.ID), false
		}
		reason, err := e.Slots.holds(ctx, a.Repo, a.Slot, a.Lease)
		if err != nil {
			return nil, fmt.Errorf("--op-id %q: read whether git-slot still holds %s: %w", a.OpID, a.Slot, err), false
		}
		if reason != "" {
			return nil, fault.New(fault.Conflict, "--op-id %q: its first run's slot %s no longer holds that occupancy (%s); nothing was assigned again: open under a new op id", a.OpID, a.Slot, reason).
				With("reason", reason).With("acquisition", a.ID), false
		}
		wt, _, err := e.leadOrRelease(ctx, a, top, dir, dry)
		return wt, err, false
	case store.AcqDispatched:
		a.State, a.Reason, a.UpdatedAt = store.AcqUncertain, "assign_unanswered", e.Now().UTC()
		a.Detail = "the run that asked git-slot to assign " + a.Branch + " ended before recording its answer"
		if dry {
			break
		}
		if err := e.Store.PutSlotAcquisition(*a); err != nil {
			return nil, err, false
		}
	}
	return nil, fault.New(fault.Conflict, "--op-id %q: its first run's worktree is %s (%s), listed on `epic list`; nothing was assigned again: settle it there, then open under a new op id", a.OpID, a.State, a.Reason).
		With("reason", "worktree_"+a.State).With("acquisition", a.ID), false
}

// leadWorktree is the lead's directory in a's slot (withinSlot).
func leadWorktree(a store.SlotAcquisition, top, dir string) (*EpicWorktree, error) {
	lead, err := withinSlot(a.Path, top, dir)
	if err != nil {
		return nil, err
	}
	return &EpicWorktree{Dir: lead, Branch: a.Branch}, nil
}

// slotRefusal is the open's refusal for a git-slot error: worktree_<code>.
func slotRefusal(a slotAssign) error {
	msg := "git-slot " + a.Code + ": " + a.Message
	if a.Hint != "" {
		msg += " (" + a.Hint + ")"
	}
	return refusal(fault.FailedPrecondition, "worktree_"+a.Code, "the Epic's worktree: %s", msg)
}

// releaseFor bounds a git-slot park release: it runs after a failure or
// close, often once the caller's context has ended, aligned with git-slot
// park's 2m default plus 10s headroom.
const releaseFor = gitSlotDefaultTimeout + 10*time.Second

// releaseLockFor bounds local LockEpicLifecycle waits during close slot
// bookkeeping, kept separate from releaseFor's network/submodule park budget.
const releaseLockFor = 40 * time.Second

// releaseSlot releases a's slot with a park fenced on its lease and records
// what came of it in a. A park that cannot match a successor's occupancy is
// safe to retry, so a kept or uncertain release is tried again by the next
// close. The caller holds a's op lock, or is the run that recorded it.
func (e Env) releaseSlot(ctx context.Context, a *store.SlotAcquisition) slotRelease {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseFor)
	defer cancel()
	rel := e.Slots.park(ctx, a.Repo, a.Slot, a.Lease)
	e.recordRelease(a, rel)
	return rel
}

// recordRelease writes park's answer rel on a's record.
func (e Env) recordRelease(a *store.SlotAcquisition, rel slotRelease) {
	a.State, a.Reason, a.Detail, a.UpdatedAt = rel.Outcome, rel.Reason, rel.Detail, e.Now().UTC()
	if rel.ObservedBranch != "" {
		a.ObservedBranch = rel.ObservedBranch
	}
	if err := e.Store.PutSlotAcquisition(*a); err != nil {
		fmt.Fprintf(Diagnostics, "record the release of %s (%s): %v\n", a.Slot, rel.Outcome, err)
	}
	if rel.Outcome != store.AcqReleased && rel.Outcome != store.AcqEnded {
		fmt.Fprintf(Diagnostics, "the Epic's worktree %s was not released (%s: %s %s); `epic list` lists it\n", a.Path, rel.Outcome, rel.Reason, rel.Detail)
	}
}

// withinSlot is the lead's directory in slot: the same subdirectory of it
// as dir is of top, resolved, and refused when it is missing or resolves
// outside the slot (a symlink the slot's commit tracks).
func withinSlot(slot, top, dir string) (string, error) {
	rel, ok := fsutil.RelWithin(top, dir)
	if !ok {
		return "", fmt.Errorf("the Epic's dir %s is not inside its repository %s", dir, top)
	}
	root, err := fsutil.ResolvePath(slot)
	if err != nil {
		return "", fmt.Errorf("the Epic's worktree %s: %w", slot, err)
	}
	lead, err := fsutil.ResolvePath(filepath.Join(root, rel))
	if err != nil {
		return "", refusal(fault.FailedPrecondition, "worktree_dir_missing", "the Epic's dir %s has no counterpart in its worktree %s: %v", rel, root, err)
	}
	if !fsutil.ContainsPath(root, lead) {
		return "", refusal(fault.FailedPrecondition, "worktree_dir_outside", "the Epic's dir %s resolves to %s in its worktree, outside %s", rel, lead, root)
	}
	return lead, nil
}

// gitOutput runs git plumbing in dir (safegit.Command).
func gitOutput(ctx context.Context, dir string, args ...string) (out, stderr string, err error) {
	return gitRun(ctx, safegit.Command(ctx, slices.Concat([]string{"-C", dir}, args)...))
}

// gitNetOutput runs a git command that talks to a remote of dir's
// repository, in a View: which program reaches the remote (an ssh command, a
// credential or remote helper) is the user's to configure, never the
// repository's. Git asks for no credentials on the terminal, so a remote
// that wants a login fails at once instead of waiting out its timeout.
func gitNetOutput(ctx context.Context, dir string, args ...string) (out, stderr string, err error) {
	v, err := safegit.Open(ctx, dir)
	if err != nil {
		return "", "", err
	}
	defer v.Close()
	return gitRun(ctx, v.Command(ctx, args...))
}

// gitWaitDelay bounds how long gitRun waits for a killed git's pipes.
const gitWaitDelay = time.Second

// gitRun runs cmd, a git of safegit's made with ctx.
func gitRun(ctx context.Context, cmd *exec.Cmd) (out, stderr string, err error) {
	// A git killed at ctx's end takes its children (ssh, a remote helper)
	// with it, its process group, so none keeps its pipes open; any that
	// escaped the group is waited for at most gitWaitDelay.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = gitWaitDelay
	var o, e bytes.Buffer
	cmd.Stdout, cmd.Stderr = &o, &e
	err = cmd.Run()
	if err != nil && ctx.Err() != nil {
		err = ctx.Err()
	}
	return o.String(), e.String(), err
}

// gitTopLevel is the physical top level of the git work tree dir is in; ok
// is false only on Git's own answer that dir is in none. A lookup that did
// not finish (cancelled, killed, any other failure) is an error.
func gitTopLevel(ctx context.Context, dir string) (top string, ok bool, err error) {
	top, err = safegit.TopLevel(ctx, dir)
	if errors.Is(err, safegit.ErrNoWorkTree) && ctx.Err() == nil {
		return "", false, nil
	}
	return top, err == nil, err
}

// gitHead is the commit dir's HEAD is at: where the Epic's branch starts.
func gitHead(ctx context.Context, dir string) (string, error) {
	out, stderr, err := gitOutput(ctx, dir, "rev-parse", "--verify", "HEAD^{commit}")
	if err == nil {
		return strings.TrimSpace(out), nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return "", refusal(fault.FailedPrecondition, "worktree_no_head", "the Epic's worktree: %s has no commit to start from: %v: %s", dir, err, strings.TrimSpace(stderr))
	}
	return "", fmt.Errorf("read the HEAD of %s: %w", dir, err)
}

// epicBranch is the branch of an Epic's worktree: epic/<name>-<16 hex>,
// the hex from opID when there is one, else random. The name is not proof
// of ownership (the lease is); it keeps two ops apart, and a retry under an
// op id asks for the same one, which `assign --new-branch` refuses once it
// exists.
func epicBranch(name, opID string) (string, error) {
	var tag string
	if opID != "" {
		sum := sha256.Sum256([]byte(opID))
		tag = hex.EncodeToString(sum[:8])
	} else {
		b := make([]byte, 8)
		if _, err := rand.Read(b); err != nil {
			return "", err
		}
		tag = hex.EncodeToString(b)
	}
	return epicScope + "/" + branchSlug(name) + "-" + tag, nil
}

// epicScope is what the branches of all Epics' worktrees begin with.
const epicScope = "epic"

// branchSlug is name as a branch component: lowercase ASCII letters and
// digits, other runs as one '-', at most 40 bytes, "epic" when nothing is
// left.
func branchSlug(name string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(name) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
			dash = false
		} else if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
		}
		if b.Len() >= 40 {
			break
		}
	}
	s := strings.Trim(b.String(), "-")
	if s == "" {
		return "epic"
	}
	return s
}

// worktreeBrief is what the lead is told of the directory it starts in:
// the worktree allocated for it, or, with none, dir and why (none). Only a
// git checkout left without a slot has branches to keep clear of; a design
// Epic edits nothing and is told nothing.
func worktreeBrief(wt *EpicWorktree, dir, none string) string {
	if wt == nil {
		switch none {
		case "", noWorktreeDesign:
			return ""
		case noWorktreeInPlace:
			return " Work in " + dir + " itself, the directory they have open, on the branch it is on: make no other worktree, and change its branch only when they ask. " +
				"This replaces skill run-goal's rules about worktrees and the main checkout."
		case noWorktreeNoSlot:
			return " You start in " + dir + ", the repository's checkout itself: no worktree was allocated for this Epic (" + none + "). " +
				"Leave its branch and changes alone; cut your Slice branches in a worktree of your own (skill run-goal)."
		default:
			return " You start in " + dir + ": no worktree was allocated for this Epic (" + none + ")."
		}
	}
	return " You start in " + wt.Dir + ", a worktree on branch " + wt.Branch + " allocated for this Epic; " + dir +
		" is the repository's main checkout: leave it untouched. Use this worktree as your first lane; that branch is the Epic's, and each Slice has one of its own: skill run-goal says what each Slice branch is cut from and when a Slice takes a worktree of its own."
}
