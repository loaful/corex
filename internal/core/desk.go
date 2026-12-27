package core

import (
	"fmt"
	"path/filepath"
	"strings"
	"unicode"
)

// Desk is a place of a Hub where one personal agent works at a time: a folder
// directly under the Hub's projects directory, by its name. An agent first
// adopted in the folder has the desk for good (store.Identity.Desk); at most
// one live agent holds it (store.Lease.HoldsDesk). corex reads the folder's
// name and whether it exists, and nothing in it.
type Desk struct {
	// Hub is the Hub's canonical directory, without the Rex server its key
	// names: a desk outlives a server.
	Hub  string `json:"hub"`
	Name string `json:"name"`
}

// IsZero reports whether d is no desk.
func (d Desk) IsZero() bool { return d == Desk{} }

// DesksDir is the directory of the Hub hub whose folders are its desks.
func DesksDir(hub string) string { return filepath.Join(hub, "projects") }

// Folder is d's folder, which an agent is opened in to work at d.
func (d Desk) Folder() string { return filepath.Join(DesksDir(d.Hub), d.Name) }

// Page is the page of d's folder: what the user and the agents before keep
// there for whoever works at d. corex never reads it.
func (d Desk) Page() string { return filepath.Join(d.Folder(), "CLAUDE.md") }

// ValidDeskName reports whether a folder named name can be a desk: one path
// element, not hidden, that a notice can show on one line.
func ValidDeskName(name string) bool {
	return name != "" && name[0] != '.' && !strings.ContainsAny(name, `/\`) &&
		!strings.ContainsFunc(name, func(r rune) bool { return unicode.IsControl(r) || EscapeVisible(string(r)) != string(r) })
}

// deskSeparator divides a tab's label into the desk and the pane label of the
// agent that holds it.
const deskSeparator = " · "

// DeskTabLabel is the label of the tab of d's holder: the desk before the
// handle, so a row of tabs reads by what each is for.
func DeskTabLabel(d Desk, paneLabel string) string { return Task(d.Name) + deskSeparator + paneLabel }

// deskNoticeMax is the most a holder's notice takes of its start notice, in
// ContextLen's units: with the identity before it and the lines around it, it
// stays within StartBudget once the prompts are pointers.
const deskNoticeMax = 5000

// DeskItem is one thing that waits at a desk, as its holder's start notice
// names it: with what it is about, and in as few words as still name it and
// each entry of it.
type DeskItem struct{ Full, Short string }

// HolderNotice is what the holder of d is told at every start; messages is
// every message to the desk that nothing has answered, and epics every open
// Epic of the desk, with what waits on it. Each is named, those that do not
// fit in full in short. Only when the short ones alone are more than a hook
// can carry does the notice say how many it leaves out, and where to read them
// first.
func HolderNotice(d Desk, messages, epics []DeskItem) string {
	var s string
	all := len(messages) + len(epics)
	for full := all; full >= 0; full-- {
		if s = holderNotice(d, messages, epics, full, all); ContextLen(s) <= deskNoticeMax {
			return s
		}
	}
	for shown := all - 1; shown >= 0; shown-- {
		if s = holderNotice(d, messages, epics, 0, shown); ContextLen(s) <= deskNoticeMax {
			break
		}
	}
	return s
}

// holderNotice is HolderNotice with the first full of its items, messages and
// then Epics, in full, the others in short, and those from shown on only
// counted.
func holderNotice(d Desk, messages, epics []DeskItem, full, shown int) string {
	s := fmt.Sprintf("Desk: you hold the desk `%s` of the Hub %s, and nobody else does while you run. "+
		"The page of its folder is %s: read it before you start. "+
		"Every Epic you open belongs to this desk, and its reports ring you. "+
		"`corex desk list` names the other desks, and `corex desk send <desk> --body \"…\"` writes to one.", d.Name, d.Hub, d.Page())
	if left := len(messages) + len(epics) - shown; left > 0 {
		s += fmt.Sprintf(" %d of what waits here is not in this notice: run `corex desk list --desk %s` before anything else.", left, shellWord(d.Name))
	}
	i := 0
	list := func(items []DeskItem) {
		for _, x := range items {
			switch {
			case i < full:
				s += "\n- " + x.Full
			case i < shown:
				s += "\n- " + x.Short
			}
			i++
		}
	}
	if len(messages) > 0 {
		s += fmt.Sprintf("\nMessages to the desk that nothing has answered (%d), quoted from their senders (answer one with `corex hub reply <its number> --body \"…\"`):", len(messages))
		list(messages)
	}
	if len(epics) == 0 {
		return s + "\nThe desk has no open Epic."
	}
	s += fmt.Sprintf("\nThe desk's open Epics (%d), each with the inbox entries nothing has answered (read one with `corex hub inbox --since <its number - 1> --limit 1`):", len(epics))
	list(epics)
	return s
}

// offDesk is what every agent that has a desk and does not hold it is told of
// what that means.
const offDesk = "nothing of the desk rings you, and you open and take over no Epic. "

// EmptyDeskNotice is what an agent of d that does not hold it is told at a
// start while nobody does: its session is not of d's Hub, or it is (here) and
// the holder left since the agent was adopted.
func EmptyDeskNotice(d Desk, here bool) string {
	if here {
		return fmt.Sprintf("Desk: nobody holds the desk `%s` of the Hub %s now, and neither do you: its holder left as you started. Until you hold it "+offDesk+
			"You get it at your next start. Tell the user so.", d.Name, d.Hub)
	}
	return fmt.Sprintf("Desk: your desk is `%s` of the Hub %s, and this Rex session is not of that Hub, so you do not hold it: "+offDesk+
		"You get it at your next start in a session of that Hub, once nobody holds it.", d.Name, d.Hub)
}

// BystanderNotice is what an agent of d is told at a start while holder holds
// it.
func BystanderNotice(d Desk, holder Handle) string {
	return fmt.Sprintf("Desk: %s holds the desk `%s` of the Hub %s, so you do not: "+offDesk+"Tell the user so. "+
		"What belongs to the desk goes to %s: `corex mail send --to %s --subject \"…\" --body \"…\"`. "+
		"You get the desk at your next start after %s left.", holder, d.Name, d.Hub, holder, holder, holder)
}
