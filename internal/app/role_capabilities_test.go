package app

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
)

// roleOutcome is what an agent of one role gets, observed through the
// adapter's own paths, for each question the role answers: admission (what
// the agent does to its session's host facts), roster, announcements,
// supervision, close-time unrest, permitted actions, and startup guidance.
type roleOutcome struct {
	// Host facts of a session with no policy and only this agent live.
	hub, epic, conflictBesidePersonal                             bool
	intendsPersonal, personalAdmittedBeside, workerAdmittedBeside bool
	// Roster and announcements.
	listed, mate, arrivalNoted, departureMailed, departureHeard, leftNoteSent, leftNoteHeard bool
	// Crew work: the crew it is briefed in, error routing, and stand-in.
	crewBriefed, errorPeer, standIn, holdsCrewClaim bool
	// Supervision and close-time unrest.
	supervised, unrestCounted bool
	// Permitted actions and placement.
	summonRefused, retireRefused, ownTab, takesWorkerPlace bool
	// Startup guidance.
	mailsAnyone, peersPointer, matesTold bool
}

// TestRoleCapabilitiesPreserveBehavior pins, per role, what the role
// capability refactor must keep: admission, roster, announcements,
// supervision, unrest, actions, and guidance for personal, narrator,
// orchestrator, implementer, reviewer, a custom role, and an unlabelled
// agent, as on f7382c1. RoleNone classifies admission only: an unlabelled
// agent makes its session no Epic's, and keeps every other answer a
// worker's (OWL-37 goal 03).
func TestRoleCapabilitiesPreserveBehavior(t *testing.T) {
	worker := roleOutcome{
		epic: true, conflictBesidePersonal: true, workerAdmittedBeside: true,
		listed: true, mate: true, arrivalNoted: true, departureMailed: true, departureHeard: true, leftNoteSent: true, leftNoteHeard: true,
		crewBriefed: true, errorPeer: true, standIn: true, holdsCrewClaim: true,
		supervised: true, unrestCounted: true,
		takesWorkerPlace: true,
		mailsAnyone:      true, peersPointer: true, matesTold: true,
	}
	plain := worker
	plain.epic = false
	want := map[string]roleOutcome{
		core.PersonalRole: {
			hub: true, intendsPersonal: true, personalAdmittedBeside: true,
			summonRefused: true, retireRefused: true, ownTab: true,
		},
		// A Coordinator is a personal agent by another name.
		core.CoordinatorRole: {
			hub: true, intendsPersonal: true, personalAdmittedBeside: true,
			summonRefused: true, retireRefused: true, ownTab: true,
		},
		"implementer": worker,
		"reviewer":    worker,
		"translator":  worker, // a custom role
		"":            plain,  // an unlabelled agent
	}
	for role, w := range want {
		name := role
		if name == "" {
			name = "unlabelled"
		}
		t.Run(name, func(t *testing.T) {
			if got := observeRole(t, role); got != w {
				t.Errorf("role %q:\n got  %+v\n want %+v", role, got, w)
			}
		})
	}
}

// observeRole observes an agent of role through each path that asks what
// the role is.
func observeRole(t *testing.T, role string) roleOutcome {
	t.Helper()
	var o roleOutcome
	ctx := context.Background()
	const session = "session:s"
	now := time.Date(2026, 11, 10, 3, 0, 0, 0, time.UTC)
	term := &fakeTerm{state: "idle", windows: map[string]string{"block:r": "window:1", "block:m": "window:1", "block:o": "window:1"}}
	e := realAmqEnv(t, term)
	e.Now = func() time.Time { return now }
	e.TranscriptHome = t.TempDir()
	e.Notify = func(Location, string, string) error { return nil }
	subject := seed{Handle: "pi-01", Kind: core.Pi, Server: fakeServer, BlockID: "block:r", SessionID: session, WindowID: "window:1", AgentPID: os.Getpid(), Role: role, AdoptedAt: now}
	mate := seed{Handle: "pi-02", Kind: core.Pi, Server: fakeServer, BlockID: "block:m", SessionID: session, WindowID: "window:1", AgentPID: os.Getpid(), Role: "implementer", AdoptedAt: now}
	add(t, e, subject)
	recs, err := e.agents()
	if err != nil {
		t.Fatal(err)
	}

	// Admission: the session's host facts with only the subject live.
	f, _, err := e.sessionFacts(core.SessionKey{Server: fakeServer, SessionID: session}, recs, "nobody")
	if err != nil {
		t.Fatal(err)
	}
	o.hub, o.epic = f.Hub(), f.Epic()
	o.intendsPersonal = core.IntendedRole(f, core.RoleNone, false, false, true) == core.PersonalRole && f.Hub()
	o.personalAdmittedBeside = core.AdmitRole(f, "", core.PersonalRole) == ""
	o.workerAdmittedBeside = core.AdmitRole(f, "", "implementer") == ""
	o.conflictBesidePersonal = withSelf(f, core.PersonalRole).Conflict()

	// Actions and placement.
	o.summonRefused = core.GuardSummoner(role).Refused
	o.ownTab = splitRefused(t, e, "pi-01")
	if role != "" && splitRefused(t, e, role) != o.ownTab {
		t.Errorf("a %q agent takes its own tab by handle %v, by role %v", role, o.ownTab, !o.ownTab)
	}
	caller := seed{Handle: "pi-09", Kind: core.Pi, Server: fakeServer, BlockID: "block:o", SessionID: session, WindowID: "window:1", AgentPID: os.Getpid(), AdoptedAt: now}
	add(t, e, caller)
	_, err = e.retireTarget(recordOf(t, e, "pi-09"), "pi-01")
	o.retireRefused = err != nil
	if err := e.Store.PutSummon("tok", store.Summon{Parent: "pi-09", For: role, Session: session, At: now}); err != nil {
		t.Fatal(err)
	}
	pending, err := e.Store.PendingSummons(session, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Store.DeleteSummon("tok"); err != nil {
		t.Fatal(err)
	}
	if err := unplant(e.Store, "pi-09"); err != nil {
		t.Fatal(err)
	}
	o.takesWorkerPlace = pending == 1
	s := Session{server: fakeServer, id: session, windowOf: map[string]string{"block:r": "window:1", "block:m": "window:1"}}

	// Startup guidance.
	n := core.SessionNotice("pi-01", role, "/x/corex", "")
	o.mailsAnyone = strings.Contains(n, "mail send --to <handle>")
	o.peersPointer = strings.Contains(n, "skill show session")

	// Roster and announcements, with an ordinary mate beside it.
	add(t, e, mate)
	sess, err := e.FindSession(ctx, "block:m")
	if err != nil {
		t.Fatal(err)
	}
	e.joinSession(ctx, recordOf(t, e, "pi-01"), rex.Block{ID: "block:r", WindowID: "window:1", SessionID: session}, mustAgents(t, e), true)
	arrival, err := e.Store.TakeWindowNotes("pi-02")
	if err != nil {
		t.Fatal(err)
	}
	o.arrivalNoted = slices.ContainsFunc(arrival, func(n string) bool { return strings.Contains(n, "pi-01") })
	agents, err := e.SessionAgents(sess, false)
	if err != nil {
		t.Fatal(err)
	}
	o.listed = slices.Contains(handlesOf(agents), "pi-01")
	if all, _ := e.SessionAgents(sess, true); !slices.Contains(handlesOf(all), "pi-01") {
		t.Errorf("agent list --all leaves out a %q agent", role)
	}
	peer := core.Peer{Handle: "pi-01", Kind: core.Pi, Role: role, Block: "block:r"}
	lead := core.Peer{Handle: "pi-03", Kind: core.Pi, Role: implementerRole, Block: "block:o", Lead: true}
	windowOf := map[string]string{"block:r": "window:1", "block:m": "window:1"}
	o.mate = slices.ContainsFunc(core.SessionMates("block:m", windowOf, []core.Peer{peer}), func(p core.Peer) bool { return p.Handle == "pi-01" })
	to, _, _ := core.DepartureMail(peer, session, []core.Peer{lead})
	o.departureMailed = len(to) > 0
	asLead := peer
	asLead.Lead = true
	to, _, _ = core.DepartureMail(core.Peer{Handle: "pi-02", Kind: core.Pi, Role: "implementer", Block: "block:m"}, session, []core.Peer{asLead})
	o.departureHeard = slices.Contains(to, core.Handle("pi-01"))
	e.leaveSession(ctx, recordOf(t, e, "pi-01"))
	notes, err := e.Store.TakeWindowNotes("pi-02")
	if err != nil {
		t.Fatal(err)
	}
	o.leftNoteSent = len(notes) > 0
	e.leaveSession(ctx, recordOf(t, e, "pi-02"))
	notes, err = e.Store.TakeWindowNotes("pi-01")
	if err != nil {
		t.Fatal(err)
	}
	o.leftNoteHeard = len(notes) > 0
	parts := e.identityParts(ctx, Adoption{Agent: recordOf(t, e, "pi-01"), Mates: []core.Peer{peerOf(recordOf(t, e, "pi-02"))}}, "")
	o.matesTold = strings.Contains(parts.Mates, "pi-02")

	// Crew work.
	if err := e.Store.PutSessionCrew(session, store.SessionCrew{Crew: "pair", ClaimedBy: "pi-02", ClaimedAt: now}); err != nil {
		t.Fatal(err)
	}
	o.crewBriefed = e.sessionCrew(session, role) == "pair"
	recs, err = e.agents()
	if err != nil {
		t.Fatal(err)
	}
	o.holdsCrewClaim = e.sessionCrewClaim("pi-02", core.SessionKey{Server: fakeServer, SessionID: session}, "review", recs, true) != nil
	peers, _, _ := e.sessionPeersForError(recordOf(t, e, "pi-02"))
	o.errorPeer = slices.ContainsFunc(peers, func(p core.Peer) bool { return p.Handle == "pi-01" })
	orch := recordOf(t, e, "pi-02")
	orch.Kind = core.Claude
	other, ok := e.otherFamily(s, orch, orch)
	o.standIn = ok && other.Handle == "pi-01"

	// Close-time unrest: the subject works, the mate rests.
	term.mu.Lock()
	term.states = map[string]rex.Status{"block:r": {State: "working"}}
	term.mu.Unlock()
	busy, err := e.unsettled(ctx, term, core.SessionKey{Server: fakeServer, SessionID: session})
	if err != nil {
		t.Fatal(err)
	}
	o.unrestCounted = slices.ContainsFunc(busy, func(b string) bool { return strings.HasPrefix(b, "pi-01:") })

	// Supervision: the subject waits at a question, which is the lead's to hear
	// of; the watchdog starts an episode only for an agent it supervises. (A
	// permission is the user's to hear of, whatever the role.)
	term.mu.Lock()
	term.states = map[string]rex.Status{"block:r": {State: "blocked", Kind: "question"}}
	term.mu.Unlock()
	e.watchdog(ctx, orch, s)
	mark, err := e.Store.HealthMark("block:r")
	if err != nil {
		t.Fatal(err)
	}
	o.supervised = !mark.BlockedSince.IsZero()
	return o
}

// splitRefused reports whether a dry-run --split summon of target (a
// handle or a role), by a caller in a session of its own, is refused for
// sharing a worker's tab.
func splitRefused(t *testing.T, e Env, target string) bool {
	t.Helper()
	term := e.Rex.(*fakeTerm)
	term.mu.Lock()
	term.windows["block:x"] = "window:x"
	if term.sessions == nil {
		term.sessions = map[string]string{}
	}
	term.sessions["window:x"] = "session:x"
	term.mu.Unlock()
	add(t, e, seed{Handle: "pi-08", Kind: core.Pi, Server: fakeServer, BlockID: "block:x", SessionID: "session:x", WindowID: "window:x", AgentPID: os.Getpid(), AdoptedAt: e.Now()})
	defer func() {
		if err := unplant(e.Store, "pi-08"); err != nil {
			t.Fatal(err)
		}
		term.mu.Lock()
		delete(term.windows, "block:x")
		term.mu.Unlock()
	}()
	res := summon(t, e, Location{Block: "block:x"}, target, func(r *SummonRequest) { r.Split, r.DryRun, r.Asked = true, true, "split one" })
	return res.Action == "refused" && strings.Contains(res.Reason, "never shares a worker's tab")
}

func mustAgents(t *testing.T, e Env) []agent {
	t.Helper()
	recs, err := e.agents()
	if err != nil {
		t.Fatal(err)
	}
	return recs
}

// A recorded policy decides the host mode as the store reads it: a legacy
// policy without a kind is an Epic's (no personal agent starts beside it),
// a Hub's is a Hub's, and a session with none is neither.
func TestRoleCapabilitiesPreserveBehaviorLegacyPolicy(t *testing.T) {
	e := realAmqEnv(t, &fakeTerm{})
	write := func(session, body string) {
		path := filepath.Join(e.Paths.SessionDir(session), "policy.json")
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("session:legacy", `{"session_id":"session:legacy","created_at":"2026-11-15T00:00:00Z"}`)
	write("session:hub", `{"kind":"hub","session_id":"session:hub","created_at":"2026-11-15T00:00:00Z"}`)
	for session, w := range map[string]struct{ hub, epic, auto bool }{
		"session:legacy": {epic: true},
		"session:hub":    {hub: true, auto: true},
		"session:none":   {auto: true},
	} {
		f, _, err := e.sessionFacts(core.SessionKey{Server: fakeServer, SessionID: session}, nil, "nobody")
		if err != nil {
			t.Fatal(err)
		}
		auto := core.IntendedRole(f, core.RoleNone, false, false, true) == core.PersonalRole
		if f.Hub() != w.hub || f.Epic() != w.epic || auto != w.auto {
			t.Errorf("%s: facts %+v hub %v epic %v auto %v, want %+v", session, f, f.Hub(), f.Epic(), auto, w)
		}
		if reason := core.AdmitRole(f, "", core.PersonalRole); (reason == core.ReasonNoPersonal) != w.epic {
			t.Errorf("%s: personal admission %q", session, reason)
		}
	}
}
