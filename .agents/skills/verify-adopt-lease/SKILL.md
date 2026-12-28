---
name: verify-adopt-lease
description: >
  Formally verify corex Identity/Lease invariants (I1-I4), 3-phase
  Adopt (Probe/Commit/Reconcile), arrival-gate Quarantine Fencing, read-only
  Lead single-seat summon fencing, and exhaustive core.CanExchange gateway
  policy rules. Use before or after changing internal/store/identity.go,
  internal/app/adopt.go, internal/app/incumbent.go, internal/app/lifecycle.go,
  internal/app/discovery.go, internal/app/project.go, internal/app/join.go,
  internal/app/gateway.go, internal/app/summon.go, internal/app/lead.go, internal/store/gateway.go, or
  internal/core/gateway.go.
---

# Verify Adopt, Lease, Quarantine Fencing, and Gateway Policy

Run this skill whenever a change touches agent identity or lease persistence,
3-phase adoption, role transitions (`join`), arrival-gate quarantine fencing,
read-only lead single-seat summoning, or `core.CanExchange` gateway rules. It
pairs three TLC model checks in `formal/adopt-lease-fencing/` with an
exhaustive finite-domain Go test against the real `core.CanExchange`
implementation.

## Coverage and sync commit

- **Sync commit**: `36a31866f4170790bb879a9a7e5fbe915bbc1726`
- **Check drift since last sync**:
  ```bash
  git diff 36a31866f4170790bb879a9a7e5fbe915bbc1726..HEAD -- \
    internal/store/identity.go \
    internal/store/gateway.go \
    internal/store/store.go \
    internal/app/adopt.go \
    internal/app/incumbent.go \
    internal/app/lifecycle.go \
    internal/app/discovery.go \
    internal/app/project.go \
    internal/app/join.go \
    internal/app/gateway.go \
    internal/app/summon.go \
    internal/app/lead.go \
    internal/core/gateway.go \
    internal/core/hub.go \
    internal/core/summon.go \
    internal/core/gateway_exhaustive_test.go
  ```

| Verification target | Artifact | Covered Go files and functions |
|---|---|---|
| Identity/Lease (I1-I4) and 3-phase Adopt | `formal/adopt-lease-fencing/AdoptLease.tla` | `internal/store/identity.go` (`PutIdentity`, `AcquireLease`, `FinishAdoption`, `ReleaseLease`, `Moved`, `ForgetIdentity`, `Fence.moved`); `internal/app/adopt.go` (`Adopt`, `samePlacement`, `sameGhost`, `liveIn`, `probeAdoption`, `commitAdoption`, `admitWithGhostReap`, `ghostReason`, `movedOut`, `reconcileAdoption`, `labelPane`, `stillCommitted`, `admitHeld`, `finishAdoption`); `internal/app/incumbent.go` (`resolveIdentity`, `heldElsewhere`, `holderGone`); `internal/app/lifecycle.go` (`releaseBound`, `sameBinding`, `sameLease`, `forgetIfOver`, `forgetIdentity`); `internal/app/discovery.go` (`followMoves`, `blockIn`, `unmoved`); `internal/app/project.go` (`probeProjectHolder`, `sitDown`: the release of a dead project holder) |
| Arrival-gate Quarantine Fencing | `formal/adopt-lease-fencing/QuarantineFencing.tla` | `internal/app/gateway.go` (`gatewayEndpoint`, `judge`, `judgeMessage`, `decideByProvenance`, `lookupProvenance`, `contentDigestAt`, `admitMailWithHeld`, `admitCached`, `admitCacheEntry`, `quarantineFenced`, `placedAsRead`, `post`, `preparePost`, `sendPending`, `pendingContentDigestForPost`, `sentHeaderWithToken`); `internal/app/adopt.go` (`samePlacement`, `commitAdoption` role transition); `internal/app/join.go` (`Join`, `takeRole`); `internal/app/lead.go` (`sessionLead`, `claimLead`); `internal/store/identity.go` (`AcquireLease`, `ReleaseLease`, `Moved`); `internal/store/gateway.go` (`PendingContentDigest`, `PendProvenance`, `BindPendingProvenance`, `HasPendingProvenance`, `CommittedProvenance`, `CommitProvenance`, `LookupProvenanceForMessage`, `PendingProvenanceOf`, `PrepareQuarantine`, `DropQuarantineReason`, `MoveToQuarantine`) |
| Read-only Lead single-seat summon & resume-retry cleanup | `formal/adopt-lease-fencing/LeadSingleSeat.tla` | `internal/app/summon.go` (`Summon`, `seatClaim`, `seatTaken`, `leadSeats`, `reserve`, `planResumeCleanup`, `isOrphanResumeEligible`, `reapOrphanResumeForLiveHandle`, `reapOrphanResumeTokens`, `reapStaleResume`, `adoptedInBlockSince`, `dropToken`, `resume`, `launchLocked`, `start`); `internal/app/lead.go` (`leadRule.holds`, `sessionLead`, `claimLead`); `internal/core/summon.go` (`GuardSummon`); `internal/store/store.go` (`Summon.Resumes`, `Summon.Expired`, `PutSummon`, `SetSummonBlock`, `DeleteSummon`, `Summons`, `PendingSummons`, `PendingSummonsFor`); `internal/app/adopt.go` (`commitAdoption` atomic token consumption) |
| Gateway policy (`CanExchange`) | `internal/core/gateway_exhaustive_test.go` (`TestCanExchangeExhaustive`) | `internal/core/gateway.go` (`CanExchange`, `personalPeers`, `consultant`, `OpKinds`) |

## Properties checked and harms prevented

### 1. Identity/Lease (I1-I4) and 3-phase Adopt (`AdoptLease.tla`)

- **I1 unique session ownership (`I1_UniqueSessionPerKind`)**: No two handles of the same harness kind hold the same conversation session ID. *Harm prevented*: two handles claiming one conversation and splitting mail or wakers.
- **I2 single lease with backing identity (`I2_NoOrphanLease`)**: Each handle holds at most one lease, and every live lease has a persisted identity. *Harm prevented*: orphan leases that break `agents()` listing and leak active wakers.
- **I3 single live lease per block (`I3_AtMostOneLiveLeasePerBlock`)**: A Rex block on one server has at most one live lease at a time. *Harm prevented*: two agents claiming the same pane and receiving each other's doorbells.
- **I5 one holder per project is not in the model.** `AcquireLease` refuses a second lease that holds a project, and `sitDown` (`internal/app/project.go`) decides who holds it inside the same `LockLifecycle` commit. The model has the one step of it that ends another agent's lease: Probe may take a dead lease of any other session for the project's holder, and the Commit releases it only while `sameGhost` holds, and otherwise goes on without the project. `TestAgentsAtOnceHaveOneHolder`, `TestOneLiveAgentHoldsAProject`, and `TestALeaseNeverTakesAHeldProject` cover it. *Harm prevented*: two agents that both answer for one project.
- **I4 monotonic epoch CAS release (`I4_EpochMonotonicAndSafeRelease`)**: Lease epochs strictly increase past the last archived placement, and a stale-epoch or stale-conversation `SessionEnd` never releases a newer binding (including after `/clear`). *Harm prevented*: a late exit hook parking a newly resumed process or a `/clear` conversation.
- **Incumbent wins (`IncumbentWins`)**: A second pane resuming an already-live conversation never steals the handle while the incumbent process is alive. *Harm prevented*: hijacking an active pane's handle and mailbox.
- **Stale probe fencing (`StaleProbeNeverEvictsNewerOccupant`)**: A Commit whose pre-lock Probe observed an outdated block occupant or placement (including `ServerInstance` after a server restart or in-place refresh) retries instead of evicting the newer agent. *Harm prevented*: a slow hook silently evicting a freshly adopted agent.
- **Ghost-lease reap safety (`GhostReapNeverEvictsLiveAgent`)**: Reaping of dead or pre-restart ghost leases, in a contested session before admission or in the project an agent sits down in, never releases a lease whose local process is live on the current `ServerInstance`, and does not go through when `sameGhost` no longer matches under `LockLifecycle`: a contested admission retries, a project stays with its holder. *Harm prevented*: evicting a live peer during admission or after a concurrent Rex server restart.
- **Superseded reconcile safety and conditional label convergence (`SupersededNeverStartsLabelWrite`, `SupersededNeverFinishesAdoption`, `PaneLabelMatchesLiveAdopted`)**: `labelPane` holds `LockPane(block)` (not `LockLifecycle`), so a replacement can commit while an older `RenameBlock` RPC is in flight and that older RPC can still complete late (`TestAReplacementRelabelsAPaneASupersededAdoptionWroteLate`). In addition, Rex `RenameBlock` errors (`Adoption.LabelErr`, `internal/app/adopt.go:34-36,711,788-802`) are nonfatal by design, so an adoption can finish with the previous handle still displayed if its own `RenameBlock` fails. The model splits `ReconcileLabelStart`, `ReconcileLabelDone` (success), and `ReconcileLabelFail` (nonfatal `LabelErr`) to prove three guarantees: (1) a superseded reconcile never *starts* a `RenameBlock` RPC after losing `sameBinding`; (2) a superseded reconcile never clears `Adopting` or reports adopted in `finishAdoption`, regardless of rename outcome; and (3) `LockPane` is always released on settlement and, under the explicit assumption that the live replacement's `RenameBlock` succeeds (`LabelErr == nil`), `LockPane` serializes it after any in-flight late write so the settled pane label converges to the live replacement. *Harm prevented*: a late write surviving a successful replacement rename, leaked pane locks, or dead adoptions announcing themselves.
- **Forgetting leaves nothing of the occupant (`ForgottenLeavesNoOccupantState`)**: `ForgetIdentity` removes every occupant-owned file (window notes, ledger, inject log, titles, turn) first and the identity last, only once the rest is gone; a removal that fails keeps the identity, so the next pass resumes the forget. The model splits `ForgetOccupantState` from `ForgetDepartedIdentity` and lets `OccupantWrites` add occupant state while the lease is live. *Harm prevented*: a reused handle inheriting the old occupant's window notes, or a partial forget orphaning state behind a missing identity.
- **Recorded-move fencing (`RecordedMoveNeverFinishesStale`)**: An adoption whose recorded placement (Place, Fence, ServerInstance) changed during Reconcile retries from Probe and is not marked adopted under the stale placement (`stillCommitted`, `internal/app/adopt.go:807-814`). The model keeps Rex's truth (`OperatorMovesWindow`: `rex window move --to` takes a block's window to another session) apart from the record following it, which two writers do with `Store.Moved` under `LockLifecycle`: `followMoves` (`FollowLayoutProbe` before the lock and `FollowLayoutCommit` under it for a block its session's layout shows; `FollowMovedOutProbe` before the lock and `FollowMovedOutCommit` under it for a block that left) and a Commit that records the move of a contested lease Probe found moved out (`movedOut`). *Harm prevented*: mismatched session/fence metadata after `followMoves`.
- **Move fencing against Rex (`MovedAdoptionNeverFinishesStale`): not promised (Finding 2, accepted by est9 on 2026-12-21).** The promise corex keeps is `RecordedMoveNeverFinishesStale` above: `finishAdoption` checks the record only, and a Rex window move no collector has recorded yet is outside every corex lock, so no read inside `finishAdoption` could close the gap. Such a move is recorded by the next `followMoves` pass (the watcher's `watchEvery`, 5 s), each branch fenced by `samePlacement`. No Rex RPC is added inside `finishAdoption`'s `LockLifecycle`. The expected-failing `AdoptLeaseMovedFinish.cfg` stays outside the default suite as the witness of this boundary. *Accepted harm*: until that pass, the hook reports the agent adopted in the session its window left, and departures and session mail go there.
- **In-layout write fencing (`LayoutWriteNeverRevertsMove`)**: In the model, where Rex moves a window at most once, a `followMoves` in-layout write never records a session Rex no longer shows the block in. What the code guarantees is narrower: an in-layout write never overwrites a move a collector recorded after the records were read. A second Rex move between `blockIn`'s look-up and the lock, with no collector recording it, can still be written over; that is Finding 2's accepted boundary, healed by the next collection. The layout the caller read only picks which records to look up; each is looked up in Rex after the records are read (`blockIn`, `FollowLayoutProbe`) and written under `LockLifecycle` only while the record is still the one read (`unmoved` -> `samePlacement`, `FollowLayoutCommit`). Fixed in `05ad8d2` (Finding 3); dropping the fence in `FollowLayoutCommit` violates it in 11 states. *Harm prevented*: a collector holding a layout read before a move writes the old session back over the move another collector recorded.
- **Moved-out record fencing (`MovedOutRecordMatchesRex`)**: A move recorded for a lease found moved out, by `followMoves` (`unmoved` -> `samePlacement`, `internal/app/discovery.go:222`) or by a Commit (`sameGhost`), names the session Rex shows that lease's block in when the move is written. *Harm prevented*: a lease taken over or replaced in another block after the lock-free read being recorded in a session its block is not in, so its departure and mail go to the wrong session.
- **Moved-out ghost fencing (`GhostMoveNeverRewritesNewerPlacement`)**: A Commit records the move of a contested lease Probe found shown in another session's window only while `sameGhost` still holds under `LockLifecycle` (`internal/app/adopt.go:964-966`); otherwise it retries from Probe. *Harm prevented*: an admission writing a probe-time move over a placement that `followMoves`, a takeover, or a replacement recorded since. Within the one-move bound such a write re-records the session the lease is already in, so this rule checks that the Commit keeps the guard; `MovedOutRecordMatchesRex` and `RecordedMoveNeverFinishesStale` check the state.

### 2. Quarantine Fencing (`QuarantineFencing.tla`)

- **No wrongful quarantine (`NoWrongfulQuarantine`)**: The arrival gate never permanently quarantines a readable message that `core.CanExchange` allows for the reader's live endpoint under `LockLifecycle`. *Harm prevented*: irreversible silent loss of legitimate mail (such as the Operator's relay to an Epic's lead or same-Hub personal mail) with no receipt.
- **Move and replacement fencing (`NoQuarantineAfterMoveOrReplace`)**: If the reader moved sessions, departed, or changed lease epoch before `LockLifecycle`, `quarantineFenced` aborts with `errReaderMoved` instead of quarantining. *Harm prevented*: quarantining a message against a stale placement snapshot.
- **Reason-file integrity (`NoQuarantineWithoutReason`, `NoOrphanReasonAfterAbortOrKeep`)**: `MoveToQuarantine` only renames the message file and preserves `reasonFile`, so every quarantined message independently requires `PrepareQuarantine` to have written its `.json` reason file beforehand, and an aborted or kept gate removes its prepared reason file. *Harm prevented*: unexplained quarantines or stale orphan reason files.
- **Pending provenance content-digest and write-once message-ID binding (`NoForgedPendingAuth`, `LegitPendingNotHijacked`)**: Pending provenance records a send-time content digest (`ContentSHA256` over trimmed subject, trimmed thread, and canonical body) in `provenance/pending/<token>.json` and binds write-once via compare-and-set hardlink (`provenance/pending/<token>.id`) to at most one concrete message ID; read-only paths (`exposed`, `sentHere`, `view`, `trace`, `pendingReminderInFlight`) never claim (`claim=false`), post-failure outbox recovery (`sentHeaderWithToken`) verifies `ContentSHA256`, and `claimPendingBinding` re-verifies `pending/<token>.json` existence on every claim. Under the explicit model assumption below (a same-content copy cannot be judged before `M` while unbound), neither a distinct-content forged copy (even with raw `amq --me` writing `outbox/sent` and a dead/delivery-unknown sender) nor a post-bind byte-identical replay (even across split `CommitProvenance` removal steps) authenticates or hijacks the legitimate message's pending provenance. *Harm prevented*: forged copies carrying a copied in-flight token passing gateway admission or hijacking pending provenance to quarantine the legitimate message.

### 3. Read-only Lead single-seat summon (`LeadSingleSeat.tla`)

- **Single pending role seat (`AtMostOnePendingRoleSeat`)**: At most one role-based single-seat launch is pending for the lead's read-only role at a time. *Harm prevented*: retries or concurrent summons opening duplicate panes for one seat.
- **Handle-resume visibility (`NoRoleSeatWhileHandleResumePending`)**: A lead single-seat role summon never reserves while a handle-based resume of any agent of that role is pending. *Harm prevented*: a role summon double-resuming a seat already being resumed by handle.
- **Concurrent claim mutual exclusion (`AtMostOneWinnerFromConcurrentRace`)**: Two overlapping lead single-seat summons planned from the same live-seat snapshot never both win a reservation, even if the winner launches and adopts before the loser acquires `LockLifecycle`. *Harm prevented*: two racing single-seat requests both launching panes.
- **No mail on refused resume (`RefusedLeadResumeNeverMails`)**: A lead single-seat resume refused by `seatTaken` never mails the departed seat. *Harm prevented*: duplicate prompts stacking in a departed seat's inbox on refused retries.
- **Lead self-harness guard (`LeadOwnHarnessNeverDuplicated`)**: The lead never launches or resumes its own harness in its own directory. *Harm prevented*: seating a duplicate copy of the lead's own harness beside it.
- **Depth-1 cycle guard (`DepthOneSeatNeverSummonsOwnRole`)**: A summoned depth-1 read-only seat never bypasses `GuardSummon`'s cycle check for its own role. *Harm prevented*: runaway recursive spawning of peer seats.
- **Launch-before-adoption causality (`NoAdoptionBeforeLaunch`)**: A reservation token cannot be consumed and a brand-new seat cannot adopt until its pane launch has actually started with `COREX_SUMMON=token`. *Harm prevented*: modeling impossible pre-launch adoptions that hide reservation-drop races.
- **Session cap (`SummonCapRespected`)**: Live non-stealth seats plus pending launches never exceed `SummonCap`. *Harm prevented*: over-subscribing a Rex session past its agent cap.
- **Single pending resume per departed handle (`AtMostOnePendingResumeForDeparted`)**: At most one pending summon token resumes the departed handle at any time; concurrent unlaunched handle resumes are refused, while retrying after a prior launch opened an unadopted pane atomically replaces the stale token under `LockLifecycle`. *Harm prevented*: duplicate pending resume reservations burning session cap or spawning concurrent resumes for one handle.
- **Single unadopted pane per departed handle (`AtMostOneUnadoptedPaneForDeparted`)**: At most one open unadopted Rex pane exists for the departed handle at any time, and every open unadopted pane is backed by a launched token. *Harm prevented*: duplicate side-by-side zombie panes after a timed-out resume retry.
- **Live adopted panes never closed (`LiveAdoptedPaneNeverClosed`)**: Retry cleanup never closes a pane occupied by a live adopted agent (whether the resumed handle adopted concurrently or another live agent occupied the block without consuming the stale token). *Harm prevented*: killing a live agent's pane during retry cleanup.

### 4. Exhaustive gateway policy (`TestCanExchangeExhaustive`)

Checks independent positive and negative policy obligations across a finite equivalence-class domain of handles (self vs distinct), roles (`gatewayRoles`: none, `implementer`, `reviewer`, custom `translator`, `personal`, `consultant`), placements (unplaced, server-only, session-only, two sessions on one server, second server with same session ID), `Lead`, `Hub` (`""`, two Hubs), `OpKind` (every kind `OpKinds` lists: `OpSend`, `OpReply`, `OpNotify`, `OpOperatorRelay`), `ControlRequestID`, `System`, `Unverified`, `Addressed` (`nil`, exact match, placement-matching snapshot with drifted historical `Handle`/`Role`/`Lead`/`Hub`, and Server/SessionID/Generation mismatches), and link sets (empty, Hub-keyed, session-keyed, mixed, unplaced-personal link), plus a focused precedence table for overlapping boundary reasons. A coverage gate (`gatewayCoverageGaps`) then fails the test unless the run witnessed every role class, every operation kind, and each obligation allowing and refusing as `gatewayObligations` requires:

- **Addressed fence dominance and placement-only sensitivity**: Any `Server`, `SessionID`, or `Generation` mismatch always denies with `ReasonFenced`; matching placement with drifted historical `Handle`/`Role`/`Lead`/`Hub` preserves the live policy decision.
- **Unverified fail-closed**: After the addressed-placement fence passes, unverified mail to `personal` or `consultant` always denies with `ReasonUnverified`; non-stealth recipients are unaffected by `Unverified`.
- **Consultant isolation and Hub personal channel**: Checked before `OpNotify`, `OpOperatorRelay`, self, and all generic rules; a consultant exchanges only verified, non-system `OpSend`/`OpReply` with a placed `personal` agent in the same session or same non-empty `Hub` (never itself, another consultant, a worker, or via links).
- **Cross-Epic isolation**: Placed non-personal, non-consultant agents in distinct `(Server, SessionID)` sessions never exchange mail.
- **Operator relay to the lead**: `OpOperatorRelay` is a system op to self that reaches only a placed `Lead` whose Epic is linked to the relay's non-empty `Hub`.
- **Personal peer boundaries**: Distinct personal agents exchange only verified, non-system `OpSend`/`OpReply` when both are placed in the same session or same non-empty `Hub`.
- **Project (`OffProject`)**: A project's ring (`OpNotify`) that the policy would allow is denied with `ReasonOffProject` when its recipient does not hold the project; `OffProject` changes no other decision, and a sender's never matters.
- **Personal isolation**: A personal agent mails no Epic member, linked or not, and no Epic member mails it (`ReasonPersonalOnly`); what an Epic tells the user goes through its Hub's inbox. This replaced the personal-to-linked-narrator channel when the narrator was retired (`a01ecb7`).

## How to run

1. Run all three TLA+ models with TLC (leaves the worktree clean). `AdoptLease` takes about 22 minutes on one TLC worker and 1 GiB of off-heap memory; `QuarantineFencing` and `LeadSingleSeat` take a few seconds, so run `AdoptLease` in the background:
   ```bash
   ./formal/adopt-lease-fencing/check.sh
   ```
   To check a subset of models, pass module names as arguments:
   ```bash
   ./formal/adopt-lease-fencing/check.sh AdoptLease LeadSingleSeat
   ```
   Finding 2's accepted boundary replays with its own config. It is expected to exit 1, with TLC exit 12 and `MovedAdoptionNeverFinishesStale` violated:
   ```bash
   ./formal/adopt-lease-fencing/check.sh formal/adopt-lease-fencing/AdoptLeaseMovedFinish.cfg   # MovedAdoptionNeverFinishesStale (Finding 2, accepted)
   ```
   A replay that passes means the code changed: check whether `finishAdoption` now reads Rex, and update Finding 2.
   `check.sh` resolves `JAVA_BIN` and `TLA2TOOLS_JAR` from the environment or standard host paths and cleans up TLC metadata in a temp directory on exit.

2. Run the exhaustive gateway policy test with the Go race detector:
   ```bash
   go test -race -v ./internal/core -run TestCanExchangeExhaustive
   ```

3. Read TLC results and render statecharts using the `/statechart` skill by name. When a model fails, `/statechart` prints the shortest counterexample path in plain words; when a model passes within the chart budget, `/statechart` draws the system statechart as Mermaid. Plain-English view modules live beside each spec in `formal/adopt-lease-fencing/*.view.mjs`. All three models exceed `/statechart`'s chart budget, so a passing run draws no chart and a failing one draws its bug paths only.

## Status at sync commit `36a31866f4170790bb879a9a7e5fbe915bbc1726`

Every change to a covered file from `05ad8d27` to `36a31866` was read. All four checks pass there: `AdoptLease` (`30,620,409` distinct states), `QuarantineFencing` (`67,644`), `LeadSingleSeat` (`2,370`), and `TestCanExchangeExhaustive`.

- `AdoptLease.tla`: **updated.** A Commit can now end the lease of an agent in any session: the dead holder of the project its own agent sits down in (`sitDown`, `8745a39`, `7fdfd33`). Probe may take such a lease for its ghost, and the Commit releases it under `sameGhost` or goes on without it. Releasing it without `sameGhost` violates `GhostReapNeverEvictsLiveAgent`. The other changes alter no modelled step: Probe's stricter ancestry and foreground checks only refuse hooks the model lets through, and `ForgetIdentity` no longer has activity recency to remove.
- `QuarantineFencing.tla`: no step changed. `OffProject` is recomputed under the lock with the rest of the endpoint, mail held back while the Epic is stopped is not quarantined, and `placedAsRead` compares the fence with `Fence.Equal`.
- `LeadSingleSeat.tla`: no step changed (labels, and how a resume is launched).
- `TestCanExchangeExhaustive`: **updated.** It now checks `OffProject` for every pair of its auxiliary domain; ignoring it in `CanExchange` fails the test.

### At `05ad8d27c0b7ef792e4603e5df2b87ef992531ab`

From `06b596ae` to `05ad8d27` only `internal/app/discovery.go` changed among the covered files (Finding 3's fix). All four checks passed there in the default suite: `AdoptLease` (`27,024,395` distinct states, with `LayoutWriteNeverRevertsMove`), `QuarantineFencing` (`67,644`), `LeadSingleSeat` (`2,370`), and `TestCanExchangeExhaustive` (`40,642,560` evaluations). Finding 2's replay config fails as expected.

- `AdoptLease.tla` at `05ad8d27`: `followMoves`' in-layout branch is two steps, as the code is: `FollowLayoutProbe` (the record and Rex read together before the lock, an over-approximation of the code's record-then-Rex order, since a record unchanged from its read to the lock was unchanged in between) and `FollowLayoutCommit` (under the lock, fenced by `SamePlacement`). `FollowMovesInLayout`, `FollowLayoutRead`, the `ReplayStaleLayout` switch, and `AdoptLeaseStaleLayout.cfg` are gone; `LayoutWriteNeverRevertsMove` (ghost unchanged) is in `AdoptLease.cfg`. Finding 2 is an accepted boundary, not an open finding (`MovedAdoptionNeverFinishesStale`, `AdoptLeaseMovedFinish.cfg`).

At the previous sync commit `06b596ae75cd5337138d8db370ec1479fb71b733`, every covered file was read from `f50fa2ed` to `06b596ae` (v1.5.0), and all four checks passed there in the default suite (`AdoptLease`: `15,365,034` distinct states):

- `AdoptLease.tla`: **updated, with two open findings.** It was updated for the window moves of `5b3d78c` and `f520b3d`: Rex moving a block's window to another session (`OperatorMovesWindow`) is now apart from the record following it; `followMoves`' moved-out branch reads Rex before the lock (`FollowMovedOutProbe`) and records under `samePlacement` (`FollowMovedOutCommit`); and Probe judges a contested lease moved out (`movedOut`), which Commit records under `sameGhost` or retries. Before this, the model moved Rex's truth and the record in one step and had no moved-out ghost, so the earlier pass did not describe that code. Dropping the `samePlacement` fence in `FollowMovedOutCommit` violates `MovedOutRecordMatchesRex` (a takeover into another block between the read and the lock), dropping the `sameGhost` fence for a moved-out ghost violates `GhostMoveNeverRewritesNewerPlacement`, and finishing on `sameBinding` alone violates `RecordedMoveNeverFinishesStale` after a recorded move mid-Reconcile. With Rex's truth apart from the record, the original `MovedAdoptionNeverFinishesStale` fails on the current code; it is now Finding 2's replay, and its recorded-placement part is `RecordedMoveNeverFinishesStale` in the default suite. The in-layout branch's write-back is Finding 3. Both predate `f50fa2ed`. The old single-step move hid them, so the earlier green on `MovedAdoptionNeverFinishesStale` was on a stale description of the code.
- `QuarantineFencing.tla` needed no change in its steps: the admission cache (`8032088`, `ee1a3df`) only keeps a message with committed provenance that `decideByProvenance` allows now, which the kept branch of `GateJudgeAndPrepare` covers, and the `post` split into `preparePost`/`sendPending` (`8dfa183`) keeps the pend-then-deliver order the model abstracts. Its header names the current functions and lines.
- `LeadSingleSeat.tla` needed no change: the covered summon, lead, and store changes since its last model update (`cf11877`) are renames, the delegated-lane marker, launch model/effort reporting, log capping, and JSON helpers.
- `TestCanExchangeExhaustive` changed with `CanExchange` itself: the narrator's retirement (`a01ecb7`) removed the personal-to-linked-narrator channel and made the Operator relay reach the Epic's lead, on purpose (the rewritten package comment of `internal/core/gateway.go` and the same commit's test), and `8b3517e`, `ed4c8cb`, and `f790e14` added the coverage gate. Letting a personal agent fall through to the same-Epic rule makes it fail on `personal_isolation`.
- `check.sh` gives TLC 1 GiB of off-heap memory. With the 64 MiB TLC reported without it, `OffHeapDiskFPSet` counted `AdoptLease` at 15.38M to 15.41M distinct states, varying with the fingerprint seed and always above `MSBDiskFPSet`'s `15,365,034` (seeds 1 and 2); with 1 GiB it counts `15,365,034` under seeds 2 and 41. If `check.sh` reports another count for an unchanged model, check its off-heap size first.

No open findings. Finding 2 (`finishAdoption` finishes under a move no collector has recorded) is an accepted boundary with its witness `AdoptLeaseMovedFinish.cfg`; Finding 3 (a stale in-layout `followMoves` write reverted a move; introduced in `57ade83`) is resolved in `05ad8d27`. Both are in `formal/adopt-lease-fencing/FINDINGS.md`. Finding 1 (`quarantineFenced` re-judging with a stale pre-lock `reader` endpoint) stays resolved (`76cbc796`, `internal/app/gateway.go:480-539`); see `formal/adopt-lease-fencing/FINDINGS.md`. Re-judging with the pre-lock role in `GateCommitQuarantine` still violates `NoWrongfulQuarantine`.

## Bounds, assumptions, and out of scope

- **Bounds**:
  - `AdoptLease.tla`: 2 handles of one kind, 2 blocks on one server, 2 Rex sessions, 2 conversations, 2 OS process incarnations, 2 server instances (`ServerRestarts: 1 -> 2`), 2 concurrent adopters (up to 3 probe attempts), contested ghost-lease probing (one dead or moved-out ghost per probe) with fenced reaping and move recording (`GhostReapNeverEvictsLiveAgent`, `GhostMoveNeverRewritesNewerPlacement`, `MovedOutRecordMatchesRex`), split `ReconcileLabelStart`/`ReconcileLabelDone`/`ReconcileLabelFail` (nonfatal `LabelErr`) under `paneLock`, at most 1 Rex window move (`s1 -> s2`, never back) recorded by `followMoves` (1 moved-out and 1 in-layout look-up in flight) or a Commit, at most 1 `Depart` snapshot, a two-step forget with one occupant-state flag per handle (`30,620,409` distinct states).
  - `QuarantineFencing.tla`: 1 reader agent, 1 Operator `OpOperatorRelay` message `M` to the lead addressed to `(epicA, 0)` with pending-to-committed provenance lifecycle (send-time `ContentSHA256`, write-once `pending/<token>.id`, `WriteOutboxM`, `WriteOutboxF`, `SenderGone`, `PostRecoverFromOutbox`, split `CommitProvenance` removal), concurrent distinct-content forged copy `F != M`, read-only and post-bind claiming byte-identical replay checks, 1 concurrent arrival gate, up to 1 move/departure/role transition (`67,644` distinct states).
  - `LeadSingleSeat.tla`: 1 read-only lead (`claude`, depth 0), 1 departed seat (`codex`, depth 1), 2 concurrent role summoners, 2 handle-based resume summoners (covering concurrent races, timeout-then-retry zombie pane cleanup, and already-live delivery), explicit launch-before-adoption causality (`SetSummonBlock`), 1 out-of-band `OtherAgentAdoptsPane` transition, 1 depth-1 seat summon attempt, `SummonCap = 3` (`2,370` distinct states; production `core.SummonCap = 6`).
  - `TestCanExchangeExhaustive`: finite equivalence-class domain (`40,642,560` evaluations across 5 link sets and 6 roles, including `consultant`, a custom role, and drifted `Addressed` metadata).
- **Assumptions**:
  - Atomic single-file writes (`fsutil.WriteAtomic`) and mutual exclusion under `LockLifecycle`, `LockHandle`, and `LockPane`.
  - Non-expired summon reservations inside `LeadSingleSeat.tla` (expiration after `store.PendingSummonFor = 2m` is an explicit design escape hatch, not a race violation).
  - In `QuarantineFencing.tla`, a same-content copy (matching subject, thread, and body, including one differing only in non-digested header fields such as `kind`, `priority`, `notify`, `refs`, or `labels`) cannot be judged before `M` while `pending/<token>.id` is still unbound: raw-`amq` timestamp IDs sort after `M`, and planting an earlier filename requires direct filesystem write access (which already allows writing `provenance/<id>.json` directly and is outside the gateway threat model).
  - Atomic token-backed adoption inside `LeadSingleSeat.tla` (`AdoptSeat` requires the launch token to remain in `pendingTokens`; the Go probe/commit split where a dying closed pane commits after its token is reaped is recovered by `Session.holds` + `AdoptLease.tla` takeover).
- **Out of scope**:
  - Native AMQ reminder-notice publish vs. authoritative `notice_id` provenance commit ordering (`Env.post` committing `provenance/<notice_id>.json` before deleting `provenance/pending/<token>.json`, and `admit` holding unverified reminder-shaped candidates unread and unexposed while the live parent `SenderPID` is within `pendingReminderGrace`, failing closed on exit/expiry): `QuarantineFencing.tla` covers the arrival-gate `admit`/`quarantineFenced` locking protocol only; reminder publish/settle/fail-closed behavior is verified by Go `-race` tests `TestPendingReminderAdmittedWhileSendIsInFlightAndCannotBeReplayedAfterSettle`, `TestPendingReminderFailsClosedWhenSenderExitsOrGraceExpires`, and `TestPersonalPeersFollowUpAndNewsNoticesAdmittedWhileRawQuarantined`.
  - Process crash mid-write between `PutIdentity` and `os.Remove(leasePath)` or between `PutIdentity` and `AcquireLease`.
  - `flock` deadlock freedom across locks (covered separately by lock-order verification).
  - External OS filesystem tampering by other processes of the same UNIX user (gateway is not a sandbox).
  - Multi-server deployments (single-server `ServerInstance` restarts are modeled in `AdoptLease.tla`), `amq` waker supervision, and background Claude job pane matching (`showsJobWith`).
  - In `AdoptLease.tla`: window changes within one session (`followMoves` also records `WindowID`), a departed record's last placement following its block (`unmoved`'s departed case), and a window moved back or moved twice. A second move between `followMoves`' look-up and its lock, before any collector records it, can still write a session Rex has just left; that is Finding 2's boundary, healed by the next collection. `Collect` parking a dead lease (`parkIfGone` -> `park` -> `releaseBound`) is the fenced release `SnapshotDepart`/`CommitDepart` model, within its one-departure bound. A reap or move that `admitWithGhostReap` commits before a later step of the same Commit fails (`Adopt` then settles `c.reaped`): the model makes the ghost action and the Commit one step. The per-UID agent fence registry (`registerAgentFence` in `commitAdoption` and `takeRole`) is not modeled.
  - `ensureEpicPolicy` (`internal/app/epic_lifecycle.go:660`) writes the session policy without `LockLifecycle`, which `CommitRoleChange` in `QuarantineFencing.tla` assumes of lead-state writers; it predates `f50fa2ed` and is not modeled.
  - `agent join` (`internal/app/join.go:229`) and an in-place revive (`internal/app/revive.go:839`) rename the pane without `LockPane`, so `PaneLabelMatchesLiveAdopted` covers only `labelPane` and `labelCurrent`.
  - The admission cache file (`cache/admit/<handle>.json`, `internal/store/admitcache.go:44`) is not in `ForgetIdentity`'s removal list. Its entries are keyed to the message and provenance file versions, and every hit is decided again for the reader as it is now (`admitCached`, `internal/app/gateway.go:444-459`), so a forgotten handle's entries cannot admit mail for its next occupant; it is outside `ForgottenLeavesNoOccupantState`.
  - In `QuarantineFencing.tla`, only the Operator relay `M` is modeled. A Hub ring (`sendRing`, `internal/app/hubring.go:293`) journals its pended token in the ring store before `sendPending` delivers its `OpNotify`.

## Interpreting failures and keeping in step with code

1. **Telling a real bug from a modeling error**:
   - Inspect any TLC failure with `/statechart` to get the shortest step sequence in plain English.
   - Replay that exact sequence step-by-step against the real Go code in a targeted test.
   - If the Go code reproduces the violation, it is a real product bug: record it in `formal/adopt-lease-fencing/FINDINGS.md` and fix the Go code (never weaken the invariant).
   - If the Go code prevents one of the trace's steps via a real lock or guard the spec omitted, tighten the spec to match the Go code and re-run `./formal/adopt-lease-fencing/check.sh`.
2. **When an intended code change modifies covered files**:
   - Update the matching TLA+ spec(s) (and `.view.mjs` / `TestCanExchangeExhaustive` if policy or protocol steps changed) so every indivisible TLA+ action still corresponds 1-to-1 to a real Go step.
   - Re-run `./formal/adopt-lease-fencing/check.sh`, `go test -race -v ./internal/core -run TestCanExchangeExhaustive`, and `/statechart`.
   - Advance the **Sync commit** SHA in this file and the spec headers **only after** confirming every model and test accurately describes the new commit.
   - If several changes landed without rechecking, use `/maintain-formal-verification-skill` to bring the models and sync commit back in line.
