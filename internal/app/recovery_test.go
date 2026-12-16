package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
)

// A launch whose Rex reply was lost fails uncertain_binding with its receipt
// and the dismissal as next_action; once dismissed, its op id replays as a
// closed consult and opens nothing. A dry run dismisses nothing, a bound
// launch is closed by its block, and an unknown receipt is not found.
func TestDismissUnboundConsult(t *testing.T) {
	e, term, _, personal := consultWorld(t)
	ctx := context.Background()
	bound := openConsult(t, e, personal, "bound")
	term.mu.Lock()
	term.launchThenFail = errors.New("rex timed out")
	term.mu.Unlock()
	if _, err := e.OpenConsult(ctx, personal, ConsultRequest{Name: "lost", Harness: "claude", Asked: "x", OpID: "op:lost"}); err == nil {
		t.Fatal("a lost reply reported a consult")
	}
	term.mu.Lock()
	term.launchThenFail = nil
	term.mu.Unlock()
	launched := len(term.launches)
	_, err := e.OpenConsult(ctx, personal, ConsultRequest{Name: "lost", Harness: "claude", Asked: "x", OpID: "op:lost"})
	f, ok := fault.As(err)
	if !ok || f.Details["reason"] != "uncertain_binding" || f.Details["receipt_id"] == "" || f.Hint == "" {
		t.Fatalf("a retry after a lost reply: %+v", f)
	}
	receipt := f.Details["receipt_id"].(string)
	// The next action names the receipt, one shell word whatever the op id
	// holds (an op id may hold spaces).
	if f.NextAction != "corex consult close --receipt "+receipt || strings.ContainsAny(receipt, " '\"\\") {
		t.Fatalf("next %q for receipt %q", f.NextAction, receipt)
	}

	if r, err := e.DismissUnbound(ctx, personal, "", "op:lost", true); err != nil || r.Action != "closed" || r.Receipt != receipt || !r.DryRun {
		t.Fatalf("dry dismissal: %+v %v", r, err)
	}
	if _, err := e.OpenConsult(ctx, personal, ConsultRequest{Name: "lost", Harness: "claude", Asked: "x", OpID: "op:lost"}); func() bool { _, r := faultOf(err); return r != "uncertain_binding" }() {
		t.Fatalf("a dry dismissal changed the receipt: %v", err)
	}
	if r, err := e.DismissUnbound(ctx, personal, "", "op:lost", false); err != nil || r.Action != "closed" {
		t.Fatalf("dismissal: %+v %v", r, err)
	}
	res, err := e.OpenConsult(ctx, personal, ConsultRequest{Name: "lost", Harness: "claude", Asked: "x", OpID: "op:lost"})
	if err != nil || !res.Replayed || res.Status != store.ConsultClosed || len(term.launches) != launched {
		t.Fatalf("the dismissed op id replays closed and opens nothing: %+v %v, %d launches", res, err, len(term.launches))
	}
	if r, err := e.DismissUnbound(ctx, personal, receipt, "", false); err != nil || r.Action != "already_closed" {
		t.Fatalf("a second dismissal by receipt: %+v %v", r, err)
	}
	_, err = e.DismissUnbound(ctx, personal, bound.Receipt(), "", false)
	if f, ok := fault.As(err); !ok || f.Code != fault.Conflict || f.Details["reason"] != "consult_bound" || f.NextAction != "corex consult close "+bound.Block {
		t.Fatalf("a bound receipt: %v", err)
	}
	if rc, _, _ := e.Store.Consult(bound.Receipt()); !rc.Open() {
		t.Fatal("refusing a bound receipt closed it")
	}
	if _, err := e.DismissUnbound(ctx, personal, "nosuch", "", false); func() bool { c, _ := faultOf(err); return c != fault.NotFound }() {
		t.Fatalf("an unknown receipt: %v", err)
	}
}

// blockFails is a Terminal whose Foreground of one block fails, as a Rex
// that stops answering for it.
type blockFails struct {
	Terminal
	block string
}

// errStopped is blockFails' failure.
var errStopped = errors.New("rex stopped answering")

func (b blockFails) Foreground(ctx context.Context, block string) (rex.Process, bool, error) {
	if block == b.block {
		return rex.Process{}, false, errStopped
	}
	return b.Terminal.Foreground(ctx, block)
}

// One seat whose wait fails stops neither the others' waits nor their mail:
// every adopted seat gets the request, the failed seat says why, and the
// wait's error is still the council's.
func TestAwaitCouncilMailsEveryAdoptedSeatPastAFailedOne(t *testing.T) {
	e, term, loc := summonWorld(t)
	e.LookPath = installedOnly(core.Codex, core.Agy, core.Claude)
	res := summon(t, e, loc, "reviewer", councilOf(func(r *SummonRequest) { r.Asked = "council 审一下" }))
	if len(term.launches) != 3 {
		t.Fatalf("launches %d", len(term.launches))
	}
	first := adoptLaunch(t, e, term, term.launches[0], core.Codex, "seat-0")
	last := adoptLaunch(t, e, term, term.launches[2], core.Claude, "seat-2")
	e.Rex = blockFails{Terminal: term, block: res.Seats[1].Block}
	err := e.AwaitCouncil(context.Background(), loc, SummonRequest{Kind: "review_request", Subject: "look at #42"}, &res, time.Second)
	if !errors.Is(err, errStopped) {
		t.Fatalf("the council's error %v, want the failed seat's wait's", err)
	}
	if s := res.Seats[1]; s.Error == "" || s.Mailed {
		t.Fatalf("the failed seat: %+v", s)
	}
	for i, h := range map[int]core.Handle{0: first.Handle, 2: last.Handle} {
		if s := res.Seats[i]; s.Handle != h || !s.Mailed || s.Error != "" {
			t.Fatalf("seat %d: %+v", i, s)
		}
		if n := len(unread(t, e, string(h))); n != 1 {
			t.Fatalf("%s has %d mails", h, n)
		}
	}
	if len(res.Handles) != 2 {
		t.Fatalf("handles %v", res.Handles)
	}
}

// An open whose Hub link could not be written says it is not linked, so
// nothing downstream offers a view the cockpit would refuse (S2-2).
func TestAnOpenWhoseLinkFailedIsNotLinked(t *testing.T) {
	e, _, _, goal := openEpicWorld(t)
	hub := physical(t, t.TempDir())
	adoptPane(t, e, "block:epic-1-1", "claude-03", implementerRole)
	if err := os.MkdirAll(e.Paths.Extensions(), 0o700); err != nil {
		t.Fatal(err)
	}
	// A regular file where the links directory goes: PutLink fails.
	if err := os.WriteFile(filepath.Join(e.Paths.Extensions(), "links"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := e.OpenEpicFor(ctx, theUser, EpicRequest{Name: "login", Dir: filepath.Dir(goal), Goal: goal, Asked: "run it", Hub: hub})
	if err == nil || !strings.Contains(err.Error(), "link") || res.SessionID == "" {
		t.Fatalf("open: %+v %v", res, err)
	}
	if res.Linked {
		t.Fatalf("an open whose link failed reports linked: %+v", res)
	}
}
