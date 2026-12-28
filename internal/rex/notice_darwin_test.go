package rex

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// terminal is a pty of the test's own: tty is its terminal, and what programs
// write there arrives in read, at the pace pause sets.
type terminal struct {
	master, tty *os.File
	mu          sync.Mutex
	read        bytes.Buffer
}

func newTerminal(t *testing.T, pause time.Duration) *terminal {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, request := range []uint{unix.TIOCPTYGRANT, unix.TIOCPTYUNLK} {
		if err := unix.IoctlSetInt(int(master.Fd()), request, 0); err != nil {
			t.Fatal(err)
		}
	}
	var name [128]byte
	if _, _, err := unix.Syscall(unix.SYS_IOCTL, master.Fd(), unix.TIOCPTYGNAME, uintptr(unsafe.Pointer(&name[0]))); err != 0 {
		t.Fatal(err)
	}
	tty, err := os.OpenFile(unix.ByteSliceToString(name[:]), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	term := &terminal{master: master, tty: tty}
	done := make(chan struct{})
	go func() {
		defer close(done)
		b := make([]byte, 512)
		for {
			n, err := master.Read(b)
			if err != nil {
				return
			}
			term.mu.Lock()
			term.read.Write(b[:n])
			term.mu.Unlock()
			time.Sleep(pause)
		}
	}()
	t.Cleanup(func() {
		tty.Close() // the read of a terminal nobody holds ends
		<-done
		master.Close()
	})
	return term
}

func (p *terminal) text() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.read.String()
}

// waitFor waits until what the terminal got holds want.
func (p *terminal) waitFor(t *testing.T, want string) string {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if s := p.text(); strings.Contains(s, want) {
			return s
		}
	}
	t.Fatalf("the terminal never got %q", want)
	return ""
}

// open is a second descriptor of the terminal, as Notify opens it.
func (p *terminal) open(t *testing.T) int {
	t.Helper()
	fd, err := unix.Open(p.tty.Name(), unix.O_WRONLY|unix.O_NOCTTY|unix.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { unix.Close(fd) })
	return fd
}

// A notice arrives between two frames, never within one, even when a frame
// waits for room in the terminal's queue.
func TestANoticeNeverLandsWithinAFrame(t *testing.T) {
	term := newTerminal(t, 200*time.Microsecond)
	fd := term.open(t)
	frame := "<" + strings.Repeat("\x1b[38;2;1;2;3m本", 2500) + ">"
	drawn := make(chan struct{})
	go func() {
		defer close(drawn)
		for range 6 {
			_, _ = term.tty.WriteString(frame)
			time.Sleep(150 * time.Millisecond)
		}
	}()
	notice := noticeSequence("corex", "lead waits on you")
	sent := 0
	for running := true; running; {
		select {
		case <-drawn:
			running = false
		default:
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := writeWhenQuiet(ctx, fd, notice); err != nil {
			t.Errorf("notice %d: %v", sent+1, err)
		}
		cancel()
		sent++
	}
	_, _ = term.tty.WriteString("END")
	got := term.waitFor(t, "END")
	if n := strings.Count(got, string(notice)); n != sent {
		t.Errorf("%d of %d notices arrived whole", n, sent)
	}
	if n := strings.Count(got, frame); n != 6 || sent < 2 {
		t.Errorf("%d of 6 frames arrived whole, among %d notices", n, sent)
	}
}

// A program that never stops drawing gets no notice, and Notify says so while
// its caller still has time to show it another way.
func TestATerminalThatIsNeverQuietGetsNoNotice(t *testing.T) {
	term := newTerminal(t, 0)
	fd := term.open(t)
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-stop:
				return
			default:
				_, _ = term.tty.WriteString(".")
				time.Sleep(time.Millisecond)
			}
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	err := writeWhenQuiet(ctx, fd, noticeSequence("corex", "stalled"))
	close(stop)
	<-stopped
	_, _ = term.tty.WriteString("END")
	if got := term.waitFor(t, "END"); !errors.Is(err, context.DeadlineExceeded) || strings.Contains(got, "777") {
		t.Fatalf("writeWhenQuiet: %v, the terminal got %q", err, got)
	}
}

// A terminal that stops background programs of its own that write to it is
// not written to: the one that writes may be one.
func TestATerminalThatStopsBackgroundWritersGetsNoNotice(t *testing.T) {
	term := newTerminal(t, 0)
	fd := term.open(t)
	tio, err := unix.IoctlGetTermios(fd, unix.TIOCGETA)
	if err != nil {
		t.Fatal(err)
	}
	tio.Lflag |= unix.TOSTOP
	if err := unix.IoctlSetTermios(int(term.tty.Fd()), unix.TIOCSETA, tio); err != nil {
		t.Fatal(err)
	}
	if err := writeWhenQuiet(context.Background(), fd, noticeSequence("corex", "stalled")); err == nil {
		t.Fatal("it was written to")
	}
}

// A notice that Rex does not take is taken back, so that the caller may show
// it: its terminal was stopped, and what waits there may be thrown away. One
// that Rex takes late, or that the program there wrote after, stays.
func TestANoticeThatRexDoesNotTakeIsTakenBack(t *testing.T) {
	term := newTerminal(t, 0)
	fd := term.open(t)
	for _, request := range []uint{unix.TIOCSTOP, unix.TIOCSTART} {
		if err := unix.IoctlSetInt(int(term.tty.Fd()), request, 0); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err := writeWhenQuiet(ctx, fd, noticeSequence("corex", "stalled"))
		cancel()
		if stopped := request == unix.TIOCSTOP; (err != nil) != stopped {
			t.Fatalf("stopped %v: %v", stopped, err)
		}
	}
	_, _ = term.tty.WriteString("END")
	if got := term.waitFor(t, "END"); strings.Count(got, "\x1b]777;") != 1 {
		t.Fatalf("the terminal got %q, want the second notice alone", got)
	}
}

// Notify, from what a rex says of the pane to its terminal: shown there while
// the setting is on or was never changed, and refused with ErrNoNotice, with
// nothing written, when it is off or the pane cannot show one.
func TestNotifyWritesToTheTerminalOfThePane(t *testing.T) {
	term := newTerminal(t, 0)
	// The pane's program: it ends with the terminal, also when the test is
	// killed.
	prog := exec.Command("/bin/cat")
	prog.Stdin, prog.Stdout, prog.Stderr = term.tty, term.tty, term.tty
	prog.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	if err := prog.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = prog.Process.Kill(); _ = prog.Wait() })
	dir := t.TempDir()
	script := func(name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+text+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	c := Client{Bin: filepath.Join(dir, "rex")}
	pane := `{"host":"h","block":{"window_id":"window:1","host_id":"h"},"clients":[{"connection_state":"connected","info":{"kind":"app","platform":"macos"},"principal":{"transport":"unix"}}],"process":{"child":{"pid":` + strconv.Itoa(prog.Process.Pid) + `}}}`
	for _, s := range []struct {
		name, defaults, rex string
		shown               bool
	}{
		{"never-changed", "exit 1", "cat >/dev/null; echo '" + pane + "'", true},
		{"turned-on", "echo 1", "cat >/dev/null; echo '" + pane + "'", true},
		{"turned-off", "echo 0", "cat >/dev/null; echo '" + pane + "'", false},
		{"gone", "exit 1", "exit 3", false},
		{"no-server", "exit 1", "exit 4", false},
	} {
		script("defaults", s.defaults)
		script("rex", s.rex)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err := c.Notify(ctx, "block:a", "corex", s.name)
		cancel()
		if (err == nil) != s.shown || err != nil && !errors.Is(err, ErrNoNotice) {
			t.Errorf("%s: %v", s.name, err)
		}
		if s.shown {
			term.waitFor(t, "corex;"+s.name+"\x1b\\")
		}
	}
	// The pid a server elsewhere tells is none of this machine's.
	script("defaults", "exit 1")
	script("rex", "cat >/dev/null; echo '"+pane+"'")
	c.Server = "tcp://rex.example:7000"
	if err := c.Notify(context.Background(), "block:a", "corex", "elsewhere"); !errors.Is(err, ErrNoNotice) {
		t.Errorf("a server elsewhere: %v", err)
	}
	_, _ = term.tty.WriteString("END")
	if got := term.waitFor(t, "END"); strings.Count(got, "\x1b]777;") != 2 {
		t.Errorf("the terminal got %q, want two notices", got)
	}
}

// A process with no terminal, or that is gone, has none to write to.
func TestAProcessWithNoTerminalGetsNoNotice(t *testing.T) {
	prog := exec.Command("/bin/cat")
	in, err := prog.StdinPipe() // cat ends with the test
	if err != nil {
		t.Fatal(err)
	}
	prog.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := prog.Start(); err != nil {
		t.Fatal(err)
	}
	if err := writeToTerminalOf(context.Background(), prog.Process.Pid, []byte("x")); err == nil {
		t.Error("written to a process with no terminal")
	}
	in.Close()
	_ = prog.Wait()
	if err := writeToTerminalOf(context.Background(), prog.Process.Pid, []byte("x")); err == nil {
		t.Error("written to a process that is gone")
	}
}
