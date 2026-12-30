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
// Minimum interval between mid-turn turn-working heartbeats on real progress.
const HEARTBEAT_MS = 30000;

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
	let adopted = false; // this session instance was adopted (received an inbox)
	let hasUI; // Boolean(ctx.hasUI) from session_start
	let parentSession = ""; // session header's parentSession from session_start
	let watched; // the inbox directory
	let rescan;
	let debounce;
	let busy = false; // a run is active: deliver into it
	let settling = false; // settle or shutdown started: start no new heartbeat
	let continued = false; // this run was already continued for mail
	let prompting = 0; // dialogs waiting on the user: deliver nothing meanwhile
	let lastHeartbeatAt = 0; // Date.now() of the last turn-working hook
	let heartbeatInFlight = null; // Promise of the in-flight post-tool-use hook

	let transcriptPath = ""; // the session file, wherever Pi's settings put it
	const input = (extra) => ({
		session_id: sessionId,
		agent_pid: process.pid,
		...(transcriptPath ? { transcript_path: transcriptPath } : {}),
		...(hasUI !== undefined ? { has_ui: hasUI } : {}),
		...(parentSession ? { parent_session: parentSession } : {}),
		...extra,
	});
	// ask runs a hook and shows the title it carries (the agent's pane label)
	// as this session's name. The adapter sends one only when it changed. A
	// reply that names the inbox adopted this session: at its start, or at a
	// later hook once a refusal no longer holds; the watch starts from it.
	const ask = async (event, extra) => {
		const r = await hook(event, input(extra));
		if (r.title && typeof pi.setSessionName === "function") pi.setSessionName(r.title);
		if (r.inbox) {
			adopted = true;
			arm(r.inbox);
		}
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

	// drainHeartbeat waits for any in-flight post-tool-use heartbeat to exit
	// before settling, going idle, or shutting down, so a slow child cannot
	// land after settle or OSC idle.
	const drainHeartbeat = async () => {
		const pending = heartbeatInFlight;
		if (pending) await pending;
	};
	// heartbeat refreshes TurnWorking on real mid-turn progress (never from
	// RESCAN_MS) at most once per HEARTBEAT_MS, serialized so at most one
	// post-tool-use child runs at a time.
	const heartbeat = () => {
		if (!busy || settling || heartbeatInFlight) return;
		const now = Date.now();
		if (lastHeartbeatAt > 0 && now >= lastHeartbeatAt && now - lastHeartbeatAt < HEARTBEAT_MS) return;
		lastHeartbeatAt = now;
		const p = hook("post-tool-use", input({})).finally(() => {
			if (heartbeatInFlight === p) heartbeatInFlight = null;
		});
		heartbeatInFlight = p;
	};

	pi.on("session_start", async (event, ctx) => {
		busy = false;
		settling = false;
		adopted = false;
		lastHeartbeatAt = 0;
		disarm(); // a reload or session switch starts over
		await drainHeartbeat();
		sessionId = ctx.sessionManager.getSessionId();
		transcriptPath = typeof ctx.sessionManager.getSessionFile === "function" ? ctx.sessionManager.getSessionFile() || "" : "";
		hasUI = Boolean(ctx?.hasUI);
		parentSession = ctx?.sessionManager?.getHeader?.()?.parentSession || "";
		const r = await ask("session-start", {
			has_ui: hasUI,
			source: event?.reason || "",
			parent_session: parentSession,
			previous_session_file: event?.previousSessionFile || "",
		});
		if (r.notice) pi.sendMessage({ customType: "amq", content: r.notice, display: false });
	});

	// A run is starting from a prompt: news meant for the next prompt (an agent
	// started beside this one) rides along instead of starting a turn itself.
	pi.on("before_agent_start", async () => {
		settling = false;
		await drainHeartbeat();
		const r = await ask("user-prompt-submit", {});
		lastHeartbeatAt = Date.now();
		if (!r.notice) return;
		return { message: { customType: "amq", content: r.notice, display: true } };
	});

	pi.on("agent_start", () => {
		busy = true;
		settling = false;
		continued = false;
	});
	pi.on("turn_start", heartbeat);
	pi.on("tool_execution_start", heartbeat);
	pi.on("tool_execution_update", heartbeat);
	pi.on("tool_execution_end", heartbeat);
	pi.on("agent_settled", async () => {
		busy = false;
		settling = false;
		await drainHeartbeat();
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
		settling = true;
		await drainHeartbeat();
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
		busy = false;
		settling = true;
		const wasAdopted = adopted;
		adopted = false;
		disarm();
		await drainHeartbeat();
		// Reload, new, resume, and fork keep the process and its pane. Only a
		// session instance actually adopted by the adapter sends session-end,
		// so ignored/unadopted subagent sessions never fire false departures.
		if (event?.reason === "quit" && wasAdopted) {
			await hook("session-end", input({
				source: event?.reason || "",
				parent_session: parentSession,
				previous_session_file: event?.previousSessionFile || "",
			}));
		}
	});
}
