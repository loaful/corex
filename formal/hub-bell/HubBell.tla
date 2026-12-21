------------------------------ MODULE HubBell ------------------------------
(***************************************************************************)
(* The Hub's bell: one internal ring per Hub inbox entry, delivered to one  *)
(* live personal agent of the Hub through a per-Hub ring store.            *)
(*                                                                         *)
(* Go it models (internal/app/hubring.go, internal/store/hubring.go):      *)
(*   Append       store.AppendHubInbox syncs the entry before any ring.    *)
(*   Start        ringEntry under LockNotify: the bell (hubBell, own       *)
(*                proposal -> suppressed), a record found attempted with   *)
(*                no clean mark reconciled against the pinned target only, *)
(*                a clean negative re-posted to its pinned target while    *)
(*                that lease holds, else Choose among live personals.      *)
(*   Attempt      the attempted record, pinned target and token, written   *)
(*                after PendProvenance and before AMQ.Post (preparePost /  *)
(*                send); with AttemptBeforePost = FALSE it is not, the     *)
(*                negative control.                                        *)
(*   Post         amq's child starts (inflight); Deliver is the child      *)
(*                putting the copy in inbox/new, possibly after the parent *)
(*                crashed (LateChild); ChildFails is a child that delivers *)
(*                nothing.                                                 *)
(*   PostReturns  AMQ.Post returns only once its child is reaped: with no  *)
(*                copy at the target the writer marks the attempt clean    *)
(*                (a clean negative), with one it has the id.              *)
(*   RecordDelivered  delivered, before ensureWaker.                       *)
(*   Crash        at any gap: the lock is released, durable state stays.   *)
(*   Read, Depart, Adopt, Close: the environment.                          *)
(*   Stranded     a delivered ring whose pinned lease is gone, still       *)
(*                unread in inbox/new, re-rung once per target.            *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets

CONSTANTS
    Agents,            \* personal agents of the Hub
    BellEntries,       \* entries the bell rings (hubBell = Bell)
    OwnEntries,        \* proposals a personal agent made (suppressed)
    SilentEntries,     \* entries the bell keeps silent
    NoAgent,
    MaxEpoch,          \* bound on adoptions per agent
    MaxCrashes,        \* bound on crashes
    MaxChildFails,     \* bound on amq children that deliver nothing
    AttemptBeforePost  \* FALSE: the negative control

Entries == BellEntries \cup OwnEntries \cup SilentEntries

States == {"none", "attempted", "clean", "delivered", "suppressed"}
Phases == {"idle", "chosen", "attempted", "posting", "posted"}

VARIABLES
    inbox,      \* entries durably kept in the Hub's inbox
    live,       \* [Agents -> BOOLEAN]: holds a lease
    epoch,      \* [Agents -> Nat]: the lease's epoch
    rec,        \* [Entries -> ring record]
    rung,       \* [Entries -> SUBSET Agents]: targets of a non-clean send
    chosenAt,   \* [Entries -> [Agents -> Nat]]: epoch each target was chosen at (0: never)
    pc,         \* the ringer, serialised by LockNotify
    inflight,   \* <<entry, agent>> amq children still running
    mbox,       \* [Agents -> SUBSET Entries]: copies in inbox/new
    seen,       \* [Agents -> SUBSET Entries]: copies read (inbox/cur)
    copies,     \* [Entries -> [Agents -> Nat]]: copies delivered
    epic,       \* "open", "closing", "closed"
    crashes,
    childFails

vars == <<inbox, live, epoch, rec, rung, chosenAt, pc, inflight, mbox, seen, copies, epic, crashes, childFails>>

NoRec == [state |-> "none", target |-> NoAgent, tepoch |-> 0]
Idle == [phase |-> "idle", entry |-> NoAgent, target |-> NoAgent]

TypeOK ==
    /\ inbox \subseteq Entries
    /\ live \in [Agents -> BOOLEAN]
    /\ epoch \in [Agents -> 0..MaxEpoch]
    /\ \A e \in Entries : rec[e].state \in States /\ rec[e].target \in Agents \cup {NoAgent}
    /\ rung \in [Entries -> SUBSET Agents]
    /\ pc.phase \in Phases
    /\ inflight \subseteq (Entries \X Agents)
    /\ mbox \in [Agents -> SUBSET Entries]
    /\ seen \in [Agents -> SUBSET Entries]
    /\ epic \in {"open", "closing", "closed"}

Init ==
    /\ inbox = {}
    /\ live = [a \in Agents |-> TRUE]
    /\ epoch = [a \in Agents |-> 1]
    /\ rec = [e \in Entries |-> NoRec]
    /\ rung = [e \in Entries |-> {}]
    /\ chosenAt = [e \in Entries |-> [a \in Agents |-> 0]]
    /\ pc = Idle
    /\ inflight = {}
    /\ mbox = [a \in Agents |-> {}]
    /\ seen = [a \in Agents |-> {}]
    /\ copies = [e \in Entries |-> [a \in Agents |-> 0]]
    /\ epic = "open"
    /\ crashes = 0
    /\ childFails = 0

Holds(a, e) == e \in mbox[a] \cup seen[a]
PinnedLive(e) == LET t == rec[e].target IN t # NoAgent /\ live[t] /\ epoch[t] = rec[e].tepoch

\* The environment.
Append(e) ==
    /\ e \notin inbox
    /\ inbox' = inbox \cup {e}
    /\ UNCHANGED <<live, epoch, rec, rung, chosenAt, pc, inflight, mbox, seen, copies, epic, crashes, childFails>>

Read(a, e) ==
    /\ live[a] /\ e \in mbox[a]
    /\ mbox' = [mbox EXCEPT ![a] = @ \ {e}]
    /\ seen' = [seen EXCEPT ![a] = @ \cup {e}]
    /\ UNCHANGED <<inbox, live, epoch, rec, rung, chosenAt, pc, inflight, copies, epic, crashes, childFails>>

Depart(a) ==
    /\ live[a]
    /\ live' = [live EXCEPT ![a] = FALSE]
    /\ UNCHANGED <<inbox, epoch, rec, rung, chosenAt, pc, inflight, mbox, seen, copies, epic, crashes, childFails>>

Adopt(a) ==
    /\ ~live[a] /\ epoch[a] < MaxEpoch
    /\ live' = [live EXCEPT ![a] = TRUE]
    /\ epoch' = [epoch EXCEPT ![a] = @ + 1]
    /\ UNCHANGED <<inbox, rec, rung, chosenAt, pc, inflight, mbox, seen, copies, epic, crashes, childFails>>

Close ==
    /\ epic # "closed"
    /\ epic' = IF epic = "open" THEN "closing" ELSE "closed"
    /\ UNCHANGED <<inbox, live, epoch, rec, rung, chosenAt, pc, inflight, mbox, seen, copies, crashes, childFails>>

\* The ringer (ringEntry, from a producer, the watcher's sweep, or an adoption's).
Choose(e, t) ==
    /\ pc' = [phase |-> "chosen", entry |-> e, target |-> t]
    /\ chosenAt' = [chosenAt EXCEPT ![e][t] = epoch[t]]

Start(e) ==
    /\ pc = Idle /\ e \in inbox /\ epic = "open"
    /\ e \notin SilentEntries
    /\ rec[e].state \in {"none", "attempted", "clean"}
    /\ \/ /\ e \in OwnEntries
          /\ rec' = [rec EXCEPT ![e] = [state |-> "suppressed", target |-> NoAgent, tepoch |-> 0]]
          /\ UNCHANGED <<pc, chosenAt>>
       \/ /\ e \in BellEntries
          /\ rec[e].state = "attempted"
          \* Reconcile the pinned target only: positive proof finalises;
          \* anything else stays unresolved, never re-posted.
          /\ Holds(rec[e].target, e)
          /\ rec' = [rec EXCEPT ![e].state = "delivered"]
          /\ UNCHANGED <<pc, chosenAt>>
       \/ /\ e \in BellEntries
          /\ rec[e].state = "clean" /\ PinnedLive(e)
          /\ Choose(e, rec[e].target)
          /\ UNCHANGED rec
       \/ /\ e \in BellEntries
          /\ \/ rec[e].state = "none"
             \/ rec[e].state = "clean" /\ ~PinnedLive(e)
          /\ \E t \in Agents : live[t] /\ t \notin rung[e] /\ Choose(e, t)
          /\ UNCHANGED rec
    /\ UNCHANGED <<inbox, live, epoch, rung, inflight, mbox, seen, copies, epic, crashes, childFails>>

Stranded(e) ==
    /\ pc = Idle /\ epic = "open" /\ e \in BellEntries
    /\ rec[e].state = "delivered"
    /\ ~PinnedLive(e)
    /\ e \in mbox[rec[e].target]
    /\ \E t \in Agents : live[t] /\ t \notin rung[e] /\ Choose(e, t)
    /\ UNCHANGED <<inbox, live, epoch, rec, rung, inflight, mbox, seen, copies, epic, crashes, childFails>>

Attempt ==
    /\ pc.phase = "chosen"
    /\ LET e == pc.entry t == pc.target IN
       /\ IF AttemptBeforePost
            THEN /\ rec' = [rec EXCEPT ![e] = [state |-> "attempted", target |-> t, tepoch |-> epoch[t]]]
                 /\ rung' = [rung EXCEPT ![e] = @ \cup {t}]
            ELSE UNCHANGED <<rec, rung>>
       /\ pc' = [pc EXCEPT !.phase = "attempted"]
    /\ UNCHANGED <<inbox, live, epoch, chosenAt, inflight, mbox, seen, copies, epic, crashes, childFails>>

Post ==
    /\ pc.phase = "attempted"
    /\ inflight' = inflight \cup {<<pc.entry, pc.target>>}
    /\ pc' = [pc EXCEPT !.phase = "posting"]
    /\ UNCHANGED <<inbox, live, epoch, rec, rung, chosenAt, mbox, seen, copies, epic, crashes, childFails>>

Deliver(e, a) ==
    /\ <<e, a>> \in inflight
    /\ inflight' = inflight \ {<<e, a>>}
    /\ mbox' = [mbox EXCEPT ![a] = @ \cup {e}]
    /\ copies' = [copies EXCEPT ![e][a] = @ + 1]
    /\ UNCHANGED <<inbox, live, epoch, rec, rung, chosenAt, pc, seen, epic, crashes, childFails>>

ChildFails(e, a) ==
    /\ <<e, a>> \in inflight /\ childFails < MaxChildFails
    /\ inflight' = inflight \ {<<e, a>>}
    /\ childFails' = childFails + 1
    /\ UNCHANGED <<inbox, live, epoch, rec, rung, chosenAt, pc, mbox, seen, copies, epic, crashes>>

\* AMQ.Post returns once its child is reaped (exec.Cmd.Run).
PostReturns ==
    /\ pc.phase = "posting"
    /\ <<pc.entry, pc.target>> \notin inflight
    /\ LET e == pc.entry t == pc.target IN
       IF Holds(t, e)
         THEN /\ pc' = [pc EXCEPT !.phase = "posted"]
              /\ UNCHANGED <<rec, rung>>
         ELSE \* A clean negative: the writer saw no copy at its target.
              /\ pc' = Idle
              /\ IF AttemptBeforePost
                   THEN /\ rec' = [rec EXCEPT ![e].state = "clean"]
                        /\ rung' = [rung EXCEPT ![e] = @ \ {t}]
                   ELSE UNCHANGED <<rec, rung>>
    /\ UNCHANGED <<inbox, live, epoch, chosenAt, inflight, mbox, seen, copies, epic, crashes, childFails>>

RecordDelivered ==
    /\ pc.phase = "posted"
    /\ LET e == pc.entry t == pc.target IN
       /\ rec' = [rec EXCEPT ![e] = [state |-> "delivered", target |-> t, tepoch |-> chosenAt[e][t]]]
       /\ rung' = [rung EXCEPT ![e] = @ \cup {t}]
    /\ pc' = Idle
    /\ UNCHANGED <<inbox, live, epoch, chosenAt, inflight, mbox, seen, copies, epic, crashes, childFails>>

Crash ==
    /\ pc # Idle /\ crashes < MaxCrashes
    /\ pc' = Idle
    /\ crashes' = crashes + 1
    /\ UNCHANGED <<inbox, live, epoch, rec, rung, chosenAt, inflight, mbox, seen, copies, epic, childFails>>

Ringer ==
    \/ \E e \in Entries : Start(e) \/ Stranded(e)
    \/ Attempt \/ Post \/ PostReturns \/ RecordDelivered
    \/ \E e \in Entries, a \in Agents : Deliver(e, a)

Env ==
    \/ \E e \in Entries : Append(e)
    \/ \E a \in Agents, e \in Entries : Read(a, e)
    \/ \E a \in Agents : Depart(a) \/ Adopt(a)
    \/ Close
    \/ Crash
    \/ \E e \in Entries, a \in Agents : ChildFails(e, a)

Next == Ringer \/ Env

Fairness ==
    /\ \A e \in Entries : WF_vars(Start(e)) /\ WF_vars(Stranded(e))
    /\ WF_vars(Attempt) /\ WF_vars(Post) /\ WF_vars(PostReturns) /\ WF_vars(RecordDelivered)
    /\ \A e \in Entries, a \in Agents : WF_vars(Deliver(e, a))

\* Adopt is bounded by MaxEpoch, so the environment's leases settle.
Spec == Init /\ [][Next]_vars /\ Fairness

---------------------------------------------------------------------------
\* Safety.

\* The NoSilentDropOnAcceptedWrite analogue: no copy of an entry the inbox
\* does not hold.
EntryDurableBeforeRing ==
    \A e \in Entries : (\E a \in Agents : Holds(a, e) \/ <<e, a>> \in inflight) => e \in inbox

\* A silent entry is never attempted and never reaches a mailbox.
QuietNeverAttempts ==
    \A e \in SilentEntries : rec[e] = NoRec /\ \A a \in Agents : ~Holds(a, e) /\ <<e, a>> \notin inflight

\* A personal agent's own proposal rings nobody.
NoSelfEchoForPersonalProposal ==
    \A e \in OwnEntries : rec[e].state \in {"none", "suppressed"} /\ \A a \in Agents : ~Holds(a, e) /\ <<e, a>> \notin inflight

\* No two targets hold an entry's ring while both still run the lease they
\* were chosen at: a second target is chosen only once the first is gone.
NoSecondTargetWhileFirstLive ==
    \A e \in Entries : \A a, b \in Agents :
        (a # b /\ copies[e][a] > 0 /\ copies[e][b] > 0) =>
            ~(live[a] /\ epoch[a] = chosenAt[e][a] /\ live[b] /\ epoch[b] = chosenAt[e][b])

\* One copy per (entry, target) at most.
AtMostOncePerTarget ==
    \A e \in Entries, a \in Agents : copies[e][a] <= 1

\* A record found attempted with no clean mark (its writer died; a late
\* child may still deliver) is never re-posted: the ringer never chooses
\* for it.
NoAutoResendWhenAmbiguous ==
    [][\A e \in Entries :
        (pc = Idle /\ rec[e].state = "attempted") => ~(pc'.phase = "chosen" /\ pc'.entry = e)]_vars

---------------------------------------------------------------------------
\* Liveness, qualified: once the environment settles, an open Epic's Bell
\* entry with no unresolved attempt is heard by a live personal agent
\* whenever one lives.
Ambiguous(e) == rec[e].state = "attempted" /\ pc.entry # e /\ ~Holds(rec[e].target, e)
\* Heard: read by a personal agent, or waiting unread for a live one.
Heard(e) == \E a \in Agents : (e \in seen[a]) \/ (live[a] /\ e \in mbox[a])

HeardWhileAPersonalLives ==
    <>[](\A e \in BellEntries :
            (e \in inbox /\ epic = "open" /\ (\E a \in Agents : live[a]) /\ ~Ambiguous(e)) => Heard(e))

=============================================================================
