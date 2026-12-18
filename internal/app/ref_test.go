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
// these Epics differ only after 01a28ae0-90 and 01a28ae6.
const (
	refEpicA   = "session:01a28ae0-9008-7fe3-b4a9-859619a0f489"
	refEpicB   = "session:01a28ae0-9011-7c00-8000-000000000001"
	refEpicC   = "session:01a28ae6-4552-7f83-8507-4600621fb007"
	refHub     = "session:01a2897a-a84e-7b68-8c2f-c56be9fe2b2a"
	refLive    = "session:01a28acc-955d-7c31-bf31-44eaba648b0e"
	refTab     = "block:01a28ae6-3c50-752f-8d65-51cea5a2fb6d"
	refTab2    = "block:01a28ae6-3c99-7000-8000-000000000002"
	refPending = "block:01a28af1-0000-7000-8000-00000000000f"
)

func refWorld(t *testing.T) (Env, *fakeTerm) {
	t.Helper()
	// Rex has a session no record names, and in it a pane no agent was
	// adopted in yet (a summon's, before agent await).
	term := &fakeTerm{sessions: map[string]string{"window:live": refLive}, windows: map[string]string{refPending: "window:live"}}
	e := fixture(t, term)
	closed := time.Now().Add(-time.Hour)
	for _, l := range []store.EpicLifecycle{
		{SessionID: refEpicA, Name: "corex-owl-31", State: store.EpicOpened},
		{SessionID: refEpicB, Name: "login-fix", State: store.EpicClosed, ClosedAt: &closed},
		{SessionID: refEpicC, Name: "login-fix", State: store.EpicOpened},
		{SessionID: "session:01a1eac4-f222-7d79-9291-9a8a86d39ec3", Name: "login revamp with SSO, passkeys", State: store.EpicOpened},
	} {
		if err := e.Store.PutEpicLifecycle(l); err != nil {
			t.Fatal(err)
		}
	}
	for _, r := range []store.ConsultReceipt{
		{ID: "c1", SessionID: refHub, State: store.ConsultBound, Name: "login-design", Window: "window:c1", Block: refTab, OpenedAt: time.Now()},
		// Its name is the start of the other consult's block.
		{ID: "c2", SessionID: refHub, State: store.ConsultBound, Name: "01a28ae6-3c50", Window: "window:c2", Block: refTab2, OpenedAt: time.Now(), ClosedAt: time.Now(), Closed: store.ConsultClosed},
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
		kind         RefKind
		ref          string
		name, prefix string
		want         string
	}{
		{RefSession, "corex-owl-31", "corex-owl-31", "", refEpicA},
		{RefSession, "name:login revamp with SSO, passkeys", "login revamp with SSO, passkeys", "", "session:01a1eac4-f222-7d79-9291-9a8a86d39ec3"},
		{RefSession, "01a28ae0-9008", "01a28ae0-9008", "01a28ae0-9008", refEpicA},
		{RefSession, "session:01a28ae6", "", "01a28ae6", refEpicC},
		// A consult's host session, and a session only Rex knows.
		{RefSession, "01a2897a", "01a2897a", "01a2897a", refHub},
		{RefSession, "01a28acc", "01a28acc", "01a28acc", refLive},
		{RefBlock, "login-design", "login-design", "", refTab},
		{RefBlock, "block:01a28ae6-3c99", "", "01a28ae6-3c99", refTab2},
		// A closed consult still answers to a name no other one has.
		{RefBlock, "name:01a28ae6-3c50", "01a28ae6-3c50", "", refTab2},
		// The id prefix alone is the open consult's block.
		{RefBlock, "block:01a28ae6-3c50", "", "01a28ae6-3c50", refTab},
		// A pane Rex has that no agent was adopted in.
		{RefBlock, "01a28af1", "01a28af1", "01a28af1", refPending},
	} {
		got, err := e.ResolveRef(ctx, c.kind, c.ref, c.name, c.prefix)
		if err != nil || got != c.want {
			t.Errorf("%s %q: %q, %v; want %q", c.kind, c.ref, got, err, c.want)
		}
	}
	for _, c := range []struct {
		kind         RefKind
		ref          string
		name, prefix string
		code         fault.Code
		candidates   []string
	}{
		{RefSession, "01a28ae0", "01a28ae0", "01a28ae0", fault.Conflict, []string{refEpicA + " (corex-owl-31)", refEpicB + " (login-fix, ended)"}},
		// Two Epics took the name: the closed one counts as much as the open.
		{RefSession, "login-fix", "login-fix", "", fault.Conflict, []string{refEpicB + " (login-fix, ended)", refEpicC + " (login-fix)"}},
		// A bare word is a name and a prefix: one consult's name, another's id.
		{RefBlock, "01a28ae6-3c50", "01a28ae6-3c50", "01a28ae6-3c50", fault.Conflict, []string{refTab + " (login-design)", refTab2 + " (01a28ae6-3c50, ended)"}},
		{RefSession, "nonesuch", "nonesuch", "", fault.NotFound, nil},
		{RefBlock, "ffff", "ffff", "ffff", fault.NotFound, nil},
	} {
		_, err := e.ResolveRef(ctx, c.kind, c.ref, c.name, c.prefix)
		f, ok := fault.As(err)
		if !ok || f.Code != c.code {
			t.Errorf("%s %q: %v, want %s", c.kind, c.ref, err, c.code)
			continue
		}
		if c.code == fault.Conflict {
			cands, _ := f.Details["candidates"].([]string)
			if f.Details["reason"] != "ambiguous_ref" || !slices.Equal(cands, c.candidates) {
				t.Errorf("%s %q: details %v, want ambiguous_ref with %q", c.kind, c.ref, f.Details, c.candidates)
			}
		}
	}
	// A pane of a session whose blocks Rex could not list may share an
	// unrecorded prefix: the one it did list is no unique answer.
	term.windows["block:01a28af1-0000-7000-8000-0000000000aa"] = "window:other"
	term.sessions["window:other"] = "session:01a28acd-0000-7000-8000-000000000001"
	if _, err := e.ResolveRef(ctx, RefBlock, "01a28af1", "01a28af1", "01a28af1"); !isCode(err, fault.Conflict) {
		t.Errorf("two live panes share a prefix: %v", err)
	}
	listErr := errors.New("list blocks failed")
	term.listing = func(session string) {
		term.mu.Lock()
		defer term.mu.Unlock()
		term.listErr = nil
		if session == "session:01a28acd-0000-7000-8000-000000000001" {
			term.listErr = listErr
		}
	}
	if got, err := e.ResolveRef(ctx, RefBlock, "01a28af1", "01a28af1", "01a28af1"); !errors.Is(err, listErr) {
		t.Errorf("a partial listing: %q, %v; want the listing's error", got, err)
	}
	term.listing, term.listErr = nil, nil
	delete(term.windows, "block:01a28af1-0000-7000-8000-0000000000aa")
	// A name asks nothing of Rex; a recorded prefix still resolves with Rex
	// down, and one nothing recorded matches is Rex's failure, not
	// not_found.
	term.sessionsErr = errors.New("rex is down")
	if got, err := e.ResolveRef(ctx, RefSession, "corex-owl-31", "corex-owl-31", ""); err != nil || got != refEpicA {
		t.Errorf("a name with Rex down: %q, %v", got, err)
	}
	if got, err := e.ResolveRef(ctx, RefSession, "session:01a28ae6", "", "01a28ae6"); err != nil || got != refEpicC {
		t.Errorf("a recorded prefix with Rex down: %q, %v", got, err)
	}
	for _, kind := range []RefKind{RefSession, RefBlock} {
		if _, err := e.ResolveRef(ctx, kind, "01a28acc", "01a28acc", "01a28acc"); err == nil || !errors.Is(err, term.sessionsErr) {
			t.Errorf("%s: an unrecorded prefix with Rex down: %v, want Rex's error", kind, err)
		}
	}
}
