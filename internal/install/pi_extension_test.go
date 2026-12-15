package install

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// piDriver loads the extension into a stand-in for Pi's extension API and
// plays a session through it: its start is refused admission (the adapter
// replies no inbox), mail waits, it runs one turn (a prompt, then the run's
// settle), during which a hook is admitted (the reply names the inbox), and
// new mail arrives while it is idle.
// Each pi.sendMessage prints as a line "SEND <json>"; marks print as "MARK
// <name>".
const piDriver = `
process.env.REX_BLOCK = "block:x";
const { default: extension } = await import(process.argv[2]);
const inbox = process.argv[3];
import * as fs from "node:fs";
const handlers = {};
const pi = {
	on: (name, fn) => { handlers[name] = fn; },
	sendMessage: (message, opts) => console.log("SEND " + JSON.stringify({ content: message.content, opts: opts || {} })),
	setSessionName: () => {},
};
extension(pi);
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
console.log("MARK refused");
await handlers.session_start({}, { sessionManager: { getSessionId: () => "s1" } });
fs.writeFileSync(inbox + "/early.md", "x");
await sleep(800);
console.log("MARK prompt");
await handlers.before_agent_start({});
handlers.agent_start();
await handlers.agent_before_settle({ outcome: "", context: {} });
await sleep(800);
handlers.agent_settled();
console.log("MARK idle");
fs.writeFileSync(inbox + "/late.md", "x");
await sleep(2500);
console.log("MARK done");
process.exit(0);
`

// piStub is a stand-in adapter binary: session-start refuses (no inbox), the
// hook $ADMIT names admits (the inbox), and mail announces what waits in the
// inbox, moving it aside as the adapter's ledger would.
const piStub = `#!/bin/sh
cat >/dev/null
case "$2" in
session-start) echo '{"notice":"refused"}' ;;
"$ADMIT") printf '{"inbox":"%s"}\n' "$INBOX" ;;
mail)
	set -- "$INBOX"/*.md
	if [ -e "$1" ]; then
		names=$(cd "$INBOX" && ls *.md | tr '\n' ' ')
		mkdir -p "$INBOX/../seen" && mv "$INBOX"/*.md "$INBOX/../seen/"
		printf '{"notice":"mail %s"}\n' "$names"
	else
		echo '{}'
	fi ;;
*) echo '{}' ;;
esac
`

// A Pi session refused admission at its start, and admitted at a later hook
// (its prompt, or the settle of a run during which the operator moved the
// blocking window out), watches its inbox from that hook's reply: mail that
// waited is delivered then, and mail that arrives while it is idle starts a
// turn of its own. Before, only session_start armed the watch, so such a Pi
// never heard idle mail.
func TestPiExtensionArmsInboxWhenAdmittedLater(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	for _, admit := range []string{"user-prompt-submit", "settle"} {
		t.Run(admit, func(t *testing.T) { piAdmittedLater(t, node, admit) })
	}
}

func piAdmittedLater(t *testing.T, node, admit string) {
	dir := t.TempDir()
	inbox := filepath.Join(dir, "inbox")
	if err := os.MkdirAll(inbox, 0o700); err != nil {
		t.Fatal(err)
	}
	stub := filepath.Join(dir, "adapter")
	if err := os.WriteFile(stub, []byte(piStub), 0o700); err != nil {
		t.Fatal(err)
	}
	ext := filepath.Join(dir, "extension.mjs")
	if err := os.WriteFile(ext, []byte(piExtension(stub)), 0o600); err != nil {
		t.Fatal(err)
	}
	driver := filepath.Join(dir, "driver.mjs")
	if err := os.WriteFile(driver, []byte(piDriver), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, node, driver, ext, inbox)
	cmd.Env = append(os.Environ(), "INBOX="+inbox, "ADMIT="+admit)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
	phase := ""
	sent := map[string][]string{}
	for _, line := range strings.Split(string(out), "\n") {
		switch {
		case strings.HasPrefix(line, "MARK "):
			phase = strings.TrimPrefix(line, "MARK ")
		case strings.HasPrefix(line, "SEND "):
			sent[phase] = append(sent[phase], strings.TrimPrefix(line, "SEND "))
		}
	}
	// Refused at its start: the notice, and no delivery of the waiting mail.
	if got := sent["refused"]; len(got) != 1 || !strings.Contains(got[0], `"refused"`) {
		t.Errorf("after the refused start: %q\n%s", got, out)
	}
	// Admitted during the turn: the mail that waited is delivered.
	if got := strings.Join(sent["prompt"], "\n"); !strings.Contains(got, "early.md") {
		t.Errorf("the admitting %s delivered no waiting mail: %q\n%s", admit, got, out)
	}
	// Idle: new mail starts a turn of its own.
	got := strings.Join(sent["idle"], "\n")
	if !strings.Contains(got, "late.md") || !strings.Contains(got, `"triggerTurn":true`) {
		t.Errorf("idle mail did not wake the admitted Pi: %q\n%s", got, out)
	}
}

func TestPiExtensionSendsTranscriptPath(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	dir := t.TempDir()
	logPath := filepath.Join(dir, "payloads.jsonl")
	stub := filepath.Join(dir, "adapter")
	stubScript := "#!/bin/sh\n" +
		"body=$(cat)\n" +
		"printf '%s\\t%s\\n' \"$2\" \"$body\" >> \"$LOG\"\n" +
		"echo '{}'\n"
	if err := os.WriteFile(stub, []byte(stubScript), 0o700); err != nil {
		t.Fatal(err)
	}
	ext := filepath.Join(dir, "extension.mjs")
	if err := os.WriteFile(ext, []byte(piExtension(stub)), 0o600); err != nil {
		t.Fatal(err)
	}
	customSessionFile := filepath.Join(dir, "custom-sessions", "2026-11-10_s-custom.jsonl")
	driver := filepath.Join(dir, "driver.mjs")
	driverScript := `
process.env.REX_BLOCK = "block:pi";
const { default: extension } = await import(process.argv[2]);
const sessionFile = process.argv[3];
const handlers = {};
const pi = {
	on: (name, fn) => { handlers[name] = fn; },
	sendMessage: () => {},
	setSessionName: () => {},
};
extension(pi);
await handlers.session_start({}, {
	sessionManager: {
		getSessionId: () => "s-custom",
		getSessionFile: () => sessionFile,
	},
});
await handlers.before_agent_start({});
await handlers.agent_before_settle({ outcome: "completed", context: {} });
process.exit(0);
`
	if err := os.WriteFile(driver, []byte(driverScript), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, node, driver, ext, customSessionFile)
	cmd.Env = append(os.Environ(), "LOG="+logPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
	b, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) < 3 {
		t.Fatalf("expected 3 hook payloads, got %d:\n%s", len(lines), b)
	}
	want := `"transcript_path":"` + customSessionFile + `"`
	for _, event := range []string{"session-start", "user-prompt-submit", "settle"} {
		found := false
		for _, line := range lines {
			if strings.HasPrefix(line, event+"\t") && strings.Contains(line, want) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("%s payload missing %s:\n%s", event, want, b)
		}
	}
}
