---
topic: endpoint
summary: A Hub's control-plane seats that are no Rex pane: an endpoint registered for a Hub, bound to a running process, the delivery slot it reports, and who may do what
---
# Endpoints: a Hub's seats outside Rex

A personal agent adopted in a Rex pane speaks for its Hub. So does an
**endpoint**: a program the user runs on this machine (a personal bridge), or
a remote personal channel reached through one. The user registers it for a
Hub, and a seat of the Hub binds a running process to it; every command that
descends from that process speaks for the endpoint's Hub, as a pane's personal
agent does.

```bash
corex endpoint list --hub ~/me
corex endpoint register notes --hub ~/me --notify all --human-surface
corex endpoint open notes --hub ~/me --pid <pid>      # or: corex endpoint run notes --hub ~/me -- <cmd>
corex endpoint report notes --hub ~/me --reachable true
corex endpoint close notes --hub ~/me
corex endpoint revoke notes --hub ~/me
```

`register` and `revoke` are the user's own shell's alone: an agent is refused
`guard_denied` (exit 6, `user_only`). `open`, `close`, `run`, and `list` are
the user's or a seat of that Hub's; another Hub's seat is refused.

- **register** declares the endpoint for a Hub, and what it is told: `--notify
  all` (every occurrence of its Hub), `owned` (the ones it owns), or `none`;
  `--human-surface` marks the user answering there. Registering one the user
  revoked registers it again.
- **open** binds a process to it: the pid you name, or this one. The binding
  is the endpoint's next generation, and the seat speaks for the Hub while
  that process lives. `run` binds this process and runs the command in its
  place.
- **close** ends the binding; the endpoint stays registered. **revoke** ends
  the seat until the user registers it again.
- **report** says what the endpoint itself knows of the user answering
  there: `--reachable true|false|unknown`, `--hold-reason <text>` (for
  example a locked screen), `--last-human-at <time>`. Its own seat reports
  it, and the user may; the Hub's delivery slot picks an endpoint that is
  reachable and not held, and passes over one that reported otherwise.

What is recorded is this machine's fact and nothing else: the Hub, the
endpoint's id, the bound process's pid and start time, and the generation.
`list` says whether the process a binding names is still the one it bound.

## The delivery slot

An occurrence in the human queue has one slot, chosen from the endpoints that
can be told. The slot is chosen, not sent: its endpoint reports the begin
before anything leaves, and then what became of it. For an entry no agent can
hear, the user's desktop stays silent once you report `accepted`; it shows the
entry itself when no endpoint has begun within 30 seconds, when 30 more pass
after the begin with no outcome, or when you report `uncertain`.

```bash
corex hub delivery <occurrence> --session <epic> --state begun --selection <token> --json
corex hub delivery <occurrence> --session <epic> --state accepted --ref <id> --json
corex hub delivery <occurrence> --session <epic> --state uncertain --json
```

`<occurrence>` and `<token>` (the slot's `selection`) are read from `epic
state`, and `<epic>` is the `session_id` they were read under. Pass it on every
call: an occurrence id is unique within its Epic alone (every Epic's first
hand-back is `hand_back:1`). With it no other Epic is looked at: `no_intervention`
when that Epic has no such occurrence, `epic_not_linked` when it is not the
Hub's. Without it an id several Epics of the Hub hold, resolved and closed ones
included, is refused `several_epics` with the Epics in `details.candidates`,
and nothing changes.

## Who is refused, in what order

The gate decides who runs a command before anything else, in this order:

1. **The execution fence.** An Epic's agent, a summon, a revive, a consult,
   and every process under them are the execution plane's: refused with
   `guard_denied`, reason `execution_fence`, whatever the environment says and
   whatever endpoint it claims.
2. **A pane's agent.** A live agent adopted in a Rex pane (`pane:<handle>`).
3. **An endpoint's binding.** A process an endpoint's open bound, and
   everything under it (`channel:<id>`).
4. **The user's own shell**, or a harness session no hook adopted.

The user's shell runs everything. A seat of a Hub (a pane's personal agent of
it, or its endpoint) does what the Hub's control plane does, on that Hub
alone: opening, closing, and amending its Epics, taking one over, sending to
its projects, binding its endpoints. A harness no hook adopted and a standalone
agent keep the coordination writes (the guide's `epic`, `mail`, and `project`
commands), and nothing else. The user's own settings (`trust`, `install`,
`hub add|remove`, `endpoint register|revoke`) are the user's shell's alone.
