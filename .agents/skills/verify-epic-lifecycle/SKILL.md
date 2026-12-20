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

- **Sync commit**: `2b18241b256ab7dc93ee0d89be972456210f99c6`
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
- **Covered lock-order surface**:
  - Every non-test `.go` file under `cmd/` and `internal/`, including all 25 production `fsutil.Flock` / `FlockShared` / `FlockDir` call sites across 23 logical lock domains (plus guards rejecting direct `syscall.Flock` / `unix.Flock` outside `internal/fsutil`, escaped `fsutil.Flock*` function-value aliases across typed and build-tagged files including interpreted and raw imports, unresolved indirect calls returning `func()`, unresolved calls inside returned lock-cleanup closures, and untransferred live locks escaping a function).

Before relying on a pass, check whether covered files changed since the sync commit:

```sh
git diff 2b18241b256ab7dc93ee0d89be972456210f99c6 -- \
  internal/store/epic_lifecycle.go \
  internal/store/policy.go \
  internal/app/epic.go \
  internal/app/epic_lifecycle.go \
  internal/app/gateway.go \
  internal/app/handback.go \
  internal/app/close.go \
  internal/app/revive.go \
  internal/app/worktree.go \
  internal/store/epic_slot.go
```

If any of those files changed, inspect the diff and confirm that `formal/epic-lifecycle/EpicLifecycle.tla` still models every indivisible Go step and crash window faithfully. Move the sync commit forward **only** after confirming the model describes the code at the new commit.

## Properties & Harms (Plain English)

| Property | What it guarantees | Harm if broken |
| --- | --- | --- |
| `MonotonicAndClosedIrreversible` | An Epic moves forward only (`partial_start` → `opened` → `hand_back` → `closed`), and once `closed` it stays `closed` forever. | A late adoption or hand-back reopens a closed Epic, resurrecting tombstoned state or permitting revive on a dead session. |
| `CloseOpImpliesClosedTombstone` | A keyed close `--op-id` is never marked `closed` before `lifecycle.json` is durably `closed`. | `replayClose` returns early as "already closed" while `lifecycle.json` is still open, leaving the Epic un-closed and revivable. |
| `AtMostOneSessionPerOpenOp` | One `epic open --op-id` creates at most one Rex session across crashes, timeouts, closes, and retries. | Retrying an open `--op-id` spawns a duplicate Rex session and duplicate unattended agents running the same goal concurrently. |
| `OpenBindsOnlyItsOwnSession` | A live session an open `--op-id` is bound to (and no close is killing) is one that op created: a retry that lost its record binds by its policy or lifecycle, or by its lead's lease under the handle it reserved, never by a label. The model has no raw kill of an op's own session, so the stranger-on-retry path is covered by `TestOpenEpicOpIDDoesNotBindAStrangerOfItsLabel` and `TestOpenEpicOpIDRefusesToGuessItsSession`; a close may still bind the session it kills to a creating op by PriorSessions and label. | A retry links and reports ready a stranger session with an implementer pane, writing the Epic's grant and link to it. |
| `HandBackSafety` | `NoteHandBack` never panics on a `Seq → Digest` mismatch; each `Seq` keeps its digest forever; each hand-back `--op-id` binds to one `Seq`; replacing `hand-back.json` never drops an unbackfilled report. | A retry crashes the lead's hand-back command with a panic, silently overwrites an earlier report, or binds one `--op-id` to two different reports. |
| `ClosePinHonored` | A close pinned to a hand-back (`--expected-seq`, `--expected-digest`) acts only on that one: while it holds the lifecycle lock, from its start (or replay) through the fence and kill to its tombstone, the published hand-back is the one its pin names (a keyed close's from its op record), and a pinned close op recorded `closed` names the published hand-back. | The lead hands back again after the Hub verified the first report, or after a close died between its op record and its fence, and the Epic closes on a report nobody verified. |
| `CloseReviveMutualExclusion` | Close and Revive never overlap in their lock-protected sections, and Revive never launches agents into a closed or killed session. | Revive types resume commands into a session being killed or already closed, leaking orphan processes or reviving a closed Epic. |
| `ClosedLinksPreserved` | Every Hub/personal link effective when `finishClose` enters its unlink phase is preserved in `lifecycle.json`'s `ClosedLinks`. | After a mid-unlink crash and retry or racing unkeyed close, the closed tombstone loses its grants and `epic list --include-closed` permanently denies archive access. |
| `ClosedHasNoActiveLinks` | Once `lifecycle.json` is `closed`, `links/` holds no active link to that Epic (`linkEpic` and `Env.link` check `EpicLifecycle != EpicClosed` and `Rex.InspectSession` under `LockEpicLifecycle` before `PutLink`). | A late `PutLink` racing with `CloseEpicFor` leaves a surviving live link pointing at a closed tombstone. |
| `SlotOccupancyListed` | While git-slot holds an occupancy an assign of an open op made, the op's acquisition holds that lease (held, kept, or an uncertain release) or is listed (dispatched, uncertain), across kills at every point of the assign-to-receipt gap, successors, and the user's own parks. | A slot the adapter took is owned by nothing and listed nowhere: a worktree, possibly with work, nobody releases or sees. |
| `SlotRulesHold` | A park never frees another occupancy (`fence`); no second assign while one may have run or a slot is held (`double`); a failed open releases only when no session of it is alive (`live`); a close releases only after its tombstone (`early`, with the close side). | A successor's slot is parked under it, an op takes two slots, or a lead's slot is parked while it works. |
| `TestFlockLockOrderAcyclic` | Every production `fsutil.Flock*` call site is classified into a lock domain and all nested `L_outer → L_inner` lock edges form a strict DAG (no self-deadlock and no multi-lock cycle). | Concurrent hooks, watchers, or Epic commands deadlock permanently on non-reentrant POSIX `flock`. |

## Status at Sync Commit `2b18241b256ab7dc93ee0d89be972456210f99c6`

The 10 lifecycle invariants (`MonotonicAndClosedIrreversible`, `CloseOpImpliesClosedTombstone`, `AtMostOneSessionPerOpenOp`, `OpenBindsOnlyItsOwnSession`, `HandBackSafety`, `CloseReviveMutualExclusion`, `ClosedLinksPreserved`, `ClosedHasNoActiveLinks`, `NoAttentionAfterCloseFence`, and `ClosePinHonored`), the action properties `HandBackFrozenAfterFence` and `AttentionFrozenAfterFence`, and deadlock freedom pass exhaustively across all six checked-in TLC configurations; `EpicLifecycleGrant.cfg` adds the 5 grant invariants and `GrantHeadMonotonic` (15 invariants in all), and `EpicLifecycleSlots.cfg` adds `SlotOccupancyListed` and `SlotRulesHold` (12). A mutant that drops `PinMatches` at the new keyed close violates `ClosePinHonored` in all six configurations, one that drops it at the replay violates it in `EpicLifecycle.cfg` and `EpicLifecycleHandBackSeq3.cfg`, and one that drops it at `closedAlready` violates it in `EpicLifecycle.cfg`, `EpicLifecycleMultiOpen.cfg`, and `EpicLifecycleGrant.cfg`. `SlotOccupancyListed` and `SlotRulesHold` pass on `EpicLifecycleSlots.cfg` (mutations that let a keyed open assign again after a dispatch, park without the lease fence, skip the dispatch record, let a refusal change a slot, or release at close before the tombstone each violate one), and `TestFlockLockOrderAcyclic` passes with 0 cycles across 25 flock sites (23 domains, 52 edges).

Finding 1 (`AtMostOneSessionPerOpenOp`), Finding 2 (`ClosedLinksPreserved`), and the concurrent `PutLink`/`CloseEpicFor` race were all resolved in `6fd93284d3c8cb9ad16b073f4aa72487fea4eaea` and guarded by `-race` Go regression tests in `internal/app/epic_lifecycle_findings_test.go` and `internal/store/policy_test.go`. See `formal/epic-lifecycle/FINDINGS.md` for full resolution records and state counts.

## How to Run

### 1. Run the Epic lifecycle TLA+ model check suite

```sh
./formal/epic-lifecycle/check.sh
```

With no arguments, `check.sh` runs all six checked-in configurations in sequence and exits 0 only when every configuration completes with zero errors. Every configuration checks `ClosePinHonored`, with each close carrying a pin (none, or a `<<Seq, Digest>>` of the bounds):

- `formal/epic-lifecycle/EpicLifecycle.cfg`: the 10 lifecycle invariants + deadlock over Open + `--op-id` (`SessionPolicy.OpenOpID`, separate `PutEpicOp`/`PutEpicLifecycle` writes, crash windows, `recordedSessionForOpenOp`, `creatingOpenForClose`/`bindCreatingOpen`), HandBack (`MaxSeq = 2`, 2 digests, absent-lifecycle first report, backfill & crash recovery), Revive, manual & open linking, and Close (`--op-id` + unkeyed, pre-unlink `lifecycle.json` materialization, `replayClose` link merge) (`172,678` distinct states, ~2s).
- `formal/epic-lifecycle/EpicLifecycleMultiOpen.cfg`: the 10 lifecycle invariants + deadlock on 2 competing open `--op-id`s + unrelated stranger Rex sessions (`AllowStranger = TRUE`), unkeyed close, and manual links (`12,733,460` distinct states, ~1m).
- `formal/epic-lifecycle/EpicLifecycleHandBackSeq3.cfg`: the 10 lifecycle invariants + deadlock on deeper hand-back numbering (`MaxSeq = 3`, 2 hand-back op-ids, 2 digests, single session, keyed close; `249,789` distinct states, ~2s).
- `formal/epic-lifecycle/EpicLifecycleChart.cfg`: compact `1,529`-state single-session model checking the 10 lifecycle invariants + deadlock, sized for drawing the full lifecycle statechart.
- `formal/epic-lifecycle/EpicLifecycleSlots.cfg`: `ModelSlots = TRUE`, the Epic's git-slot slot (`MaxLeases = 3`): the 10 lifecycle invariants + `SlotOccupancyListed` + `SlotRulesHold` + deadlock, one open op, 2 sessions, strangers, keyed close with the slot's fenced release after the tombstone, successor assigns and user parks (`6,154,468` distinct states, ~1m). The other configs set `ModelSlots = FALSE`.
- `formal/epic-lifecycle/EpicLifecycleGrant.cfg`: the grant chain (`Amends = {a1, a2}`, `MaxRev = 3`): the 10 lifecycle invariants + the 5 grant invariants + `GrantHeadMonotonic` + deadlock, one session, keyed and unkeyed closes with crashes, approve with a crash after its commit (`467,569` distinct states, ~3s). The other configs set `Amends = {}`.

To run one specific config, pass its path as an argument (for example `./formal/epic-lifecycle/check.sh formal/epic-lifecycle/EpicLifecycle.cfg`).

Read every TLC result with `/statechart`. When an invariant breaks, `/statechart` reports its shortest bug path in plain words (using `formal/epic-lifecycle/EpicLifecycle.view.mjs`). When all invariants pass within its state budget, `/statechart` draws the Mermaid statechart showing how the Epic moves between states.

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
