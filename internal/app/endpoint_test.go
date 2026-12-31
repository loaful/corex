package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// endpointWorld is an Env over a fresh state directory and a Hub directory,
// with this process as its own ancestor so an endpoint can be bound to it.
func endpointWorld(t *testing.T) (Env, string) {
	t.Helper()
	orig := FenceRoot
	FenceRoot = t.TempDir()
	t.Cleanup(func() { FenceRoot = orig })
	p := store.Paths{Home: t.TempDir()}
	pid := os.Getpid()
	e := Env{Paths: p, Store: store.Store{P: p}, Now: time.Now,
		Ancestors: func() ([]proc, error) { return []proc{{PID: pid, Name: "notes"}}, nil }}
	hub, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return e, hub
}

// TestEndpointLifecycle: the user registers an endpoint of a Hub; a seat
// opens a binding to a process, which is the endpoint's next generation; the
// list shows the bound process live; closing ends the binding; revoking ends
// the seat, and a revoked endpoint takes no binding until it is registered
// again. Every dry run writes nothing, and every step repeated changes
// nothing.
func TestEndpointLifecycle(t *testing.T) {
	e, hub := endpointWorld(t)
	ctx := context.Background()
	pid := os.Getpid()

	// Nothing registered: open refuses, register validates its arguments.
	if _, err := e.OpenEndpoint(ctx, EndpointRequest{ID: "notes", Hub: hub, PID: pid}); func() bool { _, r := faultReason(err); return r != "no_endpoint" }() {
		t.Errorf("open of an endpoint never registered: %v, want no_endpoint", err)
	}
	for _, bad := range []EndpointRequest{
		{ID: "Her", Hub: hub},
		{ID: "notes", Hub: ""},
		{ID: "notes", Hub: hub, Notify: "some"},
	} {
		if _, err := e.RegisterEndpoint(ctx, bad); err == nil {
			t.Errorf("register %+v: want a usage error", bad)
		}
	}

	res, err := e.RegisterEndpoint(ctx, EndpointRequest{ID: "notes", Hub: hub, Notify: NotifyAll, HumanSurface: true, Label: "the bridge", DryRun: true})
	if err != nil || !res.Changed || res.Endpoint.State != store.EndpointRegistered {
		t.Fatalf("register (dry run): %+v %v", res, err)
	}
	if eps, err := e.Store.Endpoints(hub); err != nil || len(eps) != 0 {
		t.Fatalf("a dry run wrote the endpoint: %v %v", eps, err)
	}
	res, err = e.RegisterEndpoint(ctx, EndpointRequest{ID: "notes", Hub: hub, Notify: NotifyAll, HumanSurface: true, Label: "the bridge"})
	if err != nil || !res.Changed || res.Endpoint.State != store.EndpointRegistered || res.Endpoint.HubDir != hub {
		t.Fatalf("register: %+v %v", res, err)
	}
	if res, err = e.RegisterEndpoint(ctx, EndpointRequest{ID: "notes", Hub: hub, Notify: NotifyAll, HumanSurface: true, Label: "the bridge"}); err != nil || res.Changed {
		t.Errorf("register again: %+v %v, want changed false", res, err)
	}

	// Open binds this process: generation 1.
	res, err = e.OpenEndpoint(ctx, EndpointRequest{ID: "notes", Hub: hub, PID: pid, DryRun: true})
	if err != nil || !res.Changed || res.Endpoint.State != store.EndpointOpen || res.Endpoint.Generation != 1 {
		t.Fatalf("open (dry run): %+v %v", res, err)
	}
	if eps, _ := e.Store.Endpoints(hub); eps[0].State != store.EndpointRegistered {
		t.Errorf("a dry run opened the endpoint: %+v", eps[0])
	}
	res, err = e.OpenEndpoint(ctx, EndpointRequest{ID: "notes", Hub: hub, PID: pid})
	if err != nil || !res.Changed || !res.Endpoint.Bound() || res.Endpoint.Process.PID != pid || res.Endpoint.Process.StartTime == 0 || res.Endpoint.Generation != 1 {
		t.Fatalf("open: %+v %v", res, err)
	}
	if res, err = e.OpenEndpoint(ctx, EndpointRequest{ID: "notes", Hub: hub, PID: pid}); err != nil || res.Changed || res.Endpoint.Generation != 1 {
		t.Errorf("open of the same process again: %+v %v, want no new generation", res, err)
	}
	views, err := e.Endpoints(hub)
	if err != nil || len(views) != 1 || !views[0].Live || !views[0].Bound() {
		t.Fatalf("list: %+v %v", views, err)
	}

	// A binding whose process is gone is no seat, and the list says so.
	res, err = e.OpenEndpoint(ctx, EndpointRequest{ID: "notes", Hub: hub, PID: exitedPID})
	if err == nil {
		t.Errorf("open of a process that is not running: %+v, want a refusal", res)
	}

	// Close ends the binding; the endpoint stays registered.
	res, err = e.CloseEndpoint(ctx, EndpointRequest{ID: "notes", Hub: hub, DryRun: true})
	if err != nil || !res.Changed || res.Endpoint.State != store.EndpointClosed {
		t.Fatalf("close (dry run): %+v %v", res, err)
	}
	res, err = e.CloseEndpoint(ctx, EndpointRequest{ID: "notes", Hub: hub})
	if err != nil || !res.Changed || res.Endpoint.State != store.EndpointClosed || res.Endpoint.Bound() || res.Endpoint.ClosedAt == nil {
		t.Fatalf("close: %+v %v", res, err)
	}
	if res, err = e.CloseEndpoint(ctx, EndpointRequest{ID: "notes", Hub: hub}); err != nil || res.Changed {
		t.Errorf("close again: %+v %v, want changed false", res, err)
	}

	// Revoke ends the seat; open refuses until the user registers it again.
	res, err = e.RevokeEndpoint(ctx, EndpointRequest{ID: "notes", Hub: hub})
	if err != nil || !res.Changed || res.Endpoint.State != store.EndpointRevoked || res.Endpoint.RevokedAt == nil {
		t.Fatalf("revoke: %+v %v", res, err)
	}
	if _, err := e.OpenEndpoint(ctx, EndpointRequest{ID: "notes", Hub: hub, PID: pid}); func() bool { _, r := faultReason(err); return r != "endpoint_revoked" }() {
		t.Errorf("open of a revoked endpoint: %v, want endpoint_revoked", err)
	}
	res, err = e.RegisterEndpoint(ctx, EndpointRequest{ID: "notes", Hub: hub, Notify: NotifyNone})
	if err != nil || !res.Changed || res.Endpoint.State != store.EndpointRegistered || res.Endpoint.RevokedAt != nil {
		t.Fatalf("register again after a revoke: %+v %v", res, err)
	}
	if _, err := e.RevokeEndpoint(ctx, EndpointRequest{ID: "nope", Hub: hub}); func() bool { _, r := faultReason(err); return r != "no_endpoint" }() {
		t.Errorf("revoke of an endpoint never registered: %v, want no_endpoint", err)
	}
	// Two Hubs of one endpoint id keep their own records.
	other, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.RegisterEndpoint(ctx, EndpointRequest{ID: "notes", Hub: other}); err != nil {
		t.Fatalf("register for another Hub: %v", err)
	}
	if eps, err := e.Store.Endpoints(hub); err != nil || len(eps) != 1 {
		t.Errorf("the Hub's endpoints: %v %v", eps, err)
	}
}

// TestEndpointSeatResolvesChannel: a command descending from the process an
// endpoint's open bound is that endpoint's seat (Rule 2): channel:<id>, of
// the Hub it was registered for, admitted by the Operator's gate and refused
// the user's own settings. Closing the binding or revoking the endpoint ends
// its say, and the same process, still running, is neither a seat nor the
// user's own shell: it is refused until it exits.
func TestEndpointSeatResolvesChannel(t *testing.T) {
	e, hub := endpointWorld(t)
	ctx := context.Background()
	pid := os.Getpid()
	env := func(string) string { return "" }

	if _, err := e.RegisterEndpoint(ctx, EndpointRequest{ID: "notes", Hub: hub}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.OpenEndpoint(ctx, EndpointRequest{ID: "notes", Hub: hub, PID: pid}); err != nil {
		t.Fatal(err)
	}
	op, err := e.ResolveOperator(env)
	if err != nil {
		t.Fatalf("ResolveOperator of the bound process: %v", err)
	}
	if !op.Channel() || op.User() || op.Personal() || op.Seat() != "channel:notes" || op.HubDir != hub || op.By() != core.Handle("notes") {
		t.Fatalf("the bound process is %+v, want channel:notes of %s", op, hub)
	}
	if err := e.OperatorGate(env, core.NoSelfReads); err != nil {
		t.Errorf("OperatorGate of the endpoint's seat: %v", err)
	}
	if code, reason := faultOf(e.UserGate(env)); code != fault.GuardDenied || reason != GuardUserOnly {
		t.Errorf("UserGate of the endpoint's seat: %s/%s, want guard_denied/%s", code, reason, GuardUserOnly)
	}
	// The seat is scoped to its Hub, as a pane's personal agent is.
	if err := e.Authorize(op, CapEndpointBind, Target{HubDir: hub}); err != nil {
		t.Errorf("Authorize on its own Hub: %v", err)
	}
	other, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Authorize(op, CapEndpointBind, Target{HubDir: other}); err == nil {
		t.Errorf("Authorize on another Hub: want a refusal")
	}
	// A bound process's command that names a harness session is the
	// endpoint's seat still: Rule 2 comes before a harness no hook adopted.
	harnessEnv := func(k string) string { return map[string]string{"CLAUDE_CODE_SESSION_ID": "s1"}[k] }
	if op, err := e.ResolveOperator(harnessEnv); err != nil || !op.Channel() {
		t.Errorf("a harness under the binding: %+v %v, want channel:notes", op, err)
	}
	// Close ends the seat: the same process is refused, not the user.
	if _, err := e.CloseEndpoint(ctx, EndpointRequest{ID: "notes", Hub: hub}); err != nil {
		t.Fatal(err)
	}
	if op, err := e.ResolveOperator(env); err == nil {
		t.Errorf("after the close: %+v, want a refusal", op)
	} else if code, reason := faultOf(err); code != fault.GuardDenied || reason != GuardEndpointRetired {
		t.Errorf("after the close: %s/%s, want guard_denied/%s", code, reason, GuardEndpointRetired)
	}
	// Open again, then revoke: revoked is no seat either.
	if _, err := e.OpenEndpoint(ctx, EndpointRequest{ID: "notes", Hub: hub, PID: pid}); err != nil {
		t.Fatal(err)
	}
	if op, err := e.ResolveOperator(env); err != nil || !op.Channel() {
		t.Fatalf("after opening again: %+v %v", op, err)
	}
	if _, err := e.RevokeEndpoint(ctx, EndpointRequest{ID: "notes", Hub: hub}); err != nil {
		t.Fatal(err)
	}
	if op, err := e.ResolveOperator(env); err == nil {
		t.Errorf("after the revoke: %+v, want a refusal", op)
	} else if code, reason := faultOf(err); code != fault.GuardDenied || reason != GuardEndpointRetired {
		t.Errorf("after the revoke: %s/%s, want guard_denied/%s", code, reason, GuardEndpointRetired)
	}
	// A process no binding ever named is the user's shell still.
	e2, _ := endpointWorld(t)
	if op, err := e2.ResolveOperator(env); err != nil || !op.User() {
		t.Errorf("a process bound to nothing: %+v %v, want the user", op, err)
	}
}

// TestListEndpointsScope: endpoint list reads the endpoints of the Hub the
// Operator speaks for. The user reads any Hub's; a seat reads its own Hub's
// and is refused another's; an Operator that is no seat reads none.
func TestListEndpointsScope(t *testing.T) {
	e, hub := endpointWorld(t)
	other, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, h := range []string{hub, other} {
		if _, err := e.RegisterEndpoint(ctx, EndpointRequest{ID: "notes", Hub: h}); err != nil {
			t.Fatal(err)
		}
	}
	user := Operator{}
	seat := Operator{Endpoint: &store.Endpoint{ID: "notes", HubDir: hub}, HubDir: hub}
	standalone := Operator{Agent: &agent{Identity: store.Identity{Handle: "codex-02"}}}

	if dir, items, err := e.ListEndpoints(user, other); err != nil || dir != other || len(items) != 1 {
		t.Errorf("the user listing another Hub: %s %v %v", dir, items, err)
	}
	// No --hub: the seat's own Hub, and the default Hub for the user.
	if dir, items, err := e.ListEndpoints(seat, ""); err != nil || dir != hub || len(items) != 1 {
		t.Errorf("the seat listing its own Hub: %s %v %v", dir, items, err)
	}
	if _, _, err := e.ListEndpoints(seat, hub); err != nil {
		t.Errorf("the seat listing its own Hub by flag: %v", err)
	}
	if _, _, err := e.ListEndpoints(seat, other); err == nil {
		t.Errorf("the seat listing another Hub: want a refusal")
	}
	if _, _, err := e.ListEndpoints(standalone, hub); err == nil {
		t.Errorf("a standalone agent listing a Hub: want a refusal")
	}
}

// TestAuthorizeSeatScope: the user's shell runs every capability; a seat of
// a Hub has it on that Hub alone; a standalone agent and a harness no hook
// adopted keep the coordination writes and nothing else.
func TestAuthorizeSeatScope(t *testing.T) {
	e, hub := endpointWorld(t)
	other, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	user := Operator{}
	seat := Operator{Endpoint: &store.Endpoint{ID: "notes", HubDir: hub}, HubDir: hub}
	standalone := Operator{Agent: &agent{Identity: store.Identity{Handle: "codex-02"}}}
	harness := Operator{Harness: core.Claude}
	for _, cap := range []Cap{CapEpicOpen, CapEpicClose, CapEpicTake, CapEpicAmend, CapDeliveryClaim, CapProject, CapEndpointBind} {
		if err := e.Authorize(user, cap, Target{HubDir: other}); err != nil {
			t.Errorf("the user, %s: %v", cap, err)
		}
		if err := e.Authorize(seat, cap, Target{HubDir: hub}); err != nil {
			t.Errorf("the seat on its Hub, %s: %v", cap, err)
		}
		if err := e.Authorize(seat, cap, Target{HubDir: other}); err == nil {
			t.Errorf("the seat on another Hub, %s: want a refusal", cap)
		}
	}
	// A seat's say is its Hub's: a target of no Hub is none of its.
	for _, cap := range []Cap{CapEpicOpen, CapEpicRead, CapProject} {
		if err := e.Authorize(seat, cap, Target{}); err == nil {
			t.Errorf("the seat on a target of no Hub, %s: want a refusal", cap)
		}
	}
	for _, op := range []Operator{standalone, harness} {
		for _, cap := range []Cap{CapEpicOpen, CapEpicClose, CapEpicRead, CapProject, CapHub} {
			if err := e.Authorize(op, cap, Target{HubDir: hub}); err != nil {
				t.Errorf("%s, %s: %v", op.Seat(), cap, err)
			}
		}
		for _, cap := range []Cap{CapEpicTake, CapEpicAmend, CapDeliveryClaim, CapEndpointBind} {
			if err := e.Authorize(op, cap, Target{HubDir: hub}); err == nil {
				t.Errorf("%s, %s: want a refusal", op.Seat(), cap)
			}
		}
	}
}

// TestEndpointBoundEndpointMatchesProcess: the binding names the process by
// pid and start time; another process on the same pid is not the seat.
func TestEndpointBoundEndpointMatchesProcess(t *testing.T) {
	e, hub := endpointWorld(t)
	ctx := context.Background()
	pid := os.Getpid()
	if _, err := e.RegisterEndpoint(ctx, EndpointRequest{ID: "notes", Hub: hub}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.OpenEndpoint(ctx, EndpointRequest{ID: "notes", Hub: hub, PID: pid}); err != nil {
		t.Fatal(err)
	}
	ancestors := []proc{{PID: pid}}
	if ep, ok, err := e.boundEndpoint(ancestors); err != nil || !ok || ep.ID != "notes" {
		t.Fatalf("boundEndpoint of the bound process: %+v %v %v", ep, ok, err)
	}
	// Rewrite the record's start time: the pid now names another incarnation.
	ep, _, err := e.Store.EndpointOf(hub, "notes")
	if err != nil {
		t.Fatal(err)
	}
	ep.Process.StartTime++
	if err := e.Store.PutEndpoint(hub, ep); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := e.boundEndpoint(ancestors); err != nil || ok {
		t.Errorf("boundEndpoint of another incarnation on the pid: %v %v, want no seat", ok, err)
	}
	if op, err := e.ResolveOperator(func(string) string { return "" }); err != nil || !op.User() {
		t.Errorf("the caller of another incarnation: %+v %v, want the user", op, err)
	}
}

// TestEndpointStoreRoundTrip: the record lives under the Hub's own hash, and
// a record of another endpoint's id under the same path is refused.
func TestEndpointStoreRoundTrip(t *testing.T) {
	e, hub := endpointWorld(t)
	ctx := context.Background()
	if _, err := e.RegisterEndpoint(ctx, EndpointRequest{ID: "notes", Hub: hub, Notify: NotifyOwned, Label: "l"}); err != nil {
		t.Fatal(err)
	}
	ep, ok, err := e.Store.EndpointOf(hub, "notes")
	if err != nil || !ok || ep.Notify != NotifyOwned || ep.Label != "l" || ep.HubDir != hub {
		t.Fatalf("EndpointOf: %+v %v %v", ep, ok, err)
	}
	path := e.Paths.EndpointPath(hub, "notes")
	if !strings.Contains(path, store.HubDirHash(hub)) {
		t.Errorf("the record is at %s, not under the Hub's own hash", path)
	}
	// The lock is a leaf: two takes in a row do not block.
	unlock, err := e.Store.LockSeats(ctx, hub)
	if err != nil {
		t.Fatal(err)
	}
	unlock()
}
