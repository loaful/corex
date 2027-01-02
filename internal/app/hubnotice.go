package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// A Hub inbox entry nobody can hear is shown on the user's desktop, once,
// unless an endpoint of the Hub tells the user (tellUser). The notice names the
// Epic, what waits, why nobody heard it, and what the user can do: open an
// agent in the project the Epic belongs to, in its folder, or, for an Epic of
// no project, have any agent of the Hub take it over (TakeEpic). The report
// itself stays in the inbox. A message says who sent it and names the project
// it is for. An event of no Epic (hub notify's) is shown by its ref and the
// hint its program gave.
//
// A click on the notice leads to the pane where the user can go on with it
// (clickPane): the Epic's lead (leadPane), the agent that may not have been
// told, the one that answered the user (answererPane), or the Coordinator that
// is late with a task. A closed Epic, a program's event, and any other message
// to one who is not there have none.

// noticeWhy is why an entry is shown on the desktop.
type noticeWhy int

const (
	noticeNoOwner noticeWhy = iota
	noticeUnresolved
	noticeClosed
	noticeEvent
)

// showEntry shows x on the user's desktop unless r, its ring, says it was, and
// records in r that it is. untold is the agent that may not have been told, for
// noticeUnresolved. shown is false while the
// notice is owed: the desktop refused it (the error), or COREX_NO_DESKTOP
// turned it off (no error). The caller holds LockNotify, so no other process
// shows x meanwhile; one that dies between the two steps shows it again.
func (e Env) showEntry(ctx context.Context, x store.HubInboxEntry, r *store.HubRing, why noticeWhy, untold agent) (shown bool, err error) {
	if !r.ShownAt.IsZero() {
		return true, nil
	}
	title, text := e.entryNotice(x, why)
	if err := e.notify(ctx, e.clickPane(x, why, untold), title, text); err != nil {
		if errors.Is(err, errDesktopOff) {
			return false, nil
		}
		return false, fmt.Errorf("the desktop notice of inbox entry %d is not shown yet: %w", x.Seq, err)
	}
	r.ShownAt = e.Now().UTC()
	return true, e.Store.PutHubRing(*r)
}

// clickPane is where a click on x's notice leads, the zero Location for
// nowhere or for a pane that cannot be found out: the notice is shown all the
// same. That a task is late leads to whoever holds the project that has not taken
// it up, whoever hears of it.
func (e Env) clickPane(x store.HubInboxEntry, why noticeWhy, untold agent) Location {
	switch {
	case tellsDesktop(x):
		recs, err := e.agents()
		if err != nil {
			fmt.Fprintf(Diagnostics, "where the notice of inbox entry %d leads: %v\n", x.Seq, err)
			return Location{}
		}
		holder, _ := projectHolder(recs, core.Project{Hub: x.HubKey.Dir(), Name: x.FromProject})
		return holder.pane()
	case why == noticeUnresolved:
		return untold.pane()
	case why == noticeNoOwner && x.Epic != "":
		return e.leadPane(core.SessionKey{Server: x.HubKey.Server(), SessionID: x.Epic})
	case why == noticeEvent:
		return e.answererPane(x)
	}
	return Location{}
}

// leadPane is the pane of the lead of the Epic epic or, when none runs, of the
// one that ran last; the zero Location when none is known.
func (e Env) leadPane(epic core.SessionKey) Location {
	rule, err := e.leadRuleOf(epic)
	if err != nil {
		return Location{}
	}
	recs, err := e.agents()
	if err != nil {
		return Location{}
	}
	var last agent
	for _, r := range recs {
		if r.SessionID != epic.SessionID || epic.Server != "" && r.Server != epic.Server || !rule.holds(r) {
			continue
		}
		if r.Live() {
			return r.pane()
		}
		if at := r.departedAt(); at != nil && (last.departedAt() == nil || at.After(*last.departedAt())) {
			last = r
		}
	}
	return last.pane()
}

// answererPane is the pane of the agent that wrote x, an answer to the user,
// while it runs; the zero Location for another entry, or when its handle is
// another agent's now.
func (e Env) answererPane(x store.HubInboxEntry) Location {
	if x.Kind != store.InboxMessage || x.By == "" {
		return Location{}
	}
	a, ok, err := e.agentOf(x.By)
	if err != nil || !ok || !a.Live() || a.FirstAdoptedAt.After(x.At) {
		return Location{}
	}
	return a.pane()
}

// entryNotice is x's desktop notice.
func (e Env) entryNotice(x store.HubInboxEntry, why noticeWhy) (title, text string) {
	where := fmt.Sprintf("in the inbox of %s (hub:%d)", x.HubKey.Dir(), x.Seq)
	if x.Kind == store.InboxMessage {
		return e.messageNotice(x, why, where)
	}
	if why == noticeEvent {
		if x.Body == "" {
			return "corex: " + x.Subject, "It waits " + where + "."
		}
		return "corex: " + x.Subject, x.Body + "\nIt waits " + where + "."
	}
	name := x.Epic
	if lc, ok, err := e.Store.EpicLifecycle(x.Epic); err == nil && ok && lc.Name != "" {
		name = oneLine(lc.Name, notifySummaryMax)
	}
	owner, err := e.ownerOf(x.HubKey, x.Epic)
	if err != nil {
		fmt.Fprintf(Diagnostics, "%v\n", err)
	}
	if d := owner.Project; !d.IsZero() && why != noticeClosed {
		return e.projectNoticeText(d, name, entryWhat(x), where, why)
	}
	var reason string
	switch {
	case why == noticeClosed:
		reason = "The Epic closed before anyone heard it."
	case why == noticeUnresolved:
		reason = "Its owner may not have been told."
	case owner.channel():
		reason = fmt.Sprintf("Its owner %s cannot be reached.", owner.name())
	default:
		reason = "No live agent owns this Epic."
	}
	if _, client, err := e.Store.EpicOrigin(x.Epic); why != noticeClosed && err == nil && !client {
		reason += " Any agent in that directory can take it over."
	}
	return "corex: " + name, fmt.Sprintf("%s waits %s. %s", entryWhat(x), where, reason)
}

// messageNotice is the desktop notice of the message x, which waits where: an
// answer to the user whole, else who it is for and that nobody is there.
func (e Env) messageNotice(x store.HubInboxEntry, why noticeWhy, where string) (title, text string) {
	if tellsDesktop(x) {
		return "corex: " + x.FromProject, x.Body + "It is " + where + "."
	}
	if why == noticeEvent && x.OnTheWay {
		return "corex: a word from " + x.FromProject, fmt.Sprintf("%s\nIt is %s.", oneLine(x.Body, notifySummaryMax), where)
	}
	if why == noticeEvent {
		return fmt.Sprintf("corex: an answer from %s", cmp.Or(x.FromProject, string(x.By))), fmt.Sprintf("%s\nIt is %s.", oneLine(x.Body, notifySummaryMax), where)
	}
	what := entryWhat(x)
	if x.Project == "" {
		to := cmp.Or(string(x.To), string(x.ToSeat))
		reason := fmt.Sprintf("%s is not there.", to)
		if why == noticeUnresolved {
			reason = fmt.Sprintf("%s may not have been told.", to)
		}
		return "corex: " + to, fmt.Sprintf("%s waits %s. %s", what, where, reason)
	}
	return e.projectNoticeText(core.Project{Hub: x.HubKey.Dir(), Name: x.Project}, "", what, where, why)
}

// projectNoticeText is the desktop notice of what waits where for the project d, of
// the Epic named epic when it is one's.
func (e Env) projectNoticeText(d core.Project, epic, what, where string, why noticeWhy) (title, text string) {
	reason := "Nobody holds the project " + d.Name + "." + e.notOpenedWhy(d)
	if why == noticeUnresolved {
		reason = "The agent that holds the project " + d.Name + " may not have been told."
	}
	title = "corex: " + d.Name
	if epic != "" {
		title += " · " + epic
	}
	return title, fmt.Sprintf("%s waits %s. %s Its folder is %s.", what, where, reason, d.Folder())
}

// noticeOpened tells the user's desktop, once, that an agent or the user
// opened the Epic name for the project d, or for none: nobody confirmed it, so
// this is where the user sees it. A click on it leads to its lead.
func (e Env) noticeOpened(ctx context.Context, lead Location, name string, by core.Handle, d core.Project) {
	text := "The Epic was opened"
	if by != "" {
		text += " by " + string(by)
	}
	if !d.IsZero() {
		text += " for the project " + d.Name
	}
	e.desktop(ctx, lead, "corex: "+oneLine(name, notifySummaryMax), text+".")
}

// entryWhat names x's event in a few words.
func entryWhat(x store.HubInboxEntry) string {
	switch {
	case x.Kind == store.InboxMessage && (x.OnTheWay || x.Reply == store.ReplyProgress):
		return fmt.Sprintf("A word from %s on hub:%d", cmp.Or(x.FromProject, string(x.By)), x.InReplyTo)
	case x.Kind == store.InboxMessage && x.Reply == store.ReplyQuestion:
		return fmt.Sprintf("A question from %s on hub:%d", cmp.Or(x.FromProject, string(x.By)), x.InReplyTo)
	case x.Kind == store.InboxMessage && x.InReplyTo != 0:
		return "An answer from " + cmp.Or(x.FromProject, string(x.By))
	case x.Kind == store.InboxMessage:
		return "A message from " + cmp.Or(x.FromProject, string(x.By))
	case x.Kind == store.InboxHandBack:
		return fmt.Sprintf("Hand-back %d", x.HandBackSeq)
	case x.Kind == store.InboxAmendment:
		return "A proposed amendment"
	case x.Subject == attentionQuestion:
		return "A question for you"
	case x.Subject == attentionAnswer:
		return "An answer from " + string(x.By)
	}
	return "An alert (" + strings.ReplaceAll(strings.TrimPrefix(x.Subject, attentionLeadFlagPfx), "_", " ") + ")"
}
