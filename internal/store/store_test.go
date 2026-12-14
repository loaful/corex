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
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	rec := PendingDoorbell{Doorbell: "check mail", Token: "tok-1", ExpiresAt: now.Add(5 * time.Second)}
	if err := s.SetPendingRecord("block:a", rec); err != nil {
		t.Fatal(err)
	}
	if d, ok, err := s.Pending("block:a"); !ok || err != nil || d != "check mail" {
		t.Fatalf("Pending on leased record: %q %v %v", d, ok, err)
	}
	got, ok, err := s.PendingRecord("block:a")
	if !ok || err != nil || got.Doorbell != rec.Doorbell || got.Token != rec.Token || !got.ExpiresAt.Equal(rec.ExpiresAt) {
		t.Fatalf("PendingRecord: %+v %v %v", got, ok, err)
	}
	if !got.Active(now.Add(2 * time.Second)) {
		t.Fatal("expected active lease before expiry")
	}
	if got.Active(now.Add(5 * time.Second)) {
		t.Fatal("expected expired lease at ExpiresAt")
	}
	if err := s.ClearPending("block:a"); err != nil {
		t.Fatal(err)
	}
}

func TestLockEpicOpAndLockEpicSession(t *testing.T) {
	s := Store{P: Paths{Home: t.TempDir()}}
	ctx := t.Context()

	if _, err := s.LockEpicOp(ctx, "", "op-1"); err == nil {
		t.Fatal("expected error for empty kind")
	}
	if _, err := s.LockEpicOp(ctx, EpicOpOpen, ""); err == nil {
		t.Fatal("expected error for empty opID")
	}
	if _, err := s.LockEpicSession(ctx, ""); err == nil {
		t.Fatal("expected error for empty sessionID")
	}

	u1, err := s.LockEpicOp(ctx, EpicOpOpen, "op-a")
	if err != nil {
		t.Fatal(err)
	}
	defer u1()
	// Different op ID must not block.
	u2, err := s.LockEpicOp(ctx, EpicOpOpen, "op-b")
	if err != nil {
		t.Fatal(err)
	}
	u2()
	// Lock files must not interfere with EpicOps JSON scan.
	if ops, err := s.EpicOps(EpicOpOpen); err != nil || len(ops) != 0 {
		t.Fatalf("EpicOps after LockEpicOp: %+v %v", ops, err)
	}

	s1, err := s.LockEpicSession(ctx, "session:a")
	if err != nil {
		t.Fatal(err)
	}
	defer s1()
	// Different session must not block.
	s2, err := s.LockEpicSession(ctx, "session:b")
	if err != nil {
		t.Fatal(err)
	}
	s2()
	// Session locks must not create dirs under SessionsDir.
	if lcs, err := s.EpicLifecycles(); err != nil || len(lcs) != 0 {
		t.Fatalf("EpicLifecycles after LockEpicSession: %+v %v", lcs, err)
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
