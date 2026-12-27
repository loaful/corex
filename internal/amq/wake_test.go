package amq

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const checkValid = `{"schema":2,"agent":"claude-2","wake":{"status":"valid","live":true,"pid":88168,"mode":"inject-via","owner_bound":false,"generation":"565a19d9fb55b5fef7564769ebc161d7","target_digest":"sha256:b0b8"}}`
const checkStale = `{"schema":2,"agent":"bob","wake":{"status":"stale","live":false,"pid":21119,"generation":"595690c624217b8bdb2e631c44db7411","target_digest":"sha256:x"}}`

// A live waker still running the AMQ image it started with, after an upgrade.
const checkValidOldImage = `{"schema":2,"agent":"claude","wake":{"status":"valid","live":true,"pid":40453,"mode":"inject-via","owner_bound":false,"generation":"25a9b211849c2ccc64382bd406bf8e40","target_digest":"sha256:30f1"},"image":{"running":{"path":"/opt/homebrew/Cellar/amq/0.80.1/bin/amq","version":"0.80.1"},"current":{"path":"/opt/homebrew/Cellar/amq/0.81.1/bin/amq","version":"0.81.1"},"status":"different"}}`
const checkValidOutdatedImage = `{"schema":2,"agent":"claude","wake":{"status":"valid","live":true,"pid":40453,"mode":"inject-via","owner_bound":false,"generation":"25a9b211849c2ccc64382bd406bf8e40","target_digest":"sha256:30f1"},"image":{"running":{"path":"/opt/homebrew/Cellar/amq/0.184.0/bin/amq","version":"0.184.0"},"current":{"path":"/opt/homebrew/Cellar/amq/0.202.0/bin/amq","version":"0.202.0"},"status":"outdated"}}`
const checkValidSameImage = `{"schema":2,"agent":"claude","wake":{"status":"valid","live":true,"pid":40453,"mode":"inject-via","owner_bound":false,"generation":"25a9b211849c2ccc64382bd406bf8e40","target_digest":"sha256:30f1"},"image":{"running":{"path":"/opt/homebrew/Cellar/amq/0.202.0/bin/amq","version":"0.202.0"},"current":{"path":"/opt/homebrew/Cellar/amq/0.202.0/bin/amq","version":"0.202.0"},"status":"same"}}`

// A live waker whose loop is ringing a doorbell answers no probe meanwhile.
const checkRinging = `{"schema":2,"agent":"claude-2","wake":{"status":"degraded","live":true,"pid":88168,"mode":"inject-via","owner_bound":false,"generation":"565a19d9fb55b5fef7564769ebc161d7","target_digest":"sha256:b0b8"},"health":{"status":"unresponsive","detail":"wake health endpoint is unresponsive"}}`

// A live waker that speaks no probe protocol, and one whose loop answers that
// it is retrying.
const checkUnproven = `{"schema":2,"agent":"claude-2","wake":{"status":"unverified","live":true,"pid":88168,"mode":"inject-via","owner_bound":false,"generation":"565a19d9fb55b5fef7564769ebc161d7","target_digest":"sha256:b0b8"},"health":{"status":"unknown","detail":null}}`
const checkRetrying = `{"schema":2,"agent":"claude-2","wake":{"status":"degraded","live":true,"pid":88168,"mode":"inject-via","owner_bound":false,"generation":"565a19d9fb55b5fef7564769ebc161d7","target_digest":"sha256:b0b8"},"health":{"status":"degraded","detail":"wake loop reports degraded"}}`
const checkMissing = `{"schema":2,"agent":"bob","wake":{"status":"missing","live":false,"pid":null,"mode":null,"owner_bound":false,"generation":null,"target_digest":null}}`

func TestParseWakeCheck(t *testing.T) {
	st, err := ParseWakeCheck([]byte(checkValid))
	if err != nil || st.Status != "valid" || !st.Live || st.PID != 88168 || st.Generation != "565a19d9fb55b5fef7564769ebc161d7" {
		t.Fatalf("valid: %+v err=%v", st, err)
	}
	st, err = ParseWakeCheck([]byte(checkMissing))
	if err != nil || st.Status != "missing" || st.Live || st.PID != 0 || st.Generation != "" {
		t.Fatalf("missing: %+v err=%v", st, err)
	}
	if st.ImageOutdated {
		t.Error("a check without an image block is not outdated")
	}
	st, err = ParseWakeCheck([]byte(checkValidOldImage))
	if err != nil || !st.ImageOutdated {
		t.Fatalf("old image (different): %+v err=%v", st, err)
	}
	st, err = ParseWakeCheck([]byte(checkValidOutdatedImage))
	if err != nil || !st.ImageOutdated {
		t.Fatalf("old image (outdated): %+v err=%v", st, err)
	}
	st, err = ParseWakeCheck([]byte(checkValidSameImage))
	if err != nil || st.ImageOutdated {
		t.Fatalf("same image must not be outdated: %+v err=%v", st, err)
	}
	for js, silent := range map[string]bool{checkRinging: true, checkUnproven: false, checkRetrying: false, checkValid: false, checkStale: false} {
		if st, err := ParseWakeCheck([]byte(js)); err != nil || st.Silent != silent {
			t.Errorf("silent %v, want %v (%v): %s", st.Silent, silent, err, js)
		}
	}
	if _, err := ParseWakeCheck([]byte(`{"schema":1,"wake":{}}`)); err == nil {
		t.Error("schema 1 must be rejected")
	}
}

func TestDecideWake(t *testing.T) {
	w := Waker{InjectVia: "/bin/cur/corex", Handle: "claude-2", Root: "/root"}
	want := w.Target()
	old := w
	old.InjectVia = "/bin/old/corex"
	other := old.Target()
	elsewhere := w
	elsewhere.Root = "/other-root"
	foreign := elsewhere.Target()
	cases := []struct {
		name string
		js   string
		tgt  WakeTarget
		has  bool
		want WakeDecision
	}{
		{"live same", checkValid, want, true, DecisionKeep},
		{"live same, matching amq image", checkValidSameImage, want, true, DecisionKeep},
		// `--no-self-upgrade` keeps a waker on the AMQ it started with; the
		// adapter is its supervisor and replaces it after an upgrade.
		{"live same, old amq image (different)", checkValidOldImage, want, true, DecisionReplace},
		{"live same, old amq image (outdated)", checkValidOutdatedImage, want, true, DecisionReplace},
		{"live same, ringing a doorbell", checkRinging, want, true, DecisionKeep},
		{"live same, its loop unproven", checkUnproven, want, true, DecisionKeep},
		{"live same, its loop retrying", checkRetrying, want, true, DecisionKeep},
		{"ringing for another target", checkRinging, other, true, DecisionReplace},
		{"live old binary", checkValid, other, true, DecisionReplace},
		{"live but for another root", checkValid, foreign, true, DecisionReplace},
		{"live no target file", checkValid, WakeTarget{}, false, DecisionReplace},
		{"stale same", checkStale, want, true, DecisionRepair},
		{"stale other", checkStale, other, true, DecisionReplace},
		{"missing", checkMissing, WakeTarget{}, false, DecisionStart},
	}
	for _, c := range cases {
		st, err := ParseWakeCheck([]byte(c.js))
		if err != nil {
			t.Fatal(err)
		}
		st.Target, st.HasTarget = c.tgt, c.has
		if got := DecideWake(st, want); got != c.want {
			t.Errorf("%s: got %s want %s", c.name, got, c.want)
		}
	}
}

// The retire identity must be the saved target verbatim, in amq's flag
// order, so a waker for another pane or binary is never matched.
func TestRetireArgsFromTarget(t *testing.T) {
	tgt := WakeTarget{InjectVia: "/a/adapter", InjectArgs: []string{"inject", "bob", "/root"}, RetryUntil: "injected"}
	got := tgt.retireArgs()
	want := []string{"--inject-via", "/a/adapter", "--inject-arg", "inject", "--inject-arg", "bob", "--inject-arg", "/root", "--retry-until", "injected"}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("arg %d: got %q want %q", i, got[i], want[i])
		}
	}
	w := Waker{InjectVia: "/a/adapter", Handle: "bob", Root: "/root"}
	if !w.Target().Equal(tgt) {
		t.Error("Target must equal the target amq saves for WakeArgs")
	}
}

// A waker is the adapter's for a handle only by its handle-only target
// (inject <handle> <root>): one naming a server and block, as wakers did
// before handles followed their leases, or another handle or root, is not,
// and RetireHandle leaves it alone.
func TestOnlyTheHandleTargetIsTheAdapters(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want bool
	}{
		{"handle target", []string{"inject", "bob", "/root"}, true},
		{"block-pinned target", []string{"inject", "unix:///s.sock", "block:a", "bob", "/root"}, false},
		{"another handle", []string{"inject", "alice", "/root"}, false},
		{"another root", []string{"inject", "bob", "/elsewhere"}, false},
		{"another verb", []string{"exec", "bob", "/root"}, false},
	}
	for _, c := range cases {
		if got := wakes(WakeTarget{InjectVia: "/a/adapter", InjectArgs: c.args, RetryUntil: "injected"}, "bob", "/root"); got != c.want {
			t.Errorf("%s: wakes = %v, want %v", c.name, got, c.want)
		}
	}
}

// amq stopped the waker in both of its successful results; in the second it
// left files behind. Any other answer is a failure.
func TestWakeRetireCountsAStoppedWakerAsRetired(t *testing.T) {
	st := WakeState{Status: "valid", HasTarget: true, Generation: "g1", Target: WakeTarget{InjectVia: "/x/corex", InjectArgs: []string{"inject", "bob", "/r"}}}
	for _, c := range []struct {
		answer string
		ok     bool
	}{
		{`{"status":"retired","reason":"live inject-via wake stopped"}`, true},
		{`{"status":"retired_with_residue","reason":"retirement succeeded; preserved residue: .wake.target, .wake.state"}`, true},
		{`{"status":"refused","reason":"the generation changed"}`, false},
		{`{"status":"unconfirmed","reason":"the process is alive"}`, false},
	} {
		bin, _ := stubAmq(t, "echo '"+c.answer+"'")
		if err := WakeRetire(shortly(t), bin, "/r", "bob", st); (err == nil) != c.ok {
			t.Errorf("%s: %v", c.answer, err)
		}
	}
}

// A lock that cannot be fenced is never retired: no generation or no saved
// target must be an error, not an unfenced destructive call.
func TestWakeRetireFailsClosedWithoutFence(t *testing.T) {
	ctx := context.Background()
	if err := WakeRetire(ctx, "/nonexistent/amq", "/r", "bob", WakeState{Status: "missing"}); err != nil {
		t.Errorf("missing lock must be a no-op: %v", err)
	}
	tgt := WakeTarget{InjectVia: "/a", InjectArgs: []string{"inject"}, RetryUntil: "injected"}
	if err := WakeRetire(ctx, "/nonexistent/amq", "/r", "bob", WakeState{Status: "valid", HasTarget: true, Target: tgt}); err == nil {
		t.Error("valid lock without generation must be refused before calling amq")
	}
	if err := WakeRetire(ctx, "/nonexistent/amq", "/r", "bob", WakeState{Status: "stale", Generation: "abc"}); err == nil {
		t.Error("lock without saved target must be refused before calling amq")
	}
}

// A waker that just started writes two files one after the other, and amq
// refuses to retire it in between: the retirement asks again, and gives up on
// a waker whose files never agree.
func TestWakeRetireAsksAgainWhileTheWakerWritesItsState(t *testing.T) {
	st := WakeState{Status: "valid", HasTarget: true, Generation: "g1", Target: WakeTarget{InjectVia: "/x/corex", InjectArgs: []string{"inject", "bob", "/r"}}}
	const refused = `echo '{"status":"refused","reason":"wake state legacy mismatch: prepared existence mismatch"}'; exit 1`
	seen := filepath.Join(t.TempDir(), "seen")
	bin, calls := stubAmq(t, "if [ ! -e '"+seen+"' ]; then : > '"+seen+"'; "+refused+"; fi\necho '{\"status\":\"retired\"}'")
	if err := WakeRetire(shortly(t), bin, "/r", "bob", st); err != nil || len(calls()) != 2 {
		t.Errorf("refused once: %v after %q", err, calls())
	}
	bin, _ = stubAmq(t, refused)
	if err := WakeRetire(shortly(t), bin, "/r", "bob", st); err == nil {
		t.Error("a waker whose files never agree counts as retired")
	}
}

// A check that fails while a waker saves its target anew, with the same
// content too, is made again; one that fails beside a target left alone is
// the answer at once, and so is the last of checks that all fail. The failure
// told is amq's, also when the target cannot be read afterwards.
func TestWakeCheckLooksAgainWhenItFailedBesideANewTarget(t *testing.T) {
	const crash = "echo 'panic: runtime error' >&2; exit 2"
	for name, c := range map[string]struct {
		body  string // TARGET is the target file, SEEN a file that is not there yet
		fails bool
		calls int
	}{
		"replaced once":   {"if [ ! -e SEEN ]; then : > SEEN; cp TARGET TARGET.new; mv TARGET.new TARGET; " + crash + "; fi\necho '" + checkMissing + "'", false, 2},
		"removed":         {"if [ ! -e SEEN ]; then : > SEEN; rm TARGET; " + crash + "; fi\necho '" + checkMissing + "'", false, 2},
		"left alone":      {crash, true, 1},
		"replaced always": {"cp TARGET TARGET.new; mv TARGET.new TARGET; " + crash, true, wakeCheckTries},
		"unreadable":      {"rm TARGET; mkdir TARGET; " + crash, true, 1},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			target := wakeTargetPath(root, "bob")
			if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(target, []byte(`{"inject_via":"/x/corex"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			body := strings.NewReplacer("TARGET", "'"+target+"'", "SEEN", "'"+filepath.Join(root, "seen")+"'").Replace(c.body)
			bin, calls := stubAmq(t, body)
			_, err := WakeCheck(shortly(t), bin, root, "bob")
			if (err != nil) != c.fails || len(calls()) != c.calls {
				t.Errorf("%v after %d checks, want failure %v after %d", err, len(calls()), c.fails, c.calls)
			}
			if err != nil && !strings.Contains(err.Error(), "panic") {
				t.Errorf("amq's own failure is lost: %v", err)
			}
		})
	}
}

func TestAmqEnvStripsSessionPins(t *testing.T) {
	for _, k := range []string{"AM_ROOT", "AM_ME", "AM_SESSION", "AM_BASE_ROOT", "AM_ROOT_ID", "AM_BASE_ROOT_ID"} {
		t.Setenv(k, "pin-"+k)
	}
	t.Setenv("AM_UNRELATED_KEEP", "keep-me")

	env := amqEnv()
	seenKeep := false
	for _, kv := range env {
		key, val, _ := strings.Cut(kv, "=")
		switch key {
		case "AM_ROOT", "AM_ME", "AM_SESSION", "AM_BASE_ROOT", "AM_ROOT_ID", "AM_BASE_ROOT_ID":
			t.Errorf("amqEnv leaked %s=%q", key, val)
		case "AM_UNRELATED_KEEP":
			if val == "keep-me" {
				seenKeep = true
			}
		}
	}
	if !seenKeep {
		t.Error("amqEnv dropped unrelated environment variable AM_UNRELATED_KEEP")
	}
}

// Inherited session-pin env vars from an agent's shell (amq 0.202.0 exits 5 or
// refuses cross-root sends on them) must never break the adapter's explicit
// --root calls against real amq.
func TestAmqEnvAllowsRealCommandsUnderConflictingPins(t *testing.T) {
	bin, err := ResolveBin()
	if err != nil {
		if os.Getenv("COREX_REAL") == "1" {
			t.Fatalf("COREX_REAL=1 but %v", err)
		}
		t.Skipf("amq not installed: %v", err)
	}
	t.Setenv("AM_ROOT", filepath.Join(t.TempDir(), "other-root"))
	t.Setenv("AM_ME", "stranger")
	t.Setenv("AM_SESSION", "foreign-session")
	t.Setenv("AM_BASE_ROOT", filepath.Join(t.TempDir(), "other-base"))
	t.Setenv("AM_ROOT_ID", "v1:darwin:0:deadbeef")
	t.Setenv("AM_BASE_ROOT_ID", "v1:darwin:0:cafebabe")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	root := filepath.Join(t.TempDir(), "root")
	q := CLI{Bin: bin}
	for _, h := range []string{"alice", "bob"} {
		if err := q.EnsureMailbox(ctx, root, h); err != nil {
			t.Fatalf("EnsureMailbox(%s) under conflicting pins: %v", h, err)
		}
	}
	sent, _, err := q.Post(ctx, root, "send", "--me", "alice", "--to", "bob", "--subject", "pin-test", "--body", "ok")
	if err != nil || sent.ID == "" {
		t.Fatalf("Post under conflicting pins: %+v %v", sent, err)
	}
	st, err := WakeCheck(ctx, bin, root, "bob")
	if err != nil || st.Status != "missing" {
		t.Fatalf("WakeCheck under conflicting pins: %+v %v", st, err)
	}
	if r, err := q.RemoveMailbox(ctx, root, "alice"); err != nil || !r.Removed {
		t.Fatalf("RemoveMailbox under conflicting pins: %+v %v", r, err)
	}
}
