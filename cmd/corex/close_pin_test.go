package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/core"
	"github.com/loaful/corex/internal/store"
)

// --hand-back is a hand-back's seq, 1 or more and with no cap, checked before
// any caller lookup.
func TestEpicCloseTakesAHandBackSeq(t *testing.T) {
	isolate(t)
	stubTools(t)
	s := "session:01a1eac4-f222-7d79-9291-9a8a86d39ec3"
	check(t, []want{
		{[]string{"epic", "close", s, "--asked", "close it", "--hand-back", "0"}, 2, "invalid_input"},
		{[]string{"epic", "close", s, "--dry-run", "--hand-back", "x"}, 2, "invalid_input"},
		{[]string{"epic", "close", s, "--dry-run", "--hand-back="}, 2, "invalid_input"},
		{[]string{"epic", "close", "--input", `{"session":"` + s + `","dry-run":true,"hand_back":0}`}, 2, "invalid_input"},
		// A seq passes; the close then finds no Epic.
		{[]string{"epic", "close", s, "--asked", "close it", "--hand-back", "2"}, 4, "not_found"},
		{[]string{"epic", "close", s, "--asked", "close it", "--hand-back", "9223372036854775807"}, 4, "not_found"},
	})
}

// At the CLI seam the Hub reads the seq from epic show and passes it to
// epic close: a preview of the close on the one shown passes, and once the
// lead hands back again the same seq exits 5 hand_back_mismatch, --force
// and --dry-run or not, with what was expected and what was found.
func TestEpicCloseTakesTheHandBackEpicShowPrints(t *testing.T) {
	// No agent of the Epic runs above this test: the user runs epic show
	// and epic close, and the lead's hand-backs are recorded as its run
	// records them (hand-back.json, then the lifecycle lists it).
	s, session, hub := epicAttentionWorld(t, "")
	handBack := func(seq int, body string) store.HandBack {
		t.Helper()
		h := store.HandBack{By: "claude-01", At: time.Now().UTC(), Body: body, Seq: seq, Digest: store.HandBackDigest(body)}
		if err := s.PutHandBack(session, h); err != nil {
			t.Fatal(err)
		}
		lc, _, err := s.EpicLifecycle(session)
		if err != nil {
			t.Fatal(err)
		}
		lc.NoteHandBack(h)
		if err := s.PutEpicLifecycle(lc); err != nil {
			t.Fatal(err)
		}
		return h
	}
	first := handBack(1, "## Review queue\n- S1 merged\n")

	code, env := machine(t, "epic", "show", session, "--hub", hub, "--fields", "hand_back")
	var shown struct {
		HandBack struct {
			Seq int `json:"seq"`
		} `json:"hand_back"`
	}
	if code != 0 || json.Unmarshal(env.Data, &shown) != nil || shown.HandBack.Seq != 1 {
		t.Fatalf("epic show: exit %d %s %+v", code, env.Data, env.Error)
	}
	closeArgs := func(extra ...string) []string {
		return append([]string{"epic", "close", session, "--hub", hub, "--asked", "关掉", "--hand-back", strconv.Itoa(shown.HandBack.Seq)}, extra...)
	}
	// The pin holds: a preview of the close on it passes every guard.
	var preview struct {
		DryRun bool `json:"dry_run"`
	}
	if code, env := machine(t, closeArgs("--force", "--dry-run")...); code != 0 || json.Unmarshal(env.Data, &preview) != nil || !preview.DryRun {
		t.Fatalf("the hand-back epic show printed: exit %d %s %+v", code, env.Data, env.Error)
	}

	handBack(2, "## Review queue\n- S1 merged\n- S2 merged\n")
	for _, extra := range [][]string{nil, {"--force"}, {"--force", "--dry-run"}, {"--op-id", "close-" + session + "-seq-1"}} {
		code, env := machine(t, closeArgs(extra...)...)
		if code != 5 || env.code() != "conflict" || env.Error.Details["reason"] != "hand_back_mismatch" ||
			env.Error.Details["hand_back"] != float64(1) || env.Error.Details["hand_back_seq"] != float64(2) {
			t.Errorf("%q: exit %d %+v", extra, code, env.Error)
		}
	}

	// A close as v1.13.0 took it, with the digest of another report than its
	// seq names, is not answered with a close on that seq.
	digest := store.HandBackDigest("## Review queue\n- S1 merged\n- S2 merged\n")
	for _, c := range []struct {
		args []string
		exit int
		next string
	}{
		{[]string{session, "--expected-seq", "2", "--expected-digest", digest}, 2, "corex epic close " + session + " --hand-back 2"},
		{[]string{session, "--expected-seq", "2", "--expected-digest", strings.TrimPrefix(digest, "sha256:")}, 2, "corex epic close " + session + " --hand-back 2"},
		{[]string{session, "--expected-seq", "2", "--expected-digest", first.Digest}, 5, "corex epic show " + session},
		{[]string{"--input", `{"session":"` + session + `","expected_seq":2,"expected_digest":"` + first.Digest + `"}`}, 5, "corex epic show " + session},
	} {
		code, env := machine(t, append([]string{"epic", "close"}, c.args...)...)
		if code != c.exit || nextOf(env.Error.NextAction) != c.next {
			t.Errorf("%q: exit %d %+v, next %s", c.args, code, env.Error, nextOf(env.Error.NextAction))
		}
	}
}

// End-to-end CLI contract: `corex epic close --hand-back <seq>` persists and
// projects lifecycle.closed_hand_back_seq and lifecycle.closed_hand_back_digest
// on `corex epic list --include-closed --json` (including across crash-recovery
// replay), while an unpinned keyed close, forced close without --hand-back, and
// legacy tombstones leave both fields omitted.
func TestEpicListIncludeClosedProjectsCloseHandBackPinCLI(t *testing.T) {
	isolate(t)
	fakeRex(t, "*) echo 'no such target' >&2; exit 3 ;;")
	amqStub := filepath.Join(t.TempDir(), "amq")
	if err := os.WriteFile(amqStub, []byte("#!/bin/sh\necho '{\"schema\":2,\"wake\":{\"status\":\"missing\"}}'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COREX_AMQ", amqStub)

	s := store.Store{P: store.Paths{Home: os.Getenv("COREX_HOME")}}
	hub, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv := "unix:///t.sock"
	t.Setenv("REX_SERVER", srv)
	hubKey := core.NewHubKey(srv, hub)
	now := time.Now().UTC()

	seedEpic := func(session, name, report string) store.HandBack {
		t.Helper()
		if err := s.PutSessionPolicy(store.SessionPolicy{
			Kind: store.PolicyEpic, SessionID: session, Server: srv, LeadRole: "implementer", CreatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
		h := store.HandBack{By: "claude-01", At: now, Body: report, Seq: 1, Digest: store.HandBackDigest(report)}
		if err := s.PutHandBack(session, h); err != nil {
			t.Fatal(err)
		}
		lc := store.EpicLifecycle{SessionID: session, Server: srv, Hub: hubKey, Name: name, State: store.EpicOpened, UpdatedAt: now}
		lc.NoteHandBack(h)
		if err := s.PutEpicLifecycle(lc); err != nil {
			t.Fatal(err)
		}
		if err := s.PutLink(core.Link{
			Hub: hubKey, Personal: core.SessionKey{Server: srv, SessionID: "session:hub"},
			Epic: core.SessionKey{Server: srv, SessionID: session}, CreatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
		return h
	}

	sPinned := "session:01a1eac4-f222-7d79-9291-9a8a86d39f01"
	sUnpinnedKeyed := "session:01a1eac4-f222-7d79-9291-9a8a86d39f02"
	sUnpinnedForced := "session:01a1eac4-f222-7d79-9291-9a8a86d39f03"
	sReplayed := "session:01a1eac4-f222-7d79-9291-9a8a86d39f04"
	sLegacy := "session:01a1eac4-f222-7d79-9291-9a8a86d39f05"

	hbPinned := seedEpic(sPinned, "pinned-epic", "## Review queue\n- S1 pinned\n")
	_ = seedEpic(sUnpinnedKeyed, "unpinned-keyed-epic", "## Review queue\n- S1 unpinned keyed\n")
	_ = seedEpic(sUnpinnedForced, "unpinned-forced-epic", "## Review queue\n- S1 unpinned forced\n")
	hbReplayed := seedEpic(sReplayed, "replayed-pinned-epic", "## Review queue\n- S1 replayed\n")

	// 1. Pinned close with --hand-back 1 --op-id.
	if code, env := machine(t, "epic", "close", sPinned, "--hub", hub, "--asked", "close it", "--force", "--hand-back", "1", "--op-id", "op-pinned"); code != 0 {
		t.Fatalf("pinned close: exit %d %+v", code, env.Error)
	}

	// 2. Unpinned keyed close (populates close_op_id beside hand_backs, without --hand-back).
	if code, env := machine(t, "epic", "close", sUnpinnedKeyed, "--hub", hub, "--asked", "close it", "--force", "--op-id", "op-unpinned"); code != 0 {
		t.Fatalf("unpinned keyed close: exit %d %+v", code, env.Error)
	}

	// 3. Forced unpinned close (no --hand-back, no --op-id).
	if code, env := machine(t, "epic", "close", sUnpinnedForced, "--hub", hub, "--asked", "force close", "--force"); code != 0 {
		t.Fatalf("forced unpinned close: exit %d %+v", code, env.Error)
	}

	// 4. Crash-recovery replay of a pinned close: fail first run on kill, then replay with same --op-id.
	failRexDir := t.TempDir()
	failRex := filepath.Join(failRexDir, "rex")
	if err := os.WriteFile(failRex, []byte("#!/bin/sh\necho 'rex crashed mid-kill' >&2\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	origRex := os.Getenv("COREX_REX")
	t.Setenv("COREX_REX", failRex)
	if code, _ := machine(t, "epic", "close", sReplayed, "--hub", hub, "--asked", "close it", "--force", "--hand-back", "1", "--op-id", "op-replayed"); code == 0 {
		t.Fatal("expected first close attempt to fail when rex kill errors")
	}
	t.Setenv("COREX_REX", origRex)
	code, env := machine(t, "epic", "close", sReplayed, "--hub", hub, "--asked", "close it", "--force", "--hand-back", "1", "--op-id", "op-replayed")
	if code != 0 {
		t.Fatalf("replayed pinned close: exit %d %+v", code, env.Error)
	}
	var replayedRes struct {
		Replayed       bool   `json:"replayed"`
		LifecycleState string `json:"lifecycle_state"`
	}
	if err := json.Unmarshal(env.Data, &replayedRes); err != nil || !replayedRes.Replayed || replayedRes.LifecycleState != store.EpicClosed {
		t.Fatalf("replayed close result: %s %v", env.Data, err)
	}

	// 5. Legacy pre-upgrade tombstone JSON without the new close pin fields.
	legacyDir := s.P.SessionDir(sLegacy)
	if err := os.MkdirAll(legacyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	legacyBytes, err := json.Marshal(map[string]any{
		"session_id":  sLegacy,
		"server":      srv,
		"hub":         hubKey,
		"name":        "legacy-closed",
		"state":       store.EpicClosed,
		"close_op_id": "op-legacy",
		"closed_at":   now,
		"updated_at":  now,
		"closed_links": []core.Link{{
			Hub:  hubKey,
			Epic: core.SessionKey{Server: srv, SessionID: sLegacy},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacyDir, "lifecycle.json"), legacyBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	// Public closed-Epic read: corex epic list --include-closed --json.
	code, env = machine(t, "epic", "list", "--hub", hub, "--include-closed")
	if code != 0 {
		t.Fatalf("epic list --include-closed: exit %d %+v", code, env.Error)
	}
	var page struct {
		Items []struct {
			SessionID string         `json:"session_id"`
			Lifecycle map[string]any `json:"lifecycle"`
		} `json:"items"`
	}
	if err := json.Unmarshal(env.Data, &page); err != nil {
		t.Fatalf("decode epic list: %v\n%s", err, env.Data)
	}
	byID := map[string]map[string]any{}
	for _, it := range page.Items {
		byID[it.SessionID] = it.Lifecycle
	}
	if len(byID) != 5 {
		t.Fatalf("expected 5 closed Epics, got %d: %s", len(byID), env.Data)
	}

	// Pinned close projects seq and digest.
	if lc := byID[sPinned]; lc["closed_hand_back_seq"] != float64(1) || lc["closed_hand_back_digest"] != hbPinned.Digest || lc["close_op_id"] != "op-pinned" {
		t.Errorf("sPinned lifecycle = %+v, want seq=1 digest=%s", lc, hbPinned.Digest)
	}
	// Crash-recovered replayed pinned close preserves and projects seq and digest.
	if lc := byID[sReplayed]; lc["closed_hand_back_seq"] != float64(1) || lc["closed_hand_back_digest"] != hbReplayed.Digest || lc["close_op_id"] != "op-replayed" {
		t.Errorf("sReplayed lifecycle = %+v, want seq=1 digest=%s", lc, hbReplayed.Digest)
	}
	// Unpinned keyed close keeps close_op_id and hand_backs but omits both close pin fields.
	if lc := byID[sUnpinnedKeyed]; lc["close_op_id"] != "op-unpinned" || lc["closed_hand_back_seq"] != nil || lc["closed_hand_back_digest"] != nil {
		t.Errorf("sUnpinnedKeyed lifecycle = %+v, want close_op_id set and close pin omitted", lc)
	} else if _, hasSeq := lc["closed_hand_back_seq"]; hasSeq {
		t.Errorf("sUnpinnedKeyed leaked closed_hand_back_seq key: %+v", lc)
	} else if _, hasDigest := lc["closed_hand_back_digest"]; hasDigest {
		t.Errorf("sUnpinnedKeyed leaked closed_hand_back_digest key: %+v", lc)
	} else if hbs, _ := lc["hand_backs"].([]any); len(hbs) != 1 {
		t.Errorf("sUnpinnedKeyed hand_backs = %+v, want 1 entry", lc["hand_backs"])
	}
	// Forced unpinned close and legacy tombstone both omit close pin fields.
	for name, sid := range map[string]string{"forced unpinned": sUnpinnedForced, "legacy": sLegacy} {
		lc := byID[sid]
		if _, hasSeq := lc["closed_hand_back_seq"]; hasSeq {
			t.Errorf("%s leaked closed_hand_back_seq: %+v", name, lc)
		}
		if _, hasDigest := lc["closed_hand_back_digest"]; hasDigest {
			t.Errorf("%s leaked closed_hand_back_digest: %+v", name, lc)
		}
	}
}
