package amqtest

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const killedEnv = "AMQTEST_KILLED"

func TestMain(m *testing.M) {
	if os.Getenv(killedEnv) == "" {
		os.Exit(m.Run())
	}
	// A test binary that is killed while a waker of its runs.
	if _, err := ReapWakers(); err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	// A test binary that this one runs is covered already.
	dir := os.TempDir()
	done, err := ReapWakers()
	if err == nil {
		done()
	}
	if _, gone := os.Stat(dir); err != nil || gone != nil || os.TempDir() != dir || os.Getenv("GOTMPDIR") != dir {
		fmt.Println("a second call:", err, gone, dir, os.TempDir(), os.Getenv("GOTMPDIR"))
		os.Exit(1)
	}
	root := filepath.Join(os.TempDir(), "TestX", "001")
	waker := exec.Command("sh", "-c", "while :; do sleep 1; done", "amq", "wake", "--me", "bob", "--root", root+"/state")
	waker.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := waker.Start(); err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	fmt.Println(waker.Process.Pid, os.TempDir())
	_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
}

func TestAKilledTestLeavesNoWaker(t *testing.T) {
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), killedEnv+"=1", "GOTMPDIR="+t.TempDir())
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, _ := bufio.NewReader(out).ReadString('\n')
	_ = cmd.Wait()
	pid, dir, _ := strings.Cut(strings.TrimSpace(line), " ")
	waker, err := strconv.Atoi(pid)
	if err != nil {
		t.Fatalf("the killed test said %q", line)
	}
	t.Cleanup(func() { _ = syscall.Kill(waker, syscall.SIGKILL) })
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		_, gone := os.Stat(dir)
		if syscall.Kill(waker, 0) == syscall.ESRCH && os.IsNotExist(gone) {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("20 s after the test was killed: waker %d alive=%v, its directory %s: %v", waker, syscall.Kill(waker, 0) == nil, dir, gone)
		}
	}
}
