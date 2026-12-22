-------------------------- MODULE DoorbellConfirm --------------------------
(*
 * Formal TLA+ model of corex's Doorbell Inject, Hook Turn Ledger,
 * and Watchdog Confirmation protocol.
 *
 * Sync commit: 981aa86ade6b08cfd2eaa73d1226523fc510db48
 *
 * Covered Go implementation:
 *   - internal/core/inject.go       (DecideWrite, decideWriteBox, Confirmation.Confirmed, DecideConfirm)
 *   - internal/core/mail_sentence.go (Doorbell: doorbell_too_wide / invalid_doorbell)
 *   - internal/app/inject.go        (Inject, recordInject, injectLeased, inject, clearLeftover, eraseIfOurs, confirm)
 *   - internal/app/gateway.go       (admitMailWithHeld: the admission InjAdmit* reads)
 *   - internal/store/turn.go        (TurnRecord, UpdateTurn, Turn, PutTurn)
 *   - internal/core/watchdog.go     (Stuck, MayMove, Delivered, Episode)
 *   - internal/app/watchdog.go      (watchdog, watchPeer, stepPeer, observe, report, watchStuckDelivery, checkUnsupervisedStuck)
 *   - internal/core/role.go         (RoleCaps, Stealth)
 *   - internal/core/activity.go     (AssessActivity, fed detect's Verdict and the profile's Tuning)
 *   - internal/app/activity.go      (assessActivity, statusWorking, readTurn, inspectBox)
 *   - internal/detect/evaluate.go   (Evaluate: Verdict.Box, OursInBox, MayHoldDoorbell, BackgroundWork)
 *   - internal/app/hook.go          (Hook, announce, recordTurn, recordTurnIdleAt, wakeEligible, intersectUnread)
 *   - internal/app/stopgate.go      (finishClaudeStop, stampHandBack, flushPendingThrash: turn-ledger writers)
 *   - internal/app/title.go         (PaneTitle, healTurnIdle, healTurnIdleCAS)
 *   - cmd/corex/callbacks.go, main.go (runInject's progress line; protect: a panic exits 1 without one)
 *   - amq wake (external): --retry-until injected re-calls only after deferred; failed and
 *     uncertain hold the unchanged cohort (amqTerminal, AmqCallsInjector, CrashKinds)
 *
 * Oracle. The box is "empty", "ours", "user_draft" or "missing". "ours" is
 * every box whose rows are the doorbell's text with only line breaks added
 * (detect's MayHoldDoorbell, evaluate.go:52-56); "user_draft" is any other
 * typed text. oursAmbiguous splits "ours" the way Go does since b94755e:
 *   - ~oursAmbiguous: every plausible layout of the doorbell draws the rows,
 *     so OursInBox holds and eraseIfOurs may send ctrl+u;
 *   - oursAmbiguous: the doorbell wrapped where the profile's geometry
 *     (codex.toml wrap_margin) cannot tell it from an edit: MayHoldDoorbell
 *     without OursInBox. Every fence still treats the box as ours
 *     (Confirmation.MayRemain), but nothing erases it: confirm returns
 *     not_submitted with KeepPending (core/inject.go:221-222, app/inject.go:555-557)
 *     and clearLeftover keeps the record and goes on (app/inject.go:416-418).
 * The ambiguity is chosen when the doorbell is written (AmbiguousWraps) and
 * holds while it stays in the box (no pane resize while it sits).
 *
 * Indivisible RPC / step boundaries modeled faithfully:
 *   - clearLeftover calls eraseIfOurs (app/inject.go:404-461):
 *       1) inspectBox(CaptureVT) + OursInBox (InjClearLeftoverCapture); a MayHoldDoorbell box
 *          that is not OursInBox keeps Pending and goes on to assessActivity (injPC = "assess")
 *       2) SendKeys("ctrl+u") (InjEraseSendKeys) — derives erasedUserDraft from actual box at keypress
 *       3) CaptureVT verification (InjEraseVerify / InjEraseVerifyCaptureFail -> rex_error /
 *          InjEraseVerifyInterrupted -> cleanup_unverified) — clears Pending only when box verified empty
 *   - confirm-timeout cleanup calls inspectBox -> DecideConfirm -> eraseIfOurs (app/inject.go:530-560):
 *       1) timeout inspectBox + DecideConfirm (InjConfirmTimeoutCapture -> pre_erase_timeout on
 *          ClearOurText, or not_submitted with Pending kept on KeepPending)
 *       2) immediate pre-erase inspectBox + OursInBox (InjPreEraseTimeoutCapture -> erase_timeout,
 *          or abort without ctrl+u and re-classify if user typed or box emptied)
 *       3) SendKeys("ctrl+u") (InjEraseSendKeys)
 *       4) CaptureVT verification (InjEraseVerify / InjEraseVerifyCaptureFail / InjEraseVerifyInterrupted)
 *   - Readiness check vs mailbox admission vs SetPending split across:
 *       1) assessActivity(FullScreen) + DecideWrite (InjAssessReady)
 *       2) admit() empty -> Accepted/nothing_unread without Pending or PTY write (InjAdmitEmpty),
 *          admit() error -> Deferred/inbox_unreadable (InjAdmitFail),
 *          or admit() non-empty -> core.Doorbell renders the text (InjAdmitNonEmpty, injPC = "set_pending"),
 *          or no form of it fits one row -> Failed/doorbell_too_wide with nothing typed (~doorbellFits)
 *       3) Store.SetPending -> Pending set (InjSetPending) or Deferred/state_unwritable (InjSetPendingFail)
 *          without PTY write; MailboxDrain can still occur between admit() and SetPending.
 *   - Concurrent mailbox drain (MailboxDrain) can flip unread TRUE -> FALSE at any step.
 *   - Hook working updates separate explicit turn opens (HookOpenTurn, increments Seq) from
 *     same-sequence working heartbeats (HookWorkingHeartbeat, e.g. EventPostTool, refreshes At
 *     without incrementing Seq or creating a TurnSeq confirmation edge). The Claude Stop gate's
 *     ledger writes (stopgate.go) are these same shapes: a Stop corex blocks keeps the record or,
 *     on another incarnation, opens a turn (HookOpenTurn); any other Stop settles it (HookStopSettled);
 *     stampHandBack keeps Seq or, on another incarnation, opens a turn; flushPendingThrash
 *     changes no modelled field.
 *   - Watchdog & Inject stuck-delivery escalation cover both supervised non-stealth peers
 *     (role = "worker", via watchPeer -> report) and Stealth/unsupervised roles (role = "stealth",
 *     personal/consultant, via watchStuckDelivery + checkUnsupervisedStuck -> desktop alert +
 *     LockHealth Episode dedup, app/watchdog.go:44-82, 651-804, app/inject.go:75), including persistence
 *     or send failure retries (WatchdogReportFail).
 *)

EXTENDS Integers, Sequences

CONSTANTS
    OSCModes,                 \* Subset of {"normal", "frozen_working", "absent"}
    Profiles,                 \* Subset of {"agy", "claude", "codex"} ("agy": OSCWorkingIsTurn=FALSE; the others TRUE; "codex" is pi too)
    Roles,                    \* Subset of {"worker", "stealth"} ("stealth": personal/consultant)
    InitBoxes,                \* Subset of {"empty", "user_draft", "missing"}
    InitTurnPhases,           \* Subset of {"absent", "stale_inc", "working", "idle"}
    AllowPaneTitle,           \* BOOLEAN: enable PaneTitle(idle) CAS healing callbacks (agy Esc-cancel)
    AllowUserEditDuringErase, \* BOOLEAN: TRUE models residual external Rex CaptureVT -> SendKeys("ctrl+u") IPC gap
    AllowDrain,               \* BOOLEAN: enable concurrent MailboxDrain (S3-3)
    DoorbellFitsModes,        \* Subset of BOOLEAN: whether a form of core.Doorbell fits DoorbellMax (FALSE: doorbell_too_wide)
    AmbiguousWraps,           \* Subset of BOOLEAN: whether a written doorbell may wrap where OursInBox cannot hold (KeepPending)
    CrashKinds,               \* Subset of {"wake_restart", "injector_only"}: what an injector crash takes down (InjCrash)
    MaxSeq,                   \* Upper bound on TurnRecord.Seq (e.g. 2)
    MaxFaults                 \* Bound on total faults/perturbations per trace

VARIABLES
    \* Fixed scenario parameters chosen at Init
    profile,           \* "agy" | "claude" | "codex"
    oscMode,           \* "normal" | "frozen_working" | "absent"
    role,              \* "worker" | "stealth"
    doorbellFits,      \* BOOLEAN: core.Doorbell renders a form within DoorbellMax for this install's drain command

    \* amq wake's side of the injector protocol
    amqTerminal,       \* BOOLEAN: amq holds this cohort as terminal (failed/uncertain) and will not call the injector for it again

    \* External environment & terminal state
    unread,            \* BOOLEAN: wake-eligible admitted unread mail waits (len(wakeEligible(admit())) > 0);
                       \* passive-only non-urgent unread mail abstracts to unread = FALSE (inject.go:248-255)
    box,               \* "empty" | "user_draft" | "ours" | "missing"
    oursAmbiguous,     \* BOOLEAN: box = "ours" holds MayHoldDoorbell but not OursInBox (never erased)
    oscWorking,        \* BOOLEAN: OSC 7501 state == working
    oscNewerThanTurn,  \* BOOLEAN: ext.UpdatedAt.After(turn.At)
    oscBackground,     \* BOOLEAN: oscWorking reports only commands a turn that is over left running: Claude's
                       \* "<n> shell still running" (detect Verdict.BackgroundWork, claude.toml background_work_msg)

    \* Hook turn ledger (internal/store/turn.go)
    turnPhase,         \* "absent" | "stale_inc" | "working" | "idle"
    turnSeq,           \* 0..MaxSeq
    turnQuietStale,    \* BOOLEAN: now.Sub(turn.At) >= Profile.MaxQuiet
    pendingHealSeq,    \* 0..MaxSeq: 0 = none, >0 = delayed PaneTitle(idle) callback holding expectedSeq

    \* Durable injector pending marker (internal/store/store.go:Pending)
    pending,           \* BOOLEAN: Store.Pending(block) is set

    \* Injector control & confirmation state (internal/app/inject.go)
    injPC,             \* "idle" | "erase_leftover" | "verify_erase_leftover" | "assess"
                       \* | "admit" | "set_pending" | "pre_write" | "write" | "confirming"
                       \* | "pre_erase_timeout" | "erase_timeout" | "verify_erase_timeout"
    preTurnSeq,        \* 0..MaxSeq
    preOSCWorking,     \* BOOLEAN
    preOSCReports,     \* BOOLEAN
    empties,           \* 0..2 consecutive empty-box polls in confirm
    sawOurs,           \* BOOLEAN: confirm saw BoxDraft && MayHoldDoorbell on an earlier poll

    \* Inject history streak & watchdog state (internal/core/watchdog.go, internal/app/watchdog.go)
    lastOutcome,       \* "none" | "accepted" | "deferred"
    lastCode,          \* Deferral/acceptance reason code of current streak
    stuckElapsed,      \* BOOLEAN: now.Sub(since) >= core.StuckFor
    wdReported,        \* BOOLEAN: orchestrator notified by watchdog

    \* Shared perturbation budget (ensures finite disturbances for liveness while testing any fault pair)
    faultsLeft,        \* 0..MaxFaults

    \* Safety-violation latches (must remain FALSE in every reachable state)
    erasedUserDraft,   \* TRUE iff SendKeys("ctrl+u") arrived while box = "user_draft"
    falseAccepted,     \* TRUE iff Accepted recorded while box = "ours"
    seqRegressed,      \* TRUE iff turnSeq decreased within live incarnation
    wdFalseWorking     \* TRUE iff watchdog reported Stuck on CodeAgentWorking

vars == <<
    profile, doorbellFits, amqTerminal, oursAmbiguous,
    oscMode, role, unread, box, oscWorking, oscNewerThanTurn, oscBackground,
    turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
    pending, injPC, preTurnSeq, preOSCWorking, preOSCReports, empties, sawOurs,
    lastOutcome, lastCode, stuckElapsed, wdReported,
    faultsLeft,
    erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
>>

\* ---------------------------------------------------------------------------
\* Pure core helpers matching internal/core/activity.go, inject.go, watchdog.go
\* ---------------------------------------------------------------------------

\* "codex" (pi too) declares no background_work_msg, and falls back to the ledger when the last look fails.
OSCWorkingIsTurn == profile \in {"claude", "codex"}
OSCReports == oscMode /= "absent"
OSCPresent == OSCReports
\* internal/app/activity.go (activitySnapshot.statusWorking): confirm's baseline and rising edge
OSCTurnWorking == oscWorking /\ ~oscBackground

\* internal/app/activity.go:157-170 (readTurn discards absent or mismatched incarnation)
EffectiveTurnAbsent == turnPhase \in {"absent", "stale_inc"}
EffectiveTurnSeq == IF EffectiveTurnAbsent THEN 0 ELSE turnSeq

\* internal/core/activity.go:138-252 (AssessActivity: steps 4-5, the turn ledger and the nil-ledger fallback)
AssessActivity ==
    IF ~EffectiveTurnAbsent THEN
        IF turnPhase = "working" THEN
            IF OSCPresent /\ ~oscWorking /\ oscNewerThanTurn THEN "at_prompt"
            ELSE IF turnQuietStale THEN "stale_quiet"
            ELSE "in_turn_backed"
        ELSE \* turnPhase = "idle"
            IF OSCWorkingIsTurn /\ OSCPresent /\ OSCTurnWorking /\ oscNewerThanTurn THEN "in_turn_unbacked"
            ELSE "at_prompt"
    ELSE \* nil ledger fallback
        IF ~OSCPresent THEN "no_signal"
        ELSE IF oscWorking THEN "in_turn_unbacked"
        ELSE "at_prompt"

\* internal/core/inject.go:117-157 (DecideWrite + decideWriteBox)
DecideWriteOK(act, b) ==
    act \in {"at_prompt", "no_signal"} /\ b = "empty"

DecideWriteCode(act, b) ==
    CASE act = "in_turn_backed"   -> "agent_working"
      [] act = "in_turn_unbacked" -> "working_unconfirmed"
      [] act = "stale_quiet"      -> "agent_state_unknown"
      [] act \in {"at_prompt", "no_signal"} /\ b \in {"user_draft", "ours"} -> "draft_in_box"
      [] act \in {"at_prompt", "no_signal"} /\ b = "missing" -> "box_not_found"
      [] OTHER -> "none"

\* internal/core/watchdog.go (Stuck) & internal/core/project.go:289 (lastRun):
\* Unbroken streaks of non-working deferrals preserve StuckFor progress even when
\* deferral codes alternate (e.g. not_submitted <-> unconfirmed); Accepted or
\* backed CodeAgentWorking resets stuckElapsed, and so does a Failed attempt
\* (doorbell_too_wide), which IsStuck counts at once instead (core.CannotRing).
IsNonWorkingDeferred(out, code) ==
    out = "deferred" /\ code /= "agent_working"

RecordOutcome(out, code) ==
    /\ lastOutcome' = out
    /\ lastCode' = code
    /\ stuckElapsed' = IF (IsNonWorkingDeferred(lastOutcome, lastCode) /\ IsNonWorkingDeferred(out, code))
                       THEN stuckElapsed
                       ELSE FALSE

\* internal/core/watchdog.go (Stuck). Its arrived bound (a run counts from
\* no earlier than the oldest unread arrival) is folded into stuckElapsed: the
\* model's one cohort is unread before every run starts. A doorbell that
\* cannot ring (core.CannotRing: Failed/doorbell_too_wide, invalid_doorbell
\* alike) is stuck at once: amq holds its cohort terminal, so no later attempt
\* would count StuckFor (FINDINGS.md, Finding 4, resolved). The model's one
\* cohort was unread before the refusal, so the arrival bound always admits it.
IsStuck ==
    /\ unread
    /\ \/ /\ lastOutcome = "deferred"
          /\ lastCode /= "agent_working"
          /\ stuckElapsed
       \/ /\ lastOutcome = "failed"
          /\ lastCode = "doorbell_too_wide"

\* internal/app/watchdog.go:44-82, 136-204, 651-804 & internal/app/inject.go:75:
\* Both supervised workers (watchPeer -> report) and Stealth/unsupervised roles
\* (watchStuckDelivery + checkUnsupervisedStuck -> desktop alert + Episode dedup)
\* escalate IsStuck without touching backed working turns.
WatchdogEligible == role \in {"worker", "stealth"}

\* Terminal resolution predicate for liveness
Resolved ==
    \/ ~unread
    \/ lastOutcome = "accepted"
    \/ wdReported

\* amq wake --retry-until injected re-calls the injector while it reports deferred
\* (docs/design.md:158; internal/amq/lifecycle.go:29-31). A failed or uncertain outcome is
\* terminal for the unchanged cohort until new mail arrives (docs/design.md:1497; `amq wake --help`),
\* and that includes an injector that exits without a progress marker or is killed at
\* --inject-timeout (amq internal/cli/wake.go classifyInjectViaResult, injectVia,
\* isTerminalInjectorOutcome). The model's one cohort never gains new mail, so amqTerminal stays set.
\* Every injector entry (clearLeftover, then assess) needs a fresh amq call.
AmqCallsInjector ==
    /\ injPC = "idle"
    /\ unread
    /\ ~amqTerminal

ResetConfirmLocals ==
    /\ preTurnSeq' = 0
    /\ preOSCWorking' = FALSE
    /\ preOSCReports' = FALSE
    /\ empties' = 0
    /\ sawOurs' = FALSE

\* ---------------------------------------------------------------------------
\* Type invariant
\* ---------------------------------------------------------------------------

TypeOK ==
    /\ profile \in Profiles
    /\ oscMode \in OSCModes
    /\ role \in Roles
    /\ doorbellFits \in DoorbellFitsModes
    /\ amqTerminal \in BOOLEAN
    /\ unread \in BOOLEAN
    /\ box \in {"empty", "user_draft", "ours", "missing"}
    /\ oursAmbiguous \in BOOLEAN
    /\ (oursAmbiguous => box = "ours")
    /\ oscWorking \in BOOLEAN
    /\ oscNewerThanTurn \in BOOLEAN
    /\ oscBackground \in BOOLEAN
    /\ (oscBackground => (oscWorking /\ profile = "claude"))
    /\ turnPhase \in {"absent", "stale_inc", "working", "idle"}
    /\ turnSeq \in 0..MaxSeq
    /\ turnQuietStale \in BOOLEAN
    /\ pendingHealSeq \in 0..MaxSeq
    /\ pending \in BOOLEAN
    /\ injPC \in {
        "idle", "erase_leftover", "verify_erase_leftover", "assess",
        "admit", "set_pending", "pre_write", "write", "confirming",
        "pre_erase_timeout", "erase_timeout", "verify_erase_timeout"
       }
    /\ preTurnSeq \in 0..MaxSeq
    /\ preOSCWorking \in BOOLEAN
    /\ preOSCReports \in BOOLEAN
    /\ empties \in 0..2
    /\ sawOurs \in BOOLEAN
    /\ lastOutcome \in {"none", "accepted", "deferred", "failed"}
    /\ lastCode \in {
        "none", "agent_working", "working_unconfirmed", "draft_in_box",
        "box_not_found", "agent_state_unknown", "not_submitted",
        "cleanup_unverified", "unconfirmed", "rex_error", "box_emptied",
        "nothing_unread", "inbox_unreadable", "state_unwritable",
        "doorbell_too_wide"
       }
    /\ stuckElapsed \in BOOLEAN
    /\ wdReported \in BOOLEAN
    /\ faultsLeft \in 0..MaxFaults
    /\ erasedUserDraft \in BOOLEAN
    /\ falseAccepted \in BOOLEAN
    /\ seqRegressed \in BOOLEAN
    /\ wdFalseWorking \in BOOLEAN

\* ---------------------------------------------------------------------------
\* Initial states
\* ---------------------------------------------------------------------------

Init ==
    /\ profile \in Profiles
    /\ oscMode \in OSCModes
    /\ role \in Roles
    /\ doorbellFits \in DoorbellFitsModes
    /\ amqTerminal = FALSE
    /\ unread = TRUE
    /\ box \in InitBoxes
    /\ oursAmbiguous = FALSE
    /\ turnPhase \in InitTurnPhases
    \* A frozen status may be stuck on either message; a normal one shows background work of a settled turn.
    /\ oscBackground \in IF profile = "claude" /\ (oscMode = "frozen_working" \/ (oscMode = "normal" /\ turnPhase = "idle"))
                          THEN {FALSE, TRUE} ELSE {FALSE}
    /\ oscWorking = (oscMode = "frozen_working" \/ oscBackground)
    /\ oscNewerThanTurn \in CASE oscMode = "frozen_working" /\ OSCWorkingIsTurn -> {FALSE, TRUE}
                              [] oscMode = "normal" /\ oscBackground -> {TRUE}
                              [] OTHER -> {FALSE}
    /\ turnSeq = IF turnPhase \in {"working", "idle"} THEN 1 ELSE 0
    /\ turnQuietStale = FALSE
    /\ pendingHealSeq = 0
    /\ pending = FALSE
    /\ injPC = "idle"
    /\ preTurnSeq = 0
    /\ preOSCWorking = FALSE
    /\ preOSCReports = FALSE
    /\ empties = 0
    /\ sawOurs = FALSE
    /\ lastOutcome = "none"
    /\ lastCode = "none"
    /\ stuckElapsed = FALSE
    /\ wdReported = FALSE
    /\ faultsLeft = MaxFaults
    /\ erasedUserDraft = FALSE
    /\ falseAccepted = FALSE
    /\ seqRegressed = FALSE
    /\ wdFalseWorking = FALSE

\* ---------------------------------------------------------------------------
\* Injector actions (internal/app/inject.go & internal/core/inject.go)
\* ---------------------------------------------------------------------------

\* Step 1 of clearLeftover -> eraseIfOurs — internal/app/inject.go:404-446 (CaptureVT + OursInBox).
\* If OursInBox matches, transitions to erase_leftover; SendKeys("ctrl+u") is a separate Rex RPC.
\* A box that may still hold the doorbell but is not OursInBox (oursAmbiguous) is left alone with
\* its Pending kept, and inject goes on to assessActivity (inject.go:416-418, 215).
\* Otherwise leaves the box untouched and clears Pending.
InjClearLeftoverCapture ==
    /\ AmqCallsInjector
    /\ pending
    /\ CASE box = "ours" /\ ~oursAmbiguous ->
           /\ injPC' = "erase_leftover"
           /\ UNCHANGED <<pending>>
         [] box = "ours" /\ oursAmbiguous ->
           /\ injPC' = "assess"
           /\ UNCHANGED <<pending>>
         [] OTHER ->
           /\ pending' = FALSE
           /\ UNCHANGED <<injPC>>
    /\ UNCHANGED <<
        profile, doorbellFits, amqTerminal, oursAmbiguous, oscMode, role, unread, box, oscWorking, oscNewerThanTurn, oscBackground,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        preTurnSeq, preOSCWorking, preOSCReports, empties, sawOurs,
        lastOutcome, lastCode, stuckElapsed, wdReported, faultsLeft,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* Step 2 of eraseIfOurs (shared by clearLeftover and confirm-timeout) — internal/app/inject.go:447 (SendKeys("ctrl+u")).
\* Derives erasedUserDraft directly from the actual terminal box when ctrl+u arrives.
InjEraseSendKeys ==
    /\ injPC \in {"erase_leftover", "erase_timeout"}
    /\ erasedUserDraft' = (erasedUserDraft \/ box = "user_draft")
    /\ box' = IF box \in {"ours", "user_draft"} THEN "empty" ELSE box
    /\ oursAmbiguous' = IF box \in {"ours", "user_draft"} THEN FALSE ELSE oursAmbiguous
    /\ injPC' = IF injPC = "erase_leftover" THEN "verify_erase_leftover" ELSE "verify_erase_timeout"
    /\ UNCHANGED <<
        profile, doorbellFits, amqTerminal, oscMode, role, unread, oscWorking, oscNewerThanTurn, oscBackground,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending, preTurnSeq, preOSCWorking, preOSCReports, empties, sawOurs,
        lastOutcome, lastCode, stuckElapsed, wdReported, faultsLeft,
        falseAccepted, seqRegressed, wdFalseWorking
       >>

\* Step 2 failure — internal/app/inject.go:447-449 (SendKeys fails -> rex_error, Pending kept).
InjEraseSendKeysFail ==
    /\ faultsLeft > 0
    /\ injPC \in {"erase_leftover", "erase_timeout"}
    /\ faultsLeft' = faultsLeft - 1
    /\ injPC' = "idle"
    /\ ResetConfirmLocals
    /\ RecordOutcome("deferred", "rex_error")
    /\ UNCHANGED <<
        profile, doorbellFits, amqTerminal, oursAmbiguous, oscMode, role, unread, box, oscWorking, oscNewerThanTurn, oscBackground,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending, wdReported,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* Step 3 of eraseIfOurs — internal/app/inject.go:453-460, 419, 559 (CaptureVT verification + ClearPending).
\* Only clears Pending if detect's Verdict.Box == BoxEmpty; otherwise returns deferred/cleanup_unverified with Pending kept.
InjEraseVerify ==
    /\ injPC \in {"verify_erase_leftover", "verify_erase_timeout"}
    /\ IF box = "empty" THEN
           /\ pending' = FALSE
           /\ injPC' = "idle"
           /\ ResetConfirmLocals
           /\ IF injPC = "verify_erase_timeout" THEN
                  RecordOutcome("deferred", "not_submitted")
              ELSE
                  UNCHANGED <<lastOutcome, lastCode, stuckElapsed>>
       ELSE
           \* Box did not empty (e.g. user typed again before verify): keep Pending, defer cleanup_unverified
           /\ injPC' = "idle"
           /\ ResetConfirmLocals
           /\ RecordOutcome("deferred", "cleanup_unverified")
           /\ UNCHANGED <<pending>>
    /\ UNCHANGED <<
        profile, doorbellFits, amqTerminal, oursAmbiguous, oscMode, role, unread, box, oscWorking, oscNewerThanTurn, oscBackground,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        wdReported, faultsLeft,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* Step 3 failure A — internal/app/inject.go:453-456, 540-542 (CaptureVT RPC fails during erase verify -> rex_error, Pending kept).
InjEraseVerifyCaptureFail ==
    /\ faultsLeft > 0
    /\ injPC \in {"verify_erase_leftover", "verify_erase_timeout"}
    /\ faultsLeft' = faultsLeft - 1
    /\ injPC' = "idle"
    /\ ResetConfirmLocals
    /\ RecordOutcome("deferred", "rex_error")
    /\ UNCHANGED <<
        profile, doorbellFits, amqTerminal, oursAmbiguous, oscMode, role, unread, box, oscWorking, oscNewerThanTurn, oscBackground,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending, wdReported,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* Step 3 failure B — internal/app/inject.go:450-452 (sleep wait interrupted by ctx.Done() -> cleanup_unverified, Pending kept).
InjEraseVerifyInterrupted ==
    /\ faultsLeft > 0
    /\ injPC \in {"verify_erase_leftover", "verify_erase_timeout"}
    /\ faultsLeft' = faultsLeft - 1
    /\ injPC' = "idle"
    /\ ResetConfirmLocals
    /\ RecordOutcome("deferred", "cleanup_unverified")
    /\ UNCHANGED <<
        profile, doorbellFits, amqTerminal, oursAmbiguous, oscMode, role, unread, box, oscWorking, oscNewerThanTurn, oscBackground,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending, wdReported,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* internal/app/inject.go:215-228 (assessActivity(FullScreen) + DecideWrite; captures baseline before admit).
\* Runs on a fresh attempt with no Pending, or right after clearLeftover kept an ambiguous
\* doorbell's Pending (injPC = "assess"), in which case the same inject call goes on whatever
\* the mailbox did meanwhile.
InjAssessReady ==
    /\ \/ /\ AmqCallsInjector
          /\ ~pending
          /\ ~Resolved
       \/ injPC = "assess"
    /\ LET act == AssessActivity IN
       IF ~DecideWriteOK(act, box) THEN
           /\ RecordOutcome("deferred", DecideWriteCode(act, box))
           /\ injPC' = "idle"
           /\ UNCHANGED <<preTurnSeq, preOSCWorking, preOSCReports>>
       ELSE
           /\ preTurnSeq' = EffectiveTurnSeq
           /\ preOSCWorking' = OSCTurnWorking
           /\ preOSCReports' = OSCReports
           /\ injPC' = "admit"
           /\ UNCHANGED <<lastOutcome, lastCode, stuckElapsed>>
    /\ UNCHANGED <<
        profile, doorbellFits, amqTerminal, oursAmbiguous, oscMode, role, unread, box, oscWorking, oscNewerThanTurn, oscBackground,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending, empties, sawOurs, wdReported, faultsLeft,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* internal/app/inject.go:229-255 (admitMailWithHeld + intersectUnread + wakeEligible finds 0 wake-eligible unread -> Accepted/nothing_unread with NO Pending and NO PTY write)
InjAdmitEmpty ==
    /\ injPC = "admit"
    /\ ~unread
    /\ falseAccepted' = (falseAccepted \/ box = "ours")
    /\ injPC' = "idle"
    /\ ResetConfirmLocals
    /\ RecordOutcome("accepted", "nothing_unread")
    /\ UNCHANGED <<
        profile, doorbellFits, amqTerminal, oursAmbiguous, oscMode, role, unread, box, oscWorking, oscNewerThanTurn, oscBackground,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending, wdReported, faultsLeft,
        erasedUserDraft, seqRegressed, wdFalseWorking
       >>

\* internal/app/inject.go:229-247 (admitMailWithHeld fails reading inbox -> Deferred/inbox_unreadable, or any held waking reminder settling -> Deferred/reminder_settling even in mixed cohorts, with NO Pending and NO PTY write)
InjAdmitFail ==
    /\ faultsLeft > 0
    /\ injPC = "admit"
    /\ faultsLeft' = faultsLeft - 1
    /\ injPC' = "idle"
    /\ ResetConfirmLocals
    /\ RecordOutcome("deferred", "inbox_unreadable")
    /\ UNCHANGED <<
        profile, doorbellFits, amqTerminal, oursAmbiguous, oscMode, role, unread, box, oscWorking, oscNewerThanTurn, oscBackground,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending, wdReported,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* internal/app/inject.go:229-265 (admitMailWithHeld + wakeEligible returns non-empty wake-eligible IDs;
\* core.Doorbell, a pure function of the cohort and the drain command, renders the text before SetPending).
\* When no form fits DoorbellMax (internal/core/mail_sentence.go:174-184; invalid_doorbell has the
\* same shape) the attempt is Failed/doorbell_too_wide: nothing typed, no Pending, mail left unread.
\* Concurrent MailboxDrain may still drain the mailbox while injPC = "set_pending".
InjAdmitNonEmpty ==
    /\ injPC = "admit"
    /\ unread
    /\ IF doorbellFits THEN
           /\ injPC' = "set_pending"
           /\ UNCHANGED <<preTurnSeq, preOSCWorking, preOSCReports, empties, sawOurs, lastOutcome, lastCode, stuckElapsed>>
       ELSE
           /\ injPC' = "idle"
           /\ ResetConfirmLocals
           /\ RecordOutcome("failed", "doorbell_too_wide")
    /\ amqTerminal' = (amqTerminal \/ ~doorbellFits)
    /\ UNCHANGED <<
        profile, doorbellFits, oursAmbiguous, oscMode, role, unread, box, oscWorking, oscNewerThanTurn, oscBackground,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending, wdReported, faultsLeft,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* internal/app/inject.go:268-270 (Store.SetPending succeeds -> Pending recorded before write-boundary check)
InjSetPending ==
    /\ injPC = "set_pending"
    /\ pending' = TRUE
    /\ injPC' = "pre_write"
    /\ UNCHANGED <<
        profile, doorbellFits, amqTerminal, oursAmbiguous, oscMode, role, unread, box, oscWorking, oscNewerThanTurn, oscBackground,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        preTurnSeq, preOSCWorking, preOSCReports, empties, sawOurs,
        lastOutcome, lastCode, stuckElapsed, wdReported, faultsLeft,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* internal/app/inject.go:268-270 (Store.SetPending fails -> Deferred/state_unwritable with NO Pending and NO PTY write)
InjSetPendingFail ==
    /\ faultsLeft > 0
    /\ injPC = "set_pending"
    /\ faultsLeft' = faultsLeft - 1
    /\ injPC' = "idle"
    /\ ResetConfirmLocals
    /\ RecordOutcome("deferred", "state_unwritable")
    /\ UNCHANGED <<
        profile, doorbellFits, amqTerminal, oursAmbiguous, oscMode, role, unread, box, oscWorking, oscNewerThanTurn, oscBackground,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending, wdReported,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* internal/app/inject.go:275-302 (write-boundary re-check aborts before typing)
InjWriteBoundaryAbort ==
    /\ injPC = "pre_write"
    /\ LET act == AssessActivity IN
       /\ (act \in {"in_turn_backed", "in_turn_unbacked"} \/ EffectiveTurnSeq > preTurnSeq)
       /\ pending' = FALSE
       /\ injPC' = "idle"
       /\ ResetConfirmLocals
       /\ RecordOutcome("deferred", IF act = "in_turn_unbacked" THEN "working_unconfirmed" ELSE "agent_working")
    /\ UNCHANGED <<
        profile, doorbellFits, amqTerminal, oursAmbiguous, oscMode, role, unread, box, oscWorking, oscNewerThanTurn, oscBackground,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        wdReported, faultsLeft,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* internal/app/inject.go:291-298 (the write-boundary re-check): it sees no turn and refreshes the edge baseline.
\* The look and Rex.Write are separate Rex calls, so a turn can start between them (injPC = "write").
InjWriteBoundaryReady ==
    /\ injPC = "pre_write"
    /\ LET act == AssessActivity IN
       /\ ~(act \in {"in_turn_backed", "in_turn_unbacked"} \/ EffectiveTurnSeq > preTurnSeq)
       /\ preTurnSeq' = EffectiveTurnSeq
       /\ preOSCWorking' = OSCTurnWorking
       /\ preOSCReports' = OSCReports
       /\ injPC' = "write"
    /\ UNCHANGED <<
        profile, doorbellFits, amqTerminal, oursAmbiguous, oscMode, role, unread, box, oscWorking, oscNewerThanTurn, oscBackground,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending, empties, sawOurs, lastOutcome, lastCode, stuckElapsed,
        wdReported, faultsLeft,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* internal/app/inject.go:276-286, 299-302. The re-check's status read fails, or finds no status where the first look found one. Claude types nothing.
\* The others decide on the turn ledger alone and keep the first look's baseline; a ledger that already said
\* working at the first look (healed there by the status) does not stop them, so that case may go either way.
InjWriteBoundaryReadFail ==
    /\ faultsLeft > 0
    /\ injPC = "pre_write"
    /\ faultsLeft' = faultsLeft - 1
    /\ \/ /\ profile = "claude" \/ EffectiveTurnSeq > preTurnSeq \/ turnPhase = "working"
          /\ pending' = FALSE
          /\ injPC' = "idle"
          /\ ResetConfirmLocals
          /\ RecordOutcome("deferred", IF profile = "claude" THEN "rex_error" ELSE "agent_working")
       \/ /\ profile /= "claude"
          /\ EffectiveTurnSeq <= preTurnSeq
          /\ injPC' = "write"
          /\ UNCHANGED <<pending, preTurnSeq, preOSCWorking, preOSCReports, empties, sawOurs, lastOutcome, lastCode, stuckElapsed>>
    /\ UNCHANGED <<
        profile, doorbellFits, amqTerminal, oursAmbiguous, oscMode, role, unread, box, oscWorking, oscNewerThanTurn, oscBackground,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        wdReported,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* internal/app/inject.go:303-305 (Rex.Write: bracketed paste + \r).
\* Whether the renderer wraps the doorbell where OursInBox cannot hold is the pane's (AmbiguousWraps).
InjWriteDoorbell ==
    /\ injPC = "write"
    /\ box' = "ours"
    /\ oursAmbiguous' \in AmbiguousWraps
    /\ injPC' = "confirming"
    /\ empties' = 0
    /\ sawOurs' = FALSE
    /\ UNCHANGED <<
        profile, doorbellFits, amqTerminal, oscMode, role, unread, oscWorking, oscNewerThanTurn, oscBackground,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending, preTurnSeq, preOSCWorking, preOSCReports, lastOutcome, lastCode, stuckElapsed,
        wdReported, faultsLeft,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* internal/app/inject.go:305-307 (Rex.Write fails -> rex_error, Pending kept)
InjWriteDoorbellFail ==
    /\ faultsLeft > 0
    /\ injPC = "write"
    /\ faultsLeft' = faultsLeft - 1
    /\ injPC' = "idle"
    /\ ResetConfirmLocals
    /\ RecordOutcome("deferred", "rex_error")
    /\ UNCHANGED <<
        profile, doorbellFits, amqTerminal, oursAmbiguous, oscMode, role, unread, box, oscWorking, oscNewerThanTurn, oscBackground,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending, wdReported,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* internal/app/inject.go:487-502 (confirm poll branch 1: causal hook turn-ledger edge + live surface fence;
\* the fence reads MayHoldDoorbell, so an ambiguous "ours" holds it off like an unambiguous one)
InjConfirmPollTurnSeq ==
    /\ injPC = "confirming"
    /\ EffectiveTurnSeq > preTurnSeq
    /\ IF box = "ours" THEN
           /\ ~sawOurs
           /\ sawOurs' = TRUE
           /\ UNCHANGED <<pending, injPC, preTurnSeq, preOSCWorking, preOSCReports, empties, lastOutcome, lastCode, stuckElapsed, falseAccepted>>
       ELSE
           /\ falseAccepted' = (falseAccepted \/ box = "ours")
           /\ pending' = FALSE
           /\ injPC' = "idle"
           /\ ResetConfirmLocals
           /\ RecordOutcome("accepted", "none")
    /\ UNCHANGED <<
        profile, doorbellFits, amqTerminal, oursAmbiguous, oscMode, role, unread, box, oscWorking, oscNewerThanTurn, oscBackground,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        wdReported, faultsLeft,
        erasedUserDraft, seqRegressed, wdFalseWorking
       >>

\* internal/app/inject.go:503-518 (confirm poll branch 2: causal OSC rising edge + live surface fence on MayHoldDoorbell)
InjConfirmPollOSCRise ==
    /\ injPC = "confirming"
    /\ OSCPresent /\ OSCTurnWorking /\ ~preOSCWorking
    /\ IF box = "ours" THEN
           /\ ~sawOurs
           /\ sawOurs' = TRUE
           /\ UNCHANGED <<pending, injPC, preTurnSeq, preOSCWorking, preOSCReports, empties, lastOutcome, lastCode, stuckElapsed, falseAccepted>>
       ELSE
           /\ falseAccepted' = (falseAccepted \/ box = "ours")
           /\ pending' = FALSE
           /\ injPC' = "idle"
           /\ ResetConfirmLocals
           /\ RecordOutcome("accepted", "none")
    /\ UNCHANGED <<
        profile, doorbellFits, amqTerminal, oursAmbiguous, oscMode, role, unread, box, oscWorking, oscNewerThanTurn, oscBackground,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        wdReported, faultsLeft,
        erasedUserDraft, seqRegressed, wdFalseWorking
       >>

\* internal/app/inject.go:519-528 (confirm poll branch 3: two-empty-box fallback when ~PreOSCReports or PreOSCWorking)
InjConfirmPollEmptyBox ==
    /\ injPC = "confirming"
    /\ (~preOSCReports \/ preOSCWorking)
    /\ box = "empty"
    /\ IF empties = 0 THEN
           /\ empties' = 1
           /\ UNCHANGED <<pending, injPC, preTurnSeq, preOSCWorking, preOSCReports, sawOurs, lastOutcome, lastCode, stuckElapsed, falseAccepted>>
       ELSE IF empties = 1 /\ ~sawOurs THEN
           /\ falseAccepted' = (falseAccepted \/ box = "ours")
           /\ pending' = FALSE
           /\ injPC' = "idle"
           /\ ResetConfirmLocals
           /\ RecordOutcome("accepted", "box_emptied")
       ELSE
           /\ empties < 2
           /\ empties' = 2
           /\ UNCHANGED <<pending, injPC, preTurnSeq, preOSCWorking, preOSCReports, sawOurs, lastOutcome, lastCode, stuckElapsed, falseAccepted>>
    /\ UNCHANGED <<
        profile, doorbellFits, amqTerminal, oursAmbiguous, oscMode, role, unread, box, oscWorking, oscNewerThanTurn, oscBackground,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        wdReported, faultsLeft,
        erasedUserDraft, seqRegressed, wdFalseWorking
       >>

\* internal/app/inject.go:530-560 & internal/core/inject.go:217-240 (confirm timeout -> live capture -> DecideConfirm).
\* If box = "ours" with OursInBox (ClearOurText), enters pre_erase_timeout where eraseIfOurs re-verifies
\* immediately before ctrl+u. If it is ours only by MayHoldDoorbell (KeepPending), the attempt is
\* not_submitted, nothing is erased, and Pending stays (inject.go:555-557).
InjConfirmTimeoutCapture ==
    /\ injPC = "confirming"
    /\ ~(EffectiveTurnSeq > preTurnSeq /\ box /= "ours")
    /\ ~(OSCPresent /\ OSCTurnWorking /\ ~preOSCWorking /\ box /= "ours")
    /\ ~((~preOSCReports \/ preOSCWorking) /\ box = "empty" /\ empties < 2)
    /\ CASE box = "ours" /\ ~oursAmbiguous ->
            \* DecideConfirm -> ClearOurText; enters eraseIfOurs fresh pre-erase capture (inject.go:539-540)
            /\ injPC' = "pre_erase_timeout"
            /\ ResetConfirmLocals
            /\ UNCHANGED <<pending, lastOutcome, lastCode, stuckElapsed, falseAccepted>>
         [] box = "ours" /\ oursAmbiguous ->
            \* DecideConfirm -> not_submitted + KeepPending: left in the box, record kept
            /\ injPC' = "idle"
            /\ ResetConfirmLocals
            /\ RecordOutcome("deferred", "not_submitted")
            /\ UNCHANGED <<pending, falseAccepted>>
         [] ((~preOSCReports \/ preOSCWorking) /\ empties = 2) ->
            /\ falseAccepted' = (falseAccepted \/ box = "ours")
            /\ pending' = FALSE
            /\ injPC' = "idle"
            /\ ResetConfirmLocals
            /\ RecordOutcome("accepted", "box_emptied")
         [] box = "user_draft" ->
            \* DecideConfirm -> Deferred/draft_in_box + NoCleanup (never schedules erase!)
            /\ pending' = FALSE
            /\ injPC' = "idle"
            /\ ResetConfirmLocals
            /\ RecordOutcome("deferred", "draft_in_box")
            /\ UNCHANGED <<falseAccepted>>
         [] OTHER ->
            /\ pending' = FALSE
            /\ injPC' = "idle"
            /\ ResetConfirmLocals
            /\ RecordOutcome("deferred", "unconfirmed")
            /\ UNCHANGED <<falseAccepted>>
    /\ UNCHANGED <<
        profile, doorbellFits, amqTerminal, oursAmbiguous, oscMode, role, unread, box, oscWorking, oscNewerThanTurn, oscBackground,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        wdReported, faultsLeft,
        erasedUserDraft, seqRegressed, wdFalseWorking
       >>

\* internal/app/inject.go:440-446, 539-560 (eraseIfOurs immediate pre-erase CaptureVT + OursInBox).
\* If box still holds ours, proceeds directly to SendKeys("ctrl+u"); if the user typed a draft
\* or the box emptied since InjConfirmTimeoutCapture, aborts with zero keystrokes and re-classifies
\* conservatively (EmptiedTwice cleared) before dropping Pending; a box ours only by
\* MayHoldDoorbell re-classifies to KeepPending (not_submitted, Pending kept).
InjPreEraseTimeoutCapture ==
    /\ injPC = "pre_erase_timeout"
    /\ CASE box = "ours" /\ ~oursAmbiguous ->
            /\ injPC' = "erase_timeout"
            /\ UNCHANGED <<pending, lastOutcome, lastCode, stuckElapsed>>
         [] box = "ours" /\ oursAmbiguous ->
            /\ injPC' = "idle"
            /\ RecordOutcome("deferred", "not_submitted")
            /\ UNCHANGED <<pending>>
         [] box = "user_draft" ->
            /\ pending' = FALSE
            /\ injPC' = "idle"
            /\ RecordOutcome("deferred", "draft_in_box")
         [] OTHER ->
            /\ pending' = FALSE
            /\ injPC' = "idle"
            /\ RecordOutcome("deferred", "unconfirmed")
    /\ UNCHANGED <<
        profile, doorbellFits, amqTerminal, oursAmbiguous, oscMode, role, unread, box, oscWorking, oscNewerThanTurn, oscBackground,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        preTurnSeq, preOSCWorking, preOSCReports, empties, sawOurs,
        wdReported, faultsLeft,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* internal/app/inject.go:440-443 (eraseIfOurs pre-erase CaptureVT fails -> rex_error, Pending retained)
InjPreEraseTimeoutCaptureFail ==
    /\ faultsLeft > 0
    /\ injPC = "pre_erase_timeout"
    /\ faultsLeft' = faultsLeft - 1
    /\ injPC' = "idle"
    /\ ResetConfirmLocals
    /\ RecordOutcome("deferred", "rex_error")
    /\ UNCHANGED <<
        profile, doorbellFits, amqTerminal, oursAmbiguous, oscMode, role, unread, box, oscWorking, oscNewerThanTurn, oscBackground,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending, wdReported,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* internal/app/inject.go:530-534 (confirm final CaptureVT fails -> rex_error, Pending retained)
InjConfirmCaptureFail ==
    /\ faultsLeft > 0
    /\ injPC = "confirming"
    /\ faultsLeft' = faultsLeft - 1
    /\ injPC' = "idle"
    /\ ResetConfirmLocals
    /\ RecordOutcome("deferred", "rex_error")
    /\ UNCHANGED <<
        profile, doorbellFits, amqTerminal, oursAmbiguous, oscMode, role, unread, box, oscWorking, oscNewerThanTurn, oscBackground,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending, wdReported,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* Injector process crashes mid-flight after SetPending (or mid-erase): a panic (exit 1 with no
\* progress marker, cmd/corex/main.go:57-66), a kill, or amq's --inject-timeout. It records no
\* inject history. Pending stays TRUE on disk for the next attempt's clearLeftover, if one comes:
\* - "wake_restart": the amq wake dies with it and is restarted; a new wake holds no terminal
\*   cohort (amq internal/cli/wake.go terminalInjectorCohort is in memory) and re-announces.
\* - "injector_only": amq sees a marker-less non-zero exit or its timeout, a failed outcome,
\*   and holds the cohort terminal (AmqCallsInjector).
InjCrash ==
    /\ faultsLeft > 0
    /\ injPC \in {"pre_write", "write", "confirming", "pre_erase_timeout", "erase_leftover", "verify_erase_leftover", "erase_timeout", "verify_erase_timeout"}
    /\ faultsLeft' = faultsLeft - 1
    /\ injPC' = "idle"
    /\ ResetConfirmLocals
    /\ \E kind \in CrashKinds : amqTerminal' = (kind = "injector_only")
    /\ UNCHANGED <<
        profile, doorbellFits, oursAmbiguous, oscMode, role, unread, box, oscWorking, oscNewerThanTurn, oscBackground,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending, lastOutcome, lastCode, stuckElapsed, wdReported,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* ---------------------------------------------------------------------------
\* Harness, Mailbox, Hook Turn Ledger, PaneTitle CAS, and User actions
\* ---------------------------------------------------------------------------

\* Concurrent mailbox drain (e.g. agent ran `mail drain` in-band before or during Inject)
MailboxDrain ==
    /\ AllowDrain
    /\ unread
    /\ ~Resolved
    /\ unread' = FALSE
    /\ UNCHANGED <<
        profile, doorbellFits, amqTerminal, oursAmbiguous, oscMode, role, box, oscWorking, oscNewerThanTurn, oscBackground,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending, injPC, preTurnSeq, preOSCWorking, preOSCReports, empties, sawOurs,
        lastOutcome, lastCode, stuckElapsed, wdReported, faultsLeft,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* Harness processes \r on our doorbell: input box empties (and normal OSC rises to working)
AgentSubmitDoorbell ==
    /\ box = "ours"
    /\ box' = "empty"
    /\ oursAmbiguous' = FALSE
    /\ oscWorking' = IF oscMode = "normal" THEN TRUE ELSE oscWorking
    /\ oscNewerThanTurn' = IF oscMode = "normal" THEN TRUE ELSE oscNewerThanTurn
    /\ oscBackground' = IF oscMode = "normal" THEN FALSE ELSE oscBackground
    /\ UNCHANGED <<
        profile, doorbellFits, amqTerminal, oscMode, role, unread,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending, injPC, preTurnSeq, preOSCWorking, preOSCReports, empties, sawOurs,
        lastOutcome, lastCode, stuckElapsed, wdReported, faultsLeft,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* internal/app/hook.go:364-372, 462-501 & internal/store/turn.go:74-90 (recordTurn TurnWorking, new turn)
\* Explicit turn open (EventPrompt / PreInvocation#0, or transitioning from absent/stale_inc/idle -> working): increments Seq.
\* Also internal/app/stopgate.go:326-335 (a Claude lead's Stop that corex blocks, on a ledger of another
\* incarnation or none) and stopgate.go:148-200 (stampHandBack on such a ledger): Seq + 1, TurnWorking, At = now.
HookOpenTurn ==
    /\ ~Resolved
    /\ turnSeq < MaxSeq
    /\ LET nextSeq == turnSeq + 1 IN
       /\ seqRegressed' = (seqRegressed \/ (turnPhase \in {"working", "idle"} /\ nextSeq < turnSeq))
       /\ turnSeq' = nextSeq
       /\ turnPhase' = "working"
       /\ turnQuietStale' = FALSE
       /\ oscNewerThanTurn' = FALSE
       /\ oscWorking' = IF oscMode = "normal" THEN TRUE ELSE oscWorking
       /\ oscBackground' = IF oscMode = "normal" THEN FALSE ELSE oscBackground
    /\ UNCHANGED <<
        profile, doorbellFits, amqTerminal, oursAmbiguous, oscMode, role, unread, box, pendingHealSeq,
        pending, injPC, preTurnSeq, preOSCWorking, preOSCReports, empties, sawOurs,
        lastOutcome, lastCode, stuckElapsed, wdReported, faultsLeft,
        erasedUserDraft, falseAccepted, wdFalseWorking
       >>

\* internal/app/hook.go:373-375, 462-501 (recordTurn TurnWorking with forceNewTurn=false, e.g. EventPostTool)
\* Same-sequence liveness refresh: preserves Seq (works even at turnSeq = MaxSeq, does NOT create a TurnSeq
\* confirmation edge) and refreshes At (clears turnQuietStale and oscNewerThanTurn).
HookWorkingHeartbeat ==
    /\ ~Resolved
    /\ faultsLeft > 0
    /\ turnPhase = "working"
    /\ (turnQuietStale \/ oscNewerThanTurn)
    /\ faultsLeft' = faultsLeft - 1
    /\ turnQuietStale' = FALSE
    /\ oscNewerThanTurn' = FALSE
    /\ UNCHANGED <<
        profile, doorbellFits, amqTerminal, oursAmbiguous, oscMode, role, unread, box, oscWorking, oscBackground,
        turnPhase, turnSeq, pendingHealSeq,
        pending, injPC, preTurnSeq, preOSCWorking, preOSCReports, empties, sawOurs,
        lastOutcome, lastCode, stuckElapsed, wdReported,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* internal/app/hook.go:117-145, 414-420, 447-453 (Stop / StopFailure / Settle without continuation writes TurnIdle)
\* and internal/app/stopgate.go:272-295, 323-381 (a Claude Stop corex does not block settles TurnIdle, Seq kept).
HookStopSettled ==
    /\ ~Resolved
    /\ turnPhase = "working"
    /\ turnPhase' = "idle"
    /\ turnQuietStale' = FALSE
    /\ oscNewerThanTurn' = FALSE
    \* A claude that leaves commands running keeps the turn's working status, now older than the ledger,
    \* until OSCBackgroundWork.
    /\ oscWorking' \in CASE oscMode = "normal" /\ profile = "claude" -> {FALSE, oscWorking}
                          [] oscMode = "normal" -> {FALSE}
                          [] OTHER -> {oscWorking}
    /\ oscBackground' = IF oscMode = "normal" THEN FALSE ELSE oscBackground
    /\ UNCHANGED <<
        profile, doorbellFits, amqTerminal, oursAmbiguous, oscMode, role, unread, box, turnSeq, pendingHealSeq,
        pending, injPC, preTurnSeq, preOSCWorking, preOSCReports, empties, sawOurs,
        lastOutcome, lastCode, stuckElapsed, wdReported, faultsLeft,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* internal/app/title.go:145-184 (PaneTitle agy idle callback for any conversation the process runs
\* (agent.runsAs) captures initial.Seq before CAS; the model has one conversation)
PaneTitleObserveWorking ==
    /\ AllowPaneTitle
    /\ ~Resolved
    /\ profile = "agy"
    /\ turnPhase = "working"
    /\ pendingHealSeq = 0
    /\ pendingHealSeq' = turnSeq
    /\ UNCHANGED <<
        profile, doorbellFits, amqTerminal, oursAmbiguous, oscMode, role, unread, box, oscWorking, oscNewerThanTurn, oscBackground,
        turnPhase, turnSeq, turnQuietStale,
        pending, injPC, preTurnSeq, preOSCWorking, preOSCReports, empties, sawOurs,
        lastOutcome, lastCode, stuckElapsed, wdReported, faultsLeft,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* internal/app/title.go:187-208 & internal/store/turn.go:74-90 (healTurnIdleCAS)
\* Succeeds iff prev.Phase == TurnWorking /\ prev.Seq == expectedSeq; stale callback is a no-op.
PaneTitleHealIdleCAS ==
    /\ AllowPaneTitle
    /\ ~Resolved
    /\ pendingHealSeq > 0
    /\ pendingHealSeq' = 0
    /\ IF turnPhase = "working" /\ turnSeq = pendingHealSeq THEN
           /\ turnPhase' = "idle"
           /\ turnQuietStale' = FALSE
       ELSE
           /\ UNCHANGED <<turnPhase, turnQuietStale>>
    /\ UNCHANGED <<
        profile, doorbellFits, amqTerminal, oursAmbiguous, oscMode, role, unread, box, oscWorking, oscNewerThanTurn, oscBackground,
        turnSeq, pending, injPC, preTurnSeq, preOSCWorking, preOSCReports, empties, sawOurs,
        lastOutcome, lastCode, stuckElapsed, wdReported, faultsLeft,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* internal/core/activity.go:213-218 (TurnWorking quiet >= Profile.MaxQuiet degrades to stale_quiet)
QuietTimeoutMaxQuiet ==
    /\ turnPhase = "working"
    /\ ~turnQuietStale
    /\ ~Resolved
    /\ turnQuietStale' = TRUE
    /\ UNCHANGED <<
        profile, doorbellFits, amqTerminal, oursAmbiguous, oscMode, role, unread, box, oscWorking, oscNewerThanTurn, oscBackground,
        turnPhase, turnSeq, pendingHealSeq,
        pending, injPC, preTurnSeq, preOSCWorking, preOSCReports, empties, sawOurs,
        lastOutcome, lastCode, stuckElapsed, wdReported, faultsLeft,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* User types an unsent draft when box is empty or replaces/edits our doorbell.
\* Always allowed during pre_erase_timeout (proving eraseIfOurs aborts without ctrl+u).
\* When AllowUserEditDuringErase = TRUE, also allowed across the external Rex RPC gap
\* between eraseIfOurs's CaptureVT returning and SendKeys("ctrl+u") arriving.
UserTypesDraft ==
    /\ ~Resolved
    /\ faultsLeft > 0
    /\ injPC \in (
        IF AllowUserEditDuringErase THEN
            {"idle", "assess", "admit", "set_pending", "confirming", "pre_erase_timeout", "erase_leftover", "erase_timeout", "verify_erase_leftover", "verify_erase_timeout"}
        ELSE
            {"idle", "assess", "admit", "set_pending", "confirming", "pre_erase_timeout"}
       )
    /\ box \in {"empty", "ours"}
    /\ faultsLeft' = faultsLeft - 1
    /\ box' = "user_draft"
    /\ oursAmbiguous' = FALSE
    /\ empties' = 0
    /\ UNCHANGED <<
        profile, doorbellFits, amqTerminal, oscMode, role, unread, oscWorking, oscNewerThanTurn, oscBackground,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending, injPC, preTurnSeq, preOSCWorking, preOSCReports, sawOurs,
        lastOutcome, lastCode, stuckElapsed, wdReported,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* Claude Code, about 40 ms after a Stop hook that did not block returned, with commands of the turn still
\* running: the status stays working and gains the message "<n> shell still running"
\* (internal/app/testdata/claude-status).
OSCBackgroundWork ==
    /\ ~Resolved
    /\ oscMode = "normal"
    /\ profile = "claude"
    /\ turnPhase = "idle"
    /\ OSCTurnWorking
    /\ ~oscNewerThanTurn
    /\ oscBackground' = TRUE
    /\ oscNewerThanTurn' = TRUE
    /\ UNCHANGED <<
        profile, doorbellFits, amqTerminal, oursAmbiguous, oscMode, role, unread, box, oscWorking,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending, injPC, preTurnSeq, preOSCWorking, preOSCReports, empties, sawOurs,
        lastOutcome, lastCode, stuckElapsed, wdReported, faultsLeft,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* Normal OSC 7501 status transitions (disabled when oscMode = "frozen_working" or "absent").
\* A turn that starts over background work clears its message, about 30 ms before its first hook begins.
OSCRiseNormal ==
    /\ ~Resolved
    /\ oscMode = "normal"
    /\ faultsLeft > 0
    /\ ~OSCTurnWorking
    /\ faultsLeft' = faultsLeft - 1
    /\ oscWorking' = TRUE
    /\ oscNewerThanTurn' = TRUE
    /\ oscBackground' = FALSE
    /\ UNCHANGED <<
        profile, doorbellFits, amqTerminal, oursAmbiguous, oscMode, role, unread, box,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending, injPC, preTurnSeq, preOSCWorking, preOSCReports, empties, sawOurs,
        lastOutcome, lastCode, stuckElapsed, wdReported,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

OSCHealIdleNormal ==
    /\ ~Resolved
    /\ oscMode = "normal"
    /\ faultsLeft > 0
    /\ oscWorking
    /\ faultsLeft' = faultsLeft - 1
    /\ oscWorking' = FALSE
    /\ oscNewerThanTurn' = TRUE
    /\ oscBackground' = FALSE
    /\ UNCHANGED <<
        profile, doorbellFits, amqTerminal, oursAmbiguous, oscMode, role, unread, box,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending, injPC, preTurnSeq, preOSCWorking, preOSCReports, empties, sawOurs,
        lastOutcome, lastCode, stuckElapsed, wdReported,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* ---------------------------------------------------------------------------
\* Watchdog & clock actions (internal/core/watchdog.go, internal/app/watchdog.go)
\* ---------------------------------------------------------------------------

\* Clock advances >= core.StuckFor (30s) during an active deferral streak
ClockAdvanceStuckFor ==
    /\ unread
    /\ lastOutcome = "deferred"
    /\ ~stuckElapsed
    /\ ~Resolved
    /\ stuckElapsed' = TRUE
    /\ UNCHANGED <<
        profile, doorbellFits, amqTerminal, oursAmbiguous, oscMode, role, unread, box, oscWorking, oscNewerThanTurn, oscBackground,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending, injPC, preTurnSeq, preOSCWorking, preOSCReports, empties, sawOurs,
        lastOutcome, lastCode, wdReported, faultsLeft,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* internal/app/watchdog.go:44-82, 136-204, 563-589, 651-804 & internal/app/inject.go:75 & internal/core/watchdog.go:64-104
\* Escalates stuck delivery for both supervised non-stealth peers (orchestrator/other-family/desktop)
\* and Stealth/unsupervised roles (desktop + LockHealth Episode dedup from watchdog and Inject).
\* IsStuck reads lastOutcome, the attempt just made; the code reads it from the inject history,
\* which recordInject writes under the ledger lock. Assume: every LockLedger holder does bounded
\* local file I/O only, so that write does not time out; a stalled holder is outside the model.
\* Inject's own unsupervised check still counts an unlogged attempt while its lease holds.
WatchdogReport ==
    /\ WatchdogEligible
    /\ IsStuck
    /\ ~wdReported
    /\ wdFalseWorking' = (wdFalseWorking \/ lastCode = "agent_working")
    /\ wdReported' = TRUE
    /\ UNCHANGED <<
        profile, doorbellFits, amqTerminal, oursAmbiguous, oscMode, role, unread, box, oscWorking, oscNewerThanTurn, oscBackground,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending, injPC, preTurnSeq, preOSCWorking, preOSCReports, empties, sawOurs,
        lastOutcome, lastCode, stuckElapsed, faultsLeft,
        erasedUserDraft, falseAccepted, seqRegressed
       >>

\* internal/app/watchdog.go:581-587, 797-802 (watchdog report sendSystem or PutEpisode fails; retried on next tick)
WatchdogReportFail ==
    /\ WatchdogEligible
    /\ IsStuck
    /\ ~wdReported
    /\ faultsLeft > 0
    /\ faultsLeft' = faultsLeft - 1
    /\ UNCHANGED <<
        profile, doorbellFits, amqTerminal, oursAmbiguous, oscMode, role, unread, box, oscWorking, oscNewerThanTurn, oscBackground,
        turnPhase, turnSeq, turnQuietStale, pendingHealSeq,
        pending, injPC, preTurnSeq, preOSCWorking, preOSCReports, empties, sawOurs,
        lastOutcome, lastCode, stuckElapsed, wdReported,
        erasedUserDraft, falseAccepted, seqRegressed, wdFalseWorking
       >>

\* Terminal stutter action (satisfies NoDeadlock once mail is resolved and injector is idle)
Done ==
    /\ Resolved
    /\ injPC = "idle"
    /\ UNCHANGED vars

\* Terminal-cohort stutter: amq holds the cohort terminal (a doorbell_too_wide refusal, or an
\* injector-only crash) and will not call the injector again for it. When nothing surfaces it,
\* the behaviour stays here, unresolved, so TLC reports the liveness violation rather than a
\* deadlock (FINDINGS.md, Finding 5; a refusal is surfaced by IsStuck since Finding 4's fix).
AmqTerminalStutter ==
    /\ amqTerminal
    /\ ~Resolved
    /\ injPC = "idle"
    /\ UNCHANGED vars

\* Stealth-role stuck stutter (prevents spurious NoDeadlock so TLC reports the true liveness violation)
StealthStuckStutter ==
    /\ ~WatchdogEligible
    /\ IsStuck
    /\ injPC = "idle"
    /\ UNCHANGED vars

\* ---------------------------------------------------------------------------
\* Next-state relation & fairness
\* ---------------------------------------------------------------------------

Next ==
    \/ InjClearLeftoverCapture
    \/ InjEraseSendKeys
    \/ InjEraseSendKeysFail
    \/ InjEraseVerify
    \/ InjEraseVerifyCaptureFail
    \/ InjEraseVerifyInterrupted
    \/ InjAssessReady
    \/ InjAdmitEmpty
    \/ InjAdmitFail
    \/ InjAdmitNonEmpty
    \/ InjSetPending
    \/ InjSetPendingFail
    \/ InjWriteBoundaryAbort
    \/ InjWriteBoundaryReady
    \/ InjWriteBoundaryReadFail
    \/ InjWriteDoorbell
    \/ InjWriteDoorbellFail
    \/ InjConfirmPollTurnSeq
    \/ InjConfirmPollOSCRise
    \/ InjConfirmPollEmptyBox
    \/ InjConfirmTimeoutCapture
    \/ InjPreEraseTimeoutCapture
    \/ InjPreEraseTimeoutCaptureFail
    \/ InjConfirmCaptureFail
    \/ InjCrash
    \/ MailboxDrain
    \/ AgentSubmitDoorbell
    \/ HookOpenTurn
    \/ HookWorkingHeartbeat
    \/ HookStopSettled
    \/ PaneTitleObserveWorking
    \/ PaneTitleHealIdleCAS
    \/ QuietTimeoutMaxQuiet
    \/ UserTypesDraft
    \/ OSCBackgroundWork
    \/ OSCRiseNormal
    \/ OSCHealIdleNormal
    \/ ClockAdvanceStuckFor
    \/ WatchdogReport
    \/ WatchdogReportFail
    \/ Done
    \/ StealthStuckStutter
    \/ AmqTerminalStutter

\* Weak fairness on progress-making protocol steps (retries, erase completion,
\* admission, SetPending, confirm finish, quiet/stuck clocks, and eligible watchdog ticks).
\* MailboxDrain, crashes, capture/storage/report failures, and user edits are NOT fair.
Fairness ==
    /\ WF_vars(InjClearLeftoverCapture)
    /\ WF_vars(InjEraseSendKeys)
    /\ WF_vars(InjEraseVerify)
    /\ WF_vars(InjAssessReady)
    /\ WF_vars(InjAdmitEmpty)
    /\ WF_vars(InjAdmitNonEmpty)
    /\ WF_vars(InjSetPending)
    /\ WF_vars(InjWriteBoundaryAbort)
    /\ WF_vars(InjWriteBoundaryReady)
    /\ WF_vars(InjWriteDoorbell)
    /\ WF_vars(InjConfirmPollTurnSeq)
    /\ WF_vars(InjConfirmPollOSCRise)
    /\ WF_vars(InjConfirmPollEmptyBox)
    /\ WF_vars(InjConfirmTimeoutCapture)
    /\ WF_vars(InjPreEraseTimeoutCapture)
    /\ WF_vars(QuietTimeoutMaxQuiet)
    /\ WF_vars(ClockAdvanceStuckFor)
    /\ WF_vars(WatchdogReport)

Spec == Init /\ [][Next]_vars /\ Fairness

\* ---------------------------------------------------------------------------
\* Safety invariants
\* ---------------------------------------------------------------------------

NeverEraseUserDraft == ~erasedUserDraft

NoFalseAcceptedWhileOursInBox == ~falseAccepted

PendingPreservedWhileOursInBox == (box = "ours") => pending

TurnSeqMonotonic == ~seqRegressed

WatchdogRespectsBackedWorking == ~wdFalseWorking

\* internal/app/inject.go:257-265 & docs/design.md:1536-1541: when no form of the
\* doorbell fits one row, the injector types nothing and records no Pending.
NoDoorbellTypedWhenNoneFits == ~doorbellFits => (box /= "ours" /\ ~pending)

\* Action form of TurnSeqMonotonic, over every writer of the ledger in one step
\* (recordTurn, the Stop gate, stampHandBack, healTurnIdleCAS): Seq never decreases.
TurnSeqNeverDecreases == [][turnSeq' >= turnSeq]_turnSeq

\* internal/app/inject.go:416-418, 440-447 & internal/core/inject.go:217-240: a box that holds our
\* doorbell only by MayHoldDoorbell (not OursInBox) never receives ctrl+u; clearLeftover, the confirm
\* timeout, and the pre-erase recheck all leave it in place with its Pending kept.
NeverEraseAmbiguous == [][~(InjEraseSendKeys /\ box = "ours" /\ oursAmbiguous)]_vars

\* A settled turn whose commands still run leaves the agent at its prompt, so its mail rings.
BackgroundWorkIsAtPrompt ==
    (turnPhase = "idle" /\ oscBackground) => AssessActivity = "at_prompt"

\* A turn whose status rose but whose first hook has not written the ledger yet: working, newer than the
\* settled turn, and no background work.
TurnBeforeItsHook ==
    /\ OSCWorkingIsTurn
    /\ turnPhase = "idle"
    /\ oscWorking /\ ~oscBackground /\ oscNewerThanTurn

\* A turn under way as the terminal and the ledger show it: before its hook, or held open and not quiet.
TurnUnderWay ==
    \/ TurnBeforeItsHook
    \/ /\ OSCWorkingIsTurn
       /\ turnPhase = "working"
       /\ ~turnQuietStale
       /\ (oscWorking \/ ~oscNewerThanTurn)

\* A last look that succeeds never clears a doorbell to be typed while such a turn is under way, and for
\* claude neither does one that fails (codex and pi then trust the ledger alone).
NeverClearedToRingIntoATurn ==
    [][(InjWriteBoundaryReady \/ (profile = "claude" /\ InjWriteBoundaryReadFail /\ injPC' = "write")) => ~TurnUnderWay]_vars

\* No doorbell reaches such a turn. False: a turn can start after the last look and before Rex applies the
\* write (FINDINGS.md, Finding 6). Checked only in DoorbellConfirmUnfencedWrite.cfg, which is expected to fail.
NeverRingIntoATurn ==
    [][InjWriteDoorbell => ~TurnUnderWay]_vars

\* ---------------------------------------------------------------------------
\* Temporal liveness properties
\* ---------------------------------------------------------------------------

\* No permanent silent starvation under frozen OSC working (and in general):
\* every unread mail eventually drains, is legitimately Accepted, or is
\* surfaced by the Watchdog to the orchestrator.
NoSilentStarvationUnderFrozenOSC ==
    []((unread /\ oscMode = "frozen_working") => <>Resolved)

NoPermanentSilentStarvation ==
    [](unread => <>Resolved)

=============================================================================
