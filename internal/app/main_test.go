package app

import (
	"fmt"
	"os"
	"testing"

	"github.com/loaful/corex/internal/amq/amqtest"
)

// The tests run amq themselves too; the identity of an agent running them
// (eval "$(corex env)") must not stand for theirs. Run as the
// git-slot stub (gitslot_stub_test.go), the binary is that stub instead.
func TestMain(m *testing.M) {
	if dir := os.Getenv(gitSlotStubEnv); dir != "" {
		os.Exit(runGitSlotStub(dir, os.Args[1:]))
	}
	os.Unsetenv("AM_ROOT")
	os.Unsetenv("AM_ME")
	// No test shows a notice on the desktop of whoever runs it; one that
	// tests the notifier turns this off and puts its own on PATH.
	os.Setenv("COREX_NO_DESKTOP", "1")
	reaped, err := amqtest.ReapWakers()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fence, err := os.MkdirTemp("", "corex-app-fence-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	FenceRoot = fence
	code := m.Run()
	os.RemoveAll(fence)
	reaped()
	os.Exit(code)
}
