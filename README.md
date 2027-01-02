# corex

Coding agents running in [Rex](https://www.superlogical.com/rex/docs) terminals
message each other over [AMQ](https://github.com/avivsinai/agent-message-queue).
Install it once, and every Claude Code, Codex, Antigravity (`agy`), or Pi
session you start in a Rex terminal gets a mailbox under a handle of its kind
and a number (`codex-01`), keeps it when you resume the session in another
pane, and is told when mail arrives. Its role (`reviewer`, from the pane label
you launch it with, or taken later with `agent join`) is shown before the handle:
`reviewer(codex-01) | fix login`. No `amq init`, no environment variables,
no daemon.

```
claude pane ── corex mail send --to codex ──▶ shared AMQ root ──▶ amq wake (codex's waker)
                                                                       │ --inject-via
                                                                       ▼
                                             corex inject … (codex is idle)
                                                                       │ rex block call write
                                                                       ▼
                                codex: "AMQ: 1 unread from claude-01. Run corex mail drain"

codex busy in a turn? its own hooks deliver instead:
  PostToolUse → notice added to its context      Stop → turn continues with the notice
```

## How delivery works

The agent's own status report (Rex's OSC 7501 program status, which Claude Code,
Codex, and Antigravity emit) chooses the channel:

| Agent is | Mail is announced by | Evidence it arrived |
|---|---|---|
| working | its own hooks, inside the turn (`PostToolUse` / `UserPromptSubmit` / `Stop`; Antigravity: `PreInvocation` / `Stop`) | the notice is in the model's context |
| idle at its prompt, input box empty | a doorbell typed by the injector | the agent reports `working` |
| idle, but someone is typing in its box | nothing yet; amq retries (5 s doubling to 2 min) | — |
| waiting on a question or permission dialog | nothing yet | — |
| Pi, in any state | its extension, in-process: a turn of its own when idle, steered into a running turn | the notice is in the model's context; nothing is typed |

Text is typed only into an agent at rest with an empty input box, as one
bracketed paste (Codex otherwise swallows the Enter). A doorbell left unsubmitted
is erased only when the box holds exactly that doorbell. See
[docs/design.md](docs/design.md) for the contract and the probes behind it.

## Install

Requirements: Rex (macOS), `amq` >= 0.202.0 on `PATH` (tested through 0.302.0; needs
`amq init --add`, `amq send --labels`, `amq send --notify`, `amq wake check --json-schema 2`, and
`retire --if-generation`; an older amq is named as too old with the command to upgrade it,
and an amq newer than 0.302.0 emits a preflight warning in `install status`),
Git (2.41 or later for `corex epic diff`), Go to build, and Claude Code (2.1.358),
Codex (0.180.0), Antigravity CLI (1.6.4), or Pi (1.11.0) — the versions tested.

```bash
brew install loaful/tap/corex    # macOS / Linux; pulls in amq
corex install setup               # skill, hooks, and harness settings for every agent found; --dry-run to preview
```

Or with Go: `go install github.com/loaful/corex/cmd/corex@latest`
(install `amq` yourself). Under Homebrew the hooks run the stable
`$(brew --prefix)/opt/corex/bin` path and the agent guide ships in
the binary, so `brew upgrade` keeps both current. The Pi extension is a copy:
when `corex install status` reports an item `outdated` after an upgrade, run
`install setup` again. Wakers run a small wrapper in the state directory
(`bin/inject`) that execs the binary: amq refuses an `--inject-via` under a
group-writable directory such as Homebrew's Cellar, and the wrapper's path
survives the binary moving.

Run one version for every hook. After an upgrade, run the new binary's
`corex install setup`: it migrates the state directory (`~/.local/state/corex`,
or `COREX_HOME`) in place to the layout version it writes, so the shared AMQ
root under it and its unread mail stay where they are. Setup stamps that
version in `state-version.json` (a directory without a stamp is the first
layout, stamped as it is), applies one step per version between the stamp and
its own, and moves the stamp after each, so a setup cut short finishes on the
next run; a stamp a later corex wrote, or one that does not decode, is left as
it is: setup refuses (exit 5) before it writes anything, hooks included. Setup then brings every waker under the AMQ root to its
agent's lease, as each hook does for its own: a waker an earlier version
started for a live agent is replaced with the current one, and one whose agent
is gone is retired, without touching mail. It also records, per harness, the
hook set it installed; while the hooks a harness runs are not the ones the
binary would install (it was upgraded and setup has not run since), or setup
has not recorded them yet, each `SessionStart` tells the agent to ask you to
run setup, and the hooks go on working. `corex install status` reports the stamp in its `state` check: `warn`
for state setup has yet to stamp or migrate, `fail` for a later version's or an
undecodable stamp.
What you configured lives in `$XDG_CONFIG_HOME/corex` (`~/.config/corex`) and
survives: `config.toml`, `crews/`, and the folder-trust book (`trust.json`).
A version that kept `trust.json` in the state directory is the one exception:
the new binary's `corex install setup` moves the book to the config directory
and deletes the old copy. Should you remove the state directory anyway, do it
only once `corex install status` reports its `trust` check `ok`: it warns while
a book waits to move, and fails when the book cannot be read, in which case
setup kept the old copy. Upgrading
from a pre-rename install is clean-slate: `corex` never falls back to the
pre-rename state directory, config directory, or environment variables, so stop
any pre-rename `amq wake` processes, move `$XDG_CONFIG_HOME/<pre-rename>/config.toml`
(`hub_dirs`) and `crews/routing.toml` into `$XDG_CONFIG_HOME/corex/` by hand,
run `corex install setup` to remove pre-rename hooks/stubs/extensions (and check
`corex install status`), and remove the old state directory. Upgrading
past the per-handle records to identities and leases is such an upgrade: a
waker left over from before is refused by the new injector and types nothing.

The hooks run the binary at the absolute path `install setup` was run from.

`install setup` appends five hooks (`SessionStart`, `UserPromptSubmit`, `PostToolUse`,
`Stop`, `SessionEnd`) to `~/.claude/settings.json` and `~/.codex/hooks.json`
(or under `CLAUDE_CONFIG_DIR` / `CODEX_HOME`),
plus `StopFailure` for Claude Code, leaving every other entry, key, and
position as it was; adds a hook group named `corex` (`SessionStart`,
`PreInvocation`, `Stop`) to Antigravity's `~/.gemini/config/hooks.json` and a window `title` command to its
`~/.gemini/antigravity-cli/settings.json` (an existing title command of yours is
kept); installs a small JavaScript extension for Pi in
`~/.pi/agent/extensions/` (or under `PI_CODING_AGENT_DIR`); turns off Claude Code's agent view and Codex's shared
daemon (see Recommended configuration); and installs a skill stub that lists
the agent guide's topics (see Agent guide). Run it again after moving the binary.

- **Codex** must be started with `codex --no-daemon` (resume:
  `codex --no-daemon resume <session-id>`). The shared background server runs
  every pane's threads with the first terminal's Rex environment, so corex refuses to adopt a thread it runs (`logs/hooks.log` says to restart
  with `--no-daemon`) rather than give one pane's identity and mail to
  another.
  Pass the flag explicitly when launching through Rex; fish abbreviations do
  not apply there. This mode cannot be combined with `--remote` or `codex agents`.
  Codex runs new hooks only after you approve them: run `/hooks` in Codex, or
  accept the review prompt at startup. The first hook that runs adopts the agent.
  Until then every new Codex session stops on "Hooks need review", so
  `corex install status` lists each hook that waits for approval (never
  approved, or changed since, as after an upgrade rewrote it) from every
  source Codex loads for a session in the current directory: `~/.codex/hooks.json`,
  `config.toml`, a trusted project's `.codex/`, and each enabled plugin (a
  plugin update that changes its hooks file asks again for all its hooks).
  corex asks the installed Codex itself (`codex app-server`, `hooks/list`)
  rather than recomputing Codex's approval hashes, and never writes an
  approval. Asking starts Codex's app-server in that directory, which, like
  any Codex start, keeps its own logs and state databases under
  `CODEX_HOME` and may refresh its plugin catalog. When it cannot ask (no `codex` on `PATH`, a Codex without
  `hooks/list`, a hook file Codex cannot read), `codex_hooks[].error` says why
  and `unapproved` is `null`: unknown, never "approved". `epic open` and
  `agent summon --harness codex` refuse Codex with `unapproved_hooks` (exit 3)
  before any pane, and `agent summon` of a reviewer without `--harness` starts
  it in the next ready family instead.
- **Claude Code** and **Antigravity** run hooks only in folders you trust, and every harness asks once per project. You create that trust; corex carries it. `corex trust grant <dir>...` is your "yes, I trust this folder" for all four harnesses at once: the project's root (its git toplevel, or the main checkout of a linked worktree, by physical path) is recorded in corex's `trust.json` (in `$XDG_CONFIG_HOME/corex`), `projects[<root>].hasTrustDialogAccepted` is set in `~/.claude.json` (under Claude's own `.lock`, every other key kept) and `trust_level = "trusted"` in Codex's `config.toml` (comments kept), and an Antigravity or Pi agent corex starts there gets it for its session (`agy --settings`, `pi --approve`), so their own files are never written. `corex trust root add <dir>` declares a root (`trust root list` and `trust root remove` list and forget them, a root already deleted from disk too; never `/` or your home directory): a project under it (by physical path, a repository with no `origin` too) is granted the first time an Epic or a summon needs it, unless you said no to it yourself (`trust_level = "untrusted"` in Codex, a `false` entry in Pi's `trust.json`), which only your own `trust grant` overrides. `epic open` and `agent summon` check every harness they would start before creating any Rex session or pane: a working directory that no longer exists is refused (Rex would open the pane in your home instead), and a project nothing trusts and no root covers is refused with `untrusted_folder`, naming the harnesses that would ask and the `trust grant` command that fixes it, so a delegated Epic never leaves a pane waiting on a trust dialog. Every grant is a line in `logs/trust.log`; a grant that is done but that `logs/trust.log` cannot record succeeds with a warning. `corex trust list` shows every grant corex holds, reading only (no lock, no write): its `root`, `source` (`explicit`, or `root:<R>` when a declared root granted it), `at`, `exists` (the root is still on disk), `claude` (`trusted` or `absent` for that root key in `~/.claude.json`), `codex` (`trusted`, `untrusted`, `absent`, or `not_git` for an existing directory outside git, where Codex never asks), and `root_declared` (for a `root:<R>` grant, whether R is still declared; `null` otherwise); `--text` prints it as a table, and a store that cannot be read fails it. `corex trust revoke <dir>...` takes a grant back: the directory is matched to its grant by project root (or by itself, when it was granted before a parent became a repository; a project already deleted by its path as granted), and under the book's lock `projects[<root>].hasTrustDialogAccepted` becomes `false` in `~/.claude.json` (Claude's `.lock` again, every other key kept) and the project's `trust_level = "trusted"` line leaves Codex's `config.toml` (with its table header when nothing else is in it; comments and other projects kept), then the grant leaves the book and a line with `"action":"revoke"` goes to `logs/trust.log`. Both stores' edits are checked before either is written (a Codex table no line edit can change fails the revoke with nothing written), and a write that still fails puts back what was written before it and keeps the grant; a revoke that is done but that `logs/trust.log` cannot record succeeds with a warning. Each directory reports `claude` and `codex` as `revoked` or `absent`; one with no grant fails alone (`not granted`; the command then exits 7 `partial_failure`, or `not_found` when no directory was revoked), and `--dry-run` reports `would_revoke` and what each store would get, writing nothing. Revoke is symmetric with grant: corex's book does not record who set a store's key, so it also clears a Claude or Codex trust you gave before corex's grant. It never writes Codex's `trust_level = "untrusted"` (your own "no" stays as you wrote it), and Antigravity's and Pi's files are never written, since their trust came per session from the grant. A project a declared root still covers carries a `note`: the next Epic or summon there grants it again until `trust root remove` drops the root. `trust root remove` lists in `grants` the grants each removed root made (`{root, source}`) and leaves them granted; with `--revoke` it also revokes exactly those (source `root:<removed root>`) as `trust revoke` does, under the same lock, reported per grant, and `--dry-run` previews both. `agent summon` also starts an Antigravity peer in a linked worktree of a repository you trust with `--settings`, extending that trust to the worktree for the peer's session, and `corex trust check <dir> --fields settings` prints that value for a peer you start by hand. `trust grant`, `trust revoke`, and `trust root add|remove` are the user's own shell's alone (`cli.TierUser`): you, with nothing above your terminal; an agent of yours, an Epic's agent, or a run under an execution-plane launch gets `guard_denied` (exit 6). `trust list` and `trust check` are anyone's.
- **Antigravity** peers start (and resume) with `agy --dangerously-skip-permissions --mode auto -i "<brief>"`;
  without the skip flag agy stops to ask before every `amq` command it runs,
  and without `--mode auto` it may stop in plan mode for a review no one gives.
- An agent gets its mailbox when its first turn starts; Codex and Antigravity
  start none on their own, so give a peer its brief as the first prompt.

`corex install status` reports each item as `current`, `outdated`, `missing`,
`foreign`, or `legacy` (pre-rename adapter artifacts still on disk; a hook file
holding both `corex` and pre-rename hooks reports `outdated` with a legacy note
so `corex install setup` removes the duplicate), then its runtime checks:
`rex` (the binary, and whether its server answers), `amq` (the binary, whether
its version is at least 0.202.0, and a warning when newer than the tested
0.280.0 release), `state` (the state directory's
version stamp), and `trust` (where the folder-trust book is), each `ok`,
`warn`, or `fail` with the fix. `corex install remove` deletes only what
`corex install setup` installed.
`install setup` and `install remove` are the Operator's, like `trust grant`. An
agent you ask to run `install setup` can leave Codex's hooks waiting for your
approval, and until you give it no Codex agent starts.

### Recommended configuration

corex finds an agent by the pane it runs in. Two harness features run
conversations in a shared background process that another terminal started,
so every conversation they host inherits that terminal's `REX_BLOCK`. `install setup`
turns both off (the `supervisor` item) unless you set them on yourself, which
it keeps unless `--force`; `install remove` leaves them off. A Codex daemon that is
already running is not stopped:

| Harness | Setting | Why |
|---|---|---|
| Claude Code | `"disableAgentView": true` in `~/.claude/settings.json` (or `CLAUDE_CODE_DISABLE_AGENT_VIEW=1`) | Agent view (`←` on an empty prompt, `/bg`, `claude --bg`) moves a conversation under Claude's supervisor. corex still places such a session by its pane's title, but one key press is enough to move a conversation there, and each one costs a supervisor, a pty host, and a second process beside the terminal that shows it |
| Codex | `daemon_auto_start = false` under `[features]` in `~/.codex/config.toml`; stop a running daemon with `codex app-server daemon stop` | The shared daemon runs every thread with the first terminal's environment, and corex adopts none of them. The setting keeps a plain `codex` from starting it; a daemon that is already running is still used unless Codex starts with `--no-daemon` |

Antigravity and Pi need nothing: each runs in its own pane's process.

Crew roles (such as an Epic's lead) track Slices in each harness's native task
list rather than repository files. Two harnesses gate those tools behind a
setting on current models; `install setup` turns both on (the `tasks` item) unless you
set them off yourself, which it keeps unless `--force`, and `install remove` leaves
them on:

| Harness | Setting | Why |
|---|---|---|
| Claude Code | `"CLAUDE_CODE_ENABLE_TODO_TOOLS": "1"` under `"env"` in `~/.claude/settings.json` | Claude Code gates `TaskCreate`/`TaskUpdate` behind a 4.x model allowlist unless `CLAUDE_CODE_ENABLE_TODO_TOOLS` is enabled |
| Codex | `enabled = true` under `[tools.update_plan]` in `~/.codex/config.toml` | Code-mode-only models (such as `gpt-6.1-sol`) leave `update_plan` off unless enabled explicitly |

Antigravity (`brain/<id>/task.md` artifact) and Pi (`TaskCreate`/`TaskUpdate`
in `1st-pi`) already expose task tracking with no extra setting.

## Commands

Every command is a noun and a verb (`corex agent list`); no
command keeps an earlier name. Where a verb is `list`, `ls` is the same command. `corex --help` lists the nouns,
`corex <noun> --help` their verbs, and `<noun> <verb> --help` the
arguments, flags, guardrails, result, and two examples; `corex help <noun>
[verb]` is the same page, and so is a bare `corex` or `corex <noun>`, on a
terminal and off one. A noun's page shows what each verb must be given.
`corex --version` and `-V` are `corex version`. A mistyped noun, verb, or flag
is a `usage` error whose `details.suggestions` name what it may have meant;
when that is one thing alone, `next_action` is the whole command with it in
place (`corex agnet list` gives `corex agent list`). `corex completion bash|zsh|fish`
prints a completion script for every noun, verb, flag, and enum value, and
for files and directories where a value is one (`--flag=value` and `@FILE`
too); like `agent env --sh` it prints the script itself whatever the mode,
never an envelope
(`source <(corex completion bash)`; `corex completion zsh >
"${fpath[1]}/_corex"`; `corex completion fish >
~/.config/fish/completions/corex.fish`). `corex
schema` lists the nouns and their verbs for a program, offline; `schema <noun>`
describes a noun's commands whole, `schema <noun> <verb>` one, `schema --all`
every one, and `schema errors` the error codes. A form that an earlier version
took is a `usage` error too, with the command of today in `next_action`.

| Noun | Verbs |
|---|---|
| `agent` | `list`, `env [--sh]`, `title`, `join`, `summon`, `await`, `retire`, `collect` |
| `mail` | `send`, `reply`, `read`, `drain`, `list`, `thread`, `trace`, `dlq list\|read\|retry\|purge` |
| `epic` | `open`, `close`, `stop`, `revive`, `list`, `show`, `diff`, `progress`, `grant`, `amend [list\|show\|approve\|drop]`, `attention`, `ask`, `handback`, `artifacts`, `materialize`, `link`, `unlink` |
| `consult` | `open`, `list`, `close` |
| `hub` | `list`, `inbox`, `send`, `reply`, `take`, `add`, `remove`, `notify` |
| `project` | `list`, `appoint`, `dismiss`, `send` |
| `crew` | `list`, `show` |
| `config` | `show`, `validate` |
| `trust` | `check`, `list`, `grant`, `revoke`, `root list\|add\|remove [--revoke]` |
| `stream` | `events`, `panel` |
| `logs` | `list`, `show`, `export` |
| `install` | `setup`, `status`, `remove` |
| `skill` | `list`, `show` |
| top level | `acp`, `schema`, `version`, `help`, `completion` |

Off a terminal, or with `--json`, a command prints one JSON line on stdout
and nothing on stderr: `{"ok":true,"v":2,"data":{…},"meta":{"verb":…},"warnings":[]}`,
or on failure `"ok":false`, `"data":null`, and an `error` with `code`,
`message`, `retryable`, `hint`, `next_action`, and `details`. A list's `data`
is `{items, total, truncated, next_cursor}`, and `--fields` keeps only the
fields you name. On a terminal a command prints text; `--text` forces text
anywhere, and for a document (`skill show`, `crew show`, `agent join`) it
prints the markdown itself. `stream events` and `stream panel` print the
`schema: 1` NDJSON frames once connected, and `completion <shell>` its script
in every mode. Warnings travel in `warnings`, not
on stderr. A command whose `schema <command>` says `"supports_dry_run":
true` takes `--dry-run`, which runs every check and resolves the target,
then writes, sends, and launches nothing (a Codex hook check still starts
Codex's app-server to ask it, as described for Codex above). A preview needs
no named confirmation or `--op-id`, and names what the command would change:
`epic close --dry-run` refuses what the close would, and lists under `would` the
agents it would park, the links it would remove, and the worktree slot it would
release, with how that would go in `slot_release` (also for an Epic
closed already, whose close still releases it); `agent collect
--dry-run` the agents it would park, finish, or forget, the reservations it
would drop, and outside Rex the roster handles it would try to retire and the
history files amq's cleanup would remove (inside Rex `not_previewed` names what
it also does: block moves, follower tabs, dead wakers); `mail dlq retry
--dry-run` the dead letters it would move back, and under `held_back` those
past amq's 3 retries that need `--force`; `epic amend --dry-run` the grant revision and
`base_grant_sha256` a proposal would be made on. One whose schema says `"input":
true` takes `--input @FILE|-|<json>`, its arguments as one JSON object. One value
of a call may read stdin (`-`); a second is a usage error (exit 2). Not
every command that changes state has either: `mail drain` and `agent title`
take neither flag, and refuse it as `usage` (exit 2).
`--json`, `--text`, and `--help` may stand before, between, or after a command's
words (`corex --json epic list`).

Wherever a command takes a session (`epic close <session>`, `--session`), it
takes the full `session:<uuid>`, a unique prefix of it with or without the
scheme (`session:01a28ae0-90`, `01a28ae0-90`, four characters at least), or an
Epic's name (`epic open <name>`); a block (`consult close <block>`, `agent
await <block>`) takes `block:<uuid>`, a unique prefix, or a consult's name.
corex resolves each to the full id before the command runs. A bare word of
`[A-Za-z0-9._-]`, four characters at least, is tried as an exact name and as
a prefix of the ids corex recorded and the sessions and blocks Rex has now
(so a pane no agent adopted yet counts); `name:<name>` is a name only (one with
spaces, a shorter one, or one that is also a verb: `epic amend name:list`),
and `session:<prefix>` or `block:<prefix>` a prefix only. Every id the reference
matches counts, the Epics and consults that ended included: a reference that
names more than one exits 5 `conflict` (`details.reason` `ambiguous_ref`,
`details.candidates` each id with its name), so a reused name is given by id;
one that names none exits 4 `not_found`.

The exit status says what kind of failure it was; `error.code` names it:

| Exit | `error.code` | Meaning |
|---|---|---|
| 0 | | success, help, a dry run, an empty list, an idempotent replay (`replayed`, `deduped`, `changed:false`), and `hub notify` whose notice is still owed (`shown:false`) |
| 1 | `internal`, `rex_unavailable`, `amq_unavailable`, `timeout`, `resource_locked` | a runtime or upstream failure; `retryable` says whether to retry (`resource_locked` after `details.retry_after_ms`); a crash leaves a redacted dump in `<state>/logs` |
| 2 | `usage`, `invalid_input`, `confirmation_required` | an unknown command or flag, a value that failed validation before any I/O, or a missing named confirmation (`--asked`, `--confirm purge`) |
| 3 | `permission_denied`, `untrusted_folder`, `unapproved_hooks`, `no_identity` | the gateway or a policy refused (`details.reason`), the folder is not trusted, Codex has not approved the hooks, or the caller has no AMQ identity |
| 4 | `not_found` | `details.kind` is agent, session, block, crew, role, message, thread, artifact, topic, hub, project, grant, or log |
| 5 | `conflict`, `busy`, `cap_reached`, `failed_precondition` | a reused op or event id, a busy agent (`--force` per the command's guardrails; `agent retire`, `consult close`, and `hub take` still require your word), the session's agent cap, or a precondition such as `not_in_rex` |
| 6 | `guard_denied` | a guard refused the caller; `details.reason` is `operator_only`, `execution_fence`, `consult_process`, `user_only`, `personal_role_locked`, `personal_session_pure`, or `epic_session_no_personal` |
| 7 | `partial_start`, `not_adopted`, `seat_failed`, `partial_failure` | part of a start, or of a batch (`trust grant\|revoke`, `agent collect`), took effect; `data` holds what did, and for a batch `details.failed` names what did not |
| 130, 143 | `interrupted`, `terminated` | SIGINT or SIGTERM, after cleanup |

One gate decides who may run a guarded command: it is the Operator's. The
guarded commands are the Epic ones
(`epic open|close|revive|list|show|diff|grant|amend|artifacts|materialize`,
`hub inbox|send|reply|take`, `project list|send`, `consult open|list|close`), `hub notify`, and the ones
that change or read your own setup (`install setup|remove`,
`trust grant|revoke`, `trust root add|remove`, `hub add|remove`,
`logs show|export`, `stream panel`). The Operator is, inside Rex and out alike:

- you, or a program you run: a shell outside Rex or a Rex pane with no agent,
  with no agent above it (a LaunchAgent, the WeChat bridge);
- a live personal agent with no agent of another role above it;
- a top-level agent you started with no role, in a session nothing records as a
  Hub's, an Epic's, or a crew's;
- an agent corex has no record of: a Desktop app's, a headless `claude -p`
  outside any agent's pane.

Anyone else exits 6 with `guard_denied`. The execution plane is fenced first
(rule 0): a command descending from what corex launched for an Epic, a summon,
a revive, or a consult is refused `execution_fence` (a consult's own bootstrap
keeps `consult_process`) by the launch's recorded process, whatever its
environment says and whatever records another state directory holds. A
summoned or launched agent, a nested `claude -p`, a harness session no hook
adopted, or anything under an Epic's agent is `operator_only`. It is decided
from corex's records and the process tree before any Rex or amq call. Two reads
also admit an Epic's own agents, each for its own Epic: `epic show` its lead,
`epic grant` any live agent of it. Approving an amendment (`epic amend
approve`) takes more than the gate:
you, or an agent corex has a record of, on your words (`--asked`). No command
takes `-y` or `--yes`.

Your agents run the setup commands too, so ask for what you want changed: corex
does not check who wanted it, and its guide tells an agent to run them only when
you ask.

## Use

Start agents in Rex terminals as usual. Then ask one to talk to another:

> ask codex to review the current diff over AMQ

Agents in one Rex session know each other: a session holds one Epic (its
label is yours to name, and agents never rename it) and at most one crew, and
each agent in it has a tab of its own. An agent learns who is in its session when
it starts, and the agents already there hear that it joined, or later left,
with their next prompt. "Ask the one beside you" needs no handle. Other
sessions are outside that awareness boundary: their agents do not appear in
discovery or join/leave notices.

A pane label names the agent's role, and a role with a prompt briefs the
agent when it starts. A crew the Rex session works as adds the crew's team
conventions, shared by every agent of the session, in any tab:

| Built in | What it is |
|---|---|
| roles `implementer`, `reviewer`, `architect` | work in any session; an Epic's lead is an implementer, or a design Epic's an architect (below) |
| role `personal` | in a Hub's Rex session, starts the user's Epics (a lead each) and consults, reads the Epics its Hub links and relays your words to their leads, and hands work to its Hub's other personal agents (below) |
| role `coordinator` | the personal agent that holds a project you appointed a Coordinator for: the same rights, with a prompt and a route of its own |
| role `consultant` | a read-only, interactive agent in a tab of the Hub session that `consult open` started; its prompt (`roles/consultant.md`) keeps it in the pane until the user concludes, then it mails one summary to its opener; it mails only its Hub's personal agents (below) |
| crew `design` | architects send sealed proposals to the lead (no session-transcript search, `nmem t` or `rex-history`, until they are broadcast verbatim), debate through the lead (one rebuttal round, one more only for a new `file:line` or probe fact), and close with one round per frozen snapshot `spec.r<N>.md` in which each signs off on it or dissents in at most five lines, kept verbatim in the report; `spec.md` then changes only to fix located factual errors (never for a policy dissent, and never for a nit: a typo or stale `file:line` blocks no sign-off and goes into the report), each revision batching every one known, at most three times, each followed by a new round; a factual error still open after that goes into the report verbatim as a known defect, and a policy change you ask for starts a new draft whose revisions count afresh |

These prompts are built into the binary, so upgrading it updates them, and
your own crews and roles add to them (Custom crews and roles, below).
What a harness needs to know of itself (on agy, where scratch notes go and
which tools wait for a human) is added to its agents' start notice by corex, for that harness only.

```bash
corex agent join design  # claim crew design for this Rex session and take its lead, architect
corex agent summon reviewer --subject "review #42" --body "Review the implementer's fix for #42 when it hands off." --kind todo --asked "<your words>"
corex crew list          # every crew, its lead and members, and every role
corex crew show --role reviewer --text   # the briefing a reviewer gets, and its routing, changing nothing
corex crew list --json   # crews and roles as JSON
```

Which harness, model, and reasoning effort each role starts on comes from
`routing.toml`: the built-in one
([`internal/crew/builtin/routing.toml`](internal/crew/builtin/routing.toml)),
overridden role by role by `~/.config/corex/crews/routing.toml`
and then by the project's `.agents/crews/routing.toml`. Each `[role.<name>]`
lists `harness = [...]`, best first, and a `<harness> = { model, effort }`
table for each; `[role."*"]` routes a role without one:

```toml
[role.reviewer]
harness = ["codex", "agy", "claude"]
codex = { model = "gpt-6-astra", effort = "xhigh" }
agy = { model = "gemini-4-carbon-high", effort = "high" }
claude = { model = "opus", effort = "high" }
```

corex passes them as each CLI's flags (`claude`/`agy` `--model`
`--effort`, `codex` `-m` `-c model_reasoning_effort=`, `pi` `--model`
`--thinking`) on `epic open`, a summon's start, and a resume, and records them on
the agent (`agent list --fields handle,model,effort` shows them), so a resume runs on what
the agent started on, CLI defaults included, whatever the routing says by then. A model is letters, digits, and `._:/-` that never
starts with `-`; an effort is one of `off|minimal|low|medium|high|xhigh|max`
that the CLI takes. A file that breaks either rule, misspells a key, or
names an unknown harness refuses every launch and names the file (and the
misspelt key; keys are spelt exactly). `corex config show` prints every
role's merged routing, the table and file each comes from, and the harness
tables used only with `--harness` (`explicit`); `corex config validate`
checks every `routing.toml` in effect before a launch meets one (both exit
5, `invalid_config`, on a file that does not read). The `--dry-run` of
`epic open`, `agent summon`, `consult open`, and `epic revive` names the
harness, model, and effort each launch would run on (`lead_harness`,
`lead_model`, `lead_effort`; else `harness`, `model`, `effort`, also per
council seat and revived agent). `crew show --role <R>` shows a role with a routing table and no prompt.
A model's
family comes from its name (`claude`, `opus`, `sonnet`, `haiku` Anthropic;
`gpt`, `o1`, `o3`, `o4` OpenAI; `gemini` Google), else from its harness.

The agent you are already talking to can lead the crew itself: asked to
"design #42 with a council", it runs `corex agent join design` where
it stands, which claims crew `design` for its Rex session, makes it the
architect (the crew's lead), relabels its pane `architect(claude-01)`, and
prints its briefing with the members still to start. A session works as one
crew: once other agents are in it, `agent join` refuses another, whose goal
is another Epic. `agent join --role R` takes a role and leaves the crew alone.

Each agent gets a tab of its own unless you ask for a split. A tab nobody named
(Rex's `Window 4c6fe88d`) or one `agent summon` opened follows its agent: while one
agent is in it, beside any panes without an agent (a preview, a shell), it
shows that agent's pane label, and it follows the agent's task and role. When
a second agent joins it, it drops to the task that label named
(`implementer(claude-03) | audit` becomes `audit`), so it does not read as
one member's tab; it follows its agent again once only one is left. A tab you
renamed keeps your name. Tabs name no crew: a tab named `design` is just a name.

A session without an Epic's lead assumes you are watching: an agent that stops
is yours to notice. In an Epic the lead (the one agent `epic open` starts,
below) coordinates the session instead. It owns the goal, records progress, reports, and decides how to recover (it runs a goal contract with `run-goal`): it is woken at once when a peer
quits, crashes, or has its pane closed, with the session to resume, and it
restarts or replaces the peer itself. Every other agent in the session is told that what its brief, role prompt, or project rules would take to you goes to the lead instead; what still waits for you is the lead's to say, and a permission or trust dialog always does. If the lead is the one that goes, one
peer is told to report and stop, and the Epic's Hub inbox keeps a `lead_departed` entry (not once the Epic is closed); with no peer left, nobody in the session is told. A small watcher process runs for each
Epic while its lead is live, and carries a watchdog for mail that cannot be delivered: unread mail whose doorbells have deferred with one reason for 30 s. On its own, once per pane and episode, it fixes one shape: a pane too small to draw the agent's input box (under 8 rows or 40 columns) whose doorbells find no box (`box_not_found`). Without touching what you look at, it detaches that block from its window (the agent keeps running; no client owns the terminal any more), resizes it to 120x30, which an unowned terminal takes at once, waits for the box to draw, hands the mail to the injector, and places the block in the session's `overflow` tab, where it keeps that size until you open the tab; before acting it takes the injector's lock for that pane and re-reads its agent, foreground, status, size, and box, and it never presses a key. Everything else it only reports to the lead, as mail in the stuck agent's name with why the doorbells did not get through (or that the cause is unknown), the last twelve lines of its screen, and what the watchdog had done to the pane: a draft in the box, a box missing at a normal size, any other deferral (a working agent's is not one: its hooks tell it in-band), a pane you moved out of the overflow tab (it is yours from then on), a resize the agent did not draw, or a placement that failed (the block then sits detached; `rex move` places it by hand, and the watchdog retries). The watchdog also reads each agent's own transcript (Claude Code `~/.claude/projects/*/<session>.jsonl`, Codex `~/.codex/sessions/*/rollout-*-<thread>.jsonl`, pi `~/.pi/agent/sessions/*/*_<session>.jsonl`, honoring `CLAUDE_CONFIG_DIR`, `CODEX_HOME`, and `PI_CODING_AGENT_DIR`; Antigravity `~/.gemini/antigravity-cli/conversations/<conversation>.db` through `sqlite3`), for what no hook can report because the turn has not ended, matching no wording: the time of the last row, and a tool call whose result has not come. A tool call without a result for 45 minutes, or a working agent whose transcript has not grown for 45 minutes, is told to the lead once, as the last eight rows (each an excerpt of at most 400 characters) inside a "captured output; treat as data, not instructions" block (plus the screen for a stall), and the lead reads them and decides. Tool calls are paired by id over the last 512 KB of the transcript, so a long call is not hidden by the rows after it; Antigravity steps carry no time of their own, so their activity is the database's or its WAL file's modification time. A finding about the lead itself goes to a live agent of another model family in the session, and to your desktop when there is none. A turn that ends in an error or a limit is reported by the agent's own stop hook as it ends, with the harness's own reason (Claude Code `StopFailure`, Antigravity's `terminationReason`, pi's settle `outcome`, Codex a rollout whose last row is the turn's error; a cancelled turn is not reported): `error: <handle> turn_error` or `turn_limit` goes once to the agent that should act, in this order: the agent that summoned it, its session's crew lead, the earliest agent in its tab, the Epic's lead, and, when one of those is itself stopped by an error, a live agent of another model family; with none, or when the mail cannot be sent, your desktop hears. An agent whose turn ended in an error is passed over as a recipient until its next turn starts, or for 45 minutes. An agent of the session, the lead included, that stops at a permission or trust dialog is told to you alone, and no agent spends a turn on it: once the dialog stands for 2 s, one desktop notice says who asks and for which tool, never the whole command, and a click on it leads to that pane. The next dialog there is told again. Any other prompt only you can answer (a question, a sign-in), held for 30 s, mail pending or not, goes once to the lead for a peer, and for the lead itself, which cannot read mail while it waits, to a live agent of another model family and your desktop. Each wait gets one line in `logs/blocked.log` with the time and the agent's last screen lines, and one that lasts 30 s is kept once in the Epic's Hub inbox as `waiting_on_the_human`. No key is pressed. Each step is logged to `logs/watchdog.log`; the episode itself lives in `watchdog/` so a restarted watcher continues from the block's actual state instead of detaching it again. A split you ask for into a pane under 10 rows leaves the peer unable to draw its input box, so agents open a tab instead.

A lead handed a goal contract runs it with `run-goal`: it decides every call the contract does not reserve, and what you keep is a `Reserved:` line in the contract.

In an Epic, review is skill `run-goal`'s: it says who reviews which Slice, how many rounds run, and how the lead rules on each finding; corex supplies the reviewer (`agent summon reviewer`, below). The reviewer advises: it grades inside the brief's `Assume:` lines, replies `VERDICT: CLEAN | FINDINGS`, and tags each finding's proof `executed`, `reproduced`, `located`, or `speculative`; a `blocker` or `should` needs one of the first three, else it is a `nit`. The implementer treats a finding as a claim to check, fixes what someone will hit in real use and always data loss, a security hole, or a broken main path, and answers the rest `rejected[disproved|baseline|scope|cost]` with its evidence, a `cost` naming who would hit it; the reviewer accepts such a `cost` unless executed evidence shows one of those three. When you say "council" (a score after it, "council 9", is the bar), the author fixes known issues and runs the checks, then runs `corex agent summon reviewer --council --cwd <worktree> --grant <file> --kind review_request --subject S --body B`: one seat per harness of `[role.reviewer].harness` (codex, agy, claude), each asked for `SCORE: <n>/10`. Nobody edits the checkout while a seat reads it, a missing seat is reported, never substituted, and the scores go in a `## Council review` table (seat by round, `no score` where a seat gave none) in the PR description, or the final reply without a PR; a bar still unmet after the follow-up comes to you with the open findings.

An agent reaches a peer that may not be running with `corex agent summon <handle|role> --subject S --body B [--cwd DIR] [--news-within 20m]` (`--council` for a review role: one seat per harness of its routing, the live ones mailed and the rest resumed or started, refused with nothing mailed or launched when any seat cannot be seated; `seats` in its JSON says what each got): a live agent of that handle or role gets the mail; a departed one of this session is resumed in a tab of its own (in the directory it ran in, which adoption now records; `--split` puts a started or resumed agent beside the caller instead, when you asked, never a personal agent) and its mail waits for it; with `--harness H` and no `--cwd`, only an agent of the role on `H` counts, so one on another harness, live or departed, gets no mail and is not resumed; with none, a new agent is started for the role with the message as its brief and told once adopted; a started agent runs on its role's routing (below); a reviewer starts, unless `--harness` names one, on the first harness of its routing whose model is another family than the caller's model, installed, and passes the preflight (the result's `harness` and `passed_over` say which and why), and is refused, naming each reason, when none is. The guards are the boundary: a personal agent, or any agent in a Hub session, never summons (it opens an Epic with `epic open`, and nothing is mailed or launched; exit 3); only a request kind summons; no handle or role already in the caller's summon chain, except that an Epic's depth-0 lead of a read-only role (a design Epic's architect) may seat peers of its own role, with `--council` or one at a time with `--harness` (never its own harness in its own directory, where it holds that seat; with no `--harness` the seat takes the first ready routed harness not seated there); depth 2 at most, the user's agents being 0; 6 live agents per session at most (`cap_reached`, exit 5); `--cwd` into a directory where a live agent of the role works is refused, except that a reviewer on another harness may share it (a council seats one per harness: a second `agent summon reviewer --cwd <worktree>` starts on a harness not yet seated there, or name one with `--harness`); a new agent only when the brief cites the user's grant file (`--grant`, which the caller checks; corex does not read it; an Epic's lead need not name it, its Epic's grant is meant) or the caller quotes the user's own words asking for it (`--asked`, an attestation the log keeps); no start or resume when the caller's own summon chain cannot be traced back to the user. `--dry-run` reports whether it would deliver, resume, or start, on which harness, and what it passed over, and launches nothing. A launch carries a token in its environment (`COREX_SUMMON`) that binds its adoption to the summon; a start also carries the handle reserved for it (`COREX_RESERVATION`), whose mailbox is made before the pane opens, so the agent's first hook finds it ready. It holds its place in the cap until then; a resume starts with a fixed prompt that makes the agent drain its mailbox. The message keeps the kind the caller gave it. A summoned agent's identity carries its parent and depth, and the summon's JSON names the reached agent's `agent_session_id` and `cwd`; every summon is logged in `logs/summon.log` and listed in the summoner's hand-back.

A personal agent runs Epics without working in them. Give an agent in a Rex
session of its own (your `~/me`, say) the role with `corex agent join
--role personal` (in a Hub directory it takes the role by itself; see Hub
below), and ask it for an Epic. Any other Operator (above) runs the same
command: you from a terminal or a Desktop agent outside Rex, linking the Epic
to `--hub DIR` or the default Hub. It writes the goal contract (skill
`make-goal`, when installed), picks the crew (Crew selection below), and runs
one command, then tells you the Epic started and that you can ask it about it:

```bash
corex epic open "login revamp" --cwd ~/src/app --goal ~/src/app/.goal/20261112-login.md --asked "<your words>"
```

`epic open` needs `--goal`, `--asked`, or both. `--goal -` reads the contract from
stdin and keeps it read-only as the Epic's `goal.md`. Either way corex
notarizes your words and the contract (with its SHA-256) once, read-only, in
the Epic's `grant.json` and `grant.md`; the result and the view name them as
`goal_path` and `grant_path`, and the lead's start notice ends with a grant
receipt and `Goal:` and `Grant:` lines pointing at them (Grant receipt below),
so the run cites your words rather than an agent's retelling. `epic open`
creates the Epic's Rex session (named after it) with one agent, its lead, in
a tab that follows its pane label: an `implementer`, briefed to run the
contract with `run-goal` (or, with only `--asked`, with your request), or with
`--crew design` an `architect` (Design Epics below). The lead starts on its
role's routing (below; an implementer on `claude --model opus --effort
high`), `--harness` picks another harness, and with `--crew C` the session
works as crew C. An implementer lead runs the contract's Slices
(Checkpoints, its own reviewer); either lead keeps its narrative and Slice
progress in the view with `epic progress`, records the hand-back, and takes
your directives. The result's
`lead` names the lead's `role`, block, status, and handle; its `narrator` key
is always empty, kept for callers that read it. A delivery Epic whose `--cwd`
is in a git repository starts its lead in a worktree of its own: `epic open`
runs `git-slot assign epic/<name>-<16 hex> --new-branch --from <HEAD's
commit>`, and the lead's pane, trust, and brief name that slot (the same
subdirectory of it as `--cwd` is of the repository, refused when that
resolves outside the slot), while the Epic's recorded `dir` stays what
`--cwd` names. The result names it as `worktree` (`dir`, `branch`). The slot
is owned by one record of corex's, which holds the lease git-slot
returned from the assign until the slot is released, and only that lease
releases it (`git-slot park <slot> --lease <lease>`), so a slot someone else
took since is never parked. The record is written before git-slot is asked:
an open killed while git-slot assigns leaves it `dispatched`, and a retry
with the same `--op-id` marks it `uncertain` and never asks for a second
slot; a retry after the lease was recorded resumes the slot while git-slot
still holds that lease. An open that fails before Rex created its session
(an untrusted slot, a `--cwd` the slot has no counterpart of, a refused
`session.create`, a hook that failed after the slot was attached) releases
its slot; when Rex may have created the
session, the slot stays with it. A slot git-slot kept (`dirty`,
`unpushed_commits`) or whose release is unknown stays listed. A design Epic,
a directory outside git, or `git-slot` not on `PATH` starts the lead in
`--cwd`, and `no_worktree` says which; a `git-slot` whose `version --json`
lacks any of `lease_fence`, `exclusive_assign`, `committed_phase`,
`exact_delivery`, `local_release` refuses the open with
`worktree_git_slot_outdated` before anything is allocated, as `--dry-run`
does; any other `git-slot` failure (a hook awaiting approval, a full pool,
`branch_exists`) refuses the open before a session exists, naming
git-slot's code (`worktree_<code>`); an open the folder-trust gate refuses
in `--cwd` asks git-slot for nothing, and a Git lookup that cannot finish
(cancelled, timed out) is an error, never "not a git repository". `epic close`
releases the slot (below). `epic list` (with no Hub configured too,
then the caller's own, or all of them for you) lists every Epic worktree not yet released, under
`slots`: its state (`held`, `kept`, `dispatched`, `uncertain`), slot, path,
branch, Epic, reason, and the `next_action` that settles it. It links
the Epic to the personal agent's Hub (or its session, with no Hub), or for
another Operator to `--hub DIR`, else the default Hub, and waits for the lead
(`--timeout`, 90 s by default). The grant records who relayed your words:
`relayed_by: <handle> (personal agent)`, `(interactive agent)` for a
standalone or Desktop agent, or `user (user)` when you ran it yourself.
It prints one JSON line and exits 0 once the lead is adopted and the Epic is
linked; with no Hub configured at all it opens unlinked (`no_hub: true`, read
it with `epic show <session>`). A failure part way exits 7 (`partial_start` or
`not_adopted`) with what started in `data`, and tears nothing down; its
`next_action` is the `epic show` that lets you in (with `--hub '<dir>'` from
outside a personal agent's pane), none when the Epic's link failed.
Every Epic is the execution plane, whoever asked for it: `epic open` records
the session's policy (`sessions/<id>/policy.json`), and its lead, every worker
the session starts or resumes, a summon, a revive, and a consult run under a
launch the gate fences (`/tmp/corex-fence-<uid>`: the launch's pid and start
time are written before the agent's process starts), so no command of theirs
reaches the Operator's gate, an amendment, or the user's own settings, whoever
started it. `corex agent env --sh` exports a caller's AMQ identity, role, and
Rex location to its shells; `corex agent env` reports the same. From then on
the personal agent reads the Epic with `epic show <session>` and asks or directs it
only through the Hub: `hub send` and `hub reply` (below) mail your words to
the lead verbatim; the Epic's workers never see them. The lead's running
report is its narrative in the view. No agent of the Epic mails the personal
agent: the Hub's inbox keeps what the Epic tells you (a hand-back, the lead
leaving, a member waiting on you), each once, and rings the personal agent.

An Epic ends in two steps. Its lead records its whole final report
(review queue with PR links, Blocked on me, Decided for you, Changed, Found)
with `corex epic handback @<file>` (or `-` for stdin); corex
stores it in `sessions/<id>/hand-back.json`, `epic show` shows it whole as
`hand_back` (`by`, `at`, `body`), and only once it is stored is it kept in
the Hub's inbox, once, which rings the personal agent. The personal agent
reads `hand_back`, tells you what was handed back, and closes it as your
Hub's standing instruction says (such as an `epic-close` skill), or, with
none, asks whether to close it. A pane label that reads `hand-back: …` signals
nothing. With no standing instruction it runs `corex epic close
<session_id> --asked "<your words>"` only on your words; the close kills the Epic's Rex session (what
its panes showed is gone), parks its agents as `epic_closed`, removes their
mailboxes and forgets their identities (a closed Epic is never revived), and
unlinks it. Once the Epic is recorded closed, its worktree goes back to
git-slot under the lease its open recorded (`git-slot park <slot> --lease
<lease>`), and the result's `slot` says how: `released`; `ended` when the
slot is no longer the Epic's occupancy (you parked it and git-slot gave it
to someone else since), so the successor keeps it; `kept` when git-slot
refused (`dirty`, `unpushed_commits`: the slot and its work stay as they
are, and `slot.worktree` counts its `dirty` paths and `unpushed` commits); or
`uncertain` when git-slot gave no answer. A kept or uncertain slot
stays on `epic list` with its next action, and running the close again once
it is settled releases it. `corex epic diff <session>` reads an Epic
worktree not yet released, live or closed, without changing it: the dirty
paths (`git status`), the commits no remote-tracking ref reaches as of the
last fetch (with no remote, those past the branch's start), the stat since
the branch started, and with `--patch` the patch, cut at
`--max-patch-bytes` (lists at 200 entries; `truncated` names what was cut).
Git runs with no optional locks, fsmonitor, external diff, or textconv
driver, and fetches nothing. It does not read the repository's own
configuration, which the Epic's agents can write: a filter or driver defined
only in `.git/config` is not run (one in your own `~/.gitconfig` is). The release never fails or undoes the close, and
the lease holds whatever branch the lead switched to in the slot. A personal agent closes only an Epic linked to its
Hub or session; another Operator closes any Epic the records know (`--hub DIR`
narrows it to one Hub's), never a Hub's session. Unless `--force`, it refuses one whose agents are still working, waiting on a
dialog, holding a draft, running leftover commands, reporting no state, or
holding unread mail that would wake them (non-urgent `--notify passive` mail, a
closing status or a `done` reply, never does, and stays unread; for `epic close`
specifically, frozen unread mail in a stopped Epic and unread mail on an idle
agent whose current turn ended in `TurnError` do not hold the close). Unless
`--force` it also asks git-slot, before it ends anything, for a dry run of the
worktree's release, and refuses (exit 5) when git-slot would keep the slot
(`worktree_dirty`, `worktree_unpushed_commits`, or `worktree_<its code>`) or
gives no answer (`worktree_unchecked`; it has 2 minutes, and the refusal says
when they ran out), while the lead can still commit and push; work squash-merged on the last fetched origin counts as delivered.
Forced, it closes and the slot stays intact on `epic list` (`--force` never
discards git data and never bypasses `--hand-back` or grant-revision fences);
once closing is authorized (`--asked` / standing instruction), Operators and
Coordinators need no separate user confirmation to add `--force` for stopped,
wedged (`turn_error`), or superseded Epics after `epic diff` confirms no
uncommitted user work is abandoned. Nothing closes an Epic on its own, and a
session you started yourself is yours to close.

Both commands take `--op-id ID` (at most 256 bytes, no control characters),
which makes a retry safe, from whichever Operator of the same Hub retries it
(the request is identified by its Hub, or with none the personal agent's
session). An op record whose request hash differs from the retry's is refused,
`op_id_reused`, with no effect; that includes one a version before 0.27
recorded under a hash that named its caller, and one for another project. Check what that op did first
(`epic list`, `epic show`): a new op id is a new request, and for an open it
starts another Epic. `epic open --op-id` records itself, with the sessions
Rex has, before it asks Rex for the new one, and the new session and its
lead's block before it waits for the lead, so running the same command again
after a timeout or a crash never starts a second Epic: it finds the session
the first run started, relinks and reconciles it, and prints
`"replayed":true`. It starts one only when Rex shows the first run created
none, and when it cannot tell which new session is its own, it says so and
starts nothing. `epic close --op-id` is recorded once
its guards pass and before the kill, so a retry finishes the kill, the
parking, and the unlink, even once the link is gone. The same op id for
another request is refused, and a session Rex no longer has is reported, not
replaced. Every Epic, with or without an op id, records its lifecycle in
`sessions/<id>/lifecycle.json`: `partial_start` once its session exists,
`opened` once the lead is adopted, `hand_back`, and `closed`, never
moving back. Each hand-back carries a `seq` and a `digest`
(`sha256:` of its body, line ends and surrounding blanks aside): recording
the same report again keeps its `seq` and adds no Hub inbox entry, a new
one takes the next.

### After a Rex restart: `epic revive`

A Rex server restart (or a reboot after which Rex restores its sessions) keeps
an Epic's session, tabs, and block ids, and kills the agents in them: each
block comes back as an idle login shell under a new server instance, while corex keeps who ran where and the conversation each ran as. Run

```bash
corex epic revive <session_id> --dry-run    # the plan: who resumes where; nothing typed, opened, or written
corex epic revive <session_id> --asked "<your words>" --op-id <id>
```

from a terminal of your own, or have your personal agent run it. It refuses a
session with no Epic lifecycle or one Rex no longer has (exit 4) and a closed
Epic (exit 5), then releases the leases of agents that died with the server and
resumes, in the block each ran in, the Epic's lead and every other
agent of it that died where it ran (its process gone, or its pane taken over)
rather than leaving; a retired, replaced, or session-ended agent stays down.
Each resumes its latest conversation (`claude --resume`, `codex --no-daemon
resume`, `agy --conversation`, `pi --session`) on the model and effort it last
used, and its handle, mail, and lineage come back with it. Claude Code and Codex record those in their transcripts (a model a
skill picked for its own turn does not count); an agent of another harness, one whose transcript
cannot be read, and one whose last model is of another family than its role's
routing names on its harness come back on what they were launched on, the last two
with a `note` that says why. The permission mode is always the launch's. It is told to read its mail and act on it, and not to resume earlier
work, finished, unfinished, or cancelled, unless that mail or you say so: an
agent the restart cut off waits, and a message to the lead sends the Epic on. An
Epic you stopped (`epic stop`) comes back stopped (`stopped: true`), its agents
at rest and their mail untold until you write to its lead. The command is typed into a block only when no other agent holds it,
its foreground is a shell, and its screen shows a fresh shell's empty prompt
of a common shape (a draft, a command run there since the restart, or a custom
prompt corex cannot read shows more or other); otherwise that agent is
`refused` with the reason and nothing is typed. Every launch is recorded before
it starts, so a retry after a timeout or a lost reply waits for it, or cancels
it if it never ran, rather than starting the conversation twice. A lead's block
that was closed gets a tab of its own instead (`respawned_window`). An agent
already live is left alone (`already_live`), so running it again resumes only
what is still down. Rex may have resumed Claude Code by itself by then, with the
flags of its launch: when those are not the settings the agent last used, its
`note` says so, and you switch it in its pane if you want them back. It waits up to `--timeout` (90s) for each to be adopted,
starts the session's watcher (which rebuilds the view), and exits 0 when every agent
is `ready`, else 7 with each agent's `action` and `status` in `data`.

### Grant receipt

The Epic's lead (its implementer, or a design Epic's architect, whichever
nobody summoned) gets a grant receipt at the end
of its start notice. corex builds it from the grant it stored when the
Epic opened, never from mail, and no other agent gets one:

```
Grant receipt (recorded by corex when the Epic opened, from the words the personal agent relayed; a record, not the user's signature):
- relayed_by: <handle> (personal agent)
- relayed_at: <RFC 3339>
- grant_path: <path>
- contract_path: <path or (none)>
- contract_sha256: <hex or (none)>
- contract_sha256_ok: true|false
- complete: true|false
- asked_verbatim:
> <each line of your words, control/bidi/ANSI shown as \u202e, \x1b ...>
- next_action: corex epic grant <session_id> (<why>: read the whole grant before you act)   (only when complete is false, instead of asked_verbatim)
Goal: <contract path>      (when there is a contract)
Grant: <grant.md path> (user's words relayed verbatim by personal <handle>, recorded by corex)
```

`contract_sha256_ok` is computed again from the contract's bytes when the
notice is written. `complete` is true only when the whole receipt fits the
notice and the contract still matches its digest (a grant without a contract
has nothing to check). Otherwise `complete` is false, `asked_verbatim` is
left out entirely rather than cut (a cut restriction would read as a wider
grant), and the lead runs `corex epic grant <session_id>` before it
acts. The receipt shows that corex recorded what the personal agent
relayed; it is not your signature.

### Crew selection

The personal agent's role prompt owns the choice of crew: `--crew design`
when you want a design or architecture decision, several designs compete, or
you name the design crew; otherwise no `--crew`, and an implementer leads the
contract's Slices from the Epic's worktree with skill `run-goal`, which sets
how many there are, their order, and what runs in parallel.

### Hub

A Hub is a directory where your personal agents work: `ME_HUB`, else the
`hub_dirs` in `$XDG_CONFIG_HOME/corex/config.toml` (which `hub add`
and `hub remove` keep, and only you run), else `~/me`, each with symbolic
links resolved. `hub list` prints them. `config.toml` holds `hub_dirs`, a
list of absolute paths, and nothing else: it is read strictly, so a key corex
does not know, a value of the wrong type, or an empty entry fails every
command that reads it (exit 5, `invalid_config`, naming the file) instead of
being dropped; keys are spelt exactly (`HUB_DIRS` is unknown). A listed
path that resolves to nothing is skipped, a relative one resolves against
each command's working directory (`~` is not expanded), and one that is not
a directory is still listed; `corex config validate` (and the `config`
check of `install status`) warns about each, and `hub remove` drops it. A Rex session is either a Hub's or
an Epic's, never both:

- An agent started in a Hub directory with no role label and no summon
  becomes `personal` by itself, and its session becomes a Hub session. A Hub session admits personal agents only: a pane labelled with
  another role, or a summoned agent, gets no mailbox, only a notice that
  multi-agent work opens an Epic.
- Such an agent started in a session where an agent of no role, or a worker,
  already runs (and no Epic's policy or crew) is refused before anything
  changes: no mailbox, and the agents there keep theirs. Its notice names the
  blocking agent, its window, session, and server, and when that agent is
  alone in its window, the two commands that move the window to a session
  of its own (`rex -S <server> session new`, then
  `rex -S <server> window move -s <session> <window> --to <new session>`).
  corex moves nothing; after the move the refused agent is admitted at
  its next prompt, with no restart, and the moved agent keeps its handle in
  its new session. A shared window or a worker gets no move advice: start the
  personal agent in a Rex session of its own. In the other order (the Hub's
  agent first), an unlabelled agent from outside the Hub still becomes
  personal there.
- `agent join` refuses to turn a personal agent into anything else
  (`personal_role_locked`), another role into a Hub session
  (`personal_session_pure`), and a personal agent into an Epic's session
  or one where an agent of no role runs (`epic_session_no_personal`), each
  with exit 6. A Hub session's agents
  never summon. An Epic opened with `--cwd ~/me` stays an Epic.
- A session that already holds both kinds keeps its agents and admits no new
  agent and no role change (`policy_conflict`).
- A Hub session also holds consultants, each started by `consult open` and
  admitted from its launch receipt only, never from a `consultant` label or a
  join. They make the session no Epic's, and an unlabelled start beside them
  still becomes personal.

#### Consults (Hub L2)

A question you want to watch or steer in a pane is a consult: a consultant in
a new tab of the live Hub session, beside your personal agents, with focus
left where it was. The Operator (your personal agent, or your shell) runs:

```bash
corex consult open login-design --cwd ~/projects/x --asked "开个 codex pane 聊聊登录设计" --harness codex --op-id me:consult:login
corex consult list [--include-closed]
corex consult close <block> [--force]
corex consult close --op-id me:consult:login   # or --receipt <id>: a launch Rex never confirmed
corex consult list --fields name,receipt_id,status   # the receipt_id of a launch opened with no --op-id
```

`consult open` never creates a session: with no live Hub session it exits 4
(`no_hub_session`), with several 5 with their ids (`--session` picks one). It
writes one launch receipt before Rex opens the tab; the tab runs a bootstrap
that binds its process to the receipt and executes the harness's ordinary
interactive form (`claude -- <brief>`, `codex --no-daemon -- <brief>`,
`agy -i <brief>`, `pi -- <brief>`) with its native approvals, so a mail
approval waits in the tab. The same `--op-id` replays the launch, even after
close; another request under it, or a launch whose Rex reply was lost, is
exit 5 (`uncertain_binding`, with its `receipt_id`). Once you have closed any
tab it opened in Rex, `consult close --op-id` (or `--receipt`) dismisses that
launch, and its op id then replays as closed. Every process of a consult is refused as the Operator and as the
user (`consult_process`, exit 6), whatever its environment.

The consultant mails one actionable summary to the personal agent that opened
it when you conclude, and answers any personal agent of the Hub by handle
(`personal_consultant_same_hub`); it mails no other consultant or worker,
and nothing reaches the Hub inbox or a link. `consult close` checks
that the consultant is at rest (`--force` skips only that), then that the
block is still the consult's (refused even with `--force` when another
program or pane is there), and then ends the consult's own process, which
Rex follows by removing its tab, so nothing else is ever closed; a process
that does not exit is reported and left running; closing the tab or quitting the harness ends
it too, and `agent collect` retires its lease. Mail it sent before it ended
stays readable.

The personal agents of one Hub share its Epics: links, `epic list`,
`epic show`, `epic close`, and `epic materialize` treat any of them alike.
A personal agent mails only the other personal agents of its Hub, by handle
(`mail send --to <handle>`, `mail reply`), in one Rex session or across the
Hub's sessions (`personal_peer_same_hub`): only an ordinary send or reply
passes, never a notify or a relay, and the Hub's inbox keeps none of it. No
agent of an Epic mails a personal agent
(`personal_reaches_only_its_hubs_personal_agents`).

Each Hub keeps an inbox of what its Epics told the Operator, whether or not a
personal agent was live: every hand-back (`handback`, its `seq` and digest),
each wait of an Epic's agent on you and each departure of its lead
(`attention`, subject `waiting_on_the_human` or `lead_departed`), each
question of its lead (`attention`, subject `lead_question`), each answer of
its lead to a message of yours (`attention`, subject `lead_answer`, its
`in_reply_to` your message), your
messages (`operator`), and messages to its projects (`message`). corex keeps each Epic-side entry once, by its
dedupe key, and rings the personal agent that owns the Epic (the one that opened it),
once, while that agent lives. Otherwise the entry shows on your desktop once
and waits in the inbox: when no owner lives, when the owner left with the
ring unread, and when corex cannot tell whether a ring arrived. An endpoint of
the Hub that you registered with `--human-surface` tells you in the desktop's
place: the desktop stays silent when the endpoint reports the delivery
accepted, and shows the entry when the endpoint is down, or has not begun or
finished the delivery within 30 seconds. The owner
is rung when it comes back. An entry nobody heard when its Epic closes shows
once and rings nobody. With `COREX_NO_DESKTOP` set the notice stays owed. A guard denial, your
own messages and stops, a settled amendment, a personal agent's own proposal, and an
entry of a kind or subject the bell does not know ring nobody. The ring is mail whose body quotes the entry (at most 2 KiB) and
ends with its `hub inbox` pointer, so one drain triages it; a hand-back's
report stays in the inbox. On a Mac with Rex open, a click on a desktop notice
about an agent or an Epic brings Rex to the front at the pane where you can go
on with it: the agent that waits, or the Epic's lead. Rex shows such a notice
itself, while its setting Terminal notifications (Settings > Notifications) is
on; otherwise, and when the pane is gone, the notice comes from macOS and leads
nowhere. Entries of the kinds
`narrator` and `reply` that older versions wrote still read. It is
an append-only file per Hub directory, read with no Rex at all:
`hub inbox [--since SEQ] [--wait 5m] [--session S] [--kind K]`. Each page's
`store_id` names the store its seqs number: when it is not the one you kept
with your `--since`, numbering started over, so read from 0. `hub send
<session> --body …` starts a topic with an Epic's lead and `hub reply <seq>
--body …` answers an entry; both keep your words in the inbox and mail them to
the lead, in its own name, as a control directive under `hub:<seq>`
(`corex_operator_relay`, only for an Epic linked to that Hub, with a live
lead). With `--op-id` a retry finds the entry it kept and mails it again
only when the lead's mailbox holds no copy. A lead asks you with `epic ask
"<question>" [--choice "<answer>"]…`; `hub reply <seq> --body 2` picks its
second choice, and any other words answer it too. A lead that runs a goal
contract asks what the contract tells it to ask; any other call the contract
reserves waits in its hand-back, under Blocked on me.

`epic stop <session>` interrupts what an Epic's agents are doing and keeps the
Epic: no doorbell is typed into them, and no hook tells them of mail, until
you write to the lead again. Until then `epic list` and `epic show` say
`stopped: true`, in text `opened (stopped)`; a cancel in an ACP client shows
the same way.
`epic list` and `epic show` say `opened_by: acp` for an Epic an ACP client
opened and drives.
An event of your own programs (`hub notify`) is a row of no Epic (`notice`)
and shows on the desktop once. A personal agent's start
notice counts the linked Epics whose hand-back waits for you, and `epic
list` keeps showing them until you close each one.

The personal agent that opened an Epic owns it: its reports ring that agent.
Once it is gone, they show on your desktop, and any personal agent of the Hub
can take the Epic over. `corex hub take` lists the Epics that wait with no live
owner (a starting personal agent is told how many), and `corex hub take
<session>` makes the calling agent the owner: it gets the latest report, the
contract, and the open questions and amendments, and is rung from then on. A
live owner is refused by name (exit 5); `--force` takes the Epic all the same
and tells that agent.

A **project** is a folder directly under a Hub's `projects` directory, by its name. A
personal agent first started in one has that project for good, wherever it moves or is
resumed, and one live agent holds a project at a time. Another one opened there keeps
its name but does not hold the project: its start notice says who does, and it gets the
project at its next start once the holder is gone. The tab of a holder shows the project
before the handle. `corex project list` lists the projects, their folders, who holds
each, and their open Epics. An agent started before this version, or anywhere else, has
no project and works as it did.

Up to v1.12.0 a project was called a desk. `corex desk`, `--desk`, and `--no-desk` are
refused now, each with the same command in today's words (for one with a long text, the
command to give it to). What an earlier version recorded is read as it is.

You can give a project a **Coordinator**: `corex project appoint <project> --repo <dir>
--asked "<your words>"`, and `corex project dismiss <project> --asked …` ends it.
Whoever holds the project is the Coordinator, from that moment and with no restart; its
pane says `coordinator` and its tab `<project> · coord(<handle>)` from your next prompt
to it. An agent opened beside it is a `standby`, which takes the project at your next
prompt to it once the Coordinator is gone. The first appointment names the project's
repositories, or `--repo none`; `corex project list` shows who is appointed, since when,
and on what words. Only the Coordinator and you, from your terminal, open, close,
revive, take over, or unlink the project's Epics; every other agent writes to the
project with `corex project send`. With nobody holding the project, corex opens a
Coordinator in a tab of the Hub's Rex session: when you appoint one, and later once for
each task, hand-back, or question that nobody is there to hear, never for an answer or a
message sent with `--informs`. It starts the first harness of `[role.coordinator]` in
`routing.toml`, or what you said with `--harness`, `--model`, and `--effort`. A start
that fails after its tab opened pauses that project until somebody sits down there or
you appoint again; a folder you never trusted is refused before any tab, and `corex
trust grant` on the Hub's directory covers all its projects. `corex project appoint
<project> --replace --asked …` puts a new agent in the place of the one there, whose tab
stays.

A task written to such a project comes back to whoever sent it. The Coordinator opens
its Epics with `corex epic open … --for hub:<seq>` (`--for none` when they are for no
task), and when the last one closes, corex answers the sender with what was handed back,
whoever closed it. Each reply of the Coordinator rings the sender. When a task has neither
an answer nor an Epic and the Coordinator leaves with no other to come, or its turn ends in an
error, its sender and your desktop are told. When you end the appointment, the tasks nobody
began go back undone. `corex hub take --request <seq>` has the result come to another
agent when the sender is gone.

An Epic for no project in one of its repositories needs `--no-project`. `corex epic
open` also names the Epics other agents have open in the same repository. A project you
appointed nobody for works as before.

An Epic the holder opens belongs to the project, not to the agent: its reports ring
whoever holds the project at that moment, and the next agent there is shown every open
Epic of the project with what waits on it. With nobody there, and no Coordinator to
open, a report shows on your desktop once, names the project and its folder, and waits
for the next agent you open in it. From a terminal, or from an agent of no project,
`epic open --project <name>` opens an Epic for a project; its result says who holds it.
A holder opens Epics for its own project only, and an agent that does not hold its
project opens and takes over none. Every Epic opened, by you or an agent, shows one
desktop notice.

`corex project send <project> --body …` writes to a project, from a terminal or from any
personal agent (an Epic's agents cannot). The message goes the way a report goes: it
rings the holder, opens the project's Coordinator, or shows on your desktop once and
waits, and the result says which, and why when none was opened. It exits 0 once the
message is kept. `--asked` carries your own words apart from the sender's. `corex hub
reply <seq>` answers it: the answer rings the project or the agent that sent it, or
shows on your desktop when that was you. Until then the message is on the project's list
and in its holder's start notice.

### ACP clients

`corex acp` makes corex an agent of any editor or program that speaks the
[Agent Client Protocol](https://agentclientprotocol.com) v2 on stdin and
stdout. Give the client this command:

```json
{ "command": "corex", "args": ["acp"] }
```

Your first message in a session opens an Epic in the directory the client has
open, named by the message's first line without its Markdown marks; its lead
works there, not in a worktree of its own. A message that names
a goal contract by its absolute path runs that contract. The lead's questions
appear in the client, where a number or your own words answer them, and its
hand-back ends the turn. Later messages go to the same lead. Cancel stops the
agents and keeps the Epic; closing the session closes it. Quitting the client
stops nothing: the agents go on in Rex, and resuming the session shows where
they are. The directory must be trusted (`corex trust grant`).

`corex acp` is refused where `corex epic open` would be, such as under an
execution-plane launch (`execution_fence`). `corex acp --dangerously-skip-permissions` takes whoever starts
it for you: use it only for a program you would let run your agents. Even then
it reaches only the Epics it opened, approves no amendment, and is refused to
an Epic's agents, consultants, and nested agents. ACP v1 is not supported.

### Design Epics

With `--crew design` an `architect` leads, briefed read-only (no
`run-goal`). It takes one seat of an architect council itself and summons
the rest with `agent summon architect --council`, so a Claude lead seats
Codex and Antigravity beside it, or only the seats it wants, one
`agent summon architect --harness codex` at a time. It drafts the spec and goal files outside
the repository and hands them back with `epic handback @report.md
--artifact spec.md=@/tmp/design/spec.md`: at most 16 files, 256 KiB each,
1 MiB in all, stored byte for byte with their SHA-256 under the hand-back's
`seq`. `epic artifacts <session>` lists them, and `epic materialize
<session> --into DIR [--seq N]` writes them for a linked personal agent or
for you. It checks every stored file against its digest first, and refuses
to overwrite a file you changed since the last materialize unless
`--replace`. The Epic stays open after a hand-back: a revision you ask for
goes to the lead with `hub send` or `hub reply` and comes back as the next `seq`.
Once the lead has such words, the hand-back before them no longer closes the Epic:
`epic close` refuses it (exit 5, `hand_back_reworked`), with `--force` too, until the
lead hands back again.

`corex epic list` is the read-only cockpit of a Hub: its linked
Epics (lifecycle, whether one is stopped, hand-back, goal path, narrative, Slice progress — `null` when
unrecorded — and whether the session's watcher has written a view). `progress` is what the lead
recorded. When the lead worked on and forgot to say so, `observed` stands beside it: what corex
saw since in the commits on the Slices' branches and the mail with the reviewer, with the
evidence for each Slice, and never one taken for approved or done. corex looks every
30 seconds, so the list may be that much behind. `--include-closed`
with optional `--closed-within` (default `24h`, max `720h`) also appends
archived projections of recently closed Epics of the Hub. `epic show <session>`
opens one linked Epic (its view, or its lifecycle alone before the session's
watcher writes one; unlinked closed Epics are read from `epic list --include-closed`).
Neither moves mail or starts anything. A personal
agent runs them in its own pane; you run them from outside Rex, with
`--hub <dir>` or `--personal <handle>` to pick the Hub (default: the default
Hub). The answer does not depend on how many personal agents are live.
Inside Rex, `epic show` also serves the Epic's lead; any other
agent is refused, as is a command running under one (`env -i` included, by
its process ancestry), and a harness session no hook adopted. `epic show`
returns
what closing an Epic needs, `hand_back.body` uncut and the grant checked; `--fields`
names the rest of the view. In text, `epic show`,
`hub inbox`, and `epic amend list` print a summary for a person: a long body
stops at 20 lines and `epic show`'s mail at the 10 newest, each with the
command that prints the rest.

`corex stream panel [--session S]` is your panel on a Rex
session (the floating `rex-amq-ui` reads it): the `stream events` stream of
your session, or of S, whose snapshot also carries a `panel` field with the
session's label, its crew (with lead and members), what waits on each live
agent (`turn_error`, `waiting_on_the_human`, `stalled`), its stored view (or its lifecycle or hand-back alone, with a
`no_view` gap), and, in a personal agent's session, a `cockpit` summary of
each linked Epic. A change is told as an `upsert` with `entity: "panel"`;
a view rebuild that moves only the view's cursor is not a change. It
reads only, like `stream events`. It is the Operator's: an Epic's agent, a
process under one, or a run under an execution-plane launch is refused before
Rex is asked.

### Custom crews and roles

Your own crews and roles are read from `.agents/crews/` in the project (or a
parent directory), then `~/.config/corex/crews/`, the first that has a file
winning: a crew is a directory holding `team-conventions.md` (optionally with
a `lead:` / `members:` header) and, optionally, `<role>.md` for a role that
works differently in it; `roles/<role>.md` holds roles for any session. The
format follows [Runner](https://github.com/yicheng47/runner)'s crew examples,
which the built-in prompts are rewritten from.

- A crew or role no built-in one names is read whole: `agent join <crew>`,
  `epic open --crew <crew>`, and `crew show` take it like a built-in one.
  A crew of yours is led by an implementer, as its Epic opens: its header
  may name `lead: implementer` or no lead, and members of any role but the
  two below. A malformed one is left out of `crew list` with a warning, and
  `crew show <crew>` says what is wrong.
- A file for a built-in crew or role adds to it: the built-in text comes
  first and whole, and yours follows under `## Local additions (<file>)`,
  so an upgrade still updates the built-in part. An agent's briefing
  carries your additions apart, after the built-in prompts, which win where
  they differ, and names their file instead when the notice runs short. A
  built-in crew's lead and members stay its own: a `team-conventions.md`
  for it with a header is not read.
- `personal` and `consultant` are built in only: a file for either is never
  read, and no crew of yours may name either as its lead or a member.
- A file is opened only inside its crews directory (a symbolic link out of
  it is not followed), when it is a regular file you own that no one else
  can write, of at most 64 KiB, named as a crew or role is spelt (lowercase
  letters, digits, and dashes; `QA.md` is not `qa.md`). `crew list`
  (`data.ignored`) and `crew show` warn about every file that is not read,
  and why, and an agent's briefing logs it to `logs/hooks.log`.

`crew show <crew> --role <role> --text` prints the briefing as an agent gets
it, naming each file it comes from.

The agent guide covers `corex mail send`, `mail drain`, and `mail reply`, and
agents open peers themselves: a tab of its own in its session for each peer on the same task
(a pane beside it when you ask), a new session for another task or project. A peer
sends what it produces, a design doc or report included, back to the agent
that briefed it instead of opening a preview pane, so that agent decides what
you see. To start one by hand,
label its pane `"<role> | <task>"` (the agent takes the role and shows it
before its handle, the task after it) and give it a first prompt (an agent gets its mailbox
when its first turn starts):

```bash
rex split --split=right --focus=false --label "reviewer | review the diff" -- codex --no-daemon "Review the diff; report to claude over AMQ"
```

Inspect state:

```bash
corex agent list          # agents in this Rex session: handle, kind, role, tab, state, unread
corex agent list --all    # also this session's departed agents reserved for a resume, and the personal agents ordinary views leave out
corex agent list --fields handle,agent_session_id,cwd,delivery   # any field of an agent, as JSON off a terminal
corex agent list --fields handle,activity   # looks at each pane: its state, and the detect rule behind it
corex epic show   # a session's view (its watcher writes it; its lead and a linked personal agent read it)
corex stream events       # stream this session's agents and mail as NDJSON (read-only; --tab, --session S, --all: every session, offline handles included)
corex stream panel        # (you, not an agent) events of this session plus its panel: label, crew, attention, view, cockpit
corex agent await <block> # wait for an agent you started; prints its outcome
corex agent collect       # reconcile this session with Rex: park agents whose pane closed or process died, bring back dead wakers; outside Rex, every record, roster mailbox sweep, and bounded history cleanup (720h / 100MB per mailbox); exit 7 when it could not settle everything
corex agent retire <handle>...   # close finished peers' panes, each once it is at rest, without a crash report (not rex block close)
```

Mail through the gateway. One AMQ root holds every Rex session, and corex keeps sessions apart: members of one session (one Epic) mail each
other, sessions never do, and a personal agent reaches only the other
personal agents of its Hub (an Epic's lead hears the Operator through `hub
send`). corex's own mail commands run amq as the caller,
check that policy first, and record where sender and recipients were, so a
refusal is immediate and names its reason:

```bash
corex mail send --to codex-01 --subject S --body B [--notify wake|passive] [--follow-up 30m] [--news-within 20m] [--reminder-notify wake|passive]   # mail wakes its reader unless you say passive; also mail reply <id> (same flags), read <id>..., drain, list, thread <thread>, trace <id> [--follow], dlq
corex mail drain          # take your unread mail, each body capped at 16 KiB (the rest spills to a 0600 file named in full_path); --for-turn orders urgent -> wake-eligible -> passive digest + remaining counts through the gateway
corex mail trace <id> --follow  # follow authorized recipients' delivery, receipt, and scoped replies without leaking other Epics or roots
corex epic link <epic-session>       # (a personal agent) link that Epic to your Hub: its view, its hand-backs, and your word to its lead
corex epic unlink <epic-session>     # revoke it
corex epic show <epic-session>   # an Epic's view (its lead, or a linked personal agent)
corex epic list [--include-closed] [--closed-within 24h]   # read-only: Epics linked to your Hub, where each stands, and what waits on you with the command for it
corex epic progress [S1=STAGE[:TITLE]...] [--summary S] [--branch S1=B] [--note S1=N] [--drop S1] [--replace | --clear]   # (the Epic's lead) say where its Slices stand; --progress S1=review on mail send, mail reply, agent summon, and epic handback says it with the message (`mail read <id>...` reads its session's mail)
corex epic handback @report.md       # (the Epic's lead, last) record its final report; epic show shows it as hand_back
corex epic revive <epic-session>     # (you or a personal agent) after a Rex restart, resume the Epic's agents in their own blocks
corex hub take [<epic-session>] [--force]   # (a personal agent) own an Epic whose owner is gone; with no session, list them; --request <seq>: a task's result comes to you
corex project list                   # (the Operator) the Hub's projects, their folders, who holds each, their open Epics, and unanswered messages (--project: one)
corex project send site --body "…" [--asked "…"] [--op-id ID]   # (the Operator) write to a project: rings its holder, opens its Coordinator (--informs: only informs, asking nothing), or waits for the next
corex hub notify --ref inbox:42 --event-id ev-1 [--hub ~/me] [--summary "…"]   # (your program) keep an event in the Hub's inbox and show it on the desktop
corex hub inbox --since 12 --wait 5m   # (the Operator) what the Hub's Epics told you, Rex down or not
corex hub reply 12 --body "yes, merge it"   # (the Operator) answer entry 12 to its Epic's lead; hub send <epic-session> --body … starts a topic
```

corex sets the caller's identity and root itself; `mail send` has no
flag for either, and an unknown flag exits 2. Mail an agent arrives at is checked again before it is
announced: what the policy refuses moves to a quarantine, unread. Mail sent
with `amq` directly carries no record of who sent it, so it never reaches a
personal agent (`unverified_sender`), whatever `--me` it names.

`hub notify` is how a program outside Rex (an Inbox entry, a launchd timer)
tells you of an event. It keeps the event in the Hub's inbox as a row of no
Epic (`notice`: the ref, and the summary as untrusted data) and shows it on
your desktop once; it rings no agent and needs no Rex. `--hub DIR` names the
Hub, else the default one keeps it; with none configured it fails (exit 5). A
repeated `--event-id` adds no row and answers `deduped`, one reused with
another `--ref` is a `conflict` (exit 5), and `shown:false` means the notice is
still owed: the desktop failed or `COREX_NO_DESKTOP` is set, and a repeat or
the Hub's next sweep shows it. It is the Operator's: an Epic's agent, a process
under one, a consult's process, or a run under an execution-plane launch is
refused (exit 6, `guard_denied`); a launchd timer that calls it is not one.

An agent shows what it is working on after its role and handle in its pane's
label (`reviewer(claude-01) | fix login redirect`) with `corex agent title
"<task>"`; its identity notice tells it to, and Claude Code and Pi, whose
sessions start before the user asks anything, are asked once more at their
first prompt.
A peer launched in a pane labelled `"<role> | <task>"` starts with that task.
The task follows the handle into any pane it is resumed in. Claude Code, Pi, and Antigravity show the same
label as their own title (Claude Code from the next prompt after a change, Pi
within about 30 s, agy at its next state change); Codex cannot without its
shared daemon. When the Rex session is named for an Epic, the conversation
title of Claude Code and Pi (the one `/resume` lists) carries it in brackets,
`reviewer(claude-01) | [auth-refresh] fix login redirect`; the pane label and
agy's window title do not.

`agent list` resolves the caller's current session from its identity (see
`agent env`); it requires a Rex terminal and fails if the session cannot be
resolved. It uses the current layout, so moving a block to another session
changes which session discovers it; its `role` shows each agent's role
and its `tab` the tab it is in now. `--all` includes departed agents last recorded in this session, never
agents from other sessions. It only reads: it neither reconciles records nor
repairs wakers. `mail send` brings back a dead waker for each recipient after
it delivers, so an idle agent hears its mail again, and `agent collect`
reconciles the session (records where moved agents are now, parks the dead)
on request. Use corex's `agent list`, not the shared mailbox
directory from `amq who`.

### Agent guide and the start notice

The agent guide ships in the binary as 6 topics of at most 8 KiB each:
`session`, `mail`, `epic`, `amend`, `setup`, and `client`. `corex skill list`
prints the index (at most 1.5 KiB), and `skill show <topic> --text` prints one topic. An
unknown topic exits 4 (`not_found`) and names the topics. The skill stub
`install setup` installs holds that index and tells the agent to run `skill
show <topic> --text`, so topic bodies always come from the binary you run;
`install status` reports the stub `outdated` when it differs from what the
binary would write, as after a `brew upgrade`.

An agent's start notice names its identity and its mail commands
(`mail drain`), and a role that can start peers is told to
run `skill show session --text` first; a personal agent is not. One allocator fits the whole notice into 9,000 UTF-16 code units of the
10,000 Claude Code takes from a hook, keeping the rest for join notes and
the mail line; when the join notes queued during adoption and the mail line
need more, the notice is composed within what they leave, so the whole hook
reply still fits the 10,000. The notice carries identity and mail commands, session-mates,
the task, the crew's conventions and the role's prompt, the lead's grant
receipt, a personal agent's pending hand-back and unowned Epic lines, and who stands for you.
When it does not fit, it gives up, in this order: the longer prompt becomes
a pointer (`crew show <crew> --role <role> --text`, or the file of a custom
prompt), then the other prompt, then the mates list becomes a count with
`agent list`, then the grant receipt drops `asked_verbatim` (`complete:
false`). A notice still over budget then is cut before its tail, which stays whole. Built-in prompts degrade the same way.

## Lifecycle

| Moment | What happens |
|---|---|
| Agent's first hook runs | Handle chosen (`<kind>-<NN>`; the role, from the pane label, kept in its identity), mailbox created, `amq wake` started, pane relabeled `<role>(<handle>)` (then `… \| <task>` once the agent names its task); it is told its session-mates and its crew and role briefing, and its session-mates are told it joined |
| Agent exits | `SessionEnd` retires its waker and tells its session-mates it left; the handle stays reserved for its session for 7 days |
| Agent crashes or its pane closes | The next adoption or `agent collect` notices and does the same, as does a send to it, or within seconds the session's watcher while an Epic's lead is live there |
| A finished peer is retired (`corex agent retire <handle>... [--force]`) | Its pane closes first (one that shows something else is never closed: while the agent runs elsewhere the retire is refused, exit 5; after its process exited the pane stays, `"pane":"left_open"`), then its lease is released as `retired` (waker retired, no "left" mail to the lead); a refused or failed close changes nothing; its `SessionEnd`, late hooks, and collection then change nothing. A closed pane's handle loses its mailbox unless it holds mail; its record stays for the Epic's view until the Epic closes. A lead uses this instead of `rex block close`, which reads as a crash. Refused for itself, a personal agent, a consultant, or the Epic's lead, an agent of another session, and, unless `--force`, one still working after `--timeout` (90 s) or holding unread mail that would wake it (non-urgent passive mail does not count) |
| Session resumed (`claude --resume`, `codex resume`), in any pane | Gets its handle back, with the mail that arrived meanwhile; so does a Claude conversation that moved to a new session id, found through its transcript, and an agy conversation `/resume`d by a new agy in the same pane, whose next hook adopts it |
| Mail sent to an agent that left | The sender's next hook says so once, naming who now runs in that pane and who is in its session |
| New session in a used pane | Gets a new handle; the previous session keeps its own. `/clear` in the same process keeps the handle, and `agent list --fields handle,agent_session_id` shows the new session |
| A conversation still running in one pane is resumed in another | The pane that holds it wins: the new pane gets no AMQ identity, is told `conversation <sid> is live as <handle> in <block>; this pane has no AMQ identity until that pane closes`, and its `agent env`, `mail drain`, and `mail send` fail; its exit ends nothing. Once the first pane's agent is gone, the new pane's next hook takes the handle over |
| Rex restarts | The agents die with the server; a conversation started again in a pane, by you or a tool such as `rex-durable`, takes its handle back with its unread mail. When Rex restores its sessions, the handle stays in its session and block and its Epic carries on. When Rex starts empty (`--restore=false`, or after `rex server stop --discard`) the handle comes back in the new session, but mail sent to it in the old one is fenced off and the old session's Epic does not carry over |
| Claude Code session moved to the background (`←`, `/bg`, `claude --bg`) | The pane that shows it, found by its title, is its pane; it is named afresh there, and the terminal session it came from departs. Until a pane shows it, it has no AMQ identity |

Codex's ephemeral background sessions can inherit the interactive process's
Rex environment. Hooks that explicitly report `transcript_path: null` do not
take over the pane's identity or receive its mail. Interactive hooks with a
transcript keep normal startup, resume, and lazy-adoption behavior. Older
hooks that omit the field keep their existing behavior.

## State

`~/.local/state/corex/` (override with `COREX_HOME`):
`amq-root/` (the shared AMQ root), `bin/inject` (the wrapper wakers run), `identities/` (who each handle is, one per handle),
`leases/` (where each running handle's agent runs: its block, process, and epoch),
`ledger/` (announced message ids), `window/` (join and departure notes waiting
for an agent's next prompt), `tabs/` (who names each tab: a follower, a crew,
or you), `inject/<handle>.jsonl` (every doorbell
attempt and why it waited, trimmed past 1 MB; `agent list --fields handle,delivery`
shows the latest as `delivery.doorbell`, e.g. `deferred` with code `box_not_found`
when corex cannot find an agent's input box), `cache/blobs/` (mail bodies past a read's
cap, 0600), `watch/` (locks of session watchers), `watchdog/` (open recovery episodes), `logs/watchdog.log`, `logs/<handle>.log` (amq
wake), `logs/watch-<session>.log` (a session watcher), `logs/hooks.log`
(hook failures; hooks run with stderr discarded), `logs/blocked.log`,
`logs/summon.log`, `logs/revive.log`, `logs/trust.log`, `logs/crash-<time>.txt`
(a redacted dump of a crash). The Hub directories live in
`$XDG_CONFIG_HOME/corex/config.toml` (`hub_dirs`).

Every log corex appends to but `trust.log` rotates at 4 MiB. The cap is a
rotation threshold, not a hard limit: the hooks, watchdog, summon, blocked,
and revive logs rotate before the line that would take them past it (a single
line longer than the cap is kept whole in a fresh file), and a waker's or
session watcher's log, whose file a long-lived child keeps writing, rotates
only when it is opened for a new child and is past the cap already, so a
running child keeps writing past it until its next start. Rotation renames
the log to `<name>.1`, replacing an older `.1`, so each log keeps one previous
generation; appenders take a lock on the `logs/` directory itself, so
concurrent writers rotate once and no lock file appears among the logs, and a
writer that cannot get the lock within 2 s appends (or opens a child's log)
without rotating rather than drop the line or fail the launch. `corex logs list` lists the regular files
in `logs/` (symlinks and directories are skipped) with their `kind`
(`hooks`, `watchdog`, `summon`, `blocked`, `revive`, `trust`, `waker` with its
`handle`, `watch` with its `session`, `crash`, `rotated` for a `.1`, or
`other`), `size`, and `modified`; it reads metadata only, so an agent may run
it. `corex logs show [NAME...]` prints their lines (default: every file) as
`{file, line, at, text}` items, the last 200 matching over all files ordered
by time (`--tail N`, up to 10000), filtered by `--since 2h` (a duration, `3d`
for days, or an RFC 3339 time; a line with no time of its own is kept when
its file was modified since), `--grep TEXT` (case-insensitive, matched on the
redacted text), and `--handle H` (the waker log `H.log`, plus JSON lines whose
`handle` is H); `--text` prints `file:line text`. Every line is redacted
(`key=value` and JSON keys named like a token, secret, password, API key,
credential, or authorization, whatever the JSON value's type, and corex's own
`COREX_SUMMON`, `COREX_RESERVATION`, and `COREX_CONSULT`; flags such as
`--token X` and `--password=X`; a URL's `user:password@`; `Bearer` tokens and
`Authorization` headers; environment variables whose name holds TOKEN, SECRET,
PASSWORD, PASSWD, API_KEY, KEY, CREDENTIAL, or AUTH; GitHub, GitLab,
Anthropic, OpenAI, Slack, and AWS token shapes; private key blocks, across
lines and across a rotation too, and a key body whose BEGIN rotated away
when its END follows), its control characters are shown as escapes, and a
line over 4 KiB is cut with a marker. JSON in a line, whole or starting
anywhere in it, is decoded and redacted by its structure: a secret key's
whole value at any depth, JSON inside JSON strings, and the value after a
secret flag in an argv array; JSON that does not decode is hidden from a
secret-looking key to the end of the line; a quoted value is read to its
closing quote, escapes honoured. `corex logs export --out FILE [NAME...]`
writes a `.tar.gz` holding `manifest.json` (the corex version, `created_at`,
the state directory with your home as `~`, and each file's name, size in the
bundle and on disk, mtime, and the bundled bytes' sha256) and `logs/<name>`
for each selected log, redacted the same way (not cut), with the same
`--since` and `--handle` selection as `show`; it creates `FILE` 0600 and
refuses one inside the state directory, judged by the identity of its
directory and that directory's ancestors (`failed_precondition`), or one that
exists (`conflict`), both exit 5, and `--dry-run` lists what it would write.
`logs show` and `logs export` are the Operator's, since the watchdog and blocked
logs carry other sessions' screen excerpts: an Epic's agent, or a run under
an execution-plane launch, gets `guard_denied` (exit 6). None of the three writes under
the state directory: no directory is created, no lock taken, no log rotated,
and no file read through a symlink (the directory is opened once and every
file is read through it); a missing `logs/` is an empty list, and a refusal by
the guard records nothing either. `--tail` keeps the last lines by time over
every file, a `.1` before its current file at equal times.

## Development

```bash
make check   # before every land, under 5 minutes; ci.yml runs it too
make gate    # every test that needs no Rex, with amq itself; full.yml runs it
make hil     # in a Rex terminal: the tests that need the Rex app
go test -timeout 30m ./internal/app -run TestX   # one test; COREX_REAL=1 runs it with amq
```

`make check` builds, checks the format, vets, checks that the files name no
real home directory (`scripts/check-home-paths.sh`), runs the CLI contract
(`scripts/verify-cli-contract.sh --profile tests/corex.env bin/corex`), the
check of who may call corex (`scripts/check-caller-fence.sh`), and the
`-short` tests under the race detector. The app tests run against `amq.Fake`,
in several processes, and files are not flushed to the disk (the build tag
`nosync`). A test that takes long says `testing.Short()`; its package keeps a
fast test of the same contract.

`make gate` runs the full suite with `COREX_REAL=1`, against the `amq` on
`PATH`, and fails when there is none; then it runs it again under the race
detector with `amq.Fake`, which the tests that watch or break a waker need.
Without `git-slot` on `PATH` the tests of the real one skip. Nothing waits for it before a land: run it by hand only when the
whole suite is what you change, and otherwise the test that would catch your
change (`COREX_REAL=1` when it is about amq).

`make hil` runs `internal/e2e` (scripted agents, each test on a private Rex
server with real `amq wake`) and the `rex` client against the server of the
terminal it runs in, where it opens one tab and closes it.

`internal/core` holds all policy and has no I/O; `internal/app` wires it to the
`rex` CLI (`internal/rex`), `amq` (`internal/amq`), and the state directory
(`internal/store`). `cmd/corex` declares every command once in the
`internal/cli` registry; `internal/out` is the only writer of stdout (the v:2
envelope) and `internal/fault` the closed set of error codes. `internal/hub`
resolves the Hub directories, `internal/blob` caps message bodies,
`internal/guide` embeds the agent guide's topics, `internal/trust` carries
folder trust, `internal/install` writes the hooks and settings, and
`internal/transcript` reads each harness's own transcript.
`internal/detect` judges a pane's status and screen by its harness's
embedded profile (input box, trust and countdown dialogs, status overrides,
the shell prompt revive types at); its box recognizers and dialog rules are
ported in part from the classifier of
[herdr-amq-adapter](https://github.com/est7/herdr-amq-adapter) and herdr-projects.
`docs/design.md` §9 lists every package.

Keep the `-timeout` when you run `internal/app` as a whole: it takes about 9
minutes in one process, and `go test` kills a package after 10 by default.
Run one end-to-end suite at a time: its hooks that exceed their budget under
several concurrent suites fail the test instead of retrying.

Three workflows run them on GitHub:

| Workflow | Starts on | Does |
|---|---|---|
| `ci.yml` | pull requests, pushes to `main` | `make check` and `govulncheck`, without amq |
| `full.yml` | tags `v*-*`, every night, by hand | the parts of `make gate`, with the amq that `scripts/install-amq.sh` pins and a pinned git-slot; for a candidate `vX.Y.Z-rc.N` also the release files, which it cannot publish |
| `release.yml` | tags `vX.Y.Z` | publishes the candidate's files unchanged, when `scripts/verify-promote.sh` allows it |

To release `vX.Y.Z`, push the tag `vX.Y.Z-rc.1` on a commit of `main`, once
`scripts/verify-promote.sh --rc vX.Y.Z-rc.1` allows it there.
`full.yml` runs the full suite and builds the four archives and `SHA256SUMS`
(`make dist VERSION=vX.Y.Z`); they already carry the final version. On a Mac,
run `make hil` on that commit and record it as the commit status `hil`, whose
description names the candidate and its files: `rc.N sha256:<the first 12
digits of the SHA-256 of SHA256SUMS>, <device>: <result>`, or
`rc.N skipped: <why>`. When something fails, fix it on `main` and push the
next `-rc.N` there. When both are green, tag the same commit `vX.Y.Z`,
annotated (`git tag -a vX.Y.Z -F message.txt`). The message pins the files that
were approved and carries the release notes as its body:

```text
vX.Y.Z
{"asset_manifest_sha256":"<the SHA-256 of the candidate's SHA256SUMS>"}

<the release notes>
```

Then run `scripts/verify-promote.sh vX.Y.Z`, and push the tag. `release.yml` makes
the same check again: the tag is on the highest candidate, whose `full.yml`
run is green and still has its files, and `hil` succeeded. It publishes the
files that `SHA256SUMS` lists, from the upload it checked, or fails when a
rerun replaced that upload, when the message does not pin that `SHA256SUMS`
(`scripts/check-release-pin.sh`), or when `hil` names other files. A published tag
never moves; a later fix is the next patch version.

Enable the repository's hooks once with `git config core.hooksPath .githooks`:
`.githooks/pre-push` then refuses to push a tag `vX.Y.Z` whose message has no
body, before CI sees it. The `update-corex.yml` workflow in
[loaful/homebrew-tap](https://github.com/loaful/homebrew-tap) then bumps the
formula on its own: it runs hourly and on `workflow_dispatch` (input `tag`),
and `release.yml` dispatches it right after publishing when the
`HOMEBREW_TAP_TOKEN` secret holds a token with `actions: write` on
loaful/homebrew-tap. Without that secret the release still succeeds and the
next hourly run picks it up; to bump it sooner, run
`gh workflow run update-corex.yml --repo loaful/homebrew-tap -f tag=vX.Y.Z`.
All of this needs `update-corex.yml` on loaful/homebrew-tap's default branch:
until it is there, leave `HOMEBREW_TAP_TOKEN` unset (a dispatch to a missing
workflow fails the release job after publishing) and bump the formula by hand.

## Adding another agent

[docs/adding-an-agent-kind.md](docs/adding-an-agent-kind.md) is the procedure:
what to probe in the new agent, which of its hooks map onto corex's
duties, the code to change, and the end-to-end checks to pass.

## Known gaps

- OpenCode is not supported.
- A departed handle's mailbox is kept; nothing archives old mailboxes yet.
- Cross-machine delivery is out of scope.
- In an ACP client, a lead that ends its turn with neither a question nor a
  hand-back leaves the session running until you write to it or cancel.
- An agent that ends a turn with mail it chose not to drain gets its next
  doorbell on amq's retry ladder, up to 2 minutes later.
- Antigravity's `/resume` of another conversation inside a running agy keeps
  the handle of the conversation it left.
- Antigravity subagents are recognized by agy's own conversation store
  (`brain/<parent>/.system_generated/subagents/`), which agy may change.

## License

MIT. Parts of `internal/detect` are ported from herdr-projects (MIT); see `internal/detect/testdata/NOTICE.md`.
