package e2e

import (
	"context"
	"errors"
	"reflect"
	"syscall"
	"testing"
	"time"

	"github.com/loaful/corex/internal/rex"
)

// A glance's script against a real Rex server: it says of each pane what the
// reads of that pane alone say, says nothing of a block it cannot read, and
// fails as a whole once the server stops answering.
func TestAGlanceSaysWhatEachPaneSaysAlone(t *testing.T) {
	w := newWorld(t)
	tb, reviewer := goalTab(w)
	other := w.newTab("away", "implementer")
	w.ready("away")
	c := rex.Client{Bin: w.rexBin, Server: w.server}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	panes := []string{tb.first, reviewer}
	asked := append(append([]string{}, panes...), other.first, "block:none")
	// The panes are idle, but the last draw may still be on its way.
	w.until("the panes to be read the same alone and in a glance", 15*time.Second, func() bool {
		g, err := c.Glance(ctx, tb.session, asked, rex.GlanceScreens)
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range panes {
			p := g.Panes[id]
			st, ok, err1 := c.ProgramStatus(ctx, id)
			size, err2 := c.Size(ctx, id)
			screen, err3 := c.CaptureVT(ctx, id)
			if err := errors.Join(err1, err2, err3); err != nil {
				t.Fatal(err)
			}
			if !ok || p.Status.Value == nil || !reflect.DeepEqual(*p.Status.Value, st) || p.Size.Value != size || p.Screen.Value != screen {
				return false
			}
		}
		return true
	})

	g, err := c.Glance(ctx, tb.session, asked, rex.GlancePrograms)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range panes {
		fg, ok, err1 := c.Foreground(ctx, id)
		title, err2 := c.Title(ctx, id)
		if err := errors.Join(err1, err2); err != nil {
			t.Fatal(err)
		}
		if p := g.Panes[id]; !ok || p.Foreground.Value == nil || *p.Foreground.Value != fg || !p.Title.Read || p.Title.Value != title {
			t.Errorf("%s: the glance saw %+v, alone %+v %q", id, p, fg, title)
		}
	}
	// A block of another session and one that is no block are refused alike,
	// and neither is told as gone.
	for _, id := range []string{other.first, "block:none"} {
		if p := g.Panes[id]; p.Foreground.Read || p.Foreground.Err != nil {
			t.Errorf("%s: %+v", id, p.Foreground)
		}
	}
	blocks, err1 := c.ListBlocks(ctx, tb.session)
	session, err2 := c.InspectSession(ctx, tb.session)
	who, err3 := c.Whoami(ctx)
	if err := errors.Join(err1, err2, err3); err != nil {
		t.Fatal(err)
	}
	if len(g.Blocks) != len(blocks) || g.Session.Value.Label != session.Label || len(g.Session.Value.Windows) != len(session.Windows) || g.Instance.Value != who.InstanceID {
		t.Errorf("the layout: glance %+v %+v %q, alone %+v %+v %q", g.Blocks, g.Session, g.Instance.Value, blocks, session, who.InstanceID)
	}

	if _, err := c.Glance(ctx, "session:none", nil, rex.GlancePrograms); !errors.Is(err, rex.ErrNotFound) {
		t.Errorf("a session that is gone: %v", err)
	}
	// Stopped, the server holds its socket open and answers nothing.
	if err := w.srv.Process.Signal(syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	_, err = c.Glance(ctx, tb.session, asked, rex.GlanceScreens)
	took := time.Since(began)
	if err := w.srv.Process.Signal(syscall.SIGCONT); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(err, rex.ErrUnreachable) || took > 9*time.Second {
		t.Errorf("a stalled server: %v after %v", err, took)
	}
	w.stopServer()
	if _, err := c.Glance(ctx, tb.session, asked, rex.GlanceScreens); !errors.Is(err, rex.ErrUnreachable) {
		t.Errorf("a server that is gone: %v", err)
	}
}
