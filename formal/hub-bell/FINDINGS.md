# formal/hub-bell findings

## Current status

At sync commit `8dfa1835dd3deb73a2fc9dff172c5742416bb8bc` (see `.agents/skills/verify-hub-bell/SKILL.md`),
`./formal/hub-bell/check.sh` passes `HubBell.cfg` (187,920 distinct
states, depth 32) and `HubBellTwoEntries.cfg` (2,249,226 distinct
states), and the negative control `HubBellNoAttempt.cfg` violates
`NoSecondTargetWhileFirstLive` as designed.

## What writing the model settled

1. **A clean negative needs its writer.** Spec §3 lets a retry post
   again after a clean negative, and `NoAutoResendWhenAmbiguous` only
   bites if some resend is allowed. A record found attempted on entry
   cannot be told from an orphaned amq child that may still deliver, so it
   is never clean. Only the process that wrote the attempt and saw
   `AMQ.Post` return (exec.Cmd.Run reaps amq's child) with no id and no
   copy at the target can mark it clean (`RingSend.Clean`). The model's
   `PostReturns` needs the child gone from `inflight`; `Crash` leaves it
   there, so a late child can still deliver.
2. **A clean negative whose pinned lease ended chooses afresh** among the
   live candidates not yet rung: nothing was delivered, so the new choice
   is not a second target.
3. **The second-target rule is stated on the lease, not the handle.**
   `NoSecondTargetWhileFirstLive` compares each holder's epoch with the
   epoch it was chosen at, so a target that left and was adopted again
   under a new lease does not block a stranded re-ring.

## Mutation checks run when the model was written

- `Stranded` disabled: `HeardWhileAPersonalLives` is violated (a target
  leaves with the ring unread and no one else is told).
- `Start` allowed to choose for an attempted record with no copy:
  `NoAutoResendWhenAmbiguous` is violated.

## Tooling

TLC 2.19's default `MSBDiskFPSet` throws an `ArithmeticException` in
`AbstractChecker.reportSuccess` (its fingerprint-collision estimate)
on about half the runs, after every check has passed. `check.sh` runs
TLC with `OffHeapDiskFPSet`, as the repository's other formal checks do.

## Bounds

Two personal agents, at most two leases each (`MaxEpoch = 2`), one crash,
one amq child that delivers nothing (`MaxChildFails = 1`). One ringer at a
time models `LockNotify`. The sweep's cutoff and `settled_through`, the
bell's table, and the triage body are checked by Go tests, not here.
