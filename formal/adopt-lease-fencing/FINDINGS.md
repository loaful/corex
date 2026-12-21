# Findings: Adopt, Lease, and Quarantine Fencing

Note: the narrator and its `OpControl` were retired after this finding. The
model now names the same fence through the Operator's `OpOperatorRelay` to the
Epic's lead (`OperatorRelay`, role `"lead"`); the race and its fix below are
unchanged.

Sync commit verified: `6fd93284d3c8cb9ad16b073f4aa72487fea4eaea` (`fix/s4-epic-lifecycle-and-link`, unchanged on quarantine/adopt/summon surface since `76cbc796f08ddbdc1bdcfd7b1229a27e3a91f2ec`).

## Finding 1: `quarantineFenced` re-judges with a stale pre-lock `reader` endpoint after an in-place role, lead, or Hub transition

- **Severity**: High (irreversible silent message loss via wrongful quarantine)
- **Model / Invariant violated**: `formal/adopt-lease-fencing/QuarantineFencing.tla` — `NoWrongfulQuarantine`
- **Status**: **Resolved** as of `76cbc796f08ddbdc1bdcfd7b1229a27e3a91f2ec`. Originally discovered by TLC (5-step shortest counterexample) and confirmed via live Go replay at `f7382c1505acc9a7f3ee5de73959371fe91d3a10`.

### Affected code (at `f7382c1505acc9a7f3ee5de73959371fe91d3a10`)

- `internal/app/gateway.go:154-202` (`quarantineFenced`):
  - Line 156 computed `reader, err := e.gatewayEndpoint(rec)` from the caller's pre-lock `rec` snapshot.
  - Line 169 read the fresh record `now, ok, err := e.agentOf(rec.Handle)` under `LockLifecycle`.
  - Line 173 checked `placedAsRead(now, rec)` (`internal/app/gateway.go:207-212` -> `samePlacement` at `internal/app/adopt.go:88-90`). `samePlacement` compares `Handle`, `Epoch`, `Server`, `BlockID`, `Incarnation`, `Session()`, `Place`, and `Fence`, but intentionally does **not** check `Role`, `Lead`, or `Hub` (3-phase `Adopt` uses `samePlacement` for lease/block/fence continuity).
  - Line 182 called `again, now, err := e.judge(reader, hdr, links)` using the stale pre-lock `reader` instead of `e.gatewayEndpoint(now)` (shadowing the freshly read `now` variable with the sender endpoint). This contradicted `quarantineFenced`'s own contract at lines 152-153 ("after a readable message is judged again there by the endpoints and links as they are then: one they allow is kept, its reason dropped").
- Callers that pass a pre-lock `rec` snapshot into `e.admit(ctx, rec)`:
  - `internal/app/inject.go:64,116` (`injectLeased` -> `inject` -> `admit`, across Rex RPCs without `LockLifecycle`)
  - `internal/app/managed.go:33,483,540,708,826` (`ManagedMail` -> `readable`/`drain`/etc. -> `admit`, without `LockLifecycle`)
  - `internal/app/adopt.go:594,601` (`admitHeld` holds `LockHandle`, not `LockLifecycle`; `takeRole` in `internal/app/join.go:131` holds `LockLifecycle`, not `LockHandle`)
- Writers that mutate `Role`, `Lead`, or `Hub` under `LockLifecycle` without changing `Epoch`, `Incarnation`, `Place`, `Fence`, or `Sessions`:
  - `internal/app/adopt.go:339-341,400,440-443` (`commitAdoption` taking a role from a launcher label or `AutoPersonal` on the same process/block/session; `internal/store/identity.go:373-374` preserves `Epoch`)
  - `internal/app/join.go:167-180` (`takeRole` changing `Identity.Role`, `SessionCrew`, or `ensureHubPolicy` under `LockLifecycle`)

### Harm (prior to fix)

An allowed message was moved permanently out of `inbox/new` into `quarantine/<handle>/` with no drained receipt and no retry:

1. An Epic narrator's `OpControl` directive (`--control`) to an agent that just took `orchestrator` (or `pair` lead) was permanently quarantined as `narrator_never_mails_workers`.
2. Verified mail from a same-Hub personal peer or a linked Epic narrator to an agent that just took `personal` (`AutoPersonal` or `agent join --role personal`) was permanently quarantined as `personal_reaches_only_a_linked_narrator` or `cross_epic`.

### Original shortest TLC counterexample (`QuarantineFencing.tla` at `f7382c1505acc9a7f3ee5de73959371fe91d3a10`, 5 steps)

0. **Initial**: Reader is live in `epicA` (`epoch=1`, `fenceGen=0`, `role="none"`), inbox empty.
1. **`GateReadSnapshot`** (`inject.go:64` / `managed.go:33`): Arrival gate caller snapshots `rec` with `snapRole="none"`.
2. **`CommitRoleChange`** (`adopt.go:339-341,440-443` or `join.go:178-179`): Under `LockLifecycle`, reader becomes `role="orchestrator"` while `epoch=1`, `sess="epicA"`, `fenceGen=0` stay unchanged.
3. **`NarratorPostControl`** (`gateway.go:299`): Narrator in `epicA` sends `OpControl` (`Check: true`); `CanExchange` allows it against live `role="orchestrator"`, and the message lands in `inbox`.
4. **`GateJudgeAndPrepare`** (`gateway.go:95-133,156-163`): `admit` sees the message in `inbox`, computes `reader := gatewayEndpoint(staleRec)` (`role="none"`), denies it as `narrator_never_mails_workers`, and writes the prepared quarantine reason `.json`.
5. **`GateCommitQuarantine`** (`gateway.go:164-201` prior to fix): Under `LockLifecycle`, `quarantineFenced` read fresh `now` (`role="orchestrator"`), found `placedAsRead(now, rec) == true`, re-judged with the stale pre-lock `reader` (`role="none"`), and called `MoveToQuarantine`, permanently quarantining an allowed `OpControl` message.

### Resolution (`76cbc796f08ddbdc1bdcfd7b1229a27e3a91f2ec`)

- **Product fix (`internal/app/gateway.go:177-205`)**: Under `LockLifecycle`, after confirming `placedAsRead(now, rec)`, `quarantineFenced` now recomputes `liveReader, err := e.gatewayEndpoint(now)` (capturing live `Role`, `Lead`, and `Hub` without introducing any new locks) and re-judges readable mail with `e.judge(liveReader, hdr, links)`. If `again.Allow`, it drops the prepared `.json` reason file and keeps the message in the inbox. If the message remains denied (readable or `ReasonUnreadableHeader`) and any of `q.To`, `q.Decision`, or `q.From` changed, it rewrites the prepared quarantine reason with the live values before calling `MoveToQuarantine`. `samePlacement` (`internal/app/adopt.go:88`) remains focused on lease/block/fence placement so 3-phase `Adopt` and `AdoptLease.tla` stay unchanged.
- **Go regression tests (`internal/app/quarantine_fencing_test.go`)**: Added 6 race-enabled regression tests (7 cases) covering `Adopt` role transition, `Join` orchestrator role transition, `Join` personal/Hub transition, `Join` pair-crew `Lead` transition (role unchanged), still-denied readable and unreadable-header reason updates (`q.To` and `q.Decision`), and a concurrent `Adopt` race firing inside `quarantineFenced` before `LockLifecycle`. All failed RED before `76cbc796f08ddbdc1bdcfd7b1229a27e3a91f2ec` and pass GREEN with `go test -race`.
- **Formal model verification**: Updated `QuarantineFencing.tla` (`GateCommitQuarantine`) to re-evaluate `AllowedFor(sess, fenceGen, role)` under `LockLifecycle` matching `internal/app/gateway.go:177-205`. `./formal/adopt-lease-fencing/check.sh` now passes all three TLC models with zero errors (`AdoptLease`: 321,730 distinct states; `QuarantineFencing`: 260 distinct states across all 4 invariants; `LeadSingleSeat`: 302 distinct states), and `TestCanExchangeExhaustive` passes all 16,727,040 evaluations.

## Finding 2: `finishAdoption` marks a lease adopted while Rex shows its block in another session

- **Severity**: Low (the record names the old session until `followMoves` records the move)
- **Model / Invariant violated**: `formal/adopt-lease-fencing/AdoptLease.tla`, `MovedAdoptionNeverFinishesStale` (stated over Rex's truth, `blockSess`), with `AdoptLeaseMovedFinish.cfg` (`ReplayStaleFinish = TRUE`)
- **Status**: **Open**, found at sync commit `06b596ae75cd5337138d8db370ec1479fb71b733`. This is an expected-failing replay and stays out of `check.sh`'s default suite. The default suite checks the part the code keeps under a new name, `RecordedMoveNeverFinishesStale`: a move that was *recorded* since the Commit makes the adoption retry.
- **Introduced**: the code has always behaved this way. Since `ec95262` (three-phase Adopt, 2026-11-23), `finishAdoption` has compared the record and never asked Rex. Before that, adoption read Rex once and then finished, which left the same gap. The models up to `7c36321` hid the gap: their `MoveBlockSession` step moved Rex's block and its record together in one step. So the earlier green `MovedAdoptionNeverFinishesStale` passed on a stale description of the code; it was not a property of the code.

### Counterexample (8 states, in the code's words)

1. A SessionStart hook runs `Adopt` for block `b1`. `probeAdoption` (`internal/app/adopt.go:193`) reads Rex and finds `b1` in session `s1`.
2. `commitAdoption` (`internal/app/adopt.go:378`), under `LockLifecycle`, writes the identity and the lease with `Place{SessionID: s1}`, `Adopting: true`.
3. `reconcileAdoption` (`internal/app/adopt.go:663`) labels the pane (`labelPane`, `:742`).
4. The user runs `rex window move --to s2`. Rex now shows `b1` in `s2`. No collector has run yet: `followMoves` runs only from a session's watcher (`internal/app/watcher.go:421-431` -> `CollectSession`, `internal/app/discovery.go:128-129`).
5. `admitHeld` (`:776`) and `finishAdoption` (`:800-819`) each call `stillCommitted` (`:761-768`), which compares the record with `samePlacement` (`:95-100`). The record still says `s1`, so both pass. `FinishAdoption` clears `Adopting`, and `Adopt` returns `out.Session = s1` (`:711`).

### Harm

The hook reports the adoption done, in session `s1`, which the window has left. Until a watcher's `followMoves` records the move, departure notices and session-scoped mail for the agent go to `s1`.

### Fix space (not decided here)

Re-reading Rex in `finishAdoption` would narrow the gap but cannot close it: a window move is outside every corex lock, so it can land just after any read. The other option is to retract the promise to what the default suite checks, the recorded placement plus `followMoves` convergence, and delete this replay. That choice belongs to the code owner.

### Replay

- `./formal/adopt-lease-fencing/check.sh formal/adopt-lease-fencing/AdoptLeaseMovedFinish.cfg` exits 1 (TLC exit 12): `Invariant MovedAdoptionNeverFinishesStale is violated`, 1,120 distinct states.
- Trace: `StartAdopt`, `ProbeAdoption`, `CommitAdoption`, `ReconcileLabelStart`, `ReconcileLabelDone`, `OperatorMovesWindow`, `ReconcileFinishAdoption`.

## Finding 3: `followMoves`' in-layout branch can write a moved lease back to the session its window left

- **Severity**: Low (it heals at the next collection that sees the block outside `s1`'s layout)
- **Model / Invariant violated**: `formal/adopt-lease-fencing/AdoptLease.tla`, `LayoutWriteNeverRevertsMove`, with `AdoptLeaseStaleLayout.cfg` (`ReplayStaleLayout = TRUE`, which enables `FollowLayoutRead`/`FollowLayoutCommit`)
- **Status**: **Open**, found at sync commit `06b596ae75cd5337138d8db370ec1479fb71b733`. This is an expected-failing replay and stays out of `check.sh`'s default suite. In the default suite, `FollowMovesInLayout` reads Rex under the lock, as a collector with a fresh layout does.
- **Introduced**: `57ade83` (2026-11-01). That commit's `followMoves` already took the session layout its caller loaded before `LockLifecycle`, and wrote from it with no fence. This predates `f50fa2ed`. `5b3d78c` fenced only the new moved-out branch (`samePlacement`, `internal/app/discovery.go:188`) and left the in-layout branch as it was.

### Ordering (in the code's words)

1. The watcher for `s1` loads `s1`'s layout (`internal/app/watcher.go:421`, `loadSession`, `internal/app/discovery.go:61-71`), which lists `b1`. It then pauses before `CollectSession` (`:429`).
2. The user runs `rex window move --to s2` for `b1`'s window.
3. The watcher for `s2` collects with a fresh layout. Its in-layout branch (`internal/app/discovery.go:191-197`) records `b1`'s lease in `s2` (`Store.Moved`, `internal/store/identity.go:487-502`, which bumps `Fence`).
4. The `s1` collector resumes. Under `LockLifecycle` it reads the current lease (`internal/app/discovery.go:172-180`). It takes the target session and window from its pre-move layout (`:186`, `:192-202`) with no `samePlacement` check. `Store.Moved` writes the fence and the lease back to `s1`.

### Harm

The record again names `s1`, a session Rex no longer shows the block in, and the fence generation moves twice. Departure notices and session-scoped mail go to `s1`, and an adoption in flight retries, until the next collection of `s1` (its moved-out branch) or of `s2` records `s2` again.

### Replay

- `./formal/adopt-lease-fencing/check.sh formal/adopt-lease-fencing/AdoptLeaseStaleLayout.cfg` exits 1 (TLC exit 12): `Invariant LayoutWriteNeverRevertsMove is violated`, 2,249 distinct states.
- Trace: `StartAdopt`, `ProbeAdoption`, `CommitAdoption`, `FollowLayoutRead` (`s1`), `OperatorMovesWindow`, `FollowMovesInLayout`, `FollowLayoutCommit`.
