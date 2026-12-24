package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/crew"
	"github.com/loaful/corex/internal/store"
)

// epic opens an Epic with its lead alone: no narrator pane, the lead
// started on its role's routing (here a project table that sends
// implementers to Codex) and briefed with the goal contract, in the Epic's
// directory, which the lifecycle records. The result keeps its narrator key,
// empty.
func TestEpicOpensItsLeadAlone(t *testing.T) {
	for _, tc := range []struct {
		harness string
		argv    []string
	}{
		{"", []string{"codex", "-m", "gpt-6.1-sol-mini", "-c", "model_reasoning_effort=low"}},
		{"claude", []string{"claude", "--"}},
	} {
		t.Run("harness="+tc.harness, func(t *testing.T) {
			e, term, loc, goal := openEpicWorld(t)
			dir := filepath.Dir(goal)
			writeFile(t, filepath.Join(dir, ".agents", "crews", crew.RoutingFile), "[role.implementer]\nharness = [\"codex\"]\ncodex = { model = \"gpt-6.1-sol-mini\", effort = \"low\" }\n")
			e.Crews = crew.Load
			adoptPane(t, e, "block:epic-1-1", "claude-03", implementerRole)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			op, err := asPane(e, loc.Block).ResolveOperator(locEnv(loc))
			if err != nil {
				t.Fatal(err)
			}
			res, err := e.OpenEpicFor(ctx, op, EpicRequest{Name: "one slice", Dir: dir, Goal: goal, Harness: tc.harness})
			if err != nil {
				t.Fatal(err)
			}
			if !res.Ready() || res.Lead.Role != implementerRole || res.Lead.Handle != "claude-03" || res.Lead.Block != "block:epic-1-1" {
				t.Fatalf("result %+v", res)
			}
			var wire map[string]json.RawMessage
			if b, err := json.Marshal(res); err != nil || json.Unmarshal(b, &wire) != nil {
				t.Fatalf("marshal %v", err)
			} else if _, ok := wire["narrator"]; ok {
				t.Errorf("the result names a narrator, which no Epic starts: %s", b)
			}
			panes := term.sessions_[0].panes
			if len(panes) != 1 || panes[0].Label != implementerRole+" | one slice" {
				t.Fatalf("panes %+v", panes)
			}
			lead := panes[0].Command
			if got := program(lead)[:len(tc.argv)]; !slices.Equal(got, tc.argv) {
				t.Errorf("lead argv %q", lead)
			}
			if brief := lead[len(lead)-1]; !strings.Contains(brief, "Execute the goal contract at "+goal) {
				t.Errorf("the lead is not briefed with the goal: %q", brief)
			}
			if c, ok, _ := e.Store.SessionCrew(res.SessionID); ok {
				t.Errorf("an Epic of no crew claimed %+v", c)
			}
			lc, ok, err := e.Store.EpicLifecycle(res.SessionID)
			if real, _ := filepath.EvalSymlinks(dir); err != nil || !ok || lc.Dir != real || lc.State != store.EpicOpened {
				t.Errorf("lifecycle %+v %v %v, want dir %s", lc, ok, err, dir)
			}
			if p, ok, _ := e.Store.SessionPolicy(res.SessionID); !ok || p.LeadRole != implementerRole {
				t.Errorf("policy %+v %v", p, ok)
			}
			if lead, err := e.sessionLead(recordOf(t, e, "claude-03")); err != nil || !lead {
				t.Errorf("claude-03 does not lead: %v %v", lead, err)
			}
		})
	}
}

// An Epic's lead records the hand-back and reads its Epic's view. Every
// other agent stays a worker: one the lead summoned, a reviewer, an
// implementer in a session no Epic opened and no crew claimed; and the lead
// reads no other Epic's view. An Epic of a crew other than design is led by
// its implementer.
func TestEpicLeadHandsBackAndReadsTheView(t *testing.T) {
	e := realAmqEnv(t, &fakeTerm{})
	now := time.Now()
	p := epicPolicy("session:lead", fakeServer, "", "claude-01", now)
	p.LeadHandle = "claude-10"
	if err := e.Store.PutSessionPolicy(p); err != nil {
		t.Fatal(err)
	}
	if err := e.Store.PutSessionCrew("session:dev", store.SessionCrew{Crew: "dev", ClaimedBy: "claude-01", ClaimedAt: now}); err != nil {
		t.Fatal(err)
	}
	put(t, e,
		seed{Handle: "claude-10", Kind: core.Claude, Role: implementerRole, SessionID: "session:lead", AdoptedAt: now},
		seed{Handle: "codex-11", Kind: core.Codex, Role: implementerRole, SessionID: "session:lead", Parent: "claude-10", Depth: 1, AdoptedAt: now},
		seed{Handle: "codex-12", Kind: core.Codex, Role: "reviewer", SessionID: "session:lead", Parent: "claude-10", Depth: 1, AdoptedAt: now},
		seed{Handle: "claude-14", Kind: core.Claude, Role: implementerRole, SessionID: "session:lead", AdoptedAt: now},
		seed{Handle: "claude-30", Kind: core.Claude, Role: implementerRole, SessionID: "session:dev", AdoptedAt: now},
		seed{Handle: "claude-40", Kind: core.Claude, Role: implementerRole, SessionID: "session:none", AdoptedAt: now},
	)
	ctx := context.Background()
	for _, c := range []struct {
		who     core.Handle
		lead    bool
		session string
	}{
		{"claude-10", true, "session:lead"},
		{"codex-11", false, ""},  // summoned by the lead
		{"codex-12", false, ""},  // a reviewer
		{"claude-14", false, ""}, // an implementer the policy does not name
		{"claude-30", true, "session:dev"},
		{"claude-40", false, ""},
	} {
		loc := Location{Block: "block:" + string(c.who)}
		_, _, err := e.RecordHandBackWith(ctx, loc, HandBackRequest{Body: "## Review queue\n- the Slice"})
		if c.lead != (err == nil) || !c.lead && !errors.Is(err, ErrRefused) {
			t.Errorf("%s recording a hand-back: %v", c.who, err)
		}
		id, err := e.viewReader(ctx, loc, "")
		if c.lead != (err == nil) || !c.lead && !errors.Is(err, ErrRefused) || c.lead && id != c.session {
			t.Errorf("%s reading the view: %q %v", c.who, id, err)
		}
	}
	if hb, ok, _ := e.Store.HandBack("session:lead"); !ok || hb.By != "claude-10" {
		t.Errorf("the lead's hand-back: %+v %v", hb, ok)
	}
	if _, err := e.viewReader(ctx, Location{Block: "block:claude-10"}, "session:dev"); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), core.ReasonCrossEpic) {
		t.Errorf("the lead read another Epic's view: %v", err)
	}
}

// The lead never mails the personal agent, and the refusal names the path
// that does reach it; the personal agent never mails the lead; and mail
// send takes no --control: the Operator's word reaches the lead only as
// the adapter's relay (hub send).
func TestEpicLeadAndPersonalDoNotMailEachOther(t *testing.T) {
	e := realAmqEnv(t, &fakeTerm{})
	ctx := context.Background()
	now := time.Now()
	p := epicPolicy("session:lead", fakeServer, "", "claude-01", now)
	p.LeadHandle = "claude-10"
	if err := e.Store.PutSessionPolicy(p); err != nil {
		t.Fatal(err)
	}
	put(t, e,
		seed{Handle: "claude-01", Role: core.PersonalRole, SessionID: "session:personal", AdoptedAt: now},
		seed{Handle: "claude-10", Role: implementerRole, SessionID: "session:lead", AdoptedAt: now},
		seed{Handle: "codex-11", Role: implementerRole, SessionID: "session:lead", Parent: "claude-10", Depth: 1, AdoptedAt: now},
	)
	if err := e.Store.PutLink(core.Link{Personal: core.SessionKey{Server: fakeServer, SessionID: "session:personal"}, Epic: core.SessionKey{Server: fakeServer, SessionID: "session:lead"}}); err != nil {
		t.Fatal(err)
	}
	for _, h := range []string{"claude-01", "claude-10", "codex-11"} {
		if err := e.AMQ.EnsureMailbox(ctx, e.Paths.Root(), h); err != nil {
			t.Fatal(err)
		}
	}
	_, _, err := run(t, e, ctx, "claude-10", "send", "--to", "claude-01", "--subject", "done", "--body", "b")
	if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), core.ReasonPersonalOnly) || !strings.Contains(err.Error(), `report with "corex epic handback @<file>"`) {
		t.Errorf("the lead mailing the personal agent: %v", err)
	}
	if _, _, err := run(t, e, ctx, "claude-01", "send", "--to", "claude-10", "--subject", "s", "--body", "b"); !errors.Is(err, ErrRefused) || strings.Contains(err.Error(), "hand-back") {
		t.Errorf("the personal agent mailing the lead is refused without the members' hint: %v", err)
	}
	if _, _, err := run(t, e, ctx, "codex-11", "send", "--to", "claude-10", "--control", "req-1", "--body", "b"); err == nil {
		t.Error("mail send took --control")
	}
}

// An Epic's implementer lead starts its own reviewer, as the goal's
// cross-model review needs.
func TestEpicLeadSummonsItsReviewer(t *testing.T) {
	e, term, loc := summonWorld(t)
	rec, _, _ := e.agentAt(loc.Block)
	rec.Role = implementerRole
	add(t, e, seedOf(rec))
	p := epicPolicy(rec.SessionID, rec.Server, "", rec.Handle, e.Now())
	p.LeadHandle = rec.Handle
	if err := e.Store.PutSessionPolicy(p); err != nil {
		t.Fatal(err)
	}
	res := summon(t, e, loc, "reviewer", func(r *SummonRequest) { r.Kind = "todo"; r.Asked = "review the Slice" })
	if res.Action != "start" || res.Parent != rec.Handle || len(term.launches) != 1 {
		t.Fatalf("%+v %v", res, term.launches)
	}
}

// An Epic runs delegated: its implementer lead carries ME_LANE=delegated in
// its own command, and the reviewer the lead starts in the Epic's session
// does too.
func TestEpicRunsItsLeadAndItsReviewerUnattended(t *testing.T) {
	e, term, loc, goal := openEpicWorld(t)
	e.Crews = crew.Load
	adoptPane(t, e, "block:epic-1-1", "claude-03", implementerRole)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	op, err := asPane(e, loc.Block).ResolveOperator(locEnv(loc))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.OpenEpicFor(ctx, op, EpicRequest{Name: "one slice", Dir: filepath.Dir(goal), Goal: goal}); err != nil {
		t.Fatal(err)
	}
	for i, p := range term.sessions_[0].panes {
		if !lanePrefix(p.Command) {
			t.Errorf("pane %d (%s) %q: want %s=1 in its env prefix", i, p.Label, p.Command, LaneEnv)
		}
	}

	e2, term2, loc2 := summonWorld(t)
	lead, _, _ := e2.agentAt(loc2.Block)
	lead.Role = implementerRole
	add(t, e2, seedOf(lead))
	p := epicPolicy(lead.SessionID, lead.Server, "", lead.Handle, e2.Now())
	p.LeadHandle = lead.Handle
	if err := e2.Store.PutSessionPolicy(p); err != nil {
		t.Fatal(err)
	}
	res := summon(t, e2, loc2, "reviewer", func(r *SummonRequest) { r.Kind = "todo"; r.Asked = "review the Slice"; r.Harness = "codex" })
	if res.Action != "start" || !lanePrefix(term2.launches[0].Command) {
		t.Fatalf("the lead's reviewer: %+v %q", res, term2.launches)
	}
}

// epic --op-id (s1 x s3 x s4): a first run whose op record fails after Rex
// created the session, and that died before the Epic's policy was written,
// is reconciled by its retry: the retry finds the session by its lead's
// launch (the reservation the first run made), starts nothing, reports the lead, and records the delegated policy
// the first run left out.
func TestEpicOpIDReconcilesItsSessionWithItsLeadAndPolicy(t *testing.T) {
	e, term, loc, goal := openEpicWorld(t)
	e.Crews = crew.Load
	req := EpicRequest{Name: "one slice", Dir: filepath.Dir(goal), Goal: goal, OpID: "me:board:lead-1#open"}
	repair := breakOpRecord(t, e, term, req.OpID)
	first, err := openWithin(e, loc, req, time.Second)
	if err == nil || !strings.Contains(err.Error(), "retry with the same op id") || first.SessionID != "session:epic-1" || first.Lead.Role != implementerRole {
		t.Fatalf("first run %+v: %v", first, err)
	}
	repair()
	policy := filepath.Join(e.Paths.SessionDir("session:epic-1"), "policy.json")
	if err := os.Remove(policy); err != nil {
		t.Fatalf("setup: the first run wrote no policy to lose: %v", err)
	}
	op, _, _ := e.Store.EpicOp(store.EpicOpOpen, req.OpID)
	put(t, e, seed{Handle: op.LeadHandle, Kind: core.Claude, Role: implementerRole, BlockID: "block:epic-1-1", SessionID: "session:epic-1", AdoptedAt: time.Now(), Launch: op.LeadLaunch})
	again, err := openWithin(e, loc, req, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(term.sessions_) != 1 {
		t.Fatalf("the retry created another session: %+v", term.sessions_)
	}
	if !again.Replayed || !again.Ready() || again.Lead.Role != implementerRole || again.Lead.Block != "block:epic-1-1" || again.LifecycleState != store.EpicOpened {
		t.Fatalf("retry %+v", again)
	}
	p, ok, err := e.Store.SessionPolicy("session:epic-1")
	if err != nil || !ok || !p.Delegated || p.CreatedBy != "claude-01" || p.Server != fakeServer {
		t.Fatalf("policy after the retry %+v %v %v", p, ok, err)
	}
}

// A lead's hand-backs (s1 x s4) are numbered and digested, and the report
// its first hand-back stored while the Epic's lifecycle could not be written
// is backfilled into the lifecycle beside the one replacing it.
func TestEpicLeadHandBackIsNumberedAndBackfilled(t *testing.T) {
	e := realAmqEnv(t, &fakeTerm{})
	now := time.Now()
	p := epicPolicy("session:pair", fakeServer, "", "claude-01", now)
	p.LeadHandle = "claude-10"
	if err := e.Store.PutSessionPolicy(p); err != nil {
		t.Fatal(err)
	}
	put(t, e, seed{Handle: "claude-10", Kind: core.Claude, Role: implementerRole, SessionID: "session:pair", AdoptedAt: now})
	ctx := context.Background()
	lead := Location{Block: "block:claude-10"}
	lifecycle := filepath.Join(e.Paths.SessionDir("session:pair"), "lifecycle.json")
	if err := os.MkdirAll(lifecycle, 0o700); err != nil {
		t.Fatal(err)
	}
	first, _, err := e.RecordHandBackWith(ctx, lead, HandBackRequest{Body: "## Review queue\n- PR #1"})
	if err == nil || first.Seq != 1 || first.Digest != store.HandBackDigest("## Review queue\n- PR #1") {
		t.Fatalf("first, its lifecycle unwritable: %+v %v", first, err)
	}
	if err := os.Remove(lifecycle); err != nil {
		t.Fatal(err)
	}
	second, _, err := e.RecordHandBackWith(ctx, lead, HandBackRequest{Body: "## Review queue\n- PR #1 merged"})
	if err != nil || second.Seq != 2 || second.By != "claude-10" {
		t.Fatalf("second: %+v %v", second, err)
	}
	lc, ok, err := e.Store.EpicLifecycle("session:pair")
	if err != nil || !ok || lc.State != store.EpicHandBack || len(lc.HandBacks) != 2 || lc.HandBacks[0].Digest != first.Digest || lc.HandBacks[1].Digest != second.Digest {
		t.Fatalf("lifecycle %+v %v %v", lc, ok, err)
	}
}
