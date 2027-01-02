package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
	"github.com/loaful/corex/internal/trust"
)

// A project with a Coordinator has one opened when work waits there and
// nobody is there, and what became of a task goes back to its asker (projecttask.go).
// The keeper of the Hub does both: one process at a time per Hub directory,
// started by whatever may owe it work (an entry nobody can hear, a task, an
// appointment), which reads what is owed from the records, does it, and ends. It
// stays while a task may still become late, since no other process runs then.
// Nobody hands it anything, so a crash at any step leaves the rest to the next
// one, and no command holds a lock while an agent starts.

const (
	// openingsAtOnce is how many Coordinators of a Hub start at the same time;
	// the others wait their turn.
	openingsAtOnce = 2
	// openingFor bounds the wait for an opened agent to be adopted. One that
	// comes later still takes the project.
	openingFor = 90 * time.Second
	// openingAnswer bounds how long a command waits to say what came of it.
	openingAnswer = 45 * time.Second
	// openingSlack is what an opening takes beside the wait for its agent; one
	// under way for longer has lost its keeper.
	openingSlack = 30 * time.Second
)

// Why no Coordinator was opened (CoordinatorView.Reason), beside the trust
// preflight's own reasons and those of core.Startup.
const (
	reasonNoHubSession   = "no_hub_session"
	reasonStartFailed    = "start_failed"
	reasonOutcomeUnknown = "outcome_unknown"
	reasonInforms        = "informs"
	reasonKeptBefore     = "kept_before"
)

func (e Env) openingWindow() time.Duration { return cmp.Or(e.timings.openingFor, openingFor) }

// openingWork is a Coordinator to open: in the project of appointment, because of
// entries, the inbox entries nobody can hear, or of want, the user's word.
type openingWork struct {
	appointment store.Appointment
	want        *store.ProjectWant
	entries     []store.HubInboxEntry
}

func (w openingWork) project() core.Project { return w.appointment.Project }

// covers is the last entry the work is for, 0 for none.
func (w openingWork) covers() int64 {
	if len(w.entries) == 0 {
		return 0
	}
	return w.entries[len(w.entries)-1].Seq
}

// since orders work: the user's word and the longest wait first.
func (w openingWork) since() time.Time {
	if w.want != nil {
		return w.want.At
	}
	return w.entries[0].At
}

// server is the Rex server an Epic among the entries runs on, where alone its
// owner hears of it; "" when any will do.
func (w openingWork) server() string {
	for _, x := range w.entries {
		if s := x.HubKey.Server(); s != "" {
			return s
		}
	}
	return ""
}

// callsFor is the project whose Coordinator x asks something of: a message that
// wants an answer, a hand-back, an attention entry, a question of an open Epic
// of the project, or the control plane's revision of its grant (a revision
// edge: the Coordinator reads the head and passes it on). ok is false for
// every other entry, which opens nobody.
func (e Env) callsFor(x store.HubInboxEntry) (d core.Project, ok bool, err error) {
	switch x.Kind {
	case store.InboxMessage:
		d = messageOwner(x).Project
		return d, !d.IsZero() && x.InReplyTo == 0 && !x.Informs, nil
	case store.InboxAmendment:
		if x.AmendState != store.AmendApproved || x.GrantRevision <= 0 {
			return d, false, nil
		}
	case store.InboxHandBack, store.InboxAttention:
		if b, _ := hubBell(x.Kind, x.Subject, x.AmendState); b != bellRing || isAnswer(x) || e.ringSuppression(x) != "" {
			return d, false, nil
		}
	default:
		return d, false, nil
	}
	if st, err := e.epicStateOf(x.Epic); err != nil || st != epicOpen {
		return d, false, err
	}
	owner, err := e.ownerOf(x.HubKey, x.Epic)
	return owner.Project, err == nil && !owner.Project.IsZero(), err
}

// opensCoordinator reports whether a Coordinator is, or is being, opened for x,
// which nobody can hear now.
func (e Env) opensCoordinator(x store.HubInboxEntry) (bool, error) {
	if e.StartProjectKeeper == nil {
		return false, nil
	}
	d, ok, err := e.callsFor(x)
	if err != nil || !ok {
		return false, err
	}
	a, stands, err := e.appointed(d)
	if err != nil || !stands || x.Seq <= a.SinceSeq {
		return false, err
	}
	o, _, err := e.Store.ProjectOpening(d)
	return err == nil && (o.Takes(x.Seq) || o.UnderWay(x.Seq)), err
}

// startProjectKeeper starts KeepProjects for the Hub directory hub. When it cannot,
// what it would have opened is given up, so that the user hears of it instead.
func (e Env) startProjectKeeper(ctx context.Context, hub string) {
	if e.StartProjectKeeper == nil {
		return
	}
	failed := e.StartProjectKeeper(hub)
	if failed == nil {
		return
	}
	fmt.Fprintf(Diagnostics, "the projects of %s: %v\n", hub, failed)
	owed, err := e.owedOpenings(ctx, hub)
	for _, w := range owed {
		err = errors.Join(err, e.refuseOpening(ctx, w, openingPlan{}, notOpened{reason: reasonStartFailed, detail: failed.Error()}))
	}
	if err != nil {
		fmt.Fprintf(Diagnostics, "give up what the projects of %s owe: %v\n", hub, err)
	}
}

// spawnProjectKeeper starts KeepProjects for hub in a process of its own
// (`corex __internal desk-keep <dir>`).
func (e Env) spawnProjectKeeper(hub string) error { return e.spawnInternal(KeepVerb, hub) }

// KeepVerb names the keeper's process. A project was a desk when it got the
// name, and a process of that time still starts it from the corex installed now.
const KeepVerb = "desk-keep"

// KeepProjects opens every Coordinator that the projects of the Hub directory hub owe,
// says what is owed to the askers of their tasks, and returns once nothing is and no
// task waits for a Coordinator that runs. One keeper runs at a time and one waits
// for it: any other has nothing to add, and returns.
func (e Env) KeepProjects(ctx context.Context, hub string) error {
	// Its own state directory may be gone, as a test's is: it makes none anew.
	if _, err := os.Stat(e.Paths.Home); err != nil {
		return err
	}
	unlock, mine, err := e.becomeKeeper(ctx, hub)
	if err != nil {
		if errors.Is(err, context.Canceled) && ctx.Err() == nil {
			return nil
		}
		return err
	}
	defer unlock()
	if err := e.settleLostOpenings(ctx, hub); err != nil {
		return err
	}
	running, failed := map[core.Project]bool{}, map[core.Project]bool{}
	type outcome struct {
		project core.Project
		err     error
	}
	done := make(chan outcome)
	for {
		if _, err := e.Store.ProjectKeeperWoken(hub); errors.Is(err, fs.ErrNotExist) {
			return nil // its state is gone, and with it whatever was owed
		} else if err != nil {
			return err
		}
		waits, terr := e.returnTasks(ctx, hub)
		owed, err := e.owedOpenings(ctx, hub)
		if err = errors.Join(err, terr); err != nil {
			fmt.Fprintf(Diagnostics, "what the projects of %s owe: %v\n", hub, err)
		}
		for _, w := range owed {
			d := w.project()
			if len(running) == openingsAtOnce {
				break
			}
			if running[d] || failed[d] {
				continue
			}
			running[d] = true
			go func() { done <- outcome{d, e.openCoordinator(ctx, w)} }()
		}
		if len(running) == 0 {
			if err != nil || len(waits) == 0 || e.timings.keeperEnds || !e.rest(ctx, hub, mine, waits) {
				return err
			}
			continue
		}
		select {
		case o := <-done:
			delete(running, o.project)
			if o.err != nil {
				// Its record could not be kept, so it would be owed for ever.
				failed[o.project] = true
				fmt.Fprintf(Diagnostics, "open a Coordinator for the project %s: %v\n", o.project.Name, o.err)
			}
		case <-time.After(e.awaitInterval()):
		}
	}
}

// restFor is how long a keeper rests before it reads the records again, to end when
// no task waits any more. What it has to tell never waits for it.
const restFor = time.Minute

// rest waits for the end of one of waits, which no hook tells when the process was
// killed: with no Epic open, no other process of corex would see it. It is false
// when there is nothing to come back to, or when another keeper waits for the place
// of this one, whose word is mine: that one looks at every record itself.
func (e Env) rest(ctx context.Context, hub, mine string, waits []taskWait) bool {
	for until := e.Now().Add(restFor); e.Now().Before(until); {
		if !sleep(ctx, e.awaitInterval()) {
			return false
		}
		if now, err := e.Store.ProjectKeeperWoken(hub); err != nil || now != mine {
			return false
		}
		if slices.ContainsFunc(waits, e.over) {
			_ = e.Collect(ctx) // what its departure owes, before what its tasks do
			return true
		}
	}
	return true
}

// becomeKeeper waits to be the keeper of hub, and has the one that is give its place
// up when it rests; mine is the word it left for that (WakeProjectKeeper). It fails
// with context.Canceled at once when another waits already.
func (e Env) becomeKeeper(ctx context.Context, hub string) (unlock func(), mine string, err error) {
	next, err := e.Store.LockNextProjectKeeper(hub)
	if err != nil {
		return nil, "", err
	}
	defer next()
	if _, err = e.Store.WakeProjectKeeper(hub); err != nil {
		return nil, "", err
	}
	if unlock, err = e.Store.LockProjectKeeper(ctx, hub); err != nil {
		return nil, "", err
	}
	// Once more, while nobody else can be next: an earlier corex writes its word also
	// when another waits already, and then ends, so this one would give way to nobody.
	if mine, err = e.Store.WakeProjectKeeper(hub); err != nil {
		unlock()
		return nil, "", err
	}
	return unlock, mine, nil
}

// owedOpenings is the work of the projects of hub now, in the order it is done.
func (e Env) owedOpenings(ctx context.Context, hub string) ([]openingWork, error) {
	all, err := e.appointmentsOf(hub)
	if err != nil {
		return nil, err
	}
	var out []openingWork
	for _, a := range all {
		o, _, err := e.Store.ProjectOpening(a.Project)
		if err != nil {
			return nil, err
		}
		if o.State == store.OpeningStarting {
			continue
		}
		seat, err := e.seatOf(ctx, a.Project)
		if err != nil {
			return nil, err
		}
		w := openingWork{appointment: a, want: o.Want}
		if seat.Holder != nil && (o.Want == nil || !o.Want.Replace) {
			// Somebody sat down first, so the user's word is met.
			if o.Want != nil {
				if _, err := e.Store.UpdateProjectOpening(ctx, a.Project, func(o *store.ProjectOpening) bool {
					met := o.Want != nil && !o.Want.Replace
					if met {
						o.Want = nil
					}
					return met
				}); err != nil {
					return nil, err
				}
			}
			continue
		}
		if w.entries, err = e.unheardEntries(ctx, a, o); err != nil {
			return nil, err
		}
		if w.want != nil || len(w.entries) > 0 {
			out = append(out, w)
		}
	}
	slices.SortStableFunc(out, func(a, b openingWork) int { return a.since().Compare(b.since()) })
	return out, nil
}

// unheardEntries are the entries that may still open the Coordinator of a and
// that nobody has heard.
func (e Env) unheardEntries(ctx context.Context, a store.Appointment, o store.ProjectOpening) ([]store.HubInboxEntry, error) {
	all, _, _, err := e.Store.HubInboxIn(ctx, a.Project.Hub, store.HubInboxQuery{Since: a.SinceSeq})
	if err != nil {
		return nil, err
	}
	var out []store.HubInboxEntry
	for _, x := range all {
		if !o.Takes(x.Seq) {
			continue
		}
		if d, ok, err := e.callsFor(x); err != nil {
			return nil, err
		} else if !ok || d != a.Project {
			continue
		}
		r, _, err := e.Store.HubRing(x.HubKey, x.Seq, x.DedupeKey)
		if err != nil {
			return nil, err
		}
		if _, ok, err := e.heard(r); err != nil {
			return nil, err
		} else if !ok {
			out = append(out, x)
		}
	}
	return out, nil
}

// openingPlan is how a Coordinator is opened: e bound to the server of session.
type openingPlan struct {
	on      Env
	session core.SessionKey
	kind    core.Kind
	launch  core.Launch
}

// notOpened is why no tab was asked for.
type notOpened struct{ reason, detail, next string }

// planOpening settles how the Coordinator of w is opened, and refuses it for
// what would keep its agent from starting. It changes nothing but the trust a
// declared root already gives.
func (e Env) planOpening(ctx context.Context, w openingWork) (openingPlan, *notOpened) {
	var p openingPlan
	d := w.project()
	no := func(reason string, err error) (openingPlan, *notOpened) {
		return p, &notOpened{reason: reason, detail: oneLine(err.Error(), 2000)}
	}
	var err error
	if p.kind, p.launch, err = e.coordinatorLaunch(d, w.appointment); err != nil {
		return no(reasonStartFailed, err)
	}
	refusal, err := e.preflight(ctx, d.Folder(), p.kind)
	if err != nil {
		return no(reasonStartFailed, err)
	}
	if refusal != "" {
		_, n := no(reasonStartFailed, errors.New(refusal))
		for _, known := range []string{trust.ReasonUntrusted, trust.ReasonUnapprovedHooks} {
			if rest, ok := strings.CutPrefix(refusal, known+": "); ok {
				n.reason, n.detail = known, rest
			}
		}
		if n.reason == trust.ReasonUntrusted {
			// One yes for the folder covers each later opening there.
			n.next = "corex trust grant " + shellQuote(d.Folder())
		}
		return p, n
	}
	key, ok, err := e.hubSessionFor(ctx, w)
	if err != nil {
		return no(reasonStartFailed, err)
	}
	if !ok {
		return no(reasonNoHubSession, fmt.Errorf("no Rex session of the Hub %s is open for its tab: the next agent opened in the Hub has it tried again", d.Hub))
	}
	p.session = key
	if p.on, err = e.envOn(key.Server); err != nil {
		return no(reasonNoHubSession, err)
	}
	return p, nil
}

// coordinatorLaunch is what the Coordinator of a is opened on: what the
// appointment says, and for the rest the first harness of the role's routing,
// as it is written, and its settings there.
func (e Env) coordinatorLaunch(d core.Project, a store.Appointment) (core.Kind, core.Launch, error) {
	route, err := e.route(d.Folder(), core.CoordinatorRole)
	if err != nil {
		return "", core.Launch{}, err
	}
	kind := cmp.Or(a.Harness, route.Harnesses[0])
	routed := route.Launch(kind)
	l, err := core.ParseLaunch(kind, cmp.Or(a.Model, routed.Model), cmp.Or(a.Effort, routed.Effort))
	return kind, l, err
}

// hubSessionFor is the Rex session of the Hub a Coordinator's tab opens in: the
// one the project's last agent was in, else the asker's, else one a personal agent
// is in, else any that is open. ok is false when none is.
func (e Env) hubSessionFor(ctx context.Context, w openingWork) (key core.SessionKey, ok bool, err error) {
	policies, err := e.Store.SessionPolicies()
	if err != nil {
		return key, false, err
	}
	recs, err := e.agents()
	if err != nil {
		return key, false, err
	}
	d, server := w.project(), w.server()
	askers := map[core.Handle]bool{}
	for _, x := range w.entries {
		askers[x.By] = true
	}
	if w.want != nil {
		askers[w.want.By] = true
	}
	rank := func(p store.SessionPolicy) int {
		best := 3
		for _, r := range recs {
			at := r.Place
			if !r.Live() && r.LastPlacement != nil {
				at = r.LastPlacement.Place
			}
			if at.SessionID != p.SessionID || at.Server != p.Server {
				continue
			}
			switch {
			case r.Project == d:
				best = min(best, 0)
			case r.Live() && askers[r.Handle]:
				best = min(best, 1)
			case r.Live() && core.IsPersonal(r.Role):
				best = min(best, 2)
			}
		}
		return best
	}
	var hubs []store.SessionPolicy
	ranks := map[string]int{}
	for _, p := range policies {
		if p.Hub() && p.HubKey.Dir() == d.Hub && (server == "" || p.Server == server) {
			hubs = append(hubs, p)
			ranks[p.SessionID] = rank(p)
		}
	}
	slices.SortFunc(hubs, func(a, b store.SessionPolicy) int {
		return cmp.Or(cmp.Compare(ranks[a.SessionID], ranks[b.SessionID]), b.CreatedAt.Compare(a.CreatedAt), cmp.Compare(a.SessionID, b.SessionID))
	})
	for _, p := range hubs {
		on, err := e.rexOf(p.Server)
		if err != nil {
			continue
		}
		look, cancel := context.WithTimeout(ctx, 5*time.Second)
		_, err = on.InspectSession(look, p.SessionID)
		cancel()
		if err == nil {
			return core.SessionKey{Server: p.Server, SessionID: p.SessionID}, true, nil
		}
	}
	return key, false, nil
}

// openCoordinator does w: it asks for one tab, waits for its agent, and records
// what came of it. The error is a record that could not be kept; everything
// else is the record's to say. No lock is held while the agent starts.
func (e Env) openCoordinator(ctx context.Context, w openingWork) error {
	d := w.project()
	p, no := e.planOpening(ctx, w)
	if no != nil {
		return e.refuseOpening(ctx, w, p, *no)
	}
	token, handle, err := p.on.reserveHandle(ctx, p.kind)
	if err != nil {
		return e.refuseOpening(ctx, w, p, notOpened{reason: reasonStartFailed, detail: err.Error()})
	}
	begun, err := e.beginOpening(ctx, w, p, handle)
	if err != nil || !begun {
		e.dropReservation(token)
		return err
	}
	cmd := e.withTrust(d.Folder(), p.launch.Args(p.kind, startCommand(p.kind, core.CoordinatorPrompt)))
	block, err := p.on.openTab(ctx, p.session, core.CoordinatorRole, d.Folder(), withReservation(token, withLaunchEnv(p.launch, cmd)))
	if err != nil {
		// Rex may have opened the tab and only its answer was lost.
		return e.endOpening(ctx, d, core.Startup{}, notOpened{reason: reasonOutcomeUnknown, detail: "Rex did not say whether it opened the tab: " + err.Error()})
	}
	if _, err := e.Store.UpdateProjectOpening(ctx, d, func(o *store.ProjectOpening) bool { o.Block = block; return true }); err != nil {
		fmt.Fprintf(Diagnostics, "record the block of the project %s: %v\n", d.Name, err)
	}
	wait, cancel := context.WithTimeout(ctx, e.openingWindow())
	defer cancel()
	s, err := p.on.AwaitStartup(wait, block, p.kind)
	if err != nil {
		return e.endOpening(ctx, d, core.Startup{}, notOpened{reason: reasonOutcomeUnknown, detail: "whether the agent started could not be read: " + err.Error()})
	}
	return e.endOpening(ctx, d, s, notOpened{reason: string(s.Status), detail: fmt.Sprintf("%s was opened in %s and did not start (%s)%s; its tab is still there", p.kind, block, s.Status, prefixed(": ", s.Note))})
}

// beginOpening commits the project to p before a tab is asked for, under the lock
// an appointment begins and ends under, and an Epic closes under. begun is false
// when the user's word, who sits there, or what waits is not what w was planned
// on: the next look plans anew. An agent that is replaced leaves the project here,
// and it is kept for handle, the one that comes.
func (e Env) beginOpening(ctx context.Context, w openingWork, p openingPlan, handle core.Handle) (begun bool, err error) {
	d := w.project()
	unlock, err := e.Store.LockEpicLifecycle(ctx)
	if err != nil {
		return false, err
	}
	defer unlock()
	a, stands, err := e.appointed(d)
	if err != nil || !stands || a.Harness != w.appointment.Harness || a.Model != w.appointment.Model || a.Effort != w.appointment.Effort {
		return false, err
	}
	was, _, err := e.Store.ProjectOpening(d)
	if err != nil {
		return false, err
	}
	w = openingWork{appointment: a, want: was.Want}
	if w.entries, err = e.unheardEntries(ctx, a, was); err != nil || w.want == nil && len(w.entries) == 0 {
		return false, err
	}
	seat, err := e.seatOf(ctx, d)
	if err != nil || seat.Holder != nil && (w.want == nil || !w.want.Replace) {
		return false, err
	}
	if _, err = e.Store.UpdateProjectOpening(ctx, d, func(o *store.ProjectOpening) bool {
		*o = store.ProjectOpening{Project: d, State: store.OpeningStarting, At: e.Now().UTC(), Covers: max(o.Covers, w.covers()), Refused: o.Refused,
			Harness: p.kind, Model: p.launch.Model, Effort: p.launch.Effort, Server: p.session.Server, Session: p.session.SessionID, Unknown: o.Unknown}
		if seat.Holder != nil {
			o.Replaces, o.Handle = *seat.Holder, handle
		}
		return true
	}); err != nil || seat.Holder == nil {
		return err == nil, err
	}
	return true, e.leaveProject(ctx, *seat.Holder)
}

// leaveProject takes the project h holds from it.
func (e Env) leaveProject(ctx context.Context, h core.Handle) error {
	unlock, err := e.Store.LockLifecycle(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	a, ok, err := e.agentOf(h)
	if err != nil || !ok || !a.Live() {
		return err
	}
	return e.Store.LeaveProject(h, a.lease.Epoch)
}

// overdue reports whether o began longer ago than a start and its wait take.
func (e Env) overdue(o store.ProjectOpening) bool {
	return e.Now().Sub(o.At) > e.openingWindow()+openingSlack
}

// keptFrom reports whether d is kept from h: an agent starts there to replace
// another, and h is not that agent. A start whose keeper died keeps it no longer
// than a start takes.
func (e Env) keptFrom(d core.Project, h core.Handle) (bool, error) {
	o, ok, err := e.Store.ProjectOpening(d)
	return ok && o.State == store.OpeningStarting && o.Replaces != "" && o.Handle != h && !e.overdue(o), err
}

// refuseOpening records that w was given up before any tab, on the launch p
// tried, and tells the desktop what waits.
func (e Env) refuseOpening(ctx context.Context, w openingWork, p openingPlan, why notOpened) error {
	_, err := e.Store.UpdateProjectOpening(ctx, w.project(), func(o *store.ProjectOpening) bool {
		o.State, o.At, o.Want = store.OpeningRefused, e.Now().UTC(), nil
		o.Refused = max(o.Refused, w.covers())
		o.Handle, o.Block = "", ""
		o.Harness, o.Model, o.Effort = p.kind, p.launch.Model, p.launch.Effort
		o.Reason, o.Detail, o.Next = why.reason, why.detail, why.next
		return true
	})
	if err != nil {
		return err
	}
	e.ringAgain(ctx, w.project())
	return nil
}

// endOpening records what came of the tab opened at d: s when its agent was
// adopted, or anyone sits there now, else why the project is paused.
func (e Env) endOpening(ctx context.Context, d core.Project, s core.Startup, why notOpened) error {
	o, err := e.Store.UpdateProjectOpening(ctx, d, func(o *store.ProjectOpening) bool {
		o.At, o.Replaces, o.Handle = e.Now().UTC(), "", ""
		who := s.Handle
		if s.Status != core.StartupAdopted {
			// One that is adopted as this is written finds it paused, and ends
			// the pause (projectTaken), which waits for the same lock.
			recs, err := e.agents()
			if err != nil {
				fmt.Fprintf(Diagnostics, "who holds the project %s: %v\n", d.Name, err)
			}
			cur, _ := projectHolder(recs, d)
			who = cur.Handle
		}
		if who == "" {
			o.State, o.Reason, o.Detail, o.Next = store.OpeningPaused, why.reason, why.detail, why.next
			return true
		}
		o.State, o.Handle = store.OpeningOpened, who
		return true
	})
	if err == nil && o.State == store.OpeningPaused {
		e.ringAgain(ctx, d)
	}
	return err
}

// settleLostOpenings finishes what a keeper that died left in the projects of hub:
// an opening it was at, whose agent may or may not have started, and what an
// opening that came to nothing still owes the desktop. The caller is the keeper,
// so none of them is under way.
func (e Env) settleLostOpenings(ctx context.Context, hub string) error {
	all, err := e.Store.Appointments(hub)
	if err != nil {
		return err
	}
	for _, a := range all {
		o, _, err := e.Store.ProjectOpening(a.Project)
		if err != nil {
			return err
		}
		switch o.State {
		case store.OpeningStarting:
		case store.OpeningPaused, store.OpeningRefused:
			e.ringAgain(ctx, a.Project)
			continue
		default:
			continue
		}
		if err := e.endOpening(ctx, a.Project, core.Startup{}, notOpened{reason: reasonOutcomeUnknown, detail: "corex stopped while the agent started"}); err != nil {
			return err
		}
	}
	return nil
}

// ringAgain carries on what waits at d after no Coordinator came for it: the
// desktop shows it, once. What may still open one waits for that.
func (e Env) ringAgain(ctx context.Context, d core.Project) {
	a, ok, err := e.appointed(d)
	if err != nil || !ok {
		return
	}
	o, _, err := e.Store.ProjectOpening(d)
	entries, uerr := e.unheardEntries(ctx, a, store.ProjectOpening{})
	if err = errors.Join(err, uerr); err != nil {
		fmt.Fprintf(Diagnostics, "what waits for the project %s: %v\n", d.Name, err)
	}
	for _, x := range entries {
		if o.Takes(x.Seq) {
			continue
		}
		if _, err := e.ringEntry(ctx, x, false); err != nil {
			fmt.Fprintf(Diagnostics, "ring for inbox entry %d: %v\n", x.Seq, err)
		}
	}
}

// projectTaken ends the pause of the project rec holds: somebody is there.
func (e Env) projectTaken(ctx context.Context, rec agent) {
	if !rec.holds(rec.Project) {
		return
	}
	// The record is looked at with no lock first: most projects have none.
	if _, ok, err := e.Store.ProjectOpening(rec.Project); err == nil && !ok {
		return
	}
	if _, err := e.Store.UpdateProjectOpening(ctx, rec.Project, func(o *store.ProjectOpening) bool {
		if o.State != store.OpeningPaused && o.State != store.OpeningRefused {
			return false
		}
		o.State, o.At, o.Handle = store.OpeningOpened, e.Now().UTC(), rec.Handle
		o.Reason, o.Detail, o.Next = "", "", ""
		return true
	}); err != nil {
		fmt.Fprintf(Diagnostics, "end the pause of the project %s: %v\n", rec.Project.Name, err)
	}
}

// retryRefusedOpenings has the openings in the projects of hub that were given up
// before a tab tried again: a personal agent moved, so a session may be there
// now.
func (e Env) retryRefusedOpenings(ctx context.Context, hub string) {
	all, err := e.appointmentsOf(hub)
	if err != nil {
		fmt.Fprintf(Diagnostics, "the appointments of %s: %v\n", hub, err)
		return
	}
	for _, a := range all {
		if o, _, err := e.Store.ProjectOpening(a.Project); err != nil || o.State != store.OpeningRefused || o.Reason != reasonNoHubSession {
			continue
		}
		if _, err := e.Store.UpdateProjectOpening(ctx, a.Project, func(o *store.ProjectOpening) bool {
			if o.State != store.OpeningRefused {
				return false
			}
			o.State, o.Refused = "", 0
			return true
		}); err != nil {
			fmt.Fprintf(Diagnostics, "try the project %s again: %v\n", a.Project.Name, err)
		}
	}
}

// CoordinatorView is whether a project has a Coordinator, and what came of
// opening one.
type CoordinatorView struct {
	// Status is none (the project has none), here, opened (for this request),
	// starting, vacant (nobody is there and nothing asked for one), or
	// not_opened, with Reason, Detail, and the command that helps, if one does.
	Status  string      `json:"status"`
	Handle  core.Handle `json:"handle,omitempty"`
	Harness core.Kind   `json:"harness,omitempty"`
	Model   string      `json:"model,omitempty"`
	Effort  string      `json:"effort,omitempty"`
	Reason  string      `json:"reason,omitempty"`
	Detail  string      `json:"detail,omitempty"`
	Next    string      `json:"next_action,omitempty"`
}

// The statuses of a CoordinatorView.
const (
	CoordinatorNone      = "none"
	CoordinatorHere      = "here"
	CoordinatorOpened    = "opened"
	CoordinatorStarting  = "starting"
	CoordinatorVacant    = "vacant"
	CoordinatorNotOpened = "not_opened"
)

// coordinatorThere reports whether d has a Coordinator to look after an inbox entry:
// the user appointed one, and either a live agent holds the project or one can be
// opened now. seq is the entry that wants one (0 for none in view): a project paused
// after a failed start, or one whose opening was refused for that entry, counts as
// having none, so a report goes to the agent that opened the Epic.
func (e Env) coordinatorThere(d core.Project, seq int64) (bool, error) {
	if d.IsZero() {
		return false, nil
	}
	if _, stands, err := e.appointed(d); err != nil || !stands {
		return false, err
	}
	recs, err := e.agents()
	if err != nil {
		return false, err
	}
	if _, held := projectHolder(recs, d); held {
		return true, nil
	}
	o, _, err := e.Store.ProjectOpening(d)
	if err != nil || o.State == store.OpeningPaused {
		return false, err
	}
	if seq > 0 {
		// An entry kept before the appointment opens nobody (opensCoordinator), so
		// it is the opener's to hear.
		if a, _, aerr := e.appointed(d); aerr != nil {
			return false, aerr
		} else if seq <= a.SinceSeq {
			return false, nil
		}
		return o.Takes(seq) || o.UnderWay(seq), nil
	}
	return true, nil
}

// openingFailed reports whether o is an opening that came to nothing and leaves the
// project to the user: it paused, or it was refused.
func openingFailed(o store.ProjectOpening) bool {
	return o.State == store.OpeningPaused || o.State == store.OpeningRefused
}

// viewCoordinator is the Coordinator of seat's project, whose appointment stands
// or not, as o and seat say. mine says whether o was made for the caller.
// or not, as o and seat say. mine says whether o was made for the caller.
func viewCoordinator(stands bool, seat ProjectSeat, o store.ProjectOpening, mine bool) CoordinatorView {
	if !stands {
		return CoordinatorView{Status: CoordinatorNone}
	}
	v := CoordinatorView{Harness: o.Harness, Model: o.Model, Effort: o.Effort}
	failed := openingFailed(o)
	switch {
	case (o.State == store.OpeningStarting || o.Want != nil) && (seat.Holder == nil || o.Replaces != "" || o.Want != nil && o.Want.Replace):
		v.Status = CoordinatorStarting
	case seat.Holder != nil && mine && o.State == store.OpeningOpened && o.Handle == *seat.Holder:
		v.Status, v.Handle = CoordinatorOpened, o.Handle
	case seat.Holder != nil && !(mine && failed):
		return CoordinatorView{Status: CoordinatorHere, Handle: *seat.Holder}
	case failed: // with a holder, a replacement for it
		v.Status, v.Reason, v.Detail, v.Next = CoordinatorNotOpened, o.Reason, o.Detail, o.Next
		if o.State == store.OpeningPaused {
			v.Detail += fmt.Sprintf(". None is opened there again until somebody sits down, or the user has it opened again: corex project appoint %s --asked \"<their words>\"", shellQuote(seat.Name))
		}
	default:
		return CoordinatorView{Status: CoordinatorVacant}
	}
	return v
}

// notOpenedWhy says, for a notice, why corex opened no Coordinator at d; "" when
// it was not to.
func (e Env) notOpenedWhy(d core.Project) string {
	if _, stands, err := e.appointed(d); err != nil || !stands {
		return ""
	}
	o, _, err := e.Store.ProjectOpening(d)
	if err != nil || o.State != store.OpeningPaused && o.State != store.OpeningRefused {
		return ""
	}
	return " Its Coordinator could not be opened: " + o.Detail + prefixed(". Run ", o.Next) + "."
}

// awaitOpening waits while owed says of the opening at d that its outcome is
// still to come, until one that was begun must have ended, or ctx does. It
// waits for nothing where no keeper runs.
func (e Env) awaitOpening(ctx context.Context, d core.Project, owed func(store.ProjectOpening) bool) (store.ProjectOpening, error) {
	for {
		o, _, err := e.Store.ProjectOpening(d)
		if err != nil || !owed(o) || e.StartProjectKeeper == nil {
			return o, err
		}
		if o.State == store.OpeningStarting && e.overdue(o) {
			return o, nil
		}
		if !sleep(ctx, e.awaitInterval()) {
			return o, nil
		}
	}
}

// coordinatorFor waits for what comes of the message x in the project of a, whose
// project has a Coordinator when stands, and says it.
func (e Env) coordinatorFor(ctx context.Context, d core.Project, x store.HubInboxEntry, a store.Appointment, stands bool) (CoordinatorView, ProjectSeat, error) {
	var o store.ProjectOpening
	seq := x.Seq
	before := seq <= a.SinceSeq
	if stands && !x.Informs && !before {
		wait, cancel := context.WithTimeout(ctx, openingAnswer)
		defer cancel()
		var err error
		if o, err = e.awaitOpening(wait, d, func(o store.ProjectOpening) bool {
			if o.UnderWay(seq) {
				return true
			}
			recs, err := e.agents()
			_, held := projectHolder(recs, d)
			return err == nil && !held && o.Takes(seq)
		}); err != nil {
			return CoordinatorView{}, ProjectSeat{}, err
		}
	}
	seat, err := e.seatOf(ctx, d)
	if err != nil {
		return CoordinatorView{}, seat, err
	}
	v := viewCoordinator(stands, seat, o, seq <= o.Covers)
	if v.Status == CoordinatorVacant {
		switch {
		case x.Informs:
			v.Reason = reasonInforms
		case before:
			v.Reason = reasonKeptBefore
		case o.Takes(seq):
			v.Status = CoordinatorStarting
		}
	}
	return v, seat, nil
}

// prefixed is s after pre, "" for an empty s.
func prefixed(pre, s string) string {
	if s == "" {
		return ""
	}
	return pre + s
}
