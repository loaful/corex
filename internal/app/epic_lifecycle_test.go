package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/crew"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
)

// Each distinct hand-back of a session takes the next Seq and its own
// digest; the same report recorded again (CRLF and surrounding blanks aside)
// keeps its Seq and leaves the stored one, time included, as it was, so the
// session's pulse does not change and the narrator is not told twice. The
// Epic's lifecycle lists each hand-back once and is marked hand_back.
func TestHandBackSeqAndDigestAcrossOverwrites(t *testing.T) {
	e, _, key := watcherWorld(t)
	ctx := context.Background()
	clock := time.Date(2026, 11, 15, 9, 0, 0, 0, time.UTC)
	e.Now = func() time.Time { return clock }
	record := func(body string) store.HandBack {
		t.Helper()
		h, _, err := e.RecordHandBackWith(ctx, Location{Block: "block:o"}, HandBackRequest{Body: body})
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	first := record("## Review queue\nPR #9\n")
	if first.Seq != 1 || first.Digest != store.HandBackDigest("## Review queue\nPR #9") || len(first.Digest) != len("sha256:")+64 {
		t.Fatalf("first hand-back %+v", first)
	}
	pulse, err := e.sessionPulse(key)
	if err != nil {
		t.Fatal(err)
	}
	clock = clock.Add(time.Minute)
	again := record("\r\n## Review queue\r\nPR #9\r\n\r\n")
	if again.Seq != 1 || again.Digest != first.Digest || !again.At.Equal(first.At) || again.Body != first.Body {
		t.Fatalf("the same report recorded again: %+v, first %+v", again, first)
	}
	if p, _ := e.sessionPulse(key); p.Digest() != pulse.Digest() {
		t.Fatal("recording the same report again changed the pulse, which tells the narrator again")
	}
	clock = clock.Add(time.Minute)
	second := record("## Review queue\nPR #9 merged\n")
	if second.Seq != 2 || second.Digest == first.Digest || second.Body != "## Review queue\nPR #9 merged\n" {
		t.Fatalf("a new report %+v", second)
	}
	if p, _ := e.sessionPulse(key); p.Digest() == pulse.Digest() {
		t.Fatal("a new report left the pulse unchanged")
	}
	stored, ok, err := e.Store.HandBack(key.SessionID)
	if err != nil || !ok || !reflect.DeepEqual(stored, second) {
		t.Fatalf("stored %+v %v %v, want %+v", stored, ok, err, second)
	}
	lc, ok, err := e.Store.EpicLifecycle(key.SessionID)
	if err != nil || !ok || lc.State != store.EpicHandBack || len(lc.HandBacks) != 2 {
		t.Fatalf("lifecycle %+v %v %v", lc, ok, err)
	}
	if h := lc.HandBacks[1]; h.Seq != 2 || h.Digest != second.Digest || h.By != "codex-01" || !h.At.Equal(second.At) {
		t.Errorf("lifecycle's second hand-back %+v", h)
	}
}

// A hand-back file written before Seq and Digest were kept still reads, and
// counts as the first: the same report again is Seq 1, a new one Seq 2.
func TestHandBackUpgradesALegacyFile(t *testing.T) {
	e, _, key := watcherWorld(t)
	ctx := context.Background()
	legacy := `{"by":"codex-01","at":"2026-11-01T00:00:00Z","body":"old report"}` + "\n"
	if err := os.MkdirAll(e.Paths.SessionDir(key.SessionID), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e.Paths.SessionDir(key.SessionID)+"/hand-back.json", []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	old, ok, err := e.Store.HandBack(key.SessionID)
	if err != nil || !ok || old.Seq != 0 || old.Digest != "" || old.Body != "old report" {
		t.Fatalf("legacy read %+v %v %v", old, ok, err)
	}
	h, _, err := e.RecordHandBackWith(ctx, Location{Block: "block:o"}, HandBackRequest{Body: "old report"})
	if err != nil || h.Seq != 1 || !h.At.Equal(old.At) || h.Digest != store.HandBackDigest("old report") {
		t.Fatalf("the legacy report again: %+v %v", h, err)
	}
	h, _, err = e.RecordHandBackWith(ctx, Location{Block: "block:o"}, HandBackRequest{Body: "new report"})
	if err != nil || h.Seq != 2 {
		t.Fatalf("after a legacy report: %+v %v", h, err)
	}
	b, _ := json.Marshal(store.HandBack{By: "x", Body: "y"})
	if string(b) != `{"by":"x","at":"0001-01-01T00:00:00Z","body":"y"}` {
		t.Errorf("a hand-back without Seq or Digest writes them: %s", b)
	}
}

func openWithin(e Env, loc Location, r EpicRequest, d time.Duration) (EpicResult, error) {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	op, err := asPane(e, loc.Block).ResolveOperator(locEnv(loc))
	if err != nil {
		return EpicResult{}, err
	}
	return e.OpenEpicFor(ctx, op, r)
}

// openUntilItWaits is openWithin whose time ends the moment the run waits for
// its lead to start: whatever comes before has the time a busy host needs.
func openUntilItWaits(t *testing.T, e Env, loc Location, r EpicRequest) (EpicResult, error) {
	t.Helper()
	b := newBudget(t)
	e.Rex = waitedOn{Terminal: e.Rex, waits: b.spend}
	op, err := asPane(e, loc.Block).ResolveOperator(locEnv(loc))
	if err != nil {
		return EpicResult{}, err
	}
	return e.OpenEpicFor(b, op, r)
}

// waitedOn is a Terminal that tells of the first look at a started agent's
// foreground, which awaitStartup begins with.
type waitedOn struct {
	Terminal
	waits func()
}

func (w waitedOn) Foreground(ctx context.Context, block string) (rex.Process, bool, error) {
	defer w.waits()
	return w.Terminal.Foreground(ctx, block)
}

// budget is a caller's time that runs out when the test says so, or, for a
// test that hangs, after realAmqFor.
type budget struct {
	context.Context
	spend func()
}

func newBudget(t *testing.T) budget {
	t.Helper()
	guard, cancel := context.WithTimeout(context.Background(), realAmqFor)
	t.Cleanup(cancel)
	done := make(chan struct{})
	spend := sync.OnceFunc(func() { close(done) })
	context.AfterFunc(guard, spend)
	return budget{Context: spentContext{Context: guard, done: done}, spend: spend}
}

// spentContext is past its deadline once done is closed.
type spentContext struct {
	context.Context
	done chan struct{}
}

func (c spentContext) Done() <-chan struct{} { return c.done }

func (c spentContext) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

// An `epic --op-id` whose first run timed out with the lead not yet adopted
// left one session, recorded partial_start under the op id before any wait.
// Its retry starts nothing: it reconciles that session (relinking it when
// the first run died before the link), sees the lead adopted, and moves the
// lifecycle to opened. The same op id for another request is
// refused, and a session Rex no longer has is reported, not replaced.
func TestOpenEpicOpIDReconcilesPartialStartWithoutADuplicate(t *testing.T) {
	e, term, loc, goal := openEpicWorld(t)
	dir := filepath.Dir(goal)
	req := EpicRequest{Name: "login revamp", Dir: dir, Goal: goal, OpID: "me:board:epic-7#open"}
	first, err := openWithin(e, loc, req, 600*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if first.Replayed || first.Ready() || first.SessionID != "session:epic-1" || first.LifecycleState != store.EpicPartialStart || first.OpID != req.OpID {
		t.Fatalf("first run %+v", first)
	}
	op, ok, err := e.Store.EpicOp(store.EpicOpOpen, req.OpID)
	if err != nil || !ok || op.SessionID != "session:epic-1" || op.State != store.EpicPartialStart || op.LeadBlock != "block:epic-1-1" || op.PersonalHandle != "claude-01" {
		t.Fatalf("op record %+v %v %v", op, ok, err)
	}
	lc, ok, err := e.Store.EpicLifecycle("session:epic-1")
	if err != nil || !ok || lc.State != store.EpicPartialStart || lc.Name != "login revamp" || lc.OpenOpID != req.OpID || lc.PersonalHandle != "claude-01" || lc.OpenedAt.IsZero() {
		t.Fatalf("lifecycle %+v %v %v", lc, ok, err)
	}
	// The first run as if it had died before linking.
	for _, l := range mustLinks(t, e) {
		if _, err := e.Store.DeleteLink(l); err != nil {
			t.Fatal(err)
		}
	}
	adoptPane(t, e, "block:epic-1-1", "claude-03", implementerRole)
	again, err := openWithin(e, loc, req, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !again.Replayed || !again.Ready() || again.SessionID != first.SessionID || again.LifecycleState != store.EpicOpened || again.Lead.Handle != "claude-03" {
		t.Fatalf("retry %+v", again)
	}
	if len(term.sessions_) != 1 {
		t.Fatalf("a retry created another session: %+v", term.sessions_)
	}
	if links := mustLinks(t, e); len(links) != 1 || links[0].Epic.SessionID != first.SessionID {
		t.Fatalf("links after the retry %+v", links)
	}
	if op, _, _ := e.Store.EpicOp(store.EpicOpOpen, req.OpID); op.State != store.EpicOpened {
		t.Errorf("op record after the retry %+v", op)
	}
	for name, other := range map[string]EpicRequest{
		"other words": {Name: req.Name, Dir: dir, Asked: "something else", OpID: req.OpID},
		"other name":  {Name: "other", Dir: dir, Goal: goal, OpID: req.OpID},
	} {
		if _, err := openWithin(e, loc, other, time.Second); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "another epic open request") {
			t.Errorf("%s under the same op id: %v", name, err)
		}
	}
	term.mu.Lock()
	term.killed = append(term.killed, first.SessionID)
	term.mu.Unlock()
	if _, err := openWithin(e, loc, req, time.Second); err == nil || !strings.Contains(err.Error(), "no longer has") {
		t.Errorf("a vanished session: %v", err)
	}
	if len(term.sessions_) != 1 {
		t.Fatalf("a refused or failed retry created a session: %+v", term.sessions_)
	}
}

func mustLinks(t *testing.T, e Env) []core.Link {
	t.Helper()
	links, err := e.Store.Links()
	if err != nil {
		t.Fatal(err)
	}
	return links
}

// Two runs of one op id at once create one session between them: the second
// waits for the first to record it, then reconciles it.
func TestOpenEpicOpIDRunsAtOnceCreateOneSession(t *testing.T) {
	e, term, loc, goal := openEpicWorld(t)
	adoptPane(t, e, "block:epic-1-1", "claude-03", implementerRole)
	term.sessionStarted = func(string, []string) { time.Sleep(200 * time.Millisecond) }
	req := EpicRequest{Name: "x", Dir: filepath.Dir(goal), Goal: goal, OpID: "op-1"}
	var wg sync.WaitGroup
	results := make([]EpicResult, 2)
	errs := make([]error, 2)
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], errs[i] = openWithin(e, loc, req, 5*time.Second)
		}()
	}
	wg.Wait()
	if errs[0] != nil || errs[1] != nil || results[0].SessionID != results[1].SessionID || results[0].Replayed == results[1].Replayed {
		t.Fatalf("results %+v errors %v", results, errs)
	}
	if len(term.sessions_) != 1 {
		t.Fatalf("sessions %+v", term.sessions_)
	}
}

// Without an op id an Epic's lifecycle is still recorded: opened once its
// lead is adopted, with no op record; an invalid op id is usage and
// starts nothing.
func TestOpenEpicRecordsItsLifecycleWithoutAnOpID(t *testing.T) {
	e, term, loc, goal := openEpicWorld(t)
	e.Crews = func(string) crew.Library { return testCrews() }
	adoptPane(t, e, "block:epic-1-1", "claude-03", implementerRole)
	res, err := openWithin(e, loc, EpicRequest{Name: "x", Dir: filepath.Dir(goal), Goal: goal, Crew: "ship"}, 5*time.Second)
	if err != nil || res.LifecycleState != store.EpicOpened || res.Replayed || res.OpID != "" {
		t.Fatalf("result %+v %v", res, err)
	}
	lc, ok, err := e.Store.EpicLifecycle(res.SessionID)
	if err != nil || !ok || lc.State != store.EpicOpened || lc.OpenOpID != "" || lc.Crew != "ship" || lc.Server != fakeServer {
		t.Fatalf("lifecycle %+v %v %v", lc, ok, err)
	}
	if entries, _ := os.ReadDir(filepath.Join(e.Paths.Extensions(), "epic-ops")); len(entries) != 0 {
		t.Errorf("op records without an op id: %v", entries)
	}
	for _, bad := range []string{"a\nb", "tab\there", strings.Repeat("x", maxOpID+1), "   ", "\xff"} {
		if _, err := openWithin(e, loc, EpicRequest{Name: "y", Dir: filepath.Dir(goal), Goal: goal, OpID: bad}, time.Second); !errors.Is(err, ErrUsage) {
			t.Errorf("op id %q: %v, want usage", bad, err)
		}
	}
	if len(term.sessions_) != 1 {
		t.Errorf("an invalid op id created a session: %+v", term.sessions_)
	}
	if err := ValidOpID(strings.Repeat("é", maxOpID/2)); err != nil {
		t.Errorf("a %d-byte op id: %v", maxOpID, err)
	}
}

// `epic close --op-id` is recorded once its guards pass and before the kill:
// a run whose kill failed is finished by its retry, which kills, parks,
// unlinks, and records the Epic closed. The same op id for another session
// is refused and touches nothing.
func TestCloseEpicOpIDFinishesAPartialKill(t *testing.T) {
	e, term, loc := closeWorld(t)
	req := CloseRequest{Session: "session:epic", Asked: "close it", OpID: "close-1"}
	term.killErr = errors.New("injected kill failure")
	if _, err := closeEpic(e, loc, req); err == nil || !strings.Contains(err.Error(), "injected") {
		t.Fatalf("first close: %v", err)
	}
	op, ok, err := e.Store.EpicOp(store.EpicOpClose, req.OpID)
	if err != nil || !ok || op.State != store.EpicClosing || op.SessionID != "session:epic" || op.Server != fakeServer {
		t.Fatalf("op record after the failed kill %+v %v %v", op, ok, err)
	}
	if len(mustLinks(t, e)) != 1 {
		t.Fatal("a failed kill unlinked")
	}
	term.killErr = nil
	if _, err := closeEpic(e, loc, CloseRequest{Session: "session:other", Asked: "close it", OpID: req.OpID}); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "another epic close request") {
		t.Fatalf("another session under the same op id: %v", err)
	}
	if len(term.killed) != 0 {
		t.Fatalf("a conflicting op id killed %v", term.killed)
	}
	res, err := closeEpic(e, loc, req)
	if err != nil || !res.Replayed || !res.Unlinked || len(res.Parked) != 3 || res.LifecycleState != store.EpicClosed || !slices.Equal(term.killed, []string{"session:epic"}) {
		t.Fatalf("retry %+v %v, killed %v", res, err, term.killed)
	}
	if len(mustLinks(t, e)) != 0 {
		t.Error("the retry left the link")
	}
	lc, ok, err := e.Store.EpicLifecycle("session:epic")
	if err != nil || !ok || lc.State != store.EpicClosed || lc.CloseOpID != req.OpID || lc.ClosedAt == nil {
		t.Fatalf("lifecycle %+v %v %v", lc, ok, err)
	}
	if op, _, _ := e.Store.EpicOp(store.EpicOpClose, req.OpID); op.State != store.EpicClosed {
		t.Errorf("op record %+v", op)
	}
	// Once more: everything is done, and saying so is not an error.
	if res, err := closeEpic(e, loc, req); err != nil || !res.Replayed || len(res.Parked) != 0 {
		t.Errorf("a third run %+v %v", res, err)
	}
}

// A close whose first run died after the unlink is finished by its retry
// under the same op id, though the link is gone; without an op id, or under
// one never recorded, a close of a session not linked stays refused, and the
// op id recorded by one personal agent is not another's.
func TestCloseEpicOpIDRecoversAfterTheUnlink(t *testing.T) {
	e, term, loc := closeWorld(t)
	me := recordOf(t, e, "claude-01")
	hash := requestHash(closeIdentity{Personal: me.Endpoint().Session(), Session: "session:epic"})
	now := time.Now().UTC()
	op := store.EpicOpRecord{Kind: store.EpicOpClose, OpID: "close-2", RequestHash: hash, SessionID: "session:epic", Server: fakeServer, PersonalHandle: me.Handle, PersonalSessionID: me.SessionID, State: store.EpicClosing, CreatedAt: now, UpdatedAt: now}
	if err := e.Store.PutEpicOp(op); err != nil {
		t.Fatal(err)
	}
	for _, l := range mustLinks(t, e) {
		if _, err := e.Store.DeleteLink(l); err != nil {
			t.Fatal(err)
		}
	}
	for name, r := range map[string]CloseRequest{
		"no op id":            {Session: "session:epic", Asked: "close it"},
		"an unrecorded op id": {Session: "session:epic", Asked: "close it", OpID: "close-3"},
	} {
		if _, err := closeEpic(e, loc, r); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "not an Epic linked") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, ok, _ := e.Store.EpicOp(store.EpicOpClose, "close-3"); ok {
		t.Error("a refused close recorded its op id")
	}
	put(t, e, seed{Handle: "claude-09", Kind: core.Claude, Role: core.PersonalRole, BlockID: "block:me2", SessionID: "session:me2", AgentPID: agentProcess(t), AdoptedAt: time.Now()})
	if _, err := closeEpic(e, Location{Block: "block:me2"}, CloseRequest{Session: "session:epic", Asked: "close it", OpID: "close-2"}); !errors.Is(err, ErrRefused) {
		t.Errorf("another personal agent replayed the close: %v", err)
	}
	if len(term.killed) != 0 {
		t.Fatalf("killed %v before the retry", term.killed)
	}
	res, err := closeEpic(e, loc, CloseRequest{Session: "session:epic", Asked: "close it", OpID: "close-2"})
	if err != nil || !res.Replayed || !res.Unlinked || len(res.Parked) != 3 || !slices.Equal(term.killed, []string{"session:epic"}) {
		t.Fatalf("retry %+v %v, killed %v", res, err, term.killed)
	}
	if lc, _, _ := e.Store.EpicLifecycle("session:epic"); lc.State != store.EpicClosed {
		t.Errorf("lifecycle %+v", lc)
	}
}

// A close without an op id records the Epic's lifecycle closed too, though no
// lifecycle was recorded before (an Epic opened before lifecycles were).
func TestCloseEpicRecordsItsLifecycleWithoutAnOpID(t *testing.T) {
	e, _, loc := closeWorld(t)
	res, err := closeEpic(e, loc, CloseRequest{Session: "session:epic", Asked: "close it"})
	if err != nil || res.LifecycleState != store.EpicClosed || res.Replayed {
		t.Fatalf("close %+v %v", res, err)
	}
	lc, ok, err := e.Store.EpicLifecycle("session:epic")
	if err != nil || !ok || lc.State != store.EpicClosed || lc.ClosedAt == nil || lc.CloseOpID != "" || lc.PersonalHandle != "claude-01" || !lc.OpenedAt.IsZero() {
		t.Fatalf("lifecycle %+v %v %v", lc, ok, err)
	}
}

// breakOpRecord makes the record of opID unwritable from the moment the
// Epic's session is created, as a full disk or a crash right after
// session.create would leave it: its intent (store.EpicCreating) becomes a
// directory. The returned repair
// puts it back as it was.
func breakOpRecord(t *testing.T, e Env, term *fakeTerm, opID string) (repair func()) {
	t.Helper()
	sum := sha256.Sum256([]byte(opID))
	path := filepath.Join(e.Paths.Extensions(), "epic-ops", "open-"+hex.EncodeToString(sum[:])+".json")
	var saved []byte
	term.sessionStarted = func(string, []string) {
		var err error
		if saved, err = os.ReadFile(path); err != nil {
			t.Error(err)
		}
		if err := os.Remove(path); err != nil {
			t.Error(err)
		}
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Error(err)
		}
	}
	return func() {
		t.Helper()
		term.sessionStarted = nil
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, saved, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// epicPanes are the panes of a session that looks like an Epic's.
func epicPanes(dir string) []rex.Pane {
	return []rex.Pane{
		{Label: implementerRole + core.PaneSeparator + "x", Dir: dir},
	}
}

// An `epic --op-id` records its intent, with the sessions Rex has, before it
// asks Rex for its own. When the record of the session it got then fails
// (or the run dies), its retry finds that session in Rex, the one new since
// then that is labelled for the Epic and holds its lead, and reconciles it: no second session, even beside an older
// Epic of the same name.
func TestOpenEpicOpIDFindsItsSessionAfterTheRecordFails(t *testing.T) {
	e, term, loc, goal := openEpicWorld(t)
	dir := filepath.Dir(goal)
	ctx := context.Background()
	if _, _, _, err := term.NewSession(ctx, "login revamp", epicPanes(dir)); err != nil {
		t.Fatal(err)
	}
	req := EpicRequest{Name: "login revamp", Dir: dir, Goal: goal, OpID: "me:board:epic-8#open"}
	repair := breakOpRecord(t, e, term, req.OpID)
	first, err := openWithin(e, loc, req, time.Second)
	if err == nil || !strings.Contains(err.Error(), "retry with the same op id") || first.SessionID != "session:epic-2" {
		t.Fatalf("first run %+v: %v", first, err)
	}
	if links := mustLinks(t, e); len(links) != 0 {
		t.Fatalf("a run that could not record its session linked it: %+v", links)
	}
	repair()
	op, ok, err := e.Store.EpicOp(store.EpicOpOpen, req.OpID)
	if err != nil || !ok || op.State != store.EpicCreating || op.SessionID != "" || !slices.Contains(op.PriorSessions, "session:epic-1") || slices.Contains(op.PriorSessions, "session:epic-2") {
		t.Fatalf("the intent %+v %v %v", op, ok, err)
	}
	put(t, e, seed{Handle: "claude-03", Kind: core.Claude, Role: implementerRole, BlockID: "block:epic-2-1", SessionID: "session:epic-2", AdoptedAt: time.Now()})
	again, err := openWithin(e, loc, req, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(term.sessions_) != 2 {
		t.Fatalf("the retry created another session: %+v", term.sessions_)
	}
	if !again.Replayed || !again.Ready() || again.SessionID != "session:epic-2" || again.LifecycleState != store.EpicOpened {
		t.Fatalf("retry %+v", again)
	}
	op, _, _ = e.Store.EpicOp(store.EpicOpOpen, req.OpID)
	if op.SessionID != "session:epic-2" || op.LeadBlock != "block:epic-2-1" || op.State != store.EpicOpened || op.PriorSessions != nil {
		t.Fatalf("op record after the retry %+v", op)
	}
	if links := mustLinks(t, e); len(links) != 1 || links[0].Epic.SessionID != "session:epic-2" {
		t.Fatalf("links after the retry %+v", links)
	}
}

// An `epic --op-id` whose session.create failed, with Rex listing no new
// session, drops its intent: nothing was created, and a retry creates the
// Epic once. A new session of the same name that another `epic` opened
// since, and recorded as its own, is not taken for it. One whose
// session.create failed after the server made the session keeps its intent,
// and its retry finds that session.
func TestOpenEpicOpIDCreatesOnceWhenRexMadeNone(t *testing.T) {
	e, term, loc, goal := openEpicWorld(t)
	req := EpicRequest{Name: "login revamp", Dir: filepath.Dir(goal), Goal: goal, OpID: "me:board:epic-9#open"}
	term.newSessionErr = errors.New("rex: session.create: context deadline exceeded")
	if _, err := openWithin(e, loc, req, time.Second); err == nil {
		t.Fatal("a failed session.create opened an Epic")
	}
	if op, ok, err := e.Store.EpicOp(store.EpicOpOpen, req.OpID); err != nil || ok {
		t.Fatalf("an op that created nothing kept its record: %+v %v", op, err)
	}
	term.newSessionErr = nil
	other := EpicRequest{Name: req.Name, Dir: req.Dir, Asked: "open login revamp"}
	if res, _ := openUntilItWaits(t, e, loc, other); res.SessionID != "session:epic-1" {
		t.Fatalf("another epic of the same name: %+v", res)
	}
	again, _ := openUntilItWaits(t, e, loc, req)
	if len(term.sessions_) != 2 || again.SessionID != "session:epic-2" || again.Replayed {
		t.Fatalf("retry %+v; sessions %d", again, len(term.sessions_))
	}
	if op, _, _ := e.Store.EpicOp(store.EpicOpOpen, req.OpID); op.SessionID != "session:epic-2" || op.State != store.EpicPartialStart {
		t.Fatalf("op record after the retry %+v", op)
	}
}

// An unrecorded `epic --op-id` whose first run died before even its
// session's policy was written binds no session by its label: with a
// stranger of the same label beside it, and then alone while its lead has
// not started, the retry refuses and creates nothing; once the lead holds
// its lease under the handle the op reserved for it, adopted by that
// launch's reservation (not a later launch that reused the handle), the
// retry finds its own.
func TestOpenEpicOpIDRefusesToGuessItsSession(t *testing.T) {
	e, term, loc, goal := openEpicWorld(t)
	dir := filepath.Dir(goal)
	ctx := context.Background()
	req := EpicRequest{Name: "login revamp", Dir: dir, Goal: goal, OpID: "me:board:epic-10#open"}
	repair := breakOpRecord(t, e, term, req.OpID)
	if _, err := openWithin(e, loc, req, time.Second); err == nil {
		t.Fatal("the record did not fail")
	}
	repair()
	for _, f := range []string{"policy.json", "lifecycle.json"} {
		if err := os.Remove(filepath.Join(e.Paths.SessionDir("session:epic-1"), f)); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	stranger, _, _, err := term.NewSession(ctx, "login revamp", epicPanes(dir))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := openUntilItWaits(t, e, loc, req); err == nil || !strings.Contains(err.Error(), "2 new session(s)") {
		t.Fatalf("two candidates: %v", err)
	}
	term.killed = append(term.killed, stranger)
	if _, err := openUntilItWaits(t, e, loc, req); err == nil || !strings.Contains(err.Error(), "nothing recorded ties one to this op") {
		t.Fatalf("its own session, its lead not started: %v", err)
	}
	if len(term.sessions_) != 2 || len(mustLinks(t, e)) != 0 {
		t.Fatalf("a refused retry created or linked a session: %+v", term.sessions_)
	}
	op, _, _ := e.Store.EpicOp(store.EpicOpOpen, req.OpID)
	if op.State != store.EpicCreating || op.LeadHandle == "" {
		t.Fatalf("a refused retry recorded a session, or the op reserved no lead: %+v", op)
	}
	// Its handle, reused by a later launch whose reservation took it once
	// the op's expired unclaimed, is not its lead.
	put(t, e, seed{Handle: op.LeadHandle, Kind: core.Claude, Role: implementerRole, BlockID: "block:epic-1-1", SessionID: "session:epic-1", AdoptedAt: time.Now(), Launch: store.LaunchID("another launch")})
	if _, err := openUntilItWaits(t, e, loc, req); err == nil || !strings.Contains(err.Error(), "nothing recorded ties one to this op") {
		t.Fatalf("its handle under another launch: %v", err)
	}
	// Its lead, launched in its session and resumed since in another
	// session of its label, binds the session it was launched in.
	elsewhere, _, _, err := term.NewSession(ctx, "login revamp", epicPanes(dir))
	if err != nil {
		t.Fatal(err)
	}
	put(t, e, seed{Handle: op.LeadHandle, Kind: core.Claude, Role: implementerRole, BlockID: "block:epic-3-1", SessionID: elsewhere, AdoptedAt: time.Now(), Launch: op.LeadLaunch,
		LaunchedIn: store.Place{SessionID: "session:epic-1", BlockID: "block:epic-1-1"}})
	again, err := openUntilItWaits(t, e, loc, req)
	if again.SessionID != "session:epic-1" || len(term.sessions_) != 3 {
		t.Fatalf("with its lead launched in its session, resumed in %s: %+v (%v); sessions %d", elsewhere, again, err, len(term.sessions_))
	}
}

// An unrecorded `epic --op-id` whose lead was launched in a session since
// renamed starts no second Epic on retry: its lead's launch receipt proves
// the op made a session, so with none of its label left it refuses.
func TestOpenEpicOpIDStartsNothingWhenItsSessionWasRenamed(t *testing.T) {
	e, term, loc, goal := openEpicWorld(t)
	req := EpicRequest{Name: "login revamp", Dir: filepath.Dir(goal), Goal: goal, OpID: "me:board:epic-13#open"}
	repair := breakOpRecord(t, e, term, req.OpID)
	if _, err := openWithin(e, loc, req, time.Second); err == nil {
		t.Fatal("the record did not fail")
	}
	repair()
	for _, f := range []string{"policy.json", "lifecycle.json"} {
		if err := os.Remove(filepath.Join(e.Paths.SessionDir("session:epic-1"), f)); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	op, _, _ := e.Store.EpicOp(store.EpicOpOpen, req.OpID)
	put(t, e, seed{Handle: op.LeadHandle, Kind: core.Claude, Role: implementerRole, BlockID: "block:epic-1-1", SessionID: "session:epic-1", AdoptedAt: time.Now(), Launch: op.LeadLaunch})
	term.mu.Lock()
	if term.sessionLabels == nil {
		term.sessionLabels = map[string]string{}
	}
	term.sessionLabels["session:epic-1"] = "renamed by hand"
	term.mu.Unlock()
	if _, err := openUntilItWaits(t, e, loc, req); err == nil || !strings.Contains(err.Error(), "was launched in session:epic-1") || len(term.sessions_) != 1 {
		t.Fatalf("a retry whose session was renamed: %v; sessions %d", err, len(term.sessions_))
	}
}

// An `epic --op-id` whose op record failed after its session was created,
// and whose session is closed since, is bound to that session on retry,
// which its policy names, never to a later session of the same label with
// an implementer in it: nothing is linked to the stranger.
func TestOpenEpicOpIDDoesNotBindAStrangerOfItsLabel(t *testing.T) {
	e, term, loc, goal := openEpicWorld(t)
	dir := filepath.Dir(goal)
	ctx := context.Background()
	req := EpicRequest{Name: "login revamp", Dir: dir, Goal: goal, OpID: "me:board:epic-11#open"}
	repair := breakOpRecord(t, e, term, req.OpID)
	first, err := openWithin(e, loc, req, time.Second)
	if err == nil || first.SessionID != "session:epic-1" {
		t.Fatalf("first run %+v: %v", first, err)
	}
	repair()
	term.killed = append(term.killed, "session:epic-1")
	stranger, _, _, err := term.NewSession(ctx, "login revamp", epicPanes(dir))
	if err != nil {
		t.Fatal(err)
	}
	again, _ := openUntilItWaits(t, e, loc, req)
	if again.SessionID == stranger || again.Ready() {
		t.Fatalf("the retry took the stranger %s: %+v", stranger, again)
	}
	for _, l := range mustLinks(t, e) {
		if l.Epic.SessionID == stranger {
			t.Fatalf("the stranger was linked: %+v", l)
		}
	}
	if op, _, _ := e.Store.EpicOp(store.EpicOpOpen, req.OpID); op.SessionID != "session:epic-1" {
		t.Fatalf("op record after the retry %+v", op)
	}
}

// A hand-back stored while the Epic's lifecycle cannot be written is not lost
// from its history: a different report does not replace it until the
// lifecycle records them both, and once it can, the lifecycle lists the
// first beside the second.
func TestHandBackKeepsTheReportItReplacesInTheLifecycle(t *testing.T) {
	e, _, key := watcherWorld(t)
	ctx := context.Background()
	orch := Location{Block: "block:o"}
	lifecycle := filepath.Join(e.Paths.SessionDir(key.SessionID), "lifecycle.json")
	if err := os.MkdirAll(lifecycle, 0o700); err != nil {
		t.Fatal(err)
	}
	first, _, err := e.RecordHandBackWith(ctx, orch, HandBackRequest{Body: "first report"})
	if err == nil || first.Seq != 1 || !strings.Contains(err.Error(), "the hand-back is stored") {
		t.Fatalf("first, its lifecycle unwritable: %+v %v", first, err)
	}
	if _, _, err := e.RecordHandBackWith(ctx, orch, HandBackRequest{Body: "updated report"}); err == nil || !strings.Contains(err.Error(), "not stored, and 1 stays") {
		t.Fatalf("a second report, its lifecycle unwritable: %v", err)
	}
	if hb, _, _ := e.Store.HandBack(key.SessionID); hb.Seq != 1 || hb.Digest != first.Digest {
		t.Fatalf("the first report was replaced while its lifecycle was unwritable: %+v", hb)
	}
	if err := os.Remove(lifecycle); err != nil {
		t.Fatal(err)
	}
	second, _, err := e.RecordHandBackWith(ctx, orch, HandBackRequest{Body: "updated report"})
	if err != nil || second.Seq != 2 {
		t.Fatalf("second: %+v %v", second, err)
	}
	lc, _, err := e.Store.EpicLifecycle(key.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if len(lc.HandBacks) != 2 || lc.HandBacks[0].Seq != 1 || lc.HandBacks[0].Digest != first.Digest || lc.HandBacks[1].Seq != 2 || lc.HandBacks[1].Digest != second.Digest {
		t.Fatalf("hand-backs in the lifecycle %+v", lc.HandBacks)
	}
	if hb, _, _ := e.Store.HandBack(key.SessionID); hb.Seq != 2 || hb.Body != "updated report" {
		t.Fatalf("stored hand-back %+v", hb)
	}
}

// openEpicFailingAfterCreate runs an open whose session.create made the
// session and then failed, as a call that timed out after the server
// finished would.
func openEpicFailingAfterCreate(t *testing.T, e Env, term *fakeTerm, loc Location, req EpicRequest) {
	t.Helper()
	term.createThenFail = errors.New("rex: session.create: context deadline exceeded")
	defer func() { term.createThenFail = nil }()
	if _, err := openWithin(e, loc, req, time.Second); err == nil {
		t.Fatal("a failed session.create opened an Epic")
	}
}

// An `epic --op-id` whose session.create failed after Rex made the session
// keeps its intent, as Rex lists a session it did not before. Nothing it
// wrote names that session, so its retry finds it once the lead holds its
// lease under the handle the op reserved, and refuses before.
func TestOpenEpicOpIDFindsTheSessionACreateThatFailedMade(t *testing.T) {
	e, term, loc, goal := openEpicWorld(t)
	req := EpicRequest{Name: "login revamp", Dir: filepath.Dir(goal), Goal: goal, OpID: "me:board:epic-11#open"}
	openEpicFailingAfterCreate(t, e, term, loc, req)
	op, ok, err := e.Store.EpicOp(store.EpicOpOpen, req.OpID)
	if err != nil || !ok || op.State != store.EpicCreating {
		t.Fatalf("the intent of a create Rex may have done: %+v %v %v", op, ok, err)
	}
	if res, err := openUntilItWaits(t, e, loc, req); !isCode(err, fault.Conflict) || res.Replayed || len(term.sessions_) != 1 {
		t.Fatalf("a retry before its lead started: %+v %v; sessions %d", res, err, len(term.sessions_))
	}
	put(t, e, seed{Handle: op.LeadHandle, Kind: core.Claude, Role: implementerRole, BlockID: "block:epic-1-1", SessionID: "session:epic-1", AdoptedAt: time.Now(), Launch: op.LeadLaunch})
	again, _ := openUntilItWaits(t, e, loc, req)
	if !again.Replayed || again.SessionID != "session:epic-1" || len(term.sessions_) != 1 {
		t.Fatalf("retry %+v; sessions %d", again, len(term.sessions_))
	}
}

// Two opens of the same Epic name under different op ids: A's
// session.create fails having made nothing (its intent is dropped), B's
// makes session:epic-1 and fails to record it. A's retry does not take B's
// session for its own but creates its own; B's retry then finds epic-1, past
// A's Epic (known by A's op record alone) and a lifecycle that only a
// hand-back wrote.
func TestOpenEpicOpIDDoesNotTakeAnotherOpsSession(t *testing.T) {
	e, term, loc, goal := openEpicWorld(t)
	a := EpicRequest{Name: "same label", Dir: filepath.Dir(goal), Asked: "execute goal A", OpID: "open-A"}
	b := EpicRequest{Name: "same label", Dir: filepath.Dir(goal), Asked: "execute goal B", OpID: "open-B"}
	term.newSessionErr = errors.New("rex: session.create: refused")
	if _, err := openWithin(e, loc, a, time.Second); err == nil {
		t.Fatal("A opened")
	}
	term.newSessionErr = nil
	repair := breakOpRecord(t, e, term, b.OpID)
	if res, err := openWithin(e, loc, b, time.Second); err == nil || res.SessionID != "session:epic-1" {
		t.Fatalf("B: %+v %v", res, err)
	}
	repair()
	retryA, _ := openUntilItWaits(t, e, loc, a)
	if retryA.Replayed || retryA.SessionID != "session:epic-2" || len(term.sessions_) != 2 {
		t.Fatalf("A's retry %+v; sessions %d", retryA, len(term.sessions_))
	}
	// A's Epic known by its op record alone, as when its lifecycle write
	// failed; B's session with a lifecycle only a hand-back wrote.
	if err := os.Remove(filepath.Join(e.Paths.SessionDir("session:epic-2"), "lifecycle.json")); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.PutEpicLifecycle(store.EpicLifecycle{SessionID: "session:epic-1", State: store.EpicHandBack, HandBacks: []store.HandBackRef{{Seq: 1, Digest: "sha256:x"}}}); err != nil {
		t.Fatal(err)
	}
	retryB, _ := openUntilItWaits(t, e, loc, b)
	if !retryB.Replayed || retryB.SessionID != "session:epic-1" || len(term.sessions_) != 2 {
		t.Fatalf("B's retry %+v; sessions %d", retryB, len(term.sessions_))
	}
	if op, _, _ := e.Store.EpicOp(store.EpicOpOpen, a.OpID); op.SessionID != "session:epic-2" {
		t.Fatalf("A's op %+v", op)
	}
}

// Two unfinished opens of the same Epic name: A's session.create failed
// after Rex may have made its session, since closed; B's made one and failed
// to record it in its op, though its policy names B. B's retry takes its
// session, and A's retry does not take B's.
func TestOpenEpicOpIDRefusesASessionTwoUnfinishedOpsCouldOwn(t *testing.T) {
	e, term, loc, goal := openEpicWorld(t)
	a := EpicRequest{Name: "same label", Dir: filepath.Dir(goal), Asked: "execute goal A", OpID: "open-A"}
	b := EpicRequest{Name: "same label", Dir: filepath.Dir(goal), Asked: "execute goal B", OpID: "open-B"}
	openEpicFailingAfterCreate(t, e, term, loc, a)
	term.killed = append(term.killed, "session:epic-1")
	repair := breakOpRecord(t, e, term, b.OpID)
	if res, err := openWithin(e, loc, b, time.Second); err == nil || res.SessionID != "session:epic-2" {
		t.Fatalf("B: %+v %v", res, err)
	}
	repair()
	if res, _ := openUntilItWaits(t, e, loc, b); !res.Replayed || res.SessionID != "session:epic-2" {
		t.Fatalf("B's retry: %+v", res)
	}
	if res, _ := openUntilItWaits(t, e, loc, a); res.SessionID == "session:epic-2" {
		t.Fatalf("A's retry took B's session: %+v", res)
	}
	if op, _, _ := e.Store.EpicOp(store.EpicOpOpen, a.OpID); op.SessionID == "session:epic-2" {
		t.Fatalf("A's op holds B's session: %+v", op)
	}
}

// handBackStoreFails records two reports, the second listed in the Epic's
// lifecycle but not stored (hand-back.json unwritable from its first clock
// read on, after its reads), then repairs the store.
func handBackStoreFails(t *testing.T) (Env, core.SessionKey, store.HandBack, store.HandBack) {
	t.Helper()
	e, _, key := watcherWorld(t)
	ctx := context.Background()
	orch := Location{Block: "block:o"}
	first, _, err := e.RecordHandBackWith(ctx, orch, HandBackRequest{Body: "report one"})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(e.Paths.SessionDir(key.SessionID), "hand-back.json")
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	clock := e.Now
	broken := false
	e.Now = func() time.Time {
		if !broken {
			broken = true
			if err := os.Remove(path); err != nil {
				t.Error(err)
			}
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Error(err)
			}
		}
		return clock()
	}
	second, _, err := e.RecordHandBackWith(ctx, orch, HandBackRequest{Body: "report two"})
	if err == nil || second.Seq != 2 || !strings.Contains(err.Error(), "lists hand-back 2, but storing it failed") {
		t.Fatalf("second, its store failing: %+v %v", second, err)
	}
	e.Now = clock
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, saved, 0o600); err != nil {
		t.Fatal(err)
	}
	return e, key, first, second
}

// A Seq the lifecycle lists keeps its digest: after a report listed but not
// stored, a different report takes the Seq after it, and the history keeps
// all three.
func TestHandBackAfterAFailedStoreTakesTheNextSeq(t *testing.T) {
	e, key, first, second := handBackStoreFails(t)
	third, _, err := e.RecordHandBackWith(context.Background(), Location{Block: "block:o"}, HandBackRequest{Body: "report three"})
	if err != nil || third.Seq != 3 {
		t.Fatalf("third: %+v %v", third, err)
	}
	lc, _, _ := e.Store.EpicLifecycle(key.SessionID)
	if got := lc.HandBacks; len(got) != 3 || got[0].Digest != first.Digest || got[1].Seq != 2 || got[1].Digest != second.Digest || got[2].Seq != 3 || got[2].Digest != third.Digest {
		t.Fatalf("hand-backs in the lifecycle %+v", got)
	}
	if hb, _, _ := e.Store.HandBack(key.SessionID); hb.Seq != 3 || hb.Body != "report three" {
		t.Fatalf("stored hand-back %+v", hb)
	}
}

// The report that was listed but not stored, recorded again, is stored under
// its Seq and time, and nothing new is numbered.
func TestHandBackRetryStoresTheReportTheLifecycleLists(t *testing.T) {
	e, key, _, second := handBackStoreFails(t)
	again, _, err := e.RecordHandBackWith(context.Background(), Location{Block: "block:o"}, HandBackRequest{Body: "report two"})
	if err != nil || again.Seq != 2 || again.Digest != second.Digest || !again.At.Equal(second.At) {
		t.Fatalf("retry of the second: %+v %v; first try %+v", again, err, second)
	}
	if hb, _, _ := e.Store.HandBack(key.SessionID); hb.Seq != 2 || hb.Body != "report two" {
		t.Fatalf("stored hand-back %+v", hb)
	}
	if lc, _, _ := e.Store.EpicLifecycle(key.SessionID); len(lc.HandBacks) != 2 {
		t.Fatalf("hand-backs in the lifecycle %+v", lc.HandBacks)
	}
}

// Another unfinished open of the same name does not stand in the way of a
// session it cannot have created: one Rex already listed when it asked for
// its own. B made session:epic-1 and failed to record it; A asked Rex after
// that, made epic-2 and failed (since closed); B's retry finds epic-1.
func TestOpenEpicOpIDTakesASessionOlderThanAnotherOpsIntent(t *testing.T) {
	e, term, loc, goal := openEpicWorld(t)
	a := EpicRequest{Name: "same label", Dir: filepath.Dir(goal), Asked: "execute goal A", OpID: "open-A"}
	b := EpicRequest{Name: "same label", Dir: filepath.Dir(goal), Asked: "execute goal B", OpID: "open-B"}
	repair := breakOpRecord(t, e, term, b.OpID)
	if res, err := openWithin(e, loc, b, time.Second); err == nil || res.SessionID != "session:epic-1" {
		t.Fatalf("B: %+v %v", res, err)
	}
	repair()
	openEpicFailingAfterCreate(t, e, term, loc, a)
	if op, _, _ := e.Store.EpicOp(store.EpicOpOpen, a.OpID); op.State != store.EpicCreating || !slices.Contains(op.PriorSessions, "session:epic-1") {
		t.Fatalf("A's intent %+v", op)
	}
	term.killed = append(term.killed, "session:epic-2")
	retryB, err := openUntilItWaits(t, e, loc, b)
	if !retryB.Replayed || retryB.SessionID != "session:epic-1" || len(term.sessions_) != 2 {
		t.Fatalf("B's retry %+v (%v); sessions %d", retryB, err, len(term.sessions_))
	}
}

// A different report whose lifecycle write fails, after both were read,
// leaves the stored one in place.
func TestHandBackIsNotReplacedWhenTheLifecycleWriteFails(t *testing.T) {
	e, _, key := watcherWorld(t)
	ctx := context.Background()
	orch := Location{Block: "block:o"}
	if _, _, err := e.RecordHandBackWith(ctx, orch, HandBackRequest{Body: "report one"}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(e.Paths.SessionDir(key.SessionID), "lifecycle.json")
	clock := e.Now
	e.Now = func() time.Time {
		e.Now = clock
		if err := os.Remove(path); err != nil {
			t.Error(err)
		}
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Error(err)
		}
		return clock()
	}
	if _, _, err := e.RecordHandBackWith(ctx, orch, HandBackRequest{Body: "report two"}); err == nil || !strings.Contains(err.Error(), "not stored, and 1 stays") {
		t.Fatalf("report two, its lifecycle unwritable: %v", err)
	}
	if hb, _, _ := e.Store.HandBack(key.SessionID); hb.Seq != 1 || hb.Body != "report one" {
		t.Fatalf("the stored report was replaced: %+v", hb)
	}
}

// The retry of an `epic --op-id` waits for its lead as the first run did: by
// the profile of the harness the first run started, which the handle it
// reserved for the lead names. A Claude lead stopped on its folder-trust
// dialog, with no status yet, is reported on the trust screen both times.
func TestOpenEpicRetryJudgesItsLeadByTheHarnessItStarted(t *testing.T) {
	e, term, loc, goal := openEpicWorld(t)
	trust, err := os.ReadFile(filepath.Join("..", "detect", "testdata", "synthetic-claude-trust-folder.ansi"))
	if err != nil {
		t.Fatal(err)
	}
	term.state = ""
	term.screens = map[string]string{"block:epic-1-1": string(trust)}
	req := EpicRequest{Name: "login revamp", Dir: filepath.Dir(goal), Goal: goal, OpID: "me:board:epic-9#open", Harness: "claude"}
	first, err := openWithin(e, loc, req, 3*time.Second)
	if err != nil || first.Replayed || first.Lead.Status != core.StartupTrust {
		t.Fatalf("first run %+v %v", first.Lead, err)
	}
	again, err := openWithin(e, loc, req, 3*time.Second)
	if err != nil || !again.Replayed || again.Lead.Status != core.StartupTrust {
		t.Fatalf("retry %+v %v", again.Lead, err)
	}
}
