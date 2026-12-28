package app

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/logs"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
)

// The watchdog's third look, at every live agent of a led session, the lead
// included: one that waits on the user, mail pending or not. It is the one
// owner of this shape; the undelivered-mail path leaves it to it. Zero keys.
//
// Most waits are at a permission or trust dialog, and only the user can answer
// one: they are told at once, by a desktop notice that leads to the pane, and
// no agent is (tellDialog). The harnesses report such a dialog to Rex as they
// draw it, so the watcher follows these reports beside its looks
// (followDialogs); a look finds what a report did not bring.
//
// Any other wait (a question, a sign-in, one its status does not name) goes to
// the lead once it was held for StuckFor. A blocked lead cannot read mail:
// another family in the session is told, and the desktop.
//
// Each wait is told once, and logs/blocked.log has a line of it with its
// times, so the user finds when the run stopped.

// wait is what an agent waits on the user for; the zero one is nothing.
type wait struct {
	what string
	// dialog names the permission or trust dialog it waits at, "" for another
	// wait. Two in a row that ask for the same have the same name.
	dialog string
	// since is when the dialog's harness reported it; zero when only the screen
	// shows it.
	since time.Time
	asks  string // what the dialog asks for (core.DialogAsks)
}

const (
	// onScreen starts the name of a dialog known by what the screen shows: a
	// trust dialog, which its harness may report late or not at all, and one
	// that is not reported.
	onScreen = "screen:"
	// starting starts HealthMark.BlockedBy of an agent that is not adopted
	// yet; its process id follows.
	starting = "starting "
)

func waitOf(act core.AgentActivity) wait {
	a, ok := act.(core.AwaitingUser)
	switch {
	case !ok:
		return wait{}
	case !a.Dialog():
		return wait{what: a.What}
	}
	w := wait{what: a.What, dialog: onScreen + cmp.Or(a.Trust, a.Kind), asks: core.DialogAsks(a.Trust, "")}
	if a.Cause == core.AwaitStatus {
		w.since, w.asks = a.ReportedAt, core.DialogAsks(a.Trust, a.Msg)
		if a.Trust == "" {
			// The message may hold a command, which has no place in a state file.
			sum := sha256.Sum256([]byte(a.Kind + "\x00" + a.Msg))
			w.dialog = "status:" + hex.EncodeToString(sum[:8])
		}
	}
	return w
}

func (e Env) blocked(ctx context.Context, orch agent, s Session, term Terminal, rec agent) error {
	snap, err := e.assessActivity(ctx, activityRequest{Terminal: term, Agent: &rec, Block: rec.BlockID, Policy: FullScreen})
	if err != nil {
		return err
	}
	w := waitOf(snap.Activity)
	if w.dialog != "" {
		return e.tellDialogOf(ctx, orch, rec, w, snap.VT, e.dialogStands())
	}
	if !core.RoleCaps(rec.Role).Supervised {
		w = wait{} // no other wait of its is the lead's to hear of
	}
	desktop, err := e.tellBlocked(ctx, orch, s, rec, w, snap.VT)
	if desktop != "" {
		e.desktop(ctx, rec.pane(), "corex", desktop)
	}
	return err
}

// episode is mark after a look saw by, an agent run, wait on w: the episode
// goes on, ends, or begins. Mail coming or going does not end one, and neither
// does the adoption of an agent that still waits at the dialog it started at.
func episode(mark store.HealthMark, by string, w wait, now time.Time) store.HealthMark {
	if w.dialog != "" && mark.BlockedOn == w.dialog && strings.HasPrefix(mark.BlockedBy, starting) && !strings.HasPrefix(by, starting) &&
		(w.since.IsZero() || !w.since.After(mark.BlockedSince)) {
		mark.BlockedBy = by
	}
	if w.what == "" || mark.BlockedBy != by || mark.BlockedOn != w.dialog {
		mark.BlockedSince, mark.BlockedTold, mark.BlockedBy, mark.BlockedOn = time.Time{}, false, "", ""
	}
	if w.what != "" && mark.BlockedSince.IsZero() {
		mark.BlockedSince, mark.BlockedBy, mark.BlockedOn = now, by, w.dialog
		if !w.since.IsZero() && w.since.Before(now) {
			mark.BlockedSince = w.since
		}
	}
	return mark
}

// tellBlocked advances rec's episode under LockHealth by w, which is at no
// dialog, mailing the notice once and recording it only once sent. It returns
// what the desktop should hear, told after the lock is released.
func (e Env) tellBlocked(ctx context.Context, orch agent, s Session, rec agent, w wait, vt string) (desktop string, err error) {
	unlock, err := e.Store.LockHealth(ctx, rec.BlockID)
	if err != nil {
		return "", err
	}
	defer unlock()
	was, err := e.Store.HealthMark(rec.BlockID)
	if err != nil {
		return "", err
	}
	now := e.Now()
	mark := episode(was, turnKey(rec), w, now)
	if mark != was {
		if err := e.Store.PutHealthMark(rec.BlockID, mark); err != nil {
			return "", err
		}
	}
	if w.what == "" || mark.BlockedTold || now.Sub(mark.BlockedSince) < core.StuckFor {
		return "", nil
	}
	lines := lastLines(vt, core.ReportLines)
	e.blockedLog(orch, rec, w.what, mark.BlockedSince, lines)
	subject, body := core.BlockedNotice(peerOf(rec), w.what, mark.BlockedSince, lines, now)
	if rec.Handle == orch.Handle {
		if other, ok := e.otherFamily(s, rec, orch); ok {
			body += "\n\nSent to you because the lead " + string(orch.Handle) + " is the one waiting and cannot read mail."
			if err := e.sendSystem(ctx, rec.Handle, other.Handle, subject, body); err != nil {
				return "", err
			}
		}
		desktop = "lead " + string(rec.Handle) + " waits on you: " + w.what
	} else if err := e.sendSystem(ctx, rec.Handle, orch.Handle, subject, body); err != nil {
		return "", err
	}
	e.wdLog(orch, rec, "blocked", "", w.what)
	mark.BlockedTold = true
	return desktop, e.Store.PutHealthMark(rec.BlockID, mark)
}

// asker is who waits at a dialog.
type asker struct {
	pane    Location
	by      string // the agent run whose episode it is (HealthMark.BlockedBy)
	name    string // as the notice calls it
	session string
}

// tellDialogOf tells the user of the dialog w of rec, an agent of orch's
// session, once it stands for stands.
func (e Env) tellDialogOf(ctx context.Context, orch, rec agent, w wait, vt string, stands time.Duration) error {
	name := string(rec.Handle)
	if rec.Role != "" {
		name += " (" + rec.Role + ")"
	}
	who := asker{pane: rec.pane(), by: turnKey(rec), name: name, session: rec.SessionID}
	since, told, err := e.tellDialog(ctx, who, w, stands)
	if told {
		e.blockedLog(orch, rec, w.what, since, lastLines(vt, core.ReportLines))
		e.wdLog(orch, rec, "blocked", "", w.what)
	}
	return err
}

// tellDialog tells the user's desktop, once, of the dialog w that who waits at,
// when it has stood for stands; since is when it came up. Whoever looks first
// claims the notice under LockHealth and shows it after; one that cannot be
// shown gives the claim back, for the next look to try.
func (e Env) tellDialog(ctx context.Context, who asker, w wait, stands time.Duration) (since time.Time, told bool, err error) {
	var due bool
	err = e.updateMark(ctx, who.pane.Block, func(mark store.HealthMark) store.HealthMark {
		if !w.since.IsZero() && !w.since.After(mark.DialogOver) {
			return mark // read before the dialog went
		}
		now := e.Now()
		mark = episode(mark, who.by, w, now)
		since = mark.BlockedSince
		due = !mark.BlockedTold && now.Sub(since) >= stands
		mark.BlockedTold = mark.BlockedTold || due
		return mark
	})
	if err != nil || !due {
		return since, false, err
	}
	epic := ""
	if lc, ok, err := e.Store.EpicLifecycle(who.session); err == nil && ok {
		epic = oneLine(lc.Name, notifySummaryMax)
	}
	title, text := core.DialogNotice(who.name, epic, w.asks)
	if err := e.notify(ctx, who.pane, title, text); err != nil && !errors.Is(err, errDesktopOff) {
		back, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		return since, false, errors.Join(fmt.Errorf("the notice of a dialog is not shown yet: %w", err),
			e.updateMark(back, who.pane.Block, func(mark store.HealthMark) store.HealthMark {
				if mark.BlockedBy == who.by && mark.BlockedOn == w.dialog && mark.BlockedSince.Equal(since) {
					mark.BlockedTold = false
				}
				return mark
			}))
	}
	return since, true, nil
}

// dialogOver ends the episode of the dialog in block: its program, which had
// reported it, reported at the time at that it no longer waits. The next dialog
// there is another one, even when it asks for the same. One known by the screen
// ends when a look finds it gone: its program may report nothing of it.
func (e Env) dialogOver(ctx context.Context, block string, at time.Time) error {
	return e.updateMark(ctx, block, func(mark store.HealthMark) store.HealthMark {
		if mark.BlockedOn == "" || strings.HasPrefix(mark.BlockedOn, onScreen) || !at.After(mark.BlockedSince) {
			return mark
		}
		mark = episode(mark, "", wait{}, at)
		mark.DialogOver = at
		return mark
	})
}

// updateMark changes block's mark under LockHealth, writing it only when it
// changed.
func (e Env) updateMark(ctx context.Context, block string, change func(store.HealthMark) store.HealthMark) error {
	unlock, err := e.Store.LockHealth(ctx, block)
	if err != nil {
		return err
	}
	defer unlock()
	was, err := e.Store.HealthMark(block)
	if err != nil {
		return err
	}
	mark := change(was)
	if mark == was {
		return nil
	}
	return e.Store.PutHealthMark(block, mark)
}

// followDialogs tells of each dialog in session key as it comes, until ctx
// ends: a block that reports blocked is looked at once a dialog would have
// stood long enough, and one that reports anything else is at none any more. A
// follower that ends is started again; meanwhile the watcher's looks do alone.
func (e Env) followDialogs(ctx context.Context, key core.SessionKey) {
	var looks sync.WaitGroup
	defer looks.Wait()
	for {
		err := e.Rex.FollowStatus(ctx, key.SessionID, func(r rex.StatusReport) {
			if core.AgentState(r.State) != core.StateBlocked {
				if err := e.dialogOver(ctx, r.Block, r.At); err != nil && ctx.Err() == nil {
					fmt.Fprintf(Diagnostics, "the dialog of %s is over: %v\n", r.Block, err)
				}
				return
			}
			looks.Go(func() {
				if !sleep(ctx, e.dialogStands()) {
					return
				}
				if err := e.lookForDialog(ctx, key, r.Block); err != nil && ctx.Err() == nil {
					fmt.Fprintf(Diagnostics, "look for a dialog in %s: %v\n", r.Block, err)
				}
			})
		})
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			fmt.Fprintf(Diagnostics, "%v\n", err)
		}
		if !sleep(ctx, watchEvery) {
			return
		}
	}
}

// lookForDialog tells of the dialog in block when a live agent of session key
// waits at one there, whatever its role: it is the user who hears of it, not
// the lead.
func (e Env) lookForDialog(ctx context.Context, key core.SessionKey, block string) error {
	ctx, cancel := context.WithTimeout(ctx, watchBudget)
	defer cancel()
	rec, ok, err := e.agentIn(Location{Server: key.Server, Block: block})
	if err != nil || !ok || !rec.Live() || rec.SessionID != key.SessionID {
		return err
	}
	snap, err := e.assessActivity(ctx, activityRequest{Agent: &rec, Block: block, Policy: FullScreen})
	if err != nil {
		return err
	}
	w := waitOf(snap.Activity)
	if w.dialog == "" {
		return nil // the watcher's looks have the other waits
	}
	lead, _ := e.liveLead(key) // the logs name it; the user hears without one
	return e.tellDialogOf(ctx, lead, rec, w, snap.VT, e.dialogStands())
}

// startsAtDialog tells the user of the dialog w that an agent just started in
// at waits at before it was adopted, so before any watcher knows it. The wait
// for its start ends with this, so it stays until the dialog stood long enough,
// also when ctx ends: nobody else would look again.
func (e Env) startsAtDialog(ctx context.Context, at Location, kind core.Kind, w wait) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), e.dialogStands()+watchBudget)
	defer cancel()
	who := asker{pane: at, by: starting, name: "A new agent"}
	if kind != "" {
		who.name = "A new " + string(kind)
	}
	if p, ok, err := e.Rex.Foreground(ctx, at.Block); err == nil && ok {
		who.by += strconv.Itoa(p.PID)
	}
	if b, err := e.Rex.InspectBlock(ctx, at.Block); err == nil {
		who.session = b.SessionID
	}
	since, _, err := e.tellDialog(ctx, who, w, e.dialogStands())
	if left := e.dialogStands() - e.Now().Sub(since); err == nil && left > 0 {
		_ = sleep(ctx, left)
		var o core.StartupObservation
		if o, err = e.observeStartup(ctx, at, kind); err == nil && o.Handle == "" {
			if w = waitOf(o.Activity); w.dialog != "" {
				_, _, err = e.tellDialog(ctx, who, w, e.dialogStands())
			} else {
				err = e.updateMark(ctx, at.Block, func(mark store.HealthMark) store.HealthMark { return episode(mark, who.by, wait{}, e.Now()) })
			}
		}
	}
	if err != nil {
		fmt.Fprintf(Diagnostics, "the dialog that %s starts at: %v\n", at.Block, err)
	}
}

// blockedLog keeps one line per wait that was told in logs/blocked.log: when
// it was, since when, who, what, and the screen's last lines.
func (e Env) blockedLog(orch, rec agent, what string, since time.Time, lines []string) {
	line := fmt.Sprintf("%s since %s: %s (lead %s) %s | %s", e.Now().UTC().Format(time.RFC3339), since.UTC().Format(time.RFC3339), rec.Handle, orch.Handle, what, strings.Join(lines, " | "))
	_ = logs.Append(filepath.Join(e.Paths.Logs(), "blocked.log"), []byte(line))
}
