package app

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"syscall"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// An endpoint is a control-plane seat of a Hub that is not a Rex pane: a
// program the user runs on this machine (a personal bridge), or a remote
// personal channel reached through one. The user registers and revokes one
// (cli.TierUser, the user's own shell alone, policy P-L4); a seat of the Hub
// opens and closes its binding to a running process, which is this machine's
// fact: (HubKey, endpoint_id, PID, StartTime, generation). While the binding
// is open and its process lives, every command descending from that process
// speaks for the endpoint's Hub (Rule 2 of the seat order, operator.go).

// endpointIDRe is the shape of an endpoint's id: a handle's, so a grant a seat
// relays names it as a grant names an agent.
var endpointIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

// What an endpoint wants told: every occurrence of its Hub, the ones it owns,
// or none.
const (
	NotifyAll   = "all"
	NotifyOwned = "owned"
	NotifyNone  = "none"
)

// EndpointRequest is what endpoint register, revoke, open, and close take.
type EndpointRequest struct {
	// ID is the endpoint's name in its Hub.
	ID string
	// Hub is the Hub directory the endpoint is registered for.
	Hub string
	// PID is the process open binds; 0 for this process.
	PID int
	// Label, HumanSurface, and Notify are the endpoint's configuration.
	Label        string
	HumanSurface bool
	Notify       string
	DryRun       bool
}

// EndpointResult is what register, revoke, open, and close answer.
type EndpointResult struct {
	Endpoint store.Endpoint `json:"endpoint"`
	Changed  bool           `json:"changed"`
	DryRun   bool           `json:"dry_run,omitempty"`
}

// EndpointView is an endpoint as list shows it: its record, and whether the
// process it bound is the one it bound still running.
type EndpointView struct {
	store.Endpoint
	Live bool `json:"live"`
}

// endpointArgs checks an endpoint's id and resolves its Hub directory.
func endpointArgs(id, hub string) (string, string, error) {
	if !endpointIDRe.MatchString(id) {
		return "", "", fmt.Errorf("%w: %q is no endpoint id: want [a-z0-9][a-z0-9_-]{0,31}", ErrUsage, id)
	}
	dir, err := hubFlagDir(hub)
	if err != nil {
		return "", "", err
	}
	if dir == "" {
		return "", "", fmt.Errorf("%w: name the Hub directory the endpoint belongs to with --hub", ErrUsage)
	}
	return id, dir, nil
}

// endpointNotify is notify, defaulting to none, or ErrUsage.
func endpointNotify(notify string) (string, error) {
	switch notify {
	case "":
		return NotifyNone, nil
	case NotifyAll, NotifyOwned, NotifyNone:
		return notify, nil
	}
	return "", fmt.Errorf("%w: --notify %s: want %s, %s, or %s", ErrUsage, notify, NotifyAll, NotifyOwned, NotifyNone)
}

// RegisterEndpoint declares endpoint id for the Hub directory r.Hub, or
// changes what it is told. A registration the user revoked is registered
// again. Nothing about a process is bound here.
func (e Env) RegisterEndpoint(ctx context.Context, r EndpointRequest) (EndpointResult, error) {
	id, dir, err := endpointArgs(r.ID, r.Hub)
	if err != nil {
		return EndpointResult{}, err
	}
	notify, err := endpointNotify(r.Notify)
	if err != nil {
		return EndpointResult{}, err
	}
	unlock, err := e.Store.LockSeats(ctx, dir)
	if err != nil {
		return EndpointResult{}, err
	}
	defer unlock()
	ep, ok, err := e.Store.EndpointOf(dir, id)
	if err != nil {
		return EndpointResult{}, err
	}
	now := e.Now().UTC()
	res := EndpointResult{DryRun: r.DryRun}
	was := ep
	if !ok {
		ep = store.Endpoint{ID: id, Hub: string(core.NewHubKey("", dir)), HubDir: dir, State: store.EndpointRegistered, RegisteredAt: now}
	} else if ep.State == store.EndpointRevoked {
		ep.State, ep.RegisteredAt, ep.RevokedAt = store.EndpointRegistered, now, nil
	}
	if ep.Hub == "" {
		ep.Hub = string(core.NewHubKey("", dir))
	}
	ep.HubDir, ep.Label, ep.HumanSurface, ep.Notify = dir, r.Label, r.HumanSurface, notify
	res.Endpoint = ep
	res.Changed = !ok || !sameEndpointConfig(was, ep)
	if r.DryRun || !res.Changed {
		return res, nil
	}
	if err := e.Store.PutEndpoint(dir, ep); err != nil {
		return EndpointResult{}, err
	}
	return res, nil
}

// sameEndpointConfig reports whether a and b hold the same configuration and
// state, what the user's register sets.
func sameEndpointConfig(a, b store.Endpoint) bool {
	return a.State == b.State && a.Label == b.Label && a.HumanSurface == b.HumanSurface && a.Notify == b.Notify && a.RegisteredAt.Equal(b.RegisteredAt)
}

// RevokeEndpoint takes endpoint id of the Hub directory r.Hub back: the seat
// ends, its binding with it, and no command of it speaks for the Hub again
// until the user registers it once more.
func (e Env) RevokeEndpoint(ctx context.Context, r EndpointRequest) (EndpointResult, error) {
	id, dir, err := endpointArgs(r.ID, r.Hub)
	if err != nil {
		return EndpointResult{}, err
	}
	unlock, err := e.Store.LockSeats(ctx, dir)
	if err != nil {
		return EndpointResult{}, err
	}
	defer unlock()
	ep, ok, err := e.Store.EndpointOf(dir, id)
	if err != nil {
		return EndpointResult{}, err
	}
	if !ok {
		return EndpointResult{}, refusal(fault.NotFound, "no_endpoint", "the Hub %s has no endpoint %s", dir, id)
	}
	res := EndpointResult{Endpoint: ep, DryRun: r.DryRun}
	if ep.State == store.EndpointRevoked {
		return res, nil
	}
	now := e.Now().UTC()
	// The incarnation that was bound stays on the record: it is a process
	// that spoke for the Hub once, and one that is still running is never
	// taken for the user's own shell.
	ep.State, ep.ClosedAt, ep.RevokedAt = store.EndpointRevoked, nil, &now
	res.Endpoint, res.Changed = ep, true
	if r.DryRun {
		return res, nil
	}
	if err := e.Store.PutEndpoint(dir, ep); err != nil {
		return EndpointResult{}, err
	}
	return res, nil
}

// OpenEndpoint binds a process to endpoint id of the Hub directory r.Hub: the
// process r.PID, or this one when r.PID is 0. The binding is the endpoint's
// next generation, and the seat speaks for the Hub while that process lives.
func (e Env) OpenEndpoint(ctx context.Context, r EndpointRequest) (EndpointResult, error) {
	id, dir, err := endpointArgs(r.ID, r.Hub)
	if err != nil {
		return EndpointResult{}, err
	}
	pid := r.PID
	if pid == 0 {
		pid = os.Getpid()
	}
	if pid <= 1 {
		return EndpointResult{}, fmt.Errorf("%w: --pid %d is no process to bind", ErrUsage, pid)
	}
	start, err := startTimeOf(pid)
	if err != nil {
		return EndpointResult{}, refusal(fault.FailedPrecondition, "no_process", "pid %d is not a running process: %v", pid, err)
	}
	unlock, err := e.Store.LockSeats(ctx, dir)
	if err != nil {
		return EndpointResult{}, err
	}
	defer unlock()
	ep, ok, err := e.Store.EndpointOf(dir, id)
	if err != nil {
		return EndpointResult{}, err
	}
	if !ok {
		return EndpointResult{}, refusal(fault.NotFound, "no_endpoint", "the Hub %s has no endpoint %s: register it first", dir, id)
	}
	if ep.State == store.EndpointRevoked {
		return EndpointResult{}, refusal(fault.FailedPrecondition, "endpoint_revoked", "the user revoked endpoint %s of %s: it takes no binding until it is registered again", id, dir)
	}
	inc := store.Incarnation{PID: pid, StartTime: start}
	res := EndpointResult{Endpoint: ep, DryRun: r.DryRun}
	if ep.Bound() && ep.Process == inc {
		return res, nil
	}
	now := e.Now().UTC()
	ep.State, ep.Generation, ep.Process, ep.OpenedAt, ep.ClosedAt = store.EndpointOpen, ep.Generation+1, inc, now, nil
	res.Endpoint, res.Changed = ep, true
	if r.DryRun {
		return res, nil
	}
	if err := e.Store.PutEndpoint(dir, ep); err != nil {
		return EndpointResult{}, err
	}
	return res, nil
}

// CloseEndpoint ends the binding of endpoint id of the Hub directory r.Hub.
// The endpoint stays registered, and its seat speaks for nothing until it is
// opened again.
func (e Env) CloseEndpoint(ctx context.Context, r EndpointRequest) (EndpointResult, error) {
	id, dir, err := endpointArgs(r.ID, r.Hub)
	if err != nil {
		return EndpointResult{}, err
	}
	unlock, err := e.Store.LockSeats(ctx, dir)
	if err != nil {
		return EndpointResult{}, err
	}
	defer unlock()
	ep, ok, err := e.Store.EndpointOf(dir, id)
	if err != nil {
		return EndpointResult{}, err
	}
	if !ok {
		return EndpointResult{}, refusal(fault.NotFound, "no_endpoint", "the Hub %s has no endpoint %s", dir, id)
	}
	res := EndpointResult{Endpoint: ep, DryRun: r.DryRun}
	if ep.State != store.EndpointOpen {
		return res, nil
	}
	now := e.Now().UTC()
	// Process stays: a bound incarnation is never taken for the user's shell
	// while it lives.
	ep.State, ep.ClosedAt = store.EndpointClosed, &now
	res.Endpoint, res.Changed = ep, true
	if r.DryRun {
		return res, nil
	}
	if err := e.Store.PutEndpoint(dir, ep); err != nil {
		return EndpointResult{}, err
	}
	return res, nil
}

// ListEndpoints is `corex endpoint list`: the endpoints of the Hub the
// Operator speaks for, or of the Hub flag names. A seat reads its own Hub's
// endpoints, and another Hub's are refused (Authorize); the user's own shell
// reads any.
func (e Env) ListEndpoints(op Operator, flag string) (string, []EndpointView, error) {
	dir, err := hubFlagDir(flag)
	if err != nil {
		return "", nil, err
	}
	if dir == "" {
		if op.HubDir != "" {
			dir = op.HubDir
		} else if dir, err = e.defaultHubDir(); err != nil {
			return "", nil, err
		}
	}
	if err := e.Authorize(op, CapEndpointBind, Target{HubDir: dir}); err != nil {
		return "", nil, err
	}
	items, err := e.Endpoints(dir)
	return dir, items, err
}

// Endpoints lists the endpoints registered for the Hub directory dir, each
// with whether the process it bound still runs as the one it bound.
func (e Env) Endpoints(dir string) ([]EndpointView, error) {
	eps, err := e.Store.Endpoints(dir)
	if err != nil {
		return nil, err
	}
	out := make([]EndpointView, 0, len(eps))
	for _, ep := range eps {
		v := EndpointView{Endpoint: ep}
		if ep.Bound() {
			if st, err := startTimeOf(ep.Process.PID); err == nil && st == ep.Process.StartTime {
				v.Live = true
			}
		}
		out = append(out, v)
	}
	return out, nil
}

// EndpointExec is the bootstrap of `corex endpoint run`: it binds this
// process to the endpoint, then executes argv in place, so the command and
// everything it starts speak for the endpoint's Hub. It returns only on
// failure.
func (e Env) EndpointExec(ctx context.Context, id, hub string, argv []string) error {
	if len(argv) == 0 {
		return fmt.Errorf("%w: endpoint run needs a command", ErrUsage)
	}
	// The command is looked up before the binding changes: a command that
	// cannot start leaves the endpoint's binding, and its generation, as it
	// was.
	path, err := exec.LookPath(argv[0])
	if err != nil {
		return err
	}
	if _, err := e.OpenEndpoint(ctx, EndpointRequest{ID: id, Hub: hub}); err != nil {
		return err
	}
	return syscall.Exec(path, argv, os.Environ())
}

// boundEndpoint is the registered endpoint whose bound process is among
// ancestors, nearest first: the same pid and start time its open recorded,
// and the endpoint still open. A binding whose process is gone, or whose pid
// another process holds now, is no seat.
func (e Env) boundEndpoint(ancestors []proc) (store.Endpoint, bool, error) {
	return e.seatEndpoint(ancestors, true)
}

// retiredEndpoint is the endpoint a process among ancestors was bound to and
// no longer is: its binding was closed, or the user revoked the endpoint,
// and the incarnation still runs. Such a process lost its say, and is not the
// user's own shell either: it stays refused until it exits.
func (e Env) retiredEndpoint(ancestors []proc) (store.Endpoint, bool, error) {
	return e.seatEndpoint(ancestors, false)
}

// seatEndpoint is the endpoint record whose Process is one of ancestors, by
// the same pid and start time as the binding recorded: an open one when open
// is true, else one whose binding ended (closed or revoked).
func (e Env) seatEndpoint(ancestors []proc, open bool) (store.Endpoint, bool, error) {
	eps, err := e.Store.SeatEndpoints()
	if err != nil {
		return store.Endpoint{}, false, err
	}
	byPID := map[int][]store.Endpoint{}
	for _, ep := range eps {
		if ep.Bound() != open || ep.Process.PID <= 1 {
			continue
		}
		byPID[ep.Process.PID] = append(byPID[ep.Process.PID], ep)
	}
	if len(byPID) == 0 {
		return store.Endpoint{}, false, nil
	}
	for _, p := range ancestors {
		if p.PID <= 1 {
			continue
		}
		for _, ep := range byPID[p.PID] {
			st, err := startTimeOf(p.PID)
			if err != nil || st != ep.Process.StartTime {
				continue
			}
			return ep, true, nil
		}
	}
	return store.Endpoint{}, false, nil
}

// EndpointHubDir is the Hub directory an endpoint's record names, resolved;
// "" when it names none (a record an earlier version wrote).
func EndpointHubDir(ep store.Endpoint) string {
	if ep.HubDir != "" {
		return ep.HubDir
	}
	if dir := core.HubKey(ep.Hub).Dir(); dir != "" {
		if resolved, err := filepath.EvalSymlinks(dir); err == nil {
			return resolved
		}
		return dir
	}
	return ""
}

// HubFlagDir is the Hub directory a --hub flag names, resolved; "" for none.
// A flag that is not a directory is ErrUsage.
func HubFlagDir(flag string) (string, error) { return hubFlagDir(flag) }

// DefaultHubDir is the Hub directory a command outside Rex reads when it
// names none; "" when there is none.
func DefaultHubDir() (string, error) { return Env{}.defaultHubDir() }
