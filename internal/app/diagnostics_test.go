package app

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/hub"
	"github.com/loaful/corex/internal/store"
)

func TestAdoptionRejectionsEmitDiagnostics(t *testing.T) {
	t.Run("claude_pid_mismatch", func(t *testing.T) {
		term := &fakeTerm{
			state:    "idle",
			fgPID:    4242,
			windows:  map[string]string{"block:pid-mismatch": "win:1"},
			sessions: map[string]string{"win:1": "session:pid-mismatch"},
		}
		e := realAmqEnv(t, term)
		_, err := e.probeAdoption(context.Background(), Location{Block: "block:pid-mismatch"}, core.Claude, HookInput{
			SessionID: "conv-1",
			AgentPID:  9999,
		})
		if err == nil {
			t.Fatal("expected PID mismatch error, got nil")
		}
		if !AlreadyLoggedDiagnostic(err) {
			t.Fatalf("expected AlreadyLoggedDiagnostic(err) = true, got false for %v", err)
		}
		recs, total, _, rerr := e.Store.ReadDiagnostics(store.DiagnosticFilter{
			SessionID: "session:pid-mismatch",
			Source:    store.SourceHook,
		})
		if rerr != nil || total != 1 || len(recs) != 1 {
			t.Fatalf("ReadDiagnostics(session=session:pid-mismatch, source=hook): recs=%+v total=%d err=%v", recs, total, rerr)
		}
		if recs[0].Code != "claude_pid_mismatch" || recs[0].BlockID != "block:pid-mismatch" || recs[0].SessionID != "session:pid-mismatch" || recs[0].Severity != store.SeverityError {
			t.Fatalf("unexpected diagnostic record: %+v", recs[0])
		}
		if recs[0].Remediation == "" {
			t.Fatalf("expected non-empty remediation: %+v", recs[0])
		}
	})

	t.Run("codex_ancestry_mismatch", func(t *testing.T) {
		term := &fakeTerm{
			state:    "idle",
			fgPID:    5151,
			windows:  map[string]string{"block:codex-daemon": "win:2"},
			sessions: map[string]string{"win:2": "session:codex-daemon"},
		}
		e := realAmqEnv(t, term)
		e.Ancestors = func() ([]proc, error) {
			return []proc{{PID: 7001, Name: "codex"}, {PID: 1, Name: "init"}}, nil
		}
		_, err := e.probeAdoption(context.Background(), Location{Block: "block:codex-daemon"}, core.Codex, HookInput{
			SessionID: "conv-2",
		})
		if err == nil {
			t.Fatal("expected ancestry mismatch error, got nil")
		}
		if !AlreadyLoggedDiagnostic(err) {
			t.Fatalf("expected AlreadyLoggedDiagnostic(err) = true, got false for %v", err)
		}
		recs, total, _, rerr := e.Store.ReadDiagnostics(store.DiagnosticFilter{
			SessionID: "session:codex-daemon",
			Source:    store.SourceHook,
		})
		if rerr != nil || total != 1 || len(recs) != 1 {
			t.Fatalf("ReadDiagnostics(session=session:codex-daemon, source=hook): recs=%+v total=%d err=%v", recs, total, rerr)
		}
		if recs[0].Code != "ancestry_mismatch" || recs[0].BlockID != "block:codex-daemon" || recs[0].SessionID != "session:codex-daemon" || recs[0].Severity != store.SeverityError {
			t.Fatalf("unexpected diagnostic record: %+v", recs[0])
		}
		if !strings.Contains(recs[0].Remediation, "--no-daemon") {
			t.Fatalf("expected remediation mentioning --no-daemon, got %q", recs[0].Remediation)
		}
	})
}

func TestHubAdmissionRefusalEmitsDiagnostic(t *testing.T) {
	e := agentEnv(t, time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC))
	hr := &HubRefusal{
		Reason:    "epic_session_no_personal",
		Notice:    "Open a dedicated Hub window instead of this Epic session.",
		SessionID: "session:refused",
	}
	got, ok := e.refusedHub(hr, "block:refused")
	if !ok || got != hr {
		t.Fatalf("refusedHub returned (%v, %v), want (%v, true)", got, ok, hr)
	}
	recs, total, _, err := e.Store.ReadDiagnostics(store.DiagnosticFilter{
		SessionID: "session:refused",
		Source:    store.SourceHub,
	})
	if err != nil || total != 1 || len(recs) != 1 {
		t.Fatalf("ReadDiagnostics(session=session:refused, source=hub): recs=%+v total=%d err=%v", recs, total, err)
	}
	if recs[0].Code != "hub_admission_refused" || recs[0].BlockID != "block:refused" || recs[0].SessionID != "session:refused" || recs[0].Remediation != hr.Notice {
		t.Fatalf("unexpected hub refusal record: %+v", recs[0])
	}
}

func TestWatcherGiveUpRecordsHubInboxAndCriticalDiagnostic(t *testing.T) {
	oldEvery := watchEvery
	watchEvery = 5 * time.Millisecond
	t.Cleanup(func() { watchEvery = oldEvery })

	hubDir := t.TempDir()
	term := &fakeTerm{
		state:   "idle",
		fgPID:   os.Getpid(),
		windows: map[string]string{},
		listErr: errors.New("rex socket disconnected"),
	}
	e := realAmqEnv(t, term)
	p := epicPolicy("session:s", fakeServer, "", "claude-90", e.Now())
	p.LeadHandle = "codex-01"
	if err := e.Store.PutSessionPolicy(p); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.PutEpicLifecycle(store.EpicLifecycle{
		SessionID: "session:s",
		Server:    fakeServer,
		Hub:       core.NewHubKey(fakeServer, hubDir),
		State:     store.EpicOpened,
	}); err != nil {
		t.Fatal(err)
	}
	add(t, e, seed{
		Handle:    "codex-01",
		Kind:      core.Codex,
		Role:      implementerRole,
		BlockID:   "block:lead",
		Server:    fakeServer,
		SessionID: "session:s",
		AgentPID:  os.Getpid(),
		AdoptedAt: e.Now(),
	})

	key := core.SessionKey{Server: fakeServer, SessionID: "session:s"}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	err := e.WatchSession(ctx, key)
	if err == nil || !strings.Contains(err.Error(), "rex socket disconnected") {
		t.Fatalf("WatchSession returned %v, want rex socket disconnected error after %d failures", err, watchGiveUp)
	}

	// Verify critical diagnostic record.
	recs, total, _, derr := e.Store.ReadDiagnostics(store.DiagnosticFilter{
		Source:   store.SourceWatcher,
		Severity: store.SeverityCritical,
	})
	if derr != nil || total != 1 || len(recs) != 1 {
		t.Fatalf("watcher critical diagnostics: recs=%+v total=%d err=%v", recs, total, derr)
	}
	if recs[0].Code != attentionWatcherStopped || recs[0].SessionID != "session:s" || recs[0].Handle != "codex-01" {
		t.Fatalf("unexpected watcher diagnostic: %+v", recs[0])
	}

	// Verify deduplicated Hub inbox attention entry.
	entries, herr := e.Store.HubInbox(hubDir)
	if herr != nil {
		t.Fatalf("HubInbox: %v", herr)
	}
	var stopped []store.HubInboxEntry
	for _, x := range entries {
		if x.Kind == store.InboxAttention && x.Subject == attentionWatcherStopped {
			stopped = append(stopped, x)
		}
	}
	if len(stopped) != 1 {
		t.Fatalf("got %d watcher_stopped Hub inbox entries, want 1: %+v", len(stopped), entries)
	}

	// Calling noteWatcherStopped again for the same lead incarnation deduplicates.
	lead := recordOf(t, e, "codex-01")
	e.noteWatcherStopped(context.Background(), key, []agent{lead}, errors.New("still down"))
	entries2, herr := e.Store.HubInbox(hubDir)
	if herr != nil {
		t.Fatalf("HubInbox second read: %v", herr)
	}
	var stopped2 int
	for _, x := range entries2 {
		if x.Kind == store.InboxAttention && x.Subject == attentionWatcherStopped {
			stopped2++
		}
	}
	if stopped2 != 1 {
		t.Fatalf("expected deduplicated 1 watcher_stopped entry, got %d", stopped2)
	}
}

func TestNotifyDesktopRouterCrossPlatform(t *testing.T) {
	oldOS, oldCmd := desktopOS, desktopCommand
	t.Cleanup(func() {
		desktopOS = oldOS
		desktopCommand = oldCmd
	})

	t.Run("COREX_NO_DESKTOP", func(t *testing.T) {
		t.Setenv("COREX_NO_DESKTOP", "1")
		if err := notifyDesktop("corex", "hello"); !errors.Is(err, errDesktopDisabled) {
			t.Fatalf("got %v, want errDesktopDisabled", err)
		}
	})

	t.Run("darwin_osascript", func(t *testing.T) {
		t.Setenv("COREX_NO_DESKTOP", "")
		desktopOS = "darwin"
		var gotName string
		var gotArgs []string
		desktopCommand = func(name string, arg ...string) *exec.Cmd {
			gotName = name
			gotArgs = append([]string(nil), arg...)
			return exec.Command("true")
		}
		if err := notifyDesktop("corex", "alert text"); err != nil {
			t.Fatalf("darwin notifyDesktop failed: %v", err)
		}
		if gotName != "osascript" || len(gotArgs) != 2 || gotArgs[0] != "-e" || !strings.Contains(gotArgs[1], "alert text") {
			t.Fatalf("unexpected osascript call: %s %v", gotName, gotArgs)
		}
	})

	t.Run("linux_notify_send", func(t *testing.T) {
		t.Setenv("COREX_NO_DESKTOP", "")
		desktopOS = "linux"
		var gotName string
		var gotArgs []string
		desktopCommand = func(name string, arg ...string) *exec.Cmd {
			gotName = name
			gotArgs = append([]string(nil), arg...)
			return exec.Command("true")
		}
		if err := notifyDesktop("corex", "linux alert"); err != nil {
			t.Fatalf("linux notifyDesktop failed: %v", err)
		}
		if gotName != "notify-send" || len(gotArgs) != 2 || gotArgs[0] != "corex" || gotArgs[1] != "linux alert" {
			t.Fatalf("unexpected notify-send call: %s %v", gotName, gotArgs)
		}
	})

	t.Run("linux_notifier_error", func(t *testing.T) {
		t.Setenv("COREX_NO_DESKTOP", "")
		desktopOS = "linux"
		desktopCommand = func(name string, arg ...string) *exec.Cmd {
			return exec.Command("sh", "-c", "echo 'no display' >&2; exit 1")
		}
		err := notifyDesktop("corex", "headless alert")
		if err == nil || !strings.Contains(err.Error(), "notify-send") || !strings.Contains(err.Error(), "no display") {
			t.Fatalf("expected wrapped notify-send error with output, got %v", err)
		}
	})

	t.Run("unsupported_os", func(t *testing.T) {
		t.Setenv("COREX_NO_DESKTOP", "")
		desktopOS = "plan9"
		err := notifyDesktop("corex", "hello")
		if err == nil || !strings.Contains(err.Error(), "unsupported on plan9") {
			t.Fatalf("expected unsupported OS error, got %v", err)
		}
	})
}

func TestEscalationsPersistToDiagnosticsAndHubInbox(t *testing.T) {
	t.Setenv("COREX_NO_DESKTOP", "1")
	hubDir := t.TempDir()
	now := time.Date(2026, 12, 14, 16, 0, 0, 0, time.UTC)

	e := agentEnv(t, now)
	e.Notify = nil // exercise real desktopFor -> COREX_NO_DESKTOP fallback
	p := epicPolicy("session:esc", fakeServer, "", "claude-90", now)
	if err := e.Store.PutSessionPolicy(p); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.PutEpicLifecycle(store.EpicLifecycle{
		SessionID: "session:esc",
		Server:    fakeServer,
		Hub:       core.NewHubKey(fakeServer, hubDir),
		State:     store.EpicOpened,
	}); err != nil {
		t.Fatal(err)
	}

	rec := agent{
		Handle:    "codex-01",
		Kind:      core.Codex,
		Role:      implementerRole,
		Server:    fakeServer,
		SessionID: "session:esc",
		BlockID:   "block:esc1",
	}

	// Simulate escalations from watchdog, health, and blocked.
	e.escalateAlert(context.Background(), alertContext{
		Source:    store.SourceWatchdog,
		Code:      "delivery_stuck",
		Rec:       rec,
		DedupeKey: "ep1:delivery_stuck",
	}, "corex", "codex-01: mail stuck")

	e.escalateAlert(context.Background(), alertContext{
		Source:    store.SourceBlocked,
		Code:      "agent_blocked",
		Rec:       rec,
		DedupeKey: "ep2:agent_blocked",
	}, "corex", "codex-01: waiting for permission")

	// Verify both alerts AND desktop_notify_failed records are in diagnostics.jsonl with session metadata.
	recs, _, _, err := e.Store.ReadDiagnostics(store.DiagnosticFilter{
		SessionID: "session:esc",
		Source:    store.SourceAlert,
	})
	if err != nil {
		t.Fatalf("ReadDiagnostics: %v", err)
	}
	codes := map[string]int{}
	for _, r := range recs {
		codes[r.Code]++
	}
	if codes["delivery_stuck"] != 1 || codes["agent_blocked"] != 1 || codes["desktop_notify_failed"] != 2 {
		t.Fatalf("unexpected alert diagnostic codes: %+v (recs=%+v)", codes, recs)
	}

	// Verify Hub inbox received both attention entries.
	entries, err := e.Store.HubInbox(hubDir)
	if err != nil {
		t.Fatalf("HubInbox: %v", err)
	}
	subjects := map[string]int{}
	for _, x := range entries {
		if x.Kind == store.InboxAttention {
			subjects[x.Subject]++
		}
	}
	if subjects["delivery_stuck"] != 1 || subjects["agent_blocked"] != 1 {
		t.Fatalf("expected delivery_stuck and agent_blocked in Hub inbox, got %+v", entries)
	}
}

func TestEscalationDoesNotFallBackToDefaultHub(t *testing.T) {
	t.Setenv("COREX_NO_DESKTOP", "1")
	xdg := t.TempDir()
	hubA := t.TempDir()
	hubB := t.TempDir()

	setupTwoHubs := func(t *testing.T) (Env, string, string) {
		t.Helper()
		term := &fakeTerm{state: "idle", fgPID: os.Getpid(), windows: map[string]string{}}
		e := realAmqEnv(t, term)
		e.Notify = nil
		e.Getenv = func(k string) string {
			if k == "XDG_CONFIG_HOME" {
				return xdg
			}
			return ""
		}
		if _, err := hub.Add(e.Getenv, hubA, false); err != nil {
			t.Fatalf("hub.Add(hubA): %v", err)
		}
		if _, err := hub.Add(e.Getenv, hubB, false); err != nil {
			t.Fatalf("hub.Add(hubB): %v", err)
		}
		canonA, err := hub.Canonical(hubA)
		if err != nil {
			t.Fatalf("hub.Canonical(hubA): %v", err)
		}
		canonB, err := hub.Canonical(hubB)
		if err != nil {
			t.Fatalf("hub.Canonical(hubB): %v", err)
		}
		// Register a live personal agent in hubA (the first/default Hub) to
		// prove alerts for unassociated or unreadable sessions never ring it.
		if err := e.Store.PutSessionPolicy(store.SessionPolicy{
			Kind:      store.PolicyHub,
			SessionID: "session:hub-a",
			Server:    fakeServer,
			HubKey:    core.NewHubKey(fakeServer, canonA),
			CreatedBy: "claude-a",
			CreatedAt: e.Now(),
		}); err != nil {
			t.Fatal(err)
		}
		add(t, e, seed{
			Handle:    "claude-a",
			Kind:      core.Claude,
			Role:      core.PersonalRole,
			BlockID:   "block:hub-a",
			Server:    fakeServer,
			SessionID: "session:hub-a",
			AgentPID:  os.Getpid(),
			AdoptedAt: e.Now(),
		})
		return e, canonA, canonB
	}

	t.Run("unassociated_session_keeps_local_diagnostic_only", func(t *testing.T) {
		e, canonA, canonB := setupTwoHubs(t)
		rec := agent{
			Handle:    "codex-01",
			Kind:      core.Codex,
			Role:      implementerRole,
			Server:    fakeServer,
			SessionID: "session:no-hub",
			BlockID:   "block:no-hub",
		}
		e.escalateAlert(context.Background(), alertContext{
			Source:    store.SourceWatchdog,
			Code:      "delivery_stuck",
			Rec:       rec,
			DedupeKey: "ep:no-hub",
		}, "corex", "codex-01: mail stuck")

		// Local diagnostic must be persisted.
		recs, _, _, err := e.Store.ReadDiagnostics(store.DiagnosticFilter{
			SessionID: "session:no-hub",
			Source:    store.SourceAlert,
		})
		if err != nil {
			t.Fatalf("ReadDiagnostics: %v", err)
		}
		foundAlert := false
		for _, r := range recs {
			if r.Code == "delivery_stuck" {
				foundAlert = true
			}
		}
		if !foundAlert {
			t.Fatalf("expected local delivery_stuck diagnostic, got %+v", recs)
		}

		// Neither Hub inbox should receive any entry.
		for name, dir := range map[string]string{"hubA": canonA, "hubB": canonB} {
			entries, err := e.Store.HubInbox(dir)
			if err != nil {
				t.Fatalf("HubInbox(%s): %v", name, err)
			}
			if len(entries) != 0 {
				t.Fatalf("expected 0 inbox entries in %s for unassociated session, got %+v", name, entries)
			}
		}
		// hubA's personal agent must not have been rung.
		if inbox := unreadMail(t, e, "claude-a"); len(inbox) != 0 {
			t.Fatalf("expected hubA personal agent not to be rung, got %d mail(s)", len(inbox))
		}
	})

	t.Run("ownership_read_error_keeps_local_diagnostic_only", func(t *testing.T) {
		e, canonA, canonB := setupTwoHubs(t)
		// Corrupt the lifecycle.json for session:corrupt so epicHub returns a read/parse error.
		lifecyclePath := filepath.Join(e.Paths.SessionDir("session:corrupt"), "lifecycle.json")
		if err := os.MkdirAll(filepath.Dir(lifecyclePath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(lifecyclePath, []byte("{corrupt json"), 0o600); err != nil {
			t.Fatal(err)
		}

		rec := agent{
			Handle:    "codex-02",
			Kind:      core.Codex,
			Role:      implementerRole,
			Server:    fakeServer,
			SessionID: "session:corrupt",
			BlockID:   "block:corrupt",
		}
		e.escalateAlert(context.Background(), alertContext{
			Source:    store.SourceBlocked,
			Code:      "agent_blocked",
			Rec:       rec,
			DedupeKey: "ep:corrupt",
		}, "corex", "codex-02: waiting for permission")

		// Local diagnostic must be persisted.
		recs, _, _, err := e.Store.ReadDiagnostics(store.DiagnosticFilter{
			SessionID: "session:corrupt",
			Source:    store.SourceAlert,
		})
		if err != nil {
			t.Fatalf("ReadDiagnostics: %v", err)
		}
		foundAlert := false
		for _, r := range recs {
			if r.Code == "agent_blocked" {
				foundAlert = true
			}
		}
		if !foundAlert {
			t.Fatalf("expected local agent_blocked diagnostic, got %+v", recs)
		}

		// Neither Hub inbox should receive any entry.
		for name, dir := range map[string]string{"hubA": canonA, "hubB": canonB} {
			entries, err := e.Store.HubInbox(dir)
			if err != nil {
				t.Fatalf("HubInbox(%s): %v", name, err)
			}
			if len(entries) != 0 {
				t.Fatalf("expected 0 inbox entries in %s on ownership read error, got %+v", name, entries)
			}
		}
		// hubA's personal agent must not have been rung.
		if inbox := unreadMail(t, e, "claude-a"); len(inbox) != 0 {
			t.Fatalf("expected hubA personal agent not to be rung on read error, got %d mail(s)", len(inbox))
		}
	})

	t.Run("associated_second_hub_writes_only_to_its_own_inbox", func(t *testing.T) {
		e, canonA, canonB := setupTwoHubs(t)
		if err := e.Store.PutEpicLifecycle(store.EpicLifecycle{
			SessionID: "session:hub-b-epic",
			Server:    fakeServer,
			Hub:       core.NewHubKey(fakeServer, canonB),
			State:     store.EpicOpened,
		}); err != nil {
			t.Fatal(err)
		}
		rec := agent{
			Handle:    "codex-03",
			Kind:      core.Codex,
			Role:      implementerRole,
			Server:    fakeServer,
			SessionID: "session:hub-b-epic",
			BlockID:   "block:hub-b",
		}
		e.escalateAlert(context.Background(), alertContext{
			Source:    store.SourceWatchdog,
			Code:      "delivery_stuck",
			Rec:       rec,
			DedupeKey: "ep:hub-b",
		}, "corex", "codex-03: mail stuck")

		entriesA, err := e.Store.HubInbox(canonA)
		if err != nil {
			t.Fatalf("HubInbox(hubA): %v", err)
		}
		if len(entriesA) != 0 {
			t.Fatalf("expected 0 entries in hubA, got %+v", entriesA)
		}
		entriesB, err := e.Store.HubInbox(canonB)
		if err != nil {
			t.Fatalf("HubInbox(hubB): %v", err)
		}
		if len(entriesB) != 1 || entriesB[0].Subject != "delivery_stuck" {
			t.Fatalf("expected 1 delivery_stuck entry in hubB, got %+v", entriesB)
		}
		if inbox := unreadMail(t, e, "claude-a"); len(inbox) != 0 {
			t.Fatalf("expected hubA personal agent not to be rung for hubB epic, got %d mail(s)", len(inbox))
		}
	})
}

func TestExistingLogsAlsoEmitDiagnostics(t *testing.T) {
	now := time.Date(2026, 12, 14, 17, 0, 0, 0, time.UTC)
	e := agentEnv(t, now)
	orch := agent{Handle: "claude-01", SessionID: "session:logs", BlockID: "block:orch"}
	rec := agent{Handle: "codex-01", SessionID: "session:logs", BlockID: "block:worker"}

	e.wdLog(orch, rec, "error", "ep-1", "watchdog sample error")
	e.blockedLog(orch, rec, "permission prompt", now.Add(-2*time.Minute), []string{"Allow bash?"})
	e.summonLog(orch, SummonRequest{Target: "reviewer", Kind: string(core.Codex)}, SummonResult{Action: "delivered", Block: "block:worker"})

	for _, rel := range []string{"watchdog.log", "blocked.log", "summon.log", "diagnostics.jsonl"} {
		p := filepath.Join(e.Paths.Logs(), rel)
		b, err := os.ReadFile(p)
		if err != nil || len(b) == 0 {
			t.Fatalf("expected non-empty %s: err=%v len=%d", rel, err, len(b))
		}
	}

	recs, total, _, err := e.Store.ReadDiagnostics(store.DiagnosticFilter{SessionID: "session:logs"})
	if err != nil || total != 3 {
		t.Fatalf("ReadDiagnostics: total=%d err=%v recs=%+v", total, err, recs)
	}
	sources := map[string]bool{}
	for _, r := range recs {
		sources[r.Source] = true
	}
	for _, want := range []string{store.SourceWatchdog, store.SourceBlocked, store.SourceSummon} {
		if !sources[want] {
			t.Errorf("missing diagnostic record for source %q in %+v", want, recs)
		}
	}
}

func TestDiagnosticWriteFailureIsBestEffort(t *testing.T) {
	now := time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC)
	e := agentEnv(t, now)
	// Place a regular file at Paths.Logs() so MkdirAll fails on every diagnostic write.
	if err := os.WriteFile(e.Paths.Logs(), []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	// None of these should panic or fail.
	e.emitDiagnostic(store.DiagnosticRecord{
		Severity: store.SeverityError,
		Source:   store.SourceHook,
		Code:     "test_best_effort",
		Message:  "disk full simulation",
	})
	orch := agent{Handle: "claude-01", SessionID: "session:x", BlockID: "block:o"}
	rec := agent{Handle: "codex-01", SessionID: "session:x", BlockID: "block:w"}
	e.wdLog(orch, rec, "error", "ep-1", "detail")
	e.blockedLog(orch, rec, "waiting", now, []string{"line"})
	e.summonLog(orch, SummonRequest{Target: "reviewer", Kind: string(core.Codex)}, SummonResult{Action: "delivered"})
}

func TestRunDoctorDetectsDeadWatcherAdoptionErrorAndAlert(t *testing.T) {
	now := time.Date(2026, 12, 14, 19, 0, 0, 0, time.UTC)
	term := &fakeTerm{
		state:    "idle",
		fgPID:    4242,
		windows:  map[string]string{"block:bad-pane": "win:doc"},
		sessions: map[string]string{"win:doc": "session:doc"},
	}
	e := realAmqEnv(t, term)
	e.Now = func() time.Time { return now }
	p := epicPolicy("session:doc", fakeServer, "", "claude-90", now)
	p.LeadHandle = "codex-01"
	if err := e.Store.PutSessionPolicy(p); err != nil {
		t.Fatal(err)
	}
	plant(t, e, seed{
		Handle:    "codex-01",
		Kind:      core.Codex,
		Role:      implementerRole,
		BlockID:   "block:lead-doc",
		Server:    fakeServer,
		SessionID: "session:doc",
		AgentPID:  os.Getpid(),
		AdoptedAt: now,
	})

	// Exercise the real probeAdoption rejection path so SessionID attribution
	// flows end-to-end into `RunDoctor(DoctorRequest{SessionID: ...})`.
	if _, err := e.probeAdoption(context.Background(), Location{Block: "block:bad-pane"}, core.Claude, HookInput{
		SessionID: "conv-doc",
		AgentPID:  9999,
	}); err == nil {
		t.Fatal("expected real probeAdoption PID mismatch error, got nil")
	}

	_ = e.Store.AppendDiagnostic(store.DiagnosticRecord{
		Timestamp:   now.Add(-2 * time.Minute),
		Severity:    store.SeverityWarn,
		Source:      store.SourceAlert,
		SessionID:   "session:doc",
		Handle:      "codex-01",
		BlockID:     "block:lead-doc",
		Code:        "desktop_notify_failed",
		Message:     "desktop notification failed (notify-send not found)",
		Remediation: "Check corex logs --source alert.",
	})

	res, err := e.RunDoctor(DoctorRequest{
		SessionID: "session:doc",
		Since:     time.Hour,
	})
	if err != nil {
		t.Fatalf("RunDoctor: %v", err)
	}
	if res.Healthy {
		t.Fatalf("expected Healthy=false, got true: %+v", res)
	}
	found := map[string]DoctorFinding{}
	for _, f := range res.Findings {
		found[f.Code] = f
	}
	for _, code := range []string{"watcher_dead", "claude_pid_mismatch", "desktop_notify_failed"} {
		f, ok := found[code]
		if !ok {
			t.Errorf("missing expected finding %q in %+v", code, res.Findings)
			continue
		}
		if f.Remediation == "" || f.Command == "" {
			t.Errorf("finding %q missing remediation or command: %+v", code, f)
		}
	}
	if f := found["claude_pid_mismatch"]; f.SessionID != "session:doc" || f.BlockID != "block:bad-pane" {
		t.Errorf("unexpected claude_pid_mismatch finding attribution: %+v", f)
	}

	// Filtering by another session must not surface session:doc's adoption error.
	otherRes, err := e.RunDoctor(DoctorRequest{
		SessionID: "session:other",
		Since:     time.Hour,
	})
	if err != nil {
		t.Fatalf("RunDoctor(session:other): %v", err)
	}
	for _, f := range otherRes.Findings {
		if f.Code == "claude_pid_mismatch" {
			t.Errorf("session:other unexpectedly received session:doc's claude_pid_mismatch: %+v", f)
		}
	}

	// Verify RunDoctor remained strictly read-only (did not create watch lock dir).
	if _, err := os.Stat(filepath.Join(e.Paths.Home, "watch")); err == nil {
		t.Fatalf("RunDoctor created watch directory; expected strictly read-only")
	}
}
