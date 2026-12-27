package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/rex"
)

// plainIncumbent adopts an unlabelled Pi in block:a (window:1 of session:s)
// working outside every Hub directory: a plain agent, of no role. It
// returns its record.
func plainIncumbent(t *testing.T, e Env, term *fakeTerm) agent {
	t.Helper()
	outside, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	term.mu.Lock()
	term.fgs["block:a"] = rex.Process{PID: os.Getpid(), Name: "pi", Cwd: outside}
	term.mu.Unlock()
	hookAs(t, e, term, "block:a", "outsider", "", HookInput{})
	rec, ok, err := e.agentAt("block:a")
	if err != nil || !ok || rec.Role != "" {
		t.Fatalf("the outsider: %+v %v %v", rec, ok, err)
	}
	return rec
}

// worldState is what admission must leave alone on a refusal: every
// identity (with its placement and epoch), every lease, every mailbox, and
// the session's policy.
type worldState struct {
	recs      []string
	leases    int
	mailboxes []string
	policy    bool
}

func stateOf(t *testing.T, e Env) worldState {
	t.Helper()
	recs, err := e.agents()
	if err != nil {
		t.Fatal(err)
	}
	var s worldState
	for _, r := range recs {
		epoch := int64(0)
		if r.lease != nil {
			epoch = r.lease.Epoch
		}
		s.recs = append(s.recs, strings.Join([]string{string(r.Handle), r.Role, r.BlockID, r.SessionID, r.WindowID, fmt.Sprint(epoch)}, "/"))
	}
	slices.Sort(s.recs)
	leases, err := e.Store.Leases()
	if err != nil {
		t.Fatal(err)
	}
	s.leases = len(leases)
	if s.mailboxes, err = amq.Agents(e.Paths.Root()); err != nil {
		t.Fatal(err)
	}
	_, s.policy, _ = e.Store.SessionPolicy("session:s")
	return s
}

func (s worldState) equal(o worldState) bool {
	return slices.Equal(s.recs, o.recs) && s.leases == o.leases && slices.Equal(s.mailboxes, o.mailboxes) && s.policy == o.policy
}

// OWL-36, forward order: a plain agent (unlabelled, outside the Hub) runs in
// a session, then an unlabelled agent starts in the Hub directory there. The
// newcomer means to be the user's personal agent, which the session cannot
// hold beside a plain agent: it is refused before anything changes (no
// identity, mailbox, lease, or Hub policy), the incumbent keeps everything
// it had, and the refusal names the reason, the blocking window, its
// session, and its server, with the move that frees the session when the
// incumbent is alone in its window. The refusal holds whichever hook the
// newcomer's harness runs first: its session start or its first prompt.
func TestHubNewcomerRefusedBesidePlainAgent(t *testing.T) {
	for _, first := range []string{EventSessionStart, EventPrompt} {
		t.Run(first, func(t *testing.T) {
			e, term, _ := hubWorld(t)
			diag := captureDiagnostics(t)
			incumbent := plainIncumbent(t, e, term)
			before := stateOf(t, e)

			r, err := e.Hook(context.Background(), first, core.Pi, Location{Block: "block:b"}, HookInput{SessionID: "newcomer", AgentPID: os.Getpid()})
			if err != nil {
				t.Fatalf("%s: %v", first, err)
			}
			t.Cleanup(func() { _ = e.Depart(context.Background(), Location{Block: "block:b"}, HookInput{}) })
			if rec, ok, _ := e.agentAt("block:b"); ok {
				t.Errorf("the newcomer was admitted beside a plain agent as %q (%s)", rec.Role, rec.Handle)
			}
			if after := stateOf(t, e); !after.equal(before) {
				t.Errorf("a refused admission changed the world:\nbefore %+v\nafter  %+v", before, after)
			}
			if now := recordOf(t, e, incumbent.Handle); now.Role != "" || now.SessionID != "session:s" || now.WindowID != "window:1" || !now.Live() {
				t.Errorf("the incumbent changed: %+v", now)
			}
			if !strings.Contains(diag.String(), "plain_session_no_personal") {
				t.Errorf("the refusal's reason is not logged: %q", diag.String())
			}
			for _, want := range []string{string(incumbent.Handle), "window:1", "session:s", fakeServer, "rex -S '" + fakeServer + "' session new", "window move -s session:s window:1 --to"} {
				if !strings.Contains(r.Notice, want) {
					t.Errorf("the refusal does not name %q: %q", want, r.Notice)
				}
			}
		})
	}
}

// A plain incumbent that shares its window with another pane gets no move
// advice: moving the window would carry its neighbour along. The newcomer
// is told to start in a session of its own.
func TestHubNewcomerSharedWindowGetsNoMoveAdvice(t *testing.T) {
	e, term, _ := hubWorld(t)
	term.mu.Lock()
	term.windows["block:x"] = "window:1" // a shell split beside the incumbent
	term.mu.Unlock()
	incumbent := plainIncumbent(t, e, term)
	before := stateOf(t, e)
	r := hookAs(t, e, term, "block:b", "newcomer", "", HookInput{})
	if _, ok, _ := e.agentAt("block:b"); ok {
		t.Fatal("the newcomer was admitted beside a plain agent")
	}
	if after := stateOf(t, e); !after.equal(before) {
		t.Errorf("a refused admission changed the world:\nbefore %+v\nafter  %+v", before, after)
	}
	if !strings.Contains(r.Notice, string(incumbent.Handle)) || !strings.Contains(r.Notice, "window:1") {
		t.Errorf("the refusal does not name the blocking window: %q", r.Notice)
	}
	if strings.Contains(r.Notice, "window move") || strings.Contains(r.Notice, "session new") {
		t.Errorf("a shared window got move advice: %q", r.Notice)
	}
}

// OWL-36, reverse order: the unlabelled agent in the Hub directory comes
// first and becomes the personal agent; an unlabelled agent outside the Hub
// that starts in that session afterwards is adopted as personal too, as
// before.
func TestHubReverseOrderAdoptsOutsiderAsPersonal(t *testing.T) {
	e, term, _ := hubWorld(t)
	hookAs(t, e, term, "block:b", "hub-first", "", HookInput{})
	if rec, ok, _ := e.agentAt("block:b"); !ok || rec.Role != core.PersonalRole {
		t.Fatalf("the Hub agent: %+v %v", rec, ok)
	}
	outside, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	term.mu.Lock()
	term.fgs["block:a"] = rex.Process{PID: os.Getpid(), Name: "pi", Cwd: outside}
	term.mu.Unlock()
	hookAs(t, e, term, "block:a", "outsider", "", HookInput{})
	if rec, ok, _ := e.agentAt("block:a"); !ok || rec.Role != core.PersonalRole {
		t.Errorf("the outsider after the Hub agent: %+v %v", rec, ok)
	}
}

// After the operator moves the plain incumbent's lone window to a session of
// its own, the refused newcomer is admitted as the personal agent at its
// next prompt, with no restart, and its in-process harness is handed the
// inbox to watch for idle mail; the incumbent keeps its handle, now in its
// new session. Collecting the old session records the move too.
func TestHubNewcomerAdmittedAfterIncumbentMovesOut(t *testing.T) {
	e, term, _ := hubWorld(t)
	incumbent := plainIncumbent(t, e, term)
	hookAs(t, e, term, "block:b", "newcomer", "", HookInput{})
	if _, ok, _ := e.agentAt("block:b"); ok {
		t.Fatal("the newcomer was admitted before the move")
	}

	// rex window move -s session:s window:1 --to session:u
	term.mu.Lock()
	term.sessions["window:1"] = "session:u"
	term.mu.Unlock()

	r, err := e.Hook(context.Background(), EventPrompt, core.Pi, Location{Block: "block:b"}, HookInput{SessionID: "newcomer", AgentPID: os.Getpid()})
	if err != nil {
		t.Fatal(err)
	}
	rec, ok, _ := e.agentAt("block:b")
	if !ok || rec.Role != core.PersonalRole || rec.SessionID != "session:s" {
		t.Fatalf("the newcomer at its next prompt: %+v %v (%q)", rec, ok, r.Notice)
	}
	if r.Inbox != amq.Inbox(e.Paths.Root(), string(rec.Handle)) {
		t.Errorf("the admitting prompt hands Pi no inbox to watch: %q", r.Inbox)
	}
	now := recordOf(t, e, incumbent.Handle)
	if now.Handle != incumbent.Handle || !now.Live() || now.SessionID != "session:u" || now.WindowID != "window:1" {
		t.Errorf("the moved incumbent: %+v", now)
	}
	if p, ok, _ := e.Store.SessionPolicy("session:s"); !ok || !p.Hub() {
		t.Errorf("the session did not become the Hub's: %+v %v", p, ok)
	}
}

// A window moved out of a session is recorded when that session is
// collected: the record follows its block to the session it is in now,
// keeping its handle, and the agent is not departed.
func TestCollectRecordsWindowMovedOut(t *testing.T) {
	e, term, _ := hubWorld(t)
	incumbent := plainIncumbent(t, e, term)
	term.mu.Lock()
	term.sessions["window:1"] = "session:u"
	term.mu.Unlock()
	ctx := context.Background()
	s, err := e.SessionByID(ctx, "session:s")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.CollectSession(ctx, s); err != nil {
		t.Fatal(err)
	}
	now := recordOf(t, e, incumbent.Handle)
	if !now.Live() || now.SessionID != "session:u" || now.WindowID != "window:1" {
		t.Errorf("after collecting the session it left: %+v", now)
	}
}

// A worker (an agent labelled for a crew role) alone in its window blocks a
// Hub newcomer too, in a session of no Epic policy or crew; the refusal
// names it but suggests no move, which would carry a crew's pane away.
func TestHubNewcomerBesideWorkerGetsNoMoveAdvice(t *testing.T) {
	e, term, _ := hubWorld(t)
	outside, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	term.mu.Lock()
	term.fgs["block:a"] = rex.Process{PID: os.Getpid(), Name: "pi", Cwd: outside}
	term.mu.Unlock()
	hookAs(t, e, term, "block:a", "worker", "implementer | fix", HookInput{})
	worker, ok, _ := e.agentAt("block:a")
	if !ok || worker.Role != "implementer" {
		t.Fatalf("the worker: %+v %v", worker, ok)
	}
	before := stateOf(t, e)
	r := hookAs(t, e, term, "block:b", "newcomer", "", HookInput{})
	if _, ok, _ := e.agentAt("block:b"); ok {
		t.Fatal("the newcomer was admitted beside a worker")
	}
	if after := stateOf(t, e); !after.equal(before) {
		t.Errorf("a refused admission changed the world:\nbefore %+v\nafter  %+v", before, after)
	}
	if !strings.Contains(r.Notice, string(worker.Handle)) || !strings.Contains(r.Notice, "window:1") || strings.Contains(r.Notice, "window move") {
		t.Errorf("the refusal beside a worker: %q", r.Notice)
	}
}

// A move counts only while the source session, listed after the block was
// inspected, no longer holds it: a window moved out and back again while the
// newcomer's adoption asks Rex leaves the incumbent where it is, recorded
// there with its fence unchanged, and the newcomer refused.
func TestHubNewcomerRefusedWhenTheWindowMovesBack(t *testing.T) {
	e, term, _ := hubWorld(t)
	incumbent := plainIncumbent(t, e, term)
	hookAs(t, e, term, "block:b", "newcomer", "", HookInput{})
	term.mu.Lock()
	term.sessions["window:1"] = "session:u"
	term.listing = func(session string) {
		term.mu.Lock()
		defer term.mu.Unlock()
		if session == "session:s" {
			term.sessions["window:1"] = "session:s" // moved back before the layout is read
		}
	}
	term.mu.Unlock()
	before := stateOf(t, e)
	fence := recordOf(t, e, incumbent.Handle).Fence
	r, err := e.Hook(context.Background(), EventPrompt, core.Pi, Location{Block: "block:b"}, HookInput{SessionID: "newcomer", AgentPID: os.Getpid()})
	if err != nil {
		t.Fatal(err)
	}
	if rec, ok, _ := e.agentAt("block:b"); ok {
		t.Errorf("the newcomer was admitted as %q beside an incumbent back in its session", rec.Role)
	}
	if after := stateOf(t, e); !after.equal(before) {
		t.Errorf("a refused admission changed the world:\nbefore %+v\nafter  %+v", before, after)
	}
	if now := recordOf(t, e, incumbent.Handle); now.SessionID != "session:s" || !now.Fence.Equal(fence) {
		t.Errorf("the incumbent's placement moved: %+v (fence %+v, was %+v)", now.Place, now.Fence, fence)
	}
	if !strings.Contains(r.Notice, "window:1") {
		t.Errorf("the refusal: %q", r.Notice)
	}
}

// agent join --role personal beside a plain agent keeps its v2 reason,
// epic_session_no_personal, as before RoleNone told a plain agent from a
// worker; its message says an agent of no role runs there. Nothing changes.
func TestJoinPersonalBesidePlainAgentKeepsItsReason(t *testing.T) {
	e, term, _ := hubWorld(t)
	plainIncumbent(t, e, term)
	outside, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	term.mu.Lock()
	term.fgs["block:b"] = rex.Process{PID: os.Getpid(), Name: "pi", Cwd: outside}
	term.mu.Unlock()
	hookAs(t, e, term, "block:b", "worker", "implementer | fix", HookInput{})
	worker, ok, _ := e.agentAt("block:b")
	if !ok || worker.Role != "implementer" {
		t.Fatalf("the worker: %+v %v", worker, ok)
	}
	_, err = e.Join(context.Background(), Location{Block: "block:b"}, "", core.PersonalRole)
	code, reason := guardReason(err)
	if code != fault.GuardDenied || reason != core.ReasonNoPersonal || !strings.Contains(err.Error(), "no role") {
		t.Errorf("join --role personal beside a plain agent: %v (%s %s)", err, code, reason)
	}
	if r := recordOf(t, e, worker.Handle); r.Role != "implementer" {
		t.Errorf("a refused join changed the worker's role to %q", r.Role)
	}
}
