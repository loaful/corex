export const title = "Quarantine Fencing and Pending Provenance Binding";

export const state = (v) => {
  if (v.wrongfulQuarantine) return "Bug: allowed message quarantined";
  if (v.forgedPC === "authenticated") return "Bug: forged pending copy authenticated";
  if (v.gatePC === "aborted_moved") return "Gate aborted (reader moved or replaced)";
  if (v.gatePC === "kept") return "Message kept in inbox";
  if (v.gatePC === "held") return "Pre-outbox message held unread";
  if (v.gatePC === "done" && v.msgState === "quarantined") return "Denied message quarantined";
  if (v.gatePC === "done") return "Gate done (empty or drained)";
  if (v.gatePC === "prepared") {
    return v.sess !== v.snapSess || v.epoch !== v.snapEpoch || v.live !== v.snapLive
      ? "Reason prepared, reader moved or replaced"
      : "Reason prepared, placement unchanged";
  }
  if (v.gatePC === "snapshotted") {
    if (v.msgState === "inbox" && v.role === "lead" && v.snapRole === "none") {
      return "Stale snapshot, relay in inbox";
    }
    if (v.msgState === "inbox") return "Fresh snapshot, relay in inbox";
    if (v.role === "lead" && v.snapRole === "none") return "Stale snapshot, role changed";
    return "Snapshot held, inbox empty";
  }
  return v.role === "lead" ? "Idle, reader is the lead" : "Idle, reader has no role";
};

export const group = (v) => {
  if (v.wrongfulQuarantine || v.forgedPC === "authenticated") return "violation";
  if (v.gatePC === "aborted_moved" || v.gatePC === "kept" || v.gatePC === "held" || v.gatePC === "done") return "settled";
  if (v.gatePC === "prepared") return "fencing";
  return "active";
};

export const colors = {
  active: "blue",
  fencing: "orange",
  settled: "teal",
  violation: "pink",
};

export const step = (action, from, to) => {
  switch (action) {
    case "GateReadSnapshot":
      return "gate reads agent snapshot";
    case "CommitRoleChange":
      return "agent becomes the lead";
    case "OperatorRelay":
      return "Operator posts relay with pending provenance";
    case "WriteOutbox":
      return "amq writes sender outbox copy";
    case "PostBindPending":
      return "sender binds pending token to real id";
    case "CommitWriteProvenance":
      return "sender commits id-bound provenance";
    case "CommitRemovePendingJSON":
      return "commit removes pending record";
    case "CommitRemovePendingBind":
      return "commit removes pending id binding";
    case "MoveReader":
      return "reader moves to another Epic";
    case "ReplaceOrDepartReader":
      return "reader departs or is replaced";
    case "ReaderDrainInbox":
      return "reader drains inbox";
    case "ForgedReadPending":
      return to.forgedPC === "denied" ? "forged copy refused before claim" : "forged copy reads pending record";
    case "ForgedClaimOrReject":
      return to.forgedPC === "authenticated" ? "forged copy authenticates" : "forged copy rejected by id binding";
    case "GateEmptyInbox":
      return "gate finds inbox empty";
    case "GateJudgeAndPrepare":
      if (to.gatePC === "kept") return "gate allows message";
      if (to.gatePC === "held") return "gate holds pre-outbox message";
      return "gate denies and writes reason";
    case "GateCommitQuarantine":
      if (to.wrongfulQuarantine) return "locked re-check uses stale role and quarantines";
      if (to.gatePC === "aborted_moved") return "locked fence aborts and drops reason";
      if (to.gatePC === "kept") return "locked re-check allows and drops reason";
      if (to.gatePC === "held") return "locked re-check holds pre-outbox message and drops reason";
      return "locked move finishes";
    case "Done":
      return null;
    default:
      return action;
  }
};
