package app

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// A Hub inbox entry nobody can hear is shown on the user's desktop, once
// (carryRing). The notice names the Epic, what waits, why nobody heard it, and
// what the user can do: open an agent at the desk the Epic belongs to, in its
// folder, or, for an Epic of no desk, have any agent of the Hub take it over
// (TakeEpic). The report itself stays in the inbox. An event of no Epic (hub
// notify's) is shown by its ref and the hint its program gave.

// noticeWhy is why an entry is shown on the desktop.
type noticeWhy int

const (
	noticeNoOwner noticeWhy = iota
	noticeUnresolved
	noticeClosed
	noticeEvent
)

// showEntry shows x on the user's desktop unless r, its ring, says it was,
// and records in r that it is. shown is false while the notice is owed: the
// desktop refused it (the error), or COREX_NO_DESKTOP turned it off (no
// error). The caller holds LockNotify, so no other process shows x
// meanwhile; one that dies between the two steps shows it again.
func (e Env) showEntry(ctx context.Context, x store.HubInboxEntry, r *store.HubRing, why noticeWhy) (shown bool, err error) {
	if !r.ShownAt.IsZero() {
		return true, nil
	}
	title, text := e.entryNotice(x, why)
	if err := e.notify(ctx, title, text); err != nil {
		if errors.Is(err, errDesktopOff) {
			return false, nil
		}
		return false, fmt.Errorf("the desktop notice of inbox entry %d is not shown yet: %w", x.Seq, err)
	}
	r.ShownAt = e.Now().UTC()
	return true, e.Store.PutHubRing(*r)
}

// entryNotice is x's desktop notice.
func (e Env) entryNotice(x store.HubInboxEntry, why noticeWhy) (title, text string) {
	where := fmt.Sprintf("in the inbox of %s (hub:%d)", x.HubKey.Dir(), x.Seq)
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
	if d := owner.Desk; !d.IsZero() && why != noticeClosed {
		reason := "Nobody is at the desk " + d.Name + "."
		if why == noticeUnresolved {
			reason = "The agent at the desk " + d.Name + " may not have been told."
		}
		return "corex: " + d.Name + " · " + name, fmt.Sprintf("%s waits %s. %s Its folder is %s.", entryWhat(x), where, reason, d.Folder())
	}
	var reason string
	switch why {
	case noticeNoOwner:
		reason = "No live agent owns this Epic."
	case noticeUnresolved:
		reason = "Its owner may not have been told."
	case noticeClosed:
		reason = "The Epic closed before anyone heard it."
	}
	if _, client, err := e.Store.EpicOrigin(x.Epic); why != noticeClosed && err == nil && !client {
		reason += " Any agent in that directory can take it over."
	}
	return "corex: " + name, fmt.Sprintf("%s waits %s. %s", entryWhat(x), where, reason)
}

// noticeOpened tells the user's desktop, once, that an agent or the user
// opened the Epic name for the desk d, or for none: nobody confirmed it, so
// this is where the user sees it.
func (e Env) noticeOpened(ctx context.Context, name string, by core.Handle, d core.Desk) {
	text := "The Epic was opened"
	if by != "" {
		text += " by " + string(by)
	}
	if !d.IsZero() {
		text += " for the desk " + d.Name
	}
	e.desktop(ctx, "corex: "+oneLine(name, notifySummaryMax), text+".")
}

// entryWhat names x's event in a few words.
func entryWhat(x store.HubInboxEntry) string {
	switch {
	case x.Kind == store.InboxHandBack:
		return fmt.Sprintf("Hand-back %d", x.HandBackSeq)
	case x.Kind == store.InboxAmendment:
		return "A proposed amendment"
	case x.Subject == attentionQuestion:
		return "A question for you"
	}
	return "An alert (" + strings.ReplaceAll(strings.TrimPrefix(x.Subject, attentionLeadFlagPfx), "_", " ") + ")"
}
