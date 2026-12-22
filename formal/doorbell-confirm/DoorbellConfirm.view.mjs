export const title = "Doorbell Inject, Turn Ledger, and Watchdog Confirmation";

export const colors = {
  waiting: "blue",
  injecting: "purple",
  resolved: "teal",
  blocked: "orange",
  alerted: "yellow",
};

export const state = (v) => {
  if (v.erasedUserDraft) return "User draft erased";
  if (v.falseAccepted) return "False acceptance";
  if (v.seqRegressed) return "Turn sequence regressed";
  if (v.wdFalseWorking) return "False watchdog working alarm";

  if (!v.unread) return "Mail drained";
  if (v.lastOutcome === "accepted") return "Doorbell accepted";
  if (v.lastOutcome === "failed") return "No doorbell fits (left to hooks)";

  if (v.injPC === "assess") return "Leftover kept, assessing";
  if (v.injPC === "admit" || v.injPC === "set_pending" || v.injPC === "pre_write" || v.injPC === "write") {
    return "Pending write boundary";
  }
  if (v.injPC === "confirming") {
    if (v.box === "ours") return "Confirming (doorbell in box)";
    return "Confirming (box cleared)";
  }
  if (
    v.injPC === "pre_erase_timeout" ||
    v.injPC === "erase_leftover" ||
    v.injPC === "verify_erase_leftover" ||
    v.injPC === "erase_timeout" ||
    v.injPC === "verify_erase_timeout"
  ) {
    return "Erasing leftover doorbell";
  }

  if (v.wdReported) return "Watchdog reported stuck";
  if (v.pending) return "Leftover pending recovery";

  if (v.turnPhase === "working") {
    return v.turnQuietStale ? "Working turn stale quiet" : "Working turn backed";
  }
  if (v.box === "user_draft") return "At prompt with user draft";
  if (v.box === "missing") return "At prompt without box";
  if (v.turnPhase === "absent" || v.turnPhase === "stale_inc") {
    if (v.oscWorking) {
      return v.role === "stealth"
        ? "Stealth unconfirmed OSC working"
        : "Unconfirmed OSC working";
    }
    return "Ready at prompt";
  }
  return "Ready at prompt";
};

export const group = (v) => {
  if (!v.unread || v.lastOutcome === "accepted") return "resolved";
  if (v.injPC !== "idle" || v.pending) return "injecting";
  if (v.wdReported) return "alerted";
  if (v.box === "user_draft" || v.box === "missing") return "blocked";
  return "waiting";
};

export const step = (action, from, to) => {
  switch (action) {
    case "InjClearLeftoverCapture":
      if (to.injPC === "erase_leftover") return "leftover matches ours: schedule erase";
      if (to.injPC === "assess") return "leftover may be ours, layout ambiguous: keep pending";
      return "drop stale pending (keep box)";
    case "InjEraseSendKeys":
      return to.erasedUserDraft
        ? "send ctrl+u (erases user draft)"
        : "send ctrl+u";
    case "InjEraseSendKeysFail":
      return "send ctrl+u failed (keep pending)";
    case "InjEraseVerify":
      return to.pending
        ? "verify erase failed (keep pending)"
        : "verify box empty and clear pending";
    case "InjEraseVerifyCaptureFail":
      return "verify capture failed (rex_error, keep pending)";
    case "InjEraseVerifyInterrupted":
      return "verify wait interrupted (cleanup_unverified, keep pending)";
    case "InjAssessReady":
      return to.injPC === "admit"
        ? "ready: check inbox admission"
        : "defer doorbell";
    case "InjAdmitEmpty":
      return "inbox empty: accept nothing_unread";
    case "InjAdmitFail":
      return "admit failed (inbox_unreadable)";
    case "InjAdmitNonEmpty":
      return to.lastOutcome === "failed"
        ? "no doorbell form fits (doorbell_too_wide)"
        : "admitted unread mail";
    case "InjSetPending":
      return "record pending doorbell";
    case "InjSetPendingFail":
      return "SetPending failed (state_unwritable)";
    case "InjWriteBoundaryAbort":
      return "abort write (turn started)";
    case "InjWriteBoundaryReady":
      return "last look sees no turn";
    case "InjWriteBoundaryReadFail":
      return to.injPC === "write" ? "last look failed: trust the ledger" : "last look failed: type nothing";
    case "InjWriteDoorbell":
      return "paste doorbell + Enter";
    case "InjWriteDoorbellFail":
      return "write failed (keep pending)";
    case "InjConfirmPollTurnSeq":
      return to.lastOutcome === "accepted"
        ? "confirm via new turn seq"
        : "fence competing turn";
    case "InjConfirmPollOSCRise":
      return to.lastOutcome === "accepted"
        ? "confirm via OSC rise"
        : "fence competing OSC rise";
    case "InjConfirmPollEmptyBox":
      return to.lastOutcome === "accepted"
        ? "confirm via two empty polls"
        : "poll empty box";
    case "InjConfirmTimeoutCapture":
      if (to.lastOutcome === "accepted") return "confirm via two empty polls";
      if (to.injPC === "pre_erase_timeout") return "timeout: verify before erase";
      if (from.box === "ours") return "timeout: doorbell may remain (keep pending)";
      if (from.box === "user_draft") return "timeout: leave user draft";
      return "timeout: unconfirmed";
    case "InjPreEraseTimeoutCapture":
      if (to.injPC === "erase_timeout") return "pre-erase matches ours: schedule ctrl+u";
      if (from.box === "ours") return "pre-erase: doorbell may remain (keep pending)";
      if (from.box === "user_draft") return "pre-erase saw user draft: abort erase";
      return "pre-erase saw box cleared: abort erase";
    case "InjPreEraseTimeoutCaptureFail":
      return "pre-erase capture failed (keep pending)";
    case "InjConfirmCaptureFail":
      return "confirm capture failed (keep pending)";
    case "InjCrash":
      return "injector crashes";
    case "MailboxDrain":
      return "mail drained concurrently";
    case "AgentSubmitDoorbell":
      return "harness submits doorbell";
    case "HookOpenTurn":
      return "hook opens working turn";
    case "HookWorkingHeartbeat":
      return "working hook heartbeat (same seq)";
    case "HookStopSettled":
      return "hook settles turn idle";
    case "PaneTitleObserveWorking":
      return "PaneTitle reads working seq";
    case "PaneTitleHealIdleCAS":
      return from.turnPhase === "working" && to.turnPhase === "idle"
        ? "PaneTitle CAS heals idle"
        : "stale PaneTitle CAS ignored";
    case "QuietTimeoutMaxQuiet":
      return "turn quiet exceeds MaxQuiet";
    case "UserTypesDraft":
      return "user types draft";
    case "OSCBackgroundWork":
      return "OSC says only background work still runs";
    case "OSCRiseNormal":
      return from.oscBackground ? "new turn clears the background-work message" : "OSC rises to working";
    case "OSCHealIdleNormal":
      return "OSC settles idle";
    case "ClockAdvanceStuckFor":
      return "deferral holds for StuckFor";
    case "WatchdogReport":
      return "watchdog reports stuck";
    case "WatchdogReportFail":
      return "watchdog report failed (retry)";
    case "Done":
    case "StealthStuckStutter":
      return null;
    default:
      return action;
  }
};
