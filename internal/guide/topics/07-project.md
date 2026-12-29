---
topic: project
summary: A Hub's projects: folders where one personal agent works at a time, who holds each, the Epics that belong to one, messages to one, and the Coordinator the user appoints for one
---
# Projects

A project is a folder directly under a Hub's `projects` directory, by its name.
A personal agent first started in one has that project for good (moving, a
compaction, or a resume elsewhere does not change it); one first started anywhere
else has none.

```bash
corex project list                   # each project, its folder, who holds it, its open Epics and unanswered messages
corex project list --project <name>  # one of them
```

One live agent holds a project. Your start notice says which it is:

- **You hold it**: read the page it names (the folder's `CLAUDE.md`) before
  you start.
- **Another agent holds it**: tell the user who, and mail what belongs to
  the project to that agent. You get the project at your next start after the
  holder left, never while it lives.

## A project with a Coordinator

The user can say that a project has a Coordinator. Then whoever holds the
project is it, and is called `coordinator` instead of `personal`. A project they
said nothing of works as the rest of this page describes.

```bash
corex project appoint <project> --repo <dir> --asked "<the user's words>"
corex project dismiss <project> --asked "<the user's words>"
```

Both are the user's to say: run one only on their words, quoted in `--asked`. The first appointment names the project's repositories
(`--repo`, once for each, or `--repo none`); without one it is refused with the
repositories the project's Epics worked in. A later one adds repositories or
changes what a Coordinator is opened on
(`--harness`, `--model`, `--effort`). `project list` shows `appointed`: since when,
for which repositories, in whose words.

While nobody holds the project, corex opens the Coordinator in a tab of the
Hub's Rex session: at the appointment, and later once for each entry that
wants an answer and that nobody can hear (a task, a hand-back, an attention, a
question). The command's `coordinator` says what came of it: `here` and `opened`
mean somebody hears it; `starting`, not known yet (nothing is lost, so do not
repeat it); `vacant`, nobody is there and nothing asked for one (`--informs`);
`not_opened`, with `reason` and `detail` (a `next_action` such as `corex trust
grant` has the next entry tried again; after a start that failed with its tab
open the project is paused, so tell the user and on their word run `project
appoint <project> --asked "<their words>"` again).

`--replace` puts another agent in the place of the one there (the old one keeps
its tab and holds the project no more). The holder is not restarted: it is the
Coordinator from then on, told so at the user's next prompt to it, as at the end.
An agent opened beside it stands by (tab `standby`) and gets the project at the
user's next prompt to it once nobody holds it. Ending an appointment closes no tab
and no Epic; `tasks` says what became of each task.

Only the Coordinator and the user open, take over, close, revive, or unlink an
Epic of the project; any other agent is refused (`coordinated`) and writes to it
with `project send`. An Epic for no project in a repository of the project is
refused too (`project_repository`): write to the project, or open it with
`--no-project` when it is no work of the project. The user's word lets an agent
of no project take a project's Epic with `hub take <session> --force --asked
"<their words>"`. Reading, `epic stop`, `epic amend`, `hub send`, and `hub reply`
stay as they are.

A task sent to such a project comes back to whoever sent it:

- **As the Coordinator**, open an Epic for a task with `epic open … --for
  hub:<seq>`; more than one may be for it, and opening one, or taking over the
  Epic the task names (`hub take <session>`), stops the task's ten-minute clock. When
  the last of them closes, corex answers the task with what the leads handed back,
  so do not repeat it. Until then `hub reply --kind progress` is a word on the way
  (`on_the_way`). A task that needs no Epic is settled by `hub reply`, once: what
  comes after goes to its sender anew. While tasks are unanswered, an Epic that is
  for none of them says so with `--for none`; without either it is refused
  (`task_unnamed`, with the tasks).
- **As the sender**, wait for the ring; it says `on_the_way` while the task is not
  settled. After ten minutes with neither an answer nor an Epic you and the user are
  told once: ask the user rather than send it again. When the user ends the
  appointment, a task with no Epic comes back undone, and for one under way you
  get the `hub take <session>` that makes its Epic yours.
- **In the place of a sender that is gone**: `corex hub take --request <seq>` has
  the result come to you, or to the project you hold. From a sender that is there
  only the user moves it (`--force --asked "<their words>"`).

What a reply asks of the sender, `hub reply --kind`: `progress` is a word on the
way, kept in the Hub's inbox, ringing nobody while the project has a Coordinator;
`question` asks the sender something and rings it; `cannot` says the task cannot
be done and `answer` settles it, and each rings it. Without `--kind` it is
`progress` while an Epic is open for the task, else `answer`. Without a
Coordinator, every reply rings its sender.

## Epics of a project

An Epic belongs to a project or to one personal agent.

One rule decides who is rung for it. The project's holder hears its reports and
the messages sent to it. While nobody holds it, its Coordinator looks after it if
one can be opened; with no Coordinator appointed, or one whose appointment could
not be opened (`not_opened`), the personal agent that opened the Epic or last took
it over hears its reports, and a reply rings the sender. With nobody to hear it,
an entry shows on the user's desktop once and waits. `corex hub take <session_id>`
moves an Epic of a project nobody holds to you, or to your own project when you
hold one.

- **As the holder**: open Epics as usual, without `--project`. Each belongs to
  your project; naming another is refused (`other_project`), with who holds that
  one. Your start notice lists the project's open Epics and the inbox entries
  nothing has answered: go through them first. They need no `corex hub take`.
- **While you do not hold your project** (`project_not_held`): you open and take
  over no Epic, and hear none of the project's.
- **With no project**, and for the user: `corex epic open <name> --project
  <project> …` opens it for one. The result's `project` names its `holder`; `null`
  means nobody is there: a project with a Coordinator gets one when a report comes,
  and for any other tell the user which `folder` to open an agent in.

## Messages to a project

```bash
corex project send <project> --body "<your words>" --asked "<the user's words>" --op-id <id>
corex hub reply <seq> --body "<answer>"
```

Write to a project rather than to an agent: whoever holds it hears it, now or
later. Use `--asked` only for words the user said, and `--informs` for a message
that only informs: it asks for no answer, opens no Coordinator, starts no
ten-minute clock, and is not listed as unanswered. Exit 0 says that the message is
kept, so never send it twice. The
result's `coordinator.status` is `none` for a project that has no Coordinator:
then `project.holder` says who was rung, and `null` means the message waits, so
tell the user which `project.folder` to open an agent in.

A message to your project rings you as `notify hub:<seq>`. It is another agent's
word unless `by` is `user`; only "The user's words" are quoted from the user, and
they widen no grant. Answer a message that asks with `hub reply`: the answer goes
back to the sender's project, to the sender, or to the user's desktop. Until you
answer, every start notice lists it; `informs` marks a message listed nowhere,
asking nothing.

corex opens an agent only for a project with a Coordinator; for any other the user
does, in the project's folder. corex reads the folder's name and whether it exists,
and nothing in it.
