package app

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
)

// occupy gives h the state an occupant leaves behind: its announcement
// ledger, sent cursor, inject log, titles, task note, turn and turn error,
// the Codex error it was told, a queued window note, and its activity
// recency.
func occupy(t *testing.T, e Env, h core.Handle) {
	t.Helper()
	at := time.Now()
	if err := os.MkdirAll(filepath.Join(e.Paths.Home, "title-state"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.Paths.Home, "title-state", string(h)), []byte(`{"desired":"old task"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, err := range []error{
		e.Store.SetAnnounced(h, []string{"m1"}, at),
		e.Store.SetSentCursor(h, "m0"),
		e.Store.RecordInject(h, core.Outcome{Progress: core.Accepted}, at),
		e.Store.SetTitlesShown(h, map[string]string{"s-old": "old task"}),
		e.Store.SetTaskAsked(h, "s-old"),
		e.Store.PutTurnError(h, store.TurnError{At: at, By: "test"}),
		e.Store.PutCodexErrorTold(h, store.CodexErrorTold{By: "test", Row: "7", At: at, Digest: "d"}),
		e.Store.PutTurn(h, store.TurnRecord{Seq: 1, Phase: core.TurnIdle, At: at}),
		e.Store.AddWindowNote(h, "claude-02 joined your window"),
		e.Store.TouchActivity(h, at),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	if left := occupantFiles(t, e, h); len(left) < 10 {
		t.Fatalf("setup: the occupant's state is %v", left)
	}
}

// occupantFiles are the files under the adapter's home named for h, other
// than what amq owns (its mailbox and quarantine, under the amq root) and
// lock files.
func occupantFiles(t *testing.T, e Env, h core.Handle) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(e.Paths.Home, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path == e.Paths.Root() {
				return filepath.SkipDir
			}
			return nil
		}
		name := strings.TrimPrefix(d.Name(), ".")
		if strings.HasSuffix(name, ".lock") || (name != string(h) && !strings.HasPrefix(name, string(h)+".")) {
			return nil
		}
		rel, _ := filepath.Rel(e.Paths.Home, path)
		out = append(out, rel)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func departedLongAgo(h core.Handle, reason string, unfinished bool) seed {
	long := time.Now().Add(-ReserveFor - time.Hour)
	return seed{Handle: h, Kind: core.Codex, Server: fakeServer, BlockID: "block:" + string(h), SessionID: "session:s", WindowID: "window:1",
		AdoptedAt: long, DepartedAt: &long, DepartReason: reason, Departing: unfinished}
}

// Collection forgets a handle past its reservation with every trace of its
// occupant, so a new agent given the handle hears none of the old one's
// window notes and is not taken for the one the user spoke to last.
func TestAReusedHandleGetsNoOldNotesOrActivity(t *testing.T) {
	e := realAmqEnv(t, &fakeTerm{state: "idle", windows: map[string]string{}})
	ctx := context.Background()
	add(t, e, departedLongAgo("codex-05", store.DepartSessionEnd, false))
	occupy(t, e, "codex-05")
	if err := e.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	if hasIdentity(e, "codex-05") {
		t.Fatal("a finished departure past its reservation was kept")
	}
	if left := occupantFiles(t, e, "codex-05"); len(left) != 0 {
		t.Fatalf("forgetting left the occupant's state: %v", left)
	}
	add(t, e, seed{Handle: "codex-05", Kind: core.Codex, Server: fakeServer, BlockID: "block:new", SessionID: "session:t", WindowID: "window:2", AdoptedAt: time.Now()})
	if notes, err := e.Store.TakeWindowNotes("codex-05"); err != nil || len(notes) != 0 {
		t.Fatalf("the new agent of codex-05 got the old one's notes: %q %v", notes, err)
	}
	if at, ok, err := e.Store.ActivityAt("codex-05"); err != nil || ok {
		t.Fatalf("the new agent of codex-05 has the old one's activity (%v at %v): %v", ok, at, err)
	}
}

// A forget that fails part-way keeps the identity, so the next collection
// pass forgets what is left; nothing removed is ever orphaned behind a
// missing identity.
func TestAPartialForgetIsResumed(t *testing.T) {
	e := realAmqEnv(t, &fakeTerm{state: "idle", windows: map[string]string{}})
	ctx := context.Background()
	add(t, e, departedLongAgo("codex-05", store.DepartSessionEnd, false))
	occupy(t, e, "codex-05")
	// The ledger cannot be removed while a directory with a file in it
	// stands in its place.
	ledger := filepath.Join(e.Paths.Home, "ledger", "codex-05.json")
	if err := os.Remove(ledger); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ledger, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := e.Collect(ctx); err == nil {
		t.Fatal("a forget that could not remove the ledger reported nothing")
	}
	if !hasIdentity(e, "codex-05") {
		t.Fatal("a failed forget removed the identity, so nothing will remove what it left")
	}
	// Everything but the ledger in the way went; the identity stays.
	if left := occupantFiles(t, e, "codex-05"); len(left) != 1 || left[0] != filepath.Join("identities", "codex-05.json") {
		t.Fatalf("a failed removal stopped the rest of the forget: left %v", left)
	}
	if err := os.RemoveAll(ledger); err != nil {
		t.Fatal(err)
	}
	if err := e.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	if hasIdentity(e, "codex-05") {
		t.Fatal("the next pass did not finish the forget")
	}
	if left := occupantFiles(t, e, "codex-05"); len(left) != 0 {
		t.Fatalf("the resumed forget left the occupant's state: %v", left)
	}
}

// The roster's forget, for a handle of a closed Epic, is as complete as
// collection's.
func TestARosterSweepForgetsEveryTraceOfTheOccupant(t *testing.T) {
	e := realAmqEnv(t, &fakeTerm{state: "idle", windows: map[string]string{}})
	ctx := context.Background()
	past := time.Now().Add(-time.Hour)
	add(t, e, seed{Handle: "codex-02", Kind: core.Codex, Server: fakeServer, BlockID: "block:codex-02", SessionID: "session:closed",
		AdoptedAt: past, DepartedAt: &past, DepartReason: store.DepartEpicClosed})
	occupy(t, e, "codex-02")
	rep, err := e.SweepRoster(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Forgotten) != 1 || hasIdentity(e, "codex-02") {
		t.Fatalf("the closed Epic's handle was not forgotten: %+v", rep)
	}
	if left := occupantFiles(t, e, "codex-02"); len(left) != 0 {
		t.Fatalf("the roster's forget left the occupant's state: %v", left)
	}
}

// closeAfterList runs after once its Terminal has listed session's blocks,
// before the lister uses them.
type closeAfterList struct {
	Terminal
	session string
	after   func()
}

func (r *closeAfterList) ListBlocks(ctx context.Context, session string) ([]rex.Block, error) {
	blocks, err := r.Terminal.ListBlocks(ctx, session)
	if session == r.session && r.after != nil {
		after := r.after
		r.after = nil
		after()
	}
	return blocks, err
}

// A join note composed from a roster read before its recipient left and
// was forgotten is not left for the next agent given the handle: the note
// is written only while the recipient still holds the lease it was read
// with, under the lock its forget takes.
func TestAStaleJoinNoteIsNotLeftForTheNextHolder(t *testing.T) {
	ctx := context.Background()
	e, term, operator := closeWorld(t)
	target := recordOf(t, e, handleIn(t, e, "block:w"))
	joining := recordOf(t, e, handleIn(t, e, "block:n"))
	roster := mustAgents(t, e)
	lister := &closeAfterList{Terminal: term, session: "session:epic", after: func() {
		// The recipient moves to another Epic, which is force-closed:
		// its handle is forgotten with everything its occupant left.
		other := core.SessionKey{Server: fakeServer, SessionID: "session:other"}
		if err := e.Store.PutLink(core.Link{Personal: core.SessionKey{Server: fakeServer, SessionID: "session:me"}, Epic: other}); err != nil {
			t.Fatal(err)
		}
		if err := term.MoveBlock(ctx, other.SessionID, target.BlockID, "block:x"); err != nil {
			t.Fatal(err)
		}
		layout, err := e.loadSession(ctx, fakeServer, "session:epic")
		if err != nil {
			t.Fatal(err)
		}
		if err := e.CollectSession(ctx, layout); err != nil {
			t.Fatal(err)
		}
		res, err := closeEpic(e, operator, CloseRequest{Session: other.SessionID, Force: true, Asked: "close the test epic"})
		if err != nil || !res.Changed || hasIdentity(e, target.Handle) {
			t.Fatalf("setup: close the other Epic: %+v %v", res, err)
		}
	}}
	joiner := e
	joiner.Rex = lister
	joiner.joinSession(ctx, joining, rex.Block{ID: joining.BlockID, WindowID: joining.WindowID, SessionID: joining.SessionID}, roster, true)
	if left := occupantFiles(t, e, target.Handle); len(left) != 0 {
		t.Fatalf("a stale join note outlived the forget: %v", left)
	}
	add(t, e, seed{Handle: target.Handle, Kind: core.Pi, Server: fakeServer, BlockID: "block:new", SessionID: "session:replacement", WindowID: "window:new", AdoptedAt: e.Now()})
	if notes, err := e.Store.TakeWindowNotes(target.Handle); err != nil || len(notes) != 0 {
		t.Fatalf("the next holder of %s got the old occupant's notes: %q (%v)", target.Handle, notes, err)
	}
}

// foregroundAfter runs after, then reports the block gone, when an
// injector asks what runs in the block.
type foregroundAfter struct {
	Terminal
	after func()
}

func (r foregroundAfter) Foreground(context.Context, string) (rex.Process, bool, error) {
	r.after()
	return rex.Process{}, false, rex.ErrNotFound
}

// An injector still ringing when its occupant's Epic is force-closed and
// the handle forgotten logs nothing afterwards: the next holder of the
// handle starts with no doorbell history.
func TestALateInjectionLeavesNoHistoryForTheNextHolder(t *testing.T) {
	ctx := context.Background()
	e, term, operator := closeWorld(t)
	term.windows["block:inject"] = "window:w"
	const h = core.Handle("codex-05")
	add(t, e, seed{Handle: h, Kind: core.Codex, Server: fakeServer, BlockID: "block:inject", SessionID: "session:epic", WindowID: "window:w", AdoptedAt: e.Now()})
	injector := e
	injector.RexOn = func(string) Terminal {
		return foregroundAfter{Terminal: term, after: func() {
			res, err := closeEpic(e, operator, CloseRequest{Session: "session:epic", Force: true, Asked: "close the test epic"})
			if err != nil || !res.Changed || hasIdentity(e, h) {
				t.Fatalf("setup: close the Epic: %+v %v", res, err)
			}
		}}
	}
	if o := injector.Inject(ctx, InjectRequest{Handle: h, Root: e.Paths.Root()}); o.Code != core.CodeBlockGone {
		t.Fatalf("setup: the injection's outcome %+v, want block_gone", o)
	}
	if left := occupantFiles(t, e, h); len(left) != 0 {
		t.Fatalf("a late injection outlived the forget: %v", left)
	}
	add(t, e, seed{Handle: h, Kind: core.Codex, Server: fakeServer, BlockID: "block:new", SessionID: "session:other", WindowID: "window:new", AdoptedAt: e.Now()})
	if history, err := e.Store.InjectHistory(h); err != nil || len(history) != 0 {
		t.Fatalf("the next holder of %s got the old occupant's doorbell history: %+v (%v)", h, history, err)
	}
}

// `agent title` whose label write waited on the pane lock while its pane
// moved out and its old Epic was force-closed (which parks and forgets the
// handle) records the task, then says the label could not be set, and
// leaves nothing of the forgotten occupant behind. The pane lock, held by
// the test, orders the race: SetTask has recorded its task and waits for
// the lock when the move and the close run.
func TestALateAgentTitleLeavesNothingForTheNextHolder(t *testing.T) {
	ctx := context.Background()
	e, term, operator := closeWorld(t)
	target := recordOf(t, e, handleIn(t, e, "block:w"))
	unlock, err := e.Store.LockPane(ctx, target.BlockID)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := e.SetTask(ctx, Location{Block: target.BlockID}, "late task")
		done <- err
	}()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if rec, ok, err := e.agentOf(target.Handle); err == nil && ok && rec.Task == "late task" {
			break
		}
		if time.Now().After(deadline) {
			unlock()
			t.Fatal("SetTask never recorded its task")
		}
	}
	if err := term.MoveBlock(ctx, "session:other", target.BlockID, "block:x"); err != nil {
		t.Fatal(err)
	}
	res, err := closeEpic(e, operator, CloseRequest{Session: "session:epic", Force: true, Asked: "close the test epic"})
	if err != nil || !res.Changed || hasIdentity(e, target.Handle) {
		unlock()
		t.Fatalf("setup: close the Epic: %+v %v", res, err)
	}
	unlock()
	err = <-done
	if err == nil || !strings.Contains(err.Error(), "the task is recorded, but the pane label could not be set") || !strings.Contains(err.Error(), "no longer runs in "+target.BlockID) {
		t.Fatalf("the late `agent title` did not learn its handle was forgotten: %v", err)
	}
	if left := occupantFiles(t, e, target.Handle); len(left) != 0 {
		t.Fatalf("a late `agent title` outlived the forget: %v", left)
	}
}
