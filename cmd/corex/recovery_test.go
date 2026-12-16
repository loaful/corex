package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/app"
	"github.com/loaful/corex/internal/cli"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/fault"
	"github.com/loaful/corex/internal/rex"
)

const recoveryBlock = "block:01a1eac4-f234-7985-8bef-2ea92c753265"

// forbiddenNext are what a recovery never offers an agent: a forced or
// tearing-down command, or one of another role.
var forbiddenNext = []string{"--force", "epic close", "epic open", "epic list", "agent cleanup", "agent collect", "--asked"}

func checkRecovery(t *testing.T, what, hint, next string) {
	t.Helper()
	if hint == "" {
		t.Errorf("%s: no hint", what)
	}
	for _, bad := range forbiddenNext {
		if strings.Contains(next, bad) {
			t.Errorf("%s: next_action %q offers %q", what, next, bad)
		}
	}
	for _, bad := range []string{"--force", "cleanup", "epic close"} {
		if strings.Contains(hint, bad) {
			t.Errorf("%s: hint %q offers %q", what, hint, bad)
		}
	}
}

// A dialog or a slow start may still end adopted: agent await reports it.
// An agent that exited is not waited for.
func TestNotAdoptedRecovery(t *testing.T) {
	for status, next := range map[core.StartupStatus]string{
		core.StartupTrust:   "corex agent await " + recoveryBlock,
		core.StartupBlocked: "corex agent await " + recoveryBlock,
		core.StartupTimeout: "corex agent await " + recoveryBlock,
		core.StartupExited:  "",
	} {
		hint, got := notAdoptedRecovery(recoveryBlock, status)
		checkRecovery(t, string(status), hint, got)
		if got != next {
			t.Errorf("%s: next %q, want %q", status, got, next)
		}
	}
}

// epic open and revive that left a started session answer partial_start
// (exit 7) with the session's data, its id, and its view as next_action;
// the same --op-id is named only when the run had one. An open that
// started no session is its own error.
func TestPartialStartPointsAtTheEpicsView(t *testing.T) {
	const sess = "session:01a1eac4-f222-7d79-9291-9a8a86d39ec3"
	const hub = "/Users/u/my hub's dir"
	const view = "corex epic show " + sess + ` --hub '/Users/u/my hub'\''s dir'`
	notReady := app.EpicResult{SessionID: sess, Linked: true, Hub: hub, Lead: app.EpicLead{Status: core.StartupTimeout}}
	reviveHalf := app.ReviveResult{SessionID: sess, Linked: true, Hub: hub, Agents: []app.ReviveAgent{{Handle: "codex-02", Action: app.ReviveRespawned, Status: string(core.StartupTrust)}}}
	type outcome struct {
		name, next string
		res        cli.Result
		err        error
		opID       string
	}
	var cases []outcome
	add := func(name, opID, next string, res cli.Result, err error) {
		cases = append(cases, outcome{name, next, res, err, opID})
	}
	r, err := epicOpened(notReady, nil, "", false)
	add("open not ready", "", view, r, err)
	r, err = epicOpened(notReady, errors.New("link the Epic: disk full"), "me:open-1", false)
	add("open then failed", "me:open-1", view, r, err)
	r, err = epicOpened(notReady, nil, "", true)
	add("open by a personal agent", "", "corex epic show "+sess, r, err)
	unlinked := notReady
	unlinked.Linked = false
	r, err = epicOpened(unlinked, errors.New("link: disk full"), "", false)
	add("open whose link failed", "", "", r, err)
	noHub := app.EpicResult{SessionID: sess, NoHub: true, Lead: app.EpicLead{Status: core.StartupTimeout}}
	r, err = epicOpened(noHub, nil, "", false)
	add("open with no Hub", "", "corex epic show "+sess, r, err)
	r, err = epicRevived(reviveHalf, nil, "", 90*time.Second, false)
	add("revive not ready", "", view, r, err)
	r, err = epicRevived(reviveHalf, errors.New("mail the lead: amq down"), "me:revive-1", 90*time.Second, false)
	add("revive then failed", "me:revive-1", view, r, err)
	for _, c := range cases {
		f, ok := fault.As(c.err)
		if !ok || f.Code != fault.PartialStart || f.Exit() != 7 {
			t.Fatalf("%s: %v, want partial_start", c.name, c.err)
		}
		if c.res.Data == nil || f.Details["session_id"] != sess || f.NextAction != c.next {
			t.Errorf("%s: data %v details %v next %q", c.name, c.res.Data, f.Details, f.NextAction)
		}
		checkRecovery(t, c.name, f.Hint, f.NextAction)
		if (c.opID != "") != strings.Contains(f.Hint, "same --op-id "+c.opID) {
			t.Errorf("%s: hint %q and op id %q", c.name, f.Hint, c.opID)
		}
	}
	if _, err := epicOpened(app.EpicResult{}, app.ErrUsage, "", false); !errors.Is(err, app.ErrUsage) {
		t.Errorf("an open that started nothing: %v", err)
	}
	if r, err := epicRevived(app.ReviveResult{SessionID: sess}, errors.New("refused"), "", time.Second, false); err == nil || r.Data != nil {
		t.Errorf("a revive that touched nothing: %+v %v", r, err)
	}
}

// goneBlocks is a Rex whose every block is gone: an agent launched there
// exited before adoption.
type goneBlocks struct{ app.Terminal }

func (goneBlocks) Whoami(context.Context) (rex.Server, error) {
	return rex.Server{InstanceID: "t", Endpoint: "unix:///t.sock"}, nil
}

func (goneBlocks) Foreground(context.Context, string) (rex.Process, bool, error) {
	return rex.Process{}, false, rex.ErrNotFound
}

// A council seat whose agent exited before adoption, seen through the real
// wait: seat_failed (exit 7) naming the seat's block and startup, with the
// seats in data and no await to offer.
func TestCouncilSeatThatExitedIsSeatFailed(t *testing.T) {
	isolate(t)
	stubTools(t)
	env, err := app.NewEnv("")
	if err != nil {
		t.Fatal(err)
	}
	env.Rex = goneBlocks{}
	c := &cli.Ctx{Context: context.Background()}
	res := app.SummonResult{Action: "council", Seats: []app.SeatResult{{Harness: core.Codex, Action: "start", Block: recoveryBlock}}}
	out, err := summonCouncil(c, env, app.Location{Server: "unix:///t.sock"}, app.SummonRequest{Council: true, Kind: "review_request"}, res, time.Second)
	f, ok := fault.As(err)
	if !ok || f.Code != fault.SeatFailed || f.Exit() != 7 {
		t.Fatalf("%v, want seat_failed", err)
	}
	if f.Details["block"] != recoveryBlock || f.Details["startup"] != core.StartupExited || f.NextAction != "" {
		t.Errorf("details %v next %q", f.Details, f.NextAction)
	}
	checkRecovery(t, "exited seat", f.Hint, f.NextAction)
	d, _ := out.Data.(map[string]any)
	if seats, _ := d["seats"].([]app.SeatResult); len(seats) != 1 || seats[0].Startup != core.StartupExited {
		t.Errorf("data %v", out.Data)
	}
}

// agent await through the CLI, on a Rex whose block is gone: not_adopted
// (exit 7) with the status in details and a hint, but no next_action: its
// own would be this same wait. Human mode prints the details on stderr.
func TestAgentAwaitNotAdoptedHasNoRetryOfItself(t *testing.T) {
	isolate(t)
	stubTools(t)
	script := filepath.Join(t.TempDir(), "rex")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ncase \"$*\" in\n*whoami*) echo '{\"instance_id\":\"t\",\"endpoint\":\"unix:///t.sock\"}' ;;\n*) echo 'no such block' >&2; exit 3 ;;\nesac\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COREX_REX", script)
	code, env := machine(t, "agent", "await", recoveryBlock, "--timeout", "5s")
	if code != 7 || env.Error == nil || env.Error.Code != "not_adopted" || env.Error.NextAction != nil || env.Error.Hint == "" || env.Error.Details["status"] != "exited" {
		t.Fatalf("exit %d: %+v", code, env.Error)
	}
	r := invoke(t, "", "agent", "await", recoveryBlock, "--timeout", "5s", "--text")
	if r.code != 7 || !strings.Contains(r.stderr, "corex: status: exited\n") || !strings.Contains(r.stderr, "corex: hint: ") || strings.Contains(r.stderr, "corex: next:") {
		t.Fatalf("human mode: exit %d stderr %q", r.code, r.stderr)
	}
}

// consult close names exactly one of a block, --receipt, or --op-id, and
// --force only with a block; each is refused before any Rex or amq call.
func TestConsultCloseNamesOneTarget(t *testing.T) {
	isolate(t)
	stubTools(t)
	check(t, []want{
		{[]string{"consult", "close"}, 2, "usage"},
		{[]string{"consult", "close", recoveryBlock, "--op-id", "op:1"}, 2, "usage"},
		{[]string{"consult", "close", "--receipt", "a1b2c3d4", "--op-id", "op:1"}, 2, "usage"},
		{[]string{"consult", "close", "--op-id", "op:1", "--force"}, 2, "usage"},
		{[]string{"consult", "close", "--receipt", "../bad"}, 2, "invalid_input"},
	})
}

// shellWord's output is one word that a POSIX shell reads back as its input.
func TestShellWordRoundTrips(t *testing.T) {
	for _, s := range []string{"/plain/dir", "/Users/u/my hub's dir", "a b", `$HOME`, "x;rm -rf y", `back\slash`, "tab\there", "'"} {
		out, err := exec.Command("sh", "-c", `printf '%s|' `+shellWord(s)).Output()
		if err != nil || string(out) != s+"|" {
			t.Errorf("%q: %q (%v)", s, out, err)
		}
	}
}
