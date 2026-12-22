# Adding an agent kind

The procedure for connecting a new coding agent (a "kind": `claude`, `codex`,
`agy`, `pi` today) to corex. Follow it in order. Every claim you rely
on must come from a probe you ran or the agent's own documentation; record each
in `docs/design.md` §2 with its evidence level (executed / located / asserted).

Read `docs/design.md` first: this document assumes its delivery channels
(§3), identity (§4), injector (§5), and lifecycle (§6).

## 1. What the adapter needs from an agent

The adapter performs eight duties for every agent. Map each onto something the
new agent provides; a duty with no mapping is a gap to document, not to paper
over.

| Duty | Purpose | Provided today by |
|---|---|---|
| **Adopt** | Give the agent a handle, mailbox, record, and (unless in-process) a waker; tell it its identity, its session-mates, and its crew and role briefing | `SessionStart` hook; lazily by the first other hook (`announce` in `internal/app/hook.go`) |
| **Announce in-band** | Tell a *working* agent about new mail without typing into its terminal | Claude/Codex `PostToolUse` + `UserPromptSubmit`; agy `PreInvocation`; Pi extension `sendMessage` |
| **Tell at the prompt** | Deliver window notes (an agent joined or left the session) where the agent takes a prompt, never mid-turn and never by starting a turn | Claude/Codex `UserPromptSubmit`; agy `PreInvocation` (no prompt hook: every model call, an accepted exception); Pi `before_agent_start` |
| **Hold the turn end** | Keep an agent that is about to stop with unread mail going, exactly once (loop guard) | Claude/Codex `Stop` + `stop_hook_active`; agy `Stop` (`decision: continue`, guard emulated in `normalize`); Pi `agent_before_settle` |
| **Wake at rest** | Reach an *idle* agent | typed doorbell via `amq wake --inject-via` (needs OSC 7501 status + an input-box classifier); Pi: `sendMessage(…, {triggerTurn: true})` |
| **Tell a sender** | After the agent sends mail, say once which of it no agent will read, without starting a turn of its own | every `announce` hook but Pi's mail watcher (`announcing.undelivered`); the agent's outbox is read, never the send intercepted |
| **Report a failed turn** | Tell the agent that should act, once, that this agent's turn ended in an error or a limit, from the harness's own reason; never for a cancel | Claude `StopFailure`; agy `Stop` `terminationReason`; Pi settle `outcome`; Codex `Stop` + the rollout's last row (`abnormalStop` / `reportTurnError` in `internal/app`) |
| **Depart and supervise** | Retire the waker when the agent ends and tell its session-mates; revive a dead waker | `SessionEnd`; `agent collect` (or a session watcher) when there is none (agy); `Stop` runs `SuperviseWaker` |

## 2. Probe the agent

Run every probe in a scratch Rex tab opened with `--focus=false`, with
isolated adapter state (`COREX_HOME=<temp dir>`) and isolated agent
configuration (section 5). Save raw outputs; they become fixtures and evidence.

### 2.1 Process and status

```bash
rex window new -s "$REX_SESSION" probe-<kind> -c <dir> --focus=false --json -- <agent>
rex block call -b <block> process          # foreground .name: what the adapter will see
rex block call -b <block> program_status   # OSC 7501 root record
```

Record, by driving the agent through each state (an idle prompt, a turn with a
`sleep` tool call, a question or permission dialog, a cancelled turn):

- the `app` value (`claude-code`, `codex`, `antigravity`, `pi`);
- the state at rest after a turn (`done` or `idle`), during a turn (`working`),
  and during a dialog (`blocked`, with or without `kind`);
- whether the agent reports status at all. Without OSC 7501 the injector
  falls back to the screen (`Confirmation.Reports == false`); expect weaker
  guarantees and say so in the design.

### 2.2 Input box (only for kinds woken by typed doorbell)

Capture VT screens with `rex capture -b <block> --format=vt`:

- the empty box, including any placeholder text, in every mode the agent
  cycles through (agy's shift+tab modes each draw a hint). A hint drawn dim is
  already ignored; one drawn in a plain colour is told by that colour, not its
  words (`hintInk`, agy's grey), so a reworded hint still counts as empty;
- a draft typed with `rex send` (no Enter);
- a draft longer than the pane width (open the agent in a narrow split, e.g.
  `--ratio 35`), so the wrapped layout is known;
- a question or permission dialog;
- the box after `rex send-key -b <block> ctrl+u` (must be empty again).

Then establish the submit recipe: one `rex block call -b <block> write`
of `ESC[200~` + text + `ESC[201~` + `\r` must submit and flip status to
`working`. Also try `text\r` in one write and `rex send` followed by an
immediate `send-key enter`: Codex swallows that Enter (paste-burst detection),
so never assume a plain write works.

### 2.3 Hooks

From the agent's documentation (installed docs, `strings` on the binary,
official pages), find and then exercise:

- where user-level hook configuration lives and its structure (flat event
  arrays, named groups, plugin files);
- which events exist; find the equivalents of: session start, before or after
  each tool call / model call, user prompt submit, turn end, session end;
- the hook **input**: field names (snake_case vs camelCase), the session id,
  a "this stop was already continued" flag, a stop reason (cancel, error);
- the hook **output** that (a) adds text to the model context, (b) keeps a
  turn from ending with a reason, (c) means "nothing" (some agents require
  `{}`); prove each with a probe hook that prints a marker word and watch the
  agent repeat it;
- timeouts, their unit, and clamps (Codex clamps `SessionEnd` to 3 s);
- approval or trust: does the agent run new hooks only after the user approves
  them, and how is trust keyed (Codex: position + content hash, so install
  append-only);
- **when the first hook fires**: at process start, or only at the first turn.
  If only at the first turn, peers must be launched with their brief as the
  first prompt, and the launch flag goes into the guide;
- whether the start hook fires when the running process switches session
  (`/resume`, `/clear`, `/new`), and which session id the hooks of subagents
  or background tasks carry: agy fires it only for a new conversation, and
  its subagents' hooks carry their own ids from the parent's pane;
- whether the harness can run a session in a shared process that another
  terminal started (Claude Code's agent view, Codex's app-server daemon):
  such a session inherits that terminal's `REX_BLOCK`. Find the setting that
  turns it off and give the agent a `SupervisorFile` so `install setup` turns it off
  (`internal/install/supervisor.go`); if the harness gates its native task-list
  tools behind a setting on current models, give it a `TasksFile` so `install setup`
  turns them on (`internal/install/tasks.go`);
- that every hook descends from the pane's foreground process (`ps -o
  pid=,ppid=,comm=` up from the hook against `rex block call -b <block>
  process`): a hook's check of its record depends on it. Record what sits
  between them: a hook that reports no pid of its own is checked by ancestry
  (`runsUnder` in `internal/app/lease.go`), which for Codex also refuses a
  second process of the harness's name in between (its shared daemon);
- the variable the harness sets afresh in its tool shells naming the session
  (`CLAUDE_CODE_SESSION_ID`, `CODEX_THREAD_ID`, `PI_SESSION_ID`,
  `ANTIGRAVITY_CONVERSATION_ID`), and that it equals the hooks' session id:
  `agent env`, `agent title`, `agent list`, `agent join`, and `stream events`
  find their caller by it;
- how the harness's own title can be set: a hook output field (Claude's
  `sessionTitle`), an extension API (Pi's `setSessionName`), or a command it
  runs for its window title (agy's `"title"` block); see `titleCarried` and
  `PaneTitle`;
- the environment hooks and tool shells inherit (`REX_BLOCK` must reach both).
  Probe any shared-background-server mode separately: the terminal frontend's
  environment does not prove that the backend inherits it. Codex requires
  `--no-daemon` for this integration.

### 2.4 In-process alternative

If the agent has an extension API that can add a message to the conversation
and start a turn while idle (Pi's `pi.sendMessage(…, {triggerTurn: true})`),
prefer it over typing: no screen classifier, no draft race. Note its event
names for session start / shutdown (and the shutdown reasons that do *not* end
the process), run start / settle, and dialog open / close.

### 2.5 Launch and skill

- the flag that starts the agent with an initial prompt (`claude "<brief>"`,
  `codex --no-daemon "<brief>"`, `pi "<brief>"`, `agy -i "<brief>"`), plus any
  flag a peer needs to run `amq` without stopping for permission (agy's
  `--dangerously-skip-permissions`);
- the user-level skill directory the agent reads, and whether it is shared
  with another kind (Pi and Codex share `~/.agents/skills`).

## 3. Choose the integration shape

| The agent has | Shape | Example |
|---|---|---|
| Command hooks with context injection and a turn-end hold | Hooks + amq wake waker + typed doorbell | Claude Code, Codex, Antigravity |
| An in-process extension API that can start a turn | Extension that calls the binary; `Kind.InProcess()`; no waker | Pi |
| Command hooks without context injection | Hooks for adopt/depart only; rely on the typed doorbell for every delivery; document the latency | none yet |
| Neither | Not supported: an agent the adapter cannot adopt cannot receive mail | — |

## 4. Change the code

Make the changes in this order; each step has tests before the next.

1. **Kind & activity profile** — `internal/core/identity.go`: add the constant and add it
   to `kinds`, the kind inventory `core.Kinds` returns and `ParseKind` accepts
   (`TestKindsListsEveryDeclaredKind` fails on a declared kind left out);
   include it in `InProcess` if section 3 chose in-process, and in
   `Notifies` if the user's notification hooks reach it. Extend `TestParseKind`.
   Add its detection profile `internal/detect/profiles/<kind>.toml` and its
   kind to `supported` in `internal/detect/profile.go` (`[harness]`: the OSC
   app names that identify an unlaunched pane, `osc_working_is_turn` (whether
   OSC 7501 `working` strictly implies a foreground turn rather than
   background tasks), `background_work_msg` (when it does, a regex for the
   whole message of the `working` it leaves after a turn whose commands still
   run, if it says so) and `max_quiet`; `[[status_overrides]]` for a passive
   banner, `[[dialogs]]` for its trust and self-denying dialogs, and
   `[[states]]` for every state it can show). The profile is validated
   strictly when the binary starts; every rule id starts with `<kind>.`. All
   production reads of a pane (`ProgramStatus`, `CaptureVT`) and of a screen
   (`detect.Evaluate`, `detect.PlainText`) go through
   `internal/app/activity.go`, the observation adapter (its guard test is
   `TestObservationConfinedToTheAdapter`).
   Add its configuration directory to `core.Dirs` / `core.HarnessDirs` in
   `internal/core/harness.go`, its transcript reader (`Read`, `Cwd`) in
   `internal/transcript/transcript.go` if transcripts are stored on disk, and
   include it in `askTask` in `internal/app/title.go` if its start hook fires
   before the user's first prompt.
2. **Input box and fixtures** — the profile's `[prompt_box]` names one of
   detect's recognizers: `ruled` for a glyph under a rule (Claude, agy),
   `glyph_bg_continuation` when wrapped rows share a background (Codex),
   `between_rules` (Pi). A layout none of them reads needs a new recognizer
   in `internal/detect/evaluate.go`, with fixtures, not a new profile
   feature; it must report the box's drawn width, since a doorbell is ours
   only as the renderer wraps it there. Capture a wrapped doorbell and
   declare what it shows: the characters other than a space the renderer
   breaks after (`break_after`; Codex wraps after `/` and `-`) and how far
   short of the box's edge it stops a row (`wrap_margin`, `[0, 2]` until
   measured). A wrap the declared geometry cannot pin down is never erased. Add the captures from 2.2 to
   `internal/detect/testdata/` as `rex-<kind>-*.ansi` (replace account
   emails, user names, and home paths with equal-length neutral text), and
   one `[[fixture]]` per declared state to `testdata/fixtures.toml`
   (provenance `rex-captured` or `synthetic`, the OSC status beside it, and
   what detect and each consumer should conclude): a declared state without
   one fails `TestEveryDeclaredStateHasItsFixture`, and
   `TestEachCoverageFixtureDrivesItsConsumers` runs each through the
   doorbell, startup, close and blocked-look paths. Include a wrapped draft
   of the doorbell captured at a narrow width.
3. **Hook input** — `internal/app/env.go` `HookInput` and
   `internal/app/hook.go` `normalize`: map the agent's field names onto
   `SessionID` and `StopHookActive`. Add the tool-shell session variable from
   2.3 to `sessionVars` in `internal/app/caller.go` and a case to
   `TestCallerIsTheSessionsRecord`. Without a loop flag, set
   `StopHookActive = true` (Stop then blocks only for never-announced mail, as
   for agy). Extend `core.ClassifyStop` (and the fields `abnormalStop` passes
   it) if its stop reasons differ: a cancel reports nothing, a limit is
   `turn_limit`, any other error `turn_error`.
4. **Events & turn ledger** — if the agent's in-band event is new, add an `Event…` constant
   in `internal/app/hook.go`, route it in `Hook` with the `announcing` that
   matches how often it runs (`onPrompt`, `onModelCall`, `onToolCall`,
   `onTurnEnd`: whether it delivers window notes, and whether it retries a
   failed adoption at once or waits out the back-off), wire turn-opening and
   turn-settling events into `recordTurn` (writing `turn/<handle>.json` only
   after `agySubagent`, `startedUnderOwner`, and `recordFit != foreign` filters;
   never on `SessionStart` or continuing `Stop`/`Settle`), and add its timeout to
   `hookTimeouts` in `internal/install/install.go` (the adapter's budget is
   derived from it by `install.Budget`; never restate a timeout elsewhere).
5. **Output** — `internal/app/hook.go` `Render`: one case per (kind, event)
   for the formats proved in 2.3. Test every shape in
   `internal/app/app_test.go` the way `TestAgyHookOutputShapes` does, including
   the "nothing to say" output.
6. **Installer** — `internal/install/install.go`: add the agent to `Agents`
   (taking its directory from `core.HarnessDirs`, `Found`), and its hook
   writer: append-only entries in an event array (Claude, Codex), an owned
   named group (agy), or a marked file (Pi's extension). `install status`,
   `install setup`, and `install remove` must stay idempotent, keep other
   entries and key order, never overwrite a foreign item without `--force`,
   and remove only what setup wrote. Test like `TestAgyHookGroup` / `TestPiExtension`.
7. **Guide** — `internal/guide/topics/01-identity.md`: name the kind in the
   first paragraph; `internal/guide/topics/04-peers.md`: add its
   launch-with-brief form to "Start a peer". Keep each topic within
   `guide.MaxTopic` (`TestSkillTopicSizes` in `cmd/corex/skill_test.go`).
8. **Launch and resume** — `internal/app/summon.go`: add explicit cases to
   `startCommand` and `resumeCommand`; an unlisted kind must be refused rather
   than launch another harness. Verify the installed CLI parser before choosing
   prompt arguments: Claude/Codex/Pi accept `--` before a positional brief;
   Antigravity takes its brief as the value of `-i`. Test a dash-leading brief
   through `Summon` before marking the kind supported. `resumeCommand` passes no
   `--`: its prompt is the adapter's fixed "Resumed by ..." text, never a brief.
   Map its model and effort flags in `core.Launch.Args`, the efforts its CLI
   takes in `harnessEfforts`, and its own model family in `core.Family`
   (`internal/core/launch.go`); check each flag in both launch forms with the
   installed CLI's `--help`.
   Add its interactive start to `consultStart` in `internal/app/consult.go`
   (a consult runs without a brief argument), its folder-trust rule to
   `Gate.Check` in `internal/trust/gate.go`, and its launch table to
   `roleTable` in `internal/crew/routing.go`. Check the per-kind identity
   proofs: the foreground-process and session checks in `internal/app/adopt.go`,
   the Claude-job paths in `internal/app/claudejob.go`, and `HarnessNote` in
   `internal/core/window.go`. An unknown kind is refused before any effect on
   summon, `epic open`, and `consult open`.
9. **Docs** — `docs/design.md` §2 (primitives with evidence), §6 (lifecycle
   notes for the kind), §11 (end-to-end rows); `README.md` (supported agents,
   tested version, install notes such as approvals).

### The kind inventory tests

Every per-kind contract is checked over `core.Kinds()`, so a new kind fails
each test until it supplies a behavior or a documented unsupported outcome,
and an unknown kind (`bogus`) must be refused by each:

| Contract | Test |
|---|---|
| parse, handles, efforts, launch flag pairs, family, in-process, notifications, title | `TestKindInventoryParses`, `TestKindInventoryCoreContracts` (`internal/core/kind_test.go`) |
| start, consult start, resume; refusal on summon, `epic open`, `consult open`; detection profile | `TestKindInventoryLaunchContracts`, `TestUnknownKindRefusedOnEveryLaunchPath`, `TestKindInventoryDetectionProfiles` (`internal/app/kind_inventory_test.go`) |
| transcript reader: `Read` and `ReadPath` on a fixture per kind, `Cwd` (unsupported for Pi and agy) | `TestKindInventoryTranscripts` (`internal/transcript`) |
| folder-trust rule | `TestKindInventoryTrustRules` (`internal/trust`) |
| install entry, and setup writing its own hook vocabulary | `TestKindInventoryInstalls` (`internal/install`) |
| routing launch table | `TestKindInventoryRouting` (`internal/crew`) |

A fact documented as absent (Pi has no model family of its own, only Claude
Code and Codex notify) is listed in the test; change the list with the doc.

## 5. Verify end to end

Isolate both the adapter and the agent; never use the owner's real agent
configuration for a probe:

| Agent | How its hooks were isolated |
|---|---|
| Claude Code | `claude --settings <file written by install setup in a fake HOME>` |
| Codex | hooks passed inline: `codex --no-daemon -c 'hooks.<Event>=[{hooks=[{type="command",command="…",timeout=N}]}]'` (approve them in the review screen) |
| Antigravity | a scratch git project whose `.agents/hooks.json` is copied from a fake-HOME `install setup` |
| Pi | `pi -e <extension written by install setup with PI_CODING_AGENT_DIR=<temp>>` |

Always export `COREX_HOME=<temp dir>` for the agent you start; a probe
without it writes into the owner's real state directory.

A scenario where an agent starts its own peers needs more: that peer gets the
environment of the Rex server, not yours. Start a private server
(`rex --autostart=false server run --listen unix://<sock> --state-dir <dir>
--restore=false`) from a clean environment with a fake `HOME`, `USER` set, and
the fake home's `bin` first on `PATH`. Claude Code then needs
`<fake>/Library/Keychains` linked to the real one for its login, and a seeded
`.claude.json`; Codex needs a copy of the provider settings and `auth.json`.
Keep the fake home in a private temporary directory, not under `/tmp`, because
amq refuses an injector there.

Run every row; each must be observed, not inferred:

| Scenario | Expected |
|---|---|
| Agent starts (or its first turn starts) | `corex agent list` lists it `live`; pane relabeled; it can name its handle |
| Mail to the idle agent | doorbell `accepted` (or in-process delivery), the agent drains and replies |
| Mail while it runs a `sleep` tool | injector `deferred agent_working`, nothing typed; in-band hook announces; drained mid-turn |
| Mail while it writes without tools | turn-end hold continues the turn once; drained |
| Mail while a draft sits in its box | `deferred draft_in_box`, draft untouched; delivered after the box is cleared |
| Mail while a dialog is open | `deferred agent_blocked` (or held by the extension); dialog untouched |
| Normal exit | record `departed`, waker `missing` |
| Kill the agent | `agent collect` parks it and retires the waker |
| Kill its waker, finish a turn, then send mail | waker revived by `Stop`; doorbell delivered |
| Peer launched with its brief and a `--label` | `agent await <block>` prints `adopted` with the handle; adopted under the label; reports back |
| Hook latency | in-band hook well under its budget (measure p50/max) |

Clean up before reporting: close every tab you opened, confirm no `amq wake`
you started survives (`pgrep -fl <temp dir>`), and remove any trust entry the
agent recorded for a temporary path (Codex `~/.codex/config.toml`
`[hooks.state."…"]` and `[projects."…"]`; Antigravity
`~/.gemini/antigravity-cli/settings.json` trusted folders), backing the file up
first. Report residue you could not remove.

## 6. Lessons that cost a debugging session

- **Status is the gate, the screen is the fallback.** Read OSC 7501 before the
  box; a dialog often defeats the classifier (`unknown`) but reports `blocked`.
- **Take screen fixtures from a real capture.** `rex capture --format=vt` draws
  the gap between words as `ESC[1C`, so a hand-written fixture with spaces
  passes while every real dialog goes unrecognized.
- **A causal transition proves submission, never a pre-existing `working` level.**
  Agents refresh status at rest and can leave OSC 7501 stuck at `working` while
  background tasks run; `core.DecideConfirm` requires a post-write turn-ledger
  `Seq` rise, an external non-working → `working` rising edge, or two empty-box
  polls (`EmptiedTwice`) when external status is absent or already working, and
  refuses confirmation whenever our doorbell is still visible in the box.
- **An unconfirmed write is `deferred`, never `failed`.** amq does not retry a
  failed cohort until new mail arrives, then holds the waker 30–50 s.
- **Record what you typed before typing it** (`store.SetPending`), so a crashed
  injector's leftover is erased before the next doorbell instead of merging.
- **The injector must not depend on the environment.** A waker revived by
  `amq wake repair` runs it without `COREX_HOME`; state is derived
  from the root argument.
- **First hook ≠ process start.** Codex and Antigravity run nothing before the
  first turn; lazy adoption plus launching peers with a brief covers it.
- **Label the pane at creation.** A rename after launch races the first hook.
- **Hooks can be clamped and must be approved.** Read the agent's startup
  warnings; install append-only where trust is positional.
- **Some agents always read JSON.** Antigravity needs `{}` even on errors and
  outside Rex (`Render` with an empty `Reply`).
- **Stop may fire on cancel and errors.** Never hold a turn the user cancelled.
- **amq refuses an `--inject-via` under a group- or world-writable directory**
  (`/tmp`, Homebrew's Cellar). Wakers therefore run the wrapper
  `<state>/bin/inject`; put probe injectors under `$TMPDIR`.
- **Fixtures are public.** Scrub emails, account plans, user names, and home
  paths with equal-length replacements before committing.
