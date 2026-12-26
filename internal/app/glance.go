package app

import (
	"context"
	"maps"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/rex"
)

// The session watcher reads Rex twice a look, each time in one rex process
// (rex.Glance): what runs in the panes, before it reconciles the records,
// and what they show, for the watchdog. A glance only observes. Whatever
// acts on a pane (the watchdog's recovery, a doorbell, a placement, a
// departure) reads that pane anew through Env.Rex first.

// glanceTerm answers the pane reads of a look from its glance, and asks Rex
// for the ones the glance cannot say. A pane that gave the glance no answer
// is not asked again: it would cost the look its budget. It is handed to the
// reads that only observe, and never becomes the Rex of an Env that acts.
type glanceTerm struct {
	Terminal
	seen rex.Glance
}

// seenOr is what a glance saw, or alone's answer when it cannot say.
func seenOr[T any](s rex.Seen[T], alone func() (T, error)) (T, error) {
	if s.Read || s.Err != nil {
		return s.Value, s.Err
	}
	return alone()
}

// seenOrNone is seenOr for a read of something a pane may not report.
func seenOrNone[T any](s rex.Seen[*T], alone func() (T, bool, error)) (v T, ok bool, err error) {
	switch {
	case s.Err != nil || s.Read && s.Value == nil:
		return v, false, s.Err
	case s.Read:
		return *s.Value, true, nil
	}
	return alone()
}

func (t glanceTerm) Whoami(ctx context.Context) (rex.Server, error) {
	if t.seen.Instance.Read {
		return rex.Server{InstanceID: t.seen.Instance.Value}, nil
	}
	return t.Terminal.Whoami(ctx)
}

func (t glanceTerm) Foreground(ctx context.Context, block string) (rex.Process, bool, error) {
	return seenOrNone(t.seen.Panes[block].Foreground, func() (rex.Process, bool, error) { return t.Terminal.Foreground(ctx, block) })
}

func (t glanceTerm) Title(ctx context.Context, block string) (string, error) {
	return seenOr(t.seen.Panes[block].Title, func() (string, error) { return t.Terminal.Title(ctx, block) })
}

func (t glanceTerm) Size(ctx context.Context, block string) (rex.Size, error) {
	return seenOr(t.seen.Panes[block].Size, func() (rex.Size, error) { return t.Terminal.Size(ctx, block) })
}

func (t glanceTerm) InspectBlock(ctx context.Context, block string) (rex.Block, error) {
	for _, b := range t.seen.Blocks {
		if b.ID == block {
			return b, nil
		}
	}
	return t.Terminal.InspectBlock(ctx, block)
}

// glancePrograms is session key's layout and what runs in the panes of its
// recorded live agents.
func (e Env) glancePrograms(ctx context.Context, key core.SessionKey) (Session, glanceTerm, error) {
	return e.glance(ctx, key, rex.GlancePrograms, func(r agent) bool { return r.Server == key.Server && r.SessionID == key.SessionID })
}

// glanceScreens is s's layout now and what the panes of the agents its lead's
// watchdog supervises show. A pane that was silent in programs, the look's
// first glance, is not asked again: it stays silent for this look.
func (e Env) glanceScreens(ctx context.Context, s Session, programs glanceTerm) (Session, glanceTerm, error) {
	silent := map[string]rex.PaneGlance{}
	for id, p := range programs.seen.Panes {
		if err := p.Silence(); err != nil {
			silent[id] = rex.SilentPane(err)
		}
	}
	now, screens, err := e.glance(ctx, core.SessionKey{Server: s.server, SessionID: s.id}, rex.GlanceScreens, func(r agent) bool {
		_, mute := silent[r.BlockID]
		return !mute && s.holds(r) && core.RoleCaps(r.Role).Supervised
	})
	if err != nil {
		return Session{}, glanceTerm{}, err
	}
	maps.Copy(screens.seen.Panes, silent)
	return now, screens, nil
}

func (e Env) glance(ctx context.Context, key core.SessionKey, reads rex.GlanceReads, of func(agent) bool) (Session, glanceTerm, error) {
	recs, err := e.agents()
	if err != nil {
		return Session{}, glanceTerm{}, err
	}
	blocks := []string{}
	for _, r := range recs {
		if r.Live() && r.BlockID != "" && of(r) {
			blocks = append(blocks, r.BlockID)
		}
	}
	g, err := e.Rex.Glance(ctx, key.SessionID, blocks, reads)
	if err != nil {
		return Session{}, glanceTerm{}, err
	}
	return sessionOf(key.Server, key.SessionID, g.Blocks, g.Session), glanceTerm{Terminal: e.Rex, seen: g}, nil
}

// settled reports whether the glance at term leaves nothing to collect of
// the live rec: it shows rec's agent still running, or its pane gave no
// answer, which proves nothing. One it shows gone, or cannot say anything
// about, is for parkIfGone, which reads that pane anew before it parks.
func (e Env) settled(ctx context.Context, term glanceTerm, rec agent) bool {
	p, asked := term.seen.Panes[rec.BlockID]
	if !asked || !rec.Live() || !p.Foreground.Read && p.Foreground.Err == nil {
		return false
	}
	e.Rex = term
	_, gone, _ := e.goneIn(ctx, rec)
	return !gone
}
