package app

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/store"
)

// guardLockBudget bounds local flock waits while keeping a guard_denied row so
// a guard refusal never stalls on a contended lock.
const guardLockBudget = 2 * time.Second

// RecordGuardDenied observes a guard_denied refusal produced by HumanGate,
// ProducerGate, ApproverGate, or OperatorGate on the default state directory. It uses a
// store-only Env (no Rex, no amq), never creates COREX_HOME for non-Epic
// callers, never alters exit code, error code, or details.reason, and always
// returns the same refusal whether keeping the Hub inbox row succeeds, skips,
// or fails.
func RecordGuardDenied(ctx context.Context, cmdName string, preview bool, getenv func(string) string, err *fault.Error) *fault.Error {
	if err == nil || err.Code != fault.GuardDenied {
		return err
	}
	paths, perr := store.DefaultPaths()
	if perr != nil {
		return err
	}
	e := Env{
		Paths:     paths,
		Store:     store.Store{P: paths},
		Now:       time.Now,
		Getenv:    os.Getenv,
		LookPath:  exec.LookPath,
		ClaudeDir: core.HarnessDirs(userHome(), os.Getenv).Claude,
	}
	return e.recordGuardDenied(ctx, cmdName, preview, getenv, err)
}

func (e Env) recordGuardDenied(ctx context.Context, cmdName string, preview bool, getenv func(string) string, err *fault.Error) *fault.Error {
	if err == nil || err.Code != fault.GuardDenied {
		return err
	}
	rec, session, isLead, ok := e.verifyGuardEpicAgent(getenv)
	if !ok {
		return err
	}
	out := guardHinted(err, isLead)
	if preview || cmdName == "" {
		return out
	}
	if ctx == nil {
		ctx = context.Background()
	}
	lockCtx, cancel := context.WithTimeout(ctx, guardLockBudget)
	defer cancel()
	reason, _ := err.Details["reason"].(string)
	if reason == "" {
		reason = string(fault.GuardDenied)
	}
	// Failure to keep the row is swallowed silently so the refusal response
	// (including warnings/stderr) stays identical whether keeping succeeds or fails.
	e.keepGuardDeniedLocked(lockCtx, rec, session, isLead, cmdName, reason)
	return out
}

func guardHinted(err *fault.Error, isLead bool) *fault.Error {
	cp := *err
	if !isLead && strings.Contains(cp.Hint, "asks its lead instead") {
		return &cp
	}
	extra := "as an Epic member, tell your Epic's lead instead"
	if isLead {
		extra = "as this Epic's lead, flag the Hub with `corex epic attention` instead"
	}
	if cp.Hint == "" {
		cp.Hint = extra
	} else {
		cp.Hint = cp.Hint + "; " + extra
	}
	return &cp
}

// verifyGuardEpicAgent verifies from local records and process ancestry alone
// that the refused caller runs directly as a live agent of an Epic (lead or
// member), refusing bare-block, foreign, nested, ambiguous, stale/PID-reused,
// personal, consultant, and standalone callers.
func (e Env) verifyGuardEpicAgent(getenv func(string) string) (rec agent, session string, isLead bool, ok bool) {
	recs, err := e.agents()
	if err != nil || len(recs) == 0 {
		return agent{}, "", false, false
	}
	ancestors, err := e.ancestors()
	if err != nil || len(ancestors) >= maxAncestors {
		return agent{}, "", false, false
	}

	type sessionMatch struct {
		rec     agent
		session string
	}
	var named []sessionMatch
	var unadopted bool
	for _, v := range sessionVars {
		id := getenv(v.name)
		if id == "" {
			continue
		}
		var hits []agent
		for _, a := range recs {
			if a.Live() && a.Kind == v.kind && a.Session() == id {
				hits = append(hits, a)
			}
		}
		switch {
		case len(hits) > 1:
			return agent{}, "", false, false
		case len(hits) == 1:
			named = append(named, sessionMatch{rec: hits[0], session: id})
		default:
			unadopted = true
		}
	}
	if unadopted || len(named) > 1 {
		return agent{}, "", false, false
	}

	if len(named) == 1 {
		rec, session = named[0].rec, named[0].session
		if rec.Kind == core.Claude {
			// Gate Env has no Rex, so a Claude background job cannot be verified
			// as shown in a Rex pane; fail closed.
			if _, isJob, err := e.claudeJob(session); err != nil || isJob {
				return agent{}, "", false, false
			}
		}
		if err := verifyProcessLease(rec, session, recs, ancestors); err != nil {
			return agent{}, "", false, false
		}
	} else {
		// No harness session variable (for example `env -i` under a live agent):
		// accept only a unique live local agent in this process's ancestry,
		// with matching incarnation and no nested harness binary below it.
		type ancMatch struct {
			rec agent
			idx int
		}
		var ancAgents []ancMatch
		for idx, p := range ancestors {
			for _, a := range recs {
				if a.Live() && a.pid() > 1 && a.pid() == p.PID && localServer(a.Server) {
					if !slices.ContainsFunc(ancAgents, func(m ancMatch) bool { return m.rec.Handle == a.Handle }) {
						ancAgents = append(ancAgents, ancMatch{rec: a, idx: idx})
					}
				}
			}
		}
		if len(ancAgents) != 1 {
			return agent{}, "", false, false
		}
		rec = ancAgents[0].rec
		ancIdx := ancAgents[0].idx
		if !incarnationMatches(rec.lease.Incarnation) {
			return agent{}, "", false, false
		}
		for i := 1; i < ancIdx; i++ {
			if harnessProcess(ancestors[i].Name) {
				return agent{}, "", false, false
			}
		}
		if block := getenv("REX_BLOCK"); block != "" && block != rec.BlockID {
			if blk, hasBlk, err := e.agentAt(block); err != nil || (hasBlk && blk.Live() && blk.Handle != rec.Handle) {
				return agent{}, "", false, false
			}
		}
		session = rec.Session()
	}

	if !rec.Live() || !placed(rec) || rec.Role == core.PersonalRole || rec.Role == core.ConsultantRole {
		return agent{}, "", false, false
	}
	pol, hasPol, err := e.Store.SessionPolicy(rec.SessionID)
	if err != nil || (hasPol && pol.Hub()) {
		return agent{}, "", false, false
	}
	_, hasLC, err := e.Store.EpicLifecycle(rec.SessionID)
	if err != nil {
		return agent{}, "", false, false
	}
	if !((hasPol && pol.Epic()) || hasLC) {
		return agent{}, "", false, false
	}
	hub, err := e.epicHub(rec.SessionID)
	if err != nil || hub == "" {
		return agent{}, "", false, false
	}
	lead, err := e.sessionLead(rec)
	if err != nil {
		return agent{}, "", false, false
	}
	return rec, session, lead, true
}

// keepGuardDeniedLocked revalidates the caller's live lease and close fence
// under LockEpicLifecycle -> LockLifecycle, then keeps one guard_denied row in
// the Epic's Hub inbox per (session, handle, command, reason, latest external
// input). It never rings (the session watcher's catch-up ringer does).
func (e Env) keepGuardDeniedLocked(ctx context.Context, caller agent, session string, isLead bool, cmdName, reason string) {
	unlockEpic, err := e.Store.LockEpicLifecycle(ctx)
	if err != nil {
		return
	}
	defer unlockEpic()

	unlockLC, err := e.Store.LockLifecycle(ctx)
	if err != nil {
		return
	}
	defer unlockLC()

	cur, ok, err := e.agentOf(caller.Handle)
	if err != nil || !ok || !cur.Live() || !placed(cur) ||
		cur.Place != caller.Place ||
		cur.lease.Epoch != caller.lease.Epoch ||
		!cur.lease.Incarnation.Same(caller.lease.Incarnation) ||
		!incarnationMatches(cur.lease.Incarnation) ||
		(session != "" && cur.Session() != session) {
		return
	}
	if err := e.refuseClosed(cur.SessionID); err != nil {
		return
	}
	hub, err := e.epicHub(cur.SessionID)
	if err != nil || hub == "" {
		return
	}
	entries, err := e.Store.HubInbox(hub.Dir())
	if err != nil {
		return
	}
	extSeq := latestExternalInputSeq(entries, cur.SessionID)
	occKey := fmt.Sprintf("ext%d:%d:%s:%s", extSeq, len(cmdName), cmdName, reason)
	dedupeKey := attentionDedupeKey(cur.SessionID, cur.Handle, attentionGuardDenied, occKey)

	hbSeq, err := e.latestHandBackSeq(cur.SessionID)
	if err != nil {
		return
	}
	grantRev := 0
	head, hasGrant, err := e.grantHead(cur.SessionID)
	if err != nil {
		return
	}
	if hasGrant {
		grantRev = head.Revision
	}
	body := guardDeniedBody(cur, isLead, cmdName, reason, grantRev, hbSeq)
	_, _, _ = e.Store.AppendHubInbox(ctx, hub.Dir(), store.HubInboxEntry{
		Epic:          cur.SessionID,
		HubKey:        hub,
		Kind:          store.InboxAttention,
		Subject:       attentionGuardDenied,
		Body:          body,
		By:            cur.Handle,
		HandBackSeq:   hbSeq,
		GrantRevision: grantRev,
		DedupeKey:     dedupeKey,
	}, e.Now())
}

// guardDeniedBody formats a factual, non-escalating Hub inbox entry naming the
// agent, command path, and guard reason — never any command arguments.
func guardDeniedBody(rec agent, isLead bool, cmdName, reason string, grantRev, hbSeq int) string {
	role := rec.Role
	if role == "" {
		role = "no role"
	}
	who := fmt.Sprintf("%s (%s) in Epic %s", rec.Handle, role, rec.SessionID)
	if isLead {
		who = fmt.Sprintf("%s (%s), lead of Epic %s,", rec.Handle, role, rec.SessionID)
	}
	grantLabel := "none"
	if grantRev > 0 {
		grantLabel = "r" + strconv.Itoa(grantRev)
	}
	hbLabel := "none"
	if hbSeq > 0 {
		hbLabel = "#" + strconv.Itoa(hbSeq)
	}
	return fmt.Sprintf("%s was refused by guard (%s) running `corex %s` (grant %s, hand-back %s). "+
		"No command ran and nothing was escalated; check `corex epic show %s --fields lifecycle,hand_back,narrative,progress`.",
		who, reason, cmdName, grantLabel, hbLabel, rec.SessionID)
}
