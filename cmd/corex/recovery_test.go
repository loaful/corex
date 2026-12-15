package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/loaful/corex/internal/app"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
)

func TestEpicPartialRecoveryHints(t *testing.T) {
	sess := "session:01a1eac4-f222-7d79-9291-9a8a86d39ec3"
	hint, next := epicOpenPartialRecovery(sess, "")
	if hint == "" || !strings.Contains(next, "corex epic close "+sess+" --asked") || !strings.Contains(next, "--force") {
		t.Errorf("epicOpen without op-id: hint=%q next=%q", hint, next)
	}
	hint, next = epicOpenPartialRecovery(sess, "op:1")
	if !strings.Contains(hint, "--op-id op:1") || !strings.Contains(next, "corex epic close "+sess+" --asked") {
		t.Errorf("epicOpen with op-id: hint=%q next=%q", hint, next)
	}
	hint, next = epicRevivePartialRecovery(sess, "")
	if hint == "" || !strings.Contains(next, "corex epic close "+sess+" --asked") || !strings.Contains(next, "--force") {
		t.Errorf("epicRevive without op-id: hint=%q next=%q", hint, next)
	}
	hint, next = epicRevivePartialRecovery(sess, "op:rev")
	if !strings.Contains(hint, "corex epic close "+sess) || next != "corex epic revive "+sess+" --op-id op:rev" {
		t.Errorf("epicRevive with op-id: hint=%q next=%q", hint, next)
	}
}

func TestCouncilRecoveryHintsAndSummary(t *testing.T) {
	// Unadopted seats suggest agent cleanup.
	seats := []app.SeatResult{
		{Harness: core.Codex, Action: "start", Handle: "codex-01", Block: "block:01a1eac4-f234-7985-8bef-2ea92c753261", Startup: core.StartupAdopted, Mailed: true},
		{Harness: core.Agy, Action: "start", Block: "block:01a1eac4-f234-7985-8bef-2ea92c753262", Startup: core.StartupTimeout},
		{Harness: core.Claude, Action: "start", Block: "block:01a1eac4-f234-7985-8bef-2ea92c753263", Startup: core.StartupTrust},
	}
	hint, next := councilRecoveryHints(seats)
	if !strings.Contains(hint, "block:01a1eac4-f234-7985-8bef-2ea92c753262") || !strings.Contains(hint, "block:01a1eac4-f234-7985-8bef-2ea92c753263") {
		t.Errorf("hint should list all unadopted blocks: %q", hint)
	}
	if next != "corex agent cleanup block:01a1eac4-f234-7985-8bef-2ea92c753262" {
		t.Errorf("next = %q", next)
	}

	// Adopted seat whose delivery failed suggests mail send.
	seats = []app.SeatResult{
		{Harness: core.Codex, Action: "start", Handle: "codex-01", Block: "block:1", Startup: core.StartupAdopted, Mailed: true},
		{Harness: core.Agy, Action: "start", Handle: "agy-02", Block: "block:2", Startup: core.StartupAdopted, Mailed: false, Error: "amq send failed"},
	}
	hint, next = councilRecoveryHints(seats)
	if hint == "" || !strings.Contains(next, "corex mail send --to agy-02") {
		t.Errorf("delivery failure hints: hint=%q next=%q", hint, next)
	}

	// summonCouncil dry-run returns seats and handles without error.
	res, err := summonCouncil(nil, app.Env{}, app.Location{}, app.SummonRequest{Council: true}, app.SummonResult{
		Action:  "council",
		DryRun:  true,
		Handles: []core.Handle{"codex-01"},
		Seats:   []app.SeatResult{{Harness: core.Codex, Action: "deliver", Handle: "codex-01"}},
	}, 0)
	if err != nil {
		t.Fatalf("dry-run summonCouncil: %v", err)
	}
	b, _ := json.Marshal(res.Data)
	if !strings.Contains(string(b), `"seats"`) || !strings.Contains(string(b), `"codex-01"`) {
		t.Errorf("dry-run data: %s", b)
	}

	// summonCouncil with multiple failed seats preserves full seats & handles and exits 7.
	res, err = summonCouncil(nil, app.Env{}, app.Location{}, app.SummonRequest{Council: true}, app.SummonResult{
		Action:  "council",
		DryRun:  true, // skips AwaitCouncil while still validating seat results
		Handles: []core.Handle{"codex-01", "agy-02"},
		Seats: []app.SeatResult{
			{Harness: core.Codex, Action: "start", Handle: "codex-01", Block: "block:1", Startup: core.StartupAdopted, Mailed: true},
			{Harness: core.Agy, Action: "start", Handle: "agy-02", Block: "block:2", Startup: core.StartupAdopted, Mailed: false, Error: "delivery failed"},
			{Harness: core.Claude, Action: "start", Block: "block:3", Startup: core.StartupTimeout},
		},
	}, 0)
	f, ok := fault.As(err)
	if !ok || f.Code != fault.SeatFailed || f.Exit() != 7 {
		t.Fatalf("summonCouncil error = %v (%+v), want SeatFailed exit 7", err, f)
	}
	if !strings.Contains(f.Message, "agy") || !strings.Contains(f.Message, "claude") {
		t.Errorf("message should summarize all failed seats: %q", f.Message)
	}
	if f.Hint == "" || f.NextAction != "corex agent cleanup block:3" {
		t.Errorf("hints: hint=%q next=%q", f.Hint, f.NextAction)
	}
	dataMap, _ := res.Data.(map[string]any)
	if dataMap["seats"] == nil || dataMap["handles"] == nil {
		t.Fatalf("partial seats/handles missing in data: %+v", dataMap)
	}
}

func TestConsultCloseAndAgentCleanupCLIUsage(t *testing.T) {
	isolate(t)
	stubTools(t)
	blk := "block:01a1eac4-f222-7d79-9291-9a8a86d39ec3"
	check(t, []want{
		{[]string{"consult", "close"}, 2, "usage"},
		{[]string{"consult", "close", blk, "--op-id", "op:1"}, 2, "usage"},
		{[]string{"consult", "close", blk, "--receipt", "a1b2c3d4"}, 2, "usage"},
		{[]string{"consult", "close", "--receipt", "a1b2c3d4", "--op-id", "op:1"}, 2, "usage"},
		{[]string{"consult", "close", "--receipt", "../bad"}, 2, "invalid_input"},
		{[]string{"agent", "cleanup"}, 2, "usage"},
		{[]string{"agent", "cleanup", "../bad"}, 2, "invalid_input"},
		{[]string{"agent", "cleanup", blk}, 5, "failed_precondition"},
	})
}
