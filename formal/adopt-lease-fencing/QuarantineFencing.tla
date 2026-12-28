------------------------- MODULE QuarantineFencing -------------------------
(***************************************************************************)
(* Formal model of the arrival gate's Quarantine Fencing and Pending       *)
(* Provenance Content-Digest + Write-Once Message-ID Binding protocol      *)
(* (admitMailWithHeld + quarantineFenced + placedAsRead + gatewayEndpoint  *)
(* + lookupProvenance + PendingContentDigest + BindPendingProvenance +     *)
(* CommitProvenance) under concurrent placement moves, departures or       *)
(* replacements, in-place role transitions, sender exit / delivery-unknown *)
(* gaps, forged raw-amq outbox writes, failed commits, read-only lookups,  *)
(* and forged copies carrying copied in-flight tokens.                     *)
(*                                                                         *)
(* Sync commit: 36a31866f4170790bb879a9a7e5fbe915bbc1726                   *)
(* Covered Go files (line anchors at the sync commit):                     *)
(*   - internal/app/gateway.go (gatewayEndpoint L52, judge L130,           *)
(*     judgeMessage L145, decideByProvenance L164, lookupProvenance L179,  *)
(*     contentDigestAt L207, admitMailWithHeld L354, admitCached L444,     *)
(*     admitCacheEntry L461, quarantineFenced L480, placedAsRead L542,     *)
(*     post L618, preparePost L640, sendPending L690,                      *)
(*     pendingContentDigestForPost L756, sentHeaderWithToken L804)         *)
(*   - internal/app/adopt.go (samePlacement L95, commitAdoption L380-682)  *)
(*   - internal/app/join.go (Join L40, takeRole L132)                      *)
(*   - internal/app/lead.go (sessionLead L70, claimLead L86)               *)
(*   - internal/store/identity.go (AcquireLease, ReleaseLease, Moved)      *)
(*   - internal/store/gateway.go (PendingContentDigest, PendProvenance,    *)
(*     BindPendingProvenance, HasPendingProvenance, CommittedProvenance,   *)
(*     CommitProvenance, LookupProvenanceForMessage, PendingProvenanceOf,  *)
(*     PrepareQuarantine, DropQuarantineReason, MoveToQuarantine)          *)
(*   - internal/core/gateway.go (CanExchange L179)                         *)
(*                                                                         *)
(* Admission cache (8032088, ee1a3df): admitCached keeps a message only    *)
(* when its file and committed provenance file are unchanged and           *)
(* decideByProvenance allows it for the reader and links as they are now;  *)
(* anything else is judged in full. It writes no gate state and never      *)
(* quarantines, so it is one way to the kept branch of GateJudgeAndPrepare *)
(* (MHasProvenance /\ AllowedFor on the snapshot), which covers it.        *)
(* Endpoint.OffProject, which refuses a project's ring to an agent that    *)
(* does not hold the project, is read as role is: before the lock for the  *)
(* first judgement and again under it (gatewayEndpoint of the record as it *)
(* is now), so CommitRoleChange stands for a project gained or lost        *)
(* meanwhile.                                                              *)
(* placedAsRead's samePlacement also fences ServerInstance, which this     *)
(* model does not track: Go aborts in more states than PlacedAsRead, and   *)
(* an abort quarantines nothing.                                           *)
(***************************************************************************)

EXTENDS Naturals

NONE == "none"

VARIABLES
    \* Reader agent's live state on disk (modified under LockLifecycle)
    live,             \* BOOLEAN (Lease exists)
    epoch,            \* 1..2 (Lease.Epoch)
    sess,             \* {"epicA", "epicB"} (Place.SessionID & Fence.SessionID)
    fenceGen,         \* 0..1 (Fence.Generation)
    role,             \* {"none", "lead"} (the reader leads its Epic: sessionLead)

    \* Legitimate message M: an OpOperatorRelay directive to epicA's lead addressed to ("epicA", 0)
    msgState,         \* {"absent", "inbox", "quarantined", "drained"}
    reasonFile,       \* BOOLEAN (quarantine/<h>/<id>.json written by PrepareQuarantine)

    \* Pending-to-committed provenance state for message M (store/gateway.go)
    provPending,      \* BOOLEAN: provenance/pending/<tok>.json exists (carries ContentSHA256 = hash(M))
    provBound,        \* {"none", "M", "F"}: write-once CAS provenance/pending/<tok>.id
    provCommitted,    \* BOOLEAN: provenance/<M>.json exists
    provCommittedF,   \* BOOLEAN: provenance/<F>.json exists (catches forged outbox recovery)
    outboxM,          \* BOOLEAN: sender outbox/sent/<M>.md exists (digest = hash(M))
    outboxF,          \* BOOLEAN: attacker raw `amq send --me` wrote outbox/sent/<F>.md (digest # hash(M))
    senderLive,       \* BOOLEAN: sending Env.post process still live (FALSE models deliveredThenKilled / exit)

    \* Concurrent arrival gate for M (Inject / ManagedMail / admitHeld -> admitMailWithHeld -> quarantineFenced)
    gatePC,           \* {"idle", "snapshotted", "prepared", "kept", "aborted_moved", "done"}
    snapLive,         \* rec.Live() captured before LockLifecycle
    snapEpoch,        \* rec.lease.Epoch captured before LockLifecycle
    snapSess,         \* rec.Place.SessionID & rec.Fence.SessionID captured before LockLifecycle
    snapFenceGen,     \* rec.Fence.Generation captured before LockLifecycle
    snapRole,         \* rec.Role captured before LockLifecycle
    preLockRole,      \* reader.Role computed in quarantineFenced BEFORE LockLifecycle

    \* Concurrent forged-copy checks (forged id F # M carrying copied pending token):
    \* 1. Distinct-content forgery (planted 0000-forged or raw amq --me writing outboxF)
    forgedDistinctPC, \* {"idle", "denied", "authenticated"}
    \* 2. Read-only lookup on byte-identical replay (exposed / sentHere / view / trace, claim=FALSE)
    forgedRODone,     \* BOOLEAN: ensures read-only lookup cannot mutate provBound even while unbound
    \* 3. Claiming lookup on byte-identical replay after M is bound/committed (tests split CommitProvenance race)
    forgedReplayPC,   \* {"idle", "read_pending", "denied", "authenticated"}

    \* Ghost flags recording safety violations
    wrongfulQuarantine,      \* TRUE iff MoveToQuarantine moved M when allowed for live endpoint now
    quarantinedAfterMove     \* TRUE iff MoveToQuarantine moved M after placement/binding changed

vars == <<live, epoch, sess, fenceGen, role, msgState, reasonFile,
          provPending, provBound, provCommitted, provCommittedF,
          outboxM, outboxF, senderLive,
          gatePC, snapLive, snapEpoch, snapSess, snapFenceGen, snapRole,
          preLockRole, forgedDistinctPC, forgedRODone, forgedReplayPC,
          wrongfulQuarantine, quarantinedAfterMove>>

-----------------------------------------------------------------------------
(* core.CanExchange for an OpOperatorRelay addressed to ("epicA", 0)       *)
-----------------------------------------------------------------------------

\* Allowed iff Addressed fence ("epicA", 0) matches AND reader is the lead of epicA.
AllowedFor(rSess, rFenceGen, rRole) ==
    /\ rSess = "epicA"
    /\ rFenceGen = 0
    /\ rRole = "lead"

\* internal/app/gateway.go placedAsRead -> internal/app/adopt.go samePlacement
\* Checks Live, Epoch, Place (SessionID), and Fence (SessionID, Generation).
\* Role, Lead, and Hub are verified via e.gatewayEndpoint(now) under LockLifecycle.
PlacedAsRead ==
    IF snapLive
    THEN live /\ epoch = snapEpoch /\ sess = snapSess /\ fenceGen = snapFenceGen
    ELSE ~live /\ sess = snapSess /\ fenceGen = snapFenceGen

\* Whether M's provenance resolves right now: committed provenance/<M>.json, or
\* active pending/<tok>.json (whose ContentSHA256 matches M) not bound to another id.
MHasProvenance ==
    provCommitted \/ (provPending /\ (provBound = NONE \/ provBound = "M"))

-----------------------------------------------------------------------------
(* Initial state                                                           *)
-----------------------------------------------------------------------------

Init ==
    /\ live = TRUE
    /\ epoch = 1
    /\ sess = "epicA"
    /\ fenceGen = 0
    /\ role = "none"
    /\ msgState = "absent"
    /\ reasonFile = FALSE
    /\ provPending = FALSE
    /\ provBound = NONE
    /\ provCommitted = FALSE
    /\ provCommittedF = FALSE
    /\ outboxM = FALSE
    /\ outboxF = FALSE
    /\ senderLive = TRUE
    /\ gatePC = "idle"
    /\ snapLive = TRUE
    /\ snapEpoch = 1
    /\ snapSess = "epicA"
    /\ snapFenceGen = 0
    /\ snapRole = "none"
    /\ preLockRole = "none"
    /\ forgedDistinctPC = "idle"
    /\ forgedRODone = FALSE
    /\ forgedReplayPC = "idle"
    /\ wrongfulQuarantine = FALSE
    /\ quarantinedAfterMove = FALSE

-----------------------------------------------------------------------------
(* Actions (each indivisible step maps 1-to-1 to Go code)                  *)
-----------------------------------------------------------------------------

\* Caller (injectLeased, ManagedMail, or admitHeld) reads rec := e.agentOf(h)
\* without holding LockLifecycle.
GateReadSnapshot ==
    /\ gatePC = "idle"
    /\ gatePC' = "snapshotted"
    /\ snapLive' = live
    /\ snapEpoch' = epoch
    /\ snapSess' = sess
    /\ snapFenceGen' = fenceGen
    /\ snapRole' = role
    /\ UNCHANGED <<live, epoch, sess, fenceGen, role, msgState, reasonFile,
                   provPending, provBound, provCommitted, provCommittedF,
                   outboxM, outboxF, senderLive,
                   preLockRole, forgedDistinctPC, forgedRODone, forgedReplayPC,
                   wrongfulQuarantine, quarantinedAfterMove>>

\* Repeated commitAdoption or takeRole under LockLifecycle: makes the reader
\* epicA's lead (claimLead) while AcquireLease keeps the same Epoch, Place, and Fence.
CommitRoleChange ==
    /\ live
    /\ role = "none"
    /\ role' = "lead"
    /\ UNCHANGED <<live, epoch, sess, fenceGen, msgState, reasonFile,
                   provPending, provBound, provCommitted, provCommittedF,
                   outboxM, outboxF, senderLive,
                   gatePC, snapLive, snapEpoch, snapSess, snapFenceGen, snapRole,
                   preLockRole, forgedDistinctPC, forgedRODone, forgedReplayPC,
                   wrongfulQuarantine, quarantinedAfterMove>>

\* Env.post (gateway.go: preparePost pends pending/<tok>.json with ContentSHA256 =
\* hash(M), then sendPending's amq delivers M to inbox/new before
\* outbox/sent/<M>.md is written). The split leaves a pended token with no
\* message yet; this step makes both at once, as before the split.
\* Allowed only once reader's live endpoint is the lead in ("epicA", 0).
OperatorRelay ==
    /\ msgState = "absent"
    /\ AllowedFor(sess, fenceGen, role)
    /\ msgState' = "inbox"
    /\ provPending' = TRUE
    /\ UNCHANGED <<live, epoch, sess, fenceGen, role, reasonFile,
                   provBound, provCommitted, provCommittedF,
                   outboxM, outboxF, senderLive,
                   gatePC, snapLive, snapEpoch, snapSess, snapFenceGen, snapRole,
                   preLockRole, forgedDistinctPC, forgedRODone, forgedReplayPC,
                   wrongfulQuarantine, quarantinedAfterMove>>

\* amq writes sender outbox/sent/<M>.md after delivering inbox/new/<M>.md (while sender is live).
WriteOutboxM ==
    /\ msgState # "absent"
    /\ senderLive
    /\ ~outboxM
    /\ outboxM' = TRUE
    /\ UNCHANGED <<live, epoch, sess, fenceGen, role, msgState, reasonFile,
                   provPending, provBound, provCommitted, provCommittedF,
                   outboxF, senderLive,
                   gatePC, snapLive, snapEpoch, snapSess, snapFenceGen, snapRole,
                   preLockRole, forgedDistinctPC, forgedRODone, forgedReplayPC,
                   wrongfulQuarantine, quarantinedAfterMove>>

\* Attacker copies token from inbox/new and runs raw `amq send --me <sender>`,
\* writing forged copy F (with distinct content hash(F) # hash(M)) into the
\* sender's outbox/sent (S1-1 attack vector, possible whether sender is live or gone).
WriteOutboxF ==
    /\ msgState # "absent"
    /\ ~outboxF
    /\ outboxF' = TRUE
    /\ UNCHANGED <<live, epoch, sess, fenceGen, role, msgState, reasonFile,
                   provPending, provBound, provCommitted, provCommittedF,
                   outboxM, senderLive,
                   gatePC, snapLive, snapEpoch, snapSess, snapFenceGen, snapRole,
                   preLockRole, forgedDistinctPC, forgedRODone, forgedReplayPC,
                   wrongfulQuarantine, quarantinedAfterMove>>

\* Sending Env.post process exits / is killed after delivering M (deliveredThenKilled,
\* or grace expires): pending/<tok>.json stays on disk with no further Env.post steps.
SenderGone ==
    /\ msgState # "absent"
    /\ senderLive
    /\ senderLive' = FALSE
    /\ UNCHANGED <<live, epoch, sess, fenceGen, role, msgState, reasonFile,
                   provPending, provBound, provCommitted, provCommittedF,
                   outboxM, outboxF,
                   gatePC, snapLive, snapEpoch, snapSess, snapFenceGen, snapRole,
                   preLockRole, forgedDistinctPC, forgedRODone, forgedReplayPC,
                   wrongfulQuarantine, quarantinedAfterMove>>

\* Env.post post-failure outbox recovery (sendPending -> sentHeaderWithToken, gateway.go:697,804):
\* scans sender outbox/sent requiring matching ContentSHA256 = hash(M), so outboxF
\* (hash(F) # hash(M)) is skipped while outboxM recovers M and write-once binds it.
PostRecoverFromOutbox ==
    /\ msgState # "absent"
    /\ provPending
    /\ ~provCommitted
    /\ senderLive
    /\ outboxM \/ outboxF
    /\ IF outboxM /\ provBound = NONE THEN provBound' = "M" ELSE UNCHANGED provBound
    /\ UNCHANGED <<live, epoch, sess, fenceGen, role, msgState, reasonFile,
                   provPending, provCommitted, provCommittedF,
                   outboxM, outboxF, senderLive,
                   gatePC, snapLive, snapEpoch, snapSess, snapFenceGen, snapRole,
                   preLockRole, forgedDistinctPC, forgedRODone, forgedReplayPC,
                   wrongfulQuarantine, quarantinedAfterMove>>

\* Env.post BindPendingProvenance(tok, M): strict write-once CAS hardlink on
\* pending/<tok>.id (idempotent for M; refuses to overwrite if already bound to
\* another id; models CommitProvenance failing after bind as well).
PostBindPending ==
    /\ msgState # "absent"
    /\ provPending
    /\ senderLive
    /\ provBound = NONE
    /\ provBound' = "M"
    /\ UNCHANGED <<live, epoch, sess, fenceGen, role, msgState, reasonFile,
                   provPending, provCommitted, provCommittedF,
                   outboxM, outboxF, senderLive,
                   gatePC, snapLive, snapEpoch, snapSess, snapFenceGen, snapRole,
                   preLockRole, forgedDistinctPC, forgedRODone, forgedReplayPC,
                   wrongfulQuarantine, quarantinedAfterMove>>

\* CommitProvenance step 1+2 (store/gateway.go): write-once binds pending/<tok>.id
\* (if unbound) and atomically writes committed provenance/<M>.json.
CommitWriteProvenance ==
    /\ msgState # "absent"
    /\ senderLive
    /\ ~provCommitted
    /\ provCommitted' = TRUE
    /\ IF provPending /\ provBound = NONE THEN provBound' = "M" ELSE UNCHANGED provBound
    /\ UNCHANGED <<live, epoch, sess, fenceGen, role, msgState, reasonFile,
                   provPending, provCommittedF, outboxM, outboxF, senderLive,
                   gatePC, snapLive, snapEpoch, snapSess, snapFenceGen, snapRole,
                   preLockRole, forgedDistinctPC, forgedRODone, forgedReplayPC,
                   wrongfulQuarantine, quarantinedAfterMove>>

\* CommitProvenance step 3: removes pending/<tok>.json after committed provenance exists.
CommitRemovePendingJSON ==
    /\ provCommitted
    /\ senderLive
    /\ provPending
    /\ provPending' = FALSE
    /\ UNCHANGED <<live, epoch, sess, fenceGen, role, msgState, reasonFile,
                   provBound, provCommitted, provCommittedF,
                   outboxM, outboxF, senderLive,
                   gatePC, snapLive, snapEpoch, snapSess, snapFenceGen, snapRole,
                   preLockRole, forgedDistinctPC, forgedRODone, forgedReplayPC,
                   wrongfulQuarantine, quarantinedAfterMove>>

\* CommitProvenance step 4: removes pending/<tok>.id only after pending/<tok>.json is gone.
CommitRemovePendingBind ==
    /\ provCommitted
    /\ senderLive
    /\ ~provPending
    /\ provBound # NONE
    /\ provBound' = NONE
    /\ UNCHANGED <<live, epoch, sess, fenceGen, role, msgState, reasonFile,
                   provPending, provCommitted, provCommittedF,
                   outboxM, outboxF, senderLive,
                   gatePC, snapLive, snapEpoch, snapSess, snapFenceGen, snapRole,
                   preLockRole, forgedDistinctPC, forgedRODone, forgedReplayPC,
                   wrongfulQuarantine, quarantinedAfterMove>>

\* Store.Moved (identity.go, under LockLifecycle): moves reader to epicB, bumps Fence.Generation.
MoveReader ==
    /\ live
    /\ sess = "epicA"
    /\ fenceGen = 0
    /\ sess' = "epicB"
    /\ fenceGen' = 1
    /\ UNCHANGED <<live, epoch, role, msgState, reasonFile,
                   provPending, provBound, provCommitted, provCommittedF,
                   outboxM, outboxF, senderLive,
                   gatePC, snapLive, snapEpoch, snapSess, snapFenceGen, snapRole,
                   preLockRole, forgedDistinctPC, forgedRODone, forgedReplayPC,
                   wrongfulQuarantine, quarantinedAfterMove>>

\* ReleaseLease or replacement AcquireLease under LockLifecycle.
ReplaceOrDepartReader ==
    /\ live
    /\ epoch = 1
    /\ \/ (live' = FALSE /\ UNCHANGED epoch)
       \/ (epoch' = 2 /\ UNCHANGED live)
    /\ UNCHANGED <<sess, fenceGen, role, msgState, reasonFile,
                   provPending, provBound, provCommitted, provCommittedF,
                   outboxM, outboxF, senderLive,
                   gatePC, snapLive, snapEpoch, snapSess, snapFenceGen, snapRole,
                   preLockRole, forgedDistinctPC, forgedRODone, forgedReplayPC,
                   wrongfulQuarantine, quarantinedAfterMove>>

\* Reader drains its own unread message concurrently once M has valid provenance.
ReaderDrainInbox ==
    /\ msgState = "inbox"
    /\ live
    /\ MHasProvenance
    /\ AllowedFor(sess, fenceGen, role)
    /\ msgState' = "drained"
    /\ UNCHANGED <<live, epoch, sess, fenceGen, role, reasonFile,
                   provPending, provBound, provCommitted, provCommittedF,
                   outboxM, outboxF, senderLive,
                   gatePC, snapLive, snapEpoch, snapSess, snapFenceGen, snapRole,
                   preLockRole, forgedDistinctPC, forgedRODone, forgedReplayPC,
                   wrongfulQuarantine, quarantinedAfterMove>>

\* Distinct-content forged copy F # M (planted 0000-forged or raw amq --me
\* writing outboxF) evaluated by Env.lookupProvenance -> LookupProvenanceForMessage:
\* checks CommittedProvenance(F) first, then PendingContentDigest match against
\* pending/<tok>.json's ContentSHA256 BEFORE any claimPendingBinding call.
\* Because hash(F) # hash(M), pending lookup rejects F without mutating provBound
\* regardless of outboxM, outboxF, senderLive, or provBound.
ForgedDistinctCheck ==
    /\ msgState # "absent"
    /\ forgedDistinctPC = "idle"
    /\ IF provCommittedF THEN
          forgedDistinctPC' = "authenticated"
       ELSE
          \* PendingContentDigest mismatch fails closed before claimPendingBinding.
          forgedDistinctPC' = "denied"
    /\ UNCHANGED <<live, epoch, sess, fenceGen, role, msgState, reasonFile,
                   provPending, provBound, provCommitted, provCommittedF,
                   outboxM, outboxF, senderLive,
                   gatePC, snapLive, snapEpoch, snapSess, snapFenceGen, snapRole,
                   preLockRole, forgedRODone, forgedReplayPC,
                   wrongfulQuarantine, quarantinedAfterMove>>

\* Read-only lookup (exposed / sentHere / view.provenanceOf / trace.maySeeParty /
\* pendingReminderInFlight) on a byte-identical forged copy F_same # M passes
\* claim=FALSE: even while provBound = NONE and ~senderLive, it NEVER writes
\* pending/<tok>.id.
ForgedReplayReadOnly ==
    /\ msgState # "absent"
    /\ ~forgedRODone
    /\ forgedRODone' = TRUE
    /\ UNCHANGED <<live, epoch, sess, fenceGen, role, msgState, reasonFile,
                   provPending, provBound, provCommitted, provCommittedF,
                   outboxM, outboxF, senderLive,
                   gatePC, snapLive, snapEpoch, snapSess, snapFenceGen, snapRole,
                   preLockRole, forgedDistinctPC, forgedReplayPC,
                   wrongfulQuarantine, quarantinedAfterMove>>

\* Claiming lookup (admit, claim=TRUE) on a byte-identical forged copy F_same # M
\* after M is bound or committed — Step 1: read pending/<tok>.json (lookupPending).
\* Explicit model assumption (S1-6): a same-content copy (matching subject,
\* thread, and body, including one differing only in non-digested header fields
\* such as kind/priority/notify/refs/labels) cannot be judged before M while
\* unbound — raw-amq timestamp IDs sort after M, and planting an earlier
\* filename requires direct filesystem write access (which already allows
\* writing provenance/<id>.json directly, outside the gateway threat model).
ForgedReplayReadPending ==
    /\ msgState # "absent"
    /\ forgedReplayPC = "idle"
    /\ (provBound = "M" \/ provCommitted)
    /\ IF ~provPending THEN
          forgedReplayPC' = "denied"
       ELSE
          forgedReplayPC' = "read_pending"
    /\ UNCHANGED <<live, epoch, sess, fenceGen, role, msgState, reasonFile,
                   provPending, provBound, provCommitted, provCommittedF,
                   outboxM, outboxF, senderLive,
                   gatePC, snapLive, snapEpoch, snapSess, snapFenceGen, snapRole,
                   preLockRole, forgedDistinctPC, forgedRODone,
                   wrongfulQuarantine, quarantinedAfterMove>>

\* Claiming lookup on byte-identical F_same # M — Step 2 (claimPendingBinding):
\* Even if CommitRemovePendingJSON + CommitRemovePendingBind raced between step 1
\* and step 2, claimPendingBinding re-checks os.Stat(pending/<tok>.json) (provPending)
\* and rejects F_same whenever ~provPending or provBound # "F".
ForgedReplayClaimOrReject ==
    /\ forgedReplayPC = "read_pending"
    /\ IF ~provPending THEN
          \* Delayed reader after CommitRemovePendingJSON drops any late link and fails closed.
          /\ forgedReplayPC' = "denied"
          /\ UNCHANGED provBound
       ELSE IF provBound = NONE THEN
          /\ provBound' = "F"
          /\ forgedReplayPC' = "authenticated"
       ELSE IF provBound = "F" THEN
          /\ forgedReplayPC' = "authenticated"
          /\ UNCHANGED provBound
       ELSE
          /\ forgedReplayPC' = "denied"
          /\ UNCHANGED provBound
    /\ UNCHANGED <<live, epoch, sess, fenceGen, role, msgState, reasonFile,
                   provPending, provCommitted, provCommittedF,
                   outboxM, outboxF, senderLive,
                   gatePC, snapLive, snapEpoch, snapSess, snapFenceGen, snapRole,
                   preLockRole, forgedDistinctPC, forgedRODone,
                   wrongfulQuarantine, quarantinedAfterMove>>

\* admitMailWithHeld: no unread message in inbox -> returns immediately without lock.
GateEmptyInbox ==
    /\ gatePC = "snapshotted"
    /\ msgState \in {"absent", "drained"}
    /\ gatePC' = "done"
    /\ UNCHANGED <<live, epoch, sess, fenceGen, role, msgState, reasonFile,
                   provPending, provBound, provCommitted, provCommittedF,
                   outboxM, outboxF, senderLive,
                   snapLive, snapEpoch, snapSess, snapFenceGen, snapRole,
                   preLockRole, forgedDistinctPC, forgedRODone, forgedReplayPC,
                   wrongfulQuarantine, quarantinedAfterMove>>

\* admitMailWithHeld + quarantineFenced pre-lock half:
\* Computes reader := e.gatewayEndpoint(rec) from caller's rec snapshot, keeps
\* a cached admission (admitCached: committed provenance, allowed now) or runs
\* e.judge(..., claim=TRUE) which verifies ContentSHA256 and write-once claims
\* provBound = "M" if pending and unbound, and on denial writes PrepareQuarantine.
GateJudgeAndPrepare ==
    /\ gatePC = "snapshotted"
    /\ msgState = "inbox"
    /\ preLockRole' = snapRole
    /\ IF provPending /\ ~provCommitted /\ provBound = NONE
       THEN provBound' = "M"
       ELSE UNCHANGED provBound
    /\ IF MHasProvenance /\ AllowedFor(snapSess, snapFenceGen, snapRole) THEN
          /\ gatePC' = "kept"
          /\ UNCHANGED reasonFile
       ELSE
          /\ reasonFile' = TRUE
          /\ gatePC' = "prepared"
    /\ UNCHANGED <<live, epoch, sess, fenceGen, role, msgState,
                   provPending, provCommitted, provCommittedF,
                   outboxM, outboxF, senderLive,
                   snapLive, snapEpoch, snapSess, snapFenceGen, snapRole,
                   forgedDistinctPC, forgedRODone, forgedReplayPC,
                   wrongfulQuarantine, quarantinedAfterMove>>

\* quarantineFenced locked half (UNDER LockLifecycle):
\* 1. Reads live now := e.agentOf(rec.Handle) and checks placedAsRead(now, rec).
\* 2. Recomputes liveReader := e.gatewayEndpoint(now) and re-judges with e.judge(..., claim=TRUE).
\* 3. If allowed -> drops reason and keeps M.
\* 4. Otherwise refreshes reason if changed and calls MoveToQuarantine.
GateCommitQuarantine ==
    /\ gatePC = "prepared"
    /\ IF ~PlacedAsRead THEN
          /\ reasonFile' = FALSE
          /\ gatePC' = "aborted_moved"
          /\ UNCHANGED <<live, epoch, sess, fenceGen, role, msgState,
                         provPending, provBound, provCommitted, provCommittedF,
                         outboxM, outboxF, senderLive,
                         snapLive, snapEpoch, snapSess, snapFenceGen, snapRole,
                         preLockRole, forgedDistinctPC, forgedRODone, forgedReplayPC,
                         wrongfulQuarantine, quarantinedAfterMove>>
       ELSE
          /\ IF provPending /\ ~provCommitted /\ provBound = NONE
             THEN provBound' = "M"
             ELSE UNCHANGED provBound
          /\ IF MHasProvenance /\ AllowedFor(sess, fenceGen, role) THEN
                /\ reasonFile' = FALSE
                /\ gatePC' = "kept"
                /\ UNCHANGED <<msgState, wrongfulQuarantine, quarantinedAfterMove>>
             ELSE
                /\ IF msgState = "inbox" THEN
                      /\ msgState' = "quarantined"
                      /\ UNCHANGED reasonFile
                      /\ wrongfulQuarantine' = (wrongfulQuarantine \/ AllowedFor(sess, fenceGen, role))
                      /\ quarantinedAfterMove' = (quarantinedAfterMove \/ ~PlacedAsRead)
                   ELSE
                      /\ reasonFile' = FALSE
                      /\ UNCHANGED <<msgState, wrongfulQuarantine, quarantinedAfterMove>>
                /\ gatePC' = "done"
          /\ UNCHANGED <<live, epoch, sess, fenceGen, role,
                         provPending, provCommitted, provCommittedF,
                         outboxM, outboxF, senderLive,
                         snapLive, snapEpoch, snapSess, snapFenceGen, snapRole,
                         preLockRole, forgedDistinctPC, forgedRODone, forgedReplayPC>>

Done ==
    /\ gatePC \in {"kept", "aborted_moved", "done"}
    /\ (msgState = "absent" \/ (forgedDistinctPC \in {"denied", "authenticated"} /\ forgedReplayPC \in {"idle", "denied", "authenticated"}))
    /\ UNCHANGED vars

Next ==
    \/ GateReadSnapshot
    \/ CommitRoleChange
    \/ OperatorRelay
    \/ WriteOutboxM
    \/ WriteOutboxF
    \/ SenderGone
    \/ PostRecoverFromOutbox
    \/ PostBindPending
    \/ CommitWriteProvenance
    \/ CommitRemovePendingJSON
    \/ CommitRemovePendingBind
    \/ MoveReader
    \/ ReplaceOrDepartReader
    \/ ReaderDrainInbox
    \/ ForgedDistinctCheck
    \/ ForgedReplayReadOnly
    \/ ForgedReplayReadPending
    \/ ForgedReplayClaimOrReject
    \/ GateEmptyInbox
    \/ GateJudgeAndPrepare
    \/ GateCommitQuarantine
    \/ Done

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
(* Safety Invariants                                                       *)
-----------------------------------------------------------------------------

\* Core Quarantine Fencing promise:
\* Legitimate message M is NEVER permanently quarantined when CanExchange allows
\* it for the reader's live endpoint under LockLifecycle (even across sender
\* exit, forged raw-amq outbox writes, or concurrent CommitProvenance).
NoWrongfulQuarantine == ~wrongfulQuarantine

\* A gate whose reader moved or changed binding/epoch never quarantines.
NoQuarantineAfterMoveOrReplace == ~quarantinedAfterMove

\* Every quarantined .md file has its prepared .json reason beside it.
NoQuarantineWithoutReason == (msgState = "quarantined") => reasonFile

\* An aborted or kept gate drops its prepared reason file (no orphan .json).
NoOrphanReasonAfterAbortOrKeep ==
    (gatePC \in {"aborted_moved", "kept"}) => ~reasonFile

\* OWL-12: Neither a distinct-content forged copy (even with raw-amq outboxF
\* and dead sender) nor a post-bind byte-identical replay (even across split
\* CommitProvenance deletion steps) ever authenticates via pending provenance.
NoForgedPendingAuth ==
    forgedDistinctPC # "authenticated" /\ forgedReplayPC # "authenticated"

\* OWL-12 (S1-1 / S1-3): Pending provenance for delivered M is never hijacked
\* by a forged copy F (no provBound = "F", no committed provenance for F, and M
\* stays provably authenticatable while provPending holds).
LegitPendingNotHijacked ==
    /\ provBound # "F"
    /\ ~provCommittedF
    /\ (msgState = "inbox" /\ provPending) => MHasProvenance

=============================================================================
