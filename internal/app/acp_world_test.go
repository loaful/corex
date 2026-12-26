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
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
)

// ACPWorld is a fake Rex and a fake amq for the tests of internal/acp, which
// drive a server over its two streams and play its Epics' leads. They live
// here, in package app_test, because internal/acp imports this package.
type ACPWorld struct {
	t    *testing.T
	e    Env
	term *fakeTerm
	Dir  string // a directory a client works in

	mu sync.Mutex
	// Starting, when set, runs as an Epic's session starts, before its lead's
	// first hook.
	Starting func()
	leads    int
}

// NewACPWorld is a world with no Epic and no Hub.
func NewACPWorld(t *testing.T) *ACPWorld {
	t.Helper()
	term := &fakeTerm{state: "idle", windows: map[string]string{}, states: map[string]rex.Status{}}
	e := fixture(t, term)
	e.AMQ = &amq.Fake{}
	if err := unplant(e.Store, "codex"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	e.TranscriptHome = t.TempDir()
	trustTemp(t, e)
	w := &ACPWorld{t: t, term: term, Dir: physical(t, t.TempDir())}
	w.e = fromUser(e)
	term.sessionStarted = func(session string, blocks []string) {
		w.mu.Lock()
		starting := w.Starting
		w.leads++
		n := w.leads
		w.mu.Unlock()
		if starting != nil {
			starting()
		}
		h := core.Handle(fmt.Sprintf("claude-%d", 20+n))
		put(t, e, seed{Handle: h, Kind: core.Claude, Role: implementerRole, BlockID: blocks[0], SessionID: session,
			AgentPID: os.Getpid(), AgentSessionID: "s-" + session, AdoptedAt: time.Now()})
		w.turn(blocks[0], h, "working")
	}
	term.pressed = func(block, key string) {
		if key == interruptKey {
			term.mu.Lock()
			term.states[block] = rex.Status{State: "idle"}
			term.mu.Unlock()
		}
	}
	return w
}

// turn sets what the lead h in block is doing, as its hooks and Rex tell it.
func (w *ACPWorld) turn(block string, h core.Handle, state string) {
	w.term.mu.Lock()
	w.term.states[block] = rex.Status{State: state}
	w.term.mu.Unlock()
	if state == "working" {
		if err := w.e.Store.PutTurn(h, store.TurnRecord{Phase: core.TurnWorking, At: time.Now()}); err != nil {
			w.t.Error(err)
		}
	}
}

// FailNextSession makes Rex refuse the next Epic's session once wait returns,
// with an error as long as the command it quotes.
func (w *ACPWorld) FailNextSession(wait func()) {
	w.term.mu.Lock()
	defer w.term.mu.Unlock()
	w.term.creating = func() {
		wait()
		w.term.newSessionErr = errors.New("rex api call session.create " + strings.Repeat("x", 5000) + ": exit 1: Error: too many sessions")
		w.term.creating = func() { w.term.newSessionErr = nil }
	}
}

// Env is the world as the user's own shell runs corex in it.
func (w *ACPWorld) Env() Env { return w.e }

// Epic is one of the world's Epics, as its lead has it.
type Epic struct {
	w       *ACPWorld
	Session string
	block   string
	handle  core.Handle
}

// Epic is the n-th Epic opened, from 1.
func (w *ACPWorld) Epic(n int) Epic {
	w.t.Helper()
	w.term.mu.Lock()
	defer w.term.mu.Unlock()
	if len(w.term.sessions_) < n {
		w.t.Fatalf("%d Epics were opened, want %d", len(w.term.sessions_), n)
	}
	return Epic{w: w, Session: fmt.Sprintf("session:epic-%d", n), block: fmt.Sprintf("block:epic-%d-1", n), handle: core.Handle(fmt.Sprintf("claude-%d", 20+n))}
}

// Opened is how many Epics were.
func (w *ACPWorld) Opened() int {
	w.term.mu.Lock()
	defer w.term.mu.Unlock()
	return len(w.term.sessions_)
}

// Name is the Epic's name, as `epic list` shows it, and its Rex session's.
func (p Epic) Name() (epic, session string) {
	p.w.t.Helper()
	lc, _, err := p.w.e.Store.EpicLifecycle(p.Session)
	if err != nil {
		p.w.t.Fatal(err)
	}
	rs, err := p.w.term.InspectSession(context.Background(), p.Session)
	if err != nil {
		p.w.t.Fatal(err)
	}
	return lc.Name, rs.Label
}

// Brief is what the lead was started with, and where.
func (p Epic) Brief() (brief, dir string) {
	p.w.term.mu.Lock()
	defer p.w.term.mu.Unlock()
	pane := p.w.term.sessions_[len(p.w.term.sessions_)-1].panes[0]
	return pane.Command[len(pane.Command)-1], pane.Dir
}

func (p Epic) env() Env {
	e := p.w.e
	e.Ancestors = func() ([]proc, error) {
		return []proc{{PID: 9001, Name: "corex"}, {PID: 9000, Name: "zsh"}, {PID: os.Getpid(), Name: "claude"}}, nil
	}
	return e
}

// Ask is the lead's `corex epic ask`, after which it ends its turn.
func (p Epic) Ask(question string, choices ...string) int64 {
	p.w.t.Helper()
	res, err := p.env().AskUser(context.Background(), envOf("CLAUDE_CODE_SESSION_ID", "s-"+p.Session, "REX_BLOCK", p.block), AskRequest{Question: question, Choices: choices})
	if err != nil {
		p.w.t.Fatal(err)
	}
	p.w.turn(p.block, p.handle, "idle")
	return res.Seq
}

// HandBack is the lead's `corex epic handback`, after which it ends its turn.
func (p Epic) HandBack(report string) {
	p.w.t.Helper()
	if _, _, err := p.env().RecordHandBackWith(context.Background(), Location{Block: p.block}, HandBackRequest{Body: report}); err != nil {
		p.w.t.Fatal(err)
	}
	p.w.turn(p.block, p.handle, "idle")
}

// Read takes the lead's unread mail, as `corex mail drain` does, starting a
// turn on it.
func (p Epic) Read() []string {
	p.w.t.Helper()
	root, h := p.w.e.Paths.Root(), string(p.handle)
	ids, err := amq.IDs(root, h, amq.BoxUnread)
	if err != nil {
		p.w.t.Fatal(err)
	}
	for _, dir := range []string{"inbox/cur", "receipts"} {
		if err := os.MkdirAll(filepath.Join(root, "agents", h, dir), 0o700); err != nil {
			p.w.t.Fatal(err)
		}
	}
	var out []string
	for _, id := range ids {
		from := filepath.Join(root, "agents", h, "inbox", "new", id+".md")
		b, err := os.ReadFile(from)
		if err != nil {
			p.w.t.Fatal(err)
		}
		_, body, _ := strings.Cut(strings.TrimPrefix(string(b), "---\n"), "\n---\n")
		out = append(out, strings.TrimSpace(body))
		if err := os.Rename(from, filepath.Join(root, "agents", h, "inbox", "cur", id+".md")); err != nil {
			p.w.t.Fatal(err)
		}
		r, _ := json.Marshal(amq.Receipt{Schema: amq.MailboxSchema, MsgID: id, Consumer: h, Stage: "drained", EmittedAt: time.Now()})
		if err := os.WriteFile(filepath.Join(root, "agents", h, "receipts", id+"__"+h+"__drained.json"), r, 0o600); err != nil {
			p.w.t.Fatal(err)
		}
	}
	if len(out) > 0 {
		p.w.turn(p.block, p.handle, "working")
	}
	return out
}

// Unread is how many messages wait for the lead.
func (p Epic) Unread() int {
	p.w.t.Helper()
	ids, err := amq.IDs(p.w.e.Paths.Root(), string(p.handle), amq.BoxUnread)
	if err != nil {
		p.w.t.Fatal(err)
	}
	return len(ids)
}

// Working reports whether the lead is in a turn.
func (p Epic) Working() bool {
	p.w.term.mu.Lock()
	defer p.w.term.mu.Unlock()
	return p.w.term.states[p.block].State == "working"
}

// Stubborn makes the lead's turn go on whatever is pressed.
func (p Epic) Stubborn() {
	p.w.term.mu.Lock()
	defer p.w.term.mu.Unlock()
	p.w.term.pressed = nil
}

// Leave ends the lead's process, as its watcher then records.
func (p Epic) Leave() {
	p.w.t.Helper()
	l, _, err := p.w.e.Store.LeaseOf(p.handle)
	if err == nil {
		_, err = p.w.e.Store.ReleaseLease(p.handle, l.Epoch, store.Departure{Reason: store.DepartSessionEnd, At: time.Now()})
	}
	if err != nil {
		p.w.t.Fatal(err)
	}
}

// ToldStopped is whether `epic list` and `epic show` say the Epic is stopped.
func (p Epic) ToldStopped() bool {
	p.w.t.Helper()
	hub, err := p.w.e.epicHubDir(p.Session)
	if err != nil {
		p.w.t.Fatal(err)
	}
	stopped, _ := told(p.w.t, p.w.e, hub, p.Session)
	return stopped
}

// Killed reports whether the Epic's Rex session was ended.
func (p Epic) Killed() bool {
	p.w.term.mu.Lock()
	defer p.w.term.mu.Unlock()
	return slices.Contains(p.w.term.killed, p.Session)
}

// ForeignEpic opens an Epic with the Operator's own command.
func (w *ACPWorld) ForeignEpic() Epic {
	w.t.Helper()
	op, err := w.e.ResolveOperator(userEnv)
	if err != nil {
		w.t.Fatal(err)
	}
	if _, err := w.e.OpenEpicFor(context.Background(), op, EpicRequest{Name: "own", Dir: w.Dir, Asked: "do it"}); err != nil {
		w.t.Fatal(err)
	}
	return w.Epic(w.Opened())
}
