package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/install"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
)

// askWorld is leadAttentionWorld on a fake amq: an Epic led by claude-01 with
// a member codex-02, in the Hub of the personal agent claude-09.
func askWorld(t *testing.T) (Env, *fakeTerm, core.SessionKey, string) {
	t.Helper()
	term := &fakeTerm{state: "idle", fgPID: os.Getpid(), windows: map[string]string{}}
	e := fixture(t, term)
	e.AMQ = &amq.Fake{}
	if err := unplant(e.Store, "codex"); err != nil {
		t.Fatal(err)
	}
	e, key, hub := leadAttentionWorldOn(t, e)
	for _, h := range []string{"claude-01", "codex-02"} {
		if err := e.AMQ.EnsureMailbox(context.Background(), e.Paths.Root(), h); err != nil {
			t.Fatal(err)
		}
	}
	return e, term, key, hub
}

var leadShell = envOf("CLAUDE_CODE_SESSION_ID", "s-lead", "REX_BLOCK", "block:lead")

// fromUser is e as the user's own shell runs it.
func fromUser(e Env) Env {
	e.Ancestors = func() ([]proc, error) { return []proc{{PID: 1 << 29, Name: "corex"}}, nil }
	return e
}

// The lead's question is kept once with its choices and rings the Hub's
// personal agent; asked again before anything was said to the Epic it is the
// same question. An answer by number reaches the lead as the choice it picks,
// and one in words as it is.
func TestAskKeepsAQuestionWithChoicesAndTakesAnAnswer(t *testing.T) {
	e, _, key, hub := askWorld(t)
	ctx := context.Background()
	req := AskRequest{Question: "Which database?", Choices: []string{"PostgreSQL", "SQLite"}}

	dry := req
	dry.DryRun = true
	if res, err := e.AskUser(ctx, leadShell, dry); err != nil || res.Added || res.Seq != 0 {
		t.Fatalf("dry run: %+v %v", res, err)
	}
	if rows, rings := attentionRows(t, e, hub); len(rows) != 0 || rings != 0 {
		t.Fatalf("the dry run kept %+v and rang %d times", rows, rings)
	}

	first, err := e.AskUser(ctx, leadShell, req)
	if err != nil || !first.Added || first.Seq != 1 {
		t.Fatalf("ask: %+v %v", first, err)
	}
	again, err := e.AskUser(ctx, leadShell, req)
	if err != nil || again.Added || !again.Replayed || again.Seq != 1 {
		t.Fatalf("the same question again: %+v %v", again, err)
	}
	rows, rings := attentionRows(t, e, hub)
	if len(rows) != 1 || rings != 1 {
		t.Fatalf("%d rows, %d rings, want one of each: %+v", len(rows), rings, rows)
	}
	if want := "Which database?\n\n1. PostgreSQL\n2. SQLite"; rows[0].Subject != "lead_question" || rows[0].Body != want || !slices.Equal(rows[0].Choices, req.Choices) {
		t.Fatalf("the question kept: %+v", rows[0])
	}

	// One answer per question: the answer to a question claims its occurrence,
	// and another answer to it sends nothing. Each answer here is to a
	// question of its own — said to the Epic, the same words are a new one.
	q := first
	for i, c := range []struct{ answer, sent string }{{" 2 ", "2. SQLite"}, {"neither, use files", "neither, use files"}, {"3", "3"}} {
		if i > 0 {
			var err error
			if q, err = e.AskUser(ctx, leadShell, req); err != nil || !q.Added || q.Seq == first.Seq {
				t.Fatalf("ask %d: %+v %v", i, q, err)
			}
		}
		res, err := fromUser(e).SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, ReplyTo: q.Seq, Body: c.answer, OpID: "t:answer-" + string(rune('a'+i))})
		if err != nil || res.Epic != key.SessionID || res.InReplyTo != q.Seq || !res.Claimed || res.Claim != claimConfirmed {
			t.Fatalf("answer %q: %+v %v", c.answer, res, err)
		}
		x, _, err := e.Store.HubInboxBySeq(hub, res.Seq)
		if err != nil || x.Body != c.sent {
			t.Errorf("answer %q was sent as %q (%v), want %q", c.answer, x.Body, err, c.sent)
		}
	}
	// Once something was said to the Epic, the same words are a new question.
	if res, err := e.AskUser(ctx, leadShell, req); err != nil || !res.Added || res.Seq == first.Seq {
		t.Errorf("asked again after an answer: %+v %v", res, err)
	}
}

// Only the live lead asks, an Epic asks a bounded number of questions, and a
// question that is no clean text is refused before anything is read.
func TestAskRefusals(t *testing.T) {
	e, _, _, hub := askWorld(t)
	ctx := context.Background()
	for _, r := range []AskRequest{
		{},
		{Question: " \n"},
		{Question: "a\x1b[31mred"},
		{Question: strings.Repeat("a", QuestionMax+1)},
		{Question: "ok?", Choices: []string{"yes", " yes"}},
		{Question: "ok?", Choices: []string{" "}},
		{Question: "ok?", Choices: []string{"a\nb"}},
		{Question: "ok?", Choices: []string{strings.Repeat("批", QuestionChoiceMax+1)}},
		{Question: "ok?", Choices: strings.Split(strings.Repeat("x ", QuestionChoicesMax+1), " ")},
	} {
		if _, err := ParseAsk(r); err == nil {
			t.Errorf("%+.60v is taken", r)
		}
	}
	member := e
	member.Ancestors = func() ([]proc, error) {
		return []proc{{PID: 1 << 29, Name: "corex"}, {PID: memberPID, Name: "codex"}}, nil
	}
	if _, err := member.AskUser(ctx, envOf("CODEX_THREAD_ID", "s-member", "REX_BLOCK", "block:member"), AskRequest{Question: "ok?"}); !isCode(err, fault.PermissionDenied) {
		t.Errorf("a member asked: %v", err)
	}
	if _, err := fromUser(e).AskUser(ctx, userEnv, AskRequest{Question: "ok?"}); !isCode(err, fault.PermissionDenied) {
		t.Errorf("the user asked: %v", err)
	}
	for i := range QuestionCap {
		if _, err := e.AskUser(ctx, leadShell, AskRequest{Question: "question " + string(rune('a'+i))}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.AskUser(ctx, leadShell, AskRequest{Question: "one more"}); !isCode(err, fault.CapReached) {
		t.Errorf("past the cap: %v", err)
	}
	if rows, _ := attentionRows(t, e, hub); len(rows) != QuestionCap {
		t.Errorf("%d questions kept, want %d", len(rows), QuestionCap)
	}
}

// A stop presses the interrupt key in each pane in a turn and nowhere else,
// keeps the Epic, and holds every doorbell to its agents until the lead is
// written to again; the mail held is told as waiting, never as undelivered.
func TestStopInterruptsAnEpicAndHoldsItsDoorbells(t *testing.T) {
	e, term, key, hub := askWorld(t)
	ctx := context.Background()
	term.states = map[string]rex.Status{"block:lead": {State: "working"}, "block:member": {State: "idle"}}
	term.fgs = map[string]rex.Process{"block:lead": {PID: os.Getpid(), Name: "claude"}, "block:member": {PID: memberPID, Name: "codex"}}
	var pressed []string
	term.pressed = func(block, k string) {
		pressed = append(pressed, block+" "+k)
		term.mu.Lock()
		defer term.mu.Unlock()
		if len(pressed) == 2 { // the first key only leaves a mode of the turn
			term.states[block] = rex.Status{State: "idle"}
		}
	}
	member := agentProcess(t)
	if err := unplant(e.Store, "codex-02"); err != nil {
		t.Fatal(err)
	}
	add(t, e, seed{Handle: "codex-02", Kind: core.Codex, Role: "reviewer", Server: fakeServer, BlockID: "block:member", SessionID: key.SessionID, Parent: "claude-01", Depth: 1, AgentPID: member, AgentSessionID: "s-member", AdoptedAt: e.Now()})
	term.fgs["block:member"] = rex.Process{PID: member, Name: "codex"}
	op := mustResolveOperator(t, fromUser(e), userEnv)
	res, err := e.StopEpicFor(ctx, op, StopRequest{Session: key.SessionID, DryRun: true})
	if err != nil || !slices.Equal(res.Stopped, []core.Handle{"claude-01"}) || len(pressed) != 0 {
		t.Fatalf("dry run: %+v %v, pressed %v", res, err, pressed)
	}
	if _, ok, _ := e.Store.EpicStop(key.SessionID); ok {
		t.Fatal("the dry run recorded a stop")
	}

	res, err = e.StopEpicFor(ctx, op, StopRequest{Session: key.SessionID})
	if err != nil || !slices.Equal(res.Stopped, []core.Handle{"claude-01"}) || !slices.Equal(res.AtRest, []core.Handle{"codex-02"}) || res.Seq == 0 {
		t.Fatalf("stop: %+v %v", res, err)
	}
	if want := []string{"block:lead escape", "block:lead escape"}; !slices.Equal(pressed, want) {
		t.Fatalf("pressed %v, want %v", pressed, want)
	}
	rows, rings := attentionRows(t, e, hub)
	if len(rows) != 1 || rows[0].Subject != "epic_stopped" || rings != 0 {
		t.Fatalf("the stop's rows %+v, %d rings", rows, rings)
	}
	if lc, _, err := e.Store.EpicLifecycle(key.SessionID); err != nil || lc.State != store.EpicOpened {
		t.Fatalf("the Epic after its stop: %+v %v", lc, err)
	}

	lead := recordNamed(t, e, "claude-01")
	o := e.inject(ctx, InjectRequest{Handle: "claude-01", Root: e.Paths.Root()}, lead)
	if o.Progress != core.Deferred || o.Code != core.CodeEpicStopped || len(term.writes) != 0 {
		t.Fatalf("a doorbell to a stopped lead: %+v, wrote %q", o, term.writes)
	}
	long := e.Now().Add(-24 * time.Hour)
	if code, _, stuck := core.Stuck([]core.Attempt{{At: long, Outcome: o}, {At: e.Now(), Outcome: o}}, 1, long, e.Now()); stuck {
		t.Errorf("mail held by a stop is told as undelivered (%s)", code)
	}

	if _, err := fromUser(e).SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, Session: key.SessionID, Body: "go on"}); err != nil {
		t.Fatal(err)
	}
	if o := e.inject(ctx, InjectRequest{Handle: "claude-01", Root: e.Paths.Root()}, lead); o.Code == core.CodeEpicStopped {
		t.Errorf("the message to the lead left its Epic stopped: %+v", o)
	}
}

// told is whether `epic list` and `epic show` say a stop of session stands, as
// the user reads them, and its lifecycle state in the list. The two agree.
func told(t *testing.T, e Env, hub, session string) (stopped bool, state string) {
	t.Helper()
	ctx := context.Background()
	b, err := fromUser(e).ReadCockpitView(ctx, userEnv, CockpitViewRequest{Hub: hub, IncludeClosed: true})
	var list CockpitView
	if err != nil || json.Unmarshal(b, &list) != nil {
		t.Fatalf("epic list: %s %v", b, err)
	}
	i := slices.IndexFunc(list.Epics, func(c CockpitEpic) bool { return c.SessionID == session })
	if i < 0 || list.Epics[i].Lifecycle == nil {
		t.Fatalf("epic list lacks %s: %s", session, b)
	}
	stopped, state = list.Epics[i].Stopped, list.Epics[i].Lifecycle.State
	if state == store.EpicClosed {
		return stopped, state // unlinked: epic show no longer reads it
	}
	b, err = fromUser(e).ReadCockpitView(ctx, userEnv, CockpitViewRequest{Hub: hub, Session: session})
	var view SessionView
	if err != nil || json.Unmarshal(b, &view) != nil {
		t.Fatalf("epic show: %s %v", b, err)
	}
	if view.Stopped != stopped {
		t.Errorf("epic show says stopped %v, epic list %v", view.Stopped, stopped)
	}
	return stopped, state
}

// `epic list` and `epic show` say an Epic is stopped from its stop until the
// message that starts it again, before its watcher wrote a view and after,
// whatever that view says. The lifecycle beside it says what it said before.
func TestStopIsToldByListAndShow(t *testing.T) {
	e, _, key, hub := askWorld(t)
	ctx := context.Background()
	op := mustResolveOperator(t, fromUser(e), userEnv)
	want := func(when string, stopped bool, state string) {
		t.Helper()
		if s, st := told(t, e, hub, key.SessionID); s != stopped || st != state {
			t.Errorf("%s: stopped %v, %s; want %v, %s", when, s, st, stopped, state)
		}
	}
	stop := func() {
		t.Helper()
		if _, err := e.StopEpicFor(ctx, op, StopRequest{Session: key.SessionID}); err != nil {
			t.Fatal(err)
		}
	}
	send := func() {
		t.Helper()
		if _, err := fromUser(e).SendToLead(ctx, userEnv, HubSendRequest{Hub: hub, Session: key.SessionID, Body: "go on"}); err != nil {
			t.Fatal(err)
		}
	}
	want("before a stop", false, store.EpicOpened)
	if _, err := e.StopEpicFor(ctx, op, StopRequest{Session: key.SessionID, DryRun: true}); err != nil {
		t.Fatal(err)
	}
	want("after a dry run", false, store.EpicOpened)
	stop()
	want("stopped", true, store.EpicOpened)

	view := SessionView{Schema: ViewSchema, Session: ViewSession{Server: key.Server, SessionID: key.SessionID}}
	if err := e.Store.PutView(key.SessionID, view); err != nil {
		t.Fatal(err)
	}
	want("stopped, with a view", true, store.EpicOpened)
	view.Stopped = true
	if err := e.Store.PutView(key.SessionID, view); err != nil {
		t.Fatal(err)
	}
	send()
	want("written to again, with a view that says stopped", false, store.EpicOpened)

	if _, _, err := e.RecordHandBackWith(ctx, Location{Block: "block:lead"}, HandBackRequest{Body: "Done."}); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.PutTurn("claude-01", store.TurnRecord{Phase: core.TurnIdle, At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	stop()
	want("stopped after a hand-back", true, store.EpicHandBack)
	if _, err := e.CloseEpicFor(ctx, op, CloseRequest{Session: key.SessionID, Asked: "close it", Force: true}); err != nil {
		t.Fatal(err)
	}
	want("closed while stopped", true, store.EpicClosed)
}

// A stop and a message to the lead take turns. A message that could not be
// mailed leaves the stop standing; one mailed ends it and tells the lead what
// was cancelled; a stop that comes while a message is being mailed waits for
// it and then stands, its inbox entry after the message's.
func TestStopAndMessageTakeTurns(t *testing.T) {
	e, _, key, hub := askWorld(t)
	ctx := context.Background()
	op := mustResolveOperator(t, fromUser(e), userEnv)
	queue := e.AMQ.(*amq.Fake)
	stands := func() bool { _, ok, err := e.Store.EpicStop(key.SessionID); return ok && err == nil }
	send := func(e Env, body, id string) (HubSendResult, error) {
		return e.SendToLeadFor(ctx, op, HubSendRequest{Hub: hub, Session: key.SessionID, Body: body, OpID: id})
	}
	mailed := func(id string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(e.Paths.Root(), "agents", "claude-01", "inbox", "new", id+".md"))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if _, err := e.StopEpicFor(ctx, op, StopRequest{Session: key.SessionID}); err != nil {
		t.Fatal(err)
	}

	broken := e
	broken.AMQ = queue.WithFail(func(op string, _ []string) error {
		if op == "send" {
			return errors.New("amq send failed")
		}
		return nil
	})
	if _, err := send(broken, "go on", "t:one"); err == nil || !stands() {
		t.Fatalf("a message that was not mailed: %v, the stop stands: %v", err, stands())
	}
	res, err := send(e, "go on", "t:one")
	if err != nil || stands() {
		t.Fatalf("the retry: %v, the stop stands: %v", err, stands())
	}
	if m := mailed(res.MsgID); !strings.Contains(m, "the user stopped the work at") || !strings.HasSuffix(strings.TrimSpace(m), "\n\ngo on") {
		t.Errorf("the lead is mailed:\n%s", m)
	}
	if x, _, err := e.Store.HubInboxBySeq(hub, res.Seq); err != nil || x.Body != "go on" {
		t.Errorf("the message kept: %q %v", x.Body, err)
	}

	mailing, mail := make(chan struct{}), make(chan struct{})
	slow := e
	slow.AMQ = queue.WithFail(func(op string, _ []string) error {
		if op == "send" {
			close(mailing)
			<-mail
		}
		return nil
	})
	type sent struct {
		res HubSendResult
		err error
	}
	sending, stopping := make(chan sent, 1), make(chan error, 1)
	go func() { r, err := send(slow, "one more thing", "t:two"); sending <- sent{r, err} }()
	<-mailing
	var stop StopResult
	go func() {
		var err error
		stop, err = e.StopEpicFor(ctx, op, StopRequest{Session: key.SessionID})
		stopping <- err
	}()
	select {
	case err := <-stopping:
		t.Fatalf("the stop overtook the message: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(mail)
	s := <-sending
	if err := errors.Join(s.err, <-stopping); err != nil || !stands() || stop.Seq < s.res.Seq {
		t.Errorf("message %d, then stop %d: %v, the stop stands: %v", s.res.Seq, stop.Seq, err, stands())
	}
	if m := mailed(s.res.MsgID); strings.Contains(m, "stopped the work") {
		t.Errorf("no stop stood, and the lead is mailed:\n%s", m)
	}
}

// A prompt that reaches the lead while its Epic is being stopped is stopped
// too: the lead is never left working under a stop that holds its mail.
func TestStopTakesAPromptThatCameMeanwhile(t *testing.T) {
	e, term, key, _ := askWorld(t)
	member := agentProcess(t)
	if err := unplant(e.Store, "codex-02"); err != nil {
		t.Fatal(err)
	}
	add(t, e, seed{Handle: "codex-02", Kind: core.Codex, Role: "reviewer", Server: fakeServer, BlockID: "block:member", SessionID: key.SessionID, Parent: "claude-01", Depth: 1, AgentPID: member, AgentSessionID: "s-member", AdoptedAt: e.Now()})
	term.states = map[string]rex.Status{"block:lead": {State: "idle"}, "block:member": {State: "working"}}
	term.fgs = map[string]rex.Process{"block:lead": {PID: os.Getpid(), Name: "claude"}, "block:member": {PID: member, Name: "codex"}}
	lead := recordNamed(t, e, "claude-01")
	term.pressed = func(block, _ string) {
		term.mu.Lock()
		term.states[block] = rex.Status{State: "idle"}
		if block == "block:member" {
			term.states["block:lead"] = rex.Status{State: "working"}
		}
		term.mu.Unlock()
		if block == "block:member" {
			e.resumeStopped(lead)
		}
	}
	res, err := e.StopEpicFor(context.Background(), mustResolveOperator(t, fromUser(e), userEnv), StopRequest{Session: key.SessionID})
	if err != nil || !slices.Equal(res.Stopped, []core.Handle{"claude-01", "codex-02"}) || len(res.AtRest) != 0 {
		t.Errorf("%+v %v, want both stopped", res, err)
	}
	if _, ok, _ := e.Store.EpicStop(key.SessionID); !ok || term.states["block:lead"].State != "idle" {
		t.Errorf("the stop stands: %v, the lead is %s", ok, term.states["block:lead"].State)
	}
}

// A stop leaves a trust dialog alone, reports a turn that will not end, sends
// one key to an agent whose activity nothing tells, and declines a permission
// dialog, ending the turn that waits on it.
func TestStopOnEachActivity(t *testing.T) {
	for _, c := range []struct {
		name    string
		status  rex.Status
		screen  string
		ends    bool
		keys    int
		in      func(StopResult) []core.Handle
		working bool
	}{
		{"a turn that goes on", rex.Status{State: "working"}, "", false, interruptTries, func(r StopResult) []core.Handle { return r.Working }, true},
		{"a permission dialog", rex.Status{State: "blocked", Kind: "permission"}, "", true, 1, func(r StopResult) []core.Handle { return r.Stopped }, false},
		{"at its prompt", rex.Status{State: "idle"}, "", false, 0, func(r StopResult) []core.Handle { return r.AtRest }, false},
		{"a status nothing knows", rex.Status{State: "pondering"}, "", false, 1, func(r StopResult) []core.Handle { return r.Unknown }, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			e, term, key, _ := askWorld(t)
			leave(t, e, "codex-02")
			term.states = map[string]rex.Status{"block:lead": c.status}
			term.pressed = func(block, _ string) {
				if c.ends {
					term.mu.Lock()
					defer term.mu.Unlock()
					term.states[block] = rex.Status{State: "idle"}
				}
			}
			res, err := e.StopEpicFor(context.Background(), mustResolveOperator(t, fromUser(e), userEnv), StopRequest{Session: key.SessionID})
			if !slices.Equal(c.in(res), []core.Handle{"claude-01"}) || len(term.keys) != c.keys {
				t.Errorf("%+v, keys %v, want %d", res, term.keys, c.keys)
			}
			if _, reason := faultReason(err); c.working != (reason == "still_working") || !c.working && err != nil {
				t.Errorf("err %v", err)
			}
			if _, ok, _ := e.Store.EpicStop(key.SessionID); !ok {
				t.Error("the stop does not stand")
			}
		})
	}
}

// A prompt of its own in the lead's pane ends the stop; one in a member's
// does not. A closed Epic, and one with no live lead, is not stopped.
func TestStopEndsAndRefuses(t *testing.T) {
	e, _, key, _ := askWorld(t)
	ctx := context.Background()
	op := mustResolveOperator(t, fromUser(e), userEnv)
	if _, err := e.StopEpicFor(ctx, op, StopRequest{Session: key.SessionID}); err != nil {
		t.Fatal(err)
	}
	stands := func() bool { _, ok, err := e.Store.EpicStop(key.SessionID); return ok && err == nil }
	e.resumeStopped(recordNamed(t, e, "codex-02"))
	if !stands() {
		t.Error("a member's prompt ended the stop")
	}
	e.resumeStopped(recordNamed(t, e, "claude-01"))
	if stands() {
		t.Error("the lead's prompt left the stop standing")
	}
	leave(t, e, "claude-01")
	if _, err := e.StopEpicFor(ctx, op, StopRequest{Session: key.SessionID}); err == nil || stands() {
		t.Errorf("stopped with no live lead: %v", err)
	}
	if err := e.Store.PutEpicLifecycle(store.EpicLifecycle{SessionID: key.SessionID, Server: fakeServer, State: store.EpicClosed}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.StopEpicFor(ctx, op, StopRequest{Session: key.SessionID}); !isEpicClosedRefusal(err) {
		t.Errorf("a closed Epic: %v", err)
	}
}

// An Epic a client program opens keeps what opened it, in a file of its own
// that a retry restores, starts its lead in the given directory of a git
// repository with no worktree, briefs it to ask and hand back to the client's
// user, and is told apart in epic list and epic show. Its hand-backs and
// questions ring no personal agent.
func TestOpenEpicForAClientProgram(t *testing.T) {
	e, term, _, goal := openEpicWorld(t)
	repo := physical(t, filepath.Dir(goal))
	gitIn(t, repo, "init", "-q")
	if _, err := install.TrustClaudeProject(context.Background(), filepath.Join(e.TranscriptHome, ".claude.json"), repo); err != nil {
		t.Fatal(err)
	}
	op := mustResolveOperator(t, fromUser(e), userEnv)
	hub := physical(t, t.TempDir())
	adoptPane(t, e, "block:epic-1-1", "claude-03", implementerRole)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req := EpicRequest{Name: "fix login", Dir: repo, Asked: "/fix the login bug", Hub: hub, OpID: "acp:1", OpenedBy: store.OriginACP, SkipPermissions: true}
	res, err := e.OpenEpicFor(ctx, op, req)
	if err != nil || res.Worktree != nil || res.NoWorktree != noWorktreeInPlace {
		t.Fatalf("open: %+v %v", res, err)
	}
	pane := term.sessions_[0].panes[0]
	brief := pane.Command[len(pane.Command)-1]
	if pane.Dir != repo {
		t.Errorf("the lead starts in %s, want %s", pane.Dir, repo)
	}
	for _, want := range []string{"Their message:\n\n/fix the login bug\n\n", "corex epic ask", "corex epic handback @<file>", "Work in " + repo + " itself"} {
		if !strings.Contains(brief, want) {
			t.Errorf("the brief lacks %q:\n%s", want, brief)
		}
	}
	if strings.HasPrefix(brief, "/") {
		t.Errorf("the brief starts as a command:\n%s", brief)
	}
	o, ok, err := e.Store.EpicOrigin(res.SessionID)
	if err != nil || !ok || o.OpenedBy != "acp" || !o.SkipPermissions {
		t.Fatalf("origin %+v %v %v", o, ok, err)
	}
	if err := os.Remove(filepath.Join(e.Paths.SessionDir(res.SessionID), "origin.json")); err != nil {
		t.Fatal(err)
	}
	if again, err := e.OpenEpicFor(ctx, op, req); err != nil || !again.Replayed || again.SessionID != res.SessionID {
		t.Fatalf("the retry: %+v %v", again, err)
	}
	if o, ok, _ := e.Store.EpicOrigin(res.SessionID); !ok || o.OpenedBy != "acp" {
		t.Errorf("the retry restored no origin: %+v", o)
	}
	own := req
	own.OpenedBy = ""
	if _, err := e.OpenEpicFor(ctx, op, own); !isCode(err, fault.Conflict) {
		t.Errorf("the op id for the Operator's own open: %v", err)
	}

	b, err := fromUser(e).ReadCockpitView(ctx, userEnv, CockpitViewRequest{Hub: hub})
	var list CockpitView
	if err != nil || json.Unmarshal(b, &list) != nil || len(list.Epics) != 1 || list.Epics[0].OpenedBy != "acp" {
		t.Errorf("epic list: %s %v", b, err)
	}
	b, err = fromUser(e).ReadCockpitView(ctx, userEnv, CockpitViewRequest{Hub: hub, Session: res.SessionID})
	var view SessionView
	if err != nil || json.Unmarshal(b, &view) != nil || view.OpenedBy != "acp" {
		t.Errorf("epic show: %s %v", b, err)
	}
	for _, c := range []struct {
		x    store.HubInboxEntry
		want string
	}{
		{store.HubInboxEntry{Epic: res.SessionID, Kind: store.InboxHandBack}, store.RingClientDriven},
		{store.HubInboxEntry{Epic: res.SessionID, Kind: store.InboxAttention, Subject: attentionQuestion}, store.RingClientDriven},
		{store.HubInboxEntry{Epic: "session:other", Kind: store.InboxHandBack}, ""},
	} {
		if got := e.ringSuppression(c.x); got != c.want {
			t.Errorf("%+v: suppression %q, want %q", c.x, got, c.want)
		}
	}
}
