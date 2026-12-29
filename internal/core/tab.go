package core

import (
	"regexp"
	"strings"
)

// WindowMode says who names a Rex tab (window), as the adapter's tab ledger
// records it. A tab the ledger does not know has the zero mode. A tab names
// no crew: a crew is its Rex session's.
type WindowMode string

const (
	// WindowAuto is a follower tab: the adapter named it, and while one
	// agent is in it the tab shows that agent's pane label.
	WindowAuto WindowMode = "auto"
	// WindowManual is a tab the user renamed: the adapter leaves it alone.
	WindowManual WindowMode = "manual"
)

var placeholderTab = regexp.MustCompile(`^Window [0-9a-f]{8}$`)

// PlaceholderTab reports whether label is the name Rex gives a window
// nobody named: "Window " and eight lowercase hex digits ("Window 4c6fe88d").
func PlaceholderTab(label string) bool { return placeholderTab.MatchString(label) }

// labelTask is the task of a label the adapter wrote for an agent
// ("<role>(<handle>) | <task>", in a tab behind the project the agent holds,
// ProjectTabLabel); "" for any other label or one with no task.
func labelTask(label string) string {
	_, _, task := splitLabel(label)
	return task
}

// splitLabel is the head, role, and task of a label the adapter wrote for an
// agent, "" for each it lacks and for any other label.
func splitLabel(label string) (head, role, task string) {
	head, tail, _ := strings.Cut(label, "|")
	if i := strings.LastIndex(head, projectSeparator); i >= 0 {
		head = head[i+len(projectSeparator):]
	}
	_, role, adapter := adapterHead(head)
	if !adapter {
		return "", "", ""
	}
	return strings.TrimSpace(head), role, Task(tail)
}

// paneRole is the role a pane head keeps for role, the word a tab uses: a
// tab's "coord" is the pane's CoordinatorRole, and its "hub" and StandbyTab
// are the pane's PersonalRole, since a pane head is read back as a role
// (PaneHead) and a tab never is.
func paneRole(role string) string {
	switch role {
	case coordinatorTab:
		return CoordinatorRole
	case hubTab, StandbyTab:
		return PersonalRole
	}
	return role
}

// adapterTab reports whether label is a name the adapter gives the tab of the
// agent whose tab is to show want: want itself, its pane label (a resume's
// tab opens with it, without the agent's project), or the label a start's tab
// opens with.
func adapterTab(label, want, project string) bool {
	head, role, task := splitLabel(want)
	if head == "" {
		return false
	}
	pane := head
	if task != "" {
		pane += PaneSeparator + task
	}
	if label == want || label == pane || role != "" && label == LaunchLabel(role, task) {
		return true
	}
	// A tab's head word is shorter or names the place where its agent's pane
	// head keeps the role word (coord, hub, standby), and its task may carry a
	// prefix an earlier version kept: a tab opened for the resumed agent shows
	// that pane label, which is still the adapter's when its head is a pane
	// head of the same handle and pane role and its normalized task is the
	// same. The tab's own head must be a pane head as it stands, never a name
	// with a project-like prefix taken off it.
	h, _, ok := adapterHead(head)
	if !ok {
		return false
	}
	lhead, ltail, _ := strings.Cut(label, "|")
	lhead = strings.TrimSpace(lhead)
	lh, lrole, ok := adapterHead(lhead)
	if !ok || lh != h || lrole != paneRole(role) {
		return false
	}
	return CleanTask(Task(ltail), TaskHead{Project: project, Role: lrole, Handle: h}) == task
}

// TabState is a tab's entry in the adapter's tab ledger: its mode, and the
// label the adapter last gave it. The zero TabState is a tab the ledger does
// not know.
type TabState struct {
	Mode WindowMode
	Last string
}

// FollowTab decides what a tab shows: want, the label of the agent in it (its
// pane label, or ProjectTabLabel), while one agent is in it. t is the tab's
// ledger entry, label what the tab shows now, and agents how many of its
// blocks run a live agent; panes without one beside it (a preview, a shell)
// do not count. It returns the entry to record and the label to rename the
// tab to, "" for none.
//
// Only a follower tab follows: one the ledger records as auto, or one it does
// not know that still shows Rex's placeholder or, with one agent in it, a name
// the adapter gave it for that agent (adapterTab: the answer to its opening
// was lost), which it then records as auto. A follower whose label is neither the placeholder, the label the
// adapter last gave it, nor want was renamed by someone else: it becomes
// manual and keeps its name. A follower of several agents, which would
// contend for it, drops the agent's label it shows to that label's task;
// one with no agent changes nothing. A manual tab and an unknown tab with any
// other name are never renamed.
// project is the project name of the agent whose tab is to show want (""
// for none): a tab label may shorten it or hide it when the name holds the
// separator, so it comes from the record and not the label.
func FollowTab(t TabState, label string, agents int, want, project string) (TabState, string) {
	switch t.Mode {
	case "":
		if !PlaceholderTab(label) && (agents != 1 || !adapterTab(label, want, project)) {
			return t, ""
		}
		t = TabState{Mode: WindowAuto, Last: label}
	case WindowAuto:
		if label != t.Last && label != want && !PlaceholderTab(label) {
			return TabState{Mode: WindowManual, Last: t.Last}, ""
		}
	default:
		return t, ""
	}
	if agents > 1 {
		// Several agents share the tab, so one agent's label would read as
		// everyone's (who's TAB column): keep only the task it names, the
		// team's work, and nothing when it names none.
		if task := labelTask(label); task != "" {
			t.Last = task
			return t, task
		}
		return t, ""
	}
	if agents != 1 || want == "" {
		return t, ""
	}
	t.Last = want
	if label == want {
		return t, ""
	}
	return t, want
}
