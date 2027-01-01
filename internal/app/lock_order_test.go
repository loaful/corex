package app

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const (
	repoModulePath = "github.com/loaful/corex"
	repoFsutilPath = repoModulePath + "/internal/fsutil"
)

// knownFlockSites maps every production function or method that calls
// fsutil.Flock, fsutil.FlockShared, or fsutil.FlockDir directly to its
// logical lock domain. Any new production flock call site fails the test
// until it is classified here and verified acyclic.
var knownFlockSites = map[string]string{
	"(" + repoModulePath + "/internal/store.Store).LockSupervisor":    "supervisor",
	"(" + repoModulePath + "/internal/store.Store).LockLifecycle":     "lifecycle",
	"(" + repoModulePath + "/internal/store.Store).LockHandle":        "handle",
	"(" + repoModulePath + "/internal/store.Store).LockPane":          "pane",
	"(" + repoModulePath + "/internal/store.Store).LockEpicOpening":   "epic_opening",
	"(" + repoModulePath + "/internal/store.Store).AwaitEpicOpenings": "epic_opening",
	"(" + repoModulePath + "/internal/store.Store).LockLedger":        "ledger",
	"(" + repoModulePath + "/internal/store.Store).LockInject":        "inject",
	"(" + repoModulePath + "/internal/store.Store).LockHealth":        "health",
	"(" + repoModulePath + "/internal/store.Store).LockEpicLifecycle": "epic_lifecycle",
	// The Epic's one state record is locked per Epic; a publish takes the
	// journal lock of a Hub inside it and does file I/O to that journal alone,
	// so nothing takes a state lock while holding a journal lock.
	"(" + repoModulePath + "/internal/store.Store).LockEpicState":  "epic_state",
	"(" + repoModulePath + "/internal/store.Store).LockHubJournal": "hub_journal",
	"(" + repoModulePath + "/internal/store.Store).LockEpicStop":   "epic_stop",
	// The stop's own short transition (set, clear, and the record of the
	// clear) is a leaf: held for file I/O alone, never LockEpicStop itself.
	"(" + repoModulePath + "/internal/store.Store).lockStopChange": "epic_stop_change",
	"(" + repoModulePath + "/internal/store.Store).LockConsume":    "consume",
	"(" + repoModulePath + "/internal/store.Store).UpdateTurn":     "turn",
	"(" + repoModulePath + "/internal/store.Store).LockNotify":     "notify",
	// One delivery of a revision's notice to the Epic's lead at a time: held
	// over the read of its delivery record, the send, and the record of the
	// message amq gave it. Nothing but reads, the inbox's own leaf, and the
	// send's provenance records are taken inside it.
	"(" + repoModulePath + "/internal/store.Store).LockGrantNotice": "grant_notice",
	"(" + repoModulePath + "/internal/store.Store).LockView":        "view",
	"(" + repoModulePath + "/internal/store.Store).AppendHubInbox":  "hub_inbox",
	"(" + repoModulePath + "/internal/store.Store).LockHubInboxOp":  "hub_inbox_op",
	// A lock-free Hub inbox read try-locks inbox.lock (never waiting) to
	// index a log that ran ahead of its index; like an append it holds the
	// leaf for file I/O alone.
	repoModulePath + "/internal/store.indexHubInbox": "hub_inbox",
	// The first reads of a Hub inbox whose store id is not settled take
	// inbox.lock to settle it: hub.json and the log's first line alone.
	"(" + repoModulePath + "/internal/store.Store).hubInboxStore": "hub_inbox",
	// One keeper of a Hub's projects at a time, and one that waits for it, which
	// lets go of its place before it takes any other lock. The record of an
	// opening is a leaf, held for one read, change, and write.
	"(" + repoModulePath + "/internal/store.Store).LockProjectKeeper":     "desk_keeper",
	"(" + repoModulePath + "/internal/store.Store).LockNextProjectKeeper": "desk_keeper_next",
	"(" + repoModulePath + "/internal/store.Store).UpdateProjectOpening":  "desk_opening",
	"(" + repoModulePath + "/internal/store.Store).LockConsult":           "consult",
	// A Hub's seats (its endpoints): held for one read, change, and write of
	// a seat record, and by the claim of a channel seat across the commit of
	// the claim, so the binding the claim names is still the binding when the
	// claim is written. Nothing but an Epic's state lock is taken inside it.
	"(" + repoModulePath + "/internal/store.Store).LockSeats":      "seats",
	"(" + repoModulePath + "/internal/store.Store).LockConsultOp":  "consult_op",
	"(" + repoModulePath + "/internal/store.Paths).lockStateStamp": "state_stamp",
	"(" + repoModulePath + "/internal/app.Env).sweepIfDue":         "roster_sweep",
	// One delivery of an ACP session's messages at a time, across the
	// processes that serve it: held over the Epic's open, a send, and a stop.
	"(" + repoModulePath + "/internal/store.Store).LockACPDelivery":  "acp_delivery",
	"(" + repoModulePath + "/internal/store.Store).UpdateACPSession": "acp_session",
	repoModulePath + "/internal/amq.lockRegistry":                    "amq_registry",
	"(" + repoModulePath + "/internal/trust.Gate).withLock":          "trust",
	repoModulePath + "/internal/delivery.lockReceipts":               "delivery_receipts",
	// Every capped log append or open holds its logs directory for one
	// stat, rename, and write: a leaf.
	repoModulePath + "/internal/logs.withLock": "logs",
}

// TestFlockLockOrderAcyclic statically parses and type-checks every non-test
// Go package in the repository using only the Go standard library, discovers
// every fsutil.Flock / FlockShared / FlockDir acquisition and wrapper, extracts
// all nested L_outer -> L_inner lock-acquisition edges across the interprocedural
// call graph (including interface dispatch, closures, callbacks, and deferred
// unlock scopes), and proves the resulting lock-order graph is a strict DAG.
func TestFlockLockOrderAcyclic(t *testing.T) {
	t.Run("Repository", func(t *testing.T) {
		repoRoot, err := filepath.Abs("../..")
		if err != nil {
			t.Fatal(err)
		}
		prog, err := loadRepoProgram(repoRoot, repoModulePath)
		if err != nil {
			t.Fatal(err)
		}
		if rawViolations, err := scanAllDiskGoFilesForBypassFlocks(repoRoot, prog.loadedFiles()); err != nil {
			t.Fatal(err)
		} else if len(rawViolations) > 0 {
			t.Fatalf("raw or build-tagged bypass flock call(s) found:\n%s", strings.Join(rawViolations, "\n"))
		}
		res, err := analyzeLockOrder(prog, repoFsutilPath, knownFlockSites)
		if err != nil {
			t.Fatal(err)
		}

		if len(res.RawFlockViolations) > 0 {
			t.Errorf("direct syscall/unix Flock references outside internal/fsutil:\n%s", strings.Join(res.RawFlockViolations, "\n"))
		}
		if len(res.PrimitiveEscapes) > 0 {
			t.Errorf("escaped fsutil.Flock* function-value reference(s) outside direct calls:\n%s", strings.Join(res.PrimitiveEscapes, "\n"))
		}
		if len(res.UnresolvedLockReturns) > 0 {
			t.Errorf("unresolved indirect call(s) returning func() unlock candidate:\n%s", strings.Join(res.UnresolvedLockReturns, "\n"))
		}
		if len(res.UnresolvedCleanupCalls) > 0 {
			t.Errorf("unresolved call(s) inside returned lock-cleanup closure(s):\n%s", strings.Join(res.UnresolvedCleanupCalls, "\n"))
		}
		if len(res.UntransferredLocks) > 0 {
			t.Errorf("live lock(s) escaped function without unlock or tracked return ownership:\n%s", strings.Join(res.UntransferredLocks, "\n"))
		}
		if len(res.UnclassifiedSites) > 0 {
			t.Errorf("unclassified fsutil.Flock* call site(s) — add to knownFlockSites and verify lock order:\n%s", strings.Join(res.UnclassifiedSites, "\n"))
		}
		if len(res.MissingKnownSites) > 0 {
			t.Errorf("stale knownFlockSites entries with no matching fsutil.Flock* call:\n%s", strings.Join(res.MissingKnownSites, "\n"))
		}
		if len(res.DuplicateKnownSites) > 0 {
			t.Errorf("known flock wrapper acquired fsutil.Flock* more than once — classify each lock site distinctly:\n%s", strings.Join(res.DuplicateKnownSites, "\n"))
		}
		if len(res.Sites) != len(knownFlockSites) {
			t.Errorf("discovered %d production fsutil.Flock* sites, want %d", len(res.Sites), len(knownFlockSites))
		}

		// Sanity-check that real nested lock edges were actually extracted so
		// the DAG check cannot pass vacuously on an empty graph.
		requiredEdges := [][2]string{
			{"epic_lifecycle", "lifecycle"},
			{"epic_lifecycle", "epic_opening"},
			{"epic_lifecycle", "handle"},
			{"epic_lifecycle", "hub_inbox"},
			{"epic_lifecycle", "trust"},
			{"epic_opening", "lifecycle"},
			{"handle", "lifecycle"},
			{"handle", "amq_registry"},
			{"handle", "ledger"},
			{"lifecycle", "ledger"},
			{"hub_inbox_op", "hub_inbox"},
			{"hub_inbox_op", "handle"},
			{"hub_inbox_op", "epic_lifecycle"},
			{"epic_stop", "epic_lifecycle"},
			{"roster_sweep", "handle"},
			{"supervisor", "inject"},
			{"supervisor", "health"},
			{"inject", "lifecycle"},
			{"inject", "ledger"},
			{"consume", "lifecycle"},
			{"notify", "handle"},
		}
		for _, want := range requiredEdges {
			if _, ok := res.Edges[lockEdgeKey{Outer: want[0], Inner: want[1]}]; !ok {
				t.Errorf("expected real lock-order edge %s -> %s was not extracted", want[0], want[1])
			}
		}

		for _, key := range sortedEdgeKeys(res.Edges) {
			t.Logf("edge %s -> %s  (%s)", key.Outer, key.Inner, res.Edges[key])
		}

		if cycles := res.FindCycles(); len(cycles) > 0 {
			var buf strings.Builder
			for i, c := range cycles {
				fmt.Fprintf(&buf, "cycle #%d: %s\n", i+1, strings.Join(c.Domains, " -> "))
				for _, step := range c.Witnesses {
					fmt.Fprintf(&buf, "  %s\n", step)
				}
			}
			t.Fatalf("flock lock-order graph contains cycle(s):\n%s", buf.String())
		}

		if order, ok := res.TopologicalOrder(); !ok {
			t.Fatalf("expected topological order for acyclic graph")
		} else {
			t.Logf("verified %d flock sites across %d lock domains, %d edges, topological order: %s",
				len(res.Sites), len(res.Domains()), len(res.Edges), strings.Join(order, " -> "))
		}
	})

	t.Run("SyntheticDirectTwoLockCycle", func(t *testing.T) {
		res := analyzeSynthetic(t, map[string]map[string]string{
			"example/app": {
				"app.go": `package app
import (
	"context"
	"example/fsutil"
)
func lockA(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "a") }
func lockB(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "b") }

func ab(ctx context.Context) error {
	ua, err := lockA(ctx)
	if err != nil { return err }
	defer ua()
	ub, err := lockB(ctx)
	if err != nil { return err }
	defer ub()
	return nil
}

func ba(ctx context.Context) error {
	ub, err := lockB(ctx)
	if err != nil { return err }
	defer ub()
	ua, err := lockA(ctx)
	if err != nil { return err }
	defer ua()
	return nil
}
`,
			},
		}, map[string]string{
			"example/app.lockA": "A",
			"example/app.lockB": "B",
		})
		cycles := res.FindCycles()
		if len(cycles) == 0 {
			t.Fatalf("expected A -> B -> A cycle, got none (edges: %v)", sortedEdgeKeys(res.Edges))
		}
		if !hasCycleContaining(cycles, "A", "B") {
			t.Fatalf("expected cycle containing A and B, got %+v", cycles)
		}
	})

	t.Run("SyntheticThreeLockInterproceduralInterfaceCycle", func(t *testing.T) {
		res := analyzeSynthetic(t, map[string]map[string]string{
			"example/app": {
				"app.go": `package app
import (
	"context"
	"example/fsutil"
)
type Runner interface {
	Run(ctx context.Context) error
}
type Concrete struct{}
func (Concrete) Run(ctx context.Context) error {
	u, err := lockA(ctx)
	if err != nil { return err }
	defer u()
	return nil
}
func lockA(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "a") }
func lockB(ctx context.Context) (func(), error) { return fsutil.FlockShared(ctx, "b") }
func lockC(ctx context.Context) (func(), error) { return fsutil.FlockDir(ctx, "c") }

func step1(ctx context.Context) error {
	u, err := lockA(ctx)
	if err != nil { return err }
	defer u()
	return helperB(ctx)
}
func helperB(ctx context.Context) error {
	u, err := lockB(ctx)
	if err != nil { return err }
	defer u()
	return helperC(ctx, Concrete{})
}
func helperC(ctx context.Context, r Runner) error {
	u, err := lockC(ctx)
	if err != nil { return err }
	defer u()
	return r.Run(ctx)
}
`,
			},
		}, map[string]string{
			"example/app.lockA": "A",
			"example/app.lockB": "B",
			"example/app.lockC": "C",
		})
		cycles := res.FindCycles()
		if !hasCycleContaining(cycles, "A", "B", "C") {
			t.Fatalf("expected 3-lock cycle A->B->C->A through interface dispatch, got %+v (edges: %v)", cycles, sortedEdgeKeys(res.Edges))
		}
	})

	t.Run("SyntheticSelfDeadlockAndDeferInLoop", func(t *testing.T) {
		resNested := analyzeSynthetic(t, map[string]map[string]string{
			"example/app": {
				"app.go": `package app
import (
	"context"
	"example/fsutil"
)
func lockA(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "a") }
func outer(ctx context.Context) error {
	u, err := lockA(ctx)
	if err != nil { return err }
	defer u()
	return inner(ctx)
}
func inner(ctx context.Context) error {
	u, err := lockA(ctx)
	if err != nil { return err }
	defer u()
	return nil
}
`,
			},
		}, map[string]string{"example/app.lockA": "A"})
		if !hasCycleContaining(resNested.FindCycles(), "A") {
			t.Fatalf("expected self-deadlock A->A from nested call, got edges %v", sortedEdgeKeys(resNested.Edges))
		}

		resLoop := analyzeSynthetic(t, map[string]map[string]string{
			"example/app": {
				"app.go": `package app
import (
	"context"
	"example/fsutil"
)
func lockA(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "a") }
func badLoop(ctx context.Context, xs []int) error {
	for range xs {
		u, err := lockA(ctx)
		if err != nil { return err }
		defer u()
	}
	return nil
}
`,
			},
		}, map[string]string{"example/app.lockA": "A"})
		if !hasCycleContaining(resLoop.FindCycles(), "A") {
			t.Fatalf("expected self-deadlock A->A from defer unlock inside loop, got edges %v", sortedEdgeKeys(resLoop.Edges))
		}
	})

	t.Run("SyntheticClosureCallbackCycle", func(t *testing.T) {
		res := analyzeSynthetic(t, map[string]map[string]string{
			"example/app": {
				"app.go": `package app
import (
	"context"
	"example/fsutil"
)
func lockA(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "a") }
func withBForward(ctx context.Context, fn func() error) error {
	return withB(ctx, fn)
}
func withB(ctx context.Context, fn func() error) error {
	u, err := fsutil.Flock(ctx, "b")
	if err != nil { return err }
	defer u()
	return fn()
}
func caller(ctx context.Context) error {
	ua, err := lockA(ctx)
	if err != nil { return err }
	defer ua()
	return withBForward(ctx, func() error { return nil })
}
func badCallback(ctx context.Context) error {
	return withBForward(ctx, func() error {
		ua, err := lockA(ctx)
		if err != nil { return err }
		defer ua()
		return nil
	})
}
`,
			},
		}, map[string]string{
			"example/app.lockA": "A",
			"example/app.withB": "B",
		})
		if !hasCycleContaining(res.FindCycles(), "A", "B") {
			t.Fatalf("expected A->B->A cycle through forwarded callback closure, got %+v (edges: %v)", res.FindCycles(), sortedEdgeKeys(res.Edges))
		}
	})

	t.Run("SyntheticDeferClosureCycle", func(t *testing.T) {
		res := analyzeSynthetic(t, map[string]map[string]string{
			"example/app": {
				"app.go": `package app
import (
	"context"
	"example/fsutil"
)
func lockA(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "a") }
func lockB(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "b") }

func abViaDeferLIFO(ctx context.Context) error {
	ua, err := lockA(ctx)
	if err != nil { return err }
	defer ua()
	// Runs BEFORE ua() in LIFO defer order, so B is acquired while A is still held.
	defer func() {
		if ub, err := lockB(ctx); err == nil {
			ub()
		}
	}()
	return nil
}

func ba(ctx context.Context) error {
	ub, err := lockB(ctx)
	if err != nil { return err }
	defer ub()
	ua, err := lockA(ctx)
	if err != nil { return err }
	defer ua()
	return nil
}
`,
			},
		}, map[string]string{
			"example/app.lockA": "A",
			"example/app.lockB": "B",
		})
		if !hasCycleContaining(res.FindCycles(), "A", "B") {
			t.Fatalf("expected A->B->A cycle via LIFO defer closure, got %+v (edges: %v)", res.FindCycles(), sortedEdgeKeys(res.Edges))
		}
	})

	t.Run("SyntheticUnclassifiedFlockSite", func(t *testing.T) {
		res := analyzeSynthetic(t, map[string]map[string]string{
			"example/app": {
				"app.go": `package app
import (
	"context"
	"example/fsutil"
)
func lockKnown(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "k") }
func lockMystery(ctx context.Context) (func(), error) { return fsutil.FlockDir(ctx, "m") }
`,
			},
		}, map[string]string{
			"example/app.lockKnown": "known",
		})
		if len(res.UnclassifiedSites) != 1 || !strings.Contains(res.UnclassifiedSites[0], "lockMystery") {
			t.Fatalf("expected unclassified site for lockMystery, got %v", res.UnclassifiedSites)
		}
	})

	t.Run("SyntheticEarlyUnlockAndCorrelatedBranchAcyclic", func(t *testing.T) {
		res := analyzeSynthetic(t, map[string]map[string]string{
			"example/app": {
				"app.go": `package app
import (
	"context"
	"example/fsutil"
)
func lockA(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "a") }
func lockB(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "b") }

func sequential(ctx context.Context) error {
	ua, err := lockA(ctx)
	if err != nil { return err }
	ua()
	ub, err := lockB(ctx)
	if err != nil { return err }
	ub()
	ua2, err := lockA(ctx)
	if err != nil { return err }
	defer ua2()
	return nil
}

func correlated(ctx context.Context, hasOp bool) error {
	var rec *int
	release := func() {}
	defer func() { release() }()
	if hasOp {
		u, err := lockA(ctx)
		if err != nil { return err }
		release = u
		v := 1
		rec = &v
	}
	if rec != nil {
		ub, err := lockB(ctx)
		if err != nil { return err }
		ub()
		release()
		release = func() {}
	} else {
		u, err := lockA(ctx)
		if err != nil { return err }
		u()
	}
	u, err := lockA(ctx)
	if err != nil { return err }
	defer u()
	return nil
}
`,
			},
		}, map[string]string{
			"example/app.lockA": "A",
			"example/app.lockB": "B",
		})
		if cycles := res.FindCycles(); len(cycles) > 0 {
			t.Fatalf("expected acyclic graph after early unlock and correlated branches, got %+v (edges: %v)", cycles, sortedEdgeKeys(res.Edges))
		}
		if _, ok := res.Edges[lockEdgeKey{Outer: "A", Inner: "B"}]; !ok {
			t.Fatalf("expected correlated branch to still extract real edge A -> B, got %v", sortedEdgeKeys(res.Edges))
		}
	})

	// S4-1 negative controls: return-expression acquisition under live lock,
	// interface-dispatched lock returner, local function alias lock returner,
	// wrapper internal acquisition + caller ownership transfer, and unresolved
	// indirect func()-returning call rejection.
	t.Run("SyntheticReturnExprAndIndirectLockReturners", func(t *testing.T) {
		t.Run("ReturnExprAcquiresSecondLockUnderDeferredFirst", func(t *testing.T) {
			res := analyzeSynthetic(t, map[string]map[string]string{
				"example/app": {
					"app.go": `package app
import (
	"context"
	"example/fsutil"
)
func lockA(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "a") }
func lockB(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "b") }

func abReturn(ctx context.Context) (func(), error) {
	ua, err := lockA(ctx)
	if err != nil { return nil, err }
	defer ua()
	return lockB(ctx)
}

func ba(ctx context.Context) error {
	ub, err := lockB(ctx)
	if err != nil { return err }
	defer ub()
	ua, err := lockA(ctx)
	if err != nil { return err }
	defer ua()
	return nil
}
`,
				},
			}, map[string]string{
				"example/app.lockA": "A",
				"example/app.lockB": "B",
			})
			if !hasCycleContaining(res.FindCycles(), "A", "B") {
				t.Fatalf("expected A->B->A cycle from `return lockB(ctx)` under live A, got %+v (edges: %v)", res.FindCycles(), sortedEdgeKeys(res.Edges))
			}
		})

		t.Run("InterfaceMethodReturningLock", func(t *testing.T) {
			res := analyzeSynthetic(t, map[string]map[string]string{
				"example/app": {
					"app.go": `package app
import (
	"context"
	"example/fsutil"
)
type Locker interface {
	Lock(ctx context.Context) (func(), error)
}
type ConcreteA struct{}
func (ConcreteA) Lock(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "a") }
func lockB(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "b") }

func abViaIface(ctx context.Context, l Locker) error {
	ua, err := l.Lock(ctx)
	if err != nil { return err }
	defer ua()
	ub, err := lockB(ctx)
	if err != nil { return err }
	defer ub()
	return nil
}

func ba(ctx context.Context) error {
	ub, err := lockB(ctx)
	if err != nil { return err }
	defer ub()
	ua, err := ConcreteA{}.Lock(ctx)
	if err != nil { return err }
	defer ua()
	return nil
}
`,
				},
			}, map[string]string{
				"(example/app.ConcreteA).Lock": "A",
				"example/app.lockB":            "B",
			})
			if !hasCycleContaining(res.FindCycles(), "A", "B") {
				t.Fatalf("expected A->B->A cycle through interface method returning unlock, got %+v (edges: %v)", res.FindCycles(), sortedEdgeKeys(res.Edges))
			}
		})

		t.Run("LocalAliasReturningLock", func(t *testing.T) {
			res := analyzeSynthetic(t, map[string]map[string]string{
				"example/app": {
					"app.go": `package app
import (
	"context"
	"example/fsutil"
)
func lockA(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "a") }
func lockB(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "b") }

func abViaAlias(ctx context.Context) error {
	acquireA := lockA
	ua, err := acquireA(ctx)
	if err != nil { return err }
	defer ua()
	ub, err := lockB(ctx)
	if err != nil { return err }
	defer ub()
	return nil
}

func ba(ctx context.Context) error {
	ub, err := lockB(ctx)
	if err != nil { return err }
	defer ub()
	ua, err := lockA(ctx)
	if err != nil { return err }
	defer ua()
	return nil
}
`,
				},
			}, map[string]string{
				"example/app.lockA": "A",
				"example/app.lockB": "B",
			})
			if !hasCycleContaining(res.FindCycles(), "A", "B") {
				t.Fatalf("expected A->B->A cycle through local alias of lock returner, got %+v (edges: %v)", res.FindCycles(), sortedEdgeKeys(res.Edges))
			}
		})

		t.Run("WrapperInternalLockPlusReturnedLock", func(t *testing.T) {
			res := analyzeSynthetic(t, map[string]map[string]string{
				"example/app": {
					"app.go": `package app
import (
	"context"
	"example/fsutil"
)
func lockA(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "a") }
func lockB(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "b") }
func lockC(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "c") }

func wrapAThenReturnB(ctx context.Context) (func(), error) {
	ua, err := lockA(ctx)
	if err != nil { return nil, err }
	ua()
	return lockB(ctx)
}

func callerHoldingC(ctx context.Context) error {
	uc, err := lockC(ctx)
	if err != nil { return err }
	defer uc()
	ub, err := wrapAThenReturnB(ctx)
	if err != nil { return err }
	defer ub()
	return nil
}

func reverseAtoC(ctx context.Context) error {
	ua, err := lockA(ctx)
	if err != nil { return err }
	defer ua()
	uc, err := lockC(ctx)
	if err != nil { return err }
	defer uc()
	return nil
}
`,
				},
			}, map[string]string{
				"example/app.lockA": "A",
				"example/app.lockB": "B",
				"example/app.lockC": "C",
			})
			if !hasCycleContaining(res.FindCycles(), "A", "C") {
				t.Fatalf("expected C->A->C cycle from wrapper's internal lock effect under C, got %+v (edges: %v)", res.FindCycles(), sortedEdgeKeys(res.Edges))
			}
		})

		t.Run("UnresolvedIndirectLockReturnerRejected", func(t *testing.T) {
			res := analyzeSynthetic(t, map[string]map[string]string{
				"example/app": {
					"app.go": `package app
import (
	"context"
	"example/fsutil"
)
func lockA(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "a") }
func dynamicAcquire(ctx context.Context, fn func(context.Context) (func(), error)) error {
	u, err := fn(ctx)
	if err != nil { return err }
	defer u()
	return nil
}
`,
				},
			}, map[string]string{
				"example/app.lockA": "A",
			})
			if len(res.UnresolvedLockReturns) == 0 {
				t.Fatalf("expected unresolved indirect func()-returning call to be rejected explicitly, got none")
			}
		})

		t.Run("ReturnedClosureWrappingUnlock", func(t *testing.T) {
			res := analyzeSynthetic(t, map[string]map[string]string{
				"example/app": {
					"app.go": `package app
import (
	"context"
	"example/fsutil"
)
func lockA(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "a") }
func lockB(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "b") }

func wrapped(ctx context.Context) (func(), error) {
	u, err := lockA(ctx)
	if err != nil { return nil, err }
	return func() { u() }, nil
}

func ab(ctx context.Context) error {
	ua, err := wrapped(ctx)
	if err != nil { return err }
	defer ua()
	ub, err := lockB(ctx)
	if err != nil { return err }
	defer ub()
	return nil
}

func ba(ctx context.Context) error {
	ub, err := lockB(ctx)
	if err != nil { return err }
	defer ub()
	ua, err := lockA(ctx)
	if err != nil { return err }
	defer ua()
	return nil
}
`,
				},
			}, map[string]string{
				"example/app.lockA": "A",
				"example/app.lockB": "B",
			})
			if _, ok := res.Edges[lockEdgeKey{Outer: "A", Inner: "B"}]; !ok {
				t.Fatalf("expected A -> B edge through returned closure wrapping unlock, got edges %v", sortedEdgeKeys(res.Edges))
			}
			if !hasCycleContaining(res.FindCycles(), "A", "B") {
				t.Fatalf("expected A -> B -> A cycle through returned closure wrapping unlock, got %+v (edges: %v)", res.FindCycles(), sortedEdgeKeys(res.Edges))
			}
		})

		t.Run("ReturnedClosureVarWrappingUnlock", func(t *testing.T) {
			res := analyzeSynthetic(t, map[string]map[string]string{
				"example/app": {
					"app.go": `package app
import (
	"context"
	"example/fsutil"
)
func lockA(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "a") }
func lockB(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "b") }

func wrappedVar(ctx context.Context) (func(), error) {
	u, err := lockA(ctx)
	if err != nil { return nil, err }
	rel := func() { u() }
	return rel, nil
}

func ab(ctx context.Context) error {
	ua, err := wrappedVar(ctx)
	if err != nil { return err }
	defer ua()
	ub, err := lockB(ctx)
	if err != nil { return err }
	defer ub()
	return nil
}

func ba(ctx context.Context) error {
	ub, err := lockB(ctx)
	if err != nil { return err }
	defer ub()
	ua, err := lockA(ctx)
	if err != nil { return err }
	defer ua()
	return nil
}
`,
				},
			}, map[string]string{
				"example/app.lockA": "A",
				"example/app.lockB": "B",
			})
			if !hasCycleContaining(res.FindCycles(), "A", "B") {
				t.Fatalf("expected A -> B -> A cycle through returned local closure var wrapping unlock, got %+v (edges: %v)", res.FindCycles(), sortedEdgeKeys(res.Edges))
			}
		})

		t.Run("UnsupportedStructOwnershipTransferFailsClosed", func(t *testing.T) {
			res := analyzeSynthetic(t, map[string]map[string]string{
				"example/app": {
					"app.go": `package app
import (
	"context"
	"example/fsutil"
)
type Guard struct { Unlock func() }
func lockA(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "a") }

func wrappedStruct(ctx context.Context) (Guard, error) {
	u, err := lockA(ctx)
	if err != nil { return Guard{}, err }
	return Guard{Unlock: u}, nil
}
`,
				},
			}, map[string]string{
				"example/app.lockA": "A",
			})
			if len(res.UntransferredLocks) == 0 {
				t.Fatalf("expected unsupported struct unlock ownership transfer to fail closed in UntransferredLocks, got none")
			}
		})

		t.Run("LeakedLockWithoutUnlockFailsClosed", func(t *testing.T) {
			res := analyzeSynthetic(t, map[string]map[string]string{
				"example/app": {
					"app.go": `package app
import (
	"context"
	"example/fsutil"
)
func lockA(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "a") }

func leakA(ctx context.Context) error {
	u, err := lockA(ctx)
	if err != nil { return err }
	_ = u
	return nil
}
`,
				},
			}, map[string]string{
				"example/app.lockA": "A",
			})
			if len(res.UntransferredLocks) == 0 {
				t.Fatalf("expected leaked lock without unlock to fail closed in UntransferredLocks, got none")
			}
		})

		t.Run("ForwardedReturnedCleanup", func(t *testing.T) {
			cases := []struct {
				name string
				body string
			}{
				{
					name: "DirectReturnForward",
					body: `
func forward(ctx context.Context) (func(), error) { return wrapped(ctx) }
func caller(ctx context.Context) error {
	u, err := forward(ctx)
	if err != nil { return err }
	defer u()
	return nil
}`,
				},
				{
					name: "LocalVarForward",
					body: `
func forward(ctx context.Context) (func(), error) {
	u, err := wrapped(ctx)
	if err != nil { return nil, err }
	return u, nil
}
func caller(ctx context.Context) error {
	u, err := forward(ctx)
	if err != nil { return err }
	defer u()
	return nil
}`,
				},
				{
					name: "NestedClosureForward",
					body: `
func forward(ctx context.Context) (func(), error) {
	u, err := wrapped(ctx)
	if err != nil { return nil, err }
	return func() { u() }, nil
}
func caller(ctx context.Context) error {
	u, err := forward(ctx)
	if err != nil { return err }
	defer u()
	return nil
}`,
				},
				{
					name: "InterfaceAndMultiHopForward",
					body: `
type Locker interface { Lock(ctx context.Context) (func(), error) }
type impl struct{}
func (impl) Lock(ctx context.Context) (func(), error) { return wrapped(ctx) }
func hop1(ctx context.Context, l Locker) (func(), error) { return l.Lock(ctx) }
func hop2(ctx context.Context, l Locker) (func(), error) {
	fn := hop1
	return fn(ctx, l)
}
func caller(ctx context.Context) error {
	u, err := hop2(ctx, impl{})
	if err != nil { return err }
	defer u()
	return nil
}`,
				},
			}

			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					src := `package app
import (
	"context"
	"example/fsutil"
)
func lockA(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "a") }
func lockB(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "b") }

func wrapped(ctx context.Context) (func(), error) {
	u, err := lockA(ctx)
	if err != nil { return nil, err }
	return func() {
		defer u()
		if v, err := lockB(ctx); err == nil {
			v()
		}
	}, nil
}

func ba(ctx context.Context) error {
	ub, err := lockB(ctx)
	if err != nil { return err }
	defer ub()
	ua, err := lockA(ctx)
	if err != nil { return err }
	defer ua()
	return nil
}
` + tc.body
					res := analyzeSynthetic(t, map[string]map[string]string{
						"example/app": {"app.go": src},
					}, map[string]string{
						"example/app.lockA": "A",
						"example/app.lockB": "B",
					})
					if _, ok := res.Edges[lockEdgeKey{Outer: "A", Inner: "B"}]; !ok {
						t.Fatalf("expected A -> B edge from forwarded returned cleanup closure, got edges %v", sortedEdgeKeys(res.Edges))
					}
					if !hasCycleContaining(res.FindCycles(), "A", "B") {
						t.Fatalf("expected A -> B -> A cycle from forwarded returned cleanup closure, got %+v (edges: %v)", res.FindCycles(), sortedEdgeKeys(res.Edges))
					}
					if len(res.UntransferredLocks) > 0 {
						t.Fatalf("unexpected UntransferredLocks: %v", res.UntransferredLocks)
					}
				})
			}
		})

		t.Run("ReturnedCleanupCapturesCallback", func(t *testing.T) {
			resolvedCases := []struct {
				name string
				src  string
			}{
				{
					name: "PreAssignedLocalCallbackForwarded",
					src: `package app
import (
	"context"
	"example/fsutil"
)
func lockA(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "a") }
func lockB(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "b") }

func wrapped(ctx context.Context) (func(), error) {
	u, err := lockA(ctx)
	if err != nil { return nil, err }
	next := func() {
		if v, err := lockB(ctx); err == nil {
			v()
		}
	}
	return func() {
		defer u()
		next()
	}, nil
}

func forward(ctx context.Context) (func(), error) { return wrapped(ctx) }

func caller(ctx context.Context) error {
	u, err := forward(ctx)
	if err != nil { return err }
	defer u()
	return nil
}

func ba(ctx context.Context) error {
	ub, err := lockB(ctx)
	if err != nil { return err }
	defer ub()
	ua, err := lockA(ctx)
	if err != nil { return err }
	defer ua()
	return nil
}
`,
				},
				{
					name: "PostAssignedMutatedLocalCallbackForwarded",
					src: `package app
import (
	"context"
	"example/fsutil"
)
func lockA(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "a") }
func lockB(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "b") }

func wrapped(ctx context.Context) (func(), error) {
	u, err := lockA(ctx)
	if err != nil { return nil, err }
	var next func()
	rel := func() {
		defer u()
		if next != nil {
			next()
		}
	}
	next = func() {
		if v, err := lockB(ctx); err == nil {
			v()
		}
	}
	return rel, nil
}

func forward(ctx context.Context) (func(), error) { return wrapped(ctx) }

func caller(ctx context.Context) error {
	u, err := forward(ctx)
	if err != nil { return err }
	defer u()
	return nil
}

func ba(ctx context.Context) error {
	ub, err := lockB(ctx)
	if err != nil { return err }
	defer ub()
	ua, err := lockA(ctx)
	if err != nil { return err }
	defer ua()
	return nil
}
`,
				},
				{
					name: "TransitiveNestedCallbackCaptureForwarded",
					src: `package app
import (
	"context"
	"example/fsutil"
)
func lockA(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "a") }
func lockB(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "b") }

func wrapped(ctx context.Context) (func(), error) {
	u, err := lockA(ctx)
	if err != nil { return nil, err }
	inner := func() {
		if v, err := lockB(ctx); err == nil {
			v()
		}
	}
	outer := func() { inner() }
	return func() {
		defer u()
		outer()
	}, nil
}

func forward(ctx context.Context) (func(), error) { return wrapped(ctx) }

func caller(ctx context.Context) error {
	u, err := forward(ctx)
	if err != nil { return err }
	defer u()
	return nil
}

func ba(ctx context.Context) error {
	ub, err := lockB(ctx)
	if err != nil { return err }
	defer ub()
	ua, err := lockA(ctx)
	if err != nil { return err }
	defer ua()
	return nil
}
`,
				},
				{
					name: "HelperPassedCapturedCallbackForwarded",
					src: `package app
import (
	"context"
	"example/fsutil"
)
func lockA(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "a") }
func lockB(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "b") }
func invoke(fn func()) { fn() }

func wrapped(ctx context.Context) (func(), error) {
	u, err := lockA(ctx)
	if err != nil { return nil, err }
	next := func() {
		if v, err := lockB(ctx); err == nil {
			v()
		}
	}
	return func() {
		defer u()
		invoke(next)
	}, nil
}

func forward(ctx context.Context) (func(), error) { return wrapped(ctx) }

func caller(ctx context.Context) error {
	u, err := forward(ctx)
	if err != nil { return err }
	defer u()
	return nil
}

func ba(ctx context.Context) error {
	ub, err := lockB(ctx)
	if err != nil { return err }
	defer ub()
	ua, err := lockA(ctx)
	if err != nil { return err }
	defer ua()
	return nil
}
`,
				},
				{
					name: "FactoryReturnedCallbackCapturedForwarded",
					src: `package app
import (
	"context"
	"example/fsutil"
)
func lockA(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "a") }
func lockB(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "b") }

func makeNext(ctx context.Context) func() {
	return func() {
		if v, err := lockB(ctx); err == nil {
			v()
		}
	}
}

func wrapped(ctx context.Context) (func(), error) {
	u, err := lockA(ctx)
	if err != nil { return nil, err }
	next := makeNext(ctx)
	return func() {
		defer u()
		next()
	}, nil
}

func forward(ctx context.Context) (func(), error) { return wrapped(ctx) }

func caller(ctx context.Context) error {
	u, err := forward(ctx)
	if err != nil { return err }
	defer u()
	return nil
}

func ba(ctx context.Context) error {
	ub, err := lockB(ctx)
	if err != nil { return err }
	defer ub()
	ua, err := lockA(ctx)
	if err != nil { return err }
	defer ua()
	return nil
}
`,
				},
				{
					name: "SyncOnceDoInsideReturnedCleanupForwarded",
					src: `package app
import (
	"context"
	"example/fsutil"
	"sync"
)
func lockA(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "a") }
func lockB(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "b") }

func wrapped(ctx context.Context) (func(), error) {
	u, err := lockA(ctx)
	if err != nil { return nil, err }
	next := func() {
		if v, err := lockB(ctx); err == nil {
			v()
		}
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			defer u()
			next()
		})
	}, nil
}

func forward(ctx context.Context) (func(), error) { return wrapped(ctx) }

func caller(ctx context.Context) error {
	u, err := forward(ctx)
	if err != nil { return err }
	defer u()
	return nil
}

func ba(ctx context.Context) error {
	ub, err := lockB(ctx)
	if err != nil { return err }
	defer ub()
	ua, err := lockA(ctx)
	if err != nil { return err }
	defer ua()
	return nil
}
`,
				},
			}

			for _, tc := range resolvedCases {
				t.Run(tc.name, func(t *testing.T) {
					res := analyzeSynthetic(t, map[string]map[string]string{
						"example/app": {"app.go": tc.src},
					}, map[string]string{
						"example/app.lockA": "A",
						"example/app.lockB": "B",
					})
					if _, ok := res.Edges[lockEdgeKey{Outer: "A", Inner: "B"}]; !ok {
						t.Fatalf("expected A -> B edge from captured callback inside forwarded returned cleanup, got edges %v", sortedEdgeKeys(res.Edges))
					}
					if !hasCycleContaining(res.FindCycles(), "A", "B") {
						t.Fatalf("expected A -> B -> A cycle, got %+v (edges: %v)", res.FindCycles(), sortedEdgeKeys(res.Edges))
					}
					if len(res.UnresolvedCleanupCalls) > 0 {
						t.Fatalf("unexpected UnresolvedCleanupCalls for resolved captured callback: %v", res.UnresolvedCleanupCalls)
					}
					if len(res.UntransferredLocks) > 0 {
						t.Fatalf("unexpected UntransferredLocks: %v", res.UntransferredLocks)
					}
				})
			}

			unresolvedCases := []struct {
				name string
				src  string
			}{
				{
					name: "UnresolvedCapturedParamFailsClosed",
					src: `package app
import (
	"context"
	"example/fsutil"
)
func lockA(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "a") }

func wrapped(ctx context.Context, cb func()) (func(), error) {
	u, err := lockA(ctx)
	if err != nil { return nil, err }
	return func() {
		defer u()
		cb()
	}, nil
}
`,
				},
				{
					name: "UnresolvedCapturedHelperParamFailsClosed",
					src: `package app
import (
	"context"
	"example/fsutil"
)
func lockA(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "a") }
func invoke(fn func()) { fn() }

func wrapped(ctx context.Context, cb func()) (func(), error) {
	u, err := lockA(ctx)
	if err != nil { return nil, err }
	return func() {
		defer u()
		invoke(cb)
	}, nil
}
`,
				},
				{
					name: "UnresolvedCapturedStructFieldFailsClosed",
					src: `package app
import (
	"context"
	"example/fsutil"
)
type hooks struct { cb func() }
func lockA(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "a") }

func wrapped(ctx context.Context, h hooks) (func(), error) {
	u, err := lockA(ctx)
	if err != nil { return nil, err }
	return func() {
		defer u()
		h.cb()
	}, nil
}
`,
				},
			}

			for _, tc := range unresolvedCases {
				t.Run(tc.name, func(t *testing.T) {
					res := analyzeSynthetic(t, map[string]map[string]string{
						"example/app": {"app.go": tc.src},
					}, map[string]string{
						"example/app.lockA": "A",
					})
					if len(res.UnresolvedCleanupCalls) == 0 {
						t.Fatalf("expected unresolved call inside returned cleanup closure to fail closed in UnresolvedCleanupCalls, got none")
					}
				})
			}
		})
	})

	// S4-2 negative controls: escaping/aliasing any of the three fsutil.Flock*
	// primitives (Flock, FlockShared, FlockDir) must fail both the typed
	// inventory and the build-tagged disk scan (including both interpreted and
	// raw backtick-quoted import paths).
	t.Run("SyntheticPrimitiveAliasEscapeAllThree", func(t *testing.T) {
		for _, prim := range []string{"Flock", "FlockShared", "FlockDir"} {
			t.Run("Typed_"+prim, func(t *testing.T) {
				res := analyzeSynthetic(t, map[string]map[string]string{
					"example/app": {
						"app.go": fmt.Sprintf(`package app
import (
	"context"
	"example/fsutil"
)
func sneak(ctx context.Context) error {
	fn := fsutil.%s
	u, err := fn(ctx, "x")
	if err != nil { return err }
	defer u()
	return nil
}
`, prim),
					},
				}, map[string]string{})
				if len(res.UnclassifiedSites) == 0 || len(res.PrimitiveEscapes) == 0 {
					t.Fatalf("fsutil.%s local alias escaped inventory: sites=%v unclassified=%v escapes=%v",
						prim, res.Sites, res.UnclassifiedSites, res.PrimitiveEscapes)
				}
			})

			t.Run("BuildTaggedDisk_"+prim, func(t *testing.T) {
				root := t.TempDir()
				dir := filepath.Join(root, "internal", "sneak")
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				src := fmt.Sprintf(`//go:build linux

package sneak
import (
	"context"
	"%s"
)
func hidden(ctx context.Context) (func(), error) {
	fn := fsutil.%s
	return fn(ctx, "x")
}
`, repoFsutilPath, prim)
				if err := os.WriteFile(filepath.Join(dir, "hidden_linux.go"), []byte(src), 0o600); err != nil {
					t.Fatal(err)
				}
				violations, err := scanAllDiskGoFilesForBypassFlocks(root, map[string]bool{})
				if err != nil {
					t.Fatal(err)
				}
				if len(violations) == 0 || !strings.Contains(violations[0], "fsutil."+prim) {
					t.Fatalf("expected build-tagged disk scan to flag aliased fsutil.%s, got %v", prim, violations)
				}
			})

			t.Run("BuildTaggedDiskRawImport_"+prim, func(t *testing.T) {
				root := t.TempDir()
				dir := filepath.Join(root, "internal", "sneak")
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				src := fmt.Sprintf("//go:build linux\n\npackage sneak\nimport `%s`\nvar f = fsutil.%s\n", repoFsutilPath, prim)
				if err := os.WriteFile(filepath.Join(dir, "hidden_raw_linux.go"), []byte(src), 0o600); err != nil {
					t.Fatal(err)
				}
				violations, err := scanAllDiskGoFilesForBypassFlocks(root, map[string]bool{})
				if err != nil {
					t.Fatal(err)
				}
				if len(violations) == 0 || !strings.Contains(violations[0], "fsutil."+prim) {
					t.Fatalf("expected build-tagged disk scan with raw backtick import to flag fsutil.%s, got %v", prim, violations)
				}
			})
		}
	})

	// S4-3 negative controls:
	// 1. `defer release()` captures release's unlock token at registration time,
	//    so when registered AFTER an earlier `defer func() { lockB() }()` and
	//    before `release, err = lockC(ctx)`, LIFO execution runs `defer release()`
	//    first (releasing A, NOT C) and then runs the B callback while C is still
	//    held (producing C -> B and NOT a bogus A -> B).
	// 2. `defer withB(ctx, cb)` captures the callback argument at registration
	//    time even if `cb` is later reassigned to a no-op.
	t.Run("SyntheticDeferCapturesUnlockAtRegistration", func(t *testing.T) {
		t.Run("ReassignedUnlockVar", func(t *testing.T) {
			res := analyzeSynthetic(t, map[string]map[string]string{
				"example/app": {
					"app.go": `package app
import (
	"context"
	"example/fsutil"
)
func lockA(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "a") }
func lockB(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "b") }
func lockC(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "c") }

func deferReassign(ctx context.Context) error {
	// Registered first -> runs SECOND in LIFO order (after defer release()).
	// Because defer release() captured A's unlock (not C's), A is unlocked
	// first and C is still held when this deferred closure acquires B.
	defer func() {
		if ub, err := lockB(ctx); err == nil {
			ub()
		}
	}()

	release, err := lockA(ctx)
	if err != nil { return err }
	defer release() // captures A's unlock at registration time; runs FIRST in LIFO

	release, err = lockC(ctx)
	if err != nil { return err }
	_ = release
	return nil
}

func bc(ctx context.Context) error {
	ub, err := lockB(ctx)
	if err != nil { return err }
	defer ub()
	uc, err := lockC(ctx)
	if err != nil { return err }
	defer uc()
	return nil
}
`,
				},
			}, map[string]string{
				"example/app.lockA": "A",
				"example/app.lockB": "B",
				"example/app.lockC": "C",
			})
			if _, ok := res.Edges[lockEdgeKey{Outer: "C", Inner: "B"}]; !ok {
				t.Fatalf("expected C -> B edge because `defer release()` captured A (not C), got edges %v", sortedEdgeKeys(res.Edges))
			}
			if _, ok := res.Edges[lockEdgeKey{Outer: "A", Inner: "B"}]; ok {
				t.Fatalf("did not expect A -> B edge because `defer release()` released A before B ran, got edges %v", sortedEdgeKeys(res.Edges))
			}
			if !hasCycleContaining(res.FindCycles(), "B", "C") {
				t.Fatalf("expected B -> C -> B cycle, got %+v (edges: %v)", res.FindCycles(), sortedEdgeKeys(res.Edges))
			}
		})

		t.Run("ReassignedDeferredArg", func(t *testing.T) {
			res := analyzeSynthetic(t, map[string]map[string]string{
				"example/app": {
					"app.go": `package app
import (
	"context"
	"example/fsutil"
)
func lockA(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "a") }
func withB(ctx context.Context, fn func()) {
	u, err := fsutil.Flock(ctx, "b")
	if err != nil { return }
	defer u()
	fn()
}

func deferArgCapture(ctx context.Context) {
	cb := func() {
		if ua, err := lockA(ctx); err == nil {
			ua()
		}
	}
	defer withB(ctx, cb) // captures cb acquiring A at defer registration
	cb = func() {}       // later reassignment does not affect deferred arg
	_ = cb
}

func ab(ctx context.Context) error {
	ua, err := lockA(ctx)
	if err != nil { return err }
	defer ua()
	withB(ctx, func() {})
	return nil
}
`,
				},
			}, map[string]string{
				"example/app.lockA": "A",
				"example/app.withB": "B",
			})
			if _, ok := res.Edges[lockEdgeKey{Outer: "B", Inner: "A"}]; !ok {
				t.Fatalf("expected B -> A edge from captured deferred callback arg, got edges %v", sortedEdgeKeys(res.Edges))
			}
			if !hasCycleContaining(res.FindCycles(), "A", "B") {
				t.Fatalf("expected A -> B -> A cycle, got %+v (edges: %v)", res.FindCycles(), sortedEdgeKeys(res.Edges))
			}
		})

		t.Run("InlineDeferredClosureCallbackArg", func(t *testing.T) {
			res := analyzeSynthetic(t, map[string]map[string]string{
				"example/app": {
					"app.go": `package app
import (
	"context"
	"example/fsutil"
)
func lockA(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "a") }
func lockB(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "b") }

func abInlineDeferArg(ctx context.Context) error {
	ua, err := lockA(ctx)
	if err != nil { return err }
	defer ua()
	defer func(fn func()) {
		fn()
	}(func() {
		if ub, err := lockB(ctx); err == nil {
			ub()
		}
	})
	return nil
}

func ba(ctx context.Context) error {
	ub, err := lockB(ctx)
	if err != nil { return err }
	defer ub()
	ua, err := lockA(ctx)
	if err != nil { return err }
	defer ua()
	return nil
}
`,
				},
			}, map[string]string{
				"example/app.lockA": "A",
				"example/app.lockB": "B",
			})
			if _, ok := res.Edges[lockEdgeKey{Outer: "A", Inner: "B"}]; !ok {
				t.Fatalf("expected A -> B edge from parameterized deferred inline closure callback, got edges %v", sortedEdgeKeys(res.Edges))
			}
			if !hasCycleContaining(res.FindCycles(), "A", "B") {
				t.Fatalf("expected A -> B -> A cycle, got %+v (edges: %v)", res.FindCycles(), sortedEdgeKeys(res.Edges))
			}
		})

		t.Run("InlineDeferredClosureUnlockArgReassigned", func(t *testing.T) {
			res := analyzeSynthetic(t, map[string]map[string]string{
				"example/app": {
					"app.go": `package app
import (
	"context"
	"example/fsutil"
)
func lockA(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "a") }
func lockB(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "b") }
func lockC(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "c") }

func deferInlineUnlockParam(ctx context.Context) error {
	defer func() {
		if ub, err := lockB(ctx); err == nil {
			ub()
		}
	}()
	release, err := lockA(ctx)
	if err != nil { return err }
	defer func(u func()) { u() }(release) // captures A's unlock at registration

	release, err = lockC(ctx)
	if err != nil { return err }
	_ = release
	return nil
}

func bc(ctx context.Context) error {
	ub, err := lockB(ctx)
	if err != nil { return err }
	defer ub()
	uc, err := lockC(ctx)
	if err != nil { return err }
	defer uc()
	return nil
}
`,
				},
			}, map[string]string{
				"example/app.lockA": "A",
				"example/app.lockB": "B",
				"example/app.lockC": "C",
			})
			if _, ok := res.Edges[lockEdgeKey{Outer: "C", Inner: "B"}]; !ok {
				t.Fatalf("expected C -> B edge because deferred closure param captured A (not C), got edges %v", sortedEdgeKeys(res.Edges))
			}
			if _, ok := res.Edges[lockEdgeKey{Outer: "A", Inner: "B"}]; ok {
				t.Fatalf("did not expect A -> B edge because deferred closure param unlocked A first, got edges %v", sortedEdgeKeys(res.Edges))
			}
			if !hasCycleContaining(res.FindCycles(), "B", "C") {
				t.Fatalf("expected B -> C -> B cycle, got %+v (edges: %v)", res.FindCycles(), sortedEdgeKeys(res.Edges))
			}
		})

		t.Run("NamedHelperCallbackUnderLiveLock", func(t *testing.T) {
			res := analyzeSynthetic(t, map[string]map[string]string{
				"example/app": {
					"app.go": `package app
import (
	"context"
	"example/fsutil"
)
func lockA(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "a") }
func lockB(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "b") }
func invoke(fn func()) { fn() }

func ab(ctx context.Context) error {
	ua, err := lockA(ctx)
	if err != nil { return err }
	defer ua()
	defer invoke(func() {
		if ub, err := lockB(ctx); err == nil {
			ub()
		}
	})
	return nil
}

func ba(ctx context.Context) error {
	ub, err := lockB(ctx)
	if err != nil { return err }
	defer ub()
	ua, err := lockA(ctx)
	if err != nil { return err }
	defer ua()
	return nil
}
`,
				},
			}, map[string]string{
				"example/app.lockA": "A",
				"example/app.lockB": "B",
			})
			if !hasCycleContaining(res.FindCycles(), "A", "B") {
				t.Fatalf("expected A -> B -> A cycle through lock-free callback helper under live lock, got %+v (edges: %v)", res.FindCycles(), sortedEdgeKeys(res.Edges))
			}
		})

		t.Run("InlineDeferredConditionalUnlock", func(t *testing.T) {
			res := analyzeSynthetic(t, map[string]map[string]string{
				"example/app": {
					"app.go": `package app
import (
	"context"
	"example/fsutil"
)
func lockA(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "a") }
func lockB(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "b") }

func conditionalDefer(ctx context.Context, early bool) error {
	u, err := lockA(ctx)
	if err != nil { return err }
	defer func() {
		if !early {
			u()
		}
	}()
	defer func() {
		if vb, err := lockB(ctx); err == nil {
			vb()
		}
	}()
	defer func(release func()) {
		if early {
			release()
		}
	}(u)
	return nil
}

func ba(ctx context.Context) error {
	ub, err := lockB(ctx)
	if err != nil { return err }
	defer ub()
	ua, err := lockA(ctx)
	if err != nil { return err }
	defer ua()
	return nil
}
`,
				},
			}, map[string]string{
				"example/app.lockA": "A",
				"example/app.lockB": "B",
			})
			if _, ok := res.Edges[lockEdgeKey{Outer: "A", Inner: "B"}]; !ok {
				t.Fatalf("expected A -> B edge when early==false leaves A held for middle defer, got edges %v", sortedEdgeKeys(res.Edges))
			}
			if !hasCycleContaining(res.FindCycles(), "A", "B") {
				t.Fatalf("expected A -> B -> A cycle from conditional deferred unlock, got %+v (edges: %v)", res.FindCycles(), sortedEdgeKeys(res.Edges))
			}
			if len(res.UntransferredLocks) > 0 {
				t.Fatalf("unexpected UntransferredLocks when both early branches unlock A: %v", res.UntransferredLocks)
			}
		})

		t.Run("InlineDeferredEarlyReturnPreservesLiveLock", func(t *testing.T) {
			res := analyzeSynthetic(t, map[string]map[string]string{
				"example/app": {
					"app.go": `package app
import (
	"context"
	"example/fsutil"
)
func lockA(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "a") }
func lockB(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "b") }

func conditionalEarlyReturn(ctx context.Context, early bool) error {
	u, err := lockA(ctx)
	if err != nil { return err }
	defer func() {
		if !early {
			u()
		}
	}()
	defer func() {
		if vb, err := lockB(ctx); err == nil {
			vb()
		}
	}()
	defer func(release func()) {
		if !early {
			return
		}
		release()
	}(u)
	return nil
}

func ba(ctx context.Context) error {
	ub, err := lockB(ctx)
	if err != nil { return err }
	defer ub()
	ua, err := lockA(ctx)
	if err != nil { return err }
	defer ua()
	return nil
}
`,
				},
			}, map[string]string{
				"example/app.lockA": "A",
				"example/app.lockB": "B",
			})
			if _, ok := res.Edges[lockEdgeKey{Outer: "A", Inner: "B"}]; !ok {
				t.Fatalf("expected A -> B edge from early-return path in deferred inline closure, got edges %v", sortedEdgeKeys(res.Edges))
			}
			if !hasCycleContaining(res.FindCycles(), "A", "B") {
				t.Fatalf("expected A -> B -> A cycle, got %+v (edges: %v)", res.FindCycles(), sortedEdgeKeys(res.Edges))
			}
			if len(res.UntransferredLocks) > 0 {
				t.Fatalf("unexpected UntransferredLocks when both branches unlock A: %v", res.UntransferredLocks)
			}
		})

		t.Run("DeferredMixedTargets", func(t *testing.T) {
			res := analyzeSynthetic(t, map[string]map[string]string{
				"example/app": {
					"app.go": `package app
import (
	"context"
	"example/fsutil"
)
func lockA(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "a") }
func lockB(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "b") }
func noop() {}

func deferredMixedTargets(ctx context.Context, early bool) error {
	u, err := lockA(ctx)
	if err != nil { return err }
	defer func() {
		if !early {
			u()
		}
	}()
	defer func() {
		if vb, err := lockB(ctx); err == nil {
			vb()
		}
	}()
	f := noop
	if early {
		f = func() { u() }
	}
	defer f()
	return nil
}

func ba(ctx context.Context) error {
	ub, err := lockB(ctx)
	if err != nil { return err }
	defer ub()
	ua, err := lockA(ctx)
	if err != nil { return err }
	defer ua()
	return nil
}
`,
				},
			}, map[string]string{
				"example/app.lockA": "A",
				"example/app.lockB": "B",
			})
			if _, ok := res.Edges[lockEdgeKey{Outer: "A", Inner: "B"}]; !ok {
				t.Fatalf("expected A -> B edge when deferred mixed targets include noop path, got edges %v", sortedEdgeKeys(res.Edges))
			}
			if !hasCycleContaining(res.FindCycles(), "A", "B") {
				t.Fatalf("expected A -> B -> A cycle from deferred mixed targets, got %+v (edges: %v)", res.FindCycles(), sortedEdgeKeys(res.Edges))
			}
			if len(res.UntransferredLocks) > 0 {
				t.Fatalf("unexpected UntransferredLocks when both branches unlock A: %v", res.UntransferredLocks)
			}
		})

		t.Run("DeferredMixedTargetsPreLockMerge", func(t *testing.T) {
			res := analyzeSynthetic(t, map[string]map[string]string{
				"example/app": {
					"app.go": `package app
import (
	"context"
	"example/fsutil"
)
func lockA(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "a") }
func lockB(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "b") }
func noop() {}

func deferredMixedPreLockMerge(ctx context.Context, early bool) error {
	var u func()
	f := noop
	if early {
		f = func() {
			if u != nil {
				u()
			}
		}
	}
	var err error
	u, err = lockA(ctx)
	if err != nil { return err }
	defer func() {
		if u != nil {
			u()
		}
	}()
	defer func() {
		if vb, err := lockB(ctx); err == nil {
			vb()
		}
	}()
	defer f()
	return nil
}

func ba(ctx context.Context) error {
	ub, err := lockB(ctx)
	if err != nil { return err }
	defer ub()
	ua, err := lockA(ctx)
	if err != nil { return err }
	defer ua()
	return nil
}
`,
				},
			}, map[string]string{
				"example/app.lockA": "A",
				"example/app.lockB": "B",
			})
			if _, ok := res.Edges[lockEdgeKey{Outer: "A", Inner: "B"}]; !ok {
				t.Fatalf("expected A -> B edge from pre-lock merged mixed targets [inlineLit, noop], got edges %v", sortedEdgeKeys(res.Edges))
			}
			if !hasCycleContaining(res.FindCycles(), "A", "B") {
				t.Fatalf("expected A -> B -> A cycle, got %+v (edges: %v)", res.FindCycles(), sortedEdgeKeys(res.Edges))
			}
			if len(res.UntransferredLocks) > 0 {
				t.Fatalf("unexpected UntransferredLocks: %v", res.UntransferredLocks)
			}
		})

		t.Run("DeferredMixedTargetsExternalFuncPreLockMerge", func(t *testing.T) {
			res := analyzeSynthetic(t, map[string]map[string]string{
				"example/app": {
					"app.go": `package app
import (
	"context"
	"example/fsutil"
	"runtime"
)
func lockA(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "a") }
func lockB(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "b") }

func deferredMixedExternalPreLockMerge(ctx context.Context, early bool) error {
	var u func()
	f := runtime.Gosched
	if early {
		f = func() {
			if u != nil {
				u()
			}
		}
	}
	var err error
	u, err = lockA(ctx)
	if err != nil { return err }
	defer func() {
		if u != nil {
			u()
		}
	}()
	defer func() {
		if vb, err := lockB(ctx); err == nil {
			vb()
		}
	}()
	defer f()
	return nil
}

func ba(ctx context.Context) error {
	ub, err := lockB(ctx)
	if err != nil { return err }
	defer ub()
	ua, err := lockA(ctx)
	if err != nil { return err }
	defer ua()
	return nil
}
`,
				},
			}, map[string]string{
				"example/app.lockA": "A",
				"example/app.lockB": "B",
			})
			if _, ok := res.Edges[lockEdgeKey{Outer: "A", Inner: "B"}]; !ok {
				t.Fatalf("expected A -> B edge when mixed targets include external stdlib func, got edges %v", sortedEdgeKeys(res.Edges))
			}
			if !hasCycleContaining(res.FindCycles(), "A", "B") {
				t.Fatalf("expected A -> B -> A cycle, got %+v (edges: %v)", res.FindCycles(), sortedEdgeKeys(res.Edges))
			}
			if len(res.UntransferredLocks) > 0 {
				t.Fatalf("unexpected UntransferredLocks: %v", res.UntransferredLocks)
			}
		})

		t.Run("DeferredMixedTargetsViaInlineClosureParam", func(t *testing.T) {
			res := analyzeSynthetic(t, map[string]map[string]string{
				"example/app": {
					"app.go": `package app
import (
	"context"
	"example/fsutil"
	"runtime"
)
func lockA(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "a") }
func lockB(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "b") }

func deferredMixedViaParam(ctx context.Context, early bool) error {
	var u func()
	f := runtime.Gosched
	if early {
		f = func() {
			if u != nil {
				u()
			}
		}
	}
	var err error
	u, err = lockA(ctx)
	if err != nil { return err }
	defer func() {
		if u != nil {
			u()
		}
	}()
	defer func() {
		if vb, err := lockB(ctx); err == nil {
			vb()
		}
	}()
	defer func(fn func()) { fn() }(f)
	return nil
}

func ba(ctx context.Context) error {
	ub, err := lockB(ctx)
	if err != nil { return err }
	defer ub()
	ua, err := lockA(ctx)
	if err != nil { return err }
	defer ua()
	return nil
}
`,
				},
			}, map[string]string{
				"example/app.lockA": "A",
				"example/app.lockB": "B",
			})
			if _, ok := res.Edges[lockEdgeKey{Outer: "A", Inner: "B"}]; !ok {
				t.Fatalf("expected A -> B edge when mixed targets pass through deferred inline closure param, got edges %v", sortedEdgeKeys(res.Edges))
			}
			if !hasCycleContaining(res.FindCycles(), "A", "B") {
				t.Fatalf("expected A -> B -> A cycle, got %+v (edges: %v)", res.FindCycles(), sortedEdgeKeys(res.Edges))
			}
			if len(res.UntransferredLocks) > 0 {
				t.Fatalf("unexpected UntransferredLocks: %v", res.UntransferredLocks)
			}
		})

		t.Run("DirectCallMixedTargetsBeforeAcquireB", func(t *testing.T) {
			res := analyzeSynthetic(t, map[string]map[string]string{
				"example/app": {
					"app.go": `package app
import (
	"context"
	"example/fsutil"
)
func lockA(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "a") }
func lockB(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "b") }
func noop() {}

func directMixed(ctx context.Context, early bool) error {
	var u func()
	f := noop
	if early {
		f = func() {
			if u != nil {
				u()
			}
		}
	}
	var err error
	u, err = lockA(ctx)
	if err != nil { return err }
	defer func() {
		if u != nil {
			u()
		}
	}()
	f()
	ub, err := lockB(ctx)
	if err != nil { return err }
	ub()
	return nil
}

func ba(ctx context.Context) error {
	ub, err := lockB(ctx)
	if err != nil { return err }
	defer ub()
	ua, err := lockA(ctx)
	if err != nil { return err }
	defer ua()
	return nil
}
`,
				},
			}, map[string]string{
				"example/app.lockA": "A",
				"example/app.lockB": "B",
			})
			if _, ok := res.Edges[lockEdgeKey{Outer: "A", Inner: "B"}]; !ok {
				t.Fatalf("expected A -> B edge when direct mixed call f() includes noop path, got edges %v", sortedEdgeKeys(res.Edges))
			}
			if !hasCycleContaining(res.FindCycles(), "A", "B") {
				t.Fatalf("expected A -> B -> A cycle, got %+v (edges: %v)", res.FindCycles(), sortedEdgeKeys(res.Edges))
			}
			if len(res.UntransferredLocks) > 0 {
				t.Fatalf("unexpected UntransferredLocks: %v", res.UntransferredLocks)
			}
		})

		t.Run("DeferredOnceCanSkipUnlock", func(t *testing.T) {
			res := analyzeSynthetic(t, map[string]map[string]string{
				"example/app": {
					"app.go": `package app
import (
	"context"
	"example/fsutil"
	"sync"
)
func lockA(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "a") }
func lockB(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "b") }

func deferredOnceSkip(ctx context.Context) error {
	var once sync.Once
	once.Do(func() {})
	u, err := lockA(ctx)
	if err != nil { return err }
	defer u()
	defer func() {
		if vb, err := lockB(ctx); err == nil {
			vb()
		}
	}()
	defer once.Do(u)
	return nil
}

func ba(ctx context.Context) error {
	ub, err := lockB(ctx)
	if err != nil { return err }
	defer ub()
	ua, err := lockA(ctx)
	if err != nil { return err }
	defer ua()
	return nil
}
`,
				},
			}, map[string]string{
				"example/app.lockA": "A",
				"example/app.lockB": "B",
			})
			if _, ok := res.Edges[lockEdgeKey{Outer: "A", Inner: "B"}]; !ok {
				t.Fatalf("expected A -> B edge when deferred (*sync.Once).Do may skip unlock, got edges %v", sortedEdgeKeys(res.Edges))
			}
			if !hasCycleContaining(res.FindCycles(), "A", "B") {
				t.Fatalf("expected A -> B -> A cycle, got %+v (edges: %v)", res.FindCycles(), sortedEdgeKeys(res.Edges))
			}
			if len(res.UntransferredLocks) > 0 {
				t.Fatalf("unexpected UntransferredLocks: %v", res.UntransferredLocks)
			}
		})

		t.Run("InlineDeferOnceCanSkipUnlock", func(t *testing.T) {
			res := analyzeSynthetic(t, map[string]map[string]string{
				"example/app": {
					"app.go": `package app
import (
	"context"
	"example/fsutil"
	"sync"
)
func lockA(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "a") }
func lockB(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "b") }

func inlineDeferOnceSkip(ctx context.Context) error {
	var once sync.Once
	once.Do(func() {})
	u, err := lockA(ctx)
	if err != nil { return err }
	defer u()
	defer func() {
		if vb, err := lockB(ctx); err == nil {
			vb()
		}
	}()
	defer func() { once.Do(u) }()
	return nil
}

func ba(ctx context.Context) error {
	ub, err := lockB(ctx)
	if err != nil { return err }
	defer ub()
	ua, err := lockA(ctx)
	if err != nil { return err }
	defer ua()
	return nil
}
`,
				},
			}, map[string]string{
				"example/app.lockA": "A",
				"example/app.lockB": "B",
			})
			if _, ok := res.Edges[lockEdgeKey{Outer: "A", Inner: "B"}]; !ok {
				t.Fatalf("expected A -> B edge when inline deferred (*sync.Once).Do may skip unlock, got edges %v", sortedEdgeKeys(res.Edges))
			}
			if !hasCycleContaining(res.FindCycles(), "A", "B") {
				t.Fatalf("expected A -> B -> A cycle, got %+v (edges: %v)", res.FindCycles(), sortedEdgeKeys(res.Edges))
			}
			if len(res.UntransferredLocks) > 0 {
				t.Fatalf("unexpected UntransferredLocks: %v", res.UntransferredLocks)
			}
		})

		t.Run("DirectOnceCanSkipUnlockBeforeAcquireB", func(t *testing.T) {
			res := analyzeSynthetic(t, map[string]map[string]string{
				"example/app": {
					"app.go": `package app
import (
	"context"
	"example/fsutil"
	"sync"
)
func lockA(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "a") }
func lockB(ctx context.Context) (func(), error) { return fsutil.Flock(ctx, "b") }

func directOnceSkip(ctx context.Context) error {
	var once sync.Once
	once.Do(func() {})
	u, err := lockA(ctx)
	if err != nil { return err }
	defer u()
	once.Do(u)
	ub, err := lockB(ctx)
	if err != nil { return err }
	ub()
	return nil
}

func ba(ctx context.Context) error {
	ub, err := lockB(ctx)
	if err != nil { return err }
	defer ub()
	ua, err := lockA(ctx)
	if err != nil { return err }
	defer ua()
	return nil
}
`,
				},
			}, map[string]string{
				"example/app.lockA": "A",
				"example/app.lockB": "B",
			})
			if _, ok := res.Edges[lockEdgeKey{Outer: "A", Inner: "B"}]; !ok {
				t.Fatalf("expected A -> B edge when direct (*sync.Once).Do may skip unlock, got edges %v", sortedEdgeKeys(res.Edges))
			}
			if !hasCycleContaining(res.FindCycles(), "A", "B") {
				t.Fatalf("expected A -> B -> A cycle, got %+v (edges: %v)", res.FindCycles(), sortedEdgeKeys(res.Edges))
			}
			if len(res.UntransferredLocks) > 0 {
				t.Fatalf("unexpected UntransferredLocks: %v", res.UntransferredLocks)
			}
		})
	})
}

// ---------------------------------------------------------------------------
// Package loading (stdlib-only: go list -export + go/parser + go/types)
// ---------------------------------------------------------------------------

type loadedPkg struct {
	importPath string
	pkg        *types.Package
	files      []*ast.File
	info       *types.Info
}

type loadedProgram struct {
	fset *token.FileSet
	pkgs []*loadedPkg
}

func (p *loadedProgram) loadedFiles() map[string]bool {
	out := map[string]bool{}
	for _, lp := range p.pkgs {
		for _, f := range lp.files {
			pos := p.fset.Position(f.Pos())
			if abs, err := filepath.Abs(pos.Filename); err == nil {
				out[abs] = true
			} else {
				out[pos.Filename] = true
			}
		}
	}
	return out
}

type goListPkg struct {
	Dir        string            `json:"Dir"`
	ImportPath string            `json:"ImportPath"`
	Name       string            `json:"Name"`
	GoFiles    []string          `json:"GoFiles"`
	Imports    []string          `json:"Imports"`
	ImportMap  map[string]string `json:"ImportMap"`
	Export     string            `json:"Export"`
}

func loadRepoProgram(repoRoot, modulePath string) (*loadedProgram, error) {
	cmd := exec.Command("go", "list", "-export", "-deps", "-json", "./cmd/...", "./internal/...")
	cmd.Dir = repoRoot
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("go list -export -deps -json: %w\n%s", err, out)
	}
	allPkgs := map[string]goListPkg{}
	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var p goListPkg
		if err := dec.Decode(&p); err == io.EOF {
			break
		} else if err != nil {
			return nil, fmt.Errorf("decode go list output: %w", err)
		}
		allPkgs[p.ImportPath] = p
	}

	isRepo := func(ip string) bool {
		return ip == modulePath || strings.HasPrefix(ip, modulePath+"/")
	}

	// Topological order of repository packages so each dependency is type-checked
	// before its importers.
	var order []string
	visited := map[string]bool{}
	var visit func(string)
	visit = func(ip string) {
		if visited[ip] || !isRepo(ip) {
			return
		}
		visited[ip] = true
		p := allPkgs[ip]
		for _, imp := range p.Imports {
			resolved := imp
			if mapped, ok := p.ImportMap[imp]; ok {
				resolved = mapped
			}
			visit(resolved)
		}
		order = append(order, ip)
	}
	repoPaths := make([]string, 0)
	for ip := range allPkgs {
		if isRepo(ip) {
			repoPaths = append(repoPaths, ip)
		}
	}
	slices.Sort(repoPaths)
	for _, ip := range repoPaths {
		visit(ip)
	}

	fset := token.NewFileSet()
	checked := map[string]*types.Package{}
	gcImp := importer.ForCompiler(fset, "gc", func(path string) (io.ReadCloser, error) {
		p, ok := allPkgs[path]
		if !ok || p.Export == "" {
			return nil, fmt.Errorf("no export file for %q", path)
		}
		return os.Open(p.Export)
	})

	prog := &loadedProgram{fset: fset}
	for _, ip := range order {
		meta := allPkgs[ip]
		if len(meta.GoFiles) == 0 {
			continue
		}
		files := make([]*ast.File, 0, len(meta.GoFiles))
		for _, name := range meta.GoFiles {
			full := filepath.Join(meta.Dir, name)
			f, err := parser.ParseFile(fset, full, nil, 0)
			if err != nil {
				return nil, fmt.Errorf("parse %s: %w", full, err)
			}
			files = append(files, f)
		}
		info := newTypesInfo()
		cfg := types.Config{
			Importer: &repoImporter{
				importMap: meta.ImportMap,
				checked:   checked,
				fallback:  gcImp,
			},
		}
		pkg, err := cfg.Check(ip, fset, files, info)
		if err != nil {
			return nil, fmt.Errorf("type-check %s: %w", ip, err)
		}
		checked[ip] = pkg
		prog.pkgs = append(prog.pkgs, &loadedPkg{
			importPath: ip,
			pkg:        pkg,
			files:      files,
			info:       info,
		})
	}
	return prog, nil
}

type repoImporter struct {
	importMap map[string]string
	checked   map[string]*types.Package
	fallback  types.Importer
}

func (r *repoImporter) Import(path string) (*types.Package, error) {
	return r.ImportFrom(path, "", 0)
}

func (r *repoImporter) ImportFrom(path, _ string, _ types.ImportMode) (*types.Package, error) {
	resolved := path
	if mapped, ok := r.importMap[path]; ok {
		resolved = mapped
	}
	if pkg, ok := r.checked[resolved]; ok {
		return pkg, nil
	}
	return r.fallback.Import(resolved)
}

func newTypesInfo() *types.Info {
	return &types.Info{
		Types:      map[ast.Expr]types.TypeAndValue{},
		Defs:       map[*ast.Ident]types.Object{},
		Uses:       map[*ast.Ident]types.Object{},
		Selections: map[*ast.SelectorExpr]*types.Selection{},
	}
}

// scanAllDiskGoFilesForBypassFlocks parses every non-test .go file under cmd/
// and internal/ regardless of build tags so a Linux-only or non-darwin file
// cannot hide a direct syscall.Flock/unix.Flock or an unanalyzed fsutil.Flock*
// (whether invoked directly or referenced as a function value / alias).
func scanAllDiskGoFilesForBypassFlocks(repoRoot string, loadedFiles map[string]bool) ([]string, error) {
	fset := token.NewFileSet()
	var violations []string
	fsutilDir := filepath.Join(repoRoot, "internal", "fsutil")
	for _, top := range []string{"cmd", "internal"} {
		topDir := filepath.Join(repoRoot, top)
		if _, err := os.Stat(topDir); os.IsNotExist(err) {
			continue
		}
		err := filepath.WalkDir(topDir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() && d.Name() == "testdata" {
				return filepath.SkipDir
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			f, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return fmt.Errorf("parse %s: %w", path, err)
			}
			absPath, _ := filepath.Abs(path)
			inLoaded := loadedFiles[absPath]
			inFsutil := filepath.Clean(filepath.Dir(path)) == filepath.Clean(fsutilDir)
			importsSysFlock := map[string]bool{}
			importsFsutil := map[string]bool{}
			for _, imp := range f.Imports {
				ip, err := strconv.Unquote(imp.Path.Value)
				if err != nil {
					return fmt.Errorf("unquote import %s in %s: %w", imp.Path.Value, path, err)
				}
				if !inFsutil && imp.Name != nil && imp.Name.Name == "." && (ip == "syscall" || ip == "golang.org/x/sys/unix" || ip == repoFsutilPath) {
					pos := fset.Position(imp.Pos())
					violations = append(violations, fmt.Sprintf("%s:%d: forbidden dot-import of %s outside internal/fsutil", relPath(repoRoot, pos.Filename), pos.Line, ip))
					continue
				}
				if imp.Name != nil && imp.Name.Name == "_" {
					continue
				}
				name := filepath.Base(ip)
				if imp.Name != nil && imp.Name.Name != "" {
					name = imp.Name.Name
				}
				if ip == "syscall" || ip == "golang.org/x/sys/unix" {
					importsSysFlock[name] = true
				}
				if ip == repoFsutilPath {
					importsFsutil[name] = true
				}
			}
			ast.Inspect(f, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				pkgIdent, ok := sel.X.(*ast.Ident)
				if !ok {
					return true
				}
				if !inFsutil && importsSysFlock[pkgIdent.Name] && sel.Sel.Name == "Flock" {
					pos := fset.Position(sel.Pos())
					violations = append(violations, fmt.Sprintf("%s:%d: direct %s.Flock reference outside internal/fsutil", relPath(repoRoot, pos.Filename), pos.Line, pkgIdent.Name))
				}
				if !inLoaded && !inFsutil && importsFsutil[pkgIdent.Name] && (sel.Sel.Name == "Flock" || sel.Sel.Name == "FlockShared" || sel.Sel.Name == "FlockDir") {
					pos := fset.Position(sel.Pos())
					violations = append(violations, fmt.Sprintf("%s:%d: build-tagged unanalyzed %s.%s reference", relPath(repoRoot, pos.Filename), pos.Line, pkgIdent.Name, sel.Sel.Name))
				}
				return true
			})
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return violations, nil
}

func relPath(root, full string) string {
	if r, err := filepath.Rel(root, full); err == nil {
		return r
	}
	return full
}

// ---------------------------------------------------------------------------
// Synthetic fixture loader for sensitivity / negative-control subtests
// ---------------------------------------------------------------------------

const syntheticFsutilSource = `package fsutil
import "context"
func Flock(ctx context.Context, path string) (func(), error) { return func() {}, nil }
func FlockShared(ctx context.Context, path string) (func(), error) { return func() {}, nil }
func FlockDir(ctx context.Context, dir string) (func(), error) { return func() {}, nil }
`

func analyzeSynthetic(t *testing.T, pkgs map[string]map[string]string, sites map[string]string) *lockOrderResult {
	t.Helper()
	all := map[string]map[string]string{
		"example/fsutil": {"fsutil.go": syntheticFsutilSource},
	}
	for ip, files := range pkgs {
		all[ip] = files
	}
	fset := token.NewFileSet()
	checked := map[string]*types.Package{}
	stdImp := importer.Default()

	pkgNames := make([]string, 0, len(all))
	for ip := range all {
		if ip != "example/fsutil" {
			pkgNames = append(pkgNames, ip)
		}
	}
	slices.Sort(pkgNames)
	order := append([]string{"example/fsutil"}, pkgNames...)

	prog := &loadedProgram{fset: fset}
	for _, ip := range order {
		fileMap := all[ip]
		names := make([]string, 0, len(fileMap))
		for name := range fileMap {
			names = append(names, name)
		}
		slices.Sort(names)
		files := make([]*ast.File, 0, len(names))
		for _, name := range names {
			f, err := parser.ParseFile(fset, ip+"/"+name, fileMap[name], 0)
			if err != nil {
				t.Fatalf("parse synthetic %s/%s: %v", ip, name, err)
			}
			files = append(files, f)
		}
		info := newTypesInfo()
		cfg := types.Config{
			Importer: &repoImporter{checked: checked, fallback: stdImp},
		}
		pkg, err := cfg.Check(ip, fset, files, info)
		if err != nil {
			t.Fatalf("type-check synthetic %s: %v", ip, err)
		}
		checked[ip] = pkg
		prog.pkgs = append(prog.pkgs, &loadedPkg{
			importPath: ip,
			pkg:        pkg,
			files:      files,
			info:       info,
		})
	}
	res, err := analyzeLockOrder(prog, "example/fsutil", sites)
	if err != nil {
		t.Fatalf("analyzeLockOrder: %v", err)
	}
	return res
}

func hasCycleContaining(cycles []lockCycle, domains ...string) bool {
	for _, c := range cycles {
		ok := true
		for _, d := range domains {
			if !slices.Contains(c.Domains, d) {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Core static lock-order analyzer
// ---------------------------------------------------------------------------

type lockSite struct {
	EnclosingFunc string
	FlockFunc     string
	Domain        string
	Pos           token.Position
}

type lockEdgeKey struct {
	Outer string
	Inner string
}

type lockCycle struct {
	Domains   []string
	Witnesses []string
}

type lockOrderResult struct {
	Sites                  []lockSite
	UnclassifiedSites      []string
	MissingKnownSites      []string
	DuplicateKnownSites    []string
	RawFlockViolations     []string
	PrimitiveEscapes       []string
	UnresolvedLockReturns  []string
	UnresolvedCleanupCalls []string
	UntransferredLocks     []string
	Edges                  map[lockEdgeKey]string
}

func (r *lockOrderResult) Domains() []string {
	set := map[string]bool{}
	for _, s := range r.Sites {
		if s.Domain != "" {
			set[s.Domain] = true
		}
	}
	for k := range r.Edges {
		set[k.Outer] = true
		set[k.Inner] = true
	}
	out := make([]string, 0, len(set))
	for d := range set {
		out = append(out, d)
	}
	slices.Sort(out)
	return out
}

func sortedEdgeKeys(edges map[lockEdgeKey]string) []lockEdgeKey {
	keys := make([]lockEdgeKey, 0, len(edges))
	for k := range edges {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b lockEdgeKey) int {
		return cmp.Or(cmp.Compare(a.Outer, b.Outer), cmp.Compare(a.Inner, b.Inner))
	})
	return keys
}

func (r *lockOrderResult) FindCycles() []lockCycle {
	adj := map[string][]string{}
	domains := r.Domains()
	for _, k := range sortedEdgeKeys(r.Edges) {
		adj[k.Outer] = append(adj[k.Outer], k.Inner)
	}

	var cycles []lockCycle
	seenCycle := map[string]bool{}

	// Check self-loops explicitly first.
	for _, d := range domains {
		if w, ok := r.Edges[lockEdgeKey{Outer: d, Inner: d}]; ok {
			cycles = append(cycles, lockCycle{
				Domains:   []string{d, d},
				Witnesses: []string{fmt.Sprintf("%s -> %s: %s", d, d, w)},
			})
			seenCycle[d+"->"+d] = true
		}
	}

	// Find elementary cycles with DFS.
	const (
		unvisited = 0
		visiting  = 1
		done      = 2
	)
	state := map[string]int{}
	var stack []string
	var dfs func(u string)
	dfs = func(u string) {
		state[u] = visiting
		stack = append(stack, u)
		for _, v := range adj[u] {
			if u == v {
				continue
			}
			if state[v] == visiting {
				idx := slices.Index(stack, v)
				path := append(slices.Clone(stack[idx:]), v)
				sig := canonicalCycleKey(path)
				if !seenCycle[sig] {
					seenCycle[sig] = true
					w := make([]string, 0, len(path)-1)
					for i := 0; i < len(path)-1; i++ {
						k := lockEdgeKey{Outer: path[i], Inner: path[i+1]}
						w = append(w, fmt.Sprintf("%s -> %s: %s", k.Outer, k.Inner, r.Edges[k]))
					}
					cycles = append(cycles, lockCycle{Domains: path, Witnesses: w})
				}
			} else if state[v] == unvisited {
				dfs(v)
			}
		}
		stack = stack[:len(stack)-1]
		state[u] = done
	}
	for _, d := range domains {
		if state[d] == unvisited {
			dfs(d)
		}
	}
	return cycles
}

func canonicalCycleKey(path []string) string {
	nodes := path[:len(path)-1]
	best := 0
	for i := 1; i < len(nodes); i++ {
		if nodes[i] < nodes[best] {
			best = i
		}
	}
	rot := append(slices.Clone(nodes[best:]), nodes[:best]...)
	return strings.Join(rot, "->")
}

func (r *lockOrderResult) TopologicalOrder() ([]string, bool) {
	domains := r.Domains()
	inDeg := make(map[string]int, len(domains))
	adj := make(map[string][]string, len(domains))
	for _, d := range domains {
		inDeg[d] = 0
	}
	for _, k := range sortedEdgeKeys(r.Edges) {
		adj[k.Outer] = append(adj[k.Outer], k.Inner)
		inDeg[k.Inner]++
	}
	var ready []string
	for _, d := range domains {
		if inDeg[d] == 0 {
			ready = append(ready, d)
		}
	}
	slices.Sort(ready)
	var out []string
	for len(ready) > 0 {
		u := ready[0]
		ready = ready[1:]
		out = append(out, u)
		for _, v := range adj[u] {
			inDeg[v]--
			if inDeg[v] == 0 {
				ready = append(ready, v)
			}
		}
		slices.Sort(ready)
	}
	return out, len(out) == len(domains)
}

// funcID uniquely identifies a concrete function, method, or closure literal.
type funcID string

type funcEntry struct {
	id         funcID
	display    string
	pkg        *loadedPkg
	typeFunc   *types.Func // non-nil for FuncDecl
	decl       *ast.FuncDecl
	lit        *ast.FuncLit
	body       *ast.BlockStmt
	params     []*types.Var // ordered parameter vars
	resultVars []*types.Var // ordered result vars (for named returns)
	unlockIdx  []int        // result indices with unlock func() signature
}

type heldCall struct {
	callee funcID
	outer  []string
	pos    token.Position
}

type directAcq struct {
	domain string
	pos    token.Position
}

type paramRef struct {
	owner funcID
	idx   int
}

type lockAnalyzer struct {
	prog       *loadedProgram
	fsutilPath string
	siteMap    map[string]string

	funcs              map[funcID]*funcEntry
	byTypeFunc         map[*types.Func]funcID
	byLit              map[*ast.FuncLit]funcID
	namedTypes         []*types.Named
	ifaceImpls         map[*types.Func][]funcID
	nextTok            int
	inlineExits        [][]*execState
	inlineStack        map[funcID]bool
	lockReturns        map[funcID]map[int][]string // func -> resultIdx -> returned lock domains
	lockReturnCleanups map[funcID]map[int][]funcID // func -> resultIdx -> returned wrapper closure IDs

	// Whole-program lexical bindings for captured outer/package-level callables
	// and non-lock function return summaries (S4-1).
	lexVarFunc         map[*types.Var][]funcID
	lexVarFsutil       map[*types.Var][]string
	lexVarTokDoms      map[*types.Var][]string
	lexVarTokCleanups  map[*types.Var][]funcID
	lexVarUnresolved   map[*types.Var]bool
	lexVarHasNonInline map[*types.Var]bool
	lexVarParam        map[*types.Var]paramRef
	funcReturns        map[funcID]map[int][]funcID
	funcReturnUnres    map[funcID]map[int]bool
	funcReturnHasOther map[funcID]map[int]bool
	isCleanupClosure   map[funcID]bool
	inCleanupReach     map[funcID]bool

	// Outputs populated during discovery and intra-procedural analysis.
	sites                  []lockSite
	matchedKnown           map[string]int
	unclassified           []string
	rawViolations          []string
	primitiveEscapes       []string
	unresolvedLockReturns  map[string]bool
	unresolvedCleanupCalls map[string]bool
	untransferredLocks     map[string]bool

	directAcqs            map[funcID][]directAcq
	directEdges           map[lockEdgeKey]string
	allCalls              map[funcID]map[funcID]token.Position
	heldCalls             map[funcID][]heldCall
	paramCallbacks        map[funcID]map[int]map[string]bool // func -> paramIdx -> held domains
	paramCallbacksChanged bool
	litInitHeld           map[funcID]map[string]bool // closure -> inherited held domains from caller/callback
}

func analyzeLockOrder(prog *loadedProgram, fsutilPath string, siteMap map[string]string) (*lockOrderResult, error) {
	a := &lockAnalyzer{
		prog:                   prog,
		fsutilPath:             fsutilPath,
		siteMap:                siteMap,
		funcs:                  map[funcID]*funcEntry{},
		byTypeFunc:             map[*types.Func]funcID{},
		byLit:                  map[*ast.FuncLit]funcID{},
		ifaceImpls:             map[*types.Func][]funcID{},
		inlineStack:            map[funcID]bool{},
		lockReturns:            map[funcID]map[int][]string{},
		lockReturnCleanups:     map[funcID]map[int][]funcID{},
		lexVarFunc:             map[*types.Var][]funcID{},
		lexVarFsutil:           map[*types.Var][]string{},
		lexVarTokDoms:          map[*types.Var][]string{},
		lexVarTokCleanups:      map[*types.Var][]funcID{},
		lexVarUnresolved:       map[*types.Var]bool{},
		lexVarHasNonInline:     map[*types.Var]bool{},
		lexVarParam:            map[*types.Var]paramRef{},
		funcReturns:            map[funcID]map[int][]funcID{},
		funcReturnUnres:        map[funcID]map[int]bool{},
		funcReturnHasOther:     map[funcID]map[int]bool{},
		isCleanupClosure:       map[funcID]bool{},
		inCleanupReach:         map[funcID]bool{},
		matchedKnown:           map[string]int{},
		unresolvedLockReturns:  map[string]bool{},
		unresolvedCleanupCalls: map[string]bool{},
		untransferredLocks:     map[string]bool{},
		directAcqs:             map[funcID][]directAcq{},
		directEdges:            map[lockEdgeKey]string{},
		allCalls:               map[funcID]map[funcID]token.Position{},
		heldCalls:              map[funcID][]heldCall{},
		paramCallbacks:         map[funcID]map[int]map[string]bool{},
		litInitHeld:            map[funcID]map[string]bool{},
	}

	a.indexProgram()
	a.discoverDirectSites()
	a.computeLockReturners()
	a.collectLexicalBindings()
	a.seedCleanupClosures()

	// Fixed-point passes so locks held across callback invocations (including
	// multi-hop forwarded callbacks like Gate.Grant -> Gate.update -> Gate.change)
	// and returned cleanup closure reach propagate to convergence.
	for pass := 0; pass < 12; pass++ {
		a.resetPassState()
		for _, id := range a.sortedFuncIDs() {
			a.analyzeFunc(a.funcs[id])
		}
		litChanged := a.propagateCallbacksToClosures()
		cleanupChanged := a.propagateCleanupReach()
		if !a.paramCallbacksChanged && !litChanged && !cleanupChanged {
			break
		}
	}

	// Build final lock-order graph combining direct edges and interprocedural
	// held-call edges.
	edges := map[lockEdgeKey]string{}
	for k, w := range a.directEdges {
		edges[k] = w
	}

	reachCache := map[funcID]map[string]string{}
	computeReach := func(start funcID) map[string]string {
		if cached, ok := reachCache[start]; ok {
			return cached
		}
		found := map[string]string{}
		type qItem struct {
			id    funcID
			chain string
		}
		visited := map[funcID]bool{start: true}
		queue := []qItem{{id: start, chain: a.displayName(start)}}
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			for _, acq := range a.directAcqs[cur.id] {
				if _, exists := found[acq.domain]; !exists {
					found[acq.domain] = fmt.Sprintf("%s acquires %s at %s:%d", cur.chain, acq.domain, filepath.Base(acq.pos.Filename), acq.pos.Line)
				}
			}
			callees := make([]funcID, 0, len(a.allCalls[cur.id]))
			for next := range a.allCalls[cur.id] {
				callees = append(callees, next)
			}
			slices.Sort(callees)
			for _, next := range callees {
				if !visited[next] {
					visited[next] = true
					queue = append(queue, qItem{
						id:    next,
						chain: cur.chain + " -> " + a.displayName(next),
					})
				}
			}
		}
		reachCache[start] = found
		return found
	}

	for _, callerID := range a.sortedFuncIDs() {
		for _, hc := range a.heldCalls[callerID] {
			reached := computeReach(hc.callee)
			for _, outer := range hc.outer {
				for inner, witness := range reached {
					k := lockEdgeKey{Outer: outer, Inner: inner}
					if _, exists := edges[k]; !exists {
						edges[k] = fmt.Sprintf("%s (%s:%d, holding %s) -> %s",
							a.displayName(callerID), filepath.Base(hc.pos.Filename), hc.pos.Line, outer, witness)
					}
				}
			}
		}
	}

	var missing, duplicates []string
	for name := range siteMap {
		switch a.matchedKnown[name] {
		case 0:
			missing = append(missing, name)
		case 1:
		default:
			duplicates = append(duplicates, fmt.Sprintf("%s (%d fsutil.Flock* calls)", name, a.matchedKnown[name]))
		}
	}
	slices.Sort(missing)
	slices.Sort(duplicates)
	slices.Sort(a.unclassified)
	slices.Sort(a.rawViolations)
	slices.Sort(a.primitiveEscapes)
	unresolved := mapKeys(a.unresolvedLockReturns)
	unresolvedCleanups := mapKeys(a.unresolvedCleanupCalls)
	untransferred := mapKeys(a.untransferredLocks)

	return &lockOrderResult{
		Sites:                  a.sites,
		UnclassifiedSites:      a.unclassified,
		MissingKnownSites:      missing,
		DuplicateKnownSites:    duplicates,
		RawFlockViolations:     a.rawViolations,
		PrimitiveEscapes:       a.primitiveEscapes,
		UnresolvedLockReturns:  unresolved,
		UnresolvedCleanupCalls: unresolvedCleanups,
		UntransferredLocks:     untransferred,
		Edges:                  edges,
	}, nil
}

func (a *lockAnalyzer) resetPassState() {
	a.directAcqs = map[funcID][]directAcq{}
	a.directEdges = map[lockEdgeKey]string{}
	a.allCalls = map[funcID]map[funcID]token.Position{}
	a.heldCalls = map[funcID][]heldCall{}
	a.unresolvedLockReturns = map[string]bool{}
	a.unresolvedCleanupCalls = map[string]bool{}
	a.untransferredLocks = map[string]bool{}
	a.paramCallbacksChanged = false
}

func (a *lockAnalyzer) recordUnresolvedCleanupCall(fe *funcEntry, pos token.Position, detail string) {
	msg := fmt.Sprintf("%s:%d in %s: %s", filepath.Base(pos.Filename), pos.Line, fe.display, detail)
	a.unresolvedCleanupCalls[msg] = true
}

func (a *lockAnalyzer) addParamCallbackHeld(fn funcID, paramIdx int, domains []string) {
	if a.paramCallbacks[fn] == nil {
		a.paramCallbacks[fn] = map[int]map[string]bool{}
	}
	if a.paramCallbacks[fn][paramIdx] == nil {
		a.paramCallbacks[fn][paramIdx] = map[string]bool{}
		a.paramCallbacksChanged = true
	}
	for _, d := range domains {
		if !a.paramCallbacks[fn][paramIdx][d] {
			a.paramCallbacks[fn][paramIdx][d] = true
			a.paramCallbacksChanged = true
		}
	}
}

func (a *lockAnalyzer) sortedFuncIDs() []funcID {
	ids := make([]funcID, 0, len(a.funcs))
	for id := range a.funcs {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

func (a *lockAnalyzer) displayName(id funcID) string {
	if fe, ok := a.funcs[id]; ok {
		return fe.display
	}
	return string(id)
}

func (a *lockAnalyzer) indexProgram() {
	for _, lp := range a.prog.pkgs {
		scope := lp.pkg.Scope()
		for _, name := range scope.Names() {
			if tn, ok := scope.Lookup(name).(*types.TypeName); ok {
				if named, ok := tn.Type().(*types.Named); ok {
					if _, isIface := named.Underlying().(*types.Interface); !isIface {
						a.namedTypes = append(a.namedTypes, named)
					}
				}
			}
		}
		for _, file := range lp.files {
			for _, decl := range file.Decls {
				fnDecl, ok := decl.(*ast.FuncDecl)
				if !ok || fnDecl.Body == nil {
					continue
				}
				obj, ok := lp.info.Defs[fnDecl.Name].(*types.Func)
				if !ok {
					continue
				}
				full := canonicalFuncName(obj)
				id := funcID(full)
				sig := obj.Type().(*types.Signature)
				fe := &funcEntry{
					id:         id,
					display:    shortFuncName(obj),
					pkg:        lp,
					typeFunc:   obj,
					decl:       fnDecl,
					body:       fnDecl.Body,
					params:     extractParams(sig),
					resultVars: extractResults(sig),
					unlockIdx:  unlockResultIndices(sig),
				}
				a.funcs[id] = fe
				a.byTypeFunc[obj] = id

				// Index nested closures inside this function.
				ast.Inspect(fnDecl.Body, func(n ast.Node) bool {
					lit, ok := n.(*ast.FuncLit)
					if !ok || lit.Body == nil {
						return true
					}
					pos := a.prog.fset.Position(lit.Pos())
					litID := funcID(fmt.Sprintf("%s$lit@%s:%d:%d", full, filepath.Base(pos.Filename), pos.Line, pos.Column))
					sig, _ := lp.info.Types[lit].Type.(*types.Signature)
					a.funcs[litID] = &funcEntry{
						id:         litID,
						display:    fmt.Sprintf("%s$func@%d", shortFuncName(obj), pos.Line),
						pkg:        lp,
						lit:        lit,
						body:       lit.Body,
						params:     extractParams(sig),
						resultVars: extractResults(sig),
						unlockIdx:  unlockResultIndices(sig),
					}
					a.byLit[lit] = litID
					return true
				})
			}
		}
	}
}

func extractParams(sig *types.Signature) []*types.Var {
	if sig == nil || sig.Params() == nil {
		return nil
	}
	out := make([]*types.Var, sig.Params().Len())
	for i := 0; i < sig.Params().Len(); i++ {
		out[i] = sig.Params().At(i)
	}
	return out
}

func extractResults(sig *types.Signature) []*types.Var {
	if sig == nil || sig.Results() == nil {
		return nil
	}
	out := make([]*types.Var, sig.Results().Len())
	for i := 0; i < sig.Results().Len(); i++ {
		out[i] = sig.Results().At(i)
	}
	return out
}

func isContextCancelFunc(t types.Type) bool {
	if t == nil {
		return false
	}
	if named, ok := t.(*types.Named); ok && named.Obj() != nil && named.Obj().Pkg() != nil {
		return named.Obj().Pkg().Path() == "context" && named.Obj().Name() == "CancelFunc"
	}
	return false
}

func isFuncType(t types.Type) bool {
	if t == nil {
		return false
	}
	_, ok := t.Underlying().(*types.Signature)
	return ok
}

func isSyncOnceDo(fn *types.Func) bool {
	if fn == nil || fn.Pkg() == nil {
		return false
	}
	if fn.Pkg().Path() != "sync" || fn.Name() != "Do" {
		return false
	}
	sig, ok := fn.Type().(*types.Signature)
	if !ok || sig.Recv() == nil {
		return false
	}
	recvType := sig.Recv().Type()
	if ptr, ok := recvType.(*types.Pointer); ok {
		recvType = ptr.Elem()
	}
	named, ok := recvType.(*types.Named)
	return ok && named.Obj() != nil && named.Obj().Name() == "Once"
}

func isSyncWaitGroupGo(fn *types.Func) bool {
	if fn == nil || fn.Pkg() == nil {
		return false
	}
	if fn.Pkg().Path() != "sync" || fn.Name() != "Go" {
		return false
	}
	sig, ok := fn.Type().(*types.Signature)
	if !ok || sig.Recv() == nil {
		return false
	}
	recvType := sig.Recv().Type()
	if ptr, ok := recvType.(*types.Pointer); ok {
		recvType = ptr.Elem()
	}
	named, ok := recvType.(*types.Named)
	return ok && named.Obj() != nil && named.Obj().Name() == "WaitGroup"
}

func (fe *funcEntry) isLocalVar(v *types.Var) bool {
	if v == nil || !v.Pos().IsValid() {
		return false
	}
	if fe.lit != nil {
		return v.Pos() >= fe.lit.Pos() && v.Pos() <= fe.lit.End()
	}
	if fe.decl != nil {
		return v.Pos() >= fe.decl.Pos() && v.Pos() <= fe.decl.End()
	}
	return false
}

func isUnlockFuncType(t types.Type) bool {
	if t == nil || isContextCancelFunc(t) {
		return false
	}
	sig, ok := t.Underlying().(*types.Signature)
	return ok && sig.Params().Len() == 0 && sig.Results().Len() == 0
}

func unlockResultIndices(sig *types.Signature) []int {
	if sig == nil || sig.Results() == nil {
		return nil
	}
	var out []int
	for i := 0; i < sig.Results().Len(); i++ {
		if isUnlockFuncType(sig.Results().At(i).Type()) {
			out = append(out, i)
		}
	}
	return out
}

func isErrorType(t types.Type) bool {
	if t == nil {
		return false
	}
	errObj := types.Universe.Lookup("error")
	return errObj != nil && types.Implements(t, errObj.Type().Underlying().(*types.Interface))
}

func isInterfaceMethod(fn *types.Func) bool {
	if fn == nil {
		return false
	}
	sig, ok := fn.Type().(*types.Signature)
	if !ok || sig.Recv() == nil {
		return false
	}
	_, isIface := sig.Recv().Type().Underlying().(*types.Interface)
	return isIface
}

func canonicalFuncName(fn *types.Func) string {
	sig := fn.Type().(*types.Signature)
	if recv := sig.Recv(); recv != nil {
		t := recv.Type()
		prefix := ""
		if ptr, ok := t.(*types.Pointer); ok {
			prefix = "*"
			t = ptr.Elem()
		}
		if named, ok := t.(*types.Named); ok {
			pkgPath := ""
			if named.Obj().Pkg() != nil {
				pkgPath = named.Obj().Pkg().Path() + "."
			}
			return fmt.Sprintf("(%s%s%s).%s", prefix, pkgPath, named.Obj().Name(), fn.Name())
		}
	}
	if fn.Pkg() != nil {
		return fn.Pkg().Path() + "." + fn.Name()
	}
	return fn.FullName()
}

func shortFuncName(fn *types.Func) string {
	full := canonicalFuncName(fn)
	return strings.ReplaceAll(full, repoModulePath+"/", "")
}

func (a *lockAnalyzer) resolveInterfaceMethod(ifaceMethod *types.Func) []funcID {
	if cached, ok := a.ifaceImpls[ifaceMethod]; ok {
		return cached
	}
	sig := ifaceMethod.Type().(*types.Signature)
	recv := sig.Recv()
	if recv == nil {
		return nil
	}
	iface, ok := recv.Type().Underlying().(*types.Interface)
	if !ok {
		return nil
	}
	var out []funcID
	seen := map[funcID]bool{}
	for _, named := range a.namedTypes {
		for _, candidate := range []types.Type{named, types.NewPointer(named)} {
			if !types.Implements(candidate, iface) {
				continue
			}
			obj, _, _ := types.LookupFieldOrMethod(candidate, true, ifaceMethod.Pkg(), ifaceMethod.Name())
			fn, ok := obj.(*types.Func)
			if !ok {
				continue
			}
			if id, exists := a.byTypeFunc[fn]; exists && !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		}
	}
	slices.Sort(out)
	a.ifaceImpls[ifaceMethod] = out
	return out
}

func (a *lockAnalyzer) fsutilFuncKind(fn *types.Func) (string, bool) {
	if fn == nil || fn.Pkg() == nil {
		return "", false
	}
	if fn.Pkg().Path() == a.fsutilPath {
		switch fn.Name() {
		case "Flock", "FlockShared", "FlockDir":
			return fn.Name(), true
		}
	}
	return "", false
}

func (a *lockAnalyzer) fsutilCallKind(info *types.Info, call *ast.CallExpr) (string, bool) {
	return a.fsutilFuncKind(calledTypesFunc(info, call.Fun))
}

func (a *lockAnalyzer) rawSysFlockFunc(fn *types.Func) (string, bool) {
	if fn == nil || fn.Pkg() == nil {
		return "", false
	}
	if (fn.Pkg().Path() == "syscall" || fn.Pkg().Path() == "golang.org/x/sys/unix") && fn.Name() == "Flock" {
		return fn.Pkg().Path() + ".Flock", true
	}
	return "", false
}

func calledTypesFunc(info *types.Info, fun ast.Expr) *types.Func {
	switch x := fun.(type) {
	case *ast.Ident:
		if fn, ok := info.Uses[x].(*types.Func); ok {
			return fn
		}
	case *ast.SelectorExpr:
		if sel, ok := info.Selections[x]; ok {
			if fn, ok := sel.Obj().(*types.Func); ok {
				return fn
			}
		}
		if fn, ok := info.Uses[x.Sel].(*types.Func); ok {
			return fn
		}
	case *ast.ParenExpr:
		return calledTypesFunc(info, x.X)
	}
	return nil
}

func unwrapParens(e ast.Expr) ast.Expr {
	for {
		p, ok := e.(*ast.ParenExpr)
		if !ok {
			return e
		}
		e = p.X
	}
}

// isDirectCallIdent reports whether stack[len(stack)-1] (an *ast.Ident) is the
// direct callee of a CallExpr (either `pkg.Fn(...)` or `Fn(...)`, optionally
// parenthesized), rather than an escaped function-value reference.
func isDirectCallIdent(stack []ast.Node) bool {
	if len(stack) == 0 {
		return false
	}
	cur := stack[len(stack)-1]
	parentIdx := len(stack) - 2
	if parentIdx >= 0 {
		if sel, ok := stack[parentIdx].(*ast.SelectorExpr); ok && sel.Sel == cur {
			cur = sel
			parentIdx--
		}
	}
	for parentIdx >= 0 {
		if p, ok := stack[parentIdx].(*ast.ParenExpr); ok && p.X == cur {
			cur = p
			parentIdx--
			continue
		}
		break
	}
	if parentIdx >= 0 {
		if call, ok := stack[parentIdx].(*ast.CallExpr); ok && call.Fun == cur {
			return true
		}
	}
	return false
}

// discoverDirectSites walks every AST file outside internal/fsutil to inspect
// ALL typed references to syscall.Flock / unix.Flock and fsutil.Flock /
// FlockShared / FlockDir — catching both direct calls and escaped function
// values / local aliases / package-level initializers (S4-2).
func (a *lockAnalyzer) discoverDirectSites() {
	for _, lp := range a.prog.pkgs {
		if lp.importPath == a.fsutilPath {
			continue
		}
		for _, file := range lp.files {
			var stack []ast.Node
			enclosingName := func() string {
				for i := len(stack) - 1; i >= 0; i-- {
					if fd, ok := stack[i].(*ast.FuncDecl); ok {
						if obj, ok := lp.info.Defs[fd.Name].(*types.Func); ok {
							return canonicalFuncName(obj)
						}
					}
				}
				return lp.importPath + ".<init>"
			}
			ast.Inspect(file, func(n ast.Node) bool {
				if n == nil {
					stack = stack[:len(stack)-1]
					return false
				}
				stack = append(stack, n)
				id, ok := n.(*ast.Ident)
				if !ok {
					return true
				}
				fn, ok := lp.info.Uses[id].(*types.Func)
				if !ok {
					return true
				}
				enc := enclosingName()
				pos := a.prog.fset.Position(id.Pos())
				if raw, ok := a.rawSysFlockFunc(fn); ok {
					a.rawViolations = append(a.rawViolations, fmt.Sprintf("%s:%d in %s: direct %s reference", filepath.Base(pos.Filename), pos.Line, enc, raw))
					return true
				}
				flockName, ok := a.fsutilFuncKind(fn)
				if !ok {
					return true
				}
				if !isDirectCallIdent(stack) {
					a.primitiveEscapes = append(a.primitiveEscapes, fmt.Sprintf("%s:%d in %s: escaped function-value reference to fsutil.%s", filepath.Base(pos.Filename), pos.Line, enc, flockName))
					a.unclassified = append(a.unclassified, fmt.Sprintf("%s:%d: %s escapes fsutil.%s as function value", filepath.Base(pos.Filename), pos.Line, enc, flockName))
					a.sites = append(a.sites, lockSite{
						EnclosingFunc: enc,
						FlockFunc:     "fsutil." + flockName,
						Domain:        "",
						Pos:           pos,
					})
					return true
				}
				domain, known := a.siteMap[enc]
				if !known {
					a.unclassified = append(a.unclassified, fmt.Sprintf("%s:%d: %s calls fsutil.%s", filepath.Base(pos.Filename), pos.Line, enc, flockName))
				} else {
					a.matchedKnown[enc]++
				}
				a.sites = append(a.sites, lockSite{
					EnclosingFunc: enc,
					FlockFunc:     "fsutil." + flockName,
					Domain:        domain,
					Pos:           pos,
				})
				return true
			})
		}
	}
}

func (a *lockAnalyzer) fsutilDomainForEnclosing(enclosingName string) []string {
	if dom, known := a.siteMap[enclosingName]; known && dom != "" {
		return []string{dom}
	}
	return []string{"<unclassified:" + enclosingName + ">"}
}

// computeLockReturners finds every function, method, or closure returning an
// unlock func() obtained from fsutil.Flock*, local aliases, interface dispatch,
// returned wrapper closures capturing an unlock variable, or other
// lock-returning helpers (S4-1).
func (a *lockAnalyzer) computeLockReturners() {
	varDomains := map[*types.Var]map[string]bool{}
	varCleanups := map[*types.Var][]funcID{}
	varFuncs := map[*types.Var][]funcID{}
	varFsutil := map[*types.Var][]string{}
	countVarState := func() int {
		n := len(varDomains) + len(varCleanups) + len(varFuncs) + len(varFsutil)
		for _, m := range varDomains {
			n += len(m)
		}
		for _, cids := range varCleanups {
			n += len(cids)
		}
		for _, fns := range varFuncs {
			n += len(fns)
		}
		for _, fsu := range varFsutil {
			n += len(fsu)
		}
		return n
	}

	for changed := true; changed; {
		changed = false
		prevVarCount := countVarState()
		for _, id := range a.sortedFuncIDs() {
			fe := a.funcs[id]
			if fe.pkg.importPath == a.fsutilPath {
				continue
			}
			enclosingName := a.enclosingDeclName(fe)
			returned := map[int]map[string]bool{}
			retCleanups := map[int][]funcID{}
			addRet := func(idx int, doms []string) {
				if len(doms) == 0 {
					return
				}
				if returned[idx] == nil {
					returned[idx] = map[string]bool{}
				}
				for _, d := range doms {
					returned[idx][d] = true
				}
			}
			addRetCleanups := func(idx int, ids []funcID) {
				if len(ids) == 0 {
					return
				}
				retCleanups[idx] = mergeFuncIDs(retCleanups[idx], ids)
			}
			capturedUnlockDomains := func(lit *ast.FuncLit) []string {
				if lit == nil || lit.Body == nil {
					return nil
				}
				domSet := map[string]bool{}
				ast.Inspect(lit.Body, func(n ast.Node) bool {
					if idNode, ok := n.(*ast.Ident); ok {
						if v, ok := fe.pkg.info.Uses[idNode].(*types.Var); ok {
							for d := range varDomains[v] {
								domSet[d] = true
							}
						}
					}
					return true
				})
				return mapKeys(domSet)
			}
			capturedUnlockCleanups := func(lit *ast.FuncLit) []funcID {
				if lit == nil || lit.Body == nil {
					return nil
				}
				var out []funcID
				ast.Inspect(lit.Body, func(n ast.Node) bool {
					if idNode, ok := n.(*ast.Ident); ok {
						if v, ok := fe.pkg.info.Uses[idNode].(*types.Var); ok {
							if cids := varCleanups[v]; len(cids) > 0 {
								out = mergeFuncIDs(out, cids)
							}
						}
					}
					return true
				})
				return out
			}
			resolveCallDoms := func(call *ast.CallExpr) map[int][]string {
				return a.returnedDomainsOfCallMaps(fe.pkg.info, enclosingName, call, varFuncs, varFsutil)
			}
			resolveCallCleanups := func(call *ast.CallExpr) map[int][]funcID {
				return a.returnedCleanupsOfCallMaps(fe.pkg.info, call, varFuncs)
			}
			bindAssign := func(lhs []ast.Expr, rhs []ast.Expr) {
				if len(rhs) == 1 && len(lhs) >= 1 {
					if call, ok := unwrapParens(rhs[0]).(*ast.CallExpr); ok {
						for rIdx, doms := range resolveCallDoms(call) {
							if rIdx < len(lhs) {
								if v := identVar(fe.pkg.info, lhs[rIdx]); v != nil {
									addDomains(varDomains, v, doms)
								}
							}
						}
						for rIdx, cids := range resolveCallCleanups(call) {
							if rIdx < len(lhs) {
								if v := identVar(fe.pkg.info, lhs[rIdx]); v != nil {
									varCleanups[v] = mergeFuncIDs(varCleanups[v], cids)
								}
							}
						}
						return
					}
				}
				for i, lExpr := range lhs {
					if i >= len(rhs) {
						continue
					}
					dst := identVar(fe.pkg.info, lExpr)
					if dst == nil {
						continue
					}
					r := unwrapParens(rhs[i])
					if call, ok := r.(*ast.CallExpr); ok {
						if doms := resolveCallDoms(call)[0]; len(doms) > 0 {
							addDomains(varDomains, dst, doms)
						}
						if cids := resolveCallCleanups(call)[0]; len(cids) > 0 {
							varCleanups[dst] = mergeFuncIDs(varCleanups[dst], cids)
						}
						continue
					}
					if src := identVar(fe.pkg.info, r); src != nil {
						addDomains(varDomains, dst, mapKeys(varDomains[src]))
						if cids := varCleanups[src]; len(cids) > 0 {
							varCleanups[dst] = mergeFuncIDs(varCleanups[dst], cids)
						}
						if fns := varFuncs[src]; len(fns) > 0 {
							varFuncs[dst] = mergeFuncIDs(varFuncs[dst], fns)
						}
						if fsu := varFsutil[src]; len(fsu) > 0 {
							varFsutil[dst] = mergeSortedStrings(varFsutil[dst], fsu)
						}
						continue
					}
					if lit, ok := r.(*ast.FuncLit); ok {
						if lid, exists := a.byLit[lit]; exists {
							varFuncs[dst] = mergeFuncIDs(varFuncs[dst], []funcID{lid})
							if capDoms := capturedUnlockDomains(lit); len(capDoms) > 0 {
								addDomains(varDomains, dst, capDoms)
								varCleanups[dst] = mergeFuncIDs(varCleanups[dst], []funcID{lid})
								if capCids := capturedUnlockCleanups(lit); len(capCids) > 0 {
									varCleanups[dst] = mergeFuncIDs(varCleanups[dst], capCids)
								}
							}
						}
						continue
					}
					if fn := calledTypesFunc(fe.pkg.info, r); fn != nil {
						if _, ok := a.fsutilFuncKind(fn); ok {
							varFsutil[dst] = mergeSortedStrings(varFsutil[dst], a.fsutilDomainForEnclosing(enclosingName))
						} else if fid, exists := a.byTypeFunc[fn]; exists {
							varFuncs[dst] = mergeFuncIDs(varFuncs[dst], []funcID{fid})
						} else if impls := a.resolveInterfaceMethod(fn); len(impls) > 0 {
							varFuncs[dst] = mergeFuncIDs(varFuncs[dst], impls)
						}
					}
				}
			}

			ast.Inspect(fe.body, func(n ast.Node) bool {
				if _, isLit := n.(*ast.FuncLit); isLit {
					return false
				}
				switch s := n.(type) {
				case *ast.DeclStmt:
					if gd, ok := s.Decl.(*ast.GenDecl); ok {
						for _, spec := range gd.Specs {
							vs, ok := spec.(*ast.ValueSpec)
							if !ok || len(vs.Values) == 0 {
								continue
							}
							lhs := make([]ast.Expr, len(vs.Names))
							for i, name := range vs.Names {
								lhs[i] = name
							}
							bindAssign(lhs, vs.Values)
						}
					}
				case *ast.AssignStmt:
					bindAssign(s.Lhs, s.Rhs)
				case *ast.ReturnStmt:
					if len(fe.unlockIdx) == 0 {
						return true
					}
					if len(s.Results) == 0 {
						for _, idx := range fe.unlockIdx {
							if idx < len(fe.resultVars) && fe.resultVars[idx] != nil {
								addRet(idx, mapKeys(varDomains[fe.resultVars[idx]]))
								addRetCleanups(idx, varCleanups[fe.resultVars[idx]])
							}
						}
						return true
					}
					if len(s.Results) == 1 {
						if call, ok := unwrapParens(s.Results[0]).(*ast.CallExpr); ok {
							for rIdx, doms := range resolveCallDoms(call) {
								addRet(rIdx, doms)
							}
							for rIdx, cids := range resolveCallCleanups(call) {
								addRetCleanups(rIdx, cids)
							}
							return true
						}
					}
					for idx, rExpr := range s.Results {
						r := unwrapParens(rExpr)
						if call, ok := r.(*ast.CallExpr); ok {
							addRet(idx, resolveCallDoms(call)[0])
							addRetCleanups(idx, resolveCallCleanups(call)[0])
						} else if lit, ok := r.(*ast.FuncLit); ok {
							if capDoms := capturedUnlockDomains(lit); len(capDoms) > 0 {
								addRet(idx, capDoms)
								if lid, exists := a.byLit[lit]; exists {
									addRetCleanups(idx, []funcID{lid})
								}
								addRetCleanups(idx, capturedUnlockCleanups(lit))
							}
						} else if v := identVar(fe.pkg.info, r); v != nil {
							addRet(idx, mapKeys(varDomains[v]))
							addRetCleanups(idx, varCleanups[v])
						}
					}
				}
				return true
			})

			if len(returned) > 0 {
				if a.lockReturns[id] == nil {
					a.lockReturns[id] = map[int][]string{}
				}
				for idx, domSet := range returned {
					prev := a.lockReturns[id][idx]
					merged := mergeSortedStrings(prev, mapKeys(domSet))
					if !slices.Equal(prev, merged) {
						a.lockReturns[id][idx] = merged
						changed = true
					}
				}
			}
			if len(retCleanups) > 0 {
				if a.lockReturnCleanups[id] == nil {
					a.lockReturnCleanups[id] = map[int][]funcID{}
				}
				for idx, cids := range retCleanups {
					prev := a.lockReturnCleanups[id][idx]
					merged := mergeFuncIDs(prev, cids)
					if !slices.Equal(prev, merged) {
						a.lockReturnCleanups[id][idx] = merged
						changed = true
					}
				}
			}
		}
		if countVarState() != prevVarCount {
			changed = true
		}
	}
}

func (a *lockAnalyzer) returnedDomainsOfCallMaps(
	info *types.Info,
	enclosingName string,
	call *ast.CallExpr,
	varFuncs map[*types.Var][]funcID,
	varFsutil map[*types.Var][]string,
) map[int][]string {
	if _, ok := a.fsutilCallKind(info, call); ok {
		return map[int][]string{0: a.fsutilDomainForEnclosing(enclosingName)}
	}
	fun := unwrapParens(call.Fun)
	if lit, ok := fun.(*ast.FuncLit); ok {
		if lid, exists := a.byLit[lit]; exists {
			return a.lockReturns[lid]
		}
		return nil
	}
	if v := identVar(info, fun); v != nil {
		if fsu := varFsutil[v]; len(fsu) > 0 {
			return map[int][]string{0: slices.Clone(fsu)}
		}
		if fns := varFuncs[v]; len(fns) > 0 {
			return a.mergeTargetLockReturns(fns)
		}
		return nil
	}
	fn := calledTypesFunc(info, fun)
	if fn == nil {
		return nil
	}
	if id, ok := a.byTypeFunc[fn]; ok {
		return a.lockReturns[id]
	}
	if impls := a.resolveInterfaceMethod(fn); len(impls) > 0 {
		return a.mergeTargetLockReturns(impls)
	}
	return nil
}

func (a *lockAnalyzer) returnedCleanupsOfCallMaps(
	info *types.Info,
	call *ast.CallExpr,
	varFuncs map[*types.Var][]funcID,
) map[int][]funcID {
	fun := unwrapParens(call.Fun)
	if lit, ok := fun.(*ast.FuncLit); ok {
		if lid, exists := a.byLit[lit]; exists {
			return a.lockReturnCleanups[lid]
		}
		return nil
	}
	if v := identVar(info, fun); v != nil {
		if fns := varFuncs[v]; len(fns) > 0 {
			return a.mergeTargetLockCleanups(fns)
		}
		return nil
	}
	fn := calledTypesFunc(info, fun)
	if fn == nil {
		return nil
	}
	if id, ok := a.byTypeFunc[fn]; ok {
		return a.lockReturnCleanups[id]
	}
	if impls := a.resolveInterfaceMethod(fn); len(impls) > 0 {
		return a.mergeTargetLockCleanups(impls)
	}
	return nil
}

func (a *lockAnalyzer) mergeTargetLockReturns(targets []funcID) map[int][]string {
	var out map[int][]string
	for _, t := range targets {
		for idx, doms := range a.lockReturns[t] {
			if len(doms) == 0 {
				continue
			}
			if out == nil {
				out = map[int][]string{}
			}
			out[idx] = mergeSortedStrings(out[idx], doms)
		}
	}
	return out
}

func (a *lockAnalyzer) mergeTargetFuncReturns(targets []funcID) (map[int][]funcID, map[int]bool, map[int]bool) {
	var funcs map[int][]funcID
	var unres map[int]bool
	var hasOther map[int]bool
	for _, t := range targets {
		for idx, fns := range a.funcReturns[t] {
			if len(fns) == 0 {
				continue
			}
			if funcs == nil {
				funcs = map[int][]funcID{}
			}
			funcs[idx] = mergeFuncIDs(funcs[idx], fns)
		}
		for idx, u := range a.funcReturnUnres[t] {
			if !u {
				continue
			}
			if unres == nil {
				unres = map[int]bool{}
			}
			unres[idx] = true
		}
		for idx, o := range a.funcReturnHasOther[t] {
			if !o {
				continue
			}
			if hasOther == nil {
				hasOther = map[int]bool{}
			}
			hasOther[idx] = true
		}
	}
	return funcs, unres, hasOther
}

func (a *lockAnalyzer) returnedFuncsOfCallMaps(
	info *types.Info,
	call *ast.CallExpr,
	varFuncs map[*types.Var][]funcID,
	varUnres map[*types.Var]bool,
) (map[int][]funcID, map[int]bool, map[int]bool) {
	fun := unwrapParens(call.Fun)
	if lit, ok := fun.(*ast.FuncLit); ok {
		if lid, exists := a.byLit[lit]; exists {
			return a.mergeTargetFuncReturns([]funcID{lid})
		}
		return nil, nil, nil
	}
	if v := identVar(info, fun); v != nil {
		if fns := varFuncs[v]; len(fns) > 0 {
			rf, ru, ro := a.mergeTargetFuncReturns(fns)
			if varUnres != nil && varUnres[v] {
				if ru == nil {
					ru = map[int]bool{}
				}
				if tv, ok := info.Types[call.Fun]; ok && tv.Type != nil {
					if sig, ok := tv.Type.Underlying().(*types.Signature); ok && sig.Results() != nil {
						for i := 0; i < sig.Results().Len(); i++ {
							if isFuncType(sig.Results().At(i).Type()) && !isContextCancelFunc(sig.Results().At(i).Type()) {
								ru[i] = true
							}
						}
					}
				}
			}
			return rf, ru, ro
		}
		return nil, nil, nil
	}
	fn := calledTypesFunc(info, fun)
	if fn == nil {
		return nil, nil, nil
	}
	if id, ok := a.byTypeFunc[fn]; ok {
		return a.mergeTargetFuncReturns([]funcID{id})
	}
	if impls := a.resolveInterfaceMethod(fn); len(impls) > 0 {
		return a.mergeTargetFuncReturns(impls)
	}
	return nil, nil, nil
}

// collectLexicalBindings runs a whole-program fixed-point pass over all
// package-level variable declarations and function/closure bodies to collect
// callable bindings (closures, named funcs, interface methods, unlock vars,
// returned cleanup closures, and unresolved callables) for captured free
// variables and non-lock function return summaries (S4-1).
func (a *lockAnalyzer) collectLexicalBindings() {
	for _, id := range a.sortedFuncIDs() {
		fe := a.funcs[id]
		for idx, p := range fe.params {
			if p != nil {
				a.lexVarParam[p] = paramRef{owner: id, idx: idx}
			}
		}
	}

	changed := false
	addLexFunc := func(v *types.Var, ids []funcID) {
		if v == nil || len(ids) == 0 {
			return
		}
		prev := a.lexVarFunc[v]
		merged := mergeFuncIDs(prev, ids)
		if !slices.Equal(prev, merged) {
			a.lexVarFunc[v] = merged
			changed = true
		}
	}
	addLexFsutil := func(v *types.Var, doms []string) {
		if v == nil || len(doms) == 0 {
			return
		}
		prev := a.lexVarFsutil[v]
		merged := mergeSortedStrings(prev, doms)
		if !slices.Equal(prev, merged) {
			a.lexVarFsutil[v] = merged
			changed = true
		}
	}
	addLexTokDoms := func(v *types.Var, doms []string) {
		if v == nil || len(doms) == 0 {
			return
		}
		prev := a.lexVarTokDoms[v]
		merged := mergeSortedStrings(prev, doms)
		if !slices.Equal(prev, merged) {
			a.lexVarTokDoms[v] = merged
			changed = true
		}
	}
	addLexTokCleanups := func(v *types.Var, ids []funcID) {
		if v == nil || len(ids) == 0 {
			return
		}
		prev := a.lexVarTokCleanups[v]
		merged := mergeFuncIDs(prev, ids)
		if !slices.Equal(prev, merged) {
			a.lexVarTokCleanups[v] = merged
			changed = true
		}
	}
	markLexUnres := func(v *types.Var) {
		if v == nil || !isFuncType(v.Type()) || isContextCancelFunc(v.Type()) {
			return
		}
		if !a.lexVarUnresolved[v] {
			a.lexVarUnresolved[v] = true
			changed = true
		}
		if !a.lexVarHasNonInline[v] {
			a.lexVarHasNonInline[v] = true
			changed = true
		}
	}
	markLexOther := func(v *types.Var) {
		if v == nil || !isFuncType(v.Type()) {
			return
		}
		if !a.lexVarHasNonInline[v] {
			a.lexVarHasNonInline[v] = true
			changed = true
		}
	}
	addFuncRet := func(fnID funcID, idx int, ids []funcID) {
		if len(ids) == 0 {
			return
		}
		if a.funcReturns[fnID] == nil {
			a.funcReturns[fnID] = map[int][]funcID{}
		}
		prev := a.funcReturns[fnID][idx]
		merged := mergeFuncIDs(prev, ids)
		if !slices.Equal(prev, merged) {
			a.funcReturns[fnID][idx] = merged
			changed = true
		}
	}
	markFuncRetUnres := func(fnID funcID, idx int) {
		if a.funcReturnUnres[fnID] == nil {
			a.funcReturnUnres[fnID] = map[int]bool{}
		}
		if !a.funcReturnUnres[fnID][idx] {
			a.funcReturnUnres[fnID][idx] = true
			changed = true
		}
		if a.funcReturnHasOther[fnID] == nil {
			a.funcReturnHasOther[fnID] = map[int]bool{}
		}
		if !a.funcReturnHasOther[fnID][idx] {
			a.funcReturnHasOther[fnID][idx] = true
			changed = true
		}
	}
	markFuncRetOther := func(fnID funcID, idx int) {
		if a.funcReturnHasOther[fnID] == nil {
			a.funcReturnHasOther[fnID] = map[int]bool{}
		}
		if !a.funcReturnHasOther[fnID][idx] {
			a.funcReturnHasOther[fnID][idx] = true
			changed = true
		}
	}

	bindLexCallSlot := func(info *types.Info, enclosingName string, dst *types.Var, call *ast.CallExpr, slot int) {
		if dst == nil {
			return
		}
		callDoms := a.returnedDomainsOfCallMaps(info, enclosingName, call, a.lexVarFunc, a.lexVarFsutil)
		callCleanups := a.returnedCleanupsOfCallMaps(info, call, a.lexVarFunc)
		if doms := callDoms[slot]; len(doms) > 0 {
			addLexTokDoms(dst, doms)
			addLexTokCleanups(dst, callCleanups[slot])
			return
		}
		if !isFuncType(dst.Type()) {
			return
		}
		if isContextCancelFunc(dst.Type()) {
			markLexOther(dst)
			return
		}
		rf, ru, ro := a.returnedFuncsOfCallMaps(info, call, a.lexVarFunc, a.lexVarUnresolved)
		if fns := rf[slot]; len(fns) > 0 {
			addLexFunc(dst, fns)
		}
		if ro[slot] {
			markLexOther(dst)
		}
		if ru[slot] || (len(rf[slot]) == 0 && !ro[slot]) {
			markLexUnres(dst)
		}
	}

	bindLexAssign := func(info *types.Info, enclosingName string, lhs []ast.Expr, rhs []ast.Expr) {
		if len(rhs) == 1 && len(lhs) >= 1 {
			if call, ok := unwrapParens(rhs[0]).(*ast.CallExpr); ok {
				for rIdx, lExpr := range lhs {
					bindLexCallSlot(info, enclosingName, identVar(info, lExpr), call, rIdx)
				}
				return
			}
		}
		for i, lExpr := range lhs {
			if i >= len(rhs) {
				continue
			}
			dst := identVar(info, lExpr)
			if dst == nil {
				continue
			}
			r := unwrapParens(rhs[i])
			if isNilIdent(r) {
				markLexOther(dst)
				continue
			}
			if call, ok := r.(*ast.CallExpr); ok {
				bindLexCallSlot(info, enclosingName, dst, call, 0)
				continue
			}
			if src := identVar(info, r); src != nil {
				addLexTokDoms(dst, a.lexVarTokDoms[src])
				addLexTokCleanups(dst, a.lexVarTokCleanups[src])
				addLexFunc(dst, a.lexVarFunc[src])
				addLexFsutil(dst, a.lexVarFsutil[src])
				if a.lexVarHasNonInline[src] {
					markLexOther(dst)
				}
				if a.lexVarUnresolved[src] {
					markLexUnres(dst)
				}
				if _, isParam := a.lexVarParam[src]; isParam {
					markLexUnres(dst)
				}
				continue
			}
			if lit, ok := r.(*ast.FuncLit); ok {
				if lid, exists := a.byLit[lit]; exists {
					addLexFunc(dst, []funcID{lid})
				}
				continue
			}
			if fn := calledTypesFunc(info, r); fn != nil {
				if _, ok := a.fsutilFuncKind(fn); ok {
					addLexFsutil(dst, a.fsutilDomainForEnclosing(enclosingName))
				} else if fid, exists := a.byTypeFunc[fn]; exists {
					addLexFunc(dst, []funcID{fid})
				} else if impls := a.resolveInterfaceMethod(fn); len(impls) > 0 {
					addLexFunc(dst, impls)
				} else if isInterfaceMethod(fn) && a.isRepoPkg(fn.Pkg()) {
					markLexUnres(dst)
				} else {
					markLexOther(dst)
				}
				continue
			}
			markLexUnres(dst)
		}
	}

	bindReturnExpr := func(fe *funcEntry, idx int, rExpr ast.Expr) {
		if idx >= len(fe.resultVars) || fe.resultVars[idx] == nil {
			return
		}
		rt := fe.resultVars[idx].Type()
		if !isFuncType(rt) {
			return
		}
		if isContextCancelFunc(rt) {
			markFuncRetOther(fe.id, idx)
			return
		}
		// Skip lock-returning result slots owned by lockReturns/lockReturnCleanups.
		if len(a.lockReturns[fe.id][idx]) > 0 {
			return
		}
		r := unwrapParens(rExpr)
		if isNilIdent(r) {
			markFuncRetOther(fe.id, idx)
			return
		}
		if lit, ok := r.(*ast.FuncLit); ok {
			if lid, exists := a.byLit[lit]; exists {
				addFuncRet(fe.id, idx, []funcID{lid})
			}
			return
		}
		if call, ok := r.(*ast.CallExpr); ok {
			rf, ru, ro := a.returnedFuncsOfCallMaps(fe.pkg.info, call, a.lexVarFunc, a.lexVarUnresolved)
			if fns := rf[0]; len(fns) > 0 {
				addFuncRet(fe.id, idx, fns)
			}
			if ro[0] {
				markFuncRetOther(fe.id, idx)
			}
			if ru[0] || (len(rf[0]) == 0 && !ro[0]) {
				markFuncRetUnres(fe.id, idx)
			}
			return
		}
		if src := identVar(fe.pkg.info, r); src != nil {
			addFuncRet(fe.id, idx, a.lexVarFunc[src])
			addFuncRet(fe.id, idx, a.lexVarTokCleanups[src])
			if a.lexVarHasNonInline[src] {
				markFuncRetOther(fe.id, idx)
			}
			if a.lexVarUnresolved[src] {
				markFuncRetUnres(fe.id, idx)
			}
			if _, isParam := a.lexVarParam[src]; isParam {
				markFuncRetUnres(fe.id, idx)
			}
			return
		}
		if fn := calledTypesFunc(fe.pkg.info, r); fn != nil {
			if fid, exists := a.byTypeFunc[fn]; exists {
				addFuncRet(fe.id, idx, []funcID{fid})
			} else if impls := a.resolveInterfaceMethod(fn); len(impls) > 0 {
				addFuncRet(fe.id, idx, impls)
			} else if isInterfaceMethod(fn) && a.isRepoPkg(fn.Pkg()) {
				markFuncRetUnres(fe.id, idx)
			} else {
				markFuncRetOther(fe.id, idx)
			}
			return
		}
		markFuncRetUnres(fe.id, idx)
	}

	for iter := 0; iter < 16; iter++ {
		changed = false
		// Package-level var initializers.
		for _, lp := range a.prog.pkgs {
			if lp.importPath == a.fsutilPath {
				continue
			}
			enc := lp.importPath + ".<init>"
			for _, file := range lp.files {
				for _, decl := range file.Decls {
					gd, ok := decl.(*ast.GenDecl)
					if !ok || gd.Tok != token.VAR {
						continue
					}
					for _, spec := range gd.Specs {
						vs, ok := spec.(*ast.ValueSpec)
						if !ok {
							continue
						}
						if len(vs.Values) == 0 {
							for _, name := range vs.Names {
								markLexOther(identVar(lp.info, name))
							}
							continue
						}
						lhs := make([]ast.Expr, len(vs.Names))
						for i, name := range vs.Names {
							lhs[i] = name
						}
						bindLexAssign(lp.info, enc, lhs, vs.Values)
					}
				}
			}
		}

		for _, id := range a.sortedFuncIDs() {
			fe := a.funcs[id]
			if fe.pkg.importPath == a.fsutilPath {
				continue
			}
			enclosingName := a.enclosingDeclName(fe)
			ast.Inspect(fe.body, func(n ast.Node) bool {
				if _, isLit := n.(*ast.FuncLit); isLit {
					return false
				}
				switch s := n.(type) {
				case *ast.DeclStmt:
					if gd, ok := s.Decl.(*ast.GenDecl); ok {
						for _, spec := range gd.Specs {
							vs, ok := spec.(*ast.ValueSpec)
							if !ok {
								continue
							}
							if len(vs.Values) == 0 {
								for _, name := range vs.Names {
									markLexOther(identVar(fe.pkg.info, name))
								}
								continue
							}
							lhs := make([]ast.Expr, len(vs.Names))
							for i, name := range vs.Names {
								lhs[i] = name
							}
							bindLexAssign(fe.pkg.info, enclosingName, lhs, vs.Values)
						}
					}
				case *ast.AssignStmt:
					bindLexAssign(fe.pkg.info, enclosingName, s.Lhs, s.Rhs)
				case *ast.ReturnStmt:
					if len(s.Results) == 0 {
						for idx, rv := range fe.resultVars {
							if rv == nil || !isFuncType(rv.Type()) || len(a.lockReturns[fe.id][idx]) > 0 {
								continue
							}
							addFuncRet(fe.id, idx, a.lexVarFunc[rv])
							addFuncRet(fe.id, idx, a.lexVarTokCleanups[rv])
							if a.lexVarHasNonInline[rv] {
								markFuncRetOther(fe.id, idx)
							}
							if a.lexVarUnresolved[rv] {
								markFuncRetUnres(fe.id, idx)
							}
						}
						return true
					}
					if len(s.Results) == 1 && len(fe.resultVars) >= 1 {
						if call, ok := unwrapParens(s.Results[0]).(*ast.CallExpr); ok {
							rf, ru, ro := a.returnedFuncsOfCallMaps(fe.pkg.info, call, a.lexVarFunc, a.lexVarUnresolved)
							for idx, rv := range fe.resultVars {
								if rv == nil || !isFuncType(rv.Type()) || len(a.lockReturns[fe.id][idx]) > 0 {
									continue
								}
								if isContextCancelFunc(rv.Type()) {
									markFuncRetOther(fe.id, idx)
									continue
								}
								if fns := rf[idx]; len(fns) > 0 {
									addFuncRet(fe.id, idx, fns)
								}
								if ro[idx] {
									markFuncRetOther(fe.id, idx)
								}
								if ru[idx] || (len(rf[idx]) == 0 && !ro[idx]) {
									markFuncRetUnres(fe.id, idx)
								}
							}
							return true
						}
					}
					for idx, rExpr := range s.Results {
						bindReturnExpr(fe, idx, rExpr)
					}
				}
				return true
			})
		}
		if !changed {
			break
		}
	}
}

// seedCleanupClosures marks every returned unlock wrapper closure as part of
// cleanup reach and seeds its inherited held lock domains so cleanup bodies
// are analyzed under their protected lock(s) even before any caller runs them.
func (a *lockAnalyzer) seedCleanupClosures() {
	for fnID, byIdx := range a.lockReturnCleanups {
		for idx, cids := range byIdx {
			doms := a.lockReturns[fnID][idx]
			for _, cid := range cids {
				a.isCleanupClosure[cid] = true
				a.inCleanupReach[cid] = true
				if len(doms) > 0 {
					if a.litInitHeld[cid] == nil {
						a.litInitHeld[cid] = map[string]bool{}
					}
					for _, d := range doms {
						a.litInitHeld[cid][d] = true
					}
				}
			}
		}
	}
}

func (a *lockAnalyzer) propagateCleanupReach() bool {
	changed := false
	queue := make([]funcID, 0, len(a.inCleanupReach))
	for id := range a.inCleanupReach {
		queue = append(queue, id)
	}
	slices.Sort(queue)
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		callees := make([]funcID, 0, len(a.allCalls[cur]))
		for next := range a.allCalls[cur] {
			callees = append(callees, next)
		}
		slices.Sort(callees)
		for _, next := range callees {
			if !a.inCleanupReach[next] {
				a.inCleanupReach[next] = true
				changed = true
				queue = append(queue, next)
			}
		}
	}
	return changed
}

// ---------------------------------------------------------------------------
// Path-sensitive intra-procedural lock-liveness abstract interpreter
// ---------------------------------------------------------------------------

type triState uint8

const (
	triUnknown triState = iota
	triFalse
	triTrue
)

type deferKind uint8

const (
	deferNoop deferKind = iota
	deferUnlockToks
	deferInlineClosure
	deferResolvedCall
	deferCallbackParam
)

type deferItem struct {
	kind                 deferKind
	pos                  token.Position
	toks                 []int            // deferUnlockToks / mixed deferResolvedCall: unlock token IDs captured at defer registration
	litID                funcID           // deferInlineClosure: closure literal ID
	targets              []funcID         // deferResolvedCall: callee targets captured at defer registration
	fsutilDoms           []string         // deferResolvedCall: direct/aliased fsutil.Flock* domains
	domsByIdx            map[int][]string // deferResolvedCall: returned lock domains if any
	argToks              [][]int          // captured unlock token IDs per argument index
	argTargets           [][]funcID       // captured func targets per argument index
	argFsutil            [][]string       // captured fsutil alias domains per argument index
	argUnresolved        []bool           // captured unresolved-callable flag per argument index
	argHasNonInline      []bool           // captured non-inline/external/nil callable flag per argument index
	argParamIdx          []int            // captured caller param index per argument (-1 if none)
	cbParamIdx           int              // deferCallbackParam: caller parameter index
	capturedCbParam      *paramRef        // captured outer param invoked via defer (S4-1)
	includeUnchanged     bool             // deferResolvedCall: preserve caller state for external/nil/unresolved branch (S4-3)
	unresolvedMsg        string           // non-empty if unresolved indirect func()-returning call
	unresolvedCleanupMsg string           // non-empty if unresolved call inside returned cleanup reach (S4-1)
}

type execState struct {
	active          map[int]string              // token ID -> lock domain
	tokCleanups     map[int][]funcID            // token ID -> wrapper closure IDs invoked on unlock
	varTok          map[*types.Var]map[int]bool // unlock var -> token IDs
	varFunc         map[*types.Var][]funcID     // local func var -> known targets
	varFsutil       map[*types.Var][]string     // local alias of fsutil.Flock* -> domains
	varUnresolved   map[*types.Var]bool         // local func var assigned an unresolved callable on some path
	varHasNonInline map[*types.Var]bool         // local func var may hold external/nil/unresolved callable (S4-3)
	varLexUnlock    map[*types.Var]bool         // local copy of a captured lexical unlock variable (S4-1)
	errGuard        map[*types.Var][]int        // err var from lock acquire -> token IDs
	nilness         map[*types.Var]triState     // triTrue = non-nil, triFalse = nil
	boolFacts       map[string]triState         // condKey -> known truth value
	defers          []deferItem
	returned        bool
}

func newExecState(initHeld map[string]bool) *execState {
	s := &execState{
		active:          map[int]string{},
		tokCleanups:     map[int][]funcID{},
		varTok:          map[*types.Var]map[int]bool{},
		varFunc:         map[*types.Var][]funcID{},
		varFsutil:       map[*types.Var][]string{},
		varUnresolved:   map[*types.Var]bool{},
		varHasNonInline: map[*types.Var]bool{},
		varLexUnlock:    map[*types.Var]bool{},
		errGuard:        map[*types.Var][]int{},
		nilness:         map[*types.Var]triState{},
		boolFacts:       map[string]triState{},
	}
	tok := -1
	for _, d := range mapKeys(initHeld) {
		s.active[tok] = d
		tok--
	}
	return s
}

func (s *execState) clone() *execState {
	c := &execState{
		active:          make(map[int]string, len(s.active)),
		tokCleanups:     make(map[int][]funcID, len(s.tokCleanups)),
		varTok:          make(map[*types.Var]map[int]bool, len(s.varTok)),
		varFunc:         make(map[*types.Var][]funcID, len(s.varFunc)),
		varFsutil:       make(map[*types.Var][]string, len(s.varFsutil)),
		varUnresolved:   make(map[*types.Var]bool, len(s.varUnresolved)),
		varHasNonInline: make(map[*types.Var]bool, len(s.varHasNonInline)),
		varLexUnlock:    make(map[*types.Var]bool, len(s.varLexUnlock)),
		errGuard:        make(map[*types.Var][]int, len(s.errGuard)),
		nilness:         make(map[*types.Var]triState, len(s.nilness)),
		boolFacts:       make(map[string]triState, len(s.boolFacts)),
		defers:          slices.Clone(s.defers),
		returned:        s.returned,
	}
	for k, v := range s.active {
		c.active[k] = v
	}
	for k, v := range s.tokCleanups {
		c.tokCleanups[k] = slices.Clone(v)
	}
	for k, set := range s.varTok {
		cp := make(map[int]bool, len(set))
		for t := range set {
			cp[t] = true
		}
		c.varTok[k] = cp
	}
	for k, v := range s.varFunc {
		c.varFunc[k] = slices.Clone(v)
	}
	for k, v := range s.varFsutil {
		c.varFsutil[k] = slices.Clone(v)
	}
	for k, v := range s.varUnresolved {
		c.varUnresolved[k] = v
	}
	for k, v := range s.varHasNonInline {
		c.varHasNonInline[k] = v
	}
	for k, v := range s.varLexUnlock {
		c.varLexUnlock[k] = v
	}
	for k, v := range s.errGuard {
		c.errGuard[k] = slices.Clone(v)
	}
	for k, v := range s.nilness {
		c.nilness[k] = v
	}
	for k, v := range s.boolFacts {
		c.boolFacts[k] = v
	}
	return c
}

func (s *execState) activeDomains() []string {
	set := map[string]bool{}
	for _, d := range s.active {
		set[d] = true
	}
	return mapKeys(set)
}

func (s *execState) releaseToken(t int) {
	delete(s.active, t)
	for _, set := range s.varTok {
		delete(set, t)
	}
}

func (s *execState) lockSignature() string {
	var parts []string
	parts = append(parts, "A:"+strings.Join(s.activeDomains(), ","))
	var varParts []string
	for v, toks := range s.varTok {
		domSet := map[string]bool{}
		for t := range toks {
			if d, ok := s.active[t]; ok {
				domSet[d] = true
			}
		}
		if len(domSet) > 0 {
			varParts = append(varParts, fmt.Sprintf("%s@%d=%s", v.Name(), v.Pos(), strings.Join(mapKeys(domSet), ",")))
		}
	}
	slices.Sort(varParts)
	if len(varParts) > 0 {
		parts = append(parts, "V:"+strings.Join(varParts, ";"))
	}
	var cleanupParts []string
	for tok, cids := range s.tokCleanups {
		if dom, ok := s.active[tok]; ok && len(cids) > 0 {
			cs := make([]string, len(cids))
			for i, id := range cids {
				cs[i] = string(id)
			}
			cleanupParts = append(cleanupParts, dom+"="+strings.Join(cs, ","))
		}
	}
	slices.Sort(cleanupParts)
	if len(cleanupParts) > 0 {
		parts = append(parts, "K:"+strings.Join(cleanupParts, ";"))
	}
	if len(s.active) > 0 {
		// Keep local func-variable bindings distinct while locks are live so
		// correlated branches (e.g., `if early { f = func() { u() } }; defer f()`)
		// preserve branch predicates across deferred unlocks without merging
		// into spurious leaked-lock paths (S4-3).
		var fnParts []string
		seenFnVars := map[*types.Var]bool{}
		for v := range s.varFunc {
			seenFnVars[v] = true
		}
		for v, o := range s.varHasNonInline {
			if o {
				seenFnVars[v] = true
			}
		}
		for v, u := range s.varUnresolved {
			if u {
				seenFnVars[v] = true
			}
		}
		for v := range seenFnVars {
			fns := s.varFunc[v]
			fs := make([]string, len(fns))
			for i, id := range fns {
				fs[i] = string(id)
			}
			flags := ""
			if s.varHasNonInline[v] {
				flags += "O"
			}
			if s.varUnresolved[v] {
				flags += "U"
			}
			fnParts = append(fnParts, fmt.Sprintf("%s@%d=%s:%s", v.Name(), v.Pos(), strings.Join(fs, ","), flags))
		}
		slices.Sort(fnParts)
		if len(fnParts) > 0 {
			parts = append(parts, "F:"+strings.Join(fnParts, ";"))
		}
	}
	var deferParts []string
	for _, d := range s.defers {
		switch d.kind {
		case deferUnlockToks:
			domSet := map[string]bool{}
			for _, t := range d.toks {
				if dom, ok := s.active[t]; ok {
					domSet[dom] = true
				}
			}
			if len(domSet) > 0 {
				deferParts = append(deferParts, "U:"+strings.Join(mapKeys(domSet), ","))
			}
		case deferInlineClosure:
			deferParts = append(deferParts, "L:"+string(d.litID))
		case deferResolvedCall:
			var dp []string
			if len(d.toks) > 0 {
				domSet := map[string]bool{}
				for _, t := range d.toks {
					if dom, ok := s.active[t]; ok {
						domSet[dom] = true
					}
				}
				if len(domSet) > 0 {
					dp = append(dp, "U:"+strings.Join(mapKeys(domSet), ","))
				}
			}
			if len(d.targets) > 0 {
				ts := make([]string, len(d.targets))
				for i, id := range d.targets {
					ts[i] = string(id)
				}
				dp = append(dp, "C:"+strings.Join(ts, ","))
			}
			if len(d.fsutilDoms) > 0 {
				dp = append(dp, "F:"+strings.Join(d.fsutilDoms, ","))
			}
			if d.includeUnchanged {
				dp = append(dp, "X")
			}
			if len(dp) > 0 {
				deferParts = append(deferParts, strings.Join(dp, "+"))
			}
		case deferCallbackParam:
			deferParts = append(deferParts, fmt.Sprintf("P:%d", d.cbParamIdx))
		}
	}
	if len(deferParts) > 0 {
		parts = append(parts, "D:"+strings.Join(deferParts, ";"))
	}
	return strings.Join(parts, "|")
}

// mergeStates collapses states that hold the exact same lock set, unlock
// variable bindings, and defer stack, keeping only path facts that agree across
// merged states. States with different active lock sets stay distinct so
// correlated guards (such as `if rec != nil { release() }` or `if r.DryRun { return }`)
// remain path-sensitive without exponential blowup.
func mergeStates(in []*execState) []*execState {
	var live []*execState
	for _, s := range in {
		if !s.returned {
			live = append(live, s)
		}
	}
	if len(live) <= 1 {
		return live
	}
	groups := map[string][]*execState{}
	var keys []string
	for _, s := range live {
		k := s.lockSignature()
		if _, exists := groups[k]; !exists {
			keys = append(keys, k)
		}
		groups[k] = append(groups[k], s)
	}
	slices.Sort(keys)
	out := make([]*execState, 0, len(keys))
	for _, k := range keys {
		g := groups[k]
		if len(g) == 1 {
			out = append(out, g[0])
			continue
		}
		m := g[0].clone()
		anyVarFunc := map[*types.Var]bool{}
		for v, fns := range m.varFunc {
			if len(fns) > 0 {
				anyVarFunc[v] = true
			}
		}
		for _, other := range g[1:] {
			for v, st := range m.nilness {
				if other.nilness[v] != st {
					delete(m.nilness, v)
				}
			}
			for b, st := range m.boolFacts {
				if other.boolFacts[b] != st {
					delete(m.boolFacts, b)
				}
			}
			for v, fns := range other.varFunc {
				if len(fns) > 0 {
					anyVarFunc[v] = true
				}
				m.varFunc[v] = mergeFuncIDs(m.varFunc[v], fns)
			}
			for v, fsu := range other.varFsutil {
				m.varFsutil[v] = mergeSortedStrings(m.varFsutil[v], fsu)
			}
			for v, unres := range other.varUnresolved {
				if unres {
					m.varUnresolved[v] = true
				}
			}
			for v, otherTarget := range other.varHasNonInline {
				if otherTarget {
					m.varHasNonInline[v] = true
				}
			}
			for v, lu := range other.varLexUnlock {
				if lu {
					m.varLexUnlock[v] = true
				}
			}
			for v, toks := range m.errGuard {
				if !slices.Equal(other.errGuard[v], toks) {
					delete(m.errGuard, v)
				}
			}
		}
		// If a func var had known targets on one merged path and NO func target
		// on another merged path (e.g. nil, external func, or uninitialized),
		// preserve the unchanged caller state when invoked (S4-3).
		for v := range anyVarFunc {
			for _, s := range g {
				if len(s.varFunc[v]) == 0 {
					m.varHasNonInline[v] = true
					break
				}
			}
		}
		out = append(out, m)
	}
	return out
}

func (a *lockAnalyzer) analyzeFunc(fe *funcEntry) {
	if fe.pkg.importPath == a.fsutilPath {
		return
	}
	// Lock-returning helpers are analyzed when called by their callers; still
	// check whether a helper acquires another lock internally before returning.
	initHeld := a.litInitHeld[fe.id]
	states := []*execState{newExecState(initHeld)}
	states = a.execStmts(fe, fe.body.List, states, nil)
	// Implicit return at end of function runs deferred calls in LIFO order.
	endPos := a.prog.fset.Position(fe.body.Rbrace)
	var live []*execState
	for _, s := range states {
		if !s.returned {
			live = append(live, s)
		}
	}
	for _, s := range a.runDefers(fe, live) {
		a.checkLeakedLocks(fe, s, endPos, nil, false)
	}
}

// checkLeakedLocks fails closed when a function exits with a live lock token
// (acquired inside fe, i.e., tok > 0) that was neither unlocked nor transferred
// to callers via tracked a.lockReturns[fe.id] ownership (S4-1).
func (a *lockAnalyzer) checkLeakedLocks(fe *funcEntry, st *execState, pos token.Position, results []ast.Expr, isExplicitReturn bool) {
	if len(a.inlineExits) > 0 {
		return
	}
	transferred := map[string]bool{}
	if isExplicitReturn || len(fe.resultVars) > 0 {
		for idx, doms := range a.lockReturns[fe.id] {
			// If an explicit return passes literal `nil` in this unlock slot
			// (e.g. an error path that forgot to unlock), do not count it as transferred.
			if isExplicitReturn && len(results) > 1 && idx < len(results) && isNilIdent(unwrapParens(results[idx])) {
				continue
			}
			for _, d := range doms {
				transferred[d] = true
			}
		}
	}
	var leaked []string
	seen := map[string]bool{}
	for tok, dom := range st.active {
		if tok <= 0 || transferred[dom] || seen[dom] {
			continue
		}
		seen[dom] = true
		leaked = append(leaked, dom)
	}
	slices.Sort(leaked)
	for _, dom := range leaked {
		msg := fmt.Sprintf("%s:%d in %s: live lock %q escapes function without unlock or tracked return ownership",
			filepath.Base(pos.Filename), pos.Line, fe.display, dom)
		a.untransferredLocks[msg] = true
	}
}

type loopExits struct {
	breaks    []*execState
	continues []*execState
}

func (a *lockAnalyzer) execStmts(fe *funcEntry, stmts []ast.Stmt, states []*execState, loop *loopExits) []*execState {
	for _, stmt := range stmts {
		if len(states) == 0 {
			break
		}
		states = a.execStmt(fe, stmt, states, loop)
		states = mergeStates(states)
	}
	return states
}

func (a *lockAnalyzer) execStmt(fe *funcEntry, stmt ast.Stmt, states []*execState, loop *loopExits) []*execState {
	switch s := stmt.(type) {
	case *ast.BlockStmt:
		return a.execStmts(fe, s.List, states, loop)

	case *ast.DeclStmt:
		if gd, ok := s.Decl.(*ast.GenDecl); ok {
			for _, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				if len(vs.Values) == 1 && len(vs.Names) >= 1 {
					lhs := make([]ast.Expr, len(vs.Names))
					for i, name := range vs.Names {
						lhs[i] = name
					}
					for _, st := range states {
						a.execAssignExprs(fe, lhs, vs.Values, st)
					}
					continue
				}
				for i, name := range vs.Names {
					v, _ := fe.pkg.info.Defs[name].(*types.Var)
					if i < len(vs.Values) {
						for _, st := range states {
							a.evalExpr(fe, vs.Values[i], st)
							if v != nil {
								a.updateVarFromExpr(fe, st, v, vs.Values[i])
							}
						}
					} else if v != nil {
						for _, st := range states {
							st.nilness[v] = triFalse // zero value: nil for pointer/func/slice/iface
							if isFuncType(v.Type()) {
								st.varHasNonInline[v] = true
							}
							if isBoolType(v.Type()) {
								st.boolFacts[varFactKey(v)] = triFalse
							}
						}
					}
				}
			}
		}
		return states

	case *ast.AssignStmt:
		for _, st := range states {
			a.execAssignExprs(fe, s.Lhs, s.Rhs, st)
		}
		return states

	case *ast.ExprStmt:
		if call, ok := unwrapParens(s.X).(*ast.CallExpr); ok {
			var out []*execState
			for _, st := range states {
				_, next := a.evalCallMulti(fe, call, st, false)
				out = append(out, next...)
			}
			return mergeStates(out)
		}
		for _, st := range states {
			a.evalExpr(fe, s.X, st)
		}
		return states

	case *ast.DeferStmt:
		for _, st := range states {
			st.defers = append(st.defers, a.captureDefer(fe, s.Call, st))
		}
		return states

	case *ast.GoStmt:
		for _, st := range states {
			for _, arg := range s.Call.Args {
				a.evalExpr(fe, arg, st)
			}
			// Detached goroutine runs asynchronously: do not inherit outer locks.
		}
		return states

	case *ast.ReturnStmt:
		// Evaluate ALL return expressions while active locks are still held,
		// before running deferred unlocks (S4-1). Any lock acquired directly
		// inside a return expression is live across the function's own defers.
		retPos := a.prog.fset.Position(s.Pos())
		for _, st := range states {
			for _, resExpr := range s.Results {
				if call, ok := unwrapParens(resExpr).(*ast.CallExpr); ok {
					domsByIdx := a.evalCall(fe, call, st, false)
					for _, idx := range sortedIntKeys(domsByIdx) {
						for _, d := range domsByIdx[idx] {
							a.nextTok++
							st.active[a.nextTok] = d
						}
					}
					continue
				}
				a.evalExpr(fe, resExpr, st)
			}
			exited := a.runDefers(fe, []*execState{st})
			if len(a.inlineExits) > 0 {
				top := len(a.inlineExits) - 1
				a.inlineExits[top] = append(a.inlineExits[top], exited...)
			} else {
				for _, es := range exited {
					a.checkLeakedLocks(fe, es, retPos, s.Results, true)
					es.returned = true
				}
			}
		}
		return nil

	case *ast.IfStmt:
		if s.Init != nil {
			states = a.execStmt(fe, s.Init, states, loop)
		}
		var thenIn, elseIn []*execState
		for _, st := range states {
			a.evalExpr(fe, s.Cond, st)
			tSt, fSt := a.splitOnCond(fe, s.Cond, st)
			if tSt != nil {
				thenIn = append(thenIn, tSt)
			}
			if fSt != nil {
				elseIn = append(elseIn, fSt)
			}
		}
		thenOut := a.execStmts(fe, s.Body.List, mergeStates(thenIn), loop)
		var elseOut []*execState
		if s.Else != nil {
			elseOut = a.execStmt(fe, s.Else, mergeStates(elseIn), loop)
		} else {
			elseOut = elseIn
		}
		return mergeStates(append(thenOut, elseOut...))

	case *ast.SwitchStmt:
		if s.Init != nil {
			states = a.execStmt(fe, s.Init, states, loop)
		}
		if s.Tag != nil {
			for _, st := range states {
				a.evalExpr(fe, s.Tag, st)
			}
		}
		var out []*execState
		remaining := states
		hasDefault := false
		for _, raw := range s.Body.List {
			cc, ok := raw.(*ast.CaseClause)
			if !ok {
				continue
			}
			if len(cc.List) == 0 {
				hasDefault = true
				out = append(out, a.execStmts(fe, cc.Body, mergeStates(remaining), loop)...)
				remaining = nil
				continue
			}
			if s.Tag == nil && len(cc.List) == 1 {
				var matched, nextRem []*execState
				for _, st := range remaining {
					a.evalExpr(fe, cc.List[0], st)
					tSt, fSt := a.splitOnCond(fe, cc.List[0], st)
					if tSt != nil {
						matched = append(matched, tSt)
					}
					if fSt != nil {
						nextRem = append(nextRem, fSt)
					}
				}
				out = append(out, a.execStmts(fe, cc.Body, mergeStates(matched), loop)...)
				remaining = nextRem
			} else {
				var cloned []*execState
				for _, st := range remaining {
					c := st.clone()
					for _, expr := range cc.List {
						a.evalExpr(fe, expr, c)
					}
					cloned = append(cloned, c)
				}
				out = append(out, a.execStmts(fe, cc.Body, mergeStates(cloned), loop)...)
			}
		}
		if !hasDefault {
			out = append(out, remaining...)
		}
		return mergeStates(out)

	case *ast.TypeSwitchStmt:
		if s.Init != nil {
			states = a.execStmt(fe, s.Init, states, loop)
		}
		if s.Assign != nil {
			states = a.execStmt(fe, s.Assign, states, loop)
		}
		var out []*execState
		hasDefault := false
		for _, raw := range s.Body.List {
			cc, ok := raw.(*ast.CaseClause)
			if !ok {
				continue
			}
			if len(cc.List) == 0 {
				hasDefault = true
			}
			cloned := make([]*execState, len(states))
			for i, st := range states {
				cloned[i] = st.clone()
			}
			out = append(out, a.execStmts(fe, cc.Body, cloned, loop)...)
		}
		if !hasDefault {
			out = append(out, states...)
		}
		return mergeStates(out)

	case *ast.SelectStmt:
		var out []*execState
		for _, raw := range s.Body.List {
			cc, ok := raw.(*ast.CommClause)
			if !ok {
				continue
			}
			cloned := make([]*execState, len(states))
			for i, st := range states {
				cloned[i] = st.clone()
			}
			if cc.Comm != nil {
				cloned = a.execStmt(fe, cc.Comm, cloned, loop)
			}
			out = append(out, a.execStmts(fe, cc.Body, cloned, loop)...)
		}
		return mergeStates(out)

	case *ast.ForStmt:
		if s.Init != nil {
			states = a.execStmt(fe, s.Init, states, loop)
		}
		return a.execLoop(fe, s.Cond, s.Post, s.Body, states)

	case *ast.RangeStmt:
		for _, st := range states {
			a.evalExpr(fe, s.X, st)
		}
		return a.execLoop(fe, nil, nil, s.Body, states)

	case *ast.BranchStmt:
		if loop == nil {
			return states
		}
		switch s.Tok {
		case token.BREAK:
			loop.breaks = append(loop.breaks, states...)
			return nil
		case token.CONTINUE:
			loop.continues = append(loop.continues, states...)
			return nil
		}
		return states

	case *ast.LabeledStmt:
		return a.execStmt(fe, s.Stmt, states, loop)

	case *ast.IncDecStmt:
		for _, st := range states {
			a.evalExpr(fe, s.X, st)
		}
		return states

	case *ast.SendStmt:
		for _, st := range states {
			a.evalExpr(fe, s.Chan, st)
			a.evalExpr(fe, s.Value, st)
		}
		return states

	default:
		return states
	}
}

func (a *lockAnalyzer) execLoop(fe *funcEntry, cond ast.Expr, post ast.Stmt, body *ast.BlockStmt, entry []*execState) []*execState {
	// Run loop body up to 3 iterations (fixed point over active lock sets):
	// if a lock is acquired inside the loop and never unlocked (e.g., via defer),
	// iteration 2 enters with that lock still active and immediately reports L -> L.
	var exits []*execState
	cur := mergeStates(entry)
	seenSigs := map[string]bool{}
	for _, st := range cur {
		exits = append(exits, st.clone())
		seenSigs[st.lockSignature()] = true
	}
	for iter := 0; iter < 3 && len(cur) > 0; iter++ {
		if cond != nil {
			for _, st := range cur {
				a.evalExpr(fe, cond, st)
			}
		}
		innerLoop := &loopExits{}
		bodyIn := make([]*execState, len(cur))
		for i, st := range cur {
			bodyIn[i] = st.clone()
		}
		end := a.execStmts(fe, body.List, bodyIn, innerLoop)
		exits = append(exits, innerLoop.breaks...)
		cont := mergeStates(append(end, innerLoop.continues...))
		if post != nil {
			cont = a.execStmt(fe, post, cont, nil)
		}
		exits = append(exits, cont...)

		var next []*execState
		for _, st := range cont {
			sig := st.lockSignature()
			if !seenSigs[sig] {
				seenSigs[sig] = true
				next = append(next, st)
			} else if iter == 0 {
				// Always run at least a second iteration for loops that hold a
				// lock acquired on iteration 1 even if the signature matched.
				if len(st.active) > 0 {
					next = append(next, st)
				}
			}
		}
		cur = mergeStates(next)
	}
	return mergeStates(exits)
}

func (a *lockAnalyzer) execAssignExprs(fe *funcEntry, lhs []ast.Expr, rhs []ast.Expr, st *execState) {
	// Handle single multi-return call: `unlock, err := LockX(...)` (including
	// interface methods, local aliases, closures, and direct/aliased fsutil.Flock*).
	if len(rhs) == 1 {
		if call, ok := unwrapParens(rhs[0]).(*ast.CallExpr); ok {
			// Evaluate call effects FIRST (args, receiver, callee internal locks,
			// callback propagation, unresolved indirect check, and direct acquires).
			domsByIdx := a.evalCall(fe, call, st, false)
			if len(domsByIdx) > 0 {
				var errVar *types.Var
				for _, l := range lhs {
					if v := identVar(fe.pkg.info, l); v != nil && isErrorType(v.Type()) {
						errVar = v
					}
				}
				// Reset LHS bindings first.
				for _, l := range lhs {
					if v := identVar(fe.pkg.info, l); v != nil {
						delete(st.varTok, v)
						delete(st.varFunc, v)
						delete(st.varFsutil, v)
						delete(st.varUnresolved, v)
						delete(st.varHasNonInline, v)
						delete(st.varLexUnlock, v)
						delete(st.errGuard, v)
						delete(st.nilness, v)
						delete(st.boolFacts, varFactKey(v))
					}
				}
				cleanupsByIdx := a.callReturnCleanups(fe, call, st)
				var acquiredToks []int
				for _, idx := range sortedIntKeys(domsByIdx) {
					var unlockVar *types.Var
					if idx < len(lhs) {
						unlockVar = identVar(fe.pkg.info, lhs[idx])
					}
					for _, d := range domsByIdx[idx] {
						a.nextTok++
						tok := a.nextTok
						st.active[tok] = d
						if cids := cleanupsByIdx[idx]; len(cids) > 0 {
							st.tokCleanups[tok] = slices.Clone(cids)
						}
						acquiredToks = append(acquiredToks, tok)
						if unlockVar != nil {
							if st.varTok[unlockVar] == nil {
								st.varTok[unlockVar] = map[int]bool{}
							}
							st.varTok[unlockVar][tok] = true
							st.nilness[unlockVar] = triTrue
						}
					}
				}
				if errVar != nil && len(acquiredToks) > 0 {
					st.errGuard[errVar] = acquiredToks
				}
				return
			}
			// Call returned no lock domains; update LHS bindings from non-lock
			// function return summaries without re-evaluating call.
			retFuncs, retUnres, retOther := a.callReturnFuncs(fe, call, st)
			for rIdx, l := range lhs {
				if v := identVar(fe.pkg.info, l); v != nil {
					delete(st.varTok, v)
					delete(st.varFunc, v)
					delete(st.varFsutil, v)
					delete(st.varUnresolved, v)
					delete(st.varHasNonInline, v)
					delete(st.varLexUnlock, v)
					delete(st.errGuard, v)
					delete(st.nilness, v)
					delete(st.boolFacts, varFactKey(v))
					if fns := retFuncs[rIdx]; len(fns) > 0 {
						st.varFunc[v] = slices.Clone(fns)
						st.nilness[v] = triTrue
					}
					if retOther[rIdx] {
						st.varHasNonInline[v] = true
					}
					if isFuncType(v.Type()) {
						if isContextCancelFunc(v.Type()) {
							st.varHasNonInline[v] = true
						} else if retUnres[rIdx] || (len(retFuncs[rIdx]) == 0 && !retOther[rIdx]) {
							st.varUnresolved[v] = true
							st.varHasNonInline[v] = true
						}
					}
				}
			}
			return
		}
	}

	// Normal assignments: evaluate RHS expressions, then update LHS bindings.
	for _, r := range rhs {
		a.evalExpr(fe, r, st)
	}
	for i, l := range lhs {
		v := identVar(fe.pkg.info, l)
		if v == nil {
			continue
		}
		delete(st.errGuard, v)
		if i < len(rhs) {
			a.updateVarFromExpr(fe, st, v, rhs[i])
		} else {
			delete(st.varTok, v)
			delete(st.varFunc, v)
			delete(st.varFsutil, v)
			delete(st.varUnresolved, v)
			delete(st.varHasNonInline, v)
			delete(st.varLexUnlock, v)
			delete(st.nilness, v)
			delete(st.boolFacts, varFactKey(v))
		}
	}
}

func (a *lockAnalyzer) updateVarFromExpr(fe *funcEntry, st *execState, dst *types.Var, rhs ast.Expr) {
	delete(st.varTok, dst)
	delete(st.varFunc, dst)
	delete(st.varFsutil, dst)
	delete(st.varUnresolved, dst)
	delete(st.varHasNonInline, dst)
	delete(st.varLexUnlock, dst)
	delete(st.nilness, dst)
	delete(st.boolFacts, varFactKey(dst))

	markUnresolvedIfFn := func() {
		if !isFuncType(dst.Type()) {
			return
		}
		if isContextCancelFunc(dst.Type()) {
			st.varHasNonInline[dst] = true
			return
		}
		st.varUnresolved[dst] = true
		st.varHasNonInline[dst] = true
	}

	switch x := unwrapParens(rhs).(type) {
	case *ast.Ident:
		if x.Name == "nil" {
			st.nilness[dst] = triFalse
			if isFuncType(dst.Type()) {
				st.varHasNonInline[dst] = true
			}
			return
		}
		if x.Name == "true" {
			st.boolFacts[varFactKey(dst)] = triTrue
			return
		}
		if x.Name == "false" {
			st.boolFacts[varFactKey(dst)] = triFalse
			return
		}
		if src := identVar(fe.pkg.info, x); src != nil {
			hasLocal := len(st.varTok[src]) > 0 || len(st.varFunc[src]) > 0 || len(st.varFsutil[src]) > 0 || st.varLexUnlock[src] || st.varUnresolved[src] || st.varHasNonInline[src]
			if hasLocal || fe.isLocalVar(src) {
				if toks, ok := st.varTok[src]; ok && len(toks) > 0 {
					cp := make(map[int]bool, len(toks))
					for t := range toks {
						cp[t] = true
					}
					st.varTok[dst] = cp
				}
				if fns, ok := st.varFunc[src]; ok {
					st.varFunc[dst] = slices.Clone(fns)
				}
				if fsu, ok := st.varFsutil[src]; ok {
					st.varFsutil[dst] = slices.Clone(fsu)
				}
				if st.varHasNonInline[src] {
					st.varHasNonInline[dst] = true
				}
				if st.varLexUnlock[src] {
					st.varLexUnlock[dst] = true
				}
				if st.varUnresolved[src] || (len(st.varTok[src]) == 0 && len(st.varFunc[src]) == 0 && len(st.varFsutil[src]) == 0 && !st.varLexUnlock[src] && st.nilness[src] != triFalse) {
					markUnresolvedIfFn()
				}
				if n, ok := st.nilness[src]; ok {
					st.nilness[dst] = n
				}
				if b, ok := st.boolFacts[varFactKey(src)]; ok {
					st.boolFacts[varFactKey(dst)] = b
				}
			} else {
				// Copying a captured outer or package-level variable into a local var.
				var fns []funcID
				if len(a.lexVarTokDoms[src]) > 0 {
					st.varLexUnlock[dst] = true
					st.nilness[dst] = triTrue
				}
				if len(a.lexVarTokCleanups[src]) > 0 {
					fns = mergeFuncIDs(fns, a.lexVarTokCleanups[src])
				}
				if len(a.lexVarFunc[src]) > 0 {
					fns = mergeFuncIDs(fns, a.lexVarFunc[src])
				}
				if len(fns) > 0 {
					st.varFunc[dst] = fns
					st.nilness[dst] = triTrue
				}
				if len(a.lexVarFsutil[src]) > 0 {
					st.varFsutil[dst] = slices.Clone(a.lexVarFsutil[src])
					st.nilness[dst] = triTrue
				}
				if a.lexVarHasNonInline[src] {
					st.varHasNonInline[dst] = true
				}
				if a.lexVarUnresolved[src] || (len(a.lexVarTokDoms[src]) == 0 && len(fns) == 0 && len(a.lexVarFsutil[src]) == 0) {
					markUnresolvedIfFn()
				}
			}
		} else if fn, ok := fe.pkg.info.Uses[x].(*types.Func); ok {
			if _, ok := a.fsutilFuncKind(fn); ok {
				st.varFsutil[dst] = a.fsutilDomainForEnclosing(a.enclosingDeclName(fe))
			} else if id, exists := a.byTypeFunc[fn]; exists {
				st.varFunc[dst] = []funcID{id}
			} else if impls := a.resolveInterfaceMethod(fn); len(impls) > 0 {
				st.varFunc[dst] = impls
			} else if isInterfaceMethod(fn) && a.isRepoPkg(fn.Pkg()) {
				markUnresolvedIfFn()
			} else if isFuncType(dst.Type()) {
				st.varHasNonInline[dst] = true
			}
			st.nilness[dst] = triTrue
		}
	case *ast.CallExpr:
		retFuncs, retUnres, retOther := a.callReturnFuncs(fe, x, st)
		if fns := retFuncs[0]; len(fns) > 0 {
			st.varFunc[dst] = slices.Clone(fns)
			st.nilness[dst] = triTrue
		}
		if retOther[0] {
			st.varHasNonInline[dst] = true
		}
		if retUnres[0] || (len(retFuncs[0]) == 0 && !retOther[0]) {
			markUnresolvedIfFn()
		}
	case *ast.UnaryExpr:
		if x.Op == token.AND {
			st.nilness[dst] = triTrue
		}
	case *ast.CompositeLit:
		st.nilness[dst] = triTrue
	case *ast.FuncLit:
		st.nilness[dst] = triTrue
		if id, ok := a.byLit[x]; ok {
			st.varFunc[dst] = []funcID{id}
		}
	case *ast.SelectorExpr:
		if fn := calledTypesFunc(fe.pkg.info, x); fn != nil {
			if _, ok := a.fsutilFuncKind(fn); ok {
				st.varFsutil[dst] = a.fsutilDomainForEnclosing(a.enclosingDeclName(fe))
			} else if id, exists := a.byTypeFunc[fn]; exists {
				st.varFunc[dst] = []funcID{id}
			} else if impls := a.resolveInterfaceMethod(fn); len(impls) > 0 {
				st.varFunc[dst] = impls
			} else if isInterfaceMethod(fn) && a.isRepoPkg(fn.Pkg()) {
				markUnresolvedIfFn()
			} else if isFuncType(dst.Type()) {
				st.varHasNonInline[dst] = true
			}
			st.nilness[dst] = triTrue
		} else {
			markUnresolvedIfFn()
		}
	default:
		markUnresolvedIfFn()
	}
}

func (a *lockAnalyzer) splitOnCond(fe *funcEntry, cond ast.Expr, st *execState) (thenSt, elseSt *execState) {
	switch c := cond.(type) {
	case *ast.ParenExpr:
		return a.splitOnCond(fe, c.X, st)

	case *ast.UnaryExpr:
		if c.Op == token.NOT {
			t, f := a.splitOnCond(fe, c.X, st)
			return f, t
		}

	case *ast.BinaryExpr:
		if c.Op == token.EQL || c.Op == token.NEQ {
			v, isNilCmp := nilCompareVar(fe.pkg.info, c)
			if isNilCmp && v != nil {
				// Special handling for `err != nil` / `err == nil` guarding a
				// lock acquisition: on the error branch, the lock was NOT acquired.
				if toks, guarded := st.errGuard[v]; guarded {
					tSt, fSt := st.clone(), st.clone()
					if c.Op == token.NEQ {
						// err != nil -> then is error (not locked), else is ok (locked)
						for _, tok := range toks {
							tSt.releaseToken(tok)
						}
						delete(tSt.errGuard, v)
						delete(fSt.errGuard, v)
					} else {
						// err == nil -> then is ok (locked), else is error (not locked)
						for _, tok := range toks {
							fSt.releaseToken(tok)
						}
						delete(tSt.errGuard, v)
						delete(fSt.errGuard, v)
					}
					return tSt, fSt
				}
				wantNonNil := c.Op == token.NEQ
				cur := st.nilness[v]
				if cur == triTrue {
					if wantNonNil {
						return st.clone(), nil
					}
					return nil, st.clone()
				}
				if cur == triFalse {
					if wantNonNil {
						return nil, st.clone()
					}
					return st.clone(), nil
				}
				tSt, fSt := st.clone(), st.clone()
				if wantNonNil {
					tSt.nilness[v] = triTrue
					fSt.nilness[v] = triFalse
				} else {
					tSt.nilness[v] = triFalse
					fSt.nilness[v] = triTrue
				}
				return tSt, fSt
			}
		}
		if c.Op == token.LAND {
			// If LHS is known false, whole && is false.
			tL, _ := a.splitOnCond(fe, c.X, st)
			if tL == nil {
				return nil, st.clone()
			}
			tR, _ := a.splitOnCond(fe, c.Y, tL)
			if tR == nil {
				return nil, st.clone()
			}
			// Else branch could fail either LHS or RHS; keep conservative clone.
			return tR, st.clone()
		}
		if c.Op == token.LOR {
			// If either side is known true, whole || is true.
			tL, fL := a.splitOnCond(fe, c.X, st)
			if fL == nil {
				return tL, nil
			}
			_, fR := a.splitOnCond(fe, c.Y, fL)
			if fR == nil {
				return st.clone(), nil
			}
			return st.clone(), fR
		}
	}

	if key, ok := boolCondKey(fe.pkg.info, cond); ok {
		cur := st.boolFacts[key]
		if cur == triTrue {
			return st.clone(), nil
		}
		if cur == triFalse {
			return nil, st.clone()
		}
		tSt, fSt := st.clone(), st.clone()
		tSt.boolFacts[key] = triTrue
		fSt.boolFacts[key] = triFalse
		return tSt, fSt
	}
	return st.clone(), st.clone()
}

func nilCompareVar(info *types.Info, bin *ast.BinaryExpr) (*types.Var, bool) {
	if isNilIdent(bin.Y) {
		return identVar(info, bin.X), true
	}
	if isNilIdent(bin.X) {
		return identVar(info, bin.Y), true
	}
	return nil, false
}

func isNilIdent(e ast.Expr) bool {
	id, ok := e.(*ast.Ident)
	return ok && id.Name == "nil"
}

func isBoolType(t types.Type) bool {
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Kind() == types.Bool
}

func varFactKey(v *types.Var) string {
	return fmt.Sprintf("v:%s@%d", v.Name(), v.Pos())
}

func boolCondKey(info *types.Info, e ast.Expr) (string, bool) {
	switch x := e.(type) {
	case *ast.Ident:
		if v := identVar(info, x); v != nil && isBoolType(v.Type()) {
			return varFactKey(v), true
		}
	case *ast.SelectorExpr:
		if tv, ok := info.Types[x]; ok && tv.Type != nil && isBoolType(tv.Type) {
			if base, ok := exprRootKey(info, x.X); ok {
				return base + "." + x.Sel.Name, true
			}
		}
	}
	return "", false
}

func exprRootKey(info *types.Info, e ast.Expr) (string, bool) {
	switch x := e.(type) {
	case *ast.Ident:
		if v := identVar(info, x); v != nil {
			return varFactKey(v), true
		}
	case *ast.SelectorExpr:
		if base, ok := exprRootKey(info, x.X); ok {
			return base + "." + x.Sel.Name, true
		}
	}
	return "", false
}

func (a *lockAnalyzer) mergeTargetLockCleanups(targets []funcID) map[int][]funcID {
	var out map[int][]funcID
	for _, t := range targets {
		for idx, cids := range a.lockReturnCleanups[t] {
			if len(cids) == 0 {
				continue
			}
			if out == nil {
				out = map[int][]funcID{}
			}
			out[idx] = mergeFuncIDs(out[idx], cids)
		}
	}
	return out
}

func (a *lockAnalyzer) callReturnCleanups(fe *funcEntry, call *ast.CallExpr, st *execState) map[int][]funcID {
	fun := unwrapParens(call.Fun)
	if lit, ok := fun.(*ast.FuncLit); ok {
		if lid, exists := a.byLit[lit]; exists {
			return a.lockReturnCleanups[lid]
		}
		return nil
	}
	if v := identVar(fe.pkg.info, fun); v != nil {
		if fns := st.varFunc[v]; len(fns) > 0 {
			return a.mergeTargetLockCleanups(fns)
		}
		if !fe.isLocalVar(v) {
			if fns := a.lexVarFunc[v]; len(fns) > 0 {
				return a.mergeTargetLockCleanups(fns)
			}
		}
		return nil
	}
	if callee := calledTypesFunc(fe.pkg.info, fun); callee != nil {
		if id, ok := a.byTypeFunc[callee]; ok {
			return a.lockReturnCleanups[id]
		}
		if impls := a.resolveInterfaceMethod(callee); len(impls) > 0 {
			return a.mergeTargetLockCleanups(impls)
		}
	}
	return nil
}

func (a *lockAnalyzer) callReturnFuncs(fe *funcEntry, call *ast.CallExpr, st *execState) (map[int][]funcID, map[int]bool, map[int]bool) {
	fun := unwrapParens(call.Fun)
	if v := identVar(fe.pkg.info, fun); v != nil {
		if len(st.varFunc[v]) > 0 || fe.isLocalVar(v) {
			return a.returnedFuncsOfCallMaps(fe.pkg.info, call, st.varFunc, st.varUnresolved)
		}
		return a.returnedFuncsOfCallMaps(fe.pkg.info, call, a.lexVarFunc, a.lexVarUnresolved)
	}
	return a.returnedFuncsOfCallMaps(fe.pkg.info, call, st.varFunc, st.varUnresolved)
}

func (a *lockAnalyzer) releaseTokensWithCleanups(fe *funcEntry, st *execState, toks []int, pos token.Position) {
	for _, tok := range toks {
		for _, cid := range st.tokCleanups[tok] {
			a.recordCall(fe, st, cid, pos)
		}
		delete(st.tokCleanups, tok)
		st.releaseToken(tok)
	}
}

func (a *lockAnalyzer) captureCallArgs(fe *funcEntry, args []ast.Expr, st *execState) (argToks [][]int, argTargets [][]funcID, argFsutil [][]string, argUnresolved []bool, argHasNonInline []bool, argParamIdx []int) {
	argToks = make([][]int, len(args))
	argTargets = make([][]funcID, len(args))
	argFsutil = make([][]string, len(args))
	argUnresolved = make([]bool, len(args))
	argHasNonInline = make([]bool, len(args))
	argParamIdx = make([]int, len(args))
	for i, arg := range args {
		a.evalExpr(fe, arg, st)
		argTargets[i] = slices.Clone(a.funcTargetsOfExpr(fe, st, arg))
		argParamIdx[i] = -1
		raw := unwrapParens(arg)
		isFnArg := false
		if tv, ok := fe.pkg.info.Types[arg]; ok && tv.Type != nil && isFuncType(tv.Type) && !isContextCancelFunc(tv.Type) {
			isFnArg = true
		}
		if isNilIdent(raw) {
			if isFnArg {
				argHasNonInline[i] = true
			}
			continue
		}
		if _, isLit := raw.(*ast.FuncLit); isLit {
			continue
		}
		if argVar := identVar(fe.pkg.info, raw); argVar != nil {
			for pIdx, p := range fe.params {
				if p == argVar {
					argParamIdx[i] = pIdx
					break
				}
			}
			hasLocal := len(st.varTok[argVar]) > 0 || len(st.varFunc[argVar]) > 0 || len(st.varFsutil[argVar]) > 0 || st.varLexUnlock[argVar]
			if hasLocal || fe.isLocalVar(argVar) {
				if toks := st.varTok[argVar]; len(toks) > 0 {
					captured := make([]int, 0, len(toks))
					for t := range toks {
						captured = append(captured, t)
					}
					slices.Sort(captured)
					argToks[i] = captured
				}
				if fsu := st.varFsutil[argVar]; len(fsu) > 0 {
					argFsutil[i] = slices.Clone(fsu)
				}
				if isFnArg {
					if st.varHasNonInline[argVar] {
						argHasNonInline[i] = true
					}
					if hasLocal {
						argUnresolved[i] = st.varUnresolved[argVar]
					} else if argParamIdx[i] >= 0 {
						argUnresolved[i] = a.isCleanupClosure[fe.id]
						argHasNonInline[i] = true
					} else if st.varUnresolved[argVar] || st.nilness[argVar] != triFalse {
						argUnresolved[i] = true
						argHasNonInline[i] = true
					}
				}
			} else {
				// Captured outer or package-level variable passed as argument.
				hasLex := len(a.lexVarTokDoms[argVar]) > 0 || len(a.lexVarTokCleanups[argVar]) > 0 || len(a.lexVarFunc[argVar]) > 0 || len(a.lexVarFsutil[argVar]) > 0
				if len(a.lexVarFsutil[argVar]) > 0 {
					argFsutil[i] = slices.Clone(a.lexVarFsutil[argVar])
				}
				if isFnArg {
					if a.lexVarHasNonInline[argVar] {
						argHasNonInline[i] = true
					}
					if hasLex {
						argUnresolved[i] = a.lexVarUnresolved[argVar]
					} else if st.nilness[argVar] != triFalse || st.varUnresolved[argVar] || a.lexVarUnresolved[argVar] {
						argUnresolved[i] = true
						argHasNonInline[i] = true
					}
				}
			}
		} else if fn := calledTypesFunc(fe.pkg.info, raw); fn != nil {
			if _, ok := a.fsutilFuncKind(fn); ok {
				argFsutil[i] = a.fsutilDomainForEnclosing(a.enclosingDeclName(fe))
			} else if isFnArg && len(argTargets[i]) == 0 {
				argHasNonInline[i] = true
				if isInterfaceMethod(fn) && a.isRepoPkg(fn.Pkg()) {
					argUnresolved[i] = true
				}
			}
		} else if callArg, ok := raw.(*ast.CallExpr); ok {
			if isFnArg {
				rf, ru, ro := a.callReturnFuncs(fe, callArg, st)
				if fns := rf[0]; len(fns) > 0 {
					argTargets[i] = mergeFuncIDs(argTargets[i], fns)
				}
				if ro[0] {
					argHasNonInline[i] = true
				}
				if ru[0] || (len(rf[0]) == 0 && !ro[0]) {
					argUnresolved[i] = true
					argHasNonInline[i] = true
				}
			}
		} else if isFnArg {
			argUnresolved[i] = true
			argHasNonInline[i] = true
		}
	}
	return argToks, argTargets, argFsutil, argUnresolved, argHasNonInline, argParamIdx
}

// captureDefer evaluates deferred call arguments, receiver, and callee value
// eagerly at defer-registration time per Go's defer semantics (S4-3), while
// keeping Go closure capture semantics for closure bodies executed at exit.
func (a *lockAnalyzer) captureDefer(fe *funcEntry, call *ast.CallExpr, st *execState) deferItem {
	pos := a.prog.fset.Position(call.Pos())
	argToks, argTargets, argFsutil, argUnresolved, argHasNonInline, argParamIdx := a.captureCallArgs(fe, call.Args, st)
	fun := unwrapParens(call.Fun)
	if sel, ok := fun.(*ast.SelectorExpr); ok {
		a.evalExpr(fe, sel.X, st)
	}
	if innerCall, ok := fun.(*ast.CallExpr); ok {
		// In `defer makeUnlock()()`, the inner call evaluates eagerly at defer
		// registration time while the returned func runs at function exit.
		innerDoms := a.evalCall(fe, innerCall, st, false)
		if doms := innerDoms[0]; len(doms) > 0 {
			cleanups := a.callReturnCleanups(fe, innerCall, st)[0]
			var toks []int
			for _, d := range doms {
				a.nextTok++
				st.active[a.nextTok] = d
				if len(cleanups) > 0 {
					st.tokCleanups[a.nextTok] = slices.Clone(cleanups)
				}
				toks = append(toks, a.nextTok)
			}
			return deferItem{
				kind: deferUnlockToks,
				pos:  pos,
				toks: toks,
			}
		}
		rf, ru, ro := a.callReturnFuncs(fe, innerCall, st)
		var unresCleanup string
		if a.inCleanupReach[fe.id] && (ru[0] || (len(rf[0]) == 0 && !ro[0])) {
			unresCleanup = fmt.Sprintf("%s:%d in %s: unresolved deferred indirect call result", filepath.Base(pos.Filename), pos.Line, fe.display)
		}
		if len(rf[0]) > 0 {
			return deferItem{
				kind:                 deferResolvedCall,
				pos:                  pos,
				targets:              slices.Clone(rf[0]),
				domsByIdx:            a.mergeTargetLockReturns(rf[0]),
				argToks:              argToks,
				argTargets:           argTargets,
				argFsutil:            argFsutil,
				argUnresolved:        argUnresolved,
				argHasNonInline:      argHasNonInline,
				argParamIdx:          argParamIdx,
				includeUnchanged:     ru[0] || ro[0],
				unresolvedCleanupMsg: unresCleanup,
			}
		}
		return deferItem{
			kind:                 deferNoop,
			pos:                  pos,
			unresolvedMsg:        a.unresolvedLockCallMessage(fe, call, st),
			unresolvedCleanupMsg: unresCleanup,
		}
	}

	if lit, ok := fun.(*ast.FuncLit); ok {
		if litID, exists := a.byLit[lit]; exists {
			return deferItem{
				kind:            deferInlineClosure,
				pos:             pos,
				litID:           litID,
				argToks:         argToks,
				argTargets:      argTargets,
				argFsutil:       argFsutil,
				argUnresolved:   argUnresolved,
				argHasNonInline: argHasNonInline,
				argParamIdx:     argParamIdx,
			}
		}
		return deferItem{kind: deferNoop, pos: pos}
	}

	unresolvedMsg := a.unresolvedLockCallMessage(fe, call, st)

	if v := identVar(fe.pkg.info, fun); v != nil {
		hasLocal := len(st.varTok[v]) > 0 || len(st.varFsutil[v]) > 0 || len(st.varFunc[v]) > 0 || st.varLexUnlock[v]
		if hasLocal || fe.isLocalVar(v) {
			var capturedToks []int
			if toks := st.varTok[v]; len(toks) > 0 {
				capturedToks = make([]int, 0, len(toks))
				for t := range toks {
					capturedToks = append(capturedToks, t)
				}
				slices.Sort(capturedToks)
			}
			fsu := st.varFsutil[v]
			fns := st.varFunc[v]
			incUnchanged := st.varUnresolved[v] || st.varHasNonInline[v]
			var unresCleanup string
			if a.inCleanupReach[fe.id] && st.varUnresolved[v] {
				unresCleanup = fmt.Sprintf("%s:%d in %s: unresolved deferred call through %q", filepath.Base(pos.Filename), pos.Line, fe.display, v.Name())
			}
			if len(capturedToks) > 0 && len(fsu) == 0 && len(fns) == 0 && !incUnchanged {
				return deferItem{
					kind:                 deferUnlockToks,
					pos:                  pos,
					toks:                 capturedToks,
					unresolvedMsg:        unresolvedMsg,
					unresolvedCleanupMsg: unresCleanup,
				}
			}
			if len(capturedToks) > 0 || len(fsu) > 0 || len(fns) > 0 {
				domsByIdx := a.mergeTargetLockReturns(fns)
				if len(fsu) > 0 {
					if domsByIdx == nil {
						domsByIdx = map[int][]string{}
					}
					domsByIdx[0] = mergeSortedStrings(domsByIdx[0], fsu)
				}
				return deferItem{
					kind:                 deferResolvedCall,
					pos:                  pos,
					toks:                 capturedToks,
					targets:              slices.Clone(fns),
					fsutilDoms:           slices.Clone(fsu),
					domsByIdx:            domsByIdx,
					argToks:              argToks,
					argTargets:           argTargets,
					argFsutil:            argFsutil,
					argUnresolved:        argUnresolved,
					argHasNonInline:      argHasNonInline,
					argParamIdx:          argParamIdx,
					includeUnchanged:     incUnchanged,
					unresolvedMsg:        unresolvedMsg,
					unresolvedCleanupMsg: unresCleanup,
				}
			}
			if st.varLexUnlock[v] {
				return deferItem{
					kind:                 deferNoop,
					pos:                  pos,
					unresolvedMsg:        unresolvedMsg,
					unresolvedCleanupMsg: unresCleanup,
				}
			}
			for idx, p := range fe.params {
				if p == v {
					if a.isCleanupClosure[fe.id] {
						unresCleanup = fmt.Sprintf("%s:%d in %s: unresolved deferred call through parameter %q", filepath.Base(pos.Filename), pos.Line, fe.display, v.Name())
					}
					return deferItem{
						kind:                 deferCallbackParam,
						pos:                  pos,
						cbParamIdx:           idx,
						unresolvedMsg:        unresolvedMsg,
						unresolvedCleanupMsg: unresCleanup,
					}
				}
			}
			if a.inCleanupReach[fe.id] && !isContextCancelFunc(v.Type()) && (st.varUnresolved[v] || st.nilness[v] != triFalse) {
				unresCleanup = fmt.Sprintf("%s:%d in %s: unresolved deferred call through %q", filepath.Base(pos.Filename), pos.Line, fe.display, v.Name())
			}
			return deferItem{
				kind:                 deferNoop,
				pos:                  pos,
				unresolvedMsg:        unresolvedMsg,
				unresolvedCleanupMsg: unresCleanup,
			}
		}

		// Captured outer variable or package-level variable (S4-1).
		lexTokDoms := a.lexVarTokDoms[v]
		lexTokCleanups := a.lexVarTokCleanups[v]
		lexFsutil := a.lexVarFsutil[v]
		lexFuncs := mergeFuncIDs(a.lexVarFunc[v], lexTokCleanups)
		lexUnres := a.lexVarUnresolved[v]
		lexHasOther := a.lexVarHasNonInline[v]
		var unresCleanup string
		if a.inCleanupReach[fe.id] && lexUnres {
			unresCleanup = fmt.Sprintf("%s:%d in %s: unresolved deferred call through captured %q", filepath.Base(pos.Filename), pos.Line, fe.display, v.Name())
		}
		if len(lexFuncs) > 0 || len(lexFsutil) > 0 {
			domsByIdx := a.mergeTargetLockReturns(lexFuncs)
			if len(lexFsutil) > 0 {
				if domsByIdx == nil {
					domsByIdx = map[int][]string{}
				}
				domsByIdx[0] = mergeSortedStrings(domsByIdx[0], lexFsutil)
			}
			return deferItem{
				kind:                 deferResolvedCall,
				pos:                  pos,
				targets:              lexFuncs,
				fsutilDoms:           slices.Clone(lexFsutil),
				domsByIdx:            domsByIdx,
				argToks:              argToks,
				argTargets:           argTargets,
				argFsutil:            argFsutil,
				argUnresolved:        argUnresolved,
				argHasNonInline:      argHasNonInline,
				argParamIdx:          argParamIdx,
				includeUnchanged:     lexUnres || lexHasOther || len(lexTokDoms) > 0,
				unresolvedMsg:        unresolvedMsg,
				unresolvedCleanupMsg: unresCleanup,
			}
		}
		if len(lexTokDoms) > 0 {
			return deferItem{
				kind:                 deferNoop,
				pos:                  pos,
				unresolvedMsg:        unresolvedMsg,
				unresolvedCleanupMsg: unresCleanup,
			}
		}
		if pref, ok := a.lexVarParam[v]; ok && pref.owner != fe.id {
			cp := pref
			if a.inCleanupReach[fe.id] {
				unresCleanup = fmt.Sprintf("%s:%d in %s: unresolved deferred call through captured parameter %q", filepath.Base(pos.Filename), pos.Line, fe.display, v.Name())
			}
			return deferItem{
				kind:                 deferNoop,
				pos:                  pos,
				capturedCbParam:      &cp,
				unresolvedMsg:        unresolvedMsg,
				unresolvedCleanupMsg: unresCleanup,
			}
		}
		if a.inCleanupReach[fe.id] && !isContextCancelFunc(v.Type()) && (lexUnres || !lexHasOther || st.nilness[v] != triFalse) {
			unresCleanup = fmt.Sprintf("%s:%d in %s: unresolved deferred call through captured %q", filepath.Base(pos.Filename), pos.Line, fe.display, v.Name())
		}
		return deferItem{
			kind:                 deferNoop,
			pos:                  pos,
			unresolvedMsg:        unresolvedMsg,
			unresolvedCleanupMsg: unresCleanup,
		}
	}

	if _, ok := a.fsutilCallKind(fe.pkg.info, call); ok {
		doms := a.fsutilDomainForEnclosing(a.enclosingDeclName(fe))
		return deferItem{
			kind:            deferResolvedCall,
			pos:             pos,
			fsutilDoms:      doms,
			domsByIdx:       map[int][]string{0: doms},
			argToks:         argToks,
			argTargets:      argTargets,
			argFsutil:       argFsutil,
			argUnresolved:   argUnresolved,
			argHasNonInline: argHasNonInline,
			argParamIdx:     argParamIdx,
		}
	}

	if callee := calledTypesFunc(fe.pkg.info, fun); callee != nil {
		if isSyncOnceDo(callee) && len(call.Args) > 0 {
			var unresCleanup string
			if a.inCleanupReach[fe.id] && argUnresolved[0] {
				unresCleanup = fmt.Sprintf("%s:%d in %s: unresolved deferred callback passed to (*sync.Once).Do", filepath.Base(pos.Filename), pos.Line, fe.display)
			}
			// Go skips (*sync.Once).Do's callback if the receiver has already run,
			// so always preserve the unchanged caller state alongside the callback
			// outcome (S4-3).
			return deferItem{
				kind:                 deferResolvedCall,
				pos:                  pos,
				toks:                 argToks[0],
				targets:              slices.Clone(argTargets[0]),
				domsByIdx:            a.mergeTargetLockReturns(argTargets[0]),
				includeUnchanged:     true,
				unresolvedCleanupMsg: unresCleanup,
			}
		}
		var targets []funcID
		if id, ok := a.byTypeFunc[callee]; ok {
			targets = []funcID{id}
		} else {
			targets = a.resolveInterfaceMethod(callee)
		}
		var unresCleanup string
		if a.inCleanupReach[fe.id] && len(targets) == 0 && isInterfaceMethod(callee) && a.isRepoPkg(callee.Pkg()) {
			unresCleanup = fmt.Sprintf("%s:%d in %s: deferred interface method %s has no known implementations", filepath.Base(pos.Filename), pos.Line, fe.display, canonicalFuncName(callee))
		}
		return deferItem{
			kind:                 deferResolvedCall,
			pos:                  pos,
			targets:              slices.Clone(targets),
			domsByIdx:            a.mergeTargetLockReturns(targets),
			argToks:              argToks,
			argTargets:           argTargets,
			argFsutil:            argFsutil,
			argUnresolved:        argUnresolved,
			argHasNonInline:      argHasNonInline,
			argParamIdx:          argParamIdx,
			includeUnchanged:     len(targets) == 0,
			unresolvedMsg:        unresolvedMsg,
			unresolvedCleanupMsg: unresCleanup,
		}
	}

	var unresCleanup string
	if a.inCleanupReach[fe.id] {
		unresCleanup = fmt.Sprintf("%s:%d in %s: unresolved deferred indirect call expression", filepath.Base(pos.Filename), pos.Line, fe.display)
	}
	return deferItem{
		kind:                 deferNoop,
		pos:                  pos,
		unresolvedMsg:        unresolvedMsg,
		unresolvedCleanupMsg: unresCleanup,
	}
}

// runDefers executes every deferred call in LIFO order across ALL reachable
// exit states (S4-3), so a conditional unlock inside a deferred closure keeps
// both the unlocked and still-locked paths live for earlier defers.
func (a *lockAnalyzer) runDefers(fe *funcEntry, states []*execState) []*execState {
	var finished []*execState
	for _, st := range states {
		cur := []*execState{st}
		for i := len(st.defers) - 1; i >= 0; i-- {
			item := st.defers[i]
			if item.unresolvedMsg != "" {
				a.unresolvedLockReturns[item.unresolvedMsg] = true
			}
			if item.unresolvedCleanupMsg != "" {
				a.unresolvedCleanupCalls[item.unresolvedCleanupMsg] = true
			}
			var next []*execState
			for _, s := range cur {
				if item.capturedCbParam != nil {
					a.addParamCallbackHeld(item.capturedCbParam.owner, item.capturedCbParam.idx, s.activeDomains())
				}
				switch item.kind {
				case deferUnlockToks:
					a.releaseTokensWithCleanups(fe, s, item.toks, item.pos)
					next = append(next, s)
				case deferInlineClosure:
					next = append(next, a.applyResolvedTargets(fe, s, []funcID{item.litID}, nil, a.lockReturns[item.litID], item.argToks, item.argTargets, item.argFsutil, item.argUnresolved, item.argHasNonInline, item.argParamIdx, false, item.pos)...)
				case deferCallbackParam:
					a.addParamCallbackHeld(fe.id, item.cbParamIdx, s.activeDomains())
					next = append(next, s)
				case deferResolvedCall:
					var out []*execState
					if len(item.toks) > 0 {
						ts := s.clone()
						a.releaseTokensWithCleanups(fe, ts, item.toks, item.pos)
						out = append(out, ts)
					}
					if len(item.targets) > 0 || len(item.fsutilDoms) > 0 || item.includeUnchanged {
						out = append(out, a.applyResolvedTargets(fe, s, item.targets, item.fsutilDoms, item.domsByIdx, item.argToks, item.argTargets, item.argFsutil, item.argUnresolved, item.argHasNonInline, item.argParamIdx, item.includeUnchanged, item.pos)...)
					}
					if len(out) == 0 {
						out = []*execState{s}
					}
					next = append(next, out...)
				default:
					next = append(next, s)
				}
			}
			cur = mergeStates(next)
		}
		finished = append(finished, cur...)
	}
	return mergeStates(finished)
}

func (a *lockAnalyzer) evalExpr(fe *funcEntry, expr ast.Expr, st *execState) {
	if expr == nil {
		return
	}
	switch x := expr.(type) {
	case *ast.CallExpr:
		a.evalCall(fe, x, st, false)
	case *ast.FuncLit:
		// Closure definition alone does not execute its body yet.
	case *ast.UnaryExpr:
		a.evalExpr(fe, x.X, st)
	case *ast.BinaryExpr:
		a.evalExpr(fe, x.X, st)
		a.evalExpr(fe, x.Y, st)
	case *ast.ParenExpr:
		a.evalExpr(fe, x.X, st)
	case *ast.SelectorExpr:
		a.evalExpr(fe, x.X, st)
	case *ast.IndexExpr:
		a.evalExpr(fe, x.X, st)
		a.evalExpr(fe, x.Index, st)
	case *ast.IndexListExpr:
		a.evalExpr(fe, x.X, st)
		for _, idx := range x.Indices {
			a.evalExpr(fe, idx, st)
		}
	case *ast.SliceExpr:
		a.evalExpr(fe, x.X, st)
		a.evalExpr(fe, x.Low, st)
		a.evalExpr(fe, x.High, st)
		a.evalExpr(fe, x.Max, st)
	case *ast.TypeAssertExpr:
		a.evalExpr(fe, x.X, st)
	case *ast.StarExpr:
		a.evalExpr(fe, x.X, st)
	case *ast.CompositeLit:
		for _, elt := range x.Elts {
			a.evalExpr(fe, elt, st)
		}
	case *ast.KeyValueExpr:
		a.evalExpr(fe, x.Key, st)
		a.evalExpr(fe, x.Value, st)
	}
}

func (a *lockAnalyzer) isRepoPkg(pkg *types.Package) bool {
	if pkg == nil {
		return false
	}
	for _, lp := range a.prog.pkgs {
		if lp.pkg == pkg {
			return true
		}
	}
	return false
}

// unresolvedLockCallMessage returns a non-empty diagnostic if call invokes an
// unresolved indirect function value whose static signature returns a func()
// unlock candidate (S4-1).
func (a *lockAnalyzer) unresolvedLockCallMessage(fe *funcEntry, call *ast.CallExpr, st *execState) string {
	tv, ok := fe.pkg.info.Types[call.Fun]
	if !ok || tv.Type == nil {
		return ""
	}
	sig, ok := tv.Type.Underlying().(*types.Signature)
	if !ok || len(unlockResultIndices(sig)) == 0 {
		return ""
	}
	fun := unwrapParens(call.Fun)
	if _, ok := a.fsutilCallKind(fe.pkg.info, call); ok {
		return ""
	}
	if _, ok := fun.(*ast.FuncLit); ok {
		return ""
	}
	if v := identVar(fe.pkg.info, fun); v != nil {
		if !st.varUnresolved[v] && (len(st.varTok[v]) > 0 || len(st.varFunc[v]) > 0 || len(st.varFsutil[v]) > 0) {
			return ""
		}
		if !fe.isLocalVar(v) && !a.lexVarUnresolved[v] && (len(a.lexVarTokDoms[v]) > 0 || len(a.lexVarFunc[v]) > 0 || len(a.lexVarFsutil[v]) > 0) {
			return ""
		}
		pos := a.prog.fset.Position(call.Pos())
		return fmt.Sprintf("%s:%d in %s: unresolved indirect call through %q returning func()", filepath.Base(pos.Filename), pos.Line, fe.display, v.Name())
	}
	if callee := calledTypesFunc(fe.pkg.info, fun); callee != nil {
		if _, ok := a.byTypeFunc[callee]; ok {
			return ""
		}
		if isInterfaceMethod(callee) {
			if len(a.resolveInterfaceMethod(callee)) > 0 || !a.isRepoPkg(callee.Pkg()) {
				return ""
			}
			pos := a.prog.fset.Position(call.Pos())
			return fmt.Sprintf("%s:%d in %s: interface method %s returning func() has no known implementations", filepath.Base(pos.Filename), pos.Line, fe.display, canonicalFuncName(callee))
		}
		// External package function (cannot call internal/fsutil).
		return ""
	}
	pos := a.prog.fset.Position(call.Pos())
	return fmt.Sprintf("%s:%d in %s: unresolved indirect call expression returning func()", filepath.Base(pos.Filename), pos.Line, fe.display)
}

func (a *lockAnalyzer) applyResolvedTargets(
	fe *funcEntry,
	st *execState,
	targets []funcID,
	fsutilDoms []string,
	domsByIdx map[int][]string,
	argToks [][]int,
	argTargets [][]funcID,
	argFsutil [][]string,
	argUnresolved []bool,
	argHasNonInline []bool,
	argParamIdx []int,
	includeUnchanged bool,
	pos token.Position,
) []*execState {
	for _, d := range fsutilDoms {
		a.recordAcquire(fe, st, d, pos)
	}
	var outStates []*execState
	hasNonInline := false
	for _, target := range targets {
		a.recordCall(fe, st, target, pos)
		if cbParams, ok := a.paramCallbacks[target]; ok {
			for idx, cbHeld := range cbParams {
				if idx >= len(argTargets) {
					continue
				}
				combined := map[string]bool{}
				for _, d := range st.activeDomains() {
					combined[d] = true
				}
				for d := range cbHeld {
					combined[d] = true
				}
				combList := mapKeys(combined)
				if idx < len(argParamIdx) && argParamIdx[idx] >= 0 {
					a.addParamCallbackHeld(fe.id, argParamIdx[idx], combList)
				}
				for _, argTarget := range argTargets[idx] {
					a.recordCallWithHeld(fe, argTarget, combList, pos)
				}
				if a.inCleanupReach[fe.id] && idx < len(argUnresolved) && argUnresolved[idx] {
					a.recordUnresolvedCleanupCall(fe, pos, fmt.Sprintf("unresolved callback argument #%d passed to %s", idx, a.displayName(target)))
				}
			}
		}
		if len(domsByIdx) == 0 {
			if litFE := a.funcs[target]; litFE != nil && litFE.lit != nil && !a.inlineStack[litFE.id] {
				outStates = append(outStates, a.execInlineClosureWithArgs(litFE, st.clone(), argToks, argTargets, argFsutil, argUnresolved, argHasNonInline)...)
				continue
			}
		}
		hasNonInline = true
	}
	// Also record direct acquisitions for any returned domains (in addition to
	// target call edges) so wrappers returning locks record outer -> inner
	// immediately even when the returned domain comes via an alias or interface.
	if len(fsutilDoms) == 0 {
		for _, idx := range sortedIntKeys(domsByIdx) {
			for _, d := range domsByIdx[idx] {
				a.recordAcquire(fe, st, d, pos)
			}
		}
	}
	if hasNonInline || includeUnchanged || len(outStates) == 0 {
		outStates = append(outStates, st.clone())
	}
	return mergeStates(outStates)
}

// collapseStatesConservative folds multiple post-call states back into dst for
// expression contexts that track a single state, keeping the union of active
// lock tokens so a lock conditionally released on one path never disappears.
func collapseStatesConservative(dst *execState, states []*execState) {
	if len(states) == 0 {
		return
	}
	if len(states) == 1 {
		*dst = *states[0]
		return
	}
	m := states[0].clone()
	anyVarFunc := map[*types.Var]bool{}
	for v, fns := range m.varFunc {
		if len(fns) > 0 {
			anyVarFunc[v] = true
		}
	}
	for _, other := range states[1:] {
		for tok, dom := range other.active {
			m.active[tok] = dom
		}
		for tok, cids := range other.tokCleanups {
			m.tokCleanups[tok] = mergeFuncIDs(m.tokCleanups[tok], cids)
		}
		for v, toks := range other.varTok {
			if m.varTok[v] == nil {
				m.varTok[v] = map[int]bool{}
			}
			for t := range toks {
				if _, ok := m.active[t]; ok {
					m.varTok[v][t] = true
				}
			}
		}
		for v, fns := range other.varFunc {
			if len(fns) > 0 {
				anyVarFunc[v] = true
			}
			m.varFunc[v] = mergeFuncIDs(m.varFunc[v], fns)
		}
		for v, fsu := range other.varFsutil {
			m.varFsutil[v] = mergeSortedStrings(m.varFsutil[v], fsu)
		}
		for v, unres := range other.varUnresolved {
			if unres {
				m.varUnresolved[v] = true
			}
		}
		for v, otherTarget := range other.varHasNonInline {
			if otherTarget {
				m.varHasNonInline[v] = true
			}
		}
		for v, lu := range other.varLexUnlock {
			if lu {
				m.varLexUnlock[v] = true
			}
		}
		for v, ns := range m.nilness {
			if other.nilness[v] != ns {
				delete(m.nilness, v)
			}
		}
		for b, bf := range m.boolFacts {
			if other.boolFacts[b] != bf {
				delete(m.boolFacts, b)
			}
		}
		for v, toks := range m.errGuard {
			if !slices.Equal(other.errGuard[v], toks) {
				delete(m.errGuard, v)
			}
		}
	}
	for v := range anyVarFunc {
		for _, s := range states {
			if len(s.varFunc[v]) == 0 {
				m.varHasNonInline[v] = true
				break
			}
		}
	}
	*dst = *m
}

// evalCall evaluates a call expression in single-state expression context.
func (a *lockAnalyzer) evalCall(fe *funcEntry, call *ast.CallExpr, st *execState, isDeferRun bool) map[int][]string {
	domsByIdx, outStates := a.evalCallMulti(fe, call, st, isDeferRun)
	collapseStatesConservative(st, outStates)
	return domsByIdx
}

// evalCallMulti evaluates a call expression, records all callee lock acquisition
// effects under the caller's live locks, returns any lock domains whose unlock
// functions are returned to the caller, and returns all reachable post-call states.
func (a *lockAnalyzer) evalCallMulti(fe *funcEntry, call *ast.CallExpr, st *execState, isDeferRun bool) (map[int][]string, []*execState) {
	var argToks [][]int
	var argTargets [][]funcID
	var argFsutil [][]string
	var argUnresolved []bool
	var argHasNonInline []bool
	var argParamIdx []int
	if !isDeferRun {
		argToks, argTargets, argFsutil, argUnresolved, argHasNonInline, argParamIdx = a.captureCallArgs(fe, call.Args, st)
	}
	pos := a.prog.fset.Position(call.Pos())
	fun := unwrapParens(call.Fun)

	// Direct call to an inline closure literal: `func(...) { ... }(...)`.
	if lit, ok := fun.(*ast.FuncLit); ok {
		if litID, exists := a.byLit[lit]; exists {
			domsByIdx := a.lockReturns[litID]
			out := a.applyResolvedTargets(fe, st, []funcID{litID}, nil, domsByIdx, argToks, argTargets, argFsutil, argUnresolved, argHasNonInline, argParamIdx, false, pos)
			return domsByIdx, out
		}
		return nil, []*execState{st}
	}

	// Chained call expression: `getFn()(...)` or `makeUnlock()()`.
	if innerCall, ok := fun.(*ast.CallExpr); ok {
		if msg := a.unresolvedLockCallMessage(fe, call, st); msg != "" {
			a.unresolvedLockReturns[msg] = true
		}
		innerDoms := a.evalCall(fe, innerCall, st, false)
		if len(innerDoms[0]) > 0 {
			for _, cid := range a.callReturnCleanups(fe, innerCall, st)[0] {
				a.recordCall(fe, st, cid, pos)
			}
			return nil, []*execState{st}
		}
		rf, ru, ro := a.callReturnFuncs(fe, innerCall, st)
		if a.inCleanupReach[fe.id] && (ru[0] || (len(rf[0]) == 0 && !ro[0])) {
			a.recordUnresolvedCleanupCall(fe, pos, "unresolved indirect call result")
		}
		if len(rf[0]) > 0 {
			domsByIdx := a.mergeTargetLockReturns(rf[0])
			out := a.applyResolvedTargets(fe, st, rf[0], nil, domsByIdx, argToks, argTargets, argFsutil, argUnresolved, argHasNonInline, argParamIdx, ru[0] || ro[0], pos)
			return domsByIdx, out
		}
		return nil, []*execState{st}
	}

	// Call through a variable (local unlock func, fsutil alias, local/captured func alias, or callback param).
	if v := identVar(fe.pkg.info, fun); v != nil {
		if msg := a.unresolvedLockCallMessage(fe, call, st); msg != "" {
			a.unresolvedLockReturns[msg] = true
		}
		hasLocal := len(st.varTok[v]) > 0 || len(st.varFsutil[v]) > 0 || len(st.varFunc[v]) > 0 || st.varLexUnlock[v]
		if hasLocal || fe.isLocalVar(v) {
			if a.inCleanupReach[fe.id] && st.varUnresolved[v] {
				a.recordUnresolvedCleanupCall(fe, pos, fmt.Sprintf("unresolved call through %q", v.Name()))
			}
			var capturedToks []int
			if toks := st.varTok[v]; len(toks) > 0 {
				capturedToks = make([]int, 0, len(toks))
				for t := range toks {
					capturedToks = append(capturedToks, t)
				}
				slices.Sort(capturedToks)
			}
			fsu := st.varFsutil[v]
			fns := st.varFunc[v]
			incUnchanged := st.varUnresolved[v] || st.varHasNonInline[v]
			if len(capturedToks) > 0 || len(fsu) > 0 || len(fns) > 0 {
				var out []*execState
				var domsByIdx map[int][]string
				if len(capturedToks) > 0 {
					ts := st.clone()
					a.releaseTokensWithCleanups(fe, ts, capturedToks, pos)
					delete(ts.varTok, v)
					out = append(out, ts)
				}
				if len(fsu) > 0 || len(fns) > 0 {
					domsByIdx = a.mergeTargetLockReturns(fns)
					if len(fsu) > 0 {
						if domsByIdx == nil {
							domsByIdx = map[int][]string{}
						}
						domsByIdx[0] = mergeSortedStrings(domsByIdx[0], fsu)
					}
					out = append(out, a.applyResolvedTargets(fe, st.clone(), fns, fsu, domsByIdx, argToks, argTargets, argFsutil, argUnresolved, argHasNonInline, argParamIdx, incUnchanged, pos)...)
				} else if incUnchanged {
					out = append(out, st.clone())
				}
				return domsByIdx, mergeStates(out)
			}
			if st.varLexUnlock[v] {
				return nil, []*execState{st}
			}
			for idx, p := range fe.params {
				if p == v {
					a.addParamCallbackHeld(fe.id, idx, st.activeDomains())
					if a.isCleanupClosure[fe.id] {
						a.recordUnresolvedCleanupCall(fe, pos, fmt.Sprintf("unresolved call through parameter %q", v.Name()))
					}
					return nil, []*execState{st}
				}
			}
			if a.inCleanupReach[fe.id] && !isContextCancelFunc(v.Type()) && (st.varUnresolved[v] || st.nilness[v] != triFalse) {
				a.recordUnresolvedCleanupCall(fe, pos, fmt.Sprintf("unresolved call through %q", v.Name()))
			}
			return nil, []*execState{st}
		}

		// Captured outer variable or package-level variable (S4-1).
		lexTokDoms := a.lexVarTokDoms[v]
		lexTokCleanups := a.lexVarTokCleanups[v]
		lexFsutil := a.lexVarFsutil[v]
		lexFuncs := mergeFuncIDs(a.lexVarFunc[v], lexTokCleanups)
		lexUnres := a.lexVarUnresolved[v]
		lexHasOther := a.lexVarHasNonInline[v]
		if a.inCleanupReach[fe.id] && lexUnres {
			a.recordUnresolvedCleanupCall(fe, pos, fmt.Sprintf("unresolved call through captured %q", v.Name()))
		}
		if len(lexFuncs) > 0 || len(lexFsutil) > 0 {
			domsByIdx := a.mergeTargetLockReturns(lexFuncs)
			if len(lexFsutil) > 0 {
				if domsByIdx == nil {
					domsByIdx = map[int][]string{}
				}
				domsByIdx[0] = mergeSortedStrings(domsByIdx[0], lexFsutil)
			}
			out := a.applyResolvedTargets(fe, st, lexFuncs, lexFsutil, domsByIdx, argToks, argTargets, argFsutil, argUnresolved, argHasNonInline, argParamIdx, lexUnres || lexHasOther || len(lexTokDoms) > 0, pos)
			return domsByIdx, out
		}
		if len(lexTokDoms) > 0 {
			return nil, []*execState{st}
		}
		if pref, ok := a.lexVarParam[v]; ok && pref.owner != fe.id {
			a.addParamCallbackHeld(pref.owner, pref.idx, st.activeDomains())
			if a.inCleanupReach[fe.id] {
				a.recordUnresolvedCleanupCall(fe, pos, fmt.Sprintf("unresolved call through captured parameter %q", v.Name()))
			}
			return nil, []*execState{st}
		}
		if a.inCleanupReach[fe.id] && !isContextCancelFunc(v.Type()) && (lexUnres || !lexHasOther || st.nilness[v] != triFalse) {
			a.recordUnresolvedCleanupCall(fe, pos, fmt.Sprintf("unresolved call through captured %q", v.Name()))
		}
		return nil, []*execState{st}
	}

	// Evaluate receiver expression if any (e.g. `e.trustGate().Preflight(...)`).
	if sel, ok := fun.(*ast.SelectorExpr); ok && !isDeferRun {
		a.evalExpr(fe, sel.X, st)
	}

	// Direct fsutil.Flock / FlockShared / FlockDir call.
	if _, ok := a.fsutilCallKind(fe.pkg.info, call); ok {
		doms := a.fsutilDomainForEnclosing(a.enclosingDeclName(fe))
		domsByIdx := map[int][]string{0: doms}
		out := a.applyResolvedTargets(fe, st, nil, doms, domsByIdx, argToks, argTargets, argFsutil, argUnresolved, argHasNonInline, argParamIdx, false, pos)
		return domsByIdx, out
	}

	// Named function, concrete method, or interface method call.
	callee := calledTypesFunc(fe.pkg.info, fun)
	if callee != nil {
		if isSyncOnceDo(callee) && len(call.Args) > 0 {
			if a.inCleanupReach[fe.id] && argUnresolved[0] {
				a.recordUnresolvedCleanupCall(fe, pos, "unresolved callback passed to (*sync.Once).Do")
			}
			if len(argParamIdx) > 0 && argParamIdx[0] >= 0 {
				a.addParamCallbackHeld(fe.id, argParamIdx[0], st.activeDomains())
			}
			// Go skips (*sync.Once).Do's callback if the receiver has already run,
			// so always preserve the unchanged caller state alongside the callback
			// outcome (S4-3).
			out := []*execState{st.clone()}
			if len(argToks[0]) > 0 {
				ts := st.clone()
				a.releaseTokensWithCleanups(fe, ts, argToks[0], pos)
				out = append(out, ts)
			}
			if len(argTargets[0]) > 0 {
				out = append(out, a.applyResolvedTargets(fe, st.clone(), argTargets[0], nil, a.mergeTargetLockReturns(argTargets[0]), nil, nil, nil, nil, nil, nil, true, pos)...)
			}
			return nil, mergeStates(out)
		}
		if isSyncWaitGroupGo(callee) && len(call.Args) > 0 {
			// A WaitGroup.Go worker typically joins before its enclosing scope
			// unlocks, so any lock it acquires nests under currently active
			// locks. Record those edges without mutating the caller's own state.
			if len(argParamIdx) > 0 && argParamIdx[0] >= 0 {
				a.addParamCallbackHeld(fe.id, argParamIdx[0], st.activeDomains())
			}
			if len(argTargets[0]) > 0 {
				_ = a.applyResolvedTargets(fe, st.clone(), argTargets[0], nil, a.mergeTargetLockReturns(argTargets[0]), nil, nil, nil, nil, nil, nil, true, pos)
			}
			return nil, []*execState{st}
		}
		var targets []funcID
		if id, ok := a.byTypeFunc[callee]; ok {
			targets = []funcID{id}
		} else {
			targets = a.resolveInterfaceMethod(callee)
		}
		if msg := a.unresolvedLockCallMessage(fe, call, st); msg != "" {
			a.unresolvedLockReturns[msg] = true
		}
		if a.inCleanupReach[fe.id] && len(targets) == 0 && isInterfaceMethod(callee) && a.isRepoPkg(callee.Pkg()) {
			a.recordUnresolvedCleanupCall(fe, pos, fmt.Sprintf("interface method %s has no known implementations", canonicalFuncName(callee)))
		}
		domsByIdx := a.mergeTargetLockReturns(targets)
		out := a.applyResolvedTargets(fe, st, targets, nil, domsByIdx, argToks, argTargets, argFsutil, argUnresolved, argHasNonInline, argParamIdx, len(targets) == 0, pos)
		return domsByIdx, out
	}

	// Unresolved indirect call expression (e.g., struct field or map/slice element).
	if msg := a.unresolvedLockCallMessage(fe, call, st); msg != "" {
		a.unresolvedLockReturns[msg] = true
	}
	if a.inCleanupReach[fe.id] {
		a.recordUnresolvedCleanupCall(fe, pos, "unresolved indirect call expression")
	}
	return nil, []*execState{st}
}

func sortedIntKeys(m map[int][]string) []int {
	if len(m) == 0 {
		return nil
	}
	keys := make([]int, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func (a *lockAnalyzer) execInlineClosureWithArgs(
	litFE *funcEntry,
	st *execState,
	argToks [][]int,
	argTargets [][]funcID,
	argFsutil [][]string,
	argUnresolved []bool,
	argHasNonInline []bool,
) []*execState {
	// Used for inline closures such as `defer func() { if release != nil { release() } }()`
	// and parameterized `defer func(fn func()) { fn() }(cb)` / `defer func(u func()) { u() }(unlock)`.
	// Binds captured defer/call arguments to closure parameters while keeping Go
	// closure-capture semantics on outer variables, and returns ALL reachable
	// exit states (both fallthrough and explicit `return` paths) (S4-3).
	type savedParam struct {
		v           *types.Var
		toks        map[int]bool
		hasTok      bool
		fns         []funcID
		hasFn       bool
		fsu         []string
		hasFsu      bool
		unres       bool
		hasUnres    bool
		hasOther    bool
		hasOtherKey bool
		lexUnlock   bool
		hasLexUnl   bool
		nilState    triState
		hasNil      bool
	}
	var saved []savedParam
	for i, p := range litFE.params {
		if p == nil {
			continue
		}
		sp := savedParam{v: p}
		sp.toks, sp.hasTok = st.varTok[p]
		sp.fns, sp.hasFn = st.varFunc[p]
		sp.fsu, sp.hasFsu = st.varFsutil[p]
		sp.unres, sp.hasUnres = st.varUnresolved[p]
		sp.hasOther, sp.hasOtherKey = st.varHasNonInline[p]
		sp.lexUnlock, sp.hasLexUnl = st.varLexUnlock[p]
		sp.nilState, sp.hasNil = st.nilness[p]
		saved = append(saved, sp)
		delete(st.varTok, p)
		delete(st.varFunc, p)
		delete(st.varFsutil, p)
		delete(st.varUnresolved, p)
		delete(st.varHasNonInline, p)
		delete(st.varLexUnlock, p)
		if i < len(argToks) && len(argToks[i]) > 0 {
			cp := make(map[int]bool, len(argToks[i]))
			for _, t := range argToks[i] {
				cp[t] = true
			}
			st.varTok[p] = cp
			st.nilness[p] = triTrue
		}
		if i < len(argTargets) && len(argTargets[i]) > 0 {
			st.varFunc[p] = slices.Clone(argTargets[i])
			st.nilness[p] = triTrue
		}
		if i < len(argFsutil) && len(argFsutil[i]) > 0 {
			st.varFsutil[p] = slices.Clone(argFsutil[i])
			st.nilness[p] = triTrue
		}
		if i < len(argUnresolved) && argUnresolved[i] {
			st.varUnresolved[p] = true
			st.varHasNonInline[p] = true
		}
		if i < len(argHasNonInline) && argHasNonInline[i] {
			st.varHasNonInline[p] = true
		}
	}

	a.inlineStack[litFE.id] = true
	a.inlineExits = append(a.inlineExits, nil)
	savedDefers := st.defers
	savedReturned := st.returned
	st.defers = nil
	st.returned = false
	fallthroughStates := a.execStmts(litFE, litFE.body.List, []*execState{st}, nil)
	var liveFall []*execState
	for _, s := range fallthroughStates {
		if !s.returned {
			liveFall = append(liveFall, s)
		}
	}
	liveFall = a.runDefers(litFE, liveFall)
	top := len(a.inlineExits) - 1
	explicitReturns := a.inlineExits[top]
	a.inlineExits = a.inlineExits[:top]
	delete(a.inlineStack, litFE.id)

	allExits := append(liveFall, explicitReturns...)
	if len(allExits) == 0 {
		allExits = []*execState{st}
	}
	for _, es := range allExits {
		es.defers = slices.Clone(savedDefers)
		es.returned = savedReturned
		for _, sp := range saved {
			if sp.hasTok {
				cp := make(map[int]bool, len(sp.toks))
				for t := range sp.toks {
					if _, active := es.active[t]; active {
						cp[t] = true
					}
				}
				if len(cp) > 0 {
					es.varTok[sp.v] = cp
				} else {
					delete(es.varTok, sp.v)
				}
			} else {
				delete(es.varTok, sp.v)
			}
			if sp.hasFn {
				es.varFunc[sp.v] = slices.Clone(sp.fns)
			} else {
				delete(es.varFunc, sp.v)
			}
			if sp.hasFsu {
				es.varFsutil[sp.v] = slices.Clone(sp.fsu)
			} else {
				delete(es.varFsutil, sp.v)
			}
			if sp.hasUnres {
				es.varUnresolved[sp.v] = sp.unres
			} else {
				delete(es.varUnresolved, sp.v)
			}
			if sp.hasOtherKey {
				es.varHasNonInline[sp.v] = sp.hasOther
			} else {
				delete(es.varHasNonInline, sp.v)
			}
			if sp.hasLexUnl {
				es.varLexUnlock[sp.v] = sp.lexUnlock
			} else {
				delete(es.varLexUnlock, sp.v)
			}
			if sp.hasNil {
				es.nilness[sp.v] = sp.nilState
			} else {
				delete(es.nilness, sp.v)
			}
		}
	}
	return mergeStates(allExits)
}

func (a *lockAnalyzer) funcTargetsOfExpr(fe *funcEntry, st *execState, expr ast.Expr) []funcID {
	switch x := unwrapParens(expr).(type) {
	case *ast.FuncLit:
		if id, ok := a.byLit[x]; ok {
			return []funcID{id}
		}
	case *ast.Ident:
		if v := identVar(fe.pkg.info, x); v != nil {
			if fns := st.varFunc[v]; len(fns) > 0 {
				return fns
			}
			if !fe.isLocalVar(v) && len(st.varTok[v]) == 0 && len(st.varFsutil[v]) == 0 && !st.varLexUnlock[v] {
				var out []funcID
				if fns := a.lexVarFunc[v]; len(fns) > 0 {
					out = mergeFuncIDs(out, fns)
				}
				if cids := a.lexVarTokCleanups[v]; len(cids) > 0 {
					out = mergeFuncIDs(out, cids)
				}
				return out
			}
			return nil
		}
		if fn, ok := fe.pkg.info.Uses[x].(*types.Func); ok {
			if id, exists := a.byTypeFunc[fn]; exists {
				return []funcID{id}
			}
		}
	case *ast.SelectorExpr:
		if fn := calledTypesFunc(fe.pkg.info, x); fn != nil {
			if id, exists := a.byTypeFunc[fn]; exists {
				return []funcID{id}
			}
			if impls := a.resolveInterfaceMethod(fn); len(impls) > 0 {
				return impls
			}
		}
	}
	return nil
}

func (a *lockAnalyzer) enclosingDeclName(fe *funcEntry) string {
	if fe.typeFunc != nil {
		return canonicalFuncName(fe.typeFunc)
	}
	// Closures inherit the enclosing FuncDecl prefix before "$lit@".
	s := string(fe.id)
	if i := strings.Index(s, "$lit@"); i >= 0 {
		return s[:i]
	}
	return s
}

func (a *lockAnalyzer) recordAcquire(fe *funcEntry, st *execState, domain string, pos token.Position) {
	a.directAcqs[fe.id] = append(a.directAcqs[fe.id], directAcq{domain: domain, pos: pos})
	for _, outer := range st.activeDomains() {
		k := lockEdgeKey{Outer: outer, Inner: domain}
		if _, exists := a.directEdges[k]; !exists {
			a.directEdges[k] = fmt.Sprintf("%s acquires %s at %s:%d while holding %s",
				fe.display, domain, filepath.Base(pos.Filename), pos.Line, outer)
		}
	}
}

func (a *lockAnalyzer) recordCall(fe *funcEntry, st *execState, callee funcID, pos token.Position) {
	a.recordCallWithHeld(fe, callee, st.activeDomains(), pos)
}

func (a *lockAnalyzer) recordCallWithHeld(fe *funcEntry, callee funcID, outer []string, pos token.Position) {
	if a.allCalls[fe.id] == nil {
		a.allCalls[fe.id] = map[funcID]token.Position{}
	}
	if _, exists := a.allCalls[fe.id][callee]; !exists {
		a.allCalls[fe.id][callee] = pos
	}
	if len(outer) > 0 {
		a.heldCalls[fe.id] = append(a.heldCalls[fe.id], heldCall{
			callee: callee,
			outer:  outer,
			pos:    pos,
		})
	}
}

func (a *lockAnalyzer) propagateCallbacksToClosures() bool {
	changed := false
	for _, callerID := range a.sortedFuncIDs() {
		for _, hc := range a.heldCalls[callerID] {
			callee := a.funcs[hc.callee]
			if callee == nil || callee.lit == nil {
				continue
			}
			if a.litInitHeld[hc.callee] == nil {
				a.litInitHeld[hc.callee] = map[string]bool{}
			}
			for _, d := range hc.outer {
				if !a.litInitHeld[hc.callee][d] {
					a.litInitHeld[hc.callee][d] = true
					changed = true
				}
			}
		}
	}
	return changed
}

func identVar(info *types.Info, expr ast.Expr) *types.Var {
	id, ok := expr.(*ast.Ident)
	if !ok || id.Name == "_" {
		return nil
	}
	if v, ok := info.Defs[id].(*types.Var); ok {
		return v
	}
	if v, ok := info.Uses[id].(*types.Var); ok {
		return v
	}
	return nil
}

func addDomains(m map[*types.Var]map[string]bool, v *types.Var, doms []string) {
	if len(doms) == 0 {
		return
	}
	if m[v] == nil {
		m[v] = map[string]bool{}
	}
	for _, d := range doms {
		m[v][d] = true
	}
}

func mapKeys(m map[string]bool) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func mergeSortedStrings(a, b []string) []string {
	set := map[string]bool{}
	for _, s := range a {
		set[s] = true
	}
	for _, s := range b {
		set[s] = true
	}
	return mapKeys(set)
}

func mergeFuncIDs(a, b []funcID) []funcID {
	set := map[funcID]bool{}
	for _, x := range a {
		set[x] = true
	}
	for _, x := range b {
		set[x] = true
	}
	out := make([]funcID, 0, len(set))
	for x := range set {
		out = append(out, x)
	}
	slices.Sort(out)
	return out
}
