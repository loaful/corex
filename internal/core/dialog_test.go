package core

import (
	"strings"
	"testing"

	"github.com/loaful/corex/internal/detect"
)

// A dialog's notice says what is asked for by the tool and the program, and
// nothing else of the command, which may hold a secret.
func TestADialogsNoticeNamesTheToolAndNoArgument(t *testing.T) {
	for _, c := range []struct{ trust, msg, want string }{
		{"", "approve Bash: rm -rf /srv/hunter2", "for permission: Bash rm"},
		{"", "Approve Bash: touch /tmp/hunter2", "for permission: Bash touch"},
		{"", "approve Bash: /usr/local/bin/git push https://u:hunter2@host/r", "for permission: Bash git"},
		{"", "approve Bash: LANG=C B=2 curl -H hunter2", "for permission: Bash curl"},
		{"", "approve Bash: TOKEN=hunter2 deploy --now", "for permission: Bash deploy"},
		{"", "approve Bash: TOKEN='x hunter2 y' deploy", "for permission: Bash"},
		{"", "approve Bash: TOKEN=\"x hunter2\" deploy", "for permission: Bash"},
		{"", `approve Bash: TOKEN=x\ hunter2 deploy`, "for permission: Bash"},
		{"", "approve Bash: TOKEN=$(cat hunter2 ) deploy", "for permission: Bash"},
		{"", "approve Bash: for x in hunter2; do echo $x; done", "for permission: Bash"},
		{"", "approve Bash: 'hunter2'", "for permission: Bash"},
		{"", "approve Bash: (cd x; hunter2)", "for permission: Bash"},
		{"", "approve Bash: git status\nhunter2", "for permission: Bash git"},
		{"", "approve Bash: ", "for permission: Bash"},
		{"", "approve Edit: /srv/hunter2", "for permission: Edit"},
		{"", "approve mcp__db__query: hunter2", "for permission: mcp__db__query"},
		{"", "Approve plan", "for permission: plan"},
		{"", "Allow hunter2 to run?", "for permission"},
		{"", "", "for permission"},
		{"", "trust this folder", "you to trust its folder"},
		{"", "Trust this folder?", "you to trust its folder"},
		{"", "Trust project folder?", "you to trust its folder"},
		{detect.TrustFolder, "trust hunter2", "you to trust its folder"},
		{detect.TrustSettings, "", "you to trust its folder's settings"},
		{detect.TrustMCP, "", "you to trust an MCP server"},
		{detect.TrustHooks, "", "you to approve its hooks"},
	} {
		got := DialogAsks(c.trust, c.msg)
		if got != c.want || strings.Contains(got, "hunter2") {
			t.Errorf("%q, %q: %q, want %q", c.trust, c.msg, got, c.want)
		}
	}
}

func TestADialogsNoticeSaysWhoAsksAndInWhichEpic(t *testing.T) {
	if title, text := DialogNotice("codex-02 (reviewer)", "billing", "for permission: Bash rm"); title != "corex: billing" || text != "codex-02 (reviewer) asks for permission: Bash rm" {
		t.Errorf("%q | %q", title, text)
	}
	if title, _ := DialogNotice("codex-02", "", "for permission"); title != "corex" {
		t.Errorf("with no Epic: %q", title)
	}
}
