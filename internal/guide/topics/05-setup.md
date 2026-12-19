---
topic: setup
summary: The configuration agents run on: config.toml and routing.toml, validated and in effect
---
# Configuration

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
shell with `ME_UNATTENDED=1`, gets `guard_denied` (exit 6). When you need
a log's content, ask the user to run `corex logs show NAME --since 2h`
or to attach a bundle from `corex logs export --out FILE`.
