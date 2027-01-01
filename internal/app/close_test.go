package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/fault"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
)

// closeWorld is a personal agent (claude-01, session:me) linked to the Epic
// session:epic, whose implementers (block:o, block:w) and reviewer
// (block:n) are adopted Pi agents at rest; block:x is a worker of
// session:other, which no close may touch.
func closeWorld(t *testing.T) (Env, *fakeTerm, Location) {
	t.Helper()
	term := &fakeTerm{state: "idle", statusGone: true,
		windows:  map[string]string{"block:me": "window:me", "block:o": "window:o", "block:w": "window:w", "block:n": "window:n", "block:x": "window:x"},
		sessions: map[string]string{"window:me": "session:me", "window:o": "session:epic", "window:w": "session:epic", "window:n": "session:epic", "window:x": "session:other"},
		tabs:     map[string]string{"window:me": "me", "window:o": placeholder, "window:w": placeholder, "window:n": placeholder, "window:x": placeholder},
	}
	e := realAmqEnv(t, term)
	for _, p := range []struct{ block, session, label string }{
		{"block:o", "o1", implementerRole}, {"block:w", "w1", "implementer"}, {"block:n", "n1", "reviewer"}, {"block:x", "x1", "implementer"},
	} {
		startPiAs(t, e, term, p.block, p.session, p.label)
	}
	putLead(t, e, "session:epic", handleIn(t, e, "block:o"))
	put(t, e, seed{Handle: "claude-01", Kind: core.Claude, Role: core.PersonalRole, BlockID: "block:me", SessionID: "session:me", WindowID: "window:me", AgentPID: agentProcess(t), AdoptedAt: time.Now()})
	if err := e.Store.PutLink(core.Link{Personal: core.SessionKey{Server: fakeServer, SessionID: "session:me"}, Epic: core.SessionKey{Server: fakeServer, SessionID: "session:epic"}}); err != nil {
		t.Fatal(err)
	}
	e.Ancestors = func() ([]proc, error) { return []proc{{PID: fakePID + 9001}}, nil }
	return e, term, Location{Block: "block:me"}
}

func closeEpic(e Env, loc Location, r CloseRequest) (CloseResult, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	op, err := asPane(e, loc.Block).ResolveOperator(locEnv(loc))
	if err != nil {
		return CloseResult{SessionID: r.Session, OpID: r.OpID}, err
	}
	return e.CloseEpicFor(ctx, op, r)
}

func handleIn(t *testing.T, e Env, block string) core.Handle {
	t.Helper()
	rec, ok, err := e.agentAt(block)
	if err != nil || !ok {
		t.Fatalf("no record in %s: %v", block, err)
	}
	return rec.Handle
}

// Closing kills the Epic's session, parks each of its agents for
// epic_closed while keeping its handle reserved, tells none of them, leaves
// other sessions alone, and unlinks the Epic; the session's view stays.
func TestCloseEpicKillsParksAndUnlinks(t *testing.T) {
	e, term, loc := closeWorld(t)
	orch, worker, narr, other := handleIn(t, e, "block:o"), handleIn(t, e, "block:w"), handleIn(t, e, "block:n"), handleIn(t, e, "block:x")
	if err := e.Store.PutView("session:epic", map[string]string{"as_of": "x"}); err != nil {
		t.Fatal(err)
	}
	before := len(unread(t, e, string(orch)))
	res, err := closeEpic(e, loc, CloseRequest{Session: "session:epic", Asked: "收尾吧，关掉"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(term.killed, []string{"session:epic"}) || !res.Unlinked {
		t.Fatalf("killed %v, result %+v", term.killed, res)
	}
	slices.Sort(res.Parked)
	want := []core.Handle{orch, worker, narr}
	slices.Sort(want)
	if !slices.Equal(res.Parked, want) {
		t.Errorf("parked %v, want %v", res.Parked, want)
	}
	// A closed Epic is never revived: its agents' mailboxes go, and so do
	// their identities.
	for _, h := range want {
		_, err := os.Lstat(filepath.Join(e.Paths.Root(), "agents", string(h)))
		if _, ok, _ := e.agentOf(h); ok || err == nil || wakerLive(t, e, string(h)) {
			t.Errorf("%s after the close: identity kept=%v mailbox kept=%v waker=%v", h, ok, err == nil, wakerLive(t, e, string(h)))
		}
	}
	if r := recordOf(t, e, other); !r.Live() {
		t.Errorf("an agent of another session was parked: %+v", r)
	}
	if n := len(unread(t, e, string(orch))); n != before {
		t.Errorf("the closed orchestrator got %d departure messages", n-before)
	}
	if links, _ := e.Store.Links(); len(links) != 0 {
		t.Errorf("links left: %+v", links)
	}
	if _, ok, _ := e.Store.ReadView("session:epic"); !ok {
		t.Error("the Epic's view was removed")
	}
	if r := recordOf(t, e, other); !mailboxMade(e, r.Handle) {
		t.Errorf("an agent of another session lost its mailbox: %s", r.Handle)
	}
}

// Closing needs a live personal caller, the user's words, and a link to
// the session; nothing is killed or parked when any is missing.
func TestCloseEpicRefusesWithoutItsGuards(t *testing.T) {
	e, term, loc := closeWorld(t)
	worker := handleIn(t, e, "block:w")
	if _, err := closeEpic(e, loc, CloseRequest{Session: "session:epic"}); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "--asked") {
		t.Errorf("without the user's words: %v", err)
	}
	if _, err := closeEpic(e, loc, CloseRequest{Session: "session:other", Asked: "close it"}); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "not an Epic linked") {
		t.Errorf("an unlinked session: %v", err)
	}
	if _, err := closeEpic(e, loc, CloseRequest{Session: "session:me", Asked: "close it"}); !errors.Is(err, ErrUsage) {
		t.Errorf("the caller's own session: %v", err)
	}
	if _, err := closeEpic(e, Location{Block: "block:w"}, CloseRequest{Session: "session:epic", Asked: "close it"}); !errors.Is(err, ErrRefused) {
		t.Errorf("a worker closing its own Epic: %v", err)
	}
	if len(term.killed) != 0 || !recordOf(t, e, worker).Live() {
		t.Errorf("a refused close killed %v or parked the worker", term.killed)
	}
	if links, _ := e.Store.Links(); len(links) != 1 {
		t.Errorf("a refused close unlinked: %+v", links)
	}
}

// An agent of the Epic that is working, waiting on a dialog, reports no
// state, or holds unread mail holds the close, named, until --force; the
// narrator's own state does not.
func TestCloseEpicWaitsForItsAgentsToRestUnlessForced(t *testing.T) {
	e, term, loc := closeWorld(t)
	orch, worker := handleIn(t, e, "block:o"), handleIn(t, e, "block:w")
	inbox := filepath.Join(e.Paths.Root(), "agents", string(worker), "inbox", "new")
	for _, c := range []struct {
		name  string
		setup func()
		want  string
	}{
		{"working", func() { term.states = map[string]rex.Status{"block:o": {State: "working"}} }, string(orch) + ": working"},
		{"blocked", func() { term.states = map[string]rex.Status{"block:o": {State: "blocked"}} }, string(orch) + ": blocked"},
		{"no state", func() { term.states = nil; term.state = "" }, "reports no state"},
		{"unread", func() {
			term.states, term.state = map[string]rex.Status{"block:n": {State: "working"}}, "idle"
			if err := os.MkdirAll(inbox, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(inbox, "m1.md"), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, string(worker) + ": 1 unread"},
	} {
		c.setup()
		_, err := closeEpic(e, loc, CloseRequest{Session: "session:epic", Asked: "close it"})
		if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), c.want) || !forceOnlyInNextAction(err) {
			t.Errorf("%s: %v, want a refusal naming %q", c.name, err, c.want)
		}
		if len(term.killed) != 0 {
			t.Fatalf("%s: killed %v", c.name, term.killed)
		}
	}
	if ids, _ := amq.Unread(e.Paths.Root(), string(worker)); len(ids) != 1 {
		t.Fatalf("the unread mail fixture: %v", ids)
	}
	res, err := closeEpic(e, loc, CloseRequest{Session: "session:epic", Asked: "close it anyway", Force: true})
	if err != nil || len(res.Parked) != 3 || !slices.Equal(term.killed, []string{"session:epic"}) {
		t.Fatalf("forced: %+v %v, killed %v", res, err, term.killed)
	}
}

// A close that failed part way finishes when run again: a session already
// killed is not an error, and the agents left live are parked then.
// A waker that will not retire does not hold the close up under the lifecycle
// lock: the close stands (killed, parked, unlinked), says which departure is
// left unfinished, and collection finishes it once amq retires the waker.
func TestCloseEpicLeavesAWakerThatWillNotRetireToCollection(t *testing.T) {
	e, term, loc := closeWorld(t)
	worker := handleIn(t, e, "block:w")
	fake, ok := e.AMQ.(*amq.Fake)
	if !ok {
		t.Skip("injecting a failed retire needs amq.Fake")
	}
	e.AMQ = fake.WithFail(func(op string, args []string) error {
		if op == "wake check" && slices.Contains(args, string(worker)) {
			return errors.New("injected retire failure")
		}
		return nil
	})
	res, err := closeEpic(e, loc, CloseRequest{Session: "session:epic", Asked: "close it"})
	if err == nil || !strings.Contains(err.Error(), "injected") || !strings.Contains(err.Error(), string(worker)) {
		t.Fatalf("first close: %v, want the injected failure, naming %s", err, worker)
	}
	if !slices.Contains(res.Parked, worker) || !res.Unlinked {
		t.Fatalf("the close did not stand: %+v", res)
	}
	if p := recordOf(t, e, worker).departure(); p == nil || !p.Unfinished || p.DepartReason != store.DepartEpicClosed {
		t.Fatalf("the worker's departure: %+v, want epic_closed and unfinished", p)
	}
	e.AMQ = fake.WithFail(nil)
	if err := e.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	if p := recordOf(t, e, worker).departure(); p.Unfinished || wakerLive(t, e, string(worker)) {
		t.Fatalf("collection did not finish the departure: %+v waker=%v", p, wakerLive(t, e, string(worker)))
	}
	if !slices.Equal(term.killed, []string{"session:epic"}) {
		t.Errorf("killed %v, want one kill", term.killed)
	}
}

// forceOnlyInNextAction reports whether err is a busy refusal that names
// --force only as its next action, never in its message.
func forceOnlyInNextAction(err error) bool {
	f, ok := fault.As(err)
	return ok && f.Code == fault.Busy && strings.Contains(f.NextAction, "--force") && !strings.Contains(f.Message, "--force")
}

func plantUnreadMail(t *testing.T, e Env, h core.Handle, id, body string) {
	t.Helper()
	inbox := filepath.Join(e.Paths.Root(), "agents", string(h), "inbox", "new")
	if err := os.MkdirAll(inbox, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(inbox, id+".md"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Frozen unread mail in a stopped Epic (where doorbells are deferred via
// CodeEpicStopped) or for an idle agent halted on a current-turn TurnError
// must not trap `epic close` in not_at_rest. Active states (working, blocked,
// draft in input box, leftover child process), stale TurnErrors from another
// session, TurnLimits, and waking mail on healthy agents still hold the close.
func TestCloseEpicIgnoresFrozenUnreadMailInStoppedOrTurnErroredEpic(t *testing.T) {
	t.Run("stopped epic with idle agent holding unread mail closes without --force", func(t *testing.T) {
		e, term, loc := closeWorld(t)
		worker := handleIn(t, e, "block:w")
		plantUnreadMail(t, e, worker, "m1", "wake up")
		if err := e.Store.PutEpicStop(store.EpicStop{SessionID: "session:epic", By: "claude-01", At: e.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
		res, err := closeEpic(e, loc, CloseRequest{Session: "session:epic", Asked: "close stopped epic"})
		if err != nil || len(res.Parked) != 3 || !slices.Equal(term.killed, []string{"session:epic"}) {
			t.Fatalf("close stopped epic: res=%+v err=%v killed=%v", res, err, term.killed)
		}
	})

	t.Run("turn_error idle agent holding unread mail closes without --force", func(t *testing.T) {
		e, term, loc := closeWorld(t)
		worker := handleIn(t, e, "block:w")
		rec := recordOf(t, e, worker)
		plantUnreadMail(t, e, worker, "m1", "wake up")
		if err := e.Store.PutTurnError(worker, store.TurnError{At: e.Now().UTC(), By: turnKey(rec), Detail: "api quota"}); err != nil {
			t.Fatal(err)
		}
		res, err := closeEpic(e, loc, CloseRequest{Session: "session:epic", Asked: "close wedged epic"})
		if err != nil || len(res.Parked) != 3 || !slices.Equal(term.killed, []string{"session:epic"}) {
			t.Fatalf("close turn_error epic: res=%+v err=%v killed=%v", res, err, term.killed)
		}
	})

	t.Run("stale turn_error, turn_limit, and healthy peer unread mail still hold close", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			setup func(t *testing.T, e Env, orch, worker core.Handle)
			want  string
		}{
			{
				name: "stale TurnError from prior session",
				setup: func(t *testing.T, e Env, _, worker core.Handle) {
					plantUnreadMail(t, e, worker, "m1", "wake up")
					if err := e.Store.PutTurnError(worker, store.TurnError{At: e.Now().UTC(), By: string(worker) + "/other-session", Detail: "old"}); err != nil {
						t.Fatal(err)
					}
				},
				want: ": 1 unread message(s)",
			},
			{
				name: "TurnLimit is not TurnError",
				setup: func(t *testing.T, e Env, _, worker core.Handle) {
					plantUnreadMail(t, e, worker, "m1", "wake up")
					rec := recordOf(t, e, worker)
					if err := e.Store.PutTurnLimit(worker, store.TurnLimit{At: e.Now().UTC(), By: turnKey(rec), Detail: "max invocations"}); err != nil {
						t.Fatal(err)
					}
				},
				want: ": 1 unread message(s)",
			},
			{
				name: "lead has TurnError while healthy worker holds unread mail",
				setup: func(t *testing.T, e Env, orch, worker core.Handle) {
					plantUnreadMail(t, e, orch, "m1", "frozen")
					plantUnreadMail(t, e, worker, "m2", "active")
					rec := recordOf(t, e, orch)
					if err := e.Store.PutTurnError(orch, store.TurnError{At: e.Now().UTC(), By: turnKey(rec), Detail: "err"}); err != nil {
						t.Fatal(err)
					}
				},
				want: ": 1 unread message(s)",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				e, term, loc := closeWorld(t)
				orch, worker := handleIn(t, e, "block:o"), handleIn(t, e, "block:w")
				tc.setup(t, e, orch, worker)
				_, err := closeEpic(e, loc, CloseRequest{Session: "session:epic", Asked: "close it"})
				f, ok := fault.As(err)
				if !ok || f.Code != fault.Busy || f.Details["reason"] != "not_at_rest" || !strings.Contains(f.Message, tc.want) {
					t.Fatalf("got err=%v (fault=%+v), want not_at_rest containing %q", err, f, tc.want)
				}
				if strings.Contains(f.Message, "ask the user again") || strings.Contains(f.Hint, "only when the user says") {
					t.Errorf("busy refusal still demands separate user --force confirmation: msg=%q hint=%q", f.Message, f.Hint)
				}
				if len(term.killed) != 0 {
					t.Fatalf("refused close killed %v", term.killed)
				}
			})
		}
	})

	t.Run("active states remain unsettled even in stopped or turn_error epic", func(t *testing.T) {
		for _, mode := range []string{"stopped", "turn_error"} {
			for _, tc := range []struct {
				name  string
				setup func(t *testing.T, e *Env, term *fakeTerm, worker core.Handle)
				want  string
			}{
				{
					name: "working",
					setup: func(_ *testing.T, _ *Env, term *fakeTerm, _ core.Handle) {
						term.states = map[string]rex.Status{"block:w": {State: "working"}}
					},
					want: ": working",
				},
				{
					name: "blocked",
					setup: func(_ *testing.T, _ *Env, term *fakeTerm, _ core.Handle) {
						term.states = map[string]rex.Status{"block:w": {State: "blocked"}}
					},
					want: ": blocked",
				},
				{
					name: "draft in input box",
					setup: func(t *testing.T, e *Env, term *fakeTerm, worker core.Handle) {
						// Put a Codex worker with TurnIdle overriding frozen OSC working
						// and an unsent user draft in the input box so LazyScreen inspects
						// the VT capture and reports BoxDraft.
						rec := recordOf(t, *e, worker)
						rec.Kind = core.Codex
						if err := e.Store.PutIdentity(rec.Identity); err != nil {
							t.Fatal(err)
						}
						if err := e.Store.PutTurn(worker, store.TurnRecord{
							Seq:         1,
							Phase:       core.TurnIdle,
							At:          e.Now().UTC(),
							Incarnation: rec.lease.Incarnation,
							SessionID:   rec.Session(),
						}); err != nil {
							t.Fatal(err)
						}
						term.states = map[string]rex.Status{"block:w": {State: "working"}}
						term.box = "still typing a draft"
					},
					want: ": draft in input box",
				},
				{
					name: "leftover child process",
					setup: func(_ *testing.T, _ *Env, term *fakeTerm, _ core.Handle) {
						term.states = map[string]rex.Status{
							"block:w": {State: "idle", Running: []string{"sleep 200"}},
						}
					},
					want: `still running: "sleep 200"`,
				},
			} {
				t.Run(mode+"/"+tc.name, func(t *testing.T) {
					e, term, loc := closeWorld(t)
					worker := handleIn(t, e, "block:w")
					plantUnreadMail(t, e, worker, "m1", "frozen")
					if mode == "stopped" {
						if err := e.Store.PutEpicStop(store.EpicStop{SessionID: "session:epic", By: "claude-01", At: e.Now().UTC()}); err != nil {
							t.Fatal(err)
						}
					} else {
						rec := recordOf(t, e, worker)
						if err := e.Store.PutTurnError(worker, store.TurnError{At: e.Now().UTC(), By: turnKey(rec), Detail: "err"}); err != nil {
							t.Fatal(err)
						}
					}
					tc.setup(t, &e, term, worker)
					_, err := closeEpic(e, loc, CloseRequest{Session: "session:epic", Asked: "close it"})
					f, ok := fault.As(err)
					if !ok || f.Code != fault.Busy || f.Details["reason"] != "not_at_rest" || !strings.Contains(f.Message, tc.want) {
						t.Fatalf("%s/%s: got err=%v (fault=%+v), want not_at_rest containing %q", mode, tc.name, err, f, tc.want)
					}
					if len(term.killed) != 0 {
						t.Fatalf("refused close killed %v", term.killed)
					}
				})
			}
		}
	})

	t.Run("corrupt stop or turn_error state fails closed when waking mail exists", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			path func(e Env, worker core.Handle) string
		}{
			{"corrupt stopped.json", func(e Env, _ core.Handle) string {
				return filepath.Join(e.Paths.SessionDir("session:epic"), "stopped.json")
			}},
			{"corrupt turn-error", func(e Env, worker core.Handle) string {
				return filepath.Join(e.Paths.Home, "turn-error", string(worker)+".json")
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				e, term, loc := closeWorld(t)
				worker := handleIn(t, e, "block:w")
				plantUnreadMail(t, e, worker, "m1", "wake up")
				p := tc.path(e, worker)
				if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte("{bad json"), 0o600); err != nil {
					t.Fatal(err)
				}
				if _, err := closeEpic(e, loc, CloseRequest{Session: "session:epic", Asked: "close it"}); err == nil {
					t.Fatalf("%s: expected error, got nil", tc.name)
				}
				if len(term.killed) != 0 {
					t.Fatalf("%s: killed %v", tc.name, term.killed)
				}
			})
		}
	})

	t.Run("missing --asked is still refused even on stopped or turn_error epic with --force", func(t *testing.T) {
		for _, mode := range []string{"stopped", "turn_error"} {
			t.Run(mode, func(t *testing.T) {
				e, term, loc := closeWorld(t)
				worker := handleIn(t, e, "block:w")
				if mode == "stopped" {
					if err := e.Store.PutEpicStop(store.EpicStop{SessionID: "session:epic", By: "claude-01", At: e.Now().UTC()}); err != nil {
						t.Fatal(err)
					}
				} else {
					rec := recordOf(t, e, worker)
					if err := e.Store.PutTurnError(worker, store.TurnError{At: e.Now().UTC(), By: turnKey(rec), Detail: "err"}); err != nil {
						t.Fatal(err)
					}
				}
				_, err := closeEpic(e, loc, CloseRequest{Session: "session:epic", Force: true})
				f, ok := fault.As(err)
				if !ok || f.Code != fault.ConfirmationRequired || !errors.Is(err, ErrRefused) {
					t.Fatalf("%s without --asked: err=%v (fault=%+v), want confirmation_required", mode, err, f)
				}
				if len(term.killed) != 0 {
					t.Fatalf("%s without --asked killed %v", mode, term.killed)
				}
			})
		}
	})

	t.Run("retire and consult close keep waking-mail guard under stopped or turn_error", func(t *testing.T) {
		// Env.Retire without --force must still refuse an idle peer with waking
		// unread mail even when its Epic is stopped or the peer holds a matching
		// TurnError; the exception is strictly scoped to epic close.
		for _, mode := range []string{"stopped", "turn_error"} {
			t.Run("retire/"+mode, func(t *testing.T) {
				e, term, _ := closeWorld(t)
				worker := handleIn(t, e, "block:w")
				plantUnreadMail(t, e, worker, "m1", "wake up")
				if mode == "stopped" {
					if err := e.Store.PutEpicStop(store.EpicStop{SessionID: "session:epic", By: "claude-01", At: e.Now().UTC()}); err != nil {
						t.Fatal(err)
					}
				} else {
					rec := recordOf(t, e, worker)
					if err := e.Store.PutTurnError(worker, store.TurnError{At: e.Now().UTC(), By: turnKey(rec), Detail: "err"}); err != nil {
						t.Fatal(err)
					}
				}
				_, err := e.Retire(context.Background(), Location{Server: fakeServer, Block: "block:o"}, RetireRequest{Handle: worker})
				f, ok := fault.As(err)
				if !ok || f.Code != fault.Busy || f.Details["reason"] != "not_at_rest" || !strings.Contains(f.Message, "1 unread message") {
					t.Fatalf("retire/%s: err=%v (fault=%+v), want busy not_at_rest unread", mode, err, f)
				}
				if len(term.closed) != 0 {
					t.Fatalf("retire/%s closed blocks %v", mode, term.closed)
				}
			})
		}

		// consultUnrest without --force must still refuse an adopted consultant
		// holding waking unread mail even with a matching TurnError.
		t.Run("consult/turn_error", func(t *testing.T) {
			e, term, _ := closeWorld(t)
			worker := handleIn(t, e, "block:w")
			rec := recordOf(t, e, worker)
			rec.Kind = core.Codex
			if err := e.Store.PutIdentity(rec.Identity); err != nil {
				t.Fatal(err)
			}
			plantUnreadMail(t, e, worker, "m1", "wake up")
			if err := e.Store.PutTurnError(worker, store.TurnError{At: e.Now().UTC(), By: turnKey(rec), Detail: "err"}); err != nil {
				t.Fatal(err)
			}
			term.states = map[string]rex.Status{"block:w": {State: "idle"}}
			why, err := e.consultUnrest(context.Background(), store.ConsultReceipt{Block: "block:w", Harness: core.Codex}, &rec, string(worker))
			if err != nil || !strings.Contains(why, "1 unread message") {
				t.Fatalf("consultUnrest with TurnError = %q, %v; want unread message refusal", why, err)
			}
		})
	})
}
