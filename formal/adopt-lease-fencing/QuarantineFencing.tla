------------------------- MODULE QuarantineFencing -------------------------
(***************************************************************************)
(* Formal model of the arrival gate's Quarantine Fencing and Pending       *)
(* Provenance Message-ID Binding protocol (admitMailWithHeld +             *)
(* quarantineFenced + placedAsRead + gatewayEndpoint + lookupProvenance +  *)
(* pendingSendInFlight + CommitProvenance) under concurrent placement      *)
(* moves, departures/replacements, in-place role transitions, pre-outbox   *)
(* delivery gaps, failed commits, and forged copies with copied tokens.    *)
(*                                                                         *)
(* Sync commit: 819b96c31ebab580076e6a7f88fb1bd44cebe33b (OWL-12)          *)
(* Covered Go files:                                                       *)
(*   - internal/app/gateway.go (gatewayEndpoint L49, judge L126,           *)
(*     lookupProvenance L157, pendingProvenance L179, pendingSendInFlight  *)
(*     L207, admitMailWithHeld L340, quarantineFenced L419, placedAsRead   *)
(*     L487, post L574)                                                    *)
(*   - internal/app/adopt.go (samePlacement L95, commitAdoption L395-530)  *)
(*   - internal/store/identity.go (AcquireLease, ReleaseLease, Moved)      *)
(*   - internal/store/gateway.go (PendProvenance, BindPendingProvenance,   *)
(*     UnboundPendingProvenance, CommitProvenance, LookupProvenance,       *)
(*     PendingProvenanceOf, PrepareQuarantine, DropQuarantineReason,       *)
(*     MoveToQuarantine)                                                   *)
(*   - internal/core/gateway.go (CanExchange L160)                         *)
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
    provPending,      \* BOOLEAN: provenance/pending/<tok>.json exists
    provBound,        \* {"none", "M", "F"}: provenance/pending/<tok>.id
    provCommitted,    \* BOOLEAN: provenance/<M>.json exists
    outboxM,          \* BOOLEAN: sender outbox/sent/<M>.md exists

    \* Concurrent arrival gate for M (Inject / ManagedMail / admitHeld -> admitMailWithHeld -> quarantineFenced)
    gatePC,           \* {"idle", "snapshotted", "prepared", "held", "kept", "aborted_moved", "done"}
    snapLive,         \* rec.Live() captured before LockLifecycle
    snapEpoch,        \* rec.lease.Epoch captured before LockLifecycle
    snapSess,         \* rec.Place.SessionID & rec.Fence.SessionID captured before LockLifecycle
    snapFenceGen,     \* rec.Fence.Generation captured before LockLifecycle
    snapRole,         \* rec.Role captured before LockLifecycle
    preLockRole,      \* reader.Role computed in quarantineFenced BEFORE LockLifecycle

    \* Concurrent forged-copy check (forged id F # M carrying copied pending token)
    forgedPC,         \* {"idle", "read_pending", "denied", "authenticated"}

    \* Ghost flags recording safety violations
    wrongfulQuarantine,      \* TRUE iff MoveToQuarantine moved M when allowed for live endpoint now
    quarantinedAfterMove     \* TRUE iff MoveToQuarantine moved M after placement/binding changed

vars == <<live, epoch, sess, fenceGen, role, msgState, reasonFile,
          provPending, provBound, provCommitted, outboxM,
          gatePC, snapLive, snapEpoch, snapSess, snapFenceGen, snapRole,
          preLockRole, forgedPC, wrongfulQuarantine, quarantinedAfterMove>>

-----------------------------------------------------------------------------
(* core.CanExchange for an OpOperatorRelay addressed to ("epicA", 0)    *)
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

\* Whether M's provenance resolves right now (committed, or pending bound to M / anchorable from outboxM).
MHasProvenance ==
    provCommitted \/ (provPending /\ (provBound = "M" \/ outboxM))

\* Whether M is in the pre-outbox unbound live-sender window (pendingSendInFlight holds M unread).
MPreOutboxHeld ==
    ~provCommitted /\ provPending /\ provBound = NONE /\ ~outboxM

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
    /\ outboxM = FALSE
    /\ gatePC = "idle"
    /\ snapLive = TRUE
    /\ snapEpoch = 1
    /\ snapSess = "epicA"
    /\ snapFenceGen = 0
    /\ snapRole = "none"
    /\ preLockRole = "none"
    /\ forgedPC = "idle"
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
                   provPending, provBound, provCommitted, outboxM,
                   preLockRole, forgedPC, wrongfulQuarantine, quarantinedAfterMove>>

\* Repeated commitAdoption or takeRole under LockLifecycle: makes the reader
\* epicA's lead (claimLead) while AcquireLease keeps the same Epoch, Place, and Fence.
CommitRoleChange ==
    /\ live
    /\ role = "none"
    /\ role' = "lead"
    /\ UNCHANGED <<live, epoch, sess, fenceGen, msgState, reasonFile,
                   provPending, provBound, provCommitted, outboxM,
                   gatePC, snapLive, snapEpoch, snapSess, snapFenceGen, snapRole,
                   preLockRole, forgedPC, wrongfulQuarantine, quarantinedAfterMove>>

\* Env.post (gateway.go): writes pending/<tok>.json and amq delivers M to inbox/new
\* (before outbox/sent/<M>.md is written). Allowed only once reader's live endpoint
\* is the lead in ("epicA", 0).
OperatorRelay ==
    /\ msgState = "absent"
    /\ AllowedFor(sess, fenceGen, role)
    /\ msgState' = "inbox"
    /\ provPending' = TRUE
    /\ UNCHANGED <<live, epoch, sess, fenceGen, role, reasonFile,
                   provBound, provCommitted, outboxM,
                   gatePC, snapLive, snapEpoch, snapSess, snapFenceGen, snapRole,
                   preLockRole, forgedPC, wrongfulQuarantine, quarantinedAfterMove>>

\* amq writes sender outbox/sent/<M>.md after delivering inbox/new/<M>.md.
WriteOutbox ==
    /\ msgState # "absent"
    /\ ~outboxM
    /\ outboxM' = TRUE
    /\ UNCHANGED <<live, epoch, sess, fenceGen, role, msgState, reasonFile,
                   provPending, provBound, provCommitted,
                   gatePC, snapLive, snapEpoch, snapSess, snapFenceGen, snapRole,
                   preLockRole, forgedPC, wrongfulQuarantine, quarantinedAfterMove>>

\* Env.post BindPendingProvenance(tok, M): authoritatively binds pending/<tok>.id = M
\* before CommitProvenance (also models CommitProvenance failing after bind).
PostBindPending ==
    /\ msgState # "absent"
    /\ provPending
    /\ provBound # "M"
    /\ provBound' = "M"
    /\ UNCHANGED <<live, epoch, sess, fenceGen, role, msgState, reasonFile,
                   provPending, provCommitted, outboxM,
                   gatePC, snapLive, snapEpoch, snapSess, snapFenceGen, snapRole,
                   preLockRole, forgedPC, wrongfulQuarantine, quarantinedAfterMove>>

\* CommitProvenance step 1+2 (store/gateway.go): binds pending/<tok>.id = M and
\* atomically writes committed provenance/<M>.json.
CommitWriteProvenance ==
    /\ msgState # "absent"
    /\ ~provCommitted
    /\ provCommitted' = TRUE
    /\ IF provPending THEN provBound' = "M" ELSE UNCHANGED provBound
    /\ UNCHANGED <<live, epoch, sess, fenceGen, role, msgState, reasonFile,
                   provPending, outboxM,
                   gatePC, snapLive, snapEpoch, snapSess, snapFenceGen, snapRole,
                   preLockRole, forgedPC, wrongfulQuarantine, quarantinedAfterMove>>

\* CommitProvenance step 3: removes pending/<tok>.json after committed provenance exists.
CommitRemovePendingJSON ==
    /\ provCommitted
    /\ provPending
    /\ provPending' = FALSE
    /\ UNCHANGED <<live, epoch, sess, fenceGen, role, msgState, reasonFile,
                   provBound, provCommitted, outboxM,
                   gatePC, snapLive, snapEpoch, snapSess, snapFenceGen, snapRole,
                   preLockRole, forgedPC, wrongfulQuarantine, quarantinedAfterMove>>

\* CommitProvenance step 4: removes pending/<tok>.id only after pending/<tok>.json is gone.
CommitRemovePendingBind ==
    /\ provCommitted
    /\ ~provPending
    /\ provBound # NONE
    /\ provBound' = NONE
    /\ UNCHANGED <<live, epoch, sess, fenceGen, role, msgState, reasonFile,
                   provPending, provCommitted, outboxM,
                   gatePC, snapLive, snapEpoch, snapSess, snapFenceGen, snapRole,
                   preLockRole, forgedPC, wrongfulQuarantine, quarantinedAfterMove>>

\* Store.Moved (identity.go, under LockLifecycle): moves reader to epicB, bumps Fence.Generation.
MoveReader ==
    /\ live
    /\ sess = "epicA"
    /\ fenceGen = 0
    /\ sess' = "epicB"
    /\ fenceGen' = 1
    /\ UNCHANGED <<live, epoch, role, msgState, reasonFile,
                   provPending, provBound, provCommitted, outboxM,
                   gatePC, snapLive, snapEpoch, snapSess, snapFenceGen, snapRole,
                   preLockRole, forgedPC, wrongfulQuarantine, quarantinedAfterMove>>

\* ReleaseLease or replacement AcquireLease under LockLifecycle.
ReplaceOrDepartReader ==
    /\ live
    /\ epoch = 1
    /\ \/ (live' = FALSE /\ UNCHANGED epoch)
       \/ (epoch' = 2 /\ UNCHANGED live)
    /\ UNCHANGED <<sess, fenceGen, role, msgState, reasonFile,
                   provPending, provBound, provCommitted, outboxM,
                   gatePC, snapLive, snapEpoch, snapSess, snapFenceGen, snapRole,
                   preLockRole, forgedPC, wrongfulQuarantine, quarantinedAfterMove>>

\* Reader drains its own unread message concurrently once M has settled provenance.
ReaderDrainInbox ==
    /\ msgState = "inbox"
    /\ live
    /\ MHasProvenance
    /\ AllowedFor(sess, fenceGen, role)
    /\ msgState' = "drained"
    /\ UNCHANGED <<live, epoch, sess, fenceGen, role, reasonFile,
                   provPending, provBound, provCommitted, outboxM,
                   gatePC, snapLive, snapEpoch, snapSess, snapFenceGen, snapRole,
                   preLockRole, forgedPC, wrongfulQuarantine, quarantinedAfterMove>>

\* Forged copy F # M lookup step 1 (Env.lookupProvenance):
\* Runs bindPendingFromOutbox (anchoring provBound' = "M" if outboxM exists),
\* refuses to auto-claim while live sender is pre-outbox unbound, and otherwise
\* reads pending/<tok>.json before claiming.
ForgedReadPending ==
    /\ msgState # "absent"
    /\ forgedPC = "idle"
    /\ IF ~provPending THEN
          /\ forgedPC' = "denied"
          /\ UNCHANGED provBound
       ELSE IF outboxM /\ provBound = NONE THEN
          /\ provBound' = "M"
          /\ forgedPC' = "read_pending"
       ELSE IF provBound = NONE THEN
          \* Live sender is in flight pre-outbox: lookupProvenance returns ok=false
          \* without auto-claiming (admit holds instead of binding F).
          /\ forgedPC' = "denied"
          /\ UNCHANGED provBound
       ELSE
          /\ forgedPC' = "read_pending"
          /\ UNCHANGED provBound
    /\ UNCHANGED <<live, epoch, sess, fenceGen, role, msgState, reasonFile,
                   provPending, provCommitted, outboxM,
                   gatePC, snapLive, snapEpoch, snapSess, snapFenceGen, snapRole,
                   preLockRole, wrongfulQuarantine, quarantinedAfterMove>>

\* Forged copy F # M lookup step 2 (Store.claimPendingBinding):
\* Even if CommitRemovePendingJSON + CommitRemovePendingBind raced between step 1
\* and step 2, claimPendingBinding re-checks os.Stat(pending/<tok>.json) (provPending)
\* and rejects F whenever provPending is FALSE or provBound # "F".
ForgedClaimOrReject ==
    /\ forgedPC = "read_pending"
    /\ IF ~provPending THEN
          \* Delayed reader after CommitRemovePendingJSON drops any late link and fails closed.
          /\ forgedPC' = "denied"
          /\ UNCHANGED provBound
       ELSE IF provBound = NONE THEN
          /\ provBound' = "F"
          /\ forgedPC' = "authenticated"
       ELSE IF provBound = "F" THEN
          /\ forgedPC' = "authenticated"
          /\ UNCHANGED provBound
       ELSE
          /\ forgedPC' = "denied"
          /\ UNCHANGED provBound
    /\ UNCHANGED <<live, epoch, sess, fenceGen, role, msgState, reasonFile,
                   provPending, provCommitted, outboxM,
                   gatePC, snapLive, snapEpoch, snapSess, snapFenceGen, snapRole,
                   preLockRole, wrongfulQuarantine, quarantinedAfterMove>>

\* admitMailWithHeld: no unread message in inbox -> returns immediately without lock.
GateEmptyInbox ==
    /\ gatePC = "snapshotted"
    /\ msgState \in {"absent", "drained"}
    /\ gatePC' = "done"
    /\ UNCHANGED <<live, epoch, sess, fenceGen, role, msgState, reasonFile,
                   provPending, provBound, provCommitted, outboxM,
                   snapLive, snapEpoch, snapSess, snapFenceGen, snapRole,
                   preLockRole, forgedPC, wrongfulQuarantine, quarantinedAfterMove>>

\* admitMailWithHeld + quarantineFenced pre-lock half:
\* Computes reader := e.gatewayEndpoint(rec) from caller's rec snapshot, runs
\* lookupProvenance (binding from outboxM if present), holds M if pre-outbox and
\* allowed for snap endpoint, and on denial writes PrepareQuarantine (.json).
GateJudgeAndPrepare ==
    /\ gatePC = "snapshotted"
    /\ msgState = "inbox"
    /\ preLockRole' = snapRole
    /\ IF provPending /\ outboxM /\ provBound = NONE
       THEN provBound' = "M"
       ELSE UNCHANGED provBound
    /\ IF MHasProvenance /\ AllowedFor(snapSess, snapFenceGen, snapRole) THEN
          /\ gatePC' = "kept"
          /\ UNCHANGED reasonFile
       ELSE IF MPreOutboxHeld /\ AllowedFor(snapSess, snapFenceGen, snapRole) THEN
          /\ gatePC' = "held"
          /\ UNCHANGED reasonFile
       ELSE
          /\ reasonFile' = TRUE
          /\ gatePC' = "prepared"
    /\ UNCHANGED <<live, epoch, sess, fenceGen, role, msgState,
                   provPending, provCommitted, outboxM,
                   snapLive, snapEpoch, snapSess, snapFenceGen, snapRole,
                   forgedPC, wrongfulQuarantine, quarantinedAfterMove>>

\* quarantineFenced locked half (UNDER LockLifecycle):
\* 1. Reads live now := e.agentOf(rec.Handle) and checks placedAsRead(now, rec).
\* 2. Recomputes liveReader := e.gatewayEndpoint(now) and re-judges with e.judge.
\* 3. If allowed -> drops reason and keeps M.
\* 4. If pre-outbox live send would allow liveReader -> drops reason and holds M.
\* 5. Otherwise refreshes reason if changed and calls MoveToQuarantine.
GateCommitQuarantine ==
    /\ gatePC = "prepared"
    /\ IF ~PlacedAsRead THEN
          /\ reasonFile' = FALSE
          /\ gatePC' = "aborted_moved"
          /\ UNCHANGED <<live, epoch, sess, fenceGen, role, msgState,
                         provPending, provBound, provCommitted, outboxM,
                         snapLive, snapEpoch, snapSess, snapFenceGen, snapRole,
                         preLockRole, forgedPC, wrongfulQuarantine, quarantinedAfterMove>>
       ELSE IF MHasProvenance /\ AllowedFor(sess, fenceGen, role) THEN
          /\ IF provPending /\ outboxM /\ provBound = NONE THEN provBound' = "M" ELSE UNCHANGED provBound
          /\ reasonFile' = FALSE
          /\ gatePC' = "kept"
          /\ UNCHANGED <<live, epoch, sess, fenceGen, role, msgState,
                         provPending, provCommitted, outboxM,
                         snapLive, snapEpoch, snapSess, snapFenceGen, snapRole,
                         preLockRole, forgedPC, wrongfulQuarantine, quarantinedAfterMove>>
       ELSE IF MPreOutboxHeld /\ AllowedFor(sess, fenceGen, role) THEN
          /\ reasonFile' = FALSE
          /\ gatePC' = "held"
          /\ UNCHANGED <<live, epoch, sess, fenceGen, role, msgState,
                         provPending, provBound, provCommitted, outboxM,
                         snapLive, snapEpoch, snapSess, snapFenceGen, snapRole,
                         preLockRole, forgedPC, wrongfulQuarantine, quarantinedAfterMove>>
       ELSE
          /\ IF provPending /\ outboxM /\ provBound = NONE THEN provBound' = "M" ELSE UNCHANGED provBound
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
                         provPending, provCommitted, outboxM,
                         snapLive, snapEpoch, snapSess, snapFenceGen, snapRole,
                         preLockRole, forgedPC>>

Done ==
    /\ gatePC \in {"kept", "held", "aborted_moved", "done"}
    /\ (msgState = "absent" \/ forgedPC \in {"denied", "authenticated"})
    /\ UNCHANGED vars

Next ==
    \/ GateReadSnapshot
    \/ CommitRoleChange
    \/ OperatorRelay
    \/ WriteOutbox
    \/ PostBindPending
    \/ CommitWriteProvenance
    \/ CommitRemovePendingJSON
    \/ CommitRemovePendingBind
    \/ MoveReader
    \/ ReplaceOrDepartReader
    \/ ReaderDrainInbox
    \/ ForgedReadPending
    \/ ForgedClaimOrReject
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
\* it for the reader's live endpoint under LockLifecycle (even during pre-outbox
\* pending delivery or concurrent CommitProvenance).
NoWrongfulQuarantine == ~wrongfulQuarantine

\* A gate whose reader moved or changed binding/epoch never quarantines.
NoQuarantineAfterMoveOrReplace == ~quarantinedAfterMove

\* Every quarantined .md file has its prepared .json reason beside it.
NoQuarantineWithoutReason == (msgState = "quarantined") => reasonFile

\* An aborted, kept, or held gate drops its prepared reason file (no orphan .json).
NoOrphanReasonAfterAbortOrKeep ==
    (gatePC \in {"aborted_moved", "kept", "held"}) => ~reasonFile

\* OWL-12: A forged copy F # M carrying a copied in-flight pending token NEVER
\* authenticates via pending provenance (even across pre-outbox gaps, failed
\* commits, or concurrent CommitProvenance deletion steps).
NoForgedPendingAuth == forgedPC # "authenticated"

=============================================================================
