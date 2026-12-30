package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/crew"
	"github.com/loaful/corex/internal/store"
)

// epicLead maps each crew to the role that leads its Epic: a design Epic's
// architect, every other Epic's implementer, one of no crew included.
func TestDesignLeadRoleOfEachCrew(t *testing.T) {
	for c, want := range map[string]string{"pair": implementerRole, "design": architectRole, "dev": implementerRole, "": implementerRole} {
		if got := epicLead(c); got != want {
			t.Errorf("epicLead(%q) = %q, want %q", c, got, want)
		}
	}
	// A custom crew may declare no other lead than the one its Epic opens
	// with, so the definition, the panel, and the Epic agree.
	if epicLead("any-custom-crew") != crew.CustomLead {
		t.Errorf("a custom crew's Epic is led by %s, its definition by %s", epicLead("any-custom-crew"), crew.CustomLead)
	}
}

// A design Epic opens like any other: its lead is an architect, recorded
// in the session's policy as lead_role when the Epic opens and reported as
// `lead` with its role in the result. The first architect nobody summoned
// adopted in the session (a real hook) is recorded as lead_handle; from
// then on that architect alone is the Epic's lead (sessionLead): it hears
// its grant, takes the Operator's relayed word, reads its view and grant,
// records the hand-back, keeps the watcher, and hears departures. A council
// architect it summoned (Parent set) is refused all of it, and so is a
// second architect nobody summoned, adopted after the lead.
func TestDesignLead(t *testing.T) {
	e, term, loc, goal := openEpicWorld(t)
	dir := filepath.Dir(goal)
	e.Crews = crew.Load
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// The lead's pane is adopted after the open: its record is written by
	// its first hook below. The open waits for it, so it times out on the
	// lead alone and still records the policy.
	op, err := asPane(e, loc.Block).ResolveOperator(locEnv(loc))
	if err != nil {
		t.Fatal(err)
	}
	res, err := openUnadopted(t, e, op, "block:epic-1-1", EpicRequest{Name: "design it", Dir: dir, Goal: goal, Crew: designCrew})
	if res.SessionID != "session:epic-1" || res.Lead.Role != architectRole || res.Lead.Block != "block:epic-1-1" {
		t.Fatalf("result %+v (%v)", res, err)
	}
	panes := term.sessions_[0].panes
	if len(panes) != 1 || panes[0].Label != "architect | design it" {
		t.Fatalf("the Epic's panes %+v", panes)
	}
	p, ok, err := e.Store.SessionPolicy(res.SessionID)
	if err != nil || !ok || p.LeadRole != architectRole || p.LeadHandle != "" || p.Crew != designCrew {
		t.Fatalf("policy at open %+v %v %v", p, ok, err)
	}

	// The lead's first hook: a real adoption in the lead's pane.
	e.AMQ = &amq.Fake{}
	term.mu.Lock()
	term.label = panes[0].Label
	term.windows["block:epic-1-1"] = "window:epic-1-1"
	term.mu.Unlock()
	if _, err := asAgent(e, term.fgPID).Hook(ctx, EventSessionStart, core.Claude, Location{Block: "block:epic-1-1"}, HookInput{SessionID: "lead-session", AgentPID: term.fgPID}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Depart(context.Background(), Location{Block: "block:epic-1-1"}, HookInput{}) })
	term.mu.Lock()
	term.label = ""
	term.mu.Unlock()
	lead, ok, err := e.agentAt("block:epic-1-1")
	if err != nil || !ok || lead.Role != architectRole || lead.Parent != "" {
		t.Fatalf("the lead's record %+v %v %v", lead, ok, err)
	}
	if p, _, _ := e.Store.SessionPolicy(res.SessionID); p.LeadHandle != lead.Handle || p.LeadRole != architectRole {
		t.Fatalf("policy after the lead's adoption %+v, want lead_handle %s", p, lead.Handle)
	}

	// A council architect the lead summoned, and a second architect nobody
	// summoned adopted after the lead, beside a worker.
	now := time.Now()
	put(t, e,
		seed{Handle: "codex-04", Kind: core.Codex, Role: architectRole, SessionID: res.SessionID, Parent: lead.Handle, Depth: 1, AdoptedAt: now, AgentPID: os.Getpid()},
		seed{Handle: "agy-05", Kind: core.Agy, Role: architectRole, SessionID: res.SessionID, AdoptedAt: now, AgentPID: os.Getpid()},
		seed{Handle: "pi-06", Kind: core.Pi, Role: "reviewer", SessionID: res.SessionID, AdoptedAt: now, AgentPID: os.Getpid()},
	)
	// A second adoption of the lead's role never moves lead_handle.
	if err := e.claimLead(recordOf(t, e, "agy-05")); err != nil {
		t.Fatal(err)
	}
	if p, _, _ := e.Store.SessionPolicy(res.SessionID); p.LeadHandle != lead.Handle {
		t.Fatalf("lead_handle moved to %s", p.LeadHandle)
	}

	for _, c := range []struct {
		who  core.Handle
		lead bool
	}{{lead.Handle, true}, {"codex-04", false}, {"agy-05", false}, {"pi-06", false}} {
		rec := recordOf(t, e, c.who)
		got, err := e.sessionLead(rec)
		if err != nil || got != c.lead {
			t.Errorf("sessionLead(%s) = %v %v, want %v", c.who, got, err, c.lead)
		}
		ep, err := e.gatewayEndpoint(rec)
		if err != nil || ep.Lead != c.lead {
			t.Errorf("%s gateway Lead = %v %v", c.who, ep.Lead, err)
		}
		at := Location{Block: rec.BlockID}
		_, _, err = e.RecordHandBackWith(ctx, at, HandBackRequest{Body: "## Design\nspec drafted"})
		if c.lead != (err == nil) || !c.lead && !errors.Is(err, ErrRefused) {
			t.Errorf("%s recording a hand-back: %v", c.who, err)
		}
		if c.who == "codex-04" && (err == nil || !strings.Contains(err.Error(), "summoned by "+string(lead.Handle))) {
			t.Errorf("the council architect's refusal does not say it was summoned: %v", err)
		}
		if _, err := e.PreviewHandBack(at, "x"); c.lead != (err == nil) {
			t.Errorf("%s previewing a hand-back: %v", c.who, err)
		}
		// Every seat runs under its Epic's grant and reads it.
		if _, err := e.ReadGrant(at, ""); err != nil {
			t.Errorf("%s reading the grant: %v", c.who, err)
		}
		if _, err := e.viewReader(ctx, at, ""); c.lead != (err == nil) {
			t.Errorf("%s reading the view: %v", c.who, err)
		}
		if gr, ok := e.leadGrant(rec); c.lead != (ok && strings.Contains(grantLines(gr), "Grant: "+e.Paths.GrantPath(res.SessionID))) {
			t.Errorf("%s grant notice ok=%v %q", c.who, ok, grantLines(gr))
		}
	}

	// The Operator's relay reaches the lead alone, under a Hub the Epic is
	// linked to.
	hub := core.NewHubKey(fakeServer, "/hub")
	links := []core.Link{{Hub: hub, Epic: core.SessionKey{Server: fakeServer, SessionID: res.SessionID}}}
	relay := core.Operation{Kind: core.OpOperatorRelay, ControlRequestID: "hub:1", System: true, Hub: hub}
	for _, h := range []core.Handle{lead.Handle, "codex-04", "agy-05"} {
		to, err := e.endpointOf(h)
		if err != nil {
			t.Fatal(err)
		}
		if d := core.CanExchange(to, to, relay, links); d.Allow != (h == lead.Handle) {
			t.Errorf("the Operator's relay to %s: %+v", h, d)
		}
	}

	// The lead keeps the session's watcher and runs its watchdog; a council
	// architect does neither.
	rule, err := e.leadRuleOf(core.SessionKey{Server: fakeServer, SessionID: res.SessionID})
	if err != nil {
		t.Fatal(err)
	}
	if !watches(recordOf(t, e, lead.Handle), rule) || watches(recordOf(t, e, "codex-04"), rule) {
		t.Error("the watcher is kept by someone other than the lead")
	}

	// Departures: a worker's goes to the lead; the lead's goes to one peer
	// to report that the goal stopped, never as if the lead heard it.
	others := []core.Peer{}
	for _, h := range []core.Handle{lead.Handle, "codex-04", "pi-06"} {
		pp := peerOf(recordOf(t, e, h))
		pp.Lead = rule.holds(recordOf(t, e, h))
		others = append(others, pp)
	}
	worker := peerOf(recordOf(t, e, "agy-05"))
	if to, _, _ := core.DepartureMail(worker, "", others); len(to) != 1 || to[0] != lead.Handle {
		t.Errorf("a worker's departure went to %v, want the lead %s", to, lead.Handle)
	}
	left := others[0]
	if to, _, body := core.DepartureMail(left, "", others[1:]); len(to) != 1 || to[0] == lead.Handle || !strings.Contains(body, "do not take over") {
		t.Errorf("the lead's departure went to %v: %q", to, body)
	}
}

// A session whose policy names no lead role (one written before policies
// had one, or none at all) is led as an Epic of its recorded crew would be:
// a design crew's architect, any other crew's implementer, nobody without a
// crew; a Hub session by nobody. A policy the previous adapter wrote, naming
// lead_role orchestrator, still reads: its orchestrator leads.
func TestDesignLeadLegacyFallback(t *testing.T) {
	e := realAmqEnv(t, &fakeTerm{})
	now := time.Now()
	// A policy written before policies had a kind or a lead role.
	writeFile(t, filepath.Join(e.Paths.SessionDir("session:old"), "policy.json"), `{"session_id":"session:old","unattended":true}`)
	writeFile(t, filepath.Join(e.Paths.SessionDir("session:orch"), "policy.json"), `{"kind":"epic","session_id":"session:orch","server":"`+fakeServer+`","lead_role":"orchestrator","lead_handle":"claude-40","unattended":true,"created_at":"2026-11-01T00:00:00Z"}`)
	for session, c := range map[string]string{"session:dev": "dev", "session:design": designCrew} {
		if err := e.Store.PutSessionCrew(session, store.SessionCrew{Crew: c, ClaimedBy: "claude-01", ClaimedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	putHub(t, e, "session:hub", core.HubKey("hub:/x"))
	put(t, e,
		seed{Handle: "claude-01", Role: implementerRole, SessionID: "session:old", AdoptedAt: now},
		seed{Handle: "claude-10", Role: implementerRole, SessionID: "session:dev", AdoptedAt: now},
		seed{Handle: "claude-11", Role: implementerRole, SessionID: "session:dev", Parent: "claude-10", Depth: 1, AdoptedAt: now},
		seed{Handle: "claude-20", Role: architectRole, SessionID: "session:design", AdoptedAt: now},
		seed{Handle: "claude-21", Role: implementerRole, SessionID: "session:design", AdoptedAt: now},
		seed{Handle: "claude-30", Role: implementerRole, SessionID: "session:hub", AdoptedAt: now},
		seed{Handle: "claude-40", Role: "orchestrator", SessionID: "session:orch", AdoptedAt: now},
		seed{Handle: "claude-41", Role: implementerRole, SessionID: "session:orch", AdoptedAt: now},
	)
	for h, want := range map[core.Handle]bool{"claude-01": false, "claude-10": true, "claude-11": false, "claude-20": true, "claude-21": false, "claude-30": false, "claude-40": true, "claude-41": false} {
		if got, err := e.sessionLead(recordOf(t, e, h)); err != nil || got != want {
			t.Errorf("sessionLead(%s) = %v %v, want %v", h, got, err, want)
		}
	}
}

// A design Epic's lead is briefed read-only, never to run a goal: no
// `/goal`, no run-goal, whatever its harness. The brief chairs the design
// crew's deliberation, convenes the council of architects in the Epic's
// directory under the notarized grant, drafts the spec and goal files
// outside the repository, lints each goal file, and hands them back as
// artifacts. Every other crew's lead still runs the goal contract.
func TestDesignBrief(t *testing.T) {
	for _, harness := range []string{"", "codex"} {
		t.Run("harness="+harness, func(t *testing.T) {
			e, term, loc, goal := openEpicWorld(t)
			dir := filepath.Dir(goal)
			e.Crews = crew.Load
			adoptPane(t, e, "block:epic-1-1", "claude-03", architectRole)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			op, err := asPane(e, loc.Block).ResolveOperator(locEnv(loc))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := e.OpenEpicFor(ctx, op, EpicRequest{Name: "design it", Dir: dir, Goal: goal, Crew: designCrew, Harness: harness, Asked: "design the cache"}); err != nil {
				t.Fatal(err)
			}
			cmd := term.sessions_[0].panes[0].Command
			brief := cmd[len(cmd)-1]
			for _, forbidden := range []string{"/goal", "run-goal", "Execute the goal contract", "ledger", "vote"} {
				if strings.Contains(brief, forbidden) {
					t.Errorf("the design brief contains %q: %q", forbidden, brief)
				}
			}
			for _, want := range []string{
				"read-only",
				"design crew's conventions",
				"corex agent summon architect --council --cwd " + dir + " --grant ",
				"--kind brainstorm",
				"`spec.md`", "`NN-<slug>.md`", "never in the repository",
				"lint_goal.py",
				"Close and report exactly as the conventions' Close and Report steps say",
				"corex epic handback @",
				"--artifact spec.md=@<draft dir>/spec.r<N>.md", "`spec.md` is the last round's snapshot",
				"corex epic progress",
				goal,
			} {
				if !strings.Contains(brief, want) {
					t.Errorf("the design brief lacks %q: %q", want, brief)
				}
			}
		})
	}
	// Without a contract the brief carries the user's words.
	if b := designBrief(epicGrant{asked: "pick a queue"}, "/repo"); !strings.Contains(b, "pick a queue") || strings.Contains(b, "/goal") {
		t.Errorf("brief on the user's words: %q", b)
	}
	// Every other crew's lead still runs the goal without a /goal prefix.
	if b := leadBrief(epicGrant{goal: "/g.md"}, "dev", "/repo"); !strings.HasPrefix(b, "Load skill run-goal") {
		t.Errorf("a dev lead's brief: %q", b)
	}
}

// The design crew's conventions are the one copy of the closing-round and
// report rules: the design lead's brief names their steps and restates none
// of them, so the two cannot drift (they had, between team-conventions.md
// and this brief). Each rule below is checked to be in the conventions, so
// the list cannot go stale while the brief stays clean.
func TestDesignBriefDefersCloseRulesToTheConventions(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	conv, ok, err := crew.Load("").Conventions(designCrew)
	if err != nil || !ok {
		t.Fatalf("design conventions: ok=%v err=%v", ok, err)
	}
	for _, step := range strings.Split(designCloseSteps, " and ") {
		if !regexp.MustCompile(`(?m)^\d+\. ` + regexp.QuoteMeta(step) + `\. `).MatchString(conv.Text) {
			t.Errorf("the brief points at the conventions' %q step, but they number no such step", step)
		}
	}
	for _, b := range []string{
		designBrief(epicGrant{goal: "/g/brief.md"}, "/repo"),
		designBrief(epicGrant{piped: true}, "/repo"),
		designBrief(epicGrant{asked: "pick a queue"}, "/repo"),
	} {
		if !strings.Contains(b, designCloseSteps) {
			t.Errorf("the design brief does not point at the conventions' %s steps: %q", designCloseSteps, b)
		}
		for _, rule := range []string{
			"sign-off", "dissent of at most five lines", "located factual error", "After three revisions", "opens no revision and blocks no sign-off", "restarts the count as a new draft",
			"never edited after", "no `--labels done`", "known defect", "contested splits", "message ID",
		} {
			if !strings.Contains(conv.Text, rule) {
				t.Errorf("the conventions no longer say %q; update this list", rule)
			}
			if strings.Contains(b, rule) {
				t.Errorf("the design brief restates the conventions' rule %q: %q", rule, b)
			}
		}
		if strings.Contains(b, "sha256") {
			t.Errorf("the design brief still asks for a sha256: %q", b)
		}
	}
}
