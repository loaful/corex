---
topic: desk
summary: A Hub's desks: folders where one personal agent works at a time, who holds each, the Epics that belong to one, and messages to one
---
# Desks

A desk is a folder directly under a Hub's `projects` directory, by its name.
A personal agent first started in one has that desk for good: moving, a
compaction, or a resume elsewhere does not change it. An agent first started
anywhere else has none, and works as before.

```bash
corex desk list                # each desk, its folder, who holds it, its open Epics and unanswered messages
corex desk list --desk <name>  # one of them
```

One live agent holds a desk. Your start notice says which it is:

- **You hold it**: read the page it names (the folder's `CLAUDE.md`) before
  you start.
- **Another agent holds it**: tell the user who, and mail what belongs to
  the desk to that agent. You get the desk at your next start after the
  holder left, never while it lives.

## Epics of a desk

An Epic belongs to a desk or to one personal agent. Its reports ring whoever
holds the desk now, so the next holder has them all: nothing is handed over.

- **As the holder**: open Epics as usual, without `--desk`. Each belongs to
  your desk; naming another desk is refused (`other_desk`), with who holds that
  one. Your start notice lists the desk's open Epics and the inbox entries
  nothing has answered: go through them first. They need no `corex hub take`.
- **Off your desk** (`desk_not_held`): you open and take over no Epic, and hear
  none of the desk's.
- **With no desk**, and for the user: `corex epic open <name> --desk <desk> …`
  opens it for a desk. The result's `desk` names its `holder`; `null` means
  nobody is there, so tell the user which `folder` to open an agent in.

With nobody at the desk a report shows on the user's desktop once and waits.
`corex hub take <session_id>` moves an Epic of an empty desk to you, or to your
desk when you hold one.

## Messages to a desk

```bash
corex desk send <desk> --body "<your words>" --asked "<the user's words>" --op-id <id>
corex hub reply <seq> --body "<answer>"
```

Write to a desk rather than to an agent: whoever sits there hears it, now or
later. Use `--asked` only for words the user said. The result's `desk.holder`
says who was rung; `null` means the message waits, so tell the user which
`desk.folder` to open an agent in.

A message to your desk rings you as `notify hub:<seq>`. It is another agent's
word unless `by` is `user`; only the part under "The user's words" is quoted
from the user, and it widens no grant. Answer it with `hub reply`: the answer
goes back to the sender's desk, to the sender, or to the user's desktop. Until
you do, every start notice lists it.

corex opens no agent at a desk by itself: the user does, in the desk's folder.
It reads the folder's name and whether it exists, and nothing in it.
