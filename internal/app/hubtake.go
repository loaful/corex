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
	Owner       core.Handle     `json:"owner"`
	Project     string          `json:"project,omitempty"`
	LastOwner   core.Handle     `json:"last_owner,omitempty"`
	LastProject string          `json:"last_project,omitempty"`
	TakenFrom   core.Handle     `json:"taken_from,omitempty"`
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
	waits, err := e.epicWaits(hub.Dir(), session)
	if err != nil || len(waits) == 0 {
		return u, false, err
	}
	lc, _, err := e.Store.EpicLifecycle(session)
	if err != nil {
		return u, false, err
	}
	owner, err := e.ownerOf(hub, session)
	return UnownedEpic{SessionID: session, Name: lc.Name, Project: owner.Project.Name, LastOwner: owner.Handle, Waits: takeWaits(waits)}, err == nil, err
}

// takeWaits is entries as a listing names them.
func takeWaits(entries []store.HubInboxEntry) []TakeWait {
	out := []TakeWait{}
	for _, x := range entries {
		out = append(out, TakeWait{Seq: x.Seq, At: x.At, Kind: x.Kind, Subject: x.Subject, AmendID: x.AmendID})
	}
	return out
}

// epicWaits is what the Epic session of the Hub at dir waits on, by seq: each entry the bell
// rings for that came after the last word said to the Epic, but an answer of
// its lead, each question still open, and each amendment still proposed.
func (e Env) epicWaits(dir, session string) ([]store.HubInboxEntry, error) {
	entries, _, err := e.Store.QueryHubInbox(dir, store.HubInboxQuery{Epic: session})
	if err != nil {
		return nil, err
	}
	pending, err := e.amendmentsOf(dir, session, false)
	if err != nil {
		return nil, err
	}
	said, open := latestExternalInputSeq(entries, session), openQuestions(entries, session)
	return slices.DeleteFunc(slices.Clone(entries), func(x store.HubInboxEntry) bool {
		if x.Kind == store.InboxAmendment {
			return x.AmendState != store.AmendProposed ||
				!slices.ContainsFunc(pending, func(a AmendView) bool { return a.AmID == x.AmendID })
		}
		b, _ := hubBell(x.Kind, x.Subject, x.AmendState)
		return b != bellRing || isAnswer(x) || x.Seq < said && !slices.ContainsFunc(open, func(q store.HubInboxEntry) bool { return q.Seq == x.Seq })
	}), nil
}

// openQuestions is the questions of session's lead among entries nobody has
// answered: a later word to the Epic answers those before it, but a reply to
// one question leaves the others open.
func openQuestions(entries []store.HubInboxEntry, session string) []store.HubInboxEntry {
	var open []store.HubInboxEntry
	for _, x := range entries {
		switch {
		case x.Epic != session:
		case isQuestion(x):
			open = append(open, x)
		case isExternalInputEntry(x, session):
			if i := slices.IndexFunc(open, func(q store.HubInboxEntry) bool { return x.InReplyTo != 0 && q.Seq == x.InReplyTo }); i >= 0 {
				open = slices.Delete(open, i, i+1)
			} else {
				open = nil
			}
		}
	}
	return open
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
	if !op.Personal() {
		return TakeResult{}, refusal(fault.PermissionDenied, "refused", "only a %s agent of the Epic's Hub takes it over, since its reports ring the agent that does", core.PersonalRole)
	}
	scope, err := e.cockpitScope(op, CockpitViewRequest{Hub: r.Hub})
	if err != nil {
		return TakeResult{}, err
	}
	me, hub := *op.Agent, scope.members[0].Hub
	if hub == "" {
		return TakeResult{}, noHubToTake()
	}
	if err := e.refuseOffProject(me, "takes over no Epic"); err != nil {
		return TakeResult{}, err
	}
	// An owner that is gone is settled first: the check below goes by the
	// records, and refuses what Rex could not say. A dry run asks the same of
	// Rex and changes no record.
	var gone *agent
	if !r.DryRun {
		_ = e.Collect(ctx)
	} else if owner, live, err := e.ownerOnRecord(hub, r.Session); err != nil {
		return TakeResult{}, err
	} else if live {
		if _, is, _ := e.goneFor(ctx, owner); is {
			gone = &owner
		}
	}
	res, from, err := e.takeLocked(ctx, me, hub, r, gone)
	if err != nil {
		return res, err
	}
	if err := e.takePacket(&res, hub); err != nil {
		return res, fmt.Errorf("%s owns %s now; reading what it waits on failed (run the command again): %w", me.Handle, r.Session, err)
	}
	if r.DryRun {
		return res, nil
	}
	if from != nil {
		err := e.tellTaken(ctx, *from, me, res, r.Asked)
		if err != nil {
			fmt.Fprintf(Diagnostics, "tell %s that %s took %s over: %v\n", from.Handle, me.Handle, r.Session, err)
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
func (e Env) takeLocked(ctx context.Context, me agent, hub core.HubKey, r TakeRequest, gone *agent) (res TakeResult, from *agent, err error) {
	unlock, err := e.Store.LockEpicLifecycle(ctx)
	if err != nil {
		return res, nil, err
	}
	defer unlock()
	to := me.owning()
	res = TakeResult{SessionID: r.Session, Hub: hub.Dir(), Owner: me.Handle, Project: to.Project.Name, DryRun: r.DryRun}
	if st, err := e.epicStateOf(r.Session); err != nil {
		return res, nil, err
	} else if st != epicOpen {
		return res, nil, refusal(fault.Conflict, "epic_closed", "the Epic %s is closed, or a close of it began, and nobody takes it over", r.Session)
	}
	links, err := e.linksToEpic(r.Session)
	if err != nil {
		return res, nil, err
	}
	if !slices.ContainsFunc(links, func(l core.Link) bool { return l.Hub == hub }) {
		return res, nil, refused(fmt.Sprintf("%s taking over %s", me.Handle, r.Session), core.Decision{Reason: core.ReasonNotLinked})
	}
	if o, client, err := e.Store.EpicOrigin(r.Session); err != nil {
		return res, nil, err
	} else if client {
		return res, nil, refusal(fault.PermissionDenied, "client_epic", "%s opened the Epic %s, and its user hears its reports there", o.OpenedBy, r.Session)
	}
	lc, _, err := e.Store.EpicLifecycle(r.Session)
	if err != nil {
		return res, nil, err
	}
	res.Name = lc.Name
	was, err := e.ownerOf(hub, r.Session)
	if err != nil {
		return res, nil, err
	}
	res.LastOwner, res.LastProject = was.Handle, was.Project.Name
	if err := e.refuseTake(me, was.Project, r); err != nil {
		return res, nil, err
	}
	owner, live, err := e.hearer(hub, was, 0)
	if err != nil {
		return res, nil, err
	}
	live = live && (gone == nil || !sameBinding(owner, *gone))
	switch {
	case live && was.is(to):
		// Already the caller's (or its project's): nothing changes hands, and the act
		// of taking it up is kept, with the caller beside its project: a task that
		// names the Epic is under way, and the caller hears the project's reports
		// while nobody holds it.
		if !r.DryRun {
			if err := e.noteTaken(hub, r.Session, me); err != nil {
				return res, nil, err
			}
		}
		return res, nil, nil
	case live && !r.Force && owner.Handle == me.Handle:
		// The caller is the agent that hears it already: taking it over names
		// it the Epic's owner rather than the project's.
		live = false
	case live && !r.Force:
		return res, nil, refusal(fault.Conflict, reasonOwnerLive, "%s owns the Epic %s and is live: ask it, or, when the user says so, take it with --force", owner.Handle, r.Session).
			With("owner", string(owner.Handle))
	case live:
		res.TakenFrom, from = owner.Handle, &owner
	}
	res.Changed = true
	if r.DryRun {
		return res, from, nil
	}
	return res, from, e.setOwner(hub, r.Session, to, me)
}

// setOwner makes to the owner ownerOf names, as the personal agent me took the
// Epic: in the Epic's lifecycle, or in its link to hub when no lifecycle speaks
// for the Epic there. The handle beside the project is me's: the agent that last
// took the Epic over hears its reports while nobody holds the project and it has
// no Coordinator to look after it. The caller holds LockEpicLifecycle.
func (e Env) setOwner(hub core.HubKey, session string, to epicOwner, me agent) error {
	now := e.Now().UTC()
	lc, ok, err := e.Store.EpicLifecycle(session)
	if err != nil {
		return err
	}
	if ok && speaksFor(lc, hub) {
		if lc.Project != "" {
			if lc.Taken == nil {
				lc.Taken = map[string]time.Time{}
			}
			lc.Taken[lc.Project] = now
		}
		lc.Project, lc.PersonalHandle, lc.PersonalSessionID, lc.OwnedAt = to.Project.Name, me.Handle, me.SessionID, now
		return e.Store.PutEpicLifecycle(lc)
	}
	links, err := e.linksToEpic(session)
	if err != nil {
		return err
	}
	for _, l := range links {
		if l.Hub == hub {
			l.Project, l.PreferredPersonal, l.OwnedAt = to.Project.Name, me.Handle, now
			return e.Store.UpdateLink(l)
		}
	}
	return fmt.Errorf("%s has no link to %s", session, hub)
}

// noteTaken records that the Epic was taken up with `hub take` by the agent that
// owns it already: a task of its project that came before it is under way, and no
// longer told as late (projecttask.go, begun). The caller holds LockEpicLifecycle.
func (e Env) noteTaken(hub core.HubKey, session string, me agent) error {
	now := e.Now().UTC()
	lc, ok, err := e.Store.EpicLifecycle(session)
	if err != nil || !ok || !speaksFor(lc, hub) {
		return err
	}
	if lc.Project != "" {
		if lc.Taken == nil {
			lc.Taken = map[string]time.Time{}
		}
		lc.Taken[lc.Project] = now
	}
	lc.PersonalHandle, lc.PersonalSessionID, lc.UpdatedAt = me.Handle, me.SessionID, now
	return e.Store.PutEpicLifecycle(lc)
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
	entries, _, err := e.Store.QueryHubInbox(hub.Dir(), store.HubInboxQuery{Epic: res.SessionID})
	if err != nil {
		return err
	}
	res.Questions = []TakeQuestion{}
	for _, x := range openQuestions(entries, res.SessionID) {
		res.Questions = append(res.Questions, TakeQuestion{Seq: x.Seq, At: x.At, By: x.By, Question: x.Body, Choices: slices.Concat([]string{}, x.Choices)})
	}
	res.Amendments, err = e.amendmentsOf(hub.Dir(), res.SessionID, false)
	return err
}

// tellTaken mails from, in corex's name, that me took the Epic of res over, and
// the user's words for it when there are any.
func (e Env) tellTaken(ctx context.Context, from, me agent, res TakeResult, asked string) error {
	name := res.SessionID
	if res.Name != "" {
		name = oneLine(res.Name, notifySummaryMax) + " (" + res.SessionID + ")"
	}
	return e.tell(ctx, from, "notify epic taken over by "+string(me.Handle),
		fmt.Sprintf("%s took over the Epic %s from you with `corex hub take --force`. Its reports ring %s from now on, not you. "+
			"What you know of it that its inbox does not say, mail to %s.\n%s", me.Handle, strconv.Quote(name), me.Handle, me.Handle, relayed(me.Handle, asked)))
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
