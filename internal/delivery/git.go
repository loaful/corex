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
	"strconv"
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
	// bare/direct-repo transport that can enforce atomic non-force CAS and
	// direct-ref verification.
	ErrUnsupportedTransport = errors.New("remote transport does not support local atomic CAS and direct-ref checks")

	// ErrRemoteUnreachable indicates the target remote repository does not
	// exist or cannot be opened.
	ErrRemoteUnreachable = errors.New("remote repository unreachable")

	// ErrCASMismatch indicates the remote ref's current value did not match
	// ExpectedOld at update time.
	ErrCASMismatch = errors.New("remote ref changed from expected old value")
)

// RemoteEndpoint identifies one canonical local git repository used for both
// observation and publication.
type RemoteEndpoint struct {
	CanonicalID string
	GitDir      string
}

// PushRequest carries the exact verified parameters of one atomic, non-force
// ref update.
type PushRequest struct {
	Repo        string
	Endpoint    RemoteEndpoint
	Commit      string
	Ref         string
	ExpectedOld string
}

// Git is the narrow git inspection and transport boundary used by Publisher.
type Git interface {
	// ResolveRemote resolves remote in the context of repo to one canonical
	// endpoint used for both observation and publication.
	ResolveRemote(ctx context.Context, repo, remote string) (RemoteEndpoint, error)

	// CommitParents verifies oid resolves to a commit object in repo (ignoring
	// git replace refs) and returns its parent OIDs in parent order.
	CommitParents(ctx context.Context, repo, oid string) (parents []string, exists bool, err error)

	// IsAncestor reports whether ancestor is an ancestor of descendant in repo
	// (ignoring git replace refs). Returns false, nil if either commit is not
	// present locally in a valid repo.
	IsAncestor(ctx context.Context, repo, ancestor, descendant string) (bool, error)

	// RemoteIsAncestor reports whether ancestor is an ancestor of descendant in
	// endpoint's own object graph (ignoring git replace refs). Returns false,
	// nil when either commit is absent from the remote repository.
	RemoteIsAncestor(ctx context.Context, endpoint RemoteEndpoint, ancestor, descendant string) (bool, error)

	// OutgoingCommits returns every commit reachable from reviewed (following
	// all parents, ignoring git replace refs) and not reachable from any commit
	// in excludes that exists locally in repo.
	OutgoingCommits(ctx context.Context, repo, reviewed string, excludes []string) ([]string, error)

	// RemoteRefs queries endpoint for the exact direct ref values of refs.
	// Missing refs are omitted; symbolic refs return ErrSymbolicRef.
	RemoteRefs(ctx context.Context, repo string, endpoint RemoteEndpoint, refs ...string) (map[string]string, error)

	// Push atomically updates req.Ref on req.Endpoint from req.ExpectedOld to
	// req.Commit without force (rejecting non-fast-forward updates and deletes).
	Push(ctx context.Context, req PushRequest) error
}

// GitCLI implements Git against the local git binary with replace refs
// disabled and atomic receive-pack CAS for local repositories.
type GitCLI struct{}

// gitCleanEnv strips outer Git repository/protocol override variables so every
// invocation targets only the explicit repository and never applies replace
// refs or prompts interactively.
func gitCleanEnv() []string {
	strip := map[string]bool{
		"GIT_DIR":                          true,
		"GIT_WORK_TREE":                    true,
		"GIT_INDEX_FILE":                   true,
		"GIT_OBJECT_DIRECTORY":             true,
		"GIT_ALTERNATE_OBJECT_DIRECTORIES": true,
		"GIT_COMMON_DIR":                   true,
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
	gitDirOut, stderr, _, err := runGit(ctx, localPath, nil, "rev-parse", "--path-format=absolute", "--git-dir")
	if err != nil {
		return RemoteEndpoint{}, fmt.Errorf("%w: %s: %s", ErrRemoteUnreachable, localPath, strings.TrimSpace(stderr))
	}
	absGitDir := strings.TrimSpace(gitDirOut)
	canonical, err := filepath.EvalSymlinks(absGitDir)
	if err != nil {
		return RemoteEndpoint{}, fmt.Errorf("%w: canonicalize %s: %v", ErrRemoteUnreachable, absGitDir, err)
	}
	return RemoteEndpoint{
		CanonicalID: canonical,
		GitDir:      canonical,
	}, nil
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

// buildReceivePackArgs builds the non-force, non-delete git receive-pack
// command line for atomic CAS delivery into a local repository.
func buildReceivePackArgs(gitDir string) ([]string, error) {
	if strings.TrimSpace(gitDir) == "" {
		return nil, fmt.Errorf("%w: empty remote git dir", ErrRemoteUnreachable)
	}
	return []string{
		"--no-replace-objects",
		"-c", "receive.denyNonFastForwards=true",
		"-c", "receive.denyDeletes=true",
		"receive-pack",
		gitDir,
	}, nil
}

func formatPktLine(payload []byte) []byte {
	hdr := fmt.Sprintf("%04x", len(payload)+4)
	out := make([]byte, 4+len(payload))
	copy(out[:4], hdr)
	copy(out[4:], payload)
	return out
}

func readPktLine(r *bufio.Reader) (payload []byte, flush bool, err error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, false, err
	}
	if string(hdr[:]) == "0000" {
		return nil, true, nil
	}
	n, err := strconv.ParseInt(string(hdr[:]), 16, 32)
	if err != nil || n < 4 || n > 65520 {
		return nil, false, fmt.Errorf("invalid pkt-line header %q", string(hdr[:]))
	}
	buf := make([]byte, n-4)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, false, err
	}
	return buf, false, nil
}

// Push atomically updates req.Ref on req.Endpoint from req.ExpectedOld to
// req.Commit via git receive-pack with receive.denyNonFastForwards=true and
// receive.denyDeletes=true. ExpectedOld is bound directly into the receive-pack
// ref transaction so concurrent base movement (even to an ancestor of req.Commit)
// is rejected atomically without using any force flag.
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
	if err := checkNotSymref(ctx, req.Endpoint.GitDir, req.Ref); err != nil {
		return err
	}
	rpArgs, err := buildReceivePackArgs(req.Endpoint.GitDir)
	if err != nil {
		return err
	}

	cmd := exec.CommandContext(ctx, "git", rpArgs...)
	cmd.Env = gitCleanEnv()
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("receive-pack stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("receive-pack stdout pipe: %w", err)
	}
	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start receive-pack %s: %w", req.Endpoint.GitDir, err)
	}

	abortAndWait := func(cause error) error {
		_, _ = stdin.Write([]byte("0000"))
		_ = stdin.Close()
		_, _ = io.Copy(io.Discard, stdout)
		_ = cmd.Wait()
		return cause
	}

	br := bufio.NewReader(stdout)
	advertised := make(map[string]string)
	var haveOIDs []string
	hasReportStatus := false
	firstLine := true
	for {
		line, flush, err := readPktLine(br)
		if err != nil {
			return abortAndWait(fmt.Errorf("read receive-pack advertisement: %w (stderr: %s)", err, strings.TrimSpace(stderrBuf.String())))
		}
		if flush {
			break
		}
		raw := string(line)
		if firstLine {
			firstLine = false
			head, caps, hasNul := strings.Cut(raw, "\x00")
			if hasNul {
				for _, c := range strings.Fields(caps) {
					if c == "report-status" {
						hasReportStatus = true
					}
				}
			}
			raw = head
		}
		raw = strings.TrimRight(raw, "\r\n")
		oidStr, refName, ok := strings.Cut(raw, " ")
		if !ok {
			continue
		}
		if refName == "capabilities^{}" {
			continue
		}
		if normOID, oErr := validateOID(oidStr); oErr == nil {
			advertised[refName] = normOID
			haveOIDs = append(haveOIDs, normOID)
		}
	}
	if !hasReportStatus {
		return abortAndWait(errors.New("receive-pack did not advertise report-status capability"))
	}
	if advertised[req.Ref] != expectedOld {
		return abortAndWait(fmt.Errorf("%w: %s is at %q, expected %q", ErrCASMismatch, req.Ref, advertised[req.Ref], expectedOld))
	}
	if err := checkNotSymref(ctx, req.Endpoint.GitDir, req.Ref); err != nil {
		return abortAndWait(err)
	}

	validHaves, err := g.filterExistingCommits(ctx, req.Repo, haveOIDs)
	if err != nil {
		return abortAndWait(err)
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
		return abortAndWait(fmt.Errorf("pack-objects for %s: %v (%s)", commit, err, strings.TrimSpace(packErr.String())))
	}

	oldWire := expectedOld
	if oldWire == "" {
		oldWire = strings.Repeat("0", len(commit))
	}
	cmdLine := fmt.Sprintf("%s %s %s\x00report-status\n", oldWire, commit, req.Ref)
	_, writeErr := stdin.Write(formatPktLine([]byte(cmdLine)))
	if writeErr == nil {
		_, writeErr = stdin.Write([]byte("0000"))
	}
	if writeErr == nil {
		_, writeErr = stdin.Write(packOut.Bytes())
	}
	closeErr := stdin.Close()

	var statusLines []string
	for {
		line, flush, rErr := readPktLine(br)
		if errors.Is(rErr, io.EOF) || flush {
			break
		}
		if rErr != nil {
			_ = cmd.Wait()
			return fmt.Errorf("read receive-pack status: %w (stderr: %s)", rErr, strings.TrimSpace(stderrBuf.String()))
		}
		statusLines = append(statusLines, strings.TrimRight(string(line), "\r\n"))
	}
	waitErr := cmd.Wait()

	unpackOK := false
	refOK := false
	var ngReason string
	for _, sl := range statusLines {
		switch {
		case sl == "unpack ok":
			unpackOK = true
		case strings.HasPrefix(sl, "unpack "):
			return fmt.Errorf("receive-pack unpack failed: %s", sl)
		case sl == "ok "+req.Ref:
			refOK = true
		case strings.HasPrefix(sl, "ng "+req.Ref+" "):
			ngReason = strings.TrimPrefix(sl, "ng "+req.Ref+" ")
		}
	}
	if ngReason != "" {
		if strings.Contains(ngReason, "incorrect old value") || strings.Contains(ngReason, "lock ref failed") {
			return fmt.Errorf("%w: receive-pack rejected %s: %s", ErrCASMismatch, req.Ref, ngReason)
		}
		return fmt.Errorf("receive-pack rejected %s: %s", req.Ref, ngReason)
	}
	if writeErr != nil {
		return fmt.Errorf("write receive-pack stream: %w (stderr: %s)", writeErr, strings.TrimSpace(stderrBuf.String()))
	}
	if closeErr != nil {
		return fmt.Errorf("close receive-pack stdin: %w", closeErr)
	}
	if waitErr != nil {
		return fmt.Errorf("receive-pack exited with error: %w (stderr: %s)", waitErr, strings.TrimSpace(stderrBuf.String()))
	}
	if !unpackOK || !refOK {
		return fmt.Errorf("receive-pack missing ok status for %s (lines=%v, stderr=%s)", req.Ref, statusLines, strings.TrimSpace(stderrBuf.String()))
	}
	return nil
}
