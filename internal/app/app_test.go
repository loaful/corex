package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/loaful/corex/internal/amq"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/detect"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
)

// fakeTerm is one Codex terminal. Its input box holds box; a write lands in
// the box unless the agent submits it (submit), and ctrl+u empties it.
type fakeTerm struct {
	mu              sync.Mutex
	gone            bool
	inspectErr      error                     // InspectBlock fails
	launchThenFail  error                     // NewWindow opens the tab, then fails, as a reply lost after Rex acted
	renaming        func(block, label string) // runs as RenameBlock starts, before the label changes
	listing         func(session string)      // runs as ListBlocks starts, before it reads the layout
	fgPID           int
	state           string // "" means no program status record
	box             string
	submit          bool // a written doorbell is submitted: box stays empty, state becomes working
	statusErr       bool // ProgramStatus fails after the first write
	writes          []string
	keys            []string
	label           string                 // the block label; "" reads as Rex's default
	windows         map[string]string      // block -> window; nil: none known
	sessions        map[string]string      // window -> session; unlisted: session:s
	sessionLabel    string                 // every session's label (its Epic); "": unnamed
	listErr         error                  // ListBlocks fails
	tabs            map[string]string      // window -> tab label
	cwd             string                 // the foreground process's directory
	titles          map[string]string      // block -> terminal title
	fgs             map[string]rex.Process // block -> foreground, overriding fgPID
	renamed         map[string]string      // block -> the last label set on it
	renameTabErr    error                  // RenameWindow renames, and answers this
	renamedTabs     []string               // "window=label", in order
	rows            map[string]int         // block -> rows (the watchdog's size reads); unlisted: 80x24
	cols            map[string]int         // block -> columns; unlisted: 84 when rows is set, else 80
	owner           map[string]string      // block -> owning client; a detach clears it
	detached        map[string]bool
	resizeIgnored   bool     // the terminal keeps its size after a resize (an owned one would)
	moves           []string // "block->window", in order
	detaches        []string
	resizes         []string // "block:colsxrows"
	moveErr         error    // MoveBlock fails
	moveTries       int      // MoveBlock calls, failed ones included
	resizeErr       error    // ResizeBlock fails (after recording the request)
	boxAfterResize  string   // the box a successful resize reveals (a draft a tiny pane hid)
	closed          []string
	closeErr        error // CloseBlock fails, closing nothing
	closeHangs      bool  // CloseBlock waits until its context ends, as a stalled Rex would
	newTabs         []string
	launches        []launch
	states          map[string]rex.Status                 // block -> program status, overriding state
	sessions_       []fakeSession                         // NewSession calls that created one
	sessionLabels   map[string]string                     // session -> label NewSession gave it, overriding sessionLabel
	blockLabels     map[string]string                     // block -> label NewSession gave it
	newSessionErr   error                                 // NewSession fails
	creating        func()                                // runs as NewSession starts
	listingSessions func()                                // runs as ListSessions starts
	sessionsErr     error                                 // ListSessions fails
	createThenFail  error                                 // NewSession creates the session, then fails, as a call timing out after the server finished would
	killed          []string                              // sessions KillSession ended, in order
	killErr         error                                 // KillSession fails
	statusGone      bool                                  // ProgramStatus of a block not in windows is ErrNotFound, as Rex's
	started         func(launch)                          // runs as NewWindow returns: the launched agent's first hook racing its caller
	sessionStarted  func(session string, blocks []string) // runs as NewSession returns: its agents' first hooks racing the caller
	screens         map[string]string                     // block -> its VT screen, overriding the Codex box
	writesTo        []string                              // "block<-data", every Write in order
	pressed         func(block, key string)               // runs after each key of a SendKeys, with no lock held
	wrote           func(block, data string)              // runs after a Write: a command typed into a shell starting an agent
	notices         []string                              // "block: title | text", every Notify that showed one
	noticeErr       error                                 // Notify shows nothing
	reports         chan rex.StatusReport                 // what FollowStatus reports; nil: nothing
}

func (f *fakeTerm) FollowStatus(ctx context.Context, _ string, reported func(rex.StatusReport)) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case r := <-f.reports:
			reported(r)
		}
	}
}

func (f *fakeTerm) Whoami(context.Context) (rex.Server, error) {
	return rex.Server{InstanceID: "i", Endpoint: "unix:///fake.sock"}, nil
}

func (f *fakeTerm) Foreground(_ context.Context, block string) (rex.Process, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.gone || slices.Contains(f.closed, block) {
		return rex.Process{}, false, rex.ErrNotFound
	}
	if p, ok := f.fgs[block]; ok {
		return p, true, nil
	}
	return rex.Process{PID: f.fgPID, Name: "codex", Cwd: f.cwd}, true, nil
}

func (f *fakeTerm) ProgramStatus(_ context.Context, block string) (rex.Status, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.gone || slices.Contains(f.closed, block) {
		return rex.Status{}, false, rex.ErrNotFound
	}
	if st, ok := f.states[block]; ok {
		return st, true, nil
	}
	if _, placed := f.windows[block]; f.statusGone && !placed {
		return rex.Status{}, false, rex.ErrNotFound
	}
	if f.statusErr && len(f.writes) > 0 {
		return rex.Status{}, false, errors.New("rex timed out")
	}
	return rex.Status{State: f.state}, f.state != "", nil
}

func (f *fakeTerm) CaptureVT(_ context.Context, block string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if vt, ok := f.screens[block]; ok {
		return vt, nil
	}
	box := "\x1b[2mAsk Codex to do anything\x1b[0m"
	if f.box != "" {
		box = f.box
	}
	return "  >_ OpenAI Codex\n\n› " + box + "\n\n  gpt · Context 0% used\n", nil
}

func (f *fakeTerm) Write(_ context.Context, block string, data string) error {
	f.mu.Lock()
	f.writesTo = append(f.writesTo, block+"<-"+data)
	if wrote := f.wrote; wrote != nil {
		f.mu.Unlock()
		defer wrote(block, data)
		f.mu.Lock()
	}
	defer f.mu.Unlock()
	f.writes = append(f.writes, data)
	if f.submit {
		if f.state != "" { // an agent without program status stays silent
			f.state = "working"
		}
		return nil
	}
	text := strings.TrimSuffix(strings.TrimPrefix(data, bracketedPasteStart), bracketedPasteEnd+"\r")
	f.box += text
	return nil
}

func (f *fakeTerm) SendKeys(_ context.Context, block string, keys ...string) error {
	f.mu.Lock()
	pressed := f.pressed
	f.keys = append(f.keys, keys...)
	for _, k := range keys {
		if k == "ctrl+u" {
			f.box = ""
		}
	}
	f.mu.Unlock()
	if pressed != nil {
		for _, k := range keys {
			pressed(block, k)
		}
	}
	return nil
}

func (f *fakeTerm) InspectBlock(_ context.Context, id string) (rex.Block, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.inspectErr != nil {
		return rex.Block{}, f.inspectErr
	}
	if f.gone || slices.Contains(f.closed, id) {
		return rex.Block{}, rex.ErrNotFound
	}
	label := f.label
	if label == "" {
		label = "shell"
	}
	b := rex.Block{ID: id, Label: label, Placement: "placed"}
	if w, ok := f.windows[id]; ok {
		b.WindowID, b.SessionID = w, f.sessionOf(w)
		if w == "" {
			b.Placement, b.SessionID = "detached", "session:s"
		}
	}
	return b, nil
}

// sessionOf is the session window w is in. The caller holds f.mu.
func (f *fakeTerm) sessionOf(w string) string {
	if s, ok := f.sessions[w]; ok {
		return s
	}
	return "session:s"
}

func (f *fakeTerm) ListBlocks(_ context.Context, session string) ([]rex.Block, error) {
	f.mu.Lock()
	listing := f.listing
	f.mu.Unlock()
	if listing != nil {
		listing(session)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	var out []rex.Block
	for b, w := range f.windows {
		if f.sessionOf(w) == session {
			out = append(out, rex.Block{ID: b, Label: f.blockLabels[b], WindowID: w, SessionID: session})
		}
	}
	return out, nil
}

// Glance is the layout alone: each pane read is then made of the Terminal
// the test installed, which may override it. batchedTerm fills the panes.
func (f *fakeTerm) Glance(ctx context.Context, session string, _ []string, _ rex.GlanceReads) (rex.Glance, error) {
	return layoutGlance(ctx, f, session)
}

func layoutGlance(ctx context.Context, t Terminal, session string) (rex.Glance, error) {
	blocks, err := t.ListBlocks(ctx, session)
	if err != nil {
		return rex.Glance{}, err
	}
	rs, err := t.InspectSession(ctx, session)
	return rex.Glance{Blocks: blocks, Session: rex.Seen[rex.Session]{Value: rs, Read: err == nil}}, nil
}

func (f *fakeTerm) Title(_ context.Context, block string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.titles[block], nil
}

func (f *fakeTerm) ListSessions(context.Context) ([]string, error) {
	if f.listingSessions != nil {
		f.listingSessions()
	}
	if f.sessionsErr != nil {
		return nil, f.sessionsErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []string{"session:s"}
	for _, s := range f.sessions {
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out, nil
}

func (f *fakeTerm) InspectSession(_ context.Context, id string) (rex.Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if slices.Contains(f.killed, id) {
		return rex.Session{}, rex.ErrNotFound
	}
	s := rex.Session{ID: id, Label: f.sessionLabel}
	if l, ok := f.sessionLabels[id]; ok {
		s.Label = l
	}
	for w, label := range f.tabs {
		if f.sessionOf(w) == id {
			s.Windows = append(s.Windows, rex.Window{ID: w, Label: label})
		}
	}
	return s, nil
}

func (f *fakeTerm) RenameWindow(_ context.Context, window, label string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.tabs == nil {
		f.tabs = map[string]string{}
	}
	f.tabs[window] = label
	f.renamedTabs = append(f.renamedTabs, window+"="+label)
	return f.renameTabErr
}

func (f *fakeTerm) RenameBlock(_ context.Context, block string, label string) error {
	f.mu.Lock()
	if renaming := f.renaming; renaming != nil {
		f.mu.Unlock()
		renaming(block, label)
		f.mu.Lock()
	}
	defer f.mu.Unlock()
	f.label = label
	if f.renamed == nil {
		f.renamed = map[string]string{}
	}
	f.renamed[block] = label
	return nil
}

const block = "block:a"

// testTimings tightens poll and confirmation waits for in-package tests while
// preserving poll-loop structure and leaving zero-value production Env defaults
// untouched.
var testTimings = appTimings{
	confirmPolls: 20,
	pollEvery:    3 * time.Millisecond,
	settleFor:    60 * time.Millisecond,
	awaitEvery:   5 * time.Millisecond,
	interruptFor: 60 * time.Millisecond,
}

// fixture builds an Env around term with codex adopted in block:a and the
// given unread message ids in its inbox.
func fixture(t *testing.T, term *fakeTerm, unread ...string) Env {
	t.Helper()
	paths := store.Paths{Home: t.TempDir()}
	opHome := t.TempDir()
	e := Env{
		Paths: paths, Store: store.Store{P: paths},
		Rex: term, RexOn: func(string) Terminal { return term },
		AMQ:     amq.CLI{}, // no binary: an amq call fails as it did with an empty AmqBin
		SelfBin: "/x/corex", Now: time.Now,
		ConfigDir:      filepath.Join(t.TempDir(), "config"),
		ClaudeDir:      t.TempDir(),
		FenceDir:       filepath.Join(t.TempDir(), "fence"),
		AgentFenceDir:  filepath.Join(t.TempDir(), "agents"),
		HubRegistryDir: filepath.Join(t.TempDir(), "hubs"),
		OperatorHome:   func() (string, error) { return opHome, nil },
		Codex:          fakeCodex(t),
		timings:        testTimings,
	}
	if term.fgPID == 0 {
		term.fgPID = os.Getpid()
	}
	if err := putSeed(e.Store, seed{Handle: "codex", Kind: core.Codex, Server: "unix:///fake.sock", BlockID: block, AgentPID: os.Getpid()}); err != nil {
		t.Fatal(err)
	}
	inbox := filepath.Join(paths.Root(), "agents", "codex", "inbox", "new")
	if err := os.MkdirAll(inbox, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, id := range unread {
		if err := os.WriteFile(filepath.Join(inbox, id+".md"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return e
}

func inject(e Env) core.Outcome {
	return e.Inject(context.Background(), InjectRequest{Handle: "codex", Root: e.Paths.Root()})
}

func TestEnvZeroTimingsUseProductionDefaults(t *testing.T) {
	var zero Env
	if zero.confirmBudget() != ConfirmBudget {
		t.Errorf("confirmBudget = %s, want %s", zero.confirmBudget(), ConfirmBudget)
	}
	if zero.timings.confirmPolls != 0 {
		t.Errorf("confirmPolls = %d, want 0 (wall-clock confirmFor %s)", zero.timings.confirmPolls, confirmFor)
	}
	if zero.pollInterval() != pollEvery {
		t.Errorf("pollInterval = %s, want %s", zero.pollInterval(), pollEvery)
	}
	if zero.settleWindow() != settleFor {
		t.Errorf("settleWindow = %s, want %s", zero.settleWindow(), settleFor)
	}
	if zero.awaitInterval() != awaitEvery {
		t.Errorf("awaitInterval = %s, want %s", zero.awaitInterval(), awaitEvery)
	}
	if zero.baseFetchWindow() != baseFetchTimeout {
		t.Errorf("baseFetchWindow = %s, want %s", zero.baseFetchWindow(), baseFetchTimeout)
	}
	if zero.timings.awaitEpicMax != 0 {
		t.Errorf("awaitEpicMax = %s, want 0 (unbounded)", zero.timings.awaitEpicMax)
	}
}

func TestFakeScreenClassifies(t *testing.T) {
	f := &fakeTerm{}
	vt, _ := f.CaptureVT(context.Background(), block)
	if v, err := detect.Evaluate("codex", detect.Input{Captured: true, VT: vt}); err != nil || v.Box != detect.BoxEmpty {
		t.Fatal("fixture: empty box not recognised")
	}
	f.box = "draft"
	vt, _ = f.CaptureVT(context.Background(), block)
	if v, err := detect.Evaluate("codex", detect.Input{Captured: true, VT: vt, Doorbell: "draft"}); err != nil || v.Box != detect.BoxDraft || !v.OursInBox {
		t.Fatal("fixture: draft not recognised")
	}
}

func TestDoorbellToIdleAgentIsConfirmedByWorking(t *testing.T) {
	f := &fakeTerm{state: "idle", submit: true}
	e := fixture(t, f, "m1", "m2")
	o := inject(e)
	if o.Progress != core.Accepted {
		t.Fatalf("got %+v", o)
	}
	if len(f.writes) != 1 || !strings.HasPrefix(f.writes[0], bracketedPasteStart) || !strings.HasSuffix(f.writes[0], bracketedPasteEnd+"\r") {
		t.Fatalf("one bracketed write expected: %q", f.writes)
	}
	if !strings.Contains(f.writes[0], "AMQ: 2 unread from unverified. Run /x/corex mail drain") {
		t.Fatalf("doorbell text: %q", f.writes[0])
	}
	ann, _ := e.Store.Announced("codex")
	if !ann.IDs["m1"] || !ann.IDs["m2"] || ann.At.IsZero() {
		t.Fatalf("ledger after accepted doorbell: %+v", ann)
	}
	if _, ok, _ := e.Store.Pending(block); ok {
		t.Fatal("pending must be cleared after acceptance")
	}
}

func TestUnsubmittedDoorbellIsErased(t *testing.T) {
	f := &fakeTerm{state: "idle"}
	e := fixture(t, f, "m1")
	o := inject(e)
	if o.Progress != core.Deferred || o.Code != "not_submitted" {
		t.Fatalf("got %+v", o)
	}
	if strings.Join(f.keys, ",") != "ctrl+u" || f.box != "" {
		t.Fatalf("doorbell not erased: keys=%v box=%q", f.keys, f.box)
	}
	if _, ok, _ := e.Store.Pending(block); ok {
		t.Fatal("pending must be cleared once the doorbell is erased")
	}
}

func TestUserTextIsNeverErased(t *testing.T) {
	f := &fakeTerm{state: "idle", box: "my own draft"}
	e := fixture(t, f, "m1")
	o := inject(e)
	if o.Progress != core.Deferred || o.Code != "draft_in_box" {
		t.Fatalf("got %+v", o)
	}
	if len(f.writes) != 0 || len(f.keys) != 0 || f.box != "my own draft" {
		t.Fatalf("draft touched: writes=%q keys=%v box=%q", f.writes, f.keys, f.box)
	}
}

func TestLeftoverDoorbellIsErasedBeforeTheNextOne(t *testing.T) {
	f := &fakeTerm{state: "idle", submit: true}
	e := fixture(t, f, "m1")
	left := "AMQ: 99 unread from unverified. Run /x/corex mail drain"
	f.box = left
	if err := e.Store.SetPending(block, left); err != nil {
		t.Fatal(err)
	}
	o := inject(e)
	if o.Progress != core.Accepted || strings.Join(f.keys, ",") != "ctrl+u" {
		t.Fatalf("got %+v keys=%v", o, f.keys)
	}
	if len(f.writes) != 1 || strings.Contains(f.writes[0], left) {
		t.Fatalf("new doorbell merged with the leftover: %q", f.writes)
	}
}

func TestCleanupSurvivesErrorsAndCancellationAfterTheWrite(t *testing.T) {
	// Status reads fail after the write, and the caller's context is already
	// cancelled (the fake ignores it before the write). Confirmation runs on
	// its own budget, so the doorbell is still found, erased, and the erase
	// verified; on the caller's context it would end "cleanup_unverified".
	f := &fakeTerm{state: "idle", statusErr: true}
	e := fixture(t, f, "m1")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	o := e.Inject(ctx, InjectRequest{Handle: "codex", Root: e.Paths.Root()})
	if len(f.writes) != 1 {
		t.Fatalf("expected one write, got %q", f.writes)
	}
	if o.Progress != core.Deferred || o.Code != "not_submitted" || f.box != "" {
		t.Fatalf("got %+v box=%q keys=%v", o, f.box, f.keys)
	}
}

func TestWorkingAgentIsNotTypedInto(t *testing.T) {
	f := &fakeTerm{state: "working"}
	e := fixture(t, f, "m1")
	// Without a hook turn ledger, external working defers as working_unconfirmed
	// (subject to watchdog StuckFor) and types nothing.
	if o := inject(e); o.Progress != core.Deferred || o.Code != core.CodeWorkingUnconfirmed || len(f.writes) != 0 {
		t.Fatalf("unbacked working: got %+v writes=%q", o, f.writes)
	}
	// With a live-incarnation TurnWorking ledger, deferral is ledger-backed agent_working.
	rec, _, err := e.agentAt(block)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Store.PutTurn(rec.Handle, store.TurnRecord{
		Seq:         1,
		Phase:       core.TurnWorking,
		At:          e.Now().UTC(),
		Incarnation: rec.lease.Incarnation,
		SessionID:   rec.Session(),
	}); err != nil {
		t.Fatal(err)
	}
	if o := inject(e); o.Progress != core.Deferred || o.Code != core.CodeAgentWorking || len(f.writes) != 0 {
		t.Fatalf("ledger-backed working: got %+v writes=%q", o, f.writes)
	}
}

func TestBindingOutcomes(t *testing.T) {
	cases := []struct {
		name string
		term *fakeTerm
		pid  int
		want core.Progress
		code string
	}{
		{"block gone", &fakeTerm{gone: true}, os.Getpid(), core.Failed, "block_gone"},
		{"agent alive behind an editor", &fakeTerm{fgPID: 1, state: "idle"}, os.Getpid(), core.Deferred, "agent_not_foreground"},
		{"agent process exited", &fakeTerm{fgPID: 1, state: "idle"}, 0x3ffffff0, core.Failed, "holder_gone"},
	}
	for _, c := range cases {
		e := fixture(t, c.term, "m1")
		got, _, _ := e.agentAt(block)
		rec := seedOf(got)
		rec.AgentPID = c.pid
		if err := putSeed(e.Store, rec); err != nil {
			t.Fatal(err)
		}
		if o := inject(e); o.Progress != c.want || o.Code != c.code || len(c.term.writes) != 0 {
			t.Errorf("%s: got %+v writes=%q", c.name, o, c.term.writes)
		}
	}
}

func TestNothingUnreadIsAcceptedWithoutTyping(t *testing.T) {
	f := &fakeTerm{state: "idle"}
	e := fixture(t, f)
	if o := inject(e); o.Progress != core.Accepted || len(f.writes) != 0 {
		t.Fatalf("got %+v writes=%q", o, f.writes)
	}
}

func TestAgentWithoutStatusNeedsTwoEmptyPolls(t *testing.T) {
	f := &fakeTerm{submit: true} // no program status at all
	e := fixture(t, f, "m1")
	if o := inject(e); o.Progress != core.Accepted || o.Code != "box_emptied" {
		t.Fatalf("got %+v", o)
	}
}

type delayedCaptureTerm struct {
	*fakeTerm
	mu          sync.Mutex
	captures    int
	delayOnCall int
	delay       time.Duration
}

func (d *delayedCaptureTerm) CaptureVT(ctx context.Context, b string) (string, error) {
	d.mu.Lock()
	d.captures++
	call := d.captures
	d.mu.Unlock()
	if call == d.delayOnCall {
		time.Sleep(d.delay)
	}
	return d.fakeTerm.CaptureVT(ctx, b)
}

// A scheduling pause during the first empty-box observation in test mode must
// not starve EmptiedTwice confirmation before the second poll runs (codex-03 S2-1).
func TestAgentWithoutStatusSurvivesSchedulingGapBetweenEmptyPolls(t *testing.T) {
	f := &fakeTerm{submit: true}
	e := fixture(t, f, "m1")
	// Call 1: pre-write assessActivity(FullScreen); Call 2: first empty poll
	// paused 100ms (> 20*3ms = 60ms), which would starve a 60ms wall-clock
	// loop before Call 3 (the second empty poll) runs.
	dt := &delayedCaptureTerm{fakeTerm: f, delayOnCall: 2, delay: 100 * time.Millisecond}
	e.Rex, e.RexOn = dt, func(string) Terminal { return dt }
	if o := inject(e); o.Progress != core.Accepted || o.Code != "box_emptied" {
		t.Fatalf("with 100ms pause on first empty poll: got %+v, want accepted/box_emptied", o)
	}
}

// hook runs a hook and renders it as the harness would read it.
func hook(t *testing.T, e Env, kind core.Kind, event string, in HookInput) string {
	t.Helper()
	r, err := e.Hook(context.Background(), event, kind, Location{Block: block}, in)
	if err != nil {
		t.Fatalf("%s: %v", event, err)
	}
	out, err := Render(kind, event, r)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestHookOutputShapes(t *testing.T) {
	f := &fakeTerm{state: "working"}
	e := fixture(t, f, "m1")
	out := hook(t, e, core.Codex, EventPostTool, HookInput{})
	var post struct {
		HookSpecificOutput struct {
			HookEventName     string `json:"hookEventName"`
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal([]byte(out), &post); err != nil || post.HookSpecificOutput.HookEventName != "PostToolUse" || !strings.Contains(post.HookSpecificOutput.AdditionalContext, "1 unread") {
		t.Fatalf("post-tool output %q: %v", out, err)
	}
	if out := hook(t, e, core.Codex, EventPostTool, HookInput{}); out != "" {
		t.Fatalf("announced mail repeated: %q", out)
	}
	out = hook(t, e, core.Codex, EventStop, HookInput{})
	var stop struct{ Decision, Reason string }
	if json.Unmarshal([]byte(out), &stop) != nil || stop.Decision != "block" || !strings.Contains(stop.Reason, "AMQ: 1 unread from unverified.") {
		t.Fatalf("stop output %q", out)
	}
	if out := hook(t, e, core.Codex, EventStop, HookInput{StopHookActive: true}); out != "" {
		t.Fatalf("stop looped on the same mail: %q", out)
	}
}

// agyStop is the Stop payload of agy 1.6.7 as its hook reads it, recorded live
// in print and in interactive mode: continued is whether a Stop hook's
// {"decision":"continue"} started the model call that now ends.
func agyStop(t *testing.T, continued bool) HookInput {
	t.Helper()
	n := 0
	if continued {
		n = 1
	}
	payload := fmt.Sprintf(`{"artifactDirectoryPath":"/home/u/.gemini/antigravity-cli/brain/c1","continuationActive":%t,"cwd":"/work","error":"",`+
		`"executionNum":%d,"fullyIdle":true,"hookEventName":"Stop","lastUserInput":"Reply with the single word FIRST. Use no tools.",`+
		`"terminationReason":"NO_TOOL_CALL","workspacePaths":["/work"]}`, continued, n)
	var in HookInput
	if err := json.Unmarshal([]byte(payload), &in); err != nil {
		t.Fatal(err)
	}
	return in
}

func TestAgyHookOutputShapes(t *testing.T) {
	f := &fakeTerm{state: "working"}
	e := fixture(t, f, "m1")
	rec, _, _ := e.agentAt(block)
	rec.Kind = core.Agy
	if err := putSeed(e.Store, seedOf(rec)); err != nil {
		t.Fatal(err)
	}
	// PreInvocation announces new mail as an ephemeral injected step.
	out := hook(t, e, core.Agy, EventPreInvocation, HookInput{})
	var pre struct {
		InjectSteps []struct {
			EphemeralMessage string `json:"ephemeralMessage"`
		} `json:"injectSteps"`
	}
	if json.Unmarshal([]byte(out), &pre) != nil || len(pre.InjectSteps) != 1 || !strings.Contains(pre.InjectSteps[0].EphemeralMessage, "1 unread") {
		t.Fatalf("pre-invocation output %q", out)
	}
	// Antigravity always reads JSON; nothing to say is {}.
	if out := hook(t, e, core.Agy, EventPreInvocation, HookInput{}); out != "{}\n" {
		t.Fatalf("repeated or non-JSON output: %q", out)
	}
	var stop struct{ Decision, Reason string }
	// Announced mail that is still unread holds the turn's first stop, and not
	// the stop of the turn that this hook continued.
	out = hook(t, e, core.Agy, EventStop, agyStop(t, false))
	if json.Unmarshal([]byte(out), &stop) != nil || stop.Decision != "continue" || !strings.Contains(stop.Reason, "AMQ: 1 unread from unverified.") {
		t.Fatalf("first stop with announced mail unread: %q", out)
	}
	if out := hook(t, e, core.Agy, EventStop, agyStop(t, true)); out != "{}\n" {
		t.Fatalf("stop looped on the same mail: %q", out)
	}
	// The next turn's first stop is held again.
	if out := hook(t, e, core.Agy, EventStop, agyStop(t, false)); !strings.Contains(out, `"decision":"continue"`) {
		t.Fatalf("first stop of the next turn: %q", out)
	}
	if err := os.WriteFile(filepath.Join(e.Paths.Root(), "agents", "codex", "inbox", "new", "m2.md"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A user's cancel is never overridden, even with new mail.
	if out := hook(t, e, core.Agy, EventStop, HookInput{TerminationReason: "USER_CANCELED"}); out != "{}\n" {
		t.Fatalf("cancelled stop overridden: %q", out)
	}
	// New mail holds even a stop that was continued, once.
	out = hook(t, e, core.Agy, EventStop, agyStop(t, true))
	if json.Unmarshal([]byte(out), &stop) != nil || stop.Decision != "continue" || !strings.Contains(stop.Reason, "AMQ: 2 unread from unverified.") {
		t.Fatalf("stop with new mail: %q", out)
	}
	ss, err := Render(core.Agy, EventSessionStart, Reply{Notice: "you are codex"})
	var start struct {
		InjectSteps []struct {
			SystemMessage struct {
				SystemMessage string `json:"systemMessage"`
			} `json:"systemMessage"`
		} `json:"injectSteps"`
	}
	if err != nil || json.Unmarshal([]byte(ss), &start) != nil || len(start.InjectSteps) != 1 || start.InjectSteps[0].SystemMessage.SystemMessage != "you are codex" {
		t.Fatalf("session-start output %q", ss)
	}
}

// Adoption holds the lifecycle lock for local I/O only, so a failed one is
// tried again by the very next hook, a tool call included: there is no
// back-off to wait out.
func TestAFailedAdoptionIsTriedAgainByTheNextToolCall(t *testing.T) {
	e := realAmqEnv(t, &fakeTerm{})
	inits := 0
	e.AMQ = (&amq.Fake{}).WithFail(func(op string, _ []string) error {
		if op == "init" {
			inits++
			return errors.New("amq init: signal: killed")
		}
		return nil
	})
	for i := 1; i <= 2; i++ {
		_, _ = e.Hook(context.Background(), EventPostTool, core.Codex, Location{Block: block}, HookInput{SessionID: "s1"})
		if inits != i {
			t.Fatalf("after tool call %d the mailbox was asked for %d times, want %d: a failed adoption must be retried at once", i, inits, i)
		}
	}
}

func TestPiHookFlow(t *testing.T) {
	f := &fakeTerm{state: "idle"}
	e := fixture(t, f, "m1")
	rec, _, _ := e.agentAt(block)
	rec.Kind = core.Pi
	if err := putSeed(e.Store, seedOf(rec)); err != nil {
		t.Fatal(err)
	}
	var out struct{ Notice, Inbox string }
	render := func(event string, r Reply) {
		t.Helper()
		s, err := Render(core.Pi, event, r)
		out.Notice, out.Inbox = "", ""
		if err != nil || json.Unmarshal([]byte(s), &out) != nil {
			t.Fatalf("%s render %q: %v", event, s, err)
		}
	}
	// Mail already waiting stays unannounced, so the extension's first scan
	// delivers it with a turn of its own.
	render(EventMail, Reply{})
	if out.Notice != "" {
		t.Fatal("empty reply must render as {}")
	}
	if s, _ := Render(core.Pi, EventSessionStart, Reply{Notice: "you are codex", Inbox: "/r/agents/codex/inbox/new"}); !strings.Contains(s, `"inbox":"/r/agents/codex/inbox/new"`) {
		t.Fatalf("session-start render: %q", s)
	}
	r, err := e.Hook(context.Background(), EventMail, core.Pi, Location{Block: block}, HookInput{})
	if err != nil {
		t.Fatal(err)
	}
	render(EventMail, r)
	if !strings.Contains(out.Notice, "1 unread") {
		t.Fatalf("first scan must announce waiting mail: %+v", out)
	}
	if r, _ := e.Hook(context.Background(), EventMail, core.Pi, Location{Block: block}, HookInput{Idle: true}); r.Notice != "" {
		t.Fatalf("a second scan repeated the announcement: %q", r.Notice)
	}
	// Announced, never drained, Pi idle: after RemindAfter it is told again,
	// once; a busy Pi is left alone.
	later := time.Now().Add(core.RemindAfter + time.Minute)
	e.Now = func() time.Time { return later }
	if r, _ := e.Hook(context.Background(), EventMail, core.Pi, Location{Block: block}, HookInput{}); r.Notice != "" {
		t.Fatalf("a busy Pi was reminded: %q", r.Notice)
	}
	if r, _ := e.Hook(context.Background(), EventMail, core.Pi, Location{Block: block}, HookInput{Idle: true}); !strings.Contains(r.Notice, "1 unread") {
		t.Fatalf("an idle Pi with undrained mail was not reminded: %q", r.Notice)
	}
	if r, _ := e.Hook(context.Background(), EventMail, core.Pi, Location{Block: block}, HookInput{Idle: true}); r.Notice != "" {
		t.Fatalf("the reminder repeated at once: %q", r.Notice)
	}
	e.Now = time.Now
	// Settling with the mail still unread continues the run once.
	if r, _ := e.Hook(context.Background(), EventSettle, core.Pi, Location{Block: block}, HookInput{}); !strings.Contains(r.Notice, "AMQ: 1 unread from unverified.") {
		t.Fatalf("settle must remind once: %q", r.Notice)
	}
	if r, _ := e.Hook(context.Background(), EventSettle, core.Pi, Location{Block: block}, HookInput{StopHookActive: true}); r.Notice != "" {
		t.Fatalf("settle looped: %q", r.Notice)
	}
	if len(f.writes) != 0 || len(f.keys) != 0 {
		t.Fatalf("nothing may be typed into Pi: writes=%q keys=%v", f.writes, f.keys)
	}
}

// The watchdog's layout calls. A block's size is rows[block] (0: 80x24);
// a block the app was asked to show in the overflow tab takes renderedRows.
func (f *fakeTerm) Size(_ context.Context, block string) (rex.Size, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.gone {
		return rex.Size{}, rex.ErrNotFound
	}
	if r, ok := f.rows[block]; ok {
		c := f.cols[block]
		if c == 0 {
			c = 84
		}
		return rex.Size{Columns: c, Rows: r, Owner: f.owner[block]}, nil
	}
	return rex.Size{Columns: 80, Rows: 24, Owner: f.owner[block]}, nil
}

func (f *fakeTerm) DetachBlock(_ context.Context, session, block string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.windows[block]; !ok {
		return rex.ErrNotFound
	}
	f.windows[block] = ""
	if f.detached == nil {
		f.detached = map[string]bool{}
	}
	f.detached[block] = true
	delete(f.owner, block)
	f.detaches = append(f.detaches, block)
	return nil
}

func (f *fakeTerm) ResizeBlock(_ context.Context, block string, columns, rows int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resizes = append(f.resizes, fmt.Sprintf("%s:%dx%d", block, columns, rows))
	if f.resizeErr != nil {
		return f.resizeErr
	}
	if f.resizeIgnored || f.owner[block] != "" {
		return nil
	}
	if f.boxAfterResize != "" {
		f.box = f.boxAfterResize
	}
	if f.rows == nil {
		f.rows = map[string]int{}
	}
	if f.cols == nil {
		f.cols = map[string]int{}
	}
	f.rows[block], f.cols[block] = rows, columns
	return nil
}

func (f *fakeTerm) NewTab(_ context.Context, session, label string) (string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w, b := "window:"+label, "block:"+label+"-shell"
	if f.tabs == nil {
		f.tabs = map[string]string{}
	}
	f.tabs[w] = label
	f.windows[b] = w
	f.newTabs = append(f.newTabs, w)
	return w, b, nil
}

func (f *fakeTerm) MoveBlock(_ context.Context, session, block, anchor string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.moveTries++
	if f.moveErr != nil {
		return f.moveErr
	}
	w, ok := f.windows[anchor]
	if !ok {
		return rex.ErrNotFound
	}
	f.windows[block] = w
	delete(f.detached, block)
	f.moves = append(f.moves, block+"->"+w)
	return nil
}

func (f *fakeTerm) CloseBlock(ctx context.Context, block string) error {
	f.mu.Lock()
	hangs := f.closeHangs
	f.mu.Unlock()
	if hangs {
		<-ctx.Done()
		return ctx.Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closeErr != nil {
		return f.closeErr
	}
	delete(f.windows, block)
	f.closed = append(f.closed, block)
	return nil
}

func (f *fakeTerm) Notify(_ context.Context, block, title, text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.noticeErr != nil {
		return f.noticeErr
	}
	f.notices = append(f.notices, block+": "+title+" | "+text)
	return nil
}

// KillSession ends session: its blocks are gone. A second kill finds
// nothing.
func (f *fakeTerm) KillSession(_ context.Context, session string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.killErr != nil {
		return f.killErr
	}
	if slices.Contains(f.killed, session) {
		return rex.ErrNotFound
	}
	f.killed = append(f.killed, session)
	for b, w := range f.windows {
		in, ok := f.sessions[w]
		if !ok {
			in = "session:s"
		}
		if in == session {
			delete(f.windows, b)
		}
	}
	return nil
}

// NewSplit records the launch and places a block beside the anchor; the
// test adopts it with startAs when the scenario needs a live agent.
func (f *fakeTerm) NewSplit(_ context.Context, session, anchor, label, dir string, command []string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w, ok := f.windows[anchor]
	if !ok {
		return "", rex.ErrNotFound
	}
	id := fmt.Sprintf("block:launch-%d", len(f.launches)+1)
	f.windows[id] = w
	f.launches = append(f.launches, launch{Block: id, Window: w, Label: label, Dir: dir, Command: command})
	return id, nil
}

// NewWindow records the launch in a new tab of session, labelled tab:
// window:launch-<n> holding block:launch-<n>.
func (f *fakeTerm) NewWindow(_ context.Context, session, tab, label, dir string, command []string) (string, string, error) {
	f.mu.Lock()
	n := len(f.launches) + 1
	w, id := fmt.Sprintf("window:launch-%d", n), fmt.Sprintf("block:launch-%d", n)
	if f.windows == nil {
		f.windows = map[string]string{}
	}
	if f.tabs == nil {
		f.tabs = map[string]string{}
	}
	if f.sessions == nil {
		f.sessions = map[string]string{}
	}
	if f.blockLabels == nil {
		f.blockLabels = map[string]string{}
	}
	f.windows[id], f.tabs[w], f.sessions[w], f.blockLabels[id] = w, tab, session, label
	f.newTabs = append(f.newTabs, w)
	l := launch{Block: id, Window: w, Label: label, Dir: dir, Command: command}
	f.launches = append(f.launches, l)
	started := f.started
	f.mu.Unlock()
	if started != nil {
		started(l)
	}
	if err := f.launchThenFail; err != nil {
		return "", "", err
	}
	return w, id, nil
}

// NewSession creates session:epic-<n>; pane i of it is block:epic-<n>-<i>
// in window:epic-<n>-<i>.
func (f *fakeTerm) NewSession(_ context.Context, label string, panes []rex.Pane) (string, []string, []string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.creating != nil {
		f.creating()
	}
	if f.newSessionErr != nil {
		return "", nil, nil, f.newSessionErr
	}
	f.sessions_ = append(f.sessions_, fakeSession{label: label, panes: panes})
	n := len(f.sessions_)
	session := fmt.Sprintf("session:epic-%d", n)
	if f.sessionLabels == nil {
		f.sessionLabels = map[string]string{}
	}
	f.sessionLabels[session] = label
	var windows, blocks []string
	for i, p := range panes {
		w, b := fmt.Sprintf("window:epic-%d-%d", n, i+1), fmt.Sprintf("block:epic-%d-%d", n, i+1)
		if f.windows == nil {
			f.windows = map[string]string{}
		}
		if f.tabs == nil {
			f.tabs = map[string]string{}
		}
		if f.sessions == nil {
			f.sessions = map[string]string{}
		}
		if f.blockLabels == nil {
			f.blockLabels = map[string]string{}
		}
		f.windows[b], f.tabs[w], f.sessions[w], f.blockLabels[b] = w, p.Tab, session, p.Label
		windows, blocks = append(windows, w), append(blocks, b)
	}
	if f.createThenFail != nil {
		return "", nil, nil, f.createThenFail
	}
	if f.sessionStarted != nil {
		started := f.sessionStarted
		f.mu.Unlock()
		defer f.mu.Lock()
		started(session, blocks)
	}
	return session, windows, blocks, nil
}

type launch struct {
	Block, Window, Label, Dir string
	Command                   []string
}
