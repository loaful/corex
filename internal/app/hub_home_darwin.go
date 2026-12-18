//go:build darwin && !osusergo

package app

import (
	"fmt"
	"os/user"
)

// defaultOperatorHome resolves the OS account's home directory from macOS
// Directory Services (getpwuid_r via os/user's darwin syscall implementation),
// never consulting HOME, XDG_CONFIG_HOME, or ME_HUB.
func defaultOperatorHome() (string, error) {
	u, err := user.Current()
	if err != nil {
		return "", fmt.Errorf("resolve operator home directory: %w", err)
	}
	return u.HomeDir, nil
}
