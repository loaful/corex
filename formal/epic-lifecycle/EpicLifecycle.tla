--------------------------- MODULE EpicLifecycle ---------------------------
(***************************************************************************)
(* Formal model of corex's Epic lifecycle protocol at            *)
(* sync commit 06b596ae75cd5337138d8db370ec1479fb71b733.                   *)
(*                                                                         *)
(* Covered Go sources:                                                     *)
(*   - internal/store/epic_lifecycle.go (EpicLifecycle, Advance,           *)
(*       NoteHandBack, NoteHandBackOp, LatestHandBack, EpicOpRecord)       *)
(*   - internal/store/policy.go (SessionPolicy.OpenOpID, SessionPolicies)  *)
(*   - internal/app/epic.go (OpenEpicFor, newEpicSession,                  *)
(*       checkLinkableEpic, linkEpic)                                      *)
(*   - internal/app/gateway.go (Env.link)                                  *)
(*   - internal/app/epic_lifecycle.go (advanceEpic, reconcileOpen,         *)
(*       dropUnstartedOp, liveOpenCandidates, recordedSessionForOpenOp,    *)
(*       creatingOpenForClose, bindCreatingOpen, openOpIDForSession,       *)
(*       adoptCreated, finishClose)                                        *)
(*   - internal/app/handback.go (RecordHandBackWith, recordHandBack)       *)
(*   - internal/app/close.go (closeEpic, closeTarget, closedAlready,       *)
(*       replayClose)                                                      *)
(*   - internal/app/revive.go (ReviveEpic, launchRevived)                  *)
(*   - internal/app/worktree.go, internal/store/epic_slot.go (the Epic's   *)
(*       git-slot acquisition: acquireWorktree, resumeAcquisition,         *)
(*       releaseSlot, GitSlot.park), internal/app/close.go (closeSlot);    *)
(*       ModelSlots = TRUE                                                 *)
(*   - internal/app/amend.go, internal/store/revision.go (the grant chain   *)
(*       of PrimarySession, one-phase amendments, the close fence          *)
(*       closing.json); Amends # {}                                        *)
(*   - delivery-claim, the work epoch, and the L2 external release      *)
(*       (internal/app/delivery.go, added with the Go changes);           *)
(*       ModelDelivery = TRUE                                              *)
(*   - internal/app/attention.go, internal/app/hubinbox.go (the new        *)
(*       Hub attention keeps under LockEpicLifecycle gated by refuseClosed *)
(*       before the close fence; also guard_attention.go                   *)
(*       keepGuardDeniedLocked, stopgate.go keepStopThrash);               *)
(*       MaxAttention >= 1                                                 *)
(*                                                                         *)
(* Indivisibility correspondence:                                          *)
(*   Each TLA+ action corresponds to one indivisible Go step: acquiring    *)
(*   or releasing LockEpicLifecycle (fsutil.Flock on epic-lifecycle.lock), *)
(*   one atomic JSON write (fsutil.WriteAtomic), one Rex RPC, one link     *)
(*   mutation, or a process crash between durable writes (which releases   *)
(*   the flock automatically when the OS closes the file descriptor).      *)
(***************************************************************************)

EXTENDS Naturals, FiniteSets, Sequences

CONSTANTS
    OpenOps,          \* Finite set of open --op-id values (e.g. {"o1", "o2"})
    CloseOps,         \* Finite set of close --op-id values (e.g. {"c1", "c2"})
    HandBackOps,      \* Finite set of hand-back --op-id values (e.g. {"h1"})
    Sessions,         \* Ordered sequence or set of Rex session ids: {"s1", "s2"}
    PrimarySession,   \* Designated session for detailed HandBack/Revive checks
    Digests,          \* Finite set of distinct hand-back digests (e.g. {"d1", "d2"})
    Links,            \* Finite set of Hub links (e.g. {"l1", "l2"})
    MaxSeq,           \* Upper bound on hand-back Seq numbers (e.g. 2 or 3)
    AllowStranger,    \* TRUE to allow unrelated Rex sessions of the same label
    AllowCloseNoOp,   \* TRUE to allow unkeyed operator `epic close` (OpID = "")
    ModelSlots,       \* TRUE to model the Epic's git-slot acquisition and release
    MaxLeases,        \* Upper bound on git-slot occupancies minted (e.g. 3)
    Amends,           \* Amendments committed on PrimarySession's grant ({} leaves them out)
    MaxRev,           \* Upper bound on PrimarySession's grant revisions (r1 is the opening)
    MaxEpoch,         \* Upper bound on EpicState.work_epoch escalations
    ModelDelivery,    \* TRUE to model the delivery claim, work epochs, and the L2 release
    MaxAttention,     \* Upper bound on bounded Hub attention keeps modelled for PrimarySession
    ModelRework       \* TRUE to model accepted post-hand-back rework fence (reworkSeq)

NONE == "none"

\* Lifecycle state ranks matching internal/store/epic_lifecycle.go:34-46 (the states, epicRank)
LCStates == {NONE, "partial_start", "opened", "hand_back", "closed"}
LCRank(st) ==
    CASE st = NONE            -> 0
      [] st = "partial_start" -> 1
      [] st = "opened"        -> 2
      [] st = "hand_back"     -> 3
      [] st = "closed"        -> 4

\* Open op states matching internal/store/epic_lifecycle.go:259-265, 322-326 (EpicCreating, opRank)
OpenOpStates == {NONE, "creating", "partial_start", "opened"}
OpenOpRank(st) ==
    CASE st = NONE            -> 0
      [] st = "creating"      -> 1
      [] st = "partial_start" -> 2
      [] st = "opened"        -> 3

\* Close op states matching internal/store/epic_lifecycle.go:259-265, 322-326 (EpicClosing, opRank)
CloseOpStates == {NONE, "closing", "closed"}
CloseOpRank(st) ==
    CASE st = NONE      -> 0
      [] st = "closing" -> 1
      [] st = "closed"  -> 2

AdvanceLC(cur, target) ==
    IF LCRank(cur) >= LCRank(target) THEN cur ELSE target

AdvanceOpenOp(cur, target) ==
    IF OpenOpRank(cur) >= OpenOpRank(target) THEN cur ELSE target

AdvanceCloseOp(cur, target) ==
    IF CloseOpRank(cur) >= CloseOpRank(target) THEN cur ELSE target

SeqRange == 1..MaxSeq

\* A close's hand-back pin: NOPIN, or the <<Seq, Digest>> of the published
\* hand-back the caller verified (epic show's hand_back.seq and .digest).
NOPIN == <<0, NONE>>
Pins == {NOPIN} \cup (SeqRange \X Digests)

\* A delivery claim's live-attempt key: the grant revision, the hand-back seq
\* and digest it froze, and the work epoch it was taken in (the delivery-claim
\* record's (revision, digest, step) plus the epoch). The work epoch fences
\* the live attempt only.
NOKEY == <<0, 0, NONE, 0>>
Key(r, q, d, e) == <<r, q, d, e>>

\* The durable completion key: the verified delivery identity alone (grant
\* revision, hand-back seq, digest). An epoch bump does not make the same
\* receipt deliverable again.
NOLANDED == <<0, 0, NONE>>
LandedKey(r, q, d) == <<r, q, d>>

\* The work epochs a close request may present: an automated close carries the
\* epoch it captured (0..MaxEpoch); an operator close may carry none (OpEpoch).
OpEpoch == 0 - 1
CloseEpochs == IF ModelDelivery THEN OpEpoch..MaxEpoch ELSE 0..MaxEpoch

VARIABLES
    \* ---------------------------------------------------------------------
    \* Lock & in-flight process state (LockEpicLifecycle / epic-lifecycle.lock)
    \* ---------------------------------------------------------------------
    \* epicLock = "free" | "open" | "handback" | "close" | "revive"
    epicLock,
    \* In-flight OpenEpicFor state while holding or resuming across lock:
    openPC,          \* "idle" | "creating" | "created_unpolicied" | "policied" | "op_written" | "opened_op_written"
    openCurOp,       \* OpenOps \cup {NONE}
    openCurSess,     \* Sessions \cup {NONE}
    \* In-flight CloseEpicFor state while holding epicLock = "close":
    closePC,         \* "idle" | "op_recorded" | "fenced" | "settled" | "killed" | "links_persisted" | "tombstone_written"
    closeCurOp,      \* CloseOps \cup {NONE} (NONE = unkeyed close)
    closeCurSess,    \* Sessions \cup {NONE}
    closeSnapLinks,  \* SUBSET Links computed in finishClose
    \* In-flight ReviveEpic state while holding epicLock = "revive":
    revivePC,        \* "idle" | "launching"
    reviveCurSess,   \* Sessions \cup {NONE}
    \* In-flight RecordHandBackWith state while holding epicLock = "handback":
    hbPC,            \* "idle" | "first_stored" | "next_listed"
    hbCurDigest,     \* Digests \cup {NONE}
    hbCurOp,         \* HandBackOps \cup {NONE}
    hbCurSeq,        \* 0..MaxSeq

    \* ---------------------------------------------------------------------
    \* External Rex server state
    \* ---------------------------------------------------------------------
    rexSessions,     \* SUBSET Sessions currently alive in Rex
    everAllocated,   \* SUBSET Sessions ever allocated in Rex (deterministic fresh pick)
    sessionIsEpic,   \* [Sessions -> BOOLEAN] (holds the Epic's lead)

    \* ---------------------------------------------------------------------
    \* Persistent Store state on disk
    \* ---------------------------------------------------------------------
    \* sessions/<id>/policy.json (PolicyEpic written by newEpicSession with OpenOpID)
    epicPolicy,      \* SUBSET Sessions
    epicPolicyOpenOp,\* [Sessions -> OpenOps \cup {NONE}] SessionPolicy.OpenOpID
    \* links.json: currently active links per session
    activeLinks,     \* [Sessions -> SUBSET Links]
    \* sessions/<id>/lifecycle.json
    lcExists,        \* [Sessions -> BOOLEAN]
    lcState,         \* [Sessions -> LCStates]
    lcOpenOp,        \* [Sessions -> OpenOps \cup {NONE}]
    lcOpenedAt,      \* [Sessions -> BOOLEAN]
    lcClosedLinks,   \* [Sessions -> SUBSET Links]
    \* PrimarySession's HandBacks list: [SeqRange -> Digests \cup {NONE}]
    lcHBDigest,      \* [SeqRange -> Digests \cup {NONE}]
    lcHBOps,         \* [SeqRange -> SUBSET HandBackOps]
    \* PrimarySession's sessions/<id>/hand-back.json
    storedHBSeq,     \* 0..MaxSeq (0 means absent)
    storedHBDigest,  \* Digests \cup {NONE}
    storedHBOp,      \* HandBackOps \cup {NONE}
    \* epic-ops/open-<hash>.json
    openOpState,     \* [OpenOps -> OpenOpStates]
    openOpSess,      \* [OpenOps -> Sessions \cup {NONE}]
    openOpPrior,     \* [OpenOps -> SUBSET Sessions]
    \* epic-ops/close-<hash>.json
    closeOpState,    \* [CloseOps -> CloseOpStates]
    closeOpSess,     \* [CloseOps -> Sessions \cup {NONE}]
    closeOpLinks,    \* [CloseOps -> SUBSET Links]

    \* ---------------------------------------------------------------------
    \* Ghost / history variables for verifying temporal/safety invariants
    \* ---------------------------------------------------------------------
    createdByOp,       \* [OpenOps -> SUBSET Sessions] all Rex sessions created for op
    maxLCRankSeen,     \* [Sessions -> 0..4] highest lcState rank ever persisted
    everClosed,        \* SUBSET Sessions that ever persisted lcState = "closed"
    everSeqDigest,     \* [SeqRange -> Digests \cup {NONE}] first digest assigned to Seq
    everHBOpSeq,       \* [HandBackOps -> 0..MaxSeq] first Seq bound to a hand-back op-id
    hbPanicked,        \* BOOLEAN: TRUE if NoteHandBack would panic on Seq->Digest mismatch
    hbLostStored,      \* BOOLEAN: TRUE if storedHB was overwritten while absent from lcHBDigest
    revivedClosed,     \* BOOLEAN: TRUE if Revive launched into a closed or killed session
    closeReviveOverlap,\* BOOLEAN: TRUE if Close and Revive overlapped in critical section
    unlinkEffective,   \* [Sessions -> SUBSET Links] links effective when finishClose entered unlink

    \* ---------------------------------------------------------------------
    \* git-slot and the open op's slot acquisition (ModelSlots)
    \* ---------------------------------------------------------------------
    \* git-slot: one slot, its mark's lease (0 = free); leases minted so far.
    gsLease,           \* 0..MaxLeases
    gsMinted,          \* 0..MaxLeases
    gsPending,         \* BOOLEAN: an assign was sent and git-slot has not acted on it
    \* epic-slots/<id>.json of the open op (store.SlotAcquisition)
    acqState,          \* {"none","dispatched","held","released","ended","kept","uncertain"}
    acqLease,          \* 0..MaxLeases: the lease its receipt recorded (0: none)
    acqSess,           \* Sessions \cup {NONE}: the session it was opened for
    \* In-flight acquisition of OpenEpicFor (acquireWorktree):
    acqPC,             \* "idle" | "planned" | "assigning" | "answered" | "held"
    acqAnswer,         \* 0..MaxLeases: the lease git-slot's in-flight answer names
    \* Ghosts
    ourLeases,         \* SUBSET 1..MaxLeases: occupancies minted for this op's assigns
    slotViol,          \* SUBSET {"fence","double","live","early"}: violated slot rules

    \* ---------------------------------------------------------------------
    \* PrimarySession's grant chain (one-phase amendments;
    \* internal/app/amend.go, internal/store/revision.go)
    \* ---------------------------------------------------------------------
    grantHead,         \* 1..MaxRev: the head revision grants/r<K>.json reaches
    amDone,            \* [Amends -> BOOLEAN]: the amendment was committed as a revision
    amBase,            \* [Amends -> 0..MaxRev]: the head the amendment captured as its base
    lcHBRev,           \* [SeqRange -> 0..MaxRev]: declared grant revision of each listed hand-back
    closingFence,      \* BOOLEAN: sessions/<id>/closing.json, written before a close kills the session

    \* ---------------------------------------------------------------------
    \* Delivery claim, work epochs, and the L2 publication
    \* (internal/app/delivery.go, internal/store/epicstate.go)
    \* ---------------------------------------------------------------------
    workEpoch,         \* 0..MaxEpoch: EpicState.work_epoch, bumped on every escalation
    claimState,        \* {"none","held","voided","done"}: the delivery claim on the hand-back
    claimRev,          \* 0..MaxRev: the grant head the claim froze
    claimSeq,          \* 0..MaxSeq: the hand-back seq the claim froze
    claimDigest,       \* Digests \cup {NONE}: the hand-back digest the claim froze
    claimEpoch,        \* 0..MaxEpoch: the work epoch the claim was taken in
    attempt,           \* {"none","intent","dispatched","landed","not_landed"}: the publication attempt
    attemptKey,        \* the claim key the attempt was taken under (NOKEY: none)
    remoteOutcome,     \* {"none","pending","accepted","rejected"}: the remote's authoritative outcome
                       \* of the dispatched attempt (pending: unknown, the RPC may still apply)
    pubInFlight,       \* BOOLEAN: publication_in_flight mutex against a second claim
    pubOutcome,        \* {"none","landed"}: the remote observation of the attempt
    landedKey,         \* the verified delivery identity (revision, seq, digest) that landed (NOLANDED: none)
    storedHBRev,       \* 1..MaxRev: the declared revision the published hand-back was recorded at
    hostActivated,     \* BOOLEAN: the host was activated (never: promotion is L2-only)
    closeOpEpoch,      \* [CloseOps -> OpEpoch..MaxEpoch]: the work epoch a keyed close presented
    closeCurEpoch,     \* OpEpoch..MaxEpoch: the work epoch the unkeyed close presented

    \* ---------------------------------------------------------------------
    \* PrimarySession's new Hub attention keeps
    \* (internal/app/attention.go, internal/app/hubinbox.go)
    \* ---------------------------------------------------------------------
    attentionKept,       \* 0..MaxAttention: count of new attention rows kept for PrimarySession
    attentionAfterFence, \* BOOLEAN (ghost): a new attention row was kept while closingFence stood or lcState = "closed"

    \* ---------------------------------------------------------------------
    \* The hand-back a close is pinned to (--hand-back, a seq and the digest it had;
    \* internal/app/close.go refuseHandBackMismatch)
    \* ---------------------------------------------------------------------
    closeOpPin,          \* [CloseOps -> Pins]: EpicOpRecord.ExpectedSeq/ExpectedDigest
    closeCurPin,         \* Pins: the in-flight unkeyed close's pin (NOPIN for a keyed one, whose pin is its record's)
    lcClosedPin,         \* [Sessions -> Pins]: EpicLifecycle.ClosedHandBackSeq/ClosedHandBackDigest persisted on close
    reworkSeq,           \* 0..MaxSeq: EpicLifecycle.ReworkSeq on PrimarySession (settled post-hand-back rework)
    reworkPending        \* 0..MaxSeq: EpicLifecycle.ReworkPending on PrimarySession (in-flight / crashed relay)

coreVars == <<
    epicLock, openPC, openCurOp, openCurSess,
    closePC, closeCurOp, closeCurSess, closeSnapLinks,
    revivePC, reviveCurSess,
    hbPC, hbCurDigest, hbCurOp, hbCurSeq,
    rexSessions, everAllocated, sessionIsEpic,
    epicPolicy, epicPolicyOpenOp, activeLinks,
    lcExists, lcState, lcOpenOp, lcOpenedAt, lcClosedLinks,
    lcHBDigest, lcHBOps,
    storedHBSeq, storedHBDigest, storedHBOp,
    openOpState, openOpSess, openOpPrior,
    closeOpState, closeOpSess, closeOpLinks,
    createdByOp, maxLCRankSeen, everClosed,
    everSeqDigest, everHBOpSeq, hbPanicked, hbLostStored,
    revivedClosed, closeReviveOverlap, unlinkEffective
>>

slotVars == <<gsLease, gsMinted, gsPending, acqState, acqLease, acqSess, acqPC, acqAnswer, ourLeases, slotViol>>

grantVars == <<grantHead, amDone, amBase, lcHBRev, closingFence>>

deliveryVars == <<workEpoch, claimState, claimRev, claimSeq, claimDigest, claimEpoch,
                  attempt, attemptKey, remoteOutcome, pubInFlight, pubOutcome, landedKey, storedHBRev,
                  hostActivated, closeOpEpoch, closeCurEpoch>>

attentionVars == <<attentionKept, attentionAfterFence>>

pinVars == <<closeOpPin, closeCurPin, lcClosedPin, reworkSeq, reworkPending>>

vars == <<coreVars, slotVars, grantVars, deliveryVars, attentionVars, pinVars>>

\* -------------------------------------------------------------------------
\* Helper operators matching Go store/app helpers
\* -------------------------------------------------------------------------

LatestHBSeq ==
    LET present == {q \in SeqRange : lcHBDigest[q] # NONE}
    IN IF present = {} THEN 0
       ELSE CHOOSE m \in present : \A q \in present : m >= q

HasHB(q, d) ==
    q \in SeqRange /\ lcHBDigest[q] = d

\* PinMatches(s, p): the published hand-back of s (hand-back.json, the one
\* epic show prints) is the one pin p names; any hand-back for NOPIN. Only
\* PrimarySession has hand-backs, so a pin on another session never matches,
\* nor one given while none is published (refuseHandBackMismatch).
\* (IF, not \/: TLC splits an action's disjunctions into branches.)
PinMatches(s, p) ==
    IF p = NOPIN THEN TRUE
    ELSE s = PrimarySession /\ storedHBSeq = p[1] /\ storedHBDigest = p[2]

\* HandBackPublished(s): the lifecycle's latest hand-back of s, when it lists
\* one, is the published one (refuseStaleHandBack's hand_back_unpublished,
\* checked at every grant revision, and for a pinned close with no grant
\* too; the model's Epic always has one).
HandBackPublished(s) ==
    IF s # PrimarySession \/ LatestHBSeq = 0 THEN TRUE
    ELSE storedHBSeq = LatestHBSeq /\ storedHBDigest = lcHBDigest[LatestHBSeq]

ActiveReworkSeq ==
    IF reworkPending > reworkSeq THEN reworkPending ELSE reworkSeq

\* HandBackNotReworked(s): the published hand-back of s has not been
\* superseded by settled or in-flight post-hand-back rework
\* (refuseStaleHandBack's hand_back_reworked).
HandBackNotReworked(s) ==
    IF s # PrimarySession \/ storedHBSeq = 0 THEN TRUE
    ELSE storedHBSeq > ActiveReworkSeq

\* HandBackRevCurrent(s): the published hand-back of s declares the current
\* grant revision (Plan B: any amendment invalidates prior hand-backs and no
\* old hand-back revives). Maps to refuseStaleHandBack's grant_revision check.
HandBackRevCurrent(s) ==
    IF s # PrimarySession \/ storedHBSeq = 0 THEN TRUE
    ELSE storedHBRev = grantHead

\* CurClosePin: the pin of the close holding the lock: a keyed close's is
\* its persisted record's (finishClose reads it from the op), an unkeyed
\* close's its request's.
CurClosePin ==
    IF closeCurOp # NONE THEN closeOpPin[closeCurOp] ELSE closeCurPin

\* Deterministic next unused session id (avoids symmetric permutations without SYMMETRY)
AvailableSessions == Sessions \ everAllocated

PickSession ==
    IF PrimarySession \in AvailableSessions THEN PrimarySession
    ELSE CHOOSE s \in AvailableSessions : TRUE

\* Candidate sessions matching adoptCreated (internal/app/epic_lifecycle.go:501-527, via createdSession 534-572 and liveOpenCandidates 265-298)
AdoptFresh(op) ==
    { s \in rexSessions :
        /\ s \notin openOpPrior[op]
        /\ ~\E o \in OpenOps \ {op} : openOpSess[o] = s
        /\ ~(lcExists[s] /\ lcOpenOp[s] # op /\ (lcOpenOp[s] # NONE \/ lcOpenedAt[s]))
    }

\* Persisted session matching open op-id (recordedSessionForOpenOp, epic_lifecycle.go:304-327)
RecordedSessionForOpen(op) ==
    { s \in Sessions :
        \/ (lcExists[s] /\ lcOpenOp[s] = op)
        \/ (s \in epicPolicy /\ epicPolicyOpenOp[s] = op)
    }

\* Open op-id recorded for session (openOpIDForSession, epic_lifecycle.go:472-488)
OwnerOpenOp(s) ==
    IF s \in epicPolicy /\ epicPolicyOpenOp[s] # NONE THEN epicPolicyOpenOp[s]
    ELSE IF \E o \in OpenOps : openOpSess[o] = s
         THEN CHOOSE o \in OpenOps : openOpSess[o] = s
         ELSE NONE

\* Whether session s is already owned by a recorded open op or open-written lifecycle
\* (creatingOpenForClose, epic_lifecycle.go:343-361)
AlreadyOwnedByOpen(s) ==
    \/ \E o \in OpenOps : openOpSess[o] = s
    \/ (lcExists[s] /\ lcOpenOp[s] # NONE /\ openOpState[lcOpenOp[s]] # "creating")
    \/ (lcExists[s] /\ lcOpenedAt[s])

\* Unfinished EpicCreating open ops that could own session s before close kills it
\* (creatingOpenForClose, epic_lifecycle.go:362-418)
CreatingOpenCandidatesForClose(s) ==
    IF AlreadyOwnedByOpen(s) THEN {}
    ELSE IF lcExists[s] /\ lcOpenOp[s] # NONE /\ openOpState[lcOpenOp[s]] = "creating" /\ openOpSess[lcOpenOp[s]] = NONE
         THEN {lcOpenOp[s]}
    ELSE IF s \in epicPolicy /\ epicPolicyOpenOp[s] # NONE
         THEN IF openOpState[epicPolicyOpenOp[s]] = "creating" /\ openOpSess[epicPolicyOpenOp[s]] = NONE
              THEN {epicPolicyOpenOp[s]}
              ELSE {}
    ELSE { o \in OpenOps : openOpState[o] = "creating" /\ openOpSess[o] = NONE /\ s \notin openOpPrior[o] }

CloseHasExactOpenOwner(s) ==
    \/ (lcExists[s] /\ lcOpenOp[s] # NONE)
    \/ (s \in epicPolicy /\ epicPolicyOpenOp[s] # NONE)

\* Ambiguity refusal before close kills a session (creatingOpenForClose, epic_lifecycle.go:419-444)
CloseAmbiguousCreatingOpen(s) ==
    LET cands == CreatingOpenCandidatesForClose(s)
    IN \/ Cardinality(cands) > 1
       \/ /\ Cardinality(cands) = 1
          /\ ~CloseHasExactOpenOwner(s)
          /\ s \in rexSessions
          /\ \E o \in cands : AdoptFresh(o) \ {s} # {}

\* Whether a session is a valid close target (closeTarget, internal/app/close.go:574-606)
IsCloseTarget(s) ==
    activeLinks[s] # {} \/ lcExists[s] \/ s \in epicPolicy

\* -------------------------------------------------------------------------
\* Initial State
\* -------------------------------------------------------------------------

\* -------------------------------------------------------------------------
\* The Epic's git-slot acquisition (internal/app/worktree.go)
\* -------------------------------------------------------------------------

\* A keyed open may assign anew only once the op's last occupancy is over,
\* or resume a held one while git-slot still holds its lease
\* (acquireWorktree, resumeAcquisition).
AcqAdmits ==
    \/ acqState \in {"none", "released", "ended"}
    \/ acqState = "held" /\ acqLease # 0 /\ gsLease = acqLease

\* `git-slot park <slot> --lease <acqLease>` (GitSlot.park): git-slot frees
\* the slot only while its mark holds that lease; then it may release it,
\* refuse with no change (kept), or answer nothing (uncertain, either way).
\* Any other occupancy is a lease_mismatch: the acquisition ended.
FencedPark ==
    IF acqLease # 0 /\ gsLease = acqLease
    THEN \/ gsLease' = 0 /\ acqState' = "released"
         \/ gsLease' = gsLease /\ acqState' = "kept"
         \/ gsLease' \in {0, gsLease} /\ acqState' = "uncertain"
    ELSE gsLease' = gsLease /\ acqState' = "ended"

\* A release that freed an occupancy other than the acquisition's.
FenceViolation ==
    IF gsLease # 0 /\ gsLease' = 0 /\ gsLease # acqLease THEN {"fence"} ELSE {}

\* The open's in-flight run ends (failure or kill): the lock is released.
OpenRunEnds ==
    /\ epicLock' = "free"
    /\ openPC' = "idle"
    /\ openCurOp' = NONE

OpenRunVars == <<epicLock, openPC, openCurOp>>

\* coreVars other than the open run's.
OtherCoreVars == <<
    openCurSess, closePC, closeCurOp, closeCurSess, closeSnapLinks,
    revivePC, reviveCurSess, hbPC, hbCurDigest, hbCurOp, hbCurSeq,
    rexSessions, everAllocated, sessionIsEpic, epicPolicy, epicPolicyOpenOp, activeLinks,
    lcExists, lcState, lcOpenOp, lcOpenedAt, lcClosedLinks,
    lcHBDigest, lcHBOps, storedHBSeq, storedHBDigest, storedHBOp,
    openOpState, openOpSess, openOpPrior, closeOpState, closeOpSess, closeOpLinks,
    createdByOp, maxLCRankSeen, everClosed, everSeqDigest, everHBOpSeq,
    hbPanicked, hbLostStored, revivedClosed, closeReviveOverlap, unlinkEffective, grantVars, deliveryVars, attentionVars, pinVars
>>

Init ==
    /\ epicLock = "free"
    /\ openPC = "idle"
    /\ openCurOp = NONE
    /\ openCurSess = NONE
    /\ closePC = "idle"
    /\ closeCurOp = NONE
    /\ closeCurSess = NONE
    /\ closeSnapLinks = {}
    /\ revivePC = "idle"
    /\ reviveCurSess = NONE
    /\ hbPC = "idle"
    /\ hbCurDigest = NONE
    /\ hbCurOp = NONE
    /\ hbCurSeq = 0
    /\ rexSessions = {}
    /\ everAllocated = {}
    /\ sessionIsEpic = [s \in Sessions |-> FALSE]
    /\ epicPolicy = {}
    /\ epicPolicyOpenOp = [s \in Sessions |-> NONE]
    /\ activeLinks = [s \in Sessions |-> {}]
    /\ lcExists = [s \in Sessions |-> FALSE]
    /\ lcState = [s \in Sessions |-> NONE]
    /\ lcOpenOp = [s \in Sessions |-> NONE]
    /\ lcOpenedAt = [s \in Sessions |-> FALSE]
    /\ lcClosedLinks = [s \in Sessions |-> {}]
    /\ lcHBDigest = [q \in SeqRange |-> NONE]
    /\ lcHBOps = [q \in SeqRange |-> {}]
    /\ storedHBSeq = 0
    /\ storedHBDigest = NONE
    /\ storedHBOp = NONE
    /\ openOpState = [o \in OpenOps |-> NONE]
    /\ openOpSess = [o \in OpenOps |-> NONE]
    /\ openOpPrior = [o \in OpenOps |-> {}]
    /\ closeOpState = [c \in CloseOps |-> NONE]
    /\ closeOpSess = [c \in CloseOps |-> NONE]
    /\ closeOpLinks = [c \in CloseOps |-> {}]
    /\ createdByOp = [o \in OpenOps |-> {}]
    /\ maxLCRankSeen = [s \in Sessions |-> 0]
    /\ everClosed = {}
    /\ everSeqDigest = [q \in SeqRange |-> NONE]
    /\ everHBOpSeq = [h \in HandBackOps |-> 0]
    /\ hbPanicked = FALSE
    /\ hbLostStored = FALSE
    /\ revivedClosed = FALSE
    /\ closeReviveOverlap = FALSE
    /\ unlinkEffective = [s \in Sessions |-> {}]
    /\ gsLease = 0
    /\ gsMinted = 0
    /\ gsPending = FALSE
    /\ acqState = "none"
    /\ acqLease = 0
    /\ acqSess = NONE
    /\ acqPC = "idle"
    /\ acqAnswer = 0
    /\ ourLeases = {}
    /\ slotViol = {}
    /\ grantHead = 1
    /\ amDone = [a \in Amends |-> FALSE]
    /\ amBase = [a \in Amends |-> 0]
    /\ lcHBRev = [q \in SeqRange |-> 0]
    /\ closingFence = FALSE
    /\ workEpoch = 0
    /\ claimState = "none"
    /\ claimRev = 0
    /\ claimSeq = 0
    /\ claimDigest = NONE
    /\ claimEpoch = 0
    /\ attempt = "none"
    /\ attemptKey = NOKEY
    /\ remoteOutcome = "none"
    /\ pubInFlight = FALSE
    /\ pubOutcome = "none"
    /\ landedKey = NOLANDED
    /\ storedHBRev = 0
    /\ hostActivated = FALSE
    /\ closeOpEpoch = [c \in CloseOps |-> OpEpoch]
    /\ closeCurEpoch = OpEpoch
    /\ attentionKept = 0
    /\ attentionAfterFence = FALSE
    /\ closeOpPin = [c \in CloseOps |-> NOPIN]
    /\ closeCurPin = NOPIN
    /\ lcClosedPin = [s \in Sessions |-> NOPIN]
    /\ reworkSeq = 0
    /\ reworkPending = 0

\* VoidClaim(c): what an amendment, a new hand-back, an escalation, or a close
\* leaves of a delivery claim: void, so no stale worker may publish.
VoidClaim(c) == IF c = "held" THEN "voided" ELSE c

\* =========================================================================
\* 1. OPEN EPIC + --op-id (OpenEpicFor epic.go:316-657, epic_lifecycle.go:118-260, 501-572)
\* =========================================================================

\* OpenStartNew: OpenEpicFor(op) takes LockEpicLifecycle, sees no existing
\* open op (or creating op whose adoptCreated found 0 fresh sessions!),
\* snapshots PriorSessions and writes EpicCreating before asking Rex.
\* Maps to epic.go:467-499, 570-586 + createdSession epic_lifecycle.go:553-561.
OpenStartNew(op) ==
    /\ epicLock = "free"
    /\ openPC = "idle"
    /\ AvailableSessions # {}
    /\ ModelSlots => AcqAdmits
    /\ \/ openOpState[op] = NONE
       \/ /\ openOpState[op] = "creating"
          /\ openOpSess[op] = NONE
          /\ AdoptFresh(op) = {}
          /\ RecordedSessionForOpen(op) = {}
    /\ epicLock' = "open"
    /\ openPC' = "creating"
    /\ openCurOp' = op
    /\ openCurSess' = NONE
    /\ openOpState' = [openOpState EXCEPT ![op] = "creating"]
    /\ openOpSess' = [openOpSess EXCEPT ![op] = NONE]
    /\ openOpPrior' = [openOpPrior EXCEPT ![op] = rexSessions]
    \* acquireWorktree: a held slot whose lease git-slot still holds is
    \* resumed (no assign); otherwise a new assign is planned.
    /\ acqPC' = IF ~ModelSlots THEN acqPC ELSE IF acqState = "held" THEN "held" ELSE "planned"
    /\ UNCHANGED <<gsLease, gsMinted, gsPending, acqState, acqLease, acqSess, acqAnswer, ourLeases, slotViol>>
    /\ UNCHANGED <<
        closePC, closeCurOp, closeCurSess, closeSnapLinks,
        revivePC, reviveCurSess, hbPC, hbCurDigest, hbCurOp, hbCurSeq,
        rexSessions, everAllocated, sessionIsEpic, epicPolicy, epicPolicyOpenOp, activeLinks,
        lcExists, lcState, lcOpenOp, lcOpenedAt, lcClosedLinks,
        lcHBDigest, lcHBOps, storedHBSeq, storedHBDigest, storedHBOp,
        closeOpState, closeOpSess, closeOpLinks,
        createdByOp, maxLCRankSeen, everClosed, everSeqDigest, everHBOpSeq,
        hbPanicked, hbLostStored, revivedClosed, closeReviveOverlap, unlinkEffective, grantVars, deliveryVars, attentionVars, pinVars
       >>

\* OpenFailBeforeRex: newEpicSession fails before Rex creates any session;
\* dropUnstartedOp deletes the EpicCreating record when no new session exists,
\* and releases LockEpicLifecycle. Maps to epic.go:587-606, epic_lifecycle.go:240-260.
OpenFailBeforeRex ==
    /\ epicLock = "open"
    /\ openPC = "creating"
    /\ ModelSlots => acqPC = "held"
    /\ LET op == openCurOp
           noNew == rexSessions \subseteq openOpPrior[op]
       IN /\ epicLock' = "free"
          \* No session was started: the slot is released, fenced on its lease
          \* (abandon/releaseSlot); after an ambiguous create it stays held.
          /\ IF ModelSlots /\ noNew
                THEN /\ FencedPark
                     /\ slotViol' = slotViol \cup FenceViolation \cup (IF createdByOp[op] \cap rexSessions # {} THEN {"live"} ELSE {})
                ELSE UNCHANGED <<gsLease, acqState, slotViol>>
          /\ acqPC' = IF ModelSlots THEN "idle" ELSE acqPC
          /\ openPC' = "idle"
          /\ openCurOp' = NONE
          /\ openOpState' = IF noNew THEN [openOpState EXCEPT ![op] = NONE] ELSE openOpState
          /\ openOpPrior' = IF noNew THEN [openOpPrior EXCEPT ![op] = {}] ELSE openOpPrior
    /\ UNCHANGED <<
        openCurSess, closePC, closeCurOp, closeCurSess, closeSnapLinks,
        revivePC, reviveCurSess, hbPC, hbCurDigest, hbCurOp, hbCurSeq,
        rexSessions, everAllocated, sessionIsEpic, epicPolicy, epicPolicyOpenOp, activeLinks,
        lcExists, lcState, lcOpenOp, lcOpenedAt, lcClosedLinks,
        lcHBDigest, lcHBOps, storedHBSeq, storedHBDigest, storedHBOp,
        openOpSess, closeOpState, closeOpSess, closeOpLinks,
        createdByOp, maxLCRankSeen, everClosed, everSeqDigest, everHBOpSeq,
        hbPanicked, hbLostStored, revivedClosed, closeReviveOverlap, unlinkEffective,
        gsMinted, gsPending, acqLease, acqSess, acqAnswer, ourLeases
       >>
    /\ UNCHANGED <<grantVars, deliveryVars, attentionVars, pinVars>>

\* OpenRexCreate: Rex.NewSession creates the new Epic session s while
\* OpenEpicFor still holds LockEpicLifecycle. Maps to newEpicSession, epic.go:675.
OpenRexCreate ==
    /\ epicLock = "open"
    /\ openPC = "creating"
    /\ AvailableSessions # {}
    /\ ModelSlots => acqPC = "held"
    /\ LET s == PickSession
           op == openCurOp
       IN /\ rexSessions' = rexSessions \cup {s}
          /\ everAllocated' = everAllocated \cup {s}
          /\ sessionIsEpic' = [sessionIsEpic EXCEPT ![s] = TRUE]
          /\ createdByOp' = [createdByOp EXCEPT ![op] = @ \cup {s}]
          /\ openCurSess' = s
          /\ openPC' = "created_unpolicied"
          /\ acqSess' = IF ModelSlots THEN s ELSE acqSess
          /\ acqPC' = IF ModelSlots THEN "idle" ELSE acqPC
    /\ UNCHANGED <<
        epicLock, openCurOp, closePC, closeCurOp, closeCurSess, closeSnapLinks,
        revivePC, reviveCurSess, hbPC, hbCurDigest, hbCurOp, hbCurSeq,
        epicPolicy, epicPolicyOpenOp, activeLinks,
        lcExists, lcState, lcOpenOp, lcOpenedAt, lcClosedLinks,
        lcHBDigest, lcHBOps, storedHBSeq, storedHBDigest, storedHBOp,
        openOpState, openOpSess, openOpPrior, closeOpState, closeOpSess, closeOpLinks,
        maxLCRankSeen, everClosed, everSeqDigest, everHBOpSeq,
        hbPanicked, hbLostStored, revivedClosed, closeReviveOverlap, unlinkEffective,
        gsLease, gsMinted, gsPending, acqState, acqLease, acqAnswer, ourLeases, slotViol
       >>
    /\ UNCHANGED <<grantVars, deliveryVars, attentionVars, pinVars>>

\* OpenWritePolicy: newEpicSession writes sessions/<id>/policy.json (PolicyEpic
\* stamped with OpenOpID) under LockEpicOpening -> LockLifecycle.
\* Maps to newEpicSession, epic.go:670-706.
OpenWritePolicy ==
    /\ epicLock = "open"
    /\ openPC = "created_unpolicied"
    /\ epicPolicy' = epicPolicy \cup {openCurSess}
    /\ epicPolicyOpenOp' = [epicPolicyOpenOp EXCEPT ![openCurSess] = openCurOp]
    /\ openPC' = "policied"
    /\ UNCHANGED <<
        epicLock, openCurOp, openCurSess, closePC, closeCurOp, closeCurSess, closeSnapLinks,
        revivePC, reviveCurSess, hbPC, hbCurDigest, hbCurOp, hbCurSeq,
        rexSessions, everAllocated, sessionIsEpic, activeLinks,
        lcExists, lcState, lcOpenOp, lcOpenedAt, lcClosedLinks,
        lcHBDigest, lcHBOps, storedHBSeq, storedHBDigest, storedHBOp,
        openOpState, openOpSess, openOpPrior, closeOpState, closeOpSess, closeOpLinks,
        createdByOp, maxLCRankSeen, everClosed, everSeqDigest, everHBOpSeq,
        hbPanicked, hbLostStored, revivedClosed, closeReviveOverlap, unlinkEffective,
        slotVars, grantVars, deliveryVars, attentionVars, pinVars
       >>

\* OpenCrashBeforeOpRecord: Ambiguous NewSession timeout (created_unpolicied)
\* or PutEpicOp failure/crash after policy write (policied): op stays in
\* EpicCreating with SessionID = NONE and LockEpicLifecycle is released.
\* Maps to epic.go:587-606, 627-635.
OpenCrashBeforeOpRecord ==
    /\ epicLock = "open"
    /\ openPC \in {"created_unpolicied", "policied"}
    /\ epicLock' = "free"
    /\ openPC' = "idle"
    /\ openCurOp' = NONE
    /\ openCurSess' = NONE
    /\ UNCHANGED <<
        closePC, closeCurOp, closeCurSess, closeSnapLinks,
        revivePC, reviveCurSess, hbPC, hbCurDigest, hbCurOp, hbCurSeq,
        rexSessions, everAllocated, sessionIsEpic, epicPolicy, epicPolicyOpenOp, activeLinks,
        lcExists, lcState, lcOpenOp, lcOpenedAt, lcClosedLinks,
        lcHBDigest, lcHBOps, storedHBSeq, storedHBDigest, storedHBOp,
        openOpState, openOpSess, openOpPrior, closeOpState, closeOpSess, closeOpLinks,
        createdByOp, maxLCRankSeen, everClosed, everSeqDigest, everHBOpSeq,
        hbPanicked, hbLostStored, revivedClosed, closeReviveOverlap, unlinkEffective,
        slotVars, grantVars, deliveryVars, attentionVars, pinVars
       >>

\* OpenRecordOpPartial: advanceEpic writes PutEpicOp(EpicPartialStart, SessionID)
\* FIRST (epic_lifecycle.go:155-159, from epic.go:629).
OpenRecordOpPartial ==
    /\ epicLock = "open"
    /\ openPC = "policied"
    /\ LET op == openCurOp
           s  == openCurSess
       IN /\ openOpState' = [openOpState EXCEPT ![op] = AdvanceOpenOp(@, "partial_start")]
          /\ openOpSess' = [openOpSess EXCEPT ![op] = s]
          /\ openOpPrior' = [openOpPrior EXCEPT ![op] = {}]
          /\ openPC' = "op_written"
    /\ UNCHANGED <<
        epicLock, openCurOp, openCurSess, closePC, closeCurOp, closeCurSess, closeSnapLinks,
        revivePC, reviveCurSess, hbPC, hbCurDigest, hbCurOp, hbCurSeq,
        rexSessions, everAllocated, sessionIsEpic, epicPolicy, epicPolicyOpenOp, activeLinks,
        lcExists, lcState, lcOpenOp, lcOpenedAt, lcClosedLinks,
        lcHBDigest, lcHBOps, storedHBSeq, storedHBDigest, storedHBOp,
        closeOpState, closeOpSess, closeOpLinks,
        createdByOp, maxLCRankSeen, everClosed, everSeqDigest, everHBOpSeq,
        hbPanicked, hbLostStored, revivedClosed, closeReviveOverlap, unlinkEffective,
        slotVars, grantVars, deliveryVars, attentionVars, pinVars
       >>

\* OpenCrashAfterOpWrite: crash between PutEpicOp(partial_start|opened) and
\* PutEpicLifecycle(partial_start|opened) (epic_lifecycle.go:155-160).
OpenCrashAfterOpWrite ==
    /\ epicLock = "open"
    /\ openPC \in {"op_written", "opened_op_written"}
    /\ epicLock' = "free"
    /\ openPC' = "idle"
    /\ openCurOp' = NONE
    /\ openCurSess' = NONE
    /\ UNCHANGED <<
        closePC, closeCurOp, closeCurSess, closeSnapLinks,
        revivePC, reviveCurSess, hbPC, hbCurDigest, hbCurOp, hbCurSeq,
        rexSessions, everAllocated, sessionIsEpic, epicPolicy, epicPolicyOpenOp, activeLinks,
        lcExists, lcState, lcOpenOp, lcOpenedAt, lcClosedLinks,
        lcHBDigest, lcHBOps, storedHBSeq, storedHBDigest, storedHBOp,
        openOpState, openOpSess, openOpPrior, closeOpState, closeOpSess, closeOpLinks,
        createdByOp, maxLCRankSeen, everClosed, everSeqDigest, everHBOpSeq,
        hbPanicked, hbLostStored, revivedClosed, closeReviveOverlap, unlinkEffective,
        slotVars, grantVars, deliveryVars, attentionVars, pinVars
       >>

\* OpenRecordLCPartialAndUnlock: advanceEpic writes PutEpicLifecycle(partial_start),
\* releases LockEpicLifecycle, and moves to post-lock linking/awaiting.
\* Maps to advanceEpic epic_lifecycle.go:118-161 (PutEpicLifecycle at 160) + epic.go:629-631 + adoptCreated epic_lifecycle.go:523.
OpenRecordLCPartialAndUnlock ==
    /\ epicLock = "open"
    /\ openPC = "op_written"
    /\ LET op == openCurOp
           s  == openCurSess
           newSt == AdvanceLC(lcState[s], "partial_start")
       IN /\ lcExists' = [lcExists EXCEPT ![s] = TRUE]
          /\ lcState' = [lcState EXCEPT ![s] = newSt]
          /\ lcOpenOp' = [lcOpenOp EXCEPT ![s] = IF @ = NONE THEN op ELSE @]
          /\ lcOpenedAt' = [lcOpenedAt EXCEPT ![s] = TRUE]
          /\ maxLCRankSeen' = [maxLCRankSeen EXCEPT ![s] = IF LCRank(newSt) > @ THEN LCRank(newSt) ELSE @]
          /\ epicLock' = "free"
          /\ openPC' = "idle"
          /\ openCurOp' = NONE
          /\ openCurSess' = NONE
    /\ UNCHANGED <<
        closePC, closeCurOp, closeCurSess, closeSnapLinks,
        revivePC, reviveCurSess, hbPC, hbCurDigest, hbCurOp, hbCurSeq,
        rexSessions, everAllocated, sessionIsEpic, epicPolicy, epicPolicyOpenOp, activeLinks,
        lcClosedLinks, lcHBDigest, lcHBOps, storedHBSeq, storedHBDigest, storedHBOp,
        openOpState, openOpSess, openOpPrior, closeOpState, closeOpSess, closeOpLinks,
        createdByOp, everClosed, everSeqDigest, everHBOpSeq,
        hbPanicked, hbLostStored, revivedClosed, closeReviveOverlap, unlinkEffective,
        slotVars, grantVars, deliveryVars, attentionVars, pinVars
       >>

\* OpenAdoptWriteOp: retry of an EpicCreating open op acquires LockEpicLifecycle,
\* reconciles the unique unambiguous fresh Epic session found in Rex, and writes
\* PutEpicOp(EpicPartialStart, SessionID) FIRST (epic_lifecycle.go:155-159, from adoptCreated 521-525).
\* Reuses openPC = "op_written" so OpenCrashAfterOpWrite and
\* OpenRecordLCPartialAndUnlock model the separate PutEpicLifecycle write and
\* intervening crash window identically to initial OpenRecordOpPartial (S4-5).
OpenAdoptWriteOp(op) ==
    /\ epicLock = "free"
    /\ openPC = "idle"
    /\ openOpState[op] = "creating"
    /\ openOpSess[op] = NONE
    \* Only evidence of this open binds (adoptCreated): the session its own
    \* policy or lifecycle names, else the one its lead of this
    \* launch was first adopted in: the identity carries the digest of the
    \* reservation token the op recorded (a later launch reusing the handle
    \* carries another) and the session that adoption ran in (LaunchedIn,
    \* which a resume elsewhere does not move), and only a session the op
    \* created holds that first adoption (createdByOp stands for it). The
    \* label alone binds nothing.
    /\ LET fresh == AdoptFresh(op)
           rec == RecordedSessionForOpen(op)
           owned == IF rec # {} THEN rec \cap fresh ELSE fresh \cap createdByOp[op]
       IN /\ Cardinality(owned) = 1
          /\ LET s == CHOOSE x \in owned : TRUE
             IN /\ sessionIsEpic[s]
                /\ epicLock' = "open"
                /\ openPC' = "op_written"
                /\ openCurOp' = op
                /\ openCurSess' = s
                /\ openOpState' = [openOpState EXCEPT ![op] = AdvanceOpenOp(@, "partial_start")]
                /\ openOpSess' = [openOpSess EXCEPT ![op] = s]
                /\ openOpPrior' = [openOpPrior EXCEPT ![op] = {}]
    /\ UNCHANGED <<
        closePC, closeCurOp, closeCurSess, closeSnapLinks,
        revivePC, reviveCurSess, hbPC, hbCurDigest, hbCurOp, hbCurSeq,
        rexSessions, everAllocated, sessionIsEpic, epicPolicy, epicPolicyOpenOp, activeLinks,
        lcExists, lcState, lcOpenOp, lcOpenedAt, lcClosedLinks,
        lcHBDigest, lcHBOps, storedHBSeq, storedHBDigest, storedHBOp,
        closeOpState, closeOpSess, closeOpLinks,
        createdByOp, maxLCRankSeen, everClosed, everSeqDigest, everHBOpSeq,
        hbPanicked, hbLostStored, revivedClosed, closeReviveOverlap, unlinkEffective,
        slotVars, grantVars, deliveryVars, attentionVars, pinVars
       >>

\* OpenAdoptRecorded: retry of an EpicCreating open op whose persisted
\* lifecycle or session policy names a session for op.OpID
\* (recordedSessionForOpenOp) that Rex no longer shows as a new session,
\* whatever strangers of its label it does show, binds op to that session via bindCreatingOpen,
\* and releases LockEpicLifecycle so reconcileOpen fails closed without creating
\* a second Rex session. Maps to epic_lifecycle.go:304-327, 549-550, 506-511.
OpenAdoptRecorded(op) ==
    /\ epicLock = "free"
    /\ openPC = "idle"
    /\ openOpState[op] = "creating"
    /\ openOpSess[op] = NONE
    /\ RecordedSessionForOpen(op) \ AdoptFresh(op) # {}
    /\ LET s == CHOOSE x \in RecordedSessionForOpen(op) \ AdoptFresh(op) : TRUE
       IN /\ openOpState' = [openOpState EXCEPT ![op] = AdvanceOpenOp(@, "partial_start")]
          /\ openOpSess' = [openOpSess EXCEPT ![op] = s]
          /\ openOpPrior' = [openOpPrior EXCEPT ![op] = {}]
    /\ UNCHANGED <<
        epicLock, openPC, openCurOp, openCurSess,
        closePC, closeCurOp, closeCurSess, closeSnapLinks,
        revivePC, reviveCurSess, hbPC, hbCurDigest, hbCurOp, hbCurSeq,
        rexSessions, everAllocated, sessionIsEpic, epicPolicy, epicPolicyOpenOp, activeLinks,
        lcExists, lcState, lcOpenOp, lcOpenedAt, lcClosedLinks,
        lcHBDigest, lcHBOps, storedHBSeq, storedHBDigest, storedHBOp,
        closeOpState, closeOpSess, closeOpLinks,
        createdByOp, maxLCRankSeen, everClosed, everSeqDigest, everHBOpSeq,
        hbPanicked, hbLostStored, revivedClosed, closeReviveOverlap, unlinkEffective,
        slotVars, grantVars, deliveryVars, attentionVars, pinVars
       >>

\* OpenLinkSession: linkEpic (epic.go:278-303) / Env.link (gateway.go:994-1053)
\* acquires LockEpicLifecycle, checks Store.EpicLifecycle (lcState # "closed")
\* and Rex.InspectSession (s \in rexSessions) via checkLinkableEpic, and writes
\* Store.PutLink atomically against CloseEpicFor. Maps to epic.go:263-303, 645, epic_lifecycle.go:221.
OpenLinkSession(op, l) ==
    /\ epicLock = "free"
    /\ openOpSess[op] # NONE
    /\ LET s == openOpSess[op]
       IN /\ s \in rexSessions
          /\ lcState[s] # "closed"
          /\ l \notin activeLinks[s]
          /\ activeLinks' = [activeLinks EXCEPT ![s] = @ \cup {l}]
    /\ UNCHANGED <<
        epicLock, openPC, openCurOp, openCurSess,
        closePC, closeCurOp, closeCurSess, closeSnapLinks,
        revivePC, reviveCurSess, hbPC, hbCurDigest, hbCurOp, hbCurSeq,
        rexSessions, everAllocated, sessionIsEpic, epicPolicy, epicPolicyOpenOp,
        lcExists, lcState, lcOpenOp, lcOpenedAt, lcClosedLinks,
        lcHBDigest, lcHBOps, storedHBSeq, storedHBDigest, storedHBOp,
        openOpState, openOpSess, openOpPrior, closeOpState, closeOpSess, closeOpLinks,
        createdByOp, maxLCRankSeen, everClosed, everSeqDigest, everHBOpSeq,
        hbPanicked, hbLostStored, revivedClosed, closeReviveOverlap, unlinkEffective,
        slotVars, grantVars, deliveryVars, attentionVars, pinVars
       >>

\* ManualLinkSession: direct Env.Link(ctx, loc, s, true) on any live non-closed
\* session s (including one whose open op crashed before PutEpicOp), serialized
\* under LockEpicLifecycle via checkLinkableEpic. Maps to gateway.go:994-1053.
ManualLinkSession(s, l) ==
    /\ epicLock = "free"
    /\ s \in rexSessions
    /\ lcState[s] # "closed"
    /\ l \notin activeLinks[s]
    /\ activeLinks' = [activeLinks EXCEPT ![s] = @ \cup {l}]
    /\ UNCHANGED <<
        epicLock, openPC, openCurOp, openCurSess,
        closePC, closeCurOp, closeCurSess, closeSnapLinks,
        revivePC, reviveCurSess, hbPC, hbCurDigest, hbCurOp, hbCurSeq,
        rexSessions, everAllocated, sessionIsEpic, epicPolicy, epicPolicyOpenOp,
        lcExists, lcState, lcOpenOp, lcOpenedAt, lcClosedLinks,
        lcHBDigest, lcHBOps, storedHBSeq, storedHBDigest, storedHBOp,
        openOpState, openOpSess, openOpPrior, closeOpState, closeOpSess, closeOpLinks,
        createdByOp, maxLCRankSeen, everClosed, everSeqDigest, everHBOpSeq,
        hbPanicked, hbLostStored, revivedClosed, closeReviveOverlap, unlinkEffective,
        slotVars, grantVars, deliveryVars, attentionVars, pinVars
       >>

\* OpenAdvanceOpOpened: post-lock lockedAdvanceEpic(EpicOpened) acquires
\* LockEpicLifecycle and writes PutEpicOp(EpicOpened) FIRST before writing
\* PutEpicLifecycle(EpicOpened) (epic.go:650, epic_lifecycle.go:164-171, 155-160, 229) (S4-5).
OpenAdvanceOpOpened(op) ==
    /\ epicLock = "free"
    /\ openPC = "idle"
    /\ openOpSess[op] # NONE
    /\ openOpState[op] # "opened"
    /\ epicLock' = "open"
    /\ openPC' = "opened_op_written"
    /\ openCurOp' = op
    /\ openCurSess' = openOpSess[op]
    /\ openOpState' = [openOpState EXCEPT ![op] = AdvanceOpenOp(@, "opened")]
    /\ UNCHANGED <<
        closePC, closeCurOp, closeCurSess, closeSnapLinks,
        revivePC, reviveCurSess, hbPC, hbCurDigest, hbCurOp, hbCurSeq,
        rexSessions, everAllocated, sessionIsEpic, epicPolicy, epicPolicyOpenOp, activeLinks,
        lcExists, lcState, lcOpenOp, lcOpenedAt, lcClosedLinks,
        lcHBDigest, lcHBOps, storedHBSeq, storedHBDigest, storedHBOp,
        openOpSess, openOpPrior, closeOpState, closeOpSess, closeOpLinks,
        createdByOp, maxLCRankSeen, everClosed, everSeqDigest, everHBOpSeq,
        hbPanicked, hbLostStored, revivedClosed, closeReviveOverlap, unlinkEffective,
        slotVars, grantVars, deliveryVars, attentionVars, pinVars
       >>

\* OpenRecordLCOpenedAndUnlock: second durable write of lockedAdvanceEpic(EpicOpened):
\* persists PutEpicLifecycle(AdvanceLC(lcState[s], "opened")) and releases lock.
\* Maps to epic_lifecycle.go:160.
OpenRecordLCOpenedAndUnlock ==
    /\ epicLock = "open"
    /\ openPC = "opened_op_written"
    /\ LET op == openCurOp
           s  == openCurSess
           newSt == AdvanceLC(lcState[s], "opened")
       IN /\ lcExists' = [lcExists EXCEPT ![s] = TRUE]
          /\ lcState' = [lcState EXCEPT ![s] = newSt]
          /\ lcOpenOp' = [lcOpenOp EXCEPT ![s] = IF @ = NONE THEN op ELSE @]
          /\ lcOpenedAt' = [lcOpenedAt EXCEPT ![s] = TRUE]
          /\ maxLCRankSeen' = [maxLCRankSeen EXCEPT ![s] = IF LCRank(newSt) > @ THEN LCRank(newSt) ELSE @]
          /\ epicLock' = "free"
          /\ openPC' = "idle"
          /\ openCurOp' = NONE
          /\ openCurSess' = NONE
    /\ UNCHANGED <<
        closePC, closeCurOp, closeCurSess, closeSnapLinks,
        revivePC, reviveCurSess, hbPC, hbCurDigest, hbCurOp, hbCurSeq,
        rexSessions, everAllocated, sessionIsEpic, epicPolicy, epicPolicyOpenOp, activeLinks,
        lcClosedLinks, lcHBDigest, lcHBOps, storedHBSeq, storedHBDigest, storedHBOp,
        openOpState, openOpSess, openOpPrior, closeOpState, closeOpSess, closeOpLinks,
        createdByOp, everClosed, everSeqDigest, everHBOpSeq,
        hbPanicked, hbLostStored, revivedClosed, closeReviveOverlap, unlinkEffective,
        slotVars, grantVars, deliveryVars, attentionVars, pinVars
       >>

\* OpenRecordLCRetry: reconcileOpen replay passes closed/session checks
\* (epic_lifecycle.go:198-205), re-evaluates both panes' readiness independently
\* of openOpState[op] (ready \in {TRUE, FALSE}, lines 224-228), and when
\* op.Advance(target) is false (op rank >= target rank), executes
\* PutEpicLifecycle(AdvanceLC(lcState[s], target)) directly under
\* LockEpicLifecycle (lines 155-160, 229). Even when openOpState[op] = "opened",
\* an unready pane (ready = FALSE) requests "partial_start", while AdvanceLC
\* still preserves monotonic lcState rank when lifecycle.json already exists.
OpenRecordLCRetry(op, ready) ==
    /\ epicLock = "free"
    /\ openPC = "idle"
    /\ openOpSess[op] # NONE
    /\ openOpState[op] \in {"partial_start", "opened"}
    /\ LET s == openOpSess[op]
           target == IF ready THEN "opened" ELSE "partial_start"
           newSt == AdvanceLC(lcState[s], target)
       IN /\ lcState[s] # "closed"
          /\ s \in rexSessions
          /\ OpenOpRank(openOpState[op]) >= OpenOpRank(target)
          /\ (~lcExists[s] \/ newSt # lcState[s])
          /\ lcExists' = [lcExists EXCEPT ![s] = TRUE]
          /\ lcState' = [lcState EXCEPT ![s] = newSt]
          /\ lcOpenOp' = [lcOpenOp EXCEPT ![s] = IF @ = NONE THEN op ELSE @]
          /\ lcOpenedAt' = [lcOpenedAt EXCEPT ![s] = TRUE]
          /\ maxLCRankSeen' = [maxLCRankSeen EXCEPT ![s] = IF LCRank(newSt) > @ THEN LCRank(newSt) ELSE @]
    /\ UNCHANGED <<
        epicLock, openPC, openCurOp, openCurSess,
        closePC, closeCurOp, closeCurSess, closeSnapLinks,
        revivePC, reviveCurSess, hbPC, hbCurDigest, hbCurOp, hbCurSeq,
        rexSessions, everAllocated, sessionIsEpic, epicPolicy, epicPolicyOpenOp, activeLinks,
        lcClosedLinks, lcHBDigest, lcHBOps, storedHBSeq, storedHBDigest, storedHBOp,
        openOpState, openOpSess, openOpPrior, closeOpState, closeOpSess, closeOpLinks,
        createdByOp, everClosed, everSeqDigest, everHBOpSeq,
        hbPanicked, hbLostStored, revivedClosed, closeReviveOverlap, unlinkEffective,
        slotVars, grantVars, deliveryVars, attentionVars, pinVars
       >>

\* StrangerCreate: an unrelated session appears in Rex (e.g. non-epic shell or
\* another Epic of the same label), exercising adoptCreated's refusal to guess.
StrangerCreate(isEpic) ==
    /\ AllowStranger
    /\ epicLock = "free"
    /\ AvailableSessions # {}
    /\ LET s == PickSession
       IN /\ rexSessions' = rexSessions \cup {s}
          /\ everAllocated' = everAllocated \cup {s}
          /\ sessionIsEpic' = [sessionIsEpic EXCEPT ![s] = isEpic]
    /\ UNCHANGED <<
        epicLock, openPC, openCurOp, openCurSess,
        closePC, closeCurOp, closeCurSess, closeSnapLinks,
        revivePC, reviveCurSess, hbPC, hbCurDigest, hbCurOp, hbCurSeq,
        epicPolicy, epicPolicyOpenOp, activeLinks,
        lcExists, lcState, lcOpenOp, lcOpenedAt, lcClosedLinks,
        lcHBDigest, lcHBOps, storedHBSeq, storedHBDigest, storedHBOp,
        openOpState, openOpSess, openOpPrior, closeOpState, closeOpSess, closeOpLinks,
        createdByOp, maxLCRankSeen, everClosed, everSeqDigest, everHBOpSeq,
        hbPanicked, hbLostStored, revivedClosed, closeReviveOverlap, unlinkEffective,
        slotVars, grantVars, deliveryVars, attentionVars, pinVars
       >>

\* StrangerClose: operator manually closes an unrelated stranger session in Rex
\* (as createdSession's op_id_unproven refusal, epic_lifecycle.go:569, advises: "close the ones that are not its Epic").
StrangerClose(s) ==
    /\ AllowStranger
    /\ epicLock = "free"
    /\ s \in rexSessions
    /\ ~IsCloseTarget(s)
    /\ \A op \in OpenOps : s \notin createdByOp[op]
    /\ rexSessions' = rexSessions \ {s}
    /\ UNCHANGED <<
        epicLock, openPC, openCurOp, openCurSess,
        closePC, closeCurOp, closeCurSess, closeSnapLinks,
        revivePC, reviveCurSess, hbPC, hbCurDigest, hbCurOp, hbCurSeq,
        everAllocated, sessionIsEpic, epicPolicy, epicPolicyOpenOp, activeLinks,
        lcExists, lcState, lcOpenOp, lcOpenedAt, lcClosedLinks,
        lcHBDigest, lcHBOps, storedHBSeq, storedHBDigest, storedHBOp,
        openOpState, openOpSess, openOpPrior, closeOpState, closeOpSess, closeOpLinks,
        createdByOp, maxLCRankSeen, everClosed, everSeqDigest, everHBOpSeq,
        hbPanicked, hbLostStored, revivedClosed, closeReviveOverlap, unlinkEffective,
        slotVars, grantVars, deliveryVars, attentionVars, pinVars
       >>

\* =========================================================================
\* 2. HAND-BACK (handback.go:60-240, store/epic_lifecycle.go:141-181)
\* =========================================================================
\* Runs on PrimarySession once PrimarySession has been created (including
\* racing after Close when handBackCaller passed before Close took the lock).
\* Each step that starts one (hbPC = "idle") is refused once closing.json
\* stands (refuseHandBackAfterFence, handback.go:71-78, under the same lock).

\* HandBackBackfill: if storedHB exists on disk (e.g., first hand-back whose
\* PutEpicLifecycle failed) and is not yet listed under (seq, digest) in
\* lcHBDigest, recordHandBack backfills it into lifecycle.json BEFORE any
\* new report can replace it. Maps to handback.go:154-175.
HandBackBackfill ==
    /\ epicLock = "free"
    /\ hbPC = "idle"
    /\ ~closingFence
    /\ storedHBSeq > 0
    /\ storedHBRev # 0
    /\ ~HasHB(storedHBSeq, storedHBDigest)
    /\ LET latest == LatestHBSeq
           conflictAtSeq == lcHBDigest[storedHBSeq] # NONE
           targetSeq == IF conflictAtSeq THEN latest + 1 ELSE storedHBSeq
       IN /\ targetSeq \in SeqRange
          /\ LET wouldPanic == lcHBDigest[targetSeq] # NONE /\ lcHBDigest[targetSeq] # storedHBDigest
                 newSt == AdvanceLC(lcState[PrimarySession], "hand_back")
             IN /\ hbPanicked' = (hbPanicked \/ wouldPanic)
                /\ lcExists' = [lcExists EXCEPT ![PrimarySession] = TRUE]
                /\ lcState' = [lcState EXCEPT ![PrimarySession] = newSt]
                /\ lcHBDigest' = [lcHBDigest EXCEPT ![targetSeq] = storedHBDigest]
                /\ lcHBRev' = [lcHBRev EXCEPT ![targetSeq] = storedHBRev]
                /\ lcHBOps' = [lcHBOps EXCEPT ![targetSeq] =
                      IF storedHBOp # NONE THEN @ \cup {storedHBOp} ELSE @]
                /\ everSeqDigest' = [everSeqDigest EXCEPT ![targetSeq] =
                      IF @ = NONE THEN storedHBDigest ELSE @]
                /\ everHBOpSeq' = IF storedHBOp # NONE /\ everHBOpSeq[storedHBOp] = 0
                                  THEN [everHBOpSeq EXCEPT ![storedHBOp] = targetSeq]
                                  ELSE everHBOpSeq
                /\ maxLCRankSeen' = [maxLCRankSeen EXCEPT ![PrimarySession] =
                      IF LCRank(newSt) > @ THEN LCRank(newSt) ELSE @]
                /\ claimState' = VoidClaim(claimState)
    /\ UNCHANGED <<
        epicLock, openPC, openCurOp, openCurSess,
        closePC, closeCurOp, closeCurSess, closeSnapLinks,
        revivePC, reviveCurSess, hbPC, hbCurDigest, hbCurOp, hbCurSeq,
        rexSessions, everAllocated, sessionIsEpic, epicPolicy, epicPolicyOpenOp, activeLinks,
        lcOpenOp, lcOpenedAt, lcClosedLinks,
        storedHBSeq, storedHBDigest, storedHBOp,
        openOpState, openOpSess, openOpPrior, closeOpState, closeOpSess, closeOpLinks,
        createdByOp, everClosed, hbLostStored,
        revivedClosed, closeReviveOverlap, unlinkEffective,
        slotVars, grantHead, amDone, amBase, closingFence, workEpoch, claimRev, claimSeq, claimDigest,
        claimEpoch, attempt, attemptKey, remoteOutcome, pubInFlight, pubOutcome, landedKey, storedHBRev, hostActivated,
        closeOpEpoch, closeCurEpoch, attentionVars, pinVars
       >>

\* HandBackFirstStore: !hasLatest (lifecycle lists no hand-backs yet) and no
\* unbackfilled storedHB: writes hand-back.json at Seq 1 FIRST (handback.go:196-202).
\* Admits eligible live-lead / legacy Epics even when lifecycle.json is absent
\* (handback.go:146-148 seeds lifecycle from absence after storing Seq 1) (S4-4).
HandBackFirstStore(d, hop, rev) ==
    /\ epicLock = "free"
    /\ hbPC = "idle"
    /\ ~closingFence
    /\ PrimarySession \in everAllocated
    /\ sessionIsEpic[PrimarySession]
    /\ LatestHBSeq = 0
    /\ storedHBSeq = 0
    \* The report's declared revision is checked against the head before
    \* the first hand-back is stored.
    /\ rev = grantHead
    /\ epicLock' = "handback"
    /\ hbPC' = "first_stored"
    /\ hbCurDigest' = d
    /\ hbCurOp' = hop
    /\ hbCurSeq' = 1
    /\ storedHBSeq' = 1
    /\ storedHBDigest' = d
    /\ storedHBOp' = hop
    /\ storedHBRev' = rev
    /\ claimState' = VoidClaim(claimState)
    /\ UNCHANGED <<
        openPC, openCurOp, openCurSess,
        closePC, closeCurOp, closeCurSess, closeSnapLinks,
        revivePC, reviveCurSess,
        rexSessions, everAllocated, sessionIsEpic, epicPolicy, epicPolicyOpenOp, activeLinks,
        lcExists, lcState, lcOpenOp, lcOpenedAt, lcClosedLinks,
        lcHBDigest, lcHBOps,
        openOpState, openOpSess, openOpPrior, closeOpState, closeOpSess, closeOpLinks,
        createdByOp, maxLCRankSeen, everClosed, everSeqDigest, everHBOpSeq,
        hbPanicked, hbLostStored, revivedClosed, closeReviveOverlap, unlinkEffective,
        slotVars, grantHead, amDone, amBase, lcHBRev, closingFence, workEpoch, claimRev, claimSeq, claimDigest, claimEpoch,
        attempt, attemptKey, remoteOutcome, pubInFlight, pubOutcome, landedKey, hostActivated, closeOpEpoch, closeCurEpoch,
        attentionVars, pinVars
       >>

\* HandBackFirstRecordLC: completes first hand-back by calling NoteHandBack(1)
\* and PutEpicLifecycle (handback.go:203-207).
HandBackFirstRecordLC ==
    /\ epicLock = "handback"
    /\ hbPC = "first_stored"
    /\ LET q == hbCurSeq
           d == hbCurDigest
           hop == hbCurOp
           wouldPanic == lcHBDigest[q] # NONE /\ lcHBDigest[q] # d
           newSt == AdvanceLC(lcState[PrimarySession], "hand_back")
       IN /\ hbPanicked' = (hbPanicked \/ wouldPanic)
          /\ lcExists' = [lcExists EXCEPT ![PrimarySession] = TRUE]
          /\ lcState' = [lcState EXCEPT ![PrimarySession] = newSt]
          /\ lcHBDigest' = [lcHBDigest EXCEPT ![q] = d]
          /\ lcHBRev' = [lcHBRev EXCEPT ![q] = storedHBRev]
          /\ lcHBOps' = [lcHBOps EXCEPT ![q] = IF hop # NONE THEN @ \cup {hop} ELSE @]
          /\ everSeqDigest' = [everSeqDigest EXCEPT ![q] = IF @ = NONE THEN d ELSE @]
          /\ everHBOpSeq' = IF hop # NONE /\ everHBOpSeq[hop] = 0
                            THEN [everHBOpSeq EXCEPT ![hop] = q]
                            ELSE everHBOpSeq
          /\ maxLCRankSeen' = [maxLCRankSeen EXCEPT ![PrimarySession] =
                IF LCRank(newSt) > @ THEN LCRank(newSt) ELSE @]
          /\ epicLock' = "free"
          /\ hbPC' = "idle"
          /\ hbCurDigest' = NONE
          /\ hbCurOp' = NONE
          /\ hbCurSeq' = 0
    /\ UNCHANGED <<
        openPC, openCurOp, openCurSess,
        closePC, closeCurOp, closeCurSess, closeSnapLinks,
        revivePC, reviveCurSess,
        rexSessions, everAllocated, sessionIsEpic, epicPolicy, epicPolicyOpenOp, activeLinks,
        lcOpenOp, lcOpenedAt, lcClosedLinks,
        storedHBSeq, storedHBDigest, storedHBOp,
        openOpState, openOpSess, openOpPrior, closeOpState, closeOpSess, closeOpLinks,
        createdByOp, everClosed, hbLostStored,
        revivedClosed, closeReviveOverlap, unlinkEffective,
        slotVars, grantHead, amDone, amBase, closingFence, deliveryVars, attentionVars, pinVars
       >>

\* HandBackCrashMidOp: failure/crash between storeHandBack and PutEpicLifecycle
\* (first_stored) OR between PutEpicLifecycle and storeHandBack (next_listed).
\* Releases LockEpicLifecycle leaving the first durable write on disk.
HandBackCrashMidOp ==
    /\ epicLock = "handback"
    /\ hbPC \in {"first_stored", "next_listed"}
    /\ epicLock' = "free"
    /\ hbPC' = "idle"
    /\ hbCurDigest' = NONE
    /\ hbCurOp' = NONE
    /\ hbCurSeq' = 0
    /\ UNCHANGED <<
        openPC, openCurOp, openCurSess,
        closePC, closeCurOp, closeCurSess, closeSnapLinks,
        revivePC, reviveCurSess,
        rexSessions, everAllocated, sessionIsEpic, epicPolicy, epicPolicyOpenOp, activeLinks,
        lcExists, lcState, lcOpenOp, lcOpenedAt, lcClosedLinks,
        lcHBDigest, lcHBOps, storedHBSeq, storedHBDigest, storedHBOp,
        openOpState, openOpSess, openOpPrior, closeOpState, closeOpSess, closeOpLinks,
        createdByOp, maxLCRankSeen, everClosed, everSeqDigest, everHBOpSeq,
        hbPanicked, hbLostStored, revivedClosed, closeReviveOverlap, unlinkEffective,
        slotVars, grantVars, deliveryVars, attentionVars, pinVars
       >>

\* HandBackSameReportBindOp: same digest as latest and already stored at latest.Seq,
\* and the report declares the same revision the seq was listed at; binds hop to
\* latest.Seq (NoteHandBackOp) without changing Seq or storedHB. A report whose
\* declared revision differs from the listed one is not a retry of it.
\* Maps to handback.go:176-189, 208-220.
HandBackSameReportBindOp(d, hop, rev) ==
    /\ epicLock = "free"
    /\ hbPC = "idle"
    /\ ~closingFence
    /\ LatestHBSeq > 0
    /\ (storedHBSeq = 0 \/ HasHB(storedHBSeq, storedHBDigest))
    /\ rev = grantHead
    /\ LET latest == LatestHBSeq
       IN /\ latest > ActiveReworkSeq
          /\ lcHBDigest[latest] = d
          /\ lcHBRev[latest] = rev
          /\ storedHBSeq = latest
          /\ storedHBDigest = d
          /\ hop # NONE
          /\ hop \notin lcHBOps[latest]
          \* Op-id check (handback.go:176-189): refuse if hop bound to another digest
          /\ ~\E q \in SeqRange : hop \in lcHBOps[q] /\ lcHBDigest[q] # d
          /\ ~\E q \in SeqRange : hop \in lcHBOps[q] /\ q # latest
          /\ lcHBOps' = [lcHBOps EXCEPT ![latest] = @ \cup {hop}]
          /\ everHBOpSeq' = IF everHBOpSeq[hop] = 0
                            THEN [everHBOpSeq EXCEPT ![hop] = latest]
                            ELSE everHBOpSeq
    /\ UNCHANGED <<
        epicLock, openPC, openCurOp, openCurSess,
        closePC, closeCurOp, closeCurSess, closeSnapLinks,
        revivePC, reviveCurSess, hbPC, hbCurDigest, hbCurOp, hbCurSeq,
        rexSessions, everAllocated, sessionIsEpic, epicPolicy, epicPolicyOpenOp, activeLinks,
        lcExists, lcState, lcOpenOp, lcOpenedAt, lcClosedLinks,
        lcHBDigest, storedHBSeq, storedHBDigest, storedHBOp,
        openOpState, openOpSess, openOpPrior, closeOpState, closeOpSess, closeOpLinks,
        createdByOp, maxLCRankSeen, everClosed, everSeqDigest,
        hbPanicked, hbLostStored, revivedClosed, closeReviveOverlap, unlinkEffective,
        slotVars, grantVars, deliveryVars, attentionVars, pinVars
       >>

\* HandBackListInLifecycle: subsequent hand-back (either retrying an unstored
\* latest.Digest at latest.Seq, or numbering a new digest at latest.Seq + 1):
\* lists it in lifecycle.json FIRST (NoteHandBack + NoteHandBackOp + PutEpicLifecycle)
\* before overwriting hand-back.json. Maps to handback.go:176-189, 221-235.
HandBackListInLifecycle(d, hop, rev) ==
    /\ epicLock = "free"
    /\ hbPC = "idle"
    /\ ~closingFence
    /\ LatestHBSeq > 0
    /\ (storedHBSeq = 0 \/ HasHB(storedHBSeq, storedHBDigest))
    \* The report's declared revision is checked against the head before
    \* recording or replaying (handback.go declared revision).
    /\ rev = grantHead
    \* Op-id check (handback.go:176-189): if hop already accepted for any Seq,
    \* mismatch or pre-rework op reuse is refused and replaced earlier Seq returns without modifying state.
    /\ (hop = NONE \/ ~\E q \in SeqRange : hop \in lcHBOps[q] /\ (lcHBDigest[q] # d \/ lcHBRev[q] # rev \/ q # LatestHBSeq \/ q <= ActiveReworkSeq))
    /\ LET latest == LatestHBSeq
           isUnstoredRetry == (lcHBDigest[latest] = d /\ lcHBRev[latest] = rev /\ (storedHBSeq # latest \/ storedHBDigest # d))
           isNewReport     == (lcHBDigest[latest] # d \/ lcHBRev[latest] # rev \/ (latest <= ActiveReworkSeq /\ (hop = NONE \/ ~\E q \in SeqRange : hop \in lcHBOps[q])))
       IN /\ (isUnstoredRetry \/ isNewReport)
          /\ LET targetSeq == IF isUnstoredRetry THEN latest ELSE latest + 1
             IN /\ targetSeq \in SeqRange
                /\ LET wouldPanic == lcHBDigest[targetSeq] # NONE /\ lcHBDigest[targetSeq] # d
                       newSt == AdvanceLC(lcState[PrimarySession], "hand_back")
                   IN /\ hbPanicked' = (hbPanicked \/ wouldPanic)
                      /\ lcState' = [lcState EXCEPT ![PrimarySession] = newSt]
                      /\ lcHBDigest' = [lcHBDigest EXCEPT ![targetSeq] = d]
                      /\ lcHBRev' = [lcHBRev EXCEPT ![targetSeq] = rev]
                      /\ lcHBOps' = [lcHBOps EXCEPT ![targetSeq] =
                            IF hop # NONE THEN @ \cup {hop} ELSE @]
                      /\ everSeqDigest' = [everSeqDigest EXCEPT ![targetSeq] =
                            IF @ = NONE THEN d ELSE @]
                      /\ everHBOpSeq' = IF hop # NONE /\ everHBOpSeq[hop] = 0
                                        THEN [everHBOpSeq EXCEPT ![hop] = targetSeq]
                                        ELSE everHBOpSeq
                      /\ maxLCRankSeen' = [maxLCRankSeen EXCEPT ![PrimarySession] =
                            IF LCRank(newSt) > @ THEN LCRank(newSt) ELSE @]
                      /\ IF reworkPending > 0 /\ targetSeq > reworkPending
                         THEN /\ reworkSeq' = ActiveReworkSeq
                              /\ reworkPending' = 0
                         ELSE UNCHANGED <<reworkSeq, reworkPending>>
                      /\ claimState' = VoidClaim(claimState)
                      /\ epicLock' = "handback"
                      /\ hbPC' = "next_listed"
                      /\ hbCurDigest' = d
                      /\ hbCurOp' = hop
                      /\ hbCurSeq' = targetSeq
    /\ UNCHANGED <<
        openPC, openCurOp, openCurSess,
        closePC, closeCurOp, closeCurSess, closeSnapLinks,
        revivePC, reviveCurSess,
        rexSessions, everAllocated, sessionIsEpic, epicPolicy, epicPolicyOpenOp, activeLinks,
        lcExists, lcOpenOp, lcOpenedAt, lcClosedLinks,
        storedHBSeq, storedHBDigest, storedHBOp,
        openOpState, openOpSess, openOpPrior, closeOpState, closeOpSess, closeOpLinks,
        createdByOp, everClosed, hbLostStored,
        revivedClosed, closeReviveOverlap, unlinkEffective,
        slotVars, grantHead, amDone, amBase, closingFence, workEpoch, claimRev, claimSeq, claimDigest,
        claimEpoch, attempt, attemptKey, remoteOutcome, pubInFlight, pubOutcome, landedKey, storedHBRev, hostActivated,
        closeOpEpoch, closeCurEpoch, attentionVars, closeOpPin, closeCurPin, lcClosedPin
       >>

\* HandBackStoreListed: stores the already-listed hand-back into hand-back.json
\* and releases LockEpicLifecycle. Maps to handback.go:236-239.
HandBackStoreListed ==
    /\ epicLock = "handback"
    /\ hbPC = "next_listed"
    /\ LET replacedLost == (storedHBSeq > 0 /\ storedHBSeq # hbCurSeq /\ ~HasHB(storedHBSeq, storedHBDigest))
       IN /\ hbLostStored' = (hbLostStored \/ replacedLost)
          /\ storedHBSeq' = hbCurSeq
          /\ storedHBDigest' = hbCurDigest
          /\ storedHBOp' = hbCurOp
          /\ storedHBRev' = lcHBRev[hbCurSeq]
          /\ claimState' = VoidClaim(claimState)
          /\ epicLock' = "free"
          /\ hbPC' = "idle"
          /\ hbCurDigest' = NONE
          /\ hbCurOp' = NONE
          /\ hbCurSeq' = 0
    /\ UNCHANGED <<
        openPC, openCurOp, openCurSess,
        closePC, closeCurOp, closeCurSess, closeSnapLinks,
        revivePC, reviveCurSess,
        rexSessions, everAllocated, sessionIsEpic, epicPolicy, epicPolicyOpenOp, activeLinks,
        lcExists, lcState, lcOpenOp, lcOpenedAt, lcClosedLinks,
        lcHBDigest, lcHBOps,
        openOpState, openOpSess, openOpPrior, closeOpState, closeOpSess, closeOpLinks,
        createdByOp, maxLCRankSeen, everClosed, everSeqDigest, everHBOpSeq,
        hbPanicked, revivedClosed, closeReviveOverlap, unlinkEffective,
        slotVars, grantVars, workEpoch, claimRev, claimSeq, claimDigest, claimEpoch,
        attempt, attemptKey, remoteOutcome, pubInFlight, pubOutcome, landedKey, hostActivated, closeOpEpoch, closeCurEpoch,
        attentionVars, pinVars
       >>

\* =========================================================================
\* 3. CLOSE EPIC + --op-id & ClosedLinks (close.go, finishClose epic_lifecycle.go:662-776)
\* =========================================================================

\* CloseStartWithOp: closeEpic / replayClose with --op-id acquires LockEpicLifecycle.
\* - If op exists in "closing" and lcState[s] = "closed":
\*     (1) if closeOpLinks[cid] has grants missing from lcClosedLinks[s], merges
\*         them onto lifecycle.json FIRST (replayClose, close.go:791-800);
\*     (2) once lcClosedLinks[s] contains closeOpLinks[cid], advances op to "closed".
\* - If op exists in "closing" and lcState[s] # "closed": refuses on ambiguous
\*   creating open ops, binds any unique creating open op before KillSession, and
\*   enters finishClose.
\* - If op absent and lcState[s] = "closed": closedAlready records op "closed".
\* - If op absent and lcState[s] # "closed" and IsCloseTarget(s): runs
\*   creatingOpenForClose + bindCreatingOpen BEFORE PutEpicOp(EpicClosing) and
\*   KillSession, then enters finishClose.
\* p is the request's hand-back pin (--hand-back, a seq and the digest it had),
\* part of its hash: under an op id recorded with another pin the request
\* is refused (op_id_reused). A replay checks the record's pin against the
\* published hand-back before it writes anything (replayClose); a new close
\* checks p before it records the op (closeEpic); closedAlready checks p
\* against the published hand-back too, before it records the op closed, so
\* the op's replay answers the same.
\* Maps to closeEpic close.go:362-487, closedAlready 662-707, replayClose 713-815, epic_lifecycle.go:335-468, 670-678.
CloseStartWithOp(cid, s, p, we) ==
    /\ epicLock = "free"
    /\ closePC = "idle"
    /\ (we = workEpoch \/ we = OpEpoch)
    /\ \/ /\ closeOpState[cid] = "closing"
          /\ closeOpSess[cid] = s
          /\ p = closeOpPin[cid]
          /\ closeOpEpoch[cid] = we
                  /\ PinMatches(s, closeOpPin[cid])
          /\ IF lcState[s] = "closed"
             THEN /\ IF ~(closeOpLinks[cid] \subseteq lcClosedLinks[s])
                     THEN /\ lcClosedLinks' = [lcClosedLinks EXCEPT ![s] = @ \cup closeOpLinks[cid]]
                          /\ UNCHANGED closeOpState
                     ELSE /\ closeOpState' = [closeOpState EXCEPT ![cid] = "closed"]
                          /\ UNCHANGED lcClosedLinks
                  /\ UNCHANGED <<epicLock, closePC, closeCurOp, closeCurSess, closeSnapLinks,
                                 openOpState, openOpSess, openOpPrior>>
             ELSE /\ ((s = PrimarySession /\ closingFence) \/ (HandBackNotReworked(s) /\ HandBackRevCurrent(s)))
                  /\ ~CloseAmbiguousCreatingOpen(s)
                  /\ LET cands == CreatingOpenCandidatesForClose(s)
                     IN IF Cardinality(cands) = 1
                        THEN LET o == CHOOSE x \in cands : TRUE
                             IN /\ openOpState' = [openOpState EXCEPT ![o] = AdvanceOpenOp(@, "partial_start")]
                                /\ openOpSess' = [openOpSess EXCEPT ![o] = s]
                                /\ openOpPrior' = [openOpPrior EXCEPT ![o] = {}]
                        ELSE UNCHANGED <<openOpState, openOpSess, openOpPrior>>
                  /\ epicLock' = "close"
                  /\ closePC' = "op_recorded"
                  /\ closeCurOp' = cid
                  /\ closeCurSess' = s
                  /\ closeSnapLinks' = {}
                  /\ UNCHANGED <<closeOpState, lcClosedLinks>>
          /\ UNCHANGED <<closeOpSess, closeOpLinks>>
          /\ UNCHANGED closeOpPin
          /\ UNCHANGED closeOpEpoch
       \/ /\ closeOpState[cid] = NONE
          /\ closeOpPin' = [closeOpPin EXCEPT ![cid] = p]
          /\ closeOpEpoch' = [closeOpEpoch EXCEPT ![cid] = we]
          /\ IF lcState[s] = "closed"
             THEN \* closedAlready (close.go:662-707)
                  /\ PinMatches(s, p)
                  /\ closeOpState' = [closeOpState EXCEPT ![cid] = "closed"]
                  /\ closeOpSess' = [closeOpSess EXCEPT ![cid] = s]
                  /\ closeOpLinks' = closeOpLinks
                  /\ UNCHANGED <<epicLock, closePC, closeCurOp, closeCurSess, closeSnapLinks,
                                 lcClosedLinks, openOpState, openOpSess, openOpPrior>>
             ELSE /\ IsCloseTarget(s)
                  /\ PinMatches(s, p)
                  /\ ((s = PrimarySession /\ closingFence) \/ (HandBackNotReworked(s) /\ HandBackRevCurrent(s)))
                  /\ ~CloseAmbiguousCreatingOpen(s)
                  /\ LET cands == CreatingOpenCandidatesForClose(s)
                     IN IF Cardinality(cands) = 1
                        THEN LET o == CHOOSE x \in cands : TRUE
                             IN /\ openOpState' = [openOpState EXCEPT ![o] = AdvanceOpenOp(@, "partial_start")]
                                /\ openOpSess' = [openOpSess EXCEPT ![o] = s]
                                /\ openOpPrior' = [openOpPrior EXCEPT ![o] = {}]
                        ELSE UNCHANGED <<openOpState, openOpSess, openOpPrior>>
                  /\ epicLock' = "close"
                  /\ closePC' = "op_recorded"
                  /\ closeCurOp' = cid
                  /\ closeCurSess' = s
                  /\ closeSnapLinks' = {}
                  /\ closeOpState' = [closeOpState EXCEPT ![cid] = "closing"]
                  /\ closeOpSess' = [closeOpSess EXCEPT ![cid] = s]
                  /\ closeOpLinks' = [closeOpLinks EXCEPT ![cid] = {}]
                  /\ UNCHANGED lcClosedLinks
    /\ UNCHANGED <<
        openPC, openCurOp, openCurSess,
        revivePC, reviveCurSess, hbPC, hbCurDigest, hbCurOp, hbCurSeq,
        rexSessions, everAllocated, sessionIsEpic, epicPolicy, epicPolicyOpenOp, activeLinks,
        lcExists, lcState, lcOpenOp, lcOpenedAt,
        lcHBDigest, lcHBOps, storedHBSeq, storedHBDigest, storedHBOp,
        createdByOp, maxLCRankSeen, everClosed, everSeqDigest, everHBOpSeq,
        hbPanicked, hbLostStored, revivedClosed, closeReviveOverlap, unlinkEffective,
        slotVars, grantVars, workEpoch, claimState, claimRev, claimSeq, claimDigest, claimEpoch,
        attempt, attemptKey, remoteOutcome, pubInFlight, pubOutcome, landedKey, storedHBRev, hostActivated, closeCurEpoch,
        attentionVars, closeCurPin, lcClosedPin, reworkSeq, reworkPending
       >>

\* CloseStartNoOp: unkeyed operator `epic close <session>` (OpID = "").
\* Refuses on ambiguous creating open ops and binds any unique creating open op
\* before KillSession. Its pin p is checked before anything is written
\* (closeEpic), and kept for the fence (finishClose).
\* Maps to closeEpic close.go:362-487, epic_lifecycle.go:335-468.
CloseStartNoOp(s, p, we) ==
    /\ AllowCloseNoOp
    /\ epicLock = "free"
    /\ closePC = "idle"
    /\ (we = workEpoch \/ we = OpEpoch)
    /\ closeCurEpoch' = we
    /\ lcState[s] # "closed"
    /\ IsCloseTarget(s)
    /\ PinMatches(s, p)
    /\ ((s = PrimarySession /\ closingFence) \/ (HandBackNotReworked(s) /\ HandBackRevCurrent(s)))
    /\ closeCurPin' = p
    /\ ~CloseAmbiguousCreatingOpen(s)
    /\ LET cands == CreatingOpenCandidatesForClose(s)
       IN IF Cardinality(cands) = 1
          THEN LET o == CHOOSE x \in cands : TRUE
               IN /\ openOpState' = [openOpState EXCEPT ![o] = AdvanceOpenOp(@, "partial_start")]
                  /\ openOpSess' = [openOpSess EXCEPT ![o] = s]
                  /\ openOpPrior' = [openOpPrior EXCEPT ![o] = {}]
          ELSE UNCHANGED <<openOpState, openOpSess, openOpPrior>>
    /\ epicLock' = "close"
    /\ closePC' = "op_recorded"
    /\ closeCurOp' = NONE
    /\ closeCurSess' = s
    /\ closeSnapLinks' = {}
    /\ UNCHANGED <<
        openPC, openCurOp, openCurSess,
        revivePC, reviveCurSess, hbPC, hbCurDigest, hbCurOp, hbCurSeq,
        rexSessions, everAllocated, sessionIsEpic, epicPolicy, epicPolicyOpenOp, activeLinks,
        lcExists, lcState, lcOpenOp, lcOpenedAt, lcClosedLinks,
        lcHBDigest, lcHBOps, storedHBSeq, storedHBDigest, storedHBOp,
        closeOpState, closeOpSess, closeOpLinks,
        createdByOp, maxLCRankSeen, everClosed, everSeqDigest, everHBOpSeq,
        hbPanicked, hbLostStored, revivedClosed, closeReviveOverlap, unlinkEffective,
        slotVars, grantVars, workEpoch, claimState, claimRev, claimSeq, claimDigest, claimEpoch,
        attempt, attemptKey, remoteOutcome, pubInFlight, pubOutcome, landedKey, storedHBRev, hostActivated, closeOpEpoch,
        attentionVars, closeOpPin, lcClosedPin, reworkSeq, reworkPending
       >>

\* CloseFence: finishClose, under LockEpicLifecycle, writes closing.json
\* (MarkClosing) once the hand-back it closes on passed refuseStaleHandBack:
\* the published hand-back is the one the close's pin names (a keyed
\* close's from its persisted record), checked fenced or not, and, unless
\* a fence already stands, the lifecycle's latest hand-back is the
\* published one (hand_back_unpublished, at every revision) and has not been
\* superseded by accepted post-hand-back rework (hand_back_reworked). From
\* here no amendment is proposed or approved, no rework is accepted, and no
\* hand-back is recorded, even if the run dies before the kill and leaves the
\* session live. The grant revision the published hand-back declares is the
\* head's (Plan B: HandBackRevCurrent, any amendment makes prior hand-backs
\* stale); HandBackFrozenAfterFence is what makes the pre-fence checks
\* enough. Maps to epic_lifecycle.go finishClose.
CloseFence ==
    /\ epicLock = "close"
    /\ closePC = "op_recorded"
    /\ PinMatches(closeCurSess, CurClosePin)
    /\ IF closeCurSess = PrimarySession /\ closingFence THEN TRUE ELSE (HandBackPublished(closeCurSess) /\ HandBackNotReworked(closeCurSess) /\ HandBackRevCurrent(closeCurSess))
    /\ closePC' = "fenced"
    /\ IF closeCurSess = PrimarySession
       THEN closingFence' = TRUE
       ELSE UNCHANGED closingFence
    /\ claimState' = IF closeCurSess = PrimarySession THEN VoidClaim(claimState) ELSE claimState
    /\ UNCHANGED <<grantHead, amDone, amBase, lcHBRev, workEpoch, claimRev, claimSeq, claimDigest, claimEpoch,
                   attempt, attemptKey, remoteOutcome, pubInFlight, pubOutcome, landedKey, storedHBRev, hostActivated,
                   closeOpEpoch, closeCurEpoch>>
    /\ UNCHANGED <<attentionVars, pinVars>>
    /\ UNCHANGED <<rexSessions, closeReviveOverlap,
        epicLock, openPC, openCurOp, openCurSess,
        closeCurOp, closeCurSess, closeSnapLinks,
        revivePC, reviveCurSess, hbPC, hbCurDigest, hbCurOp, hbCurSeq,
        everAllocated, sessionIsEpic, epicPolicy, epicPolicyOpenOp, activeLinks,
        lcExists, lcState, lcOpenOp, lcOpenedAt, lcClosedLinks,
        lcHBDigest, lcHBOps, storedHBSeq, storedHBDigest, storedHBOp,
        openOpState, openOpSess, openOpPrior, closeOpState, closeOpSess, closeOpLinks,
        createdByOp, maxLCRankSeen, everClosed, everSeqDigest, everHBOpSeq,
        hbPanicked, hbLostStored, revivedClosed, unlinkEffective,
        slotVars
       >>

\* CloseSettle: still under the lock after the fence, before the kill. With
\* one-phase amendments there is no pending proposal to void: the fence and
\* the closed tombstone alone refuse every later amendment.
CloseSettle ==
    /\ epicLock = "close"
    /\ closePC = "fenced"
    /\ closePC' = "settled"
    /\ UNCHANGED <<grantVars, deliveryVars, attentionVars, pinVars>>
    /\ UNCHANGED <<rexSessions, closeReviveOverlap,
        epicLock, openPC, openCurOp, openCurSess,
        closeCurOp, closeCurSess, closeSnapLinks,
        revivePC, reviveCurSess, hbPC, hbCurDigest, hbCurOp, hbCurSeq,
        everAllocated, sessionIsEpic, epicPolicy, epicPolicyOpenOp, activeLinks,
        lcExists, lcState, lcOpenOp, lcOpenedAt, lcClosedLinks,
        lcHBDigest, lcHBOps, storedHBSeq, storedHBDigest, storedHBOp,
        openOpState, openOpSess, openOpPrior, closeOpState, closeOpSess, closeOpLinks,
        createdByOp, maxLCRankSeen, everClosed, everSeqDigest, everHBOpSeq,
        hbPanicked, hbLostStored, revivedClosed, unlinkEffective,
        slotVars
       >>

\* CloseKillAndPark: finishClose kills session s in Rex (idempotent if already
\* gone) and parks its agents under LockEpicLifecycle -> LockLifecycle.
\* Maps to epic_lifecycle.go:703-708.
CloseKillAndPark ==
    /\ epicLock = "close"
    /\ closePC = "settled"
    /\ closeReviveOverlap' = (closeReviveOverlap \/ revivePC # "idle")
    /\ rexSessions' = rexSessions \ {closeCurSess}
    /\ closePC' = "killed"
    /\ UNCHANGED <<grantVars, deliveryVars, attentionVars, pinVars>>
    /\ UNCHANGED <<
        epicLock, openPC, openCurOp, openCurSess,
        closeCurOp, closeCurSess, closeSnapLinks,
        revivePC, reviveCurSess, hbPC, hbCurDigest, hbCurOp, hbCurSeq,
        everAllocated, sessionIsEpic, epicPolicy, epicPolicyOpenOp, activeLinks,
        lcExists, lcState, lcOpenOp, lcOpenedAt, lcClosedLinks,
        lcHBDigest, lcHBOps, storedHBSeq, storedHBDigest, storedHBOp,
        openOpState, openOpSess, openOpPrior, closeOpState, closeOpSess, closeOpLinks,
        createdByOp, maxLCRankSeen, everClosed, everSeqDigest, everHBOpSeq,
        hbPanicked, hbLostStored, revivedClosed, unlinkEffective,
        slotVars
       >>

\* ClosePersistClosedLinks: finishClose computes merged ClosedLinks and
\* persists them to op.ClosedLinks (when keyed) AND to lifecycle.json BEFORE
\* the first DeleteLink — materializing a minimal partial_start lifecycle.json
\* (OpenedAt zero) when lifecycle.json was initially absent and merged is
\* non-empty. Maps to epic_lifecycle.go:709-759.
ClosePersistClosedLinks ==
    /\ epicLock = "close"
    /\ closePC = "killed"
    /\ LET s == closeCurSess
           cid == closeCurOp
           opL == IF cid # NONE THEN closeOpLinks[cid] ELSE {}
           lcL == IF lcExists[s] THEN lcClosedLinks[s] ELSE {}
           merged == opL \cup lcL \cup activeLinks[s]
           materialize == ~lcExists[s] /\ merged # {}
           newSt == IF materialize THEN AdvanceLC(lcState[s], "partial_start") ELSE lcState[s]
       IN /\ closeSnapLinks' = merged
          /\ unlinkEffective' = [unlinkEffective EXCEPT ![s] = @ \cup activeLinks[s]]
          /\ closeOpLinks' = IF cid # NONE THEN [closeOpLinks EXCEPT ![cid] = merged] ELSE closeOpLinks
          /\ lcExists' = IF materialize THEN [lcExists EXCEPT ![s] = TRUE] ELSE lcExists
          /\ lcState' = IF materialize THEN [lcState EXCEPT ![s] = newSt] ELSE lcState
          /\ lcOpenOp' = IF materialize THEN [lcOpenOp EXCEPT ![s] = IF @ = NONE THEN OwnerOpenOp(s) ELSE @] ELSE lcOpenOp
          /\ lcClosedLinks' = IF lcExists[s] \/ materialize THEN [lcClosedLinks EXCEPT ![s] = merged] ELSE lcClosedLinks
          /\ maxLCRankSeen' = IF materialize
                              THEN [maxLCRankSeen EXCEPT ![s] = IF LCRank(newSt) > @ THEN LCRank(newSt) ELSE @]
                              ELSE maxLCRankSeen
          /\ closePC' = "links_persisted"
    /\ UNCHANGED <<
        epicLock, openPC, openCurOp, openCurSess,
        closeCurOp, closeCurSess,
        revivePC, reviveCurSess, hbPC, hbCurDigest, hbCurOp, hbCurSeq,
        rexSessions, everAllocated, sessionIsEpic, epicPolicy, epicPolicyOpenOp, activeLinks,
        lcOpenedAt,
        lcHBDigest, lcHBOps, storedHBSeq, storedHBDigest, storedHBOp,
        openOpState, openOpSess, openOpPrior, closeOpState, closeOpSess,
        createdByOp, everClosed, everSeqDigest, everHBOpSeq,
        hbPanicked, hbLostStored, revivedClosed, closeReviveOverlap,
        slotVars, grantVars, deliveryVars, attentionVars, pinVars
       >>

\* CloseDeleteOneLink: finishClose deletes one active link at a time so
\* crashes can occur mid-unlink. Maps to epic_lifecycle.go:760-765.
CloseDeleteOneLink(l) ==
    /\ epicLock = "close"
    /\ closePC = "links_persisted"
    /\ l \in activeLinks[closeCurSess]
    /\ activeLinks' = [activeLinks EXCEPT ![closeCurSess] = @ \ {l}]
    /\ UNCHANGED <<
        epicLock, openPC, openCurOp, openCurSess,
        closePC, closeCurOp, closeCurSess, closeSnapLinks,
        revivePC, reviveCurSess, hbPC, hbCurDigest, hbCurOp, hbCurSeq,
        rexSessions, everAllocated, sessionIsEpic, epicPolicy, epicPolicyOpenOp,
        lcExists, lcState, lcOpenOp, lcOpenedAt, lcClosedLinks,
        lcHBDigest, lcHBOps, storedHBSeq, storedHBDigest, storedHBOp,
        openOpState, openOpSess, openOpPrior, closeOpState, closeOpSess, closeOpLinks,
        createdByOp, maxLCRankSeen, everClosed, everSeqDigest, everHBOpSeq,
        hbPanicked, hbLostStored, revivedClosed, closeReviveOverlap, unlinkEffective,
        slotVars, grantVars, deliveryVars, attentionVars, pinVars
       >>

\* CloseWriteTombstone: after all links are unlinked, advanceEpic(EpicClosed)
\* persists lifecycle.json (State = closed, ClosedLinks merged, OpenOpID filled)
\* FIRST before marking the close op complete. Maps to epic_lifecycle.go:766-775, 141-147.
CloseWriteTombstone ==
    /\ epicLock = "close"
    /\ closePC = "links_persisted"
    /\ activeLinks[closeCurSess] = {}
    /\ LET s == closeCurSess
           newSt == AdvanceLC(lcState[s], "closed")
       IN /\ lcExists' = [lcExists EXCEPT ![s] = TRUE]
          /\ lcState' = [lcState EXCEPT ![s] = newSt]
          /\ lcOpenOp' = [lcOpenOp EXCEPT ![s] = IF @ = NONE THEN OwnerOpenOp(s) ELSE @]
          /\ lcClosedLinks' = [lcClosedLinks EXCEPT ![s] = @ \cup closeSnapLinks]
          /\ lcClosedPin' = [lcClosedPin EXCEPT ![s] = IF lcState[s] # "closed" THEN CurClosePin ELSE @]
          /\ everClosed' = everClosed \cup {s}
          /\ maxLCRankSeen' = [maxLCRankSeen EXCEPT ![s] = IF LCRank(newSt) > @ THEN LCRank(newSt) ELSE @]
          /\ IF closeCurOp = NONE
             THEN /\ epicLock' = "free"
                  /\ closePC' = "idle"
                  /\ closeCurSess' = NONE
                  /\ closeSnapLinks' = {}
                  /\ closeCurPin' = NOPIN
             ELSE /\ closePC' = "tombstone_written"
                  /\ UNCHANGED <<epicLock, closeCurSess, closeSnapLinks, closeCurPin>>
    /\ UNCHANGED <<
        openPC, openCurOp, openCurSess, closeCurOp,
        revivePC, reviveCurSess, hbPC, hbCurDigest, hbCurOp, hbCurSeq,
        rexSessions, everAllocated, sessionIsEpic, epicPolicy, epicPolicyOpenOp, activeLinks,
        lcOpenedAt,
        lcHBDigest, lcHBOps, storedHBSeq, storedHBDigest, storedHBOp,
        openOpState, openOpSess, openOpPrior, closeOpState, closeOpSess, closeOpLinks,
        createdByOp, everSeqDigest, everHBOpSeq,
        hbPanicked, hbLostStored, revivedClosed, closeReviveOverlap, unlinkEffective,
        slotVars, grantVars, deliveryVars, attentionVars, closeOpPin, reworkSeq, reworkPending
       >>

\* CloseFinishOp: marks the close op record "closed" AFTER lifecycle.json is
\* durable, and releases LockEpicLifecycle. Maps to epic_lifecycle.go:148-152.
CloseFinishOp ==
    /\ epicLock = "close"
    /\ closePC = "tombstone_written"
    /\ closeCurOp # NONE
    /\ closeOpState' = [closeOpState EXCEPT ![closeCurOp] = AdvanceCloseOp(@, "closed")]
    /\ epicLock' = "free"
    /\ closePC' = "idle"
    /\ closeCurOp' = NONE
    /\ closeCurSess' = NONE
    /\ closeSnapLinks' = {}
    /\ UNCHANGED <<
        openPC, openCurOp, openCurSess,
        revivePC, reviveCurSess, hbPC, hbCurDigest, hbCurOp, hbCurSeq,
        rexSessions, everAllocated, sessionIsEpic, epicPolicy, epicPolicyOpenOp, activeLinks,
        lcExists, lcState, lcOpenOp, lcOpenedAt, lcClosedLinks,
        lcHBDigest, lcHBOps, storedHBSeq, storedHBDigest, storedHBOp,
        openOpState, openOpSess, openOpPrior, closeOpSess, closeOpLinks,
        createdByOp, maxLCRankSeen, everClosed, everSeqDigest, everHBOpSeq,
        hbPanicked, hbLostStored, revivedClosed, closeReviveOverlap, unlinkEffective,
        slotVars, grantVars, deliveryVars, attentionVars, pinVars
       >>

\* CloseCrashMidOp: crash/failure at any step inside finishClose releases
\* LockEpicLifecycle while leaving durable writes on disk for retry.
CloseCrashMidOp ==
    /\ epicLock = "close"
    /\ closePC \in {"op_recorded", "fenced", "settled", "killed", "links_persisted", "tombstone_written"}
    /\ epicLock' = "free"
    /\ closePC' = "idle"
    /\ closeCurOp' = NONE
    /\ closeCurSess' = NONE
    /\ closeSnapLinks' = {}
    /\ closeCurPin' = NOPIN
    /\ UNCHANGED <<
        openPC, openCurOp, openCurSess,
        revivePC, reviveCurSess, hbPC, hbCurDigest, hbCurOp, hbCurSeq,
        rexSessions, everAllocated, sessionIsEpic, epicPolicy, epicPolicyOpenOp, activeLinks,
        lcExists, lcState, lcOpenOp, lcOpenedAt, lcClosedLinks,
        lcHBDigest, lcHBOps, storedHBSeq, storedHBDigest, storedHBOp,
        openOpState, openOpSess, openOpPrior, closeOpState, closeOpSess, closeOpLinks,
        createdByOp, maxLCRankSeen, everClosed, everSeqDigest, everHBOpSeq,
        hbPanicked, hbLostStored, revivedClosed, closeReviveOverlap, unlinkEffective,
        slotVars, grantVars, deliveryVars, attentionVars, closeOpPin, lcClosedPin, reworkSeq, reworkPending
       >>

\* =========================================================================
\* 4. REVIVE EPIC (ReviveEpic, revive.go:141-259)
\* =========================================================================

\* ReviveAcquireAndCheck: ReviveEpic acquires LockEpicLifecycle, verifies
\* lc.exists /\ lc.state # "closed" /\ s \in rexSessions, and enters launch.
\* Maps to revive.go:150-194.
ReviveAcquireAndCheck(s) ==
    /\ epicLock = "free"
    /\ revivePC = "idle"
    /\ lcExists[s]
    /\ lcState[s] # "closed"
    /\ s \in rexSessions
    /\ epicLock' = "revive"
    /\ revivePC' = "launching"
    /\ reviveCurSess' = s
    /\ UNCHANGED <<
        openPC, openCurOp, openCurSess,
        closePC, closeCurOp, closeCurSess, closeSnapLinks,
        hbPC, hbCurDigest, hbCurOp, hbCurSeq,
        rexSessions, everAllocated, sessionIsEpic, epicPolicy, epicPolicyOpenOp, activeLinks,
        lcExists, lcState, lcOpenOp, lcOpenedAt, lcClosedLinks,
        lcHBDigest, lcHBOps, storedHBSeq, storedHBDigest, storedHBOp,
        openOpState, openOpSess, openOpPrior, closeOpState, closeOpSess, closeOpLinks,
        createdByOp, maxLCRankSeen, everClosed, everSeqDigest, everHBOpSeq,
        hbPanicked, hbLostStored, revivedClosed, closeReviveOverlap, unlinkEffective,
        slotVars, grantVars, deliveryVars, attentionVars, pinVars
       >>

\* ReviveLaunchAndUnlock: launchRevived writes PendingRevives & resumes panes
\* while holding LockEpicLifecycle (and LockLifecycle), then releases lock.
\* Maps to revive.go:240-251, launchRevived 698-740.
ReviveLaunchAndUnlock ==
    /\ epicLock = "revive"
    /\ revivePC = "launching"
    /\ closeReviveOverlap' = (closeReviveOverlap \/ closePC # "idle")
    /\ revivedClosed' = (revivedClosed \/ lcState[reviveCurSess] = "closed" \/ reviveCurSess \notin rexSessions)
    /\ epicLock' = "free"
    /\ revivePC' = "idle"
    /\ reviveCurSess' = NONE
    /\ UNCHANGED <<
        openPC, openCurOp, openCurSess,
        closePC, closeCurOp, closeCurSess, closeSnapLinks,
        hbPC, hbCurDigest, hbCurOp, hbCurSeq,
        rexSessions, everAllocated, sessionIsEpic, epicPolicy, epicPolicyOpenOp, activeLinks,
        lcExists, lcState, lcOpenOp, lcOpenedAt, lcClosedLinks,
        lcHBDigest, lcHBOps, storedHBSeq, storedHBDigest, storedHBOp,
        openOpState, openOpSess, openOpPrior, closeOpState, closeOpSess, closeOpLinks,
        createdByOp, maxLCRankSeen, everClosed, everSeqDigest, everHBOpSeq,
        hbPanicked, hbLostStored, unlinkEffective,
        slotVars, grantVars, deliveryVars, attentionVars, pinVars
       >>

\* =========================================================================
\* 6. THE EPIC'S SLOT (internal/app/worktree.go, epic.go)
\* =========================================================================

\* The code takes the slot after the op-id lookup and before it writes the
\* op's EpicCreating record; OpenStartNew writes that record as it takes
\* the lock. A run that ends between the two leaves the op absent or
\* creating with no session, and either admits the same retry.
\*
\* SlotDispatch: the acquisition is recorded dispatched before git-slot is
\* asked to assign (the dispatch boundary). Asking while an earlier assign
\* may have run with no receipt, or while a slot is held, is a violation.
SlotDispatch ==
    /\ ModelSlots
    /\ epicLock = "open"
    /\ openPC = "creating"
    /\ acqPC = "planned"
    /\ slotViol' = slotViol \cup (IF acqState \in {"dispatched", "uncertain", "held", "kept"} \/ gsPending THEN {"double"} ELSE {})
    /\ acqState' = "dispatched"
    /\ acqLease' = 0
    /\ acqSess' = NONE
    /\ acqAnswer' = 0
    /\ acqPC' = "assigning"
    /\ gsPending' = TRUE
    /\ UNCHANGED <<gsLease, gsMinted, ourLeases>>
    /\ UNCHANGED <<coreVars, grantVars, deliveryVars, attentionVars, pinVars>>

\* GitSlotAttach: git-slot attaches the free slot for the assign under a new
\* lease, whether or not the run that asked is still there to read it.
GitSlotAttach ==
    /\ ModelSlots
    /\ gsPending
    /\ gsLease = 0
    /\ gsMinted < MaxLeases
    /\ gsMinted' = gsMinted + 1
    /\ gsLease' = gsMinted + 1
    /\ ourLeases' = ourLeases \cup {gsMinted + 1}
    /\ gsPending' = FALSE
    /\ acqAnswer' = IF acqPC = "assigning" THEN gsMinted + 1 ELSE acqAnswer
    /\ acqPC' = IF acqPC = "assigning" THEN "answered" ELSE acqPC
    /\ UNCHANGED <<acqState, acqLease, acqSess, slotViol>>
    /\ UNCHANGED <<coreVars, grantVars, deliveryVars, attentionVars, pinVars>>

\* GitSlotRefuse: git-slot refuses the assign, saying it changed nothing
\* (branch_exists, pool_full, a hook): the record is removed and the open
\* fails. With no run waiting, the assign simply never happens. A refusal
\* that changed a slot with no lease (a checkout switched, its lease mark
\* never written) is GitSlotAttach followed by SlotNoAnswer: the run keeps
\* the record, uncertain. The op's request identity (its hash) is not
\* modelled: OpenOps are one request each.
GitSlotRefuse ==
    /\ ModelSlots
    /\ gsPending
    /\ gsPending' = FALSE
    /\ IF acqPC = "assigning"
          THEN /\ acqState' = "none"
               /\ acqPC' = "idle"
               /\ OpenRunEnds
          ELSE UNCHANGED <<acqState, acqPC, epicLock, openPC, openCurOp>>
    /\ UNCHANGED <<gsLease, gsMinted, acqLease, acqSess, acqAnswer, ourLeases, slotViol>>
    /\ UNCHANGED OtherCoreVars
    /\ UNCHANGED <<grantVars, deliveryVars, attentionVars, pinVars>>

\* SlotNoAnswer: git-slot's answer never comes back (killed, timed out):
\* the acquisition is uncertain and the open fails. git-slot may still act.
SlotNoAnswer ==
    /\ ModelSlots
    /\ epicLock = "open"
    /\ openPC = "creating"
    /\ acqPC \in {"assigning", "answered"}
    /\ acqState' = "uncertain"
    /\ acqPC' = "idle"
    /\ OpenRunEnds
    /\ UNCHANGED <<gsLease, gsMinted, gsPending, acqLease, acqSess, acqAnswer, ourLeases, slotViol>>
    /\ UNCHANGED OtherCoreVars
    /\ UNCHANGED <<grantVars, deliveryVars, attentionVars, pinVars>>

\* SlotReceipt: the answer names the lease, recorded held.
SlotReceipt ==
    /\ ModelSlots
    /\ epicLock = "open"
    /\ acqPC = "answered"
    /\ acqState' = "held"
    /\ acqLease' = acqAnswer
    /\ acqPC' = "held"
    /\ UNCHANGED <<gsLease, gsMinted, gsPending, acqSess, acqAnswer, ourLeases, slotViol>>
    /\ UNCHANGED <<coreVars, grantVars, deliveryVars, attentionVars, pinVars>>

\* OpenCrashInSlot: the open is killed anywhere in its acquisition, before
\* Rex is asked: nothing more is written; the lock goes with the process.
OpenCrashInSlot ==
    /\ ModelSlots
    /\ epicLock = "open"
    /\ openPC = "creating"
    /\ acqPC \in {"planned", "assigning", "answered", "held"}
    /\ acqPC' = "idle"
    /\ OpenRunEnds
    /\ UNCHANGED <<gsLease, gsMinted, gsPending, acqState, acqLease, acqSess, acqAnswer, ourLeases, slotViol>>
    /\ UNCHANGED OtherCoreVars
    /\ UNCHANGED <<grantVars, deliveryVars, attentionVars, pinVars>>

\* SlotRetryUncertain: a keyed retry finds the acquisition dispatched with
\* no answer: it is uncertain from then on, and no assign is sent.
SlotRetryUncertain ==
    /\ ModelSlots
    /\ epicLock = "free"
    /\ acqPC = "idle"
    /\ acqState = "dispatched"
    /\ acqState' = "uncertain"
    /\ UNCHANGED <<gsLease, gsMinted, gsPending, acqLease, acqSess, acqPC, acqAnswer, ourLeases, slotViol>>
    /\ UNCHANGED <<coreVars, grantVars, deliveryVars, attentionVars, pinVars>>

\* CloseReleaseSlot: once the Epic's closed tombstone is durable, the close
\* (CloseEpicFor, after closeEpic released its locks; again on any later
\* close of the closed Epic) releases the slot under its lease (closeSlot).
\* The code records the session on the acquisition as soon as Rex answers, before its policy, or
\* finds it by the lead's launch (nothing else); the
\* model records it at OpenRexCreate. The park and the record of its answer
\* are one step here; the code parks with no lock held and records the
\* answer under epic-lifecycle.lock only while the record still holds the
\* lease and is open (settleRelease), so a concurrent close's late answer
\* never undoes a release: TestALateParkAnswerNeverUndoesARelease, not this
\* model, covers that interleaving.
CloseReleaseSlot ==
    /\ ModelSlots
    /\ acqSess # NONE
    /\ lcExists[acqSess]
    /\ lcState[acqSess] = "closed"
    /\ acqState \in {"held", "kept", "uncertain"}
    /\ acqLease # 0
    /\ FencedPark
    /\ slotViol' = slotViol \cup FenceViolation \cup (IF acqSess \in rexSessions THEN {"early"} ELSE {})
    /\ UNCHANGED <<gsMinted, gsPending, acqLease, acqSess, acqPC, acqAnswer, ourLeases>>
    /\ UNCHANGED <<coreVars, grantVars, deliveryVars, attentionVars, pinVars>>

\* SuccessorAssign: someone else (another Epic, the user) assigns the free
\* slot: a new occupancy, never this op's.
SuccessorAssign ==
    /\ ModelSlots
    /\ gsLease = 0
    /\ ~gsPending
    /\ gsMinted < MaxLeases
    /\ gsMinted' = gsMinted + 1
    /\ gsLease' = gsMinted + 1
    /\ UNCHANGED <<gsPending, acqState, acqLease, acqSess, acqPC, acqAnswer, ourLeases, slotViol>>
    /\ UNCHANGED <<coreVars, grantVars, deliveryVars, attentionVars, pinVars>>

\* OperatorPark: the user parks the slot themselves (no lease).
OperatorPark ==
    /\ ModelSlots
    /\ gsLease # 0
    /\ gsLease' = 0
    /\ UNCHANGED <<gsMinted, gsPending, acqState, acqLease, acqSess, acqPC, acqAnswer, ourLeases, slotViol>>
    /\ UNCHANGED <<coreVars, grantVars, deliveryVars, attentionVars, pinVars>>

\* =========================================================================
\* 7. ONE-PHASE GRANT AMENDMENTS, DELIVERY CLAIM, AND L2 RELEASE
\*    (internal/app/amend.go; the delivery claim and L2 release)
\* =========================================================================
\* Every action here takes LockEpicLifecycle and releases it in the same
\* step, except the remote's acceptance of a dispatched attempt, which holds
\* no lock. The publication separates the durable local intent from the
\* remote's acceptance so the crash window is in the model:
\*
\*   attempt = "none" | "not_landed"
\*     -> "intent"      BeginPublication: the durable pre-dispatch intent
\*     -> "dispatched"  DispatchFence: the durable dispatch fence written
\*                      before the RPC (one dispatch right per attempt);
\*                      from here an external effect is possible
\*     remoteOutcome    pending: the RPC is out and the remote's answer is
\*                      unknown (it may still apply); RemoteAccept sets
\*                      "accepted", RemoteReject sets "rejected" (the
\*                      remote's own authoritative facts, independent of
\*                      the local writes)
\*     -> "landed"      ObserveLanded: requires remoteOutcome = "accepted";
\*                      durable, recorded whatever the claim's state
\*     -> "not_landed"  ObserveNotLanded: requires remoteOutcome = "rejected"
\*
\* A dispatched attempt leaves "dispatched" only through an authoritative
\* remote outcome: it is never discarded or retried on the local phase
\* alone, and while the outcome is pending the reservation is held. Only the
\* durable intent (before the fence, no external effect possible) is dropped
\* by reconciliation.

\* GrantAmend(a, base): one-phase control-plane amendment. The Control Plane
\* (the User, a linked Hub personal Seat, the project's Coordinator, or a
\* registered channel endpoint) commits the next revision directly under
\* LockEpicLifecycle: no proposal, no second approval, no card. The caller's
\* --base-revision is the CAS against the head: a request captured at a base
\* the head has moved past is refused. Refused once a close fenced or
\* finished the Epic. Plan B: the amendment makes every earlier hand-back
\* stale (storedHBRev < grantHead) and voids a held claim; an attempt already
\* dispatched is reconciled, never dispatched again.
GrantAmend(a, base) ==
    /\ epicLock = "free"
    /\ ~amDone[a]
    /\ lcExists[PrimarySession]
    /\ ~closingFence
    /\ lcState[PrimarySession] # "closed"
    /\ grantHead < MaxRev
    /\ base = grantHead
    /\ grantHead' = grantHead + 1
    /\ amDone' = [amDone EXCEPT ![a] = TRUE]
    /\ amBase' = [amBase EXCEPT ![a] = base]
    /\ claimState' = VoidClaim(claimState)
    /\ UNCHANGED <<lcHBRev, closingFence, workEpoch, claimRev, claimSeq, claimDigest, claimEpoch,
                   attempt, attemptKey, remoteOutcome, pubInFlight, pubOutcome, landedKey, storedHBRev,
                   hostActivated, closeOpEpoch, closeCurEpoch>>
    /\ UNCHANGED <<coreVars, slotVars, attentionVars, pinVars>>

\* Escalate: the occurrence escalates to the human (hub escalate, the
\* associated turn ends, the owner departs, a delivery fails, or the hard
\* deadline passes): work_epoch moves on, so a claim captured in the earlier
\* epoch is stale (stale_work_epoch) and voids. An attempt already dispatched
\* stays flagged and is only reconciled against the remote.
Escalate ==
    /\ ModelDelivery
    /\ epicLock = "free"
    /\ ~closingFence
    /\ lcState[PrimarySession] # "closed"
    /\ workEpoch < MaxEpoch
    /\ workEpoch' = workEpoch + 1
    /\ claimState' = VoidClaim(claimState)
    /\ UNCHANGED <<grantHead, amDone, amBase, lcHBRev, closingFence, claimRev, claimSeq, claimDigest,
                   claimEpoch, attempt, attemptKey, remoteOutcome, pubInFlight, pubOutcome, landedKey,
                   storedHBRev, hostActivated, closeOpEpoch, closeCurEpoch>>
    /\ UNCHANGED <<coreVars, slotVars, attentionVars, pinVars>>

\* DeliveryClaim(seq, d, we): the delivery-claim. The caller's Seat is checked
\* in Go; here, under LockEpicLifecycle it refuses a closed or closing Epic
\* before the hand-back pin, requires the published hand-back to be the pinned
\* one recorded at the current grant revision and still fresh (published, not
\* reworked), requires the captured work epoch (stale after an escalation is
\* refused), refuses a delivery identity that already landed (replay has no
\* effect, whichever epoch it is presented in), refuses while any attempt is
\* unresolved (no second claim before reconciliation), and takes the
\* publication_in_flight reservation.
DeliveryClaim(seq, d, we) ==
    /\ ModelDelivery
    /\ epicLock = "free"
    /\ ~closingFence
    /\ lcState[PrimarySession] # "closed"
    /\ claimState \in {"none", "voided", "done"}
    /\ attempt \in {"none", "not_landed"}
    /\ ~pubInFlight
    /\ storedHBSeq > 0
    /\ storedHBSeq = seq
    /\ storedHBDigest = d
    /\ storedHBRev = grantHead
    /\ HandBackPublished(PrimarySession)
    /\ HandBackNotReworked(PrimarySession)
    /\ we = workEpoch
    /\ LandedKey(grantHead, seq, d) # landedKey
    /\ claimState' = "held"
    /\ claimRev' = grantHead
    /\ claimSeq' = seq
    /\ claimDigest' = d
    /\ claimEpoch' = we
    /\ attemptKey' = Key(grantHead, seq, d, we)
    /\ pubInFlight' = TRUE
    /\ UNCHANGED <<grantHead, amDone, amBase, lcHBRev, closingFence, workEpoch, attempt, remoteOutcome,
                   pubOutcome, landedKey, storedHBRev, hostActivated, closeOpEpoch, closeCurEpoch>>
    /\ UNCHANGED <<coreVars, slotVars, attentionVars, pinVars>>

\* BeginPublication: the durable pre-dispatch intent is persisted under
\* LockEpicLifecycle while the claim is still held. No external effect is
\* possible from this phase.
BeginPublication ==
    /\ ModelDelivery
    /\ epicLock = "free"
    /\ claimState = "held"
    /\ attempt \in {"none", "not_landed"}
    /\ pubInFlight
    /\ attempt' = "intent"
    /\ UNCHANGED <<grantHead, amDone, amBase, lcHBRev, closingFence, workEpoch, claimState, claimRev,
                   claimSeq, claimDigest, claimEpoch, attemptKey, remoteOutcome, pubInFlight, pubOutcome,
                   landedKey, storedHBRev, hostActivated, closeOpEpoch, closeCurEpoch>>
    /\ UNCHANGED <<coreVars, slotVars, attentionVars, pinVars>>

\* DispatchFence: the durable dispatch fence is written under LockEpicLifecycle
\* before the external RPC runs (the release adapter's fixed argv). It never
\* bumps the grant head and never activates the host, and it is written only
\* while the claim is still live at the current head, the current work epoch,
\* and the fresh published hand-back, with no close fence. One dispatch right
\* per attempt: "dispatched" is reached from "intent" alone and is never
\* re-entered. Anything else is refused and left to reconciliation.
DispatchFence ==
    /\ ModelDelivery
    /\ epicLock = "free"
    /\ attempt = "intent"
    /\ claimState = "held"
    /\ claimRev = grantHead
    /\ claimEpoch = workEpoch
    /\ storedHBRev = grantHead
    /\ claimSeq = storedHBSeq
    /\ claimDigest = storedHBDigest
    /\ HandBackPublished(PrimarySession)
    /\ HandBackNotReworked(PrimarySession)
    /\ ~closingFence
    /\ lcState[PrimarySession] # "closed"
    /\ attempt' = "dispatched"
    /\ remoteOutcome' = "pending"
    /\ UNCHANGED <<grantHead, amDone, amBase, lcHBRev, closingFence, workEpoch, claimState, claimRev,
                   claimSeq, claimDigest, claimEpoch, attemptKey, pubInFlight, pubOutcome,
                   landedKey, storedHBRev, hostActivated, closeOpEpoch, closeCurEpoch>>
    /\ UNCHANGED <<coreVars, slotVars, attentionVars, pinVars>>

\* RemoteAccept / RemoteReject: the remote's own authoritative outcome of the
\* dispatched attempt: accepted (the external effect happened) or rejected
\* (the remote answered that it did not and cannot apply). They hold no
\* lock and may happen while the outcome is pending; observing the attempt
\* resets the outcome.
RemoteAccept ==
    /\ ModelDelivery
    /\ attempt = "dispatched"
    /\ remoteOutcome = "pending"
    /\ remoteOutcome' = "accepted"
    /\ UNCHANGED <<grantHead, amDone, amBase, lcHBRev, closingFence, workEpoch, claimState, claimRev,
                   claimSeq, claimDigest, claimEpoch, attempt, attemptKey, pubInFlight, pubOutcome,
                   landedKey, storedHBRev, hostActivated, closeOpEpoch, closeCurEpoch>>
    /\ UNCHANGED <<coreVars, slotVars, attentionVars, pinVars>>

RemoteReject ==
    /\ ModelDelivery
    /\ attempt = "dispatched"
    /\ remoteOutcome = "pending"
    /\ remoteOutcome' = "rejected"
    /\ UNCHANGED <<grantHead, amDone, amBase, lcHBRev, closingFence, workEpoch, claimState, claimRev,
                   claimSeq, claimDigest, claimEpoch, attempt, attemptKey, pubInFlight, pubOutcome,
                   landedKey, storedHBRev, hostActivated, closeOpEpoch, closeCurEpoch>>
    /\ UNCHANGED <<coreVars, slotVars, attentionVars, pinVars>>

\* ObserveLanded / ObserveNotLanded: the authoritative remote outcome of a
\* dispatched attempt, which may arrive after an escalation or a close won,
\* and after the local record of the dispatch was lost. Both are recorded
\* whatever the claim's state: the external effect happened (or did not) and
\* the local record must say so. The delivery identity that landed is durable
\* (landedKey): it is never claimed or dispatched again, in any epoch.
ObserveLanded ==
    /\ ModelDelivery
    /\ attempt = "dispatched"
    /\ remoteOutcome = "accepted"
    /\ attempt' = "landed"
    /\ remoteOutcome' = "none"
    /\ pubOutcome' = "landed"
    /\ landedKey' = LandedKey(claimRev, claimSeq, claimDigest)
    /\ IF claimState = "held" THEN claimState' = "done" ELSE UNCHANGED claimState
    /\ UNCHANGED <<grantHead, amDone, amBase, lcHBRev, closingFence, workEpoch, claimRev, claimSeq,
                   claimDigest, claimEpoch, attemptKey, pubInFlight, storedHBRev, hostActivated,
                   closeOpEpoch, closeCurEpoch>>
    /\ UNCHANGED <<coreVars, slotVars, attentionVars, pinVars>>

ObserveNotLanded ==
    /\ ModelDelivery
    /\ attempt = "dispatched"
    /\ remoteOutcome = "rejected"
    /\ attempt' = "not_landed"
    /\ remoteOutcome' = "none"
    /\ UNCHANGED <<grantHead, amDone, amBase, lcHBRev, closingFence, workEpoch, claimState, claimRev,
                   claimSeq, claimDigest, claimEpoch, attemptKey, pubInFlight, pubOutcome,
                   landedKey, storedHBRev, hostActivated, closeOpEpoch, closeCurEpoch>>
    /\ UNCHANGED <<coreVars, slotVars, attentionVars, pinVars>>

\* ReconcileLanding: a landed attempt is durably recorded (landedKey keeps
\* the delivery identity); the attempt slot clears and the reservation drops
\* so distinct work can be claimed. The same identity is still refused.
ReconcileLanding ==
    /\ ModelDelivery
    /\ attempt = "landed"
    /\ attempt' = "none"
    /\ attemptKey' = NOKEY
    /\ pubInFlight' = FALSE
    /\ UNCHANGED <<grantHead, amDone, amBase, lcHBRev, closingFence, workEpoch, claimState, claimRev,
                   claimSeq, claimDigest, claimEpoch, remoteOutcome, pubOutcome, landedKey, storedHBRev,
                   hostActivated, closeOpEpoch, closeCurEpoch>>
    /\ UNCHANGED <<coreVars, slotVars, attentionVars, pinVars>>

\* ReconcileIntent: the claim was voided (or the Epic closed) while the
\* attempt was still a durable intent, before the dispatch fence: no external
\* effect is possible, so the intent is dropped. The reservation stays up
\* until ReconcilePublication clears it. A dispatched attempt never passes
\* through here.
ReconcileIntent ==
    /\ ModelDelivery
    /\ attempt = "intent"
    /\ claimState # "held"
    /\ attempt' = "none"
    /\ attemptKey' = NOKEY
    /\ UNCHANGED <<grantHead, amDone, amBase, lcHBRev, closingFence, workEpoch, claimState, claimRev,
                   claimSeq, claimDigest, claimEpoch, remoteOutcome, pubInFlight, pubOutcome, landedKey,
                   storedHBRev, hostActivated, closeOpEpoch, closeCurEpoch>>
    /\ UNCHANGED <<coreVars, slotVars, attentionVars, pinVars>>

\* ReconcilePublication: the claim is voided or done and no attempt is in
\* flight: the publication_in_flight reservation clears without landing or
\* dispatching anything.
ReconcilePublication ==
    /\ ModelDelivery
    /\ pubInFlight
    /\ claimState \in {"voided", "done"}
    /\ attempt \in {"none", "not_landed"}
    /\ pubInFlight' = FALSE
    /\ UNCHANGED <<grantHead, amDone, amBase, lcHBRev, closingFence, workEpoch, claimState, claimRev,
                   claimSeq, claimDigest, claimEpoch, attempt, attemptKey, remoteOutcome, pubOutcome,
                   landedKey, storedHBRev, hostActivated, closeOpEpoch, closeCurEpoch>>
    /\ UNCHANGED <<coreVars, slotVars, attentionVars, pinVars>>

\* =========================================================================
\* 8. HUB ATTENTION KEEPS (internal/app/attention.go, hubinbox.go)
\* =========================================================================
\* KeepAttention models every new Hub attention write that is fenced
\* (corex epic attention, guard_denied, lead_stalled, epic_stands_still,
\* lead_turn_error, lead_turn_limit, stop_thrash): it takes
\* LockEpicLifecycle, checks refuseClosed (~closingFence /\ lcState # "closed"),
\* appends one attention row, and releases LockEpicLifecycle in one step.
\* Lifecycle, grant, hand-back, and slot variables stutter. Covers neither
\* historical bells nor legacy member waits.
KeepAttention ==
    /\ epicLock = "free"
    /\ lcExists[PrimarySession]
    /\ ~closingFence
    /\ lcState[PrimarySession] # "closed"
    /\ attentionKept < MaxAttention
    /\ attentionKept' = attentionKept + 1
    /\ attentionAfterFence' = (attentionAfterFence \/ closingFence \/ lcState[PrimarySession] = "closed")
    /\ UNCHANGED <<coreVars, slotVars, grantVars, deliveryVars, pinVars>>

\* BeginRework / CommitRework / AbortRework: SendToLeadFor's 3-phase rework
\* fence under LockEpicLifecycle (hubsend.go beginReworkLocked / settleRework).
\* BeginRework fences LatestHBSeq while AMQ delivery is in flight; CommitRework
\* promotes ReworkPending -> ReworkSeq on delivered or uncertain delivery;
\* AbortRework clears ReworkPending on a definite clean-negative AMQ failure.
BeginRework ==
    /\ ModelRework
    /\ epicLock = "free"
    /\ lcExists[PrimarySession]
    /\ ~closingFence
    /\ lcState[PrimarySession] # "closed"
    /\ LatestHBSeq > ActiveReworkSeq
    /\ reworkSeq' = ActiveReworkSeq
    /\ reworkPending' = LatestHBSeq
    /\ claimState' = VoidClaim(claimState)
    /\ UNCHANGED <<coreVars, slotVars, grantVars, workEpoch, claimRev, claimSeq, claimDigest, claimEpoch,
                   attempt, attemptKey, remoteOutcome, pubInFlight, pubOutcome, landedKey, storedHBRev, hostActivated,
                   closeOpEpoch, closeCurEpoch, attentionVars, closeOpPin, closeCurPin, lcClosedPin>>

CommitRework ==
    /\ ModelRework
    /\ epicLock = "free"
    /\ lcExists[PrimarySession]
    /\ ~closingFence
    /\ lcState[PrimarySession] # "closed"
    /\ reworkPending > 0
    /\ reworkSeq' = ActiveReworkSeq
    /\ reworkPending' = 0
    /\ UNCHANGED <<coreVars, slotVars, grantVars, deliveryVars, attentionVars, closeOpPin, closeCurPin, lcClosedPin>>

AbortRework ==
    /\ ModelRework
    /\ epicLock = "free"
    /\ lcExists[PrimarySession]
    /\ ~closingFence
    /\ lcState[PrimarySession] # "closed"
    /\ reworkPending > 0
    /\ reworkPending' = 0
    /\ UNCHANGED <<coreVars, slotVars, grantVars, deliveryVars, attentionVars, closeOpPin, closeCurPin, lcClosedPin, reworkSeq>>

\* Done: valid quiescent step when LockEpicLifecycle is free (no lock-held
\* process is stuck), so TLC still catches any lock-held deadlock while
\* permitting valid terminal states (all sessions closed, or ambiguous opens
\* awaiting operator intervention).
Done ==
    /\ epicLock = "free"
    /\ (AvailableSessions = {} \/ \A s \in everAllocated : (s \notin rexSessions /\ (~lcExists[s] \/ lcState[s] = "closed")))
    /\ UNCHANGED vars

\* =========================================================================
\* Next-State Relation (disjunction of named actions for /statechart)
\* =========================================================================

Next ==
    \/ \E op \in OpenOps : OpenStartNew(op)
    \/ OpenFailBeforeRex
    \/ OpenRexCreate
    \/ OpenWritePolicy
    \/ OpenCrashBeforeOpRecord
    \/ OpenRecordOpPartial
    \/ OpenCrashAfterOpWrite
    \/ OpenRecordLCPartialAndUnlock
    \/ \E op \in OpenOps : OpenAdoptWriteOp(op)
    \/ \E op \in OpenOps : OpenAdoptRecorded(op)
    \/ \E op \in OpenOps, l \in Links : OpenLinkSession(op, l)
    \/ \E s \in Sessions, l \in Links : ManualLinkSession(s, l)
    \/ \E op \in OpenOps : OpenAdvanceOpOpened(op)
    \/ OpenRecordLCOpenedAndUnlock
    \/ \E op \in OpenOps, ready \in {TRUE, FALSE} : OpenRecordLCRetry(op, ready)
    \/ \E isEpic \in {TRUE, FALSE} : StrangerCreate(isEpic)
    \/ \E s \in Sessions : StrangerClose(s)
    \/ HandBackBackfill
    \/ \E d \in Digests, hop \in HandBackOps \cup {NONE}, rev \in 1..MaxRev : HandBackFirstStore(d, hop, rev)
    \/ HandBackFirstRecordLC
    \/ HandBackCrashMidOp
    \/ \E d \in Digests, hop \in HandBackOps, rev \in 1..MaxRev : HandBackSameReportBindOp(d, hop, rev)
    \/ \E d \in Digests, hop \in HandBackOps \cup {NONE}, rev \in 1..MaxRev : HandBackListInLifecycle(d, hop, rev)
    \/ HandBackStoreListed
    \/ \E cid \in CloseOps, s \in Sessions, p \in Pins, we \in CloseEpochs : CloseStartWithOp(cid, s, p, we)
    \/ \E s \in Sessions, p \in Pins, we \in CloseEpochs : CloseStartNoOp(s, p, we)
    \/ CloseFence
    \/ CloseSettle
    \/ CloseKillAndPark
    \/ ClosePersistClosedLinks
    \/ \E l \in Links : CloseDeleteOneLink(l)
    \/ CloseWriteTombstone
    \/ CloseFinishOp
    \/ CloseCrashMidOp
    \/ \E s \in Sessions : ReviveAcquireAndCheck(s)
    \/ ReviveLaunchAndUnlock
    \/ SlotDispatch
    \/ GitSlotAttach
    \/ GitSlotRefuse
    \/ SlotNoAnswer
    \/ SlotReceipt
    \/ OpenCrashInSlot
    \/ SlotRetryUncertain
    \/ CloseReleaseSlot
    \/ SuccessorAssign
    \/ OperatorPark
    \/ \E a \in Amends, base \in 0..MaxRev : GrantAmend(a, base)
    \/ Escalate
    \/ \E seq \in SeqRange, d \in Digests, we \in 0..MaxEpoch : DeliveryClaim(seq, d, we)
    \/ BeginPublication
    \/ DispatchFence
    \/ RemoteAccept
    \/ RemoteReject
    \/ ObserveLanded
    \/ ObserveNotLanded
    \/ ReconcileLanding
    \/ ReconcileIntent
    \/ ReconcilePublication
    \/ KeepAttention
    \/ BeginRework
    \/ CommitRework
    \/ AbortRework
    \/ Done

Spec == Init /\ [][Next]_vars

\* =========================================================================
\* Safety Invariants
\* =========================================================================

\* 1. Monotonic lifecycle state & closed irreversibility:
\*    lcState never moves backward in rank, and once a session reaches "closed"
\*    it stays "closed" forever (and never exists in Rex again).
MonotonicAndClosedIrreversible ==
    \A s \in Sessions :
        /\ LCRank(lcState[s]) >= maxLCRankSeen[s]
        /\ (s \in everClosed => lcState[s] = "closed" /\ lcExists[s])

\* 2. Close op completeness implies durable closed tombstone:
\*    replayClose returns early when closeOpState[cid] = "closed", so
\*    closeOpState[cid] = "closed" must NEVER precede lcState[s] = "closed".
CloseOpImpliesClosedTombstone ==
    \A cid \in CloseOps :
        closeOpState[cid] = "closed" =>
            /\ closeOpSess[cid] # NONE
            /\ lcExists[closeOpSess[cid]]
            /\ lcState[closeOpSess[cid]] = "closed"

\* 3. At-most-one Rex session created per open --op-id:
\*    an open --op-id never creates a second Rex session, even across crashes
\*    and retries.
AtMostOneSessionPerOpenOp ==
    \A op \in OpenOps : Cardinality(createdByOp[op]) <= 1

\* 3b. A live session an open --op-id is bound to, and no close is killing,
\*     is one that op created: a retry that lost its record never takes a
\*     stranger of its label (only the open's own policy, lifecycle, or
\*     lead lease tells). A close may still bind the session it is closing
\*     to a creating op by PriorSessions and label (creatingOpenForClose),
\*     so that op's retry creates no second session; that session dies.
OpenBindsOnlyItsOwnSession ==
    \A op \in OpenOps :
        LET s == openOpSess[op]
        IN (s # NONE /\ s \in rexSessions /\ ~\E c \in CloseOps : closeOpSess[c] = s) => s \in createdByOp[op]

\* 4. Hand-back Seq -> Digest immutability without panic, op-id uniqueness,
\*    and no silent loss of a replaced stored hand-back.
HandBackSafety ==
    /\ ~hbPanicked
    /\ ~hbLostStored
    /\ \A q \in SeqRange :
        everSeqDigest[q] # NONE => lcHBDigest[q] = everSeqDigest[q]
    /\ \A hop \in HandBackOps :
        everHBOpSeq[hop] > 0 =>
            /\ hop \in lcHBOps[everHBOpSeq[hop]]
            /\ \A q \in SeqRange : hop \in lcHBOps[q] => q = everHBOpSeq[hop]

\* 5. Close/Revive mutual exclusion:
\*    Close and Revive never overlap in their critical sections, and Revive
\*    never launches agents into a closed or killed session.
CloseReviveMutualExclusion ==
    /\ ~closeReviveOverlap
    /\ ~revivedClosed
    /\ ~(closePC # "idle" /\ revivePC # "idle")

\* 6. ClosedLinks preservation:
\*    every link that was effective when finishClose entered its unlink phase
\*    is preserved durably on the closed lifecycle tombstone (even across
\*    mid-unlink crashes and retries).
ClosedLinksPreserved ==
    \A s \in Sessions :
        lcState[s] = "closed" => unlinkEffective[s] \subseteq lcClosedLinks[s]

\* 7. Closed Epics hold no active links:
\*    linkEpic and Env.link serialize under LockEpicLifecycle and check
\*    lcState[s] # "closed" /\ s \in rexSessions before PutLink, while
\*    finishClose unlinks every active link before writing the closed tombstone.
ClosedHasNoActiveLinks ==
    \A s \in Sessions :
        lcState[s] = "closed" => activeLinks[s] = {}

\* 8. No occupancy of this op's is unowned or unlisted: while git-slot
\*    holds an occupancy an assign of this op made, its acquisition holds
\*    that lease (held, kept, or an uncertain release), or is listed as
\*    dispatched or uncertain.
SlotOccupancyListed ==
    \A l \in ourLeases :
        gsLease = l =>
            \/ acqState \in {"held", "kept", "uncertain"} /\ acqLease = l
            \/ acqState \in {"dispatched", "uncertain"}

\* 9. The slot rules: a park never frees another occupancy (fence), no
\*    second assign while one may have run or a slot is held (double), a
\*    failed open releases only when no session of it is alive (live), and
\*    a close releases only after its tombstone is durable (early).
SlotRulesHold == slotViol = {}


\* Grant chain (one-phase): the head is r1 plus one revision per committed
\* amendment; each amendment records the base it captured, below the head,
\* and no two committed amendments share a base (the base-revision CAS lets
\* only one request captured at a given head commit).
GrantChainConsistent ==
    /\ grantHead = 1 + Cardinality({a \in Amends : amDone[a]})
    /\ \A a \in Amends : amDone[a] => (amBase[a] > 0 /\ amBase[a] < grantHead)

OneAmendPerBase ==
    \A a, b \in Amends : (a # b /\ amDone[a] /\ amDone[b]) => amBase[a] # amBase[b]

AmendVoidsClaim ==
    claimState = "held" => claimRev = grantHead

\* Every listed hand-back carries the grant revision it declared, and the
\* published hand-back is stamped with the listed sequence's declaration:
\* a retry or recovery never restamps a listed sequence with a newer head.
HandBackRevDeclared ==
    /\ \A q \in SeqRange : lcHBDigest[q] # NONE => lcHBRev[q] # 0
    /\ storedHBSeq > 0 =>
           (storedHBRev # 0 /\
            (lcHBDigest[storedHBSeq] # storedHBDigest \/ storedHBRev = lcHBRev[storedHBSeq]))

\* A declared revision never runs ahead of the head: a report cannot list a
\* hand-back at a revision the Epic has not reached yet.
HandBackRevAtMostHead ==
    /\ \A q \in SeqRange : lcHBRev[q] <= grantHead
    /\ storedHBRev <= grantHead

\* The revision a listed sequence was declared at is immutable once listed:
\* a retry replays the declared revision, and recovery never restamps a listed
\* sequence with a newer head.
HandBackRevImmutable ==
    [][\A q \in SeqRange : (lcHBDigest[q] # NONE /\ lcHBDigest'[q] = lcHBDigest[q]) => lcHBRev'[q] = lcHBRev[q]]_vars

\* Plan B: no old hand-back revives. Once a close fenced the Epic, the
\* hand-back it closed on is at the head that stays frozen; a held claim is
\* pinned to the current head and the published hand-back.
HandBackRevCurrentInv ==
    /\ (closingFence \/ lcState[PrimarySession] = "closed") => storedHBSeq = 0 \/ storedHBRev = grantHead
    /\ claimState = "held" => storedHBSeq > 0 /\ storedHBRev = grantHead

\* Delivery claim: a held claim is bound to the current head, the current
\* work epoch, the fresh published hand-back, an open Epic with no close
\* fence, no unresolved attempt, the in-flight reservation, and a key that
\* has not landed.
ClaimHeldBound ==
    IF claimState = "held"
    THEN
        /\ claimRev = grantHead
        /\ claimEpoch = workEpoch
        /\ claimSeq = storedHBSeq
        /\ claimDigest = storedHBDigest
        /\ storedHBSeq > 0
        /\ storedHBRev = grantHead
        /\ HandBackPublished(PrimarySession)
        /\ HandBackNotReworked(PrimarySession)
        /\ PinMatches(PrimarySession, <<claimSeq, claimDigest>>)
        /\ attempt \in {"none", "not_landed", "intent", "dispatched"}
        /\ pubInFlight
        /\ ~closingFence
        /\ lcState[PrimarySession] # "closed"
        /\ LandedKey(claimRev, claimSeq, claimDigest) # landedKey
    ELSE TRUE

\* An attempt that left the claim's hands is flagged until observed or
\* reconciled: nothing may take a new claim under it, and the attempt in
\* flight is the current claim's key's attempt (a replacement claim key
\* cannot stand over an unresolved attempt).
UnresolvedAttemptFlagged ==
    attempt \in {"intent", "dispatched"} => pubInFlight

UnresolvedAttemptOwned ==
    attempt \in {"intent", "dispatched"} =>
        (attemptKey = Key(claimRev, claimSeq, claimDigest, claimEpoch)
         /\ claimState \in {"held", "voided"})

\* A delivery identity that landed is never held again, in any epoch: the
\* completion key is the verified identity (revision, seq, digest), not the
\* live attempt key, so an epoch bump does not make the receipt eligible.
NoRedeemLandedIdentity ==
    (claimState = "held" /\ landedKey # NOLANDED) =>
        ~(claimRev = landedKey[1] /\ claimSeq = landedKey[2] /\ claimDigest = landedKey[3])

\* The remote's outcome exists only while the attempt is dispatched, and a
\* dispatched attempt always carries one (pending until the remote answers).
RemoteOutcomeOwnedByDispatched ==
    ((remoteOutcome # "none") => attempt = "dispatched")
    /\ ((attempt = "dispatched") => (remoteOutcome \in {"pending", "accepted", "rejected"}))

\* While the remote's outcome is unknown, the reservation is held: nothing
\* releases it or retries on a local guess.
PendingHoldsReservation ==
    ((attempt = "dispatched" /\ remoteOutcome = "pending") => pubInFlight)

\* A landed publication is durable: the delivery identity that landed is
\* recorded, and only a landed observation records one.
LandedRecorded ==
    ((pubOutcome = "landed") => (landedKey # NOLANDED))
    /\ ((landedKey # NOLANDED) => (pubOutcome = "landed"))

\* Promotion is L2-only: no action activates the host.
HostNeverActivated == hostActivated = FALSE

\* An automated close carries the work epoch it captured: a close that
\* fenced or finished presented the current epoch (or is the operator's, OpEpoch).
CloseEpochCurrent ==
    /\ \A c \in CloseOps : closeOpState[c] = "closed" => (closeOpEpoch[c] = OpEpoch \/ closeOpEpoch[c] = workEpoch)
    /\ (closePC \in {"fenced", "settled", "killed", "links_persisted", "tombstone_written"} /\ closeCurOp = NONE) =>
           (closeCurEpoch = OpEpoch \/ closeCurEpoch = workEpoch)
    /\ (closePC \in {"fenced", "settled", "killed", "links_persisted", "tombstone_written"} /\ closeCurOp # NONE) =>
           (closeOpEpoch[closeCurOp] = OpEpoch \/ closeOpEpoch[closeCurOp] = workEpoch)

\* The head never moves back (an action property: PROPERTY in the cfg).
GrantHeadMonotonic == [][grantHead' >= grantHead]_grantHead

\* No amendment once a close began fencing or closed the Epic.
NoAmendAfterCloseBegan ==
    [][(closingFence \/ lcState[PrimarySession] = "closed") => UNCHANGED grantHead]_vars

\* The release phases never bump the grant head and never activate the host:
\* the dispatch fence and every attempt/reconciliation transition leave the
\* grant head and hostActivated alone, and a head bump happens only together
\* with a newly committed amendment.
DispatchNeverBumpsGrant == [][attempt = "intent" /\ attempt' = "dispatched" => UNCHANGED grantHead]_vars

ReleasePhaseOrthogonalToGrant == [][attempt' # attempt => UNCHANGED grantHead]_vars

ReleasePhaseKeepsHostUnactivated == [][attempt' # attempt => UNCHANGED hostActivated]_vars

GrantHeadBumpedOnlyByAmend ==
    [][grantHead' # grantHead => (\E a \in Amends : amDone'[a] /\ ~amDone[a])]_vars

\* No dispatch after the claim is voided: the dispatch fence is written only
\* while the claim is still held (at the current head, epoch and hand-back).
NoDispatchAfterVoid ==
    [][attempt = "intent" /\ attempt' = "dispatched" => claimState = "held"]_vars

\* One dispatch right per attempt: "dispatched" is reached from "intent" alone.
DispatchOnlyFromIntent ==
    [][attempt' = "dispatched" /\ attempt # "dispatched" => attempt = "intent"]_vars

\* A dispatched attempt leaves "dispatched" only through an authoritative
\* remote outcome: no discard, no retry, no reset on the local phase alone.
NoDiscardAfterDispatch ==
    [][attempt = "dispatched" /\ attempt' # "dispatched" => attempt' \in {"landed", "not_landed"}]_vars

\* While the remote's outcome is pending, the attempt stays dispatched and
\* the reservation stays up: neither is released or retried on a local phase.
NoReleaseWhileOutcomeUnknown ==
    [][attempt = "dispatched" /\ remoteOutcome = "pending" =>
          (attempt' = "dispatched" /\ pubInFlight' = TRUE)]_vars

\* GrantHead moves only through GrantAmend itself: an action that bumps the
\* head looks exactly like GrantAmend (one new amendment at the pre-state
\* head, the claim voided, and every other delivery, close, slot and
\* attention variable unchanged).
GrantHeadMovedOnlyByAmend ==
    [][grantHead' # grantHead =>
          (UNCHANGED <<workEpoch, claimRev, claimSeq, claimDigest, claimEpoch, attempt, attemptKey,
                        remoteOutcome, pubInFlight, pubOutcome, landedKey, storedHBRev, hostActivated,
                        closeOpEpoch, closeCurEpoch, coreVars, slotVars, attentionVars, pinVars,
                        lcHBRev, closingFence>>
           /\ claimState' = VoidClaim(claimState)
           /\ (\E a \in Amends : amDone'[a] /\ ~amDone[a] /\ amBase'[a] = grantHead)
           /\ Cardinality({a \in Amends : amDone'[a] /\ ~amDone[a]}) = 1)]_vars

\* The first report's declared revision is the pre-state head at the store,
\* before the recovery exception for a previously stored hand-back applies.
FirstReportAtHead ==
    [][(storedHBSeq' # storedHBSeq /\ storedHBSeq = 0) => storedHBRev' = grantHead]_vars

\* A report's declared revision must be the head when it is accepted: a newly
\* listed sequence carries the pre-state head, unless the entry is recovery of
\* an already stored hand-back, which retains its stored declaration.
FreshReportAtHead ==
    [][\A q \in SeqRange :
         lcHBRev[q] # lcHBRev'[q] =>
             (lcHBRev'[q] = grantHead
              \/ (storedHBSeq > 0 /\ storedHBSeq # 0 /\ lcHBDigest'[q] = storedHBDigest
                  /\ lcHBRev'[q] = storedHBRev))]_vars

\* No replacement claim while the publication reservation is up: once the
\* flag is up and the claim is not held (voided by an escalation or a close,
\* or done), nothing may hold a new claim until the attempt was observed and
\* reconciled and the reservation was cleared.
NoReplacementWhileUnresolved ==
    [][pubInFlight /\ claimState # "held" => claimState' # "held"]_vars

\* A stale epoch is refused: no automated close request with an epoch other
\* than the current one starts, and no close fails over into holding the lock.
NoStaleEpochClose ==
    [][closePC = "idle" /\ closePC' # "idle" =>
          IF closeCurOp' # NONE
          THEN (closeOpEpoch'[closeCurOp'] = OpEpoch \/ closeOpEpoch'[closeCurOp'] = workEpoch)
          ELSE (closeCurEpoch' = OpEpoch \/ closeCurEpoch' = workEpoch)]_vars

\* Once a close fenced the grant, the hand-back it checked stays the one
\* stored and listed: no hand-back step runs (RecordHandBackWith refuses
\* epic_closed under the lock), crash and retry included.
HandBackFrozenAfterFence ==
    [][closingFence => UNCHANGED <<storedHBSeq, storedHBDigest, storedHBOp, lcHBDigest, lcHBOps>>]_vars

\* A close pinned to a hand-back acts only on that one: while a close holds
\* the lifecycle lock (from its op record or start, through the fence and
\* the kill, to its tombstone), the published hand-back is the one its pin
\* names, a keyed close's its persisted record's; and a pinned close op
\* recorded closed (by finishClose or closedAlready) names the published
\* hand-back. With HandBackFrozenAfterFence, the hand-back the Epic closed
\* on is the one the caller verified, across crashes and replays.
ClosePinHonored ==
    /\ (epicLock = "close" /\ closePC # "idle") => PinMatches(closeCurSess, CurClosePin)
    /\ \A c \in CloseOps : closeOpState[c] = "closed" => PinMatches(closeOpSess[c], closeOpPin[c])
    /\ \A s \in Sessions : lcClosedPin[s] # NOPIN => (lcState[s] = "closed" /\ PinMatches(s, lcClosedPin[s]))

\* The first transition of a session's lifecycle into "closed" persists the
\* closing operation's exact pin (including NOPIN for an unpinned close).
ClosedPinRecordedOnClose ==
    [][\A s \in Sessions :
        (lcState[s] # "closed" /\ lcState'[s] = "closed") => lcClosedPin'[s] = CurClosePin]_vars

\* Once a session's lifecycle reaches "closed", its persisted close hand-back
\* pin (whether pinned or NOPIN) never changes.
ClosedPinImmutable ==
    [][\A s \in Sessions : lcState[s] = "closed" => lcClosedPin'[s] = lcClosedPin[s]]_vars

\* No new attention row is kept once a close fenced or closed PrimarySession
\* (refuseClosed under LockEpicLifecycle). Scoped to the new writes; covers
\* neither historical bells nor legacy waits.
NoAttentionAfterCloseFence == ~attentionAfterFence

\* Action property alongside HandBackFrozenAfterFence: once closingFence stands
\* or PrimarySession is closed, attentionKept never changes.
AttentionFrozenAfterFence ==
    [][(closingFence \/ lcState[PrimarySession] = "closed") => UNCHANGED attentionKept]_vars

\* No close fences or closes PrimarySession on a hand-back superseded by
\* settled or in-flight post-hand-back rework (ActiveReworkSeq >= storedHBSeq).
NoCloseOnReworkedHandBack ==
    /\ (closePC \in {"fenced", "settled", "killed", "links_persisted", "tombstone_written"} /\ closeCurSess = PrimarySession /\ storedHBSeq > 0) => storedHBSeq > ActiveReworkSeq
    /\ (lcState[PrimarySession] = "closed" /\ storedHBSeq > 0) => storedHBSeq > ActiveReworkSeq

\* Once a close fences or closes PrimarySession, rework state never changes.
ReworkFrozenAfterFence ==
    [][(closingFence \/ lcState[PrimarySession] = "closed") => UNCHANGED <<reworkSeq, reworkPending>>]_vars

\* The action properties a config checks are listed in its cfg as one name:
\* TLC evaluates each listed property formula separately over every state, so
\* one conjunction over the same conjuncts costs one evaluation instead of one
\* per formula. TLC still names the conjunct that fails ("Action property
\* <name> is violated"), so a falsifying mutation is reported by the same
\* property name as before. Each group is the set the configs listed before the
\* grouping; no property was added or dropped.
FreezeActionProps ==
    /\ HandBackFrozenAfterFence
    /\ AttentionFrozenAfterFence
    /\ ClosedPinRecordedOnClose
    /\ ClosedPinImmutable

LifecycleActionProps ==
    /\ FreezeActionProps
    /\ ReworkFrozenAfterFence

GrantActionProps ==
    /\ LifecycleActionProps
    /\ GrantHeadMonotonic
    /\ NoAmendAfterCloseBegan

DeliveryActionProps ==
    /\ GrantActionProps
    /\ HandBackRevImmutable
    /\ DispatchNeverBumpsGrant
    /\ ReleasePhaseOrthogonalToGrant
    /\ GrantHeadBumpedOnlyByAmend
    /\ NoDiscardAfterDispatch
    /\ NoReleaseWhileOutcomeUnknown
    /\ GrantHeadMovedOnlyByAmend
    /\ FirstReportAtHead
    /\ DispatchOnlyFromIntent
    /\ FreshReportAtHead
    /\ ReleasePhaseKeepsHostUnactivated
    /\ NoDispatchAfterVoid
    /\ NoReplacementWhileUnresolved
    /\ NoStaleEpochClose


=============================================================================
