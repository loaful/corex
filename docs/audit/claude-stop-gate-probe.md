# Claude Stop gate PTY probe (2026-12-14)

This note records an end-to-end reproduction of the Claude Code Stop gate and doorbell wakeup against the installed interactive Claude Code binary in a disposable PTY on isolated `corex` state.

## Target and versions

- Base commit: `f8ddfcbffcf6a9322eef6f06a129cfd32a7c63c6`
- Tested candidate commit: `74e0600e7928ee5e6af75393632684e7e716771e` (the Slice 1 branch)
- Interactive Claude Code binary: `/opt/homebrew/bin/claude`, version `2.1.346 (Claude Code)`
- AMQ binary: `/opt/homebrew/bin/amq`, version `0.272.0`
- Model setting in probe: `claude-sonnet-4-5` routed to a loopback mock Anthropic Messages API (`ANTHROPIC_BASE_URL=http://127.0.0.1:<port>`)

## Isolated setup

An Epic lead cannot run `corex epic open`, so the probe pre-seeded isolated state under a `0700` user-private temporary directory (`<probe-dir>`) with `COREX_HOME=<probe-dir>/corex-home` and `ME_HUB=<probe-dir>/hub`, leaving the host's live `corex` state untouched.

1. Pre-seeded one Epic session (`session:01a2774b-0000-7000-8000-000000000001`), its `policy.json`, `lifecycle.json`, Hub link, and `grant.json` / `grant.md` revision 1. Running `corex epic grant --json` against the isolated state verified `chain_ok: true` and `contract_sha256_ok: true` (grant SHA-256 `9909f964857786d96574303c92037ab22313638af8585a3054705b2c4dce475d`).
2. Launched real interactive `/opt/homebrew/bin/claude --dangerously-skip-permissions --settings <probe-dir>/settings.json --model claude-sonnet-4-5 "/goal Hand back blocked via corex epic handback and wait on the Hub."` inside a 40x120 PTY (`pty.openpty`), with a minimal VT100 screen emulator backing a loopback `rex` CLI shim so real `corex` adoption, `amq wake`, and `corex inject` operated on the live PTY.
3. Wired Claude Code's `SessionStart`, `UserPromptSubmit`, `PostToolUse`, `Stop`, and `SessionEnd` hooks in `<probe-dir>/settings.json` to the `corex` binary built from `74e0600`, wrapped only to tee hook stdin, stdout, stderr, and exit code into `hooks.jsonl`.
4. Scripted the loopback mock Anthropic Messages API:
   - Main turn 1: invoke the `Bash` tool with `corex epic handback @blocked-report.md --grant-revision 1 --grant-sha256 9909f964857786d96574303c92037ab22313638af8585a3054705b2c4dce475d --op-id probe-hb-1`.
   - Main turn 2: respond that blocked hand-back #1 is recorded at grant r1 and waits on the Hub.
   - `/goal` evaluator calls 1 and 2 (detected by `tools: []` and the Agent SDK evaluator prompt): return `{"ok": false, "reason": "Insufficient evidence in transcript that the blocked exit condition holds."}`.
   - Main turn 3 (first evaluator re-prompt): reconfirm that blocked hand-back #1 is recorded at grant r1 and waits on the Hub.
   - Main turn 4 (after doorbell wakeup): invoke the `Bash` tool with `corex mail drain --include-body`.
   - Main turn 5: acknowledge draining the operator decision.
   - `/goal` evaluator call 3: return `{"ok": true, "reason": "Operator decision received and processed."}`.

## Gated run timeline

All timestamps below are UTC from `hooks.jsonl`, `api.jsonl`, `hand-back.json`, `inbox.jsonl`, `inject/claude-01.jsonl`, and `turn/claude-01.json` in the same run (Claude process PID `44162`, Claude session `e594d104-ff1c-410f-9e2f-42467e3ca40a`).

| Time (UTC) | Source | Event / call | Key fields and result |
| --- | --- | --- | --- |
| `01:55:02.265` | corex | Lease acquired | `claude-01` adopted on `session:01a2774b-0000-7000-8000-000000000001`, lease epoch 1, `amq wake` spawned |
| `01:55:03.145` | hook 1 | `user-prompt-submit` | `prompt_id=d96ff3a8-57d0-46df-a333-7fe4d5631db1`, exit 0, rendered start notice (`additionalContext`) |
| `01:55:03.179` | hook 2 | `session-start` | `prompt_id=""`, exit 0, rendered start notice |
| `01:55:03.193` | API 1 | `main_turn_#1` | Emitted `Bash` call running `corex epic handback @blocked-report.md ...` |
| `01:55:03.219` | corex | `epic handback` | Wrote `hand-back.json` `seq=1`, Hub `inbox.jsonl` `seq=1` (`kind=handback`), stamped `TurnRecord.Prompt` |
| `01:55:03.362` | hook 3 | `post-tool-use` | `prompt_id=d96ff3a8-57d0-46df-a333-7fe4d5631db1`, exit 0, stdout `""` |
| `01:55:03.371` | API 2 | `main_turn_#2` | Text reply: blocked hand-back #1 recorded at grant r1 |
| `01:55:03.378` | API 3 | `goal_evaluator_#1` | Returned `{"ok":false,"reason":"Insufficient evidence in transcript that the blocked exit condition holds."}` |
| `01:55:03.460` | hook 4 | `stop` (#1) | `prompt_id=d96ff3a8-...`, `stop_hook_active=false`, exit 0, stdout `""` (sets `unblocked_stop_seen=true`) |
| `01:55:03.467` | API 4 | `main_turn_#3` | First and only evaluator re-prompt (no `UserPromptSubmit` hook fired) |
| `01:55:03.472` | API 5 | `goal_evaluator_#2` | Returned `{"ok":false,...}` in parallel with Stop command hooks |
| `01:55:03.553` | hook 5 | `stop` (#2) | `prompt_id=d96ff3a8-...`, `stop_hook_active=true`, exit 0, stdout `{"continue":false,"stopReason":"corex: hand-back 1 recorded at grant r1; the run waits on the Hub"}` |
| `01:55:05.293` | corex | `hub send` | Recorded Hub `inbox.jsonl` `seq=2` (`kind=operator`, `dedupe_key=operator:probe-wake-1`) and posted AMQ mail `2026-12-15T01-55-05.318Z_pid44524_ef23e65c` |
| `01:55:06.457` | hook 6 | `user-prompt-submit` | Doorbell injected by live `amq wake` (`corex inject` logged `progress=accepted` at `01:55:06.565`); new `prompt_id=457f462d-1b47-4287-9ebf-84431fdb6fa2`; stdout announced `AMQ: 1 unread from operator` |
| `01:55:06.466` | API 6 | `main_turn_#4` | Received `<system-reminder>Stop hook stopped continuation: corex: hand-back 1 recorded at grant r1; the run waits on the Hub</system-reminder>` and emitted `Bash` call `corex mail drain --include-body` |
| `01:55:06.541` | hook 7 | `post-tool-use` | `prompt_id=457f462d-...`, exit 0, stdout `""` |
| `01:55:06.549` | API 7 | `main_turn_#5` | Drained `"Approved by operator; please continue."` and replied |
| `01:55:06.555` | API 8 | `goal_evaluator_#3` | Returned `{"ok":true,"reason":"Operator decision received and processed."}` |
| `01:55:07.006` | hook 8 | `stop` (#3) | `prompt_id=457f462d-...`, `stop_hook_active=false`, exit 0, stdout `""` (older hand-back from gen 1 did not fire) |
| `01:55:08.799` | hook 9 | `session-end` | Clean shutdown after probe sent `/exit` |

Three runtime details confirmed by this trace:

1. **At most one evaluator re-prompt.** Only one forced main turn (`main_turn_#3`) ran after the first Stop. On Stop #2 (`stop_hook_active: true`), Claude Code ran its `/goal` evaluator (`goal_evaluator_#2`) concurrently with the command Stop hook, so the screen showed a second `Goal not yet met… continuing` line right before `Stop hook stopped Claude`, and then halted immediately with no further main turn.
2. **Evaluator-forced continuations do not re-fire `UserPromptSubmit`.** Between `main_turn_#2` and `main_turn_#3`, no `UserPromptSubmit` event arrived; `stop` #1 and `stop` #2 both carried `prompt_id = d96ff3a8-57d0-46df-a333-7fe4d5631db1`.
3. **Doorbell wakeup resets prompt generation cleanly.** The live `amq wake` watcher ran `corex inject`, which detected the empty ruled prompt box under `Goal paused` and typed the doorbell line into the PTY. That fired `UserPromptSubmit` with a new `prompt_id = 457f462d-1b47-4287-9ebf-84431fdb6fa2`, leaving `turn/claude-01.json` at `gen: 2`, `prompt_id: "457f462d-1b47-4287-9ebf-84431fdb6fa2"`, `unblocked_stop_seen: true`, and no gate fields from `gen: 1`.

## PTY screen captures

The captures below substitute `<probe-dir>` for the user-private temporary directory, `<corex-bin>` for the built candidate binary path, and `[goal-stop-gate-probe]` for the session's label; all other characters are verbatim from the 40x120 VT screen dump.

### After the Stop gate fired (`paused_screen.txt`)

```text
 ▐▛███▛█   Claude Code v2.1.346
▝▜██████▀  Sonnet 4.5 · API Usage Billing
 ▝▝   ▝▝   <probe-dir>/work
⚠ Claude Sonnet 4.5 retired November 30, 2026 · /model to switch
❯ /goal Hand back blocked via corex epic handback and wait on the Hub.
  ⎿  Goal set: Hand back blocked via corex epic handback and wait on the Hub.
  Ran 1 shell command
⏺ Blocked hand-back #1 recorded at grant r1. Waiting on the Hub decision.
◯ Goal not yet met… continuing
⏺ Reconfirming: blocked hand-back #1 is recorded at grant r1; waiting on the Hub.
◯ Goal not yet met… continuing
∷ Ran 2 stop hooks
  ⎿  Stop hook stopped Claude
     corex: hand-back 1 recorded at grant r1; the run waits on the Hub
∷ Goal paused · a hook ended the turn · send a message to continue
✻ Worked for 1s · done 5:55 PM
           ⚠ Claude Sonnet 4.5 was retired on November 30, 2026. Consider switching to a newer model. · ◎ /goal paused
────────────────────────────────────────────────────────────────────── implementer(claude-01) | [goal-stop-gate-probe] ─
❯
────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────
  ⏵⏵ bypass permissions on (shift+tab to cycle) · ← for agents
```

### After Hub doorbell wakeup (`final_screen.txt`)

```text
❯ /goal Hand back blocked via corex epic handback and wait on the Hub.
  ⎿  Goal set: Hand back blocked via corex epic handback and wait on the Hub.
  Ran 1 shell command
⏺ Blocked hand-back #1 recorded at grant r1. Waiting on the Hub decision.
◯ Goal not yet met… continuing
⏺ Reconfirming: blocked hand-back #1 is recorded at grant r1; waiting on the Hub.
◯ Goal not yet met… continuing
∷ Ran 2 stop hooks
  ⎿  Stop hook stopped Claude
     corex: hand-back 1 recorded at grant r1; the run waits on the Hub
∷ Goal paused · a hook ended the turn · send a message to continue
✻ Worked for 1s · done 5:55 PM
❯ AMQ: 1 unread from operator. Run <corex-bin> mail drain --include-body
  Ran 1 shell command
⏺ Woke up from Goal paused on Hub doorbell and drained operator message.
✔ Goal achieved (4s · 3 turns · 240 tokens)
✻ Sautéed for 0s · done 5:55 PM
                            ⚠ Claude Sonnet 4.5 was retired on November 30, 2026. Consider switching to a newer model.
────────────────────────────────────────────────────────────────────── implementer(claude-01) | [goal-stop-gate-probe] ─
❯
────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────
  ⏵⏵ bypass permissions on (shift+tab to cycle) · ← for agents
```

## Additional observations from earlier probe runs

1. **First-turn `SessionStart` vs. `UserPromptSubmit` race (fixed in `74e0600`).** When Claude Code `2.1.346` launches with a positional prompt argument, it fires `SessionStart` and `UserPromptSubmit` concurrently. In an earlier probe run against `6951488`, `SessionStart` held `handles/claude-01.lock` past `UserPromptSubmit`'s hook timeout, so no `TurnRecord` existed yet when the first Bash tool ran `corex epic handback`, and `stampHandBack` skipped stamping. Commit `74e0600` initializes `TurnRecord.Prompt` (`Gen: 1`) on the live lease in `stampHandBack` when no prior `PromptState` exists, allowing `PostToolUse` and `Stop` to bind `prompt_id` onto that stamped generation while still resetting on the next prompt.
2. **Un-gated loop and advisory `stop_thrash` row.** In that same pre-`74e0600` run where the gate did not fire, Claude Code looped through 8 forced Stops (`forced_stops: 8` on `turn/claude-01.json`) until its stop-hook block cap paused the goal. At the 3rd forced Stop (`01:47:48.915Z`), `corex` appended exactly one `kind: "attention"`, `subject: "stop_thrash"` row (`seq: 2`) to the isolated Hub `inbox.jsonl` with body:

```text
claude-01 (implementer), the lead of Epic session:01a2774b-0000-7000-8000-000000000001, reached 3 forced Stops in one prompt (prompt "f9c23154-36b3-4de0-ad5b-1bd985541cda"): suspected repeated Stop loop (advisory; the thrash detector does not end the turn). `corex epic show session:01a2774b-0000-7000-8000-000000000001 --fields lifecycle,hand_back` shows its current state.
```

The thrash detector did not emit `continue:false` and did not duplicate the row across forced Stops 4 through 8.

## Verification summary

- Adopted interactive Claude Code `2.1.346` lead with active `/goal`: reproduced.
- Blocked `corex epic handback` stops after 1 evaluator re-prompt via `{"continue":false,"stopReason":"corex: hand-back 1 recorded at grant r1; the run waits on the Hub"}`: reproduced.
- Terminal displays `Stop hook stopped Claude`, `Goal paused · a hook ended the turn · send a message to continue`, and `◎ /goal paused` above an empty ruled prompt box: reproduced.
- `corex hub send` and live `amq wake` / `corex inject` doorbell wake the paused lead, drain the operator message, and complete the next prompt without being ended by the older hand-back: reproduced.
