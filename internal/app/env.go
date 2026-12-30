// Package app runs the adapter's entry points: agent hooks, the injector amq
// wake calls, and the commands agents and users run. Policy lives in core;
// this package observes, asks core, and acts.
package app

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/crew"
	"github.com/loaful/corex/internal/install"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
)

// Terminal is the part of Rex the adapter drives; rex.Client implements it.
type Terminal interface {
	Whoami(ctx context.Context) (rex.Server, error)
	Foreground(ctx context.Context, block string) (rex.Process, bool, error)
	ProgramStatus(ctx context.Context, block string) (rex.Status, bool, error)
	CaptureVT(ctx context.Context, block string) (string, error)
	Write(ctx context.Context, block, data string) error
	SendKeys(ctx context.Context, block string, keys ...string) error
	InspectBlock(ctx context.Context, block string) (rex.Block, error)
	InspectSession(ctx context.Context, session string) (rex.Session, error)
	ListBlocks(ctx context.Context, session string) ([]rex.Block, error)
	// Glance reads a session's layout and what its panes show in one rex
	// process: the session watcher's looks (glance.go).
	Glance(ctx context.Context, session string, blocks []string, reads rex.GlanceReads) (rex.Glance, error)
	// FollowStatus calls reported with each program status a block of
	// session reports, until ctx ends or the follower does (blocked.go).
	FollowStatus(ctx context.Context, session string, reported func(rex.StatusReport)) error
	RenameBlock(ctx context.Context, block, label string) error
	RenameWindow(ctx context.Context, window, label string) error
	Title(ctx context.Context, block string) (string, error)
	ListSessions(ctx context.Context) ([]string, error)
	NewSplit(ctx context.Context, session, anchor, label, dir string, command []string) (block string, err error)
	// NewWindow opens a tab labelled tab holding one block labelled label
	// that runs command, without making it active: a launched agent's tab.
	NewWindow(ctx context.Context, session, tab, label, dir string, command []string) (window, block string, err error)
	// NewSession creates a session with one window per pane, all or none
	// (Epics, internal/app/epic.go).
	NewSession(ctx context.Context, label string, panes []rex.Pane) (session string, windows, blocks []string, err error)
	// The lead's watchdog's layout calls (internal/app/watchdog.go).
	Size(ctx context.Context, block string) (rex.Size, error)
	DetachBlock(ctx context.Context, session, block string) error
	ResizeBlock(ctx context.Context, block string, columns, rows int) error
	NewTab(ctx context.Context, session, label string) (window, block string, err error)
	MoveBlock(ctx context.Context, session, block, anchor string) error
	CloseBlock(ctx context.Context, block string) error
	// Notify shows a desktop notice whose click leads to block's pane; its
	// error, a rex.ErrNoNotice, says that nothing was shown (notifyFrom).
	Notify(ctx context.Context, block, title, text string) error
	// KillSession ends a session and its processes (an Epic's close,
	// internal/app/close.go).
	KillSession(ctx context.Context, session string) error
}

// Queue is the part of amq the adapter drives as a subprocess; amq.CLI
// implements it. It is to amq what Terminal is to Rex: the seam tests fake.
type Queue interface {
	EnsureMailbox(ctx context.Context, root, handle string) error
	// RemoveMailbox takes the mailbox of a handle that will never be
	// resumed out of the root; amq keeps one that holds mail (roster.go).
	RemoveMailbox(ctx context.Context, root, handle string) (amq.MailboxRemoval, error)
	// CleanupHistory removes bounded read/sent history under root via
	// `amq cleanup`, preserving unread mail, DLQ, and open obligations.
	CleanupHistory(ctx context.Context, root string, olderThan time.Duration, maxSize string, dryRun bool) (amq.HistoryCleanup, error)
	// WakeCheck observes handle's waker and changes nothing.
	WakeCheck(ctx context.Context, root, handle string) (amq.WakeState, error)
	Ensure(ctx context.Context, w amq.Waker, logDir string) (amq.WakeState, amq.WakeDecision, error)
	RetireHandle(ctx context.Context, root, handle string) (bool, error)
	// HoldsWakeLock tells, at the cost of one file, whether RetireHandle has
	// anything to look at.
	HoldsWakeLock(root, handle string) (bool, error)
	ConfigureHolds(ctx context.Context, root, handle string, normal, low time.Duration) error
	Post(ctx context.Context, root, verb string, args ...string) (amq.Sent, []byte, error)
	ThreadOpen(ctx context.Context, root, me string, handles []string) (amq.OpenObligations, error)
	ThreadRead(ctx context.Context, root, me, thread string, agents, ids []string) ([]amq.ThreadMessage, error)
	Run(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer, args ...string) (int, error)
}

// Env is everything an entry point needs.
type Env struct {
	Paths store.Paths
	Store store.Store
	// Rex talks to the caller's server; RexOn to the server a record names,
	// reached only through rexOf (server_scope.go).
	Rex   Terminal
	RexOn func(server string) Terminal
	// Crews finds crew and role prompts for an agent working in a
	// directory; nil finds none.
	Crews func(dir string) crew.Library
	// AMQ runs the amq commands that change mail or wakers; reading the
	// mailbox files under Paths.Root() needs no Queue.
	AMQ     Queue
	SelfBin string // SelfPath(): absolute, stable across Homebrew upgrades
	Now     func() time.Time
	// TranscriptHome is the home directory the harnesses write their
	// transcripts under; Notify reaches the user's desktop in place of
	// notify, which says what pane is (nil: Rex, else the system's notifier).
	TranscriptHome string
	// ConfigDir is the adapter's config directory (core.ConfigDir), where
	// the folder-trust book lives; "" records no trust.
	ConfigDir string
	Notify    func(pane Location, title, text string) error
	// StartHubSweep starts the pass a personal agent's arrival in a Hub owes
	// the Hub's rings (HubSweep) in a process of its own; nil starts none.
	StartHubSweep func(hub core.HubKey) error
	// StartProjectKeeper starts KeepProjects for a Hub directory in a process of its
	// own; nil starts none, and nobody waits for what it would open.
	StartProjectKeeper func(hub string) error
	// Ancestors is the calling process and its ancestors, nearest first; nil
	// reads them from the OS.
	Ancestors func() ([]proc, error)
	// Children is the processes pid started that still run; nil reads them
	// from the OS.
	Children func(pid int) ([]child, error)
	// FenceDir is the consult fence registry (consult_registry.go); ""
	// is the fixed per-user directory, which no environment variable moves.
	FenceDir string
	// AgentFenceDir is the per-UID agent process registry (agent_registry.go);
	// "" is the fixed per-user directory under FenceRoot, which no environment
	// variable moves.
	AgentFenceDir string
	// HubRegistryDir is the per-UID operator Hub config registry
	// (hub_registry.go); "" is the fixed per-user directory under FenceRoot,
	// which no environment variable moves.
	HubRegistryDir string
	// OperatorHome resolves the OS account's home directory for operator-
	// authorized Hub admission; nil queries user.Current() (ignoring HOME,
	// XDG_CONFIG_HOME, and ME_HUB).
	OperatorHome func() (string, error)
	// ClaudeDir is Claude Code's configuration directory, where its
	// supervisor lists background sessions and each session has its
	// transcript; "" knows of none.
	ClaudeDir string
	// AgyBrainDir is Antigravity's conversation store, where a conversation
	// lists the subagents it started; "" knows of none.
	AgyBrainDir string
	// Getenv reads the harnesses' directory overrides (core.HarnessDirs);
	// nil reads none, so a test's directories stay under TranscriptHome.
	Getenv func(string) string
	// LookPath finds a harness's CLI, so a default harness that is not
	// installed is passed over; nil finds every one.
	LookPath func(string) (string, error)
	// Codex is the Codex the trust preflight asks which hooks a new session
	// would stop to review; the zero one, as when codex is not on PATH,
	// cannot be asked, so a Codex preflight fails to decide.
	Codex install.CodexHookProbe
	// Slots is the git-slot that allocates the worktree a delivery Epic's
	// lead starts in (worktree.go); the zero one, as when git-slot is not
	// on PATH, allocates none.
	Slots GitSlot
	// Progress tells a person what a long wait is doing (out.Printer's
	// ProgressReporter): one line as it starts and one as it ends. Nil, as
	// in machine mode, says nothing.
	Progress func(string)
	// preview makes the trust preflight read-only: a summon's --dry-run
	// runs the real selection on a copy of the Env with it set.
	preview bool
	// timings overrides internal poll/confirmation windows in tests; zero
	// fields always use the production defaults.
	timings appTimings
}

type appTimings struct {
	interruptFor     time.Duration
	confirmBudget    time.Duration
	confirmPolls     int
	pollEvery        time.Duration
	settleFor        time.Duration
	awaitEvery       time.Duration
	awaitEpicMax     time.Duration
	baseFetchTimeout time.Duration
	openingFor       time.Duration
	taskFor          time.Duration
	// keeperEnds: a keeper with nothing left but a task that may be late ends.
	keeperEnds   bool
	dialogStands time.Duration
}

func (e Env) confirmBudget() time.Duration { return cmp.Or(e.timings.confirmBudget, ConfirmBudget) }
func (e Env) pollInterval() time.Duration  { return cmp.Or(e.timings.pollEvery, pollEvery) }
func (e Env) interruptWindow() time.Duration {
	return cmp.Or(e.timings.interruptFor, interruptFor)
}
func (e Env) settleWindow() time.Duration  { return cmp.Or(e.timings.settleFor, settleFor) }
func (e Env) awaitInterval() time.Duration { return cmp.Or(e.timings.awaitEvery, awaitEvery) }
func (e Env) dialogStands() time.Duration  { return cmp.Or(e.timings.dialogStands, core.DialogStands) }
func (e Env) baseFetchWindow() time.Duration {
	return cmp.Or(e.timings.baseFetchTimeout, baseFetchTimeout)
}

// harnessDirs is where each harness keeps its files, under TranscriptHome.
func (e Env) harnessDirs() core.Dirs { return core.HarnessDirs(e.TranscriptHome, e.Getenv) }

// NewEnv resolves binaries and state paths. server is the Rex address to
// talk to; "" means rex's default (REX_SERVER in a Rex terminal).
func NewEnv(server string) (Env, error) {
	paths, err := store.DefaultPaths()
	if err != nil {
		return Env{}, err
	}
	return NewEnvAt(server, paths)
}

// NewEnvAt is NewEnv with an explicit state directory.
func NewEnvAt(server string, paths store.Paths) (Env, error) {
	rexBin, err := rex.ResolveBin()
	if err != nil {
		return Env{}, err
	}
	amqBin, err := amq.ResolveBin()
	if err != nil {
		return Env{}, err
	}
	self, err := SelfPath()
	if err != nil {
		return Env{}, err
	}
	home := userHome()
	// No config directory leaves trust unrecorded (trust.Gate refuses to
	// write it); everything else works without one.
	configDir, _ := core.ConfigDir(os.Getenv)
	dirs := core.HarnessDirs(home, os.Getenv)
	agyBrain := ""
	if dirs.AgyCLI != "" {
		agyBrain = filepath.Join(dirs.AgyCLI, "brain")
	}
	var slots GitSlot
	if bin, err := exec.LookPath("git-slot"); err == nil {
		slots = GitSlot{Bin: bin}
	}
	e := Env{
		Slots:          slots,
		Paths:          paths,
		Store:          store.Store{P: paths},
		Rex:            rex.Client{Bin: rexBin, Server: server},
		RexOn:          func(s string) Terminal { return rex.Client{Bin: rexBin, Server: s} },
		Crews:          crew.Load,
		AMQ:            amq.CLI{Bin: amqBin},
		SelfBin:        self,
		Now:            time.Now,
		TranscriptHome: home,
		ConfigDir:      configDir,
		Getenv:         os.Getenv,
		LookPath:       exec.LookPath,
		Codex:          install.InstalledCodex(),
		ClaudeDir:      dirs.Claude,
		AgyBrainDir:    agyBrain,
	}
	e.StartHubSweep, e.StartProjectKeeper = e.spawnHubSweep, e.spawnProjectKeeper
	return e, nil
}

func userHome() string {
	h, _ := os.UserHomeDir()
	return h
}

// HookInput is the part of a hook payload the adapter reads. Claude Code and
// Codex use the snake_case names; Antigravity uses camelCase and different
// fields (see normalize).
type HookInput struct {
	SessionID     string `json:"session_id"`
	HookEventName string `json:"hook_event_name"`
	Source        string `json:"source"`
	// AgentID is set by Claude Code and Codex on subagent hooks (distinct from
	// agent_type, which a main `claude --agent` session may also carry).
	AgentID string `json:"agent_id"`
	// Codex internal memory sessions are ephemeral and explicitly send null.
	// Keep raw JSON to distinguish that from older hooks omitting the field.
	TranscriptPath json.RawMessage `json:"transcript_path"`
	TurnID         string          `json:"turn_id"`
	PromptID       string          `json:"prompt_id"`
	StopHookActive bool            `json:"stop_hook_active"`
	// Prompt is what started the turn, on a prompt's hook: the user's words, or
	// a doorbell (userPrompt). "" when the harness does not say.
	Prompt string `json:"prompt"`

	ConversationID string `json:"conversationId"`
	// ParentConversationID is Antigravity's forward-compatible parent link on
	// subagent hooks.
	ParentConversationID string `json:"parentConversationId"`
	// InvocationNum is Antigravity's per-turn model call counter (restarts at 0
	// at each turn's first PreInvocation). Pointer distinguishes omitted from 0.
	InvocationNum *int `json:"invocationNum"`
	// LastUserInput is Antigravity's Prompt (normalize).
	LastUserInput string `json:"lastUserInput"`
	// HasUI is reported by Pi's extension (Boolean(ctx.hasUI)): headless
	// in-process Pi subagents run with has_ui=false and never own the pane.
	HasUI *bool `json:"has_ui"`
	// ParentSession is the session header's parentSession reported by Pi's
	// extension; a same-PID Pi session whose parent_session matches the live
	// incumbent's transcript is an in-process subagent rather than a pane switch.
	ParentSession string `json:"parent_session"`
	// PreviousSessionFile is event.previousSessionFile reported by Pi's
	// extension on session_start (set on explicit interactive switches like
	// /new, /resume, and /fork).
	PreviousSessionFile string `json:"previous_session_file"`
	// Job is set when the hook's session is a Claude Code background job
	// (jobLocation): its process is not its pane's foreground.
	Job                  bool   `json:"-"`
	TerminationReason    string `json:"terminationReason"`
	Error                string `json:"error"`
	ErrorDetails         string `json:"error_details"`
	LastAssistantMessage string `json:"last_assistant_message"`
	Outcome              string `json:"outcome"`
	ErrorMessage         string `json:"error_message"`

	// AgentPID is the agent's own process id: sent by Pi's extension
	// (process.pid), and for Claude Code taken from the hook's CLAUDE_PID.
	// Other harnesses' hooks cannot know it; the block's foreground process
	// is used for them.
	AgentPID int `json:"agent_pid"`
	// SummonToken is COREX_SUMMON in the hook's environment: the token a
	// summon launched this agent with (store.Summon), binding the launch to
	// this adoption and no other.
	SummonToken string `json:"-"`
	// Consult is ConsultEnv in the hook's environment: the launch receipt
	// of the consult that started this agent, a pointer its ancestry must
	// confirm (consultOfAdoption).
	Consult string `json:"-"`
	// Reservation is ReservationEnv in the hook's environment: the token of
	// the handle a launcher reserved for this agent (store.Reservation).
	Reservation string `json:"-"`
	// Revived is whether RevivedEnv is in the hook's environment: a revive
	// started the agent's process.
	Revived bool `json:"-"`

	// Launch is LaunchModelEnv and LaunchEffortEnv in the hook's
	// environment, nil when the adapter did not launch the agent.
	Launch *core.Launch `json:"-"`
	// Delegated is a non-empty LaneEnv in the hook's environment: the agent
	// was launched in the delegated lane (or inherited the marker).
	Delegated bool `json:"-"`
	// Idle: the agent is at rest (sent by Pi's extension when it rescans
	// between runs), so only an announcement can start it.
	Idle bool `json:"idle"`
}

// transcript is the transcript path in the payload; "" when it has none.
func (in HookInput) transcript() (string, error) {
	var path *string
	if len(in.TranscriptPath) == 0 {
		return "", nil
	}
	if err := json.Unmarshal(in.TranscriptPath, &path); err != nil {
		return "", fmt.Errorf("decode transcript_path: %w", err)
	}
	if path == nil {
		return "", nil
	}
	return *path, nil
}

// ReadHookInput decodes the payload on stdin. An empty stdin is a valid
// empty payload (a hook run by hand).
func ReadHookInput(r io.Reader) (HookInput, error) {
	b, err := io.ReadAll(r)
	if err != nil {
		return HookInput{}, err
	}
	var in HookInput
	if len(b) == 0 {
		return in, nil
	}
	if err := json.Unmarshal(b, &in); err != nil {
		return HookInput{}, fmt.Errorf("decode hook input: %w", err)
	}
	return in, nil
}

// progress reports one line of a wait to e.Progress; a dry run waits for
// nothing and says nothing.
func (e Env) progress(format string, a ...any) {
	if e.Progress == nil || e.preview {
		return
	}
	e.Progress(fmt.Sprintf(format, a...))
}
