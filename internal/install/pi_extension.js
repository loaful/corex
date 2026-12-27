// corex-extension: 1
// Installed by "corex install setup". Remove it with "corex install remove".
//
// Delivers AMQ mail to this Pi session inside Pi's process: nothing is typed
// into the terminal. The adapter binary decides identity and what to
// announce; this file decides only how Pi receives it: a turn of its own when
// idle, steered into a running turn, held while a dialog waits on the user.
import { execFile } from "node:child_process";
import * as fs from "node:fs";

const BIN = "__COREX__";
const DEBOUNCE_MS = 300;
// The inbox directory is polled (one stat a look), not watched by fs.watch:
// while other programs write many files, macOS drops its events or brings them
// ten seconds late.
const LOOK_MS = 500;
// Asks the adapter again without new mail: it reminds of mail left undrained.
const RESCAN_MS = 30000;

// hook runs one adapter hook and returns its JSON reply ({} on any failure:
// the adapter logs its own errors, and Pi must keep working without it).
function hook(event, input) {
	return new Promise((resolve) => {
		const child = execFile(BIN, ["hook", event, "--agent", "pi"], { timeout: 5000 }, (_err, stdout) => {
			try {
				resolve(JSON.parse(stdout || "{}"));
			} catch {
				resolve({});
			}
		});
		child.stdin.on("error", () => {});
		child.stdin.end(JSON.stringify(input));
	});
}

export default function (pi) {
	if (!process.env.REX_BLOCK) return; // outside Rex the adapter does nothing

	let sessionId = "";
	let watched; // the inbox directory
	let rescan;
	let debounce;
	let busy = false; // a run is active: deliver into it
	let continued = false; // this run was already continued for mail
	let prompting = 0; // dialogs waiting on the user: deliver nothing meanwhile

	let transcriptPath = ""; // the session file, wherever Pi's settings put it
	const input = (extra) => ({
		session_id: sessionId,
		agent_pid: process.pid,
		...(transcriptPath ? { transcript_path: transcriptPath } : {}),
		...extra,
	});
	// ask runs a hook and shows the title it carries (the agent's pane label)
	// as this session's name. The adapter sends one only when it changed. A
	// reply that names the inbox adopted this session: at its start, or at a
	// later hook once a refusal no longer holds; the watch starts from it.
	const ask = async (event, extra) => {
		const r = await hook(event, input(extra));
		if (r.title && typeof pi.setSessionName === "function") pi.setSessionName(r.title);
		if (r.inbox) arm(r.inbox);
		return r;
	};

	const deliver = async () => {
		// Asking the adapter would mark the mail announced; while a dialog
		// waits on the user, leave it unannounced and deliver once it closes.
		if (prompting > 0) return;
		// idle lets the adapter remind of mail announced but never drained.
		const r = await ask("mail", { idle: !busy });
		if (!r.notice) return;
		const message = { customType: "amq", content: r.notice, display: true };
		pi.sendMessage(message, busy ? { deliverAs: "steer" } : { triggerTurn: true });
	};
	const schedule = () => {
		clearTimeout(debounce);
		debounce = setTimeout(deliver, DEBOUNCE_MS);
	};
	const disarm = () => {
		if (watched) fs.unwatchFile(watched, schedule);
		watched = undefined;
		clearInterval(rescan);
		rescan = undefined;
		clearTimeout(debounce);
	};
	// arm watches inbox for mail, from the first reply that names it (ask): a
	// session adopted anew under another handle has another inbox.
	const arm = (inbox) => {
		if (watched === inbox) return;
		disarm();
		watched = inbox;
		fs.watchFile(inbox, { interval: LOOK_MS }, schedule);
		rescan = setInterval(deliver, RESCAN_MS);
		schedule(); // mail that arrived before the watch began
	};

	pi.on("session_start", async (_event, ctx) => {
		disarm(); // a reload or session switch starts over
		sessionId = ctx.sessionManager.getSessionId();
		transcriptPath = typeof ctx.sessionManager.getSessionFile === "function" ? ctx.sessionManager.getSessionFile() || "" : "";
		const r = await ask("session-start", {});
		if (r.notice) pi.sendMessage({ customType: "amq", content: r.notice, display: false });
	});

	// A run is starting from a prompt: news meant for the next prompt (an agent
	// started beside this one) rides along instead of starting a turn itself.
	pi.on("before_agent_start", async () => {
		const r = await ask("user-prompt-submit", {});
		if (!r.notice) return;
		return { message: { customType: "amq", content: r.notice, display: true } };
	});

	pi.on("agent_start", () => {
		busy = true;
		continued = false;
	});
	pi.on("agent_settled", () => {
		busy = false;
	});
	pi.on("ui_prompt_start", () => {
		prompting++;
	});
	pi.on("ui_prompt_end", () => {
		prompting = Math.max(0, prompting - 1);
		if (prompting === 0) schedule();
	});

	// The run is about to end: report an errored run, or continue once when
	// mail is unread.
	pi.on("agent_before_settle", async (event) => {
		const outcome = event?.outcome || "";
		let errorMessage = "";
		const msgs = event?.context?.contextMessages || event?.context?.llmMessages;
		if (Array.isArray(msgs)) {
			// This run's messages only: stop at the user message that started it.
			for (let i = msgs.length - 1; i >= 0 && msgs[i]?.role !== "user"; i--) {
				const m = msgs[i];
				if (m?.role === "assistant" && typeof m.errorMessage === "string" && m.errorMessage) {
					errorMessage = m.errorMessage;
					break;
				}
			}
		}
		const r = await ask("settle", {
			stop_hook_active: continued,
			outcome,
			error_message: errorMessage,
		});
		if (outcome === "error" || outcome === "aborted" || !r.notice) return;
		continued = true;
		return { entries: [{ type: "custom_message", customType: "amq", content: r.notice, display: true }], continue: true };
	});

	pi.on("session_shutdown", async (event) => {
		disarm();
		// Reload, new, resume, and fork keep the process and its pane.
		if (event.reason === "quit") await hook("session-end", input({}));
	});
}
