package install

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Codex asks the user to review every hook it has not approved before a
// session starts ("Hooks need review"), and runs none of them until they
// answer in /hooks. Which hooks those are depends on every source Codex
// loads for the session's directory: the user's hooks.json and config.toml,
// a trusted project's .codex layer, each enabled plugin (approved by the
// content hash of its whole hooks file, so a plugin upgrade asks again),
// managed and cloud requirements. Codex keys, hashes and stores each
// approval by rules that change between its releases, so corex does not
// port them: it asks the installed Codex, whose app-server lists every hook
// a session in a directory loads with its trust status (hooks/list). Nothing
// here writes an approval, since approving a hook is the user's call.

// CodexHookReview is one hook that would stop a new Codex session on its
// review screen.
type CodexHookReview struct {
	Key    string `json:"key"`              // the key Codex approves it under
	Status string `json:"status"`           // HookUntrusted or HookModified
	Source string `json:"source,omitempty"` // where Codex loaded it: user, project, plugin, ...
	Plugin string `json:"plugin,omitempty"` // the plugin that declares it, if one does
	File   string `json:"file,omitempty"`   // the file that declares it
}

// Why a hook needs review, as Codex's hooks/list names it. Codex counts both
// on its review screen whether the hook is enabled or not; a managed hook
// ("managed") and an approved one ("trusted") ask nothing.
const (
	HookUntrusted = "untrusted" // never approved
	HookModified  = "modified"  // changed since it was approved
)

// CodexHookProbe asks one Codex executable which hooks need review.
type CodexHookProbe struct {
	// Bin is the codex executable; "" when Codex is not installed.
	Bin string
	// Env is the environment Codex runs in: HOME and CODEX_HOME decide
	// whose approvals it reads, as they do for a session. nil inherits
	// corex's own.
	Env []string
	// Timeout bounds the whole exchange; 0 is codexProbeTimeout.
	Timeout time.Duration
}

// codexProbeTimeout is how long Codex gets to start and list its hooks
// (well under a second on a warm machine).
const codexProbeTimeout = 20 * time.Second

// ErrNoCodex is a probe without a Codex to ask.
var ErrNoCodex = errors.New("codex is not on PATH, so corex cannot ask it which hooks need review")

// NeedingReview lists the hooks a new Codex session started in dir would
// ask the user to review, as the installed Codex itself reports them. A
// Codex that cannot be asked, that reports a hook source it failed to read,
// or whose answer does not say, hook by hook, whether dir's hooks are
// approved, is an error: which hooks it would ask about is then unknown,
// which is never "all approved".
func (p CodexHookProbe) NeedingReview(ctx context.Context, dir string) ([]CodexHookReview, error) {
	if p.Bin == "" {
		return nil, ErrNoCodex
	}
	if p.Timeout <= 0 {
		p.Timeout = codexProbeTimeout
	}
	dir, err := physicalDir(dir)
	if err != nil {
		return nil, err
	}
	entries, err := p.list(ctx, dir)
	if err != nil {
		return nil, fmt.Errorf("ask %s which hooks need review (app-server hooks/list): %w", p.Bin, err)
	}
	out, err := codexReviews(entries, dir)
	if err != nil {
		return nil, fmt.Errorf("%s hooks/list for %s: %w", p.Bin, dir, err)
	}
	return out, nil
}

// physicalDir is the directory a process started in dir runs in. Codex
// reads a relative cwd against its own directory, and a project it cannot
// find loads no project hooks; and the OS follows a symlink before a ".."
// after it, which filepath.Abs, cleaning the path as text, does not.
func physicalDir(dir string) (string, error) {
	if !filepath.IsAbs(dir) {
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		dir = wd + string(filepath.Separator) + dir
	}
	return filepath.EvalSymlinks(dir)
}

// codexReviews reads the answer for dir: exactly one entry, for dir, every
// hook in it with a trust status Codex documents.
func codexReviews(entries []codexHooksEntry, dir string) ([]CodexHookReview, error) {
	if len(entries) != 1 {
		return nil, fmt.Errorf("%d entries in the answer, want the one for the directory asked about", len(entries))
	}
	e := entries[0]
	if !sameDir(e.Cwd, dir) {
		return nil, fmt.Errorf("the answer is for %q", e.Cwd)
	}
	if len(e.Errors) > 0 {
		var broken []string
		for _, x := range e.Errors {
			broken = append(broken, x.Path+": "+x.Message)
		}
		return nil, fmt.Errorf("codex could not read its hooks: %s", strings.Join(broken, "; "))
	}
	if e.Hooks == nil {
		return nil, errors.New("the answer lists no hooks field")
	}
	var out []CodexHookReview
	for _, h := range *e.Hooks {
		switch h.TrustStatus {
		case "trusted", "managed":
		case HookUntrusted, HookModified:
			out = append(out, CodexHookReview{Key: h.Key, Status: h.TrustStatus, Source: h.Source, Plugin: h.PluginID, File: h.SourcePath})
		default:
			return nil, fmt.Errorf("hook %q has trust status %q, which corex does not know", h.Key, h.TrustStatus)
		}
	}
	return out, nil
}

// sameDir reports whether Codex's cwd names dir, as given or physically.
func sameDir(cwd, dir string) bool {
	if cwd == dir {
		return true
	}
	a, err1 := filepath.EvalSymlinks(cwd)
	b, err2 := filepath.EvalSymlinks(dir)
	return err1 == nil && err2 == nil && a == b
}

// codexHooksEntry is one HooksListEntry of the app-server protocol, with the
// fields corex reads.
type codexHooksEntry struct {
	Cwd    string `json:"cwd"`
	Errors []struct {
		Path    string `json:"path"`
		Message string `json:"message"`
	} `json:"errors"`
	Hooks *[]struct {
		Key         string `json:"key"`
		TrustStatus string `json:"trustStatus"`
		Source      string `json:"source"`
		SourcePath  string `json:"sourcePath"`
		PluginID    string `json:"pluginId"`
	} `json:"hooks"`
}

type rpcMessage struct {
	ID     *int            `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// list runs `codex app-server` over stdio, initializes it, and returns its
// hooks/list answer for dir. Closing its stdin ends the server; it is
// killed if it does not answer within p.Timeout.
func (p CodexHookProbe) list(ctx context.Context, dir string) ([]codexHooksEntry, error) {
	ctx, cancel := context.WithTimeout(ctx, p.Timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, p.Bin, "app-server")
	cmd.Dir = dir
	cmd.Env = p.Env
	cmd.WaitDelay = time.Second
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	entries, err := codexHooksExchange(stdin, bufio.NewReader(stdout), dir)
	_ = stdin.Close()
	waitErr := cmd.Wait()
	if err == nil {
		return entries, nil
	}
	if ctx.Err() != nil {
		err = fmt.Errorf("no answer within %s", p.Timeout)
	} else if waitErr != nil && !errors.Is(err, errRPC) {
		err = fmt.Errorf("%w (%v)", err, waitErr)
	}
	if tail := lastLine(stderr.String()); tail != "" {
		err = fmt.Errorf("%w; codex: %s", err, tail)
	}
	return nil, err
}

// errRPC marks an error Codex answered with, such as an unknown method on a
// Codex too old to list hooks.
var errRPC = errors.New("codex refused")

func codexHooksExchange(w io.Writer, r *bufio.Reader, dir string) ([]codexHooksEntry, error) {
	send := func(m map[string]any) error {
		b, err := json.Marshal(m)
		if err != nil {
			return err
		}
		_, err = w.Write(append(b, '\n'))
		return err
	}
	if err := send(map[string]any{"id": 1, "method": "initialize", "params": map[string]any{"clientInfo": map[string]any{"name": "corex", "version": "0"}}}); err != nil {
		return nil, err
	}
	if _, err := codexAnswer(r, 1); err != nil {
		return nil, fmt.Errorf("initialize: %w", err)
	}
	if err := send(map[string]any{"method": "initialized"}); err != nil {
		return nil, err
	}
	if err := send(map[string]any{"id": 2, "method": "hooks/list", "params": map[string]any{"cwds": []string{dir}}}); err != nil {
		return nil, err
	}
	raw, err := codexAnswer(r, 2)
	if err != nil {
		return nil, fmt.Errorf("hooks/list: %w", err)
	}
	var res struct {
		Data *[]codexHooksEntry `json:"data"`
	}
	if err := json.Unmarshal(raw, &res); err != nil || res.Data == nil {
		return nil, fmt.Errorf("hooks/list: unexpected answer %.200s", raw)
	}
	return *res.Data, nil
}

// codexAnswer reads messages until the response to id, skipping
// notifications and server requests.
func codexAnswer(r *bufio.Reader, id int) (json.RawMessage, error) {
	for {
		line, err := r.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			var m rpcMessage
			if json.Unmarshal(line, &m) == nil && m.ID != nil && *m.ID == id && (m.Result != nil || m.Error != nil) {
				if m.Error != nil {
					return nil, fmt.Errorf("%w: %s (code %d)", errRPC, m.Error.Message, m.Error.Code)
				}
				return m.Result, nil
			}
		}
		if err != nil {
			return nil, fmt.Errorf("codex app-server ended before answering: %w", err)
		}
	}
}

// lastLine is the last line Codex logged, without its terminal colors.
func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(ansi.ReplaceAllString(s, "")), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

var ansi = regexp.MustCompile(`\x1b\[[0-9;]*[A-Za-z]`)
