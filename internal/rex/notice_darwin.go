package rex

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// terminalNoticesOff reports whether the user turned off Rex's setting that
// lets programs send notices. Rex's API does not tell it; the app keeps it in
// its preferences once it was changed, and it is on until then.
func terminalNoticesOff(ctx context.Context) bool {
	out, err := exec.CommandContext(ctx, "defaults", "read", "com.superlogical.rex", "Workspace.allowsTerminalNotifications").Output()
	return err == nil && strings.TrimSpace(string(out)) == "0"
}

// writeToTerminalOf writes seq to the terminal of process pid, once the
// programs there are not drawing (writeWhenQuiet).
func writeToTerminalOf(ctx context.Context, pid int, seq []byte) error {
	k, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return fmt.Errorf("process %d: %w", pid, err)
	}
	dev := k.Eproc.Tdev
	name := fmt.Sprintf("/dev/ttys%03d", unix.Minor(uint64(uint32(dev))))
	// Without waiting, and never as this process's own controlling terminal.
	fd, err := unix.Open(name, unix.O_WRONLY|unix.O_NOCTTY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("the terminal of process %d: %w", pid, err)
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}
	if st.Rdev != dev || int(st.Uid) != os.Getuid() {
		return fmt.Errorf("%s is not the user's terminal of process %d", name, pid)
	}
	return writeWhenQuiet(ctx, fd, seq)
}

// quietFor is how long a terminal is quiet before a notice is written to it,
// and quietLooks how often it was looked at meanwhile.
//
// What a program draws reaches the terminal in several writes, or in one that
// waits for room in the terminal's queue, and bytes of another writer may land
// within a sequence or a character of it, which then shows as text. A program
// that finished a frame is quiet until the next one, at least 50 ms for an
// agent that draws all the time, most of the time. A write that waits for room
// leaves the queue empty only until its program runs again, which on a machine
// under load took 20 ms and never 50.
const (
	quietFor   = 50 * time.Millisecond
	quietLooks = 10
)

// writeWhenQuiet writes seq, at most noticeMax bytes, to the terminal fd, open
// for writing without waiting, when nothing was written to it for quietFor and
// nothing of what was is still queued, and returns nil once Rex read it (sent).
// Its error says that Rex got nothing.
func writeWhenQuiet(ctx context.Context, fd int, seq []byte) error {
	// A terminal may stop a background process of its own that writes to it.
	if tio, err := unix.IoctlGetTermios(fd, unix.TIOCGETA); err != nil {
		return err
	} else if tio.Lflag&unix.TOSTOP != 0 {
		return errors.New("its terminal stops programs in the background that write to it")
	}
	var since time.Time
	var last unix.Timespec
	looks := 0
	for ; ; time.Sleep(quietFor / (2 * quietLooks)) {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("the program there did not stop drawing: %w", err)
		}
		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); err != nil {
			return err
		}
		queued, err := unix.IoctlGetInt(fd, unix.TIOCOUTQ)
		if err != nil {
			return err
		}
		if queued != 0 || st.Mtim != last || looks == 0 {
			since, last, looks = time.Now(), st.Mtim, 1
			continue
		}
		if looks++; looks < quietLooks || time.Since(since) < quietFor {
			continue
		}
		n, err := unix.Write(fd, seq)
		if n <= 0 {
			if err == nil || errors.Is(err, unix.EINTR) || errors.Is(err, unix.EAGAIN) {
				looks = 0
				continue
			}
			return err
		}
		return sent(fd, seq, n)
	}
}

// sent waits until Rex read seq, of which the terminal fd took n bytes. Of a
// seq it took a part of the rest follows, since the program's next bytes would
// be read as the end of it. What Rex left unread for CancelGrace, as in a
// terminal that was stopped, is taken back while it is all that is queued there:
// it might be thrown away, and nobody would know. With a program's own bytes
// behind it, it stays, to be shown when Rex reads on.
func sent(fd int, seq []byte, n int) error {
	for end := time.Now().Add(CancelGrace); ; time.Sleep(time.Millisecond) {
		if n < len(seq) {
			if more, err := unix.Write(fd, seq[n:]); err == nil {
				n += more
			}
		}
		queued, err := unix.IoctlGetInt(fd, unix.TIOCOUTQ)
		switch {
		case err != nil || n == len(seq) && queued == 0:
			return nil // read, or gone with its terminal
		case time.Now().Before(end):
		case queued == n && unix.IoctlSetPointerInt(fd, unix.TIOCFLUSH, 2 /* FWRITE */) == nil:
			return errors.New("Rex does not read its terminal")
		default:
			return nil
		}
	}
}
