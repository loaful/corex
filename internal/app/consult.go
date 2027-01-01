package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/detect"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/fsutil"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
)

// Hub L2 consult: the Operator opens a consultant in a tab of a live Hub
// session, beside the personal agents, lists the Hub's consults, and closes
// one by its block. Each consult is one launch with one receipt
// (store.ConsultReceipt): no Rex session is made, none is killed, and
// nothing of an Epic is touched. Closing the tab or the harness exiting
// ends it too; agent collect retires its lease and waker, and consult list
// shows it exited.

// ConsultRequest is a consult open.
type ConsultRequest struct {
	Name    string
	Cwd     string
	Harness string
	Asked   string
	Brief   string
	// Hub and Session pick the host for a caller in no Hub session.
	Hub, Session string
	OpID         string
	DryRun       bool
}

// ConsultResult is what consult open reports.
type ConsultResult struct {
	SessionID   string      `json:"session_id"`
	Window      string      `json:"window,omitempty"`
	Block       string      `json:"block,omitempty"`
	Handle      core.Handle `json:"handle,omitempty"`
	OwnerHandle core.Handle `json:"owner_handle,omitempty"`
	Harness     core.Kind   `json:"harness"`
	// Model and Effort are what the consultant starts on, from its role's
	// routing (empty: the CLI's own default).
	Model      string   `json:"model,omitempty"`
	Effort     string   `json:"effort,omitempty"`
	Cwd        string   `json:"cwd"`
	Status     string   `json:"status"`
	OpID       string   `json:"op_id,omitempty"`
	Replayed   bool     `json:"replayed"`
	PassedOver []string `json:"passed_over,omitempty"`
	DryRun     bool     `json:"dry_run,omitempty"`
	receipt    string
}

// Receipt is the launch receipt's id, for awaiting its adoption.
func (r ConsultResult) Receipt() string { return r.receipt }

// Statuses of a consult (ConsultResult.Status, ConsultEntry.Status).
const (
	ConsultLaunched  = "launched" // its tab opened, no adoption yet
	ConsultAdopted   = "adopted"
	ConsultUnbound   = "unbound" // Rex's reply to the launch was lost
	ConsultWouldOpen = "would_open"
)

// consultIdentity is what makes two consult opens under one op id the same
// request.
type consultIdentity struct {
	Name, Cwd, Harness, Asked, Brief, Hub, Session string
}

// consultHost is the live Hub session a consult opens in.
type consultHost struct {
	server, session string
	hub             core.HubKey
	opener          *agent // a personal agent that opened it; nil for an outside Operator
}

// ErrNoHubSession is consult open with no live Hub session to open in.
var ErrNoHubSession = errors.New("no live Hub session")

// OpenConsult opens a consultant for op.
func (e Env) OpenConsult(ctx context.Context, op Operator, r ConsultRequest) (ConsultResult, error) {
	if err := ValidOpID(r.OpID); err != nil {
		return ConsultResult{}, err
	}
	if strings.TrimSpace(r.Asked) == "" {
		return ConsultResult{}, fmt.Errorf("%w: consult open needs --asked, the user's own words", ErrUsage)
	}
	if r.Brief == "" {
		r.Brief = r.Asked
	}
	hash := requestHash(consultIdentity{r.Name, r.Cwd, r.Harness, r.Asked, r.Brief, r.Hub, r.Session})
	if r.OpID != "" && !r.DryRun {
		unlock, err := e.Store.LockConsultOp(ctx, r.OpID)
		if err != nil {
			return ConsultResult{}, err
		}
		defer unlock()
	}
	if prev, ok, err := e.Store.ConsultByOp(r.OpID); err != nil {
		return ConsultResult{}, err
	} else if ok {
		return e.replayConsult(ctx, op, prev, hash)
	}
	host, err := e.consultHost(ctx, op, r)
	if err != nil {
		return ConsultResult{}, err
	}
	cwd := r.Cwd
	if cwd == "" {
		cwd = host.hub.Dir()
	}
	if cwd, err = fsutil.ResolvePath(cwd); err != nil {
		return ConsultResult{}, fmt.Errorf("%w: --cwd %s: %v", ErrUsage, r.Cwd, err)
	}
	if st, err := os.Stat(cwd); err != nil || !st.IsDir() {
		return ConsultResult{}, fmt.Errorf("%w: --cwd %s is not a directory", ErrUsage, cwd)
	}
	e.preview = r.DryRun // the trust preflight then only reads
	kind, passed, err := e.consultHarness(ctx, cwd, r.Harness)
	if err != nil {
		return ConsultResult{}, err
	}
	// Read before a dry run returns, so the preview refuses a routing file
	// the launch would refuse and names what it would start on.
	route, err := e.route(cwd, core.ConsultantRole)
	if err != nil {
		return ConsultResult{}, err
	}
	launch := route.Launch(kind)
	res := ConsultResult{SessionID: host.session, Harness: kind, Model: launch.Model, Effort: launch.Effort, Cwd: cwd, OpID: r.OpID, PassedOver: passed}
	if host.opener != nil {
		res.OwnerHandle = host.opener.Handle
	}
	if r.DryRun {
		res.Status, res.DryRun = ConsultWouldOpen, true
		return res, nil
	}
	id, err := newToken()
	if err != nil {
		return res, err
	}
	rcpt := store.ConsultReceipt{ID: id, OpID: r.OpID, RequestHash: hash, State: store.ConsultPending, Server: host.server, SessionID: host.session, Hub: host.hub,
		Harness: kind, Cwd: cwd, Name: r.Name, OpenedAt: e.Now().UTC()}
	if host.opener != nil {
		rcpt.Opener = host.opener.Handle
	}
	argv := e.consultCommand(rcpt, kind, r.Brief, launch)
	label := core.LaunchLabel(core.ConsultantRole, core.Task(core.CleanTask(r.Name, core.TaskHead{Role: core.ConsultantRole})))
	window, block, err := e.launchConsult(ctx, rcpt, label, argv)
	res.receipt = id
	if err != nil {
		return res, err
	}
	res.Window, res.Block, res.Status = window, block, ConsultLaunched
	return res, nil
}

// launchConsult persists the receipt pending, asks Rex for its tab, and
// binds the reply, under the receipt's own lock (no global lock is held
// across Rex). A lost reply leaves the receipt pending for good: its tab
// may exist and nothing can tell which, so it fails closed.
func (e Env) launchConsult(ctx context.Context, rcpt store.ConsultReceipt, label string, argv []string) (window, block string, err error) {
	unlock, err := e.Store.LockConsult(ctx, rcpt.ID)
	if err != nil {
		return "", "", err
	}
	defer unlock()
	if err := e.Store.PutConsult(rcpt); err != nil {
		return "", "", err
	}
	window, block, err = e.Rex.NewWindow(ctx, rcpt.SessionID, label, label, rcpt.Cwd, argv)
	if err != nil {
		return "", "", fmt.Errorf("Rex did not confirm the consult's tab (%w); the launch stays unbound and is never bound to a tab by guess: look for a %q tab in the Hub session and close it there", err, label)
	}
	rcpt.State, rcpt.Window, rcpt.Block = store.ConsultBound, window, block
	if err := e.Store.PutConsult(rcpt); err != nil {
		return window, block, fmt.Errorf("the consult's tab %s opened, but its receipt could not record it (%w); the launch stays unbound", block, err)
	}
	if err := e.Store.PutTab(store.Tab{WindowID: window, SessionID: rcpt.SessionID, Mode: core.WindowAuto, LastLabel: label}); err != nil {
		fmt.Fprintf(Diagnostics, "record the tab %s: %v\n", window, err)
	}
	return window, block, nil
}

// consultCommand is the tab's command: the bootstrap, bound to the receipt,
// executing the harness's ordinary interactive form with its native
// approvals (no skip-permissions, no auto mode) and the folder trust the
// gate grants.
func (e Env) consultCommand(rcpt store.ConsultReceipt, kind core.Kind, brief string, l core.Launch) []string {
	harness := l.Args(kind, consultStart(kind, e.consultBrief(rcpt, brief)))
	harness = e.trustGate().Args(rcpt.Cwd, harness)
	cmd := withLaunchEnv(l, append([]string{e.SelfBin, "__internal", "consult-exec", rcpt.ID, "--"}, harness...))
	return append([]string{"env", ConsultEnv + "=" + rcpt.ID}, cmd[1:]...)
}

// consultStart is kind's interactive start with brief as its first prompt.
func consultStart(kind core.Kind, brief string) []string {
	switch kind {
	case core.Claude:
		return []string{"claude", "--", brief}
	case core.Codex:
		return []string{"codex", "--no-daemon", "--", brief}
	case core.Agy:
		return []string{"agy", "-i", brief}
	case core.Pi:
		return []string{"pi", "--", brief}
	}
	return nil
}

// consultBrief is the consultant's first prompt: the user's question and
// where its conclusion goes.
func (e Env) consultBrief(rcpt store.ConsultReceipt, brief string) string {
	to := "No personal agent opened this consult: say so at the start, and keep your findings in this pane until a personal agent of the Hub asks you by mail."
	if rcpt.Opener != "" {
		to = fmt.Sprintf("The personal agent %s opened this consult. When the user concludes, or asks you to carry the findings forward, send %s one actionable summary with `%s mail send --to %s --kind status --subject \"…\" --body \"…\"`.", rcpt.Opener, rcpt.Opener, e.SelfBin, rcpt.Opener)
	}
	return brief + "\n\nYou are a consultant in a tab of the user's Hub: answer the user in this pane, read-only. " + to
}

// consultHarness is the harness a consult runs: --harness, else the first
// of the consultant role's routing that is installed and passes the
// preflight; passed names each one passed over. A harness with no
// interactive start (consultStart) opens nothing and is refused or passed
// over before its preflight, which may record a trust grant (MAINT-1).
func (e Env) consultHarness(ctx context.Context, cwd, flag string) (core.Kind, []string, error) {
	if flag != "" {
		kind, err := core.ParseKind(flag)
		if err != nil {
			return "", nil, fmt.Errorf("%w: --harness %s", ErrUsage, flag)
		}
		if consultStart(kind, "") == nil {
			return "", nil, fmt.Errorf("%w: unsupported harness %q; no consult was opened", ErrUsage, kind)
		}
		if refusal, err := e.preflight(ctx, cwd, kind); err != nil {
			return "", nil, err
		} else if refusal != "" {
			return "", nil, consultTrustRefusal(refusal)
		}
		return kind, nil, nil
	}
	route, err := e.route(cwd, core.ConsultantRole)
	if err != nil {
		return "", nil, err
	}
	var cannot []string
	var kinds []core.Kind
	for _, k := range route.Harnesses {
		if consultStart(k, "") == nil {
			cannot = append(cannot, fmt.Sprintf("%s: corex cannot start it as a consult", k))
			continue
		}
		kinds = append(kinds, k)
	}
	if len(kinds) == 0 {
		return "", cannot, fmt.Errorf("%w: no harness of the consultant role's routing can start a consult (%s)", ErrUsage, strings.Join(cannot, "; "))
	}
	kind, passed, refusal, err := e.pickHarness(ctx, cwd, kinds, true)
	passed = append(cannot, passed...)
	if err != nil {
		return "", passed, err
	}
	if refusal != "" {
		return "", passed, consultTrustRefusal(refusal)
	}
	return kind, passed, nil
}

// consultTrustRefusal is a preflight refusal as consult open's error: an
// untrusted folder or unapproved hooks (exit 3), else a usage error.
func consultTrustRefusal(refusal string) error {
	switch {
	case strings.Contains(refusal, "unapproved_hooks"), strings.Contains(refusal, "hooks"):
		return fault.New(fault.UnapprovedHooks, "%s", refusal)
	case strings.Contains(refusal, "trust"):
		return fault.New(fault.UntrustedFolder, "%s", refusal)
	}
	return fault.New(fault.FailedPrecondition, "%s", refusal)
}

// consultHost picks the live Hub session for op: a personal agent's own; a
// shell in a verified Hub session's; else --session, or the unique live Hub
// session of --hub (or the default Hub) on this server. None is exit 4
// (no_hub_session), several exit 5 with the candidates; nothing is created.
func (e Env) consultHost(ctx context.Context, op Operator, r ConsultRequest) (consultHost, error) {
	srv, err := e.Rex.Whoami(ctx)
	if err != nil {
		return consultHost{}, err
	}
	server := srv.Endpoint
	if op.Agent != nil && op.Personal() {
		p, ok, err := e.Store.SessionPolicy(op.Agent.SessionID)
		if err != nil {
			return consultHost{}, err
		}
		if !ok || !p.Hub() {
			return consultHost{}, noHubSession("the personal agent %s runs in no Hub session", op.Agent.Handle)
		}
		a := *op.Agent
		return consultHost{server: op.Agent.Server, session: op.Agent.SessionID, hub: p.HubKey, opener: &a}, nil
	}
	if !op.Seated() && op.Agent == nil && op.Loc.Block != "" && r.Session == "" {
		if blk, err := e.Rex.InspectBlock(ctx, op.Loc.Block); err == nil && blk.SessionID != "" {
			if p, ok, err := e.Store.SessionPolicy(blk.SessionID); err != nil {
				return consultHost{}, err
			} else if ok && p.Hub() {
				return consultHost{server: server, session: blk.SessionID, hub: p.HubKey}, nil
			}
		}
	}
	dir, err := e.authorizeHub(op, CapHub, r.Hub)
	if err != nil {
		return consultHost{}, err
	}
	if dir == "" {
		if dir, err = e.defaultHubDir(); err != nil {
			return consultHost{}, err
		}
	}
	key := core.NewHubKey(server, dir)
	live, err := e.Rex.ListSessions(ctx)
	if err != nil {
		return consultHost{}, err
	}
	var cands []string
	for _, id := range live {
		p, ok, err := e.Store.SessionPolicy(id)
		if err != nil {
			return consultHost{}, err
		}
		if ok && p.Hub() && (r.Session != "" || p.HubKey == key) {
			if r.Session == "" || id == r.Session {
				cands = append(cands, id)
			}
		}
	}
	switch {
	case len(cands) == 0 && r.Session != "":
		return consultHost{}, noHubSession("Rex session %s is not a live Hub session", r.Session)
	case len(cands) == 0:
		return consultHost{}, noHubSession("no live Hub session of %s on %s; open the Hub's personal agent first, or name one with --session", dir, server)
	case len(cands) > 1:
		slices.Sort(cands)
		return consultHost{}, fault.New(fault.Conflict, "%d live Hub sessions of %s: name one with --session", len(cands), dir).With("reason", "several_hub_sessions").With("candidates", cands).
			WithHint("run the same consult open again, its --op-id unchanged, with --session set to one of details.candidates")
	}
	p, _, _ := e.Store.SessionPolicy(cands[0])
	return consultHost{server: server, session: cands[0], hub: p.HubKey}, nil
}

func noHubSession(format string, a ...any) error {
	return fault.New(fault.NotFound, format, a...).WithCause(ErrNoHubSession).With("reason", "no_hub_session").With("kind", "session").
		WithHint("consult open never creates a Hub session: the user starts the Hub's personal agent first")
}

// replayConsult answers an op id already used, authorized against the host
// the launch recorded, not the one live discovery would pick now: the same
// request, by a caller who may reach that host (a personal agent of its
// Hub, or an outside Operator on its server), replays the launch's outcome
// (even closed, even once that session is gone); another request under it,
// or a caller of another Hub, is exit 5; a launch Rex never confirmed fails
// closed (exit 5, uncertain_binding).
func (e Env) replayConsult(ctx context.Context, op Operator, prev store.ConsultReceipt, hash string) (ConsultResult, error) {
	reused := fault.New(fault.Conflict, "op id %q names another consult request", prev.OpID).With("reason", "op_id_reused")
	if prev.RequestHash != hash {
		return ConsultResult{}, reused
	}
	if op.Seated() {
		scope, err := e.consultScopeOf(ctx, op, "")
		if err != nil {
			return ConsultResult{}, err
		}
		if !scope.holds(prev) {
			return ConsultResult{}, reused
		}
	} else {
		srv, err := e.Rex.Whoami(ctx)
		if err != nil {
			return ConsultResult{}, err
		}
		if srv.Endpoint != prev.Server {
			return ConsultResult{}, reused
		}
	}
	if !prev.Bound() && prev.Open() {
		return ConsultResult{}, fault.New(fault.Conflict, "op id %q's launch never got Rex's confirmation, so its tab cannot be told; nothing was opened again", prev.OpID).
			With("reason", "uncertain_binding").With("receipt_id", prev.ID).
			WithHint("look in the Hub session for a tab of this consult and close it there, then dismiss the receipt; a new --op-id opens another consult").
			WithNext("corex consult close --receipt " + prev.ID)
	}
	res := e.consultResult(ctx, prev)
	res.Replayed = true
	return res, nil
}

// consultResult is rcpt as open reports it.
func (e Env) consultResult(ctx context.Context, rcpt store.ConsultReceipt) ConsultResult {
	return ConsultResult{SessionID: rcpt.SessionID, Window: rcpt.Window, Block: rcpt.Block, Handle: rcpt.Handle, OwnerHandle: rcpt.Opener,
		Harness: rcpt.Harness, Cwd: rcpt.Cwd, Status: e.consultStatus(ctx, rcpt), OpID: rcpt.OpID, receipt: rcpt.ID}
}

// consultStatus is how rcpt stands now.
func (e Env) consultStatus(ctx context.Context, rcpt store.ConsultReceipt) string {
	switch {
	case !rcpt.Open():
		return rcpt.Closed
	case !rcpt.Bound():
		return ConsultUnbound
	case rcpt.Handle != "":
		rec, ok, err := e.agentOf(rcpt.Handle)
		switch {
		case err == nil && ok && rec.Live() && rec.BlockID == rcpt.Block && rec.Adopted():
			return ConsultAdopted
		case err == nil && ok && rec.Live() && rec.BlockID == rcpt.Block:
			return ConsultLaunched // its adoption has not finished
		}
		return store.ConsultExited
	}
	if _, _, err := e.Rex.Foreground(ctx, rcpt.Block); errors.Is(err, rex.ErrNotFound) {
		return store.ConsultExited
	}
	return ConsultLaunched
}

// AwaitConsult waits for the consult's adoption: adopted only when this
// launch's receipt names its consultant, live in its block.
func (e Env) AwaitConsult(ctx context.Context, res ConsultResult) (ConsultResult, core.Startup, error) {
	s, err := e.AwaitStartup(ctx, res.Block, res.Harness)
	if err != nil {
		return res, s, err
	}
	rcpt, ok, err := e.Store.Consult(res.receipt)
	if err != nil || !ok {
		return res, s, err
	}
	res.Handle, res.Status = rcpt.Handle, e.consultStatus(ctx, rcpt)
	if res.Status != ConsultAdopted || s.Handle != rcpt.Handle {
		// The startup did not end in this launch's consultant adopted: keep
		// what it ended in (a timeout, a dialog), never a live-only record.
		res.Status = ConsultLaunched
		if s.Handle != "" {
			s.Status = "not_the_consult"
		}
	}
	return res, s, nil
}

// ConsultEntry is one consult as consult list shows it.
type ConsultEntry struct {
	Name     string      `json:"name"`
	Receipt  string      `json:"receipt_id"`
	Block    string      `json:"block"`
	Window   string      `json:"window,omitempty"`
	Session  string      `json:"session_id"`
	Handle   core.Handle `json:"handle,omitempty"`
	Owner    core.Handle `json:"owner_handle,omitempty"`
	Harness  core.Kind   `json:"harness"`
	Cwd      string      `json:"cwd"`
	Status   string      `json:"status"`
	OpID     string      `json:"op_id,omitempty"`
	OpenedAt time.Time   `json:"opened_at"`
	ClosedAt time.Time   `json:"closed_at,omitzero"`
}

// ListConsults lists the consults of op's Hub: open ones, and with closed
// also the ended ones. of names whose they are (the Hub, or op's session),
// however hubFlag or the default chose it: a page cursor is good for that
// listing alone.
func (e Env) ListConsults(ctx context.Context, op Operator, hubFlag string, closed bool) (list []ConsultEntry, of string, err error) {
	scope, err := e.consultScopeOf(ctx, op, hubFlag)
	if err != nil {
		return nil, "", err
	}
	rs, err := e.Store.Consults()
	if err != nil {
		return nil, "", err
	}
	out := []ConsultEntry{}
	for _, r := range rs {
		if !scope.holds(r) {
			continue
		}
		st := e.consultStatus(ctx, r)
		if !closed && (st == store.ConsultClosed || st == store.ConsultExited) {
			continue
		}
		out = append(out, ConsultEntry{Name: r.Name, Receipt: r.ID, Block: r.Block, Window: r.Window, Session: r.SessionID, Handle: r.Handle, Owner: r.Opener,
			Harness: r.Harness, Cwd: r.Cwd, Status: st, OpID: r.OpID, OpenedAt: r.OpenedAt, ClosedAt: r.ClosedAt})
	}
	if scope.hub == "" {
		return out, scope.session, nil
	}
	return out, string(scope.hub), nil
}

// consultScope is whose consults an Operator reads and closes: those of a
// Hub, or for a personal agent of a Hub session with no key, those of its
// own session.
type consultScope struct {
	hub     core.HubKey
	session string
}

func (s consultScope) holds(r store.ConsultReceipt) bool {
	return r.Hub == s.hub && (s.hub != "" || r.SessionID == s.session)
}

// consultScopeOf is op's consult scope (consultHub).
func (e Env) consultScopeOf(ctx context.Context, op Operator, hubFlag string) (consultScope, error) {
	key, err := e.consultHub(ctx, op, hubFlag)
	s := consultScope{hub: key}
	if op.Personal() {
		s.session = op.Agent.SessionID
	}
	return s, err
}

// consultHub is the Hub op reads: a personal agent's own, else --hub's,
// else the default Hub, on this server.
func (e Env) consultHub(ctx context.Context, op Operator, hubFlag string) (core.HubKey, error) {
	if op.Personal() {
		return e.hubOfSession(op.Agent.SessionID)
	}
	dir, err := e.authorizeHub(op, CapHub, hubFlag)
	if err != nil {
		return "", err
	}
	if dir == "" {
		if dir, err = e.defaultHubDir(); err != nil {
			return "", err
		}
	}
	srv, err := e.Rex.Whoami(ctx)
	if err != nil {
		return "", err
	}
	return core.NewHubKey(srv.Endpoint, dir), nil
}

// ConsultCloseResult is what consult close did.
type ConsultCloseResult struct {
	Block string `json:"block"`
	// Receipt is the consult's receipt: what consult close --receipt names.
	Receipt string      `json:"receipt_id,omitempty"`
	Handle  core.Handle `json:"handle,omitempty"`
	Action  string      `json:"action"` // closed, already_closed, exited
	// Pane is what became of the consult's block once its process ended:
	// PaneClosed (Rex removed it), PaneLeftOpen (it stays, showing something
	// else: PaneNote says what), or PaneUnknown (Rex could not be asked).
	Pane     string `json:"pane,omitempty"`
	PaneNote string `json:"pane_note,omitempty"`
	DryRun   bool   `json:"dry_run,omitempty"`
	Session  string `json:"session_id"`
}

// PaneUnknown is a pane Rex could not be asked about.
const PaneUnknown = "unknown"

// CloseConsult closes the consult whose tab is block, for op, in this
// order: activity first (adopted or not; --force skips only that), then the
// block's binding (a receipt Rex confirmed for it, of op's scope, the block
// alone in that tab of that session, the consult's own bootstrap process in
// its foreground), then it ends that process (endConsultProcess), which
// Rex follows by removing its tab: a move, a split, or a program that
// replaced the consult after the checks is never what is ended. Only then
// does it depart the consultant the receipt names and stamp the receipt. A
// refused or failed close changes nothing, and a retry finishes a close that
// stopped halfway. No global lock is held across Rex.
func (e Env) CloseConsult(ctx context.Context, op Operator, block string, force, dry bool) (ConsultCloseResult, error) {
	res := ConsultCloseResult{Block: block, DryRun: dry}
	rcpt, err := e.consultOfBlock(ctx, op, block)
	if err != nil {
		return res, err
	}
	res.Handle, res.Session = rcpt.Handle, rcpt.SessionID
	unlock, err := e.Store.LockConsult(ctx, rcpt.ID)
	if err != nil {
		return res, err
	}
	defer unlock()
	if rcpt, _, err = e.Store.Consult(rcpt.ID); err != nil {
		return res, err
	}
	if !rcpt.Open() {
		res.Action = "already_" + rcpt.Closed
		if dry {
			return res, nil
		}
		return res, e.finishConsult(ctx, rcpt.ID, rcpt.Closed)
	}
	if !force {
		if err := e.consultAtRest(ctx, rcpt); err != nil {
			return res, err
		}
	}
	gone, err := e.consultBindingHolds(ctx, rcpt)
	if err != nil {
		return res, err
	}
	switch {
	case gone:
		res.Action = "exited"
	case dry:
		res.Action = "closed"
	}
	if dry {
		return res, nil
	}
	how := store.ConsultExited
	if !gone {
		pane, note, err := e.endConsultProcess(ctx, rcpt)
		if err != nil {
			return res, err
		}
		res.Action, res.Pane, res.PaneNote, how = "closed", pane, note, store.ConsultClosed
	}
	return res, e.finishConsult(ctx, rcpt.ID, how)
}

// DismissUnbound closes a consult launch Rex never confirmed, named by its
// receipt id or op id (one of them), so its op id replays as closed instead
// of failing uncertain_binding for good. It touches no tab: one that did
// open is the user's to close in Rex, and its bootstrap refuses a closed
// receipt. A bound receipt is refused: consult close <block> checks its
// tab and process. The receipt's lock is the one launchConsult holds across
// Rex, so a launch still in flight is never dismissed under it.
func (e Env) DismissUnbound(ctx context.Context, op Operator, receipt, opID string, dry bool) (ConsultCloseResult, error) {
	res := ConsultCloseResult{Receipt: receipt, DryRun: dry}
	var (
		rcpt store.ConsultReceipt
		ok   bool
		err  error
	)
	if receipt != "" {
		rcpt, ok, err = e.Store.Consult(receipt)
	} else {
		rcpt, ok, err = e.Store.ConsultByOp(opID)
	}
	if err != nil {
		return res, err
	}
	notFound := fault.New(fault.NotFound, "no consult receipt is %s (`corex consult list --include-closed --fields name,receipt_id,status` lists them)", cmp.Or(receipt, "op id "+opID)).With("kind", "consult")
	if !ok {
		return res, notFound
	}
	if rcpt, err = e.consultInScope(ctx, op, rcpt, notFound); err != nil {
		return res, err
	}
	unlock, err := e.Store.LockConsult(ctx, rcpt.ID)
	if err != nil {
		return res, err
	}
	defer unlock()
	if rcpt, ok, err = e.Store.Consult(rcpt.ID); err != nil || !ok {
		return res, cmp.Or(err, error(notFound))
	}
	res.Receipt, res.Block, res.Session = rcpt.ID, rcpt.Block, rcpt.SessionID
	switch {
	case !rcpt.Open():
		res.Action = "already_" + rcpt.Closed
		return res, nil
	case rcpt.Bound():
		return res, fault.New(fault.Conflict, "consult receipt %s is bound to block %s: close it by its block", rcpt.ID, rcpt.Block).
			With("reason", "consult_bound").With("block", rcpt.Block).
			WithNext("corex consult close " + rcpt.Block)
	}
	res.Action = "closed"
	if dry {
		return res, nil
	}
	rcpt.ClosedAt, rcpt.Closed = e.Now().UTC(), store.ConsultClosed
	if err := e.Store.PutConsult(rcpt); err != nil {
		return res, fmt.Errorf("stamp the unbound consult receipt closed: %w", err)
	}
	return res, nil
}

// consultEndFor is how long close waits for the consult's process to exit
// and its tab to go, and how often it looks.
var (
	consultEndFor   = 10 * time.Second
	consultEndEvery = 100 * time.Millisecond
)

// signalChecksHook runs right before the last incarnation check (a seam for
// tests that race it).
var signalChecksHook func()

// signalProcess sends sig to pid (a seam for tests).
var signalProcess = func(pid int, sig syscall.Signal) error { return syscall.Kill(pid, sig) }

// endConsultProcess ends the consult by ending its own bootstrap process,
// never by naming its block to Rex: Rex removes a tab whose program exits
// (probed: a same-tab split and the host tab survive), and a program that
// replaced the consult in the block or a split beside it is left alone by
// construction, since neither is that process. Right before the signal it
// checks again, with Rex, that the block is still in the tab and session it
// was opened in, and that the process is the same incarnation (pid and start
// time). It sends SIGHUP, as a closing terminal would, then waits for proof
// that the process is gone: ESRCH, or a start time read that differs. A
// start time that cannot be read is no proof. A process that does not exit,
// or whose end cannot be proven, is reported and nothing is departed.
//
// Best effort, by decision (est9): Rex has
// no call that ends a block's program conditioned on both its placement and
// its process, so these checks are the strongest available. What remains is
// the instant between the last placement read and kill(2), with no Rex round
// trip in it: a move or a split landing there still ends the consult (only
// its own process, so in its new tab, and a split beside it survives), and a
// pid reused in that instant cannot be excluded (darwin has no pidfd).
func (e Env) endConsultProcess(ctx context.Context, rcpt store.ConsultReceipt) (pane, note string, err error) {
	if signalChecksHook != nil {
		signalChecksHook()
	}
	blk, err := e.Rex.InspectBlock(ctx, rcpt.Block)
	if err != nil {
		return "", "", fmt.Errorf("the consult's block cannot be checked once more before it ends (%w); nothing changed", err)
	}
	if blk.SessionID != rcpt.SessionID || blk.WindowID != rcpt.Window {
		return "", "", consultMoved("its block moved out of the tab it was opened in (now %s in %s)", blk.WindowID, blk.SessionID)
	}
	if rcpt.Process.PID <= 1 || !sameStartStrict(rcpt.Process) {
		return "", "", consultMoved("its process is no longer the one its launch recorded")
	}
	if err := signalProcess(rcpt.Process.PID, syscall.SIGHUP); err != nil && !errors.Is(err, syscall.ESRCH) {
		return "", "", fmt.Errorf("signal the consult's process %d: %w; nothing changed", rcpt.Process.PID, err)
	}
	deadline := e.Now().Add(consultEndFor)
	for {
		if consultProcessEnded(rcpt.Process) {
			return e.paneAfter(ctx, rcpt)
		}
		if !e.Now().Before(deadline) || !sleep(ctx, consultEndEvery) {
			return "", "", fmt.Errorf("the consult's process %d was sent SIGHUP, and within %s nothing proved it exited; its consultant is not departed: look at its tab (ask the user to quit it there), then run consult close again", rcpt.Process.PID, consultEndFor)
		}
	}
}

// consultProcessEnded reports whether inc is proven gone: its pid names no
// process, or a process whose start time, read successfully, differs.
func consultProcessEnded(inc store.Incarnation) bool {
	if processGone(inc.PID) {
		return true
	}
	st, err := startTimeOf(inc.PID)
	return err == nil && st != inc.StartTime
}

// paneAfter is what became of rcpt's block once its process ended: Rex
// removes it shortly after; a block that stays shows something else.
func (e Env) paneAfter(ctx context.Context, rcpt store.ConsultReceipt) (pane, note string, err error) {
	deadline := e.Now().Add(consultEndFor)
	for {
		_, ierr := e.Rex.InspectBlock(ctx, rcpt.Block)
		switch {
		case errors.Is(ierr, rex.ErrNotFound):
			return PaneClosed, "", nil
		case ierr != nil && (!e.Now().Before(deadline) || !sleep(ctx, consultEndEvery)):
			return PaneUnknown, fmt.Sprintf("the consult's process exited; whether its block %s went could not be read: %v", rcpt.Block, ierr), nil
		case ierr == nil && (!e.Now().Before(deadline) || !sleep(ctx, consultEndEvery)):
			return PaneLeftOpen, fmt.Sprintf("the consult's process exited, and its block %s stays, showing something else; close it yourself if it is no longer wanted", rcpt.Block), nil
		}
	}
}

// consultOfBlock is the receipt Rex confirmed for block, of op's scope: a
// personal agent's own Hub (or, with no Hub key, its session); for an
// outside Operator, any Hub session of this server.
func (e Env) consultOfBlock(ctx context.Context, op Operator, block string) (store.ConsultReceipt, error) {
	rs, err := e.Store.Consults()
	if err != nil {
		return store.ConsultReceipt{}, err
	}
	i := slices.IndexFunc(rs, func(r store.ConsultReceipt) bool { return block != "" && r.Bound() && r.Block == block })
	notFound := fault.New(fault.NotFound, "no consult runs in block %s (`corex consult list` lists them)", block).With("kind", "block")
	if i < 0 {
		return store.ConsultReceipt{}, notFound
	}
	return e.consultInScope(ctx, op, rs[i], notFound)
}

// consultInScope is r when op may reach it (a personal agent of its Hub, or
// an outside Operator on its server), else notFound: a consult of another
// Hub is not told apart from none.
func (e Env) consultInScope(ctx context.Context, op Operator, r store.ConsultReceipt, notFound error) (store.ConsultReceipt, error) {
	if op.Seated() {
		scope, err := e.consultScopeOf(ctx, op, "")
		if err != nil {
			return r, err
		}
		if !scope.holds(r) {
			return r, notFound
		}
		return r, nil
	}
	srv, err := e.Rex.Whoami(ctx)
	if err != nil {
		return r, err
	}
	if r.Server != srv.Endpoint {
		return r, notFound
	}
	return r, nil
}

// consultBindingHolds checks, with Rex, that rcpt's block may be closed:
// gone already (gone true: the consult ended on its own), or still in the
// tab it was opened in, alone there, running the consult's own bootstrap
// process. Anything Rex cannot confirm refuses.
func (e Env) consultBindingHolds(ctx context.Context, rcpt store.ConsultReceipt) (gone bool, err error) {
	blk, err := e.Rex.InspectBlock(ctx, rcpt.Block)
	if errors.Is(err, rex.ErrNotFound) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if blk.SessionID != rcpt.SessionID || blk.WindowID != rcpt.Window {
		return false, consultMoved("its block moved out of the tab it was opened in (now %s in %s)", blk.WindowID, blk.SessionID)
	}
	blocks, err := e.Rex.ListBlocks(ctx, rcpt.SessionID)
	if err != nil {
		return false, fmt.Errorf("the tab of the consult cannot be read (%w), so it is not closed", err)
	}
	for _, b := range blocks {
		if b.WindowID == rcpt.Window && b.ID != rcpt.Block {
			return false, consultMoved("its tab holds another pane now (%s)", b.ID)
		}
	}
	fg, ok, err := e.Rex.Foreground(ctx, rcpt.Block)
	if err != nil {
		return false, err
	}
	if rcpt.Process.PID == 0 {
		return false, consultMoved("its harness never bound its process to the launch (its bootstrap did not run), so what its tab shows is unproven: close the tab yourself once you see it is the consult's")
	}
	if !ok || fg.PID != rcpt.Process.PID || !sameStartStrict(rcpt.Process) {
		return false, consultMoved("its tab's foreground is no longer the consult's process")
	}
	return false, nil
}

// consultAtRest refuses (busy) a consult whose harness is not at rest: its
// pane read in full with the receipt's harness profile, so a draft or a
// dialog of an idle harness counts, adopted or not, and its unread mail when
// adopted. A pane that cannot be read is not at rest.
func (e Env) consultAtRest(ctx context.Context, rcpt store.ConsultReceipt) error {
	var rec *agent
	name := rcpt.Name
	if rcpt.Handle != "" {
		if r, ok, err := e.agentOf(rcpt.Handle); err != nil {
			return err
		} else if ok && r.Live() && r.BlockID == rcpt.Block {
			rec, name = &r, string(r.Handle)
		}
	}
	why, err := e.consultUnrest(ctx, rcpt, rec, name)
	if err != nil {
		return err
	}
	if why == "" {
		return nil
	}
	return fault.New(fault.Busy, "the consultant is not at rest (%s); wait for it to finish", why).
		WithCause(ErrRefused).With("reason", "not_at_rest").
		WithHint("--force closes it anyway; use it only when the user says to close it while it works").
		WithNext("corex consult close " + rcpt.Block + " --force")
}

// consultUnrest says how a consult's harness is not at rest, from one full
// snapshot of its pane judged by the receipt's harness: at rest only when
// that snapshot's own verdict is at the prompt with an empty input box, and
// then only with no unread mail when adopted. Anything else, an unreadable
// pane included, is not at rest.
func (e Env) consultUnrest(ctx context.Context, rcpt store.ConsultReceipt, rec *agent, name string) (string, error) {
	snap, err := e.assessActivity(ctx, activityRequest{Agent: rec, Block: rcpt.Block, Kind: rcpt.Harness, Policy: FullScreen})
	if errors.Is(err, rex.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return fmt.Sprintf("%s: state unknown (%v)", name, err), nil
	}
	switch a := snap.Activity.(type) {
	case core.AtPrompt:
		if !snap.Verdict.Screen || a.Box != detect.BoxEmpty || snap.Verdict.Box != detect.BoxEmpty {
			if a.Box == detect.BoxDraft || snap.Verdict.Box == detect.BoxDraft {
				return fmt.Sprintf("%s: draft in input box", name), nil
			}
			return fmt.Sprintf("%s: its input box cannot be read as empty (a dialog?)", name), nil
		}
		if why := snap.runsOn(); why != "" {
			return fmt.Sprintf("%s: %s", name, why), nil
		}
	case core.InTurn:
		return fmt.Sprintf("%s: working", name), nil
	case core.AwaitingUser:
		return fmt.Sprintf("%s: blocked", name), nil
	default:
		return fmt.Sprintf("%s: reports no state it can be closed in", name), nil
	}
	return e.unreadUnrest(rec, name)
}

// finishConsult ends receipt id, whose block is gone: under the lifecycle
// lock (which adoption commits under) it rereads the receipt, departs the
// consultant it names then if still live in that block, and stamps the
// receipt how; it then finishes the departure. A retry after any failure
// does what is left; the receipt is stamped only once nothing of it is live.
func (e Env) finishConsult(ctx context.Context, id, how string) error {
	left, err := func() (agent, error) {
		unlock, err := e.Store.LockLifecycle(ctx)
		if err != nil {
			return agent{}, err
		}
		defer unlock()
		rcpt, ok, err := e.Store.Consult(id)
		if err != nil || !ok {
			return agent{}, err
		}
		var left agent
		if rcpt.Handle != "" {
			rec, ok, err := e.agentOf(rcpt.Handle)
			if err != nil {
				return agent{}, err
			}
			switch {
			case ok && rec.Live() && rec.BlockID == rcpt.Block && rec.Role == core.ConsultantRole:
				if left, err = e.departQuietly(rec, store.DepartRetired); err != nil {
					return agent{}, fmt.Errorf("depart %s: %w", rcpt.Handle, err)
				}
			case ok && !rec.Live():
				left = rec // a departure a retry may still have to finish
			}
		}
		if rcpt.Open() {
			rcpt.ClosedAt, rcpt.Closed = e.Now().UTC(), how
			if err := e.Store.PutConsult(rcpt); err != nil {
				return left, fmt.Errorf("stamp the consult's receipt closed: %w", err)
			}
		}
		return left, nil
	}()
	if left.Handle == "" {
		return err
	}
	err = errors.Join(err, e.finishQuietly(ctx, []agent{left}))
	if rep, rerr := e.retireRoster(ctx, []core.Handle{left.Handle}, nil); rerr != nil || len(rep.Kept) > 0 {
		fmt.Fprintf(Diagnostics, "retire %s from the roster: kept %v: %v\n", left.Handle, rep.Kept, rerr)
	}
	return err
}

func consultMoved(format string, a ...any) error {
	return fault.New(fault.Conflict, format+"; consult close never closes a tab on an old binding, even with --force", a...).
		WithCause(ErrRefused).With("reason", "binding_changed")
}
