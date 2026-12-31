package app

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/install"
	"github.com/loaful/corex/internal/store"
)

// stateFiles is every entry under the state directory: regular files with
// their contents, symlinks with their link target, and other non-regular
// entries (such as a live amq waker's Unix domain socket) with their file
// mode. Lock files are left out: a preview may take a lock (§3.7), it leaves
// no state beside it.
func stateFiles(t *testing.T, e Env) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(e.Paths.Home, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.HasSuffix(p, ".lock") {
			return err
		}
		mode := d.Type()
		switch {
		case mode.IsRegular():
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			files[p] = "file:" + string(b)
		case mode&fs.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			files[p] = "symlink:" + target
		default:
			files[p] = "mode:" + mode.String()
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// settledState is stateFiles once every waker has started and every session
// watcher a fixture's adoption spawned has written its log: the watcher
// appends after the spawn returns, which must not count as the command under
// test writing.
func settledState(t *testing.T, e Env) map[string]string {
	t.Helper()
	awaitWakersStarted(t, e)
	// A waker's log that is still empty, or a supervisor's log whose content
	// changed since the look before, is a process still starting: the
	// supervisor a Join starts writes its first line as it comes up.
	sup := map[string]string{}
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		pending := false
		logs, _ := filepath.Glob(filepath.Join(e.Paths.Logs(), "watch-*.log"))
		for _, l := range logs {
			if st, err := os.Stat(l); err == nil && st.Size() == 0 {
				pending = true
			}
		}
		sups, _ := filepath.Glob(filepath.Join(e.Paths.Logs(), "supervisor-*.log"))
		now := map[string]string{}
		for _, l := range sups {
			b, err := os.ReadFile(l)
			if err != nil {
				continue
			}
			now[l] = string(b)
			if prev, ok := sup[l]; !ok || prev != now[l] {
				pending = true
			}
		}
		sup = now
		if !pending {
			break
		}
	}
	return stateFiles(t, e)
}

func sameState(t *testing.T, what string, before, after map[string]string) {
	t.Helper()
	if maps.Equal(before, after) {
		return
	}
	for k, v := range after {
		if prev, ok := before[k]; !ok || prev != v {
			t.Errorf("%s changed %s", what, k)
		}
	}
	for k := range before {
		if _, ok := after[k]; !ok {
			t.Errorf("%s removed %s", what, k)
		}
	}
}

// --dry-run runs a mutator's whole resolution and every guard, then stops
// before its effect: each preview below leaves the state directory as it
// was, and asks Rex to kill, close, launch, or open nothing, and amq to
// deliver nothing.
func TestDryRunWritesNothing(t *testing.T) {
	ctx := context.Background()
	t.Run("epic close", func(t *testing.T) {
		e, term, loc := closeWorld(t)
		before := settledState(t, e)
		op, err := asPane(e, loc.Block).ResolveOperator(locEnv(loc))
		if err != nil {
			t.Fatal(err)
		}
		res, err := e.CloseEpicFor(ctx, op, CloseRequest{Session: "session:epic", Asked: "close it", DryRun: true})
		if err != nil || !res.DryRun {
			t.Fatalf("preview: %+v %v", res, err)
		}
		sameState(t, "epic close --dry-run", before, stateFiles(t, e))
		if len(term.killed) != 0 || len(term.closed) != 0 {
			t.Errorf("killed %v closed %v", term.killed, term.closed)
		}
	})
	t.Run("epic link, unlink, handback", func(t *testing.T) {
		e, _, loc := closeWorld(t)
		before := settledState(t, e)
		if _, changed, err := e.PreviewLink(ctx, loc, "session:epic", false); err != nil || !changed {
			t.Fatalf("unlink preview: changed=%v %v", changed, err)
		}
		if _, changed, err := e.PreviewLink(ctx, loc, "session:epic", true); err != nil || changed {
			t.Fatalf("link preview of a linked Epic: changed=%v %v", changed, err)
		}
		if h, err := e.PreviewHandBack(Location{Block: "block:o"}, "## Review queue\n"); err != nil || h.By == "" || h.Digest == "" {
			t.Fatalf("handback preview: %+v %v", h, err)
		}
		if _, err := e.PreviewHandBack(Location{Block: "block:w"}, "report"); err == nil {
			t.Error("a worker's handback preview passed the lead check")
		}
		sameState(t, "link, unlink, handback --dry-run", before, stateFiles(t, e))
	})
	t.Run("agent retire", func(t *testing.T) {
		e, term, _, fake := retireWorld(t)
		before := settledState(t, e)
		res, err := e.Retire(ctx, Location{Block: "block:o"}, RetireRequest{Handle: "codex-03", DryRun: true})
		if err != nil || !res.DryRun || res.Action != RetireRetired {
			t.Fatalf("preview: %+v %v", res, err)
		}
		sameState(t, "agent retire --dry-run", before, stateFiles(t, e))
		if len(term.closed) != 0 || fake.Waker(e.Paths.Root(), "codex-03").Status == "missing" {
			t.Errorf("closed %v, waker %+v", term.closed, fake.Waker(e.Paths.Root(), "codex-03"))
		}
	})
	t.Run("agent summon", func(t *testing.T) {
		e, term, loc := summonWorld(t)
		add(t, e, seed{Handle: "codex-02", Kind: core.Codex, Server: "unix:///fake.sock", BlockID: "block:b", SessionID: "session:s", Role: "reviewer", AgentPID: 2, AdoptedAt: e.Now()})
		before := settledState(t, e)
		dry := func(r *SummonRequest) { r.DryRun = true }
		if res := summon(t, e, loc, "reviewer", dry); res.Action != "deliver" || res.Mailed || !res.DryRun {
			t.Fatalf("deliver preview: %+v", res)
		}
		if res := summon(t, e, loc, "implementer", dry, func(r *SummonRequest) { r.Asked = "start one" }); res.Action != "start" || res.Harness == "" {
			t.Fatalf("start preview: %+v", res)
		}
		sameState(t, "agent summon --dry-run", before, stateFiles(t, e))
		if ids, _ := amq.Unread(e.Paths.Root(), "codex-02"); len(ids) != 0 || len(term.launches) != 0 || len(term.newTabs) != 0 {
			t.Errorf("unread %v launches %v tabs %v", ids, term.launches, term.newTabs)
		}
	})
	t.Run("mail send", func(t *testing.T) {
		e, _ := managedWorld(t)
		before := settledState(t, e)
		p, err := e.PreviewPostWithOptions(Location{Block: "block:claude-02"}, PostPreviewOptions{To: []core.Handle{"codex-01"}})
		if err != nil || len(p.Recipients) != 1 || !p.Recipients[0].Allow {
			t.Fatalf("preview: %+v %v", p, err)
		}
		if _, err := e.PreviewPostWithOptions(Location{Block: "block:claude-02"}, PostPreviewOptions{To: []core.Handle{"claude-09"}}); err == nil {
			t.Error("a cross-Epic preview was allowed")
		}
		sameState(t, "mail send --dry-run", before, stateFiles(t, e))
		if wakerLive(t, e, "codex-01") {
			t.Error("a preview started the recipient's waker")
		}
	})
	t.Run("hub notify", func(t *testing.T) {
		hub := physical(t, t.TempDir())
		e, _ := notifyWorld(t, hub)
		shown := onDesktop(&e)
		before := settledState(t, e)
		n, err := ParseNotify(NotifyRequest{Ref: "inbox:1", EventID: "ev-1", Hub: hub})
		if err != nil {
			t.Fatal(err)
		}
		if res, err := e.PreviewNotify(n); err != nil || res != (NotifyResult{Status: NotifyKept, Hub: hub, Ref: "inbox:1", EventID: "ev-1", DryRun: true}) {
			t.Fatalf("preview: %+v %v", res, err)
		}
		sameState(t, "hub notify --dry-run", before, stateFiles(t, e))
		if len(*shown) != 0 {
			t.Errorf("a preview showed %q", *shown)
		}
	})
	t.Run("epic open", func(t *testing.T) {
		e, term, loc := closeWorld(t)
		// The dry run checks the lead's folder trust, as the open does.
		e.TranscriptHome = t.TempDir()
		dir := physical(t, t.TempDir())
		if _, err := install.TrustClaudeProject(ctx, filepath.Join(e.TranscriptHome, ".claude.json"), dir); err != nil {
			t.Fatal(err)
		}
		before := settledState(t, e)
		op, err := asPane(e, loc.Block).ResolveOperator(locEnv(loc))
		if err != nil {
			t.Fatal(err)
		}
		res, err := e.OpenEpicFor(ctx, op, EpicRequest{Name: "preview", Dir: dir, Asked: "open it", OpID: "op-preview", DryRun: true})
		if err != nil || !res.DryRun || res.Plan == nil || res.SessionID != "" || res.Lead.Role != implementerRole {
			t.Fatalf("preview: %+v %v", res, err)
		}
		if p := res.Plan; p.LeadHarness != core.Claude || p.LeadModel != "opus" || p.LeadEffort != "high" {
			t.Errorf("plan lead %s %q %q, want claude opus high (built-in routing of implementer)", p.LeadHarness, p.LeadModel, p.LeadEffort)
		}
		sameState(t, "epic open --dry-run", before, stateFiles(t, e))
		if len(term.sessions_) != 0 || len(term.launches) != 0 {
			t.Errorf("sessions %v launches %v", term.sessions_, term.launches)
		}
		if _, ok, _ := e.Store.EpicOp(store.EpicOpOpen, "op-preview"); ok {
			t.Error("a preview recorded its op id")
		}
	})
}

// agent join --dry-run resolves the agent, the crew, and the role it would
// take, refuses what Join refuses, and claims nothing.
func TestPreviewJoin(t *testing.T) {
	e, _ := joinWorld(t, "Window 1a2b")
	ctx := context.Background()
	before := settledState(t, e)
	p, err := e.PreviewJoin(ctx, Location{Block: "block:a"}, "pair", "")
	if err != nil || p.Crew != "pair" || p.Role != "implementer" || !strings.HasPrefix(p.Label, "implementer(") {
		t.Fatalf("preview: %+v %v", p, err)
	}
	if _, err := e.PreviewJoin(ctx, Location{Block: "block:a"}, "nosuch", ""); err == nil {
		t.Error("an unknown crew previewed")
	}
	if _, err := e.PreviewJoin(ctx, Location{Block: "block:a"}, "pair", core.ConsultantRole); err == nil {
		t.Error("a consultant joining a crew previewed")
	}
	sameState(t, "agent join --dry-run", before, stateFiles(t, e))
	if c := e.sessionCrew("session:s", "implementer"); c != "" {
		t.Errorf("the preview claimed crew %q", c)
	}
}

// A summon's --dry-run takes the real summon's decisions (harness
// readiness, hooks and trust, the review family, council seats, the
// user's authority, the cap) and reports them: the harness it would start
// and each it passed over, or each council seat, or the refusal; nothing
// is launched, reserved, mailed, or written.
func TestSummonDryRunMatchesTheRealDecision(t *testing.T) {
	asked := func(r *SummonRequest) { r.Asked = "review it" }
	dry := func(r *SummonRequest) { r.DryRun = true }
	nothing := func(t *testing.T, e Env, term *fakeTerm, before map[string]string) {
		t.Helper()
		sameState(t, "summon --dry-run", before, stateFiles(t, e))
		if len(term.launches) != 0 || len(term.newTabs) != 0 {
			t.Errorf("launched %+v tabs %v", term.launches, term.newTabs)
		}
		if n, _ := e.Store.PendingSummons("session:s", e.Now()); n != 0 {
			t.Errorf("pending reservations: %d", n)
		}
	}
	t.Run("falls back past unapproved Codex hooks", func(t *testing.T) {
		e, term, loc := summonWorld(t)
		e.LookPath = installedOnly(core.Codex, core.Agy, core.Claude)
		unapprovedCodexHook(t, &e)
		before := settledState(t, e)
		res := summon(t, e, loc, "reviewer", asked, dry)
		if res.Action != "start" || res.Harness != core.Agy || len(res.Passed) != 1 || !strings.HasPrefix(res.Passed[0], "codex: unapproved_hooks") || !res.DryRun {
			t.Fatalf("%+v", res)
		}
		// The preview names what the start would launch on: the reviewer's
		// routing on agy (built-in routing.toml).
		if res.Model != "gemini-4-carbon-high" || res.Effort != "high" {
			t.Errorf("model %q effort %q, want gemini-4-carbon-high/high", res.Model, res.Effort)
		}
		nothing(t, e, term, before)
	})
	t.Run("an explicit Codex with unapproved hooks is refused", func(t *testing.T) {
		e, term, loc := summonWorld(t)
		unapprovedCodexHook(t, &e)
		before := settledState(t, e)
		res := summon(t, e, loc, "reviewer", asked, dry, func(r *SummonRequest) { r.Harness = "codex" })
		if res.Action != "refused" || !strings.Contains(res.Reason, "unapproved_hooks") {
			t.Fatalf("%+v", res)
		}
		nothing(t, e, term, before)
	})
	t.Run("no installed harness is refused", func(t *testing.T) {
		e, term, loc := summonWorld(t)
		e.LookPath = installedOnly(core.Claude)
		before := settledState(t, e)
		res := summon(t, e, loc, "reviewer", asked, dry)
		if res.Action != "refused" || !strings.Contains(res.Reason, "not installed") {
			t.Fatalf("%+v", res)
		}
		nothing(t, e, term, before)
	})
	t.Run("a council plans every seat", func(t *testing.T) {
		e, term, loc := summonWorld(t)
		e.LookPath = installedOnly(core.Codex, core.Agy, core.Claude)
		live := seed{Handle: "codex-12", Kind: core.Codex, Server: "unix:///fake.sock", BlockID: "block:codex-12", SessionID: "session:s", Role: "reviewer", AgentPID: 42, AdoptedAt: e.Now()}
		add(t, e, live)
		before := settledState(t, e)
		res := summon(t, e, loc, "reviewer", councilOf(asked), dry)
		if res.Action != "council" || !res.DryRun || len(res.Seats) < 2 || seatActions(res) == "" {
			t.Fatalf("%+v", res)
		}
		for _, s := range res.Seats {
			if s.Mailed || s.Block != "" {
				t.Errorf("seat %+v was mailed or launched", s)
			}
			if s.Action == "start" && s.Model == "" {
				t.Errorf("seat %+v names no model it would start on", s)
			}
		}
		if n := len(unread(t, e, "codex-12")); n != 0 {
			t.Errorf("the live seat got %d mails", n)
		}
		nothing(t, e, term, before)
	})
	t.Run("a council with a seat that cannot start is refused", func(t *testing.T) {
		e, term, loc := summonWorld(t)
		e.LookPath = installedOnly(core.Codex, core.Agy, core.Claude)
		unapprovedCodexHook(t, &e)
		before := settledState(t, e)
		res := summon(t, e, loc, "reviewer", councilOf(asked), dry)
		if res.Action != "refused" || !strings.Contains(res.Reason, "codex: unapproved_hooks") || len(res.Seats) != 0 {
			t.Fatalf("%+v", res)
		}
		nothing(t, e, term, before)
	})
}

// agent join --dry-run runs the session's crew claim too: a switch to
// another crew while others work under the first is refused as Join would
// refuse it, and the preview records nothing.
func TestPreviewJoinRefusesATakenCrew(t *testing.T) {
	e, _ := joinWorld(t, "Window 1a2b3c4d", "block:b")
	ctx := context.Background()
	if _, err := e.Join(ctx, Location{Block: "block:a"}, "pair", ""); err != nil {
		t.Fatal(err)
	}
	before := settledState(t, e)
	if _, err := e.PreviewJoin(ctx, Location{Block: "block:b"}, "ship", ""); !errors.Is(err, ErrCrewTaken) || !strings.Contains(err.Error(), "pair") {
		t.Fatalf("a taken crew previewed: %v", err)
	}
	if p, err := e.PreviewJoin(ctx, Location{Block: "block:b"}, "pair", "reviewer"); err != nil || p.Crew != "pair" {
		t.Fatalf("joining the session's own crew: %+v %v", p, err)
	}
	sameState(t, "agent join --dry-run", before, stateFiles(t, e))
	if c, _, _ := e.Store.SessionCrew("session:s"); c.Crew != "pair" {
		t.Errorf("the session crew is %q", c.Crew)
	}
}

func TestStateFilesHandlesUnixSocket(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "sf") // t.TempDir is too long for a socket path
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	e := Env{Paths: store.Paths{Home: dir}}
	regPath := filepath.Join(dir, "state.json")
	if err := os.WriteFile(regPath, []byte(`{"ok":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(dir, "state.lock")
	if err := os.WriteFile(lockPath, []byte("locked"), 0o600); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(dir, "cur")
	if err := os.Symlink("state.json", linkPath); err != nil {
		t.Fatal(err)
	}

	before := stateFiles(t, e)
	if _, ok := before[regPath]; !ok {
		t.Fatalf("regular file %s missing from snapshot", regPath)
	}
	if _, ok := before[lockPath]; ok {
		t.Fatalf("lock file %s should be excluded from snapshot", lockPath)
	}
	if _, ok := before[linkPath]; !ok {
		t.Fatalf("symlink %s missing from snapshot", linkPath)
	}

	sockDir := filepath.Join(dir, "amq-root", "agents", "claude-01")
	if err := os.MkdirAll(sockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	sockPath := filepath.Join(sockDir, ".w.deadbeef")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix %s: %v", sockPath, err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	withSock := stateFiles(t, e)
	sockMarker, ok := withSock[sockPath]
	if !ok || sockMarker == "" {
		t.Fatalf("unix socket %s missing from snapshot: %+v", sockPath, withSock)
	}
	sameState(t, "unchanged snapshot with live unix socket", withSock, stateFiles(t, e))

	if err := ln.Close(); err != nil {
		t.Fatalf("close unix listener: %v", err)
	}
	afterRemove := stateFiles(t, e)
	if _, ok := afterRemove[sockPath]; ok {
		t.Fatalf("removed unix socket %s still present in snapshot", sockPath)
	}
	sameState(t, "snapshot restored after unix socket removal", before, afterRemove)

	// A regular file whose bytes equal the socket marker must not collide with
	// the socket's snapshot entry.
	if err := os.WriteFile(sockPath, []byte(sockMarker), 0o600); err != nil {
		t.Fatal(err)
	}
	asFile := stateFiles(t, e)
	if got, ok := asFile[sockPath]; !ok || got == sockMarker {
		t.Fatalf("regular file at %s missing or collided with socket marker: ok=%v got=%q marker=%q", sockPath, ok, got, sockMarker)
	}

	// Retargeting a symlink (even to a missing target) must be detected without
	// failing os.ReadFile on a dangling link.
	if err := os.Remove(linkPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing.json", linkPath); err != nil {
		t.Fatal(err)
	}
	afterRetarget := stateFiles(t, e)
	if got, ok := afterRetarget[linkPath]; !ok || got == before[linkPath] {
		t.Fatalf("symlink retarget at %s missing or undetected: ok=%v got=%q before=%q", linkPath, ok, got, before[linkPath])
	}
}
