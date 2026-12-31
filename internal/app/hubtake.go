package app

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// Taking an Epic over: a personal agent of the Hub becomes the owner of an
// Epic whose owner is gone, or the project it holds does, and its reports ring it
// from then on. The one record of who owns the Epic changes (setOwner, read by
// ownerOf), under LockEpicLifecycle, so of two agents that take it at once the
// second finds the first a live owner and is refused. A project's Epic has a live
// owner while the project has a holder, which needs no take for it.

// TakeRequest is `hub take`: the Epic to take ("" to list those that wait
// with no live owner), and Force to take it from a live owner. Asked is the
// user's own words, which with Force take one out of a project that has a
// Coordinator (refuseTake).
type TakeRequest struct {
	Hub     string
	Session string
	Force   bool
	Asked   string
	DryRun  bool
}

// TakeWait is an entry of the Hub's inbox an Epic waits on.
type TakeWait struct {
	Seq     int64     `json:"seq"`
	At      time.Time `json:"at"`
	Kind    string    `json:"kind"`
	Subject string    `json:"subject,omitempty"`
	AmendID string    `json:"amend_id,omitempty"`
}

// UnownedEpic is an Epic that waits and has no live owner. LastOwner is the
// agent its record still names, "" for an Epic none ever owned: a project's
// Epic names the agent that opened it or last took it over, which hears its
// reports while nobody holds the project and it has no Coordinator.
// agent its record still names, "" for an Epic none ever owned or one of a
// project, Project, that nobody holds.
type UnownedEpic struct {
	SessionID string      `json:"session_id"`
	Name      string      `json:"name,omitempty"`
	Project   string      `json:"project,omitempty"`
	LastOwner core.Handle `json:"last_owner,omitempty"`
	Waits     []TakeWait  `json:"waits"`
}

// TakeContract is what the Epic's lead runs: the head revision's words and
// contract. Text is nil when there is none, or when the file no longer has
// its digest (Detail).
type TakeContract struct {
	Revision int     `json:"revision"`
	Words    string  `json:"words"`
	Path     *string `json:"path"`
	SHA256OK bool    `json:"sha256_ok"`
	Text     *string `json:"text"`
	Note     string  `json:"note,omitempty"`
	Detail   string  `json:"detail,omitempty"`
}

// TakeQuestion is a question of the Epic's lead nobody has answered.
type TakeQuestion struct {
	Seq      int64       `json:"seq"`
	At       time.Time   `json:"at"`
	By       core.Handle `json:"by"`
	Question string      `json:"question"`
	Choices  []string    `json:"choices"`
}

// TakeResult is the Epic as its new owner needs it. TakenFrom is the live
// agent a forced take moved it from, and Told, given only then, whether corex
// mailed it so. Project is the project the Epic belongs to now, the one Owner holds,
// "" when Owner owns it itself; LastProject and LastOwner are whose it was.
// Changed is false when it was the caller's, or its project's, already.
type TakeResult struct {
	SessionID   string          `json:"session_id"`
	Name        string          `json:"name,omitempty"`
	Hub         string          `json:"hub"`
	Owner       core.Handle     `json:"owner,omitempty"`
	OwnerSeat   core.Seat       `json:"owner_seat,omitempty"`
	Project     string          `json:"project,omitempty"`
	LastOwner   core.Handle     `json:"last_owner,omitempty"`
	LastSeat    core.Seat       `json:"last_seat,omitempty"`
	LastProject string          `json:"last_project,omitempty"`
	TakenFrom   core.Handle     `json:"taken_from,omitempty"`
	TakenSeat   core.Seat       `json:"taken_from_seat,omitempty"`
	Told        *bool           `json:"told,omitempty"`
	Changed     bool            `json:"changed"`
	HandBack    *store.HandBack `json:"hand_back"`
	Contract    *TakeContract   `json:"contract"`
	Questions   []TakeQuestion  `json:"questions"`
	Amendments  []AmendView     `json:"amendments"`
	DryRun      bool            `json:"dry_run,omitempty"`
}

// reasonOwnerLive refuses to take an Epic from an owner that lives.
const reasonOwnerLive = "owner_live"

// UnownedEpics lists the Epics of the Operator's Hub that wait and have no
// live owner, for one of its personal agents to take. It writes nothing.
func (e Env) UnownedEpics(ctx context.Context, getenv func(string) string, hub string) ([]UnownedEpic, error) {
	op, err := e.ResolveOperator(getenv)
	if err != nil {
		return nil, err
	}
	scope, err := e.cockpitScope(op, CockpitViewRequest{Hub: hub})
	if err != nil {
		return nil, err
	}
	if scope.hubDir == "" {
		return nil, noHubToTake()
	}
	links, err := e.Store.Links()
	if err != nil {
		return nil, err
	}
	out := []UnownedEpic{}
	for _, l := range links {
		if l.Hub == "" || l.Hub.Dir() != scope.hubDir || slices.ContainsFunc(out, func(u UnownedEpic) bool { return u.SessionID == l.Epic.SessionID }) {
			continue
		}
		u, ok, err := e.unowned(ctx, l.Hub, l.Epic.SessionID)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, u)
		}
	}
	return out, nil
}

func noHubToTake() error {
	return fault.New(fault.FailedPrecondition, "an Epic is taken over within its Hub, and this session is of none").
		With("reason", "no_hub").WithNext("corex hub list")
}

// unowned is hub's Epic session when it is open, waits, and has no live
// owner; ok is false otherwise, and for one a client program opened, which is
// never taken.
func (e Env) unowned(ctx context.Context, hub core.HubKey, session string) (u UnownedEpic, ok bool, err error) {
	if _, client, err := e.Store.EpicOrigin(session); err != nil || client {
		return u, false, err
	}
	if st, err := e.epicStateOf(session); err != nil || st != epicOpen {
		return u, false, err
	}
	if _, live, err := e.liveOwner(ctx, hub, session); err != nil || live {
		return u, false, err
	}
	waits, err := e.openWaits(hub.Dir(), session)
	if err != nil || len(waits) == 0 {
		return u, false, err
	}
	lc, _, err := e.epicLifecycleOf(session)
	if err != nil {
		return u, false, err
	}
	owner, err := e.ownerOf(hub, session)
	return UnownedEpic{SessionID: session, Name: lc.Name, Project: owner.Project.Name, LastOwner: owner.Handle, Waits: takeWaitsOf(waits)}, err == nil, err
}

// takeWaitsOf is open waits as a listing names them.
func takeWaitsOf(waits []openWait) []TakeWait {
	out := []TakeWait{}
	for _, w := range waits {
		it := w.Intervention
		out = append(out, TakeWait{Seq: w.Seq, At: it.OpenedAt, Kind: interventionInboxKind(it.Kind), Subject: interventionSubject(it), AmendID: it.AmendID})
	}
	return out
}

// epicLifecycleOf reads session's lifecycle from its committed EpicState when
// present, falling back to lifecycle.json for sessions that predate state.json.
func (e Env) epicLifecycleOf(session string) (store.EpicLifecycle, bool, error) {
	st, ok, err := e.Store.EpicStateOf(session)
	if err != nil {
		return store.EpicLifecycle{}, false, err
	}
	if ok && st.Lifecycle != nil {
		return *st.Lifecycle, true, nil
	}
	return e.Store.EpicLifecycle(session)
}

// TakeEpic makes the calling personal agent the owner of an Epic of its Hub
// and returns what the Epic waits on. A live owner is refused, named, unless
// r.Force, which moves the Epic and tells that agent. Taking an Epic the
// caller or its project owns changes nothing and returns the same. An agent off
// its project takes nothing.
func (e Env) TakeEpic(ctx context.Context, getenv func(string) string, r TakeRequest) (TakeResult, error) {
	op, err := e.ResolveOperator(getenv)
	if err != nil {
		return TakeResult{}, err
	}
	scope, err := e.cockpitScope(op, CockpitViewRequest{Hub: r.Hub})
	if err != nil {
		return TakeResult{}, err
	}
	if err := e.authorizeSeat(op, CapEpicTake, scope.hubDir); err != nil {
		return TakeResult{}, err
	}
	me, ok := actorOf(op)
	if !ok {
		return TakeResult{}, refusal(fault.PermissionDenied, "refused", "only a seat of the Hub -- a %s agent adopted in a Rex pane, or a registered endpoint -- takes an Epic over, since its reports ring that seat", core.PersonalRole)
	}
	var hub core.HubKey
	if me.channel() {
		if hub, err = e.hubKeyFor(scope.hubDir, r.Session); err != nil {
			return TakeResult{}, err
		}
	} else {
		hub = scope.members[0].Hub
		if err := e.refuseOffProject(*op.Agent, "takes over no Epic"); err != nil {
			return TakeResult{}, err
		}
	}
	if hub == "" || hub.Dir() == "" {
		return TakeResult{}, noHubToTake()
	}
	// An owner that is gone is settled first: the check below goes by the
	// records, and refuses what Rex could not say. A dry run asks the same of
	// Rex and changes no record.
	var gone *agent
	if !r.DryRun {
		_ = e.Collect(ctx)
	} else if owner, live, err := e.ownerOnRecord(hub, r.Session); err != nil {
		return TakeResult{}, err
	} else if live && owner.Handle != "" {
		if _, is, _ := e.goneFor(ctx, owner); is {
			gone = &owner
		}
	}
	res, from, rev, err := e.takeLocked(ctx, op, me, hub, r, gone)
	if err != nil {
		return res, err
	}
	if err := e.takePacket(&res, hub); err != nil {
		return res, fmt.Errorf("%s owns %s now; reading what it waits on failed (run the command again): %w", me.name(), r.Session, err)
	}
	if r.DryRun {
		return res, nil
	}
	if from != nil {
		var err error
		if from.channel() {
			// A channel owner has no mailbox and no pane: the Hub's journal
			// tells it, as a seat event for the seat the Epic moved to.
			err = e.noteSeatTaken(ctx, hub, r.Session, from.Seat, me.seat, rev)
		} else {
			err = e.tellTaken(ctx, from.Handle, me, res, r.Asked)
		}
		if err != nil {
			fmt.Fprintf(Diagnostics, "tell %s that %s took %s over: %v\n", from.name(), me.name(), r.Session, err)
		}
		told := err == nil
		res.Told = &told
	}
	// What nobody heard rings the new owner.
	e.startHubSweep(hub)
	return res, nil
}

// takeLocked is TakeEpic's compare and set under LockEpicLifecycle. gone is an
// owner still on record that a collect would park, or nil. from is the live
// agent a forced take moved the Epic from.
func (e Env) takeLocked(ctx context.Context, op Operator, me seatActor, hub core.HubKey, r TakeRequest, gone *agent) (res TakeResult, from *epicOwner, rev int64, err error) {
	unlock, err := e.Store.LockEpicLifecycle(ctx)
	if err != nil {
		return res, nil, 0, err
	}
	defer unlock()
	to := me.owning()
	res = TakeResult{SessionID: r.Session, Hub: hub.Dir(), Owner: me.handle, OwnerSeat: me.seat, Project: to.Project.Name, DryRun: r.DryRun}
	if st, err := e.epicStateOf(r.Session); err != nil {
		return res, nil, 0, err
	} else if st != epicOpen {
		return res, nil, 0, refusal(fault.Conflict, "epic_closed", "the Epic %s is closed, or a close of it began, and nobody takes it over", r.Session)
	}
	links, err := e.linksToEpic(r.Session)
	if err != nil {
		return res, nil, 0, err
	}
	if !slices.ContainsFunc(links, func(l core.Link) bool { return l.Hub == hub || l.Hub != "" && sameHubDir(l.Hub.Dir(), hub.Dir()) }) {
		return res, nil, 0, refused(fmt.Sprintf("%s taking over %s", me.name(), r.Session), core.Decision{Reason: core.ReasonNotLinked})
	}
	if o, client, err := e.Store.EpicOrigin(r.Session); err != nil {
		return res, nil, 0, err
	} else if client {
		return res, nil, 0, refusal(fault.PermissionDenied, "client_epic", "%s opened the Epic %s, and its user hears its reports there", o.OpenedBy, r.Session)
	}
	lc, _, err := e.Store.EpicLifecycle(r.Session)
	if err != nil {
		return res, nil, 0, err
	}
	res.Name = lc.Name
	was, err := e.ownerOf(hub, r.Session)
	if err != nil {
		return res, nil, 0, err
	}
	res.LastOwner, res.LastSeat, res.LastProject = was.Handle, was.seat(), was.Project.Name
	if err := e.refuseTake(op, was.Project, r); err != nil {
		return res, nil, 0, err
	}
	owner, live, err := e.hearer(hub, was, 0)
	if err != nil {
		return res, nil, 0, err
	}
	live = live && (gone == nil || !sameBinding(owner, *gone))
	switch {
	case live && was.is(to):
		// Already the caller's (or its project's): nothing changes hands, and the act
		// of taking it up is kept, with the caller beside its project: a task that
		// names the Epic is under way, and the caller hears the project's reports
		// while nobody holds it.
		if !r.DryRun {
			if err := e.noteTaken(ctx, hub, r.Session, me); err != nil {
				return res, nil, 0, err
			}
		}
		return res, nil, 0, nil
	case live && !r.Force && !was.channel() && owner.Handle == me.handle:
		// The caller is the agent that hears it already: taking it over names
		// it the Epic's owner rather than the project's.
		live = false
	case live && !r.Force:
		return res, nil, 0, refusal(fault.Conflict, reasonOwnerLive, "%s owns the Epic %s and is live: ask it, or, when the user says so, take it with --force", was.name(), r.Session).
			With("owner", was.name()).With("owner_seat", string(was.seat()))
	case live:
		res.TakenFrom, res.TakenSeat = owner.Handle, was.seat()
		from = &was
	}
	res.Changed = true
	if r.DryRun {
		return res, from, 0, nil
	}
	rev, err = e.setOwner(ctx, hub, r.Session, to, me)
	return res, from, rev, err
}

// setOwner makes to the owner ownerOf names, as the personal agent me took the
// Epic: in the Epic's lifecycle, or in its link to hub when no lifecycle speaks
// for the Epic there. The handle beside the project is me's: the agent that last
// took the Epic over hears its reports while nobody holds the project and it has
// no Coordinator to look after it. The caller holds LockEpicLifecycle.
func (e Env) setOwner(ctx context.Context, hub core.HubKey, session string, to epicOwner, me seatActor) (rev int64, err error) {
	now := e.Now().UTC()
	lc, ok, err := e.Store.EpicLifecycle(session)
	if err != nil {
		return 0, err
	}
	if ok && speaksFor(lc, hub) {
		lc.NoteTaken(now, lc.Project, to.Project.Name)
		lc.Project = to.Project.Name
		lc.NoteOwner(to.seat(), me.handle, me.session, now)
		if err := e.Store.PutEpicLifecycle(lc); err != nil {
			return 0, err
		}
		return lc.OwnerRev, e.projectLifecycle(ctx, session, now)
	}
	links, err := e.linksToEpic(session)
	if err != nil {
		return 0, err
	}
	for _, l := range links {
		if l.Hub == hub || l.Hub != "" && sameHubDir(l.Hub.Dir(), hub.Dir()) {
			changed := l.Seat != to.seat() || l.PreferredPersonal != me.handle
			l.Project, l.PreferredPersonal, l.Seat, l.OwnedAt = to.Project.Name, me.handle, to.seat(), now
			if changed {
				l.OwnerRev++
			}
			return l.OwnerRev, e.Store.UpdateLink(l)
		}
	}
	return 0, fmt.Errorf("%s has no link to %s", session, hub)
}

// noteTaken records that the Epic was taken up with `hub take` by the agent that
// owns it already: a task of its project that came before it is under way, and no
// longer told as late (projecttask.go, begun). The caller holds LockEpicLifecycle.
func (e Env) noteTaken(ctx context.Context, hub core.HubKey, session string, me seatActor) error {
	now := e.Now().UTC()
	lc, ok, err := e.Store.EpicLifecycle(session)
	if err != nil || !ok || !speaksFor(lc, hub) {
		return err
	}
	lc.NoteTaken(now, lc.Project)
	lc.NoteOwner(me.seat, me.handle, me.session, now)
	lc.UpdatedAt = now
	if err := e.Store.PutEpicLifecycle(lc); err != nil {
		return err
	}
	return e.projectLifecycle(ctx, session, now)
}

// takePacket fills in what the Epic's new owner reads first.
func (e Env) takePacket(res *TakeResult, hub core.HubKey) error {
	if h, ok, err := e.Store.HandBack(res.SessionID); err != nil {
		return err
	} else if ok {
		h = numbered(h)
		res.HandBack = &h
	}
	chain, ok, err := e.Store.GrantChain(res.SessionID)
	if err != nil {
		return err
	}
	if ok {
		g := e.grantRead(chain)
		c := TakeContract{Revision: g.Revision, Words: g.Words, Path: g.Contract, SHA256OK: g.ContractSHA256OK, Note: g.ContractNote, Detail: g.ContractDetail}
		if g.ContractSHA256OK {
			b, err := os.ReadFile(*g.Contract)
			if err != nil {
				return err
			}
			text := string(b)
			c.Text = &text
		}
		res.Contract = &c
	}
	waits, err := e.openWaits(hub.Dir(), res.SessionID)
	if err != nil {
		return err
	}
	res.Questions = []TakeQuestion{}
	for _, w := range waits {
		if w.Intervention.Kind != store.InterventionLeadQuestion {
			continue
		}
		it := w.Intervention
		res.Questions = append(res.Questions, TakeQuestion{Seq: w.Seq, At: it.OpenedAt, By: it.By, Question: it.Summary, Choices: slices.Concat([]string{}, it.Choices)})
	}
	res.Amendments, err = e.amendmentsOf(hub.Dir(), res.SessionID, false)
	return err
}

// tellTaken mails from, in corex's name, that me took the Epic of res over, and
// the user's words for it when there are any.
func (e Env) tellTaken(ctx context.Context, from core.Handle, me seatActor, res TakeResult, asked string) error {
	name := res.SessionID
	if res.Name != "" {
		name = oneLine(res.Name, notifySummaryMax) + " (" + res.SessionID + ")"
	}
	return e.tell(ctx, agent{Identity: store.Identity{Handle: from}}, "notify epic taken over by "+me.name(),
		fmt.Sprintf("%s took over the Epic %s from you with `corex hub take --force`. Its reports ring %s from now on, not you. "+
			"What you know of it that its inbox does not say, mail to %s.\n%s", me.name(), strconv.Quote(name), me.name(), me.name(), relayed(me.handle, asked)))
}

// relayed quotes the user's words asked, as by gave them, "" for none.
func relayed(by core.Handle, asked string) string {
	if asked = strings.TrimSpace(asked); asked == "" {
		return ""
	}
	return "The user's words for it, as " + string(by) + " gave them: " + strconv.Quote(asked) + "\n"
}

// tell mails to, in corex's name, and wakes it.
func (e Env) tell(ctx context.Context, to agent, subject, body string) error {
	sent, _, err := e.post(ctx, Outgoing{
		Op: core.Operation{Kind: core.OpNotify, System: true}, From: to.Handle, To: []core.Handle{to.Handle},
		Args: []string{"--allow-self", "--kind", "status", "--notify", "wake", "--priority", "normal", "--labels", amq.SystemLabel,
			"--subject", subject, "--body", body},
	})
	if sent.ID == "" {
		if err == nil {
			err = fmt.Errorf("amq returned no message id")
		}
		return err
	}
	if err := e.ensureWaker(ctx, to); err != nil {
		fmt.Fprintf(Diagnostics, "notify %s: the waker: %v\n", to.Handle, err)
	}
	return nil
}
