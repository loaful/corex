package app

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// Real ids share their leading characters (UUIDv7 starts with the time):
// these three Epics differ only after 01a28ae0-90 and 01a28ae6.
const (
	refEpicA = "session:01a28ae0-9008-7fe3-b4a9-859619a0f489"
	refEpicB = "session:01a28ae0-9011-7c00-8000-000000000001"
	refEpicC = "session:01a28ae6-4552-7f83-8507-4600621fb007"
	refHub   = "session:01a2897a-a84e-7b68-8c2f-c56be9fe2b2a"
	refLive  = "session:01a28acc-955d-7c31-bf31-44eaba648b0e"
	refTab   = "block:01a28ae6-3c50-752f-8d65-51cea5a2fb6d"
	refTab2  = "block:01a28ae6-3c99-7000-8000-000000000002"
)

func refWorld(t *testing.T) (Env, *fakeTerm) {
	t.Helper()
	term := &fakeTerm{sessions: map[string]string{"window:live": refLive}}
	e := fixture(t, term)
	closed := time.Now().Add(-time.Hour)
	for _, l := range []store.EpicLifecycle{
		{SessionID: refEpicA, Name: "corex-owl-31", State: store.EpicOpened},
		{SessionID: refEpicB, Name: "login-fix", State: store.EpicClosed, ClosedAt: &closed},
		{SessionID: refEpicC, Name: "login-fix", State: store.EpicOpened},
		{SessionID: "session:01a1eac4-f222-7d79-9291-9a8a86d39ec3", Name: "twice", State: store.EpicOpened},
		{SessionID: "session:01a1eac4-f333-7d79-9291-9a8a86d39ec3", Name: "twice", State: store.EpicHandBack},
	} {
		if err := e.Store.PutEpicLifecycle(l); err != nil {
			t.Fatal(err)
		}
	}
	for _, r := range []store.ConsultReceipt{
		{ID: "c1", SessionID: refHub, State: store.ConsultBound, Name: "login-design", Window: "window:c1", Block: refTab, OpenedAt: time.Now()},
		{ID: "c2", SessionID: refHub, State: store.ConsultBound, Name: "q", Window: "window:c2", Block: refTab2, OpenedAt: time.Now(), ClosedAt: time.Now(), Closed: store.ConsultClosed},
	} {
		if err := e.Store.PutConsult(r); err != nil {
			t.Fatal(err)
		}
	}
	return e, term
}

func TestResolveRef(t *testing.T) {
	e, term := refWorld(t)
	ctx := context.Background()
	for _, c := range []struct {
		kind        RefKind
		ref, prefix string
		want        string
	}{
		{RefSession, "corex-owl-31", "", refEpicA},
		// The open Epic of a reused name wins over the closed one.
		{RefSession, "login-fix", "", refEpicC},
		{RefSession, "01a28ae0-9008", "01a28ae0-9008", refEpicA},
		{RefSession, "session:01a28ae6", "01a28ae6", refEpicC},
		// A consult's host session and a session only Rex knows.
		{RefSession, "01a2897a", "01a2897a", refHub},
		{RefSession, "01a28acc", "01a28acc", refLive},
		{RefBlock, "login-design", "", refTab},
		{RefBlock, "block:01a28ae6-3c99", "01a28ae6-3c99", refTab2},
		// A closed consult still answers to its name when no open one does.
		{RefBlock, "q", "", refTab2},
	} {
		got, err := e.ResolveRef(ctx, c.kind, c.ref, c.prefix)
		if err != nil || got != c.want {
			t.Errorf("%s %q: %q, %v; want %q", c.kind, c.ref, got, err, c.want)
		}
	}
	for _, c := range []struct {
		kind        RefKind
		ref, prefix string
		code        fault.Code
		candidates  int
	}{
		{RefSession, "01a28ae0", "01a28ae0", fault.Conflict, 2},
		{RefSession, "twice", "", fault.Conflict, 2},
		{RefBlock, "01a28ae6-3c", "01a28ae6-3c", fault.Conflict, 2},
		{RefSession, "nonesuch", "", fault.NotFound, 0},
		// Too short to be a prefix, and no name.
		{RefSession, "01a", "01a", fault.NotFound, 0},
		{RefBlock, "ffff", "ffff", fault.NotFound, 0},
	} {
		_, err := e.ResolveRef(ctx, c.kind, c.ref, c.prefix)
		f, ok := fault.As(err)
		if !ok || f.Code != c.code {
			t.Errorf("%s %q: %v, want %s", c.kind, c.ref, err, c.code)
			continue
		}
		if c.code == fault.Conflict {
			cands, _ := f.Details["candidates"].([]string)
			if f.Details["reason"] != "ambiguous_ref" || len(cands) != c.candidates {
				t.Errorf("%s %q: details %v, want ambiguous_ref with %d candidates", c.kind, c.ref, f.Details, c.candidates)
			}
		}
	}
	// A name asks nothing of Rex; a prefix nothing matches, when Rex cannot
	// list its sessions, is Rex's failure, not not_found.
	term.sessionsErr = errors.New("rex is down")
	if got, err := e.ResolveRef(ctx, RefSession, "corex-owl-31", ""); err != nil || got != refEpicA {
		t.Errorf("a name with Rex down: %q, %v", got, err)
	}
	if got, err := e.ResolveRef(ctx, RefSession, "01a28ae6", "01a28ae6"); err != nil || got != refEpicC {
		t.Errorf("a recorded prefix with Rex down: %q, %v", got, err)
	}
	if _, err := e.ResolveRef(ctx, RefSession, "01a28acc", "01a28acc"); err == nil || !errors.Is(err, term.sessionsErr) {
		t.Errorf("an unrecorded prefix with Rex down: %v, want Rex's error", err)
	}
	cands := []string{}
	_, err := e.ResolveRef(ctx, RefSession, "01a28ae0", "01a28ae0")
	if f, ok := fault.As(err); ok {
		cands, _ = f.Details["candidates"].([]string)
	}
	if !slices.Contains(cands, refEpicA+" (corex-owl-31)") {
		t.Errorf("candidates %q do not name each id with its name", cands)
	}
}
