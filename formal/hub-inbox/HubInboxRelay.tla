--------------------------- MODULE HubInboxRelay ---------------------------
(*
 * TLA+ specification of the corex Operator-to-lead relay
 * (`hub send` / `hub reply` with --op-id): the Hub's durable inbox entry and
 * its delivery sidecar's crash-recovery protocol.
 *
 * Sync commit: 1d00eee742327a265cd794e1b8adcea707ba5b8c
 *
 * Covered source files and functions:
 *   - internal/store/hubinbox.go:
 *       DeliveryUncertain, AppendHubInbox, LockHubInboxOp, HubInbox,
 *       HubInboxByKey, resolveHubInboxDelivery, normalizeHubInboxDelivery,
 *       HubInboxDelivery, PutHubInboxDelivery, ClearHubInboxAttempt
 *   - internal/store/hubinbox_index.go (the dedupe-key lookup an append and
 *     HubInboxByKey take): openHubInboxIndexer, byKey, add, openKeys,
 *     readHubInboxKey
 *   - internal/app/hubsend.go:
 *       SendToLead, settledRelay, relayedAlready
 *   - internal/app/gateway.go:
 *       Env.post (AMQ.Post and outbox recovery)
 *
 * The narrator channel (narrator-to-personal mail with --op-id) and its
 * Hub-only settlement were retired with the narrator; Hub inbox rows of the
 * Epic's own (hand-backs, attention) carry no op id and no delivery sidecar.
 *
 * Scope & bounds:
 *   - Models one (Hub, "operator", opID) scope, with two possible normalized
 *     request payloads ("r1" first, "r2" conflicting) and two delivery
 *     targets ("t1" initial, "t2" after the lead was revived under another
 *     handle).
 *   - Models the lead leaving and coming back (leadLive): with no live lead
 *     a new message is refused, and a retry scans only the AttemptedTo of a
 *     readable sidecar and never sends.
 *   - Models torn-line writer crashes and repair on inbox.jsonl, LockHubInboxOp
 *     serialization, per-attempt DeliveryAttempted markers, parent SIGKILL
 *     leaving orphan AMQ child processes, partial AMQ writes, explicit
 *     per-retry mailbox reconciliation outcomes (found, uncertain,
 *     clean_negative), and optionally unreadable/corrupt sidecar reads
 *     (AllowSidecarError = TRUE).
 *   - Bounds amqSpawned <= 2 so both legitimate retry after a clean failure
 *     and a duplicate resend are observable while keeping the state space
 *     finite.
 *)
EXTENDS Naturals, FiniteSets

CONSTANTS
    AllowSidecarError  \* BOOLEAN: model sidecar read/decode error (sidecarErr != nil)

ASSUME AllowSidecarError \in BOOLEAN

Targets == {"t1", "t2"}
Requests == {"r1", "r2"}
SidecarStates == {"absent", "attempted", "delivered"}
ReconcileOutcomes == {"none", "found", "uncertain", "clean_negative"}
CallerPcs == {
    "idle",
    "retry_reconciled",
    "ready_to_attempt",
    "attempt_marked",
    "amq_running",
    "post_failed_reconcile",
    "post_delivered"
}

VARIABLES
    tornTail,               \* BOOLEAN: inbox.jsonl ends with an unterminated line
    binding,                \* "none" | "r1" | "r2": durable operation binding for this opID, committed before any inbox append (the answer claim: Intervention.Answer{Op, Hub, Request}, internal/app/answer.go claimAnswer, checked by checkOperation at internal/app/hubsend.go)
    inboxEntry,             \* "none" | "r1" | "r2": durable synced entry for this opID
    accepted,               \* BOOLEAN: AppendHubInbox returned nil error (f.Sync done)
    acceptedHashes,         \* SUBSET Requests: request hashes ever admitted for this opID
    sidecar,                \* SidecarStates: on-disk delivered/<token>.json state
    sidecarAttemptedTarget, \* "none" | Targets: AttemptedTo recorded in sidecar
    sidecarCorrupt,         \* BOOLEAN: readJSON(sidecar) returns sidecarErr != nil
    currentTarget,          \* Targets: currently resolved live lead
    callerPc,               \* CallerPcs: active caller holding LockHubInboxOp (or "idle")
    callerTarget,           \* "none" | Targets: recipient chosen before LockHubInboxOp
    reconcileOutcome,       \* ReconcileOutcomes: per-retry mailbox scan outcome
    retryObsSidecar,        \* "none" | "absent" | "attempted" | "uncertain": sidecar observed by retry
    retryTrueSidecar,       \* "none" | SidecarStates: true on-disk sidecar when retry ran
    retrySidecarCorrupt,    \* BOOLEAN: whether retry hit sidecarErr != nil
    attemptIsRetry,         \* BOOLEAN: current delivery attempt originated from retry
    retryLeadLive,          \* BOOLEAN: the live lead the retry's one liveLead read found
    amqInFlight,            \* [Targets -> 0..2]: live or orphan AMQ child processes
    amqSpawned,             \* 0..2: total AMQ.Post invocations for this opID
    amqInbox,               \* [Targets -> 0..2]: messages written to target's AMQ mailbox
    everSettledDelivered,   \* BOOLEAN: entry settled as DeliveryDelivered
    leadLive                \* BOOLEAN: the Epic has a live lead (liveLead, hubsend.go:132)

vars == <<
    tornTail, binding, inboxEntry, accepted, acceptedHashes, sidecar,
    sidecarAttemptedTarget, sidecarCorrupt, currentTarget, callerPc,
    callerTarget, reconcileOutcome, retryObsSidecar, retryTrueSidecar,
    retrySidecarCorrupt, attemptIsRetry, retryLeadLive, amqInFlight,
    amqSpawned, amqInbox, everSettledDelivered, leadLive
>>

ResetRetryCtx ==
    /\ reconcileOutcome' = "none"
    /\ retryObsSidecar' = "none"
    /\ retryTrueSidecar' = "none"
    /\ retrySidecarCorrupt' = FALSE
    /\ attemptIsRetry' = FALSE
    /\ retryLeadLive' = FALSE

KeepRetryCtx ==
    UNCHANGED <<reconcileOutcome, retryObsSidecar, retryTrueSidecar, retrySidecarCorrupt, attemptIsRetry, retryLeadLive>>

Init ==
    /\ tornTail = FALSE
    /\ binding = "none"
    /\ inboxEntry = "none"
    /\ accepted = FALSE
    /\ acceptedHashes = {}
    /\ sidecar = "absent"
    /\ sidecarAttemptedTarget = "none"
    /\ sidecarCorrupt = FALSE
    /\ currentTarget = "t1"
    /\ callerPc = "idle"
    /\ callerTarget = "none"
    /\ reconcileOutcome = "none"
    /\ retryObsSidecar = "none"
    /\ retryTrueSidecar = "none"
    /\ retrySidecarCorrupt = FALSE
    /\ attemptIsRetry = FALSE
    /\ retryLeadLive = FALSE
    /\ amqInFlight = [t \in Targets |-> 0]
    /\ amqSpawned = 0
    /\ amqInbox = [t \in Targets |-> 0]
    /\ everSettledDelivered = FALSE
    /\ leadLive = TRUE

(* Helper: what Store.HubInbox / Store.HubInboxDelivery observe on read.
 * Maps to internal/store/hubinbox.go:355-386, 442-461 and internal/app/hubsend.go:177:
 * when readJSON or normalizeHubInboxDelivery fails (sidecarCorrupt),
 * Store.HubInbox marks DeliveryUncertain and HubInboxDelivery returns err != nil. *)
ObservedSidecar ==
    IF sidecarCorrupt THEN "uncertain" ELSE sidecar

ObservedAttempted ==
    IF sidecarCorrupt THEN "none" ELSE sidecarAttemptedTarget

(* Helper: mailboxes scanned during retry reconciliation
 * (internal/app/hubsend.go:186-192, SendToLead): only
 * uniqueHandles(d.AttemptedTo, live), where live is [lead.Handle] when the
 * Epic has a live lead and empty when it has none; an unreadable sidecar
 * contributes no AttemptedTo, so with no live lead nothing is scanned. *)
RetryScanTargets ==
    (IF ObservedAttempted = "none" THEN {} ELSE {ObservedAttempted})
        \cup (IF leadLive THEN {currentTarget} ELSE {})

RetryTokenPresent ==
    \E t \in RetryScanTargets : amqInbox[t] > 0

(* 1. Torn trailing line in inbox.jsonl from a writer dying mid-WriteAt
 * (internal/store/hubinbox.go:158-161, 200, 219-231). Never affects already-synced
 * entries, and never returns accepted. *)
AppendTornCrash ==
    /\ callerPc = "idle"
    /\ ~tornTail
    /\ tornTail' = TRUE
    /\ KeepRetryCtx
    /\ UNCHANGED <<
        binding,
        leadLive, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget, callerPc,
        callerTarget, amqInFlight, amqSpawned, amqInbox, everSettledDelivered
       >>

(* 2a. First accepted AppendHubInbox with a live target
 * (internal/store/hubinbox.go:133-216, hubsend.go:165-166).
 * Truncates any torn tail, syncs complete newline-terminated entry. With no
 * live lead a new message is refused before any append (hubsend.go:158-164). *)
AppendFirstLive ==
    /\ callerPc = "idle"
    /\ inboxEntry = "none"
    /\ binding \in {"none", "r1"}
    /\ leadLive
    /\ tornTail' = FALSE
    /\ binding' = "r1"
    /\ inboxEntry' = "r1"
    /\ accepted' = TRUE
    /\ acceptedHashes' = acceptedHashes \cup {"r1"}
    /\ callerPc' = "ready_to_attempt"
    /\ callerTarget' = currentTarget
    /\ ResetRetryCtx
    /\ UNCHANGED <<
        leadLive, sidecar, sidecarAttemptedTarget, sidecarCorrupt, currentTarget,
        amqInFlight, amqSpawned, amqInbox, everSettledDelivered
       >>

(* 2b. The operation's durable binding is committed before its inbox append:
 * an answer claims its occurrence in the Epic's state
 * (internal/app/answer.go claimAnswer, Intervention.Answer{Op, Hub, Request}),
 * so the operation is bound to this request whether or not the row is ever
 * appended. The binding names the first request only: an operation binds one
 * request for good (sameReply, checkOperation). *)
CommitOperationBinding ==
    /\ callerPc = "idle"
    /\ inboxEntry = "none"
    /\ binding = "none"
    /\ leadLive
    /\ binding' = "r1"
    /\ KeepRetryCtx
    /\ UNCHANGED <<
        leadLive, tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget, callerPc,
        callerTarget, amqInFlight, amqSpawned, amqInbox, everSettledDelivered
       >>

(* 2c. A conflicting request under the same opID arrives after the durable
 * binding and before any inbox append (the first send died between the claim
 * and the append, or its append never landed): the binding already names
 * another request, so this retry is refused op_id_reused with nothing
 * appended and no attempt marked (checkOperation, internal/app/hubsend.go;
 * the preview decides it the same way, before it looks for a live lead). *)
RetryConflictBeforeAppend ==
    /\ callerPc = "idle"
    /\ inboxEntry = "none"
    /\ binding = "r1"
    /\ tornTail' = FALSE
    /\ KeepRetryCtx
    /\ UNCHANGED <<
        leadLive, binding, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget, callerPc,
        callerTarget, amqInFlight, amqSpawned, amqInbox, everSettledDelivered
       >>

(* 3. Conflicting retry (a different Epic, Body, or InReplyTo) refused
 * with fault.Conflict "op_id_reused"
 * (internal/app/hubsend.go:121-124, 169-171). *)
RetryConflictRefused ==
    /\ callerPc = "idle"
    /\ inboxEntry /= "none"
    /\ tornTail' = FALSE
    /\ KeepRetryCtx
    /\ UNCHANGED <<
        binding,
        leadLive, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget, callerPc,
        callerTarget, amqInFlight, amqSpawned, amqInbox, everSettledDelivered
       >>

(* 5a. Persist DeliveryAttempted before spawning AMQ
 * (internal/app/hubsend.go:213-216, store/hubinbox.go:463-489). *)
NoteAttemptMark ==
    /\ callerPc = "ready_to_attempt"
    /\ sidecar' = "attempted"
    /\ sidecarAttemptedTarget' = callerTarget
    /\ sidecarCorrupt' = FALSE
    /\ callerPc' = "attempt_marked"
    /\ KeepRetryCtx
    /\ UNCHANGED <<
        binding,
        leadLive, tornTail, inboxEntry, accepted, acceptedHashes, currentTarget,
        callerTarget, amqInFlight, amqSpawned, amqInbox, everSettledDelivered
       >>

(* 5b. Persisting DeliveryAttempted fails: --op-id refuses to spawn AMQ
 * (internal/app/hubsend.go:217-220). *)
NoteAttemptFail ==
    /\ callerPc = "ready_to_attempt"
    /\ callerPc' = "idle"
    /\ callerTarget' = "none"
    /\ ResetRetryCtx
    /\ UNCHANGED <<
        binding,
        leadLive, tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget,
        amqInFlight, amqSpawned, amqInbox, everSettledDelivered
       >>

(* 6. Parent crashes before spawning AMQ (releasing LockHubInboxOp). *)
ParentCrashBeforeAMQ ==
    /\ callerPc \in {"retry_reconciled", "ready_to_attempt", "attempt_marked"}
    /\ callerPc' = "idle"
    /\ callerTarget' = "none"
    /\ ResetRetryCtx
    /\ UNCHANGED <<
        binding,
        leadLive, tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget,
        amqInFlight, amqSpawned, amqInbox, everSettledDelivered
       >>

(* 7. Spawn AMQ.Post subprocess carrying the durable Delivery token
 * (internal/app/hubsend.go:236, gateway.go:663-666). *)
SpawnAMQPost ==
    /\ callerPc = "attempt_marked"
    /\ amqSpawned < 2
    /\ amqInFlight[callerTarget] < 2
    /\ amqSpawned' = amqSpawned + 1
    /\ amqInFlight' = [amqInFlight EXCEPT ![callerTarget] = @ + 1]
    /\ callerPc' = "amq_running"
    /\ KeepRetryCtx
    /\ UNCHANGED <<
        binding,
        leadLive, tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget, callerTarget,
        amqInbox, everSettledDelivered
       >>

(* 8. Adapter parent receives SIGKILL while AMQ child is still running:
 * kernel releases LockHubInboxOp; orphan AMQ child stays in amqInFlight. *)
ParentCrashDuringAMQ ==
    /\ callerPc = "amq_running"
    /\ callerPc' = "idle"
    /\ callerTarget' = "none"
    /\ ResetRetryCtx
    /\ UNCHANGED <<
        binding,
        leadLive, tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget,
        amqInFlight, amqSpawned, amqInbox, everSettledDelivered
       >>

(* 9a. AMQ child exits with error before writing any mailbox. *)
AMQChildFailClean ==
    /\ callerPc = "amq_running"
    /\ amqInFlight[callerTarget] > 0
    /\ amqInFlight' = [amqInFlight EXCEPT ![callerTarget] = @ - 1]
    /\ callerPc' = "post_failed_reconcile"
    /\ ResetRetryCtx
    /\ UNCHANGED <<
        binding,
        leadLive, tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget, callerTarget,
        amqSpawned, amqInbox, everSettledDelivered
       >>

(* 9b. AMQ child writes recipient inbox, then crashes before outbox/stdout
 * (internal/app/gateway.go:666-678, deliveredThenKilled scenario). *)
AMQChildDeliverInboxThenFail ==
    /\ callerPc = "amq_running"
    /\ amqInFlight[callerTarget] > 0
    /\ amqInbox[callerTarget] < 2
    /\ amqInFlight' = [amqInFlight EXCEPT ![callerTarget] = @ - 1]
    /\ amqInbox' = [amqInbox EXCEPT ![callerTarget] = @ + 1]
    /\ callerPc' = "post_failed_reconcile"
    /\ ResetRetryCtx
    /\ UNCHANGED <<
        binding,
        leadLive, tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget, callerTarget,
        amqSpawned, everSettledDelivered
       >>

(* 9c. AMQ child delivers inbox + outbox and returns sent.ID != "" (or Env.post
 * recovers sent.ID from BoxSent at internal/app/gateway.go:671-673). *)
AMQChildDeliverAndSucceed ==
    /\ callerPc = "amq_running"
    /\ amqInFlight[callerTarget] > 0
    /\ amqInbox[callerTarget] < 2
    /\ amqInFlight' = [amqInFlight EXCEPT ![callerTarget] = @ - 1]
    /\ amqInbox' = [amqInbox EXCEPT ![callerTarget] = @ + 1]
    /\ callerPc' = "post_delivered"
    /\ ResetRetryCtx
    /\ UNCHANGED <<
        binding,
        leadLive, tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget, callerTarget,
        amqSpawned, everSettledDelivered
       >>

(* 10a. Orphan AMQ child (from a killed parent) delivers to target inbox. *)
OrphanAMQDeliver(t) ==
    /\ amqInFlight[t] > 0
    /\ (callerPc /= "amq_running" \/ callerTarget /= t \/ amqInFlight[t] > 1)
    /\ amqInbox[t] < 2
    /\ amqInFlight' = [amqInFlight EXCEPT ![t] = @ - 1]
    /\ amqInbox' = [amqInbox EXCEPT ![t] = @ + 1]
    /\ KeepRetryCtx
    /\ UNCHANGED <<
        binding,
        leadLive, tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget, callerPc,
        callerTarget, amqSpawned, everSettledDelivered
       >>

(* 10b. Orphan AMQ child exits cleanly without delivering. *)
OrphanAMQFail(t) ==
    /\ amqInFlight[t] > 0
    /\ (callerPc /= "amq_running" \/ callerTarget /= t \/ amqInFlight[t] > 1)
    /\ amqInFlight' = [amqInFlight EXCEPT ![t] = @ - 1]
    /\ KeepRetryCtx
    /\ UNCHANGED <<
        binding,
        leadLive, tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget, callerPc,
        callerTarget, amqSpawned, amqInbox, everSettledDelivered
       >>

(* 11a. Post-error reconciliation finds delivered copy in mailbox
 * (internal/app/hubsend.go:238-243). *)
PostFailRecover ==
    /\ callerPc = "post_failed_reconcile"
    /\ amqInbox[callerTarget] > 0
    /\ callerPc' = "post_delivered"
    /\ KeepRetryCtx
    /\ UNCHANGED <<
        binding,
        leadLive, tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget, callerTarget,
        amqInFlight, amqSpawned, amqInbox, everSettledDelivered
       >>

(* 11b. Post-error reconciliation sees mailbox read error (uncertain = TRUE):
 * keeps DeliveryAttempted intact on disk
 * (internal/app/hubsend.go:244-246: no clear when uncertain). *)
PostFailUncertain ==
    /\ callerPc = "post_failed_reconcile"
    /\ callerPc' = "idle"
    /\ callerTarget' = "none"
    /\ ResetRetryCtx
    /\ UNCHANGED <<
        binding,
        leadLive, tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget,
        amqInFlight, amqSpawned, amqInbox, everSettledDelivered
       >>

(* 11c. Post-error reconciliation confirms clean negative after AMQ exited:
 * ClearHubInboxAttempt removes DeliveryAttempted sidecar
 * (internal/app/hubsend.go:245-247, store/hubinbox.go:491-505). *)
PostFailCleanNegativeClear ==
    /\ callerPc = "post_failed_reconcile"
    /\ amqInbox[callerTarget] = 0
    /\ IF sidecar = "attempted" /\ ~sidecarCorrupt THEN
           /\ sidecar' = "absent"
           /\ sidecarAttemptedTarget' = "none"
       ELSE
           UNCHANGED <<sidecar, sidecarAttemptedTarget>>
    /\ callerPc' = "idle"
    /\ callerTarget' = "none"
    /\ ResetRetryCtx
    /\ UNCHANGED <<
        binding,
        leadLive, tornTail, inboxEntry, accepted, acceptedHashes, sidecarCorrupt,
        currentTarget, amqInFlight, amqSpawned, amqInbox, everSettledDelivered
       >>

(* 12a. Persist DeliveryDelivered sidecar after delivery
 * (internal/app/hubsend.go:257-262, store/hubinbox.go:463-489). *)
NoteDeliveryDelivered ==
    /\ callerPc = "post_delivered"
    /\ sidecar' = "delivered"
    /\ sidecarCorrupt' = FALSE
    /\ everSettledDelivered' = TRUE
    /\ callerPc' = "idle"
    /\ callerTarget' = "none"
    /\ ResetRetryCtx
    /\ UNCHANGED <<
        binding,
        leadLive, tornTail, inboxEntry, accepted, acceptedHashes,
        sidecarAttemptedTarget, currentTarget, amqInFlight, amqSpawned,
        amqInbox
       >>

(* 12b. DeliveryDelivered sidecar write fails or parent crashes after AMQ
 * delivery: message is in mailbox, sidecar stays attempted/prior. *)
NoteDeliverySidecarFail ==
    /\ callerPc = "post_delivered"
    /\ callerPc' = "idle"
    /\ callerTarget' = "none"
    /\ ResetRetryCtx
    /\ UNCHANGED <<
        binding,
        leadLive, tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget,
        amqInFlight, amqSpawned, amqInbox, everSettledDelivered
       >>

(* 13. Target rotates between attempts (the lead revived under another
 * handle, lead1->lead2). One-way t1->t2 avoids symmetric toggling. *)
RotateTarget ==
    /\ callerPc = "idle"
    /\ currentTarget = "t1"
    /\ currentTarget' = "t2"
    /\ leadLive' = TRUE
    /\ KeepRetryCtx
    /\ UNCHANGED <<
        binding,
        tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, callerPc, callerTarget,
        amqInFlight, amqSpawned, amqInbox, everSettledDelivered
       >>

(* 13b. The lead leaves (its pane closed, its lease released) at any point:
 * its mailbox, with any relay already in it, stays. A command that reads
 * liveLead after this sees no live lead (hubsend.go:132, liveLead at 289). *)
LeadDeparts ==
    /\ leadLive
    /\ leadLive' = FALSE
    /\ UNCHANGED <<
        binding,
        tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget, callerPc,
        callerTarget, reconcileOutcome, retryObsSidecar, retryTrueSidecar,
        retrySidecarCorrupt, attemptIsRetry, retryLeadLive, amqInFlight,
        amqSpawned, amqInbox, everSettledDelivered
       >>

(* 13c. The lead is revived under its own handle (`corex epic revive`). *)
LeadRevives ==
    /\ callerPc = "idle"
    /\ ~leadLive
    /\ leadLive' = TRUE
    /\ UNCHANGED <<
        binding,
        tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget, callerPc,
        callerTarget, reconcileOutcome, retryObsSidecar, retryTrueSidecar,
        retrySidecarCorrupt, attemptIsRetry, retryLeadLive, amqInFlight,
        amqSpawned, amqInbox, everSettledDelivered
       >>

(* 14. Optional fault: existing sidecar file becomes unreadable or corrupt
 * (readJSON returns sidecarErr != nil; store/hubinbox.go:355-386, 442-461,
 * hubsend.go:177, 387). *)
CorruptSidecar ==
    /\ AllowSidecarError
    /\ callerPc = "idle"
    /\ sidecar /= "absent"
    /\ ~sidecarCorrupt
    /\ sidecarCorrupt' = TRUE
    /\ KeepRetryCtx
    /\ UNCHANGED <<
        binding,
        leadLive, tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, currentTarget, callerPc, callerTarget,
        amqInFlight, amqSpawned, amqInbox, everSettledDelivered
       >>

(* 15a. Retry sees settled sidecar (DeliveryDelivered) ->
 * replays immediately without scanning mailboxes or calling AMQ
 * (internal/app/hubsend.go:117-128 via settledRelay at 382-392, and 177-184). *)
RetryReplaySettled ==
    /\ callerPc = "idle"
    /\ inboxEntry = "r1"
    /\ ObservedSidecar = "delivered"
    /\ tornTail' = FALSE
    /\ KeepRetryCtx
    /\ UNCHANGED <<
        binding,
        leadLive, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget, callerPc,
        callerTarget, amqInFlight, amqSpawned, amqInbox, everSettledDelivered
       >>

(* 15b. Retry mailbox reconciliation step (relayedAlready at hubsend.go:193,
 * defined at 311): records observed sidecar, true on-disk
 * sidecar, sidecarErr state, and mailbox scan outcome before deciding. *)
RetryReconcileFound ==
    /\ callerPc = "idle"
    /\ inboxEntry = "r1"
    /\ ObservedSidecar \in {"absent", "attempted", "uncertain"}
    /\ RetryTokenPresent
    /\ callerPc' = "retry_reconciled"
    /\ reconcileOutcome' = "found"
    /\ retryObsSidecar' = ObservedSidecar
    /\ retryTrueSidecar' = sidecar
    /\ retrySidecarCorrupt' = sidecarCorrupt
    /\ attemptIsRetry' = TRUE
    /\ retryLeadLive' = leadLive
    /\ tornTail' = FALSE
    /\ UNCHANGED <<
        binding,
        leadLive, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget, callerTarget,
        amqInFlight, amqSpawned, amqInbox, everSettledDelivered
       >>

RetryReconcileUncertain ==
    /\ callerPc = "idle"
    /\ inboxEntry = "r1"
    /\ ObservedSidecar \in {"absent", "attempted", "uncertain"}
    /\ callerPc' = "retry_reconciled"
    /\ reconcileOutcome' = "uncertain"
    /\ retryObsSidecar' = ObservedSidecar
    /\ retryTrueSidecar' = sidecar
    /\ retrySidecarCorrupt' = sidecarCorrupt
    /\ attemptIsRetry' = TRUE
    /\ retryLeadLive' = leadLive
    /\ tornTail' = FALSE
    /\ UNCHANGED <<
        binding,
        leadLive, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget, callerTarget,
        amqInFlight, amqSpawned, amqInbox, everSettledDelivered
       >>

RetryReconcileCleanNegative ==
    /\ callerPc = "idle"
    /\ inboxEntry = "r1"
    /\ ObservedSidecar \in {"absent", "attempted", "uncertain"}
    /\ ~RetryTokenPresent
    /\ callerPc' = "retry_reconciled"
    /\ reconcileOutcome' = "clean_negative"
    /\ retryObsSidecar' = ObservedSidecar
    /\ retryTrueSidecar' = sidecar
    /\ retrySidecarCorrupt' = sidecarCorrupt
    /\ attemptIsRetry' = TRUE
    /\ retryLeadLive' = leadLive
    /\ tornTail' = FALSE
    /\ UNCHANGED <<
        binding,
        leadLive, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget, callerTarget,
        amqInFlight, amqSpawned, amqInbox, everSettledDelivered
       >>

(* 16a. Retry decision: token found in mailbox -> persist DeliveryDelivered and
 * replay without resending (hubsend.go:193-203). *)
RetryRecoverFromMailbox ==
    /\ callerPc = "retry_reconciled"
    /\ reconcileOutcome = "found"
    /\ sidecar' = "delivered"
    /\ sidecarCorrupt' = FALSE
    /\ everSettledDelivered' = TRUE
    /\ callerPc' = "idle"
    /\ callerTarget' = "none"
    /\ ResetRetryCtx
    /\ UNCHANGED <<
        binding,
        leadLive, tornTail, inboxEntry, accepted, acceptedHashes,
        sidecarAttemptedTarget, currentTarget, amqInFlight, amqSpawned,
        amqInbox
       >>

(* 16b. Retry decision: mailbox reconciliation returned uncertain = TRUE ->
 * refuse auto-resend (hubsend.go:204-206). *)
RetryRefuseUncertain ==
    /\ callerPc = "retry_reconciled"
    /\ reconcileOutcome = "uncertain"
    /\ callerPc' = "idle"
    /\ callerTarget' = "none"
    /\ ResetRetryCtx
    /\ UNCHANGED <<
        binding,
        leadLive, tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget,
        amqInFlight, amqSpawned, amqInbox, everSettledDelivered
       >>

(* 16c. Retry decision: clean negative, but observed DeliveryAttempted ->
 * refuse auto-resend (hubsend.go:204-206). *)
RetryRefuseAttempted ==
    /\ callerPc = "retry_reconciled"
    /\ reconcileOutcome = "clean_negative"
    /\ retryObsSidecar = "attempted"
    /\ callerPc' = "idle"
    /\ callerTarget' = "none"
    /\ ResetRetryCtx
    /\ UNCHANGED <<
        binding,
        leadLive, tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget,
        amqInFlight, amqSpawned, amqInbox, everSettledDelivered
       >>

(* 16d. Retry decision: clean negative, but sidecar read returned sidecarErr != nil
 * / DeliveryUncertain -> fail closed and refuse auto-resend
 * (store/hubinbox.go:442-461, hubsend.go:177, 190-191, 204-206). *)
RetryRefuseSidecarError ==
    /\ callerPc = "retry_reconciled"
    /\ reconcileOutcome = "clean_negative"
    /\ (retryObsSidecar = "uncertain" \/ retrySidecarCorrupt)
    /\ callerPc' = "idle"
    /\ callerTarget' = "none"
    /\ ResetRetryCtx
    /\ UNCHANGED <<
        binding,
        leadLive, tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget,
        amqInFlight, amqSpawned, amqInbox, everSettledDelivered
       >>

(* 16e. Retry decision: clean negative, readable sidecar genuinely absent
 * (sidecarErr == nil, DeliveryPending) -> proceed to live AMQ delivery
 * (hubsend.go:204-216). *)
RetryAllowPendingLive ==
    /\ callerPc = "retry_reconciled"
    /\ reconcileOutcome = "clean_negative"
    /\ retryObsSidecar = "absent"
    /\ ~retrySidecarCorrupt
    /\ retryLeadLive
    /\ callerPc' = "ready_to_attempt"
    /\ callerTarget' = currentTarget
    /\ KeepRetryCtx
    /\ UNCHANGED <<
        binding,
        leadLive, tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget,
        amqInFlight, amqSpawned, amqInbox, everSettledDelivered
       >>

(* 16f. Retry decision: clean negative, readable sidecar genuinely absent,
 * but no live lead -> the entry was never sent, and it waits for a live
 * lead: no send (hubsend.go:209-212). 16e and 16f decide on the lead the
 * call read once (lead, leadErr at hubsend.go:132), captured when it
 * reconciled: a departure after that read changes neither. *)
RetryRefuseNoLiveLead ==
    /\ callerPc = "retry_reconciled"
    /\ reconcileOutcome = "clean_negative"
    /\ retryObsSidecar = "absent"
    /\ ~retrySidecarCorrupt
    /\ ~retryLeadLive
    /\ callerPc' = "idle"
    /\ callerTarget' = "none"
    /\ ResetRetryCtx
    /\ UNCHANGED <<
        binding,
        leadLive, tornTail, inboxEntry, accepted, acceptedHashes, sidecar,
        sidecarAttemptedTarget, sidecarCorrupt, currentTarget,
        amqInFlight, amqSpawned, amqInbox, everSettledDelivered
       >>

(* Terminal stuttering action so valid end states never fail NoDeadlock. *)
Done ==
    /\ callerPc = "idle"
    /\ inboxEntry /= "none"
    /\ \A t \in Targets : amqInFlight[t] = 0
    /\ UNCHANGED vars

Next ==
    \/ AppendTornCrash
    \/ CommitOperationBinding
    \/ AppendFirstLive
    \/ RetryConflictBeforeAppend
    \/ RetryConflictRefused
    \/ NoteAttemptMark
    \/ NoteAttemptFail
    \/ ParentCrashBeforeAMQ
    \/ SpawnAMQPost
    \/ ParentCrashDuringAMQ
    \/ AMQChildFailClean
    \/ AMQChildDeliverInboxThenFail
    \/ AMQChildDeliverAndSucceed
    \/ \E t \in Targets : OrphanAMQDeliver(t)
    \/ \E t \in Targets : OrphanAMQFail(t)
    \/ PostFailRecover
    \/ PostFailUncertain
    \/ PostFailCleanNegativeClear
    \/ NoteDeliveryDelivered
    \/ NoteDeliverySidecarFail
    \/ RotateTarget
    \/ LeadDeparts
    \/ LeadRevives
    \/ CorruptSidecar
    \/ RetryReplaySettled
    \/ RetryReconcileFound
    \/ RetryReconcileUncertain
    \/ RetryReconcileCleanNegative
    \/ RetryRecoverFromMailbox
    \/ RetryRefuseUncertain
    \/ RetryRefuseAttempted
    \/ RetryRefuseSidecarError
    \/ RetryAllowPendingLive
    \/ RetryRefuseNoLiveLead
    \/ Done

Spec == Init /\ [][Next]_vars

(* ============================ INVARIANTS ============================ *)

TypeOK ==
    /\ tornTail \in BOOLEAN
    /\ binding \in {"none"} \cup Requests
    /\ inboxEntry \in {"none"} \cup Requests
    /\ accepted \in BOOLEAN
    /\ acceptedHashes \subseteq Requests
    /\ sidecar \in SidecarStates
    /\ sidecarAttemptedTarget \in {"none"} \cup Targets
    /\ sidecarCorrupt \in BOOLEAN
    /\ currentTarget \in Targets
    /\ callerPc \in CallerPcs
    /\ callerTarget \in {"none"} \cup Targets
    /\ reconcileOutcome \in ReconcileOutcomes
    /\ retryObsSidecar \in {"none", "absent", "attempted", "uncertain"}
    /\ retryTrueSidecar \in {"none"} \cup SidecarStates
    /\ retrySidecarCorrupt \in BOOLEAN
    /\ attemptIsRetry \in BOOLEAN
    /\ retryLeadLive \in BOOLEAN
    /\ amqInFlight \in [Targets -> 0..2]
    /\ amqSpawned \in 0..2
    /\ amqInbox \in [Targets -> 0..2]
    /\ everSettledDelivered \in BOOLEAN
    /\ leadLive \in BOOLEAN

(* Invariant 1: No silent drop on accepted write.
 * Once AppendHubInbox syncs an entry and returns accepted, it stays durable in
 * inbox.jsonl across torn-line crashes, repairs, retries, and AMQ failures. *)
NoSilentDropOnAcceptedWrite ==
    accepted => inboxEntry /= "none"

(* Invariant 2: Unique RequestHash per (Hub, Epic, opID) / (Hub, opID).
 * At most one normalized request hash is ever accepted for an op-id scope, and
 * the durable inbox entry never mutates to another request. *)
UniqueRequestHashPerOpScope ==
    /\ Cardinality(acceptedHashes) <= 1
    /\ (inboxEntry /= "none" => acceptedHashes = {inboxEntry})

(* Invariant 2b: The durable operation binding names one request for good,
 * and the inbox entry, when one is appended, is that request: a conflicting
 * retry before the append appends nothing, and a conflicting retry after it
 * (RetryConflictRefused) is refused. *)
OperationBindingIsOneRequest ==
    /\ (inboxEntry /= "none" => binding = inboxEntry)
    /\ (binding /= "none" => acceptedHashes = {} \/ acceptedHashes = {binding})

(* Invariant 3a: Direct guard against unauthorized auto-resend (independent of
 * copy counts). An automatic retry may enter the AMQ send path only after a
 * clean-negative reconciliation of a genuinely absent, readable sidecar — never
 * after an uncertain mailbox scan, an unresolved DeliveryAttempted sidecar, a
 * settled sidecar, or an unreadable/corrupt sidecar error. *)
NoAutoResendWhenAttemptedOrUncertain ==
    callerPc \in {"ready_to_attempt", "attempt_marked", "amq_running"} =>
        /\ reconcileOutcome /= "uncertain"
        /\ (attemptIsRetry =>
                /\ reconcileOutcome = "clean_negative"
                /\ retryTrueSidecar = "absent"
                /\ ~retrySidecarCorrupt)

(* Invariant 3b: No duplicate AMQ delivery or concurrent AMQ children under
 * --op-id. Legitimate retry after a clean AMQ exit + clean-negative
 * ClearHubInboxAttempt may spawn a fresh attempt when in-flight = 0 and
 * delivered = 0, but never concurrently with an orphan child or after delivery. *)
NoDuplicateAMQDelivery ==
    amqInFlight["t1"] + amqInFlight["t2"] + amqInbox["t1"] + amqInbox["t2"] <= 1

(* Invariant 5: Every AMQ.Post spawn (including retries after a clean failure)
 * is guarded by a freshly persisted, readable DeliveryAttempted sidecar whose
 * AttemptedTo matches the caller's target (hubsend.go:213-236). *)
AttemptMarkerPrecedesAMQ ==
    callerPc \in {"attempt_marked", "amq_running"} =>
        /\ sidecar = "attempted"
        /\ ~sidecarCorrupt
        /\ sidecarAttemptedTarget = callerTarget

=============================================================================
