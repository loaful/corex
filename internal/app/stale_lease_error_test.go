package app

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

func TestCallerDistinguishesDeadStaleLeaseFromLiveDuplicate(t *testing.T) {
	realStart := func(pid int) store.Incarnation {
		st, err := processStartTime(pid)
		if err != nil {
			t.Fatal(err)
		}
		return store.Incarnation{PID: pid, StartTime: st}
	}

	t.Run("dead local PID returns StaleLeaseError (agent_gone) and classifies as stale_lease", func(t *testing.T) {
		dead := spawnDeadPID(t)
		paths := store.Paths{Home: t.TempDir()}
		// Zero Rex/AMQ I/O: both Rex and AMQ are nil.
		e := Env{
			Paths: paths,
			Store: store.Store{P: paths},
			Ancestors: func() ([]proc, error) {
				return []proc{{PID: 9001, Name: "corex"}, {PID: 9000, Name: "zsh"}}, nil
			},
		}
		if err := e.Store.PutIdentity(store.Identity{Handle: "agy-61", Kind: core.Agy, Role: core.PersonalRole, Sessions: []string{"conv-61"}}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Store.AcquireLease(store.Lease{
			Handle:      "agy-61",
			Place:       store.Place{Server: "unix:///fake.sock", SessionID: "session:old", BlockID: "block:old"},
			Incarnation: store.Incarnation{PID: dead},
		}, time.Now()); err != nil {
			t.Fatal(err)
		}

		_, err := e.Caller(context.Background(), envOf("ANTIGRAVITY_CONVERSATION_ID", "conv-61", "REX_BLOCK", "block:new"))
		stale, ok := errors.AsType[*StaleLeaseError](err)
		if !ok {
			t.Fatalf("Caller err = %v (%T), want *StaleLeaseError", err, err)
		}
		if _, ok := errors.AsType[*DuplicateSessionError](err); ok {
			t.Fatalf("dead local lease must not be *DuplicateSessionError: %v", err)
		}
		if stale.Handle != "agy-61" || stale.Block != "block:old" || stale.RexSession != "session:old" || stale.PID != dead || stale.Reason != "agent_gone" {
			t.Fatalf("stale fields = %+v", stale)
		}
		if strings.Contains(err.Error(), "is live as") {
			t.Errorf("stale lease error falsely claims 'is live as': %q", err.Error())
		}
		f := Classify(err)
		if f.Code != fault.NoIdentity || f.Details["reason"] != "stale_lease" || f.Details["lease_session"] != "session:old" || f.NextAction != "" || !strings.Contains(f.Hint, "recorded Rex session") {
			t.Fatalf("Classify(stale) = %+v", f)
		}
	})

	t.Run("reused PID returns StaleLeaseError (incarnation_gone)", func(t *testing.T) {
		e, pid := callerWorld(t, "unix:///fake.sock", func(pid int) store.Incarnation {
			inc := realStart(pid)
			inc.StartTime++
			return inc
		})
		e.Rex = nil
		_, err := shellUnder(e, pid).Caller(context.Background(), envOf("CLAUDE_CODE_SESSION_ID", sbSession, "REX_BLOCK", sbDuplicateBlock))
		stale, okStale := errors.AsType[*StaleLeaseError](err)
		_, isDup := errors.AsType[*DuplicateSessionError](err)
		if !okStale || isDup {
			t.Fatalf("reused PID Caller err = %v (%T), want *StaleLeaseError (not DuplicateSessionError)", err, err)
		}
		if stale.Reason != "incarnation_gone" {
			t.Fatalf("stale.Reason = %q, want incarnation_gone", stale.Reason)
		}
	})

	t.Run("live incumbent still returns DuplicateSessionError", func(t *testing.T) {
		e, _ := callerWorld(t, "unix:///fake.sock", realStart)
		e.Rex = nil
		other := sbAgent(t)
		_, err := shellUnder(e, other.Process.Pid).Caller(context.Background(), envOf("CLAUDE_CODE_SESSION_ID", sbSession, "REX_BLOCK", sbDuplicateBlock))
		if _, ok := errors.AsType[*StaleLeaseError](err); ok {
			t.Fatalf("live incumbent must not return StaleLeaseError: %v", err)
		}
		wantDuplicate(t, err, "claude-01", sbIncumbentBlock)
	})
}

func TestResolveOperatorDistinguishesDeadStaleLeaseFromLiveDuplicateWithoutRexIO(t *testing.T) {
	realStart := func(pid int) store.Incarnation {
		st, err := processStartTime(pid)
		if err != nil {
			t.Fatal(err)
		}
		return store.Incarnation{PID: pid, StartTime: st}
	}

	t.Run("dead local stale lease fails closed as GuardOperatorOnly with StaleLeaseError and zero Rex I/O", func(t *testing.T) {
		e := operatorWorld(t) // Rex == nil, AMQ == nil
		dead := spawnDeadPID(t)
		if err := e.Store.PutIdentity(store.Identity{Handle: "agy-61", Kind: core.Agy, Role: core.PersonalRole, Sessions: []string{"conv-61"}}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Store.AcquireLease(store.Lease{
			Handle:      "agy-61",
			Place:       store.Place{Server: fakeServer, SessionID: "session:old", BlockID: "block:old"},
			Incarnation: store.Incarnation{PID: dead},
		}, e.Now()); err != nil {
			t.Fatal(err)
		}
		getenv := envOf("ANTIGRAVITY_CONVERSATION_ID", "conv-61", "REX_BLOCK", "block:new")

		for name, err := range map[string]error{
			"ResolveOperator":   func() error { _, err := e.ResolveOperator(getenv); return err }(),
			"OperatorGate":      e.OperatorGate(getenv, false),
			"OperatorGate self": e.OperatorGate(getenv, true),
		} {
			if operatorReason(err) != GuardOperatorOnly || !errors.Is(err, ErrRefused) {
				t.Fatalf("%s err = %v, want GuardOperatorOnly / ErrRefused", name, err)
			}
			stale, okStale := errors.AsType[*StaleLeaseError](err)
			_, isDup := errors.AsType[*DuplicateSessionError](err)
			if !okStale || isDup {
				t.Fatalf("%s err = %v, want wrapped *StaleLeaseError (not *DuplicateSessionError)", name, err)
			}
			if stale.Reason != "agent_gone" {
				t.Errorf("%s stale.Reason = %q, want agent_gone", name, stale.Reason)
			}
			if strings.Contains(err.Error(), "is live as") {
				t.Errorf("%s falsely claims 'is live as': %q", name, err.Error())
			}
			f, ok := fault.As(err)
			if !ok || f.Details["stale_lease"] != true || f.Details["lease_session"] != "session:old" || f.NextAction != "" || !strings.Contains(f.Hint, "recorded Rex session") {
				t.Errorf("%s fault details = %+v", name, f)
			}
		}
	})

	t.Run("reused PID fails closed as GuardOperatorOnly with StaleLeaseError (incarnation_gone)", func(t *testing.T) {
		e := operatorWorld(t)
		reused := sbAgent(t)
		inc := realStart(reused.Process.Pid)
		inc.StartTime++
		if err := e.Store.PutIdentity(store.Identity{Handle: "agy-61", Kind: core.Agy, Role: core.PersonalRole, Sessions: []string{"conv-61"}}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Store.AcquireLease(store.Lease{
			Handle:      "agy-61",
			Place:       store.Place{Server: fakeServer, SessionID: "session:old", BlockID: "block:old"},
			Incarnation: inc,
		}, e.Now()); err != nil {
			t.Fatal(err)
		}
		e.Ancestors = func() ([]proc, error) { return []proc{{PID: 9001}, {PID: reused.Process.Pid}}, nil }

		_, err := e.ResolveOperator(envOf("ANTIGRAVITY_CONVERSATION_ID", "conv-61"))
		stale, okStale := errors.AsType[*StaleLeaseError](err)
		_, isDup := errors.AsType[*DuplicateSessionError](err)
		if operatorReason(err) != GuardOperatorOnly || !okStale || isDup || stale.Reason != "incarnation_gone" {
			t.Fatalf("ResolveOperator reused PID = %v, want GuardOperatorOnly + StaleLeaseError(incarnation_gone)", err)
		}
	})

	t.Run("live incumbent still fails closed as GuardOperatorOnly with DuplicateSessionError", func(t *testing.T) {
		e := operatorWorld(t)
		live := sbAgent(t)
		if err := e.Store.PutIdentity(store.Identity{Handle: "agy-61", Kind: core.Agy, Role: core.PersonalRole, Sessions: []string{"conv-61"}}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Store.AcquireLease(store.Lease{
			Handle:      "agy-61",
			Place:       store.Place{Server: fakeServer, SessionID: "session:hub", BlockID: "block:inc"},
			Incarnation: realStart(live.Process.Pid),
		}, e.Now()); err != nil {
			t.Fatal(err)
		}

		_, err := e.ResolveOperator(envOf("ANTIGRAVITY_CONVERSATION_ID", "conv-61", "REX_BLOCK", "block:dup"))
		_, isDup := errors.AsType[*DuplicateSessionError](err)
		_, isStale := errors.AsType[*StaleLeaseError](err)
		if operatorReason(err) != GuardOperatorOnly || !errors.Is(err, ErrRefused) || !isDup || isStale {
			t.Fatalf("ResolveOperator live incumbent = %v, want GuardOperatorOnly + DuplicateSessionError", err)
		}
		if !strings.Contains(err.Error(), "is live as agy-61 in block:inc") {
			t.Errorf("live incumbent err = %q, want 'is live as agy-61 in block:inc'", err.Error())
		}
		if f, _ := fault.As(err); f.Details["stale_lease"] != nil {
			t.Errorf("live incumbent should not carry stale_lease detail: %+v", f.Details)
		}
	})
}
