// Package acp serves corex as an Agent Client Protocol v2 agent on a pair of
// streams (`corex acp`). A session is one Epic: its first prompt opens it,
// later ones go to its lead, the lead's questions become questions to the
// client, and a hand-back ends the turn. The Epic's agents run in Rex, so
// nothing here stops when a client goes away.
package acp

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	sdk "github.com/caelis-labs/acp-go-sdk"
	v2 "github.com/caelis-labs/acp-go-sdk/experimental/v2"

	"github.com/loaful/corex/internal/app"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

const (
	// pollEvery is how often a session looks for what its Epic's agents said.
	pollEvery = 200 * time.Millisecond
	// finishIn bounds how long a server whose client is gone goes on taking
	// messages it accepted to their Epic.
	finishIn = 60 * time.Second
	// frameMax bounds one protocol message.
	frameMax = 8 << 20
	// explainMax bounds the reason of a failure as the client is told it.
	explainMax = 600
)

// JSON-RPC and ACP error codes the SDK makes no error for.
const (
	codeInvalidParams = -32602
	codeInternal      = -32603
	codeNotFound      = -32002
)

// Config is what a server runs on.
type Config struct {
	In  io.Reader
	Out io.Writer
	// Version is the corex build's.
	Version string
	Store   store.Store
	// Operator is who started the server (app.ClientOperator). With Refused
	// set nobody who may drive an Epic did: every session method answers with
	// it, and OnRefused runs at the first.
	Operator  app.Operator
	Refused   error
	OnRefused func()
	// SkipPermissions is recorded on the Epics this server opens.
	SkipPermissions bool
	// Env makes the Env sessions act through, when the first one needs it.
	Env func() (app.Env, error)
	Log *slog.Logger
	// Poll and Finish replace pollEvery and finishIn; 0 keeps them.
	Poll, Finish time.Duration
}

type server struct {
	cfg    Config
	router v2.ProtocolRouter
	conn   *sdk.Connection
	refuse func() *sdk.RequestError
	// forms says the client takes form elicitations; set by initialize,
	// before any session method is admitted.
	forms bool
	// work outlives the connection, until what was accepted is delivered.
	work context.Context

	envMu sync.Mutex
	made  *app.Env

	mu       sync.Mutex
	sessions map[string]*session
	ended    bool // the client is gone: no session starts
	running  sync.WaitGroup
}

// Serve answers one client on cfg's streams until the client closes its end,
// which is no error, or ctx ends, whose cause it returns. Messages accepted by
// then still reach their Epic; nothing else is waited for, and no agent stops.
func Serve(ctx context.Context, cfg Config) error {
	cfg.Poll, cfg.Finish = cmp.Or(cfg.Poll, pollEvery), cmp.Or(cfg.Finish, finishIn)
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	work, stop := context.WithCancel(context.WithoutCancel(ctx))
	defer stop()
	s := &server{cfg: cfg, work: work, sessions: map[string]*session{}}
	s.refuse = sync.OnceValue(func() *sdk.RequestError {
		if cfg.Refused == nil {
			return nil
		}
		if cfg.OnRefused != nil {
			cfg.OnRefused()
		}
		return rpcError(cfg.Refused)
	})
	s.router.V2 = s.handle
	opts := sdk.DefaultConnectionOptions()
	opts.MaxFrameSize, opts.RejectBatch, opts.AcceptRequestID, opts.Logger = frameMax, true, v2.IsValidRequestID, cfg.Log
	// Only Read and Write are the connection's: it closes a stream it can.
	conn, err := sdk.NewUnstartedConnection(s.router.Handle, struct{ io.Writer }{cfg.Out}, struct{ io.Reader }{cfg.In}, opts)
	if err != nil {
		return err
	}
	s.conn = conn
	conn.SetInboundAdmission(s.admit)
	conn.Start()
	select {
	case <-conn.Done():
		err = nil
	case <-ctx.Done():
		err = context.Cause(ctx)
		_ = conn.Close()
	}
	s.mu.Lock()
	s.ended = true
	s.mu.Unlock()
	timer := time.AfterFunc(cfg.Finish, stop)
	defer timer.Stop()
	s.running.Wait()
	return err
}

// env is the Env every session acts through. One that could not be made, for
// want of Rex say, is tried again for the next message.
func (s *server) env() (app.Env, error) {
	s.envMu.Lock()
	defer s.envMu.Unlock()
	if s.made == nil {
		e, err := s.cfg.Env()
		if err != nil {
			return e, err
		}
		s.made = &e
	}
	return *s.made, nil
}

// op is one session method on its way through its session's queue, which
// keeps the order the client sent them in: requests are handled side by side,
// and notifications apart from both.
type op struct {
	method  string
	params  json.RawMessage
	ctx     context.Context
	claimed chan struct{} // closed once a handler waits for reply
	reply   chan reply
	written chan struct{} // closed once the reply is on the wire
}

type reply struct {
	result any
	err    *sdk.RequestError
}

type opKey struct{}

var sessionMethods = map[string]bool{
	v2.AgentMethodSessionNew: true, v2.AgentMethodSessionList: true, v2.AgentMethodSessionResume: true,
	v2.AgentMethodSessionPrompt: true, v2.AgentMethodSessionCancel: true, v2.AgentMethodSessionClose: true,
}

// admit runs on the reader, in the order messages arrive.
func (s *server) admit(ctx context.Context, method string, params json.RawMessage, kind sdk.InboundKind) (context.Context, *sdk.RequestError) {
	ctx, rerr := s.router.Admit(ctx, method, params, kind)
	if rerr != nil || !sessionMethods[method] {
		return ctx, rerr
	}
	if (method == v2.AgentMethodSessionCancel) != (kind == sdk.InboundNotification) {
		return ctx, sdk.NewMethodNotFound(method)
	}
	if s.cfg.Refused != nil || method == v2.AgentMethodSessionNew || method == v2.AgentMethodSessionList {
		return ctx, nil
	}
	var to struct {
		SessionID string `json:"sessionId"`
	}
	if json.Unmarshal(params, &to) != nil || to.SessionID == "" {
		return ctx, invalidParams("sessionId is required")
	}
	o := &op{method: method, params: params, ctx: ctx, claimed: make(chan struct{}), reply: make(chan reply, 1), written: make(chan struct{})}
	if kind == sdk.InboundNotification {
		close(o.claimed)
		o.ctx = s.work
	}
	s.enqueue(to.SessionID, o)
	return context.WithValue(ctx, opKey{}, o), nil
}

func (s *server) enqueue(id string, o *op) {
	s.mu.Lock()
	defer s.mu.Unlock()
	x := s.sessions[id]
	if x == nil {
		x = newSession(s, id)
		s.start(x)
	}
	x.queue = append(x.queue, o)
	poke(x.wake)
}

// start runs x; the caller holds mu.
func (s *server) start(x *session) {
	if s.ended {
		return
	}
	s.sessions[x.id] = x
	s.running.Add(1)
	go x.run()
}

// handle answers an admitted message.
func (s *server) handle(ctx context.Context, method string, params json.RawMessage) (any, *sdk.RequestError) {
	if method == v2.AgentMethodInitialize {
		return s.initialize(params)
	}
	if !sessionMethods[method] {
		return nil, sdk.NewMethodNotFound(method)
	}
	if err := s.refuse(); err != nil {
		return nil, err
	}
	switch method {
	case v2.AgentMethodSessionNew:
		return s.newSession(params)
	case v2.AgentMethodSessionList:
		return s.listSessions(params)
	case v2.AgentMethodSessionCancel:
		return nil, nil
	}
	o := ctx.Value(opKey{}).(*op)
	if err := sdk.AfterResponse(ctx, func(context.Context) error { close(o.written); return nil }); err != nil {
		return nil, rpcError(err)
	}
	close(o.claimed)
	select {
	case r := <-o.reply:
		return r.result, r.err
	case <-s.conn.Done():
		return nil, sdk.NewRequestCancelled(nil)
	}
}

func (s *server) initialize(params json.RawMessage) (any, *sdk.RequestError) {
	var req v2.InitializeRequest
	if err := decode(params, &req); err != nil {
		return nil, err
	}
	e := req.Capabilities.Elicitation
	s.forms = e != nil && e.Form != nil
	title := "corex"
	return v2.InitializeResponse{
		ProtocolVersion: v2.ProtocolVersionNumber,
		Info:            v2.Implementation{Name: "corex", Title: &title, Version: s.cfg.Version},
		Capabilities:    v2.AgentCapabilities{Session: &v2.SessionCapabilities{}},
	}, nil
}

func (s *server) newSession(params json.RawMessage) (any, *sdk.RequestError) {
	var req v2.NewSessionRequest
	if err := decode(params, &req); err != nil {
		return nil, err
	}
	if err := setupParams(string(req.Cwd), req.McpServers, req.SystemPrompt); err != nil {
		return nil, err
	}
	if st, err := os.Stat(string(req.Cwd)); err != nil || !st.IsDir() {
		return nil, invalidParams("cwd %s is not a directory", req.Cwd)
	}
	now := time.Now().UTC()
	rec := store.ACPSession{ID: newID(), Cwd: filepath.Clean(string(req.Cwd)), CreatedAt: now, UpdatedAt: now}
	if err := s.cfg.Store.PutNewACPSession(rec); err != nil {
		return nil, rpcError(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	x := newSession(s, rec.ID)
	x.attached, x.rec = true, rec
	s.start(x)
	return v2.NewSessionResponse{SessionId: v2.SessionId(rec.ID)}, nil
}

func (s *server) listSessions(params json.RawMessage) (any, *sdk.RequestError) {
	var req v2.ListSessionsRequest
	if err := decode(params, &req); err != nil {
		return nil, err
	}
	if req.Cursor != nil {
		return nil, invalidParams("corex issued no such cursor: it lists every session at once")
	}
	if req.Cwd != nil && !filepath.IsAbs(string(*req.Cwd)) {
		return nil, invalidParams("cwd must be an absolute path")
	}
	all, err := s.cfg.Store.ACPSessions()
	if err != nil {
		return nil, rpcError(err)
	}
	out := v2.ListSessionsResponse{Sessions: []v2.SessionInfo{}}
	for _, rec := range all {
		if req.Cwd != nil && filepath.Clean(string(*req.Cwd)) != rec.Cwd {
			continue
		}
		at := rec.UpdatedAt.Format(time.RFC3339Nano)
		info := v2.SessionInfo{SessionId: v2.SessionId(rec.ID), Cwd: v2.AbsolutePath(rec.Cwd), UpdatedAt: &at}
		if rec.Title != "" {
			info.Title = &rec.Title
		}
		out.Sessions = append(out.Sessions, info)
	}
	return out, nil
}

// setupParams refuses what session/new and session/resume may carry and
// corex did not advertise.
func setupParams(cwd string, servers []v2.McpServer, prompt *v2.SystemPrompt) *sdk.RequestError {
	switch {
	case !filepath.IsAbs(cwd):
		return invalidParams("cwd must be an absolute path")
	case len(servers) > 0:
		return invalidParams("corex passes no MCP servers to its agents; they use the ones their own configuration names")
	case prompt != nil:
		return invalidParams("corex takes no system prompt; put instructions in the prompt")
	}
	return nil
}

func decode(params json.RawMessage, into interface{ Validate() error }) *sdk.RequestError {
	if err := json.Unmarshal(params, into); err != nil {
		return invalidParams("%s", oneLine(err.Error()))
	}
	if err := into.Validate(); err != nil {
		return invalidParams("%s", oneLine(err.Error()))
	}
	return nil
}

func invalidParams(format string, a ...any) *sdk.RequestError {
	return &sdk.RequestError{Code: codeInvalidParams, Message: fmt.Sprintf(format, a...)}
}

func notFound(session, why string) *sdk.RequestError {
	return &sdk.RequestError{Code: codeNotFound, Message: "session " + session + " " + why, Data: map[string]any{"sessionId": session}}
}

// rpcError is err as the client is told it: corex's own code and reason are in
// data, and its hint ends the message, which is all most clients show.
func rpcError(err error) *sdk.RequestError {
	f := app.Classify(err)
	code := codeInternal
	if f.Code == fault.Usage || f.Code == fault.InvalidInput {
		code = codeInvalidParams
	}
	return &sdk.RequestError{Code: code, Message: explain(err), Data: causeOf(err)}
}

// cause is why something failed, for a program: corex's own code and reason,
// "" for each there is none of.
type cause struct {
	Code   string `json:"code,omitempty"`
	Reason string `json:"reason,omitempty"`
}

func causeOf(err error) cause {
	f := app.Classify(err)
	c := cause{Code: string(f.Code)}
	if reason, ok := f.Details["reason"]; ok {
		c.Reason = fmt.Sprint(reason)
	}
	return c
}

// ofCorex is the _meta that tells v, which the protocol has no member for, to
// a client that knows corex; nil for nothing to tell.
func ofCorex[T comparable](v T) map[string]json.RawMessage {
	var none T
	b, err := json.Marshal(v)
	if v == none || err != nil {
		return nil
	}
	return map[string]json.RawMessage{"corex": b}
}

// explain is err and its hint in one line. A long one loses its middle: a
// failed command is quoted there whole, with what it was for before it and
// why it failed after it.
func explain(err error) string {
	f := app.Classify(err)
	msg := f.Message
	if f.Hint != "" {
		msg += " (" + f.Hint + ")"
	}
	msg = oneLine(msg)
	if r := []rune(msg); len(r) > explainMax {
		msg = string(r[:explainMax/3]) + " … " + string(r[len(r)-explainMax*2/3:])
	}
	return cmp.Or(msg, string(f.Code), "unknown error")
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// newID is a random UUID.
func newID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b) // never fails
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// poke wakes the reader of c, a channel of one.
func poke(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}
