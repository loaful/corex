---
name: verify-adopt-lease
description: >
  Formally verify corex Identity/Lease invariants (I1-I4), 3-phase
  Adopt (Probe/Commit/Reconcile), arrival-gate Quarantine Fencing, read-only
  Lead single-seat summon fencing, and exhaustive core.CanExchange gateway
  policy rules. Use before or after changing internal/store/identity.go,
  internal/app/adopt.go, internal/app/incumbent.go, internal/app/lifecycle.go,
  internal/app/join.go, internal/app/gateway.go, internal/app/summon.go,
  internal/app/lead.go, or internal/core/gateway.go.
---

# Verify Adopt, Lease, Quarantine Fencing, and Gateway Policy

Run this skill whenever a change touches agent identity or lease persistence,
3-phase adoption, role transitions (`join`), arrival-gate quarantine fencing,
read-only lead single-seat summoning, or `core.CanExchange` gateway rules. It
pairs three fast TLC model checks in `formal/adopt-lease-fencing/` with an
exhaustive finite-domain Go test against the real `core.CanExchange`
implementation.

## Coverage and sync commit

- **Sync commit**: `f50fa2ed428eecf251419fe2f0f6faead47860fc`
- **Check drift since last sync**:
  ```bash
  git diff f50fa2ed428eecf251419fe2f0f6faead47860fc..HEAD -- \
    internal/store/identity.go \
    internal/store/gateway.go \
    internal/store/store.go \
    internal/app/adopt.go \
    internal/app/incumbent.go \
    internal/app/lifecycle.go \
    internal/app/discovery.go \
    internal/app/join.go \
    internal/app/gateway.go \
    internal/app/summon.go \
    internal/app/lead.go \
    internal/core/gateway.go \
    internal/core/hub.go \
    internal/core/summon.go
  ```

| Verification target | Artifact | Covered Go files and functions |
|---|---|---|
| Identity/Lease (I1-I4) and 3-phase Adopt | `formal/adopt-lease-fencing/AdoptLease.tla` | `internal/store/identity.go` (`PutIdentity`, `AcquireLease`, `FinishAdoption`, `ReleaseLease`, `Moved`, `ForgetIdentity`, `Fence.moved`); `internal/app/adopt.go` (`Adopt`, `samePlacement`, `sameGhost`, `liveIn`, `probeAdoption`, `commitAdoption`, `admitWithGhostReap`, `ghostReason`, `reconcileAdoption`, `labelPane`, `stillCommitted`, `admitHeld`, `finishAdoption`); `internal/app/incumbent.go` (`resolveIdentity`, `heldElsewhere`, `holderGone`); `internal/app/lifecycle.go` (`releaseBound`, `sameBinding`, `sameLease`); `internal/app/discovery.go` (`followMoves`) |
| Arrival-gate Quarantine Fencing | `formal/adopt-lease-fencing/QuarantineFencing.tla` | `internal/app/gateway.go` (`gatewayEndpoint`, `judge`, `lookupProvenance`, `contentDigestAt`, `admitMailWithHeld`, `quarantineFenced`, `placedAsRead`, `post`, `pendingContentDigestForPost`, `sentHeaderWithToken`); `internal/app/adopt.go` (`samePlacement`, `commitAdoption` role transition); `internal/app/join.go` (`Join`, `takeRole`); `internal/store/identity.go` (`AcquireLease`, `ReleaseLease`, `Moved`); `internal/store/gateway.go` (`PendingContentDigest`, `PendProvenance`, `BindPendingProvenance`, `HasPendingProvenance`, `CommittedProvenance`, `CommitProvenance`, `LookupProvenanceForMessage`, `PendingProvenanceOf`, `PrepareQuarantine`, `DropQuarantineReason`, `MoveToQuarantine`) |
| Read-only Lead single-seat summon & resume-retry cleanup | `formal/adopt-lease-fencing/LeadSingleSeat.tla` | `internal/app/summon.go` (`Summon`, `seatClaim`, `seatTaken`, `leadSeats`, `reserve`, `planResumeCleanup`, `isOrphanResumeEligible`, `reapOrphanResumeForLiveHandle`, `reapOrphanResumeTokens`, `reapStaleResume`, `adoptedInBlockSince`, `dropToken`, `resume`, `launchLocked`, `start`); `internal/app/lead.go` (`leadRule.holds`, `sessionLead`, `claimLead`); `internal/core/summon.go` (`GuardSummon`); `internal/store/store.go` (`Summon.Resumes`, `Summon.Expired`, `PutSummon`, `SetSummonBlock`, `DeleteSummon`, `Summons`, `PendingSummons`, `PendingSummonsFor`); `internal/app/adopt.go` (`commitAdoption` atomic token consumption) |
| Gateway policy (`CanExchange`) | `internal/core/gateway_exhaustive_test.go` (`TestCanExchangeExhaustive`) | `internal/core/gateway.go` (`CanExchange`, `personalPeers`, `consultant`, `personal`); `internal/core/hub.go` (`LinkMatchesPersonal`) |

## Properties checked and harms prevented

### 1. Identity/Lease (I1-I4) and 3-phase Adopt (`AdoptLease.tla`)

- **I1 unique session ownership (`I1_UniqueSessionPerKind`)**: No two handles of the same harness kind hold the same conversation session ID. *Harm prevented*: two handles claiming one conversation and splitting mail or wakers.
- **I2 single lease with backing identity (`I2_NoOrphanLease`)**: Each handle holds at most one lease, and every live lease has a persisted identity. *Harm prevented*: orphan leases that break `agents()` listing and leak active wakers.
- **I3 single live lease per block (`I3_AtMostOneLiveLeasePerBlock`)**: A Rex block on one server has at most one live lease at a time. *Harm prevented*: two agents claiming the same pane and receiving each other's doorbells.
- **I4 monotonic epoch CAS release (`I4_EpochMonotonicAndSafeRelease`)**: Lease epochs strictly increase past the last archived placement, and a stale-epoch or stale-conversation `SessionEnd` never releases a newer binding (including after `/clear`). *Harm prevented*: a late exit hook parking a newly resumed process or a `/clear` conversation.
- **Incumbent wins (`IncumbentWins`)**: A second pane resuming an already-live conversation never steals the handle while the incumbent process is alive. *Harm prevented*: hijacking an active pane's handle and mailbox.
- **Stale probe fencing (`StaleProbeNeverEvictsNewerOccupant`)**: A Commit whose pre-lock Probe observed an outdated block occupant or placement (including `ServerInstance` after a server restart or in-place refresh) retries instead of evicting the newer agent. *Harm prevented*: a slow hook silently evicting a freshly adopted agent.
- **Ghost-lease reap safety (`GhostReapNeverEvictsLiveAgent`)**: Pre-admission reaping of dead or pre-restart ghost leases in a contested session never releases a lease whose local process is live on the current `ServerInstance`, and retries when `sameGhost` no longer matches under `LockLifecycle`. *Harm prevented*: evicting a live peer during admission or after a concurrent Rex server restart.
- **Superseded reconcile safety and conditional label convergence (`SupersededNeverStartsLabelWrite`, `SupersededNeverFinishesAdoption`, `PaneLabelMatchesLiveAdopted`)**: `labelPane` holds `LockPane(block)` (not `LockLifecycle`), so a replacement can commit while an older `RenameBlock` RPC is in flight and that older RPC can still complete late (`TestAReplacementRelabelsAPaneASupersededAdoptionWroteLate`). In addition, Rex `RenameBlock` errors (`Adoption.LabelErr`, `internal/app/adopt.go:31-33,494,552-568`) are nonfatal by design, so an adoption can finish with the previous handle still displayed if its own `RenameBlock` fails. The model splits `ReconcileLabelStart`, `ReconcileLabelDone` (success), and `ReconcileLabelFail` (nonfatal `LabelErr`) to prove three guarantees: (1) a superseded reconcile never *starts* a `RenameBlock` RPC after losing `sameBinding`; (2) a superseded reconcile never clears `Adopting` or reports adopted in `finishAdoption`, regardless of rename outcome; and (3) `LockPane` is always released on settlement and, under the explicit assumption that the live replacement's `RenameBlock` succeeds (`LabelErr == nil`), `LockPane` serializes it after any in-flight late write so the settled pane label converges to the live replacement. *Harm prevented*: a late write surviving a successful replacement rename, leaked pane locks, or dead adoptions announcing themselves.
- **Forgetting leaves nothing of the occupant (`ForgottenLeavesNoOccupantState`)**: `ForgetIdentity` removes every occupant-owned file (window notes, activity recency, ledger, inject log, titles, turn) first and the identity last, only once the rest is gone; a removal that fails keeps the identity, so the next pass resumes the forget. The model splits `ForgetOccupantState` from `ForgetDepartedIdentity` and lets `OccupantWrites` add occupant state while the lease is live. *Harm prevented*: a reused handle inheriting the old occupant's window notes or activity recency, or a partial forget orphaning state behind a missing identity.
- **Move fencing (`MovedAdoptionNeverFinishesStale`)**: An adoption whose block moved to another Rex session during Reconcile retries from Probe rather than marking adopted under the stale placement. *Harm prevented*: mismatched session/fence metadata after `followMoves`.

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

Checks independent positive and negative policy obligations across a finite equivalence-class domain of handles (self vs distinct), roles (`""`, `implementer`, `personal`, `consultant`), placements (unplaced, server-only, session-only, two sessions on one server, second server with same session ID), `Lead`, `Hub`, `OpKind` (`OpSend`, `OpReply`, `OpNotify`, `OpOperatorRelay`), `ControlRequestID`, `System`, `Unverified`, `Addressed` (`nil`, exact match, placement-matching snapshot with drifted historical `Handle`/`Role`/`Lead`/`Hub`, and Server/SessionID/Generation mismatches), and link sets (empty, Hub-keyed, session-keyed, mixed, unplaced-personal link), plus a focused precedence table for overlapping boundary reasons:

- **Addressed fence dominance and placement-only sensitivity**: Any `Server`, `SessionID`, or `Generation` mismatch always denies with `ReasonFenced`; matching placement with drifted historical `Handle`/`Role`/`Lead`/`Hub` preserves the live policy decision.
- **Unverified fail-closed**: After the addressed-placement fence passes, unverified mail to `personal` or `consultant` always denies with `ReasonUnverified`; non-stealth recipients are unaffected by `Unverified`.
- **Consultant isolation and Hub personal channel**: Checked before `OpNotify`, `OpOperatorRelay`, self, and all generic rules; a consultant exchanges only verified, non-system `OpSend`/`OpReply` with a placed `personal` agent in the same session or same non-empty `Hub` (never itself, another consultant, a worker, or via links).
- **Cross-Epic isolation**: Placed non-personal, non-consultant agents in distinct `(Server, SessionID)` sessions never exchange mail.
- **Operator relay to the lead**: `OpOperatorRelay` is a system op to self that reaches only a placed `Lead` whose Epic is linked to the relay's non-empty `Hub`.
- **Personal peer boundaries**: Distinct personal agents exchange only verified, non-system `OpSend`/`OpReply` when both are placed in the same session or same non-empty `Hub`.

## How to run

1. Run all three TLA+ models with TLC (finishes in ~5 seconds and leaves the worktree clean):
   ```bash
   ./formal/adopt-lease-fencing/check.sh
   ```
   To check a subset of models, pass module names as arguments:
   ```bash
   ./formal/adopt-lease-fencing/check.sh AdoptLease LeadSingleSeat
   ```
   `check.sh` resolves `JAVA_BIN` and `TLA2TOOLS_JAR` from the environment or standard host paths and cleans up TLC metadata in a temp directory on exit.

2. Run the exhaustive gateway policy test with the Go race detector:
   ```bash
   go test -race -v ./internal/core -run TestCanExchangeExhaustive
   ```

3. Read TLC results and render statecharts using the `/statechart` skill by name. When a model fails, `/statechart` prints the shortest counterexample path in plain words; when a model passes within the chart budget, `/statechart` draws the system statechart as Mermaid. Plain-English view modules live beside each spec in `formal/adopt-lease-fencing/*.view.mjs`.

## Status at sync commit `f50fa2ed428eecf251419fe2f0f6faead47860fc`

All three TLC models (`AdoptLease`, `QuarantineFencing`, `LeadSingleSeat`) pass with zero errors against sync commit `f50fa2ed428eecf251419fe2f0f6faead47860fc` (covered production files have no drift since that commit). Finding 1 (`quarantineFenced` re-judging with a stale pre-lock `reader` endpoint after an in-place `Adopt`/`Join` role, `Lead`, or `Hub` transition) was fixed in `76cbc796f08ddbdc1bdcfd7b1229a27e3a91f2ec` (`internal/app/gateway.go:177-205`, guarded by `internal/app/quarantine_fencing_test.go`); commit `58060f2c873ba43e8f25c1cef754d6ee2c36a65a` commits authoritative `notice_id` reminder provenance before removing pending provenance and holds unverified in-flight reminder candidates unread/unexposed until the live sender settles or fails closed (covered by Go `-race` tests; see Out of scope below) while leaving `judge`, `quarantineFenced`, `placedAsRead`, and `core.CanExchange` unchanged. See `formal/adopt-lease-fencing/FINDINGS.md` for the resolution record.

`ForgetIdentity` was re-synced at `968c75b03e0ef960bd4e73164ab018b16716c952` (OWL-37 goal 05): the identity goes last, after every occupant-owned file, and `ForgottenLeavesNoOccupantState` checks it; all three models pass there, and dropping the occupant guard from `ForgetDepartedIdentity` violates the invariant.

`QuarantineFencing.tla` was extended and re-synced at `a9b6269c2fd610e8b01de93316f5e97e5f7534e5` (OWL-12) to model send-time content-digest enforcement (`PendingContentDigest`, `ContentSHA256`), write-once compare-and-set `BindPendingProvenance`, non-claiming read-only lookups (`claim=false`), forged raw-`amq` outbox writes (`WriteOutboxF`), delivery-unknown sender exit (`SenderGone`), post-failure outbox recovery (`PostRecoverFromOutbox`), split `CommitProvenance` removal, and invariants `NoForgedPendingAuth` and `LegitPendingNotHijacked` alongside concurrent placement and role transitions (`67,644` distinct states, zero errors).

`LeadSingleSeat.tla` was re-synced at `0aa707cfdde765bc4cd327329654bc21bcc1cb12` (OWL-11): `store.Summon` records `Resume`, `Server`, and `Block` (`SetSummonBlock` in `launchLocked`), `reserve` reaps prior unadopted resume panes and stale tokens for the same departed handle (including orphan unadopted panes when the handle resumed elsewhere) while refusing concurrent unlaunched handle resumes and never closing panes occupied by live adopted agents (`AtMostOnePendingResumeForDeparted`, `AtMostOneUnadoptedPaneForDeparted`, `LiveAdoptedPaneNeverClosed`; `2,370` distinct states). Negative controls removing pane reaping, the live-pane guard, or the in-flight unlaunched guard each violate their respective invariant.

The delegated-lane rename was re-checked at `f6445f4d` (Goal 03 S1). It renamed the persisted `unattended` bit to `delegated` and made `launchLocked` mark every non-personal launch. Neither changes a modeled step: adoption, lease, quarantine, and seat transitions are the same, and no model reads the marker. All three models pass there (`5,168,205`, `67,644`, and `2,370` distinct states) and `TestCanExchangeExhaustive` passes.

`TestCanExchangeExhaustive` was extended after `f50fa2ed` (commit `15a831c`) to cover `ConsultantRole` end-to-end and passes with zero errors across `27,095,040` evaluations (matching unchanged `core.CanExchange` at `f50fa2ed` through `HEAD`).

## Bounds, assumptions, and out of scope

- **Bounds**:
  - `AdoptLease.tla`: 2 handles of one kind, 2 blocks on one server, 2 Rex sessions, 2 conversations, 2 OS process incarnations, 2 server instances (`ServerRestarts: 1 -> 2`), 2 concurrent adopters (up to 3 probe attempts), contested ghost-lease probing and fenced reaping (`GhostReapNeverEvictsLiveAgent`), split `ReconcileLabelStart`/`ReconcileLabelDone`/`ReconcileLabelFail` (nonfatal `LabelErr`) under `paneLock`, at most 1 `Store.Moved` and 1 `Depart` snapshot, a two-step forget with one occupant-state flag per handle (`5,168,205` distinct states).
  - `QuarantineFencing.tla`: 1 reader agent, 1 Operator `OpOperatorRelay` message `M` to the lead addressed to `(epicA, 0)` with pending-to-committed provenance lifecycle (send-time `ContentSHA256`, write-once `pending/<token>.id`, `WriteOutboxM`, `WriteOutboxF`, `SenderGone`, `PostRecoverFromOutbox`, split `CommitProvenance` removal), concurrent distinct-content forged copy `F != M`, read-only and post-bind claiming byte-identical replay checks, 1 concurrent arrival gate, up to 1 move/departure/role transition (`67,644` distinct states).
  - `LeadSingleSeat.tla`: 1 read-only lead (`claude`, depth 0), 1 departed seat (`codex`, depth 1), 2 concurrent role summoners, 2 handle-based resume summoners (covering concurrent races, timeout-then-retry zombie pane cleanup, and already-live delivery), explicit launch-before-adoption causality (`SetSummonBlock`), 1 out-of-band `OtherAgentAdoptsPane` transition, 1 depth-1 seat summon attempt, `SummonCap = 3` (`2,370` distinct states; production `core.SummonCap = 6`).
  - `TestCanExchangeExhaustive`: finite equivalence-class domain (`27,095,040` evaluations across 5 link sets, including `consultant` and drifted `Addressed` metadata).
- **Assumptions**:
  - Atomic single-file writes (`fsutil.WriteAtomic`) and mutual exclusion under `LockLifecycle`, `LockHandle`, and `LockPane`.
  - Non-expired summon reservations inside `LeadSingleSeat.tla` (expiration after `store.PendingSummonFor = 2m` is an explicit design escape hatch, not a race violation).
  - In `QuarantineFencing.tla`, a same-content copy (matching subject, thread, and body, including one differing only in non-digested header fields such as `kind`, `priority`, `notify`, `refs`, or `labels`) cannot be judged before `M` while `pending/<token>.id` is still unbound: raw-`amq` timestamp IDs sort after `M`, and planting an earlier filename requires direct filesystem write access (which already allows writing `provenance/<id>.json` directly and is outside the gateway threat model).
  - Atomic token-backed adoption inside `LeadSingleSeat.tla` (`AdoptSeat` requires the launch token to remain in `pendingTokens`; the Go probe/commit split where a dying closed pane commits after its token is reaped is recovered by `Session.holds` + `AdoptLease.tla` takeover).
- **Out of scope**:
  - Native AMQ reminder-notice publish vs. authoritative `notice_id` provenance commit ordering (`Env.post` committing `provenance/<notice_id>.json` before deleting `provenance/pending/<token>.json`, and `admit` holding unverified reminder-shaped candidates unread and unexposed while the live parent `SenderPID` is within `pendingReminderGrace`, failing closed on exit/expiry): `QuarantineFencing.tla` covers the arrival-gate `admit`/`quarantineFenced` locking protocol only; reminder publish/settle/fail-closed behavior is verified by Go `-race` tests `TestPendingReminderAdmittedWhileSendIsInFlightAndCannotBeReplayedAfterSettle`, `TestPendingReminderFailsClosedWhenSenderExitsOrGraceExpires`, and `TestPersonalAndNarratorFollowUpAndNewsNoticesAdmittedWhileRawQuarantined`.
  - Process crash mid-write between `PutIdentity` and `os.Remove(leasePath)` or between `PutIdentity` and `AcquireLease`.
  - `flock` deadlock freedom across locks (covered separately by lock-order verification).
  - External OS filesystem tampering by other processes of the same UNIX user (gateway is not a sandbox).
  - Multi-server deployments (single-server `ServerInstance` restarts are modeled in `AdoptLease.tla`), `amq` waker supervision, and background Claude job pane matching (`showsJobWith`).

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
