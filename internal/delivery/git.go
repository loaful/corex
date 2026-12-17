package delivery

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// Sentinel errors classifying transport and remote boundary failures.
var (
	// ErrSplitRemote indicates a remote resolves to differing fetch and push
	// URLs or to multiple URLs, so observation and push would not hit the same
	// repository.
	ErrSplitRemote = errors.New("remote fetch and push endpoints differ or have multiple URLs")

	// ErrSymbolicRef indicates a remote ref is a symbolic reference rather than
	// a direct ref (so updating it could dereference and move another ref such
	// as the base branch).
	ErrSymbolicRef = errors.New("remote ref is symbolic")

	// ErrUnsupportedTransport indicates a remote endpoint is outside the local
	// bare-repository transport that can enforce atomic non-force CAS,
	// no-deref ref transactions, and base-predicate verification.
	ErrUnsupportedTransport = errors.New("remote transport does not support local atomic bare ref transactions")

	// ErrRemoteUnreachable indicates the target remote repository does not
	// exist or is not an exact local bare repository.
	ErrRemoteUnreachable = errors.New("remote repository unreachable")

	// ErrCASMismatch indicates a ref's current value did not match its expected
	// value inside the atomic ref transaction.
	ErrCASMismatch = errors.New("remote ref changed from expected value")

	// ErrGraphOverride indicates a repository has info/grafts or shallow state
	// that alters git's commit ancestry graph beyond raw commit headers.
	ErrGraphOverride = errors.New("repository contains graph override (info/grafts or shallow)")
)

// RemoteEndpoint identifies one canonical local bare git repository used for
// both observation and publication.
type RemoteEndpoint struct {
	CanonicalID string
	GitDir      string
}

// PushRequest carries the exact verified parameters of one atomic, non-force
// ref transaction.
type PushRequest struct {
	Repo        string
	Endpoint    RemoteEndpoint
	Commit      string
	Ref         string
	ExpectedOld string
	// VerifyRefs holds additional ref -> expected OID predicates bound into the
	// same atomic ref transaction (e.g., pinning the remote base ref when
	// preexisting exclusion relied on current base reachability).
	VerifyRefs map[string]string
}

// Git is the narrow git inspection and transport boundary used by Publisher.
type Git interface {
	// ResolveRemote resolves remote in the context of repo to one canonical
	// local bare repository endpoint used for both observation and publication.
	ResolveRemote(ctx context.Context, repo, remote string) (RemoteEndpoint, error)

	// CommitParents verifies oid resolves to a commit object in repo (reading
	// raw commit headers and rejecting graph overrides) and returns its raw
	// parent OIDs in parent order.
	CommitParents(ctx context.Context, repo, oid string) (parents []string, exists bool, err error)

	// IsAncestor reports whether ancestor is an ancestor of descendant in repo
	// on the unmodified object graph. Returns false, nil if either commit is
	// not present locally in a valid repo.
	IsAncestor(ctx context.Context, repo, ancestor, descendant string) (bool, error)

	// RemoteIsAncestor reports whether ancestor is an ancestor of descendant in
	// endpoint's own unmodified object graph. Returns false, nil when either
	// commit is absent from the remote repository.
	RemoteIsAncestor(ctx context.Context, endpoint RemoteEndpoint, ancestor, descendant string) (bool, error)

	// OutgoingCommits returns every commit reachable from reviewed (following
	// all parents on the unmodified object graph) and not reachable from any
	// commit in excludes that exists locally in repo.
	OutgoingCommits(ctx context.Context, repo, reviewed string, excludes []string) ([]string, error)

	// RemoteRefs queries endpoint for the exact direct ref values of refs.
	// Missing refs are omitted; symbolic refs return ErrSymbolicRef.
	RemoteRefs(ctx context.Context, repo string, endpoint RemoteEndpoint, refs ...string) (map[string]string, error)

	// Push atomically transfers objects and commits a no-deref, non-force ref
	// transaction updating req.Ref from req.ExpectedOld to req.Commit while
	// verifying every predicate in req.VerifyRefs.
	Push(ctx context.Context, req PushRequest) error
}

// GitCLI implements Git against the local git binary with replace refs
// disabled, graft/shallow overrides refused, and atomic update-ref transactions
// for exact local bare repositories (supporting both SHA-1 and SHA-256).
type GitCLI struct{}

// gitCleanEnv strips outer Git repository/graft/protocol override variables so
// every invocation targets only the explicit repository and never applies
// replace refs, external graft files, or interactive prompts.
func gitCleanEnv() []string {
	strip := map[string]bool{
		"GIT_DIR":                          true,
		"GIT_WORK_TREE":                    true,
		"GIT_INDEX_FILE":                   true,
		"GIT_OBJECT_DIRECTORY":             true,
		"GIT_ALTERNATE_OBJECT_DIRECTORIES": true,
		"GIT_COMMON_DIR":                   true,
		"GIT_GRAFT_FILE":                   true,
		"GIT_TERMINAL_PROMPT":              true,
		"GIT_NO_REPLACE_OBJECTS":           true,
		"GIT_PROTOCOL":                     true,
	}
	env := os.Environ()
	out := make([]string, 0, len(env)+2)
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if strip[k] {
			continue
		}
		out = append(out, kv)
	}
	return append(out, "GIT_TERMINAL_PROMPT=0", "GIT_NO_REPLACE_OBJECTS=1")
}

func runGit(ctx context.Context, repo string, stdin []byte, args ...string) (stdout, stderr string, exitCode int, err error) {
	fullArgs := make([]string, 0, len(args)+3)
	fullArgs = append(fullArgs, "--no-replace-objects", "-C", repo)
	fullArgs = append(fullArgs, args...)
	return execGit(ctx, stdin, fullArgs...)
}

func runGitDir(ctx context.Context, gitDir string, stdin []byte, args ...string) (stdout, stderr string, exitCode int, err error) {
	fullArgs := make([]string, 0, len(args)+3)
	fullArgs = append(fullArgs, "--no-replace-objects", "--git-dir", gitDir)
	fullArgs = append(fullArgs, args...)
	return execGit(ctx, stdin, fullArgs...)
}

func execGit(ctx context.Context, stdin []byte, fullArgs ...string) (stdout, stderr string, exitCode int, err error) {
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

// checkNoGraphOverridesInRepo refuses repositories containing info/grafts or
// shallow files, which alter rev-list / merge-base ancestry even when
// --no-replace-objects is active.
func checkNoGraphOverridesInRepo(ctx context.Context, repo string) error {
	for _, rel := range []string{"info/grafts", "shallow"} {
		stdout, stderr, _, err := runGit(ctx, repo, nil, "rev-parse", "--path-format=absolute", "--git-path", rel)
		if err != nil {
			return fmt.Errorf("inspect %s in %s: %s", rel, repo, strings.TrimSpace(stderr))
		}
		p := strings.TrimSpace(stdout)
		if p != "" {
			if _, statErr := os.Stat(p); statErr == nil {
				return fmt.Errorf("%w: %s present in %s", ErrGraphOverride, rel, repo)
			}
		}
	}
	return nil
}

func checkNoGraphOverridesInGitDir(ctx context.Context, gitDir string) error {
	for _, rel := range []string{"info/grafts", "shallow"} {
		stdout, stderr, _, err := runGitDir(ctx, gitDir, nil, "rev-parse", "--path-format=absolute", "--git-path", rel)
		if err != nil {
			return fmt.Errorf("%w: inspect %s in %s: %s", ErrRemoteUnreachable, rel, gitDir, strings.TrimSpace(stderr))
		}
		p := strings.TrimSpace(stdout)
		if p != "" {
			if _, statErr := os.Stat(p); statErr == nil {
				return fmt.Errorf("%w: %s present in %s", ErrGraphOverride, rel, gitDir)
			}
		}
	}
	return nil
}

func splitNonEmptyLines(s string) []string {
	var out []string
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			out = append(out, line)
		}
	}
	return out
}

func isSCPLikeURL(raw string) bool {
	colon := strings.IndexByte(raw, ':')
	if colon <= 0 {
		return false
	}
	slash := strings.IndexByte(raw, '/')
	return slash == -1 || colon < slash
}

func parseLocalRemotePath(repo, raw string) (string, error) {
	if strings.HasPrefix(raw, "ext::") {
		return "", fmt.Errorf("%w: %s", ErrUnsupportedTransport, raw)
	}
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil {
			return "", fmt.Errorf("%w: parse remote URL %q: %v", ErrUnsupportedTransport, raw, err)
		}
		if u.Scheme != "file" {
			return "", fmt.Errorf("%w: scheme %q in %q", ErrUnsupportedTransport, u.Scheme, raw)
		}
		if u.Host != "" && u.Host != "localhost" {
			return "", fmt.Errorf("%w: non-local file host %q in %q", ErrUnsupportedTransport, u.Host, raw)
		}
		return u.Path, nil
	}
	if isSCPLikeURL(raw) {
		candidate := raw
		if !filepath.IsAbs(candidate) {
			candidate = filepath.Join(repo, candidate)
		}
		if _, err := os.Stat(candidate); errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("%w: %s", ErrUnsupportedTransport, raw)
		}
	}
	if filepath.IsAbs(raw) {
		return raw, nil
	}
	return filepath.Join(repo, raw), nil
}

func (g GitCLI) ResolveRemote(ctx context.Context, repo, remote string) (RemoteEndpoint, error) {
	if strings.TrimSpace(remote) == "" {
		return RemoteEndpoint{}, fmt.Errorf("%w: empty remote", ErrRemoteUnreachable)
	}
	if err := g.isGitRepo(ctx, repo); err != nil {
		return RemoteEndpoint{}, err
	}

	rawTarget := remote
	fetchOut, fetchErr, fetchCode, err := runGit(ctx, repo, nil, "remote", "get-url", "--all", "--", remote)
	if err == nil {
		pushOut, pushErr, _, pErr := runGit(ctx, repo, nil, "remote", "get-url", "--push", "--all", "--", remote)
		if pErr != nil {
			return RemoteEndpoint{}, fmt.Errorf("inspect remote %q push URL: %s", remote, strings.TrimSpace(pushErr))
		}
		fetchURLs := splitNonEmptyLines(fetchOut)
		pushURLs := splitNonEmptyLines(pushOut)
		if len(fetchURLs) != 1 || len(pushURLs) != 1 || fetchURLs[0] != pushURLs[0] {
			return RemoteEndpoint{}, fmt.Errorf("%w: remote %q fetch=%v push=%v", ErrSplitRemote, remote, fetchURLs, pushURLs)
		}
		rawTarget = fetchURLs[0]
	} else if fetchCode != 2 {
		return RemoteEndpoint{}, fmt.Errorf("inspect remote %q: %s", remote, strings.TrimSpace(fetchErr))
	}

	localPath, err := parseLocalRemotePath(repo, rawTarget)
	if err != nil {
		return RemoteEndpoint{}, err
	}
	if _, err := os.Stat(localPath); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return RemoteEndpoint{}, fmt.Errorf("%w: %s", ErrRemoteUnreachable, localPath)
		}
		return RemoteEndpoint{}, fmt.Errorf("%w: stat %s: %v", ErrRemoteUnreachable, localPath, err)
	}

	// Resolve exact git directory WITHOUT parent-directory discovery (-C walkup)
	// and require an exact local bare repository.
	resolvedOut, stderr, _, err := execGit(ctx, nil, "--no-replace-objects", "rev-parse", "--resolve-git-dir", localPath)
	if err != nil {
		return RemoteEndpoint{}, fmt.Errorf("%w: %s is not a git directory: %s", ErrRemoteUnreachable, localPath, strings.TrimSpace(stderr))
	}
	absGitDir := strings.TrimSpace(resolvedOut)
	if !filepath.IsAbs(absGitDir) {
		absGitDir, err = filepath.Abs(absGitDir)
		if err != nil {
			return RemoteEndpoint{}, fmt.Errorf("%w: abs %s: %v", ErrRemoteUnreachable, absGitDir, err)
		}
	}
	bareOut, bareErr, _, err := runGitDir(ctx, absGitDir, nil, "rev-parse", "--is-bare-repository")
	if err != nil {
		return RemoteEndpoint{}, fmt.Errorf("%w: check bare %s: %s", ErrRemoteUnreachable, absGitDir, strings.TrimSpace(bareErr))
	}
	if strings.TrimSpace(bareOut) != "true" {
		return RemoteEndpoint{}, fmt.Errorf("%w: %s is not a bare repository", ErrRemoteUnreachable, localPath)
	}
	canonical, err := filepath.EvalSymlinks(absGitDir)
	if err != nil {
		return RemoteEndpoint{}, fmt.Errorf("%w: canonicalize %s: %v", ErrRemoteUnreachable, absGitDir, err)
	}
	if err := checkNoGraphOverridesInGitDir(ctx, canonical); err != nil {
		return RemoteEndpoint{}, err
	}
	return RemoteEndpoint{
		CanonicalID: canonical,
		GitDir:      canonical,
	}, nil
}

// parseRawCommitParents extracts parent OIDs directly from raw `git cat-file
// commit <oid>` headers, ignoring grafts and replace refs.
func parseRawCommitParents(raw string) ([]string, error) {
	var parents []string
	for _, line := range strings.Split(raw, "\n") {
		if line == "" {
			break // end of commit header block
		}
		if rest, ok := strings.CutPrefix(line, "parent "); ok {
			oid, err := validateOID(strings.TrimSpace(rest))
			if err != nil {
				return nil, err
			}
			parents = append(parents, oid)
		}
	}
	return parents, nil
}

func (g GitCLI) CommitParents(ctx context.Context, repo, oid string) ([]string, bool, error) {
	norm, err := validateOID(oid)
	if err != nil {
		return nil, false, err
	}
	if err := checkNoGraphOverridesInRepo(ctx, repo); err != nil {
		return nil, false, err
	}
	stdout, _, _, err := runGit(ctx, repo, nil, "cat-file", "-t", norm)
	if err != nil {
		if repoErr := g.isGitRepo(ctx, repo); repoErr != nil {
			return nil, false, repoErr
		}
		return nil, false, nil
	}
	if strings.TrimSpace(stdout) != "commit" {
		return nil, false, nil
	}
	rawCommit, rawErr, _, err := runGit(ctx, repo, nil, "cat-file", "commit", norm)
	if err != nil {
		return nil, false, fmt.Errorf("read raw commit %s: %s", norm, strings.TrimSpace(rawErr))
	}
	parents, err := parseRawCommitParents(rawCommit)
	if err != nil {
		return nil, false, fmt.Errorf("parse raw parents of %s: %w", norm, err)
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

func commitExistsInGitDir(ctx context.Context, gitDir, oid string) (bool, error) {
	norm, err := validateOID(oid)
	if err != nil {
		return false, err
	}
	stdout, _, _, err := runGitDir(ctx, gitDir, nil, "cat-file", "-t", norm)
	if err != nil {
		_, checkErr, _, repoErr := runGitDir(ctx, gitDir, nil, "rev-parse", "--git-dir")
		if repoErr != nil {
			return false, fmt.Errorf("%w: %s: %s", ErrRemoteUnreachable, gitDir, strings.TrimSpace(checkErr))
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
	if err := checkNoGraphOverridesInRepo(ctx, repo); err != nil {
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

func (GitCLI) RemoteIsAncestor(ctx context.Context, endpoint RemoteEndpoint, ancestor, descendant string) (bool, error) {
	if strings.TrimSpace(endpoint.GitDir) == "" {
		return false, fmt.Errorf("%w: empty remote git dir", ErrRemoteUnreachable)
	}
	anc, err := validateOID(ancestor)
	if err != nil {
		return false, err
	}
	desc, err := validateOID(descendant)
	if err != nil {
		return false, err
	}
	if err := checkNoGraphOverridesInGitDir(ctx, endpoint.GitDir); err != nil {
		return false, err
	}
	ancOK, err := commitExistsInGitDir(ctx, endpoint.GitDir, anc)
	if err != nil {
		return false, err
	}
	if !ancOK {
		return false, nil
	}
	descOK, err := commitExistsInGitDir(ctx, endpoint.GitDir, desc)
	if err != nil {
		return false, err
	}
	if !descOK {
		return false, nil
	}
	_, stderr, code, err := runGitDir(ctx, endpoint.GitDir, nil, "merge-base", "--is-ancestor", anc, desc)
	if err == nil {
		return true, nil
	}
	if code == 1 {
		return false, nil
	}
	return false, fmt.Errorf("remote merge-base --is-ancestor %s %s: %s", anc, desc, strings.TrimSpace(stderr))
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
	if strings.TrimSpace(stdout) == "" {
		return nil, fmt.Errorf("unexpected empty cat-file --batch-check output for %d commits", len(unique))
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
	if err := checkNoGraphOverridesInRepo(ctx, repo); err != nil {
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

func checkNotSymref(ctx context.Context, gitDir, ref string) error {
	if err := validateFullRef(ref); err != nil {
		return err
	}
	stdout, stderr, code, err := runGitDir(ctx, gitDir, nil, "symbolic-ref", "-q", ref)
	if err == nil {
		return fmt.Errorf("%w: %s -> %s", ErrSymbolicRef, ref, strings.TrimSpace(stdout))
	}
	if code == 1 {
		return nil
	}
	return fmt.Errorf("%w: inspect symbolic-ref %s: %s", ErrRemoteUnreachable, ref, strings.TrimSpace(stderr))
}

func (GitCLI) RemoteRefs(ctx context.Context, _ string, endpoint RemoteEndpoint, refs ...string) (map[string]string, error) {
	if strings.TrimSpace(endpoint.GitDir) == "" {
		return nil, fmt.Errorf("%w: empty remote git dir", ErrRemoteUnreachable)
	}
	want := make(map[string]struct{}, len(refs))
	query := make([]string, 0, len(refs))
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
		query = append(query, r)
	}
	for _, r := range query {
		if err := checkNotSymref(ctx, endpoint.GitDir, r); err != nil {
			return nil, err
		}
	}
	if len(query) == 0 {
		return map[string]string{}, nil
	}
	args := make([]string, 0, len(query)+2)
	args = append(args, "for-each-ref", "--format=%(refname)\t%(objectname)\t%(symref)")
	args = append(args, query...)
	stdout, stderr, _, err := runGitDir(ctx, endpoint.GitDir, nil, args...)
	if err != nil {
		return nil, fmt.Errorf("%w: for-each-ref %s: %s", ErrRemoteUnreachable, endpoint.GitDir, strings.TrimSpace(stderr))
	}
	found := make(map[string]string, len(want))
	for _, line := range strings.Split(stdout, "\n") {
		if line == "" {
			continue
		}
		parts := strings.Split(line, "\t")
		if len(parts) < 2 {
			continue
		}
		refName := parts[0]
		if _, wanted := want[refName]; !wanted {
			continue
		}
		if len(parts) >= 3 && strings.TrimSpace(parts[2]) != "" {
			return nil, fmt.Errorf("%w: %s -> %s", ErrSymbolicRef, refName, strings.TrimSpace(parts[2]))
		}
		oid, err := validateOID(strings.TrimSpace(parts[1]))
		if err != nil {
			return nil, fmt.Errorf("remote ref %s: %w", refName, err)
		}
		found[refName] = oid
	}
	return found, nil
}

func objectFormatForRepo(ctx context.Context, repo string) (string, error) {
	out, stderr, _, err := runGit(ctx, repo, nil, "rev-parse", "--show-object-format")
	if err != nil {
		return "", fmt.Errorf("detect object format for %s: %s", repo, strings.TrimSpace(stderr))
	}
	return strings.TrimSpace(out), nil
}

func objectFormatForGitDir(ctx context.Context, gitDir string) (string, error) {
	out, stderr, _, err := runGitDir(ctx, gitDir, nil, "rev-parse", "--show-object-format")
	if err != nil {
		return "", fmt.Errorf("%w: detect object format for %s: %s", ErrRemoteUnreachable, gitDir, strings.TrimSpace(stderr))
	}
	return strings.TrimSpace(out), nil
}

func expectedOIDLength(objectFormat string) (int, error) {
	switch objectFormat {
	case "sha1":
		return 40, nil
	case "sha256":
		return 64, nil
	default:
		return 0, fmt.Errorf("unsupported git object format %q", objectFormat)
	}
}

// buildUpdateRefArgs constructs the git update-ref --stdin transaction command
// line (zero force flags, replace objects disabled).
func buildUpdateRefArgs(gitDir string) ([]string, error) {
	if strings.TrimSpace(gitDir) == "" {
		return nil, fmt.Errorf("%w: empty remote git dir", ErrRemoteUnreachable)
	}
	return []string{
		"--no-replace-objects",
		"--git-dir", gitDir,
		"update-ref", "--stdin",
	}, nil
}

func allRemoteCommitOIDs(ctx context.Context, gitDir string) ([]string, error) {
	stdout, stderr, _, err := runGitDir(ctx, gitDir, nil, "for-each-ref", "--format=%(objectname)")
	if err != nil {
		return nil, fmt.Errorf("%w: list remote refs %s: %s", ErrRemoteUnreachable, gitDir, strings.TrimSpace(stderr))
	}
	var oids []string
	for _, line := range strings.Split(stdout, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if oid, err := validateOID(line); err == nil {
			oids = append(oids, oid)
		}
	}
	return oids, nil
}

// Push transfers objects from req.Repo into req.Endpoint and commits a single
// atomic, no-deref `git update-ref --stdin` transaction that:
//  1. verifies object-format compatibility (SHA-1 or SHA-256) and no graph overrides;
//  2. enforces fast-forward against req.ExpectedOld before touching the bare repo;
//  3. prepares exclusive ref locks on req.Ref (with ExpectedOld CAS) and every
//     predicate in req.VerifyRefs (e.g. remote base for preexisting exclusion);
//  4. checks that req.Ref and all verified refs are direct (non-symbolic) refs
//     WHILE those exclusive locks are held, aborting if any is symbolic;
//  5. commits atomically without force.
func (g GitCLI) Push(ctx context.Context, req PushRequest) error {
	commit, err := validateOID(req.Commit)
	if err != nil {
		return err
	}
	if err := validateFullRef(req.Ref); err != nil {
		return err
	}
	expectedOld := ""
	if req.ExpectedOld != "" {
		expectedOld, err = validateOID(req.ExpectedOld)
		if err != nil {
			return err
		}
	}
	if err := checkNoGraphOverridesInRepo(ctx, req.Repo); err != nil {
		return err
	}
	if err := checkNoGraphOverridesInGitDir(ctx, req.Endpoint.GitDir); err != nil {
		return err
	}

	// Enforce matching object format (SHA-1 vs SHA-256) before transferring objects.
	srcFmt, err := objectFormatForRepo(ctx, req.Repo)
	if err != nil {
		return err
	}
	dstFmt, err := objectFormatForGitDir(ctx, req.Endpoint.GitDir)
	if err != nil {
		return err
	}
	if srcFmt != dstFmt {
		return fmt.Errorf("object format mismatch: repo is %s, remote is %s", srcFmt, dstFmt)
	}
	oidLen, err := expectedOIDLength(dstFmt)
	if err != nil {
		return err
	}
	if len(commit) != oidLen {
		return fmt.Errorf("commit OID %s length %d does not match %s (%d)", commit, len(commit), dstFmt, oidLen)
	}
	if expectedOld != "" && len(expectedOld) != oidLen {
		return fmt.Errorf("expected old OID %s length %d does not match %s (%d)", expectedOld, len(expectedOld), dstFmt, oidLen)
	}

	// Defense-in-depth: never allow a non-fast-forward transition even if Push is
	// called directly.
	if expectedOld != "" && expectedOld != commit {
		ok, err := g.IsAncestor(ctx, req.Repo, expectedOld, commit)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("non-fast-forward update refused: %s is not an ancestor of %s", expectedOld, commit)
		}
	}

	// Validate and sort any extra verify-only predicates (e.g., base ref).
	verifyNames := make([]string, 0, len(req.VerifyRefs))
	verifyClean := make(map[string]string, len(req.VerifyRefs))
	for ref, oid := range req.VerifyRefs {
		if ref == "" || ref == req.Ref {
			continue
		}
		if err := validateFullRef(ref); err != nil {
			return err
		}
		normOID, err := validateOID(oid)
		if err != nil {
			return err
		}
		if len(normOID) != oidLen {
			return fmt.Errorf("verify ref %s OID %s length does not match %s", ref, normOID, dstFmt)
		}
		verifyNames = append(verifyNames, ref)
		verifyClean[ref] = normOID
	}
	slices.Sort(verifyNames)

	// Fast pre-check before transferring objects into the bare repo.
	if err := checkNotSymref(ctx, req.Endpoint.GitDir, req.Ref); err != nil {
		return err
	}
	for _, ref := range verifyNames {
		if err := checkNotSymref(ctx, req.Endpoint.GitDir, ref); err != nil {
			return err
		}
	}

	// Transfer commit + reachable objects to the bare repository without
	// modifying any refs yet.
	remoteOIDs, err := allRemoteCommitOIDs(ctx, req.Endpoint.GitDir)
	if err != nil {
		return err
	}
	validHaves, err := g.filterExistingCommits(ctx, req.Repo, remoteOIDs)
	if err != nil {
		return err
	}
	var packIn bytes.Buffer
	packIn.WriteString(commit)
	packIn.WriteByte('\n')
	for _, h := range validHaves {
		packIn.WriteByte('^')
		packIn.WriteString(h)
		packIn.WriteByte('\n')
	}
	packCmd := exec.CommandContext(ctx, "git", "--no-replace-objects", "-C", req.Repo, "pack-objects", "--stdout", "--revs", "--quiet")
	packCmd.Env = gitCleanEnv()
	packCmd.Stdin = &packIn
	var packOut, packErr bytes.Buffer
	packCmd.Stdout = &packOut
	packCmd.Stderr = &packErr
	if err := packCmd.Run(); err != nil {
		return fmt.Errorf("pack-objects for %s: %v (%s)", commit, err, strings.TrimSpace(packErr.String()))
	}
	if _, idxErr, _, err := runGitDir(ctx, req.Endpoint.GitDir, packOut.Bytes(), "index-pack", "--stdin"); err != nil {
		return fmt.Errorf("index-pack into %s: %v (%s)", req.Endpoint.GitDir, err, strings.TrimSpace(idxErr))
	}

	// Execute one atomic no-deref ref transaction:
	//   start -> option no-deref -> verify predicates -> update target -> prepare
	// While `prepare` holds exclusive locks on every involved ref, verify none
	// of them is a symbolic ref, then commit (or abort cleanly with zero writes).
	return commitAtomicRefUpdate(ctx, req.Endpoint.GitDir, req.Ref, commit, expectedOld, oidLen, verifyNames, verifyClean)
}

func commitAtomicRefUpdate(
	ctx context.Context,
	gitDir, ref, commit, expectedOld string,
	oidLen int,
	verifyNames []string,
	verifyClean map[string]string,
) error {
	txArgs, err := buildUpdateRefArgs(gitDir)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "git", txArgs...)
	cmd.Env = gitCleanEnv()
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("update-ref stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("update-ref stdout pipe: %w", err)
	}
	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start update-ref %s: %w", gitDir, err)
	}

	br := bufio.NewReader(stdout)
	oldWire := expectedOld
	if oldWire == "" {
		oldWire = strings.Repeat("0", oidLen)
	}

	var txBuf strings.Builder
	txBuf.WriteString("start\n")
	txBuf.WriteString("option no-deref\n")
	for _, vRef := range verifyNames {
		fmt.Fprintf(&txBuf, "verify %s %s\n", vRef, verifyClean[vRef])
	}
	fmt.Fprintf(&txBuf, "update %s %s %s\n", ref, commit, oldWire)
	txBuf.WriteString("prepare\n")

	if _, wErr := io.WriteString(stdin, txBuf.String()); wErr != nil {
		_ = stdin.Close()
		_, _ = io.Copy(io.Discard, br)
		_ = cmd.Wait()
		return classifyUpdateRefError(ref, stderrBuf.String(), wErr)
	}

	startLine, rErr := br.ReadString('\n')
	if rErr != nil || strings.TrimSpace(startLine) != "start: ok" {
		_ = stdin.Close()
		_, _ = io.Copy(io.Discard, br)
		waitErr := cmd.Wait()
		return classifyUpdateRefError(ref, stderrBuf.String(), firstErr(rErr, waitErr))
	}

	prepLine, rErr := br.ReadString('\n')
	if rErr != nil || strings.TrimSpace(prepLine) != "prepare: ok" {
		_ = stdin.Close()
		_, _ = io.Copy(io.Discard, br)
		waitErr := cmd.Wait()
		return classifyUpdateRefError(ref, stderrBuf.String(), firstErr(rErr, waitErr))
	}

	abortTx := func(cause error) error {
		_, _ = io.WriteString(stdin, "abort\n")
		_ = stdin.Close()
		_, _ = io.Copy(io.Discard, br)
		_ = cmd.Wait()
		return cause
	}

	// Exclusive locks are now held on ref and every verified ref: re-check
	// direct ref identity before committing so no concurrent symref flip can
	// slip between check and commit.
	if err := checkNotSymref(ctx, gitDir, ref); err != nil {
		return abortTx(err)
	}
	for _, vRef := range verifyNames {
		if err := checkNotSymref(ctx, gitDir, vRef); err != nil {
			return abortTx(err)
		}
	}

	if _, wErr := io.WriteString(stdin, "commit\n"); wErr != nil {
		_ = stdin.Close()
		_, _ = io.Copy(io.Discard, br)
		_ = cmd.Wait()
		return fmt.Errorf("commit update-ref %s: %w (stderr: %s)", ref, wErr, strings.TrimSpace(stderrBuf.String()))
	}
	_ = stdin.Close()
	commitLine, cErr := br.ReadString('\n')
	_, _ = io.Copy(io.Discard, br)
	waitErr := cmd.Wait()
	if cErr != nil || waitErr != nil || strings.TrimSpace(commitLine) != "commit: ok" {
		return fmt.Errorf("commit update-ref %s failed: line=%q err=%v (stderr: %s)", ref, strings.TrimSpace(commitLine), firstErr(cErr, waitErr), strings.TrimSpace(stderrBuf.String()))
	}
	return nil
}

func firstErr(a, b error) error {
	if a != nil {
		return a
	}
	return b
}

func classifyUpdateRefError(ref, stderr string, cause error) error {
	msg := strings.TrimSpace(stderr)
	lower := strings.ToLower(msg)
	switch {
	case strings.Contains(lower, "via symref"):
		return fmt.Errorf("%w: %s", ErrSymbolicRef, msg)
	case strings.Contains(lower, "but expected "),
		strings.Contains(lower, "reference already exists"),
		strings.Contains(lower, "does not exist"):
		return fmt.Errorf("%w: %s", ErrCASMismatch, msg)
	default:
		if msg != "" {
			return fmt.Errorf("update-ref %s: %s", ref, msg)
		}
		return fmt.Errorf("update-ref %s: %w", ref, cause)
	}
}
