package amq

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// MinVersion is the minimum amq version corex requires (amq init --add,
// amq send --labels, amq wake check --json-schema 2, retire --if-generation).
const MinVersion = "0.172.0"

var (
	minSemver = [3]int{0, 172, 0}
	semverRe  = regexp.MustCompile(`\bv?(\d+)\.(\d+)\.(\d+)\b`)
)

// CheckVersion probes amqBin in read-only mode to verify it meets MinVersion
// (>= 0.172.0) without creating or modifying any queue state. It returns the
// detected version string (when parseable) and ErrAmqTooOld if the binary is
// confirmed older than MinVersion or lacks `amq init --add`. Failed probes
// return a non-ErrAmqTooOld error so callers can distinguish a confirmed old
// binary from an indeterminate probe.
func CheckVersion(ctx context.Context, amqBin string) (string, error) {
	stdout, stderr, err := runProbe(ctx, amqBin, "--no-update-check", "--version")
	if err == nil {
		if ver, ok := parseSemver(stdout); ok {
			verStr := fmt.Sprintf("%d.%d.%d", ver[0], ver[1], ver[2])
			if semverLess(ver, minSemver) {
				return verStr, fmt.Errorf("%w: found amq %s", ErrAmqTooOld, verStr)
			}
			return verStr, nil
		}
	}
	// Fallback for dev/unversioned builds: check whether `amq init --help`
	// advertises `--add`, trusting output only on a clean exit.
	helpStdout, helpStderr, helpErr := runProbe(ctx, amqBin, "--no-update-check", "init", "--help")
	if helpErr == nil {
		helpOut := helpStdout
		if helpOut == "" {
			helpOut = helpStderr
		}
		if strings.Contains(helpOut, "--add") {
			return "", nil
		}
		if helpOut != "" {
			return "", ErrAmqTooOld
		}
		return "", fmt.Errorf("probe amq version: empty output from `amq init --help`")
	}
	if err != nil {
		return "", formatProbeError(err, stderr)
	}
	return "", formatProbeError(helpErr, helpStderr)
}

func runProbe(ctx context.Context, amqBin string, args ...string) (stdout, stderr string, err error) {
	cmd := exec.CommandContext(ctx, amqBin, args...)
	cmd.WaitDelay = 500 * time.Millisecond
	cmd.Env = amqEnv()
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err = cmd.Run()
	return strings.TrimSpace(outBuf.String()), strings.TrimSpace(errBuf.String()), err
}

func formatProbeError(err error, stderr string) error {
	if stderr == "" {
		return fmt.Errorf("probe amq version: %w", err)
	}
	if i := strings.IndexByte(stderr, '\n'); i >= 0 {
		stderr = strings.TrimSpace(stderr[:i])
	}
	return fmt.Errorf("probe amq version: %w (%s)", err, stderr)
}

func parseSemver(s string) ([3]int, bool) {
	m := semverRe.FindStringSubmatch(s)
	if m == nil {
		return [3]int{}, false
	}
	maj, err1 := strconv.Atoi(m[1])
	min, err2 := strconv.Atoi(m[2])
	pat, err3 := strconv.Atoi(m[3])
	if err1 != nil || err2 != nil || err3 != nil {
		return [3]int{}, false
	}
	return [3]int{maj, min, pat}, true
}

func semverLess(a, b [3]int) bool {
	for i := 0; i < 3; i++ {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return false
}
