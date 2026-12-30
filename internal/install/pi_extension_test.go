package install

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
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

// Mid-turn progress events (turn_start, tool_execution_start,
// tool_execution_update, tool_execution_end) call post-tool-use while busy,
// throttled to once per 30s, never from idle or RESCAN_MS mail polls, and
// serialized so in-flight heartbeats finish before settle, agent_settled, or
// session-end.
func TestPiExtensionHeartbeatsThrottledAndSerialized(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	const driver = `
process.env.REX_BLOCK = "block:x";
let fakeNow = 1000000;
const realDateNow = Date.now;
Date.now = () => fakeNow;
let rescanCb = null;
const origSetInterval = globalThis.setInterval;
globalThis.setInterval = (fn, ms, ...args) => {
	if (ms === 30000) {
		rescanCb = fn;
		return { unref() {} };
	}
	return origSetInterval(fn, ms, ...args);
};
globalThis.clearInterval = () => {};

const { default: extension } = await import(process.argv[2]);
const handlers = {};
extension({
	on: (name, fn) => { handlers[name] = fn; },
	sendMessage: () => {},
	setSessionName: () => {},
});
const wait = (ms) => new Promise((r) => setTimeout(r, ms));
const readPostToolLines = async (file) => {
	const fs = await import("node:fs");
	const raw = fs.existsSync(file) ? fs.readFileSync(file, "utf8").trim() : "";
	return raw ? raw.split("\n").filter((l) => l.includes("post-tool-use")) : [];
};
const waitForEnds = async (file, wantEnds) => {
	const end = realDateNow() + 10000;
	while (realDateNow() < end) {
		const lines = await readPostToolLines(file);
		if (lines.filter((l) => l === "END post-tool-use").length >= wantEnds) {
			await wait(50); // allow execFile exit callback and finally() to clear heartbeatInFlight
			return;
		}
		await wait(15);
	}
	throw new Error("timed out waiting for " + wantEnds + " END post-tool-use lines");
};
const logFile = process.env.LOG;

// 1. Session start + idle progress events must not fire post-tool-use.
await handlers.session_start({}, { sessionManager: { getSessionId: () => "s1" } });
handlers.turn_start({ turnIndex: 0 });
handlers.tool_execution_start({ toolName: "bash" });
handlers.tool_execution_update({ toolName: "bash", partialResult: { content: [{ type: "text", text: "out" }] } });
handlers.tool_execution_end({ toolName: "bash" });
await wait(100);

// 2. Turn starts; events within 30s of before_agent_start are throttled.
await handlers.before_agent_start({});
handlers.agent_start();
handlers.turn_start({ turnIndex: 0 });
fakeNow += 15000;
handlers.tool_execution_start({ toolName: "read" });
fakeNow += 14999; // +29999ms since before_agent_start
handlers.tool_execution_end({ toolName: "read" });
// Crossing 30s, a RESCAN_MS mail rescan while busy must never fire post-tool-use.
fakeNow += 1; // +30000ms since before_agent_start
if (rescanCb) await rescanCb();
await wait(100);
if ((await readPostToolLines(logFile)).length !== 0) {
	throw new Error("unexpected post-tool-use before real progress past 30s");
}

// 3. Real progress past 30s triggers one post-tool-use; overlapping progress
// while in flight does not spawn a second child even past 30s.
handlers.tool_execution_end({ toolName: "bash" }); // #1 at t=1030000
fakeNow += 35000; // t=1065000 (past 30s), but #1 is still in flight
handlers.turn_start({ turnIndex: 1 });
await waitForEnds(logFile, 1);
if ((await readPostToolLines(logFile)).length !== 2) {
	throw new Error("overlapping post-tool-use was not suppressed");
}

// 4. After #1 finishes, turn_start at t=1065000 (>= 30s since 1030000) fires #2;
// tool_execution_start is throttled at +29999ms and fires #3 at +30000ms.
handlers.turn_start({ turnIndex: 2 }); // #2 at t=1065000
await waitForEnds(logFile, 2);
fakeNow += 29999; // t=1094999 (< 30s since 1065000)
handlers.tool_execution_start({ toolName: "edit" });
await wait(80);
if ((await readPostToolLines(logFile)).length !== 4) {
	throw new Error("tool_execution_start was not throttled before 30s");
}
fakeNow += 1; // t=1095000 (== 30s since 1065000)
handlers.tool_execution_start({ toolName: "edit" }); // #3 at t=1095000
await waitForEnds(logFile, 3);

// 4b. A single long-running tool emitting streaming tool_execution_update
// refreshes once per 30s before tool_execution_end ever fires; bursty updates
// inside 30s are throttled, and a quiet period with only RESCAN_MS mail polls
// produces no heartbeat.
fakeNow += 10000; // t=1105000 (< 30s since 1095000)
handlers.tool_execution_update({ toolName: "bash", partialResult: { content: [{ type: "text", text: "step 1" }] } });
await wait(80);
if ((await readPostToolLines(logFile)).length !== 6) {
	throw new Error("tool_execution_update was not throttled before 30s");
}
fakeNow += 20000; // t=1125000 (== 30s since 1095000)
handlers.tool_execution_update({ toolName: "bash", partialResult: { content: [{ type: "text", text: "step 2" }] } }); // #4 at t=1125000
await waitForEnds(logFile, 4);
// Quiet control: advance 20m with only RESCAN_MS mail polls and no tool updates -> 0 new heartbeats.
fakeNow += 20 * 60 * 1000; // t=2325000
if (rescanCb) await rescanCb();
await wait(80);
if ((await readPostToolLines(logFile)).length !== 8) {
	throw new Error("quiet period with mail rescan must not fire post-tool-use");
}

// 5. In-flight post-tool-use must finish strictly before settle runs, and
// stray progress events while settling must not start another heartbeat.
fakeNow += 30000; // t=2355000
handlers.tool_execution_end({ toolName: "edit" }); // #5
const settlePromise = handlers.agent_before_settle({ outcome: "completed", context: {} });
fakeNow += 60000; // t=2415000
handlers.tool_execution_end({ toolName: "stray" });
const settleRes = await settlePromise;
if (!settleRes || !settleRes.continue) throw new Error("expected continuation from settle");

// 6. Continuation (agent_start) re-enables heartbeats; abort skips
// agent_before_settle and agent_settled must await the in-flight heartbeat.
handlers.agent_start();
fakeNow += 30000; // t=2445000
handlers.tool_execution_end({ toolName: "bash" }); // #6
await handlers.agent_settled({ aborted: true });
if ((await readPostToolLines(logFile)).filter((l) => l === "END post-tool-use").length !== 6) {
	throw new Error("agent_settled resolved before in-flight post-tool-use finished");
}
console.log("AFTER_ABORT_SETTLED");
// Progress while idle after agent_settled must not fire.
fakeNow += 60000;
handlers.tool_execution_end({ toolName: "idle" });
await wait(100);

// 7. In-flight post-tool-use must finish strictly before session-end on quit.
await handlers.before_agent_start({});
handlers.agent_start();
fakeNow += 30000;
handlers.tool_execution_end({ toolName: "bash" }); // #7
await handlers.session_shutdown({ reason: "quit" });

process.exit(0);
`
	const stub = `#!/bin/sh
cat >/dev/null
ev="$2"
case "$ev" in
post-tool-use)
	echo "BEGIN $ev" >>"$LOG"
	sleep 0.15
	echo "END $ev" >>"$LOG"
	echo '{}'
	;;
session-start)
	echo "EVENT $ev" >>"$LOG"
	printf '{"inbox":"%s"}\n' "$INBOX"
	;;
settle)
	echo "BEGIN $ev" >>"$LOG"
	echo '{"notice":"continue for mail"}'
	;;
*)
	echo "EVENT $ev" >>"$LOG"
	echo '{}'
	;;
esac
`
	dir := t.TempDir()
	inbox := filepath.Join(dir, "inbox")
	if err := os.MkdirAll(inbox, 0o700); err != nil {
		t.Fatal(err)
	}
	stubPath := filepath.Join(dir, "adapter")
	if err := os.WriteFile(stubPath, []byte(stub), 0o700); err != nil {
		t.Fatal(err)
	}
	extPath := filepath.Join(dir, "extension.mjs")
	if err := os.WriteFile(extPath, []byte(piExtension(stubPath)), 0o600); err != nil {
		t.Fatal(err)
	}
	drvPath := filepath.Join(dir, "driver.mjs")
	if err := os.WriteFile(drvPath, []byte(driver), 0o600); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "events.log")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, node, drvPath, extPath)
	cmd.Env = append(os.Environ(), "LOG="+logPath, "INBOX="+inbox)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line != "" && line != "EVENT mail" {
			got = append(got, line)
		}
	}
	want := []string{
		"EVENT session-start",
		"EVENT user-prompt-submit",
		// 1st heartbeat (tool_execution_end at +30s; overlapping turn_start skipped)
		"BEGIN post-tool-use",
		"END post-tool-use",
		// 2nd heartbeat (turn_start at +30s)
		"BEGIN post-tool-use",
		"END post-tool-use",
		// 3rd heartbeat (tool_execution_start at +30s)
		"BEGIN post-tool-use",
		"END post-tool-use",
		// 4th heartbeat (tool_execution_update during a long-running tool at +30s)
		"BEGIN post-tool-use",
		"END post-tool-use",
		// 5th heartbeat serialized strictly before settle (stray during settle ignored)
		"BEGIN post-tool-use",
		"END post-tool-use",
		"BEGIN settle",
		// 6th heartbeat after continuation, drained before agent_settled resolves
		"BEGIN post-tool-use",
		"END post-tool-use",
		// 7th heartbeat on new turn, drained strictly before session-end
		"EVENT user-prompt-submit",
		"BEGIN post-tool-use",
		"END post-tool-use",
		"EVENT session-end",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("event sequence mismatch:\ngot:\n%s\n\nwant:\n%s\n\nraw log:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"), raw)
	}
	if !strings.Contains(string(out), "AFTER_ABORT_SETTLED") {
		t.Fatalf("driver did not reach AFTER_ABORT_SETTLED: %s", out)
	}
}

// Setup upgrades an older installed corex.js (same binary path, marked with
// corex-extension, without mid-turn progress hooks) in place.
func TestPiExtensionSetupUpdatesOlderVersion(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	piDir := filepath.Join(dir, "piagent")
	t.Setenv("PI_CODING_AGENT_DIR", piDir)
	const bin = "/opt/test/corex"
	agents, err := Agents([]core.Kind{core.Pi})
	if err != nil || len(agents) != 1 {
		t.Fatalf("Agents(Pi): %+v %v", agents, err)
	}
	older := "// corex-extension: 1\nconst BIN = \"" + bin + "\";\nexport default function (pi) { pi.on(\"before_agent_start\", async () => {}); }\n"
	if err := os.MkdirAll(filepath.Dir(agents[0].HookFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(agents[0].HookFile, []byte(older), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := Status(agents, bin)
	if err != nil {
		t.Fatal(err)
	}
	var hookItem Item
	for _, it := range st {
		if it.Kind == "hook" {
			hookItem = it
		}
	}
	if hookItem.State != "outdated" {
		t.Fatalf("older pi extension status: %+v, want State=outdated", hookItem)
	}
	items, err := Setup(agents, Options{SelfBin: bin})
	if err != nil {
		t.Fatal(err)
	}
	var setupHook Item
	for _, it := range items {
		if it.Kind == "hook" {
			setupHook = it
		}
	}
	if setupHook.State != "outdated" || setupHook.Change != "updated" {
		t.Fatalf("setup upgrade: %+v, want outdated->updated", setupHook)
	}
	updated, err := os.ReadFile(agents[0].HookFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(updated) != piExtension(bin) {
		t.Fatalf("installed extension does not match current template")
	}
	for _, want := range []string{`pi.on("turn_start"`, `pi.on("tool_execution_start"`, `pi.on("tool_execution_update"`, `pi.on("tool_execution_end"`, `"post-tool-use"`} {
		if !strings.Contains(string(updated), want) {
			t.Errorf("updated Pi extension missing %q", want)
		}
	}
}

// Pi's extension forwards has_ui, source, parent_session, and
// previous_session_file on session hooks, and only sends session-end on quit
// when the session instance was actually adopted (received an inbox).
func TestPiExtensionForwardsSessionMetadataAndGatesSessionEnd(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	const driver = `
process.env.REX_BLOCK = "block:x";
const { default: extension } = await import(process.argv[2]);
const handlers = {};
extension({
	on: (name, fn) => { handlers[name] = fn; },
	sendMessage: () => {},
	setSessionName: () => {},
});
const mode = process.argv[3];
if (mode === "unadopted") {
	// Headless / unadopted subagent: adapter returns {} (no inbox).
	// session_shutdown(quit) must NOT emit session-end.
	await handlers.session_start(
		{ reason: "startup", previousSessionFile: "" },
		{
			hasUI: false,
			sessionManager: {
				getSessionId: () => "sub-1",
				getSessionFile: () => "/sessions/sub-1.jsonl",
				getHeader: () => ({ parentSession: "/sessions/main.jsonl" }),
			},
		},
	);
	await handlers.before_agent_start({});
	await handlers.session_shutdown({ reason: "quit" });
} else if (mode === "adopted") {
	// Interactive session: adapter returns inbox on session-start.
	// Reload must not emit session-end; quit after adoption must emit session-end.
	await handlers.session_start(
		{ reason: "fork", previousSessionFile: "/sessions/prev.jsonl" },
		{
			hasUI: true,
			sessionManager: {
				getSessionId: () => "main-2",
				getSessionFile: () => "/sessions/main-2.jsonl",
				getHeader: () => ({ parentSession: "/sessions/prev.jsonl" }),
			},
		},
	);
	await handlers.session_shutdown({ reason: "reload" });
	await handlers.session_start(
		{ reason: "reload", previousSessionFile: "" },
		{
			hasUI: true,
			sessionManager: {
				getSessionId: () => "main-2",
				getSessionFile: () => "/sessions/main-2.jsonl",
				getHeader: () => ({ parentSession: "/sessions/prev.jsonl" }),
			},
		},
	);
	await handlers.session_shutdown({ reason: "quit" });
}
process.exit(0);
`
	const stub = `#!/bin/sh
body=$(cat)
printf '%s %s\n' "$2" "$body" >>"$LOG"
if [ "$ADOPT" = "1" ] && [ "$2" = "session-start" ]; then
	printf '{"inbox":"%s"}\n' "$INBOX"
else
	echo '{}'
fi
`
	dir := t.TempDir()
	inbox := filepath.Join(dir, "inbox")
	if err := os.MkdirAll(inbox, 0o700); err != nil {
		t.Fatal(err)
	}
	stubPath := filepath.Join(dir, "adapter")
	if err := os.WriteFile(stubPath, []byte(stub), 0o700); err != nil {
		t.Fatal(err)
	}
	extPath := filepath.Join(dir, "extension.mjs")
	if err := os.WriteFile(extPath, []byte(piExtension(stubPath)), 0o600); err != nil {
		t.Fatal(err)
	}
	drvPath := filepath.Join(dir, "driver.mjs")
	if err := os.WriteFile(drvPath, []byte(driver), 0o600); err != nil {
		t.Fatal(err)
	}

	run := func(mode, adopt string) []string {
		t.Helper()
		logPath := filepath.Join(dir, mode+".log")
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, node, drvPath, extPath, mode)
		cmd.Env = append(os.Environ(), "LOG="+logPath, "INBOX="+inbox, "ADOPT="+adopt)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s: node: %v\n%s", mode, err, out)
		}
		raw, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatal(err)
		}
		var lines []string
		for _, l := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
			if l != "" && !strings.HasPrefix(l, "mail ") {
				lines = append(lines, l)
			}
		}
		return lines
	}

	unadopted := run("unadopted", "0")
	if len(unadopted) != 2 {
		t.Fatalf("unadopted events = %q, want exactly session-start and user-prompt-submit (no session-end)", unadopted)
	}
	for _, want := range []string{
		`"has_ui":false`,
		`"source":"startup"`,
		`"parent_session":"/sessions/main.jsonl"`,
		`"previous_session_file":""`,
	} {
		if !strings.Contains(unadopted[0], want) {
			t.Errorf("unadopted session-start missing %s: %s", want, unadopted[0])
		}
	}
	if !strings.Contains(unadopted[1], `"has_ui":false`) || !strings.Contains(unadopted[1], `"parent_session":"/sessions/main.jsonl"`) {
		t.Errorf("unadopted user-prompt-submit did not carry has_ui/parent_session: %s", unadopted[1])
	}

	adopted := run("adopted", "1")
	if len(adopted) != 3 || !strings.HasPrefix(adopted[0], "session-start ") || !strings.HasPrefix(adopted[1], "session-start ") || !strings.HasPrefix(adopted[2], "session-end ") {
		t.Fatalf("adopted events = %q, want [session-start, session-start, session-end]", adopted)
	}
	for _, want := range []string{
		`"has_ui":true`,
		`"source":"fork"`,
		`"parent_session":"/sessions/prev.jsonl"`,
		`"previous_session_file":"/sessions/prev.jsonl"`,
	} {
		if !strings.Contains(adopted[0], want) {
			t.Errorf("adopted session-start missing %s: %s", want, adopted[0])
		}
	}
}
