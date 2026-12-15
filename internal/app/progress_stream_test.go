package app

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/out"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
)

func TestProgressOpenEpicForPhasesAndDryRun(t *testing.T) {
	e, _, loc, goal := openEpicWorld(t)
	dir := filepath.Dir(goal)
	adoptPane(t, e, "block:epic-1-1", "claude-03", implementerRole)

	var events []string
	e.Progress = func(msg string) { events = append(events, msg) }

	// --dry-run must emit zero progress lines.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := e.OpenEpic(ctx, loc, EpicRequest{Name: "dry-run-epic", Dir: dir, Goal: goal, DryRun: true}); err != nil {
		t.Fatalf("dry-run OpenEpic: %v", err)
	}
	if len(events) != 0 {
		t.Fatalf("dry-run emitted progress events: %v", events)
	}

	// Real OpenEpicFor with OpID (so acquireWorktree path executes) emits phases in order.
	res, err := e.OpenEpic(ctx, loc, EpicRequest{Name: "login revamp", Dir: dir, Goal: goal, OpID: "op-progress-1"})
	if err != nil {
		t.Fatalf("OpenEpic: %v", err)
	}
	if !res.Ready() {
		t.Fatalf("expected ready epic, got %+v", res)
	}

	wantOrder := []string{
		"allocating worktree",
		"creating Rex session",
		"linking epic",
		"waiting for epic",
		"adopted as claude-03",
	}
	pos := 0
	for _, ev := range events {
		if pos < len(wantOrder) && strings.Contains(ev, wantOrder[pos]) {
			pos++
		}
	}
	if pos != len(wantOrder) {
		t.Fatalf("phase order mismatch: matched %d/%d (%q) in events:\n%s",
			pos, len(wantOrder), wantOrder[pos], strings.Join(events, "\n"))
	}
	if got := countSubstring(events, "waiting for "); got != 1 {
		t.Fatalf("expected exactly 1 wait-start event, got %d:\n%s", got, strings.Join(events, "\n"))
	}
	if got := countSubstring(events, "adopted as claude-03"); got != 1 {
		t.Fatalf("expected exactly 1 adopted event, got %d:\n%s", got, strings.Join(events, "\n"))
	}
}

func TestProgressOpenConsultAndDryRun(t *testing.T) {
	e, _, _, personal := consultWorld(t)
	var events []string
	e.Progress = func(msg string) { events = append(events, msg) }

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// --dry-run emits zero progress events.
	if _, err := e.OpenConsult(ctx, personal, ConsultRequest{Name: "arch", Asked: "check design", DryRun: true}); err != nil {
		t.Fatalf("dry-run OpenConsult: %v", err)
	}
	if len(events) != 0 {
		t.Fatalf("dry-run OpenConsult emitted progress: %v", events)
	}

	// Real OpenConsult emits opening tab progress.
	if _, err := e.OpenConsult(ctx, personal, ConsultRequest{Name: "arch", Asked: "check design"}); err != nil {
		t.Fatalf("OpenConsult: %v", err)
	}
	if !containsSubstring(events, "opening consult tab") {
		t.Fatalf("expected opening consult tab progress, got %v", events)
	}
}

func TestProgressAwaitStartupGraceWindowAndHeartbeats(t *testing.T) {
	// Verify grace window suppresses heartbeats when wait completes in < 2s.
	t.Run("grace_window_suppresses_heartbeats", func(t *testing.T) {
		t.Parallel()
		term := &fakeTerm{state: "busy"}
		e := fixture(t, term)
		e.progressTiming = progressTiming{
			awaitPoll:        15 * time.Millisecond,
			startupHeartbeat: 25 * time.Millisecond,
			heartbeatGrace:   2 * time.Second,
		}
		if err := unplant(e.Store, "codex"); err != nil {
			t.Fatal(err)
		}
		var events []string
		e.Progress = func(msg string) { events = append(events, msg) }

		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
		defer cancel()
		st, err := e.AwaitStartup(ctx, block, core.Claude)
		if err != nil || st.Status != core.StartupTimeout {
			t.Fatalf("AwaitStartup = %+v, %v; want timeout", st, err)
		}
		if !containsSubstring(events, "waiting for claude in "+block) {
			t.Fatalf("missing wait-start event: %v", events)
		}
		if containsSubstring(events, "still waiting") {
			t.Fatalf("grace window failed to suppress heartbeat: %v", events)
		}
	})

	// Verify state transitions and throttled heartbeats after the grace window.
	t.Run("state_transition_and_heartbeats", func(t *testing.T) {
		t.Parallel()
		term := &fakeTerm{states: map[string]rex.Status{block: {State: "working", App: "claude-code"}}}
		e := fixture(t, term)
		e.progressTiming = progressTiming{
			awaitPoll:        15 * time.Millisecond,
			startupHeartbeat: 35 * time.Millisecond,
			heartbeatGrace:   20 * time.Millisecond,
		}
		if err := unplant(e.Store, "codex"); err != nil {
			t.Fatal(err)
		}
		var events []string
		e.Progress = func(msg string) { events = append(events, msg) }

		ctx, cancel := context.WithTimeout(context.Background(), 160*time.Millisecond)
		defer cancel()
		st, err := e.AwaitStartup(ctx, block, core.Claude)
		if err != nil || st.Status != core.StartupTimeout {
			t.Fatalf("AwaitStartup = %+v, %v; want timeout", st, err)
		}
		if !containsSubstring(events, "waiting for claude in "+block) {
			t.Fatalf("missing wait-start event: %v", events)
		}
		if !containsSubstring(events, "running (waiting for adoption...)") {
			t.Fatalf("missing activity transition event: %v", events)
		}
		if !containsSubstring(events, "still waiting for claude in "+block) {
			t.Fatalf("missing heartbeat event: %v", events)
		}
		if !containsSubstring(events, "startup timed out") {
			t.Fatalf("missing timeout event: %v", events)
		}
	})
}

func TestProgressAwaitCouncilConcurrent(t *testing.T) {
	e, term, loc := summonWorld(t)
	e.LookPath = installedOnly(core.Codex, core.Agy, core.Claude)
	res := summon(t, e, loc, "reviewer", councilOf(func(r *SummonRequest) { r.Asked = "council review" }))
	if len(term.launches) != 3 {
		t.Fatalf("launches %d", len(term.launches))
	}
	for i, k := range []core.Kind{core.Codex, core.Agy, core.Claude} {
		adoptLaunch(t, e, term, term.launches[i], k, fmt.Sprintf("seat-%d", i))
	}

	// Deliberately use an unsynchronized slice + out.Printer.ProgressReporter to
	// verify AwaitCouncil serializes concurrent callbacks with zero races and
	// no interleaved stderr lines.
	var events []string
	var stderr bytes.Buffer
	reporter := out.Printer{Streams: out.Streams{Stderr: &stderr}, Mode: out.Human}.ProgressReporter()
	e.Progress = func(msg string) {
		events = append(events, msg)
		reporter(msg)
	}

	if err := e.AwaitCouncil(context.Background(), loc, SummonRequest{Kind: "review_request", Subject: "look at #42"}, &res, 2*time.Second); err != nil {
		t.Fatalf("AwaitCouncil: %v", err)
	}
	if len(events) != 6 {
		t.Fatalf("expected exactly 6 events (1 start + 1 end per seat), got %d:\n%s", len(events), strings.Join(events, "\n"))
	}
	for _, k := range []core.Kind{core.Codex, core.Agy, core.Claude} {
		startPrefix := fmt.Sprintf("waiting for council seat %s (", k)
		if got := countSubstring(events, startPrefix); got != 1 {
			t.Errorf("expected 1 start event for seat %s, got %d in %v", k, got, events)
		}
		endCount := 0
		seatPrefix := fmt.Sprintf("council seat %s (", k)
		for _, ev := range events {
			if strings.HasPrefix(ev, seatPrefix) && strings.Contains(ev, "adopted as ") {
				endCount++
			}
		}
		if endCount != 1 {
			t.Errorf("expected 1 end event for seat %s, got %d in %v", k, endCount, events)
		}
	}
	lines := strings.Split(strings.TrimRight(stderr.String(), "\n"), "\n")
	if len(lines) != len(events) {
		t.Fatalf("stderr lines (%d) != events (%d):\n%s", len(lines), len(events), stderr.String())
	}
	for i, line := range lines {
		if !strings.HasPrefix(line, "corex: ") {
			t.Errorf("line %d missing prefix (possible interleave): %q", i, line)
		}
	}
}

func TestProgressAwaitRevivedPerAgent(t *testing.T) {
	term := &fakeTerm{state: "idle"}
	e := fixture(t, term)
	put(t, e,
		seed{Handle: "pi-01", Kind: core.Pi, Role: implementerRole, BlockID: "block:r1", SessionID: "session:epic", AdoptedAt: time.Now()},
		seed{Handle: "pi-02", Kind: core.Pi, Role: "reviewer", BlockID: "block:r2", SessionID: "session:epic", AdoptedAt: time.Now()},
	)
	var events []string
	e.Progress = func(msg string) { events = append(events, msg) }

	agents := []ReviveAgent{
		{Handle: "pi-01", Block: "block:r1", Kind: core.Pi, Action: ReviveResumedInPlace},
		{Handle: "pi-02", Block: "block:r2", Kind: core.Pi, Action: ReviveRespawned},
		{Handle: "pi-03", Block: "block:r3", Kind: core.Pi, Action: ReviveRefused},
	}
	e.awaitRevived(context.Background(), 2*time.Second, agents)

	if agents[0].Status != ReviveReady || agents[1].Status != ReviveReady {
		t.Fatalf("unexpected statuses: %+v", agents)
	}
	if len(events) != 4 {
		t.Fatalf("expected exactly 4 events (1 start + 1 end per revived agent), got %d:\n%s", len(events), strings.Join(events, "\n"))
	}
	for _, want := range []string{
		"waiting for revived agent pi-01 (block:r1) to be adopted...",
		"revived agent pi-01 (block:r1) adopted as pi-01",
		"waiting for revived agent pi-02 (block:r2) to be adopted...",
		"revived agent pi-02 (block:r2) adopted as pi-02",
	} {
		if got := countSubstring(events, want); got != 1 {
			t.Errorf("expected 1 occurrence of %q, got %d in events: %v", want, got, events)
		}
	}
	if containsSubstring(events, "pi-03") {
		t.Errorf("skipped agent pi-03 should not emit progress: %v", events)
	}
}

func TestProgressReadHubInboxHeartbeatsAndGrace(t *testing.T) {
	e, hub := inboxWorld(t)
	ctx := context.Background()
	user := func(string) string { return "" }

	// Non-waiting read emits zero progress.
	var noWaitEvents []string
	e.Progress = func(msg string) { noWaitEvents = append(noWaitEvents, msg) }
	if _, err := e.ReadHubInbox(ctx, user, HubInboxRequest{Hub: hub, Since: 3}); err != nil {
		t.Fatal(err)
	}
	if len(noWaitEvents) != 0 {
		t.Fatalf("non-waiting ReadHubInbox emitted progress: %v", noWaitEvents)
	}

	// Short wait within 2s grace window emits wait-start and completion, but zero heartbeats.
	t.Run("grace_window", func(t *testing.T) {
		t.Parallel()
		e, hub := inboxWorld(t)
		e.progressTiming = progressTiming{
			hubInboxPoll:      15 * time.Millisecond,
			hubInboxHeartbeat: 25 * time.Millisecond,
			heartbeatGrace:    2 * time.Second,
		}

		var events []string
		e.Progress = func(msg string) { events = append(events, msg) }
		if _, err := e.ReadHubInbox(ctx, user, HubInboxRequest{Hub: hub, Since: 3, Wait: 100 * time.Millisecond}); err != nil {
			t.Fatal(err)
		}
		if !containsSubstring(events, "waiting for hub inbox messages") {
			t.Fatalf("missing wait-start event: %v", events)
		}
		if containsSubstring(events, "still waiting") {
			t.Fatalf("grace window failed to suppress heartbeat: %v", events)
		}
		if !containsSubstring(events, "wait ended with no new messages") {
			t.Fatalf("missing wait-ended event: %v", events)
		}
	})

	// Longer wait past grace window emits throttled heartbeats and message arrival.
	t.Run("heartbeats_and_arrival", func(t *testing.T) {
		t.Parallel()
		e, hub := inboxWorld(t)
		e.progressTiming = progressTiming{
			hubInboxPoll:      15 * time.Millisecond,
			hubInboxHeartbeat: 35 * time.Millisecond,
			heartbeatGrace:    20 * time.Millisecond,
		}

		var events []string
		e.Progress = func(msg string) { events = append(events, msg) }
		go func() {
			time.Sleep(110 * time.Millisecond)
			_, _, _ = e.Store.AppendHubInbox(ctx, hub, store.HubInboxEntry{
				Epic: "session:a", Kind: store.InboxAttention, By: "claude-01", DedupeKey: "progress-hb-1",
			}, time.Now())
		}()
		p, err := e.ReadHubInbox(ctx, user, HubInboxRequest{Hub: hub, Since: 3, Wait: 2 * time.Second})
		if err != nil || len(p.Items) != 1 {
			t.Fatalf("ReadHubInbox = %+v, %v", p, err)
		}
		if !containsSubstring(events, "waiting for hub inbox messages") {
			t.Fatalf("missing wait-start event: %v", events)
		}
		if !containsSubstring(events, "still waiting for hub inbox messages") {
			t.Fatalf("missing heartbeat event: %v", events)
		}
		if !containsSubstring(events, "received 1 message(s)") {
			t.Fatalf("missing received event: %v", events)
		}
	})
}

func containsSubstring(items []string, sub string) bool {
	return countSubstring(items, sub) > 0
}

func countSubstring(items []string, sub string) int {
	n := 0
	for _, s := range items {
		if strings.Contains(s, sub) {
			n++
		}
	}
	return n
}
