package main

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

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
