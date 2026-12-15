package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/detect"
	"github.com/loaful/corex/internal/store"
)

// The watchdog's third look, at every live agent of a led session, the
// lead included: one sitting on a prompt only the user can answer, mail
// pending or not. It is the one owner of these two shapes (blocked status,
// trust screen); the undelivered-mail path leaves them to it, so each is
// reported once and the lead's own is never mailed to itself. The signal is structural (program status blocked, or a trust
// screen while the agent reports nothing else), held for StuckFor; Claude
// Code's unattended permission dialog, which blocks the request itself when
// its countdown ends, is not one. The
// notice says so once per episode, and a line lands in logs/blocked.log
// with the time, so the user finds when the run stopped. A blocked
// lead cannot read mail: another family in the session is told, else the
// desktop. Zero keys.

func (e Env) blocked(ctx context.Context, orch agent, s Session, rec agent) error {
	snap, err := e.assessActivity(ctx, activityRequest{Agent: &rec, Block: rec.BlockID, Policy: FullScreen})
	if err != nil {
		return err
	}
	what, permission := "", false
	if awaiting, ok := snap.Activity.(core.AwaitingUser); ok && !awaiting.SelfDenying {
		what, permission = awaiting.What, awaiting.Blocker == detect.BlockerPermission
	}
	desktop, err := e.tellBlocked(ctx, orch, s, rec, what, permission, snap.VT)
	for _, text := range desktop {
		e.escalateAlert(ctx, alertContext{
			Source: store.SourceBlocked,
			Code:   "agent_blocked",
			Rec:    rec,
		}, "corex", text)
	}
	return err
}

// tellBlocked advances rec's blocked episode under LockHealth from what
// the pane showed (what is "" when no prompt is up; permission when it is a
// permission prompt), mailing the notice once
// and recording it only once sent. It returns what the desktop should hear,
// told after the lock is released.
func (e Env) tellBlocked(ctx context.Context, orch agent, s Session, rec agent, what string, permission bool, vt string) (desktop []string, err error) {
	unlock, err := e.Store.LockHealth(ctx, rec.BlockID)
	if err != nil {
		return nil, err
	}
	defer unlock()
	mark, err := e.Store.HealthMark(rec.BlockID)
	if err != nil {
		return nil, err
	}
	if mark.BlockedBy != turnKey(rec) {
		// Another run's episode: this run starts its own.
		mark.BlockedSince, mark.BlockedTold = time.Time{}, false
	}
	now := e.Now()
	if what == "" {
		// The prompt is gone: the episode ends. Mail coming or going does
		// not end it, and does not change who reports it.
		if !mark.BlockedSince.IsZero() {
			mark.BlockedSince, mark.BlockedTold, mark.BlockedBy = time.Time{}, false, ""
			return nil, e.Store.PutHealthMark(rec.BlockID, mark)
		}
		return nil, nil
	}
	if mark.BlockedSince.IsZero() {
		mark.BlockedSince, mark.BlockedBy = now, turnKey(rec)
		return nil, e.Store.PutHealthMark(rec.BlockID, mark)
	}
	if mark.BlockedTold || now.Sub(mark.BlockedSince) < core.StuckFor {
		return nil, nil
	}
	lines := lastLines(vt, core.ReportLines)
	e.blockedLog(orch, rec, what, mark.BlockedSince, lines)
	subject, body := core.BlockedNotice(peerOf(rec), what, mark.BlockedSince, lines, now)
	if rec.Handle == orch.Handle {
		if other, ok := e.otherFamily(s, rec, orch); ok {
			body += "\n\nSent to you because the lead " + string(orch.Handle) + " is the one waiting and cannot read mail."
			if err := e.sendSystem(ctx, rec.Handle, other.Handle, subject, body); err != nil {
				return nil, err
			}
		}
		desktop = append(desktop, "lead "+string(rec.Handle)+" waits on you: "+what)
	} else {
		if err := e.sendSystem(ctx, rec.Handle, orch.Handle, subject, body); err != nil {
			return nil, err
		}
		if permission {
			desktop = append(desktop, string(rec.Handle)+" waits on a permission prompt")
		}
	}
	e.wdLog(orch, rec, "blocked", "", what)
	mark.BlockedTold = true
	return desktop, e.Store.PutHealthMark(rec.BlockID, mark)
}

// blockedLog keeps one line per blocked episode in logs/blocked.log: when
// it began, who, what, and the screen's last lines.
func (e Env) blockedLog(orch, rec agent, what string, since time.Time, lines []string) {
	if err := os.MkdirAll(e.Paths.Logs(), 0o700); err != nil {
		return
	}
	f, err := os.OpenFile(filepath.Join(e.Paths.Logs(), "blocked.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s since %s: %s (lead %s) %s | %s\n", e.Now().UTC().Format(time.RFC3339), since.UTC().Format(time.RFC3339), rec.Handle, orch.Handle, what, strings.Join(lines, " | "))
	e.emitDiagnostic(store.DiagnosticRecord{
		Severity:    store.SeverityWarn,
		Source:      store.SourceBlocked,
		SessionID:   rec.SessionID,
		Handle:      rec.Handle,
		BlockID:     rec.BlockID,
		Code:        "agent_blocked",
		Message:     fmt.Sprintf("%s (lead %s) blocked since %s: %s", rec.Handle, orch.Handle, since.UTC().Format(time.RFC3339), what),
		Remediation: "Inspect the pane and answer the prompt, or run `corex epic show`.",
	})
}
