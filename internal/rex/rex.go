// Package rex is a thin client over the rex CLI. The CLI is Rex's documented,
// versioned automation surface (`rex api` is derived from the same server
// API), so the adapter talks to it rather than to the server socket.
package rex

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

var (
	// ErrNotFound: the target does not exist (rex exit status 3).
	ErrNotFound = errors.New("rex target not found")
	// ErrUnreachable: the server could not be reached (rex exit status 4).
	ErrUnreachable = errors.New("rex server unreachable")
	// ErrNoBinary: no rex binary could be found.
	ErrNoBinary = errors.New("rex not found")
)

// Client runs rex against one server.
type Client struct {
	Bin    string
	Server string // REX_SERVER-style address; "" uses rex's default
}

// ResolveBin finds the rex binary. Rex installs it under a versioned
// directory that an upgrade replaces, so the path is looked up on every run
// and never stored: $COREX_REX, then PATH, then the newest bundled server.
func ResolveBin() (string, error) {
	if p := os.Getenv("COREX_REX"); p != "" {
		return p, nil
	}
	if p, err := exec.LookPath("rex"); err == nil {
		return p, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("%w: not on PATH and no home directory: %w", ErrNoBinary, err)
	}
	pattern := filepath.Join(home, "Library", "Application Support", "com.superlogical.rex", "RexServer", "Versions", "*", "Rex Server.app", "Contents", "MacOS", "rex")
	matches, _ := filepath.Glob(pattern) // only ErrBadPattern, impossible for a constant pattern
	if len(matches) == 0 {
		return "", fmt.Errorf("%w: not on PATH and no bundled Rex server; set COREX_REX", ErrNoBinary)
	}
	slices.SortFunc(matches, func(a, b string) int { return cmp.Compare(versionOf(b), versionOf(a)) })
	return matches[0], nil
}

// versionOf extracts the numeric Versions/<n> component; non-numeric sorts last.
func versionOf(p string) int {
	parts := strings.Split(filepath.ToSlash(p), "/")
	for i, s := range parts {
		if s == "Versions" && i+1 < len(parts) {
			if n, err := strconv.Atoi(parts[i+1]); err == nil {
				return n
			}
		}
	}
	return -1
}

// CancelGrace bounds how long a call outlives its context: a cancelled rex
// is killed, and its output, which a wrapper's child may still hold, is
// waited for at most this long. A caller with a hard deadline (Inject) keeps
// it in its budget.
const CancelGrace = 500 * time.Millisecond

func (c Client) run(ctx context.Context, stdin []byte, args ...string) ([]byte, error) {
	full := []string{"--autostart=false"}
	if c.Server != "" {
		full = append(full, "-S", c.Server)
	}
	full = append(full, args...)
	cmd := exec.CommandContext(ctx, c.Bin, full...)
	cmd.WaitDelay = CancelGrace
	// rex resolves block/window/client targets within the caller's pane scope
	// when these variables are inherited (in rex 1.0.0-preview.1+, REX_BLOCK
	// alone narrows cross-session `rex block inspect` / `block call` / `window`
	// lookups to the caller's session). Every Client call names its target by
	// explicit server-unique id or operates server-wide, so strip caller-scoped
	// targeting vars while keeping server/runtime vars (REX_SERVER, REX_CONFIG,
	// REX_HOME, REX_RUNTIME_DIR).
	cmd.Env = withoutEnv(os.Environ(), "REX_SESSION", "REX_WINDOW", "REX_BLOCK", "REX_CLIENT")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	err := cmd.Run()
	if err == nil {
		return out.Bytes(), nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		msg := strings.TrimSpace(errb.String())
		switch ee.ExitCode() {
		case 3:
			return nil, fmt.Errorf("%w: %s", ErrNotFound, msg)
		case 4:
			return nil, fmt.Errorf("%w: %s", ErrUnreachable, msg)
		}
		return nil, fmt.Errorf("rex %s: exit %d: %s", strings.Join(args, " "), ee.ExitCode(), msg)
	}
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrPermission) {
		// The binary itself cannot be started: as unavailable as no binary.
		return nil, fmt.Errorf("rex %s: %w: %w", strings.Join(args, " "), ErrNoBinary, err)
	}
	return nil, fmt.Errorf("rex %s: %w", strings.Join(args, " "), err)
}

func withoutEnv(env []string, names ...string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if k, _, ok := strings.Cut(kv, "="); ok && slices.Contains(names, k) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func (c Client) blockCall(ctx context.Context, block, method string, args any, into any) error {
	argv := []string{"block", "call", "-b", block, method}
	if args != nil {
		b, err := json.Marshal(args)
		if err != nil {
			return err
		}
		argv = append(argv, string(b))
	}
	out, err := c.run(ctx, nil, argv...)
	if err != nil {
		return err
	}
	if into == nil {
		return nil
	}
	if err := json.Unmarshal(out, into); err != nil {
		return fmt.Errorf("decode %s result: %w", method, err)
	}
	return nil
}

// blockRead calls a block method and decodes its result as a Glance does.
func blockRead[T any](ctx context.Context, c Client, block, method string, args any, decode func(json.RawMessage) (T, error)) (v T, err error) {
	var raw json.RawMessage
	if err := c.blockCall(ctx, block, method, args, &raw); err != nil {
		return v, err
	}
	if v, err = decode(raw); err != nil {
		return v, fmt.Errorf("decode %s result: %w", method, err)
	}
	return v, nil
}

// reported is a read of something a terminal may not report: ok is false
// when p is nil.
func reported[T any](p *T, err error) (v T, ok bool, _ error) {
	if err != nil || p == nil {
		return v, false, err
	}
	return *p, true, nil
}

// Process is the block's foreground process.
type Process struct {
	PID  int    `json:"pid"`
	Name string `json:"name"`
	Path string `json:"path"`
	Cwd  string `json:"cwd"`
}

// Foreground returns the block's foreground process. ok is false when the
// terminal reports none.
func (c Client) Foreground(ctx context.Context, block string) (p Process, ok bool, err error) {
	fg, err := blockRead(ctx, c, block, "process", nil, decodeForeground)
	return reported(fg, err)
}

// Status is the root OSC 7501 program status record of a terminal.
type Status struct {
	State string `json:"state"`
	Kind  string `json:"kind"`
	App   string `json:"app"`
	// EffectiveApp is the app the status speaks for; agy reports
	// "antigravity" here as in App.
	EffectiveApp string    `json:"effective_app"`
	Msg          string    `json:"msg"`
	UpdatedAt    time.Time `json:"updated_at"`
	Owner        struct {
		PID  int    `json:"pid"`
		Name string `json:"name"`
	} `json:"owner"`
	// Running are the titles of the pane's other records that say working:
	// for Claude Code, the commands it left running.
	Running []string `json:"-"`
}

// ProgramStatus returns the root record. ok is false when there is none.
func (c Client) ProgramStatus(ctx context.Context, block string) (s Status, ok bool, err error) {
	st, err := blockRead(ctx, c, block, "program_status", nil, decodeStatus)
	return reported(st, err)
}

// CaptureVT returns the visible screen with its SGR styling.
func (c Client) CaptureVT(ctx context.Context, block string) (string, error) {
	out, err := c.run(ctx, nil, "capture", "-b", block, "--format=vt")
	return string(out), err
}

// Write sends bytes to the block's pty as if typed, in one write.
func (c Client) Write(ctx context.Context, block string, data string) error {
	return c.blockCall(ctx, block, "write", map[string]string{"data": data}, nil)
}

// SendKeys presses keys in Rex key syntax (enter, ctrl+u, …).
func (c Client) SendKeys(ctx context.Context, block string, keys ...string) error {
	_, err := c.run(ctx, nil, append([]string{"send-key", "-b", block}, keys...)...)
	return err
}

// Block is what the adapter needs from `rex block inspect`.
type Block struct {
	ID       string `json:"block_id"`
	Label    string `json:"label"`
	WindowID string `json:"window_id"`
	// Placement is "placed" in a window or "detached" (no window).
	Placement string `json:"placement"`
	SessionID string `json:"-"` // reported beside the block, not in it
}

func (c Client) InspectBlock(ctx context.Context, block string) (Block, error) {
	out, err := c.run(ctx, nil, "block", "inspect", block, "--json")
	if err != nil {
		return Block{}, err
	}
	var res struct {
		SessionID string `json:"session_id"`
		Block     Block  `json:"block"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		return Block{}, fmt.Errorf("decode block inspect: %w", err)
	}
	res.Block.SessionID = res.SessionID
	return res.Block, nil
}

// ListBlocks lists every block in session, each with its window.
func (c Client) ListBlocks(ctx context.Context, session string) ([]Block, error) {
	out, err := c.run(ctx, nil, "block", "ls", "-s", session, "--json")
	if err != nil {
		return nil, err
	}
	var res struct {
		Blocks []Block `json:"blocks"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		return nil, fmt.Errorf("decode block list: %w", err)
	}
	return res.Blocks, nil
}

// Title returns the terminal title the block's programs last set (OSC 0/2).
func (c Client) Title(ctx context.Context, block string) (string, error) {
	return blockRead(ctx, c, block, "title", map[string]any{}, decodeTitle)
}

// ListSessions returns the id of every session on the server.
func (c Client) ListSessions(ctx context.Context) ([]string, error) {
	out, err := c.run(ctx, nil, "ls", "--json")
	if err != nil {
		return nil, err
	}
	var res struct {
		Sessions []struct {
			ID string `json:"session_id"`
		} `json:"sessions"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		return nil, fmt.Errorf("decode session list: %w", err)
	}
	ids := make([]string, 0, len(res.Sessions))
	for _, s := range res.Sessions {
		ids = append(ids, s.ID)
	}
	return ids, nil
}

// NewWindow opens a tab labelled tab in session, holding one block labelled
// label that runs command in dir, and returns the window and block ids. The
// CLI's window new cannot label the block, and run cannot label the tab,
// so this goes through the API.
func (c Client) NewWindow(ctx context.Context, session, tab, label, dir string, command []string) (window, block string, err error) {
	opts := map[string]any{"cwd": dir}
	if len(command) > 0 {
		opts["command"] = command
	}
	args, err := json.Marshal(map[string]any{
		"window_label": tab,
		"focus":        false,
		"layout": map[string]any{"block": map[string]any{
			"flavor": "com.superlogical.terminal.shell", "label": label, "options": opts,
		}},
	})
	if err != nil {
		return "", "", err
	}
	out, err := c.run(ctx, nil, "api", "call", "-s", session, "session.new_window", string(args))
	if err != nil {
		return "", "", err
	}
	var res struct {
		WindowID string   `json:"window_id"`
		BlockIDs []string `json:"block_ids"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		return "", "", fmt.Errorf("decode new window: %w", err)
	}
	if res.WindowID == "" || len(res.BlockIDs) != 1 {
		return "", "", fmt.Errorf("new window returned %s", out)
	}
	return res.WindowID, res.BlockIDs[0], nil
}

// Pane is a block to open running Command, in a window of its own labelled
// Tab ("" leaves Rex's placeholder name), with the block labelled Label.
type Pane struct {
	Tab, Label, Dir string
	Command         []string
}

// NewSession creates a session labelled label holding one window per pane,
// all or none (session.create: a window that fails closes the session), and
// returns its id and each pane's window and block, in order. It focuses
// nothing: the call does not attach the caller's client to the session.
func (c Client) NewSession(ctx context.Context, label string, panes []Pane) (session string, windows, blocks []string, err error) {
	type block struct {
		Flavor  string         `json:"flavor"`
		Label   string         `json:"label,omitempty"`
		Options map[string]any `json:"options"`
	}
	type window struct {
		Label  string `json:"window_label,omitempty"`
		Layout struct {
			Block block `json:"block"`
		} `json:"layout"`
	}
	in := struct {
		Label   string   `json:"label"`
		Windows []window `json:"initial_windows"`
	}{Label: label}
	for _, p := range panes {
		var w window
		w.Label = p.Tab
		w.Layout.Block = block{Flavor: "com.superlogical.terminal.shell", Label: p.Label, Options: map[string]any{"cwd": p.Dir, "command": p.Command}}
		in.Windows = append(in.Windows, w)
	}
	args, err := json.Marshal(in)
	if err != nil {
		return "", nil, nil, err
	}
	out, err := c.run(ctx, nil, "api", "call", "session.create", string(args))
	if err != nil {
		return "", nil, nil, err
	}
	var res struct {
		Session string `json:"session_id"`
		Windows []struct {
			WindowID string   `json:"window_id"`
			BlockIDs []string `json:"block_ids"`
		} `json:"initial_windows"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		return "", nil, nil, fmt.Errorf("decode new session: %w", err)
	}
	if res.Session == "" || len(res.Windows) != len(panes) {
		return "", nil, nil, fmt.Errorf("new session returned %s", out)
	}
	for _, w := range res.Windows {
		if w.WindowID == "" || len(w.BlockIDs) != 1 {
			return res.Session, nil, nil, fmt.Errorf("new session returned %s", out)
		}
		windows, blocks = append(windows, w.WindowID), append(blocks, w.BlockIDs[0])
	}
	return res.Session, windows, blocks, nil
}

// Session is a session's label and its windows (tabs).
type Session struct {
	ID      string   `json:"session_id"`
	Label   string   `json:"label"`
	Windows []Window `json:"windows"`
}

type Window struct {
	ID    string `json:"window_id"`
	Label string `json:"label"`
}

func (c Client) InspectSession(ctx context.Context, session string) (Session, error) {
	out, err := c.run(ctx, nil, "session", "inspect", session, "--json")
	if err != nil {
		return Session{}, err
	}
	var s Session
	if err := json.Unmarshal(out, &s); err != nil {
		return Session{}, fmt.Errorf("decode session inspect: %w", err)
	}
	return s, nil
}

func (c Client) RenameBlock(ctx context.Context, block, label string) error {
	_, err := c.run(ctx, nil, "block", "rename", block, label)
	return err
}

// RenameWindow sets the label of window, the tab's name.
func (c Client) RenameWindow(ctx context.Context, window, label string) error {
	_, err := c.run(ctx, nil, "window", "rename", window, label)
	return err
}

// Server identifies the connected server process.
type Server struct {
	InstanceID string `json:"instance_id"`
	Endpoint   string `json:"endpoint"`
}

func (c Client) Whoami(ctx context.Context) (Server, error) {
	out, err := c.run(ctx, nil, "whoami", "--json")
	if err != nil {
		return Server{}, err
	}
	var s Server
	if err := json.Unmarshal(out, &s); err != nil {
		return Server{}, fmt.Errorf("decode whoami: %w", err)
	}
	if s.InstanceID == "" {
		return Server{}, errors.New("rex whoami reported no instance_id")
	}
	return s, nil
}

// api calls a session method of the server's control API.
func (c Client) api(ctx context.Context, session, method string, args any, into any) error {
	b, err := json.Marshal(args)
	if err != nil {
		return err
	}
	out, err := c.run(ctx, nil, "api", "call", "-s", session, method, string(b))
	if err != nil {
		return err
	}
	if into == nil {
		return nil
	}
	if err := json.Unmarshal(out, into); err != nil {
		return fmt.Errorf("decode %s result: %w", method, err)
	}
	return nil
}

// Size is a terminal's size and the client that owns it ("" for none).
type Size struct {
	Columns int    `json:"columns"`
	Rows    int    `json:"rows"`
	Owner   string `json:"owner"`
}

// Size returns the block's terminal size.
func (c Client) Size(ctx context.Context, block string) (Size, error) {
	var s Size
	err := c.blockCall(ctx, block, "size", nil, &s)
	return s, err
}

// NewTab opens a window labelled label in session, holding one shell block,
// without making it active.
func (c Client) NewTab(ctx context.Context, session, label string) (window, block string, err error) {
	var res struct {
		WindowID string   `json:"window_id"`
		BlockIDs []string `json:"block_ids"`
	}
	args := map[string]any{
		"session_id": session, "window_label": label, "focus": false,
		"layout": map[string]any{"block": map[string]any{"flavor": "com.superlogical.terminal.shell", "label": label}},
	}
	if err := c.api(ctx, session, "session.new_window", args, &res); err != nil {
		return "", "", err
	}
	if res.WindowID == "" || len(res.BlockIDs) != 1 {
		return "", "", fmt.Errorf("new window returned %+v", res)
	}
	return res.WindowID, res.BlockIDs[0], nil
}

// MoveBlock places block beside anchor, which may be in another window of
// the session.
func (c Client) MoveBlock(ctx context.Context, session, block, anchor string) error {
	args := map[string]any{"session_id": session, "block_id": block, "anchor_block_id": anchor, "direction": "horizontal"}
	return c.api(ctx, session, "session.move_block", args, nil)
}

// KillSession ends session and every process in it, without asking: what
// its terminals showed is gone. A session that is not there is ErrNotFound.
func (c Client) KillSession(ctx context.Context, session string) error {
	_, err := c.run(ctx, nil, "session", "kill", session)
	return err
}

// CloseBlock closes block.
func (c Client) CloseBlock(ctx context.Context, block string) error {
	_, err := c.run(ctx, nil, "block", "close", block)
	return err
}

// DetachBlock takes block out of its window without closing it. The program
// keeps running, and no client owns the terminal, so a resize applies.
func (c Client) DetachBlock(ctx context.Context, session, block string) error {
	return c.api(ctx, session, "session.detach_block", map[string]string{"session_id": session, "block_id": block}, nil)
}

// ResizeBlock asks the terminal for a size. It applies at once while no
// client owns the block (a detached or never-shown one); an owned block
// takes the owner's size instead.
func (c Client) ResizeBlock(ctx context.Context, block string, columns, rows int) error {
	return c.blockCall(ctx, block, "resize", map[string]int{"columns": columns, "rows": rows}, nil)
}

// NewSplit opens a block labelled label beside anchor, running command in
// dir, without taking focus: a peer launched beside its summoner when the
// user asked for a split (NewWindow is the default).
func (c Client) NewSplit(ctx context.Context, session, anchor, label, dir string, command []string) (block string, err error) {
	opts := map[string]any{"cwd": dir}
	if len(command) > 0 {
		opts["command"] = command
	}
	args, err := json.Marshal(map[string]any{
		"session_id": session, "anchor_id": anchor, "direction": "horizontal", "side": "after", "focus": false,
		"layout": map[string]any{"block": map[string]any{"flavor": "com.superlogical.terminal.shell", "label": label, "options": opts}},
	})
	if err != nil {
		return "", err
	}
	out, err := c.run(ctx, nil, "api", "call", "-s", session, "session.new_split", string(args))
	if err != nil {
		return "", err
	}
	var res struct {
		BlockIDs []string `json:"block_ids"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		return "", fmt.Errorf("decode new split: %w", err)
	}
	if len(res.BlockIDs) != 1 {
		return "", fmt.Errorf("new split returned %s", out)
	}
	return res.BlockIDs[0], nil
}
