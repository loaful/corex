package app

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"syscall"
	"time"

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
	// Label, HumanSurface, Notify, and Priority are the endpoint's
	// configuration.
	Label        string
	HumanSurface bool
	Notify       string
	Priority     int
	DryRun       bool
}

// EndpointReport is what an endpoint says of itself: whether it can be
// reached now and why not, and when the human last spoke at it. An empty
// member is one the report does not change; Reachable is true, false, or
// unknown (the endpoint cannot say, which blocks nothing).
type EndpointReport struct {
	ID          string
	Hub         string
	Reachable   string
	HoldReason  *string
	LastHumanAt *time.Time
	DryRun      bool
}

// EndpointResult is what register, revoke, open, and close answer.
type EndpointResult struct {
	Endpoint store.Endpoint `json:"endpoint"`
	Changed  bool           `json:"changed"`
	DryRun   bool           `json:"dry_run,omitempty"`
	// before is the endpoint as open found it, for `endpoint run` to put
	// back when its command never starts (restoreOwnBinding).
	before *store.Endpoint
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
	ep.HubDir, ep.Label, ep.HumanSurface, ep.Notify, ep.Priority = dir, r.Label, r.HumanSurface, notify, r.Priority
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
	return a.State == b.State && a.Label == b.Label && a.HumanSurface == b.HumanSurface && a.Notify == b.Notify &&
		a.Priority == b.Priority && a.RegisteredAt.Equal(b.RegisteredAt)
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
	// The binding in force ends, and stays on the record: it is a process
	// that spoke for the Hub once, and one that is still running is never
	// taken for the user's own shell.
	ep.EndBinding(store.BindingRevoked, now)
	ep.State, ep.RevokedAt = store.EndpointRevoked, &now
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
	// The endpoint as this open found it, for a run that cannot exec: its own
	// slice of the binding history, which EndBinding and AddBinding replace
	// in place, and the rest of the record as it was then.
	before := ep
	before.Bindings = slices.Clone(ep.Bindings)
	res.before = &before
	now := e.Now().UTC()
	if cur, has := ep.Current(); has {
		if cur.Process == inc && ep.State == store.EndpointOpen {
			// The same incarnation, bound already: nothing changes.
			return res, nil
		}
		if cur.Process != inc {
			// One binding at a time: a process that still runs keeps the
			// seat until a seat closes it, and a binding whose process is
			// gone ends with it.
			if sameStartStrict(cur.Process) {
				return EndpointResult{}, refusal(fault.Conflict, "binding_live", "pid %d is bound to endpoint %s of %s, and is live: close it first (corex endpoint close %s --hub %s)", cur.Process.PID, id, dir, id, dir).
					With("pid", cur.Process.PID).With("generation", cur.Generation)
			}
			ep.EndBinding(store.BindingExited, now)
		}
	}
	ep.AddBinding(inc, now)
	ep.State = store.EndpointOpen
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
	// The binding ends and stays on the record: a bound incarnation is never
	// taken for the user's shell while it lives.
	ep.EndBinding(store.BindingClosed, now)
	ep.State = store.EndpointClosed
	res.Endpoint, res.Changed = ep, true
	if r.DryRun {
		return res, nil
	}
	if err := e.Store.PutEndpoint(dir, ep); err != nil {
		return EndpointResult{}, err
	}
	return res, nil
}

// ReportEndpoint records what an endpoint says of itself: whether it can be
// reached now and why not, and when the human last spoke at it. Only the
// endpoint's own seat (or the user) reports it; what it says is of its own
// endpoint alone.
func (e Env) ReportEndpoint(ctx context.Context, op Operator, r EndpointReport) (EndpointResult, error) {
	id, dir, err := endpointArgs(r.ID, r.Hub)
	if err != nil {
		return EndpointResult{}, err
	}
	if err := e.Authorize(op, CapEndpointBind, Target{HubDir: dir}); err != nil {
		return EndpointResult{}, err
	}
	if op.Endpoint != nil && (op.Endpoint.ID != id || !sameHubDir(EndpointHubDir(*op.Endpoint), dir)) {
		return EndpointResult{}, refusal(fault.PermissionDenied, "refused", "endpoint %s reports its own reachability, not endpoint %s's", op.Endpoint.ID, id)
	}
	if op.Endpoint == nil && !op.User() {
		return EndpointResult{}, refusal(fault.PermissionDenied, "refused", "only the endpoint's own seat reports its reachability")
	}
	switch r.Reachable {
	case "", "true", "false", "unknown":
	default:
		return EndpointResult{}, fmt.Errorf("%w: --reachable %s: want true, false, or unknown", ErrUsage, r.Reachable)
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
	was := ep
	switch r.Reachable {
	case "true":
		v := true
		ep.Reachable = &v
	case "false":
		v := false
		ep.Reachable = &v
	case "unknown":
		ep.Reachable = nil
	}
	if r.HoldReason != nil {
		ep.HoldReason = *r.HoldReason
	}
	if r.LastHumanAt != nil {
		at := r.LastHumanAt.UTC()
		ep.LastHumanAt = &at
	}
	res := EndpointResult{Endpoint: ep, DryRun: r.DryRun}
	res.Changed = !sameEndpointReport(was, ep)
	if r.DryRun || !res.Changed {
		return res, nil
	}
	if err := e.Store.PutEndpoint(dir, ep); err != nil {
		return EndpointResult{}, err
	}
	return res, nil
}

// sameEndpointReport reports whether a and b hold the same reported facts.
func sameEndpointReport(a, b store.Endpoint) bool {
	sameBool := func(x, y *bool) bool { return (x == nil) == (y == nil) && (x == nil || *x == *y) }
	sameTime := func(x, y *time.Time) bool { return (x == nil) == (y == nil) && (x == nil || x.Equal(*y)) }
	return sameBool(a.Reachable, b.Reachable) && a.HoldReason == b.HoldReason && sameTime(a.LastHumanAt, b.LastHumanAt)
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
		if b, ok := ep.Current(); ok && ep.State == store.EndpointOpen && b.Process.PID > 1 {
			if st, err := startTimeOf(b.Process.PID); err == nil && st == b.Process.StartTime {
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
	res, err := e.OpenEndpoint(ctx, EndpointRequest{ID: id, Hub: hub})
	if err != nil {
		return err
	}
	execErr := syscall.Exec(path, argv, os.Environ())
	if res.Changed && res.before != nil {
		// The command never started: the endpoint is put back as this open
		// found it, so a run that could not exec leaves no binding and no
		// generation behind.
		if err := e.restoreOwnBinding(ctx, id, hub, res.Endpoint.Generation, *res.before); err != nil {
			fmt.Fprintf(Diagnostics, "put endpoint %s back after a failed run: %v\n", id, err)
		}
	}
	return execErr
}

// restoreOwnBinding puts endpoint id of the Hub directory hub back as before,
// when the binding in force is still the one `endpoint run` made (generation
// gen, of this process): a command that could not exec leaves the endpoint's
// binding, generation, and state as they were. Only what that open changed is
// put back, the state, the generation, and the binding history; the record is
// read again under the lock, so a registration update made since (its label,
// its notification, its human surface) stays, and so does a binding another
// open, close, or revoke made.
func (e Env) restoreOwnBinding(ctx context.Context, id, hub string, gen int, before store.Endpoint) error {
	_, dir, err := endpointArgs(id, hub)
	if err != nil {
		return err
	}
	unlock, err := e.Store.LockSeats(ctx, dir)
	if err != nil {
		return err
	}
	defer unlock()
	ep, ok, err := e.Store.EndpointOf(dir, id)
	if err != nil || !ok {
		return err
	}
	b, inForce := ep.Current()
	if !inForce || b.Generation != gen || b.Process.PID != os.Getpid() || ep.State != store.EndpointOpen {
		return nil
	}
	ep.Generation = before.Generation
	ep.Bindings = slices.Clone(before.Bindings)
	ep.State = before.State
	return e.Store.PutEndpoint(dir, ep)
}

// endpointSeat is the seat a command descends from: one endpoint and the
// binding of a process among its ancestors. open is the binding in force; one
// that ended (closed, revoked, or ended with its process) is no seat, and the
// incarnation that held it is not the user's own shell either: it stays
// refused until it exits.
type endpointSeat struct {
	ep      store.Endpoint
	binding store.EndpointBinding
	open    bool
}

// endpointSeatOf is the endpoint seat among ancestors, nearest first, resolved
// from one observation of every endpoint's binding history: the binding in
// force wins over a binding that ended, and either is matched by the same pid
// and start time as the binding recorded. A binding whose process is gone, or
// whose pid another process holds now, is no seat.
func (e Env) endpointSeatOf(ancestors []proc) (endpointSeat, bool, error) {
	eps, err := e.Store.SeatEndpoints()
	if err != nil {
		return endpointSeat{}, false, err
	}
	type bound struct {
		ep   store.Endpoint
		b    store.EndpointBinding
		open bool
	}
	byPID := map[int][]bound{}
	for _, ep := range eps {
		cur, hasCur := ep.Current()
		for _, b := range ep.Bindings {
			if b.Process.PID <= 1 {
				continue
			}
			inForce := hasCur && b.Generation == cur.Generation && ep.State == store.EndpointOpen
			byPID[b.Process.PID] = append(byPID[b.Process.PID], bound{ep, b, inForce})
		}
	}
	if len(byPID) == 0 {
		return endpointSeat{}, false, nil
	}
	for _, open := range []bool{true, false} {
		for _, p := range ancestors {
			if p.PID <= 1 {
				continue
			}
			for _, x := range byPID[p.PID] {
				if x.open != open {
					continue
				}
				if st, err := startTimeOf(p.PID); err != nil || st != x.b.Process.StartTime {
					continue
				}
				return endpointSeat{ep: x.ep, binding: x.b, open: x.open}, true, nil
			}
		}
	}
	return endpointSeat{}, false, nil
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
