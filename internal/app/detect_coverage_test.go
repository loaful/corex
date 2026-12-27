package app

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pelletier/go-toml/v2"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/rex"
)

// coverageFixture is one entry of internal/detect/testdata/fixtures.toml, the
// harness coverage contract; internal/detect checks every declared state has
// one and that detect's verdict is what it claims.
type coverageFixture struct {
	Harness    string            `toml:"harness"`
	State      string            `toml:"state"`
	VT         string            `toml:"vt"`
	Provenance string            `toml:"provenance"`
	Note       string            `toml:"note"`
	Status     map[string]string `toml:"status"`
	Expect     map[string]string `toml:"expect"`
}

func coverageFixtures(t *testing.T) []coverageFixture {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "detect", "testdata", "fixtures.toml"))
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		Fixture []coverageFixture `toml:"fixture"`
	}
	dec := toml.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		t.Fatal(err)
	}
	if len(m.Fixture) == 0 {
		t.Fatal("no fixtures")
	}
	return m.Fixture
}

func (f coverageFixture) screen(t *testing.T) string {
	t.Helper()
	if f.VT == "" {
		return ""
	}
	b, err := os.ReadFile(filepath.Join("..", "detect", "testdata", f.VT))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func (f coverageFixture) status() rex.Status {
	return rex.Status{State: f.Status["state"], Kind: f.Status["kind"], Msg: f.Status["msg"], App: f.Status["app"]}
}

// closeOutcome names what unrest said of a pane.
func closeOutcome(why string) string {
	switch {
	case why == "":
		return "at_rest"
	case strings.Contains(why, "draft in input box"):
		return "draft"
	case strings.HasSuffix(why, ": blocked"):
		return "blocked"
	case strings.HasSuffix(why, ": working"):
		return "working"
	case strings.HasSuffix(why, ": reports no state"):
		return "no_state"
	}
	return why
}

// Each fixture of the coverage contract drives every consumer that applies to
// its harness: the injector's doorbell (not for a harness that receives mail
// in its own process), the startup wait of a launcher that names the
// harness, close's at-rest check, the watchdog's blocked look, and, for the
// shell, revive's free-pane check.
func TestEachCoverageFixtureDrivesItsConsumers(t *testing.T) {
	ctx := context.Background()
	for _, f := range coverageFixtures(t) {
		name := f.Harness + "/" + f.State
		vt, st, kind := f.screen(t), f.status(), core.Kind(f.Harness)
		if f.Harness == "shell" {
			e, term := agyEnv(t, core.Codex, st, vt)
			term.fakeTerm.fgs = map[string]rex.Process{block: {PID: exitedPID, Name: "-fish"}}
			rec := recordNamed(t, e, "codex")
			why, _, err := e.freeShell(ctx, core.SessionKey{Server: rec.Server}, rec)
			got := "free"
			if why != "" {
				got = "busy"
			}
			if err != nil || got != f.Expect["revive"] {
				t.Errorf("%s: revive %s (%q, %v), want %s", name, got, why, err, f.Expect["revive"])
			}
			continue
		}

		want, has := f.Expect["doorbell"]
		switch {
		case kind.InProcess() && has:
			t.Errorf("%s: a harness that receives mail in-process has no doorbell outcome", name)
		case !kind.InProcess():
			e, term := agyEnv(t, kind, st, vt, "m1")
			o := inject(e)
			got := o.Code
			if o.Progress == core.Accepted {
				got = "write"
			}
			if got != want || (want == "write") != (len(term.writes) == 1) || (want != "write" && len(term.writes) != 0) {
				t.Errorf("%s: doorbell %s (%+v, %d writes), want %s", name, got, o, len(term.writes), want)
			}
		}

		e, _ := agyEnv(t, kind, st, vt)
		if err := unplant(e.Store, "codex"); err != nil {
			t.Fatal(err)
		}
		o, err := e.observeStartup(ctx, Location{Server: fakeServer, Block: block}, kind)
		if err != nil {
			t.Fatal(err)
		}
		// startup is the fixture's steady state: the same look twice. Only a
		// blocked status with nothing on screen to back it waits for the
		// second look; whatever the screen shows decides on the first.
		got, first := startupOf(o, o)
		if got != f.Expect["startup"] {
			t.Errorf("%s: startup %q, want %q", name, got, f.Expect["startup"])
		}
		if want := map[bool]string{true: "", false: got}[statusOnlyBlocker(o)]; first != want {
			t.Errorf("%s: startup decided %q on its first look, want %q", name, first, want)
		}

		e, term := agyEnv(t, kind, st, vt)
		why, err := e.unrest(ctx, term, recordNamed(t, e, "codex"))
		if err != nil || closeOutcome(why) != f.Expect["close"] {
			t.Errorf("%s: close %q (%v), want %s", name, why, err, f.Expect["close"])
		}

		// The watchdog's blocked look: its first sight of a prompt only the
		// user can answer opens the episode it later tells them of.
		e, _ = agyEnv(t, kind, st, vt)
		rec := recordNamed(t, e, "codex")
		if err := e.blocked(ctx, rec, Session{}, e.Rex, rec); err != nil {
			t.Fatal(err)
		}
		mark, err := e.Store.HealthMark(rec.BlockID)
		if err != nil {
			t.Fatal(err)
		}
		if got := map[bool]string{true: "episode", false: "none"}[!mark.BlockedSince.IsZero()]; got != f.Expect["blocked"] {
			t.Errorf("%s: blocked look %s, want %s", name, got, f.Expect["blocked"])
		}
	}
}

// startupOf is the outcome a startup wait reaches over looks (steady), and
// the one it had reached after the first look alone (first); "" keeps
// waiting.
func startupOf(looks ...core.StartupObservation) (steady, first string) {
	var w core.StartupWatch
	for i, o := range looks {
		if s, done := w.Look(o); done {
			if i == 0 {
				first = string(s.Status)
			}
			return string(s.Status), first
		}
	}
	return "", ""
}

// statusOnlyBlocker says whether a look's only sign that the agent waits on
// the user is its blocked status: no trust dialog or countdown on screen.
func statusOnlyBlocker(o core.StartupObservation) bool {
	a, ok := o.Activity.(core.AwaitingUser)
	return ok && a.Cause == core.AwaitStatus && a.Trust == "" && !a.SelfDenying
}
