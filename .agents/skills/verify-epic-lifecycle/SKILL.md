---
name: verify-epic-lifecycle
description: >
  Formally verify corex's Epic lifecycle protocol (Open / HandBack / Revive / Close
  and --op-id recovery) with TLA+ / TLC, and verify repository-wide flock lock-order DAG
  acyclicity with TestFlockLockOrderAcyclic. Use whenever editing Epic lifecycle state
  transitions, op-id reconciliation, hand-back numbering, close/revive locking, link/close
  atomicity, or any fsutil.Flock / FlockShared / FlockDir call site.
---

# Verify Epic Lifecycle & Flock Lock-Order DAG

This project-local verification skill guards two high-cost concurrency and crash-recovery surfaces in `corex`:

1. **Epic lifecycle state machine, link/close serialization & crash recovery** (`formal/epic-lifecycle/EpicLifecycle.tla`), checked exhaustively with TLA+ / TLC.
2. **Repository-wide flock lock-acquisition order** (`internal/app/lock_order_test.go`), checked directly on production Go AST + `go/types` without external dependencies.

## Coverage & Sync Record

- **Sync commit**: `06b596ae75cd5337138d8db370ec1479fb71b733`
- **Covered Epic lifecycle files & functions**:
  - `internal/store/epic_lifecycle.go`: `EpicLifecycle`, `EpicLifecycle.Advance`, `NoteHandBack`, `NoteHandBackOp`, `LatestHandBack`, `HandBackRef.Accepts`, `EpicOpRecord`, `EpicOpRecord.Advance`, `PutEpicOp`, `DeleteEpicOp`, `EpicOps`, `LockEpicLifecycle`
  - `internal/store/policy.go`: `SessionPolicy` (`OpenOpID`), `SessionPolicy`, `PutSessionPolicy`, `SessionPolicies`
  - `internal/app/epic.go`: `OpenEpicFor`, `newEpicSession`, `checkLinkableEpic`, `linkEpic`
  - `internal/app/gateway.go`: `Env.link`
  - `internal/app/epic_lifecycle.go`: `advanceEpic`, `lockedAdvanceEpic`, `reconcileOpen`, `dropUnstartedOp`, `liveOpenCandidates`, `recordedSessionForOpenOp`, `creatingOpenForClose`, `bindCreatingOpen`, `openOpIDForSession`, `adoptCreated`, `ensureEpicPolicy`, `finishClose`, `mergeLinks`
  - `internal/app/handback.go`: `RecordHandBackWith`, `recordHandBack`, `storeHandBack`
  - `internal/app/close.go`: `CloseEpicFor`, `closeEpic`, `closeTarget`, `closedAlready`, `replayClose`, `refuseStaleHandBack`, `refuseHandBackMismatch`, `closeSlot`, `closedEpicSlots`, `settleRelease` (its stale-answer merge is covered by `TestALateParkAnswerNeverUndoesARelease`, not the model)
  - `internal/app/revive.go`: `ReviveEpic`, `launchRevived`, `dropPendingRevives`
  - `internal/app/worktree.go`: `acquireWorktree`, `resumeAcquisition`, `leadOrRelease`, `releaseSlot`, `GitSlot.assign`, `GitSlot.park` (the Epic's git-slot slot; `EpicLifecycleSlots.cfg`)
  - `internal/store/epic_slot.go`: `SlotAcquisition`, `PutSlotAcquisition`, `DeleteSlotAcquisition`
  - `internal/app/amend.go`: `Amend`, `amendDirect`, `commitAmend`, `requestAmend`, `resolveRequests`, `VoidPending`, `DropAmendment`, `refuseClosed` (the grant chain; `EpicLifecycleGrant.cfg`)
  - `internal/store/revision.go`: `GrantChain`, `PutRevision`, `PutAmendment`, `PutAmendOutcome`, `MarkClosing`, `ClosingOf` (the grant chain and the close fence `closing.json`)
  - Hub attention keeps (`KeepAttention`): every writer that takes `LockEpicLifecycle` and checks `refuseClosed` (lifecycle `closed` or the close fence `closing.json`) before it appends: `recordAttentionLocked` in `internal/app/attention.go` (`corex epic attention`), `keepGuardDeniedLocked` in `internal/app/guard_attention.go` (`guard_denied`), `keepFencedAttentionInHub` in `internal/app/hubinbox.go` (`lead_stalled`, `lead_turn_error`, `lead_turn_limit`, `epic_stands_still`), and `keepStopThrash` in `internal/app/stopgate.go` (`stop_thrash`). Not modeled: `keepLeadDeparted` in `internal/app/watcher.go` (`lead_departed`) holds only `LockLifecycle` and checks lifecycle `closed` but not the fence, so by its doc comment a departure kept after a close's fence and before its tombstone stays as history; `watchAttention` (`waiting_on_the_human`) keeps through `noteAttentionInHub` with no lock and no closed check (the model's "legacy member waits").
- **Covered lock-order surface**:
  - Every non-test `.go` file under `cmd/` and `internal/`, including all 26 production `fsutil.Flock` / `FlockShared` / `FlockDir` call sites across 23 logical lock domains (plus guards rejecting direct `syscall.Flock` / `unix.Flock` outside `internal/fsutil`, escaped `fsutil.Flock*` function-value aliases across typed and build-tagged files including interpreted and raw imports, unresolved indirect calls returning `func()`, unresolved calls inside returned lock-cleanup closures, and untransferred live locks escaping a function).

Before relying on a pass, check whether covered files changed since the sync commit:

```sh
git diff 06b596ae75cd5337138d8db370ec1479fb71b733 -- \
  internal/store/epic_lifecycle.go \
  internal/store/policy.go \
  internal/app/epic.go \
  internal/app/epic_lifecycle.go \
  internal/app/gateway.go \
  internal/app/handback.go \
  internal/app/close.go \
  internal/app/revive.go \
  internal/app/worktree.go \
  internal/store/epic_slot.go \
  internal/app/amend.go \
  internal/store/revision.go \
  internal/app/attention.go \
  internal/app/guard_attention.go \
  internal/app/stopgate.go \
  internal/app/hubinbox.go
```

The lock-order check covers every production `.go` file, so it needs no file list: rerun it whenever any code under `cmd/` or `internal/` changed, and compare its edge list with the count recorded below.

If any of those files changed, inspect the diff and confirm that `formal/epic-lifecycle/EpicLifecycle.tla` still models every indivisible Go step and crash window faithfully. Move the sync commit forward **only** after confirming the model describes the code at the new commit.

## Properties & Harms (Plain English)

| Property | What it guarantees | Harm if broken |
| --- | --- | --- |
| `MonotonicAndClosedIrreversible` | An Epic moves forward only (`partial_start` → `opened` → `hand_back` → `closed`), and once `closed` it stays `closed` forever. | A late adoption or hand-back reopens a closed Epic, resurrecting tombstoned state or permitting revive on a dead session. |
| `CloseOpImpliesClosedTombstone` | A keyed close `--op-id` is never marked `closed` before `lifecycle.json` is durably `closed`. | `replayClose` returns early as "already closed" while `lifecycle.json` is still open, leaving the Epic un-closed and revivable. |
| `AtMostOneSessionPerOpenOp` | One `epic open --op-id` creates at most one Rex session across crashes, timeouts, closes, and retries. | Retrying an open `--op-id` spawns a duplicate Rex session and duplicate unattended agents running the same goal concurrently. |
| `OpenBindsOnlyItsOwnSession` | A live session an open `--op-id` is bound to (and no close is killing) is one that op created: a retry that lost its record binds by its policy or lifecycle, or by its lead's lease under the handle it reserved, never by a label. The model has no raw kill of an op's own session, so the stranger-on-retry path is covered by `TestOpenEpicOpIDDoesNotBindAStrangerOfItsLabel` and `TestOpenEpicOpIDRefusesToGuessItsSession`; a close may still bind the session it kills to a creating op by PriorSessions and label. | A retry links and reports ready a stranger session with an implementer pane, writing the Epic's grant and link to it. |
| `HandBackSafety` | `NoteHandBack` never panics on a `Seq → Digest` mismatch; each `Seq` keeps its digest forever; each hand-back `--op-id` binds to one `Seq`; replacing `hand-back.json` never drops an unbackfilled report. | A retry crashes the lead's hand-back command with a panic, silently overwrites an earlier report, or binds one `--op-id` to two different reports. |
| `ClosePinHonored` | A close pinned to a hand-back (`--hand-back`, a seq and the digest it had) acts only on that one: while it holds the lifecycle lock, from its start (or replay) through the fence and kill to its tombstone, the published hand-back is the one its pin names (a keyed close's from its op record), and a pinned close op recorded `closed` names the published hand-back. | The lead hands back again after the Hub verified the first report, or after a close died between its op record and its fence, and the Epic closes on a report nobody verified. |
| `CloseReviveMutualExclusion` | Close and Revive never overlap in their lock-protected sections, and Revive never launches agents into a closed or killed session. | Revive types resume commands into a session being killed or already closed, leaking orphan processes or reviving a closed Epic. |
| `ClosedLinksPreserved` | Every Hub/personal link effective when `finishClose` enters its unlink phase is preserved in `lifecycle.json`'s `ClosedLinks`. | After a mid-unlink crash and retry or racing unkeyed close, the closed tombstone loses its grants and `epic list --include-closed` permanently denies archive access. |
| `ClosedHasNoActiveLinks` | Once `lifecycle.json` is `closed`, `links/` holds no active link to that Epic (`linkEpic` and `Env.link` check `EpicLifecycle != EpicClosed` and `Rex.InspectSession` under `LockEpicLifecycle` before `PutLink`). | A late `PutLink` racing with `CloseEpicFor` leaves a surviving live link pointing at a closed tombstone. |
| `SlotOccupancyListed` | While git-slot holds an occupancy an assign of an open op made, the op's acquisition holds that lease (held, kept, or an uncertain release) or is listed (dispatched, uncertain), across kills at every point of the assign-to-receipt gap, successors, and the user's own parks. | A slot the adapter took is owned by nothing and listed nowhere: a worktree, possibly with work, nobody releases or sees. |
| `SlotRulesHold` | A park never frees another occupancy (`fence`); no second assign while one may have run or a slot is held (`double`); a failed open releases only when no session of it is alive (`live`); a close releases only after its tombstone (`early`, with the close side). | A successor's slot is parked under it, an op takes two slots, or a lead's slot is parked while it works. |
| `HandBackFrozenAfterFence` (action property) | Once a close's fence `closing.json` stands, no hand-back step changes `hand-back.json` or the lifecycle's hand-back list: `RecordHandBackWith` checks `refuseHandBackAfterFence` under `LockEpicLifecycle` before it records anything (`internal/app/handback.go:71-78`, `405-411`; the fence is written by `finishClose`, `internal/app/epic_lifecycle.go:693`). | A lead hands back again after the close checked its pin, and the Epic closes on a report nobody verified. |
| `NoAttentionAfterCloseFence` | No fenced attention writer keeps a new Hub attention row once a close fenced or closed the Epic: each takes `LockEpicLifecycle` and checks `refuseClosed` (`internal/app/amend.go`) before it appends (`recordAttentionLocked`, `internal/app/attention.go:122-259`; `keepFencedAttentionInHub`, `internal/app/hubinbox.go:224-252`; `keepGuardDeniedLocked`, `internal/app/guard_attention.go:161-217`; `keepStopThrash`, `internal/app/stopgate.go:489-516`). | The Operator is paged by a closed or closing Epic: a stalled-lead, turn-error, or guard-denied row lands after the close fence and asks for action nobody can take. |
| `AttentionFrozenAfterFence` (action property) | Once the fence stands or the Epic is closed, the count of kept attention rows never changes, whatever step runs next (the same `refuseClosed` checks as above). | As above, by a step the invariant's ghost flag would miss. |
| `GrantChainConsistent` | The grant's head is `r1` plus one revision per approved amendment, each with its own number, built on the base it read: `commitAmend` notarizes `head + 1` only when the head is still the `--base-revision` the control plane passed (`internal/app/amend.go`), and `PutRevision` writes revision `k` once and only after `k - 1` (`internal/store/revision.go`). | Two revisions share a number, or a revision claims a base it was not proposed on: the lead works to a grant whose history does not add up. |
| `OneCommitPerBase` | Two amendments on one base never both commit: under `LockEpicLifecycle` (`amendDirect`, `internal/app/amend.go`), the second sees the moved head and is refused `stale_base`, and `resolveRequests` voids the pending requests the revision does not answer. | Two conflicting amendments both land, and the grant silently carries changes neither approver saw together. |
| `CommittedNeverVoid` | A request the chain approved is never voided or dropped: what became of a request is one decision (`Env.requestDecision`): a recorded outcome stands; otherwise the verified revision after the base it was pinned on (`store.GrantChain.RequestDecision`, which needs the chain to verify through it: an approval revision names its `am-N`, a direct revision answers the one request with its delta, the rest of that base are void; an unverified revision decides nothing). `recordRequest` writes the outcome and the Hub inbox row once each, and the commit (`resolveRequests`), the sweep (`reconcileAmendments`), a close (`voidAmendment`/`VoidPending`), a drop and `amendView` all read that decision; `DropAmendment` refuses `amend_approved` (`internal/app/amend.go`, `internal/app/intervene.go`). The TLC model covers the settle paths but not a Go run that dies between the revision's commit and its settlement; `TestTheRevisionAfterTheBaseDecidesARequest`, `TestTheSweepRecordsWhatTheCrashLeft`, `TestADroppedRequestStaysDroppedAfterAMatchingRevision` and `TestAnUnverifiedRevisionDecidesNoRequest` cover that window. | The Hub inbox says an amendment was void while its revision is the grant's head, so the Operator and the lead disagree on what was approved. |
| `NoCommitAfterCloseBegan` | No revision is notarized once a close fenced the Epic, crash or not: `commitAmend` checks `refuseClosed` under the lock before `PutRevision` (`internal/app/amend.go`), and `finishClose` writes the fence (`MarkClosing`, `internal/app/epic_lifecycle.go`) before it voids, kills, or unlinks. | The grant changes after the close checked it, and the closed Epic's tombstone names a grant its lead never ran under. |
| `ClosedLeavesNothingPending` | Once the Epic is closed, no amendment is left `proposed`: `finishClose` calls `VoidPending` (`internal/app/epic_lifecycle.go:697`, `internal/app/amend.go:1061-1081`) after the fence and before the kill, each pending one voided `epic_closed` or recorded approved. | A closed Epic keeps an amendment waiting for approval forever, and the Hub keeps asking the Operator about a dead Epic. |
| `GrantHeadMonotonic` (action property) | The grant's head never moves back: revisions are only added (`PutRevision` writes each once, `internal/store/revision.go:404-432`), never removed. | A retry or crash rolls the grant back to an earlier revision, and the lead resumes under terms the Operator already replaced. |
| `TestFlockLockOrderAcyclic` | Every production `fsutil.Flock*` call site is classified into a lock domain and all nested `L_outer → L_inner` lock edges form a strict DAG (no self-deadlock and no multi-lock cycle). | Concurrent hooks, watchers, or Epic commands deadlock permanently on non-reentrant POSIX `flock`. |

## Status at Sync Commit `06b596ae75cd5337138d8db370ec1479fb71b733`

The 10 lifecycle invariants (`MonotonicAndClosedIrreversible`, `CloseOpImpliesClosedTombstone`, `AtMostOneSessionPerOpenOp`, `OpenBindsOnlyItsOwnSession`, `HandBackSafety`, `CloseReviveMutualExclusion`, `ClosedLinksPreserved`, `ClosedHasNoActiveLinks`, `NoAttentionAfterCloseFence`, and `ClosePinHonored`), the action properties `HandBackFrozenAfterFence` and `AttentionFrozenAfterFence`, and deadlock freedom pass exhaustively across all six checked-in TLC configurations; `EpicLifecycleGrant.cfg` adds the 5 grant invariants and `GrantHeadMonotonic` (15 invariants in all), and `EpicLifecycleSlots.cfg` adds `SlotOccupancyListed` and `SlotRulesHold` (12). A mutant that drops `PinMatches` at the new keyed close violates `ClosePinHonored` in all six configurations, one that drops it at the replay violates it in `EpicLifecycle.cfg` and `EpicLifecycleHandBackSeq3.cfg`, and one that drops it at `closedAlready` violates it in `EpicLifecycle.cfg`, `EpicLifecycleMultiOpen.cfg`, and `EpicLifecycleGrant.cfg`. `SlotOccupancyListed` and `SlotRulesHold` pass on `EpicLifecycleSlots.cfg` (mutations that let a keyed open assign again after a dispatch, park without the lease fence, skip the dispatch record, let a refusal change a slot, or release at close before the tombstone each violate one). Mutants that drop `~closingFence` from `KeepAttention` and the hand-back op-id refusal from `HandBackListInLifecycle` violate `NoAttentionAfterCloseFence` and `HandBackSafety` in `EpicLifecycle.cfg`. `TestFlockLockOrderAcyclic` passes with 0 cycles across 26 flock sites (23 domains, 53 edges; the 26th, `hubInboxStore`, takes the leaf `hub_inbox` and adds no edge); the 53rd, `notify -> hub_inbox` (`createRingStore` holding `notifications.lock` reads the Hub inbox, whose `indexHubInbox` try-locks `inbox.lock` without waiting), came with the Hub ring store (`8dfa183`), and a scratch acquisition of `notifications.lock` inside `AppendHubInbox` closes the cycle `hub_inbox -> notify -> hub_inbox`, which the test reports.

Finding 1 (`AtMostOneSessionPerOpenOp`), Finding 2 (`ClosedLinksPreserved`), and the concurrent `PutLink`/`CloseEpicFor` race were all resolved in `6fd93284d3c8cb9ad16b073f4aa72487fea4eaea` and guarded by `-race` Go regression tests in `internal/app/epic_lifecycle_findings_test.go` and `internal/store/policy_test.go`. See `formal/epic-lifecycle/FINDINGS.md` for full resolution records and state counts.

## How to Run

### 1. Run the Epic lifecycle TLA+ model check suite

```sh
./formal/epic-lifecycle/check.sh
```

With no arguments, `check.sh` runs all six checked-in configurations in sequence and exits 0 only when every configuration completes with zero errors. Every configuration checks `ClosePinHonored`, with each close carrying a pin (none, or a `<<Seq, Digest>>` of the bounds):

- `formal/epic-lifecycle/EpicLifecycle.cfg`: the 10 lifecycle invariants + deadlock over Open + `--op-id` (`SessionPolicy.OpenOpID`, separate `PutEpicOp`/`PutEpicLifecycle` writes, crash windows, `recordedSessionForOpenOp`, `creatingOpenForClose`/`bindCreatingOpen`), HandBack (`MaxSeq = 2`, 2 digests, absent-lifecycle first report, backfill & crash recovery), Revive, manual & open linking, and Close (`--op-id` + unkeyed, pre-unlink `lifecycle.json` materialization, `replayClose` link merge) (`172,678` distinct states, ~2s).
- `formal/epic-lifecycle/EpicLifecycleMultiOpen.cfg`: the 10 lifecycle invariants + deadlock on 2 competing open `--op-id`s + unrelated stranger Rex sessions (`AllowStranger = TRUE`), unkeyed close, and manual links (`12,612,093` distinct states, ~1m; `check.sh` sets `-XX:MaxDirectMemorySize=2g` so this count reproduces, see its comment).
- `formal/epic-lifecycle/EpicLifecycleHandBackSeq3.cfg`: the 10 lifecycle invariants + deadlock on deeper hand-back numbering (`MaxSeq = 3`, 2 hand-back op-ids, 2 digests, single session, keyed close; `249,789` distinct states, ~2s).
- `formal/epic-lifecycle/EpicLifecycleChart.cfg`: compact `1,529`-state single-session model checking the 10 lifecycle invariants + deadlock. It is the smallest config, but still above `/statechart`'s 500-state chart budget: on a pass `/statechart` lists the rules that hold and writes no `chart.mmd`, and on a break it draws the bug path.
- `formal/epic-lifecycle/EpicLifecycleSlots.cfg`: `ModelSlots = TRUE`, the Epic's git-slot slot (`MaxLeases = 3`): the 10 lifecycle invariants + `SlotOccupancyListed` + `SlotRulesHold` + deadlock, one open op, 2 sessions, strangers, keyed close with the slot's fenced release after the tombstone, successor assigns and user parks (`6,154,468` distinct states, ~1m). The other configs set `ModelSlots = FALSE`.
- `formal/epic-lifecycle/EpicLifecycleGrant.cfg`: the grant chain (`Amends = {a1, a2}`, `MaxRev = 3`): the 10 lifecycle invariants + the 5 grant invariants + `GrantHeadMonotonic` + deadlock, one session, keyed and unkeyed closes with crashes, approve with a crash after its commit (`467,569` distinct states, ~3s). The other configs set `Amends = {}`.

To run one specific config, pass its path as an argument (for example `./formal/epic-lifecycle/check.sh formal/epic-lifecycle/EpicLifecycle.cfg`).

Read every TLC result with `/statechart`. When an invariant breaks, `/statechart` reports its shortest bug path in plain words (using `formal/epic-lifecycle/EpicLifecycle.view.mjs`). When all invariants pass within its state budget, `/statechart` draws the Mermaid statechart showing how the Epic moves between states. Its command is `statechart formal/epic-lifecycle/EpicLifecycle.tla --config <cfg> --view formal/epic-lifecycle/EpicLifecycle.view.mjs --out <new empty scratch dir>` (copy the three files to scratch first to keep its output out of the checkout); every checked-in config is above the 500-state budget, so a pass yields `report.md` with the rules that hold and no chart.

### 2. Run the static flock lock-order DAG test

```sh
go test -race -v ./internal/app -run TestFlockLockOrderAcyclic
```

This scans all production `.go` packages under `cmd/` and `internal/`, asserts every `fsutil.Flock*` call site is registered in `knownFlockSites` in `internal/app/lock_order_test.go`, verifies zero direct `syscall.Flock` / `unix.Flock` bypasses, rejects escaped `fsutil.Flock*` function-value references (in both typed packages and build-tagged disk files with interpreted or raw string imports), unresolved indirect `func()`-returning lock calls, unresolved calls inside returned lock-cleanup closures, and untransferred live locks, extracts all interprocedural `L_outer → L_inner` edges (including return-expression lock acquisitions under live locks, interface/local-alias/returned-closure lock returners with lexically captured callbacks, separate callee acquisition effects vs. caller unlock ownership, lock-free and lock-holding callbacks, loops, and registration-time `defer` capture across mixed target sets and conditional inline closures), asserts strict DAG acyclicity, and runs 53 synthetic negative-control and precision cases across 10 subtest groups.

## Scope, Bounds, and Out of Scope

### Verified in scope

- **TLA+ model (`EpicLifecycle.tla`)**:
  - Crash points between every durable write and Rex RPC across `OpenEpicFor`, `RecordHandBackWith`, `ReviveEpic`, `linkEpic`/`Env.link`, and `CloseEpicFor`/`finishClose`.
  - Exact `LockEpicLifecycle` (`epic-lifecycle.lock`) mutual exclusion and automatic OS release on process crash.
  - Bounds: 1–2 open ops, 1 close op + unkeyed close, each close pinned to no hand-back or to any `<<Seq, Digest>>` in the bounds, 1–2 hand-back ops, 1–2 Rex sessions, 1–2 distinct hand-back digests, `MaxSeq` up to 2–3, 1–2 Hub links, optional stranger Rex sessions.
- **Static lock-order checker (`TestFlockLockOrderAcyclic`)**:
  - Whole-repository static call graph over all non-test packages in `cmd/` and `internal/`, including `app.Queue` / `app.Terminal` interface resolution, callback closure propagation, loop `defer` self-deadlock detection, and path-sensitive conditional lock/unlock tracking.

### Out of scope

- **TLA+ model**:
  - External deletion of an unpolicied `EpicCreating` session by a raw `rex session kill` (outside adapter commands) when neither `policy.json` nor `lifecycle.json` exists; Rex's `session.create` has no server-side idempotency token, so that external-deletion case is unobservable in principle.
  - Per-pane `PendingRevive` launcher script races inside `launchRevived` (modeled at the `LockEpicLifecycle` mutual-exclusion boundary).
  - Request hash collisions (`sha256`), filesystem corruption/non-atomic `WriteAtomic`, and Hub inbox delivery internals (covered by `verify-hub-inbox`).
- **Static lock-order checker**:
  - Dynamic reflection or function pointers stored inside map/slice fields at runtime (none exist for locks in this repo).
  - External subprocess locks taken inside the `amq` or `rex` binaries themselves.
  - Per-key partial order within one lock domain (the test enforces the stronger rule that no domain `L` may nest `L → L` at all).

## Telling a Real Bug from a Modeling Error

1. Read the counterexample with `/statechart` to obtain the shortest sequence of steps in the repo's terms.
2. Replay that exact sequence step-by-step against the real Go code (`internal/app` / `internal/store`) in a targeted test or probe.
3. **If the real Go code reproduces the violation**: it is a real product bug. Keep the failing invariant intact, fix the production Go code (or document it in `FINDINGS.md` if read-only), and add a permanent Go regression test.
4. **If the real Go code forbids a step the model allowed**: the model is missing a guard or lock from the Go code. Tighten the model action to match the exact Go `file:line`, never by weakening the invariant.

## Updating the Verification After an Intended Change

- **When production Epic lifecycle code changes**: update the matching actions/invariants in `formal/epic-lifecycle/EpicLifecycle.tla`, verify with `./formal/epic-lifecycle/check.sh` and `/statechart`, prove the check can still fail on a scratch break of the guarded rule, and then update the sync commit SHA above.
- **When a new `fsutil.Flock*` call site is added or removed**: add or remove its canonical function key and lock domain in `knownFlockSites` in `internal/app/lock_order_test.go`, then run `go test -race -v ./internal/app -run TestFlockLockOrderAcyclic`. Never add an allowlist or skip to silence a detected cycle; fix the lock acquisition order in production code.
