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
// fs.watch is deaf here, as macOS leaves it for many seconds while other
// programs write many files: mail must not wait for its events.
// Each pi.sendMessage prints as a line "SEND <json>"; marks print as "MARK
// <name>". What must come is waited for, however slow the host; what must not
// is given 800 ms.
const piDriver = `
import fs from "node:fs";
import { syncBuiltinESMExports } from "node:module";
fs.watch = () => ({ close() {} });
syncBuiltinESMExports();
process.env.REX_BLOCK = "block:x";
const { default: extension } = await import(process.argv[2]);
const inbox = process.argv[3];
const handlers = {};
const pi = {
	on: (name, fn) => { handlers[name] = fn; },
	sendMessage: (message, opts) => {
		const line = JSON.stringify({ content: message.content, opts: opts || {} });
		console.log("SEND " + line);
		sent += line;
	},
	setSessionName: () => {},
};
let sent = "";
extension(pi);
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const heard = async (name) => {
	for (const end = Date.now() + 20000; !sent.includes(name) && Date.now() < end; ) await sleep(20);
};
console.log("MARK refused");
await handlers.session_start({}, { sessionManager: { getSessionId: () => "s1" } });
fs.writeFileSync(inbox + "/early.md", "x");
await sleep(800);
console.log("MARK prompt");
await handlers.before_agent_start({});
handlers.agent_start();
await handlers.agent_before_settle({ outcome: "", context: {} });
await heard("early.md");
handlers.agent_settled();
console.log("MARK idle");
fs.writeFileSync(inbox + "/late.md", "x");
await heard("late.md");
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
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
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

// A hook's reply that names another inbox (the session was adopted anew under
// another handle) moves the watch there: mail in it starts a turn.
func TestPiExtensionFollowsItsInbox(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	const driver = `
import * as fs from "node:fs";
process.env.REX_BLOCK = "block:x";
const { default: extension } = await import(process.argv[2]);
const handlers = {};
let heard;
const mail = new Promise((r) => { heard = r; });
extension({ on: (name, fn) => { handlers[name] = fn; }, sendMessage: (m) => heard(m.content), setSessionName: () => {} });
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
await handlers.session_start({}, { sessionManager: { getSessionId: () => "s1" } });
await handlers.before_agent_start({});
await sleep(1000); // past the look that follows arming
fs.writeFileSync(process.env.SECOND + "/late.md", "x");
console.log(await Promise.race([mail, sleep(5000).then(() => "no mail")]));
process.exit(0);
`
	const stub = `#!/bin/sh
cat >/dev/null
case "$2" in
session-start) printf '{"inbox":"%s"}\n' "$FIRST" ;;
user-prompt-submit) printf '{"inbox":"%s"}\n' "$SECOND" ;;
mail) if [ -e "$SECOND/late.md" ]; then echo '{"notice":"mail late"}'; else echo '{}'; fi ;;
*) echo '{}' ;;
esac
`
	dir := t.TempDir()
	path := func(name string) string { return filepath.Join(dir, name) }
	for _, d := range []string{"first", "second"} {
		if err := os.Mkdir(path(d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for name, text := range map[string]string{"adapter": stub, "extension.mjs": piExtension(path("adapter")), "driver.mjs": driver} {
		if err := os.WriteFile(path(name), []byte(text), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, node, path("driver.mjs"), path("extension.mjs"))
	cmd.Env = append(os.Environ(), "FIRST="+path("first"), "SECOND="+path("second"))
	out, err := cmd.CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "mail late" {
		t.Fatalf("mail in the second inbox: %v, %q", err, out)
	}
}

// The extension reports Pi's session file with every hook, wherever Pi's
// --session-dir or settings put it, so the watchdog reads that transcript;
// a Pi whose session manager has no getSessionFile sends none.
func TestPiExtensionReportsItsSessionFile(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	const driver = `
process.env.REX_BLOCK = "block:x";
const { default: extension } = await import(process.argv[2]);
const handlers = {};
extension({ on: (name, fn) => { handlers[name] = fn; }, sendMessage: () => {}, setSessionName: () => {} });
const sm = process.argv[3] === "file"
	? { getSessionId: () => "s1", getSessionFile: () => "/sessions/2026_s1.jsonl" }
	: { getSessionId: () => "s1" };
await handlers.session_start({}, { sessionManager: sm });
await handlers.before_agent_start({});
process.exit(0);
`
	dir := t.TempDir()
	stub := filepath.Join(dir, "adapter")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\ncat >>\"$LOG\"\necho >>\"$LOG\"\necho '{}'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	ext := filepath.Join(dir, "extension.mjs")
	if err := os.WriteFile(ext, []byte(piExtension(stub)), 0o600); err != nil {
		t.Fatal(err)
	}
	drv := filepath.Join(dir, "driver.mjs")
	if err := os.WriteFile(drv, []byte(driver), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ mode, want string }{
		{"file", `"transcript_path":"/sessions/2026_s1.jsonl"`},
		{"none", ""},
	} {
		log := filepath.Join(dir, c.mode+".log")
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		cmd := exec.CommandContext(ctx, node, drv, ext, c.mode)
		cmd.Env = append(os.Environ(), "LOG="+log)
		out, err := cmd.CombinedOutput()
		cancel()
		if err != nil {
			t.Fatalf("%s: node: %v\n%s", c.mode, err, out)
		}
		raw, _ := os.ReadFile(log)
		lines := strings.Fields(strings.TrimSpace(string(raw)))
		if len(lines) != 2 {
			t.Fatalf("%s: %d hook payloads, want 2:\n%s", c.mode, len(lines), raw)
		}
		for _, l := range lines {
			if c.want != "" && !strings.Contains(l, c.want) || c.want == "" && strings.Contains(l, "transcript_path") {
				t.Errorf("%s: payload %s", c.mode, l)
			}
		}
	}
}
