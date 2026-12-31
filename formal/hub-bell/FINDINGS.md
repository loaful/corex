# formal/hub-bell findings

## Current status

`./formal/hub-bell/check.sh` passes four configurations and seven negative
controls (about three minutes; the sync commit is in
`.agents/skills/verify-hub-bell/SKILL.md`):

| Configuration | Distinct states | Result |
| --- | --- | --- |
| `HubBell.cfg` | 521,728 | no error |
| `HubBellQuiet.cfg` | 105,360 | no error |
| `HubBellTwoEntries.cfg` | 373,304 | no error |
| `HubBellProject.cfg` | 424,346 | no error |
| `HubBellNoAttempt.cfg` | | violates `NoSecondTargetWhileFirstLive` as designed |
| `HubBellNoNotice.cfg` | | violates `HeardOrShown` as designed |
| `HubBellLastSpoken.cfg` | | violates `OnlyTheOwnerIsRung` as designed |
| `HubBellClosedSilent.cfg` | | violates `HeardOrShown` as designed |
| `HubBellMarkFailed.cfg` | | violates `RecordedMeansShown` as designed |
| `HubBellTwoTakers.cfg` | | violates `OneTakerGetsIt` as designed |
| `HubBellWrongHolder.cfg` | | violates `OnlyTheHolderIsRung` as designed |

## What writing the model settled

1. **A clean negative needs its writer.** A record found attempted on entry
   cannot be told from an orphaned amq child that may still deliver, so it
   is never clean. Only the process that wrote the attempt and saw
   `AMQ.Post` return (exec.Cmd.Run reaps amq's child) with no id and no
   copy at the target can mark it clean (`RingSend.Clean`). The model's
   `PostReturns` needs the child gone from `inflight`; `Crash` leaves it
   there, so a late child can still deliver.
2. **A clean negative asks for the owner afresh**: nothing was delivered, so
   the new choice is not a second target.
3. **The second-target rule is stated on the lease, not the handle.**
   `NoSecondTargetWhileFirstLive` compares each holder's epoch with the
   epoch it was chosen at, so a target that left and was adopted again
   under a new lease does not block the next owner's ring.
4. **An unresolved send holds back a new owner too.** The first draft of the
   owner rule would ring the new owner beside an attempted send to the last
   one, which still ran, against `NoSecondTargetWhileFirstLive`; writing
   `Ring`'s guard showed it. The entry is shown on the desktop instead.
5. **Every send is judged, not only the last.** An owner whose own post is
   unresolved leaves, another agent takes the Epic and its post comes to
   nothing, and the first comes back as the owner. Looking at the last send
   alone (clean) while skipping agents already rung left the entry neither
   rung nor shown (`HeardOrShown`). `carryRing` now reads the state of each
   send; `TestAnEarlierUnresolvedSendToTheOwnerIsShown` holds it in Go.

6. **Taking an Epic is one step.** With the check for a live owner and the
   write apart, two agents both find none and the second displaces the first
   (`OneTakerGetsIt`). `takeLocked` holds `LockEpicLifecycle` over both;
   `TestTwoAgentsTakeOneEpicAndOneGetsIt` races them in Go.
7. **A project is a value of the owner, not a second route.** With `owner = Project`
   and `Hearer` read right before the post, every rule above holds unchanged
   for a project's Epic, and a change of holder writes nothing about the Epic.
8. **A ring taken back is not a ring heard.** An agent that does not hold its project may still
   run the lease it was rung under as the holder. The gate takes the copy from
   it, and unless the record of that send stops counting as told
   (`quarantinedFrom`), the entry rings nobody when the same agent holds the
   project again. `TestTheHolderHearsItsProjectsEpics` holds it in Go.

## Tooling

TLC 2.19's default `MSBDiskFPSet` throws an `ArithmeticException` in
`AbstractChecker.reportSuccess` (its fingerprint-collision estimate)
on about half the runs, after every check has passed. `check.sh` runs
TLC with `OffHeapDiskFPSet`, as the repository's other formal checks do.

## Bounds

Two personal agents, one Epic, one project (both agents of it in
`HubBellProject.cfg`, neither elsewhere), at most two leases each (`MaxEpoch = 2`), one
crash, one amq child that delivers nothing, one notice the desktop does not
take. `HubBellQuiet.cfg` and `HubBellTwoEntries.cfg` take smaller bounds and
no liveness, which `HubBell.cfg` covers. One ringer at a time models
`LockNotify`. The sweep's cutoff, `settled_through`, and `waiting.json`, the
bell's table, and the triage body are checked by Go tests, not here.

## Timing

TLC's liveness check is single-threaded: it costs a fixed tableau over the
fairness assumptions plus a pass per state, so a configuration that carries a
temporal property pays for its whole state space. `HubBell.cfg` (521,728
distinct states) and `HubBellProject.cfg` (424,346) carried three temporal
properties each and took 48s together.

Those two configurations now list the invariants and the action property
`NoAutoResendWhenAmbiguous` only, and the temporal properties (`HeardOrShown`,
`OwnerHears`) run in four configurations that keep the retry epoch
(`MaxEpoch = 2`) with one failure kind at a time:

| Configuration | Distinct | Seconds |
| --- | ---: | ---: |
| `HubBell` (invariants + action property) | 521,728 | 5.8 |
| `HubBellProject` (invariants + action property) | 424,346 | 5.4 |
| `HubBellLivenessCrash` (crash, retry epoch) | 100,076 | 13.1 |
| `HubBellProjectLivenessCrash` (crash, retry epoch) | 89,726 | 12.5 |
| `HubBellLivenessNotice` (failed post and notice) | 9,132 | 2.6 |
| `HubBellProjectLivenessNotice` (failed post and notice) | 5,596 | 2.1 |
| `HubBellTwoEntries` | 373,304 | 8.5 |

The full product of the failure axes is checked for the invariants and the
action property; the temporal properties are checked with each failure kind
and with the retry epoch. All four positive configurations and all seven
negative controls stay in the suite; the controls still fail their named
properties. Suite wall: 48s -> 13.6s on a 15-core M5 Pro.
