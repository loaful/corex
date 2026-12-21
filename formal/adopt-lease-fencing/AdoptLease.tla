---------------------------- MODULE AdoptLease ----------------------------
(***************************************************************************)
(* Formal model of Identity/Lease invariants (I1-I4) and 3-phase Adopt     *)
(* (Probe / Commit / Reconcile) in corex.                        *)
(*                                                                         *)
(* Sync commit: 06b596ae75cd5337138d8db370ec1479fb71b733                   *)
(* Covered Go files (line anchors at the sync commit):                     *)
(*   - internal/store/identity.go (PutIdentity, AcquireLease,              *)
(*     FinishAdoption, ReleaseLease, Moved, ForgetIdentity, Fence.moved)   *)
(*   - internal/app/adopt.go (Adopt :53, samePlacement :95, liveIn :104,   *)
(*     probeAdoption :193 (ghostReason / movedOut ghosts :297-319),        *)
(*     commitAdoption :378, admitWithGhostReap :887, sameGhost :874,       *)
(*     ghostReason :989, movedOut :1079, reconcileAdoption :663,           *)
(*     labelPane :742, stillCommitted :761, admitHeld :776,                *)
(*     finishAdoption :800)                                                *)
(*   - internal/app/incumbent.go (resolveIdentity, heldElsewhere,          *)
(*     holderGone)                                                         *)
(*   - internal/app/lifecycle.go (releaseBound, sameBinding, sameLease,    *)
(*     forgetIfOver, forgetIdentity)                                       *)
(*   - internal/app/discovery.go (followMoves :153)                        *)
(*                                                                         *)
(* Window moves (5b3d78c, f520b3d): Rex moving a block's window to another *)
(* session (OperatorMovesWindow) is apart from the record following it.    *)
(* Two writers record a move with Store.Moved under LockLifecycle:         *)
(* followMoves (FollowMovesInLayout; FollowMovedOutProbe/Commit, fenced by *)
(* samePlacement) and commitAdoption's admitWithGhostReap for a contested  *)
(* lease Probe found moved out (CommitAdoption, ghostTo).                  *)
(*                                                                         *)
(* Concurrency fidelity note on labelPane (adopt.go:34-36,742-756):        *)
(*   labelPane holds LockPane(block) (not LockLifecycle), checks           *)
(*   sameBinding(now, c.rec) at :752, and then calls Rex.RenameBlock at    *)
(*   :755 while still holding LockPane. Two Go realities are modeled:      *)
(*   1. A competing commitAdoption holds LockLifecycle (:380) and can      *)
(*      replace the lease while RenameBlock is in flight, so the old       *)
(*      RenameBlock CAN finish writing late; LockPane serializes the       *)
(*      replacement's labelPane after it to restore the pane label         *)
(*      (TestAReplacementRelabelsAPaneASupersededAdoptionWroteLate), and   *)
(*      finishAdoption (:800) still returns errSuperseded.                 *)
(*   2. Rex.RenameBlock errors (Adoption.LabelErr) are nonfatal by design  *)
(*      (adopt.go:34-36,689,742): adoption still proceeds through          *)
(*      finishAdoption with the previous handle displayed until a later    *)
(*      rename succeeds. ReconcileLabelDone (success) and                  *)
(*      ReconcileLabelFail (nonfatal LabelErr) model both outcomes, so     *)
(*      PaneLabelMatchesLiveAdopted asserts convergence whenever the live  *)
(*      replacement's RenameBlock succeeded (labelOK), while               *)
(*      SupersededNeverStartsLabelWrite, SupersededNeverFinishesAdoption,  *)
(*      and LockPane release hold unconditionally.                         *)
(*                                                                         *)
(* Ghost-lease reaping model scope (adopt.go: probeAdoption,               *)
(* admitWithGhostReap, ghostReason, sameGhost):                            *)
(*   Models post-read server-instance checks (ServerRestarts: 1 -> 2),     *)
(*   SamePlacement/SameGhost fencing (including srvInst), and both reaping *)
(*   a dead/pre-restart ghost and committing without reaping (non-blocking *)
(*   or uncontested). Refused-admission zero-mutation checks, full         *)
(*   contestedStandings, evaluateAdmission trial-vs-original diff, and     *)
(*   observeBinding's positively-bound local foreground override are       *)
(*   verified by Go -race tests in internal/app/ghost_lease_refusal_test.go.*)
(***************************************************************************)

EXTENDS Naturals, FiniteSets

CONSTANTS
    Handles,      \* e.g. {"h1", "h2"} (same harness kind, testing I1/I3/I4)
    Blocks,       \* e.g. {"b1", "b2"} (blocks on one Rex server)
    Sessions,     \* e.g. {"s1", "s2"} (Rex sessions for Fence / Moved)
    Convs,        \* e.g. {"c1", "c2"} (agent conversation IDs for I1 / /clear)
    Procs,        \* e.g. {"p1", "p2"} (OS process incarnations)
    MaxEpoch,     \* e.g. 3
    MaxGen,       \* e.g. 2
    MaxAttempts,  \* e.g. 3 (matches adoptProbes = 3 in adopt.go:78)
    ReplayStaleFinish, \* BOOLEAN: track finishes while Rex shows the block elsewhere (Finding 2 replay)
    ReplayStaleLayout  \* BOOLEAN: let followMoves' in-layout branch use a layout read before the lock (Finding 3 replay)

NONE == "none"

Adopters == {"a1", "a2"}

VARIABLES
    identities,           \* [Handles -> [exists, sessions, currentConv, fenceSess, fenceGen, lastEpoch]]
    leases,               \* [Handles -> [live, block, sess, proc, epoch, srvInst, adopting, labelOK]]
    procAlive,            \* [Procs -> BOOLEAN]
    serverInst,           \* 1..2 (Rex server instance; increments once on ServerRestarts)
    blockSess,            \* [Blocks -> Sessions] (Rex's truth: the session whose window shows each block)
    paneLock,             \* [Blocks -> Adopters \cup {NONE}] (e.Store.LockPane at adopt.go:743)
    paneLabel,            \* [Blocks -> Handles \cup {NONE}]
    adopter,              \* [Adopters -> adopter state]
    departSnap,           \* [active, handle, block, proc, epoch, conv] (in-flight SessionEnd / Depart)
    departsDone,          \* 0..1 bound on Depart snapshots
    movesDone,            \* 0..1 bound on Rex window moves (OperatorMovesWindow)
    badRelease,           \* Ghost: TRUE if stale-epoch ReleaseLease or mismatched releaseBound succeeded
    stoleLiveInc,         \* Ghost: TRUE if Commit stole a live provably-alive incumbent in another block
    staleEvict,           \* Ghost: TRUE if Commit evicted a newer occupant not matching probe
    staleGhostMove,       \* Ghost: TRUE if Commit recorded a move for a lease other than the probed one
    movedOutMisrecorded,  \* Ghost: TRUE if a moved-out record move wrote a session Rex does not show its block in
    followSnap,           \* [active, snap, to]: followMoves' pre-lock read of a lease whose block left its session
    reapedLiveGhost,      \* Ghost: TRUE if Commit reaped a live ghost on the current Rex server instance
    supersededLabelStart, \* Ghost: TRUE if labelPane started RenameBlock when !sameBinding at adopt.go:752
    supersededFinish,     \* Ghost: TRUE if finishAdoption completed when !sameBinding at adopt.go:800-814
    staleFinish,          \* Ghost: TRUE if finishAdoption completed after the recorded Place/Fence moved
    finishedAway,         \* Ghost (ReplayStaleFinish): TRUE if finishAdoption completed while Rex showed the
                          \* block in a session other than the recorded one
    layoutSnap,           \* [active, sess, blocks] (ReplayStaleLayout): a session layout followMoves read before the lock
    layoutReverted,       \* Ghost: TRUE if an in-layout write recorded a session Rex no longer shows the block in
    occupant              \* [Handles -> BOOLEAN]: the occupant left state named for h (window notes,
                          \* activity recency, ledger, inject log, titles, turn) that ForgetIdentity removes

vars == <<identities, leases, procAlive, serverInst, blockSess, paneLock, paneLabel, adopter, departSnap,
          departsDone, movesDone, badRelease, stoleLiveInc, staleEvict, staleGhostMove, movedOutMisrecorded, followSnap, reapedLiveGhost,
          supersededLabelStart, supersededFinish, staleFinish, finishedAway, layoutSnap, layoutReverted, occupant>>

-----------------------------------------------------------------------------
(* Snapshot & matching helpers mirroring Go predicates                     *)
-----------------------------------------------------------------------------

NoSnap == [present |-> FALSE, handle |-> NONE, block |-> NONE, sess |-> NONE,
           proc |-> NONE, epoch |-> 0, srvInst |-> 0, conv |-> NONE, fenceSess |-> NONE, fenceGen |-> 0]

SnapOf(h) ==
    [present   |-> TRUE,
     handle    |-> h,
     block     |-> leases[h].block,
     sess      |-> leases[h].sess,
     proc      |-> leases[h].proc,
     epoch     |-> leases[h].epoch,
     srvInst   |-> leases[h].srvInst,
     conv      |-> identities[h].currentConv,
     fenceSess |-> identities[h].fenceSess,
     fenceGen  |-> identities[h].fenceGen]

\* internal/app/lifecycle.go:243 sameBinding + :249 sameLease
SameBinding(h, snap) ==
    /\ snap.present
    /\ h = snap.handle
    /\ leases[h].live
    /\ leases[h].epoch = snap.epoch
    /\ leases[h].block = snap.block
    /\ leases[h].proc = snap.proc
    /\ identities[h].currentConv = snap.conv

\* internal/app/adopt.go:95 samePlacement (includes ServerInstance)
SamePlacement(h, snap) ==
    /\ SameBinding(h, snap)
    /\ leases[h].sess = snap.sess
    /\ leases[h].srvInst = snap.srvInst
    /\ identities[h].fenceSess = snap.fenceSess
    /\ identities[h].fenceGen = snap.fenceGen

\* internal/app/adopt.go sameGhost (Role is outside AdoptLease's role-free state)
SameGhost(h, snap) == SamePlacement(h, snap)

\* internal/app/adopt.go:104 liveIn (returns matching handle or NONE)
LiveIn(b) ==
    IF \E h \in Handles : leases[h].live /\ leases[h].block = b
    THEN CHOOSE h \in Handles : leases[h].live /\ leases[h].block = b
    ELSE NONE

\* internal/app/incumbent.go:83 resolveIdentity
\* 1) Identity containing conv in Sessions; 2) live lease of same proc in block.
ResolveIdentity(b, p, c) ==
    IF \E h \in Handles : identities[h].exists /\ c \in identities[h].sessions
    THEN CHOOSE h \in Handles : identities[h].exists /\ c \in identities[h].sessions
    ELSE IF \E h \in Handles : leases[h].live /\ leases[h].block = b /\ leases[h].proc = p
         THEN CHOOSE h \in Handles : leases[h].live /\ leases[h].block = b /\ leases[h].proc = p
         ELSE NONE

\* internal/app/incumbent.go:102 heldElsewhere
HeldElsewhere(h, p) ==
    /\ h # NONE
    /\ leases[h].live
    /\ leases[h].proc # p

\* Pick a fresh unallocated handle (core.NameHandle / takenHandles)
FreeHandle ==
    IF \E h \in Handles : ~identities[h].exists
    THEN CHOOSE h \in Handles : ~identities[h].exists
    ELSE NONE

\* internal/store/identity.go:145 Fence.moved
MovedFenceGen(id, newSess) ==
    IF id.fenceSess # NONE /\ id.fenceSess # newSess
    THEN id.fenceGen + 1
    ELSE id.fenceGen

\* internal/store/identity.go:398-404 AcquireLease epoch computation
NextEpoch(h, p) ==
    LET base == IF identities[h].exists /\ identities[h].lastEpoch > 0
                THEN identities[h].lastEpoch + 1
                ELSE 1
    IN IF leases[h].live /\ leases[h].proc = p
       THEN leases[h].epoch
       ELSE IF leases[h].live
            THEN IF leases[h].epoch + 1 > base THEN leases[h].epoch + 1 ELSE base
            ELSE base

\* internal/store/identity.go:289-297 PutIdentity I1 guard
SessionConflict(targetH, conv) ==
    \E o \in Handles : o # targetH /\ identities[o].exists /\ conv \in identities[o].sessions

-----------------------------------------------------------------------------
(* Initial state                                                           *)
-----------------------------------------------------------------------------

NoFollow == [active |-> FALSE, snap |-> NoSnap, to |-> NONE]

NoLayout == [active |-> FALSE, sess |-> NONE, blocks |-> {}]

EmptyId == [exists |-> FALSE, sessions |-> {}, currentConv |-> NONE,
            fenceSess |-> NONE, fenceGen |-> 0, lastEpoch |-> 0]

EmptyLease == [live |-> FALSE, block |-> NONE, sess |-> NONE,
               proc |-> NONE, epoch |-> 0, srvInst |-> 0, adopting |-> FALSE, labelOK |-> FALSE]

InitAdopter(a) ==
    [pc         |-> "idle",
     block      |-> "b1",
     proc       |-> IF a = "a1" THEN "p1" ELSE "p2",
     conv       |-> IF a = "a1" THEN "c1" ELSE "c2",
     sess       |-> "s1",
     probedOcc  |-> NoSnap,
     holderSnap |-> NoSnap,
     holderGone |-> FALSE,
     ghostSnap  |-> NoSnap,
     ghostTo    |-> NONE,
     committed  |-> NoSnap,
     attempts   |-> 0]

Init ==
    /\ identities           = [h \in Handles |-> EmptyId]
    /\ leases               = [h \in Handles |-> EmptyLease]
    /\ procAlive            = [p \in Procs |-> TRUE]
    /\ serverInst           = 1
    /\ blockSess            = [b \in Blocks |-> "s1"]
    /\ paneLock             = [b \in Blocks |-> NONE]
    /\ paneLabel            = [b \in Blocks |-> NONE]
    /\ adopter              = [a \in Adopters |-> InitAdopter(a)]
    /\ departSnap           = [active |-> FALSE, handle |-> NONE, block |-> NONE,
                               proc |-> NONE, epoch |-> 0, conv |-> NONE]
    /\ departsDone          = 0
    /\ movesDone            = 0
    /\ badRelease           = FALSE
    /\ stoleLiveInc         = FALSE
    /\ staleEvict           = FALSE
    /\ staleGhostMove       = FALSE
    /\ movedOutMisrecorded  = FALSE
    /\ followSnap           = NoFollow
    /\ reapedLiveGhost      = FALSE
    /\ supersededLabelStart = FALSE
    /\ supersededFinish     = FALSE
    /\ staleFinish          = FALSE
    /\ finishedAway         = FALSE
    /\ layoutSnap           = NoLayout
    /\ layoutReverted       = FALSE
    /\ occupant             = [h \in Handles |-> FALSE]

\* Helper: canonical terminal adopter state (drops transient probe/commit snapshots)
TermAdopter(a, terminalPC) ==
    [adopter[a] EXCEPT !.pc = terminalPC, !.probedOcc = NoSnap,
                       !.holderSnap = NoSnap, !.holderGone = FALSE,
                       !.ghostSnap = NoSnap, !.ghostTo = NONE, !.committed = NoSnap, !.attempts = 0]

-----------------------------------------------------------------------------
(* Phase 1: Start & Probe (adopt.go:193 probeAdoption, NO lock)            *)
-----------------------------------------------------------------------------

StartAdopt(a, blk, conv) ==
    /\ adopter[a].pc = "idle"
    /\ procAlive[adopter[a].proc]
    /\ (a = "a1" => blk = "b1" /\ conv = "c1")
    /\ (a = "a2" => (blk = "b1" /\ conv = "c2") \/ (blk = "b2" /\ conv = "c1") \/ (blk = "b2" /\ conv = "c2"))
    /\ adopter' = [adopter EXCEPT ![a] =
          [@ EXCEPT !.pc = "probing", !.block = blk, !.conv = conv,
                    !.sess = blockSess[blk], !.attempts = 1]]
    /\ UNCHANGED <<identities, leases, procAlive, serverInst, blockSess, paneLock, paneLabel, departSnap,
                   departsDone, movesDone, badRelease, stoleLiveInc, staleEvict, staleGhostMove, movedOutMisrecorded, followSnap, reapedLiveGhost,
                   supersededLabelStart, supersededFinish, staleFinish, finishedAway, layoutSnap, layoutReverted, occupant>>

\* Same process p1 switches conversation in b1 (/clear: c1 -> c2), keeping its epoch
\* (adopt.go:505, incumbent.go:84-88, identity.go:400-401). Tests sameBinding's conv check
\* against a late SessionEnd of c1.
StartClear ==
    /\ adopter["a1"].pc = "done"
    /\ adopter["a1"].conv = "c1"
    /\ procAlive["p1"]
    /\ \E h \in Handles : leases[h].live /\ leases[h].proc = "p1" /\ leases[h].block = "b1"
    /\ adopter' = [adopter EXCEPT !["a1"] =
          [@ EXCEPT !.pc = "probing", !.block = "b1", !.conv = "c2",
                    !.sess = blockSess["b1"], !.attempts = 1]]
    /\ UNCHANGED <<identities, leases, procAlive, serverInst, blockSess, paneLock, paneLabel, departSnap,
                   departsDone, movesDone, badRelease, stoleLiveInc, staleEvict, staleGhostMove, movedOutMisrecorded, followSnap, reapedLiveGhost,
                   supersededLabelStart, supersededFinish, staleFinish, finishedAway, layoutSnap, layoutReverted, occupant>>

\* probeAdoption (adopt.go:193-341): reads agents, occupant in block,
\* holderGone verdict when heldElsewhere, and the other live leases recorded
\* in the target session (adopt.go:291-319): each is a ghost Probe proved
\* dead or pre-restart (ghostReason, sampling current serverInst AFTER
\* reading leases, matching observeBinding -> serverRestarted), or else one
\* whose block Rex now shows in another session's window (movedOut, kept
\* only while the session's layout lacks the block); ghostTo is that session.
ProbeAdoption(a) ==
    /\ adopter[a].pc = "probing"
    /\ LET blk    == adopter[a].block
           p      == adopter[a].proc
           conv   == adopter[a].conv
           occH   == LiveIn(blk)
           occS   == IF occH # NONE THEN SnapOf(occH) ELSE NoSnap
           ownH   == ResolveIdentity(blk, p, conv)
           held   == HeldElsewhere(ownH, p)
           hSnap  == IF held THEN SnapOf(ownH) ELSE NoSnap
           hGone  == IF held THEN ~procAlive[leases[ownH].proc] \/ leases[ownH].srvInst # serverInst ELSE FALSE
           curSess == blockSess[blk]
           Contests(h) == h # ownH /\ leases[h].live /\ leases[h].sess = curSess
           Dead(h)  == ~procAlive[leases[h].proc] \/ leases[h].srvInst # serverInst
           MovedOut(h) == blockSess[leases[h].block] # leases[h].sess
           deadH  == IF \E h \in Handles : Contests(h) /\ Dead(h)
                     THEN CHOOSE h \in Handles : Contests(h) /\ Dead(h)
                     ELSE NONE
           movedH == IF \E h \in Handles : Contests(h) /\ ~Dead(h) /\ MovedOut(h)
                     THEN CHOOSE h \in Handles : Contests(h) /\ ~Dead(h) /\ MovedOut(h)
                     ELSE NONE
           ghostH == IF deadH # NONE THEN deadH ELSE movedH
           gSnap  == IF ghostH # NONE THEN SnapOf(ghostH) ELSE NoSnap
           gTo    == IF deadH = NONE /\ movedH # NONE THEN blockSess[leases[movedH].block] ELSE NONE
       IN adopter' = [adopter EXCEPT ![a] =
             [@ EXCEPT !.pc = "probed", !.sess = curSess,
                       !.probedOcc = occS, !.holderSnap = hSnap, !.holderGone = hGone,
                       !.ghostSnap = gSnap, !.ghostTo = gTo]]
    /\ UNCHANGED <<identities, leases, procAlive, serverInst, blockSess, paneLock, paneLabel, departSnap,
                   departsDone, movesDone, badRelease, stoleLiveInc, staleEvict, staleGhostMove, movedOutMisrecorded, followSnap, reapedLiveGhost,
                   supersededLabelStart, supersededFinish, staleFinish, finishedAway, layoutSnap, layoutReverted, occupant>>

-----------------------------------------------------------------------------
(* Phase 2: Commit (adopt.go:378 commitAdoption, UNDER LockLifecycle)      *)
(* Note: Commit holds LockLifecycle, NOT LockPane, so it may interleave    *)
(* while another adopter is inside ReconcileLabelDone (RenameBlock RPC).   *)
-----------------------------------------------------------------------------

CommitAdoption(a) ==
    /\ adopter[a].pc = "probed"
    /\ LET blk    == adopter[a].block
           p      == adopter[a].proc
           conv   == adopter[a].conv
           sess   == adopter[a].sess
           occH   == LiveIn(blk)
           pOcc   == adopter[a].probedOcc
           \* adopt.go:392 stale occupant check
           occStale == (occH # NONE) # pOcc.present \/ (occH # NONE /\ ~SamePlacement(occH, pOcc))
           ownH   == ResolveIdentity(blk, p, conv)
           held   == HeldElsewhere(ownH, p)
           hSnap  == adopter[a].holderSnap
           \* adopt.go:399 stale incumbent verdict check
           incStale == held /\ (~hSnap.present \/ ~SamePlacement(ownH, hSnap))
           \* adopt.go:403 incumbent still alive -> DuplicateSessionError
           incAlive == held /\ ~incStale /\ ~adopter[a].holderGone
           gSnap  == adopter[a].ghostSnap
           gH     == gSnap.handle
           gTo    == adopter[a].ghostTo
           \* adopt.go:918-920 admitWithGhostReap: a probed ghost (dead or moved out) still
           \* live but no longer the lease Probe judged (sameGhost) -> errStaleProbe
           ghostStale == gSnap.present /\ gH # ownH /\ leases[gH].live /\ ~SameGhost(gH, gSnap)
       IN
       IF occStale \/ incStale \/ ghostStale THEN
          /\ IF adopter[a].attempts < MaxAttempts
             THEN adopter' = [adopter EXCEPT ![a] =
                    [@ EXCEPT !.pc = "probing", !.probedOcc = NoSnap,
                              !.holderSnap = NoSnap, !.holderGone = FALSE,
                              !.ghostSnap = NoSnap, !.ghostTo = NONE, !.committed = NoSnap, !.attempts = @ + 1]]
             ELSE adopter' = [adopter EXCEPT ![a] = TermAdopter(a, "failed")]
          /\ UNCHANGED <<identities, leases, procAlive, serverInst, blockSess, paneLock, paneLabel, departSnap,
                         departsDone, movesDone, badRelease, stoleLiveInc, staleEvict, staleGhostMove, movedOutMisrecorded, followSnap, reapedLiveGhost,
                         supersededLabelStart, supersededFinish, staleFinish, finishedAway, layoutSnap, layoutReverted, occupant>>
       ELSE IF incAlive THEN
          /\ adopter' = [adopter EXCEPT ![a] = TermAdopter(a, "refused")]
          /\ UNCHANGED <<identities, leases, procAlive, serverInst, blockSess, paneLock, paneLabel, departSnap,
                         departsDone, movesDone, badRelease, stoleLiveInc, staleEvict, staleGhostMove, movedOutMisrecorded, followSnap, reapedLiveGhost,
                         supersededLabelStart, supersededFinish, staleFinish, finishedAway, layoutSnap, layoutReverted, occupant>>
       ELSE
          LET targetH == IF ownH # NONE THEN ownH ELSE FreeHandle
          IN
          /\ targetH # NONE
          /\ ~SessionConflict(targetH, conv)
          /\ LET ep == NextEpoch(targetH, p)
                 fg == IF identities[targetH].exists
                       THEN MovedFenceGen(identities[targetH], sess)
                       ELSE 0
                 again == ownH # NONE /\ leases[ownH].live /\ leases[ownH].block = blk
                 unfin == ownH # NONE /\ leases[ownH].live /\ leases[ownH].adopting
                 adoptingFlag == ~again \/ unfin
                 newSessions == IF identities[targetH].exists
                                THEN identities[targetH].sessions \cup {conv}
                                ELSE {conv}
                 newId == [exists      |-> TRUE,
                           sessions    |-> newSessions,
                           currentConv |-> conv,
                           fenceSess   |-> sess,
                           fenceGen    |-> fg,
                           lastEpoch   |-> IF identities[targetH].exists
                                           THEN identities[targetH].lastEpoch ELSE 0]
                 newLease == [live     |-> TRUE,
                              block    |-> blk,
                              sess     |-> sess,
                              proc     |-> p,
                              epoch    |-> ep,
                              srvInst  |-> serverInst,
                              adopting |-> adoptingFlag,
                              labelOK  |-> FALSE]
                 \* adopt.go:956-976: a contested ghost still the probed lease is released
                 \* (dead: releaseLease) or has its move recorded (moved out: Store.Moved,
                 \* keeping its lease, handle, and mail), only when that changes admission.
                 canGhost == gSnap.present /\ gH # targetH /\ leases[gH].live /\ SameGhost(gH, gSnap)
                 canReap == canGhost /\ gTo = NONE
                 canMove == canGhost /\ gTo # NONE
                 commitSnap == [present   |-> TRUE,
                                handle    |-> targetH,
                                block     |-> blk,
                                sess      |-> sess,
                                proc      |-> p,
                                epoch     |-> ep,
                                srvInst   |-> serverInst,
                                conv      |-> conv,
                                fenceSess |-> sess,
                                fenceGen  |-> fg]
             IN
             \* Model both acting on an admission-blocking ghost (reapGhost=TRUE: reap
             \* a dead one, record a moved one's move) and leaving a non-blocking ghost
             \* untouched (reapGhost=FALSE).
             \E reapGhost \in IF canReap \/ canMove THEN {TRUE, FALSE} ELSE {FALSE} :
                LET reapH == IF reapGhost /\ canReap THEN gH ELSE NONE
                    moveH == IF reapGhost /\ canMove THEN gH ELSE NONE
                    repH  == IF occH # NONE /\ occH # targetH /\ occH # reapH THEN occH ELSE NONE
                IN
                /\ identities' = [h \in Handles |->
                       IF h = targetH THEN newId
                       ELSE IF h = reapH \/ h = repH THEN [identities[h] EXCEPT !.lastEpoch = leases[h].epoch]
                       ELSE IF h = moveH THEN [identities[h] EXCEPT !.fenceSess = gTo,
                                                   !.fenceGen = MovedFenceGen(identities[h], gTo)]
                       ELSE identities[h]]
                /\ leases' = [h \in Handles |->
                       IF h = targetH THEN newLease
                       ELSE IF h = reapH \/ h = repH THEN EmptyLease
                       ELSE IF h = moveH THEN [leases[h] EXCEPT !.sess = gTo]
                       ELSE leases[h]]
                /\ adopter' = [adopter EXCEPT ![a] =
                       [@ EXCEPT !.pc = "reconcile_label", !.probedOcc = NoSnap,
                                 !.holderSnap = NoSnap, !.holderGone = FALSE,
                                 !.ghostSnap = NoSnap, !.ghostTo = NONE, !.committed = commitSnap]]
                /\ stoleLiveInc' = (stoleLiveInc \/ (held /\ procAlive[leases[ownH].proc] /\ leases[ownH].srvInst = serverInst))
                /\ staleEvict' = (staleEvict \/ (repH # NONE /\ (~pOcc.present \/ ~SamePlacement(repH, pOcc))))
                /\ staleGhostMove' = (staleGhostMove \/ (moveH # NONE /\ ~SameGhost(moveH, gSnap)))
                /\ movedOutMisrecorded' = (movedOutMisrecorded \/ (moveH # NONE /\ gTo # blockSess[leases[moveH].block]))
                /\ reapedLiveGhost' = (reapedLiveGhost \/ (reapH # NONE /\ procAlive[leases[reapH].proc] /\ leases[reapH].srvInst = serverInst))
                /\ UNCHANGED <<procAlive, serverInst, blockSess, paneLock, paneLabel, departSnap, departsDone, movesDone,
                               badRelease, followSnap, supersededLabelStart, supersededFinish, staleFinish, finishedAway, layoutSnap, layoutReverted, occupant>>

-----------------------------------------------------------------------------
(* Phase 3: Reconcile (adopt.go:663, NO LockLifecycle except finish)       *)
-----------------------------------------------------------------------------

\* labelPane step 1 (adopt.go:743-754): acquire LockPane(block), re-read record,
\* check sameBinding. If stale, release LockPane and return errSuperseded;
\* otherwise hold LockPane while RenameBlock RPC runs.
ReconcileLabelStart(a) ==
    /\ adopter[a].pc = "reconcile_label"
    /\ LET c == adopter[a].committed
           h == c.handle
       IN
       /\ paneLock[c.block] = NONE
       /\ IF ~SameBinding(h, c) THEN
             /\ adopter' = [adopter EXCEPT ![a] = TermAdopter(a, "superseded")]
             /\ UNCHANGED <<identities, leases, procAlive, serverInst, blockSess, paneLock, paneLabel, departSnap,
                            departsDone, movesDone, badRelease, stoleLiveInc, staleEvict, staleGhostMove, movedOutMisrecorded, followSnap, reapedLiveGhost,
                            supersededLabelStart, supersededFinish, staleFinish, finishedAway, layoutSnap, layoutReverted, occupant>>
          ELSE
             /\ paneLock' = [paneLock EXCEPT ![c.block] = a]
             /\ adopter' = [adopter EXCEPT ![a] = [@ EXCEPT !.pc = "reconcile_label_rpc"]]
             /\ supersededLabelStart' = (supersededLabelStart \/ ~SameBinding(h, c))
             /\ UNCHANGED <<identities, leases, procAlive, serverInst, blockSess, paneLabel, departSnap,
                            departsDone, movesDone, badRelease, stoleLiveInc, staleEvict, staleGhostMove, movedOutMisrecorded, followSnap, reapedLiveGhost,
                            supersededFinish, staleFinish, finishedAway, layoutSnap, layoutReverted, occupant>>

\* labelPane step 2a (adopt.go:755): RenameBlock RPC succeeds (LabelErr == nil)
\* and releases LockPane. Because LockLifecycle was NOT held during the RPC, a
\* replacement may have committed in between, so this write may land late; LockPane
\* forces the replacement's labelPane to run afterward and converge paneLabel[c.block]
\* whenever the replacement's own RenameBlock succeeds.
ReconcileLabelDone(a) ==
    /\ adopter[a].pc = "reconcile_label_rpc"
    /\ LET c == adopter[a].committed
           h == c.handle
       IN
       /\ paneLock[c.block] = a
       /\ paneLabel' = [paneLabel EXCEPT ![c.block] = h]
       /\ leases' = IF SameBinding(h, c)
                    THEN [leases EXCEPT ![h].labelOK = TRUE]
                    ELSE leases
       /\ paneLock' = [paneLock EXCEPT ![c.block] = NONE]
       /\ adopter' = [adopter EXCEPT ![a] = [@ EXCEPT !.pc = "reconcile_finish"]]
       /\ UNCHANGED <<identities, procAlive, serverInst, blockSess, departSnap,
                      departsDone, movesDone, badRelease, stoleLiveInc, staleEvict, staleGhostMove, movedOutMisrecorded, followSnap, reapedLiveGhost,
                      supersededLabelStart, supersededFinish, staleFinish, finishedAway, layoutSnap, layoutReverted, occupant>>

\* labelPane step 2b (adopt.go:34-36,689,742,755): RenameBlock RPC fails with a
\* nonfatal Rex error (LabelErr != nil) and releases LockPane. paneLabel stays as
\* it was (possibly showing an earlier handle), labelOK stays FALSE, and Reconcile
\* still proceeds to admitHeld and finishAdoption.
ReconcileLabelFail(a) ==
    /\ adopter[a].pc = "reconcile_label_rpc"
    /\ LET c == adopter[a].committed
       IN
       /\ paneLock[c.block] = a
       /\ paneLock' = [paneLock EXCEPT ![c.block] = NONE]
       /\ adopter' = [adopter EXCEPT ![a] = [@ EXCEPT !.pc = "reconcile_finish"]]
       /\ UNCHANGED <<identities, leases, procAlive, serverInst, blockSess, paneLabel, departSnap,
                      departsDone, movesDone, badRelease, stoleLiveInc, staleEvict, staleGhostMove, movedOutMisrecorded, followSnap, reapedLiveGhost,
                      supersededLabelStart, supersededFinish, staleFinish, finishedAway, layoutSnap, layoutReverted, occupant>>

\* admitHeld + finishAdoption (adopt.go:761-820):
\* stillCommitted checks samePlacement (nil), sameBinding (errStaleProbe), else errSuperseded.
\* Under LockLifecycle, clears Adopting via FinishAdoption(h, epoch).
\* Both compare the record only; neither asks Rex where the block is now
\* (FINDINGS.md, Finding 2).
ReconcileFinishAdoption(a) ==
    /\ adopter[a].pc = "reconcile_finish"
    /\ LET c == adopter[a].committed
           h == c.handle
       IN
       IF SamePlacement(h, c) THEN
          /\ leases' = [leases EXCEPT ![h].adopting = FALSE]
          /\ adopter' = [adopter EXCEPT ![a] = TermAdopter(a, "done")]
          /\ staleFinish' = (staleFinish \/ ~SamePlacement(h, c))
          /\ finishedAway' = (finishedAway \/ (ReplayStaleFinish /\ blockSess[leases[h].block] # leases[h].sess))
          /\ supersededFinish' = (supersededFinish \/ ~SameBinding(h, c))
          /\ UNCHANGED <<identities, procAlive, serverInst, blockSess, paneLock, paneLabel, departSnap,
                         departsDone, movesDone, badRelease, stoleLiveInc, staleEvict, staleGhostMove, movedOutMisrecorded, followSnap, reapedLiveGhost,
                         supersededLabelStart, layoutSnap, layoutReverted, occupant>>
       ELSE IF SameBinding(h, c) THEN
          /\ IF adopter[a].attempts < MaxAttempts
             THEN adopter' = [adopter EXCEPT ![a] =
                    [@ EXCEPT !.pc = "probing", !.committed = NoSnap, !.attempts = @ + 1]]
             ELSE adopter' = [adopter EXCEPT ![a] = TermAdopter(a, "failed")]
          /\ UNCHANGED <<identities, leases, procAlive, serverInst, blockSess, paneLock, paneLabel, departSnap,
                         departsDone, movesDone, badRelease, stoleLiveInc, staleEvict, staleGhostMove, movedOutMisrecorded, followSnap, reapedLiveGhost,
                         supersededLabelStart, supersededFinish, staleFinish, finishedAway, layoutSnap, layoutReverted, occupant>>
       ELSE
          /\ adopter' = [adopter EXCEPT ![a] = TermAdopter(a, "superseded")]
          /\ UNCHANGED <<identities, leases, procAlive, serverInst, blockSess, paneLock, paneLabel, departSnap,
                         departsDone, movesDone, badRelease, stoleLiveInc, staleEvict, staleGhostMove, movedOutMisrecorded, followSnap, reapedLiveGhost,
                         supersededLabelStart, supersededFinish, staleFinish, finishedAway, layoutSnap, layoutReverted, occupant>>

-----------------------------------------------------------------------------
(* Concurrent lifecycle actions: process crash, Rex restart, Store.Moved,  *)
(* Depart, stale-epoch ReleaseLease, and ForgetIdentity                    *)
-----------------------------------------------------------------------------

ProcessDies(p) ==
    /\ p = "p1"
    /\ procAlive[p]
    /\ \E h \in Handles : leases[h].live /\ leases[h].proc = p
    /\ procAlive' = [procAlive EXCEPT ![p] = FALSE]
    /\ UNCHANGED <<identities, leases, serverInst, blockSess, paneLock, paneLabel, adopter, departSnap,
                   departsDone, movesDone, badRelease, stoleLiveInc, staleEvict, staleGhostMove, movedOutMisrecorded, followSnap, reapedLiveGhost,
                   supersededLabelStart, supersededFinish, staleFinish, finishedAway, layoutSnap, layoutReverted, occupant>>

ServerRestarts ==
    /\ serverInst = 1
    /\ \E h \in Handles : leases[h].live
    /\ serverInst' = 2
    /\ UNCHANGED <<identities, leases, procAlive, blockSess, paneLock, paneLabel, adopter, departSnap,
                   departsDone, movesDone, badRelease, stoleLiveInc, staleEvict, staleGhostMove, movedOutMisrecorded, followSnap, reapedLiveGhost,
                   supersededLabelStart, supersededFinish, staleFinish, finishedAway, layoutSnap, layoutReverted, occupant>>

\* The operator moves the window of h's block to another Rex session
\* (`rex window move --to`): Rex's truth changes, the block, its process, and
\* its agent keep running, and no record changes yet.
OperatorMovesWindow(h) ==
    /\ movesDone < 1
    /\ leases[h].live
    /\ leases[h].sess = "s1"
    /\ blockSess[leases[h].block] = "s1"
    /\ blockSess' = [blockSess EXCEPT ![leases[h].block] = "s2"]
    /\ movesDone' = movesDone + 1
    /\ UNCHANGED <<identities, leases, procAlive, serverInst, paneLock, paneLabel, adopter, departSnap, departsDone,
                   badRelease, stoleLiveInc, staleEvict, staleGhostMove, movedOutMisrecorded, followSnap, reapedLiveGhost,
                   supersededLabelStart, supersededFinish, staleFinish, finishedAway, layoutSnap, layoutReverted, occupant>>

\* followMoves (discovery.go:153-207) records, under LockLifecycle, where Rex
\* shows each agent's block (Store.Moved; Fence.moved bumps the generation).
\* It has two branches.
\*
\* In-layout branch (discovery.go:191-197): a block in the layout of the
\* session being collected, whose record names another session, is recorded
\* in that session. This step reads Rex under the lock, as a collector whose
\* layout is fresh does. Go reads the layout before the lock and writes it
\* with no fence (discovery.go:128-129,186-202), so a layout read before a
\* window move can write the old session back over a move recorded since:
\* FollowLayoutRead/FollowLayoutCommit, enabled by ReplayStaleLayout
\* (FINDINGS.md, Finding 3).
FollowMovesInLayout(h) ==
    /\ leases[h].live
    /\ blockSess[leases[h].block] # leases[h].sess
    /\ LET to == blockSess[leases[h].block]
       IN
       /\ identities' = [identities EXCEPT ![h].fenceSess = to, ![h].fenceGen = MovedFenceGen(identities[h], to)]
       /\ leases' = [leases EXCEPT ![h].sess = to]
    /\ UNCHANGED <<procAlive, serverInst, blockSess, paneLock, paneLabel, adopter, departSnap, departsDone,
                   movesDone, badRelease, stoleLiveInc, staleEvict, staleGhostMove, movedOutMisrecorded, followSnap, reapedLiveGhost,
                   supersededLabelStart, supersededFinish, staleFinish, finishedAway, layoutSnap, layoutReverted, occupant>>

\* In-layout branch with the layout as read before the lock (ReplayStaleLayout).
\* Step 1 (watcher.go:421-429 -> loadSession, discovery.go:61-71, NO lock):
\* the blocks Rex lists in session s's layout.
FollowLayoutRead(s) ==
    /\ ReplayStaleLayout
    /\ ~layoutSnap.active
    /\ layoutSnap' = [active |-> TRUE, sess |-> s, blocks |-> {b \in Blocks : blockSess[b] = s}]
    /\ UNCHANGED <<identities, leases, procAlive, serverInst, blockSess, paneLock, paneLabel, adopter, departSnap,
                   departsDone, movesDone, badRelease, stoleLiveInc, staleEvict, staleGhostMove, movedOutMisrecorded,
                   followSnap, reapedLiveGhost, supersededLabelStart, supersededFinish, staleFinish, finishedAway,
                   layoutReverted, occupant>>

\* Step 2 (discovery.go:172-202, UNDER LockLifecycle): every live record whose
\* block the read layout lists, and whose record names another session, is
\* recorded in s (Store.Moved, identity.go:487-502), with no samePlacement
\* check against what Rex shows now.
FollowLayoutCommit ==
    /\ layoutSnap.active
    /\ LET s   == layoutSnap.sess
           Upd(k) == leases[k].live /\ leases[k].block \in layoutSnap.blocks /\ leases[k].sess # s
       IN
       /\ identities' = [k \in Handles |->
              IF Upd(k) THEN [identities[k] EXCEPT !.fenceSess = s, !.fenceGen = MovedFenceGen(identities[k], s)]
              ELSE identities[k]]
       /\ leases' = [k \in Handles |-> IF Upd(k) THEN [leases[k] EXCEPT !.sess = s] ELSE leases[k]]
       /\ layoutReverted' = (layoutReverted \/ \E k \in Handles : Upd(k) /\ blockSess[leases[k].block] # s)
    /\ layoutSnap' = NoLayout
    /\ UNCHANGED <<procAlive, serverInst, blockSess, paneLock, paneLabel, adopter, departSnap,
                   departsDone, movesDone, badRelease, stoleLiveInc, staleEvict, staleGhostMove, movedOutMisrecorded,
                   followSnap, reapedLiveGhost, supersededLabelStart, supersededFinish, staleFinish, finishedAway,
                   occupant>>

\* Moved-out branch, step 1 (discovery.go:155-171, NO lock, 5b3d78c): a live
\* record of the session being collected whose block left its layout is
\* asked about (movedOut); Rex shows it in another session's window, to.
FollowMovedOutProbe(h) ==
    /\ ~followSnap.active
    /\ leases[h].live
    /\ blockSess[leases[h].block] # leases[h].sess
    /\ followSnap' = [active |-> TRUE, snap |-> SnapOf(h), to |-> blockSess[leases[h].block]]
    /\ UNCHANGED <<identities, leases, procAlive, serverInst, blockSess, paneLock, paneLabel, adopter, departSnap,
                   departsDone, movesDone, badRelease, stoleLiveInc, staleEvict, staleGhostMove, movedOutMisrecorded,
                   reapedLiveGhost, supersededLabelStart, supersededFinish, staleFinish, finishedAway, layoutSnap, layoutReverted, occupant>>

\* Moved-out branch, step 2 (discovery.go:172-202, UNDER LockLifecycle): the
\* move is recorded only while the lease is still live and placed as read
\* (samePlacement, discovery.go:188); otherwise the record keeps what changed it.
FollowMovedOutCommit ==
    /\ followSnap.active
    /\ LET h  == followSnap.snap.handle
           to == followSnap.to
       IN
       IF leases[h].live /\ SamePlacement(h, followSnap.snap) THEN
          /\ identities' = [identities EXCEPT ![h].fenceSess = to, ![h].fenceGen = MovedFenceGen(identities[h], to)]
          /\ leases' = [leases EXCEPT ![h].sess = to]
          /\ movedOutMisrecorded' = (movedOutMisrecorded \/ to # blockSess[leases[h].block])
          /\ followSnap' = NoFollow
          /\ UNCHANGED <<procAlive, serverInst, blockSess, paneLock, paneLabel, adopter, departSnap, departsDone,
                         movesDone, badRelease, stoleLiveInc, staleEvict, staleGhostMove, reapedLiveGhost,
                         supersededLabelStart, supersededFinish, staleFinish, finishedAway, layoutSnap, layoutReverted, occupant>>
       ELSE
          /\ followSnap' = NoFollow
          /\ UNCHANGED <<identities, leases, procAlive, serverInst, blockSess, paneLock, paneLabel, adopter, departSnap,
                         departsDone, movesDone, badRelease, stoleLiveInc, staleEvict, staleGhostMove, movedOutMisrecorded,
                         reapedLiveGhost, supersededLabelStart, supersededFinish, staleFinish, finishedAway, layoutSnap, layoutReverted, occupant>>

\* Depart / SessionEnd reads binding outside LockLifecycle (lifecycle.go:154-184)
SnapshotDepart(h) ==
    /\ ~departSnap.active
    /\ departsDone < 1
    /\ leases[h].live
    /\ departSnap' = [active |-> TRUE, handle |-> h, block |-> leases[h].block,
                      proc |-> leases[h].proc, epoch |-> leases[h].epoch,
                      conv |-> identities[h].currentConv]
    /\ departsDone' = departsDone + 1
    /\ UNCHANGED <<identities, leases, procAlive, serverInst, blockSess, paneLock, paneLabel, adopter,
                   movesDone, badRelease, stoleLiveInc, staleEvict, staleGhostMove, movedOutMisrecorded, followSnap, reapedLiveGhost,
                   supersededLabelStart, supersededFinish, staleFinish, finishedAway, layoutSnap, layoutReverted, occupant>>

\* releaseBound -> ReleaseLease (lifecycle.go:225, identity.go:441, UNDER LockLifecycle)
CommitDepart ==
    /\ departSnap.active
    /\ LET h == departSnap.handle
           snap == [present |-> TRUE, handle |-> h, block |-> departSnap.block,
                    sess |-> NONE, proc |-> departSnap.proc, epoch |-> departSnap.epoch,
                    srvInst |-> 0, conv |-> departSnap.conv, fenceSess |-> NONE, fenceGen |-> 0]
           cleared == [active |-> FALSE, handle |-> NONE, block |-> NONE,
                       proc |-> NONE, epoch |-> 0, conv |-> NONE]
       IN
       IF SameBinding(h, snap) /\ leases[h].epoch = departSnap.epoch THEN
          /\ identities' = [identities EXCEPT ![h].lastEpoch = leases[h].epoch]
          /\ leases' = [leases EXCEPT ![h] = EmptyLease]
          /\ departSnap' = cleared
          /\ badRelease' = (badRelease \/ ~SameBinding(h, snap) \/ leases[h].epoch # departSnap.epoch)
          /\ UNCHANGED <<procAlive, serverInst, blockSess, paneLock, paneLabel, adopter, departsDone, movesDone,
                         stoleLiveInc, staleEvict, staleGhostMove, movedOutMisrecorded, followSnap, reapedLiveGhost, supersededLabelStart, supersededFinish, staleFinish, finishedAway, layoutSnap, layoutReverted, occupant>>
       ELSE
          /\ departSnap' = cleared
          /\ UNCHANGED <<identities, leases, procAlive, serverInst, blockSess, paneLock, paneLabel, adopter, departsDone,
                         movesDone, badRelease, stoleLiveInc, staleEvict, staleGhostMove, movedOutMisrecorded, followSnap, reapedLiveGhost,
                         supersededLabelStart, supersededFinish, staleFinish, finishedAway, layoutSnap, layoutReverted, occupant>>

\* An occupant leaves state named for its handle while it runs: window notes,
\* activity recency (a personal agent's prompt), its ledger, inject log,
\* titles, and turn. The live guard is atomic with the write because every
\* writer of that state rechecks under h's ledger lock that h still holds
\* the lease it read, acquired at the same time (stillLeased and
\* writeOccupied, inject.go), and forgetting takes that lock (forgetIdentity,
\* lifecycle.go): a write read for an occupant since forgotten never lands.
OccupantWrites(h) ==
    /\ leases[h].live
    /\ ~occupant[h]
    /\ occupant' = [occupant EXCEPT ![h] = TRUE]
    /\ UNCHANGED <<identities, leases, procAlive, serverInst, blockSess, paneLock, paneLabel, adopter, departSnap,
                   departsDone, movesDone, badRelease, stoleLiveInc, staleEvict, staleGhostMove, movedOutMisrecorded, followSnap, reapedLiveGhost,
                   supersededLabelStart, supersededFinish, staleFinish, finishedAway, layoutSnap, layoutReverted>>

\* ForgetIdentity (identity.go:512-533), first step: refuses a live handle and
\* removes every occupant-owned file. A removal that fails is a stutter here:
\* the identity stays and a later pass tries again. Its caller (forgetIfOver
\* and forgetIdentity, lifecycle.go:534-566) holds LockLifecycle and h's ledger
\* lock, and also skips a handle whose departure is unfinished (2b8932d): a
\* stricter precondition than this step's, so the step over-approximates it.
ForgetOccupantState(h) ==
    /\ identities[h].exists
    /\ ~leases[h].live
    /\ occupant[h]
    /\ occupant' = [occupant EXCEPT ![h] = FALSE]
    /\ UNCHANGED <<identities, leases, procAlive, serverInst, blockSess, paneLock, paneLabel, adopter, departSnap,
                   departsDone, movesDone, badRelease, stoleLiveInc, staleEvict, staleGhostMove, movedOutMisrecorded, followSnap, reapedLiveGhost,
                   supersededLabelStart, supersededFinish, staleFinish, finishedAway, layoutSnap, layoutReverted>>

\* ForgetIdentity, commit point: the identity goes last, only once nothing
\* of the occupant is left.
ForgetDepartedIdentity(h) ==
    /\ identities[h].exists
    /\ ~leases[h].live
    /\ ~occupant[h]
    /\ identities' = [identities EXCEPT ![h] = EmptyId]
    /\ UNCHANGED <<leases, procAlive, serverInst, blockSess, paneLock, paneLabel, adopter, departSnap, departsDone,
                   movesDone, badRelease, stoleLiveInc, staleEvict, staleGhostMove, movedOutMisrecorded, followSnap, reapedLiveGhost,
                   supersededLabelStart, supersededFinish, staleFinish, finishedAway, layoutSnap, layoutReverted, occupant>>

Done ==
    /\ \A a \in Adopters : adopter[a].pc \in {"done", "refused", "superseded", "failed"}
    /\ ~departSnap.active
    /\ UNCHANGED vars

Next ==
    \/ \E a \in Adopters, b \in Blocks, c \in Convs : StartAdopt(a, b, c)
    \/ StartClear
    \/ \E a \in Adopters : ProbeAdoption(a)
    \/ \E a \in Adopters : CommitAdoption(a)
    \/ \E a \in Adopters : ReconcileLabelStart(a)
    \/ \E a \in Adopters : ReconcileLabelDone(a)
    \/ \E a \in Adopters : ReconcileLabelFail(a)
    \/ \E a \in Adopters : ReconcileFinishAdoption(a)
    \/ \E p \in Procs : ProcessDies(p)
    \/ ServerRestarts
    \/ \E h \in Handles : OperatorMovesWindow(h)
    \/ \E h \in Handles : FollowMovesInLayout(h)
    \/ \E s \in Sessions : FollowLayoutRead(s)
    \/ FollowLayoutCommit
    \/ \E h \in Handles : FollowMovedOutProbe(h)
    \/ FollowMovedOutCommit
    \/ \E h \in Handles : SnapshotDepart(h)
    \/ CommitDepart
    \/ \E h \in Handles : OccupantWrites(h)
    \/ \E h \in Handles : ForgetOccupantState(h)
    \/ \E h \in Handles : ForgetDepartedIdentity(h)
    \/ Done

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
(* Safety Invariants                                                       *)
-----------------------------------------------------------------------------

I1_UniqueSessionPerKind ==
    \A h1, h2 \in Handles :
        (h1 # h2 /\ identities[h1].exists /\ identities[h2].exists) =>
            (identities[h1].sessions \cap identities[h2].sessions = {})

I2_NoOrphanLease ==
    \A h \in Handles : leases[h].live => identities[h].exists

I3_AtMostOneLiveLeasePerBlock ==
    \A h1, h2 \in Handles :
        (h1 # h2 /\ leases[h1].live /\ leases[h2].live) =>
            leases[h1].block # leases[h2].block

I4_EpochMonotonicAndSafeRelease ==
    /\ ~badRelease
    /\ \A h \in Handles : leases[h].live => leases[h].epoch > identities[h].lastEpoch

\* A forgotten handle keeps nothing of its occupant, so the next agent given
\* it (an adoption that writes a fresh identity) starts clean (spec §4.3).
ForgottenLeavesNoOccupantState ==
    \A h \in Handles : ~identities[h].exists => ~occupant[h]

IncumbentWins == ~stoleLiveInc

StaleProbeNeverEvictsNewerOccupant == ~staleEvict

GhostReapNeverEvictsLiveAgent == ~reapedLiveGhost

\* labelPane never starts a RenameBlock RPC if sameBinding already failed under LockPane.
SupersededNeverStartsLabelWrite == ~supersededLabelStart

\* finishAdoption never clears Adopting or reports adopted if sameBinding failed (even if an
\* earlier RenameBlock finished late while a replacement committed concurrently).
SupersededNeverFinishesAdoption == ~supersededFinish

\* finishAdoption never marks adopted a lease whose recorded placement (Place,
\* Fence, ServerInstance) changed since its Commit, as followMoves or a
\* Commit's moved-out ghost records a window move: it retries from Probe.
RecordedMoveNeverFinishesStale == ~staleFinish

\* finishAdoption never marks adopted a lease while Rex shows its block in a
\* session other than the recorded one. This fails on the current code
\* (FINDINGS.md, Finding 2): finishAdoption checks the record only. Checked by
\* AdoptLeaseMovedFinish.cfg (ReplayStaleFinish = TRUE), an expected-failing
\* replay outside check.sh's default suite.
MovedAdoptionNeverFinishesStale == ~finishedAway

\* An in-layout followMoves write never records a session Rex no longer shows
\* the block in. This fails on the current code (FINDINGS.md, Finding 3);
\* checked by AdoptLeaseStaleLayout.cfg (ReplayStaleLayout = TRUE), an
\* expected-failing replay outside check.sh's default suite.
LayoutWriteNeverRevertsMove == ~layoutReverted

\* A Commit records the move of a contested lease Probe found moved out only
\* while that lease is still the one Probe judged (sameGhost, adopt.go:918):
\* it never rewrites the placement of a lease taken, moved, or replaced since.
GhostMoveNeverRewritesNewerPlacement == ~staleGhostMove

\* A move recorded for a lease found moved out (followMoves' moved-out branch,
\* or a Commit's moved-out ghost) names the session Rex shows the lease's
\* block in when the move is written: a fenced write never puts a lease that
\* was taken over or replaced in another block into a session that block is
\* not in. (The unfenced in-layout branch is outside this rule; see
\* FollowMovesInLayout.)
MovedOutRecordMatchesRex == ~movedOutMisrecorded

\* Final label convergence (conditional on successful RenameBlock, i.e., LabelErr == nil):
\* Once all adopters settle, LockPane is released unconditionally, and for every live
\* adopted handle whose RenameBlock succeeded (labelOK = TRUE), paneLabel[b] equals that
\* live handle (never stays on an earlier superseded late write). When RenameBlock fails
\* with a nonfatal LabelErr (adopt.go:34-36,689), adoption still completes with the prior
\* label displayed.
PaneLabelMatchesLiveAdopted ==
    (\A a \in Adopters : adopter[a].pc \in {"idle", "done", "refused", "superseded", "failed"}) =>
        \A b \in Blocks :
            /\ paneLock[b] = NONE
            /\ \A h \in Handles :
                   (leases[h].live /\ ~leases[h].adopting /\ leases[h].labelOK /\ leases[h].block = b) =>
                       paneLabel[b] = h

=============================================================================
