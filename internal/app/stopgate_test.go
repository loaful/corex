package app

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/amq"
	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/rex"
	"github.com/loaful/corex/internal/store"
)

type stopGateFixture struct {
	env      Env
	hub      string
	hubKey   core.HubKey
	leadLoc  Location
	revLoc   Location
	goalPath string
	now      time.Time
}

func stopGateWorld(t *testing.T) *stopGateFixture {
	t.Helper()
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	term := &fakeTerm{
		fgPID: os.Getpid(),
		state: "idle",
		windows: map[string]string{
			"block:lead": "window:1",
			"block:rev":  "window:1",
			"block:p":    "window:p",
		},
		sessions: map[string]string{
			"window:1": "session:e",
			"window:p": "session:p",
		},
		fgs: map[string]rex.Process{
			"block:lead": {PID: os.Getpid(), Name: "claude"},
			"block:rev":  {PID: os.Getpid(), Name: "claude"},
			"block:p":    {PID: os.Getpid(), Name: "claude"},
		},
	}
	e := realAmqEnv(t, term)
	e.SelfBin = "/opt/test/corex"
	e.Ancestors = func() ([]proc, error) { return []proc{{PID: fakePID + 9001}}, nil }
	fx := &stopGateFixture{
		env:     e,
		leadLoc: Location{Server: fakeServer, Block: "block:lead"},
		revLoc:  Location{Server: fakeServer, Block: "block:rev"},
		now:     now,
	}
	fx.env.Now = func() time.Time { return fx.now }

	hub := physical(t, t.TempDir())
	fx.hub = hub
	fx.hubKey = core.NewHubKey(fakeServer, hub)

	getenv := fx.env.Getenv
	fx.env.Getenv = func(k string) string {
		if k == "ME_HUB" {
			return hub
		}
		if getenv == nil {
			return ""
		}
		return getenv(k)
	}

	// Lead claude-01, reviewer claude-02 in session:e, personal claude-09 in hub.
	put(t, fx.env,
		seed{Handle: "claude-01", Kind: core.Claude, Role: implementerRole, Server: fakeServer, BlockID: "block:lead",
			SessionID: "session:e", WindowID: "window:1", AgentPID: os.Getpid(), AgentSessionID: "sess-1", AdoptedAt: now, FirstAdoptedAt: now},
		seed{Handle: "claude-02", Kind: core.Claude, Role: "reviewer", Parent: "claude-01", Depth: 1, Server: fakeServer, BlockID: "block:rev",
			SessionID: "session:e", WindowID: "window:1", AgentPID: os.Getpid(), AgentSessionID: "sess-rev", AdoptedAt: now, FirstAdoptedAt: now},
		seed{Handle: "claude-09", Kind: core.Claude, Role: core.PersonalRole, Server: fakeServer, BlockID: "block:p",
			SessionID: "session:p", WindowID: "window:p", Cwd: hub, AgentPID: os.Getpid(), AgentSessionID: "sess-p", AdoptedAt: now, FirstAdoptedAt: now},
	)
	putHub(t, fx.env, "session:p", fx.hubKey)

	p := epicPolicy("session:e", fakeServer, "", "claude-09", now)
	p.LeadHandle = "claude-01"
	if err := fx.env.Store.PutSessionPolicy(p); err != nil {
		t.Fatal(err)
	}
	if err := fx.env.Store.PutLink(core.Link{
		Hub: fx.hubKey, Personal: core.SessionKey{Server: fakeServer, SessionID: "session:p"},
		PreferredPersonal: "claude-09", Epic: core.SessionKey{Server: fakeServer, SessionID: "session:e"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := fx.env.Store.PutEpicLifecycle(store.EpicLifecycle{
		SessionID: "session:e", Server: fakeServer, Hub: fx.hubKey, PersonalHandle: "claude-09",
		State: store.EpicOpened, OpenedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	goal := filepath.Join(t.TempDir(), "goal.md")
	if err := os.WriteFile(goal, []byte(amendContract), 0o600); err != nil {
		t.Fatal(err)
	}
	fx.goalPath = goal
	if _, err := fx.env.Store.PutGrant(store.Grant{
		Asked: "run the goal", RelayedBy: "claude-09", RelayedRole: core.GrantRolePersonal,
		RelayedAt: now, SessionID: "session:e", Contract: goal, ContractSHA256: store.ContractDigest([]byte(amendContract)),
	}); err != nil {
		t.Fatal(err)
	}

	for _, h := range []string{"claude-01", "claude-02", "claude-09"} {
		if err := fx.env.AMQ.EnsureMailbox(context.Background(), fx.env.Paths.Root(), h); err != nil {
			t.Fatal(err)
		}
	}
	return fx
}

func (fx *stopGateFixture) hook(t *testing.T, event string, in HookInput) (Reply, string) {
	t.Helper()
	if in.SessionID == "" {
		in.SessionID = "sess-1"
	}
	r, err := asAgent(fx.env, os.Getpid()).Hook(context.Background(), event, core.Claude, fx.leadLoc, in)
	if err != nil {
		t.Fatalf("Hook(%s, %+v): %v", event, in, err)
	}
	out, err := Render(core.Claude, event, r)
	if err != nil {
		t.Fatalf("Render(%s): %v", event, err)
	}
	return r, out
}

func (fx *stopGateFixture) handBack(t *testing.T, req HandBackRequest) store.HandBack {
	t.Helper()
	h, _, err := fx.env.RecordHandBackWith(context.Background(), fx.leadLoc, req)
	if err != nil {
		t.Fatalf("RecordHandBackWith(%+v): %v", req, err)
	}
	return h
}

func sgMoveToCur(t *testing.T, root, handle, id string) {
	t.Helper()
	src := filepath.Join(amq.Inbox(root, handle), id+".md")
	dstDir := filepath.Join(root, "agents", handle, "inbox", "cur")
	if err := os.MkdirAll(dstDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(src, filepath.Join(dstDir, id+".md")); err != nil {
		t.Fatal(err)
	}
}

func sgWriteHeaderFile(t *testing.T, path string, h amq.Header) {
	t.Helper()
	if h.Schema == 0 {
		h.Schema = 1
	}
	raw, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	msg := "---json\n" + string(raw) + "\n---\nbody\n"
	if err := os.WriteFile(path, []byte(msg), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (fx *stopGateFixture) deliverPeerMail(t *testing.T, id, priority string, passive bool) string {
	t.Helper()
	path := filepath.Join(amq.Inbox(fx.env.Paths.Root(), "claude-01"), id+".md")
	hdr := amq.Header{
		ID: id, From: "claude-02", To: []string{"claude-01"},
		Thread: "p2p/t1", Subject: "note " + id, Created: fx.now.UTC(), Priority: priority,
	}
	if passive {
		raw, _ := json.Marshal("passive")
		hdr.Context = map[string]json.RawMessage{"corex_notify": raw}
	}
	sgWriteHeaderFile(t, path, hdr)
	if err := os.Chtimes(path, fx.now, fx.now); err != nil {
		t.Fatal(err)
	}
	return path
}

func (fx *stopGateFixture) stopThrashRows(t *testing.T) []store.HubInboxEntry {
	t.Helper()
	all, err := fx.env.Store.HubInbox(fx.hub)
	if err != nil {
		t.Fatal(err)
	}
	var out []store.HubInboxEntry
	for _, x := range all {
		if x.Kind == store.InboxAttention && x.Subject == attentionStopThrash {
			out = append(out, x)
		}
	}
	return out
}

func assertContinueFalse(t *testing.T, rendered, wantReason string) {
	t.Helper()
	want := `{"continue":false,"stopReason":`
	if !strings.HasPrefix(rendered, want) || !strings.HasSuffix(rendered, "\n") {
		t.Fatalf("rendered = %q, want prefix %q and trailing newline", rendered, want)
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(rendered), &obj); err != nil {
		t.Fatalf("unmarshal %q: %v", rendered, err)
	}
	if len(obj) != 2 || obj["continue"] != false {
		t.Fatalf("decoded = %#v, want exactly {continue:false, stopReason:...}", obj)
	}
	got, _ := obj["stopReason"].(string)
	if !strings.HasPrefix(got, "corex: ") {
		t.Fatalf("stopReason %q missing 'corex: ' prefix", got)
	}
	if wantReason != "" && got != wantReason {
		t.Fatalf("stopReason = %q, want %q", got, wantReason)
	}
}

func TestStopGateAtRestForcedStopRendersContinueFalse(t *testing.T) {
	t.Run("with prompt_id", func(t *testing.T) {
		fx := stopGateWorld(t)
		fx.hook(t, EventPrompt, HookInput{PromptID: "p1"})
		fx.handBack(t, HandBackRequest{Body: "Blocked on me: waiting for approval"})
		fx.hook(t, EventPostTool, HookInput{PromptID: "p1"})

		// First Stop (not forced): must not emit continue:false.
		_, out1 := fx.hook(t, EventStop, HookInput{PromptID: "p1", StopHookActive: false})
		if out1 != "" {
			t.Fatalf("first unblocked Stop rendered %q, want empty", out1)
		}

		// Forced Stop after unblocked Stop in same prompt: emits continue:false.
		_, out2 := fx.hook(t, EventStop, HookInput{PromptID: "p1", StopHookActive: true})
		assertContinueFalse(t, out2, "corex: hand-back 1 recorded at grant r1; the run waits on the Hub")

		// No stop_thrash row added for corex's own halt.
		if rows := fx.stopThrashRows(t); len(rows) != 0 {
			t.Fatalf("unexpected stop_thrash rows on intentional halt: %+v", rows)
		}
	})

	t.Run("fallback without prompt_id survives tool calls and resets on next prompt", func(t *testing.T) {
		fx := stopGateWorld(t)
		fx.hook(t, EventPrompt, HookInput{})
		fx.handBack(t, HandBackRequest{Body: "Blocked on me: item 1"})
		fx.hook(t, EventPostTool, HookInput{})
		_, out1 := fx.hook(t, EventStop, HookInput{StopHookActive: false})
		if out1 != "" {
			t.Fatalf("first Stop rendered %q, want empty", out1)
		}
		// Tool call after Stop increments TurnRecord.Seq, must NOT clear prompt generation.
		fx.hook(t, EventPostTool, HookInput{})
		_, out2 := fx.hook(t, EventStop, HookInput{StopHookActive: true})
		assertContinueFalse(t, out2, "corex: hand-back 1 recorded at grant r1; the run waits on the Hub")

		// A fresh prompt without prompt_id advances Prompt.Gen, so older hand-back never ends it.
		fx.hook(t, EventPrompt, HookInput{})
		_, out3 := fx.hook(t, EventStop, HookInput{StopHookActive: false})
		_, out4 := fx.hook(t, EventStop, HookInput{StopHookActive: true})
		if out3 != "" || out4 != "" {
			t.Fatalf("fresh prompt after older hand-back rendered %q / %q, want empty", out3, out4)
		}
	})

	t.Run("hand-back published during forced turn after earlier unblocked Stop", func(t *testing.T) {
		fx := stopGateWorld(t)
		fx.hook(t, EventPrompt, HookInput{PromptID: "p1"})
		// Stop #1 happens before hand-back (sets TurnIdle, UnblockedStopSeen).
		_, out1 := fx.hook(t, EventStop, HookInput{PromptID: "p1", StopHookActive: false})
		if out1 != "" {
			t.Fatalf("first Stop rendered %q, want empty", out1)
		}
		// During the forced turn, Bash runs hand-back while TurnRecord.Phase is still TurnIdle.
		fx.handBack(t, HandBackRequest{Body: "Blocked on me: done now"})
		fx.hook(t, EventPostTool, HookInput{PromptID: "p1"})
		_, out2 := fx.hook(t, EventStop, HookInput{PromptID: "p1", StopHookActive: true})
		assertContinueFalse(t, out2, "corex: hand-back 1 recorded at grant r1; the run waits on the Hub")
	})

	t.Run("hand-back before any UserPromptSubmit TurnRecord still stamps current prompt and resets on next prompt", func(t *testing.T) {
		// Reproduces Claude Code 2.1.346 launching with a positional `/goal`
		// prompt where UserPromptSubmit races SessionStart and times out before
		// TurnRecord is written, then the first Bash tool runs `epic handback`.
		fx := stopGateWorld(t)
		fx.handBack(t, HandBackRequest{Body: "Blocked on me: first-turn race"})
		fx.hook(t, EventPostTool, HookInput{PromptID: "p1"})
		if _, out1 := fx.hook(t, EventStop, HookInput{PromptID: "p1", StopHookActive: false}); out1 != "" {
			t.Fatalf("first Stop rendered %q, want empty", out1)
		}
		_, out2 := fx.hook(t, EventStop, HookInput{PromptID: "p1", StopHookActive: true})
		assertContinueFalse(t, out2, "corex: hand-back 1 recorded at grant r1; the run waits on the Hub")

		// Subsequent prompt p2 (even without UserPromptSubmit) must NOT fire on p1's stamp.
		if _, out3 := fx.hook(t, EventStop, HookInput{PromptID: "p2", StopHookActive: true}); out3 != "" {
			t.Fatalf("next prompt p2 rendered %q, want empty", out3)
		}
	})

	t.Run("first observed Stop carrying stop_hook_active true requires a prior unblocked Stop", func(t *testing.T) {
		fx := stopGateWorld(t)
		fx.hook(t, EventPrompt, HookInput{PromptID: "p1"})
		fx.handBack(t, HandBackRequest{Body: "Blocked on me: X"})
		fx.hook(t, EventPostTool, HookInput{PromptID: "p1"})

		// No unblocked Stop has been observed in p1 yet, so even with
		// stop_hook_active:true the gate must not end the turn on this Stop.
		if _, out1 := fx.hook(t, EventStop, HookInput{PromptID: "p1", StopHookActive: true}); out1 != "" {
			t.Fatalf("first Stop (stop_hook_active=true, no prior unblocked Stop) rendered %q, want empty", out1)
		}
		// Now an unblocked Stop has been observed in p1; the next forced Stop fires.
		_, out2 := fx.hook(t, EventStop, HookInput{PromptID: "p1", StopHookActive: true})
		assertContinueFalse(t, out2, "corex: hand-back 1 recorded at grant r1; the run waits on the Hub")
	})

	t.Run("persistent loop that ignores continue false still reports stop_thrash on 3rd forced Stop", func(t *testing.T) {
		fx := stopGateWorld(t)
		fx.hook(t, EventPrompt, HookInput{PromptID: "p1"})
		fx.handBack(t, HandBackRequest{Body: "Blocked on me: X"})
		_, _ = fx.hook(t, EventStop, HookInput{PromptID: "p1", StopHookActive: false})

		// 1st and 2nd forced Stops return continue:false with no stop_thrash row.
		for i := 1; i <= 2; i++ {
			_, out := fx.hook(t, EventStop, HookInput{PromptID: "p1", StopHookActive: true})
			assertContinueFalse(t, out, "corex: hand-back 1 recorded at grant r1; the run waits on the Hub")
			if rows := fx.stopThrashRows(t); len(rows) != 0 {
				t.Fatalf("forced Stop #%d wrote stop_thrash early: %+v", i, rows)
			}
		}
		// If Claude ignores continue:false and hits a 3rd forced Stop, report one stop_thrash row.
		_, out3 := fx.hook(t, EventStop, HookInput{PromptID: "p1", StopHookActive: true})
		assertContinueFalse(t, out3, "corex: hand-back 1 recorded at grant r1; the run waits on the Hub")
		rows := fx.stopThrashRows(t)
		if len(rows) != 1 {
			t.Fatalf("after 3rd forced Stop ignoring continue:false: got %d stop_thrash rows, want 1", len(rows))
		}
		if strings.Contains(rows[0].Body, "corex did not end the turn") {
			t.Fatalf("GateHalted stop_thrash body falsely claims corex did not end the turn: %q", rows[0].Body)
		}
	})

	t.Run("intentional halt after two earlier forced Stops emits no stop_thrash row", func(t *testing.T) {
		fx := stopGateWorld(t)
		fx.hook(t, EventPrompt, HookInput{PromptID: "p1"})
		_, _ = fx.hook(t, EventStop, HookInput{PromptID: "p1", StopHookActive: false})
		_, _ = fx.hook(t, EventStop, HookInput{PromptID: "p1", StopHookActive: true})
		_, _ = fx.hook(t, EventStop, HookInput{PromptID: "p1", StopHookActive: true})
		fx.handBack(t, HandBackRequest{Body: "Blocked on me: finished on 2nd retry"})
		_, out := fx.hook(t, EventStop, HookInput{PromptID: "p1", StopHookActive: true})
		assertContinueFalse(t, out, "corex: hand-back 1 recorded at grant r1; the run waits on the Hub")
		if rows := fx.stopThrashRows(t); len(rows) != 0 {
			t.Fatalf("first intentional halt after earlier forced Stops wrote stop_thrash: %+v", rows)
		}
	})
}

func TestStopGatePreventedByUnreadHeldAnnouncedAndBounceMail(t *testing.T) {
	t.Run("fresh unread mail blocks with decision block not continue false", func(t *testing.T) {
		fx := stopGateWorld(t)
		fx.hook(t, EventPrompt, HookInput{PromptID: "p1"})
		fx.handBack(t, HandBackRequest{Body: "Blocked on me: X"})
		_, _ = fx.hook(t, EventStop, HookInput{PromptID: "p1", StopHookActive: false})
		fx.deliverPeerMail(t, "m1", core.PriorityNormal, false)

		_, out := fx.hook(t, EventStop, HookInput{PromptID: "p1", StopHookActive: true})
		if !strings.Contains(out, `"decision":"block"`) || strings.Contains(out, `"continue":false`) {
			t.Fatalf("unread mail Stop = %q, want decision:block without continue:false", out)
		}
	})

	t.Run("already announced unread mail prevents continue false even when Notice is empty", func(t *testing.T) {
		fx := stopGateWorld(t)
		fx.hook(t, EventPrompt, HookInput{PromptID: "p1"})
		fx.deliverPeerMail(t, "m-announced", core.PriorityNormal, false)
		// PostToolUse announces m-announced (lead doesn't drain it).
		rPost, _ := fx.hook(t, EventPostTool, HookInput{PromptID: "p1"})
		if rPost.Notice == "" {
			t.Fatal("expected PostToolUse to announce unread mail")
		}
		fx.handBack(t, HandBackRequest{Body: "Blocked on me: X"})
		// Stop #1 blocks because !StopHookActive with unread mail.
		_, out1 := fx.hook(t, EventStop, HookInput{PromptID: "p1", StopHookActive: false})
		if !strings.Contains(out1, `"decision":"block"`) {
			t.Fatalf("Stop #1 = %q, want decision:block", out1)
		}
		// Stop #2 (after corex block) has Notice="" because already announced + StopHookActive=true.
		_, out2 := fx.hook(t, EventStop, HookInput{PromptID: "p1", StopHookActive: true})
		if out2 != "" {
			t.Fatalf("Stop #2 = %q, want empty", out2)
		}
		// Stop #3 (now after unblocked Stop #2, still undrained): Notice=="" yet eligible unread mail exists!
		_, out3 := fx.hook(t, EventStop, HookInput{PromptID: "p1", StopHookActive: true})
		if out3 != "" {
			t.Fatalf("Stop #3 with already-announced unread mail = %q, want empty (no continue:false)", out3)
		}
		// Once drained, next forced Stop fires continue:false!
		sgMoveToCur(t, fx.env.Paths.Root(), "claude-01", "m-announced")
		_, out4 := fx.hook(t, EventStop, HookInput{PromptID: "p1", StopHookActive: true})
		assertContinueFalse(t, out4, "")
	})

	t.Run("held fresh routine mail prevents continue false even when Notice is empty", func(t *testing.T) {
		fx := stopGateWorld(t)
		settingsPath := filepath.Join(fx.env.Paths.Root(), "agents", "claude-01", ".wake.settings")
		if err := os.WriteFile(settingsPath, []byte(`{"schema":1,"settings":{"hold_normal":"5m","hold_low":"5m"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		fx.hook(t, EventPrompt, HookInput{PromptID: "p1"})
		fx.handBack(t, HandBackRequest{Body: "Blocked on me: X"})
		_, out1 := fx.hook(t, EventStop, HookInput{PromptID: "p1", StopHookActive: false})
		if out1 != "" {
			t.Fatalf("Stop #1 = %q, want empty", out1)
		}
		// Fresh normal mail arrives inside the 5m hold window: holdBack hides it from DecideAnnounce,
		// so Notice is empty, but eligible unread mail before hold filtering must block continue:false!
		fx.deliverPeerMail(t, "m-held", core.PriorityNormal, false)
		fx.now = fx.now.Add(10 * time.Second)
		_, out2 := fx.hook(t, EventStop, HookInput{PromptID: "p1", StopHookActive: true})
		if out2 != "" {
			t.Fatalf("Stop #2 with held routine mail = %q, want empty (no continue:false)", out2)
		}
	})

	t.Run("passive-only unread mail does not prevent continue false", func(t *testing.T) {
		fx := stopGateWorld(t)
		fx.hook(t, EventPrompt, HookInput{PromptID: "p1"})
		fx.handBack(t, HandBackRequest{Body: "Blocked on me: X"})
		_, _ = fx.hook(t, EventStop, HookInput{PromptID: "p1", StopHookActive: false})

		var outb, errb bytes.Buffer
		if code, err := fx.env.ManagedMail(context.Background(), fx.revLoc, "send",
			[]string{"--to", "claude-01", "--kind", "status", "--notify", "passive", "--subject", "fyi", "--body", "quiet"},
			nil, &outb, &errb); err != nil || code != 0 {
			t.Fatalf("send passive: code=%d err=%v stderr=%s", code, err, errb.String())
		}

		_, out := fx.hook(t, EventStop, HookInput{PromptID: "p1", StopHookActive: true})
		assertContinueFalse(t, out, "")
	})

	t.Run("bounce notice wins over Stop gate", func(t *testing.T) {
		fx := stopGateWorld(t)
		fx.hook(t, EventPrompt, HookInput{PromptID: "p1"})
		fx.handBack(t, HandBackRequest{Body: "Blocked on me: X"})
		_, _ = fx.hook(t, EventStop, HookInput{PromptID: "p1", StopHookActive: false})

		rev := recordOf(t, fx.env, "claude-02")
		if _, err := fx.env.releaseLease(rev, store.Departure{Reason: store.DepartSessionEnd, At: fx.now}); err != nil {
			t.Fatal(err)
		}
		sendMail(t, fx.env, "claude-01", "claude-02")

		_, out := fx.hook(t, EventStop, HookInput{PromptID: "p1", StopHookActive: true})
		if !strings.Contains(out, `"decision":"block"`) || strings.Contains(out, `"continue":false`) {
			t.Fatalf("bounce Stop = %q, want decision:block without continue:false", out)
		}
	})
}

func TestStopGateExcludesForcedStopAfterCorexOwnBlock(t *testing.T) {
	fx := stopGateWorld(t)
	fx.hook(t, EventPrompt, HookInput{PromptID: "p1"})
	fx.deliverPeerMail(t, "m1", core.PriorityNormal, false)

	// Stop #1: corex blocks for unread mail. Turn stays TurnWorking, LastStopBlockedByCorex=true.
	_, out1 := fx.hook(t, EventStop, HookInput{PromptID: "p1", StopHookActive: false})
	if !strings.Contains(out1, `"decision":"block"`) {
		t.Fatalf("Stop #1 = %q, want decision:block", out1)
	}
	tr, ok, err := fx.env.Store.Turn("claude-01")
	if err != nil || !ok || tr.Phase != core.TurnWorking || tr.Prompt == nil || !tr.Prompt.LastStopBlockedByCorex {
		t.Fatalf("TurnRecord after corex block: %+v (ok=%v err=%v)", tr, ok, err)
	}

	// Lead drains mail (tool call), publishes hand-back (tool call), both fire PostToolUse.
	sgMoveToCur(t, fx.env.Paths.Root(), "claude-01", "m1")
	fx.hook(t, EventPostTool, HookInput{PromptID: "p1"})
	fx.handBack(t, HandBackRequest{Body: "Blocked on me: after reading mail"})
	fx.hook(t, EventPostTool, HookInput{PromptID: "p1"})

	// Stop #2 arrives with stop_hook_active:true because corex blocked Stop #1.
	// Must NOT trigger continue:false (follows corex's own block!).
	_, out2 := fx.hook(t, EventStop, HookInput{PromptID: "p1", StopHookActive: true})
	if out2 != "" {
		t.Fatalf("Stop #2 immediately after corex block = %q, want empty", out2)
	}

	// Stop #3: evaluator forces a re-prompt after unblocked Stop #2 -> now gate fires!
	_, out3 := fx.hook(t, EventStop, HookInput{PromptID: "p1", StopHookActive: true})
	assertContinueFalse(t, out3, "corex: hand-back 1 recorded at grant r1; the run waits on the Hub")
}

func TestStopGatePreventedByLaterOperatorOrAmendmentOrStaleGrant(t *testing.T) {
	t.Run("later operator row blocks gate; newer hand-back re-enables; other Epic operator row ignored", func(t *testing.T) {
		fx := stopGateWorld(t)
		fx.hook(t, EventPrompt, HookInput{PromptID: "p1"})
		fx.handBack(t, HandBackRequest{Body: "Blocked on me: v1"})
		_, _ = fx.hook(t, EventStop, HookInput{PromptID: "p1", StopHookActive: false})

		// Operator row for ANOTHER Epic in the same Hub must not block session:e.
		if _, _, err := fx.env.Store.AppendHubInbox(context.Background(), fx.hub, store.HubInboxEntry{
			Epic: "session:other", HubKey: fx.hubKey, Kind: store.InboxOperator, Body: "unrelated", By: "claude-09", DedupeKey: "op:other:1",
		}, fx.now); err != nil {
			t.Fatal(err)
		}
		_, outOther := fx.hook(t, EventStop, HookInput{PromptID: "p1", StopHookActive: true})
		assertContinueFalse(t, outOther, "corex: hand-back 1 recorded at grant r1; the run waits on the Hub")

		// Now an operator row FOR session:e arrives after hand-back 1 (e.g. hub send).
		fx.hook(t, EventPrompt, HookInput{PromptID: "p2"})
		if _, _, err := fx.env.Store.AppendHubInbox(context.Background(), fx.hub, store.HubInboxEntry{
			Epic: "session:e", HubKey: fx.hubKey, Kind: store.InboxOperator, Body: "please also fix Y", By: "claude-09", DedupeKey: "op:e:1",
		}, fx.now); err != nil {
			t.Fatal(err)
		}
		// Same-byte replay of hand-back 1 keeps its original Hub inbox seq (< operator row's seq) -> gate stays off!
		fx.handBack(t, HandBackRequest{Body: "Blocked on me: v1"})
		_, _ = fx.hook(t, EventStop, HookInput{PromptID: "p2", StopHookActive: false})
		_, outReplay := fx.hook(t, EventStop, HookInput{PromptID: "p2", StopHookActive: true})
		if outReplay != "" {
			t.Fatalf("same-byte replay behind operator row rendered %q, want empty", outReplay)
		}

		// Publishing a NEW hand-back appends a handback row AFTER the operator row -> gate fires!
		fx.handBack(t, HandBackRequest{Body: "Blocked on me: v2 addressing Y"})
		_, outNew := fx.hook(t, EventStop, HookInput{PromptID: "p2", StopHookActive: true})
		assertContinueFalse(t, outNew, "corex: hand-back 2 recorded at grant r1; the run waits on the Hub")
	})

	t.Run("grant revision above hand-back blocks gate until re-declared at head", func(t *testing.T) {
		fx := stopGateWorld(t)
		fx.hook(t, EventPrompt, HookInput{PromptID: "p1"})
		fx.handBack(t, HandBackRequest{Body: "Blocked on me: r1 report"})
		_, _ = fx.hook(t, EventStop, HookInput{PromptID: "p1", StopHookActive: false})

		// The lead asks for an amendment (a request, not a revision): it
		// must NOT block the Stop gate.
		anc := fx.env.Ancestors
		fx.env.Ancestors = func() ([]proc, error) {
			return []proc{{PID: fakePID + 9001}, {PID: fakePID + 9002, Name: "codex"}}, nil
		}
		_, rerr := fx.env.Amend(context.Background(), userEnv, AmendRequest{
			Session: "session:e", Hub: fx.hub, Asked: "allow extra step", OpID: "am-prop-1",
		})
		fx.env.Ancestors = anc
		if rerr != nil {
			t.Fatal(rerr)
		}
		_, outProposed := fx.hook(t, EventStop, HookInput{PromptID: "p1", StopHookActive: true})
		assertContinueFalse(t, outProposed, "corex: hand-back 1 recorded at grant r1; the run waits on the Hub")

		// The control plane amends -> grant r2, and the approved revision's
		// inbox row.
		fx.hook(t, EventPrompt, HookInput{PromptID: "p2"})
		ap, err := fx.env.Amend(context.Background(), userEnv, AmendRequest{Session: "session:e", Hub: fx.hub, Asked: "approved r2", BaseRevision: 1, OpID: "am-r2"})
		if err != nil {
			t.Fatalf("amend: %v", err)
		}
		if ap.Revision != 2 || ap.Mode != AmendCommitted {
			t.Fatalf("amend: %+v", ap)
		}
		// Drain the grant r2 notice mail sent to claude-01 so only grant/inbox rules are under test.
		ids, _ := amq.Unread(fx.env.Paths.Root(), "claude-01")
		for _, id := range ids {
			sgMoveToCur(t, fx.env.Paths.Root(), "claude-01", id)
		}

		// Undeclared hand-back (counts as r1 < head r2): refused at hand-back
		// (stale_grant), so the stored r1 hand-back stays and must NOT
		// trigger the gate!
		if _, _, err := fx.env.RecordHandBackWith(context.Background(), fx.leadLoc, HandBackRequest{Body: "Blocked on me: undeclared under r2"}); reasonOf(err) != "stale_grant" {
			t.Fatalf("undeclared hand-back under head r2: %v, want stale_grant", err)
		}
		_, _ = fx.hook(t, EventStop, HookInput{PromptID: "p2", StopHookActive: false})
		_, outStale := fx.hook(t, EventStop, HookInput{PromptID: "p2", StopHookActive: true})
		if outStale != "" {
			t.Fatalf("stale r1 hand-back under head r2 rendered %q, want empty", outStale)
		}

		// Hand-back declaring head r2 and its SHA -> gate fires with grant r2!
		fx.handBack(t, HandBackRequest{
			Body:          "Blocked on me: verified under r2",
			GrantRevision: ap.Revision,
		})
		_, outHead := fx.hook(t, EventStop, HookInput{PromptID: "p2", StopHookActive: true})
		assertContinueFalse(t, outHead, "corex: hand-back 2 recorded at grant r2; the run waits on the Hub")
	})

	t.Run("missing Hub inbox handback row fails closed", func(t *testing.T) {
		fx := stopGateWorld(t)
		fx.hook(t, EventPrompt, HookInput{PromptID: "p1"})
		fx.handBack(t, HandBackRequest{Body: "Blocked on me: X"})
		_, _ = fx.hook(t, EventStop, HookInput{PromptID: "p1", StopHookActive: false})

		// Simulate missing Hub inbox row on a linked Epic.
		if err := os.Remove(fx.env.Paths.HubInboxPath(fx.hub)); err != nil {
			t.Fatal(err)
		}
		_, out := fx.hook(t, EventStop, HookInput{PromptID: "p1", StopHookActive: true})
		if out != "" {
			t.Fatalf("missing Hub inbox row rendered %q, want empty", out)
		}
	})

	t.Run("unpublished newer hand-back listed in lifecycle fails closed", func(t *testing.T) {
		fx := stopGateWorld(t)
		fx.hook(t, EventPrompt, HookInput{PromptID: "p1"})
		fx.handBack(t, HandBackRequest{Body: "Blocked on me: v1"})
		_, _ = fx.hook(t, EventStop, HookInput{PromptID: "p1", StopHookActive: false})

		// Lifecycle advances to seq 2 while hand-back.json still holds seq 1.
		lc, _, _ := fx.env.Store.EpicLifecycle("session:e")
		lc.NoteHandBack(store.HandBack{
			By: "claude-01", At: fx.now, Body: "Blocked on me: v2", Seq: 2,
			Digest: store.HandBackDigest("Blocked on me: v2"),
		})
		if err := fx.env.Store.PutEpicLifecycle(lc); err != nil {
			t.Fatal(err)
		}
		_, out := fx.hook(t, EventStop, HookInput{PromptID: "p1", StopHookActive: true})
		if out != "" {
			t.Fatalf("stored hand-back behind lifecycle latest rendered %q, want empty", out)
		}
	})

	t.Run("operator hub send after hand-back prevents continue false even after mail is drained", func(t *testing.T) {
		fx := stopGateWorld(t)
		fx.hook(t, EventPrompt, HookInput{PromptID: "p1"})
		fx.handBack(t, HandBackRequest{Body: "Blocked on me: v1"})
		_, _ = fx.hook(t, EventStop, HookInput{PromptID: "p1", StopHookActive: false})

		if _, err := fx.env.SendToLead(context.Background(), userEnv, HubSendRequest{
			Hub: fx.hub, Session: "session:e", Body: "also check edge case Z", OpID: "op-hub-send-1",
		}); err != nil {
			t.Fatalf("SendToLead: %v", err)
		}
		ids, _ := amq.Unread(fx.env.Paths.Root(), "claude-01")
		for _, id := range ids {
			sgMoveToCur(t, fx.env.Paths.Root(), "claude-01", id)
		}
		_, out := fx.hook(t, EventStop, HookInput{PromptID: "p1", StopHookActive: true})
		if out != "" {
			t.Fatalf("after drained SendToLead rendered %q, want empty", out)
		}
	})

	t.Run("same-byte replay in a fresh prompt stamps this generation", func(t *testing.T) {
		fx := stopGateWorld(t)
		fx.hook(t, EventPrompt, HookInput{PromptID: "p1"})
		h1 := fx.handBack(t, HandBackRequest{Body: "Blocked on me: stable"})
		fx.now = fx.now.Add(10 * time.Minute)

		fx.hook(t, EventPrompt, HookInput{PromptID: "p2"})
		h2 := fx.handBack(t, HandBackRequest{Body: "Blocked on me: stable"})
		if !h2.At.Equal(h1.At) {
			t.Fatalf("expected same-byte replay to keep original At: %v vs %v", h2.At, h1.At)
		}
		_, _ = fx.hook(t, EventStop, HookInput{PromptID: "p2", StopHookActive: false})
		_, out := fx.hook(t, EventStop, HookInput{PromptID: "p2", StopHookActive: true})
		assertContinueFalse(t, out, "corex: hand-back 1 recorded at grant r1; the run waits on the Hub")
	})
}

func TestStopGateFreshPromptAfterOlderHandBackNeverEndsTurn(t *testing.T) {
	fx := stopGateWorld(t)
	fx.hook(t, EventPrompt, HookInput{PromptID: "p1"})
	fx.handBack(t, HandBackRequest{Body: "Blocked on me: done for p1"})
	_, _ = fx.hook(t, EventStop, HookInput{PromptID: "p1", StopHookActive: false})
	_, out1 := fx.hook(t, EventStop, HookInput{PromptID: "p1", StopHookActive: true})
	assertContinueFalse(t, out1, "")

	// Fresh in-pane prompt p2 (with UserPromptSubmit): older hand-back must not end p2.
	fx.hook(t, EventPrompt, HookInput{PromptID: "p2"})
	_, out2 := fx.hook(t, EventStop, HookInput{PromptID: "p2", StopHookActive: false})
	_, out3 := fx.hook(t, EventStop, HookInput{PromptID: "p2", StopHookActive: true})
	if out2 != "" || out3 != "" {
		t.Fatalf("fresh prompt p2 rendered %q / %q, want empty", out2, out3)
	}

	// Even if UserPromptSubmit was missed, a new prompt_id on Stop resets prompt generation.
	fx.hook(t, EventPrompt, HookInput{PromptID: "p3"})
	fx.handBack(t, HandBackRequest{Body: "Blocked on me: done for p3"})
	_, _ = fx.hook(t, EventStop, HookInput{PromptID: "p3", StopHookActive: false})
	_, out4 := fx.hook(t, EventStop, HookInput{PromptID: "p4", StopHookActive: true})
	if out4 != "" {
		t.Fatalf("new prompt_id p4 without UserPromptSubmit rendered %q, want empty", out4)
	}
}

func TestStopGateNonClaudeHarnessesAndNonLeadNeverRenderContinueFalse(t *testing.T) {
	// Direct Render contract across every harness and event.
	reason := Reply{StopReason: "corex: hand-back 1 recorded at grant r1; the run waits on the Hub"}
	for _, tc := range []struct {
		kind  core.Kind
		event string
		want  string
	}{
		{core.Codex, EventStop, ""},
		{core.Agy, EventStop, "{}\n"},
		{core.Pi, EventStop, "{}\n"},
		{core.Pi, EventSettle, "{}\n"},
		{core.Claude, EventPrompt, ""},
		{core.Claude, EventPostTool, ""},
		{core.Claude, EventSessionStart, ""},
		{core.Claude, EventStopFailure, ""},
	} {
		got, err := Render(tc.kind, tc.event, reason)
		if err != nil || got != tc.want {
			t.Errorf("Render(%s, %s, StopReason) = %q (%v), want %q", tc.kind, tc.event, got, err, tc.want)
		}
	}
	// Notice always wins over StopReason even on Claude Stop.
	got, err := Render(core.Claude, EventStop, Reply{Notice: "AMQ: 1 unread", StopReason: reason.StopReason})
	if err != nil || !strings.Contains(got, `"decision":"block"`) || strings.Contains(got, `"continue":false`) {
		t.Fatalf("Notice + StopReason rendered %q (%v), want decision:block", got, err)
	}

	// Non-lead Claude reviewer in the same Epic never gets continue:false or stop_thrash.
	fx := stopGateWorld(t)
	fx.hook(t, EventPrompt, HookInput{PromptID: "p1"})
	fx.handBack(t, HandBackRequest{Body: "Blocked on me: lead report"})
	for _, forced := range []bool{false, true, true, true} {
		r, err := asAgent(fx.env, os.Getpid()).Hook(context.Background(), EventStop, core.Claude, fx.revLoc, HookInput{
			SessionID: "sess-rev", PromptID: "rev-p1", StopHookActive: forced,
		})
		if err != nil {
			t.Fatal(err)
		}
		if r.StopReason != "" {
			t.Fatalf("non-lead reviewer got StopReason %q", r.StopReason)
		}
	}
	if rows := fx.stopThrashRows(t); len(rows) != 0 {
		t.Fatalf("non-lead reviewer created stop_thrash rows: %+v", rows)
	}

	// Codex lead never triggers continue:false or stop_thrash even after hand-back + forced Stops.
	fx2 := stopGateWorld(t)
	codexLead := recordOf(t, fx2.env, "claude-01")
	s := seedOf(codexLead)
	s.Handle = "codex-01"
	s.Kind = core.Codex
	s.BlockID = "block:codex"
	s.AgentSessionID = "codex-sess-1"
	put(t, fx2.env, s)
	if err := fx2.env.AMQ.EnsureMailbox(context.Background(), fx2.env.Paths.Root(), "codex-01"); err != nil {
		t.Fatal(err)
	}
	p, _, _ := fx2.env.Store.SessionPolicy("session:e")
	p.LeadHandle = "codex-01"
	if err := fx2.env.Store.PutSessionPolicy(p); err != nil {
		t.Fatal(err)
	}
	codexLoc := Location{Server: fakeServer, Block: "block:codex"}
	if _, err := asAgent(fx2.env, os.Getpid()).Hook(context.Background(), EventPrompt, core.Codex, codexLoc, HookInput{SessionID: "codex-sess-1", PromptID: "cp1"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := fx2.env.RecordHandBackWith(context.Background(), codexLoc, HandBackRequest{Body: "Blocked on me: codex"}); err != nil {
		t.Fatal(err)
	}
	for _, forced := range []bool{false, true, true, true} {
		r, err := asAgent(fx2.env, os.Getpid()).Hook(context.Background(), EventStop, core.Codex, codexLoc, HookInput{
			SessionID: "codex-sess-1", PromptID: "cp1", StopHookActive: forced,
		})
		if err != nil {
			t.Fatal(err)
		}
		out, err := Render(core.Codex, EventStop, r)
		if err != nil || out != "" {
			t.Fatalf("Codex Stop(forced=%v) rendered %q (%v), want empty", forced, out, err)
		}
	}
	if rows := fx2.stopThrashRows(t); len(rows) != 0 {
		t.Fatalf("Codex lead created stop_thrash rows: %+v", rows)
	}
}

func TestStopThrashDetectorThirdForcedStopWithToolsAndResets(t *testing.T) {
	fx := stopGateWorld(t)
	fx.hook(t, EventPrompt, HookInput{PromptID: "p1"})
	// Initial normal Stop.
	_, out0 := fx.hook(t, EventStop, HookInput{PromptID: "p1", StopHookActive: false})
	if out0 != "" {
		t.Fatalf("Stop 0 = %q", out0)
	}
	// Forced Stop #1 and #2 with tool calls between them: no row yet, never ends turn.
	for i := 1; i <= 2; i++ {
		fx.hook(t, EventPostTool, HookInput{PromptID: "p1"})
		_, out := fx.hook(t, EventStop, HookInput{PromptID: "p1", StopHookActive: true})
		if out != "" {
			t.Fatalf("forced Stop #%d rendered %q, want empty", i, out)
		}
		if rows := fx.stopThrashRows(t); len(rows) != 0 {
			t.Fatalf("forced Stop #%d wrote stop_thrash early: %+v", i, rows)
		}
	}
	// Tool call then forced Stop #3: keeps exactly one stop_thrash row, does NOT end turn, rings personal agent once.
	fx.hook(t, EventPostTool, HookInput{PromptID: "p1"})
	_, out3 := fx.hook(t, EventStop, HookInput{PromptID: "p1", StopHookActive: true})
	if out3 != "" {
		t.Fatalf("forced Stop #3 rendered %q, want empty (advisory, never ends turn)", out3)
	}
	rows := fx.stopThrashRows(t)
	if len(rows) != 1 {
		t.Fatalf("after 3rd forced Stop: got %d stop_thrash rows, want 1: %+v", len(rows), rows)
	}
	if rows[0].Epic != "session:e" || rows[0].By != "claude-01" || !strings.Contains(rows[0].Body, "suspected repeated Stop") {
		t.Fatalf("unexpected stop_thrash row: %+v", rows[0])
	}
	if _, rings := attentionRows(t, fx.env, fx.hub); rings != 1 {
		t.Fatalf("rings = %d, want 1", rings)
	}

	// Forced Stop #4 in the same prompt keeps no duplicate row and never ends turn.
	fx.hook(t, EventPostTool, HookInput{PromptID: "p1"})
	_, out4 := fx.hook(t, EventStop, HookInput{PromptID: "p1", StopHookActive: true})
	if out4 != "" {
		t.Fatalf("forced Stop #4 rendered %q, want empty", out4)
	}
	if rows := fx.stopThrashRows(t); len(rows) != 1 {
		t.Fatalf("after 4th forced Stop: got %d stop_thrash rows, want 1", len(rows))
	}

	// Corex's own block excludes the following forced Stop from the count.
	fx.hook(t, EventPrompt, HookInput{PromptID: "p2"})
	fx.deliverPeerMail(t, "m-p2", core.PriorityNormal, false)
	_, outBlock := fx.hook(t, EventStop, HookInput{PromptID: "p2", StopHookActive: false})
	if !strings.Contains(outBlock, `"decision":"block"`) {
		t.Fatalf("p2 mail block = %q", outBlock)
	}
	sgMoveToCur(t, fx.env.Paths.Root(), "claude-01", "m-p2")
	fx.hook(t, EventPostTool, HookInput{PromptID: "p2"})
	// This forced Stop follows corex's block -> count stays 0.
	fx.hook(t, EventStop, HookInput{PromptID: "p2", StopHookActive: true})
	// Next 2 forced Stops -> count 1, 2 (still only 1 row total from p1).
	for range 2 {
		fx.hook(t, EventPostTool, HookInput{PromptID: "p2"})
		fx.hook(t, EventStop, HookInput{PromptID: "p2", StopHookActive: true})
	}
	if rows := fx.stopThrashRows(t); len(rows) != 1 {
		t.Fatalf("expected p2 count=2 (excluding corex block) to keep 1 total row, got %d", len(rows))
	}
	// 3rd real forced Stop in p2 -> now 2 total rows!
	fx.hook(t, EventPostTool, HookInput{PromptID: "p2"})
	fx.hook(t, EventStop, HookInput{PromptID: "p2", StopHookActive: true})
	if rows := fx.stopThrashRows(t); len(rows) != 2 {
		t.Fatalf("after p2 3rd forced Stop: got %d rows, want 2", len(rows))
	}

	// Reset on Claude session change (in-process /clear): 2 before + 2 after does not trigger.
	fx.hook(t, EventPrompt, HookInput{SessionID: "sess-1", PromptID: "p3"})
	fx.hook(t, EventStop, HookInput{SessionID: "sess-1", PromptID: "p3", StopHookActive: true})
	fx.hook(t, EventStop, HookInput{SessionID: "sess-1", PromptID: "p3", StopHookActive: true})
	fx.hook(t, EventStop, HookInput{SessionID: "sess-2", PromptID: "p3", StopHookActive: true})
	fx.hook(t, EventStop, HookInput{SessionID: "sess-2", PromptID: "p3", StopHookActive: true})
	if rows := fx.stopThrashRows(t); len(rows) != 2 {
		t.Fatalf("session reset failed: got %d rows, want 2", len(rows))
	}
}

func TestStopGateAndThrashResetOnLeaseReplacementSameIncarnation(t *testing.T) {
	fx := stopGateWorld(t)
	// Prompt p1: hand back, observe unblocked Stop (so the gate is armed for p1).
	fx.hook(t, EventPrompt, HookInput{SessionID: "sess-1", PromptID: "p1"})
	fx.handBack(t, HandBackRequest{Body: "Blocked on me: pre-lease"})
	fx.hook(t, EventStop, HookInput{SessionID: "sess-1", PromptID: "p1", StopHookActive: false})

	// Replace the lease while keeping the exact same PID (same Incarnation), session, and prompt_id.
	lead := recordOf(t, fx.env, "claude-01")
	if _, err := fx.env.releaseLease(lead, store.Departure{Reason: store.DepartSessionEnd, At: fx.now}); err != nil {
		t.Fatal(err)
	}
	fx.now = fx.now.Add(time.Minute)
	if _, err := fx.env.Store.AcquireLease(store.Lease{
		Handle: "claude-01", Place: lead.Place,
		Incarnation: store.Incarnation{PID: os.Getpid()}, AcquiredAt: fx.now,
	}, fx.now); err != nil {
		t.Fatal(err)
	}

	// Under the new lease, a forced Stop with the SAME session_id and prompt_id must NOT
	// fire continue:false for the pre-lease hand-back, and must start ForcedStops from 1.
	if _, out := fx.hook(t, EventStop, HookInput{SessionID: "sess-1", PromptID: "p1", StopHookActive: true}); out != "" {
		t.Fatalf("post-lease forced Stop under same prompt_id rendered %q, want empty", out)
	}
	tr, ok, err := fx.env.Store.Turn("claude-01")
	if err != nil || !ok || tr.Prompt == nil || tr.Prompt.HandBackGen != 0 || tr.Prompt.ForcedStops != 1 {
		t.Fatalf("after lease replacement + 1 forced Stop: prompt=%+v (ok=%v err=%v), want HandBackGen=0 ForcedStops=1", tr.Prompt, ok, err)
	}
	// A 2nd forced Stop under the new lease still does not fire the gate or thrash (ForcedStops=2).
	if _, out := fx.hook(t, EventStop, HookInput{SessionID: "sess-1", PromptID: "p1", StopHookActive: true}); out != "" {
		t.Fatalf("2nd post-lease forced Stop rendered %q, want empty", out)
	}
	if rows := fx.stopThrashRows(t); len(rows) != 0 {
		t.Fatalf("post-lease 2nd forced Stop wrote stop_thrash early: %+v", rows)
	}

	// Now verify 2 forced Stops before lease replacement + 2 after does not trigger stop_thrash.
	fx2 := stopGateWorld(t)
	fx2.hook(t, EventPrompt, HookInput{SessionID: "sess-1", PromptID: "p1"})
	fx2.hook(t, EventStop, HookInput{SessionID: "sess-1", PromptID: "p1", StopHookActive: true})
	fx2.hook(t, EventStop, HookInput{SessionID: "sess-1", PromptID: "p1", StopHookActive: true})
	lead2 := recordOf(t, fx2.env, "claude-01")
	if _, err := fx2.env.releaseLease(lead2, store.Departure{Reason: store.DepartSessionEnd, At: fx2.now}); err != nil {
		t.Fatal(err)
	}
	fx2.now = fx2.now.Add(time.Minute)
	if _, err := fx2.env.Store.AcquireLease(store.Lease{
		Handle: "claude-01", Place: lead2.Place,
		Incarnation: store.Incarnation{PID: os.Getpid()}, AcquiredAt: fx2.now,
	}, fx2.now); err != nil {
		t.Fatal(err)
	}
	fx2.hook(t, EventStop, HookInput{SessionID: "sess-1", PromptID: "p1", StopHookActive: true})
	fx2.hook(t, EventStop, HookInput{SessionID: "sess-1", PromptID: "p1", StopHookActive: true})
	if rows := fx2.stopThrashRows(t); len(rows) != 0 {
		t.Fatalf("2 pre-lease + 2 post-lease forced Stops wrote stop_thrash: %+v", rows)
	}
	// 3rd post-lease forced Stop triggers stop_thrash cleanly.
	fx2.hook(t, EventStop, HookInput{SessionID: "sess-1", PromptID: "p1", StopHookActive: true})
	if rows := fx2.stopThrashRows(t); len(rows) != 1 {
		t.Fatalf("3rd post-lease forced Stop got %d rows, want 1", len(rows))
	}
}

func TestStopThrashPendingSurvivesResetAndRespectsCloseFence(t *testing.T) {
	t.Run("pending occurrence survives prompt, session, and lease resets until kept", func(t *testing.T) {
		fx := stopGateWorld(t)
		// Block Hub inbox persistence by placing a directory where inbox.jsonl lives.
		inboxPath := fx.env.Paths.HubInboxPath(fx.hub)
		if err := os.MkdirAll(inboxPath, 0o700); err != nil {
			t.Fatal(err)
		}

		fx.hook(t, EventPrompt, HookInput{PromptID: "p1"})
		fx.hook(t, EventStop, HookInput{PromptID: "p1", StopHookActive: false})
		for range 3 {
			fx.hook(t, EventPostTool, HookInput{PromptID: "p1"})
			fx.hook(t, EventStop, HookInput{PromptID: "p1", StopHookActive: true})
		}
		tr, ok, err := fx.env.Store.Turn("claude-01")
		if err != nil || !ok || len(tr.PendingThrash) != 1 {
			t.Fatalf("expected 1 PendingThrash on TurnRecord after inbox write failure: %+v (ok=%v err=%v)", tr, ok, err)
		}
		origKey := tr.PendingThrash[0].Key

		// Prompt reset while inbox still unwritable: PendingThrash must survive!
		fx.hook(t, EventPrompt, HookInput{PromptID: "p2"})
		tr, _, _ = fx.env.Store.Turn("claude-01")
		if len(tr.PendingThrash) != 1 || tr.PendingThrash[0].Key != origKey || tr.Prompt.ForcedStops != 0 {
			t.Fatalf("after prompt reset: %+v, want origKey preserved and ForcedStops=0", tr)
		}

		// Lease replacement (new epoch + acquired_at) while inbox still unwritable: PendingThrash must survive!
		lead := recordOf(t, fx.env, "claude-01")
		if _, err := fx.env.releaseLease(lead, store.Departure{Reason: store.DepartSessionEnd, At: fx.now}); err != nil {
			t.Fatal(err)
		}
		fx.now = fx.now.Add(time.Minute)
		if _, err := fx.env.Store.AcquireLease(store.Lease{
			Handle: "claude-01", Place: lead.Place,
			Incarnation: store.Incarnation{PID: os.Getpid()}, AcquiredAt: fx.now,
		}, fx.now); err != nil {
			t.Fatal(err)
		}
		// Session change too (sess-new), still unwritable.
		fx.hook(t, EventPrompt, HookInput{SessionID: "sess-new", PromptID: "p3"})
		tr, _, _ = fx.env.Store.Turn("claude-01")
		if len(tr.PendingThrash) != 1 || tr.PendingThrash[0].Key != origKey {
			t.Fatalf("after lease+session reset: %+v, want origKey preserved", tr)
		}

		// Restore inbox writability: next hook flushes the surviving PendingThrash and clears it!
		if err := os.Remove(inboxPath); err != nil {
			t.Fatal(err)
		}
		fx.hook(t, EventPostTool, HookInput{SessionID: "sess-new", PromptID: "p3"})

		rows := fx.stopThrashRows(t)
		if len(rows) != 1 || !strings.HasSuffix(rows[0].DedupeKey, "@"+origKey) {
			t.Fatalf("flushed stop_thrash rows = %+v, want 1 row with key %q", rows, origKey)
		}
		tr, _, _ = fx.env.Store.Turn("claude-01")
		if len(tr.PendingThrash) != 0 {
			t.Fatalf("expected PendingThrash cleared after flush, got %+v", tr.PendingThrash)
		}
	})

	t.Run("closing fence prevents stop_thrash write", func(t *testing.T) {
		fx := stopGateWorld(t)
		if err := fx.env.Store.MarkClosing("session:e", store.Closing{At: fx.now}); err != nil {
			t.Fatal(err)
		}
		fx.hook(t, EventPrompt, HookInput{PromptID: "p1"})
		for range 3 {
			fx.hook(t, EventStop, HookInput{PromptID: "p1", StopHookActive: true})
		}
		if rows := fx.stopThrashRows(t); len(rows) != 0 {
			t.Fatalf("closing-fenced Epic wrote stop_thrash rows: %+v", rows)
		}
		if tr, _, _ := fx.env.Store.Turn("claude-01"); len(tr.PendingThrash) != 0 {
			t.Fatalf("closing-fenced Epic left PendingThrash: %+v", tr.PendingThrash)
		}
	})

	t.Run("closed Epic prevents stop_thrash write", func(t *testing.T) {
		fx := stopGateWorld(t)
		lc, _, _ := fx.env.Store.EpicLifecycle("session:e")
		lc.Advance(store.EpicClosed, fx.now)
		if err := fx.env.Store.PutEpicLifecycle(lc); err != nil {
			t.Fatal(err)
		}
		fx.hook(t, EventPrompt, HookInput{PromptID: "p1"})
		for range 3 {
			fx.hook(t, EventStop, HookInput{PromptID: "p1", StopHookActive: true})
		}
		if rows := fx.stopThrashRows(t); len(rows) != 0 {
			t.Fatalf("closed Epic wrote stop_thrash rows: %+v", rows)
		}
		if tr, _, _ := fx.env.Store.Turn("claude-01"); len(tr.PendingThrash) != 0 {
			t.Fatalf("closed Epic left PendingThrash: %+v", tr.PendingThrash)
		}
	})

	t.Run("Hub-less Epic skips stop_thrash silently", func(t *testing.T) {
		fx := stopGateWorld(t)
		if _, err := fx.env.Store.DeleteLink(core.Link{
			Hub: fx.hubKey, Personal: core.SessionKey{Server: fakeServer, SessionID: "session:p"},
			PreferredPersonal: "claude-09", Epic: core.SessionKey{Server: fakeServer, SessionID: "session:e"},
		}); err != nil {
			t.Fatal(err)
		}
		lc, _, _ := fx.env.Store.EpicLifecycle("session:e")
		lc.Hub = ""
		if err := fx.env.Store.PutEpicLifecycle(lc); err != nil {
			t.Fatal(err)
		}
		fx.hook(t, EventPrompt, HookInput{PromptID: "p1"})
		for range 3 {
			fx.hook(t, EventStop, HookInput{PromptID: "p1", StopHookActive: true})
		}
		if rows := fx.stopThrashRows(t); len(rows) != 0 {
			t.Fatalf("Hub-less Epic wrote stop_thrash rows: %+v", rows)
		}
		if tr, _, _ := fx.env.Store.Turn("claude-01"); len(tr.PendingThrash) != 0 {
			t.Fatalf("Hub-less Epic left PendingThrash: %+v", tr.PendingThrash)
		}
	})
}
