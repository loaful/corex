package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
)

// capturedClaude is a Claude Code pane over captured records: its program status
// is one of testdata/claude-status, read by the real client, and its screen
// the capture that goes with it.
type capturedClaude struct {
	*fakeTerm
	// statuses are what its looks read, one each; the last one holds.
	statuses []rex.Status
	// turn is the status of the turn a submitted doorbell opens.
	turn rex.Status
	vt   string
	// stuck: a written doorbell stays in the box. Otherwise it opens a turn.
	stuck bool
	typed string
}

func (p *capturedClaude) ProgramStatus(context.Context, string) (rex.Status, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.statuses[0]
	if len(p.statuses) > 1 {
		p.statuses = p.statuses[1:]
	}
	return st, true, nil
}

func (p *capturedClaude) CaptureVT(context.Context, string) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	vt := p.vt
	if p.typed != "" {
		glyph := "❯\u00a0" // the box's prompt, the last on screen
		i := strings.LastIndex(vt, glyph) + len(glyph)
		vt = vt[:i] + p.typed + vt[i:]
	}
	return vt, nil
}

func (p *capturedClaude) Write(_ context.Context, _ string, data string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.writes = append(p.writes, data)
	if p.stuck {
		p.typed = strings.TrimSuffix(strings.TrimPrefix(data, bracketedPasteStart), bracketedPasteEnd+"\r")
	} else {
		p.statuses = []rex.Status{p.turn}
	}
	return nil
}

func (p *capturedClaude) SendKeys(_ context.Context, _ string, keys ...string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.keys, p.typed = append(p.keys, keys...), ""
	return nil
}

const (
	oneShell     = "idle-one-shell"
	twoShells    = "idle-two-shells"
	newTurn      = "new-turn-before-hook"
	outlivedTurn = "idle-after-new-turn"
)

// capturedStatus is the root record of testdata/claude-status/<name>.json as
// the rex client reads it.
func capturedStatus(t *testing.T, name string) rex.Status {
	t.Helper()
	file, err := filepath.Abs(filepath.Join("testdata", "claude-status", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "rex")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexec cat '"+file+"'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	st, ok, err := rex.Client{Bin: bin}.ProgramStatus(context.Background(), block)
	if err != nil || !ok || st.UpdatedAt.IsZero() {
		t.Fatalf("%s: %+v %v %v", name, st, ok, err)
	}
	return st
}

func rootUpdatedAt(t *testing.T, name string) time.Time {
	t.Helper()
	return capturedStatus(t, name).UpdatedAt
}

// claudeWithMail is an env whose one agent, of kind, holds unread mail in a
// capturedClaude showing records, with its turn ledger at phase since at.
func claudeWithMail(t *testing.T, kind core.Kind, phase core.TurnPhase, at time.Time, records ...string) (Env, *capturedClaude) {
	t.Helper()
	pane := &capturedClaude{fakeTerm: &fakeTerm{}, turn: capturedStatus(t, newTurn), vt: agyFixture(t, "rex-claude-background-work")}
	for _, name := range records {
		pane.statuses = append(pane.statuses, capturedStatus(t, name))
	}
	e := fixture(t, pane.fakeTerm, "m1")
	e.Rex, e.RexOn = pane, func(string) Terminal { return pane }
	if err := putSeed(e.Store, seed{Handle: "codex", Kind: kind, Server: fakeServer, BlockID: block, AgentPID: os.Getpid()}); err != nil {
		t.Fatal(err)
	}
	rec := recordNamed(t, e, "codex")
	if err := e.Store.PutTurn("codex", store.TurnRecord{Seq: 1, Phase: phase, At: at, Incarnation: rec.lease.Incarnation, SessionID: rec.Session()}); err != nil {
		t.Fatal(err)
	}
	return e, pane
}

// Mail rings a Claude Code agent whose turn has ended while commands it
// started still run: its status says working, but only of those commands.
func TestADoorbellReachesAClaudeWithBackgroundWork(t *testing.T) {
	for _, record := range []string{oneShell, twoShells, outlivedTurn} {
		t.Run(record, func(t *testing.T) {
			// The Stop hook wrote idle just before Claude updated its status.
			e, pane := claudeWithMail(t, core.Claude, core.TurnIdle, rootUpdatedAt(t, record).Add(-50*time.Millisecond), record)
			if o := inject(e); o.Progress != core.Accepted || o.Code != "" || len(pane.writes) != 1 {
				t.Fatalf("%+v, writes %d; want one accepted doorbell", o, len(pane.writes))
			}
		})
	}
}

// A new turn whose UserPromptSubmit hook has not written yet still holds the
// doorbell, though the same background shells run and the ledger says idle.
func TestADoorbellWaitsForAClaudeTurnBeforeItsHook(t *testing.T) {
	stopped := rootUpdatedAt(t, newTurn).Add(-time.Second)
	t.Run("under way as the doorbell looks", func(t *testing.T) {
		e, pane := claudeWithMail(t, core.Claude, core.TurnIdle, stopped, newTurn)
		if o := inject(e); o.Progress != core.Deferred || o.Code != core.CodeWorkingUnconfirmed || len(pane.writes) != 0 {
			t.Fatalf("%+v, writes %d; want deferred working_unconfirmed", o, len(pane.writes))
		}
	})
	t.Run("started between the look and the write", func(t *testing.T) {
		e, pane := claudeWithMail(t, core.Claude, core.TurnIdle, rootUpdatedAt(t, oneShell).Add(-50*time.Millisecond), oneShell, newTurn)
		if o := inject(e); o.Progress != core.Deferred || o.Code != core.CodeWorkingUnconfirmed || len(pane.writes) != 0 {
			t.Fatalf("%+v, writes %d; want deferred working_unconfirmed", o, len(pane.writes))
		}
	})
}

// Background shells that outlive a new turn change nothing of it: its hooks
// announce mail while it runs, whatever message the status still shows, and
// the doorbell rings once it is over.
func TestBackgroundWorkOutlivesAClaudeTurn(t *testing.T) {
	started := rootUpdatedAt(t, newTurn)
	for _, record := range []string{newTurn, outlivedTurn} {
		e, pane := claudeWithMail(t, core.Claude, core.TurnWorking, started.Add(100*time.Millisecond), record)
		e.Now = func() time.Time { return started.Add(time.Second) }
		if o := inject(e); o.Progress != core.Deferred || o.Code != core.CodeAgentWorking || len(pane.writes) != 0 {
			t.Fatalf("%s in a turn: %+v, writes %d; want deferred agent_working", record, o, len(pane.writes))
		}
	}
	e, pane := claudeWithMail(t, core.Claude, core.TurnIdle, rootUpdatedAt(t, outlivedTurn).Add(-50*time.Millisecond), outlivedTurn)
	if o := inject(e); o.Progress != core.Accepted || len(pane.writes) != 1 {
		t.Fatalf("after the turn: %+v, writes %d; want one accepted doorbell", o, len(pane.writes))
	}
}

// Background work is no sign that a doorbell was submitted: one that stays
// in the box is erased and rung again, never accepted.
func TestBackgroundWorkConfirmsNoDoorbell(t *testing.T) {
	e, pane := claudeWithMail(t, core.Claude, core.TurnIdle, rootUpdatedAt(t, oneShell).Add(-50*time.Millisecond), oneShell)
	pane.stuck = true
	if o := inject(e); o.Progress != core.Deferred || o.Code != "not_submitted" || len(pane.writes) != 1 || len(pane.keys) != 1 {
		t.Fatalf("%+v, writes %d, keys %v; want deferred not_submitted, erased", o, len(pane.writes), pane.keys)
	}
}

// Only Claude Code's status says so: the same record from Codex is a turn.
func TestBackgroundWorkIsClaudesAlone(t *testing.T) {
	e, pane := claudeWithMail(t, core.Codex, core.TurnIdle, rootUpdatedAt(t, oneShell).Add(-50*time.Millisecond), oneShell)
	if o := inject(e); o.Progress != core.Deferred || o.Code != core.CodeWorkingUnconfirmed || len(pane.writes) != 0 {
		t.Fatalf("%+v, writes %d; want deferred working_unconfirmed", o, len(pane.writes))
	}
}

// A close or a retire would kill the commands still running, so an agent at
// its prompt over them is not at rest for either.
func TestAClaudeWithBackgroundWorkIsNotAtRest(t *testing.T) {
	e, pane := claudeWithMail(t, core.Claude, core.TurnIdle, rootUpdatedAt(t, oneShell).Add(-50*time.Millisecond), oneShell)
	why, err := e.unrest(context.Background(), pane, recordNamed(t, e, "codex"))
	if err != nil || why != "codex: 1 shell still running" {
		t.Errorf("unrest %q (%v)", why, err)
	}
	rec := recordNamed(t, e, "codex")
	why, err = e.consultUnrest(context.Background(), store.ConsultReceipt{Block: block, Harness: core.Claude}, &rec, "codex")
	if err != nil || why != "codex: 1 shell still running" {
		t.Errorf("a consult's unrest %q (%v)", why, err)
	}
}

// The captures are what the tests above take them for: the background
// commands' own records are there in each, so only the root's message tells.
func TestTheCapturedStatusesHoldBackgroundWork(t *testing.T) {
	for name, msg := range map[string]string{oneShell: "1 shell still running", twoShells: "2 shells still running", newTurn: "", outlivedTurn: "1 monitor still running"} {
		b, err := os.ReadFile(filepath.Join("testdata", "claude-status", name+".json"))
		if err != nil {
			t.Fatal(err)
		}
		var res struct {
			Records []struct{ ID, State, Msg string }
		}
		if err := json.Unmarshal(b, &res); err != nil {
			t.Fatal(err)
		}
		if len(res.Records) < 2 || res.Records[0].ID != "" || res.Records[0].State != "working" || res.Records[0].Msg != msg || res.Records[1].State != "working" {
			t.Errorf("%s: %+v", name, res.Records)
		}
	}
}
