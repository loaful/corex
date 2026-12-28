------------------------------ MODULE HubBell ------------------------------
(***************************************************************************)
(* The Hub's bell: each entry of a Hub's inbox is heard once by the live   *)
(* personal agent that owns its Epic, or holds the project that does, or   *)
(* else is shown once on the user's desktop and waits for one, through a   *)
(* per-Hub ring store.                                                     *)
(*                                                                         *)
(* Go it models (internal/app/hubring.go, internal/app/hubnotice.go,       *)
(* internal/store/hubring.go):                                             *)
(*   Append       store.AppendHubInbox syncs the entry before any ring.    *)
(*   Suppress     ringEntry: a personal agent's own proposal.              *)
(*   Reconcile    carryRing: a record found attempted whose copy is at its *)
(*                pinned target is delivered.                              *)
(*   Ring         carryRing -> sendRing: who hears for the Epic's owner    *)
(*                (hearer), asked for right before the post, while it is   *)
(*                live and holds no copy.                                  *)
(*   Attempt      the attempted record, pinned target and token, written   *)
(*                after PendProvenance and before AMQ.Post; with           *)
(*                AttemptBeforePost = FALSE it is not.                     *)
(*   Post         amq's child starts (inflight); Deliver is the child      *)
(*                putting the copy in inbox/new, possibly after the parent *)
(*                crashed; ChildFails is a child that delivers nothing.    *)
(*   PostReturns  AMQ.Post returns only once its child is reaped: with no  *)
(*                copy at the target the writer marks the attempt clean,   *)
(*                with one it has the id.                                  *)
(*   RecordDelivered  delivered, before ensureWaker.                       *)
(*   Show         showEntry: nobody can hear the entry now, and it was not *)
(*                shown. NoticeTaken is the desktop taking the notice,     *)
(*                NoticeFails the desktop refusing it (or turned off), and *)
(*                RecordShown the record, written after it.                *)
(*   Retire       a closed Epic's entry, once shown, rings nobody.         *)
(*   Crash        at any gap: the lock is released, durable state stays.   *)
(*   Read, Depart, Adopt, Close: the environment.                          *)
(*   Adopt, Sit   commitAdoption -> sitDown (internal/app/project.go): an  *)
(*                agent of the project holds it from an adoption on when   *)
(*                nobody does; Sit is the next start of one that runs.     *)
(*                Depart frees the project with the lease.                 *)
(*   Quarantine   the arrival gate (core.CanExchange, project_not_held)    *)
(*                takes a ring from an agent of the project that does not  *)
(*                hold it; quarantinedFrom then has the ring sent again.   *)
(*   Take         takeLocked: a live agent finds no live owner and becomes *)
(*                the owner, one step under LockEpicLifecycle. TakeByForce *)
(*                (--force) moves the Epic from a live owner. With         *)
(*                TakeIsOneStep = FALSE the check (TakeChecks) and the     *)
(*                write (TakeWrites) are two. The holder of the project    *)
(*                takes for the project, and an agent that does not hold   *)
(*                its project takes nothing.                               *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets

CONSTANTS
    Agents,            \* personal agents of the Hub
    OfProject,            \* those among them that have the project
    Project,              \* the project, as the owner of the Epic
    BellEntries,       \* entries the bell rings (hubBell = Bell)
    OwnEntries,        \* proposals a personal agent made (suppressed)
    SilentEntries,     \* entries the bell keeps silent
    NoAgent,
    MaxEpoch,          \* bound on adoptions per agent
    MaxCrashes,        \* bound on crashes
    MaxChildFails,     \* bound on amq children that deliver nothing
    MaxNoticeFails,    \* bound on notices the desktop does not take
    \* Each is TRUE as built; FALSE is a negative control.
    AttemptBeforePost, \* the attempted record before AMQ.Post
    OwnerOnly,         \* no owner lives: nobody is rung (else any live agent is)
    HolderOnly,        \* a project's Epic rings its holder (else any agent of it)
    ShowsUnheard,      \* what nobody can hear is shown on the desktop
    CloseShows,        \* so is what nobody heard when its Epic closed
    ShownOnlyIfTaken,  \* a notice that failed is not recorded as shown
    TakeIsOneStep      \* no agent takes between another's check and write

Entries == BellEntries \cup OwnEntries \cup SilentEntries

Sends == {"no", "attempted", "clean", "delivered"}
Phases == {"idle", "chosen", "attempted", "posting", "posted", "showing", "shown"}

VARIABLES
    inbox,      \* entries durably kept in the Hub's inbox
    live,       \* [Agents -> BOOLEAN]: holds a lease
    epoch,      \* [Agents -> Nat]: the lease's epoch
    sent,       \* [Entries -> [Agents -> Sends]]: the record's send to each target
    chosenAt,   \* [Entries -> [Agents -> Nat]]: the lease epoch each was pinned at (0: never)
    over,       \* entries whose record is suppressed
    pc,         \* the ringer, serialised by LockNotify
    inflight,   \* <<entry, agent>> amq children still running
    mbox,       \* [Agents -> SUBSET Entries]: copies in inbox/new
    seen,       \* [Agents -> SUBSET Entries]: copies read (inbox/cur)
    copies,     \* [Entries -> [Agents -> Nat]]: copies delivered
    epic,       \* "open", "closing", "closed"
    owner,      \* the one record of who owns the Epic: an agent, Project, or NoAgent
    holder,     \* the agent whose lease holds the project, or NoAgent
    gone,       \* [Entries -> SUBSET Agents]: the gate took this target's copy
    checked,    \* agents that found no live owner and have not written yet
    robbed,     \* a take without --force displaced a live owner
    shown,      \* [Entries -> Nat]: times the desktop showed it
    shownRec,   \* [Entries -> BOOLEAN]: the record says it was shown
    closeHeld,  \* entries a live agent held, or had read, when the Epic closed
    crashes,
    childFails,
    noticeFails

ring == <<sent, chosenAt, over>>
mail == <<inflight, mbox, seen, copies, gone>>
people == <<live, epoch, owner, holder, checked, robbed>>
desktop == <<shown, shownRec, noticeFails>>
closes == <<epic, closeHeld>>
vars == <<inbox, people, ring, pc, mail, desktop, closes, crashes, childFails>>

\* owner is the agent the ringer read as the one that hears, and ofProject that it
\* read it as the project's holder.
Idle == [phase |-> "idle", entry |-> NoAgent, target |-> NoAgent, owner |-> NoAgent, ofProject |-> FALSE]

TypeOK ==
    /\ inbox \subseteq Entries
    /\ live \in [Agents -> BOOLEAN]
    /\ epoch \in [Agents -> 0..MaxEpoch]
    /\ sent \in [Entries -> [Agents -> Sends]]
    /\ over \subseteq Entries
    /\ pc.phase \in Phases
    /\ inflight \subseteq (Entries \X Agents)
    /\ mbox \in [Agents -> SUBSET Entries]
    /\ seen \in [Agents -> SUBSET Entries]
    /\ epic \in {"open", "closing", "closed"}
    /\ owner \in Agents \cup {NoAgent, Project}
    /\ holder \in OfProject \cup {NoAgent}
    /\ gone \in [Entries -> SUBSET Agents]
    /\ checked \subseteq Agents
    /\ robbed \in BOOLEAN
    /\ shownRec \in [Entries -> BOOLEAN]
    /\ closeHeld \subseteq Entries

Init ==
    /\ inbox = {}
    /\ live = [a \in Agents |-> TRUE]
    /\ epoch = [a \in Agents |-> 1]
    /\ sent = [e \in Entries |-> [a \in Agents |-> "no"]]
    /\ over = {}
    /\ chosenAt = [e \in Entries |-> [a \in Agents |-> 0]]
    /\ pc = Idle
    /\ inflight = {}
    /\ mbox = [a \in Agents |-> {}]
    /\ seen = [a \in Agents |-> {}]
    /\ copies = [e \in Entries |-> [a \in Agents |-> 0]]
    /\ epic = "open"
    /\ owner \in (Agents \ OfProject) \cup {NoAgent} \cup (IF OfProject = {} THEN {} ELSE {Project})
    /\ holder \in OfProject \cup {NoAgent}
    /\ gone = [e \in Entries |-> {}]
    /\ checked = {}
    /\ robbed = FALSE
    /\ shown = [e \in Entries |-> 0]
    /\ shownRec = [e \in Entries |-> FALSE]
    /\ closeHeld = {}
    /\ crashes = 0
    /\ childFails = 0
    /\ noticeFails = 0

Holds(a, e) == e \in mbox[a] \cup seen[a]
\* a still runs the lease its send was pinned to.
RunsOn(e, a) == live[a] /\ epoch[a] = chosenAt[e][a]
\* a has the project and does not hold it.
OffProject(a) == a \in OfProject /\ holder # a
\* Who hears for the owner, and what a owns an Epic as.
Hearer == IF owner = Project THEN holder ELSE owner
Owning(a) == IF a \in OfProject THEN Project ELSE a
OwnerLive == Hearer # NoAgent /\ live[Hearer]
\* Heard: read by a personal agent, or waiting unread for a live one.
Heard(e) == \E a \in Agents : (e \in seen[a]) \/ (live[a] /\ e \in mbox[a])

\* The environment.
Append(e) ==
    /\ e \notin inbox
    /\ inbox' = inbox \cup {e}
    /\ UNCHANGED <<people, ring, pc, mail, desktop, closes, crashes, childFails>>

Read(a, e) ==
    /\ live[a] /\ e \in mbox[a] /\ ~OffProject(a)
    /\ mbox' = [mbox EXCEPT ![a] = @ \ {e}]
    /\ seen' = [seen EXCEPT ![a] = @ \cup {e}]
    /\ UNCHANGED <<inbox, people, ring, pc, inflight, copies, gone, desktop, closes, crashes, childFails>>

\* The gate's: no doorbell and no read shows a ring to an agent that does not hold its project.
Quarantine(a, e) ==
    /\ live[a] /\ e \in mbox[a] /\ OffProject(a)
    /\ mbox' = [mbox EXCEPT ![a] = @ \ {e}]
    /\ copies' = [copies EXCEPT ![e][a] = @ - 1]
    /\ gone' = [gone EXCEPT ![e] = @ \cup {a}]
    /\ UNCHANGED <<inbox, people, ring, pc, inflight, seen, desktop, closes, crashes, childFails>>

Depart(a) ==
    /\ live[a]
    /\ live' = [live EXCEPT ![a] = FALSE]
    /\ holder' = IF holder = a THEN NoAgent ELSE holder
    /\ UNCHANGED <<inbox, epoch, owner, checked, robbed, ring, pc, mail, desktop, closes, crashes, childFails>>

Adopt(a) ==
    /\ ~live[a] /\ epoch[a] < MaxEpoch
    /\ live' = [live EXCEPT ![a] = TRUE]
    /\ epoch' = [epoch EXCEPT ![a] = @ + 1]
    /\ holder' = IF a \in OfProject /\ holder = NoAgent THEN a ELSE holder
    /\ UNCHANGED <<inbox, owner, checked, robbed, ring, pc, mail, desktop, closes, crashes, childFails>>

\* The next start of an agent that found the project held, or free by now.
Sit(a) ==
    /\ live[a] /\ a \in OfProject /\ holder = NoAgent
    /\ holder' = a
    /\ UNCHANGED <<inbox, live, epoch, owner, checked, robbed, ring, pc, mail, desktop, closes, crashes, childFails>>

\* a, which found no live owner, writes itself, or the project it holds.
BecomesOwner(a) ==
    /\ owner' = Owning(a)
    /\ robbed' = (robbed \/ OwnerLive)
    /\ UNCHANGED <<inbox, live, epoch, holder, ring, pc, mail, desktop, closes, crashes, childFails>>

Take(a) ==
    /\ TakeIsOneStep
    /\ epic = "open" /\ live[a] /\ ~OffProject(a) /\ owner # Owning(a) /\ ~OwnerLive
    /\ BecomesOwner(a)
    /\ UNCHANGED checked

TakeChecks(a) ==
    /\ ~TakeIsOneStep /\ a \notin checked
    /\ epic = "open" /\ live[a] /\ ~OffProject(a) /\ owner # Owning(a) /\ ~OwnerLive
    /\ checked' = checked \cup {a}
    /\ UNCHANGED <<inbox, live, epoch, owner, holder, robbed, ring, pc, mail, desktop, closes, crashes, childFails>>

TakeWrites(a) ==
    /\ a \in checked /\ live[a]
    /\ checked' = checked \ {a}
    /\ BecomesOwner(a)

TakeByForce(a) ==
    /\ epic = "open" /\ live[a] /\ ~OffProject(a) /\ owner # Owning(a) /\ OwnerLive
    /\ owner' = Owning(a)
    /\ UNCHANGED <<inbox, live, epoch, holder, checked, robbed, ring, pc, mail, desktop, closes, crashes, childFails>>

Close ==
    /\ epic # "closed"
    /\ epic' = IF epic = "open" THEN "closing" ELSE "closed"
    /\ closeHeld' = IF epic = "closing" THEN {e \in Entries : Heard(e)} ELSE closeHeld
    /\ UNCHANGED <<inbox, people, ring, pc, mail, desktop, crashes, childFails>>

\* The ringer (ringEntry, from a producer, a watcher's sweep, or the sweep
\* an arrival, a departure, or a close starts).
Suppress(e) ==
    /\ pc = Idle /\ e \in inbox /\ e \in OwnEntries /\ e \notin over
    /\ over' = over \cup {e}
    /\ UNCHANGED <<inbox, people, sent, chosenAt, pc, mail, desktop, closes, crashes, childFails>>

\* Positive proof finalises an attempt; anything else stays unresolved.
Reconcile(e) ==
    /\ pc = Idle /\ e \in inbox /\ e \in BellEntries
    /\ \E a \in Agents :
        /\ sent[e][a] = "attempted" /\ (Holds(a, e) \/ a \in gone[e])
        /\ sent' = [sent EXCEPT ![e][a] = "delivered"]
    /\ UNCHANGED <<inbox, people, chosenAt, over, pc, mail, desktop, closes, crashes, childFails>>

Unresolved(e, a) == sent[e][a] = "attempted" /\ ~Holds(a, e) /\ a \notin gone[e]
\* The record's account of who heard e: a target that read its copy, still
\* runs the lease it was rung under, or hears for the owner and is back beside
\* it. One whose copy the gate took has none.
ToldBy(e) == {a \in Agents : sent[e][a] = "delivered" /\
    (e \in seen[a] \/ (a \notin gone[e] /\ (RunsOn(e, a) \/ (live[a] /\ a = Hearer))))}
\* Sends a late copy may still complete at a live target.
MayLand(e) == {a \in Agents : Unresolved(e, a) /\ (RunsOn(e, a) \/ (live[a] /\ a = Hearer))}
Settled(e) == e \in over \/ ToldBy(e) # {} \/ \E a \in Agents : sent[e][a] = "attempted" /\ (Holds(a, e) \/ a \in gone[e])

Ring(e) ==
    /\ pc = Idle /\ e \in inbox /\ e \in BellEntries /\ epic = "open"
    /\ ~Settled(e) /\ MayLand(e) = {}
    /\ \E t \in Agents :
        /\ live[t]
        /\ \/ t = Hearer
           \/ ~OwnerOnly /\ ~OwnerLive
           \/ ~HolderOnly /\ owner = Project /\ t \in OfProject
        /\ pc' = [phase |-> "chosen", entry |-> e, target |-> t, owner |-> Hearer, ofProject |-> owner = Project]
        /\ chosenAt' = [chosenAt EXCEPT ![e][t] = epoch[t]]
    /\ UNCHANGED <<inbox, people, sent, over, mail, desktop, closes, crashes, childFails>>

Show(e) ==
    /\ pc = Idle /\ e \in inbox /\ e \in BellEntries /\ ~shownRec[e] /\ ShowsUnheard
    /\ ~Settled(e)
    /\ \/ epic = "open" /\ (~OwnerLive \/ MayLand(e) # {})
       \/ epic = "closed" /\ CloseShows /\ e \notin closeHeld
    /\ pc' = [phase |-> "showing", entry |-> e, target |-> NoAgent, owner |-> Hearer, ofProject |-> owner = Project]
    /\ UNCHANGED <<inbox, people, ring, mail, desktop, closes, crashes, childFails>>

NoticeTaken ==
    /\ pc.phase = "showing"
    /\ shown' = [shown EXCEPT ![pc.entry] = @ + 1]
    /\ pc' = [pc EXCEPT !.phase = "shown"]
    /\ UNCHANGED <<inbox, people, ring, mail, shownRec, noticeFails, closes, crashes, childFails>>

NoticeFails ==
    /\ pc.phase = "showing" /\ noticeFails < MaxNoticeFails
    /\ noticeFails' = noticeFails + 1
    /\ shownRec' = IF ShownOnlyIfTaken THEN shownRec ELSE [shownRec EXCEPT ![pc.entry] = TRUE]
    /\ pc' = Idle
    /\ UNCHANGED <<inbox, people, ring, mail, shown, closes, crashes, childFails>>

RecordShown ==
    /\ pc.phase = "shown"
    /\ shownRec' = [shownRec EXCEPT ![pc.entry] = TRUE]
    /\ pc' = Idle
    /\ UNCHANGED <<inbox, people, ring, mail, shown, noticeFails, closes, crashes, childFails>>

Retire(e) ==
    /\ pc = Idle /\ e \in inbox /\ e \in BellEntries /\ epic = "closed"
    /\ shownRec[e] /\ ~Settled(e)
    /\ over' = over \cup {e}
    /\ UNCHANGED <<inbox, people, sent, chosenAt, pc, mail, desktop, closes, crashes, childFails>>

Attempt ==
    /\ pc.phase = "chosen"
    /\ sent' = IF AttemptBeforePost THEN [sent EXCEPT ![pc.entry][pc.target] = "attempted"] ELSE sent
    /\ pc' = [pc EXCEPT !.phase = "attempted"]
    /\ gone' = [gone EXCEPT ![pc.entry] = @ \ {pc.target}]
    /\ UNCHANGED <<inbox, people, chosenAt, over, inflight, mbox, seen, copies, desktop, closes, crashes, childFails>>

Post ==
    /\ pc.phase = "attempted"
    /\ inflight' = inflight \cup {<<pc.entry, pc.target>>}
    /\ pc' = [pc EXCEPT !.phase = "posting"]
    /\ UNCHANGED <<inbox, people, ring, mbox, seen, copies, gone, desktop, closes, crashes, childFails>>

Deliver(e, a) ==
    /\ <<e, a>> \in inflight
    /\ inflight' = inflight \ {<<e, a>>}
    /\ mbox' = [mbox EXCEPT ![a] = @ \cup {e}]
    /\ copies' = [copies EXCEPT ![e][a] = @ + 1]
    /\ UNCHANGED <<inbox, people, ring, pc, seen, gone, desktop, closes, crashes, childFails>>

ChildFails(e, a) ==
    /\ <<e, a>> \in inflight /\ childFails < MaxChildFails
    /\ inflight' = inflight \ {<<e, a>>}
    /\ childFails' = childFails + 1
    /\ UNCHANGED <<inbox, people, ring, pc, mbox, seen, copies, gone, desktop, closes, crashes>>

\* AMQ.Post returns once its child is reaped (exec.Cmd.Run).
PostReturns ==
    /\ pc.phase = "posting"
    /\ <<pc.entry, pc.target>> \notin inflight
    /\ LET e == pc.entry t == pc.target IN
       IF Holds(t, e) \/ t \in gone[e]
         THEN /\ pc' = [pc EXCEPT !.phase = "posted"]
              /\ UNCHANGED sent
         ELSE \* A clean negative: the writer saw no copy at its target.
              /\ pc' = Idle
              /\ sent' = IF AttemptBeforePost THEN [sent EXCEPT ![e][t] = "clean"] ELSE sent
    /\ UNCHANGED <<inbox, people, chosenAt, over, mail, desktop, closes, crashes, childFails>>

RecordDelivered ==
    /\ pc.phase = "posted"
    /\ sent' = [sent EXCEPT ![pc.entry][pc.target] = "delivered"]
    /\ pc' = Idle
    /\ UNCHANGED <<inbox, people, chosenAt, over, mail, desktop, closes, crashes, childFails>>

Crash ==
    /\ pc # Idle /\ crashes < MaxCrashes
    /\ pc' = Idle
    /\ crashes' = crashes + 1
    /\ UNCHANGED <<inbox, people, ring, mail, desktop, closes, childFails>>

Ringer ==
    \/ \E e \in Entries : Suppress(e) \/ Reconcile(e) \/ Ring(e) \/ Show(e) \/ Retire(e)
    \/ Attempt \/ Post \/ PostReturns \/ RecordDelivered \/ NoticeTaken \/ RecordShown
    \/ \E e \in Entries, a \in Agents : Deliver(e, a)

Env ==
    \/ \E e \in Entries : Append(e)
    \/ \E a \in Agents, e \in Entries : Read(a, e) \/ Quarantine(a, e)
    \/ \E a \in Agents : Depart(a) \/ Adopt(a) \/ Sit(a)
    \/ \E a \in Agents : Take(a) \/ TakeChecks(a) \/ TakeWrites(a) \/ TakeByForce(a)
    \/ Close
    \/ Crash
    \/ NoticeFails
    \/ \E e \in Entries, a \in Agents : ChildFails(e, a)

Next == Ringer \/ Env

\* The ringer goes on for ever: a sweep retries what is owed, so each step
\* that stays possible, or keeps becoming possible, is taken.
Fairness ==
    /\ \A e \in Entries : SF_vars(Reconcile(e)) /\ SF_vars(Ring(e)) /\ SF_vars(Show(e))
    /\ WF_vars(Attempt) /\ WF_vars(Post) /\ WF_vars(PostReturns) /\ WF_vars(RecordDelivered)
    /\ WF_vars(NoticeTaken \/ NoticeFails) /\ WF_vars(RecordShown)
    /\ \A e \in Entries, a \in Agents : WF_vars(Deliver(e, a)) /\ WF_vars(Quarantine(a, e))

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
    \A e \in SilentEntries : shown[e] = 0 /\ \A a \in Agents : ~Holds(a, e) /\ <<e, a>> \notin inflight

\* A personal agent's own proposal rings nobody.
NoSelfEchoForPersonalProposal ==
    \A e \in OwnEntries : shown[e] = 0 /\ \A a \in Agents : ~Holds(a, e) /\ <<e, a>> \notin inflight

\* No two targets hold an entry's ring while both still run the lease they
\* were chosen at: a second target is chosen only once the first is gone.
NoSecondTargetWhileFirstLive ==
    \A e \in Entries : \A a, b \in Agents :
        (a # b /\ copies[e][a] > 0 /\ copies[e][b] > 0) =>
            ~(live[a] /\ epoch[a] = chosenAt[e][a] /\ live[b] /\ epoch[b] = chosenAt[e][b])

\* One copy per (entry, target) at most, those the gate took back aside.
AtMostOncePerTarget ==
    \A e \in Entries, a \in Agents : copies[e][a] <= 1

\* Nobody but the agent that hears for the Epic's owner, as the ringer read it
\* right before the post, is chosen, whoever the user spoke to last.
OnlyTheOwnerIsRung ==
    pc.phase = "chosen" => pc.target = pc.owner

\* For a project's Epic that is the holder of the project: no other agent of the
\* project is chosen.
OnlyTheHolderIsRung ==
    (pc.phase = "chosen" /\ pc.ofProject) => pc.target = pc.owner

\* The project is held by an agent that lives.
TheHolderLives == holder # NoAgent => live[holder]

\* Of agents that take one Epic, one gets it: nobody becomes the owner beside
\* a live one without --force.
OneTakerGetsIt == ~robbed

\* The record never says shown for an entry the desktop did not show.
RecordedMeansShown ==
    \A e \in Entries : shownRec[e] => shown[e] > 0

\* An entry is shown once; a crash between showing it and recording that may
\* show it again.
ShownOnceButForCrashes ==
    \A e \in Entries : shown[e] <= 1 + crashes

\* A send found attempted with no copy (its writer died; a late child may
\* still deliver) is never posted again while a live target may get it: the
\* ringer never chooses for the entry.
NoAutoResendWhenAmbiguous ==
    [][\A e \in Entries :
        (pc = Idle /\ \E a \in Agents : Unresolved(e, a) /\ RunsOn(e, a)) => ~(pc'.phase = "chosen" /\ pc'.entry = e)]_vars

---------------------------------------------------------------------------
\* Liveness: once the environment settles, an entry the bell rings for is
\* heard, or was shown on the user's desktop, whoever lives and whether its
\* Epic is open or closed. (A close under way decides it next.)
HeardOrShown ==
    <>[](\A e \in BellEntries :
            (e \in inbox /\ epic # "closing") => Heard(e) \/ shown[e] > 0 \/ e \in closeHeld)

\* And an open Epic's entry is heard while its owner lives, or its project has a
\* holder, unless a send of it is unresolved.
OwnerHears ==
    <>[](\A e \in BellEntries :
            (e \in inbox /\ epic = "open" /\ OwnerLive /\ MayLand(e) = {}) =>
                e \in seen[Hearer] \/ e \in mbox[Hearer] \/ Heard(e))

=============================================================================
