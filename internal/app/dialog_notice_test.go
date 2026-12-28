package app

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
)

func asksFor(msg string, at time.Time) rex.Status {
	return rex.Status{State: "blocked", Kind: "permission", Msg: msg, UpdatedAt: at}
}

// A permission or trust dialog, the lead's or another agent's, is told to the
// user alone, once it stands for DialogStands, by one notice that leads to its
// pane and holds nothing of the command.
func TestADialogIsToldToTheUserAlone(t *testing.T) {
	const command = "approve Bash: rm -rf /srv/hunter2"
	for name, c := range map[string]struct {
		block  string
		status rex.Status
		screen string
		want   string
	}{
		"a peer's permission":      {block, asksFor(command, time.Time{}), "", "codex asks for permission: Bash rm"},
		"the lead's permission":    {"block:g", asksFor(command, time.Time{}), "", "orch-01 asks for permission: Bash rm"},
		"the lead's countdown":     {"block:g", asksFor(command, time.Time{}), claudeAutoBlockDialog, "orch-01 asks for permission: Bash rm"},
		"a trust by its status":    {block, asksFor("Trust this folder?", time.Time{}), "", "codex asks you to trust its folder"},
		"a trust only on a screen": {"block:g", rex.Status{State: "idle"}, "\nDo you trust the files in this folder?\n❯ 1. Yes\n  2. No\nEsc to cancel\n", "orch-01 asks you to trust its folder"},
	} {
		t.Run(name, func(t *testing.T) {
			e, term, orch, s, now, desktop := healthWorld(t)
			panes := noticePanes(&e)
			c.status.UpdatedAt = *now
			term.states = map[string]rex.Status{c.block: c.status}
			if c.screen != "" {
				term.screens = map[string]string{c.block: c.screen}
			}
			e.watchdog(context.Background(), orch, s)
			if len(*desktop) != 0 {
				t.Fatalf("told before it stood: %v", *desktop)
			}
			for _, d := range []time.Duration{core.DialogStands, core.StuckFor, time.Hour} {
				*now = now.Add(d)
				e.watchdog(context.Background(), orch, s)
			}
			who, asks, _ := strings.Cut(c.want, " ")
			if len(*desktop) != 1 || !strings.HasPrefix((*desktop)[0], who) || !strings.HasSuffix((*desktop)[0], asks) {
				t.Fatalf("desktop %q, want one of %s that %s", *desktop, who, asks)
			}
			wantPanes(t, panes, c.block)
			if a, b := inboxOf(t, e, "orch-01"), inboxOf(t, e, "codex"); len(a)+len(b) != 0 {
				t.Errorf("an agent was mailed: lead %v, peer %v", a, b)
			}
			if len(blockedLines(t, e)) != 1 {
				t.Errorf("blocked.log: %v, want one line", blockedLines(t, e))
			}
			if len(term.writes) != 0 || len(term.keys) != 0 {
				t.Errorf("acted: %s keys %v", acted(term), term.keys)
			}
		})
	}
}

// A blocked lead is told to no other family when it waits at a dialog.
func TestALeadsDialogIsToldToNoOtherFamily(t *testing.T) {
	e, term, orch, s, now, desktop := healthWorld(t)
	if err := putSeed(e.Store, seed{Handle: "agy-03", Kind: core.Agy, Server: "unix:///fake.sock", BlockID: "block:c", SessionID: "session:s", WindowID: "window:1", AgentPID: 7, AdoptedAt: e.Now()}); err != nil {
		t.Fatal(err)
	}
	term.windows["block:c"] = "window:1"
	term.states = map[string]rex.Status{"block:g": asksFor("approve Bash: ls", *now)}
	s, err := e.FindSession(context.Background(), "block:g")
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		e.watchdog(context.Background(), orch, s)
		*now = now.Add(core.StuckFor)
	}
	if len(inboxOf(t, e, "agy-03")) != 0 || len(*desktop) != 1 {
		t.Fatalf("agy-03's inbox %v, desktop %v", inboxOf(t, e, "agy-03"), *desktop)
	}
}

// A question that follows a permission at once is a wait of its own: the lead,
// which did not hear of the permission, hears of it as of any question.
func TestAQuestionRightAfterAPermissionReachesTheLead(t *testing.T) {
	e, term, orch, s, now, desktop := healthWorld(t)
	term.states = map[string]rex.Status{block: asksFor("approve Bash: ls", *now)}
	*now = now.Add(core.DialogStands)
	e.watchdog(context.Background(), orch, s)
	term.states[block] = rex.Status{State: "blocked", Kind: "question", UpdatedAt: *now}
	e.watchdog(context.Background(), orch, s)
	*now = now.Add(core.StuckFor - time.Second)
	e.watchdog(context.Background(), orch, s)
	if n := len(inboxOf(t, e, "orch-01")); n != 0 {
		t.Fatalf("the question was told before StuckFor: %d mails", n)
	}
	*now = now.Add(time.Second)
	e.watchdog(context.Background(), orch, s)
	if n := len(inboxOf(t, e, "orch-01")); n != 1 || len(*desktop) != 1 {
		t.Fatalf("lead's mails %d, desktop %v; want one mail of the question and one notice of the permission", n, *desktop)
	}
}

// A notice that could not be shown is tried again at the next look, and one
// that the user turned off is not.
func TestADialogsNoticeIsOwedUntilItIsShown(t *testing.T) {
	for name, c := range map[string]struct {
		refusal error
		tries   int
	}{"failed": {errors.New("no notifier"), 3}, "turned off": {errDesktopOff, 1}} {
		t.Run(name, func(t *testing.T) {
			e, term, orch, s, now, _ := healthWorld(t)
			tries := 0
			e.Notify = func(Location, string, string) error {
				if tries++; tries < 3 {
					return c.refusal
				}
				return nil
			}
			term.states = map[string]rex.Status{block: asksFor("approve Bash: ls", *now)}
			for range 5 {
				*now = now.Add(core.DialogStands)
				e.watchdog(context.Background(), orch, s)
			}
			if tries != c.tries || len(blockedLines(t, e)) != 1 {
				t.Fatalf("%d tries, blocked.log %v; want %d and one line", tries, blockedLines(t, e), c.tries)
			}
		})
	}
}

// followed is an Epic whose watcher's follower runs, with nothing else looking:
// report has a block of it report a status, and notices waits until there are
// want of them and no more come.
type followed struct {
	t       *testing.T
	e       Env
	term    *fakeTerm
	mu      sync.Mutex
	shown   []string
	reports chan rex.StatusReport
}

func followWorld(t *testing.T, role string) *followed {
	t.Helper()
	e, term, orch, _, _, _ := healthWorld(t)
	f := &followed{t: t, e: e, term: term, reports: make(chan rex.StatusReport)}
	term.reports, term.states = f.reports, map[string]rex.Status{}
	f.e.Now = time.Now
	f.e.timings.dialogStands = 200 * time.Millisecond
	f.e.Notify = func(pane Location, _, text string) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.shown = append(f.shown, pane.Block+": "+text)
		return nil
	}
	if role != "" {
		r := seedOf(recordNamed(t, e, "codex"))
		r.Role = role
		plant(t, e, r)
	}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.e.followDialogs(ctx, core.SessionKey{Server: orch.Server, SessionID: orch.SessionID})
	}()
	t.Cleanup(func() { stop(); <-done })
	return f
}

func (f *followed) report(st rex.Status) {
	f.t.Helper()
	st.UpdatedAt = time.Now()
	f.term.mu.Lock()
	f.term.states[block] = st
	f.term.mu.Unlock()
	select {
	case f.reports <- rex.StatusReport{Block: block, State: st.State, At: st.UpdatedAt}:
	case <-time.After(5 * time.Second):
		f.t.Fatal("nobody follows the reports")
	}
}

func (f *followed) notices(want int) []string {
	f.t.Helper()
	read := func() []string {
		f.mu.Lock()
		defer f.mu.Unlock()
		return slices.Clone(f.shown)
	}
	for end := time.Now().Add(5 * time.Second); len(read()) < want && time.Now().Before(end); {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(2 * f.e.timings.dialogStands)
	if got := read(); len(got) != want {
		f.t.Fatalf("notices %q, want %d", got, want)
	}
	return read()
}

// The follower tells of a dialog with no look of the watchdog.
func TestAReportedDialogIsTold(t *testing.T) {
	f := followWorld(t, "")
	f.report(rex.Status{State: "working"})
	f.report(asksFor("approve Bash: ls", time.Time{}))
	if got := f.notices(1); !strings.HasPrefix(got[0], block+": codex") {
		t.Fatalf("notice %q", got)
	}
}

// An agent the lead does not supervise waits for the user as any other.
func TestAConsultantsReportedDialogIsTold(t *testing.T) {
	f := followWorld(t, core.ConsultantRole)
	f.report(asksFor("approve Bash: ls", time.Time{}))
	f.notices(1)
}

// A dialog that goes away by itself before it stood long enough is not told,
// and leaves no episode.
func TestADialogThatGoesAwayByItselfIsNotTold(t *testing.T) {
	f := followWorld(t, "")
	f.report(asksFor("approve Bash: ls", time.Time{}))
	time.Sleep(f.e.timings.dialogStands / 4)
	f.report(rex.Status{State: "working"})
	f.notices(0)
	if mark, err := f.e.Store.HealthMark(block); err != nil || !mark.BlockedSince.IsZero() {
		t.Fatalf("mark %+v %v", mark, err)
	}
}

// Two dialogs that ask for the same, with a moment of work between them that no
// look saw, are two; one that its harness reports again as it was is one.
func TestTheNextDialogInAPaneIsToldAgain(t *testing.T) {
	f := followWorld(t, "")
	ask := asksFor("approve Bash: ls", time.Time{})
	f.report(ask)
	f.notices(1)
	f.report(ask)
	f.report(ask)
	f.notices(1)
	f.report(rex.Status{State: "working"})
	f.report(ask)
	f.notices(2)
}

// An agent that the lead does not supervise is looked at for a dialog too, told
// of once with its mail waiting behind it, and for nothing else: a question of
// its stays out of the lead's mail.
func TestAConsultantAtADialogIsToldByTheLooks(t *testing.T) {
	for kind, want := range map[string]int{"permission": 1, "question": 0} {
		e, term, orch, s, now, desktop := healthWorld(t)
		r := seedOf(recordNamed(t, e, "codex"))
		r.Role = core.ConsultantRole
		plant(t, e, r)
		term.states = map[string]rex.Status{block: {State: "blocked", Kind: kind, UpdatedAt: *now}}
		for range 3 {
			*now = now.Add(core.StuckFor)
			e.watchdog(context.Background(), orch, s)
		}
		if len(*desktop) != want || len(blockedLines(t, e)) != want || len(inboxOf(t, e, "orch-01")) != 0 {
			t.Errorf("%s: desktop %v, blocked.log %v, lead's inbox %v; want %d, %d, none", kind, *desktop, blockedLines(t, e), inboxOf(t, e, "orch-01"), want, want)
		}
		// The mail that waits behind the dialog is no second notice of it.
		if want == 0 {
			continue
		}
		if err := amq.Send(context.Background(), e.AMQ, e.Paths.Root(), "orch-01", "codex", "task", "do it"); err != nil {
			t.Fatal(err)
		}
		*now = time.Now()
		for range 2 {
			if err := e.Store.RecordInject("codex", core.Outcome{Progress: core.Deferred, Code: core.CodeAgentBlocked}, *now); err != nil {
				t.Fatal(err)
			}
			*now = now.Add(core.StuckFor + time.Second)
		}
		e.watchdog(context.Background(), orch, s)
		if len(*desktop) != 1 {
			t.Errorf("with mail behind it: desktop %v, want the one notice", *desktop)
		}
	}
}

// A program that reports a state while its trust dialog stands says nothing of
// the dialog, which only the screen shows: it is still the one that was told.
func TestAStatusDoesNotEndADialogOnlyTheScreenShows(t *testing.T) {
	e, term, orch, s, now, desktop := healthWorld(t)
	term.states = map[string]rex.Status{"block:g": {State: "idle", UpdatedAt: *now}}
	term.screens = map[string]string{"block:g": "\nDo you trust the files in this folder?\n❯ 1. Yes\n  2. No\nEsc to cancel\n"}
	for range 3 {
		e.watchdog(context.Background(), orch, s)
		*now = now.Add(core.DialogStands)
		if err := e.dialogOver(context.Background(), "block:g", *now); err != nil {
			t.Fatal(err)
		}
	}
	if len(*desktop) != 1 {
		t.Fatalf("desktop %v, want one", *desktop)
	}
}

// A trust dialog that its harness reports only after the screen showed it, or
// no longer, is still the one that was told.
func TestATrustDialogIsOneWhicheverShowsIt(t *testing.T) {
	e, term, orch, s, now, desktop := healthWorld(t)
	term.screens = map[string]string{"block:g": "\nDo you trust the files in this folder?\n❯ 1. Yes\n  2. No\nEsc to cancel\n"}
	for _, state := range []string{"idle", "blocked", "idle"} {
		st := rex.Status{State: state, UpdatedAt: *now}
		if state == "blocked" {
			st = asksFor("trust this folder", *now)
		} else if err := e.dialogOver(context.Background(), "block:g", *now); err != nil {
			t.Fatal(err)
		}
		term.states = map[string]rex.Status{"block:g": st}
		for range 2 {
			e.watchdog(context.Background(), orch, s)
			*now = now.Add(core.DialogStands)
		}
	}
	if len(*desktop) != 1 {
		t.Fatalf("desktop %v, want one", *desktop)
	}
}

// startingAt is a pane whose agent, not adopted yet, stands at a permission
// dialog, and what the desktop was told of it.
func startingAt(t *testing.T, stands time.Duration) (Env, *fakeTerm, func() int) {
	t.Helper()
	term := &fakeTerm{fgPID: 7}
	e := fixture(t, term)
	e.Now = time.Now
	e.timings.awaitEvery, e.timings.dialogStands = time.Millisecond, stands
	var mu sync.Mutex
	shown := 0
	e.Notify = func(Location, string, string) error {
		mu.Lock()
		defer mu.Unlock()
		shown++
		return nil
	}
	term.states = map[string]rex.Status{block: asksFor("approve Bash: ls", time.Now())}
	term.screens = map[string]string{block: "\nDo you want to proceed?\n"}
	return e, term, func() int { mu.Lock(); defer mu.Unlock(); return shown }
}

// A dialog of an agent that starts is told only once it stood long enough too,
// also when the wait for the start ends meanwhile.
func TestAStartingAgentsDialogMustStand(t *testing.T) {
	for name, c := range map[string]struct {
		goes, waitEnds bool
		want           int
	}{"it goes": {true, false, 0}, "it stays": {false, false, 1}, "it stays past the wait": {false, true, 1}} {
		t.Run(name, func(t *testing.T) {
			e, term, shown := startingAt(t, 400*time.Millisecond)
			if err := unplant(e.Store, "codex"); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			time.AfterFunc(150*time.Millisecond, func() {
				if c.waitEnds {
					cancel()
				}
				if c.goes {
					term.mu.Lock()
					defer term.mu.Unlock()
					term.states = map[string]rex.Status{block: {State: "working", UpdatedAt: time.Now()}}
					term.screens = nil
				}
			})
			if s, err := e.AwaitStartup(ctx, block, core.Codex); err != nil || s.Status != core.StartupBlocked {
				t.Fatalf("startup %+v %v", s, err)
			}
			if shown() != c.want {
				t.Fatalf("%d notices, want %d", shown(), c.want)
			}
		})
	}
}

// An agent that is adopted while the dialog it started at still stands was told
// of already; the next agent in the pane was not.
func TestAnAdoptedAgentKeepsTheDialogItStartedAt(t *testing.T) {
	e, term, shown := startingAt(t, time.Millisecond)
	rec := recordNamed(t, e, "codex")
	seen := seedOf(rec)
	if err := unplant(e.Store, "codex"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.AwaitStartup(context.Background(), block, core.Codex); err != nil || shown() != 1 {
		t.Fatalf("%v, %d notices, want one", err, shown())
	}
	rec = plant(t, e, seen)
	look := func() {
		t.Helper()
		if err := e.blocked(context.Background(), rec, Session{}, e.Rex, rec); err != nil {
			t.Fatal(err)
		}
	}
	look()
	look()
	if shown() != 1 {
		t.Fatalf("%d notices after its adoption, want the one", shown())
	}
	term.states = map[string]rex.Status{block: asksFor("approve Bash: ls", time.Now())}
	time.Sleep(5 * time.Millisecond)
	if err := unplant(e.Store, "codex"); err != nil {
		t.Fatal(err)
	}
	term.fgPID = 8
	if _, err := e.AwaitStartup(context.Background(), block, core.Codex); err != nil || shown() != 2 {
		t.Fatalf("%v, %d notices, want the next agent's too", err, shown())
	}
}

// A look that read a dialog before it went, and tells after, tells nothing.
func TestADialogReadBeforeItWentIsNotTold(t *testing.T) {
	e, term, orch, s, now, desktop := healthWorld(t)
	at := *now
	term.states = map[string]rex.Status{block: asksFor("approve Bash: ls", at)}
	*now = now.Add(core.DialogStands)
	e.watchdog(context.Background(), orch, s)
	if err := e.dialogOver(context.Background(), block, at.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	e.watchdog(context.Background(), orch, s)
	if len(*desktop) != 1 {
		t.Fatalf("desktop %v, want the dialog told once", *desktop)
	}
}

// The session's watcher follows the reports beside its looks, and stops with
// them.
func TestTheWatcherFollowsTheReports(t *testing.T) {
	e, term, key := watcherWorld(t)
	was := watchEvery
	watchEvery = time.Minute // one look, at the start
	t.Cleanup(func() { watchEvery = was })
	w := recordOf(t, e, "codex-03")
	shown := make(chan string, 4)
	e.Now = time.Now
	e.timings.dialogStands = 50 * time.Millisecond
	e.Notify = func(pane Location, _, _ string) error { shown <- pane.Block; return nil }
	term.mu.Lock()
	term.reports = make(chan rex.StatusReport)
	term.mu.Unlock()
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- e.WatchSession(ctx, key) }()
	defer func() {
		stop()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("the watcher did not end")
		}
	}()
	at := time.Now()
	term.mu.Lock()
	term.states = map[string]rex.Status{w.BlockID: asksFor("approve Bash: ls", at)}
	term.mu.Unlock()
	select {
	case term.reports <- rex.StatusReport{Block: w.BlockID, State: "blocked", At: at}:
	case <-time.After(5 * time.Second):
		t.Fatal("the watcher follows no reports")
	}
	select {
	case got := <-shown:
		if got != w.BlockID {
			t.Fatalf("the notice leads to %s, want %s", got, w.BlockID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no notice")
	}
}

// An agent that waits at a permission dialog for long is not hung: its open
// call waits for the user.
func TestAnAgentAtADialogIsNotCalledHung(t *testing.T) {
	for state, want := range map[string]int{"working": 1, "blocked": 0} {
		e, term, orch, s, now, _ := healthWorld(t)
		writeRollout(t, e.TranscriptHome, codexCall)
		called := time.Date(2026, 11, 10, 1, 0, 0, 0, time.UTC)
		*now = called.Add(core.StalledFor + time.Minute)
		term.states = map[string]rex.Status{block: {State: state, Kind: map[string]string{"blocked": "permission"}[state], UpdatedAt: called}}
		e.watchdog(context.Background(), orch, s)
		if got := inboxOf(t, e, "orch-01"); len(got) != want {
			t.Errorf("%s: the lead has %d mails, want %d", state, len(got), want)
		}
	}
}

// A started agent that stops at a dialog before it is adopted is told of once,
// however often its start is awaited.
func TestAnAgentThatStartsAtADialogIsToldOnce(t *testing.T) {
	for name, c := range map[string]struct {
		status rex.Status
		screen string
		want   core.StartupStatus
		text   string
	}{
		"trust":      {rex.Status{State: "blocked", Kind: "permission", Msg: "trust this folder"}, "\nYes, I trust this folder\n", core.StartupTrust, "A new claude asks you to trust its folder"},
		"permission": {asksFor("approve Bash: ls", time.Time{}), "\nDo you want to proceed?\n", core.StartupBlocked, "A new claude asks for permission: Bash ls"},
		"sign-in":    {rex.Status{State: "blocked", Kind: "auth"}, "\nSign in\n", core.StartupBlocked, ""},
	} {
		t.Run(name, func(t *testing.T) {
			term := &fakeTerm{fgPID: 7}
			e := fixture(t, term)
			e.timings.awaitEvery, e.timings.dialogStands = time.Millisecond, time.Millisecond
			e.Now = time.Now
			var shown []string
			e.Notify = func(pane Location, _, text string) error {
				shown = append(shown, pane.Block+": "+text)
				return nil
			}
			c.status.UpdatedAt = e.Now()
			term.states = map[string]rex.Status{"block:new": c.status}
			term.screens = map[string]string{"block:new": c.screen}
			for range 2 {
				s, err := e.AwaitStartup(context.Background(), "block:new", core.Claude)
				if err != nil || s.Status != c.want {
					t.Fatalf("startup %+v %v, want %s", s, err, c.want)
				}
			}
			var want []string
			if c.text != "" {
				want = []string{"block:new: " + c.text}
			}
			if !slices.Equal(shown, want) {
				t.Fatalf("notices %q, want %q", shown, want)
			}
			if mark, err := e.Store.HealthMark("block:new"); err != nil || mark.BlockedTold != (c.text != "") {
				t.Fatalf("mark %+v %v", mark, err)
			}
		})
	}
}

// Where no watcher tells of dialogs, mail that a dialog holds up is what the
// user's desktop hears of: of one that counts down to a refusal as of any other,
// since the user can answer it until then. A user told of the dialog itself
// hears no more.
func TestMailHeldUpByADialogIsToldWhateverTheDialog(t *testing.T) {
	for name, c := range map[string]struct {
		screen string
		told   bool
		want   int
	}{
		"a dialog that counts down":          {claudeAutoBlockDialog, false, 1},
		"a dialog that stays":                {"\nDo you want to proceed?\n❯ 1. Yes\n  2. No\nEsc to cancel\n", false, 1},
		"one that counts down, told already": {claudeAutoBlockDialog, true, 0},
	} {
		t.Run(name, func(t *testing.T) {
			e, term, _, _, now := stuckWorld(t, "", "blocked", false)
			var shown []string
			e.Notify = func(_ Location, _, text string) error { shown = append(shown, text); return nil }
			s := seedOf(recordNamed(t, e, "codex"))
			s.Kind = core.Claude
			plant(t, e, s)
			rec := recordNamed(t, e, "codex")
			term.states = map[string]rex.Status{block: {State: "blocked", Kind: "permission"}}
			term.screens = map[string]string{block: c.screen}
			for _, at := range []time.Time{now.Add(-40 * time.Second), now.Add(-10 * time.Second)} {
				must(t, e.Store.RecordInject("codex", core.Outcome{Progress: core.Deferred, Code: core.CodeAgentBlocked}, at))
			}
			if c.told {
				must(t, e.Store.PutHealthMark(block, store.HealthMark{BlockedSince: now.Add(-time.Minute), BlockedOn: "status:1", BlockedTold: true, BlockedBy: turnKey(rec)}))
			}
			for range 2 {
				must(t, e.watchStuckDelivery(context.Background(), agent{}, rec, e.Paths.Root(), nil))
			}
			if len(shown) != c.want {
				t.Errorf("the desktop heard %q, want %d", shown, c.want)
			}
		})
	}
}

// Mail that was held up before the dialog came is due at the first look at it,
// before the dialog has stood. The user still hears of the dialog once,
// whichever way sees it first.
func TestADialogThatHoldsUpMailIsToldOnce(t *testing.T) {
	const stays = "\nDo you want to proceed?\n❯ 1. Yes\n  2. No\nEsc to cancel\n"
	for name, c := range map[string]struct {
		screen string
		held   []string // what held the mail up, 40 s and 10 s ago
	}{
		"one that counts down":                    {claudeAutoBlockDialog, []string{core.CodeAgentBlocked, core.CodeAgentBlocked}},
		"one that stays":                          {stays, []string{core.CodeAgentBlocked, core.CodeAgentBlocked}},
		"one that counts down after a hidden box": {claudeAutoBlockDialog, []string{core.CodeBoxNotFound, core.CodeAgentBlocked}},
		"one that stays after a hidden box":       {stays, []string{core.CodeBoxNotFound, core.CodeAgentBlocked}},
		"one that came since the last try":        {stays, []string{core.CodeBoxNotFound, core.CodeBoxNotFound}},
	} {
		t.Run(name, func(t *testing.T) {
			e, term, orch, s, now := stuckWorld(t, "", "blocked", false)
			var shown []string
			e.Notify = func(_ Location, _, text string) error { shown = append(shown, text); return nil }
			p := seedOf(recordNamed(t, e, "codex"))
			p.Kind, p.Role = core.Claude, core.ConsultantRole
			plant(t, e, p)
			term.states = map[string]rex.Status{block: asksFor("approve Bash: pwd", *now)}
			term.screens = map[string]string{block: c.screen}
			for i, at := range []time.Time{now.Add(-40 * time.Second), now.Add(-10 * time.Second)} {
				must(t, e.Store.RecordInject("codex", core.Outcome{Progress: core.Deferred, Code: c.held[i]}, at))
			}
			for range 3 {
				e.watchdog(context.Background(), orch, s)
				*now = now.Add(core.DialogStands)
			}
			if len(shown) != 1 || !strings.HasSuffix(shown[0], "asks for permission: Bash pwd") {
				t.Errorf("the desktop heard %q, want the dialog once", shown)
			}
		})
	}
}
