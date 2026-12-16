package app

import (
	"fmt"
	"os"
	"testing"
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
	fence, err := os.MkdirTemp("", "corex-app-fence-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	FenceRoot = fence
	code := m.Run()
	os.RemoveAll(fence)
	os.Exit(code)
}
