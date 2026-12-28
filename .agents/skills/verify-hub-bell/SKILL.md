---
name: verify-hub-bell
description: >
  Model-check who hears a Hub inbox entry (the Epic's live owner, or the
  holder of the project that owns it, once, else
  the user's desktop once, through the per-Hub ring store: pinned target,
  attempted before amq, reconcile, clean negative, desktop notice, closed
  Epics, sweep, taking an Epic over) with TLA+, whenever editing internal/app/hubring.go,
  internal/app/hubnotice.go, internal/store/hubring.go,
  internal/app/hubbell.go, internal/app/hubtake.go, epicOwner in
  internal/app/hubinbox.go, sitDown in internal/app/project.go, or the
  preparePost/sendPending split in internal/app/gateway.go.
---

# Verify the Hub's bell

Run `./formal/hub-bell/check.sh` whenever a change touches when a Hub inbox
entry rings, whom it rings, when it is shown on the desktop, or how either is
journalled and retried.

## Sync record

- **Sync commit:** `99af99150473c85f8dc223af71fd2fc4f9c0d204`
- **Covered files and functions:**
  - `internal/app/hubring.go`: `ringFresh`, `ringEntry`, `carryRing`, `leftUnread`, `sendRing`, `ringCopy`, `pinnedLive`, `hearer`, `entryOwner`, `inHub`, `liveOwner`, `ownerOnRecord`, `quarantinedFrom`, `legacyRing`, `ensureRingStore`, `sweepHub`, `sweepRings`, `sweepEntry`, `strandedRings`, `strandedIn`, `personalMoved`, `HubSweep`
  - `internal/app/hubnotice.go`: `showEntry`
  - `internal/app/projectsend.go`: `messageOwner`, `messageHearer`, `keepMessage`
  - `internal/app/hubinbox.go`: `epicOwner`, `ownerOf`, `lifecycleOwner`, `ownerOnLink`
  - `internal/app/project.go`: `projectHolder`, `sitDown`, `offProject`
  - `internal/store/identity.go`: `Moved` (the end of a hold)
  - `internal/core/gateway.go`: `CanExchange`, its `OpNotify` branch
  - `internal/app/hubtake.go`: `takeLocked`, `setOwner`
  - `internal/store/hubring.go`: `HubRing.State`, `RingTarget.At`, `EnsureHubRingMeta`, `SettleHubRings`, `SetHubWait`, `HubRing`, `PutHubRing`, `HubRings`
  - `internal/app/hubbell.go`: `hubBell`, `ownProposal`
  - `internal/app/gateway.go`: `preparePost`, `sendPending`

Check drift before relying on a pass:

```sh
git diff --stat 99af99150473c85f8dc223af71fd2fc4f9c0d204..HEAD -- internal/app/hubring.go internal/app/hubnotice.go \
  internal/app/hubinbox.go internal/app/hubtake.go internal/store/hubring.go internal/app/hubbell.go internal/app/gateway.go \
  internal/app/project.go internal/app/projectsend.go internal/store/identity.go internal/core/gateway.go
```

If a covered function changed, update `formal/hub-bell/HubBell.tla` to the
new indivisible Go steps first, run the check, and only then advance the
sync commit.

## What the model maps

| Model action | Go |
| --- | --- |
| `Append` | `store.AppendHubInbox` syncs the entry before any ring |
| `Suppress` | `ringEntry`: `ownProposal` -> `suppressed{own_proposal}` |
| `Reconcile` | `carryRing`: `ringCopy` on a send's pinned target finds the token's vouched copy -> delivered |
| `Ring` | `carryRing` -> `sendRing`: nobody was told (`leftUnread`), no send may still land at a live target, and `liveOwner` answers |
| `Attempt` | `sendRing`: `PutHubRing` of the send after `preparePost` (provenance pended) and before `sendPending` |
| `Post`, `Deliver`, `ChildFails` | `sendPending` -> `AMQ.Post`; amq's child delivers or not |
| `PostReturns` | `AMQ.Post` returned (child reaped); no id: `ringCopy`, and `Clean` only when its scan read every box and provenance (else the send stays attempted) |
| `RecordDelivered` | `sendRing`: `PutHubRing` with the message id, before `ensureWaker` |
| `Show`, `NoticeTaken`, `NoticeFails`, `RecordShown` | `showEntry`: the notifier takes the notice, or fails or is turned off (`errDesktopOff`); `PutHubRing` with `ShownAt` only after it took it |
| `Retire` | `carryRing` on a closed Epic: `suppressed{epic_closed}` once shown |
| `Crash` | the process dies at any gap; `LockNotify` is released |
| `Hearer`, `Owning` | `hearer`: the owning agent, or the holder of the owning project; `agent.owning`: a holder owns for its project |
| `Adopt`, `Sit` | `commitAdoption` -> `sitDown`: an agent of the project holds it from an adoption on when nobody does |
| `Depart` | the lease ends, or moves out of the Hub (`Store.Moved`), and the hold with it |
| `Quarantine` | the arrival gate takes a ring from an agent that does not hold its project (`project_not_held`); `quarantinedFrom` has it rung again |
| `Take` | `takeLocked`: no live owner (`ownerOnRecord`), then `setOwner`, both under `LockEpicLifecycle` |
| `TakeByForce` | the same with `--force`, from a live owner |
| `TakeChecks`, `TakeWrites` | not as built: the check and the write apart (`TakeIsOneStep = FALSE`) |
| `Close` | `epicStateOf`: closing (`ClosingOf`) or closed (lifecycle) |

## Properties and harms

| Property | Promise | Harm if broken |
| --- | --- | --- |
| `EntryDurableBeforeRing` | No ring copy of an entry the inbox does not hold. | A ring points at nothing. |
| `QuietNeverAttempts` | A silent entry is never mailed or shown. | `guard_denied` or an approval wakes a pane for nothing. |
| `NoSelfEchoForPersonalProposal` | A personal agent's own proposal mails nobody. | The proposer's sibling pane wakes for a proposal already in hand. |
| `OnlyTheOwnerIsRung` | The target chosen is the owner read right before the post. | A report lands with an agent that does not run its Epic. |
| `OnlyTheHolderIsRung` | For a project's Epic that owner is the project's holder, and no other agent of the project. | A second agent in the project acts on a report its holder has in hand. |
| `TheHolderLives` | The project is held by a live agent or by none. | Reports wait for an agent that is gone, and the next one never sits down. |
| `OneTakerGetsIt` | A take without `--force` never displaces a live owner. | Two agents each believe the Epic is theirs. |
| `NoSecondTargetWhileFirstLive` | A second target is chosen only once the first target's pinned lease ended. | Two live panes take a turn for one entry and race `epic-close`. |
| `AtMostOncePerTarget` | One copy per (entry, target). | A pane is rung twice for one entry. |
| `RecordedMeansShown` | The record says shown only for an entry the desktop took. | A failed notice is never tried again. |
| `ShownOnceButForCrashes` | One notice per entry, one more per crash at most. | The desktop nags. |
| `NoAutoResendWhenAmbiguous` (action) | Nothing is chosen for an entry while a send of it may still land at the lease it was pinned to. | A retry races a late amq child into a duplicate. |
| `HeardOrShown` (liveness) | Once the environment settles, a Bell entry of an open or closed Epic is heard or was shown. | A report is lost and nobody knows. |
| `OwnerHears` (liveness) | An open Epic's Bell entry is heard while its owner lives, unless a send of it is unresolved. | The desktop stands in for an agent that is there. |

## Run

```sh
./formal/hub-bell/check.sh
```

It checks four configurations and seven negative controls (about three
minutes):

1. `HubBell.cfg`: one Bell entry, two agents, every invariant about it, the action property, and both liveness properties.
2. `HubBellQuiet.cfg`: one silent entry and one own proposal beside a Bell entry.
3. `HubBellTwoEntries.cfg`: two Bell entries contending for the ringer and the targets.
4. `HubBellProject.cfg`: a project's Epic and two agents of the project, one of which holds it at a time, every invariant and property.
5. The controls, each one switch away from the code. The script passes only when TLC reports the one property each names:
   `HubBellNoAttempt.cfg` (no attempted record before `AMQ.Post`: `NoSecondTargetWhileFirstLive`),
   `HubBellNoNotice.cfg` (no desktop notice: `HeardOrShown`),
   `HubBellLastSpoken.cfg` (with no owner, any live agent is rung, as the last-spoken rule did: `OnlyTheOwnerIsRung`),
   `HubBellClosedSilent.cfg` (a closed Epic silences an unheard entry: `HeardOrShown`),
   `HubBellMarkFailed.cfg` (a failed notice is recorded as shown: `RecordedMeansShown`),
   `HubBellTwoTakers.cfg` (a take checks and writes in two steps: `OneTakerGetsIt`),
   `HubBellWrongHolder.cfg` (a project's Epic rings an agent of the project that does not hold it: `OnlyTheHolderIsRung`).

Read a counterexample with skill `statechart`. `formal/hub-bell/FINDINGS.md` records what the model found and its bounds.

## Out of scope

- A message to a project: it is an entry of a project's Epic that never closes and is never taken, which `HubBellProject.cfg` covers with `Close` and `Take` unused. Go tests (`internal/app/projectsend_test.go`) check who it is for and its answer.
- The bell's table itself (`hubBell`): Go tests (`internal/app/hubbell_test.go`) check every row against an independent table and every declared constant.
- The triage body's content and quoting (`internal/app/ringframe.go`): Go tests (`internal/app/ringframe_test.go`).
- `waiting.json` and `settled_through`: Go tests (`internal/app/hubnotice_test.go`) check that a waiting entry holds back none after it.
