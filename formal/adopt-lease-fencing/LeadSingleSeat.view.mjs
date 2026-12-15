export const title = "Read-Only Lead Single-Seat Summon Fencing & Resume Retry Cleanup";

export const state = (v) => {
  const s1 = v.sState.s1.pc;
  const s2 = v.sState.s2.pc;
  const pending = v.pendingTokens.length;

  if (
    v.concurrentPairWon ||
    v.roleBeatByHandle ||
    v.refusedMailed ||
    v.ownHarnessLaunched ||
    v.adoptedBeforeLaunch ||
    v.killedLivePane
  ) {
    return "Invariant violated";
  }
  if (pending > 0) {
    const hasHandle = v.pendingTokens.some((t) => t.forTarget === "hDep");
    return hasHandle ? "Handle resume pending" : "Lead role seat pending";
  }
  const doneLead = (pc) => pc === "launched" || pc === "reaped" || pc === "refused";
  if (doneLead(s1) && doneLead(s2)) {
    return "Settled";
  }
  if (s1 === "planned" && s2 === "planned") return "Two lead summons racing";
  if (s1 === "planned" || s2 === "planned") return "One lead summon planned";
  return "Idle";
};

export const group = (v) => {
  const pending = v.pendingTokens.length;
  const s1 = v.sState.s1.pc;
  const s2 = v.sState.s2.pc;
  const doneLead = (pc) => pc === "launched" || pc === "reaped" || pc === "refused";
  if (pending > 0) return "reserved";
  if (doneLead(s1) && doneLead(s2)) return "settled";
  if (s1 === "planned" || s2 === "planned") return "planning";
  return "idle";
};

export const colors = {
  idle: "blue",
  planning: "yellow",
  reserved: "orange",
  settled: "teal",
};

export const step = (action, from, to) => {
  switch (action) {
    case "LeadPlan":
      return "lead plans single seat";
    case "LeadReserve": {
      const reserved = to.pendingTokens.length > from.pendingTokens.length;
      return reserved ? "lead claims seat under lock" : "claim refused under lock";
    }
    case "LeadMailAndLaunch":
      return "lead mails and starts pane launch";
    case "LeadDropTokenOnError":
      return "pre-launch fails and drops token";
    case "HandleResumeReserve": {
      const reaped = from.unadoptedPanes.length > to.unadoptedPanes.length;
      if (reaped) return "handle retry reaps unadopted pane and reserves";
      if (to.pendingTokens.length > from.pendingTokens.length) return "handle resume reserves seat";
      return "handle resume delivered or refused";
    }
    case "HandleResumeLaunch":
      return "handle resume starts pane launch";
    case "AdoptSeat":
      return "launched seat commits adoption";
    case "OtherAgentAdoptsPane":
      return "another live agent adopts launch pane";
    case "Depth1SeatAttemptsSummon":
      return "depth-1 seat summon refused";
    case "Done":
      return null;
    default:
      return action;
  }
};
