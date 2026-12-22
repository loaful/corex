---
name: verify-doorbell-confirm
description: >
  Formally verify corex's Doorbell Inject, Hook Turn Ledger, and Watchdog Confirmation
  protocol (TLA+ safety and liveness under fairness) plus internal/detect evaluator fuzz invariants.
  Use before or after changing doorbell injection or rendering, confirmation polling, pending-doorbell
  cleanup, turn-ledger updates/CAS healing (including the Claude Stop gate), activity assessment,
  watchdog stuck detection, or VT screen prompt-box/countdown/trust/hint-ink parsing.
---

# Verify Doorbell Inject, Turn Ledger, Watchdog Confirmation, and Screen Parsing

This project-local verification skill pairs two complementary checks:

1. **TLA+ model checking (`formal/doorbell-confirm/`)** checks every reachable interleaving of the
   Doorbell Inject, Hook Turn Ledger, `PaneTitle` CAS heal, concurrent mailbox drain, `eraseIfOurs`
   pre-erase check, ambiguous-wrap `KeepPending` cleanup, doorbell-too-wide refusal, and
   Watchdog/Inject stuck-delivery escalation protocol at Go's real RPC and role boundaries,
   verifying both safety invariants and temporal liveness under fairness.
2. **Go native fuzzing (`internal/detect/fuzz_test.go`)** runs directly against the real Go VT
   decoder and evaluator to catch panics, cross-parser contradictions, user-draft misclassifications, and
   active permission-countdown misclassifications. One unit test in `internal/core` witnesses the
   countdown's `AssessActivity` half (property 9).

## Coverage & Sync Metadata

- **Sync commit**: `981aa86ade6b08cfd2eaa73d1226523fc510db48`
- **Model files**:
  - `formal/doorbell-confirm/DoorbellConfirm.tla`
  - `formal/doorbell-confirm/DoorbellConfirm.cfg` (full in-adapter verification across `Roles = {"worker", "stealth"}`, `Profiles = {"agy", "claude"}`, `OSCModes = {"normal", "frozen_working", "absent"}`, `AllowPaneTitle = TRUE`, `AllowDrain = TRUE`, `AllowUserEditDuringErase = FALSE`, `DoorbellFitsModes = {TRUE}`, `AmbiguousWraps = {FALSE, TRUE}`)
  - `formal/doorbell-confirm/DoorbellConfirmCodex.cfg` (`codex` and `pi`: OSC `working` is a turn when the last look succeeds, the ledger alone decides when it fails)
  - `formal/doorbell-confirm/DoorbellConfirmStealth.cfg` (dedicated Stealth/unsupervised-role `personal`/`consultant` frozen-OSC verification)
  - `formal/doorbell-confirm/DoorbellConfirmChart.cfg` (compact frozen-OSC `agy` slice under the 500-state chart budget, ambiguous wraps included)
  - `formal/doorbell-confirm/DoorbellConfirmTooWide.cfg` (an install whose drain command fits no doorbell form, `DoorbellFitsModes = {FALSE}`: property 11 and both liveness properties, since Finding 4's fix)
  - `formal/doorbell-confirm/DoorbellConfirmInjectorCrashLiveness.cfg` (crashes take down the injector alone, `CrashKinds = {"injector_only"}`: expected to fail `NoPermanentSilentStarvation`, exit 13, until Finding 5 is fixed)
  - `formal/doorbell-confirm/DoorbellConfirmUnfencedErase.cfg` (explicit external Rex-server RPC gap config with `AllowUserEditDuringErase = TRUE`; intentionally exposes the residual `CaptureVT -> SendKeys("ctrl+u")` IPC boundary)
  - `formal/doorbell-confirm/DoorbellConfirmUnfencedWrite.cfg` (the same kind of gap at the write: a turn that starts between the last `program_status` look and `Rex.Write`; intentionally fails `NeverRingIntoATurn`)
  - `formal/doorbell-confirm/DoorbellConfirm.view.mjs` (plain-English view labels for statechart rendering)
  - `formal/doorbell-confirm/check.sh` (reproducible TLC runner)
  - `formal/doorbell-confirm/FINDINGS.md` (resolved defects, the documented external Rex RPC boundary, and the doorbell-too-wide design boundary)
- **Code-level fuzz suite**:
  - `internal/detect/fuzz_test.go`
  - `internal/core/activity_test.go` (`TestAssessActivity`, the countdown half of property 9)
- **Covered production files and functions**:
  - `internal/core/inject.go`: `DecideWrite`, `decideWriteBox`, `Confirmation.Confirmed`, `DecideConfirm` (`ClearOurText`, `KeepPending`)
  - `internal/core/mail_sentence.go`: `Doorbell`, `MailSentence` (`doorbell_too_wide`, `invalid_doorbell`)
  - `internal/app/inject.go`: `Inject` (`InjectBudget`, `injectDeadlines`), `recordInject`, `injectLeased`, `inject`, `clearLeftover`, `eraseIfOurs`, `confirm`
  - `internal/app/gateway.go`: `admitMailWithHeld` (the admission `InjAdmit*` reads)
  - `internal/store/turn.go`: `TurnRecord`, `UpdateTurn`, `Turn`, `PutTurn`, `ClearTurn`
  - `internal/store/store.go`: `Pending`, `SetPending`, `ClearPending`, `RecordInject`, `InjectHistory`, `Episode`, `PutEpisode`
  - `internal/amq/lifecycle.go`: `OldestArrival` (the `arrived` bound and unread count `core.Stuck` is fed), `WakeArgs` (`--retry-until injected`, `--inject-timeout` = `InjectTimeout`, 10 s)
  - `internal/rex/rex.go`: `CancelGrace` (how long a Rex call outlives its context, inside `Inject`'s step deadlines)
  - `cmd/corex/callbacks.go`: `runInject` (the progress line and exit code amq reads, within `app.InjectBudget` of the process's start); `cmd/corex/main.go`: `protect` (a panic exits 1 with no progress line)
  - External, not in this repository: amq `wake`'s injector protocol (`amq wake --help`: deferred retries, failed and uncertain are terminal for an unchanged cohort). Re-read it when the amq the install pins changes.
  - `internal/core/watchdog.go`: `Stuck`, `CannotRing`, `MayMove`, `Delivered`, `Episode`; `internal/core/project.go`: `lastRun`
  - `internal/app/watchdog.go`: `watchdog`, `watchdogWithTracker`, `watchPeer`, `stepPeer`, `observe`, `report`, `lastProgress`, `checkUnsupervisedStuck`, `shouldEscalateFromInject`, `watchStuckDelivery`, `recordStuckDeliveryReport`, `clearStuckDeliveryEpisode`
  - `internal/core/role.go`: `RoleCaps`, `Stealth`
  - `internal/core/activity.go`: `AssessActivity` (fed `detect.Verdict` and `detect.Tuning`)
  - `internal/app/activity.go`: `assessActivity`, `statusWorking`, `readTurn`, `inspectBox`
  - `internal/app/hook.go`: `Hook`, `announce`, `recordTurn`, `recordTurnIdleAt`, `wakeEligible`, `intersectUnread`
  - `internal/app/stopgate.go`: `finishClaudeStop`, `stampHandBack`, `flushPendingThrash` (turn-ledger writers)
  - `internal/app/title.go`: `PaneTitle`, `healTurnIdle`, `healTurnIdleCAS`; `internal/app/agent.go`: `runsAs`
  - `internal/detect/evaluate.go`, `internal/detect/decode.go`, `internal/detect/profile.go`, `internal/detect/profiles/*.toml`: `Evaluate`, `PlainText`, `inputBox`, `ruledBox`, `dialogBelow`, `textRows`, `boxInk` (`hint_ink_below`), `softWrapped`, `brokenCopy` (`MayHoldDoorbell`), `shellPromptEmpty`, `backgroundWork` (`background_work_msg`), and the claude profile's `claude.permission_countdown` dialog

Check whether your change touches any covered file since the sync commit:

```bash
git diff --name-only 981aa86ade6b08cfd2eaa73d1226523fc510db48..HEAD -- \
  internal/core/inject.go \
  internal/core/mail_sentence.go \
  internal/app/inject.go \
  internal/app/gateway.go \
  internal/store/turn.go \
  internal/store/store.go \
  internal/amq/lifecycle.go \
  internal/rex/rex.go \
  cmd/corex/callbacks.go \
  cmd/corex/main.go \
  internal/core/watchdog.go \
  internal/core/project.go \
  internal/app/watchdog.go \
  internal/core/role.go \
  internal/core/activity.go \
  internal/app/activity.go \
  internal/app/hook.go \
  internal/app/stopgate.go \
  internal/app/title.go \
  internal/app/agent.go \
  internal/detect/
```

Also look for new code that writes the guarded state outside these files, and compare the hits
against the covered functions above:

```bash
git grep -n 'UpdateTurn\|PutTurn\|SetPending\|ClearPending\|\.Pending(\|RecordInject\|PutEpisode\|InjectHistory(' -- 'internal/*.go' 'cmd/*.go' ':!*_test.go'
```

Only advance the **Sync commit** line in this skill (and in the `git diff` command above) and in
`formal/doorbell-confirm/DoorbellConfirm.tla` after confirming that every TLA+ action, invariant, and
fuzz assertion still accurately describes the code at the new commit (or after updating them with
`/maintain-formal-verification-skill`).

## Properties and Harms (Plain English)

### TLA+ Safety Invariants

1. **Never erase a user draft (`NeverEraseUserDraft`)**
   - *Property*: `SendKeys("ctrl+u")` (`eraseIfOurs`) never arrives while the terminal input box holds text typed by the user, across both crash-leftover cleanup (`clearLeftover`) and unconfirmed-write cleanup (`confirm` -> `DecideConfirm` -> `eraseIfOurs`), including when the user types between `confirm`'s timeout capture and `eraseIfOurs`'s immediate pre-erase capture (`pre_erase_timeout`).
   - *Harm if broken*: Unsent human work in the agent's prompt box is silently wiped out.
   - *Oracle*: the model's `"ours"` box is every box whose rows are the doorbell's text with only line breaks added (`MayHoldDoorbell`); `oursAmbiguous` marks one that is not provably ours (`OursInBox` false: wrapped where the profile's geometry cannot tell it from an edit). Only an unambiguous `"ours"` is erased; that a respaced or re-broken doorbell is never `OursInBox` is the fuzz suite's (property 10).
   - *Ambiguous box (`NeverEraseAmbiguous`)*: the action property `[][~(InjEraseSendKeys /\ box = "ours" /\ oursAmbiguous)]_vars`, in every config, says `ctrl+u` never lands on a box that is ours only by `MayHoldDoorbell` (`internal/app/inject.go:331-333, 355-362` send no keys there). `NeverEraseUserDraft` cannot see that case, because the box holds our text, not the user's. Moving `clearLeftover`'s ambiguous branch from `assess` to `erase_leftover` passes every invariant and fails only this property.
   - *External Rex server boundary*: Holds across all in-adapter steps in `DoorbellConfirm.cfg` (`AllowUserEditDuringErase = FALSE`, which still allows user typing in `pre_erase_timeout`). Because Rex's server API exposes `com.superlogical.terminal.format` (`CaptureVT`) and `block.event` (`SendKeys`) as separate stateless RPCs with no atomic compare-and-erase or screen-generation precondition, a user keystroke arriving in the residual IPC gap *after* `eraseIfOurs`'s `CaptureVT` returns and *before* `SendKeys("ctrl+u")` lands cannot be fenced inside `corex`; `DoorbellConfirmUnfencedErase.cfg` (`--unfenced-erase`) keeps this external gap explicit and testable.

2. **No false Accepted while our doorbell remains in the box (`NoFalseAcceptedWhileOursInBox`)**
   - *Property*: `Inject` never reports `Accepted` while our doorbell text is still sitting unsubmitted in the input box, whether or not its layout is ambiguous (the confirm fences read `MayHoldDoorbell`), even under frozen OSC `working`, a competing turn advancing `TurnRecord.Seq`, a same-sequence working heartbeat (`EventPostTool`), a competing OSC `idle -> working` rise, concurrent mailbox drain (`Accepted/nothing_unread`), a late box clear before `eraseIfOurs`, or a `CaptureVT` error.
   - *Harm if broken*: `amq wake` stops retrying an undelivered cohort, silently stranding unread mail while the doorbell sits unsent in the prompt box.

3. **Pending marker survives crashes and I/O failures while our doorbell is in the box (`PendingPreservedWhileOursInBox`)**
   - *Property*: Whenever our doorbell sits unsubmitted in the input box, `Store.Pending` remains recorded until submission is confirmed, `eraseIfOurs` observes the doorbell gone, or `ctrl+u` erasure is verified by a follow-up `CaptureVT`. A doorbell left in the box because its layout is ambiguous (`DecideConfirm` -> `KeepPending`, or `clearLeftover` seeing `MayHoldDoorbell` without `OursInBox`) keeps its record.
   - *Harm if broken*: After an injector crash, a capture/erase error, or an ambiguous wrap, the next attempt forgets which text is ours and permanently defers on its own stale doorbell as if it were a user draft.

4. **Turn ledger sequence never regresses (`TurnSeqMonotonic`, `TurnSeqNeverDecreases`)**
   - *Property*: Within a live incarnation, `TurnRecord.Seq` never decreases across explicit turn opens (`recordTurn`, and the Claude Stop gate's and `stampHandBack`'s opens on another incarnation's ledger), same-sequence working heartbeats (`EventPostTool`), and delayed `PaneTitle` idle-heal callbacks (`healTurnIdleCAS`). `TurnSeqMonotonic` is the latch on turn opens; `TurnSeqNeverDecreases` is the action property `[][turnSeq' >= turnSeq]_turnSeq` over every ledger writer, which also catches a heal that writes back a stale `Seq`.
   - *Harm if broken*: A stale callback overwrites a newer turn's state or breaks causal `PostTurnSeq > PreTurnSeq` confirmation.

5. **Watchdog never alarms on fresh backed work (`WatchdogRespectsBackedWorking`)**
   - *Property*: `core.Stuck` never reports a peer (worker or stealth) stuck on a streak of backed `CodeAgentWorking` deferrals while `TurnWorking` is within `Profile.MaxQuiet`.
   - *Harm if broken*: The lead or the user's desktop is spammed with false stuck alerts during ordinary long-running tool calls.

### TLA+ Temporal Liveness Properties (Under Fairness)

6. **No permanent silent starvation under frozen OSC working (`NoSilentStarvationUnderFrozenOSC` / `NoPermanentSilentStarvation`)**
   - *Property*: Whenever unread mail waits and OSC 7501 stays frozen at `working` (whether the turn ledger is absent, from a dead incarnation, stuck quiet in `TurnWorking` past `MaxQuiet`, or settled in `TurnIdle` on `agy` or `claude`, whether deferrals repeat one code or alternate across non-working deferral codes, and whether an unsubmitted doorbell's layout is ambiguous so that it is kept rather than erased), the mail eventually resolves for **both** supervised non-stealth workers (`role = "worker"`) and Stealth/unsupervised handles (`role = "stealth"`: `personal` / `consultant`): drained concurrently, legitimately `Accepted` (including `Accepted/nothing_unread`), or surfaced via Watchdog / `watchStuckDelivery`.
   - *Scope*: the default suite checks it where a doorbell form fits (`DoorbellFitsModes = {TRUE}`) and where none does (`DoorbellConfirmTooWide.cfg`, `DoorbellFitsModes = {FALSE}`). There the attempt is `Failed` (`doorbell_too_wide`, `invalid_doorbell`) and amq does not retry it, so `core.Stuck` counts the refusal at once (`core.CannotRing`; `IsStuck`'s `failed` disjunct) and the watchdog or the injector's own `checkUnsupervisedStuck` surfaces it (`FINDINGS.md`, Finding 4, fixed). Dropping that disjunct brings back Finding 4's counterexample: `Failed/doorbell_too_wide`, `unread`, `~wdReported`, then `Stuttering` (TLC exit 13).
   - *Retry model*: amq re-calls the injector only after a `deferred` outcome (`--retry-until injected`, `docs/design.md:158`). A `failed` or `uncertain` outcome is terminal for the unchanged cohort until new mail arrives (`docs/design.md:1497`; `amq wake --help`). That includes an injector that exits non-zero with no progress line (a panic, `cmd/corex/main.go:57-66`) or is killed at `--inject-timeout` (amq `internal/cli/wake.go`, `classifyInjectViaResult` and `classifyWakeInjectorOutcome`). The model's one cohort never gains new mail. `amqTerminal` records amq's hold, `AmqCallsInjector` enforces it on both injector entries, and `AmqTerminalStutter` keeps a held cohort from deadlocking. A counterexample that re-enters the injector after a `failed` outcome or an `injector_only` crash is a model defect, not a bug.
   - *Crash scope*: the default configs model a crash as `"wake_restart"`: the wake dies with the injector and its restart re-announces, since amq keeps the terminal cohort in memory. A crash of the injector alone (`"injector_only"`) fails this property on the current code (`FINDINGS.md`, Finding 5): `./formal/doorbell-confirm/check.sh formal/doorbell-confirm/DoorbellConfirmInjectorCrashLiveness.cfg` exits 13 with a trace that ends `InjCrash`, `amqTerminal`, last code `agent_working`, `unread`, `~wdReported`, then `Stuttering`. When the code is fixed, set `CrashKinds` to both kinds in the default configs. When the code is fixed, fold that config's liveness into the default suite. corex's own budget no longer reaches amq's `--inject-timeout`: `Inject` reports within `app.InjectBudget` (`amq.InjectTimeout` less 1 s), each step with a deadline counted back from its end and `rex.CancelGrace` kept inside the steps that end in a Rex call (`FINDINGS.md`, Finding 5, corex side); a kill at the timeout is left to a panic, a stalled process, or a kill from outside.
   - *Harm if broken*: Mail stalls forever in silence (`antigravity-cli#1915` / frozen external status), leaving the peer or stealth assistant idle and nobody notified.

### Go Native Fuzz Invariants (`internal/detect/fuzz_test.go`)

7. **Evaluator panic-freedom and verdict consistency (`FuzzEvaluateNoPanic`)**
   - *Property*: Arbitrary raw VT/ANSI/UTF-8 bytes never panic `detect.Evaluate` or `detect.PlainText` for any harness, and a `Verdict` is self-consistent (`OursInBox` only on a draft with an expected doorbell; an empty box never carries a trust dialog; a countdown dialog never reads as an empty box; every verdict names its rule).
   - *Harm if broken*: Malformed terminal output crashes the injector or yields a verdict no consumer can trust.

8. **User drafts are never misclassified as `BoxEmpty` (`FuzzDraftNeverBoxEmpty`, `FuzzShellPromptEmptyRejectsDrafts`)**
   - *Property*: Non-blank user drafts in any supported harness box, in a style that is not the harness's hint ink, or after a recognized shell prompt, are never classified as empty and never match a distinct doorbell as `OursInBox`. Hint ink is dim text where the profile ignores dim, the profile's `ignore_fg` colors, and, for a ruled box with `hint_ink_below` (claude), every non-default foreground drawn in the chrome under the box's bottom rule on that screen (`boxInk`, since 17d1f14: Claude Code paints a prompt suggestion in its footer's ink). So a Claude draft typed in an ink its footer also uses reads empty by design; default-foreground text, an ink the footer does not use, or a screen with no footer reads as a draft (`TestClaudePromptSuggestionIsHintInk`). The fuzz harness draws the claude box over one fixed footer whose two inks none of its seven draft styles use.
   - *Harm if broken*: The injector types a doorbell + Enter over the user's half-written prompt or shell command.

9. **Active Claude permission countdown dialogs are never misclassified as `BoxEmpty` (`FuzzCountdownNeverBoxEmpty`, `TestAssessActivity`)**
   - *Property*: A screen with an active bottom-anchored Claude Code self-denying permission countdown (the `claude.permission_countdown` dialog) is never classified as `BoxEmpty` and is always detected as a dialog, even with an empty ruled box earlier in scrollback (`FuzzCountdownNeverBoxEmpty`); and `core.AssessActivity` returns `AwaitingUser{SelfDenying}` so `DecideWrite` blocks even when OSC 7501 is absent, idle, done, or working (`TestAssessActivity`'s subtest "claude self-denying countdown blocks DecideWrite even when OSC is absent, idle, done, or working", `internal/core/activity_test.go:53`).
   - *Harm if broken*: If OSC `blocked` is absent or delayed, the injector treats the dialog as an empty prompt and sends Enter into the highlighted `1. Yes` option, auto-approving an unattended dangerous action.

10. **Only the renderer's own wrap of the doorbell is ours (`FuzzARespacedDoorbellIsNeverOurs`, `FuzzOnlyTheRenderersWrapIsOurs`)**
   - *Property*: The doorbell laid out by a renderer of known geometry at any box width is ours under that geometry; a copy respaced, re-broken early where the next word fits, broken inside a word that fits a row, given a trailing blank row, a space typed inside a word, or newlines where a narrower box wraps, is ours neither under that geometry nor under a profile whose geometry is unmeasured (`wrap_margin`, long-word start), where a layout is ours only when every plausible geometry draws it the same.
   - *Harm if broken*: `eraseIfOurs` sends `ctrl+u` over a draft the user edited.

### TLA+ Safety Invariant for an Install Whose Doorbell Never Fits

11. **Nothing is typed when no doorbell form fits (`NoDoorbellTypedWhenNoneFits`)**
   - *Property*: When `core.Doorbell` finds no form within `DoorbellMax` (76 bytes) for the install's drain command (`doorbell_too_wide`; a non-printable command, `invalid_doorbell`, has the same shape), `Inject` records `Failed` with no `Pending` and writes nothing to the box. Checked in `DoorbellConfirmTooWide.cfg`; trivially true in the other configs.
   - *Harm if broken*: A doorbell wider than one row is typed and wraps, or a stale `Pending` names text that was never written.

### TLA+ Properties for Background Work

12. **A settled turn whose commands still run leaves the agent at its prompt (`BackgroundWorkIsAtPrompt`)**
   - *Property*: With the ledger at `TurnIdle` and Claude Code's status `working` only for commands the turn left running (`Verdict.BackgroundWork`), `AssessActivity` is `AtPrompt`, so an empty box gets the doorbell. In every config. Reading any newer `working` as a turn (the rule before OWL-66) fails it in an initial state.
   - *Harm if broken*: Mail for an idle agent waits until its last background command ends.

13. **No doorbell is cleared to be typed while a turn is under way (`NeverClearedToRingIntoATurn`)**
   - *Property*: The action property says the last look before a write (`pre_write` to `write`) never lets a doorbell through on a harness whose OSC `working` is a turn (Claude Code, Codex, Pi) while a turn whose first hook has not written the ledger shows (`TurnBeforeItsHook`: `working`, newer than the settled turn, no background-work message), nor while the ledger holds a turn open that is not quiet. It covers a turn that starts over background work between the first look and the last, and a last look that fails (`InjWriteBoundaryReadFail`: Claude types nothing; Codex and Pi decide on the ledger alone, so there the property covers only a look that succeeds). In every config that passes.
   - *Not covered*: a turn that starts after the last look and before Rex applies the write. `NeverRingIntoATurn` states the absolute form and fails in `DoorbellConfirmUnfencedWrite.cfg` (`FINDINGS.md`, Finding 6).
   - *Harm if broken*: The doorbell and its Enter land in a turn that is running.

## How to Run

### 1. Run the TLA+ safety and liveness model checks

Run the default suite (`DoorbellConfirm.cfg` with `Roles = {"worker", "stealth"}`, `DoorbellConfirmCodex.cfg`, `DoorbellConfirmStealth.cfg`,
`DoorbellConfirmChart.cfg`, and `DoorbellConfirmTooWide.cfg`; 2 to 10 minutes on one TLC worker,
depending on load):

```bash
./formal/doorbell-confirm/check.sh
```

Reproduce the documented external Rex server RPC gap (`AllowUserEditDuringErase = TRUE`, expected to fail `NeverEraseUserDraft` until Rex provides an atomic compare-and-erase RPC):

```bash
./formal/doorbell-confirm/check.sh --unfenced-erase
```

Reproduce the same kind of gap at the write (expected to fail `NeverRingIntoATurn`, exit 13, until Rex has a write conditional on the status):

```bash
./formal/doorbell-confirm/check.sh --unfenced-write
```

Run any single config directly:

```bash
./formal/doorbell-confirm/check.sh formal/doorbell-confirm/DoorbellConfirmStealth.cfg
```

Every invocation uses a temporary `-metadir` that is removed on exit, leaving the working tree clean.
To try a break, copy `formal/doorbell-confirm/` to a scratch directory, edit the copy, and run the
copy's `check.sh` on a config path; never edit the checked-in model to probe it.

### 2. Inspect TLC results and draw statecharts with `/statechart`

Use the `/statechart` skill whenever TLC reports an invariant or temporal violation, or when you want
to render the passing statechart diagram:

- **On a failure**: invoke `/statechart` on `formal/doorbell-confirm/DoorbellConfirm.tla` with the
  failing config (for example `DoorbellConfirmUnfencedErase.cfg` or a broken config) and
  `formal/doorbell-confirm/DoorbellConfirm.view.mjs` (writing output to a scratch folder outside the
  repo) to get the shortest counterexample path in plain English.
- **On a pass**: invoke `/statechart` on `formal/doorbell-confirm/DoorbellConfirm.tla` with
  `formal/doorbell-confirm/DoorbellConfirmChart.cfg` and
  `formal/doorbell-confirm/DoorbellConfirm.view.mjs` (writing output to a scratch folder outside the
  repo) to render the complete passing Mermaid statechart.

### 3. Run the `internal/detect` Go native fuzz suite and its `internal/core` witness

Run the seed corpus with the race detector, and the countdown's `AssessActivity` witness:

```bash
go test -race -v ./internal/detect -run '^Fuzz'
go test -race ./internal/core -run '^TestAssessActivity$'
```

Run bounded fuzzing across every `Fuzz*` target:

```bash
for fn in $(go test -list '^Fuzz' ./internal/detect | grep '^Fuzz'); do
  go test ./internal/detect -run='^$' -fuzz="^${fn}\$" -fuzztime=3s || exit 1
done
```

A failing fuzz run writes its input under `internal/detect/testdata/fuzz/`; read it, and keep it only
when it is a real finding.

Check `formal/doorbell-confirm/FINDINGS.md` for resolved finding records and external Rex protocol assumptions.

## Interpreting Failures: Real Bug vs. Modeling Error

When a check fails, do **not** weaken the property to make it pass:

1. **Read the trace in code terms**: use `/statechart` to get the shortest numbered step sequence for
   TLA+ failures, or inspect the failing input reported by `go test -fuzz`.
2. **Replay against the real Go code**: map each step in the trace to the exact `file:line` in
   `internal/core/`, `internal/app/`, `internal/store/`, or `internal/detect/`, and run a
   race-enabled Go reproducer against the real functions.
   - If the real Go code reproduces the bad outcome, you found a **real product bug**. Keep the
     property intact, record the counterexample, `file:line`, and harm in
     `formal/doorbell-confirm/FINDINGS.md`, and escalate or fix the product code under authorization.
   - If a step in the TLA+ trace is impossible in the real Go code (for example, a guard in Go was
     omitted in TLA+), it is a **modeling error**. Tighten the TLA+ action to match the real Go
     guard, cite the `file:line` comment, and rerun `./formal/doorbell-confirm/check.sh`.
   - If an intended code change altered the protocol (for example, a new confirmation edge, a
     server-side Rex compare-and-clear primitive, or escalation routing changes), update
     `DoorbellConfirm.tla`, its configs, `DoorbellConfirm.view.mjs`, and this skill using
     `/maintain-formal-verification-skill`, prove the updated check still catches a scratch break,
     and then advance the sync commit.

## Bounds, Assumptions, and Out of Scope

- **Model bounds**:
  - Single handle / single block / single live lease (cross-block lease migration and `LockInject` mutual exclusion are
    covered by Slice 2's adopt/lease verification and `internal/app/inject_lease_test.go`; the
    `stillLeased` / `writeOccupied` fences that drop a write after the handle is forgotten are not modeled).
  - `Profiles = {"agy", "claude"}` (`agy` exercises `OSCWorkingIsTurn = false` + `PaneTitle` CAS heal;
    `claude` exercises `OSCWorkingIsTurn = true` and background work (`oscBackground`)), and
    `Profiles = {"codex"}` in `DoorbellConfirmCodex.cfg`: `codex` and `pi` share `OSCWorkingIsTurn = true`, declare no
    `background_work_msg`, and fall back to the turn ledger when the last look before a write fails.
  - `oscBackground` is the status the harness reports, so the model trusts Claude Code to set the message only
    after a settled turn and to clear it before the next turn's first hook. That is observed, not proven here:
    `internal/app/testdata/claude-status/README.md` names the captures and the version. A background *agent*
    leaves a bare `working` with no message, older than the ledger; the model has it as the state between
    `HookStopSettled` and `OSCBackgroundWork`.
  - `OSCModes = {"normal", "frozen_working", "absent"}`.
  - `Roles = {"worker", "stealth"}` in `DoorbellConfirm.cfg` (verifies both supervised non-stealth
    Epic peers and Stealth/unsupervised roles `personal` / `consultant`).
  - `AllowUserEditDuringErase = FALSE` in `DoorbellConfirm.cfg`, `DoorbellConfirmStealth.cfg`,
    `DoorbellConfirmChart.cfg`, and `DoorbellConfirmTooWide.cfg` (still allows user typing in
    `pre_erase_timeout` between `confirm`'s timeout capture and `eraseIfOurs`'s pre-erase capture;
    assumes user quiescence only across the residual external Rex `CaptureVT -> SendKeys("ctrl+u")`
    IPC gap). `AllowUserEditDuringErase = TRUE` in `DoorbellConfirmUnfencedErase.cfg` models that
    external Rex RPC gap directly.
  - `AmbiguousWraps = {FALSE, TRUE}` in every config: each written doorbell may or may not wrap where
    `OursInBox` cannot hold, chosen at the write and fixed while it sits in the box (a pane resize that
    re-wraps a sitting doorbell is not modeled), for both profiles (an over-approximation: only a
    profile with unmeasured geometry, such as codex's `wrap_margin`, and a box under 80 columns makes
    one ambiguous).
  - `DoorbellFitsModes = {TRUE}` everywhere but `DoorbellConfirmTooWide.cfg` (`{FALSE}`): whether the
    drain command fits a doorbell form is fixed per install.
  - `MaxSeq = 2` (covers Turn 0 -> Turn 1 -> Turn 2, competing turns, same-sequence `EventPostTool`
    heartbeats at `MaxSeq`, and stale `PaneTitle` CAS); `MaxSeq = 1` in `DoorbellConfirmChart.cfg`
    to stay under the 500-state chart budget.
  - `MaxFaults = 2` (any combination of up to 2 crashes, capture/write/erase/inbox/state/report failures,
    same-sequence heartbeats, async user draft edits, or normal-OSC flips per trace); `MaxFaults = 0` in
    `DoorbellConfirmChart.cfg` and `DoorbellConfirmStealth.cfg`.
  - amq re-calls the injector only after `deferred` (`AmqCallsInjector`): a `failed` cohort, or one
    whose injector died alone, is terminal in the model, as it is in amq until new mail arrives, and
    new mail is not modeled.
  - `CrashKinds = {"wake_restart"}` in every config that checks liveness and passes, except
    `DoorbellConfirmTooWide.cfg`, which has both kinds (vacuous there: no `Pending` is set, so `InjCrash`
    never fires); `{"injector_only"}` with `MaxFaults = 1` in the Finding 5 replay. An injector-only crash only
    removes retries, so safety under it is covered by `"wake_restart"`. To recheck, run
    `DoorbellConfirm.cfg` with both kinds and no liveness properties in a scratch copy (1,030,366 distinct
    states at 06b596a).
- **Fairness assumptions for liveness (`DoorbellConfirm.cfg`, `DoorbellConfirmStealth.cfg`, `DoorbellConfirmTooWide.cfg`)**:
  - Weak fairness holds on progress-making protocol steps (`InjClearLeftoverCapture`,
    `InjEraseSendKeys`, `InjEraseVerify`, `InjAssessReady`, `InjAdmitEmpty`, `InjAdmitNonEmpty`,
    `InjSetPending`, `InjWriteBoundaryAbort`, `InjWriteBoundaryReady`, `InjWriteDoorbell`, `InjConfirmPoll*`,
    `InjConfirmTimeoutCapture`, `InjPreEraseTimeoutCapture`, `QuietTimeoutMaxQuiet`,
    `ClockAdvanceStuckFor`, `WatchdogReport`).
  - Liveness holds for both supervised non-stealth participants (`role = "worker"`) and Stealth /
    unsupervised handles (`role = "stealth"`) assuming escalation persistence/delivery eventually
    succeeds (`WatchdogReportFail` is bounded by `MaxFaults`). `MailboxDrain` is not fair (liveness
    holds even when mail is never drained independently).
  - Environmental disturbances (crashes, transient Rex/inbox/state/notification errors, spontaneous user
    typing, normal-OSC flapping, same-sequence heartbeats) are finite per trace (`MaxFaults`).
- **Known failing checks kept reproducible**: `--unfenced-erase` (external Rex boundary, `NeverEraseUserDraft`),
  `--unfenced-write` (external Rex boundary, `NeverRingIntoATurn`),
  and `DoorbellConfirmInjectorCrashLiveness.cfg` (Finding 5, `NoPermanentSilentStarvation`).
- **Explicitly out of scope**:
  - Passive-only (`--notify passive`, non-urgent) unread mail: `DoorbellConfirm.tla`'s `unread` variable abstracts **wake-eligible** admitted unread mail (`len(wakeEligible(unread)) > 0` at `internal/app/inject.go:194-201`, after `intersectUnread` drops mail drained since admission at `inject.go:181-184`). Passive-only unread mail maps to `unread = FALSE` (`InjAdmitEmpty` -> `Accepted/nothing_unread` with no `Pending` or PTY write) and is intentionally excluded from doorbell/watchdog wakeup liveness (covered by Go tests `TestPassiveMailDoesNotBlockStopOrWakeIdleOrInject` and `TestPersonalFailoverPreservesPassiveNotify`). When `admitMailWithHeld` holds any waking reminder candidate during parent `Env.post` settlement (alone or in a mixed cohort with other admitted waking mail), `Inject` returns `Deferred/reminder_settling` at `internal/app/inject.go:185-193` with no `Pending` or PTY write (same transition shape as `InjAdmitFail`, enabled regardless of `unread`, bounded by live `SenderPID` and `pendingReminderGrace`, covered by `TestInFlightWakingReminderDefersInjectUntilSettledThenRingsDoorbell`).
  - Delivery of a `doorbell_too_wide` / `invalid_doorbell` cohort by the hooks (the designed fallback, not modeled); its escalation as undelivered mail is modeled (`IsStuck`, Finding 4).
  - A ledger lock held past `recordInject`'s 1 s wait (a stalled holder): every `LockLedger` holder does bounded local file I/O only, so the model takes the attempt's log as written (Finding 4, Assumed). Inject's own unsupervised check still counts an unlogged attempt while its lease holds.
  - Early returns before `clearLeftover` (`holder_gone`, `inject_locked`, `lease_moved`, `no_rex_client`, `state_unreadable`, `checkBinding`'s codes) and losing the lease mid-attempt (`recordInject` then logs nothing).
  - The write-boundary abort's exact code: when the re-check sees `Seq` advanced but the agent at rest, Go returns `DecideWrite`'s code for that look (`box_not_found` under `NoScreen`, `inject.go:224-226`), which the model records as `agent_working`.
  - Pre-write user typing during the `assessActivity(FullScreen)` -> `admit()` -> `assessActivity(NoScreen)` -> `Rex.Write` window (separate from the `ctrl+u` erase race captured by Finding 2).
  - Residual external Rex IPC race between `eraseIfOurs`'s `CaptureVT` returning and `SendKeys("ctrl+u")` arriving at the Rex server (explicitly tracked in `DoorbellConfirmUnfencedErase.cfg` and `FINDINGS.md`).
  - Multi-block layout recovery (`DetachBlock` -> `ResizeBlock` -> `MoveBlock` overflow placement
    episodes in `internal/app/watchdog.go`); `WatchdogReport` models the `core.Stuck` gate,
    role escalation eligibility, and notification/episode persistence. `core.Stuck`'s `arrived`
    bound (a run counts from the oldest unread arrival) is folded into `stuckElapsed`, since the
    model's one cohort is unread before every run.
  - Claude Code background-job supervisor (`SignalSupervisor`) and `internal/app/blocked.go`'s
    separate `AwaitingUser` reporting loop (`stepPeer` leaves an `AwaitingUser` look to it).
  - The Stop gate's own state (`PromptState`, `PendingThrash`, `stop_thrash` rows): only its
    `Seq` / `Phase` / `At` writes are modeled.
  - `amq wake` backoff scheduling and disk/filesystem corruption outside `WriteAtomic`.
