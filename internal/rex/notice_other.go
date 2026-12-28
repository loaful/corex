//go:build !darwin

package rex

import (
	"context"
	"errors"
)

// Rex shows a terminal's notices on macOS only.

func terminalNoticesOff(context.Context) bool { return true }

func writeToTerminalOf(context.Context, int, []byte) error {
	return errors.New("no notices of a terminal on this platform")
}
