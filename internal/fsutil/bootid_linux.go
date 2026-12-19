package fsutil

import (
	"os"
	"strings"
)

// BootID names the running boot of this machine: it differs after every
// restart, and only then.
func BootID() (string, error) {
	b, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	return strings.TrimSpace(string(b)), err
}
