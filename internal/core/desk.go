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

// coordinatorTab is CoordinatorRole in a tab, where a row of them leaves less
// room than a pane head has. A pane head is read back as a role (Role) and
// keeps the whole word; a tab never is.
const coordinatorTab = "coord"

// StandbyTab is what the tab of an agent beside the holder of an appointed
// project's desk calls it. It is no role: the agent is a personal one, which
// takes the desk once nobody holds it.
const StandbyTab = "standby"

// DeskTabLabel is the label of the tab of an agent h at the desk d, of role or
// StandbyTab: the desk before the handle, so a row of tabs reads by what each
// is for.
func DeskTabLabel(d Desk, h Handle, role, task string) string {
	if role == CoordinatorRole {
		role = coordinatorTab
	}
	return Task(d.Name) + deskSeparator + PaneLabel(h, role, task)
}

// DeskItem is one thing that waits at a desk, as its holder's start notice
// names it: with what it is about, and in as few words as still name it and
// each entry of it.
type DeskItem struct{ Full, Short string }

// HeldDesk is a desk as its holder is told of it at every start (StartParts).
// Messages is every message to the desk that
// nothing has answered, and Epics every open Epic of it,
// with what waits on it.
type HeldDesk struct {
	Desk     Desk
	Messages []DeskItem
	Epics    []DeskItem
}

// items is everything that waits at h, in the order it is listed.
func (h HeldDesk) items() int { return len(h.Messages) + len(h.Epics) }

// within is the notice of h in at most room units. It names everything: what
// does not fit in full, in short. Only when the short ones alone are more than
// room does it leave some out (all is false), and then it says how many, first,
// and where to read them.
func (h HeldDesk) within(room int) (s string, all bool) {
	for full := h.items(); full >= 0; full-- {
		if s = h.notice(full, h.items()); ContextLen(s) <= room {
			return s, true
		}
	}
	for shown := h.items() - 1; shown >= 0; shown-- {
		if s = h.notice(0, shown); ContextLen(s) <= room {
			break
		}
	}
	return s, false
}

// notice names the first full of h's items in full, those up to shown in
// short, and counts the rest.
func (h HeldDesk) notice(full, shown int) string {
	d := h.Desk
	s := fmt.Sprintf("Project: you hold the project `%s` of the Hub %s, and nobody else does while you run. "+
		"The page of its folder is %s: read it before you start. "+
		"Every Epic you open belongs to this project, and its reports ring you. "+
		"`corex project list` names the other projects, and `corex project send <project> --body \"…\"` writes to one.", d.Name, d.Hub, d.Page())
	if left := h.items() - shown; left > 0 {
		s += fmt.Sprintf(" %d of what waits here is not in this notice: run `corex project list --project %s` before anything else.", left, ShellWord(d.Name))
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
	if len(h.Messages) > 0 {
		s += fmt.Sprintf("\nMessages to the project that nothing has answered (%d), quoted from their senders (answer one with `corex hub reply <its number> --body \"…\"`):", len(h.Messages))
		list(h.Messages)
	}
	if len(h.Epics) == 0 {
		return s + "\nThe project has no open Epic."
	}
	s += fmt.Sprintf("\nThe project's open Epics (%d), each with the inbox entries nothing has answered (read one with `corex hub inbox --since <its number - 1> --limit 1`):", len(h.Epics))
	list(h.Epics)
	return s
}

// offDesk is what every agent that has a desk and does not hold it is told of
// what that means.
const offDesk = "nothing of the project rings you, and you open and take over no Epic. "

// whenFree is when an agent of a desk gets it once nobody holds it: at its next
// start, or, where the user appointed a Coordinator (appointed) and so wants
// one there, already at the user's next prompt to it.
func whenFree(appointed bool) string {
	if appointed {
		return "at the user's next prompt to you, or your next start,"
	}
	return "at your next start"
}

// EmptyDeskNotice is what an agent of d that does not hold it is told at a
// start while nobody does: its session is not of d's Hub, or it is (here) and
// the holder left since the agent was adopted.
func EmptyDeskNotice(d Desk, here, appointed bool) string {
	if here {
		return fmt.Sprintf("Project: nobody holds the project `%s` of the Hub %s now, and neither do you: its holder left as you started. Until you hold it "+offDesk+
			"You get it %s. Tell the user so.", d.Name, d.Hub, strings.TrimSuffix(whenFree(appointed), ","))
	}
	return fmt.Sprintf("Project: your project is `%s` of the Hub %s, and this Rex session is not of that Hub, so you do not hold it: "+offDesk+
		"You get it at your next start in a session of that Hub, once nobody holds it.", d.Name, d.Hub)
}

// BystanderNotice is what an agent of d is told at a start while holder holds
// it.
func BystanderNotice(d Desk, holder Handle, appointed bool) string {
	return fmt.Sprintf("Project: %s holds the project `%s` of the Hub %s, so you do not: "+offDesk+"Tell the user so. "+
		"What belongs to the project goes to %s: `corex mail send --to %s --subject \"…\" --body \"…\"`. "+
		"You get the project %s after %s left.", holder, d.Name, d.Hub, holder, holder, whenFree(appointed), holder)
}
