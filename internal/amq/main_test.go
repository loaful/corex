package amq

import (
	"fmt"
	"os"
	"testing"

	"github.com/loaful/corex/internal/amq/amqtest"
)

// Tests that run amq themselves must not inherit the identity of an agent
// running them (eval "$(corex env)"). TestSendIgnoresAnInheritedRoot
// sets one on purpose.
func TestMain(m *testing.M) {
	os.Unsetenv("AM_ROOT")
	os.Unsetenv("AM_ME")
	reaped, err := amqtest.ReapWakers()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	code := m.Run()
	reaped()
	os.Exit(code)
}
