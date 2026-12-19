---
topic: setup
summary: The configuration agents run on: config.toml and routing.toml, validated and in effect; folder trust; logs
---
# Configuration

corex reads `$XDG_CONFIG_HOME/corex/config.toml` (`hub_dirs`, the Hub
directories, and nothing else) and the `routing.toml` of each crews layer
(a project's `.agents/crews/`, then `~/.config/corex/crews/`, then the
built-in one) strictly, keys spelt exactly. An unknown key or a value of
the wrong type in config.toml fails every command that reads it (exit 5,
`invalid_config`, naming the file); in a routing.toml it refuses every
launch. Both are the user's to edit; an agent reads them only.

```bash
corex config validate          # every file in effect: ok, absent, warn, or invalid
corex config show --text       # Hub directories as they resolve, every role's merged routing
corex config show --cwd <dir> --fields routing
```

`config validate` (and `config show`) fail (exit 5) while a file does not
read, and validate warns for a `hub_dirs` entry that is skipped (it
resolves to nothing), relative, or not a directory; tell the user which
file and what it says. `config show` names, for each role, the
`[role.<name>]` table that routes it (its own, or `"*"`), the layer and
file it comes from, each harness's model and effort, and the tables used
only with `--harness`. The `--dry-run` of `epic open`, `agent summon`, `consult
open`, and `epic revive` names the harness, model, and effort each launch
would run on.

## Folder trust

`corex trust list` shows every folder-trust grant corex holds, read only:
each item's `root`, `source` (`explicit`, or `root:<R>` when a declared
root granted it), `at`, `exists` (the root is still on disk), `claude`
(`trusted` or `absent`), `codex` (`trusted`, `untrusted` for the user's
own "no", `absent`, or `not_git`: Codex never asks outside git), and
`root_declared` (for a `root:<R>` grant, whether R is still declared).
A store corex cannot read fails the command; nothing is written.

```bash
corex trust list --fields root,claude,codex
```

Taking a grant back is the user's: `corex trust revoke <dir>...` (and
`trust root remove --revoke`, which also revokes what the removed roots
granted) is human-only, exit 6 `guard_denied` for an agent. It clears
Claude's and Codex's trust for that root even when the user gave it before
corex did. A project a declared root still covers is granted again by the
next Epic or summon there until the root is removed. Tell the user the
command; never work around it.

## Logs

corex keeps its runtime logs in `<state>/logs`: `hooks.log`,
`watchdog.log`, `summon.log`, `blocked.log`, `revive.log`, `trust.log`,
`<handle>.log` (a waker), `watch-<session>.log` (a session watcher), and
`crash-<time>.txt`. Each `.log` but `trust.log` rotates at 4 MiB, a
threshold rather than a hard limit (one long line is kept whole, and a
running waker or watcher writes past it until its next start); the
previous generation is kept as `<name>.1`.

`corex logs list` lists those files with their kind, size, and
modification time. It reads metadata only, never a line, and changes
nothing, so you may run it:

```bash
corex logs list --fields name,kind,size --json
```

`corex logs show` and `corex logs export` read the lines, which hold
other sessions' screen excerpts. They are the user's: an agent, or a
shell with `ME_LANE=delegated`, gets `guard_denied` (exit 6). When you need
a log's content, ask the user to run `corex logs show NAME --since 2h`
or to attach a bundle from `corex logs export --out FILE`.
