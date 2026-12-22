---
name: verify-hub-inbox
description: >
  Model-check corex's Operator-to-lead relay (`hub send` /
  `hub reply` with --op-id): Hub inbox durability and crash recovery, with
  TLA+, whenever editing internal/store/hubinbox.go, the dedupe-key lookup in
  internal/store/hubinbox_index.go, internal/app/hubsend.go, or the relay's
  post path in internal/app/gateway.go.
---

# Verify the Hub Inbox Relay

Run the TLA+ model checker (`./formal/hub-inbox/check.sh`) whenever a change touches Hub inbox persistence or the Operator relay's `--op-id` deduplication and reconciliation.

## Sync Record

- **Sync commit:** `d7ab127ff9e362c23ce518db7758ebd06432bff4` (the model cites the Go lines of `1d00eee742327a265cd794e1b8adcea707ba5b8c`)
- **Covered files and functions:**
  - `internal/store/hubinbox.go`: `DeliveryUncertain`, `AppendHubInbox`, `LockHubInboxOp`, `HubInbox`, `HubInboxByKey`, `resolveHubInboxDelivery`, `normalizeHubInboxDelivery`, `HubInboxDelivery`, `PutHubInboxDelivery`, `ClearHubInboxAttempt`
  - `internal/store/hubinbox_index.go`: `openHubInboxIndexer`, `hubInboxIndexer.byKey`, `hubInboxIndexer.add`, `hubInboxIndexer.openKeys` (the append's dedupe-key lookup), `readHubInboxKey` (`HubInboxByKey`'s)
  - `internal/app/hubsend.go`: `SendToLead`, `settledRelay`, `relayedAlready`
  - `internal/app/gateway.go`: `Env.post` = `preparePost` (gateway check, pended provenance) then `sendPending` (AMQ.Post and outbox recovery)

`SendToLead` replays an `--op-id` relay whose sidecar is already `DeliveryDelivered` (`settledRelay`) before it requires a live lead, and with no live lead a retry of an entry already kept still runs the mailbox reconciliation over the sidecar's `AttemptedTo` alone (found: replay; unresolved: fail closed; never attempted: no send), while a new message is refused before any append. The model's `leadLive` follows this: the lead departs at any point and is revived (`LeadDeparts`, `LeadRevives`, or `RotateTarget` under another handle), `RetryScanTargets` adds the live lead only while there is one (so an unreadable sidecar with no live lead scans nothing and fails closed), and `AppendFirstLive` and `RetryAllowPendingLive` need a live lead (`RetryRefuseNoLiveLead` otherwise). A retry decides on the lead its one `liveLead` read found (`retryLeadLive`, captured when it reconciles), so a departure after that read still lets it attempt, as in Go.

Since `bfce491`, the record's previous sync commit, the relay's indivisible steps are unchanged: `AppendHubInbox` still cuts a torn line, appends, and syncs before it returns accepted, now finding a dedupe key through the index rather than by reading the whole log (assumed complete, under Bounds below); `SendToLead` reads the kept entry through `HubInboxByKey`; `Env.post` also binds the outbox recovery to the recipients and content digest, which only turns some recovered sends into the post-failure reconciliation the model already has. At the new sync commit `HubInboxRelay.tla` gains the lead's liveness above (review S4-1 of OWL-56: the model scanned the current lead's mailbox even when it had left) and cites the Go lines of 1d00eee.

At `8dfa1835dd3deb73a2fc9dff172c5742416bb8bc` `Env.post` is split into `preparePost` and `sendPending`, run in sequence with nothing between them, so the relay's steps are unchanged; the split lets the Hub's ring journal its send between the two (skill `verify-hub-bell`). The provenance also records a system notify's `source`, which the relay does not read.

At `d7ab127ff9e362c23ce518db7758ebd06432bff4` `AppendHubInbox` no longer writes `hub.json` when it is absent; starting a log, it settles the store id there before it appends (a failure refuses the append, nothing written, as a failed `hub.json` write did) and ties the id to the first line after the line is synced (best effort, so never a refusal of an accepted entry). Both are under the same `inbox.lock` and touch no line of the log and no sidecar (a page of an inbox with no log creates it empty, which an append reads as no log), so the relay's steps are unchanged. `readHubInbox` also returns the log file it read, which only a page's read (`PageHubInbox`) uses. The store id itself (`internal/store/hubinbox_id.go`) is not modeled: Go tests in `internal/store/hubinbox_id_test.go` cover it.

The Epic's own Hub inbox rows (hand-backs, `waiting_on_the_human`, `lead_departed`) carry no op id and no delivery sidecar: they are kept once by their dedupe key and covered by Go tests (`internal/app/hubinbox_test.go`, `internal/app/hub_attention_test.go`), not by this model.

Before relying on a pass, check whether covered files changed after the sync commit:

```sh
git diff --stat d7ab127ff9e362c23ce518db7758ebd06432bff4..HEAD -- \
  internal/store/hubinbox.go internal/store/hubinbox_index.go \
  internal/app/hubsend.go internal/app/gateway.go
```

If any covered file changed, update `formal/hub-inbox/HubInboxRelay.tla` to match the new indivisible Go steps first, then advance the sync commit above only after confirming the model faithfully describes the code at the new commit.

## Properties and Harms

| Property | Plain-English Promise | Harm if Broken |
| --- | --- | --- |
| `NoSilentDropOnAcceptedWrite` | Once `AppendHubInbox` syncs a line and returns accepted, the entry stays readable in `inbox.jsonl` across torn-line crashes, repairs, and AMQ failures. | An accepted Operator directive vanishes from the Hub inbox. |
| `UniqueRequestHashPerOpScope` | One `(Hub, "operator", opID)` binds to at most one immutable normalized request; conflicting reuse is refused. | Reusing an `--op-id` silently overwrites an earlier directive or delivers a different payload under the old key. |
| `NoAutoResendWhenAttemptedOrUncertain` | An `--op-id` retry enters the AMQ send path only after a clean-negative reconciliation of a genuinely absent, readable sidecar — never after an uncertain mailbox scan, an unresolved `DeliveryAttempted` sidecar, or an unreadable/invalid sidecar error. | A retry auto-resends into uncertainty, racing an orphan AMQ child. |
| `NoDuplicateAMQDelivery` | Under `--op-id`, at most one AMQ delivery can be in flight or delivered; a retry after a clean AMQ exit and `ClearHubInboxAttempt` is allowed, but never concurrently with an orphan child or after delivery. | Crash recovery sends the lead a duplicate directive. |
| `AttemptMarkerPrecedesAMQ` | Every `AMQ.Post` spawn is guarded by a freshly persisted, readable `DeliveryAttempted` sidecar whose `AttemptedTo` matches the caller's target. | A retry spawns AMQ without a target-matched attempt marker, breaking later orphan reconciliation. |

## Run the Verification

```sh
./formal/hub-inbox/check.sh
```

The runner checks two configurations, each in a few seconds:
1. `HubInboxRelay.cfg` — the relay under intact atomic sidecars.
2. `HubInboxRelaySidecarFault.cfg` — the relay with unreadable/corrupt sidecar reads (`AllowSidecarError = TRUE`).

## Read Results with `/statechart`

Use the `/statechart` skill to read every TLC result: load `HubInboxRelay.tla` with the failing (or passing) `.cfg` and `HubInboxRelay.view.mjs` into a scratch directory outside the repo to get the shortest counterexample path in plain words, or the full statechart on a pass.

## Verification Status

Both configurations pass at the sync commit. Historical findings are recorded in `formal/hub-inbox/FINDINGS.md`; F2b still applies to this relay, F1 and F2a describe the retired narrator channel and personal failover.

Do not weaken any property or model to make `./formal/hub-inbox/check.sh` pass. Fix the underlying Go code if a property breaks, update the matching model action to reflect the fixed Go step, confirm the check passes, and advance the sync commit.

## Telling a Real Bug from a Modeling Error

When `./formal/hub-inbox/check.sh` reports a new violation:
1. Read the shortest counterexample using `/statechart`.
2. Replay each step of the counterexample against the real Go code (as a focused Go test or trace).
3. If the real Go code exhibits the failure, it is a real bug: fix the Go code (or document it in `formal/hub-inbox/FINDINGS.md` if fixes are out of scope) — never weaken the invariant.
4. If the real Go code forbids one of the steps (for example, a lock or guard the model omitted), tighten that single action in `.tla` with a `file:line` comment pointing to the Go guard, and re-run the check.

## Bounds and Out of Scope

- **Bounds:** one `(Hub, "operator", opID)` scope, two normalized requests (`"r1"`, `"r2"`), two delivery targets (`"t1"`, `"t2"`: the lead revived under another handle), and `amqSpawned <= 2`.
- **Out of scope:** JSON marshaling and `HubInboxMaxLine` byte limits (covered by Go unit tests in `internal/store/hubinbox_test.go`), and OS/filesystem violations of `flock` or atomic rename semantics.
- **Assumed, not modeled: the dedupe-key index is complete within a boot.** `AppendHubInbox` and `HubInboxByKey` find an op id's entry through `inbox.keys` (`internal/store/hubinbox_index.go`), not by reading the whole log, so `UniqueRequestHashPerOpScope` and `NoDuplicateAMQDelivery` rest on a miss there meaning the entry is absent. The index is unsynced and derived: its design (the comment at the top of `hubinbox_index.go`) relies on the page cache showing every process a writer's writes in the order made, so a whole last ref or slot proves those before it; each header names its boot, and an index of another boot is rebuilt from the log; an append rebuilds the key table when it does not hold the last ref. Index writes lost out of that order within one boot (a forced unmount, a network or FUSE filesystem) or a partial restore of `inbox.keys` are OS/filesystem violations like those above. The model's `inboxEntry` is that lookup's answer. Go tests in `internal/store/hubinbox_index_test.go` cover the rebuilds.
