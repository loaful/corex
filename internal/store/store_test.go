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
		Approval:  &Approval{ApprovedVia: ApprovedHumanGate, ApprovedAt: time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)},
	}
	if md := rev.Markdown(); !strings.Contains(md, "- recorded_by: corex (") || strings.Contains(md, "rex-amq-adapter") {
		t.Fatalf("Revision.Markdown() recorded_by mismatch:\n%s", md)
	}
}

// Summon tokens record the resumed handle and launched block, list all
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

// A direct revision is the control plane's one-phase amendment: it records
// who relayed the user's words, the words verbatim, and the base it was made
// on, carries no approval, and verifies in the chain. One that names a
// proposal and no approval, or approves no proposal, breaks it.
func TestDirectRevisionRecordAndChain(t *testing.T) {
	s := Store{P: Paths{Home: t.TempDir()}}
	id := "session:direct"
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	if _, err := s.PutGrant(Grant{SessionID: id, Asked: "run it", RelayedBy: "claude-01", RelayedAt: now}); err != nil {
		t.Fatal(err)
	}
	chain, ok, err := s.GrantChain(id)
	if err != nil || !ok {
		t.Fatalf("r1: %v %v", ok, err)
	}
	head := chain.Head()
	words := "also cover logout"
	p := Amendment{SessionID: id, BaseRevision: 1, BaseGrantSHA256: head.SHA256, ProposedBy: "claude-09",
		ProposedRole: core.GrantRolePersonal, ProposedAt: now, OpID: "amend-1", Words: words, Releases: []Release{}, DeltaKey: "d-logout"}.Sealed()
	rec := Revision{Revision: 2, SessionID: id, Supersedes: Supersedes{Revision: 1, Path: head.Path, SHA256: head.SHA256}, Proposal: p}
	if err := s.PutRevision(rec, nil, ""); err != nil {
		t.Fatal(err)
	}
	chain, ok, err = s.GrantChain(id)
	if err != nil || !ok || !chain.OK || chain.Head().Revision != 2 {
		t.Fatalf("r2: ok=%v %+v %v", ok, chain, err)
	}
	link := chain.Head()
	if link.AmID != "" || link.ApprovedVia != ApprovedControlPlane || link.Rec == nil || !link.Rec.Direct() || link.Rec.At() != now || link.Rec.By() == nil || *link.Rec.By() != "claude-09" {
		t.Fatalf("r2 link: %+v rec=%+v", link, link.Rec)
	}
	// The direct revision answers the request whose change it carries, and
	// voids the rest of its base; one on another base it decides nothing.
	same := p
	if state, k, _, ok := chain.RequestDecision(same); !ok || state != AmendApproved || k != 2 {
		t.Fatalf("a direct revision and the request it carries: %s r%d %v", state, k, ok)
	}
	other := same
	other.DeltaKey = "d-login"
	other.ProposalSHA256 = ""
	other = other.Sealed()
	if state, k, _, ok := chain.RequestDecision(other); !ok || state != AmendVoid || k != 2 {
		t.Fatalf("a direct revision and another request of its base: %s r%d %v", state, k, ok)
	}
	later := same
	later.BaseRevision = 2
	later.BaseGrantSHA256 = chain.Head().SHA256
	later.ProposalSHA256 = ""
	later = later.Sealed()
	if _, _, _, ok := chain.RequestDecision(later); ok {
		t.Fatalf("a request on a base no revision follows was decided")
	}
	md := readRevisionMarkdown(t, s, id, 2)
	for _, want := range []string{"- amendment: direct (", "- relayed_by: claude-09 (personal agent) at 2026-12-31T12:00:00Z\n", "- recorded_by: corex (", "> " + words + "\n"} {
		if !strings.Contains(md, want) {
			t.Errorf("r2 markdown lacks %q:\n%s", want, md)
		}
	}
	if strings.Contains(md, "approved_via") || strings.Contains(md, "approved_by") {
		t.Errorf("a direct revision's markdown carries an approval:\n%s", md)
	}
	// A direct revision that names a proposal breaks the chain.
	bad := rec
	bad.Proposal.AmID = "am-1"
	bad.Proposal = bad.Proposal.Sealed()
	if note := s.checkRevision(id, 2, bad, chain.Links[0]); note != "it names a proposal and no approval" {
		t.Errorf("naming a proposal with no approval: %q", note)
	}
	// An approval of no proposal breaks it too.
	bad = rec
	bad.Approval = &Approval{ApprovedVia: ApprovedHumanGate, ApprovedAt: now}
	if note := s.checkRevision(id, 2, bad, chain.Links[0]); note != "it approves no proposal" {
		t.Errorf("approving no proposal: %q", note)
	}
	// The words are quoted verbatim in the digest of the record: an edited
	// record no longer matches its proposal_sha256.
	tampered := rec
	tampered.Proposal.Words = "also cover everything"
	if note := s.checkRevision(id, 2, tampered, chain.Links[0]); note != "its proposal does not match its proposal_sha256" {
		t.Errorf("tampered direct revision: %q", note)
	}
	// A chain that does not verify decides nothing: a readable form that
	// does not match its record breaks the link, and the revision after a
	// request's base is not a decision any more.
	mdPath := s.P.RevisionMarkdownPath(id, 2)
	if err := os.Chmod(mdPath, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mdPath, []byte("edited\n"), 0o444); err != nil {
		t.Fatal(err)
	}
	broken, _, err := s.GrantChain(id)
	if err != nil || broken.OK || broken.Verified(2) {
		t.Fatalf("a broken chain: ok=%v verified=%v %v", broken.OK, broken.Verified(2), err)
	}
	if _, _, _, ok := broken.RequestDecision(same); ok {
		t.Fatalf("an unverified revision decided a request")
	}
}

func readRevisionMarkdown(t *testing.T, s Store, id string, k int) string {
	t.Helper()
	b, err := os.ReadFile(s.P.RevisionMarkdownPath(id, k))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
