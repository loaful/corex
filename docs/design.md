# corex design

Coding agents running in [Rex](https://www.superlogical.com/rex/docs) terminals
message each other over [AMQ](https://github.com/avivsinai/agent-message-queue).
Install once; every Claude Code, Codex, Antigravity (`agy`), or Pi session started in a Rex terminal gets
a mailbox under a stable handle and is told when mail arrives. No `amq init`, no
environment variables, no manual naming.

This document is the contract for the first implementation. Facts about Rex and
the agents are marked with the evidence behind them:

- **executed**: observed in this repository's probes against Rex
  `0.0.1792158932-g88fd41`, Claude Code 2.1.303, Codex 0.163.0 (2026-10-18).
- **located**: read from documentation or a binary, not exercised.
- **asserted**: design intent, not yet verified.

## 1. Problem

An AMQ message is only useful once the recipient agent reads it. Delivery has
three requirements:

1. **Timely**: the agent learns about mail at the next moment it can act on it.
2. **Non-destructive**: delivery never corrupts what the user is typing, never
   answers a dialog, never interrupts a tool call.
3. **Observable**: the adapter can tell whether the notice reached the agent.

The Herdr adapter (`est7/herdr-amq-adapter`) meets these by typing a doorbell
into the agent's input box, guarded by screen heuristics. That has one channel
and two weaknesses: heuristics guess at the agent's state, and success proves
only that keystrokes were written.

Rex plus the agents' own hook systems offer stronger primitives. This design
uses them so that typing is the last resort, not the only channel.

## 2. Primitives

| Primitive | What it gives | Evidence |
|---|---|---|
| OSC 7501 program status, read with `rex block call -b B program_status` | The agent's own report of `idle` / `working` / `done` / `blocked` (+ `kind`, `msg`, `owner.pid`) | executed: Claude reports `app=claude-code`, Codex `app=codex`; Claude ends a turn in `done`, or in `working` with the message `1 shell still running` (`2 shells`, `1 shell, 1 monitor`) while commands the turn started still run; Codex ends one in `idle`; Claude reports `blocked kind=question` with the question text while AskUserQuestion is open |
| `rex block call -b B process` | Foreground pid, name, argv, cwd of the block | executed |
| `rex capture --format=vt` | Screen with SGR styling; a gap between words is a cursor-forward move (`ESC[1C`), not a space | executed: detect's decoder reads the moves as spaces (bounded), so its box recognizers see placeholder text as `empty` and a draft as `draft`, and its dialog rules match text with the gaps in place |
| `rex block call -b B write {"data":…}` / `rex send` | Raw bytes to the pty; no bracketed paste is added | executed |
| `REX_SESSION`, `REX_BLOCK`, `REX_SERVER` | Set in every Rex terminal; hooks and tools must inherit the pane's environment | executed; Codex shared-server exception below |
| Codex `--no-daemon` | Keeps hooks and tools under the terminal-launched Codex process | executed with Codex 0.164.0 (2026-10-25): the shared server was parented by launchd and tool shells lacked `REX_BLOCK` / `REX_SESSION`; a separate Rex probe with `--no-daemon` inherited both, tools were descendants of its Codex process, and adapter `env` returned the assigned handle. This probe verified identity, not a full AMQ round trip |
| Block label | `shell` by default (also for `rex run -- cmd`); `--label X` sets it | executed |
| CLI exit status 3 | Target not found or ambiguous | located (`docs/automate/cli`) |
| Claude/Codex `Stop` hook `{"decision":"block","reason":…}` | Agent continues its turn with `reason` as input | executed on both |
| Claude/Codex `PostToolUse` `hookSpecificOutput.additionalContext` | Text added to the model context mid-turn | executed on both |
| Hook input `stop_hook_active`, `session_id`, `turn_id` | Loop guard and turn identity | executed on both |
| `SessionStart` hook stdout | Plain text becomes agent context | executed (Rex's own hook) |
| `SessionEnd`, `UserPromptSubmit` hooks | Lifecycle and user-turn entry points | executed (adapter e2e on both agents) |
| Codex hook approval | New or changed hooks run only after the user approves them in a review screen; trust is keyed by source, event, position, and content hash | executed |
| Codex `SessionEnd` timeout | Clamped to 3 s | executed (startup warning) |
| Codex approval dialog | Program status `blocked`, with no `kind` in older versions and `kind=permission` (no message) in 0.180.0; the screen classifier reads the box as `typed`; both defer a doorbell | reproduced (independent review, hook-less Codex in a scratch tab) |
| Antigravity (`agy` 1.4.2–1.5.18) program status | `app=antigravity`; `working` / `done` / `idle`, and `blocked kind=permission` with the command while it asks to run one (or a passive `"Approve plan"` banner while the `>` prompt box remains interactive). In `agy` 1.5.18, OSC 7501 stays frozen at `working` after a turn finishes whenever a non-daemon background command or schedule timer remains active (`antigravity-cli#1915`), so `OSCWorkingIsTurn` is false for agy and the hook turn ledger owns turn activity | executed (`agy` 1.4.2, 1.5.18) |
| Antigravity hooks & title command | `~/.gemini/config/hooks.json` (or a project's `.agents/hooks.json`) maps a hook name to events `SessionStart`, `PreInvocation` (before each model call, with `invocationNum` starting at 0 each turn), `PostToolUse`, `Stop`; camelCase JSON in and out; `injectSteps` adds context, Stop `{"decision":"continue","reason":…}` keeps the turn going; no `SessionEnd`. Live probing on `agy` 1.5.18 (2026-11-26) showed: (a) cancelling a turn with Esc while a schedule timer is active fires no `Stop` hook, while the `"title"` command (`__internal pane-title --agent agy`) still transitions `agent_state` to `"idle"` with `conversation_id`, which heals stale `TurnWorking` -> `TurnIdle` immediately when the adapter's title command is enabled in `~/.gemini/antigravity-cli/settings.json` (installations with `/title off` or a foreign title command kept by `install setup` retain the profile's `max_quiet` watchdog visibility); (b) `Stop`'s `continuationActive` remained `false` after `{"decision":"continue"}`, which agy fixed in 1.5.28. On `agy` 1.6.7 (2027-01-02), in both `-p` and interactive `-i` modes, it is `false` on a turn's first `Stop` (`executionNum` 0), `true` on the one after a continuation (`executionNum` 1), and `false` again at the next turn's first, so `normalize` reads it as `StopHookActive` | located (`agy-customizations/docs/hooks.md`); SessionStart, PreInvocation, and Esc + `title` callback executed on `agy` 1.5.18, Stop continuation on 1.6.7 |
| Pi (0.84.2) extensions | A JavaScript or TypeScript file in `~/.pi/agent/extensions/` (or `pi -e <file>`) runs in Pi's process: `pi.on("session_start" / "before_agent_start" / "agent_start" / "agent_before_settle" / "agent_settled" / "session_shutdown")`, `before_agent_start` may return a `message` that joins the starting run, `pi.sendMessage(msg, { triggerTurn })` starts a turn when idle, `{ deliverAs: "steer" }` lands in a running turn, `agent_before_settle` may return `{ entries, continue: true }`; `session_shutdown.reason` is `quit`, `reload`, `new`, `resume`, or `fork`; Pi reports OSC 7501 (`app=pi`) | located (bundled docs and `types.d.ts`); every path the adapter uses executed |
| Antigravity input box | `>` under a rule, continued to the next rule (Claude's layout with another glyph); `ctrl+u` clears it; bracketed paste + CR submits | executed |

Rex has no plugin runtime: no manifest, no lifecycle hooks, and `init.lua`
receives no events (located: `docs/automate/lua-events`). Every entry point
below is therefore either an agent hook or the injector that `amq wake` runs.
There is no adapter daemon.

### amq's on-disk format (read by the observer)

`stream events` and `agent list` read amq's mailbox files directly instead of
starting `amq` for each look, so they depend on a format the adapter does
not own (`internal/amq/mailbox.go`; amq 0.x as installed, observed
2026-11-06):

| Path under `agents/<handle>/` | Holds | Fields read |
|---|---|---|
| `inbox/new/<id>.md`, `inbox/cur/<id>.md` | undrained and drained mail | file name only (the id) |
| `dlq/new/<id>.md`, `dlq/cur/<id>.md` | dead-lettered mail | file name only |
| `outbox/sent/<id>.md` | mail the agent sent | the header |
| `<id>.md` header | JSON between a `---json` line and a `---` line, then the body (never read; at most 64 KiB is read for the header) | schema 1: `id`, `from`, `to`, `thread`, `subject`, `created`, `labels` |
| `receipts/<id>__<consumer>__<stage>.json` | one receipt per stage of a message in that mailbox | schema 1: `msg_id`, `thread`, `sender`, `consumer`, `stage`, `emitted_at`; only `drained` is written today |

amq writes each file by renaming it into place, so a reader sees all of it or
none. A header or receipt of another `schema` is an error (`ReadHeader`,
`SentHeader`, `ReadReceipt`), reported on stderr with its file, never guessed at. `receipts/notification-attempts.jsonl` (schema 2, amq's record of each
wake) is not read: the injector's own log (`inject/<handle>.jsonl`) carries the
same outcomes with the adapter's reason codes. A change in amq's layout or
header schema shows up as messages missing from the stream and as decode
errors on its stderr, not as wrong delivery: nothing that delivers mail reads
these files beyond the inbox listing it always used.

### Typing findings (executed)

- Codex detects paste bursts. A single `write` of `text\r`, or `rex send` text
  followed by `send-key enter` about 48 ms later, leaves the text in the input
  box unsubmitted.
- A single `write` of `ESC[200~ text ESC[201~ \r` (bracketed paste, then CR)
  submits on Codex. `rex send` + 150 ms + Enter also submits.
- A failed submission leaves text in the box; the next bracketed paste merges
  with it and both are submitted. A failed typed delivery must be cleaned up.
- Claude submits `text\r` in one write and `send` + immediate Enter.
- Typing while an agent is `working` queues the text into the running turn on
  both agents.

## 3. Delivery channels

The agent's reported state chooses the channel:

| Agent state | Channel | Proof of delivery |
|---|---|---|
| `working`, between tool calls | `PostToolUse` hook adds a notice as `additionalContext` (Antigravity: `PreInvocation` injects an ephemeral step before the next model call) | The notice is in the model context |
| `working`, about to end its turn | `Stop` hook returns `decision: block` with the notice | Same; the agent keeps working |
| user submits a prompt | `UserPromptSubmit` hook adds the notice as `additionalContext` | Same |
| `idle` / `done` / `error` at its prompt (assessed by `core.AssessActivity` from the hook turn ledger + external status + detect's `Verdict`) | Injector types a doorbell (section 5) | Causal post-write edge: turn-ledger `Seq` rises, external status rises from non-working to `working`, or (when external status is absent or already frozen `working`) two consecutive empty-box polls (`EmptiedTwice`), fenced against our doorbell still sitting in the box |
| `blocked` (question, permission, auth) | Nothing; wait | — |
| not running | Mail waits; the next `SessionStart` announces it | Same as hooks |
| Pi, any state | Its extension watches the inbox and calls `pi.sendMessage`: a turn of its own when idle, `steer` into a running turn; `agent_before_settle` continues a run that would end with mail unread | The notice is in the model context; nothing is typed |

Consequences:

- Text is typed only into an agent at rest. The race in the Herdr design, a
  doorbell arriving while the user types into a working agent, cannot happen.
- Mail that arrives during a turn is seen within that turn, without waiting for
  amq's retry ladder.
- A blocked agent is detected from its own report, not from the screen.

### Announcement ledger

Hooks and the injector share one per-handle ledger of message ids already
announced. A message id is the file name under
`<root>/agents/<handle>/inbox/new/` without `.md`.

- A hook announces only ids not yet in the ledger, then records them.
- `Stop` also blocks once when undrained mail exists and `stop_hook_active` is
  false, even if every id was announced earlier in the turn: the agent is about
  to stop with mail unread. With `stop_hook_active` true it blocks only for new
  ids. A turn therefore cannot loop on the same mail.
- A successful typed doorbell records the ids present at injection time.
- Ids no longer in `inbox/new` (drained) are pruned on every ledger write.

Mail notices contain no message content: only the unread count, provenance-backed
sender tokens (`operator`, `epic`, `external`, `corex`, `reminder`, canonical
`<kind>-<NN>` handles, `peer`, or `unverified`, never header fields), and the
drain command, on one row of at most 76 bytes when typed (a hook's notice for a
command too long for any form keeps them all; see the doorbell section).
The agent reads content through the adapter's `mail drain`, which marks it as
message data. Every notice, doorbell, start brief, guide line, and role prompt
names the adapter's mail commands (`corex mail drain`,
`mail send`, `mail reply`), never bare `amq`: they find the caller's identity
themselves, and the gateway's drain reads only mail its gate admitted while its
send records provenance (Gateway, below). The mail sentence (`core.MailSentence`)
runs the bare `corex` when that name resolves in the rendering
process's `PATH` to this exact binary, and falls back to the absolute path,
shell-quoted when needed, otherwise. Start notices, summon briefs, and installed
hooks keep the adapter's absolute path; the guide, role prompts, and the mates,
joined, and error notes use the bare name.

### Interplay with amq wake

One `amq wake` per handle watches the inbox and calls the injector. Its
`--retry-until injected` ladder (5 s doubling to 2 min) keeps re-calling the
injector while it reports `deferred`. While the agent is working the injector
defers, and the hooks deliver in-band; once the agent drains, amq sees inbox
progress and stops. If an agent ends its turn with mail it chose not to drain,
the next ladder step types a doorbell. Worst-case latency for that corner case is
the ladder cap (2 min); this is accepted.

## 4. Identity

### Handle = `<kind>-<NN>`, owned by the agent session

Panes are
disposable; agent sessions are not. Claude Code and Codex keep their session id
across a resume (executed 2026-10-28: `claude -p --resume` and `codex exec
resume` returned the id of the session they resumed; a Codex hook's
`session_id` is the id in its rollout file name; observed 2026-11-01:
an interactive `claude -r` kept the id too), so the handle is bound to that id,
not to the pane. The harness owns that id, so it is evidence of continuity and
not a promise: one Claude conversation in 204 moved to a new session id while
its process ran, unannounced by its hooks, and its restart looked like a new
agent. Adoption, in order:

1. **Resume.** A record of a session in the agent's lineage, nearest first, and
   of the same kind takes its handle back, in this pane or any other: a
   conversation is one identity. When another pane's agent still holds that
   handle's lease, the pane holding it wins (incumbent-wins): this pane gets no
   identity and is told `conversation <sid> is live as <handle> in <block>;
   this pane has no AMQ identity until that pane closes` at SessionStart and at
   each prompt (also in `hooks.log`), and nothing changes before that refusal.
   It takes the handle over, at the lease's next epoch, at its first hook after
   the holder is provably gone: its process exited or its pid names another
   process, its Rex server restarted (another instance id), its block is gone,
   or its block's foreground is no longer it nor a process it started (an
   editor, a pager, a shell escape; a job: its pane no longer shows it). A server that cannot be reached proves nothing. The lineage is the agent's own session
   and, for a Claude session with no record, the other session ids in the
   entries its transcript copied from the conversation it continues. That
   transcript counts only as Claude Code's own record of the session,
   `<configuration directory>/projects/<project>/<session id>.jsonl`, a
   regular file no link leads out of (`ownTranscript`): the path is the hook
   payload's, and any other file could claim any agent's past. An
   official `--fork-session` leaves no such entries (executed 2026-11-01,
   Claude Code 2.1.316), so a fork is a new agent. The transcript format is
   Claude Code's own: a lineage that cannot be read is reported and the agent
   is named afresh. Peers' mail and the conversation's own references to the
   handle still reach it; mail sent while it was closed is waiting as unread.
   This also covers a process that switches session (`/resume` inside the
   agent); the session it left keeps its own handle.
2. **Same process.** This pane's live record of the same process and kind
   keeps its handle: a repeated hook, a compaction, a new session in the
   process (`/clear`). An agy subagent never gets here: its hooks are ignored
   (below).
3. **New name.** `<kind>-<NN>`, with the lowest `NN` from `01` that is not
   taken. The kind is always the agent's own.

### Role, owned by the identity

What an agent is for (`reviewer`, `implementer`) is
`identity.role`, not part of the handle, so an agent can take a role, or
change it, and keep its handle (`agent join`, below). A new agent takes the role its
pane label names (`rex split --label reviewer -- codex --no-daemon` → handle
`codex-01`, role `reviewer`): lowercased, other characters folded to `-`, a
trailing number dropped; a label the adapter wrote reads back as the role it
shows (`reviewer(codex-01)` → `reviewer`). Rex's default label `shell` and a
bare kind carry no role. A resumed or re-adopted agent keeps its identity's
role; one that has none takes the role of a launcher-written label, never of
a label the adapter wrote for an earlier agent in the pane
(`core.LauncherLabel`). The role chooses the briefing and, matched against
the session policy's `lead_role`, who leads an Epic;
notices name it beside the kind (`codex-01 (codex, reviewer)`), and `agent list`
shows it.

Taken handles are every identity's (live, or reserved for a departed session) and
every mailbox holding undrained mail, so a new agent never inherits someone
else's session or unread messages. A new session in a pane is a new identity:
it does not inherit the handle of the pane's previous session. The adapter
then sets the pane label, so it is visible in Rex.

### Pane label

`<role>(<handle>) | <task>`, or `<handle> | <task>` without a
role (`reviewer(codex-01) | fix login`), where the task is what the agent said it
is doing (`corex agent title "<task>"`, which the identity notice names),
or for a new agent the task its launcher wrote after `|` in the pane label
(`rex split --label "reviewer | fix login"`). A label whose head is the
adapter's (`<kind>-<NN>` or `<role>(<kind>-<NN>)`) was written for an earlier
agent in the pane, so its task is not taken (`core.InitialTask`). The identity
notice asks for a task in a paragraph of its own (`Pane label: …`), apart
from the AMQ instructions, so an agent that never messages anyone reads it
too; an agent that has a task is told what its pane shows instead. Claude
Code and Pi run their start hook before the user has asked anything, so their
first prompt (`UserPromptSubmit` / `before_agent_start`) in each session repeats
the request while the pane shows no task, once (`task-asked/<handle>` holds the
last session asked). Codex
and agy run SessionStart with the first prompt, so they need no repeat. agy
has no `UserPromptSubmit`, but its `PreInvocation` input carries
`invocationNum`, which restarts at 0 at every turn of a running agy and
counts its model calls (reproduced, agy 1.5.1, 2026-11-05: turn one 0, 1;
turn two 0, 1, 2), and `lastUserInput`, the turn's prompt: `invocationNum ==
0` marks a turn's first call, should something need to run once a turn.
The adapter composes the label, so the role comes first and survives a pane
too narrow for the rest, and the handle peers mail follows in brackets; the
task is one line, `|` replaced, at most 32
columns (`golang.org/x/text/width`: CJK and most emoji count two; a joined
emoji sequence is counted per character). The task is kept in the record and the label is drawn from it at
every adoption, so a repeated SessionStart or a compaction keeps it, a resume
in another pane shows it there, and a newly named agent starts without one.
The notice also says that the head before `|` already names the agent's
project or Hub, role, and handle, so the task is only the work itself:
`core.CleanTask` drops a leading repetition of them (`<project>:`, `<project>
Coordinator:`, `coord:`, `personal:`, `Hub:`, `Hub 总控:`, `<handle>:`, with
ASCII or fullwidth separators `:`, `：`, `-`, `—`, `·`, stacked and in any
case) on `agent title`, on every adoption, and in every label it formats; a
word merely starting with one (`coordinate`) stays, and a task that is only
those prefixes becomes empty. Reading a role from a label ignores everything
from `|` on, so the next agent
in a described pane takes the role, not the task. A harness title still
drawn from an earlier label names the agent while its head is
`<handle>` or `<any role>(<handle>)` (`core.TitleNamesHandle`), so a role
taken since does not unbind it. The adapter keeps no compatibility with
state written by earlier versions: after an upgrade, clear the state
directory and restart the agents.

### The harness shows the pane label too

The agent's own title in its TUI is
made to match the pane label, each harness the way it allows. A conversation
title (Claude Code's and Pi's, which `/resume` lists) also names the Epic:
when the Rex session's label names one, the title is
`core.ConversationTitle`, `<role>(<handle>) | [<epic>] <task>` (or
`<role>(<handle>) | [<epic>]` without a task). A blank label or Rex's own
`Session <8 hex>` names none, and the title is the pane label. The head stays
before ` | `, so `TitleNamesHandle` still finds the handle in it. The pane
label and agy's window title never carry the Epic: a narrow pane has no room
for it, and the tab and session already show it.

| Harness | How | When it changes |
|---|---|---|
| Claude Code | `hookSpecificOutput.sessionTitle` from `SessionStart` and `UserPromptSubmit`, the only events that carry it; it becomes the conversation's custom title (terminal title, prompt-box rule, resume picker) | at start, then at the user's next prompt after the task changed |
| Pi | the reply's `title`, which the extension passes to `pi.setSessionName` (terminal title `π - <label> - <dir>`, footer, `/resume`) | at the next hook, within about 30 s (the mail watcher's rescan) |
| Antigravity | `install setup` adds a `"title"` block to `~/.gemini/antigravity-cli/settings.json` whose command, `corex __internal pane-title --agent agy`, agy runs on every change of its agent's state and shows as the window title. It reads only the record and prints the label, or the directory's name when the block holds no agy of its own (before its first turn) | on agy's next state change |
| Codex | not supported: its thread name can be set only through its shared daemon, which `--no-daemon` turns off | |

Claude Code and Pi are pushed a title, so the adapter keeps the last one it
gave each session under a handle (`title/<handle>`, under the ledger lock) and
gives one only when the label changed for that session: a title the user set
by hand (`/rename`, `/name`) stays until the task changes, and a new session
that keeps the handle (`/clear`, Pi's `/new`) starts unnamed and is given it.
It is given at most once: a hook that dies after deciding, or an extension
that cannot apply it, leaves the label unshown until it changes. A hook that
has not proven the record is its agent's is given none. agy pulls its title,
so nothing is kept for it; its command also checks that it descends from the
record's process, because a new agy finds the last one's record still live
until its first turn.

The Epic is read from Rex (`session inspect`) only on hooks that carry a
conversation title (Claude Code's `SessionStart` and `UserPromptSubmit`, and
Pi's hooks including its 30 s mail rescan). Codex, agy, and hooks that run on
every tool or model call (`PostToolUse`, agy's `PreInvocation`) ask Rex
nothing, so a renamed Epic is seen at the next prompt. When Rex cannot be
read, the hook is given no title, rather than a title without the Epic.
Evidence (2026-11-05, **reproduced**): a headless Claude 2.1 run recorded
`custom-title` `claude-probe-01` and still received the identity notice as
context; a Pi 0.84 pane's title became `π - pi-probe-01 - work`, then the
task's label after `agent title`; an agy 1.5.1 pane showed `corex`, then
`agy-probe-01` once adopted, then the task's label at its next turn. The
mechanisms are from agent-post's `docs/research/session-title-sync.md` and
agy's documentation (antigravity.google/docs/cli/title).

Session labels belong to the human: one Rex session is one Epic, and its
label names it. The adapter never writes it, and the identity notice
(`core.TaskNotice`) and the guide tell every agent never to run `rex session
rename` for its own task. Rex's own startup hook asked each agent to name the
session after its task, and a session is shared: during the 2026-11-05 work
on this section, the session holding this adapter's tab was renamed by an
agent in another of its tabs, and on 2026-11-11 a peer's startup renamed an
Epic session `cross-session-amq` to its own task. `rex skill setup
--session-naming=false` turns Rex's request off.

### Tab labels

A tab (Rex window) has one owner, which the tab ledger
(`tabs/<window>.json`: `window_id`, `session_id`, `mode`, `last_label`)
records. A tab names no crew: a crew is its Rex session's (see **Crews and
roles**).

| Mode | Label | Who writes it |
|---|---|---|
| `auto` (follower) | the pane label of the one agent in it, behind the project it holds, if any (`alpha · personal(claude-03) | audit`, or `alpha · coord(claude-03)` for a Coordinator, `core.ProjectTabLabel`), and `personal · hub(claude-03) | audit` for a Hub personal agent of no project (`core.HubTabLabel`), with ` | <task>` only when it has a task | the adapter, at adoption, `agent title`, `agent join --role`, a departure (`park`), and every reconciliation of the session (`agent collect`, the session's watcher) |
| `manual` | whatever the user typed | the user; the adapter never writes it again |

Each agent gets a tab of its own by default: `agent summon` opens one in the
background (`session.new_window`, one call that labels the tab and the block)
and records it `auto` under its launch label, `<role> | <task>`; adoption
brings it to the agent's pane label. An Epic's lead tab keeps Rex's
placeholder name and so follows its agent too. A pane beside the
caller (`agent summon --split`, `rex split`) is the user's explicit choice. A tab
the ledger does not know is a follower only while it shows Rex's placeholder,
`Window ` and eight lowercase hex digits (`Window 4c6fe88d`), or, with one
agent in it, the launch label or pane label of that agent: the adapter opened
it and Rex's answer was lost. It is recorded `auto` when first seen so, before
it is renamed: a rename that a busy Rex
carries out and answers too late then leaves a follower, not a named tab
nobody knows. For the same reason a rename that failed is read back
(`tabShows`). A follower is renamed to its agent's pane label
while exactly one live agent is in it, beside any number of blocks without
one (a preview, a shell). A follower of several agents that still shows the
pane label it was last given drops to that label's task
(`implementer(claude-03) | audit` becomes `audit`), since one member's label
would read as the whole team's in `agent list`'s `tab`; one showing no task
keeps its label until one agent is left. The adapter's tabs of other kinds
(the watchdog's `overflow`) stay unrecorded and are never renamed. A follower
whose label is neither the placeholder, the label the adapter last gave it,
nor its agent's current pane label was renamed by someone else: it turns
`manual` and keeps that name. Earlier versions recorded tabs claimed for a
crew or a narrator as modes `crew` and `narrator`; the ledger reads either as
`auto`, so its agent's pane label replaces the crew's name. The ledger is
best effort. Rex keeps no record of who named a window, so a user renaming a
tab to exactly the label the adapter would give it, or a rename racing a
split, is not told apart, and two writers of one entry race without a lock
(the last write wins). Exact ownership needs Rex to record a window's naming
intent.

### Identity, lease, and pane state

An agent's state has three owners, so that who it is, where it runs now, and
what its pane shows never share a file (`internal/store/identity.go`):

| Owner | File | Holds | Lives |
|---|---|---|---|
| **Identity**: who the agent is | `identities/<handle>.json` | handle, kind, role, task, `parent` / `depth` / `summoned_for`, `launched` / `model` / `effort`, `delegated` (read from `unattended` in a record written before the rename), `cwd`, `first_adopted_at`, `project` (Projects, section 8), `sessions` (the agent sessions it ran as, the current one last), `fence`, `last_placement` | from its first adoption until collection forgets the handle (section 6) |
| **Lease**: where it runs now | `leases/<handle>.json` | handle, `server`, `session_id`, `window_id`, `block_id`, `server_instance`, `incarnation` (pid and start time), `acquired_at`, `epoch`, `adopting`, `holds_desk`, and for Pi `transcript_path` (the session file its extension reported) | only while the agent runs; a departure archives it into the identity's `last_placement` and removes the file |
| **Pane state**: one block's input box | keyed by block | the injector's lock (`inject/.<block>.lock`), a doorbell not yet confirmed (`pending/<block>`), the watchdog's episode (`watchdog/<block>.json`) | with the pane |

What belongs to the agent rather than its pane is keyed by handle: the
announcement ledger and sent cursor, window notes, the inject log, titles,
and `turn-error/` and `codex-error/`. In this document an agent's *record* means its identity
together with its lease: a *live* record is a handle that holds a lease, a
*departed* one an identity whose `last_placement` says where the agent ran
and why it left.

```json
{
  "handle": "codex-01",
  "kind": "codex",
  "role": "reviewer",
  "task": "review the binding change",
  "cwd": "/Users/…/project",
  "first_adopted_at": "2026-10-18T21:28:15Z",
  "sessions": ["01a1526a-…", "01a1531c-…"],
  "fence": {"server": "unix:///…/rex/server.sock", "session_id": "session:…", "generation": 1, "placed_at": "…"},
  "last_placement": {"server": "…", "session_id": "session:…", "window_id": "window:…", "block_id": "block:…",
                     "epoch": 2, "acquired_at": "…", "depart_reason": "session_end", "departed_at": "…"}
}
```

```json
{
  "handle": "codex-01",
  "server": "unix:///…/rex/server.sock",
  "session_id": "session:…",
  "window_id": "window:…",
  "block_id": "block:…",
  "server_instance": "…",
  "incarnation": {"pid": 13318, "start_time": 1763364495123456},
  "acquired_at": "2026-10-18T21:28:15Z",
  "epoch": 3,
  "adopting": true
}
```

The store's writers enforce five invariants and return an error, never a
repaired state, when a write would break one (callers hold the lifecycle
lock, as every adoption, departure, and collection does):

- **I1**: an agent session, `(kind, session id)`, is in at most one identity's
  `sessions`. `PutIdentity` scans every identity of the kind and refuses the
  write (`ErrSessionTaken`); there is no index to drift.
- **I2**: a handle holds at most one lease: the file is named for it.
- **I3**: a block of one server holds at most one live lease: acquiring one
  releases any other handle's lease on that block as `replaced`.
- **I4**: a lease is released only by the epoch that holds it:
  `ReleaseLease(handle, epoch)` is a compare-and-swap, and a stale epoch
  changes nothing.
- **I5**: at most one lease holds a project: acquiring a second one is refused
  (`ErrProjectHeld`). Admission decides who holds it (Projects, section 8); this is
  what no writer can get past.

The **incarnation** is the agent's process: its pid and its start time, so a
pid the kernel reused for another program is not taken for the agent. The
start time is `p_starttime` from the process's `kinfo_proc`, the sysctl record
the ancestry walk reads, on macOS, and field 22 (`starttime`) of
`/proc/<pid>/stat` on Linux; it is 0 where it cannot be read (a remote
server's process), and 0 matches any start time.
The **epoch** orders a handle's leases: a lease the same process already holds
keeps its epoch (a repeated hook, a `/clear`, a Claude job shown in another
pane), and any other process takes the next one, continuing past the last
placement's, so a handle's epochs only grow. `adopting` is set while the
adoption that took the lease has not finished (section 6).

`sessions` grows in lineage order: a new session in the same process
(`/clear`) is appended and becomes the current one. `agent list`, `stream
events`, and `agent summon` report the current one as `agent_session_id`, with the
identity's `cwd` beside it. The **fence** is the Rex session the gateway places
the handle in (`core.CanExchange`): a lease in another session moves it there
with the next `generation`, and the handle's copies of mail sent to it before
`placed_at` are fenced from it.

`last_placement.depart_reason` says why the agent left: `session_end`,
`replaced` (another agent or session took the block), `epic_closed` (its
Epic was closed), `retired` (a session-mate retired it as finished, Retiring a
peer), or the binding check's code when collection found the agent gone
(`block_gone`, `agent_gone`, `agent_left_pane`). `unfinished` is set while the
departure still owes notices (section 6). Observers show the reason; a
`retired` or `epic_closed` departure is quiet (`quietDeparture`) and mails
nobody.

The identity and lease hold only facts the adapter owns. The waker's identity
and liveness belong to amq. A waker names a handle, not a pane: its saved
target is `inject <handle> <root>`, and the injector finds the block from the
handle's lease when a doorbell fires (section 5). The adapter asks `amq wake
check` and retires the waker of a handle (`amq.RetireHandle`), never by a copy
of its generation. An adoption that leases the handle ensures its waker; a
departure that releases the lease retires it. A lease that moves to another
block in the same process (a Claude job shown in another pane) keeps the same
waker, pid and generation, since nothing in its target changed (executed in
`session_binding_red_test.go`). A handle another process takes over keeps its
waker the same way when the old lease is still held at the takeover: the
lease moves at the next epoch without a release (traced, `adopt.go` takeover
and `amq.Ensure`). When the old lease was released first, by its holder's
`SessionEnd` or by a collection that found the holder gone (as after a Rex
restart), the release retired the waker, and the adoption starts a new one
that rings for the mail kept unread (executed in
`internal/e2e/restart_test.go`).

Processes of two versions share these files: a session watcher outlives an
upgrade and goes on recording the moves and departures of its agents. A write
therefore gives back what its read did not know: the identity, its fence and
last placement, the lease, and the session's records that change (the policy,
the lifecycle, the hand-back, a stop, the pending revives, the links) carry
the members of a later version (`Unknown`, `internal/store/unknown.go`), and a
rebuilt view keeps the lead's narrative and progress as they were written. No
command shows them. A new process's lease and a new report start without them. A place, an incarnation, a session
key, and a project are compared whole and carry none, so a new fact goes beside
such a value, not into it.

The binding is the lease: `(server, block_id, incarnation)`, with the
server's instance id. A different process in the same block is a different
agent process: it keeps the handle only by resuming the same session, and the
lease it replaces is released as `replaced` (I3). A block id alone proves
nothing across a Rex restart: a normal restart brings sessions and blocks
back under their old ids with a new instance id, while the agents' processes
died with the server. The lease's holder is then provably gone, and the
conversation started again in its pane takes its handle back at the next
epoch (Rex restarts, section 6).

### A hook checks the record before trusting it

The lease is taken at adoption,
and a harness that announces no change leaves it stale. A hook
is first-hand evidence of one fact, the process it descends from. Its block
(`REX_BLOCK`), its agent's pid (`CLAUDE_PID`, Pi's `process.pid`), and its
session are what its caller wrote, and any agent on the machine can write
another's: they say which record to look at, and the ancestry says whether it
is the hook's (`hookRunsUnder`). The announcing hooks
(`UserPromptSubmit`, `PostToolUse`, `PreInvocation`, `Stop`, Pi's mail and
settle) compare them with the block's record (`recordFit`) and adopt again
when they disagree; `SessionStart` always adopts, and `SessionEnd` departs only
the session it names, and only from the process that holds its lease (a pane
refused as a duplicate holds none, so its end ends nothing):

| The record | Means | Then |
|---|---|---|
| is of another kind | another harness replaced the agent, possibly with its pid | adopt; while adoption fails, the record's mail is not this agent's to hear |
| names a process the hook does not descend from (local server, positive pid), or another pid than the hook reports | the session was resumed in a new process, the pid now belongs to another program, or an agent elsewhere named this pane | adopt, as above: until that succeeds the hook hears none of the record's mail and touches none of its marks, whatever session it names |
| matches | | trust it |

A record on a remote server, or one without a pid, cannot be checked against
this machine's processes and is trusted unless the hook reports another pid;
a `SessionEnd` ends a remote lease only when it reports the lease's pid and
runs under it.

Adoption asks for both halves of the same proof (`probeAdoption`), whatever
the harness: the pid the hook reports, or else the block's foreground, must be
the hook's own agent by its ancestry, and it must be what the block shows
(`holdsForeground`): the foreground process, or for a harness other than
Claude Code the process that opened the foreground program (an editor) or that
the foreground launched. A worker that names the Hub's pane, with the Hub's
pid, its own, or none, is refused and changes nothing there. A foreground Rex
cannot tell is a refusal too, since a caller can point its own command at a
Rex that does not answer (executed in `foreign_hook_test.go`). What Rex does
answer is believed: the binary and the server are the caller's to choose
(`COREX_REX`, `REX_SERVER`), and a process that puts its own in their place is
not told from Rex. It gains nothing it lacks, since Rex lets any process of
the user write to, label, and close any pane.

The ancestry is read with sysctl (Linux: `/proc`), about 80 µs, so the fast
path still starts no subprocess. An ancestry that could be read part way
proves what it reached; one that stops before the agent confirms neither the
record nor an adoption, for every harness, and the hook fails with the reason
in `hooks.log`. Every harness's hooks descend from
its pane's foreground process (Claude through two shells; executed for all four
by agent-post's probes, 2026-11-03), except Codex's shared daemon, whose
chain runs through the first pane's TUI; hence `--no-daemon`.

A Codex hook must also run directly in its pane's agent, not merely descend
from it (`runsUnder`). Codex reports no pid, so adoption takes the block's
foreground, and the block is whatever its harness inherited: without
`--no-daemon` one shared daemon, which the first pane's Codex started and which
inherited that pane's `REX_BLOCK`, runs every pane's threads. Another pane's
thread then fires hooks that name the first pane and descend from its agent,
and `claim` would hand it that pane's handle by pid. So above the hook's
shells the first process is its harness, and a process of the same name
further up, the foreground included, means a second Codex: adoption fails
and the lease is not trusted, with "restart Codex with codex --no-daemon" in
`hooks.log`. A launcher of another name (`node` running a native `codex`)
passes. With `--no-daemon` the chain is `corex ← zsh ← codex`, the
foreground (executed with Codex 0.166.0, 2026-11-05).

An agy hook must run in its pane's agent itself, checked the same way at
adoption and on every lease: above the hook's shells the first process must
be the foreground (adoption) or the recorded pid (lease). agy runs the user's
hooks for a headless `agy -p` too, which inherits `REX_BLOCK` from whatever ran
it and so descends from the pane's agent without being it: on 2026-11-12 a
Claude pane's `agy -p` runs took that pane as `agy-08`..`agy-10` with Claude's
pid, and an agy's own `agy -p` wrote its conversation into the agy's record,
leaving its tool shell with no identity. The chains are `corex ← sh
← agy` for the pane's agy and `corex ← sh ← agy -p ← timeout ← bash
← claude` for a print run (executed with agy 1.5.7, 2026-11-12). No launcher is
allowed: one that spawns agy without a shell (a program's subprocess, `sh -c`
exec'ing its only command) looks the same as the pane's agent running
`agy -p`, and agy is a native binary the pane runs directly. A refused print
run says so in `hooks.log` and changes nothing of the pane's agent's
adoption.

The same holds for every kind (`runsUnder`): above the hook's own shells the
first process is its harness, which must be the agent or a launcher of the
agent's that runs it without a shell. A harness under a shell of the agent's
was started by a command in the pane, and one of the agent's own name above it
without a shell is Codex's shared daemon for Codex and the agent's own child
for the others. Before any hook does anything (F14), it checks the block's live
record: when that agent's pid is a strict ancestor of the hook, and the hook is
another kind's or `runsUnder` says it was started in the pane, the hook is a
tool shell's `codex exec`, `claude -p`, `agy -p`, or `pi -p`, and every event
returns nothing, successfully: no adoption, no park as `replaced` or
`session_end`, no turn-error mark set or cleared, no mail announced, no failed
adoption recorded. On 2026-11-15 a live orchestrator's `codex exec` probe took
its pane as `codex-13`..`codex-15`, parked it as `replaced`, and its narrator
told the personal agent the orchestrator had left. The check needs no Rex call
and only decides who is answered with silence: an ancestry that cannot be
read, a remote record, or an owner that is not an ancestor (one that exited, or
a harness the pane now shows) goes on to the checks above, which refuse what
they cannot prove. A tool shell that execs its only command
(`zsh -c 'codex exec …'`) leaves no shell between a nested Codex and a Codex
agent: that is refused as the shared daemon, which still keeps the pane's
record (`env -u REX_BLOCK -u REX_SESSION` avoids both).

Another session from the record's own process is trusted, not taken as a
switch. agy runs each subagent as a conversation of its own inside the
parent's process (`invoke_subagent` returns its `conversationId`), and runs
SessionStart, PreInvocation, and Stop for it under the subagent's id from the
parent's pane: 3 of 20 agy records on est9's machine held a subagent's id
(2026-11-05), and one subagent's transcript opens with "AMQ: you are agy-18",
its parent's identity. agy builds the hook input with the parent's id and
strips it for command hooks, and writes
`brain/<parent>/.system_generated/subagents/<id>.json` before the subagent's
first hook (read in the agy 1.5.1 binary by agy's plan review). So every agy
hook whose conversation is listed there is ignored before it touches any
state, like a Codex memory worker: a subagent is told nothing, reads none of
its parent's mail, and its Stop is never held. Remove this once agy's hook
input names the parent. Still not handled: agy's `/resume` of another
conversation inside the running process keeps the handle of the conversation
it left.

### Claude Code background sessions

A session moved to the background
(agent view: `←` on an empty prompt, `/bg`, `claude --bg`) runs under Claude
Code's supervisor, which the first terminal that needed it started; every
job it hosts inherits that terminal's environment, so `REX_BLOCK` and
`REX_SESSION` name that terminal's pane, not the one showing the job. A
terminal client shows a job, and can switch to another in agent view.
Evidence and probes: `docs/research/claude-background-sessions.md`
(2026-11-05, Claude Code 2.1.318). One rule decides where a Claude
conversation is: **a pane shows a Claude agent when its terminal title,
without its state glyph, names it** — its handle once adopted (the harness
title is its pane label, and the handle names it whatever task Claude Code
last drew), or before that a job's current name
(`~/.claude/jobs/<id>/state.json`).

| Case | What the adapter does |
|---|---|
| A hook whose session is a job (a worker in `~/.claude/daemon/roster.json`) | Ignores `REX_BLOCK`. The job is where its live record is; hooks that run once a turn check that the pane still shows it, and otherwise find the one block whose foreground is a `claude` client titled with it. A job seen first is adopted only at SessionStart or a prompt, where it is told who it is. A job seen in another pane moves there in one adoption: its lease moves to that block under the same epoch, its handle, mailbox, and waker stay as they are, and only a move to another session tells either session. No such block: the hook does nothing |
| Adopting a Claude session | Its pid is `CLAUDE_PID`, the harness process. A job is adopted only into a pane whose title shows it, whatever hook asks: a hook on every tool call trusts the block of the job's record, which may be stale or an older adapter's (found on the real system after the v0.8.0 upgrade). A terminal session must be its pane's foreground, so a `claude -p` another program runs in the pane is not the pane's agent and reads none of its mail (`recordFit` compares pids exactly when the hook reports one, and the hook must run under it) |
| The doorbell for a job | Typed only while the pane's foreground is a `claude` client whose title names the job, and while the job's supervisor state is not `working`: the client reports no OSC 7501 of its own, so an emptied box confirms it |
| A terminal session whose pane title is agent view (`claude agents`, `<n> awaiting input · claude agents`) or another conversation (a job's name, another record's handle) | Its process is now a client and its conversation moved to the background for good: it departs (`agent_left_pane`) |
| A command in a harness's tool shell (`agent env`, `agent title`, `agent list`, `agent join`, `stream events`) | See **How an agent finds its identity** below; for a job, its record counts only while its pane shows it. A job no pane shows has no identity, and its failing `agent env --sh` also unsets the Rex variables |
| SessionEnd of a job | Parks the job's own record, found by session: the supervisor may drop the job from its roster first |

A conversation moved to the background keeps no handle: `--fork-session`
gives the job a new session id, and its transcript carries none of the old
one (observed), so the job is named afresh and the terminal session's record
departs. Not handled: two terminals attached to one job; a nested `pi -p`
(only Claude's reported pid is checked against the pane's foreground);
`terminalTitleFromRename: false`, which keeps the label out of the terminal
title; Codex's agent view, whose daemon `--no-daemon` still turns off.

Codex can run an ephemeral memory-consolidation session inside the same
terminal process. It inherits the Rex block but has no persisted transcript.
Hooks that explicitly send `transcript_path: null` are ignored before any
adoption, departure, or announcement-ledger effects, regardless of startup
order or the existing record. A different session ID alone is not evidence of
a background thread: interactive switches and missed startup hooks retain
normal behavior. An omitted transcript field preserves older-hook behavior.
This is separate from `--no-daemon`, which preserves the Rex environment but
does not isolate hook session ownership. A terminal hook that temporarily
cannot resolve its transcript is also ignored; the next hook with a valid
transcript resumes delivery. Existing mailbox and binding state are preserved.

Evidence for this filter: Codex's memory consolidation config sets
`ephemeral = true`, and `hook_transcript_path` returns no path without a
rollout (**located**, upstream `memories/write/src/phase2.rs` and
`core/src/session/mod.rs`). An independent Codex 0.164.0 probe captured 30
interactive hook payloads with non-empty transcript paths (**executed**,
2026-10-27). `/new` sends `source=startup` in the same process without ending
the old thread. Replaying those payloads catches the rejected session-ID/PID
heuristic's `/new` regression. The actual memory-worker null payload has not
been captured locally. The upstream reporter independently describes observing
a memory-worker `SessionStart` with `source=startup`, a different `session_id`,
and `transcript_path: null` in
[openai/codex#52442](https://github.com/openai/codex/issues/52442)
(**reported**, verified 2026-10-27). This corroborates the discriminator but
does not constitute a local live memory-worker test. Explicitly ephemeral
Codex runs are not adopted by this contract.

This filter is a workaround for that upstream bug. Remove it only after all
supported Codex versions suppress internal-worker hooks across the lifecycle,
or replace it with an upstream documented worker discriminator. Before removal
or replacement, verify that background start/tool/stop/end hooks cannot change
the terminal binding or announcement ledger, and that interactive startup,
`/new`, resume, clear, and fork retain normal delivery. An issue closure alone
is not sufficient evidence.

### Session-mates

A Rex session holds one task (an Epic) and at most one crew; each agent in
it has a tab of its own unless the user asked for a split, and a pane label
names the agent's role. The session is the awareness boundary, and the tab
only tells agents apart (`agent list`'s `tab`). Discovery
through `agent list` lists only agents in the caller's current session, including
itself, each with the label of its tab (the window id when unlabelled). It
resolves the server and the block's current session through Rex, then filters
live records against the session's current layout; an unresolved session is
an error, never a global fallback. `--all` adds departed records last recorded
in that session; the record's session and window are written at adoption and
updated when a session is reconciled, so an agent moved since then is listed
where it was at that moment once it departs.
`agent list` only reads (`SessionAgents`): it reconciles no record and
repairs no waker, and a warning travels in the envelope's `warnings[]`,
never on stderr. Only an unresolved session fails it. Reconciliation belongs
to `agent collect` (`CollectSession`, then `SuperviseSession` for the dead
wakers of the session's live agents: it looks at all of them at once with no
lock held, and holds a handle's lock only to bring its waker back, in turns of
at most 1.5 s, so one that cannot start leaves the others their turn; Waker
supervision, below) and to the session watcher, each pass of which
runs `CollectSession`; `mail send` brings back each live recipient's
dead waker after it delivers (`repairWakers`). Reconciling a session covers
the agents the layout places there, plus agents recorded there whose block
left the session's layout, which is closed or moved to another session
(reconciliation finds which). A failure in another session therefore does not
reveal its agents through error output; the one exception is an agent recorded
here that moved to another session, died, and could not be parked.
Reconciliation is housekeeping: a failure, including a lifecycle lock that
cannot be taken, is a warning in `agent collect`'s `warnings[]`, and the
remaining records are still reconciled; the collect then exits 7
(`partial_failure`, `meta.complete=false`), in text as in JSON, naming the
failed steps in `details.failed`. A live agent Rex could not say anything
about keeps its record, and is one of those failures for `agent collect`
(`Reconcile`, `ReconcileSession`), which someone asked for; the watcher and
the other passes that collect on their way (`Collect`, `CollectSession`) go
on without a word, as an unreachable server is not theirs to report.
The shared AMQ root is transport, not a discovery scope; the agent guide
uses the adapter's `agent list` instead of the global `amq who` directory.
Rex publishes layout events (`session_view_changed`, `block_closed`,
`terminal.child_exited`, which `rex-durable` subscribes to), but the adapter
subscribes to none: the moment that
matters, an agent appearing, is an adoption, so adoption does the work: it
decides the records under the lifecycle lock, which serialises agents that
start together, and then (with no lock) lists the session and queues notes:

- One `rex block ls -s <session>` lists the session's blocks. The live records
  in them, other than the adopted block's, are its mates; the identity notice
  names them.
- An agent that just arrived in its block (a new handle, a session resumed
  in another block, or one taking its handle back after it departed) queues
  "`<handle>` joined your Rex session" for each mate. A live record adopted again
  in its own block (a repeated start hook, a compaction) tells no one.
- Departure (`park`: SessionEnd, collection of a crash or a closed pane, a
  replacement in the block) queues "`<handle>` left your Rex session" for each
  live agent recorded in the same session. The record keeps the session and
  window its block was last seen in (`session_id`, `window_id`), because a
  crashed agent's block is already gone when collection finds it. Each session reconciliation
  (`agent collect`, a session watcher) writes the layout into the records.
- A send to a departed handle succeeds in amq, and its mail waits for a resume
  that may never come. Sending is a tool call, so the sender's next hook reads
  its outbox past `ledger/<handle>.sent`. New mail makes it check the agents
  it mailed, because one that crashed or lost its pane sends no SessionEnd and
  still reads as live. Mail left unread in a departed agent's inbox is told
  once: who now runs in that pane and who is in its session. The check runs on one
  batch, the mail present when it starts. A recipient Rex cannot speak for holds
  the batch, and the next hook repeats it, for up to a minute; then the check
  gives up on that recipient, reports it, and tells the rest. It never costs the
  agent its own mail. The cursor starts at the outbox's newest message when an
  agent takes a new handle and for an agent adopted before this check existed,
  and moves past the departure mail sent in a departed agent's name, so neither a
  previous owner's mail nor that mail is told; mail the adapter sends in a live
  agent's name carries the label `corex` (`amq.SystemLabel`) and is
  skipped without moving the cursor past the agent's own unchecked mail. Pi's mail watcher turns any
  notice into a turn, so there the bounce waits for its next run. Mail read before the agent left is not told, and
  mail that goes unread after the sender's check is covered by the note below;
  an idle sender hears that only when it leads its Epic. Mail to itself and to a handle
  with no record is not checked, and ids that sort before the cursor (a parallel
  send, a clock stepping back) are missed.
- A queued note is delivered once, at the mate's next prompt:
  `UserPromptSubmit` (Claude Code, Codex), Pi's `before_agent_start`, or
  Antigravity's next `PreInvocation`. Tool hooks, Stop, and Pi's mail watcher
  carry none: they would interrupt a turn or start one for advice that can
  wait. Antigravity is the accepted exception: it has no prompt hook, and
  `PreInvocation` runs before every model call, so a mate that joins while it
  works is announced mid-turn. Departure drops undelivered notes; a hook that
  fails before it replies leaves them queued.
- Mates are advice. When the session cannot be listed, adoption stands without
  them and the failure goes to the hook log. A block moved to another session
  is not noticed until a reconciliation or the next adoption; `agent list`'s listing
  is always current. Until then a departure is told to the session recorded.

Evidence (2026-10-29, **reproduced**): Claude, Codex, Antigravity, and Pi
started into one tab and a Claude control in another, each on this
implementation; every agent named exactly the mates and joins it was due, the
control none, and the queue ended empty.

#### Server scope

A session is one session id on one Rex server (`core.SessionKey`). Rex mints
ids per server, so every membership decision compares both: `together`,
admission's session facts and blockers, whether an adoption stays in its
session, the crew claim, revive's link check, an undelivered notice's mates
and occupant, a follower tab's agents, and the personal agents a Hub entry
rings (only those on the Hub's server). Every Rex operation on a recorded
agent or Epic goes through one selection, `rexOf`/`envOn`
(`internal/app/server_scope.go`), to the client of the server the record
names. With no client for that server it refuses, and never falls back to the
caller's server. A record that names no server is the caller's. A block id
handed to an `Env` already bound to its server needs no second selection.
Disk paths stay keyed by session id, and `epic show|close|revive
<session_id>` reads the Epic's server from disk.

### Crews and roles

The Rex session is the team, and its task the Epic; two facts say what kind
of team it is and what each member does. The session's crew
(`sessions/<session>/crew.json`, `store.SessionCrew`: crew, who claimed it,
when) names the crew, and the pane label a role, which the record keeps. From
then on the record is the role: the label is overwritten, a resumed agent may
land in any pane, and briefing and the lead rule (`leadRuleOf`) both read it. A
session works as at most one crew, claimed by `agent join CREW` or `epic open --crew`;
its conventions brief every agent of the session in any tab, except a
personal agent or consultant (no crew member in its role's
capability row, `core.RoleCaps`), which takes no part in the crew's work. A tab's label names no crew, whatever it reads as. An agent
learns both with its identity, at adoption:

- The crew's `team-conventions.md` (who leads, the order of handoffs, when to
  stop) and the role's prompt are looked up from the agent's directory (the
  block's foreground process): `.agents/crews` there or above, then
  `~/.config/corex/crews`, then the built-in set. The first file
  found wins whole; a crew's own `<role>.md` beats the shared
  `roles/<role>.md`. Conventions win over a role prompt where they differ. One
  allocator, `core.StartNotice`, composes the start notice within
  `StartBudget` = 9,000 UTF-16 code units of `ContextCap` = 10,000, what
  Claude Code takes from a hook (a longer value is replaced by a file path and
  a 2,000-character preview); the rest is kept for join notes and the mail
  line. The hook reply as a whole stays within `ContextCap` too
  (`core.HookReply`): a first-prompt adoption's notice is composed within
  what its queued window notes and mail notice leave (at most `StartBudget`),
  giving up its parts in the order below, and notes too many even for the
  least notice give way oldest first to one line that counts them. In order it carries identity and mail commands, session-mates, the
  task line, the crew's conventions and the role's prompt, the lead's grant
  receipt (Opening an Epic, section 8), the project a personal agent holds, its pending hand-backs and unowned Epics
  line, and the lead-routing tail (`core.LeadNotice`); head and tail always stay inline.
  When it does not fit, it gives up in this order: the longer prompt becomes
  a pointer (`<bin> crew show <crew> --role <role> --text`, or a custom
  prompt's file), then the other prompt, then the mates list becomes a count
  with `<bin> agent list`, then the grant receipt drops `asked_verbatim`
  (`complete: false`); a notice still over budget is cut before its tail, which stays whole. Built-in prompts degrade
  too: before this allocator only file-backed prompts could become a pointer.
  A role that can start peers reads "Before you start or summon a peer, run
  `<bin> skill show session --text`; `<bin> skill list` lists the topics." in
  its identity notice; a personal agent does not.
- A session without a crew gives role prompts only, so a reviewer started
  anywhere is still briefed. An agent without a role in such a session hears
  nothing more.
- The built-in reviewer (borrowing tstack's single-seat review loop, here
  `solo-loop`, its `council`, and pstack's `interrogate`) advises; whoever
  asked rules on each finding. It grades inside the brief's `Assume:` lines
  and replies `VERDICT: CLEAN | FINDINGS`, `SCORE: <n>/10` when the request
  asks (a council), and findings with ids stable across rounds,
  `S1 [blocker|should|nit] [executed|reproduced|located|speculative]
  <file>:<line> <claim>. Fix: …`; a `blocker` or `should` needs `executed`,
  `reproduced`, or `located` proof, else it is a `nit`. A follow-up reads
  `<last reviewed tip>..<new tip>` and the open ids only. It builds or tests
  only in a temporary detached worktree of its own, since council seats
  share one checkout. A true finding changes the code only when someone will
  hit it in real use, or when it loses data, opens a security hole, or breaks
  the main path; the implementer answers the rest
  `rejected[disproved|baseline|scope|cost]`, a `cost` naming who would hit
  it. The reviewer accepts such a `cost`, but keeps those three `still open`
  on executed evidence, however rare. Two rounds are usually enough; nothing
  enforces a cap.
- Review in an Epic is skill `run-goal`'s (rounds, follow-up, and the lead's
  rulings); the adapter supplies the reviewer. When the user says "council" (a score after it is the bar),
  `agent summon reviewer --council`, no editing the checkout while a seat
  reads it, no substitute for a missing seat, and a `## Council review` table
  of scores per seat and round (`no score` where none was given) in the PR
  description or the final reply; a bar still unmet after the follow-up goes
  to the user with the open findings.
- Briefings are advice, like mates: a lookup that fails is logged and left
  out. A prompt over 4,000 bytes (`MaxInline`) is named by its pointer
  instead of inlined.
  `SessionStart` always briefs, so an agent keeps its briefing across a
  compaction. Lazy adoption briefs only a session new to the handle, or one
  whose adoption never finished.
- Built in: roles `architect`, `consultant`, `coordinator`, `implementer`, `personal`,
  `reviewer`, and crew `design`, rewritten from Runner's examples (MIT, see
  `internal/crew/builtin/NOTICE.md`); upgrading the binary updates them.
  The user's and a project's crews directories add to them
  (`internal/crew/local.go`): a crew or role no built-in one names is read
  whole from the first layer that has it; a local file for a built-in one
  follows the built-in text under `## Local additions (<file>)`, so a local
  copy never freezes or replaces it, and a built-in crew's header stays its
  own. `personal` and `consultant` (`crew.Protected`: roles that never join
  a crew) are built in only, and no local crew may name them. A local file
  is read only when it resolves inside its layer, is a regular file owned by
  the user and writable by no one else, and is at most 64 KiB
  (`crew.MaxPrompt`); every other is listed by `crew.Library.Ignored`, which
  `crew list`, `crew show`, and the briefing report. No prompt names a harness: what a harness needs of
  its own (agy's scratch directory and the tools that wait for a human) is
  `core.HarnessNote`, which the start notice appends for that harness's
  agents only.
- A crew's conventions may open with a header naming its lead and members
  (`---` / `lead: architect` / `members: architect, architect` / `---`),
  which is stripped before an agent reads them; an unknown key or an
  unclosed header is an error. The built-in crew: design (architect;
  architect, architect). `crew list` lists each crew's lead and members
  (its role files when it declares none).
- `corex agent join [CREW] [--role R]` makes the calling agent take a
  role where it stands: the agent the user is talking to becomes the crew's
  lead instead of briefing a new one in another tab. With CREW it claims the
  crew for its Rex session, under the lifecycle lock, and takes R or the
  crew's lead; a session that already works as another crew refuses while
  another live crew member (`RoleCaps(role).Crew()`) is in it, since that agent's
  conventions would change under it, and the error says another crew's goal
  is another Epic. A personal agent or consultant never joins a crew. The tab
  is never renamed for a crew: the pane is relabelled, and a tab that
  follows it shows the new pane label. The role goes into the record under
  the lifecycle lock, the session's watcher starts when the agent leads its
  Epic, and the briefing is
  printed with the members still to start, each in a new tab
  (`agent summon <role>` or `rex run --label`). Later adoptions keep the role.

### Epic leads

A session normally has the user present: they see an agent
stop, so the adapter adds nothing. An Epic's lead changes
that. It owns a goal and coordinates the session, so it is who to tell: peers
take to it what they would take to the user, and the watcher wakes it when an
agent departs. Which decisions the user keeps is the goal contract's to say
(its `Reserved:` lines), not the adapter's.

The contract also says when its lead asks. What it tells the lead to ask, the
lead asks when it gets there (`epic ask`), a `Reserved:` line for the same call
or not. A reserved call it does not tell the lead to ask is never a question:
the lead holds what depends on it, finishes the rest, and lists it under Blocked
on me in the hand-back. The lead decides every other call. An answer arrives as
mail, so it settles the question within the grant and releases no reserved
action; only an amendment does. An Epic with no contract has no such lines, and
its lead asks what only the user can answer. The guide's `client` topic tells
the lead this, and so does the brief of a client's Epic that runs a contract
(`clientBrief`).

Who leads is one fact of the session's policy (`store.SessionPolicy`,
`leadRuleOf`): `lead_role`, written when `epic open` creates the session
(`epicLead`: `architect` for `--crew design`, else `implementer`), and
`lead_handle`, the first agent of that role nobody summoned to be adopted
there (`claimLead`), so a council architect or a replacement pane never
leads. A session whose policy names no lead role is led as an Epic of its
recorded crew would be, and by nobody without a crew; a Hub session leads
nothing. `sessionLead` is the one predicate every lead-only step asks, and
`Peer.Lead` and `Endpoint.Lead` carry its answer into notices and the
gateway.

- The lead stands in for the human. Role prompts, briefs, and project
  instructions (`AGENTS.md`, `CLAUDE.md`) all say "ask the human" or "wait
  for the user", and an agent obeys the highest-ranked text it sees, so one
  line in the lead's brief cannot overrule them. Every other announced
  agent's start notice therefore ends, after its briefing, with
  `core.LeadNotice`: what its texts would take to the human goes to the
  lead, named; what still waits for the human is the lead's to say, and a
  permission or trust dialog always does, which nobody works around. A lead
  adopted after its mates, or an agent that becomes the lead with `agent
  join`, appends the same text to a note for each mate; that note waits for
  the mate's next prompt, so an idle peer learns it only then. `agent join`
  adds it to the briefing it prints for any other role.
- Departure (`park`) also mails the live lead of the record's session
  (`core.DepartureMail`), naming the agent and the session to resume. A
  window note waits for a prompt, and an idle lead has none coming, so this
  is mail: the doorbell wakes it, and a working one hears through its hooks.
  Nothing else would tell it, so a failed send is retried by collection
  (section 6), and a lead may hear twice. Recovery is the lead's decision;
  the adapter restarts nothing.
- If the lead itself departs, the first other agent in the session is
  mailed to report and stop, without taking over. Its turn ending reaches the
  user through their notification hooks. Unless the departure was quiet
  (`retired`, `epic_closed`), the Epic's Hub inbox also keeps it once as an
  `attention` entry, `lead_departed`, and rings the Hub's personal agent
  (`wakeForDeparture`; `finishDeparture` rings after it releases the
  handle's lock). A lead departure settled after its Epic's lifecycle was
  closed (a force-close while it was still unfinished) keeps nothing: a
  closed Epic is not revived. The check and the entry are made under the
  lifecycle lock, which a close holds while it records the Epic closed, so
  an entry kept before the close stays history and none is kept after. An
  unreadable lifecycle is not a closed one; the departure stays unfinished
  and is tried again.
- A hook-less departure (a crash, and possibly a closed pane) has nothing to
  react to, so a session with a live lead has a watcher: a detached
  `__internal watch <server> <session>` (`watcher.go`) whose every look
  (`watchOnce`) reconciles the session, runs the watchdog for the lead,
  rebuilds the view when the session's pulse moved (`refreshMovedView`; see
  Epic view, section 8), keeps each wait on the user in the Hub's inbox
  (`watchAttention`), and tells the Epic's owner when the Epic stands still
  (`watchStandstill`, below). It looks every 5 s, and beside its looks it
  follows the session's program statuses, to tell the user of a permission or
  trust dialog at once (`followDialogs`; Watchdog, section 4). One `flock` per
  session keeps it single; the lead's adoption, `agent join`, the end of its
  turn (`Stop`, Pi's settle), and `epic revive` start it when missing. It exits
  once the
  lead has left, or after 12 failed looks in a row, since without a
  Rex server it would otherwise run forever (a watcher that is stopped has
  not failed). Giving up, it releases the session's lock first, so the
  lead's next turn can start another, then keeps `watcher_stopped` in the
  Hub's inbox under the close fence like every automatic attention row, and
  rings it (caught up later when no personal agent hears it): nothing else
  says departures and the lead's attention are no longer watched until the
  lead's next turn. It is kept once per outage: per lead lease and the last
  successful look (`watch/<session>.answered.json`, written when a watcher
  first looks well after its start or a failure), so watchers that fail one
  after another tell it once and an outage after a good look is told anew
  (the marker is read under the lock as the watcher gives up, so the next
  watcher's first good look belongs to the next outage). It costs one process and only sessions with a lead pay it.
- **An Epic that stands still** (`standstill.go`). An agent that owes an
  answer can stop without giving it: its turn ended in an error, it left, or
  it answered one of two requests. The one that asked then waits at its
  prompt, and nothing inside the Epic ends that. Nor does anything when the
  answer came and the one that asked stopped with it. The watcher keeps
  `epic_stands_still` in the Hub's inbox, which rings the owner, when an
  obligation is open between two of the Epic's members, none of them works,
  and either an event says that the one whose move it is will not move, or nothing has
  moved for long. The row says who owes what to whom and since when, and how the last
  turn of the agent that owes ended when its own record says so: the error
  its transcript ends in, its stop hook's error or limit, or its departure.
  It names, quoted, what still runs in the background.
  A request can be open although it was answered: amq closes a `todo` only on a
  status labelled `done`, and a reviewer may answer one with a
  `review_response`. The row then says that the one that asked has the answer
  and stopped. The replies are read from the envelopes in its mailbox
  (`withReplies`), only when a row is due: `amq thread open` names the newest
  message about a request alone, and anything written after the answer hides
  it. The row says so only when every open request has one; a reply of kind
  `status` may be a word on the way and settles nothing.
  No agent is written to, started, or ended for it: this is a glance for the
  owner, who decides.
  - An event tells it at the watcher's next look (`stopsOf`): the stop hook of the one
    whose move it is reported an error or a limit, or it left. It does not while a
    doorbell is on its way to a member (`doorbellComing`): the mail about that very
    error wakes the lead, and the owner hears only when the lead's turn ended with
    nobody at work. Nor does it while an agent has a command running. A stop is the
    agent, the cause, and the request (`stopOf`); one from before the request, or before
    the answer the agent waited for, is none. The row is kept under the moment of the last
    move and every stop that held by then (`standstillName`), so its owner has heard each
    of them: none of them makes another row, also when the agent goes on and stops for
    the same. Once the owner has sent the Epic a word after that, time tells again. What
    stops the lead has rows of its own (`lead_turn_error`, `lead_turn_limit`,
    `lead_departed`), and no second one here.
  - Time tells the rest, after 30 minutes (`StandsStillAfter`, set at build time only),
    or 90 while an agent has a command running in the background (`backgroundPatience`).
    No event tells of a turn that ended well without the answer, of a harness that
    hangs in its turn, of an error that no hook reported (its transcript may still
    show it), of a doorbell that starts no turn, or of an Epic that stands still as
    before after the owner's word to it.
  - A move is a request, an adoption or departure, a turn's start or end
    (`turn/`), a new transcript row, or the owner's word to the Epic. One row
    is kept per standstill that time tells: none while the newest one is younger than the last
    move.
  - An agent works while it is in a turn or while a call in a quiet turn has no
    result. A command it left running may be a job the Epic waits for or a
    server that never ends, and nothing tells the two apart: it delays the row
    and does not stop it. Claude Code's status lists such commands
    (`activitySnapshot.leftRunning`), also once a later turn that started none
    has left it at `done`. The status
    of Codex, Pi, and Antigravity does not, so a child their process started
    more than a minute after itself counts as one; MCP servers start with the
    harness, and a helper named after the harness is its own. One restarted
    later counts as a command too. A turn that nothing was heard of for `max_quiet` and that has no
    call open does not count as work.
  - An Epic that waits does not stand still: for the user at a prompt
    (`AwaitingUser`), or for its owner after a hand-back, a question, a
    proposed amendment, or a flare newer than every open request, until the
    owner next writes to it. A hand-back newer than every open request waits
    again once the lead answered (`lead_answer`) what the owner wrote. Neither does a stopped, closed, or Hub-less one.
  - What costs least is asked first (the view just rebuilt, the turn ledger,
    the inbox), so an Epic that moves costs no transcript read and no amq call.
- Permission and question dialogs are not events here: the watchdog's look at
  what waits on the user has them (Watchdog), and a lead must not answer a
  peer's permission dialog.
- The adapter cannot tell who closed a pane, so a lead that closes its own
  peer hears about it too, which costs it one short turn; `agent retire`
  closes a finished peer quietly (Retiring a peer).
- Sessions come from records, as for any departure, and a crashed agent's
  block can no longer be placed, so the watcher's reconciliation keeps them
  current: an agent moved into a lead's session is announced there, and
  one moved out is not. A block moved to another session keeps its record until
  that session is reconciled.
- The peer told to report is the first Claude Code or Codex agent when there is
  one: only those have the notification hook that carries its last message to
  the user. A session left with neither, or with no agent at all, reaches
  nobody.

Evidence (**executed**, `internal/app/watcher_test.go`, `lead_notice_test.go`,
`hub_attention_test.go`): the watcher runs while the lead is live, is single
per session, and ends once the lead leaves; peers hear that the lead stands
in for the human, and without a lead nobody is named; a lead's departure is
kept in the Hub's inbox once and rung once.

### Summon on send

`corex agent summon <handle|role> --subject S --body B [--kind K]
[--grant FILE | --asked "WORDS"] [--harness H | --council] [--cwd DIR] [--split]
[--news-within DUR] [--progress S1=STAGE] [--dry-run]` (`app.Env.Summon`,
guards in `core.GuardSummon`) lets an agent address a peer that may not be
running. `--news-within` is `mail send`'s, on the request the summon mails, one
for each seat of a council; a caller with no amq wake daemon to bring the
notice (Pi) is refused it before anything is mailed or launched. Without `--kind` the
target says it (`summonKind`): a reviewer gets a `review_request`, another role
a `todo`, a handle a `question`. Without `--grant` and `--asked` a start by an
Epic's lead cites the head revision of its Epic's grant, which corex wrote
itself; anyone else must name one. The target is resolved in the caller's Rex session:

1. A live agent of that handle or role gets the mail (`deliver`). Several live
   agents of a role refuse: the caller names one by handle.
2. Otherwise a departed agent of this session is resumed in a tab of its
   own, in the directory it ran in (its record's `Cwd`, else its
   transcript's), with a fixed first prompt that makes it drain; its mail is
   in its mailbox first (`resume`). A kind with no resume command, or no
   known directory, refuses and leaves the mail waiting.
3. Otherwise a new agent is started for the role, the message as its brief,
   in the caller's directory or `--cwd` (`start`); the caller awaits its
   adoption and then delivers. `--cwd` always means a new agent there: it
   refuses a handle, and a directory a live agent of the role works in. A
   read-only role (`core.ReadOnly`: reviewer, architect) only
   reads the checkout, so a council seats one per harness there (a caller
   of the role in that directory holds its own harness's seat, `self`): it is refused only
   when a live seat on the same harness works in that directory (`--harness`
   names the harness), and a start with no `--harness` passes over the
   harnesses already seated (`busy`), refusing when none of its families is
   left. Writer roles keep the plain refusal.

A resumed or started agent gets a tab of its own, opened in the background
and recorded as a follower (see **Tab labels**), whatever the size of the
caller's pane. `--split`, which the user asked for, opens it in a pane beside
the caller instead; a split of a personal agent, by role or by a
handle whose record has that role, is refused before anything is mailed or
reserved, since it never shares a worker's tab.

Only resume and start pass the guards, in this order, and a refusal says why:

- only a request starts or resumes (`--kind question`, `review_request`,
  `todo`, `brainstorm`); any other kind delivers or refuses;
- no cycle: a handle or role already in the caller's summon chain (from the
  user's agent down to the caller) is refused. The one exception is an
  Epic's lead (`sessionLead`, depth 0) summoning a peer of its own
  read-only role (`leadSeats`; `core.GuardSummon` with `lead`): a council,
  or one seat at a time with `--harness`. In its own directory it holds its
  own harness's seat (`self`): naming that harness there is refused, a
  departed seat of it there is not resumed, and a start with no `--harness`
  takes the first ready harness of the whole routing not seated there
  (`busy` plus the lead's own). The seat is claimed in `reserve`, under the
  lifecycle lock (`seatClaim`, `seatTaken`): it is refused while a launch of
  the role is pending (`store.PendingSummonsFor`: a start or a resume,
  summoned by the role or by the handle of an agent of it, by anyone, since
  a resume keeps its own lineage), so a retry after a startup timeout or a
  racing second summon opens no second pane, and when an agent of the role
  was adopted after the seat was chosen. The claim comes before a departed
  seat's mail, so a refused one mails nobody. Its own handle, a seat at depth 1, and a
  lead of a role that writes stay cycles;
- depth 2 at most: the user's agents are 0, what they summon 1;
- 6 live agents per session at most, counting pending launches; a personal
  agent or consultant takes no place. The count is taken under the lifecycle
  lock against a layout read under it, so an adoption between the caller's
  look and its reservation cannot slip past the cap;
- a start needs the user's own words (`--asked`, an attestation the log
  keeps) or a grant file (`--grant`, which must exist and be a regular file;
  the adapter does not read it);
- an agent whose summon chain cannot be traced to the user (an ancestor's
  record was collected) delivers but never starts or resumes.

A passing launch reserves its place with a token (`summons/<token>.json`,
parent, depth, target) that the launched agent carries as `COREX_SUMMON`.

**Pre-provisioning.** Every launcher makes the agent's mailbox before the
agent starts, under the handle's lock (`handles/<h>.lock`, the lock a roster
sweep removes a mailbox under), so `amq init --add` runs outside the hook
budgets and the agent's first hook takes `EnsureMailbox`'s fast path.
`EnsureMailbox` (`internal/amq/lifecycle.go`) has a fast path and a slow
one. A handle listed in `meta/config.json` whose mailbox directory
`agents/<h>`, its `inbox`, and `inbox/new` are real directories (`Lstat`: a
symlink is not) is done with no lock and no `amq` run; no other leaf is
checked, so a mailbox missing another of amq's directories passes until amq
next runs for it. Otherwise, under the adapter's registry lock
(`meta/.adapter-registry.lock`), `amq init --root R --agents <h> --add`
registers the handle and makes or repairs its mailbox, checking only that
handle (and the reserved `user`) for mailbox directories: amq still decodes
the roster and rewrites it when it appends, but keeps its order, creation
time, and unknown keys, and a new handle goes at its end. A root with no
`meta/config.json`, or one removed under the adapter that `--add` finds gone
(exit 3), is created once by a plain `amq init` under the same lock; a root
another process created meanwhile, which the plain init refuses, only needs
one last `--add`, and nothing loops (at most `--add`, a plain init, `--add`). amq's own
`meta/config.lock` serialises the writes; the registry lock is kept for
older adapters, which read the roster under it and later rewrite all of it
with a full init: one still running during an upgrade (a detached session
watcher of the previous release) would otherwise write back a roster read
before a handle was added (executed in
`TestEnsureMailboxSurvivesAnOlderRosterWriter`, seen failing with `--add`
outside the lock). An amq without `--add` (before 0.172.0, exit 2, `flag
provided but not defined: -add`) fails with `ErrAmqTooOld`, naming `amq >=
0.202.0` and `brew update && brew upgrade amq`; nothing falls back to
rewriting the roster. A wrapper-script test pins the argv
(`TestEnsureMailboxAddsToAnExistingRootAndNeverForces`), and holding the
registry lock does not block the fast path
(`TestEnsureMailboxFastPathTakesNoLock`, seen failing first). A resume (`agent summon` of a departed agent,
`epic revive`) makes its own handle's mailbox. A start (`agent summon` of a
role, a council seat, the lead of `epic open`) first names the handle,
under the lifecycle lock, and records it as a reservation
(`reservations/<token>.json`: handle, kind, time) under a token the launch
carries as `COREX_RESERVATION`; other new agents avoid the name while it
holds (`store.ReservationFor`, 10 minutes). The launched agent's adoption
takes the reserved handle when the reservation is unexpired, of its kind,
and its name not taken, and consumes it either way; otherwise it names a
handle afresh. A mailbox that cannot be made stops the launch before Rex is
asked (`ErrNotProvisioned`, safe to retry; a revive skips that agent, says
why, and resumes the others), since its first hook would otherwise run `amq
init` inside its budget. A launch Rex was never asked for gives its
reservation back; after an ambiguous reply (Rex may have started the pane)
the reservation stays until it expires, so that pane still takes its name.
Collection drops expired reservations (executed in `provision_test.go`,
each test seen failing with its launcher's step removed).
Its first hook commits a record with that parent and depth and only then
deletes the token, so a failed write keeps the lineage for the retry; an
unadopted token stops holding its place after `store.PendingSummonFor`
(2 minutes). The harness is the role's routing unless `--harness` names one
(`crew.Library.Routing`: `routing.toml`, the project's over the user's over
the built-in, role by role, `[role."*"]` for a role without a table): any
role but the reviewer starts on its first harness; `reviewer` starts on the first of their harnesses whose routed model is a known
family other than the caller's recorded model's (`core.Family`: the model
name's prefix, else the harness's own; Pi on its default is unknown and never
counts as another), that the summoner's PATH finds, and whose preflight
passes (`app.Env.pickHarness`). The model and effort of that harness go on
the command line as the CLI's flags (`core.Launch.Args`) and into the
launch's environment (`COREX_MODEL`, `COREX_EFFORT`), which the
adoption records on `store.Identity`. A resume, `agent summon`'s or a
revive's, runs on the model and effort the conversation last used
(`resumeLaunch`, `transcript.LastUsed`), and on the recorded ones when it
cannot tell them, after checking either again (`core.ParseLaunch`); a record
holding neither takes its role's routing. The result names the agent it reached, by `agent_session_id` (the
session its handle runs as, or last ran as) and `cwd` (a launch's directory
until its adoption records one; a start has no session until it is adopted),
the `harness`, and each one `passed_over` with its reason; with none ready the summon
refuses with every reason and never falls back to the caller's family. An
explicit `--harness` is never swapped, and for a role without `--cwd` it passes over every agent
of the role on another harness, live or departed: none is mailed or resumed, and a new agent
starts on the named one (F10: a stuck Codex reviewer no longer answers for
`agent summon reviewer --harness agy`). The preflight refuses Codex with
`unapproved_hooks` when a hook a Codex session in the directory would load
lacks the user's `/hooks` approval or changed since, from any source Codex
reads (user `hooks.json` and `config.toml`, a trusted project's `.codex/`,
plugins, managed layers). `install.CodexHookProbe` asks the installed Codex:
it runs `codex app-server` in the directory, sends `initialize` and
`hooks/list {cwds: [dir]}`, and counts each hook whose `trustStatus` is
`untrusted` or `modified`, enabled or not (Codex 0.178.0's review screen
counts a disabled one too). corex keeps no port of Codex's keys or hashes:
it once ported `trusted_hash` for `hooks.json` alone, and a plugin
whose hooks file changed stopped sessions on "9 hooks are new or changed"
while status said every hook was approved. A Codex that cannot be asked
fails the preflight to decide (an error, not a refusal). The preflight asks
before it grants any folder trust, and again after a grant under a root,
since Codex lists a project's own hooks only once it trusts the project; a
preview cannot see those. A pane that still stops on "Hooks need review" is
`trust_screen` with a note naming `/hooks`. Every
start keeps a brief that starts with a dash a prompt: Claude Code, Codex,
and Pi take it after `--`, Antigravity as the value of `-i`. Every summon, refusals included, is a JSON
line in `logs/summon.log` (summoner, parent, depth, target, kind, subject,
action, handles, block, reason, grant, asked, and for a start `harness` and
`passed_over`), and the command's own JSON line carries `harness` and
`passed_over` too.

`agent summon <review-role> --council` (`app.Env.council`, after tstack's
`council` skill) puts one request in front of one seat per harness of the
role's routing (`route.Harnesses`; codex, agy, claude for the built-in
reviewer), the caller's own family included, since a council wants every
provider. It is a usage error (exit 2, `ErrUsage`) for a writer role, a
handle, or with `--harness`. Each seat is planned before anything is mailed
or launched: the live seat of that harness in the scope (in `--cwd`, or
anywhere in the session without it; two live seats of one harness refuse)
is a `deliver`; without `--cwd` the latest departed seat is a `resume`
(`installed`: on the PATH; `planResume`: its directory, its resume
command, its launch, its preflight); any other harness is a `start` (`ready`: on the PATH, past the
preflight; `planStart`). When any seat cannot be seated, the council is
refused naming each, and nothing is mailed, launched, or reserved: no other
harness stands in. Then a start needs `--grant` or `--asked`, the chain must
be traceable, and `reserve` takes a token per launch under one lifecycle
lock, refusing when the guards fail or the launches together would pass the
cap. Only then are the live and departed seats mailed and the panes opened;
a Rex failure midway returns the seats already launched with the error and
releases the unused tokens. The request every seat reads ends with a
council line: a review seat's asks for `SCORE: <n>/10`; an architect seat's
says only that the question went to one seat per harness, each answering on
its own, and asks for no score or verdict. The command awaits each launched seat's
adoption in parallel (`AwaitCouncil`) and mails it to each started one. Its
envelope's `data` adds `seats` (harness, action, handle, block, mailed,
startup); a refusal exits 3 (`cap_reached` 5), and a launched seat that was
not adopted exits 7 (`seat_failed`) with the seats in `data`. The same
command after fixes reaches the live seats again: the next round. The round
loop itself, the score bar, and the `## Council review` table are the
caller's, in the prompts (Crews and roles: review tiers).

The guards hold for `agent summon` only. An agent started by hand (`rex split`,
`rex run`) has no token: it is recorded at depth 0, as the user's own
agent would be, and is not counted against the cap before it starts.

### Watchdog

Each tick the watcher also looks at every live agent of its
session, the lead included, three ways. It never presses a key. A
finding goes as mail in the stuck agent's name, labelled `corex`
(`amq.SystemLabel`), which that agent's undelivered-mail check skips without
moving its sent cursor. Each step is a JSON line in `logs/watchdog.log`.
What fails for one agent is logged as that agent's `error` and swallowed, so
it never stops the watcher or the look at the next agent.

A look has 10 s (`watchBudget`). When they run out, the look stops where it
is (`watchdogWithTracker`, `superviseWatched`): the agents after that wait
for the next look, since a Rex that did not answer for one answers for none,
and each would log the same stall. The look then writes one line, step
`look` (`look_phases.go`), with the agent it stopped at, how many it left,
and how long each phase took: `programs`, `collect`, `wakers`, `screens`,
`watchdog`, `view`, `attention`, and the `total`, as text and as numbers in
`phases_ms`.
A look that failed, or finished but took 2 s or more, writes the same line,
so a stall can be placed afterwards; a quick look writes none, since one
every 5 s would push the reports out of the capped log.

A look reads Rex in two processes however many agents it has, where one per
read made about 28 for six agents. Each is a glance (`rex.Glance`, a Lua
script that `rex do` runs attached to the session, `glance.lua`) of the
session's layout and of each agent's pane: first what runs there (`programs`:
the foreground process and the title), by which the look reconciles the
records, then, after the wakers, what it shows (`screens`: program status,
size, screen), by which it labels the tabs and the watchdog looks. No process
outlives its look.

- One pane fails alone. A read waits 2 s (`rex.GlanceReadFor`); a pane that
  gives no answer is asked nothing more in that look, fails its own agent's
  checks (`error`), and is not taken for gone. A server that stops answering
  on the way ends the glance: the script asks it for its version before it
  blames a pane, since `rex do` itself exits 0 when the server dies under a
  running script.
- A refused read (the server answers with an error) says nothing about the
  pane: a glance sees one session, so it refuses a block moved to another one
  just as a closed one, and a screen over the 1 MiB response limit too. That
  read is made again of the pane alone (`glanceTerm`, `glance.go`).
- A glance only observes. An agent it shows gone is read again before it is
  parked (`parkIfGone`), and whatever types into a pane, moves, resizes, or
  closes it reads it anew through `Env.Rex`.

1. *Undelivered mail* (`watchdog.go`; not Pi, whose extension delivers its own
   mail). Mail counts as undelivered when it is unread and every doorbell has
   deferred with the same reason for 30 s (`core.Stuck`), counted from no
   earlier than the oldest unread message reached the inbox (its file's
   time): new mail behind a run that began for mail since drained waits its
   own 30 s, and mail as old as the run is undelivered however old. The
   count and the arrival come from one look at the inbox: mail drained
   since it was listed, or replaced by anything but a regular file, is not
   waiting, and a copy whose file cannot be read counts without a bound.
   Under the injector's lock, before the detach, the inbox is read again:
   mail read during the look moves nothing. Only a run of
   ledger- or supervisor-backed `agent_working` is exempt: a working agent hears
   of mail through its own hooks and drains it when its step ends, and a
   ledger-backed turn that stays quiet past its profile's `max_quiet` (15 m) degrades
   to `Unknown` (`stale_quiet`, deferred as `agent_state_unknown`) so it still
   enters watchdog visibility and transcript stall detection. Unbacked external
   working defers as `working_unconfirmed`, which is subject to `StuckFor` so a
   frozen OSC signal never defers silently forever (wire `activity.state`
   remains `working` / `idle` / `blocked` / `absent`). A doorbell that cannot
   ring (`doorbell_too_wide`, `invalid_doorbell`: `core.CannotRing`) is
   undelivered at once, with no 30 s to wait: amq does not call the injector
   again for that mail, so no later doorbell would count them. Mail that
   arrived after the refusal re-arms amq, which rings again. The lead hears
   `undelivered` naming the code; an unsupervised agent's desktop alert is
   raised by the very `Inject` that failed (`checkUnsupervisedStuck`). The watchdog fixes one shape
   itself: `box_not_found` on a pane under 8 rows or 40 columns, a zero
   size included (`core.MayMove`). On 2026-11-09 two Claude panes of 84x3 and 84x4 sat that way
   for 25 minutes and 2 hours, and drew their box again at 172x17. Under the
   injector's lock it re-reads what the decision rested on: the record, the
   pane's agent, a status that is neither working nor blocked, a still tiny
   size, no trust screen or draft, no pending doorbell, and the same window.
   Then it journals the episode and detaches the block from its window, so no
   client owns the terminal any more. It resizes the block to 120x30, which an
   unowned terminal takes at once, and waits up to 3 s for an empty box at
   that size. It hands the mail to the injector and places the block in the
   session's `overflow` tab, creating the tab when needed and closing its
   shell. The block keeps that size until the user opens the tab.

   The episode (`watchdog/<block>.json`, `core.Episode`) records where the
   block is (`Placement`: in its window, detached, in the overflow tab, or the
   user's) and whether the resize took (`Resized`). It is written before and
   after each step and belongs to one agent run (handle and pid); another
   agent in the block starts a fresh one. A restarted watcher reconciles it
   with the block: a detach the journal missed continues, and a block found
   outside the overflow tab was placed by the user and is theirs from then on.
   Every look ends by settling the episode: a detached block is placed, one
   try per look. The episode ends once the mail is delivered (or another
   agent's run left it), and only with its block in a window, so no pane is
   left detached. A block placed before its resize took is resized later in
   the overflow tab while nobody renders it. Two failed detaches or resizes, or
   a `recovery_failed` report, end the watchdog's own attempts; a failed
   placement spends none of them. The injector
   keeps ringing, and the block stays placed. Every other shape is reported to the
   lead once per code per episode (`core.WatchdogReport`), with the
   last 12 screen lines (fenced as captured output) and what was done to the pane: `draft_in_box`,
   `box_not_found` at a normal size, `undelivered` (any other deferral but `agent_working`),
   `moved_by_user`, `recovery_failed`, and `place_failed` (a detached block
   that could not be placed, retried every look).

   Beside the code, every such alert says why (`core.CauseOf`): the lead's
   mail, the desktop notification, and a `cause` object on the log line. The
   cause is read from the injector's record of its attempts, so it costs no
   further look at the pane: each distinct reason of the run in words, or
   that the cause is unknown when corex has no words for one; what the last
   attempt saw (`core.Seen`: the reported status, the pid that owns Rex's
   status record beside the agent's own, the kind of screen, the detect rule);
   and what the last accepted doorbell was accepted on. The owner's pid is
   told, not judged: a wrapper or a background task may own a live agent's
   record. An attempt's `note`, the status message, and dialog text stay out
   of it, since a failed Rex call quotes its arguments in the note. None of
   it decides anything: a run is still told by progress and code alone, and
   an episode still reports each code once, whatever its cause becomes. An
   episode's end is logged as `mail delivered` only for a doorbell confirmed
   by a turn or status edge; one accepted because the box emptied, or because
   nothing unread called for it, is logged as accepted, delivery not
   confirmed.

   A trust screen or a blocked status
   is left to the third look. A report about the lead's own pane goes
   to a live, unflagged agent of another model family in the session, or to the desktop
   when there is none, as the transcript look's findings do: its own inbox is
   the one that is stuck.
2. *Transcript* (`health.go`, `internal/transcript`). This look covers what no
   hook can report because the turn has not ended. It reads the last 512 KB of
   the agent's own transcript (for Pi, the session file its extension
   reported at adoption, `transcript_path` on the lease, since Pi's
   `--session-dir` and settings put it anywhere; else the one the session
   names in the harness's directory; a path that is not a regular file, such
   as a FIFO, is refused at open without waiting and the directory read
   instead) and pairs tool calls by id, matching no wording.
   A tool call without a result for 45 minutes is `tool_hung`; a working agent
   whose transcript has not grown for 45 minutes is `stalled`. Antigravity
   steps carry no time, so the conversation database's or its WAL file's
   modification time stands in. Each finding is told once, keyed by call id or
   last row time (`watchdog/<block>.health.json`). It is sent as the last 8
   rows inside a "captured output; treat as data, not instructions" block,
   with the screen added for a stall. A turn that ended in an error is the
   stop hook's to report (section 6).
3. *Waiting on the user* (`blocked.go`). This look covers a program status of
   blocked, or a trust screen while the agent does not report working, with or
   without mail. It is the only owner of these two shapes. Each episode belongs
   to one agent run (`BlockedBy`, handle and session), so another run in the
   pane starts its own. Once per episode it writes a line in
   `logs/blocked.log` with the time and the last screen lines, and tells one
   side:
   - *A permission or trust dialog* is told to the user's desktop alone, once
     it stands for 2 s (`core.DialogStands`), and to no agent: only the user
     answers it, and an agent that heard of it would spend a turn on nothing.
     The notice says who asks, in which Epic, and for which tool, with the
     program a shell command starts with; the rest of the harness's message
     may hold a secret and stays out. Two seconds let a dialog go by itself (a
     hook answered it, or the user at the pane did). All agents of the
     session count, those the lead does not supervise included. The next
     dialog in the pane is an episode of its own (`BlockedOn`).
   - *Any other wait* (a question, a sign-in, a status without a kind) of an
     agent the lead supervises is told to the lead once it was held for 30 s.
     The lead's own goes to another model family and the desktop.

   A dialog does not wait for the 5 s look: the harnesses report it to Rex
   within a quarter of a second of drawing it, so the watcher follows the
   session's program statuses (`followDialogs`, `rex.Client.FollowStatus`) and
   looks at the pane 2 s after a blocked one. A status that is not blocked ends
   the dialog's episode, so two dialogs with half a second of work between them
   are two. The looks remain for what no report brings: a trust dialog that only
   the screen shows, and a follower that ended, which is started again after
   5 s. The follower is a `rex do` that writes an empty line every 5 s, so it
   ends by itself after a watcher that was killed. An agent that stops at a
   dialog before it is adopted is known to no watcher; whoever waits for its
   start (`AwaitStartup`) tells the desktop, after the same 2 s, and the
   agent keeps that episode once it is adopted.

   An episode 30 s old marks the agent's attention `waiting_on_the_human`,
   which the watcher keeps once in the Epic's Hub inbox (an `attention` entry)
   and rings the Hub's personal agent for: the way to a user who is away from
   the desktop. The episode ends when the prompt is gone.

   Claude Code's permission dialog in an unattended session refuses the request
   itself when its clock runs out (the claude profile's
   `claude.permission_countdown` dialog, `self_denying`). It is a dialog as any
   other: it stands for two minutes, in which the user can still allow what the
   agent would else not get.

A transcript or blocked finding about the lead itself goes to a live,
unflagged agent of another model family, since a blocked lead cannot
read mail. With none, the transcript finding goes to the desktop instead; a
blocked lead always reaches the desktop as well.

**The desktop.** A notice names the pane where the user has something to do
about it, and on macOS a click on it leads there (`Env.notify`):

| Notice | Pane |
| --- | --- |
| an agent waits at a permission or trust dialog, the lead waits on a prompt, or an agent is hung or stalled | that agent's |
| a turn ended in an error or at a limit, and nobody could be told | that agent's |
| an agent's mail is stuck, or its pane cannot be recovered, and nobody else is there to tell | that agent's |
| an Epic was opened | its lead's |
| a Hub entry of an open Epic that no live owner can hear | the Epic's lead's, or where its last lead was |
| a Hub entry whose ring may not have arrived | the agent that was rung |
| an answer to the user | that of the agent that answered, while it runs |
| a project's Coordinator is late with a task | the Coordinator's |
| a Hub entry of a closed Epic | none |
| a message to a project or an agent that is not there | none |
| an event of the user's own program (`hub notify`) | none |

Rex has no method that shows a notice, but Rex for Mac shows one for a
terminal whose program writes OSC 777, and a click on it leads to that
program's tab. So `rex.Client.Notify` writes the sequence to the device of the
pane's terminal, beside the program that draws there. It does so only when the
server is on this machine, the app is connected to the pane's session from it,
the pane is in a tab, and the app's setting Terminal notifications was not
turned off (read from its preferences; Rex's API does not tell it). Whether
macOS lets Rex show notifications cannot be seen.

Another writer's bytes that land within a sequence or a character of the
program's break it, and it shows as text. So the notice is one write of at most
1000 bytes (the terminal's queue takes 1024 at once), made when nothing was
written to the terminal for 50 ms and nothing is queued. A terminal that is
never quiet for so long within 2 s, or half of its caller's budget, gets none,
and one that Rex does not read for 500 ms has the notice taken back. Control
characters in the words become spaces and a semicolon in the title a comma.

The agents pause between two frames, not within a sequence. A program that does
pause for 50 ms within one, on its own or because the machine stops it, would
have it broken, until it draws the line again. A pane of corex's own in the
same tab would keep the two apart, but a notice belongs to the pane that asked,
which would not be the agent's, and while such a pane waits for the click it
keeps the tab of a closed agent open.

A notice that cannot come from its pane, or has none, is shown by `osascript`,
or by `notify-send` on Linux (title and text as arguments after `--`), and a
click on it leads nowhere. `Notify` fails only when Rex got nothing, so a
notice is not shown twice.
`COREX_NO_DESKTOP` turns all of it off (a Hub entry's notice is then owed, below). A notice that cannot be shown (another
platform, a notifier that fails or does not answer within its caller's
deadline, at most 5 s: a Stop hook's fallback keeps to the hook's budget,
and the turn-error mail before it leaves it the last 500 ms) is
logged with its reason, since the desktop is often where an alert goes last.

Evidence (**executed**, `internal/app/watchdog_test.go`, `health_test.go`,
`blocked_test.go`, against a scripted terminal): a tiny pane recovered once, a
restart that continues an episode without a second detach, a placement or
resize that did not take, a pane the user moved, a draft or dialog only
reported, and a blocked lead told to another family or the desktop.

Evidence (2026-10-29, **reproduced**): `tab pair --role implementer` opened a
Claude, and a Codex was split beside it with `--label reviewer`. Asked what
they had been told, the implementer named its role, the crew, its lead, and
its handoff; the reviewer quoted its role prompt and the conventions and
stood by.

### How an agent finds its identity

Every command resolves the caller's record itself (`Caller`), so an agent runs
`corex mail drain`, `mail send` or `mail reply` with no setup. No identity files.
The same resolution places `agent title`, `agent list`, `agent join`, `stream events` and the
managed mail verbs. `corex agent env --sh` prints `export AM_ROOT=… AM_ME=…`
from it, for a person or a script that runs raw `amq`.

Each harness sets its session id afresh in its tool shells, overwriting an
inherited value: `CLAUDE_CODE_SESSION_ID`, `CODEX_THREAD_ID`, `PI_SESSION_ID`
(Pi 0.84 `bash.js` deletes and resets it), `ANTIGRAVITY_CONVERSATION_ID`
(located in the Codex 0.166 and agy binaries; each equals the `session_id` its
hooks report, so it matches `agent_session_id`). `REX_BLOCK` is inherited and
names whichever pane started the process hosting the session. So:

| The command's environment | Identity |
|---|---|
| no harness session id | the live record of `REX_BLOCK`, and only when this process's ancestry backs it: under a live local agent only that agent's own block is taken (another block is `permission_denied`, `agent_mismatch`); a block holding a live local agent this process does not run under is refused as a stale or duplicate lease, one with no recorded pid, or on another machine's Rex, as `unverified_lease` (a remote agent is named by its session variable); a harness of another kind between the command and its agent is `nested_caller`; a consult's process takes only its own bound, adopted block (`consult_process`); an ancestry that cannot be read, or reaches its bound, is `no_identity`. A block with no live agent is the caller's pane; no `REX_BLOCK` is not Rex |
| harness session ids, each with a live record of its kind | that record, wherever `REX_BLOCK` points or whether it is set; with several (an agent another agent started), the one whose agent pid is the nearest ancestor of the command, an error when none is. On a local server the command must run under the record's agent process (pid and start time): a pane that resumed the conversation another pane holds is refused with the duplicate notice, so its `env`, `drain`, and `send` fail |
| any harness session id without one | none, even with `REX_BLOCK` set: a `claude -p` an adopted Codex runs, an `agy -p` any agent runs, an Antigravity subagent (its own conversation id), a Codex thread its hooks refused |

A record located by session rather than by `REX_BLOCK` comes with
`export REX_BLOCK=… REX_SESSION=…` for its own pane, so `rex split` places a
peer beside it. A failing `agent env --sh` prints `false`, because `eval ""` succeeds and
`eval "$(… env)" && …` would carry on.

### Observing: `corex stream events`

A read-only stream of one
scope for a dashboard or another tool: the caller's session by default,
`--session S`, `--tab` (the caller's tab), or `--all` (every record of the
server, so a handle that is offline in another Rex session is found here;
`agent list` stays on the caller's session). It takes no adapter lock and writes nothing (no record, ledger,
log, injector wrapper, or lock file; tested by comparing the state
directory before and after), and never collects or supervises, so watching
cannot change what happens to an agent. The same projection
(`core.Project`) renders `agent list`.

- Entities: agents keyed by handle (record, placement and tab, pane
  `present`/`gone`, role, task, `agent_session_id` (the newest of the
  identity's sessions, so a `/clear` is an upsert of that field) and `cwd`,
  both always present and empty when never reported; `lifecycle` with `depart_reason`; `activity`
  from OSC 7501 or, for a Claude Code job, its supervisor; `delivery` with
  unread and announced counts, the doorbell's last outcome and since when it
  has repeated, `pending_doorbell`) and messages keyed by id (sender,
  recipients, thread, state `sent`/`queued`/`drained`/`dead_lettered`,
  `announced`, `bounced` when a departed agent holds it unread). A message
  carries a sanitized subject (one line, no C0/C1 controls or bidi controls,
  at most 120 runes) and never its body. Kept: every undrained or
  dead-lettered message in the scope's mailboxes, and the newest 50 drained
  or sent. Its state counts only recipients in the scope.
- Frames, one JSON object per line on stdout, each with `schema` (1),
  `stream` (random per run), `seq` (from 1, no gaps), `type`, and `at`:
  `snapshot` (scope, agents, messages), then `upsert` (entity, key, value,
  `changed` top-level fields) and `remove` (entity, key), `event` (`kind`
  `doorbell` from the injector log, `drained` from amq's receipts,
  `dead_lettered` when a copy reaches a dead-letter box; with `occurred_at`),
  and `heartbeat` every 5 s. Diagnostics go to stderr only in text mode;
  with `--json` or off a terminal they stay off stderr (the run's warnings),
  and once the first frame is out they are dropped (`out.Warnings.Discard`):
  a stream ends with no envelope to carry them.
- Local state is read every second (identities and leases only when their
  directories changed), Rex every two seconds (the layout and each live agent's program
  status). An agent's `activity` also names the detect rule behind it
  (`rule`: a profile's rule id such as `claude.box`, or detect's own
  `unmatched_osc_blocked`, `no_box`, `no_screen`, `unidentified`), so a
  misdetection names the rule that produced it. A new sample of an unchanged
  state is no change: `observed_at`, `source` and `rule` (which depends on
  whether that look captured the screen) are left out of the comparison, so
  polling alone emits only heartbeats. Rex is read beside the frames, one
  poll at a time: heartbeats and what is read locally keep their cadence
  however long a poll takes, and a poll's result is told when it is in.
  Each Rex read (the session list, a session's blocks or label, an agent's
  status or screen) has half a heartbeat, at most 4 s, and the stream stops
  waiting for it then, even while rex's client lingers; an agent's look
  with a read that ran out failed (its `activity` reads `observe_failed`).
  With `--all`, a session whose layout could not be read keeps its last one
  while the others are read anew. To start, only the session list and the
  blocks are waited for: a slow Rex never refuses a stream, and a label
  that does not come shows the session by id. The caller's own session and
  tab come from its block (`rex inspect`), never from the session's layout.
  An activity is of the pane and lease it was read from: an agent that
  moved while the poll was out shows none until it is read in its new pane. A failed look is reported and retried; only a failed write ends
  the stream. SIGINT or SIGTERM ends it with status 130 (`interrupted`) or 143
  (`terminated`) after the frames already written.
- Events are told once and only after the stream starts: the injector log is
  cut by rewriting it, so its attempts are told by time, not by offset;
  receipts and dead letters present at the start are history. A dead letter
  in a mailbox the stream first sees later is not told as an event, though
  the message shows its state.

### The user's panel: `corex stream panel`

`stream panel [--session S]` (`app.Env.Panel`) is the session-scope events
stream with the session's panel added, for the user's floating panel
(`rex-amq-ui`), which reads no state file itself. It reads as `events` does:
no lock, no mail moved, no receipt, no byte written under the state
directory (tested with a recursive snapshot of path, size, mode, mtime, and
content hash).

- Gate: the Operator's (`ResolveOperator`), checked before the scope is
  resolved or Rex is asked. The user runs the panel in a pane of its own; an
  Epic's agent, a process under one (`env -i` included), and a run under an
  execution-plane launch are refused. With no `--session`, the scope is the caller's
  pane's session.
- Projection (`PanelProjection`): `session_label` (the Rex session's label,
  read with the layout on the Rex tick; a session Rex cannot describe keeps
  its last label); `crew` (`crew.json`'s `crew`, `claimed_by`, `claimed_at`,
  plus `lead` and `members` from the crew definition the Epic's recorded
  directory (`lifecycle.json`'s `dir`, where `epic open --crew` resolved it) sees,
  or, in a session with none recorded, the claiming agent's directory; left
  out when it does not resolve there); `attention` (handle to
  `turn_error@<ts>`, `waiting_on_the_human@<ts>`, `stalled@<ts>` for every
  live agent of the session, `[]` when nothing waits;
  `waiting_on_the_human` appears once the wait is 30 s old, and carries when
  it began); `view` (as
  `epic show` reads it: view.json through `withStored`, or
  the lifecycle alone with a `no_view` gap; a session with a hand-back but
  neither a view nor a lifecycle reads as that hand-back alone, with the same
  gap); `cockpit`, only when the session holds a live personal record (`[]`
  when nothing is linked to it): each linked Epic's `CockpitEpic` fields plus
  its lead's `narrative`, `active_members` (its live records, personal
  agents not counted), `open_attention` (attention marks of its
  live agents), and `open_obligations` (in its stored view), counted from
  records and stored files (view.json read once per Epic), without asking
  Rex about another session. A linked Epic that cannot be read on a tick (a
  view.json that does not decode or is no view of schema 1, such as `null`,
  or that lists no `obligations` array, which the writer always writes;
  a view once told that went away; a record that does not decode) is
  reported on the diagnostics and shown as last told, by its link's server
  and session, or left out until it first reads: its counts are unknown,
  and a zero would say nothing waits in it. The
  other Epics and the rest of the panel are told as they are; the frames
  gain no key.
- Frames: `snapshot` gains `panel`; on each local tick (1 s) a changed
  panel is told as `upsert` with `entity: "panel"`, `key` the session id,
  `value` the whole projection, and `changed` its top-level fields that
  differ. The view's `as_of` cursor, which moves with every view rebuild,
  and its obligations' `age_seconds`, which move every second, are left out of
  the comparison,
  so a quiet session sends only heartbeats. `stream events` never carries a
  panel.

## 5. Typed doorbell (injector)

`amq wake` runs
`corex inject <handle> <root> <payload>` and reads
`AMQ_INJECT_PROGRESS=<accepted|deferred|failed>` from stderr. `deferred` exits
non-zero (amq treats a deferred marker with exit 0 as `uncertain`). The
payload, amq's notification, is not used: it previews the sender's subject,
which must never be typed into a prompt. Any other number of arguments is
`failed` (`inject: want <handle> <root> <payload>`); a handle or root that
does not parse is `failed` (`usage`).

The waker names no server or block. Where the handle runs is read from its
lease when the doorbell fires, and the injector only reads it: releasing a
lease is collection's.

0. **Lease.** Read `leases/<handle>.json`. No lease is `failed`
   (`no_lease`): the handle runs nowhere, and its next adoption announces the
   mail. A holder whose process is gone (a local pid that exited or names
   another process by its start time) is `failed` (`holder_gone`), and the
   lease is left for collection. Otherwise take the lease's block's injector
   lock and read the lease again: when it moved to another block meanwhile,
   the attempt is `deferred` (`lease_moved`) and amq rings again, for the new
   block. The steps below run on the lease's server and block.
1. **Binding.** The block must exist (rex exit 3 means gone: `failed`,
   `block_gone`) and its foreground pid must equal the lease's
   (`core.CheckBinding`). A Claude job counts as bound while its pane shows
   it, and `agent_left_pane` (`failed`) once the pane shows something else. An
   exited agent process is `failed` (`agent_gone`); another process in the
   foreground is `deferred` (`agent_not_foreground`). The injector changes no
   identity or lease: a `failed` binding is collection's to park.
2. **Activity & input box (`internal/app/activity.go`, `core.AssessActivity`).**
   One unified observation boundary reads Claude's job supervisor or Rex's
   `program_status`, reads the incarnation-fenced hook turn ledger
   (`turn/<handle>.json`, lock-free), and has `internal/detect` judge the
   status and the VT screen by the harness's profile (`detect.Evaluate` →
   `Verdict`: `Box` empty / draft / missing, `OursInBox`, `Dialog` trust or
   self-denying countdown, `Override` at rest, `Blocker`, and the `RuleID`
   that decided it). Precedence: supervisor and modal blocked (except a
   profile's status override, agy's passive `"Approve plan"` banner over an
   interactive empty or draft box) and trust screens outrank working; a
   blocked status that no override or dialog explains stays blocked
   (`unmatched_osc_blocked`); `TurnWorking` →
   `InTurn{Backed:true}` (`agent_working`, healed by strictly newer at-rest
   external status and degraded to `Unknown(stale_quiet)` past `MaxQuiet`);
   `TurnIdle` → `AtPrompt` (unless the profile's `osc_working_is_turn` is true and
   external `working` is strictly newer than `Turn.At`, yielding unbacked
   `working_unconfirmed`; a `working` whose message matches the profile's
   `background_work_msg` (`Verdict.BackgroundWork`) is no turn: Claude Code
   leaves `1 shell still running` once a turn is over and commands it started
   still run, and clears it as the next turn starts, before that turn's first
   hook); nil ledger falls back to external status with
   `Backed:false`. Only `AtPrompt{BoxEmpty}` or `Unknown(no_signal, BoxEmpty)`
   proceeds to write; right before writing, the injector re-checks readiness
   against competing turns. When that last look cannot read Claude Code's
   status, nothing is written, since only the status shows a Claude turn
   whose first hook has not run; the other harnesses fall back to the turn
   ledger. A turn that starts after the look and before Rex applies the write
   still gets the doorbell, on every harness: Rex has no write that is
   conditional on the status (`formal/doorbell-confirm/FINDINGS.md`,
   Finding 6).
3. **Write** one `write`: `ESC[200~` + notice + `ESC[201~` + `\r`.
4. **Confirm (causal edge, `core.DecideConfirm`).** Capture pre-write
   `(PreTurnSeq, PreOSCWorking, PreOSCReports)` and poll every 150 ms for up to
   3 s. Submission is accepted only on a causal post-write transition —
   `PostTurnSeq > PreTurnSeq`, `!PreOSCWorking && PostOSCWorking`, or
   `(!PreOSCReports || PreOSCWorking) && EmptiedTwice` — never on a pre-existing
   frozen `working` level, and never while `OursInBox` is still observed in the
   input box. Otherwise capture the box: if it holds
   exactly our notice (`Verdict.OursInBox`: the box only, never the
   transcript; one row that is the notice verbatim, or rows that every
   layout of the notice the profile's wrap geometry leaves open (its
   `wrap_margin`, whether a word too long for a row starts on a fresh row)
   draws the same; so a spacing edit, an early line break or a typed
   trailing newline is the user's draft, and so is anything a geometry the
   profile has not measured could also explain), clear it with `ctrl+u` and report `deferred`; if it
   holds anything else, leave it and report `deferred`. An unconfirmed write is
   never `failed`: amq does not retry a failed cohort until new mail arrives,
   and an idle agent fires no hook, so failing would strand the mail.
5. Record the outcome in `<state>/inject/<handle>.jsonl`; on `accepted`, record
   the announced ids in the ledger. Beside `progress`, `code`, and `note` a line
   may hold `why` (which `agent_state_unknown` it was), `basis` (what an
   accepted doorbell was accepted on: `turn_ledger`, `status_edge`,
   `box_emptied`, `nothing_unread`), and `seen` (what the attempt saw). They
   explain the outcome to a stuck alert and decide nothing; a line without
   them reads as before.

A doorbell deferred again and again is the one delivery failure that is
otherwise silent: mail waits durably, the sender waits for a reply, and
nothing reports that, say, an agent update changed its input box so every
attempt ends `box_not_found`. `agent list` therefore shows each agent's latest (`delivery.doorbell`)
outcome and how long the same outcome has repeated (`core.DoorbellSummary`), and
the agent guide tells a sender to read it before writing again. With no unread
mail it shows `-` unless the last doorbell was accepted: a deferral that mail
has since overtaken is history, not a stuck delivery. The log is cut
to its newest entries (at most 1000, half of 1 MB) once it passes 1 MB.

The doorbell is the adapter's single mail sentence (`core.MailSentence`), shared
with every hook notice and the start notice's unread tail, never amq's payload:
`AMQ: <n> unread from <senders>. Run <cmd> mail drain`, where
`<senders>` lists up to three provenance-classified sender tokens plus `+<k>`,
and `<cmd>` is bare `corex` when the waker's `PATH` resolves that name
to this binary, else the absolute binary path. The tokens name one axis, the
principal that caused the mail (`core.ClassifySender`, top rule first):
`operator` (a system `operator_relay`, or a system `notify` whose provenance
`source` is `operator`: a proposal by an Operator outside Rex, rung to a
personal agent), `epic` (a `notify` with `source: epic`: the Hub's ring for an
entry an Epic wrote), `external` (`source: external`: `hub notify` of an older
version), `corex`
(any other system mail, and a `notify` recorded with no `source`, as every one
before the field was), `reminder`, a canonical handle, `peer`, `unverified`.
The adapter writes `source` into the provenance it records when it posts
(`Outgoing.Source`); it is never read from a header, label, ref, or body, and
no gateway rule reads it.

The sentence stays on one row at 80 columns: it is the first of these forms
that is at most 76 bytes after quoting `<cmd>` (`core.DoorbellMax`; 76 cells
is the one-row box on claude and agy, 77 on codex): form 1 with three tokens,
then two, then one (`+<k>` counting the rest); `AMQ: <n> unread. Run <cmd>
mail drain`; the same without `Run`; `AMQ: Run <cmd> mail
drain`. Bare `corex` fits every form with up to three short tokens;
the Homebrew path `/opt/homebrew/opt/corex/bin/corex` fits one short token (73
bytes with `epic`) or the count (63). The injector checks `<cmd>` first: a byte
outside printable ASCII (`0x20..0x7E`) fails with `invalid_doorbell`, and a
command too long for even form 5 (over 56 bytes) fails with
`doorbell_too_wide`; neither types anything, and the mail stays unread for the
hooks, the fallback, which say form 1 whole however wide (`core.Doorbell`).
An idle agent fires no hook, so the failure is also surfaced as undelivered
mail at once (`core.Stuck`, watchdog rule 1). Every literal it types is the
exact string it compares on confirmation.

amq runs the injector through a wrapper, `<state>/bin/inject`, which execs the
adapter binary and is rewritten whenever the binary's path changes. amq refuses
an `--inject-via` under a group- or world-writable directory, and Homebrew's
Cellar is group-writable: switching a real install to Homebrew left every
revived waker unstartable until this wrapper existed (executed). The wrapper's
path also stays put when the binary moves, so a `brew upgrade` or a switch from
`go install` replaces no waker.

The rex binary is resolved at run time (`$COREX_REX`, then `PATH`, then the
newest `~/Library/Application Support/com.superlogical.rex/RexServer/Versions/*/…/rex`)
because Rex installs it under a versioned path; it is never part of the waker's
saved target. Neither is the server endpoint: it is the lease's, because the
waker's environment is not guaranteed to carry `REX_SERVER`, and a lease can
move.

`amq wake` is started with `--inject-timeout 20s` (`amq.InjectTimeout`). amq
kills an injector still running then and holds its cohort as failed, even
after a progress line, so the injector reports within `app.InjectBudget`
(19 s from its start), leaving 1 s for the process around it. The waker says
its timeout in `COREX_INJECT_TIMEOUT`, which amq hands to the injector, since
a waker outlives an upgrade of corex: one that says none was started with
10 s, or was repaired by amq, and its injector ends within 9 s. Each step has
a deadline counted back from that end, so a slow step gives up its own share
and pushes nothing later: the unsupervised stuck check (1 s), logging the
attempt (1 s, the ledger lock waited for no longer), `app.ConfirmBudget`
(4 s) to confirm and clean up, and observing before the write gets the rest
(12 s, or 2 s under a waker with 10 s); an observation that runs out of it
defers, and amq rings again, after 5 s at first and up to 2 min later. It asks
Rex about seven questions, each a process: 2 s did for them on an idle Mac,
and on one with a load of 100 a hundred doorbells were put off within two
hours, some for minutes (2026-12-28, **reproduced**). A Rex
call outlives its context by at most `rex.CancelGrace` (0.5 s, waiting for
output a wrapper's child may hold), and every step that ends in one keeps
that grace inside its share. The watchdog's handoff of a pane it found ready
takes this budget of its own, not what is left of its tick.

## 6. Lifecycle

All entry points are agent hooks, installed as
`'<abs>/corex' hook <event> --agent <kind> 2>/dev/null || true`
with a timeout (both harnesses run hook commands through a shell). Outside Rex
(`REX_BLOCK` unset) every hook exits 0 silently. Hook failures are appended to
`<state>/logs/hooks.log`, since stderr is discarded. A `SessionStart` that fails
for a missing prerequisite (no amq, an amq lacking `init --add` and thus
failing with `ErrAmqTooOld` naming `MinVersion` 0.202.0, no rex, or a Rex
server that does not answer, refusing or not answering adoption's first
question within the hook's budget) also tells the agent, as its context
notice, that it was not adopted and what the user installs or starts; that
hook exits 0 so the harness reads the reply (`app.PrerequisiteNotice`; numeric
version checks against `MinVersion` 0.202.0 run in `corex install status`). A
Codex internal worker (`transcript_path: null`, `app.Ignored`) is told
nothing, since it is never seated. Every other failure is log-only. A shared Codex daemon stays log-only too: its notice would reach
whichever thread fired the hook.

| Hook | Action | Installed timeout / adapter budget |
|---|---|---|
| `SessionStart` | Garbage-collect, adopt this block (handle, mailbox, identity and lease, waker, session-mates), print identity, unread count, session-mates, and the crew and role briefing as context | 5 s / 4.5 s |
| `UserPromptSubmit`, `PostToolUse` | Announce new ids from the ledger; `UserPromptSubmit` also delivers queued window notes. Filesystem only, no subprocess, unless the agent must be adopted first or has just sent mail (measured p50 6.8 ms, max 16.7 ms over 30 runs, before the outbox check) | 3 s / 2.5 s |
| `Stop` | Block once per section 3, then supervise the waker, for the pane agent's own hook alone: one `amq wake check` (about 60 ms), and `Ensure` when it is dead or runs an older binary; a lead's missing session watcher is started here too. A turn that ended in an error or a limit is never held: it is reported instead (below) | 3 s / 2.5 s (supervision bounded to 1.5 s) |
| `StopFailure` (Claude Code only) | Report the turn error (below), then supervise the waker | 3 s / 2.5 s |
| `SessionEnd` | Only from the process that holds the session's lease, and only while that lease still runs the conversation that ended: retire the handle's waker, release the lease at its epoch into `last_placement` with `depart_reason` `session_end`, drop the agent's undelivered window notes, queue "left" notes for its session-mates, and mail the Epic's lead if the session has one (a lead's own departure is kept in its Hub's inbox); nothing for a handle that holds no lease, as a retired peer or a pane refused as a duplicate does (Retiring a peer) | 3 s / 2.5 s (Codex clamps to 3 s) |

**Antigravity** has no `SessionEnd` hook. Its agents depart through collection.
Its `Stop` names the loop flag `continuationActive` (`stop_hook_active`
elsewhere): unread mail holds a turn's first stop, and the stop of a turn the
hook continued only when new mail came, so a turn cannot loop (before agy
1.5.28 the flag stayed `false`, and a turn held there would). A Stop the user cancelled, or one caused by an error or a loop
limit, is never overridden. agy fires `SessionStart` only for a new
conversation, so a conversation `/resume`d by a new agy process is first seen
by its next `PreInvocation`; the hook's own check of the record (section 4)
adopts it there. Its subagents run hooks from the parent's pane under their own
conversation ids, which the adapter ignores (section 4). Without it the record kept the exited
PID, the doorbell's binding check reported `agent_gone`, and the next collect
parked the live agent (observed 2026-11-04). Every agy hook prints a JSON object, `{}` when it
has nothing to say. Its peers start, and resume, with
`agy --dangerously-skip-permissions --mode auto -i "<brief>"`: agy otherwise
asks before each `amq` command, and outside auto mode it may stop in plan
mode for a review no delegated run gives (F17).

**Pi** has no command hooks. `install setup` installs a small JavaScript extension
(`~/.pi/agent/extensions/corex.js`, or under `PI_CODING_AGENT_DIR`)
that holds no policy: it runs `corex hook <event> --agent pi` with a
JSON payload (`session_id`, `agent_pid` = `process.pid`, `stop_hook_active`) and
reads `{"notice", "inbox"}` back. Events: `session-start` (adopt; returns the
inbox path), `user-prompt-submit` (`before_agent_start`: the notice rides
along as a message of the starting run; window notes are delivered here),
`mail` (the watcher saw mail: announce new ids), `settle`
(`agent_before_settle`: the Stop policy and supervision, with the extension's
per-run flag as `stop_hook_active`), and `session-end` (only when `session_shutdown.reason` is
`quit`; reload, new, resume, and fork keep the process and pane). Pi is the
only agent the extension wakes: adopting Pi starts no waker and retires any
waker left for its handle, so nothing is ever typed into it.
At session start existing mail is not marked announced; the watcher's first
scan delivers it with a turn of its own. The watcher is armed before that scan
and debounced. It polls the inbox directory twice a second (one `stat`):
`fs.watch` on macOS drops events, or brings them ten seconds late, while other
programs write many files. A rescan every 30 s asks the adapter without new
mail, for its reminders. Its peers start with `pi "<brief>"`.

**Turn errors.** A turn that ends in an error or a limit is reported by the
agent's own stop hook as it ends, from the harness's own reason and never from
wording: Claude Code `StopFailure`; Antigravity's `terminationReason`
(`MAX_INVOCATIONS`, `MAX_TOKEN_BUDGET_EXCEEDED`, and `MAX_FORCED_INVOCATIONS`
are `turn_limit`; `NO_TOOL_CALL`, `TERMINAL_STEP_TYPE`,
`TERMINAL_CUSTOM_HOOK`, and `INJECTED_RESPONSE` end normally; any other is
`turn_error`); Pi's settle
`outcome: error`; Codex a `Stop` whose rollout's last row is the turn's own
error, so a stream error it recovered from is not reported. A cancelled turn
(`USER_CANCELED`, Pi's `aborted`) reports nothing. Only the pane's own agent
reports (`recordFit`, as for announcing): a hook from a nested `claude -p` or
`agy -p`, or a shared Codex daemon's thread that cannot be adopted here says nothing in its
name. `core.ErrorRecipient` picks one recipient from stored records only (no
Rex call inside the hook budget): the agent that summoned it, its session's crew
lead in any tab, the earliest agent in its tab, the Epic's lead, and,
when one of those is itself flagged and the code is not `turn_limit`, a live
agent of another model family. With none, or when the send fails, the desktop
hears. A `turn_error` flags the agent (`store.TurnError` `At` / `By` at
`turn-error/<handle>.json`, keyed by handle and agent session, separate from the
watchdog's `store.HealthMark` so hooks need no lock) so it is passed over as a
recipient (and every skipped flagged owner's model family is excluded from the
cross-family fallback); its next `SessionStart`, `UserPromptSubmit`,
`PreInvocation`, or normal stop removes the flag, and it expires after 45
minutes. Codex runs Stop after a turn that wrote no row too, and its rollout
then still ends in the earlier turn's error: the Stop hook notes the error
row it told for the agent run (`codex-error/<handle>.json`, the hook's own
file, lock-free like `turn-error/`) by every field the rollout gives it (its
ordinal when it has one, its time, its turn, a digest of its text) and does
not tell that row again; the same words at another time are told.

**Lazy adoption.** `UserPromptSubmit`, `PostToolUse`, and `Stop` adopt the
agent first when its block has no live record, and add the identity notice to
their output (a `Stop` hook never blocks only to state the identity). This is
the common path for Codex: its hooks run only after the user approves them,
which usually happens after the session started, and in the e2e runs the
adapter's `SessionStart` did not adopt Codex at startup. It also covers an
adapter installed mid-session, and heals a record that collection parked by
mistake. An adoption does not collect: a resumed session whose old lease is
still held takes it over once its holder is provably gone (`holderGone`), and
collection belongs to the session watcher and `agent collect`.

A failed adoption is tried again by the next hook, whichever it is: there is
no back-off. One used to be needed because every adoption collected every
record and held the lifecycle lock across `rex` and `amq` calls, so agents
started together queued behind each other and a full roster rewrite under write
load (8-10 s, 2026-11-23, **reproduced**) was killed at the hook's timeout and
left every other pane's hook waiting for the lock. Adoption now asks Rex a
fixed number of questions with no lock held and takes the lock for local file
I/O only (below), so a retry costs one hook's adoption, not the host's.

**Waiting for a started peer.** `corex agent await <block>` polls every
250 ms and prints one JSON line: `adopted` with the handle once the adoption
finished, `trust_screen`
(a folder-trust, hooks, settings, or project MCP-server approval dialog on the block's screen), `blocked` (the program reports
it), `exited` (the block is gone), or `timeout` (30 s unless `--timeout`). It
names a block, not a window, so it also works for a peer placed in another tab.
A trust dialog belongs to its harness: the screen is judged by the profile of
the harness the caller launched there (`agent summon`, `consult`, `epic open`,
`council`, `revive`) or of the agent the block's record names, else by the one
whose app the block's OSC status names in its app or effective app (both, when
both are known, must name the same harness). `agent await` launches nothing,
so on a block no record or status identifies it reports no dialog: a pane that
only quotes the question (a shell printing it, a log, a diff) and stays open
with no other outcome waits on to `timeout`.
The decision is `core.StartupWatch`, one per wait. What the screen shows (a
trust dialog, a self-denying countdown), adoption, and exit decide on the look
that sees them; a blocked status with nothing on screen to back it is reported
only when the next look reports it again with the same kind (the empty kind
included), so it costs one more poll. Antigravity 1.5.25 reports blocked (auth)
for about 16 ms while a signed-in cold start signs in silently, the same payload
a signed-out start holds over its login menu, and one 250 ms look used to end
`epic open` as `partial_start` on it (2026-12-05, **reproduced**). A look that
is not blocked, or blocked with another kind, starts over, so a blocker whose
status flaps every look ends `timeout`, and a bare `agent await --timeout`
shorter than one poll reports any held status-only blocker as `timeout`.
`adopted` means the mailbox and the waker are ready, so mail is safe; the peer
may not have read its brief.

**Adopt** runs in three phases, so that the lifecycle lock, which every hook
on the host waits for, never covers a `rex`, `amq`, or `ps` call:

1. **Probe**, with no lock: `rex whoami`, one foreground read of the block (the
   agent's pid, and its directory), the hook's ancestry, `rex block inspect`,
   and, when the conversation's handle is held by another process, the
   `holderGone` verdict about that lease (its epoch, place, and process), or,
   for a background job, whether the block shows it. An agent in a session of
   no policy first waits until no Epic is being opened (`epic-opening.lock`,
   shared), since an Epic's agents start before its policy is recorded.
2. **Commit**, under the lifecycle lock, reading and writing local files
   only: read the records again and resolve the handle; a probe verdict about
   another lease than the one now held is stale, and the adoption probes
   again (at most three times). Then admission; the handle's name; the
   replaced agents' leases released as `replaced`; the identity (I1 refuses a
   session another handle of the kind holds); the lease on the block, with
   its session and window, at the next epoch and marked `adopting` (I3);
   the lead claim; the summon token consumed.
3. **Reconcile**, with no lifecycle lock: settle the replaced agents'
   departures; start the session watcher; under the handle's lock,
   `EnsureMailbox` (`amq init --add` for this handle only, skipped with no
   lock or `amq` run when the handle is registered and its mailbox exists, as
   it is for every agent the adapter launches; Pre-provisioning); the
   waker (`reconcileWaker`, below), which has to be started and not yet seen
   to hold its lock, and is waited for with half of the hook's time
   (`startWakerHeld`); then list the session's blocks to find
   the session-mates and queue join notes; the labels; the arrival gate,
   under the handle's lock (it reads, and may quarantine, every unread
   message, so it holds no lock every hook waits for; each quarantine, which
   cannot be undone, is decided again under the lifecycle lock by the
   placements as they are then, and the gate stops once its reader moved,
   leaving the rest unread for the next gate); and last, under the
   lifecycle lock again, the lease marked adopted. Both run only while the
   record is the one Commit wrote, placement included: a gate that fails
   leaves the lease adopting for the next hook, a superseded adoption
   reports `errSuperseded`, and one a session reconciliation moved meanwhile
   is adopted again from a new probe, so the result's session and window are
   always the record's. The crew and role briefing is read after that.

The waker is derived from the lease. `reconcileWaker` takes the handle's own
lock (`handles/<handle>.lock`), reads the lease, and leaves one live waker
(herdr's `check` → keep / start / repair / replace, until amq's repair says it
repaired it or `amq wake check` reports the expected target,
`inject <handle> <root>`, live) when the lease
is live and the agent is not in-process, and none otherwise. Every writer of
a lease reconciles after its write, so of an adoption and a departure that
race, the one that reconciles last leaves the waker matching the lease.

The locks are taken in one order: `epic-lifecycle.lock`, `epic-opening.lock`,
`handles/<handle>.lock` (or an injector's or a consumer's lock),
`lifecycle.lock`, then the ledger and pane locks. A holder of
the lifecycle lock never waits for a handle's lock or for amq, and the
arrival gate, whose quarantines take the lifecycle lock (with its caller's
deadline), runs before a hook takes its ledger lock. With the lock no longer held across Rex, what one operation
read can change before it acts, so each acts only on what it read:

- **Binding.** A lease is acted on (parked, marked adopted, labelled) only
  while it is still the binding it was read with (`sameBinding`): the same
  epoch, server, block, and process, and the same conversation, since a
  process keeps its epoch across `/clear`. A late `SessionEnd` of the old
  conversation therefore does not park the new one.
- **Placement.** Commit refuses a probe (`errStaleProbe`) when the block's
  live agent, or the incumbent it judged gone, is no longer the record the
  probe read, placement included (`samePlacement`: the binding, the Rex
  session and window, the fence). A hook that saw an older foreground does
  not evict the agent adopted there since, and a probe older than a session
  reconciliation's move does not write the older placement back.
- **Pane.** Every adapter label of a pane (an adoption's, `agent title`'s)
  is written under `panes/<block>.lock` from the record read under it,
  whatever the pane showed before, so the last writer shows the latest
  handle and task. A superseded Reconcile
  neither relabels the pane nor reports the agent adopted
  (`errSuperseded`), so its hook tells nobody anything.
- **Departure.** A park retires the waker and releases the lease under the
  handle's lock; a release that then cannot happen (the binding changed, or
  the lock could not be had) brings the waker back within a bound of its
  own. A departure is finished, under the handle's lock, only for the
  placement it read: epoch, start, and departure time, since a handle
  forgotten and named afresh starts its epochs over, and only while it is
  still unfinished, so a second collector of one snapshot tells nobody
  again. Retire and Epic close, replays included, finish any quiet
  departure of theirs left unfinished, and only once their guards passed:
  a close finishes the `epic_closed` departures of the Epic it was
  authorized for (server and session), a retire the `retired` departure of
  its target, never in a preview. Collection forgets an
  identity only if the record read under the lock is still past its
  reservation.
- **Epic records.** Once Rex created an Epic's session, its policy, crew,
  and grant are written within a bound of their own, even if the opener's
  context ended.

Evidence (executed): `lockwatch_test.go` fails any adoption, departure,
collection, supervision, `agent title`, or Epic open that calls Rex or amq
under the lifecycle lock (each failed before this change); the scheduled
tests in `lockfree_race_test.go` and `adopt_phases_test.go` run one
operation inside another at each point above, and each was seen failing
with its fence removed (the S1 review's mutation scripts). They cover the
interleavings named here, not every schedule. The probe reads the block's
foreground once for the hook's agent; judging an incumbent elsewhere
(`holderGone`) reads that incumbent's block.

**Transitions.** Adoption and departure each commit their state partway
through, and a hook can run out of time or die at any step. Each marks the
transition it is in the middle of, and whoever reads it next finishes it, so
what remains has an owner:

| State | Lease | Marked by | Finished by |
|---|---|---|---|
| Adopting, by a new process in the block of its own live lease too | held | `lease.adopting` | the next hook; for any agent of a watched session, also its watcher's next look (it brings the waker up); `Adopted()` is false |
| Adopted | held | | |
| Departing | released | `last_placement.unfinished` | the next collection |
| Departed | released | | |

An identity with neither a lease nor a `last_placement` is an adoption that
died between writing the identity and acquiring its lease: the handle was
never placed, and collection forgets it after 7 days.

An adoption finishes when the waker is live and the agent's window was told.
Until then a hook adopts again, and that attempt is an arrival: the agent gets
its identity and its mates their join note. It has a mailbox from the start, so
a retry that fails is logged and its mail is still announced. Repeating an
adoption of an agent already adopted tells nobody. A departure finishes when
the agent's waker is retired, its notes are dropped, and the Epic's lead, if
any, is mailed (a lead's own departure is kept in its Hub's inbox). Each retry has 1 s. "Left" notes are advice and go once.

**Roster retirement.** A roster rewrite that fsynced every listed mailbox
(`amq init --force` with the merged list, before 0.172.0's `--add`) is what
made a new mailbox take 8-10 s under write load once the roster had grown to
366 handles (2026-11-23, 313 of them closed Epics' and 4 retired peers'
against 15 live leases). `amq init --add` makes and fsyncs mailbox
directories only for the handles it is given, so that work no longer grows
with the roster (amq still reads the roster and rewrites the file when it
appends), and the adapter no longer asks for the whole roster to be
rewritten. A handle that will never be
resumed loses its mailbox: one departed `epic_closed`, and a peer retired as
finished whose pane closed. amq stays the single owner of its files: `amq
cleanup --mailbox <handle>` removes the mailbox (amq keeps one holding unread
mail, dead letters, or extension data, or held by a live wake, and says why;
`internal/amq/roster.go`). The handle's entry in `meta/config.json` stays:
`core.NameHandle` reuses the lowest free `<kind>-<NN>`, so the roster is
bounded by the peak number of names held at once (live agents, departed
ones reserved for a resume, launch reservations, and mailboxes holding
unread mail), and a handle with no identity is refused as a recipient
before `amq send` runs (`core.CanExchange`, `ReasonUnplaced`). Making the mailbox again (a resume,
or a reused name) repairs just that handle's. Each handle is checked and
removed under its own lock (`handles/<h>.lock`), one at a time, and its
identity is then forgotten under the lifecycle lock; every mailbox maker
(an adoption, and each launcher's pre-provisioning) holds the same handle
lock, so a conversation taken back meanwhile gets its mailbox made again
after the removal (executed in
`TestASweepRacingAResumeLeavesTheResumedAgentItsMailbox`). Lock order:
`handles/<h>`, then `lifecycle`; the registry lock is taken under a handle
lock and takes none. A handle stays
while it runs, while its departure is unfinished, while a launch reserves
it, while it may be resumed (any other departure: `ReserveFor`), and while
its mailbox holds mail. It leaves on its event (an Epic's close takes its
handles and forgets their identities; a retire takes the peer's handle and
keeps its record) and on a sweep (`SweepRoster`): `agent collect` from
outside Rex runs one and reports it as `roster` (`pruned`, `forgotten`,
`kept` with each reason), then runs bounded read/sent history cleanup
(`CleanupHistory`: `amq cleanup --history-older-than 720h --history-max-size
100MB --yes`, reported as `history`, preserving unread mail, DLQ, malformed
headers, extension data, open obligations, and armed follow-ups; `agent
collect` therefore declares `tier: destructive` with `--dry-run`). Each
session watcher runs `SweepRoster` at most every 10 minutes host-wide
(`roster-swept`, `roster-sweep.lock`), and under that same lock runs
`CleanupHistory` at most every 7 days (`ReserveFor`; `history-cleaned`, written only on
success so a failed pass retries on the next 10-minute roster tick without
adding a new flock domain). The sweep
reads mailboxes from `agents/`, not from `meta/config.json`: it takes the
mailboxes of adapter-named handles (`<kind>-<NN>`) that have no identity
left, such as those collection forgot after `ReserveFor`, and forgets a
retired peer's record once its Epic is closed. A handle whose mailbox is
gone is not looked at again (a second sweep runs no `amq cleanup` for it),
and other names are left alone. A new name likewise avoids every mailbox
directory under `agents/` that holds unread mail, listed in the roster or
not (`takenHandles`; amq makes a mailbox for mail sent to an unregistered
handle).

**Garbage collection** runs on `corex agent collect` (and `hub
notify`); a session watcher runs it only for its session, and it finishes
unfinished departures. It asks Rex with no lock held, and parks a record only
under the lifecycle lock and only if its lease is still the one it observed
(same epoch, place, and process). A lease whose block is gone or now runs
a different foreground process is released like a departure (waker retired,
the lease archived into `last_placement` with the binding check's code,
session-mates told it left); an identity whose agent departed more than 7 days
ago is forgotten (`ForgetIdentity`) with everything its occupant left: its
ledger, sent cursor, inject log, titles, task note, turn and turn-error mark,
the Codex error it was told, queued window notes, so the handle can be named afresh
and its next agent hears nothing of the last. The identity goes last, and only
once the rest is gone: a forget that fails part-way keeps it, and the next pass
resumes. The roster's forget is the same one. It runs under the handle's
ledger lock, and every write of an occupant's state (window notes, inject
history, announcements, titles and task note, turn and turn-error marks,
activity, the sent cursor it seeds) is made under that lock only while the
handle still holds the lease it was read with, acquired at the same time
(`writeOccupied`), so a write composed before its occupant was forgotten is
never left for the handle's next holder, even when the same process takes
the handle again. A server that
cannot be reached leaves its leases alone, since absence cannot be proven. The
departed identity itself is the reservation: while it exists its handle is
taken for new names, and its sessions get the handle back on resume. Past 7 days a
resumed session is named afresh, and peers that still address the old handle
find it missing from `agent list`. Mailboxes are kept; collection of old mailboxes is
out of scope for the first version.

The injector never retires its own waker. A waker whose agent is gone keeps
reporting `failed` until the next `SessionStart` collects it; the cost is one
idle process per departed agent until then.

**Waker supervision.** `amq wake` has no supervisor, and nothing in Rex
reports its death. Every `Stop` (the moment an agent starts depending on its
waker) checks it and brings back a dead one; an independent review killed a
waker, delivered mail to the idle agent, and saw nothing ring until this was
added (executed). A waker that dies mid-turn is revived at that turn's end; one
that dies while the agent sits idle is revived at its next turn or session
start, or by a `mail send` to it, which checks each recipient's waker after it
delivers, or by `agent collect` in its session. The session watcher does so for
the wakers no hook would bring back. All three share `bringBack`: each waker is
looked at with no lock held and has a turn of its own at being brought back, so
one that cannot start leaves the others theirs, and the watcher's look, whose
wakers have half of its 10 s together, its watchdog. `agent list` only reads and
repairs nothing. The repair is bounded: a waker that will not come up must not
stall the send or every tab's adoption.

A waker is judged by whether it lives, never by how fast it answers. `amq wake
check` asks the waker's loop and waits one second for it, and the loop answers
nothing while it runs the injector, which may take 20 s (`InjectTimeout`): the
check then says `degraded`, `live`, and `health.status` `unresponsive`
(measured with amq 0.299.0). A waker brought back while mail waits rings at
once, so this is its usual first state. A live waker of ours is therefore kept
whether or not its loop answered (`DecideWake`); taking it for a dead one
replaced it in mid-doorbell, which rang twice. A collect, which has the time,
looks at a silent waker until it answers, and reports one silent for longer
than a doorbell takes (22 s) as hung. It is not replaced: `amq wake retire`
waits for the same loop, and did not return for a stopped process in 70 s.

A waker that was started and still runs when its caller's time ends is slow,
not failed (`amq.ErrStarting`). An adoption goes on without it: a busy Mac took
longer than the hook's 4.5 s to start one, and the agent was then told neither
its handle nor its mail, and `agent await` and `epic open` reported
`not_adopted`, until its next prompt (reproduced end to end under load). One
that ends after the adoption is found as any dead waker is: at the agent's next
`Stop`, by a collect, by a `mail send` to it, or by its session's watcher. An
agent at rest ends no turn, so each look of the watcher ends with the waker of
one such agent, the one looked at longest ago, and no agent's more than once a
minute (`watchRestEvery`). One at a look, for a waker takes a while to start and
the same look runs the watchdog. An agent that leaves while its waker still starts
finds none to retire, for a starting waker holds no lock; the next collection of
its record sees the lock (`amq.HoldsWakeLock`, one file) and retires the waker
(`retireLateWaker`).

A turn that ran out of time does not say that a waker failed. The 1.5 s is how
long the agent's own hook may be kept waiting for the handle's lock, so a
collect ends the turn, lets the others have theirs, and looks again, up to
three turns. A waker whose process ended as it started, or that amq refuses,
is told at once, with its log. A stale waker that amq will not repair (one
killed before it saved what a repair needs) is retired and started afresh.

Global collection does not check wakers: it runs inside every adoption's hook
budget. The hook timeouts and the adapter's budgets come
from one table (`install.hookTimeouts`).

**The injector depends on no environment.** A dead waker revived with
`amq wake repair` runs the injector in amq's own environment, which carries
neither `COREX_HOME` nor anything else the adapter set; the first
end-to-end run of supervision failed `not_adopted` for that reason (executed).
The injector therefore derives the state directory from the root amq passes it
(`store.PathsForRoot`). After a `failed` outcome amq holds that waker's next
attempts for roughly 30–50 s (measured), so a spurious `failed` costs a
delivery delay, not mail. `amq wake repair` does not carry `--no-self-upgrade`
over, so a repaired waker may self-upgrade its amq image.

**Rex restarts: reopen and rebuild.** The adapter does not watch for a Rex
restart. The agents' processes die with the server, and a conversation
started again in a pane, by the user or by a tool such as `rex-durable`, is
found at its first hook by `(kind, session id)`. Its old lease's holder is
provably gone (its process exited, and the server's instance id changed), so
the new process takes the handle at the next epoch, and its adoption starts a
waker that rings for the mail kept unread. What carries over depends on what
Rex kept:

- **Reopen**, a normal restart (`rex-durable`'s `mode=reopen` types the
  agent's command into its old pane): sessions and blocks keep their ids. The
  handle comes back in the same session and block, its unread mail is kept and
  announced, and its Epic carries on untouched: `sessions/<session_id>/`
  (lifecycle, view, crew, policy, hand-back) and the Epic's Hub link are keyed
  by session id. Executed on a private Rex server in
  `internal/e2e/restart_test.go` (`TestRexRestartKeepsTheHandleMailAndEpic`).
- **Rebuild**, a server that starts empty (`--restore=false`, or after `rex
  server stop --discard` dropped its saved sessions) with sessions created
  again (`rex-durable`'s `mode=rebuild`): every session and block id is new.
  The conversation still takes its handle and role back at the next epoch,
  but its fence moves to the new session with the next generation, so mail
  sent to it in the old session is fenced from it, and nothing under
  `sessions/<old session>/` is attached to the new session: the Epic's
  lifecycle, view, crew, policy, and links stay with the old id. The adapter
  does not merge sessions. The handle, lease, and fence are executed with
  `--restore=false` (`TestRexRebuildTakesTheHandleOverBehindANewFence`); the
  Epic boundary follows from that state being keyed by session id (traced,
  `internal/store/session.go`); `--discard` itself was not run.

## 7. Installation

`corex install setup|status|remove [--agent claude|codex|agy|pi] [--force] [--dry-run]`,
modeled on `rex skill`. `install setup` and `install remove` are the Operator's
(`cli.GuardOperator`; anyone else gets `guard_denied`, exit 6); `install status`
reads only.

- **Runtime checks**: `install status` adds `checks`, one row each for `rex`
  (`rex.ResolveBin`, then `rex whoami`), `amq` (`amq.ResolveBin`, then
  `amq --no-update-check --version` against `MinVersion` 0.202.0, the first
  release with `amq send --notify`, and `TestedVersion` 0.280.0, warning
  without failing when strictly newer than `TestedVersion`), `state` (the state
  directory's `state-version.json`: `current`, absent, unstamped, older,
  newer, or undecodable), and `trust` (the book's place, that it decodes, a legacy
  book that waits to move or cannot be judged, and a book that removing
  the state directory would remove), each `ok`, `warn`, or
  `fail` with a `fix`. Each probe has 2 s, after which status reports it as
  not answering and stops waiting for it, even if the subprocess lingers.
  `install setup` runs none of them. It also names a pre-rename
  `rex-amq-adapter` config or state directory still on disk, which nothing
  reads.
- **State stamp and migration**: `install setup` migrates the state
  directory in place (`store.Paths.MigrateState`) to `state-version.json`
  `{"version": N}`, N `store.StateVersion`: a directory without a stamp is
  version 1, stamped whatever it already holds; each registered step
  (`stateMigrations`, one per version) brings version K to K+1, is
  idempotent, never touches the AMQ root, and moves the stamp once it
  returns, so a setup cut short resumes from the last version reached. A
  later version's stamp, an undecodable one, or a version no step leads on
  from is refused and left as it is. Raise N when a change makes earlier
  state unreadable, and register its step in the same change. The stamp also
  records `hooks`, by harness kind, the digest (`install.HookDigest`: each
  hook's event, command, and timeout, Pi's extension source, without the
  binary's path) of the hook set setup made current; a stamp without it
  decodes as before. Every write of the stamp (migration, hook record) holds
  `state-version.lock`, so two setups never lose each other's record; a
  read takes no lock. Setup refuses a later or undecodable stamp (exit 5,
  `failed_precondition`, `state_newer` or `state_stamp_undecodable`) before
  it writes anything: no hook, skill, or trust book changes, since an older
  binary's hooks would downgrade a later one's. `install status`'s
  `state` check warns on an unstamped
  or earlier stamp and fails on a later or undecodable one. Nothing else
  writes it.
- **Hook version guard**: SessionStart compares the stamp's recorded digest
  for its harness with `install.HookDigest` of the running binary and, when
  they differ or none is recorded (no stamp, or one an earlier setup wrote
  without hook versions: the hooks are unverified), adds a line asking for
  `corex install setup` to the start notice's inline tail, ahead of a
  lead's Goal and Grant lines, and to `logs/hooks.log`; the hook still
  adopts and exits 0. A later corex's or an undecodable stamp says nothing
  here (`install status` fails on it).
- **Waker sweep**: after the migration `install setup` runs
  `app.Env.SweepWakers`: for each mailbox directory under the AMQ root, under
  the handle's lock, the waker follows the lease exactly as a hook's
  reconcile does (`followLease`): kept when current, started, repaired, or
  replaced (an older amq image, another injector) for a live lease, retired
  otherwise. It reports kept, replaced, retired, and failed handles as a
  setup note; mail and mailboxes are never touched, and no process is
  signalled except through `amq wake`.
- **Folder-trust book**: it lives in the config directory, which an upgrade
  keeps. `install setup`, and every write of the book before it changes
  anything, retires a `trust.json` an earlier version left in the state
  directory under the book's lock: copied to the config directory when no
  book is there yet, then deleted once a book that decodes stands there. It
  is kept, and the write fails, when either book is no book (it does not
  decode, or is not a JSON object, such as `null`) or the legacy one cannot
  be looked up (a permission error is not taken for none). A state
  directory that is the config directory holds one book, and nothing is
  retired; a config book that is a link to the legacy one (hard or
  symbolic) is first rewritten as a file of its own. A dry run, setup's
  included, judges both books as the move does. No read for
  trust consults the state directory's copy, so a grant or root removed
  later cannot come back from it; a dry run (`trust root add|remove
  --dry-run`) previews the book the write would start from, the waiting
  legacy book included, and writes nothing. The state directory's old
  `trust.lock` is left in place: unlinking a lock file another process may
  hold fences nothing.

- **Skill**: a stub `SKILL.md` in `~/.claude/skills/corex` and
  `~/.agents/skills/corex`: frontmatter, the guide's topic index
  (generated from each topic's frontmatter, at most 1.5 KiB), and "Run
  `<bin> skill show <topic> --text`". The guide is 10 topics embedded in the
  binary (`internal/guide/topics/NN-<topic>.md`, frontmatter `topic` and
  `summary`, each at most 8 KiB): `identity`, `task-label`, `mail`, `peers`,
  `crews`, `review`, `epics`, `summon`, `rex`, `rules`. `skill list` returns
  the index, `skill show <topic> --text` one topic, and `skill show` with no
  topic the index; an unknown topic exits 4 (`not_found`, `details.kind=topic`,
  `details.topics`, `next_action: corex skill list`). Topic bodies
  always come from the running binary, and `install status` reports the stub
  `outdated` when it differs from what that binary generates (after a `brew
  upgrade`, say).
- **Pi**: the extension file carries a marker line like the skill stub, so a
  same-named extension without it is foreign: kept by setup (unless `--force`)
  and by remove. Pi reads `~/.agents/skills`, which it shares with Codex; the
  skill is installed once for both.
- **Antigravity**: the adapter owns the hook group named `corex` in
  `~/.gemini/config/hooks.json`; setup replaces that group in place or appends
  it, removal deletes it, and no other group is touched. The skill stub goes to
  `~/.gemini/config/skills/corex`. Its window title command is the
  `"title"` block of `~/.gemini/antigravity-cli/settings.json`: ours when its
  command is, updated in place keeping the `enabled` agy writes for `/title
  off`; someone else's title command is foreign and kept unless `--force`.
- **Hooks**: appended to `~/.claude/settings.json` and `~/.codex/hooks.json`.
  Existing hooks and keys are preserved. Entries are identified by their
  command string. New entries go at the end of each event's array: Codex trusts
  hooks by `<file>:<event>:<group index>:<hook index>` plus content hash in
  `~/.codex/config.toml`, so inserting earlier would invalidate the trust of
  every hook after it (executed).
- **Status vocabulary**: `current`, `outdated`, `missing`, `foreign`, `legacy`.
  A foreign skill of the same name is reported as a conflict and kept unless
  `--force`. `legacy` marks pre-rename adapter artifacts (skill stubs, Pi
  extensions, hooks, or Antigravity pane-title entries) still present on disk;
  a hook file carrying both `corex` and pre-rename entries reports `outdated`
  with a legacy note, and `corex install setup` cleans them in place (never
  touching foreign user files, non-empty directories' extra files, or symlinks).
  `install remove` deletes only what `corex install setup` installed.
- Codex requires approving new hooks in `/hooks`; setup prints this.
- **Supervisors**: the `supervisor` item turns off what runs sessions in a
  shared process another terminal started (section 4): `"disableAgentView":
  true` in Claude Code's `settings.json`, and `daemon_auto_start = false` under
  `[features]` in Codex's `config.toml`. The Codex state is read by parsing the
  file (go-toml, which rejects a table defined twice as Codex does; BurntSushi
  accepts it), so inline tables, dotted and quoted keys, and multi-line strings
  read as Codex reads them. The edit is by lines, keeping comments and order:
  the first of rewrite the value, insert after a `[features]` header, append a
  `[features]` table, or insert `features.daemon_auto_start` at the top whose
  result parses to the same document with only that key set (executed: each
  result loads in Codex 0.166.0, `codex features list`). When none does, as for
  an inline `features = {…}`, the item is a `conflict` whose note asks for the
  edit by hand. It is `current` when off (for Claude also through managed
  settings or `CLAUDE_CODE_DISABLE_AGENT_VIEW` in an `env`), `missing` when
  unset, and `foreign` when the user set it on, which setup keeps unless
  `--force`. `install remove` keeps it: setup cannot tell whether the user
  wanted it off anyway, and turning a supervisor back on would bring the
  misplaced sessions back. A running Codex daemon is not stopped.
- **Native task-list tools**: the `tasks` item enables each harness's native
  task-list tools where current models gate them off (`"CLAUDE_CODE_ENABLE_TODO_TOOLS":
  "1"` under `"env"` in Claude Code's `settings.json`, and `enabled = true`
  under `[tools.update_plan]` in Codex's `config.toml`), using the same
  order-preserving JSON merge and go-toml-checked line edits, `--force`
  handling, and `install remove` retention (`kept`) as `supervisor`.
- The agent guide carries every Rex command it uses (opening a peer in a pane,
  tab, or session; reading a peer's screen and status). It does not depend on
  Rex's own skill, so an agent needs one skill lookup, not two.
- **Upgrading from the record model.** There is no migration and no
  compatibility path: identities and leases replace the earlier per-handle
  record files, and the waker target names only the handle and root. Whoever
  upgrades stops the adapter's running `amq wake` processes and deletes the
  state directory (`~/.local/state/corex`, or
  `COREX_HOME`) before the new binary runs, then runs `install setup`; the
  adapter itself never deletes it (only the legacy `trust.json` in it, once
  moved). A state directory that still holds `trust.json` is deleted only
  after the new binary's `install setup` moved it and `install status`
  reports `trust` ok. The shared AMQ root lives there, so mail still unread at the
  upgrade goes with it. Each live agent is adopted afresh at its next hook,
  into `identities/` and `leases/`, under a handle named afresh. Should an old
  waker keep running over a state directory that was not wiped, it calls the
  injector with the earlier five arguments and gets `failed`, so it never
  types into a pane.

## 8. Paths

Overridable with `COREX_HOME` (tests use a temporary directory).

```
~/.local/state/corex/
├── amq-root/                 shared AMQ root (agents/, meta/config.json)
│   └── extensions/corex/   the gateway's state, which amq cleanup leaves alone
│       ├── links/hub_<sha256(hub_key)[:16]>__<epic>.json  a Hub linked with an Epic
│       ├── links/<personal>__<epic>.json   the same keyed by a Personal session (a link with no Hub)
│       ├── provenance/<msg_id>.json        sender and recipients (session, generation) at sending, op, system
│       ├── provenance/pending/<token>.json the same before amq returned the id (includes send-time content_sha256)
│       ├── provenance/pending/<token>.id   write-once message id bound to that pending token (removed on commit)
│       ├── quarantine/<handle>/<msg_id>.md (+ .json reason)  mail the gateway took out of an inbox
│       ├── notifications/<sha256(event id)>.json  the doorbell an older version's hub notify sent for an event; only read
│       ├── notifications.lock      held while an entry of a Hub's inbox is rung or shown
│       ├── hub-ring/<sha256(hub_key)[:16]>/meta.json  the Hub's ring store: cutoff, settled_through
│       ├── hub-ring/<sha256(hub_key)[:16]>/waiting.json  the settled entries nobody heard yet, which each sweep takes up again
│       ├── hub-ring/<sha256(hub_key)[:16]>/rings/<sha256(seq, dedupe_key)>.json  one inbox entry's ring: its pinned sends, when it was shown on the desktop (shown_at), or why it is suppressed
│       ├── desks/<sha256(hub dir)[:24]>/<sha256(project)[:24]>/appointment.json  the user's word that the project has a Coordinator, or had one
│       ├── desks/<sha256(hub dir)[:24]>/<sha256(project)[:24]>/opening.json  the last Coordinator opened there, or why none was
│       ├── desks/<sha256(hub dir)[:24]>/requests/<seq>.json  who took over the result of the task <seq> (hub take --request)
│       ├── desks/<sha256(hub dir)[:24]>/keeper.lock, keeper-next.lock, keeper-wake  held by the Hub's project keeper, by the one that waits for it, and the word of the last one that waited
│       ├── sessions/<session_id>/view.json  the session's view, written whole by its watcher, with the lead's narrative and progress (epic progress)
│       ├── sessions/<session_id>/crew.json  the crew the session works as (agent join CREW, epic open --crew)
│       ├── sessions/<session_id>/policy.json the session's policy: Hub or Epic, lead_role and lead_handle, external writes (epic open)
│       ├── hubs/<sha256(hub dir)[:24]>/seats/<endpoint_id>.json  a Hub's registered endpoints: state, generation, the bound process (endpoint)
│       ├── sessions/<session_id>/hand-back.json the lead's latest hand-back, whole, with seq and digest (epic handback)
│       ├── sessions/<session_id>/artifacts/<seq>/<rel>  a hand-back's artifacts, byte for byte, read-only (epic handback --artifact)
│       ├── sessions/<session_id>/artifacts/<seq>/manifest.json  that revision's names, sha256, and bytes
│       ├── sessions/<session_id>/materialized.json  what epic materialize last wrote, to tell a local change
│       ├── sessions/<session_id>/lifecycle.json the Epic's lifecycle: partial_start, opened, hand_back, closed
│       ├── sessions/<session_id>/origin.json what opened the Epic, when a client program did (`opened_by`)
│       ├── sessions/<session_id>/stopped.json the Operator's stop of the Epic, until its lead is written to again
│       ├── sessions/<session_id>/revive.json the launches epic revive started that were not yet adopted, by handle
│       ├── sessions/<session_id>/goal.md     a goal contract piped in with epic open --goal - (0444, written once)
│       ├── sessions/<session_id>/grant.json  the Epic's notarized grant: asked, relayed_by, relayed_at, contract, contract_sha256 (0444, written once)
│       ├── sessions/<session_id>/grant.md    the same grant for agents to read, the user's words quoted verbatim (0444)
│       ├── sessions/<session_id>/grants/r<K>.{json,md,goal.md}  revision K >= 2 of the grant: its record (the commit point), the same for agents, its contract snapshot (0444, written once)
│       ├── sessions/<session_id>/amendments/<sha256(hub dir)>/am-N.{json,goal.md,outcome.json}  one proposal, its --goal snapshot, and what became of it (0444, written once)
│       ├── sessions/<session_id>/closing.json  the close fence: written before a close kills the session; no amendment commits after it
│       ├── acp/sessions/<id>.json  a session of corex acp: cwd, Epic, prompts and their idempotency keys (+ .lock, .delivery.lock)
│       ├── acp/hub/                the Hub directory of corex acp's Epics where the user has no Hub
│       ├── epic-ops/<open|close|revive>-<sha256(op_id)>.json  one epic open, close, or revive --op-id request and how far it got
│       └── epic-slots/<op-…|anon-…>.json  one Epic worktree: git-slot's slot, path, and lease, and how far its release got
├── bin/inject                the wrapper amq wake runs as --inject-via
├── identities/<handle>.json  who each handle is: kind, role, sessions, cwd, fence, last placement
├── leases/<handle>.json      where a running handle's agent runs: block, incarnation, epoch (removed on departure)
├── turn/<handle>.json        incarnation-fenced hook turn ledger (seq, working|idle, at, incarnation, session_id; writer-only flock `turn/.<handle>.lock`, lock-free atomic reads)
├── turn-error/<handle>.json  the agent's last turn error, which passes it over as a recipient
├── ledger/<handle>.json      announced message ids
├── ledger/<handle>.sent      the last sent message checked for a departed recipient
├── inject/<handle>.jsonl     injector outcomes
├── inject/.<block>.lock      the injector's lock for a block, which the watchdog also takes before it acts on the pane
├── logs/<handle>.log         amq wake stdout/stderr
├── logs/watch-<session>.log  a session watcher's stdout/stderr
├── logs/hooks.log            hook failures
├── logs/summon.log           summon launches and self-attested grants
├── logs/revive.log           one JSON line per epic revive: who, the user's --asked words, each agent's action
├── revive/<token>.sh         a one-shot launcher epic revive types into a restored shell; it removes itself
├── logs/trust.log            every folder-trust grant (trust grant, a trust root's first need)
├── state-version.json        the layout version install setup migrated to, and its hook digests ({"version": N, "hooks": {...}})
├── logs/crash-<time>.txt     a redacted dump of a crash
├── cache/blobs/<sha256>.txt  a message body past a read's cap, in full (0600)
├── window/<handle>           window notes (joins, departures) queued for the next prompt
├── tabs/<window>.json        the tab ledger: who names each tab (auto, manual) and its last label
├── title/<handle>            the title last given each session's harness (Claude Code, Pi)
├── task-asked/<handle>       the last Claude Code or Pi session asked for a task at its first prompt
├── summons/<token>.json      pending summon launches reserving a place in the session's cap
├── reservations/<token>.json handles launchers named for agents not yet adopted (COREX_RESERVATION)
├── pending/<block>           a doorbell written and not yet known to be submitted
├── handles/<handle>.lock     serialises the handle's waker and departure finishing against its lease (reconcileWaker)
├── panes/<block>.lock        serialises the adapter's labels of a block (a superseded adoption does not relabel)
├── watch/<server|session>.lock  held by a session's watcher
├── watchdog/<block>.json     the watchdog's recovery episode for a block
├── watchdog/<block>.health.json  findings already told, the blocked episode, the last turn error
├── logs/watchdog.log         one JSON line per watchdog step
├── logs/blocked.log          one line per episode of an agent waiting on the user
├── epic-lifecycle.lock       serialises Epic opens, closes, and hand-backs (taken before lifecycle.lock)
├── roster-swept              when a session watcher last swept the amq roster (roster-sweep.lock: one sweep at a time)
├── epic-opening.lock         held while an Epic's session is created and its policy recorded; a policy-less adoption waits on it
└── lifecycle.lock            serialises the writers of identities, leases, and policies; held for local file I/O only

$XDG_CONFIG_HOME/corex/   (~/.config/corex when unset)
├── config.toml               hub_dirs: the Hub directories (hub add, hub remove)
├── crews/                    the user's crews, roles/, and routing.toml, over the built-in ones
├── trust.json                the user's folder-trust grants and declared roots
└── trust.lock                serialises writes of trust.json and of the harness trust stores
```

### Gateway

One AMQ root holds every Epic (a Rex session) and every Personal agent
(`core.CanExchange`). Members of one
Epic mail each other; Epics never do. Two placed `personal` agents of one
Hub (the same Rex session, or sessions
whose policy is the same Hub, `Endpoint.Hub`, which is empty while a move has
published the handle's fence but not yet its lease) mail each other: an ordinary verified send or reply
only (`personal_peer_same_hub`). Any other mail to or from a personal agent
but a consultant's (Hub consults, below), an Epic member's included, is refused
(`personal_reaches_only_its_hubs_personal_agents`), as is a personal agent
of another Hub or, across sessions, of none. The Hub's inbox keeps none of
it. Nothing else crosses sessions, except the adapter's own mail in its
recipient's name: the Hub's ring to a personal agent and the
Operator's relay to an Epic's lead (both below). A link (`epic link`,
`core.Link`) lets the Operator of its Hub read the Epic and write to its
lead. The lead is
`Endpoint.Lead`, which the app layer marks with `sessionLead` (Epic leads,
section 4). A handle the adapter never adopted (the
user, a script) still reaches ordinary members, never a Personal
agent. A member's send refused for `personal_reaches_only_its_hubs_personal_agents`
names the path that does reach the personal agent: an Epic lead's
`corex epic handback @<file>`, which the Hub's inbox keeps and
rings the personal agent for. A move of a handle to another session starts a generation
(`Record.Generation`), and mail addressed to an earlier one is fenced.

The adapter applies the policy where it sends (`agent summon`, notices, and the
managed `mail send`/`mail reply`), where mail arrives (the injector, the session-start
and announce hooks, before a Pi extension is handed the inbox: refused mail
moves to the quarantine, unread and with no receipt), and on the managed
`mail read`, `mail drain`, `mail thread`, `mail trace`, `mail dlq read`, and `mail list`. For a placed agent
the arrival gate fails closed: a file whose header cannot be read is
quarantined (headers are read whole, as amq reads them). A managed `mail drain`
reads by exact id only the mail its own gate admitted, one drain per agent at
a time (`LockConsume` + `admit`); with `--for-turn`, it sorts that admitted
batch `urgent` -> other `wake`-eligible (full bodies, capped by
`--max-body-bytes`) -> `passive` (<=160-char sanitized digest +
`corex mail read <id>` pointer) before applying `--limit`,
reports admitted `remaining` counts (`urgent`, `eligible`, `passive`), and
preserves any decoded `--for-turn` batch (even with zero committed items so
`remaining` counts are never lost) or non-empty committed legacy batch (with
`meta.complete=false` and body caps) if a read fails, without invoking raw
`amq drain --for-turn`.
Passive-only unread mail does not block Stop/Settle hooks, start an idle Pi
turn, or trigger doorbell injection. Managed mail that names no `--notify` wakes its reader, a
status included (`sendNotify`, `replyNotify`), except for a non-urgent status
that answers a status, so that two agents that thank each other come to rest,
and for a non-urgent reply with `--labels done` that answers no request
(`question`, `review_request`, `todo`): those are passive. The adapter passes
amq the `--notify` it chose, and `--dry-run` reports it as `notify`.
A reply goes to the sender of the message it answers, or to the recipients of
one the caller sent (`answerable`, which the send and its `--dry-run` share).
The Operator's relay (`operator hub:<seq>`), known by its provenance, comes in
its reader's own name and has the Hub's inbox at its other end: the lead's reply
is kept there (`answerHub`; subject `lead_answer`, section 8, The Hub's inbox),
and no mail is sent. Any other mail the adapter sent in its reader's own name (a
ring, `notify hub:<seq>`, or the notice of an approved amendment) has no other end, and a reply to it would land with its
own author: it is refused (`permission_denied` / `mail_from_corex`) with the
command that reaches the other side, `hub reply <seq>`. So is a reminder that `--follow-up` or
`--news-within` armed, with `mail reply <the message it is about>`, which
reaches the agent whose answer is awaited (`remindsOf`): amq writes it itself, so
it carries no token of the adapter's, as mail an agent sends itself does.
Managed `mail send` and `mail reply` forward `--notify`,
`--follow-up`, `--news-within`, and `--reminder-notify`, enforce AMQ's
single-recipient constraint for reminders before sending and in `--dry-run`,
refuse reminders for consultants (`consultant_reaches_only_its_hubs_personal_agents`)
and wakerless in-process harnesses such as Pi (`failed_precondition` /
`wakerless_harness`), record armed timer intent and `sender_pid` in
`provenance/pending/<token>.json` before `AMQ.Post`, and commit authoritative
`provenance/<notice_id>.json` before deleting `pending/<token>.json`. While a
live parent `Env.post` is still in flight (within a bounded grace window),
`admit` leaves unverified reminder-shaped candidates unread and unexposed
without prematurely quarantining them — never minting provenance for an
arbitrary ID (and `Inject` returns retryable `Deferred/reminder_settling`
before writing or accepting whenever any held waking reminder is settling —
including in a mixed cohort with other admitted waking mail — so
`amq wake --retry-until injected` retains the whole cohort until settlement);
once `Env.post` settles (or exits/expires), only the exact
AMQ-issued `notice_id` authenticates while any forged self-mail fails closed
into `unverified_sender` quarantine and moved placements stay fenced. A managed
`mail trace` (including `--follow`) shows only evidence about messages the
caller may read, in this root, for authorized parties and readable replies
(`traceScope.filterFollow` builds recipient rows strictly from local-root hits
and identical normalized local-miss rows so sibling session or peer roots never
alter output, drops reply details sourced from foreign or unauthorized
destinations, derives `follow.status` and `follow.scope` strictly from kept
local recipients, and resets `reply.status` to `"none"` whenever no visible
reply remains). All
adapter `amq` subprocesses strip inherited `AM_ROOT`, `AM_ME`, `AM_SESSION`,
`AM_BASE_ROOT`, `AM_ROOT_ID`, and `AM_BASE_ROOT_ID` (`amqEnv`), and
`ParseWakeCheck` treats both `image.status == "outdated"` and `"different"` as
outdated so wakers hot-replace across `amq` upgrades. What an agent sent from a
placement it has left is fenced from it too. Each send records its provenance
under a token in the message's context before amq delivers it, storing a
send-time content digest (`content_sha256` over trimmed subject, trimmed thread,
and canonical body) in `provenance/pending/<token>.json` and binding that
pending record write-once to at most one concrete message id
(`provenance/pending/<token>.id` via compare-and-set hardlink): `Env.post` binds
`sent.ID` as soon as amq returns it (and requires the send-time content digest
to match on post-failure `outbox/sent` recovery) before committing
`provenance/<msg_id>.json` and removing `pending/<token>.json` then
`pending/<token>.id`. Every pending lookup checks committed provenance first
(reading no message body on committed mail), enforces the send-time content
digest before matching or claiming a pending record, and leaves read-only paths
(`exposed`, `sentHere`, `view`, `trace`, `pendingReminderInFlight`)
non-claiming (`claim=false`) so only arrival-gate admission (`admit`) and
`Env.post` ever create `pending/<token>.id`. A forged copy carrying a copied
in-flight token and a distinct message id fails pending lookup and is judged
unverified during the pending window, after a `CommitProvenance` failure, or
when amq fails without returning an id (even if a rogue `amq send --me` writes
into the sender's `outbox/sent` or plants a distinct-content file sorting
first); when delivery cannot be ruled out, the pending record stays and still
vouches for the legitimate delivered message (a same-content copy cannot be
judged before the genuine message while unbound because raw-`amq` timestamp IDs
sort after it, and planting an earlier filename requires direct filesystem
write access outside the gateway threat model; once bound, even a byte-identical
replay under a distinct id is rejected). Mail sent with `amq` directly has no provenance and is
judged by its sender's record now, as unverified (`Operation.Unverified`): it
never reaches a Personal agent (`unverified_sender`), whichever
handle its header names, so `amq send --me <personal> --to <personal>` is not
the Personal agent's own mail. Ordinary members still take it as before
(`sender_outside_rex`, `self`, `same_epic`).

The Operator's words reach an Epic's lead as the adapter's relay (`hub send`,
`hub reply`, below; `app.Env.SendToLead`): a system message in the lead's own
name, `op: operator_relay` (`core.OpOperatorRelay`), whose provenance names
the Hub it was sent for (`Operation.Hub`) and the directive's request id
(`ControlRequestID`, `hub:<seq>`). The gateway admits exactly that
(`corex_operator_relay`): a system relay from a placed lead to itself,
under a Hub that a link of its Epic names. Any other use of the op, another
Hub's, one with no Hub, to an agent that does not lead, to a personal agent,
or unmarked as system, is refused (`operator_relay_not_linked`), never
admitted as a self-send; the fence of prior placements still comes first.
`mail send` has no flag that makes a relay or any other control mail.

### hub notify

`corex hub notify --ref inbox:<id>|timer:<id>|feed:<source>:<cursor> --event-id <id>
[--hub DIR] [--summary TEXT] [--dry-run]` is how a program of the user's
outside Rex (an Inbox entry, a launchd Timer tick) tells the user of an event.
It keeps the event in the Hub's inbox as a **notice**, a row of no Epic
(`kind: notice`, `epic: ""`; `subject` the ref, `body` the summary), and shows
it on the desktop, once (`NotifyHub`). It rings no agent, asks no Rex, and
starts nothing; an agent of the Hub reads the row with `hub inbox --kind
notice`, as data and never the user's words, and `hub reply` to it is refused
(`no_epic`). `--hub` names the Hub, symlinks resolved; without it the default
Hub keeps the event (ME_HUB, else the first of `hub_dirs`, else `~/me`). With
none configured the call fails (`failed_precondition`, `no_hub`, exit 5), so an
event is never dropped in silence. The Operator's gate runs first, as for every
guarded command; a timer's run has no agent above it, and no fence.

The row's `dedupe_key` is `notice:<event id>`: a repeat adds no row and answers
with the `seq` of the first and `"deduped":true`, and the id with another
`--ref` is a `conflict` (exit 5). Up to v1.7.0 the command mailed the personal
agent the user spoke to last and kept what it sent under `notifications/`.
Nothing writes there any more, and those records are still read: a repeat of an
event told then adds no row and answers `"status":"notified"`, whatever Hub or
agent its call named.

The notice follows the rule of every Hub entry (below): `shown` in the answer
is false while it is owed (the desktop failed, or `COREX_NO_DESKTOP` turned it
off), and the next repeat, or sweep of a Hub of that directory, shows it. The
row's `hub_key` names no Rex server, since a launchd job may know none, so
notices have a ring store of their own that every Hub of the directory sweeps
(`noticeHub`).

`--ref` is `inbox:` or `timer:` and an id of 1
to 128 of `[0-9A-Za-z_.:-]` starting with a letter or digit, or
`feed:<source>:<cursor>` (a feed may send `feed:ticker:<instance>:<seq>`):
a source of `[0-9A-Za-z][0-9A-Za-z_.-]*` and a non-empty cursor that may hold
`:` but is one line of text with no control, separator, or format character,
the whole ref at most 256 bytes (`core.CheckProducerRef`); never `hub:`, the
adapter's own. `--event-id` is at most 256 bytes of text with no control
character, and the summary is made one line and capped at 280 bytes; a
malformed call exits 2.

This is a policy on the supported paths, not a sandbox: any process of the same
UNIX user can read and write the mailbox files, and `amq` run directly with
another `--me` names any sender. `events` only reads and applies no gate.

### Projects

A project is a place of a Hub where one personal agent works at a time: a folder
directly under the Hub's `projects` directory, by its name (`core.Project`). corex
reads the folder's name and whether it exists, and nothing in it. A hidden
folder, a link, and a folder inside a project's are none. Where a filesystem takes
several spellings for one folder, the project has the folder's own
(`projectNamed`), so one folder is never two projects.

Up to v1.12.0 a project was called a desk, and the records keep the names they
were first written under (`desk`, `from_desk`, `holds_desk`, the directory
`desks/`, the keeper's verb `desk-keep`), since processes of two versions share
them. This document names their members as corex prints them (`ShownLink` and the
other types of `internal/app/shown.go`).

It is two facts, each written in one place:

| Fact | Where | Decided |
|---|---|---|
| which project an agent has | `project` (`hub`, `name`) of its identity | once, when its handle is made: a personal agent whose directory is a project's folder |
| who holds a project | `holds_desk` of a lease | at each adoption, as the lease is committed; over when the lease ends, or moves to a session that is not of the project's Hub |

So a moved directory, a repeated hook, a compaction, or a resume elsewhere never
changes an agent's project, and a holder that left or died leaves nothing to clear.
An identity an earlier version wrote has no `project` and never gets one, wherever
its agent is opened: no record is upgraded.

**Who holds it.** An agent that has a project holds it from an adoption on when it
held it already, when no other live lease does, or when the one that does is in
the pane this agent takes or is proven gone (`sitDown`). Proven means what it
means for admission: the probe asked Rex and the kernel before the lock
(`ghostReason`), and the commit finds the same lease still there
(`sameGhost`); the dead holder's lease is then released as collection would. A
holder nobody could judge counts as alive, one Rex does not answer for within a
second (`projectProbeFor`) included: the agent that asks is starting, and its hook
has little time. Two agents that sit down at once
commit one after the other under the lifecycle lock, so the second finds the
first, and I5 refuses a second holder whatever decided it. An agent holds its
project only in a Rex session of the project's Hub: a tab moved out of those while its
agent runs ends the hold as the move is recorded (`Store.Moved`), and moved back,
the agent has the project again from its next adoption, if it is free.

An agent that finds its project held keeps the project in its identity and does not
hold it. Its start notice names the holder, and it gets the project at its next
adoption after the holder is gone, never by a repeated hook while the holder
lives. Where the holder left between that adoption and the notice, the notice
says the project is free. A holder's start notice, at every start, names the project and the folder's
page (`CLAUDE.md`), which corex does not read. The tab of a holder shows the
project before the pane label (Tab labels), and a Hub personal agent of no
project shows `personal · hub(<handle>)` there.

**A Coordinator.** The user can say that a project has one
(`project appoint`), and say that it has none any more (`project dismiss`); from
their terminal, or through a personal agent of the Hub, always with their words
(`--asked`). The word is one record per project
(`extensions/corex/desks/<hub>/<project>/appointment.json`, `store.Appointment`):
when it began, who ran the command, the words, the project's repositories, what
a Coordinator is opened on, and the last inbox entry kept before it. It stands
until `ended` is set, and is written under the Epic lifecycle lock. A project with
no standing record works as this section describes elsewhere; a record that
cannot be read is an error, never taken for none.

A repository is named by any directory in it and known by the Git directory all
its worktrees share (`repositoryOf`), so a linked worktree is the same one; a
directory in none is known by itself. The first appointment must name one or say
`--repo none`: without, it is refused with the repositories the project's Epics
worked in, open or closed.

That an agent coordinates is read from the record and from who holds the project.
What it is called follows (`standingRole`): `coordinator` while it holds an
appointed project, `personal` otherwise. The name is settled at each adoption, and
at the turn the user starts with the agent (`turnSettles`), which adopts it again
when its name or its project is out of date, so appointing or ending restarts
nobody. A doorbell is a prompt too: the harness says what the prompt was
(`prompt`; Antigravity's `lastUserInput`), and one that reads as a doorbell
(`core.IsDoorbell`) settles nothing, since what rings must not make an agent of
another conversation the project's. Pi's mail comes in process and is no prompt.

At an appointed project an agent beside the holder stands by: its tab reads
`alpha · standby(claude-04)`, its role stays `personal`, and it takes the project at
the user's next prompt to it once nobody holds it, where at any other project it
waits for its next adoption.

A project with a Coordinator keeps its Epics to it and the user. The project's
Epics are those whose owner is its project, and opening, taking over, closing,
reviving, and unlinking one are refused to every other caller, `coordinated`
(exit 5), with `project send` to the project as the next step. One rule says so
(`barred`), from the record and from who holds the project; each command asks it
under the Epic lifecycle lock that commits its effect, and an open that has no
op id asks it a second time there, just before Rex is asked for the session.
Stopping, amending, `hub send`, `hub reply`, and reading are any personal
agent's as before.

| Caller | open for the project | take, close, revive, unlink |
|---|---|---|
| the Coordinator | yes | yes |
| the user's terminal | yes | close and revive; the others need an agent |
| an agent beside it | `project_not_held` | take `project_not_held`, others `coordinated` |
| the holder of another project | `other_project` | `coordinated` |
| any other Operator | `coordinated` | `coordinated`; a personal agent of no project takes one with `hub take --force --asked`, on the user's words |

An Epic of no project in a repository the appointment names is refused to every
caller, `project_repository` (exit 5), whichever worktree it is opened in: it would
be the project's work with nobody in the project to hear of it. `--no-project` says
that it is none of the project's. An Epic of another project may work in the
repository, and a client program's opens for no project, since its protocol has no
word for either way out and its own user hears it. A retry of an op id that did
its work before the appointment replays it.

`epic open`, and its dry run, list in `also_open` the open Epics that others of
the Hub have in the same repository. The lifecycle keeps the directory an Epic
was opened in and not its repository, so Git is asked for each (`epicsBeside`).

**Opening a Coordinator.** Work that waits in an appointed project with nobody there
opens one. The keeper of the Hub does it (`KeepProjects`, `corex __internal desk-keep
<dir>`): a process of its own, one at a time per Hub directory, that reads what is
owed from the records, does it, and ends when nothing is, or, while a task may
still become late (**What becomes of a task**), once none can. Whatever may owe it
work starts it after that work is on record: a ring nobody can hear (`ringEntry`),
so `project send`, every report, and every sweep, `project appoint`, and a task to a
project with a Coordinator. A start wakes a keeper that rests
(`WakeProjectKeeper`). One keeper more waits for the running one and looks again after
it, which covers what was written as that one ended; a third returns at once. A keeper that dies loses nothing: the
next one reads the same records.

What opens one is an entry that wants an answer: a message that is no answer and
was not sent with `--informs`, a hand-back, or an attention entry or question of
an Epic that is still open, but no answer of its lead (`callsFor`). It must have been kept after the
appointment and be unheard (`heard`). An appointment asks for one itself (`want`),
and so does `--replace` though somebody is there. The last opening is one record
beside the appointment (`opening.json`, `store.ProjectOpening`):

| State | Means | What opens next |
|---|---|---|
| `starting` | written before the tab is asked for, with the last entry it is for (`covers`) | nothing in this project |
| `opened` | an agent was adopted there | an entry after `covers`, once nobody holds the project |
| `paused` | a tab opened, or may have, and no agent came: the start failed, Rex's answer was lost, or the keeper died | nothing, until somebody sits down there or the user appoints again |
| `refused` | it was given up before any tab: an untrusted folder, unapproved hooks, no Rex session of the Hub open | the next entry, an appointment, and for a missing session the next personal agent of the Hub |

So an entry opens at most one agent, two senders share one start, and a tab the
user closed does not come back without something new. At most two start at once in
a Hub; the others wait in the order they came. The keeper checks what it can
before a tab opens (the routing, the harness's trust in the folder, a live session
of the Hub: the one the project's last agent was in, else the asker's, else one with
a personal agent), then commits `starting` under the Epic lifecycle lock, where it
reads the appointment, the holder, and what waits again (an Epic may have closed
meanwhile), and holds no lock but its own while
the agent starts, so the adoption it waits for takes every lock it needs. The
harness is the appointment's, else the first of `[role.coordinator]`, as it is
written: another is never tried in its place. The agent starts in the user's lane
with one constant prompt (`core.CoordinatorPrompt`) that points at the inbox and
quotes nobody, and that is no turn of the user's (`userPrompt`).

An entry nobody heard is the user's to hear of (When the desktop does) and waits in the
Hub's inbox. A ring that opens a Coordinator waits with the reason, shown
nothing, and a refusal or a pause rings again, with the reason; a keeper that
died in between has that done by the next.
`project send` exits 0 once the message is kept and waits up to 45 s to say what came
of it (`coordinator`); an appointment waits as long.

`--replace` ends the holder's hold as `starting` is committed. Its tab and its
conversation stay, and it is a standby from then on. While the other starts the
project is kept for the handle reserved for it (`keptFrom`): neither the one it
replaces nor any other agent gets the project, at the user's prompt to it or at an
adoption; once nothing came of the start they may.

An end writes its record first. No opening begins after it, and it waits for the
one under way, whose agent is adopted as a personal agent since the record it
reads has ended.

**What becomes of a task.** A task is a message to a project (`internal/app/projecttask.go`).
In a project with a Coordinator its sender hears what came of it, from corex and
not from an agent that must remember to. `epic open --for hub:<seq>` records the
task in the Epic's lifecycle and in its op (`for`), as part of the request like the
project. With unanswered tasks kept since the appointment an open for the project needs
`--for`, a task or `none` (`refuseTask`). What corex owes is read from the records
each time (`owedWords`), and each word is an entry of the Hub's inbox by `corex`, an
answer to the task under a dedupe key of its own, so it is said once whoever looks:

| The task | Word | Key | Settles it |
|---|---|---|---|
| all of its Epics are closed | where each stands, and what its lead last handed back | `result:<seq>` | yes |
| the appointment ended, and no Epic was opened for it | it was not done | `result:<seq>` | yes |
| the appointment ended while an Epic is open | who is gone, and `hub take <epic>` | `gone:<seq>` | no |
| neither an answer nor an Epic, and the Coordinator that read it is gone with no other about to come | that it is gone; the desktop is told too, once its owner heard it (`tellsDesktop`) | `left:<seq>:<word>` | no |
| nobody read it, and no Coordinator could be opened | why; the desktop already shows the task itself | `unopened:<seq>:<word>` | no |
| neither an answer nor an Epic, and the Coordinator's turn ended in an error or at a limit after the task came, with no doorbell on its way | how its turn ended; the desktop too | `stopped:<seq>:<word>` | no |

An entry that does not settle its task says `on_the_way`, as does a `hub reply` to
a task an open Epic is for. A settled task takes no second answer: a `hub reply` to
it is refused (`task_answered`, `refuseSettled`). A result quotes each hand-back up
to a bound and names the command that reads it whole from the inbox, since a closed
Epic has no link and so no view. All of them are kept under the Epic lifecycle lock
(`keepWords`), under which an Epic opens for a task or closes, an answer to a task
is kept, and an appointment ends, so no two of these cross. `epic close` says the
result itself (`answerClosed`), and `project dismiss` its words; the keeper and every
sweep of the Hub (`HubSweep`) say what one that died left. An end records the last entry it found
(`ended_seq`): what is kept later is a message to a project with no Coordinator, and
so is one kept before the appointment, or sent with `--informs`.

No clock decides that nobody takes a task up (`unattended`): an event does. `<word>`
in those keys is the inbox number of the Coordinator's last reply on the way, 0 for none, so a
Coordinator that goes on and stops again is told once, and one that said that it is on
the task and then stops is told anew. A stop hook that reports an error or a limit of a
Coordinator starts the keeper (`coordinatorStopped`). A process that is killed runs no
hook, and with no Epic open no other process of corex runs; so while a task waits for a
Coordinator the keeper rests and watches that process (`rest`). It watches the process
and not the lease, which a harness gives up and takes again when its conversation is
cleared. A keeper that is started meanwhile takes its place: it leaves a word of its own
in `keeper-wake`, and the one that rests ends when it reads another word than its own. A
doorbell is on its way while mail that wakes the agent is unread, and either no hook or
waker has told it of that mail, or no turn of it was recorded since one did
(`doorbellComing`). Nothing tells of a Coordinator whose turn ends well and that forgets a
task: the task stays on the project's list and in its start notice.

The word goes to whoever asked (`asker`): the project the sender held, the sender, or
the user's desktop, as an answer always did, or whoever took the result over with
`hub take --request <seq>` (`desks/<hub>/requests/<seq>.json`). A sender that is
there keeps its result unless the user says otherwise (`--force --asked`). In a
project that has no Coordinator nothing of this holds: `--for hub:<seq>` is refused
(`no_coordinator`), and `hub reply` answers a message at once.

**An Epic of a project.** Who owns an Epic is one fact with two kinds of value
(`epicOwner`): a personal agent, as before projects, or a project. The lifecycle
holds it in `project` or `personal_handle`, never both, and the link of an Epic no
lifecycle speaks for in `project` or `preferred_personal`. The record names the
project and never its holder, so a new holder has every open Epic of the project with
nothing moved: who hears for an owner is the agent itself, or whoever holds the
project now (`hearer`). `epic open` decides it (`openProject`):

| Who opens | `--project` | The Epic belongs to |
|---|---|---|
| the holder of a project | none, or its own | that project |
| the holder of a project | another | refused, `other_project` (exit 5), with `project send` to that project, and its holder, or its folder when nobody is there |
| an agent of a project it does not hold | any or none | refused, `project_not_held` (exit 5), with the holder |
| any other Operator | one that has a folder | the project named |
| any other Operator | one that has none | refused, `not_found` (exit 4, kind `project`) |
| any other Operator | none | the opener, as before projects |

A refusal comes before any session, record, or notice, and in `--dry-run` too.
The result names the project, its folder, and its holder (`project`), so whoever opened
an Epic for an empty project knows at once which folder to open an agent in. An
Epic newly opened, by anyone but a client program, shows one desktop notice
that says for whom (`noticeOpened`): the user is asked nothing, and hears of
it. It comes before the Epic's lifecycle record and under its lock (`startEpic`),
so the retry of a run that ended before the notice shows it, and any other replay
shows none; a run that ends between the two shows it again, as every notice of
the Hub does.

A holder that links an Epic nobody owns, or takes one over, does it for its
project. An agent that does not hold its project owns, opens, and takes nothing until it holds the
project. What it left unread as the holder is not its to read any more: the
gateway quarantines a ring for it (`project_not_held`), and the ring goes to the
holder. When it holds the project again, an entry that still waits rings it again
(`quarantinedFrom`).

A holder's start notice, at every start, lists the messages to the project that
nothing has answered and the project's open Epics, each with the entries nothing has
answered. Every message, Epic, and entry is named: what does not fit in full is
named in short, an Epic by its name and session and the others by their numbers,
before a prompt gives way to a pointer. The project takes the room the rest of the
start notice leaves (`core.HeldProject`), at least some eighty Epics; past that it
opens with how many it leaves out and tells the holder to run `project list --project`
first. The
Hub-wide counts of other start notices leave out the Epics of projects: they are
their holders'.

**A message to a project.** `project send <project>` keeps the sender's words in the Hub's
inbox, and the user's apart from them when there are any (`--asked`), as an
entry of kind `message` that names the project (`project`), the sender (`by`), and the
project the sender holds (`from_project`). It goes the way a report goes
(`messageOwner`, `carryRing`): the holder of the moment is rung, and the message
shows on the desktop at once and waits in the Hub's inbox for the next holder.
The result has the project's seat, so the sender knows at once whether anybody is
there. Any Operator sends one, an agent that does not hold its project included, but not to the
project it holds (`own_project`); an Epic's agents are refused as they are for every
Operator command. A message is of no Epic, and its `hub_key` names no Rex
server, as a notice's: whoever wrote it may run where none is known, and a
session of any Hub of that directory hears it (`inHub`).

`hub reply <seq>` answers it with another message, `in_reply_to` the first. The
answer goes to the project its sender held, else to the sender when that is a
personal agent of no project (`to`), else to nobody: the user sent it, from
wherever, or its agent is gone and another may have the handle, and the desktop
shows the answer once. A holder answers what was sent
to its own project only, and an agent that does not hold its project answers nothing. A message
nothing has answered is in its project's `project list` and in the holder's start
notice; an answer asks for none and is in neither. `--op-id` makes both safe to
retry; other words or another project under it conflict.

The ring's sender token is `corex`, not `operator`: most messages are another
agent's, and the ring's own fields say whose, with the user's words quoted apart.

`project list` lists the projects of a Hub with their folders, holders, open Epics,
and unanswered messages; `--project` picks one. A project whose folder is gone stays
listed (`missing`) while an open Epic is still its, a message waits there, or an
appointment names it; `appointed` shows a standing one, and `coordinator` who it is
or why nobody is there. It judges a holder as the commit does and releases nothing.
corex opens no agent in a project that has no Coordinator, by itself or
on request.

**An older corex beside this one.** A process that a version before projects started
and that outlives the upgrade (a session's watcher, `corex __internal watch`)
rewrites an identity whole when it collects its agent, and drops the `project` it
does not know. That agent then has no project on its next resume, as an agent
adopted before projects. Stop those watchers when you upgrade; the next turn of
the session's lead starts a new one.

### The Operator

corex decides who may call it with one gate, the Operator's
(`cli.GuardOperator`, `app.Env.OperatorGate`, `app.Env.ResolveOperator`). It
guards the Epic commands (`epic open|stop|close|revive|amend|materialize`,
`hub send|reply|take`, `project send`, `consult open|close`), their reads (`epic
list|show|diff|grant|artifacts`, `epic amend list|show`, `hub inbox`, `project
list`, `consult list`), `hub notify`, the endpoint bindings (`endpoint
open|close|run|list`), and the user's own settings (`trust grant|revoke`,
`trust root add|remove`, `hub add|remove`, `install setup|remove`, `endpoint
register|revoke`, `logs show|export`, `stream panel`). It is decided the same
inside Rex and out, from the adapter's records, the environment's harness
session variables, the fence, and this process's ancestors, before any Rex or
amq call, so a refusal neither waits on nor hides behind a missing dependency.
There are two planes: the execution plane, fenced before anything else is read,
and the control plane, whose seats are the user's shell, a pane's personal
agent, and a registered endpoint.

**Rule 0, the execution fence.** `/tmp/corex-fence-<uid>` holds one entry per
launch the execution plane runs: an Epic's lead, a summon, a revive, a consult
(`<kind>-<pid>-<starttime>.json`, `app/fence.go`). The launch writes the entry
before it starts the agent (`corex __internal fence-exec <kind> <id> -- <cmd>`:
the process records its own pid and start time, then execs the command in
place), so there is no window between the start and the fence. A command that
descends from a fenced process is refused `execution_fence` (a consult's own
bootstrap keeps `consult_process`) by pid and start time, whatever its
environment says (`env -i` included) and whatever records another state
directory holds; the gate reads the fence before the records. A fence entry
whose process has exited fences nothing. The registry is the command-level
provenance of one user's own processes: its integrity rests on the directory
being private to that user and on the launches writing it, not on an OS
isolation boundary between processes of one user.

**The seat order.** With no fence above it, the gate asks which seat the
command speaks for, in this order:

1. a pane's agent: the live agent adopted in a Rex pane the environment and the
   lease name, verified by pid and start time (`pane:<handle>`); a live agent
   of another role, or of another Hub, above it is refused `operator_only`;
2. an endpoint's binding: a process a registered endpoint's `open` bound, by
   pid and start time, while the endpoint is open (`channel:<id>`);
3. the user's shell: no agent and no harness above it; or a harness session no
   hook adopted (a Desktop app's agent, a headless session), which the process
   tree finds when no session variable does (`harnessAncestor`), so `env -i`
   from its tool shell is that harness still.

A record an earlier version marked delegated is refused under every rule
(`delegated`), a personal agent's too: the marker is retired, and a record
that carries it is no seat.

The command is the nearest adopted session's the environment names, else the
live agent's in the pane `REX_BLOCK` names, and either way that
lease is verified locally (`verifiedUnder`: a unix server, a recorded pid
that is this process's ancestor, its start time), so a pane that resumed
another's conversation, a lease on another machine's Rex, or one with no pid
is refused; an unadopted session named beside an adopted one (a nested
`claude -p`) is refused; so is a command that names a pane whose agent it does
not run in: under another agent (another Hub's personal agent included), under
none, or in a harness with no identity that the pane's agent started, which
naming the agent's session does not change either (`verifiedInBlock`,
`verifiedUnder`). A pane whose agent crashed is refused the same way until
the next hook or `corex agent collect` takes its lease, and says so. A walk up
the process tree that stopped at its bound is refused; with no HOME there are
no records, and that is refused too. Every refusal is `guard_denied` (exit 6,
`operator_only`, `execution_fence`, `consult_process`, or `delegated`).

**Authorize.** What an admitted Operator may do is derived, not stored
(`app.Env.Authorize`, `app/authorize.go`): there is no ACL and no authority
enum, and no role's name decides it. A capability is one of a closed set
(`Caps`: open, close, read, amend, and take an Epic, claim a delivery, the
Hub, its projects, observation, an endpoint's binding, and the user's own
settings), a target is a Hub directory (and an Epic when it names one), and the
seat answers:

- the user's shell: every capability;
- a seat of a Hub — a pane's personal agent linked to it, or a registered
  endpoint of it: that Hub's targets alone, the pane's seat and the endpoint's
  answering alike, and a target of no Hub is no seat's;
- any other Operator the gate admits — a personal agent linked to no Hub, a
  standalone agent the user started, a harness no hook adopted: the
  coordination writes (`epic open|close`, reads, `hub send|reply`, `project
  send`), and never the control plane's own (amending an Epic, taking one over,
  claiming a delivery, binding an endpoint).

A command names one capability of the set (`cmd/corex/capability.go`), and
`TestEveryOperatorCommandMapsToOneCapability` fails on a command the gate
admits with none, an entry outside the set, or a capability no command names;
`TestAuthorizationPathsNameNoRole` fails if the gate's decision functions read
`IsPersonal` or `Operator.Personal`.

**Endpoints.** An endpoint is a seat of a Hub that is no Rex pane: a program
the user runs on this machine (a personal bridge), or a remote personal
channel reached through one. The user registers it for a Hub and may revoke it
(`corex endpoint register|revoke`, `cli.TierUser`), and a seat of the Hub binds
a running process to it (`corex endpoint open|close|run|list`). The record is
`extensions/corex/hubs/<sha256(dir)>/seats/<id>.json` (`store.Endpoint`): the
Hub key and directory, a label, the state (`registered`, `open`, `closed`,
`revoked`), the generation, every binding the endpoint ever had, the times,
`human_surface`, and what it wants told (`notify`: `all`, `owned`, or `none`).
A binding is the endpoint's next generation and names the process it bound (pid
and start time); at most one is in force, and a second live incarnation is
refused (`binding_live`) until the seat closes it. Bindings are kept for good:
a process that was bound once is never taken for the user's own shell while it
lives. Closing it or revoking the endpoint ends the binding in force at once,
and the process ending ends it too, since the gate compares the bound
process's start time; a command descending from that process is then refused
`endpoint_retired` until it exits. `corex endpoint run` binds this process and
execs the command in place; one that cannot exec leaves the endpoint as it
was.

**The user's own settings.** `cli.TierUser` commands (`trust grant|revoke`,
`trust root add|remove`, `hub add|remove`, `install setup|remove`, `endpoint
register|revoke`) are the user's shell's alone: `Registry.UserGate` refuses a
caller with any agent, endpoint, or harness above it, and one under an
execution-plane launch, with `user_only` (policy P-L4). The Operator's gate
admits them too, and what makes them the user's is the user gate after it.

**Why one gate.** Until 2026-12-26 there were three: the user's alone for the
setup commands, an outside producer's for `hub notify`, and the Operator's, with
a read-only variant that let a run with a retired marker set through when no
agent was above it. They differed only in which of the user's own callers they
turned away. What the gates protect against is one thing: an Epic's agent
acting as the user by mistake or because of text it read. The fence and the
seat order say exactly that. A second gate, or an exception to this one, needs
a caller this rule gets wrong.

An agent corex has no record of passes the gate, on the same ground, and a
command of its own that approves an amendment is refused by the approval
(below). The setup commands ask no confirmation: the guide's `setup` topic tells
an agent to run them only when the user asks.

Two reads also admit an Epic's own agents (`core.SelfReads`): `epic show` its
lead (`GuardOperatorOrSelf`), and `epic grant` any live agent of the Epic, its
lead, architects, reviewers, and implementers alike (`GuardOperatorOrMember`,
`epicMember`). Either stays pinned to the caller's own session (`viewReader`,
`mayReadGrant`), and `Registry.Finish` refuses such a guard on a command that
does more than read. A seat's scope is its own Hub (`cockpitScope`,
`Authorize`); any other Operator's is the Hub `--hub` names, else the default
Hub.

`hub inbox` keeps its own bookkeeping as it reads: the first read of an inbox
whose store id is not settled settles it (`hub.json`, an empty `inbox.jsonl`
when there is none, `inbox.lock`), and one that finds the index behind or stale
brings it up to the log (`inbox.idx`, `inbox.keys`). No read adds, changes, or
drops an entry. A read that wrote neither could not name its store, and a
consumer starts over on a page that names none.

`corex acp` has the one exception (`app.ClientOperator`). It asks the gate
once, when it starts, because a parent that exits later would make an Epic's
agent look like the user. Started with `--dangerously-skip-permissions` it
takes whoever the gate then admits for the user. An Epic's agent, a consult's
process, an agent nested under another, an endpoint's seat, and a run under an
execution-plane launch are refused with the flag as without it, for the fence,
the records, and the process tree refuse them. Either way it reaches only
Epics it opened (`origin.json`; `not_opened_by_client`), and it approves no
amendment.

`scripts/check-caller-fence.sh` checks all this on a fresh build, from a
process with no agent above it: the fence, the seats, the endpoints, and the
user's own settings, and that a revision an older build approved still
verifies.

### The Hub inbox

Each Hub keeps what its Epics told the Operator, whether or not a personal
agent was live: `extensions/hub-inbox/<sha256(dir)>/inbox.jsonl`, keyed by
the Hub's canonical directory (not its key, which names a Rex server a reader
outside Rex does not know), so reading it needs no Rex. Each line is one
entry (`store.HubInboxEntry`: `schema`, `seq` from 1, `at`, `epic`,
`hub_key`, `kind`, `msg_id`, `thread`, `subject`, `hand_back_seq`, `digest`,
`body`, `in_reply_to`, `amend_id`, `amend_state`, `grant_revision`,
`grant_sha256`, `by`, `dedupe_key`, `delivery`), appended
whole under `inbox.lock`, a leaf: its holder takes no other lock and does no
Rex or amq I/O (`epic-lifecycle.lock` and the lifecycle lock come first
wherever they are held with it; per-request `ops/<hash>.lock` serialises
`--op-id` lookup, append, amq delivery, and receipt recording outside
`inbox.lock`). An entry whose `dedupe_key` is there already appends
nothing. A line longer than `HubInboxMaxLine` (2 MiB) is refused before it is
written, so every line is one a reader reads. Readers take no lock and stop
at a trailing line with no newline; the next writer cuts such a line off.

A seq means something only in the log that gave it, so every page of `hub
inbox` names its store in `store_id` (`store.PageHubInbox`): the same across
processes, corex upgrades, and restarts while the log goes on, and another
once numbering starts over (the state directory replaced, `inbox.jsonl`
recreated). It is a random id in `hub.json` beside the log (`dir`,
`store_id`, `log`, `head`), tied to the log's file (`log`: inode and birth
time) and its first line (`head`: a digest of its first 4 KiB). An id beside
another file or another first line is replaced: a hand-back kept again can
write the first line the old log had, and a log emptied in place is the same
file. An empty inbox gets an id, and an empty log to tie it to, at its first
page and keeps it when its first entry comes; an inbox an older corex wrote
gets one at its first page. A log copied or restored from a backup is another
store, since it gives out again the seqs given out after the copy was made: a
consumer reads it again from 0. Three histories go unnoticed and keep the id:
earlier content written back into the same files in place (or a whole volume
rolled back), a log emptied in place that a corex older than the id starts
again with the same first line, and a log cut back in place to an earlier
whole line, whose later seqs are then given out again. A reader takes `inbox.lock`
only to settle an id. A page's entries are read from the very log its id is
tied to, with the id the same after them, or read again: a page never pairs
one store's id with another's entries.

- **Hand-backs** (`handback`): under `epic-lifecycle.lock`, before a new
  hand-back is recorded and after, any stored hand-back not yet in the
  lifecycle is backfilled into it and kept as `handback:<session>#<seq>`
  (its seq, digest, by, at, the report's body whole, and the grant revision
  and sha256 it declared), not gated on whether the run changed
  it, so a retry after a failed write keeps it; a report the lifecycle lists
  but that was never stored is not kept. If the stored one cannot be kept,
  nothing replaces it.
- **Attention** (`attention`): each wait of a live Epic member on the user
  (its attention marks `waiting_on_the_human`, the blocked look's told
  episode; subject `waiting_on_the_human`, kept by the session's watcher,
  `watchAttention`), each departure of the Epic's lead other than a quiet
  one settled before the Epic closed (subject `lead_departed`, kept by
  `finishDeparture`), manual lead flares (`corex epic attention`, subject
  `lead_flag_<reason>`, capped at 3 per external input under
  `LockEpicLifecycle` + `refuseClosed`), verified live Epic-agent guard
  refusals caught at the CLI registry guard branch (subject `guard_denied`,
  store-only with no arguments; none for a `--dry-run`, for a read-only
  command, whose refusal changed nothing and is answered to its caller, or
  for an `--input` the guard refused before reading, `-` or `@FILE`, which
  may be one), advisory repeated forced Stops on a Claude
  Code lead within one prompt generation (subject `stop_thrash`, flushed via
  `keepStopThrash` under `LockEpicLifecycle` + `refuseClosed`; advisory only,
  never halts the turn), a question of the verified live lead (`corex epic
  ask`, subject `lead_question`, its `choices` numbered from 1 in the body;
  the same question again before the Epic's next external input is the same
  row, and at most 8 are kept between two such inputs), its reply to a
  message from the Hub (`corex mail reply`, subject `lead_answer`,
  `in_reply_to` that message; the same reply to the same message is the same
  row, with the same cap; `keepLeadWord` keeps both), the Operator's stop
  of the Epic (subject `epic_stopped`, below), and the session lead's fresh stall, turn error, and
  turn limit (`lead_stalled`, `lead_turn_error`, `lead_turn_limit`, kept under
  `LockEpicLifecycle` + `refuseClosed`), the session watcher giving up
  (`watcher_stopped`, the same way), and an Epic that stands still
  (`epic_stands_still`, the same way; section 4). The `dedupe_key` names the event, the
  Epic, the agent, and the occurrence, so each occurrence is kept once
  (`keepAttentionInHub` / `keepAttentionInHubFor` /
  `keepFencedAttentionInHub`). The session watcher rings its own active
  Epic's un-rung new attention rows but the silent ones (below), skipping recorded notifications, with bounded retries and
  exponential backoff.
- **The Operator's words** (`operator`): `hub send <session>` and `hub reply
  <seq>` keep the message (`in_reply_to` the entry answered, whose Epic,
  thread, and message a reply takes; a reply that is the number of one of a
  question's `choices` is kept and sent as `<number>. <choice>`, any other
  as it is), then mail it to the Epic's lead as
  the relay above, subject `operator hub:<seq>: …` (`SendToLead`). Only an
  Epic linked to the Hub with a live lead takes one (`no_live_lead`
  otherwise, which names `epic revive`). amq gives the id only on delivery,
  so the line holds an immutable `delivery` token separate from its sidecar
  in `delivered/<token>.json` (`attempted` before amq runs, then
  `delivered`, which saves the message id and thread); `--op-id` serialises
  under `ops/` and reconciles the lead's mailbox (unread, drained, sent,
  dead-letter, quarantine) so retries send once, failing
  closed (`relay_delivery_pending`) when an attempt is unresolved, mailbox
  reads are uncertain, or the sidecar is unreadable or invalid.
- **Amendments** (`amendment`): each proposal, approval, drop, and void of
  an amendment of one of the Hub's Epics (below, Amending a grant), with its
  `amend_id`, `amend_state` (`proposed`, `approved`, `dropped`, `void`), and
  for an approval the `grant_revision` it made; `dedupe_key`
  `amendment:<session>:<am-N>:<state>` keeps each change once.
- **Notices** (`notice`): each event a program of the user's told with `hub
  notify` (above), of no Epic; `dedupe_key` `notice:<event id>`.
- **Messages** (`message`): each `project send` and each answer to one (Projects), of
  no Epic; `dedupe_key` `message:<op id>`, or a token of its own without one.

Whether an entry rings is the Hub's bell (`hubBell`, read only by
`ringHub`, from the stored entry alone, so the first ring, a producer's
retry, and the watcher's catch-up agree): every hand-back (one backfilled
before a new report included) and every attention row but `guard_denied`
and `epic_stopped` rings; an amendment rings while `proposed`, unless its sealed, digest-verified
proposal records a personal agent's (`proposed_role` `""`, the role a
personal agent proposes as, `core.GrantRolePersonal`: it finishes it in its own pane, and a sibling woken for it has nothing to do; a proposal
that cannot be read or verified rings, reported); a message rings; `approved`, `dropped`, and
`void` stay silent, as do the Operator's own `operator` rows and stops, and
`guard_denied` (the refused command already answered its caller in-band).
The hand-backs and attention rows of an Epic a client program opened
(`origin.json`) ring nobody either (`suppressed: client_driven`): its user
hears them in that program. Its amendments still ring.
A kind, subject, or state the bell does not name (the older `narrator` and
`reply` rows) stays silent and is reported. Silent entries stay in the inbox
for `hub inbox`, `/catchup`, and Her.

**Who hears a report.** An entry the bell rings for is heard once, by the
live personal agent that owns its Epic. Who owns an Epic is one fact: the
lifecycle's `personal_handle` (the personal agent that opened the Epic, or
took it over at `owned_at`) or its `project`, or, for an Epic whose lifecycle names
neither or that has no lifecycle, the `preferred_personal` or `project` of the Hub's
link to it (`ownerOf`). For a project, its holder of the moment hears (Projects). A handle first adopted after that record was made is another
agent that took the freed handle, not the owner. Opening, linking, and closing
an Epic that has an owner change nobody's ownership; only taking it over does
(below). No part of corex chooses an agent by whom
the user spoke to last.

A ring goes to the owner while it is live and placed in a session whose
policy is the entry's exact `hub_key`, in a block Rex shows (`liveOwner`),
and to no other agent. The owner is read again right before each post, a
retry included (`ringEntry`, under `notifications.lock`, after every lock
the entry's producer held is released), so an entry whose owner changed
between two tries rings the new one. A ring its target read, or holds
unread while it still runs the lease it was rung under, is heard: nobody is
rung for that entry again, whoever owns the Epic later.

**When the desktop does.** An entry no agent can hear is the user's to hear of,
and one place decides from whom (`tellUser`): from the endpoint the human queue
chose for it (its delivery slot, below), or from the desktop, the human endpoint
that is always there. No agent can hear it when no owner lives; when the owner
left with the ring unread; when the Epic is of a project nobody holds and no
Coordinator is opened for it; when the owner is an endpoint (`channel:<id>`)
that is down, unreachable, or held, whose event the journal keeps all the same;
when Rex cannot be asked about the owner, which may be there and is rung later;
and when its Epic closed first.

| The entry's delivery slot | The desktop |
| --- | --- |
| none: no endpoint is registered, none can be told, or the entry raises no occurrence (a message to a project) | shows it at once |
| `chosen`, or `begun` with no outcome | leaves it to the endpoint for `endpointGrace`: 30 s from when the user was owed the entry (`owed_at` of its ring) for a begin, and 30 s from the begin for an outcome; then shows it |
| `uncertain`, or the occurrence was resolved without an accepted delivery | shows it at once |
| `accepted` | stays silent |

A desktop notice takes nothing from the slot: an endpoint that tells the user
after its grace tells them a second time, and nobody is told never. Choosing
another endpoint starts no new wait, and each look of the supervisor decides
again, so the desktop takes over within a look (`watchEvery`, 5 s) of the
grace's end or of a report that ends it, a failed look at the owner in between
included. A lead's hand-back, question, or flare starts the Hub's supervisor
when none runs (`ringLeadsWord`). The entry waits on in the Hub's inbox
(`store.HubWaits`, route `no_live_owner`) for an owner, whose next arrival rings
it.

The desktop also shows an entry that has no one to ring: a notice (`hub
notify`), an answer that names nobody, a message to the user its owner heard
(`tellsDesktop`), and a post that stays unresolved. The notice names the Epic,
what waits, and its `hub:<seq>`; for an Epic of a project it names the project
and the folder to open an agent in. The ring record's `shown_at` is written
only after the desktop took the notice, so a notice that failed, or that
`COREX_NO_DESKTOP` turned off, counts as not shown and is owed at the next
sweep; a crash between the two steps may show an entry twice and never leaves
it recorded and unshown.
An entry nobody heard when its Epic closes rings nobody: it is shown, unless an
endpoint told the user of it, with no grace, and is then settled
(`epic_closed`). While an Epic is closing its entries wait for the close to end.

**Taking an Epic over.** `corex hub take <session>` makes the calling
personal agent the Epic's owner (`TakeEpic`): rings, notices, `epic list`, and
start notices follow, since all read the one record it changes (`setOwner`:
the lifecycle, or the link when no lifecycle speaks for the Epic). The caller
is of the exact Hub the Epic is linked to. The check and the write are one step
under `epic-lifecycle.lock`, so of two agents that take one Epic the second
finds a live owner and is refused, as anyone is while the owner lives (exit 5,
`owner_live`, `details.owner`). An owner counts as live by its record, once
agents whose panes are gone are collected: one Rex cannot speak for is not
taken from by accident. `--dry-run` asks Rex the same of the owner and collects
nothing, so it says what the take would. `--force` moves the Epic from a live owner, and corex
mails that agent who took it; when that mail fails the result says `told:
false` and warns. An Epic a client program opened (`client_epic`: its user
hears it there) and a closed one (`epic_closed`) are not taken. Taking an Epic
one owns changes nothing and returns the same, so a retry is safe. An Epic of a
project is taken by the same rule, its holder standing for the owner. A holder
takes for its project, and the result says so (`project`, `last_project`); it needs no
take for the Epics its project has. An agent that does not hold its project takes none
(`project_not_held`).

The result is what the new owner needs first: the latest hand-back whole, the
head revision's words and contract (`text` only while the file has its
digest), the open questions, and the proposed amendments. A word to the Epic
answers the questions before it, but a reply to one question leaves the others
open (`openQuestions`). What nobody heard then rings the new owner, in a sweep
of its own; what the last owner heard does not ring again.

With no session, `hub take` lists the Hub's open Epics that wait and have no
live owner, with what each waits on (`epicWaits`): the entries that ring and
came after the last word to the Epic, the open questions, and the proposed
amendments. Any Operator may list; a personal agent's start notice counts them
and names the command (`obligationNotice`).

The ring is journalled in the Hub's ring store. A record an older version
wrote under `notifications/` as `hub-inbox:<dedupe_key>` counts as delivered
only by its exact identity (the entry's `hub:<seq>` ref and Hub). The attempted send, its target pinned
(handle, lease epoch, server, session, generation, role) with the
provenance token of its message, is written after the provenance is pended
and before amq runs; the message id once amq gives it, before the waker.
A retry of an attempted send reconciles the pinned target only: the
token's copy in its sent box or inbox, vouched by its provenance, finishes
it as delivered; anything else is unresolved, and never posted to that
target again, since amq may still deliver it. While that target runs, no
other agent is rung either, a new owner included. A send whose writer saw
amq return with no id and no copy, in a scan that read the target's boxes
and the provenance whole (AMQ.Post returns once amq's process is reaped),
is marked clean; a scan that could not finish leaves it unresolved. A clean
send is posted again, to whoever owns the Epic then.

A sweep (`sweepHub`) takes each entry as far as it goes: those after the
store's `cutoff` (the inbox's last seq when the store was made, or the seq
before a producer's own new entry, so history an older version kept is never
rung) and its `settled_through`, which always advances to the inbox's end,
and those listed in `waiting.json`, which nobody heard yet. So an entry
that waits holds back none after it. An entry is listed there before its
settled record changes and dropped after it settles, so a crash can leave
one listed that needs nothing, never one that waits unlisted. (It is a file
of its own because a watcher an older version started rewrites `meta.json`
without the fields it does not know.) A personal agent's own proposal is
suppressed (`own_proposal`). The sweep first gives a hand-back that was
stored without its inbox row that row (`backfillHandBacks`): a crash between
the two writes loses no report. The Epic's session watcher sweeps its Hub
each tick, trying an entry again after a backoff that grows from ten seconds
to five minutes and never giving up; a personal agent's arrival and an
Epic's close start a sweep in a process of its own
(`corex __internal hub-sweep`). That sweep, and a personal agent's
departure, also take up the rings left unread (`strandedRings`).

The ring's mail is a triage frame (`ringBody`), so one drain is enough to
triage an attention or amendment row: the adapter's fields one per line
(`hub`, `seq`, `kind`, `subject` or `amend_id` and `amend_state`, `epic`,
`by`, `at`, a hand-back's `hand_back_seq`, `digest`, and `grant_revision`,
`body_bytes`, `body_truncated`), each value not from a fixed set quoted
with `strconv.Quote`; then an attention or amendment row's body, each line
as `"> "` and its `core.EscapeVisible` text, at most 2 KiB encoded and cut
after a whole escape with the truncation line inside the cap; then,
outside the cap, `corex hub inbox --since <seq-1> --limit 1` and for a
hand-back `corex epic show <session>`.
A hand-back's report is never quoted: `epic-close` reads it through `epic
show` anyway. The doorbell itself stays content-free. Lines of the kinds `narrator` and
`reply`, which older versions wrote, still read as they are (their
`request_hash` ignored); `--kind` takes only the five kinds above.

`hub inbox [--hub DIR] [--since SEQ] [--wait DUR] [--session S] [--kind K]
[--limit N]` reads it for the Operator (`--epic` is the older name of
`--session`, still accepted); `--session` must be an Epic of the Hub
(a link in scope, or a closed one's lifecycle), and `--wait` polls the files,
holding no lock between reads, until an entry comes. Without `--since` a page
is the newest entries (`HubInboxQuery.Newest`), and `truncated` says older ones
are left out. A
consumer keeps a page's `store_id` with its `next_since` and, when a page has
another `store_id`, reads again from `--since 0`.

### Role capabilities

What a role means is one row (`core.RoleCaps`): its standing in the session
(crew member, personal, consultant), which the session's host
facts derive from (`core.SessionFacts`: the recorded policy's host mode,
`store.SessionPolicy.Host`, plus the standings of its live agents); whether
the ordinary roster lists it; whether its joins and leaves are announced and
its departure mailed; whether a watchdog supervises it and its turn errors
are routed; whether an Epic's close waits for it; whether it summons or may
be retired; and the mail its start notice teaches. Every caller asks the one
dimension its question is about. Any role the table does not name (none, a
crew role, a custom one) is an ordinary crew member.

| role | standing | listed | announced | supervised | close waits | summons | retirable | mail |
|---|---|---|---|---|---|---|---|---|
| any crew role | crew | yes | yes | yes | yes | yes | yes (not the Epic's lead, `sessionLead`) | its session |
| `personal`, `coordinator` | personal | no | no | no | no | no | no | named by its prompt |
| `consultant` | consultant | yes | no | no | no | no | no | its Hub's personal agents |

The personal class has two names. A personal agent is called `coordinator`
while it holds an appointed project, and `personal` otherwise
(`core.StandingRole`): the name picks its prompt and its route and shows in
its pane head, and permits nothing. Code asks the class (`core.IsPersonal`),
never one of the names. A name read back from a pane head may be that of the
agent before, so an adoption settles it anew (`adoptRole`), and the copy in the
per-user registry of agent processes is compared by class (`whoRuns`).

The rows are one per role class (`core.RoleClass`: member, personal,
consultant), and the classes and the gateway's operation kinds are
enumerable (`core.RoleClasses`, `core.OpKinds`). Two coverage gates keep the
tests from drifting behind them: `TestRoleCapsRows` holds an expected row,
written apart from `RoleCaps`, and witness roles for every class (the
unlabelled agent and a custom label among the members'), and
`TestCanExchangeExhaustive` records, for each obligation it checks, the
allowed and refused exchanges that witness it, and fails when a role class,
an operation kind, an obligation of its own list, or the custom-role witness
goes unwitnessed. A new class or operation kind therefore fails both until a
test covers it.

An unlabelled agent (`core.RoleNone`) is a member in every row; only
admission tells it apart (`SessionFacts.Plain`): it makes its session no
Epic's, and it keeps a personal agent out of it.

### Hub consults (L2)

A consult is one launch of a consultant in a new tab of a live Hub session
(`consult open`, the Operator's). It makes no Rex session and touches no
Epic record; its one record is a launch receipt (`store.ConsultReceipt`,
under `consults/`), written `pending` before Rex is asked for the tab and
`bound` to the window and block Rex's reply names. An op id replays the same
request's receipt for the same host, even closed; another request under it,
or a receipt still pending (its reply was lost: the tab cannot be told), is
exit 5. The host is a personal agent's own Hub session, a shell's in a Hub
session, `--session`, or the one live Hub session of `--hub` (else the
default Hub); none is exit 4 `no_hub_session`, several exit 5, and nothing
is ever created.

The tab runs `corex __internal consult-exec <receipt> -- <harness
argv>`: the bootstrap records its pid and start time on the receipt and in the
fence registry (`<FenceRoot>/corex-fence-<uid>`, a private directory no
environment variable moves, one file per launch:
`<kind>-<pid>-<starttime>.json`), then `exec`s the harness's ordinary
interactive form with its native approvals. From then on the Operator's gate
refuses every process descending from that incarnation (`consult_process`, exit
6), with any environment, and also once the consult is closed, while that
process lives; an ancestry that cannot be read is refused too. The same
registry fences the execution plane's other launches — an Epic's lead, a
summon, a revive (`execution_fence`): each writes its entry before its agent's
process starts (`corex __internal fence-exec`), so rule 0 refuses the agent and
everything under it before any record is read. Every adopted local agent is
also recorded there (`agent-<pid>-<start>.json`: its handle, role, and
process), written before the lease is committed, updated on `agent join`,
removed on release, a dead incarnation's file pruned by the pid's next
registration, so no cleanup can remove a live agent's entry: the Operator's
gate reads it beside the state directory, so an agent that points `COREX_HOME`
or `HOME` at an empty or forged directory is still an agent to it, and a
tampered registry (not a private directory of this user, or a corrupt entry)
refuses the caller. Adoption admits role `consultant` only from that
ancestry, against a receipt that is open, bound to the hook's very block,
window, session, and server, and of its harness; a `consultant` label, a join,
or a forged `COREX_CONSULT` is refused (`personal_session_pure`), and a
consult's hook never becomes personal. The receipt then names its handle,
once. Its briefing is `roles/consultant.md`: read-only and interactive, no
mail on intermediate turns, one actionable summary to its opener on a
confirmed conclusion, replies by `mail reply`, a pending or failed send
reported as such; its launch brief names the opener.

In the gateway the consultant rule comes before every generic allow: only a
verified ordinary send or reply between a placed consultant and a placed
personal agent of the same session or the same nonempty Hub key passes
(`personal_consultant_same_hub`); a consultant mails no consultant or
worker, and once its receipt is closed or its lease ends it is
unplaced, so nothing new reaches it, while what it sent keeps its send-time
provenance.

`consult close <block>` checks, holding only the receipt's lock, that the
consultant is at rest by one full snapshot of its pane, adopted or not
(`--force` skips only that); then that the block is the receipt's, still
alone in its tab, and runs the bootstrap's own process. It never names the
block to Rex, whose close cannot be conditioned on the foreground: it
checks the bootstrap's incarnation once more and sends that process
`SIGHUP`, and Rex removes the tab of a program that exits. A program that
replaced the consult or a split is therefore never what ends; the tab's
placement is read once more right before the signal. This is best effort
by decision (est9, review S2-1): Rex has no close conditioned on placement
and process, so a move, a split, or a pid reuse in the instant between that
read and the signal is the documented residual. The process counts as ended
only on proof (no such pid, or one read with another start time); a block
that stays then is reported `left_open`. Once the process is gone it departs the consultant the
receipt names (under the lifecycle lock adoption commits under) and stamps
the receipt. A refused close, or a process that does not exit, changes
nothing, and a retry finishes one that stopped halfway. Closing the tab or the
harness exiting ends a consult too: `agent collect` retires its lease, and
`consult list` shows it exited.

A launch whose Rex reply was lost stays pending and fails its op id closed
(`uncertain_binding`, naming its `receipt_id`). `consult close --receipt
<id>` or `--op-id <id>` dismisses it: under the receipt's lock, the one
`launchConsult` holds across Rex, an open pending receipt is stamped closed
and nothing is named to Rex; a tab that did open is the user's to close, and
its bootstrap refuses a closed receipt. A bound receipt is refused
(`consult_bound`): it closes by its block. The dismissed op id then replays
as a closed consult.

### Opening an Epic

`corex epic open <name> --cwd DIR [--goal FILE|-] [--asked "WORDS"] [--crew C] [--hub DIR]`
(`app.Env.OpenEpicFor`) is the whole start, so the Operator runs one command
and the user sees no steps. A personal agent links the Epic to its session's
Hub (a `--hub` it does not work in is refused); any other Operator to
`--hub`, else the default Hub, on the Rex server its agent runs on, else
`REX_SERVER`'s, else the one `rex` reaches (`whoami`); with no Hub
configured it opens unlinked (`no_hub`, exit 0 with a diagnostic). It needs a grant as `agent summon` does: a goal contract, which the lead's
brief runs (make-goal's prompt for a contract in a file, whole, so the run
ends at either of its exits, identical across every harness with no `/goal `
prefix), or the user's
own words, which become the brief when there is no contract; both may be
given. The contract is a regular file, or with `--goal -` non-blank UTF-8 of
at most 256 KB read from stdin (`EpicGoalMax`), whose digest joins the
`--op-id` request hash in place of a path.

**Grant notary.** Under the same lock, `notarize` keeps a piped contract as
`sessions/<id>/goal.md` and writes `grant.json` and `grant.md`
(`store.Grant`: `asked`, `relayed_by`, `relayed_role`, `relayed_at`, `session_id`,
`contract`, `contract_sha256`; `relayed_role` is empty for a personal agent,
`interactive` for a standalone or Desktop agent, `user` for the user with no
agent between, rendered `(personal agent)`, `(interactive agent)`, `(user)`), each `0444` and written once (`writeOnce`
links a finished temporary file into place, so a reader never sees half of
one and a second writer cannot replace it); an `--op-id` replay keeps the
first run's grant and writes only what is missing. Rex assigns the session id
in `session.create`, after the lead's command line is fixed, so its brief
cannot name these files: the lead's start notice does instead
(`grantLines`), ending with a grant receipt (`core.GrantReceipt`) and the
`Goal: <contract>` and `Grant: <grant.md> (user's words relayed verbatim by
personal <handle>, recorded by corex)` lines, and a piped
contract's brief points the lead at that `Goal:` line. Only the Epic's lead
(`sessionLead`, below) gets them, built from the stored grant record, never
from mail. The receipt lists `relayed_by`, `relayed_at`, `grant_path`,
`contract_path` and `contract_sha256` (`(none)` without a contract),
`contract_sha256_ok`, `complete`, and `asked_verbatim`: each line of the
user's words prefixed `> `, with control, bidi, and ANSI characters shown as
visible escapes (`\u202e`, `\x1b`), so no line can pose as `Grant:`,
`Goal:`, or `AMQ:`. `contract_sha256_ok` is recomputed from the contract's
bytes when the notice is composed. `complete` is true only when the whole
receipt fits the start budget and the contract checks out (a grant without a
contract has nothing to check); otherwise `asked_verbatim` is left out
entirely, never truncated, since a cut restriction reads as a wider grant,
and `next_action: corex epic grant <session_id>` tells the lead to
read the whole grant first. The receipt shows that the adapter recorded the
relay; it is not the user's signature. `EpicResult` and `SessionView` carry `goal_path` and
`grant_path`. One
`session.create` makes the Epic's Rex session, labelled with the whole name
(pane labels shorten it to their task width), with one window, the lead's
tab, left with Rex's placeholder name so it follows its agent. The lead's
folder trust is preflighted before the session exists, and its handle is
reserved and its mailbox made before the session starts it. With `--crew`, the crew is checked against the
crews found from DIR before anything is created and recorded as the session's
before the lead is adopted, so it is briefed with it: creating the session and recording its crew and
its grant run under `epic-opening.lock`, which an adoption in a session of
no policy waits for, for every Epic, since the panes' agents start as the
session is created; the lifecycle lock is taken only for the records, after
Rex created the session. Then the session is linked to the
caller's Hub, or its session with none (before adoption, so the Operator can write to the lead the
moment it is adopted), and the lead's startup is awaited (`AwaitStartup`).
The result (`session_id`, the lead's block and startup, `linked`,
`goal_path`, and `grant_path`) is printed even when part of it failed;
nothing started is torn down, and the command exits 0 only when the lead is
adopted and the Epic linked. The lead starts outside any summon chain, as
the user's own agent would: it is depth 0 in its session.

A delivery Epic (no `--crew`, or any crew but `design`) is led by an
`implementer`, on the implementer's routing (`--harness` still overrides it),
briefed to run the contract with `run-goal` (`leadBrief`; with only
`--asked`, the user's words), and the result's `lead` says so
(`lead.role`, with that agent's block, status, and handle). It runs the
contract's Slices, summons its own reviewer (`agent summon reviewer`), and
hands back. `sessionLead` lets it
do what only a lead does: the session's policy records `lead_role:
implementer` when the Epic opens and the first implementer nobody summoned
adopted there as `lead_handle`; that one records the hand-back, records the
view's narrative and progress (`epic progress`), reads its own Epic's view
and grant, takes the Operator's relay, keeps the watcher, and hears
departures, and every other implementer stays a worker.
With `--crew design` the lead is an `architect`, briefed read-only (no
`run-goal`): it seats a council of architects beside itself, drafts the
spec and goal files outside the repository, and hands them back with
`epic handback --artifact`, which `epic artifacts` lists and `epic
materialize` writes byte for byte for the linked personal agent or the
user. Materialize opens `--into` once, component by component with
`O_DIRECTORY|O_NOFOLLOW` (only a root-owned system link such as `/var` is
followed), and does every read, write, rename, and cleanup through those
descriptors, so swapping a directory on the path while it runs sends
nothing elsewhere. Into an existing directory it is a non-atomic batch
(`meta.complete=false`), and its receipt records only the files it wrote
and checked. Whatever the lead's role, its hand-back and its departure reach
the Hub's inbox alike, the gateway marks it `Lead` (`gatewayEndpoint`), so
the Operator's relay reaches it and no other agent, and the session watcher
runs its watchdog for it.

**The Epic's worktree.** A delivery Epic whose `--cwd` is in a git
repository leads from a git-slot worktree (`internal/app/worktree.go`).
`planWorktree` runs before any allocation, and in `--dry-run` too: the
repository's toplevel (`git rev-parse --show-toplevel` with `LC_ALL=C`; only
exit 128 saying "not a git repository" or "must be run in a work tree" means
outside git, and a lookup that is cancelled, times out, or fails otherwise is
an error), whether `git-slot` is installed (`Env.Slots`; none keeps
`no_worktree`), `git-slot version --json` publishing every capability of
`slotCapabilities` (`lease_fence`, `exclusive_assign`, `committed_phase`,
`exact_delivery`, `local_release`; one missing, or no answer, is
`failed_precondition` with reason `worktree_git_slot_outdated`, naming the
binary, its version, and what it lacks), and `HEAD`'s commit. Then, after
the `--op-id` lookup, `acquireWorktree` owns the slot through one record,
`epic-slots/<id>.json` (`store.SlotAcquisition`; the id is `op-` and the
hash of the op id, or `anon-` and random bytes): it is written `dispatched`
with the branch and base before `git-slot assign <branch> --new-branch
--from <base> --no-cd` runs, and `held` with git-slot's `slot`, `path`, and
`lease` once its answer is read. No envelope (killed, timed out) records it
`uncertain` and refuses `worktree_uncertain`; only a refusal that says it
changed nothing (`changed: false`) removes the record and refuses
`worktree_<code>`, and one that changed a slot with no lease (a checkout
switched, its lease mark never written) is recorded `uncertain` with the
slot it names; an exit-7 answer that attached the slot (a post-assign hook
failed), or a slot with no counterpart of `--cwd` (`worktree_dir_missing`),
is recorded held and released at once. A keyed acquisition records the
op's request hash and Rex server, and a retry of another request is refused
(`op_id_reused`, `op_id_other_server`) before its slot is read; a keyed
retry whose plan has no worktree (git-slot gone) still refuses while the
op's slot is not released. A keyed retry reads the record first: `held` resumes the slot when
`git-slot ls` still shows its lease attached (`worktree_lease_lost` or
`worktree_slot_broken` otherwise), `dispatched` becomes `uncertain`, an
`uncertain` or `kept` one refuses, and only a `released` or `ended` one asks
for a new slot. So once an assign may have run without a receipt, nothing
assigns for that op again. The keyed open holds `LockEpicLifecycle` across
all of it, as before; git-slot runs under no other lock of the adapter's.
The open runs these checks after the op id's look-up, so a refused request
writes nothing (not even a trust grant under a root) and a replay of an
opened Epic reconciles it whatever git-slot can do now; it lists Rex's
sessions for `PriorSessions` under that lock just before asking, as
before. `--dry-run` follows the same order without writing: the op record
(refused, or previewed as a replay, also when its first run created a
session it did not record and `adoptCreated` would find it, decided by
`createdSession`), then the checks, then the op's acquisition.

Ownership is git-slot's lease alone. `releaseSlot` runs `git-slot park
<slot> --lease <lease>` (detached from the caller's context, 40 s) and
records the outcome: `released` (git-slot's `data.released`, exit 7
included), `ended` (`lease_mismatch` or `not_found`: the slot is no longer
this occupancy, so nothing of a successor's is touched), `kept` (any other
refusal that changed nothing, e.g. `dirty`, `unpushed_commits`, or
`slot_broken`, whose problems git-slot names in its details and the record
and the refused close repeat, each with its command: a branch made with `git
switch -c <name> origin/main` tracks the default branch, which git-slot does
not take, until it is pushed with `-u`), or
`uncertain` (no envelope, a refusal that says it changed something, or
`internal`, `cancelled`, `git_failed`, `precondition_failed`,
`rollback_incomplete`). An open that fails after the slot is held releases
it only when Rex created no session for it: the session was not asked for,
or `session list` shows none beyond the ones it listed before asking
(`noNewSession`); the failure then says how the release went. When Rex may
have created the session, the op record and the held slot both stay. A
release never makes the open succeed or fail by itself.

### An Epic is the execution plane

Every Epic carries a durable policy (Claim C23): asking for engineering work
authorizes no later outward message, so an Epic's agents stage those for the
human, who approves them in the attended personal flow. `newEpicSession`
records `sessions/<id>/policy.json` (`store.EpicPolicy`: `session_id`,
`server`, `created_by`, `created_at`) as soon as `session.create` returns, for
every Epic, whoever asked for it; a failure to record it is reported like the
crew's, and the session stands.

What marks an Epic's agents — and a summon's, a revive's, a consult's — is the
execution fence (`/tmp/corex-fence-<uid>`, `app/fence.go`), not a variable:
each launch runs through `corex __internal fence-exec <kind> <id> -- <cmd>`,
which records its own pid and start time under the launch's kind (`epic`,
`summon`, `revive`, `consult`) and then `exec`s the command in place. A
command descending from that process is refused `execution_fence` (a consult's
bootstrap keeps `consult_process`) before any record or seat is read, whatever
its environment says (`env -i` included) and whatever state directory it
points at. A fence entry whose process exited fences nothing, so no cleanup is
needed.

- `epic open` fences the lead's command (`FenceEpic`).
- `agent summon`'s start and resume and `epic revive` fence every target
  (`FenceSummon`, `FenceRevive`), a personal agent's included: the fence is
  the execution plane, not a lane.
- `consult open` fences the consultant's bootstrap (`FenceConsult`).

No environment variable is a marker: a variable a caller can unset or forge
says nothing about who the caller is. The records say (the seat order,
above), and the fence says. The private-Rex test (`internal/e2e/restart_test.go`)
probes a guarded command in a fenced pane's tool shell and reads the refusal's
reason there.

### Amending a grant

A running Epic's grant changes only through an amendment (`app/amend.go`,
`store/revision.go`); mail steers within it and never widens it. One command,
`epic amend <session> [--goal F] [--asked W] [--release "<item>=<target>"]
[--base-revision N] [--op-id ID]`, and who runs it decides what it does. The
seat is derived (`Authorize`, `CapEpicAmend`), never a role's name.

The control plane amends in one phase: the user's own shell, a seat of the
Hub (a personal agent's pane linked to it, or a registered endpoint), or the
Coordinator that holds the project. It reads the head, and passes it back as
`--base-revision N`: under `epic-lifecycle.lock` a head that moved is refused
`stale_base` with nothing recorded, the contract is checked (`contract_drift`
when a words-only revision's contract moved), and the next revision
`grants/r<K>.json` (with its `.md` and its contract snapshot `.goal.md`) is
notarized, chained to the one before by digest, with no `Approval`: the
chain's link says `approved_via: control_plane`. The revision records who
relayed the user's words (`relayed_by`, the seat) and the words verbatim; the
Hub's inbox keeps it as an external input of the Epic
(`amendment:<session>:r<K>:approved`), and the lead is mailed a pointer to the
head as the lead reads it ("r<K> or later; read the current head"), never an
instruction to use the revision that triggered it. A revision's notice is
delivered once: its record (`grant-notices/r<K>.json`) carries the delivery
token the message carries, a sender that does not know whether amq took the
message finds it under that token in the lead's own mailbox (every box of it:
the lead addresses the notice to itself, and amq may deliver into the inbox
before it writes the outbox copy), and a lock on the record keeps two senders
from mailing it twice. A mailbox that cannot be read is no proof of absence,
so the notice is not sent again on that answer. A revision the grant has
moved past sends no notice.
No request `am-N` is made. A replacement contract must have GOAL and DONE WHEN
and name the contract it replaces in `supersedes:`, and its bytes are
snapshotted at once. Its sections are GOAL, CONTEXT, OUTPUT, BOUNDARIES, and
DONE WHEN; the deliverable is declared as `OUTPUT: <artifact|commit|branch|
review> [base <full-ref>]`, and a `SCOPE:` or `MODE:` line is refused with
the line it becomes.

Any other admitted Operator only asks: the same command, from a caller that is
no seat of the Hub, keeps a request `am-N` in the Hub (numbered per Hub,
stored under its Hub's directory hash, immutable, named by its
`proposal_sha256`), which grants nothing. Requests on one base that ask for
the same change (the contract's normalised digest, its releases, and its
words) coalesce into one, and the request rings the Hub once; the coalesced
caller's op id is bound to the request it joined, so replaying it answers that
request and other input under it is `op_id_reused`. What became of a request
is one decision, `requestDecision`: a recorded outcome stands (it is written
once and never changes), and until one is recorded the verified revision
immediately after the base the request was pinned on decides it (an approval
revision names its `am-N`, a direct revision answers the one request whose
delta it carries, the rest of that base are void `stale_base`); a revision
that does not verify, or a later revision, decides nothing. The commit, the
sweep, a close, a drop and a replay all record that decision the same way
(`recordRequest`: the outcome, then the Hub inbox row, each once), and the
projection of Epic state reads it too. A request or a
revision after a close began (`closing.json`, written before the kill) is
refused `epic_closed`; a close voids every pending request. `epic amend
list|show|drop` read and drop requests.

Every reader of the grant (`epic grant`, `epic show`, `epic list`, the
cockpit, the lead's start notice and receipt) names the head revision;
`epic grant` also reports whether the chain verifies (`chain_ok`), and a chain
that does not makes the start receipt incomplete. A revision kept by an
earlier version carries its `Approval` and its route (`approved_via`,
`approved_by`, `approved_words`), and `Revision.Markdown()` is compared with
every kept revision byte for byte: rewording it would break each chain the
user approved.

`epic handback` refuses, before it records anything or rings the Hub, a
hand-back declared against a revision below the head, or undeclared once the
head is above r1 (`stale_grant`, naming the head's revision and digest).
`epic close` refuses a hand-back an amendment left below the head
(`stale_hand_back`, which `--force` does not pass), and a hand-back the
lifecycle lists but that was never stored (`hand_back_unpublished`). The
check runs again in `finishClose` under the lock before the fence, so a keyed
close retried after an amendment is held to it too; past the fence a new
hand-back is refused (`epic_closed`), so the one the close checked is the one
it closes on. `formal/epic-lifecycle` (`EpicLifecycleGrant.cfg`) checks that
the head only moves forward, one commit per base, a committed request is
never void, and nothing commits after a close began.

### Stopping an Epic's work

`corex epic stop <session_id> [--hub DIR] [--dry-run]` ends what an Epic's
agents are doing and keeps the Epic (`StopEpicFor`; who may close it may stop
it). It first records the stop (`sessions/<id>/stopped.json`), then, under
each pane's inject lock, presses the harness's interrupt key (`escape`) in
every pane whose agent is in a turn, again while the turn goes on, three times
at most. A permission or question dialog takes the key as a refusal, which
ends the turn; a trust dialog and a prompt take none, and an agent whose
activity nothing tells takes one. While the stop stands, no doorbell is typed
into the Epic's agents (`epic_stopped`, a deferral the stuck check never
reports) and no hook tells them of mail (`admitMail`; Pi's watcher would start
a turn with it), so mail on its way does not start the work again; it waits
unread and unannounced.
The next message to the lead (`hub send`, `hub reply`) ends the stop once it
is mailed, and its mail opens with a line that says so: what the user asked
before the stop is cancelled unless this message takes it up again. A stop and
a message take turns (`LockEpicStop`), so the later one decides whether the
stop stands. A prompt typed in the lead's pane ends it too; one that arrives
while the Epic is being stopped is interrupted with the rest. A stop outlives
a Rex restart, and `epic revive` keeps it (*After a Rex restart*). An Epic with no
live lead is refused (`no_live_lead`), and a turn that did not end exits 5
`still_working`, with the stop standing.

A stopped Epic shows as `stopped: true` in `epic list`, `epic show`, the
panel's Epics, and the result of `epic revive`; with no stop standing the field
is absent. The record alone decides it (`store.EpicStop`), for these readers as
for the doorbells, from the stop until the message or prompt that ends it.
`epicMarks` reads it at each `epic list` and `epic show`; a `view.json` never
says. `lifecycle.state` does not change: it says how far the Epic
got (`opened`, `hand_back`) and never moves back, and a stop comes and goes. In
text the two are one word group, `opened (stopped)`. An Epic closed while
stopped keeps `stopped` beside `closed` in the JSON, since nothing started it
again, and is only `closed` in text.

### Interventions, the claim, and the delivery slot

What asks a seat of an Epic is kept as an intervention of its state
(`store.Intervention`, `corex epic state`): `epic ask`, `epic attention`,
amendments, hand-backs, a stall or standstill, a departed lead, a fault of
its turns. An occurrence is open until the answer to it resolves it: a
`hub reply` naming its entry, an amendment approved, dropped, or void, a
newer hand-back superseding the one before, the Epic's close.

An occurrence id (`kind:occurrence`) is unique within its Epic alone: every
Epic's first hand-back is `hand_back:1`. The Epic's session and the id address
an occurrence, so `hub claim`, `hub escalate`, and `hub delivery` take
`--session <epic>` and look at no other Epic (`no_intervention`,
`epic_not_linked`). Without it the id must be held by one Epic of the Hub: an
id several hold is refused `several_epics` with the holders in
`details.candidates`. Every holder counts, also one that resolved it and a
closed Epic, which keeps its Hub: the one still open is not known to be the one
the caller read (`occurrenceOf`).

An `owner_then_human` occurrence opens with a claim offered to its owner,
pinned to the owner's seat and its binding (a pane agent's incarnation, an
endpoint's generation and Hub); with no live owner it enters the human queue
at open, as a `human_only` occurrence does at once. The owner takes it up
with `corex hub claim <occurrence> --session <epic>`: a missing offer is no authority
(`no_offer`), another seat's claim is `claim_not_yours`, another binding of
the endpoint `stale_generation`, another process of the handle
`stale_incarnation`, a live claim of another `intervention_claimed`. A claim
is a lease: its holder renews it, and once it ran out, with no escalation
trigger fired, another seat takes the occurrence over under the next work
epoch. The occurrence binds the turn the owner takes it up in
(`InterventionTurn`: handle, seq, incarnation); that turn ending with the
occurrence still open escalates it, and the end of any other turn does not.

An escalation commits in one transition in place of a claim, whichever
observer meets it first (the sweep, a contending claim, or the answer): `hub
escalate`, a route proving no owner, the owner's binding departing or being
bound again, the end of the bound turn, or the ceiling (`hard_deadline`: 30
minutes from open, never extended). It enters the occurrence in the human
queue (`escalated_to_human`), advances `work_epoch` (so the epoch the claim
before held is stale), clears the claim, attaches a factual handoff (the
hand-back the occurrence was opened on, its digest and revision, the reason),
and chooses one slot from the endpoints that can be told.

The delivery slot is one endpoint's begin, then its outcome (`corex hub
delivery`): the slot is chosen, not sent. It carries a random selection
token, and the endpoint's begin is a compare-and-swap on the selection it
read from `epic state` (a slot chosen again since is `delivery_slot_moved`,
one that is no longer eligible `delivery_not_eligible`), then `--state
accepted --ref <id>` or `--state uncertain` says what became of the delivery.
A slot that tells nobody in time leaves the entry to the desktop (When the
desktop does).

### Claiming the delivery

Landing an Epic's verified hand-back onto `origin/main` is one Control-Plane
seat's claim on it (`corex epic delivery-claim <session> --expected-seq <n>
--expected-digest <sha> [--work-epoch <n>] [--op-id <id>]`; `app.DeliveryClaim`,
`store.DeliveryPublication`), taken under `epic-lifecycle.lock` before
anything leaves. The user's shell, a pane's personal agent of the Epic's Hub, and a
registered endpoint seat of it may claim; no other Operator may.

Under the lock the claim reads the Epic's lifecycle first: no lifecycle is
`no_epic`, a closed Epic `epic_closed`, one whose close began (`closing.json`)
`epic_closing`, refused before the hand-back is judged at all. Then the
grant chain must hold (`no_grant`, `grant_chain_broken`), and the contract
its head notarized must still match the digest recorded: a contract that
moved on disk since is `contract_drift` (the check `grant_read.go` makes,
not the chain's own). The pin is required: a claim that names neither the
hand-back's seq nor its digest is `hand_back_pin_required` (both flags are
required on the command). The hand-back the claim names must be the
published one (`hand_back_mismatch` for another, `no_hand_back` for none),
and it must have been verified against the grant's head (`stale_hand_back`,
naming `head_revision` and `hand_back_revision`). An automated seat names the work epoch it claims
under, the Epic's `work_epoch`: one monotonic token on the state record that
every escalation of any of its occurrences advances in the commit that
escalates it (the highest an occurrence reached, for a record an earlier
version wrote), so a claim taken under the epoch before any escalation is
`stale_work_epoch`, whichever occurrence escalated. Without an epoch the
claim is `work_epoch_required`; the user's own shell may omit it and takes
the epoch as it stands.

The delivery is one field of the Epic's state record (`store.DeliveryPublication`,
committed under `epic-state.lock` with the Epic's other transitions), and it
separates what may be revoked from what may not. The claim
(`claim_state` held, voided, or done) freezes the grant head, the hand-back,
the work epoch, and the ownership (`owner_rev`, `epic_seat`) it was taken
under; a held claim that no longer names what stands is void, and the
authority-revoking events — an escalation, an amendment, a new hand-back, a
takeover, the close — void it in the same commit as the event. The
publication attempt is separate, and each is named by its own token: the
claim by `claim_id` (fresh on every claim) and the attempt by `attempt_id`
(fresh on every intent). `intent` is the durable pre-dispatch intent
(revocable — no external effect is possible from it, and it is dropped when
the claim is voided) and names the claim it is taken under (`claim_mismatch`
for another claim's token); `dispatched` is the dispatch fence written before
the publishing adapter makes its external call, for the attempt the caller
names alone (`attempt_mismatch` for another; one dispatch right per attempt:
dispatched is reached from intent alone and never re-entered,
`publication_unreconciled`); and the remote's authoritative outcome
(`accepted` or `rejected`, recorded whatever the claim's state, even after an
escalation or a close won, and for that attempt alone — a late receipt of an
earlier attempt settles nothing) moves it to `landed` or `not_landed`. A
retry of the same delivery key and the same op id is another attempt with its
own token. While an attempt is unresolved (`intent` or
`dispatched`) no claim is admitted (`publication_unreconciled`), and a
dispatched attempt keeps the `publication_in_flight` reservation up across
the claim's invalidation until its outcome is recorded. A landed delivery
records its identity (revision, hand-back seq and digest) durably, and that
identity is never claimed or dispatched again in any epoch
(`delivery_landed`). Reconciliation clears the attempt slot and the
reservation once nothing is in flight. The external call and its network
I/O are the publishing adapter's alone.

The claim's claimant drives those transitions through the CLI the publishing
adapter runs: `corex epic delivery <session> --state intent --claim-id <id>`
writes the intent and returns its `attempt_id` (a retry with the same
`--op-id` under the same claim replays that attempt, `attempt_in_flight` for
another intent), `--state dispatched --attempt-id <id>` writes the fence, and
`--state accepted|rejected --attempt-id <id>` records the remote's outcome.
Only the claim's own claimant at the binding the claim names writes the
intent and the fence (`claim_not_yours` for another seat, `claimant_gone`
when that binding closed — the claim is voided in that commit); the outcome
asks nothing of the claimant's binding — the seat's authority over the Epic,
its Hub's scope over the Epic's lifecycle, and the attempt's token — so an
adapter that lost its record can still record what the remote answered after
a close or a voided claim. Every publication act carries that Hub scope: a
seat of a Hub acts on its own Hub's Epics alone (`refused`), while the
user's shell, which is no seat of a Hub, is not held to one. Each act
answers from the record its own commit left, never from a read after the
lock is released: a retry that begins the next attempt the moment a receipt
commits does not change what the receipt answers. `app.DeliveryReconcile` and
the Hub's sweep apply the record's reconciliation transitions.

A claim is taken at the claimant's binding: a channel seat's endpoint
generation in its Hub (the seats lock is held across the commit, the way
`ClaimIntervention` holds it), a pane seat's agent incarnation, revalidated
inside the commit as it was resolved (`stale_generation`, `stale_incarnation`);
a claim whose claimant's binding closed is void. The claim names the owner
revision it was taken under, so an Epic that changes hands and comes back to
the same seat is not the same ownership: the claim of before is void and is
never replayed.

While a claim stands the publication is in flight: a second claim is
`publication_in_flight`, naming the claim's `owner` and `op_id`, and the same
request under the same `--op-id` replays — the claimant's own, at the same
seat, handle, and binding: another authorized seat submitting that `--op-id`
gets `publication_in_flight`. An amendment, a new hand-back, or a takeover of
the Epic leaves it naming nothing, and the delivery is claimed again on what
stands. `formal/epic-lifecycle` (`EpicLifecycleDelivery.cfg`,
and its rework variant) checks the claim, the attempt, and the reservation
against the interleaved amend, hand-back, escalation, and close.

### Closing an Epic

Nothing closes an Epic on its own: a hand-back can leave items only the user
can act on, and a killed session's screens are gone for good. The end has two
phases. The Epic's lead records its final report, whole, with
`corex epic handback TEXT|@FILE|-` (`app.Env.RecordHandBackWith`: a live
lead (`sessionLead`) placed in a session only, a non-empty body of at most 256 KiB,
refused rather than cut). It is written atomically to
`sessions/<id>/hand-back.json` (`store.HandBack`: `by`, `at`, `body`,
`seq`, `digest`, and with `--grant-revision K` the
grant revision its lead verified DONE WHEN against, checked against the
head revision under the lock (`stale_grant`, `grant_mismatch`, `chain_broken`) and folded into
the digest; absent, it counts as r1), replacing the one before only once the Epic's lifecycle
lists both (below; a lifecycle that cannot be written keeps the stored one
and fails the command; a report whose store fails after the lifecycle listed
it is stored when the same report is recorded again, under its `seq` and
`at`),
and the view carries it uncut as
`hand_back`. `digest` is `sha256:` of the body with CRLF made LF and the
surrounding blanks trimmed; the same report recorded again leaves the stored
one as it was, `at` included, so the Hub's inbox (below) does not keep it again, and a new
one takes the next `seq` (a file from before `seq` counts as the first). Under
`epic-lifecycle.lock` the hand-back is also listed in the Epic's lifecycle
(`hand_backs`: `seq`, `digest`, `by`, `at`; one entry per `seq`, the stored
hand-back backfilled when an earlier failure left it out), which numbers
the hand-backs: a new report takes the `seq` after its latest, and a `seq`
never changes its digest. The lifecycle moves to `hand_back`:
every `epic show` read puts the stored one in place in memory, so it is
whole the moment it is recorded, and the session's pulse marks its author
with the hand-back's time and digest (`core.PulseMember.HandBack`), so the
watcher's next rebuild writes it into `view.json`. Under the same lock it is
kept in the Hub's inbox as `handback:<session>#<seq>` (`noteHandBackInHub`)
only once the report is on disk, and once for each new one; the lock
released, the entry rings the Hub's personal agent (`ringHub`). The lead's
task (its pane label) signals nothing. The personal agent reads
`hand_back` and closes the Epic as the Hub's standing instruction says, or,
with none, asks the user (or the user reads it in the Hub's inbox). On those words the Operator runs
`corex epic close <session_id> --asked "WORDS" [--hub DIR]
[--force]` (`app.Env.CloseEpicFor`):

1. Guards, before any effect: the caller is the Operator, the user's words
   are given, and the Epic is one it may close: for a personal agent, one
   linked to its Hub or session; for any other Operator, one the records
   know (its lifecycle, a link, or an Epic policy; `not_found` otherwise),
   never a Hub's session, and with `--hub` one that Hub's lifecycle or a link
   names (`hubAuthorizes`). Unless `--force`, every live agent of the Epic whose role a close
   waits for (`RoleCaps(role).Unrest`) must be at rest (its program status `idle`, `done`, or
   `error`) and hold no waking unread mail (non-urgent passive mail never counts;
   specifically for `epic close` — not `agent retire` or `consult close` — frozen
   unread mail in a stopped Epic (`stopped.json`) and unread mail on an idle
   agent with a matching current-turn `TurnError` (`te.By == turnKey(rec)`, a
   scoped close-policy override under which unread mail is ignored by the close
   check and left undrained; AMQ mailbox cleanup keeps mail-bearing handles)
   do not hold `not_at_rest`); one working, blocked on a dialog, holding a draft, or
   reporting no state (which cannot be told from working) is named in the
   refusal, and so is a Claude Code agent at its prompt whose status says
   commands of its last turn still run, which a close would kill (it can also
   say `done` over a command an earlier turn started; that one is not seen). An agent whose block Rex no longer has is not in the way.
   Once closing is authorized (`--asked` / Hub standing instruction), Operators
   and Coordinators need no separate user confirmation to add `--force` for
   stopped, wedged (`turn_error`), or superseded Epics after checking `epic diff`
   (`--force` leaves kept slots intact on `epic list` and never bypasses
   `--hand-back` or grant-revision fences).
   Unless `--force`, the Epic's worktree must be releasable too (`checkSlots`,
   `slotCheck.refusal`): `git-slot park <slot> --lease <lease> --dry-run`
   answers, by the rules of the park in step 6, and a refusal of its
   (`worktree_<code>`) or no answer (`worktree_unchecked`) refuses the close,
   with `path`, `branch`, and the `dirty` and `unpushed` counts. corex's own
   counts do not decide: they call a squash-merged commit unpushed. The dry
   run has the 2 min git-slot gives any command, since it reads every
   submodule; git-slot ends it itself, and the refusal says that it was the
   time limit. The close's own 30 s (`CloseRequest.Within`) begin after it. It
   fetches nothing, and is asked before the lifecycle locks, so work that appears after it is left to the
   park, which keeps the slot. It is asked only once the records say the
   caller may close the Epic (`checkWorktree`), and never for a close already
   done. A slot with no lease, or whose lease a successor holds, is not in
   the way. A close that began earlier (its op recorded, or `closing.json`
   written) and did not finish is refused over it too while Rex still shows
   the session, since its kill may have failed; with the session gone it
   finishes. Rex is asked that before the locks too. `--dry-run` runs the same check and previews the
   release as `would.slot_release`.
2. Under the lifecycle lock, `rex session kill` ends the session first, so a
   kill that fails leaves every agent live with its waker; a session already
   gone is not an error. The lock keeps the session's watcher and the dying
   agents' `SessionEnd` hooks from parking them first under another reason.
3. Each live record of the session is released, `DepartReason`
   `epic_closed`, unfinished; once the locks are released its waker is
   retired, its window notes cleared, and the departure finished
   (`finishQuietly`). No departure notes or mail are sent: everyone they
   would reach was in the session just killed. A closed Epic is never
   revived, so its handles (those departed `epic_closed`, and its peers
   retired earlier) then leave the amq root (Roster retirement, below) and
   their identities go: a conversation of it resumed later is a new agent.
   `sessions/<id>/view.json` stays.
4. The link is removed, so a close that failed before this is finished by
   running it again: its guards pass on the same link, and the agents left
   live are parked then.
5. The Epic's lifecycle is recorded `closed`.
6. With the tombstone durable and every lock released, `closeSlot` releases
   the Epic's worktree (above, "The Epic's worktree"). Under
   `epic-lifecycle.lock` (`closedEpicSlots`) it finds every acquisition
   whose `session_id` is the Epic's, or, when its open died before recording
   it, whose lead handle and launch the Epic's lead was first adopted with
   (`launchReceipt`, read before the roster's identities go); such a one is
   stamped with the session. The open writes the session on its
   acquisition as soon as Rex answers, before the session's policy; no
   policy's or op record's open op id ties a slot to a session, since a
   replay, or a close that bound a creating op by its label, writes those
   too. A held,
   kept, or uncertain one with a lease is parked under that lease with no
   lock held, so a slot given to a successor since is refused (`ended`) and
   never parked; the answer is recorded under the lock again
   (`settleRelease`) only while the record holds that lease and is not
   released or ended (a proven release replaces `ended`), so a late answer
   of a concurrent close never undoes a newer one. One already released or
   ended is reported as it is. `CloseResult.slot` (`EpicSlot`) reports it, the one not released
   when there are several. This runs on every close that ends with the
   Epic closed (a new close, an `--op-id` replay, a close of an Epic closed
   already), so a release kept or left uncertain is retried by closing
   again; it never changes the close's result or exit. A kept slot's
   `EpicSlot.worktree` (`WorktreeStatus`) counts its dirty paths and
   unpushed commits, read after the park with a 10 s bound, and its
   `next_action` names `corex epic diff <session>` (`app/epic_diff.go`),
   which reads every Epic worktree not yet released in the Operator's
   `epic list` scope without writing: `git status --porcelain=v1 -z`, the
   commits on HEAD no remote-tracking ref reaches (with none, those not in
   the acquisition's base), and `git diff --stat`/`--numstat` (and with
   `--patch` the patch) against the base, with `GIT_OPTIONAL_LOCKS=0`,
   `--no-ext-diff`, `--no-textconv`, and no fetch
   (`GIT_NO_LAZY_FETCH=1`: a partial clone's missing object is an error),
   in a `safegit.View` (*Git in repositories an agent writes*, below). A
   submodule's own changes are read in a View of that submodule, never by
   the git that git starts inside it, and marked in the patch and the stat as
   git marks them (`-dirty`).
   The unpushed count is `git rev-list --count`, exact however many the
   list shows. Before and after reading a worktree it asks git-slot
   (`ls`) whether the slot is still attached under the acquisition's lease;
   a slot parked and assigned again, or one whose lease cannot be checked,
   is reported (`worktree_lease_lost`, `worktree_lease_unchecked`) without
   any of its files. It never runs in `epic list`'s path or under a lock.

### Git in repositories an agent writes

The Operator's commands read repositories the Epic's agents can write:
`epic open` asks one for its base, `epic diff` and `epic close` read a
worktree, and `internal/delivery` rests a push on one's history. A
repository's `.git/config` can name a program for almost everything git does
(filters, diff and textconv drivers, hooks, an ssh command, `upload-pack`, a
credential helper, `gpg.program`), and its object store can hold a
commit-graph that gives a commit parents it does not have. `internal/safegit`
is the only place the adapter starts git, in two forms:

- `Command`, for plumbing that reads objects, refs, and paths, or writes
  objects. What it could still run or believe is a fixed list, turned off by
  name: the hook directory, fsmonitor, the untracked cache, the commit-graph,
  grafts, replace refs, a lazy fetch, and any transport git does not
  implement itself (`ext::`, a `git-remote-*` helper).
- `View`, for what reads the work tree, writes a ref, shows commits, or talks
  to a remote. The name of a driver or of a configured hook
  (`hook.<name>.command`, which `core.hooksPath` does not turn off) is the
  repository's to invent, so no list of overrides is
  complete; git is instead given a private common directory
  (`GIT_COMMON_DIR`) that links the real objects, refs, and
  `info/exclude` and `info/attributes`, with a copy of only the settings that
  describe data (`describesData`: object format, line endings, sparse
  checkout, remote URLs). The repository's configuration is never read, so
  changing it while git runs gains nothing. `OpenBare` is the View
  `internal/delivery` commits its ref transaction in: a ref is locked and
  changed in the repository itself, through the links.

A work tree is where its `.git` is (`TopLevel`), whatever directory
`core.worktree` names, and `epic diff` and `epic close` read a slot only while
it is the top of its own. `internal/delivery` refuses a repository with a
graft or shallow file, and the git that then walks the graph reads neither, so
one that appears in between changes no ancestry.

The user's own configuration applies in both, `includeIf` rules for a
remote's URL included, so an ssh key chosen per account still is. What a
repository alone configured is not: with `core.sshCommand` only in
`.git/config`, the base is asked for with the user's ssh, and falls back to
HEAD with its reason when that fails; a file only a repository-local filter
cleans can show as changed. git-slot is a program of its own, and what it
runs in a repository is its own decision.

### Epic lifecycle and op ids

An Epic a client program opened for its user (`EpicRequest.OpenedBy`) keeps
that in `sessions/<id>/origin.json` (`store.EpicOrigin`), which `epic list`
and `epic show` report as `opened_by` (`acp`), absent for every other Epic.
It is a file of its own because an older corex rewrites `lifecycle.json` and
`policy.json` whole and would drop a field it does not know. Such an Epic's
lead starts in the given directory itself (`no_worktree: the client's own
directory`), and its brief (`clientBrief`) says its user sees only its
questions and hand-backs.

`sessions/<id>/lifecycle.json` (`store.EpicLifecycle`) records an Epic at
its explicit edges: `partial_start` once `session.create` returned,
`opened` once the lead is adopted, `hand_back` for each hand-back, and
`closed`. A state never moves back (`EpicLifecycle.Advance`), so a
reconciliation that sees the lead adopted after a hand-back changes
nothing. It also holds the Epic's name, physical directory, crew, the
personal agent that opened it, the op ids that opened and closed it, and
the verified hand-back pin (`closed_hand_back_seq` and
`closed_hand_back_digest`) when the Epic closed with `--hand-back <seq>`
(omitted on unpinned closes and pre-upgrade tombstones).
Its writers hold `epic-lifecycle.lock`, taken before the lifecycle lock
wherever both are held. These records are written at the edges; what Rex
shows is read live.

`epic open --op-id ID` and `epic close --op-id ID` each keep an operation record,
`epic-ops/<kind>-<sha256(ID)>.json` (`store.EpicOpRecord`), whose
`request_hash` is a SHA-256 of the request's identity as JSON, named by its
target rather than by who asks, so any Operator of the same Hub replays it:
for an open, the Hub directory it links to (with no Hub, the personal
agent's session key), the name, the symlink-resolved directory, the goal
path, the user's words, the crew, and the harness, and beside the hash the
`project` the Epic was opened for (a retry that names none keeps it, whoever holds
the project by then; one that names another, or comes from another project's
holder, is refused as another hash is); for a close, a personal
agent's Hub (its session without one) or for any other Operator the Hub the
Epic's lifecycle records, the Epic's session, and `--force`; for a revive,
the Epic's session and its lifecycle's Hub. A record with another hash
refuses the op id (`op_id_reused`), and is left as it is: the hash must be
equal. A record written before v0.27 under the identity that named the caller
replays only where that hash equals the current one (a request of a
personal agent with no Hub); otherwise its retry refuses with no effect. A new
op id is a new request, so the operator checks what the old op did before
using one. An open op found on another Rex server than the run reaches is
refused (`op_id_other_server`), never reconciled there; a close op keeps the
Hubs its Epic's lifecycle and links proved when it was recorded
(`hub_dirs`), which a retry's `--hub` is held to after the unlink.

- **Open.** The op record is looked up under `epic-lifecycle.lock`, which is
  held through `session.create` until the new session and its lead's block are
  recorded (`partial_start`; the record's key for the block is `orchestrator_block`), and released before any wait, so two runs of
  one op id create one session between them. Before `session.create` the
  record is written as `creating`, with the Epic's `name` and
  `prior_sessions`, every session Rex listed then, so no failure after it
  leaves a session that no record can lead back to. A `session.create` that
  fails with Rex listing no session it did not before created nothing, and
  its record is removed; with any doubt it stays. A retry of a `creating`
  record (`adoptCreated`) looks for the session the first run created: the
  one Rex lists now and did not then, labelled with the Epic's name,
  holding one lead block (by its label's role, `epicLead`: `implementer`,
  or `architect` for a design Epic),
  and not another open's Epic (named in that op's record, or in a lifecycle
  an open wrote; one only a hand-back wrote says nothing). Found, it is
  recorded (`partial_start`) and reconciled as below; none means Rex created
  nothing, and the retry creates the session, once. Two such sessions, one
  that is not shaped like an Epic, or one that another `creating` op of the
  same name could have created too (its `prior_sessions` lack it) are
  reported, and nothing is claimed or created; every op record is read for
  this, and one that cannot be is an error. A retry of a record that names its
  session starts nothing (`reconcileOpen`): a session Rex no longer has, or
  an Epic already closed, is reported; otherwise it records the delegated
  policy and the crew if the first run could not, links the session again, awaits the lead, and
  moves the lifecycle on (`"replayed":true`). Rex lets a session carry no
  marker of its own, so the label and the blocks' roles are the evidence; a
  `session.create` the server completes only after the retry has listed its
  sessions is still not seen.
- **Close.** The op record is looked up before the link, because the run
  that wrote it may have removed the link before it died. A new close writes
  it (`closing`) once its guards and the busy check pass, under both locks,
  before the kill, with the Epic's server; a retry by the same personal
  agent for the same session finishes the kill (a session already gone is
  not an error), the parking, and the unlink, and records `closed`. A close
  without an op id, or under an op id never recorded, of a session not
  linked stays refused.

The session's watcher, with no lead live, exits on its
own. A direct session the user started is never an Epic to close.

### ACP clients: `corex acp`

`corex acp [--dangerously-skip-permissions]` is an [Agent Client
Protocol](https://agentclientprotocol.com) v2 agent on stdin and stdout
(`internal/acp`; JSON-RPC and the v2 types are the `experimental/v2` package
of `github.com/caelis-labs/acp-go-sdk`). Any other version gets the protocol's
version error. A client sees one agent; behind it a session is an Epic.

| The client | corex |
|---|---|
| `session/new` | records the session and its `cwd`; nothing starts |
| the first `session/prompt` | opens the Epic in `cwd` with the prompt as the user's words (`OpenClientEpic`), or with the goal contract the prompt names by its absolute path: a file with a `DONE WHEN:` line, of which it takes one |
| a later prompt | goes to the lead (`SendToLeadFor`), as the answer to a question still open, else as more work or rework |
| `session/cancel` | `StopEpicFor`; prompts not delivered yet are dropped; the Epic and the session stay, and the Epic shows as `stopped` until the next prompt |
| `session/close` | `CloseEpicFor` with force; the session can still be resumed to read it |
| `session/resume` | the session as it is now, its conversation first with `replayFrom: start` |
| EOF, a signal | stops no agent; prompts already accepted are still delivered, for up to 60 s |

The first prompt gives the session its title, and the prompt that opens the
Epic, the same one unless that failed, names the Epic and its Rex session
(`title`): the prompt's first line that says something, without its Markdown marks (a
heading's, a quote's, a list item's, emphasis, code, links) and cut to 60
characters. A prompt of marks alone keeps them, so no name is empty. The lead
is told the prompt as it was sent. The first prompt's open takes the title the
session recorded, not one made again, because the name is part of what its op
id names and a corex that made titles otherwise may have begun it.

A turn is `running` from a prompt to the hand-back, whose text is the agent's
last message, then `idle` with `end_turn`. A hand-back made before the lead
read the latest message (`UnreadAt`, from amq's unread box and receipts) is
told, and the turn goes on. A question (`epic ask`) is an agent message with
its numbered choices, `requires_action`, and an `elicitation/create` form of
one text field; a number answers as that choice (`PickedChoice`). The form's
`_meta.corex` has the same as data: `question`, without its choices, and
`choices`, each a `const` (the number that answers it) and a `title`. They are
no `enum` and no field of their own: the user's own words answer too, and a
client that settles a form by one answer could not show two fields. A client
that declines ends the turn: the lead is told nothing, the question stays
open, and the next prompt answers it. A client without form elicitation gets
the message and an idle session. An Epic whose lead left, or whose turn ended
in an error, ends the turn with `error`.

What failed is told in words and as data, corex's own `code` and `reason`,
either left out where there is none: in `error.data` of a refused request and
of the `idle` state, and in `_meta.corex` of a notice and of the message that
says that a prompt was not delivered. The `reason` of a lead's failed turn is
the inbox subject (`lead_departed`, `lead_turn_error`, `lead_turn_limit`), with
no `code`.

A client is shown one projection (`timeline`, `settle`) of two records: the
session's own (`acp/sessions/<id>.json`: its prompts, their idempotency keys
and how far each got) and what the Epic's Hub inbox kept since. Live updates
and a replay come from the same code, under the same message ids, so a resumed
client sees what one that stayed saw. A prompt is answered once it is
recorded; what cannot be delivered now (no Rex, an untrusted directory, no
live lead) is refused before that, and its key stays unused. Every request
corex makes of itself has an op id made of the session and the message
(`acp:<session>:<message>`), and a session delivers one message at a time
across processes (`LockACPDelivery`), so a retry, a crash, or a second client
opens no second Epic and sends nothing twice.

The Epics belong to the default Hub, or, where the user has none, to a
directory of corex's own (`ACPHub`), since an inbox belongs to a Hub. A
personal agent that starts `corex acp` needs a Hub (`no_hub`).

corex advertises no optional capability: no MCP servers, system prompt,
images, modes, or tool calls. Trust stays as it is: a directory the user never
trusted fails the first prompt with the `corex trust grant` to run.

### Reviving an Epic after a Rex restart

A Rex server restart, or a reboot after which Rex restores its sessions, keeps
an Epic's session, windows, and block ids and kills every process in them:
each block comes back as an idle login shell, and `rex whoami` reports a new
`instance_id`. The adapter's state survives whole: `lifecycle.json`,
`policy.json`, `crew.json`, `grant.json`, each handle's identity (kind, role,
task, `sessions` with the current conversation last, model, effort,
`delegated`, `cwd`, fence, last placement), and the dead agents' leases,
which still name the old `server_instance`. `corex epic revive
<session_id> [--asked "WORDS"] [--timeout 90s] [--op-id ID] [--dry-run]`
(`app.Env.ReviveEpic`, `internal/app/revive.go`) puts those conversations back
in their own blocks:

1. Guards, before any effect. The caller is the Operator (`ResolveOperator`),
   a personal agent only for an Epic linked to its Hub or session
   (`personalLinked`); anyone else is refused. The
   session has a lifecycle (`not_found` otherwise) that is not `closed`
   (`conflict`, `reason: epic_closed`: a closed Epic is never revived), and Rex
   still has it (`not_found`, `kind: session`). An op id already recorded for
   another request (another session or caller) is `conflict`. A live run
   holds `epic-lifecycle.lock` from this check until every pane is written, so
   a concurrent close cannot kill the session in between.
2. Reconcile. A live run collects the Epic's records first, so a lease whose
   process died or whose server instance changed is released as the watcher
   would (`agent_gone`). amq's retire of a dead agent's waker may never
   return, so that gets at most `reviveCollectFor` (5 s) and a quarter of the
   command's time; a lease still held then is released without it, its
   departure left unfinished for the resumed agent's adoption or a later
   collection to see to the waker (`releaseDead`). An agent Rex could not tell
   of in that time is asked about again, and one it still cannot tell of fails
   the revive before anything is started. A dry run writes nothing
   and reads each such lease as the departure collection would record
   (`wouldPark`).
3. Select (`reviveCandidate`). The session's lead (its `lead_role` and
   `lead_handle`, `leadRule`) always; a personal agent never;
   any other agent that is live or was parked `agent_gone` or
   `agent_left_pane`, the reasons a restart leaves. One that departed
   `retired`, `session_end`, `epic_closed`, `replaced`, or `block_gone` stays
   down. An agent live on the current instance is left alone and reported
   `already_live`, `ready`, which makes a retry resume only what is still down;
   one whose adoption has not finished is waited for. Rex resumes Claude Code by itself after a restart, on the flags of its
   launch. `resumedOnOthers` compares the settings last recorded before the
   live process started with those of its command line and of its entries
   since, and says in `note` when they differ, unless the user has switched it
   since; nothing restarts it.
4. Plan, per departed agent (`planReviveAgent`). Its latest conversation id
   (`Identity.Session()`) must look like one (`core.ValidateResumeSessionID`:
   letters, digits, dashes, never a leading `-`); its directory is its
   recorded `cwd`, else its transcript's. Its model and effort are the last
   its transcript records (`transcript.LastUsed`, read from the file's end):
   Claude Code's `requestedModel` and `effort` on an assistant entry of the
   main conversation that no skill made (`attributionSkill`) and that is not
   `<synthetic>`, or Codex's `thread_settings_applied`. They must parse
   (`core.ParseLaunch`), and the model must be of the family the role is
   routed to on that harness (`core.Family`), which who reviews whom relies
   on. Otherwise the pair recorded at its launch stands, and `note` says why;
   Pi and Antigravity always take that. The permission mode a transcript
   records is never read. Its folder trust is preflighted. The command is
   `resumeCommand` with `core.Launch.Args` placing the flags as `summon` does,
   the `COREX_MODEL`/`COREX_EFFORT` env adoption records, wrapped in the
   revive's fence (`fenceLaunch`, `FenceRevive`). Its first prompt
   (`revivePrompt`) names who revived it, tells it to
   drain its mail and act on it, and not to resume earlier work, finished,
   unfinished, or cancelled, unless that mail or the user says so: nothing
   the adapter keeps tells a turn the restart cut off from one that ended or
   that the user cancelled. While a stop of the Epic stands
   (`sessions/<id>/stopped.json`), the prompt tells it to do nothing and
   leave its mail. `COREX_REVIVED` in its environment marks a process a revive
   started: the first turn of such a process is the revive's own prompt, so
   it ends no stop, one made after the prompt was written included, and is
   told of it (`revivedUnderStop`); any later prompt of the lead ends it
   (`resumeStopped`). The result says `stopped`.
5. Place. When the agent's block is still in the session, `paneFree` decides
   whether it may be typed into: no other handle leases it, its foreground is
   a shell (`isShell`), and its screen is a fresh shell's empty prompt it
   positively recognises (detect's `shell` profile, recognizer `shell_prompt`): exactly one prompt glyph
   on the whole screen, ending its last non-blank line, after a prompt text of
   a shape it knows with a glyph that shape draws (`promptShapes`: a theme's
   glyph alone, `user@host:path$`, fish's `user@host path>`, Fedora's
   `[user@host dir]$`, macOS bash's `host:dir user$`, zsh's `host%`, a bare
   path). The screen cannot tell a prompt from a draft typed after one, so
   whatever it does not recognise is refused: a second glyph (a draft that
   ends in one, a continuation prompt, a command run before) and any other
   prompt (`app: ` after a custom PS1), whatever its line ends in. Rex
   offers no shell-integration marks to do better. Typing is not atomic with
   that look: keys the user presses in between are theirs. It is checked
   again under the lifecycle lock just before the write (`resumeInPlace`).
   The command goes into a `0700` one-shot script under `<state>/revive/`
   that removes itself (its claim: it exits at once when the script is
   already gone), `cd`s, and `exec`s the argv, and the shell is sent
   `/bin/sh '<script>'`: the user's login shell may be fish, whose quoting
   differs from sh's, and a failed `cd` leaves the shell and the block as
   they were. A pane that fails
   the check is that agent's refusal (`action: refused`, its reason), never a
   clobbered draft. A lead whose block is gone from the session
   gets a tab of its own instead, running `/bin/sh '<script>'` too (`respawn`,
   `openTab`, `respawned_window`); another agent whose block is gone is
   refused.
6. Record, ahead of the launch. Under `epic-lifecycle.lock` each launch is
   written to `sessions/<id>/revive.json` (`store.PendingRevive`) before Rex
   is asked for anything: its launcher script, the conversation, the action,
   and the block (in place: the agent's own, with the pid of the shell it is
   typed into; a tab: its label and the session's blocks before it, the tab's
   id once Rex returns it), and the Rex server instance it runs on: a
   restart since then killed it, so its shell pid and its tab's liveness
   describe a dead attempt, and the revive replans the agent in that block,
   kept by the restart, after the usual pane checks (`launchDied`). A reply
   that is an error keeps the record. A later
   revive, with or without the same op id, reconciles it first
   (`reconcileLaunch`): a launcher still on disk has not run, so it is removed
   (`cancelLaunch`) and can never run, and the agent is planned anew; a tab
   whose id was never learned is the one new block with its label (none: it
   never opened; two: `refused`, nothing started); a tab still there, or an
   in-place launch whose launcher was claimed and whose pane does not show
   the shell it was typed into again, is still starting, and its block is
   waited for, never typed into or opened twice. An entry is dropped once its
   agent is ready or live.
7. Await and settle. It waits, up to `--timeout`, for each resumed block to be
   adopted as the same handle (`AwaitStartup`); the resumed conversation's
   first hook takes its handle back by lineage, under the next lease epoch,
   with the new `server_instance`. Then it starts the session's watcher if
   none runs, which rebuilds the view on its next look. The JSON lists each agent's
   `handle`, `kind`, `role`, `block`, `agent_session_id`, `cwd`, `action`, and
   `status` (`ready`, or how its startup ended); it exits 0 when every agent is
   `ready`, else 7 (`partial_start`) with all of it in `data`, the Hub it is
   linked to (`hub`; `no_hub` for an Epic opened with none), and as
   `next_action` the `epic show` its caller's scope admits: `--hub '<dir>'`
   unless a personal agent asked, none when no link stands.

`--op-id` keeps an `epic-ops/revive-<sha256(ID)>.json` record (state
`revived`) whose `request_hash` covers the Epic's session and its lifecycle's
Hub (a pre-v0.27 caller-keyed hash that differs is refused `op_id_reused`); a
retry prints `"replayed":true` and, since
revive is idempotent by `already_live`, resumes only what is still down.
Every live revive appends a line, the user's `--asked` words included, to
`logs/revive.log`. A server that started without restoring its sessions keeps
no block to revive in: that is `not_found`, and the handles come back only as
their conversations are started again by hand (the rebuild case of
`internal/e2e/restart_test.go`).

### Retiring a peer

An agent closes a finished peer of its own Rex session with
`corex agent retire <handle>... [--timeout D] [--force]` (`app.Env.RetireAll`, which
retires each as `Retire` does). A raw
`rex block close` reads as a crash: collection finds the block gone, parks
the record as `block_gone` and mails the lead that the peer "quit,
crashed, or its pane closed". A retire departs the record quietly, so nothing reads it as a crash,
and it checks the block before anything changes, so a refused or failed
retire never detaches an agent that still runs (as `consult close`). A peer
that still works, most often a reviewer ending the turn in which it answered,
is waited for (`--timeout`, 90 s; looked at every 2 s, the lock free in
between), and holds up none of the others. A retire that is only tried, or
forced, waits for none. Each handle has its own outcome in `items`; one of
several that stayed exits 7 (`partial_failure`), a single one with its own
code. The refusal of a busy peer names the same command again as its next step,
never `--force`, which is the user's to say. For each:

1. Everything happens under the lifecycle lock, so the guards read the
   records and the mailbox as they are when it acts: a resume, a move, a
   role change, or mail that arrived while the retire waited for the lock is
   seen. The caller is an adopted agent of a role that may retire peers (no
   consultant or personal agent), and the target is another agent
   recorded in the caller's Rex session (same server and session), not a
   `personal` agent or consultant (`RoleCaps(role).Retirable`) and not the
   Epic's lead (`sessionLead`). One already departed is a
   no-op (`"action":"already_departed"`, its own `depart_reason`). Unless
   `--force`, the target must be at rest and hold no unread mail that would
   wake it (`wakes`: non-urgent passive mail never does, and stays unread),
   the same check as an Epic's close (`unrest`); a local Claude Code background job
   is judged by its supervisor's state, since the client showing it reports
   none of its own or a stale one.
2. Its block is looked at on the record's server (`observeBinding`). A block
   that no longer shows the agent is never closed, since that would close
   another program's pane. When the agent still runs elsewhere (its
   conversation moved to the background, agent view or another conversation
   in the title; or a background job's pane no longer shows the job), the
   retire is refused (`binding_changed`, exit 5) and nothing changes. When
   its process exited under another foreground (its shell), it departs and
   the block stays open (`"pane":"left_open"` with a `pane_note`). A block
   Rex no longer has is `"pane":"gone"`.
3. Otherwise the block is closed (`"pane":"closed"`). A close that fails
   changes nothing: the agent still runs, the error says so, and retiring it
   again closes it.
4. Only then does it depart quietly, as an Epic's close parks its agents:
   the lease is released under the lock with `DepartReason` `retired`,
   marked unfinished, and once the lock is released (`finishQuietly`) the
   waker is retired, the window notes cleared, and the departure marked
   finished, with no departure notes or mail (`quietDeparture`). Waiting for
   the handle's lock or for amq under the lifecycle lock would make every
   hook on the host wait behind a waker (executed in
   `TestRetireDoesNotHoldTheLifecycleLockWhileItsWakerIsBusy`); a finish that
   fails leaves the departure unfinished, and collection finishes it. The
   dying agent's `SessionEnd`, its late hooks, and the collection that
   follows find a departed record and do nothing.

Each Rex call made under the lock (the rest check, the look, the close) is
bounded to 2 seconds, since every adoption and departure on the host waits
for that lock; the lock is released before the tab the agent shared is
relabeled (`followTab`).

The session pulse marks a member departed as `retired` (`PulseMember.Retired`,
set only then, so other pulses keep their digests), so the watcher's next
rebuild shows it. A retired peer whose pane
closed (or was gone) leaves the amq root (Roster retirement, below); its
record stays, departed as `retired`, for its session's view, until its
Epic closes (or, in a session that is no Epic's, `ReserveFor`). A pane left
open keeps the handle in the root: the agent still runs there. The command prints one JSON line:
`handle`, `block`, `action` (`retired` or `already_departed`),
`depart_reason`, and, once retired, `pane` (`closed`, `gone`, or
`left_open`, with `pane_note`).

### Epic view

An Epic's view (`sessions/<id>/view.json`, `app.SessionView`) is what the
adapter can say of the Epic without moving a message, writing a receipt, or
reading a mailbox as its owner. The session's watcher rebuilds it whenever
the session's pulse moved since the view's `as_of.pulse`
(`refreshMovedView`), so a quiet session costs no amq read. The pulse is
envelopes and record state only (`core.SessionPulse`: each member's role,
liveness, task, newest mail id, attention marks, recorded hand-back, and
retirement). A rebuild (`refreshView`) reads in two tiers, as the lead (the
first member when no lead is recorded):

1. Envelopes: the session's agents, their recent mail headers, and the open
   obligations `amq thread open --owed-by/--owed-to --json` finds without
   reading a body.
2. Bodies by exact id: `amq thread --id <thread> --agents <session> --message-ids
   <ids> --include-body --json`, which reads every copy (inbox new and cur,
   outbox sent), only for messages whose send-time provenance places sender
   and every recipient in the session. By default that is the lead's
   control-plane mail (sent or received by the `lead` the provenance
   recorded); the lead reads named peer mail on demand with `mail read
   <id>...`.

What was not read is listed in `coverage_gaps` (`peer_mail_body_not_read`,
`unverified_provenance` for mail sent without corex, `other_session`,
`not_found`, truncation), never guessed. The view (`as_of` cursor, Epic
label, members, obligations, activity, control-plane excerpts, gaps, limits,
the lead's narrative, optional declarative
Slice `progress` (`store.EpicProgress`: strictly validated before I/O, Go-derived
`total_slices`, `done_slices`, `counts`, `percent`, monotonic `revision`, and
idempotent `updated_at`; a report names the Slices that changed and
`store.ProgressChange.Apply` keeps the rest, under the view lock, so two
reports at once lose nothing; it is previewable with `--dry-run`, goes with
another command as `--progress` (`reporting`: checked before that command does
anything, recorded after), and is serialized across concurrent reports via `Store.LockView` locking `SessionDir` directly
with zero extra lock files), and the
lead's recorded `hand_back`, uncut) is written whole. What only the lead can
say, its narrative and Slice progress, it records with `epic progress`
(`RecordProgress`, refused to any agent that does not lead its
session): the same rebuild with them applied, and every rebuild keeps both.
The lead, a pane with no agent in that session, and a personal agent linked
to the Epic read it with `epic show`; anyone else is refused. A read uses
stored records only, asking neither Rex nor amq, and puts the stored
hand-back, the Epic's `lifecycle`, and its grant in place in memory. To these
`epic show`, `epic list`, and the panel add `observed` (`app.observed`).

### Observed progress

A lead at work forgets to record its progress, and a reminder would cost it a
turn. So corex reads what it can see since the last record (`progress.updated_at`;
with none, the Epic's opening) and shows it as a field of its own,
`observed`, with the shape of `progress`; `progress` stays the lead's word.

- **Evidence.** A commit after the record on a branch of the Epic; a
  `review_request` or `todo` to a `reviewer` of the session; a reviewer's
  `review_response`, and no status of it, which may say that it still reads.
  Mail counts by its provenance record, which says who was a reviewer when it
  was sent, within the session alone.
- **Which Slice.** For mail, the ids and whole branches its subject names (`S2`,
  `S2-S4`); a plan of one Slice takes all. For commits, the `branch` the lead
  gave the Slice, or for one with none `<epic>/s<id>-…`, by the Epic's name, and
  the branch checked out in the worktree git-slot still holds for the Epic.
  Other scopes (`feat/`, corex's own `epic/`) have the branches of others too.
  A commit that several of these have is of the branch the others are stacked on;
  while two are at one commit, or after they parted, a shared one is of neither.
  Evidence of no known Slice is counted in `activity` only.
- **What is not counted.** Merges; what the trunk has (the remote's `HEAD`, the branch the
  main checkout is on, and `main`, `master`, `trunk`, `dev`, and `develop`, local or
  remote, none of them a Slice's own); what a leased worktree started from. In a
  repository with no such trunk no commit counts.
- **How far** (`store.Observe`). A commit shows `implementing`, a request `review`,
  a commit after the answer `rework`: whatever the answer said, the branch has
  moved on from what was reviewed. It only raises: never past `rework`, and never
  a Slice the lead said is `approved`, `done`, or `blocked`.
- **When.** The Hub's supervisor reads it, for at most 3 seconds an Epic and at
  most every 30 seconds (`ObserveEvery`), and stores it as the Epic state's
  `observed` (`refreshObserved`); `epic list`, `epic show`, `epic state`, and the
  panel show the stored one and read no Git. So a commit or a review shows up to
  about 35 seconds late. What was seen since an earlier record of the lead is not
  shown beside a newer one (`cachedObserved`), and a source that cannot be read
  leaves the last observation standing.

### Cockpit

`epic list [--personal H] [--hub DIR] [--include-closed] [--closed-within D]`,
and `epic show S [--personal H]
[--hub DIR]` run outside Rex (`app.Env.ReadCockpitView`), are the user's,
or a Hub personal agent's, read-only view of a Hub's Epics. Each `CockpitEpic`
projects `goal_path`, `narrative`, and `progress` (`null` when unrecorded, never
fabricated `0%`) directly from existing `grant.json` and `view.json` with zero
N+1 fan-out; `--include-closed` additionally scans existing closed
`sessions/*/lifecycle.json` within `--closed-within` (default `24h`, max `720h`)
under the same Hub and `--personal` scope. Closed unlinked Epics are authorized
strictly from `closed_links` captured on `epic-ops` / `lifecycle.json` before
the first unlink (pre-upgrade tombstones lacking `closed_links` fail closed
unless a surviving link still exists), with `lifecycle.closed_hand_back_seq`
and `lifecycle.closed_hand_back_digest` projected when the Epic closed with
`--hand-back <seq>` and omitted otherwise (cockpit list/show views prefer the
durable closed `lifecycle.json` tombstone if `state.json` lags across a
projection failure, whereas revisioned `epic state` keeps its committed
`state_seq` snapshot until `projectLifecycle` commits the close transition),
and any closed Epic that still carries a
surviving link is excluded from the default live list and gated by
`--include-closed` + `--closed-within`. `epic list` gives each open Epic
`waits` (`WaitsOf`): what waits on the Operator, by `epicWaits` as `hub take`
and `project list` count it, each with the command that comes next. By default
it leaves out the hand-backs, whose reports are long. `epic show` adds `grant`
(`WithGrant`): the head of the grant, its chain and contract checked as it is
read. Inside Rex,
`epic show [S]` takes another path (`ReadSessionView`, below). Its scope is the Epics linked to one
Hub (`core.LinkMatchesPersonal`), whichever of the Hub's personal agents are
live and however many; it moves no mail, writes no receipt, and starts
nothing. A pane or shell with no agent in it is not trusted for being one
(C20: `!hasAgent` is no authorization), and every gate must pass:

1. No harness session the environment names (`CLAUDE_CODE_SESSION_ID`,
   `CODEX_THREAD_ID`, `PI_SESSION_ID`, `ANTIGRAVITY_CONVERSATION_ID`) is a
   live agent's of another role, even beside a personal agent's.
2. The caller resolves (`Caller`): a harness session no hook adopted is
   refused, and its pane, when it holds a live agent, holds a personal one.
3. No ancestor of the process is the agent process (its lease's `incarnation` pid) of a live
   record of another role, so a command a worker or a lead runs
   with its environment stripped (`env -i`) is still refused.
4. A command descending from an execution-plane launch is refused
   (`execution_fence`): the fence is read before any record.

A personal caller reads its own scope, and a `--hub` naming another is
refused; `--personal` is only a filter inside that scope (spec §4.2(8)): it
narrows to the Epics the named personal agent prefers, live or departed, and
a handle outside the scope reads the empty subset. Anyone else (a pane or
shell with no agent) reads a Hub: the one `--hub DIR` names (symlinks
resolved), else the Hub of the live personal agent `--personal` names, else
the default Hub (`hub list`'s first); with none configured, `epic list`
reads no Hub's Epics, only the caller's own Epic worktrees, and a session or
`--personal` asked for is usage. The
scope takes the Hub's links and the session-keyed links of its live personal
agents, so it does not depend on how many are live; `--personal` there also
narrows to that agent's Epics, and one naming no live personal agent of the
Hub is refused. With the positional session S, S must be linked to the Hub
in scope (`epic_not_linked` otherwise); its view is read with the stored
hand-back and lifecycle, and an Epic whose watcher has not
written a view yet but whose lifecycle is recorded reads as that lifecycle
alone, with a `no_view` coverage gap ("the session's watcher has not written
the view yet"). Without it the summary lists each
linked Epic (`session_id`, `name`, `dir`, `lifecycle`, `stopped`, `hand_back`,
`has_view`). A closed Epic is unlinked, so it leaves the summary. `slots`
(`EpicSlot`, `scopeSlots`) lists every Epic worktree of the scope's Hub not
yet released (`held`, `dispatched`, `kept`, `uncertain`), with its reason and
`next_action`, and those made with no Hub: an agent (personal or
standalone) sees the ones opened from its own session, and a caller that is
no agent (the user) sees them all, so one whose agent is gone stays listed.

`epic show [S]` inside Rex reads `ReadSessionView` instead (`viewReader`), and
ignores `--hub` and `--personal`: the session's lead reads its
own session; a personal agent reads an Epic linked to it (S may be left out
when exactly one is); a pane with no live agent reads its own session only;
any other role is refused. It returns the stored view with the hand-back and
lifecycle put in place, and with no view written yet it fails
(`failed_precondition`, reason `no_view`) rather than falling back to the
lifecycle alone.

## 9. Module layout

```
cmd/corex/   the v:2 nouns (agent, mail, epic, hub, crew, trust, stream, install, skill, schema, version) on one CommandSpec registry (commands.go), plus the internal callbacks hook, inject, and __internal
internal/cli/          the CommandSpec registry: lookup (`ls` finds the command that ends in `list`), parsing (a flag's aliases parse as its name), pre-I/O validation, the caller guard, the three help tiers, schema, --input, --fields, list bounds
internal/out/          the only writer of stdout: the v:2 envelope or text, stream frames, and the internal callbacks' protocol bytes (TestStdoutSingleWriter)
internal/fault/        the closed set of error codes and the exit status each maps to (schema errors)
internal/app/          entry points: observe, ask core, act (adopt, inject, announce, depart, collect, discovery, await, session watcher, its Epic view, and watchdog, summon, join, consult open|list|close and its fence, the events and panel streams); who runs a command (Caller); the hook's process ancestry (golang.org/x/sys)
internal/acp/          the ACP v2 agent of corex acp: a session's queue, its projection of the Epic's inbox, prompts, questions, cancel, close, resume
internal/core/         pure policy: the gateway (CanExchange), Hub keys and session admission (AdmitRole, AdmitConsultant), role capabilities (RoleCaps), handle choice, roles and pane labels, inject decision, announce decision, session-mates, notice text and its budget, the lead's grant receipt, the observer's projection and diff
internal/crew/         crew and role prompt lookup across project, user, and built-in layers; crew headers (lead, members); built-in prompts; routing.toml, each role's harnesses, models, and efforts
internal/fsutil/       flock and atomic replace
internal/safegit/      every git the adapter runs: plumbing with the repository's hooks, fsmonitor, and commit-graph off (Command), and work-tree reads and remotes without the repository's configuration (View)
internal/rex/          rex CLI client: process, program_status, capture, write, block and window labels, whoami, block list, new window; Glance, one process for a session's layout and all its panes
internal/amq/          wake check/start/repair/retire, mailbox registration, inbox listing (ported); read-only mailbox, header, and receipt readers
internal/detect/       pure detection: a bounded VT decoder, one embedded TOML profile per harness (claude, codex, agy, pi, shell) with box recognizers, status overrides and dialogs, Evaluate -> Verdict with its rule id; fixtures.toml is the per-state coverage contract (ported in part from herdr-projects)
internal/store/        identities and leases (invariants I1-I5), ledger, inject log, window notes, reservations, locks; the gateway's Hub- and session-keyed links, provenance, and quarantine; session policy, crew, view, grant, hand-back, artifacts, and Epic lifecycle; consult launch receipts; an older hub notify's dedup records (read only)
internal/hub/          the Hub directories: ME_HUB, else config.toml hub_dirs (hub add, hub remove), else ~/me, symlinks resolved
internal/blob/         bounds a read's message bodies; the rest spills to cache/blobs/<sha256>.txt (0600)
internal/transcript/   reads the end of an agent's own transcript (Claude Code, Codex, Pi JSONL; Antigravity's SQLite through sqlite3) into rows for the watchdog and turn-error routing, and a departed agent's working directory for a resume
internal/trust/        folder trust: each harness's rule (Check), the user's grants and declared roots (trust.json, logs/trust.log), Claude/Codex store keys via install, agy --settings / pi --approve per session
internal/e2e/          scripted agents on a private Rex server and real amq wake
internal/githooks/     tests of .githooks (pre-push refuses a v* tag without release notes) through real pushes to a scratch remote
internal/install/      settings.json / hooks.json merge, stub skills, supervisor and task-tool settings (config.toml through go-toml)
internal/guide/        the agent guide as embedded topics (topics/*.md) and the index generated from their frontmatter (skill list, skill show)
```

The core takes observations and returns decisions; `rex/`, `amq/`, and `store/`
are thin shells. Tests cover the core directly and the shells against fakes and
temporary directories. `internal/e2e` runs the real binary against a private Rex
server and real `amq wake`, with scripted agents that report OSC 7501 and draw
an input box, so a dead waker or a crash can be injected without a model. It
skips under `go test -short` or when `rex` or `amq` is missing. The app suite
drives amq through `Env.AMQ` (`Queue`, the way `Env.Rex` is a `Terminal`):
`amq.Fake` writes amq's mailbox files and keeps wakers in memory, so the suite
runs where amq is not installed; `COREX_REAL=1` runs the same suite against
amq itself. `TestQueueContract` runs one set of scenarios against both, so the
fake cannot drift from amq; under `COREX_REAL=1` an amq that cannot be
found fails these tests instead of skipping them. A test of what only amq does (its read verbs, open
obligations, a real waker typing a doorbell) calls `needsAmq` and runs only
with `COREX_REAL=1`. An end-to-end
script drives real agents in scratch Rex tabs.

Connecting a further agent follows [adding-an-agent-kind.md](adding-an-agent-kind.md).

## 10. Out of scope (first version)

- OpenCode.
- ACP v1, ACP over HTTP or WebSocket, a design crew or several leads in one
  ACP session, and approving an amendment from an ACP client.
- Cross-machine delivery. Rex can reach other servers (`rex -S host`); whether
  that can replace amq-bridge is a separate investigation.
- Mailbox archival for departed handles.
- Pi has no amq retry ladder. Mail announced to Pi but left undrained is
  reminded when the run ends (`agent_before_settle`), and again every 5 minutes
  while Pi sits idle (`core.RemindAfter`, from the extension's 30 s rescan);
  the `amq wake` agents get amq's ladder (up to 2 min between doorbells)
  instead.
- A status view. A `rex.action` in `init.lua` can open one later; Rex already
  shows blocked/done indicators from program status.

## 11. End-to-end evidence

Run on 2026-10-18 with real Claude Code (Haiku) and Codex in scratch Rex tabs,
state in a temporary `COREX_HOME`, Claude hooks from a `--settings`
file written by `setup`, Codex hooks passed inline with `-c`.

| Scenario | Observed |
|---|---|
| Claude `SessionStart` | adopted as `claude`, pane relabeled, waker live with the expected target |
| Codex first prompt after approving hooks | adopted lazily as `codex`; the agent named its handle from the injected identity notice |
| Claude sends to idle Codex, Codex replies | both doorbells typed and `accepted`; Codex drained and replied; Claude drained the reply |
| Mail while Codex runs tools | injector `deferred` ×3 (`agent_working`), nothing typed; `PostToolUse` announced; Codex drained mid-turn |
| Mail while Claude writes without tools | `Stop` blocked once; Claude drained before ending the turn |
| Mail while a user draft sits in Codex's box | `deferred` ×2 (`draft_in_box`), draft untouched; `accepted` on the next retry after the box was cleared |
| Codex `/quit` | `SessionEnd` parked the record; waker `missing` |
| Claude killed with SIGKILL | record stayed live until `collect`, which parked it and retired the waker |
| New Codex while `codex` is reserved | adopted as `codex-2` |
| Antigravity in a scratch project with `.agents/hooks.json` from `setup` | adopted as `agy` at its first turn, pane relabeled; it named its handle from the injected identity |
| Mail to idle Antigravity | doorbell `accepted`; agy asked permission to run the drain (program status `blocked kind=permission`), then drained and replied |
| Mail while Antigravity runs tools (launched with `-i "<brief>"`) | injector `deferred` ×3; `PreInvocation` announced; agy drained mid-turn |
| Mail while Antigravity writes without tools | Stop continued the turn; agy drained before ending it |
| Pi started with `pi -e <extension from setup>` | adopted as `pi` at startup without a prompt; `agent_pid` equals Rex's foreground pid; no `amq wake` process |
| Mail to idle Pi | the extension started a turn; Pi drained and replied; no injector run |
| Mail while Pi runs `sleep 10` | delivered by `steer` into the running turn; Pi drained it and finished its task |
| Mail announced but left undrained when a run ends | `agent_before_settle` continued the run with the settle notice; Pi drained |
| Pi `/reload`, then mail | record stayed live; the re-armed watcher delivered |
| Pi `/quit` | record departed |
| Mail to idle Pi with an unsent draft in its editor | delivered with a turn of its own; the draft stayed in the editor |

Orchestrators, run on 2026-11-01 with real Claude Code 2.1.314 (Sonnet goal, Haiku
peers), Codex 0.166.0, and amq 0.120.0, on a private Rex server started with a
fake `HOME` so that every agent and peer ran this build's hooks and guide:

| Scenario | Observed |
|---|---|
| Claude started in an untrusted folder | `await` reported `trust_screen`; once the dialog was answered, `adopted` in 2 s |
| Orchestrator launched with `tab pair --role orchestrator` | `claude-orch-01`, or `codex-orch-01` once its first turn started; watcher running in both cases (handles of the version tested, before roles left them) |
| Orchestrator starts a Codex peer whose hooks need review | it left the dialog to the user and said so; it resumed on its own after they were approved |
| Claude goal, Codex peer killed with SIGKILL mid-`sleep` | parked in 3.7 s, doorbell `accepted` in 4.0 s; the orchestrator counted a failed attempt, resumed the same session in a new pane, got its handle back, finished, verified the file, closed the peer |
| Codex goal, Claude peer killed with SIGKILL mid-`sleep` | parked in 2.1 s, doorbell `accepted` in 2.7 s; same recovery, and it ran `await` on each peer |
| Orchestrator closes its finished peer | one more doorbell and a turn of 4 s; no loop |
| Orchestrator killed with SIGKILL, idle Claude peer beside it | parked within 1 s; the peer drained, said it would not take over, and ended its turn; watcher exited |
| Tab without an orchestrator, one agent killed | no mail, no doorbell, no watcher; the survivor has one window note waiting for its next prompt |

Transitions, run on 2026-11-01 the same way, with the faults injected on real
agents:

| Scenario | Observed |
|---|---|
| Claude started while its waker could not start | `await` timed out, record `unfinished: adoption`, mailbox usable; after the fault cleared, the next prompt finished it in about 1 s and Claude named its handle |
| Claude orchestrator, idle, Codex peer reports | doorbell `accepted`, mail drained, the orchestrator verified the file |
| Codex peer killed with SIGKILL while `amq send` failed | parked in 2.4 s, record `unfinished: departure`, waker gone, no mail; after the fault cleared, finished in 3.1 s, doorbell `accepted` in 3.6 s, one message |
| `/exit` beside an orchestrator, then `/exit` of the orchestrator | `SessionEnd` parked each within about 1 s; the orchestrator, then the surviving peer, was mailed; the watcher exited |
| All agents gone | every record departed and finished, no waker, no watcher, no failed adoption |

Identity continuity, run on 2026-11-01 against the working tree with real Rex
and Claude Code 2.1.316, adapter state isolated by `COREX_HOME`:

| Scenario | Result |
|---|---|
| Recipient killed with SIGKILL, then mailed by a live Claude | The record read live until the send; the next hook parked it and the agent quoted the bounce |
| `claude --resume` of a transcript with old-id entries before its own, in a new pane | Took the old handle, relabelled the pane; mail to that handle rang the new pane (`accepted`) |
| `/resume` inside a running TUI | Hooks and transcript kept the resumed id: not what moved the conversation in the original incident, whose trigger is unknown |
| Claude sends from a background shell | The shell's completion ran `UserPromptSubmit`, and the agent read the bounce about 6 s after the send |
| Real Codex 0.166 (`--no-daemon`) mails a killed Claude while mail waits for it | The record read live until the send; the agent got the bounce and its own mail notice together |

## 12. Pre-mortem

| Failure | Guard |
|---|---|
| A hook slows every tool call | `PostToolUse`/`Stop`/`UserPromptSubmit` do no subprocess work; latency measured in e2e |
| A hook error breaks the agent | Wrapped in `2>/dev/null \|\| true`; outside Rex it exits silently |
| `Stop` loops forever | Blocks for already-announced mail only when `stop_hook_active` is false |
| Doorbell merges with a user's draft | Typed only at rest, after an `empty` box check, and confirmed; leftover text is cleared only when it is exactly ours |
| Codex swallows Enter | Bracketed paste + CR in one write (executed) |
| Rex upgrade moves the rex binary | Resolved at run time, never baked into the waker target |
| A hook or command in one Rex session sees every agent or block in another as gone | rex resolves block/window targets within inherited `$REX_SESSION`/`$REX_BLOCK` (in rex 1.0.0-preview.1+, `$REX_BLOCK` alone narrows cross-session `block inspect`, `block call`, `capture`, and `window` lookups to the caller's session, causing live agents of another session to read as gone and `epic open` to report `partial_start`). Every rex call names its target by explicit id or operates server-wide, so the client drops `REX_SESSION`, `REX_WINDOW`, `REX_BLOCK`, and `REX_CLIENT` (executed in `internal/rex/rex_test.go` and real-Rex `internal/e2e`) |
| A parked record is re-adopted by its own still-running session, and the agent is told its identity again | The identity notice goes only to a session that did not hold the handle before. Pi's mail watcher turns any notice into a turn of its own, so a repeated identity cost Pi a whole turn (reproduced; executed in `resume_test.go`) |
| A hook or command names another agent's pane, pid, or transcript and is taken for that agent | The hook's or command's own process ancestry decides, never what it names (executed in `foreign_hook_test.go` and `operator_test.go`) |
| A conversation changes session id and its restart loses the handle | Claude's transcript, in Claude Code's own directory, proves the lineage, read only for a session with no record; a parent running elsewhere keeps its handle and pane, and the resumed pane gets none until it is gone (executed in `lineage_test.go`, `incumbent_test.go`, and read-only against the real 2026-11-01 transcript) |
| Mail goes to a departed handle and nobody notices | The sender's next hook checks its outbox and says so once, naming who took the pane (executed in `undelivered_test.go`) |
| A new agent inherits stale mail | New names skip mailboxes with undrained mail and reserved handles |
| A hook trusts a record that is no longer its agent's: an agy conversation resumed in a new process (collection then parked the live agent), another kind in the pane before its SessionStart, a reused pid | Each announcing hook compares the record's kind and, for a local record with a pid, its process with its own, and adopts again on a mismatch; while that adoption fails, a record found to be another agent's is not read (executed in `lease_test.go`, each check ablated). Remote records are not checked |
| A Claude Code background job is adopted into the pane of the terminal that started the supervisor, takes its handle, has doorbells typed into another conversation, and opens peers beside the wrong pane (incident 2026-11-05, `claude-73`) | A job is placed by the title of the pane showing it, never by `REX_BLOCK`; a terminal session in agent view departs; a nested `claude -p` is not its pane's agent (executed in `claudejob_test.go`, each mechanism ablated) |
| A headless `agy -p` takes the pane of the agent that ran it, or writes its conversation into that agy's record (incident 2026-11-12, `claude-14` → `agy-08`..`agy-10`, `agy-04`) | An agy hook adopts or keeps a lease only when the first process above its shells is the pane's agent; a refused print run leaves no adoption backoff (executed in `agy_print_test.go` and `TestRunsUnder`, each seen failing before its fix; reproduced against real agy 1.5.7 with an isolated state home) |
| An agy subagent takes its parent's identity, reads its mail, or is kept from stopping | A hook whose conversation agy lists as a subagent does nothing (executed in `agy_subagent_test.go`); a subagent not yet listed is kept off the pane's handle by the same-process claim (`resume_test.go`) |
| A resumed agent loses its handle, and its peer writes to nobody | The handle belongs to the agent session, not the pane; collection runs before adoption so the closed pane's record is parked and claimable; reservations last 7 days (executed in `resume_test.go`) |
| A handle names the wrong harness (`codex-…` running Claude) | The kind is never read from a label; a pane that changes kind keeps only its role |
| Two agents claim one handle | Adoption commits under the lifecycle lock; mailbox registration is amq's `init --add` under its `meta/config.lock` and the adapter's registry lock; the fast path takes neither |
| Installing hooks invalidates Codex trust | Append-only placement |
| A waker dies and an idle agent never hears of mail | Every `Stop` checks the waker and revives a dead one, `mail send` does so for each live recipient after it delivers, and `agent collect` for its session; nothing in Rex would notice (executed by the independent review, fixed and tested) |
| A hook dies between writing a record and finishing | `lease.adopting` or `last_placement.unfinished` marks the transition and a later hook or collection finishes it (executed in `transition_test.go`) |
| One failed send leaves an idle lead unaware a peer left | The departure stays unfinished until the mail goes out; a duplicate costs one turn (executed in `transition_test.go`) |
| Pi's notice is lost after the ledger marks it announced | The ledger is written before `pi.sendMessage` returns; if delivery fails there, an idle Pi is reminded after 5 minutes, and `agent_before_settle` reminds at the end of the next run. While a Pi dialog is open (`ui_prompt_start` … `ui_prompt_end`) the extension asks the adapter nothing, so no mail is marked announced; it delivers when the dialog closes (not yet exercised end to end) |
