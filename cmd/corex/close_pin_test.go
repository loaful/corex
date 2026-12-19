package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/loaful/corex/internal/store"
)

// --expected-seq and --expected-digest come together or not at all, and
// each is checked before any caller lookup: one alone is exit 2 usage, a
// seq below 1 or a digest that is not sha256:<64 lowercase hex> (or the
// bare 64 digits) exit 2 invalid_input.
func TestEpicCloseRejectsAHalfPin(t *testing.T) {
	isolate(t)
	stubTools(t)
	s := "session:01a1eac4-f222-7d79-9291-9a8a86d39ec3"
	digest := "sha256:" + strings.Repeat("ab", 32)
	check(t, []want{
		{[]string{"epic", "close", s, "--asked", "close it", "--expected-seq", "2"}, 2, "usage"},
		{[]string{"epic", "close", s, "--asked", "close it", "--expected-digest", digest}, 2, "usage"},
		{[]string{"epic", "close", s, "--dry-run", "--expected-seq", "2"}, 2, "usage"},
		{[]string{"epic", "close", s, "--asked", "close it", "--expected-seq", "0", "--expected-digest", digest}, 2, "invalid_input"},
		{[]string{"epic", "close", s, "--asked", "close it", "--expected-seq", "2", "--expected-digest", "sha256:" + strings.Repeat("AB", 32)}, 2, "invalid_input"},
		{[]string{"epic", "close", s, "--asked", "close it", "--expected-seq", "2", "--expected-digest", "sha256:abc"}, 2, "invalid_input"},
		// A whole pin passes the shape checks; the close then finds no Epic.
		{[]string{"epic", "close", s, "--asked", "close it", "--expected-seq", "2", "--expected-digest", digest}, 4, "not_found"},
		{[]string{"epic", "close", s, "--asked", "close it", "--expected-seq", "2", "--expected-digest", strings.Repeat("ab", 32)}, 4, "not_found"},
	})
}

// At the CLI seam the Hub reads the pair from epic show and passes it to
// epic close: a preview of the close on the pair shown passes, and once the
// lead hands back again the same pair exits 5 hand_back_mismatch, --force
// and --dry-run or not, with what was expected and what was found.
func TestEpicCloseTakesThePairEpicShowPrints(t *testing.T) {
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
	handBack(1, "## Review queue\n- S1 merged\n")

	code, env := machine(t, "epic", "show", session, "--hub", hub, "--fields", "hand_back")
	var shown struct {
		HandBack struct {
			Seq    int    `json:"seq"`
			Digest string `json:"digest"`
		} `json:"hand_back"`
	}
	if code != 0 || json.Unmarshal(env.Data, &shown) != nil || shown.HandBack.Seq != 1 || !strings.HasPrefix(shown.HandBack.Digest, "sha256:") {
		t.Fatalf("epic show: exit %d %s %+v", code, env.Data, env.Error)
	}
	seq := "1"
	closeArgs := func(extra ...string) []string {
		return append([]string{"epic", "close", session, "--hub", hub, "--asked", "关掉", "--expected-seq", seq, "--expected-digest", shown.HandBack.Digest}, extra...)
	}
	// The pin holds: a preview of the close on it passes every guard.
	var preview struct {
		DryRun bool `json:"dry_run"`
	}
	if code, env := machine(t, closeArgs("--force", "--dry-run")...); code != 0 || json.Unmarshal(env.Data, &preview) != nil || !preview.DryRun {
		t.Fatalf("the pair epic show printed: exit %d %s %+v", code, env.Data, env.Error)
	}

	latest := handBack(2, "## Review queue\n- S1 merged\n- S2 merged\n")
	for _, extra := range [][]string{nil, {"--force"}, {"--force", "--dry-run"}, {"--op-id", "close-" + session + "-seq-1"}} {
		code, env := machine(t, closeArgs(extra...)...)
		if code != 5 || env.code() != "conflict" || env.Error.Details["reason"] != "hand_back_mismatch" ||
			env.Error.Details["expected_seq"] != float64(1) || env.Error.Details["expected_digest"] != shown.HandBack.Digest ||
			env.Error.Details["hand_back_seq"] != float64(2) || env.Error.Details["hand_back_digest"] != latest.Digest {
			t.Errorf("%q: exit %d %+v", extra, code, env.Error)
		}
	}
}

// The pair is decided by presence, not by value: an empty --expected-digest
// is still given, so alone it is exit 2 usage and beside a seq it is a pin
// to check (exit 2 invalid_input), never a close with no pin. --input sets
// the flags as the command line does.
func TestEpicCloseAnEmptyDigestIsNoPinOfNone(t *testing.T) {
	isolate(t)
	stubTools(t)
	s := "session:01a1eac4-f222-7d79-9291-9a8a86d39ec3"
	check(t, []want{
		{[]string{"epic", "close", s, "--dry-run", "--expected-digest="}, 2, "usage"},
		{[]string{"epic", "close", s, "--asked", "close it", "--expected-digest="}, 2, "usage"},
		{[]string{"epic", "close", s, "--dry-run", "--expected-seq", "1", "--expected-digest="}, 2, "invalid_input"},
	})
	for _, c := range []struct {
		input string
		code  int
		want  string
	}{
		{`{"session":"` + s + `","dry-run":true,"expected-digest":""}`, 2, "usage"},
		{`{"session":"` + s + `","dry-run":true,"expected_digest":""}`, 2, "usage"},
		{`{"session":"` + s + `","dry-run":true,"expected-seq":1,"expected-digest":""}`, 2, "invalid_input"},
		{`{"session":"` + s + `","dry-run":true,"expected-seq":1}`, 2, "usage"},
	} {
		code, env := machine(t, "epic", "close", "--input", c.input)
		if code != c.code || env.code() != c.want {
			t.Errorf("--input %s: exit %d %+v, want %d %s", c.input, code, env.Error, c.code, c.want)
		}
	}
}

// Hand-back numbering has no cap, so neither has --expected-seq: a seq
// past a million is a pin like any other (the close then finds no Epic).
func TestEpicCloseTakesAnySeq(t *testing.T) {
	isolate(t)
	stubTools(t)
	s := "session:01a1eac4-f222-7d79-9291-9a8a86d39ec3"
	digest := "sha256:" + strings.Repeat("ab", 32)
	check(t, []want{
		{[]string{"epic", "close", s, "--asked", "close it", "--expected-seq", "1000001", "--expected-digest", digest}, 4, "not_found"},
		{[]string{"epic", "close", s, "--asked", "close it", "--expected-seq", "9223372036854775807", "--expected-digest", digest}, 4, "not_found"},
	})
}
