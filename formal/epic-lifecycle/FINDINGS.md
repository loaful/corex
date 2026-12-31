# Formal Verification Findings — Epic Lifecycle (`6fd93284d3c8cb9ad16b073f4aa72487fea4eaea`)

Sync commit verified: `6fd93284d3c8cb9ad16b073f4aa72487fea4eaea` (`fix/s4-epic-lifecycle-and-link`).

All findings originally discovered at `f7382c1505acc9a7f3ee5de73959371fe91d3a10` (Finding 1, Finding 2, and the adjacent unlocked `PutLink`/`CloseEpicFor` race) are **resolved** as of `6fd93284d3c8cb9ad16b073f4aa72487fea4eaea`. All 7 safety invariants (the original 6 invariants plus `ClosedHasNoActiveLinks`) and deadlock freedom now pass exhaustively across all four checked-in TLC configurations, and `TestFlockLockOrderAcyclic` verifies 0 cycles across all 20 flock sites.

---

## Finding 1: `AtMostOneSessionPerOpenOp` violated — a single `epic open --op-id` can create two Rex sessions

- **Status**: **Resolved** as of `6fd93284d3c8cb9ad16b073f4aa72487fea4eaea`. Originally discovered by TLC (9-step shortest counterexample) and reproduced in Go at `f7382c1505acc9a7f3ee5de73959371fe91d3a10`.
- **Violated invariant**: `AtMostOneSessionPerOpenOp` (at most one Rex session created per open `--op-id`, even across crashes and retries).
- **Harm (prior to fix)**: An idempotent retry of `epic open --op-id <id>` created a second live Rex session (`Replayed: false`) after an operator closed the first session via `policy.json` (or via a hand-back `lifecycle.json`) before `EpicOp.SessionID` was persisted, silently restarting a cancelled Epic.
- **Original root cause (`f7382c1505acc9a7f3ee5de73959371fe91d3a10`)**:
  1. `newEpicSession` created the Rex session and wrote `sessions/<id>/policy.json` (`PolicyEpic`) without recording `OpenOpID`, before `OpenEpicFor` recorded `SessionID` on `EpicOpRecord`.
  2. `closeTarget` authorized a non-personal operator to close a session solely on `hasPolicy && p.Epic()` (or a hand-back-seeded `lifecycle.json`) without checking or binding unfinished `EpicCreating` open ops before calling `KillSession`.
  3. `adoptCreated` inspected only live Rex sessions (`Rex.ListSessions`), returning `found = false, err = nil` when `len(fresh) == 0` so `OpenEpicFor` fell through and created a second Rex session.
- **Original shortest TLC counterexample (9 steps)**:
  1. `OpenStartNew("o1")` -> `OpenRexCreate` (`s1`) -> `OpenWritePolicy` (`s1`) -> `OpenCrashBeforeOpRecord`.
  2. `CloseStartWithOp("c1", "s1")` (or `CloseStartNoOp("s1")`) -> `CloseKillAndPark` -> `CloseCrashMidOp` (or `CloseWriteTombstone`).
  3. `OpenStartNew("o1")` saw `AdoptFresh("o1") = {}` and fell through to `OpenRexCreate`, creating a second session `s2` (`createdByOp["o1"] = {"s1", "s2"}`).
- **Resolution (`6fd93284d3c8cb9ad16b073f4aa72487fea4eaea`)**:
  - `internal/store/policy.go`: Added `OpenOpID` (`json:"open_op_id,omitempty"`) to `SessionPolicy` and `Store.SessionPolicies()`.
  - `internal/app/epic.go` (`newEpicSession`) and `internal/app/epic_lifecycle.go` (`ensureEpicPolicy`): Stamp `p.OpenOpID` on every Epic `policy.json` created under `--op-id`.
  - `internal/app/epic_lifecycle.go` (`creatingOpenForClose`, `bindCreatingOpen`, `openOpIDForSession`) and `internal/app/close.go` (`closeEpic`): Under `LockEpicLifecycle` + `LockLifecycle`, before `DryRun` returns (for ambiguity checks) and before `PutEpicOp(EpicClosing)` / `KillSession` (and again as defense-in-depth at the top of `finishClose`), close reconciles any unfinished `EpicCreating` open op that could own the target session: an exact `OpenOpID` on `policy.json` or `lifecycle.json` binds only that op; without `OpenOpID`, fallback uses `PriorSessions`/server/label and refuses with `fault.Conflict` (`op_id_ambiguous`) whenever multiple creating ops or multiple live candidates could match. Binding advances the open op to `EpicPartialStart` with `SessionID` durably before `KillSession`.
  - `internal/app/epic_lifecycle.go` (`recordedSessionForOpenOp`, `adoptCreated`): When `len(fresh) == 0`, `adoptCreated` checks persisted `EpicLifecycles()` and `SessionPolicies()` for `op.OpID` and binds the op instead of creating a second session, preventing duplicates even after an external raw `rex session kill` of a policied session.
  - **Regression tests**: `TestFinding1OpenOpIDNeverCreatesDuplicateSessionAfterClose` (6 subtests covering policy-only close + retry, crash after kill before tombstone, unpolicied hand-back + close, multi-open closing second without misattributing first, multi-open ambiguous close refusal, and raw session kill recovery) in `internal/app/epic_lifecycle_findings_test.go`, plus `TestSessionPoliciesListsRecordedAndPreservesOpenOpID` in `internal/store/policy_test.go`.

---

## Finding 2: `ClosedLinksPreserved` violated — `finishClose` permanently drops effective `ClosedLinks` when `lifecycle.json` is absent

- **Status**: **Resolved** as of `6fd93284d3c8cb9ad16b073f4aa72487fea4eaea`. Originally discovered by TLC (15-step shortest counterexample) and reproduced in Go at `f7382c1505acc9a7f3ee5de73959371fe91d3a10`.
- **Violated invariant**: `ClosedLinksPreserved` (every Hub/personal link effective when `finishClose` enters its unlink phase is preserved durably on the closed `lifecycle.json` tombstone).
- **Harm (prior to fix)**: When `lifecycle.json` was absent (`hasLC == false`), `finishClose` skipped persisting `ClosedLinks` onto `lifecycle.json` before `DeleteLink`. If close crashed between `DeleteLink` and `advanceEpic(EpicClosed)`, an unkeyed close (or retry of an unkeyed close) wrote `State: "closed", ClosedLinks: []`, and `replayClose` did not merge `op.ClosedLinks` back onto `lifecycle.json`, permanently revoking archived access under `epic list --include-closed`.
- **Original shortest TLC counterexample (15 steps)**:
  1. `OpenStartNew("o1")` -> `OpenRexCreate` (`s1`) -> `OpenWritePolicy` (`s1`) -> `OpenRecordOpPartial` -> `OpenCrashAfterOpWrite` (`lifecycle.json` absent).
  2. `OpenLinkSession("o1", "l1")` -> `CloseStartWithOp("c1", "s1")` -> `CloseKillAndPark` -> `ClosePersistClosedLinks` (persisted `l1` only to `closeOpLinks["c1"]`) -> `CloseDeleteOneLink("l1")` -> `CloseCrashMidOp`.
  3. `CloseStartNoOp("s1")` -> `CloseKillAndPark` -> `ClosePersistClosedLinks` -> `CloseWriteTombstone` wrote `lcState["s1"] = "closed", lcClosedLinks["s1"] = {}` while `unlinkEffective["s1"] = {"l1"}`.
- **Resolution (`6fd93284d3c8cb9ad16b073f4aa72487fea4eaea`)**:
  - `internal/app/epic_lifecycle.go` (`finishClose`): When `!hasLC && len(closedLinks) > 0`, materializes a minimal `store.EpicPartialStart` `lifecycle.json` (with `SessionID`, `Server`, `OpenOpID`, `ClosedLinks`, and zero `OpenedAt`) durably **before** the first `Store.DeleteLink`, for both keyed and unkeyed closes.
  - `internal/app/close.go` (`replayClose`): When `lc.State == store.EpicClosed` and `op.ClosedLinks` contains grants missing from `lc.ClosedLinks`, merges them onto `lifecycle.json` via `PutEpicLifecycle` **before** advancing `op` to `EpicClosed`.
  - **Regression tests**: `TestFinding2ClosePreservesClosedLinksWhenLifecycleAbsent` (3 subtests covering keyed crash + unkeyed close + replay, `replayClose` merge onto an already-closed tombstone, and unkeyed close crash before `advanceEpic`) in `internal/app/epic_lifecycle_findings_test.go`, plus updated post-`DeleteLink` injection in `TestCloseEpicOpIDPreservesClosedArchiveAcrossCrashAndReplay` (`internal/app/progress_test.go`).

---

## Finding 3 (Scope-Fuse): Concurrent `PutLink` / `CloseEpicFor` race can attach a live link to an already-closed Epic

- **Status**: **Resolved** as of `6fd93284d3c8cb9ad16b073f4aa72487fea4eaea`. Originally noted as an adjacent observation at `f7382c1505acc9a7f3ee5de73959371fe91d3a10`.
- **Guarded invariant**: `ClosedHasNoActiveLinks` (`lcState[s] = "closed" => activeLinks[s] = {}`).
- **Harm (prior to fix)**: `linkEpic` (`internal/app/epic.go`) and `Env.link` (`internal/app/gateway.go`) called `Store.PutLink` without holding `LockEpicLifecycle` (and non-personal `linkEpic` did not check `EpicLifecycle` or `Rex.InspectSession`), allowing a late `PutLink` to attach a surviving live link onto an already-closed Epic.
- **Resolution (`6fd93284d3c8cb9ad16b073f4aa72487fea4eaea`)**:
  - `internal/app/epic.go` (`checkLinkableEpic`, `linkEpic`) and `internal/app/gateway.go` (`Env.link`): Guard both `linkEpic` (non-personal Hub branch) and `Env.link` (`link == true`, non-dry-run path) under `e.Store.LockEpicLifecycle(ctx)`, checking `Store.EpicLifecycle` (`lc.State != store.EpicClosed`, refusing with `fault.Conflict` / `epic_closed`) and `Rex.InspectSession` atomically with `Store.PutLink` against `CloseEpicFor` (and checking `checkLinkableEpic` in `PreviewLink` as well).
  - **Regression tests**: `TestPutLinkAndCloseEpicForRaceNeverLeavesLiveLinkOnClosedEpic` (3 subtests including a deterministic `InspectSession` race window and concurrent `-race` stress) in `internal/app/epic_lifecycle_findings_test.go`.
  - **Lock-order preservation**: `TestFlockLockOrderAcyclic` remains strictly 0-cycle (20 flock sites, 19 lock domains, 31 edges).

---

## Verified Clean Properties (All 7 Invariants + Deadlock + Lock-Order DAG)

Every bound below is checked by `./formal/epic-lifecycle/check.sh` with zero errors and zero states left on queue (first at `6fd93284d3c8cb9ad16b073f4aa72487fea4eaea`; the counts are from goal 03's S2 of the close hand-back pin, after every configuration gained `ClosePinHonored` and each close a pin of `Pins`; MultiOpen's recounted at `06b596a`: the earlier 12,733,460, like an as-is 12,683,882, came from 4-worker JBR 21 runs with TLC's 64MB fingerprint set, while 2g runs, a 1-worker run, and a Temurin 25 run all give 12,612,093, so `check.sh` now passes `-XX:MaxDirectMemorySize=2g`):

| Checked-in Config | Exact Command | Invariants Checked | Distinct States | States Generated | Depth | Result |
| --- | --- | --- | ---: | ---: | ---: | --- |
| `EpicLifecycle.cfg` | `./formal/epic-lifecycle/check.sh formal/epic-lifecycle/EpicLifecycle.cfg` | All 7 invariants + `ClosePinHonored` + `HandBackFrozenAfterFence` + `NoDeadlock` (`MaxSeq=2`, 2 digests, 2 sessions, 1 link, keyed + unkeyed close, manual link) | 172,678 | 426,645 | 29 | Pass (~2s) |
| `EpicLifecycleMultiOpen.cfg` | `./formal/epic-lifecycle/check.sh formal/epic-lifecycle/EpicLifecycleMultiOpen.cfg` | All 7 invariants + `ClosePinHonored` + `HandBackFrozenAfterFence` + `NoDeadlock` (2 competing open ops `o1`/`o2`, stranger sessions `AllowStranger=TRUE`, unkeyed close, manual link) | 12,612,093 | 31,998,647 | 40 | Pass (~1m) |
| `EpicLifecycleHandBackSeq3.cfg` | `./formal/epic-lifecycle/check.sh formal/epic-lifecycle/EpicLifecycleHandBackSeq3.cfg` | All 7 invariants + `ClosePinHonored` + `HandBackFrozenAfterFence` + `NoDeadlock` (`MaxSeq=3`, 2 hand-back op-ids `h1`/`h2`, 2 digests, 1 session, 1 link, keyed close) | 249,789 | 701,140 | 28 | Pass (~2s) |
| `EpicLifecycleChart.cfg` | `./formal/epic-lifecycle/check.sh formal/epic-lifecycle/EpicLifecycleChart.cfg` | All 7 invariants + `ClosePinHonored` + `HandBackFrozenAfterFence` + `NoDeadlock` (compact single-session chart model) | 1,529 | 3,603 | 19 | Pass (<1s) |
| `EpicLifecycleGrant.cfg` | `./formal/epic-lifecycle/check.sh formal/epic-lifecycle/EpicLifecycleGrant.cfg` | All 7 invariants + `ClosePinHonored` + `HandBackFrozenAfterFence` + the 5 grant invariants + `GrantHeadMonotonic` (action property) + `NoDeadlock` (`Amends={a1,a2}`, `MaxRev=3`, 1 session, keyed + unkeyed close with crashes, approve with a crash after its commit; goal 03) | 467,569 | 1,291,484 | 30 | Pass (~3s) |
| `EpicLifecycleSlots.cfg` | `./formal/epic-lifecycle/check.sh formal/epic-lifecycle/EpicLifecycleSlots.cfg` | All 7 invariants + `ClosePinHonored` + `HandBackFrozenAfterFence` + `SlotOccupancyListed` + `SlotRulesHold` + `NoDeadlock` (`ModelSlots=TRUE`, `MaxLeases=3`, 1 open op, 2 sessions, strangers, keyed close, close releases after the tombstone, successor assigns, user parks) | 6,154,468 | 20,721,450 | 42 | Pass (~1m) |

Across all checked-in bounds above, TLC exhaustively verified:

1. **`MonotonicAndClosedIrreversible`**: `lcState` rank never decreases (`partial_start(1) < opened(2) < hand_back(3) < closed(4)`), including when a first hand-back or pre-unlink `finishClose` seeds `lifecycle.json` from absence, and once `closed` it stays `closed` forever.
2. **`CloseOpImpliesClosedTombstone`**: `advanceEpic(EpicClosed)` persists `lifecycle.json` before marking the close op `closed`, and `replayClose` merges any missing `op.ClosedLinks` onto `lifecycle.json` before marking `op` `closed`.
3. **`AtMostOneSessionPerOpenOp`**: An open `--op-id` creates at most one Rex session across crashes, closes (keyed or unkeyed, policied or hand-back-only, single or competing opens with strangers), and retries.
4. **`HandBackSafety`**: `NoteHandBack` never panics on a `Seq -> Digest` conflict, every `Seq` keeps its digest forever, every hand-back `--op-id` binds to a single `Seq`, and `recordHandBack` never overwrites an unbackfilled `hand-back.json`.
5. **`CloseReviveMutualExclusion`**: `LockEpicLifecycle` + `Rex.InspectSession` keep Close and Revive mutually exclusive and prevent Revive from launching agents into a closed or killed session.
6. **`ClosedLinksPreserved`**: Every link effective when `finishClose` enters its unlink phase is preserved durably on the closed `lifecycle.json` tombstone, even when `lifecycle.json` was initially absent and close crashes mid-unlink or races with an unkeyed close.
7. **`ClosedHasNoActiveLinks`**: `linkEpic` and `Env.link` serialize under `LockEpicLifecycle` and check `lcState != "closed"` + `Rex.InspectSession` before `PutLink`, so no closed Epic ever holds an active link.
8. **The grant chain** (goal 03, `EpicLifecycleGrant.cfg`; every other configuration sets `Amends = {}`). Close is three steps under `LockEpicLifecycle`, as in `finishClose`: `CloseFence` (closing.json), `CloseSettle` (`VoidPending`), `CloseKillAndPark`, and a crash may end the run after any of them, leaving the fence with the session live.
   - `GrantChainConsistent`: the head is r1 plus one revision per approved amendment, each its own number, made on the head it superseded. (`OneCommitPerBase`, that two proposals on one base never both commit, follows from it: distinct revisions each equal to base + 1 have distinct bases. It is kept as the statement of the spec's row.)
   - `CommittedNeverVoid`: a proposal the chain approved is never void or dropped, even when the approval died after its commit and a sibling's approval, a drop, or a close settles it first.
   - `NoCommitAfterCloseBegan`: no revision is notarized while closing.json stands, whether the close finished, crashed before its settle, or crashed before its kill.
   - `ClosedLeavesNothingPending`: a closed Epic has no pending proposal.
   - `GrantHeadMonotonic` (`PROPERTY`): the head never moves back.
   - `HandBackFrozenAfterFence` (`PROPERTY`, every configuration): once the fence is written no hand-back step changes the stored or listed hand-back. Which hand-back may be closed on by its declared revision against the head is checked in Go before the fence and not modelled (its pin, and that the lifecycle's latest one was published, are: item 9); this property is what makes that one check enough, and the Go regressions carry the rest (`TestCloseRefusesAHandBackBelowTheHead`, `TestKeyedCloseReplayChecksTheHandBack`, `TestCloseRefusesAnUnpublishedHandBack`, `TestAFencedCloseKeepsItsHandBack`).

   Each was checked against a mutant that removes one guard, run on a scratch copy at S3 (`EpicLifecycleGrant.cfg` unless named): approving through the fence (`GrantApprove` without its `closingFence` check, `GrantPropose` unchanged) violates `NoCommitAfterCloseBegan`; voiding a committed sibling (`SettledBelow` without the chain check) violates `CommittedNeverVoid`; approving off a moved head violates `GrantChainConsistent`; a close that settles nothing violates `ClosedLeavesNothingPending`; a drop that rolls back the last revision (head and record) violates `GrantHeadMonotonic`; a hand-back past the fence (`HandBackFirstStore` without its guard, or `HandBackListInLifecycle` without it under `EpicLifecycle.cfg`) violates `HandBackFrozenAfterFence`. `OneCommitPerBase` has no mutant of its own: every one that breaks it breaks `GrantChainConsistent` first.
9. **`ClosePinHonored`** (goal 03 S2, every configuration): a close pinned to a hand-back (`--hand-back`, a seq and the digest it had; the pin is `NOPIN` or a `<<Seq, Digest>>` of `Pins`, persisted on the close op as `closeOpPin`) acts only on that one. While a close holds the lifecycle lock, from its start through the fence and kill to its tombstone, the published hand-back (`storedHBSeq`, `storedHBDigest`) is the one its pin names, a keyed close's from its record; and a pinned close op recorded `closed` names the published hand-back. `PinMatches` guards the new close (`closeEpic`), the replay of a recorded one before it writes anything (`replayClose`), and the fence (`finishClose`, with `hand_back_unpublished` at every revision); `closedAlready` checks the published hand-back as well, so the replay of the op it records answers the same. Mutants on a scratch copy: dropping `PinMatches` at the new keyed close violates `ClosePinHonored` in all six configurations; dropping it at the replay violates it under `EpicLifecycle.cfg` and `EpicLifecycleHandBackSeq3.cfg` (a crash after the op record, then a newer hand-back, then the replay), the configurations with room for a second hand-back; dropping it at `closedAlready` violates it under `EpicLifecycle.cfg`, `EpicLifecycleMultiOpen.cfg`, and `EpicLifecycleGrant.cfg`, the configurations where an unkeyed close can close the Epic before the keyed op is first seen (`AllowCloseNoOp`). The Go regressions are in `internal/app/close_pin_test.go`.
10. **Static Flock Lock-Order DAG (`TestFlockLockOrderAcyclic`)**: At `06b596ae75cd5337138d8db370ec1479fb71b733`, all 25 production `fsutil.Flock` / `FlockShared` / `FlockDir` call sites across 23 lock domains and 53 extracted interprocedural lock-order edges form a strict DAG with zero cycles (20 sites, 19 domains, and 31 edges when first verified). The 53rd edge, `notify -> hub_inbox`, came with the Hub ring store (`8dfa183`): `createRingStore` (`internal/app/hubring.go`) holds `notifications.lock` while it reads the Hub inbox, whose `indexHubInbox` (`internal/store/hubinbox_index.go:777-802`) try-locks `inbox.lock` without waiting.

## Note: a hand-back guard no checked bound exercises (not evidence)

Recorded at `06b596ae75cd5337138d8db370ec1479fb71b733`. Removing the conjunct `(storedHBSeq = 0 \/ HasHB(storedHBSeq, storedHBDigest))` from `HandBackListInLifecycle` leaves `EpicLifecycle.cfg` passing with the same 172,678 distinct and 426,645 generated states, so at these bounds the guard excludes no reachable state. The likely reason (read from the model, not proven): every state with a stored hand-back that the lifecycle does not list has `LatestHBSeq = 0` (only `HandBackFirstStore` writes `hand-back.json` before the lifecycle lists it, and then at Seq 1 with nothing listed), which the action's `LatestHBSeq > 0` already rules out, or is taken first by `HandBackBackfill`. The code's matching step is the backfill in `recordHandBack` (`internal/app/handback.go:154-175`), which runs before any new report is listed. This mutant is not evidence that `HandBackSafety` can fail; the mutant that drops the hand-back op-id refusal from the same action is (it violates `HandBackSafety` in `EpicLifecycle.cfg`). The guard stays: it states the code's order, and a later change that lets `hand-back.json` lead the lifecycle at a later Seq would make it load-bearing.


## Performance: deduplicated configurations and a pooled runner

Measured on a 15-core Apple M5 Pro, 24 GB RAM, macOS arm64. The machine was shared with unrelated work during these runs (load average 16-34 on 15 cores), so the absolute wall-clock numbers move by tens of percent between runs; the state counts do not.

### epic-lifecycle: 498s -> 31s

Before (`a9a27b7e`, 9 configurations run one after another, `-workers 4`, JBR 21.0.10, `OffHeapDiskFPSet`): 498s wall. The costs were `EpicLifecycleMultiOpen` 135s / 13.7M distinct, `EpicLifecycleDelivery` 132s / 3.66M, `EpicLifecycleDeliveryPlanB` 86s / 3.78M, `EpicLifecycleSlots` 56s / 6.15M, `EpicLifecycleHandBackSeq3` 39s / 1.94M, `EpicLifecycleDeliveryRework` 20s / 0.83M, `EpicLifecycle` 12s, `EpicLifecycleGrant` 3s, `EpicLifecycleChart` under 1s (about 30M distinct states in all).

After (this tree, 11 configurations, 5 at a time with 3 workers each, Temurin 25.0.5 LTS, `MSBDiskFPSet`): 30.7s wall inside `check.sh` (31.11s for the command line the DONE WHEN line times), a 16x reduction, over 4.0M distinct states.

| Configuration | Distinct | Generated | Seconds |
| --- | ---: | ---: | ---: |
| `EpicLifecycleDeliveryNoOpClose` | 830,512 | 3,303,543 | 27.5 |
| `EpicLifecycleDeliveryRework` | 825,394 | 2,758,721 | 30.2 |
| `EpicLifecycleDelivery` | 619,401 | 1,934,837 | 20.6 |
| `EpicLifecycleHandBackSeq3` | 441,853 | 1,479,010 | 23.8 |
| `EpicLifecycleSlots` | 439,638 | 1,574,218 | 11.1 |
| `EpicLifecycle` | 364,326 | 1,135,291 | 13.7 |
| `EpicLifecycleDeliveryTwoHandBacks` | 193,104 | 600,377 | 6.6 |
| `EpicLifecycleMultiOpen` | 111,792 | 287,576 | 3.9 |
| `EpicLifecycleGrant` | 111,136 | 342,771 | 3.9 |
| `EpicLifecycleDeliveryPlanB` | 72,969 | 182,738 | 4.3 |
| `EpicLifecycleChart` | 1,793 | 4,439 | 1.5 |
| **Total** | **4,011,918** | **13,603,521** | |

### What changed

1. **One axis per configuration.** The base configurations each turned on most orthogonal axes at once: links, attention keeps, unkeyed closes, rework, amendments and delivery were on in most of them, and each of the four delivery configurations carried the whole delivery flow again. The same open/close/hand-back transition was therefore explored as the product of those axes in several configurations. Each configuration now carries the axes its header comment names and turns the others off, and every axis the 9 had is still on somewhere: two amendments across three revisions and a close presented at a stale work epoch in `EpicLifecycleDelivery`, the unkeyed close at a stale epoch in `EpicLifecycleDeliveryNoOpClose`, rework interleaved with an amendment in `EpicLifecycleDeliveryRework`, and stranger sessions with slot leases in `EpicLifecycleSlots`. Two configurations were added to hold axes the old delivery configurations had combined: `EpicLifecycleDeliveryNoOpClose` and `EpicLifecycleDeliveryTwoHandBacks`. Two products the 9 configurations had are left out on purpose, because each costs more than the whole suite: strangers with links and slot leases (296s) and three revisions with delivery and rework (176s).
2. **One property formula per configuration.** TLC evaluates every formula listed under `PROPERTY` separately over every state, and 57% of the base suite's time went to those per-state property evaluations. The properties are unchanged as formulas; the spec now groups them into `FreezeActionProps`, `LifecycleActionProps`, `GrantActionProps` and `DeliveryActionProps`, and each cfg lists the one group it used to spell out (19 names become 1 in the delivery configs). TLC still reports the failing conjunct by name (`Action property HandBackFrozenAfterFence is violated`), so a falsifying mutation names the same property as before. Expanded, the set of property names is identical to the base suite's union (19 names, none added or dropped), and each configuration checks the same names it listed before the grouping.
3. **Runtime and fingerprint set.** `formal/lib/tlc.sh` picks the highest Java it knows of (25 here) and uses TLC's default `MSBDiskFPSet` there, where it works, and `OffHeapDiskFPSet` on Java 21 and older, where `MSBDiskFPSet` throws, with a 2 GiB default direct-memory budget for the whole pool divided across its jobs and a floor of 256 MiB each (`TLC_DIRECT_MB` overrides the budget). `JAVA_BIN` overrides the runtime choice.
4. **Bounded parallel pool.** `check.sh` runs the configurations in a pool sized from the CPU count (`ceil(cpus/3)` at 3 workers each for epic-lifecycle; measured against 11x1, 5x3, 3x5, 2x7, 6x2 and 8x2), longest configurations in the first wave, with a per-configuration wall-clock budget that fails the run instead of hanging, and a timeout or error status that reaches the exit code instead of being swallowed. Each job gets its own working directory and `java.io.tmpdir`. The scripts run under the stock macOS `/bin/bash` 3.2.

### Mutation parity

Each guard was removed from a scratch copy of `EpicLifecycle.tla`. The 11 caught mutants were run in one configuration per side, the one that owns the axis, and the stale-epoch mutant was also run against all 11 configurations of this tree. The 8 that pass were run against the whole of both suites. 11 were caught by this tree, and each of those 11 was caught by the base suite too, by the same invariant or property name; the other 8 pass in both suites, so no guard that the base suite caught went uncaught here. No mutant was caught by the base suite alone.

| Guard removed | This suite (violated property) | Base suite |
| --- | --- | --- |
| `HandBackListInLifecycle`: hand-back op-id refusal | `HandBackSafety` | caught |
| `HandBackFirstStore`: `~closingFence` | `HandBackFrozenAfterFence` | caught |
| `GrantAmend`: `~closingFence` | `NoAmendAfterCloseBegan` | caught |
| `DeliveryClaim`: landed-identity refusal | `ClaimHeldBound` | caught |
| `DeliveryClaim`: `~pubInFlight` | `NoReplacementWhileUnresolved` | caught |
| `CloseStartNoOp`: `PinMatches(s, p)` | `ClosePinHonored` | caught |
| `CloseStartNoOp`: the work-epoch conjunct (`we = workEpoch \/ we = OpEpoch`) | `NoStaleEpochClose` (in `EpicLifecycleDeliveryNoOpClose`) | caught |
| `KeepAttention`: `~closingFence` | `NoAttentionAfterCloseFence` | caught |
| `OpenStartNew`: `AdoptFresh(op) = {}` | `AtMostOneSessionPerOpenOp` | caught |
| `BeginRework`: `~closingFence` | `ReworkFrozenAfterFence` | caught |
| `ObserveLanded`: `remoteOutcome = "accepted"` | `NoReleaseWhileOutcomeUnknown` | caught |
| `CloseStartNoOp`: the close-target conjunct `(s = PrimarySession /\ closingFence) \/ (HandBackNotReworked(s) /\ HandBackRevCurrent(s))` (removed whole) | passes | passes |
| `ManualLinkSession`: `lcState[s] # "closed"` | passes | passes |
| `ReviveAcquireAndCheck`: `lcState[s] # "closed"` | passes | passes |
| `KeepAttention`: `lcState[PrimarySession] # "closed"` | passes | passes |
| `Escalate`: `~closingFence` | passes | passes |
| `RemoteAccept`: `remoteOutcome = "pending"` | passes | passes |
| `CommitRework`: `~closingFence` | passes | passes |
| `DispatchFence`: `~closingFence` | passes | passes |

The second group is a gap the base suite already had: removing those 8 guards leaves both suites green, so neither suite can tell whether the guard is load-bearing. It does not mean the states those actions cover are unreachable — probes reach pre-states after `BeginRework`, after `CloseFence` into `CloseCrashMidOp`, and after `RemoteReject` (the pre-state of `RemoteAccept`, with `remoteOutcome = "rejected"`) — so the guards are unwitnessed at these bounds rather than redundant. They are recorded here, not claimed as covered.

### The other four suites

`formal/lib/tlc.sh` is shared by all five `check.sh` scripts; the same runner changes (pool, workers from the CPU count, timeout, per-config output) apply to each.

| Suite | Before | After |
| --- | --- | --- |
| `formal/adopt-lease-fencing/check.sh` | 31m04s (AdoptLease alone, `-workers 1`, JBR 21) | 335s at `-workers 13`, Temurin 25; same 30,620,409 distinct states. 287s in a quieter run on the same machine |
| `formal/doorbell-confirm/check.sh` | 164s serial (in-adapter 144s, codex 13s, too-wide 6s, chart 1s) | 50s for all 5 configurations (in-adapter 50s, codex 22s, too-wide 10s, stealth 3s, chart 2s, run at once) |
| `formal/hub-bell/check.sh` | 83s serial (hub-bell 46s, project 35s, quiet 1s, two-entries 1s) | 49s for the 4 configurations and 7 negative controls (hub-bell 48s, project 42s, two-entries 4s, quiet 3s, run at once); the 7 controls still fail their named properties as designed |
| `formal/hub-inbox/check.sh` | under 1s | 1.3s |

`make check` (the repository test suite) passes on this tree: 1378 tests passed, 21 skipped, 0 failed.
