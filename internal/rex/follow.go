package rex

import (
	"bufio"
	"bytes"
	"context"
	_ "embed"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
)

//go:embed follow.lua
var followScript string

// followBeat is how often the follower writes when nothing is reported, in
// seconds, and so how long it outlives a caller that was killed.
const followBeat = 5

// StatusReport is one program status as its block reported it.
type StatusReport struct {
	Block string
	State string
	At    time.Time
}

// FollowStatus calls reported with each program status that a block of session
// reports from now on, one after the other and in their order, until ctx ends
// (nil) or the follower does: with the session, with the server, or with an
// error. It tells that a status changed; what it is now, a read of the block
// says.
func (c Client) FollowStatus(ctx context.Context, session string, reported func(StatusReport)) error {
	running, stop := context.WithCancel(ctx)
	defer stop()
	args := []string{"--autostart=false"}
	if c.Server != "" {
		args = append(args, "-S", c.Server)
	}
	cmd := exec.CommandContext(running, c.Bin, append(args, "do", "-s", session, "-", "--args", fmt.Sprintf(`{"beat":%d}`, followBeat))...)
	cmd.WaitDelay = CancelGrace
	cmd.Env = withoutEnv(os.Environ(), "REX_SESSION", "REX_WINDOW", "REX_BLOCK", "REX_CLIENT")
	cmd.Stdin = strings.NewReader(followScript)
	var errb bytes.Buffer
	cmd.Stderr = &errb
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("follow the statuses of %s: %w", session, err)
	}
	unread := readReports(out, reported)
	if unread != nil {
		stop()
	}
	err = cmd.Wait()
	switch {
	case ctx.Err() != nil:
		return nil
	case unread != nil:
		return fmt.Errorf("follow the statuses of %s: %w", session, unread)
	case err != nil:
		return fmt.Errorf("follow the statuses of %s: %w: %s", session, err, strings.TrimSpace(errb.String()))
	}
	return nil
}

// readReports reads the follower's lines until it closes its output.
func readReports(out io.Reader, reported func(StatusReport)) error {
	lines := bufio.NewScanner(out)
	for lines.Scan() {
		if lines.Text() == "" {
			continue
		}
		f := strings.Fields(lines.Text())
		if len(f) != 3 {
			return fmt.Errorf("a line that is no report: %q", lines.Text())
		}
		at, err := time.Parse(time.RFC3339Nano, f[2])
		if err != nil {
			return fmt.Errorf("a line that is no report: %w", err)
		}
		reported(StatusReport{Block: f[0], State: f[1], At: at})
	}
	return lines.Err()
}
