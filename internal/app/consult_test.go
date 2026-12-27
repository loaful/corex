package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/crew"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
)

var signalChecks int

// onSignal runs as consult close signals a consult's process; a test sets
// it to race the close or refuse the signal.
var onSignal func(pid int) error

// claudeScreen is Claude Code's screen with its input box holding box.
func claudeScreen(t *testing.T, box string) string {
	t.Helper()
	name := "claude-empty.ansi"
	if box != "" {
		name = "claude-draft.ansi"
	}
	b, err := os.ReadFile(filepath.Join("..", "detect", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// consultWorld is a Hub whose session session:s holds the personal agent of
// block:a; personal returns it as the Operator.
func consultWorld(t *testing.T) (e Env, term *fakeTerm, hubDir string, personal Operator) {
	t.Helper()
	e, term, hubDir = hubWorld(t)
	e.TranscriptHome = t.TempDir()
	e.FenceDir = filepath.Join(t.TempDir(), "fence")
	e.AgentFenceDir = filepath.Join(t.TempDir(), "agents")
	trustTemp(t, e)
	hookAs(t, e, term, "block:a", "s1", "", HookInput{})
	rec, ok, err := e.agentAt("block:a")
	if err != nil || !ok || rec.Role != core.PersonalRole {
		t.Fatalf("the personal agent: %+v %v %v", rec, ok, err)
	}
	// Ending a consult's process ends it for real (the orphan dies) and,
	// as Rex does once its program exits, removes the block it was the
	// foreground of; onSignal, when set, runs first and may refuse.
	prev := signalProcess
	t.Cleanup(func() { signalProcess = prev })
	signalProcess = func(pid int, sig syscall.Signal) error {
		if onSignal != nil {
			if err := onSignal(pid); err != nil {
				return err
			}
		}
		if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
			return err
		}
		for i := 0; i < 100 && syscall.Kill(pid, 0) == nil; i++ {
			_, _ = syscall.Wait4(pid, nil, syscall.WNOHANG, nil)
			time.Sleep(10 * time.Millisecond)
		}
		term.mu.Lock()
		for b, fg := range term.fgs {
			if fg.PID == pid {
				delete(term.windows, b)
				term.closed = append(term.closed, b)
			}
		}
		term.mu.Unlock()
		return nil
	}
	onSignal = nil
	// Each consult's tab shows an empty Claude Code box.
	term.mu.Lock()
	if term.screens == nil {
		term.screens = map[string]string{}
	}
	term.started = func(l launch) {
		term.mu.Lock()
		term.screens[l.Block] = claudeScreen(t, "")
		term.mu.Unlock()
	}
	term.mu.Unlock()
	return e, term, hubDir, Operator{Agent: &rec, Loc: Location{Server: fakeServer, Block: "block:a"}}
}

func openConsult(t *testing.T, e Env, op Operator, name string, extra ...func(*ConsultRequest)) ConsultResult {
	t.Helper()
	r := ConsultRequest{Name: name, Harness: "claude", Asked: "ask about " + name, OpID: "op:" + name}
	for _, f := range extra {
		f(&r)
	}
	res, err := e.OpenConsult(context.Background(), op, r)
	if err != nil {
		t.Fatalf("consult open %s: %v", name, err)
	}
	return res
}

// startConsult runs res's bootstrap as a real process of its own (pid) and
// adopts it there, as the harness's first hook would, under that ancestry.
func startConsult(t *testing.T, e *Env, term *fakeTerm, res ConsultResult, session string) (agent, int) {
	t.Helper()
	pid := orphan(t)
	if err := e.bindConsultProcess(context.Background(), res.Receipt(), pid); err != nil {
		t.Fatal(err)
	}
	term.mu.Lock()
	term.fgs[res.Block] = rex.Process{PID: pid, Name: string(res.Harness), Cwd: res.Cwd}
	term.label = core.ConsultantRole + " | x"
	term.mu.Unlock()
	defer func() {
		term.mu.Lock()
		term.label = ""
		term.mu.Unlock()
	}()
	prev := e.Ancestors
	e.Ancestors = func() ([]proc, error) { return []proc{{PID: pid}}, nil }
	defer func() { e.Ancestors = prev }()
	a, err := asAgent(*e, pid).Adopt(context.Background(), Location{Block: res.Block}, res.Harness, HookInput{SessionID: session, AgentPID: pid, Consult: res.Receipt()})
	if err != nil {
		t.Fatalf("adopt the consultant: %v", err)
	}
	t.Cleanup(func() { _, _ = e.AMQ.RetireHandle(context.Background(), e.Paths.Root(), string(a.Agent.Handle)) })
	return a.Agent, pid
}

func faultOf(err error) (fault.Code, string) {
	f, ok := fault.As(err)
	if !ok {
		return "", ""
	}
	reason, _ := f.Details["reason"].(string)
	return f.Code, reason
}

// The host is the caller's own Hub session for a personal agent, the pane's
// for a shell in a Hub session, --session's, or the one live Hub session of
// the Hub; none is not_found (exit 4, no_hub_session) and several a
// conflict (exit 5) naming them; a refusal launches nothing.
func TestConsultHostSelection(t *testing.T) {
	e, term, hubDir, personal := consultWorld(t)
	ctx := context.Background()
	if res := openConsult(t, e, personal, "own"); res.SessionID != "session:s" || res.OwnerHandle != personal.Agent.Handle || res.Status != ConsultLaunched {
		t.Fatalf("a personal agent's own Hub: %+v", res)
	}
	if l := term.launches[0]; term.windows[l.Block] == term.windows["block:a"] || !slices.Contains(term.newTabs, l.Window) {
		t.Fatalf("the consult did not get a tab of its own in the Hub session: %+v", l)
	}
	// A shell in a Hub session's pane (no agent in it).
	shell := Operator{Loc: Location{Server: fakeServer, Block: "block:b"}}
	if res := openConsult(t, e, shell, "shell"); res.SessionID != "session:s" || res.OwnerHandle != "" {
		t.Fatalf("a shell in the Hub session: %+v", res)
	}
	outside := Operator{}
	if res := openConsult(t, e, outside, "unique"); res.SessionID != "session:s" {
		t.Fatalf("the one live Hub session: %+v", res)
	}
	if res := openConsult(t, e, outside, "named", func(r *ConsultRequest) { r.Session = "session:s" }); res.SessionID != "session:s" {
		t.Fatalf("--session: %+v", res)
	}
	launched := len(term.launches)

	// Several: exit 5 with both ids.
	putHub(t, e, "session:t", core.NewHubKey(fakeServer, hubDir))
	_, err := e.OpenConsult(ctx, outside, ConsultRequest{Name: "two", Harness: "claude", Asked: "x"})
	if code, reason := faultOf(err); code != fault.Conflict || fault.ExitCode(code) != 5 || reason != "several_hub_sessions" {
		t.Fatalf("several Hub sessions: %v", err)
	}
	if f, _ := fault.As(err); !slices.Equal(f.Details["candidates"].([]string), []string{"session:s", "session:t"}) {
		t.Errorf("candidates %v", f.Details["candidates"])
	}
	// None: another Hub, or a session that is no live Hub's.
	for name, r := range map[string]ConsultRequest{
		"no Hub session": {Name: "none", Harness: "claude", Asked: "x", Hub: t.TempDir()},
		"not a Hub's":    {Name: "none", Harness: "claude", Asked: "x", Session: "session:nope"},
	} {
		_, err := e.OpenConsult(ctx, outside, r)
		if code, reason := faultOf(err); code != fault.NotFound || fault.ExitCode(code) != 4 || reason != "no_hub_session" || !errors.Is(err, ErrNoHubSession) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if len(term.launches) != launched || len(term.sessions_) != 0 {
		t.Fatalf("a refused consult launched %d tabs, %d sessions", len(term.launches)-launched, len(term.sessions_))
	}
	if p, ok, _ := e.Store.SessionPolicy("session:s"); !ok || !p.Hub() {
		t.Fatalf("the Hub's policy changed: %+v", p)
	}
}

// One op id is one consultation: the same request replays it, even closed;
// another request under it is a conflict; a launch whose reply was lost
// fails closed; two op ids are two consultations.
func TestConsultReceiptReplay(t *testing.T) {
	e, term, _, personal := consultWorld(t)
	ctx := context.Background()
	first := openConsult(t, e, personal, "q")
	again := openConsult(t, e, personal, "q")
	if !again.Replayed || again.Block != first.Block || len(term.launches) != 1 {
		t.Fatalf("replay %+v of %+v, %d launches", again, first, len(term.launches))
	}
	_, err := e.OpenConsult(ctx, personal, ConsultRequest{Name: "q", Harness: "claude", Asked: "another question", OpID: "op:q"})
	if code, reason := faultOf(err); code != fault.Conflict || reason != "op_id_reused" {
		t.Fatalf("another request under the op id: %v", err)
	}
	other := openConsult(t, e, personal, "q", func(r *ConsultRequest) { r.OpID = "op:q2" })
	if other.Block == first.Block || len(term.launches) != 2 {
		t.Fatalf("two op ids gave one consult: %+v", other)
	}
	// After close, the same op id still replays, and opens nothing.
	pid := orphan(t)
	if err := e.bindConsultProcess(ctx, first.Receipt(), pid); err != nil {
		t.Fatal(err)
	}
	term.mu.Lock()
	term.fgs[first.Block] = rex.Process{PID: pid, Name: "claude"}
	term.mu.Unlock()
	if _, err := e.CloseConsult(ctx, personal, first.Block, false, false); err != nil {
		t.Fatalf("close an unadopted consult by block: %v", err)
	}
	if res := openConsult(t, e, personal, "q"); !res.Replayed || res.Status != store.ConsultClosed || len(term.launches) != 2 {
		t.Fatalf("replay after close: %+v, %d launches", res, len(term.launches))
	}
	// A lost reply: Rex opened the tab, the reply never came.
	term.mu.Lock()
	term.launchThenFail = errors.New("rex timed out")
	term.mu.Unlock()
	if _, err := e.OpenConsult(ctx, personal, ConsultRequest{Name: "lost", Harness: "claude", Asked: "x", OpID: "op:lost"}); err == nil {
		t.Fatal("a lost reply reported a consult")
	}
	term.mu.Lock()
	term.launchThenFail = nil
	term.mu.Unlock()
	_, err = e.OpenConsult(ctx, personal, ConsultRequest{Name: "lost", Harness: "claude", Asked: "x", OpID: "op:lost"})
	if code, reason := faultOf(err); code != fault.Conflict || reason != "uncertain_binding" {
		t.Fatalf("a retry after a lost reply: %v", err)
	}
	if len(term.launches) != 3 {
		t.Fatalf("a retry after a lost reply opened another tab: %d launches", len(term.launches))
	}
}

// Close checks the binding, then activity, and only then departs: a busy
// consultant is refused unless forced, a replaced foreground or a moved
// block even when forced, and a refused close leaves the agent adopted and
// running. Closing one of two consults leaves the other and the personal
// tab; an unadopted one closes by its block.
func TestConsultClose(t *testing.T) {
	e, term, _, personal := consultWorld(t)
	ctx := context.Background()
	one, two := openConsult(t, e, personal, "one"), openConsult(t, e, personal, "two")
	c1, pid1 := startConsult(t, &e, term, one, "c1")
	c2, _ := startConsult(t, &e, term, two, "c2")
	if c1.Role != core.ConsultantRole || c2.Role != core.ConsultantRole {
		t.Fatalf("roles %q %q", c1.Role, c2.Role)
	}
	stillUp := func(what string, h core.Handle) {
		t.Helper()
		if r := recordNamed(t, e, h); !r.Live() || !r.Adopted() || r.Role != core.ConsultantRole {
			t.Fatalf("%s: the consultant was detached: %+v", what, r)
		}
		if slices.Contains(term.closed, one.Block) {
			t.Fatalf("%s: the block closed", what)
		}
	}
	term.mu.Lock()
	term.states = map[string]rex.Status{one.Block: {State: "working"}}
	term.mu.Unlock()
	_, err := e.CloseConsult(ctx, personal, one.Block, false, false)
	if code, reason := faultOf(err); code != fault.Busy || reason != "not_at_rest" {
		t.Fatalf("a busy consultant: %v", err)
	}
	stillUp("busy", c1.Handle)
	// Another program in the foreground: refused even with --force.
	term.mu.Lock()
	term.fgs[one.Block] = rex.Process{PID: orphan(t), Name: "vim"}
	term.mu.Unlock()
	_, err = e.CloseConsult(ctx, personal, one.Block, true, false)
	if code, reason := faultOf(err); code != fault.Conflict || reason != "binding_changed" {
		t.Fatalf("a replaced foreground with --force: %v", err)
	}
	stillUp("replaced foreground", c1.Handle)
	term.mu.Lock()
	term.fgs[one.Block] = rex.Process{PID: pid1, Name: "pi"}
	// A user split beside it in its tab.
	term.windows["block:split"] = term.windows[one.Block]
	term.mu.Unlock()
	_, err = e.CloseConsult(ctx, personal, one.Block, true, false)
	if code, reason := faultOf(err); code != fault.Conflict || reason != "binding_changed" {
		t.Fatalf("a split beside it with --force: %v", err)
	}
	stillUp("split", c1.Handle)
	term.mu.Lock()
	delete(term.windows, "block:split")
	// Moved out of its tab.
	w := term.windows[one.Block]
	term.windows[one.Block] = "window:1"
	term.mu.Unlock()
	_, err = e.CloseConsult(ctx, personal, one.Block, true, false)
	if code, reason := faultOf(err); code != fault.Conflict || reason != "binding_changed" {
		t.Fatalf("a moved block with --force: %v", err)
	}
	stillUp("moved", c1.Handle)
	term.mu.Lock()
	term.windows[one.Block] = w
	term.mu.Unlock()
	// Forced past the activity: closed, only that block.
	res, err := e.CloseConsult(ctx, personal, one.Block, true, false)
	if err != nil || res.Action != "closed" || res.Pane != PaneClosed || !slices.Equal(term.closed, []string{one.Block}) {
		t.Fatalf("forced close: %+v %v, closed %v", res, err, term.closed)
	}
	if r := recordNamed(t, e, c1.Handle); r.Live() {
		t.Fatalf("closed, yet live: %+v", r)
	}
	if r := recordNamed(t, e, c2.Handle); !r.Live() {
		t.Fatal("the other consult went with it")
	}
	if r, _, _ := e.agentAt("block:a"); !r.Live() || r.Role != core.PersonalRole {
		t.Fatal("the personal agent went with it")
	}
	if len(term.killed) != 0 {
		t.Fatalf("a session was killed: %v", term.killed)
	}
	// Again: already closed, nothing more.
	if res, err := e.CloseConsult(ctx, personal, one.Block, false, false); err != nil || res.Action != "already_closed" {
		t.Fatalf("a second close: %+v %v", res, err)
	}
	// An unadopted consult whose harness runs closes by its block; one
	// whose bootstrap never bound its process is refused: what its tab
	// shows is unproven.
	three := openConsult(t, e, personal, "three")
	if _, err := e.CloseConsult(ctx, personal, three.Block, true, false); func() bool { c, r := faultOf(err); return c != fault.Conflict || r != "binding_changed" }() {
		t.Fatalf("a consult that never bound its process: %v", err)
	}
	pid3 := orphan(t)
	if err := e.bindConsultProcess(ctx, three.Receipt(), pid3); err != nil {
		t.Fatal(err)
	}
	term.mu.Lock()
	term.fgs[three.Block] = rex.Process{PID: pid3, Name: "claude"}
	term.mu.Unlock()
	if res, err := e.CloseConsult(ctx, personal, three.Block, false, false); err != nil || res.Action != "closed" || !slices.Contains(term.closed, three.Block) {
		t.Fatalf("an unadopted consult: %+v %v", res, err)
	}
	// Its harness exits on its own: the tab is gone, the consult exited.
	term.mu.Lock()
	delete(term.windows, two.Block)
	term.closed = append(term.closed, two.Block)
	term.mu.Unlock()
	if res, err := e.CloseConsult(ctx, personal, two.Block, false, false); err != nil || res.Action != "exited" {
		t.Fatalf("a consult whose tab is gone: %+v %v", res, err)
	}
	if _, err := e.CloseConsult(ctx, personal, "block:nope", false, false); !errors.Is(err, ErrRefused) && func() bool { c, _ := faultOf(err); return c != fault.NotFound }() {
		t.Fatalf("an unknown block: %v", err)
	}
	list, _, err := e.ListConsults(ctx, personal, "", true)
	if err != nil || len(list) != 3 {
		t.Fatalf("list --include-closed: %+v %v", list, err)
	}
	if open, _, _ := e.ListConsults(ctx, personal, "", false); len(open) != 0 {
		t.Fatalf("list of open consults: %+v", open)
	}
}

// A consult's processes are fenced from the Operator and the user before
// its adoption, after a refused one, and after, with the environment they
// inherited or none (env -i), until it is closed; outside callers and the
// user still pass.
func TestConsultPreAdoptionGuard(t *testing.T) {
	e, term, _, personal := consultWorld(t)
	ctx := context.Background()
	res := openConsult(t, e, personal, "fenced")
	pid := orphan(t)
	if err := e.bindConsultProcess(ctx, res.Receipt(), pid); err != nil {
		t.Fatal(err)
	}
	if err := e.bindConsultProcess(ctx, res.Receipt(), orphan(t)); err == nil {
		t.Fatal("a second process bound the launch")
	}
	inherited := map[string]string{"REX_BLOCK": res.Block, "REX_SESSION": "session:s", "REX_SERVER": fakeServer, ConsultEnv: res.Receipt()}
	envs := map[string]func(string) string{
		"inherited": func(k string) string { return inherited[k] },
		"env -i":    func(string) string { return "" },
		"delegated": paneEnv("", LaneEnv, LaneDelegated),
	}
	fenced := func(when string) {
		t.Helper()
		e.Ancestors = func() ([]proc, error) { return []proc{{PID: os.Getpid()}, {PID: pid}}, nil }
		defer func() { e.Ancestors = nil }()
		for name, getenv := range envs {
			for gate, err := range map[string]error{"operator": e.OperatorGate(getenv, core.NoSelfReads), "member": e.OperatorGate(getenv, core.MemberSelfReads)} {
				if code, reason := faultOf(err); code != fault.GuardDenied || fault.ExitCode(code) != 6 || reason != GuardConsult {
					t.Errorf("%s, %s, %s gate: %v", when, name, gate, err)
				}
			}
			if _, err := e.ResolveOperator(getenv); err == nil {
				t.Errorf("%s, %s: resolved as the Operator", when, name)
			}
			for _, skip := range []bool{false, true} {
				if _, err := e.clientOperator(getenv, skip); operatorReason(err) != GuardConsult {
					t.Errorf("%s, %s: a client program, skip permissions %v: %v", when, name, skip, err)
				}
			}
		}
	}
	fenced("before adoption")

	// A refused adoption: a hook naming another receipt.
	e.Ancestors = func() ([]proc, error) { return []proc{{PID: pid}}, nil }
	term.mu.Lock()
	term.fgs[res.Block] = rex.Process{PID: pid, Name: "pi", Cwd: res.Cwd}
	term.mu.Unlock()
	if _, err := asAgent(e, pid).Adopt(ctx, Location{Block: res.Block}, core.Pi, HookInput{SessionID: "f1", AgentPID: pid, Consult: "forged"}); err == nil {
		t.Fatal("a forged consult token was adopted")
	}
	e.Ancestors = nil
	fenced("after a refused adoption")

	// Outside callers pass: a user's shell, a Desktop agent (no agent above).
	e.Ancestors = func() ([]proc, error) { return []proc{{PID: exitedPID}}, nil }
	for name, getenv := range map[string]func(string) string{
		"the user's shell": func(string) string { return "" },
		"a Desktop agent":  func(k string) string { return map[string]string{"CODEX_THREAD_ID": "desktop"}[k] },
	} {
		if err := e.OperatorGate(getenv, core.NoSelfReads); err != nil {
			t.Errorf("%s refused as the Operator: %v", name, err)
		}
	}
	e.Ancestors = nil

	// Another state directory (COREX_HOME moved) reads the same
	// registry: the fence holds.
	other := e
	other.Paths = store.Paths{Home: t.TempDir()}
	other.Store = store.Store{P: other.Paths}
	other.Ancestors = func() ([]proc, error) { return []proc{{PID: os.Getpid()}, {PID: pid}}, nil }
	if code, reason := faultOf(other.OperatorGate(func(string) string { return "" }, core.NoSelfReads)); code != fault.GuardDenied || reason != GuardConsult {
		t.Errorf("another state directory escaped the fence: %s %s", code, reason)
	}
	// An unreadable ancestry is refused, not taken for the user.
	other.Ancestors = func() ([]proc, error) { return nil, errors.New("sysctl failed") }
	if code, reason := faultOf(other.fenceConsult()); code != fault.GuardDenied || reason != GuardConsult {
		t.Errorf("an unreadable ancestry passed the fence: %s %s", code, reason)
	}
	// Its tab goes (the user closed it) while a child of its process lives
	// on: once the consult is closed, that process is still the consult's.
	term.mu.Lock()
	delete(term.windows, res.Block)
	term.closed = append(term.closed, res.Block)
	term.mu.Unlock()
	if r, err := e.CloseConsult(ctx, personal, res.Block, true, false); err != nil || r.Action != "exited" {
		t.Fatalf("close after the tab went: %+v %v", r, err)
	}
	fenced("after its consult closed")
}

// A consultant and the personal agents of its Hub mail each other through
// both gates: its summary to its opener, a second personal agent's question
// and its reply. Sibling consultants and a worker stay refused, new sends to
// a closed consultant are refused, and what it sent before its close stays
// drainable. Nothing reaches the Hub's inbox or a link.
func TestConsultMail(t *testing.T) {
	e, term, _, personal := consultWorld(t)
	ctx := context.Background()
	// A second personal agent of the Hub, in another tab of its session.
	hookAs(t, e, term, "block:b", "s2", "", HookInput{})
	second, _, _ := e.agentAt("block:b")
	if second.Role != core.PersonalRole {
		t.Fatalf("second personal: %+v", second)
	}
	one, two := openConsult(t, e, personal, "one"), openConsult(t, e, personal, "two")
	c1, _ := startConsult(t, &e, term, one, "c1")
	c2, _ := startConsult(t, &e, term, two, "c2")
	key, _ := e.hubOfSession("session:s")
	inboxBefore, _ := e.Store.HubInbox(string(key))
	linksBefore, _ := e.Store.Links()
	admitted := func(h core.Handle, want int) []string {
		t.Helper()
		kept, err := e.admit(ctx, recordNamed(t, e, h))
		if err != nil || len(kept) != want {
			t.Fatalf("%s admitted %v %v, want %d", h, kept, err, want)
		}
		return kept
	}
	refused := func(err error) bool { return errors.Is(err, ErrRefused) }

	sum, err := managedSend(t, e, one.Block, "send", "--to", string(personal.Agent.Handle), "--kind", "status", "--notify", "wake", "--subject", "summary", "--body", "the decision")
	if err != nil {
		t.Fatalf("summary to the opener: %v", err)
	}
	admitted(personal.Agent.Handle, 1)
	q, err := managedSend(t, e, "block:b", "send", "--to", string(c1.Handle), "--kind", "question", "--subject", "why", "--body", "why so?")
	if err != nil {
		t.Fatalf("a second personal agent asks: %v", err)
	}
	if kept := admitted(c1.Handle, 1); kept[0] != q["id"] {
		t.Fatalf("the consultant kept %v", kept)
	}
	if _, err := managedSend(t, e, one.Block, "reply", "--id", q["id"].(string), "--body", "because"); err != nil {
		t.Fatalf("the consultant replies: %v", err)
	}
	admitted(second.Handle, 1)
	// Siblings and a worker.
	if _, err := managedSend(t, e, one.Block, "send", "--to", string(c2.Handle), "--subject", "s", "--body", "b"); !refused(err) {
		t.Errorf("consultant to consultant: %v", err)
	}
	put(t, e, seed{Handle: "codex-30", Kind: core.Codex, Role: "implementer", SessionID: "session:e", AgentPID: os.Getpid()})
	if err := e.AMQ.EnsureMailbox(ctx, e.Paths.Root(), "codex-30"); err != nil {
		t.Fatal(err)
	}
	if _, err := managedSend(t, e, one.Block, "send", "--to", "codex-30", "--subject", "s", "--body", "b"); !refused(err) {
		t.Errorf("consultant to a worker: %v", err)
	}
	if ids, _ := amq.Unread(e.Paths.Root(), string(c2.Handle)); len(ids) != 0 {
		t.Errorf("the sibling got mail %v", ids)
	}
	// Last send, close, first drain.
	last, err := managedSend(t, e, one.Block, "send", "--to", string(personal.Agent.Handle), "--subject", "final", "--body", "last word")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.CloseConsult(ctx, personal, one.Block, true, false); err != nil {
		t.Fatal(err)
	}
	if kept := admitted(personal.Agent.Handle, 2); !slices.Contains(kept, last["id"].(string)) || !slices.Contains(kept, sum["id"].(string)) {
		t.Fatalf("pre-close mail not drainable after close: %v", kept)
	}
	if _, err := managedSend(t, e, "block:a", "send", "--to", string(c1.Handle), "--subject", "s", "--body", "still there?"); !refused(err) {
		t.Errorf("a new send to a closed consultant: %v", err)
	}
	inboxAfter, _ := e.Store.HubInbox(string(key))
	linksAfter, _ := e.Store.Links()
	if len(inboxAfter) != len(inboxBefore) || len(linksAfter) != len(linksBefore) {
		t.Errorf("a consult touched the Hub inbox (%d -> %d) or links (%d -> %d)", len(inboxBefore), len(inboxAfter), len(linksBefore), len(linksAfter))
	}
	if strings.Contains(core.SessionNotice(c1.Handle, core.ConsultantRole, "/x/corex", ""), "skill show session") {
		t.Error("a consultant is pointed at starting peers")
	}
}

// Review S2-1, S2-4, S2-5: a close needs a proven binding and an at-rest
// harness, adopted or not; a failed close leaves the consultant adopted
// and the receipt open, and a retry finishes it.
func TestConsultCloseNeedsProof(t *testing.T) {
	e, term, _, personal := consultWorld(t)
	ctx := context.Background()
	refused := func(what string, err error, code fault.Code, reason string) {
		t.Helper()
		if c, r := faultOf(err); c != code || r != reason {
			t.Fatalf("%s: %v", what, err)
		}
	}
	// Bound but its bootstrap never ran, an editor in the tab: refused even
	// with --force.
	one := openConsult(t, e, personal, "one")
	for _, fg := range []rex.Process{{PID: orphan(t), Name: "vim"}, {}} {
		term.mu.Lock()
		term.fgs[one.Block] = fg
		term.mu.Unlock()
		_, err := e.CloseConsult(ctx, personal, one.Block, true, false)
		refused(fmt.Sprintf("an unproven foreground %+v", fg), err, fault.Conflict, "binding_changed")
		if slices.Contains(term.closed, one.Block) {
			t.Fatal("an unproven tab was closed")
		}
	}
	// A tab whose layout cannot be read: refused.
	c1, _ := startConsult(t, &e, term, one, "c1")
	term.mu.Lock()
	term.listErr = errors.New("rex timed out")
	term.mu.Unlock()
	if _, err := e.CloseConsult(ctx, personal, one.Block, true, false); err == nil {
		t.Fatal("closed with the tab's layout unknown")
	}
	term.mu.Lock()
	term.listErr = nil
	term.mu.Unlock()
	// A bound, unadopted harness that works: busy unless forced.
	two := openConsult(t, e, personal, "two")
	pid2 := orphan(t)
	if err := e.bindConsultProcess(ctx, two.Receipt(), pid2); err != nil {
		t.Fatal(err)
	}
	term.mu.Lock()
	term.fgs[two.Block] = rex.Process{PID: pid2, Name: "claude"}
	term.states = map[string]rex.Status{two.Block: {State: "working"}}
	term.mu.Unlock()
	_, err := e.CloseConsult(ctx, personal, two.Block, false, false)
	refused("a working unadopted harness", err, fault.Busy, "not_at_rest")
	// The process cannot be signalled: nothing changes; a retry finishes it.
	onSignal = func(int) error { return syscall.EPERM }
	if _, err := e.CloseConsult(ctx, personal, one.Block, true, false); err == nil {
		t.Fatal("a failed close reported success")
	}
	if r := recordNamed(t, e, c1.Handle); !r.Live() || !r.Adopted() {
		t.Fatalf("a failed close detached the consultant: %+v", r)
	}
	if rc, _, _ := e.Store.Consult(one.Receipt()); !rc.Open() {
		t.Fatalf("a failed close stamped the receipt: %+v", rc)
	}
	onSignal = nil
	if res, err := e.CloseConsult(ctx, personal, one.Block, true, false); err != nil || res.Action != "closed" {
		t.Fatalf("the retry: %+v %v", res, err)
	}
	if r := recordNamed(t, e, c1.Handle); r.Live() {
		t.Fatal("closed, yet live")
	}
}

// Review S2-2: adoption needs a receipt Rex confirmed for that very block,
// on the receipt's harness; an unbound receipt admits nobody.
func TestConsultAdoptionNeedsTheBoundBlock(t *testing.T) {
	e, term, _, personal := consultWorld(t)
	ctx := context.Background()
	res := openConsult(t, e, personal, "q")
	pid := orphan(t)
	if err := e.bindConsultProcess(ctx, res.Receipt(), pid); err != nil {
		t.Fatal(err)
	}
	e.Ancestors = func() ([]proc, error) { return []proc{{PID: pid}}, nil }
	defer func() { e.Ancestors = nil }()
	term.mu.Lock()
	term.fgs["block:b"] = rex.Process{PID: pid, Name: "claude"}
	term.fgs[res.Block] = rex.Process{PID: pid, Name: "claude"}
	term.mu.Unlock()
	for name, c := range map[string]struct {
		block string
		kind  core.Kind
	}{
		"another block of the session": {"block:b", core.Claude},
		"another harness":              {res.Block, core.Pi},
	} {
		if _, err := asAgent(e, pid).Adopt(ctx, Location{Block: c.block}, c.kind, HookInput{SessionID: "x-" + name, AgentPID: pid, Consult: res.Receipt()}); err == nil {
			t.Errorf("%s: adopted", name)
		}
	}
	// A pending receipt (Rex's reply lost): nobody is adopted from it.
	term.mu.Lock()
	term.launchThenFail = errors.New("rex timed out")
	term.mu.Unlock()
	if _, err := e.OpenConsult(ctx, personal, ConsultRequest{Name: "lost", Harness: "claude", Asked: "x", OpID: "op:lost"}); err == nil {
		t.Fatal("a lost reply opened a consult")
	}
	term.mu.Lock()
	term.launchThenFail = nil
	l := term.launches[len(term.launches)-1]
	term.mu.Unlock()
	rs, _ := e.Store.Consults()
	lost := rs[len(rs)-1]
	if lost.Bound() || lost.State != store.ConsultPending {
		t.Fatalf("lost receipt %+v", lost)
	}
	if err := e.bindConsultProcess(ctx, lost.ID, orphan(t)); err != nil {
		t.Fatal(err)
	}
	lost, _, _ = e.Store.Consult(lost.ID)
	// Even when it names the tab Rex opened (a guess the adapter never
	// makes), a pending receipt admits nobody.
	lost.Window, lost.Block = l.Window, l.Block
	if err := e.Store.PutConsult(lost); err != nil {
		t.Fatal(err)
	}
	e.Ancestors = func() ([]proc, error) { return []proc{{PID: lost.Process.PID}}, nil }
	term.mu.Lock()
	term.fgs[l.Block] = rex.Process{PID: lost.Process.PID, Name: "claude"}
	term.mu.Unlock()
	if _, err := asAgent(e, lost.Process.PID).Adopt(ctx, Location{Block: l.Block}, core.Claude, HookInput{SessionID: "lost", AgentPID: lost.Process.PID, Consult: lost.ID}); err == nil {
		t.Fatal("an unbound receipt admitted its tab's agent")
	}
}

// Review S2-6, S2-7, S2-8, S2-9: an outside Operator closes a consult it
// opened in another Hub; replay is checked against the caller's host and
// a pending receipt fails closed; a dry run writes nothing; the launch
// runs delegated.
func TestConsultOpenAndCloseContracts(t *testing.T) {
	e, term, hubDir, personal := consultWorld(t)
	ctx := context.Background()
	// A second Hub, with its own live session.
	second := t.TempDir()
	putHub(t, e, "session:t", core.NewHubKey(fakeServer, physical(t, second)))
	outside := Operator{}
	res, err := e.OpenConsult(ctx, outside, ConsultRequest{Name: "x", Harness: "claude", Asked: "x", Hub: second, OpID: "op:x"})
	if err != nil || res.SessionID != "session:t" {
		t.Fatalf("open in the second Hub: %+v %v", res, err)
	}
	if l := term.launches[len(term.launches)-1]; !lanePrefix(l.Command) {
		t.Errorf("the consult does not run in the delegated lane: %q", l.Command)
	}
	pid := orphan(t)
	if err := e.bindConsultProcess(ctx, res.Receipt(), pid); err != nil {
		t.Fatal(err)
	}
	term.mu.Lock()
	term.fgs[res.Block] = rex.Process{PID: pid, Name: "claude"}
	term.mu.Unlock()
	if r, err := e.CloseConsult(ctx, outside, res.Block, false, false); err != nil || r.Action != "closed" {
		t.Fatalf("an outside Operator closes the consult it opened in another Hub: %+v %v", r, err)
	}
	// The personal agent of the first Hub may not close another Hub's.
	other, _ := e.OpenConsult(ctx, outside, ConsultRequest{Name: "y", Harness: "claude", Asked: "y", Hub: second})
	if _, err := e.CloseConsult(ctx, personal, other.Block, true, false); func() bool { c, _ := faultOf(err); return c != fault.NotFound }() {
		t.Errorf("a personal agent closed another Hub's consult: %v", err)
	}
	// Replay from another host is no replay.
	if _, err := e.OpenConsult(ctx, personal, ConsultRequest{Name: "x", Harness: "claude", Asked: "x", Hub: second, OpID: "op:x"}); func() bool { c, r := faultOf(err); return c != fault.Conflict || r != "op_id_reused" }() {
		t.Errorf("another host replayed the op: %v", err)
	}
	// A receipt left pending (the open died before Rex replied).
	if err := e.Store.PutConsult(store.ConsultReceipt{ID: "pend", OpID: "op:pend", RequestHash: requestHash(consultIdentity{"p", "", "claude", "p", "p", "", ""}),
		State: store.ConsultPending, Server: fakeServer, SessionID: "session:s", Hub: core.NewHubKey(fakeServer, hubDir), Harness: core.Claude, Name: "p"}); err != nil {
		t.Fatal(err)
	}
	launched := len(term.launches)
	if _, err := e.OpenConsult(ctx, personal, ConsultRequest{Name: "p", Harness: "claude", Asked: "p", OpID: "op:pend"}); func() bool { c, r := faultOf(err); return c != fault.Conflict || r != "uncertain_binding" }() {
		t.Errorf("a pending receipt replayed: %v", err)
	}
	if len(term.launches) != launched {
		t.Error("a pending receipt's retry launched")
	}
	// Dry runs write nothing.
	before := settledState(t, e)
	if r, err := e.OpenConsult(ctx, personal, ConsultRequest{Name: "d", Harness: "claude", Asked: "d", Cwd: t.TempDir(), DryRun: true}); err != nil || !r.DryRun {
		t.Fatalf("dry open: %+v %v", r, err)
	} else if want := mustRoute(t, e, r.Cwd, core.ConsultantRole).Launch(core.Claude); r.Model != want.Model || r.Effort != want.Effort || r.Model == "" {
		t.Errorf("dry open launches on %q %q, want the consultant's routing on claude %+v", r.Model, r.Effort, want)
	}
	gone := openConsult(t, e, personal, "gone")
	before = settledState(t, e)
	term.mu.Lock()
	delete(term.windows, gone.Block)
	term.closed = append(term.closed, gone.Block)
	term.mu.Unlock()
	if r, err := e.CloseConsult(ctx, personal, gone.Block, false, true); err != nil || !r.DryRun {
		t.Fatalf("dry close: %+v %v", r, err)
	}
	sameState(t, "consult close --dry-run", before, stateFiles(t, e))
}

// Review S2-10: a Rex call that stalls during consult open or close holds
// no global lock: hooks still take the lifecycle lock meanwhile.
func TestConsultHoldsNoGlobalLockAcrossRex(t *testing.T) {
	e, term, _, personal := consultWorld(t)
	ctx := context.Background()
	one := openConsult(t, e, personal, "one")
	startConsult(t, &e, term, one, "c1")
	free := func(what string) {
		t.Helper()
		lctx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		unlock, err := e.Store.LockLifecycle(lctx)
		if err != nil {
			t.Errorf("%s holds the lifecycle lock: %v", what, err)
			return
		}
		unlock()
	}
	term.mu.Lock()
	term.closeHangs = true
	term.started = func(launch) { free("consult open's NewWindow") }
	term.mu.Unlock()
	openConsult(t, e, personal, "two")
	done := make(chan struct{})
	go func() {
		cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		_, _ = e.CloseConsult(cctx, personal, one.Block, true, false)
		close(done)
	}()
	time.Sleep(200 * time.Millisecond)
	free("a stalled consult close")
	<-done
}

// Review S2 rounds 2-3: S2-1 close ends the consult's own process, so a
// move, a split, or a replaced foreground after the checks is never what is
// closed; S2-4 an adoption racing the close is departed with it.
func TestConsultCloseRaces(t *testing.T) {
	e, term, _, personal := consultWorld(t)
	ctx := context.Background()
	// A move after the binding checks, before the signal: the last check
	// right before the signal refuses, and nothing is signalled.
	mv := openConsult(t, e, personal, "moved late")
	mc, mpid := startConsult(t, &e, term, mv, "mv")
	signalled := 0
	onSignal = func(int) error { signalled++; return nil }
	signalChecksHook = func() {
		term.mu.Lock()
		term.windows[mv.Block] = term.windows["block:a"]
		term.mu.Unlock()
	}
	_, err := e.CloseConsult(ctx, personal, mv.Block, true, false)
	signalChecksHook, onSignal = nil, nil
	if c, r := faultOf(err); c != fault.Conflict || r != "binding_changed" || signalled != 0 {
		t.Fatalf("a move before the signal: %v, signalled %d", err, signalled)
	}
	if syscall.Kill(mpid, 0) != nil || !recordNamed(t, e, mc.Handle).Live() {
		t.Fatal("a moved consult was ended")
	}

	// Once the signal is sent, a move or a split cannot make anything else
	// end: only the consult's process goes.
	for name, race := range map[string]func(block string){
		"a move into the personal agent's tab": func(block string) {
			term.mu.Lock()
			term.windows[block] = term.windows["block:a"]
			term.mu.Unlock()
		},
		"a split beside it": func(block string) {
			term.mu.Lock()
			term.windows["block:split-"+block] = term.windows[block]
			term.mu.Unlock()
		},
	} {
		res := openConsult(t, e, personal, name)
		c, pid := startConsult(t, &e, term, res, "s-"+name)
		onSignal = func(int) error { race(res.Block); return nil }
		r, err := e.CloseConsult(ctx, personal, res.Block, true, false)
		onSignal = nil
		if err != nil || r.Action != "closed" {
			t.Fatalf("%s: %+v %v", name, r, err)
		}
		if syscall.Kill(pid, 0) == nil {
			t.Errorf("%s: the consult's process still runs", name)
		}
		if recordNamed(t, e, c.Handle).Live() {
			t.Errorf("%s: the consultant outlived its process", name)
		}
		term.mu.Lock()
		_, split := term.windows["block:split-"+res.Block]
		home := term.windows["block:a"] != ""
		term.mu.Unlock()
		if name == "a split beside it" && !split {
			t.Errorf("%s: the split was closed", name)
		}
		if !home {
			t.Errorf("%s: the personal agent's tab was closed", name)
		}
	}

	// A program replaced the consult in its block after the checks: its
	// process is not the consult's, so nothing is signalled or closed.
	rep := openConsult(t, e, personal, "replaced")
	_, rpid := startConsult(t, &e, term, rep, "r")
	editor := orphan(t)
	signalled = 0
	onSignal = func(pid int) error {
		signalled++
		if pid != rpid {
			t.Errorf("signalled pid %d, not the consult's %d", pid, rpid)
		}
		return nil
	}
	term.mu.Lock()
	term.fgs[rep.Block] = rex.Process{PID: editor, Name: "vim"}
	term.mu.Unlock()
	if _, err := e.CloseConsult(ctx, personal, rep.Block, true, false); func() bool { c, r := faultOf(err); return c != fault.Conflict || r != "binding_changed" }() {
		t.Fatalf("a replaced foreground: %v", err)
	}
	onSignal = nil
	if signalled != 0 || syscall.Kill(editor, 0) != nil {
		t.Fatalf("the replacement was signalled (%d) or died", signalled)
	}

	// The consult's process exits and its pid is taken by another process
	// between the checks and the signal: the incarnation check right before
	// the signal refuses, and nothing is signalled.
	gone := openConsult(t, e, personal, "reused")
	_, gpid := startConsult(t, &e, term, gone, "g")
	prevStrict := startTimeOf
	startTimeOf = func(pid int) (int64, error) {
		st, err := prevStrict(pid)
		if pid == gpid && signalChecks > 0 {
			return st + 1, err // another process now holds the pid
		}
		return st, err
	}
	signalChecks = 0
	hits := 0
	onSignal = func(int) error { hits++; return nil }
	signalChecksHook = func() { signalChecks++ }
	_, err = e.CloseConsult(ctx, personal, gone.Block, true, false)
	startTimeOf, onSignal, signalChecksHook = prevStrict, nil, nil
	if c, r := faultOf(err); c != fault.Conflict || r != "binding_changed" || hits != 0 {
		t.Fatalf("a reused pid: %v, signalled %d", err, hits)
	}

	// A first adoption racing the close: it is departed with the tab.
	two := openConsult(t, e, personal, "two")
	pid := orphan(t)
	if err := e.bindConsultProcess(ctx, two.Receipt(), pid); err != nil {
		t.Fatal(err)
	}
	term.mu.Lock()
	term.fgs[two.Block] = rex.Process{PID: pid, Name: "claude"}
	term.mu.Unlock()
	var adopted core.Handle
	onSignal = func(int) error {
		term.mu.Lock()
		term.label = core.ConsultantRole + " | x"
		term.mu.Unlock()
		prev := e.Ancestors
		e.Ancestors = func() ([]proc, error) { return []proc{{PID: pid}}, nil }
		a, err := asAgent(e, pid).Adopt(ctx, Location{Block: two.Block}, core.Claude, HookInput{SessionID: "c2", AgentPID: pid, Consult: two.Receipt()})
		e.Ancestors = prev
		term.mu.Lock()
		term.label = ""
		term.mu.Unlock()
		if err != nil {
			return err
		}
		adopted = a.Agent.Handle
		return nil
	}
	if res, err := e.CloseConsult(ctx, personal, two.Block, true, false); err != nil || res.Action != "closed" {
		t.Fatalf("close racing adoption: %+v %v", res, err)
	}
	onSignal = nil
	if adopted == "" || recordNamed(t, e, adopted).Live() {
		t.Fatalf("an adoption during close outlived its tab: %q", adopted)
	}

	// A process that ignores the hangup: reported, left running, its
	// consultant not departed, its block not closed.
	stub := openConsult(t, e, personal, "stubborn")
	cs, spid := startConsult(t, &e, term, stub, "st")
	prevFor, prevSig := consultEndFor, signalProcess
	consultEndFor = 300 * time.Millisecond
	signalProcess = func(int, syscall.Signal) error { return nil } // delivered, ignored
	_, err = e.CloseConsult(ctx, personal, stub.Block, true, false)
	signalProcess, consultEndFor = prevSig, prevFor
	if err == nil || !strings.Contains(err.Error(), "nothing proved it exited") {
		t.Fatalf("a stubborn process: %v", err)
	}
	if syscall.Kill(spid, 0) != nil || !recordNamed(t, e, cs.Handle).Live() || slices.Contains(term.closed, stub.Block) {
		t.Fatal("a stubborn consult was ended anyway")
	}

	// An idle unadopted harness with a draft in its box.
	four := openConsult(t, e, personal, "four")
	pid4 := orphan(t)
	if err := e.bindConsultProcess(ctx, four.Receipt(), pid4); err != nil {
		t.Fatal(err)
	}
	term.mu.Lock()
	term.fgs[four.Block] = rex.Process{PID: pid4, Name: "claude"}
	term.screens[four.Block] = claudeScreen(t, "draft")
	term.mu.Unlock()
	_, err = e.CloseConsult(ctx, personal, four.Block, false, false)
	if c, r := faultOf(err); c != fault.Busy || r != "not_at_rest" || !strings.Contains(err.Error(), "draft") {
		t.Fatalf("an idle draft: %v", err)
	}
}

// Review S2 round 2: S2-2 an adoption that has not finished is no
// adopted consult; S2-7 a retry replays against the host the launch
// recorded, whatever live discovery would pick now; S2-8 a dry close of an
// already closed consult repairs nothing.
func TestConsultReplayAndStatus(t *testing.T) {
	e, term, hubDir, personal := consultWorld(t)
	ctx := context.Background()
	outside := Operator{}
	r := ConsultRequest{Name: "o", Harness: "claude", Asked: "o", OpID: "op:o"}
	first, err := e.OpenConsult(ctx, outside, r)
	if err != nil {
		t.Fatal(err)
	}
	putHub(t, e, "session:t", core.NewHubKey(fakeServer, hubDir)) // now there are two
	again, err := e.OpenConsult(ctx, outside, r)
	if err != nil || !again.Replayed || again.Block != first.Block {
		t.Fatalf("replay after the Hub got a second session: %+v %v", again, err)
	}
	// An adoption whose lease is still adopting.
	res := openConsult(t, e, personal, "a")
	c, _ := startConsult(t, &e, term, res, "ca")
	rec := recordNamed(t, e, c.Handle)
	s := seedOf(rec)
	s.Adopting = true
	plant(t, e, s)
	rcpt, _, _ := e.Store.Consult(res.Receipt())
	if st := e.consultStatus(ctx, rcpt); st == ConsultAdopted {
		t.Fatal("an unfinished adoption reads as adopted")
	}
	short, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	if got, _, _ := e.AwaitConsult(short, res); got.Status == ConsultAdopted {
		t.Fatalf("await reported an unfinished adoption adopted: %+v", got)
	}
	// A dry close of an already closed consult whose consultant is still
	// live (its cleanup stopped halfway): the preview repairs nothing.
	s.Adopting = false
	plant(t, e, s)
	rcpt.ClosedAt, rcpt.Closed = time.Now().UTC(), store.ConsultClosed
	if err := e.Store.PutConsult(rcpt); err != nil {
		t.Fatal(err)
	}
	before := settledState(t, e)
	if r, err := e.CloseConsult(ctx, personal, res.Block, false, true); err != nil || !r.DryRun || r.Action != "already_closed" {
		t.Fatalf("dry close of a closed consult: %+v %v", r, err)
	}
	sameState(t, "consult close --dry-run of a closed consult", before, stateFiles(t, e))
	if !recordNamed(t, e, c.Handle).Live() {
		t.Fatal("the preview departed the consultant")
	}
	// The real retry finishes it.
	if r, err := e.CloseConsult(ctx, personal, res.Block, false, false); err != nil || r.Action != "already_closed" || recordNamed(t, e, c.Handle).Live() {
		t.Fatalf("the retry did not finish the close: %+v %v", r, err)
	}
}

// Review S2-5 round 3: one snapshot decides; a harness whose status says
// working is busy even when its screen shows an empty box.
func TestConsultBusyByItsOwnSnapshot(t *testing.T) {
	e, term, _, personal := consultWorld(t)
	ctx := context.Background()
	res := openConsult(t, e, personal, "q")
	startConsult(t, &e, term, res, "cq")
	term.mu.Lock()
	term.states = map[string]rex.Status{res.Block: {State: "working"}}
	term.mu.Unlock()
	_, err := e.CloseConsult(ctx, personal, res.Block, false, false)
	if c, r := faultOf(err); c != fault.Busy || r != "not_at_rest" {
		t.Fatalf("a working harness with an empty box: %v", err)
	}
	if slices.Contains(term.closed, res.Block) {
		t.Fatal("closed")
	}
}

// Review S2-4 round 4: an unreadable start time after the signal is no
// proof the consult ended, so nothing is departed; a block that stays after
// its process exited is reported as left open, not closed.
func TestConsultCloseNeedsProofOfExit(t *testing.T) {
	e, term, _, personal := consultWorld(t)
	ctx := context.Background()
	one := openConsult(t, e, personal, "one")
	c1, pid := startConsult(t, &e, term, one, "c1")
	prevFor, prevSig, prevStart := consultEndFor, signalProcess, startTimeOf
	consultEndFor = 300 * time.Millisecond
	sent := false
	signalProcess = func(int, syscall.Signal) error { sent = true; return nil } // the process lives on
	startTimeOf = func(p int) (int64, error) {
		if sent && p == pid {
			return 0, syscall.EIO
		}
		return prevStart(p)
	}
	_, err := e.CloseConsult(ctx, personal, one.Block, true, false)
	signalProcess, startTimeOf = prevSig, prevStart
	if err == nil || !recordNamed(t, e, c1.Handle).Live() || syscall.Kill(pid, 0) != nil {
		t.Fatalf("an unproven exit departed the consultant: %v", err)
	}
	if rc, _, _ := e.Store.Consult(one.Receipt()); !rc.Open() {
		t.Fatal("an unproven exit stamped the receipt")
	}
	// The process ends, its block stays with another program in it.
	signalProcess = func(p int, _ syscall.Signal) error { return syscall.Kill(p, syscall.SIGKILL) }
	r, err := e.CloseConsult(ctx, personal, one.Block, true, false)
	signalProcess, consultEndFor = prevSig, prevFor
	if err != nil || r.Action != "closed" || r.Pane != PaneLeftOpen || r.PaneNote == "" {
		t.Fatalf("a block that stays: %+v %v", r, err)
	}
	if recordNamed(t, e, c1.Handle).Live() {
		t.Fatal("the consultant outlived its process")
	}
}

// A consultant's start notice carries its role prompt (roles/consultant.md):
// read-only, no mail on intermediate turns, the summary to its opener.
func TestConsultantIsBriefedByItsRolePrompt(t *testing.T) {
	e, term, _, personal := consultWorld(t)
	e.Crews = func(string) crew.Library { return crew.Load("") }
	res := openConsult(t, e, personal, "brief")
	c, _ := startConsult(t, &e, term, res, "cb")
	b := e.briefingIn(context.Background(), c, c.Role, e.sessionCrew(c.SessionID, c.Role))
	for _, want := range []string{"You are a consultant", "Never mail on an intermediate turn", "mail send --to <opener> --kind status --notify wake", "mail reply --id", "non-urgent `--labels done`"} {
		if !strings.Contains(b.RolePrompt, want) {
			t.Errorf("the consultant's role prompt lacks %q:\n%s", want, b.RolePrompt)
		}
	}
	rcpt, ok, err := e.Store.Consult(res.Receipt())
	if err != nil || !ok {
		t.Fatalf("consult receipt: %v %v", ok, err)
	}
	if first := e.consultBrief(rcpt, "brief"); !strings.Contains(first, "--kind status --notify wake") {
		t.Errorf("consultBrief lacks --kind status --notify wake:\n%s", first)
	}
	if b.Crew != "" {
		t.Errorf("a consultant was briefed with crew %q", b.Crew)
	}
}

func mustRoute(t *testing.T, e Env, dir, role string) crew.Route {
	t.Helper()
	r, err := e.route(dir, role)
	if err != nil {
		t.Fatal(err)
	}
	return r
}
