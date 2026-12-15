package app

import (
	"context"
	"fmt"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
	"github.com/loaful/corex/internal/transcript"
)

// The watchdog's second look at every live agent of a led session,
// mail or no mail: the agent's own transcript, for what no hook reports
// because the turn has not ended: a tool call with no result (hung) and a
// working agent whose transcript stopped growing (stalled). A turn that ends
// in an error or a limit is reported by its stop hook (reportTurnError), with
// the harness's own reason. Only the harness's structural flags are read
// (core.Assess); the rows go to the lead verbatim, as quoted data, and
// it decides what they mean. Each finding is told once (store.HealthMark).

func (e Env) health(ctx context.Context, orch agent, s Session, rec agent) error {
	return e.healthWithTracker(ctx, orch, s, rec, nil)
}

func (e Env) healthWithTracker(ctx context.Context, orch agent, s Session, rec agent, tracker *attentionRingTracker) error {
	tail, ok, err := transcript.Read(ctx, e.harnessDirs(), rec.Kind, rec.Session(), core.TailRows)
	if err != nil || !ok {
		return err
	}
	working := false
	if snap, err := e.assessActivity(ctx, activityRequest{Agent: &rec, Block: rec.BlockID, Policy: NoScreen}); err == nil {
		switch a := snap.Activity.(type) {
		case core.InTurn:
			working = true
		case core.Unknown:
			working = a.Why == "stale_quiet"
		}
	}
	h := core.Assess(tail, working, e.Now())
	if h.Hung == nil && !h.Stalled {
		return nil
	}
	screen := e.screenLines(ctx, rec)
	desktop, err := e.tellFindings(ctx, orch, s, rec, tail, h, screen)
	skipHubInbox := h.Stalled && h.Hung == nil && rec.Handle == orch.Handle && !tail.LastAt.IsZero()
	for _, text := range desktop {
		e.escalateAlert(ctx, alertContext{
			Source:       store.SourceAlert,
			Code:         "health_notice",
			Rec:          rec,
			SkipHubInbox: skipHubInbox,
		}, "corex", text)
	}
	// Forward a fresh stall of the session's lead to its Hub inbox outside
	// LockHealth, independent of whether a peer notice succeeded, keyed by
	// lease epoch and the transcript's last row time (never historical LastStallAt).
	if h.Stalled && rec.Handle == orch.Handle && !tail.LastAt.IsZero() {
		e.noteLeadStalled(ctx, rec, tail.LastAt, tracker)
	}
	return err
}

func (e Env) noteLeadStalled(ctx context.Context, rec agent, lastAt time.Time, tracker *attentionRingTracker) {
	key := fmt.Sprintf("e%d:%s", rec.lease.Epoch, lastAt.UTC().Format(time.RFC3339Nano))
	body := fmt.Sprintf("%s (%s), lead of Epic %s, appears stalled in its turn (last transcript row at %s). Check `corex epic show %s --fields lifecycle,hand_back,members,progress`.",
		rec.Handle, rec.Role, rec.SessionID, lastAt.UTC().Format(time.RFC3339), rec.SessionID)
	kept, added, err := e.keepFencedAttentionInHub(ctx, rec, attentionLeadStalled, key, body)
	if err != nil {
		fmt.Fprintf(Diagnostics, "keep %s of %s in the Hub's inbox: %v\n", attentionLeadStalled, rec.Handle, err)
		return
	}
	if kept != nil && added {
		e.ringTracked(ctx, *kept, tracker)
	}
}

// tellFindings tells each finding of h not yet told about rec's agent run,
// and records it only once it is sent, so a failed send is tried again on
// the next poll. Rex is read before and the desktop told after, never under
// LockHealth; it returns what the desktop should hear.
func (e Env) tellFindings(ctx context.Context, orch agent, s Session, rec agent, tail core.Tail, h core.Health, screen []string) (desktop []string, err error) {
	unlock, err := e.Store.LockHealth(ctx, rec.BlockID)
	if err != nil {
		return nil, err
	}
	defer unlock()
	mark, err := e.Store.HealthMark(rec.BlockID)
	if err != nil {
		return nil, err
	}
	if key := turnKey(rec); mark.HealthBy != key {
		// Another run's findings: this run starts clean.
		mark.HealthBy, mark.LastHungID, mark.LastStallAt = key, "", time.Time{}
	}
	if h.Hung != nil && h.Hung.ToolID != mark.LastHungID {
		text, err := e.healthNotice(ctx, orch, s, rec, core.NoticeToolHung, tail, h, screen)
		if err != nil {
			return desktop, err
		}
		desktop = append(desktop, text...)
		mark.LastHungID = h.Hung.ToolID
		if err := e.Store.PutHealthMark(rec.BlockID, mark); err != nil {
			return desktop, err
		}
	}
	if h.Stalled && !tail.LastAt.Equal(mark.LastStallAt) {
		text, err := e.healthNotice(ctx, orch, s, rec, core.NoticeStalled, tail, h, screen)
		if err != nil {
			return desktop, err
		}
		desktop = append(desktop, text...)
		mark.LastStallAt = tail.LastAt
		if err := e.Store.PutHealthMark(rec.BlockID, mark); err != nil {
			return desktop, err
		}
	}
	return desktop, nil
}

// healthNotice mails the finding in rec's name to the lead; a finding
// about the lead itself goes to a live agent of another model family,
// or, when there is none, to the user's desktop: it returns that text for the
// caller to show once it holds no lock.
func (e Env) healthNotice(ctx context.Context, orch agent, s Session, rec agent, code string, tail core.Tail, h core.Health, screen []string) (desktop []string, err error) {
	subject, body := core.HealthNotice(peerOf(rec), code, tail, h, screen, e.Now())
	to, ok := e.findingRecipient(s, rec, orch)
	if !ok {
		e.wdLog(orch, rec, "notice-desktop", "", code+": no other family in the session")
		return []string{string(rec.Handle) + ": " + code + ", and no agent of another model family is in the session"}, nil
	}
	if to != orch.Handle {
		body += "\n\nSent to you because the finding is about the lead " + string(orch.Handle) + " itself."
	}
	if err := e.sendSystem(ctx, rec.Handle, to, subject, body); err != nil {
		return nil, err
	}
	e.wdLog(orch, rec, "notice", "", fmt.Sprintf("%s -> %s (%d rows)", code, to, len(tail.Rows)))
	return nil, nil
}

// turnKey names one agent run in a pane: a new agent in the same pane, or a
// new session of the same agent, does not inherit its predecessor's mark.
func turnKey(rec agent) string {
	return string(rec.Handle) + "/" + rec.Session()
}

// flagged reports whether rec's own last turn ended in an error recently
// enough that it may still be unable to act (a usage limit on its account);
// its next turn, or core.StalledFor, ends that.
func (e Env) flagged(rec agent) bool {
	te, ok, err := e.Store.TurnError(rec.Handle)
	return err == nil && ok && te.By == turnKey(rec) && e.Now().Sub(te.At) < core.StalledFor
}

func (e Env) readHookTail(ctx context.Context, kind core.Kind, in HookInput, rec agent) (core.Tail, bool) {
	if path, err := in.transcript(); err == nil && path != "" {
		if t, ok, err := transcript.ReadPath(ctx, path, kind, core.TailRows); err == nil && ok {
			return t, true
		}
	}
	sid := in.SessionID
	if sid == "" {
		sid = rec.Session()
	}
	t, ok, err := transcript.Read(ctx, e.harnessDirs(), kind, sid, core.TailRows)
	if err != nil {
		return core.Tail{}, false
	}
	return t, ok
}

// codexTurnError reports whether a Codex Stop hook is ending an errored turn.
// Codex runs Stop on normal completion and on a turn error alike, after
// writing the error row to its rollout; an error it recovered from within
// the turn is followed by more rows, so only a last row that is the turn's
// own error counts.
func (e Env) codexTurnError(ctx context.Context, loc Location, in HookInput) (detail string, ok bool) {
	rec, has, _ := e.agentIn(loc)
	if has && e.recordFit(core.Codex, rec, in) == foreign {
		rec = agent{} // another agent's rollout is not this hook's
	}
	tail, found := e.readHookTail(ctx, core.Codex, in, rec)
	if !found || len(tail.Rows) == 0 {
		return "", false
	}
	last := tail.Rows[len(tail.Rows)-1]
	if !last.Error || last.Kind != "error" {
		return "", false
	}
	if in.TurnID != "" && last.ToolID != "" && last.ToolID != in.TurnID {
		return "", false
	}
	return last.Text, true
}

// clearTurnError ends the pane agent's error and limit marks when a new turn
// of it starts or ends normally, touching disk only when one is set. A hook
// from another agent (a `claude -p` the pane's agent runs, a Codex thread of a
// shared daemon) leaves them alone.
func (e Env) clearTurnError(kind core.Kind, loc Location, in HookInput) {
	rec, ok, err := e.agentIn(loc)
	if err != nil || !ok || e.recordFit(kind, rec, in) == foreign {
		return
	}
	if _, ok, err := e.Store.TurnError(rec.Handle); err == nil && ok {
		_ = e.Store.ClearTurnError(rec.Handle)
	}
	if _, ok, err := e.Store.TurnLimit(rec.Handle); err == nil && ok {
		_ = e.Store.ClearTurnLimit(rec.Handle)
	}
}

// reportTurnError tells the agent that should act (core.ErrorRecipient) that
// rec's turn ended in an error or hit a limit, with the harness's own reason
// and the last transcript rows. A stop hook runs once per turn, so it is
// reported once; when the mail cannot be sent, the user's desktop hears.
func (e Env) reportTurnError(ctx context.Context, kind core.Kind, loc Location, in HookInput, code, detail string) error {
	rec, ok, err := e.agentIn(loc)
	if err != nil {
		return err
	}
	// The pane's agent only, as announce decides it: a hook from another
	// agent that cannot be adopted here reports nothing in its name.
	f := own
	if ok {
		f = e.recordFit(kind, rec, in)
	}
	if !ok || !rec.Adopted() || f != own {
		a, adopted, _ := e.adoptOnce(ctx, kind, loc, in)
		switch {
		case adopted:
			rec, ok = a.Agent, true
		case f == foreign:
			return nil
		}
	}
	if !ok || !rec.Live() {
		return nil
	}
	tail, _ := e.readHookTail(ctx, kind, in, rec)
	if detail == "" {
		if h := core.Assess(tail, false, e.Now()); len(h.Errors) > 0 {
			detail = h.Errors[len(h.Errors)-1].Text
		}
	}
	summary := string(rec.Handle) + ": " + code
	if detail != "" {
		summary += ": " + detail
	}
	switch code {
	case core.NoticeTurnError:
		if err := e.markTurnErrorDetail(ctx, rec, detail); err != nil {
			// Unmarked, the agent would be routed further error notices
			// though it may be unable to act: the user hears instead.
			e.escalateAlert(ctx, alertContext{
				Source: store.SourceAlert,
				Code:   code,
				Rec:    rec,
			}, "corex", summary+" (turn-error flag failed: "+err.Error()+")")
			return err
		}
	case core.NoticeTurnLimit:
		if err := e.markTurnLimit(ctx, rec, detail); err != nil {
			fmt.Fprintf(Diagnostics, "turn-limit mark for %s: %v\n", rec.Handle, err)
		}
	}
	peers, byHandle, crewLead := e.sessionPeersForError(rec)
	to, why, found := core.ErrorRecipient(e.leadPeer(rec), peers, crewLead, code, func(h core.Handle) bool {
		cand, ok := byHandle[h]
		return ok && e.flagged(cand)
	})
	skipHubInbox := code == core.NoticeTurnError || code == core.NoticeTurnLimit
	if !found {
		e.escalateAlert(ctx, alertContext{
			Source:       store.SourceAlert,
			Code:         code,
			Rec:          rec,
			SkipHubInbox: skipHubInbox,
		}, "corex", summary)
		return nil
	}
	subject, body := core.ErrorNotice(peerOf(rec), code, detail, why, tail)
	if err := e.sendSystem(ctx, rec.Handle, to.Handle, subject, body); err != nil {
		e.escalateAlert(ctx, alertContext{
			Source:       store.SourceAlert,
			Code:         code,
			Rec:          rec,
			SkipHubInbox: skipHubInbox,
		}, "corex", summary+" (mail to "+string(to.Handle)+" failed)")
		return err
	}
	return nil
}

// markTurnError records that rec's turn ended in an error, for flagged.
func (e Env) markTurnError(ctx context.Context, rec agent) error {
	return e.markTurnErrorDetail(ctx, rec, "")
}

func (e Env) markTurnErrorDetail(ctx context.Context, rec agent, detail string) error {
	return e.writeOccupied(ctx, rec, func() error {
		return e.Store.PutTurnError(rec.Handle, store.TurnError{At: e.Now().UTC(), By: turnKey(rec), Detail: oneLine(detail, 300)})
	})
}

// markTurnLimit records that rec's turn hit a harness limit, separate from
// TurnError so turn_limit never marks an agent flagged for routing (F5).
func (e Env) markTurnLimit(ctx context.Context, rec agent, detail string) error {
	return e.writeOccupied(ctx, rec, func() error {
		return e.Store.PutTurnLimit(rec.Handle, store.TurnLimit{At: e.Now().UTC(), By: turnKey(rec), Detail: oneLine(detail, 300)})
	})
}

// sessionPeersForError reads only stored records (no Rex IPC inside the stop
// hook budget): peers in rec's session via together(), and rec's crew lead from
// its session's crew (sessionCrew) and rec.Cwd. An agent its role does not
// supervise (RoleCaps) is never told of another's error, and its own goes to
// the desktop: no worker hears of it.
func (e Env) sessionPeersForError(rec agent) ([]core.Peer, map[core.Handle]agent, string) {
	if !core.RoleCaps(rec.Role).Supervised {
		return nil, nil, ""
	}
	recs, err := e.agents()
	if err != nil {
		return nil, nil, ""
	}
	rule, err := e.leadRuleOf(rec.Endpoint().Session())
	if err != nil {
		return nil, nil, ""
	}
	byHandle := make(map[core.Handle]agent, len(recs))
	var peers []core.Peer
	for _, r := range recs {
		if !r.Live() || r.Handle == rec.Handle || !together(r, rec) || !core.RoleCaps(r.Role).Supervised {
			continue
		}
		byHandle[r.Handle] = r
		peers = append(peers, leadPeerOf(r, rule))
	}
	crewLead := ""
	if name := e.sessionCrew(rec.SessionID, rec.Role); name != "" && e.Crews != nil {
		if c, ok, err := e.Crews(rec.Cwd).Crew(name); err == nil && ok {
			crewLead = c.Lead
		}
	}
	return peers, byHandle, crewLead
}

// findingRecipient is who hears a watchdog finding about rec: the
// lead, or, for a finding about the lead itself, a live agent
// of another model family in s. ok is false when the finding is about the
// lead and no such agent exists: the caller tells the desktop.
func (e Env) findingRecipient(s Session, rec, orch agent) (to core.Handle, ok bool) {
	if rec.Handle != orch.Handle {
		return orch.Handle, true
	}
	other, ok := e.otherFamily(s, rec, orch)
	return other.Handle, ok
}

// otherFamily finds a live agent in s of a model family other than rec's and
// the lead's, whose own last turn did not end in an error. Only a crew
// member (RoleCaps) takes over a stalled goal.
func (e Env) otherFamily(s Session, rec, orch agent) (agent, bool) {
	recs, err := e.agents()
	if err != nil {
		return agent{}, false
	}
	for _, r := range recs {
		if r.Live() && s.holds(r) && core.RoleCaps(r.Role).Crew() && r.Kind != rec.Kind && r.Kind != orch.Kind && r.Handle != rec.Handle && !e.flagged(r) {
			return r, true
		}
	}
	return agent{}, false
}

// sendSystem mails a report or notice in from's name as system mail
// (amq.SystemLabel), which the bounce check never reads as from's own.
func (e Env) sendSystem(ctx context.Context, from, to core.Handle, subject, body string) error {
	return e.sendAs(ctx, from, to, true, "--kind", "status", "--priority", "normal", "--labels", amq.SystemLabel, "--subject", subject, "--body", body)
}

type alertContext struct {
	Source       string
	Code         string
	Rec          agent
	DedupeKey    string
	SkipHubInbox bool
}

// escalateAlert persists an escalation alert to logs/diagnostics.jsonl and the
// Hub inbox (unless SkipHubInbox is set because a dedicated attention path owns
// the Hub inbox contract), then attempts desktop delivery via Env.Notify or
// notifyDesktop. Desktop notifier errors are logged and recorded as diagnostics
// rather than silently dropped.
func (e Env) escalateAlert(ctx context.Context, ac alertContext, title, text string) {
	code := ac.Code
	if code == "" {
		code = "desktop_alert"
	}
	remediation := "Inspect the alert via `corex logs --source alert` or `corex hub inbox --kind attention`."
	e.emitDiagnostic(store.DiagnosticRecord{
		Severity:    store.SeverityWarn,
		Source:      store.SourceAlert,
		SessionID:   ac.Rec.SessionID,
		Handle:      ac.Rec.Handle,
		BlockID:     ac.Rec.BlockID,
		Code:        code,
		Message:     text,
		Remediation: remediation,
	})
	if !ac.SkipHubInbox {
		e.persistAlertInHub(ctx, ac, code, text)
	}
	e.desktopFor(ac.Rec, title, text)
}

func (e Env) persistAlertInHub(ctx context.Context, ac alertContext, code, text string) {
	hubKey, hubDir := e.resolveAlertHub(ac.Rec)
	if hubDir == "" {
		return
	}
	epic := ac.Rec.SessionID
	if epic == "" {
		epic = "host"
	}
	dedupeSuffix := ac.DedupeKey
	if dedupeSuffix == "" {
		now := time.Now().UTC()
		if e.Now != nil {
			now = e.Now().UTC()
		}
		dedupeSuffix = now.Format(time.RFC3339Nano)
	}
	dedupeKey := fmt.Sprintf("attention:alert:%s:%s:%s", code, ac.Rec.Handle, dedupeSuffix)
	now := time.Now().UTC()
	if e.Now != nil {
		now = e.Now().UTC()
	}
	notifyCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	x, added, err := e.Store.AppendHubInbox(notifyCtx, hubDir, store.HubInboxEntry{
		Epic:      epic,
		HubKey:    hubKey,
		Kind:      store.InboxAttention,
		Subject:   code,
		Body:      text,
		By:        ac.Rec.Handle,
		DedupeKey: dedupeKey,
	}, now)
	if err != nil {
		fmt.Fprintf(Diagnostics, "persist alert %s in Hub inbox: %v\n", code, err)
		return
	}
	if added && hubKey != "" && ac.Rec.Role != core.PersonalRole {
		e.ringHub(notifyCtx, x)
	}
}

func (e Env) resolveAlertHub(rec agent) (core.HubKey, string) {
	if rec.SessionID == "" {
		return "", ""
	}
	hk, err := e.epicHub(rec.SessionID)
	if err != nil {
		fmt.Fprintf(Diagnostics, "resolve alert Hub for session %s: %v\n", rec.SessionID, err)
		return "", ""
	}
	if hk != "" {
		return hk, hk.Dir()
	}
	hk, err = e.hubOfSession(rec.SessionID)
	if err != nil {
		fmt.Fprintf(Diagnostics, "resolve alert Hub for session %s: %v\n", rec.SessionID, err)
		return "", ""
	}
	if hk != "" {
		return hk, hk.Dir()
	}
	return "", ""
}

// desktopFor reaches the user's desktop through Env.Notify or notifyDesktop,
// recording notifier failures to Diagnostics and logs/diagnostics.jsonl with
// the originating agent's session, handle, and block metadata.
func (e Env) desktopFor(rec agent, title, text string) {
	if e.Notify != nil {
		e.Notify(title, text)
		return
	}
	var err error
	if e.Getenv != nil && e.Getenv("COREX_NO_DESKTOP") != "" {
		err = errDesktopDisabled
	} else {
		err = notifyDesktop(title, text)
	}
	if err != nil {
		fmt.Fprintf(Diagnostics, "desktop notify (%s): %v\n", title, err)
		e.emitDiagnostic(store.DiagnosticRecord{
			Severity:    store.SeverityWarn,
			Source:      store.SourceAlert,
			SessionID:   rec.SessionID,
			Handle:      rec.Handle,
			BlockID:     rec.BlockID,
			Code:        "desktop_notify_failed",
			Message:     fmt.Sprintf("desktop notification failed (%v): %s", err, text),
			Remediation: "Alert was persisted to logs/diagnostics.jsonl (and the session's Hub inbox when associated); run `corex doctor` or `corex logs --source alert`.",
		})
	}
}
