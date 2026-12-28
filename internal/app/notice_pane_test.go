package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/rex"
)

// noticePanes records the block each notice of e leads to, "" for none.
func noticePanes(e *Env) *[]string {
	var panes []string
	show := e.Notify
	e.Notify = func(pane Location, title, text string) error {
		panes = append(panes, pane.Block)
		return show(pane, title, text)
	}
	return &panes
}

func wantPanes(t *testing.T, panes *[]string, want ...string) {
	t.Helper()
	if !slices.Equal(*panes, want) {
		t.Errorf("the notices lead to %q, want %q", *panes, want)
	}
}

// systemNotifier puts an osascript and a notify-send on PATH that add a line
// to a file, and has notices shown on goos. It returns how often they ran.
func systemNotifier(t *testing.T, goos string) (ran func() int) {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "ran")
	for _, n := range []string{"osascript", "notify-send"} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("#!/bin/sh\necho "+n+" >>'"+log+"'\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
	t.Setenv("COREX_NO_DESKTOP", "")
	was, diag := desktopOS, Diagnostics
	desktopOS, Diagnostics = goos, io.Discard
	t.Cleanup(func() { desktopOS, Diagnostics = was, diag })
	return func() int {
		b, err := os.ReadFile(log)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return strings.Count(string(b), "\n")
	}
}

// slowNotice is a Terminal whose pane never stops drawing, asked through a rex
// that takes all of rex.CancelGrace to end.
type slowNotice struct {
	Terminal
	asked *int
}

func (s slowNotice) Notify(ctx context.Context, _, _, _ string) error {
	*s.asked++
	<-ctx.Done()
	time.Sleep(rex.CancelGrace)
	return fmt.Errorf("%w: %w", rex.ErrNoNotice, ctx.Err())
}

// A notice is shown once: by its pane, or, when the pane cannot, as one that
// leads nowhere. COREX_NO_DESKTOP turns both off, and Linux has the second
// alone.
func TestANoticeIsShownOnceByItsPaneOrTheSystem(t *testing.T) {
	pane := Location{Server: fakeServer, Block: "block:g"}
	shown := []string{"block:g: corex | lead waits on you"}
	for _, c := range []struct {
		name   string
		goos   string
		pane   Location
		off    bool
		refuse error
		noRex  bool
		panes  []string
		system int
	}{
		{name: "its pane shows it", goos: "darwin", pane: pane, panes: shown},
		{name: "its pane cannot", goos: "darwin", pane: pane, refuse: fmt.Errorf("%w: gone", rex.ErrNoNotice), system: 1},
		{name: "no client reaches its server", goos: "darwin", pane: pane, noRex: true, system: 1},
		{name: "about no pane", goos: "darwin", system: 1},
		{name: "turned off", goos: "darwin", pane: pane, off: true},
		{name: "on Linux", goos: "linux", pane: pane, system: 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			ran := systemNotifier(t, c.goos)
			if c.off {
				t.Setenv("COREX_NO_DESKTOP", "1")
			}
			term := &fakeTerm{noticeErr: c.refuse}
			e := Env{Rex: term, RexOn: func(string) Terminal {
				if c.noRex {
					return nil
				}
				return term
			}}
			err := e.notify(context.Background(), c.pane, "corex", "lead waits on you")
			if c.off != errors.Is(err, errDesktopOff) || !c.off && err != nil {
				t.Errorf("notify: %v", err)
			}
			if !slices.Equal(term.notices, c.panes) || ran() != c.system {
				t.Errorf("shown by the pane %q, by the system %d times; want %q and %d", term.notices, ran(), c.panes, c.system)
			}
		})
	}
}

// A pane that does not stop drawing leaves the system's notifier its part of a
// Stop hook's budget, and is not asked when only that part is left.
func TestAPaneThatKeepsDrawingLeavesTheNoticeItsTime(t *testing.T) {
	for _, c := range []struct {
		budget time.Duration
		asked  int
	}{{3 * time.Second, 1}, {desktopReserve, 0}} {
		ran, asked := systemNotifier(t, "darwin"), 0
		e := Env{RexOn: func(string) Terminal { return slowNotice{asked: &asked} }}
		ctx, cancel := context.WithTimeout(context.Background(), c.budget)
		began := time.Now()
		err := e.notifyFrom(ctx, Location{Server: fakeServer, Block: "block:g"}, "corex", "turn_error")
		if left := c.budget - time.Since(began); err == nil || asked != c.asked || left < desktopReserve*9/10 {
			t.Errorf("of %s: %v, the pane was asked %d times, %s is left; want %d and %s", c.budget, err, asked, left, c.asked, desktopReserve)
		}
		cancel()
		if err := e.notify(context.Background(), Location{}, "corex", "turn_error"); err != nil || ran() != 1 {
			t.Errorf("notify: %v, the system's notifier ran %d times; want once", err, ran())
		}
	}
}
