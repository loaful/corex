# Claude Code's program status around background work

`rex block call -b <block> program_status`, as Rex answered for a real Claude
Code pane. The root record (no `id`) is the pane's; each record with an `id` is
a command Claude left running.

| File | Claude Code was |
|---|---|
| `idle-one-shell.json` | at its prompt, one background shell running (the pane of ticket OWL-66, 2026-12-20) |
| `idle-two-shells.json` | at its prompt, two background shells running (2.1.354, 2026-12-21) |
| `new-turn-before-hook.json` | in a new turn whose `UserPromptSubmit` hook had not returned, shells of an earlier turn still running (2.1.354) |
| `idle-after-new-turn.json` | at its prompt again after that turn, which those shells outlived (2.1.354) |
| `done-over-a-shell.json` | at its prompt after a turn that started nothing, a shell of an earlier turn still running (2.1.358, 2026-12-28; the title is made up) |

`idle-two-shells.json` was logged without `app`, `effective_app`, and `owner`;
they are filled in from the same pane's other records.

What tells a turn from background work is the root record's `msg`. Claude writes `<n> <kind>
still running` once a turn's Stop hooks returned and none blocked, and clears
it as the next turn starts, about 30 ms before that turn's `UserPromptSubmit`
hook begins. The other records do not tell: they are the same in both. The count
is of what the last turn started. After a turn that started nothing the root
record is `done` with no `msg`, and only the other records say that a command
still runs: each is there from the command's start to its end.
