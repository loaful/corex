// Package amq drives the amq CLI: waker lifecycle, mailbox registration, and
// inbox inspection. The waker lifecycle is ported from est7/herdr-amq-adapter.
package amq

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// amq owns the waker lifecycle: `amq wake check` proves whether the lock
// holder is live, stale, or missing and names its generation; `amq wake
// retire --if-generation` stops exactly the waker whose saved injector
// identity we name; `amq wake repair` restarts a stale waker from its saved
// target. The adapter never inspects pids or signals processes itself.

// WakeTarget is the injector identity amq saves for a handle
// (agents/<handle>/.wake.target). Two wakers are the same waker when their
// targets are equal.
type WakeTarget struct {
	InjectVia  string   `json:"inject_via"`
	InjectArgs []string `json:"inject_args"`
	RetryUntil string   `json:"retry_until"`
}

// Waker names one handle's waker. It names no server or block: the injector
// finds where the handle runs from its lease when a doorbell fires, so a
// lease that moves keeps the same waker (same pid and generation).
type Waker struct {
	InjectVia string // what amq runs per notification (the adapter's wrapper)
	Handle    string
	Root      string
}

// Target is the injector identity amq saves for this waker; it is the same
// argv WakeArgs passes to `amq wake`.
func (w Waker) Target() WakeTarget {
	return WakeTarget{
		InjectVia:  w.InjectVia,
		InjectArgs: []string{"inject", w.Handle, w.Root},
		RetryUntil: "injected",
	}
}

// Equal compares injector identities by path identity: amq may save a
// resolved path (/private/var for /var on macOS) for what we passed
// unresolved. The raw form is kept for retire, which amq matches verbatim.
func (t WakeTarget) Equal(o WakeTarget) bool {
	t, o = t.canonical(), o.canonical()
	if t.InjectVia != o.InjectVia || t.RetryUntil != o.RetryUntil || len(t.InjectArgs) != len(o.InjectArgs) {
		return false
	}
	for i := range t.InjectArgs {
		if t.InjectArgs[i] != o.InjectArgs[i] {
			return false
		}
	}
	return true
}

// canonical resolves symlinks in path-shaped fields.
func (t WakeTarget) canonical() WakeTarget {
	out := WakeTarget{InjectVia: canonPath(t.InjectVia), RetryUntil: t.RetryUntil, InjectArgs: make([]string, len(t.InjectArgs))}
	for i, a := range t.InjectArgs {
		out.InjectArgs[i] = canonPath(a)
	}
	return out
}

func canonPath(p string) string {
	if !filepath.IsAbs(p) {
		return p
	}
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

// retireArgs is the exact identity `amq wake retire` demands.
func (t WakeTarget) retireArgs() []string {
	args := []string{"--inject-via", t.InjectVia}
	for _, a := range t.InjectArgs {
		args = append(args, "--inject-arg", a)
	}
	return append(args, "--retry-until", t.RetryUntil)
}

// WakeState is one observation of a handle's waker.
type WakeState struct {
	Status       string // valid | stale | missing | other amq statuses
	Live         bool
	PID          int
	Generation   string
	TargetDigest string
	Target       WakeTarget
	HasTarget    bool
	// ImageOutdated: the waker runs an older AMQ binary than the one now
	// installed (`image.status` = "outdated" or "different").
	ImageOutdated bool
}

// ParseWakeCheck decodes `amq wake check --json --json-schema 2`.
func ParseWakeCheck(js []byte) (WakeState, error) {
	var doc struct {
		Schema int `json:"schema"`
		Wake   struct {
			Status       string  `json:"status"`
			Live         bool    `json:"live"`
			PID          *int    `json:"pid"`
			Generation   *string `json:"generation"`
			TargetDigest *string `json:"target_digest"`
		} `json:"wake"`
		Image struct {
			Status string `json:"status"`
		} `json:"image"`
	}
	if err := json.Unmarshal(js, &doc); err != nil {
		return WakeState{}, fmt.Errorf("decode wake check: %w", err)
	}
	if doc.Schema != 2 {
		return WakeState{}, fmt.Errorf("wake check schema %d, want 2", doc.Schema)
	}
	st := WakeState{
		Status:        doc.Wake.Status,
		Live:          doc.Wake.Live,
		ImageOutdated: doc.Image.Status == "outdated" || doc.Image.Status == "different",
	}
	if doc.Wake.PID != nil {
		st.PID = *doc.Wake.PID
	}
	if doc.Wake.Generation != nil {
		st.Generation = *doc.Wake.Generation
	}
	if doc.Wake.TargetDigest != nil {
		st.TargetDigest = *doc.Wake.TargetDigest
	}
	return st, nil
}

// ReadWakeTarget loads the saved target; ok is false when none is saved.
func ReadWakeTarget(root, handle string) (WakeTarget, bool, error) {
	b, err := os.ReadFile(filepath.Join(root, "agents", handle, ".wake.target"))
	if errors.Is(err, os.ErrNotExist) {
		return WakeTarget{}, false, nil
	}
	if err != nil {
		return WakeTarget{}, false, err
	}
	var t WakeTarget
	if err := json.Unmarshal(b, &t); err != nil {
		return WakeTarget{}, false, fmt.Errorf("decode wake target: %w", err)
	}
	return t, true, nil
}

// WakeCheck observes the handle's waker without mutating anything. The
// generation and the saved target come from two reads, so the target read
// is fenced by a check on either side: a replacement always publishes a
// new generation and target digest, and a snapshot whose two checks
// disagree is discarded and retried.
func WakeCheck(ctx context.Context, amqBin, root, handle string) (WakeState, error) {
	var last error
	for attempt := 0; attempt < 4; attempt++ {
		before, err := wakeCheckOnce(ctx, amqBin, root, handle)
		if err != nil {
			return WakeState{}, err
		}
		target, hasTarget, err := ReadWakeTarget(root, handle)
		if err != nil {
			return WakeState{}, err
		}
		after, err := wakeCheckOnce(ctx, amqBin, root, handle)
		if err != nil {
			return WakeState{}, err
		}
		if before.Generation == after.Generation && before.TargetDigest == after.TargetDigest && before.Status == after.Status {
			before.Target, before.HasTarget = target, hasTarget
			return before, nil
		}
		last = fmt.Errorf("wake state for %s changed during observation (%s/%s -> %s/%s)", handle, before.Status, before.Generation, after.Status, after.Generation)
		select {
		case <-ctx.Done():
			return WakeState{}, last
		case <-time.After(100 * time.Millisecond):
		}
	}
	return WakeState{}, last
}

func wakeCheckOnce(ctx context.Context, amqBin, root, handle string) (WakeState, error) {
	out, err := runAmq(ctx, amqBin, "wake", "check", "--root", root, "--me", handle, "--json", "--json-schema", "2")
	if err != nil {
		return WakeState{}, err
	}
	return ParseWakeCheck(out)
}

// WakeDecision is what ensure must do for a handle given its observed waker
// and the target the adapter wants.
type WakeDecision int

const (
	// DecisionKeep: a live waker with exactly the wanted target.
	DecisionKeep WakeDecision = iota
	// DecisionStart: no lock at all; start fresh.
	DecisionStart
	// DecisionRepair: proven-stale lock whose saved target is the wanted one;
	// amq restarts it from that target.
	DecisionRepair
	// DecisionReplace: a waker (live or stale) with a different target, a live
	// one still running an AMQ binary older than the installed one (it runs
	// with --no-self-upgrade, so the adapter is its supervisor), or any other
	// lock state; retire it by its exact saved identity, then start.
	DecisionReplace
)

func (d WakeDecision) String() string {
	switch d {
	case DecisionKeep:
		return "keep"
	case DecisionStart:
		return "start"
	case DecisionRepair:
		return "repair"
	default:
		return "replace"
	}
}

func DecideWake(st WakeState, want WakeTarget) WakeDecision {
	same := st.HasTarget && st.Target.Equal(want)
	switch {
	case st.Status == "missing":
		return DecisionStart
	case st.Status == "valid" && st.Live && same && !st.ImageOutdated:
		return DecisionKeep
	case st.Status == "stale" && same:
		return DecisionRepair
	default:
		return DecisionReplace
	}
}

// WakeRetire stops the waker whose saved target and generation are exactly
// the observed ones. amq refuses when either changed since the observation,
// so a replacement published in between is never retired by mistake. A
// missing lock is not an error: there is nothing to retire. A lock without
// a generation cannot be fenced and is never retired by this plugin.
func WakeRetire(ctx context.Context, amqBin, root, handle string, st WakeState) error {
	if st.Status == "missing" {
		return nil
	}
	if !st.HasTarget {
		return fmt.Errorf("wake lock for %s has no saved target; refusing an unidentified retire", handle)
	}
	if st.Generation == "" {
		return fmt.Errorf("wake lock for %s has no generation; refusing an unfenced retire", handle)
	}
	args := append([]string{"wake", "retire", "--root", root, "--me", handle, "--json"}, st.Target.retireArgs()...)
	args = append(args, "--if-generation", st.Generation)
	out, err := runAmq(ctx, amqBin, args...)
	status, reason := parseStatusReason(out)
	if status == "retired" {
		return nil
	}
	if strings.Contains(reason, "no wake lock present") {
		return nil
	}
	if err != nil {
		return fmt.Errorf("amq wake retire %s: %w", handle, err)
	}
	return fmt.Errorf("amq wake retire %s: %s: %s", handle, status, reason)
}

// WakeRepair restarts a proven-stale waker from its saved target.
func WakeRepair(ctx context.Context, amqBin, root, handle string) error {
	out, err := runAmq(ctx, amqBin, "wake", "repair", "--root", root, "--me", handle, "--json")
	status, reason := parseStatusReason(out)
	if status == "repaired" {
		return nil
	}
	if err != nil {
		return fmt.Errorf("amq wake repair %s: %w", handle, err)
	}
	return fmt.Errorf("amq wake repair %s: %s: %s", handle, status, reason)
}

// AwaitLive polls until amq reports a live waker with the wanted target, so
// a record is only written for a waker that actually holds the lock (a
// spawn that lost a lock race exits and must not be recorded).
func AwaitLive(ctx context.Context, amqBin, root, handle string, want WakeTarget) (WakeState, error) {
	var last WakeState
	for {
		st, err := WakeCheck(ctx, amqBin, root, handle)
		if err != nil {
			return WakeState{}, err
		}
		if DecideWake(st, want) == DecisionKeep {
			return st, nil
		}
		last = st
		select {
		case <-ctx.Done():
			return WakeState{}, fmt.Errorf("waker for %s not live: status=%s live=%v", handle, last.Status, last.Live)
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func runAmq(ctx context.Context, amqBin string, args ...string) ([]byte, error) {
	return runAmqIn(ctx, amqBin, nil, args...)
}

// runAmqIn is runAmq with stdin (nil for none).
func runAmqIn(ctx context.Context, amqBin string, stdin io.Reader, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, amqBin, append([]string{"--no-update-check"}, args...)...)
	cmd.Env = amqEnv()
	cmd.Stdin = stdin
	// A cancelled call waits at most this long for amq's output to close.
	cmd.WaitDelay = 2 * time.Second
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	if err != nil {
		if ee, ok := errors.AsType[*exec.ExitError](err); ok {
			// amq reports refusals as JSON on stdout with a non-zero exit;
			// callers classify by the decoded status.
			return out.Bytes(), fmt.Errorf("rc=%d: %s", ee.ExitCode(), strings.TrimSpace(errb.String()))
		}
		return nil, fmt.Errorf("amq %s: %w", strings.Join(args, " "), err)
	}
	return out.Bytes(), nil
}

// amqEnv is the environment amq runs in: this process's, without the
// identity or session-pin variables an agent loaded with `corex
// agent env --sh` or `amq env` (AM_ROOT, AM_ME, AM_SESSION, AM_BASE_ROOT,
// AM_ROOT_ID, AM_BASE_ROOT_ID). Every adapter call names its root and agent
// explicitly on the command line, and amq refuses or exits 5 (context
// mismatch) when inherited pins conflict with --root.
func amqEnv() []string {
	var out []string
	for _, kv := range os.Environ() {
		if isAmqPinEnv(kv) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func isAmqPinEnv(kv string) bool {
	for _, prefix := range [...]string{
		"AM_ROOT=",
		"AM_ME=",
		"AM_SESSION=",
		"AM_BASE_ROOT=",
		"AM_ROOT_ID=",
		"AM_BASE_ROOT_ID=",
	} {
		if strings.HasPrefix(kv, prefix) {
			return true
		}
	}
	return false
}

func parseStatusReason(out []byte) (status, reason string) {
	var doc struct {
		Status string `json:"status"`
		Reason string `json:"reason"`
	}
	_ = json.Unmarshal(out, &doc)
	return doc.Status, doc.Reason
}

// A waker can hold the first doorbell for routine mail (amq wake --hold-normal,
// --hold-low): the deadline of a waiting message is its inbox file's mtime
// plus its priority's hold, urgent mail is never held, and a cohort rings at
// its earliest deadline. The settings live in the agent's .wake.settings,
// where the adapter's hooks read them too, so every route to the agent
// batches alike.

// ConfigureHolds sets handle's doorbell holds through amq (amq wake config),
// which validates them and tells a running waker; zero holds unset them.
func ConfigureHolds(ctx context.Context, amqBin, root, handle string, normal, low time.Duration) error {
	args := []string{"wake", "config", "--root", root, "--me", handle}
	if normal > 0 || low > 0 {
		args = append(args, "--hold-normal", normal.String(), "--hold-low", low.String())
	} else {
		args = append(args, "--unset", "hold_normal", "--unset", "hold_low")
	}
	if _, err := runAmq(ctx, amqBin, args...); err != nil {
		return fmt.Errorf("amq wake config for %s: %w", handle, err)
	}
	return nil
}

// ReadHolds reads handle's doorbell holds from its .wake.settings; both are
// zero when it sets none.
func ReadHolds(root, handle string) (normal, low time.Duration, err error) {
	b, err := os.ReadFile(filepath.Join(root, "agents", handle, ".wake.settings"))
	if errors.Is(err, os.ErrNotExist) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, err
	}
	var doc struct {
		Schema   int `json:"schema"`
		Settings struct {
			HoldNormal string `json:"hold_normal"`
			HoldLow    string `json:"hold_low"`
		} `json:"settings"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return 0, 0, fmt.Errorf("decode the wake settings of %s: %w", handle, err)
	}
	if doc.Schema != 1 {
		return 0, 0, fmt.Errorf("wake settings of %s: schema %d, want 1", handle, doc.Schema)
	}
	parse := func(s string) (time.Duration, error) {
		if s == "" {
			return 0, nil
		}
		return time.ParseDuration(s)
	}
	if normal, err = parse(doc.Settings.HoldNormal); err != nil {
		return 0, 0, err
	}
	if low, err = parse(doc.Settings.HoldLow); err != nil {
		return 0, 0, err
	}
	return normal, low, nil
}
