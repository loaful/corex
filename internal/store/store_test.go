package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
)

func TestLedger(t *testing.T) {
	s := Store{P: Paths{Home: t.TempDir()}}
	got, err := s.Announced("bob")
	if err != nil || len(got.IDs) != 0 || !got.At.IsZero() {
		t.Fatalf("empty ledger: %+v %v", got, err)
	}
	at := time.Date(2026, 10, 18, 9, 0, 0, 0, time.UTC)
	if err := s.SetAnnounced("bob", []string{"m2", "m1"}, at); err != nil {
		t.Fatal(err)
	}
	got, err = s.Announced("bob")
	if err != nil || len(got.IDs) != 2 || !got.IDs["m1"] || !got.IDs["m2"] || !got.At.Equal(at) {
		t.Fatalf("ledger: %+v %v", got, err)
	}
	if other, _ := s.Announced("alice"); len(other.IDs) != 0 {
		t.Fatalf("ledgers must be per handle: %+v", other)
	}
}

func TestInjectHistory(t *testing.T) {
	s := Store{P: Paths{Home: t.TempDir()}}
	if h, err := s.InjectHistory("bob"); err != nil || len(h) != 0 {
		t.Fatalf("empty history: %v %v", h, err)
	}
	t0 := time.Date(2026, 10, 19, 9, 0, 0, 0, time.UTC)
	_ = s.RecordInject("bob", core.Outcome{Progress: core.Deferred, Code: "draft_in_box"}, t0)
	_ = s.RecordInject("bob", core.Outcome{Progress: core.Accepted}, t0.Add(time.Second))
	// A torn line from a crash mid-append is skipped, not fatal.
	f, _ := os.OpenFile(s.injectLog("bob"), os.O_APPEND|os.O_WRONLY, 0o600)
	_, _ = f.WriteString(`{"at":"2026-10`)
	f.Close()
	h, err := s.InjectHistory("bob")
	if err != nil || len(h) != 2 || h[0].Code != "draft_in_box" || h[1].Progress != core.Accepted || !h[1].At.Equal(t0.Add(time.Second)) {
		t.Fatalf("history: %+v %v", h, err)
	}
}

func TestInjectLogIsTrimmedToItsNewestLines(t *testing.T) {
	s := Store{P: Paths{Home: t.TempDir()}}
	t0 := time.Date(2026, 10, 19, 9, 0, 0, 0, time.UTC)
	note := strings.Repeat("x", 1200) // about 1.3 KB per line: the cap is crossed near line 800
	n := 0
	for ; n < 2000; n++ {
		if err := s.RecordInject("bob", core.Outcome{Progress: core.Deferred, Code: "agent_working", Note: note}, t0.Add(time.Duration(n)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	st, _ := os.Stat(s.injectLog("bob"))
	if st.Size() > maxInjectLog {
		t.Fatalf("log grew to %d bytes", st.Size())
	}
	h, _ := s.InjectHistory("bob")
	if len(h) == 0 || !h[len(h)-1].At.Equal(t0.Add(time.Duration(n-1)*time.Second)) {
		t.Fatalf("after trimming: %d entries, newest lost", len(h))
	}
	// Trimming leaves headroom: the newest entries survive in order.
	for i := 1; i < len(h); i++ {
		if !h[i].At.After(h[i-1].At) {
			t.Fatalf("entries out of order at %d", i)
		}
	}
}

func TestPendingAndAdoptionFailures(t *testing.T) {
	s := Store{P: Paths{Home: t.TempDir()}}
	if _, ok, err := s.Pending("block:a"); ok || err != nil {
		t.Fatalf("no pending: %v %v", ok, err)
	}
	if err := s.SetPending("block:a", "doorbell"); err != nil {
		t.Fatal(err)
	}
	if d, ok, err := s.Pending("block:a"); !ok || err != nil || d != "doorbell" {
		t.Fatalf("pending: %q %v %v", d, ok, err)
	}
	if _, ok, _ := s.Pending("block:b"); ok {
		t.Fatal("pending must be per block")
	}
	if err := s.ClearPending("block:a"); err != nil {
		t.Fatal(err)
	}
	if err := s.ClearPending("block:a"); err != nil {
		t.Fatalf("clearing twice: %v", err)
	}
}

func TestPathsForRootRoundTrips(t *testing.T) {
	p := Paths{Home: "/var/state/corex"}
	got, err := PathsForRoot(p.Root())
	if err != nil || got != p {
		t.Fatalf("got %+v %v", got, err)
	}
	for _, bad := range []string{"relative/amq-root", "/var/state/other", ""} {
		if _, err := PathsForRoot(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// The tab ledger keeps each window's entry apart from the per-handle notes
// under window/, and a window it never recorded reads as unknown.
func TestWindowLedgerStore(t *testing.T) {
	s := Store{P: Paths{Home: t.TempDir()}}
	if _, ok, err := s.Tab("window:1"); ok || err != nil {
		t.Fatalf("unknown window: ok=%v err=%v", ok, err)
	}
	want := Tab{WindowID: "window:1", SessionID: "session:s", Mode: core.WindowAuto, LastLabel: "implementer(pi-01) | fix"}
	if err := s.PutTab(want); err != nil {
		t.Fatal(err)
	}
	if err := s.AddWindowNote("window:1", "a note for a handle that happens to look like a window"); err != nil {
		t.Fatal(err)
	}
	got, ok, err := s.Tab("window:1")
	if err != nil || !ok || got != want {
		t.Fatalf("got %+v ok=%v err=%v, want %+v", got, ok, err, want)
	}
	if st := got.State(); st.Mode != core.WindowAuto || st.Last != "implementer(pi-01) | fix" {
		t.Fatalf("state %+v", st)
	}
	for _, m := range []core.WindowMode{core.WindowAuto, core.WindowManual} {
		want.Mode = m
		if err := s.PutTab(want); err != nil {
			t.Fatal(err)
		}
		if got, _, _ := s.Tab("window:1"); got.Mode != m {
			t.Errorf("mode %q read back as %q", m, got.Mode)
		}
	}
	if err := s.PutTab(Tab{Mode: core.WindowAuto}); err == nil {
		t.Error("an entry without a window was recorded")
	}
}

// A tab an earlier version claimed for a crew or a narrator reads as a
// follower, keeping the label it was given, so its agent's pane label
// replaces it; its crew is dropped (a crew is its session's).
func TestWindowLedgerReadsALegacyClaimedTabAsAFollower(t *testing.T) {
	s := Store{P: Paths{Home: t.TempDir()}}
	for mode, label := range map[string]string{"crew": "ship | release", "narrator": "narrator"} {
		raw := `{"window_id":"window:1","session_id":"session:s","mode":"` + mode + `","crew":"ship","last_label":"` + label + `"}` + "\n"
		if err := os.MkdirAll(filepath.Dir(s.tabPath("window:1")), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(s.tabPath("window:1"), []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		got, ok, err := s.Tab("window:1")
		want := Tab{WindowID: "window:1", SessionID: "session:s", Mode: core.WindowAuto, LastLabel: label}
		if err != nil || !ok || got != want {
			t.Errorf("legacy %s tab read as %+v (ok=%v err=%v), want %+v", mode, got, ok, err, want)
		}
	}
}

// A session's crew reads back as written, and a session without one reads
// as none.
func TestSessionCrewStore(t *testing.T) {
	s := Store{P: Paths{Home: t.TempDir()}}
	if _, ok, err := s.SessionCrew("session:s"); ok || err != nil {
		t.Fatalf("no crew yet: ok=%v err=%v", ok, err)
	}
	if err := s.PutSessionCrew("session:s", SessionCrew{}); err == nil {
		t.Error("a session crew without a crew was recorded")
	}
	want := SessionCrew{Crew: "pair", ClaimedBy: "pi-01", ClaimedAt: time.Date(2026, 11, 14, 0, 0, 0, 0, time.UTC)}
	if err := s.PutSessionCrew("session:s", want); err != nil {
		t.Fatal(err)
	}
	if got, ok, err := s.SessionCrew("session:s"); err != nil || !ok || got != want {
		t.Fatalf("got %+v ok=%v err=%v, want %+v", got, ok, err, want)
	}
	if _, ok, _ := s.SessionCrew("session:t"); ok {
		t.Error("another session took the crew")
	}
}

func TestDefaultPathsAndProtocolConstantsUseCorexWithoutLegacyFallback(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("COREX_HOME", "")
	// Legacy env var must never be consulted (clean-slate cutover).
	t.Setenv("REX_AMQ_ADAPTER_HOME", filepath.Join(home, "legacy-state"))

	got, err := DefaultPaths()
	if err != nil {
		t.Fatalf("DefaultPaths: %v", err)
	}
	wantDefault := filepath.Join(home, ".local", "state", "corex")
	if got.Home != wantDefault {
		t.Fatalf("DefaultPaths().Home = %q, want %q", got.Home, wantDefault)
	}
	if wantExt := filepath.Join(wantDefault, "amq-root", "extensions", "corex"); got.Extensions() != wantExt {
		t.Fatalf("Extensions() = %q, want %q", got.Extensions(), wantExt)
	}

	override := filepath.Join(home, "custom-corex")
	t.Setenv("COREX_HOME", override)
	got, err = DefaultPaths()
	if err != nil || got.Home != override {
		t.Fatalf("DefaultPaths with COREX_HOME = %+v %v, want %q", got, err, override)
	}

	if ProvenanceContextKey != "corex" {
		t.Fatalf("ProvenanceContextKey = %q, want corex", ProvenanceContextKey)
	}
	g := Grant{
		SessionID:      "session:1",
		RelayedBy:      "claude-01",
		RelayedAt:      time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC),
		Asked:          "run it",
		Contract:       "/tmp/goal.md",
		ContractSHA256: "abc",
	}
	if md := g.Markdown(); !strings.Contains(md, "- recorded_by: corex (") || strings.Contains(md, "rex-amq-adapter") {
		t.Fatalf("Grant.Markdown() recorded_by mismatch:\n%s", md)
	}
	rev := Revision{
		Revision:  2,
		SessionID: "session:1",
		Proposal:  Amendment{AmID: "am-1", ProposedBy: "claude-01", ProposedAt: time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)},
		Approval:  Approval{ApprovedVia: ApprovedHumanGate, ApprovedAt: time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)},
	}
	if md := rev.Markdown(); !strings.Contains(md, "- recorded_by: corex (") || strings.Contains(md, "rex-amq-adapter") {
		t.Fatalf("Revision.Markdown() recorded_by mismatch:\n%s", md)
	}
}

func TestStateSchemaVersionLifecycle(t *testing.T) {
	// 1. Fresh non-existent state directory reports "absent".
	fresh := Paths{Home: filepath.Join(t.TempDir(), "fresh")}
	st, err := fresh.CheckStateVersion()
	if err != nil || st.Status != "absent" || st.Expected != StateSchemaVersion {
		t.Fatalf("fresh CheckStateVersion = %+v %v, want absent", st, err)
	}

	// 2. Initializing fresh state via PutIdentity stamps state-version.json.
	s := Store{P: fresh}
	if err := s.PutIdentity(Identity{Handle: "claude-01", Kind: core.Claude}); err != nil {
		t.Fatal(err)
	}
	st, err = fresh.CheckStateVersion()
	if err != nil || st.Status != "current" || st.Found != StateSchemaVersion {
		t.Fatalf("initialized CheckStateVersion = %+v %v, want current", st, err)
	}

	// 3. Populated state directory without state-version.json reports "missing"
	//    and EnsureStateVersion does not overwrite it.
	legacy := Paths{Home: t.TempDir()}
	if err := os.MkdirAll(legacy.Logs(), 0o700); err != nil {
		t.Fatal(err)
	}
	st, err = legacy.CheckStateVersion()
	if err != nil || st.Status != "missing" {
		t.Fatalf("legacy CheckStateVersion = %+v %v, want missing", st, err)
	}
	if err := legacy.EnsureStateVersion(); err != nil {
		t.Fatal(err)
	}
	st, err = legacy.CheckStateVersion()
	if err != nil || st.Status != "missing" {
		t.Fatalf("EnsureStateVersion should not stamp populated legacy dir: %+v %v", st, err)
	}

	// 4. Outdated version reports "mismatch", and WriteStateVersion updates it to "current".
	if err := os.WriteFile(legacy.StateVersionFile(), []byte(`{"version":0}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err = legacy.CheckStateVersion()
	if err != nil || st.Status != "mismatch" || st.Found != 0 || st.Expected != StateSchemaVersion {
		t.Fatalf("outdated CheckStateVersion = %+v %v, want mismatch", st, err)
	}
	if err := legacy.WriteStateVersion(); err != nil {
		t.Fatal(err)
	}
	st, err = legacy.CheckStateVersion()
	if err != nil || st.Status != "current" || st.Found != StateSchemaVersion {
		t.Fatalf("stamped CheckStateVersion = %+v %v, want current", st, err)
	}
}

// OWL-11: summon tokens record the resumed handle and launched block, list all
// session tokens (including expired ones) for retry cleanup, and match both
// Resume and legacy For fields.
func TestSummonStoreBlockTrackingAndListing(t *testing.T) {
	s := Store{P: Paths{Home: t.TempDir()}}
	t0 := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)

	sm := Summon{Parent: "claude-01", Depth: 1, For: "architect", Resume: "codex-02", Server: "unix:///s.sock", Session: "session:s", At: t0}
	if err := s.PutSummon("tok-resume", sm); err != nil {
		t.Fatal(err)
	}
	if err := s.SetSummonBlock("tok-resume", "unix:///s.sock", "block:launch-1"); err != nil {
		t.Fatal(err)
	}
	got, ok, err := s.Summon("tok-resume")
	if err != nil || !ok || got.Block != "block:launch-1" || got.Server != "unix:///s.sock" || !got.Resumes("codex-02") || got.Resumes("codex-03") {
		t.Fatalf("after SetSummonBlock: %+v ok=%v err=%v", got, ok, err)
	}
	// Missing token is a no-op for SetSummonBlock.
	if err := s.SetSummonBlock("missing-tok", "unix:///s.sock", "block:x"); err != nil {
		t.Fatalf("SetSummonBlock missing: %v", err)
	}
	// Legacy handle token without Resume field still matches via For.
	legacy := Summon{Parent: "claude-01", Depth: 1, For: "codex-02", Session: "session:s", At: t0.Add(-PendingSummonFor - time.Minute)}
	if err := s.PutSummon("tok-legacy", legacy); err != nil {
		t.Fatal(err)
	}
	// Token in another session is excluded from Summons("session:s").
	if err := s.PutSummon("tok-other", Summon{Parent: "claude-01", Depth: 1, For: "codex-02", Resume: "codex-02", Session: "session:other", At: t0}); err != nil {
		t.Fatal(err)
	}

	all, err := s.Summons("session:s")
	if err != nil || len(all) != 2 || all["tok-resume"].Block != "block:launch-1" || !all["tok-legacy"].Resumes("codex-02") {
		t.Fatalf("Summons(session:s) = %+v err=%v", all, err)
	}
	if !all["tok-legacy"].Expired(t0) || all["tok-resume"].Expired(t0) || !all["tok-resume"].Expired(t0.Add(PendingSummonFor)) {
		t.Fatalf("Expired semantics mismatch: legacy=%v resume@t0=%v resume@+2m=%v",
			all["tok-legacy"].Expired(t0), all["tok-resume"].Expired(t0), all["tok-resume"].Expired(t0.Add(PendingSummonFor)))
	}
	// PendingSummonsFor matches by Resume handle even when For is a role.
	if n, err := s.PendingSummonsFor("session:s", map[string]bool{"codex-02": true}, t0); err != nil || n != 1 {
		t.Fatalf("PendingSummonsFor by handle = %d err=%v, want 1", n, err)
	}
}

func TestPlanAndExecuteResetSafety(t *testing.T) {
	t.Run("clean corex directories are pruned after removing owned files", func(t *testing.T) {
		p := Paths{Home: t.TempDir()}
		blobFile := filepath.Join(p.Blobs(), strings.Repeat("b", 64)+".txt")
		files := map[string]string{
			filepath.Join(p.Home, "bin", "inject"):                                     "#!/bin/sh\n# Written by corex: amq wake runs this to deliver a doorbell.\nexec corex \"$@\"\n",
			blobFile:                                                                   "blob\n",
			filepath.Join(p.Logs(), "hooks.log"):                                       "log\n",
			filepath.Join(p.Home, "lifecycle.lock"):                                    "",
			filepath.Join(p.Home, "identities", "claude-01.json"):                      `{"handle":"claude-01","kind":"claude"}` + "\n",
			filepath.Join(p.Root(), "meta", "config.json"):                             `{"version":1,"agents":["claude-01"]}` + "\n",
			filepath.Join(p.Root(), "agents", "claude-01", ".wake.target"):             `{"inject_via":"/bin/true"}` + "\n",
			filepath.Join(p.Root(), "agents", "claude-01", "inbox", "new", "msg-1.md"): "body\n",
			filepath.Join(p.Root(), "extensions", "corex", "links", "s1__e1.json"):     `{"epic":{"session_id":"e1"}}` + "\n",
		}
		for path, body := range files {
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		plan, err := p.PlanReset()
		if err != nil {
			t.Fatal(err)
		}
		if len(plan.Skipped) != 0 {
			t.Fatalf("clean state had unexpected skipped entries: %v", plan.Skipped)
		}
		if err := p.ExecuteReset(plan); err != nil {
			t.Fatal(err)
		}
		entries, err := os.ReadDir(p.Home)
		if err != nil || len(entries) != 0 {
			t.Fatalf("expected clean state dir to be empty after ExecuteReset, got %v err=%v", entries, err)
		}
	})

	t.Run("foreign JSON records and amq-root symlinks are preserved", func(t *testing.T) {
		p := Paths{Home: t.TempDir()}
		outside := filepath.Join(t.TempDir(), "outside.txt")
		if err := os.WriteFile(outside, []byte("precious\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		foreign := map[string]string{
			filepath.Join(p.Home, "identities", "other.json"):            `{"name":"other"}` + "\n",
			filepath.Join(p.Home, "tabs", "other.json"):                  `{"title":"other"}` + "\n",
			filepath.Join(p.Home, "leases", "other.json"):                `{"owner":"other"}` + "\n",
			filepath.Join(p.Home, "turn-error", "other.json"):            `{"err":"boom"}` + "\n",
			filepath.Join(p.Home, "summons", "other.json"):               `{"foo":"bar"}` + "\n",
			filepath.Join(p.Home, "reservations", "other.json"):          `{"seat":1}` + "\n",
			filepath.Join(p.Home, "ledger", "other.json"):                `{"balance":42}` + "\n",
			filepath.Join(p.Home, "turn", "other.json"):                  `{"step":3}` + "\n",
			filepath.Join(p.Home, "watchdog", "other.json"):              `{"alert":true}` + "\n",
			filepath.Join(p.Home, "consults", "other.json"):              `{"topic":"x"}` + "\n",
			filepath.Join(p.Root(), "meta.json"):                         `{"not_amq":true}` + "\n",
			filepath.Join(p.Root(), "extensions", "other-ext", "a.json"): `{"x":1}` + "\n",
		}
		for path, body := range foreign {
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.MkdirAll(filepath.Join(p.Root(), "extensions", "corex", "links"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(p.Root(), "extensions", "corex", "links", "link.json")); err != nil {
			t.Fatal(err)
		}

		plan, err := p.PlanReset()
		if err != nil {
			t.Fatal(err)
		}
		if len(plan.Removed) != 0 {
			t.Fatalf("expected zero removals for foreign JSON and symlinks, got %v", plan.Removed)
		}
		if err := p.ExecuteReset(plan); err != nil {
			t.Fatal(err)
		}
		for path, wantBody := range foreign {
			if b, err := os.ReadFile(path); err != nil || string(b) != wantBody {
				t.Fatalf("foreign file %q altered or removed: %q err=%v", path, string(b), err)
			}
		}
		if b, err := os.ReadFile(outside); err != nil || string(b) != "precious\n" {
			t.Fatalf("symlink target was modified: %q err=%v", string(b), err)
		}
	})

	t.Run("symlinks and shared-root plain-key entries are preserved", func(t *testing.T) {
		p := Paths{Home: t.TempDir()}
		outside := filepath.Join(t.TempDir(), "outside.log")
		if err := os.WriteFile(outside, []byte("precious\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		// Make root non-exclusive with an unrecognized top-level file.
		if err := os.WriteFile(filepath.Join(p.Home, "other-tool.conf"), []byte("keep\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(p.Logs(), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(p.Logs(), "hooks.log")); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(p.Home, "window"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(p.Home, "window", "unknown-key"), []byte("keep\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		plan, err := p.PlanReset()
		if err != nil {
			t.Fatal(err)
		}
		if plan.Exclusive {
			t.Fatal("expected shared root with unrecognized file to report Exclusive=false")
		}
		if len(plan.Removed) != 0 {
			t.Fatalf("expected no removals, got %v", plan.Removed)
		}
		if err := p.ExecuteReset(plan); err != nil {
			t.Fatal(err)
		}
		if b, err := os.ReadFile(outside); err != nil || string(b) != "precious\n" {
			t.Fatalf("symlink target was modified: %q err=%v", string(b), err)
		}
		if b, err := os.ReadFile(filepath.Join(p.Home, "window", "unknown-key")); err != nil || string(b) != "keep\n" {
			t.Fatalf("shared-root window entry was modified: %q err=%v", string(b), err)
		}
	})

	t.Run("unknown agent receipts, shared-root watch logs, and ExecuteReset re-verification", func(t *testing.T) {
		p := Paths{Home: t.TempDir()}
		// Shared root (Exclusive=false).
		files := map[string]string{
			filepath.Join(p.Home, "shared.conf"):                                       "shared\n",
			filepath.Join(p.Root(), "agents", "other-dir", "receipts", "invoice.json"): `{"invoice":"INV-100"}` + "\n",
			filepath.Join(p.Logs(), "other-dir.log"):                                   "other-dir app log\n",
			filepath.Join(p.Logs(), "watch-build.log"):                                 "build watch output\n",
			filepath.Join(p.Home, "tabs", "window_1.json"):                             `{"window_id":"window:1","session_id":"session:1","mode":"auto"}` + "\n",
			filepath.Join(p.Logs(), "watch-session_1.log"):                             "corex watcher\n",
			filepath.Join(p.Home, "identities", "claude-01.json"):                      `{"handle":"claude-01","kind":"claude"}` + "\n",
		}
		for path, body := range files {
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		plan, err := p.PlanReset()
		if err != nil {
			t.Fatal(err)
		}
		if plan.Exclusive {
			t.Fatal("expected Exclusive=false for shared root")
		}
		wantRemoved := []string{
			"identities/claude-01.json",
			"logs/watch-session_1.log",
			"tabs/window_1.json",
		}
		if strings.Join(plan.Removed, ",") != strings.Join(wantRemoved, ",") {
			t.Fatalf("plan.Removed = %v, want %v", plan.Removed, wantRemoved)
		}
		// Mutate identities/claude-01.json into a foreign JSON file in-place before ExecuteReset
		// to confirm ExecuteReset re-checks ownership before os.Remove.
		idPath := filepath.Join(p.Home, "identities", "claude-01.json")
		const replacedBody = `{"foreign":"replaced-before-exec"}` + "\n"
		if err := os.WriteFile(idPath, []byte(replacedBody), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := p.ExecuteReset(plan); err != nil {
			t.Fatal(err)
		}
		// Replaced file must survive because ExecuteReset re-verified ownership.
		if b, err := os.ReadFile(idPath); err != nil || string(b) != replacedBody {
			t.Fatalf("ExecuteReset deleted file whose ownership was invalidated: got %q err=%v", string(b), err)
		}
		// Verified unchanged Corex files were removed.
		for _, rel := range []string{filepath.Join("tabs", "window_1.json"), filepath.Join("logs", "watch-session_1.log")} {
			if _, err := os.Stat(filepath.Join(p.Home, rel)); !os.IsNotExist(err) {
				t.Fatalf("expected %q to be removed, stat err=%v", rel, err)
			}
		}
		// All foreign files remain untouched.
		for _, rel := range []string{
			filepath.Join("amq-root", "agents", "other-dir", "receipts", "invoice.json"),
			filepath.Join("logs", "other-dir.log"),
			filepath.Join("logs", "watch-build.log"),
		} {
			want := files[filepath.Join(p.Home, rel)]
			if b, err := os.ReadFile(filepath.Join(p.Home, rel)); err != nil || string(b) != want {
				t.Fatalf("foreign file %q altered or removed: got %q err=%v", rel, string(b), err)
			}
		}
	})
}
