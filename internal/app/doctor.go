package app

import (
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/install"
	"github.com/loaful/corex/internal/store"
)

// DoctorRequest configures a read-only diagnostic check.
type DoctorRequest struct {
	SessionID string
	Since     time.Duration
	SelfBin   string
}

// DoctorCheck summarizes one check category run by corex doctor.
type DoctorCheck struct {
	Name   string `json:"name"`
	Status string `json:"status"` // "ok", "warn", "error"
	Detail string `json:"detail"`
}

// DoctorFinding is one actionable issue discovered by corex doctor.
type DoctorFinding struct {
	Category    string      `json:"category"` // "hooks", "watcher", "adoption", "alerts"
	Severity    string      `json:"severity"` // "warn", "error", "critical"
	Code        string      `json:"code"`
	SessionID   string      `json:"session_id,omitempty"`
	Handle      core.Handle `json:"handle,omitempty"`
	BlockID     string      `json:"block_id,omitempty"`
	Message     string      `json:"message"`
	Remediation string      `json:"remediation"`
	Command     string      `json:"command,omitempty"`
}

// DoctorResult is the structured output of corex doctor.
type DoctorResult struct {
	Healthy  bool            `json:"healthy"`
	Checks   []DoctorCheck   `json:"checks"`
	Findings []DoctorFinding `json:"findings"`
}

// RunDoctor performs strictly read-only checks on installed hooks, watcher
// locks, recent adoption/hook errors, and dropped/fallback alerts. It acquires
// neither LockLifecycle nor LockHealth.
func (e Env) RunDoctor(req DoctorRequest) (DoctorResult, error) {
	now := time.Now().UTC()
	if e.Now != nil {
		now = e.Now().UTC()
	}
	since := req.Since
	if since <= 0 {
		since = 24 * time.Hour
	}
	cutoff := now.Add(-since)

	res := DoctorResult{
		Healthy:  true,
		Checks:   []DoctorCheck{},
		Findings: []DoctorFinding{},
	}

	// 1. Hooks check (read-only)
	hookCheck, hookFindings := e.doctorCheckHooks(req.SelfBin)
	res.Checks = append(res.Checks, hookCheck)
	res.Findings = append(res.Findings, hookFindings...)

	// 2. Watcher locks check (read-only)
	watchCheck, watchFindings := e.doctorCheckWatchers(req.SessionID)
	res.Checks = append(res.Checks, watchCheck)
	res.Findings = append(res.Findings, watchFindings...)

	// 3 & 4. Recent diagnostics (adoption/hook errors and dropped/fallback alerts)
	recs, _, _, err := e.Store.ReadDiagnostics(store.DiagnosticFilter{
		SessionID: req.SessionID,
		Since:     cutoff,
	})
	if err != nil {
		res.Checks = append(res.Checks, DoctorCheck{Name: "diagnostics", Status: "error", Detail: err.Error()})
		res.Findings = append(res.Findings, DoctorFinding{
			Category:    "adoption",
			Severity:    store.SeverityError,
			Code:        "diagnostics_unreadable",
			Message:     fmt.Sprintf("could not read %s: %v", e.Paths.DiagnosticsLog(), err),
			Remediation: "Check file permissions on the Corex logs directory.",
			Command:     "corex logs",
		})
	} else {
		adoptCheck, adoptFindings := doctorCheckAdoption(recs)
		res.Checks = append(res.Checks, adoptCheck)
		res.Findings = append(res.Findings, adoptFindings...)

		alertCheck, alertFindings := doctorCheckAlerts(recs)
		res.Checks = append(res.Checks, alertCheck)
		res.Findings = append(res.Findings, alertFindings...)
	}

	for _, f := range res.Findings {
		if f.Severity == store.SeverityError || f.Severity == store.SeverityCritical || f.Severity == store.SeverityWarn {
			res.Healthy = false
			break
		}
	}
	return res, nil
}

func (e Env) doctorCheckHooks(selfBin string) (DoctorCheck, []DoctorFinding) {
	agents, err := install.Agents(nil)
	if err != nil {
		return DoctorCheck{Name: "hooks", Status: "warn", Detail: err.Error()}, []DoctorFinding{{
			Category:    "hooks",
			Severity:    store.SeverityWarn,
			Code:        "hooks_check_failed",
			Message:     fmt.Sprintf("could not inspect installed hooks: %v", err),
			Remediation: "Run `corex install status` to inspect harness hook configuration.",
			Command:     "corex install status",
		}}
	}
	var found []install.Agent
	for _, a := range agents {
		if a.Found {
			found = append(found, a)
		}
	}
	if len(found) == 0 {
		return DoctorCheck{Name: "hooks", Status: "ok", Detail: "no supported harnesses found on host"}, nil
	}

	var findings []DoctorFinding
	canCheckStatus := selfBin != "" && filepath.IsAbs(selfBin) && filepath.Base(selfBin) == "corex" && !strings.ContainsRune(selfBin, '\'')
	if canCheckStatus {
		if items, err := install.Status(found, selfBin); err == nil {
			for _, it := range items {
				if it.Kind != "hook" {
					continue
				}
				switch it.State {
				case "absent", "partial", "outdated", "conflict":
					findings = append(findings, DoctorFinding{
						Category:    "hooks",
						Severity:    store.SeverityWarn,
						Code:        "hooks_" + it.State,
						Message:     fmt.Sprintf("%s hook in %s is %s", it.Agent, it.Path, it.State),
						Remediation: "Reinstall or update Corex hooks for this harness.",
						Command:     "corex install setup --agent " + it.Agent,
					})
				case "legacy":
					findings = append(findings, DoctorFinding{
						Category:    "hooks",
						Severity:    store.SeverityWarn,
						Code:        "hooks_legacy",
						Message:     fmt.Sprintf("%s has legacy rex-amq-adapter hooks in %s", it.Agent, it.Path),
						Remediation: "Remove legacy hooks so old and new hooks do not both fire.",
						Command:     "corex install setup --agent " + it.Agent,
					})
				}
			}
		}
	}

	for _, a := range found {
		if a.Kind != core.Codex {
			continue
		}
		if unapproved, err := a.CodexHookReview(); err == nil && len(unapproved) > 0 {
			findings = append(findings, DoctorFinding{
				Category:    "hooks",
				Severity:    store.SeverityWarn,
				Code:        "codex_hooks_unapproved",
				Message:     fmt.Sprintf("%d Codex hook(s) in %s await approval", len(unapproved), a.HookFile),
				Remediation: "Open a Codex session and run `/hooks` to approve Corex hooks.",
				Command:     "corex install status --agent codex",
			})
		}
	}

	if len(findings) == 0 {
		return DoctorCheck{Name: "hooks", Status: "ok", Detail: fmt.Sprintf("%d harness(es) checked", len(found))}, nil
	}
	return DoctorCheck{Name: "hooks", Status: "warn", Detail: fmt.Sprintf("%d hook issue(s) found", len(findings))}, findings
}

func (e Env) doctorCheckWatchers(sessionFilter string) (DoctorCheck, []DoctorFinding) {
	recs, err := e.agents()
	if err != nil {
		return DoctorCheck{Name: "watchers", Status: "error", Detail: err.Error()}, []DoctorFinding{{
			Category:    "watcher",
			Severity:    store.SeverityError,
			Code:        "watcher_check_failed",
			Message:     fmt.Sprintf("could not read agent records: %v", err),
			Remediation: "Verify Corex state directory permissions.",
			Command:     "corex agent list",
		}}
	}

	sessions := map[core.SessionKey][]agent{}
	for _, r := range recs {
		if !r.Live() || !placed(r) {
			continue
		}
		if sessionFilter != "" && r.SessionID != sessionFilter {
			continue
		}
		k := r.sessionKey()
		sessions[k] = append(sessions[k], r)
	}

	keys := make([]core.SessionKey, 0, len(sessions))
	for k := range sessions {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].SessionID != keys[j].SessionID {
			return keys[i].SessionID < keys[j].SessionID
		}
		return keys[i].Server < keys[j].Server
	})

	var findings []DoctorFinding
	watchedCount := 0
	for _, k := range keys {
		lead, err := e.leadRuleOf(k)
		if err != nil {
			continue
		}
		var leadAgent *agent
		for i := range sessions[k] {
			if watches(sessions[k][i], lead) {
				leadAgent = &sessions[k][i]
				break
			}
		}
		if leadAgent == nil {
			continue
		}
		watchedCount++
		locked, err := e.Store.WatchLocked(k)
		if err != nil || !locked {
			msg := fmt.Sprintf("no live session watcher holds the lock for led session %s (lead %s)", k.SessionID, leadAgent.Handle)
			if err != nil {
				msg += fmt.Sprintf(": %v", err)
			}
			findings = append(findings, DoctorFinding{
				Category:    "watcher",
				Severity:    store.SeverityCritical,
				Code:        "watcher_dead",
				SessionID:   k.SessionID,
				Handle:      leadAgent.Handle,
				BlockID:     leadAgent.BlockID,
				Message:     msg,
				Remediation: "Reconcile the session or trigger a turn in the lead pane to restart its watcher.",
				Command:     "corex agent collect",
			})
		}
	}

	if len(findings) == 0 {
		return DoctorCheck{Name: "watchers", Status: "ok", Detail: fmt.Sprintf("%d led session(s) checked", watchedCount)}, nil
	}
	return DoctorCheck{Name: "watchers", Status: "error", Detail: fmt.Sprintf("%d dead watcher(s) detected", len(findings))}, findings
}

func doctorCheckAdoption(recs []store.DiagnosticRecord) (DoctorCheck, []DoctorFinding) {
	var findings []DoctorFinding
	seen := map[string]bool{}
	// Walk newest-first so each (code, block_id, session_id) reports its latest failure.
	for i := len(recs) - 1; i >= 0; i-- {
		r := recs[i]
		if r.Source != store.SourceHook && r.Source != store.SourceHub && r.Source != store.SourceAdopt {
			continue
		}
		if r.Severity != store.SeverityError && r.Severity != store.SeverityCritical && r.Severity != store.SeverityWarn {
			continue
		}
		key := r.Source + "|" + r.Code + "|" + r.BlockID + "|" + r.SessionID
		if seen[key] {
			continue
		}
		seen[key] = true
		cmd := "corex logs --source " + r.Source
		if r.BlockID != "" {
			cmd = "corex logs --block " + r.BlockID
		}
		rem := r.Remediation
		if rem == "" {
			rem = "Inspect the hook/adoption failure with `corex logs`."
		}
		findings = append(findings, DoctorFinding{
			Category:    "adoption",
			Severity:    r.Severity,
			Code:        r.Code,
			SessionID:   r.SessionID,
			Handle:      r.Handle,
			BlockID:     r.BlockID,
			Message:     r.Message,
			Remediation: rem,
			Command:     cmd,
		})
	}
	slices.Reverse(findings)
	if len(findings) == 0 {
		return DoctorCheck{Name: "adoption", Status: "ok", Detail: "no recent adoption or hook errors"}, nil
	}
	status := "warn"
	for _, f := range findings {
		if f.Severity == store.SeverityError || f.Severity == store.SeverityCritical {
			status = "error"
			break
		}
	}
	return DoctorCheck{Name: "adoption", Status: status, Detail: fmt.Sprintf("%d recent adoption/hook issue(s)", len(findings))}, findings
}

func doctorCheckAlerts(recs []store.DiagnosticRecord) (DoctorCheck, []DoctorFinding) {
	var findings []DoctorFinding
	seen := map[string]bool{}
	for i := len(recs) - 1; i >= 0; i-- {
		r := recs[i]
		isAlert := r.Source == store.SourceAlert || r.Code == "desktop_notify_failed" || r.Code == attentionWatcherStopped
		if !isAlert {
			continue
		}
		key := r.Code + "|" + r.SessionID + "|" + string(r.Handle) + "|" + r.BlockID
		if seen[key] {
			continue
		}
		seen[key] = true
		cmd := "corex logs --source alert"
		if r.Code == attentionWatcherStopped {
			cmd = "corex agent collect"
		}
		rem := r.Remediation
		if rem == "" {
			rem = "Review persisted alerts via `corex logs --source alert` or `corex hub inbox --kind attention`."
		}
		findings = append(findings, DoctorFinding{
			Category:    "alerts",
			Severity:    r.Severity,
			Code:        r.Code,
			SessionID:   r.SessionID,
			Handle:      r.Handle,
			BlockID:     r.BlockID,
			Message:     r.Message,
			Remediation: rem,
			Command:     cmd,
		})
	}
	slices.Reverse(findings)
	if len(findings) == 0 {
		return DoctorCheck{Name: "alerts", Status: "ok", Detail: "no recent dropped or fallback alerts"}, nil
	}
	status := "warn"
	for _, f := range findings {
		if f.Severity == store.SeverityError || f.Severity == store.SeverityCritical {
			status = "error"
			break
		}
	}
	return DoctorCheck{Name: "alerts", Status: status, Detail: fmt.Sprintf("%d recent alert/watcher event(s)", len(findings))}, findings
}
