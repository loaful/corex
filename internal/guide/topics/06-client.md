---
topic: client
summary: The lead asks the user a question; the Operator answers it or stops an Epic's work; Epics a client program opened
---
# Questions, stops, and client programs

## Ask the user (the lead)

```bash
corex epic ask "<question>" --choice "<answer>" --choice "<answer>"
```

Ask only what the user alone can answer, then end your turn: the answer
arrives as the Operator's message, a pick as `<number>. <choice>`. Choices are
optional, and the user may answer in their own words instead. The same
question asked again before anything is said to the Epic keeps nothing new.

In a `run-goal` run the contract says which calls are questions:

- It tells you to ask something (`corex epic ask`, or "ask the user"): ask it
  then, whether or not a `Reserved:` line names it too.
- It reserves a call and does not tell you to ask: no question. Hold what
  depends on it, finish the rest, list it under Blocked on me in the hand-back.
- Any other call is yours: decide it, and list it under Decided for you.

An answer is mail. It settles what you asked within the grant and releases no
reserved action, such as a merge or a release: that takes an amendment (topic
`amend`); list it under Blocked on me.

## Answer the Hub (the lead)

A message from the Hub (`operator hub:<seq>`) is answered as any mail,
`corex mail reply <id> --body "<answer>"`. The Hub's inbox keeps the answer
(`attention`, subject `lead_answer`, `in_reply_to` the message) and rings its
personal agent. Only `--body` counts, and a reminder is refused. An answer
asks nothing (`epic ask` does) and ends no run (`epic handback` does).

## Answer and stop (the Operator)

A question is an `attention` row of subject `lead_question` in the Hub inbox,
with its `choices`. Answer it with
`corex hub reply <seq> --body "<number or words>" --op-id <id>`: a number is
sent to the lead as that choice.

An answer claims its occurrence once: the first reply to claim a question or a
flag answers it, and another answer to the same occurrence — of another
`--op-id`, or from another channel such as a card beside the pane — sends
nothing and returns what became of the answer that claimed it (`claim`:
`sending`, `confirmed`, or `uncertain`). An answer given no `--op-id` is
named by the occurrence it answers: running the same command again after a
send proved undelivered sends it again, and a delivery of unknown outcome
keeps its claim and is never posted to twice. A retry of the same
request (same `--op-id`, entry, body, fence) replays its receipt whatever the
stop is now; the same `--op-id` with another request is `op_id_reused`. A
reply from elsewhere fences itself to the occurrence it was asked about:

```bash
corex hub reply <seq> --body "<answer>" --op-id <id> \
  --expect-store-id <store_id> --expect-intervention <intervention_id> --expect-stopped stopped
```

All three are checked before anything is kept, lifted, or mailed: a seq alone
is another entry once the inbox has begun again (`stale_source`), and a stop
is only ended by an answer that expected it (`stopped_changed`). A reply
refused `stopped_changed` keeps that refusal: the same `--op-id` and request
are refused the same way whatever the stop is later — another answer needs a
fresh `--op-id`. Its receipt keeps the source it answered (`source: {hub,
store_id, seq}`) and the `intervention` id. `--dry-run` checks the same fence
and writes nothing: an inbox never settled is `store_unsettled`
there, never settled by a preview.

```bash
corex epic stop <session_id>
```

`epic stop` interrupts every agent of the Epic and keeps the Epic, its
session, and its files. No doorbell reaches its agents until the lead is
written to again with `hub send` or `hub reply`, whose mail tells the lead
what was asked before the stop is cancelled unless it is taken up again. It
exits 5 naming the agents still working: run it again.

While a stop stands, a client's cancel included, `epic list`, `epic show`, and
`epic revive` say `stopped: true`; with none the field is absent. `lifecycle`
stays what it was (`opened`, `hand_back`), so read both. A stop outlives a Rex
restart: `epic revive` brings the agents back at rest, their mail untold.

## What answers what

`corex epic ask` and `epic attention` keep a row in the Hub's inbox, and the
Epic's state records each as an intervention of its own (`corex epic state`):
a kind, a stable id, open or resolved, and who it asks. Only the answer to an
intervention resolves it:

- `corex hub reply <seq>` resolves the entry it names — the question it
  answers, the flag it disposes of — once delivered, for that occurrence
  alone; every other stays open.
- `corex hub send` names no entry: it resolves nothing.
- An amendment resolves when it is approved, dropped, or void; a newer
  hand-back supersedes the one before; closing the Epic resolves what was
  still open.

An intervention the owner hears first (`owner_then_human`: a stall, a
standstill, a departed lead, a fault of the lead's turns) stays open until it
ends; when no owner can be rung, or it stays open 30 minutes, the user hears
it too, once. A `lead_flag` never escalates; a lead's turn error or turn
limit is one intervention for the whole unrecovered run, ended when the lead
turns again.

## The one claim on an occurrence

An `owner_then_human` occurrence opens with a claim offered to its owner,
pinned to the owner's seat and binding; that seat takes it up with `corex hub
claim <occurrence>` (another seat: `claim_not_yours`; another binding:
`stale_generation`, another process of the handle: `stale_incarnation`; a live
claim of another: `intervention_claimed`). With no live owner it enters the
human queue at open; a `human_only` occurrence enters it at once.

```bash
corex hub claim <occurrence> --session <epic> --json
corex hub escalate <occurrence> --session <epic> --summary "needs the user's call" --checks-ok
corex hub delivery <occurrence> --session <epic> --state begun --selection <token> --json
corex hub delivery <occurrence> --session <epic> --state accepted --ref <id> --json
```

An occurrence id is unique within its Epic alone: every Epic's first hand-back
is `hand_back:1`. `--session` is the Epic it was read from (`session_id` in
`epic state`, `session` in `hub watch`), and a program passes it on every call.
Without it the id must be held by one Epic of the Hub; an id several hold,
resolved or closed ones included, is refused `several_epics` with the Epics in
`details.candidates`, and nothing changes. With it no other Epic is looked at:
`no_intervention` when that Epic has no such occurrence, `epic_not_linked` when
it is not the Hub's.

`hub escalate`, a route proving no owner, the owner's seat departing, the end
of the turn that took it up (the claim binds the occurrence to that turn), and
the ceiling (`hard_deadline`: 30 minutes from open, never extended) each
escalate in one commit: the occurrence enters the human queue, `work_epoch`
advances, the claim is cleared, a factual `handoff` is attached, and one slot
is chosen from the endpoints that can be told. The slot is chosen, not sent:
the endpoint's begin CAS names the slot's `selection` (from `epic state`)
before anything leaves, then `--state accepted --ref <id>` or `--state
uncertain`.

## Epics a client program opened

An Epic with `opened_by` (`epic list`, `epic show`) belongs to the program that
opened it, such as `acp` (an editor running `corex acp`). Its user talks to it
there: its questions and hand-backs are kept in the Hub inbox and ring nobody.
Its lead works in the directory the program named, not a worktree. Leave
answering, stopping, and closing it to that program unless the user asks.

## Read the projection (a program)

```bash
corex epic state --all --json            # the Epics of the Hub, with its cursor
corex hub watch --since <cursor> --json  # the changes after that cursor
```

`epic state` is one Epic's record — its lifecycle, stop, the lead's
`progress`, its `interventions`, and the `origin_contract` of revision 1 — and
`--all` reads every Epic of the Hub. `cursor` is the journal cursor read
before the states, so the snapshot is never behind it: take the changes after
it with `hub watch`. A cursor the journal no longer holds is `gap`, with no
changes: take `epic state --all` again and start from its cursor. Every
change is an edge, seen once, in cursor order: take what it opened, resolved,
escalated or updated whatever the revision. Its `rev` only says whether your
copy of that Epic is as new: not newer than your `state_seq`, no re-read;
newer, or none held, re-read `epic state <session>`. A change may
name an Epic the Hub no longer holds: the scoped read refuses it, drop it.
Each intervention has an `id` stable within its Epic (`kind:occurrence`), `opened_at`,
`status`, and when resolved `resolved_at` with `resolved_reason`; only corex
resolves one. Both write nothing.
