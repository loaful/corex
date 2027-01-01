---
topic: amend
summary: Change a running Epic's grant: the control plane amends in one phase on the base revision it read, any other Operator only asks, the lead reads the head revision
---
# Amending a running Epic's grant

A running Epic's grant changes only through an amendment. Mail of any kind
(`hub send`, `hub reply`) steers within the grant and never widens it.

```bash
corex epic amend <session_id> --goal <new goal file> --asked "<the user's words>" --base-revision <n> [--op-id <id>]
corex epic amend <session_id> --release "<item>=<target>" --asked "<the user's words>" --base-revision <n> [--op-id <id>]
corex epic amend list [--session <session_id>] [--all]
corex epic amend show am-7 --text
corex epic amend drop am-7
```

Who amends is the seat the records and the process tree give, never a flag.
The control plane — the user's own shell, a seat of the Hub (a personal
agent's pane linked to it, or a registered endpoint), or the Coordinator that
holds the project — amends in one phase. Read the head with `epic grant` and
pass it as `--base-revision`: a head that moved is `stale_base`, and nothing
is recorded. The revision `r<K>` is notarized at once, chained to the one
before it, with no approval: it records `relayed_by` and the user's words
verbatim. A revision with no `--goal` keeps the contract before it, checked
against its digest: a contract file edited since is refused
(`contract_drift`). The Hub inbox keeps it as kind `amendment`, `amend_state`
`approved`, and the live lead is mailed `grant r<K> or later: …`, a pointer
to the head it reads then, once per revision (a replay finds the message it
already sent, so it is not mailed twice).

Any other admitted Operator only asks: the request `am-N` (numbered per Hub)
is kept in the Hub and grants nothing. It is immutable, named by its
`proposal_sha256`, and requests on one base asking for the same change
coalesce into one, and the coalesced caller's `--op-id` is bound to the
request it joined (replaying it answers that request; other input under it is
`op_id_reused`). A request's outcome is one decision: one already recorded
stands; otherwise the verified revision right after the request's base decides
it — the one asking for that change is approved, the rest are void
(`stale_base`); a revision that does not verify decides nothing. An amendment needs a complete contract, with GOAL and DONE
WHEN, whose front matter names the old one in `supersedes:` (`--goal`; any
change to OUTPUT, BOUNDARIES, or DONE WHEN needs one; refused otherwise), the
user's words (`--asked`), releases of reserved actions (`--release "<the
exact Reserved: line or Blocked on me entry>=<the exact target>"`: a merge's
repo, PR, base, and head sha; a push's commit; a command line), or several.
Its sections are GOAL, CONTEXT, OUTPUT, BOUNDARIES, DONE WHEN; the
deliverable is `OUTPUT: <artifact|commit|branch|review> [base <full-ref>]`,
and a SCOPE: or MODE: line is refused. `--op-id` is optional: without one the
amendment is new and named `auto:<hex>` (`op_id`); retry with that op id to
replay it. The `--goal` bytes are snapshotted when the amendment is made; an
edit to the file later changes nothing.

An Epic closed, or whose close began, is `epic_closed`. With no live lead the
revision stands, and the lead reads it on revive. `epic amend drop` removes a
pending request; any Operator may.

## The lead

The grant is the head revision `corex epic grant` returns:
`revision`, `grant_path`, `contract` (the revision's own snapshot), and
`approval` (null for a control-plane revision: the chain link says
`approved_via: control_plane`). Act on it only with `chain_ok: true` and, for a contract,
`contract_sha256_ok: true` (`contract_note` is `words_only` when the words
are the whole grant, `drift` when the contract moved). Re-read it on a
`grant r<K>` notice, on resume, and before each reserved step. `epic show`,
`epic list`, and your start notice name the same head (`grant_revision`).

If the user types into the lead's pane something only the Hub may do (such as
amending the grant), flag the Hub once with
`corex epic attention --reason in_pane_reply --summary "<what waits>"`, tell the
user amending happens in their Hub/personal agent, and wait for the verified
revision (`corex epic grant`). `epic attention` never replaces a final blocked
hand-back.

Declare the revision you verified DONE WHEN against when you hand back:

```bash
corex epic handback @hand-back.md --grant-revision 2 --op-id <id>
```

An undeclared hand-back counts as r1. One below the head records nothing
and rings no Hub (`stale_grant`, exit 5; `head_revision`,
`head_grant_sha256`, `next_action`): verify DONE WHEN again under the head
and hand back declaring it, with a new op id (the same report under a new
revision is a new hand-back). A revision past the head is
`grant_mismatch`. `epic close` still refuses a hand-back an amendment left
below the head (`stale_hand_back`), `--force` included. Closing voids the pending amendments. Once a
close began, the hand-back it checked is final: a new one is refused
(`epic_closed`).

## Claiming the delivery

Landing a verified hand-back is one seat's claim on it, taken before anything
leaves for `origin/main`:

```bash
corex epic delivery-claim <session_id> --expected-seq <n> --expected-digest <sha> --work-epoch <n> --op-id <id>
```

A Control-Plane seat alone claims it: the user's own shell, a pane's personal
agent of the Epic's Hub, or a registered endpoint of it. Under the Epic's
lifecycle lock the claim names the published hand-back (`hand_back_mismatch`
for another, `no_hand_back` for none) and the grant head it was verified
against: a hand-back an amendment left below the head is `stale_hand_back`
(`head_revision`, `hand_back_revision`), and an Epic closed or closing is
`epic_closed` or `epic_closing` before the hand-back is judged at all; the
chain must hold (`no_grant`, `grant_chain_broken`).

An automated seat names the work epoch it claims under, the Epic's
`work_epoch` in `epic state`, which every escalation of any of its
occurrences advances: without it the claim is `work_epoch_required`, and one
naming an epoch an escalation since advanced is `stale_work_epoch`. The
user's own shell may omit it and takes the epoch as it stands.

While the claim stands the publication is in flight: a second claim is
`publication_in_flight`, naming the claim's `owner` and `op_id`; the same
request with the same `--op-id` replays (`replayed: true`). The claim stands
for the hand-back, grant head, work epoch, and owner it names: an escalation,
an amendment, a new hand-back, or a takeover of the Epic voids it in the
commit of that event, and the delivery is claimed again on what stands. A
delivery identity that already landed is never claimed again
(`delivery_landed`), and no claim is admitted while a publication attempt is
unresolved (`publication_unreconciled`).

Both pin flags are required (`hand_back_pin_required`), and the contract the
grant head notarized is checked on disk now: one that moved since is
`contract_drift`. The claim is taken at the claimant's binding and void when
that binding closes or the Epic changes hands — even back to the same seat;
a replay is the claimant's own, and another seat's same `--op-id` is
`publication_in_flight`.

The claim's claimant drives the publication, one attempt at a time:

```bash
corex epic delivery <session_id> --state intent --claim-id <id> --op-id <id>
corex epic delivery <session_id> --state dispatched --attempt-id <id> --op-id <id>
corex epic delivery <session_id> --state accepted --attempt-id <id> --op-id <id>
```

The intent is the claim's pre-dispatch record (`claim_mismatch` for another
claim's token) and mints the attempt's `attempt_id`; the fence is that
attempt's alone (`attempt_mismatch`), one right per attempt
(`publication_unreconciled`); the remote's `accepted` or `rejected` is
recorded for it alone, whatever the claim's state. Only the claim's claimant,
at the binding it names, writes the intent and the fence (`claim_not_yours`,
`claimant_gone`); a voided claim's intent is dropped in that commit.
