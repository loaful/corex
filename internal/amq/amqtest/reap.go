// Package amqtest is what the test binaries that start real amq wakers share.
package amqtest

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
)

// ReapWakers gives this test binary a temporary directory of its own, as
// TMPDIR, and leaves no waker of a root under it running, however the binary
// ends. A waker is a process of its own session, which a test's cleanup
// stops; a test that is killed, or that runs into its timeout, cleans up
// nothing. So a shell waits for this process's end of a pipe to close, then
// kills what is left and removes the directory. TestMain calls ReapWakers
// before it runs the tests, and the function it returns after them.
func ReapWakers() (done func(), err error) {
	dir, err := os.MkdirTemp("", "cxt")
	if err != nil {
		return nil, err
	}
	// The name alone finds the wakers: a root may be written through a symlink
	// or resolved.
	reaper := exec.Command("sh", "-c", `cat; pkill -KILL -f "wake .*--root [^ ]*/$2/"; rm -rf "$1"`, "reap-wakers", dir, filepath.Base(dir))
	reaper.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // outlives a signal to the test's group
	alive, err := reaper.StdinPipe()
	if err != nil {
		return nil, err
	}
	if err := reaper.Start(); err != nil {
		return nil, err
	}
	if err := os.Setenv("TMPDIR", dir); err != nil {
		return nil, err
	}
	return func() {
		_ = alive.Close()
		_ = reaper.Wait()
	}, nil
}
