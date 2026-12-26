package app

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
)

// Hub ring: an entry of a Hub rings the personal agents on that Hub's server.
// A personal agent of another server whose session has the id of the Hub's
// session is not one of them, though the policy kept under that id names the
// Hub.
func TestAHubEntryRingsNoAgentOfAnotherServersSessionOfTheSameID(t *testing.T) {
	e, key, hub := attentionWorld(t)
	ctx := context.Background()
	if err := e.Store.PutSessionPolicy(store.SessionPolicy{Kind: store.PolicyHub, SessionID: "session:p", Server: fakeServer,
		HubKey: core.NewHubKey(fakeServer, hub), CreatedAt: e.Now()}); err != nil {
		t.Fatal(err)
	}
	add(t, e, seed{Handle: "claude-10", Kind: core.Claude, Role: core.PersonalRole, Server: otherServer, BlockID: "block:p",
		SessionID: "session:p", Cwd: hub, AgentPID: os.Getpid(), AdoptedAt: e.Now().Add(time.Hour)})
	if err := e.AMQ.EnsureMailbox(ctx, e.Paths.Root(), "claude-10"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.RecordHandBackWith(ctx, Location{Block: "block:o"}, HandBackRequest{Body: "## Review queue\nPR #9\n"}); err != nil {
		t.Fatal(err)
	}
	rings := func(h core.Handle) (n int) {
		for _, m := range unreadMail(t, e, h) {
			if strings.Contains(m, `"subject": "notify hub:`) {
				n++
			}
		}
		return n
	}
	if own, other := rings("claude-09"), rings("claude-10"); own != 1 || other != 0 {
		t.Fatalf("the hand-back of %s rang its Hub's claude-09 %d time(s) and claude-10 of %s %d", key.SessionID, own, otherServer, other)
	}
}

// Park and tab follow: when an agent leaves a tab it shared, the tab follows
// the agent of its own server left in it. Another server's agent whose block
// has the id of one in the tab is not in it.
func TestATabFollowsOnlyItsOwnServersAgents(t *testing.T) {
	e, term := tabWorld(t, placeholder, "block:a", "block:b")
	ctx := context.Background()
	a, _ := startPi(t, e, "block:a", "s1")
	startPi(t, e, "block:b", "s2")
	if _, err := e.SetTask(ctx, Location{Block: "block:a"}, "fix login"); err != nil {
		t.Fatal(err)
	}
	add(t, e, seed{Handle: "pi-77", Kind: core.Pi, Server: otherServer, BlockID: "block:a",
		SessionID: "session:s", WindowID: "window:1", AgentPID: os.Getpid(), AdoptedAt: e.Now()})
	if err := term.CloseBlock(ctx, "block:b"); err != nil {
		t.Fatal(err)
	}
	if err := e.Depart(ctx, Location{Block: "block:b"}, HookInput{}); err != nil {
		t.Fatal(err)
	}
	if got, want := tabOf(term, "window:1"), string(a)+" | fix login"; got != want {
		t.Errorf("after the park the tab shows %q, want %q: pi-77 of %s counted in window:1 of %s", got, want, otherServer, fakeServer)
	}
}

// Missing client: with no client for the server a record names, an operation
// on it is refused. The doorbell of an agent on another server is never typed
// into the block of the same id on the caller's server.
func TestADoorbellForAnotherServersAgentIsNeverTypedHere(t *testing.T) {
	f := &fakeTerm{state: "idle", submit: true}
	e := fixture(t, f, "m1")
	if err := unplant(e.Store, "codex"); err != nil {
		t.Fatal(err)
	}
	if err := putSeed(e.Store, seed{Handle: "codex", Kind: core.Codex, Server: otherServer, BlockID: block, AgentPID: os.Getpid()}); err != nil {
		t.Fatal(err)
	}
	e.RexOn = nil // nothing reaches the other server; e.Rex is this one
	o := inject(e)
	f.mu.Lock()
	writes := append([]string(nil), f.writes...)
	f.mu.Unlock()
	if len(writes) != 0 || o.Progress == core.Accepted {
		t.Fatalf("the doorbell of codex on %s was typed into %s on %s: %q (%+v)", otherServer, block, fakeServer, writes, o)
	}
}

// A client RexOn has none for is a missing client too: the doorbell is
// deferred, never typed, and nothing panics.
func TestADoorbellWithNoClientForItsServerIsDeferred(t *testing.T) {
	f := &fakeTerm{state: "idle", submit: true}
	e := fixture(t, f, "m1")
	if err := unplant(e.Store, "codex"); err != nil {
		t.Fatal(err)
	}
	if err := putSeed(e.Store, seed{Handle: "codex", Kind: core.Codex, Server: otherServer, BlockID: block, AgentPID: os.Getpid()}); err != nil {
		t.Fatal(err)
	}
	e.RexOn = func(string) Terminal { return nil }
	var o core.Outcome
	panicked := func() (p any) {
		defer func() { p = recover() }()
		o = inject(e)
		return nil
	}()
	f.mu.Lock()
	writes := len(f.writes)
	f.mu.Unlock()
	if panicked != nil || writes != 0 || o.Progress != core.Deferred {
		t.Fatalf("with no client for %s: outcome %+v, %d writes, panic %v; want a deferred doorbell", otherServer, o, writes, panicked)
	}
}

// agent await of a block reports the agent adopted in that block of the
// bound server, never another server's agent in a block of the same id.
func TestAwaitNeverReportsAnotherServersAgent(t *testing.T) {
	e := realAmqEnv(t, &fakeTerm{state: "idle"})
	if err := unplant(e.Store, "codex"); err != nil {
		t.Fatal(err)
	}
	if err := putSeed(e.Store, seed{Handle: "pi-77", Kind: core.Pi, Server: otherServer, BlockID: "block:a",
		SessionID: "session:q", AgentPID: os.Getpid(), AdoptedAt: e.Now()}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	s, err := e.AwaitStartup(ctx, "block:a", "")
	if err != nil || s.Handle == "pi-77" {
		t.Fatalf("awaiting block:a of %s: %+v %v; pi-77 runs on %s", fakeServer, s, err, otherServer)
	}
}

// noEndpoint is a Terminal whose server answers Whoami without an endpoint.
type noEndpoint struct{ Terminal }

func (noEndpoint) Whoami(context.Context) (rex.Server, error) {
	return rex.Server{InstanceID: "known-instance"}, nil
}

// A bound server that names no endpoint cannot tell its block from another
// server's: agent await refuses rather than read any server's record.
func TestAwaitOnAServerOfNoEndpointNeverReportsAnotherServersAgent(t *testing.T) {
	e := realAmqEnv(t, &fakeTerm{state: "idle"})
	if err := unplant(e.Store, "codex"); err != nil {
		t.Fatal(err)
	}
	if err := putSeed(e.Store, seed{Handle: "pi-77", Kind: core.Pi, Server: otherServer, BlockID: "block:a",
		SessionID: "session:q", AgentPID: os.Getpid(), AdoptedAt: e.Now()}); err != nil {
		t.Fatal(err)
	}
	e.Rex = noEndpoint{e.Rex}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if s, err := e.AwaitStartup(ctx, "block:a", ""); s.Handle == "pi-77" {
		t.Fatalf("awaiting block:a of a server with no endpoint: %+v %v; pi-77 runs on %s", s, err, otherServer)
	}
}

// An arriving agent tells the agents of its session's layout on its server;
// another server's agent whose block id is in that layout hears nothing.
func TestAnArrivalIsNeverToldToAnotherServersAgent(t *testing.T) {
	e := realAmqEnv(t, sameWindow("block:a", "block:b"))
	add(t, e, seed{Handle: "pi-77", Kind: core.Pi, Server: otherServer, BlockID: "block:b",
		SessionID: "session:s", WindowID: "window:w", AgentPID: os.Getpid(), AdoptedAt: e.Now()})
	arrived := adoptIn(t, e, "block:a", "s-a", 0)
	notes, err := e.Store.TakeWindowNotes("pi-77")
	if err != nil {
		t.Fatal(err)
	}
	if len(notes) != 0 {
		t.Errorf("pi-77 of %s was told of %s's arrival on %s: %v", otherServer, arrived.Handle, fakeServer, notes)
	}
}

// A Claude background job's caller is placed by the pane its record names,
// asked through that record's server, not the caller's.
func TestAJobsCallerIsCheckedOnItsRecordsServer(t *testing.T) {
	w := newJobWorld(t)
	ctx := context.Background()
	w.jobHook(t, EventSessionStart)
	shell := w.e
	shell.Ancestors = func() ([]proc, error) {
		return []proc{{PID: os.Getpid(), Name: "corex"}, {PID: 999990, Name: "zsh"}, {PID: w.jobPID, Name: "claude"}}, nil
	}
	shell.Rex = &fakeTerm{gone: true} // the caller's client reaches another server
	shell.RexOn = func(string) Terminal { return w.term }
	loc, err := shell.Caller(ctx, envOf("REX_BLOCK", tuiBlock, "CLAUDE_CODE_SESSION_ID", jobSess))
	if err != nil || loc.Block != viewBlock {
		t.Fatalf("the job's caller: %+v %v; want %s, as its record's server shows", loc, err, viewBlock)
	}
}

// Hub ring, missing client: a personal agent on a server no client reaches
// is not rung through the caller's server, and nothing panics.
func TestAHubRingNeverReachesAPersonalAgentThroughAMissingClient(t *testing.T) {
	hub := physical(t, t.TempDir())
	e, term := notifyWorld(t)
	add(t, e, seed{Handle: "claude-77", Kind: core.Claude, Role: core.PersonalRole, Server: otherServer, BlockID: "block:claude-77",
		SessionID: "session:claude-77", Cwd: hub, AgentPID: os.Getpid(), AdoptedAt: e.Now()})
	if err := e.AMQ.EnsureMailbox(context.Background(), e.Paths.Root(), "claude-77"); err != nil {
		t.Fatal(err)
	}
	e.RexOn = func(server string) Terminal {
		if server == fakeServer {
			return term
		}
		return nil // no client reaches the other server
	}
	key := core.NewHubKey(otherServer, hub)
	putHub(t, e, "session:claude-77", key)
	if err := e.Store.PutEpicLifecycle(store.EpicLifecycle{SessionID: "session:e", Server: otherServer, Hub: key, PersonalHandle: "claude-77", State: store.EpicOpened}); err != nil {
		t.Fatal(err)
	}
	x, _, err := e.Store.AppendHubInbox(context.Background(), hub, store.HubInboxEntry{Epic: "session:e", HubKey: key, Kind: store.InboxHandBack, HandBackSeq: 1, DedupeKey: "handback:e:1"}, e.Now())
	if err != nil {
		t.Fatal(err)
	}
	panicked := func() (p any) {
		defer func() { p = recover() }()
		e.ringHub(context.Background(), x)
		return nil
	}()
	if got := unreadMail(t, e, "claude-77"); panicked != nil || len(got) != 0 {
		t.Fatalf("a ring of the Hub with no client for %s: panic %v, claude-77's mail %d", otherServer, panicked, len(got))
	}
}

// Park and tab follow, missing client: a departure on a server no client
// reaches follows no tab through the caller's server, even where the
// caller's server has a window of the same id.
func TestAParkWithNoClientForItsServerFollowsNoTabHere(t *testing.T) {
	e, term := tabWorld(t, placeholder, "block:a", "block:b")
	ctx := context.Background()
	gone := seed{Handle: "pi-77", Kind: core.Pi, Server: otherServer, BlockID: "block:a",
		SessionID: "session:s", WindowID: "window:1", AgentPID: os.Getpid(), AdoptedAt: e.Now()}
	add(t, e, gone)
	add(t, e, seed{Handle: "pi-78", Kind: core.Pi, Server: otherServer, BlockID: "block:b",
		SessionID: "session:s", WindowID: "window:1", AgentPID: os.Getpid(), AdoptedAt: e.Now()})
	e.RexOn = nil // e.Rex is this server; nothing reaches the other
	if err := e.park(ctx, recordOf(t, e, "pi-77"), "block_gone"); err != nil {
		t.Fatal(err)
	}
	term.mu.Lock()
	renamed := append([]string(nil), term.renamedTabs...)
	term.mu.Unlock()
	if len(renamed) != 0 {
		t.Fatalf("pi-77's park on %s renamed tabs of %s: %v", otherServer, fakeServer, renamed)
	}
}
