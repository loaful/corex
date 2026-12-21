-------------------------- MODULE LeadSingleSeat --------------------------
(***************************************************************************)
(* Formal model of read-only Lead single-seat summon fencing and           *)
(* departed-handle resume-retry zombie-pane cleanup in corex.              *)
(*                                                                         *)
(* Sync commit: 06b596ae75cd5337138d8db370ec1479fb71b733                   *)
(* Covered Go files:                                                       *)
(*   - internal/app/summon.go (Summon, seatClaim, seatTaken, leadSeats,    *)
(*     reserve, planResumeCleanup, isOrphanResumeEligible,                 *)
(*     reapOrphanResumeForLiveHandle, reapOrphanResumeTokens,              *)
(*     reapStaleResume, adoptedInBlockSince, dropToken, resume,            *)
(*     launchLocked, start)                                                *)
(*   - internal/app/lead.go (leadRule.holds, sessionLead, claimLead)       *)
(*   - internal/core/summon.go (GuardSummon, SummonCap, MaxDepth)          *)
(*   - internal/store/store.go (Summon.Resumes, Summon.Expired, PutSummon, *)
(*     SetSummonBlock, DeleteSummon, Summons, PendingSummons,              *)
(*     PendingSummonsFor)                                                  *)
(*   - internal/app/adopt.go (commitAdoption atomic PutIdentity +          *)
(*     AcquireLease + DeleteSummon)                                        *)
(*                                                                         *)
(* Sessions are compared as (server, session) keys since e8328d2; the      *)
(* model's one session on one server is unaffected.                        *)
(*                                                                         *)
(* Abstraction note: AdoptSeat requires the launch token to remain in      *)
(* pendingTokens. In Go, a resumed agent whose probeAdoption ran before a  *)
(* reap can still commitAdoption after the token is deleted (lineage       *)
(* resolves its handle and adopt.go checks summoned || SummonToken != ""); *)
(* Go recovers because Session.holds excludes the closed block, allowing   *)
(* the replacement launch and AdoptLease takeover to supersede it.         *)
(***************************************************************************)

EXTENDS Naturals, FiniteSets

CONSTANTS
    SummonCap   \* e.g. 3 (small faithful bound for cap checks; prod core.SummonCap = 6)

NONE == "none"

LeadCallers   == {"s1", "s2"}
HandleCallers == {"sh1", "sh2"}
AllCallers    == LeadCallers \cup HandleCallers
AllHandles    == {"hLead", "hDep", "hNew1", "hNew2"}
RoleName      == "architect"

VARIABLES
    \* Session agents of role "architect": hLead (depth 0, claude, dir d1) is live;
    \* hDep (depth 1, codex, dir d2) starts departed; hNew1/hNew2 are newly launched seats.
    liveSeats,           \* SUBSET AllHandles
    \* Active non-expired summon tokens in store/summons/.
    \* Each token: [owner \in AllCallers, forTarget \in {RoleName, "hDep"},
    \*              resume \in {NONE, "hDep"}, seat \in AllHandles, launched \in BOOLEAN]
    \* launched becomes TRUE only when launchLocked opens the Rex pane carrying
    \* COREX_SUMMON=token and records sm.Block via SetSummonBlock; AdoptSeat
    \* cannot consume an unlaunched reservation.
    pendingTokens,
    \* Open unadopted Rex panes launched to resume hDep (identified by owner).
    unadoptedPanes,      \* SUBSET AllCallers
    \* Rex panes currently holding any live adopted agent (hDep or another live agent
    \* that adopted in the pane without consuming a stale summon token).
    livePanes,           \* SUBSET AllCallers
    \* Two concurrent lead single-seat role summoners (claim != nil)
    sState,              \* [LeadCallers -> [pc, req, seen, targetSeat, didMail]]
    \* Two handle-based resume summoners (target = "hDep", claim = nil), modeling
    \* both concurrent handle-resume races and timeout-then-retry cleanup.
    shState,             \* [HandleCallers -> {"idle", "reserved", "launched", "reaped", "refused", "delivered", "done"}]
    \* Depth-1 seat attempting to summon its own read-only role
    depth1Outcome,       \* {"idle", "refused", "allowed"}
    \* At most one out-of-band adoption of an unadopted pane by another live agent
    otherAdoptedUsed,    \* BOOLEAN
    \* Ghost violation flags
    roleBeatByHandle,    \* TRUE iff role summon reserved while handle-based resume token was pending
    concurrentPairWon,   \* TRUE iff both s1 and s2 won from the same seen snapshot
    refusedMailed,       \* TRUE iff a refused lead single-seat resume mailed hDep
    ownHarnessLaunched,  \* TRUE iff start_own_harness ever progressed past refusal
    adoptedBeforeLaunch, \* TRUE iff AdoptSeat consumed a token whose pane launch never started
    killedLivePane       \* TRUE iff retry cleanup closed a pane holding a live adopted agent

vars == <<liveSeats, pendingTokens, unadoptedPanes, livePanes, sState, shState,
          depth1Outcome, otherAdoptedUsed, roleBeatByHandle, concurrentPairWon,
          refusedMailed, ownHarnessLaunched, adoptedBeforeLaunch, killedLivePane>>

-----------------------------------------------------------------------------
(* Helpers mirroring internal/app/summon.go & internal/store/store.go      *)
-----------------------------------------------------------------------------

RoleTargets == {RoleName} \cup AllHandles

\* store.PendingSummonsFor checks targets[sm.For] || targets[sm.Resume]
PendingForRole ==
    Cardinality({t \in pendingTokens : t.forTarget \in RoleTargets \/ t.resume \in RoleTargets})

\* internal/app/summon.go seatTaken(s, recs, claim)
SeatTaken(seen) ==
    \/ PendingForRole > 0
    \/ \E h \in liveSeats : h \notin seen

TargetSeatFor(w, req) ==
    IF req = "resume_dep" THEN "hDep"
    ELSE IF w = "s1" THEN "hNew1"
    ELSE "hNew2"

AllowedReqs(w) ==
    IF w = "s1" THEN {"resume_dep", "start_other"}
    ELSE {"resume_dep", "start_own_harness"}

InitCaller == [pc |-> "idle", req |-> NONE, seen |-> {}, targetSeat |-> NONE, didMail |-> FALSE]

Init ==
    /\ liveSeats           = {"hLead"}
    /\ pendingTokens       = {}
    /\ unadoptedPanes      = {}
    /\ livePanes           = {}
    /\ sState              = [w \in LeadCallers |-> InitCaller]
    /\ shState             = [h \in HandleCallers |-> "idle"]
    /\ depth1Outcome       = "idle"
    /\ otherAdoptedUsed    = FALSE
    /\ roleBeatByHandle    = FALSE
    /\ concurrentPairWon   = FALSE
    /\ refusedMailed       = FALSE
    /\ ownHarnessLaunched  = FALSE
    /\ adoptedBeforeLaunch = FALSE
    /\ killedLivePane      = FALSE

-----------------------------------------------------------------------------
(* Lead single-seat role summon (claim != nil)                             *)
-----------------------------------------------------------------------------

\* Step 1 (NO LockLifecycle): plan request, build claim={role, seen}, run pre-check
\* seatTaken and self-harness check. Because claim != nil, hDep is NOT mailed before reserve.
LeadPlan(w, req) ==
    /\ sState[w].pc = "idle"
    /\ req \in AllowedReqs(w)
    /\ (req = "resume_dep" => "hDep" \notin liveSeats)
    /\ LET seen == liveSeats
       IN
       IF SeatTaken(seen) \/ req = "start_own_harness" THEN
          /\ sState' = [sState EXCEPT ![w] =
                [pc |-> "refused", req |-> NONE, seen |-> {},
                 targetSeat |-> NONE, didMail |-> FALSE]]
          /\ UNCHANGED <<liveSeats, pendingTokens, unadoptedPanes, livePanes, shState,
                         depth1Outcome, otherAdoptedUsed, roleBeatByHandle, concurrentPairWon,
                         refusedMailed, ownHarnessLaunched, adoptedBeforeLaunch, killedLivePane>>
       ELSE
          /\ sState' = [sState EXCEPT ![w] =
                [pc |-> "planned", req |-> req, seen |-> seen,
                 targetSeat |-> TargetSeatFor(w, req), didMail |-> FALSE]]
          /\ ownHarnessLaunched' = (ownHarnessLaunched \/ req = "start_own_harness")
          /\ UNCHANGED <<liveSeats, pendingTokens, unadoptedPanes, livePanes, shState,
                         depth1Outcome, otherAdoptedUsed, roleBeatByHandle, concurrentPairWon,
                         refusedMailed, adoptedBeforeLaunch, killedLivePane>>

\* Step 2 (UNDER LockLifecycle): reserve for lead single-seat claim (expiredOnly=TRUE).
\* Non-expired tokens are never reaped under claim != nil; seatTaken refuses instead.
LeadReserve(w) ==
    /\ sState[w].pc = "planned"
    /\ LET seen == sState[w].seen
           hasHandlePending == \E t \in pendingTokens : t.forTarget = "hDep"
           overCap == Cardinality(liveSeats) + Cardinality(pendingTokens) + 1 > SummonCap
       IN
       IF SeatTaken(seen) \/ overCap THEN
          /\ sState' = [sState EXCEPT ![w] =
                [pc |-> "refused", req |-> NONE, seen |-> {}, targetSeat |-> NONE, didMail |-> FALSE]]
          /\ refusedMailed' = (refusedMailed \/ sState[w].didMail)
          /\ UNCHANGED <<liveSeats, pendingTokens, unadoptedPanes, livePanes, shState,
                         depth1Outcome, otherAdoptedUsed, roleBeatByHandle, concurrentPairWon,
                         ownHarnessLaunched, adoptedBeforeLaunch, killedLivePane>>
       ELSE
          LET resHandle == IF sState[w].req = "resume_dep" THEN "hDep" ELSE NONE
              tok == [owner |-> w, forTarget |-> RoleName, resume |-> resHandle,
                      seat |-> sState[w].targetSeat, launched |-> FALSE]
              other == IF w = "s1" THEN "s2" ELSE "s1"
              sameSnapWin == sState[other].pc \in {"reserved", "launched"} /\ sState[other].seen = seen
          IN
          /\ pendingTokens' = pendingTokens \cup {tok}
          /\ sState' = [sState EXCEPT ![w].pc = "reserved"]
          /\ roleBeatByHandle' = (roleBeatByHandle \/ hasHandlePending)
          /\ concurrentPairWon' = (concurrentPairWon \/ sameSnapWin)
          /\ UNCHANGED <<liveSeats, unadoptedPanes, livePanes, shState, depth1Outcome,
                         otherAdoptedUsed, refusedMailed, ownHarnessLaunched,
                         adoptedBeforeLaunch, killedLivePane>>

\* Step 3a (UNDER LockLifecycle): mail departed (if resume_dep), check errAlreadyLive,
\* launch Rex pane with COREX_SUMMON=token, and record sm.Block (SetSummonBlock).
LeadMailAndLaunch(w) ==
    /\ sState[w].pc = "reserved"
    /\ \E t \in pendingTokens :
          /\ t.owner = w
          /\ ~t.launched
          /\ IF t.resume = "hDep" /\ "hDep" \in liveSeats THEN
                /\ pendingTokens' = pendingTokens \ {t}
                /\ unadoptedPanes' = unadoptedPanes
                /\ sState' = [sState EXCEPT ![w] =
                      [@ EXCEPT !.pc = "launched",
                                !.req = NONE,
                                !.targetSeat = NONE,
                                !.didMail = TRUE]]
             ELSE
                /\ pendingTokens' = (pendingTokens \ {t}) \cup {[t EXCEPT !.launched = TRUE]}
                /\ unadoptedPanes' = IF t.resume = "hDep" THEN unadoptedPanes \cup {w} ELSE unadoptedPanes
                /\ sState' = [sState EXCEPT ![w] =
                      [@ EXCEPT !.pc = "launched",
                                !.req = NONE,
                                !.targetSeat = NONE,
                                !.didMail = (sState[w].req = "resume_dep")]]
    /\ UNCHANGED <<liveSeats, livePanes, shState, depth1Outcome, otherAdoptedUsed,
                   roleBeatByHandle, concurrentPairWon, refusedMailed, ownHarnessLaunched,
                   adoptedBeforeLaunch, killedLivePane>>

\* Step 3b: pre-launch failure (mail error, preflight refusal, caller gone) -> dropToken.
LeadDropTokenOnError(w) ==
    /\ sState[w].pc = "reserved"
    /\ pendingTokens' = {t \in pendingTokens : t.owner # w}
    /\ sState' = [sState EXCEPT ![w] =
          [pc |-> "refused", req |-> NONE, seen |-> {}, targetSeat |-> NONE, didMail |-> FALSE]]
    /\ UNCHANGED <<liveSeats, unadoptedPanes, livePanes, shState, depth1Outcome,
                   otherAdoptedUsed, roleBeatByHandle, concurrentPairWon, refusedMailed,
                   ownHarnessLaunched, adoptedBeforeLaunch, killedLivePane>>

-----------------------------------------------------------------------------
(* Handle-based resume and retry cleanup (target = "hDep", claim = nil)    *)
-----------------------------------------------------------------------------

\* UNDER LockLifecycle (reserve / live handle delivery):
\*   1. If hDep is already live: deliver without closing any live pane; drop launched
\*      orphan resume tokens (preserving non-expired unlaunched reservations).
\*   2. If an unlaunched resume token for hDep is in flight: refuse (no duplicate launch).
\*   3. Otherwise, check cap excluding stale launched resume tokens for hDep; on success,
\*      reap each stale token (closing its pane ONLY when still unadopted and not in livePanes)
\*      and write a fresh unlaunched token for h.
HandleResumeReserve(h) ==
    /\ shState[h] = "idle"
    /\ IF "hDep" \in liveSeats THEN
          LET stale == {t \in pendingTokens : t.resume = "hDep" /\ t.launched}
              staleOwners == {t.owner : t \in stale}
              closedPanes == (staleOwners \cap unadoptedPanes) \ livePanes
          IN
          /\ pendingTokens' = pendingTokens \ stale
          /\ unadoptedPanes' = unadoptedPanes \ closedPanes
          /\ killedLivePane' = (killedLivePane \/ (closedPanes \cap livePanes # {}))
          /\ shState' = [shState EXCEPT ![h] = "delivered"]
          /\ UNCHANGED <<liveSeats, livePanes, sState, depth1Outcome,
                         otherAdoptedUsed, roleBeatByHandle, concurrentPairWon, refusedMailed,
                         ownHarnessLaunched, adoptedBeforeLaunch>>
       ELSE IF \E t \in pendingTokens : t.resume = "hDep" /\ ~t.launched THEN
          /\ shState' = [shState EXCEPT ![h] = "refused"]
          /\ UNCHANGED <<liveSeats, pendingTokens, unadoptedPanes, livePanes, sState,
                         depth1Outcome, otherAdoptedUsed, roleBeatByHandle, concurrentPairWon,
                         refusedMailed, ownHarnessLaunched, adoptedBeforeLaunch, killedLivePane>>
       ELSE
          LET stale == {t \in pendingTokens : t.resume = "hDep" /\ t.launched}
              effectivePending == Cardinality(pendingTokens \ stale)
          IN
          IF Cardinality(liveSeats) + effectivePending + 1 > SummonCap THEN
             /\ shState' = [shState EXCEPT ![h] = "refused"]
             /\ UNCHANGED <<liveSeats, pendingTokens, unadoptedPanes, livePanes, sState,
                            depth1Outcome, otherAdoptedUsed, roleBeatByHandle, concurrentPairWon,
                            refusedMailed, ownHarnessLaunched, adoptedBeforeLaunch, killedLivePane>>
          ELSE
             LET staleOwners == {t.owner : t \in stale}
                 closedPanes == (staleOwners \cap unadoptedPanes) \ livePanes
                 tok == [owner |-> h, forTarget |-> "hDep", resume |-> "hDep",
                         seat |-> "hDep", launched |-> FALSE]
             IN
             /\ pendingTokens' = (pendingTokens \ stale) \cup {tok}
             /\ unadoptedPanes' = unadoptedPanes \ closedPanes
             /\ killedLivePane' = (killedLivePane \/ (closedPanes \cap livePanes # {}))
             /\ sState' = [w \in LeadCallers |->
                    IF w \in staleOwners THEN [sState[w] EXCEPT !.pc = "reaped"]
                    ELSE sState[w]]
             /\ shState' = [k \in HandleCallers |->
                    IF k = h THEN "reserved"
                    ELSE IF k \in staleOwners THEN "reaped"
                    ELSE shState[k]]
             /\ UNCHANGED <<liveSeats, livePanes, depth1Outcome, otherAdoptedUsed,
                            roleBeatByHandle, concurrentPairWon, refusedMailed,
                            ownHarnessLaunched, adoptedBeforeLaunch>>

\* UNDER LockLifecycle (launchLocked): re-check errAlreadyLive, open pane, SetSummonBlock.
HandleResumeLaunch(h) ==
    /\ shState[h] = "reserved"
    /\ \E t \in pendingTokens :
          /\ t.owner = h
          /\ ~t.launched
          /\ IF "hDep" \in liveSeats THEN
                /\ pendingTokens' = pendingTokens \ {t}
                /\ unadoptedPanes' = unadoptedPanes
                /\ shState' = [shState EXCEPT ![h] = "delivered"]
             ELSE
                /\ pendingTokens' = (pendingTokens \ {t}) \cup {[t EXCEPT !.launched = TRUE]}
                /\ unadoptedPanes' = unadoptedPanes \cup {h}
                /\ shState' = [shState EXCEPT ![h] = "launched"]
    /\ UNCHANGED <<liveSeats, livePanes, sState, depth1Outcome, otherAdoptedUsed,
                   roleBeatByHandle, concurrentPairWon, refusedMailed, ownHarnessLaunched,
                   adoptedBeforeLaunch, killedLivePane>>

-----------------------------------------------------------------------------
(* Atomic Commit Adoption of a launched seat (adopt.go)                    *)
-----------------------------------------------------------------------------

\* Only a started pane (t.launched = TRUE) carrying COREX_SUMMON=token commits
\* adoption: PutIdentity + AcquireLease + DeleteSummon. A reaped pane is closed
\* and no longer in unadoptedPanes (and its token was removed).
AdoptSeat ==
    \E t \in pendingTokens :
        /\ t.launched
        /\ t.seat \notin liveSeats
        /\ (t.resume = "hDep" => t.owner \in unadoptedPanes)
        /\ liveSeats' = liveSeats \cup {t.seat}
        /\ pendingTokens' = pendingTokens \ {t}
        /\ unadoptedPanes' = unadoptedPanes \ {t.owner}
        /\ livePanes' = livePanes \cup {t.owner}
        /\ shState' = IF t.owner \in HandleCallers
                      THEN [shState EXCEPT ![t.owner] = "done"]
                      ELSE shState
        /\ adoptedBeforeLaunch' = (adoptedBeforeLaunch \/ ~t.launched)
        /\ UNCHANGED <<sState, depth1Outcome, otherAdoptedUsed, roleBeatByHandle,
                       concurrentPairWon, refusedMailed, ownHarnessLaunched, killedLivePane>>

\* Out-of-band adoption of an unadopted launch pane by another live agent
\* without consuming the stale summon token: tests that retry cleanup deletes
\* the obsolete token without closing the now-occupied live pane.
OtherAgentAdoptsPane ==
    /\ ~otherAdoptedUsed
    /\ \E p \in unadoptedPanes :
          /\ p \notin livePanes
          /\ unadoptedPanes' = unadoptedPanes \ {p}
          /\ livePanes' = livePanes \cup {p}
          /\ otherAdoptedUsed' = TRUE
    /\ UNCHANGED <<liveSeats, pendingTokens, sState, shState, depth1Outcome,
                   roleBeatByHandle, concurrentPairWon, refusedMailed, ownHarnessLaunched,
                   adoptedBeforeLaunch, killedLivePane>>

-----------------------------------------------------------------------------
(* Depth-1 read-only seat attempting to summon its own role                *)
-----------------------------------------------------------------------------

Depth1SeatAttemptsSummon ==
    /\ depth1Outcome = "idle"
    /\ \E h \in liveSeats : h # "hLead"
    /\ LET isLead == FALSE \* sessionLead(rec) returns false when rec.Parent != "" (lead.go:70)
           depth == 1
           inChain == TRUE
           cycleExempt == isLead /\ depth = 0
       IN depth1Outcome' = IF inChain /\ ~cycleExempt THEN "refused" ELSE "allowed"
    /\ UNCHANGED <<liveSeats, pendingTokens, unadoptedPanes, livePanes, sState, shState,
                   otherAdoptedUsed, roleBeatByHandle, concurrentPairWon, refusedMailed,
                   ownHarnessLaunched, adoptedBeforeLaunch, killedLivePane>>

Done ==
    /\ \A w \in LeadCallers : sState[w].pc \in {"launched", "reaped", "refused"}
    /\ \A h \in HandleCallers : shState[h] \in {"idle", "launched", "reaped", "refused", "delivered", "done"}
    /\ \A t \in pendingTokens : t.owner \in livePanes
    /\ unadoptedPanes = {}
    /\ UNCHANGED vars

Next ==
    \/ \E w \in LeadCallers : \E req \in AllowedReqs(w) : LeadPlan(w, req)
    \/ \E w \in LeadCallers : LeadReserve(w)
    \/ \E w \in LeadCallers : LeadMailAndLaunch(w)
    \/ \E w \in LeadCallers : LeadDropTokenOnError(w)
    \/ \E h \in HandleCallers : HandleResumeReserve(h)
    \/ \E h \in HandleCallers : HandleResumeLaunch(h)
    \/ AdoptSeat
    \/ OtherAgentAdoptsPane
    \/ Depth1SeatAttemptsSummon
    \/ Done

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
(* Safety Invariants                                                       *)
-----------------------------------------------------------------------------

AtMostOnePendingRoleSeat ==
    Cardinality({t \in pendingTokens : t.forTarget = RoleName}) <= 1

NoRoleSeatWhileHandleResumePending == ~roleBeatByHandle

AtMostOneWinnerFromConcurrentRace == ~concurrentPairWon

RefusedLeadResumeNeverMails ==
    /\ ~refusedMailed
    /\ \A w \in LeadCallers : (sState[w].pc = "refused") => ~sState[w].didMail

LeadOwnHarnessNeverDuplicated == ~ownHarnessLaunched

DepthOneSeatNeverSummonsOwnRole == depth1Outcome # "allowed"

\* Causality: no reservation token is consumed before its pane launch starts, and no
\* brand-new seat (hNew1 / hNew2) becomes live before its summoner started launching it.
NoAdoptionBeforeLaunch ==
    /\ ~adoptedBeforeLaunch
    /\ ("hNew1" \in liveSeats => sState["s1"].pc = "launched")
    /\ ("hNew2" \in liveSeats => sState["s2"].pc = "launched")

SummonCapRespected ==
    Cardinality(liveSeats) + Cardinality(pendingTokens) <= SummonCap

\* OWL-11: at most one pending resume token and at most one open unadopted pane
\* exist for the departed handle at any time, and every unadopted pane is backed
\* by a launched resume token (no leaked zombie panes).
AtMostOnePendingResumeForDeparted ==
    Cardinality({t \in pendingTokens : t.resume = "hDep"}) <= 1

AtMostOneUnadoptedPaneForDeparted ==
    /\ Cardinality(unadoptedPanes) <= 1
    /\ \A p \in unadoptedPanes :
           \E t \in pendingTokens : t.owner = p /\ t.resume = "hDep" /\ t.launched

\* OWL-11: retry cleanup never closes a pane occupied by a live adopted agent.
LiveAdoptedPaneNeverClosed == ~killedLivePane

=============================================================================
