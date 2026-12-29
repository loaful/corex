package core

import (
	"strings"
	"testing"
)

// A launch label "<role> | <task>" gives the new agent its task; a label the
// adapter wrote for an earlier agent ("<handle> | <task>") gives none, since
// that task was the earlier agent's.
func TestInitialTask(t *testing.T) {
	for label, want := range map[string]string{
		"architect | v0.8.2 review":      "v0.8.2 review",
		"| fix login":                    "fix login",
		"Reviewer-2 |  fix   login ":     "fix login",
		"codex | fix login":              "fix login",
		"reviewer":                       "",
		"architect |   ":                 "",
		"reviewer(codex-01) | fix login": "",
		"claude-06 | adapter docs":       "",
		"architect(agy-06) | pane label": "",
		"orchestrator(pi-02) | ship":     "",
		"shell":                          "",
		"implementer | a|b":              "a/b",
	} {
		if got := InitialTask(label); got != want {
			t.Errorf("InitialTask(%q) = %q, want %q", label, got, want)
		}
	}
}

// The pane-label request stands apart from the AMQ instructions, so an agent
// that never messages anyone still reads it; an agent that starts with a task
// is told what its pane shows instead of being asked for one.
func TestTaskNoticeAsksForATaskOrSaysWhatThePaneShows(t *testing.T) {
	if amq := SessionNotice("claude-06", "", "/x/corex", ""); strings.Contains(amq, "Pane label") || strings.Contains(amq, "title") {
		t.Errorf("the AMQ notice carries the pane-label request:\n%s", amq)
	}
	asked := TaskNotice("claude-06", "", "x title", "")
	if !strings.HasPrefix(asked, "Pane label:") || !strings.Contains(asked, `x title "<task in a few words>"`) {
		t.Errorf("no request for a task:\n%s", asked)
	}
	told := TaskNotice("codex-01", "architect", "x title", "v0.8.2 review")
	if !strings.Contains(told, "`architect(codex-01) | v0.8.2 review`") || strings.Contains(told, "<task in a few words>") {
		t.Errorf("an agent with a task was asked for one:\n%s", told)
	}
}

// The start notice carries what a briefed peer needs to exchange mail, so it
// can work without loading the guide first: the env line, reading, replying,
// sending, ending its turn after a send, and where its result goes. The
// guide stays the place for starting peers.
func TestSessionNoticeCarriesTheMailCommands(t *testing.T) {
	unread := sentence(1, []Sender{ClassifySender(SenderVerdict{Committed: true, Op: OpSend, HasToken: true, From: "pi-01"})}, "/x/corex")
	n := SessionNotice("codex-02", "qa", "/x/corex", unread)
	if bareAmq.MatchString(n) {
		t.Errorf("notice teaches bare amq mail, which skips the gateway:\n%s", n)
	}
	for _, want := range []string{
		"/x/corex mail drain",
		"in its JSON the messages are `data.items`",
		"/x/corex mail reply <id>",
		"/x/corex mail send --to <handle>",
		"end your turn",
		"the agent that briefed you",
		"`/x/corex agent summon <role or handle> --subject \"…\" --body @<brief>`",
		"`/x/corex agent retire <handle>…`",
		"This notice is what you need to begin",
	} {
		if !strings.Contains(n, want) {
			t.Errorf("notice lacks %q:\n%s", want, n)
		}
	}
	if strings.Contains(n, "before messaging other agents") {
		t.Errorf("notice still sends a peer to the guide before any mail:\n%s", n)
	}
}

// A personal agent is not told to mail whoever it likes: its role prompt
// names the agents it writes to.
func TestSessionNoticeOfAStealthRoleSendsItToItsRolePrompt(t *testing.T) {
	for _, role := range []string{PersonalRole} {
		n := SessionNotice("claude-05", role, "/x/corex", "")
		if strings.Contains(n, "send --to <handle>") || !strings.Contains(n, "your role prompt names") || strings.Contains(n, "skill show session") {
			t.Errorf("%s notice:\n%s", role, n)
		}
	}
}

// The pane-label notice says the head before the task already names the
// project or Hub, role, and handle, so the task repeats none of them.
func TestTaskNoticeKeepsTheHeadOutOfTheTask(t *testing.T) {
	for _, task := range []string{"", "fix login"} {
		n := TaskNotice("pi-08", CoordinatorRole, "x title", task)
		for _, want := range []string{
			"The head before `|`",
			"your project or Hub, role, and handle",
			"the task is only the work itself",
			"never a repeated project name, role, `Coordinator`, or `Hub` prefix",
		} {
			if !strings.Contains(n, want) {
				t.Errorf("task %q: the notice lacks %q:\n%s", task, want, n)
			}
		}
	}
}

// A task never repeats the fixed head its label already shows: the project
// name, role, Hub, and handle are dropped when they lead with a separator,
// in any case and stacked; a word that only starts with one, or a name inside
// a sentence, stays.
func TestCleanTaskDropsRepeatedLabelHeadPrefixes(t *testing.T) {
	head := TaskHead{Project: "alpha", Role: CoordinatorRole, Handle: "pi-08"}
	for in, want := range map[string]string{
		"fix login":                                 "fix login",
		"Coordinator: fix login":                    "fix login",
		"coord：fix login":                           "fix login",
		"COORDINATOR - fix login":                   "fix login",
		"alpha: fix login":                          "fix login",
		"alpha：fix login":                           "fix login",
		"alpha — fix login":                         "fix login",
		"alpha · fix login":                         "fix login",
		"alpha Coordinator: fix login":              "fix login",
		"alpha coord: fix login":                    "fix login",
		"personal: fix login":                       "fix login",
		"pi-08: fix login":                          "fix login",
		"Hub: fix login":                            "fix login",
		"Hub 总控: 修复登录":                              "修复登录",
		"alpha Coordinator: Coordinator: fix login": "fix login",
		"alpha: Hub: Coordinator: fix login":        "fix login",
		"coordinate the release":                    "coordinate the release",
		"alpha migration plan":                      "alpha migration plan",
		"review the alpha: plan":                    "review the alpha: plan",
		"personalized setup":                        "personalized setup",
		"alpha Coordinator:":                        "",
		"Coordinator:":                              "",
		"  Hub:   ":                                 "",
		"alpha - fix login":                         "fix login",
		"alpha Coordinator - fix login":             "fix login",
		"alpha·fix login":                           "fix login",
		"alpha-billing: fix login":                  "alpha-billing: fix login",
		"alphacoord: fix login":                     "alphacoord: fix login",
		"Hub-api: fix login":                        "Hub-api: fix login",
		"Hub总控: fix login":                          "Hub总控: fix login",
		"alpha-fix login":                           "alpha-fix login",
		"alpha- fix login":                          "fix login",
		"alpha -fix login":                          "fix login",
		"alpha--billing: fix login":                 "alpha--billing: fix login",
		"alpha-- fix login":                         "alpha-- fix login",
		"alpha-":                                    "",
	} {
		if got := CleanTask(in, head); got != want {
			t.Errorf("CleanTask(%q) = %q, want %q", in, got, want)
		}
	}
	if got := CleanTask("billing: fix", head); got != "billing: fix" {
		t.Errorf("another project's name was stripped: %q", got)
	}
	if got := CleanTask("alpha: fix", TaskHead{Role: PersonalRole, Handle: "pi-08"}); got != "alpha: fix" {
		t.Errorf("a project name was stripped with no project: %q", got)
	}
}
