package app

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
)

// longSelfBin is an install path too long for any form of the doorbell, with
// no corex on PATH: core.Doorbell refuses it (doorbell_too_wide).
var longSelfBin = "/opt/" + strings.Repeat("a-very-long-install-directory/", 3) + "corex"

// An unsupervised agent's doorbell that no form fits is told to the user's
// desktop by the same Inject that failed: amq holds the failed cohort until
// new mail arrives and an idle agent fires no hook, so nothing would call
// again to notice (formal/doorbell-confirm FINDINGS.md, Finding 4).
func TestAnUnsupervisedDoorbellThatCannotRingIsToldAtOnce(t *testing.T) {
	f := &fakeTerm{state: "idle", submit: true}
	e := fixture(t, f, "m1")
	e.SelfBin = longSelfBin
	var project []string
	e.Notify = func(_ Location, _, text string) error { project = append(project, text); return nil }
	o := inject(e)
	if o.Progress != core.Failed || o.Code != core.CodeDoorbellTooWide || len(f.writes) != 0 {
		t.Fatalf("setup: inject %+v writes %q, want failed/%s and nothing typed", o, f.writes, core.CodeDoorbellTooWide)
	}
	if len(project) != 1 || !strings.Contains(project[0], core.CodeDoorbellTooWide) {
		t.Fatalf("desktop %q, want one alert naming %s", project, core.CodeDoorbellTooWide)
	}
	if o := inject(e); o.Code != core.CodeDoorbellTooWide || len(project) != 1 {
		t.Fatalf("a second refusal for the same mail: %+v, desktop %q, want the one alert", o, project)
	}
}

// The alert does not depend on the attempt's log: with h's ledger busy
// elsewhere the attempt goes unrecorded, and the same Inject still tells the
// desktop, since nothing later would.
func TestADoorbellThatCannotRingIsToldWhenItsLogIsBusy(t *testing.T) {
	f := &fakeTerm{state: "idle", submit: true}
	e := fixture(t, f, "m1")
	e.SelfBin = longSelfBin
	var project []string
	e.Notify = func(_ Location, _, text string) error { project = append(project, text); return nil }
	unlock, err := e.Store.LockLedger(context.Background(), "codex")
	if err != nil {
		t.Fatal(err)
	}
	o := inject(e)
	unlock()
	if o.Progress != core.Failed || o.Code != core.CodeDoorbellTooWide {
		t.Fatalf("setup: inject %+v, want failed/%s", o, core.CodeDoorbellTooWide)
	}
	if h, err := e.Store.InjectHistory("codex"); err != nil || len(h) != 0 {
		t.Fatalf("setup: history %+v (%v), want the attempt unrecorded", h, err)
	}
	if len(project) != 1 || !strings.Contains(project[0], core.CodeDoorbellTooWide) {
		t.Fatalf("desktop %q, want one alert naming %s", project, core.CodeDoorbellTooWide)
	}
}

// An unlogged attempt counts only for the lease it rang: once the handle is
// held by another lease (adopted again, in another block), the refusal says
// nothing about the new holder's pane, and no alert is pinned on it.
func TestAnUnloggedAttemptIsNotPinnedOnTheNextLease(t *testing.T) {
	f := &fakeTerm{state: "idle", submit: true}
	e := fixture(t, f, "m1")
	var project []string
	e.Notify = func(_ Location, _, text string) error { project = append(project, text); return nil }
	rec, ok, err := e.agentOf("codex")
	if err != nil || !ok || rec.lease == nil {
		t.Fatalf("setup: agentOf codex: %v %v", ok, err)
	}
	refused := core.Attempt{At: e.Now(), Outcome: core.Outcome{Progress: core.Failed, Code: core.CodeDoorbellTooWide}}
	earlier := rec
	lease := *rec.lease
	lease.AcquiredAt = lease.AcquiredAt.Add(-time.Hour)
	earlier.lease = &lease
	e.checkUnsupervisedStuck(context.Background(), InjectRequest{Handle: "codex", Root: e.Paths.Root()}, refused, false, &earlier)
	if len(project) != 0 {
		t.Fatalf("desktop %q: an earlier lease's refusal was told for the handle's holder now", project)
	}
	e.checkUnsupervisedStuck(context.Background(), InjectRequest{Handle: "codex", Root: e.Paths.Root()}, refused, false, &rec)
	if len(project) != 1 {
		t.Fatalf("desktop %q: the holder's own unlogged refusal was not told", project)
	}
}

// A lead's watchdog reports a peer's doorbell that cannot ring on its first
// look after the refusal, with no StuckFor to wait out: no later attempt
// would come to count it.
func TestTheWatchdogReportsADoorbellThatCannotRing(t *testing.T) {
	e, term, orch, s, _ := stuckWorld(t, "", "idle", false)
	term.rows[block] = 24
	e.SelfBin = longSelfBin
	if o := inject(e); o.Progress != core.Failed || o.Code != core.CodeDoorbellTooWide {
		t.Fatalf("setup: inject %+v, want failed/%s", o, core.CodeDoorbellTooWide)
	}
	e.watchdog(context.Background(), orch, s)
	if len(term.writes) != 0 || len(term.detaches) != 0 || len(term.moves) != 0 {
		t.Fatalf("acted: %s", acted(term))
	}
	inbox := goalInbox(t, e)
	if len(inbox) != 1 || reported(t, e)[core.ReportUndelivered].IsZero() {
		t.Fatalf("orchestrator reports: %v, reported %v, want one %s", inbox, reported(t, e), core.ReportUndelivered)
	}
	e.watchdog(context.Background(), orch, s)
	if len(goalInbox(t, e)) != 1 {
		t.Fatalf("reported again: %v", goalInbox(t, e))
	}
}
