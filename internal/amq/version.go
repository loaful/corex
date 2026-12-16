package amq

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
)

// MinVersion is the oldest amq the adapter runs on: the first with
// `amq init --add` (ErrAmqTooOld).
const MinVersion = "0.172.0"

// Version runs `amq --version`, which reads and writes no queue, and
// reports the version it prints. An amq older than MinVersion is
// ErrAmqTooOld; output that names no version is an error of its own, so a
// caller can tell an old amq from one it could not judge.
func Version(ctx context.Context, amqBin string) (string, error) {
	cmd := exec.CommandContext(ctx, amqBin, "--no-update-check", "--version")
	cmd.Env = amqEnv()
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(errb.String()); msg != "" {
			return "", fmt.Errorf("amq --version: %w: %s", err, firstLine(msg))
		}
		return "", fmt.Errorf("amq --version: %w", err)
	}
	return checkVersion(strings.TrimSpace(out.String()))
}

// checkVersion judges amq's --version output against MinVersion.
func checkVersion(printed string) (string, error) {
	got, ok := parseVersion(printed)
	if !ok {
		return "", fmt.Errorf("amq --version printed no version: %q", firstLine(printed))
	}
	min, _ := parseVersion(MinVersion)
	v := fmt.Sprintf("%d.%d.%d", got[0], got[1], got[2])
	for i := range got {
		if got[i] != min[i] {
			if got[i] < min[i] {
				return v, fmt.Errorf("%w (found amq %s)", ErrAmqTooOld, v)
			}
			break
		}
	}
	return v, nil
}

// parseVersion reads the first word of s as MAJOR.MINOR.PATCH, with an
// optional leading v and any -pre or +build suffix ignored.
func parseVersion(s string) ([3]int, bool) {
	var v [3]int
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return v, false
	}
	word := strings.TrimPrefix(fields[0], "v")
	if i := strings.IndexAny(word, "-+"); i >= 0 {
		word = word[:i]
	}
	parts := strings.Split(word, ".")
	if len(parts) != 3 {
		return v, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return v, false
		}
		v[i] = n
	}
	return v, true
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return strings.TrimSpace(line)
}
