package delivery

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// PushRequest carries the exact verified parameters of one non-force push.
type PushRequest struct {
	Repo        string
	Remote      string
	Commit      string
	Ref         string
	ExpectedOld string
}

// Git is the narrow git inspection and transport boundary used by Publisher.
type Git interface {
	// CommitParents verifies oid resolves to a commit object in repo and
	// returns its parent OIDs in parent order (first parent at index 0).
	// exists is false (with err == nil) when repo is valid and oid is absent or
	// not a commit object.
	CommitParents(ctx context.Context, repo, oid string) (parents []string, exists bool, err error)

	// IsAncestor reports whether ancestor is an ancestor of descendant in repo.
	// Returns false, nil if either commit is not present locally in a valid repo.
	IsAncestor(ctx context.Context, repo, ancestor, descendant string) (bool, error)

	// OutgoingCommits returns every commit reachable from reviewed (following
	// all parents, not first-parent only) and not reachable from any commit in
	// excludes that exists locally in repo.
	OutgoingCommits(ctx context.Context, repo, reviewed string, excludes []string) ([]string, error)

	// RemoteRefs queries remote for the exact values of refs. Missing refs are
	// omitted from the returned map; transport/reachability errors return err.
	RemoteRefs(ctx context.Context, repo, remote string, refs ...string) (map[string]string, error)

	// Push pushes req.Commit to req.Ref on req.Remote without force.
	Push(ctx context.Context, req PushRequest) error
}

// GitCLI implements Git by invoking the local git binary.
type GitCLI struct{}

// gitCleanEnv strips outer Git repository override variables so `-C <repo>`
// always targets the requested repository and disables interactive prompts.
func gitCleanEnv() []string {
	strip := map[string]bool{
		"GIT_DIR":                         true,
		"GIT_WORK_TREE":                   true,
		"GIT_INDEX_FILE":                  true,
		"GIT_OBJECT_DIRECTORY":            true,
		"GIT_ALTERNATE_OBJECT_DIRECTORIES": true,
		"GIT_COMMON_DIR":                  true,
		"GIT_TERMINAL_PROMPT":             true,
	}
	env := os.Environ()
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if strip[k] {
			continue
		}
		out = append(out, kv)
	}
	return append(out, "GIT_TERMINAL_PROMPT=0")
}

func runGit(ctx context.Context, repo string, stdin []byte, args ...string) (stdout, stderr string, exitCode int, err error) {
	fullArgs := make([]string, 0, len(args)+2)
	fullArgs = append(fullArgs, "-C", repo)
	fullArgs = append(fullArgs, args...)
	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	cmd.Env = gitCleanEnv()
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	runErr := cmd.Run()
	if runErr == nil {
		return outBuf.String(), errBuf.String(), 0, nil
	}
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		return outBuf.String(), errBuf.String(), exitErr.ExitCode(), runErr
	}
	return outBuf.String(), errBuf.String(), -1, runErr
}

func (GitCLI) isGitRepo(ctx context.Context, repo string) error {
	_, stderr, _, err := runGit(ctx, repo, nil, "rev-parse", "--git-dir")
	if err != nil {
		return fmt.Errorf("open git repo %s: %s", repo, strings.TrimSpace(stderr))
	}
	return nil
}

func (g GitCLI) CommitParents(ctx context.Context, repo, oid string) ([]string, bool, error) {
	norm, err := validateOID(oid)
	if err != nil {
		return nil, false, err
	}
	stdout, stderr, _, err := runGit(ctx, repo, nil, "cat-file", "-t", norm)
	if err != nil {
		if repoErr := g.isGitRepo(ctx, repo); repoErr != nil {
			return nil, false, repoErr
		}
		return nil, false, nil
	}
	if strings.TrimSpace(stdout) != "commit" {
		return nil, false, nil
	}
	pOut, pErr, _, err := runGit(ctx, repo, nil, "rev-list", "--parents", "-n", "1", norm)
	if err != nil {
		return nil, false, fmt.Errorf("inspect parents of %s: %s", norm, strings.TrimSpace(pErr))
	}
	fields := strings.Fields(strings.TrimSpace(pOut))
	if len(fields) == 0 || fields[0] != norm {
		return nil, false, fmt.Errorf("unexpected rev-list output for %s: %q (stderr: %s)", norm, strings.TrimSpace(pOut), strings.TrimSpace(stderr))
	}
	parents := make([]string, 0, len(fields)-1)
	for _, p := range fields[1:] {
		pNorm, pErr := validateOID(p)
		if pErr != nil {
			return nil, false, fmt.Errorf("invalid parent OID for %s: %w", norm, pErr)
		}
		parents = append(parents, pNorm)
	}
	return parents, true, nil
}

func (g GitCLI) commitExists(ctx context.Context, repo, oid string) (bool, error) {
	norm, err := validateOID(oid)
	if err != nil {
		return false, err
	}
	stdout, _, _, err := runGit(ctx, repo, nil, "cat-file", "-t", norm)
	if err != nil {
		if repoErr := g.isGitRepo(ctx, repo); repoErr != nil {
			return false, repoErr
		}
		return false, nil
	}
	return strings.TrimSpace(stdout) == "commit", nil
}

func (g GitCLI) IsAncestor(ctx context.Context, repo, ancestor, descendant string) (bool, error) {
	anc, err := validateOID(ancestor)
	if err != nil {
		return false, err
	}
	desc, err := validateOID(descendant)
	if err != nil {
		return false, err
	}
	ancOK, err := g.commitExists(ctx, repo, anc)
	if err != nil {
		return false, err
	}
	if !ancOK {
		return false, nil
	}
	descOK, err := g.commitExists(ctx, repo, desc)
	if err != nil {
		return false, err
	}
	if !descOK {
		return false, nil
	}
	_, stderr, code, err := runGit(ctx, repo, nil, "merge-base", "--is-ancestor", anc, desc)
	if err == nil {
		return true, nil
	}
	if code == 1 {
		return false, nil
	}
	return false, fmt.Errorf("merge-base --is-ancestor %s %s: %s", anc, desc, strings.TrimSpace(stderr))
}

func (g GitCLI) filterExistingCommits(ctx context.Context, repo string, oids []string) ([]string, error) {
	if len(oids) == 0 {
		return nil, nil
	}
	var unique []string
	seen := make(map[string]struct{}, len(oids))
	var input bytes.Buffer
	for _, raw := range oids {
		if raw == "" {
			continue
		}
		norm, err := validateOID(raw)
		if err != nil {
			continue
		}
		if _, ok := seen[norm]; ok {
			continue
		}
		seen[norm] = struct{}{}
		unique = append(unique, norm)
		input.WriteString(norm)
		input.WriteByte('\n')
	}
	if len(unique) == 0 {
		return nil, nil
	}
	stdout, stderr, _, err := runGit(ctx, repo, input.Bytes(), "cat-file", "--batch-check=%(objecttype)")
	if err != nil {
		return nil, fmt.Errorf("check exclude commits: %s", strings.TrimSpace(stderr))
	}
	lines := strings.Split(strings.TrimRight(stdout, "\n"), "\n")
	if len(lines) != len(unique) {
		return nil, fmt.Errorf("unexpected cat-file --batch-check count: got %d want %d", len(lines), len(unique))
	}
	var existing []string
	for i, line := range lines {
		if strings.TrimSpace(line) == "commit" {
			existing = append(existing, unique[i])
		}
	}
	return existing, nil
}

func (g GitCLI) OutgoingCommits(ctx context.Context, repo, reviewed string, excludes []string) ([]string, error) {
	rev, err := validateOID(reviewed)
	if err != nil {
		return nil, err
	}
	validExcludes, err := g.filterExistingCommits(ctx, repo, excludes)
	if err != nil {
		return nil, err
	}
	var stdin bytes.Buffer
	stdin.WriteString(rev)
	stdin.WriteByte('\n')
	for _, ex := range validExcludes {
		stdin.WriteByte('^')
		stdin.WriteString(ex)
		stdin.WriteByte('\n')
	}
	// Do not pass --first-parent: every reachable commit including side parents
	// must be inspected against preexisting.
	stdout, stderr, _, err := runGit(ctx, repo, stdin.Bytes(), "rev-list", "--stdin")
	if err != nil {
		return nil, fmt.Errorf("rev-list outgoing commits for %s: %s", rev, strings.TrimSpace(stderr))
	}
	trimmed := strings.TrimSpace(stdout)
	if trimmed == "" {
		return nil, nil
	}
	lines := strings.Split(trimmed, "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		oid, err := validateOID(strings.TrimSpace(line))
		if err != nil {
			return nil, fmt.Errorf("rev-list output: %w", err)
		}
		out = append(out, oid)
	}
	return out, nil
}

func (GitCLI) RemoteRefs(ctx context.Context, repo, remote string, refs ...string) (map[string]string, error) {
	if strings.TrimSpace(remote) == "" {
		return nil, errors.New("empty remote")
	}
	want := make(map[string]struct{}, len(refs))
	args := make([]string, 0, len(refs)+2)
	args = append(args, "ls-remote", "--", remote)
	for _, r := range refs {
		if r == "" {
			continue
		}
		if err := validateFullRef(r); err != nil {
			return nil, err
		}
		if _, dup := want[r]; dup {
			continue
		}
		want[r] = struct{}{}
		args = append(args, r)
	}
	stdout, stderr, _, err := runGit(ctx, repo, nil, args...)
	if err != nil {
		return nil, fmt.Errorf("ls-remote %s: %s", remote, strings.TrimSpace(stderr))
	}
	found := make(map[string]string, len(want))
	for _, line := range strings.Split(stdout, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		rawOID, refName, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		if _, wanted := want[refName]; !wanted {
			continue
		}
		oid, err := validateOID(strings.TrimSpace(rawOID))
		if err != nil {
			return nil, fmt.Errorf("ls-remote %s ref %s: %w", remote, refName, err)
		}
		found[refName] = oid
	}
	return found, nil
}

// buildPushArgs constructs a strictly non-force, non-tag-following git push
// argument list pinning one exact commit OID to one exact full ref.
func buildPushArgs(req PushRequest) ([]string, error) {
	if strings.TrimSpace(req.Remote) == "" {
		return nil, errors.New("empty remote")
	}
	commit, err := validateOID(req.Commit)
	if err != nil {
		return nil, err
	}
	if err := validateFullRef(req.Ref); err != nil {
		return nil, err
	}
	return []string{
		"-c", "push.followTags=false",
		"push",
		"--no-force-with-lease",
		"--",
		req.Remote,
		commit + ":" + req.Ref,
	}, nil
}

// Push performs a strictly non-force fast-forward push via git CLI.
// ExpectedOld is enforced before Push by Publisher (and carried on PushRequest
// for transports that support non-force CAS); git's --force-with-lease is
// intentionally never passed because git treats it as a force override.
func (GitCLI) Push(ctx context.Context, req PushRequest) error {
	args, err := buildPushArgs(req)
	if err != nil {
		return err
	}
	_, stderr, _, err := runGit(ctx, req.Repo, nil, args...)
	if err != nil {
		return fmt.Errorf("git push %s %s:%s: %s", req.Remote, req.Commit, req.Ref, strings.TrimSpace(stderr))
	}
	return nil
}
