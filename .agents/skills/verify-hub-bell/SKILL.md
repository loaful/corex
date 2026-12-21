---
name: verify-hub-bell
description: >
  Model-check the Hub's ring (one ring per Hub inbox entry through the
  per-Hub ring store: pinned target, attempted before amq, reconcile, clean
  negative, stranded re-ring, sweep) with TLA+, whenever editing
  internal/app/hubring.go, internal/store/hubring.go, internal/app/hubbell.go,
  or the preparePost/sendPending split in internal/app/gateway.go.
---

# Verify the Hub's bell

Run `./formal/hub-bell/check.sh` whenever a change touches when a Hub inbox
entry rings, whom it rings, or how a ring is journalled and retried.

## Sync record

- **Sync commit:** `765b135587527db66617ead48171e30ad70bffb8`
- **Covered files and functions:**
  - `internal/app/hubring.go`: `ringFresh`, `ringEntry`, `ringLocked`, `sendRing`, `ringCopy`, `pinnedLive`, `hubPersonals`, `ringTarget`, `legacyRing`, `ensureRingStore`, `sweepHub`, `sweepEntry`, `suppressClosed`, `strandedRings`, `stranded`, `reringStranded`, `personalMoved`, `HubSweep`
  - `internal/store/hubring.go`: `HubRing.State`, `HubRing.Rung`, `EnsureHubRingMeta`, `SettleHubRings`, `HubRing`, `PutHubRing`, `HubRings`
  - `internal/app/hubbell.go`: `hubBell`, `ownProposal`
  - `internal/app/gateway.go`: `preparePost`, `sendPending`

Check drift before relying on a pass:

```sh
git diff --stat 765b135587527db66617ead48171e30ad70bffb8..HEAD -- internal/app/hubring.go internal/store/hubring.go \
  internal/app/hubbell.go internal/app/gateway.go
```

The commit after the sync commit moved `ringBody`, the ring's text, from
`hubring.go` to `internal/app/ringframe.go`; no modelled step changed.

If a covered function changed, update `formal/hub-bell/HubBell.tla` to the
new indivisible Go steps first, run the check, and only then advance the
sync commit.

## What the model maps

| Model action | Go |
| --- | --- |
| `Append` | `store.AppendHubInbox` syncs the entry before any ring |
| `Start` (own) | `ringEntry`: `ownProposal` -> `suppressed{own_proposal}` |
| `Start` (attempted) | `ringLocked`: `ringCopy` on the pinned target finds the token's vouched copy -> delivered; else unresolved, nothing posted |
| `Start` (clean, pinned lease live) | `ringLocked`: `pinnedLive` -> `sendRing` to it |
| `Start` (none, or clean with the lease gone) | `hubPersonals` (exact HubKey) minus `HubRing.Rung`, `ringTarget` |
| `Attempt` | `sendRing`: `PutHubRing` of the send after `preparePost` (provenance pended) and before `sendPending` |
| `Post`, `Deliver`, `ChildFails` | `sendPending` -> `AMQ.Post`; amq's child delivers or not |
| `PostReturns` | `AMQ.Post` returned (child reaped); no id: `ringCopy`, and `Clean` only when its scan read every box and provenance (else the send stays attempted) |
| `RecordDelivered` | `sendRing`: `PutHubRing` with the message id, before `ensureWaker` |
| `Crash` | the process dies at any gap; `LockNotify` is released |
| `Stranded` | `strandedRings` / `reringStranded`, from `personalMoved` (a departure) and `HubSweep` (an arrival) |
| `Close` | `epicStateOf`: closing (`ClosingOf`) or closed (lifecycle) |

## Properties and harms

| Property | Promise | Harm if broken |
| --- | --- | --- |
| `EntryDurableBeforeRing` | No ring copy of an entry the inbox does not hold. | A ring points at nothing. |
| `QuietNeverAttempts` | A silent entry is never attempted or mailed. | `guard_denied` or an approval wakes a pane for nothing. |
| `NoSelfEchoForPersonalProposal` | A personal agent's own proposal mails nobody. | The proposer's sibling pane wakes for a proposal already in hand. |
| `NoSecondTargetWhileFirstLive` | A second target is chosen only once the first target's pinned lease ended. | Two live panes take a turn for one entry and race `epic-close`. |
| `AtMostOncePerTarget` | One copy per (entry, target). | A pane is rung twice for one entry. |
| `NoAutoResendWhenAmbiguous` (action) | A record found attempted with no clean mark is never chosen for again. | A retry races a late amq child into a duplicate. |
| `HeardWhileAPersonalLives` (liveness) | Once the environment settles, an open Epic's Bell entry with no unresolved attempt is read by a personal agent, or waits unread for a live one, while one lives. | A bell is lost with a personal agent there to hear it. |

## Run

```sh
./formal/hub-bell/check.sh
```

It runs three configurations (about a minute):

1. `HubBell.cfg`: one Bell, one own-proposal, and one silent entry, two agents, every safety invariant, the action property, and the liveness property.
2. `HubBellTwoEntries.cfg`: two Bell entries contending for the ringer and the targets.
3. `HubBellNoAttempt.cfg`: the negative control, with no attempted record before `AMQ.Post`. The script passes only when TLC reports `Invariant NoSecondTargetWhileFirstLive is violated`: a crash after amq delivered and before delivered was recorded leaves no record, and the next ring picks a second live target.

Read a counterexample with skill `statechart`. `formal/hub-bell/FINDINGS.md` records what the model found and its bounds.

## Out of scope

- The bell's table itself (`hubBell`): Go tests (`internal/app/hubbell_test.go`) check every row against an independent table and every declared constant.
- The triage body's content and quoting (`internal/app/ringframe.go`): Go tests (`internal/app/ringframe_test.go`).
- Recency's values: the model chooses any live candidate, which covers every order `ringTarget` can produce.
