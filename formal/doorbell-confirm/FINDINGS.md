# Formal & Fuzz Verification Findings (`fix/s3-doorbell-screen-watchdog`)

> **Since the detect boundary:** `internal/screen` is gone. Its
> box, trust and countdown logic lives in `internal/detect` (`evaluate.go`,
> the `profiles/*.toml`), judged through `detect.Evaluate`; `Inspect`,
> `Check`, `BoxHolds` and `TrustScreen` are one `Verdict` (`Box`,
> `OursInBox`, `Dialog`, `Override`, `Blocker`, `RuleID`), `HarnessProfile`
> is the profile's `Tuning`, and `inspectSurface` is `inspectBox`. The
> findings below cite the symbols as they were when each was fixed; their
> regression cases moved to `internal/detect/*_test.go` with the fixtures.
> `OursInBox` is now wrap-aware (S7): a respaced or re-broken doorbell is a
> user draft and is never erased.
>
> **Since the 06b596a sync:** `DoorbellConfirm.tla` models the wrap-aware split
> itself (`oursAmbiguous`): a doorbell that may still sit in the box but is not
> provably ours holds off every confirm fence, is never erased, and keeps its
> `Pending` (`KeepPending`, b94755e). It also models `core.Doorbell`'s refusal
> (`doorbell_too_wide`, 5f19d13; Finding 4).

Sync commit audited: `f431e7bf9eb7ffc067b0c5c254eeb621385ccf79` (prior baseline audited at `f7382c1505acc9a7f3ee5de73959371fe91d3a10`)

## Summary

- **Finding 1 (Claude permission/countdown & trust scrollback shadow + `AssessActivity` block)**: **Fixed** in `ec2d4ef` (`internal/screen/promptbox.go`, `inspect.go`, `trust.go`, `internal/core/activity.go`). All 4 `internal/screen` `Fuzz*` targets pass both `-race` seed corpus runs and bounded fuzz runs with zero weakened assertions.
- **Finding 3 (Stealth roles `narrator` / `personal` & unsupervised handles frozen-OSC starvation, plus alternating non-working deferral reset in `core.Stuck`)**: **Fixed** in `ec2d4ef` and `f431e7b` (`internal/app/watchdog.go`, `internal/app/inject.go`, `internal/core/watchdog.go`). Both `DoorbellConfirm.cfg` (`Roles = {"worker", "stealth"}`, 653,632 distinct states, 2,553,604 generated) and `DoorbellConfirmStealth.cfg` (`Roles = {"stealth"}`, 2,069 distinct states) pass all 6 safety invariants and both temporal liveness properties cleanly.
- **Finding 4 (`doorbell_too_wide` / `invalid_doorbell` leave an idle agent's mail unsurfaced)**: **Fixed** in `aa0ea94cc422fc5952d0d6f3a6c3d914b95c6cb1`. The injector still returns `Failed` and types nothing; `core.Stuck` counts such a refusal at once (`core.CannotRing`), so the lead's watchdog reports it as `undelivered` and an unsupervised agent's desktop alert is raised by the very `Inject` that failed. `DoorbellConfirmTooWide.cfg` (default suite) now checks both liveness properties with `DoorbellFitsModes = {FALSE}`, faults, and both crash kinds; it subsumes the old replay `DoorbellConfirmTooWideLiveness.cfg`, which is gone.
- **Finding 5 (an injector that dies alone leaves its cohort unsurfaced)**: **Open bug candidate**, hidden until the S3 review by a model that re-called the injector after every crash. amq holds a cohort terminal after a marker-less non-zero exit or an `--inject-timeout` kill, and the crash writes no inject history, so `core.Stuck` sees only what came before. The default suite keeps `CrashKinds = {"wake_restart"}` (the wake dies too and its restart re-announces); `DoorbellConfirmInjectorCrashLiveness.cfg` reproduces the gap (expected exit 13). corex's side is narrowed in `75a8f04040f75b92dafe4e47e58975ed4b895870` and `637dae9fe161c72ae84f706b1e5101446129dbcf`: its own budget now ends every `Inject` 1 s inside amq's `--inject-timeout`, so an overrun no longer comes from corex's split of the deadline.
- **Finding 6 (`program_status` -> `Rex.Write` race)**: **Open, external Rex boundary**. A turn that starts after the injector's last look and before Rex applies the write still gets the doorbell, on every harness.
- **Finding 2 (`CaptureVT` -> `SendKeys("ctrl+u")` erase race)**: **Structurally narrowed in-adapter** in `ec2d4ef` (`internal/app/inject.go`, sole `eraseIfOurs` guard with immediate pre-erase `CaptureVT` + `OursInBox` check and abort without `ctrl+u` if the box changed), with the **residual external Rex server RPC boundary documented explicitly** below and kept reproducible via `./formal/doorbell-confirm/check.sh --unfenced-erase` (`DoorbellConfirmUnfencedErase.cfg`).

---

## Finding 1: Active Claude Self-Denying Permission Countdown & Trust Dialogs Shadowed by Scrollback Empty Box

- **Severity**: High (safety — risk of auto-approving an unattended permission dialog with Enter)
- **Status**: **Fixed** (`ec2d4ef`)
- **Locations**:
  - `internal/screen/promptbox.go` (`ruledBox`, `hasActiveDialogBelow`, `Check`, `BoxHolds`)
  - `internal/screen/inspect.go` (`Inspect`)
  - `internal/screen/trust.go` (`TrustScreen`)
  - `internal/core/activity.go` (`AssessActivity`)

### Resolution

1. `ruledBox` (`internal/screen/promptbox.go:426-476`) checks all lines below the closing horizontal rule (`lines[end+1:]`) via `hasActiveDialogBelow`: if any interactive prompt/dialog/menu line (`interactive(t)`), dialog footer (`Esc to cancel`), or trust phrase appears below the closing rule, the ruled box is rejected as scrollback (`nil, false` -> `BoxMissing`).
2. `Inspect` (`internal/screen/inspect.go:47-71`) computes `SelfDenyingCountdown` before finalizing `s.Box` and `s.TrustPhrase`, ensuring `kind == "claude" && s.SelfDenyingCountdown` can never produce `BoxEmpty` (even on adversarial dim-styled inputs) and never suppresses `TrustPhrase` below a scrollback box. `Check`, `BoxHolds`, and `TrustScreen` delegate directly to `Inspect` as the single source of truth so all exported screen APIs agree by construction.
3. `AssessActivity` (`internal/core/activity.go:254-312`) checks `selfDenying` (`profile.HasSelfDenyingCountdown && ev.Surface.SelfDenyingCountdown`) outside `ext.State == StateBlocked` (both under `SignalSupervisor` at-rest and ahead of the turn-ledger/OSC fallback), returning `AwaitingUser{Kind: "permission", SelfDenying: true}` so `core.DecideWrite` returns `Deferred / agent_blocked` (`ok = false`) even when OSC 7501 is `StateAbsent`, `StateIdle`, or `StateDone` — while `blocked.go` continues ignoring `SelfDenying: true` so no spurious human alert fires.

### Verification

- `go test -race -v ./internal/screen -run '^Fuzz'` (including `FuzzInspectAndParsersNoPanic/seed#5` and `FuzzCountdownNeverBoxEmpty/seed#2,#3`) and bounded 3s fuzz runs across all 4 `Fuzz*` targets pass cleanly.
- Regression tests added in `internal/screen/inspect_test.go`, `internal/core/activity_test.go`, and `internal/app/inject_test.go` (`TestInjectBlocksClaudeCountdownShadowedByScrollbackBox`).

---

## Finding 2: `CaptureVT` -> `SendKeys("ctrl+u")` TOCTOU Window (`NeverEraseUserDraft`)

- **Severity**: Medium-High (safety — unsent user text typed during the RPC gap can be wiped by leftover/timeout cleanup)
- **Status**: **Narrowed in-adapter (`ec2d4ef`); residual external Rex server RPC boundary open**
- **Locations**:
  - `internal/app/inject.go:233-286` (`clearLeftover`, `eraseIfOurs`)
  - `internal/app/inject.go:349-375` (`confirm` timeout `inspectSurface` -> `DecideConfirm` -> `eraseIfOurs`)
  - External Rex API inspected via `rex api list` and `rex api describe`: `com.superlogical.terminal.format`, `com.superlogical.terminal.write`, `block.event`, `client.key`.

### What Was Fixed In-Adapter

1. Removed the unguarded `erase(ctx, rec)` helper and routed every `ctrl+u` send through the sole guarded primitive `eraseIfOurs(ctx, rec, expected)` (`internal/app/inject.go:261-286`), which rejects empty `expected`, runs a fresh `inspectSurface` (`CaptureVT` + `OursInBox`) immediately adjacent to `SendKeys("ctrl+u")` with zero intervening I/O, locks, or sleeps, and aborts without sending `ctrl+u` if the box no longer holds `expected`.
2. In `confirm` (`internal/app/inject.go:358-373`), if a user types a draft or the harness submits the doorbell between `confirm`'s timeout `inspectSurface` (`L350`) and `eraseIfOurs`'s pre-erase capture (`L265`), `eraseIfOurs` sends zero keystrokes and `confirm` re-classifies conservatively from the fresh `Surface` (with stale `EmptiedTwice` cleared, returning `Deferred / draft_in_box` or `Deferred / unconfirmed`).
3. Modeled explicitly in `DoorbellConfirm.tla` (`pre_erase_timeout`, `InjPreEraseTimeoutCapture`, `InjPreEraseTimeoutCaptureFail`, with `UserTypesDraft` always enabled in `pre_erase_timeout` even when `AllowUserEditDuringErase = FALSE`) and tested in `internal/app/inject_test.go` (`TestConfirmEraseAbortsWhenUserTypesBeforePreEraseCapture`).

### Unfixable External Rex Server RPC Boundary

Live inspection of the Rex server API (`rex api list` and `rex api describe`) confirms that Rex exposes `com.superlogical.terminal.format` (`CaptureVT`) and `block.event` (`SendKeys`) as separate stateless RPCs with **no** atomic compare-and-erase or screen-generation precondition (e.g., `SendKeysIfScreenUnchanged(block, expectedGeneration, keys)`). Therefore, a human keystroke arriving at the PTY in the residual sub-millisecond IPC gap **after** `eraseIfOurs`'s `CaptureVT` returns and **before** `SendKeys("ctrl+u")` lands on the Rex server cannot be fenced from inside `corex` alone.

- Default `./formal/doorbell-confirm/check.sh` verifies all in-adapter properties under `AllowUserEditDuringErase = FALSE` (quiescent user across only that residual external Rex IPC gap).
- `./formal/doorbell-confirm/check.sh --unfenced-erase` (`formal/doorbell-confirm/DoorbellConfirmUnfencedErase.cfg`, `AllowUserEditDuringErase = TRUE`) keeps this external Rex RPC gap explicitly reproducible (`NeverEraseUserDraft` violated, exit 12) until Rex provides a server-side screen-generation fence or atomic compare-and-erase RPC.

---

## Finding 3: Stealth Roles (`narrator` / `personal`) and Unsupervised Handles Starve Silently Under Frozen OSC Working (+ Alternating Deferral Reset in `core.Stuck`)

- **Severity**: Medium (liveness — permanent silent mail starvation under frozen OSC `working` or alternating non-working deferrals)
- **Status**: **Fixed** (`ec2d4ef`, `f431e7b`)
- **Locations**:
  - `internal/app/watchdog.go:53-62, 618-785` (`watchdog`, `checkUnsupervisedStuck`, `shouldEscalateFromInject`, `watchStuckDelivery`, `recordStuckDeliveryReport`, `clearStuckDeliveryEpisode`)
  - `internal/app/inject.go:40-45` (`Env.Inject` calling `checkUnsupervisedStuck` outside `LockInject`)
  - `internal/core/watchdog.go:39-75` (`core.Stuck`)

### Resolution

1. **Stealth and unsupervised escalation (`ec2d4ef`)**:
   - `Env.watchdog` (`internal/app/watchdog.go:53-62`) now runs `watchStuckDelivery` for `core.Stealth(r.Role)` agents (`narrator`, `personal`) instead of skipping them silently.
   - `Env.Inject` (`internal/app/inject.go:43`) runs `checkUnsupervisedStuck` after `RecordInject` (outside `LockInject`, with zero nested locks) for Stealth roles and any handle whose session has no live lead (`personal` Hub sessions, leadless Epics, standalone sessions).
   - `watchStuckDelivery` preserves Stealth invisibility (no worker/orchestrator mail, no `agent list` exposure, no pane detach/resize/move), honors `core.Stuck` so backed `TurnWorking` within `MaxQuiet` (`CodeAgentWorking`) never alarms, suppresses alerts during active Claude `SelfDenyingCountdown` dialogs, deduplicates once per report code per episode under leaf `LockHealth`, alerts the user's desktop + `watchdog.log`, and clears the episode once mail drains or delivers.
2. **Bonus liveness defect caught by TLC during sync (`f431e7b`)**:
   - While verifying the updated `DoorbellConfirm.tla` (`pre_erase_timeout`), TLC discovered a real 29-state lasso where alternating non-working deferrals (`not_submitted <-> unconfirmed` when `AgentSubmitDoorbell` landed late between `confirm` timeout capture and `eraseIfOurs`) repeatedly reset `lastRun(history)` inside `core.Stuck`, preventing `StuckFor` from ever firing.
   - Fixed `core.Stuck` (`internal/core/watchdog.go:49-75`) so an unbroken streak of non-working `Deferred` attempts spanning `>= StuckFor` returns `(ReportUndelivered, deferredSince, true)` while keeping `MayMove` strictly gated on `CodeBoxNotFound` itself holding for `StuckFor`.

### Verification

- `./formal/doorbell-confirm/check.sh` passes `DoorbellConfirm.cfg` (`Roles = {"worker", "stealth"}`, 653,632 distinct states), `DoorbellConfirmStealth.cfg` (`Roles = {"stealth"}`, 2,069 distinct states), and `DoorbellConfirmChart.cfg` (201 distinct states) with exit 0.
- Regression tests added in `internal/core/watchdog_states_test.go`, `internal/app/watchdog_states_test.go` (`TestWatchdogEscalatesStuckStealthNarratorWithoutBreakingStealth`), and `internal/app/inject_test.go` (`TestInjectEscalatesStuckStealthPersonalAndUnsupervisedHandles`, including Case A, Case B, backed `TurnWorking` non-spam, unsupervised handle, and concurrent `Inject` + `watchdog` `-race` dedup).

---

## Finding 4: A Doorbell No Form of Which Fits Leaves an Idle Agent's Mail Unsurfaced

- **Severity**: Low-Medium (liveness — silent starvation for an idle agent on an install whose drain command is over 41 bytes and not on `PATH`, or holds a non-printable byte)
- **Status**: **Fixed** in `aa0ea94cc422fc5952d0d6f3a6c3d914b95c6cb1` (introduced by `5f19d13`, "Name each mail's principal and keep every doorbell on one row"; `invalid_doorbell` by `84dd6e5`). est9 decided on 2026-12-21 that the watchdog surfaces it and the injector keeps returning `Failed` (no retry loop). The counterexample and evidence below are as found, at `d599c499da2d1191f8e74e8bfcf771fff3e8d33a`.
- **Locations**:
  - `internal/app/inject.go:203-211` (`core.Doorbell` error -> `Failed/doorbell_too_wide` or `Failed/invalid_doorbell`, nothing typed)
  - `internal/core/mail_sentence.go:174-184` (`Doorbell`), `internal/core/watchdog.go:63` (`Stuck` counts only `Deferred` attempts)
  - `docs/design.md:1530-1534` ("neither types anything, and the mail stays unread for the hooks, the fallback") against `docs/design.md:1491-1492` ("amq does not retry a failed cohort until new mail arrives, and an idle agent fires no hook, so failing would strand the mail")

### Counterexample, in the code's steps

1. The agent sits at its prompt with an empty box and a settled turn (`TurnIdle`, `internal/core/activity.go:220-231` -> `AtPrompt`); wake-eligible mail is unread.
2. `amq wake` calls `Inject`: no `Pending` (`inject.go:319-326`), `assessActivity(FullScreen)` + `DecideWrite` allow a write (`inject.go:157-167`), `admitMailWithHeld` admits the mail (`inject.go:175-201`).
3. `core.Doorbell` finds no form within `DoorbellMax` (`mail_sentence.go:174-184`): `Failed/doorbell_too_wide`, nothing typed (`inject.go:205-208`), logged by `recordInject` (`inject.go:56-72`).
4. amq does not retry a failed cohort until new mail arrives (`docs/design.md:1491`). `core.Stuck` returns not stuck while the last attempt is not `Deferred` (`internal/core/watchdog.go:63`), so neither `stepPeer`'s `observe` (`internal/app/watchdog.go:101, 170-171`) nor `watchStuckDelivery` (`internal/app/watchdog.go:713-716`) reports it, and the idle agent fires no hook. No other reader alerts on it: `undelivered.go` speaks only of departed recipients, and `observe.go` only lists the doorbell history for someone who looks.

**Harm:** mail to an idle agent on such an install sits unread with nobody, agent, lead, or user, ever told.

### Evidence

- `./formal/doorbell-confirm/check.sh formal/doorbell-confirm/DoorbellConfirmTooWideLiveness.cfg` exits 13 (`Temporal properties were violated`; 9,156 distinct states, 23,076 generated, `MaxFaults = 0`). The counterexample is terminal, not a retry loop:
  1. `Init`: `agy` worker, frozen OSC, empty box, `TurnWorking`, `unread`.
  2. `HookOpenTurn`, then `HookStopSettled`: the turn settles to `TurnIdle` (step 1 above).
  3. `InjAssessReady`: `AtPrompt` and an empty box, so `DecideWrite` allows a write (step 2).
  4. `InjAdmitNonEmpty`: `Failed/doorbell_too_wide`, nothing typed, no `Pending` (step 3).
  5. `Stuttering` (`AmqTerminalStutter`): `lastOutcome = "failed"`, `unread = TRUE`, `wdReported = FALSE` for ever (step 4).
- The model never re-calls the injector for a cohort amq holds terminal (`amqTerminal`; `AmqCallsInjector` guards both entries, `InjClearLeftoverCapture` and `InjAssessReady`), as amq does not (`docs/design.md:158, 1491`). Before the review of S3, the model let `InjAssessReady` re-enter a failed cohort and weak fairness forced it to, so the earlier lasso (`InjAssessReady` -> `InjAdmitNonEmpty` -> back) was a retry amq never makes. Only this path records `failed` (`InjAdmitNonEmpty` with `~doorbellFits`), so the default configs, where the doorbell fits, keep the same state space with the guard (988,418 / 3,189 / 291 distinct states, as before; a scratch invariant `lastOutcome /= "failed"` holds on `DoorbellConfirmStealth.cfg` and `DoorbellConfirmChart.cfg`). The same review found that a crashed injector re-entered the same way; that is Finding 5.
- `core.Stuck` on 24 hours of `Failed/doorbell_too_wide` attempts with one unread message returns `ok = false` (a scratch test against the real `core.Stuck`, not committed).
- The default suite keeps every safety invariant on this path (`DoorbellConfirmTooWide.cfg`, including `NoDoorbellTypedWhenNoneFits`).

### Resolution (`aa0ea94cc422fc5952d0d6f3a6c3d914b95c6cb1`)

- **Product fix**:
  - `internal/core/watchdog.go`: `CannotRing(o)` is `Failed` with `CodeDoorbellTooWide` or `CodeInvalidDoorbell`, the refusals every later attempt for the same mail would repeat. `Stuck` reports such a last attempt at once, its code the reason, with no `StuckFor` to wait out: no later attempt would come to count it. Mail whose oldest unread message arrived after the refusal is not stuck, since that mail re-armed amq, which rings again. The agent's other `Failed` codes (`block_gone`, `agent_gone`, `agent_left_pane`, `holder_gone`, `no_lease`) stay collection's and are never stuck.
  - `internal/app/watchdog.go`: `checkUnsupervisedStuck` no longer skips a `Failed` outcome that `CannotRing`, so the `Inject` that failed escalates through `watchStuckDelivery` (desktop alert, deduplicated per episode). `stepPeer` reports it to the lead as `undelivered`, naming the code and that amq rings again only on new mail. The observe log and the desktop detail say `failed` rather than `deferred` for it.
  - `inject.go` still returns `Failed/doorbell_too_wide` or `Failed/invalid_doorbell` with nothing typed. `recordInject` reports whether the inject history holds the attempt, and the unsupervised check counts an attempt it could not log while the lease it rang still holds the handle (`340c6fa`, review S2-1 and S2-3).
- **Assumed** (review S2-2): the surfacing reads the inject history, which `recordInject` writes under the handle's ledger lock with a 1 s wait. Every `LockLedger` holder (`announceMailWithMeta`, `writeOccupied`, `markAnnounced`, `noteWindow`, `clearWindowNotes`, `forgetIdentity`, the title and task asks) does bounded local file I/O only, with no Rex or subprocess call, so the wait does not time out in operation. A holder stalled past it (a stopped process, a stalled disk) can still leave a supervised peer's refusal unlogged and unseen by its lead; that fault is outside this fix and the model.
- **Go regression tests**, each failing at `d599c49`: `TestATerminalDoorbellFailureIsStuckAtOnce` (`internal/core/watchdog_states_test.go`: both codes stuck at once, not before the oldest unread arrival, not with no mail, and never for the agent-gone codes), `TestAnUnsupervisedDoorbellThatCannotRingIsToldAtOnce` (one `Inject`, no clock advance, one desktop alert; a second refusal for the same mail alerts no more), and `TestTheWatchdogReportsADoorbellThatCannotRing` (one `undelivered` report on the lead's first look, nothing typed or moved, none repeated). `TestCannotRingIsTheDoorbellsOwnFailure` pins the predicate.
- **Formal model**: `IsStuck` also holds for `lastOutcome = "failed"` with `doorbell_too_wide` (the model's one cohort is unread before the refusal, so the arrival bound always admits it). `DoorbellConfirmTooWide.cfg` checks `NoSilentStarvationUnderFrozenOSC` and `NoPermanentSilentStarvation` and passes (56,490 distinct states, `MaxFaults = 2`, both crash kinds). The same config run against the model at `d599c49` violates `NoPermanentSilentStarvation` (TLC exit 13), so the check is not vacuous.

---

## Finding 5: An Injector That Dies Alone Leaves Its Cohort Unsurfaced

- **Severity**: Low (liveness; needs an injector panic, kill, or an `--inject-timeout` overrun on a cohort whose recorded history gives `core.Stuck` nothing to count)
- **Status**: **Open bug candidate**. It was there before the 06b596a sync: corex adopted `--retry-until injected` in `ad30ef5` ("manage amq wake and mailboxes"), and amq made failed and uncertain outcomes terminal in `7d7490b7` (#704, "inject-via provider acceptance protocol"). The model hid it, because `InjCrash` always let the next attempt in. The project decides whether a crash should leave a trace the watchdog reads or the gap is accepted.
- **Locations**:
  - `cmd/corex/main.go:57-66` (`protect`: a panic exits 1 with a crash dump and no `AMQ_INJECT_PROGRESS` line); `cmd/corex/callbacks.go:150-195` (`runInject` reports progress only when `Inject` returns)
  - amq `internal/cli/wake.go` at `fb7bd900`: `classifyInjectViaResult` (a non-zero exit with no marker is a plain error), `injectVia` (a timeout is an error), `classifyWakeInjectorOutcome` (a plain error is `failed`), `isTerminalInjectorOutcome` and the `terminalInjectorCohort` record (failed and uncertain hold the unchanged cohort). `amq wake --help` (0.287.0): "failed and uncertain outcomes are terminal for that unchanged cohort ... a new inbox change re-arms delivery".
  - `internal/core/watchdog.go:58-83` (`Stuck` reads only the recorded history; a last run of `agent_working` or none is never stuck)

### Counterexample, in the code's steps

1. The agent works a turn; an attempt for the unread cohort defers `Deferred/agent_working` (`internal/core/inject.go:117-157`, backed by the turn ledger) and is recorded.
2. The turn settles to `TurnIdle` (`internal/app/hook.go:117-145`).
3. amq's ladder calls `Inject` again: `DecideWrite` allows a write, the mail is admitted, `SetPending` succeeds (`internal/app/inject.go:157-216`).
4. The injector dies before it reports: a panic (`protect` exits 1 without a progress line), a kill, or amq's 10 s `--inject-timeout`. amq classifies it `failed` and holds the cohort terminal. Nothing is appended to `inject/<handle>.jsonl`.
5. `core.Stuck`'s last run is still `agent_working`, so neither `observe` nor `watchStuckDelivery` reports, and the idle agent fires no hook. The mail waits until new mail re-arms amq.

**Harm:** mail to an idle agent whose injector died alone sits unread with nobody told until some other mail arrives.

### Evidence

- `./formal/doorbell-confirm/check.sh formal/doorbell-confirm/DoorbellConfirmInjectorCrashLiveness.cfg` exits 13 (`Temporal properties were violated`, found after about 60,000 distinct states; the count varies with when TLC checks liveness). The trace is `InjAssessReady` (`Deferred/agent_working`), `HookOpenTurn`, `HookStopSettled`, `ClockAdvanceStuckFor`, `InjAssessReady`, `InjAdmitNonEmpty`, `InjSetPending`, `InjCrash` (`amqTerminal = TRUE`, `lastCode = "agent_working"`, `unread`, `~wdReported`), then `Stuttering` (`AmqTerminalStutter`).
- The default configs model a crash as `"wake_restart"`: the amq wake dies with the injector and is restarted, and a new wake holds no terminal cohort (amq keeps `terminalInjectorCohort` in memory) and re-announces. The safety invariants and action properties hold under both crash kinds: a scratch run of `DoorbellConfirm.cfg` with `CrashKinds = {"wake_restart", "injector_only"}` and no liveness properties passes (1,030,366 distinct states). An injector-only crash only removes retries, so it reaches no state a restart cannot.
- Unverified: whether a wake restart in the field always follows a crash that takes the wake down.

### corex side: the injector's deadline (`75a8f04040f75b92dafe4e47e58975ed4b895870`, step deadlines `637dae9fe161c72ae84f706b1e5101446129dbcf`)

Finding 5 stays open: a panic or a kill still leaves no trace `core.Stuck` reads, and amq's handling of a terminal crash is amq's (out of scope here). What corex owns is not overrunning amq's `--inject-timeout` itself.

- **amq's contract** (read at amq `fb7bd900`, `internal/cli/wake.go`, `injectVia`): amq runs the injector under `context.WithTimeout(--inject-timeout)` with a `WaitDelay` of at most 100 ms, and a run still going then is `inject-via timed out`, a plain error that `classifyWakeInjectorOutcome` makes `failed`, terminal for the cohort, whatever progress line was already printed. So the process must have printed and exited, not only printed, before 10 s.
- **Before** (`d599c499da2d1191f8e74e8bfcf771fff3e8d33a`): `runInject` gave observation a 5 s context (`cmd/corex/callbacks.go:184-188`); confirming after the write took `app.ConfirmBudget` (4 s) on a context of its own; logging took up to `recordInjectFor` (1 s), also detached. Worst case 5 + 4 + 1 = 10 s inside `Inject`, before process start-up and the progress line: no headroom. Measured with the production budgets (`TestTheSlowestInjectReportsWithinItsBudget`'s Rex, with that split restored in a scratch edit): `Inject` took 9.86 s.
- **Now**: `amq.InjectTimeout` (10 s) is the one constant `WakeArgs` passes. `app.InjectBudget` is `amq.InjectTimeout` minus 1 s of headroom (process start, environment, progress line, exit), and `runInject` takes that deadline when the process starts. Within it each step of `Inject` has a deadline counted back from the end (`injectDeadlines`): the unsupervised stuck check by the end, logging the attempt 1 s before it (the ledger lock waited for no longer), confirming and cleaning up (`ConfirmBudget`, 4 s) before that, and observing and writing in what is left (2 s). A step that runs slow gives up its own share and pushes nothing later; an observation that runs out defers, and amq rings again. A Rex call outlives its context by at most `rex.CancelGrace` (0.5 s, down from a 2 s `WaitDelay`: the wait for output a wrapper's child still holds), and each step that ends in a Rex call keeps that grace inside its share. The watchdog's handoff of a ready pane takes the budget of its own, as `recover` does, rather than what is left of the watcher's tick. Raising `--inject-timeout` instead was rejected: the waker's saved target does not include it, so live wakers would keep the old value until they restart.
- **Evidence**: `TestTheSlowestInjectReportsWithinItsBudget` (`internal/app/inject_deadline_test.go`) runs the production budgets against a Rex whose calls before the write answer as late as their context allows, and whose calls after it are real `rex.Client` calls through a wrapper whose child holds rex's output open, so each ends only at its context's end plus the grace; the ledger lock is held elsewhere so logging waits its whole bound. The doorbell is written, and `Inject` returns `deferred/rex_error` in 8.0 s, within its 9 s budget. The same test against the first version of this change (`74ff4224`, each step's budget counted from its own start and the 2 s `WaitDelay`) takes 9.86 s and fails (review S3-1). `TestInjectBudgetFitsAmqsInjectTimeout` checks that `WakeArgs` passes `amq.InjectTimeout`, that the budget leaves at least 1 s of it, that observation keeps at least 2 s and confirming its `ConfirmBudget` after a write that took its grace, and that the step deadlines are ordered and end by the budget's end. `TestAReadyHandOffLateInATickStillRings` rings a ready pane with 1 s of the tick left; with the tick's context passed through it writes nothing (review S3-2).

---

## Finding 6: `program_status` -> `Rex.Write` TOCTOU Window (`NeverRingIntoATurn`)

- **Severity**: Low (the doorbell and its Enter reach a turn that has just begun)
- **Status**: **Open; external Rex server RPC boundary.** Older than the background-work rule: at `e398ec0` a Claude Code pane whose status is `done` takes the doorbell the same way.
- **Location**: `internal/app/inject.go` (`inject`): the write-boundary `assessActivity(NoScreen)`, then `Rex.Write`, two Rex calls.

### Counterexample, in the code's steps

1. The agent is at its prompt with an idle ledger (`done`, or `working` with `1 shell still running`). The first look, admission, and `SetPending` pass.
2. The last look reads the same status and lets the doorbell through (`InjWriteBoundaryReady`).
3. The user, or a background command that ended, starts a turn. Its status is a bare `working`; its first hook has not written the ledger.
4. `Rex.Write` types the doorbell into that turn (`InjWriteDoorbell`).

### What corex Holds

- The last look sits right before the write, with only local work between them.
- When that look fails or finds no status, Claude Code gets nothing typed (`InjWriteBoundaryReadFail`, `TestADoorbellWaitsWhenItsLastLookReadsNoStatus`): until its first hook runs, only the status shows a Claude turn.
- `NeverClearedToRingIntoATurn` checks both in the default suite.

### What Is Missing

A Rex write that applies only if the block's `program_status` is unchanged (its root record's `updated_at` still the one the caller read). One more look only narrows the window. `./formal/doorbell-confirm/check.sh --unfenced-write` keeps the counterexample reproducible (exit 13).

## Timing

The frozen-OSC starvation property
(`[]((unread /\ oscMode = "frozen_working") => <>Resolved)`) runs in
`DoorbellConfirmFrozenOSC.cfg`, which is the in-adapter configuration with
`OSCModes = {"frozen_working"}` (the only mode the property talks about):
187,646 distinct states, 15.0s in the suite (12.4s in an earlier isolated
run). The full-product configurations keep the invariants and the other
temporal properties; `NoPermanentSilentStarvation` (`[](unread => <>Resolved)`)
is checked at the full product and implies the frozen-OSC property pointwise
(narrower antecedent, same consequent). TLC's liveness check for the frozen-OSC
property over the full OSC-mode product costs 28s by itself, and 45-55s for
`NoPermanentSilentStarvation` over the same 1.2M states. The suite (six
configurations) runs in 40s, down from 50s.
