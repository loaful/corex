export const title = "Epic Lifecycle (Open / HandBack / Revive / Close)";

export const colors = {
  Opening: "blue",
  Active: "teal",
  HandBack: "purple",
  Reviving: "yellow",
  Closing: "orange",
  Closed: "tan",
  Broken: "pink",
};

function hasDuplicateOpen(v) {
  for (const op of Object.keys(v.createdByOp || {})) {
    if ((v.createdByOp[op] || []).length > 1) return true;
  }
  return false;
}

function lostClosedLinks(v) {
  for (const s of Object.keys(v.lcState || {})) {
    if (v.lcState[s] === "closed") {
      const eff = v.unlinkEffective?.[s] || [];
      const saved = v.lcClosedLinks?.[s] || [];
      if (eff.some((l) => !saved.includes(l))) return true;
    }
  }
  return false;
}

function hasLiveLinkOnClosed(v) {
  for (const s of Object.keys(v.lcState || {})) {
    if (v.lcState[s] === "closed" && (v.activeLinks?.[s] || []).length > 0) {
      return true;
    }
  }
  return false;
}

export const state = (v) => {
  if (hasDuplicateOpen(v)) {
    return "Duplicate session created for same open op-id";
  }
  if (lostClosedLinks(v)) {
    return "Closed tombstone lost effective Hub links";
  }
  if (hasLiveLinkOnClosed(v)) {
    return "Closed Epic still has active Hub link";
  }
  if (v.hbPanicked || v.hbLostStored) {
    return "Hand-back invariant broken";
  }
  if (v.revivedClosed || v.closeReviveOverlap) {
    return "Close/revive safety broken";
  }
  if (v.attentionAfterFence) {
    return "Attention kept after close fence";
  }

  const s1 = v.lcState?.s1 ?? "none";
  const o1St = v.openOpState?.o1 ?? "none";

  if (v.closePC !== "idle") return "Closing";
  if (v.revivePC !== "idle") return "Reviving";
  if (s1 === "closed") return "Closed";
  if (s1 === "hand_back") return "Hand-back recorded";
  if (s1 === "opened") return "Opened";
  if (s1 === "partial_start") return "Partial start";
  if (v.openPC !== "idle" || o1St !== "none") return "Opening";
  return "No Epic";
};

export const group = (v) => {
  if (hasDuplicateOpen(v) || lostClosedLinks(v) || hasLiveLinkOnClosed(v) || v.hbPanicked || v.hbLostStored || v.revivedClosed || v.closeReviveOverlap || v.attentionAfterFence) {
    return "Broken";
  }
  if (v.closePC !== "idle") return "Closing";
  if (v.revivePC !== "idle") return "Reviving";
  const s1 = v.lcState?.s1 ?? "none";
  if (s1 === "closed") return "Closed";
  if (s1 === "hand_back") return "HandBack";
  if (s1 === "opened") return "Active";
  return "Opening";
};

export const step = (action, from, to) => {
  switch (action) {
    case "OpenStartNew":
      return (from.openOpState?.o1 === "creating")
        ? "retry open --op-id starts new create"
        : "start open --op-id";
    case "OpenFailBeforeRex":
      return "open fails before Rex creates session";
    case "OpenRexCreate":
      return "Rex creates Epic session";
    case "OpenWritePolicy":
      return "write Epic policy";
    case "OpenCrashBeforeOpRecord":
      return "crash before recording session in open op";
    case "OpenRecordOpPartial":
      return "record partial_start in open op";
    case "OpenCrashAfterOpWrite":
      return "crash before writing lifecycle.json";
    case "OpenRecordLCPartialAndUnlock":
      return "record partial_start";
    case "OpenAdoptWriteOp":
      return "retry adopts unrecorded session into open op";
    case "OpenAdoptRecorded":
      return "retry binds recorded session from policy or lifecycle";
    case "OpenLinkSession":
    case "ManualLinkSession":
      return "link Epic to Hub";
    case "OpenAdvanceOpOpened":
      return "mark open op opened";
    case "OpenRecordLCOpenedAndUnlock":
    case "OpenRecordLCRetry":
      return "record lifecycle state on retry/unlock";
    case "StrangerCreate":
      return "unrelated Rex session appears";
    case "StrangerClose":
      return "unrelated Rex session closes";
    case "HandBackBackfill":
    case "HandBackFirstRecordLC":
      return "record hand-back";
    case "HandBackFirstStore":
    case "HandBackCrashMidOp":
    case "HandBackSameReportBindOp":
    case "HandBackListInLifecycle":
    case "HandBackStoreListed":
      return "update hand-back";
    case "CloseStartWithOp":
    case "CloseStartNoOp":
      return "start or retry close";
    case "CloseKillAndPark":
      return "kill Rex session";
    case "ClosePersistClosedLinks":
      return "snapshot ClosedLinks";
    case "CloseDeleteOneLink":
      return "unlink Hub grant";
    case "CloseWriteTombstone":
    case "CloseFinishOp":
      return "write closed tombstone";
    case "CloseCrashMidOp":
      return "crash mid close";
    case "ReviveAcquireAndCheck":
      return "start revive";
    case "ReviveLaunchAndUnlock":
      return "finish revive";
    case "KeepAttention":
      return "keep Hub attention row";
    case "Done":
      return null;
    default:
      return action;
  }
};
