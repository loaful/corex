package core

import (
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/loaful/corex/internal/detect"
)

// DialogStands is how long a permission or trust dialog stands before the user
// is told of it. One that a hook of the harness answers, or that the harness
// shows only while it starts, is gone within a second, and the user who sits
// at the pane has often answered by then; two seconds more cost one who does
// not little.
const DialogStands = 2 * time.Second

// DialogNotice is the desktop notice of a permission or trust dialog that who
// waits at, in the Epic named epic ("" for none).
func DialogNotice(who, epic, asks string) (title, text string) {
	title = "corex"
	if epic != "" {
		title += ": " + epic
	}
	return title, who + " asks " + asks
}

// DialogAsks says in a few words what a dialog asks for: whom or what to
// trust, or else the tool that msg, its harness's status message, names, with
// the program a shell command starts with. The rest of msg stays out of it: a
// command may hold a secret.
func DialogAsks(trust, msg string) string {
	switch trust {
	case "":
	case detect.TrustSettings:
		return "you to trust its folder's settings"
	case detect.TrustMCP:
		return "you to trust an MCP server"
	case detect.TrustHooks:
		return "you to approve its hooks"
	default:
		return "you to trust its folder"
	}
	if trustFolderMsg.MatchString(msg) {
		return "you to trust its folder"
	}
	asks := "for permission"
	m := approveMsg.FindStringSubmatch(msg)
	if m == nil {
		return asks
	}
	asks += ": " + m[1]
	if m[1] == "Bash" {
		if p := programOf(m[2]); p != "" {
			asks += " " + p
		}
	}
	return asks
}

var (
	// approveMsg is how Claude Code and Antigravity word a permission: "approve
	// Bash: git push", "Approve plan".
	approveMsg = regexp.MustCompile(`(?s)^[Aa]pprove ([A-Za-z][A-Za-z0-9_-]{0,63})(?:: (.*))?$`)
	// trustFolderMsg is how each harness words the trust of a folder: "trust
	// this folder", "Trust this folder?", "Trust project folder?".
	trustFolderMsg = regexp.MustCompile(`^[Tt]rust (this|project) folder\??$`)
	// plainAssignment is a variable set before a command, with a value that
	// ends where the word does: a quote, an escape, or a substitution may go
	// on in the next word, which is then no program.
	plainAssignment = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=[A-Za-z0-9_./:@%+=,-]*$`)
	programWord     = regexp.MustCompile(`^[A-Za-z0-9_./~+-]+$`)
	programName     = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9._+-]{0,31}$`)
	shellWords      = []string{"if", "for", "while", "until", "case", "do", "then", "else", "function", "select", "time"}
)

// programOf is the program command starts with, "" when its first words do
// not say it plainly.
func programOf(command string) string {
	for _, w := range strings.Fields(command) {
		if plainAssignment.MatchString(w) {
			continue
		}
		name := path.Base(w)
		if !programWord.MatchString(w) || !programName.MatchString(name) || slices.Contains(shellWords, name) {
			return ""
		}
		return name
	}
	return ""
}
