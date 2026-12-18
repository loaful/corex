package amq

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// A handle that will never be resumed (its Epic closed, or it was retired as
// finished) loses its mailbox: the adapter removes it with `amq cleanup
// --mailbox`, and amq stays the single owner of its queue layout and of
// meta/config.json. The handle's roster entry stays: `amq init --add` checks
// only the handles it is asked for, so a longer roster costs a new mailbox
// nothing, and the roster is bounded by the peak number of agents that ran at
// once because core.NameHandle reuses the lowest free name. A send to such a
// handle is refused before amq runs (core.CanExchange), since it has no
// identity.

// MailboxRemoval is what `amq cleanup --mailbox` did with one handle's
// mailbox. Refusal is amq's reason when it kept a mailbox that holds mail
// (unread, dead letters, extension data) or that a live wake holds.
type MailboxRemoval struct {
	Removed bool   `json:"removed"`
	Absent  bool   `json:"absent"`
	Refusal string `json:"refusal"`
}

// Gone reports whether the handle has no mailbox now.
func (r MailboxRemoval) Gone() bool { return r.Removed || r.Absent }

// RemoveMailbox removes handle's mailbox under root with amq's own checks: a
// mailbox holding mail, or held by a live wake, is kept and its Refusal
// says why. Removing an absent mailbox is not an error.
func RemoveMailbox(ctx context.Context, amqBin, root, handle string) (MailboxRemoval, error) {
	cmd := exec.CommandContext(ctx, amqBin, "--no-update-check", "cleanup", "--mailbox", handle, "--root", root, "--yes", "--json")
	cmd.Env = amqEnv()
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	runErr := cmd.Run()
	var r MailboxRemoval
	if err := json.Unmarshal(out.Bytes(), &r); err != nil {
		if runErr != nil {
			return r, fmt.Errorf("amq cleanup --mailbox %s: %w: %s", handle, runErr, strings.TrimSpace(errOut.String()))
		}
		return r, fmt.Errorf("amq cleanup --mailbox %s: decode %q: %w", handle, out.String(), err)
	}
	var exit *exec.ExitError
	switch {
	case runErr == nil:
	case errors.As(runErr, &exit) && exit.ExitCode() == 6 && r.Refusal != "":
		// Action required: amq kept the mailbox and says why.
	default:
		return r, fmt.Errorf("amq cleanup --mailbox %s: %w: %s", handle, runErr, strings.TrimSpace(errOut.String()))
	}
	return r, nil
}

// HistoryCleanup is what `amq cleanup --history-older-than` /
// `--history-max-size` removed from read/sent history under a root.
type HistoryCleanup struct {
	Removed      int   `json:"removed"`
	HistoryBytes int64 `json:"history_bytes,omitempty"`
	// Count and Candidates are a dry run's: how many files, and which, a
	// cleanup would remove.
	Count      int      `json:"count,omitempty"`
	Candidates []string `json:"candidates,omitempty"`
}

// CleanupHistory bounds read/sent history across every mailbox under root via
// `amq cleanup`, preserving unread mail, dead letters, extension data, open
// obligations, and armed follow-ups. At least one positive bound (olderThan or
// maxSize) must be given. A dry run (amq cleanup --dry-run) removes nothing
// and names the candidates.
func CleanupHistory(ctx context.Context, amqBin, root string, olderThan time.Duration, maxSize string, dryRun bool) (HistoryCleanup, error) {
	if err := validateHistoryBounds(olderThan, maxSize); err != nil {
		return HistoryCleanup{}, err
	}
	// amq 0.280.0 exits 1 on a missing delivery root; treat an absent root as a
	// clean no-op so callers (e.g. `corex agent collect` before first adoption)
	// preserve the uninitialized-root contract while broken symlinks or non-dir
	// roots still surface through amq.
	if _, err := os.Lstat(root); errors.Is(err, os.ErrNotExist) {
		return HistoryCleanup{}, nil
	}
	args := []string{"--no-update-check", "cleanup", "--root", root}
	if olderThan > 0 {
		args = append(args, "--history-older-than", olderThan.String())
	}
	if s := strings.TrimSpace(maxSize); s != "" {
		args = append(args, "--history-max-size", s)
	}
	if dryRun {
		args = append(args, "--dry-run", "--json")
	} else {
		args = append(args, "--yes", "--json")
	}
	cmd := exec.CommandContext(ctx, amqBin, args...)
	cmd.Env = amqEnv()
	cmd.WaitDelay = 2 * time.Second
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		return HistoryCleanup{}, fmt.Errorf("amq cleanup history: %w: %s", err, strings.TrimSpace(errOut.String()))
	}
	var res HistoryCleanup
	if err := json.Unmarshal(out.Bytes(), &res); err != nil {
		return HistoryCleanup{}, fmt.Errorf("amq cleanup history: decode %q: %w", out.String(), err)
	}
	return res, nil
}

func validateHistoryBounds(olderThan time.Duration, maxSize string) error {
	if olderThan < 0 {
		return fmt.Errorf("history older-than must be positive: %s", olderThan)
	}
	s := strings.TrimSpace(maxSize)
	if olderThan == 0 && s == "" {
		return errors.New("history cleanup requires older-than or max-size")
	}
	if s != "" {
		if _, err := parseHistorySize(s); err != nil {
			return err
		}
	}
	return nil
}

// parseHistorySize parses positive byte bounds accepted by amq cleanup
// (--history-max-size): B, KB, MB, GB (case-insensitive).
func parseHistorySize(raw string) (int64, error) {
	s := strings.ToUpper(strings.TrimSpace(raw))
	var mult int64
	var num string
	switch {
	case strings.HasSuffix(s, "GB"):
		mult, num = 1024*1024*1024, strings.TrimSuffix(s, "GB")
	case strings.HasSuffix(s, "MB"):
		mult, num = 1024*1024, strings.TrimSuffix(s, "MB")
	case strings.HasSuffix(s, "KB"):
		mult, num = 1024, strings.TrimSuffix(s, "KB")
	case strings.HasSuffix(s, "B"):
		mult, num = 1, strings.TrimSuffix(s, "B")
	default:
		return 0, fmt.Errorf("history max-size %q is not a positive size (B, KB, MB, or GB)", raw)
	}
	n, err := strconv.ParseInt(num, 10, 64)
	if err != nil || n <= 0 || n > (1<<62)/mult {
		return 0, fmt.Errorf("history max-size %q is not a positive size (B, KB, MB, or GB)", raw)
	}
	return n * mult, nil
}
