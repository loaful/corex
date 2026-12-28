package acp

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	sdk "github.com/caelis-labs/acp-go-sdk"
	v2 "github.com/caelis-labs/acp-go-sdk/experimental/v2"

	"github.com/loaful/corex/internal/app"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

const (
	// promptMax bounds the text of one message, which the lead is told whole.
	promptMax = 100 << 10
	keyMax    = 255
	titleMax  = 60
	// contractMax bounds a file read to tell whether it is a goal contract.
	contractMax = 256 << 10
)

// session is one session as this connection serves it. run is its only
// goroutine but for the two it waits on: the delivery of a message (busy) and
// a question to the client (ask).
type session struct {
	s  *server
	id string

	// queue is the server's to fill, under server.mu; the rest is run's own.
	queue []*op
	wake  chan struct{}

	// attached says this connection made or resumed the session.
	attached bool
	rec      store.ACPSession
	epic     app.ClientEpic
	rows     []store.HubInboxEntry
	unread   map[[2]int64]bool

	// shown are the conversation items the client has, and sent the state it
	// was last told.
	shown map[string]bool
	sent  state

	busy bool // a delivery runs
	// stalled says one failed and could not record it, so its message still
	// waits: trying it again at once would fail the same way, so the client's
	// next request does.
	stalled   bool
	opening   bool // and it opens the Epic
	delivered chan delivery

	ask      *ask
	answered chan answer
	// answers wait for delivery, by question; mute are the questions this
	// client could not be asked.
	answers map[int64]string
	mute    map[int64]bool
}

// ask is a question the client has open.
type ask struct {
	question int64
	cancel   context.CancelFunc
}

type answer struct {
	to   *ask
	resp v2.CreateElicitationResponse
	err  error
}

// delivery is how taking the message prompt, or the answer to question, to
// the Epic ended.
type delivery struct {
	prompt   string
	question int64
	err      error
}

func newSession(s *server, id string) *session {
	return &session{s: s, id: id, wake: make(chan struct{}, 1), unread: map[[2]int64]bool{}, shown: map[string]bool{},
		delivered: make(chan delivery, 1), answered: make(chan answer), answers: map[int64]string{}, mute: map[int64]bool{}}
}

func (x *session) run() {
	defer x.s.running.Done()
	tick := time.NewTicker(x.s.cfg.Poll)
	defer tick.Stop()
	for {
		if o := x.next(); o != nil {
			x.serve(o)
			continue
		}
		if !x.attached && x.leave() {
			return
		}
		select {
		case <-x.wake:
		case d := <-x.delivered:
			x.settled(d)
		case a := <-x.answered:
			x.answer(a)
		case <-tick.C:
			if x.attached {
				x.advance()
			}
		case <-x.s.conn.Done():
			x.finish()
			return
		}
	}
}

func (x *session) next() *op {
	x.s.mu.Lock()
	defer x.s.mu.Unlock()
	if len(x.queue) == 0 {
		return nil
	}
	o := x.queue[0]
	x.queue = x.queue[1:]
	return o
}

// leave drops the session from the server, unless a message came for it.
func (x *session) leave() bool {
	x.s.mu.Lock()
	defer x.s.mu.Unlock()
	if len(x.queue) > 0 {
		return false
	}
	delete(x.s.sessions, x.id)
	return true
}

// serve handles o once its handler waits for the reply. One the client
// withdrew before that is answered so, should its handler still come.
func (x *session) serve(o *op) {
	select {
	case <-o.claimed:
	default:
		select {
		case <-o.claimed:
		case <-o.ctx.Done():
			o.reply <- reply{err: sdk.NewRequestCancelled(nil)}
			return
		case <-x.s.conn.Done():
			return
		}
	}
	x.stalled = false
	var r reply
	switch o.method {
	case v2.AgentMethodSessionPrompt:
		r.result, r.err = x.prompt(o)
	case v2.AgentMethodSessionResume:
		r.result, r.err = x.resume(o)
	case v2.AgentMethodSessionClose:
		r.result, r.err = x.close(o)
	case v2.AgentMethodSessionCancel:
		x.cancel(o)
		return
	}
	o.reply <- r
	if o.method == v2.AgentMethodSessionResume && r.err == nil {
		// Nothing current overtakes the answer.
		select {
		case <-o.written:
		case <-x.s.conn.Done():
			return
		}
		x.syncAsk()
		x.kick()
	}
}

// prompt keeps the client's message, tells it back, and starts taking it to
// the Epic. An error means it was not kept.
func (x *session) prompt(o *op) (any, *sdk.RequestError) {
	var req v2.PromptRequest
	if err := decode(o.params, &req); err != nil {
		return nil, err
	}
	key, err := idempotencyKey(req.IdempotencyKey)
	if err != nil {
		return nil, err
	}
	text, err := promptText(req.Prompt)
	if err != nil {
		return nil, err
	}
	if !x.attached {
		return nil, notFound(x.id, "is not open on this connection; make it with session/new or open it with session/resume")
	}
	if err := x.load(); err != nil {
		return nil, rpcError(err)
	}
	if key != "" {
		if i := slices.IndexFunc(x.rec.Prompts, func(p store.ACPPrompt) bool { return p.Key == key }); i >= 0 {
			return v2.PromptResponse{MessageId: v2.MessageId(x.rec.Prompts[i].ID)}, nil
		}
	}
	if err := x.deliverable(text); err != nil {
		return nil, rpcError(err)
	}
	if o.ctx.Err() != nil {
		return nil, sdk.NewRequestCancelled(nil)
	}
	x.advance()
	content, merr := json.Marshal(req.Prompt)
	if merr != nil {
		return nil, rpcError(merr)
	}
	p := store.ACPPrompt{ID: newID(), Key: key, Content: content, Text: text, At: time.Now().UTC(), After: x.since()}
	if q := x.state().question; q != nil {
		p.ReplyTo = q.Seq
	}
	first := false
	if err := x.update(func(rec *store.ACPSession) error {
		if first = rec.Title == ""; first {
			rec.Title = title(text)
		}
		rec.UpdatedAt = p.At
		rec.Prompts = append(rec.Prompts, p)
		return nil
	}); err != nil {
		return nil, rpcError(err)
	}
	if first {
		x.sendTitle()
	}
	x.advance()
	x.kick()
	return v2.PromptResponse{MessageId: v2.MessageId(p.ID)}, nil
}

// deliverable fails when the Epic could not take a message now, so the client
// hears it as the answer to its prompt and may send the same one again.
func (x *session) deliverable(text string) error {
	e, err := x.s.env()
	if err != nil {
		return err
	}
	if x.rec.Epic != "" {
		if x.epic.Closed {
			return fault.New(fault.Conflict, "the Epic of this session is closed; start a new session").With("reason", "epic_closed")
		}
		return e.ClientLeadLive(x.epic)
	}
	if x.waiting() != nil {
		return nil // the message before it is opening the Epic
	}
	r, err := openRequest(&x.rec, store.ACPPrompt{Text: text}, x.s.cfg.SkipPermissions)
	if err != nil {
		return err
	}
	r.DryRun, r.OpID = true, ""
	_, err = e.OpenClientEpic(x.s.work, x.s.cfg.Operator, r)
	return err
}

// resume shows the client the session as it is now, its whole conversation
// first when it asked for that.
func (x *session) resume(o *op) (any, *sdk.RequestError) {
	var req v2.ResumeSessionRequest
	if err := decode(o.params, &req); err != nil {
		return nil, err
	}
	if err := setupParams(string(req.Cwd), req.McpServers, req.SystemPrompt); err != nil {
		return nil, err
	}
	if req.ReplayFrom != nil && req.ReplayFrom.Start == nil {
		return nil, invalidParams("corex replays a session from its start only")
	}
	if err := x.load(); errors.Is(err, store.ErrNoACPSession) {
		return nil, notFound(x.id, "does not exist")
	} else if err != nil {
		return nil, rpcError(err)
	}
	if cwd := string(req.Cwd); !sameDir(cwd, x.rec.Cwd) {
		return nil, invalidParams("session %s works in %s, not in %s", x.id, x.rec.Cwd, cwd)
	}
	if x.rec.ClosedAt != nil && x.rec.Epic == "" {
		if err := x.update(func(rec *store.ACPSession) error { rec.ClosedAt = nil; return nil }); err != nil {
			return nil, rpcError(err)
		}
	}
	x.attached = true
	clear(x.shown)
	for _, it := range x.items() {
		x.shown[it.id] = true
		if req.ReplayFrom != nil {
			x.sendMessage(it)
		}
	}
	if req.ReplayFrom != nil {
		x.send(v2.SessionUpdate{ReplayComplete: &v2.SessionUpdateReplayComplete{SessionUpdate: "replay_complete"}})
	}
	if x.rec.Title != "" {
		x.sendTitle()
	}
	x.sent = x.state()
	x.sendState(x.sent)
	return v2.ResumeSessionResponse{}, nil
}

// close ends the Epic's work and the Epic with it. A session it does not
// know, or closed before, is closed already.
func (x *session) close(o *op) (any, *sdk.RequestError) {
	var req v2.CloseSessionRequest
	if err := decode(o.params, &req); err != nil {
		return nil, err
	}
	if err := x.load(); errors.Is(err, store.ErrNoACPSession) {
		return v2.CloseSessionResponse{}, nil
	} else if err != nil {
		return nil, rpcError(err)
	}
	if x.rec.ClosedAt == nil {
		x.withdraw()
		if err := x.dropWaiting(); err != nil {
			return nil, rpcError(err)
		}
		if x.rec.Epic != "" {
			e, err := x.s.env()
			if err == nil {
				_, err = e.CloseEpicFor(x.s.work, x.s.cfg.Operator, app.CloseRequest{Session: x.rec.Epic, Force: true, OpID: closeOp(x.id),
					Asked: "The user closed this session in their ACP client (session/close)."})
			}
			if err != nil {
				return nil, rpcError(err)
			}
		}
		if err := x.update(func(rec *store.ACPSession) error {
			now := time.Now().UTC()
			rec.ClosedAt, rec.UpdatedAt = &now, now
			return nil
		}); err != nil {
			return nil, rpcError(err)
		}
	}
	if x.attached && x.sent.phase != idle {
		x.sendState(state{reason: "cancelled"})
	}
	x.attached = false
	return v2.CloseSessionResponse{}, nil
}

// cancel stops the Epic's work and drops the messages not delivered yet. The
// Epic and the session stay. While an agent goes on working, the session
// goes on saying so.
func (x *session) cancel(o *op) {
	var req v2.CancelSessionNotification
	if decode(o.params, &req) != nil || !x.attached {
		return
	}
	x.advance()
	if x.sent.phase == idle && x.waiting() == nil && !x.busy {
		return
	}
	x.withdraw()
	opened := x.opening
	err := x.dropWaiting()
	if err == nil && x.rec.Epic != "" {
		var e app.Env
		if e, err = x.s.env(); err == nil {
			if opened {
				err = e.AwaitFirstTurn(x.s.work, x.epic)
			}
			if err == nil {
				_, err = e.StopEpicFor(x.s.work, x.s.cfg.Operator, app.StopRequest{Session: x.rec.Epic})
			}
		}
	}
	if err != nil {
		x.notice("corex could not stop the work", err)
	}
	x.advance()
}

// dropWaiting gives up the messages not taken to the Epic yet: those no
// delivery reached, and the one of the running delivery should it fail.
func (x *session) dropWaiting() error {
	clear(x.answers)
	var waited []string
	for _, p := range x.rec.Prompts {
		if p.State == store.ACPPromptWaiting {
			waited = append(waited, p.ID)
		}
	}
	for x.busy {
		x.ended(<-x.delivered)
	}
	unlock, err := x.s.cfg.Store.LockACPDelivery(x.s.work, x.id)
	if err != nil {
		return err
	}
	defer unlock()
	if err := x.update(func(rec *store.ACPSession) error {
		for i := range rec.Prompts {
			p := &rec.Prompts[i]
			if p.State == store.ACPPromptWaiting || p.State == store.ACPPromptFailed && slices.Contains(waited, p.ID) {
				p.State = store.ACPPromptDropped
			}
		}
		return nil
	}); err != nil {
		return err
	}
	return x.load()
}

// finish takes the messages accepted before the client went away to the
// Epic.
func (x *session) finish() {
	if x.ask != nil {
		x.ask.cancel()
	}
	for x.attached {
		if !x.busy {
			if x.load() != nil {
				return
			}
			if x.kick(); !x.busy {
				return
			}
		}
		select {
		case d := <-x.delivered:
			x.ended(d)
		case <-x.s.work.Done():
			return
		}
	}
}

// load reads the session and what its Epic's inbox kept since the last time.
func (x *session) load() error {
	rec, err := x.s.cfg.Store.ACPSession(x.id)
	if err != nil {
		return err
	}
	x.rec = rec
	if rec.Epic == "" {
		return nil
	}
	e, err := x.s.env()
	if err != nil {
		return err
	}
	epic, err := e.ClientEpic(rec.Epic, store.OriginACP)
	if err != nil {
		return err
	}
	rows, err := e.ClientRows(epic, x.since())
	if err != nil {
		return err
	}
	x.epic, x.rows = epic, append(x.rows, rows...)
	return nil
}

func (x *session) update(fn func(*store.ACPSession) error) error {
	rec, err := x.s.cfg.Store.UpdateACPSession(x.s.work, x.id, fn)
	if err == nil {
		x.rec = rec
	}
	return err
}

// since is the last inbox entry read.
func (x *session) since() int64 {
	if len(x.rows) == 0 {
		return 0
	}
	return x.rows[len(x.rows)-1].Seq
}

func (x *session) items() []item { return timeline(&x.rec, x.rows) }

// waiting is the first message not delivered yet, nil for none.
func (x *session) waiting() *store.ACPPrompt {
	if i := slices.IndexFunc(x.rec.Prompts, func(p store.ACPPrompt) bool { return p.State == store.ACPPromptWaiting }); i >= 0 {
		return &x.rec.Prompts[i]
	}
	return nil
}

// state is what the items the client has leave the session in.
func (x *session) state() state {
	return settle(slices.DeleteFunc(x.items(), func(it item) bool { return !x.shown[it.id] }), judge{
		forms:  x.s.forms,
		passed: func(seq int64) bool { return x.mute[seq] || slices.Contains(x.rec.Declined, seq) },
		closed: x.epic.Closed || x.rec.Epic != "" && x.rec.ClosedAt != nil,
		unread: func(seq int64, by *store.HubInboxEntry) bool {
			k := [2]int64{seq, by.Seq}
			if v, ok := x.unread[k]; ok {
				return v
			}
			e, err := x.s.env()
			if err != nil {
				return false
			}
			v, err := e.UnreadAt(x.epic, seq, by.At)
			if err != nil {
				x.s.cfg.Log.Warn("tell whether the lead read a message", "session", x.id, "entry", seq, "err", err)
				return false
			}
			x.unread[k] = v
			return v
		},
	})
}

// advance shows the client what is new, one item at a time, with the state
// each leaves the session in.
func (x *session) advance() {
	if err := x.load(); err != nil {
		x.s.cfg.Log.Warn("read the session", "session", x.id, "err", err)
		return
	}
	for _, it := range x.items() {
		if x.shown[it.id] {
			continue
		}
		if _, agent := it.message(); agent != nil && x.sent.phase != running {
			x.enter(state{phase: running})
		}
		x.sendMessage(it)
		x.shown[it.id] = true
		x.enter(x.state())
	}
	x.enter(x.state())
	x.syncAsk()
}

// enter tells the client the state st when it is news.
func (x *session) enter(st state) {
	news := st.phase != x.sent.phase || st.phase == asking && st.question.Seq != x.sent.question.Seq
	x.sent = st
	if news {
		x.sendState(st)
	}
}

// syncAsk keeps the question the client has open the one the session waits
// on.
func (x *session) syncAsk() {
	want := int64(0)
	if x.sent.phase == asking {
		want = x.sent.question.Seq
	}
	if x.ask != nil && x.ask.question == want {
		return
	}
	x.withdraw()
	if _, taken := x.answers[want]; want == 0 || taken {
		return
	}
	ctx, cancel := context.WithCancel(x.s.work)
	a := &ask{question: want, cancel: cancel}
	x.ask = a
	req := elicitation(x.id, *x.sent.question)
	go func() {
		defer cancel()
		resp, err := x.s.elicit(ctx, req)
		select {
		case x.answered <- answer{a, resp, err}:
		case <-ctx.Done():
		case <-x.s.conn.Done():
		}
	}()
}

// elicit asks the client a question, and takes it back when ctx ends before the
// answer. sdk.SendRequest would leave it open when ctx ends while the question
// is being written: the client may have read it by then.
func (s *server) elicit(ctx context.Context, q v2.CreateElicitationRequest) (v2.CreateElicitationResponse, error) {
	var none v2.CreateElicitationResponse
	if err := ctx.Err(); err != nil {
		return none, err
	}
	req, err := sdk.PrepareRequest[v2.CreateElicitationResponse](s.conn, v2.ClientMethodElicitationCreate, q)
	if err != nil {
		return none, err
	}
	defer req.Abandon()
	if err := req.Dispatch(context.WithoutCancel(ctx), sdk.DispatchOptions{}); err != nil {
		return none, err
	}
	resp, err := req.Wait(ctx)
	if err != nil && ctx.Err() != nil {
		_ = req.CancelRequest(context.WithoutCancel(ctx)) // fails only with the connection
	}
	return resp, err
}

// withdraw takes back the question the client has open, if any.
func (x *session) withdraw() {
	if x.ask != nil {
		x.ask.cancel()
		x.ask = nil
	}
}

func elicitation(session string, q store.HubInboxEntry) v2.CreateElicitationRequest {
	id, help := v2.SessionId(session), "Your answer, in your own words."
	if len(q.Choices) > 0 {
		help = "A number from 1 to " + strconv.Itoa(len(q.Choices)) + ", or your own words."
	}
	return v2.CreateElicitationRequest{Form: &v2.CreateElicitationForm{
		SessionId: &id, Mode: "form", Message: q.Body, Meta: ofCorex(choicesOf(q)),
		RequestedSchema: v2.ElicitationSchema{Type: "object", Required: []string{answerField},
			Properties: map[string]any{answerField: map[string]string{"type": "string", "title": "Answer", "description": help}}},
	}}
}

// choices are a question's choices as data. They are no enum of the answer:
// the user's own words answer too, and a form that took a choice in a field of
// its own beside them would ask for two answers.
type choices struct {
	Question string         `json:"question"` // what is asked, without them
	Choices  []choiceOption `json:"choices"`
}

// choiceOption is a choice in the words of a titled enum's option: Const is
// what answers it.
type choiceOption struct {
	Const string `json:"const"`
	Title string `json:"title"`
}

// choicesOf is nil for a question that has none.
func choicesOf(q store.HubInboxEntry) *choices {
	if len(q.Choices) == 0 {
		return nil
	}
	c := &choices{Question: app.QuestionAlone(q)}
	for i, title := range q.Choices {
		c.Choices = append(c.Choices, choiceOption{Const: strconv.Itoa(i + 1), Title: title})
	}
	return c
}

// answerField is the elicitation form's only field.
const answerField = "answer"

// answer takes the client's answer to its open question. Anything but an
// answer is none: the lead is told nothing, the turn ends, and the question
// stays open for the client's next message.
func (x *session) answer(a answer) {
	if a.to != x.ask {
		return // withdrawn meanwhile
	}
	x.ask = nil
	q := a.to.question
	var text string
	if a.resp.Accept != nil {
		text, _ = a.resp.Accept.Content[answerField].(string)
	}
	switch {
	case a.err != nil:
		x.s.cfg.Log.Warn("ask the client", "session", x.id, "question", q, "err", a.err)
		x.mute[q] = true
	case strings.TrimSpace(text) == "":
		if err := x.update(func(rec *store.ACPSession) error {
			if !slices.Contains(rec.Declined, q) {
				rec.Declined = append(rec.Declined, q)
			}
			return nil
		}); err != nil {
			x.s.cfg.Log.Warn("record a declined question", "session", x.id, "question", q, "err", err)
			x.mute[q] = true
		}
	default:
		x.answers[q] = text
		x.kick()
		return
	}
	x.advance()
}

// kick starts the next delivery unless one runs: answers first, then the
// messages in their order.
func (x *session) kick() {
	if x.busy || x.stalled {
		return
	}
	var job func(context.Context) delivery
	for q, text := range x.answers {
		job = func(ctx context.Context) delivery {
			return delivery{question: q, err: x.s.sendAnswer(ctx, x.id, q, text)}
		}
	}
	if job == nil {
		p := x.waiting()
		if p == nil {
			return
		}
		id := p.ID
		x.opening = x.rec.Epic == ""
		job = func(ctx context.Context) delivery { return delivery{prompt: id, err: x.s.sendMessage(ctx, x.id, id)} }
	}
	x.busy = true
	go func() { x.delivered <- job(x.s.work) }()
}

// ended takes note of a delivery that ended.
func (x *session) ended(d delivery) {
	x.busy, x.opening = false, false
	delete(x.answers, d.question)
	if d.err != nil {
		x.stalled = d.question == 0 && !x.recorded(d.prompt)
		x.s.cfg.Log.Warn("deliver", "session", x.id, "question", d.question, "err", d.err)
	}
}

// recorded reports whether what became of the message id is kept.
func (x *session) recorded(id string) bool {
	rec, err := x.s.cfg.Store.ACPSession(x.id)
	if err != nil {
		return false
	}
	p := rec.Prompt(id)
	return p == nil || p.State != store.ACPPromptWaiting
}

// settled shows the client what a delivery that ended did, and starts the
// next.
func (x *session) settled(d delivery) {
	x.ended(d)
	if d.question != 0 && d.err != nil {
		x.mute[d.question] = true
		x.notice("corex could not deliver your answer", d.err)
	} else if x.stalled {
		x.notice("corex could not deliver your message yet", d.err)
	}
	x.advance()
	x.kick()
}

// sendMessage takes the message id of the session to its Epic, opening it
// with the first one, and records what became of it. Two clients of one
// session take turns, and the second finds it sent.
func (s *server) sendMessage(ctx context.Context, session, id string) error {
	st := s.cfg.Store
	unlock, err := st.LockACPDelivery(ctx, session)
	if err != nil {
		return err
	}
	defer unlock()
	rec, err := st.ACPSession(session)
	if err != nil {
		return err
	}
	p := rec.Prompt(id)
	if p == nil || p.State != store.ACPPromptWaiting {
		return nil
	}
	epic := rec.Epic
	e, err := s.env()
	if err != nil {
		// It is told as failed.
	} else if epic == "" {
		var r app.EpicRequest
		if r, err = openRequest(&rec, *p, s.cfg.SkipPermissions); err == nil {
			var res app.EpicResult
			res, err = e.OpenClientEpic(ctx, s.cfg.Operator, r)
			epic = res.SessionID
		}
	} else {
		var c app.ClientEpic
		if c, err = e.ClientEpic(epic, store.OriginACP); err == nil {
			_, err = e.SendToLeadFor(ctx, s.cfg.Operator, app.HubSendRequest{Hub: c.Hub, Session: epic, ReplyTo: p.ReplyTo, Body: p.Text, OpID: messageOp(session, id)})
		}
	}
	if err != nil && ctx.Err() != nil {
		return err // unfinished: the next client of the session finishes it
	}
	_, uerr := st.UpdateACPSession(context.WithoutCancel(ctx), session, func(rec *store.ACPSession) error {
		rec.Epic = epic
		p := rec.Prompt(id)
		if p.State = store.ACPPromptSent; err != nil {
			why := causeOf(err)
			p.State, p.Error, p.ErrorCode, p.ErrorReason = store.ACPPromptFailed, explain(err), why.Code, why.Reason
		}
		return nil
	})
	return errors.Join(err, uerr)
}

// sendAnswer takes the client's answer to a question to the lead.
func (s *server) sendAnswer(ctx context.Context, session string, question int64, text string) error {
	rec, err := s.cfg.Store.ACPSession(session)
	if err != nil {
		return err
	}
	e, err := s.env()
	if err != nil {
		return err
	}
	c, err := e.ClientEpic(rec.Epic, store.OriginACP)
	if err != nil {
		return err
	}
	_, err = e.SendToLeadFor(ctx, s.cfg.Operator, app.HubSendRequest{Hub: c.Hub, Session: rec.Epic, ReplyTo: question, Body: text, OpID: answerOp(session, question)})
	return err
}

func (x *session) send(u v2.SessionUpdate) {
	err := x.s.conn.SendNotification(x.s.work, v2.ClientMethodSessionUpdate, v2.UpdateSessionNotification{SessionId: v2.SessionId(x.id), Update: u})
	if err != nil {
		x.s.cfg.Log.Debug("tell the client", "session", x.id, "err", err)
	}
}

func (x *session) sendMessage(it item) {
	user, agent := it.message()
	if user != nil {
		x.send(v2.SessionUpdate{UserMessage: &v2.SessionUpdateUserMessage{SessionUpdate: "user_message", MessageId: v2.MessageId(it.id), Content: user}})
	}
	if agent != nil {
		m := &v2.SessionUpdateAgentMessage{SessionUpdate: "agent_message", MessageId: v2.MessageId(it.id), Content: agent}
		if it.failed {
			m.Meta = ofCorex(it.cause())
		}
		x.send(v2.SessionUpdate{AgentMessage: m})
	}
}

func (x *session) sendState(st state) {
	switch st.phase {
	case running:
		x.send(v2.RunningUpdate())
	case asking:
		x.send(v2.RequiresActionUpdate())
	default:
		switch st.reason {
		case "":
			none := v2.IdleStateUpdateOther("{}")
			u := v2.IdleUpdate("")
			u.StateUpdate.StateUpdate.Idle.IdleStateUpdate = v2.IdleStateUpdate{Other: &none}
			x.send(u)
		case "error":
			code := v2.ErrorCodeInternalError(codeInternal)
			e := &v2.Error{Code: v2.ErrorCode{InternalError: &code}, Message: oneLine(st.trouble)}
			if b, err := json.Marshal(st.cause); err == nil && st.cause != (cause{}) {
				data := v2.ErrorDataOther(b)
				e.Data = &v2.ErrorData{Other: &data}
			}
			x.send(v2.IdleErrorUpdate(e))
		default:
			x.send(v2.IdleUpdate(st.reason))
		}
	}
}

func (x *session) sendTitle() {
	t := x.rec.Title
	x.send(v2.SessionUpdate{SessionInfoUpdate: &v2.SessionSessionInfoUpdate{SessionUpdate: "session_info_update", Title: &t}})
}

// notice tells the user something that is no part of the conversation.
func (x *session) notice(title string, err error) {
	why := explain(err)
	x.s.cfg.Log.Warn(title, "session", x.id, "err", err)
	x.send(v2.SessionUpdate{Notice: &v2.SessionUpdateNotice{SessionUpdate: "notice", Severity: v2.NoticeSeverityError, Title: title, Description: &why, Meta: ofCorex(causeOf(err))}})
}

// openRequest opens the Epic of rec with the message p.
func openRequest(rec *store.ACPSession, p store.ACPPrompt, skipPermissions bool) (app.EpicRequest, error) {
	goal, err := contractIn(p.Text)
	name := title(p.Text)
	if len(rec.Prompts) > 0 && rec.Prompts[0].ID == p.ID {
		// As recorded: the name is part of what the op id names, and another
		// corex may have begun this open.
		name = cmp.Or(rec.Title, name)
	}
	return app.EpicRequest{Name: name, Dir: rec.Cwd, Asked: p.Text, Goal: goal, OpenedBy: store.OriginACP,
		SkipPermissions: skipPermissions, OpID: messageOp(rec.ID, p.ID)}, err
}

// pathIn finds the absolute paths and file URLs of a message, each up to the
// next space, quote, bracket, or Chinese punctuation.
var pathIn = regexp.MustCompile("(?:^|file://|[^\\w./~:-])(/[^\\s\"'`<>()\\[\\]{}，。；：、（）「」“”]+)")

// contractIn is the goal contract the message names by its absolute path, ""
// for none: a file with a DONE WHEN line, as every goal contract has. A
// message that names two is refused, since one Epic runs one.
func contractIn(text string) (string, error) {
	found := ""
	for _, m := range pathIn.FindAllStringSubmatch(text, -1) {
		path := filepath.Clean(strings.TrimRight(m[1], ".,;:!?"))
		if path == found || !isContract(path) {
			continue
		}
		if found != "" {
			return "", fault.New(fault.InvalidInput, "the message names two goal contracts, %s and %s; a session runs one", found, path)
		}
		found = path
	}
	return found, nil
}

func isContract(path string) bool {
	st, err := os.Stat(path)
	if err != nil || !st.Mode().IsRegular() || st.Size() > contractMax {
		return false
	}
	b, err := os.ReadFile(path)
	return err == nil && (bytes.HasPrefix(b, []byte("DONE WHEN:")) || bytes.Contains(b, []byte("\nDONE WHEN:")))
}

// promptText is what the lead is told of a message's content: its text, and
// its links by name and address.
func promptText(content []v2.ContentBlock) (string, *sdk.RequestError) {
	var parts []string
	for _, b := range content {
		switch {
		case b.Text != nil:
			parts = append(parts, b.Text.Text)
		case b.ResourceLink != nil:
			parts = append(parts, b.ResourceLink.Name+": "+b.ResourceLink.Uri)
		default:
			return "", invalidParams("corex takes text and resource links only")
		}
	}
	text := strings.TrimSpace(strings.Join(parts, "\n\n"))
	if text == "" {
		return "", invalidParams("the prompt is empty")
	}
	if len(text) > promptMax {
		return "", invalidParams("the prompt is %d bytes, at most %d", len(text), promptMax)
	}
	if err := core.BodyClean(text); err != nil {
		return "", invalidParams("the prompt %s", oneLine(err.Error()))
	}
	return text, nil
}

func idempotencyKey(k *v2.IdempotencyKey) (string, *sdk.RequestError) {
	if k == nil {
		return "", nil
	}
	if n := utf8.RuneCountInString(string(*k)); n < 1 || n > keyMax {
		return "", invalidParams("idempotencyKey is 1 to %d characters", keyMax)
	}
	return string(*k), nil
}

func sameDir(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	pa, err := filepath.EvalSymlinks(a)
	if err != nil {
		return false
	}
	pb, err := filepath.EvalSymlinks(b)
	return err == nil && pa == pb
}
