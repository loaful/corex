//go:build !darwin || osusergo

package app

import (
	"fmt"
	"os"
)

// defaultOperatorHome resolves the OS account's home directory strictly from
// /etc/passwd for os.Getuid(), never calling os/user.Current() (which falls
// back to $HOME under CGO_ENABLED=0 when the UID is absent from /etc/passwd).
func defaultOperatorHome() (string, error) {
	f, err := os.Open("/etc/passwd")
	if err != nil {
		return "", fmt.Errorf("resolve operator home directory: %w", err)
	}
	defer f.Close()
	return lookupPasswdHomeFrom(f, os.Getuid())
}
