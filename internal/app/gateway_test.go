package app

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
)

const fakeServer = "unix:///fake.sock"

// headed puts a message with a header into handle's inbox, as amq would.
func headed(t *testing.T, e Env, handle, id, from string, labels ...string) {
	t.Helper()
	dir := amq.Inbox(e.Paths.Root(), handle)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	h, _ := json.Marshal(map[string]any{"schema": 1, "id": id, "from": from, "to": []string{handle}, "thread": "p2p/x", "subject": "s", "created": "2026-11-12T00:00:00Z", "labels": labels})
	if err := os.WriteFile(filepath.Join(dir, id+".md"), []byte("---json\n"+string(h)+"\n---\nbody\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func put(t *testing.T, e Env, recs ...seed) {
	t.Helper()
	for _, r := range recs {
		if r.Server == "" {
			r.Server = fakeServer
		}
		if r.BlockID == "" {
			r.BlockID = "block:" + string(r.Handle)
		}
		if err := putSeed(e.Store, r); err != nil {
			t.Fatal(err)
		}
	}
}

func quarantined(t *testing.T, e Env, h core.Handle) map[string]string {
	t.Helper()
	ids, err := e.Store.QuarantinedIDs(h)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, id := range ids {
		q, err := e.Store.QuarantineReason(h, id)
		if err != nil {
			t.Fatal(err)
		}
		out[id] = q.Decision.Reason
	}
	return out
}

func noReceipts(t *testing.T, e Env, h string) {
	t.Helper()
	if r, err := amq.Receipts(e.Paths.Root(), h); err != nil || len(r) != 0 {
		t.Fatalf("receipts of %s: %v %v", h, r, err)
	}
}

// The injector rings only for mail its agent may receive: the rest leaves
// the inbox for the quarantine, unread and without a drained receipt. The
// gate fails closed: a file whose header cannot be read is quarantined, and a
// header past 64 KiB is read whole, as amq reads it.
func TestQuarantineAtInject(t *testing.T) {
	f := &fakeTerm{state: "idle", submit: true}
	e := fixture(t, f, "m0")
	put(t, e,
		seed{Handle: "codex", Kind: core.Codex, BlockID: block, SessionID: "session:a", AgentPID: os.Getpid()},
		seed{Handle: "orch-01", Role: implementerRole, SessionID: "session:a"},
		seed{Handle: "claude-09", SessionID: "session:b"},
		seed{Handle: "agy-05", Role: core.PersonalRole, SessionID: "session:p"},
	)
	headed(t, e, "codex", "m1", "orch-01")
	headed(t, e, "codex", "m2", "claude-09")
	headed(t, e, "codex", "m3", "agy-05", amq.SystemLabel)
	big, _ := json.Marshal(map[string]any{"schema": 1, "id": "m4", "from": "claude-09", "to": []string{"codex"}, "thread": "p2p/x", "subject": "s", "created": "2026-11-12T00:00:00Z", "context": map[string]string{"pad": strings.Repeat("x", 70<<10)}})
	if err := os.WriteFile(filepath.Join(amq.Inbox(e.Paths.Root(), "codex"), "m4.md"), []byte("---json\n"+string(big)+"\n---\nbody\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(amq.Inbox(e.Paths.Root(), "codex"), "m5.md"), []byte("---json\n{\"schema\":1,\"id\"\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if o := inject(e); o.Progress != core.Accepted {
		t.Fatalf("got %+v", o)
	}
	if len(f.writes) != 1 || !strings.Contains(f.writes[0], "AMQ: 1 unread from unverified. Run /x/corex mail drain --include-body") {
		t.Fatalf("doorbell %q", f.writes)
	}
	if got, _ := amq.Unread(e.Paths.Root(), "codex"); !slices.Equal(got, []string{"m1"}) {
		t.Fatalf("inbox %v", got)
	}
	want := map[string]string{"m0": core.ReasonUnreadableHeader, "m2": core.ReasonCrossEpic, "m3": core.ReasonPersonalOnly, "m4": core.ReasonCrossEpic, "m5": core.ReasonUnreadableHeader}
	if got := quarantined(t, e, "codex"); !maps.Equal(got, want) {
		t.Fatalf("quarantine %v, want %v", got, want)
	}
	if ann, _ := e.Store.Announced("codex"); len(ann.IDs) != 1 || !ann.IDs["m1"] {
		t.Fatalf("announced %v", ann.IDs)
	}
	noReceipts(t, e, "codex")
}

// An agent in no session (a synthetic record) keeps a file whose header
// cannot be read: the fail-closed rule is for placed agents.
func TestQuarantineSparesUnplacedRecords(t *testing.T) {
	f := &fakeTerm{state: "idle", submit: true}
	e := fixture(t, f, "m0")
	if o := inject(e); o.Progress != core.Accepted || len(f.writes) != 1 {
		t.Fatalf("got %+v writes %q", o, f.writes)
	}
	if got := quarantined(t, e, "codex"); len(got) != 0 {
		t.Fatalf("quarantine %v", got)
	}
}

// A doorbell is not rung for mail that is all quarantined.
func TestQuarantineLeavesNothingToRingFor(t *testing.T) {
	f := &fakeTerm{state: "idle", submit: true}
	e := fixture(t, f)
	put(t, e,
		seed{Handle: "codex", Kind: core.Codex, BlockID: block, SessionID: "session:a", AgentPID: os.Getpid()},
		seed{Handle: "claude-09", SessionID: "session:b"},
	)
	headed(t, e, "codex", "m1", "claude-09")
	if o := inject(e); o.Code != "nothing_unread" || len(f.writes) != 0 {
		t.Fatalf("got %+v writes %q", o, f.writes)
	}
}

// The session-start hook gates the mail waiting for an agent before telling
// it how much there is.
func TestQuarantineAtSessionStart(t *testing.T) {
	e := realAmqEnv(t, &fakeTerm{state: "working"})
	ctx := context.Background()
	loc := Location{Block: block}
	if _, err := e.Hook(ctx, EventSessionStart, core.Agy, loc, HookInput{ConversationID: "c"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Depart(ctx, loc, HookInput{}) })
	rec, _, _ := e.agentAt(block)
	put(t, e, seed{Handle: "claude-09", SessionID: "session:elsewhere"})
	if err := amq.Send(ctx, e.AMQ, e.Paths.Root(), "claude-09", string(rec.Handle), "hi", "from another Epic"); err != nil {
		t.Fatal(err)
	}
	r, err := e.Hook(ctx, EventSessionStart, core.Agy, loc, HookInput{ConversationID: "c"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(r.Notice, "unread") {
		t.Fatalf("notice counts quarantined mail: %q", r.Notice)
	}
	if got := quarantined(t, e, rec.Handle); len(got) != 1 {
		t.Fatalf("quarantine %v", got)
	}
	noReceipts(t, e, string(rec.Handle))
}

// Mail addressed to an agent before its handle left the session is not its
// mail after it comes back: the recorded generation fences it. Mail with no
// provenance can only be judged by where its sender is now.
func TestQuarantineFencesMailAddressedBeforeAMove(t *testing.T) {
	e := realAmqEnv(t, &fakeTerm{})
	ctx := context.Background()
	put(t, e,
		seed{Handle: "codex-01", SessionID: "session:a"},
		seed{Handle: "claude-02", SessionID: "session:a"},
	)
	for _, h := range []string{"codex-01", "claude-02"} {
		if err := e.AMQ.EnsureMailbox(ctx, e.Paths.Root(), h); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.mailAs(ctx, "codex-01", "claude-02", "todo", "before", "sent while claude-02 was here", 0); err != nil {
		t.Fatal(err)
	}
	for _, session := range []string{"session:b", "session:a"} {
		if err := e.Store.Moved("claude-02", session, "window:X", time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	rec := recordNamed(t, e, "claude-02")
	if err := amq.Send(ctx, e.AMQ, e.Paths.Root(), "codex-01", "claude-02", "after", "raw, sent after the return"); err != nil {
		t.Fatal(err)
	}
	kept, err := e.admit(context.Background(), rec)
	if err != nil {
		t.Fatal(err)
	}
	if len(kept) != 1 {
		t.Fatalf("kept %v", kept)
	}
	if h, _ := amq.ReadHeader(e.Paths.Root(), "claude-02", amq.BoxUnread, kept[0]); h.Subject != "after" {
		t.Fatalf("kept %q", h.Subject)
	}
	for _, reason := range quarantined(t, e, "claude-02") {
		if reason != core.ReasonFenced {
			t.Fatalf("reason %s", reason)
		}
	}
}

// link and unlink apply to the next relay and the next arrival, with no
// restart: the gate reads the links every time. The Operator's relay to an
// Epic's lead passes only while a personal agent of the Hub links the Epic.
func TestLinkTakesEffectAtOnce(t *testing.T) {
	term := &fakeTerm{}
	e := realAmqEnv(t, term)
	ctx := context.Background()
	key := core.NewHubKey(fakeServer, "/hub")
	put(t, e, seed{Handle: "claude-01", Role: core.PersonalRole, BlockID: "block:p", SessionID: "session:p"},
		seed{Handle: "agy-02", Role: implementerRole, BlockID: "block:n", SessionID: "session:a"})
	putHub(t, e, "session:p", key)
	p := epicPolicy("session:a", fakeServer, "", "claude-01", e.Now())
	p.LeadHandle = "agy-02"
	if err := e.Store.PutSessionPolicy(p); err != nil {
		t.Fatal(err)
	}
	lead := recordNamed(t, e, "agy-02")
	for _, h := range []string{"claude-01", "agy-02"} {
		if err := e.AMQ.EnsureMailbox(ctx, e.Paths.Root(), h); err != nil {
			t.Fatal(err)
		}
	}
	relay := func(check bool) error {
		_, _, err := e.post(ctx, Outgoing{
			Op:   core.Operation{Kind: core.OpOperatorRelay, ControlRequestID: "hub:1", System: true, Hub: key},
			From: "agy-02", To: []core.Handle{"agy-02"}, Check: check,
			Args: []string{"--allow-self", "--labels", amq.SystemLabel, "--subject", "operator hub:1: go", "--body", "go"},
		})
		return err
	}
	if err := relay(true); !errors.Is(err, ErrRefused) {
		t.Fatalf("unlinked relay: %v", err)
	}
	if _, _, err := e.Link(ctx, Location{Block: "block:p"}, "session:a", true); err != nil {
		t.Fatal(err)
	}
	if err := relay(true); err != nil {
		t.Fatalf("linked relay: %v", err)
	}
	if kept, err := e.admit(context.Background(), lead); err != nil || len(kept) != 1 {
		t.Fatalf("linked arrival: %v %v", kept, err)
	}
	if _, changed, err := e.Link(ctx, Location{Block: "block:p"}, "session:a", false); err != nil || !changed {
		t.Fatalf("unlink: %v %v", changed, err)
	}
	if kept, err := e.admit(context.Background(), lead); err != nil || len(kept) != 0 {
		t.Fatalf("after unlink: %v %v", kept, err)
	}
	if got := quarantined(t, e, "agy-02"); len(got) != 1 {
		t.Fatalf("quarantine %v", got)
	}
	// Only a Personal agent links.
	if _, _, err := e.Link(ctx, Location{Block: "block:n"}, "session:p", true); !errors.Is(err, ErrRefused) {
		t.Fatalf("a lead linked: %v", err)
	}
}

// Mail with no adapter provenance (written with amq directly) proves nothing
// about its sender: `amq send --me <personal> --to <personal>` once passed as
// the personal agent's own mail. To a personal agent it is quarantined,
// whoever it names; a worker, the Epic's lead included, still gets the
// queue's and its own raw mail, as before.
func TestGatewayQuarantinesUnverifiedMailToPersonal(t *testing.T) {
	f := &fakeTerm{state: "idle", submit: true}
	e := fixture(t, f)
	put(t, e,
		seed{Handle: "claude-01", Role: core.PersonalRole, SessionID: "session:p"},
		seed{Handle: "agy-02", Role: implementerRole, SessionID: "session:a"},
		seed{Handle: "codex-03", Role: "implementer", SessionID: "session:a"},
	)
	if err := e.Store.PutLink(core.Link{Personal: core.SessionKey{Server: fakeServer, SessionID: "session:p"}, Epic: core.SessionKey{Server: fakeServer, SessionID: "session:a"}}); err != nil {
		t.Fatal(err)
	}
	headed(t, e, "claude-01", "p-self", "claude-01")
	headed(t, e, "claude-01", "p-lead", "agy-02")
	headed(t, e, "codex-03", "w-self", "codex-03")
	headed(t, e, "codex-03", "w-queue", "alice")
	for h, want := range map[core.Handle]map[string]string{
		"claude-01": {"p-self": core.ReasonUnverified, "p-lead": core.ReasonUnverified},
		"codex-03":  {},
	} {
		rec := recordOf(t, e, h)
		if _, err := e.admit(context.Background(), rec); err != nil {
			t.Fatal(err)
		}
		if got := quarantined(t, e, h); !maps.Equal(got, want) {
			t.Errorf("quarantine of %s %v, want %v", h, got, want)
		}
	}
	if got, _ := amq.Unread(e.Paths.Root(), "codex-03"); !slices.Equal(got, []string{"w-queue", "w-self"}) {
		t.Errorf("worker inbox %v", got)
	}
}
