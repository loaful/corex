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

Every bound below is checked by `./formal/epic-lifecycle/check.sh` with zero errors and zero states left on queue (first at `6fd93284d3c8cb9ad16b073f4aa72487fea4eaea`; the counts are from goal 03's S2 of the close hand-back pin, after every configuration gained `ClosePinHonored` and each close a pin of `Pins`):

| Checked-in Config | Exact Command | Invariants Checked | Distinct States | States Generated | Depth | Result |
| --- | --- | --- | ---: | ---: | ---: | --- |
| `EpicLifecycle.cfg` | `./formal/epic-lifecycle/check.sh formal/epic-lifecycle/EpicLifecycle.cfg` | All 7 invariants + `ClosePinHonored` + `HandBackFrozenAfterFence` + `NoDeadlock` (`MaxSeq=2`, 2 digests, 2 sessions, 1 link, keyed + unkeyed close, manual link) | 172,678 | 426,525 | 28 | Pass (~2s) |
| `EpicLifecycleMultiOpen.cfg` | `./formal/epic-lifecycle/check.sh formal/epic-lifecycle/EpicLifecycleMultiOpen.cfg` | All 7 invariants + `ClosePinHonored` + `HandBackFrozenAfterFence` + `NoDeadlock` (2 competing open ops `o1`/`o2`, stranger sessions `AllowStranger=TRUE`, unkeyed close, manual link) | 12,730,722 | 32,521,528 | 40 | Pass (~1m) |
| `EpicLifecycleHandBackSeq3.cfg` | `./formal/epic-lifecycle/check.sh formal/epic-lifecycle/EpicLifecycleHandBackSeq3.cfg` | All 7 invariants + `ClosePinHonored` + `HandBackFrozenAfterFence` + `NoDeadlock` (`MaxSeq=3`, 2 hand-back op-ids `h1`/`h2`, 2 digests, 1 session, 1 link, keyed close) | 249,789 | 701,140 | 28 | Pass (~2s) |
| `EpicLifecycleChart.cfg` | `./formal/epic-lifecycle/check.sh formal/epic-lifecycle/EpicLifecycleChart.cfg` | All 7 invariants + `ClosePinHonored` + `HandBackFrozenAfterFence` + `NoDeadlock` (compact single-session chart model) | 1,529 | 3,603 | 19 | Pass (<1s) |
| `EpicLifecycleGrant.cfg` | `./formal/epic-lifecycle/check.sh formal/epic-lifecycle/EpicLifecycleGrant.cfg` | All 7 invariants + `ClosePinHonored` + `HandBackFrozenAfterFence` + the 5 grant invariants + `GrantHeadMonotonic` (action property) + `NoDeadlock` (`Amends={a1,a2}`, `MaxRev=3`, 1 session, keyed + unkeyed close with crashes, approve with a crash after its commit; goal 03) | 467,569 | 1,290,974 | 30 | Pass (~3s) |
| `EpicLifecycleSlots.cfg` | `./formal/epic-lifecycle/check.sh formal/epic-lifecycle/EpicLifecycleSlots.cfg` | All 7 invariants + `ClosePinHonored` + `HandBackFrozenAfterFence` + `SlotOccupancyListed` + `SlotRulesHold` + `NoDeadlock` (`ModelSlots=TRUE`, `MaxLeases=3`, 1 open op, 2 sessions, strangers, keyed close, close releases after the tombstone, successor assigns, user parks; OWL-37 04) | 6,154,468 | 20,721,450 | 42 | Pass (~1m) |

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
9. **`ClosePinHonored`** (goal 03 S2, every configuration): a close pinned to a hand-back (`--expected-seq`, `--expected-digest`; the pin is `NOPIN` or a `<<Seq, Digest>>` of `Pins`, persisted on the close op as `closeOpPin`) acts only on that one. While a close holds the lifecycle lock, from its start through the fence and kill to its tombstone, the published hand-back (`storedHBSeq`, `storedHBDigest`) is the one its pin names, a keyed close's from its record; and a pinned close op recorded `closed` names the published hand-back. `PinMatches` guards the new close (`closeEpic`), the replay of a recorded one before it writes anything (`replayClose`), and the fence (`finishClose`, with `hand_back_unpublished` at every revision); `closedAlready` checks the published hand-back as well, so the replay of the op it records answers the same. Mutants on a scratch copy: dropping `PinMatches` at the new keyed close violates `ClosePinHonored` in all six configurations; dropping it at the replay violates it under `EpicLifecycle.cfg` and `EpicLifecycleHandBackSeq3.cfg` (a crash after the op record, then a newer hand-back, then the replay), the configurations with room for a second hand-back; dropping it at `closedAlready` violates it under `EpicLifecycle.cfg`, `EpicLifecycleMultiOpen.cfg`, and `EpicLifecycleGrant.cfg`, the configurations where an unkeyed close can close the Epic before the keyed op is first seen (`AllowCloseNoOp`). The Go regressions are in `internal/app/close_pin_test.go`.
10. **Static Flock Lock-Order DAG (`TestFlockLockOrderAcyclic`)**: All 20 production `fsutil.Flock` / `FlockShared` / `FlockDir` call sites across 19 lock domains and 31 extracted interprocedural lock-order edges form a strict DAG with zero cycles.
