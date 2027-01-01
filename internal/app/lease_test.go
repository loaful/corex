package app

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/loaful/corex/internal/core"
)

// The recorded pid is alive but is not the process this hook comes from: the
// pid was reused by another program after agy exited, or the old agy lingers
// in the background. The hook must still rebind the record to its own process.
func TestHookRebindsWhenTheRecordedPIDIsAliveButNotItsAncestor(t *testing.T) {
	other := exec.Command("sleep", "30")
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Process.Kill(); _ = other.Wait() })
	term := &fakeTerm{state: "idle", fgPID: other.Process.Pid}
	e := realAmqEnv(t, term)
	ctx := context.Background()
	loc := Location{Block: block}
	e.Ancestors = agyAt(other.Process.Pid)
	if _, err := e.Hook(ctx, EventSessionStart, core.Agy, loc, HookInput{ConversationID: "c1"}); err != nil {
		t.Fatal(err)
	}
	e.Ancestors = nil
	t.Cleanup(func() { _ = e.Depart(ctx, loc, HookInput{}) })
	before, _, _ := e.agentAt(block)
	if before.pid() != other.Process.Pid {
		t.Fatalf("setup: pid %d", before.pid())
	}
	term.mu.Lock()
	term.fgPID = os.Getpid()
	term.mu.Unlock()
	if _, err := e.Hook(ctx, EventPreInvocation, core.Agy, loc, HookInput{ConversationID: "c1"}); err != nil {
		t.Fatal(err)
	}
	after, _, _ := e.agentAt(block)
	if after.pid() != os.Getpid() || after.Handle != before.Handle {
		t.Errorf("record not rebound to the hook's process: %+v", after)
	}
	b, err := e.observeBinding(ctx, after)
	if err != nil {
		t.Fatal(err)
	}
	if o, bound := core.CheckBinding(b); !bound {
		t.Errorf("doorbell binding check: %+v", o)
	}
}

// agy exits without SessionEnd and Codex starts in the same pane; Codex runs
// its hooks only once the user approves them, so its first hook may be a
// prompt, not SessionStart. That hook must not be taken for agy's.
func TestAnotherKindInTheBlockIsAdoptedByItsFirstHook(t *testing.T) {
	const exitedAgyPID = 0x3ffffff0 // no such process
	term := &fakeTerm{state: "working", fgPID: exitedAgyPID}
	e := realAmqEnv(t, term)
	ctx := context.Background()
	loc := Location{Block: block}
	e.Ancestors = agyAt(exitedAgyPID)
	if _, err := e.Hook(ctx, EventSessionStart, core.Agy, loc, HookInput{ConversationID: "c1"}); err != nil {
		t.Fatal(err)
	}
	e.Ancestors = nil
	t.Cleanup(func() { _ = e.Depart(ctx, loc, HookInput{}) })
	agy, _, _ := e.agentAt(block)
	term.mu.Lock()
	term.fgPID = os.Getpid()
	term.mu.Unlock()
	if _, err := e.Hook(ctx, EventPrompt, core.Codex, loc, HookInput{SessionID: "cx1", TranscriptPath: []byte(`"/tmp/cx1.jsonl"`)}); err != nil {
		t.Fatal(err)
	}
	after, _, _ := e.agentAt(block)
	if after.Kind != core.Codex || after.Session() != "cx1" || after.pid() != os.Getpid() {
		t.Fatalf("Codex's first hook stayed bound to agy's record: %+v", after)
	}
	if left := recordOf(t, e, agy.Handle); left.Live() {
		t.Errorf("agy's record still holds the pane: %+v", left)
	}
}

// The replacement can even inherit the exited agy's pid, so the process
// check passes and Codex, which announces its sessions, reports one the record
// does not hold. The kind alone shows the record is not its own.
func TestAnotherKindThatReusedThePIDIsNotTakenForTheRecordsAgent(t *testing.T) {
	e := realAmqEnv(t, &fakeTerm{state: "working"})
	ctx := context.Background()
	loc := Location{Block: block}
	if _, err := e.Hook(ctx, EventSessionStart, core.Agy, loc, HookInput{ConversationID: "c1"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Depart(ctx, loc, HookInput{}) })
	agy, _, _ := e.agentAt(block)
	if _, err := e.Hook(ctx, EventPrompt, core.Codex, loc, HookInput{SessionID: "cx1", TranscriptPath: []byte(`"/tmp/cx1.jsonl"`)}); err != nil {
		t.Fatal(err)
	}
	after, _, _ := e.agentAt(block)
	if after.Kind != core.Codex || after.Session() != "cx1" {
		t.Fatalf("Codex's hook was taken for agy's: %+v", after)
	}
	if after.Handle == agy.Handle {
		t.Errorf("Codex took agy's handle %s: a handle must name its own harness", agy.Handle)
	}
}

// A hook that is not the record's agent, and whose own adoption fails, reads
// none of the record's mail: it must not be told of it or mark it announced. The
// record is another agent's when it is of another kind, or when another
// process holds another session (a crashed Codex replaced by a new one whose
// hooks are not yet approved for SessionStart).
func TestAnotherAgentWaitingToBeAdoptedReadsNoMail(t *testing.T) {
	for _, c := range []struct {
		name string
		kind core.Kind
		pid  int
		in   HookInput
	}{
		{"another kind", core.Agy, os.Getpid(), HookInput{ConversationID: "current"}},
		{"another process and session", core.Codex, exitedPID, HookInput{SessionID: "current", TranscriptPath: []byte(`"/tmp/current.jsonl"`)}},
	} {
		t.Run(c.name, func(t *testing.T) {
			term := &fakeTerm{state: "working"}
			e := fixture(t, term, "old-session-mail")
			rec, _, err := e.agentAt(block)
			if err != nil {
				t.Fatal(err)
			}
			recSeed := seedOf(rec)
			recSeed.AgentPID, recSeed.AgentSessionID = c.pid, "previous"
			if err := putSeed(e.Store, recSeed); err != nil {
				t.Fatal(err)
			}
			rec = recordNamed(t, e, rec.Handle)
			term.inspectErr = errors.New("rex timed out") // its adoption fails
			r, err := e.Hook(context.Background(), EventPostTool, c.kind, Location{Block: block}, c.in)
			if err == nil {
				t.Fatal("setup: the other agent's adoption should fail")
			}
			if r.Notice != "" {
				t.Errorf("another agent was told of the record's mail: %q", r.Notice)
			}
			ledger, err := e.Store.Announced(rec.Handle)
			if err != nil {
				t.Fatal(err)
			}
			if ledger.IDs["old-session-mail"] {
				t.Error("another agent marked the record's mail announced")
			}
		})
	}
}

// An installed hook runs under one or two shells, so the recorded harness is
// a grandparent or further up, not the hook's own process. Finding it there
// makes the record current: the hook announces mail and does not adopt again,
// which would cost every tool call the adoption's time (here adoption cannot
// succeed, so a retry would leave a failure behind).
func TestRecordedProcessFurtherUpTheAncestryIsCurrent(t *testing.T) {
	e := fixture(t, &fakeTerm{state: "working"}, "m1")
	rec, _, err := e.agentAt(block)
	if err != nil {
		t.Fatal(err)
	}
	recSeed := seedOf(rec)
	recSeed.AgentSessionID = "s1"
	if err := putSeed(e.Store, recSeed); err != nil {
		t.Fatal(err)
	}
	rec = recordNamed(t, e, rec.Handle)
	const adapter, shell = 0x3ffffff1, 0x3ffffff2
	e.Ancestors = func() ([]proc, error) {
		return []proc{{PID: adapter, Name: "corex"}, {PID: shell, Name: "sh"}, {PID: rec.pid(), Name: "codex"}}, nil
	}
	r, err := e.Hook(context.Background(), EventPostTool, core.Codex, Location{Block: block}, HookInput{SessionID: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.Notice, "1 unread") {
		t.Errorf("the hook did not announce the record's mail: %q", r.Notice)
	}
	if after := recordNamed(t, e, rec.Handle); !reflect.DeepEqual(after, rec) {
		t.Errorf("the hook adopted again: %+v, was %+v", after, rec)
	}
}

// When the hook cannot read its own ancestry it can confirm neither the
// record nor the block's foreground as its agent, so it changes nothing and
// fails, whatever the harness: the record stays as it was, and no process the
// hook cannot place itself under takes the handle.
func TestUnreadableAncestryAdoptsNothing(t *testing.T) {
	other := orphan(t)
	term := &fakeTerm{state: "idle"}
	e := realAmqEnv(t, term)
	ctx := context.Background()
	loc := Location{Block: block}
	if _, err := e.Hook(ctx, EventSessionStart, core.Agy, loc, HookInput{ConversationID: "c1"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Depart(ctx, loc, HookInput{}) })
	before, _, _ := e.agentAt(block)
	if before.pid() != os.Getpid() {
		t.Fatalf("setup: pid %d", before.pid())
	}
	e.Ancestors = func() ([]proc, error) { return nil, errors.New("sysctl failed") }
	term.mu.Lock()
	term.fgPID = other
	term.mu.Unlock()
	if r, err := e.Hook(ctx, EventPreInvocation, core.Agy, loc, HookInput{ConversationID: "c1"}); !errors.Is(err, errAncestryUnread) || r != (Reply{}) {
		t.Errorf("reply %+v, err %v; want none, %v", r, err, errAncestryUnread)
	}
	if after, _, _ := e.agentAt(block); !reflect.DeepEqual(after, before) {
		t.Errorf("a hook that could not place itself changed the record:\nbefore %+v\nafter  %+v", before, after)
	}
}

func TestProcessAncestorsStartAtThisProcess(t *testing.T) {
	a, err := processAncestors()
	if err != nil {
		t.Fatal(err)
	}
	if len(a) < 2 || a[0].PID != os.Getpid() || a[1].PID != os.Getppid() {
		t.Fatalf("ancestry %v: want this process, then its parent", a)
	}
}

// The Codex check compares process names, so they must be read: names that
// all came back empty would take every Codex hook's shell for a second Codex.
func TestProcessAncestorsAreNamed(t *testing.T) {
	a, err := processAncestors()
	if err != nil {
		t.Fatal(err)
	}
	self := filepath.Base(os.Args[0])
	if a[0].Name == "" || !strings.HasPrefix(self, a[0].Name) {
		t.Errorf("this process is named %q, want a prefix of %q", a[0].Name, self)
	}
}

func TestAncestryStopPIDBoundsWalk(t *testing.T) {
	orig := AncestryStopPID
	t.Cleanup(func() { AncestryStopPID = orig })

	AncestryStopPID = strconv.Itoa(os.Getpid())
	a, err := processAncestors()
	if err != nil {
		t.Fatalf("stop at self: %v", err)
	}
	if len(a) != 1 || a[0].PID != os.Getpid() {
		t.Fatalf("stop at self = %+v, want only pid %d", a, os.Getpid())
	}

	AncestryStopPID = strconv.Itoa(os.Getppid())
	a, err = processAncestors()
	if err != nil {
		t.Fatalf("stop at parent: %v", err)
	}
	if os.Getppid() > 1 {
		if len(a) != 2 || a[0].PID != os.Getpid() || a[1].PID != os.Getppid() {
			t.Fatalf("stop at parent = %+v, want [%d, %d]", a, os.Getpid(), os.Getppid())
		}
	} else {
		// The walker stops before PID 1, so under container init only self is returned.
		if len(a) != 1 || a[0].PID != os.Getpid() {
			t.Fatalf("stop at pid 1 parent = %+v, want [%d]", a, os.Getpid())
		}
	}

	// PID 1 is excluded by the walker itself; stopping at 1 still succeeds with
	// all ancestors above PID 1 (and never includes PID 1).
	AncestryStopPID = "1"
	a, err = processAncestors()
	if err != nil {
		t.Fatalf("stop at pid 1: %v", err)
	}
	if len(a) == 0 || a[0].PID != os.Getpid() || a[len(a)-1].PID <= 1 {
		t.Fatalf("stop at pid 1 = %+v, want non-empty ancestry above pid 1", a)
	}

	for _, bad := range []string{"0", "-1", "not-a-pid"} {
		AncestryStopPID = bad
		if _, err := processAncestors(); err == nil {
			t.Errorf("AncestryStopPID=%q: expected error, got nil", bad)
		}
	}
}

// Nothing vouches for a hook from another process: the session it names is
// its payload's, so naming the record's own makes it no more the record's
// agent (one that resumed it adopts again). From the record's own process the
// session does not matter (agy runs each subagent as a conversation of its
// own in the same process).
func TestRecordFitTrustsNoOtherProcess(t *testing.T) {
	const agentPID, otherPID = 0x3ffffff1, 0x3ffffff2
	ancestry := map[bool][]proc{
		true:  {{PID: 0x3ffffff3, Name: "corex"}, {PID: 0x3ffffff4, Name: "sh"}, {PID: agentPID, Name: "agent"}},
		false: {{PID: 0x3ffffff3, Name: "corex"}, {PID: 0x3ffffff4, Name: "sh"}, {PID: otherPID, Name: "agent"}},
	}
	for _, kind := range []core.Kind{core.Claude, core.Codex, core.Pi, core.Agy} {
		for _, c := range []struct {
			name              string
			sameProcess       bool
			recSess, hookSess string
			want              fit
		}{
			{"another process, hook names no session", false, "s1", "", foreign},
			{"another process, neither names a session", false, "", "", foreign},
			{"another process, record holds no session", false, "", "s2", foreign},
			{"another process, another session", false, "s1", "s2", foreign},
			{"another process, the record's session", false, "s1", "s1", foreign},
			{"own process, the record's session", true, "s1", "s1", own},
			{"own process, another session", true, "s1", "s2", own},
			{"own process, hook names no session", true, "s1", "", own},
		} {
			e := Env{Ancestors: func() ([]proc, error) { return ancestry[c.sameProcess], nil }}
			rec := seed{Kind: kind, Server: "unix:///fake.sock", AgentPID: agentPID, AgentSessionID: c.recSess}
			in := HookInput{SessionID: c.hookSess}
			if kind == core.Agy {
				in = normalize(kind, HookInput{ConversationID: c.hookSess})
			}
			if got := e.recordFit(kind, rec.asAgent(), in); got != c.want {
				t.Errorf("%s, %s: fit %d, want %d (own %d, staleLease %d, foreign %d)", kind, c.name, got, c.want, own, staleLease, foreign)
			}
		}
	}
}
