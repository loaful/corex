package app

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/detect"
)

// unknownKind is a harness outside the kind inventory (core.Kinds).
const unknownKind = core.Kind("bogus")

// The launch contracts of the kind inventory: every kind core.Kinds lists has
// a start command, an interactive start for a consult, and a resume command,
// each its own CLI's; a kind outside the inventory has none of them.
func TestKindInventoryLaunchContracts(t *testing.T) {
	for _, k := range core.Kinds() {
		if cmd := startCommand(k, "brief"); len(cmd) == 0 || cmd[0] != string(k) {
			t.Errorf("%s: start command %q", k, cmd)
		}
		if cmd := consultStart(k, "brief"); len(cmd) == 0 || cmd[0] != string(k) {
			t.Errorf("%s: consult start %q", k, cmd)
		}
		if cmd, ok := resumeCommand(k, "0190a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b", "prompt"); !ok || len(cmd) == 0 || cmd[0] != string(k) {
			t.Errorf("%s: resume command %q %v", k, cmd, ok)
		}
	}
	if cmd := startCommand(unknownKind, "brief"); cmd != nil {
		t.Errorf("an unknown kind starts as %q", cmd)
	}
	if cmd := consultStart(unknownKind, "brief"); cmd != nil {
		t.Errorf("an unknown kind consults as %q", cmd)
	}
	if cmd, ok := resumeCommand(unknownKind, "0190a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b", "prompt"); ok || cmd != nil {
		t.Errorf("an unknown kind resumes as %q", cmd)
	}
}

// An unknown kind is refused on every launch path, before any effect: a
// summon starts no pane and reserves no seat, epic open opens no session,
// and consult open writes no receipt and opens no tab (MAINT-1).
func TestUnknownKindRefusedOnEveryLaunchPath(t *testing.T) {
	ctx := context.Background()
	t.Run("summon", func(t *testing.T) {
		e, term, loc := summonWorld(t)
		res := summon(t, e, loc, "implementer", func(r *SummonRequest) { r.Harness, r.Asked = string(unknownKind), "start one" })
		if res.Action != "refused" || !strings.Contains(res.Reason, string(unknownKind)) || res.Block != "" {
			t.Errorf("summon on an unknown harness: %+v", res)
		}
		if len(term.launches) != 0 {
			t.Errorf("launched: %+v", term.launches)
		}
		if n, _ := e.Store.PendingSummons("session:s", e.Now()); n != 0 {
			t.Errorf("pending reservations: %d", n)
		}
	})
	t.Run("epic open", func(t *testing.T) {
		e, term, loc, goal := openEpicWorld(t)
		op, err := asPane(e, loc.Block).ResolveOperator(locEnv(loc))
		if err != nil {
			t.Fatal(err)
		}
		_, err = e.OpenEpicFor(ctx, op, EpicRequest{Name: "x", Dir: filepath.Dir(goal), Goal: goal, Harness: string(unknownKind)})
		if !errors.Is(err, ErrUsage) || !strings.Contains(err.Error(), string(unknownKind)) {
			t.Errorf("epic open on an unknown harness: %v", err)
		}
		if len(term.sessions_) != 0 || len(term.launches) != 0 {
			t.Errorf("opened: sessions %+v, launches %+v", term.sessions_, term.launches)
		}
	})
	t.Run("consult open", func(t *testing.T) {
		e, term, _, op := consultWorld(t)
		_, err := e.OpenConsult(ctx, op, ConsultRequest{Name: "q", Harness: string(unknownKind), Asked: "ask", OpID: "op:q"})
		if !errors.Is(err, ErrUsage) || !strings.Contains(err.Error(), string(unknownKind)) {
			t.Errorf("consult open on an unknown harness: %v", err)
		}
		if rs, _ := e.Store.Consults(); len(rs) != 0 {
			t.Errorf("receipts: %+v", rs)
		}
		if len(term.launches) != 0 {
			t.Errorf("launched: %+v", term.launches)
		}
	})
}

// Every kind of the inventory has its detection profile (internal/detect owns
// the observation facts); a kind with none is judged by no profile and
// authorizes nothing.
func TestKindInventoryDetectionProfiles(t *testing.T) {
	states, err := detect.States()
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range core.Kinds() {
		if len(states[string(k)]) == 0 {
			t.Errorf("%s: no detection profile", k)
		}
	}
	if _, err := detect.Evaluate(string(unknownKind), detect.Input{}); err == nil {
		t.Error("an unknown kind was judged")
	}
}
