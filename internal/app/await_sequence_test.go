package app

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/rex"
)

// startupLook is what one look of a startup wait reads in block: a status
// over a screen, or, when adopt is set, the record of the adopted agent.
type startupLook struct {
	st    rex.Status
	vt    string
	adopt bool
}

// scriptedStart plays looks to a startup wait, one per screen capture of
// block, so a sequence does not depend on the poll's timing; its last look
// holds.
type scriptedStart struct {
	*fakeTerm
	store    func(seed) error
	looks    []startupLook
	at       int
	captures int
}

func (s *scriptedStart) ProgramStatus(ctx context.Context, b string) (rex.Status, bool, error) {
	if b != block {
		return s.fakeTerm.ProgramStatus(ctx, b)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.looks[s.at].st, true, nil
}

func (s *scriptedStart) CaptureVT(ctx context.Context, b string) (string, error) {
	if b != block {
		return s.fakeTerm.CaptureVT(ctx, b)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.captures++
	vt := s.looks[s.at].vt
	if s.at < len(s.looks)-1 {
		s.at++
		if s.looks[s.at].adopt {
			if err := s.store(seed{Handle: "agy-01", Kind: core.Agy, Server: fakeServer, BlockID: block, AgentPID: os.Getpid()}); err != nil {
				return "", err
			}
		}
	}
	return vt, nil
}

// awaitScripted runs one startup wait of kind over looks, for at most budget.
func awaitScripted(t *testing.T, kind core.Kind, budget time.Duration, looks ...startupLook) (core.Startup, *scriptedStart, time.Duration) {
	t.Helper()
	s := &scriptedStart{fakeTerm: &fakeTerm{}, looks: looks}
	e := fixture(t, s.fakeTerm)
	e.Rex, e.RexOn = s, func(string) Terminal { return s }
	if err := unplant(e.Store, "codex"); err != nil {
		t.Fatal(err)
	}
	s.store = func(sd seed) error { return putSeed(e.Store, sd) }
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	start := time.Now()
	got, err := e.AwaitStartup(ctx, block, kind)
	if err != nil {
		t.Fatal(err)
	}
	return got, s, time.Since(start)
}

// Antigravity 1.5.25 reports blocked (auth) for ~16ms while a signed-in cold
// start signs in silently, byte-identical to a signed-out start's login menu,
// and a look can read it over the "Signing in" screen (the real captures). A
// wait that reads it on one look and idle on the next goes on to the
// adoption; a blocked (auth) held over the login menu ends the wait on the
// next look.
func TestAStartupWaitReportsOnlyAnAuthBlockerThatHolds(t *testing.T) {
	auth := rex.Status{State: "blocked", Kind: "auth", Msg: "Sign in required", App: "antigravity", EffectiveApp: "antigravity"}
	idle := rex.Status{State: "idle", App: "antigravity", EffectiveApp: "antigravity"}
	signingIn := startupLook{st: idle, vt: agyFixture(t, "rex-agy-signing-in")}
	blip := startupLook{st: auth, vt: agyFixture(t, "rex-agy-signing-in-under-blocked")}
	menu := startupLook{st: auth, vt: agyFixture(t, "rex-agy-sign-in-menu")}
	adopted := startupLook{adopt: true}

	for _, kind := range []core.Kind{core.Agy, ""} { // a launcher's wait, and a bare agent await
		got, _, _ := awaitScripted(t, kind, 5*time.Second, blip, signingIn, adopted)
		if got.Status != core.StartupAdopted || got.Handle != "agy-01" {
			t.Errorf("kind %q: a blocked (auth) blip, then idle, then adoption: %+v", kind, got)
		}
		got, _, _ = awaitScripted(t, kind, 5*time.Second, blip, signingIn, blip, signingIn, adopted)
		if got.Status != core.StartupAdopted {
			t.Errorf("kind %q: auth, idle, auth, idle, adoption: %+v", kind, got)
		}
		got, _, _ = awaitScripted(t, kind, 150*time.Millisecond, blip, signingIn)
		if got.Status != core.StartupTimeout {
			t.Errorf("kind %q: a blip, then a start that is never adopted: %+v, want timeout", kind, got)
		}
		got, s, took := awaitScripted(t, kind, 5*time.Second, menu)
		if got.Status != core.StartupBlocked || !strings.Contains(got.Note, "(auth)") || s.captures != 2 || took >= time.Second {
			t.Errorf("kind %q: held over the login menu: %+v after %d looks in %s, want blocked (auth) on the second look", kind, got, s.captures, took)
		}
	}
}
